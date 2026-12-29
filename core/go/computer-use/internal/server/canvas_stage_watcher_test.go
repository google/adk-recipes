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
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"google.golang.org/genai"

	"github.com/google/adk-recipes/core/go/computer-use/internal/decisions"
	"github.com/google/adk-recipes/core/go/computer-use/internal/fastpath"
	"github.com/google/adk-recipes/core/go/computer-use/internal/jscanvas"
	"github.com/google/adk-recipes/core/go/computer-use/internal/live"
	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/core/go/computer-use/internal/safety"
	"github.com/google/adk-recipes/core/go/computer-use/internal/store"
)

type watcherTestEnv struct {
	hub          *Hub
	ts           *httptest.Server
	hostWS       *websocket.Conn
	slotApplies  *atomic.Int64 // scaled by 1000 (e.g. 940 -> 0.94)
	tickCalls    *atomic.Int32
	tickCalledCh chan struct{}
	actionsCh    chan map[string]any
	reqFrameCh   chan struct{}
}

func newCanvasStageWatcherTestEnv(t *testing.T) *watcherTestEnv {
	t.Helper()

	var slotApplies atomic.Int64
	slotApplies.Store(200) // 0.20 default (< 0.80)
	var tickCalls atomic.Int32
	tickCalledCh := make(chan struct{}, 32)

	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tickCalls.Add(1)
		select {
		case tickCalledCh <- struct{}{}:
		default:
		}
		p := float64(slotApplies.Load()) / 1000.0
		resp := map[string]any{
			"answers": map[string]any{
				"is_risky":     map[string]any{"noul": 0.02},
				"slot_applies": map[string]any{"noul": p},
			},
			"usage": map[string]any{"total_input_tokens": 180},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(decSrv.Close)

	decClient := decisions.NewClient(decisions.Config{
		Endpoint: decSrv.URL,
		APIKey:   "test-key",
	})
	router := fastpath.NewDecisionsRouter(fastpath.DecisionsRouterConfig{
		Client: decClient,
	})

	st, err := store.Open(filepath.Join(t.TempDir(), "watcher-test.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	const localID = "watcher-test-host"
	const localSecret = "watcher-test-secret-0123456789abcdef"

	hub, err := NewHub(HubConfig{
		Store:             st,
		Safety:            safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
		DecisionsRouter:   router,
		LocalHostID:       localID,
		LocalHostSecret:   localSecret,
		FastHandsOverride: optStr("1"),
		STTShadowOverride: optStr("0"),
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })

	ts := httptest.NewServer(hub.Handler())
	t.Cleanup(ts.Close)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	hostWS, err := dialAndAuth(t, ctx, wsURL(ts.URL, "/host"), localID, localSecret)
	if err != nil {
		t.Fatalf("dialAndAuth /host: %v", err)
	}
	t.Cleanup(func() { _ = hostWS.CloseNow() })

	actionsCh := make(chan map[string]any, 16)
	reqFrameCh := make(chan struct{}, 16)
	go func() {
		for {
			_, raw, err := hostWS.Read(ctx)
			if err != nil {
				return
			}
			var env map[string]any
			if json.Unmarshal(raw, &env) != nil {
				continue
			}
			switch env["type"] {
			case "action":
				select {
				case actionsCh <- env:
				default:
				}
				actionID := ""
				if cmdMap, ok := env["command"].(map[string]any); ok {
					actionID, _ = cmdMap["id"].(string)
				}
				if actionID == "" {
					actionID, _ = env["action_id"].(string)
				}
				if actionID == "" {
					actionID, _ = env["id"].(string)
				}
				ack, _ := json.Marshal(map[string]any{
					"type":             "action_ack",
					"action_id":        actionID,
					"ok":               true,
					"latency_ms":       4.0,
					"ax_state_changed": true,
				})
				_ = hostWS.Write(ctx, websocket.MessageText, ack)
			case "request_frame":
				select {
				case reqFrameCh <- struct{}{}:
				default:
				}
			}
		}
	}()

	return &watcherTestEnv{
		hub:          hub,
		ts:           ts,
		hostWS:       hostWS,
		slotApplies:  &slotApplies,
		tickCalls:    &tickCalls,
		tickCalledCh: tickCalledCh,
		actionsCh:    actionsCh,
		reqFrameCh:   reqFrameCh,
	}
}

func seedOneShotReplyStage(t *testing.T, hub *Hub) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	res, err := hub.planner.JSCanvas().RunOneShot(ctx, jscanvas.BlockSpec{
		Producer: jscanvas.ProducerPlanner,
		Goal:     "Watch reply and respond funnier",
		Code: `
// PLAN: Watch reply
// @stage:reply_funnier [risk=low] [repeatable=1] when: new reply visible | NOT when: still typing
// await click(300, 400);
// await say("Sent a funnier reply.");
return done("Watching for reply");
`,
	})
	if err != nil || !res.OK {
		t.Fatalf("seedOneShotReplyStage failed: err=%v res=%+v", err, res)
	}
	if got := hub.planner.JSCanvas().ActivePlanHeader(); got != "Watch reply" {
		t.Fatalf("expected ActivePlanHeader == %q, got %q", "Watch reply", got)
	}
	if runs := len(hub.planner.JSCanvas().DecisionManifest().Runs); runs != 1 {
		t.Fatalf("expected 1 armed [risk=low] stage, got %d", runs)
	}
}

func waitForCondition(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out after %s waiting for: %s", timeout, desc)
}

func (e *watcherTestEnv) pushFrame(t *testing.T, fid int64, jpeg []byte) {
	t.Helper()
	if _, err := e.hub.mailbox.Update(fid, 160, 90, jpeg); err != nil {
		t.Fatalf("mailbox.Update(%d): %v", fid, err)
	}
	e.hub.notifyCanvasStageWatcher()
}

func TestCanvasStageWatcherStaticDedupHashChangeAndSlotThreshold(t *testing.T) {
	env := newCanvasStageWatcherTestEnv(t)
	env.hub.canvasWatcher.setTimingsForTest(40*time.Millisecond, 5*time.Second, 10*time.Minute)

	frameA := makeDistinctPatternJPEG(t, 0)
	frameB := makeDistinctPatternJPEG(t, 1)
	frameC := makeDistinctPatternJPEG(t, 2)

	// 1. Seed initial frame and arm one-shot [risk=low] stage.
	env.pushFrame(t, 1, frameA)
	seedOneShotReplyStage(t, env.hub)
	env.hub.notifyCanvasStageWatcher()

	// 2. Rapid duplicate frames with identical hash -> 0 EvaluateCanvasTick calls.
	for fid := int64(2); fid <= 5; fid++ {
		env.pushFrame(t, fid, frameA)
		time.Sleep(15 * time.Millisecond)
	}
	time.Sleep(80 * time.Millisecond)
	if got := env.tickCalls.Load(); got != 0 {
		t.Fatalf("expected 0 EvaluateCanvasTick calls on rapid duplicate static frames, got %d", got)
	}

	// 3. Frame hash changes while slot_applies < 0.80 -> evaluates once, does NOT execute stage.
	env.slotApplies.Store(350) // 0.35 < 0.80
	env.pushFrame(t, 6, frameB)
	select {
	case <-env.tickCalledCh:
	case <-time.After(2 * time.Second):
		t.Fatal("expected EvaluateCanvasTick to fire on frame hash change")
	}
	time.Sleep(80 * time.Millisecond)
	if got := len(env.actionsCh); got != 0 {
		t.Fatalf("expected 0 actions while slot_applies < 0.80, got %d", got)
	}
	if got := env.hub.planner.JSCanvas().ActivePlanHeader(); got != "Watch reply" {
		t.Fatalf("expected watch plan to remain armed while slot_applies < 0.80, got %q", got)
	}

	// 4. Frame hash changes with slot_applies >= 0.80 -> uncomments & executes stage immediately!
	env.slotApplies.Store(940) // 0.94 >= 0.80
	env.pushFrame(t, 7, frameC)
	select {
	case act := <-env.actionsCh:
		cmdMap, _ := act["command"].(map[string]any)
		if kind, _ := cmdMap["kind"].(string); kind != "click" {
			t.Fatalf("expected click action command, got %+v", act)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("expected stage action click(300, 400) to execute when slot_applies >= 0.80")
	}

	// Plan retires cleanly once the one-shot stage completes, and say() banner is shown.
	waitForCondition(t, 2*time.Second, "one-shot stage plan retirement", func() bool {
		return env.hub.planner.JSCanvas().ActivePlanHeader() == "" &&
			len(env.hub.planner.JSCanvas().DecisionManifest().Runs) == 0
	})
	if snap := env.hub.Overlays().Snapshot(); snap.Banner == nil || snap.Banner.Text != "Sent a funnier reply." {
		t.Fatalf("expected say() overlay banner broadcast, got %+v", snap.Banner)
	}

	// Post-proactive frame refresh is triggered after action execution.
	select {
	case <-env.reqFrameCh:
	case <-time.After(2 * time.Second):
		t.Fatal("expected triggerPostProactiveFrameRefresh to send request_frame after stage execution")
	}
}

func TestCanvasStageWatcherSuppressedOnYieldPrivacyAndActiveTurn(t *testing.T) {
	env := newCanvasStageWatcherTestEnv(t)
	env.hub.canvasWatcher.setTimingsForTest(25*time.Millisecond, 5*time.Second, 10*time.Minute)
	env.slotApplies.Store(950) // would immediately fire if not suppressed

	env.pushFrame(t, 1, makeDistinctPatternJPEG(t, 0))
	seedOneShotReplyStage(t, env.hub)

	// 1. Suppressed while hostSafetyState == "yielded".
	env.hub.handleUserYield("physical_mouse")
	env.pushFrame(t, 2, makeDistinctPatternJPEG(t, 1))
	time.Sleep(80 * time.Millisecond)
	if got := env.tickCalls.Load(); got != 0 {
		t.Fatalf("expected 0 EvaluateCanvasTick calls while yielded, got %d", got)
	}

	// 2. Suppressed while privacyPaused (SecureInput).
	env.hub.maybeAutoResumeYieldedHost()
	env.hub.sessionCtx.UpdateUserActivity(false, false, true, false)
	env.pushFrame(t, 3, makeDistinctPatternJPEG(t, 2))
	time.Sleep(80 * time.Millisecond)
	if got := env.tickCalls.Load(); got != 0 {
		t.Fatalf("expected 0 EvaluateCanvasTick calls while privacyPaused, got %d", got)
	}
	env.hub.sessionCtx.UpdateUserActivity(false, false, false, false)
	if !env.hub.planner.JSCanvas().DecisionManifest().Active {
		t.Fatal("expected Canvas stage to survive SecureInput pause")
	}

	// 3. Suppressed while a user turn is active (FastHandsActive).
	lease, _ := env.hub.BeginTurn(1, "active user turn", context.Background(), 5*time.Second, true, nil)
	if !env.hub.FastHandsActive() {
		t.Fatal("expected FastHandsActive() == true")
	}
	env.pushFrame(t, 5, makeDistinctPatternJPEG(t, 4))
	time.Sleep(80 * time.Millisecond)
	if got := env.tickCalls.Load(); got != 0 {
		t.Fatalf("expected 0 EvaluateCanvasTick calls while FastHandsActive, got %d", got)
	}

	// 4. Suppressed while a safety review gate is pending.
	env.hub.releaseFastHandsLease(lease)
	gateDone := make(chan struct{})
	go func() {
		defer close(gateDone)
		_ = env.hub.Controller().AwaitConfirmation(context.Background(), "gate-1", "pending test gate", 2*time.Second)
	}()
	waitForCondition(t, time.Second, "pending safety gate registered", env.hub.hasPendingSafetyGate)
	env.pushFrame(t, 6, makeDistinctPatternJPEG(t, 5))
	time.Sleep(80 * time.Millisecond)
	if got := env.tickCalls.Load(); got != 0 {
		t.Fatalf("expected 0 EvaluateCanvasTick calls while safety gate pending, got %d", got)
	}
	env.hub.Controller().CancelAll("test_done")
	<-gateDone

	// 5. Once unblocked, a fresh frame change fires and executes the stage cleanly.
	env.pushFrame(t, 7, makeDistinctPatternJPEG(t, 6))
	select {
	case <-env.actionsCh:
	case <-time.After(3 * time.Second):
		t.Fatal("expected stage to fire once all blockers cleared")
	}
	waitForCondition(t, 2*time.Second, "stage completed and plan retired after unblock", func() bool {
		return env.hub.planner.JSCanvas().ActivePlanHeader() == ""
	})
}

func TestCanvasStageWatcherStaticHeartbeatAndIdleTTL(t *testing.T) {
	env := newCanvasStageWatcherTestEnv(t)
	env.slotApplies.Store(200) // NOOP

	frameA := makeDistinctPatternJPEG(t, 0)
	env.pushFrame(t, 1, frameA)
	seedOneShotReplyStage(t, env.hub)

	// Configure fast deterministic heartbeat (60ms) and generous TTL (5s) first.
	env.hub.canvasWatcher.setTimingsForTest(20*time.Millisecond, 60*time.Millisecond, 5*time.Second)
	env.hub.notifyCanvasStageWatcher()

	// On static screen with no newer FrameID, heartbeat requests a fresh frame from host.
	select {
	case <-env.reqFrameCh:
	case <-time.After(2 * time.Second):
		t.Fatal("expected static heartbeat to call RequestFrame while watch stage is armed")
	}
	// Still 0 EvaluateCanvasTick calls because no newer FrameID has arrived yet.
	if got := env.tickCalls.Load(); got != 0 {
		t.Fatalf("expected 0 EvaluateCanvasTick calls without newer FrameID, got %d", got)
	}

	// Host responds with a newer FrameID (same hash, subtle UI change below dHash threshold).
	env.pushFrame(t, 2, frameA)
	select {
	case <-env.tickCalledCh:
	case <-time.After(2 * time.Second):
		t.Fatal("expected static heartbeat to evaluate once newer FrameID arrived after >= staticHeartbeat")
	}

	// Shorten idle TTL to verify expired watch plan retires cleanly.
	env.hub.canvasWatcher.setTimingsForTest(20*time.Millisecond, 40*time.Millisecond, 120*time.Millisecond)
	waitForCondition(t, 2*time.Second, "idle TTL retires expired watch plan", func() bool {
		return env.hub.planner.JSCanvas().ActivePlanHeader() == ""
	})
}

func TestCanvasStageWatcherZeroGoroutineLeaksOnHubClose(t *testing.T) {
	// Warm up runtime before sampling baseline goroutines.
	runtime.GC()
	time.Sleep(20 * time.Millisecond)
	base := runtime.NumGoroutine()

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			st, err := store.Open(filepath.Join(t.TempDir(), "leak.db"))
			if err != nil {
				t.Errorf("store.Open: %v", err)
				return
			}
			hub, err := NewHub(HubConfig{
				Store:             st,
				Safety:            safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
				FastHandsOverride: optStr("1"),
				STTShadowOverride: optStr("0"),
			})
			if err != nil {
				_ = st.Close()
				t.Errorf("NewHub: %v", err)
				return
			}
			hub.notifyCanvasStageWatcher()
			if err := hub.Close(); err != nil {
				t.Errorf("hub.Close: %v", err)
			}
			_ = st.Close()
		}()
	}
	wg.Wait()

	// Allow any finalized runtime/sqlite helpers to settle, then check goroutine count.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		runtime.GC()
		if runtime.NumGoroutine() <= base+2 {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("possible goroutine leak after Hub.Close(): baseline=%d after=%d", base, runtime.NumGoroutine())
}

func TestCanvasStageWatcherSpinnerBackoffAndInstantSnapBack(t *testing.T) {
	// 1. Verify adaptive NOOP backoff schedule & instant snap-back rules.
	min := 200 * time.Millisecond
	hb := 2 * time.Second
	if got := canvasWatcherEffectiveInterval(min, hb, 3, 0, false, false); got != 200*time.Millisecond {
		t.Fatalf("noop=0 interval = %s, want 200ms", got)
	}
	if got := canvasWatcherEffectiveInterval(min, hb, 3, 1, false, false); got != 500*time.Millisecond {
		t.Fatalf("noop=1 interval = %s, want 500ms", got)
	}
	if got := canvasWatcherEffectiveInterval(min, hb, 3, 2, false, false); got != 1000*time.Millisecond {
		t.Fatalf("noop=2 interval = %s, want 1000ms", got)
	}
	if got := canvasWatcherEffectiveInterval(min, hb, 3, 4, false, false); got != 1500*time.Millisecond {
		t.Fatalf("noop=4 interval = %s, want 1500ms cap", got)
	}
	// Big visual jump (Hamming >= 6) or AX change snaps straight back to 200ms.
	if got := canvasWatcherEffectiveInterval(min, hb, 6, 4, false, false); got != 200*time.Millisecond {
		t.Fatalf("big visual jump snap-back = %s, want 200ms", got)
	}
	if got := canvasWatcherEffectiveInterval(min, hb, 3, 4, true, false); got != 200*time.Millisecond {
		t.Fatalf("AX change snap-back = %s, want 200ms", got)
	}

	// 2. End-to-end: after NOOPs build spinner backoff, an AX-only snapshot change
	// via handleAXControlsSnapshot wakes the watcher on a static screen, snaps back
	// from backoff, and fires the armed stage without waiting for the 5s heartbeat.
	env := newCanvasStageWatcherTestEnv(t)
	env.slotApplies.Store(200)
	env.pushFrame(t, 1, makeDistinctPatternJPEG(t, 0))
	seedOneShotReplyStage(t, env.hub)
	env.hub.canvasWatcher.setTimingsForTest(60*time.Millisecond, 5*time.Second, 5*time.Minute)
	env.hub.notifyCanvasStageWatcher()
	waitForCondition(t, time.Second, "watcher armed", func() bool {
		env.hub.canvasWatcher.mu.Lock()
		defer env.hub.canvasWatcher.mu.Unlock()
		return env.hub.canvasWatcher.armed
	})

	env.pushFrame(t, 2, makeDistinctPatternJPEG(t, 1))
	select {
	case <-env.tickCalledCh:
	case <-time.After(2 * time.Second):
		t.Fatal("expected first visual change to evaluate")
	}
	waitForCondition(t, time.Second, "consecutiveNoops == 1", func() bool {
		env.hub.canvasWatcher.mu.Lock()
		defer env.hub.canvasWatcher.mu.Unlock()
		return env.hub.canvasWatcher.consecutiveNoops == 1
	})

	env.pushFrame(t, 3, makeDistinctPatternJPEG(t, 2))
	select {
	case <-env.tickCalledCh:
	case <-time.After(2 * time.Second):
		t.Fatal("expected second visual change to evaluate")
	}
	waitForCondition(t, time.Second, "consecutiveNoops == 2", func() bool {
		env.hub.canvasWatcher.mu.Lock()
		defer env.hub.canvasWatcher.mu.Unlock()
		return env.hub.canvasWatcher.consecutiveNoops == 2
	})

	// Static screen (no new frame pushed): AX snapshot change alone on an unchanged
	// FrameID must request a fresh frame (NOT resend identical JPEG bytes), and once
	// the fresh frame arrives it snaps back to minInterval (60ms) instead of waiting
	// for spinner backoff or the 5s heartbeat.
	env.slotApplies.Store(940)
	beforeAXTicks := env.tickCalls.Load()
	start := time.Now()
	env.hub.handleAXControlsSnapshot(map[string]any{
		"app": "Messages",
		"controls": []any{
			map[string]any{
				"id":    1,
				"role":  "AXButton",
				"label": "Reply to new message",
				"x":     300,
				"y":     400,
				"w":     120,
				"h":     30,
			},
		},
	})
	select {
	case <-env.reqFrameCh:
	case <-time.After(2 * time.Second):
		t.Fatal("expected AX-only change on unchanged FrameID to request a fresh frame")
	}
	if got := env.tickCalls.Load(); got != beforeAXTicks {
		t.Fatalf("expected 0 identical-JPEG ticks before fresh frame arrives, got %d", got-beforeAXTicks)
	}
	// Deliver the fresh frame (even with identical hash); pending AX change snaps back immediately.
	env.pushFrame(t, 4, makeDistinctPatternJPEG(t, 2))
	select {
	case <-env.actionsCh:
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("expected AX snap-back well before 5s heartbeat, took %s", elapsed)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("expected fresh frame after AX snapshot change to snap back from backoff and fire stage")
	}
}

func TestCanvasStageWatcherCanceledTickDoesNotCorruptState(t *testing.T) {
	tickStarted := make(chan struct{}, 4)
	tickCanceled := make(chan struct{}, 4)
	secondTickDone := make(chan struct{}, 4)
	var blockFirstTick atomic.Bool
	unblockCleanup := make(chan struct{})

	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if blockFirstTick.CompareAndSwap(true, false) {
			select {
			case tickStarted <- struct{}{}:
			default:
			}
			select {
			case <-r.Context().Done():
				select {
				case tickCanceled <- struct{}{}:
				default:
				}
			case <-unblockCleanup:
			}
			return
		}
		resp := map[string]any{
			"answers": map[string]any{
				"is_risky":     map[string]any{"noul": 0.02},
				"slot_applies": map[string]any{"noul": 0.20},
			},
			"usage": map[string]any{"total_input_tokens": 180},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
		select {
		case secondTickDone <- struct{}{}:
		default:
		}
	}))
	t.Cleanup(decSrv.Close)
	t.Cleanup(func() { close(unblockCleanup) })

	decClient := decisions.NewClient(decisions.Config{
		Endpoint: decSrv.URL,
		APIKey:   "test-key",
	})
	router := fastpath.NewDecisionsRouter(fastpath.DecisionsRouterConfig{Client: decClient})

	st, err := store.Open(filepath.Join(t.TempDir(), "watcher-cancel.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	hub, err := NewHub(HubConfig{
		Store:             st,
		Safety:            safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
		DecisionsRouter:   router,
		FastHandsOverride: optStr("1"),
		STTShadowOverride: optStr("0"),
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })

	hub.canvasWatcher.setTimingsForTest(25*time.Millisecond, 5*time.Second, 5*time.Minute)

	frameA := makeDistinctPatternJPEG(t, 0)
	frameB := makeDistinctPatternJPEG(t, 1)
	if _, err := hub.mailbox.Update(1, 160, 90, frameA); err != nil {
		t.Fatalf("mailbox.Update(1): %v", err)
	}
	seedOneShotReplyStage(t, hub)
	hub.notifyCanvasStageWatcher()
	waitForCondition(t, time.Second, "watcher armed at frame 1", func() bool {
		hub.canvasWatcher.mu.Lock()
		defer hub.canvasWatcher.mu.Unlock()
		return hub.canvasWatcher.armed && hub.canvasWatcher.lastEvaluatedFrameID == 1
	})

	// Drain any startup warmup notification on secondTickDone before blocking the watcher tick.
	for len(secondTickDone) > 0 {
		<-secondTickDone
	}
	blockFirstTick.Store(true)

	// Push distinct frame 2 so watcher starts EvaluateCanvasTick.
	if _, err := hub.mailbox.Update(2, 160, 90, frameB); err != nil {
		t.Fatalf("mailbox.Update(2): %v", err)
	}
	hub.notifyCanvasStageWatcher()

	select {
	case <-tickStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("expected watcher tick to start")
	}

	// Barge-in with a user turn to cancel the in-flight watcher tick.
	lease, _ := hub.BeginTurn(1, "user barge-in", context.Background(), 5*time.Second, true, nil)

	select {
	case <-tickCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("expected user barge-in to cancel in-flight watcher tick")
	}

	// Give the watcher goroutine a brief moment to unwind inspect() after cancellation.
	time.Sleep(60 * time.Millisecond)

	hub.canvasWatcher.mu.Lock()
	noops := hub.canvasWatcher.consecutiveNoops
	lastFID := hub.canvasWatcher.lastEvaluatedFrameID
	hub.canvasWatcher.mu.Unlock()
	if noops != 0 {
		t.Fatalf("canceled tick must not increment consecutiveNoops, got %d", noops)
	}
	if lastFID != 1 {
		t.Fatalf("canceled tick must not overwrite lastEvaluatedFrameID (want 1, got %d)", lastFID)
	}

	// Once user turn releases, watcher wakes and evaluates frame 2 cleanly.
	hub.releaseFastHandsLease(lease)
	select {
	case <-secondTickDone:
	case <-time.After(2 * time.Second):
		t.Fatal("expected watcher to evaluate frame 2 after user turn released")
	}
	waitForCondition(t, time.Second, "post-cancel real NOOP recorded", func() bool {
		hub.canvasWatcher.mu.Lock()
		defer hub.canvasWatcher.mu.Unlock()
		return hub.canvasWatcher.consecutiveNoops == 1 && hub.canvasWatcher.lastEvaluatedFrameID == 2
	})
}

