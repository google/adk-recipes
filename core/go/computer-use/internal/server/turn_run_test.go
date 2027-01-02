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
	"fmt"
	"iter"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"

	"github.com/google/adk-recipes/core/go/computer-use/internal/decisions/clickdriver"
	"github.com/google/adk-recipes/core/go/computer-use/internal/live"
	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/core/go/computer-use/internal/safety"
	"github.com/google/adk-recipes/core/go/computer-use/internal/store"
)

func newTurnRunTestHub(t *testing.T, clock func() time.Time) (*Hub, *live.Session, *hostConn, <-chan map[string]any) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "turn-run.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	const (
		localID     = "turn-run-host"
		localSecret = "turn-run-secret-0123456789abcdef"
	)
	hub, err := NewHub(HubConfig{
		Store:             st,
		Safety:            safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
		Clock:             clock,
		LocalHostID:       localID,
		LocalHostSecret:   localSecret,
		FastHandsOverride: optStr("1"),
		STTShadowOverride: optStr("0"),
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })

	// Install a fast local mock GenAI planner so async follow-ups never dial external APIs.
	geminiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "streamGenerateContent") {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write(
				[]byte(
					"data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"Done.\"}]}}]}\n\n",
				),
			)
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
	hub.planner = live.NewPlanner(live.Config{
		GenAIClient:    gClient,
		Mailbox:        hub.mailbox,
		Executor:       hub.executor,
		SessionContext: hub.sessionCtx,
		HostBridge:     hub,
		Settings: func() protocol.Settings {
			return protocol.DefaultSettings()
		},
	})
	_, _ = hub.mailbox.Update(1, 320, 200, makeValidJPEG(t))

	funnelOn := true
	sess, err := live.Start(context.Background(), live.Config{
		Mailbox:        hub.mailbox,
		Executor:       hub.executor,
		HostBridge:     hub,
		SessionContext: hub.sessionCtx,
		FunnelConfig:   &live.FunnelConfig{Enabled: &funnelOn},
		Settings:       func() protocol.Settings { return protocol.DefaultSettings() },
		LiveStarter: func(lctx context.Context, _ agent.Agent, _ agent.LiveRunConfig) (agent.LiveSession, iter.Seq2[*session.Event, error], error) {
			seq := func(yield func(*session.Event, error) bool) { <-lctx.Done() }
			return &noopServerLiveSession{}, seq, nil
		},
	})
	if err != nil {
		t.Fatalf("live.Start: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close() })

	ts := httptest.NewServer(hub.Handler())
	t.Cleanup(ts.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	hostWS, err := dialAndAuth(t, ctx, wsURL(ts.URL, "/host"), localID, localSecret)
	if err != nil {
		t.Fatalf("dial /host: %v", err)
	}
	t.Cleanup(func() { _ = hostWS.CloseNow() })

	hostFrames := make(chan map[string]any, 64)
	go func() {
		for {
			_, raw, err := hostWS.Read(context.Background())
			if err != nil {
				return
			}
			var env map[string]any
			if json.Unmarshal(raw, &env) == nil {
				select {
				case hostFrames <- env:
				default:
				}
			}
		}
	}()

	hub.mu.Lock()
	hub.session = sess
	hc := hub.host
	hub.mu.Unlock()
	return hub, sess, hc, hostFrames
}

func waitForHostFrameType(
	t *testing.T,
	ch <-chan map[string]any,
	wantType string,
	timeout time.Duration,
) map[string]any {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case frame := <-ch:
			if frame["type"] == wantType {
				return frame
			}
		case <-deadline:
			t.Fatalf("timed out waiting for host frame type=%q", wantType)
		}
	}
}

func TestTurnRunOriginMatrix(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name               string
		origin             turnOrigin
		initSafety         string
		wantSafetyAfter    string
		wantIntentChanged  bool
		wantAutonomousOpt  bool
		wantFunnelGoalSet  bool
		wantCooldownOnMut  bool
		wantEmitTurnEnd    bool
		wantFollowUpLaunch bool
	}{
		{
			name:               "user_fast_hands",
			origin:             originUserFastHands,
			initSafety:         "yielded",
			wantSafetyAfter:    "active",
			wantIntentChanged:  true,
			wantAutonomousOpt:  false,
			wantFunnelGoalSet:  true,
			wantCooldownOnMut:  true,
			wantEmitTurnEnd:    true,
			wantFollowUpLaunch: true,
		},
		{
			name:               "user_direct_voice",
			origin:             originUserDirectVoice,
			initSafety:         "yielded",
			wantSafetyAfter:    "active",
			wantIntentChanged:  true,
			wantAutonomousOpt:  false,
			wantFunnelGoalSet:  true,
			wantCooldownOnMut:  true,
			wantEmitTurnEnd:    true,
			wantFollowUpLaunch: true,
		},
		{
			name:               "run_command",
			origin:             originRunCommand,
			initSafety:         "stopped",
			wantSafetyAfter:    "active",
			wantIntentChanged:  true,
			wantAutonomousOpt:  false,
			wantFunnelGoalSet:  true,
			wantCooldownOnMut:  true,
			wantEmitTurnEnd:    true,
			wantFollowUpLaunch: true,
		},
		{
			name:               "external_workflow",
			origin:             originExternalWorkflow,
			initSafety:         "stopped",
			wantSafetyAfter:    "active",
			wantIntentChanged:  true,
			wantAutonomousOpt:  false,
			wantFunnelGoalSet:  true,
			wantCooldownOnMut:  true,
			wantEmitTurnEnd:    true,
			wantFollowUpLaunch: true,
		},
		{
			name:               "direct_audio",
			origin:             originDirectAudio,
			initSafety:         "yielded",
			wantSafetyAfter:    "active",
			wantIntentChanged:  false, // updated via OnAudioTranscript
			wantAutonomousOpt:  false,
			wantFunnelGoalSet:  false,
			wantCooldownOnMut:  true,
			wantEmitTurnEnd:    true,
			wantFollowUpLaunch: true,
		},
		{
			name:               "proactive",
			origin:             originProactive,
			initSafety:         "yielded",
			wantSafetyAfter:    "yielded",
			wantIntentChanged:  false,
			wantAutonomousOpt:  true,
			wantFunnelGoalSet:  false,
			wantCooldownOnMut:  false,
			wantEmitTurnEnd:    true,
			wantFollowUpLaunch: false, // host remains yielded -> blocked
		},
		{
			name:               "shadow_relaunch",
			origin:             originShadowRelaunch,
			initSafety:         "yielded",
			wantSafetyAfter:    "yielded",
			wantIntentChanged:  true,
			wantAutonomousOpt:  false,
			wantFunnelGoalSet:  false,
			wantCooldownOnMut:  true,
			wantEmitTurnEnd:    true,
			wantFollowUpLaunch: false, // host remains yielded -> blocked
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			now := time.Now()
			hub, sess, hc, hostFrames := newTurnRunTestHub(t, func() time.Time { return now })

			hub.setUserIntent("baseline intent")
			hub.mu.Lock()
			hub.hostSafetyState = tc.initSafety
			hub.mu.Unlock()

			spec := turnSpec{
				Origin:            tc.origin,
				Host:              hc,
				Text:              "Open Notes and check draft",
				Source:            "text",
				InitialFrameFresh: true,
			}
			if tc.origin == originDirectAudio {
				spec.Text = ""
				spec.AudioWAV = wrapPCM16kWAV(make([]byte, 3200))
			}

			tr, err := hub.beginTurn(context.Background(), spec)
			if err != nil {
				t.Fatalf("beginTurn(%s): %v", tc.origin, err)
			}

			hub.mu.RLock()
			gotSafety := hub.hostSafetyState
			gotMode := hub.mode
			hub.mu.RUnlock()
			if gotSafety != tc.wantSafetyAfter {
				t.Fatalf("hostSafetyState=%q, want %q", gotSafety, tc.wantSafetyAfter)
			}
			if gotMode != "acting" {
				t.Fatalf("mode=%q during active turn, want acting", gotMode)
			}
			if tr.opts.Autonomous != tc.wantAutonomousOpt {
				t.Fatalf("opts.Autonomous=%v, want %v", tr.opts.Autonomous, tc.wantAutonomousOpt)
			}
			if gotIntent := hub.currentUserIntent(); (gotIntent != "baseline intent") != tc.wantIntentChanged {
				t.Fatalf(
					"userIntent=%q (changed=%v), want changed=%v",
					gotIntent,
					gotIntent != "baseline intent",
					tc.wantIntentChanged,
				)
			}
			if gotGoal := sess.Funnel().HasActiveGoal(); gotGoal != tc.wantFunnelGoalSet {
				t.Fatalf("funnel.HasActiveGoal()=%v, want %v", gotGoal, tc.wantFunnelGoalSet)
			}

			// 1. Reply-only completion (MutatingSteps == 0) must NOT trigger full mutating proactive cooldown.
			tr.finish(live.TurnResult{
				CompletedNormally: true,
				MutatingSteps:     0,
				Source:            "planner",
				Model:             "gemini-helium",
			}, nil)
			// Second release must be an idempotent no-op.
			tr.release()
			if hub.FastHandsActive() {
				t.Fatal("expected FastHandsActive()==false after finish")
			}
			if tc.wantEmitTurnEnd {
				ev := waitForHostFrameType(t, hostFrames, "turn_end", 2*time.Second)
				if ev["reason"] != "completed" {
					t.Fatalf("expected turn_end reason=completed, got %+v", ev)
				}
			}
			if tc.wantFunnelGoalSet && sess.Funnel().HasActiveGoal() {
				t.Fatal("expected non-watch completed turn to clear ReactiveFunnel goal")
			}

			// 2. Mutating completion records proactive cooldown for user-initiated origins only.
			hub.specMu.Lock()
			hub.lastUserTurnDoneAt = time.Time{}
			hub.specMu.Unlock()
			trMut, err := hub.beginTurn(context.Background(), spec)
			if err != nil {
				t.Fatalf("beginTurn(mutating): %v", err)
			}
			trMut.finish(live.TurnResult{
				CompletedNormally: true,
				MutatingSteps:     2,
				Source:            "planner",
				Model:             "gemini-helium",
			}, nil)
			cooling, _ := hub.withinProactiveCooldown()
			if cooling != tc.wantCooldownOnMut {
				t.Fatalf("withinProactiveCooldown()=%v, want %v", cooling, tc.wantCooldownOnMut)
			}

			// 3. PendingDirectives follow-up relaunch uses lease.IngressSeq() and respects maxTurnFollowUps.
			trFU, err := hub.beginTurn(context.Background(), spec)
			if err != nil {
				t.Fatalf("beginTurn(followUp): %v", err)
			}
			genBeforeFU := trFU.lease.Gen()
			ingressBeforeFU := trFU.lease.IngressSeq()
			trFU.finish(live.TurnResult{
				CompletedNormally: true,
				PendingDirectives: []string{"and save a copy"},
				Source:            "planner",
				Model:             "gemini-helium",
			}, nil)
			if tc.wantFollowUpLaunch {
				if hub.CurrentGen() <= genBeforeFU {
					t.Fatalf("expected PendingDirectives to launch follow-up turn (gen stayed %d)", genBeforeFU)
				}
				if gotIng := hub.CommittedIngressSeq(); gotIng != ingressBeforeFU {
					t.Fatalf("expected follow-up to preserve origin IngressSeq %d, got %d", ingressBeforeFU, gotIng)
				}
				// Wait for async follow-up to finish cleanly before next check.
				waitForCondition(t, 3*time.Second, "follow-up settled", func() bool {
					return !hub.FastHandsActive()
				})
			} else if hub.CurrentGen() != genBeforeFU {
				t.Fatalf(
					"expected yielded origin %s NOT to launch follow-up (gen %d -> %d)",
					tc.origin,
					genBeforeFU,
					hub.CurrentGen(),
				)
			}

			// 4. Depth cap: FollowUpDepth == maxTurnFollowUps never relaunches another follow-up.
			cappedSpec := spec
			cappedSpec.FollowUpDepth = maxTurnFollowUps
			trCap, err := hub.beginTurn(context.Background(), cappedSpec)
			if err != nil {
				t.Fatalf("beginTurn(capped): %v", err)
			}
			genCap := trCap.lease.Gen()
			trCap.finish(live.TurnResult{
				CompletedNormally: true,
				PendingDirectives: []string{"infinite loop directive"},
				Source:            "planner",
				Model:             "gemini-helium",
			}, nil)
			if hub.CurrentGen() != genCap {
				t.Fatalf(
					"expected FollowUpDepth=%d to stop follow-up chain (gen %d -> %d)",
					maxTurnFollowUps,
					genCap,
					hub.CurrentGen(),
				)
			}
		})
	}
}

