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
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/decisions/clickdriver"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/desktop"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/host/cdp"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/jscanvas"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/overlays"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/safety"
)

type postJSChokepointTestRig struct {
	planner *Planner
	bridge  *fakePlannerBridge
	insp    *r2SnapInspector
	mb      *FrameMailbox
	sc      *SessionContext
	calls   *atomic.Int32
}

func newPostJSChokepointTestRig(
	t *testing.T,
	decFn func(call int, reqQuestions map[string]any, reqText string) map[string]any,
) *postJSChokepointTestRig {
	t.Helper()
	t.Setenv("ADK_COMPUTER_USE_SUPERVISOR", "off")
	t.Setenv("ADK_COMPUTER_USE_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_PLANNER_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_COMPLEX_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_START_COMPLEX", "")
	t.Setenv("ADK_COMPUTER_USE_FLASH_LITE_MIDDLE", "")

	mb := NewFrameMailbox()
	_, _ = mb.Update(1, 320, 200, makeTestJPEG(t, 320, 200, 1))
	sc := NewSessionContext()
	desk := desktop.NewState()
	ov := overlays.NewStore()
	insp := &r2SnapInspector{}

	var calls atomic.Int32
	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Input []struct {
				Text string `json:"text"`
			} `json:"input"`
			Questions map[string]any `json:"questions"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		var txt strings.Builder
		for _, b := range body.Input {
			txt.WriteString(b.Text)
		}
		n := int(calls.Add(1))
		ans := decFn(n, body.Questions, txt.String())
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"answers": ans})
	}))
	t.Cleanup(decSrv.Close)

	bridge := &fakePlannerBridge{}
	bridge.onRequestFrame = func() {
		cur := mb.Latest()
		nextID := int64(2)
		if cur != nil {
			nextID = cur.FrameID + 1
		}
		_, _ = mb.Update(nextID, 320, 200, makeTestJPEG(t, 320, 200, int(nextID)))
	}
	exec := actions.NewExecutor(actions.Config{
		Bridge:       bridge,
		Safety:       safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		DedupeWindow: time.Nanosecond,
	})
	p := NewPlanner(Config{
		Mailbox:         mb,
		HostBridge:      bridge,
		Executor:        exec,
		Desktop:         desk,
		Overlays:        ov,
		SessionContext:  sc,
		DecisionsClient: decisions.NewClient(decisions.Config{APIKey: "test-key", Endpoint: decSrv.URL}),
	})
	p.skipSettleDelayInTest = true
	t.Cleanup(p.CloseJSCanvas)

	return &postJSChokepointTestRig{
		planner: p,
		bridge:  bridge,
		insp:    insp,
		mb:      mb,
		sc:      sc,
		calls:   &calls,
	}
}

func TestPostJSChokepointDoneFastExitWithoutDeclaredDone(t *testing.T) {
	rig := newPostJSChokepointTestRig(t, func(call int, qs map[string]any, _ string) map[string]any {
		if _, ok := qs["kind"]; !ok {
			t.Errorf("call %d missing post-JS chokepoint 'kind' question: %v", call, qs)
		}
		return map[string]any{
			"kind":                map[string]any{"choice": "done", "probabilities": map[string]float64{"done": 0.94}},
			"is_risky":            map[string]any{"noul": 0.02},
			"needs_verbal_answer": map[string]any{"noul": 0.04},
		}
	})

	var llmSteps atomic.Int32
	rig.planner.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
		llmSteps.Add(1)
		return &genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{{Content: &genai.Content{
				Role: genai.RoleModel,
				Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
					Name: "run_js",
					Args: map[string]any{
						// Notice: done is NOT set! Chokepoint confirms done and skips Step 2.
						"code": `await click(180, 140);`,
					},
				}}},
			}}},
		}, nil
	}

	res, err := rig.planner.RunTurnWithOptions(context.Background(), "Enable compact mode", TurnOptions{
		PrecomputedDecision: &clickdriver.ClickPrediction{Action: "need_planner"},
	})
	if err != nil {
		t.Fatalf("RunTurnWithOptions: %v", err)
	}
	if !res.CompletedNormally || res.ExitPath != "post_js_chokepoint_done" {
		t.Fatalf("res = %+v, want CompletedNormally=true ExitPath=post_js_chokepoint_done", res)
	}
	if llmSteps.Load() != 1 {
		t.Fatalf("llmSteps = %d, want 1 (Step 2 skipped)", llmSteps.Load())
	}
	if rig.calls.Load() != 1 {
		t.Fatalf("decisions calls = %d, want 1", rig.calls.Load())
	}
}

func TestPostJSChokepointDoneNeedsVerbalReplyHandsOffToStep2(t *testing.T) {
	rig := newPostJSChokepointTestRig(t, func(_ int, _ map[string]any, _ string) map[string]any {
		return map[string]any{
			"kind":                map[string]any{"choice": "done", "probabilities": map[string]float64{"done": 0.95}},
			"is_risky":            map[string]any{"noul": 0.01},
			"needs_verbal_answer": map[string]any{"noul": 0.85},
		}
	})

	var (
		llmSteps     atomic.Int32
		sawReplyNote atomic.Bool
	)
	rig.planner.generateFn = func(_ context.Context, _ string, contents []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
		n := llmSteps.Add(1)
		if n == 1 {
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{
					Role: genai.RoleModel,
					Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
						Name: "run_js",
						Args: map[string]any{
							"code": `await click(120, 90); done("Done");`,
							"done": true,
						},
					}}},
				}}},
			}, nil
		}
		for _, c := range contents {
			for _, p := range c.Parts {
				if strings.Contains(p.Text, "[POST-JS DECISION]: Task appears visually complete; reply concisely") {
					sawReplyNote.Store(true)
				}
			}
		}
		return &genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{{Content: &genai.Content{
				Role:  genai.RoleModel,
				Parts: []*genai.Part{genai.NewPartFromText("The invoice total is $1,420.00.")},
			}}},
		}, nil
	}

	res, err := rig.planner.RunTurnWithOptions(
		context.Background(),
		"Open billing and tell me the invoice total",
		TurnOptions{
			PrecomputedDecision: &clickdriver.ClickPrediction{Action: "need_planner"},
		},
	)
	if err != nil {
		t.Fatalf("RunTurnWithOptions: %v", err)
	}
	if llmSteps.Load() != 2 {
		t.Fatalf("llmSteps = %d, want 2 (Step 2 needed for grounded verbal reply)", llmSteps.Load())
	}
	if !sawReplyNote.Load() {
		t.Fatal("Step 2 missing [POST-JS DECISION] verbal reply note")
	}
	if !strings.Contains(res.Text, "$1,420.00") {
		t.Fatalf("res.Text = %q, want grounded reply containing $1,420.00", res.Text)
	}
}

func TestPostJSChokepointChainsClickThenDoneViaApplyDecision(t *testing.T) {
	var (
		mu       sync.Mutex
		domPhase int
	)
	rig := newPostJSChokepointTestRig(t, func(call int, _ map[string]any, _ string) map[string]any {
		if call == 1 {
			return map[string]any{
				"kind": map[string]any{
					"choice":        "click_item",
					"probabilities": map[string]float64{"click_item": 0.92},
				},
				"item":                map[string]any{"choice": "01", "probabilities": map[string]float64{"01": 0.91}},
				"is_risky":            map[string]any{"noul": 0.03},
				"needs_verbal_answer": map[string]any{"noul": 0.02},
			}
		}
		return map[string]any{
			"kind":                map[string]any{"choice": "done", "probabilities": map[string]float64{"done": 0.96}},
			"is_risky":            map[string]any{"noul": 0.01},
			"needs_verbal_answer": map[string]any{"noul": 0.02},
		}
	})

	rig.insp.set(func(s *r2SnapInspector) {
		s.snap = cdp.DecisionDOMSnapshot{
			Items:   r2ButtonItems("Cancel", "Save"),
			DOMHash: "dom-phase-1",
		}
	})
	rig.bridge.onSend = func(_ protocol.ActionCommand) {
		mu.Lock()
		domPhase++
		phase := domPhase
		mu.Unlock()
		_, _ = rig.mb.Update(int64(phase+1), 320, 200, makeTestJPEG(t, 320, 200, phase+1))
		if phase >= 2 {
			rig.insp.set(func(s *r2SnapInspector) {
				s.snap = cdp.DecisionDOMSnapshot{
					Items:   r2ButtonItems("Saved"),
					DOMHash: "dom-phase-2",
				}
			})
		}
	}

	var llmSteps atomic.Int32
	rig.planner.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
		llmSteps.Add(1)
		return &genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{{Content: &genai.Content{
				Role: genai.RoleModel,
				Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
					Name: "run_js",
					Args: map[string]any{
						"code": `await click(100, 100);`,
					},
				}}},
			}}},
		}, nil
	}

	res, err := rig.planner.RunTurnWithOptions(context.Background(), "Open preferences and click Save", TurnOptions{
		BrowserInspector:    rig.insp,
		PrecomputedDecision: &clickdriver.ClickPrediction{Action: "need_planner"},
	})
	if err != nil {
		t.Fatalf("RunTurnWithOptions: %v", err)
	}
	if !res.CompletedNormally || res.ExitPath != "post_js_chokepoint_done" {
		t.Fatalf("res = %+v, want CompletedNormally=true ExitPath=post_js_chokepoint_done", res)
	}
	if llmSteps.Load() != 1 {
		t.Fatalf("llmSteps = %d, want 1 (chokepoint finished Save click without Step 2)", llmSteps.Load())
	}
	if rig.calls.Load() != 2 {
		t.Fatalf("decisions calls = %d, want 2 (click_item -> done)", rig.calls.Load())
	}
	if len(rig.bridge.cmds) != 2 {
		t.Fatalf("executed host commands = %d, want 2 (run_js click + chokepoint Save click)", len(rig.bridge.cmds))
	}
	snap := rig.planner.JSCanvas().Snapshot()
	if len(snap.Blocks) < 2 || snap.Blocks[len(snap.Blocks)-1].Producer != jscanvas.ProducerDecisions {
		t.Fatalf("expected ProducerDecisions block on Canvas, got %+v", snap.Blocks)
	}
}

func TestPostJSChokepointRunsStageAndTicksChecklist(t *testing.T) {
	rig := newPostJSChokepointTestRig(t, func(call int, qs map[string]any, _ string) map[string]any {
		if _, hasItemDone := qs["item_done"]; !hasItemDone {
			t.Errorf("call %d expected item_done question for open non-final checklist item", call)
		}
		return map[string]any{
			"kind": map[string]any{
				"choice":        "run_slot",
				"probabilities": map[string]float64{"run_slot": 0.92},
			},
			"is_risky":            map[string]any{"noul": 0.02},
			"needs_verbal_answer": map[string]any{"noul": 0.05},
			"item_done":           map[string]any{"noul": 0.95},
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

	var llmSteps atomic.Int32
	rig.planner.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
		llmSteps.Add(1)
		return &genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{{Content: &genai.Content{
				Role: genai.RoleModel,
				Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
					Name: "run_js",
					Args: map[string]any{
						"code": strings.Join([]string{
							"// PLAN: Export and confirm",
							"// [ ] Click export",
							"// [ ] Announce finished",
							"// @stage:announce [risk=low] when: export finished",
							"// await click(250, 180);",
							`// await say("Export completed.");`,
							`// done("Export completed.");`,
							"await click(120, 120);",
						}, "\n"),
					},
				}}},
			}}},
		}, nil
	}

	res, err := rig.planner.RunTurnWithOptions(context.Background(), "Export the table", TurnOptions{
		PrecomputedDecision: &clickdriver.ClickPrediction{Action: "need_planner"},
	})
	if err != nil {
		t.Fatalf("RunTurnWithOptions: %v", err)
	}
	if !res.CompletedNormally || res.ExitPath != "post_js_chokepoint_done" {
		t.Fatalf("res = %+v, want CompletedNormally=true ExitPath=post_js_chokepoint_done", res)
	}
	if llmSteps.Load() != 1 {
		t.Fatalf("llmSteps = %d, want 1", llmSteps.Load())
	}
	if res.Text != "Export completed." {
		t.Fatalf("res.Text = %q, want %q", res.Text, "Export completed.")
	}
	if len(rig.bridge.cmds) != 2 {
		t.Fatalf("host cmds = %d, want 2 (run_js click + stage click)", len(rig.bridge.cmds))
	}
}

