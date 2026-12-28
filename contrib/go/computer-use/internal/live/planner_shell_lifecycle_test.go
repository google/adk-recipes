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
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/genai"

	"github.com/google/adk-recipes/contrib/go/computer-use/internal/actions"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/decisions"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/decisions/clickdriver"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/host/cdp"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/jscanvas"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/safety"
)

func TestRoutineModalStageWithoutWaitEvidenceDoesNotConfirmDone(t *testing.T) {
	rig := newPostJSChokepointTestRig(t, func(_ int, _ map[string]any, _ string) map[string]any {
		return map[string]any{
			"kind": map[string]any{
				"choice":        "stop_need_writer",
				"probabilities": map[string]float64{"stop_need_writer": 0.91},
			},
			"is_risky":            map[string]any{"noul": 0.01},
			"needs_verbal_answer": map[string]any{"noul": 0.02},
		}
	})

	var models []string
	rig.planner.generateFn = func(_ context.Context, model string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
		models = append(models, model)
		if len(models) == 1 {
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{
					Role: genai.RoleModel,
					Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
						Name: "run_js",
						Args: map[string]any{
							"code": strings.Join([]string{
								"// PLAN: Configure account settings",
								"// @stage:dismiss_cookie [risk=low] [repeatable=2] when: cookie popup visible",
								"// await click(500, 500);",
								"await click(120, 120);",
								`await say("All configured!");`,
								"done();",
							}, "\n"),
							"done": true,
						},
					}}},
				}}},
			}, nil
		}
		return &genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{{Content: &genai.Content{
				Role:  genai.RoleModel,
				Parts: []*genai.Part{genai.NewPartFromText("Finished real work on Helium.")},
			}}},
		}, nil
	}

	res, err := rig.planner.RunTurnWithOptions(context.Background(), "Configure all account settings", TurnOptions{
		PrecomputedDecision: &clickdriver.ClickPrediction{Action: "need_planner"},
	})
	if err != nil {
		t.Fatalf("RunTurnWithOptions: %v", err)
	}
	want := []string{FlashLiteMiddleModel, DefaultComplexModel}
	if !slices.Equal(models, want) {
		t.Fatalf(
			"models = %v, want %v (routine modal stage without wait evidence must NOT turn false done into ConfirmedDone)",
			models,
			want,
		)
	}
	if res.StillWatching {
		t.Fatalf("res.StillWatching = true, want false")
	}
}

func TestDeepReasoningNeverFastExitsPostJSChokepoint(t *testing.T) {
	rig := newPostJSChokepointTestRig(t, func(_ int, _ map[string]any, _ string) map[string]any {
		return map[string]any{
			"kind":                map[string]any{"choice": "done", "probabilities": map[string]float64{"done": 0.96}},
			"is_risky":            map[string]any{"noul": 0.01},
			"needs_verbal_answer": map[string]any{"noul": 0.01},
		}
	})

	var llmSteps atomic.Int32
	rig.planner.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
		if llmSteps.Add(1) == 1 {
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{
					Role: genai.RoleModel,
					Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
						Name: "run_js",
						Args: map[string]any{
							"code": `await click(120, 120); done("Done");`,
							"done": true,
						},
					}}},
				}}},
			}, nil
		}
		return &genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{{Content: &genai.Content{
				Role:  genai.RoleModel,
				Parts: []*genai.Part{genai.NewPartFromText("Verified deep task on Step 2.")},
			}}},
		}, nil
	}

	res, err := rig.planner.RunTurnWithOptions(
		context.Background(),
		"Compare all rows and apply formatting",
		TurnOptions{
			DeepReasoning:       true,
			PrecomputedDecision: &clickdriver.ClickPrediction{Action: "need_planner"},
		},
	)
	if err != nil {
		t.Fatalf("RunTurnWithOptions: %v", err)
	}
	if llmSteps.Load() != 2 || res.ExitPath == "post_js_chokepoint_done" {
		t.Fatalf("expected DeepReasoning turn to skip post-JS fast exit, got steps=%d res=%+v", llmSteps.Load(), res)
	}
}

