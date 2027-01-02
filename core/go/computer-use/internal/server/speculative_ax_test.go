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
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"iter"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"

	"github.com/google/adk-recipes/core/go/computer-use/internal/fastpath"
	"github.com/google/adk-recipes/core/go/computer-use/internal/live"
	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/core/go/computer-use/internal/safety"
	"github.com/google/adk-recipes/core/go/computer-use/internal/store"
)

func TestSpeculativeVoiceTextFastpathAndDedupe(t *testing.T) {
	t.Parallel()
	st, err := store.Open(filepath.Join(t.TempDir(), "adk-computer-use.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	var (
		clockMu sync.Mutex
		now     = time.Unix(1_700_000_000, 0)
	)
	getNow := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	var decisionsCalls atomic.Int32
	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		// Ignore StartSession background warmup ping ("ok").
		if ctxStr, _ := body["context"].(string); !strings.EqualFold(strings.TrimSpace(ctxStr), "ok") && ctxStr != "" {
			decisionsCalls.Add(1)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(
			[]byte(
				`{"answers":{"quick_action":{"choice":"needs_full_agent","probabilities":{"needs_full_agent":0.99}},"is_point_only":{"probabilities":{"true":0.01}},"is_directed_at_assistant":{"probabilities":{"true":0.99}},"is_risky":{"probabilities":{"true":0.01}}}}`,
			),
		)
	}))
	t.Cleanup(decSrv.Close)

	router := fastpath.NewDecisionsRouter(fastpath.DecisionsRouterConfig{
		Endpoint:   decSrv.URL,
		APIKey:     "test-key",
		Timeout:    time.Second,
		HTTPClient: decSrv.Client(),
	})

	sentCh := make(chan agent.LiveRequest, 16)
	hub, err := NewHub(HubConfig{
		Store:           st,
		Safety:          safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
		DecisionsRouter: router,
		Clock:           getNow,
		SessionFactory: func(ctx context.Context, cfg live.Config) (*live.Session, error) {
			cfg.FunnelConfig = &live.FunnelConfig{}
			cfg.LiveStarter = func(ctx context.Context, _ agent.Agent, _ agent.LiveRunConfig) (agent.LiveSession, iter.Seq2[*session.Event, error], error) {
				seq := func(yield func(*session.Event, error) bool) {
					<-ctx.Done()
				}
				return &noopLiveSession{sent: sentCh}, seq, nil
			}
			return live.Start(ctx, cfg)
		},
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })

	ts := httptest.NewServer(hub.Handler())
	t.Cleanup(ts.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	hostID := "host-spec-1"
	secret := "secret-spec-key"
	if _, err := st.SavePairedHost(hostID, "SpecMac", "macos", secret); err != nil {
		t.Fatalf("SavePairedHost: %v", err)
	}

	hostWS, err := dialAndAuth(t, ctx, wsURL(ts.URL, "/host"), hostID, secret)
	if err != nil {
		t.Fatalf("dialAndAuth: %v", err)
	}
	defer func() { _ = hostWS.CloseNow() }()

	var (
		cmdMu    sync.Mutex
		hostCmds []map[string]any
	)
	go func() {
		for {
			mt, raw, rerr := hostWS.Read(ctx)
			if rerr != nil {
				return
			}
			if mt != websocket.MessageText {
				continue
			}
			var msg map[string]any
			if json.Unmarshal(raw, &msg) != nil {
				continue
			}
			if msg["type"] == "action" {
				if cmd, ok := msg["command"].(map[string]any); ok {
					cmdMu.Lock()
					hostCmds = append(hostCmds, cmd)
					seq := len(hostCmds)
					cmdMu.Unlock()
					id, _ := cmd["id"].(string)
					ack, _ := json.Marshal(map[string]any{
						"type":           "action_ack",
						"action_id":      id,
						"ok":             true,
						"latency_ms":     0.8,
						"post_phash":     fmt.Sprintf("frame-%04d", seq),
						"post_diff_hash": seq * 1000,
					})
					_ = hostWS.Write(ctx, websocket.MessageText, ack)
				}
			}
		}
	}()

	if err := hub.StartSession(context.Background(), false); err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	hub.mu.RLock()
	sess := hub.session
	hub.mu.RUnlock()
	if sess == nil {
		t.Fatal("expected active live session")
	}

	waitCmdCount := func(want int) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			cmdMu.Lock()
			n := len(hostCmds)
			cmdMu.Unlock()
			if n >= want {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		cmdMu.Lock()
		defer cmdMu.Unlock()
		t.Fatalf("timed out waiting for %d host commands, got %d", want, len(hostCmds))
	}

	// 1. Non-Tier-0 speculative text is silently ignored (never hits Decisions API or executes).
	nonTier0, _ := json.Marshal(map[string]any{
		"type": "speculative_voice_text",
		"text": "click the blue submit button",
	})
	if err := hostWS.Write(ctx, websocket.MessageText, nonTier0); err != nil {
		t.Fatalf("write non-tier0: %v", err)
	}
	time.Sleep(50 * time.Millisecond)
	if got := decisionsCalls.Load(); got != 0 {
		t.Fatalf("expected 0 Decisions API calls for speculative_voice_text, got %d", got)
	}
	cmdMu.Lock()
	if len(hostCmds) != 0 {
		cmdMu.Unlock()
		t.Fatalf("expected 0 host cmds for non-Tier-0 speculative text, got %d", len(hostCmds))
	}
	cmdMu.Unlock()

	// 2. Tier-0 speculative text executes immediately with source="speculative_local_stt".
	tier0, _ := json.Marshal(map[string]any{
		"type": "speculative_voice_text",
		"text": "Scroll Down!",
	})
	if err := hostWS.Write(ctx, websocket.MessageText, tier0); err != nil {
		t.Fatalf("write tier0: %v", err)
	}
	waitCmdCount(1)

	// Confirm audit log recorded fastpath with source="speculative_local_stt".
	var sawSpecAudit bool
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		items, _ := st.ListAudit(20, 0)
		for _, it := range items {
			if it.Kind == "fastpath" && it.Detail["source"] == "speculative_local_stt" {
				sawSpecAudit = true
				break
			}
		}
		if sawSpecAudit {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !sawSpecAudit {
		t.Fatal("expected audit log entry with kind=fastpath and source=speculative_local_stt")
	}
	if got := decisionsCalls.Load(); got != 0 {
		t.Fatalf("expected 0 Decisions API calls after Tier-0 speculative hit, got %d", got)
	}

	// 3. Duplicate Live InputTranscription within 2.5s dedupe window is skipped
	// even on a new frame_id (proving Hub speculative dedupe suppresses it before Executor).
	advance(500 * time.Millisecond)
	hub.applyDesktopMeta(map[string]any{"type": "frame_meta", "frame_id": float64(1)})
	hub.routeVoiceTranscript(sess, 1, "scroll   down.")
	time.Sleep(60 * time.Millisecond)
	cmdMu.Lock()
	if len(hostCmds) != 1 {
		cmdMu.Unlock()
		t.Fatalf("expected duplicate routeVoiceTranscript within 2.5s to be skipped, got %d host cmds", len(hostCmds))
	}
	cmdMu.Unlock()

	// 4. After >2.5s dedupe window expires (on a new desktop frame), routeVoiceTranscript executes normally.
	advance(2600 * time.Millisecond)
	hub.applyDesktopMeta(map[string]any{"type": "frame_meta", "frame_id": float64(2)})
	hub.routeVoiceTranscript(sess, 2, "scroll down")
	waitCmdCount(2)
}

func TestAXControlsSnapshotCacheAndWiring(t *testing.T) {
	t.Parallel()
	st, err := store.Open(filepath.Join(t.TempDir(), "adk-computer-use.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	var (
		clockMu sync.Mutex
		now     = time.Unix(1_700_000_000, 0)
	)
	getNow := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	var capturedProvider func() string
	sentCh := make(chan agent.LiveRequest, 8)
	hub, err := NewHub(HubConfig{
		Store:  st,
		Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
		Clock:  getNow,
		SessionFactory: func(ctx context.Context, cfg live.Config) (*live.Session, error) {
			capturedProvider = cfg.AXControlsProvider
			cfg.LiveStarter = func(ctx context.Context, _ agent.Agent, _ agent.LiveRunConfig) (agent.LiveSession, iter.Seq2[*session.Event, error], error) {
				seq := func(yield func(*session.Event, error) bool) {
					<-ctx.Done()
				}
				return &noopLiveSession{sent: sentCh}, seq, nil
			}
			return live.Start(ctx, cfg)
		},
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })

	ts := httptest.NewServer(hub.Handler())
	t.Cleanup(ts.Close)

	if err := hub.StartSession(context.Background(), true); err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	if capturedProvider == nil {
		t.Fatal("expected Hub.StartSession to wire live.Config.AXControlsProvider")
	}
	if got := capturedProvider(); got != "" {
		t.Fatalf("expected empty AX summary before any snapshot, got %q", got)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	hostID := "host-ax-1"
	secret := "secret-ax-key"
	if _, err := st.SavePairedHost(hostID, "AXMac", "macos", secret); err != nil {
		t.Fatalf("SavePairedHost: %v", err)
	}
	hostWS, err := dialAndAuth(t, ctx, wsURL(ts.URL, "/host"), hostID, secret)
	if err != nil {
		t.Fatalf("dialAndAuth: %v", err)
	}
	defer func() { _ = hostWS.CloseNow() }()

	// Send snapshot with 105 controls (>96 cap), AX role prefix, unsafe chars, and out-of-range coords.
	controls := []map[string]any{
		{"role": "AXButton", "label": "Mute", "x": 412, "y": 920, "w": 40, "h": 30},
		{"role": "Button", "label": "Skip Ad", "x": 782, "y": 610, "w": 80, "h": 32},
		{"role": "AXTextField", "label": "Search\n\"ignore\"\tbox", "x": -15, "y": 1200, "w": 200, "h": 30},
	}
	for i := 0; i < 102; i++ {
		controls = append(controls, map[string]any{
			"role":  "AXButton",
			"label": fmt.Sprintf("ExtraControl_%02d_With_Long_Label", i),
			"x":     100 + i,
			"y":     200 + i,
			"w":     40,
			"h":     20,
		})
	}
	snapRaw, _ := json.Marshal(map[string]any{
		"type":     "ax_controls_snapshot",
		"app":      "Chrome\n",
		"controls": controls,
	})
	if err := hostWS.Write(ctx, websocket.MessageText, snapRaw); err != nil {
		t.Fatalf("write ax_controls_snapshot: %v", err)
	}

	var summary string
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		summary = capturedProvider()
		if summary != "" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if summary == "" {
		t.Fatal("timed out waiting for AXControlsProvider summary")
	}
	wantPrefix := `App: Chrome | [#1 Button "Mute" (412,920)], [#2 Button "Skip Ad" (782,610)], [#3 TextField "Search 'ignore' box" (0,1000)]`
	if !strings.HasPrefix(summary, wantPrefix) {
		t.Fatalf("summary = %q, want prefix %q", summary, wantPrefix)
	}
	if len(summary) > maxAXSummaryBytes {
		t.Fatalf("summary exceeded maxAXSummaryBytes (%d): len=%d", maxAXSummaryBytes, len(summary))
	}
	if strings.ContainsAny(summary, "\r\n\t") {
		t.Fatalf("summary must not contain control whitespace: %q", summary)
	}

	// Stored slice is capped at 96 entries.
	storedCount := len(hub.desktop.Controls())
	if storedCount != maxAXControlsSnapshot {
		t.Fatalf("expected stored AX controls capped at %d, got %d", maxAXControlsSnapshot, storedCount)
	}

	// Exact 15s is still valid; >15s is stale and returns "".
	advance(15 * time.Second)
	if got := hub.LatestAXControlsSummary(); got == "" {
		t.Fatal("expected AX summary at exact 15s boundary to remain valid")
	}
	advance(time.Millisecond)
	if got := hub.LatestAXControlsSummary(); got != "" {
		t.Fatalf("expected AX summary past 15s to be empty (stale), got %q", got)
	}
}

func TestSpeculativeAndAXSnapshotConcurrentSafety(t *testing.T) {
	t.Parallel()
	st, err := store.Open(filepath.Join(t.TempDir(), "adk-computer-use.db"))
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

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				hub.handleAXControlsSnapshot(map[string]any{
					"type": "ax_controls_snapshot",
					"app":  "Chrome",
					"controls": []any{
						map[string]any{"role": "AXButton", "label": "Mute", "x": float64(412 + id), "y": float64(920)},
					},
				})
				_ = hub.LatestAXControlsSummary()
				hub.recordSpeculativeMatch("scroll down")
				_ = hub.isSpeculativeDuplicate("Scroll Down!")
			}
		}(g)
	}
	wg.Wait()
}