func TestPostJSChokepointWatchStageHandoffPreservesStillWatching(t *testing.T) {
	var sawWaitingCrit atomic.Bool
	rig := newPostJSChokepointTestRig(t, func(_ int, qs map[string]any, _ string) map[string]any {
		if qKind, ok := qs["kind"].(map[string]any); ok {
			if crit, ok := qKind["criteria"].(map[string]any); ok {
				if _, exists := crit["waiting_on_stage"]; exists {
					sawWaitingCrit.Store(true)
				}
			}
		}
		return map[string]any{
			"kind": map[string]any{
				"choice":        "waiting_on_stage",
				"probabilities": map[string]float64{"waiting_on_stage": 0.90},
			},
			"is_risky":            map[string]any{"noul": 0.01},
			"needs_verbal_answer": map[string]any{"noul": 0.02},
		}
	})

	var llmSteps atomic.Int32
	rig.planner.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
		llmSteps.Add(1)
		return &genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{{Content: &genai.Content{
				Role: genai.RoleModel,
				Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
					Name: "run_js",
					Args: map[string]any{
						"code": strings.Join([]string{
							"// PLAN: Notify when build completes",
							"// [ ] Wait for build to finish and notify",
							"// @stage:notify_ready [risk=low] [repeatable=1] when: Build succeeded visible | NOT when: Building spinner visible",
							`// await say("Build succeeded!");`,
							"await click(120, 120);",
							`await say("Watching — I will act as soon as it finishes.");`,
							"done();",
						}, "\n"),
						"done": true,
					},
				}}},
			}}},
		}, nil
	}

	res, err := rig.planner.RunTurnWithOptions(
		context.Background(),
		"Trigger build and tell me when it finishes",
		TurnOptions{
			PrecomputedDecision: &clickdriver.ClickPrediction{Action: "need_planner"},
		},
	)
	if err != nil {
		t.Fatalf("RunTurnWithOptions: %v", err)
	}
	if !sawWaitingCrit.Load() {
		t.Fatal("expected waiting_on_stage criterion offered when StepDeclaredDone && len(SlotIDs) > 0")
	}
	if llmSteps.Load() != 1 {
		t.Fatalf("llmSteps = %d, want 1 (watch-stage handoff must not falsely escalate)", llmSteps.Load())
	}
	if !res.CompletedNormally || !res.StillWatching {
		t.Fatalf("res = %+v, want CompletedNormally=true StillWatching=true", res)
	}
}

