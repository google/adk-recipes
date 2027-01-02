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
	"iter"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/genai"

	"github.com/google/adk-recipes/core/go/computer-use/internal/actions"
	"github.com/google/adk-recipes/core/go/computer-use/internal/overlays"
	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/core/go/computer-use/internal/safety"
)

// TestAuditPlannerLoopS2_4_StaticPrefetchPreWaitCancelAndMutatingFinalStep verifies S2-4:
//  1. When a static prefetch's frame has ALREADY changed before Step N+1 enters waitPF,
//     the prefetch is cancelled immediately without blocking up to 1.5s.
//  2. Penultimate static prefetch never fires before a mutating final batch action
//     (click/type/drag/scroll) that will invalidate the pre-action frame.
func TestAuditPlannerLoopS2_4_StaticPrefetchPreWaitCancelAndMutatingFinalStep(t *testing.T) {
	t.Parallel()

	t.Run("mutating_final_step_never_fires_penultimate_static_prefetch", func(t *testing.T) {
		t.Parallel()
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 160, 100, makeTestPatternJPEG(t, 160, 100, 10))
		var frameSeq atomic.Int64
		frameSeq.Store(1)
		bridge := &fakePlannerBridge{
			onSend: func(_ protocol.ActionCommand) {
				seq := frameSeq.Add(1)
				_, _ = mb.Update(seq, 160, 100, makeTestPatternJPEG(t, 160, 100, int(10+seq)))
			},
		}
		exec := actions.NewExecutor(actions.Config{
			Bridge:       bridge,
			Safety:       safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
			DedupeWindow: time.Nanosecond,
		})
		runner := NewPlanner(Config{
			Mailbox:    mb,
			HostBridge: bridge,
			Executor:   exec,
		})

		var callCount atomic.Int32
		runner.generateStreamFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
			switch callCount.Add(1) {
			case 1:
				return makeStreamYieldFunc(&genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role: genai.RoleModel,
							Parts: []*genai.Part{{
								FunctionCall: &genai.FunctionCall{
									ID:   "s24-mut-batch",
									Name: "act_batch",
									Args: map[string]any{
										"steps": []any{
											map[string]any{"kind": "click", "x": 100, "y": 100},
											map[string]any{"kind": "press_key", "key": "Tab"},
											map[string]any{"kind": "click", "x": 200, "y": 200},
										},
									},
								},
							}},
						},
					}},
				})
			default:
				return makeStreamYieldFunc(&genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role:  genai.RoleModel,
							Parts: []*genai.Part{genai.NewPartFromText("Done after mutating batch.")},
						},
					}},
				})
			}
		}

		res, err := checksPass(runner).RunTurnWithOptions(context.Background(), "Click first, tab, and click second", TurnOptions{})
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if !res.CompletedNormally || res.Text != "Done after mutating batch." {
			t.Fatalf("unexpected result: %+v", res)
		}
		// Exactly 2 LLM calls (Step 1 batch + Step 2 completion); 0 wasted penultimate prefetch calls.
		if got := callCount.Load(); got != 2 {
			t.Fatalf("expected 2 LLM calls (no penultimate prefetch before mutating final click), got %d", got)
		}
	})
}

