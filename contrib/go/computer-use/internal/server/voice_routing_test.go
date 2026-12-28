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
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/adk-recipes/contrib/go/computer-use/internal/actions"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/decisions"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/desktop"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/fastpath"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/live"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/safety"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/store"
)

func TestUtteranceStillCurrent(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		setup func(t *testing.T, h *Hub) (context.Context, utterance, *live.TurnCommitGate)
		want  bool
	}{
		{
			name: "fresh_final_current",
			setup: func(t *testing.T, h *Hub) (context.Context, utterance, *live.TurnCommitGate) {
				seq := h.NextIngressSeq()
				return context.Background(), utterance{
					StartStopEpoch:  h.stopEpoch.Load(),
					IngressSeq:      seq,
					InitSafetyState: "active",
					Phase:           phaseFinal,
				}, nil
			},
			want: true,
		},
		{
			name: "ctx_canceled",
			setup: func(t *testing.T, h *Hub) (context.Context, utterance, *live.TurnCommitGate) {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				return ctx, utterance{
					StartStopEpoch:  h.stopEpoch.Load(),
					InitSafetyState: "active",
				}, nil
			},
			want: false,
		},
		{
			name: "stop_epoch_bumped",
			setup: func(t *testing.T, h *Hub) (context.Context, utterance, *live.TurnCommitGate) {
				epoch := h.stopEpoch.Load()
				h.stopEpoch.Add(1)
				return context.Background(), utterance{
					StartStopEpoch:  epoch,
					InitSafetyState: "active",
				}, nil
			},
			want: false,
		},
		{
			name: "newer_ingress_committed",
			setup: func(t *testing.T, h *Hub) (context.Context, utterance, *live.TurnCommitGate) {
				olderSeq := h.NextIngressSeq()
				lease, _ := h.BeginTurn(1, "newer", context.Background(), time.Second, true, nil)
				t.Cleanup(func() { lease.Release() })
				return context.Background(), utterance{
					StartStopEpoch:  h.stopEpoch.Load(),
					IngressSeq:      olderSeq,
					InitSafetyState: "active",
				}, nil
			},
			want: false,
		},
		{
			name: "mid_flight_yield",
			setup: func(t *testing.T, h *Hub) (context.Context, utterance, *live.TurnCommitGate) {
				h.mu.Lock()
				h.hostSafetyState = "yielded"
				h.mu.Unlock()
				return context.Background(), utterance{
					StartStopEpoch:  h.stopEpoch.Load(),
					InitSafetyState: "active",
				}, nil
			},
			want: false,
		},
		{
			name: "pre_existing_yield_allowed",
			setup: func(t *testing.T, h *Hub) (context.Context, utterance, *live.TurnCommitGate) {
				h.mu.Lock()
				h.hostSafetyState = "yielded"
				h.mu.Unlock()
				return context.Background(), utterance{
					StartStopEpoch:  h.stopEpoch.Load(),
					InitSafetyState: "yielded",
				}, nil
			},
			want: true,
		},
		{
			name: "mid_flight_stop",
			setup: func(t *testing.T, h *Hub) (context.Context, utterance, *live.TurnCommitGate) {
				h.mu.Lock()
				h.hostSafetyState = "stopped"
				h.mu.Unlock()
				return context.Background(), utterance{
					StartStopEpoch:  h.stopEpoch.Load(),
					InitSafetyState: "active",
				}, nil
			},
			want: false,
		},
		{
			name: "pre_existing_stop_allowed",
			setup: func(t *testing.T, h *Hub) (context.Context, utterance, *live.TurnCommitGate) {
				h.mu.Lock()
				h.hostSafetyState = "stopped"
				h.mu.Unlock()
				return context.Background(), utterance{
					StartStopEpoch:  h.stopEpoch.Load(),
					InitSafetyState: "stopped",
				}, nil
			},
			want: true,
		},
		{
			name: "spec_gate_user_yielded",
			setup: func(t *testing.T, h *Hub) (context.Context, utterance, *live.TurnCommitGate) {
				gate := live.NewTurnCommitGate()
				gate.Reject("user_yielded")
				return context.Background(), utterance{
					StartStopEpoch:  h.stopEpoch.Load(),
					InitSafetyState: "active",
				}, gate
			},
			want: false,
		},
		{
			name: "spec_gate_stop_reason",
			setup: func(t *testing.T, h *Hub) (context.Context, utterance, *live.TurnCommitGate) {
				gate := live.NewTurnCommitGate()
				gate.Reject("voice_stop")
				return context.Background(), utterance{
					StartStopEpoch:  h.stopEpoch.Load(),
					InitSafetyState: "active",
				}, gate
			},
			want: false,
		},
		{
			name: "spec_gate_new_user_turn",
			setup: func(t *testing.T, h *Hub) (context.Context, utterance, *live.TurnCommitGate) {
				gate := live.NewTurnCommitGate()
				gate.Reject("new_user_turn")
				return context.Background(), utterance{
					StartStopEpoch:  h.stopEpoch.Load(),
					IngressSeq:      h.NextIngressSeq(),
					InitSafetyState: "active",
				}, gate
			},
			want: false,
		},
		{
			name: "spec_gate_superseded_by_older_turn_allowed",
			setup: func(t *testing.T, h *Hub) (context.Context, utterance, *live.TurnCommitGate) {
				olderSeq := h.NextIngressSeq()
				newerSeq := h.NextIngressSeq()
				lease, _, ok := h.TryBeginTurnForIngress(
					1,
					olderSeq,
					"older",
					context.Background(),
					time.Second,
					true,
					nil,
				)
				if !ok {
					t.Fatal("expected older turn to commit")
				}
				t.Cleanup(func() { lease.Release() })
				gate := live.NewTurnCommitGate()
				gate.Reject("superseded")
				return context.Background(), utterance{
					StartStopEpoch:  h.stopEpoch.Load(),
					IngressSeq:      newerSeq,
					InitSafetyState: "active",
				}, gate
			},
			want: true,
		},
		{
			name: "session_swapped",
			setup: func(t *testing.T, h *Hub) (context.Context, utterance, *live.TurnCommitGate) {
				oldSess := h.ensureTestLiveSession(context.Background())
				h.mu.Lock()
				h.session = nil
				h.mu.Unlock()
				return context.Background(), utterance{
					Session:         oldSess,
					TurnSeq:         oldSess.TurnSeq(),
					StartStopEpoch:  h.stopEpoch.Load(),
					InitSafetyState: "active",
				}, nil
			},
			want: false,
		},
		{
			name: "partial_turn_seq_adjacent_allowed",
			setup: func(t *testing.T, h *Hub) (context.Context, utterance, *live.TurnCommitGate) {
				sess := h.ensureTestLiveSession(context.Background())
				seq := sess.AdvanceVoiceTurnForTest()
				sess.AdvanceVoiceTurnForTest()
				return context.Background(), utterance{
					Session:         sess,
					TurnSeq:         seq,
					StartStopEpoch:  h.stopEpoch.Load(),
					InitSafetyState: "active",
					Phase:           phasePartial,
				}, nil
			},
			want: true,
		},
		{
			name: "partial_turn_seq_diverged",
			setup: func(t *testing.T, h *Hub) (context.Context, utterance, *live.TurnCommitGate) {
				sess := h.ensureTestLiveSession(context.Background())
				seq := sess.AdvanceVoiceTurnForTest()
				sess.AdvanceVoiceTurnForTest()
				sess.AdvanceVoiceTurnForTest()
				sess.AdvanceVoiceTurnForTest()
				return context.Background(), utterance{
					Session:         sess,
					TurnSeq:         seq,
					StartStopEpoch:  h.stopEpoch.Load(),
					InitSafetyState: "active",
					Phase:           phasePartial,
				}, nil
			},
			want: false,
		},
		{
			name: "final_stale_replace_turn_seq",
			setup: func(t *testing.T, h *Hub) (context.Context, utterance, *live.TurnCommitGate) {
				h.RecordReplaceTurnSeq(5)
				return context.Background(), utterance{
					TurnSeq:         3,
					StartStopEpoch:  h.stopEpoch.Load(),
					InitSafetyState: "active",
					Phase:           phaseFinal,
				}, nil
			},
			want: false,
		},
		{
			name: "still_current_fn_false",
			setup: func(t *testing.T, h *Hub) (context.Context, utterance, *live.TurnCommitGate) {
				return context.Background(), utterance{
					StartStopEpoch:  h.stopEpoch.Load(),
					InitSafetyState: "active",
					Phase:           phaseProbe,
					StillCurrentFn:  func() bool { return false },
				}, nil
			},
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			st, err := store.Open(filepath.Join(t.TempDir(), "still-current.db"))
			if err != nil {
				t.Fatalf("store.Open: %v", err)
			}
			t.Cleanup(func() { _ = st.Close() })

			h, err := NewHub(HubConfig{
				Store:             st,
				Safety:            safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
				FastHandsOverride: optStr("1"),
				STTShadowOverride: optStr("0"),
			})
			if err != nil {
				t.Fatalf("NewHub: %v", err)
			}
			t.Cleanup(func() { _ = h.Close() })

			ctx, u, gate := tc.setup(t, h)
			if got := u.stillCurrent(h, ctx, gate); got != tc.want {
				t.Fatalf("stillCurrent() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestRouteUtterance(t *testing.T) {
	t.Parallel()

	type testEnv struct {
		hub           *Hub
		hc            *hostConn
		decCalls      *atomic.Int32
		plannerCalls  *atomic.Int32
		pointOnlySeen *atomic.Bool
	}

	newEnv := func(t *testing.T, withDecisions bool, decHandler http.HandlerFunc) *testEnv {
		t.Helper()
		st, err := store.Open(filepath.Join(t.TempDir(), "route-utterance.db"))
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		t.Cleanup(func() { _ = st.Close() })

		var decCalls atomic.Int32
		var decClient *decisions.Client
		if withDecisions {
			decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				decCalls.Add(1)
				decHandler(w, r)
			}))
			t.Cleanup(decSrv.Close)
			decClient = decisions.NewClient(decisions.Config{
				APIKey:     "test-key",
				Endpoint:   decSrv.URL,
				Timeout:    2 * time.Second,
				HTTPClient: decSrv.Client(),
			})
		}

		hub, err := NewHub(HubConfig{
			Store:                     st,
			Safety:                    safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
			FastHandsOverride:         optStr("1"),
			SpeculativeTurnOverride:   optStr("0"),
			ParallelSpecFlashOverride: optStr("0"),
			BitmapDecisionOverride:    optStr("0"),
			STTShadowOverride:         optStr("0"),
		})
		if err != nil {
			t.Fatalf("NewHub: %v", err)
		}
		t.Cleanup(func() { _ = hub.Close() })

		bridge := &evalRecordingBridge{}
		exec := actions.NewExecutor(actions.Config{
			Bridge: bridge,
			Safety: safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
		})
		hub.executor = exec
		hub.decisionsClient = decClient
		hub.desktop.ApplyControlsSnapshot("Notes", []desktop.Control{
			{Role: "AXButton", Label: "Docs", X: 220, Y: 120},
		}, nil, "", "")
		_, _ = hub.mailbox.Update(1, 320, 200, makeDistinctPatternJPEG(t, 1))

		hc := &hostConn{hostID: "route-test-host", platform: "darwin"}
		hub.mu.Lock()
		hub.host = hc
		hub.mu.Unlock()

		var plannerCalls atomic.Int32
		var pointOnlySeen atomic.Bool
		attachWave2BMockPlanner(t, hub, func(_ string) {
			plannerCalls.Add(1)
			if hub.sessionCtx != nil && hub.sessionCtx.Snapshot().GoalPointOnly {
				pointOnlySeen.Store(true)
			}
		})

		return &testEnv{
			hub:           hub,
			hc:            hc,
			decCalls:      &decCalls,
			plannerCalls:  &plannerCalls,
			pointOnlySeen: &pointOnlySeen,
		}
	}

	writeAnswers := func(w http.ResponseWriter, answers map[string]any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"answers": answers})
	}

	cases := []struct {
		name          string
		withDecisions bool
		decHandler    func(env *testEnv) http.HandlerFunc
		buildU        func(t *testing.T, env *testEnv) utterance
		wantStatus    routeStatus
		wantGen       bool
		verify        func(t *testing.T, env *testEnv, out routeOutcome)
	}{
		{
			name:          "decisions_disabled_unhandled",
			withDecisions: false,
			buildU: func(t *testing.T, env *testEnv) utterance {
				return utterance{
					Host:           env.hc,
					StartStopEpoch: env.hub.stopEpoch.Load(),
					Text:           "Open the analytics report",
					Source:         "voice_live",
					Phase:          phaseFinal,
					FilterAmbient:  true,
				}
			},
			wantStatus: routeUnhandled,
		},
		{
			name:          "point_only_final_direct_start_without_decisions_call",
			withDecisions: true,
			decHandler: func(_ *testEnv) http.HandlerFunc {
				return func(w http.ResponseWriter, _ *http.Request) {
					http.Error(
						w,
						"should not be called for point-only Fast-Hands turns",
						http.StatusInternalServerError,
					)
				}
			},
			buildU: func(t *testing.T, env *testEnv) utterance {
				return utterance{
					Host:           env.hc,
					StartStopEpoch: env.hub.stopEpoch.Load(),
					Text:           "Point to the Settings button",
					Source:         "user_text",
					Phase:          phaseFinal,
					FilterAmbient:  false,
				}
			},
			wantStatus: routeHandled,
			wantGen:    true,
			verify: func(t *testing.T, env *testEnv, _ routeOutcome) {
				if got := env.decCalls.Load(); got != 0 {
					t.Fatalf("expected 0 Decisions calls for point-only Fast-Hands turn, got %d", got)
				}
				waitForCondition(t, 2*time.Second, "point-only planner turn ran", func() bool {
					return env.plannerCalls.Load() >= 1 && !env.hub.FastHandsActive()
				})
				if !env.pointOnlySeen.Load() {
					t.Fatal("expected GoalPointOnly=true during point-only turn")
				}
			},
		},
		{
			name:          "point_only_stale_epoch_returns_stale",
			withDecisions: true,
			decHandler: func(_ *testEnv) http.HandlerFunc {
				return func(w http.ResponseWriter, _ *http.Request) {
					http.Error(w, "should not be called", http.StatusInternalServerError)
				}
			},
			buildU: func(t *testing.T, env *testEnv) utterance {
				staleEpoch := env.hub.stopEpoch.Load()
				env.hub.stopEpoch.Add(1)
				return utterance{
					Host:           env.hc,
					StartStopEpoch: staleEpoch,
					Text:           "Point to the Settings button",
					Source:         "voice_live",
					Phase:          phaseFinal,
					FilterAmbient:  true,
				}
			},
			wantStatus: routeStale,
		},
		{
			name:          "phase_final_chokepoint_error_unhandled",
			withDecisions: true,
			decHandler: func(_ *testEnv) http.HandlerFunc {
				return func(w http.ResponseWriter, _ *http.Request) {
					http.Error(w, "unavailable", http.StatusServiceUnavailable)
				}
			},
			buildU: func(t *testing.T, env *testEnv) utterance {
				return utterance{
					Host:           env.hc,
					StartStopEpoch: env.hub.stopEpoch.Load(),
					Text:           "Open the quarterly dashboard",
					Source:         "voice_live",
					Phase:          phaseFinal,
					FilterAmbient:  true,
				}
			},
			wantStatus: routeUnhandled,
		},
		{
			name:          "phase_final_ambient_ignore_handled",
			withDecisions: true,
			decHandler: func(_ *testEnv) http.HandlerFunc {
				return func(w http.ResponseWriter, _ *http.Request) {
					writeAnswers(w, map[string]any{
						"chunk_status": map[string]any{
							"choice":        "ambient_ignore",
							"confidence":    0.94,
							"probabilities": map[string]float64{"ambient_ignore": 0.94},
						},
						"action_kind": map[string]any{
							"choice":        "done",
							"confidence":    0.92,
							"probabilities": map[string]float64{"done": 0.92},
						},
						"is_risky": map[string]any{"noul": 0.01},
					})
				}
			},
			buildU: func(t *testing.T, env *testEnv) utterance {
				return utterance{
					Host:           env.hc,
					StartStopEpoch: env.hub.stopEpoch.Load(),
					Text:           "did you see the game last night",
					Source:         "voice_live",
					Phase:          phaseFinal,
					FilterAmbient:  true,
				}
			},
			wantStatus: routeHandled,
			verify: func(t *testing.T, env *testEnv, _ routeOutcome) {
				if got := env.plannerCalls.Load(); got != 0 {
					t.Fatalf("expected 0 planner calls on ambient_ignore, got %d", got)
				}
			},
		},
		{
			name:          "phase_final_act_now_dispatches_turn",
			withDecisions: true,
			decHandler: func(_ *testEnv) http.HandlerFunc {
				return func(w http.ResponseWriter, _ *http.Request) {
					writeAnswers(w, map[string]any{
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
						"needs_deep_reasoning": map[string]any{"noul": 0.02},
					})
				}
			},
			buildU: func(t *testing.T, env *testEnv) utterance {
				return utterance{
					Host:           env.hc,
					StartStopEpoch: env.hub.stopEpoch.Load(),
					Text:           "Draft a summary of Q3 revenue",
					Source:         "voice_live",
					Phase:          phaseFinal,
					FilterAmbient:  true,
				}
			},
			wantStatus: routeHandled,
			wantGen:    true,
			verify: func(t *testing.T, env *testEnv, _ routeOutcome) {
				waitForCondition(t, 2*time.Second, "act_now planner turn ran", func() bool {
					return env.plannerCalls.Load() >= 1 && !env.hub.FastHandsActive()
				})
			},
		},
		{
			name:          "phase_final_mid_flight_yield_stale",
			withDecisions: true,
			decHandler: func(env *testEnv) http.HandlerFunc {
				return func(w http.ResponseWriter, _ *http.Request) {
					env.hub.mu.Lock()
					env.hub.hostSafetyState = "yielded"
					env.hub.mu.Unlock()
					writeAnswers(w, map[string]any{
						"chunk_status": map[string]any{
							"choice":        "act_now",
							"confidence":    0.95,
							"probabilities": map[string]float64{"act_now": 0.95},
						},
						"action_kind": map[string]any{
							"choice":        "escalate_helium",
							"confidence":    0.90,
							"probabilities": map[string]float64{"escalate_helium": 0.90},
						},
					})
				}
			},
			buildU: func(t *testing.T, env *testEnv) utterance {
				return utterance{
					Host:            env.hc,
					StartStopEpoch:  env.hub.stopEpoch.Load(),
					InitSafetyState: "active",
					Text:            "Open the settings panel",
					Source:          "voice_live",
					Phase:           phaseFinal,
					FilterAmbient:   true,
				}
			},
			wantStatus: routeStale,
		},
		{
			name:          "phase_final_mid_flight_stop_stale",
			withDecisions: true,
			decHandler: func(env *testEnv) http.HandlerFunc {
				return func(w http.ResponseWriter, _ *http.Request) {
					env.hub.stopEpoch.Add(1)
					env.hub.mu.Lock()
					env.hub.hostSafetyState = "stopped"
					env.hub.mu.Unlock()
					writeAnswers(w, map[string]any{
						"chunk_status": map[string]any{
							"choice":        "act_now",
							"confidence":    0.95,
							"probabilities": map[string]float64{"act_now": 0.95},
						},
						"action_kind": map[string]any{
							"choice":        "escalate_helium",
							"confidence":    0.90,
							"probabilities": map[string]float64{"escalate_helium": 0.90},
						},
					})
				}
			},
			buildU: func(t *testing.T, env *testEnv) utterance {
				return utterance{
					Host:            env.hc,
					StartStopEpoch:  env.hub.stopEpoch.Load(),
					InitSafetyState: "active",
					Text:            "Open the settings panel",
					Source:          "voice_live",
					Phase:           phaseFinal,
					FilterAmbient:   true,
				}
			},
			wantStatus: routeStale,
		},
		{
			name:          "phase_final_newer_ingress_stale",
			withDecisions: true,
			decHandler: func(env *testEnv) http.HandlerFunc {
				return func(w http.ResponseWriter, _ *http.Request) {
					lease, _ := env.hub.BeginTurn(
						2,
						"newer command",
						context.Background(),
						time.Second,
						true,
						nil,
					)
					lease.Release()
					writeAnswers(w, map[string]any{
						"chunk_status": map[string]any{
							"choice":        "act_now",
							"confidence":    0.95,
							"probabilities": map[string]float64{"act_now": 0.95},
						},
						"action_kind": map[string]any{
							"choice":        "escalate_helium",
							"confidence":    0.90,
							"probabilities": map[string]float64{"escalate_helium": 0.90},
						},
					})
				}
			},
			buildU: func(t *testing.T, env *testEnv) utterance {
				return utterance{
					Host:           env.hc,
					StartStopEpoch: env.hub.stopEpoch.Load(),
					Text:           "Older delayed command",
					Source:         "voice_live",
					Phase:          phaseFinal,
					FilterAmbient:  true,
				}
			},
			wantStatus: routeStale,
		},
		{
			name:          "phase_partial_wait_more_unhandled",
			withDecisions: true,
			decHandler: func(_ *testEnv) http.HandlerFunc {
				return func(w http.ResponseWriter, _ *http.Request) {
					writeAnswers(w, map[string]any{
						"chunk_status": map[string]any{
							"choice":        "wait_more",
							"confidence":    0.91,
							"probabilities": map[string]float64{"wait_more": 0.91},
						},
						"action_kind": map[string]any{
							"choice":        "done",
							"confidence":    0.80,
							"probabilities": map[string]float64{"done": 0.80},
						},
					})
				}
			},
			buildU: func(t *testing.T, env *testEnv) utterance {
				return utterance{
					Host:           env.hc,
					StartStopEpoch: env.hub.stopEpoch.Load(),
					Text:           "Can you open the",
					Source:         "voice_live",
					Phase:          phasePartial,
					FromPartial:    true,
					FilterAmbient:  true,
				}
			},
			wantStatus: routeUnhandled,
		},
		{
			name:          "phase_probe_not_partial_safe_unhandled",
			withDecisions: true,
			decHandler: func(_ *testEnv) http.HandlerFunc {
				return func(w http.ResponseWriter, _ *http.Request) {
					writeAnswers(w, map[string]any{
						"chunk_status": map[string]any{
							"choice":        "act_now",
							"confidence":    0.95,
							"probabilities": map[string]float64{"act_now": 0.95},
						},
						"action_kind": map[string]any{
							"choice":        "escalate_helium",
							"confidence":    0.95,
							"probabilities": map[string]float64{"escalate_helium": 0.95},
						},
						"is_risky": map[string]any{"noul": 0.01},
					})
				}
			},
			buildU: func(t *testing.T, env *testEnv) utterance {
				return utterance{
					Host:           env.hc,
					StartStopEpoch: env.hub.stopEpoch.Load(),
					Text:           "Draft a memo",
					Source:         "voice_live",
					Phase:          phaseProbe,
					FromPartial:    true,
					FilterAmbient:  true,
					StillCurrentFn: func() bool { return true },
				}
			},
			wantStatus: routeUnhandled,
		},
		{
			name:          "phase_probe_still_current_fn_false_stale",
			withDecisions: true,
			decHandler: func(_ *testEnv) http.HandlerFunc {
				return func(w http.ResponseWriter, _ *http.Request) {
					writeAnswers(w, map[string]any{
						"chunk_status": map[string]any{
							"choice":        "act_now",
							"confidence":    0.96,
							"probabilities": map[string]float64{"act_now": 0.96},
						},
						"action_kind": map[string]any{
							"choice":        "click_item",
							"confidence":    0.96,
							"probabilities": map[string]float64{"click_item": 0.96},
						},
						"target_item": map[string]any{
							"choice":        "00",
							"confidence":    0.96,
							"probabilities": map[string]float64{"00": 0.96},
						},
						"is_risky": map[string]any{"noul": 0.01},
					})
				}
			},
			buildU: func(t *testing.T, env *testEnv) utterance {
				return utterance{
					Host:           env.hc,
					StartStopEpoch: env.hub.stopEpoch.Load(),
					Text:           "Click Docs",
					Source:         "voice_live",
					Phase:          phaseProbe,
					FromPartial:    true,
					FilterAmbient:  true,
					StillCurrentFn: func() bool { return false },
				}
			},
			wantStatus: routeStale,
		},
		{
			name:          "phase_probe_safe_click_handled",
			withDecisions: true,
			decHandler: func(_ *testEnv) http.HandlerFunc {
				return func(w http.ResponseWriter, _ *http.Request) {
					writeAnswers(w, map[string]any{
						"chunk_status": map[string]any{
							"choice":        "act_now",
							"confidence":    0.96,
							"probabilities": map[string]float64{"act_now": 0.96},
						},
						"action_kind": map[string]any{
							"choice":        "click_item",
							"confidence":    0.96,
							"probabilities": map[string]float64{"click_item": 0.96},
						},
						"target_item": map[string]any{
							"choice":        "00",
							"confidence":    0.96,
							"probabilities": map[string]float64{"00": 0.96},
						},
						"is_risky": map[string]any{"noul": 0.01},
					})
				}
			},
			buildU: func(t *testing.T, env *testEnv) utterance {
				return utterance{
					Host:           env.hc,
					StartStopEpoch: env.hub.stopEpoch.Load(),
					Text:           "Click Docs",
					Source:         "voice_live",
					Phase:          phaseProbe,
					FromPartial:    true,
					FilterAmbient:  true,
					StillCurrentFn: func() bool { return true },
				}
			},
			wantStatus: routeHandled,
			wantGen:    true,
			verify: func(t *testing.T, env *testEnv, _ routeOutcome) {
				waitForCondition(t, 2*time.Second, "probe turn completed", func() bool {
					return !env.hub.FastHandsActive()
				})
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var env *testEnv
			var handler http.HandlerFunc
			if tc.decHandler != nil {
				handler = func(w http.ResponseWriter, r *http.Request) {
					tc.decHandler(env)(w, r)
				}
			}
			env = newEnv(t, tc.withDecisions, handler)
			u := tc.buildU(t, env)
			out := env.hub.routeUtterance(context.Background(), u)
			if out.Status != tc.wantStatus {
				t.Fatalf("routeUtterance status = %v, want %v (out=%+v)", out.Status, tc.wantStatus, out)
			}
			if tc.wantGen && out.CommittedGen == 0 {
				t.Fatalf("expected CommittedGen > 0, got %+v", out)
			}
			if !tc.wantGen && out.CommittedGen != 0 {
				t.Fatalf("expected CommittedGen == 0, got %+v", out)
			}
			if tc.verify != nil {
				tc.verify(t, env, out)
			}
		})
	}
}

