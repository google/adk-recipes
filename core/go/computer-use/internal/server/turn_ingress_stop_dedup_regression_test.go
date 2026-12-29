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

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/session"

	"github.com/google/adk-recipes/core/go/computer-use/internal/decisions"
	"github.com/google/adk-recipes/core/go/computer-use/internal/decisions/clickdriver"
	"github.com/google/adk-recipes/core/go/computer-use/internal/fastpath"
	"github.com/google/adk-recipes/core/go/computer-use/internal/jscanvas"
	"github.com/google/adk-recipes/core/go/computer-use/internal/live"
	"github.com/google/adk-recipes/core/go/computer-use/internal/routing"
	"github.com/google/adk-recipes/core/go/computer-use/internal/safety"
	"github.com/google/adk-recipes/core/go/computer-use/internal/store"
)

func attachNoopLiveSessionForRegression(t *testing.T, h *Hub, fastHands bool) *live.Session {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	sess, err := live.Start(ctx, live.Config{
		FastHandsMode: fastHands,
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
	t.Cleanup(func() { _ = sess.Close() })
	h.mu.Lock()
	h.session = sess
	h.mu.Unlock()
	return sess
}

func makeDecisionJSON(status string, safePartial bool) map[string]any {
	actionKind := "escalate_helium"
	if safePartial {
		actionKind = "scroll_down"
	}
	return map[string]any{
		"answers": map[string]any{
			"chunk_status": map[string]any{
				"choice":        status,
				"confidence":    0.95,
				"probabilities": map[string]float64{status: 0.95},
			},
			"action_kind": map[string]any{
				"choice":        actionKind,
				"confidence":    0.92,
				"probabilities": map[string]float64{actionKind: 0.92},
			},
			"is_risky":             map[string]any{"noul": 0.01},
			"needs_deep_reasoning": map[string]any{"noul": 0.01},
			"needs_verbal_answer":  map[string]any{"noul": 0.01},
		},
	}
}

// Regression for Bug 1: partial/final cancel_stop must advance sttShadowGen
// and CommittedIngressSeq (while preserving stopEpoch for session teardown) so
// an in-flight Shadow STT CORRECT verdict with restart_turn never relaunches a
// cancelled turn after the user said "Stop", while still allowing subsequent
// follow-up turns after the stop.
func TestCancelStopBlocksInFlightSTTShadowRelaunch(t *testing.T) {
	t.Parallel()

	for _, stopVia := range []string{"partial_voice_stop", "final_cancel_stop", "stale_stop_epoch_direct", "stale_ingress_seq_direct"} {
		stopVia := stopVia
		t.Run(stopVia, func(t *testing.T) {
			t.Parallel()

			st, err := store.Open(filepath.Join(t.TempDir(), "shadow-stop.db"))
			if err != nil {
				t.Fatalf("store.Open: %v", err)
			}
			defer func() { _ = st.Close() }()

			decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(makeDecisionJSON("cancel_stop", false))
			}))
			defer decSrv.Close()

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
			hub.partialCommitDelay = 20 * time.Millisecond

			hc := &hostConn{hostID: "host-shadow-stop", platform: "darwin"}
			hub.mu.Lock()
			hub.host = hc
			hub.mu.Unlock()
			_, _ = hub.mailbox.Update(1, 640, 400, makeValidJPEG(t))

			var plannerBodies sync.Mutex
			var seenBodies []string
			attachWave2BMockPlanner(t, hub, func(body string) {
				plannerBodies.Lock()
				seenBodies = append(seenBodies, body)
				plannerBodies.Unlock()
			})

			sess := attachNoopLiveSessionForRegression(t, hub, true)

			// Seed an active turn T0 and an in-flight Shadow STT run blocked until released.
			lease0, ctx0 := hub.BeginTurn(1, "Open AcmoTool billing", context.Background(), 5*time.Second, true, nil)
			defer lease0.Release()

			verifyStarted := make(chan struct{})
			releaseVerify := make(chan struct{})
			hub.sttShadowVerifyFn = func(_ context.Context, _ []byte, _ string, _ []string) (sttShadowVerdict, error) {
				close(verifyStarted)
				<-releaseVerify
				return sttShadowVerdict{Verdict: "CORRECT", Text: "Open AcmeTool billing"}, nil
			}
			hub.sttShadowCompareFn = func(context.Context, string, string, []string, bool) (sttShadowCorrectionAction, bool) {
				return sttShadowActionRestartTurn, true
			}

			epochBefore := hub.stopEpoch.Load()
			ingressBefore := hub.CommittedIngressSeq()
			shadowGenBefore := hub.sttShadowGen.Add(1)
			fakeWAV := make([]byte, sttShadowMinAudioB+64)
			run := hub.startSTTShadowEarly(context.Background(), fakeWAV, sttShadowMinAudioB, shadowGenBefore, "Open AcmoTool billing", nil)
			if run == nil {
				t.Fatal("expected startSTTShadowEarly to return non-nil run")
			}
			run.CommitWithGen(1, lease0.Gen(), false, false, false)

			select {
			case <-verifyStarted:
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for shadow verify to start")
			}

			switch stopVia {
			case "partial_voice_stop":
				hub.OnPartial(PartialInput{Session: sess, TurnSeq: sess.TurnSeq(), Text: "Stop"})
				select {
				case <-ctx0.Done():
				case <-time.After(2 * time.Second):
					t.Fatal("expected partial voice stop to cancel T0")
				}
				if hub.stopEpoch.Load() != epochBefore {
					t.Fatalf("expected stopEpoch preserved on partial stop (%d -> %d)", epochBefore, hub.stopEpoch.Load())
				}
				if hub.sttShadowGen.Load() <= shadowGenBefore {
					t.Fatalf("expected sttShadowGen to advance on partial stop (%d -> %d)", shadowGenBefore, hub.sttShadowGen.Load())
				}
				if hub.CommittedIngressSeq() <= ingressBefore {
					t.Fatalf("expected CommittedIngressSeq to advance on partial stop (%d -> %d)", ingressBefore, hub.CommittedIngressSeq())
				}
			case "final_cancel_stop":
				out := hub.routeUtterance(context.Background(), utterance{
					Host: hc, Session: sess, TurnSeq: sess.TurnSeq(),
					StartStopEpoch: hub.stopEpoch.Load(),
					Text:           "stop doing that",
					Source:         "voice_live",
					Phase:          phaseFinal,
					FilterAmbient:  true,
				})
				if out.Status != routeStale {
					t.Fatalf("expected cancel_stop final to return routeStale, got %v", out.Status)
				}
				if ctx0.Err() == nil {
					t.Fatal("expected cancel_stop final to cancel T0")
				}
				if hub.stopEpoch.Load() != epochBefore {
					t.Fatalf("expected stopEpoch preserved on cancel_stop (%d -> %d)", epochBefore, hub.stopEpoch.Load())
				}
				if hub.sttShadowGen.Load() <= shadowGenBefore {
					t.Fatalf("expected sttShadowGen to advance on cancel_stop (%d -> %d)", shadowGenBefore, hub.sttShadowGen.Load())
				}
				if hub.CommittedIngressSeq() <= ingressBefore {
					t.Fatalf("expected CommittedIngressSeq to advance on cancel_stop (%d -> %d)", ingressBefore, hub.CommittedIngressSeq())
				}
			case "stale_stop_epoch_direct":
				// Even if sttShadowGen somehow matched, advancing stopEpoch alone must block relaunch.
				hub.stopEpoch.Add(1)
				hub.applySTTShadowVerdict(
					context.Background(),
					1,
					hub.sttShadowGen.Load(),
					lease0.Gen(),
					epochBefore,
					lease0.IngressSeq(),
					sess,
					"test-shadow",
					"Open AcmoTool billing",
					nil,
					sttShadowMinAudioB,
					10,
					sttShadowVerdict{Verdict: "CORRECT", Text: "Open AcmeTool billing"},
					false,
					false,
					false,
				)
			case "stale_ingress_seq_direct":
				// Even if sttShadowGen and stopEpoch matched, advancing CommittedIngressSeq must block relaunch.
				hub.RecordCommittedIngress(hub.NextIngressSeq())
				hub.applySTTShadowVerdict(
					context.Background(),
					1,
					hub.sttShadowGen.Load(),
					lease0.Gen(),
					epochBefore,
					lease0.IngressSeq(),
					sess,
					"test-shadow",
					"Open AcmoTool billing",
					nil,
					sttShadowMinAudioB,
					10,
					sttShadowVerdict{Verdict: "CORRECT", Text: "Open AcmeTool billing"},
					false,
					false,
					false,
				)
			}

			lease0.Release()
			close(releaseVerify)
			time.Sleep(120 * time.Millisecond)

			plannerBodies.Lock()
			relaunched := len(seenBodies)
			plannerBodies.Unlock()
			if relaunched != 0 {
				t.Fatalf("expected 0 shadow relaunch planner calls after %s, got %d", stopVia, relaunched)
			}
			if hub.Session() != sess {
				t.Fatal("expected Live session to remain open after cancel_stop")
			}

			// Verify a follow-up user turn after the stop still executes cleanly.
			gen := hub.dispatchAgentTurn(context.Background(), turnSpec{
				Host:           hc,
				Text:           "Open Notes",
				Source:         "voice_live",
				StartStopEpoch: hub.stopEpoch.Load(),
			})
			if gen == 0 {
				t.Fatal("expected follow-up user turn after stop to commit cleanly")
			}
		})
	}
}

