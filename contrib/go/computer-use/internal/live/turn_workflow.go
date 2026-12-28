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
	"strings"
	"sync"

	"go.opentelemetry.io/otel/trace"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/agent/workflowagent"
	"google.golang.org/adk/v2/runner"
	"google.golang.org/adk/v2/session"
	"google.golang.org/adk/v2/workflow"
	"google.golang.org/genai"

	"github.com/google/adk-recipes/contrib/go/computer-use/internal/recorder"
)

const (
	// TurnWorkflowName is the ADK workflowagent name for outer turn orchestration.
	TurnWorkflowName = "computer_use_turn"
	// NodeDecisionGate runs the fast DOM/AX DecisionHands gate or bypasses to Helium.
	NodeDecisionGate = "decision_gate"
	// NodeHeliumCanvas runs the HTTP streaming Helium planner + JS Canvas VM + supervisor loop.
	NodeHeliumCanvas = "helium_canvas"
	// RouteDecisionHandled terminates the workflow after decision_gate handles the turn.
	RouteDecisionHandled = "handled"
	// RouteEscalateHelium routes from decision_gate to helium_canvas on bypass, handoff, or fallback.
	RouteEscalateHelium = "escalate"

	turnWorkflowAppName  = "computer_use"
	turnWorkflowUserID   = "local"
	turnWorkflowMaxRunes = 512
)

// TurnNodeSummary is the metadata-only payload attached to workflow node events.
// It strictly excludes raw frames, audio WAVs, AX trees, DOM boxes, and TurnOptions.
type TurnNodeSummary struct {
	Node             string   `json:"node"`
	Route            string   `json:"route,omitempty"`
	Reason           string   `json:"reason,omitempty"`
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
	SupervisorVetoes int      `json:"supervisor_vetoes,omitempty"`
	StepRecoveries   int      `json:"step_recoveries,omitempty"`
}

// PreparedTurn holds per-turn execution closures for an external ADK runner.Run
// invocation of the turn workflow without nested workflow recursion.
type PreparedTurn struct {
	Immediate     bool
	EarlyResult   TurnResult
	EarlyErr      error
	Req           StepRunRequest
	AllowDecision bool
	DecisionFn    func(StepRunRequest) (TurnResult, error)
	HeliumFn      func(StepRunRequest) (TurnResult, error)
	Finalize      func(res TurnResult, winner string, err error) (TurnResult, error)
	Cleanup       func()
}

// TurnWorkflowConfig configures NewTurnWorkflow.
type TurnWorkflowConfig struct {
	// ExternalPrepare prepares a turn when invoked through an external ADK
	// runner.Run (no internal context carrier attached).
	ExternalPrepare func(ctx context.Context, userText string) (*PreparedTurn, error)
}

type turnWorkflowCarrierKey struct{}

type turnWorkflowCarrier struct {
	baseCtx       context.Context
	req           StepRunRequest
	res           TurnResult
	err           error
	winner        string
	completed     bool
	allowDecision bool
	decisionFn    func(StepRunRequest) (TurnResult, error)
	heliumFn      func(StepRunRequest) (TurnResult, error)
}

func withTurnCarrier(ctx context.Context, c *turnWorkflowCarrier) context.Context {
	return context.WithValue(ctx, turnWorkflowCarrierKey{}, c)
}

func turnCarrierFromContext(ctx context.Context) *turnWorkflowCarrier {
	if ctx == nil {
		return nil
	}
	c, _ := ctx.Value(turnWorkflowCarrierKey{}).(*turnWorkflowCarrier)
	return c
}

type externalTurnEntry struct {
	carrier  *turnWorkflowCarrier
	finalize func(res TurnResult, winner string, err error) (TurnResult, error)
	cleanup  func()
	stopAF   func() bool

	mu           sync.Mutex
	inNode       bool
	abortPending bool
	finalized    bool
	cleaned      bool
}

