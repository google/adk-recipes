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
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/session"

	"github.com/google/adk-recipes/contrib/go/computer-use/internal/desktop"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/fastpath"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/live"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/safety"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/store"
)

// TestServerSessionSmokeRepro_20261217 reproduces two regressions from a
// synthetic multi-turn voice session:
//   - Raw Gemini Live OnInterrupted (triggered by ambient "Um" / "So")
//     canceling an active Planner turn mid-flight.
//   - Failed fastpath action (ok=false, status="error") still emitting a
//     misleading "Quick action · X ms" success toast.
func TestServerSessionSmokeRepro_20261217(t *testing.T) {
	st, err := store.Open(t.TempDir() + "/smoke-repro.db")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	t.Run("bug2_live_interrupted_does_not_cancel_active_planner", func(t *testing.T) {
		var (
			startedCh  = make(chan struct{}, 1)
			canceled   atomic.Bool
			completed  atomic.Bool
			finishedCh = make(chan struct{}, 1)
		)
		genaiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodHead {
				w.WriteHeader(http.StatusOK)
				return
			}
			_, _ = io.ReadAll(r.Body)
			select {
			case startedCh <- struct{}{}:
			default:
			}
			select {
			case <-time.After(180 * time.Millisecond):
				completed.Store(true)
			case <-r.Context().Done():
				if !completed.Load() {
					canceled.Store(true)
				}
				return
			}
			payload := []byte(
				`{"candidates":[{"content":{"role":"model","parts":[{"text":"Clicked Ontario."}]},"finishReason":"STOP"}]}`,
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
		t.Setenv("ADK_COMPUTER_USE_FAST_HANDS_RACE_LANES", "1")

		h, err := NewHub(HubConfig{
			Store:  st,
			Safety: safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
		})
		if err != nil {
			t.Fatalf("NewHub: %v", err)
		}
		defer func() { _ = h.Close() }()

		h.planner = live.NewPlanner(live.Config{
			Mailbox: h.mailbox,
			Settings: func() protocol.Settings {
				return protocol.DefaultSettings()
			},
			OnTranscript: func(role, text string, _ bool) {
				if role == "computer_use" && strings.Contains(text, "Clicked Ontario") {
					select {
					case finishedCh <- struct{}{}:
					default:
					}
				}
			},
		})
		_, _ = h.mailbox.Update(1, 640, 400, makeValidJPEG(t))

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		sess, err := live.Start(ctx, live.Config{
			FastHandsMode: true,
			FrameInterval: time.Hour,
			TimerTick:     time.Hour,
			OnInterrupted: func() {
				h.handleLiveInterrupted()
			},
			LiveStarter: func(lctx context.Context, _ agent.Agent, _ agent.LiveRunConfig) (agent.LiveSession, iter.Seq2[*session.Event, error], error) {
				seq := func(yield func(*session.Event, error) bool) {
					<-lctx.Done()
				}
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

		// Start an active Planner turn, then fire Live OnInterrupted (like "Um" / "So").
		go h.startTurn(
			context.Background(),
			turnSpec{Origin: originUserFastHands, TurnSeq: 1, Text: "Click on Ontario."},
		)

		select {
		case <-startedCh:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for Planner HTTP request to start")
		}

		// Simulate Gemini Live emitting raw interrupted on vocalized "Um" / "So".
		h.handleLiveInterrupted()

		select {
		case <-finishedCh:
		case <-time.After(2 * time.Second):
			t.Fatalf(
				"expected active Planner NOT to be canceled by raw Live OnInterrupted (canceled=%v completed=%v)",
				canceled.Load(),
				completed.Load(),
			)
		}
		if canceled.Load() {
			t.Fatal("expected active Planner HTTP context NOT to be canceled by ambient OnInterrupted")
		}
	})

	t.Run("bug8_failed_fastpath_does_not_emit_success_toast", func(t *testing.T) {
		h, err := NewHub(HubConfig{
			Store:  st,
			Safety: safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
		})
		if err != nil {
			t.Fatalf("NewHub: %v", err)
		}
		defer func() { _ = h.Close() }()

		// Capture broadcasted fastpath JSON events via a tiny test listener.
		ts := httptest.NewServer(h.Handler())
		defer ts.Close()
		wsBase := "ws" + strings.TrimPrefix(ts.URL, "http")
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		uiConn, _, err := websocket.Dial(ctx, wsBase+"/ws", nil)
		if err != nil {
			t.Fatalf("websocket.Dial /ws: %v", err)
		}
		defer func() { _ = uiConn.CloseNow() }()

		var (
			mu            sync.Mutex
			fastpathFrame map[string]any
			readyCh       = make(chan struct{}, 1)
			gotCh         = make(chan struct{}, 1)
		)
		go func() {
			for {
				_, data, rerr := uiConn.Read(ctx)
				if rerr != nil {
					return
				}
				var m map[string]any
				if json.Unmarshal(data, &m) != nil {
					continue
				}
				if m["type"] == "ready" {
					select {
					case readyCh <- struct{}{}:
					default:
					}
				}
				if m["type"] == "fastpath" {
					mu.Lock()
					fastpathFrame = m
					mu.Unlock()
					select {
					case gotCh <- struct{}{}:
					default:
					}
					return
				}
			}
		}()

		select {
		case <-readyCh:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for /ws ready frame")
		}

		// Emit telemetry for a FAILED fastpath action ("Okay, go back." ok=false status="error").
		hit := fastpath.Result{
			Kind:  fastpath.KindAction,
			Label: "go back",
			Action: protocol.ActionCommand{
				Kind: protocol.ActionHotkey,
				Args: map[string]any{"keys": []string{"cmd", "["}},
			},
		}
		h.emitDecisionsTelemetry(hit, "Okay, go back.", false, "error", time.Now(), map[string]any{
			"source":       "decisions_router",
			"quick_action": "browser_back",
			"error":        "Action aborted: yielded to user input.",
		})

		select {
		case <-gotCh:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for fastpath event")
		}
		mu.Lock()
		frame := fastpathFrame
		mu.Unlock()
		if toast, _ := frame["toast"].(string); toast != "" {
			t.Fatalf(
				"expected failed fastpath (ok=false) NOT to emit success toast, got toast=%q frame=%+v",
				toast,
				frame,
			)
		}
	})

	t.Run("bug10_fastpath_decisions_click_clears_stale_unpinned_overlays", func(t *testing.T) {
		h, err := NewHub(HubConfig{
			Store:  st,
			Safety: safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
		})
		if err != nil {
			t.Fatalf("NewHub: %v", err)
		}
		defer func() { _ = h.Close() }()

		// Seed both a stale unpinned annotation and a pinned card.
		_, _ = h.overlays.AddAnnotation(protocol.Annotation{
			ID:    "stale-1",
			Kind:  protocol.AnnotationBox,
			X:     100,
			Y:     100,
			W:     80,
			H:     30,
			Label: "Old hint",
			TTLS:  60,
		})
		_, _ = h.overlays.ShowCard(protocol.OverlayCard{
			ID:     "pinned-1",
			Title:  "Pinned note",
			Pinned: true,
			TTLS:   60,
		})
		h.desktop.ApplyControlsSnapshot("Chrome", []desktop.Control{{
			ID:    1,
			Role:  "AXLink",
			Label: "Mercury (planet)",
			X:     320,
			Y:     240,
			W:     120,
			H:     24,
		}}, nil, "", "")

		h.handleFastpathMatch(context.Background(), &hostConn{platform: "darwin"}, fastpath.Result{
			Kind:  fastpath.KindClickNumber,
			Ref:   1,
			Label: "Mercury (planet)",
		}, "Click on Mercury (planet).", time.Now())

		snap := h.overlays.Snapshot()
		if len(snap.Annotations) != 0 {
			t.Fatalf("expected stale unpinned annotation cleared on fastpath click, got %+v", snap.Annotations)
		}
		if len(snap.Cards) != 1 || snap.Cards[0].ID != "pinned-1" {
			t.Fatalf("expected pinned card preserved on fastpath click, got %+v", snap.Cards)
		}
	})

	t.Run("bugA_speculative_partial_does_not_cancel_active_turn", func(t *testing.T) {
		var (
			startedCh  = make(chan struct{}, 1)
			releaseCh  = make(chan struct{})
			canceled   atomic.Bool
			finishedCh = make(chan struct{}, 1)
		)
		genaiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodHead {
				w.WriteHeader(http.StatusOK)
				return
			}
			_, _ = io.ReadAll(r.Body)
			select {
			case startedCh <- struct{}{}:
			default:
			}
			select {
			case <-releaseCh:
			case <-r.Context().Done():
				canceled.Store(true)
				return
			}
			payload := []byte(
				`{"candidates":[{"content":{"role":"model","parts":[{"text":"Done drawing."}]},"finishReason":"STOP"}]}`,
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

		decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"answers": map[string]any{
					"quick_action": map[string]any{
						"choice":        fastpath.QuickActionNeedsFullAgent,
						"probabilities": map[string]any{fastpath.QuickActionNeedsFullAgent: 0.96},
					},
					"is_point_only":            map[string]any{"probabilities": map[string]any{"true": 0.01}},
					"is_question_only":         map[string]any{"probabilities": map[string]any{"true": 0.01}},
					"is_non_action_reaction":   map[string]any{"probabilities": map[string]any{"true": 0.01}},
					"is_directed_at_assistant": map[string]any{"probabilities": map[string]any{"true": 0.96}},
					"is_risky":                 map[string]any{"probabilities": map[string]any{"true": 0.01}},
					"needs_deep_reasoning":     map[string]any{"probabilities": map[string]any{"true": 0.92}},
				},
			})
		}))
		defer decSrv.Close()

		t.Setenv("GEMINI_API_KEY", "test-key")
		t.Setenv("GOOGLE_API_KEY", "test-key")
		t.Setenv("GOOGLE_GENAI_USE_VERTEXAI", "0")
		t.Setenv("GOOGLE_GEMINI_BASE_URL", genaiSrv.URL)
		t.Setenv("ADK_COMPUTER_USE_FAST_HANDS_RACE_LANES", "1")

		router := fastpath.NewDecisionsRouter(fastpath.DecisionsRouterConfig{
			Endpoint:   decSrv.URL,
			APIKey:     "test-key",
			Timeout:    time.Second,
			HTTPClient: decSrv.Client(),
		})
		h, err := NewHub(HubConfig{
			Store:           st,
			Safety:          safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
			DecisionsRouter: router,
		})
		if err != nil {
			t.Fatalf("NewHub: %v", err)
		}
		defer func() { _ = h.Close() }()

		h.planner = live.NewPlanner(live.Config{
			Mailbox: h.mailbox,
			Settings: func() protocol.Settings {
				return protocol.DefaultSettings()
			},
			OnTranscript: func(role, text string, _ bool) {
				if role == "computer_use" && strings.Contains(text, "Done drawing") {
					select {
					case finishedCh <- struct{}{}:
					default:
					}
				}
			},
		})
		_, _ = h.mailbox.Update(1, 640, 400, makeValidJPEG(t))

		ts := httptest.NewServer(h.Handler())
		defer ts.Close()
		wsBase := "ws" + strings.TrimPrefix(ts.URL, "http")
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		if _, err := st.SavePairedHost("host-spec-append", "Mac", "darwin", "secret-spec-append"); err != nil {
			t.Fatalf("SavePairedHost: %v", err)
		}
		hostWS, err := dialAndAuth(t, ctx, wsBase+"/host", "host-spec-append", "secret-spec-append")
		if err != nil {
			t.Fatalf("dialAndAuth /host: %v", err)
		}
		defer func() { _ = hostWS.CloseNow() }()
		go func() {
			for {
				if _, _, rerr := hostWS.Read(ctx); rerr != nil {
					return
				}
			}
		}()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			h.mu.RLock()
			connected := h.host != nil
			h.mu.RUnlock()
			if connected {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}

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

		// Start an active drawing turn.
		go h.startTurn(
			context.Background(),
			turnSpec{
				Origin:        originUserFastHands,
				TurnSeq:       1,
				Text:          "Draw a box for the orbital probe.",
				DeepReasoning: true,
			},
		)
		select {
		case <-startedCh:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for active Planner turn to start")
		}

		// Simulate a partial transcript arriving mid-turn while an active Planner
		// turn is executing. It MUST NOT cancel the active turn.
		h.handlePartialVoiceTranscript(sess, 0, "And add a telemetry link.")
		time.Sleep(120 * time.Millisecond)

		if canceled.Load() {
			close(releaseCh)
			t.Fatal("expected speculative_partial_launch NOT to cancel an active Planner turn")
		}

		// A filler/noise partial or cross-turn partial arriving while a speculative
		// turn is active MUST NOT cancel the active turn.
		h.handlePartialVoiceTranscript(sess, 0, "um")
		h.handlePartialVoiceTranscript(sess, 2, "Now add another node.")
		time.Sleep(60 * time.Millisecond)
		if canceled.Load() {
			close(releaseCh)
			t.Fatal("expected filler or cross-turn partial NOT to cancel active turn")
		}

		close(releaseCh)
		select {
		case <-finishedCh:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for active turn to complete")
		}
	})

	t.Run("concurrent_continuous_monologue_never_drops_clauses_when_turnseq_advances", func(t *testing.T) {
		var decDelay atomic.Int64
		decDelay.Store(80)
		var cancelReplaceFlag atomic.Bool
		decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if d := decDelay.Load(); d > 0 {
				time.Sleep(time.Duration(d) * time.Millisecond)
			}
			status := "act_now"
			if cancelReplaceFlag.Load() {
				status = "replace_active"
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(
				[]byte(
					`{"answers":{"chunk_status":{"choice":"` + status + `","probabilities":{"` + status + `":0.97}},"action_kind":{"choice":"escalate_helium","probabilities":{"escalate_helium":0.95}},"is_risky":{"probabilities":{"true":0.01}},"needs_deep_reasoning":{"probabilities":{"true":0.90}}}}`,
				),
			)
		}))
		defer decSrv.Close()

		router := fastpath.NewDecisionsRouter(fastpath.DecisionsRouterConfig{
			Endpoint:   decSrv.URL,
			APIKey:     "test-key",
			Timeout:    time.Second,
			HTTPClient: decSrv.Client(),
		})
		h, err := NewHub(HubConfig{
			Store:           st,
			Safety:          safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
			DecisionsRouter: router,
		})
		if err != nil {
			t.Fatalf("NewHub: %v", err)
		}
		defer func() { _ = h.Close() }()

		var (
			turnStarts atomic.Int32
			canceled   atomic.Bool
			releaseCh  = make(chan struct{})
			startedCh  = make(chan struct{}, 4)
		)
		genaiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodHead {
				w.WriteHeader(http.StatusOK)
				return
			}
			turnStarts.Add(1)
			select {
			case startedCh <- struct{}{}:
			default:
			}
			select {
			case <-r.Context().Done():
				canceled.Store(true)
				w.WriteHeader(http.StatusRequestTimeout)
				return
			case <-releaseCh:
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write(
				[]byte(
					`data: {"candidates":[{"content":{"role":"model","parts":[{"text":"Done."}]},"finishReason":"STOP"}]}` + "\n\n",
				),
			)
		}))
		defer genaiSrv.Close()
		defer func() {
			select {
			case <-releaseCh:
			default:
				close(releaseCh)
			}
		}()

		t.Setenv("ADK_COMPUTER_USE_FAST_HANDS", "1")
		t.Setenv("GOOGLE_GENAI_USE_VERTEXAI", "false")
		t.Setenv("GEMINI_API_KEY", "test-key")
		t.Setenv("GOOGLE_GEMINI_BASE_URL", genaiSrv.URL)

		h.planner = live.NewPlanner(live.Config{
			Mailbox: h.mailbox,
			Settings: func() protocol.Settings {
				return protocol.DefaultSettings()
			},
		})
		_, _ = h.mailbox.Update(1, 640, 400, makeValidJPEG(t))
		ts := httptest.NewServer(h.Handler())
		defer ts.Close()
		wsBase := "ws" + strings.TrimPrefix(ts.URL, "http")
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := st.SavePairedHost("h-mono", "Mac", "darwin", "sec-mono"); err != nil {
			t.Fatalf("SavePairedHost: %v", err)
		}
		hc, err := dialAndAuth(t, ctx, wsBase+"/host", "h-mono", "sec-mono")
		if err != nil {
			t.Fatalf("dialAndAuth: %v", err)
		}
		defer func() { _ = hc.CloseNow() }()
		go func() {
			for {
				if _, _, rerr := hc.Read(ctx); rerr != nil {
					return
				}
			}
		}()

		sess := h.ensureTestLiveSession(ctx)
		if sess == nil {
			t.Fatal("ensureTestLiveSession returned nil")
		}

		// Clause 1 starts routing (turnSeq=1), and BEFORE Decisions finishes, user
		// speaks Clause 2 (advancing sess.TurnSeq() to 2!). Clause 1 MUST NOT be
		// dropped — it must launch Planner, and Clause 2 must append concurrently!
		seq1 := sess.AdvanceVoiceTurnForTest()
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			h.routeVoiceTranscript(sess, seq1, "Draw a box for the API Gateway.")
		}()
		time.Sleep(25 * time.Millisecond)
		seq2 := sess.AdvanceVoiceTurnForTest() // user started next clause mid-Decisions!
		wg.Wait()

		select {
		case <-startedCh:
		case <-time.After(2 * time.Second):
			t.Fatal("expected Clause 1 to launch Planner even after TurnSeq advanced mid-Decisions")
		}

		// Now Clause 2 finishes routing while Planner is active -> MUST append without canceling!
		decDelay.Store(0)
		h.routeVoiceTranscript(sess, seq2, "And connect it to the Worker Pool.")
		if canceled.Load() {
			t.Fatal("expected additive Clause 2 NOT to cancel active Planner turn")
		}
		if active := h.fastHandsActive.Load(); active != 1 {
			t.Fatalf("expected 1 active Planner turn (Clause 2 appended, not restarted), got %d", active)
		}
		_ = turnStarts.Load()

		// Now an AI-classified cancel/replace (is_cancel_or_replace=true) MUST preempt immediately!
		cancelReplaceFlag.Store(true)
		seq3 := sess.AdvanceVoiceTurnForTest()
		h.routeVoiceTranscript(sess, seq3, "Scratch that, start over with a blank page.")
		deadline := time.Now().Add(2 * time.Second)
		var gotIntent string
		for time.Now().Before(deadline) {
			h.mu.RLock()
			gotIntent = h.lastUserIntent
			h.mu.RUnlock()
			if gotIntent == "Scratch that, start over with a blank page." {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if gotIntent != "Scratch that, start over with a blank page." {
			t.Fatalf(
				"expected AI is_cancel_or_replace=true utterance to preempt active Planner turn, got lastUserIntent=%q",
				gotIntent,
			)
		}
	})
}
