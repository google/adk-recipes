// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package live

import (
	"context"
	"errors"
	"fmt"
	"log"
	"runtime/debug"
	"slices"
	"strings"

	"go.opentelemetry.io/otel/trace"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/agent/workflowagent"
	"google.golang.org/adk/v2/runner"
	"google.golang.org/adk/v2/session"
	"google.golang.org/adk/v2/workflow"
	"google.golang.org/genai"

	"github.com/google/adk-recipes/core/go/computer-use/internal/recorder"
)

const (
	// TurnWorkflowName is the ADK workflowagent name of a turn.
	TurnWorkflowName = "computer_use_turn"
	// NodeTurnLoop runs the loop of a turn: fresh screen, one Decision check, one action.
	NodeTurnLoop = "turn_loop"

	turnWorkflowAppName  = "computer_use"
	turnWorkflowUserID   = "local"
	turnWorkflowMaxRunes = 512
)

// TurnNodeSummary is the metadata-only payload of the node's event. It never holds frames, audio, control lists or TurnOptions.
type TurnNodeSummary struct {
	Node             string   `json:"node"`
	Source           string   `json:"source,omitempty"`
	Model            string   `json:"model,omitempty"`
	Steps            int      `json:"steps,omitempty"`
	ToolCalls        int      `json:"tool_calls,omitempty"`
	Tools            []string `json:"tools,omitempty"`
	ExitPath         string   `json:"exit_path,omitempty"`
	Mutated          bool     `json:"mutated,omitempty"`
	LatencyMs        float64  `json:"latency_ms,omitempty"`
	TTFTMs           float64  `json:"ttft_ms,omitempty"`
	LLMMs            float64  `json:"llm_ms,omitempty"`
	ExecMs           float64  `json:"exec_ms,omitempty"`
	StoppedForGate   bool     `json:"stopped_for_gate,omitempty"`
	HitStepLimit     bool     `json:"hit_step_limit,omitempty"`
	PendingPlanSteps int      `json:"pending_plan_steps,omitempty"`
	StepRecoveries   int      `json:"step_recoveries,omitempty"`
}

// PreparedTurn is a turn that has its lease and waits to run. With Immediate there is nothing left to run.
type PreparedTurn struct {
	Immediate   bool
	EarlyResult TurnResult
	Ctx         context.Context
	Text        string
	Run         func(context.Context) (TurnResult, error)
	Finalize    func(TurnResult, error) (TurnResult, error)
	Cleanup     func()
}

// run runs the turn once, whatever happens in it, and cleans up after it. A panic becomes an error.
func (p *PreparedTurn) run(ctx context.Context) (res TurnResult, err error) {
	if p.Cleanup != nil {
		defer p.Cleanup()
	}
	guard := func(f func() (TurnResult, error)) (res TurnResult, err error) {
		defer func() {
			if r := recover(); r != nil {
				log.Printf("[adk-computer-use] workflow node %s panicked: %v\n%s", NodeTurnLoop, r, debug.Stack())
				res, err = TurnResult{}, fmt.Errorf("workflow node %s panicked", NodeTurnLoop)
			}
		}()
		return f()
	}
	if p.Immediate {
		res = p.EarlyResult
	} else {
		res, err = guard(func() (TurnResult, error) { return p.Run(ctx) })
	}
	if p.Finalize != nil {
		return guard(func() (TurnResult, error) { return p.Finalize(res, err) })
	}
	return res, err
}

// TurnWorkflowConfig configures NewTurnWorkflow.
type TurnWorkflowConfig struct {
	// ExternalPrepare prepares a turn that an external ADK runner.Run starts.
	ExternalPrepare func(ctx context.Context, userText string) (*PreparedTurn, error)
}

// turnCarrier takes an internal turn into the node and its result out of it.
type turnCarrier struct {
	turn *PreparedTurn
	res  TurnResult
	err  error
	ran  bool
}

type turnCarrierKey struct{}

