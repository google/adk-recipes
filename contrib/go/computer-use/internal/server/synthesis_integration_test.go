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

	"github.com/google/adk-recipes/contrib/go/computer-use/internal/decisions"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/fastpath"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/live"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/safety"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/store"
)

func TestSynthesisTurnCommitGateRejectionNoLeakAndSubsequentCommit(t *testing.T) {
	t.Parallel()
	st, err := store.Open(filepath.Join(t.TempDir(), "synth-gate-subsequent.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	var (
		turnPhase         atomic.Int32 // 1 = ambient reject, 2 = approve commit
		specClickAt999    atomic.Int32
		approvedClick420  atomic.Int32
		phase1StreamReady = make(chan struct{})
		phase1ReadyOnce   sync.Once
		phase2StreamReady = make(chan struct{})
		phase2ReadyOnce   sync.Once
		approvedClickCh   = make(chan struct{}, 1)
	)

	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if strings.Contains(string(raw), `"chunk_status"`) {
			readyCh := phase1StreamReady
			if turnPhase.Load() != 1 {
				readyCh = phase2StreamReady
			}
			select {
			case <-readyCh:
			case <-r.Context().Done():
				return
			case <-time.After(2 * time.Second):
			}
			time.Sleep(25 * time.Millisecond)
		}
		w.Header().Set("Content-Type", "application/json")
		if turnPhase.Load() == 1 {
			_, _ = w.Write([]byte(`{"answers":{` +
				`"chunk_status":{"choice":"ambient_ignore","probabilities":{"ambient_ignore":0.96}},` +
				`"action_kind":{"choice":"done","probabilities":{"done":0.95}},` +
				`"is_risky":{"probabilities":{"true":0.01}},` +
				`"needs_deep_reasoning":{"probabilities":{"true":0.02}}` +
				`}}`))
			return
		}
		_, _ = w.Write([]byte(`{"answers":{` +
			`"chunk_status":{"choice":"act_now","probabilities":{"act_now":0.97}},` +
			`"action_kind":{"choice":"escalate_helium","probabilities":{"escalate_helium":0.97}},` +
			`"is_risky":{"probabilities":{"true":0.01}},` +
			`"needs_deep_reasoning":{"probabilities":{"true":0.04}}` +
			`}}`))
	}))
	defer decSrv.Close()

	geminiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body := string(raw)
		var payload string
		if strings.Contains(body, `"functionResponse"`) {
			payload = `{"candidates":[{"content":{"role":"model","parts":[{"text":"Committed cleanly."}]},"finishReason":"STOP"}]}`
		} else if turnPhase.Load() == 1 {
			payload = `{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"run_js","args":{"code":"await click(999, 999);"}}}]},"finishReason":"STOP"}]}`
		} else {
			payload = `{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"run_js","args":{"code":"await click(420, 310);"}}}]},"finishReason":"STOP"}]}`
		}
		if strings.Contains(r.URL.Path, "streamGenerateContent") {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: " + payload + "\n\n"))
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
		} else {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(payload))
		}
		if !strings.Contains(body, `"functionResponse"`) {
			if turnPhase.Load() == 1 {
				phase1ReadyOnce.Do(func() { close(phase1StreamReady) })
			} else {
				phase2ReadyOnce.Do(func() { close(phase2StreamReady) })
			}
		}
	}))
	defer geminiSrv.Close()

	decClient := decisions.NewClient(decisions.Config{
		APIKey:     "test-key",
		Endpoint:   decSrv.URL,
		Timeout:    time.Second,
		HTTPClient: decSrv.Client(),
	})
	router := fastpath.NewDecisionsRouter(fastpath.DecisionsRouterConfig{
		Client:  decClient,
		Timeout: time.Second,
	})

	h, err := NewHub(HubConfig{
		Store:                   st,
		Safety:                  safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
		DecisionsRouter:         router,
		FastHandsOverride:       optStr("1"),
		SpeculativeTurnOverride: optStr("1"),
		STTShadowOverride:       optStr("0"),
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
		GenAIClient:     gClient,
		DecisionsClient: decClient,
		Mailbox:         h.mailbox,
		Executor:        h.executor,
		Overlays:        h.overlays,
		SessionContext:  h.sessionCtx,
	})
	_, _ = h.mailbox.Update(1, 1280, 720, makeValidJPEG(t))

	ts := httptest.NewServer(h.Handler())
	defer ts.Close()
	wsBase := "ws" + strings.TrimPrefix(ts.URL, "http")

	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()

	if _, err := st.SavePairedHost("h-synth-gate", "Mac", "darwin", "secret-synth-gate"); err != nil {
		t.Fatalf("SavePairedHost: %v", err)
	}
	hostConn, err := dialAndAuth(t, ctx, wsBase+"/host", "h-synth-gate", "secret-synth-gate")
	if err != nil {
		t.Fatalf("dialAndAuth /host: %v", err)
	}
	defer func() { _ = hostConn.CloseNow() }()

	go func() {
		var fseq atomic.Int64
		fseq.Store(1)
		for {
			_, raw, readErr := hostConn.Read(ctx)
			if readErr != nil {
				return
			}
			var msg map[string]any
			if json.Unmarshal(raw, &msg) != nil {
				continue
			}
			if msg["type"] == "request_frame" {
				_, _ = h.mailbox.Update(fseq.Add(1), 1280, 720, makeValidJPEG(t))
				continue
			}
			if msg["type"] != "action" {
				continue
			}
			cmd, _ := msg["command"].(map[string]any)
			id, _ := cmd["id"].(string)
			args, _ := cmd["args"].(map[string]any)
			if x, _ := args["x"].(float64); x == 999 {
				specClickAt999.Add(1)
			} else if x == 420 {
				approvedClick420.Add(1)
				select {
				case approvedClickCh <- struct{}{}:
				default:
				}
			}
			ack, _ := json.Marshal(map[string]any{
				"type":       "action_ack",
				"action_id":  id,
				"ok":         true,
				"latency_ms": 1.0,
			})
			_ = hostConn.Write(ctx, websocket.MessageText, ack)
		}
	}()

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
	h.mu.Lock()
	h.session = sess
	h.mu.Unlock()

	// Phase 1: ambient utterance launches speculative Step-0 which gets rejected at CommitGate.
	turnPhase.Store(1)
	_ = sess.SendUserText("The forecast looks sunny for our afternoon walk.")
	h.routeVoiceTranscript(sess, sess.TurnSeq(), "The forecast looks sunny for our afternoon walk.")
	time.Sleep(40 * time.Millisecond)

	if got := specClickAt999.Load(); got != 0 {
		t.Fatalf("expected 0 side-effect clicks from rejected speculative turn, got %d", got)
	}
	if h.Active() || h.ActiveCount() != 0 {
		t.Fatalf("expected TurnController idle after speculative rejection, snap=%+v", h.Snapshot())
	}

	// Phase 2: subsequent directed utterance promotes via CommitGate and commits cleanly.
	turnPhase.Store(2)
	_ = sess.SendUserText("Click the primary action button on screen.")
	h.routeVoiceTranscript(sess, sess.TurnSeq(), "Click the primary action button on screen.")

	select {
	case <-approvedClickCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for click from subsequent promoted turn")
	}

	deadline := time.Now().Add(2 * time.Second)
	for h.Active() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if h.Active() || h.ActiveCount() != 0 {
		t.Fatalf("expected TurnController idle after subsequent turn finished, snap=%+v", h.Snapshot())
	}
	if got := specClickAt999.Load(); got != 0 {
		t.Fatalf("expected rejected turn click count to stay 0, got %d", got)
	}
	if got := approvedClick420.Load(); got != 1 {
		t.Fatalf("expected 1 click from promoted turn, got %d", got)
	}
}

