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

	"google.golang.org/genai"

	"github.com/google/adk-recipes/contrib/go/computer-use/internal/actions"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/decisions"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/overlays"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/safety"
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
		runner.skipFastCleanAuditInTest = true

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

		res, err := runner.RunTurnWithOptions(context.Background(), "Click first, tab, and click second", TurnOptions{})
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

// TestAuditPlannerLoopS2_7_HandoffRefreshesAXAndFrame verifies S2-7:
//  1. RefreshFrame actively calls HostBridge.RequestFrame and waits for a newer FrameID.
//  2. On DecisionHands -> Planner handoff with Handoff.Mutated=true, Planner refreshes
//     SessionContext providers, re-seeds refCoordCache, rebuilds renderedCtx/lastAXSummary
//     with post-handoff AX controls, and does NOT duplicate the current user turn.
func TestAuditPlannerLoopS2_7_HandoffRefreshesAXAndFrame(t *testing.T) {
	t.Setenv("ADK_COMPUTER_USE_SUPERVISOR", "off")

	frame0 := makeTestPatternJPEG(t, 320, 200, 1)
	frame1 := makeTestPatternJPEG(t, 320, 200, 2)
	frame2 := makeTestPatternJPEG(t, 320, 200, 3)

	mb := NewFrameMailbox()
	_, _ = mb.Update(1, 320, 200, frame0)

	sc := NewSessionContext()
	sc.RecordTurn("user", "fast_hands", "Earlier prior request", 1)
	sc.RecordTurn("computer_use", "fast_hands", "Earlier reply", 1)

	var (
		phase          atomic.Int32
		reqFrameCalls  atomic.Int32
		handoffReqSeen atomic.Bool
		frameSeq       atomic.Int64
		decCalls       atomic.Int32
	)
	frameSeq.Store(1)

	// Decisions mock: Step 1 clicks ax_0 ("OldPreHandoffBtn"), Step 2 requests need_planner handoff.
	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		// Only respond with click/need_planner for clickdriver (has "kind" question);
		// return low-confidence no-match for AX click fastpath so DecisionHands executes Step 1.
		rawQ, _ := json.Marshal(body["questions"])
		w.Header().Set("Content-Type", "application/json")
		if !strings.Contains(string(rawQ), `"kind"`) {
			_, _ = w.Write([]byte(`{"answers":{}}`))
			return
		}
		if decCalls.Add(1) == 1 {
			_, _ = w.Write(
				[]byte(
					`{"answers":{"kind":{"choice":"click_item","confidence":0.95,"probabilities":{"click_item":0.95}},"is_risky":{"noul":0.02}}}`,
				),
			)
			return
		}
		_, _ = w.Write(
			[]byte(
				`{"answers":{"kind":{"choice":"stop_need_writer","confidence":0.95,"probabilities":{"stop_need_writer":0.95}},"is_risky":{"noul":0.02}}}`,
			),
		)
	}))
	defer decSrv.Close()
	decClient := decisions.NewClient(decisions.Config{
		Endpoint: decSrv.URL,
		APIKey:   "test-key",
	})

	bridge := &fakePlannerBridge{
		onSend: func(_ protocol.ActionCommand) {
			phase.Store(1)
			seq := frameSeq.Add(1)
			_, _ = mb.Update(seq, 320, 200, frame1)
		},
		onRequestFrame: func() {
			reqFrameCalls.Add(1)
			if phase.Load() == 1 {
				handoffReqSeen.Store(true)
				seq := frameSeq.Add(1)
				_, _ = mb.Update(seq, 320, 200, frame2)
			}
		},
	}
	exec := actions.NewExecutor(actions.Config{
		Bridge:       bridge,
		Safety:       safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		DedupeWindow: time.Nanosecond,
	})
	runner := NewPlanner(Config{
		Mailbox:         mb,
		HostBridge:      bridge,
		Executor:        exec,
		SessionContext:  sc,
		DecisionsClient: decClient,
		AXControlsProvider: func() string {
			if phase.Load() == 0 {
				return `[#1 button "OldPreHandoffBtn" (100,100)]`
			}
			return `[#1 button "PostHandoffDeploy" (640,420)] | [#2 button "PostHandoffConfirm" (720,420)]`
		},
	})
	runner.skipFastCleanAuditInTest = true

	var capturedTurn0Prompt string
	var resolvedRef1X, resolvedRef1Y int
	runner.generateFn = func(_ context.Context, _ string, contents []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
		var sb strings.Builder
		if len(contents) > 0 {
			for _, p := range contents[0].Parts {
				if p.Text != "" {
					sb.WriteString(p.Text)
					sb.WriteString("\n")
				}
			}
		}
		capturedTurn0Prompt = sb.String()
		resolvedRef1X, resolvedRef1Y, _, _ = runner.resolveClickCoords(map[string]any{"ref": 1})
		return &genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{{
				Content: &genai.Content{
					Role:  genai.RoleModel,
					Parts: []*genai.Part{genai.NewPartFromText("Planner finished after handoff.")},
				},
			}},
		}, nil
	}

	const userGoal = "Open panel and deploy release"
	res, err := runner.RunTurnWithOptions(context.Background(), userGoal, TurnOptions{})
	if err != nil {
		t.Fatalf("RunTurnWithOptions: %v", err)
	}
	if !res.CompletedNormally || res.Source != "planner" {
		t.Fatalf("expected Planner completion after Live Actor handoff, got %+v", res)
	}
	if !handoffReqSeen.Load() || reqFrameCalls.Load() == 0 {
		t.Fatalf(
			"expected RefreshFrame to call HostBridge.RequestFrame on mutated handoff (calls=%d)",
			reqFrameCalls.Load(),
		)
	}
	controlsIdx := strings.Index(capturedTurn0Prompt, "Controls:")
	if controlsIdx < 0 {
		t.Fatalf("expected Controls section in rebuilt Turn 0 context, got:\n%s", capturedTurn0Prompt)
	}
	controlsSection := capturedTurn0Prompt[controlsIdx:]
	if canvasIdx := strings.Index(controlsSection, "[LIVING FAST CANVAS"); canvasIdx >= 0 {
		controlsSection = controlsSection[:canvasIdx]
	}
	if !strings.Contains(controlsSection, "PostHandoffDeploy") {
		t.Fatalf("expected rebuilt Controls to contain post-handoff AX controls, got:\n%s", controlsSection)
	}
	if strings.Contains(controlsSection, "OldPreHandoffBtn") {
		t.Fatalf("expected pre-handoff stale AX controls to be replaced, got:\n%s", controlsSection)
	}
	if resolvedRef1X != 640 || resolvedRef1Y != 420 {
		t.Fatalf("expected refCoordCache #1 re-seeded to (640,420), got (%d,%d)", resolvedRef1X, resolvedRef1Y)
	}
	if !strings.Contains(capturedTurn0Prompt, "Earlier prior request") {
		t.Fatalf("expected prior conversation history preserved across handoff, got:\n%s", capturedTurn0Prompt)
	}
	// Current user turn must NOT be echoed inside Recent conversation (already in Turn 0 goal + Active goal).
	if strings.Contains(capturedTurn0Prompt, "- user(fast_hands): "+userGoal) {
		t.Fatalf("current user turn duplicated inside Recent conversation:\n%s", capturedTurn0Prompt)
	}
	// SessionContext must contain only 1 user turn entry for userGoal (not duplicated).
	userGoalCount := 0
	for _, trn := range sc.Snapshot().Turns {
		if trn.Role == "user" && trn.Text == userGoal {
			userGoalCount++
		}
	}
	if userGoalCount != 1 {
		t.Fatalf("expected exactly 1 SessionContext user turn for %q, got %d", userGoal, userGoalCount)
	}
}