func TestTurnRunSkipsFrameRefreshForScrollAndBitmapAndRejectsStaleEpoch(t *testing.T) {
	t.Parallel()
	hub, _, hc, _ := newTurnRunTestHub(t, time.Now)

	// Scroll and bitmap_32x20 fast-paths skip ensureFreshFrameForTurn when a mailbox frame exists.
	for _, pred := range []*clickdriver.ClickPrediction{
		{Action: "scroll_down", Confidence: 0.95},
		{Strategy: clickdriver.BitmapStrategy32x20, Action: "click", X: 100, Y: 100, Confidence: 0.9},
	} {
		tr, err := hub.beginTurn(context.Background(), turnSpec{
			Origin:              originUserDirectVoice,
			Host:                hc,
			Text:                "scroll down",
			PrecomputedDecision: pred,
		})
		if err != nil {
			t.Fatalf("beginTurn(%+v): %v", pred, err)
		}
		if !tr.opts.SkipInitialFrameRefresh {
			tr.release()
			t.Fatalf("expected SkipInitialFrameRefresh=true for %+v", pred)
		}
		tr.release()
	}

	// Stale StartStopEpoch rejects cleanly without acquiring a lease.
	staleEpoch := hub.stopEpoch.Load()
	hub.stopEpoch.Add(1)
	if _, err := hub.beginTurn(context.Background(), turnSpec{
		Origin:         originUserFastHands,
		Host:           hc,
		Text:           "Open Safari",
		StartStopEpoch: staleEpoch,
	}); !errors.Is(err, errTurnAborted) {
		t.Fatalf("expected errTurnAborted on stale StartStopEpoch, got %v", err)
	}
	if hub.FastHandsActive() {
		t.Fatal("stale StartStopEpoch must not leak an active TurnLease")
	}
}

