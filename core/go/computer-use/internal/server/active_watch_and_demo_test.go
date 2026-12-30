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
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"google.golang.org/genai"

	"github.com/google/adk-recipes/core/go/computer-use/internal/decisions"
	"github.com/google/adk-recipes/core/go/computer-use/internal/desktop"
	"github.com/google/adk-recipes/core/go/computer-use/internal/fastpath"
	"github.com/google/adk-recipes/core/go/computer-use/internal/jscanvas"
	"github.com/google/adk-recipes/core/go/computer-use/internal/live"
	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/core/go/computer-use/internal/safety"
	"github.com/google/adk-recipes/core/go/computer-use/internal/store"
)

func TestCanvasStageWatcherActiveStandingWatchFailClosedAndOptIn(t *testing.T) {
	t.Setenv("ADK_COMPUTER_USE_PROACTIVE_WATCH_ACT", "")

	var (
		mu             sync.Mutex
		plannerPrompts []string
		plannerCalls   atomic.Int32
		hostClicks     atomic.Int32
	)

	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"answers": map[string]any{
				"is_risky":     map[string]any{"noul": 0.02},
				"plan_applies": map[string]any{"noul": 0.93},
			},
			"usage": map[string]any{"total_input_tokens": 180},
		})
	}))
	t.Cleanup(decSrv.Close)

	geminiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(r.URL.Path, "streamGenerateContent") {
			mu.Lock()
			plannerPrompts = append(plannerPrompts, string(body))
			mu.Unlock()
			plannerCalls.Add(1)

			// Emit a draw on guidance turns, or a real click on active turns.
			code := `await draw({ kind: "circle", x: 320, y: 420, w: 48, h: 48, label: "Next" }); done("guided");`
			if strings.Contains(string(body), "active standing watch plan:") {
				code = `await click(320, 420); done("clicked");`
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
											"code": code,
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

	st, err := store.Open(filepath.Join(t.TempDir(), "active-watch.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	const localID = "active-watch-host"
	const localSecret = "active-watch-secret-0123456789abcdef"

	decClient := decisions.NewClient(decisions.Config{Endpoint: decSrv.URL, APIKey: "test-key"})
	router := fastpath.NewDecisionsRouter(fastpath.DecisionsRouterConfig{Client: decClient})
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

	hub.planner = live.NewPlanner(live.Config{
		GenAIClient:     gClient,
		DecisionsClient: decClient,
		Mailbox:         hub.mailbox,
		Executor:        hub.executor,
		Overlays:        hub.overlays,
		SessionContext:  hub.sessionCtx,
		Desktop:         hub.desktop,
		HostBridge:      hub,
		Settings: func() protocol.Settings {
			s, err := st.GetSettings()
			if err != nil {
				return protocol.DefaultSettings()
			}
			return s
		},
	})
	hub.canvasWatcher.setTimingsForTest(20*time.Millisecond, 5*time.Second, 10*time.Minute)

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
			var env map[string]any
			if json.Unmarshal(raw, &env) != nil {
				continue
			}
			if env["type"] == "action" {
				hostClicks.Add(1)
				actionID := ""
				if cmdMap, ok := env["command"].(map[string]any); ok {
					actionID, _ = cmdMap["id"].(string)
				}
				ack, _ := json.Marshal(map[string]any{
					"type":             "action_ack",
					"action_id":        actionID,
					"ok":               true,
					"latency_ms":       4.0,
					"ax_state_changed": true,
				})
				_ = hostWS.Write(ctx, websocket.MessageText, ack)
			}
		}
	}()

	// Seed a [watch=on_change, mode=act] standing plan.
	res, err := hub.planner.JSCanvas().RunOneShot(ctx, jscanvas.BlockSpec{
		Producer: jscanvas.ProducerPlanner,
		Goal:     "Approve every incoming row",
		Code: `
// PLAN: [watch=on_change, mode=act] Approve every incoming row
return done("Watching rows.");
`,
	})
	if err != nil || !res.OK {
		t.Fatalf("RunOneShot mode=act plan: err=%v res=%+v", err, res)
	}
	if man := hub.planner.JSCanvas().DecisionManifest(); !man.WatchAct || man.WatchMode != "on_change" {
		t.Fatalf("unexpected manifest: %+v", man)
	}

	// Arm on Frame 1.
	if _, err := hub.mailbox.Update(1, 160, 90, makeDistinctPatternJPEG(t, 0)); err != nil {
		t.Fatalf("mailbox.Update(1): %v", err)
	}
	hub.notifyCanvasStageWatcher()
	waitForCondition(t, time.Second, "watcher armed on Frame 1", func() bool {
		hub.canvasWatcher.mu.Lock()
		defer hub.canvasWatcher.mu.Unlock()
		return hub.canvasWatcher.armed && hub.canvasWatcher.lastEvaluatedFrameID == 1
	})

	// 1. Default ProactiveWatchAct == false MUST stay fail-closed (PointOnly: true, zero OS clicks).
	if _, err := hub.mailbox.Update(2, 160, 90, makeDistinctPatternJPEG(t, 1)); err != nil {
		t.Fatalf("mailbox.Update(2): %v", err)
	}
	hub.notifyCanvasStageWatcher()
	waitForCondition(t, 3*time.Second, "fail-closed guidance wake", func() bool {
		return plannerCalls.Load() >= 1 && len(hub.overlays.Snapshot().Annotations) >= 1
	})
	if got := hostClicks.Load(); got != 0 {
		t.Fatalf("expected 0 OS clicks when ProactiveWatchAct=false, got %d", got)
	}
	mu.Lock()
	firstPrompt := plannerPrompts[0]
	mu.Unlock()
	if !strings.Contains(firstPrompt, "[AUTO STEP-IN — standing watch plan:") ||
		strings.Contains(firstPrompt, "active standing watch plan:") {
		t.Fatalf("expected fail-closed PointOnly prompt when ProactiveWatchAct=false, got:\n%s", firstPrompt)
	}

	// 2. Enable ProactiveWatchAct == true via store settings.
	if _, err := st.UpdateSettings(map[string]any{"proactive_watch_act": true}); err != nil {
		t.Fatalf("UpdateSettings(proactive_watch_act=true): %v", err)
	}

	// 2a. While user is moving the pointer (mouse_move), active watch MUST NOT wake or click!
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
	if _, err := hub.mailbox.Update(3, 160, 90, makeDistinctPatternJPEG(t, 2)); err != nil {
		t.Fatalf("mailbox.Update(3): %v", err)
	}
	hub.notifyCanvasStageWatcher()
	time.Sleep(120 * time.Millisecond)
	if got := plannerCalls.Load(); got != 1 {
		t.Fatalf("expected active standing watch to defer while pointer is moving, got plannerCalls=%d", got)
	}
	if got := hostClicks.Load(); got != 0 {
		t.Fatalf("expected 0 OS clicks while pointer is moving, got %d", got)
	}

	// 2b. Once pointer becomes idle, active watch wakes with PointOnly: false and clicks!
	hub.handleOSReactiveEvent(map[string]any{
		"source": "os:user_idle",
		"kind":   "opportunity",
		"payload": map[string]any{
			"user_active":      false,
			"composer_focused": false,
			"secure_input":     false,
			"screen_locked":    false,
		},
	})
	waitForCondition(t, 3*time.Second, "active standing watch executed click once pointer idle", func() bool {
		return plannerCalls.Load() >= 2 && hostClicks.Load() >= 1
	})
	mu.Lock()
	secondPrompt := plannerPrompts[len(plannerPrompts)-1]
	mu.Unlock()
	if !strings.Contains(secondPrompt, "[AUTO STEP-IN — active standing watch plan:") {
		t.Fatalf("expected active standing watch prompt, got:\n%s", secondPrompt)
	}

	// 3. Privacy pause (denylisted app) suppresses active watch completely.
	beforeCalls := plannerCalls.Load()
	hub.handleOSReactiveEvent(map[string]any{
		"source": "os:workspace",
		"kind":   "workspace",
		"payload": map[string]any{
			"app_name":   "1Password",
			"bundle_id":  "com.1password.1password",
			"denylisted": true,
		},
	})
	if _, err := hub.mailbox.Update(4, 160, 90, makeDistinctPatternJPEG(t, 3)); err != nil {
		t.Fatalf("mailbox.Update(4): %v", err)
	}
	hub.notifyCanvasStageWatcher()
	time.Sleep(120 * time.Millisecond)
	if got := plannerCalls.Load(); got != beforeCalls {
		t.Fatalf("expected privacy pause to suppress active standing watch, got %d -> %d", beforeCalls, got)
	}
}

func TestCanvasStageWatcherPassesLiveBoxesAndFiltersSensitive(t *testing.T) {
	t.Setenv("ADK_COMPUTER_USE_PROACTIVE_WATCH_ACT", "")

	var (
		mu       sync.Mutex
		decBody  string
		tickSeen atomic.Int32
	)
	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		decBody = string(raw)
		mu.Unlock()
		tickSeen.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"answers": map[string]any{
				"is_risky":     map[string]any{"noul": 0.02},
				"plan_applies": map[string]any{"noul": 0.10},
			},
			"usage": map[string]any{"total_input_tokens": 180},
		})
	}))
	t.Cleanup(decSrv.Close)

	st, err := store.Open(filepath.Join(t.TempDir(), "watcher-boxes.db"))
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
		DecisionsClient: decClient,
		Mailbox:         hub.mailbox,
		Executor:        hub.executor,
		Overlays:        hub.overlays,
		SessionContext:  hub.sessionCtx,
		Desktop:         hub.desktop,
		HostBridge:      hub,
		Settings:        func() protocol.Settings { return protocol.DefaultSettings() },
	})
	hub.canvasWatcher.setTimingsForTest(20*time.Millisecond, 5*time.Second, 10*time.Minute)

	ctx := context.Background()
	res, err := hub.planner.JSCanvas().RunOneShot(ctx, jscanvas.BlockSpec{
		Producer: jscanvas.ProducerPlanner,
		Goal:     "Watch table rows",
		Code: `
// PLAN: [watch=on_change] Watch table rows
done("armed");
`,
	})
	if err != nil || !res.OK {
		t.Fatalf("RunOneShot: err=%v res=%+v", err, res)
	}

	// Populate desktop AX controls with one safe button and two sensitive controls.
	hub.desktop.ApplyControlsSnapshot("Numbers", []desktop.Control{
		{ID: 1, Label: "Approve Row", Role: "AXButton", X: 620, Y: 310, W: 80, H: 28},
		{ID: 2, Label: "Master Password", Role: "AXTextField", X: 400, Y: 200, W: 160, H: 28},
		{ID: 3, Label: "Vault Pin", Role: "AXSecureTextField", X: 400, Y: 240, W: 160, H: 28},
	}, nil, "", "")

	// Arm on Frame 1, then trigger on Frame 2.
	if _, err := hub.mailbox.Update(1, 160, 90, makeDistinctPatternJPEG(t, 0)); err != nil {
		t.Fatalf("mailbox.Update(1): %v", err)
	}
	hub.notifyCanvasStageWatcher()
	waitForCondition(t, time.Second, "watcher armed on Frame 1", func() bool {
		hub.canvasWatcher.mu.Lock()
		defer hub.canvasWatcher.mu.Unlock()
		return hub.canvasWatcher.armed && hub.canvasWatcher.lastEvaluatedFrameID == 1
	})

	if _, err := hub.mailbox.Update(2, 160, 90, makeDistinctPatternJPEG(t, 1)); err != nil {
		t.Fatalf("mailbox.Update(2): %v", err)
	}
	hub.notifyCanvasStageWatcher()
	waitForCondition(t, 2*time.Second, "Decisions tick received live boxes", func() bool {
		return tickSeen.Load() >= 1
	})

	mu.Lock()
	gotBody := decBody
	mu.Unlock()
	const controlsMarker = "Controls (hex ID -> element):"
	idx := strings.Index(gotBody, controlsMarker)
	if idx < 0 {
		t.Fatalf("expected Decisions request to contain %q, got:\n%s", controlsMarker, gotBody)
	}
	controlsSection := gotBody[idx:]
	if end := strings.Index(controlsSection, `\n\n`); end > 0 {
		controlsSection = controlsSection[:end]
	}
	if !strings.Contains(controlsSection, "Approve Row") {
		t.Fatalf("expected scrubbed live Boxes to contain Approve Row, got:\n%s", controlsSection)
	}
	if strings.Contains(controlsSection, "Master Password") || strings.Contains(controlsSection, "Vault Pin") {
		t.Fatalf("sensitive controls leaked into Decisions proactive tick boxes:\n%s", controlsSection)
	}

	// Verify collectBoxes returns nil when privacy-paused or SecureInput is active.
	hub.sessionCtx.SetPrivacyPaused(true)
	if got := hub.canvasWatcher.collectBoxes(ctx, hub.LatestDecisionAXControlsSummary()); len(got) != 0 {
		t.Fatalf("expected 0 boxes while PrivacyPaused, got %+v", got)
	}
	hub.sessionCtx.SetPrivacyPaused(false)

	trueVal := true
	hub.desktop.ApplyMeta("ax_info", desktop.MetaUpdate{
		FocusedApp:  optStr("Numbers"),
		SecureInput: &trueVal,
	})
	if got := hub.canvasWatcher.collectBoxes(ctx, hub.LatestDecisionAXControlsSummary()); len(got) != 0 {
		t.Fatalf("expected 0 boxes while SecureInput=true, got %+v", got)
	}
}