// NewTurnWorkflow builds the ADK workflowagent graph of a turn: START -> turn_loop.
func NewTurnWorkflow(cfg TurnWorkflowConfig) (agent.Agent, error) {
	node := workflow.NewFunctionNode[any, *session.Event](NodeTurnLoop, func(ctx agent.Context, _ any) (*session.Event, error) {
		carrier, internal := ctx.Value(turnCarrierKey{}).(*turnCarrier)
		if !internal {
			if cfg.ExternalPrepare == nil {
				return nil, errors.New("computer_use_turn: external invocation requires ExternalPrepare")
			}
			pt, err := cfg.ExternalPrepare(ctx, extractUserContentText(ctx.UserContent()))
			if err != nil {
				return nil, err
			}
			if pt == nil {
				return nil, errors.New("computer_use_turn: ExternalPrepare returned nil turn")
			}
			carrier = &turnCarrier{turn: pt}
		}
		runCtx, release := withNodeContext(carrier.turn.Ctx, ctx)
		defer release()
		carrier.ran = true
		carrier.res, carrier.err = carrier.turn.run(runCtx)
		if carrier.err != nil {
			return nil, carrier.err
		}
		res := carrier.res
		ev := &session.Event{Output: TurnNodeSummary{
			Node: NodeTurnLoop, Source: res.Source, Model: res.Model, Steps: res.Steps, ToolCalls: res.ToolCalls, Tools: slices.Clone(res.Tools),
			ExitPath: res.ExitPath, Mutated: res.MutatingSteps > 0, LatencyMs: res.LatencyMs, TTFTMs: res.TTFTMs, LLMMs: res.LLMMs, ExecMs: res.ExecMs,
			StoppedForGate: res.StoppedForGate, HitStepLimit: res.HitStepLimit, PendingPlanSteps: res.PendingPlanSteps, StepRecoveries: res.StepRecoveries,
		}}
		if !internal {
			ev.Content = scrubbedModelContent(res.Text)
		}
		return ev, nil
	}, workflow.NodeConfig{})
	return workflowagent.New(workflowagent.Config{
		Name:        TurnWorkflowName,
		Description: "ADK Computer Use turn: one loop of fresh screen, one Decision check and one action.",
		Edges:       workflow.NewEdgeBuilder().Add(workflow.Start, node).Build(),
	})
}

// withNodeContext keeps the cancellation of the turn (Planner.Cancel, StopAll, TurnController.CancelActive) and adds the node's span and
// cancellation.
func withNodeContext(baseCtx, nodeCtx context.Context) (context.Context, func()) {
	if baseCtx == nil {
		return nodeCtx, func() {}
	}
	ctx, cancel := context.WithCancel(trace.ContextWithSpan(baseCtx, trace.SpanFromContext(nodeCtx)))
	stop := context.AfterFunc(nodeCtx, cancel)
	return ctx, func() {
		stop()
		cancel()
	}
}

func extractUserContentText(c *genai.Content) string {
	if c == nil || len(c.Parts) == 0 {
		return ""
	}
	var b strings.Builder
	for _, p := range c.Parts {
		if p == nil || p.Thought || p.Text == "" {
			continue
		}
		if b.Len() > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(p.Text)
	}
	return strings.TrimSpace(b.String())
}

func scrubbedModelContent(text string) *genai.Content {
	clean := strings.TrimSpace(recorder.ScrubSecrets(text))
	if clean == "" {
		return nil
	}
	return genai.NewContentFromText(clean, genai.RoleModel)
}

func (r *Planner) ensureTurnWorkflow() error {
	r.turnWorkflowOnce.Do(func() {
		wf, err := NewTurnWorkflow(TurnWorkflowConfig{
			ExternalPrepare: func(ctx context.Context, userText string) (*PreparedTurn, error) {
				return r.PrepareTurn(ctx, userText, TurnOptions{}), nil
			},
		})
		if err != nil {
			r.turnWorkflowErr = err
			return
		}
		sessions := session.InMemoryService()
		rn, err := runner.New(runner.Config{
			AppName:           turnWorkflowAppName,
			Agent:             wf,
			SessionService:    sessions,
			AutoCreateSession: true,
		})
		if err != nil {
			r.turnWorkflowErr = err
			return
		}
		r.turnWorkflow, r.turnSessions, r.turnRunner = wf, sessions, rn
	})
	return r.turnWorkflowErr
}

// TurnWorkflowAgent returns the cached ADK workflowagent that runs this Planner's turns.
func (r *Planner) TurnWorkflowAgent() agent.Agent {
	if r == nil || r.ensureTurnWorkflow() != nil {
		return nil
	}
	return r.turnWorkflow
}

func (r *Planner) runTurnWorkflow(pt *PreparedTurn) (TurnResult, error) {
	if err := r.ensureTurnWorkflow(); err != nil {
		return TurnResult{}, err
	}
	carrier := &turnCarrier{turn: pt}
	sessionID := fmt.Sprintf("turn:%d", r.turnSessionSeq.Add(1))
	defer func() { // without the cancellation, so that a stopped turn leaves no session behind
		_ = r.turnSessions.Delete(context.WithoutCancel(pt.Ctx), &session.DeleteRequest{
			AppName: turnWorkflowAppName, UserID: turnWorkflowUserID, SessionID: sessionID,
		})
	}()
	msg := genai.NewContentFromText(truncateRunes(recorder.ScrubSecrets(pt.Text), turnWorkflowMaxRunes), genai.RoleUser)
	var runErr error
	for _, err := range r.turnRunner.Run(context.WithValue(pt.Ctx, turnCarrierKey{}, carrier), turnWorkflowUserID, sessionID, msg, agent.RunConfig{}) {
		runErr = errors.Join(runErr, err)
	}
	if carrier.ran {
		return carrier.res, carrier.err
	}
	return TurnResult{}, runErr
}