func TestPostJSChokepointOpenChecklistWithoutWaitStageDoesNotBypassDoneGate(t *testing.T) {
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

	var llmSteps atomic.Int32
	rig.planner.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
		n := llmSteps.Add(1)
		if n == 1 {
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{
					Role: genai.RoleModel,
					Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
						Name: "run_js",
						Args: map[string]any{
							"code": strings.Join([]string{
								"// PLAN: Complete multi-step form",
								"// [ ] Fill remaining fields",
								"// @stage:dismiss_modal [risk=low] [repeatable=1] when: Popup visible",
								`// await click(300, 300);`,
								"await click(120, 120);",
								`await say("All set!");`,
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
				Parts: []*genai.Part{genai.NewPartFromText("Finished remaining fields.")},
			}}},
		}, nil
	}

	res, err := rig.planner.RunTurnWithOptions(context.Background(), "Complete the multi-step form", TurnOptions{
		PrecomputedDecision: &clickdriver.ClickPrediction{Action: "need_planner"},
	})
	if err != nil {
		t.Fatalf("RunTurnWithOptions: %v", err)
	}
	if llmSteps.Load() != 2 || res.Model != "gemini-helium" {
		t.Fatalf(
			"expected premature done with open checklist + stop_need_writer to escalate to Step 2 gemini-helium, got steps=%d res=%+v",
			llmSteps.Load(),
			res,
		)
	}
}

func TestPostJSChokepointTextInputHandoffAndRiskyGate(t *testing.T) {
	t.Run("text_input_click_hands_off_cleanly_to_step_2", func(t *testing.T) {
		rig := newPostJSChokepointTestRig(t, func(_ int, _ map[string]any, _ string) map[string]any {
			return map[string]any{
				"kind": map[string]any{
					"choice":        "click_item",
					"probabilities": map[string]float64{"click_item": 0.93},
				},
				"item":                map[string]any{"choice": "00", "probabilities": map[string]float64{"00": 0.94}},
				"is_risky":            map[string]any{"noul": 0.02},
				"needs_verbal_answer": map[string]any{"noul": 0.01},
			}
		})
		rig.insp.snap = cdp.DecisionDOMSnapshot{
			Items: []cdp.InspectedDOMItem{
				{
					Index:    0,
					Selector: "#search",
					Tag:      "input",
					Type:     "text",
					Role:     "textbox",
					Text:     "Search",
					X:        300,
					Y:        120,
					W:        180,
					H:        32,
				},
				{Index: 1, Selector: "#go", Tag: "button", Role: "button", Text: "Go", X: 520, Y: 120, W: 60, H: 32},
			},
			DOMHash: "dom-input-1",
		}
		rig.bridge.onSend = func(_ protocol.ActionCommand) {
			cur := rig.mb.Latest()
			nextID := int64(2)
			if cur != nil {
				nextID = cur.FrameID + 1
			}
			_, _ = rig.mb.Update(nextID, 320, 200, makeTestJPEG(t, 320, 200, int(nextID)))
		}

		var (
			llmSteps     atomic.Int32
			sawFocusNote atomic.Bool
		)
		rig.planner.generateFn = func(_ context.Context, _ string, contents []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			n := llmSteps.Add(1)
			if n == 1 {
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
							Name: "run_js",
							Args: map[string]any{"code": `await click(80, 80);`},
						}}},
					}}},
				}, nil
			}
			for _, c := range contents {
				for _, p := range c.Parts {
					if strings.Contains(p.Text, "ready for text entry") {
						sawFocusNote.Store(true)
					}
				}
			}
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{
					Role:  genai.RoleModel,
					Parts: []*genai.Part{genai.NewPartFromText("Typed query.")},
				}}},
			}, nil
		}

		_, err := rig.planner.RunTurnWithOptions(context.Background(), "Open search and type hello", TurnOptions{
			BrowserInspector:    rig.insp,
			PrecomputedDecision: &clickdriver.ClickPrediction{Action: "need_planner"},
		})
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if llmSteps.Load() != 3 {
			t.Fatalf(
				"llmSteps = %d, want 3 (Step 2 Flash-Lite prose exit after hub not-done escalates to gemini-helium)",
				llmSteps.Load(),
			)
		}
		if !sawFocusNote.Load() {
			t.Fatal("Step 2 missing text_input_handoff focus note")
		}
		if len(rig.bridge.cmds) != 2 {
			t.Fatalf("host cmds = %d, want 2 (run_js click + textbox focus click)", len(rig.bridge.cmds))
		}
	})

	t.Run("risky_click_blocked_without_executing", func(t *testing.T) {
		rig := newPostJSChokepointTestRig(t, func(_ int, _ map[string]any, _ string) map[string]any {
			return map[string]any{
				"kind": map[string]any{
					"choice":        "click_item",
					"probabilities": map[string]float64{"click_item": 0.95},
				},
				"item":                map[string]any{"choice": "00", "probabilities": map[string]float64{"00": 0.95}},
				"is_risky":            map[string]any{"noul": 0.85},
				"needs_verbal_answer": map[string]any{"noul": 0.01},
			}
		})
		rig.insp.snap = cdp.DecisionDOMSnapshot{
			Items:   r2ButtonItems("Send Email", "Save Draft"),
			DOMHash: "dom-risky",
		}

		var llmSteps atomic.Int32
		rig.planner.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			n := llmSteps.Add(1)
			if n == 1 {
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
							Name: "run_js",
							Args: map[string]any{"code": `await click(80, 80);`},
						}}},
					}}},
				}, nil
			}
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{
					Role:  genai.RoleModel,
					Parts: []*genai.Part{genai.NewPartFromText("Paused before sending.")},
				}}},
			}, nil
		}

		_, err := rig.planner.RunTurnWithOptions(context.Background(), "Send the email", TurnOptions{
			BrowserInspector:    rig.insp,
			PrecomputedDecision: &clickdriver.ClickPrediction{Action: "need_planner"},
		})
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if len(rig.bridge.cmds) != 1 {
			t.Fatalf(
				"host cmds = %d, want 1 (risky Send Email click must NOT execute in chokepoint)",
				len(rig.bridge.cmds),
			)
		}
		if llmSteps.Load() != 3 {
			t.Fatalf(
				"llmSteps = %d, want 3 (Step 2 Flash-Lite prose exit after risky block escalates to gemini-helium)",
				llmSteps.Load(),
			)
		}
	})
}

