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
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"google.golang.org/genai"

	"github.com/google/adk-recipes/core/go/computer-use/internal/desktop"
	"github.com/google/adk-recipes/core/go/computer-use/internal/live"
	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/core/go/computer-use/internal/safety"
	"github.com/google/adk-recipes/core/go/computer-use/internal/store"
)

func strPtr(s string) *string { return &s }
func boolPtr(b bool) *bool    { return &b }

// connectSoftYieldHost dials /host, authenticates, and runs a background reader
// that auto-acks any dispatched action commands (recording them into clickedCoords).
func connectSoftYieldHost(
	t *testing.T,
	hub *Hub,
	localID, localSecret string,
	onAction func(cmd protocol.ActionCommand),
) (*websocket.Conn, func()) {
	t.Helper()
	ts := httptest.NewServer(hub.Handler())
	t.Cleanup(func() {
		ts.CloseClientConnections()
		ts.Close()
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	conn, _, err := websocket.Dial(ctx, wsURL(ts.URL, "/host"), nil)
	if err != nil {
		t.Fatalf("dial /host: %v", err)
	}

	_, rawChal, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("read challenge: %v", err)
	}
	var chal struct {
		Challenge string `json:"challenge"`
	}
	_ = json.Unmarshal(rawChal, &chal)

	helloRaw, _ := json.Marshal(map[string]any{
		"type":    "hello",
		"host_id": localID,
	})
	if err := conn.Write(ctx, websocket.MessageText, helloRaw); err != nil {
		t.Fatalf("write hello: %v", err)
	}
	authRaw, _ := json.Marshal(map[string]any{
		"type":      "auth",
		"host_id":   localID,
		"signature": protocol.SignChallenge(localID, localSecret, chal.Challenge),
	})
	if err := conn.Write(ctx, websocket.MessageText, authRaw); err != nil {
		t.Fatalf("write auth: %v", err)
	}
	_, _, err = conn.Read(ctx)
	if err != nil {
		t.Fatalf("read auth_ok: %v", err)
	}

	readCtx, readCancel := context.WithCancel(context.Background())
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		for {
			_, raw, rErr := conn.Read(readCtx)
			if rErr != nil {
				return
			}
			var env map[string]any
			if json.Unmarshal(raw, &env) != nil {
				continue
			}
			if env["type"] == "action" {
				rawCmd, _ := json.Marshal(env["command"])
				var cmd protocol.ActionCommand
				_ = json.Unmarshal(rawCmd, &cmd)
				if onAction != nil {
					onAction(cmd)
				}
				ackRaw, _ := json.Marshal(map[string]any{
					"type":      "action_ack",
					"action_id": cmd.ID,
					"ok":        true,
				})
				_ = conn.Write(readCtx, websocket.MessageText, ackRaw)
			}
		}
	}()

	closeConn := func() {
		readCancel()
		_ = conn.CloseNow()
		<-readDone
	}
	t.Cleanup(closeConn)
	return conn, closeConn
}

func waitForSoftYieldCondition(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out after %s waiting for %s", timeout, desc)
}

