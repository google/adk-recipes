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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/runner"
	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"

	"github.com/google/adk-recipes/contrib/go/computer-use/internal/decisions"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/decisions/clickdriver"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/protocol"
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

func TestTurnWorkflowDecisionGateHandledSkipsHelium(t *testing.T) {
	t.Parallel()
	p := NewPlanner(Config{})

	var heliumCalled atomic.Bool
	res, winner, err := p.runTurnWorkflowWithDecisionFn(
		StepRunRequest{
			Ctx:   context.Background(),
			Clean: "click save",
		},
		true,
		func(req StepRunRequest) (TurnResult, error) {
			if req.Ctx == nil {
				t.Error("expected non-nil req.Ctx in decision_gate")
			}
			return TurnResult{
				Source:            decisionHandsSource,
				Model:             "gemini-decision-2",
				Steps:             1,
				ToolCalls:         1,
				Tools:             []string{"click"},
				Text:              "Clicked Save.",
				ExitPath:          "decision_done",
				MutatingSteps:     1,
				CompletedNormally: true,
			}, nil
		},
		func(req StepRunRequest) (TurnResult, error) {
			heliumCalled.Store(true)
			return TurnResult{Source: "planner", Text: "should not run"}, nil
		},
	)
	if err != nil {
		t.Fatalf("runTurnWorkflowWithDecisionFn err=%v", err)
	}
	if winner != decisionHandsSource {
		t.Fatalf("winner=%q, want %q", winner, decisionHandsSource)
	}
	if res.Text != "Clicked Save." || res.Steps != 1 || res.ToolCalls != 1 {
		t.Fatalf("unexpected res=%+v", res)
	}
	if heliumCalled.Load() {
		t.Fatal("helium_canvas must not be scheduled when decision_gate handles the turn")
	}
}