func TestPostJSChokepointDoneThresholdsAndNeutralVerifyNote(t *testing.T) {
	t.Run("declared_done_confirms_at_0_65_threshold", func(t *testing.T) {
		rig := newPostJSChokepointTestRig(t, func(_ int, _ map[string]any, _ string) map[string]any {
			return map[string]any{
				"kind": map[string]any{
					"choice":        "done",
					"probabilities": map[string]float64{"done": 0.72},
				},
				"is_risky":            map[string]any{"noul": 0.02},
				"needs_verbal_answer": map[string]any{"noul": 0.04},
			}
		})

		var llmSteps atomic.Int32
		rig.planner.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			llmSteps.Add(1)
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{
					Role: genai.RoleModel,
					Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
						Name: "run_js",
						Args: map[string]any{
							"code": `await click(180, 140); done("Sent.");`,
							"done": true,
						},
					}}},
				}}},
			}, nil
		}

		res, err := rig.planner.RunTurnWithOptions(context.Background(), "Send the quarterly email", TurnOptions{
			PrecomputedDecision: &clickdriver.ClickPrediction{Action: "need_planner"},
		})
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if !res.CompletedNormally || res.ExitPath != "post_js_chokepoint_done" {
			t.Fatalf("res = %+v, want CompletedNormally=true ExitPath=post_js_chokepoint_done", res)
		}
		if llmSteps.Load() != 1 {
			t.Fatalf("llmSteps = %d, want 1 (0.72 >= 0.65 confirms declared done without Step 2)", llmSteps.Load())
		}
	})

	t.Run("omitted_done_still_requires_0_85_threshold", func(t *testing.T) {
		rig := newPostJSChokepointTestRig(t, func(_ int, _ map[string]any, _ string) map[string]any {
			return map[string]any{
				"kind": map[string]any{
					"choice":        "done",
					"probabilities": map[string]float64{"done": 0.72},
				},
				"is_risky":            map[string]any{"noul": 0.02},
				"needs_verbal_answer": map[string]any{"noul": 0.04},
			}
		})

		var (
			llmSteps       atomic.Int32
			sawNeutralNote atomic.Bool
			sawIncomplete  atomic.Bool
		)
		rig.planner.generateFn = func(_ context.Context, _ string, contents []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			n := llmSteps.Add(1)
			if n == 1 {
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
							Name: "run_js",
							Args: map[string]any{
								"code": `await click(180, 140);`,
							},
						}}},
					}}},
				}, nil
			}
			if n == 2 {
				for _, c := range contents {
					for _, p := range c.Parts {
						if strings.Contains(p.Text, postJSChokepointVerifyDoneNote) {
							sawNeutralNote.Store(true)
						}
						if strings.Contains(p.Text, plannerFlashLiteVerifyIncompleteNote) {
							sawIncomplete.Store(true)
						}
					}
				}
			}
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{
					Role:  genai.RoleModel,
					Parts: []*genai.Part{genai.NewPartFromText("Verified done.")},
				}}},
			}, nil
		}

		_, err := rig.planner.RunTurnWithOptions(context.Background(), "Enable compact mode", TurnOptions{
			PrecomputedDecision: &clickdriver.ClickPrediction{Action: "need_planner"},
		})
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if llmSteps.Load() != 2 {
			t.Fatalf(
				"llmSteps = %d, want 2 (omitted done < 0.85 skips Step 1 fast exit but lets Step 2 prose exit without a 3rd Helium step)",
				llmSteps.Load(),
			)
		}
		if !sawNeutralNote.Load() {
			t.Fatalf("Step 2 missing neutral note %q", postJSChokepointVerifyDoneNote)
		}
		if sawIncomplete.Load() {
			t.Fatal("Step 2 must NOT receive incomplete note when gemini-decision-2 itself chose done")
		}
	})

	t.Run("declared_done_below_0_65_uses_neutral_note_never_incomplete", func(t *testing.T) {
		rig := newPostJSChokepointTestRig(t, func(_ int, _ map[string]any, _ string) map[string]any {
			return map[string]any{
				"kind": map[string]any{
					"choice":        "done",
					"probabilities": map[string]float64{"done": 0.55},
				},
				"is_risky":            map[string]any{"noul": 0.02},
				"needs_verbal_answer": map[string]any{"noul": 0.04},
			}
		})
		t.Setenv("ADK_COMPUTER_USE_FLASH_LITE_MIDDLE", "1")

		var (
			llmSteps       atomic.Int32
			models         []string
			sawNeutralNote atomic.Bool
			sawIncomplete  atomic.Bool
		)
		rig.planner.generateFn = func(_ context.Context, model string, contents []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			models = append(models, model)
			n := llmSteps.Add(1)
			if n == 1 {
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
							Name: "run_js",
							Args: map[string]any{
								"code": `await click(180, 140); done("Sent.");`,
								"done": true,
							},
						}}},
					}}},
				}, nil
			}
			for _, c := range contents {
				for _, p := range c.Parts {
					if strings.Contains(p.Text, postJSChokepointVerifyDoneNote) {
						sawNeutralNote.Store(true)
					}
					if strings.Contains(p.Text, plannerFlashLiteVerifyIncompleteNote) {
						sawIncomplete.Store(true)
					}
				}
			}
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{
					Role:  genai.RoleModel,
					Parts: []*genai.Part{genai.NewPartFromText("Already sent; no duplicate send.")},
				}}},
			}, nil
		}

		_, err := rig.planner.RunTurnWithOptions(context.Background(), "Send the email to Alice", TurnOptions{
			PrecomputedDecision: &clickdriver.ClickPrediction{Action: "need_planner"},
		})
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if llmSteps.Load() != 2 {
			t.Fatalf("llmSteps = %d, want 2", llmSteps.Load())
		}
		if len(models) != 2 || models[0] != FlashLiteMiddleModel || models[1] != DefaultComplexModel {
			t.Fatalf("models = %v, want [%s %s]", models, FlashLiteMiddleModel, DefaultComplexModel)
		}
		if !sawNeutralNote.Load() {
			t.Fatalf("Step 2 missing neutral verification note %q", postJSChokepointVerifyDoneNote)
		}
		if sawIncomplete.Load() {
			t.Fatalf("Step 2 must NOT inject %q when decision picked done < 0.65", plannerFlashLiteVerifyIncompleteNote)
		}
	})
}