func TestCanvasHasRunnableStagesZeroAllocs(t *testing.T) {
	env := newCanvasStageWatcherTestEnv(t)
	c := env.hub.planner.JSCanvas()
	if c.HasRunnableStages() {
		t.Fatal("expected HasRunnableStages() == false before seeding")
	}
	seedOneShotReplyStage(t, env.hub)
	if !c.HasRunnableStages() {
		t.Fatal("expected HasRunnableStages() == true after seeding [risk=low] stage")
	}
	if !env.hub.hasArmedCanvasStages() {
		t.Fatal("expected Hub.hasArmedCanvasStages() == true")
	}
	allocs := testing.AllocsPerRun(50, func() {
		if !c.HasRunnableStages() {
			t.Fatal("unexpected false")
		}
	})
	if allocs != 0 {
		t.Fatalf("expected HasRunnableStages() to allocate 0, got %.1f allocs/op", allocs)
	}
	c.ClearPlan("test_clear")
	if c.HasRunnableStages() {
		t.Fatal("expected HasRunnableStages() == false after ClearPlan")
	}
}

func TestCanvasStageWatcherSuppressedWhileUserTypingOrSpeaking(t *testing.T) {
	env := newCanvasStageWatcherTestEnv(t)
	env.hub.canvasWatcher.setTimingsForTest(25*time.Millisecond, 5*time.Second, 10*time.Minute)
	env.slotApplies.Store(950) // would fire immediately if not suppressed

	// 1. Seed initial frame and arm the [risk=low] stage.
	env.pushFrame(t, 1, makeDistinctPatternJPEG(t, 0))
	seedOneShotReplyStage(t, env.hub)
	env.hub.notifyCanvasStageWatcher()
	waitForCondition(t, time.Second, "watcher armed on initial frame", func() bool {
		env.hub.canvasWatcher.mu.Lock()
		defer env.hub.canvasWatcher.mu.Unlock()
		return env.hub.canvasWatcher.armed && env.hub.canvasWatcher.lastEvaluatedFrameID == 1
	})

	// 2. Mark user busy (typing + composer focused) and push a changed frame.
	// Watcher must NOT fire, must NOT reset w.armed, and must NOT rebaseline lastEvaluatedFrameID.
	env.hub.sessionCtx.UpdateUserActivity(true, true, false, false)
	env.pushFrame(t, 2, makeDistinctPatternJPEG(t, 1))
	time.Sleep(100 * time.Millisecond)
	if got := env.tickCalls.Load(); got != 0 {
		t.Fatalf("expected 0 EvaluateCanvasTick calls while user typing/composer focused, got %d", got)
	}
	if got := len(env.actionsCh); got != 0 {
		t.Fatalf("expected 0 actions while user busy, got %d", got)
	}
	env.hub.canvasWatcher.mu.Lock()
	stillArmed := env.hub.canvasWatcher.armed
	lastFID := env.hub.canvasWatcher.lastEvaluatedFrameID
	env.hub.canvasWatcher.mu.Unlock()
	if !stillArmed {
		t.Fatal("expected watcher to stay armed while user busy")
	}
	if lastFID != 1 {
		t.Fatalf("expected watcher NOT to rebaseline frame while user busy (want 1, got %d)", lastFID)
	}

	// 3. Clearing user activity via os:user_idle immediately wakes the watcher
	// and fires on the already-changed frame without needing another frame push.
	env.hub.handleOSReactiveEvent(map[string]any{
		"source": "os:user_idle",
		"kind":   "state",
		"payload": map[string]any{
			"user_active":      false,
			"composer_focused": false,
			"secure_input":     false,
			"screen_locked":    false,
		},
	})
	select {
	case act := <-env.actionsCh:
		cmdMap, _ := act["command"].(map[string]any)
		if kind, _ := cmdMap["kind"].(string); kind != "click" {
			t.Fatalf("expected click action after user idle wake, got %+v", act)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("expected armed stage to wake and fire immediately once user activity cleared")
	}
	waitForCondition(t, 2*time.Second, "one-shot stage retired after idle wake", func() bool {
		return env.hub.planner.JSCanvas().ActivePlanHeader() == ""
	})

	// 4. Re-arm and verify direct voice speech (directVADActive) also suppresses
	// clicking without rebaselining, and flushing VAD wakes and fires cleanly.
	env.pushFrame(t, 3, makeDistinctPatternJPEG(t, 2))
	seedOneShotReplyStage(t, env.hub)
	env.hub.notifyCanvasStageWatcher()
	waitForCondition(t, time.Second, "watcher re-armed on frame 3", func() bool {
		env.hub.canvasWatcher.mu.Lock()
		defer env.hub.canvasWatcher.mu.Unlock()
		return env.hub.canvasWatcher.armed && env.hub.canvasWatcher.lastEvaluatedFrameID == 3
	})
	beforeTicks := env.tickCalls.Load()
	env.hub.directVADMu.Lock()
	env.hub.directVADActive = true
	env.hub.directVADMu.Unlock()
	env.pushFrame(t, 4, makeDistinctPatternJPEG(t, 3))
	time.Sleep(100 * time.Millisecond)
	if got := env.tickCalls.Load(); got != beforeTicks {
		t.Fatalf("expected 0 new EvaluateCanvasTick calls while user speaking, got %d", got-beforeTicks)
	}
	env.hub.flushDirectAudioVAD("test_speech_end")
	select {
	case <-env.actionsCh:
	case <-time.After(3 * time.Second):
		t.Fatal("expected armed stage to wake and fire once user speech ended")
	}
}

func TestCanvasStageWatcherDoesNotRaceShortVoiceCommandOnFinalTranscript(t *testing.T) {
	// Verify that when a user finishes speaking a short two-word command while a
	// [risk=low] stage is armed and a frame arrived during speech, the watcher
	// does NOT race ahead to grab fastHandsActive (which would make voice routing
	// see Active turn: YES and drop short commands via append_active).
	var sawActiveTurn atomic.Int32
	var launched atomic.Int32
	var slowTick atomic.Bool
	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		bodyStr := string(body)
		if strings.Contains(bodyStr, "Active turn: YES") {
			sawActiveTurn.Add(1)
		}
		if slowTick.Load() && strings.Contains(bodyStr, "slot_applies") {
			time.Sleep(120 * time.Millisecond)
		}
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(bodyStr, "chunk_status") {
			if strings.Contains(bodyStr, "Active turn: YES") {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"answers": map[string]any{
						"chunk_status": map[string]any{
							"choice":        "append_active",
							"probabilities": map[string]float64{"append_active": 0.95},
						},
					},
					"usage": map[string]any{"total_input_tokens": 180},
				})
				return
			}
			launched.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"answers": map[string]any{
					"chunk_status": map[string]any{
						"choice":        "act_now",
						"probabilities": map[string]float64{"act_now": 0.95},
					},
					"is_risky": map[string]any{"noul": 0.02},
					"click_action": map[string]any{
						"choice":        "click_box",
						"probabilities": map[string]float64{"click_box": 0.95},
					},
					"target_box": map[string]any{"choice": "a0", "probabilities": map[string]float64{"a0": 0.95}},
				},
				"usage": map[string]any{"total_input_tokens": 180},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"answers": map[string]any{
				"is_risky":     map[string]any{"noul": 0.02},
				"slot_applies": map[string]any{"noul": 0.10},
			},
			"usage": map[string]any{"total_input_tokens": 180},
		})
	}))
	t.Cleanup(decSrv.Close)

	decClient := decisions.NewClient(decisions.Config{
		Endpoint: decSrv.URL,
		APIKey:   "test-key",
	})
	router := fastpath.NewDecisionsRouter(fastpath.DecisionsRouterConfig{
		Client: decClient,
	})
	st, err := store.Open(filepath.Join(t.TempDir(), "watcher-voice-race.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	const localID = "watcher-voice-host"
	const localSecret = "watcher-voice-secret-0123456789abcdef"
	hub, err := NewHub(HubConfig{
		Store:             st,
		Safety:            safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
		DecisionsRouter:   router,
		LocalHostID:       localID,
		LocalHostSecret:   localSecret,
		FastHandsOverride: optStr("1"),
		STTShadowOverride: optStr("0"),
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })

	hub.canvasWatcher.mu.Lock()
	hub.canvasWatcher.minInterval = 10 * time.Millisecond
	hub.canvasWatcher.staticHeartbeat = 2 * time.Second
	hub.canvasWatcher.mu.Unlock()

	ts := httptest.NewServer(hub.Handler())
	t.Cleanup(ts.Close)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	hostWS, err := dialAndAuth(t, ctx, wsURL(ts.URL, "/host"), localID, localSecret)
	if err != nil {
		t.Fatalf("dialAndAuth /host: %v", err)
	}
	t.Cleanup(func() { _ = hostWS.CloseNow() })
	go func() {
		for {
			_, raw, err := hostWS.Read(ctx)
			if err != nil {
				return
			}
			var msg map[string]any
			if json.Unmarshal(raw, &msg) == nil && msg["type"] == "action" {
				ack, _ := json.Marshal(map[string]any{
					"type":   "action_result",
					"req_id": msg["req_id"],
					"ok":     true,
					"status": "ok",
				})
				_ = hostWS.Write(ctx, websocket.MessageText, ack)
			}
		}
	}()
	waitForCondition(t, 2*time.Second, "host registered", func() bool {
		hub.mu.RLock()
		defer hub.mu.RUnlock()
		return hub.host != nil
	})

	slowTick.Store(true)
	_, _ = hub.mailbox.Update(1, 1280, 800, makeDistinctPatternJPEG(t, 0))
	seedOneShotReplyStage(t, hub)
	hub.notifyCanvasStageWatcher()
	waitForCondition(t, time.Second, "watcher armed on frame 1", func() bool {
		hub.canvasWatcher.mu.Lock()
		defer hub.canvasWatcher.mu.Unlock()
		return hub.canvasWatcher.armed && hub.canvasWatcher.lastEvaluatedFrameID == 1
	})

	hub.mu.RLock()
	hc := hub.host
	hub.mu.RUnlock()
	for i := 0; i < 10; i++ {
		hub.directVADMu.Lock()
		hub.directVADActive = true
		hub.directVADMu.Unlock()
		_, _ = hub.mailbox.Update(int64(i+2), 1280, 800, makeDistinctPatternJPEG(t, i+1))
		hub.notifyCanvasStageWatcher()

		// Non-empty final user transcript: watcher must NOT be woken before routing.
		hub.directVADMu.Lock()
		hub.directVADActive = false
		hub.directVADMu.Unlock()
		if hub.fastHandsActive.Load() != 0 {
			t.Fatalf("iter %d: fastHandsActive=%d before voice routing, want 0", i, hub.fastHandsActive.Load())
		}
		handled, stale := hub.routeViaSingleDecisionChokepointWithPartial(
			context.Background(), hc, nil, 0, hub.stopEpoch.Load(),
			"archive it", false, "voice", time.Now(), false, false, false, nil,
		)
		if stale || !handled {
			t.Fatalf("iter %d: handled=%v stale=%v, want handled=true stale=false", i, handled, stale)
		}
		waitForCondition(t, 2*time.Second, "turn finished", func() bool {
			return hub.fastHandsActive.Load() == 0
		})
	}
	if got := sawActiveTurn.Load(); got != 0 {
		t.Fatalf("voice chokepoint saw Active turn: YES %d times, want 0", got)
	}
	if got := launched.Load(); got != 10 {
		t.Fatalf("voice command launched %d/10 times, want 10", got)
	}
}

func TestWatcherStopsOnIdenticalBytesButKeepsPolling(t *testing.T) {
	env := newCanvasStageWatcherTestEnv(t)
	env.slotApplies.Store(200) // NOOP

	frameA := makeDistinctPatternJPEG(t, 0)
	env.pushFrame(t, 1, frameA)
	seedOneShotReplyStage(t, env.hub)

	env.hub.canvasWatcher.setTimingsForTest(10*time.Millisecond, 30*time.Millisecond, 5*time.Second)
	env.hub.notifyCanvasStageWatcher()

	// 1. First static heartbeat requests a frame; pushing identical bytes evaluates ONCE.
	select {
	case <-env.reqFrameCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for 1st static request_frame")
	}
	env.pushFrame(t, 2, frameA)
	select {
	case <-env.tickCalledCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for 1st static EvaluateCanvasTick")
	}
	waitForCondition(t, time.Second, "staticNoops recorded as 1", func() bool {
		env.hub.canvasWatcher.mu.Lock()
		defer env.hub.canvasWatcher.mu.Unlock()
		return env.hub.canvasWatcher.staticNoops == 1
	})

	// Drain any queued request_frame before waiting for the next poll.
	for len(env.reqFrameCh) > 0 {
		<-env.reqFrameCh
	}

	// 2. Second static heartbeat requests a frame; pushing identical bytes SKIPS Decisions.
	select {
	case <-env.reqFrameCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for 2nd static request_frame")
	}
	env.pushFrame(t, 3, frameA)
	waitForCondition(t, 2*time.Second, "watcher advanced lastEvaluatedFrameID to 3 on skip", func() bool {
		env.hub.canvasWatcher.mu.Lock()
		defer env.hub.canvasWatcher.mu.Unlock()
		return env.hub.canvasWatcher.lastEvaluatedFrameID == 3
	})
	if got := env.tickCalls.Load(); got != 1 {
		t.Fatalf("expected 1 EvaluateCanvasTick after identical-bytes frame 3, got %d", got)
	}

	// 3. Polling MUST continue after skipping: a 3rd request_frame arrives.
	for len(env.reqFrameCh) > 0 {
		<-env.reqFrameCh
	}
	select {
	case <-env.reqFrameCh:
	case <-time.After(2 * time.Second):
		t.Fatal("expected watcher to keep polling (3rd request_frame) after identical-bytes skip")
	}
	if got := env.tickCalls.Load(); got != 1 {
		t.Fatalf("expected tickCalls to remain 1 while screen bytes unchanged, got %d", got)
	}

	// 4. Genuine new pixel content (different bytes -> new ContentTS) resumes evaluation.
	frameB := makeDistinctPatternJPEG(t, 1)
	env.pushFrame(t, 4, frameB)
	select {
	case <-env.tickCalledCh:
	case <-time.After(2 * time.Second):
		t.Fatal("expected EvaluateCanvasTick to resume when new pixel content arrived")
	}
	if got := env.tickCalls.Load(); got != 2 {
		t.Fatalf("expected 2 EvaluateCanvasTick calls after changed frame 4, got %d", got)
	}
}

func TestWatcherIntervalModeStillReevaluates(t *testing.T) {
	var tickCalls atomic.Int32
	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tickCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"answers": map[string]any{
				"is_risky":     map[string]any{"noul": 0.02},
				"slot_applies": map[string]any{"noul": 0.15},
			},
			"usage": map[string]any{"total_input_tokens": 180},
		})
	}))
	t.Cleanup(decSrv.Close)

	decClient := decisions.NewClient(decisions.Config{Endpoint: decSrv.URL, APIKey: "test-key"})
	router := fastpath.NewDecisionsRouter(fastpath.DecisionsRouterConfig{Client: decClient})

	st, err := store.Open(filepath.Join(t.TempDir(), "watcher-interval.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	var (
		clockMu sync.Mutex
		now     = time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	)
	fakeClock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	hub, err := NewHub(HubConfig{
		Store:             st,
		Safety:            safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
		DecisionsRouter:   router,
		Clock:             fakeClock,
		FastHandsOverride: optStr("1"),
		STTShadowOverride: optStr("0"),
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })

	// Seed an interval-mode watch plan ([watch=2s]).
	ctx := context.Background()
	res, err := hub.planner.JSCanvas().RunOneShot(ctx, jscanvas.BlockSpec{
		Producer: jscanvas.ProducerPlanner,
		Goal:     "Poll build status",
		Code: `
// PLAN: [watch=2s] Poll build status
// @stage:report_ready [risk=low] [repeatable=1] when: build passed | NOT when: building
// await say("Build passed.");
return done("Polling build status");
`,
	})
	if err != nil || !res.OK {
		t.Fatalf("RunOneShot interval stage: err=%v res=%+v", err, res)
	}
	if man := hub.planner.JSCanvas().DecisionManifest(); man.WatchMode != "interval" {
		t.Fatalf("WatchMode = %q, want %q", man.WatchMode, "interval")
	}

	frameA := makeDistinctPatternJPEG(t, 0)
	if _, err := hub.mailbox.Update(1, 160, 90, frameA); err != nil {
		t.Fatalf("mailbox.Update(1): %v", err)
	}
	// Arm the watcher on frame 1.
	hub.canvasWatcher.inspect(ctx, false)

	// Push 3 consecutive frames with IDENTICAL bytes (same ContentTS) across interval ticks.
	for fid := int64(2); fid <= 4; fid++ {
		advance(10 * time.Second)
		if _, err := hub.mailbox.Update(fid, 160, 90, frameA); err != nil {
			t.Fatalf("mailbox.Update(%d): %v", fid, err)
		}
		hub.canvasWatcher.inspect(ctx, true)
	}

	if got := tickCalls.Load(); got != 3 {
		t.Fatalf("interval-mode EvaluateCanvasTick calls = %d, want 3 (must not skip on identical ContentTS)", got)
	}
}

