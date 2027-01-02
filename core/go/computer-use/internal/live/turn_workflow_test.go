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
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/runner"
	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"

	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
)

type swappableTracerProvider struct {
	noop.TracerProvider
	mu     sync.RWMutex
	active *recordingTracerProvider
}

func (s *swappableTracerProvider) Tracer(name string, opts ...trace.TracerOption) trace.Tracer {
	return &swappableTracer{hub: s}
}

type swappableTracer struct {
	noop.Tracer
	hub *swappableTracerProvider
}

func (t *swappableTracer) Start(
	ctx context.Context,
	spanName string,
	opts ...trace.SpanStartOption,
) (context.Context, trace.Span) {
	t.hub.mu.RLock()
	active := t.hub.active
	t.hub.mu.RUnlock()
	if active != nil {
		active.record(spanName)
	}
	span := noop.Span{}
	return trace.ContextWithSpan(ctx, span), span
}

var (
	liveTestTracerOnce sync.Once
	liveTestTracerHub  = &swappableTracerProvider{}
)

func installLiveTestTracer(t *testing.T) *recordingTracerProvider {
	t.Helper()
	// ADK telemetry caches otel.GetTracerProvider() at package init, and
	// otel.SetTracerProvider delegates only on its first call. Install one
	// swappable hub once so repeated runs (-count=N) always capture spans.
	liveTestTracerOnce.Do(func() {
		otel.SetTracerProvider(liveTestTracerHub)
	})
	rec := &recordingTracerProvider{}
	liveTestTracerHub.mu.Lock()
	liveTestTracerHub.active = rec
	liveTestTracerHub.mu.Unlock()
	t.Cleanup(func() {
		liveTestTracerHub.mu.Lock()
		if liveTestTracerHub.active == rec {
			liveTestTracerHub.active = nil
		}
		liveTestTracerHub.mu.Unlock()
	})
	return rec
}

type recordingTracerProvider struct {
	mu    sync.Mutex
	spans []string
}

func (p *recordingTracerProvider) record(name string) {
	p.mu.Lock()
	p.spans = append(p.spans, name)
	p.mu.Unlock()
}

func (p *recordingTracerProvider) reset() {
	p.mu.Lock()
	p.spans = nil
	p.mu.Unlock()
}

func (p *recordingTracerProvider) names() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]string, len(p.spans))
	copy(out, p.spans)
	return out
}

// workflowTurn is a turn that runs run and counts what happens after it.
type workflowTurn struct {
	PreparedTurn
	after []string
}

func newWorkflowTurn(ctx context.Context, run func(context.Context) (TurnResult, error)) *workflowTurn {
	w := &workflowTurn{}
	w.PreparedTurn = PreparedTurn{
		Ctx: ctx, Text: "click save", Run: run,
		Finalize: func(res TurnResult, err error) (TurnResult, error) {
			w.after = append(w.after, "finalize")
			return res, err
		},
		Cleanup: func() { w.after = append(w.after, "cleanup") },
	}
	return w
}

func (w *workflowTurn) wantCleanedUp(t *testing.T) {
	t.Helper()
	if !slices.Equal(w.after, []string{"finalize", "cleanup"}) {
		t.Errorf("after the turn: %v, want finalize and then cleanup, once each", w.after)
	}
}

// Not parallel: it reads the spans of the whole package.
func TestTurnWorkflowRunsOneNode(t *testing.T) {
	rec := installLiveTestTracer(t)
	p := NewPlanner(Config{})
	want := TurnResult{Source: "planner", Text: "Saved.", Steps: 2, StepRecoveries: 1}
	for _, wantErr := range []error{nil, errors.New("model is down")} {
		rec.reset()
		w := newWorkflowTurn(context.Background(), func(context.Context) (TurnResult, error) { return want, wantErr })
		res, err := p.runTurnWorkflow(&w.PreparedTurn)
		if !reflect.DeepEqual(res, want) || !errors.Is(err, wantErr) {
			t.Errorf("turn = %+v, %v; want %+v, %v", res, err, want, wantErr)
		}
		w.wantCleanedUp(t)
		count := map[string]int{}
		for _, s := range rec.names() {
			count[s]++
		}
		if count["invoke_workflow "+TurnWorkflowName] != 1 || count["invoke_node "+NodeTurnLoop] != 1 {
			t.Errorf("spans = %v, want one workflow with one node", rec.names())
		}
	}
	list, err := p.turnSessions.List(context.Background(), &session.ListRequest{AppName: turnWorkflowAppName, UserID: turnWorkflowUserID})
	if err != nil || len(list.Sessions) != 0 {
		t.Errorf("sessions left behind: %+v, %v", list, err)
	}

	early := newWorkflowTurn(context.Background(), nil)
	early.Immediate, early.EarlyResult = true, TurnResult{Cancelled: true}
	if res, err := p.runTurnWorkflow(&early.PreparedTurn); !res.Cancelled || err != nil {
		t.Errorf("a turn with nothing to run = %+v, %v", res, err)
	}
}