func TestPostJSChokepointClearsEarlyExitOnMaxChainAndEscalates(t *testing.T) {
	rig := newPostJSChokepointTestRig(t, func(_ int, _ map[string]any, _ string) map[string]any {
		return map[string]any{
			"kind": map[string]any{
				"choice":        "click_item",
				"probabilities": map[string]float64{"click_item": 0.94},
			},
			"item":                map[string]any{"choice": "00", "probabilities": map[string]float64{"00": 0.94}},
			"is_risky":            map[string]any{"noul": 0.01},
			"needs_verbal_answer": map[string]any{"noul": 0.01},
		}
	})
	t.Setenv("ADK_COMPUTER_USE_FLASH_LITE_MIDDLE", "1")

	var (
		mu    sync.Mutex
		phase int
	)
	setPhaseDOM := func(p int) {
		rig.insp.set(func(s *r2SnapInspector) {
			s.snap = cdp.DecisionDOMSnapshot{
				Items: []cdp.InspectedDOMItem{
					{
						Index:    0,
						Selector: fmt.Sprintf("#next-%d", p),
						Tag:      "button",
						Role:     "button",
						Text:     fmt.Sprintf("Next %d", p),
						X:        120 + p*45,
						Y:        100,
						W:        80,
						H:        30,
					},
					{
						Index:    1,
						Selector: "#cancel",
						Tag:      "button",
						Role:     "button",
						Text:     "Cancel",
						X:        30,
						Y:        170,
						W:        60,
						H:        30,
					},
				},
				DOMHash: fmt.Sprintf("dom-maxchain-%d", p),
			}
		})
	}
	setPhaseDOM(0)
	rig.bridge.onSend = func(_ protocol.ActionCommand) {
		mu.Lock()
		phase++
		p := phase
		mu.Unlock()
		_, _ = rig.mb.Update(int64(p+1), 320, 200, makeTestJPEG(t, 320, 200, p+1))
		setPhaseDOM(p)
	}

	var (
		llmSteps atomic.Int32
		models   []string
	)
	rig.planner.generateFn = func(_ context.Context, model string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
		models = append(models, model)
		n := llmSteps.Add(1)
		if n == 1 {
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{
					Role: genai.RoleModel,
					Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
						Name: "run_js",
						Args: map[string]any{
							"code": `await click(80, 80); done("Stale done");`,
							"done": true,
						},
					}}},
				}}},
			}, nil
		}
		return &genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{{Content: &genai.Content{
				Role:  genai.RoleModel,
				Parts: []*genai.Part{genai.NewPartFromText("Finished wizard on Step 2.")},
			}}},
		}, nil
	}

	res, err := rig.planner.RunTurnWithOptions(context.Background(), "Walk through the multi-page wizard", TurnOptions{
		BrowserInspector:    rig.insp,
		PrecomputedDecision: &clickdriver.ClickPrediction{Action: "need_planner"},
	})
	if err != nil {
		t.Fatalf("RunTurnWithOptions: %v", err)
	}
	if llmSteps.Load() != 2 {
		t.Fatalf(
			"llmSteps = %d, want 2 (hitting maxChain without ConfirmedDone MUST clear stale early_exit)",
			llmSteps.Load(),
		)
	}
	if len(models) != 2 || models[0] != FlashLiteMiddleModel || models[1] != DefaultComplexModel {
		t.Fatalf("models = %v, want [%s %s]", models, FlashLiteMiddleModel, DefaultComplexModel)
	}
	if res.Text != "Finished wizard on Step 2." {
		t.Fatalf("res.Text = %q, want Step 2 reply (stale finalText must be cleared)", res.Text)
	}
}

func TestPostJSChokepointWatchStageHandoffBranch1PreservesStillWatching(t *testing.T) {
	rig := newPostJSChokepointTestRig(t, func(_ int, _ map[string]any, _ string) map[string]any {
		return map[string]any{
			"kind":                map[string]any{"choice": "done", "probabilities": map[string]float64{"done": 0.92}},
			"is_risky":            map[string]any{"noul": 0.01},
			"needs_verbal_answer": map[string]any{"noul": 0.02},
		}
	})

	var llmSteps atomic.Int32
	rig.planner.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
		llmSteps.Add(1)
		return &genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{{Content: &genai.Content{
				Role: genai.RoleModel,
				Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
					Name: "run_js",
					Args: map[string]any{
						"code": strings.Join([]string{
							"// PLAN: Notify when deploy finishes",
							"// @stage:notify_done [risk=low] [repeatable=1] when: Deploy succeeded visible | NOT when: Deploying spinner visible",
							`// await say("Deploy succeeded!");`,
							"await click(120, 120);",
							"await waitForChange(15);",
							`await say("Watching — I will alert you as soon as deploy finishes.");`,
							"done();",
						}, "\n"),
						"done": true,
					},
				}}},
			}}},
		}, nil
	}

	res, err := rig.planner.RunTurnWithOptions(
		context.Background(),
		"Trigger deploy and tell me when it finishes",
		TurnOptions{
			PrecomputedDecision: &clickdriver.ClickPrediction{Action: "need_planner"},
		},
	)
	if err != nil {
		t.Fatalf("RunTurnWithOptions: %v", err)
	}
	if llmSteps.Load() != 1 {
		t.Fatalf("llmSteps = %d, want 1", llmSteps.Load())
	}
	if !res.CompletedNormally || res.ExitPath != "post_js_chokepoint_done" || !res.StillWatching {
		t.Fatalf("res = %+v, want CompletedNormally=true ExitPath=post_js_chokepoint_done StillWatching=true", res)
	}
}