func TestTurnWorkflowEscalatesToHeliumWithHandoff(t *testing.T) {
	t.Parallel()
	p := NewPlanner(Config{})

	t.Run("mutated_handoff_refreshes_frame_once", func(t *testing.T) {
		t.Parallel()
		origFrame := []byte("frame-before")
		freshFrame := []byte("frame-after-mutation")
		var (
			refreshCount atomic.Int32
			gotHandoff   *liveActorHandoffError
			gotFrame     []byte
			gotAgeMs     float64
		)
		res, winner, err := p.runTurnWorkflowWithDecisionFn(
			StepRunRequest{
				Ctx:            context.Background(),
				Clean:          "fill and submit",
				InitialFrame:   origFrame,
				InitFrameAgeMs: 95,
				RefreshFrame: func() ([]byte, float64) {
					refreshCount.Add(1)
					return freshFrame, 11.5
				},
			},
			true,
			func(req StepRunRequest) (TurnResult, error) {
				return TurnResult{}, &liveActorHandoffError{
					Reason:      "ready_to_commit",
					Summary:     "Filled all fields; submit button visible",
					Steps:       2,
					Mutated:     true,
					RecentTools: []string{"click", "type_text"},
				}
			},
			func(req StepRunRequest) (TurnResult, error) {
				gotHandoff = req.Handoff
				gotFrame = req.InitialFrame
				gotAgeMs = req.InitFrameAgeMs
				return TurnResult{
					Source:           "planner",
					Model:            "gemini-helium",
					Steps:            2,
					ToolCalls:        1,
					Tools:            []string{"click"},
					Text:             "Submitted form.",
					SupervisorVetoes: 1,
					StepRecoveries:   2,
				}, nil
			},
		)
		if err != nil {
			t.Fatalf("err=%v", err)
		}
		if winner != "planner" || res.Text != "Submitted form." {
			t.Fatalf("got winner=%q res=%+v", winner, res)
		}
		if res.SupervisorVetoes != 1 || res.StepRecoveries != 2 {
			t.Fatalf("telemetry lost: vetoes=%d recoveries=%d", res.SupervisorVetoes, res.StepRecoveries)
		}
		if refreshCount.Load() != 1 {
			t.Fatalf("RefreshFrame called %d times, want 1", refreshCount.Load())
		}
		if !bytes.Equal(gotFrame, freshFrame) || gotAgeMs != 11.5 {
			t.Fatalf("helium got frame=%q age=%.1f, want %q / 11.5", gotFrame, gotAgeMs, freshFrame)
		}
		if gotHandoff == nil || gotHandoff.Reason != "ready_to_commit" || gotHandoff.Steps != 2 || !gotHandoff.Mutated {
			t.Fatalf("unexpected handoff: %+v", gotHandoff)
		}
	})

	t.Run("non_mutated_handoff_skips_frame_refresh", func(t *testing.T) {
		t.Parallel()
		origFrame := []byte("frame-unchanged")
		var refreshCount atomic.Int32
		var gotFrame []byte
		_, winner, err := p.runTurnWorkflowWithDecisionFn(
			StepRunRequest{
				Ctx:          context.Background(),
				Clean:        "analyze chart",
				InitialFrame: origFrame,
				RefreshFrame: func() ([]byte, float64) {
					refreshCount.Add(1)
					return []byte("unexpected"), 1
				},
			},
			true,
			func(req StepRunRequest) (TurnResult, error) {
				return TurnResult{}, &liveActorHandoffError{
					Reason:  "need_planner",
					Summary: "complex visual reasoning",
					Steps:   0,
					Mutated: false,
				}
			},
			func(req StepRunRequest) (TurnResult, error) {
				gotFrame = req.InitialFrame
				return TurnResult{Source: "planner", Text: "Chart analyzed."}, nil
			},
		)
		if err != nil {
			t.Fatalf("err=%v", err)
		}
		if winner != "planner" || refreshCount.Load() != 0 || !bytes.Equal(gotFrame, origFrame) {
			t.Fatalf("winner=%q refreshCount=%d gotFrame=%q", winner, refreshCount.Load(), gotFrame)
		}
	})

	t.Run("step0_fallback_routes_to_helium", func(t *testing.T) {
		t.Parallel()
		var heliumCalled atomic.Bool
		res, winner, err := p.runTurnWorkflowWithDecisionFn(
			StepRunRequest{Ctx: context.Background(), Clean: "open settings"},
			true,
			func(req StepRunRequest) (TurnResult, error) {
				return TurnResult{}, errLiveActorFallback
			},
			func(req StepRunRequest) (TurnResult, error) {
				heliumCalled.Store(true)
				return TurnResult{Source: "planner", Text: "Opened."}, nil
			},
		)
		if err != nil {
			t.Fatalf("err=%v", err)
		}
		if !heliumCalled.Load() || winner != "planner" || res.Text != "Opened." {
			t.Fatalf("called=%v winner=%q res=%+v", heliumCalled.Load(), winner, res)
		}
	})

	t.Run("hard_error_aborts_without_escalating", func(t *testing.T) {
		t.Parallel()
		boom := errors.New("hard decision error")
		var heliumCalled atomic.Bool
		_, winner, err := p.runTurnWorkflowWithDecisionFn(
			StepRunRequest{Ctx: context.Background(), Clean: "do thing"},
			true,
			func(req StepRunRequest) (TurnResult, error) {
				return TurnResult{Source: decisionHandsSource, Steps: 1}, boom
			},
			func(req StepRunRequest) (TurnResult, error) {
				heliumCalled.Store(true)
				return TurnResult{}, nil
			},
		)
		if !errors.Is(err, boom) {
			t.Fatalf("err=%v, want %v", err, boom)
		}
		if winner != decisionHandsSource || heliumCalled.Load() {
			t.Fatalf("winner=%q heliumCalled=%v", winner, heliumCalled.Load())
		}
	})
}