// Regression for Bug 2: an in-flight chokepoint utterance returning append_active
// must NEVER fall through to DispatchTurn as a fresh turn if T0 was cancelled
// by a partial stop, a newer cancel_stop final, or a direct CancelActive.
func TestAppendActiveNeverDispatchesFreshTurnAfterStopOrCancel(t *testing.T) {
	t.Parallel()

	for _, mode := range []string{"partial_stop", "final_cancel_stop", "direct_cancel_active"} {
		mode := mode
		t.Run(mode, func(t *testing.T) {
			t.Parallel()

			u1Entered := make(chan struct{})
			releaseU1 := make(chan struct{})

			decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				body := string(raw)
				w.Header().Set("Content-Type", "application/json")
				if strings.Contains(body, "make the header blue") {
					close(u1Entered)
					<-releaseU1
					_ = json.NewEncoder(w).Encode(makeDecisionJSON("append_active", false))
					return
				}
				if strings.Contains(body, "stop doing that") {
					_ = json.NewEncoder(w).Encode(makeDecisionJSON("cancel_stop", false))
					return
				}
				_ = json.NewEncoder(w).Encode(makeDecisionJSON("act_now", false))
			}))
			defer decSrv.Close()

			st, err := store.Open(filepath.Join(t.TempDir(), "append-stop.db"))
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
			hub.partialCommitDelay = 20 * time.Millisecond

			hc := &hostConn{hostID: "host-append-stop", platform: "darwin"}
			hub.mu.Lock()
			hub.host = hc
			hub.mu.Unlock()
			_, _ = hub.mailbox.Update(1, 640, 400, makeValidJPEG(t))

			var dispatched atomic.Int32
			attachWave2BMockPlanner(t, hub, func(string) {
				dispatched.Add(1)
			})

			sess := attachNoopLiveSessionForRegression(t, hub, true)

			// T0 is active with an inbox that accepts appends until canceled.
			lease0, ctx0 := hub.BeginTurn(1, "Format the document", context.Background(), 5*time.Second, true, nil)
			lease0.Inbox().SetAcceptsAppend(true)
			defer lease0.Release()

			// Launch mid-turn final U1 which will block inside EvaluateChunkChokepoint.
			u1Done := make(chan routeOutcome, 1)
			go func() {
				u1Done <- hub.routeUtterance(context.Background(), utterance{
					Host:           hc,
					Session:        sess,
					TurnSeq:        sess.TurnSeq(),
					StartStopEpoch: hub.stopEpoch.Load(),
					Text:           "make the header blue",
					Source:         "voice_live",
					Phase:          phaseFinal,
					FilterAmbient:  true,
				})
			}()

			select {
			case <-u1Entered:
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for U1 to enter chokepoint")
			}

			// Cancel T0 while U1 is in-flight in chokepoint.
			switch mode {
			case "partial_stop":
				hub.OnPartial(PartialInput{Session: sess, TurnSeq: sess.TurnSeq(), Text: "Stop"})
				select {
				case <-ctx0.Done():
				case <-time.After(2 * time.Second):
					t.Fatal("timed out waiting for partial stop to cancel T0")
				}
			case "final_cancel_stop":
				hub.routeUtterance(context.Background(), utterance{
					Host:           hc,
					Session:        sess,
					TurnSeq:        sess.TurnSeq(),
					StartStopEpoch: hub.stopEpoch.Load(),
					Text:           "stop doing that",
					Source:         "voice_live",
					Phase:          phaseFinal,
					FilterAmbient:  true,
				})
			case "direct_cancel_active":
				hub.CancelActive("voice_stop")
			}
			lease0.Release()

			// Release U1 to return append_active now that T0 is gone.
			close(releaseU1)
			var out routeOutcome
			select {
			case out = <-u1Done:
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for U1 routeUtterance")
			}
			if out.Status != routeStale || out.CommittedGen != 0 {
				t.Fatalf("expected U1 append_active after %s to drop as stale (gen=0), got status=%v gen=%d", mode, out.Status, out.CommittedGen)
			}
			time.Sleep(80 * time.Millisecond)
			if got := dispatched.Load(); got != 0 {
				t.Fatalf("expected 0 fresh planner dispatches after %s, got %d", mode, got)
			}

			// A fresh follow-up turn arriving after the stop must still dispatch normally.
			followOut := hub.routeUtterance(context.Background(), utterance{
				Host:           hc,
				Session:        sess,
				TurnSeq:        sess.TurnSeq(),
				StartStopEpoch: hub.stopEpoch.Load(),
				Text:           "open settings panel",
				Source:         "voice_live",
				Phase:          phaseFinal,
				FilterAmbient:  true,
			})
			if followOut.Status != routeHandled || followOut.CommittedGen == 0 {
				t.Fatalf("expected follow-up turn after %s to dispatch, got status=%v gen=%d", mode, followOut.Status, followOut.CommittedGen)
			}
		})
	}
}