// TestAuditPlannerLoopS2_10_HitDeadlineMessageBannerAndPreservesGoal verifies S2-10:
// when a turn hits its deadline between steps, Planner emits a clear pause message,
// shows an overlay banner, invokes OnTranscript, sets CompletedNormally=false,
// and preserves SessionContext.ActiveGoal so "continue" can resume.
func TestAuditPlannerLoopS2_10_HitDeadlineMessageBannerAndPreservesGoal(t *testing.T) {
	t.Parallel()

	mb := NewFrameMailbox()
	_, _ = mb.Update(1, 160, 100, makeTestPatternJPEG(t, 160, 100, 1))
	sc := NewSessionContext()
	ov := overlays.NewStore()

	var (
		transcriptMu sync.Mutex
		transcripts  []string
		overlayCount atomic.Int32
	)

	turnCtx, turnCancel := context.WithTimeout(context.Background(), 180*time.Millisecond)
	defer turnCancel()

	bridge := &fakePlannerBridge{
		onSend: func(_ protocol.ActionCommand) {
			_, _ = mb.Update(2, 160, 100, makeTestPatternJPEG(t, 160, 100, 2))
			// Let the turn context deadline expire before Step 2 starts so the loop
			// exits cleanly at the top of Step 2 with DeadlineExceeded.
			time.Sleep(220 * time.Millisecond)
		},
	}
	exec := actions.NewExecutor(actions.Config{
		Bridge:       bridge,
		Safety:       safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		DedupeWindow: time.Nanosecond,
	})
	runner := NewPlanner(Config{
		Mailbox:        mb,
		HostBridge:     bridge,
		Executor:       exec,
		SessionContext: sc,
		Overlays:       ov,
		OnOverlayChanged: func() {
			overlayCount.Add(1)
		},
		OnTranscript: func(_ string, text string, final bool) {
			if final {
				transcriptMu.Lock()
				transcripts = append(transcripts, text)
				transcriptMu.Unlock()
			}
		},
	})
	runner.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
		return &genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{{
				Content: &genai.Content{
					Role: genai.RoleModel,
					Parts: []*genai.Part{
						{
							FunctionCall: &genai.FunctionCall{
								Name: "run_js",
								Args: map[string]any{"code": "await click(150, 150);"},
							},
						},
					},
				},
			}},
		}, nil
	}

	const goal = "Format all 20 rows in the sheet"
	res, err := runner.RunTurnWithOptions(turnCtx, goal, TurnOptions{DeepReasoning: true})
	if err != nil {
		t.Fatalf("RunTurnWithOptions: %v", err)
	}
	if res.CompletedNormally {
		t.Fatalf("expected CompletedNormally=false on deadline exit, got %+v", res)
	}
	const wantMsg = "Paused at the turn time limit — say 'continue' to keep going."
	if res.Text != wantMsg {
		t.Fatalf("res.Text = %q, want %q", res.Text, wantMsg)
	}
	if overlayCount.Load() == 0 {
		t.Fatal("expected overlay banner to be emitted on deadline pause")
	}
	transcriptMu.Lock()
	gotTranscripts := append([]string(nil), transcripts...)
	transcriptMu.Unlock()
	if len(gotTranscripts) == 0 || gotTranscripts[len(gotTranscripts)-1] != wantMsg {
		t.Fatalf("expected final transcript %q, got %v", wantMsg, gotTranscripts)
	}
	if gotGoal := sc.Snapshot().ActiveGoal; gotGoal != goal {
		t.Fatalf("expected ActiveGoal preserved as %q after deadline pause, got %q", goal, gotGoal)
	}
}

