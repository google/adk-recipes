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
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/jscanvas"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/live"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/safety"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/store"
)

func newWave2BTestLiveSession(t *testing.T) *live.Session {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	enabled := true
	sess, err := live.Start(ctx, live.Config{
		FastHandsMode: true,
		FrameInterval: time.Hour,
		TimerTick:     time.Hour,
		FunnelConfig:  &live.FunnelConfig{Enabled: &enabled},
		LiveStarter: func(lctx context.Context, _ agent.Agent, _ agent.LiveRunConfig) (agent.LiveSession, iter.Seq2[*session.Event, error], error) {
			seq := func(yield func(*session.Event, error) bool) { <-lctx.Done() }
			return &noopLiveSession{sent: make(chan agent.LiveRequest, 16)}, seq, nil
		},
	})
	if err != nil {
		t.Fatalf("live.Start: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	return sess
}

func TestWave2BSlice1C1MonotonicIngressAndSupersededStaleGuard(t *testing.T) {
	t.Parallel()

	// 1. Concurrent BeginTurn assigns gen & id monotonically under tc.mu.
	t.Run("concurrent_begin_turn_monotonic_order", func(t *testing.T) {
		var tc TurnController
		var wg sync.WaitGroup
		const n = 32
		leases := make([]TurnLease, n)
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				l, _ := tc.BeginTurn(uint64(idx+1), "turn", context.Background(), time.Second, true, nil)
				leases[idx] = l
			}(i)
		}
		wg.Wait()
		seenID := make(map[uint64]bool, n)
		for _, l := range leases {
			if l.TurnID() == 0 || l.Gen() == 0 || l.TurnID() != l.Gen() {
				t.Fatalf("expected matching monotonic TurnID/Gen, got id=%d gen=%d", l.TurnID(), l.Gen())
			}
			if seenID[l.TurnID()] {
				t.Fatalf("duplicate TurnID %d", l.TurnID())
			}
			seenID[l.TurnID()] = true
			l.Release()
		}
	})

	// 2. Older chokepoint utterance MUST return stale (false, true, 0) and NEVER
	// supersede a newer committed turn when it wakes up later.
	t.Run("older_ingress_never_kills_newer_committed_turn", func(t *testing.T) {
		olderInChokepoint := make(chan struct{})
		releaseOlder := make(chan struct{})
		decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			body := string(raw)
			if strings.Contains(body, "Older command") {
				close(olderInChokepoint)
				<-releaseOlder
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"answers": map[string]any{
					"chunk_status": map[string]any{
						"choice":        "act_now",
						"confidence":    0.96,
						"probabilities": map[string]float64{"act_now": 0.96},
					},
					"action_kind": map[string]any{
						"choice":        "escalate_helium",
						"confidence":    0.92,
						"probabilities": map[string]float64{"escalate_helium": 0.92},
					},
					"is_risky":             map[string]any{"noul": 0.01},
					"needs_deep_reasoning": map[string]any{"noul": 0.02},
					"needs_verbal_answer":  map[string]any{"noul": 0.01},
				},
			})
		}))
		defer decSrv.Close()

		st, err := store.Open(filepath.Join(t.TempDir(), "c1-stale.db"))
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		defer func() { _ = st.Close() }()

		decClient := decisions.NewClient(decisions.Config{Endpoint: decSrv.URL, APIKey: "k"})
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
		defer func() { _ = hub.Close() }()

		hc := &hostConn{hostID: "host-c1", platform: "darwin"}
		type resT struct {
			routed bool
			stale  bool
			gen    uint64
		}
		olderDone := make(chan resT, 1)
		go func() {
			routed, stale, gen := hub.routeViaSingleDecisionChokepointWithPartialGen(
				context.Background(), hc, nil, 0, hub.stopEpoch.Load(),
				"Older command please open notes", true, "voice_live", time.Now(),
				false, false, false, nil,
			)
			olderDone <- resT{routed, stale, gen}
		}()

		<-olderInChokepoint
		// Newer user turn commits while older utterance is still in Decisions chokepoint.
		newerLease, newerCtx := hub.BeginTurn(
			2,
			"Newer command",
			context.Background(),
			5*time.Second,
			true,
			nil,
		)
		defer newerLease.Release()
		close(releaseOlder)

		got := <-olderDone
		if got.routed || !got.stale || got.gen != 0 {
			t.Fatalf("expected stale older ingress (routed=false stale=true gen=0), got %+v", got)
		}
		if newerCtx.Err() != nil {
			t.Fatalf("older stale ingress canceled newer committed turn: %v", newerCtx.Err())
		}
		if hub.CurrentTurnID() != newerLease.TurnID() {
			t.Fatalf(
				"newer turn evicted: want TurnID=%d got=%d",
				newerLease.TurnID(),
				hub.CurrentTurnID(),
			)
		}
	})

	// 3. Newer utterance idle at entry re-reads activeRunning when an older user
	// turn commits first, and routes cleanly into startup append instead of replacing it.
	t.Run("newer_ingress_appends_when_older_turn_becomes_active", func(t *testing.T) {
		newerInChokepoint := make(chan struct{})
		releaseNewer := make(chan struct{})
		decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			if strings.Contains(string(raw), "also add the Q4 table") {
				close(newerInChokepoint)
				<-releaseNewer
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"answers": map[string]any{
					"chunk_status": map[string]any{
						"choice":        "act_now",
						"confidence":    0.96,
						"probabilities": map[string]float64{"act_now": 0.96},
					},
					"action_kind": map[string]any{
						"choice":        "escalate_helium",
						"confidence":    0.90,
						"probabilities": map[string]float64{"escalate_helium": 0.90},
					},
					"is_risky":             map[string]any{"noul": 0.01},
					"needs_deep_reasoning": map[string]any{"noul": 0.02},
					"needs_verbal_answer":  map[string]any{"noul": 0.01},
				},
			})
		}))
		defer decSrv.Close()

		st, err := store.Open(filepath.Join(t.TempDir(), "c1-append.db"))
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		defer func() { _ = st.Close() }()

		decClient := decisions.NewClient(decisions.Config{Endpoint: decSrv.URL, APIKey: "k"})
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
		defer func() { _ = hub.Close() }()

		// Allocate older ingressSeq BEFORE newer enters chokepoint.
		olderSeq := hub.NextIngressSeq()
		hc := &hostConn{hostID: "host-c1-app", platform: "darwin"}
		done := make(chan struct {
			routed bool
			stale  bool
			gen    uint64
		}, 1)
		go func() {
			r, s, g := hub.routeViaSingleDecisionChokepointWithPartialGen(
				context.Background(), hc, nil, 0, hub.stopEpoch.Load(),
				"also add the Q4 table", true, "voice_live", time.Now(),
				false, false, false, nil,
			)
			done <- struct {
				routed bool
				stale  bool
				gen    uint64
			}{r, s, g}
		}()

		<-newerInChokepoint
		// Older turn commits using its earlier ingressSeq with its TurnInbox immediately accepting appends.
		olderLease, olderCtx, ok := hub.TryBeginTurnForIngress(
			1,
			olderSeq,
			"Draft report",
			context.Background(),
			5*time.Second,
			true,
			nil,
		)
		if !ok {
			t.Fatal("expected older turn to commit")
		}
		defer olderLease.Release()
		close(releaseNewer)

		got := <-done
		if !got.routed || got.stale || got.gen != 0 {
			t.Fatalf("expected append (routed=true stale=false gen=0), got %+v", got)
		}
		if olderCtx.Err() != nil {
			t.Fatalf("newer follow-up should append instead of canceling older active turn: %v", olderCtx.Err())
		}
		appends := live.TurnDirectiveGoalTexts(olderLease.Inbox().Drain())
		if len(appends) != 1 || appends[0] != "also add the Q4 table" {
			t.Fatalf("expected queued inbox append, got %+v", appends)
		}
	})
}

