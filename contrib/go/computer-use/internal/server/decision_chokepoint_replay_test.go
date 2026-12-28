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

package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/adk-recipes/contrib/go/computer-use/internal/actions"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/decisions"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/decisions/clickdriver"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/desktop"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/fastpath"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/jscanvas"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/safety"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/store"
)

// TestSyntheticChokepointReplay_DirectRepliesNeverDropped replays interactive
// whiteboard transcripts against a deterministic fake Decisions server to verify:
//   - Direct user corrections ("No, the goals was to create a five slides on Google."
//     at ambient_ignore=0.73, action=need_planner=0.81) inside the assistant reply
//     window are NEVER dropped as ambient_ignored.
//   - Follow-up imperatives ("the canvas and do it." at ambient_ignore=0.65,
//     action=need_planner=0.84) are NEVER dropped.
//   - True isolated filler ("one" at ambient_ignore=0.85, action=0.63 outside the
//     reply window) IS suppressed cleanly.
func TestSyntheticChokepointReplay_DirectRepliesNeverDropped(t *testing.T) {
	type mockVerdict struct {
		status     string
		statusProb float64
		action     string
		actionProb float64
	}
	verdicts := map[string]mockVerdict{
		"No, the goals was to create a five slides on Google.": {
			status: "ambient_ignore", statusProb: 0.73, action: "escalate_helium", actionProb: 0.81,
		},
		"the canvas and do it.": {
			status: "ambient_ignore", statusProb: 0.65, action: "escalate_helium", actionProb: 0.84,
		},
		"one": {
			status: "ambient_ignore", statusProb: 0.85, action: "escalate_helium", actionProb: 0.63,
		},
		"Okay.": {
			status: "ambient_ignore", statusProb: 0.91, action: "done", actionProb: 0.80,
		},
		"Actually write about WebSockets and caching instead.": {
			status: "replace_active", statusProb: 0.89, action: "escalate_helium", actionProb: 0.84,
		},
		"please stop booking that flight": {
			status: "cancel_stop", statusProb: 0.94, action: "escalate_helium", actionProb: 0.85,
		},
		"did you see the game last night": {
			status: "ambient_ignore", statusProb: 0.78, action: "escalate_helium", actionProb: 0.50,
		},
	}

	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Input []struct {
				Text string `json:"text"`
			} `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		allText := ""
		for _, b := range body.Input {
			allText += b.Text
		}
		trimmed := strings.TrimRight(allText, "\n")
		lastLine := trimmed
		if idx := strings.LastIndex(trimmed, "\n"); idx >= 0 {
			lastLine = trimmed[idx+1:]
		}
		if lastLine == "Utterance: trigger error after stop" {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		mu.Lock()
		v := mockVerdict{status: "act_now", statusProb: 0.90, action: "escalate_helium", actionProb: 0.90}
		for phrase, mv := range verdicts {
			if lastLine == "Utterance: "+phrase {
				v = mv
				break
			}
		}
		mu.Unlock()
		resp := map[string]any{
			"answers": map[string]any{
				"chunk_status": map[string]any{
					"choice":        v.status,
					"confidence":    v.statusProb,
					"probabilities": map[string]float64{v.status: v.statusProb},
				},
				"action_kind": map[string]any{
					"choice":        v.action,
					"confidence":    v.actionProb,
					"probabilities": map[string]float64{v.action: v.actionProb},
				},
				"is_risky":             map[string]any{"noul": 0.02},
				"needs_verbal_answer":  map[string]any{"noul": 0.05},
				"needs_deep_reasoning": map[string]any{"noul": 0.35},
			},
			"usage": map[string]any{"total_input_tokens": 320},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()

	st, err := store.Open(filepath.Join(t.TempDir(), "replay.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	hub, err := NewHub(HubConfig{Store: st})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer func() { _ = hub.Close() }()
	hub.decisionsClient = decisions.NewClient(decisions.Config{Endpoint: srv.URL, APIKey: "test-key"})

	hc := &hostConn{platform: "darwin"}
	hub.mu.Lock()
	hub.host = hc
	hub.mu.Unlock()

	countAmbientAudits := func() int {
		entries, err := st.ListAudit(50, 0)
		if err != nil {
			t.Fatalf("ListAudit: %v", err)
		}
		n := 0
		for _, e := range entries {
			if e.Kind == "ambient_ignored" {
				n++
			}
		}
		return n
	}

	// Case 1: 6s after assistant spoke -> "No, the goals was to create a five slides on Google." MUST NOT be dropped!
	hub.utteranceGate.NoteAssistantReply("Right now, we don't have a specific stated goal...")
	before := countAmbientAudits()
	_ = hub.routeViaSingleDecisionChokepoint(
		context.Background(),
		hc,
		nil,
		0,
		hub.stopEpoch.Load(),
		"No, the goals was to create a five slides on Google.",
		true,
		"voice_live",
		time.Now(),
	)
	if got := countAmbientAudits(); got != before {
		t.Fatalf(
			"direct user correction inside assistant reply window was wrongly dropped as ambient_ignored (audits %d -> %d)",
			before,
			got,
		)
	}

	// Case 2: Strong imperative ("the canvas and do it.", ambient=0.65, action=0.84) MUST NOT be dropped!
	before = countAmbientAudits()
	_ = hub.routeViaSingleDecisionChokepoint(
		context.Background(),
		hc,
		nil,
		0,
		hub.stopEpoch.Load(),
		"the canvas and do it.",
		true,
		"voice_live",
		time.Now(),
	)
	if got := countAmbientAudits(); got != before {
		t.Fatalf(
			"imperative utterance with action conf=0.84 was wrongly dropped as ambient_ignored (audits %d -> %d)",
			before,
			got,
		)
	}

	// Case 3: Genuine isolated filler ("one", ambient=0.85, action=0.63) outside reply window IS suppressed.
	hub.utteranceGate.Reset()
	before = countAmbientAudits()
	_ = hub.routeViaSingleDecisionChokepoint(
		context.Background(),
		hc,
		nil,
		0,
		hub.stopEpoch.Load(),
		"one",
		true,
		"voice_live",
		time.Now(),
	)
	if got := countAmbientAudits(); got != before+1 {
		t.Fatalf(
			"expected isolated filler 'one' (conf=0.85) to be suppressed as ambient_ignored (audits %d -> %d)",
			before,
			got,
		)
	}

	// Case 4: High-confidence no-action filler ("Okay.", ambient=0.91, action=done) outside question reply window IS suppressed.
	hub.utteranceGate.Reset()
	before = countAmbientAudits()
	_ = hub.routeViaSingleDecisionChokepoint(
		context.Background(),
		hc,
		nil,
		0,
		hub.stopEpoch.Load(),
		"Okay.",
		true,
		"voice_live",
		time.Now(),
	)
	if got := countAmbientAudits(); got != before+1 {
		t.Fatalf(
			"expected high-confidence no-action filler 'Okay.' to be suppressed as ambient_ignored (audits %d -> %d)",
			before,
			got,
		)
	}

	// Case 5 (P0 #1): "please stop booking that flight" (cancel_stop, >3 words) MUST cancel and NEVER launch a new turn!
	hub.fastHandsActive.Store(1)
	turnsBeforeStop := len(hub.sessionCtx.Snapshot().Turns)
	_ = hub.routeViaSingleDecisionChokepoint(
		context.Background(),
		hc,
		nil,
		0,
		hub.stopEpoch.Load(),
		"please stop booking that flight",
		true,
		"voice_live",
		time.Now(),
	)
	time.Sleep(30 * time.Millisecond)
	if len(hub.sessionCtx.Snapshot().Turns) != turnsBeforeStop {
		t.Fatalf(
			"P0 #1 regression: cancel_stop launched a new turn (turns %d -> %d)",
			turnsBeforeStop,
			len(hub.sessionCtx.Snapshot().Turns),
		)
	}

	// Case 7 (P1 #5): Ambient room chatter at 0.78 while a turn is active MUST be ignored
	// and MUST NOT kill the running task or record a new user turn!
	hub.utteranceGate.Reset()
	hub.fastHandsActive.Store(2)
	turnsBeforeAmbient := len(hub.sessionCtx.Snapshot().Turns)
	handledAmbient := hub.routeViaSingleDecisionChokepoint(
		context.Background(),
		hc,
		nil,
		0,
		hub.stopEpoch.Load(),
		"did you see the game last night",
		true,
		"voice_live",
		time.Now(),
	)
	time.Sleep(30 * time.Millisecond)
	if !handledAmbient || len(hub.sessionCtx.Snapshot().Turns) != turnsBeforeAmbient {
		t.Fatalf(
			"P1 #5 regression: room chatter while turn active was not ignored (handled=%v turns %d -> %d)",
			handledAmbient,
			turnsBeforeAmbient,
			len(hub.sessionCtx.Snapshot().Turns),
		)
	}
	hub.fastHandsActive.Store(1)

	// Case 8 (P1 #9): Decisions error after stopEpoch changed MUST return true (drop stale turn, do NOT fall through).
	staleEpoch := hub.stopEpoch.Load()
	hub.stopEpoch.Add(1)
	handledAfterStop := hub.routeViaSingleDecisionChokepoint(
		context.Background(),
		hc,
		nil,
		0,
		staleEpoch,
		"trigger error after stop",
		false,
		"text_ui",
		time.Now(),
	)
	if !handledAfterStop {
		t.Fatalf("P1 #9 regression: Decisions error bypassed stopEpoch re-check and fell through")
	}

	// Case 6: Mid-turn barge-in replacement (replace_active) cancels active turn and dispatches replacement goal!
	defer hub.fastHandsActive.Store(0)
	_ = hub.routeViaSingleDecisionChokepoint(
		context.Background(),
		hc,
		nil,
		0,
		hub.stopEpoch.Load(),
		"Actually write about WebSockets and caching instead.",
		true,
		"voice_live",
		time.Now(),
	)
	foundReplacement := false
	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		for _, tr := range hub.sessionCtx.Snapshot().Turns {
			if strings.Contains(tr.Text, "WebSockets and caching") {
				foundReplacement = true
				break
			}
		}
		if foundReplacement {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !foundReplacement {
		t.Fatalf(
			"expected barge-in replacement utterance to be dispatched and recorded in SessionContext, got turns=%+v",
			hub.sessionCtx.Snapshot().Turns,
		)
	}
}

func TestChokepointFeedsCanvasTailAndStagesUnlessPrivacyOrActive(t *testing.T) {
	t.Parallel()
	var (
		mu       sync.Mutex
		requests []string
	)
	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var raw json.RawMessage
		_ = json.NewDecoder(r.Body).Decode(&raw)
		bodyStr := string(raw)
		mu.Lock()
		requests = append(requests, bodyStr)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(bodyStr, `"No."`):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"answers": map[string]any{
					"chunk_status": map[string]any{
						"choice":        "ambient_ignore",
						"confidence":    0.92,
						"probabilities": map[string]float64{"ambient_ignore": 0.92},
					},
					"action_kind": map[string]any{
						"choice":        "done",
						"confidence":    0.90,
						"probabilities": map[string]float64{"done": 0.90},
					},
					"is_risky": map[string]any{"noul": 0.01},
				},
			})
		case strings.Contains(bodyStr, "stop playing"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"answers": map[string]any{
					"chunk_status": map[string]any{
						"choice":        "cancel_stop",
						"confidence":    0.95,
						"probabilities": map[string]float64{"cancel_stop": 0.95},
					},
					"action_kind": map[string]any{
						"choice":        "done",
						"confidence":    0.95,
						"probabilities": map[string]float64{"done": 0.95},
					},
					"is_risky": map[string]any{"noul": 0.01},
				},
			})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"answers": map[string]any{
					"chunk_status": map[string]any{
						"choice":        "ambient_ignore",
						"confidence":    0.90,
						"probabilities": map[string]float64{"ambient_ignore": 0.90},
					},
					"action_kind": map[string]any{
						"choice":        "done",
						"confidence":    0.90,
						"probabilities": map[string]float64{"done": 0.90},
					},
					"is_risky": map[string]any{"noul": 0.01},
				},
			})
		}
	}))
	defer decSrv.Close()

	st, err := store.Open(filepath.Join(t.TempDir(), "canvas-chokepoint.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	confirmEngine := safety.NewEngine(safety.EngineConfig{
		ProbeEnabled: false,
	})
	hub, err := NewHub(HubConfig{
		Store:             st,
		Safety:            confirmEngine,
		FastHandsOverride: optStr("1"),
		STTShadowOverride: optStr("0"),
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer func() { _ = hub.Close() }()
	hub.decisionsClient = decisions.NewClient(decisions.Config{APIKey: "k", Endpoint: decSrv.URL})

	hc := &hostConn{hostID: "canvas-cp-host", platform: "macos"}
	hub.mu.Lock()
	hub.host = hc
	hub.mu.Unlock()

	// Seed Canvas with a standing plan + two low-risk runnable stages.
	canvas := hub.planner.JSCanvas()
	seedCode := `
// PLAN: Play match and dismiss continue dialogs
// [ ] keep playing turns
// [ ] report final score
// @stage:dismiss_modal [risk=low] [repeatable=2] when: continue dialog | NOT when: dialog closed
// await say("dismissed");
// @stage:retry_503 [risk=low] [repeatable=2] when: 503 banner | NOT when: ok status
// await say("retrying");
return true;
`
	if res, err := canvas.RunOneShot(context.Background(), jscanvas.BlockSpec{
		Producer: jscanvas.ProducerPlanner,
		Code:     seedCode,
	}); err != nil || !res.OK {
		t.Fatalf("seed canvas failed: err=%v res=%+v", err, res)
	}
	man := canvas.DecisionManifest()
	if !man.Active || len(man.Runs) != 2 {
		t.Fatalf("expected active manifest with 2 runnable stages, got %+v", man)
	}

	// 1. Idle + non-private: chokepoint MUST receive CanvasTail and both SlotIDs (run_slot + target_slot).
	_ = hub.routeViaSingleDecisionChokepoint(
		context.Background(),
		hc,
		nil,
		0,
		hub.stopEpoch.Load(),
		"check screen",
		true,
		"voice_live",
		time.Now(),
	)
	mu.Lock()
	idleReq := requests[len(requests)-1]
	mu.Unlock()
	if !strings.Contains(idleReq, "Play match and dismiss continue dialogs") ||
		!strings.Contains(idleReq, `"run_slot"`) ||
		!strings.Contains(idleReq, man.Runs[0].ID) {
		t.Fatalf(
			"expected idle chokepoint request to include CanvasTail and SlotIDs (%s), got:\n%s",
			man.Runs[0].ID,
			idleReq,
		)
	}

	// 2. activeRunning: chokepoint MUST include CanvasTail (so active turn routing sees
	// the standing plan) while omitting run_slot/SlotIDs.
	hub.fastHandsActive.Store(1)
	_ = hub.routeViaSingleDecisionChokepoint(
		context.Background(),
		hc,
		nil,
		0,
		hub.stopEpoch.Load(),
		"keep going",
		true,
		"voice_live",
		time.Now(),
	)
	hub.fastHandsActive.Store(0)
	mu.Lock()
	activeReq := requests[len(requests)-1]
	mu.Unlock()
	if !strings.Contains(activeReq, "Play match and dismiss continue dialogs") ||
		strings.Contains(activeReq, `"run_slot"`) {
		t.Fatalf("expected activeRunning chokepoint to include CanvasTail and omit run_slot, got:\n%s", activeReq)
	}

	// 3. PrivacyPaused (SecureInput): chokepoint MUST omit CanvasTail and SlotIDs.
	hub.sessionCtx.UpdateUserActivity(false, false, true, false)
	_ = hub.routeViaSingleDecisionChokepoint(
		context.Background(),
		hc,
		nil,
		0,
		hub.stopEpoch.Load(),
		"check while secure",
		true,
		"voice_live",
		time.Now(),
	)
	hub.sessionCtx.UpdateUserActivity(false, false, false, false)
	mu.Lock()
	privReq := requests[len(requests)-1]
	mu.Unlock()
	if strings.Contains(privReq, "Play match and dismiss continue dialogs") || strings.Contains(privReq, `"run_slot"`) {
		t.Fatalf("expected privacyPaused chokepoint to omit CanvasTail and run_slot, got:\n%s", privReq)
	}

	// Re-seed Canvas after SecureInput sensitive wipe, then verify cancel_stop clears idle standing plan.
	if res, err := canvas.RunOneShot(context.Background(), jscanvas.BlockSpec{
		Producer: jscanvas.ProducerPlanner,
		Code:     seedCode,
	}); err != nil || !res.OK {
		t.Fatalf("re-seed canvas failed: err=%v res=%+v", err, res)
	}
	_ = hub.routeViaSingleDecisionChokepoint(
		context.Background(),
		hc,
		nil,
		0,
		hub.stopEpoch.Load(),
		"stop playing",
		true,
		"voice_live",
		time.Now(),
	)
	if gotPlan := canvas.ActivePlanHeader(); gotPlan != "" || canvas.DecisionManifest().Active {
		t.Fatalf(
			"expected cancel_stop to clear active Canvas standing plan, got plan=%q active=%v",
			gotPlan,
			canvas.DecisionManifest().Active,
		)
	}

	// 4. Bare negative ("No.") MUST be preserved (not dropped as ambient_ignored) when hasPendingConfirm() is true!
	hub.utteranceGate.Reset()
	confirmEng := safety.NewEngine(safety.EngineConfig{ProbeEnabled: true})
	hub.executor = actions.NewExecutor(actions.Config{
		Bridge: &fakeConnectedBridge{},
		Safety: confirmEng,
		FrameSnapshot: func() actions.FrameInfo {
			return actions.FrameInfo{FrameID: 1, Width: 1280, Height: 720, FocusedApp: "Safari"}
		},
	})
	confirmRes := hub.executor.Execute(context.Background(), protocol.ActionCommand{
		Kind: protocol.ActionHotkey,
		Args: map[string]any{"keys": []any{"cmd", "q"}},
	})
	if confirmRes.Status != "awaiting_user" || !hub.hasPendingConfirm() {
		t.Fatalf(
			"expected pending confirm, got status=%s err=%s pending=%v",
			confirmRes.Status,
			confirmRes.Error,
			hub.hasPendingConfirm(),
		)
	}
	countAmbient := func() int {
		evts, _ := st.ListAudit(64, 0)
		n := 0
		for _, e := range evts {
			if e.Kind == "ambient_ignored" {
				n++
			}
		}
		return n
	}
	beforeNo := countAmbient()
	_ = hub.routeViaSingleDecisionChokepoint(
		context.Background(),
		hc,
		nil,
		0,
		hub.stopEpoch.Load(),
		"No.",
		true,
		"voice_live",
		time.Now(),
	)
	if got := countAmbient(); got != beforeNo {
		t.Fatalf(
			"expected bare 'No.' preserved when hasPendingConfirm()==true (ambient audits %d -> %d)",
			beforeNo,
			got,
		)
	}
}

type fakeConnectedBridge struct{}

func (*fakeConnectedBridge) IsConnected() bool { return true }
func (*fakeConnectedBridge) SendPreMove(context.Context, int, int, protocol.ActionSpeed) error {
	return nil
}

func (*fakeConnectedBridge) SendAction(context.Context, protocol.ActionCommand) (actions.ActionAck, error) {
	return actions.ActionAck{OK: true}, nil
}
func (*fakeConnectedBridge) CancelAction(context.Context, string) error { return nil }
func (*fakeConnectedBridge) CaptureFreshCropDHash(context.Context, int, int) (string, error) {
	return "", nil
}
func (*fakeConnectedBridge) RequestFrame(context.Context) error { return nil }

func TestProactiveIdleSuppressionAndLiveVoiceAppendCanvasNote(t *testing.T) {
	t.Parallel()
	st, err := store.Open(filepath.Join(t.TempDir(), "proactive-idle-append.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	hub, err := NewHub(HubConfig{
		Store:             st,
		Safety:            safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
		FastHandsOverride: optStr("1"),
		STTShadowOverride: optStr("0"),
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer func() { _ = hub.Close() }()

	// Mid-turn live_voice_append records // [user]: onto Canvas when !privacyPaused.
	canvas := hub.planner.JSCanvas()
	if res, err := canvas.RunOneShot(context.Background(), jscanvas.BlockSpec{
		Producer: jscanvas.ProducerPlanner,
		Code:     "// PLAN: Draft report\nreturn true;",
	}); err != nil || !res.OK {
		t.Fatalf("seed canvas failed: err=%v res=%+v", err, res)
	}
	lease, _ := hub.BeginTurn(1, "Draft report", context.Background(), 5*time.Second, true, nil)
	defer lease.Release()
	_, _, appended := hub.tryAppendLiveVoiceDirectiveWithInbox("use the EU region", false, true)
	if !appended {
		t.Fatal("expected live_voice_append to succeed immediately on active TurnInbox")
	}
	doc := canvas.RenderDocument(1200)
	if !strings.Contains(doc, "// [user]: use the EU region") {
		t.Fatalf("expected Canvas RenderDocument to contain '// [user]: use the EU region', got:\n%s", doc)
	}
}

func TestVoiceRunSlotGatePartialNoLeakAndAutonomousWakesPreserved(t *testing.T) {
	t.Parallel()
	var (
		mu       sync.Mutex
		lastBody string
		nextKind = "ignore_item"
	)
	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var raw json.RawMessage
		_ = json.NewDecoder(r.Body).Decode(&raw)
		mu.Lock()
		lastBody = string(raw)
		kind := nextKind
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"answers": map[string]any{
				"chunk_status": map[string]any{
					"choice":        "act_now",
					"confidence":    0.95,
					"probabilities": map[string]float64{"act_now": 0.95},
				},
				"action_kind": map[string]any{
					"choice":        kind,
					"confidence":    0.90,
					"probabilities": map[string]float64{kind: 0.90},
				},
				"target_item": map[string]any{
					"choice":        "00",
					"confidence":    0.92,
					"probabilities": map[string]float64{"00": 0.92},
				},
				"is_risky": map[string]any{"noul": 0.02},
			},
		})
	}))
	defer decSrv.Close()

	st, err := store.Open(filepath.Join(t.TempDir(), "run-slot-gate.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	hub, err := NewHub(HubConfig{
		Store:             st,
		Safety:            safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
		FastHandsOverride: optStr("1"),
		STTShadowOverride: optStr("0"),
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer func() { _ = hub.Close() }()
	hub.decisionsClient = decisions.NewClient(decisions.Config{APIKey: "k", Endpoint: decSrv.URL})
	hc := &hostConn{hostID: "gate-host", platform: "macos"}
	hub.mu.Lock()
	hub.host = hc
	hub.mu.Unlock()
	hub.desktop.ApplyControlsSnapshot("Chrome", []desktop.Control{
		{Role: "AXButton", Label: "Upgrade now", X: 900, Y: 100},
	}, nil, "", "")

	canvas := hub.planner.JSCanvas()
	if res, err := canvas.RunOneShot(context.Background(), jscanvas.BlockSpec{
		Producer: jscanvas.ProducerPlanner,
		Code: `
// PLAN: Play turn-based match
// @stage:dismiss_modal [risk=low] when: continue dialog
// await say("dismissed");
return true;
`,
	}); err != nil || !res.OK {
		t.Fatalf("seed canvas failed: err=%v res=%+v", err, res)
	}
	man := canvas.DecisionManifest()
	if len(man.Runs) != 1 {
		t.Fatalf("expected 1 runnable stage, got %+v", man)
	}

	// 1. buildCanvasOpFromPrediction enforces §5 >= 0.80 & risky < 0.30 for run_slot,
	// >= 0.72 for scroll, and >= 0.48 for ignore_item.
	if op := hub.buildCanvasOpFromPrediction(man, 1, clickdriver.ClickPrediction{
		Action: "run_slot", PickedSlot: man.Runs[0].ID, Confidence: 0.79, RiskyProb: 0.02,
	}, false); op != nil {
		t.Fatalf("expected run_slot at 0.79 rejected, got %+v", op)
	}
	if op := hub.buildCanvasOpFromPrediction(man, 1, clickdriver.ClickPrediction{
		Action: "run_slot", PickedSlot: man.Runs[0].ID, Confidence: 0.90, RiskyProb: 0.30,
	}, false); op != nil {
		t.Fatalf("expected risky run_slot at 0.30 rejected, got %+v", op)
	}
	if op := hub.buildCanvasOpFromPrediction(man, 1, clickdriver.ClickPrediction{
		Action: "run_slot", PickedSlot: man.Runs[0].ID, Confidence: 0.80, RiskyProb: 0.05,
	}, false); op == nil || op.Do != jscanvas.OpRun {
		t.Fatalf("expected run_slot at 0.80 accepted, got %+v", op)
	}
	if op := hub.buildCanvasOpFromPrediction(man, 1, clickdriver.ClickPrediction{
		Action: "scroll_down", Confidence: 0.71, RiskyProb: 0.01,
	}, false); op != nil {
		t.Fatalf("expected scroll_down at 0.71 rejected, got %+v", op)
	}
	if op := hub.buildCanvasOpFromPrediction(man, 1, clickdriver.ClickPrediction{
		Action: "ignore_item", PickedLabel: "Upgrade now", Confidence: 0.47,
	}, false); op != nil {
		t.Fatalf("expected ignore_item at 0.47 rejected, got %+v", op)
	}

	// 2. Partial transcript MUST omit SlotIDs (no run_slot offered) and MUST return (false, false)
	// on ignore_item so it waits for final=true without firing or leaking PrecomputedDecision.
	routed, stale := hub.routeViaSingleDecisionChokepointWithPartial(
		context.Background(), hc, nil, 1, hub.stopEpoch.Load(), "ignore upgrade", true, "voice_live", time.Now(),
		true, true, false, nil,
	)
	if routed || stale {
		t.Fatalf("expected partial ignore_item to wait for final=true (routed=%v stale=%v)", routed, stale)
	}
	mu.Lock()
	partialBody := lastBody
	mu.Unlock()
	if strings.Contains(partialBody, `"run_slot"`) {
		t.Fatalf("expected partial chokepoint to omit run_slot, got:\n%s", partialBody)
	}
	if ignores := canvas.IgnoredObstacles(); len(ignores) != 0 {
		t.Fatalf("partial ignore_item must not mutate Canvas ignores, got %+v", ignores)
	}
}

// TestChokepointAmbientCalibrationAndActionReadbackKeepsRunJS verifies:
//   - Clear ambient_ignore chatter in 0.69..0.77 is suppressed cleanly outside
//     assistant reply windows while preserving question-reply windows (0.90) and
//     strongActionOverride.
//   - High NeedsReplyP (>= 0.55) + need_planner does NOT set QuestionOnly=true,
//     so action+readback prompts keep run_js (which includes say()).
func TestChokepointAmbientCalibrationAndActionReadbackKeepsRunJS(t *testing.T) {
	type mockVerdict struct {
		status      string
		statusProb  float64
		action      string
		actionProb  float64
		needsReplyP float64
	}
	verdicts := map[string]mockVerdict{
		"hey pass me the coffee mug": {
			status: "ambient_ignore", statusProb: 0.72, action: "escalate_helium", actionProb: 0.52,
		},
		"hmm interesting stuff": {
			status: "ambient_ignore", statusProb: 0.69, action: "done", actionProb: 0.71,
		},
		"the second row": {
			status: "ambient_ignore", statusProb: 0.85, action: "escalate_helium", actionProb: 0.60,
		},
		"click Project Helios and tell me the budget": {
			status: "act_now", statusProb: 0.94, action: "escalate_helium", actionProb: 0.92, needsReplyP: 0.88,
		},
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Input []struct {
				Text string `json:"text"`
			} `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		allText := ""
		for _, b := range body.Input {
			allText += b.Text
		}
		trimmed := strings.TrimRight(allText, "\n")
		lastLine := trimmed
		if idx := strings.LastIndex(trimmed, "\n"); idx >= 0 {
			lastLine = trimmed[idx+1:]
		}
		v := mockVerdict{status: "act_now", statusProb: 0.90, action: "escalate_helium", actionProb: 0.90}
		for phrase, mv := range verdicts {
			if lastLine == "Utterance: "+phrase {
				v = mv
				break
			}
		}
		resp := map[string]any{
			"answers": map[string]any{
				"chunk_status": map[string]any{
					"choice":        v.status,
					"confidence":    v.statusProb,
					"probabilities": map[string]float64{v.status: v.statusProb},
				},
				"action_kind": map[string]any{
					"choice":        v.action,
					"confidence":    v.actionProb,
					"probabilities": map[string]float64{v.action: v.actionProb},
				},
				"is_risky":             map[string]any{"noul": 0.02},
				"needs_verbal_answer":  map[string]any{"noul": v.needsReplyP},
				"needs_deep_reasoning": map[string]any{"noul": 0.25},
			},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()

	var (
		mu              sync.Mutex
		sawDispatched   bool
		sawRunJSTool    bool
		sawQuestionOnly bool
	)
	genaiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var raw json.RawMessage
		_ = json.NewDecoder(r.Body).Decode(&raw)
		bodyStr := string(raw)
		if strings.Contains(bodyStr, "Project Helios") {
			mu.Lock()
			sawDispatched = true
			sawRunJSTool = strings.Contains(bodyStr, `"run_js"`)
			sawQuestionOnly = strings.Contains(bodyStr, "VISUAL QUESTION") ||
				strings.Contains(bodyStr, "read-only visual question")
			mu.Unlock()
		}
		payload := []byte(
			`{"candidates":[{"content":{"role":"model","parts":[{"text":"Budget is $420k."}]},"finishReason":"STOP"}]}`,
		)
		if strings.Contains(r.URL.Path, "streamGenerateContent") {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: "))
			_, _ = w.Write(payload)
			_, _ = w.Write([]byte("\n\n"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(payload)
	}))
	defer genaiSrv.Close()
	t.Setenv("GOOGLE_GEMINI_BASE_URL", genaiSrv.URL)
	t.Setenv("GEMINI_API_KEY", "test-key")
	t.Setenv("GOOGLE_GENAI_USE_VERTEXAI", "false")

	st, err := store.Open(filepath.Join(t.TempDir(), "ambient-readback.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	hub, err := NewHub(HubConfig{
		Store:             st,
		FastHandsOverride: optStr("1"),
		STTShadowOverride: optStr("0"),
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer func() { _ = hub.Close() }()
	hub.decisionsClient = decisions.NewClient(decisions.Config{Endpoint: srv.URL, APIKey: "test-key"})
	_, _ = hub.mailbox.Update(1, 1280, 720, makeValidJPEG(t))

	hc := &hostConn{platform: "darwin"}
	hub.mu.Lock()
	hub.host = hc
	hub.mu.Unlock()

	countAmbient := func() int {
		entries, err := st.ListAudit(64, 0)
		if err != nil {
			t.Fatalf("ListAudit: %v", err)
		}
		n := 0
		for _, e := range entries {
			if e.Kind == "ambient_ignored" {
				n++
			}
		}
		return n
	}

	// 1. Mid-confidence ambient chatter (0.72) outside reply window IS suppressed.
	hub.utteranceGate.Reset()
	before := countAmbient()
	_ = hub.routeViaSingleDecisionChokepoint(
		context.Background(),
		hc,
		nil,
		0,
		hub.stopEpoch.Load(),
		"hey pass me the coffee mug",
		true,
		"voice_live",
		time.Now(),
	)
	if got := countAmbient(); got != before+1 {
		t.Fatalf("expected ambient chatter at 0.72 to be suppressed (audits %d -> %d)", before, got)
	}

	// 2. No-action filler at 0.69 outside reply window IS suppressed.
	hub.utteranceGate.Reset()
	before = countAmbient()
	_ = hub.routeViaSingleDecisionChokepoint(
		context.Background(),
		hc,
		nil,
		0,
		hub.stopEpoch.Load(),
		"hmm interesting stuff",
		true,
		"voice_live",
		time.Now(),
	)
	if got := countAmbient(); got != before+1 {
		t.Fatalf("expected no-action filler at 0.69 to be suppressed (audits %d -> %d)", before, got)
	}

	// 3. Direct reply inside question reply window at 0.85 (< 0.90) MUST NOT be suppressed.
	hub.utteranceGate.NoteAssistantReply("Which row would you like me to open?")
	before = countAmbient()
	_ = hub.routeViaSingleDecisionChokepoint(
		context.Background(),
		hc,
		nil,
		0,
		hub.stopEpoch.Load(),
		"the second row",
		true,
		"voice_live",
		time.Now(),
	)
	if got := countAmbient(); got != before {
		t.Fatalf("expected reply inside question window at 0.85 to be preserved (audits %d -> %d)", before, got)
	}
	deadline := time.Now().Add(2 * time.Second)
	for hub.FastHandsActive() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}

	// 4. Action+readback prompt with NeedsReplyP=0.88 + need_planner MUST pass QuestionOnly=false and keep run_js.
	hub.utteranceGate.Reset()
	_ = hub.routeViaSingleDecisionChokepoint(
		context.Background(),
		hc,
		nil,
		0,
		hub.stopEpoch.Load(),
		"click Project Helios and tell me the budget",
		true,
		"voice_live",
		time.Now(),
	)
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		done := sawDispatched
		mu.Unlock()
		if done {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	for hub.FastHandsActive() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	mu.Lock()
	gotDispatched := sawDispatched
	gotRunJS := sawRunJSTool
	gotQOnly := sawQuestionOnly
	mu.Unlock()
	if !gotDispatched {
		t.Fatal("expected action+readback prompt to dispatch to Planner")
	}
	if !gotRunJS {
		t.Fatal("expected action+readback prompt to keep run_js in Planner tools")
	}
	if gotQOnly {
		t.Fatal(
			"expected action+readback prompt with NeedsReplyP=0.88 to keep QuestionOnly=false (no question-only directive)",
		)
	}
}

func TestChokepointReplaceActiveNeedPlannerBypassesDuplicateDecisionHandsCall(t *testing.T) {
	var (
		mu       sync.Mutex
		decCalls []string
	)
	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var raw json.RawMessage
		_ = json.NewDecoder(r.Body).Decode(&raw)
		mu.Lock()
		decCalls = append(decCalls, string(raw))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"answers": map[string]any{
				"chunk_status": map[string]any{
					"choice":        "replace_active",
					"confidence":    0.94,
					"probabilities": map[string]float64{"replace_active": 0.94},
				},
				"action_kind": map[string]any{
					"choice":        "escalate_helium",
					"confidence":    0.91,
					"probabilities": map[string]float64{"escalate_helium": 0.91},
				},
				"is_risky":             map[string]any{"noul": 0.02},
				"needs_verbal_answer":  map[string]any{"noul": 0.05},
				"needs_deep_reasoning": map[string]any{"noul": 0.05},
			},
		})
	}))
	defer decSrv.Close()

	plannerDispatched := make(chan string, 1)
	genaiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case plannerDispatched <- r.URL.Path:
		default:
		}
		payload := []byte(
			`{"candidates":[{"content":{"role":"model","parts":[{"text":"Switched topic."}]},"finishReason":"STOP"}]}`,
		)
		if strings.Contains(r.URL.Path, "streamGenerateContent") {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: "))
			_, _ = w.Write(payload)
			_, _ = w.Write([]byte("\n\n"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(payload)
	}))
	defer genaiSrv.Close()
	t.Setenv("GOOGLE_GEMINI_BASE_URL", genaiSrv.URL)
	t.Setenv("GEMINI_API_KEY", "test-key")
	t.Setenv("GOOGLE_GENAI_USE_VERTEXAI", "false")

	st, err := store.Open(filepath.Join(t.TempDir(), "replace-active-bypass.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	decClient := decisions.NewClient(decisions.Config{
		Endpoint:   decSrv.URL,
		APIKey:     "test-key",
		HTTPClient: decSrv.Client(),
	})
	hub, err := NewHub(HubConfig{
		Store:             st,
		FastHandsOverride: optStr("1"),
		STTShadowOverride: optStr("0"),
		DecisionsRouter:   fastpath.NewDecisionsRouter(fastpath.DecisionsRouterConfig{Client: decClient}),
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer func() { _ = hub.Close() }()
	hub.decisionsClient = decClient
	_, _ = hub.mailbox.Update(1, 1280, 720, makeValidJPEG(t))
	hub.sessionCtx.UpdateAXControls(`[#1 button "Submit" (100,100)] [#2 button "Cancel" (200,100)]`, "")

	hc := &hostConn{platform: "darwin"}

	// Simulate an active turn so chokepoint runs active_turn_fast and returns replace_active + need_planner.
	hub.fastHandsActive.Store(1)
	defer hub.fastHandsActive.Store(0)
	handled := hub.routeViaSingleDecisionChokepoint(
		context.Background(),
		hc,
		nil,
		0,
		hub.stopEpoch.Load(),
		"Actually draft an email about Q3 goals instead",
		true,
		"voice_live",
		time.Now(),
	)
	if !handled {
		t.Fatal("expected replace_active chokepoint to handle utterance")
	}

	select {
	case <-plannerDispatched:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for replacement turn to reach Planner")
	}
	deadline := time.Now().Add(2 * time.Second)
	for hub.fastHandsActive.Load() > 1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}

	mu.Lock()
	gotCalls := len(decCalls)
	mu.Unlock()
	if gotCalls != 1 {
		t.Fatalf(
			"expected strictly 1 gemini-decision-2 call (chokepoint only, 0 duplicate decision_hands step=1 calls), got %d",
			gotCalls,
		)
	}
}