func TestRouteUtterancePointOnlyVoiceRespectsAmbientFilter(t *testing.T) {
	t.Parallel()
	// Verify ambient speech matching IsPointOnlyIntent ("Honey, where's my phone charger?")
	// with FilterAmbient=true NEVER bypasses ambient filtering or cancels an active turn,
	// both when Session==nil (voice_stt) and when Session!=nil (Live session).
	for _, withLiveSession := range []bool{false, true} {
		name := "voice_stt_nil_session"
		if withLiveSession {
			name = "live_session"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var decCalls atomic.Int32
			decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				decCalls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"answers": map[string]any{
						"chunk_status": map[string]any{
							"choice":        "ambient_ignore",
							"probabilities": map[string]float64{"ambient_ignore": 0.96, "act_now": 0.04},
						},
						"quick_action": map[string]any{
							"choice":        "needs_full_agent",
							"probabilities": map[string]any{"needs_full_agent": 0.96},
						},
						"is_directed_at_assistant": map[string]any{"probabilities": map[string]any{"true": 0.03}},
						"is_point_only":            map[string]any{"probabilities": map[string]any{"true": 0.01}},
						"is_risky":                 map[string]any{"probabilities": map[string]any{"true": 0.01}},
					},
				})
			}))
			t.Cleanup(decSrv.Close)

			st, err := store.Open(filepath.Join(t.TempDir(), "point-ambient.db"))
			if err != nil {
				t.Fatalf("store.Open: %v", err)
			}
			t.Cleanup(func() { _ = st.Close() })

			decClient := decisions.NewClient(decisions.Config{Endpoint: decSrv.URL, APIKey: "test-key"})
			hub, err := NewHub(HubConfig{
				Store:             st,
				Safety:            safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
				DecisionsRouter:   fastpath.NewDecisionsRouter(fastpath.DecisionsRouterConfig{Client: decClient}),
				FastHandsOverride: optStr("1"),
				STTShadowOverride: optStr("0"),
			})
			if err != nil {
				t.Fatalf("NewHub: %v", err)
			}
			t.Cleanup(func() { _ = hub.Close() })

			hc := &hostConn{hostID: "point-ambient-host", platform: "darwin"}
			hub.mu.Lock()
			hub.host = hc
			hub.mu.Unlock()

			var sess *live.Session
			turnSeq := uint64(1)
			if withLiveSession {
				sess = &live.Session{}
				turnSeq = sess.AdvanceVoiceTurnForTest()
				hub.mu.Lock()
				hub.session = sess
				hub.mu.Unlock()
				t.Cleanup(func() {
					hub.mu.Lock()
					if hub.session == sess {
						hub.session = nil
					}
					hub.mu.Unlock()
				})
			}

			lease, turnCtx := hub.BeginTurn(
				turnSeq,
				"active task",
				context.Background(),
				5*time.Second,
				true,
				nil,
			)
			defer hub.releaseFastHandsLease(lease)

			u := utterance{
				Host:            hc,
				Session:         sess,
				TurnSeq:         turnSeq,
				StartStopEpoch:  hub.stopEpoch.Load(),
				IngressSeq:      hub.NextIngressSeq(),
				InitSafetyState: "active",
				Text:            "Honey, where's my phone charger?",
				Source:          "voice_live",
				Started:         time.Now(),
				Phase:           phaseFinal,
				FilterAmbient:   true,
			}
			out := hub.routeUtterance(context.Background(), u)
			if out.Status != routeHandled || !out.IgnoredAmbient {
				t.Fatalf("ambient point-only voice must be suppressed directly by routeUtterance, got %+v", out)
			}
			if decCalls.Load() == 0 {
				t.Fatalf("ambient point-only voice must invoke Decisions ambient filter, got 0 calls")
			}
			if out.CommittedGen != 0 {
				t.Fatalf("expected ambient point-only voice to launch 0 turns, got %+v", out)
			}
			if turnCtx.Err() != nil {
				t.Fatalf("active user turn must NOT be cancelled by ambient point-only utterance: %v", turnCtx.Err())
			}
		})
	}
}