func TestSoftYieldPauseResumeAbortsStaleBatchAndInjectsDiff(t *testing.T) {
	t.Parallel()

	st, err := store.Open(filepath.Join(t.TempDir(), "soft-yield-e2e.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	var (
		mu             sync.Mutex
		clickedCoords  [][2]int
		stepPrompts    []string
		step1ActionHit = make(chan struct{})
		step1Once      sync.Once
		callNum        atomic.Int32
	)

	geminiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rawBody, _ := io.ReadAll(r.Body)
		if !strings.Contains(r.URL.Path, "streamGenerateContent") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"COMPLETE"}]},"finishReason":"STOP"}]}`))
			return
		}
		n := callNum.Add(1)
		mu.Lock()
		stepPrompts = append(stepPrompts, string(rawBody))
		mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		switch n {
		case 1:
			// Step 1 executes a first click, pauses briefly while user takes over,
			// and tries a stale second click (900, 900) that MUST NEVER commit!
			code := `await click(100, 100); await wait(120); await click(900, 900);`
			payload, _ := json.Marshal(map[string]any{
				"candidates": []any{map[string]any{
					"content": map[string]any{
						"role": "model",
						"parts": []any{map[string]any{
							"functionCall": map[string]any{
								"name": "run_js",
								"args": map[string]any{"code": code},
							},
						}},
					},
					"finishReason": "STOP",
				}},
			})
			_, _ = w.Write([]byte("data: " + string(payload) + "\n\n"))
		case 2:
			// Step 2 runs AFTER resume with the fresh frame + [USER MANUAL EDIT] diff,
			// clicking the updated target (250, 260) and finishing.
			code := `await click(250, 260); say("Continued from your edit.");`
			payload, _ := json.Marshal(map[string]any{
				"candidates": []any{map[string]any{
					"content": map[string]any{
						"role": "model",
						"parts": []any{map[string]any{
							"functionCall": map[string]any{
								"name": "run_js",
								"args": map[string]any{"code": code},
							},
						}},
					},
					"finishReason": "STOP",
				}},
			})
			_, _ = w.Write([]byte("data: " + string(payload) + "\n\n"))
		default:
			payload := `{"candidates":[{"content":{"role":"model","parts":[{"text":"Done continuing from your edit."}]},"finishReason":"STOP"}]}`
			_, _ = w.Write([]byte("data: " + payload + "\n\n"))
		}
	}))
	t.Cleanup(geminiSrv.Close)

	const (
		localID     = "sy-host-1"
		localSecret = "sy-host-secret-0123456789abcdef" //gitleaks:allow
	)
	hub, err := NewHub(HubConfig{
		Store:           st,
		Safety:          safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		LocalHostID:     localID,
		LocalHostSecret: localSecret,
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })

	gClient, err := genai.NewClient(context.Background(), &genai.ClientConfig{
		APIKey:      "test-key",
		Backend:     genai.BackendGeminiAPI,
		HTTPClient:  geminiSrv.Client(),
		HTTPOptions: genai.HTTPOptions{BaseURL: geminiSrv.URL},
	})
	if err != nil {
		t.Fatalf("genai.NewClient: %v", err)
	}
	hub.planner = live.NewPlanner(live.Config{
		GenAIClient:        gClient,
		Mailbox:            hub.mailbox,
		Executor:           hub.executor,
		Safety:             hub.safety,
		SessionContext:     hub.sessionCtx,
		HostBridge:         hub,
		Desktop:            hub.desktop,
		IsHostSafetyPaused: hub.isHostSafetyPaused,
		Settings: func() protocol.Settings {
			s, err := st.GetSettings()
			if err != nil {
				return protocol.DefaultSettings()
			}
			return s
		},
	})

	// Seed pre-edit desktop state + frame.
	_, _ = hub.mailbox.Update(1, 320, 200, makeDistinctPatternJPEG(t, 1))
	hub.desktop.ApplyMeta("ax_info", desktop.MetaUpdate{
		FocusedApp:    strPtr("Notes"),
		FocusedWindow: strPtr("Draft"),
	})
	hub.desktop.ApplyControlsSnapshot("Notes", []desktop.Control{
		{ID: 1, Label: "Edit", Role: "button", X: 100, Y: 100, W: 40, H: 20},
		{ID: 2, Label: "Cancel", Role: "button", X: 200, Y: 100, W: 40, H: 20},
	}, nil, "", "")

	var callbackEdit atomic.Pointer[UserManualEdit]
	hub.SetOnUserManualEdit(func(ed UserManualEdit) {
		cp := ed
		callbackEdit.Store(&cp)
	})

	conn, _ := connectSoftYieldHost(t, hub, localID, localSecret, func(cmd protocol.ActionCommand) {
		if cmd.Kind == protocol.ActionClick {
			x, _ := cmd.Args["x"].(float64)
			y, _ := cmd.Args["y"].(float64)
			mu.Lock()
			clickedCoords = append(clickedCoords, [2]int{int(x), int(y)})
			mu.Unlock()
			if int(x) == 100 && int(y) == 100 {
				step1Once.Do(func() { close(step1ActionHit) })
			}
		}
	})

	turnDone := make(chan struct {
		res live.TurnResult
		err error
	}, 1)
	go func() {
		res, runErr := hub.planner.RunTurnWithOptions(context.Background(), "fill out the note", live.TurnOptions{
			DisablePointOnlyAutoDetect: true,
		})
		turnDone <- struct {
			res live.TurnResult
			err error
		}{res: res, err: runErr}
	}()

	// Wait for step 1's first click (100, 100) to commit.
	select {
	case <-step1ActionHit:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for step 1 first click")
	}

	// Host sends safety_state: "yielded" + duplicate user_yield (like macOS AppDelegate).
	wctx, wcancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer wcancel()
	if err := conn.Write(wctx, websocket.MessageText, []byte(`{"type":"safety_state","state":"yielded","reason":"mouse_click"}`)); err != nil {
		t.Fatalf("write safety_state yielded: %v", err)
	}
	if err := conn.Write(wctx, websocket.MessageText, []byte(`{"type":"user_yield","reason":"mouse_click"}`)); err != nil {
		t.Fatalf("write user_yield: %v", err)
	}

	waitForSoftYieldCondition(t, 2*time.Second, "soft-yield HoldMutations armed", func() bool {
		return hub.executor.HoldCount() == 1 && hub.isHostSafetyYielded()
	})

	// Give the JS block's wait(120) time to elapse so click(900, 900) hits WaitMutationHold.
	time.Sleep(180 * time.Millisecond)

	// Verify repeated yielded event kept HoldCount strictly at 1 (no double hold) and turn is STILL alive!
	if got := hub.executor.HoldCount(); got != 1 {
		t.Fatalf("expected HoldCount==1 after duplicate yielded events, got %d", got)
	}
	select {
	case out := <-turnDone:
		t.Fatalf("active turn aborted early during soft yield: res=%+v err=%v", out.res, out.err)
	default:
	}

	// Simulate user manually editing the screen while paused (new frame + window + controls).
	_, _ = hub.mailbox.Update(2, 320, 200, makeDistinctPatternJPEG(t, 2))
	hub.desktop.ApplyMeta("ax_info", desktop.MetaUpdate{
		FocusedApp:    strPtr("Notes"),
		FocusedWindow: strPtr("Draft*"),
	})
	hub.desktop.ApplyControlsSnapshot("Notes", []desktop.Control{
		{ID: 1, Label: "Save", Role: "button", X: 250, Y: 260, W: 40, H: 20},
		{ID: 2, Label: "Cancel", Role: "button", X: 200, Y: 100, W: 40, H: 20},
	}, nil, "", "")

	// Host resumes after user finishes editing.
	if err := conn.Write(wctx, websocket.MessageText, []byte(`{"type":"safety_state","state":"active"}`)); err != nil {
		t.Fatalf("write safety_state active: %v", err)
	}

	// Wait for turn to finish cleanly after continuing on step 2.
	select {
	case out := <-turnDone:
		if out.err != nil {
			t.Fatalf("RunTurnWithOptions failed: %v (res=%+v)", out.err, out.res)
		}
		if out.res.StoppedForYield || out.res.Cancelled {
			t.Fatalf("expected turn to survive soft-yield resume, got %+v", out.res)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("timed out waiting for resumed turn to complete")
	}

	// Verify HoldCount is back to 0.
	if got := hub.executor.HoldCount(); got != 0 {
		t.Fatalf("expected HoldCount==0 after resume, got %d", got)
	}

	// Verify stale (900, 900) click NEVER executed, while (100, 100) and post-edit (250, 260) DID!
	mu.Lock()
	coords := append([][2]int(nil), clickedCoords...)
	prompts := append([]string(nil), stepPrompts...)
	mu.Unlock()
	sawPre, sawStale, sawPost := false, false, false
	for _, c := range coords {
		switch c {
		case [2]int{100, 100}:
			sawPre = true
		case [2]int{900, 900}:
			sawStale = true
		case [2]int{250, 260}:
			sawPost = true
		}
	}
	if !sawPre || sawStale || !sawPost {
		t.Fatalf("unexpected click sequence %v (want pre=(100,100), NO stale=(900,900), post=(250,260))", coords)
	}

	// Verify Step 2's prompt received the [USER MANUAL EDIT] before/after diff.
	if len(prompts) < 2 {
		t.Fatalf("expected at least 2 LLM steps, got %d", len(prompts))
	}
	if !strings.Contains(prompts[1], "[USER MANUAL EDIT]") ||
		!strings.Contains(prompts[1], "Draft*") ||
		!strings.Contains(prompts[1], "Save") ||
		!strings.Contains(prompts[1], "Edit") {
		t.Fatalf("step 2 prompt missing expected [USER MANUAL EDIT] diff: %s", prompts[1])
	}

	// Verify [USER MANUAL EDIT] NEVER leaked into SessionContext ActiveGoal or user turns.
	scSnap := hub.sessionCtx.Snapshot()
	if strings.Contains(scSnap.ActiveGoal, "[USER MANUAL EDIT]") || strings.Contains(scSnap.LastCompletedGoal, "[USER MANUAL EDIT]") {
		t.Fatalf("internal observation marker leaked into SessionContext goal: %+v", scSnap)
	}
	for _, tr := range scSnap.Turns {
		if strings.Contains(tr.Text, "[USER MANUAL EDIT]") {
			t.Fatalf("internal observation marker leaked into SessionContext turns: %+v", tr)
		}
	}

	// Verify structured UserManualEdit was recorded in ring buffer and callback.
	edits := hub.RecentManualEdits()
	if len(edits) != 1 {
		t.Fatalf("expected 1 RecentManualEdits entry, got %d", len(edits))
	}
	if edits[0].PrivacyRedacted || edits[0].PreWindow != "Draft" || edits[0].PostWindow != "Draft*" ||
		edits[0].DHashHamming == 0 || len(edits[0].AddedControls) == 0 || len(edits[0].RemovedControls) == 0 {
		t.Fatalf("unexpected UserManualEdit diff: %+v", edits[0])
	}
	if callbackEdit.Load() == nil || callbackEdit.Load().Summary != edits[0].Summary {
		t.Fatalf("expected OnUserManualEdit callback to receive matching edit")
	}
}

func TestSoftYieldHardStopTimeoutDisconnectBargeInAndPrivacy(t *testing.T) {
	t.Parallel()

	newHangingTurnHub := func(t *testing.T, name string) (*Hub, *websocket.Conn, func(), chan struct{}, chan error) {
		t.Helper()
		st, err := store.Open(filepath.Join(t.TempDir(), name+".db"))
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		t.Cleanup(func() { _ = st.Close() })

		entered := make(chan struct{})
		releaseSrv := make(chan struct{})
		var enteredOnce sync.Once
		geminiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			enteredOnce.Do(func() { close(entered) })
			select {
			case <-r.Context().Done():
			case <-releaseSrv:
			}
		}))
		t.Cleanup(func() {
			geminiSrv.CloseClientConnections()
			geminiSrv.Close()
		})
		t.Cleanup(func() { close(releaseSrv) })

		localID := "sy-" + name
		localSecret := "sy-secret-0123456789abcdef-" + name //gitleaks:allow
		hub, err := NewHub(HubConfig{
			Store:           st,
			Safety:          safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
			LocalHostID:     localID,
			LocalHostSecret: localSecret,
		})
		if err != nil {
			t.Fatalf("NewHub: %v", err)
		}
		t.Cleanup(func() { _ = hub.Close() })

		gClient, err := genai.NewClient(context.Background(), &genai.ClientConfig{
			APIKey:      "test-key",
			Backend:     genai.BackendGeminiAPI,
			HTTPClient:  geminiSrv.Client(),
			HTTPOptions: genai.HTTPOptions{BaseURL: geminiSrv.URL},
		})
		if err != nil {
			t.Fatalf("genai.NewClient: %v", err)
		}
		hub.planner = live.NewPlanner(live.Config{
			GenAIClient:    gClient,
			Mailbox:        hub.mailbox,
			Executor:       hub.executor,
			Safety:         hub.safety,
			SessionContext: hub.sessionCtx,
			HostBridge:     hub,
			Desktop:        hub.desktop,
			Settings: func() protocol.Settings {
				s, _ := st.GetSettings()
				return s
			},
		})
		_, _ = hub.mailbox.Update(1, 160, 100, makeDistinctPatternJPEG(t, 1))
		conn, closeConn := connectSoftYieldHost(t, hub, localID, localSecret, nil)

		done := make(chan error, 1)
		go func() {
			_, rErr := hub.planner.RunTurnWithOptions(context.Background(), "long running task", live.TurnOptions{
				DisablePointOnlyAutoDetect: true,
			})
			done <- rErr
		}()
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: timed out waiting for planner LLM call", name)
		}
		return hub, conn, closeConn, entered, done
	}

	t.Run("hard_stop_releases_hold_cancels_turn_and_never_auto_resumes", func(t *testing.T) {
		t.Parallel()
		hub, conn, _, _, done := newHangingTurnHub(t, "hard-stop")

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"safety_state","state":"yielded","reason":"mouse_click"}`))
		waitForSoftYieldCondition(t, 2*time.Second, "soft yield hold armed", func() bool {
			return hub.executor.HoldCount() == 1
		})

		// Hard stop (Esc x2 -> safety_state: "stopped") must immediately release hold and cancel turn.
		_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"safety_state","state":"stopped","reason":"emergency_stop"}`))

		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for turn cancel on safety_state=stopped")
		}
		if got := hub.executor.HoldCount(); got != 0 {
			t.Fatalf("HoldMutations leaked on safety_state=stopped: count=%d", got)
		}

		// maybeAutoResumeYieldedHost must NEVER auto-resume a "stopped" host.
		hub.maybeAutoResumeYieldedHost()
		hub.mu.RLock()
		stVal := hub.hostSafetyState
		hub.mu.RUnlock()
		if stVal != "stopped" {
			t.Fatalf("expected hostSafetyState to stay stopped, got %q", stVal)
		}
	})

	t.Run("soft_yield_timeout_releases_hold_and_cancels_turn", func(t *testing.T) {
		t.Parallel()
		hub, _, _, _, done := newHangingTurnHub(t, "timeout")
		hub.softYieldMu.Lock()
		hub.softYieldMaxWait = 80 * time.Millisecond
		hub.softYieldMu.Unlock()

		hub.handleUserYield("mouse_click")
		if got := hub.executor.HoldCount(); got != 1 {
			t.Fatalf("expected HoldCount==1 during soft yield, got %d", got)
		}
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for soft-yield timeout to cancel stale turn")
		}
		if got := hub.executor.HoldCount(); got != 0 {
			t.Fatalf("HoldMutations leaked after soft-yield timeout: count=%d", got)
		}
	})

	t.Run("host_disconnect_releases_hold_cleanly", func(t *testing.T) {
		t.Parallel()
		hub, _, closeConn, _, done := newHangingTurnHub(t, "disconnect")

		hub.handleUserYield("mouse_click")
		if got := hub.executor.HoldCount(); got != 1 {
			t.Fatalf("expected HoldCount==1, got %d", got)
		}
		closeConn()

		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for turn cancel on host disconnect")
		}
		waitForSoftYieldCondition(t, 2*time.Second, "HoldCount==0 after disconnect", func() bool {
			return hub.executor.HoldCount() == 0
		})
	})

	t.Run("voice_barge_in_interrupt_and_auto_resume_release_hold_cleanly", func(t *testing.T) {
		t.Parallel()
		hub, _, _, _, done := newHangingTurnHub(t, "barge-in")

		hub.handleUserYield("mouse_click")
		hub.handleUserYield("mouse_click") // idempotent duplicate
		if got := hub.executor.HoldCount(); got != 1 {
			t.Fatalf("expected HoldCount==1 after duplicate yield, got %d", got)
		}
		hub.maybeAutoResumeYieldedHost()
		if got := hub.executor.HoldCount(); got != 0 {
			t.Fatalf("expected HoldCount==0 after maybeAutoResumeYieldedHost, got %d", got)
		}
		// Re-yield and test voice barge-in interrupt path.
		hub.handleUserYield("key_down")
		if got := hub.executor.HoldCount(); got != 1 {
			t.Fatalf("expected HoldCount==1 on second yield, got %d", got)
		}
		hub.interrupt("voice_barge_in", scopeCancelStop)
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for turn cancel on barge-in interrupt")
		}
		if got := hub.executor.HoldCount(); got != 0 {
			t.Fatalf("HoldMutations leaked after interrupt: count=%d", got)
		}
	})

	t.Run("privacy_paused_and_secure_input_redact_diff_completely", func(t *testing.T) {
		t.Parallel()
		hub, conn, _, _, done := newHangingTurnHub(t, "privacy")
		defer func() {
			hub.interrupt("cleanup", scopeDropConfirms)
			<-done
		}()

		// Seed sensitive app/controls AND activate SecureInput.
		hub.desktop.ApplyMeta("ax_info", desktop.MetaUpdate{
			FocusedApp:    strPtr("1Password"),
			FocusedWindow: strPtr("Personal Vault"),
			SecureInput:   boolPtr(true),
		})
		hub.desktop.ApplyControlsSnapshot("1Password", []desktop.Control{
			{ID: 1, Label: "Master Secret Field", Role: "text_field", X: 100, Y: 100},
		}, nil, "", "")

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"safety_state","state":"yielded","reason":"key_down"}`))
		waitForSoftYieldCondition(t, 2*time.Second, "soft yield armed under secure input", func() bool {
			return hub.executor.HoldCount() == 1
		})

		// Even if SecureInput turns off before resume, pre-snapshot was redacted so diff MUST stay redacted.
		hub.desktop.ApplyMeta("ax_info", desktop.MetaUpdate{
			FocusedApp:    strPtr("Notes"),
			FocusedWindow: strPtr("AfterVault"),
			SecureInput:   boolPtr(false),
		})
		_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"safety_state","state":"active"}`))
		waitForSoftYieldCondition(t, 2*time.Second, "manual edit recorded", func() bool {
			return len(hub.RecentManualEdits()) == 1 && hub.executor.HoldCount() == 0
		})

		ed := hub.RecentManualEdits()[0]
		if !ed.PrivacyRedacted {
			t.Fatalf("expected PrivacyRedacted=true under SecureInput, got %+v", ed)
		}
		if ed.PreApp != "" || ed.PostApp != "" || ed.PreWindow != "" || ed.PostWindow != "" ||
			ed.PreFrameID != 0 || ed.PostFrameID != 0 || ed.DHashHamming != 0 ||
			len(ed.AddedControls) != 0 || len(ed.RemovedControls) != 0 {
			t.Fatalf("sensitive metadata leaked into redacted UserManualEdit: %+v", ed)
		}
		for _, forbidden := range []string{"1Password", "Personal Vault", "Master Secret", "AfterVault", "Notes"} {
			if strings.Contains(ed.Summary, forbidden) {
				t.Fatalf("forbidden string %q leaked into redacted summary: %q", forbidden, ed.Summary)
			}
		}

		// Also verify PrivacyPaused via denylisted workspace at resume time redacts cleanly.
		hub.setRecorderWorkspacePrivacy(true)
		_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"safety_state","state":"yielded","reason":"mouse_click"}`))
		waitForSoftYieldCondition(t, 2*time.Second, "second soft yield armed", func() bool {
			return hub.executor.HoldCount() == 1
		})
		_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"safety_state","state":"active"}`))
		waitForSoftYieldCondition(t, 2*time.Second, "second manual edit recorded", func() bool {
			return len(hub.RecentManualEdits()) == 2 && hub.executor.HoldCount() == 0
		})
		ed2 := hub.RecentManualEdits()[1]
		if !ed2.PrivacyRedacted || strings.Contains(ed2.Summary, "AfterVault") {
			t.Fatalf("expected denylisted workspace privacy redaction, got %+v", ed2)
		}
	})

	t.Run("pending_confirm_preserves_existing_cancel_behavior_on_yield", func(t *testing.T) {
		t.Parallel()
		st, err := store.Open(filepath.Join(t.TempDir(), "pending-confirm.db"))
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		t.Cleanup(func() { _ = st.Close() })
		hub, err := NewHub(HubConfig{
			Store:  st,
			Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
		})
		if err != nil {
			t.Fatalf("NewHub: %v", err)
		}
		t.Cleanup(func() { _ = hub.Close() })
		_, _ = hub.mailbox.Update(1, 160, 100, makeDistinctPatternJPEG(t, 1))
		hub.mu.Lock()
		hub.host = &hostConn{hostID: "cf-host", platform: "darwin"}
		hub.mu.Unlock()

		// Create a pending confirmation (cmd+q triggers TierConfirm).
		res := hub.executor.Execute(context.Background(), protocol.ActionCommand{
			ID:      "cf-yield-1",
			Kind:    protocol.ActionHotkey,
			FrameID: 1,
			Args:    map[string]any{"keys": []string{"cmd", "q"}},
		})
		if res.Status != "awaiting_user" {
			t.Fatalf("expected awaiting_user, got %+v", res)
		}

		hub.handleUserYield("mouse_move")
		if hub.executor.PendingConfirmCount() != 1 {
			t.Fatalf("expected pending confirm preserved on yield, got %d", hub.executor.PendingConfirmCount())
		}
		if hub.executor.HoldCount() != 0 {
			t.Fatalf("expected no soft-yield hold when pending confirm active, got %d", hub.executor.HoldCount())
		}
	})
}

var softYieldInlineImgRe = regexp.MustCompile(`"data":"([^"]{40,})"`)