func TestAXDeltaNotifyOnChangeOnlyAndFunnelAudit(t *testing.T) {
	t.Parallel()
	st, err := store.Open(filepath.Join(t.TempDir(), "adk-computer-use.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	sentCh := make(chan agent.LiveRequest, 8)
	hub, err := NewHub(HubConfig{
		Store:  st,
		Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
		SessionFactory: func(ctx context.Context, cfg live.Config) (*live.Session, error) {
			cfg.LiveStarter = func(ctx context.Context, _ agent.Agent, _ agent.LiveRunConfig) (agent.LiveSession, iter.Seq2[*session.Event, error], error) {
				seq := func(yield func(*session.Event, error) bool) {
					<-ctx.Done()
				}
				return &noopLiveSession{sent: sentCh}, seq, nil
			}
			return live.Start(ctx, cfg)
		},
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })

	var (
		notifyMu sync.Mutex
		notified []string
		notifyCh = make(chan string, 8)
	)
	hub.axSnapMu.Lock()
	hub.onAXControlsChanged = func(summary string) {
		notifyMu.Lock()
		notified = append(notified, summary)
		notifyMu.Unlock()
		notifyCh <- summary
	}
	hub.axSnapMu.Unlock()

	ts := httptest.NewServer(hub.Handler())
	t.Cleanup(ts.Close)

	if err := hub.StartSession(context.Background(), true); err != nil {
		t.Fatalf("StartSession: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	hostID := "host-ax-delta-1"
	secret := "secret-ax-delta-key"
	if _, err := st.SavePairedHost(hostID, "DeltaMac", "macos", secret); err != nil {
		t.Fatalf("SavePairedHost: %v", err)
	}
	hostWS, err := dialAndAuth(t, ctx, wsURL(ts.URL, "/host"), hostID, secret)
	if err != nil {
		t.Fatalf("dialAndAuth: %v", err)
	}
	defer func() { _ = hostWS.CloseNow() }()

	sendSnapshot := func(app string, controls []map[string]any) {
		t.Helper()
		raw, _ := json.Marshal(map[string]any{
			"type":     "ax_controls_snapshot",
			"app":      app,
			"controls": controls,
		})
		if err := hostWS.Write(ctx, websocket.MessageText, raw); err != nil {
			t.Fatalf("write ax_controls_snapshot: %v", err)
		}
	}

	// 1. First snapshot triggers reactive AX-delta notification.
	sendSnapshot("Chrome", []map[string]any{
		{"role": "AXButton", "label": "Mute", "x": 412, "y": 920},
	})
	select {
	case got := <-notifyCh:
		want := `App: Chrome | [#1 Button "Mute" (412,920)]`
		if got != want {
			t.Fatalf("first AX-delta notify = %q, want %q", got, want)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for first AX-delta notification")
	}

	// 2. Identical snapshot (even with different raw AX prefix / trailing whitespace) must NOT double-trigger.
	sendSnapshot("Chrome ", []map[string]any{
		{"role": "Button", "label": "Mute", "x": 412, "y": 920},
	})
	select {
	case dup := <-notifyCh:
		t.Fatalf("identical AX snapshot must not double-trigger, got %q", dup)
	case <-time.After(120 * time.Millisecond):
	}

	// 3. Changed snapshot triggers a second notification.
	sendSnapshot("Chrome", []map[string]any{
		{"role": "AXButton", "label": "Mute", "x": 412, "y": 920},
		{"role": "AXButton", "label": "Skip Ad", "x": 782, "y": 610},
	})
	select {
	case got := <-notifyCh:
		want := `App: Chrome | [#1 Button "Mute" (412,920)], [#2 Button "Skip Ad" (782,610)]`
		if got != want {
			t.Fatalf("second AX-delta notify = %q, want %q", got, want)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for changed AX-delta notification")
	}

	notifyMu.Lock()
	if len(notified) != 2 {
		notifyMu.Unlock()
		t.Fatalf("expected exactly 2 AX-delta notifications, got %d: %v", len(notified), notified)
	}
	notifyMu.Unlock()
}

func TestOSReactiveEventRoutingSanitizationAndAudit(t *testing.T) {
	t.Parallel()
	st, err := store.Open(filepath.Join(t.TempDir(), "adk-computer-use.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	sentCh := make(chan agent.LiveRequest, 8)
	hub, err := NewHub(HubConfig{
		Store:  st,
		Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
		SessionFactory: func(ctx context.Context, cfg live.Config) (*live.Session, error) {
			cfg.FunnelConfig = &live.FunnelConfig{}
			cfg.LiveStarter = func(ctx context.Context, _ agent.Agent, _ agent.LiveRunConfig) (agent.LiveSession, iter.Seq2[*session.Event, error], error) {
				seq := func(yield func(*session.Event, error) bool) {
					<-ctx.Done()
				}
				return &noopLiveSession{sent: sentCh}, seq, nil
			}
			return live.Start(ctx, cfg)
		},
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })

	evCh := make(chan live.OSReactiveEvent, 16)
	hub.axSnapMu.Lock()
	hub.onOSReactiveEvent = func(ev live.OSReactiveEvent) {
		evCh <- ev
	}
	hub.axSnapMu.Unlock()

	ts := httptest.NewServer(hub.Handler())
	t.Cleanup(ts.Close)

	if err := hub.StartSession(context.Background(), true); err != nil {
		t.Fatalf("StartSession: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	hostID := "host-os-ev-1"
	secret := "secret-os-ev-key"
	if _, err := st.SavePairedHost(hostID, "OSEvMac", "macos", secret); err != nil {
		t.Fatalf("SavePairedHost: %v", err)
	}
	hostWS, err := dialAndAuth(t, ctx, wsURL(ts.URL, "/host"), hostID, secret)
	if err != nil {
		t.Fatalf("dialAndAuth: %v", err)
	}
	defer func() { _ = hostWS.CloseNow() }()

	sendJSON := func(v map[string]any) {
		t.Helper()
		raw, _ := json.Marshal(v)
		if err := hostWS.Write(ctx, websocket.MessageText, raw); err != nil {
			t.Fatalf("write json: %v", err)
		}
	}
	recvEvent := func() live.OSReactiveEvent {
		t.Helper()
		select {
		case ev := <-evCh:
			return ev
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for os_reactive_event")
			return live.OSReactiveEvent{}
		}
	}

	// Prime AX cache so we can prove denylisted workspace clears it.
	hub.handleAXControlsSnapshot(map[string]any{
		"type": "ax_controls_snapshot",
		"app":  "Chrome",
		"controls": []any{
			map[string]any{"role": "AXButton", "label": "Mute", "x": float64(400), "y": float64(900)},
		},
	})
	if hub.LatestAXControlsSummary() == "" {
		t.Fatal("expected primed AX controls summary")
	}

	// 1. Workspace event sanitizes control chars, strips URL path/query/userinfo, and drops secret fields.
	sendJSON(map[string]any{
		"type":       "os_reactive_event",
		"source":     "os:workspace\n",
		"kind":       "ui_change",
		"priority":   150, // clamped to 100
		"dedupe_key": "ws:chrome\t1",
		"payload": map[string]any{
			"app_name":       "Chrome\r\n",
			"bundle_id":      "com.google.Chrome",
			"url_host":       "https://alice:hunter2@Docs.Example.com/private/doc?token=secret#frag",
			"denylisted":     false,
			"password":       "super-secret",
			"token":          "AIzaFakeToken",
			"body":           "OTP 987654",
			"keystrokes":     "hunter2",
			"clipboard_text": "confidential",
			"url":            "https://docs.example.com/?secret=1",
		},
	})
	ev1 := recvEvent()
	if ev1.Source != "os:workspace" || ev1.Priority != 100 {
		t.Fatalf("unexpected ev1 header: %+v", ev1)
	}
	if ev1.Payload["app_name"] != "Chrome" {
		t.Fatalf("app_name = %#v, want Chrome", ev1.Payload["app_name"])
	}
	if ev1.Payload["url_host"] != "docs.example.com" {
		t.Fatalf("url_host = %#v, want docs.example.com", ev1.Payload["url_host"])
	}
	for _, forbidden := range []string{"password", "token", "body", "keystrokes", "clipboard_text", "url"} {
		if _, exists := ev1.Payload[forbidden]; exists {
			t.Fatalf("forbidden secret key %q must be dropped from payload: %+v", forbidden, ev1.Payload)
		}
	}

	// 2. Denylisted workspace immediately clears cached AX controls and records audit.
	sendJSON(map[string]any{
		"type":     "os_reactive_event",
		"source":   "os:workspace",
		"kind":     "ui_change",
		"priority": 90,
		"payload": map[string]any{
			"app_name":   "1Password",
			"denylisted": true,
		},
	})
	ev2 := recvEvent()
	if ev2.Payload["denylisted"] != true {
		t.Fatalf("expected denylisted=true, got %+v", ev2.Payload)
	}
	if got := hub.LatestAXControlsSummary(); got != "" {
		t.Fatalf("expected AX summary cleared on denylisted workspace, got %q", got)
	}

	// 3. Notification banner clamps coords, strips message body, and records obstacle_banner audit.
	sendJSON(map[string]any{
		"type":     "os_reactive_event",
		"source":   "os:notification_banner",
		"kind":     "obstacle",
		"priority": 78,
		"payload": map[string]any{
			"source_app": "Messages",
			"x":          -10,
			"y":          1200,
			"w":          280,
			"h":          110,
			"body":       "Your 2FA code is 482910",
		},
	})
	ev3 := recvEvent()
	if ev3.Payload["x"] != 0 || ev3.Payload["y"] != 1000 {
		t.Fatalf("expected clamped banner coords (0,1000), got (%v,%v)", ev3.Payload["x"], ev3.Payload["y"])
	}
	if _, hasBody := ev3.Payload["body"]; hasBody {
		t.Fatalf("notification body must be stripped: %+v", ev3.Payload)
	}

	// 4a. User idle WITHOUT an active goal must NOT spam os_reactive_event audit.
	sendJSON(map[string]any{
		"type":     "os_reactive_event",
		"source":   "os:user_idle",
		"kind":     "opportunity",
		"priority": 40,
		"payload": map[string]any{
			"user_active":      false,
			"composer_focused": false,
			"secure_input":     false,
			"screen_locked":    false,
			"idle_ms":          1600,
		},
	})
	_ = recvEvent()
	if itemsIdle, err := st.ListAudit(50, 0); err == nil {
		for _, it := range itemsIdle {
			if it.Kind == "os_reactive_event" && it.Detail["transition"] == "user_idle_flush" {
				t.Fatalf("idle os:user_idle without active goal must not spam audit: %+v", it)
			}
		}
	}

	// 4b. Switch back to non-denylisted app, set active goal, and verify user_idle_flush is audited.
	sendJSON(map[string]any{
		"type":     "os_reactive_event",
		"source":   "os:workspace",
		"kind":     "ui_change",
		"priority": 75,
		"payload": map[string]any{
			"app_name":   "Chrome",
			"denylisted": false,
		},
	})
	_ = recvEvent()
	hub.mu.RLock()
	sess := hub.session
	hub.mu.RUnlock()
	sess.Funnel().SetGoal(1, "fill out the checkout form and submit the order", false)
	sendJSON(map[string]any{
		"type":     "os_reactive_event",
		"source":   "os:user_idle",
		"kind":     "opportunity",
		"priority": 40,
		"payload": map[string]any{
			"user_active":      false,
			"composer_focused": false,
			"secure_input":     false,
			"screen_locked":    false,
			"idle_ms":          1600,
		},
	})
	_ = recvEvent()

	// Confirm all three high-signal transitions were audited in SQLite.
	wantTransitions := map[string]bool{
		"denylisted_pause": false,
		"obstacle_banner":  false,
		"user_idle_flush":  false,
	}
	items, err := st.ListAudit(50, 0)
	if err != nil {
		t.Fatalf("ListAudit: %v", err)
	}
	for _, it := range items {
		if it.Kind == "os_reactive_event" {
			if tr, _ := it.Detail["transition"].(string); tr != "" {
				if _, tracked := wantTransitions[tr]; tracked {
					wantTransitions[tr] = true
				}
			}
		}
	}
	for tr, seen := range wantTransitions {
		if !seen {
			t.Fatalf("expected os_reactive_event audit transition %q in %+v", tr, items)
		}
	}

	// Concurrent race safety stress on handleOSReactiveEvent + AX snapshot.
	var wg sync.WaitGroup
	for g := 0; g < 6; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				hub.handleOSReactiveEvent(map[string]any{
					"type":   "os_reactive_event",
					"source": "os:workspace",
					"payload": map[string]any{
						"app_name":   "Chrome",
						"denylisted": (i+id)%2 == 0,
					},
				})
				_ = hub.LatestAXControlsSummary()
			}
		}(g)
	}
	wg.Wait()
}

func TestSpeculativeLocalSTTRejectsUnsafeAndDestructiveActions(t *testing.T) {
	t.Parallel()
	_, ts, st, _ := newTestServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	hostID := "host-spec-safe-1"
	secret := "secret-spec-safe-key"
	if _, err := st.SavePairedHost(hostID, "SafeSpecMac", "macos", secret); err != nil {
		t.Fatalf("SavePairedHost: %v", err)
	}
	hostWS, err := dialAndAuth(t, ctx, wsURL(ts.URL, "/host"), hostID, secret)
	if err != nil {
		t.Fatalf("dialAndAuth: %v", err)
	}
	defer func() { _ = hostWS.CloseNow() }()

	var (
		cmdMu    sync.Mutex
		hostCmds []map[string]any
	)
	go func() {
		for {
			mt, raw, rerr := hostWS.Read(ctx)
			if rerr != nil {
				return
			}
			if mt != websocket.MessageText {
				continue
			}
			var msg map[string]any
			if json.Unmarshal(raw, &msg) != nil {
				continue
			}
			if msg["type"] == "action" {
				if cmd, ok := msg["command"].(map[string]any); ok {
					cmdMu.Lock()
					hostCmds = append(hostCmds, cmd)
					cmdMu.Unlock()
					id, _ := cmd["id"].(string)
					ack, _ := json.Marshal(map[string]any{
						"type":       "action_ack",
						"action_id":  id,
						"ok":         true,
						"latency_ms": 0.5,
					})
					_ = hostWS.Write(ctx, websocket.MessageText, ack)
				}
			}
		}
	}()

	// Destructive or non-reversible commands MUST NEVER execute from speculative partial STT.
	for _, blocked := range []string{"close tab", "quit", "reload", "new tab", "undo", "take a screenshot", "label partial text"} {
		raw, _ := json.Marshal(map[string]any{
			"type": "speculative_voice_text",
			"text": blocked,
		})
		if err := hostWS.Write(ctx, websocket.MessageText, raw); err != nil {
			t.Fatalf("write %q: %v", blocked, err)
		}
	}
	time.Sleep(80 * time.Millisecond)
	cmdMu.Lock()
	if len(hostCmds) != 0 {
		cmdMu.Unlock()
		t.Fatalf("expected 0 host cmds for unsafe speculative commands, got %d: %+v", len(hostCmds), hostCmds)
	}
	cmdMu.Unlock()

	// Safe reversible command ("scroll down") executes immediately.
	okRaw, _ := json.Marshal(map[string]any{
		"type": "speculative_voice_text",
		"text": "scroll down",
	})
	if err := hostWS.Write(ctx, websocket.MessageText, okRaw); err != nil {
		t.Fatalf("write scroll down: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		cmdMu.Lock()
		n := len(hostCmds)
		cmdMu.Unlock()
		if n >= 1 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("expected safe reversible 'scroll down' to execute on speculative_voice_text")
}

func TestStatusIncludesVisionRingAndReactiveFunnel(t *testing.T) {
	t.Parallel()
	hub, ts, _, _ := newTestServer(t)

	getStatus := func() map[string]any {
		t.Helper()
		resp, err := http.Get(ts.URL + "/api/status")
		if err != nil {
			t.Fatalf("GET /api/status: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /api/status status=%d", resp.StatusCode)
		}
		var out map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatalf("decode /api/status: %v", err)
		}
		return out
	}

	// Before session starts: reactive_funnel_enabled is reported, vision_ring omitted.
	before := getStatus()
	if enabled, ok := before["reactive_funnel_enabled"].(bool); !ok || !enabled {
		t.Fatalf(
			"expected reactive_funnel_enabled=true before session start, got %#v",
			before["reactive_funnel_enabled"],
		)
	}
	if _, exists := before["vision_ring"]; exists {
		t.Fatalf("expected vision_ring omitted when no session active, got %#v", before["vision_ring"])
	}

	// After session starts: vision_ring stats block is exposed with all expected fields.
	if err := hub.StartSession(context.Background(), true); err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	after := getStatus()
	if enabled, ok := after["reactive_funnel_enabled"].(bool); !ok || !enabled {
		t.Fatalf("expected reactive_funnel_enabled=true with active session, got %#v", after["reactive_funnel_enabled"])
	}
	ring, ok := after["vision_ring"].(map[string]any)
	if !ok {
		t.Fatalf("expected vision_ring object in /api/status, got %#v", after["vision_ring"])
	}
	for _, field := range []string{"slots", "active_slots", "dispatched", "stale_dropped", "decisions_joined"} {
		if _, exists := ring[field]; !exists {
			t.Fatalf("vision_ring missing required field %q: %+v", field, ring)
		}
	}
}

func TestVoiceRepliesWithinAssistantWindowAndShortRepliesNeverSuppressed(t *testing.T) {
	t.Parallel()
	st, err := store.Open(filepath.Join(t.TempDir(), "adk-computer-use.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	var (
		clockMu sync.Mutex
		now     = time.Unix(1_700_000_000, 0)
	)
	getNow := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	// Mock Decisions API that returns ambient_ignore(0.80) for every utterance.
	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(
			[]byte(
				`{"answers":{"chunk_status":{"choice":"ambient_ignore","probabilities":{"ambient_ignore":0.80}},"action_kind":{"choice":"escalate_helium","probabilities":{"escalate_helium":0.95}},"is_risky":{"probabilities":{"true":0.01}}}}`,
			),
		)
	}))
	t.Cleanup(decSrv.Close)

	router := fastpath.NewDecisionsRouter(fastpath.DecisionsRouterConfig{
		Endpoint:   decSrv.URL,
		APIKey:     "test-key",
		Timeout:    time.Second,
		HTTPClient: decSrv.Client(),
	})

	var capturedOnTranscript func(role, text string, final bool)
	sentCh := make(chan agent.LiveRequest, 16)
	hub, err := NewHub(HubConfig{
		Store:           st,
		Safety:          safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
		DecisionsRouter: router,
		Clock:           getNow,
		SessionFactory: func(ctx context.Context, cfg live.Config) (*live.Session, error) {
			capturedOnTranscript = cfg.OnTranscript
			cfg.LiveStarter = func(ctx context.Context, _ agent.Agent, _ agent.LiveRunConfig) (agent.LiveSession, iter.Seq2[*session.Event, error], error) {
				seq := func(yield func(*session.Event, error) bool) {
					<-ctx.Done()
				}
				return &noopLiveSession{sent: sentCh}, seq, nil
			}
			return live.Start(ctx, cfg)
		},
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })

	ts := httptest.NewServer(hub.Handler())
	t.Cleanup(ts.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	hostID := "host-reply-1"
	secret := "secret-reply-key"
	if _, err := st.SavePairedHost(hostID, "ReplyMac", "macos", secret); err != nil {
		t.Fatalf("SavePairedHost: %v", err)
	}
	hostWS, err := dialAndAuth(t, ctx, wsURL(ts.URL, "/host"), hostID, secret)
	if err != nil {
		t.Fatalf("dialAndAuth: %v", err)
	}
	defer func() { _ = hostWS.CloseNow() }()

	if err := hub.StartSession(context.Background(), false); err != nil {
		t.Fatalf("StartSession: %v", err)
	}

	hub.mu.RLock()
	sess := hub.session
	hub.mu.RUnlock()

	countAmbientAudits := func() int {
		items, _ := st.ListAudit(50, 0)
		n := 0
		for _, it := range items {
			if it.Kind == "ambient_ignored" {
				n++
			}
		}
		return n
	}

	// 1. Short confirmation "Yeah, go for it." is NEVER suppressed even without recent ComputerUse speech.
	_ = sess.SendUserText("format the document")
	hub.routeVoiceTranscript(sess, sess.TurnSeq(), "Yeah, go for it.")
	if n := countAmbientAudits(); n != 0 {
		t.Fatalf("expected 'Yeah, go for it.' NOT to be suppressed as ambient, got %d ambient_ignored audits", n)
	}

	// 2. Brief conversational replies within 12s of ComputerUse speaking are NEVER suppressed as ambient.
	capturedOnTranscript("computer_use", "Since formatting each line takes a few steps, I will start now.", true)
	advance(3 * time.Second)
	_ = sess.SendUserText("Do it please.")
	hub.routeVoiceTranscript(sess, sess.TurnSeq(), "Do it please.")
	_ = sess.SendUserText("Start with the second line instead")
	hub.routeVoiceTranscript(sess, sess.TurnSeq(), "Start with the second line instead")
	if n := countAmbientAudits(); n != 0 {
		t.Fatalf(
			"expected brief replies within 12s of ComputerUse speech NOT to be suppressed, got %d ambient_ignored audits",
			n,
		)
	}

	// 2b. Even WITHIN 12s of ComputerUse speaking, human-directed or long ambient chatter IS still suppressed!
	advance(2 * time.Second) // still 5s <= 12s since ComputerUse spoke
	_ = sess.SendUserText("Hey Jessica, did you already book the restaurant for dinner tonight?")
	hub.routeVoiceTranscript(
		sess,
		sess.TurnSeq(),
		"Hey Jessica, did you already book the restaurant for dinner tonight?",
	)
	if n := countAmbientAudits(); n != 1 {
		t.Fatalf(
			"expected 'Hey Jessica, did you already book the restaurant for dinner tonight?' within 12s to be suppressed as ambient, got %d ambient_ignored audits",
			n,
		)
	}
	_ = sess.SendUserText("Hey Bob, lunch?")
	hub.routeVoiceTranscript(sess, sess.TurnSeq(), "Hey Bob, lunch?")
	if n := countAmbientAudits(); n != 2 {
		t.Fatalf(
			"expected short human-addressed 'Hey Bob, lunch?' within 12s to be suppressed as ambient, got %d ambient_ignored audits",
			n,
		)
	}

	// 3. Past the 15s reply window, non-short-reply utterance IS suppressed.
	advance(16 * time.Second)
	_ = sess.SendUserText("Start with the second line instead")
	hub.routeVoiceTranscript(sess, sess.TurnSeq(), "Start with the second line instead")
	if n := countAmbientAudits(); n != 3 {
		t.Fatalf("expected non-short utterance past 15s window to be suppressed, got %d ambient_ignored audits", n)
	}

	// 4. StopSession resets lastComputerUseTranscriptAt so replyWindow does not leak across sessions.
	capturedOnTranscript("computer_use", "Done.", true)
	if !hub.withinAssistantReplyWindow() {
		t.Fatal("expected withinAssistantReplyWindow() == true immediately after ComputerUse spoke")
	}
	hub.StopSession("test_reset")
	if hub.withinAssistantReplyWindow() {
		t.Fatal("expected StopSession to reset lastComputerUseTranscriptAt")
	}
}

func TestUseFastHandsModeDefaultsAndOptOuts(t *testing.T) {
	t.Setenv("ADK_COMPUTER_USE_FAST_HANDS", "")
	t.Setenv("ADK_COMPUTER_USE_AGENT_MODE", "")

	st, err := store.Open(filepath.Join(t.TempDir(), "adk-computer-use.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	// Default Hub (no custom SessionFactory, voice_output=false) enables Fast Hands.
	hub, err := NewHub(HubConfig{
		Store:  st,
		Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })

	if !hub.UseFastHandsMode() {
		t.Fatal("expected UseFastHandsMode() == true by default when voice_output=false")
	}

	// Opt-out via ADK_COMPUTER_USE_FAST_HANDS=0.
	t.Setenv("ADK_COMPUTER_USE_FAST_HANDS", "0")
	if hub.UseFastHandsMode() {
		t.Fatal("expected UseFastHandsMode() == false when ADK_COMPUTER_USE_FAST_HANDS=0")
	}
	t.Setenv("ADK_COMPUTER_USE_FAST_HANDS", "")

	// Opt-out via ADK_COMPUTER_USE_AGENT_MODE=live.
	t.Setenv("ADK_COMPUTER_USE_AGENT_MODE", "live")
	if hub.UseFastHandsMode() {
		t.Fatal("expected UseFastHandsMode() == false when ADK_COMPUTER_USE_AGENT_MODE=live")
	}
	t.Setenv("ADK_COMPUTER_USE_AGENT_MODE", "")

	// Legacy voice_output setting no longer disables Fast Hands (spoken voice output removed).
	if _, err := st.UpdateSettings(map[string]any{"voice_output": true}); err != nil {
		t.Fatalf("UpdateSettings(voice_output=true): %v", err)
	}
	if !hub.UseFastHandsMode() {
		t.Fatal("expected UseFastHandsMode() == true regardless of legacy voice_output setting")
	}
	if _, err := st.UpdateSettings(map[string]any{"voice_output": false}); err != nil {
		t.Fatalf("UpdateSettings(voice_output=false): %v", err)
	}
	if !hub.UseFastHandsMode() {
		t.Fatal("expected UseFastHandsMode() == true after resetting voice_output")
	}

	// Custom SessionFactory (mock Live sessions in tests) disables Fast Hands.
	hubCustom, err := NewHub(HubConfig{
		Store:  st,
		Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
		SessionFactory: func(ctx context.Context, cfg live.Config) (*live.Session, error) {
			return live.Start(ctx, cfg)
		},
	})
	if err != nil {
		t.Fatalf("NewHub(custom): %v", err)
	}
	t.Cleanup(func() { _ = hubCustom.Close() })
	if hubCustom.UseFastHandsMode() {
		t.Fatal("expected UseFastHandsMode() == false when customSessionFactory is set")
	}
}

func TestDecisionsRouterDeepReasoningWiringInServer(t *testing.T) {
	t.Parallel()
	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"answers":{
			"quick_action":{"choice":"needs_full_agent","probabilities":{"needs_full_agent":0.99}},
			"is_point_only":{"probabilities":{"true":0.01}},
			"is_directed_at_assistant":{"probabilities":{"true":0.99}},
			"is_risky":{"probabilities":{"true":0.05}},
			"needs_deep_reasoning":{"probabilities":{"true":0.91}}
		}}`))
	}))
	t.Cleanup(decSrv.Close)

	router := fastpath.NewDecisionsRouter(fastpath.DecisionsRouterConfig{
		Endpoint:   decSrv.URL,
		APIKey:     "test-key",
		Timeout:    time.Second,
		HTTPClient: decSrv.Client(),
	})

	dec := router.Route(context.Background(), "make every phrase in the doc use a different font", "macos")
	if !dec.IsDirected || dec.Matched || !dec.NeedsDeepReasoning {
		t.Fatalf("expected directed non-fastpath deep reasoning decision, got %+v", dec)
	}
}

func TestVoiceNoiseHallucinationFilterPreservesMultilingualFastpaths(t *testing.T) {
	t.Parallel()
	// Direct helper checks.
	for _, noise := range []string{"हम्म", "यानी कि बुलडॉग।", "hmm", "uhh", "um"} {
		if !isVoiceNoiseHallucination(noise) {
			t.Fatalf("expected isVoiceNoiseHallucination(%q) == true", noise)
		}
	}
	for _, valid := range []string{"Yeah, go for it.", "scroll down", "はい", "네", "好的", "Scorri giù"} {
		if isVoiceNoiseHallucination(valid) {
			t.Fatalf("expected isVoiceNoiseHallucination(%q) == false", valid)
		}
	}

	// End-to-end routeVoiceTranscript check: multilingual fastpath runs BEFORE noise filter,
	// while Devanagari breath hallucinations are ignored without calling Decisions API.
	st, err := store.Open(filepath.Join(t.TempDir(), "adk-computer-use.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	var decisionsCalls atomic.Int32
	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if ctxStr, _ := body["context"].(string); !strings.EqualFold(strings.TrimSpace(ctxStr), "ok") && ctxStr != "" {
			decisionsCalls.Add(1)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(
			[]byte(
				`{"answers":{"quick_action":{"choice":"needs_full_agent","probabilities":{"needs_full_agent":0.99}},"is_point_only":{"probabilities":{"true":0.01}},"is_directed_at_assistant":{"probabilities":{"true":0.99}},"is_risky":{"probabilities":{"true":0.01}}}}`,
			),
		)
	}))
	t.Cleanup(decSrv.Close)

	router := fastpath.NewDecisionsRouter(fastpath.DecisionsRouterConfig{
		Endpoint:   decSrv.URL,
		APIKey:     "test-key",
		Timeout:    time.Second,
		HTTPClient: decSrv.Client(),
	})

	sentCh := make(chan agent.LiveRequest, 16)
	hub, err := NewHub(HubConfig{
		Store:           st,
		Safety:          safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
		DecisionsRouter: router,
		SessionFactory: func(ctx context.Context, cfg live.Config) (*live.Session, error) {
			cfg.LiveStarter = func(ctx context.Context, _ agent.Agent, _ agent.LiveRunConfig) (agent.LiveSession, iter.Seq2[*session.Event, error], error) {
				seq := func(yield func(*session.Event, error) bool) {
					<-ctx.Done()
				}
				return &noopLiveSession{sent: sentCh}, seq, nil
			}
			return live.Start(ctx, cfg)
		},
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })

	ts := httptest.NewServer(hub.Handler())
	t.Cleanup(ts.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	hostID := "host-noise-1"
	secret := "secret-noise-key"
	if _, err := st.SavePairedHost(hostID, "NoiseMac", "macos", secret); err != nil {
		t.Fatalf("SavePairedHost: %v", err)
	}
	hostWS, err := dialAndAuth(t, ctx, wsURL(ts.URL, "/host"), hostID, secret)
	if err != nil {
		t.Fatalf("dialAndAuth: %v", err)
	}
	defer func() { _ = hostWS.CloseNow() }()

	var (
		cmdMu    sync.Mutex
		hostCmds []map[string]any
	)
	go func() {
		for {
			mt, raw, rerr := hostWS.Read(ctx)
			if rerr != nil {
				return
			}
			if mt != websocket.MessageText {
				continue
			}
			var msg map[string]any
			if json.Unmarshal(raw, &msg) != nil {
				continue
			}
			if msg["type"] == "action" {
				if cmd, ok := msg["command"].(map[string]any); ok {
					cmdMu.Lock()
					hostCmds = append(hostCmds, cmd)
					seq := len(hostCmds)
					cmdMu.Unlock()
					id, _ := cmd["id"].(string)
					ack, _ := json.Marshal(map[string]any{
						"type":       "action_ack",
						"action_id":  id,
						"ok":         true,
						"post_phash": fmt.Sprintf("f-%d", seq),
					})
					_ = hostWS.Write(ctx, websocket.MessageText, ack)
				}
			}
		}
	}()

	if err := hub.StartSession(context.Background(), false); err != nil {
		t.Fatalf("StartSession: %v", err)
	}

	hub.mu.RLock()
	sess := hub.session
	hub.mu.RUnlock()

	// 1. Breath/noise hallucinations are suppressed locally with 0 Decisions API calls and 0 actions.
	_ = sess.SendUserText("हम्म")
	hub.routeVoiceTranscript(sess, sess.TurnSeq(), "हम्म")
	_ = sess.SendUserText("यानी कि बुलडॉग।")
	hub.routeVoiceTranscript(sess, sess.TurnSeq(), "यानी कि बुलडॉग।")
	if got := decisionsCalls.Load(); got != 0 {
		t.Fatalf("expected 0 Decisions API calls for breath hallucinations, got %d", got)
	}

	// 2. Valid multilingual fastpaths ("向下滚动", "下にスクロール", "아래로 스크롤") still execute cleanly!
	for i, phrase := range []string{"向下滚动", "下にスクロール", "아래로 스크롤"} {
		hub.applyDesktopMeta(map[string]any{"type": "frame_meta", "frame_id": float64(i + 1)})
		_ = sess.SendUserText(phrase)
		hub.routeVoiceTranscript(sess, sess.TurnSeq(), phrase)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		cmdMu.Lock()
		n := len(hostCmds)
		cmdMu.Unlock()
		if n >= 3 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cmdMu.Lock()
	if len(hostCmds) < 3 {
		cmdMu.Unlock()
		t.Fatalf("expected all 3 multilingual fastpaths to execute, got %d host cmds", len(hostCmds))
	}
	cmdMu.Unlock()
}

func TestPointControlFastpathNumberedAXRefsCursorDeixisComposerPreConnectAndDryRun(t *testing.T) {
	t.Parallel()
	st, err := store.Open(filepath.Join(t.TempDir(), "adk-computer-use.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	var (
		capturedRefLookup     func(ref int) (int, int, string, bool)
		capturedCursorContext func() string
		sessionStarts         atomic.Int32
	)
	sentCh := make(chan agent.LiveRequest, 8)
	hub, err := NewHub(HubConfig{
		Store:  st,
		Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
		SessionFactory: func(ctx context.Context, cfg live.Config) (*live.Session, error) {
			sessionStarts.Add(1)
			capturedRefLookup = cfg.AXRefLookup
			capturedCursorContext = cfg.CursorContextProvider
			cfg.LiveStarter = func(ctx context.Context, _ agent.Agent, _ agent.LiveRunConfig) (agent.LiveSession, iter.Seq2[*session.Event, error], error) {
				seq := func(yield func(*session.Event, error) bool) {
					<-ctx.Done()
				}
				return &noopLiveSession{sent: sentCh}, seq, nil
			}
			return live.Start(ctx, cfg)
		},
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })

	ts := httptest.NewServer(hub.Handler())
	t.Cleanup(ts.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	hostID := "host-comp-1"
	secret := "secret-comp-key"
	if _, err := st.SavePairedHost(hostID, "CompMac", "macos", secret); err != nil {
		t.Fatalf("SavePairedHost: %v", err)
	}
	hostWS, err := dialAndAuth(t, ctx, wsURL(ts.URL, "/host"), hostID, secret)
	if err != nil {
		t.Fatalf("dialAndAuth: %v", err)
	}
	defer func() { _ = hostWS.CloseNow() }()

	// 1. composer_focus pre-connects a text-only Live session while idle.
	cfRaw, _ := json.Marshal(map[string]any{"type": "composer_focus"})
	if err := hostWS.Write(ctx, websocket.MessageText, cfRaw); err != nil {
		t.Fatalf("write composer_focus: %v", err)
	}
	var sess *live.Session
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		hub.mu.RLock()
		sess = hub.session
		hub.mu.RUnlock()
		if sess != nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if sess == nil || sessionStarts.Load() != 1 {
		t.Fatalf(
			"expected composer_focus to pre-start 1 Live session, got sess=%v starts=%d",
			sess != nil,
			sessionStarts.Load(),
		)
	}
	if capturedRefLookup == nil || capturedCursorContext == nil {
		t.Fatal("expected StartSession to wire AXRefLookup and CursorContextProvider into live.Config")
	}

	// 2. Numbered #N AX snapshot + cursor deixis context.
	snapRaw, _ := json.Marshal(map[string]any{
		"type":         "ax_controls_snapshot",
		"app":          "Chrome",
		"cursor_x":     412,
		"cursor_y":     290,
		"cursor_role":  "AXButton",
		"cursor_label": "Save",
		"controls": []map[string]any{
			{"id": 1, "role": "AXButton", "label": "Mute", "x": 412, "y": 920, "w": 44, "h": 30},
			{"id": 2, "role": "AXButton", "label": "Skip Ad", "x": 782, "y": 610, "w": 84, "h": 34},
			{"id": 3, "role": "AXButton", "label": "Delete Row 1", "x": 900, "y": 200, "w": 50, "h": 24},
			{"id": 4, "role": "AXButton", "label": "Delete Row 2", "x": 900, "y": 260, "w": 50, "h": 24},
		},
	})
	if err := hostWS.Write(ctx, websocket.MessageText, snapRaw); err != nil {
		t.Fatalf("write ax_controls_snapshot: %v", err)
	}
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if capturedCursorContext() != "" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got, want := capturedCursorContext(), `Cursor at (412, 290) over [Button "Save"]`; got != want {
		t.Fatalf("CursorContextProvider() = %q, want %q", got, want)
	}
	x, y, lbl, ok := capturedRefLookup(2)
	if !ok || x != 782 || y != 610 || lbl != "Skip Ad" {
		t.Fatalf("AXRefLookup(2) = (%d,%d,%q,%v), want (782,610,\"Skip Ad\",true)", x, y, lbl, ok)
	}
	if _, _, _, ok := capturedRefLookup(99); ok {
		t.Fatal("expected AXRefLookup(99) == false")
	}

	// 3. Zero-LLM "point to the mute button" draws a circle annotation in <5ms!
	_ = sess.SendUserText("Hey ComputerUse, point to the mute button please")
	hub.routeVoiceTranscript(sess, sess.TurnSeq(), "Hey ComputerUse, point to the mute button please")
	snap := hub.overlays.Snapshot()
	if len(snap.Annotations) != 1 || snap.Annotations[0].X != 412 || snap.Annotations[0].Y != 920 ||
		snap.Annotations[0].Label != "Mute" {
		t.Fatalf("expected zero-LLM circle overlay at Mute (412,920), got %+v", snap.Annotations)
	}

	// Ambiguous target ("point to Delete" matches 2 controls) must fall through without drawing!
	hub.overlays.Clear(nil, false)
	if _, _, matched := hub.matchTier0("point to Delete"); matched {
		t.Fatal("expected ambiguous 'point to Delete' (2 AX matches) to fall through cleanly")
	}
	if _, _, matched := hub.matchTier0("point to NonExistent"); matched {
		t.Fatal("expected unmatched 'point to NonExistent' to fall through cleanly")
	}

	// 4. PATCH /api/settings toggles DryRun on actions.Executor live.
	patchSettings := func(dryRun bool) {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"dry_run": dryRun})
		req, _ := http.NewRequest(http.MethodPatch, ts.URL+"/api/settings", strings.NewReader(string(body)))
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("PATCH /api/settings: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("PATCH /api/settings status=%d", resp.StatusCode)
		}
	}
	if hub.executor.IsDryRun() {
		t.Fatal("expected DryRun false by default")
	}
	patchSettings(true)
	if !hub.executor.IsDryRun() {
		t.Fatal("expected DryRun true after PATCH /api/settings")
	}
	patchSettings(false)
	if hub.executor.IsDryRun() {
		t.Fatal("expected DryRun false after toggling back")
	}
}

func TestCentralizedSessionContextWiringAndStatus(t *testing.T) {
	t.Parallel()
	st, err := store.Open(filepath.Join(t.TempDir(), "adk-computer-use.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	var capturedCtx *live.SessionContext
	sentCh := make(chan agent.LiveRequest, 8)
	hub, err := NewHub(HubConfig{
		Store:  st,
		Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
		SessionFactory: func(ctx context.Context, cfg live.Config) (*live.Session, error) {
			capturedCtx = cfg.SessionContext
			cfg.LiveStarter = func(ctx context.Context, _ agent.Agent, _ agent.LiveRunConfig) (agent.LiveSession, iter.Seq2[*session.Event, error], error) {
				seq := func(yield func(*session.Event, error) bool) {
					<-ctx.Done()
				}
				return &noopLiveSession{sent: sentCh}, seq, nil
			}
			return live.Start(ctx, cfg)
		},
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })

	ts := httptest.NewServer(hub.Handler())
	t.Cleanup(ts.Close)

	if hub.SessionContext() == nil {
		t.Fatal("expected Hub.SessionContext() to be initialized")
	}
	if err := hub.StartSession(context.Background(), true); err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	if capturedCtx != hub.SessionContext() {
		t.Fatal("expected StartSession live.Config.SessionContext to share the exact Hub SessionContext pointer")
	}

	// 1. AX controls + cursor snapshot flows into SessionContext.
	hub.handleAXControlsSnapshot(map[string]any{
		"type":         "ax_controls_snapshot",
		"app":          "Chrome",
		"cursor_x":     412,
		"cursor_y":     290,
		"cursor_role":  "AXButton",
		"cursor_label": "Save",
		"controls": []any{
			map[string]any{"id": float64(1), "role": "AXButton", "label": "Mute", "x": float64(412), "y": float64(920)},
		},
	})

	// 2. OS reactive events flow into SessionContext.
	hub.handleOSReactiveEvent(map[string]any{
		"type":   "os_reactive_event",
		"source": "os:workspace",
		"payload": map[string]any{
			"app_name":   "Chrome",
			"bundle_id":  "com.google.Chrome",
			"url_host":   "docs.google.com",
			"denylisted": false,
		},
	})
	hub.handleOSReactiveEvent(map[string]any{
		"type":   "os_reactive_event",
		"source": "os:user_idle",
		"payload": map[string]any{
			"user_active":      true,
			"composer_focused": true,
		},
	})
	hub.handleOSReactiveEvent(map[string]any{
		"type":   "os_reactive_event",
		"source": "os:notification_banner",
		"payload": map[string]any{
			"x": float64(720), "y": float64(10), "w": float64(260), "h": float64(90),
		},
	})

	// 3. Tier-0 fastpath execution records action in SessionContext.
	hub.emitFastpathTelemetry(
		fastpath.Result{Kind: fastpath.KindOverlayClear, Label: "clear overlays"},
		"clear overlays",
		true,
		"ok",
		time.Now(),
		nil,
	)

	snap := hub.SessionContext().Snapshot()
	if snap.ActiveApp != "Chrome" || snap.URLHost != "docs.google.com" || snap.Denylisted {
		t.Fatalf("unexpected workspace in SessionContext: %+v", snap)
	}
	if !snap.UserActive || !snap.ComposerFocused {
		t.Fatalf("expected user activity in SessionContext, got %+v", snap)
	}
	if snap.BannerRect == "" {
		t.Fatalf("expected BannerRect populated in SessionContext, got %+v", snap)
	}
	if !strings.Contains(snap.AXControlsSummary, `[#1 Button "Mute" (412,920)]`) ||
		!strings.Contains(snap.CursorSummary, `Cursor at (412, 290)`) {
		t.Fatalf(
			"expected AX + cursor summary in SessionContext, got ax=%q cursor=%q",
			snap.AXControlsSummary,
			snap.CursorSummary,
		)
	}
	if len(snap.Actions) == 0 || snap.Actions[len(snap.Actions)-1].Source != "fastpath" {
		t.Fatalf("expected fastpath action in SessionContext, got %+v", snap.Actions)
	}

	// 4. /api/status exposes session_context snapshot cleanly.
	resp, err := http.Get(ts.URL + "/api/status")
	if err != nil {
		t.Fatalf("GET /api/status: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	var statusBody map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&statusBody); err != nil {
		t.Fatalf("decode /api/status: %v", err)
	}
	scMap, ok := statusBody["session_context"].(map[string]any)
	if !ok || scMap["active_app"] != "Chrome" || scMap["url_host"] != "docs.google.com" {
		t.Fatalf(
			"expected session_context in /api/status with Chrome/docs.google.com, got %#v",
			statusBody["session_context"],
		)
	}

	// 5. Denylisted workspace atomically wipes AX controls and cursor in SessionContext.
	hub.handleOSReactiveEvent(map[string]any{
		"type":   "os_reactive_event",
		"source": "os:workspace",
		"payload": map[string]any{
			"app_name":   "1Password",
			"denylisted": true,
		},
	})
	snapDeny := hub.SessionContext().Snapshot()
	if !snapDeny.Denylisted || snapDeny.AXControlsSummary != "" || snapDeny.CursorSummary != "" {
		t.Fatalf("expected denylisted workspace to wipe AX & cursor in SessionContext, got %+v", snapDeny)
	}

	// 6. StopAll resets session state cleanly while preserving host-level Denylisted privacy state.
	hub.StopAll("test_reset")
	snapAfter := hub.SessionContext().Snapshot()
	if len(snapAfter.Actions) != 0 || snapAfter.ActiveApp != "" || !snapAfter.Denylisted {
		t.Fatalf("expected StopAll to reset SessionContext while preserving Denylisted, got %+v", snapAfter)
	}
}

var patternJPEGCache sync.Map // map[[3]int][]byte

func makePatternJPEG(t *testing.T, w, h, seed int) []byte {
	t.Helper()
	key := [3]int{w, h, seed}
	if cached, ok := patternJPEGCache.Load(key); ok {
		return bytes.Clone(cached.([]byte))
	}
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			var v uint8
			switch seed % 3 {
			case 0:
				if x < w/2 {
					v = 240
				} else {
					v = 20
				}
			case 1:
				if y < h/2 {
					v = 230
				} else {
					v = 30
				}
			default:
				if ((x/32)+(y/32))%2 == 0 {
					v = 250
				} else {
					v = 10
				}
			}
			img.SetRGBA(x, y, color.RGBA{R: v, G: uint8((int(v) + seed*70) % 256), B: 255 - v, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 75}); err != nil {
		t.Fatalf("jpeg.Encode: %v", err)
	}
	encoded := buf.Bytes()
	patternJPEGCache.Store(key, encoded)
	return bytes.Clone(encoded)
}

func TestHubSessionRecorderLifecycleAndPrivacyPause(t *testing.T) {
	// 1. Default Hub (RecordingsDir == "") MUST keep recording strictly OFF.
	stOff, err := store.Open(filepath.Join(t.TempDir(), "off.db"))
	if err != nil {
		t.Fatalf("store.Open(off): %v", err)
	}
	t.Cleanup(func() { _ = stOff.Close() })
	hubOff, err := NewHub(HubConfig{
		Store:  stOff,
		Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
	})
	if err != nil {
		t.Fatalf("NewHub(off): %v", err)
	}
	t.Cleanup(func() { _ = hubOff.Close() })
	hubOff.handleHostAudioBinary(append([]byte{protocol.FrameAudioPCM}, make([]byte, 3200)...))
	if hubOff.activeRecorder() != nil {
		t.Fatal("expected recorder to remain nil when RecordingsDir is empty")
	}

	// 2. Hub with RecordingsDir enabled records mic.wav, frames/, events.jsonl, replay.html,
	// exposes recording_dir in /api/status, and pauses frame capture on denylisted/locked state.
	st, err := store.Open(filepath.Join(t.TempDir(), "rec.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	var (
		clockMu sync.Mutex
		now     = time.Date(2026, 12, 16, 1, 35, 0, 0, time.UTC)
	)
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}
	clockFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}

	recBase := filepath.Join(t.TempDir(), "recordings")
	hub, err := NewHub(HubConfig{
		Store:         st,
		Safety:        safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
		RecordingsDir: recBase,
		Clock:         clockFn,
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })

	ts := httptest.NewServer(hub.Handler())
	t.Cleanup(ts.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	hostID := "host-rec-1"
	secret := "secret-rec-key"
	if _, err := st.SavePairedHost(hostID, "RecMac", "macos", secret); err != nil {
		t.Fatalf("SavePairedHost: %v", err)
	}
	hostWS, err := dialAndAuth(t, ctx, wsURL(ts.URL, "/host"), hostID, secret)
	if err != nil {
		t.Fatalf("dialAndAuth(/host): %v", err)
	}
	defer func() { _ = hostWS.CloseNow() }()

	framesWS, err := dialAndAuth(t, ctx, wsURL(ts.URL, "/frames"), hostID, secret)
	if err != nil {
		t.Fatalf("dialAndAuth(/frames): %v", err)
	}
	defer func() { _ = framesWS.CloseNow() }()

	// Send 16 kHz PCM audio chunk over /host -> starts recorder non-blockingly.
	audioPkt := make([]byte, 1+3200)
	audioPkt[0] = protocol.FrameAudioPCM
	for i := 1; i+1 < len(audioPkt); i += 2 {
		audioPkt[i] = 0x34
		audioPkt[i+1] = 0x12
	}
	if err := hostWS.Write(ctx, websocket.MessageBinary, audioPkt); err != nil {
		t.Fatalf("write audio: %v", err)
	}

	var recordingDir string
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := http.Get(ts.URL + "/api/status")
		if err == nil {
			var body map[string]any
			_ = json.NewDecoder(resp.Body).Decode(&body)
			_ = resp.Body.Close()
			if dir, _ := body["recording_dir"].(string); dir != "" {
				recordingDir = dir
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	if recordingDir == "" || !strings.HasPrefix(recordingDir, recBase) {
		t.Fatalf("expected active recording_dir under %q in /api/status, got %q", recBase, recordingDir)
	}

	sendFrame := func(fid uint32, seed int) {
		jpg := makePatternJPEG(t, 640, 400, seed)
		pkt, err := protocol.EncodeBinaryVideoFrame(fid, 640, 400, jpg)
		if err != nil {
			t.Fatalf("EncodeBinaryVideoFrame: %v", err)
		}
		if err := framesWS.Write(ctx, websocket.MessageBinary, pkt); err != nil {
			t.Fatalf("write frame %d: %v", fid, err)
		}
		waitDeadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(waitDeadline) {
			if latest := hub.mailbox.Latest(); latest != nil && latest.FrameID >= int64(fid) {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
	}

	// Frame 1: normal workspace -> recorded.
	sendFrame(1, 0)

	// Enter denylisted workspace (password vault) -> privacy paused!
	advance(600 * time.Millisecond)
	hub.handleOSReactiveEvent(map[string]any{
		"type":   "os_reactive_event",
		"source": "os:workspace",
		"payload": map[string]any{
			"app_name":   "1Password",
			"denylisted": true,
		},
	})
	if rec := hub.activeRecorder(); rec == nil || !rec.IsPrivacyPaused() {
		t.Fatal("expected recorder privacy paused on denylisted workspace")
	}

	// Frame 2 while denylisted -> MUST be skipped!
	sendFrame(2, 1)

	// Screen lock keeps pause active even after leaving denylisted workspace.
	hub.handleOSReactiveEvent(map[string]any{
		"type":   "os_reactive_event",
		"source": "os:user_idle",
		"payload": map[string]any{
			"screen_locked": true,
			"secure_input":  false,
		},
	})
	hub.handleOSReactiveEvent(map[string]any{
		"type":   "os_reactive_event",
		"source": "os:workspace",
		"payload": map[string]any{
			"app_name":   "Chrome",
			"denylisted": false,
		},
	})
	if rec := hub.activeRecorder(); rec == nil || !rec.IsPrivacyPaused() {
		t.Fatal("expected recorder to remain privacy paused while screen_locked=true")
	}

	// Unlock screen -> resumes frame capture.
	hub.handleOSReactiveEvent(map[string]any{
		"type":   "os_reactive_event",
		"source": "os:user_idle",
		"payload": map[string]any{
			"screen_locked": false,
			"secure_input":  false,
		},
	})
	if rec := hub.activeRecorder(); rec == nil || rec.IsPrivacyPaused() {
		t.Fatal("expected recorder privacy pause cleared after unlock and non-denylisted workspace")
	}

	// Frame 3 after resuming -> recorded.
	advance(600 * time.Millisecond)
	sendFrame(3, 2)
	// Wait for the /frames WS loop to persist Frame 3 into the recorder before StopAll.
	waitDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(waitDeadline) {
		if entries, err := os.ReadDir(filepath.Join(recordingDir, "frames")); err == nil && len(entries) >= 2 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Emit transcript & fastpath events so events.jsonl captures them.
	hub.broadcastAll(map[string]any{
		"type":  "transcript",
		"role":  "user",
		"text":  "scroll down",
		"final": true,
	})
	hub.emitFastpathTelemetry(
		fastpath.Result{Kind: fastpath.KindOverlayClear, Label: "clear overlays"},
		"clear overlays",
		true,
		"ok",
		clockFn(),
		nil,
	)

	// StopAll cleanly closes & finalizes the session recording.
	hub.StopAll("test_recorder_done")
	if hub.activeRecorder() != nil {
		t.Fatal("expected activeRecorder() == nil after StopAll")
	}

	// Verify /api/status no longer exposes recording_dir.
	respAfter, err := http.Get(ts.URL + "/api/status")
	if err != nil {
		t.Fatalf("GET /api/status after StopAll: %v", err)
	}
	var statusAfter map[string]any
	_ = json.NewDecoder(respAfter.Body).Decode(&statusAfter)
	_ = respAfter.Body.Close()
	if _, exists := statusAfter["recording_dir"]; exists {
		t.Fatalf("expected recording_dir omitted after StopAll, got %#v", statusAfter["recording_dir"])
	}

	// Verify mic.wav (RIFF/WAVE + non-empty downsampled 8kHz payload).
	wavBytes, err := os.ReadFile(filepath.Join(recordingDir, "mic.wav"))
	if err != nil {
		t.Fatalf("read mic.wav: %v", err)
	}
	if len(wavBytes) <= 44 || string(wavBytes[0:4]) != "RIFF" || string(wavBytes[8:12]) != "WAVE" {
		t.Fatalf("invalid mic.wav header/size: len=%d", len(wavBytes))
	}

	// Verify frames/ contains exactly 2 JPEGs (Frame 1 and Frame 3; Frame 2 skipped during privacy pause).
	frameEntries, err := os.ReadDir(filepath.Join(recordingDir, "frames"))
	if err != nil {
		t.Fatalf("readdir frames/: %v", err)
	}
	if len(frameEntries) != 2 {
		t.Fatalf(
			"expected exactly 2 frames recorded (Frame 2 skipped during denylist privacy pause), got %d",
			len(frameEntries),
		)
	}

	// Verify events.jsonl contains os_reactive_event, transcript, and fastpath.
	evRaw, err := os.ReadFile(filepath.Join(recordingDir, "events.jsonl"))
	if err != nil {
		t.Fatalf("read events.jsonl: %v", err)
	}
	evText := string(evRaw)
	for _, want := range []string{`"os_reactive_event"`, `"transcript"`, `"fastpath"`} {
		if !strings.Contains(evText, want) {
			t.Fatalf("expected %s in events.jsonl, got:\n%s", want, evText)
		}
	}

	// Verify replay.html exists and uses zero innerHTML.
	replayRaw, err := os.ReadFile(filepath.Join(recordingDir, "replay.html"))
	if err != nil {
		t.Fatalf("read replay.html: %v", err)
	}
	if len(replayRaw) == 0 || strings.Contains(string(replayRaw), "innerHTML") {
		t.Fatalf("replay.html missing or unsafe innerHTML present (len=%d)", len(replayRaw))
	}
}

func TestTypedUserTextRoutesToFastHandsMode(t *testing.T) {
	t.Parallel()
	st, err := store.Open(filepath.Join(t.TempDir(), "typed-fh.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	// The router finds no shortcut, and the check on the words wants a click on the only control.
	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		if qs, ok := body["questions"].(map[string]any); ok {
			if _, words := qs["action_kind"]; words {
				_, _ = w.Write([]byte(`{"answers":{
					"chunk_status":{"choice":"act_now","probabilities":{"act_now":0.97}},
					"action_kind":{"choice":"click_item","probabilities":{"click_item":0.97}},
					"target_item":{"choice":"00","probabilities":{"00":0.98}},
					"is_risky":{"noul":0.01},"one_clear":{"noul":0.95},"must_record":{"noul":0.05},
					"needs_deep_reasoning":{"noul":0.05},"needs_verbal_answer":{"noul":0.02}
				}}`))
				return
			}
			if _, isRouter := qs["quick_action"]; isRouter {
				_, _ = w.Write([]byte(`{"answers":{
					"quick_action":{"choice":"needs_full_agent","probabilities":{"needs_full_agent":0.99}},
					"is_point_only":{"probabilities":{"true":0.01}},
					"is_directed_at_assistant":{"probabilities":{"true":0.99}},
					"is_risky":{"probabilities":{"true":0.01}},
					"needs_deep_reasoning":{"probabilities":{"true":0.05}}
				}}`))
				return
			}
		}
		_, _ = w.Write([]byte(`{"answers":{"target":{"choice":"1","probabilities":{"1":0.98}}}}`))
	}))
	t.Cleanup(decSrv.Close)

	router := fastpath.NewDecisionsRouter(fastpath.DecisionsRouterConfig{
		Endpoint:   decSrv.URL,
		APIKey:     "test-key",
		Timeout:    time.Second,
		HTTPClient: decSrv.Client(),
	})

	// No custom SessionFactory -> UseFastHandsMode() == true (default production mode).
	hub, err := NewHub(HubConfig{
		Store:             st,
		Safety:            safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
		DecisionsRouter:   router,
		AgentModeOverride: optStr(""),
		FastHandsOverride: optStr(""),
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })
	if !hub.UseFastHandsMode() {
		t.Fatal("expected UseFastHandsMode() == true")
	}

	ts := httptest.NewServer(hub.Handler())
	t.Cleanup(ts.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	hostID := "host-typed-fh-1"
	secret := "secret-typed-fh"
	if _, err := st.SavePairedHost(hostID, "TypedMac", "macos", secret); err != nil {
		t.Fatalf("SavePairedHost: %v", err)
	}
	hostWS, err := dialAndAuth(t, ctx, wsURL(ts.URL, "/host"), hostID, secret)
	if err != nil {
		t.Fatalf("dialAndAuth: %v", err)
	}
	defer func() { _ = hostWS.CloseNow() }()

	// Seed a fresh frame and AX control so Fast Hands clicks it.
	jpg := makePatternJPEG(t, 640, 400, 0)
	_, _ = hub.mailbox.Update(1, 640, 400, jpg)
	hub.applyDesktopMeta(map[string]any{
		"frame_id": float64(1),
		"width":    float64(1280),
		"height":   float64(800),
		"app_name": "Chrome",
	})
	hub.handleAXControlsSnapshot(map[string]any{
		"app_name": "Chrome",
		"controls": []any{
			map[string]any{
				"role": "Button", "label": "Submit",
				"x": float64(420), "y": float64(610), "w": float64(120), "h": float64(36),
			},
		},
	})

	// Attach a mock Live session with FastHandsMode=true (muted mic scenario) to verify
	// typed user_text goes to Fast Hands and NEVER forwards into muted-tool Live.
	liveSent := make(chan agent.LiveRequest, 8)
	sess, err := live.Start(ctx, live.Config{
		Mailbox:       hub.mailbox,
		Executor:      hub.executor,
		Overlays:      hub.overlays,
		FastHandsMode: true,
		FunnelConfig:  &live.FunnelConfig{},
		Settings:      func() protocol.Settings { return protocol.DefaultSettings() },
		LiveStarter: func(sctx context.Context, _ agent.Agent, _ agent.LiveRunConfig) (agent.LiveSession, iter.Seq2[*session.Event, error], error) {
			seq := func(yield func(*session.Event, error) bool) { <-sctx.Done() }
			return &noopLiveSession{sent: liveSent}, seq, nil
		},
	})
	if err != nil {
		t.Fatalf("live.Start: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	hub.mu.Lock()
	hub.session = sess
	hub.mu.Unlock()

	actionCh := make(chan map[string]any, 4)
	go func() {
		for {
			mt, raw, rerr := hostWS.Read(ctx)
			if rerr != nil {
				return
			}
			if mt != websocket.MessageText {
				continue
			}
			var msg map[string]any
			if json.Unmarshal(raw, &msg) != nil {
				continue
			}
			if msg["type"] == "action" {
				if cmd, ok := msg["command"].(map[string]any); ok {
					actionCh <- cmd
					id, _ := cmd["id"].(string)
					ack, _ := json.Marshal(map[string]any{
						"type":       "action_ack",
						"action_id":  id,
						"ok":         true,
						"post_phash": "post-typed-fh",
					})
					_ = hostWS.Write(ctx, websocket.MessageText, ack)
				}
			}
		}
	}()

	// Send typed composer text (no voice_stt source) while Live session is open & muted.
	typedMsg, _ := json.Marshal(map[string]any{
		"type": "user_text",
		"text": "Click the Submit button",
	})
	if err := hostWS.Write(ctx, websocket.MessageText, typedMsg); err != nil {
		t.Fatalf("write user_text: %v", err)
	}

	gotClick := false
	deadline := time.After(3 * time.Second)
	for !gotClick {
		select {
		case cmd := <-actionCh:
			if kind, _ := cmd["kind"].(string); kind == "click" {
				gotClick = true
			}
		case <-deadline:
			t.Fatal("timed out waiting for typed user_text to execute click via Fast Hands")
		}
	}

	// Confirm nothing was sent as user text to the tool-suppressed Live session.
	select {
	case req := <-liveSent:
		if req.Content != nil {
			t.Fatalf("expected typed user_text NOT to forward to muted-tool Live session, got %+v", req.Content)
		}
	case <-time.After(150 * time.Millisecond):
	}
}

func TestFriendlyHiccupBannerAndPreservesActiveGoal(t *testing.T) {
	t.Parallel()
	st, err := store.Open(filepath.Join(t.TempDir(), "hiccup.db"))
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

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	sess, err := live.Start(ctx, live.Config{
		Mailbox:       hub.mailbox,
		Executor:      hub.executor,
		Overlays:      hub.overlays,
		FastHandsMode: true,
		FunnelConfig:  &live.FunnelConfig{},
		Settings:      func() protocol.Settings { return protocol.DefaultSettings() },
		LiveStarter: func(sctx context.Context, _ agent.Agent, _ agent.LiveRunConfig) (agent.LiveSession, iter.Seq2[*session.Event, error], error) {
			seq := func(yield func(*session.Event, error) bool) { <-sctx.Done() }
			return &noopLiveSession{sent: make(chan agent.LiveRequest, 4)}, seq, nil
		},
	})
	if err != nil {
		t.Fatalf("live.Start: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	hub.mu.Lock()
	hub.session = sess
	hub.mu.Unlock()
	sess.Funnel().SetGoal(1, "Format every row of the poem with a different font", false)

	rawErr := fmt.Errorf(
		`Post "https://generativelanguage.googleapis.com/v1beta/models/gemini-helium:streamGenerateContent?alt=sse": %w`,
		context.DeadlineExceeded,
	)
	msg := hub.emitFriendlyHiccupNotice(rawErr, 4.0)
	if strings.Contains(msg, "http") || strings.Contains(msg, "streamGenerateContent") ||
		strings.Contains(msg, "deadline exceeded") {
		t.Fatalf("expected calm UX-friendly message without raw URL/error, got %q", msg)
	}

	snap := hub.overlays.Snapshot()
	if snap.Banner == nil || snap.Banner.Text != msg {
		t.Fatalf("expected 4s overlay banner with friendly message %q, got %+v", msg, snap.Banner)
	}

	// Must NOT overwrite an existing banner already shown by Planner.
	hub.overlays.ShowText("Existing runner toast", "#fef3c7", "rgba(30, 41, 59, 0.92)", 3.5)
	_ = hub.emitFriendlyHiccupNotice(rawErr, 4.0)
	if got := hub.overlays.Snapshot().Banner; got == nil || got.Text != "Existing runner toast" {
		t.Fatalf("expected existing overlay banner to be preserved, got %+v", got)
	}

	// Must NOT kill the Live session or clear the user's active goal.
	if hub.Session() == nil {
		t.Fatal("expected Live session to remain active after hiccup notice")
	}
	if !sess.Funnel().HasActiveGoal() {
		t.Fatal("expected active Funnel goal to remain preserved so 'continue' picks back up")
	}
}

func TestSoMNumbersAppNotesFrameMetaAndPreOpenHint(t *testing.T) {
	t.Parallel()
	st, err := store.Open(filepath.Join(t.TempDir(), "som.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	notesPath := filepath.Join(t.TempDir(), "app_notes.json")
	hub, err := NewHub(HubConfig{
		Store:               st,
		Safety:              safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
		AppNotesPath:        notesPath,
		PreOpenHintOverride: optStr("1"),
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })

	ts := httptest.NewServer(hub.Handler())
	t.Cleanup(ts.Close)

	// 1. /api/app-notes CRUD persists to notesPath and syncs into SessionContext.
	saveReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/app-notes",
		strings.NewReader(`{"bundle_id":"com.google.Chrome","note":"Use triple-click for lines"}`))
	saveReq.Header.Set("Content-Type", "application/json")
	saveResp, err := http.DefaultClient.Do(saveReq)
	if err != nil || saveResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/app-notes failed: err=%v resp=%v", err, saveResp)
	}
	_ = saveResp.Body.Close()
	if got := hub.SessionContext().AppNoteForBundle("com.google.Chrome"); got != "Use triple-click for lines" {
		t.Fatalf("expected synced app note in SessionContext, got %q", got)
	}

	getResp, err := http.Get(ts.URL + "/api/app-notes")
	if err != nil || getResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/app-notes failed: err=%v", err)
	}
	var notesBody struct {
		Notes map[string]string `json:"notes"`
	}
	_ = json.NewDecoder(getResp.Body).Decode(&notesBody)
	_ = getResp.Body.Close()
	if notesBody.Notes["com.google.Chrome"] != "Use triple-click for lines" {
		t.Fatalf("unexpected GET /api/app-notes body: %+v", notesBody)
	}

	delReq, _ := http.NewRequest(http.MethodDelete, ts.URL+"/api/app-notes/com.google.Chrome", strings.NewReader(`{}`))
	delReq.Header.Set("Content-Type", "application/json")
	delResp, err := http.DefaultClient.Do(delReq)
	if err != nil || delResp.StatusCode != http.StatusOK {
		t.Fatalf("DELETE /api/app-notes failed: err=%v resp=%v", err, delResp)
	}
	_ = delResp.Body.Close()
	if got := hub.SessionContext().AppNoteForBundle("com.google.Chrome"); got != "" {
		t.Fatalf("expected app note cleared after DELETE, got %q", got)
	}

	// 2. Connect /host and /frames WebSockets.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	hostID := "host-som-1"
	secret := "secret-som-key"
	if _, err := st.SavePairedHost(hostID, "SoMMac", "macos", secret); err != nil {
		t.Fatalf("SavePairedHost: %v", err)
	}
	hostWS, err := dialAndAuth(t, ctx, wsURL(ts.URL, "/host"), hostID, secret)
	if err != nil {
		t.Fatalf("dialAndAuth(/host): %v", err)
	}
	defer func() { _ = hostWS.CloseNow() }()
	framesWS, err := dialAndAuth(t, ctx, wsURL(ts.URL, "/frames"), hostID, secret)
	if err != nil {
		t.Fatalf("dialAndAuth(/frames): %v", err)
	}
	defer func() { _ = framesWS.CloseNow() }()

	// 3. frame_meta display_time_ms, changed_rect, capture_region flow into FrameMailbox & desktopMeta.
	metaMsg, _ := json.Marshal(map[string]any{
		"type":            "frame_meta",
		"frame_id":        1,
		"width":           1280,
		"height":          800,
		"display_time_ms": 987654321,
		"changed_rect":    []float64{0.1, 0.2, 0.3, 0.4},
		"capture_region":  []float64{0.05, 0.05, 0.9, 0.9},
	})
	if err := hostWS.Write(ctx, websocket.MessageText, metaMsg); err != nil {
		t.Fatalf("write frame_meta: %v", err)
	}
	jpg := makePatternJPEG(t, 640, 400, 0)
	pkt, err := protocol.EncodeBinaryVideoFrame(1, 640, 400, jpg)
	if err != nil {
		t.Fatalf("EncodeBinaryVideoFrame: %v", err)
	}
	if err := framesWS.Write(ctx, websocket.MessageBinary, pkt); err != nil {
		t.Fatalf("write binary frame: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if latest := hub.Mailbox().
			Latest(); latest != nil && latest.DisplayTimeMs == 987654321 && len(latest.ChangedRect) == 4 &&
			len(latest.CaptureRegion) == 4 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	latest := hub.Mailbox().Latest()
	if latest == nil || latest.DisplayTimeMs != 987654321 || len(latest.ChangedRect) != 4 ||
		len(latest.CaptureRegion) != 4 {
		t.Fatalf("expected frame_meta timing/rects on FrameMailbox.Latest, got %+v", latest)
	}

	// 4. AX controls snapshot with layer & dialog_text + zero-LLM "show numbers" & "click 2".
	hub.handleAXControlsSnapshot(map[string]any{
		"app_name": "Chrome",
		"controls": []any{
			map[string]any{
				"id": float64(1), "role": "Button", "label": "Save",
				"x": float64(180), "y": float64(140), "w": float64(80), "h": float64(32),
				"layer": "dialog", "dialog_text": "Save changes?",
			},
			map[string]any{
				"id": float64(2), "role": "Button", "label": "Continue",
				"x": float64(420), "y": float64(360), "w": float64(100), "h": float64(32),
			},
		},
	})
	if !strings.Contains(hub.LatestAXControlsSummary(), "layer=dialog") {
		t.Fatalf("expected layer=dialog in AX summary, got %q", hub.LatestAXControlsSummary())
	}

	showNumbersCh := make(chan map[string]any, 4)
	actionCh := make(chan map[string]any, 8)
	go func() {
		for {
			mt, raw, rerr := hostWS.Read(ctx)
			if rerr != nil {
				return
			}
			if mt != websocket.MessageText {
				continue
			}
			var msg map[string]any
			if json.Unmarshal(raw, &msg) != nil {
				continue
			}
			switch msg["type"] {
			case "show_numbers":
				showNumbersCh <- msg
			case "action":
				if cmd, ok := msg["command"].(map[string]any); ok {
					actionCh <- cmd
					id, _ := cmd["id"].(string)
					ack, _ := json.Marshal(map[string]any{
						"type":             "action_ack",
						"action_id":        id,
						"ok":               true,
						"ax_state_changed": true,
					})
					_ = hostWS.Write(ctx, websocket.MessageText, ack)
				}
			}
		}
	}()

	// "show numbers" -> emits #1 and #2 overlay badges + sends show_numbers to host.
	_ = hostWS.Write(ctx, websocket.MessageText, []byte(`{"type":"user_text","text":"show numbers"}`))
	select {
	case msg := <-showNumbersCh:
		badges, _ := msg["badges"].([]any)
		if len(badges) != 2 {
			t.Fatalf("expected 2 badges in show_numbers message, got %+v", msg)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for show_numbers host message")
	}
	if len(hub.Overlays().Snapshot().Annotations) != 2 {
		t.Fatalf("expected 2 SoM badge annotations, got %+v", hub.Overlays().Snapshot().Annotations)
	}

	// "click 2" -> clicks (420, 360) directly with 0 LLM calls!
	_ = hostWS.Write(ctx, websocket.MessageText, []byte(`{"type":"user_text","text":"click 2"}`))
	gotClick := false
	clickDeadline := time.After(2 * time.Second)
	for !gotClick {
		select {
		case cmd := <-actionCh:
			if kind, _ := cmd["kind"].(string); kind == "click" {
				args, _ := cmd["args"].(map[string]any)
				if x, _ := args["x"].(float64); int(x) == 420 {
					gotClick = true
				}
			}
		case <-clickDeadline:
			t.Fatal("timed out waiting for click 2 fastpath action")
		}
	}

	// 5. preopen_hint: ignores non-allowlisted apps and executes allowlisted Calculator when enabled.
	_ = hostWS.Write(ctx, websocket.MessageText, []byte(`{"type":"preopen_hint","app":"Terminal"}`))
	_ = hostWS.Write(ctx, websocket.MessageText, []byte(`{"type":"preopen_hint","app":"Calculator"}`))
	gotPreOpen := false
	preOpenDeadline := time.After(2 * time.Second)
	for !gotPreOpen {
		select {
		case cmd := <-actionCh:
			if kind, _ := cmd["kind"].(string); kind == "open_app" {
				args, _ := cmd["args"].(map[string]any)
				if app, _ := args["app"].(string); app == "Calculator" {
					gotPreOpen = true
				}
			}
		case <-preOpenDeadline:
			t.Fatal("timed out waiting for allowlisted preopen_hint open_app Calculator")
		}
	}
}

func TestHubPreservesMidTurnVoiceSteeringWhileFastHandsActive(t *testing.T) {
	t.Parallel()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	hub, err := NewHub(HubConfig{Store: st})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })

	// While idle, a 7-word statement outside the reply window is NOT preserved.
	if hub.shouldPreserveAsAssistantReply("All the colors have to be different.") {
		t.Fatal("expected non-directed statement to NOT be preserved when Fast Hands is idle")
	}

	// While Fast Hands is actively executing a turn, user steering MUST be preserved.
	hub.fastHandsActive.Store(1)
	defer hub.fastHandsActive.Store(0)
	if !hub.shouldPreserveAsAssistantReply("All the colors have to be different.") {
		t.Fatal("expected mid-turn user steering to be preserved while Fast Hands is active")
	}
	// Third-party chatter addressing another person must STILL be dropped even while active.
	if hub.shouldPreserveAsAssistantReply("Hey Sarah, did you grab coffee?") {
		t.Fatal("expected third-party chatter ('Hey Sarah...') to remain dropped even while Fast Hands is active")
	}
}

func TestFollowUpPreservedAfterSilentFastHandsAndProactiveCooldown(t *testing.T) {
	t.Parallel()
	st, err := store.Open(filepath.Join(t.TempDir(), "followup-cooldown.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	var (
		clockMu sync.Mutex
		now     = time.Date(2026, 12, 16, 12, 10, 0, 0, time.UTC)
	)
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}
	clockFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}

	hub, err := NewHub(HubConfig{
		Store:  st,
		Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
		Clock:  clockFn,
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })

	// 1. Before any turn completes, reply window is closed and follow-up is not preserved.
	if hub.withinAssistantReplyWindow() {
		t.Fatal("expected withinAssistantReplyWindow() == false initially")
	}
	if hub.shouldPreserveAsAssistantReply("Okay, going on new doc.") {
		t.Fatal("expected follow-up not preserved outside reply window")
	}

	// 2. Completing a silent Fast-Hands turn refreshes the 15s reply window and 3s proactive cooldown.
	hub.recordUserTurnCompleted()
	advance(3 * time.Second)
	if !hub.withinAssistantReplyWindow() {
		t.Fatal("expected withinAssistantReplyWindow() == true 3s after silent turn")
	}
	if !hub.shouldPreserveAsAssistantReply("Okay, going on new doc.") {
		t.Fatal("expected natural follow-up preserved 3s after silent Fast-Hands turn")
	}
	// Third-party chatter must still be dropped even inside the 15s window.
	if hub.shouldPreserveAsAssistantReply("Hey Sarah, did you see that?") {
		t.Fatal("expected third-party chatter to remain dropped inside reply window")
	}

	// Still preserved at 11s, expires past 12s (routing.AssistantReplyWindow).
	advance(8 * time.Second) // t = 11s
	if !hub.withinAssistantReplyWindow() || !hub.shouldPreserveAsAssistantReply("Make every row a different color") {
		t.Fatal("expected follow-up preserved at 11s inside 12s window")
	}
	advance(2 * time.Second) // t = 13s
	if hub.withinAssistantReplyWindow() {
		t.Fatal("expected reply window expired at 13s")
	}

	// 3. Post-user-turn cooldown is armed for 3.0s after user turn.
	hub.recordUserTurnCompleted()
	advance(900 * time.Millisecond)
	if cooling, _ := hub.withinProactiveCooldown(); !cooling {
		t.Fatal("expected withinProactiveCooldown() == true at 0.9s after user turn")
	}

	// After 3.0s cooldown expires, cooldown clears cleanly.
	advance(2500 * time.Millisecond) // t = 3.4s
	if cooling, _ := hub.withinProactiveCooldown(); cooling {
		t.Fatal("expected withinProactiveCooldown() == false at 3.4s after user turn")
	}
	// Verify StopSession resets cooldown cleanly.
	hub.recordUserTurnCompleted()
	hub.StopSession("test_clear")
	if cooling, _ := hub.withinProactiveCooldown(); cooling {
		t.Fatal("expected StopSession to clear proactive cooldown")
	}

	// Verify recordUserTurnReplyOnly refreshes reply window WITHOUT arming 3s proactive cooldown.
	hub.recordUserTurnReplyOnly()
	if !hub.withinAssistantReplyWindow() {
		t.Fatal("expected recordUserTurnReplyOnly to refresh reply window")
	}
	if cooling, _ := hub.withinProactiveCooldown(); cooling {
		t.Fatal("expected recordUserTurnReplyOnly NOT to arm 3s proactive cooldown")
	}
}

func TestHostSwitchClearsStalePrivacyFlagsWhileSameHostReconnectPreservesThem(t *testing.T) {
	t.Parallel()
	st, err := store.Open(filepath.Join(t.TempDir(), "host-switch-privacy.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	var geminiCalls atomic.Int32
	geminiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		geminiCalls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"Chrome CDP ready.\"}]},\"finishReason\":\"STOP\"}]}\n\n"))
	}))
	defer geminiSrv.Close()

	h, err := NewHub(HubConfig{
		Store:             st,
		Safety:            safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
		FastHandsOverride: optStr("1"),
		STTShadowOverride: optStr("0"),
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer func() { _ = h.Close() }()

	gClient, err := genai.NewClient(context.Background(), &genai.ClientConfig{
		APIKey:      "test-key",
		Backend:     genai.BackendGeminiAPI,
		HTTPClient:  geminiSrv.Client(),
		HTTPOptions: genai.HTTPOptions{BaseURL: geminiSrv.URL},
	})
	if err != nil {
		t.Fatalf("genai.NewClient: %v", err)
	}
	h.planner = live.NewPlanner(live.Config{
		GenAIClient:    gClient,
		Mailbox:        h.mailbox,
		Executor:       h.executor,
		Overlays:       h.overlays,
		SessionContext: h.sessionCtx,
	})
	_, _ = h.mailbox.Update(1, 1280, 720, makeValidJPEG(t))

	ts := httptest.NewServer(h.Handler())
	defer ts.Close()
	wsBase := "ws" + strings.TrimPrefix(ts.URL, "http")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if _, err := st.SavePairedHost("mac-host-1", "Mac", "darwin", "secret-mac"); err != nil {
		t.Fatalf("SavePairedHost mac: %v", err)
	}
	if _, err := st.SavePairedHost("chrome-cdp-1", "Chrome CDP", "linux", "secret-cdp"); err != nil {
		t.Fatalf("SavePairedHost cdp: %v", err)
	}

	// 1. Connect macOS host and lock screen (sets both SessionContext and recorder privacy flags).
	macConn1, err := dialAndAuth(t, ctx, wsBase+"/host", "mac-host-1", "secret-mac")
	if err != nil {
		t.Fatalf("dialAndAuth mac1: %v", err)
	}
	h.handleOSReactiveEvent(map[string]any{
		"type":   "os_reactive_event",
		"source": "os:user_idle",
		"payload": map[string]any{
			"screen_locked": true,
			"secure_input":  true,
		},
	})
	h.handleOSReactiveEvent(map[string]any{
		"type":   "os_reactive_event",
		"source": "os:workspace",
		"payload": map[string]any{
			"app_name":   "1Password",
			"denylisted": true,
		},
	})
	if !h.isPrivacyPaused() || !h.SessionContext().PrivacyPaused() {
		t.Fatal("expected privacy paused after macOS screen_locked + denylisted events")
	}

	// 2. Disconnect and reconnect the SAME macOS host -> privacy flags MUST be preserved.
	_ = macConn1.CloseNow()
	macConn2, err := dialAndAuth(t, ctx, wsBase+"/host", "mac-host-1", "secret-mac")
	if err != nil {
		t.Fatalf("dialAndAuth mac2: %v", err)
	}
	if !h.isPrivacyPaused() || !h.SessionContext().PrivacyPaused() {
		t.Fatal("expected same-host reconnect to preserve privacy flags")
	}

	// 3. Disconnect macOS host and switch to a DIFFERENT host (chrome-cdp-1) -> privacy flags MUST clear.
	_ = macConn2.CloseNow()
	cdpConn, err := dialAndAuth(t, ctx, wsBase+"/host", "chrome-cdp-1", "secret-cdp")
	if err != nil {
		t.Fatalf("dialAndAuth cdp: %v", err)
	}
	defer func() { _ = cdpConn.CloseNow() }()

	if h.isPrivacyPaused() || h.SessionContext().PrivacyPaused() {
		t.Fatalf("expected different host switch to clear privacy flags, got snap=%+v", h.SessionContext().Snapshot())
	}
	h.recMu.RLock()
	recPaused := h.recDenylisted || h.recScreenLock || h.recSecureIn
	h.recMu.RUnlock()
	if recPaused {
		t.Fatal("expected recorder privacy flags cleared on host switch")
	}

	// 4. RunTextCommand on the new chrome-cdp host must NOT be wedged in privacy_paused.
	res, err := h.RunTextCommand(ctx, "Summarize the tab", RunCommandOptions{})
	if err != nil {
		t.Fatalf("RunTextCommand after host switch: %v", err)
	}
	if res.ExitPath == "privacy_paused" || res.StoppedForGate {
		t.Fatalf("expected RunTextCommand to succeed after host switch, got %+v", res)
	}
	if geminiCalls.Load() == 0 {
		t.Fatalf("expected Gemini model call after host switch cleared privacy flags, got res=%+v", res)
	}
}