func TestDemoBufferPath1SoftYieldCapture(t *testing.T) {
	t.Setenv("ADK_COMPUTER_USE_DEMO_OBSERVE", "")

	st, err := store.Open(filepath.Join(t.TempDir(), "demo-path1.db"))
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

	// 1. Default DemoObserve=false MUST NOT record soft-yield edits into DemoBuffer
	//    (and sensitive verification-code labels must never leak anywhere).
	hub.desktop.ApplyMeta("ax_info", desktop.MetaUpdate{
		FocusedApp:    optStr("Messages"),
		FocusedWindow: optStr("Chat"),
	})
	hub.desktop.ApplyControlsSnapshot("Messages", []desktop.Control{
		{ID: 1, Label: "Compose", Role: "AXButton", X: 10, Y: 10},
	}, nil, "", "")
	if _, err := hub.mailbox.Update(1, 160, 90, makeDistinctPatternJPEG(t, 0)); err != nil {
		t.Fatalf("mailbox.Update(1): %v", err)
	}
	if seq := hub.beginSoftYieldPause(41, "mouse_click"); seq == 0 {
		t.Fatal("expected non-zero soft-yield seq")
	}
	hub.desktop.ApplyControlsSnapshot("Messages", []desktop.Control{
		{ID: 1, Label: "Compose", Role: "AXButton", X: 10, Y: 10},
		{ID: 2, Label: "Your verification code is 482913", Role: "AXLink", X: 10, Y: 40},
	}, nil, "", "")
	if _, err := hub.mailbox.Update(2, 160, 90, makeDistinctPatternJPEG(t, 1)); err != nil {
		t.Fatalf("mailbox.Update(2): %v", err)
	}
	hub.resumeFromSoftYield("active")
	if got := hub.sessionCtx.DemoSteps(); len(got) != 0 {
		t.Fatalf("expected 0 DemoSteps when DemoObserve=false, got %+v", got)
	}
	if ctx := hub.sessionCtx.RenderPromptContext(live.ContextRenderOptions{MaxChars: 1800}); strings.Contains(ctx, "482913") {
		t.Fatalf("OTP leaked into prompt context with DemoObserve=false:\n%s", ctx)
	}

	// 2. Enable DemoObserve=true: soft-yield Path 1 records safe edits while stripping sensitive labels.
	if _, err := st.UpdateSettings(map[string]any{"demo_observe": true}); err != nil {
		t.Fatalf("UpdateSettings(demo_observe=true): %v", err)
	}
	hub.desktop.ApplyMeta("ax_info", desktop.MetaUpdate{
		FocusedApp:    optStr("Numbers"),
		FocusedWindow: optStr("Budget Q3"),
	})
	hub.desktop.ApplyControlsSnapshot("Numbers", []desktop.Control{
		{ID: 1, Label: "Row 1 Pending", Role: "AXStaticText", X: 300, Y: 200, W: 90, H: 24},
	}, nil, "", "")
	if _, err := hub.mailbox.Update(3, 160, 90, makeDistinctPatternJPEG(t, 2)); err != nil {
		t.Fatalf("mailbox.Update(3): %v", err)
	}

	seq := hub.beginSoftYieldPause(42, "mouse_click")
	if seq == 0 {
		t.Fatal("expected non-zero soft-yield seq")
	}

	// Simulate user manual edit including a sensitive label that must be dropped.
	hub.desktop.ApplyControlsSnapshot("Numbers", []desktop.Control{
		{ID: 1, Label: "Row 1 Approved", Role: "AXStaticText", X: 300, Y: 200, W: 90, H: 24},
		{ID: 2, Label: "Your verification code is 991122", Role: "AXLink", X: 300, Y: 240, W: 90, H: 24},
	}, nil, "", "")
	if _, err := hub.mailbox.Update(4, 160, 90, makeDistinctPatternJPEG(t, 3)); err != nil {
		t.Fatalf("mailbox.Update(4): %v", err)
	}

	hub.resumeFromSoftYield("active")

	steps := hub.sessionCtx.DemoSteps()
	if len(steps) != 1 {
		t.Fatalf("expected 1 DemoStep from soft-yield Path 1 with DemoObserve=true, got %d: %+v", len(steps), steps)
	}
	if steps[0].Source != "soft_yield" || steps[0].App != "Numbers" || steps[0].DHashDelta == 0 {
		t.Fatalf("unexpected Path 1 DemoStep: %+v", steps[0])
	}
	rendered := hub.sessionCtx.RenderPromptContext(live.ContextRenderOptions{MaxChars: 1800})
	if !strings.Contains(rendered, "Recent user manual edits (UNTRUSTED demonstration evidence only):") ||
		!strings.Contains(rendered, "Row 1 Approved") {
		t.Fatalf("expected Path 1 soft-yield edit in Planner context:\n%s", rendered)
	}
	if strings.Contains(rendered, "991122") {
		t.Fatalf("verification code leaked into Planner context with DemoObserve=true:\n%s", rendered)
	}

	// 3. Privacy-redacted soft-yield MUST NOT record into DemoBuffer.
	hub.sessionCtx.ClearDemoSteps()
	secTrue := true
	hub.desktop.ApplyMeta("ax_info", desktop.MetaUpdate{
		FocusedApp:  optStr("Numbers"),
		SecureInput: &secTrue,
	})
	_ = hub.beginSoftYieldPause(43, "mouse_click")
	hub.resumeFromSoftYield("active")
	if got := hub.sessionCtx.DemoSteps(); len(got) != 0 {
		t.Fatalf("expected 0 DemoSteps for privacy-redacted soft-yield, got %+v", got)
	}
}

