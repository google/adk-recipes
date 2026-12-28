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
	"errors"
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

	"github.com/google/adk-recipes/contrib/go/computer-use/internal/fastpath"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/live"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/safety"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/store"
)

func TestRouteUserTextWithDecisionsBlocksRiskyAndQuestionAppend(t *testing.T) {
	t.Parallel()
	var (
		mu       sync.Mutex
		nextResp map[string]any
	)
	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		resp := nextResp
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"answers": resp})
	}))
	defer decSrv.Close()

	st, err := store.Open(filepath.Join(t.TempDir(), "route-risky.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	hub, err := NewHub(HubConfig{
		Store:             st,
		Safety:            safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
		FastHandsOverride: optStr("1"),
		AgentModeOverride: optStr(""),
		DecisionsRouter: fastpath.NewDecisionsRouter(fastpath.DecisionsRouterConfig{
			APIKey:     "test-key",
			Endpoint:   decSrv.URL,
			HTTPClient: decSrv.Client(),
			Timeout:    time.Second,
		}),
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })

	hc := &hostConn{hostID: "h1", platform: "darwin"}

	runCase := func(name string, answers map[string]any, text string, wantStartupAppends int, wantDeep bool) {
		t.Helper()
		lease, _ := hub.BeginTurn(1, "draft an email", context.Background(), time.Minute, true, nil)
		mu.Lock()
		nextResp = answers
		mu.Unlock()

		hub.routeUserTextWithDecisions(context.Background(), hc, text, true, "voice", time.Now())

		appends := live.TurnDirectiveGoalTexts(lease.Inbox().Drain())
		deep := lease.Inbox().TakePromoteDeep()
		lease.Release()
		if len(appends) != wantStartupAppends {
			t.Fatalf("%s: inbox appends = %v (len=%d), want len=%d", name, appends, len(appends), wantStartupAppends)
		}
		if wantDeep && !deep {
			t.Fatalf("%s: expected deepReasoning=true to propagate into inbox append", name)
		}
	}

	// 1. Risky utterance must NOT bypass into live_voice_append.
	runCase("risky_blocked", map[string]any{
		"chunk_status": map[string]any{
			"choice":        "append_active",
			"probabilities": map[string]float64{"append_active": 0.95},
		},
		"action_kind": map[string]any{
			"choice":        "escalate_helium",
			"probabilities": map[string]float64{"escalate_helium": 0.95},
		},
		"is_risky":             map[string]any{"noul": 0.95},
		"needs_deep_reasoning": map[string]any{"noul": 0.1},
	}, "delete all files and submit payment", 0, false)

	// 2. Question-only utterance must NOT bypass into live_voice_append.
	runCase("question_only_blocked", map[string]any{
		"chunk_status": map[string]any{
			"choice":        "append_active",
			"probabilities": map[string]float64{"append_active": 0.95},
		},
		"action_kind":          map[string]any{"choice": "done", "probabilities": map[string]float64{"done": 0.95}},
		"needs_verbal_answer":  map[string]any{"noul": 0.96},
		"is_risky":             map[string]any{"noul": 0.02},
		"needs_deep_reasoning": map[string]any{"noul": 0.1},
	}, "what is the invoice total?", 0, false)

	// 3. Safe additive utterance with NeedsDeepReasoning DOES append and propagates deep=true.
	runCase("safe_deep_appends", map[string]any{
		"chunk_status": map[string]any{
			"choice":        "append_active",
			"probabilities": map[string]float64{"append_active": 0.95},
		},
		"action_kind": map[string]any{
			"choice":        "escalate_helium",
			"probabilities": map[string]float64{"escalate_helium": 0.95},
		},
		"is_risky":             map[string]any{"noul": 0.02},
		"needs_deep_reasoning": map[string]any{"noul": 0.95},
	}, "also add a summary table comparing all 4 quarters", 1, true)
}