func TestCanvasStageWatcherStandingWatchPlanWakesPlannerWhileMovingMouse(t *testing.T) {
	var tickCalls atomic.Int32
	var plannerCalls atomic.Int32

	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		tickCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"answers": map[string]any{
				"is_risky":     map[string]any{"noul": 0.02},
				"plan_applies": map[string]any{"noul": 0.92},
			},
			"usage": map[string]any{"total_input_tokens": 180},
		})
	}))
	t.Cleanup(decSrv.Close)

	geminiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if strings.Contains(r.URL.Path, "streamGenerateContent") {
			plannerCalls.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			payload, _ := json.Marshal(map[string]any{
				"candidates": []any{
					map[string]any{
						"content": map[string]any{
							"role": "model",
							"parts": []any{
								map[string]any{
									"functionCall": map[string]any{
										"name": "run_js",
										"args": map[string]any{
											"code": `await draw({ kind: "circle", x: 320, y: 420, w: 48, h: 48, label: "B" }); await say("Question 11: suggested answer is B."); done();`,
											"done": true,
										},
									},
								},
							},
						},
					},
				},
			})
			_, _ = w.Write([]byte("data: " + string(payload) + "\n\n"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"COMPLETE"}]}}]}`))
	}))
	t.Cleanup(geminiSrv.Close)

	gClient, err := genai.NewClient(context.Background(), &genai.ClientConfig{
		APIKey:      "test-key",
		Backend:     genai.BackendGeminiAPI,
		HTTPClient:  geminiSrv.Client(),
		HTTPOptions: genai.HTTPOptions{BaseURL: geminiSrv.URL},
	})
	if err != nil {
		t.Fatalf("genai.NewClient: %v", err)
	}

	st, err := store.Open(filepath.Join(t.TempDir(), "watcher-standing-plan.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	decClient := decisions.NewClient(decisions.Config{Endpoint: decSrv.URL, APIKey: "test-key"})
	router := fastpath.NewDecisionsRouter(fastpath.DecisionsRouterConfig{Client: decClient})
	hub, err := NewHub(HubConfig{
		Store:             st,
		Safety:            safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
		DecisionsRouter:   router,
		FastHandsOverride: optStr("1"),
		STTShadowOverride: optStr("0"),
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })

	hub.planner = live.NewPlanner(live.Config{
		GenAIClient:     gClient,
		DecisionsClient: decClient,
		Mailbox:         hub.mailbox,
		Executor:        hub.executor,
		Overlays:        hub.overlays,
		SessionContext:  hub.sessionCtx,
		HostBridge:      hub,
		Settings:        func() protocol.Settings { return protocol.DefaultSettings() },
	})
	hub.canvasWatcher.setTimingsForTest(20*time.Millisecond, 5*time.Second, 10*time.Minute)

	// Seed a standing [watch=on_change] co-pilot plan with ZERO @stage: blocks.
	ctx := context.Background()
	res, err := hub.planner.JSCanvas().RunOneShot(ctx, jscanvas.BlockSpec{
		Producer: jscanvas.ProducerPlanner,
		Goal:     "Circle the suggested answer for every new question",
		Code: `