func TestFlashLiteHonestyGateFailClosedAndTextOnlyExit(t *testing.T) {
	t.Setenv("ADK_COMPUTER_USE_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_PLANNER_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_COMPLEX_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_START_COMPLEX", "")
	t.Setenv("ADK_COMPUTER_USE_FLASH_LITE_MIDDLE", "")

	t.Run("verifier_error_fails_closed_and_escalates_to_helium", func(t *testing.T) {
		errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "service unavailable", http.StatusInternalServerError)
		}))
		defer errSrv.Close()

		r, _ := newFlashLiteMiddleTestPlanner(t, true)
		r.cfg.DecisionsClient = decisions.NewClient(decisions.Config{APIKey: "k", Endpoint: errSrv.URL})

		var models []string
		r.generateFn = func(_ context.Context, model string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			models = append(models, model)
			if len(models) == 1 {
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
							Name: "run_js",
							Args: map[string]any{
								"code": `await click(120, 100); done("Done");`,
								"done": true,
							},
						}}},
					}}},
				}, nil
			}
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{
					Role:  genai.RoleModel,
					Parts: []*genai.Part{genai.NewPartFromText("Verified on Helium.")},
				}}},
			}, nil
		}

		res, err := r.RunTurnWithOptions(context.Background(), "Enable dark mode", TurnOptions{
			PrecomputedDecision: &clickdriver.ClickPrediction{Action: "need_planner"},
		})
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		want := []string{FlashLiteMiddleModel, DefaultComplexModel}
		if !slices.Equal(models, want) || res.Model != DefaultComplexModel {
			t.Fatalf("models=%v res.Model=%q, want fail-closed escalation %v", models, res.Model, want)
		}
	})

	t.Run("nil_verifier_fails_closed_when_not_skipped_in_test", func(t *testing.T) {
		r, _ := newFlashLiteMiddleTestPlanner(t, true)
		r.skipFastCleanAuditInTest = false
		r.cfg.DecisionsClient = nil

		var models []string
		r.generateFn = func(_ context.Context, model string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			models = append(models, model)
			if len(models) == 1 {
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
							Name: "run_js",
							Args: map[string]any{
								"code": `await click(120, 100); done("Done");`,
								"done": true,
							},
						}}},
					}}},
				}, nil
			}
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{
					Role:  genai.RoleModel,
					Parts: []*genai.Part{genai.NewPartFromText("Verified on Helium.")},
				}}},
			}, nil
		}

		res, err := r.RunTurnWithOptions(context.Background(), "Enable dark mode", TurnOptions{})
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		want := []string{FlashLiteMiddleModel, DefaultComplexModel}
		if !slices.Equal(models, want) || res.Model != DefaultComplexModel {
			t.Fatalf("models=%v res.Model=%q, want fail-closed escalation %v", models, res.Model, want)
		}
	})

	t.Run("flash_lite_text_only_exit_after_unverified_mutation_escalates_on_incomplete", func(t *testing.T) {
		var decCalls atomic.Int32
		decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			n := decCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			if n == 1 {
				// Simulate post-JS chokepoint error so prevStepPostJSEvaluated == false.
				http.Error(w, "temporary error", http.StatusServiceUnavailable)
				return
			}
			// Step 2 text-only exit verification says goal NOT achieved.
			_, _ = w.Write(
				[]byte(
					`{"answers":{"goal_visibly_achieved":{"noul":0.15},"action_missed_or_no_effect":{"noul":0.80},"needs_stronger_model":{"noul":0.85}}}`,
				),
			)
		}))
		defer decSrv.Close()

		r, _ := newFlashLiteMiddleTestPlanner(t, true)
		r.cfg.DecisionsClient = decisions.NewClient(decisions.Config{APIKey: "k", Endpoint: decSrv.URL})

		var models []string
		r.generateFn = func(_ context.Context, model string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			models = append(models, model)
			switch len(models) {
			case 1:
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
							Name: "run_js",
							Args: map[string]any{"code": `await click(120, 100);`},
						}}},
					}}},
				}, nil
			case 2:
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role:  genai.RoleModel,
						Parts: []*genai.Part{genai.NewPartFromText("All set!")},
					}}},
				}, nil
			default:
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role:  genai.RoleModel,
						Parts: []*genai.Part{genai.NewPartFromText("Completed on Helium.")},
					}}},
				}, nil
			}
		}

		res, err := r.RunTurnWithOptions(context.Background(), "Enable dark mode", TurnOptions{
			PrecomputedDecision: &clickdriver.ClickPrediction{Action: "need_planner"},
		})
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		want := []string{FlashLiteMiddleModel, FlashLiteMiddleModel, DefaultComplexModel}
		if !slices.Equal(models, want) || res.Model != DefaultComplexModel {
			t.Fatalf("models=%v res.Model=%q, want %v", models, res.Model, want)
		}
	})
}