func TestWave2BSlice1C2ExactCommittedGenForEarlySTT(t *testing.T) {
	t.Parallel()

	bgTurnStarted := make(chan struct{})
	releaseChokepoint := make(chan struct{})
	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-releaseChokepoint
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"answers": map[string]any{
				"chunk_status": map[string]any{
					"choice":        "ambient_ignore",
					"confidence":    0.95,
					"probabilities": map[string]float64{"ambient_ignore": 0.95},
				},
				"action_kind": map[string]any{
					"choice":        "done",
					"confidence":    0.95,
					"probabilities": map[string]float64{"done": 0.95},
				},
				"is_risky":             map[string]any{"noul": 0.01},
				"needs_deep_reasoning": map[string]any{"noul": 0.01},
				"needs_verbal_answer":  map[string]any{"noul": 0.01},
			},
		})
	}))
	defer decSrv.Close()

	st, err := store.Open(filepath.Join(t.TempDir(), "c2-early-stt.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	decClient := decisions.NewClient(decisions.Config{Endpoint: decSrv.URL, APIKey: "k"})
	router := fastpath.NewDecisionsRouter(fastpath.DecisionsRouterConfig{Client: decClient})
	hub, err := NewHub(HubConfig{
		Store:             st,
		Safety:            safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
		DecisionsRouter:   router,
		FastHandsOverride: optStr("1"),
		STTShadowOverride: optStr("1"),
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer func() { _ = hub.Close() }()
	hub.parallelSpecFlashOverride = optStr("0")

	// Seed STT shadow audio ring so earlySTT starts.
	pcm := make([]byte, 32000)
	for i := 0; i < len(pcm); i += 2 {
		pcm[i] = 0x00
		pcm[i+1] = 0x10
	}
	hub.appendSTTShadowPCM(pcm)

	var sttCommitted atomic.Int32
	hub.sttShadowMu.Lock()
	hub.sttShadowVerifyFn = func(_ context.Context, _ []byte, liveText string, _ []string) (sttShadowVerdict, error) {
		return classifySTTShadowTranscript(liveText, "A."), nil
	}
	hub.sttShadowCompareFn = func(_ context.Context, _, _ string, _ []string, _ bool) (sttShadowCorrectionAction, bool) {
		sttCommitted.Add(1)
		return sttShadowActionKeepLive, true
	}
	hub.sttShadowMu.Unlock()

	hub.mu.Lock()
	hub.host = &hostConn{hostID: "host-c2", platform: "darwin"}
	hub.mu.Unlock()
	sess := newWave2BTestLiveSession(t)
	hub.mu.Lock()
	hub.session = sess
	hub.mu.Unlock()

	done := make(chan struct{})
	go func() {
		defer close(done)
		hub.routeVoiceTranscript(sess, 1, "Pass me the coffee mug please")
	}()

	// While ambient utterance is inside chokepoint, bump CommittedTurnCount() via
	// an unrelated background watcher lease.
	go func() {
		time.Sleep(25 * time.Millisecond)
		if lease, _, ok := hub.TryBeginBackgroundTurn(
			0,
			"watcher_tick",
			context.Background(),
			time.Second,
			nil,
		); ok {
			lease.Release()
		}
		close(bgTurnStarted)
		close(releaseChokepoint)
	}()

	<-bgTurnStarted
	<-done
	time.Sleep(80 * time.Millisecond)

	if hub.CommittedTurnCount() == 0 {
		t.Fatal("expected background tick to have bumped CommittedTurnCount()")
	}
	// Verify ambient_ignored came ONLY from decision chokepoint (not stt_shadow).
	evts, _ := st.ListAudit(32, 0)
	for _, e := range evts {
		if e.Kind == "ambient_ignored" && e.Detail["source"] == "stt_shadow" {
			t.Fatalf("earlySTT must NOT commit when chokepoint returned committedGen=0, got audit=%+v", e)
		}
	}
	if sttCommitted.Load() != 0 {
		t.Fatalf("expected 0 sttShadowCompareFn calls for non-committed utterance, got %d", sttCommitted.Load())
	}
}

func TestWave2BSlice1I3MidFlightYieldAbortsAndSetsStateBeforeCancel(t *testing.T) {
	t.Parallel()

	// 1. M2: handleUserYield sets hostSafetyState="yielded" BEFORE canceling active turn.
	t.Run("yield_sets_state_before_cancel_active", func(t *testing.T) {
		st, err := store.Open(filepath.Join(t.TempDir(), "m2-yield.db"))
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

		lease, turnCtx := hub.BeginTurn(1, "active", context.Background(), 5*time.Second, true, nil)
		defer lease.Release()

		seenState := make(chan string, 1)
		go func() {
			<-turnCtx.Done()
			hub.mu.RLock()
			stVal := hub.hostSafetyState
			hub.mu.RUnlock()
			seenState <- stVal
		}()
		hub.handleUserYield("physical_mouse")
		if got := <-seenState; got != "yielded" {
			t.Fatalf("expected hostSafetyState==\"yielded\" before CancelActive wakes turnCtx, got %q", got)
		}
	})

	// 2. I3: mid-chokepoint handleUserYield returns (false, true, 0) and does NOT forward or auto-resume.
	t.Run("mid_chokepoint_yield_returns_stale_without_forwarding", func(t *testing.T) {
		var hubRef *Hub
		decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hubRef.handleUserYield("physical_mouse")
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"answers": map[string]any{
					"chunk_status": map[string]any{
						"choice":        "act_now",
						"confidence":    0.96,
						"probabilities": map[string]float64{"act_now": 0.96},
					},
					"action_kind": map[string]any{
						"choice":        "escalate_helium",
						"confidence":    0.92,
						"probabilities": map[string]float64{"escalate_helium": 0.92},
					},
					"is_risky":             map[string]any{"noul": 0.01},
					"needs_deep_reasoning": map[string]any{"noul": 0.01},
					"needs_verbal_answer":  map[string]any{"noul": 0.01},
				},
			})
		}))
		defer decSrv.Close()

		st, err := store.Open(filepath.Join(t.TempDir(), "i3-yield.db"))
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		defer func() { _ = st.Close() }()

		decClient := decisions.NewClient(decisions.Config{Endpoint: decSrv.URL, APIKey: "k"})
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
		defer func() { _ = hub.Close() }()
		hubRef = hub

		hc := &hostConn{hostID: "host-i3", platform: "darwin"}
		routed, stale, gen := hub.routeViaSingleDecisionChokepointWithPartialGen(
			context.Background(), hc, nil, 0, hub.stopEpoch.Load(),
			"Open Safari and search docs", true, "voice_live", time.Now(),
			false, false, false, nil,
		)
		if routed || !stale || gen != 0 {
			t.Fatalf("expected (false, true, 0) on mid-chokepoint yield, got (%v, %v, %d)", routed, stale, gen)
		}
		hub.mu.RLock()
		safetySt := hub.hostSafetyState
		hub.mu.RUnlock()
		if safetySt != "yielded" {
			t.Fatalf("expected hostSafetyState to remain \"yielded\" (no auto-resume), got %q", safetySt)
		}
	})
}