// NewTurnWorkflow builds the 2-node ADK workflowagent graph:
//
//	START -> decision_gate --(escalate)--> helium_canvas
//
// When decision_gate emits RouteDecisionHandled, no outgoing edge matches and
// the workflow exits cleanly without scheduling helium_canvas.
func NewTurnWorkflow(cfg TurnWorkflowConfig) (agent.Agent, error) {
	var (
		extMu    sync.Mutex
		extTurns = make(map[string]*externalTurnEntry)
	)

	finishExternal := func(invID string, entry *externalTurnEntry, res TurnResult, winner string, err error) (outRes TurnResult, outErr error) {
		if entry == nil {
			return res, err
		}
		if entry.stopAF != nil {
			entry.stopAF()
		}
		extMu.Lock()
		if extTurns[invID] == entry {
			delete(extTurns, invID)
		}
		extMu.Unlock()

		entry.mu.Lock()
		entry.inNode = false
		runFinalize := !entry.finalized
		if runFinalize {
			entry.finalized = true
		}
		runCleanup := !entry.cleaned
		if runCleanup {
			entry.cleaned = true
		}
		finalize := entry.finalize
		cleanup := entry.cleanup
		entry.mu.Unlock()

		defer func() {
			if runCleanup && cleanup != nil {
				cleanup()
			}
		}()

		if runFinalize && finalize != nil {
			return finalize(res, winner, err)
		}
		return res, err
	}

	abortExternal := func(invID string, entry *externalTurnEntry) {
		if entry == nil {
			return
		}
		entry.mu.Lock()
		if entry.cleaned {
			entry.mu.Unlock()
			return
		}
		if entry.inNode {
			// Active node body will run finishExternal synchronously upon return.
			entry.abortPending = true
			entry.mu.Unlock()
			return
		}
		runFinalize := !entry.finalized
		if runFinalize {
			entry.finalized = true
		}
		entry.cleaned = true
		finalize := entry.finalize
		cleanup := entry.cleanup
		entry.mu.Unlock()

		extMu.Lock()
		if extTurns[invID] == entry {
			delete(extTurns, invID)
		}
		extMu.Unlock()

		defer func() {
			if r := recover(); r != nil {
				log.Printf("[adk-computer-use] workflow abortExternal panicked: %v\n%s", r, debug.Stack())
			}
		}()
		defer func() {
			if cleanup != nil {
				cleanup()
			}
		}()
		if runFinalize && finalize != nil {
			_, _ = finalize(TurnResult{}, "", context.Canceled)
		}
	}

	decisionNode := workflow.NewFunctionNode[any, *session.Event](
		NodeDecisionGate,
		func(ctx agent.Context, _ any) (ev *session.Event, retErr error) {
			carrier := turnCarrierFromContext(ctx)
			var extEntry *externalTurnEntry
			invID := ctx.InvocationID()

			defer func() {
				if r := recover(); r != nil {
					log.Printf(
						"[adk-computer-use] workflow node %s panicked: %v\n%s",
						NodeDecisionGate,
						r,
						debug.Stack(),
					)
					panicErr := fmt.Errorf("workflow node %s panicked", NodeDecisionGate)
					if carrier != nil {
						carrier.winner = decisionHandsSource
						carrier.err = panicErr
					}
					if extEntry != nil {
						func() {
							defer func() {
								if r2 := recover(); r2 != nil {
									log.Printf(
										"[adk-computer-use] workflow finishExternal panicked during %s recovery: %v\n%s",
										NodeDecisionGate,
										r2,
										debug.Stack(),
									)
								}
							}()
							_, _ = finishExternal(invID, extEntry, TurnResult{}, decisionHandsSource, panicErr)
						}()
					}
					ev = nil
					retErr = panicErr
				}
			}()

			if carrier == nil {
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
				carrier = &turnWorkflowCarrier{
					baseCtx:       pt.Req.Ctx,
					req:           pt.Req,
					allowDecision: pt.AllowDecision,
					decisionFn:    pt.DecisionFn,
					heliumFn:      pt.HeliumFn,
				}
				extEntry = &externalTurnEntry{
					carrier:  carrier,
					finalize: pt.Finalize,
					cleanup:  pt.Cleanup,
					inNode:   true,
				}
				extMu.Lock()
				extTurns[invID] = extEntry
				extMu.Unlock()
				extEntry.stopAF = context.AfterFunc(ctx, func() {
					abortExternal(invID, extEntry)
				})

				if pt.Immediate {
					res, finErr := finishExternal(invID, extEntry, pt.EarlyResult, pt.EarlyResult.Source, pt.EarlyErr)
					if finErr != nil {
						return nil, finErr
					}
					ev := &session.Event{
						Routes: []string{RouteDecisionHandled},
						Output: buildTurnNodeSummary(
							NodeDecisionGate,
							RouteDecisionHandled,
							"immediate",
							res,
							res.MutatingSteps > 0,
						),
					}
					ev.Content = scrubbedModelContent(res.Text)
					return ev, nil
				}
			}

			if !carrier.allowDecision || carrier.decisionFn == nil {
				if extEntry != nil {
					if abortErr := leaveDecisionNodeForEscalate(ctx, invID, extEntry, finishExternal); abortErr != nil {
						return nil, abortErr
					}
				}
				return &session.Event{
					Routes: []string{RouteEscalateHelium},
					Output: TurnNodeSummary{
						Node:   NodeDecisionGate,
						Route:  RouteEscalateHelium,
						Reason: "bypass",
					},
				}, nil
			}

			if extEntry != nil {
				nodeCtx, release := withNodeContext(carrier.baseCtx, ctx)
				defer release()
				carrier.req.Ctx = nodeCtx
			} else {
				// Internal fast path: ctx already derives from req.Ctx (turnCtx)
				// and carries the invoke_node decision_gate OTel span.
				carrier.req.Ctx = ctx
			}

			res, err := carrier.decisionFn(carrier.req)
			if err == nil {
				carrier.res = res
				carrier.winner = decisionHandsSource
				carrier.completed = true
				ev := &session.Event{
					Routes: []string{RouteDecisionHandled},
				}
				if extEntry != nil {
					var finErr error
					res, finErr = finishExternal(invID, extEntry, res, decisionHandsSource, nil)
					if finErr != nil {
						return nil, finErr
					}
					carrier.res = res
					ev.Content = scrubbedModelContent(res.Text)
				}
				ev.Output = buildTurnNodeSummary(
					NodeDecisionGate,
					RouteDecisionHandled,
					"handled",
					res,
					res.MutatingSteps > 0,
				)
				return ev, nil
			}

			var ho *liveActorHandoffError
			if errors.As(err, &ho) {
				carrier.req.Handoff = ho
				log.Printf("[adk-computer-use] %s handoff -> planner (reason=%s steps=%d mutated=%v): %s",
					decisionHandsSource, ho.Reason, ho.Steps, ho.Mutated, truncateRunes(ho.Summary, 160))
				if ho.Mutated && carrier.req.RefreshFrame != nil {
					if fresh, ageMs := carrier.req.RefreshFrame(); len(fresh) > 0 {
						carrier.req.InitialFrame = fresh
						carrier.req.InitFrameAgeMs = ageMs
					}
				}
				if extEntry != nil {
					if abortErr := leaveDecisionNodeForEscalate(ctx, invID, extEntry, finishExternal); abortErr != nil {
						return nil, abortErr
					}
				}
				return &session.Event{
					Routes: []string{RouteEscalateHelium},
					Output: TurnNodeSummary{
						Node:    NodeDecisionGate,
						Route:   RouteEscalateHelium,
						Reason:  ho.Reason,
						Source:  decisionHandsSource,
						Steps:   ho.Steps,
						Tools:   cloneStringSlice(ho.RecentTools),
						Mutated: ho.Mutated,
					},
				}, nil
			}

			if errors.Is(err, errLiveActorFallback) {
				log.Printf("[adk-computer-use] %s falling back to planner: %v", decisionHandsSource, err)
				if extEntry != nil {
					if abortErr := leaveDecisionNodeForEscalate(ctx, invID, extEntry, finishExternal); abortErr != nil {
						return nil, abortErr
					}
				}
				return &session.Event{
					Routes: []string{RouteEscalateHelium},
					Output: TurnNodeSummary{
						Node:   NodeDecisionGate,
						Route:  RouteEscalateHelium,
						Reason: "fallback",
						Source: decisionHandsSource,
					},
				}, nil
			}

			// Hard error or cancellation: abort cleanly without scheduling helium_canvas.
			carrier.res = res
			carrier.winner = decisionHandsSource
			carrier.err = err
			if extEntry != nil {
				_, finErr := finishExternal(invID, extEntry, res, decisionHandsSource, err)
				if finErr != nil {
					return nil, finErr
				}
			}
			return nil, err
		},
		workflow.NodeConfig{},
	)

	heliumNode := workflow.NewFunctionNode[any, *session.Event](
		NodeHeliumCanvas,
		func(ctx agent.Context, _ any) (ev *session.Event, retErr error) {
			carrier := turnCarrierFromContext(ctx)
			var extEntry *externalTurnEntry
			invID := ctx.InvocationID()

			defer func() {
				if r := recover(); r != nil {
					log.Printf(
						"[adk-computer-use] workflow node %s panicked: %v\n%s",
						NodeHeliumCanvas,
						r,
						debug.Stack(),
					)
					panicErr := fmt.Errorf("workflow node %s panicked", NodeHeliumCanvas)
					if carrier != nil {
						carrier.winner = "planner"
						carrier.err = panicErr
					}
					if extEntry != nil {
						func() {
							defer func() {
								if r2 := recover(); r2 != nil {
									log.Printf(
										"[adk-computer-use] workflow finishExternal panicked during %s recovery: %v\n%s",
										NodeHeliumCanvas,
										r2,
										debug.Stack(),
									)
								}
							}()
							_, _ = finishExternal(invID, extEntry, TurnResult{}, "planner", panicErr)
						}()
					}
					ev = nil
					retErr = panicErr
				}
			}()

			if carrier == nil {
				extMu.Lock()
				extEntry = extTurns[invID]
				extMu.Unlock()
				if extEntry == nil || extEntry.carrier == nil {
					return nil, errors.New("computer_use_turn: missing prepared turn state for helium_canvas")
				}
				extEntry.mu.Lock()
				if extEntry.cleaned || extEntry.abortPending {
					needFinish := !extEntry.cleaned
					extEntry.mu.Unlock()
					cancelErr := ctx.Err()
					if cancelErr == nil {
						cancelErr = context.Canceled
					}
					if needFinish {
						_, _ = finishExternal(invID, extEntry, TurnResult{Cancelled: true}, "planner", cancelErr)
					}
					return nil, cancelErr
				}
				extEntry.inNode = true
				extEntry.mu.Unlock()
				carrier = extEntry.carrier
			}

			if carrier.heliumFn == nil {
				err := errors.New("computer_use_turn: helium_canvas has no run function")
				carrier.winner = "planner"
				carrier.err = err
				if extEntry != nil {
					_, _ = finishExternal(invID, extEntry, TurnResult{}, "planner", err)
				}
				return nil, err
			}

			if extEntry != nil {
				nodeCtx, release := withNodeContext(carrier.baseCtx, ctx)
				defer release()
				carrier.req.Ctx = nodeCtx
			} else {
				carrier.req.Ctx = ctx
			}

			res, err := carrier.heliumFn(carrier.req)
			carrier.res = res
			carrier.winner = "planner"
			carrier.err = err
			carrier.completed = err == nil

			if extEntry != nil {
				var finErr error
				res, finErr = finishExternal(invID, extEntry, res, "planner", err)
				carrier.res = res
				carrier.err = finErr
				if finErr != nil {
					return nil, finErr
				}
				ev := &session.Event{
					Output: buildTurnNodeSummary(NodeHeliumCanvas, "", "completed", res, res.MutatingSteps > 0),
				}
				ev.Content = scrubbedModelContent(res.Text)
				return ev, nil
			}
			if err != nil {
				return nil, err
			}
			return &session.Event{
				Output: buildTurnNodeSummary(NodeHeliumCanvas, "", "completed", res, res.MutatingSteps > 0),
			}, nil
		},
		workflow.NodeConfig{},
	)

	edges := workflow.NewEdgeBuilder().
		Add(workflow.Start, decisionNode).
		AddRoute(decisionNode, heliumNode, workflow.StringRoute(RouteEscalateHelium)).
		Build()

	return workflowagent.New(workflowagent.Config{
		Name:        TurnWorkflowName,
		Description: "ADK Computer Use outer turn orchestration graph (decision_gate -> helium_canvas).",
		Edges:       edges,
	})
}