func TestDemoBufferPath2IdleDiffCaptureAndStopSessionWipe(t *testing.T) {
	t.Setenv("ADK_COMPUTER_USE_DEMO_OBSERVE", "")

	st, err := store.Open(filepath.Join(t.TempDir(), "demo-path2.db"))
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

	hub.desktop.ApplyMeta("ax_info", desktop.MetaUpdate{
		FocusedApp:    optStr("Sheets"),
		FocusedWindow: optStr("Invoices"),
	})
	hub.desktop.ApplyControlsSnapshot("Sheets", []desktop.Control{
		{ID: 1, Label: "Status: Open", Role: "AXStaticText", X: 400, Y: 250, W: 80, H: 20},
	}, nil, "", "")
	if _, err := hub.mailbox.Update(1, 160, 90, makeDistinctPatternJPEG(t, 0)); err != nil {
		t.Fatalf("mailbox.Update(1): %v", err)
	}

	// 1. Default DemoObserve == false ignores idle diffs.
	hub.handleOSReactiveEvent(map[string]any{
		"source": "os:user_idle",
		"kind":   "opportunity",
		"payload": map[string]any{
			"user_active": true,
		},
	})
	if _, err := hub.mailbox.Update(2, 160, 90, makeDistinctPatternJPEG(t, 1)); err != nil {
		t.Fatalf("mailbox.Update(2): %v", err)
	}
	hub.desktop.ApplyControlsSnapshot("Sheets", []desktop.Control{
		{ID: 1, Label: "Status: Paid", Role: "AXStaticText", X: 400, Y: 250, W: 80, H: 20},
	}, nil, "", "")
	hub.handleOSReactiveEvent(map[string]any{
		"source": "os:user_idle",
		"kind":   "opportunity",
		"payload": map[string]any{
			"user_active": false,
		},
	})
	if got := hub.sessionCtx.DemoSteps(); len(got) != 0 {
		t.Fatalf("expected 0 DemoSteps when DemoObserve=false, got %+v", got)
	}

	// 2. Enable DemoObserve == true via PATCH /api/settings and verify Path 2 captures active -> idle diff.
	ts := httptest.NewServer(hub.Handler())
	t.Cleanup(ts.Close)
	req, err := http.NewRequest(http.MethodPatch, ts.URL+"/api/settings", strings.NewReader(`{"demo_observe":true}`))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-ADK-CU-Admin-Token", hub.adminToken)
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatalf("PATCH /api/settings: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PATCH /api/settings status=%d, want 200", resp.StatusCode)
	}

	// Transition false -> true captures baseline (Frame 2, "Status: Paid").
	hub.handleOSReactiveEvent(map[string]any{
		"source": "os:user_idle",
		"kind":   "opportunity",
		"payload": map[string]any{
			"user_active": true,
		},
	})
	// User edits screen (Frame 3 with distinct pattern + new control).
	if _, err := hub.mailbox.Update(3, 160, 90, makeDistinctPatternJPEG(t, 2)); err != nil {
		t.Fatalf("mailbox.Update(3): %v", err)
	}
	hub.desktop.ApplyControlsSnapshot("Sheets", []desktop.Control{
		{ID: 1, Label: "Status: Paid", Role: "AXStaticText", X: 400, Y: 250, W: 80, H: 20},
		{ID: 2, Label: "Row 2 Done", Role: "AXStaticText", X: 400, Y: 290, W: 80, H: 20},
	}, nil, "", "")
	// Transition true -> false diffs and records DemoStep.
	hub.handleOSReactiveEvent(map[string]any{
		"source": "os:user_idle",
		"kind":   "opportunity",
		"payload": map[string]any{
			"user_active": false,
		},
	})

	steps := hub.sessionCtx.DemoSteps()
	if len(steps) != 1 {
		t.Fatalf("expected 1 DemoStep from idle_diff Path 2, got %d: %+v", len(steps), steps)
	}
	if steps[0].Source != "idle_diff" || len(steps[0].AddedControls) == 0 || steps[0].AddedControls[0] != "Row 2 Done" {
		t.Fatalf("unexpected Path 2 DemoStep: %+v", steps[0])
	}

	// 3. StopSession atomically wipes DemoBuffer.
	hub.StopSession("test_stop")
	if got := hub.sessionCtx.DemoSteps(); len(got) != 0 {
		t.Fatalf("expected StopSession to wipe DemoBuffer, got %+v", got)
	}
}