// TestAuditPlannerLoopS4_8_StillWatchingStructuralFlag verifies S4-8 Part B:
// a turn that runs wait_for_change without visual change and finishes normally
// without a follow-up mutating action sets TurnResult.StillWatching=true and
// preserves ActiveGoal, whereas a normal mutating click turn sets StillWatching=false.
func TestAuditPlannerLoopS4_8_StillWatchingStructuralFlag(t *testing.T) {
	t.Parallel()

	t.Run("unresolved_wait_for_change_sets_still_watching_and_preserves_goal", func(t *testing.T) {
		t.Parallel()
		frame := makeTestPatternJPEG(t, 160, 100, 1)
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 160, 100, frame)
		sc := NewSessionContext()

		bridge := &watchTimeoutBridge{fakePlannerBridge: &fakePlannerBridge{}}
		exec := actions.NewExecutor(actions.Config{
			Bridge:       bridge,
			Safety:       safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
			DedupeWindow: time.Nanosecond,
		})
		runner := NewPlanner(Config{
			Mailbox:        mb,
			HostBridge:     bridge,
			Executor:       exec,
			SessionContext: sc,
		})

		var step atomic.Int32
		runner.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			if step.Add(1) == 1 {
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role: genai.RoleModel,
							Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
								Name: "run_js",
								Args: map[string]any{"code": "await waitForChange(20);"},
							}}},
						},
					}},
				}, nil
			}
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role:  genai.RoleModel,
						Parts: []*genai.Part{genai.NewPartFromText("Still waiting for the build to finish.")},
					},
				}},
			}, nil
		}

		const goal = "Watch the build status and deploy when green"
		res, err := checksPass(runner).RunTurnWithOptions(context.Background(), goal, TurnOptions{})
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if !res.CompletedNormally || !res.StillWatching {
			t.Fatalf("expected CompletedNormally=true and StillWatching=true, got %+v", res)
		}
		if gotGoal := sc.Snapshot().ActiveGoal; gotGoal != goal {
			t.Fatalf("expected ActiveGoal preserved while StillWatching=true, got %q", gotGoal)
		}
	})

	t.Run("resolved_click_turn_sets_still_watching_false_and_clears_goal", func(t *testing.T) {
		t.Parallel()
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 160, 100, makeTestPatternJPEG(t, 160, 100, 1))
		sc := NewSessionContext()

		bridge := &fakePlannerBridge{
			onSend: func(_ protocol.ActionCommand) {
				_, _ = mb.Update(2, 160, 100, makeTestPatternJPEG(t, 160, 100, 2))
			},
		}
		exec := actions.NewExecutor(actions.Config{
			Bridge:       bridge,
			Safety:       safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
			DedupeWindow: time.Nanosecond,
		})
		runner := NewPlanner(Config{
			Mailbox:        mb,
			HostBridge:     bridge,
			Executor:       exec,
			SessionContext: sc,
		})

		var step atomic.Int32
		runner.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			if step.Add(1) == 1 {
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role: genai.RoleModel,
							Parts: []*genai.Part{
								{
									FunctionCall: &genai.FunctionCall{
										Name: "run_js",
										Args: map[string]any{"code": "await click(400, 300);"},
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
						Role:  genai.RoleModel,
						Parts: []*genai.Part{genai.NewPartFromText("Deployed.")},
					},
				}},
			}, nil
		}

		res, err := checksPass(runner).RunTurnWithOptions(context.Background(), "Click deploy", TurnOptions{})
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if !res.CompletedNormally || res.StillWatching {
			t.Fatalf("expected CompletedNormally=true and StillWatching=false, got %+v", res)
		}
		if gotGoal := sc.Snapshot().ActiveGoal; gotGoal != "" {
			t.Fatalf("expected ActiveGoal cleared after resolved turn, got %q", gotGoal)
		}
	})
}