func leaveDecisionNodeForEscalate(
	ctx context.Context,
	invID string,
	entry *externalTurnEntry,
	finish func(string, *externalTurnEntry, TurnResult, string, error) (TurnResult, error),
) error {
	entry.mu.Lock()
	aborted := entry.abortPending || ctx.Err() != nil ||
		(entry.carrier != nil && entry.carrier.baseCtx != nil && entry.carrier.baseCtx.Err() != nil)
	if !aborted {
		entry.inNode = false
		entry.mu.Unlock()
		return nil
	}
	entry.mu.Unlock()

	err := ctx.Err()
	if err == nil && entry.carrier != nil && entry.carrier.baseCtx != nil {
		err = entry.carrier.baseCtx.Err()
	}
	if err == nil {
		err = context.Canceled
	}
	_, finErr := finish(invID, entry, TurnResult{Cancelled: true}, decisionHandsSource, err)
	if finErr != nil {
		return finErr
	}
	return err
}

// withNodeContext preserves baseCtx cancellation (Planner.Cancel, StopAll,
// TurnController.CancelActive) while attaching nodeCtx's OTel span and
// forwarding nodeCtx cancellation.
func withNodeContext(baseCtx, nodeCtx context.Context) (context.Context, func()) {
	if baseCtx == nil {
		return nodeCtx, func() {}
	}
	if nodeCtx == nil || baseCtx == nodeCtx {
		return baseCtx, func() {}
	}
	merged := trace.ContextWithSpan(baseCtx, trace.SpanFromContext(nodeCtx))
	ctx, cancel := context.WithCancel(merged)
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

func cloneStringSlice(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, len(in))
	copy(out, in)
	return out
}