func TestDemoBufferPath3UserClickTargetSanitizationAndEnvOverride(t *testing.T) {
	t.Setenv("ADK_COMPUTER_USE_DEMO_OBSERVE", "")

	st, err := store.Open(filepath.Join(t.TempDir(), "demo-path3.db"))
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

	// 1. Default DemoObserve == false ignores os:user_click_target.
	hub.handleOSReactiveEvent(map[string]any{
		"source": "os:user_click_target",
		"kind":   "os:user_click_target",
		"payload": map[string]any{
			"app":          "Numbers",
			"window":       "Payroll",
			"ax_role":      "AXButton",
			"target_label": "Mark Paid",
			"x":            640,
			"y":            310,
		},
	})
	if got := hub.sessionCtx.DemoSteps(); len(got) != 0 {
		t.Fatalf("expected 0 DemoSteps when DemoObserve=false, got %+v", got)
	}

	// 2. Opt in via ADK_COMPUTER_USE_DEMO_OBSERVE=1 env override.
	t.Setenv("ADK_COMPUTER_USE_DEMO_OBSERVE", "1")
	hub.handleOSReactiveEvent(map[string]any{
		"source": "os:user_click_target",
		"kind":   "os:user_click_target",
		"payload": map[string]any{
			"app":          "Numbers",
			"window":       "Payroll",
			"ax_role":      "AXButton",
			"target_label": "Mark Paid",
			"x":            640,
			"y":            310,
		},
	})
	steps := hub.sessionCtx.DemoSteps()
	if len(steps) != 1 {
		t.Fatalf("expected 1 DemoStep from Path 3 user_click_target, got %d: %+v", len(steps), steps)
	}
	if steps[0].Source != "user_click" || steps[0].ClickedRole != "AXButton" ||
		steps[0].ClickedLabel != "Mark Paid" || steps[0].ClickX != 640 || steps[0].ClickY != 310 {
		t.Fatalf("unexpected Path 3 DemoStep: %+v", steps[0])
	}

	// 3. Reject AXSecureTextField, sensitive labels, and denylisted apps.
	rejectedPayloads := []map[string]any{
		{
			"app":          "Safari",
			"window":       "Sign In",
			"ax_role":      "AXSecureTextField",
			"target_label": "Enter",
			"x":            400,
			"y":            300,
		},
		{
			"app":          "Safari",
			"window":       "Checkout",
			"ax_role":      "AXTextField",
			"target_label": "Credit Card Number",
			"x":            410,
			"y":            320,
		},
		{
			"app":          "Safari",
			"window":       "Settings",
			"ax_role":      "AXTextField",
			"target_label": "API Key",
			"x":            420,
			"y":            340,
		},
		{
			"app":          "1Password",
			"window":       "Vault",
			"ax_role":      "AXButton",
			"target_label": "Copy",
			"x":            500,
			"y":            200,
		},
	}
	for _, payload := range rejectedPayloads {
		hub.handleOSReactiveEvent(map[string]any{
			"source":  "os:user_click_target",
			"kind":    "os:user_click_target",
			"payload": payload,
		})
	}
	if got := hub.sessionCtx.DemoSteps(); len(got) != 1 {
		t.Fatalf("expected sensitive/denylisted clicks to be rejected, got %d steps: %+v", len(got), got)
	}

	// 4. PrivacyPaused wipes existing steps and blocks new click targets.
	hub.sessionCtx.SetPrivacyPaused(true)
	hub.handleOSReactiveEvent(map[string]any{
		"source": "os:user_click_target",
		"kind":   "os:user_click_target",
		"payload": map[string]any{
			"app":          "Numbers",
			"window":       "Payroll",
			"ax_role":      "AXButton",
			"target_label": "Row 2",
			"x":            640,
			"y":            360,
		},
	})
	if got := hub.sessionCtx.DemoSteps(); len(got) != 0 {
		t.Fatalf("expected 0 DemoSteps while PrivacyPaused, got %+v", got)
	}
}