func TestPostJSClickMinConfWhenStepDeclaredDoneAndVoiceOnlyNeedsReply(t *testing.T) {
	t.Run("step_declared_done_blocks_0_55_followup_click", func(t *testing.T) {
		rig := newPostJSChokepointTestRig(t, func(_ int, _ map[string]any, _ string) map[string]any {
			return map[string]any{
				"kind": map[string]any{
					"choice":        "click_item",
					"probabilities": map[string]float64{"click_item": 0.55},
				},
				"item":                map[string]any{"choice": "00", "probabilities": map[string]float64{"00": 0.99}},
				"is_risky":            map[string]any{"noul": 0.01},
				"needs_verbal_answer": map[string]any{"noul": 0.01},
			}
		})
		rig.insp.snap = cdp.DecisionDOMSnapshot{
			Items: []cdp.InspectedDOMItem{
				{
					Index:    0,
					Selector: "#toggle",
					Tag:      "button",
					Role:     "button",
					Text:     "Dark mode",
					X:        200,
					Y:        100,
					W:        80,
					H:        30,
				},
			},
			DOMHash: "dom-toggle-1",
		}

		var models []string
		rig.planner.generateFn = func(_ context.Context, model string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			models = append(models, model)
			if len(models) == 1 {
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
							Name: "run_js",
							Args: map[string]any{
								"code": `await click(200, 100); done("Toggled");`,
								"done": true,
							},
						}}},
					}}},
				}, nil
			}
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{
					Role:  genai.RoleModel,
					Parts: []*genai.Part{genai.NewPartFromText("Confirmed toggled.")},
				}}},
			}, nil
		}

		if _, err := rig.planner.RunTurnWithOptions(context.Background(), "Toggle dark mode", TurnOptions{
			BrowserInspector:    rig.insp,
			PrecomputedDecision: &clickdriver.ClickPrediction{Action: "need_planner"},
		}); err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if len(rig.bridge.cmds) != 1 {
			t.Fatalf(
				"expected 0.55 follow-up click blocked when StepDeclaredDone=true (want 1 click, got %d)",
				len(rig.bridge.cmds),
			)
		}
		want := []string{FlashLiteMiddleModel, DefaultComplexModel}
		if !slices.Equal(models, want) {
			t.Fatalf("models = %v, want %v", models, want)
		}
	})

	t.Run("voice_output_unspoken_done_sets_OnlyNeedsVerbalReply_without_RejectedPrematureDone", func(t *testing.T) {
		rig := newPostJSChokepointTestRig(t, func(_ int, _ map[string]any, _ string) map[string]any {
			return map[string]any{
				"kind": map[string]any{
					"choice":        "done",
					"probabilities": map[string]float64{"done": 0.94},
				},
				"is_risky":            map[string]any{"noul": 0.01},
				"needs_verbal_answer": map[string]any{"noul": 0.05},
			}
		})
		out := rig.planner.runPostJSChokepoint(context.Background(), postJSChokepointInput{
			Goal:              "Save file",
			StepModel:         FlashLiteMiddleModel,
			StepDeclaredDone:  true,
			AllOK:             true,
			AllowDoneFastExit: true,
			VoiceReplyNeeded:  true,
			HasGroundedReply:  false,
			InitialFrame:      makeTestJPEG(t, 320, 200, 3),
		})
		if !out.OnlyNeedsVerbalReply {
			t.Fatalf("expected OnlyNeedsVerbalReply=true, got %+v", out)
		}
		if out.RejectedPrematureDone || out.EscalateToComplex {
			t.Fatalf(
				"expected RejectedPrematureDone=false EscalateToComplex=false for unspoken voice done, got %+v",
				out,
			)
		}
	})
}