func TestTurnWorkflowDecisionBypassRoutesDirectlyToHelium(t *testing.T) {
	t.Parallel()
	dc := decisions.NewClient(decisions.Config{
		Endpoint: "http://127.0.0.1:1/decisions",
		APIKey:   "test-key",
	})
	p := NewPlanner(Config{DecisionsClient: dc})

	cases := []struct {
		name            string
		opts            TurnOptions
		isDynamicScreen bool
		pointOnly       bool
	}{
		{name: "PointOnly", pointOnly: true},
		{name: "QuestionOnly", opts: TurnOptions{QuestionOnly: true}},
		{name: "EnableRunShell", opts: TurnOptions{EnableRunShell: true}},
		{name: "Autonomous", opts: TurnOptions{Autonomous: true}},
		{name: "AudioWAV", opts: TurnOptions{AudioWAV: []byte("RIFFfakewav")}},
		{name: "IsDynamicScreen", isDynamicScreen: true},
		{
			name: "PrecomputedDecision_need_planner",
			opts: TurnOptions{
				PrecomputedDecision: &clickdriver.ClickPrediction{Action: "need_planner"},
			},
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			allow := p.allowDecisionGate(tc.opts, tc.isDynamicScreen, tc.pointOnly)
			if allow {
				t.Fatalf("allowDecisionGate(%s) = true, want false", tc.name)
			}

			var decisionCalled, heliumCalled atomic.Bool
			wf, err := NewTurnWorkflow(TurnWorkflowConfig{})
			if err != nil {
				t.Fatalf("NewTurnWorkflow: %v", err)
			}
			sessions := session.InMemoryService()
			rn, err := runner.New(runner.Config{
				AppName:           turnWorkflowAppName,
				Agent:             wf,
				SessionService:    sessions,
				AutoCreateSession: true,
			})
			if err != nil {
				t.Fatalf("runner.New: %v", err)
			}

			carrier := &turnWorkflowCarrier{
				baseCtx: context.Background(),
				req: StepRunRequest{
					Ctx:             context.Background(),
					Clean:           "bypass test",
					Options:         tc.opts,
					IsDynamicScreen: tc.isDynamicScreen,
					PointOnly:       tc.pointOnly,
				},
				allowDecision: allow,
				decisionFn: func(req StepRunRequest) (TurnResult, error) {
					decisionCalled.Store(true)
					return TurnResult{}, nil
				},
				heliumFn: func(req StepRunRequest) (TurnResult, error) {
					heliumCalled.Store(true)
					return TurnResult{Source: "planner", Text: "handled by helium"}, nil
				},
			}
			var summaries []TurnNodeSummary
			for ev, runErr := range rn.Run(withTurnCarrier(context.Background(), carrier), "local", "s-"+tc.name, genai.NewContentFromText("bypass", genai.RoleUser), agent.RunConfig{}) {
				if runErr != nil {
					t.Fatalf("runner.Run err=%v", runErr)
				}
				if ev != nil {
					if s, ok := ev.Output.(TurnNodeSummary); ok {
						summaries = append(summaries, s)
					}
				}
			}
			if decisionCalled.Load() {
				t.Fatalf("decisionFn should not be called on %s bypass", tc.name)
			}
			if !heliumCalled.Load() || carrier.winner != "planner" {
				t.Fatalf("expected helium to run and win, called=%v winner=%q", heliumCalled.Load(), carrier.winner)
			}
			if len(summaries) != 2 {
				t.Fatalf("got %d node summaries, want 2: %+v", len(summaries), summaries)
			}
			if summaries[0].Node != NodeDecisionGate || summaries[0].Route != RouteEscalateHelium ||
				summaries[0].Reason != "bypass" {
				t.Fatalf("unexpected decision_gate summary: %+v", summaries[0])
			}
			if summaries[1].Node != NodeHeliumCanvas || summaries[1].Source != "planner" {
				t.Fatalf("unexpected helium_canvas summary: %+v", summaries[1])
			}
		})
	}
}

func TestTurnWorkflowCancelMidNode(t *testing.T) {
	t.Parallel()
	p := NewPlanner(Config{})

	t.Run("cancel_inside_decision_gate_does_not_schedule_helium", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(context.Background())
		entered := make(chan struct{})
		var heliumCalled atomic.Bool

		go func() {
			<-entered
			cancel()
		}()

		_, _, err := p.runTurnWorkflowWithDecisionFn(
			StepRunRequest{Ctx: ctx, Clean: "cancel in decision"},
			true,
			func(req StepRunRequest) (TurnResult, error) {
				close(entered)
				<-req.Ctx.Done()
				return TurnResult{Cancelled: true}, req.Ctx.Err()
			},
			func(req StepRunRequest) (TurnResult, error) {
				heliumCalled.Store(true)
				return TurnResult{}, nil
			},
		)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err=%v, want context.Canceled", err)
		}
		if heliumCalled.Load() {
			t.Fatal("helium_canvas must not run after decision_gate cancellation")
		}
	})

	t.Run("cancel_inside_helium_canvas_returns_canceled", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(context.Background())
		entered := make(chan struct{})

		go func() {
			<-entered
			cancel()
		}()

		_, winner, err := p.runTurnWorkflowWithDecisionFn(
			StepRunRequest{Ctx: ctx, Clean: "cancel in helium"},
			false,
			nil,
			func(req StepRunRequest) (TurnResult, error) {
				close(entered)
				<-req.Ctx.Done()
				return TurnResult{Cancelled: true}, req.Ctx.Err()
			},
		)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err=%v, want context.Canceled", err)
		}
		if winner != "planner" {
			t.Fatalf("winner=%q, want planner", winner)
		}
	})

	t.Run("external_runner_early_break_runs_cleanup", func(t *testing.T) {
		t.Parallel()
		var cleaned atomic.Int32
		var heliumCalled atomic.Bool

		wf, err := NewTurnWorkflow(TurnWorkflowConfig{
			ExternalPrepare: func(ctx context.Context, userText string) (*PreparedTurn, error) {
				return &PreparedTurn{
					Req:           StepRunRequest{Ctx: ctx, Clean: userText},
					AllowDecision: false,
					HeliumFn: func(req StepRunRequest) (TurnResult, error) {
						heliumCalled.Store(true)
						return TurnResult{Source: "planner", Text: "done"}, nil
					},
					Cleanup: func() {
						cleaned.Add(1)
					},
				}, nil
			},
		})
		if err != nil {
			t.Fatalf("NewTurnWorkflow: %v", err)
		}
		rn, err := runner.New(runner.Config{
			AppName:           turnWorkflowAppName,
			Agent:             wf,
			SessionService:    session.InMemoryService(),
			AutoCreateSession: true,
		})
		if err != nil {
			t.Fatalf("runner.New: %v", err)
		}

		// Break immediately after decision_gate emits its bypass event.
		for ev, runErr := range rn.Run(context.Background(), "u1", "s1", genai.NewContentFromText("hello", genai.RoleUser), agent.RunConfig{}) {
			if runErr != nil {
				t.Fatalf("unexpected err=%v", runErr)
			}
			if ev != nil {
				break
			}
		}

		deadline := time.Now().Add(2 * time.Second)
		for cleaned.Load() == 0 && time.Now().Before(deadline) {
			runtime.Gosched()
			time.Sleep(time.Millisecond)
		}
		if cleaned.Load() != 1 {
			t.Fatalf("cleanup count=%d, want 1", cleaned.Load())
		}
	})
}