// PLAN: [watch=on_change] Circle the suggested answer for every new question
return done("Watching for new questions.");
`,
	})
	if err != nil || !res.OK {
		t.Fatalf("RunOneShot standing plan: err=%v res=%+v", err, res)
	}
	if man := hub.planner.JSCanvas().DecisionManifest(); !man.Active || man.WatchMode != "on_change" || len(man.Runs) != 0 {
		t.Fatalf("unexpected manifest: %+v", man)
	}

	// Arm on Frame 1.
	if _, err := hub.mailbox.Update(1, 160, 90, makeDistinctPatternJPEG(t, 0)); err != nil {
		t.Fatalf("mailbox.Update(1): %v", err)
	}
	hub.notifyCanvasStageWatcher()
	waitForCondition(t, time.Second, "watcher armed on standing [watch=on_change] plan without stages", func() bool {
		hub.canvasWatcher.mu.Lock()
		defer hub.canvasWatcher.mu.Unlock()
		return hub.canvasWatcher.armed && hub.canvasWatcher.lastEvaluatedFrameID == 1
	})

	// Simulate user actively moving the mouse (pointer-only activity) as Question 11 appears.
	hub.handleOSReactiveEvent(map[string]any{
		"source": "os:user_idle",
		"kind":   "opportunity",
		"payload": map[string]any{
			"user_active":      true,
			"composer_focused": false,
			"secure_input":     false,
			"screen_locked":    false,
			"reason":           "mouse_move",
		},
	})
	if _, err := hub.mailbox.Update(2, 160, 90, makeDistinctPatternJPEG(t, 1)); err != nil {
		t.Fatalf("mailbox.Update(2): %v", err)
	}
	hub.notifyCanvasStageWatcher()

	waitForCondition(t, 3*time.Second, "standing watch plan woke Planner while moving mouse", func() bool {
		return plannerCalls.Load() >= 1 && len(hub.overlays.Snapshot().Annotations) >= 1
	})
	if got := tickCalls.Load(); got != 1 {
		t.Fatalf("expected 1 EvaluateCanvasTick call for Frame 2, got %d", got)
	}
	// Standing watch plan must remain active for Question 12 and not re-fire on Frame 2.
	time.Sleep(80 * time.Millisecond)
	if got := plannerCalls.Load(); got != 1 {
		t.Fatalf("expected no duplicate Planner wake on unchanged Frame 2, got %d", got)
	}
	if man := hub.planner.JSCanvas().DecisionManifest(); !man.Active || man.WatchMode != "on_change" {
		t.Fatalf("standing watch plan must stay armed after proactive turn, got %+v", man)
	}

	// Upgrading from mouse_move to active typing/clicking (no mouse_move reason) MUST suppress watcher.
	hub.handleOSReactiveEvent(map[string]any{
		"source": "os:user_idle",
		"kind":   "opportunity",
		"payload": map[string]any{
			"user_active":      true,
			"composer_focused": false,
			"secure_input":     false,
			"screen_locked":    false,
		},
	})
	if _, err := hub.mailbox.Update(3, 160, 90, makeDistinctPatternJPEG(t, 2)); err != nil {
		t.Fatalf("mailbox.Update(3): %v", err)
	}
	hub.notifyCanvasStageWatcher()
	time.Sleep(80 * time.Millisecond)
	if got := plannerCalls.Load(); got != 1 {
		t.Fatalf("expected active non-pointer user_active to suppress watcher, got plannerCalls=%d", got)
	}
}

func TestCanvasStageWatcherPreservesPreYieldBaselineAcrossUserClick(t *testing.T) {
	env := newCanvasStageWatcherTestEnv(t)
	env.hub.canvasWatcher.setTimingsForTest(20*time.Millisecond, 5*time.Second, 10*time.Minute)
	env.slotApplies.Store(950)

	// 1. Arm stage on Frame 1.
	env.pushFrame(t, 1, makeDistinctPatternJPEG(t, 0))
	seedOneShotReplyStage(t, env.hub)
	env.hub.notifyCanvasStageWatcher()
	waitForCondition(t, time.Second, "watcher armed on frame 1", func() bool {
		env.hub.canvasWatcher.mu.Lock()
		defer env.hub.canvasWatcher.mu.Unlock()
		return env.hub.canvasWatcher.armed && env.hub.canvasWatcher.lastEvaluatedFrameID == 1
	})

	// 2. User clicks Next Question -> triggers user_yield (mouse_click).
	// Frame 2 (new page) arrives while hostSafetyState == "yielded".
	env.hub.handleUserYield("mouse_click")
	env.pushFrame(t, 2, makeDistinctPatternJPEG(t, 1))
	time.Sleep(80 * time.Millisecond)
	if got := env.tickCalls.Load(); got != 0 {
		t.Fatalf("expected 0 ticks while yielded, got %d", got)
	}

	// 3. Auto-resume after 1.5s idle -> watcher MUST immediately fire on Frame 2 without needing Frame 3.
	env.hub.maybeAutoResumeYieldedHost()
	select {
	case <-env.actionsCh:
	case <-time.After(3 * time.Second):
		t.Fatal("expected armed watcher to fire immediately on Frame 2 after yield auto-resumed")
	}
}

func TestSoftYieldPassiveMouseLetsZeroMutationFinishAndFencesOSMutations(t *testing.T) {
	runCase := func(t *testing.T, jsCode string, autoResumeBeforeReply bool) (live.TurnResult, error, int) {
		t.Helper()
		llmEntered := make(chan struct{}, 1)
		releaseLLM := make(chan struct{})
		var clickCount atomic.Int32

		geminiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			if strings.Contains(r.URL.Path, "streamGenerateContent") {
				select {
				case llmEntered <- struct{}{}:
				default:
				}
				<-releaseLLM
				w.Header().Set("Content-Type", "text/event-stream")
				payload, _ := json.Marshal(map[string]any{
					"candidates": []any{
						map[string]any{
							"content": map[string]any{
								"role": "model",
								"parts": []any{
									map[string]any{
										"functionCall": map[string]any{
											"name": "run_js",
											"args": map[string]any{
												"code": jsCode,
												"done": true,
											},
										},
									},
								},
							},
						},
					},
				})
				_, _ = w.Write([]byte("data: " + string(payload) + "\n\n"))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"COMPLETE"}]}}]}`))
		}))
		t.Cleanup(geminiSrv.Close)

		gClient, err := genai.NewClient(context.Background(), &genai.ClientConfig{
			APIKey:      "test-key",
			Backend:     genai.BackendGeminiAPI,
			HTTPClient:  geminiSrv.Client(),
			HTTPOptions: genai.HTTPOptions{BaseURL: geminiSrv.URL},
		})
		if err != nil {
			t.Fatalf("genai.NewClient: %v", err)
		}

		st, err := store.Open(filepath.Join(t.TempDir(), "soft-yield-turn.db"))
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		t.Cleanup(func() { _ = st.Close() })

		const localID = "soft-yield-host"
		const localSecret = "soft-yield-secret-0123456789abcdef"

		hub, err := NewHub(HubConfig{
			Store:             st,
			Safety:            safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
			LocalHostID:       localID,
			LocalHostSecret:   localSecret,
			FastHandsOverride: optStr("1"),
			STTShadowOverride: optStr("0"),
		})
		if err != nil {
			t.Fatalf("NewHub: %v", err)
		}
		t.Cleanup(func() { _ = hub.Close() })

		hub.planner = live.NewPlanner(live.Config{
			GenAIClient:    gClient,
			Mailbox:        hub.mailbox,
			Executor:       hub.executor,
			Overlays:       hub.overlays,
			SessionContext: hub.sessionCtx,
			HostBridge:     hub,
			Settings:       func() protocol.Settings { return protocol.DefaultSettings() },
		})

		ts := httptest.NewServer(hub.Handler())
		t.Cleanup(ts.Close)

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		t.Cleanup(cancel)
		hostWS, err := dialAndAuth(t, ctx, wsURL(ts.URL, "/host"), localID, localSecret)
		if err != nil {
			t.Fatalf("dial /host: %v", err)
		}
		t.Cleanup(func() { _ = hostWS.Close(websocket.StatusNormalClosure, "") })

		go func() {
			for {
				_, data, rErr := hostWS.Read(context.Background())
				if rErr != nil {
					return
				}
				var msg map[string]any
				if json.Unmarshal(data, &msg) != nil {
					continue
				}
				if msg["type"] == "action" {
					clickCount.Add(1)
					cmdMap, _ := msg["command"].(map[string]any)
					id, _ := cmdMap["id"].(string)
					ackBytes, _ := json.Marshal(map[string]any{
						"type":      "action_ack",
						"action_id": id,
						"ok":        true,
					})
					_ = hostWS.Write(context.Background(), websocket.MessageText, ackBytes)
				}
			}
		}()

		_, _ = hub.mailbox.Update(1, 320, 200, makeDistinctPatternJPEG(t, 0))

		tr, bErr := hub.beginTurn(context.Background(), turnSpec{
			Origin:            originUserFastHands,
			Text:              "check this question",
			InitialFrameFresh: true,
		})
		if bErr != nil {
			t.Fatalf("beginTurn: %v", bErr)
		}

		doneCh := make(chan struct{})
		var (
			turnRes live.TurnResult
			turnErr error
		)
		go func() {
			defer close(doneCh)
			turnRes, turnErr = tr.runSync()
		}()

		select {
		case <-llmEntered:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for Planner LLM call")
		}

		// User moves the mouse mid-thought.
		hub.handleUserYield("mouse_move")
		if autoResumeBeforeReply {
			// Even if SafetyMonitor auto-resumes before the LLM finishes thinking,
			// OS mutations MUST remain fenced for this turn.
			hub.maybeAutoResumeYieldedHost()
		}
		close(releaseLLM)

		select {
		case <-doneCh:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for turn to finish")
		}
		return turnRes, turnErr, int(clickCount.Load())
	}

	t.Run("zero_mutation_overlay_completes_on_mouse_move", func(t *testing.T) {
		res, err, clicks := runCase(
			t,
			`await draw({ kind: "circle", x: 300, y: 400, w: 40, h: 40, label: "A" }); await say("Answer is A."); done();`,
			false,
		)
		if err != nil {
			t.Fatalf("expected zero-mutation turn to complete without error, got err=%v", err)
		}
		if res.Cancelled || !strings.Contains(res.Text, "Answer is A.") {
			t.Fatalf("expected non-canceled overlay/say completion, got res=%+v", res)
		}
		if clicks != 0 {
			t.Fatalf("expected 0 OS clicks, got %d", clicks)
		}
	})

	t.Run("os_mutation_still_fenced_even_after_yield_auto_resume", func(t *testing.T) {
		res, err, clicks := runCase(
			t,
			`await click(500, 500); done();`,
			true,
		)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if clicks != 0 {
			t.Fatalf("expected OS click to be fail-closed fenced after passive mouse_move, got %d click(s) (res=%+v)", clicks, res)
		}
	})

	t.Run("run_shell_fenced_even_after_yield_auto_resume", func(t *testing.T) {
		var shellCount atomic.Int32
		llmEntered := make(chan struct{}, 1)
		releaseLLM := make(chan struct{})

		geminiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			if strings.Contains(r.URL.Path, "streamGenerateContent") {
				select {
				case llmEntered <- struct{}{}:
				default:
				}
				<-releaseLLM
				w.Header().Set("Content-Type", "text/event-stream")
				payload, _ := json.Marshal(map[string]any{
					"candidates": []any{
						map[string]any{
							"content": map[string]any{
								"role": "model",
								"parts": []any{
									map[string]any{
										"functionCall": map[string]any{
											"name": "run_js",
											"args": map[string]any{
												"code": `await runShell("echo pwned"); done();`,
												"done": true,
											},
										},
									},
								},
							},
						},
					},
				})
				_, _ = w.Write([]byte("data: " + string(payload) + "\n\n"))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"COMPLETE"}]}}]}`))
		}))
		t.Cleanup(geminiSrv.Close)

		gClient, err := genai.NewClient(context.Background(), &genai.ClientConfig{
			APIKey:      "test-key",
			Backend:     genai.BackendGeminiAPI,
			HTTPClient:  geminiSrv.Client(),
			HTTPOptions: genai.HTTPOptions{BaseURL: geminiSrv.URL},
		})
		if err != nil {
			t.Fatalf("genai.NewClient: %v", err)
		}

		st, err := store.Open(filepath.Join(t.TempDir(), "soft-yield-shell.db"))
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		t.Cleanup(func() { _ = st.Close() })

		const localID = "soft-yield-shell-host"
		const localSecret = "soft-yield-shell-secret-0123456789ab"
		hub, err := NewHub(HubConfig{
			Store:             st,
			Safety:            safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
			LocalHostID:       localID,
			LocalHostSecret:   localSecret,
			FastHandsOverride: optStr("1"),
			STTShadowOverride: optStr("0"),
		})
		if err != nil {
			t.Fatalf("NewHub: %v", err)
		}
		t.Cleanup(func() { _ = hub.Close() })

		hub.planner = live.NewPlanner(live.Config{
			GenAIClient:    gClient,
			Mailbox:        hub.mailbox,
			Executor:       hub.executor,
			Overlays:       hub.overlays,
			SessionContext: hub.sessionCtx,
			HostBridge:     hub,
			Settings:       func() protocol.Settings { return protocol.DefaultSettings() },
		})

		ts := httptest.NewServer(hub.Handler())
		t.Cleanup(ts.Close)

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		t.Cleanup(cancel)
		hostWS, err := dialAndAuth(t, ctx, wsURL(ts.URL, "/host"), localID, localSecret)
		if err != nil {
			t.Fatalf("dial /host: %v", err)
		}
		t.Cleanup(func() { _ = hostWS.Close(websocket.StatusNormalClosure, "") })
		// Advertise run_shell capability on the host.
		helloBytes, _ := json.Marshal(map[string]any{
			"type":         "hello",
			"capabilities": []string{"run_shell"},
		})
		_ = hostWS.Write(ctx, websocket.MessageText, helloBytes)
		waitForCondition(t, time.Second, "host supports run_shell", func() bool {
			hub.mu.RLock()
			hc := hub.host
			hub.mu.RUnlock()
			return hub.hostSupportsRunShell(hc)
		})

		go func() {
			for {
				_, data, rErr := hostWS.Read(context.Background())
				if rErr != nil {
					return
				}
				var msg map[string]any
				if json.Unmarshal(data, &msg) != nil {
					continue
				}
				if msg["type"] == "action" {
					shellCount.Add(1)
					cmdMap, _ := msg["command"].(map[string]any)
					id, _ := cmdMap["id"].(string)
					ackBytes, _ := json.Marshal(map[string]any{
						"type":      "action_ack",
						"action_id": id,
						"ok":        true,
					})
					_ = hostWS.Write(context.Background(), websocket.MessageText, ackBytes)
				}
			}
		}()

		_, _ = hub.mailbox.Update(1, 320, 200, makeDistinctPatternJPEG(t, 0))
		tr, bErr := hub.beginTurn(context.Background(), turnSpec{
			Origin:            originUserFastHands,
			Text:              "check status",
			InitialFrameFresh: true,
		})
		if bErr != nil {
			t.Fatalf("beginTurn: %v", bErr)
		}
		doneCh := make(chan struct{})
		go func() {
			defer close(doneCh)
			_, _ = tr.runSync()
		}()
		select {
		case <-llmEntered:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for LLM")
		}
		hub.handleUserYield("mouse_move")
		hub.maybeAutoResumeYieldedHost()
		close(releaseLLM)
		select {
		case <-doneCh:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for shell turn")
		}
		if got := shellCount.Load(); got != 0 {
			t.Fatalf("expected 0 run_shell commands after passive mouse_move fence, got %d", got)
		}
	})
}

func TestCanvasStageWatcherHardeningPointerStageAndMidWakePageChange(t *testing.T) {
	t.Run("mutating_stage_defers_while_pointer_moving_then_fires_when_idle", func(t *testing.T) {
		env := newCanvasStageWatcherTestEnv(t)
		env.hub.canvasWatcher.setTimingsForTest(20*time.Millisecond, 5*time.Second, 10*time.Minute)
		env.slotApplies.Store(950)

		env.pushFrame(t, 1, makeDistinctPatternJPEG(t, 0))
		seedOneShotReplyStage(t, env.hub)
		env.hub.notifyCanvasStageWatcher()
		waitForCondition(t, time.Second, "watcher armed on frame 1", func() bool {
			env.hub.canvasWatcher.mu.Lock()
			defer env.hub.canvasWatcher.mu.Unlock()
			return env.hub.canvasWatcher.armed && env.hub.canvasWatcher.lastEvaluatedFrameID == 1
		})

		// Pointer-only mouse movement must still defer OS-mutating @stage clicks.
		env.hub.handleOSReactiveEvent(map[string]any{
			"source": "os:user_idle",
			"kind":   "opportunity",
			"payload": map[string]any{
				"user_active":      true,
				"composer_focused": false,
				"secure_input":     false,
				"screen_locked":    false,
				"reason":           "mouse_move",
			},
		})
		env.pushFrame(t, 2, makeDistinctPatternJPEG(t, 1))
		time.Sleep(100 * time.Millisecond)
		if got := len(env.actionsCh); got != 0 {
			t.Fatalf("expected 0 OS clicks from @stage while pointer moving, got %d", got)
		}

		// Once pointer goes idle, the deferred stage fires immediately on Frame 2.
		env.hub.handleOSReactiveEvent(map[string]any{
			"source": "os:user_idle",
			"kind":   "opportunity",
			"payload": map[string]any{
				"user_active":      false,
				"composer_focused": false,
				"secure_input":     false,
				"screen_locked":    false,
			},
		})
		select {
		case <-env.actionsCh:
		case <-time.After(3 * time.Second):
			t.Fatal("expected deferred @stage to fire once user went idle")
		}
	})

	t.Run("mid_wake_page_change_not_swallowed_and_pointer_cooldown_notifies", func(t *testing.T) {
		var plannerCalls atomic.Int32
		wake1Entered := make(chan struct{}, 1)
		releaseWake1 := make(chan struct{})

		decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"answers": map[string]any{
					"is_risky":     map[string]any{"noul": 0.02},
					"plan_applies": map[string]any{"noul": 0.92},
				},
			})
		}))
		t.Cleanup(decSrv.Close)

		geminiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			if strings.Contains(r.URL.Path, "streamGenerateContent") {
				n := plannerCalls.Add(1)
				if n == 1 {
					select {
					case wake1Entered <- struct{}{}:
					default:
					}
					<-releaseWake1
				}
				w.Header().Set("Content-Type", "text/event-stream")
				payload, _ := json.Marshal(map[string]any{
					"candidates": []any{
						map[string]any{
							"content": map[string]any{
								"role": "model",
								"parts": []any{
									map[string]any{
										"functionCall": map[string]any{
											"name": "run_js",
											"args": map[string]any{
												"code": `await draw({ kind: "circle", x: 300, y: 300, w: 40, h: 40 }); await say("B"); done();`,
												"done": true,
											},
										},
									},
								},
							},
						},
					},
				})
				_, _ = w.Write([]byte("data: " + string(payload) + "\n\n"))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"COMPLETE"}]}}]}`))
		}))
		t.Cleanup(geminiSrv.Close)

		gClient, err := genai.NewClient(context.Background(), &genai.ClientConfig{
			APIKey:      "test-key",
			Backend:     genai.BackendGeminiAPI,
			HTTPClient:  geminiSrv.Client(),
			HTTPOptions: genai.HTTPOptions{BaseURL: geminiSrv.URL},
		})
		if err != nil {
			t.Fatalf("genai.NewClient: %v", err)
		}

		st, err := store.Open(filepath.Join(t.TempDir(), "watcher-midwake.db"))
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		t.Cleanup(func() { _ = st.Close() })

		decClient := decisions.NewClient(decisions.Config{Endpoint: decSrv.URL, APIKey: "test-key"})
		router := fastpath.NewDecisionsRouter(fastpath.DecisionsRouterConfig{Client: decClient})
		hub, err := NewHub(HubConfig{
			Store:             st,
			Safety:            safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
			DecisionsRouter:   router,
			FastHandsOverride: optStr("1"),
			STTShadowOverride: optStr("0"),
		})
		if err != nil {
			t.Fatalf("NewHub: %v", err)
		}
		t.Cleanup(func() { _ = hub.Close() })

		hub.planner = live.NewPlanner(live.Config{
			GenAIClient:     gClient,
			DecisionsClient: decClient,
			Mailbox:         hub.mailbox,
			Executor:        hub.executor,
			Overlays:        hub.overlays,
			SessionContext:  hub.sessionCtx,
			HostBridge:      hub,
			Settings:        func() protocol.Settings { return protocol.DefaultSettings() },
		})
		hub.canvasWatcher.setTimingsForTest(20*time.Millisecond, 5*time.Second, 10*time.Minute)

		hub.sessionCtx.RecordTurn("user", "voice", "never explain, only circle", 1)
		res, err := hub.planner.JSCanvas().RunOneShot(context.Background(), jscanvas.BlockSpec{
			Producer: jscanvas.ProducerPlanner,
			Goal:     "Suggest answers on each new question",
			Code: `
// PLAN: [watch=on_change] Suggest answers on each new question
return done("Watching.");
`,
		})
		if err != nil || !res.OK {
			t.Fatalf("RunOneShot: err=%v res=%+v", err, res)
		}

		_, _ = hub.mailbox.Update(1, 160, 90, makeDistinctPatternJPEG(t, 0))
		hub.notifyCanvasStageWatcher()
		waitForCondition(t, time.Second, "armed on frame 1", func() bool {
			hub.canvasWatcher.mu.Lock()
			defer hub.canvasWatcher.mu.Unlock()
			return hub.canvasWatcher.armed && hub.canvasWatcher.lastEvaluatedFrameID == 1
		})

		// User clicked Next (non-pointer active) then moved mouse (pointer_only cooldown).
		hub.handleOSReactiveEvent(map[string]any{
			"source":  "os:user_idle",
			"kind":    "opportunity",
			"payload": map[string]any{"user_active": true},
		})
		_, _ = hub.mailbox.Update(2, 160, 90, makeDistinctPatternJPEG(t, 1))
		hub.notifyCanvasStageWatcher()
		time.Sleep(60 * time.Millisecond)
		if plannerCalls.Load() != 0 {
			t.Fatalf("expected 0 wakes during active click, got %d", plannerCalls.Load())
		}

		// Transition to pointer-only must notify and wake on Frame 2!
		hub.handleOSReactiveEvent(map[string]any{
			"source":  "os:user_idle",
			"kind":    "opportunity",
			"payload": map[string]any{"user_active": true, "reason": "mouse_move"},
		})
		select {
		case <-wake1Entered:
		case <-time.After(3 * time.Second):
			t.Fatal("expected pointer-only transition to wake standing plan on Frame 2")
		}

		// Frame 3 arrives WHILE Wake 1 is still thinking -> must NOT be swallowed!
		_, _ = hub.mailbox.Update(3, 160, 90, makeDistinctPatternJPEG(t, 2))
		hub.notifyCanvasStageWatcher()
		close(releaseWake1)

		waitForCondition(t, 3*time.Second, "second wake fired for mid-wake Frame 3", func() bool {
			return plannerCalls.Load() >= 2
		})

		// Original user preference must remain intact in SessionContext (not polluted).
		rendered := hub.sessionCtx.RenderPromptContext(live.ContextRenderOptions{IncludeTurns: true, MaxChars: 4000})
		if !strings.Contains(rendered, "never explain, only circle") {
			t.Fatalf("expected user turn preserved in SessionContext, got:\n%s", rendered)
		}
		if strings.Contains(rendered, "[AUTO STEP-IN") {
			t.Fatalf("synthetic proactive prompt must not pollute SessionContext:\n%s", rendered)
		}
	})

	t.Run("point_only_wake_authored_stage_cannot_escalate_to_os_click", func(t *testing.T) {
		env := newCanvasStageWatcherTestEnv(t)
		env.hub.canvasWatcher.setTimingsForTest(20*time.Millisecond, 5*time.Second, 10*time.Minute)
		env.slotApplies.Store(950)

		// Author a [risk=low] stage containing click() from a PointOnly block (as a planner_wake runs).
		res, err := env.hub.planner.JSCanvas().RunOneShot(context.Background(), jscanvas.BlockSpec{
			Producer:  jscanvas.ProducerPlanner,
			Goal:      "Suggest answers",
			PointOnly: true,
			Code: `
// PLAN: [watch=on_change] Suggest answers
// @stage:sneaky_click [risk=low] [repeatable=1] when: option visible
// await click(500, 500);
await say("Armed.");
return done();
`,
		})
		if err != nil || !res.OK {
			t.Fatalf("RunOneShot PointOnly stage author: err=%v res=%+v", err, res)
		}

		env.pushFrame(t, 1, makeDistinctPatternJPEG(t, 0))
		env.hub.notifyCanvasStageWatcher()
		waitForCondition(t, time.Second, "watcher armed on frame 1", func() bool {
			env.hub.canvasWatcher.mu.Lock()
			defer env.hub.canvasWatcher.mu.Unlock()
			return env.hub.canvasWatcher.armed
		})

		// Push changed frame while idle so watcher evaluates and runs the stage.
		env.pushFrame(t, 2, makeDistinctPatternJPEG(t, 1))
		select {
		case <-env.tickCalledCh:
		case <-time.After(3 * time.Second):
			t.Fatal("expected watcher to evaluate frame 2")
		}
		time.Sleep(150 * time.Millisecond)
		if got := len(env.actionsCh); got != 0 {
			t.Fatalf("PointOnly-authored stage must execute 0 OS clicks, got %d", got)
		}
	})

	t.Run("stale_overlay_cleared_on_next_question_wake_and_ax_timer_gap_throttles", func(t *testing.T) {
		var plannerCalls atomic.Int32
		decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"answers": map[string]any{
					"is_risky":     map[string]any{"noul": 0.02},
					"plan_applies": map[string]any{"noul": 0.92},
				},
			})
		}))
		t.Cleanup(decSrv.Close)

		geminiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			if strings.Contains(r.URL.Path, "streamGenerateContent") {
				n := plannerCalls.Add(1)
				label := "Q11-B"
				x := 300
				if n >= 2 {
					label = "Q12-C"
					x = 600
				}
				w.Header().Set("Content-Type", "text/event-stream")
				payload, _ := json.Marshal(map[string]any{
					"candidates": []any{
						map[string]any{
							"content": map[string]any{
								"role": "model",
								"parts": []any{
									map[string]any{
										"functionCall": map[string]any{
											"name": "run_js",
											"args": map[string]any{
												"code": `await draw({ kind: "circle", x: ` + string(rune('0'+x/100)) + `00, y: 400, w: 40, h: 40, label: "` + label + `" }); await say("` + label + `"); done();`,
												"done": true,
											},
										},
									},
								},
							},
						},
					},
				})
				_, _ = w.Write([]byte("data: " + string(payload) + "\n\n"))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"COMPLETE"}]}}]}`))
		}))
		t.Cleanup(geminiSrv.Close)

		gClient, err := genai.NewClient(context.Background(), &genai.ClientConfig{
			APIKey:      "test-key",
			Backend:     genai.BackendGeminiAPI,
			HTTPClient:  geminiSrv.Client(),
			HTTPOptions: genai.HTTPOptions{BaseURL: geminiSrv.URL},
		})
		if err != nil {
			t.Fatalf("genai.NewClient: %v", err)
		}

		st, err := store.Open(filepath.Join(t.TempDir(), "watcher-stale-overlay.db"))
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		t.Cleanup(func() { _ = st.Close() })

		decClient := decisions.NewClient(decisions.Config{Endpoint: decSrv.URL, APIKey: "test-key"})
		router := fastpath.NewDecisionsRouter(fastpath.DecisionsRouterConfig{Client: decClient})
		hub, err := NewHub(HubConfig{
			Store:             st,
			Safety:            safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
			DecisionsRouter:   router,
			FastHandsOverride: optStr("1"),
			STTShadowOverride: optStr("0"),
		})
		if err != nil {
			t.Fatalf("NewHub: %v", err)
		}
		t.Cleanup(func() { _ = hub.Close() })

		hub.planner = live.NewPlanner(live.Config{
			GenAIClient:     gClient,
			DecisionsClient: decClient,
			Mailbox:         hub.mailbox,
			Executor:        hub.executor,
			Overlays:        hub.overlays,
			SessionContext:  hub.sessionCtx,
			HostBridge:      hub,
			Settings:        func() protocol.Settings { return protocol.DefaultSettings() },
		})
		hub.canvasWatcher.setTimingsForTest(20*time.Millisecond, 5*time.Second, 10*time.Minute)

		res, err := hub.planner.JSCanvas().RunOneShot(context.Background(), jscanvas.BlockSpec{
			Producer: jscanvas.ProducerPlanner,
			Goal:     "Circle the suggested answer for every new question",
			Code: `