func buildTurnNodeSummary(node, route, reason string, res TurnResult, mutated bool) TurnNodeSummary {
	return TurnNodeSummary{
		Node:             node,
		Route:            route,
		Reason:           reason,
		Source:           res.Source,
		Model:            res.Model,
		Steps:            res.Steps,
		ToolCalls:        res.ToolCalls,
		Tools:            cloneStringSlice(res.Tools),
		ExitPath:         res.ExitPath,
		Mutated:          mutated,
		LatencyMs:        res.LatencyMs,
		TTFTMs:           res.TTFTMs,
		LLMMs:            res.LLMMs,
		ExecMs:           res.ExecMs,
		StoppedForGate:   res.StoppedForGate,
		HitStepLimit:     res.HitStepLimit,
		PendingPlanSteps: res.PendingPlanSteps,
		SupervisorVetoes: res.SupervisorVetoes,
		StepRecoveries:   res.StepRecoveries,
	}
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
		r.turnWorkflow = wf
		r.turnSessions = sessions
		r.turnRunner = rn
	})
	return r.turnWorkflowErr
}

// TurnWorkflowAgent returns the cached ADK workflowagent orchestrating
// decision_gate -> helium_canvas turns for this Planner.
func (r *Planner) TurnWorkflowAgent() agent.Agent {
	if r == nil {
		return nil
	}
	if err := r.ensureTurnWorkflow(); err != nil {
		return nil
	}
	return r.turnWorkflow
}

