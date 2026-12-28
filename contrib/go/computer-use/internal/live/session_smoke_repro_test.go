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
	"encoding/json"
	"fmt"
	"iter"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"

	"github.com/google/adk-recipes/contrib/go/computer-use/internal/actions"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/decisions"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/overlays"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/safety"
)

// TestSessionSmokeRepro reproduces concrete engine regressions observed during
// desktop smoke testing:
//   - Bug 1: 3s speculative_hedge downgrading an escalated gemini-3.8-flash step
//     back to gemini-3.5-flash-lite.
//   - Bug 3: RunawayGuard counting every micro-step inside act_batch, tripping
//     at 100 consecutive actions mid-way through a 10-slide presentation.
//   - Bug 5: Stale overlay boxes / show_card from a previous turn persisting
//     into a new action turn and obscuring/misleading clicks.
//   - Bug 6: Compound "Open Chrome, like open Wikipedia" early-exiting "Done."
//     after open_app without verifying goal completion.
//   - Bug 7: Voice preemption canceling an in-flight wait step emitting false
//     "Paused — you took control of the mouse."
//   - Bug 9: Hardcoded Google Docs toolbar example in REPEAT CLICK WARNING and
//     supervisor lacking macOS Cmd+M avoidance guidance.
func TestSessionSmokeRepro(t *testing.T) {
	t.Parallel()

	// Bug 1: After verifyStepOutcomeWithDecisions escalates Step 2 to
	// gemini-3.8-flash, a normal 3.8-flash thinking latency (~1.4x base hedge
	// delay) must NOT be hijacked and downgraded back to gemini-3.5-flash-lite.
	t.Run("bug1_escalated_38_flash_not_downgraded_by_fast_hedge", func(t *testing.T) {
		t.Parallel()

		var verifyCalls atomic.Int32
		decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				Questions map[string]any `json:"questions"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			w.Header().Set("Content-Type", "application/json")
			if _, ok := req.Questions["action_missed_or_no_effect"]; ok {
				if verifyCalls.Add(1) == 1 {
					_, _ = w.Write(
						[]byte(
							`{"answers":{"goal_visibly_achieved":{"noul":0.03},"action_missed_or_no_effect":{"noul":0.94},"needs_stronger_model":{"noul":0.86}}}`,
						),
					)
					return
				}
				_, _ = w.Write(
					[]byte(
						`{"answers":{"goal_visibly_achieved":{"noul":0.94},"action_missed_or_no_effect":{"noul":0.03},"needs_stronger_model":{"noul":0.05}}}`,
					),
				)
				return
			}
			_, _ = w.Write([]byte(`{"answers":{}}`))
		}))
		defer decSrv.Close()

		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 640, 400, makeTestJPEG(t, 640, 400, 11))
		var fseq atomic.Int64
		fseq.Store(1)
		bridge := &fakePlannerBridge{
			onSend: func(_ protocol.ActionCommand) {
				n := fseq.Add(1)
				_, _ = mb.Update(n, 640, 400, makeTestJPEG(t, 640, 400, int(n+20)))
			},
		}
		exec := actions.NewExecutor(actions.Config{
			Bridge:       bridge,
			Safety:       safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
			DedupeWindow: time.Nanosecond,
		})
		r := NewPlanner(Config{
			Mailbox:  mb,
			Executor: exec,
			DecisionsClient: decisions.NewClient(decisions.Config{
				APIKey:   "test-key",
				Endpoint: decSrv.URL,
			}),
		})
		// Base complex hedge delay = 120ms; veto/escalation raised delay should be
		// ~220ms (11/6 of base). Simulate 3.8-flash responding in 165ms while a
		// premature 120ms flash-lite hedge would respond in 5ms and steal the step.
		r.ttftTimeout = 120 * time.Millisecond

		var (
			mu          sync.Mutex
			stepModels  []string
			step1Called atomic.Bool
		)
		r.generateFn = func(ctx context.Context, model string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			if !step1Called.Swap(true) {
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role: genai.RoleModel,
							Parts: []*genai.Part{
								{
									FunctionCall: &genai.FunctionCall{
										Name: "click",
										Args: map[string]any{"x": 463, "y": 397, "done": true},
									},
								},
							},
						},
					}},
				}, nil
			}
			if model == DefaultComplexModel {
				select {
				case <-time.After(165 * time.Millisecond):
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			} else {
				// Fast flash-lite hedge would win immediately if launched at 120ms.
				select {
				case <-time.After(5 * time.Millisecond):
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			mu.Lock()
			stepModels = append(stepModels, model)
			mu.Unlock()
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{
							{
								FunctionCall: &genai.FunctionCall{
									Name: "click",
									Args: map[string]any{"x": 510, "y": 397, "done": true},
								},
							},
						},
					},
				}},
			}, nil
		}

		res, err := r.RunTurnWithOptions(
			context.Background(),
			"Click on North America.",
			TurnOptions{DeepReasoning: false},
		)
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if res.Model != DefaultComplexModel {
			mu.Lock()
			got := append([]string(nil), stepModels...)
			mu.Unlock()
			t.Fatalf(
				"expected escalated Step 2 to finish on %s without premature flash-lite downgrade, got final model=%q step2Models=%v",
				DefaultComplexModel,
				res.Model,
				got,
			)
		}
	})

	// Bug 3: Executing 12 slide-filling act_batch calls (9 micro-actions each =
	// 108 sub-actions) in a single deep turn must NOT trip the 100-consecutive
	// RunawayGuard mid-presentation.
	t.Run("bug3_act_batch_10_slides_does_not_trip_runaway_guard", func(t *testing.T) {
		t.Parallel()

		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 640, 400, makeTestJPEG(t, 640, 400, 1))
		var fseq atomic.Int64
		fseq.Store(1)
		bridge := &fakePlannerBridge{
			onSend: func(_ protocol.ActionCommand) {
				n := fseq.Add(1)
				_, _ = mb.Update(n, 640, 400, makeTestJPEG(t, 640, 400, int(n+10)))
			},
		}
		// Real RunawayGuard active (default 100 consecutive actions, generous per-sec rate for test speed).
		sEng := safety.NewEngine(safety.EngineConfig{
			ProbeEnabled:   false,
			ChecksDisabled: true,
			Runaway: safety.NewRunawayGuard(safety.RunawayConfig{
				MaxActionsPerS:         200,
				MaxCharsPerS:           5000,
				MaxConsecutiveMutating: 100,
			}),
		})
		exec := actions.NewExecutor(actions.Config{
			Bridge:       bridge,
			Safety:       sEng,
			DedupeWindow: time.Nanosecond,
		})
		r := NewPlanner(Config{
			Mailbox:  mb,
			Executor: exec,
		})

		var step atomic.Int32
		r.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			s := step.Add(1)
			if s <= 16 {
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role: genai.RoleModel,
							Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
								Name: "run_js",
								Args: map[string]any{
									"code": fmt.Sprintf(
										`await click(70, %d); await click(320, 335); await modHotkey("a"); await press("BackSpace"); await type("Slide Title"); await click(320, 410); await modHotkey("a"); await press("BackSpace"); await type("Slide body content");`,
										200+int(s)*25,
									),
								},
							}}},
						},
					}},
				}, nil
			}
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role:  genai.RoleModel,
						Parts: []*genai.Part{genai.NewPartFromText("All slides updated.")},
					},
				}},
			}, nil
		}

		res, err := r.RunTurnWithOptions(
			context.Background(),
			"Fill all 10 slides about Canada.",
			TurnOptions{DeepReasoning: true},
		)
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if res.StoppedForGate {
			t.Fatalf(
				"expected 16 slide act_batch steps not to trip 100-action RunawayGuard, got StoppedForGate=true text=%q steps=%d",
				res.Text,
				res.Steps,
			)
		}
		if res.ToolCalls != 16 {
			t.Fatalf("expected all 16 act_batch tool calls to complete, got %d (text=%q)", res.ToolCalls, res.Text)
		}
	})

	// Bug 5: Stale draw_annotation highlight boxes and show_card popups from a
	// prior turn must be automatically cleared when a new non-point-only action
	// turn begins so they never obscure or mislead subsequent clicks.
	t.Run("bug5_new_action_turn_auto_clears_stale_overlays", func(t *testing.T) {
		t.Parallel()

		ov := overlays.NewStore()
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 640, 400, makeTestJPEG(t, 640, 400, 1))
		bridge := &fakePlannerBridge{
			onSend: func(_ protocol.ActionCommand) {
				time.Sleep(80 * time.Millisecond)
			},
		}
		exec := actions.NewExecutor(actions.Config{
			Bridge:       bridge,
			Safety:       safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
			DedupeWindow: time.Nanosecond,
		})
		r := NewPlanner(Config{
			Mailbox:  mb,
			Executor: exec,
			Overlays: ov,
		})

		// Seed lingering overlays from a previous turn (exact Canada box + Ottawa card).
		if _, err := ov.AddAnnotation(
			protocol.Annotation{
				ID:    "ann-canada",
				Kind:  protocol.AnnotationBox,
				X:     390,
				Y:     670,
				W:     50,
				H:     25,
				Color: "#3b82f6",
			},
		); err != nil {
			t.Fatalf("AddAnnotation: %v", err)
		}
		if _, err := ov.ShowCard(protocol.OverlayCard{
			ID:    "card-ottawa",
			Title: "Capital of Canada",
			X:     350,
			Y:     400,
			Blocks: []protocol.CardBlock{
				{Kind: "text", Text: &protocol.TextBlock{Text: "The capital of Canada is Ottawa."}},
			},
		}); err != nil {
			t.Fatalf("ShowCard: %v", err)
		}
		before := ov.Snapshot()
		if len(before.Annotations) == 0 || len(before.Cards) == 0 {
			t.Fatalf("expected seeded overlays before Turn 2, got %+v", before)
		}

		var overlaysDuringTurn2 protocol.OverlaySnapshot
		r.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			overlaysDuringTurn2 = ov.Snapshot()
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{
							{
								FunctionCall: &genai.FunctionCall{
									Name: "click",
									Args: map[string]any{"x": 500, "y": 670, "done": true},
								},
							},
						},
					},
				}},
			}, nil
		}

		if _, err := r.RunTurnWithOptions(
			context.Background(),
			"Click on Canada.",
			TurnOptions{PointOnly: false},
		); err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if len(overlaysDuringTurn2.Annotations) != 0 || len(overlaysDuringTurn2.Cards) != 0 {
			t.Fatalf("expected stale overlays cleared at start of new action turn, still had annotations=%d cards=%d",
				len(overlaysDuringTurn2.Annotations), len(overlaysDuringTurn2.Cards))
		}
	})

	// Bug 6: Compound request ("Open something in Google Chrome, like open
	// Wikipedia.") calling open_app("Google Chrome") on Step 1 must run
	// verifyStepOutcomeWithDecisions and continue to Step 2 when the verifier
	// reports goal_visibly_achieved=0.12 (Chrome opened, Wikipedia not yet open).
	t.Run("bug6_open_app_compound_goal_runs_outcome_verifier", func(t *testing.T) {
		t.Parallel()

		var verifyCalls atomic.Int32
		decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				Questions map[string]any `json:"questions"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			w.Header().Set("Content-Type", "application/json")
			if _, ok := req.Questions["goal_visibly_achieved"]; ok {
				if verifyCalls.Add(1) == 1 {
					_, _ = w.Write(
						[]byte(
							`{"answers":{"goal_visibly_achieved":{"noul":0.12},"action_missed_or_no_effect":{"noul":0.10},"needs_stronger_model":{"noul":0.15}}}`,
						),
					)
					return
				}
				_, _ = w.Write(
					[]byte(
						`{"answers":{"goal_visibly_achieved":{"noul":0.95},"action_missed_or_no_effect":{"noul":0.02},"needs_stronger_model":{"noul":0.05}}}`,
					),
				)
				return
			}
			_, _ = w.Write([]byte(`{"answers":{}}`))
		}))
		defer decSrv.Close()

		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 640, 400, makeTestPatternJPEG(t, 160, 100, 10))
		var fseq atomic.Int64
		fseq.Store(1)
		bridge := &fakePlannerBridge{
			onSend: func(_ protocol.ActionCommand) {
				n := fseq.Add(1)
				_, _ = mb.Update(n, 640, 400, makeTestPatternJPEG(t, 160, 100, 10+int(n%20)))
			},
		}
		exec := actions.NewExecutor(actions.Config{
			Bridge:       bridge,
			Safety:       safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
			DedupeWindow: time.Nanosecond,
		})
		r := NewPlanner(Config{
			Mailbox:  mb,
			Executor: exec,
			DecisionsClient: decisions.NewClient(decisions.Config{
				APIKey:   "test-key",
				Endpoint: decSrv.URL,
			}),
		})

		var stepCalls atomic.Int32
		r.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			if stepCalls.Add(1) == 1 {
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role: genai.RoleModel,
							Parts: []*genai.Part{
								{
									FunctionCall: &genai.FunctionCall{
										Name: "run_js",
										Args: map[string]any{"code": `await openApp("Google Chrome");`, "done": true},
									},
								},
							},
						},
					}},
				}, nil
			}
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{
							{
								FunctionCall: &genai.FunctionCall{
									Name: "run_js",
									Args: map[string]any{
										"code": `await openUrl("https://en.wikipedia.org");`,
										"done": true,
									},
								},
							},
						},
					},
				}},
			}, nil
		}

		res, err := r.RunTurnWithOptions(
			context.Background(),
			"Open something in Google Chrome, like open Wikipedia.",
			TurnOptions{},
		)
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if verifyCalls.Load() == 0 {
			t.Fatalf(
				"expected open_app on compound goal to invoke verifyStepOutcomeWithDecisions before early exit, got verifyCalls=0 steps=%d res=%+v",
				stepCalls.Load(),
				res,
			)
		}
		if stepCalls.Load() < 2 {
			t.Fatalf(
				"expected open_app on compound goal to verify outcome and continue to Step 2 (open Wikipedia), got %d step(s) res=%+v",
				stepCalls.Load(),
				res,
			)
		}
	})

	// Bug 7: When a new voice command cancels an in-flight turn during a wait
	// step (turnCtx canceled, NO physical mouse takeover), Planner must NOT
	// emit the false "Paused — you took control of the mouse." message.
	t.Run("bug7_voice_preemption_cancel_never_says_mouse_takeover", func(t *testing.T) {
		t.Parallel()

		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 640, 400, makeTestJPEG(t, 640, 400, 1))
		bridge := &fakePlannerBridge{
			onSend: func(_ protocol.ActionCommand) {
				time.Sleep(80 * time.Millisecond)
			},
		}
		exec := actions.NewExecutor(actions.Config{
			Bridge:       bridge,
			Safety:       safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
			DedupeWindow: time.Nanosecond,
		})
		var (
			mu          sync.Mutex
			transcripts []string
		)
		r := NewPlanner(Config{
			Mailbox:  mb,
			Executor: exec,
			OnTranscript: func(role, text string, _ bool) {
				if role == "computer_use" {
					mu.Lock()
					transcripts = append(transcripts, text)
					mu.Unlock()
				}
			},
		})
		turnCtx, cancelTurn := context.WithCancel(context.Background())
		defer cancelTurn()

		r.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			// Cancel context shortly after act_batch(wait) starts, reproducing voice preemption.
			go func() {
				time.Sleep(15 * time.Millisecond)
				cancelTurn()
			}()
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
							Name: "act_batch",
							Args: map[string]any{
								"steps": []any{map[string]any{"kind": "wait", "ms": 3000}},
							},
						}}},
					},
				}},
			}, nil
		}

		res, _ := r.RunTurnWithOptions(turnCtx, "Open Google Slides", TurnOptions{})
		if strings.Contains(res.Text, "took control of the mouse") {
			t.Fatalf("expected voice preemption cancel NOT to say mouse takeover, got res.Text=%q", res.Text)
		}
		mu.Lock()
		gotT := append([]string(nil), transcripts...)
		mu.Unlock()
		for _, txt := range gotT {
			if strings.Contains(txt, "took control of the mouse") {
				t.Fatalf("expected OnTranscript NOT to emit mouse takeover on voice preemption, got %v", gotT)
			}
		}
	})

	// Bug 9: Repeat-click warnings and shadow-correction notes must be 100%
	// generic (zero hardcoded Google Docs toolbar examples like "U Underline" /
	// "A Text Color"), and supervisor prompts must warn against suggesting
	// macOS window-minimizing Cmd+M.
	t.Run("bug9_generic_repeat_warning_and_supervisor_macos_hotkey_guard", func(t *testing.T) {
		t.Parallel()

		warn := (repeatActionSig{
			Kind: "click", Button: "left", ClickCnt: 1, HasCoord: true, X: 473, Y: 327,
		}).FormatWarning(2)
		if strings.Contains(warn, "U Underline") || strings.Contains(warn, "A Text Color") ||
			strings.Contains(warn, "toolbar icon") {
			t.Fatalf("expected generic repeat-click warning with zero hardcoded Docs toolbar examples, got %q", warn)
		}

		monPrompt := buildSupervisorPrompt("monitor", "Make 10 slides about Canada", "")
		if !strings.Contains(monPrompt, "Cmd+M") {
			t.Fatalf(
				"expected monitor supervisor prompt to explicitly forbid suggesting macOS Cmd+M (minimizes window)",
			)
		}
	})

	// Live voice-while-drawing continuation queue: AppendDirective injects an
	// additive spoken clause into an active Planner turn without canceling the
	// in-flight step, and cancels an obsolete in-flight completion audit immediately.
	t.Run("live_voice_append_absorbs_continuation_and_cancels_obsolete_audit", func(t *testing.T) {
		t.Parallel()

		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 640, 400, makeTestJPEG(t, 640, 400, 1))
		exec := actions.NewExecutor(actions.Config{
			Bridge:       &fakePlannerBridge{},
			Safety:       safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
			DedupeWindow: time.Nanosecond,
		})

		var (
			stepCalls       atomic.Int32
			sawContinuation atomic.Bool
			auditStarted    = make(chan struct{}, 1)
			auditCanceled   atomic.Bool
			finalAuditGoal  atomic.Value
		)
		r := NewPlanner(Config{
			Mailbox:  mb,
			Executor: exec,
		})
		r.supervisorFn = func(ctx context.Context, mode, goal string, _ []byte, _ string) (string, error) {
			if mode == "monitor" {
				return "OK", nil
			}
			if mode == "audit" && stepCalls.Load() == 2 {
				select {
				case auditStarted <- struct{}{}:
				default:
				}
				<-ctx.Done()
				auditCanceled.Store(true)
				return "", ctx.Err()
			}
			if mode == "audit" {
				finalAuditGoal.Store(goal)
			}
			return "COMPLETE", nil
		}
		r.generateFn = func(_ context.Context, _ string, contents []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			n := stepCalls.Add(1)
			for _, c := range contents {
				for _, p := range c.Parts {
					if p != nil && strings.Contains(p.Text, "[LIVE USER CONTINUATION") &&
						strings.Contains(p.Text, "Database box") {
						sawContinuation.Store(true)
					}
				}
			}
			switch n {
			case 1:
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role: genai.RoleModel,
							Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
								Name: "act_batch",
								Args: map[string]any{
									"steps": []any{
										map[string]any{"kind": "drag", "x": 100, "y": 200, "to_x": 260, "to_y": 300},
									},
								},
							}}},
						},
					}},
				}, nil
			case 2:
				go func() {
					select {
					case <-auditStarted:
						if !r.AppendDirective("Add a Database box on the right.") {
							t.Errorf("expected AppendDirective to succeed while turn+audit active")
						}
					case <-time.After(2 * time.Second):
					}
				}()
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role:  genai.RoleModel,
							Parts: []*genai.Part{genai.NewPartFromText("Drew Client box.")},
						},
					}},
				}, nil
			case 3:
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role: genai.RoleModel,
							Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
								Name: "act_batch",
								Args: map[string]any{
									"steps": []any{
										map[string]any{"kind": "drag", "x": 600, "y": 200, "to_x": 760, "to_y": 300},
									},
								},
							}}},
						},
					}},
				}, nil
			default:
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role:  genai.RoleModel,
							Parts: []*genai.Part{genai.NewPartFromText("Added Database box too.")},
						},
					}},
				}, nil
			}
		}

		res, err := r.RunTurnWithOptions(
			context.Background(),
			"Draw a Client box on the left.",
			TurnOptions{DeepReasoning: true},
		)
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if !auditCanceled.Load() {
			t.Fatal("expected AppendDirective to immediately cancel obsolete in-flight completion audit")
		}
		if !sawContinuation.Load() {
			t.Fatal("expected Step 3 to receive [LIVE USER CONTINUATION] with Database box clause")
		}
		if gotGoal, _ := finalAuditGoal.Load().(string); !strings.Contains(gotGoal, "Client box") ||
			!strings.Contains(gotGoal, "Database box") {
			t.Fatalf("expected final completion audit to grade cumulative goal, got %q", gotGoal)
		}
		if !res.CompletedNormally || res.Steps != 4 {
			t.Fatalf("expected completedNormally=true in 4 steps, got %+v", res)
		}
	})
}