func extractSoftYieldPromptImages(raw string) map[string]bool {
	out := make(map[string]bool)
	for _, m := range softYieldInlineImgRe.FindAllStringSubmatch(raw, -1) {
		out[m[1]] = true
	}
	return out
}

// TestSoftYieldResumeAttachesFreshPostEditFrameWithDeepReasoning verifies P0-2:
// when a user takes over while Step 2's LLM is thinking and Step 2's run_js
// unwinds with ErrUserManualEdit (mutated == false), Step 3 MUST receive BOTH
// the [USER MANUAL EDIT] observation AND a new post-edit screenshot frame
// distinct from Step 2's pre-edit frame (including under DeepReasoning: true).
func TestSoftYieldResumeAttachesFreshPostEditFrameWithDeepReasoning(t *testing.T) {
	t.Parallel()

	st, err := store.Open(filepath.Join(t.TempDir(), "soft-yield-fresh-frame.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	var (
		mu      sync.Mutex
		prompts []string
		calls   atomic.Int32
		yielded = make(chan struct{})
	)
	fakeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if !strings.Contains(r.URL.Path, "streamGenerateContent") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"CONTINUE"}]},"finishReason":"STOP"}]}`))
			return
		}
		n := calls.Add(1)
		mu.Lock()
		prompts = append(prompts, string(raw))
		mu.Unlock()
		var part map[string]any
		switch n {
		case 1:
			part = map[string]any{"functionCall": map[string]any{"name": "run_js", "args": map[string]any{"code": `await click(100, 100);`}}}
		case 2:
			<-yielded
			part = map[string]any{"functionCall": map[string]any{"name": "run_js", "args": map[string]any{"code": `await click(900, 900);`}}}
		case 3:
			part = map[string]any{"functionCall": map[string]any{"name": "run_js", "args": map[string]any{"code": `await click(910, 910); await say("ok");`}}}
		default:
			part = map[string]any{"text": "Done."}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		payload, _ := json.Marshal(map[string]any{
			"candidates": []any{map[string]any{
				"content":      map[string]any{"role": "model", "parts": []any{part}},
				"finishReason": "STOP",
			}},
		})
		_, _ = w.Write([]byte("data: " + string(payload) + "\n\n"))
	}))
	t.Cleanup(func() { fakeSrv.CloseClientConnections(); fakeSrv.Close() })

	hostID := "sy-fresh-host"
	hostSecret := "sy-fresh-secret-0123456789abcdef"
	hub, err := NewHub(HubConfig{
		Store:             st,
		Safety:            safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		LocalHostID:       hostID,
		LocalHostSecret:   hostSecret,
		FastHandsOverride: optStr("1"),
		STTShadowOverride: optStr("0"),
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })

	gc, err := genai.NewClient(context.Background(), &genai.ClientConfig{
		APIKey:     "test-key",
		Backend:    genai.BackendGeminiAPI,
		HTTPClient: fakeSrv.Client(),
		HTTPOptions: genai.HTTPOptions{
			BaseURL: fakeSrv.URL,
		},
	})
	if err != nil {
		t.Fatalf("genai.NewClient: %v", err)
	}
	hub.planner = live.NewPlanner(live.Config{
		GenAIClient:        gc,
		Mailbox:            hub.mailbox,
		Executor:           hub.executor,
		Safety:             hub.safety,
		SessionContext:     hub.sessionCtx,
		HostBridge:         hub,
		Desktop:            hub.desktop,
		IsHostSafetyPaused: hub.isHostSafetyPaused,
		Settings:           func() protocol.Settings { return protocol.DefaultSettings() },
	})
	if _, err := hub.mailbox.Update(1, 320, 200, makeDistinctPatternJPEG(t, 1)); err != nil {
		t.Fatalf("mailbox.Update(1): %v", err)
	}
	conn, _ := connectSoftYieldHost(t, hub, hostID, hostSecret, nil)

	done := make(chan live.TurnResult, 1)
	go func() {
		res, _ := hub.planner.RunTurnWithOptions(context.Background(), "fill the note", live.TurnOptions{
			DisablePointOnlyAutoDetect: true,
			DeepReasoning:              true,
		})
		done <- res
	}()

	waitForSoftYieldCondition(t, 8*time.Second, "step 2 llm started", func() bool {
		return calls.Load() >= 2
	})
	_ = conn.Write(context.Background(), websocket.MessageText, []byte(`{"type":"safety_state","state":"yielded","reason":"mouse_click"}`))
	waitForSoftYieldCondition(t, 2*time.Second, "soft-yield hold active", func() bool {
		return hub.executor.HoldCount() == 1
	})
	close(yielded)
	time.Sleep(150 * time.Millisecond)

	// Push distinct post-edit screenshot before resuming.
	if _, err := hub.mailbox.Update(2, 320, 200, makeDistinctPatternJPEG(t, 7)); err != nil {
		t.Fatalf("mailbox.Update(2): %v", err)
	}
	_ = conn.Write(context.Background(), websocket.MessageText, []byte(`{"type":"safety_state","state":"active"}`))

	select {
	case res := <-done:
		if res.StoppedForYield || res.Cancelled {
			t.Fatalf("expected clean resumed completion, got %+v", res)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("timed out waiting for resumed turn")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(prompts) < 3 {
		t.Fatalf("expected at least 3 planner prompts, got %d", len(prompts))
	}
	if !strings.Contains(prompts[2], "[USER MANUAL EDIT]") {
		t.Fatalf("expected [USER MANUAL EDIT] in Step 3 prompt")
	}
	imgsStep2 := extractSoftYieldPromptImages(prompts[1])
	imgsStep3 := extractSoftYieldPromptImages(prompts[2])
	newImgs := 0
	for k := range imgsStep3 {
		if !imgsStep2[k] {
			newImgs++
		}
	}
	if newImgs == 0 {
		t.Fatalf("expected Step 3 prompt to include a fresh post-edit screenshot distinct from Step 2 (step2=%d step3=%d)", len(imgsStep2), len(imgsStep3))
	}
}

// TestSoftYieldTakeoverLongerThanJSBlockTimeoutStaysAlive verifies P1-2:
// waiting inside a user-takeover soft-yield hold pauses the JS block timeout so
// a takeover longer than timeout_ms (e.g. 350ms) does NOT cancel or kill the turn.
func TestSoftYieldTakeoverLongerThanJSBlockTimeoutStaysAlive(t *testing.T) {
	t.Parallel()

	st, err := store.Open(filepath.Join(t.TempDir(), "soft-yield-js-timeout.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	var (
		mu     sync.Mutex
		clicks [][2]int
		calls  atomic.Int32
	)
	fakeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		if !strings.Contains(r.URL.Path, "streamGenerateContent") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"CONTINUE"}]},"finishReason":"STOP"}]}`))
			return
		}
		n := calls.Add(1)
		var part map[string]any
		switch n {
		case 1:
			part = map[string]any{"functionCall": map[string]any{
				"name": "run_js",
				"args": map[string]any{
					"code":       `await click(100, 100); await click(900, 900);`,
					"timeout_ms": 350,
				},
			}}
		case 2:
			part = map[string]any{"functionCall": map[string]any{
				"name": "run_js",
				"args": map[string]any{
					"code": `await click(250, 260); await say("Resumed after long takeover.");`,
				},
			}}
		default:
			part = map[string]any{"text": "Done."}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		payload, _ := json.Marshal(map[string]any{
			"candidates": []any{map[string]any{
				"content":      map[string]any{"role": "model", "parts": []any{part}},
				"finishReason": "STOP",
			}},
		})
		_, _ = w.Write([]byte("data: " + string(payload) + "\n\n"))
	}))
	t.Cleanup(func() { fakeSrv.CloseClientConnections(); fakeSrv.Close() })

	hostID := "sy-jstimeout-host"
	hostSecret := "sy-jstimeout-secret-0123456789ab"
	hub, err := NewHub(HubConfig{
		Store:             st,
		Safety:            safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		LocalHostID:       hostID,
		LocalHostSecret:   hostSecret,
		FastHandsOverride: optStr("1"),
		STTShadowOverride: optStr("0"),
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })

	gc, err := genai.NewClient(context.Background(), &genai.ClientConfig{
		APIKey:     "test-key",
		Backend:    genai.BackendGeminiAPI,
		HTTPClient: fakeSrv.Client(),
		HTTPOptions: genai.HTTPOptions{
			BaseURL: fakeSrv.URL,
		},
	})
	if err != nil {
		t.Fatalf("genai.NewClient: %v", err)
	}
	hub.planner = live.NewPlanner(live.Config{
		GenAIClient:        gc,
		Mailbox:            hub.mailbox,
		Executor:           hub.executor,
		Safety:             hub.safety,
		SessionContext:     hub.sessionCtx,
		HostBridge:         hub,
		Desktop:            hub.desktop,
		IsHostSafetyPaused: hub.isHostSafetyPaused,
		Settings:           func() protocol.Settings { return protocol.DefaultSettings() },
	})
	if _, err := hub.mailbox.Update(1, 320, 200, makeDistinctPatternJPEG(t, 1)); err != nil {
		t.Fatalf("mailbox.Update(1): %v", err)
	}
	conn, _ := connectSoftYieldHost(t, hub, hostID, hostSecret, func(cmd protocol.ActionCommand) {
		if cmd.Kind == protocol.ActionClick {
			x, _ := cmd.Args["x"].(float64)
			y, _ := cmd.Args["y"].(float64)
			mu.Lock()
			clicks = append(clicks, [2]int{int(x), int(y)})
			mu.Unlock()
			if int(x) == 100 {
				for i := 0; i < 400 && hub.executor.HoldCount() == 0; i++ {
					time.Sleep(5 * time.Millisecond)
				}
			}
		}
	})

	done := make(chan live.TurnResult, 1)
	go func() {
		res, _ := hub.planner.RunTurnWithOptions(context.Background(), "fill the note", live.TurnOptions{
			DisablePointOnlyAutoDetect: true,
		})
		done <- res
	}()

	waitForSoftYieldCondition(t, 8*time.Second, "first click executed", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(clicks) >= 1 && clicks[0] == [2]int{100, 100}
	})
	_ = conn.Write(context.Background(), websocket.MessageText, []byte(`{"type":"safety_state","state":"yielded","reason":"mouse_click"}`))
	waitForSoftYieldCondition(t, 2*time.Second, "soft-yield hold active", func() bool {
		return hub.executor.HoldCount() == 1
	})

	// Sleep significantly longer than timeout_ms (350ms), well inside softYieldMaxWait (30s).
	time.Sleep(750 * time.Millisecond)
	_ = conn.Write(context.Background(), websocket.MessageText, []byte(`{"type":"safety_state","state":"active"}`))

	select {
	case res := <-done:
		if res.StoppedForYield || res.Cancelled {
			t.Fatalf("takeover longer than JS timeout_ms must NOT hard-stop the turn: %+v", res)
		}
		if calls.Load() < 2 {
			t.Fatalf("expected Planner to re-plan cleanly on Step 2, got %d LLM calls", calls.Load())
		}
	case <-time.After(15 * time.Second):
		t.Fatal("timed out waiting for resumed turn")
	}

	mu.Lock()
	defer mu.Unlock()
	sawResumedClick := false
	for _, c := range clicks {
		if c == [2]int{900, 900} {
			t.Fatalf("stale pre-edit click (900,900) must NOT fire, clicks=%v", clicks)
		}
		if c == [2]int{250, 260} {
			sawResumedClick = true
		}
	}
	if !sawResumedClick {
		t.Fatalf("expected post-resume click (250,260), got clicks=%v", clicks)
	}
}