func TestMinorsEnvPinHandoffsAndVisualChangedPrecedence(t *testing.T) {
	t.Run("explicit_gemini_helium_env_pin_skips_flash_lite", func(t *testing.T) {
		t.Setenv("ADK_COMPUTER_USE_MODEL", "")
		t.Setenv("ADK_COMPUTER_USE_PLANNER_MODEL", DefaultComplexModel)
		t.Setenv("ADK_COMPUTER_USE_COMPLEX_MODEL", "")
		t.Setenv("ADK_COMPUTER_USE_START_COMPLEX", "")
		t.Setenv("ADK_COMPUTER_USE_FLASH_LITE_MIDDLE", "1")

		r, _ := newFlashLiteMiddleTestPlanner(t, true)
		var gotModel string
		r.generateFn = func(_ context.Context, model string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			gotModel = model
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{
					Role:  genai.RoleModel,
					Parts: []*genai.Part{genai.NewPartFromText("Done on pinned Helium.")},
				}}},
			}, nil
		}
		if _, err := r.RunTurnWithOptions(context.Background(), "Click open", TurnOptions{}); err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if gotModel != DefaultComplexModel {
			t.Fatalf("gotModel = %q, want pinned %q", gotModel, DefaultComplexModel)
		}
	})

	for _, reason := range []string{"risky_boundary", "dead_click_stall", "repeat_click_cycle"} {
		t.Run("handoff_"+reason+"_skips_flash_lite", func(t *testing.T) {
			t.Setenv("ADK_COMPUTER_USE_MODEL", "")
			t.Setenv("ADK_COMPUTER_USE_PLANNER_MODEL", "")
			t.Setenv("ADK_COMPUTER_USE_COMPLEX_MODEL", "")
			t.Setenv("ADK_COMPUTER_USE_START_COMPLEX", "")
			t.Setenv("ADK_COMPUTER_USE_FLASH_LITE_MIDDLE", "1")

			r, _ := newFlashLiteMiddleTestPlanner(t, true)
			var gotModel string
			r.generateFn = func(_ context.Context, model string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
				gotModel = model
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role:  genai.RoleModel,
						Parts: []*genai.Part{genai.NewPartFromText("Handled on Helium.")},
					}}},
				}, nil
			}
			pt := r.PrepareTurn(context.Background(), "Click target", TurnOptions{})
			defer pt.Cleanup()
			req := pt.Req
			req.Handoff = &liveActorHandoffError{Reason: reason}
			if _, err := pt.HeliumFn(req); err != nil {
				t.Fatalf("HeliumFn: %v", err)
			}
			if gotModel != DefaultComplexModel {
				t.Fatalf("handoff(%s) started on %q, want %q", reason, gotModel, DefaultComplexModel)
			}
		})
	}
}

func TestCancelledParentDoesNotEvictNewerTurnAndEmptySpecDoesNotBlock(t *testing.T) {
	t.Run("cancelled_parentCtx_never_evicts_active_turn", func(t *testing.T) {
		r, _ := newFlashLiteMiddleTestPlanner(t, true)
		activeCtx, activeCancel := context.WithCancel(context.Background())
		defer activeCancel()
		ptNew := r.PrepareTurn(activeCtx, "New active turn", TurnOptions{})
		defer ptNew.Cleanup()
		if ptNew.Immediate {
			t.Fatalf("expected non-immediate newer turn, got %+v", ptNew)
		}

		staleCtx, staleCancel := context.WithCancel(context.Background())
		staleCancel()
		ptOld := r.PrepareTurn(staleCtx, "Cancelled older turn", TurnOptions{})
		defer ptOld.Cleanup()
		if !ptOld.Immediate || !ptOld.EarlyResult.Cancelled {
			t.Fatalf("expected immediate cancelled PreparedTurn, got %+v", ptOld)
		}
		if ptNew.Req.Ctx.Err() != nil {
			t.Fatalf("cancelled older PrepareTurn evicted newer active turn: err=%v", ptNew.Req.Ctx.Err())
		}
	})

	t.Run(
		"empty_speculative_response_skips_OnSpeculativeActionReady_and_does_not_block_CommitGate",
		func(t *testing.T) {
			r, _ := newFlashLiteMiddleTestPlanner(t, true)
			r.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role:  genai.RoleModel,
						Parts: []*genai.Part{{Text: "thinking...", Thought: true}},
					}}},
				}, nil
			}

			var readyFired atomic.Bool
			pendingGate := NewTurnCommitGate() // intentionally never approved/rejected!
			doneCh := make(chan error, 1)
			go func() {
				_, err := r.RunTurnWithOptions(context.Background(), "Click submit", TurnOptions{
					SkipDecisionGate: true,
					CommitGate:       pendingGate,
					OnSpeculativeActionReady: func() {
						readyFired.Store(true)
					},
				})
				doneCh <- err
			}()

			select {
			case err := <-doneCh:
				if err != nil {
					t.Fatalf("unexpected error on empty speculative response: %v", err)
				}
			case <-time.After(2 * time.Second):
				pendingGate.Reject("test_timeout")
				t.Fatal("empty speculative response blocked on pending CommitGate")
			}
			if readyFired.Load() {
				t.Fatal("OnSpeculativeActionReady must NOT fire on empty/thought-only Step-1 response")
			}
		},
	)
}