// Regression for Bug 3: bidirectional UtteranceGate deduplication between
// macOS LocalSpeechFastpath (handleSpeculativeVoiceText) and Live OnPartial
// probes (handleDecisionStreamingPartial / fireDecisionStreamChunkWithProbe).
func TestBidirectionalDedupBetweenSpeculativeFastpathAndLivePartial(t *testing.T) {
	t.Parallel()

	t.Run("speculative_first_blocks_partial_probe_and_final", func(t *testing.T) {
		t.Parallel()

		var chokepointCalls atomic.Int32
		decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			chokepointCalls.Add(1)
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(makeDecisionJSON("act_now", true))
		}))
		defer decSrv.Close()

		st, err := store.Open(filepath.Join(t.TempDir(), "dedup-spec-first.db"))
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
		hub.partialCommitDelay = 15 * time.Millisecond

		hc := &hostConn{hostID: "host-dedup-a", platform: "darwin"}
		hub.mu.Lock()
		hub.host = hc
		hub.mu.Unlock()
		_, _ = hub.mailbox.Update(1, 640, 400, makeValidJPEG(t))

		var plannerRuns atomic.Int32
		attachWave2BMockPlanner(t, hub, func(string) {
			plannerRuns.Add(1)
		})
		sess := attachNoopLiveSessionForRegression(t, hub, true)

		// 1. LocalSpeechFastpath executes "scroll down" first (Tier-0 safe for speculative STT).
		hub.handleSpeculativeVoiceText(context.Background(), hc, "scroll down")

		// 2. Gemini Live sends partial then final for the exact same utterance.
		hub.OnPartial(PartialInput{Session: sess, TurnSeq: sess.TurnSeq(), Text: "scroll down"})
		time.Sleep(60 * time.Millisecond)

		out := hub.OnFinal(context.Background(), FinalInput{
			Host:          hc,
			Session:       sess,
			TurnSeq:       sess.TurnSeq(),
			Text:          "scroll down",
			Source:        routing.SourceVoiceLive,
			FilterAmbient: true,
		})
		if out.Status != routeHandled || out.CommittedGen != 0 {
			t.Fatalf("expected duplicate Live final to be suppressed (gen=0), got status=%v gen=%d", out.Status, out.CommittedGen)
		}
		if got := chokepointCalls.Load(); got != 0 {
			t.Fatalf("expected 0 chokepoint calls for speculative-deduped partial, got %d", got)
		}
		if got := plannerRuns.Load(); got != 0 {
			t.Fatalf("expected 0 planner dispatches for speculative-deduped partial, got %d", got)
		}
	})

	t.Run("partial_probe_first_blocks_speculative_fastpath_and_final", func(t *testing.T) {
		t.Parallel()

		decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(makeDecisionJSON("act_now", true))
		}))
		defer decSrv.Close()

		st, err := store.Open(filepath.Join(t.TempDir(), "dedup-partial-first.db"))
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
		hub.partialCommitDelay = 15 * time.Millisecond

		hc := &hostConn{hostID: "host-dedup-b", platform: "darwin"}
		hub.mu.Lock()
		hub.host = hc
		hub.mu.Unlock()
		_, _ = hub.mailbox.Update(1, 640, 400, makeValidJPEG(t))

		var plannerRuns atomic.Int32
		plannerDone := make(chan struct{}, 2)
		attachWave2BMockPlanner(t, hub, func(string) {
			plannerRuns.Add(1)
			select {
			case plannerDone <- struct{}{}:
			default:
			}
		})
		sess := attachNoopLiveSessionForRegression(t, hub, true)

		// Seed an overlay banner: "clear overlays" is a synchronous Tier-0 safe
		// speculative fastpath that clears it only if not deduplicated.
		hub.overlays.ShowText("Keep me until executed once", "", "", 0)

		// 1. Live OnPartial fires first for "clear overlays".
		hub.OnPartial(PartialInput{Session: sess, TurnSeq: sess.TurnSeq(), Text: "clear overlays"})
		select {
		case <-plannerDone:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for partial probe to execute")
		}
		// Give fireDecisionStreamChunkWithProbe a moment to finish recording decStreamConsumed.
		time.Sleep(40 * time.Millisecond)

		// 2. Late macOS LocalSpeechFastpath arrives for "clear overlays" — MUST be deduped!
		hub.handleSpeculativeVoiceText(context.Background(), hc, "clear overlays")
		if hub.overlays.Snapshot().Banner == nil {
			t.Fatal("expected late handleSpeculativeVoiceText to be deduplicated after OnPartial probe executed")
		}

		// 3. Final arrives — already consumed in decStreamConsumed, MUST NOT replay!
		out := hub.OnFinal(context.Background(), FinalInput{
			Host:          hc,
			Session:       sess,
			TurnSeq:       sess.TurnSeq(),
			Text:          "clear overlays",
			Source:        routing.SourceVoiceLive,
			FilterAmbient: true,
		})
		if out.CommittedGen != 0 {
			t.Fatalf("expected final after consumed partial probe to not dispatch again, got gen=%d", out.CommittedGen)
		}
		time.Sleep(50 * time.Millisecond)
		if got := plannerRuns.Load(); got != 1 {
			t.Fatalf("expected exactly 1 execution across partial + speculative + final, got %d", got)
		}
	})

	t.Run("speculative_wins_while_partial_probe_inflight_in_chokepoint", func(t *testing.T) {
		t.Parallel()

		cpEntered := make(chan struct{})
		releaseCP := make(chan struct{})
		ti, cp, _, runner := newStandaloneTurnIngress(t)
		cp.evaluateFunc = func(_ context.Context, _ clickdriver.ChokepointRequest) clickdriver.ChokepointDecision {
			close(cpEntered)
			<-releaseCP
			return clickdriver.ChokepointDecision{
				Status:          clickdriver.ChunkActNow,
				StatusConf:      0.95,
				PartialSafeFire: true,
				Prediction:      clickdriver.ClickPrediction{Action: "need_planner", Confidence: 0.90},
			}
		}

		// Launch partial probe routeUtterance.
		done := make(chan routeOutcome, 1)
		go func() {
			done <- ti.routeUtterance(context.Background(), utterance{
				Host:          &hostConn{hostID: "standalone"},
				TurnSeq:       1,
				Text:          "scroll down",
				Source:        routing.SourceVoiceLive,
				Phase:         phaseProbe,
				FromPartial:   true,
				FilterAmbient: true,
			})
		}()

		select {
		case <-cpEntered:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for partial probe to enter chokepoint")
		}

		// LocalSpeechFastpath fires while partial probe is mid-chokepoint.
		ti.gate().RecordSpeculativeExecuted("scroll down")
		close(releaseCP)

		out := <-done
		if out.Status != routeUnhandled || out.CommittedGen != 0 {
			t.Fatalf("expected in-flight partial probe to skip without consuming before DispatchTurn, got status=%v gen=%d", out.Status, out.CommittedGen)
		}
		if !ti.gate().HasSpeculativeDuplicate("scroll down") {
			t.Fatal("expected phaseProbe peek NOT to pop speculative dedupe entry")
		}
		runner.mu.Lock()
		nDispatched := len(runner.dispatched)
		runner.mu.Unlock()
		if nDispatched != 0 {
			t.Fatalf("expected 0 DispatchTurn calls when speculative won mid-chokepoint, got %d", nDispatched)
		}
	})
}