func TestSynthesisTurnControllerOptimisticAppendWithAsyncShadowNoiseAndCorrect(t *testing.T) {
	t.Parallel()
	st, err := store.Open(filepath.Join(t.TempDir(), "synth-opt-append.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(string(raw), `"stt_shadow_action"`) {
			_, _ = w.Write(
				[]byte(
					`{"answers":{"stt_shadow_action":{"choice":"patch_in_place","probabilities":{"patch_in_place":0.95}}}}`,
				),
			)
			return
		}
		_, _ = w.Write([]byte(`{"answers":{` +
			`"chunk_status":{"choice":"act_now","probabilities":{"act_now":0.97}},` +
			`"action_kind":{"choice":"escalate_helium","probabilities":{"escalate_helium":0.97}},` +
			`"is_risky":{"probabilities":{"true":0.01}},` +
			`"needs_deep_reasoning":{"probabilities":{"true":0.04}}` +
			`}}`))
	}))
	defer decSrv.Close()

	step1Started := make(chan struct{}, 1)
	releaseStep1 := make(chan struct{})
	step2BodyCh := make(chan string, 1)

	geminiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body := string(raw)
		if !strings.Contains(body, `"functionResponse"`) {
			select {
			case step1Started <- struct{}{}:
			default:
			}
			select {
			case <-releaseStep1:
			case <-r.Context().Done():
				return
			}
			payload := `{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"run_js","args":{"code":"await wait(10);"}}}]},"finishReason":"STOP"}]}`
			if strings.Contains(r.URL.Path, "streamGenerateContent") {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte("data: " + payload + "\n\n"))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(payload))
			return
		}
		select {
		case step2BodyCh <- body:
		default:
		}
		payload := `{"candidates":[{"content":{"role":"model","parts":[{"text":"Completed with corrected directive."}]},"finishReason":"STOP"}]}`
		if strings.Contains(r.URL.Path, "streamGenerateContent") {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: " + payload + "\n\n"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(payload))
	}))
	defer geminiSrv.Close()

	decClient := decisions.NewClient(decisions.Config{
		APIKey:     "test-key",
		Endpoint:   decSrv.URL,
		Timeout:    time.Second,
		HTTPClient: decSrv.Client(),
	})
	router := fastpath.NewDecisionsRouter(fastpath.DecisionsRouterConfig{
		Client:  decClient,
		Timeout: time.Second,
	})

	now := time.Now()
	h, err := NewHub(HubConfig{
		Store:                   st,
		Safety:                  safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
		DecisionsRouter:         router,
		Clock:                   func() time.Time { return now },
		FastHandsOverride:       optStr("1"),
		SpeculativeTurnOverride: optStr("0"),
		STTShadowOverride:       optStr("1"),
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
		GenAIClient:     gClient,
		DecisionsClient: decClient,
		Mailbox:         h.mailbox,
		Executor:        h.executor,
		SessionContext:  h.sessionCtx,
	})
	_, _ = h.mailbox.Update(1, 1280, 720, makeValidJPEG(t))

	ts := httptest.NewServer(h.Handler())
	defer ts.Close()
	wsBase := "ws" + strings.TrimPrefix(ts.URL, "http")

	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()

	if _, err := st.SavePairedHost("h-synth-app", "Mac", "darwin", "secret-synth-app"); err != nil {
		t.Fatalf("SavePairedHost: %v", err)
	}
	hostConn, err := dialAndAuth(t, ctx, wsBase+"/host", "h-synth-app", "secret-synth-app")
	if err != nil {
		t.Fatalf("dialAndAuth /host: %v", err)
	}
	defer func() { _ = hostConn.CloseNow() }()
	go func() {
		for {
			_, raw, readErr := hostConn.Read(ctx)
			if readErr != nil {
				return
			}
			var msg map[string]any
			if json.Unmarshal(raw, &msg) == nil && msg["type"] == "action" {
				if cmd, ok := msg["command"].(map[string]any); ok {
					id, _ := cmd["id"].(string)
					ack, _ := json.Marshal(map[string]any{
						"type":       "action_ack",
						"action_id":  id,
						"ok":         true,
						"latency_ms": 1.0,
					})
					_ = hostConn.Write(ctx, websocket.MessageText, ack)
				}
			}
		}
	}()

	obsConn, _, err := websocket.Dial(ctx, wsBase+"/ws", nil)
	if err != nil {
		t.Fatalf("dial /ws: %v", err)
	}
	defer func() { _ = obsConn.CloseNow() }()
	var (
		evMu sync.Mutex
		evs  []map[string]any
	)
	go func() {
		for {
			_, raw, readErr := obsConn.Read(ctx)
			if readErr != nil {
				return
			}
			var m map[string]any
			if json.Unmarshal(raw, &m) == nil {
				evMu.Lock()
				evs = append(evs, m)
				evMu.Unlock()
			}
		}
	}()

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
	h.mu.Lock()
	h.session = sess
	h.mu.Unlock()

	// Start active turn on TurnController (blocks inside step 1).
	const baseGoal = "Open the release dashboard."
	_ = sess.SendUserText(baseGoal)
	h.startTurn(context.Background(), turnSpec{Origin: originUserFastHands, TurnSeq: sess.TurnSeq(), Text: baseGoal})
	select {
	case <-step1Started:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for step 1")
	}
	if !h.Active() {
		t.Fatal("expected TurnController.Active()==true during active turn")
	}

	// 1. Optimistic mid-turn append that Shadow STT classifies as NOISE -> retracted & priorIntent restored.
	h.appendSTTShadowPCM(makeTonePCM16k(1000*time.Millisecond, 1500))
	releaseNoiseShadow := make(chan struct{})
	noiseShadowDone := make(chan struct{}, 1)
	h.sttShadowMu.Lock()
	h.sttShadowVerifyFn = func(sctx context.Context, _ []byte, _ string, _ []string) (sttShadowVerdict, error) {
		select {
		case <-releaseNoiseShadow:
		case <-sctx.Done():
			return sttShadowVerdict{}, sctx.Err()
		}
		defer func() { noiseShadowDone <- struct{}{} }()
		return sttShadowVerdict{Verdict: "NOISE"}, nil
	}
	h.sttShadowMu.Unlock()

	tNoise := time.Now()
	noiseSeq := sess.AdvanceVoiceTurnForTest()
	h.routeVoiceTranscript(sess, noiseSeq, "phantom tv chatter")
	elapsedNoise := time.Since(tNoise)
	close(releaseNoiseShadow)
	if elapsedNoise >= 120*time.Millisecond {
		t.Fatalf("expected 0ms optimistic append without waiting on gated shadow STT, got %v", elapsedNoise)
	}
	select {
	case <-noiseShadowDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for async NOISE shadow verdict")
	}
	time.Sleep(30 * time.Millisecond)
	if gotIntent := h.currentUserIntent(); gotIntent != baseGoal {
		t.Fatalf("expected NOISE retraction to restore priorIntent %q, got %q", baseGoal, gotIntent)
	}

	// 2. Optimistic mid-turn append that Shadow STT classifies as CORRECT -> patched in-place cleanly.
	h.appendSTTShadowPCM(makeTonePCM16k(1000*time.Millisecond, 1500))
	releaseCorrShadow := make(chan struct{})
	corrShadowDone := make(chan struct{}, 1)
	h.sttShadowMu.Lock()
	h.sttShadowVerifyFn = func(sctx context.Context, _ []byte, _ string, _ []string) (sttShadowVerdict, error) {
		select {
		case <-releaseCorrShadow:
		case <-sctx.Done():
			return sttShadowVerdict{}, sctx.Err()
		}
		defer func() { corrShadowDone <- struct{}{} }()
		return sttShadowVerdict{Verdict: "CORRECT", Text: "also open AcmeTool docs"}, nil
	}
	h.sttShadowMu.Unlock()

	tCorr := time.Now()
	corrSeq := sess.AdvanceVoiceTurnForTest()
	h.routeVoiceTranscript(sess, corrSeq, "also open acme tool docks")
	elapsedCorr := time.Since(tCorr)
	close(releaseCorrShadow)
	if elapsedCorr >= 120*time.Millisecond {
		t.Fatalf("expected 0ms optimistic append without waiting on gated shadow STT, got %v", elapsedCorr)
	}
	select {
	case <-corrShadowDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for async CORRECT shadow verdict")
	}
	time.Sleep(30 * time.Millisecond)

	gotIntent := h.currentUserIntent()
	if !strings.Contains(gotIntent, "also open AcmeTool docs") || strings.Contains(gotIntent, "[LIVE ASR CORRECTION]") {
		t.Fatalf("expected clean patched UserIntent without internal tags, got %q", gotIntent)
	}

	// Release step 1 and verify step 2 sees corrected directive and NOT retracted noise.
	close(releaseStep1)
	select {
	case body := <-step2BodyCh:
		if strings.Contains(body, "phantom tv chatter") {
			t.Fatalf("expected retracted NOISE directive to be absent from step 2 prompt, got %s", body)
		}
		if !strings.Contains(body, "also open AcmeTool docs") {
			t.Fatalf("expected patched CORRECT directive in step 2 prompt, got %s", body)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for step 2 LLM request")
	}

	deadline := time.Now().Add(2 * time.Second)
	for h.Active() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if h.Active() {
		t.Fatal("expected TurnController idle after turn finished")
	}

	evMu.Lock()
	var sawNoiseRetracted, sawPatchedCorrect bool
	for _, m := range evs {
		if m["type"] == "ambient_ignored" && m["source"] == "stt_shadow_append" && m["retracted"] == true {
			sawNoiseRetracted = true
		}
		if m["type"] == "stt_corrected" && m["source"] == "stt_shadow_append" && m["patched_in_place"] == true {
			sawPatchedCorrect = true
		}
	}
	evMu.Unlock()
	if !sawNoiseRetracted {
		t.Fatal("expected observer broadcast ambient_ignored(source=stt_shadow_append, retracted=true)")
	}
	if !sawPatchedCorrect {
		t.Fatal("expected observer broadcast stt_corrected(source=stt_shadow_append, patched_in_place=true)")
	}
}