func TestWave2BSlice1I4SpecExitWaitsForBitmapAndChokepointRiskMax(t *testing.T) {
	t.Parallel()

	t.Run("spec_empty_exit_keeps_waiting_for_bitmap_and_sets_frame_hash", func(t *testing.T) {
		var bitmapDelay atomic.Bool
		bitmapDelay.Store(true)
		decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			body := string(raw)
			w.Header().Set("Content-Type", "application/json")
			if strings.Contains(body, `"chunk_status"`) {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"answers": map[string]any{
						"chunk_status": map[string]any{
							"choice":        "act_now",
							"confidence":    0.97,
							"probabilities": map[string]float64{"act_now": 0.97},
						},
						"action_kind": map[string]any{
							"choice":        "escalate_helium",
							"confidence":    0.93,
							"probabilities": map[string]float64{"escalate_helium": 0.93},
						},
						"is_risky":             map[string]any{"noul": 0.01},
						"needs_deep_reasoning": map[string]any{"noul": 0.02},
						"needs_verbal_answer":  map[string]any{"noul": 0.01},
					},
				})
				return
			}
			// Bitmap 32x20 prediction takes 120ms (longer than fast failing specFlash).
			if bitmapDelay.Load() {
				time.Sleep(120 * time.Millisecond)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"answers": map[string]any{
					"kind": map[string]any{
						"choice":        "click_target",
						"probabilities": map[string]float64{"click_target": 0.96},
					},
					"is_risky": map[string]any{"noul": 0.01},
					"col":      map[string]any{"choice": "16", "probabilities": map[string]float64{"16": 0.93}},
					"row":      map[string]any{"choice": "10", "probabilities": map[string]float64{"10": 0.92}},
				},
			})
		}))
		defer decSrv.Close()

		// Fake LLM server returns immediate 500 error so specFlash exits immediately!
		errLLMSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "simulated spec error", http.StatusInternalServerError)
		}))
		defer errLLMSrv.Close()

		st, err := store.Open(filepath.Join(t.TempDir(), "i4-bitmap.db"))
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		defer func() { _ = st.Close() }()

		const localID = "host-i4-bm"
		const localSecret = "host-i4-bm-secret-0123456789abcdef"
		decClient := decisions.NewClient(decisions.Config{Endpoint: decSrv.URL, APIKey: "k"})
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
		defer func() { _ = hub.Close() }()

		ts := httptest.NewServer(hub.Handler())
		defer ts.Close()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		hostWS, err := dialAndAuth(t, ctx, wsURL(ts.URL, "/host"), localID, localSecret)
		if err != nil {
			t.Fatalf("dialAndAuth: %v", err)
		}
		defer func() { _ = hostWS.CloseNow() }()

		var clicks atomic.Int32
		go func() {
			for {
				_, raw, err := hostWS.Read(ctx)
				if err != nil {
					return
				}
				var msg map[string]any
				if json.Unmarshal(raw, &msg) != nil || msg["type"] != "action" {
					continue
				}
				cmd, _ := msg["command"].(map[string]any)
				id, _ := cmd["id"].(string)
				if cmd["kind"] == string(protocol.ActionClick) {
					clicks.Add(1)
				}
				ack, _ := json.Marshal(
					map[string]any{"type": "action_ack", "action_id": id, "ok": true, "latency_ms": 1.0},
				)
				_ = hostWS.Write(ctx, websocket.MessageText, ack)
			}
		}()

		if _, err := hub.mailbox.Update(1, 1280, 800, makeDistinctPatternJPEG(t, 0)); err != nil {
			t.Fatalf("mailbox.Update: %v", err)
		}
		waitForCondition(t, 2*time.Second, "host connected", func() bool {
			hub.mu.RLock()
			defer hub.mu.RUnlock()
			return hub.host != nil
		})
		hub.mu.RLock()
		hc := hub.host
		hub.mu.RUnlock()

		// Even though specFlash exits immediately with error (no valid API key/backend),
		// chokepoint MUST keep waiting for bitmapDoneCh and execute the bitmap click!
		routed, stale, gen := hub.routeViaSingleDecisionChokepointWithPartialGen(
			ctx, hc, nil, 0, hub.stopEpoch.Load(),
			"Click the blue circle.", true, "voice_stt", time.Now(),
			false, false, false, nil,
		)
		if !routed || stale || gen == 0 {
			t.Fatalf("expected routed=true stale=false gen>0, got routed=%v stale=%v gen=%d", routed, stale, gen)
		}
		if got := clicks.Load(); got != 1 {
			t.Fatalf("expected bitmap click to win despite fast specFlash exit, got %d click(s)", got)
		}
	})

	t.Run("chokepoint_risk_0.25_blocks_bitmapWon_even_if_bitmap_risk_low", func(t *testing.T) {
		decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			body := string(raw)
			w.Header().Set("Content-Type", "application/json")
			if strings.Contains(body, `"chunk_status"`) {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"answers": map[string]any{
						"chunk_status": map[string]any{
							"choice":        "act_now",
							"confidence":    0.97,
							"probabilities": map[string]float64{"act_now": 0.97},
						},
						"action_kind": map[string]any{
							"choice":        "escalate_helium",
							"confidence":    0.93,
							"probabilities": map[string]float64{"escalate_helium": 0.93},
						},
						"is_risky":             map[string]any{"noul": 0.25}, // >= BitmapClickMaxRiskProb (0.12)
						"needs_deep_reasoning": map[string]any{"noul": 0.02},
						"needs_verbal_answer":  map[string]any{"noul": 0.01},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"answers": map[string]any{
					"kind": map[string]any{
						"choice":        "click_target",
						"probabilities": map[string]float64{"click_target": 0.96},
					},
					"is_risky": map[string]any{
						"noul": 0.01,
					}, // low bitmap risk alone must NOT override chokepoint risk=0.25!
					"col": map[string]any{"choice": "16", "probabilities": map[string]float64{"16": 0.95}},
					"row": map[string]any{"choice": "10", "probabilities": map[string]float64{"10": 0.95}},
				},
			})
		}))
		defer decSrv.Close()

		st, err := store.Open(filepath.Join(t.TempDir(), "c1-riskmax.db"))
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		defer func() { _ = st.Close() }()

		const localID = "host-riskmax"
		const localSecret = "host-riskmax-secret-0123456789ab"
		decClient := decisions.NewClient(decisions.Config{Endpoint: decSrv.URL, APIKey: "k"})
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
		defer func() { _ = hub.Close() }()

		ts := httptest.NewServer(hub.Handler())
		defer ts.Close()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		hostWS, err := dialAndAuth(t, ctx, wsURL(ts.URL, "/host"), localID, localSecret)
		if err != nil {
			t.Fatalf("dialAndAuth: %v", err)
		}
		defer func() { _ = hostWS.CloseNow() }()

		var clicks atomic.Int32
		go func() {
			for {
				_, raw, err := hostWS.Read(ctx)
				if err != nil {
					return
				}
				var msg map[string]any
				if json.Unmarshal(raw, &msg) != nil || msg["type"] != "action" {
					continue
				}
				cmd, _ := msg["command"].(map[string]any)
				id, _ := cmd["id"].(string)
				if cmd["kind"] == string(protocol.ActionClick) {
					clicks.Add(1)
				}
				ack, _ := json.Marshal(
					map[string]any{"type": "action_ack", "action_id": id, "ok": true, "latency_ms": 1.0},
				)
				_ = hostWS.Write(ctx, websocket.MessageText, ack)
			}
		}()

		if _, err := hub.mailbox.Update(1, 1280, 800, makeDistinctPatternJPEG(t, 0)); err != nil {
			t.Fatalf("mailbox.Update: %v", err)
		}
		waitForCondition(t, 2*time.Second, "host connected", func() bool {
			hub.mu.RLock()
			defer hub.mu.RUnlock()
			return hub.host != nil
		})
		hub.mu.RLock()
		hc := hub.host
		hub.mu.RUnlock()

		_, _, _ = hub.routeViaSingleDecisionChokepointWithPartialGen(
			ctx, hc, nil, 0, hub.stopEpoch.Load(),
			"Click delete button", true, "voice_stt", time.Now(),
			false, false, false, nil,
		)
		if got := clicks.Load(); got != 0 {
			t.Fatalf("chokepoint RiskyProb=0.25 must block bitmapWon click, got %d click(s)", got)
		}
	})
}

func TestWave2BSlice1I2StopEpochAndStoppedWorkflowGuard(t *testing.T) {
	t.Parallel()
	st, err := store.Open(filepath.Join(t.TempDir(), "i2-stop.db"))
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

	hc := &hostConn{hostID: "host-i2", platform: "darwin"}
	hub.mu.Lock()
	hub.host = hc
	hub.hostSafetyState = "stopped"
	hub.mu.Unlock()

	// R1: Pre-existing "stopped" from an earlier HUD/menu Stop MUST NOT permanently
	// lock out subsequent explicit user commands; prepareExternalWorkflowTurn clears
	// hostSafetyState -> "active" and succeeds.
	pt, err := hub.prepareExternalWorkflowTurn(context.Background(), "Open Notes")
	if err != nil {
		t.Fatalf("expected prepareExternalWorkflowTurn to recover from pre-existing stopped state, got err=%v", err)
	}
	if pt != nil && pt.Cleanup != nil {
		pt.Cleanup()
	}
	if hub.isHostSafetyStopped() {
		t.Fatal("expected prepareExternalWorkflowTurn to clear pre-existing hostSafetyState==\"stopped\"")
	}

	// Pre-existing "stopped" also must NOT lock out dispatchAgentTurn;
	// only a stale stopEpoch (or mid-flight stop) aborts.
	oldEpoch := hub.stopEpoch.Load()
	hub.stopEpoch.Add(1)
	if gen := hub.dispatchAgentTurn(
		context.Background(),
		turnSpec{Host: hc, Text: "Open Notes", Source: "voice_live", StartStopEpoch: oldEpoch},
	); gen != 0 {
		t.Fatalf("expected dispatchAgentTurn to abort on stale stopEpoch, got gen=%d", gen)
	}
}