func TestPartialsNeverHedge(t *testing.T) {
	var (
		delayNs atomic.Int64
		calls   atomic.Int32
	)
	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if d := time.Duration(delayNs.Load()); d > 0 {
			select {
			case <-time.After(d):
			case <-r.Context().Done():
				return
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"answers": map[string]any{
				"chunk_status": map[string]any{
					"choice":        "wait_more",
					"probabilities": map[string]float64{"wait_more": 0.90, "act_now": 0.10},
				},
				"action_kind": map[string]any{
					"choice":        "escalate_helium",
					"probabilities": map[string]float64{"escalate_helium": 0.90},
				},
				"is_risky":             map[string]any{"noul": 0.02},
				"needs_verbal_answer":  map[string]any{"noul": 0.05},
				"needs_deep_reasoning": map[string]any{"noul": 0.10},
			},
		})
	}))
	defer decSrv.Close()

	st, err := store.Open(filepath.Join(t.TempDir(), "hedge.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	hub, err := NewHub(HubConfig{
		Store:             st,
		Safety:            safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
		FastHandsOverride: optStr("1"),
		STTShadowOverride: optStr("0"),
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer func() { _ = hub.Close() }()
	hub.decisionsClient = decisions.NewClient(decisions.Config{Endpoint: decSrv.URL, APIKey: "test-key"})

	hc := &hostConn{platform: "darwin"}
	hub.mu.Lock()
	hub.host = hc
	hub.mu.Unlock()

	runCase := func(name string, phase utterancePhase, delay time.Duration, wantCalls int32) {
		t.Helper()
		calls.Store(0)
		delayNs.Store(int64(delay))
		_ = hub.routeUtterance(context.Background(), utterance{
			Host:           hc,
			StartStopEpoch: hub.stopEpoch.Load(),
			Text:           "open the settings panel",
			Source:         "voice_live",
			Started:        time.Now(),
			Phase:          phase,
			FromPartial:    phase != phaseFinal,
			FilterAmbient:  true,
		})
		if got := calls.Load(); got != wantCalls {
			t.Fatalf("%s (delay=%s): HTTP calls = %d, want %d", name, delay, got, wantCalls)
		}
	}

	// Probes and partials must NEVER hedge even when latency exceeds the 300ms hedge delay.
	runCase("phaseProbe_slow", phaseProbe, 380*time.Millisecond, 1)
	runCase("phasePartial_slow", phasePartial, 380*time.Millisecond, 1)
	// Final below the 300ms hedge delay must NOT hedge (previously hedged at 70ms).
	runCase("phaseFinal_below_300ms", phaseFinal, 120*time.Millisecond, 1)
	// Final exceeding 300ms hedges once (2 total HTTP requests).
	runCase("phaseFinal_above_300ms", phaseFinal, 700*time.Millisecond, 2)
}