func TestTryProactiveCanvasTickWithOptionsGuardsAndErrors(t *testing.T) {
	t.Run("stillIdle_false_aborts_before_ApplyDecision_with_context_Canceled", func(t *testing.T) {
		var decCalls atomic.Int32
		decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			decCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"answers": map[string]any{
					"is_risky":     map[string]any{"noul": 0.01},
					"slot_applies": map[string]any{"noul": 0.95},
				},
			})
		}))
		defer decSrv.Close()

		r, mb := newFlashLiteMiddleTestPlanner(t, true)
		r.cfg.DecisionsClient = decisions.NewClient(decisions.Config{APIKey: "k", Endpoint: decSrv.URL})
		ctx := context.Background()
		if _, err := r.JSCanvas().RunOneShot(ctx, jscanvas.BlockSpec{
			Producer: jscanvas.ProducerPlanner,
			Code: `
// PLAN: Watch popup
// @stage:close_popup [risk=low] [repeatable=1] when: popup visible
// await click(300, 200);
return true;
`,
		}); err != nil {
			t.Fatalf("seed stage: %v", err)
		}

		// Explicit frameID=99 (different from mailbox FrameID=1) + stillIdle returning false!
		_, handled, err := r.TryProactiveCanvasTickWithOptions(
			ctx,
			"Watch popup",
			mb.Latest().JPEG,
			99,
			nil,
			func() bool { return false },
			true,
		)
		if handled || !errors.Is(err, context.Canceled) {
			t.Fatalf("expected handled=false err=context.Canceled, got handled=%v err=%v", handled, err)
		}
		if decCalls.Load() != 1 {
			t.Fatalf("expected 1 EvaluateCanvasTick call (disableHedge=true), got %d", decCalls.Load())
		}
		if !r.JSCanvas().HasRunnableStages() {
			t.Fatal("stage should NOT have been applied when stillIdle returned false")
		}
	})

	t.Run("api_429_returns_non_nil_error", func(t *testing.T) {
		decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "rate limited", http.StatusTooManyRequests)
		}))
		defer decSrv.Close()

		r, mb := newFlashLiteMiddleTestPlanner(t, true)
		r.cfg.DecisionsClient = decisions.NewClient(decisions.Config{APIKey: "k", Endpoint: decSrv.URL})
		ctx := context.Background()
		if _, err := r.JSCanvas().RunOneShot(ctx, jscanvas.BlockSpec{
			Producer: jscanvas.ProducerPlanner,
			Code: `
// PLAN: Watch popup
// @stage:close_popup [risk=low] [repeatable=1] when: popup visible
// await click(300, 200);
return true;
`,
		}); err != nil {
			t.Fatalf("seed stage: %v", err)
		}

		_, handled, err := r.TryProactiveCanvasTickWithOptions(ctx, "Watch popup", mb.Latest().JPEG, 42, nil, nil, true)
		if handled || err == nil {
			t.Fatalf("expected handled=false and non-nil error on HTTP 429, got handled=%v err=%v", handled, err)
		}
	})

	t.Run("uses_explicit_frameID_instead_of_mailbox_latest", func(t *testing.T) {
		decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"answers": map[string]any{
					"is_risky":     map[string]any{"noul": 0.01},
					"slot_applies": map[string]any{"noul": 0.96},
				},
			})
		}))
		defer decSrv.Close()

		r, mb := newFlashLiteMiddleTestPlanner(t, true)
		r.cfg.DecisionsClient = decisions.NewClient(decisions.Config{APIKey: "k", Endpoint: decSrv.URL})
		ctx := context.Background()
		if _, err := r.JSCanvas().RunOneShot(ctx, jscanvas.BlockSpec{
			Producer: jscanvas.ProducerPlanner,
			Code: `
// PLAN: Watch popup
// @stage:close_popup [risk=low] [repeatable=1] when: popup visible
// await click(300, 200);
return true;
`,
		}); err != nil {
			t.Fatalf("seed stage: %v", err)
		}
		// Advance mailbox to FrameID=50 while passing explicit stale frameID=1 after a commit at FrameID=10.
		_, _ = mb.Update(50, 320, 200, makeTestPatternJPEG(t, 160, 100, 50))
		// First commit at FrameID=10 succeeds.
		pick, handled, err := r.TryProactiveCanvasTickWithOptions(
			ctx,
			"Watch popup",
			mb.Latest().JPEG,
			10,
			nil,
			func() bool { return true },
			true,
		)
		if err != nil || !handled || !pick.Executed {
			t.Fatalf(
				"expected stage applied on explicit frameID=10, got pick=%+v handled=%v err=%v",
				pick,
				handled,
				err,
			)
		}
		// Re-arm a second stage and pass explicit older frameID=9 (even though mailbox is at 50!):
		// ApplyDecision MUST reject frameID=9 as stale instead of silently reading Mailbox.Latest().FrameID=50!
		if _, err := r.JSCanvas().RunOneShot(ctx, jscanvas.BlockSpec{
			Producer: jscanvas.ProducerPlanner,
			Code: `
// PLAN: Watch popup 2
// @stage:close_popup2 [risk=low] [repeatable=1] when: popup visible
// await click(300, 200);
return true;
`,
		}); err != nil {
			t.Fatalf("seed stage 2: %v", err)
		}
		_, handled2, err2 := r.TryProactiveCanvasTickWithOptions(
			ctx,
			"Watch popup 2",
			mb.Latest().JPEG,
			9,
			nil,
			func() bool { return true },
			true,
		)
		if handled2 || err2 == nil {
			t.Fatalf(
				"expected explicit stale frameID=9 rejected (not silently replaced by mailbox FrameID=50), got handled=%v err=%v",
				handled2,
				err2,
			)
		}
	})
}

