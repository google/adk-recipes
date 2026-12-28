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
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/genai"

	"github.com/google/adk-recipes/contrib/go/computer-use/internal/decisions/clickdriver"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/host/cdp"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/protocol"
)

func TestDecisionHubZeroConsecutiveDoubleCalls(t *testing.T) {
	t.Run("precomputed_click_zero_step1_calls_then_one_post_click_call", func(t *testing.T) {
		var callsBeforeClick atomic.Int32
		var clicked atomic.Bool
		rig := newPostJSChokepointTestRig(t, func(_ int, _ map[string]any, _ string) map[string]any {
			if !clicked.Load() {
				callsBeforeClick.Add(1)
			}
			return map[string]any{
				"kind": map[string]any{
					"choice":        "done",
					"probabilities": map[string]float64{"done": 0.96},
				},
				"is_risky":            map[string]any{"noul": 0.01},
				"needs_verbal_answer": map[string]any{"noul": 0.02},
			}
		})
		rig.insp.set(func(s *r2SnapInspector) {
			s.snap = cdp.DecisionDOMSnapshot{
				Items:   r2ButtonItems("Settings", "Cancel"),
				DOMHash: "dom-pre-click",
			}
		})
		rig.bridge.onSend = func(_ protocol.ActionCommand) {
			clicked.Store(true)
			_, _ = rig.mb.Update(2, 320, 200, makeTestJPEG(t, 320, 200, 2))
			rig.insp.set(func(s *r2SnapInspector) {
				s.snap = cdp.DecisionDOMSnapshot{
					Items:   r2ButtonItems("General", "Close"),
					DOMHash: "dom-post-click",
				}
			})
		}

		res, err := rig.planner.runDecisionHandsTurn(StepRunRequest{
			Ctx:   context.Background(),
			Clean: "Open Settings",
			Options: TurnOptions{
				BrowserInspector:   rig.insp,
				PrecomputedDOMHash: "dom-pre-click",
				PrecomputedDecision: &clickdriver.ClickPrediction{
					Action:      "click",
					Confidence:  0.95,
					RiskyProb:   0.01,
					X:           100,
					Y:           100,
					PickedBoxID: "#b0",
					PickedLabel: "Settings",
					PickedRole:  "button",
				},
			},
		})
		if err != nil {
			t.Fatalf("runDecisionHandsTurn: %v", err)
		}
		if !res.CompletedNormally || res.ExitPath != "decision_done" || res.Source != decisionHandsSource {
			t.Fatalf(
				"res = %+v, want CompletedNormally=true ExitPath=decision_done Source=%s",
				res,
				decisionHandsSource,
			)
		}
		if callsBeforeClick.Load() != 0 {
			t.Fatalf("decisions calls before precomputed click = %d, want 0", callsBeforeClick.Load())
		}
		if rig.calls.Load() != 1 {
			t.Fatalf("total decisions calls = %d, want strictly 1 (post-click frame only)", rig.calls.Load())
		}
		if len(rig.bridge.cmds) != 1 || rig.bridge.cmds[0].Kind != protocol.ActionClick {
			t.Fatalf("host cmds = %+v, want 1 click", rig.bridge.cmds)
		}
	})

	t.Run("precomputed_need_planner_zero_calls", func(t *testing.T) {
		rig := newPostJSChokepointTestRig(t, func(_ int, _ map[string]any, _ string) map[string]any {
			t.Error("unexpected gemini-decision-2 call on precomputed need_planner")
			return map[string]any{}
		})
		rig.insp.snap = cdp.DecisionDOMSnapshot{
			Items:   r2ButtonItems("Submit", "Reset"),
			DOMHash: "dom-need-planner",
		}

		_, err := rig.planner.runDecisionHandsTurn(StepRunRequest{
			Ctx:   context.Background(),
			Clean: "Draft a complex multi-paragraph report",
			Options: TurnOptions{
				BrowserInspector:    rig.insp,
				PrecomputedDecision: &clickdriver.ClickPrediction{Action: "need_planner", Confidence: 0.90},
			},
		})
		var ho *liveActorHandoffError
		if !errors.As(err, &ho) || ho.Reason != "need_planner" {
			t.Fatalf("err = %v, want liveActorHandoffError(reason=need_planner)", err)
		}
		if rig.calls.Load() != 0 {
			t.Fatalf("decisions calls = %d, want 0", rig.calls.Load())
		}
	})

	t.Run("deep_reasoning_and_skip_decision_gate_zero_calls", func(t *testing.T) {
		rig := newPostJSChokepointTestRig(t, func(_ int, _ map[string]any, _ string) map[string]any {
			t.Error("unexpected gemini-decision-2 call on DeepReasoning/SkipDecisionGate")
			return map[string]any{}
		})
		rig.insp.snap = cdp.DecisionDOMSnapshot{
			Items:   r2ButtonItems("Format", "Save"),
			DOMHash: "dom-deep",
		}

		_, err := rig.planner.runDecisionHandsTurn(StepRunRequest{
			Ctx:           context.Background(),
			Clean:         "Reconcile all invoice rows",
			DeepReasoning: true,
			Options: TurnOptions{
				BrowserInspector: rig.insp,
				DeepReasoning:    true,
			},
		})
		var ho *liveActorHandoffError
		if !errors.As(err, &ho) || ho.Reason != "deep_reasoning_escalate" {
			t.Fatalf("DeepReasoning err = %v, want liveActorHandoffError(reason=deep_reasoning_escalate)", err)
		}

		_, skipErr := rig.planner.runDecisionHandsTurn(StepRunRequest{
			Ctx:   context.Background(),
			Clean: "Click Format",
			Options: TurnOptions{
				BrowserInspector: rig.insp,
				SkipDecisionGate: true,
			},
		})
		if !errors.Is(skipErr, errLiveActorFallback) {
			t.Fatalf("SkipDecisionGate err = %v, want errLiveActorFallback", skipErr)
		}
		if rig.calls.Load() != 0 {
			t.Fatalf("decisions calls = %d, want 0", rig.calls.Load())
		}
	})

	t.Run("post_run_js_single_call_and_no_redundant_step2_quick_check", func(t *testing.T) {
		rig := newPostJSChokepointTestRig(t, func(_ int, _ map[string]any, _ string) map[string]any {
			return map[string]any{
				"kind": map[string]any{
					"choice":        "stop_need_writer",
					"probabilities": map[string]float64{"stop_need_writer": 0.92},
				},
				"is_risky":            map[string]any{"noul": 0.02},
				"needs_verbal_answer": map[string]any{"noul": 0.03},
			}
		})
		rig.bridge.onSend = func(_ protocol.ActionCommand) {
			cur := rig.mb.Latest()
			nextID := int64(2)
			if cur != nil {
				nextID = cur.FrameID + 1
			}
			_, _ = rig.mb.Update(nextID, 320, 200, makeTestJPEG(t, 320, 200, int(nextID)))
		}

		var (
			llmSteps atomic.Int32
			models   []string
		)
		rig.planner.generateFn = func(_ context.Context, model string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			n := llmSteps.Add(1)
			models = append(models, model)
			if n == 1 {
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
							Name: "run_js",
							Args: map[string]any{"code": `await click(120, 90);`},
						}}},
					}}},
				}, nil
			}
			// Wait briefly so any unguarded async quick_check / checkStepDone goroutine
			// launched on the same post-run_js screenshot would fire before Step 2 returns.
			time.Sleep(80 * time.Millisecond)
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{
					Role:  genai.RoleModel,
					Parts: []*genai.Part{genai.NewPartFromText("Finished on Step 2.")},
				}}},
			}, nil
		}

		res, err := rig.planner.RunTurnWithOptions(context.Background(), "Open form and fill details", TurnOptions{
			PrecomputedDecision: &clickdriver.ClickPrediction{Action: "need_planner"},
		})
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		// Step 1 (Flash-Lite run_js without done) -> Hub returned stop_need_writer ->
		// Step 2 (Flash-Lite prose exit) rejected and escalated stickily to gemini-helium
		// with ZERO extra Decisions calls!
		if llmSteps.Load() != 3 || res.Model != "gemini-helium" || res.Text != "Finished on Step 2." {
			t.Fatalf(
				"llmSteps=%d models=%v res=%+v, want 3 steps escalated to gemini-helium",
				llmSteps.Load(),
				models,
				res,
			)
		}
		if rig.calls.Load() != 1 {
			t.Fatalf(
				"decisions calls = %d, want strictly 1 (post-run_js Decision Hub only; no redundant quick_check/step_done/verify)",
				rig.calls.Load(),
			)
		}
	})
}
