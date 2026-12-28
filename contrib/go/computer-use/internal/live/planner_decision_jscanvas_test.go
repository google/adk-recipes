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
	"iter"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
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

type jsDecisionTestRig struct {
	planner  *Planner
	bridge   *fakePlannerBridge
	insp     *r2SnapInspector
	sc       *SessionContext
	desk     *desktop.State
	ov       *overlays.Store
	mb       *FrameMailbox
	mu       sync.Mutex
	heliumIn []string
	ovCount  int
}

func newJSDecisionTestRig(t *testing.T, decFn func(n int, text string) r2DecisionAns) *jsDecisionTestRig {
	t.Helper()
	t.Setenv("ADK_COMPUTER_USE_SUPERVISOR", "off")
	rig := &jsDecisionTestRig{
		insp: &r2SnapInspector{},
		sc:   NewSessionContext(),
		desk: desktop.NewState(),
		ov:   overlays.NewStore(),
		mb:   NewFrameMailbox(),
	}
	_, _ = rig.mb.Update(1, 320, 200, makeTestJPEG(t, 320, 200, 1))

	callN := 0
	ds := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Input []struct {
				Text string `json:"text"`
			} `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		txt := ""
		for _, b := range body.Input {
			txt += b.Text
		}
		rig.mu.Lock()
		callN++
		k := callN
		rig.mu.Unlock()
		a := decFn(k, txt)
		as := map[string]any{
			"kind": map[string]any{
				"choice":        a.kind,
				"confidence":    a.kp,
				"probabilities": map[string]float64{a.kind: a.kp},
			},
			"is_risky": map[string]any{"noul": a.risky},
		}
		if a.item != "" {
			as["item"] = map[string]any{
				"choice":        a.item,
				"confidence":    0.99,
				"probabilities": map[string]float64{a.item: 0.99},
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"answers": as})
	}))
	t.Cleanup(ds.Close)

	rig.bridge = &fakePlannerBridge{}
	exec := actions.NewExecutor(actions.Config{
		Bridge:       rig.bridge,
		Safety:       safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
		DedupeWindow: time.Nanosecond,
	})
	rig.planner = NewPlanner(Config{
		Mailbox:         rig.mb,
		Executor:        exec,
		Desktop:         rig.desk,
		Overlays:        rig.ov,
		SessionContext:  rig.sc,
		DecisionsClient: decisions.NewClient(decisions.Config{APIKey: "k", Endpoint: ds.URL}),
		OnOverlayChanged: func() {
			rig.mu.Lock()
			rig.ovCount++
			rig.mu.Unlock()
		},
	})
	t.Cleanup(rig.planner.CloseJSCanvas)

	rig.planner.generateStreamFn = func(ctx context.Context, model string, contents []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
		var b strings.Builder
		for _, c := range contents {
			for _, p := range c.Parts {
				if p.Text != "" {
					b.WriteString(p.Text + "\n")
				}
			}
		}
		rig.mu.Lock()
		rig.heliumIn = append(rig.heliumIn, b.String())
		rig.mu.Unlock()
		return func(y func(*genai.GenerateContentResponse, error) bool) {
			y(&genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{
					{
						Content: &genai.Content{
							Role:  "model",
							Parts: []*genai.Part{genai.NewPartFromText("Helium handled it.")},
						},
						FinishReason: genai.FinishReasonStop,
					},
				},
			}, nil)
		}
	}
	return rig
}

func TestDecisionHandsClickScrollAndStageRunOnCanvasWithGates(t *testing.T) {
	t.Run("click_executes_on_canvas_with_verify_and_producer_decisions", func(t *testing.T) {
		rig := newJSDecisionTestRig(t, func(n int, _ string) r2DecisionAns {
			return r2DecisionAns{kind: "done", kp: 0.95}
		})
		rig.insp.snap = cdp.DecisionDOMSnapshot{
			Items:   r2ButtonItems("Reports", "Settings"),
			DOMHash: "h-click",
		}

		res, err := rig.planner.RunTurnWithOptions(context.Background(), "Click Reports", TurnOptions{
			BrowserInspector:   rig.insp,
			PrecomputedDOMHash: "h-click",
			PrecomputedDecision: &clickdriver.ClickPrediction{
				Action:      "click",
				Confidence:  0.96,
				RiskyProb:   0.02,
				X:           100,
				Y:           100,
				PickedBoxID: "#b0",
				PickedLabel: "Reports",
				PickedRole:  "button",
			},
		})
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if res.Source != decisionHandsSource || res.ExitPath != "decision_done" || !res.CompletedNormally {
			t.Fatalf("unexpected TurnResult: %+v", res)
		}
		if len(rig.bridge.cmds) != 1 || rig.bridge.cmds[0].Kind != protocol.ActionClick {
			t.Fatalf("expected 1 click command, got %+v", rig.bridge.cmds)
		}
		if rig.bridge.cmds[0].SkipVisualVerify {
			t.Fatalf("OpClick must preserve dead-click visual verification (verify: true), got SkipVisualVerify=true")
		}
		snap := rig.planner.JSCanvas().Snapshot()
		if len(snap.Blocks) != 1 || snap.Blocks[0].Producer != jscanvas.ProducerDecisions {
			t.Fatalf("expected 1 ProducerDecisions block on JSCanvas, got %+v", snap.Blocks)
		}
		if !strings.Contains(snap.Blocks[0].Code, "verify: true") {
			t.Fatalf("expected click block to pass verify: true, got code=%q", snap.Blocks[0].Code)
		}
	})

	t.Run("scroll_down_executes_on_canvas_with_420_at_500_500", func(t *testing.T) {
		rig := newJSDecisionTestRig(t, func(n int, _ string) r2DecisionAns {
			return r2DecisionAns{kind: "done", kp: 0.95}
		})
		rig.insp.snap = cdp.DecisionDOMSnapshot{Items: nil, DOMHash: "h-scroll"}

		res, err := rig.planner.RunTurnWithOptions(context.Background(), "scroll down", TurnOptions{
			BrowserInspector: rig.insp,
			PrecomputedDecision: &clickdriver.ClickPrediction{
				Action:     "scroll_down",
				Confidence: 0.95,
				RiskyProb:  0.01,
			},
		})
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if res.Source != decisionHandsSource || !res.CompletedNormally {
			t.Fatalf("unexpected TurnResult: %+v", res)
		}
		if len(rig.bridge.cmds) != 1 || rig.bridge.cmds[0].Kind != protocol.ActionScroll {
			t.Fatalf("expected 1 scroll command, got %+v", rig.bridge.cmds)
		}
		cmd := rig.bridge.cmds[0]
		if gotX, _ := anyToInt(cmd.Args["x"]); gotX != 500 {
			t.Fatalf("scroll x=%v, want 500", cmd.Args["x"])
		}
		if gotY, _ := anyToInt(cmd.Args["y"]); gotY != 500 {
			t.Fatalf("scroll y=%v, want 500", cmd.Args["y"])
		}
		if gotDY, _ := anyToInt(cmd.Args["dy"]); gotDY != 420 {
			t.Fatalf("scroll dy=%v, want 420", cmd.Args["dy"])
		}
		snap := rig.planner.JSCanvas().Snapshot()
		if len(snap.Blocks) != 1 || snap.Blocks[0].Producer != jscanvas.ProducerDecisions {
			t.Fatalf("expected 1 ProducerDecisions scroll block, got %+v", snap.Blocks)
		}
	})

	t.Run("run_slot_respects_commit_gate_and_risk_gate_and_propagates_spoken", func(t *testing.T) {
		rig := newJSDecisionTestRig(t, func(n int, _ string) r2DecisionAns {
			return r2DecisionAns{kind: "done", kp: 0.95}
		})
		stageCode := strings.Join([]string{
			"// PLAN: dismiss cookie banner",
			"// @stage:dismiss_banner [risk=low] [repeatable=3] when: cookie banner visible",
			"// await click({ x: 320, y: 240, verify: true });",
			`// await say("Banner dismissed.");`,
		}, "\n")
		seedRes, err := rig.planner.JSCanvas().RunOneShot(context.Background(), jscanvas.BlockSpec{
			Producer: jscanvas.ProducerPlanner,
			Title:    "seed",
			Code:     stageCode,
		})
		if err != nil || !seedRes.OK {
			t.Fatalf("seed stage failed: err=%v res=%+v", err, seedRes)
		}
		man := rig.planner.JSCanvas().DecisionManifest()
		if len(man.Runs) != 1 {
			t.Fatalf("expected 1 runnable stage in manifest, got %+v", man)
		}
		slot := man.Runs[0]

		// 1) Rejected CommitGate (rejected asynchronously while pending) -> 0 actions executed.
		rejectedGate := NewTurnCommitGate()
		go func() {
			time.Sleep(15 * time.Millisecond)
			rejectedGate.Reject("ambient")
		}()
		resRej, err := rig.planner.RunTurnWithOptions(context.Background(), "dismiss banner", TurnOptions{
			CommitGate: rejectedGate,
			CanvasOp: &jscanvas.DecisionCanvasOp{
				Epoch:   man.Epoch,
				FrameID: 1,
				Do:      jscanvas.OpRun,
				Slot:    slot,
			},
		})
		if err != nil {
			t.Fatalf("rejected gate err=%v", err)
		}
		if !resRej.Cancelled && !resRej.IgnoredNOOP {
			t.Fatalf("expected Cancelled or IgnoredNOOP on rejected CommitGate, got %+v", resRej)
		}
		if len(rig.bridge.cmds) != 0 {
			t.Fatalf("expected 0 actions on rejected CommitGate, got %+v", rig.bridge.cmds)
		}

		// 2) RiskyProb >= 0.30 -> escalates cleanly to Helium, 0 stage actions executed.
		resRisky, err := rig.planner.RunTurnWithOptions(context.Background(), "dismiss banner", TurnOptions{
			PrecomputedDecision: &clickdriver.ClickPrediction{
				Action:     "run_slot",
				PickedSlot: slot.ID,
				Confidence: 0.95,
				RiskyProb:  0.42,
			},
		})
		if err != nil {
			t.Fatalf("risky run_slot err=%v", err)
		}
		if resRisky.Source != "planner" {
			t.Fatalf("expected escalation to planner on risky run_slot, got %+v", resRisky)
		}
		if len(rig.bridge.cmds) != 0 {
			t.Fatalf("expected 0 actions on risky run_slot, got %+v", rig.bridge.cmds)
		}

		// 3) Approved CommitGate + low risk -> executes stage on Canvas and propagates say().
		okGate := NewTurnCommitGate()
		okGate.Approve()
		resOK, err := rig.planner.RunTurnWithOptions(context.Background(), "dismiss banner", TurnOptions{
			CommitGate: okGate,
			CanvasOp: &jscanvas.DecisionCanvasOp{
				Epoch:   man.Epoch,
				FrameID: 1,
				Do:      jscanvas.OpRun,
				Slot:    slot,
			},
		})
		if err != nil {
			t.Fatalf("approved run_slot err=%v", err)
		}
		if resOK.Source != decisionHandsSource || !resOK.CompletedNormally {
			t.Fatalf("expected decision_hands completion, got %+v", resOK)
		}
		if !strings.Contains(resOK.Text, "Banner dismissed.") {
			t.Fatalf("expected spoken text propagated into TurnResult.Text, got %q", resOK.Text)
		}
		if len(rig.bridge.cmds) != 1 || rig.bridge.cmds[0].Kind != protocol.ActionClick {
			t.Fatalf("expected 1 click from stage, got %+v", rig.bridge.cmds)
		}
		// Verify OnSay updated Overlays and fired OnOverlayChanged.
		if snap := rig.ov.Snapshot(); snap.Banner == nil || !strings.Contains(snap.Banner.Text, "Banner dismissed.") {
			t.Fatalf("expected OnSay to show text banner, got %+v", snap.Banner)
		}
		rig.mu.Lock()
		ovCount := rig.ovCount
		rig.mu.Unlock()
		if ovCount == 0 {
			t.Fatal("expected OnOverlayChanged to be called on say()")
		}
	})

	t.Run("text_input_click_and_done_needs_reply_handoff_to_helium", func(t *testing.T) {
		rig := newJSDecisionTestRig(t, func(n int, _ string) r2DecisionAns {
			return r2DecisionAns{kind: "done", kp: 0.95}
		})
		items := r2ButtonItems("Search", "Submit")
		items[0].Tag = "input"
		items[0].Type = "text"
		items[0].Role = "input_text"
		rig.insp.snap = cdp.DecisionDOMSnapshot{Items: items, DOMHash: "h-input"}

		// 1) Editable text input click focuses then hands off to Helium (zero ActionTypeText!).
		resIn, err := rig.planner.RunTurnWithOptions(context.Background(), "search for quarterly revenue", TurnOptions{
			BrowserInspector:   rig.insp,
			PrecomputedDOMHash: "h-input",
			PrecomputedDecision: &clickdriver.ClickPrediction{
				Action:      "click",
				Confidence:  0.96,
				RiskyProb:   0.01,
				X:           100,
				Y:           100,
				PickedBoxID: "#b0",
				PickedLabel: "Search",
				PickedRole:  "input_text",
			},
		})
		if err != nil {
			t.Fatalf("text input handoff err=%v", err)
		}
		if resIn.Source != "planner" {
			t.Fatalf("expected handoff to planner after focusing text input, got %+v", resIn)
		}
		if len(rig.bridge.cmds) != 1 || rig.bridge.cmds[0].Kind != protocol.ActionClick {
			t.Fatalf("expected only focusing click (no flash-lite type_text), got %+v", rig.bridge.cmds)
		}

		// 2) Action == "done" with NeedsReplyP >= 0.55 hands off to Helium instead of replying "Done.".
		rig2 := newJSDecisionTestRig(t, func(n int, _ string) r2DecisionAns {
			return r2DecisionAns{kind: "done", kp: 0.95}
		})
		rig2.insp.snap = cdp.DecisionDOMSnapshot{Items: r2ButtonItems("Inbox", "Drafts"), DOMHash: "h-reply"}
		resReply, err := rig2.planner.RunTurnWithOptions(
			context.Background(),
			"what is the total balance?",
			TurnOptions{
				BrowserInspector:   rig2.insp,
				PrecomputedDOMHash: "h-reply",
				PrecomputedDecision: &clickdriver.ClickPrediction{
					Action:      "done",
					Confidence:  0.95,
					NeedsReplyP: 0.72,
				},
			},
		)
		if err != nil {
			t.Fatalf("done needs_reply handoff err=%v", err)
		}
		if resReply.Source != "planner" || resReply.Text != "Helium handled it." {
			t.Fatalf("expected NeedsReplyP>=0.55 done to hand off to Helium, got %+v", resReply)
		}
	})

	t.Run("propagates_ask_infeasible_and_safety_gate_from_canvas", func(t *testing.T) {
		// AskUser stage
		rigAsk := newJSDecisionTestRig(t, func(n int, _ string) r2DecisionAns {
			return r2DecisionAns{kind: "done", kp: 0.95}
		})
		_, err := rigAsk.planner.JSCanvas().RunOneShot(context.Background(), jscanvas.BlockSpec{
			Producer: jscanvas.ProducerPlanner,
			Code:     "// @stage:confirm_q3 [risk=low]\n// await ask(\"Send Q3 report now?\");",
		})
		if err != nil {
			t.Fatalf("seed ask stage: %v", err)
		}
		manAsk := rigAsk.planner.JSCanvas().DecisionManifest()
		resAsk, err := rigAsk.planner.RunTurnWithOptions(context.Background(), "proceed", TurnOptions{
			CanvasOp: &jscanvas.DecisionCanvasOp{
				Epoch:   manAsk.Epoch,
				FrameID: 1,
				Do:      jscanvas.OpRun,
				Slot:    manAsk.Runs[0],
			},
		})
		if err != nil {
			t.Fatalf("ask stage turn err=%v", err)
		}
		if !resAsk.AskUser || !resAsk.CompletedNormally || !strings.Contains(resAsk.Text, "Send Q3 report now?") {
			t.Fatalf("expected AskUser propagated, got %+v", resAsk)
		}

		// Infeasible stage
		rigInf := newJSDecisionTestRig(t, func(n int, _ string) r2DecisionAns {
			return r2DecisionAns{kind: "done", kp: 0.95}
		})
		_, err = rigInf.planner.JSCanvas().RunOneShot(context.Background(), jscanvas.BlockSpec{
			Producer: jscanvas.ProducerPlanner,
			Code:     "// @stage:report_blank [risk=low]\n// await infeasible(\"Page is offline.\");",
		})
		if err != nil {
			t.Fatalf("seed infeasible stage: %v", err)
		}
		manInf := rigInf.planner.JSCanvas().DecisionManifest()
		resInf, err := rigInf.planner.RunTurnWithOptions(context.Background(), "check page", TurnOptions{
			CanvasOp: &jscanvas.DecisionCanvasOp{
				Epoch:   manInf.Epoch,
				FrameID: 1,
				Do:      jscanvas.OpRun,
				Slot:    manInf.Runs[0],
			},
		})
		if err != nil {
			t.Fatalf("infeasible stage turn err=%v", err)
		}
		if !resInf.Infeasible || !resInf.CompletedNormally || !strings.Contains(resInf.Text, "Page is offline.") {
			t.Fatalf("expected Infeasible propagated, got %+v", resInf)
		}

		// Safety-blocked action (hard-deny on password vault) propagates StoppedForGate=true.
		rigGate := newJSDecisionTestRig(t, func(n int, _ string) r2DecisionAns {
			return r2DecisionAns{kind: "done", kp: 0.95}
		})
		rigGate.planner.cfg.Executor = actions.NewExecutor(actions.Config{
			Bridge:  rigGate.bridge,
			Desktop: rigGate.desk,
			FrameSnapshot: func() actions.FrameInfo {
				return actions.FrameInfo{
					FrameID:       1,
					FocusedApp:    "1Password",
					FocusedWindow: "Vault",
				}
			},
			Safety:       safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
			DedupeWindow: time.Nanosecond,
		})
		rigGate.planner.CloseJSCanvas()
		manGate := rigGate.planner.JSCanvas().DecisionManifest()
		resGate, err := rigGate.planner.RunTurnWithOptions(context.Background(), "click delete", TurnOptions{
			CanvasOp: &jscanvas.DecisionCanvasOp{
				Epoch:   manGate.Epoch,
				FrameID: 1,
				Do:      jscanvas.OpClick,
				X:       200,
				Y:       200,
				Label:   "Delete",
			},
		})
		if err != nil {
			t.Fatalf("safety gate turn err=%v", err)
		}
		if !resGate.StoppedForGate || resGate.ExitPath != "decision_safety_gate" {
			t.Fatalf("expected StoppedForGate=true + decision_safety_gate, got %+v", resGate)
		}
		if len(rigGate.bridge.cmds) != 0 {
			t.Fatalf("expected 0 bridge commands on hard-denied click, got %+v", rigGate.bridge.cmds)
		}
	})

	t.Run("sensitive_wipe_clears_canvas_and_ignores_via_op_ignore", func(t *testing.T) {
		rig := newJSDecisionTestRig(t, func(n int, _ string) r2DecisionAns {
			return r2DecisionAns{kind: "done", kp: 0.95}
		})
		_, err := rig.planner.JSCanvas().RunOneShot(context.Background(), jscanvas.BlockSpec{
			Producer: jscanvas.ProducerPlanner,
			Code:     "// PLAN: stay on dashboard\nawait store('k', 'v');",
		})
		if err != nil {
			t.Fatalf("seed plan: %v", err)
		}
		man := rig.planner.JSCanvas().DecisionManifest()
		if !man.Active {
			t.Fatalf("expected active manifest, got %+v", man)
		}

		// Execute OpIgnore via CanvasOp.
		resIgn, err := rig.planner.RunTurnWithOptions(context.Background(), "ignore upgrade banner", TurnOptions{
			CanvasOp: &jscanvas.DecisionCanvasOp{
				Epoch:   man.Epoch,
				FrameID: 1,
				Do:      jscanvas.OpIgnore,
				Label:   "Upgrade now",
			},
		})
		if err != nil || !resIgn.CompletedNormally || resIgn.Source != decisionHandsSource {
			t.Fatalf("OpIgnore failed: err=%v res=%+v", err, resIgn)
		}

		// Sensitive workspace entry wipes JSCanvas via SessionContext.SetOnSensitiveWipe.
		rig.sc.UpdateWorkspace("1Password", "Vault", "com.1password.1password", true)
		manAfter := rig.planner.JSCanvas().DecisionManifest()
		if manAfter.Active || manAfter.Epoch <= man.Epoch {
			t.Fatalf(
				"expected sensitive wipe to clear canvas and bump epoch (before=%d, after=%+v)",
				man.Epoch,
				manAfter,
			)
		}
	})

	t.Run("classify_annotate_and_cancel_wired_on_js_canvas", func(t *testing.T) {
		var classifyCalled bool
		ds := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			classifyCalled = true
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"answers": map[string]any{
					"ready": map[string]any{"noul": 0.91},
				},
			})
		}))
		t.Cleanup(ds.Close)

		ov := overlays.NewStore()
		ovChanged := 0
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 320, 200, makeTestJPEG(t, 320, 200, 2))
		br := &fakePlannerBridge{}
		p := NewPlanner(Config{
			Mailbox: mb,
			Executor: actions.NewExecutor(
				actions.Config{Bridge: br, Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false})},
			),
			Desktop:         desktop.NewState(),
			Overlays:        ov,
			SessionContext:  NewSessionContext(),
			DecisionsClient: decisions.NewClient(decisions.Config{APIKey: "k", Endpoint: ds.URL}),
			OnOverlayChanged: func() {
				ovChanged++
			},
		})
		t.Cleanup(p.CloseJSCanvas)

		res, err := p.JSCanvas().RunOneShot(context.Background(), jscanvas.BlockSpec{
			Producer: jscanvas.ProducerPlanner,
			Code: `
				const ans = await classify({ ready: "Is the dashboard ready?" }, { screenshot: true, resolution: "low" });
				await draw({ kind: "circle", x: 300, y: 200, label: "Here" });
				return ans.ready;
			`,
		})
		if err != nil || !res.OK {
			t.Fatalf("classify+draw block failed: err=%v res=%+v", err, res)
		}
		if !classifyCalled {
			t.Fatal("expected DecisionsClient to be called by classify()")
		}
		if m, ok := res.Result.(map[string]any); !ok || m["choice"] != "yes" {
			t.Fatalf("expected classify choice=yes, got %#v", res.Result)
		}
		if snap := ov.Snapshot(); len(snap.Annotations) != 1 || snap.Annotations[0].Label != "Here" {
			t.Fatalf("expected OnAnnotate to add annotation, got %+v", snap.Annotations)
		}
		if ovChanged == 0 {
			t.Fatal("expected OnOverlayChanged fired by draw()")
		}
		// Cancel() calls CancelAll without panicking or deadlocking.
		p.Cancel()
	})
}