func TestTurnWorkflowBoundedSessionMemory(t *testing.T) {
	t.Parallel()
	p := NewPlanner(Config{})
	if err := p.ensureTurnWorkflow(); err != nil {
		t.Fatalf("ensureTurnWorkflow: %v", err)
	}

	rawJPEG := bytes.Repeat([]byte{0xFF, 0xD8, 0xDE, 0xAD}, 8192)
	rawWAV := bytes.Repeat([]byte("RIFFWAVDATA"), 1024)
	const secretToken = "sk-proj-SUPERSECRETTOKEN1234567890abcdef"
	const axSentinel = "AX_TREE_SENTINEL_DO_NOT_SERIALIZE"

	const totalTurns = 1000
	for i := 0; i < totalTurns; i++ {
		switch i % 4 {
		case 0:
			// Handled by decision_gate.
			_, _, err := p.runTurnWorkflowWithDecisionFn(
				StepRunRequest{
					Ctx:          context.Background(),
					Clean:        "click button with " + secretToken,
					InitialFrame: rawJPEG,
					Options:      TurnOptions{AudioWAV: rawWAV, SandboxPassword: secretToken},
				},
				true,
				func(req StepRunRequest) (TurnResult, error) {
					return TurnResult{Source: decisionHandsSource, Text: "ok"}, nil
				},
				func(req StepRunRequest) (TurnResult, error) {
					t.Fatal("helium should not run")
					return TurnResult{}, nil
				},
			)
			if err != nil {
				t.Fatalf("turn %d handled err=%v", i, err)
			}
		case 1:
			// Escalated via handoff to helium_canvas.
			_, _, err := p.runTurnWorkflowWithDecisionFn(
				StepRunRequest{
					Ctx:          context.Background(),
					Clean:        "fill form " + axSentinel,
					InitialFrame: rawJPEG,
				},
				true,
				func(req StepRunRequest) (TurnResult, error) {
					return TurnResult{}, &liveActorHandoffError{Reason: "need_planner", Steps: 1}
				},
				func(req StepRunRequest) (TurnResult, error) {
					return TurnResult{Source: "planner", Text: "done"}, nil
				},
			)
			if err != nil {
				t.Fatalf("turn %d escalated err=%v", i, err)
			}
		case 2:
			// Bypassed directly to helium_canvas.
			_, _, err := p.runTurnWorkflowWithDecisionFn(
				StepRunRequest{
					Ctx:          context.Background(),
					Clean:        "point at save",
					InitialFrame: rawJPEG,
					PointOnly:    true,
				},
				false,
				nil,
				func(req StepRunRequest) (TurnResult, error) {
					return TurnResult{Source: "planner", Text: "pointed"}, nil
				},
			)
			if err != nil {
				t.Fatalf("turn %d bypass err=%v", i, err)
			}
		case 3:
			// Canceled mid-decision_gate.
			ctx, cancel := context.WithCancel(context.Background())
			_, _, err := p.runTurnWorkflowWithDecisionFn(
				StepRunRequest{
					Ctx:          ctx,
					Clean:        "cancel turn",
					InitialFrame: rawJPEG,
				},
				true,
				func(req StepRunRequest) (TurnResult, error) {
					cancel()
					return TurnResult{Cancelled: true}, req.Ctx.Err()
				},
				func(req StepRunRequest) (TurnResult, error) {
					t.Fatal("helium should not run on cancel")
					return TurnResult{}, nil
				},
			)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("turn %d cancel err=%v", i, err)
			}
		}
	}

	listResp, err := p.turnSessions.List(context.Background(), &session.ListRequest{
		AppName: turnWorkflowAppName,
		UserID:  turnWorkflowUserID,
	})
	if err != nil {
		t.Fatalf("turnSessions.List: %v", err)
	}
	if len(listResp.Sessions) != 0 {
		t.Fatalf("leaked %d sessions in turnSessions after %d turns", len(listResp.Sessions), totalTurns)
	}

	// Verify event payloads and Session.State() on external runner carry zero raw
	// JPEG/WAV/AX bytes, zero TurnOptions pointers, and zero unredacted secrets.
	extSessions := session.InMemoryService()
	wf, err := NewTurnWorkflow(TurnWorkflowConfig{
		ExternalPrepare: func(ctx context.Context, userText string) (*PreparedTurn, error) {
			return &PreparedTurn{
				Req: StepRunRequest{
					Ctx:          ctx,
					Clean:        userText,
					InitialFrame: rawJPEG,
					Options:      TurnOptions{AudioWAV: rawWAV, SandboxPassword: secretToken},
				},
				AllowDecision: true,
				DecisionFn: func(req StepRunRequest) (TurnResult, error) {
					return TurnResult{}, &liveActorHandoffError{
						Reason:  "need_planner",
						Summary: axSentinel,
						Steps:   1,
					}
				},
				HeliumFn: func(req StepRunRequest) (TurnResult, error) {
					return TurnResult{
						Source: "planner",
						Model:  "gemini-helium",
						Steps:  1,
						Text:   "Completed with token " + secretToken,
					}, nil
				},
				Cleanup: func() {},
			}, nil
		},
	})
	if err != nil {
		t.Fatalf("NewTurnWorkflow: %v", err)
	}
	rn, err := runner.New(runner.Config{
		AppName:           turnWorkflowAppName,
		Agent:             wf,
		SessionService:    extSessions,
		AutoCreateSession: true,
	})
	if err != nil {
		t.Fatalf("runner.New: %v", err)
	}

	var eventCount int
	for ev, runErr := range rn.Run(context.Background(), "u1", "audit-sess", genai.NewContentFromText("run task", genai.RoleUser), agent.RunConfig{}) {
		if runErr != nil {
			t.Fatalf("external runner.Run err=%v", runErr)
		}
		if ev == nil {
			continue
		}
		eventCount++
		raw, mErr := json.Marshal(ev)
		if mErr != nil {
			t.Fatalf("json.Marshal(event): %v", mErr)
		}
		if len(raw) > 4096 {
			t.Fatalf("metadata-only event unexpectedly large (%d bytes)", len(raw))
		}
		if bytes.Contains(raw, rawJPEG[:64]) || bytes.Contains(raw, []byte("RIFFWAVDATA")) {
			t.Fatalf("raw binary media leaked into session.Event: %s", string(raw))
		}
		if strings.Contains(string(raw), axSentinel) {
			t.Fatalf("AX/handoff summary leaked into session.Event: %s", string(raw))
		}
		if strings.Contains(string(raw), secretToken) {
			t.Fatalf("unredacted secret leaked into session.Event: %s", string(raw))
		}
	}
	if eventCount != 2 {
		t.Fatalf("eventCount=%d, want 2", eventCount)
	}

	gotSess, err := extSessions.Get(context.Background(), &session.GetRequest{
		AppName:   turnWorkflowAppName,
		UserID:    "u1",
		SessionID: "audit-sess",
	})
	if err != nil {
		t.Fatalf("extSessions.Get: %v", err)
	}
	for k := range gotSess.Session.State().All() {
		t.Fatalf("unexpected key %q written to Session.State()", k)
	}
}