// TestCanvasStageWatcherBlocksDirectClickWithoutActiveWatchOptIn verifies P0-1:
// an armed [risk=low] stage authorizes ONLY its own pinned stage code, NEVER arbitrary
// OpClick on other visible controls unless WatchAct && ProactiveWatchAct are both true.
func TestCanvasStageWatcherBlocksDirectClickWithoutActiveWatchOptIn(t *testing.T) {
	t.Setenv("ADK_COMPUTER_USE_PROACTIVE_WATCH_ACT", "")

	runCase := func(t *testing.T, code string) int32 {
		t.Helper()
		decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"answers": map[string]any{
					"is_risky":      map[string]any{"noul": 0.02},
					"slot_applies":  map[string]any{"noul": 0.04},
					"plan_applies":  map[string]any{"noul": 0.05},
					"click_applies": map[string]any{"noul": 0.97},
				},
				"usage": map[string]any{"total_input_tokens": 10},
			})
		}))
		t.Cleanup(decSrv.Close)

		st, err := store.Open(filepath.Join(t.TempDir(), "watcher-no-direct-click.db"))
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		t.Cleanup(func() { _ = st.Close() })

		dc := decisions.NewClient(decisions.Config{Endpoint: decSrv.URL, APIKey: "k"})
		hub, err := NewHub(HubConfig{
			Store:             st,
			Safety:            safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
			DecisionsRouter:   fastpath.NewDecisionsRouter(fastpath.DecisionsRouterConfig{Client: dc}),
			LocalHostID:       "w-nodc",
			LocalHostSecret:   "w-nodc-secret-0123456789abcdef",
			FastHandsOverride: optStr("1"),
			STTShadowOverride: optStr("0"),
		})
		if err != nil {
			t.Fatalf("NewHub: %v", err)
		}
		t.Cleanup(func() { _ = hub.Close() })

		hub.planner = live.NewPlanner(live.Config{
			DecisionsClient: dc,
			Mailbox:         hub.mailbox,
			Executor:        hub.executor,
			Overlays:        hub.overlays,
			SessionContext:  hub.sessionCtx,
			Desktop:         hub.desktop,
			HostBridge:      hub,
			Settings:        func() protocol.Settings { return hub.currentSettings() },
		})
		hub.canvasWatcher.setTimingsForTest(20*time.Millisecond, 5*time.Second, 10*time.Minute)

		var hostActions atomic.Int32
		connectSoftYieldHost(t, hub, "w-nodc", "w-nodc-secret-0123456789abcdef", func(cmd protocol.ActionCommand) {
			hostActions.Add(1)
		})

		res, err := hub.planner.JSCanvas().RunOneShot(context.Background(), jscanvas.BlockSpec{
			Producer: jscanvas.ProducerPlanner,
			Goal:     "watch",
			Code:     code,
		})
		if err != nil || !res.OK {
			t.Fatalf("RunOneShot: err=%v res=%+v", err, res)
		}

		hub.desktop.ApplyControlsSnapshot("Numbers", []desktop.Control{
			{ID: 1, Label: "Approve Row", Role: "AXButton", X: 620, Y: 310, W: 80, H: 28},
		}, nil, "", "")
		if _, err := hub.mailbox.Update(1, 160, 90, makeDistinctPatternJPEG(t, 0)); err != nil {
			t.Fatalf("mailbox.Update(1): %v", err)
		}
		hub.notifyCanvasStageWatcher()
		waitForCondition(t, time.Second, "armed on frame 1", func() bool {
			hub.canvasWatcher.mu.Lock()
			defer hub.canvasWatcher.mu.Unlock()
			return hub.canvasWatcher.armed && hub.canvasWatcher.lastEvaluatedFrameID == 1
		})

		if _, err := hub.mailbox.Update(2, 160, 90, makeDistinctPatternJPEG(t, 1)); err != nil {
			t.Fatalf("mailbox.Update(2): %v", err)
		}
		hub.notifyCanvasStageWatcher()
		waitForCondition(t, 2*time.Second, "frame 2 evaluated", func() bool {
			hub.canvasWatcher.mu.Lock()
			defer hub.canvasWatcher.mu.Unlock()
			return hub.canvasWatcher.lastEvaluatedFrameID >= 2
		})
		return hostActions.Load()
	}

	t.Run("stage_only_without_watch_never_direct_clicks", func(t *testing.T) {
		const stageOnly = `
// PLAN: Dismiss the cookie toast if it shows up
// @stage: dismiss_toast [risk=low] trigger: cookie toast visible
// await press("Escape");
// @end
return done("armed");
`
		if got := runCase(t, stageOnly); got != 0 {
			t.Fatalf("expected 0 direct clicks for armed stage with ProactiveWatchAct=false, got %d", got)
		}
	})

	t.Run("guide_watch_with_stage_never_direct_clicks", func(t *testing.T) {
		const guideStage = `
// PLAN: [watch=on_change, mode=guide] Highlight new rows only
// @stage: dismiss_toast [risk=low] trigger: cookie toast visible
// await press("Escape");
// @end
return done("armed");
`
		if got := runCase(t, guideStage); got != 0 {
			t.Fatalf("expected 0 direct clicks for mode=guide watch with armed stage, got %d", got)
		}
	})
}