func TestAdvanceConsumedProtectsAgainstUnalignedLeakAndCosmeticContraction(t *testing.T) {
	t.Parallel()
	// Unaligned transient glitch must NEVER overwrite already-consumed prefix.
	prev := "Open whiteboard. Draw flowchart."
	got := advanceConsumedToEndOfChunk("totally unrelated glitch text", prev, "totally unrelated glitch text")
	if got != prev {
		t.Fatalf("expected unaligned advanceConsumedToEndOfChunk to preserve %q, got %q", prev, got)
	}
}

func TestRouteUtteranceLowConfShortReplaceActiveAppendsInsteadOfWipingGoal(t *testing.T) {
	t.Parallel()
	// A short, low-confidence replace_active correction ("No, Notes." at p=0.56)
	// must append into the active turn's TurnInbox rather than canceling the turn
	// and losing the richer multi-step goal.
	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"answers": map[string]any{
				"chunk_status": map[string]any{
					"choice":        "replace_active",
					"probabilities": map[string]float64{"replace_active": 0.56, "append_active": 0.44},
				},
				"action": map[string]any{
					"choice":        "need_planner",
					"probabilities": map[string]float64{"need_planner": 0.88},
				},
				"is_risky":       map[string]any{"probabilities": map[string]any{"true": 0.03}},
				"deep_reasoning": map[string]any{"probabilities": map[string]any{"true": 0.10}},
			},
		})
	}))
	t.Cleanup(decSrv.Close)

	st, err := store.Open(filepath.Join(t.TempDir(), "short-replace.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	decClient := decisions.NewClient(decisions.Config{Endpoint: decSrv.URL, APIKey: "test-key"})
	hub, err := NewHub(HubConfig{
		Store:             st,
		Safety:            safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
		DecisionsRouter:   fastpath.NewDecisionsRouter(fastpath.DecisionsRouterConfig{Client: decClient}),
		FastHandsOverride: optStr("1"),
		STTShadowOverride: optStr("0"),
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })

	hc := &hostConn{hostID: "short-replace-host", platform: "darwin"}
	hub.mu.Lock()
	hub.host = hc
	hub.planner = &live.Planner{}
	hub.mu.Unlock()

	lease, turnCtx := hub.BeginTurn(
		1,
		"go to notes and open the latest draft",
		context.Background(),
		5*time.Second,
		true,
		nil,
	)
	lease.Inbox().SetAcceptsAppend(true)
	hub.fastHandsActive.Add(1)
	defer func() {
		hub.fastHandsActive.Add(-1)
		hub.releaseFastHandsLease(lease)
	}()

	u := utterance{
		Host:            hc,
		TurnSeq:         1,
		StartStopEpoch:  hub.stopEpoch.Load(),
		IngressSeq:      hub.NextIngressSeq(),
		InitSafetyState: "active",
		Text:            "No, Notes.",
		Source:          "voice_live",
		Started:         time.Now(),
		Phase:           phaseFinal,
		FilterAmbient:   true,
	}
	out := hub.routeUtterance(context.Background(), u)
	if out.Status != routeHandled {
		t.Fatalf("expected short low-conf replace_active to be handled via append, got %+v", out)
	}
	if turnCtx.Err() != nil {
		t.Fatalf("active turn must NOT be canceled by short low-conf steering correction: %v", turnCtx.Err())
	}
	drained := lease.Inbox().Drain()
	if len(drained) != 1 || drained[0].PromptText != "No, Notes." {
		t.Fatalf("expected steering correction appended into active TurnInbox, got %+v", drained)
	}
}