func TestPostJSChokepointAllowWatchHandoffOnDeepReasoningAndQuestionReplyRouting(t *testing.T) {
	t.Run("deep_reasoning watch handoff confirms in 1 step via AllowWatchHandoff", func(t *testing.T) {
		rig := newPostJSChokepointTestRig(t, func(_ int, _ map[string]any, _ string) map[string]any {
			return map[string]any{
				"kind": map[string]any{
					"choice":        "waiting_on_stage",
					"probabilities": map[string]float64{"waiting_on_stage": 0.91},
				},
				"is_risky":            map[string]any{"noul": 0.01},
				"needs_verbal_answer": map[string]any{"noul": 0.02},
			}
		})
		var llmSteps atomic.Int32
		rig.planner.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			llmSteps.Add(1)
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{
					Role: genai.RoleModel,
					Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
						Name: "run_js",
						Args: map[string]any{
							"code": strings.Join([]string{
								"// PLAN: Watch deep deploy",
								"// [ ] Wait for deploy",
								"// @stage:notify_done [risk=low] [repeatable=1] when: Deploy succeeded",
								`// await say("Deploy done!");`,
								"await click(120, 120);",
								`await say("Watching deploy.");`,
								"done();",
							}, "\n"),
							"done": true,
						},
					}}},
				}}},
			}, nil
		}

		res, err := rig.planner.RunTurnWithOptions(
			context.Background(),
			"Trigger deep deploy and notify me",
			TurnOptions{
				DeepReasoning:       true,
				PrecomputedDecision: &clickdriver.ClickPrediction{Action: "need_planner"},
			},
		)
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if llmSteps.Load() != 1 || !res.CompletedNormally || !res.StillWatching {
			t.Fatalf("expected 1-step deep_reasoning watch handoff, got steps=%d res=%+v", llmSteps.Load(), res)
		}
	})

	t.Run("question turn routes through VoiceReplyNeeded without premature-done escalation", func(t *testing.T) {
		rig := newPostJSChokepointTestRig(t, func(_ int, _ map[string]any, _ string) map[string]any {
			return map[string]any{
				"kind": map[string]any{
					"choice":        "done",
					"probabilities": map[string]float64{"done": 0.93},
				},
				"is_risky":            map[string]any{"noul": 0.01},
				"needs_verbal_answer": map[string]any{"noul": 0.10},
			}
		})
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
							Args: map[string]any{
								"code": `await click(120, 120); done();`,
								"done": true,
							},
						}}},
					}}},
				}, nil
			}
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{
					Role:  genai.RoleModel,
					Parts: []*genai.Part{genai.NewPartFromText("Version is 2.4.1.")},
				}}},
			}, nil
		}

		res, err := rig.planner.RunTurnWithOptions(
			context.Background(),
			"Open About and what version is shown?",
			TurnOptions{
				PrecomputedDecision: &clickdriver.ClickPrediction{Action: "need_planner"},
			},
		)
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if llmSteps.Load() != 2 || res.Model != FlashLiteMiddleModel || res.Text != "Version is 2.4.1." {
			t.Fatalf(
				"expected 2-step Flash-Lite verbal reply without escalation, got steps=%d models=%v res=%+v",
				llmSteps.Load(),
				models,
				res,
			)
		}
	})

	t.Run("hub click mutation clears stale stepHadWaitForChange so StillWatching is false", func(t *testing.T) {
		var decIter atomic.Int32
		rig := newPostJSChokepointTestRig(t, func(_ int, _ map[string]any, _ string) map[string]any {
			if decIter.Add(1) == 1 {
				return map[string]any{
					"kind": map[string]any{
						"choice":        "click_item",
						"probabilities": map[string]float64{"click_item": 0.94},
					},
					"item": map[string]any{
						"choice":        "00",
						"probabilities": map[string]float64{"00": 0.95},
					},
					"is_risky":            map[string]any{"noul": 0.01},
					"needs_verbal_answer": map[string]any{"noul": 0.01},
				}
			}
			return map[string]any{
				"kind": map[string]any{
					"choice":        "done",
					"probabilities": map[string]float64{"done": 0.94},
				},
				"is_risky":            map[string]any{"noul": 0.01},
				"needs_verbal_answer": map[string]any{"noul": 0.01},
			}
		})
		rig.insp.snap = cdp.DecisionDOMSnapshot{
			Items:   r2ButtonItems("Continue", "Cancel"),
			DOMHash: "dom-wait-click-1",
		}
		rig.bridge.onSend = func(_ protocol.ActionCommand) {
			cur := rig.mb.Latest()
			nextID := int64(2)
			if cur != nil {
				nextID = cur.FrameID + 1
			}
			_, _ = rig.mb.Update(nextID, 320, 200, makeTestJPEG(t, 320, 200, int(nextID)))
		}
		rig.planner.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{
					Role: genai.RoleModel,
					Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
						Name: "run_js",
						Args: map[string]any{
							"code": "await click(80, 80); await waitForChange(15); done();",
							"done": true,
						},
					}}},
				}}},
			}, nil
		}

		res, err := rig.planner.RunTurnWithOptions(context.Background(), "Start and continue", TurnOptions{
			BrowserInspector:    rig.insp,
			PrecomputedDecision: &clickdriver.ClickPrediction{Action: "need_planner"},
		})
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if !res.CompletedNormally || res.StillWatching {
			t.Fatalf("expected hub click mutation to clear stepHadWaitForChange (StillWatching=false), got %+v", res)
		}
	})
}