func TestTurnWorkflowOTelSpansAndEvents(t *testing.T) {
	// Not t.Parallel(): binds package-level swappable OTel TracerProvider.
	rec := installLiveTestTracer(t)

	wf, err := NewTurnWorkflow(TurnWorkflowConfig{})
	if err != nil {
		t.Fatalf("NewTurnWorkflow: %v", err)
	}
	rn, err := runner.New(runner.Config{
		AppName:           turnWorkflowAppName,
		Agent:             wf,
		SessionService:    session.InMemoryService(),
		AutoCreateSession: true,
	})
	if err != nil {
		t.Fatalf("runner.New: %v", err)
	}

	// Case 1: decision_gate handles -> invoke_workflow + invoke_node decision_gate ONLY.
	rec.reset()
	handledCarrier := &turnWorkflowCarrier{
		baseCtx:       context.Background(),
		req:           StepRunRequest{Ctx: context.Background(), Clean: "click ok"},
		allowDecision: true,
		decisionFn: func(req StepRunRequest) (TurnResult, error) {
			return TurnResult{
				Source:    decisionHandsSource,
				Model:     "gemini-decision-2",
				Steps:     1,
				ToolCalls: 1,
				Tools:     []string{"click"},
				Text:      "Clicked OK.",
			}, nil
		},
		heliumFn: func(req StepRunRequest) (TurnResult, error) {
			t.Fatal("helium_canvas must not execute")
			return TurnResult{}, nil
		},
	}
	var handledSummaries []TurnNodeSummary
	for ev, runErr := range rn.Run(withTurnCarrier(context.Background(), handledCarrier), "local", "otel-handled", genai.NewContentFromText("click ok", genai.RoleUser), agent.RunConfig{}) {
		if runErr != nil {
			t.Fatalf("handled run err=%v", runErr)
		}
		if ev != nil {
			if s, ok := ev.Output.(TurnNodeSummary); ok {
				handledSummaries = append(handledSummaries, s)
			}
		}
	}
	spans := rec.names()
	if !slices.Contains(spans, "invoke_workflow "+TurnWorkflowName) {
		t.Fatalf("missing invoke_workflow span; got %v", spans)
	}
	if !slices.Contains(spans, "invoke_node "+NodeDecisionGate) {
		t.Fatalf("missing decision_gate span; got %v", spans)
	}
	if slices.Contains(spans, "invoke_node "+NodeHeliumCanvas) {
		t.Fatalf("unexpected helium_canvas span when decision_gate handled turn; got %v", spans)
	}
	if len(handledSummaries) != 1 || handledSummaries[0].Node != NodeDecisionGate ||
		handledSummaries[0].Route != RouteDecisionHandled {
		t.Fatalf("unexpected handled summaries: %+v", handledSummaries)
	}

	// Case 2: decision_gate escalates -> invoke_workflow + invoke_node decision_gate + invoke_node helium_canvas.
	rec.reset()
	escalatedCarrier := &turnWorkflowCarrier{
		baseCtx:       context.Background(),
		req:           StepRunRequest{Ctx: context.Background(), Clean: "format sheet"},
		allowDecision: true,
		decisionFn: func(req StepRunRequest) (TurnResult, error) {
			return TurnResult{}, &liveActorHandoffError{Reason: "need_planner", Steps: 1, Mutated: false}
		},
		heliumFn: func(req StepRunRequest) (TurnResult, error) {
			return TurnResult{
				Source:           "planner",
				Model:            "gemini-helium",
				Steps:            3,
				ToolCalls:        2,
				Tools:            []string{"run_js", "click"},
				SupervisorVetoes: 1,
				StepRecoveries:   1,
				Text:             "Formatted.",
			}, nil
		},
	}
	var escalatedSummaries []TurnNodeSummary
	for ev, runErr := range rn.Run(withTurnCarrier(context.Background(), escalatedCarrier), "local", "otel-escalated", genai.NewContentFromText("format sheet", genai.RoleUser), agent.RunConfig{}) {
		if runErr != nil {
			t.Fatalf("escalated run err=%v", runErr)
		}
		if ev != nil {
			if s, ok := ev.Output.(TurnNodeSummary); ok {
				escalatedSummaries = append(escalatedSummaries, s)
			}
		}
	}
	spans = rec.names()
	for _, want := range []string{
		"invoke_workflow " + TurnWorkflowName,
		"invoke_node " + NodeDecisionGate,
		"invoke_node " + NodeHeliumCanvas,
	} {
		if !slices.Contains(spans, want) {
			t.Fatalf("missing span %q; got %v", want, spans)
		}
	}
	if len(escalatedSummaries) != 2 {
		t.Fatalf("expected 2 summaries, got %+v", escalatedSummaries)
	}
	if escalatedSummaries[1].SupervisorVetoes != 1 || escalatedSummaries[1].StepRecoveries != 1 {
		t.Fatalf("expected telemetry in helium summary, got %+v", escalatedSummaries[1])
	}
}