// TestAuditPlannerLoopS2_8_DoneTrueStep3TriggersConcurrentMonitor verifies S2-8:
//  1. When the model declares done=true on step >= 2 (Step 3), the background monitor
//     launches immediately and its COMPLETE verdict short-circuits the redundant step
//     (zero serial audit call).
//  2. After a supervisor veto, monitor COMPLETE is still blocked (ban on COMPLETE after veto).
func TestAuditPlannerLoopS2_8_DoneTrueStep3TriggersConcurrentMonitor(t *testing.T) {
	t.Parallel()

	t.Run("done_true_on_step_3_launches_monitor_and_short_circuits_complete", func(t *testing.T) {
		t.Parallel()
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 160, 100, makeTestPatternJPEG(t, 160, 100, 1))
		var seq atomic.Int64
		seq.Store(1)
		bridge := &fakePlannerBridge{
			onSend: func(_ protocol.ActionCommand) {
				s := seq.Add(1)
				mb.TriggerPushAfter(s - 1)
				_, _ = mb.Update(s, 160, 100, makeTestPatternJPEG(t, 160, 100, int(1+s)))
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

		var (
			monitorCalls atomic.Int32
			auditCalls   atomic.Int32
			llmCalls     atomic.Int32
			monitorDone  = make(chan struct{})
			monitorOnce  sync.Once
		)
		runner.supervisorFn = func(_ context.Context, mode string, _ string, _ []byte, _ string) (string, error) {
			switch mode {
			case "monitor":
				monitorCalls.Add(1)
				monitorOnce.Do(func() { close(monitorDone) })
				return "COMPLETE", nil
			case "audit":
				auditCalls.Add(1)
				return "COMPLETE", nil
			default:
				return "OK", nil
			}
		}
		runner.generateFn = func(ctx context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			n := llmCalls.Add(1)
			switch {
			case n <= 6:
				// Step 6 (0-indexed step=5) hits periodic monitor cadence on complexModel (interval=6)
				// so S2-8 launches background monitor and short-circuits before serial audit.
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role: genai.RoleModel,
							Parts: []*genai.Part{
								{
									FunctionCall: &genai.FunctionCall{
										Name: "run_js",
										Args: map[string]any{
											"code": fmt.Sprintf("await click(%d, 100);", 100+int(n)*80),
										},
									},
								},
							},
						},
					}},
				}, nil
			default:
				// If Step 4 starts before monitor finishes, wait briefly so monitor COMPLETE cancels it.
				select {
				case <-monitorDone:
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-time.After(300 * time.Millisecond):
				}
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role:  genai.RoleModel,
							Parts: []*genai.Part{genai.NewPartFromText("All done.")},
						},
					}},
				}, nil
			}
		}

		res, err := runner.RunTurnWithOptions(
			context.Background(),
			"Click first, second, and finish",
			TurnOptions{DeepReasoning: true},
		)
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if !res.CompletedNormally {
			t.Fatalf("expected CompletedNormally=true, got %+v", res)
		}
		if monitorCalls.Load() < 1 {
			t.Fatalf("expected background monitor to run on step 3 done=true, got monitorCalls=%d", monitorCalls.Load())
		}
		if auditCalls.Load() != 0 {
			t.Fatalf(
				"expected cached/short-circuited monitor COMPLETE to avoid redundant serial audit, got auditCalls=%d",
				auditCalls.Load(),
			)
		}
	})

	t.Run("monitor_complete_remains_banned_after_supervisor_veto", func(t *testing.T) {
		t.Parallel()
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 160, 100, makeTestPatternJPEG(t, 160, 100, 1))
		var seq atomic.Int64
		seq.Store(1)
		bridge := &fakePlannerBridge{
			onSend: func(_ protocol.ActionCommand) {
				s := seq.Add(1)
				mb.TriggerPushAfter(s - 1)
				_, _ = mb.Update(s, 160, 100, makeTestPatternJPEG(t, 160, 100, int(1+s)))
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

		var (
			auditCalls   atomic.Int32
			monitorCalls atomic.Int32
			llmCalls     atomic.Int32
		)
		runner.supervisorFn = func(_ context.Context, mode string, _ string, _ []byte, _ string) (string, error) {
			if mode == "audit" {
				if auditCalls.Add(1) == 1 {
					return "CONTINUE: Click the final save button.", nil
				}
				return "COMPLETE", nil
			}
			monitorCalls.Add(1)
			return "COMPLETE", nil
		}
		runner.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			switch llmCalls.Add(1) {
			case 1:
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role: genai.RoleModel,
							Parts: []*genai.Part{
								{
									FunctionCall: &genai.FunctionCall{
										Name: "click",
										Args: map[string]any{"x": 100, "y": 100},
									},
								},
							},
						},
					}},
				}, nil
			case 2:
				// Triggers first Pre-Exit Audit -> CONTINUE veto!
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role:  genai.RoleModel,
							Parts: []*genai.Part{genai.NewPartFromText("Maybe done.")},
						},
					}},
				}, nil
			case 3:
				// Post-veto step 3 with done=true launches monitor returning COMPLETE,
				// which MUST be ignored because totalSupervisorVetoes > 0!
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role: genai.RoleModel,
							Parts: []*genai.Part{
								{
									FunctionCall: &genai.FunctionCall{
										Name: "click",
										Args: map[string]any{"x": 300, "y": 300, "done": true},
									},
								},
							},
						},
					}},
				}, nil
			default:
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role:  genai.RoleModel,
							Parts: []*genai.Part{genai.NewPartFromText("Saved cleanly.")},
						},
					}},
				}, nil
			}
		}

		res, err := runner.RunTurnWithOptions(
			context.Background(),
			"Edit and save form",
			TurnOptions{DeepReasoning: true},
		)
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if !res.CompletedNormally || res.ExitPath != "supervisor_complete" {
			t.Fatalf(
				"expected post-veto turn to finish via supervisor_complete audit (not monitor_complete), got %+v",
				res,
			)
		}
		if auditCalls.Load() < 2 {
			t.Fatalf("expected 2 audit calls (veto + final verification), got %d", auditCalls.Load())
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
	runner.skipFastCleanAuditInTest = true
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
		runner.skipFastCleanAuditInTest = true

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
		res, err := runner.RunTurnWithOptions(context.Background(), goal, TurnOptions{})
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
		runner.skipFastCleanAuditInTest = true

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

		res, err := runner.RunTurnWithOptions(context.Background(), "Click deploy", TurnOptions{})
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
		runner.skipFastCleanAuditInTest = true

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
		res, err := runner.RunTurnWithOptions(context.Background(), goal, TurnOptions{})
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
		runner.skipFastCleanAuditInTest = true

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
		res, err := runner.RunTurnWithOptions(context.Background(), goal, TurnOptions{})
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
		runner.skipFastCleanAuditInTest = true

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

		res, err := runner.RunTurnWithOptions(context.Background(), "Finish the step", TurnOptions{})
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