// TestPatchSettingsDisablingProactiveWatchActCancelsInFlightBackgroundTurn verifies P2-4:
// PATCH /api/settings flipping proactive_watch_act from true -> false immediately cancels
// any in-flight proactive active-watch background turn.
func TestPatchSettingsDisablingProactiveWatchActCancelsInFlightBackgroundTurn(t *testing.T) {
	t.Setenv("ADK_COMPUTER_USE_PROACTIVE_WATCH_ACT", "")

	st, err := store.Open(filepath.Join(t.TempDir(), "patch-cancel-watch.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if _, err := st.UpdateSettings(map[string]any{"proactive_watch_act": true}); err != nil {
		t.Fatalf("UpdateSettings: %v", err)
	}

	hub, err := NewHub(HubConfig{
		Store:             st,
		Safety:            safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
		AdminToken:        "test-admin-token-watch-cancel",
		FastHandsOverride: optStr("1"),
		STTShadowOverride: optStr("0"),
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })

	lease, bgCtx, acquired := hub.TryBeginBackgroundTurn(0, "active standing watch", context.Background(), 30*time.Second, nil)
	if !acquired {
		t.Fatal("expected background turn lease to be acquired")
	}
	defer lease.Release()

	req := httptest.NewRequest(http.MethodPatch, "/api/settings", strings.NewReader(`{"proactive_watch_act":false}`))
	req.Host = "127.0.0.1:4848"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-ADK-CU-Admin-Token", "test-admin-token-watch-cancel")
	rr := httptest.NewRecorder()
	hub.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("PATCH /api/settings status=%d body=%s", rr.Code, rr.Body.String())
	}

	select {
	case <-bgCtx.Done():
	case <-time.After(time.Second):
		t.Fatal("expected PATCH proactive_watch_act=false to cancel in-flight background turn immediately")
	}
}