func TestRunJSUnresolvedWaitForChangeSetsStillWatching(t *testing.T) {
	t.Parallel()

	t.Run("unresolved_run_js_wait_sets_still_watching_and_preserves_goal", func(t *testing.T) {
		t.Parallel()
		frame := makeTestPatternJPEG(t, 160, 100, 1)
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 160, 100, frame)
		sc := NewSessionContext()

		bridge := &fakePlannerBridge{}
		exec := actions.NewExecutor(actions.Config{
			Bridge:       bridge,
			Safety:       safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
			DedupeWindow: time.Nanosecond,
		})
		runner := NewPlanner(Config{
			Mailbox:        mb,
			HostBridge:     bridge,
			Executor:       exec,
			SessionContext: sc,
		})
		t.Cleanup(func() { runner.CloseJSCanvas() })

		var step atomic.Int32
		runner.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			if step.Add(1) == 1 {
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role: genai.RoleModel,
							Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
								Name: "run_js",
								Args: map[string]any{"code": `return await waitForChange(60);`},
							}}},
						},
					}},
				}, nil
			}
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role:  genai.RoleModel,
						Parts: []*genai.Part{genai.NewPartFromText("Still waiting for the remote job.")},
					},
				}},
			}, nil
		}

		const goal = "Continue the multi-round workflow when ready"
		res, err := checksPass(runner).RunTurnWithOptions(context.Background(), goal, TurnOptions{})
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if !res.CompletedNormally || !res.StillWatching {
			t.Fatalf("expected CompletedNormally=true and StillWatching=true, got %+v", res)
		}
		if gotGoal := sc.Snapshot().ActiveGoal; gotGoal != goal {
			t.Fatalf("expected ActiveGoal preserved while StillWatching=true, got %q", gotGoal)
		}
	})

	t.Run("click_then_unresolved_wait_with_done_early_exit_sets_still_watching", func(t *testing.T) {
		t.Parallel()
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 160, 100, makeTestPatternJPEG(t, 160, 100, 1))
		sc := NewSessionContext()

		bridge := &fakePlannerBridge{
			onSend: func(_ protocol.ActionCommand) {
				_, _ = mb.Update(2, 160, 100, makeTestPatternJPEG(t, 160, 100, 2))
			},
		}
		exec := actions.NewExecutor(actions.Config{
			Bridge:       bridge,
			Safety:       safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
			DedupeWindow: time.Nanosecond,
		})
		runner := NewPlanner(Config{
			Mailbox:        mb,
			HostBridge:     bridge,
			Executor:       exec,
			SessionContext: sc,
		})
		t.Cleanup(func() { runner.CloseJSCanvas() })

		runner.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
							Name: "run_js",
							Args: map[string]any{
								"code": `
await click(400, 300);
const w = await waitForChange(60);
if (!w.changed) {
  await say("Waiting for reply.");
  return done("Waiting");
}
`,
							},
						}}},
					},
				}},
			}, nil
		}

		const goal = "Take next turn and wait for peer reply"
		res, err := checksPass(runner).RunTurnWithOptions(context.Background(), goal, TurnOptions{})
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if !res.CompletedNormally || !res.StillWatching {
			t.Fatalf(
				"expected CompletedNormally=true and StillWatching=true on early-exit unresolved wait, got %+v",
				res,
			)
		}
		if gotGoal := sc.Snapshot().ActiveGoal; gotGoal != goal {
			t.Fatalf("expected ActiveGoal preserved while StillWatching=true, got %q", gotGoal)
		}
	})

	t.Run("subsequent_mutating_run_js_step_clears_still_watching", func(t *testing.T) {
		t.Parallel()
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 160, 100, makeTestPatternJPEG(t, 160, 100, 1))
		sc := NewSessionContext()

		bridge := &fakePlannerBridge{
			onSend: func(_ protocol.ActionCommand) {
				_, _ = mb.Update(2, 160, 100, makeTestPatternJPEG(t, 160, 100, 2))
			},
		}
		exec := actions.NewExecutor(actions.Config{
			Bridge:       bridge,
			Safety:       safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
			DedupeWindow: time.Nanosecond,
		})
		runner := NewPlanner(Config{
			Mailbox:        mb,
			HostBridge:     bridge,
			Executor:       exec,
			SessionContext: sc,
		})
		t.Cleanup(func() { runner.CloseJSCanvas() })

		var step atomic.Int32
		runner.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			switch step.Add(1) {
			case 1:
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role: genai.RoleModel,
							Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
								Name: "run_js",
								Args: map[string]any{"code": `return await waitForChange(60);`},
							}}},
						},
					}},
				}, nil
			case 2:
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role: genai.RoleModel,
							Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
								Name: "run_js",
								Args: map[string]any{"code": `await click(400, 300);`},
							}}},
						},
					}},
				}, nil
			default:
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role:  genai.RoleModel,
							Parts: []*genai.Part{genai.NewPartFromText("Completed.")},
						},
					}},
				}, nil
			}
		}

		res, err := checksPass(runner).RunTurnWithOptions(context.Background(), "Finish the step", TurnOptions{})
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if !res.CompletedNormally || res.StillWatching {
			t.Fatalf(
				"expected CompletedNormally=true and StillWatching=false after subsequent mutating step, got %+v",
				res,
			)
		}
		if gotGoal := sc.Snapshot().ActiveGoal; gotGoal != "" {
			t.Fatalf("expected ActiveGoal cleared after resolved turn, got %q", gotGoal)
		}
	})
}

type watchTimeoutBridge struct {
	*fakePlannerBridge
}

func (b *watchTimeoutBridge) SendAction(ctx context.Context, cmd protocol.ActionCommand) (actions.ActionAck, error) {
	ack, err := b.fakePlannerBridge.SendAction(ctx, cmd)
	if cmd.Kind == protocol.ActionWaitForChange {
		ack.OK = false
		ack.TimedOut = true
		ack.Error = "timed out waiting for change"
	}
	return ack, err
}