func TestTurnWorkflowPanicSafetyAndAbortFinalize(t *testing.T) {
	t.Parallel()

	t.Run("internal_decision_gate_panic_recovers_and_does_not_schedule_helium", func(t *testing.T) {
		t.Parallel()
		p := NewPlanner(Config{})
		var heliumCalled atomic.Bool
		_, winner, err := p.runTurnWorkflowWithDecisionFn(
			StepRunRequest{Ctx: context.Background(), Clean: "click save"},
			true,
			func(req StepRunRequest) (TurnResult, error) {
				panic("decision boom")
			},
			func(req StepRunRequest) (TurnResult, error) {
				heliumCalled.Store(true)
				return TurnResult{}, nil
			},
		)
		if err == nil || err.Error() != "workflow node decision_gate panicked" {
			t.Fatalf("got err=%v, want generic decision_gate panic error without raw value", err)
		}
		if winner != decisionHandsSource {
			t.Fatalf("winner=%q, want %q", winner, decisionHandsSource)
		}
		if heliumCalled.Load() {
			t.Fatal("helium_canvas must not run after decision_gate panic")
		}
		// Subsequent healthy turn succeeds.
		res, winner, err := p.runTurnWorkflowWithDecisionFn(
			StepRunRequest{Ctx: context.Background(), Clean: "healthy turn"},
			true,
			func(req StepRunRequest) (TurnResult, error) {
				return TurnResult{Source: decisionHandsSource, Text: "ok"}, nil
			},
			nil,
		)
		if err != nil || winner != decisionHandsSource || res.Text != "ok" {
			t.Fatalf("post-panic healthy turn failed: res=%+v winner=%q err=%v", res, winner, err)
		}
	})

	t.Run("internal_helium_canvas_panic_recovers_cleanly", func(t *testing.T) {
		t.Parallel()
		p := NewPlanner(Config{})
		_, winner, err := p.runTurnWorkflowWithDecisionFn(
			StepRunRequest{Ctx: context.Background(), Clean: "format doc"},
			false,
			nil,
			func(req StepRunRequest) (TurnResult, error) {
				panic("helium boom")
			},
		)
		if err == nil || err.Error() != "workflow node helium_canvas panicked" {
			t.Fatalf("got err=%v, want generic helium_canvas panic error without raw value", err)
		}
		if winner != "planner" {
			t.Fatalf("winner=%q, want planner", winner)
		}
	})

	t.Run("external_decision_gate_and_helium_panics_run_finalize_and_cleanup", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name          string
			allowDecision bool
			panicFinalize bool
			wantSubstr    string
		}{
			{name: "decision_gate_panic", allowDecision: true, wantSubstr: "workflow node decision_gate panicked"},
			{name: "helium_canvas_panic", allowDecision: false, wantSubstr: "workflow node helium_canvas panicked"},
			{name: "finalize_panic_still_cleans_up", allowDecision: false, panicFinalize: true, wantSubstr: "workflow node helium_canvas panicked"},
		} {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				var finalized, cleaned atomic.Int32
				var panicMode atomic.Bool
				panicMode.Store(true)

				wf, err := NewTurnWorkflow(TurnWorkflowConfig{
					ExternalPrepare: func(ctx context.Context, userText string) (*PreparedTurn, error) {
						return &PreparedTurn{
							Req:           StepRunRequest{Ctx: ctx, Clean: userText},
							AllowDecision: tc.allowDecision,
							DecisionFn: func(req StepRunRequest) (TurnResult, error) {
								if panicMode.Load() {
									panic("ext decision boom")
								}
								return TurnResult{Source: decisionHandsSource, Text: "recovered ok"}, nil
							},
							HeliumFn: func(req StepRunRequest) (TurnResult, error) {
								if panicMode.Load() && !tc.panicFinalize {
									panic("ext helium boom")
								}
								return TurnResult{Source: "planner", Text: "recovered ok"}, nil
							},
							Finalize: func(res TurnResult, winner string, err error) (TurnResult, error) {
								finalized.Add(1)
								if panicMode.Load() && tc.panicFinalize {
									panic("finalize boom")
								}
								return res, err
							},
							Cleanup: func() {
								cleaned.Add(1)
							},
						}, nil
					},
				})
				if err != nil {
					t.Fatalf("NewTurnWorkflow: %v", err)
				}
				rn, err := runner.New(runner.Config{
					AppName:           turnWorkflowAppName,
					Agent:             wf,
					SessionService:    session.InMemoryService(),
					AutoCreateSession: true,
				})
				if err != nil {
					t.Fatalf("runner.New: %v", err)
				}

				var runErr error
				for _, e := range rn.Run(context.Background(), "u1", "s-panic", genai.NewContentFromText("panic test", genai.RoleUser), agent.RunConfig{}) {
					if e != nil {
						runErr = e
					}
				}
				if runErr == nil || !strings.Contains(runErr.Error(), tc.wantSubstr) {
					t.Fatalf("got err=%v, want substring %q", runErr, tc.wantSubstr)
				}
				if finalized.Load() != 1 || cleaned.Load() != 1 {
					t.Fatalf("finalized=%d cleaned=%d, want 1 and 1", finalized.Load(), cleaned.Load())
				}

				// Subsequent healthy turn succeeds.
				panicMode.Store(false)
				var gotText string
				for ev, e := range rn.Run(context.Background(), "u1", "s-healthy", genai.NewContentFromText("healthy", genai.RoleUser), agent.RunConfig{}) {
					if e != nil {
						t.Fatalf("healthy run err=%v", e)
					}
					if ev != nil && ev.Content != nil {
						for _, p := range ev.Content.Parts {
							if p != nil {
								gotText += p.Text
							}
						}
					}
				}
				if gotText != "recovered ok" {
					t.Fatalf("gotText=%q, want %q", gotText, "recovered ok")
				}
				if finalized.Load() != 2 || cleaned.Load() != 2 {
					t.Fatalf(
						"after healthy turn: finalized=%d cleaned=%d, want 2 and 2",
						finalized.Load(),
						cleaned.Load(),
					)
				}
			})
		}
	})

	t.Run("abortExternal_invokes_finalize_before_cleanup", func(t *testing.T) {
		t.Parallel()
		var order []string
		var mu sync.Mutex
		var gotErr error
		cleanedCh := make(chan struct{})

		wf, err := NewTurnWorkflow(TurnWorkflowConfig{
			ExternalPrepare: func(ctx context.Context, userText string) (*PreparedTurn, error) {
				return &PreparedTurn{
					Req:           StepRunRequest{Ctx: ctx, Clean: userText},
					AllowDecision: false,
					HeliumFn: func(req StepRunRequest) (TurnResult, error) {
						return TurnResult{Source: "planner", Text: "should not run"}, nil
					},
					Finalize: func(res TurnResult, winner string, err error) (TurnResult, error) {
						mu.Lock()
						order = append(order, "finalize")
						gotErr = err
						mu.Unlock()
						return res, err
					},
					Cleanup: func() {
						mu.Lock()
						order = append(order, "cleanup")
						mu.Unlock()
						close(cleanedCh)
					},
				}, nil
			},
		})
		if err != nil {
			t.Fatalf("NewTurnWorkflow: %v", err)
		}
		rn, err := runner.New(runner.Config{
			AppName:           turnWorkflowAppName,
			Agent:             wf,
			SessionService:    session.InMemoryService(),
			AutoCreateSession: true,
		})
		if err != nil {
			t.Fatalf("runner.New: %v", err)
		}
		for ev, e := range rn.Run(context.Background(), "u1", "s-abort", genai.NewContentFromText("abort between nodes", genai.RoleUser), agent.RunConfig{}) {
			if e != nil {
				t.Fatalf("unexpected err=%v", e)
			}
			if ev != nil {
				break
			}
		}
		select {
		case <-cleanedCh:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for abortExternal cleanup")
		}
		mu.Lock()
		defer mu.Unlock()
		if len(order) != 2 || order[0] != "finalize" || order[1] != "cleanup" {
			t.Fatalf("abortExternal call order=%v, want [finalize cleanup]", order)
		}
		if !errors.Is(gotErr, context.Canceled) {
			t.Fatalf("abortExternal finalize err=%v, want context.Canceled", gotErr)
		}
	})

	t.Run("PrepareTurn_setup_panic_cleans_up_turn_state", func(t *testing.T) {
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
	})
}

func BenchmarkTurnWorkflowOverhead(b *testing.B) {
	p := NewPlanner(Config{})
	if err := p.ensureTurnWorkflow(); err != nil {
		b.Fatalf("ensureTurnWorkflow: %v", err)
	}
	decisionNoop := func(req StepRunRequest) (TurnResult, error) {
		return TurnResult{Source: decisionHandsSource, Steps: 1}, nil
	}
	heliumNoop := func(req StepRunRequest) (TurnResult, error) {
		return TurnResult{Source: "planner", Steps: 1}, nil
	}

	b.Run("DecisionHandled", func(b *testing.B) {
		req := StepRunRequest{Ctx: context.Background(), Clean: "click save"}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			_, _, err := p.runTurnWorkflowWithDecisionFn(req, true, decisionNoop, heliumNoop)
			if err != nil {
				b.Fatalf("err=%v", err)
			}
		}
	})

	b.Run("BypassToHelium", func(b *testing.B) {
		req := StepRunRequest{Ctx: context.Background(), Clean: "point at save", PointOnly: true}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			_, _, err := p.runTurnWorkflowWithDecisionFn(req, false, nil, heliumNoop)
			if err != nil {
				b.Fatalf("err=%v", err)
			}
		}
	})
}