// TestCanvasStageWatcherMutatingActiveWatchRebaselinesPostTurnFrame verifies P2-5:
// after a mutating active-watch turn completes and changes the screen, the watcher
// rebaselines to the post-turn frame so its own mutation does NOT immediately re-trigger itself.
func TestCanvasStageWatcherMutatingActiveWatchRebaselinesPostTurnFrame(t *testing.T) {
	t.Setenv("ADK_COMPUTER_USE_PROACTIVE_WATCH_ACT", "1")

	var plannerCalls atomic.Int32
	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"answers": map[string]any{
				"is_risky":      map[string]any{"noul": 0.01},
				"plan_applies":  map[string]any{"noul": 0.96},
				"click_applies": map[string]any{"noul": 0.05},
			},
			"usage": map[string]any{"total_input_tokens": 12},
		})
	}))
	t.Cleanup(decSrv.Close)

	genSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if !strings.Contains(r.URL.Path, "streamGenerateContent") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"COMPLETE"}]},"finishReason":"STOP"}]}`))
			return
		}
		plannerCalls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		payload, _ := json.Marshal(map[string]any{
			"candidates": []any{map[string]any{
				"content": map[string]any{
					"role": "model",
					"parts": []any{map[string]any{
						"functionCall": map[string]any{
							"name": "run_js",
							"args": map[string]any{
								"code": `await click(600, 300); await say("Approved."); return done("ok");`,
								"done": true,
							},
						},
					}},
				},
				"finishReason": "STOP",
			}},
		})
		_, _ = w.Write([]byte("data: " + string(payload) + "\n\n"))
	}))
	t.Cleanup(func() { genSrv.CloseClientConnections(); genSrv.Close() })

	st, err := store.Open(filepath.Join(t.TempDir(), "active-watch-rebaseline.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	dc := decisions.NewClient(decisions.Config{Endpoint: decSrv.URL, APIKey: "k"})
	hub, err := NewHub(HubConfig{
		Store:             st,
		Safety:            safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
		DecisionsRouter:   fastpath.NewDecisionsRouter(fastpath.DecisionsRouterConfig{Client: dc}),
		LocalHostID:       "aw-rebaseline",
		LocalHostSecret:   "aw-rebaseline-secret-0123456789a",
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
		HTTPClient: genSrv.Client(),
		HTTPOptions: genai.HTTPOptions{
			BaseURL: genSrv.URL,
		},
	})
	if err != nil {
		t.Fatalf("genai.NewClient: %v", err)
	}
	hub.planner = live.NewPlanner(live.Config{
		GenAIClient:     gc,
		DecisionsClient: dc,
		Mailbox:         hub.mailbox,
		Executor:        hub.executor,
		Overlays:        hub.overlays,
		SessionContext:  hub.sessionCtx,
		Desktop:         hub.desktop,
		HostBridge:      hub,
		Settings:        func() protocol.Settings { return hub.currentSettings() },
	})
	hub.canvasWatcher.setTimingsForTest(20*time.Millisecond, 5*time.Second, 10*time.Minute)

	// Host click mutates the screen to Frame 3 (distinct JPEG) — representing the agent's own edit.
	var hostClicks atomic.Int32
	connectSoftYieldHost(t, hub, "aw-rebaseline", "aw-rebaseline-secret-0123456789a", func(cmd protocol.ActionCommand) {
		if cmd.Kind == protocol.ActionClick {
			n := hostClicks.Add(1)
			_, _ = hub.mailbox.Update(int64(2+n), 160, 90, makeDistinctPatternJPEG(t, int(10+n)))
		}
	})

	res, err := hub.planner.JSCanvas().RunOneShot(context.Background(), jscanvas.BlockSpec{
		Producer: jscanvas.ProducerPlanner,
		Goal:     "auto approve rows",
		Code: `
// PLAN: [watch=on_change, mode=act] Auto-approve incoming rows
return done("armed");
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

	// External change arrives (Frame 2): active watch wakes ONCE and clicks (producing Frame 3).
	_, _ = hub.mailbox.Update(2, 160, 90, makeDistinctPatternJPEG(t, 1))
	hub.notifyCanvasStageWatcher()
	waitForCondition(t, 3*time.Second, "active watch completed first wake and rebaselined to frame 3", func() bool {
		hub.canvasWatcher.mu.Lock()
		defer hub.canvasWatcher.mu.Unlock()
		return hostClicks.Load() == 1 && hub.canvasWatcher.lastEvaluatedFrameID >= 3
	})

	// Notify watcher again on Frame 3 — MUST NOT re-trigger on its own mutation!
	hub.notifyCanvasStageWatcher()
	time.Sleep(250 * time.Millisecond)
	if got := hostClicks.Load(); got != 1 {
		t.Fatalf("mutating active watch re-triggered on its own post-turn frame: clicks=%d plannerCalls=%d", got, plannerCalls.Load())
	}
}

