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
	"iter"
	"net/http"
	"net/http/httptest"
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

	"github.com/google/adk-recipes/contrib/go/computer-use/internal/fastpath"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/live"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/safety"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/store"
)

func TestS1_6_VoiceRouterFailureFailClosedWithoutCorroboration(t *testing.T) {
	t.Parallel()
	st, err := store.Open(filepath.Join(t.TempDir(), "s1-6.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	// Decisions endpoint always returns 500 -> Source="error".
	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "upstream unavailable", http.StatusInternalServerError)
	}))
	defer decSrv.Close()

	var plannerCalls atomic.Int32
	geminiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		plannerCalls.Add(1)
		payload := `{"candidates":[{"content":{"role":"model","parts":[{"text":"Done."}]},"finishReason":"STOP"}]}`
		if strings.Contains(r.URL.Path, "streamGenerateContent") {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: " + payload + "\n\n"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(payload))
	}))
	defer geminiSrv.Close()

	router := fastpath.NewDecisionsRouter(fastpath.DecisionsRouterConfig{
		APIKey:     "test-key",
		Endpoint:   decSrv.URL,
		HTTPClient: decSrv.Client(),
		Timeout:    300 * time.Millisecond,
	})
	hub, err := NewHub(HubConfig{
		Store:                   st,
		Safety:                  safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
		DecisionsRouter:         router,
		FastHandsOverride:       optStr("1"),
		SpeculativeTurnOverride: optStr("0"),
		STTShadowOverride:       optStr("0"),
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer func() { _ = hub.Close() }()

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
		Overlays:       hub.overlays,
		SessionContext: hub.sessionCtx,
		HostBridge:     hub,
	})
	_, _ = hub.mailbox.Update(1, 128, 128, makeValidJPEG(t))

	ts := httptest.NewServer(hub.Handler())
	defer ts.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Connect observer to capture HUD error + ambient_ignored frames.
	obsWS, _, err := websocket.Dial(ctx, wsURL(ts.URL, "/ws"), nil)
	if err != nil {
		t.Fatalf("dial /ws: %v", err)
	}
	defer func() { _ = obsWS.CloseNow() }()

	var (
		obsMu     sync.Mutex
		obsFrames []map[string]any
	)
	go func() {
		for {
			_, raw, rerr := obsWS.Read(ctx)
			if rerr != nil {
				return
			}
			var m map[string]any
			if json.Unmarshal(raw, &m) == nil {
				obsMu.Lock()
				obsFrames = append(obsFrames, m)
				obsMu.Unlock()
			}
		}
	}()

	hub.mu.Lock()
	hub.host = &hostConn{hostID: "h-s16", platform: "darwin"}
	hub.mu.Unlock()

	sess, err := live.Start(ctx, live.Config{
		FastHandsMode: true,
		FrameInterval: time.Hour,
		TimerTick:     time.Hour,
		LiveStarter: func(lctx context.Context, _ agent.Agent, _ agent.LiveRunConfig) (agent.LiveSession, iter.Seq2[*session.Event, error], error) {
			seq := func(yield func(*session.Event, error) bool) { <-lctx.Done() }
			return &noopServerLiveSession{}, seq, nil
		},
	})
	if err != nil {
		t.Fatalf("live.Start: %v", err)
	}
	defer func() { _ = sess.Close() }()
	hub.mu.Lock()
	hub.session = sess
	hub.mu.Unlock()

	// 1. Smart mode, no PTT, outside reply window -> MUST NOT fail open into Planner!
	tSeq1 := sess.AdvanceVoiceTurnForTest()
	hub.routeVoiceTranscript(sess, tSeq1, "yeah so I told him we would meet on Thursday")
	time.Sleep(60 * time.Millisecond)
	if got := plannerCalls.Load(); got != 0 {
		t.Fatalf("expected 0 Planner calls on router failure without corroboration, got %d", got)
	}

	deadline := time.Now().Add(time.Second)
	sawErrNotice, sawAmbient := false, false
	for time.Now().Before(deadline) && (!sawErrNotice || !sawAmbient) {
		obsMu.Lock()
		for _, f := range obsFrames {
			if f["type"] == "error" {
				if msg, _ := f["message"].(string); strings.Contains(strings.ToLower(msg), "router unavailable") {
					sawErrNotice = true
				}
			}
			if f["type"] == "ambient_ignored" && f["reason"] == "router_unavailable" {
				sawAmbient = true
			}
		}
		obsMu.Unlock()
		time.Sleep(10 * time.Millisecond)
	}
	if !sawErrNotice || !sawAmbient {
		t.Fatalf("expected router unavailable error notice (%v) and ambient_ignored (%v)", sawErrNotice, sawAmbient)
	}

	// 2. Typed input (filterAmbient=false) MUST STILL fail open on router failure.
	hub.routeUserTextWithDecisions(
		ctx,
		&hostConn{platform: "darwin"},
		"Open the export panel",
		false,
		"typed",
		time.Now(),
	)
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && plannerCalls.Load() == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	if plannerCalls.Load() == 0 {
		t.Fatal("expected typed input to remain fail-open when Decisions router fails")
	}

	// Wait for typed turn to finish before testing corroborated voice.
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && hub.FastHandsActive() {
		time.Sleep(10 * time.Millisecond)
	}

	// 3. Corroborated voice (inside 12s assistant reply window) MAY fail open.
	beforeCorrob := plannerCalls.Load()
	hub.recordComputerUseTranscript()
	tSeq2 := sess.AdvanceVoiceTurnForTest()
	hub.routeVoiceTranscript(sess, tSeq2, "Yes please continue with the export")
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && plannerCalls.Load() == beforeCorrob {
		time.Sleep(10 * time.Millisecond)
	}
	if plannerCalls.Load() == beforeCorrob {
		t.Fatal("expected voice inside 12s assistant reply window to proceed when router fails")
	}
}