// Regression for Bug 4: Live Interrupted event in FastHands mode must preserve
// decStreamConsumed / decStreamChunks while clearing unexecuted speculative
// timers/probes so the subsequent final never replays already-executed clauses.
func TestLiveInterruptedPreservesConsumedStreamChunksInFastHands(t *testing.T) {
	t.Parallel()

	t.Run("fast_hands_preserves_consumed_and_only_runs_remaining_clause", func(t *testing.T) {
		t.Parallel()

		decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(makeDecisionJSON("act_now", true))
		}))
		defer decSrv.Close()

		st, err := store.Open(filepath.Join(t.TempDir(), "interrupted-preserve.db"))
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
		hub.partialCommitDelay = 15 * time.Millisecond

		hc := &hostConn{hostID: "host-int-fh", platform: "darwin"}
		hub.mu.Lock()
		hub.host = hc
		hub.mu.Unlock()
		_, _ = hub.mailbox.Update(1, 640, 400, makeValidJPEG(t))

		var plannerRuns atomic.Int32
		firstDone := make(chan struct{}, 2)
		attachWave2BMockPlanner(t, hub, func(string) {
			plannerRuns.Add(1)
			select {
			case firstDone <- struct{}{}:
			default:
			}
		})
		sess := attachNoopLiveSessionForRegression(t, hub, true)
		turnSeq := sess.TurnSeq()

		// 1. Partial probe executes "Click the Docs tab." and records it in decStreamConsumed.
		hub.OnPartial(PartialInput{Session: sess, TurnSeq: turnSeq, Text: "Click the Docs tab."})
		select {
		case <-firstDone:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for partial chunk execution")
		}
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			hub.partialMu.Lock()
			consumed := hub.partialSpec.decStreamConsumed
			hub.partialMu.Unlock()
			if strings.Contains(consumed, "Click the Docs tab") {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}

		// Arm a pending unexecuted partial timer to verify Interrupted cancels it
		// while preserving decStreamConsumed.
		hub.partialMu.Lock()
		hub.partialSpec.decStreamPending = "unexecuted tail"
		hub.partialSpec.decStreamProbedNorm = "unexecuted tail"
		hub.partialSpec.decStreamTimer = time.AfterFunc(time.Hour, func() {})
		hub.partialMu.Unlock()

		// 2. Gemini Live emits Interrupted while retaining turnSeq and transcript buffer.
		hub.handleLiveInterrupted()

		hub.partialMu.Lock()
		gotActive := hub.partialSpec.decStreamActive
		gotConsumed := hub.partialSpec.decStreamConsumed
		gotChunks := len(hub.partialSpec.decStreamChunks)
		gotPending := hub.partialSpec.decStreamPending
		gotTimer := hub.partialSpec.decStreamTimer
		hub.partialMu.Unlock()

		if !gotActive || !strings.Contains(gotConsumed, "Click the Docs tab") || gotChunks != 1 {
			t.Fatalf("expected FastHands handleLiveInterrupted to preserve consumed state, got active=%v consumed=%q chunks=%d", gotActive, gotConsumed, gotChunks)
		}
		if gotPending != "" || gotTimer != nil {
			t.Fatalf("expected handleLiveInterrupted to clear unexecuted pending timer/state, got pending=%q timer=%v", gotPending, gotTimer)
		}

		// 3. Final arrives with the exact same text -> ConsumeStreamFinal strips it -> ZERO replay!
		rem := hub.ConsumeStreamFinal(turnSeq, "Click the Docs tab.")
		if rem != "" {
			t.Fatalf("expected ConsumeStreamFinal after Interrupted to return empty remainder, got %q", rem)
		}
		if got := plannerRuns.Load(); got != 1 {
			t.Fatalf("expected exactly 1 planner run (no replay after Interrupted), got %d", got)
		}

		// 4. After turn finalization (ConsumeStreamFinal), decStreamConsumed MUST be cleared.
		hub.partialMu.Lock()
		afterFinalConsumed := hub.partialSpec.decStreamConsumed
		afterFinalActive := hub.partialSpec.decStreamActive
		hub.partialMu.Unlock()
		if afterFinalConsumed != "" || afterFinalActive {
			t.Fatalf("expected ConsumeStreamFinal to clear decStreamConsumed/active, got active=%v consumed=%q", afterFinalActive, afterFinalConsumed)
		}
	})

	t.Run("fast_hands_interrupted_retains_prefix_and_runs_only_new_suffix", func(t *testing.T) {
		t.Parallel()

		ti, _, _, _ := newStandaloneTurnIngress(t)
		ti.partialMu.Lock()
		ti.partialSpec.decStreamActive = true
		ti.partialSpec.decStreamTurnSeq = 5
		ti.partialSpec.decStreamLatest = "Click the Docs tab."
		ti.partialSpec.decStreamConsumed = "Click the Docs tab."
		ti.partialSpec.decStreamChunks = []string{"Click the Docs tab."}
		ti.partialMu.Unlock()

		ti.ResetPartialPreserveConsumed()

		rem := ti.ConsumeStreamFinal(5, "Click the Docs tab. Then open settings.")
		if rem != "Then open settings." {
			t.Fatalf("expected only trailing unexecuted clause %q, got %q", "Then open settings.", rem)
		}
	})

	t.Run("non_fast_hands_interrupted_still_clears_consumed", func(t *testing.T) {
		t.Parallel()

		st, err := store.Open(filepath.Join(t.TempDir(), "interrupted-non-fh.db"))
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		defer func() { _ = st.Close() }()

		hub, err := NewHub(HubConfig{
			Store:             st,
			Safety:            safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
			FastHandsOverride: optStr("0"),
		})
		if err != nil {
			t.Fatalf("NewHub: %v", err)
		}
		defer func() { _ = hub.Close() }()

		hub.partialMu.Lock()
		hub.partialSpec.decStreamActive = true
		hub.partialSpec.decStreamTurnSeq = 3
		hub.partialSpec.decStreamConsumed = "Click the Docs tab."
		hub.partialSpec.decStreamChunks = []string{"Click the Docs tab."}
		hub.partialMu.Unlock()

		hub.handleLiveInterrupted()

		hub.partialMu.Lock()
		active := hub.partialSpec.decStreamActive
		consumed := hub.partialSpec.decStreamConsumed
		hub.partialMu.Unlock()
		if active || consumed != "" {
			t.Fatalf("expected non-FastHands handleLiveInterrupted to clear consumed state, got active=%v consumed=%q", active, consumed)
		}
	})

	t.Run("explicit_cancel_stop_still_clears_consumed", func(t *testing.T) {
		t.Parallel()

		ti, _, _, _ := newStandaloneTurnIngress(t)
		ti.partialMu.Lock()
		ti.partialSpec.decStreamActive = true
		ti.partialSpec.decStreamTurnSeq = 9
		ti.partialSpec.decStreamConsumed = "Click the Docs tab."
		ti.partialSpec.decStreamChunks = []string{"Click the Docs tab."}
		ti.partialMu.Unlock()

		ti.handleCancelStop("voice_stop", true, 0)

		ti.partialMu.Lock()
		active := ti.partialSpec.decStreamActive
		consumed := ti.partialSpec.decStreamConsumed
		ti.partialMu.Unlock()
		if active || consumed != "" {
			t.Fatalf("expected explicit cancel_stop to clear consumed state, got active=%v consumed=%q", active, consumed)
		}
	})
}