// TestSoftYieldAutoResumeAndTimeoutBumpEpochPreventingStaleClick verifies P2-1:
// releasing an armed soft-yield hold via maybeAutoResumeYieldedHost / clearSoftYieldHold /
// handleSoftYieldTimeout ALWAYS bumps UserEditEpoch so a blocked pre-edit click never fires.
func TestSoftYieldAutoResumeAndTimeoutBumpEpochPreventingStaleClick(t *testing.T) {
	t.Parallel()

	st, err := store.Open(filepath.Join(t.TempDir(), "soft-yield-autoresume-epoch.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	var (
		mu     sync.Mutex
		clicks [][2]int
		calls  atomic.Int32
	)
	fakeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		if !strings.Contains(r.URL.Path, "streamGenerateContent") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"CONTINUE"}]},"finishReason":"STOP"}]}`))
			return
		}
		n := calls.Add(1)
		var part map[string]any
		if n == 1 {
			part = map[string]any{"functionCall": map[string]any{
				"name": "run_js",
				"args": map[string]any{"code": `await click(100, 100); await click(900, 900);`},
			}}
		} else {
			part = map[string]any{"text": "Done."}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		payload, _ := json.Marshal(map[string]any{
			"candidates": []any{map[string]any{
				"content":      map[string]any{"role": "model", "parts": []any{part}},
				"finishReason": "STOP",
			}},
		})
		_, _ = w.Write([]byte("data: " + string(payload) + "\n\n"))
	}))
	t.Cleanup(func() { fakeSrv.CloseClientConnections(); fakeSrv.Close() })

	hostID := "sy-epoch-host"
	hostSecret := "sy-epoch-secret-0123456789abcdef"
	hub, err := NewHub(HubConfig{
		Store:             st,
		Safety:            safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		LocalHostID:       hostID,
		LocalHostSecret:   hostSecret,
		FastHandsOverride: optStr("1"),
		STTShadowOverride: optStr("0"),
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })

	gc, err := genai.NewClient(context.Background(), &genai.ClientConfig{
		APIKey:     "test-key",
		Backend:    genai.BackendGeminiAPI,
		HTTPClient: fakeSrv.Client(),
		HTTPOptions: genai.HTTPOptions{
			BaseURL: fakeSrv.URL,
		},
	})
	if err != nil {
		t.Fatalf("genai.NewClient: %v", err)
	}
	hub.planner = live.NewPlanner(live.Config{
		GenAIClient:        gc,
		Mailbox:            hub.mailbox,
		Executor:           hub.executor,
		Safety:             hub.safety,
		SessionContext:     hub.sessionCtx,
		HostBridge:         hub,
		Desktop:            hub.desktop,
		IsHostSafetyPaused: hub.isHostSafetyPaused,
		Settings:           func() protocol.Settings { return protocol.DefaultSettings() },
	})
	if _, err := hub.mailbox.Update(1, 320, 200, makeDistinctPatternJPEG(t, 1)); err != nil {
		t.Fatalf("mailbox.Update(1): %v", err)
	}
	conn, _ := connectSoftYieldHost(t, hub, hostID, hostSecret, func(cmd protocol.ActionCommand) {
		if cmd.Kind == protocol.ActionClick {
			x, _ := cmd.Args["x"].(float64)
			y, _ := cmd.Args["y"].(float64)
			mu.Lock()
			clicks = append(clicks, [2]int{int(x), int(y)})
			mu.Unlock()
			if int(x) == 100 {
				for i := 0; i < 400 && hub.executor.HoldCount() == 0; i++ {
					time.Sleep(5 * time.Millisecond)
				}
			}
		}
	})

	hub.startTurn(context.Background(), turnSpec{
		Origin: originUserFastHands,
		Text:   "fill the note please",
		Source: "voice_live",
	})
	waitForSoftYieldCondition(t, 8*time.Second, "click1 executed", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(clicks) >= 1 && clicks[0] == [2]int{100, 100}
	})
	_ = conn.Write(context.Background(), websocket.MessageText, []byte(`{"type":"safety_state","state":"yielded","reason":"mouse_click"}`))
	waitForSoftYieldCondition(t, 2*time.Second, "hold active", func() bool {
		return hub.executor.HoldCount() == 1
	})
	time.Sleep(100 * time.Millisecond)

	epochBefore := hub.executor.UserEditEpoch()
	hub.maybeAutoResumeYieldedHost()
	if hub.executor.UserEditEpoch() <= epochBefore {
		t.Fatalf("maybeAutoResumeYieldedHost must bump UserEditEpoch: before=%d after=%d", epochBefore, hub.executor.UserEditEpoch())
	}
	time.Sleep(150 * time.Millisecond)
	hub.interrupt("cleanup", scopeDropConfirms)

	mu.Lock()
	defer mu.Unlock()
	for _, c := range clicks {
		if c == [2]int{900, 900} {
			t.Fatalf("stale pre-edit click (900,900) fired after maybeAutoResumeYieldedHost: clicks=%v", clicks)
		}
	}
}

// TestSoftYieldCaptureRedactsDenylistedAXInfoAndFencesSummary verifies P1-3 gap 1 and P2-3:
// 1Password via ax_info only is fully redacted, sensitive window titles and control labels
// are dropped at capture time, and the manual-edit summary places the instruction BEFORE
// "(UNTRUSTED screen evidence):" so clamping never truncates the instruction.
func TestSoftYieldCaptureRedactsDenylistedAXInfoAndFencesSummary(t *testing.T) {
	t.Parallel()

	st, err := store.Open(filepath.Join(t.TempDir(), "soft-yield-redact-fence.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	hub, err := NewHub(HubConfig{
		Store:             st,
		Safety:            safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
		FastHandsOverride: optStr("1"),
		STTShadowOverride: optStr("0"),
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })

	// 1. Denylisted app via ax_info only (without os:workspace) MUST be fully redacted.
	hub.desktop.ApplyMeta("ax_info", desktop.MetaUpdate{
		FocusedApp:    strPtr("1Password"),
		FocusedWindow: strPtr("Personal Vault"),
	})
	hub.desktop.ApplyControlsSnapshot("1Password", []desktop.Control{
		{ID: 1, Label: "Reveal Secret Key", Role: "AXButton", X: 50, Y: 50},
	}, nil, "", "")
	cap1 := hub.captureSoftYieldState()
	if !cap1.privacyRedacted || cap1.app != "" || cap1.window != "" || len(cap1.controls) != 0 {
		t.Fatalf("expected 1Password via ax_info only to be fully redacted, got %+v", cap1)
	}

	// 2. Sensitive window title & verification-code control labels are dropped at capture time.
	hub.desktop.ApplyMeta("ax_info", desktop.MetaUpdate{
		FocusedApp:    strPtr("Messages"),
		FocusedWindow: strPtr("Enter verification code"),
	})
	hub.desktop.ApplyControlsSnapshot("Messages", []desktop.Control{
		{ID: 1, Label: "Compose", Role: "AXButton", X: 10, Y: 10},
		{ID: 2, Label: "Your verification code is 482913", Role: "AXLink", X: 10, Y: 40},
		{ID: 3, Label: "Master Password", Role: "AXTextField", X: 10, Y: 70},
	}, nil, "", "")
	cap2 := hub.captureSoftYieldState()
	if cap2.privacyRedacted {
		t.Fatalf("expected non-denylisted Messages app not to set privacyRedacted")
	}
	if cap2.window != "" {
		t.Fatalf("expected sensitive window title dropped, got %q", cap2.window)
	}
	for _, c := range cap2.controls {
		if strings.Contains(c.Label, "482913") || strings.Contains(strings.ToLower(c.Label), "password") {
			t.Fatalf("sensitive control label survived captureSoftYieldState: %+v", c)
		}
	}

	// 3. Instruction comes FIRST before "(UNTRUSTED screen evidence):" and survives 400-rune clamp.
	pre := &softYieldSnapshot{
		turnGen:   1,
		reason:    "mouse_click",
		startedAt: time.Now().Add(-2 * time.Second),
		preApp:    "Notes",
		preWindow: "Sprint Planning Document With A Very Long Title",
	}
	post := softYieldCaptured{
		app:    "Notes",
		window: "Sprint Planning Document With A Very Long Updated Title",
		controls: []softYieldControlItem{
			{Role: "AXButton", Label: "Very Long Button Label Number One That Consumes Runes"},
			{Role: "AXButton", Label: "Very Long Button Label Number Two That Consumes Runes"},
			{Role: "AXButton", Label: "Very Long Button Label Number Three That Consumes Runes"},
			{Role: "AXButton", Label: "Very Long Button Label Number Four That Consumes Runes"},
			{Role: "AXButton", Label: "Very Long Button Label Number Five That Consumes Runes"},
		},
	}
	edit := buildUserManualEdit(pre, post, time.Now())
	const wantInst = "Inspect the latest screenshot and continue without undoing or repeating what the user edited."
	const wantFence = "(UNTRUSTED screen evidence):"
	idxInst := strings.Index(edit.Summary, wantInst)
	idxFence := strings.Index(edit.Summary, wantFence)
	if idxInst < 0 || idxFence < 0 || idxInst >= idxFence {
		t.Fatalf("expected instruction before untrusted fence in clamped summary, got:\n%s", edit.Summary)
	}
}

// TestSoftYieldInFlightActionTakeoverNoFlashLiteEscalation verifies B2(a) end-to-end:
// when an in-flight host action rejects with "yielded to user input" while a soft-yield
// hold lasts longer than timeout_ms, the run_js block unwinds cleanly as screen_changed
// without killing the worker or escalating Flash-Lite to Helium on the resumed step.
func TestSoftYieldInFlightActionTakeoverNoFlashLiteEscalation(t *testing.T) {
	t.Parallel()

	st, err := store.Open(filepath.Join(t.TempDir(), "soft-yield-inflight-no-escalate.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	var (
		mu       sync.Mutex
		reqPaths []string
		calls    atomic.Int32
	)
	fakeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		if !strings.Contains(r.URL.Path, "streamGenerateContent") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"CONTINUE"}]},"finishReason":"STOP"}]}`))
			return
		}
		mu.Lock()
		reqPaths = append(reqPaths, r.URL.Path)
		mu.Unlock()
		n := calls.Add(1)
		var part map[string]any
		if n == 1 {
			part = map[string]any{"functionCall": map[string]any{
				"name": "run_js",
				"args": map[string]any{
					"timeout_ms": 350,
					"code":       `await click(100, 100); await click(900, 900);`,
				},
			}}
		} else if n == 2 {
			part = map[string]any{"functionCall": map[string]any{
				"name": "run_js",
				"args": map[string]any{
					"code": `await click(250, 260); return done("Continued cleanly after user edit.");`,
				},
			}}
		} else {
			part = map[string]any{"text": "DONE"}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		payload, _ := json.Marshal(map[string]any{
			"candidates": []any{map[string]any{
				"content":      map[string]any{"role": "model", "parts": []any{part}},
				"finishReason": "STOP",
			}},
		})
		_, _ = w.Write([]byte("data: " + string(payload) + "\n\n"))
	}))
	t.Cleanup(func() { fakeSrv.CloseClientConnections(); fakeSrv.Close() })

	hostID := "sy-inflight-host"
	hostSecret := "sy-inflight-secret-0123456789abcdef"
	hub, err := NewHub(HubConfig{
		Store:             st,
		Safety:            safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		LocalHostID:       hostID,
		LocalHostSecret:   hostSecret,
		FastHandsOverride: optStr("1"),
		STTShadowOverride: optStr("0"),
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })

	gc, err := genai.NewClient(context.Background(), &genai.ClientConfig{
		APIKey:     "test-key",
		Backend:    genai.BackendGeminiAPI,
		HTTPClient: fakeSrv.Client(),
		HTTPOptions: genai.HTTPOptions{
			BaseURL: fakeSrv.URL,
		},
	})
	if err != nil {
		t.Fatalf("genai.NewClient: %v", err)
	}
	hub.planner = live.NewPlanner(live.Config{
		GenAIClient:        gc,
		Mailbox:            hub.mailbox,
		Executor:           hub.executor,
		Safety:             hub.safety,
		SessionContext:     hub.sessionCtx,
		HostBridge:         hub,
		Desktop:            hub.desktop,
		IsHostSafetyPaused: hub.isHostSafetyPaused,
		Settings: func() protocol.Settings {
			s := protocol.DefaultSettings()
			s.PlannerModel = "gemini-3.5-flash-lite"
			return s
		},
	})
	if _, err := hub.mailbox.Update(1, 320, 200, makeDistinctPatternJPEG(t, 1)); err != nil {
		t.Fatalf("mailbox.Update(1): %v", err)
	}

	// Custom /host connection that arms soft-yield and rejects the in-flight click
	// with "yielded to user input", holding longer than timeout_ms (350ms).
	ts := httptest.NewServer(hub.Handler())
	t.Cleanup(func() { ts.CloseClientConnections(); ts.Close() })
	dialCtx, dialCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer dialCancel()
	conn, _, err := websocket.Dial(dialCtx, wsURL(ts.URL, "/host"), nil)
	if err != nil {
		t.Fatalf("dial /host: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close(websocket.StatusNormalClosure, "done") })
	_, rawChal, err := conn.Read(dialCtx)
	if err != nil {
		t.Fatalf("read challenge: %v", err)
	}
	var chal struct {
		Challenge string `json:"challenge"`
	}
	_ = json.Unmarshal(rawChal, &chal)
	helloRaw, _ := json.Marshal(map[string]any{"type": "hello", "host_id": hostID})
	_ = conn.Write(dialCtx, websocket.MessageText, helloRaw)
	authRaw, _ := json.Marshal(map[string]any{
		"type":      "auth",
		"host_id":   hostID,
		"signature": protocol.SignChallenge(hostID, hostSecret, chal.Challenge),
	})
	_ = conn.Write(dialCtx, websocket.MessageText, authRaw)
	_, _, _ = conn.Read(dialCtx)

	readCtx, readCancel := context.WithCancel(context.Background())
	t.Cleanup(readCancel)
	var (
		clickMu sync.Mutex
		clicks  [][2]int
	)
	go func() {
		for {
			_, raw, rErr := conn.Read(readCtx)
			if rErr != nil {
				return
			}
			var env map[string]any
			if json.Unmarshal(raw, &env) != nil {
				continue
			}
			if env["type"] == "action" {
				rawCmd, _ := json.Marshal(env["command"])
				var cmd protocol.ActionCommand
				_ = json.Unmarshal(rawCmd, &cmd)
				x, _ := cmd.Args["x"].(float64)
				y, _ := cmd.Args["y"].(float64)
				clickMu.Lock()
				clicks = append(clicks, [2]int{int(x), int(y)})
				clickMu.Unlock()
				if int(x) == 100 {
					// Arm soft-yield BEFORE rejecting the in-flight action.
					_ = conn.Write(readCtx, websocket.MessageText, []byte(`{"type":"safety_state","state":"yielded","reason":"mouse_click"}`))
					for i := 0; i < 400 && hub.executor.HoldCount() == 0; i++ {
						time.Sleep(5 * time.Millisecond)
					}
					ackRaw, _ := json.Marshal(map[string]any{
						"type":  "action_result",
						"id":    cmd.ID,
						"ok":    false,
						"error": "yielded to user input",
					})
					_ = conn.Write(readCtx, websocket.MessageText, ackRaw)
					go func() {
						time.Sleep(700 * time.Millisecond)
						_ = conn.Write(readCtx, websocket.MessageText, []byte(`{"type":"safety_state","state":"active"}`))
					}()
					continue
				}
				ackRaw, _ := json.Marshal(map[string]any{
					"type":             "action_result",
					"id":               cmd.ID,
					"ok":               true,
					"ax_state_changed": true,
				})
				_ = conn.Write(readCtx, websocket.MessageText, ackRaw)
			}
		}
	}()

	res, runErr := hub.planner.RunTurnWithOptions(context.Background(), "click the note", live.TurnOptions{
		DisablePointOnlyAutoDetect: true,
	})
	if runErr != nil {
		t.Fatalf("RunTurnWithOptions returned error: %v", runErr)
	}
	if res.StoppedForYield || res.Cancelled {
		t.Fatalf("in-flight takeover must NOT hard-stop the turn: %+v", res)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(reqPaths) < 2 {
		t.Fatalf("expected at least 2 LLM steps (initial + post-resume), got %d: %v", len(reqPaths), reqPaths)
	}
	if !strings.Contains(reqPaths[0], "gemini-3.5-flash-lite") || !strings.Contains(reqPaths[1], "gemini-3.5-flash-lite") {
		t.Fatalf("in-flight user takeover must NOT escalate Step 2 off Flash-Lite (step1=%q step2=%q, all=%v)", reqPaths[0], reqPaths[1], reqPaths)
	}
	clickMu.Lock()
	defer clickMu.Unlock()
	sawResumed := false
	for _, c := range clicks {
		if c == [2]int{900, 900} {
			t.Fatalf("stale pre-edit click (900,900) must not fire, clicks=%v", clicks)
		}
		if c == [2]int{250, 260} {
			sawResumed = true
		}
	}
	if !sawResumed {
		t.Fatalf("expected post-resume click (250,260), got clicks=%v", clicks)
	}
}

// TestBroadcastStateSoftYieldActiveFlag verifies N1: broadcastState emits
// soft_yield_active=true ONLY while a soft-yield hold is armed, and false after
// resume, hard-interrupt / background-watch yield, and safety_state=stopped.
func TestBroadcastStateSoftYieldActiveFlag(t *testing.T) {
	t.Parallel()

	st, err := store.Open(filepath.Join(t.TempDir(), "soft-yield-state-flag.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	hub, err := NewHub(HubConfig{
		Store:             st,
		Safety:            safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
		FastHandsOverride: optStr("1"),
		STTShadowOverride: optStr("0"),
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })

	obs := &observerClient{sendCh: make(chan []byte, 64), closed: make(chan struct{})}
	hub.mu.Lock()
	hub.observers[obs] = struct{}{}
	hub.mode = "acting"
	hub.mu.Unlock()
	t.Cleanup(func() {
		hub.mu.Lock()
		delete(hub.observers, obs)
		hub.mu.Unlock()
	})

	lastStateFrame := func(t *testing.T) map[string]any {
		t.Helper()
		var last map[string]any
		for {
			select {
			case raw := <-obs.sendCh:
				var m map[string]any
				if json.Unmarshal(raw, &m) == nil && m["type"] == "state" {
					last = m
				}
			default:
				if last == nil {
					t.Fatal("expected at least one state frame")
				}
				return last
			}
		}
	}

	// 1. Background/idle yield (no active interactive turn) -> mode=="paused", soft_yield_active==false.
	hub.handleUserYield("mouse_click")
	f1 := lastStateFrame(t)
	if f1["mode"] != "paused" || f1["soft_yield_active"] != false {
		t.Fatalf("hard-interrupted yield must emit mode=paused soft_yield_active=false, got %+v", f1)
	}

	// Reset to active/acting before arming an explicit soft-yield pause.
	hub.resumeFromSoftYield("active")
	_ = lastStateFrame(t)

	// 2. Armed soft-yield hold -> mode=="paused", soft_yield_active==true.
	hub.mu.Lock()
	hub.mode = "paused"
	hub.hostSafetyState = "yielded"
	hub.mu.Unlock()
	if seq := hub.beginSoftYieldPause(99, "mouse_click"); seq == 0 {
		t.Fatal("expected non-zero soft-yield seq")
	}
	hub.broadcastState()
	f2 := lastStateFrame(t)
	if f2["mode"] != "paused" || f2["soft_yield_active"] != true {
		t.Fatalf("armed soft-yield hold must emit mode=paused soft_yield_active=true, got %+v", f2)
	}

	// 3. Resume clears soft-yield hold -> soft_yield_active==false.
	hub.resumeFromSoftYield("active")
	f3 := lastStateFrame(t)
	if f3["soft_yield_active"] != false {
		t.Fatalf("resumeFromSoftYield must emit soft_yield_active=false, got %+v", f3)
	}

	// 4. Hard interrupt while soft-yield hold is armed -> clears hold and emits soft_yield_active==false.
	hub.mu.Lock()
	hub.mode = "paused"
	hub.hostSafetyState = "yielded"
	hub.mu.Unlock()
	if seq := hub.beginSoftYieldPause(100, "mouse_click"); seq == 0 {
		t.Fatal("expected non-zero soft-yield seq")
	}
	hub.broadcastState()
	_ = lastStateFrame(t)
	hub.interrupt("hard_stop", scopeDropConfirms)
	f4 := lastStateFrame(t)
	if f4["soft_yield_active"] != false {
		t.Fatalf("interrupt clearing soft-yield hold must emit soft_yield_active=false, got %+v", f4)
	}
}