type concurrentTestBridge struct {
	fakePlannerBridge
	cancels *atomic.Int32
}

func (b *concurrentTestBridge) CancelAction(_ context.Context, _ string) error {
	b.cancels.Add(1)
	return nil
}

type concurrentNoopLiveSession struct{}

func (concurrentNoopLiveSession) Send(_ agent.LiveRequest) error { return nil }
func (concurrentNoopLiveSession) Close() error                   { return nil }

// TestConcurrentVoiceListenAndActRepro locks down the concurrent listening +
// acting invariants:
//   - FastHandsMode ev.Interrupted never cancels Executor, wipes ActiveGoal,
//     or bumps TurnSeq while the user speaks continuously.
//   - SSE sub-token text chunks assemble without bogus mid-token spaces ("91%", "I've").
func TestConcurrentVoiceListenAndActRepro(t *testing.T) {
	t.Parallel()
	t.Run("fast_hands_interrupted_preserves_executor_goal_and_turn_seq", func(t *testing.T) {
		var execCancelCount atomic.Int32
		bridge := &concurrentTestBridge{cancels: &execCancelCount}
		exec := actions.NewExecutor(actions.Config{
			Bridge:       bridge,
			Safety:       safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
			DedupeWindow: time.Nanosecond,
		})
		sc := NewSessionContext()
		eventCh := make(chan *session.Event, 4)
		var interruptedCount atomic.Int32

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		sess, err := Start(ctx, Config{
			FastHandsMode:  true,
			Executor:       exec,
			SessionContext: sc,
			FrameInterval:  time.Hour,
			TimerTick:      time.Hour,
			OnInterrupted:  func() { interruptedCount.Add(1) },
			LiveStarter: func(lctx context.Context, _ agent.Agent, _ agent.LiveRunConfig) (agent.LiveSession, iter.Seq2[*session.Event, error], error) {
				seq := func(yield func(*session.Event, error) bool) {
					for {
						select {
						case ev := <-eventCh:
							if !yield(ev, nil) {
								return
							}
						case <-lctx.Done():
							return
						}
					}
				}
				return concurrentNoopLiveSession{}, seq, nil
			},
		})
		if err != nil {
			t.Fatalf("live.Start: %v", err)
		}
		defer func() { _ = sess.Close() }()

		seqBefore := sess.AdvanceVoiceTurnForTest()
		sc.SetGoal(seqBefore, "Build architecture diagram", false, nil)
		if fnl := sess.Funnel(); fnl != nil {
			fnl.SetGoal(seqBefore, "Build architecture diagram", false)
		}

		// User keeps talking -> Gemini Live emits Interrupted while FastHandsMode is active.
		eventCh <- &session.Event{LLMResponse: model.LLMResponse{Interrupted: true}}
		deadline := time.Now().Add(2 * time.Second)
		for interruptedCount.Load() == 0 && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		if interruptedCount.Load() != 1 {
			t.Fatalf("expected OnInterrupted callback to fire once, got %d", interruptedCount.Load())
		}
		if execCancelCount.Load() != 0 {
			t.Fatalf(
				"expected FastHandsMode ev.Interrupted NOT to cancel Executor, got %d cancels",
				execCancelCount.Load(),
			)
		}
		if gotSeq := sess.TurnSeq(); gotSeq != seqBefore {
			t.Fatalf("expected FastHandsMode ev.Interrupted NOT to bump TurnSeq (want %d, got %d)", seqBefore, gotSeq)
		}
		if gotGoal := sc.Snapshot().ActiveGoal; gotGoal != "Build architecture diagram" {
			t.Fatalf("expected ActiveGoal preserved across FastHandsMode ev.Interrupted, got %q", gotGoal)
		}
	})

	t.Run("streaming_sse_text_chunks_join_without_bogus_spaces", func(t *testing.T) {
		t.Parallel()
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 640, 400, makeTestJPEG(t, 640, 400, 1))
		r := NewPlanner(Config{
			Mailbox: mb,
		})
		r.generateStreamFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
			return func(yield func(*genai.GenerateContentResponse, error) bool) {
				chunks := []string{"I'", "ve drained the node — CPU is 9", "1%."}
				for _, ch := range chunks {
					resp := &genai.GenerateContentResponse{
						Candidates: []*genai.Candidate{{
							Content: &genai.Content{
								Role:  genai.RoleModel,
								Parts: []*genai.Part{{Text: ch}},
							},
						}},
					}
					if !yield(resp, nil) {
						return
					}
				}
			}
		}
		res, err := r.RunTurnWithOptions(
			context.Background(),
			"Tell me the CPU percentage.",
			TurnOptions{QuestionOnly: true},
		)
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if res.Text != "I've drained the node — CPU is 91%." {
			t.Fatalf("expected clean SSE sub-token join without bogus spaces, got %q", res.Text)
		}
	})
}