func TestLastStageWatchedUnresolvedPropagatesStillWatching(t *testing.T) {
	rig := newPostJSChokepointTestRig(t, func(call int, _ map[string]any, _ string) map[string]any {
		if call == 1 {
			return map[string]any{
				"kind": map[string]any{
					"choice":        "run_slot",
					"probabilities": map[string]float64{"run_slot": 0.96},
				},
				"slot":                map[string]any{"choice": "a0", "probabilities": map[string]float64{"a0": 0.96}},
				"is_risky":            map[string]any{"noul": 0.01},
				"needs_verbal_answer": map[string]any{"noul": 0.01},
			}
		}
		return map[string]any{
			"kind":                map[string]any{"choice": "done", "probabilities": map[string]float64{"done": 0.95}},
			"is_risky":            map[string]any{"noul": 0.01},
			"needs_verbal_answer": map[string]any{"noul": 0.01},
		}
	})

	rig.planner.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
		return &genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{{Content: &genai.Content{
				Role: genai.RoleModel,
				Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
					Name: "run_js",
					Args: map[string]any{
						"code": strings.Join([]string{
							"// PLAN: Start build and wait",
							"// @stage:watch_build [risk=low] [repeatable=1] when: build started",
							"// await waitForChange(15);",
							`// await say("Watching build...");`,
							"// return done();",
							"await click(120, 120);",
						}, "\n"),
					},
				}}},
			}}},
		}, nil
	}

	res, err := rig.planner.RunTurnWithOptions(context.Background(), "Start build and wait", TurnOptions{
		PrecomputedDecision: &clickdriver.ClickPrediction{Action: "need_planner"},
	})
	if err != nil {
		t.Fatalf("RunTurnWithOptions: %v", err)
	}
	if !res.CompletedNormally || !res.StillWatching {
		t.Fatalf("expected hub stage UnresolvedWaitForChange to propagate StillWatching=true, got %+v", res)
	}
}