func TestTryProactiveCanvasTickWithHooksAndAPIErrorDistinction(t *testing.T) {
	var mode atomic.Int32 // 0=noop, 1=run_slot, 2=api_error
	rig := newPostJSChokepointTestRig(t, func(_ int, _ map[string]any, _ string) map[string]any {
		switch mode.Load() {
		case 0:
			return map[string]any{
				"slot_applies": map[string]any{"noul": 0.10},
				"is_risky":     map[string]any{"noul": 0.01},
			}
		default:
			return map[string]any{
				"slot_applies": map[string]any{"noul": 0.95},
				"is_risky":     map[string]any{"noul": 0.02},
			}
		}
	})

	// Seed a runnable [risk=low] stage in Canvas.
	canvas := rig.planner.JSCanvas()
	seedRes, err := canvas.RunOneShot(context.Background(), jscanvas.BlockSpec{
		Producer: jscanvas.ProducerPlanner,
		Goal:     "Watch toast",
		Code: `
// PLAN: Watch toast
// @stage:dismiss [risk=low] [repeatable=2] when: Toast visible
// await click(100, 100);
return done("Armed");
`,
	})
	if err != nil || !seedRes.OK {
		t.Fatalf("seed stage failed: err=%v res=%+v", err, seedRes)
	}

	// 1. NOOP tick must NEVER invoke OnBeforeExecute.
	mode.Store(0)
	var beforeCalls, cleanupCalls atomic.Int32
	pick, handled, err := rig.planner.TryProactiveCanvasTickWithHooks(context.Background(), ProactiveCanvasTickOpts{
		Goal:         "Watch toast",
		FrameID:      10,
		DisableHedge: true,
		OnBeforeExecute: func() func() {
			beforeCalls.Add(1)
			return func() { cleanupCalls.Add(1) }
		},
	})
	if err != nil || handled || pick.IsAPIError || beforeCalls.Load() != 0 {
		t.Fatalf(
			"NOOP tick unexpected: handled=%v err=%v pick=%+v beforeCalls=%d",
			handled,
			err,
			pick,
			beforeCalls.Load(),
		)
	}

	// 2. stillIdle == false returns non-API error and never invokes OnBeforeExecute.
	mode.Store(1)
	pick, handled, err = rig.planner.TryProactiveCanvasTickWithHooks(context.Background(), ProactiveCanvasTickOpts{
		Goal:         "Watch toast",
		FrameID:      11,
		DisableHedge: true,
		StillIdle:    func() bool { return false },
		OnBeforeExecute: func() func() {
			beforeCalls.Add(1)
			return func() { cleanupCalls.Add(1) }
		},
	})
	if handled || err == nil || pick.IsAPIError || IsProactiveCanvasTickAPIError(err) || beforeCalls.Load() != 0 {
		t.Fatalf(
			"stillIdle=false unexpected: handled=%v err=%v pick=%+v beforeCalls=%d",
			handled,
			err,
			pick,
			beforeCalls.Load(),
		)
	}

	// 3. Stage execution invokes OnBeforeExecute once and defers cleanup.
	pick, handled, err = rig.planner.TryProactiveCanvasTickWithHooks(context.Background(), ProactiveCanvasTickOpts{
		Goal:         "Watch toast",
		FrameID:      12,
		DisableHedge: true,
		OnBeforeExecute: func() func() {
			beforeCalls.Add(1)
			return func() { cleanupCalls.Add(1) }
		},
	})
	if err != nil || !handled || pick.IsAPIError || beforeCalls.Load() != 1 || cleanupCalls.Load() != 1 {
		t.Fatalf(
			"run tick unexpected: handled=%v err=%v pick=%+v before=%d cleanup=%d",
			handled,
			err,
			pick,
			beforeCalls.Load(),
			cleanupCalls.Load(),
		)
	}

	// 4. Stale frame ApplyDecision rejection is NOT an API error.
	pick, handled, err = rig.planner.TryProactiveCanvasTickWithHooks(context.Background(), ProactiveCanvasTickOpts{
		Goal:         "Watch toast",
		FrameID:      1, // stale <= lastCommittedFrameID
		DisableHedge: true,
	})
	if handled || err == nil || pick.IsAPIError || IsProactiveCanvasTickAPIError(err) {
		t.Fatalf("ApplyDecision rejection must not set IsAPIError: handled=%v err=%v pick=%+v", handled, err, pick)
	}

	// 5. Decisions API error sets pick.IsAPIError == true and IsProactiveCanvasTickAPIError(err) == true.
	errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "upstream boom", http.StatusInternalServerError)
	}))
	defer errSrv.Close()
	rig.planner.cfg.DecisionsClient = decisions.NewClient(decisions.Config{
		APIKey: "test-key", Endpoint: errSrv.URL, Timeout: time.Second, HTTPClient: errSrv.Client(),
	})
	pick, handled, err = rig.planner.TryProactiveCanvasTickWithHooks(context.Background(), ProactiveCanvasTickOpts{
		Goal:         "Watch toast",
		FrameID:      13,
		DisableHedge: true,
	})
	if handled || err == nil || !pick.IsAPIError || !IsProactiveCanvasTickAPIError(err) {
		t.Fatalf("Decisions API error must set IsAPIError=true: handled=%v err=%v pick=%+v", handled, err, pick)
	}
}