func TestHubInterruptScopesAndVoiceFastpathCancelsActiveTurn(t *testing.T) {
	t.Parallel()
	hub, _, hc, _ := newTurnRunTestHub(t, time.Now)

	// 1. scopePreserveConfirms cancels active turn, and when idle cancels unpromoted speculative gate.
	lease1, ctx1 := hub.BeginTurn(1, "active task", context.Background(), time.Minute, true, nil)
	hub.interrupt("voice_stop", scopePreserveConfirms)
	if ctx1.Err() == nil {
		t.Fatal("scopePreserveConfirms must cancel active turn ctx")
	}
	lease1.Release()

	specGate := live.NewTurnCommitGate()
	specCtx, specCancel := context.WithCancel(context.Background())
	if !hub.tryRegisterSpeculative(specGate, specCancel, nil) {
		t.Fatal("failed to register speculative turn")
	}
	hub.interrupt("voice_stop", scopePreserveConfirms)
	if !specGate.Rejected() || specCtx.Err() == nil {
		t.Fatal("scopePreserveConfirms must reject & cancel speculative turn")
	}

	// 2. Regression for voice_routing.go:60: dispatchUserText ambient fastpath cancels TurnController!
	var activeCanceled atomic.Bool
	var wg sync.WaitGroup
	lease2, ctx2 := hub.BeginTurn(2, "old voice task", context.Background(), time.Minute, true, nil)
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-ctx2.Done()
		activeCanceled.Store(true)
	}()
	hub.dispatchUserText(context.Background(), hc, "scroll down", "voice_stt", true)
	wg.Wait()
	if !activeCanceled.Load() {
		t.Fatal("dispatchUserText Tier-0 fastpath with filterAmbient=true must cancel active turn")
	}
	lease2.Release()

	// 3. scopeDropConfirms cancels active turn cleanly.
	lease3, ctx3 := hub.BeginTurn(3, "api task", context.Background(), time.Minute, true, nil)
	hub.interrupt("api_run", scopeDropConfirms)
	if ctx3.Err() == nil {
		t.Fatal("scopeDropConfirms must cancel active turn ctx")
	}
	lease3.Release()

	// 4. scopeStopAll bumps stopEpoch, closes session, clears overlays.
	epochBefore := hub.stopEpoch.Load()
	hub.overlays.ShowText("banner", "", "", 0)
	hub.interrupt("test_stop_all", scopeStopAll)
	if hub.stopEpoch.Load() < epochBefore+2 {
		t.Fatalf("expected scopeStopAll to advance stopEpoch by >=2, got %d -> %d", epochBefore, hub.stopEpoch.Load())
	}
	if hub.Session() != nil {
		t.Fatal("expected scopeStopAll to close active session")
	}
	if snap := hub.overlays.Snapshot(); snap.Banner != nil || len(snap.Annotations) != 0 {
		t.Fatalf("expected scopeStopAll to clear overlays, got %+v", snap)
	}
}