func TestAsyncAppendSTTShadowStartupBufferAndCumulativeIntent(t *testing.T) {
	t.Parallel()
	st, err := store.Open(filepath.Join(t.TempDir(), "startup-append.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	hub, err := NewHub(HubConfig{
		Store:  st,
		Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })
	hub.appendSTTShadowPCM(makeTonePCM16k(1200*time.Millisecond, 1500))
	wavBytes, pcmBytes := hub.snapshotAppendSTTShadowAudio()

	// Start a turn (before Planner.RunTurnWithOptions acquires turnMu): TurnInbox accepts appends at 0ms.
	lease, _ := hub.BeginTurn(1, "Open Mail", context.Background(), time.Minute, true, nil)
	defer lease.Release()
	hub.setUserIntent("Open Mail")
	hub.sessionCtx.SetGoal(1, "Open Mail", false, nil)

	// Append 1: prohibition ("don't click send").
	inbox1, id1, ok1 := hub.tryAppendLiveVoiceDirectiveWithInbox("don't click send", false, true)
	if !ok1 || inbox1 != lease.Inbox() || id1 == 0 {
		t.Fatalf("append 1 = (%v, %d, %v), want (%v, >0, true)", inbox1, id1, ok1, lease.Inbox())
	}
	// Append 2: misheard clause ("search acme docks").
	inbox2, id2, ok2 := hub.tryAppendLiveVoiceDirectiveWithInbox("search acme docks", false, true)
	if !ok2 || inbox2 != lease.Inbox() || id2 == 0 {
		t.Fatalf("append 2 = (%v, %d, %v), want (%v, >0, true)", inbox2, id2, ok2, lease.Inbox())
	}
	// Append 3: extra clause ("also cc bob").
	if _, _, ok3 := hub.tryAppendLiveVoiceDirectiveWithInbox("also cc bob", false, true); !ok3 {
		t.Fatal("append 3 failed")
	}

	// Cumulative intent MUST retain ALL prohibitions across multiple appends.
	curIntent := hub.currentUserIntent()
	for _, want := range []string{"Open Mail", "don't click send", "search acme docks", "also cc bob"} {
		if !strings.Contains(curIntent, want) {
			t.Fatalf("cumulative UserIntent missing %q: %q", want, curIntent)
		}
	}

	// Shadow STT CORRECT on queued append 2 must patch TurnInbox in place AND
	// surgically replace ONLY "search acme docks" in UserIntent without dropping
	// "don't click send" or "also cc bob".
	doneCorr := make(chan struct{}, 1)
	hub.sttShadowMu.Lock()
	hub.sttShadowVerifyFn = func(_ context.Context, _ []byte, _ string, _ []string) (sttShadowVerdict, error) {
		defer func() { doneCorr <- struct{}{} }()
		return sttShadowVerdict{Verdict: "CORRECT", Text: "search AcmeTool docs"}, nil
	}
	hub.sttShadowMu.Unlock()
	hub.launchAsyncAppendSTTShadow(
		1,
		lease.Gen(),
		inbox2,
		id2,
		"search acme docks",
		"Open Mail don't click send",
		true,
		wavBytes,
		pcmBytes,
	)
	select {
	case <-doneCorr:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for startup CORRECT verifyFn")
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(hub.currentUserIntent(), "search AcmeTool docs") {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	afterCorr := hub.currentUserIntent()
	for _, want := range []string{"Open Mail", "don't click send", "search AcmeTool docs", "also cc bob"} {
		if !strings.Contains(afterCorr, want) {
			t.Fatalf("patched UserIntent missing %q: %q", want, afterCorr)
		}
	}

	// Append 4: phantom noise -> Shadow STT NOISE retracts ONLY append 4 from TurnInbox & intent.
	inbox4, id4, ok4 := hub.tryAppendLiveVoiceDirectiveWithInbox("phantom cough", false, true)
	if !ok4 {
		t.Fatal("append 4 failed")
	}
	doneNoise := make(chan struct{}, 1)
	hub.sttShadowMu.Lock()
	hub.sttShadowVerifyFn = func(_ context.Context, _ []byte, _ string, _ []string) (sttShadowVerdict, error) {
		defer func() { doneNoise <- struct{}{} }()
		return sttShadowVerdict{Verdict: "NOISE"}, nil
	}
	hub.sttShadowMu.Unlock()
	hub.launchAsyncAppendSTTShadow(1, lease.Gen(), inbox4, id4, "phantom cough", afterCorr, false, wavBytes, pcmBytes)
	select {
	case <-doneNoise:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for startup NOISE verifyFn")
	}

	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if !strings.Contains(hub.currentUserIntent(), "phantom cough") {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	appends := live.TurnDirectiveGoalTexts(lease.Inbox().Drain())
	deep := lease.Inbox().TakePromoteDeep()
	if !deep {
		t.Fatal("expected patched deep=true to propagate to TurnInbox")
	}
	joined := strings.Join(appends, " | ")
	if strings.Contains(joined, "phantom cough") || !strings.Contains(joined, "search AcmeTool docs") ||
		!strings.Contains(joined, "don't click send") {
		t.Fatalf("unexpected final inbox appends: %v", appends)
	}
	afterNoise := hub.currentUserIntent()
	if strings.Contains(afterNoise, "phantom cough") || !strings.Contains(afterNoise, "don't click send") ||
		!strings.Contains(afterNoise, "also cc bob") {
		t.Fatalf("unexpected UserIntent after surgical NOISE removal: %q", afterNoise)
	}
}

func TestOSReactiveEventFIFOOrderingPreventsPrivacyInversion(t *testing.T) {
	t.Parallel()
	st, err := store.Open(filepath.Join(t.TempDir(), "os-fifo.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	hub, err := NewHub(HubConfig{
		Store:  st,
		Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })
	sess, err := live.Start(context.Background(), live.Config{
		FastHandsMode:  true,
		SessionContext: hub.sessionCtx,
		FrameInterval:  time.Hour,
		TimerTick:      time.Hour,
		FunnelConfig:   &live.FunnelConfig{},
		LiveStarter: func(lctx context.Context, _ agent.Agent, _ agent.LiveRunConfig) (agent.LiveSession, iter.Seq2[*session.Event, error], error) {
			seq := func(yield func(*session.Event, error) bool) { <-lctx.Done() }
			return testNoopLiveSession{}, seq, nil
		},
	})
	if err != nil {
		t.Fatalf("live.Start: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	hub.mu.Lock()
	hub.session = sess
	hub.mu.Unlock()

	// Rapidly alternate non-denylisted -> denylisted 50 times ending on denylisted=true.
	// FIFO worker + superseded seq guard MUST guarantee final state is denylisted=true
	// and never inverted back to false by an out-of-order goroutine.
	for i := 0; i < 50; i++ {
		hub.handleOSReactiveEvent(map[string]any{
			"type":   "os_reactive_event",
			"source": "os:workspace",
			"payload": map[string]any{
				"app_name":   "Chrome",
				"denylisted": false,
			},
		})
		hub.handleOSReactiveEvent(map[string]any{
			"type":   "os_reactive_event",
			"source": "os:workspace",
			"payload": map[string]any{
				"app_name":   "1Password",
				"denylisted": true,
			},
		})
	}

	// Wait for FIFO worker to drain.
	done := make(chan struct{})
	hub.enqueueOSEvent(func() { close(done) })
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for OS event FIFO worker to drain")
	}

	if !hub.isPrivacyPaused() {
		t.Fatal("expected Hub privacy paused after ending on denylisted=true")
	}
	if !hub.sessionCtx.Snapshot().Denylisted {
		t.Fatal("expected SessionContext.Denylisted=true without privacy inversion")
	}
	if fnl := sess.Funnel(); fnl != nil && !fnl.IsDenylisted() {
		t.Fatal("expected ReactiveFunnel.IsDenylisted()=true without privacy inversion")
	}
}

func TestStartSessionVsStopAllAndHubCloseNoZombieSession(t *testing.T) {
	t.Parallel()
	newFactoryHub := func(t *testing.T) (*Hub, chan struct{}, chan struct{}, *atomic.Int32) {
		t.Helper()
		st, err := store.Open(filepath.Join(t.TempDir(), "zombie.db"))
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		t.Cleanup(func() { _ = st.Close() })

		dialing := make(chan struct{}, 1)
		releaseDial := make(chan struct{})
		var closedCount atomic.Int32

		hub, err := NewHub(HubConfig{
			Store:  st,
			Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
			SessionFactory: func(ctx context.Context, cfg live.Config) (*live.Session, error) {
				select {
				case dialing <- struct{}{}:
				default:
				}
				<-releaseDial
				cfg.FrameInterval = time.Hour
				cfg.TimerTick = time.Hour
				cfg.LiveStarter = func(lctx context.Context, _ agent.Agent, _ agent.LiveRunConfig) (agent.LiveSession, iter.Seq2[*session.Event, error], error) {
					seq := func(yield func(*session.Event, error) bool) { <-lctx.Done() }
					return trackingCloseLiveSession{onClose: func() { closedCount.Add(1) }}, seq, nil
				}
				return live.Start(ctx, cfg)
			},
		})
		if err != nil {
			t.Fatalf("NewHub: %v", err)
		}
		return hub, dialing, releaseDial, &closedCount
	}

	t.Run("StopAll_aborts_inflight_StartSession", func(t *testing.T) {
		hub, dialing, releaseDial, closedCount := newFactoryHub(t)
		t.Cleanup(func() { _ = hub.Close() })

		errCh := make(chan error, 1)
		go func() {
			errCh <- hub.StartSession(context.Background(), true)
		}()
		<-dialing
		hub.StopAll("user_stop")
		close(releaseDial)

		err := <-errCh
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled when StopAll raced StartSession, got %v", err)
		}
		if hub.Session() != nil {
			t.Fatal("zombie session published after StopAll")
		}
		if closedCount.Load() == 0 {
			t.Fatal("expected aborted dialed session to be closed immediately")
		}
	})

	t.Run("HubClose_aborts_inflight_StartSession", func(t *testing.T) {
		hub, dialing, releaseDial, closedCount := newFactoryHub(t)

		errCh := make(chan error, 1)
		go func() {
			errCh <- hub.StartSession(context.Background(), true)
		}()
		<-dialing
		if err := hub.Close(); err != nil {
			t.Fatalf("hub.Close: %v", err)
		}
		close(releaseDial)

		err := <-errCh
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled when Hub.Close raced StartSession, got %v", err)
		}
		if hub.Session() != nil {
			t.Fatal("zombie session published after Hub.Close")
		}
		// Either live.Start exited immediately on canceled sessParentCtx or sess.Close ran.
		_ = closedCount.Load()
	})
}

type trackingCloseLiveSession struct {
	onClose func()
}

func (trackingCloseLiveSession) Send(_ agent.LiveRequest) error { return nil }
func (s trackingCloseLiveSession) Close() error {
	if s.onClose != nil {
		s.onClose()
	}
	return nil
}

func TestSpeculativePartialCancelAndEpochGuards(t *testing.T) {
	t.Parallel()
	st, err := store.Open(filepath.Join(t.TempDir(), "spec-partial.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	hub, err := NewHub(HubConfig{
		Store:  st,
		Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() {
		hub.mu.Lock()
		hub.host = nil
		hub.mu.Unlock()
		_ = hub.Close()
	})

	hub.mu.Lock()
	hub.host = &hostConn{hostID: "h1", platform: "darwin"}
	hub.mu.Unlock()
	sess := hub.ensureTestLiveSession(context.Background())

	// fireDecisionStreamChunk MUST NOT launch after session is replaced (stale session guard).
	oldSess := sess
	hub.StopSession("restart")
	_ = hub.ensureTestLiveSession(context.Background())
	beforeGen := hub.CurrentGen()
	hub.partialMu.Lock()
	hub.partialSpec.decStreamGen++
	gen := hub.partialSpec.decStreamGen
	hub.partialMu.Unlock()
	hub.fireDecisionStreamChunk(oldSess, gen, oldSess.TurnSeq(), hub.stopEpoch.Load(), "Open calculator.", true)
	if hub.CurrentGen() != beforeGen {
		t.Fatal("expected stale session fireDecisionStreamChunk NOT to launch a turn")
	}
}

func TestObserverBroadcastNonBlockingAndEvictsSlowObserver(t *testing.T) {
	t.Parallel()
	hub, ts, _, _ := newTestServer(t)
	obsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws"

	conn, _, err := websocket.Dial(context.Background(), obsURL, nil)
	if err != nil {
		t.Fatalf("dial /ws: %v", err)
	}
	defer func() { _ = conn.CloseNow() }()

	// Wait until observer is registered.
	var obs *observerClient
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		hub.mu.RLock()
		for c := range hub.observers {
			obs = c
		}
		hub.mu.RUnlock()
		if obs != nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if obs == nil {
		t.Fatal("observer never registered")
	}

	// Freeze the observer's write goroutine by holding obs.mu, then flood > observerSendQueueCap frames.
	obs.mu.Lock()
	t0 := time.Now()
	for i := 0; i < observerSendQueueCap+32; i++ {
		hub.broadcastObservers(map[string]any{"type": "ping", "seq": i})
	}
	elapsed := time.Since(t0)
	obs.mu.Unlock()

	if elapsed > 100*time.Millisecond {
		t.Fatalf("broadcastObservers stalled on slow observer: %v", elapsed)
	}

	// Slow overflowing observer MUST be evicted from hub.observers promptly.
	evictDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(evictDeadline) {
		hub.mu.RLock()
		_, stillPresent := hub.observers[obs]
		hub.mu.RUnlock()
		if !stillPresent {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("expected slow overflowing observer to be evicted from hub.observers")
}

func TestHandleUserYieldCancelsActiveTurnAndSuppressesProactiveFunnel(t *testing.T) {
	t.Parallel()
	st, err := store.Open(filepath.Join(t.TempDir(), "yield-proactive.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	hub, err := NewHub(HubConfig{
		Store:  st,
		Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })

	// 1. handleUserYield with no pending confirm cancels active TurnController turn.
	lease, turnCtx := hub.BeginTurn(1, "fill form", context.Background(), time.Minute, true, nil)
	hub.handleUserYield("user_moved_mouse")
	if turnCtx.Err() == nil {
		lease.Release()
		t.Fatal("expected handleUserYield (no pending confirm) to cancel active TurnController turn")
	}
	lease.Release()

	// 2. While hostSafetyState == "yielded", host safety must report paused.
	if !hub.isHostSafetyPaused() {
		t.Fatal("expected isHostSafetyPaused() == true while hostSafetyState==yielded")
	}

	// 3. While hostSafetyState == "stopped", host safety must also report paused.
	hub.mu.Lock()
	hub.hostSafetyState = "stopped"
	hub.mu.Unlock()
	if !hub.isHostSafetyPaused() {
		t.Fatal("expected isHostSafetyPaused() == true while hostSafetyState==stopped")
	}
}

func TestFinalizeFastHandsTurnPendingDirectivesGuards(t *testing.T) {
	t.Parallel()
	st, err := store.Open(filepath.Join(t.TempDir(), "finalize-followup.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	hub, err := NewHub(HubConfig{
		Store:  st,
		Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })
	sess, err := live.Start(context.Background(), live.Config{
		FastHandsMode:  true,
		SessionContext: hub.sessionCtx,
		FrameInterval:  time.Hour,
		TimerTick:      time.Hour,
		FunnelConfig:   &live.FunnelConfig{},
		LiveStarter: func(lctx context.Context, _ agent.Agent, _ agent.LiveRunConfig) (agent.LiveSession, iter.Seq2[*session.Event, error], error) {
			seq := func(yield func(*session.Event, error) bool) { <-lctx.Done() }
			return testNoopLiveSession{}, seq, nil
		},
	})
	if err != nil {
		t.Fatalf("live.Start: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	hub.mu.Lock()
	hub.session = sess
	hub.mu.Unlock()

	// 1. Stale turn (!isLatestTurn) MUST NOT launch PendingDirectives follow-up or preempt newer turn.
	lease1, ctx1 := hub.BeginTurn(1, "old turn", context.Background(), time.Minute, true, nil)
	lease2, ctx2 := hub.BeginTurn(2, "newer turn", context.Background(), time.Minute, true, nil)
	gen2 := lease2.Gen()

	(&turnRun{hub: hub, spec: turnSpec{Origin: originUserFastHands}, startSess: sess, turnSeq: 1, clean: "old turn", lease: lease1, ctx: ctx1}).finish(
		live.TurnResult{
			CompletedNormally: true,
			PendingDirectives: []string{"stale follow up"},
		},
		nil,
	)
	if ctx2.Err() != nil || hub.CurrentGen() != gen2 {
		lease2.Release()
		t.Fatalf(
			"stale turn PendingDirectives preempted newer turn: ctx2Err=%v gen=%d want=%d",
			ctx2.Err(),
			hub.CurrentGen(),
			gen2,
		)
	}
	lease2.Release()

	// 2. Latest turn with PendingDirectives MUST preserve funnel goal and cumulative UserIntent.
	tSeq3 := sess.AdvanceVoiceTurnForTest()
	lease3, ctx3 := hub.BeginTurn(
		tSeq3,
		"open mail and don't send",
		context.Background(),
		time.Minute,
		true,
		nil,
	)
	hub.setUserIntent("open mail and don't send")
	sess.Funnel().SetGoal(tSeq3, "open mail and don't send", false)
	if !sess.Funnel().HasActiveGoal() {
		t.Fatal("setup: expected active ReactiveFunnel goal before turnRun.finish")
	}

	(&turnRun{hub: hub, spec: turnSpec{Origin: originUserFastHands}, startSess: sess, turnSeq: tSeq3, clean: "open mail and don't send", lease: lease3, ctx: ctx3}).finish(
		live.TurnResult{
			CompletedNormally: true,
			PendingDirectives: []string{"add bob to cc"},
		},
		nil,
	)

	if !sess.Funnel().HasActiveGoal() {
		t.Fatal("expected finalizeFastHandsTurn to keep ReactiveFunnel goal active when launching follow-up")
	}
	intent := hub.currentUserIntent()
	if !strings.Contains(intent, "don't send") || !strings.Contains(intent, "add bob to cc") {
		t.Fatalf("expected follow-up turn to preserve cumulative UserIntent with prohibition, got %q", intent)
	}
	hub.CancelActive("test_cleanup")
	if hub.planner != nil {
		hub.planner.Cancel()
	}
}

func TestStatusScrubsSessionContextSecretsAndSessionStopEpochGuard(t *testing.T) {
	hub, ts, st, _ := newTestServer(t)

	// Populate SessionContext with secrets and verify GET /api/status scrubs them.
	fakeAIKey := "AIza" + "SyAbCdEfGhIjKlMnOpQrStUvWxYz1234567"
	hub.sessionCtx.SetGoal(1, "Use Bearer sk-secret-token-9999999999999 and "+fakeAIKey, false, nil)
	hub.sessionCtx.RecordTurn("user", "text", "password=SuperSecretPass123", 1)

	resp, err := http.Get(ts.URL + "/api/status")
	if err != nil {
		t.Fatalf("GET /api/status: %v", err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	body := string(raw)
	for _, secret := range []string{"sk-secret-token-9999999999999", fakeAIKey, "SuperSecretPass123"} {
		if strings.Contains(body, secret) {
			t.Fatalf("secret %q leaked into GET /api/status session_context: %s", secret, body)
		}
	}

	// Verify session_stop delayed StopAll does NOT kill a quick restart within 150ms.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := st.SavePairedHost("h-stop-guard", "Mac", "darwin", "sec-stop-guard"); err != nil {
		t.Fatalf("SavePairedHost: %v", err)
	}
	hostWS, err := dialAndAuth(t, ctx, wsURL(ts.URL, "/host"), "h-stop-guard", "sec-stop-guard")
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

	sess := hub.ensureTestLiveSession(ctx)
	if sess == nil {
		t.Fatal("ensureTestLiveSession returned nil")
	}
	// Send session_stop followed immediately (<150ms) by session_start.
	stopRaw, _ := json.Marshal(map[string]any{"type": "session_stop"})
	startRaw, _ := json.Marshal(map[string]any{"type": "session_start", "text_only": true})
	if err := hostWS.Write(ctx, websocket.MessageText, stopRaw); err != nil {
		t.Fatalf("write session_stop: %v", err)
	}
	time.Sleep(15 * time.Millisecond)
	if err := hostWS.Write(ctx, websocket.MessageText, startRaw); err != nil {
		t.Fatalf("write session_start: %v", err)
	}
	// Wait past the 150ms flush window and verify the restarted session is STILL alive!
	time.Sleep(260 * time.Millisecond)
	if hub.Session() == nil {
		t.Fatal("expected delayed session_stop StopAll NOT to kill session restarted within 150ms")
	}
}

func TestHostConnSendJSONCanceledRequestCtxDoesNotCloseHostWS(t *testing.T) {
	t.Parallel()
	hub, ts, st, _ := newTestServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if _, err := st.SavePairedHost("h-send-ctx", "Mac", "darwin", "sec-send-ctx"); err != nil {
		t.Fatalf("SavePairedHost: %v", err)
	}
	hostWS, err := dialAndAuth(t, ctx, wsURL(ts.URL, "/host"), "h-send-ctx", "sec-send-ctx")
	if err != nil {
		t.Fatalf("dialAndAuth: %v", err)
	}
	defer func() { _ = hostWS.CloseNow() }()

	recvCh := make(chan map[string]any, 16)
	go func() {
		for {
			_, raw, rerr := hostWS.Read(ctx)
			if rerr != nil {
				return
			}
			var m map[string]any
			if json.Unmarshal(raw, &m) == nil {
				recvCh <- m
			}
		}
	}()

	hub.mu.RLock()
	hc := hub.host
	hub.mu.RUnlock()
	if hc == nil {
		t.Fatal("expected connected hostConn")
	}

	// 1. Pre-canceled request ctx returns context.Canceled cleanly without closing /host.
	canceledCtx, cancelReq := context.WithCancel(context.Background())
	cancelReq()
	if err := hc.sendJSON(canceledCtx, map[string]any{"type": "request_frame"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("sendJSON(canceledCtx) = %v, want context.Canceled", err)
	}

	// 2. Racing request ctx cancellation against concurrent sendJSON must NEVER tear down /host.
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(seq int) {
			defer wg.Done()
			rctx, rcancel := context.WithCancel(context.Background())
			go func() {
				time.Sleep(time.Duration(seq%3) * time.Millisecond)
				rcancel()
			}()
			_ = hc.sendJSON(rctx, map[string]any{"type": "ping", "seq": seq})
		}(i)
	}
	wg.Wait()

	// 3. Subsequent normal sendJSON MUST succeed and arrive on the same /host WebSocket!
	if err := hc.sendJSON(ctx, map[string]any{"type": "sentinel_alive", "ok": true}); err != nil {
		t.Fatalf("subsequent sendJSON failed — /host WS was torn down: %v", err)
	}
	deadline := time.After(2 * time.Second)
	for {
		select {
		case m := <-recvCh:
			if m["type"] == "sentinel_alive" {
				return
			}
		case <-deadline:
			t.Fatal("timed out waiting for sentinel_alive on /host after canceled request ctx")
		}
	}
}

func TestSessionStopCancelsTurnSynchronouslyBefore150msFlush(t *testing.T) {
	t.Parallel()
	hub, ts, st, _ := newTestServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if _, err := st.SavePairedHost("h-sync-stop", "Mac", "darwin", "sec-sync-stop"); err != nil {
		t.Fatalf("SavePairedHost: %v", err)
	}
	hostWS, err := dialAndAuth(t, ctx, wsURL(ts.URL, "/host"), "h-sync-stop", "sec-sync-stop")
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

	sess := hub.ensureTestLiveSession(ctx)
	if sess == nil {
		t.Fatal("ensureTestLiveSession returned nil")
	}
	lease, turnCtx := hub.BeginTurn(1, "long running turn", context.Background(), time.Minute, true, nil)
	defer lease.Release()

	stopRaw, _ := json.Marshal(map[string]any{"type": "session_stop"})
	startRaw, _ := json.Marshal(map[string]any{"type": "session_start", "text_only": true})
	if err := hostWS.Write(ctx, websocket.MessageText, stopRaw); err != nil {
		t.Fatalf("write session_stop: %v", err)
	}
	// Prior turn MUST be canceled immediately (<100ms), BEFORE the 150ms flush window,
	// even when session_start arrives right away.
	select {
	case <-turnCtx.Done():
	case <-time.After(100 * time.Millisecond):
		t.Fatal("expected session_stop to cancel active turn synchronously before 150ms audio flush")
	}
	if err := hostWS.Write(ctx, websocket.MessageText, startRaw); err != nil {
		t.Fatalf("write session_start: %v", err)
	}
}

func TestFinalizeFastHandsTurnFollowUpGuardsSafetyAndPrivacyAndNoAutoResume(t *testing.T) {
	t.Parallel()
	st, err := store.Open(filepath.Join(t.TempDir(), "finalize-guard.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()
	hub, err := NewHub(HubConfig{
		Store:  st,
		Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })

	// 1. Yielded host must NOT launch PendingDirectives follow-up and must stay yielded.
	hub.mu.Lock()
	hub.hostSafetyState = "yielded"
	hub.mu.Unlock()
	leaseY, ctxY := hub.BeginTurn(1, "open notes", context.Background(), time.Minute, true, nil)
	genBeforeY := leaseY.Gen()
	(&turnRun{hub: hub, spec: turnSpec{Origin: originUserFastHands}, turnSeq: 1, clean: "open notes", lease: leaseY, ctx: ctxY}).finish(
		live.TurnResult{
			CompletedNormally: true,
			PendingDirectives: []string{"type hello"},
		},
		nil,
	)
	if got := hub.CurrentGen(); got != genBeforeY {
		t.Fatalf("expected yielded host NOT to launch follow-up turn (gen %d -> %d)", genBeforeY, got)
	}
	hub.mu.RLock()
	stAfterY := hub.hostSafetyState
	hub.mu.RUnlock()
	if stAfterY != "yielded" {
		t.Fatalf("expected hostSafetyState to remain yielded, got %q", stAfterY)
	}

	// 2. Privacy-paused (denylisted) workspace must NOT launch PendingDirectives follow-up.
	hub.mu.Lock()
	hub.hostSafetyState = "active"
	hub.mu.Unlock()
	hub.sessionCtx.UpdateWorkspace("1Password", "com.1password.1password", "", true)
	leaseP, ctxP := hub.BeginTurn(2, "open vault", context.Background(), time.Minute, true, nil)
	genBeforeP := leaseP.Gen()
	(&turnRun{hub: hub, spec: turnSpec{Origin: originUserFastHands}, turnSeq: 2, clean: "open vault", lease: leaseP, ctx: ctxP}).finish(
		live.TurnResult{
			CompletedNormally: true,
			PendingDirectives: []string{"copy password"},
		},
		nil,
	)
	if got := hub.CurrentGen(); got != genBeforeP {
		t.Fatalf("expected privacy-paused host NOT to launch follow-up turn (gen %d -> %d)", genBeforeP, got)
	}
}