func TestPostJSChokepointAutoTicksSingleOpenCanvasItemOnHighConfDone(t *testing.T) {
	t.Run("single_open_canvas_item_auto_ticks_and_confirms_done", func(t *testing.T) {
		for _, planPending := range []int{0, 1} {
			t.Run(fmt.Sprintf("plan_pending_%d", planPending), func(t *testing.T) {
				rig := newPostJSChokepointTestRig(t, func(_ int, _ map[string]any, _ string) map[string]any {
					return map[string]any{
						"kind": map[string]any{
							"choice":        "done",
							"probabilities": map[string]float64{"done": 0.95},
						},
						"is_risky":            map[string]any{"noul": 0.02},
						"needs_verbal_answer": map[string]any{"noul": 0.03},
					}
				})

				canvas := rig.planner.JSCanvas()
				seedRes, err := canvas.RunOneShot(context.Background(), jscanvas.BlockSpec{
					Producer: jscanvas.ProducerPlanner,
					Goal:     "Toggle compact mode",
					Code: strings.Join([]string{
						"// PLAN: Toggle compact mode",
						"// [ ] Enable compact mode",
						"await click(120, 80);",
						`return done("Enabled compact mode");`,
					}, "\n"),
				})
				if err != nil || !seedRes.OK {
					t.Fatalf("seed canvas: err=%v res=%+v", err, seedRes)
				}
				if got := canvas.DecisionManifest().OpenItemCount; got != 1 {
					t.Fatalf("pre-check OpenItemCount = %d, want 1", got)
				}

				out := rig.planner.runPostJSChokepoint(context.Background(), postJSChokepointInput{
					Goal:              "Toggle compact mode",
					StepModel:         FlashLiteMiddleModel,
					StepDeclaredDone:  true,
					AllOK:             true,
					AllowDoneFastExit: true,
					PlanPending:       planPending,
					InitialFrame:      makeTestJPEG(t, 320, 200, 2),
				})
				if !out.ConfirmedDone {
					t.Fatalf("expected ConfirmedDone=true for single open item + done(0.95), got %+v", out)
				}
				if out.EscalateToComplex || out.RejectedPrematureDone {
					t.Fatalf("expected 0 escalations and no premature-done rejection, got %+v", out)
				}
				if got := canvas.DecisionManifest().OpenItemCount; got != 0 {
					t.Fatalf("expected single open Canvas item to be auto-ticked (OpenItemCount=0), got %d", got)
				}
			})
		}
	})

	t.Run("two_open_canvas_items_do_not_early_exit", func(t *testing.T) {
		rig := newPostJSChokepointTestRig(t, func(_ int, _ map[string]any, _ string) map[string]any {
			return map[string]any{
				"kind": map[string]any{
					"choice":        "done",
					"probabilities": map[string]float64{"done": 0.95},
				},
				"is_risky":            map[string]any{"noul": 0.02},
				"needs_verbal_answer": map[string]any{"noul": 0.03},
			}
		})

		canvas := rig.planner.JSCanvas()
		seedRes, err := canvas.RunOneShot(context.Background(), jscanvas.BlockSpec{
			Producer: jscanvas.ProducerPlanner,
			Goal:     "Fill and submit form",
			Code: strings.Join([]string{
				"// PLAN: Fill and submit form",
				"// [ ] Fill form fields",
				"// [ ] Submit form",
				"await click(120, 80);",
				`return done("Filled form");`,
			}, "\n"),
		})
		if err != nil || !seedRes.OK {
			t.Fatalf("seed canvas: err=%v res=%+v", err, seedRes)
		}
		if got := canvas.DecisionManifest().OpenItemCount; got != 2 {
			t.Fatalf("pre-check OpenItemCount = %d, want 2", got)
		}
		_, _ = rig.mb.Update(10, 320, 200, makeTestJPEG(t, 320, 200, 10))

		out := rig.planner.runPostJSChokepoint(context.Background(), postJSChokepointInput{
			Goal:              "Fill and submit form",
			StepModel:         FlashLiteMiddleModel,
			StepDeclaredDone:  true,
			AllOK:             true,
			AllowDoneFastExit: true,
			PlanPending:       0,
			InitialFrame:      makeTestJPEG(t, 320, 200, 10),
		})
		if out.ConfirmedDone {
			t.Fatalf("expected ConfirmedDone=false when 2 Canvas items remain open, got %+v", out)
		}
		if !out.RejectedPrematureDone {
			t.Fatalf("expected RejectedPrematureDone=true when 2 Canvas items remain open, got %+v", out)
		}
		if got := canvas.DecisionManifest().OpenItemCount; got != 2 {
			t.Fatalf("expected both open Canvas items to remain open (OpenItemCount=2), got %d", got)
		}
	})

	t.Run("two_open_items_with_high_item_done_cannot_chain_auto_complete", func(t *testing.T) {
		rig := newPostJSChokepointTestRig(t, func(_ int, _ map[string]any, _ string) map[string]any {
			return map[string]any{
				"kind": map[string]any{
					"choice":        "done",
					"probabilities": map[string]float64{"done": 0.95},
				},
				"is_risky":            map[string]any{"noul": 0.01},
				"needs_verbal_answer": map[string]any{"noul": 0.01},
				"item_done":           map[string]any{"noul": 0.99},
			}
		})
		canvas := rig.planner.JSCanvas()
		seedRes, err := canvas.RunOneShot(context.Background(), jscanvas.BlockSpec{
			Producer: jscanvas.ProducerPlanner,
			Goal:     "Fill and submit form",
			Code: strings.Join([]string{
				"// PLAN: Fill and submit form",
				"// [ ] Fill form fields",
				"// [ ] Click submit",
				`log("step 1");`,
			}, "\n"),
		})
		if err != nil || !seedRes.OK {
			t.Fatalf("seed canvas: err=%v res=%+v", err, seedRes)
		}
		_, _ = rig.mb.Update(11, 320, 200, makeTestJPEG(t, 320, 200, 11))

		// Call 1 auto-ticks item 1 (2 -> 1 open), still not ConfirmedDone.
		out1 := rig.planner.runPostJSChokepoint(context.Background(), postJSChokepointInput{
			Goal:              "Fill and submit form",
			StepModel:         FlashLiteMiddleModel,
			StepDeclaredDone:  true,
			AllOK:             true,
			AllowDoneFastExit: true,
			PlanPending:       0,
			PostMutateFrameID: 11,
			InitialFrame:      makeTestJPEG(t, 320, 200, 11),
		})
		if out1.ConfirmedDone || canvas.DecisionManifest().OpenItemCount != 1 {
			t.Fatalf(
				"call 1: expected ConfirmedDone=false and 1 open item, got ConfirmedDone=%v open=%d",
				out1.ConfirmedDone,
				canvas.DecisionManifest().OpenItemCount,
			)
		}

		// Call 2 MUST NOT auto-complete the remaining last item because an earlier item was auto-ticked.
		_, _ = rig.mb.Update(12, 320, 200, makeTestJPEG(t, 320, 200, 12))
		out2 := rig.planner.runPostJSChokepoint(context.Background(), postJSChokepointInput{
			Goal:              "Fill and submit form",
			StepModel:         FlashLiteMiddleModel,
			StepDeclaredDone:  true,
			AllOK:             true,
			AllowDoneFastExit: true,
			PlanPending:       0,
			PostMutateFrameID: 12,
			InitialFrame:      makeTestJPEG(t, 320, 200, 12),
		})
		if out2.ConfirmedDone {
			t.Fatalf(
				"call 2: expected ConfirmedDone=false (multi-item plan must not chain auto-complete), got %+v",
				out2,
			)
		}
		if got := canvas.DecisionManifest().OpenItemCount; got != 1 {
			t.Fatalf("call 2: expected final item to remain open (OpenItemCount=1), got %d", got)
		}
	})
}