func TestLiveVoiceDoesNotRebroadcastUserTranscript(t *testing.T) {
	t.Parallel()
	hub, sess, hc, frames := newTurnRunTestHub(t, time.Now)

	barrier := 0
	drainUserTranscripts := func() []string {
		barrier++
		tag := fmt.Sprintf("barrier-%d", barrier)
		hub.broadcastAll(map[string]any{"type": "status_pulse", "status": tag})
		var out []string
		deadline := time.After(2 * time.Second)
		for {
			select {
			case f := <-frames:
				if f["type"] == "status_pulse" && f["status"] == tag {
					return out
				}
				if f["type"] == "transcript" && f["role"] == "user" {
					txt, _ := f["text"].(string)
					out = append(out, txt)
				}
			case <-deadline:
				t.Fatalf("timed out waiting for %s on /host", tag)
			}
		}
	}

	// 1. Live STT turns already emit transcript frames from OnTranscript; beginTurn must not echo them again.
	for _, src := range []string{"voice_live", "voice_live_partial"} {
		tr, err := hub.beginTurn(context.Background(), turnSpec{
			Origin: originUserFastHands,
			Host:   hc,
			Text:   "No, Xcalidraw.",
			Source: src,
		})
		if err != nil {
			t.Fatalf("beginTurn(%s): %v", src, err)
		}
		tr.release()
		if got := drainUserTranscripts(); len(got) != 0 {
			t.Fatalf("beginTurn(%s) unexpectedly broadcast user transcript: %v", src, got)
		}
	}

	// 2. Non-Live turns (typed composer / CLI) must still broadcast their user transcript.
	tr, err := hub.beginTurn(context.Background(), turnSpec{
		Origin: originUserFastHands,
		Host:   hc,
		Text:   "Open Excalidraw",
		Source: "",
	})
	if err != nil {
		t.Fatalf("beginTurn(typed): %v", err)
	}
	if got := drainUserTranscripts(); len(got) != 1 || got[0] != "Open Excalidraw" {
		t.Fatalf("beginTurn(typed) user transcripts = %v, want [Open Excalidraw]", got)
	}

	// 3. Live STT mid-turn append (u.Session != nil) must not echo a second user transcript.
	if !hub.appendActiveVoiceTurn(utterance{Session: sess, Text: "highlight my name", Phase: phaseFinal}, 1, false) {
		t.Fatal("expected appendActiveVoiceTurn to append into active inbox")
	}
	if got := drainUserTranscripts(); len(got) != 0 {
		t.Fatalf("appendActiveVoiceTurn(Live) unexpectedly broadcast user transcript: %v", got)
	}

	// 4. Non-Live mid-turn append still broadcasts.
	if !hub.tryAppendLiveVoiceDirective("and save it") {
		t.Fatal("expected tryAppendLiveVoiceDirective to append into active inbox")
	}
	if got := drainUserTranscripts(); len(got) != 1 || got[0] != "and save it" {
		t.Fatalf("tryAppendLiveVoiceDirective user transcripts = %v, want [and save it]", got)
	}
	tr.release()
}