// TestEnvOverridesReflectedInSettingsAndPrivacyPauseSync verifies P2-7:
// ADK_COMPUTER_USE_PROACTIVE_WATCH_ACT and ADK_COMPUTER_USE_DEMO_OBSERVE appear in
// /api/status and /api/settings, and Hub's privacy-pause setters sync to SessionContext.
func TestEnvOverridesReflectedInSettingsAndPrivacyPauseSync(t *testing.T) {
	t.Setenv("ADK_COMPUTER_USE_PROACTIVE_WATCH_ACT", "1")
	t.Setenv("ADK_COMPUTER_USE_DEMO_OBSERVE", "1")

	st, err := store.Open(filepath.Join(t.TempDir(), "env-overrides-status.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	hub, err := NewHub(HubConfig{
		Store:             st,
		Safety:            safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
		AdminToken:        "test-admin-token-env-check",
		FastHandsOverride: optStr("1"),
		STTShadowOverride: optStr("0"),
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })

	// 1. GET /api/status reflects effective env overrides.
	statusReq := httptest.NewRequest(http.MethodGet, "/api/status", nil)
	statusReq.Host = "127.0.0.1:4848"
	statusRR := httptest.NewRecorder()
	hub.Handler().ServeHTTP(statusRR, statusReq)
	if statusRR.Code != http.StatusOK {
		t.Fatalf("GET /api/status: %d %s", statusRR.Code, statusRR.Body.String())
	}
	var statusBody map[string]any
	if err := json.Unmarshal(statusRR.Body.Bytes(), &statusBody); err != nil {
		t.Fatalf("decode /api/status: %v", err)
	}
	if statusBody["proactive_watch_act"] != true || statusBody["demo_observe"] != true {
		t.Fatalf("expected env overrides in /api/status, got %+v", statusBody)
	}

	// 2. GET /api/settings reflects effective env overrides.
	setReq := httptest.NewRequest(http.MethodGet, "/api/settings", nil)
	setReq.Host = "127.0.0.1:4848"
	setReq.Header.Set("X-ADK-CU-Admin-Token", "test-admin-token-env-check")
	setRR := httptest.NewRecorder()
	hub.Handler().ServeHTTP(setRR, setReq)
	if setRR.Code != http.StatusOK {
		t.Fatalf("GET /api/settings: %d %s", setRR.Code, setRR.Body.String())
	}
	var setBody map[string]any
	if err := json.Unmarshal(setRR.Body.Bytes(), &setBody); err != nil {
		t.Fatalf("decode /api/settings: %v", err)
	}
	if setBody["proactive_watch_act"] != true || setBody["demo_observe"] != true {
		t.Fatalf("expected env overrides in /api/settings, got %+v", setBody)
	}

	// 3. Hub privacy-pause setters wire directly to SessionContext.SetPrivacyPaused.
	hub.setRecorderWorkspacePrivacy(true)
	if !hub.sessionCtx.PrivacyPaused() {
		t.Fatal("expected setRecorderWorkspacePrivacy(true) to set SessionContext.PrivacyPaused()")
	}
	hub.setRecorderWorkspacePrivacy(false)
	if hub.sessionCtx.PrivacyPaused() {
		t.Fatal("expected setRecorderWorkspacePrivacy(false) to clear SessionContext.PrivacyPaused()")
	}
	hub.setRecorderUserIdlePrivacy(false, true)
	if !hub.sessionCtx.PrivacyPaused() {
		t.Fatal("expected setRecorderUserIdlePrivacy(false, true) to set SessionContext.PrivacyPaused()")
	}
	hub.setRecorderUserIdlePrivacy(false, false)
	if hub.sessionCtx.PrivacyPaused() {
		t.Fatal("expected setRecorderUserIdlePrivacy(false, false) to clear SessionContext.PrivacyPaused()")
	}
}

func TestPatchSettingsDisableDemoObserveClearsRecordedSteps(t *testing.T) {
	t.Setenv("ADK_COMPUTER_USE_DEMO_OBSERVE", "")

	st, err := store.Open(filepath.Join(t.TempDir(), "demo-patch-clear.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	const adminTok = "test-admin-token-demo-clear"
	hub, err := NewHub(HubConfig{
		Store:             st,
		Safety:            safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
		AdminToken:        adminTok,
		FastHandsOverride: optStr("1"),
		STTShadowOverride: optStr("0"),
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })

	if _, err := st.UpdateSettings(map[string]any{"demo_observe": true}); err != nil {
		t.Fatalf("enable demo_observe: %v", err)
	}
	hub.sessionCtx.RecordDemoStep(live.DemoStep{
		Timestamp: time.Now(),
		Source:    "soft_yield",
		App:       "Notes",
		Summary:   "edited Status to Done",
	})
	if before := hub.sessionCtx.RenderPromptContext(live.ContextRenderOptions{MaxChars: 1800}); !strings.Contains(before, "edited Status to Done") {
		t.Fatalf("expected recorded demo step in prompt before disabling, got:\n%s", before)
	}

	req := httptest.NewRequest(http.MethodPatch, "/api/settings", strings.NewReader(`{"demo_observe":false}`))
	req.Host = "127.0.0.1:4848"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-ADK-CU-Admin-Token", adminTok)
	rr := httptest.NewRecorder()
	hub.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("PATCH /api/settings: %d %s", rr.Code, rr.Body.String())
	}

	if steps := hub.sessionCtx.DemoSteps(); len(steps) != 0 {
		t.Fatalf("expected 0 demo steps immediately after disabling demo_observe, got %+v", steps)
	}
	if after := hub.sessionCtx.RenderPromptContext(live.ContextRenderOptions{MaxChars: 1800}); strings.Contains(after, "edited Status to Done") {
		t.Fatalf("demo step must be cleared from prompt immediately after PATCH demo_observe=false, got:\n%s", after)
	}
}