func (r *Planner) runTurnWorkflow(
	req StepRunRequest,
	allowDecision bool,
	httpRunFn func(StepRunRequest) (TurnResult, error),
) (TurnResult, string, error) {
	return r.runTurnWorkflowWithDecisionFn(req, allowDecision, (&decisionHandsStepRunner{agent: r}).Run, httpRunFn)
}

func (r *Planner) runTurnWorkflowWithDecisionFn(
	req StepRunRequest,
	allowDecision bool,
	decisionFn func(StepRunRequest) (TurnResult, error),
	httpRunFn func(StepRunRequest) (TurnResult, error),
) (TurnResult, string, error) {
	if err := r.ensureTurnWorkflow(); err != nil {
		return TurnResult{}, "", err
	}
	baseCtx := req.Ctx
	if baseCtx == nil {
		baseCtx = context.Background()
		req.Ctx = baseCtx
	}

	carrier := &turnWorkflowCarrier{
		baseCtx:       baseCtx,
		req:           req,
		allowDecision: allowDecision,
		decisionFn:    decisionFn,
		heliumFn:      httpRunFn,
	}
	wfCtx := withTurnCarrier(baseCtx, carrier)
	turnSessionID := fmt.Sprintf("turn:%d", r.turnSessionSeq.Add(1))
	defer func() {
		// Use WithoutCancel so barge-in cancellation never leaks an in-memory session.
		_ = r.turnSessions.Delete(context.WithoutCancel(baseCtx), &session.DeleteRequest{
			AppName:   turnWorkflowAppName,
			UserID:    turnWorkflowUserID,
			SessionID: turnSessionID,
		})
	}()

	scrubbedText := truncateRunes(recorder.ScrubSecrets(req.Clean), turnWorkflowMaxRunes)
	userMsg := genai.NewContentFromText(scrubbedText, genai.RoleUser)

	var runErr error
	for _, err := range r.turnRunner.Run(wfCtx, turnWorkflowUserID, turnSessionID, userMsg, agent.RunConfig{}) {
		if err != nil && runErr == nil {
			runErr = err
		}
	}
	if carrier.err != nil {
		return carrier.res, carrier.winner, carrier.err
	}
	if carrier.completed {
		return carrier.res, carrier.winner, nil
	}
	if runErr != nil {
		return carrier.res, carrier.winner, runErr
	}
	return carrier.res, carrier.winner, nil
}
