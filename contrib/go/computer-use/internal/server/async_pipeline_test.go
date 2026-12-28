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
	"encoding/binary"
	"encoding/json"
	"io"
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

	"github.com/google/adk-recipes/contrib/go/computer-use/internal/live"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/safety"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/store"
)

type asyncBlockingAudioLiveSession struct {
	blockFirst <-chan struct{}
	firstHit   chan struct{}
	firstOnce  sync.Once
	mu         sync.Mutex
	seenSeqs   []uint16
}

func (b *asyncBlockingAudioLiveSession) Send(req agent.LiveRequest) error {
	if blob, ok := req.RealtimeInput.(*genai.Blob); ok && blob != nil && len(blob.Data) >= 2 &&
		strings.HasPrefix(blob.MIMEType, "audio/pcm") {
		seq := binary.LittleEndian.Uint16(blob.Data[:2])
		b.mu.Lock()
		b.seenSeqs = append(b.seenSeqs, seq)
		b.mu.Unlock()
		blocked := false
		b.firstOnce.Do(func() {
			blocked = true
			close(b.firstHit)
		})
		if blocked && b.blockFirst != nil {
			<-b.blockFirst
		}
	}
	return nil
}

func (b *asyncBlockingAudioLiveSession) Close() error { return nil }

func TestHostAudioUplinkDoesNotBlockControlMessages(t *testing.T) {
	t.Parallel()
	st, err := store.Open(filepath.Join(t.TempDir(), "host-audio-async.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	blockAudio := make(chan struct{})
	firstAudioHit := make(chan struct{})
	blockingSess := &asyncBlockingAudioLiveSession{
		blockFirst: blockAudio,
		firstHit:   firstAudioHit,
	}

	hub, err := NewHub(HubConfig{
		Store:  st,
		Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
		SessionFactory: func(ctx context.Context, cfg live.Config) (*live.Session, error) {
			cfg.FrameInterval = time.Hour
			cfg.TimerTick = time.Hour
			cfg.LiveStarter = func(lctx context.Context, _ agent.Agent, _ agent.LiveRunConfig) (agent.LiveSession, iter.Seq2[*session.Event, error], error) {
				seq := func(yield func(*session.Event, error) bool) { <-lctx.Done() }
				return blockingSess, seq, nil
			}
			return live.Start(ctx, cfg)
		},
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() {
		select {
		case <-blockAudio:
		default:
			close(blockAudio)
		}
		_ = hub.Close()
	})

	ts := httptest.NewServer(hub.Handler())
	t.Cleanup(ts.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	const (
		hostID = "host-audio-async"
		secret = "secret-audio-async"
	)
	if _, err := st.SavePairedHost(hostID, "AudioMac", "darwin", secret); err != nil {
		t.Fatalf("SavePairedHost: %v", err)
	}
	hostWS, err := dialAndAuth(t, ctx, wsURL(ts.URL, "/host"), hostID, secret)
	if err != nil {
		t.Fatalf("dialAndAuth: %v", err)
	}
	defer func() { _ = hostWS.CloseNow() }()

	// Drain server->host messages so writes never stall.
	go func() {
		for {
			if _, _, rerr := hostWS.Read(ctx); rerr != nil {
				return
			}
		}
	}()

	if err := hub.StartSession(ctx, false); err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	if sess := hub.Session(); sess != nil {
		sess.SetMuted(false)
	}

	// Send 40 binary PCM frames (exceeding hostAudioQueueSize=32). The very first
	// frame blocks SendAudioPCM until blockAudio is closed (simulating a 400ms+
	// stalled Gemini Live WebSocket write).
	const totalFrames = 40
	for i := 0; i < totalFrames; i++ {
		pkt := make([]byte, 1+640)
		pkt[0] = protocol.FrameAudioPCM
		binary.LittleEndian.PutUint16(pkt[1:3], uint16(i))
		if err := hostWS.Write(ctx, websocket.MessageBinary, pkt); err != nil {
			t.Fatalf("hostWS.Write audio %d: %v", i, err)
		}
	}

	// Confirm the audio worker is actually blocked inside SendAudioPCM.
	select {
	case <-firstAudioHit:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for first PCM frame to reach SendAudioPCM")
	}

	// Immediately send a JSON control message over /host while SendAudioPCM is
	// STILL blocked. It must be handled in <100ms, never stalled behind audio.
	axMsg, err := json.Marshal(map[string]any{
		"type": "ax_controls_snapshot",
		"controls": []map[string]any{
			{"ref": 1, "role": "button", "label": "Confirm Control", "x": 120, "y": 240, "w": 80, "h": 30},
		},
	})
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	ctrlStart := time.Now()
	if err := hostWS.Write(ctx, websocket.MessageText, axMsg); err != nil {
		t.Fatalf("hostWS.Write control: %v", err)
	}

	deadline := time.Now().Add(150 * time.Millisecond)
	processed := false
	for time.Now().Before(deadline) {
		if strings.Contains(hub.LatestAXControlsSummary(), "Confirm Control") {
			processed = true
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	ctrlElapsed := time.Since(ctrlStart)
	if !processed {
		t.Fatalf("control message stalled behind blocked SendAudioPCM (waited %v)", ctrlElapsed)
	}
	if ctrlElapsed > 100*time.Millisecond {
		t.Fatalf("expected control message processed promptly while SendAudioPCM blocked, took %v", ctrlElapsed)
	}

	// Unblock audio worker and verify oldest frames were dropped cleanly on overflow
	// while the freshest frame (39) was preserved.
	close(blockAudio)
	drainDeadline := time.Now().Add(time.Second)
	for time.Now().Before(drainDeadline) {
		blockingSess.mu.Lock()
		n := len(blockingSess.seenSeqs)
		last := uint16(0)
		if n > 0 {
			last = blockingSess.seenSeqs[n-1]
		}
		blockingSess.mu.Unlock()
		if n > 0 && last == totalFrames-1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	blockingSess.mu.Lock()
	seen := append([]uint16(nil), blockingSess.seenSeqs...)
	blockingSess.mu.Unlock()
	if len(seen) == 0 || seen[len(seen)-1] != totalFrames-1 {
		t.Fatalf("expected newest audio frame %d to be delivered, got %v", totalFrames-1, seen)
	}
	if len(seen) >= totalFrames {
		t.Fatalf("expected overflow drop-oldest to shed stale chunks when blocked (got all %d frames)", len(seen))
	}

	// Close /host cleanly and confirm no panic or deadlock.
	_ = hostWS.Close(websocket.StatusNormalClosure, "done")
	closeDeadline := time.Now().Add(time.Second)
	for time.Now().Before(closeDeadline) {
		if !hub.IsConnected() {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if hub.IsConnected() {
		t.Fatal("expected /host disconnect to clear hub host cleanly")
	}
}

func TestOnTranscriptDoesNotBlockReadEvents(t *testing.T) {
	t.Parallel()
	st, err := store.Open(filepath.Join(t.TempDir(), "transcript-async.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	var capturedOnTranscript func(role, text string, final bool)
	hub, err := NewHub(HubConfig{
		Store:  st,
		Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
		SessionFactory: func(ctx context.Context, cfg live.Config) (*live.Session, error) {
			capturedOnTranscript = cfg.OnTranscript
			cfg.FrameInterval = time.Hour
			cfg.TimerTick = time.Hour
			cfg.LiveStarter = func(lctx context.Context, _ agent.Agent, _ agent.LiveRunConfig) (agent.LiveSession, iter.Seq2[*session.Event, error], error) {
				seq := func(yield func(*session.Event, error) bool) { <-lctx.Done() }
				return &noopLiveSession{sent: make(chan agent.LiveRequest, 16)}, seq, nil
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

	wsConn, _, err := websocket.Dial(ctx, wsURL(ts.URL, "/ws"), nil)
	if err != nil {
		t.Fatalf("observer websocket.Dial: %v", err)
	}
	t.Cleanup(func() { _ = wsConn.CloseNow() })

	// Wait for the observer to register on Hub.
	var slowObs *observerClient
	regDeadline := time.Now().Add(time.Second)
	for time.Now().Before(regDeadline) {
		hub.mu.RLock()
		for c := range hub.observers {
			slowObs = c
			break
		}
		hub.mu.RUnlock()
		if slowObs != nil {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if slowObs == nil {
		t.Fatal("timed out waiting for observer registration")
	}

	if err := hub.StartSession(ctx, false); err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	if capturedOnTranscript == nil {
		t.Fatal("expected capturedOnTranscript to be wired")
	}

	// Drain initial state/overlay messages before blocking the observer writer.
	type trMsg struct {
		text  string
		final bool
	}
	gotCh := make(chan trMsg, 16)
	go func() {
		for {
			_, raw, rerr := wsConn.Read(ctx)
			if rerr != nil {
				return
			}
			var m map[string]any
			if json.Unmarshal(raw, &m) == nil && m["type"] == "transcript" {
				txt, _ := m["text"].(string)
				fin, _ := m["final"].(bool)
				gotCh <- trMsg{text: txt, final: fin}
			}
		}
	}()

	// Hold slowObs.mu to deterministically stall broadcastAll's WS write for 250ms.
	slowObs.mu.Lock()
	releaseDone := make(chan struct{})
	go func() {
		time.Sleep(250 * time.Millisecond)
		slowObs.mu.Unlock()
		close(releaseDone)
	}()

	t0 := time.Now()
	capturedOnTranscript("user", "open", false)
	capturedOnTranscript("user", "open settings", false)
	capturedOnTranscript("user", "open settings", true)
	elapsed := time.Since(t0)

	if elapsed >= 20*time.Millisecond {
		<-releaseDone
		t.Fatalf("expected OnTranscript to return immediately without blocking on slow observer WS, took %v", elapsed)
	}

	// Wait for observer lock release and verify strict partial -> partial -> final FIFO order.
	<-releaseDone
	want := []trMsg{
		{text: "open", final: false},
		{text: "open settings", final: false},
		{text: "open settings", final: true},
	}
	for i, w := range want {
		select {
		case got := <-gotCh:
			if got != w {
				t.Fatalf("transcript[%d] = %+v, want %+v", i, got, w)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for transcript[%d] (%+v)", i, w)
		}
	}
}

func TestOptimisticMidTurnAppendDoesNotWaitForShadowSTT(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "optimistic-append.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	var (
		req1Started = make(chan struct{}, 1)
		releaseReq1 = make(chan struct{})
		req2Seen    = make(chan string, 1)
		releaseReq2 = make(chan struct{})
		req3Seen    = make(chan string, 1)
	)
	genaiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusOK)
			return
		}
		bodyBytes, _ := io.ReadAll(r.Body)
		bodyStr := string(bodyBytes)
		var textResp string
		switch {
		case strings.Contains(bodyStr, "[LIVE ASR CORRECTION]"):
			select {
			case req3Seen <- bodyStr:
			default:
			}
			textResp = "All done."
		case strings.Contains(bodyStr, "search for acme tool docks"):
			select {
			case req2Seen <- bodyStr:
			default:
			}
			select {
			case <-releaseReq2:
			case <-r.Context().Done():
				return
			}
			textResp = "Step 2 done."
		default:
			select {
			case req1Started <- struct{}{}:
			default:
			}
			select {
			case <-releaseReq1:
			case <-r.Context().Done():
				return
			}
			textResp = "Step 1 done."
		}
		payload := []byte(
			`{"candidates":[{"content":{"role":"model","parts":[{"text":"` + textResp + `"}]},"finishReason":"STOP"}]}`,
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

	t.Setenv("GEMINI_API_KEY", "test-key")
	t.Setenv("GOOGLE_API_KEY", "test-key")
	t.Setenv("GOOGLE_GENAI_USE_VERTEXAI", "0")
	t.Setenv("GOOGLE_GEMINI_BASE_URL", genaiSrv.URL)
	t.Setenv("ADK_COMPUTER_USE_FAST_HANDS_RACE_LANES", "0")

	now := time.Date(2026, 12, 18, 15, 0, 0, 0, time.UTC)
	hub, err := NewHub(HubConfig{
		Store:  st,
		Safety: safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
		Clock:  func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() {
		select {
		case <-releaseReq1:
		default:
			close(releaseReq1)
		}
		select {
		case <-releaseReq2:
		default:
			close(releaseReq2)
		}
		_ = hub.Close()
	})

	hub.planner = live.NewPlanner(live.Config{
		Mailbox: hub.mailbox,
		Settings: func() protocol.Settings {
			return protocol.DefaultSettings()
		},
	})
	_, _ = hub.mailbox.Update(1, 640, 400, makeValidJPEG(t))

	ts := httptest.NewServer(hub.Handler())
	t.Cleanup(ts.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()

	// Connect an observer WS to observe stt_corrected broadcast.
	obsConn, _, err := websocket.Dial(ctx, wsURL(ts.URL, "/ws"), nil)
	if err != nil {
		t.Fatalf("observer Dial: %v", err)
	}
	t.Cleanup(func() { _ = obsConn.CloseNow() })

	correctedCh := make(chan map[string]any, 4)
	var (
		transcriptMu   sync.Mutex
		seenTranscript []string
	)
	go func() {
		for {
			_, raw, rerr := obsConn.Read(ctx)
			if rerr != nil {
				return
			}
			var m map[string]any
			if json.Unmarshal(raw, &m) == nil {
				switch m["type"] {
				case "stt_corrected":
					correctedCh <- m
				case "transcript":
					if txt, _ := m["text"].(string); txt != "" {
						transcriptMu.Lock()
						seenTranscript = append(seenTranscript, txt)
						transcriptMu.Unlock()
					}
				}
			}
		}
	}()

	const (
		hostID = "host-opt-append"
		secret = "secret-opt-append"
	)
	if _, err := st.SavePairedHost(hostID, "OptMac", "darwin", secret); err != nil {
		t.Fatalf("SavePairedHost: %v", err)
	}
	hostWS, err := dialAndAuth(t, ctx, wsURL(ts.URL, "/host"), hostID, secret)
	if err != nil {
		t.Fatalf("dialAndAuth: %v", err)
	}
	defer func() { _ = hostWS.CloseNow() }()
	go func() {
		for {
			if _, _, rerr := hostWS.Read(ctx); rerr != nil {
				return
			}
		}
	}()

	sess, err := live.Start(ctx, live.Config{
		FastHandsMode: true,
		FrameInterval: time.Hour,
		TimerTick:     time.Hour,
		LiveStarter: func(lctx context.Context, _ agent.Agent, _ agent.LiveRunConfig) (agent.LiveSession, iter.Seq2[*session.Event, error], error) {
			seq := func(yield func(*session.Event, error) bool) { <-lctx.Done() }
			return &noopLiveSession{sent: make(chan agent.LiveRequest, 16)}, seq, nil
		},
	})
	if err != nil {
		t.Fatalf("live.Start: %v", err)
	}
	defer func() { _ = sess.Close() }()
	hub.mu.Lock()
	hub.session = sess
	hub.mu.Unlock()

	// Seed 1s of non-silent mic PCM so snapshotAppendSTTShadowAudio captures a valid clip.
	hub.appendSTTShadowPCM(makeTonePCM16k(time.Second, 1500))

	// Configure Shadow STT to sleep 350ms before returning CORRECT.
	shadowStarted := make(chan struct{}, 1)
	hub.sttShadowMu.Lock()
	hub.sttShadowVerifyFn = func(vctx context.Context, wavBytes []byte, liveText string, _ []string) (sttShadowVerdict, error) {
		select {
		case shadowStarted <- struct{}{}:
		default:
		}
		select {
		case <-time.After(350 * time.Millisecond):
		case <-vctx.Done():
			return sttShadowVerdict{}, vctx.Err()
		}
		return sttShadowVerdict{Verdict: "CORRECT", Text: "search for AcmeTool docs"}, nil
	}
	hub.sttShadowMu.Unlock()

	// Start an active Planner turn.
	go hub.startTurn(
		context.Background(),
		turnSpec{Origin: originUserFastHands, TurnSeq: 1, Text: "Open the browser documentation page"},
	)
	select {
	case <-req1Started:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Planner turn to start")
	}

	// Send a mid-turn voice continuation. routeVoiceTranscript MUST append
	// optimistically in <50ms WITHOUT waiting for the 350ms Shadow STT call.
	turnSeq := sess.AdvanceVoiceTurnForTest()
	t0 := time.Now()
	hub.routeVoiceTranscript(sess, turnSeq, "search for acme tool docks")
	routeElapsed := time.Since(t0)
	if routeElapsed >= 80*time.Millisecond {
		t.Fatalf("expected optimistic mid-turn append without waiting for 350ms Shadow STT, took %v", routeElapsed)
	}

	// Release Step 1 immediately -> Planner must already have the optimistic directive.
	close(releaseReq1)
	select {
	case body2 := <-req2Seen:
		if !strings.Contains(body2, "search for acme tool docks") {
			t.Fatalf("expected Request 2 to contain optimistic directive, got: %s", body2)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Planner Request 2 with optimistic directive")
	}

	// Confirm async Shadow STT ran, broadcast stt_corrected, and appended the
	// corrective directive to the still-active turn.
	select {
	case <-shadowStarted:
	case <-time.After(time.Second):
		t.Fatal("expected async Shadow STT to start")
	}

	select {
	case corr := <-correctedCh:
		if corr["source"] != "stt_shadow_append" {
			t.Fatalf("expected source=stt_shadow_append, got %+v", corr)
		}
		if patched, _ := corr["patched_in_place"].(bool); !patched {
			t.Fatalf("expected patched_in_place=true on stt_shadow_append CORRECT, got %+v", corr)
		}
		if corr["original"] != "search for acme tool docks" || corr["text"] != "search for AcmeTool docs" {
			t.Fatalf("unexpected stt_corrected payload: %+v", corr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for async stt_corrected broadcast")
	}

	// Verify Safety UserIntent preserved the base goal + corrected clause (no
	// internal tags) and no observer transcript leaked [LIVE ASR CORRECTION].
	wantIntent := "Open the browser documentation page search for AcmeTool docs"
	if gotIntent := hub.currentUserIntent(); gotIntent != wantIntent {
		t.Fatalf("expected cumulative clean UserIntent=%q after async append patch, got %q", wantIntent, gotIntent)
	}
	transcriptMu.Lock()
	for _, txt := range seenTranscript {
		if strings.Contains(txt, "[LIVE ASR CORRECTION]") {
			transcriptMu.Unlock()
			t.Fatalf("observer transcript leaked internal correction tag: %q", txt)
		}
	}
	transcriptMu.Unlock()

	// Release Step 2 and verify Request 3 carries the [LIVE ASR CORRECTION] directive.
	close(releaseReq2)
	select {
	case body3 := <-req3Seen:
		if !strings.Contains(body3, "[LIVE ASR CORRECTION]") || !strings.Contains(body3, "search for AcmeTool docs") {
			t.Fatalf("expected Request 3 to contain LIVE ASR CORRECTION directive, got: %s", body3)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Planner Request 3 with LIVE ASR CORRECTION directive")
	}
}

func TestAsyncAppendSTTShadowNoiseAndStaleGuard(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "async-append-noise.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	now := time.Date(2026, 12, 18, 15, 30, 0, 0, time.UTC)
	hub, err := NewHub(HubConfig{
		Store:  st,
		Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
		Clock:  func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })

	ts := httptest.NewServer(hub.Handler())
	t.Cleanup(ts.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	obsConn, _, err := websocket.Dial(ctx, wsURL(ts.URL, "/ws"), nil)
	if err != nil {
		t.Fatalf("observer Dial: %v", err)
	}
	t.Cleanup(func() { _ = obsConn.CloseNow() })

	eventsCh := make(chan map[string]any, 16)
	go func() {
		for {
			_, raw, rerr := obsConn.Read(ctx)
			if rerr != nil {
				return
			}
			var m map[string]any
			if json.Unmarshal(raw, &m) == nil {
				eventsCh <- m
			}
		}
	}()

	// Wait for the initial "ready" frame so the observer is guaranteed to be
	// registered in hub.observers before launchAsyncAppendSTTShadow broadcasts.
	readyDeadline := time.After(2 * time.Second)
	for {
		select {
		case ev := <-eventsCh:
			if ev["type"] == "ready" {
				goto observerReady
			}
		case <-readyDeadline:
			t.Fatal("timed out waiting for observer ready frame")
		}
	}
observerReady:

	// 1. NOISE verdict broadcasts ambient_ignored (source=stt_shadow_append).
	hub.appendSTTShadowPCM(makeTonePCM16k(time.Second, 1500))
	wavBytes, pcmBytes := hub.snapshotAppendSTTShadowAudio()
	if len(wavBytes) == 0 || pcmBytes < sttShadowMinAudioB {
		t.Fatalf("expected valid WAV snapshot, got wav=%d pcm=%d", len(wavBytes), pcmBytes)
	}

	hub.sttShadowMu.Lock()
	hub.sttShadowVerifyFn = func(_ context.Context, _ []byte, _ string, _ []string) (sttShadowVerdict, error) {
		return sttShadowVerdict{Verdict: "NOISE"}, nil
	}
	hub.sttShadowMu.Unlock()

	hub.launchAsyncAppendSTTShadow(
		1,
		hub.fastHandsTurnGen.Load(),
		nil,
		0,
		"phantom noise",
		"prior intent",
		false,
		wavBytes,
		pcmBytes,
	)

	deadline := time.After(2 * time.Second)
	foundNoise := false
	for !foundNoise {
		select {
		case ev := <-eventsCh:
			if ev["type"] == "ambient_ignored" && ev["source"] == "stt_shadow_append" &&
				ev["reason"] == "stt_shadow_noise" {
				foundNoise = true
			}
		case <-deadline:
			t.Fatal("timed out waiting for ambient_ignored from async stt_shadow_append NOISE")
		}
	}

	// 2. Stale sttShadowGen invalidates an in-flight async append shadow verdict.
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	hub.sttShadowMu.Lock()
	hub.sttShadowVerifyFn = func(_ context.Context, _ []byte, _ string, _ []string) (sttShadowVerdict, error) {
		started <- struct{}{}
		<-release
		return sttShadowVerdict{Verdict: "CORRECT", Text: "stale-correction"}, nil
	}
	hub.sttShadowMu.Unlock()

	hub.launchAsyncAppendSTTShadow(
		2,
		hub.fastHandsTurnGen.Load(),
		nil,
		0,
		"old follow up",
		"prior intent",
		false,
		wavBytes,
		pcmBytes,
	)
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for async append shadow verifyFn")
	}
	hub.sttShadowGen.Add(1)
	close(release)
	time.Sleep(50 * time.Millisecond)

	for {
		select {
		case ev := <-eventsCh:
			if ev["type"] == "stt_corrected" && ev["text"] == "stale-correction" {
				t.Fatalf("expected stale async append shadow verdict to be dropped, got %+v", ev)
			}
		default:
			return
		}
	}
}

func TestSTTShadowCorrectPatchesInPlaceAfterMutation(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "stt-shadow-patch-inplace.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	var (
		mutStep2Entered   = make(chan struct{}, 1)
		mutStep2Release   = make(chan struct{})
		mutStep2Canceled  atomic.Bool
		mutStep3BodyCh    = make(chan string, 1)
		unmutReq1Entered  = make(chan struct{}, 1)
		unmutReq1Canceled = make(chan struct{}, 1)
		unmutRestartedCh  = make(chan string, 1)
		partMode          atomic.Int32 // 0 = Part A (mutated), 1 = Part B (unmutated)
	)

	genaiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusOK)
			return
		}
		bodyBytes, _ := io.ReadAll(r.Body)
		bodyStr := string(bodyBytes)

		if !strings.Contains(r.URL.Path, "streamGenerateContent") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(
				[]byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"OK"}]},"finishReason":"STOP"}]}`),
			)
			return
		}
		var payload []byte
		if partMode.Load() == 0 {
			switch {
			case strings.Contains(bodyStr, "[LIVE ASR CORRECTION]"):
				select {
				case mutStep3BodyCh <- bodyStr:
				default:
				}
				payload = []byte(
					`{"candidates":[{"content":{"role":"model","parts":[{"text":"Corrected and done."}]},"finishReason":"STOP"}]}`,
				)
			case !strings.Contains(bodyStr, "functionResponse") && !strings.Contains(bodyStr, "function_response"):
				// Step 1: perform a mutating click so HasActiveMutations() becomes true.
				payload = []byte(
					`{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"run_js","args":{"code":"await click(200, 200);"}}}]},"finishReason":"STOP"}]}`,
				)
			default:
				// Step 2: pause while Shadow STT arrives and patches in-place.
				select {
				case mutStep2Entered <- struct{}{}:
				default:
				}
				select {
				case <-mutStep2Release:
				case <-r.Context().Done():
					select {
					case <-mutStep2Release:
					default:
						mutStep2Canceled.Store(true)
					}
					return
				}
				payload = []byte(
					`{"candidates":[{"content":{"role":"model","parts":[{"text":"Step 2 done."}]},"finishReason":"STOP"}]}`,
				)
			}
		} else {
			if strings.Contains(bodyStr, "Open AcmeTool billing") {
				select {
				case unmutRestartedCh <- bodyStr:
				default:
				}
				payload = []byte(
					`{"candidates":[{"content":{"role":"model","parts":[{"text":"Restarted done."}]},"finishReason":"STOP"}]}`,
				)
			} else {
				select {
				case unmutReq1Entered <- struct{}{}:
				default:
				}
				<-r.Context().Done()
				select {
				case unmutReq1Canceled <- struct{}{}:
				default:
				}
				return
			}
		}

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

	t.Setenv("GEMINI_API_KEY", "test-key")
	t.Setenv("GOOGLE_API_KEY", "test-key")
	t.Setenv("GOOGLE_GENAI_USE_VERTEXAI", "0")
	t.Setenv("GOOGLE_GEMINI_BASE_URL", genaiSrv.URL)
	t.Setenv("ADK_COMPUTER_USE_FAST_HANDS_RACE_LANES", "0")

	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	hub, err := NewHub(HubConfig{
		Store:  st,
		Safety: safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
		Clock:  func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() {
		select {
		case <-mutStep2Release:
		default:
			close(mutStep2Release)
		}
		_ = hub.Close()
	})

	ts := httptest.NewServer(hub.Handler())
	t.Cleanup(ts.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()

	// Observer WS to capture stt_corrected broadcasts.
	obsConn, _, err := websocket.Dial(ctx, wsURL(ts.URL, "/ws"), nil)
	if err != nil {
		t.Fatalf("observer Dial: %v", err)
	}
	t.Cleanup(func() { _ = obsConn.CloseNow() })

	correctedCh := make(chan map[string]any, 8)
	go func() {
		for {
			_, raw, rerr := obsConn.Read(ctx)
			if rerr != nil {
				return
			}
			var m map[string]any
			if json.Unmarshal(raw, &m) == nil && m["type"] == "stt_corrected" {
				correctedCh <- m
			}
		}
	}()

	const (
		hostID = "host-shadow-patch"
		secret = "secret-shadow-patch"
	)
	if _, err := st.SavePairedHost(hostID, "PatchMac", "darwin", secret); err != nil {
		t.Fatalf("SavePairedHost: %v", err)
	}
	hostWS, err := dialAndAuth(t, ctx, wsURL(ts.URL, "/host"), hostID, secret)
	if err != nil {
		t.Fatalf("dialAndAuth: %v", err)
	}
	defer func() { _ = hostWS.CloseNow() }()

	var frameSeq atomic.Int64
	frameSeq.Store(1)
	_, _ = hub.mailbox.Update(1, 640, 400, makeValidJPEG(t))

	// Fake host acks action commands immediately and pushes a fresh frame.
	go func() {
		for {
			_, raw, rerr := hostWS.Read(ctx)
			if rerr != nil {
				return
			}
			var msg map[string]any
			if json.Unmarshal(raw, &msg) != nil {
				continue
			}
			if msg["type"] == "request_frame" {
				_, _ = hub.mailbox.Update(frameSeq.Add(1), 640, 400, makeValidJPEG(t))
				continue
			}
			if msg["type"] == "action" {
				cmd, _ := msg["command"].(map[string]any)
				if id, _ := cmd["id"].(string); id != "" {
					_, _ = hub.mailbox.Update(frameSeq.Add(1), 640, 400, makeValidJPEG(t))
					ack, _ := json.Marshal(map[string]any{
						"type":      "action_ack",
						"action_id": id,
						"ok":        true,
					})
					_ = hostWS.Write(ctx, websocket.MessageText, ack)
				}
			}
		}
	}()

	// --- Part A: Turn already mutated -> Shadow STT CORRECT patches in-place ---
	hub.appendSTTShadowPCM(makeTonePCM16k(time.Second, 1500))
	hub.sttShadowMu.Lock()
	hub.sttShadowVerifyFn = func(_ context.Context, _ []byte, _ string, _ []string) (sttShadowVerdict, error) {
		return sttShadowVerdict{Verdict: "CORRECT", Text: "Open AcmeTool settings"}, nil
	}
	hub.sttShadowMu.Unlock()

	hub.startTurn(
		context.Background(),
		turnSpec{Origin: originUserFastHands, TurnSeq: 1, Text: "Open AcmoTool settings"},
	)

	select {
	case <-mutStep2Entered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Planner to reach Step 2 after mutating click")
	}
	if !hub.planner.HasActiveMutations() {
		t.Fatal("expected Planner.HasActiveMutations()=true after Step 1 click")
	}
	genBeforePatch := hub.fastHandsTurnGen.Load()

	hub.launchConcurrentSTTShadow(1, "Open AcmoTool settings", false, false, false)

	select {
	case ev := <-correctedCh:
		if patched, _ := ev["patched_in_place"].(bool); !patched {
			t.Fatalf("expected stt_corrected with patched_in_place=true, got %+v", ev)
		}
		if ev["original"] != "Open AcmoTool settings" || ev["text"] != "Open AcmeTool settings" {
			t.Fatalf("unexpected stt_corrected payload: %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for in-place stt_corrected broadcast")
	}

	if gotIntent := hub.currentUserIntent(); gotIntent != "Open AcmeTool settings" {
		t.Fatalf(
			"expected in-place Shadow STT patch to update UserIntent to %q, got %q",
			"Open AcmeTool settings",
			gotIntent,
		)
	}

	if gotGen := hub.fastHandsTurnGen.Load(); gotGen != genBeforePatch {
		t.Fatalf("expected in-place patch NOT to restart Planner (gen %d -> %d)", genBeforePatch, gotGen)
	}
	if mutStep2Canceled.Load() {
		t.Fatal("expected in-place patch NOT to cancel active Step 2")
	}

	// Release Step 2 -> Planner folds the patched correction into Step 3.
	close(mutStep2Release)
	select {
	case body3 := <-mutStep3BodyCh:
		if !strings.Contains(body3, "Open AcmeTool settings") {
			t.Fatalf("expected Step 3 to include corrected transcript, got: %s", body3)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Planner Step 3 with in-place LIVE ASR CORRECTION")
	}

	// Wait for Part A turn to finish cleanly before starting Part B.
	waitIdleDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(waitIdleDeadline) && hub.fastHandsActive.Load() > 0 {
		time.Sleep(10 * time.Millisecond)
	}

	// --- Part B: Unmutated turn -> Shadow STT CORRECT cancels and restarts cleanly ---
	partMode.Store(1)
	hub.appendSTTShadowPCM(makeTonePCM16k(time.Second, 1500))
	hub.sttShadowMu.Lock()
	hub.sttShadowVerifyFn = func(_ context.Context, _ []byte, _ string, _ []string) (sttShadowVerdict, error) {
		return sttShadowVerdict{Verdict: "CORRECT", Text: "Open AcmeTool billing"}, nil
	}
	hub.sttShadowMu.Unlock()

	hub.startTurn(
		context.Background(),
		turnSpec{Origin: originUserFastHands, TurnSeq: 2, Text: "Open AcmoTool billing"},
	)

	select {
	case <-unmutReq1Entered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for unmutated Step 1 to start")
	}
	if hub.planner.HasActiveMutations() {
		t.Fatal("expected HasActiveMutations()=false before any tool executed")
	}
	genBeforeRestart := hub.fastHandsTurnGen.Load()

	hub.launchConcurrentSTTShadow(2, "Open AcmoTool billing", false, false, false)

	select {
	case ev := <-correctedCh:
		if patched, _ := ev["patched_in_place"].(bool); patched {
			t.Fatalf("expected unmutated turn NOT to set patched_in_place=true, got %+v", ev)
		}
		if ev["text"] != "Open AcmeTool billing" {
			t.Fatalf("unexpected restart stt_corrected payload: %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for restart stt_corrected broadcast")
	}

	select {
	case <-unmutReq1Canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("expected unmutated Step 1 to be canceled on Shadow STT restart")
	}
	if gotGen := hub.fastHandsTurnGen.Load(); gotGen <= genBeforeRestart {
		t.Fatalf(
			"expected unmutated Shadow STT CORRECT to increment fastHandsTurnGen (%d -> %d)",
			genBeforeRestart,
			gotGen,
		)
	}
	select {
	case restartBody := <-unmutRestartedCh:
		if !strings.Contains(restartBody, "Open AcmeTool billing") {
			t.Fatalf("expected restarted Planner to receive corrected text, got: %s", restartBody)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for restarted Planner request")
	}
}

func TestAsyncAppendSTTShadowNoiseRetractsDirectiveAndRestoresIntent(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "async-append-retract.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	var (
		req1Started = make(chan struct{}, 1)
		releaseReq1 = make(chan struct{})
		phantomSeen atomic.Bool
	)
	genaiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusOK)
			return
		}
		bodyBytes, _ := io.ReadAll(r.Body)
		if strings.Contains(string(bodyBytes), "phantom background chatter") {
			phantomSeen.Store(true)
		}
		select {
		case req1Started <- struct{}{}:
		default:
		}
		select {
		case <-releaseReq1:
		case <-r.Context().Done():
			return
		}
		payload := []byte(
			`{"candidates":[{"content":{"role":"model","parts":[{"text":"Step done."}]},"finishReason":"STOP"}]}`,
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

	t.Setenv("GEMINI_API_KEY", "test-key")
	t.Setenv("GOOGLE_API_KEY", "test-key")
	t.Setenv("GOOGLE_GENAI_USE_VERTEXAI", "0")
	t.Setenv("GOOGLE_GEMINI_BASE_URL", genaiSrv.URL)
	t.Setenv("ADK_COMPUTER_USE_FAST_HANDS_RACE_LANES", "0")

	now := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	hub, err := NewHub(HubConfig{
		Store:  st,
		Safety: safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
		Clock:  func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() {
		select {
		case <-releaseReq1:
		default:
			close(releaseReq1)
		}
		_ = hub.Close()
	})
	_, _ = hub.mailbox.Update(1, 640, 400, makeValidJPEG(t))

	ts := httptest.NewServer(hub.Handler())
	t.Cleanup(ts.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()

	obsConn, _, err := websocket.Dial(ctx, wsURL(ts.URL, "/ws"), nil)
	if err != nil {
		t.Fatalf("observer Dial: %v", err)
	}
	t.Cleanup(func() { _ = obsConn.CloseNow() })

	eventsCh := make(chan map[string]any, 16)
	go func() {
		for {
			_, raw, rerr := obsConn.Read(ctx)
			if rerr != nil {
				return
			}
			var m map[string]any
			if json.Unmarshal(raw, &m) == nil {
				eventsCh <- m
			}
		}
	}()

	const (
		hostID = "host-retract"
		secret = "secret-retract"
	)
	if _, err := st.SavePairedHost(hostID, "RetractMac", "darwin", secret); err != nil {
		t.Fatalf("SavePairedHost: %v", err)
	}
	hostWS, err := dialAndAuth(t, ctx, wsURL(ts.URL, "/host"), hostID, secret)
	if err != nil {
		t.Fatalf("dialAndAuth: %v", err)
	}
	defer func() { _ = hostWS.CloseNow() }()
	go func() {
		for {
			if _, _, rerr := hostWS.Read(ctx); rerr != nil {
				return
			}
		}
	}()

	sess, err := live.Start(ctx, live.Config{
		FastHandsMode: true,
		FrameInterval: time.Hour,
		TimerTick:     time.Hour,
		LiveStarter: func(lctx context.Context, _ agent.Agent, _ agent.LiveRunConfig) (agent.LiveSession, iter.Seq2[*session.Event, error], error) {
			seq := func(yield func(*session.Event, error) bool) { <-lctx.Done() }
			return &noopLiveSession{sent: make(chan agent.LiveRequest, 16)}, seq, nil
		},
	})
	if err != nil {
		t.Fatalf("live.Start: %v", err)
	}
	defer func() { _ = sess.Close() }()
	hub.mu.Lock()
	hub.session = sess
	hub.mu.Unlock()

	hub.appendSTTShadowPCM(makeTonePCM16k(time.Second, 1500))
	hub.sttShadowMu.Lock()
	hub.sttShadowVerifyFn = func(_ context.Context, _ []byte, _ string, _ []string) (sttShadowVerdict, error) {
		return sttShadowVerdict{Verdict: "NOISE"}, nil
	}
	hub.sttShadowMu.Unlock()

	const baseGoal = "Open the browser documentation page"
	go hub.startTurn(context.Background(), turnSpec{Origin: originUserFastHands, TurnSeq: 1, Text: baseGoal})
	select {
	case <-req1Started:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Step 1 to start")
	}

	// Optimistically append a phantom noise utterance while Step 1 is in flight.
	turnSeq := sess.AdvanceVoiceTurnForTest()
	hub.routeVoiceTranscript(sess, turnSeq, "phantom background chatter")

	// Wait for NOISE verdict to retract the queued directive and emit ambient_ignored.
	deadline := time.After(2 * time.Second)
	for {
		select {
		case ev := <-eventsCh:
			if ev["type"] == "ambient_ignored" && ev["source"] == "stt_shadow_append" &&
				ev["reason"] == "stt_shadow_noise" {
				if retracted, _ := ev["retracted"].(bool); !retracted {
					t.Fatalf("expected NOISE event retracted=true, got %+v", ev)
				}
				goto noiseRetracted
			}
		case <-deadline:
			t.Fatal("timed out waiting for retracted ambient_ignored event")
		}
	}

noiseRetracted:
	// Prior Safety UserIntent must be restored cleanly after NOISE retraction.
	if gotIntent := hub.currentUserIntent(); gotIntent != baseGoal {
		t.Fatalf("expected prior UserIntent %q restored after NOISE retraction, got %q", baseGoal, gotIntent)
	}

	// Release Step 1; because the queued directive was retracted, Planner must
	// finish cleanly after Step 1 without ever running Step 2.
	close(releaseReq1)
	idleDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(idleDeadline) && hub.fastHandsActive.Load() > 0 {
		time.Sleep(10 * time.Millisecond)
	}
	if hub.fastHandsActive.Load() != 0 {
		t.Fatal("expected Planner turn to finish cleanly after Step 1")
	}
	if phantomSeen.Load() {
		t.Fatal("expected retracted NOISE directive NOT to reach Planner LLM request")
	}

	// Now verify a late CORRECT arriving after fastHandsActive == 0 does NOT broadcast stt_corrected.
	hub.appendSTTShadowPCM(makeTonePCM16k(time.Second, 1500))
	wavBytes, pcmBytes := hub.snapshotAppendSTTShadowAudio()
	lateDone := make(chan struct{}, 1)
	hub.sttShadowMu.Lock()
	hub.sttShadowVerifyFn = func(_ context.Context, _ []byte, _ string, _ []string) (sttShadowVerdict, error) {
		defer func() { lateDone <- struct{}{} }()
		return sttShadowVerdict{Verdict: "CORRECT", Text: "late correction after finish"}, nil
	}
	hub.sttShadowMu.Unlock()
	hub.launchAsyncAppendSTTShadow(
		turnSeq,
		hub.fastHandsTurnGen.Load(),
		nil,
		1,
		"old text",
		baseGoal,
		false,
		wavBytes,
		pcmBytes,
	)
	select {
	case <-lateDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for late shadow verifyFn")
	}
	time.Sleep(40 * time.Millisecond)
	for {
		select {
		case ev := <-eventsCh:
			if ev["type"] == "stt_corrected" {
				t.Fatalf("expected finished turn (fastHandsActive==0) NOT to broadcast stt_corrected, got %+v", ev)
			}
		default:
			return
		}
	}
}

func TestHandlePartialVoiceTranscriptCheckedSkipsWhenStaleUnderLock(t *testing.T) {
	t.Parallel()
	st, err := store.Open(filepath.Join(t.TempDir(), "partial-epoch-lock.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	hub, err := NewHub(HubConfig{
		Store:  st,
		Safety: safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer func() { _ = hub.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	sess, err := live.Start(ctx, live.Config{
		FastHandsMode: true,
		FrameInterval: time.Hour,
		TimerTick:     time.Hour,
		LiveStarter: func(lctx context.Context, _ agent.Agent, _ agent.LiveRunConfig) (agent.LiveSession, iter.Seq2[*session.Event, error], error) {
			seq := func(yield func(*session.Event, error) bool) { <-lctx.Done() }
			return &noopLiveSession{sent: make(chan agent.LiveRequest, 16)}, seq, nil
		},
	})
	if err != nil {
		t.Fatalf("live.Start: %v", err)
	}
	defer func() { _ = sess.Close() }()

	var stale atomic.Bool
	// Hold partialMu while another goroutine invokes handlePartialVoiceTranscriptChecked,
	// then flip stale=true before releasing partialMu — simulating final=true bumping
	// partialEpoch under partialMu while a partial worker is waiting on partialMu.
	hub.partialMu.Lock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		hub.handlePartialVoiceTranscriptChecked(sess, 1, "Open Google Chrome.", func() bool {
			return stale.Load()
		})
	}()
	time.Sleep(25 * time.Millisecond)
	stale.Store(true)
	hub.partialMu.Unlock()

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for handlePartialVoiceTranscriptChecked")
	}

	hub.partialMu.Lock()
	timerArmed := hub.partialSpec.decStreamTimer != nil || hub.partialSpec.stopTimer != nil
	gen := hub.partialSpec.decStreamGen + hub.partialSpec.stopGen
	hub.partialMu.Unlock()
	if timerArmed || gen != 0 {
		t.Fatalf(
			"expected stale partial under partialMu to return without arming timer or advancing gen (timerArmed=%v gen=%d)",
			timerArmed,
			gen,
		)
	}
}