func TestWave2BSlice4C1BackgroundWatcherCancelledOnUserBusyMidTick(t *testing.T) {
	t.Parallel()

	tickInFlight := make(chan struct{}, 2)
	tickCanceled := make(chan struct{}, 2)
	unblock := make(chan struct{})
	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case tickInFlight <- struct{}{}:
		default:
		}
		select {
		case <-r.Context().Done():
			select {
			case tickCanceled <- struct{}{}:
			default:
			}
			return
		case <-unblock:
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"answers": map[string]any{
				"is_risky":     map[string]any{"noul": 0.01},
				"slot_applies": map[string]any{"noul": 0.96},
			},
		})
	}))
	defer decSrv.Close()
	defer close(unblock)

	st, err := store.Open(filepath.Join(t.TempDir(), "s4-c1.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	decClient := decisions.NewClient(decisions.Config{Endpoint: decSrv.URL, APIKey: "k"})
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
	defer func() { _ = hub.Close() }()

	hub.canvasWatcher.setTimingsForTest(20*time.Millisecond, 5*time.Second, 5*time.Minute)
	if _, err := hub.mailbox.Update(1, 160, 90, makeDistinctPatternJPEG(t, 0)); err != nil {
		t.Fatalf("mailbox.Update(1): %v", err)
	}
	seedOneShotReplyStage(t, hub)
	hub.notifyCanvasStageWatcher()
	waitForCondition(t, time.Second, "watcher armed", func() bool {
		hub.canvasWatcher.mu.Lock()
		defer hub.canvasWatcher.mu.Unlock()
		return hub.canvasWatcher.armed
	})

	// Push changed frame so watcher enters Decisions call with mode="acting".
	if _, err := hub.mailbox.Update(2, 160, 90, makeDistinctPatternJPEG(t, 1)); err != nil {
		t.Fatalf("mailbox.Update(2): %v", err)
	}
	hub.notifyCanvasStageWatcher()

	select {
	case <-tickInFlight:
	case <-time.After(2 * time.Second):
		t.Fatal("expected watcher tick to enter Decisions API")
	}

	// Watcher must not switch hub.mode=="acting" during the read-only
	// Decisions evaluation phase (prevents NOOP HUD flicker & false yields); acting
	// mode activates only inside OnBeforeExecute right before ApplyDecision runs.
	hub.mu.RLock()
	curMode := hub.mode
	hub.mu.RUnlock()
	if curMode == "acting" {
		t.Fatalf("expected hub.mode != \"acting\" during read-only Decisions evaluation, got %q", curMode)
	}
	if hub.isUserPlannerTurnActive() {
		t.Fatal("background watcher lease MUST NOT report isUserPlannerTurnActive()==true")
	}

	// User becomes active mid-tick via os:user_idle -> must immediately cancel background watcher!
	hub.handleOSReactiveEvent(map[string]any{
		"source": "os:user_idle",
		"kind":   "state",
		"payload": map[string]any{
			"user_active":      true,
			"composer_focused": false,
			"secure_input":     false,
			"screen_locked":    false,
		},
	})

	select {
	case <-tickCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("expected user_active=true to cancel in-flight background watcher lease immediately")
	}
	waitForCondition(t, time.Second, "watcher lease released and mode restored", func() bool {
		hub.mu.RLock()
		m := hub.mode
		hub.mu.RUnlock()
		return hub.ActiveCount() == 0 && m != "acting"
	})

	// Verify I8: h.vadActive also makes isCanvasWatcherUserBusy() == true.
	hub.sessionCtx.UpdateUserActivity(false, false, false, false)
	if hub.isCanvasWatcherUserBusy() {
		t.Fatal("expected idle before vadActive")
	}
	hub.vadMu.Lock()
	hub.vadActive = true
	hub.vadMu.Unlock()
	if !hub.isCanvasWatcherUserBusy() {
		t.Fatal("expected isCanvasWatcherUserBusy()==true when h.vadActive==true (I8)")
	}
	hub.vadMu.Lock()
	hub.vadActive = false
	hub.vadMu.Unlock()
}

func TestWave2BSlice4C2BackgroundWatcherNeverHijacksVoiceCommand(t *testing.T) {
	t.Parallel()

	var sawActiveTurnYes atomic.Int32
	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body := string(raw)
		if strings.Contains(body, "Active turn: YES") {
			sawActiveTurnYes.Add(1)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"answers": map[string]any{
				"chunk_status": map[string]any{
					"choice":        "act_now",
					"confidence":    0.96,
					"probabilities": map[string]float64{"act_now": 0.96},
				},
				"action_kind": map[string]any{
					"choice":        "escalate_helium",
					"confidence":    0.92,
					"probabilities": map[string]float64{"escalate_helium": 0.92},
				},
				"is_risky":             map[string]any{"noul": 0.01},
				"needs_deep_reasoning": map[string]any{"noul": 0.01},
				"needs_verbal_answer":  map[string]any{"noul": 0.01},
			},
		})
	}))
	defer decSrv.Close()

	st, err := store.Open(filepath.Join(t.TempDir(), "s4-c2.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	decClient := decisions.NewClient(decisions.Config{Endpoint: decSrv.URL, APIKey: "k"})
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
	defer func() { _ = hub.Close() }()

	// Hold an active background watcher lease while a final voice command arrives.
	bgLease, bgCtx, acquired := hub.TryBeginBackgroundTurn(
		0,
		"watch_stage",
		context.Background(),
		5*time.Second,
		nil,
	)
	if !acquired {
		t.Fatal("expected background turn lease")
	}
	defer bgLease.Release()

	if !hub.Active() || hub.HasActiveUserTurn() {
		t.Fatalf("expected Active()=true, HasActiveUserTurn()=false while only background lease active")
	}

	hc := &hostConn{hostID: "host-c2-bg", platform: "darwin"}
	routed, stale, gen := hub.routeViaSingleDecisionChokepointWithPartialGen(
		context.Background(), hc, nil, 0, hub.stopEpoch.Load(),
		"archive it", true, "voice_live", time.Now(),
		false, false, false, nil,
	)
	if !routed || stale || gen == 0 {
		t.Fatalf(
			"expected voice command to commit over background lease, got routed=%v stale=%v gen=%d",
			routed,
			stale,
			gen,
		)
	}
	if bgCtx.Err() == nil {
		t.Fatal("expected voice command to cancel active background watcher lease")
	}
	if got := sawActiveTurnYes.Load(); got != 0 {
		t.Fatalf(
			"expected voice chokepoint to see Active turn: NO (never hijacked by background lease), saw YES %d times",
			got,
		)
	}
}

func TestWave2BSlice4I3ClearGoalOnPlanDoneAndI4PreserveOpenPlan(t *testing.T) {
	t.Parallel()

	// 1. I3: Watcher completing the last one-shot stage clears ReactiveFunnel goal.
	t.Run("watcher_clears_funnel_goal_when_last_stage_retires_plan", func(t *testing.T) {
		env := newCanvasStageWatcherTestEnv(t)
		env.hub.canvasWatcher.setTimingsForTest(25*time.Millisecond, 5*time.Second, 5*time.Minute)
		env.slotApplies.Store(950)

		sess := newWave2BTestLiveSession(t)
		env.hub.mu.Lock()
		env.hub.session = sess
		env.hub.mu.Unlock()
		sess.Funnel().SetGoal(1, "Watch reply", false)
		if !sess.Funnel().HasActiveGoal() {
			t.Fatal("expected active goal before stage runs")
		}

		env.pushFrame(t, 1, makeDistinctPatternJPEG(t, 0))
		seedOneShotReplyStage(t, env.hub)
		env.hub.notifyCanvasStageWatcher()
		waitForCondition(t, time.Second, "watcher armed", func() bool {
			env.hub.canvasWatcher.mu.Lock()
			defer env.hub.canvasWatcher.mu.Unlock()
			return env.hub.canvasWatcher.armed
		})
		env.pushFrame(t, 2, makeDistinctPatternJPEG(t, 1))
		select {
		case <-env.actionsCh:
		case <-time.After(3 * time.Second):
			t.Fatal("expected watcher stage action")
		}
		waitForCondition(t, 2*time.Second, "funnel goal cleared after plan done", func() bool {
			return !sess.Funnel().HasActiveGoal()
		})
	})

	// 2. I4: Cancelled/completed turn preserves funnel goal when Canvas has an open checklist plan.
	t.Run("cancelled_turn_preserves_open_canvas_checklist_plan", func(t *testing.T) {
		st, err := store.Open(filepath.Join(t.TempDir(), "s4-i4.db"))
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

		sess := newWave2BTestLiveSession(t)
		hub.mu.Lock()
		hub.session = sess
		hub.mu.Unlock()
		goal := "Complete the Q4 report checklist in Safari"
		sess.Funnel().SetGoal(1, goal, false)
		if !sess.Funnel().HasActiveGoal() {
			t.Fatal("expected active goal before seeding checklist")
		}

		if res, err := hub.planner.JSCanvas().RunOneShot(context.Background(), jscanvas.BlockSpec{
			Producer: jscanvas.ProducerPlanner,
			Code: `
// PLAN: Complete the Q4 report checklist in Safari
// [ ] Step 1: open tab
// [ ] Step 2: submit form
return true;
`,
		}); err != nil || !res.OK {
			t.Fatalf("seed checklist failed: err=%v res=%+v", err, res)
		}

		lease, turnCtx := hub.BeginTurn(1, goal, context.Background(), 5*time.Second, true, nil)
		(&turnRun{hub: hub, spec: turnSpec{Origin: originUserFastHands}, startSess: sess, turnSeq: 1, clean: goal, lease: lease, ctx: turnCtx}).finish(
			live.TurnResult{Cancelled: true},
			nil,
		)
		if !sess.Funnel().HasActiveGoal() {
			t.Fatal("cancelled turn with open Canvas checklist plan MUST preserve funnel goal (I4)")
		}
		lease2, turnCtx2 := hub.BeginTurn(1, goal, context.Background(), 5*time.Second, true, nil)
		(&turnRun{hub: hub, spec: turnSpec{Origin: originUserFastHands}, startSess: sess, turnSeq: 1, clean: goal, lease: lease2, ctx: turnCtx2}).finish(
			live.TurnResult{},
			context.Canceled,
		)
		if !sess.Funnel().HasActiveGoal() {
			t.Fatal("errored/canceled turn with open Canvas checklist plan MUST preserve funnel goal (I4)")
		}
	})
}

func TestWave2BSlice4I5UserTurnAndBusyTimeExcludedFromIdleTTL(t *testing.T) {
	t.Parallel()
	env := newCanvasStageWatcherTestEnv(t)
	env.slotApplies.Store(200)

	env.pushFrame(t, 1, makeDistinctPatternJPEG(t, 0))
	seedOneShotReplyStage(t, env.hub)
	// Set a short 160ms idleTTL so any un-excluded user turn duration would immediately expire it.
	env.hub.canvasWatcher.setTimingsForTest(25*time.Millisecond, 50*time.Millisecond, 160*time.Millisecond)
	env.hub.notifyCanvasStageWatcher()
	waitForCondition(t, time.Second, "watcher armed", func() bool {
		env.hub.canvasWatcher.mu.Lock()
		defer env.hub.canvasWatcher.mu.Unlock()
		return env.hub.canvasWatcher.armed
	})

	// Hold an active user turn for 240ms (> 160ms idleTTL) with zero frames arriving.
	lease, _ := env.hub.BeginTurn(1, "long user turn", context.Background(), 5*time.Second, true, nil)
	time.Sleep(240 * time.Millisecond)
	env.hub.releaseFastHandsLease(lease)

	// Give watcher 60ms after user turn finishes: plan MUST still be armed!
	time.Sleep(60 * time.Millisecond)
	if got := env.hub.planner.JSCanvas().ActivePlanHeader(); got != "Watch reply" {
		t.Fatalf("user turn time counted toward idle TTL and wiped plan: got %q", got)
	}
}

func TestWave2BSlice4I6DecisionsErrorsNotRecordedAsNoopsAndFallback(t *testing.T) {
	t.Parallel()

	var return429 atomic.Bool
	return429.Store(true)
	var apiCalls atomic.Int32
	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		apiCalls.Add(1)
		if return429.Load() {
			http.Error(w, "rate limited", http.StatusTooManyRequests)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"answers": map[string]any{
				"is_risky":     map[string]any{"noul": 0.01},
				"slot_applies": map[string]any{"noul": 0.96},
			},
		})
	}))
	defer decSrv.Close()

	st, err := store.Open(filepath.Join(t.TempDir(), "s4-i6.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	const localID = "host-i6"
	const localSecret = "host-i6-secret-0123456789abcdef0"
	decClient := decisions.NewClient(decisions.Config{Endpoint: decSrv.URL, APIKey: "k"})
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
	defer func() { _ = hub.Close() }()

	// Verify static heartbeat backoff schedule 2s -> 4s -> 8s.
	if got := canvasWatcherEffectiveStaticHeartbeat(2*time.Second, 0); got != 2*time.Second {
		t.Fatalf("staticNoops=0 -> %s, want 2s", got)
	}
	if got := canvasWatcherEffectiveStaticHeartbeat(2*time.Second, 1); got != 4*time.Second {
		t.Fatalf("staticNoops=1 -> %s, want 4s", got)
	}
	if got := canvasWatcherEffectiveStaticHeartbeat(2*time.Second, 2); got != 8*time.Second {
		t.Fatalf("staticNoops=2 -> %s, want 8s", got)
	}

	ts := httptest.NewServer(hub.Handler())
	defer ts.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	hostWS, err := dialAndAuth(t, ctx, wsURL(ts.URL, "/host"), localID, localSecret)
	if err != nil {
		t.Fatalf("dialAndAuth: %v", err)
	}
	defer func() { _ = hostWS.CloseNow() }()
	go func() {
		for {
			_, raw, err := hostWS.Read(ctx)
			if err != nil {
				return
			}
			var msg map[string]any
			if json.Unmarshal(raw, &msg) == nil && msg["type"] == "action" {
				cmd, _ := msg["command"].(map[string]any)
				id, _ := cmd["id"].(string)
				ack, _ := json.Marshal(
					map[string]any{
						"type":             "action_ack",
						"action_id":        id,
						"ok":               true,
						"latency_ms":       1.0,
						"ax_state_changed": true,
					},
				)
				_ = hostWS.Write(ctx, websocket.MessageText, ack)
			}
		}
	}()

	// Fast minInterval (10ms) so 3 error retries finish quickly (~10ms*4 + 80ms + 160ms).
	hub.canvasWatcher.setTimingsForTest(10*time.Millisecond, 5*time.Second, 5*time.Minute)
	if _, err := hub.mailbox.Update(1, 160, 90, makeDistinctPatternJPEG(t, 0)); err != nil {
		t.Fatalf("mailbox.Update(1): %v", err)
	}
	seedOneShotReplyStage(t, hub)
	hub.notifyCanvasStageWatcher()
	waitForCondition(t, time.Second, "watcher armed on frame 1", func() bool {
		hub.canvasWatcher.mu.Lock()
		defer hub.canvasWatcher.mu.Unlock()
		return hub.canvasWatcher.armed && hub.canvasWatcher.lastEvaluatedFrameID == 1
	})

	if !hub.hasArmedCanvasStages() {
		t.Fatal("expected hasArmedCanvasStages()==true before errors")
	}

	// Push changed frame 2 while Decisions returns HTTP 429.
	if _, err := hub.mailbox.Update(2, 160, 90, makeDistinctPatternJPEG(t, 1)); err != nil {
		t.Fatalf("mailbox.Update(2): %v", err)
	}
	hub.notifyCanvasStageWatcher()

	waitForCondition(t, 3*time.Second, "3 consecutive API errors degrade watcher for VisionRing fallback", func() bool {
		return !hub.hasArmedCanvasStages()
	})

	hub.canvasWatcher.mu.Lock()
	lastFID := hub.canvasWatcher.lastEvaluatedFrameID
	noops := hub.canvasWatcher.consecutiveNoops
	errs := hub.canvasWatcher.consecutiveErrors
	hub.canvasWatcher.mu.Unlock()
	if lastFID != 1 {
		t.Fatalf("429 errors must NOT overwrite lastEvaluatedFrameID (want 1, got %d)", lastFID)
	}
	if noops != 0 {
		t.Fatalf("429 errors must NOT increment consecutiveNoops (want 0, got %d)", noops)
	}
	if errs < 3 {
		t.Fatalf("expected consecutiveErrors >= 3, got %d", errs)
	}

	// Recover Decisions API -> retry evaluates frame 2 (was never dropped!), resets errors, and executes stage.
	return429.Store(false)
	waitForCondition(t, 3*time.Second, "watcher recovers and completes stage on frame 2", func() bool {
		return hub.planner.JSCanvas().ActivePlanHeader() == ""
	})
}

func attachWave2BMockPlanner(t *testing.T, hub *Hub, onBody func(body string)) {
	t.Helper()
	genaiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if onBody != nil {
			onBody(string(raw))
		}
		if strings.Contains(r.URL.Path, "streamGenerateContent") {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write(
				[]byte(
					"data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"Done.\"}]},\"finishReason\":\"STOP\"}]}\n\n",
				),
			)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(
			[]byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"Done."}]},"finishReason":"STOP"}]}`),
		)
	}))
	t.Cleanup(genaiSrv.Close)
	gc, err := genai.NewClient(context.Background(), &genai.ClientConfig{
		APIKey:      "test-key",
		Backend:     genai.BackendGeminiAPI,
		HTTPClient:  genaiSrv.Client(),
		HTTPOptions: genai.HTTPOptions{BaseURL: genaiSrv.URL},
	})
	if err != nil {
		t.Fatalf("genai.NewClient: %v", err)
	}
	hub.planner = live.NewPlanner(live.Config{
		GenAIClient:     gc,
		Mailbox:         hub.mailbox,
		Executor:        hub.executor,
		HostBridge:      hub,
		SessionContext:  hub.sessionCtx,
		DecisionsClient: hub.decisionsClient,
	})
}

func TestWave2BPolishR1EmergencyStopDoesNotLockOutSecondCommand(t *testing.T) {
	t.Parallel()

	var plannerRuns atomic.Int32
	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"answers": map[string]any{
				"chunk_status": map[string]any{
					"choice":        "act_now",
					"confidence":    0.95,
					"probabilities": map[string]float64{"act_now": 0.95},
				},
				"action_kind": map[string]any{
					"choice":        "escalate_helium",
					"confidence":    0.92,
					"probabilities": map[string]float64{"escalate_helium": 0.92},
				},
				"is_risky":             map[string]any{"noul": 0.01},
				"needs_deep_reasoning": map[string]any{"noul": 0.01},
				"needs_verbal_answer":  map[string]any{"noul": 0.01},
			},
		})
	}))
	defer decSrv.Close()

	st, err := store.Open(filepath.Join(t.TempDir(), "p2-r1.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	const localID = "host-r1"
	const localSecret = "host-r1-secret-0123456789abcdef012"
	decClient := decisions.NewClient(decisions.Config{Endpoint: decSrv.URL, APIKey: "k"})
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
	defer func() { _ = hub.Close() }()

	if _, err := hub.mailbox.Update(1, 320, 200, makeDistinctPatternJPEG(t, 0)); err != nil {
		t.Fatalf("mailbox.Update: %v", err)
	}
	attachWave2BMockPlanner(t, hub, func(body string) {
		plannerRuns.Add(1)
	})

	ts := httptest.NewServer(hub.Handler())
	defer ts.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	hostWS, err := dialAndAuth(t, ctx, wsURL(ts.URL, "/host"), localID, localSecret)
	if err != nil {
		t.Fatalf("dialAndAuth: %v", err)
	}
	defer func() { _ = hostWS.CloseNow() }()

	// 1. First command succeeds.
	if err := hostWS.Write(
		ctx,
		websocket.MessageText,
		[]byte(`{"type":"user_text","text":"Highlight the first box on screen"}`),
	); err != nil {
		t.Fatalf("write cmd1: %v", err)
	}
	waitForCondition(t, 2*time.Second, "first command ran", func() bool {
		return plannerRuns.Load() >= 1 && !hub.FastHandsActive()
	})

	// 2. HUD/menu emergency_stop sets hostSafetyState="stopped" and runs StopAll (+ StopSession, 2 epoch bumps).
	epochBeforeStop := hub.stopEpoch.Load()
	if err := hostWS.Write(ctx, websocket.MessageText, []byte(`{"type":"emergency_stop"}`)); err != nil {
		t.Fatalf("write emergency_stop: %v", err)
	}
	waitForCondition(t, 2*time.Second, "emergency_stop StopAll completed", func() bool {
		return hub.isHostSafetyStopped() && hub.stopEpoch.Load() >= epochBeforeStop+2
	})

	// 3. Second explicit typed user_text command MUST clear "stopped" -> "active" and succeed!
	runsBeforeCmd2 := plannerRuns.Load()
	if err := hostWS.Write(
		ctx,
		websocket.MessageText,
		[]byte(`{"type":"user_text","text":"Highlight the second box on screen"}`),
	); err != nil {
		t.Fatalf("write cmd2: %v", err)
	}
	waitForCondition(t, 2*time.Second, "second command ran after emergency_stop", func() bool {
		return plannerRuns.Load() > runsBeforeCmd2 && !hub.FastHandsActive()
	})
	if hub.isHostSafetyStopped() {
		t.Fatal("expected explicit user_text to clear hostSafetyState -> active")
	}

	// 4. Even if hostSafetyState is still pre-existing "stopped" (e.g. voice command
	// arriving without session_start), chokepoint MUST NOT abort on pre-existing "stopped".
	hub.mu.Lock()
	hub.hostSafetyState = "stopped"
	hc := hub.host
	hub.mu.Unlock()
	runsBeforeCmd3 := plannerRuns.Load()
	routed, stale, gen := hub.routeViaSingleDecisionChokepointWithPartialGen(
		ctx, hc, nil, 0, hub.stopEpoch.Load(),
		"Highlight the third box on screen", true, "voice_live", time.Now(),
		false, false, false, nil,
	)
	if !routed || stale || gen == 0 {
		t.Fatalf(
			"expected voice command with pre-existing stopped state to succeed, got routed=%v stale=%v gen=%d",
			routed,
			stale,
			gen,
		)
	}
	waitForCondition(t, 2*time.Second, "third command ran", func() bool {
		return plannerRuns.Load() > runsBeforeCmd3 && !hub.FastHandsActive()
	})

	// 5. RunTextCommand also clears pre-existing "stopped" -> "active" and succeeds.
	hub.mu.Lock()
	hub.hostSafetyState = "stopped"
	hub.mu.Unlock()
	if _, err := hub.RunTextCommand(ctx, "Highlight the fourth box on screen", RunCommandOptions{}); err != nil {
		t.Fatalf("RunTextCommand after stopped failed: %v", err)
	}
	if hub.isHostSafetyStopped() {
		t.Fatal("expected RunTextCommand to clear hostSafetyState -> active")
	}
}

func TestWave2BPolishR2ShortFragmentsDoNotCancelActiveTurn(t *testing.T) {
	t.Parallel()

	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"answers": map[string]any{
				"chunk_status": map[string]any{
					"choice":        "append_active",
					"confidence":    0.85,
					"probabilities": map[string]float64{"append_active": 0.85},
				},
				"action_kind": map[string]any{
					"choice":        "escalate_helium",
					"confidence":    0.80,
					"probabilities": map[string]float64{"escalate_helium": 0.80},
				},
				"is_risky":             map[string]any{"noul": 0.01},
				"needs_deep_reasoning": map[string]any{"noul": 0.01},
				"needs_verbal_answer":  map[string]any{"noul": 0.01},
			},
		})
	}))
	defer decSrv.Close()

	st, err := store.Open(filepath.Join(t.TempDir(), "p2-r2.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	decClient := decisions.NewClient(decisions.Config{Endpoint: decSrv.URL, APIKey: "k"})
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
	defer func() { _ = hub.Close() }()

	hc := &hostConn{hostID: "host-r2", platform: "darwin"}
	hub.mu.Lock()
	hub.host = hc
	hub.mu.Unlock()

	var launched atomic.Int32
	attachWave2BMockPlanner(t, hub, func(body string) {
		launched.Add(1)
	})

	// Hold an active user turn while short fragments ("And", "Just", "And then") arrive.
	activeLease, activeCtx := hub.BeginTurn(
		1,
		"Draw architecture diagram",
		context.Background(),
		5*time.Second,
		true,
		nil,
	)
	defer activeLease.Release()
	origGen := activeLease.Gen()

	for _, frag := range []string{"And", "Just", "And then"} {
		routed, stale, gen := hub.routeViaSingleDecisionChokepointWithPartialGen(
			context.Background(), hc, nil, 1, hub.stopEpoch.Load(),
			frag, true, "voice_live", time.Now(),
			false, false, false, nil,
		)
		if !routed || stale || gen != 0 {
			t.Fatalf(
				"fragment %q: expected routed=true stale=false gen=0, got routed=%v stale=%v gen=%d",
				frag,
				routed,
				stale,
				gen,
			)
		}
		if activeCtx.Err() != nil {
			t.Fatalf("fragment %q cancelled active user turn!", frag)
		}
		if curGen := hub.CurrentGen(); curGen != origGen {
			t.Fatalf("fragment %q replaced active turn gen %d -> %d", frag, origGen, curGen)
		}
	}
	if got := launched.Load(); got != 0 {
		t.Fatalf("expected 0 replacement planner turns for short fragments, got %d", got)
	}
}

func TestWave2BPolishR3FollowUpDoesNotBeatNewerIngressUtterance(t *testing.T) {
	t.Parallel()

	chokepointEntered := make(chan struct{}, 2)
	releaseChokepoint := make(chan struct{})
	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Questions map[string]json.RawMessage `json:"questions"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if _, isCP := body.Questions["chunk_status"]; isCP {
			select {
			case chokepointEntered <- struct{}{}:
			default:
			}
			<-releaseChokepoint
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"answers": map[string]any{
				"chunk_status": map[string]any{
					"choice":        "act_now",
					"confidence":    0.96,
					"probabilities": map[string]float64{"act_now": 0.96},
				},
				"action_kind": map[string]any{
					"choice":        "escalate_helium",
					"confidence":    0.92,
					"probabilities": map[string]float64{"escalate_helium": 0.92},
				},
				"is_risky":             map[string]any{"noul": 0.01},
				"needs_deep_reasoning": map[string]any{"noul": 0.01},
				"needs_verbal_answer":  map[string]any{"noul": 0.01},
			},
		})
	}))
	defer decSrv.Close()

	st, err := store.Open(filepath.Join(t.TempDir(), "p2-r3.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	decClient := decisions.NewClient(decisions.Config{Endpoint: decSrv.URL, APIKey: "k"})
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
	defer func() { _ = hub.Close() }()

	if _, err := hub.mailbox.Update(1, 320, 200, makeDistinctPatternJPEG(t, 0)); err != nil {
		t.Fatalf("mailbox.Update: %v", err)
	}
	hc := &hostConn{hostID: "host-r3", platform: "darwin"}
	hub.mu.Lock()
	hub.host = hc
	hub.mu.Unlock()

	var (
		mu        sync.Mutex
		ranBodies []string
	)
	attachWave2BMockPlanner(t, hub, func(body string) {
		mu.Lock()
		ranBodies = append(ranBodies, body)
		mu.Unlock()
	})

	// 1. Turn 1 commits at ingressSeq = 1.
	seq1 := hub.NextIngressSeq()
	lease1, ctx1, ok := hub.TryBeginTurnForIngress(
		1,
		seq1,
		"First command",
		context.Background(),
		5*time.Second,
		true,
		nil,
	)
	if !ok || lease1.IngressSeq() != seq1 {
		t.Fatalf("expected lease1 with ingressSeq=%d, got ok=%v seq=%d", seq1, ok, lease1.IngressSeq())
	}

	// 2. Newer user utterance enters chokepoint (allocated ingressSeq = 2) while Turn 1 is finishing.
	type routeOut struct {
		routed bool
		stale  bool
		gen    uint64
	}
	outCh := make(chan routeOut, 1)
	go func() {
		routed, stale, gen := hub.routeViaSingleDecisionChokepointWithPartialGen(
			context.Background(), hc, nil, 2, hub.stopEpoch.Load(),
			"Newer user command", false, "voice_live", time.Now(),
			false, false, false, nil,
		)
		outCh <- routeOut{routed: routed, stale: stale, gen: gen}
	}()

	select {
	case <-chokepointEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("newer utterance never entered chokepoint")
	}

	// 3. Turn 1 finishes with a PendingDirective follow-up and relaunches using lease1.IngressSeq().
	(&turnRun{hub: hub, spec: turnSpec{Origin: originUserFastHands}, turnSeq: 1, clean: "First command", lease: lease1, ctx: ctx1}).finish(
		live.TurnResult{
			CompletedNormally: true,
			PendingDirectives: []string{"old follow up"},
			Source:            "test",
		},
		nil,
	)

	// CommittedIngressSeq MUST still be seq1 (NEVER bumped past the in-flight newer utterance's seq2!).
	if got := hub.CommittedIngressSeq(); got != seq1 {
		t.Fatalf("follow-up relaunch overwrote CommittedIngressSeq: want %d, got %d", seq1, got)
	}

	// 4. Release newer utterance from chokepoint: it MUST commit cleanly (NOT dropped as stale!).
	close(releaseChokepoint)
	out := <-outCh
	if !out.routed || out.stale || out.gen == 0 {
		t.Fatalf(
			"newer user utterance was dropped after follow-up relaunch: routed=%v stale=%v gen=%d",
			out.routed,
			out.stale,
			out.gen,
		)
	}
	waitForCondition(t, 2*time.Second, "newer user command executed", func() bool {
		mu.Lock()
		defer mu.Unlock()
		for _, s := range ranBodies {
			if strings.Contains(s, "Newer user command") {
				return true
			}
		}
		return false
	})

	// 5. Conversely, once seq2 has committed, an internal follow-up carrying seq1 MUST fail to acquire!
	if _, _, acquired := hub.TryBeginTurnForIngress(
		1,
		seq1,
		"stale follow up",
		context.Background(),
		time.Second,
		true,
		nil,
	); acquired {
		t.Fatal("stale follow-up carrying seq1 MUST NOT beat newer committed ingress seq2")
	}
}

func TestWave2BPolishR4R5BitmapRaceAndSupersededAfterOlderFinished(t *testing.T) {
	t.Parallel()

	// R4 + R5: Concurrent bitmap race (no nil-channel data race/leak) + idle utterance
	// whose specGate was rejected with "superseded" by an older turn (CommittedIngressSeq
	// <= ingressSeq) that ALREADY finished before chokepoint returns MUST still commit.
	cpEntered := make(chan struct{}, 2)
	releaseCP := make(chan struct{})
	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Questions map[string]json.RawMessage `json:"questions"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if _, isCP := body.Questions["chunk_status"]; isCP {
			select {
			case cpEntered <- struct{}{}:
			default:
			}
			<-releaseCP
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"answers": map[string]any{
				"chunk_status": map[string]any{
					"choice":        "act_now",
					"confidence":    0.95,
					"probabilities": map[string]float64{"act_now": 0.95},
				},
				"action_kind": map[string]any{
					"choice":        "escalate_helium",
					"confidence":    0.92,
					"probabilities": map[string]float64{"escalate_helium": 0.92},
				},
				"is_risky":             map[string]any{"noul": 0.01},
				"needs_deep_reasoning": map[string]any{"noul": 0.01},
				"needs_verbal_answer":  map[string]any{"noul": 0.01},
			},
		})
	}))
	defer decSrv.Close()

	st, err := store.Open(filepath.Join(t.TempDir(), "p2-r5.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	decClient := decisions.NewClient(decisions.Config{Endpoint: decSrv.URL, APIKey: "k"})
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
	defer func() { _ = hub.Close() }()

	if _, err := hub.mailbox.Update(1, 320, 200, makeDistinctPatternJPEG(t, 0)); err != nil {
		t.Fatalf("mailbox.Update: %v", err)
	}
	hc := &hostConn{hostID: "host-r5", platform: "darwin"}
	hub.mu.Lock()
	hub.host = hc
	hub.mu.Unlock()

	attachWave2BMockPlanner(t, hub, nil)

	// Allocate an older ingress seq before the newer utterance enters chokepoint.
	olderSeq := hub.NextIngressSeq()

	type routeOut struct {
		routed bool
		stale  bool
		gen    uint64
	}
	outCh := make(chan routeOut, 1)
	go func() {
		routed, stale, gen := hub.routeViaSingleDecisionChokepointWithPartialGen(
			context.Background(), hc, nil, 0, hub.stopEpoch.Load(),
			"Click the blue button", true, "voice_live", time.Now(),
			false, false, false, nil,
		)
		outCh <- routeOut{routed: routed, stale: stale, gen: gen}
	}()

	select {
	case <-cpEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("newer utterance never entered chokepoint")
	}

	// Older turn commits (rejecting newer utterance's idle specGate with "superseded")
	// and finishes BEFORE chokepoint returns!
	olderLease, _, ok := hub.TryBeginTurnForIngress(
		0,
		olderSeq,
		"Older turn",
		context.Background(),
		time.Second,
		true,
		nil,
	)
	if !ok {
		t.Fatal("expected older turn to acquire lease")
	}
	olderLease.Release()

	close(releaseCP)
	out := <-outCh
	if !out.routed || out.stale || out.gen == 0 {
		t.Fatalf(
			"R5 regression: newer utterance dropped after older turn finished: routed=%v stale=%v gen=%d",
			out.routed,
			out.stale,
			out.gen,
		)
	}
}

func TestWave2BPolishSlice4TokenBucketVoicePendingAndClearGoalBeforeRelease(t *testing.T) {
	t.Parallel()

	// B1: Token bucket allows initial burst of 8 fast ticks, then smoothly paces at
	// 1 token / refill interval (never locking out for 47s!).
	t.Run("B1_smooth_token_bucket_never_47s_blind", func(t *testing.T) {
		w := newCanvasStageWatcher(nil)
		base := time.Unix(1_700_000_000, 0)
		w.mu.Lock()
		for i := 0; i < canvasWatcherTokenBurst; i++ {
			if wait := w.tokenWaitLocked(base); wait != 0 {
				w.mu.Unlock()
				t.Fatalf("burst tick %d unexpectedly throttled: wait=%s", i, wait)
			}
			w.consumeTokenLocked(base)
		}
		// Immediately after burst exhaustion, wait must be ~2s (NEVER 47s!).
		wait := w.tokenWaitLocked(base)
		if wait <= 0 || wait > canvasWatcherTokenRefillInterval {
			w.mu.Unlock()
			t.Fatalf("expected smooth wait in (0, %s], got %s", canvasWatcherTokenRefillInterval, wait)
		}
		// After 1 refill interval (2s), next tick is immediately permitted.
		if waitAfter := w.tokenWaitLocked(base.Add(canvasWatcherTokenRefillInterval)); waitAfter != 0 {
			w.mu.Unlock()
			t.Fatalf("expected 0 wait after %s refill, got %s", canvasWatcherTokenRefillInterval, waitAfter)
		}
		w.mu.Unlock()
	})

	// B2: voiceRoutingPending > 0 marks isCanvasWatcherUserBusy() == true.
	t.Run("B2_voice_routing_pending_blocks_watcher", func(t *testing.T) {
		st, err := store.Open(filepath.Join(t.TempDir(), "s4-b2.db"))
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

		if hub.isCanvasWatcherUserBusy() {
			t.Fatal("expected idle before voiceRoutingPending")
		}
		hub.voiceRoutingPending.Add(1)
		if !hub.isCanvasWatcherUserBusy() {
			t.Fatal("expected isCanvasWatcherUserBusy()==true while voiceRoutingPending > 0")
		}
		hub.voiceRoutingPending.Add(-1)
		if hub.isCanvasWatcherUserBusy() {
			t.Fatal("expected idle after voiceRoutingPending drops to 0")
		}
	})

	// B4: Funnel goal is cleared BEFORE lease release so FlushPending never fires
	// a ghost proactive wake for an already-finished Canvas plan.
	t.Run("B4_clear_goal_before_lease_release_prevents_ghost_wake", func(t *testing.T) {
		env := newCanvasStageWatcherTestEnv(t)
		env.hub.canvasWatcher.setTimingsForTest(25*time.Millisecond, 5*time.Second, 5*time.Minute)
		env.slotApplies.Store(950)

		var ghostWakes atomic.Int32
		enabled := true
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		sess, err := live.Start(ctx, live.Config{
			FastHandsMode: true,
			FrameInterval: time.Hour,
			TimerTick:     time.Hour,
			Mailbox:       env.hub.mailbox,
			FunnelConfig:  &live.FunnelConfig{Enabled: &enabled},
			OnProactiveDirective: func(directive string, deepReasoning bool) {
				ghostWakes.Add(1)
			},
			LiveStarter: func(lctx context.Context, _ agent.Agent, _ agent.LiveRunConfig) (agent.LiveSession, iter.Seq2[*session.Event, error], error) {
				seq := func(yield func(*session.Event, error) bool) { <-lctx.Done() }
				return &noopLiveSession{sent: make(chan agent.LiveRequest, 16)}, seq, nil
			},
		})
		if err != nil {
			t.Fatalf("live.Start: %v", err)
		}
		defer func() { _ = sess.Close() }()

		fnl := sess.Funnel()
		env.hub.mu.Lock()
		env.hub.session = sess
		env.hub.mu.Unlock()
		fnl.SetGoal(1, "Watch reply", false)

		env.pushFrame(t, 1, makeDistinctPatternJPEG(t, 0))
		seedOneShotReplyStage(t, env.hub)
		env.hub.notifyCanvasStageWatcher()
		waitForCondition(t, time.Second, "watcher armed", func() bool {
			env.hub.canvasWatcher.mu.Lock()
			defer env.hub.canvasWatcher.mu.Unlock()
			return env.hub.canvasWatcher.armed
		})

		// Queue a pending wake while tool is running so FlushPending on releaseLease
		// would fire it if ClearGoal happened AFTER releaseLease!
		fnl.SetToolRunning(true)
		fnl.Ingest(live.CrowdSignal{
			Source:   "vision_ring",
			Kind:     live.SignalUIChange,
			Priority: 90,
			Summary:  "reply appeared",
			FrameID:  2,
		})

		env.pushFrame(t, 2, makeDistinctPatternJPEG(t, 1))
		select {
		case <-env.actionsCh:
		case <-time.After(3 * time.Second):
			t.Fatal("expected watcher stage action")
		}
		waitForCondition(t, 2*time.Second, "funnel goal cleared", func() bool {
			return !fnl.HasActiveGoal()
		})
		time.Sleep(80 * time.Millisecond)
		if got := ghostWakes.Load(); got != 0 {
			t.Fatalf("B4 regression: FlushPending fired %d ghost proactive wake(s) for already-finished plan", got)
		}
	})
}

func TestWave2BSignoffSlice1TwoWordActNowDuringQuestionOnlyTurnLaunches(t *testing.T) {
	t.Parallel()

	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"answers": map[string]any{
				"chunk_status": map[string]any{
					"choice":        "act_now",
					"confidence":    0.95,
					"probabilities": map[string]float64{"act_now": 0.95},
				},
				"action_kind": map[string]any{
					"choice":        "escalate_helium",
					"confidence":    0.92,
					"probabilities": map[string]float64{"escalate_helium": 0.92},
				},
				"is_risky":             map[string]any{"noul": 0.01},
				"needs_deep_reasoning": map[string]any{"noul": 0.01},
				"needs_verbal_answer":  map[string]any{"noul": 0.01},
			},
		})
	}))
	defer decSrv.Close()

	qStarted := make(chan struct{}, 1)
	releaseQ := make(chan struct{})
	drawLaunched := make(chan struct{}, 1)
	genaiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body := string(raw)
		if strings.Contains(body, "Draw circle.") {
			select {
			case drawLaunched <- struct{}{}:
			default:
			}
		} else if strings.Contains(body, "What color is the icon") {
			select {
			case qStarted <- struct{}{}:
			default:
			}
			select {
			case <-r.Context().Done():
				return
			case <-releaseQ:
			}
		}
		if strings.Contains(r.URL.Path, "streamGenerateContent") {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write(
				[]byte(
					"data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"Done.\"}]},\"finishReason\":\"STOP\"}]}\n\n",
				),
			)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(
			[]byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"Done."}]},"finishReason":"STOP"}]}`),
		)
	}))
	defer genaiSrv.Close()
	defer close(releaseQ)

	st, err := store.Open(filepath.Join(t.TempDir(), "signoff-s1.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	decClient := decisions.NewClient(decisions.Config{Endpoint: decSrv.URL, APIKey: "k"})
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
	defer func() { _ = hub.Close() }()

	gc, err := genai.NewClient(context.Background(), &genai.ClientConfig{
		APIKey:      "test-key",
		Backend:     genai.BackendGeminiAPI,
		HTTPClient:  genaiSrv.Client(),
		HTTPOptions: genai.HTTPOptions{BaseURL: genaiSrv.URL},
	})
	if err != nil {
		t.Fatalf("genai.NewClient: %v", err)
	}
	hub.planner = live.NewPlanner(live.Config{
		GenAIClient:     gc,
		Mailbox:         hub.mailbox,
		Executor:        hub.executor,
		HostBridge:      hub,
		SessionContext:  hub.sessionCtx,
		DecisionsClient: hub.decisionsClient,
	})

	hc := &hostConn{hostID: "host-s1", platform: "darwin"}
	hub.mu.Lock()
	hub.host = hc
	hub.mu.Unlock()

	// Start an active QuestionOnly user turn (which rejects mid-turn voice appends).
	qLease, qCtx := hub.BeginTurn(
		1,
		"What color is the icon?",
		context.Background(),
		5*time.Second,
		true,
		nil,
	)
	qOrigGen := qLease.Gen()
	qDone := make(chan struct{})
	go func() {
		defer close(qDone)
		defer qLease.Release()
		_, _ = hub.planner.RunTurnWithOptions(qCtx, "What color is the icon?", live.TurnOptions{
			QuestionOnly: true,
			Inbox:        qLease.Inbox(),
		})
	}()

	select {
	case <-qStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("QuestionOnly turn did not enter planner")
	}

	// A 2-word act_now command ("Draw circle.") arriving during QuestionOnly must
	// launch a replacement turn instead of being dropped by the <=2 word guard.
	routed, stale, gen := hub.routeViaSingleDecisionChokepointWithPartialGen(
		context.Background(), hc, nil, 2, hub.stopEpoch.Load(),
		"Draw circle.", true, "voice_live", time.Now(),
		false, false, false, nil,
	)
	if !routed || stale || gen <= qOrigGen {
		t.Fatalf(
			"expected Draw circle. to launch (routed=true stale=false gen>%d), got routed=%v stale=%v gen=%d",
			qOrigGen,
			routed,
			stale,
			gen,
		)
	}
	select {
	case <-drawLaunched:
	case <-time.After(3 * time.Second):
		t.Fatal("expected Draw circle. planner turn to launch")
	}
	<-qDone
}

func TestWave2BSignoffSlice4RunTextCommandInterruptingWatcherPreservesActingMode(t *testing.T) {
	t.Parallel()

	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"answers": map[string]any{
				"is_risky":     map[string]any{"noul": 0.01},
				"slot_applies": map[string]any{"noul": 0.96},
			},
		})
	}))
	defer decSrv.Close()

	userTurnStarted := make(chan struct{}, 1)
	releaseUserTurn := make(chan struct{})
	genaiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case userTurnStarted <- struct{}{}:
		default:
		}
		select {
		case <-r.Context().Done():
			return
		case <-releaseUserTurn:
		}
		if strings.Contains(r.URL.Path, "streamGenerateContent") {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write(
				[]byte(
					"data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"Done.\"}]},\"finishReason\":\"STOP\"}]}\n\n",
				),
			)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(
			[]byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"Done."}]},"finishReason":"STOP"}]}`),
		)
	}))
	defer genaiSrv.Close()

	st, err := store.Open(filepath.Join(t.TempDir(), "signoff-s4.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	const localID = "signoff-s4-host"
	const localSecret = "signoff-s4-secret-0123456789abcdef" //gitleaks:allow

	decClient := decisions.NewClient(decisions.Config{Endpoint: decSrv.URL, APIKey: "k"})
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
	defer func() { _ = hub.Close() }()

	gc, err := genai.NewClient(context.Background(), &genai.ClientConfig{
		APIKey:      "test-key",
		Backend:     genai.BackendGeminiAPI,
		HTTPClient:  genaiSrv.Client(),
		HTTPOptions: genai.HTTPOptions{BaseURL: genaiSrv.URL},
	})
	if err != nil {
		t.Fatalf("genai.NewClient: %v", err)
	}
	hub.planner = live.NewPlanner(live.Config{
		GenAIClient:     gc,
		Mailbox:         hub.mailbox,
		Executor:        hub.executor,
		HostBridge:      hub,
		SessionContext:  hub.sessionCtx,
		DecisionsClient: hub.decisionsClient,
	})
	hub.canvasWatcher.setTimingsForTest(20*time.Millisecond, 5*time.Second, 5*time.Minute)

	ts := httptest.NewServer(hub.Handler())
	defer ts.Close()

	wsCtx, wsCancel := context.WithCancel(context.Background())
	defer wsCancel()
	hostWS, err := dialAndAuth(t, wsCtx, wsURL(ts.URL, "/host"), localID, localSecret)
	if err != nil {
		t.Fatalf("dialAndAuth /host: %v", err)
	}
	defer func() { _ = hostWS.CloseNow() }()

	watcherActionStarted := make(chan struct{}, 1)
	releaseWatcherAction := make(chan struct{})
	go func() {
		for {
			_, raw, readErr := hostWS.Read(wsCtx)
			if readErr != nil {
				return
			}
			var env map[string]any
			if json.Unmarshal(raw, &env) != nil || env["type"] != "action" {
				continue
			}
			select {
			case watcherActionStarted <- struct{}{}:
			default:
			}
			select {
			case <-releaseWatcherAction:
			case <-wsCtx.Done():
				return
			}
			actionID := ""
			if cmdMap, ok := env["command"].(map[string]any); ok {
				actionID, _ = cmdMap["id"].(string)
			}
			if actionID == "" {
				actionID, _ = env["action_id"].(string)
			}
			ack, _ := json.Marshal(map[string]any{
				"type":             "action_ack",
				"action_id":        actionID,
				"ok":               true,
				"latency_ms":       4.0,
				"ax_state_changed": true,
			})
			_ = hostWS.Write(wsCtx, websocket.MessageText, ack)
		}
	}()

	if _, err := hub.mailbox.Update(1, 160, 90, makeDistinctPatternJPEG(t, 0)); err != nil {
		t.Fatalf("mailbox.Update(1): %v", err)
	}
	seedOneShotReplyStage(t, hub)
	hub.notifyCanvasStageWatcher()
	waitForCondition(t, time.Second, "watcher armed", func() bool {
		hub.canvasWatcher.mu.Lock()
		defer hub.canvasWatcher.mu.Unlock()
		return hub.canvasWatcher.armed
	})

	// Push changed frame so watcher enters onBeforeExecute (mode="acting") and blocks on the host action.
	if _, err := hub.mailbox.Update(2, 160, 90, makeDistinctPatternJPEG(t, 1)); err != nil {
		t.Fatalf("mailbox.Update(2): %v", err)
	}
	hub.notifyCanvasStageWatcher()

	select {
	case <-watcherActionStarted:
	case <-time.After(3 * time.Second):
		close(releaseWatcherAction)
		close(releaseUserTurn)
		t.Fatal("watcher stage did not start host action")
	}

	// Interrupt the running watcher stage with RunTextCommand.
	textDone := make(chan error, 1)
	go func() {
		_, runErr := hub.RunTextCommand(context.Background(), "Open calculator", RunCommandOptions{})
		textDone <- runErr
	}()

	select {
	case <-userTurnStarted:
	case <-time.After(3 * time.Second):
		close(releaseWatcherAction)
		close(releaseUserTurn)
		t.Fatal("RunTextCommand did not enter planner")
	}

	// Let the cancelled watcher action finish unwinding while RunTextCommand is still running.
	close(releaseWatcherAction)
	time.Sleep(80 * time.Millisecond)

	hub.mu.RLock()
	modeDuringUserTurn := hub.mode
	hub.mu.RUnlock()
	if modeDuringUserTurn != "acting" {
		close(releaseUserTurn)
		<-textDone
		t.Fatalf(
			"watcher cleanup overwrote interrupting RunTextCommand mode: got %q, want \"acting\"",
			modeDuringUserTurn,
		)
	}

	close(releaseUserTurn)
	if runErr := <-textDone; runErr != nil {
		t.Fatalf("RunTextCommand failed: %v", runErr)
	}
	waitForCondition(t, time.Second, "mode restored after RunTextCommand", func() bool {
		hub.mu.RLock()
		defer hub.mu.RUnlock()
		return hub.mode != "acting"
	})
}