func TestVisualChangedBeforeHasVisualNoChangeDoesNotEscalateFlashLite(t *testing.T) {
	t.Setenv("ADK_COMPUTER_USE_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_PLANNER_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_COMPLEX_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_START_COMPLEX", "")
	t.Setenv("ADK_COMPUTER_USE_FLASH_LITE_MIDDLE", "1")

	r, mb := newFlashLiteMiddleTestPlanner(t, false)
	var clickN atomic.Int32
	if br, ok := r.cfg.HostBridge.(*fakePlannerBridge); ok {
		br.onSend = func(_ protocol.ActionCommand) {
			n := clickN.Add(1)
			if n == 1 {
				// Click 1: no visual change (same pattern seed=1).
				_, _ = mb.Update(int64(n+1), 320, 200, makeTestPatternJPEG(t, 160, 100, 1))
			} else {
				// Click 2: real visual change (distinct pattern seed=77).
				_, _ = mb.Update(int64(n+1), 320, 200, makeTestPatternJPEG(t, 160, 100, 77))
			}
		}
	}

	var models []string
	r.generateFn = func(_ context.Context, model string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
		models = append(models, model)
		if len(models) == 1 {
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{
					Role: genai.RoleModel,
					Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
						Name: "run_js",
						Args: map[string]any{"code": `await click(100, 100); await click(200, 100);`},
					}}},
				}}},
			}, nil
		}
		return &genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{{Content: &genai.Content{
				Role:  genai.RoleModel,
				Parts: []*genai.Part{genai.NewPartFromText("Done on Flash-Lite.")},
			}}},
		}, nil
	}

	res, err := r.RunTurnWithOptions(context.Background(), "Focus and click button", TurnOptions{})
	if err != nil {
		t.Fatalf("RunTurnWithOptions: %v", err)
	}
	want := []string{FlashLiteMiddleModel, FlashLiteMiddleModel}
	if !slices.Equal(models, want) || res.Model != FlashLiteMiddleModel {
		t.Fatalf(
			"models=%v res.Model=%q, want %v (VisualChanged must take precedence over HasVisualNoChange)",
			models,
			res.Model,
			want,
		)
	}
}

// TestRunShellTimeoutCeilings proves run_shell's opt-in timeout reaches the
// host inside the run_shell cap with a Go deadline of transport+14s, so Go never
// stops waiting before the host's kill (+3s) and the bridge's give-up (+8s).
func TestRunShellTimeoutCeilings(t *testing.T) {
	var (
		gotCmd protocol.ActionCommand
		sentAt time.Time
	)
	bridge := &fakePlannerBridge{onSend: func(cmd protocol.ActionCommand) {
		gotCmd, sentAt = cmd, time.Now()
	}}
	ta := NewPlanner(Config{Executor: actions.NewExecutor(actions.Config{
		Bridge: bridge,
		Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
	})})
	wm := &turnWorkingMemory{}
	cases := []struct {
		args          map[string]any
		wantTransport int
	}{
		{map[string]any{"command": "make", "timeout_s": 240}, 240},
		{map[string]any{"command": "make", "timeout_s": 241}, 240},
	}
	for _, tc := range cases {
		gotCmd = protocol.ActionCommand{}
		ta.dispatchToolCallWithMemory(context.Background(), "run_shell", tc.args, "g", false, 1, wm)
		transport, _ := anyToInt(gotCmd.Args["timeout_s"])
		if transport != tc.wantTransport || transport > protocol.MaxRunShellTimeoutS {
			t.Fatalf(
				"run_shell %v: host timeout_s=%d, want %d (cap %d)",
				tc.args["timeout_s"],
				transport,
				tc.wantTransport,
				protocol.MaxRunShellTimeoutS,
			)
		}
		want := time.Duration(transport+protocol.RunShellAckGraceS) * time.Second
		if wait := time.UnixMilli(gotCmd.DeadlineMs).
			Sub(sentAt); wait < want-time.Second || wait > want+time.Second ||
			gotCmd.TTLMs != want.Milliseconds() {
			t.Fatalf("run_shell %v: deadline in %v (TTL %dms), want %v", tc.args["timeout_s"], wait, gotCmd.TTLMs, want)
		}
	}
	for _, tl := range buildPlannerToolsWithFullOptions(false, true, true) {
		for _, fd := range tl.FunctionDeclarations {
			if fd.Name == "run_shell" {
				desc := fd.Parameters.Properties["timeout_s"].Description
				if !strings.Contains(desc, fmt.Sprintf("1..%d,", protocol.MaxRunShellTimeoutS)) {
					t.Fatalf(
						"run_shell timeout_s schema %q does not advertise 1..%d",
						desc,
						protocol.MaxRunShellTimeoutS,
					)
				}
				if fd.Parameters.Properties["background"] != nil {
					t.Fatal("run_shell schema must not advertise removed background parameter")
				}
			}
		}
	}
}