func seedStandingWatchPlanForRegression(t *testing.T, hub *Hub) {
	t.Helper()
	c := hub.planner.JSCanvas()
	res, err := c.RunOneShot(context.Background(), jscanvas.BlockSpec{
		Producer: jscanvas.ProducerPlanner,
		Code: `
// PLAN: Watch the page and dismiss dialogs
// [ ] keep watching
// [ ] report
// @stage:dismiss [risk=low] [repeatable=2] when: dialog | NOT when: closed
// await say("x");
return true;
`,
	})
	if err != nil || !res.OK || !c.DecisionManifest().Active {
		t.Fatalf("seed standing plan failed: err=%v res=%+v", err, res)
	}
}

func newGateReviewTestHub(
	t *testing.T,
	decide func(body string) string,
) (*Hub, *hostConn, *live.Session, func() int, func(string) bool) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(makeDecisionJSON(decide(string(raw)), false))
	}))
	t.Cleanup(srv.Close)

	st, err := store.Open(filepath.Join(t.TempDir(), "gw.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	dc := decisions.NewClient(decisions.Config{Endpoint: srv.URL, APIKey: "k"})
	hub, err := NewHub(HubConfig{
		Store:             st,
		Safety:            safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
		DecisionsRouter:   fastpath.NewDecisionsRouter(fastpath.DecisionsRouterConfig{Client: dc}),
		FastHandsOverride: optStr("1"),
		STTShadowOverride: optStr("0"),
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })
	hub.partialCommitDelay = 15 * time.Millisecond

	hc := &hostConn{hostID: "gw-host", platform: "darwin"}
	hub.mu.Lock()
	hub.host = hc
	hub.mu.Unlock()
	_, _ = hub.mailbox.Update(1, 640, 400, makeValidJPEG(t))

	var mu sync.Mutex
	var bodies []string
	attachWave2BMockPlanner(t, hub, func(s string) {
		mu.Lock()
		bodies = append(bodies, s)
		mu.Unlock()
	})
	sess := attachNoopLiveSessionForRegression(t, hub, true)

	countFn := func() int {
		mu.Lock()
		defer mu.Unlock()
		return len(bodies)
	}
	containsFn := func(sub string) bool {
		mu.Lock()
		defer mu.Unlock()
		for _, b := range bodies {
			if strings.Contains(b, sub) {
				return true
			}
		}
		return false
	}
	return hub, hc, sess, countFn, containsFn
}

// Gate-review regressions GW1..GW5: stopEpoch preservation on cancel_stop,
// ingress-seq fencing, StartSession safety, and probe prefix preservation.
func TestCancelStopAndProbeGateReviewRegressions(t *testing.T) {
	t.Parallel()

	realisticDecide := func(body string) string {
		if strings.Contains(body, `"cancel_stop"`) && strings.Contains(body, "Stop watching") {
			return "cancel_stop"
		}
		return "act_now"
	}

	// GW1: Partial cancel_stop with a standing Canvas plan records consumed text
	// and never replays the stop clause as a fresh planner turn on final.
	t.Run("GW1_partial_cancel_stop_does_not_replay_on_final", func(t *testing.T) {
		t.Parallel()
		hub, hc, sess, countFn, _ := newGateReviewTestHub(t, realisticDecide)
		seedStandingWatchPlanForRegression(t, hub)

		hub.OnPartial(PartialInput{Session: sess, TurnSeq: sess.TurnSeq(), Text: "Stop watching that page."})
		dl := time.Now().Add(3 * time.Second)
		for hub.planner.JSCanvas().DecisionManifest().Active && time.Now().Before(dl) {
			time.Sleep(5 * time.Millisecond)
		}
		if hub.planner.JSCanvas().DecisionManifest().Active {
			t.Fatal("expected partial cancel_stop to retire standing Canvas plan")
		}
		// Wait for fireDecisionStreamChunkWithProbe to record decStreamConsumed.
		dl = time.Now().Add(2 * time.Second)
		for time.Now().Before(dl) {
			hub.partialMu.Lock()
			consumed := hub.partialSpec.decStreamConsumed
			hub.partialMu.Unlock()
			if strings.Contains(consumed, "Stop watching") {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}

		out := hub.OnFinal(context.Background(), FinalInput{
			Host:          hc,
			Session:       sess,
			TurnSeq:       sess.TurnSeq(),
			Text:          "Stop watching that page.",
			Source:        routing.SourceVoiceLive,
			FilterAmbient: true,
		})
		time.Sleep(150 * time.Millisecond)
		if out.CommittedGen != 0 || countFn() != 0 {
			t.Fatalf("stop clause relaunched as a planner turn: gen=%d planner=%d", out.CommittedGen, countFn())
		}
	})

	// GW2: "Stop watching that page. Open the Docs tab." executes the trailing
	// follow-up clause cleanly even when OnFinal drains the in-flight cancel_stop.
	t.Run("GW2_follow_up_clause_runs_after_partial_cancel_stop_mid_drain", func(t *testing.T) {
		t.Parallel()
		entered, release := make(chan struct{}), make(chan struct{})
		var once sync.Once
		hub, hc, sess, countFn, containsFn := newGateReviewTestHub(t, func(body string) string {
			first := false
			once.Do(func() { first = true })
			if first {
				close(entered)
				<-release
			}
			return realisticDecide(body)
		})
		seedStandingWatchPlanForRegression(t, hub)

		const txt = "Stop watching that page. Open the Docs tab."
		hub.OnPartial(PartialInput{Session: sess, TurnSeq: sess.TurnSeq(), Text: txt})
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for partial cancel_stop to enter chokepoint")
		}

		done := make(chan routeOutcome, 1)
		go func() {
			done <- hub.OnFinal(context.Background(), FinalInput{
				Host:          hc,
				Session:       sess,
				TurnSeq:       sess.TurnSeq(),
				Text:          txt,
				Source:        routing.SourceVoiceLive,
				FilterAmbient: true,
			})
		}()
		time.Sleep(50 * time.Millisecond)
		close(release)
		out := <-done

		dl := time.Now().Add(2 * time.Second)
		for !containsFn("Open the Docs tab") && time.Now().Before(dl) {
			time.Sleep(10 * time.Millisecond)
		}
		if !containsFn("Open the Docs tab") {
			t.Fatalf("'Open the Docs tab.' silently dropped: status=%v gen=%d planner=%d", out.Status, out.CommittedGen, countFn())
		}
	})

	// GW3: An older "stop doing that" finishing cancel_stop in chokepoint must
	// not kill a newer "open settings panel" utterance with a higher IngressSeq.
	t.Run("GW3_older_cancel_stop_does_not_kill_newer_utterance", func(t *testing.T) {
		t.Parallel()
		e1, r1, e2, r2 := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
		hub, hc, sess, _, _ := newGateReviewTestHub(t, func(body string) string {
			if strings.Contains(body, "stop doing that") {
				close(e1)
				<-r1
				return "cancel_stop"
			}
			if strings.Contains(body, "open settings panel") {
				close(e2)
				<-r2
				return "act_now"
			}
			return "act_now"
		})

		l0, _ := hub.BeginTurn(1, "Format doc", context.Background(), 5*time.Second, true, nil)
		l0.Inbox().SetAcceptsAppend(true)
		defer l0.Release()

		run := func(txt string, ch chan routeOutcome) {
			ch <- hub.routeUtterance(context.Background(), utterance{
				Host:           hc,
				Session:        sess,
				TurnSeq:        sess.TurnSeq(),
				StartStopEpoch: hub.stopEpoch.Load(),
				Text:           txt,
				Source:         "voice_live",
				Phase:          phaseFinal,
				FilterAmbient:  true,
			})
		}
		c1, c2 := make(chan routeOutcome, 1), make(chan routeOutcome, 1)
		go run("stop doing that", c1)
		<-e1
		go run("open settings panel", c2)
		<-e2
		close(r1)
		<-c1
		l0.Release()
		close(r2)
		if out := <-c2; out.CommittedGen == 0 {
			t.Fatalf("newer utterance dropped by older cancel_stop: status=%v gen=%d", out.Status, out.CommittedGen)
		}
	})

	// GW4: A typed cancel_stop during StartSession must not abort StartSession.
	t.Run("GW4_typed_cancel_stop_does_not_abort_start_session", func(t *testing.T) {
		t.Parallel()
		hub, hc, sess, _, _ := newGateReviewTestHub(t, func(string) string { return "cancel_stop" })
		hub.mu.Lock()
		hub.session = nil
		hub.mu.Unlock()

		l0, _ := hub.BeginTurn(1, "Format doc", context.Background(), 5*time.Second, true, nil)
		defer l0.Release()

		entered, release := make(chan struct{}), make(chan struct{})
		hub.sessionFactory = func(context.Context, live.Config) (*live.Session, error) {
			close(entered)
			<-release
			return sess, nil
		}
		errCh := make(chan error, 1)
		go func() { errCh <- hub.StartSession(context.Background(), true) }()
		<-entered

		hub.routeUserTextWithDecisions(context.Background(), hc, "never mind, cancel that", false, "", time.Now())
		close(release)
		if err := <-errCh; err != nil {
			t.Fatalf("typed cancel_stop aborted in-flight StartSession: %v", err)
		}
	})

	// GW5: An unpunctuated probe matching a speculative fastpath prefix must NOT
	// consume or truncate a longer extending command ("Scroll down to the pricing section.").
	t.Run("GW5_longer_command_after_speculative_fastpath_reaches_planner_intact", func(t *testing.T) {
		t.Parallel()
		hub, hc, sess, countFn, containsFn := newGateReviewTestHub(t, func(body string) string {
			if strings.Contains(body, "LIVE PARTIAL") {
				return "wait_more"
			}
			return "act_now"
		})

		hub.handleSpeculativeVoiceText(context.Background(), hc, "scroll down")
		hub.OnPartial(PartialInput{Session: sess, TurnSeq: sess.TurnSeq(), Text: "Scroll down"})
		time.Sleep(80 * time.Millisecond)

		hub.OnFinal(context.Background(), FinalInput{
			Host:          hc,
			Session:       sess,
			TurnSeq:       sess.TurnSeq(),
			Text:          "Scroll down to the pricing section.",
			Source:        routing.SourceVoiceLive,
			FilterAmbient: true,
		})

		dl := time.Now().Add(2 * time.Second)
		for !containsFn("Scroll down to the pricing section") && time.Now().Before(dl) {
			time.Sleep(10 * time.Millisecond)
		}
		if !containsFn("Scroll down to the pricing section") {
			t.Fatalf("final truncated after probe peek: planner=%d sawTail=%v", countFn(), containsFn("to the pricing section"))
		}
	})
}