func TestTurnWorkflowStopsWithItsTurn(t *testing.T) {
	t.Parallel()
	p := NewPlanner(Config{})
	ctx, cancel := context.WithCancel(context.Background())
	w := newWorkflowTurn(ctx, func(ctx context.Context) (TurnResult, error) {
		cancel()
		select {
		case <-ctx.Done():
			return TurnResult{Cancelled: true}, ctx.Err()
		case <-time.After(5 * time.Second):
			return TurnResult{}, errors.New("the node did not see the cancellation")
		}
	})
	if res, err := p.runTurnWorkflow(&w.PreparedTurn); !res.Cancelled || !errors.Is(err, context.Canceled) {
		t.Errorf("turn = %+v, %v", res, err)
	}
	w.wantCleanedUp(t)
}

func TestTurnWorkflowSurvivesAPanic(t *testing.T) {
	t.Parallel()
	p := NewPlanner(Config{})
	run := newWorkflowTurn(context.Background(), func(context.Context) (TurnResult, error) { panic("boom") })
	_, err := p.runTurnWorkflow(&run.PreparedTurn)
	if err == nil || !strings.Contains(err.Error(), NodeTurnLoop+" panicked") || strings.Contains(err.Error(), "boom") {
		t.Errorf("error = %v, want one that names the node only", err)
	}
	run.wantCleanedUp(t)

	last := newWorkflowTurn(context.Background(), func(context.Context) (TurnResult, error) { return TurnResult{}, nil })
	last.Finalize = func(TurnResult, error) (TurnResult, error) { panic("boom") }
	if _, err := p.runTurnWorkflow(&last.PreparedTurn); err == nil || !slices.Equal(last.after, []string{"cleanup"}) {
		t.Errorf("panic at the end: error %v, after %v; want an error and the cleanup", err, last.after)
	}

	ok := newWorkflowTurn(context.Background(), func(context.Context) (TurnResult, error) { return TurnResult{Text: "fine"}, nil })
	if res, err := p.runTurnWorkflow(&ok.PreparedTurn); res.Text != "fine" || err != nil {
		t.Errorf("the next turn = %+v, %v", res, err)
	}
}

func TestTurnWorkflowFromAnExternalRunner(t *testing.T) {
	t.Parallel()
	const secret = "sk-proj-DO_NOT_LEAK_TOKEN_9876543210abcdef"
	for name, tc := range map[string]struct {
		prepare func(context.Context, string) (*PreparedTurn, error)
		wantErr string
	}{
		"runs the turn": {prepare: func(ctx context.Context, text string) (*PreparedTurn, error) {
			return &newWorkflowTurn(ctx, func(context.Context) (TurnResult, error) {
				return TurnResult{Source: "planner", Steps: 1, Text: "Did " + text + " with " + secret}, nil
			}).PreparedTurn, nil
		}},
		"no prepare":       {wantErr: "requires ExternalPrepare"},
		"prepare fails":    {prepare: func(context.Context, string) (*PreparedTurn, error) { return nil, errors.New("no host") }, wantErr: "no host"},
		"prepares no turn": {prepare: func(context.Context, string) (*PreparedTurn, error) { return nil, nil }, wantErr: "nil turn"},
	} {
		wf, err := NewTurnWorkflow(TurnWorkflowConfig{ExternalPrepare: tc.prepare})
		if err != nil {
			t.Fatal(err)
		}
		rn, err := runner.New(runner.Config{AppName: "external", Agent: wf, SessionService: session.InMemoryService(), AutoCreateSession: true})
		if err != nil {
			t.Fatal(err)
		}
		var text string
		var nodes []TurnNodeSummary
		var runErr error
		for ev, err := range rn.Run(context.Background(), "u", "s", genai.NewContentFromText("open notes", genai.RoleUser), agent.RunConfig{}) {
			runErr = errors.Join(runErr, err)
			if ev == nil {
				continue
			}
			if s, ok := ev.Output.(TurnNodeSummary); ok {
				nodes = append(nodes, s)
			}
			if ev.Content != nil {
				for _, part := range ev.Content.Parts {
					text += part.Text
				}
			}
		}
		if tc.wantErr != "" {
			if runErr == nil || !strings.Contains(runErr.Error(), tc.wantErr) {
				t.Errorf("%s: error = %v, want %q", name, runErr, tc.wantErr)
			}
			continue
		}
		if runErr != nil || len(nodes) != 1 || nodes[0].Node != NodeTurnLoop || nodes[0].Steps != 1 {
			t.Errorf("%s: nodes %+v, error %v", name, nodes, runErr)
		}
		if !strings.Contains(text, "Did open notes") || strings.Contains(text, secret) {
			t.Errorf("%s: the event says %q", name, text)
		}
	}
}

func TestPrepareTurnPanicLeavesNoTurnBehind(t *testing.T) {
	t.Parallel()
	p := NewPlanner(Config{
		Settings: func() protocol.Settings {
			panic("settings setup boom")
		},
	})
	var recovered any
	func() {
		defer func() { recovered = recover() }()
		_ = p.PrepareTurn(context.Background(), "click save", TurnOptions{})
	}()
	if recovered != "settings setup boom" {
		t.Fatalf("recovered=%v, want settings setup boom", recovered)
	}
	p.turnMu.Lock()
	hasCancel := p.turnCancel != nil
	intent := p.activeTurnIntent
	p.turnMu.Unlock()
	if hasCancel || intent != "" {
		t.Fatalf(
			"PrepareTurn leaked active turn state after setup panic: hasCancel=%v intent=%q",
			hasCancel,
			intent,
		)
	}
}