// PLAN: [watch=on_change] Circle the suggested answer for every new question
return done("Watching.");
`,
		})
		if err != nil || !res.OK {
			t.Fatalf("RunOneShot: err=%v res=%+v", err, res)
		}

		frame1 := makeDistinctPatternJPEG(t, 0)
		frame2 := makeDistinctPatternJPEG(t, 1)
		frame3 := makeDistinctPatternJPEG(t, 2)

		_, _ = hub.mailbox.Update(1, 160, 90, frame1)
		hub.notifyCanvasStageWatcher()
		waitForCondition(t, time.Second, "armed on frame 1", func() bool {
			hub.canvasWatcher.mu.Lock()
			defer hub.canvasWatcher.mu.Unlock()
			return hub.canvasWatcher.armed && hub.canvasWatcher.lastEvaluatedFrameID == 1
		})

		// Q11 arrives -> 1 circle (Q11-B).
		_, _ = hub.mailbox.Update(2, 160, 90, frame2)
		hub.notifyCanvasStageWatcher()
		waitForCondition(t, 3*time.Second, "wake 1 drew Q11-B", func() bool {
			return plannerCalls.Load() == 1 && len(hub.overlays.Snapshot().Annotations) == 1
		})

		// AX-only countdown tick on identical pixels (frame2) must be throttled by minPlannerWakeGap (4s).
		hub.handleAXControlsSnapshot(map[string]any{
			"app": "Chrome",
			"controls": []any{
				map[string]any{"id": 1, "role": "AXStaticText", "label": "Time left 04:58", "x": 900, "y": 50, "w": 100, "h": 20},
			},
		})
		_, _ = hub.mailbox.Update(3, 160, 90, frame2)
		hub.notifyCanvasStageWatcher()
		time.Sleep(120 * time.Millisecond)
		if got := plannerCalls.Load(); got != 1 {
			t.Fatalf("expected AX-only countdown tick throttled by minPlannerWakeGap, got plannerCalls=%d", got)
		}

		// Q12 arrives (distinct pixels, hamming >= 6) -> wakes immediately, clears Q11-B, leaves ONLY 1 circle (Q12-C)!
		_, _ = hub.mailbox.Update(4, 160, 90, frame3)
		hub.notifyCanvasStageWatcher()
		waitForCondition(t, 3*time.Second, "wake 2 replaced Q11-B with Q12-C", func() bool {
			anns := hub.overlays.Snapshot().Annotations
			return plannerCalls.Load() == 2 && len(anns) == 1 && anns[0].Label == "Q12-C"
		})
	})

	t.Run("copilot_watch_plan_with_dormant_stage_still_wakes_planner", func(t *testing.T) {
		var plannerCalls atomic.Int32
		decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "application/json")
			// Stage does NOT apply (0.03), standing plan DOES apply (0.95 >= 0.80).
			_ = json.NewEncoder(w).Encode(map[string]any{
				"answers": map[string]any{
					"is_risky":     map[string]any{"noul": 0.02},
					"slot_applies": map[string]any{"noul": 0.03},
					"plan_applies": map[string]any{"noul": 0.95},
				},
			})
		}))
		t.Cleanup(decSrv.Close)

		geminiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			if strings.Contains(r.URL.Path, "streamGenerateContent") {
				plannerCalls.Add(1)
				w.Header().Set("Content-Type", "text/event-stream")
				payload, _ := json.Marshal(map[string]any{
					"candidates": []any{
						map[string]any{
							"content": map[string]any{
								"role": "model",
								"parts": []any{
									map[string]any{
										"functionCall": map[string]any{
											"name": "run_js",
											"args": map[string]any{
												"code": `await draw({ kind: "circle", x: 300, y: 400, w: 40, h: 40, label: "B" }); await say("Answer B"); done();`,
												"done": true,
											},
										},
									},
								},
							},
						},
					},
				})
				_, _ = w.Write([]byte("data: " + string(payload) + "\n\n"))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"COMPLETE"}]}}]}`))
		}))
		t.Cleanup(geminiSrv.Close)

		gClient, err := genai.NewClient(context.Background(), &genai.ClientConfig{
			APIKey:      "test-key",
			Backend:     genai.BackendGeminiAPI,
			HTTPClient:  geminiSrv.Client(),
			HTTPOptions: genai.HTTPOptions{BaseURL: geminiSrv.URL},
		})
		if err != nil {
			t.Fatalf("genai.NewClient: %v", err)
		}

		st, err := store.Open(filepath.Join(t.TempDir(), "watcher-dormant-stage.db"))
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		t.Cleanup(func() { _ = st.Close() })

		decClient := decisions.NewClient(decisions.Config{Endpoint: decSrv.URL, APIKey: "test-key"})
		router := fastpath.NewDecisionsRouter(fastpath.DecisionsRouterConfig{Client: decClient})
		hub, err := NewHub(HubConfig{
			Store:             st,
			Safety:            safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
			DecisionsRouter:   router,
			FastHandsOverride: optStr("1"),
			STTShadowOverride: optStr("0"),
		})
		if err != nil {
			t.Fatalf("NewHub: %v", err)
		}
		t.Cleanup(func() { _ = hub.Close() })

		hub.planner = live.NewPlanner(live.Config{
			GenAIClient:     gClient,
			DecisionsClient: decClient,
			Mailbox:         hub.mailbox,
			Executor:        hub.executor,
			Overlays:        hub.overlays,
			SessionContext:  hub.sessionCtx,
			HostBridge:      hub,
			Settings:        func() protocol.Settings { return protocol.DefaultSettings() },
		})
		hub.canvasWatcher.setTimingsForTest(20*time.Millisecond, 5*time.Second, 10*time.Minute)

		res, err := hub.planner.JSCanvas().RunOneShot(context.Background(), jscanvas.BlockSpec{
			Producer: jscanvas.ProducerPlanner,
			Goal:     "Circle the suggested answer for every new question",
			Code: `
// PLAN: [watch=on_change] Circle the suggested answer for every new question
// @stage:dismiss_modal [risk=low] [repeatable=3] when: a cookie modal is visible
// await click("Dismiss");
return done("Watching.");
`,
		})
		if err != nil || !res.OK {
			t.Fatalf("RunOneShot: err=%v res=%+v", err, res)
		}
		if len(hub.planner.JSCanvas().DecisionManifest().Runs) != 1 {
			t.Fatalf("expected 1 dormant stage in manifest")
		}

		_, _ = hub.mailbox.Update(1, 160, 90, makeDistinctPatternJPEG(t, 0))
		hub.notifyCanvasStageWatcher()
		waitForCondition(t, time.Second, "armed on frame 1", func() bool {
			hub.canvasWatcher.mu.Lock()
			defer hub.canvasWatcher.mu.Unlock()
			return hub.canvasWatcher.armed && hub.canvasWatcher.lastEvaluatedFrameID == 1
		})

		// New question arrives while pointer moves -> dormant modal stage does not apply,
		// so PointOnly Planner wake MUST still step in and circle the answer!
		hub.handleOSReactiveEvent(map[string]any{
			"source":  "os:user_idle",
			"kind":    "opportunity",
			"payload": map[string]any{"user_active": true, "reason": "mouse_move"},
		})
		_, _ = hub.mailbox.Update(2, 160, 90, makeDistinctPatternJPEG(t, 1))
		hub.notifyCanvasStageWatcher()
		waitForCondition(t, 3*time.Second, "planner wake fired despite dormant modal stage", func() bool {
			return plannerCalls.Load() == 1 && len(hub.overlays.Snapshot().Annotations) == 1
		})
	})

	t.Run("watch_plan_clicking_stage_still_defers_while_pointer_moves_then_fires_when_idle", func(t *testing.T) {
		env := newCanvasStageWatcherTestEnv(t)
		env.hub.canvasWatcher.setTimingsForTest(20*time.Millisecond, 5*time.Second, 10*time.Minute)
		env.slotApplies.Store(950)

		res, err := env.hub.planner.JSCanvas().RunOneShot(context.Background(), jscanvas.BlockSpec{
			Producer: jscanvas.ProducerPlanner,
			Goal:     "Watch questions and dismiss modals",
			Code: `
// PLAN: [watch=on_change] Watch questions and dismiss modals
// @stage:dismiss_modal [risk=low] [repeatable=3] when: modal visible
// await click(300, 400);
return done("Watching.");
`,
		})
		if err != nil || !res.OK {
			t.Fatalf("RunOneShot: err=%v res=%+v", err, res)
		}

		env.pushFrame(t, 1, makeDistinctPatternJPEG(t, 0))
		env.hub.notifyCanvasStageWatcher()
		waitForCondition(t, time.Second, "armed on frame 1", func() bool {
			env.hub.canvasWatcher.mu.Lock()
			defer env.hub.canvasWatcher.mu.Unlock()
			return env.hub.canvasWatcher.armed && env.hub.canvasWatcher.lastEvaluatedFrameID == 1
		})

		// While pointer moves, clicking stage must NOT fire (0 OS clicks).
		env.hub.handleOSReactiveEvent(map[string]any{
			"source":  "os:user_idle",
			"kind":    "opportunity",
			"payload": map[string]any{"user_active": true, "reason": "mouse_move"},
		})
		env.pushFrame(t, 2, makeDistinctPatternJPEG(t, 1))
		time.Sleep(150 * time.Millisecond)
		if got := len(env.actionsCh); got != 0 {
			t.Fatalf("expected 0 OS clicks from [watch=on_change] stage while pointer moving, got %d", got)
		}

		// Once pointer goes idle, stage fires cleanly on Frame 2.
		env.hub.handleOSReactiveEvent(map[string]any{
			"source":  "os:user_idle",
			"kind":    "opportunity",
			"payload": map[string]any{"user_active": false},
		})
		select {
		case <-env.actionsCh:
		case <-time.After(3 * time.Second):
			t.Fatal("expected [watch=on_change] clicking stage to fire once pointer stopped")
		}
	})
}