func TestS1_7_EarlySTTShadowSnapshotIsolatesNextCommandAudio(t *testing.T) {
	t.Parallel()
	st, err := store.Open(filepath.Join(t.TempDir(), "s1-7.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	decEntered := make(chan struct{}, 1)
	decRelease := make(chan struct{})
	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		select {
		case decEntered <- struct{}{}:
		default:
		}
		<-decRelease
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"answers":{` +
			`"quick_action":{"choice":"needs_full_agent","probabilities":{"needs_full_agent":0.96}},` +
			`"is_point_only":{"probabilities":{"true":0.01}},` +
			`"is_directed_at_assistant":{"probabilities":{"true":0.96}},` +
			`"is_risky":{"probabilities":{"true":0.01}},` +
			`"needs_deep_reasoning":{"probabilities":{"true":0.05}},` +
			`"is_question_only":{"probabilities":{"true":0.01}},` +
			`"is_non_action_reaction":{"probabilities":{"true":0.01}},` +
			`"is_cancel_or_replace":{"probabilities":{"true":0.01}}` +
			`}}`))
	}))
	defer decSrv.Close()

	geminiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		payload := `{"candidates":[{"content":{"role":"model","parts":[{"text":"Done."}]},"finishReason":"STOP"}]}`
		if strings.Contains(r.URL.Path, "streamGenerateContent") {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: " + payload + "\n\n"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(payload))
	}))
	defer geminiSrv.Close()

	router := fastpath.NewDecisionsRouter(fastpath.DecisionsRouterConfig{
		APIKey:     "test-key",
		Endpoint:   decSrv.URL,
		HTTPClient: decSrv.Client(),
		Timeout:    2 * time.Second,
	})
	hub, err := NewHub(HubConfig{
		Store:                   st,
		Safety:                  safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
		DecisionsRouter:         router,
		FastHandsOverride:       optStr("1"),
		SpeculativeTurnOverride: optStr("0"),
		STTShadowOverride:       optStr("1"),
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer func() { _ = hub.Close() }()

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
		Overlays:       hub.overlays,
		SessionContext: hub.sessionCtx,
		HostBridge:     hub,
	})
	_, _ = hub.mailbox.Update(1, 128, 128, makeValidJPEG(t))
	hub.mu.Lock()
	hub.host = &hostConn{hostID: "h-s17", platform: "darwin"}
	hub.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	sess, err := live.Start(ctx, live.Config{
		FastHandsMode: true,
		FrameInterval: time.Hour,
		TimerTick:     time.Hour,
		LiveStarter: func(lctx context.Context, _ agent.Agent, _ agent.LiveRunConfig) (agent.LiveSession, iter.Seq2[*session.Event, error], error) {
			seq := func(yield func(*session.Event, error) bool) { <-lctx.Done() }
			return &noopServerLiveSession{}, seq, nil
		},
	})
	if err != nil {
		t.Fatalf("live.Start: %v", err)
	}
	defer func() { _ = sess.Close() }()
	hub.mu.Lock()
	hub.session = sess
	hub.mu.Unlock()

	// Seed 1s of audio for turn 1.
	hub.appendSTTShadowPCM(makeTonePCM16k(time.Second, 1500))

	verifyStartedBeforeDecisionsDone := atomic.Bool{}
	verifyWavLen := atomic.Int64{}
	verifyCh := make(chan struct{}, 1)
	hub.sttShadowMu.Lock()
	hub.sttShadowVerifyFn = func(_ context.Context, wavBytes []byte, _ string, _ []string) (sttShadowVerdict, error) {
		select {
		case <-decRelease:
		default:
			verifyStartedBeforeDecisionsDone.Store(true)
		}
		verifyWavLen.Store(int64(len(wavBytes)))
		select {
		case verifyCh <- struct{}{}:
		default:
		}
		return sttShadowVerdict{Verdict: "MATCH"}, nil
	}
	hub.sttShadowMu.Unlock()

	turnSeq := sess.AdvanceVoiceTurnForTest()
	routeDone := make(chan struct{})
	go func() {
		defer close(routeDone)
		hub.routeVoiceTranscript(sess, turnSeq, "Open the settings panel right now")
	}()

	select {
	case <-decEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Decisions routing to start")
	}
	// While Decisions is still blocked, append 2s of next-command audio!
	// Because the ring was snapshotted & boundary-marked BEFORE Decisions,
	// turn 1's clip must NOT include this new 2s audio AND Shadow STT must
	// already have started before Decisions finished!
	hub.appendSTTShadowPCM(makeTonePCM16k(2*time.Second, 2000))

	select {
	case <-verifyCh:
	case <-time.After(2 * time.Second):
		t.Fatal("expected early Shadow STT to run in parallel with Decisions routing")
	}
	close(decRelease)
	<-routeDone

	if !verifyStartedBeforeDecisionsDone.Load() {
		t.Fatal("expected Shadow STT verification to start BEFORE Decisions routing completed")
	}
	// 1s of 16kHz 16-bit PCM = 32,000 bytes (+ 44B WAV header). If the extra 2s
	// leaked in, len would be ~96,044 bytes!
	if got := verifyWavLen.Load(); got > 48000 {
		t.Fatalf("next-command audio leaked into turn 1 WAV clip: len=%d (expected <=48000)", got)
	}
}

func TestS1_8_HostConnPriorityQueueAndCoalescing(t *testing.T) {
	t.Parallel()
	hc := &hostConn{
		writerStarted: true,
		writeWake:     make(chan struct{}, 1),
	}

	// Enqueue normal frames, multiple state & overlay frames, and high-priority frames
	// without running writeLoop so we can deterministically inspect pop order.
	_, _ = hc.enqueueWrite(
		classifyHostMessage(map[string]any{"type": "transcript", "seq": 1}),
		websocket.MessageText,
		[]byte(`{"type":"transcript","seq":1}`),
	)
	_, _ = hc.enqueueWrite(
		classifyHostMessage(map[string]any{"type": "state", "v": 1}),
		websocket.MessageText,
		[]byte(`{"type":"state","v":1}`),
	)
	_, _ = hc.enqueueWrite(
		classifyHostMessage(map[string]any{"type": "overlay", "v": 1}),
		websocket.MessageText,
		[]byte(`{"type":"overlay","v":1}`),
	)
	_, _ = hc.enqueueWrite(
		classifyHostMessage(map[string]any{"type": "state", "v": 2}),
		websocket.MessageText,
		[]byte(`{"type":"state","v":2}`),
	)
	_, _ = hc.enqueueWrite(
		classifyHostMessage(map[string]any{"type": "overlay", "v": 2}),
		websocket.MessageText,
		[]byte(`{"type":"overlay","v":2}`),
	)
	_, _ = hc.enqueueWrite(
		classifyHostMessage(map[string]any{"type": "session_timer", "v": 1}),
		websocket.MessageText,
		[]byte(`{"type":"session_timer","v":1}`),
	)
	_, _ = hc.enqueueWrite(
		classifyHostMessage(map[string]any{"type": "action", "id": "a1"}),
		websocket.MessageText,
		[]byte(`{"type":"action","id":"a1"}`),
	)
	_, _ = hc.enqueueWrite(
		classifyHostMessage(map[string]any{"type": "safety", "id": "s1"}),
		websocket.MessageText,
		[]byte(`{"type":"safety","id":"s1"}`),
	)
	_, _ = hc.enqueueWrite(
		classifyHostMessage(map[string]any{"type": "cancel_actions"}),
		websocket.MessageText,
		[]byte(`{"type":"cancel_actions"}`),
	)

	var got []string
	for {
		msg, ok, _ := hc.popNextWrite()
		if !ok {
			break
		}
		got = append(got, string(msg.data))
	}

	want := []string{
		`{"type":"action","id":"a1"}`,
		`{"type":"safety","id":"s1"}`,
		`{"type":"cancel_actions"}`,
		`{"type":"transcript","seq":1}`,
		`{"type":"state","v":2}`,
		`{"type":"overlay","v":2}`,
		`{"type":"session_timer","v":1}`,
	}
	if len(got) != len(want) {
		t.Fatalf("popped %d frames, want %d:\ngot:  %v\nwant: %v", len(got), len(want), got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("frame[%d] = %s, want %s\nfull got: %v", i, got[i], want[i], got)
		}
	}
}

func TestS1_9_SpeechOnsetWarmsDecisionsAsync(t *testing.T) {
	t.Parallel()
	st, err := store.Open(filepath.Join(t.TempDir(), "s1-9.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	var warmHits atomic.Int32
	warmCh := make(chan struct{}, 4)
	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		warmHits.Add(1)
		select {
		case warmCh <- struct{}{}:
		default:
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer decSrv.Close()

	router := fastpath.NewDecisionsRouter(fastpath.DecisionsRouterConfig{
		APIKey:     "test-key",
		Endpoint:   decSrv.URL,
		HTTPClient: decSrv.Client(),
		Timeout:    time.Second,
	})
	hub, err := NewHub(HubConfig{
		Store:           st,
		DecisionsRouter: router,
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer func() { _ = hub.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	sess, err := live.Start(ctx, live.Config{
		FastHandsMode: true,
		FrameInterval: time.Hour,
		TimerTick:     time.Hour,
		LiveStarter: func(lctx context.Context, _ agent.Agent, _ agent.LiveRunConfig) (agent.LiveSession, iter.Seq2[*session.Event, error], error) {
			seq := func(yield func(*session.Event, error) bool) { <-lctx.Done() }
			return &noopServerLiveSession{}, seq, nil
		},
	})
	if err != nil {
		t.Fatalf("live.Start: %v", err)
	}
	defer func() { _ = sess.Close() }()
	hub.mu.Lock()
	hub.session = sess
	hub.mu.Unlock()

	loudFrame := append([]byte{protocol.FrameAudioPCM}, makeTonePCM16k(40*time.Millisecond, 2000)...)
	// Muted -> 0 warmup calls.
	hub.desiredMuted.Store(true)
	hub.handleHostAudioBinary(loudFrame)
	time.Sleep(40 * time.Millisecond)
	if got := warmHits.Load(); got != 0 {
		t.Fatalf("expected 0 warmup calls while muted, got %d", got)
	}

	// Unmuted speech onset -> triggers async Decisions Warmup once (30s cooldown).
	hub.desiredMuted.Store(false)
	hub.handleHostAudioBinary(loudFrame)
	hub.handleHostAudioBinary(loudFrame)
	select {
	case <-warmCh:
	case <-time.After(2 * time.Second):
		t.Fatal("expected speech onset to trigger async Decisions warmup")
	}
	time.Sleep(40 * time.Millisecond)
	if got := warmHits.Load(); got != 1 {
		t.Fatalf("expected exactly 1 warmup call within 30s cooldown, got %d", got)
	}
}

func TestS4_4_NotificationBannerPresentFalseDismisses(t *testing.T) {
	t.Parallel()
	st, err := store.Open(filepath.Join(t.TempDir(), "s4-4.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	hub, err := NewHub(HubConfig{Store: st})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer func() { _ = hub.Close() }()

	// 1. Show banner -> BannerRect populated.
	hub.handleOSReactiveEvent(map[string]any{
		"source": "os:notification_banner",
		"kind":   "obstacle",
		"payload": map[string]any{
			"present": true,
			"x":       float64(865),
			"y":       float64(65),
			"w":       float64(320),
			"h":       float64(80),
		},
	})
	if got := hub.sessionCtx.Snapshot().BannerRect; got != "(865,65,320,80)" {
		t.Fatalf("BannerRect after present=true = %q, want (865,65,320,80)", got)
	}

	// 2. Dismiss via present=false (exact macOS AppDelegate payload) -> BannerRect cleared!
	hub.handleOSReactiveEvent(map[string]any{
		"source": "os:notification_banner",
		"kind":   "obstacle",
		"payload": map[string]any{
			"present": false,
			"x":       float64(0),
			"y":       float64(0),
			"w":       float64(0),
			"h":       float64(0),
		},
	})
	if got := hub.sessionCtx.Snapshot().BannerRect; got != "" {
		t.Fatalf("BannerRect after present=false = %q, want empty", got)
	}
}

func TestS4_1_S4_2_S4_8_ProactiveReturnBoolFlushOnReleaseAndStillWatching(t *testing.T) {
	t.Parallel()
	st, err := store.Open(filepath.Join(t.TempDir(), "s4-128.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	var plannerCalls atomic.Int32
	geminiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		plannerCalls.Add(1)
		payload := `{"candidates":[{"content":{"role":"model","parts":[{"text":"Done."}]},"finishReason":"STOP"}]}`
		if strings.Contains(r.URL.Path, "streamGenerateContent") {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: " + payload + "\n\n"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(payload))
	}))
	defer geminiSrv.Close()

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
		Overlays:       hub.overlays,
		SessionContext: hub.sessionCtx,
		HostBridge:     hub,
	})
	_, _ = hub.mailbox.Update(10, 128, 128, makeValidJPEG(t))
	hub.mu.Lock()
	hub.host = &hostConn{hostID: "h-s4", platform: "darwin"}
	hub.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	sess, err := live.Start(ctx, live.Config{
		FastHandsMode: true,
		FrameInterval: time.Hour,
		TimerTick:     time.Hour,
		Mailbox:       hub.mailbox,
		FunnelConfig:  &live.FunnelConfig{},
		LiveStarter: func(lctx context.Context, _ agent.Agent, _ agent.LiveRunConfig) (agent.LiveSession, iter.Seq2[*session.Event, error], error) {
			seq := func(yield func(*session.Event, error) bool) { <-lctx.Done() }
			return &noopServerLiveSession{}, seq, nil
		},
	})
	if err != nil {
		t.Fatalf("live.Start: %v", err)
	}
	defer func() { _ = sess.Close() }()
	hub.mu.Lock()
	hub.session = sess
	hub.mu.Unlock()

	fnl := sess.Funnel()
	if fnl == nil {
		t.Fatal("expected non-nil ReactiveFunnel")
	}

	// 1. turnRun.finish with res.StillWatching=true must preserve active funnel goal.
	tSeq1 := sess.AdvanceVoiceTurnForTest()
	lease, runCtx := hub.BeginTurn(tSeq1, "Keep watching build status", ctx, time.Minute, true, nil)
	fnl.SetGoal(tSeq1, "Keep watching build status", false)
	fnl.SetToolRunning(true)

	(&turnRun{hub: hub, spec: turnSpec{Origin: originUserFastHands}, startSess: sess, turnSeq: tSeq1, clean: "check build status", lease: lease, ctx: runCtx}).finish(
		live.TurnResult{
			CompletedNormally: true,
			StillWatching:     true,
			Source:            "planner",
			Model:             "gemini-helium",
		},
		nil,
	)
	if !fnl.HasActiveGoal() {
		t.Fatal(
			"expected StillWatching=true completed turn to preserve active funnel goal (neither ClearGoal nor ClearPending)",
		)
	}

	// 2. StoppedForGate must still call ClearPending.
	tSeq2 := sess.AdvanceVoiceTurnForTest()
	lease2, runCtx2 := hub.BeginTurn(tSeq2, "watch build", ctx, time.Minute, true, nil)
	fnl.SetGoal(tSeq2, "watch build", false)
	(&turnRun{hub: hub, spec: turnSpec{Origin: originUserFastHands}, startSess: sess, turnSeq: tSeq2, clean: "watch build", lease: lease2, ctx: runCtx2}).finish(
		live.TurnResult{
			CompletedNormally: false,
			StoppedForGate:    true,
			Source:            "planner",
			Model:             "gemini-helium",
		},
		nil,
	)
	if fnl.HasActiveGoal() {
		t.Fatal("expected StoppedForGate turn to disarm funnel via ClearPending")
	}
}
