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
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"iter"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"

	"github.com/google/adk-recipes/core/go/computer-use/internal/decisions"
	"github.com/google/adk-recipes/core/go/computer-use/internal/decisions/clickdriver"
	"github.com/google/adk-recipes/core/go/computer-use/internal/desktop"
	"github.com/google/adk-recipes/core/go/computer-use/internal/fastpath"
	"github.com/google/adk-recipes/core/go/computer-use/internal/jscanvas"
	"github.com/google/adk-recipes/core/go/computer-use/internal/live"
	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/core/go/computer-use/internal/safety"
	"github.com/google/adk-recipes/core/go/computer-use/internal/store"
)

func TestSpeculativeParallelTurnOverlapsDecisionsRouterAndCutsLatency(t *testing.T) {
	t.Setenv("ADK_COMPUTER_USE_FAST_HANDS", "1")
	t.Setenv("ADK_COMPUTER_USE_PARALLEL_FLASH_LITE", "1")
	t.Setenv("ADK_COMPUTER_USE_SPECULATIVE_TURN", "1")
	t.Setenv("ADK_COMPUTER_USE_STT_SHADOW", "0")
	t.Setenv("ADK_COMPUTER_USE_ADVISOR", "0")

	st, err := store.Open(filepath.Join(t.TempDir(), "spec-overlap.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	var (
		timeMu              sync.Mutex
		llmStartedAt        time.Time
		decisionsFinishedAt time.Time
		actionExecutedAt    time.Time
		llmCallCount        atomic.Int32
		actionCount         atomic.Int32
	)
	llmStartedCh := make(chan struct{}, 1)
	llmStreamedCh := make(chan struct{})
	var llmStreamedOnce sync.Once
	actionCh := make(chan string, 4)

	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body := string(raw)
		if strings.Contains(body, `"pure_motor_ui_action"`) && !strings.Contains(body, `"quick_action"`) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"answers":{` +
				`"pure_motor_ui_action":{"noul":0.10},` +
				`"irreversible_or_sensitive_side_effect":{"noul":0.02},` +
				`"requires_planning_code_or_multi_step_reasoning":{"noul":0.88},` +
				`"question_point_or_chatter":{"noul":0.02}` +
				`}}`))
			return
		}
		isRouter := strings.Contains(body, `"chunk_status"`)
		if isRouter {
			select {
			case <-llmStreamedCh:
			case <-r.Context().Done():
				return
			case <-time.After(2 * time.Second):
			}
			time.Sleep(25 * time.Millisecond)
			timeMu.Lock()
			if decisionsFinishedAt.IsZero() {
				decisionsFinishedAt = time.Now()
			}
			timeMu.Unlock()
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"answers":{` +
			`"chunk_status":{"choice":"act_now","probabilities":{"act_now":0.98}},` +
			`"action_kind":{"choice":"escalate_helium","probabilities":{"escalate_helium":0.98}},` +
			`"is_risky":{"probabilities":{"true":0.02}},` +
			`"needs_deep_reasoning":{"probabilities":{"true":0.05}}` +
			`}}`))
	}))
	defer decSrv.Close()

	geminiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body := string(raw)
		if strings.Contains(body, "Plan and assistant claims are never proof") ||
			strings.Contains(body, "silent mid-turn supervisor") {
			payload := `{"candidates":[{"content":{"role":"model","parts":[{"text":"COMPLETE"}]},"finishReason":"STOP"}]}`
			if strings.Contains(r.URL.Path, "streamGenerateContent") {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte("data: " + payload + "\n\n"))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(payload))
			return
		}
		if !strings.Contains(r.URL.Path, "streamGenerateContent") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(
				[]byte(
					`{"candidates":[{"content":{"role":"model","parts":[{"text":"{\"action\":\"escalate\"}"}]},"finishReason":"STOP"}]}`,
				),
			)
			return
		}
		if !strings.Contains(body, `"functionResponse"`) && !strings.Contains(body, "Escalated from fast model") {
			llmCallCount.Add(1)
			timeMu.Lock()
			if llmStartedAt.IsZero() {
				llmStartedAt = time.Now()
			}
			timeMu.Unlock()
			select {
			case llmStartedCh <- struct{}{}:
			default:
			}
			payload := `{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"run_js","args":{"code":"await click(420, 310); done();","done":true}}}]},"finishReason":"STOP"}]}`
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: " + payload + "\n\n"))
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			llmStreamedOnce.Do(func() { close(llmStreamedCh) })
			return
		}
		payload := `{"candidates":[{"content":{"role":"model","parts":[{"text":"Clicked the target."}]},"finishReason":"STOP"}]}`
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: " + payload + "\n\n"))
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
		Store:           st,
		Safety:          safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
		DecisionsRouter: router,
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

	if _, err := st.SavePairedHost("h-spec-overlap", "Mac", "darwin", "secret-spec-overlap"); err != nil {
		t.Fatalf("SavePairedHost: %v", err)
	}
	hostConn, err := dialAndAuth(t, ctx, wsBase+"/host", "h-spec-overlap", "secret-spec-overlap")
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
			if json.Unmarshal(raw, &msg) != nil {
				continue
			}
			if msg["type"] == "action" {
				if cmd, ok := msg["command"].(map[string]any); ok {
					id, _ := cmd["id"].(string)
					kind, _ := cmd["kind"].(string)
					if kind == string(protocol.ActionClick) {
						actionCount.Add(1)
						timeMu.Lock()
						if actionExecutedAt.IsZero() {
							actionExecutedAt = time.Now()
						}
						timeMu.Unlock()
						select {
						case actionCh <- kind:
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

	t0 := time.Now()
	if err := sess.SendUserText("Click the primary button on the card."); err != nil {
		t.Fatalf("SendUserText: %v", err)
	}
	h.routeVoiceTranscript(sess, sess.TurnSeq(), "Click the primary button on the card.")

	select {
	case <-actionCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for click action from promoted speculative turn")
	}

	deadline := time.Now().Add(3 * time.Second)
	for h.FastHandsActive() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if h.FastHandsActive() {
		t.Fatal("expected FastHandsActive()==false after promoted speculative turn completed")
	}

	timeMu.Lock()
	llmStart := llmStartedAt
	decEnd := decisionsFinishedAt
	actTime := actionExecutedAt
	timeMu.Unlock()

	if llmStart.IsZero() || decEnd.IsZero() || actTime.IsZero() {
		t.Fatalf("missing timestamps: llmStart=%v decEnd=%v actTime=%v", llmStart, decEnd, actTime)
	}
	select {
	case <-llmStartedCh:
	default:
		t.Fatal("expected speculative Planner Step-0 stream to start")
	}
	if !llmStart.Before(decEnd) {
		t.Fatalf(
			"expected speculative Planner Step-0 to start BEFORE DecisionsRouter finished (llmStart=%v, decEnd=%v)",
			llmStart.Sub(t0),
			decEnd.Sub(t0),
		)
	}
	if actTime.Before(decEnd) {
		t.Fatalf(
			"expected CommitGate to block OS click until DecisionsRouter approved (actTime=%v < decEnd=%v)",
			actTime.Sub(t0),
			decEnd.Sub(t0),
		)
	}
	if got := llmCallCount.Load(); got != 1 {
		t.Fatalf("expected exactly 1 Step-0 LLM call (promoted without relaunch), got %d", got)
	}
	if totalToAction := actTime.Sub(t0); totalToAction >= 3*time.Second {
		t.Fatalf("expected promoted speculative turn to execute well under 3s, got %v", totalToAction)
	}

	// Verify /api/status exposes turn_controller snapshot cleanly.
	resp, err := http.Get(ts.URL + "/api/status")
	if err != nil {
		t.Fatalf("GET /api/status: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	var statusBody map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&statusBody); err != nil {
		t.Fatalf("decode /api/status: %v", err)
	}
	tcObj, ok := statusBody["turn_controller"].(map[string]any)
	if !ok {
		t.Fatalf("expected turn_controller object in /api/status, got %#v", statusBody["turn_controller"])
	}
	if active, _ := tcObj["active"].(bool); active {
		t.Fatalf("expected turn_controller.active=false after turn done, got %#v", tcObj)
	}
	if turnGen, _ := tcObj["turn_gen"].(float64); turnGen < 1 {
		t.Fatalf("expected turn_controller.turn_gen >= 1, got %#v", tcObj)
	}
}

type beforeEvaluateChokepointPort struct {
	ChokepointPort
	beforeEvaluate func(context.Context)
}

func (p beforeEvaluateChokepointPort) Evaluate(
	ctx context.Context,
	req clickdriver.ChokepointRequest,
) clickdriver.ChokepointDecision {
	if p.beforeEvaluate != nil {
		p.beforeEvaluate(ctx)
	}
	return p.ChokepointPort.Evaluate(ctx, req)
}

func TestSpeculativeTurnRejectedZeroSideEffects(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name         string
		utterance    string
		decisionsAns string
	}{
		{
			name:      "ambient_noise",
			utterance: "The weather forecast calls for light rain tomorrow afternoon.",
			decisionsAns: `{"answers":{` +
				`"chunk_status":{"choice":"ambient_ignore","probabilities":{"ambient_ignore":0.95}},` +
				`"action_kind":{"choice":"done","probabilities":{"done":0.95}},` +
				`"is_risky":{"probabilities":{"true":0.01}},` +
				`"needs_deep_reasoning":{"probabilities":{"true":0.05}}` +
				`}}`,
		},
		{
			name:      "is_risky",
			utterance: "Delete the production database right now.",
			decisionsAns: `{"answers":{` +
				`"chunk_status":{"choice":"act_now","probabilities":{"act_now":0.96}},` +
				`"action_kind":{"choice":"escalate_helium","probabilities":{"escalate_helium":0.96}},` +
				`"is_risky":{"probabilities":{"true":0.96}},` +
				`"needs_deep_reasoning":{"probabilities":{"true":0.90}}` +
				`}}`,
		},
		{
			name:      "question_only",
			utterance: "Explain what this error code means.",
			decisionsAns: `{"answers":{` +
				`"chunk_status":{"choice":"act_now","probabilities":{"act_now":0.96}},` +
				`"action_kind":{"choice":"done","probabilities":{"done":0.96}},` +
				`"needs_verbal_answer":{"probabilities":{"true":0.96}},` +
				`"is_risky":{"probabilities":{"true":0.01}},` +
				`"needs_deep_reasoning":{"probabilities":{"true":0.05}}` +
				`}}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			st, err := store.Open(filepath.Join(t.TempDir(), "spec-reject.db"))
			if err != nil {
				t.Fatalf("store.Open: %v", err)
			}
			defer func() { _ = st.Close() }()

			var (
				specClickActions atomic.Int32
				specTranscripts  atomic.Int32
				specStreamHit    atomic.Bool
				decDone          atomic.Bool
			)
			specStreamSentCh := make(chan struct{})
			var specStreamSentOnce sync.Once

			decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.ReadAll(r.Body)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.decisionsAns))
			}))
			defer decSrv.Close()

			// Speculative Planner immediately returns a click(999, 999) tool call.
			// For is_risky/point_only/question_only, the speculative turn is rejected
			// and the normal turn runs afterward with decDone==true returning text only.
			isRelaunchCase := tc.name == "is_risky" || tc.name == "point_only" || tc.name == "question_only"
			geminiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !strings.Contains(r.URL.Path, "streamGenerateContent") {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write(
						[]byte(
							`{"candidates":[{"content":{"role":"model","parts":[{"text":"{\"action\":\"escalate\"}"}]},"finishReason":"STOP"}]}`,
						),
					)
					return
				}
				var payload string
				isSpec := !decDone.Load()
				if isSpec {
					specStreamHit.Store(true)
					payload = `{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"run_js","args":{"code":"await click(999, 999);"}}}]},"finishReason":"STOP"}]}`
				} else {
					payload = `{"candidates":[{"content":{"role":"model","parts":[{"text":"Normal route done."}]},"finishReason":"STOP"}]}`
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte("data: " + payload + "\n\n"))
				if fl, ok := w.(http.Flusher); ok {
					fl.Flush()
				}
				if isSpec {
					specStreamSentOnce.Do(func() { close(specStreamSentCh) })
				}
			}))
			defer geminiSrv.Close()

			decClient := decisions.NewClient(decisions.Config{
				APIKey:     "test-key",
				Endpoint:   decSrv.URL,
				Timeout:    5 * time.Second,
				HTTPClient: decSrv.Client(),
			})
			router := fastpath.NewDecisionsRouter(fastpath.DecisionsRouterConfig{
				Client:  decClient,
				Timeout: 5 * time.Second,
			})

			h, err := NewHub(HubConfig{
				Store:                     st,
				Safety:                    safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
				DecisionsRouter:           router,
				FastHandsOverride:         optStr("1"),
				SpeculativeTurnOverride:   optStr("1"),
				ParallelSpecFlashOverride: optStr("1"),
				BitmapDecisionOverride:    optStr("0"),
				STTShadowOverride:         optStr("0"),
			})
			if err != nil {
				t.Fatalf("NewHub: %v", err)
			}
			defer func() { _ = h.Close() }()

			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()

			// Hold chokepoint evaluation until the speculative Planner stream has
			// flushed its decoy click FunctionCall so slow CI scheduling cannot
			// race EvaluateChunkChokepoint's HTTP timeout against speculative startup.
			h.chokepoint = beforeEvaluateChokepointPort{
				ChokepointPort: h.chokepoint,
				beforeEvaluate: func(cctx context.Context) {
					select {
					case <-specStreamSentCh:
					case <-cctx.Done():
					case <-ctx.Done():
					}
					time.Sleep(30 * time.Millisecond)
					decDone.Store(true)
				},
			}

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
				OnTranscript: func(role, text string, _ bool) {
					if role == "computer_use" && !isRelaunchCase {
						specTranscripts.Add(1)
					}
				},
			})
			_, _ = h.mailbox.Update(1, 1280, 720, makeValidJPEG(t))

			ts := httptest.NewServer(h.Handler())
			defer ts.Close()
			wsBase := "ws" + strings.TrimPrefix(ts.URL, "http")

			hostID := "h-spec-rej-" + tc.name
			if _, err := st.SavePairedHost(hostID, "Mac", "darwin", "secret-spec-rej"); err != nil {
				t.Fatalf("SavePairedHost: %v", err)
			}
			hostConn, err := dialAndAuth(t, ctx, wsBase+"/host", hostID, "secret-spec-rej")
			if err != nil {
				t.Fatalf("dialAndAuth /host: %v", err)
			}
			defer func() { _ = hostConn.CloseNow() }()
			// ws_host sends auth_ok before publishing h.host; wait until Hub registers hc.
			for connDeadline := time.Now().Add(2 * time.Second); !h.IsConnected() && time.Now().Before(connDeadline); {
				time.Sleep(2 * time.Millisecond)
			}
			if !h.IsConnected() {
				t.Fatalf("%s: host did not register on Hub after auth_ok", tc.name)
			}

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
					if msg["type"] == "action" {
						if cmd, ok := msg["command"].(map[string]any); ok {
							id, _ := cmd["id"].(string)
							if kind, _ := cmd["kind"].(string); kind == string(protocol.ActionClick) {
								specClickActions.Add(1)
							}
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

			if err := sess.SendUserText(tc.utterance); err != nil {
				t.Fatalf("SendUserText: %v", err)
			}
			h.routeVoiceTranscript(sess, sess.TurnSeq(), tc.utterance)

			deadline := time.Now().Add(5 * time.Second)
			for h.FastHandsActive() && time.Now().Before(deadline) {
				time.Sleep(5 * time.Millisecond)
			}
			time.Sleep(40 * time.Millisecond)

			if !specStreamHit.Load() {
				t.Fatalf(
					"%s: expected speculative Planner stream to produce click FunctionCall before rejection",
					tc.name,
				)
			}
			if got := specClickActions.Load(); got != 0 {
				t.Fatalf("%s: expected 0 OS click actions from rejected speculative turn, got %d", tc.name, got)
			}
			if !isRelaunchCase {
				if got := specTranscripts.Load(); got != 0 {
					t.Fatalf(
						"%s: expected 0 assistant transcripts from rejected speculative turn, got %d",
						tc.name,
						got,
					)
				}
				if tc.name != "quick_action" {
					ov := h.overlays.Snapshot()
					if len(ov.Annotations) != 0 || len(ov.Cards) != 0 || ov.Banner != nil {
						t.Fatalf("%s: expected 0 overlays from rejected speculative turn, got %+v", tc.name, ov)
					}
				}
			}
			if h.FastHandsActive() {
				t.Fatalf("%s: expected FastHandsActive()==false after rejection", tc.name)
			}
		})
	}
}

func TestLiveVoiceAppendNonBlockingAsyncSTTShadowCorrection(t *testing.T) {
	t.Parallel()
	st, err := store.Open(filepath.Join(t.TempDir(), "async-append.db"))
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
			`"needs_deep_reasoning":{"probabilities":{"true":0.05}}` +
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
		payload := `{"candidates":[{"content":{"role":"model","parts":[{"text":"Applied both directives."}]},"finishReason":"STOP"}]}`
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

	if _, err := st.SavePairedHost("h-async-app", "Mac", "darwin", "secret-async-app"); err != nil {
		t.Fatalf("SavePairedHost: %v", err)
	}
	hostConn, err := dialAndAuth(t, ctx, wsBase+"/host", "h-async-app", "secret-async-app")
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

	// Start active turn (step 1 blocks on releaseStep1).
	_ = sess.SendUserText("Open the project workspace.")
	h.startTurn(
		context.Background(),
		turnSpec{Origin: originUserFastHands, TurnSeq: sess.TurnSeq(), Text: "Open the project workspace."},
	)
	select {
	case <-step1Started:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for step 1 to start")
	}

	// Seed mic PCM and install a gated STT shadow that blocks until released
	// after routeVoiceTranscript returns, proving strictly non-blocking append.
	h.appendSTTShadowPCM(makeTonePCM16k(1000*time.Millisecond, 1500))
	releaseShadow := make(chan struct{})
	shadowDone := make(chan struct{}, 1)
	h.sttShadowMu.Lock()
	h.sttShadowVerifyFn = func(sctx context.Context, _ []byte, _ string, _ []string) (sttShadowVerdict, error) {
		select {
		case <-releaseShadow:
		case <-sctx.Done():
			return sttShadowVerdict{}, sctx.Err()
		}
		defer func() {
			select {
			case shadowDone <- struct{}{}:
			default:
			}
		}()
		return sttShadowVerdict{Verdict: "CORRECT", Text: "also search for AcmeTool docs"}, nil
	}
	h.sttShadowMu.Unlock()

	// Mid-turn live_voice_append must return immediately without waiting on shadow STT.
	appendStart := time.Now()
	_ = sess.SendUserText("also search for acme tool docks")
	h.routeVoiceTranscript(sess, sess.TurnSeq(), "also search for acme tool docks")
	appendElapsed := time.Since(appendStart)
	close(releaseShadow)
	if appendElapsed >= 150*time.Millisecond {
		t.Fatalf("expected non-blocking live_voice_append (<150ms despite gated shadow), got %v", appendElapsed)
	}

	// Wait for the async shadow correction to finish and patch the queued entry
	// in place on TurnInbox, then release step 1 and verify the LLM sees the
	// corrected directive cleanly without the misheard text.
	select {
	case <-shadowDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for async STT shadow to complete")
	}
	time.Sleep(30 * time.Millisecond)
	close(releaseStep1)

	select {
	case body := <-step2BodyCh:
		if strings.Contains(body, "also search for acme tool docks") {
			t.Fatalf("expected queued mishear to be patched in place on TurnInbox, got %s", body)
		}
		if !strings.Contains(body, "also search for AcmeTool docs") {
			t.Fatalf("expected step 2 prompt to include async CORRECT directive, got %s", body)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for step 2 LLM call")
	}

	deadline := time.Now().Add(2 * time.Second)
	for h.FastHandsActive() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
}

func TestSTTShadowShouldVerifyUtteranceModes(t *testing.T) {
	// Explicit "0" / "no" disables all.
	for _, off := range []string{"0", "false", "off", "no"} {
		t.Setenv("ADK_COMPUTER_USE_STT_SHADOW", off)
		if sttShadowShouldVerifyUtterance("open the AcmeTool repository") {
			t.Fatalf("mode=%q: expected false", off)
		}
	}

	// Explicit "1" / "always" / unset verifies all non-empty utterances including short ones.
	for _, on := range []string{"1", "true", "on", "always", ""} {
		t.Setenv("ADK_COMPUTER_USE_STT_SHADOW", on)
		if !sttShadowShouldVerifyUtterance("scroll down") {
			t.Fatalf("mode=%q: expected true for short command", on)
		}
		if !sttShadowShouldVerifyUtterance("AcmoTool") {
			t.Fatalf("mode=%q: expected true for camelCase token", on)
		}
	}

	// "auto" skips trivially clean <=2-word pure-ASCII <=14-rune commands,
	// while verifying longer sentences, camelCase proper nouns, digits/symbols, and non-ASCII.
	t.Setenv("ADK_COMPUTER_USE_STT_SHADOW", "auto")
	for _, skip := range []string{"scroll down", "click save", "Go back", "next tab"} {
		if sttShadowShouldVerifyUtterance(skip) {
			t.Errorf("mode=auto: expected trivially clean %q to skip shadow verification", skip)
		}
	}
	for _, verify := range []string{
		"AcmoTool",
		"open PR #42",
		"click the submit button",
		"search for acme tool docks",
		"café menu",
		"open settings...",
	} {
		if !sttShadowShouldVerifyUtterance(verify) {
			t.Errorf("mode=auto: expected %q to run shadow verification", verify)
		}
	}
}

func TestSpeculativeTurnSkippedWhenPrivacyPausedOrDenylisted(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		setup func(h *Hub)
	}{
		{
			name: "privacy_paused_rec_denylisted",
			setup: func(h *Hub) {
				h.recMu.Lock()
				h.recDenylisted = true
				h.recMu.Unlock()
			},
		},
		{
			name: "privacy_paused_rec_secure_input",
			setup: func(h *Hub) {
				h.recMu.Lock()
				h.recSecureIn = true
				h.recMu.Unlock()
			},
		},
		{
			name: "session_ctx_denylisted",
			setup: func(h *Hub) {
				h.sessionCtx.UpdateWorkspace("1Password", "com.1password.1password", "", true)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			st, err := store.Open(filepath.Join(t.TempDir(), "spec-privacy.db"))
			if err != nil {
				t.Fatalf("store.Open: %v", err)
			}
			defer func() { _ = st.Close() }()

			var geminiCalls atomic.Int32
			decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				time.Sleep(50 * time.Millisecond)
				w.Header().Set("Content-Type", "application/json")
				// Return ambient noise so only a speculative launch would ever hit geminiSrv.
				_, _ = w.Write([]byte(`{"answers":{` +
					`"quick_action":{"choice":"needs_full_agent","probabilities":{"needs_full_agent":0.95}},` +
					`"is_point_only":{"probabilities":{"true":0.01}},` +
					`"is_directed_at_assistant":{"probabilities":{"true":0.05}},` +
					`"is_risky":{"probabilities":{"true":0.01}},` +
					`"needs_deep_reasoning":{"probabilities":{"true":0.05}},` +
					`"is_question_only":{"probabilities":{"true":0.01}},` +
					`"is_non_action_reaction":{"probabilities":{"true":0.05}},` +
					`"is_cancel_or_replace":{"probabilities":{"true":0.01}},` +
					`"pure_motor_ui_action":{"probabilities":{"true":0.05}}` +
					`}}`))
			}))
			defer decSrv.Close()

			geminiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				geminiCalls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write(
					[]byte(
						`{"candidates":[{"content":{"role":"model","parts":[{"text":"Should never run."}]},"finishReason":"STOP"}]}`,
					),
				)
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

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			hostID := "h-spec-priv-" + tc.name
			if _, err := st.SavePairedHost(hostID, "Mac", "darwin", "secret-spec-priv"); err != nil {
				t.Fatalf("SavePairedHost: %v", err)
			}
			hostConn, err := dialAndAuth(t, ctx, wsBase+"/host", hostID, "secret-spec-priv")
			if err != nil {
				t.Fatalf("dialAndAuth /host: %v", err)
			}
			defer func() { _ = hostConn.CloseNow() }()
			go func() {
				for {
					if _, _, readErr := hostConn.Read(ctx); readErr != nil {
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

			tc.setup(h)

			if err := sess.SendUserText("Click the unlock button on screen."); err != nil {
				t.Fatalf("SendUserText: %v", err)
			}
			h.routeVoiceTranscript(sess, sess.TurnSeq(), "Click the unlock button on screen.")
			time.Sleep(30 * time.Millisecond)

			if got := geminiCalls.Load(); got != 0 {
				t.Fatalf("%s: expected 0 speculative LLM/screenshot calls, got %d", tc.name, got)
			}
		})
	}
}

func TestSpeculativeTurnStoppedDuringDecisionsRouterDoesNotLaunchFreshTurn(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		stopHook func(h *Hub)
	}{
		{
			name: "stop_all_during_decisions",
			stopHook: func(h *Hub) {
				h.StopAll("user_stop")
			},
		},
		{
			name: "cancel_active_stop_all_during_decisions",
			stopHook: func(h *Hub) {
				h.CancelActive("stop_all")
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			st, err := store.Open(filepath.Join(t.TempDir(), "spec-stop.db"))
			if err != nil {
				t.Fatalf("store.Open: %v", err)
			}
			defer func() { _ = st.Close() }()

			var (
				actionCount    atomic.Int32
				specStreamOnce sync.Once
			)
			specStreamSentCh := make(chan struct{})
			routerEnteredCh := make(chan struct{}, 1)
			releaseRouterCh := make(chan struct{})

			decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				if strings.Contains(string(raw), `"chunk_status"`) {
					select {
					case <-specStreamSentCh:
					case <-r.Context().Done():
						return
					case <-time.After(2 * time.Second):
					}
					select {
					case routerEnteredCh <- struct{}{}:
					default:
					}
					select {
					case <-releaseRouterCh:
					case <-r.Context().Done():
						return
					}
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"answers":{` +
					`"chunk_status":{"choice":"act_now","probabilities":{"act_now":0.97}},` +
					`"action_kind":{"choice":"escalate_helium","probabilities":{"escalate_helium":0.97}},` +
					`"is_risky":{"probabilities":{"true":0.01}},` +
					`"needs_deep_reasoning":{"probabilities":{"true":0.05}}` +
					`}}`))
			}))
			defer decSrv.Close()

			geminiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				payload := `{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"run_js","args":{"code":"await click(300, 300);"}}}]},"finishReason":"STOP"}]}`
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
				specStreamOnce.Do(func() { close(specStreamSentCh) })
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

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			hostID := "h-spec-stop-" + tc.name
			if _, err := st.SavePairedHost(hostID, "Mac", "darwin", "secret-spec-stop"); err != nil {
				t.Fatalf("SavePairedHost: %v", err)
			}
			hostConn, err := dialAndAuth(t, ctx, wsBase+"/host", hostID, "secret-spec-stop")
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
						actionCount.Add(1)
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

			if err := sess.SendUserText("Click the save button."); err != nil {
				t.Fatalf("SendUserText: %v", err)
			}
			routeDone := make(chan struct{})
			go func() {
				defer close(routeDone)
				h.routeVoiceTranscript(sess, sess.TurnSeq(), "Click the save button.")
			}()

			select {
			case <-routerEnteredCh:
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for DecisionsRouter to enter")
			}

			tc.stopHook(h)
			close(releaseRouterCh)

			select {
			case <-routeDone:
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for routeVoiceTranscript to exit")
			}
			time.Sleep(40 * time.Millisecond)

			if committed := h.CommittedTurnCount(); committed != 0 {
				t.Fatalf(
					"%s: expected 0 committed/fresh Planner turns after stop (committed=%d), got %d",
					tc.name,
					committed,
					committed,
				)
			}
			if got := actionCount.Load(); got != 0 {
				t.Fatalf("%s: expected 0 OS actions after stop, got %d", tc.name, got)
			}
			if h.FastHandsActive() {
				t.Fatalf("%s: expected FastHandsActive()==false after stop", tc.name)
			}
		})
	}
}

func TestFinalizeFastHandsTurnCancelledSkipsTurnEndAndPreservesNewerFunnelGoal(t *testing.T) {
	t.Parallel()
	st, err := store.Open(filepath.Join(t.TempDir(), "finalize-cancelled.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	h, err := NewHub(HubConfig{
		Store:  st,
		Safety: safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer func() { _ = h.Close() }()

	ts := httptest.NewServer(h.Handler())
	defer ts.Close()
	wsBase := "ws" + strings.TrimPrefix(ts.URL, "http")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if _, err := st.SavePairedHost("h-fin-cancel", "Mac", "darwin", "secret-fin-cancel"); err != nil {
		t.Fatalf("SavePairedHost: %v", err)
	}
	hostConn, err := dialAndAuth(t, ctx, wsBase+"/host", "h-fin-cancel", "secret-fin-cancel")
	if err != nil {
		t.Fatalf("dialAndAuth /host: %v", err)
	}
	defer func() { _ = hostConn.CloseNow() }()

	var turnEndCount atomic.Int32
	go func() {
		for {
			_, raw, readErr := hostConn.Read(ctx)
			if readErr != nil {
				return
			}
			var msg map[string]any
			if json.Unmarshal(raw, &msg) == nil && msg["type"] == "turn_end" {
				turnEndCount.Add(1)
			}
		}
	}()

	sess, err := live.Start(ctx, live.Config{
		FastHandsMode: true,
		FrameInterval: time.Hour,
		TimerTick:     time.Hour,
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
	h.mu.Lock()
	h.session = sess
	h.mu.Unlock()

	// Start turn 1, then preempt with turn 2 which sets a newer funnel goal.
	_ = sess.SendUserText("old turn")
	lease1, ctx1 := h.BeginTurn(1, "old turn", context.Background(), time.Second, true, nil)
	_ = sess.SendUserText("newer turn")
	lease2, _ := h.BeginTurn(2, "newer turn", context.Background(), time.Second, true, nil)
	defer lease2.Release()

	fnl := sess.Funnel()
	if fnl == nil {
		t.Fatal("expected non-nil ReactiveFunnel on live.Session")
	}
	fnl.SetGoal(2, "newer turn", false)

	// Finalize turn 1 with res.Cancelled=true and err=nil (the Planner cancel path).
	(&turnRun{hub: h, spec: turnSpec{Origin: originUserFastHands}, startSess: sess, turnSeq: 1, clean: "old turn", lease: lease1, ctx: ctx1}).finish(
		live.TurnResult{Cancelled: true},
		nil,
	)
	time.Sleep(40 * time.Millisecond)

	if got := turnEndCount.Load(); got != 0 {
		t.Fatalf("expected 0 turn_end messages for cancelled turn, got %d", got)
	}
	h.specMu.Lock()
	lastDone := h.lastUserTurnDoneAt
	h.specMu.Unlock()
	if !lastDone.IsZero() {
		t.Fatalf("expected recordUserTurnReplyOnly to be skipped on res.Cancelled, got lastUserTurnDoneAt=%v", lastDone)
	}
	if !fnl.HasActiveGoal() || fnl.GoalSnapshot().Objective != "newer turn" {
		t.Fatalf("expected cancelled older turn NOT to wipe newer turn's funnel goal, got %+v", fnl.GoalSnapshot())
	}
}

func TestLaunchAsyncAppendSTTShadowStaleSuppressesBroadcastsAndActiveUpdatesIntent(t *testing.T) {
	t.Parallel()
	st, err := store.Open(filepath.Join(t.TempDir(), "async-shadow-stale.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	now := time.Now()
	h, err := NewHub(HubConfig{
		Store:             st,
		Safety:            safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
		Clock:             func() time.Time { return now },
		STTShadowOverride: optStr("1"),
		FastHandsOverride: optStr("1"),
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer func() { _ = h.Close() }()

	ts := httptest.NewServer(h.Handler())
	defer ts.Close()
	wsBase := "ws" + strings.TrimPrefix(ts.URL, "http")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Connect an observer WebSocket to verify broadcasts cleanly.
	obsConn, _, err := websocket.Dial(ctx, wsBase+"/ws", nil)
	if err != nil {
		t.Fatalf("dial /ws: %v", err)
	}
	defer func() { _ = obsConn.CloseNow() }()

	var (
		broadcastMu sync.Mutex
		broadcasts  []map[string]any
	)
	go func() {
		for {
			_, raw, readErr := obsConn.Read(ctx)
			if readErr != nil {
				return
			}
			var msg map[string]any
			if json.Unmarshal(raw, &msg) == nil {
				broadcastMu.Lock()
				broadcasts = append(broadcasts, msg)
				broadcastMu.Unlock()
			}
		}
	}()

	h.planner = live.NewPlanner(live.Config{
		Mailbox:        h.mailbox,
		Executor:       h.executor,
		SessionContext: h.sessionCtx,
	})
	h.appendSTTShadowPCM(makeTonePCM16k(1000*time.Millisecond, 1500))
	wavBytes, pcmBytes := h.snapshotAppendSTTShadowAudio()

	// 1. Stale turn: turn finishes BEFORE async shadow returns -> ZERO broadcasts!
	lease1, _ := h.BeginTurn(1, "initial goal", context.Background(), time.Second, true, nil)
	releaseStale := make(chan struct{})
	staleDone := make(chan struct{})
	h.sttShadowMu.Lock()
	h.sttShadowVerifyFn = func(_ context.Context, _ []byte, _ string, _ []string) (sttShadowVerdict, error) {
		<-releaseStale
		defer close(staleDone)
		return sttShadowVerdict{Verdict: "CORRECT", Text: "corrected after turn ended"}, nil
	}
	h.sttShadowMu.Unlock()

	h.launchAsyncAppendSTTShadow(
		1,
		lease1.Gen(),
		lease1.Inbox(),
		1,
		"misheard after turn ended",
		"initial goal",
		false,
		wavBytes,
		pcmBytes,
	)
	lease1.Release() // Turn ends BEFORE shadow finishes.
	close(releaseStale)
	<-staleDone
	time.Sleep(50 * time.Millisecond)

	broadcastMu.Lock()
	for _, m := range broadcasts {
		if m["type"] == "stt_corrected" || m["type"] == "ambient_ignored" {
			broadcastMu.Unlock()
			t.Fatalf("expected ZERO stale stt_corrected/ambient_ignored broadcasts after turn ended, got %+v", m)
		}
	}
	broadcastMu.Unlock()

	// 2. Active NOISE verdict: broadcasts ambient_ignored with reason="stt_shadow_noise"
	// and does NOT overwrite lastUserIntent.
	h.setUserIntent("Original active goal")
	lease2, _ := h.BeginTurn(2, "Original active goal", context.Background(), time.Second, true, nil)
	defer lease2.Release()

	noiseDone := make(chan struct{})
	h.sttShadowMu.Lock()
	h.sttShadowVerifyFn = func(_ context.Context, _ []byte, _ string, _ []string) (sttShadowVerdict, error) {
		defer close(noiseDone)
		return sttShadowVerdict{Verdict: "NOISE"}, nil
	}
	h.sttShadowMu.Unlock()

	h.launchAsyncAppendSTTShadow(
		2,
		lease2.Gen(),
		lease2.Inbox(),
		1,
		"cough background sound",
		"Original active goal",
		false,
		wavBytes,
		pcmBytes,
	)
	<-noiseDone

	deadline := time.Now().Add(2 * time.Second)
	sawNoiseReason := false
	for !sawNoiseReason && time.Now().Before(deadline) {
		broadcastMu.Lock()
		for _, m := range broadcasts {
			if m["type"] == "ambient_ignored" && m["source"] == "stt_shadow_append" &&
				m["reason"] == "stt_shadow_noise" {
				sawNoiseReason = true
				break
			}
		}
		broadcastMu.Unlock()
		if !sawNoiseReason {
			time.Sleep(10 * time.Millisecond)
		}
	}
	if !sawNoiseReason {
		t.Fatal("expected ambient_ignored broadcast with source=stt_shadow_append reason=stt_shadow_noise")
	}
	h.mu.RLock()
	intentAfterNoise := h.lastUserIntent
	h.mu.RUnlock()
	if intentAfterNoise != "Original active goal" {
		t.Fatalf("expected NOISE append verdict NOT to pollute lastUserIntent, got %q", intentAfterNoise)
	}
}

func TestSpecGateFixesRiskyAppendDeadSpecFallbackReflexMatchAndOSWorldSpecGate(t *testing.T) {
	t.Run("P1_1_risky_mid_turn_voice_never_optimistically_appends", func(t *testing.T) {
		st, err := store.Open(filepath.Join(t.TempDir(), "risky-append.db"))
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		defer func() { _ = st.Close() }()

		// Decisions endpoint marks the mid-turn instruction as directed + risky.
		decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"answers":{` +
				`"chunk_status":{"choice":"append_active","probabilities":{"append_active":0.97}},` +
				`"action_kind":{"choice":"escalate_helium","probabilities":{"escalate_helium":0.97}},` +
				`"is_risky":{"probabilities":{"true":0.96}},` +
				`"needs_deep_reasoning":{"probabilities":{"true":0.10}}` +
				`}}`))
		}))
		defer decSrv.Close()

		var llmCalls atomic.Int32
		geminiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			llmCalls.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write(
				[]byte(
					"data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"Handled safely by planner.\"}]}}]}\n\n",
				),
			)
		}))
		defer geminiSrv.Close()

		decClient := decisions.NewClient(decisions.Config{
			APIKey:   "test-key",
			Endpoint: decSrv.URL,
			Timeout:  time.Second,
		})
		router := fastpath.NewDecisionsRouter(fastpath.DecisionsRouterConfig{
			Client:  decClient,
			Timeout: time.Second,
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
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		if _, err := st.SavePairedHost("h-risky", "Mac", "darwin", "secret-risky"); err != nil {
			t.Fatalf("SavePairedHost: %v", err)
		}
		hostConn, err := dialAndAuth(t, ctx, wsBase+"/host", "h-risky", "secret-risky")
		if err != nil {
			t.Fatalf("dialAndAuth: %v", err)
		}
		defer func() { _ = hostConn.CloseNow() }()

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

		// Simulate an active turn already running in TurnController with its TurnInbox open.
		lease, activeCtx := h.BeginTurn(
			1,
			"Open settings",
			context.Background(),
			5*time.Second,
			true,
			nil,
		)
		defer lease.Release()

		if err := sess.SendUserText("Delete all production databases now."); err != nil {
			t.Fatalf("SendUserText: %v", err)
		}
		h.routeVoiceTranscript(sess, sess.TurnSeq(), "Delete all production databases now.")

		// Risky mid-turn directive MUST NOT be buffered into startupAppends; it must
		// cancel the prior turn and run through full planner!
		if activeCtx.Err() == nil {
			t.Fatal("expected risky mid-turn voice instruction to preempt prior turn rather than optimistically append")
		}
		deadline := time.Now().Add(2 * time.Second)
		for llmCalls.Load() == 0 && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		if llmCalls.Load() == 0 {
			t.Fatal("expected risky mid-turn instruction to run cleanly through Planner planner")
		}
	})

	t.Run("P1_3_dead_speculative_turn_falls_back_to_normal_launch_without_stale_intent", func(t *testing.T) {
		st, err := store.Open(filepath.Join(t.TempDir(), "dead-spec.db"))
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		defer func() { _ = st.Close() }()

		specErroredCh := make(chan struct{})
		releaseRouterCh := make(chan struct{})
		closeReleaseRouter := func() {
			select {
			case <-releaseRouterCh:
			default:
				close(releaseRouterCh)
			}
		}
		decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-specErroredCh:
			case <-r.Context().Done():
				return
			case <-time.After(2 * time.Second):
			}
			select {
			case <-releaseRouterCh:
			case <-r.Context().Done():
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"answers":{` +
				`"chunk_status":{"choice":"act_now","probabilities":{"act_now":0.97}},` +
				`"action_kind":{"choice":"escalate_helium","probabilities":{"escalate_helium":0.97}},` +
				`"is_risky":{"probabilities":{"true":0.02}},` +
				`"needs_deep_reasoning":{"probabilities":{"true":0.05}}` +
				`}}`))
		}))
		defer decSrv.Close()
		defer closeReleaseRouter()

		var failSpec atomic.Bool
		failSpec.Store(true)
		var reqCount atomic.Int32
		fallbackDone := make(chan struct{})
		geminiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := reqCount.Add(1)
			if failSpec.Load() {
				// Fail speculative Step-0 attempts with HTTP 400 so the unapproved
				// speculative goroutine exits immediately (without burning recoveries)
				// BEFORE DecisionsRouter finishes.
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"code":400,"message":"simulated early speculative failure"}}`))
				if n >= 1 {
					select {
					case <-specErroredCh:
					default:
						close(specErroredCh)
					}
				}
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write(
				[]byte(
					"data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"Normal fallback succeeded.\"}]}}]}\n\n",
				),
			)
			select {
			case <-fallbackDone:
			default:
				close(fallbackDone)
			}
		}))
		defer geminiSrv.Close()

		decClient := decisions.NewClient(decisions.Config{
			APIKey:   "test-key",
			Endpoint: decSrv.URL,
			Timeout:  3 * time.Second,
		})
		router := fastpath.NewDecisionsRouter(fastpath.DecisionsRouterConfig{
			Client:  decClient,
			Timeout: 3 * time.Second,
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
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		if _, err := st.SavePairedHost("h-deadspec", "Mac", "darwin", "secret-deadspec"); err != nil {
			t.Fatalf("SavePairedHost: %v", err)
		}
		hostConn, err := dialAndAuth(t, ctx, wsBase+"/host", "h-deadspec", "secret-deadspec")
		if err != nil {
			t.Fatalf("dialAndAuth: %v", err)
		}
		defer func() { _ = hostConn.CloseNow() }()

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

		if err := sess.SendUserText("Click the refresh button."); err != nil {
			t.Fatalf("SendUserText: %v", err)
		}
		go func() {
			<-specErroredCh
			// Wait for the speculative goroutine to exit and clear itself from TurnController
			// before releasing DecisionsRouter and allowing the normal fallback launch to succeed.
			time.Sleep(300 * time.Millisecond)
			failSpec.Store(false)
			closeReleaseRouter()
		}()
		h.routeVoiceTranscript(sess, sess.TurnSeq(), "Click the refresh button.")

		select {
		case <-fallbackDone:
		case <-time.After(3 * time.Second):
			t.Fatalf("expected dead speculative turn to fall back to normal launch (reqCount=%d)", reqCount.Load())
		}
		if committed := h.CommittedTurnCount(); committed != 1 {
			t.Fatalf("expected exactly 1 committed fallback turn after dead speculative exit, got %d", committed)
		}
	})

	t.Run(
		"P2_6_cached_partial_reflex_exact_match_only_and_P2_8_osworld_bridge_disables_speculation",
		func(t *testing.T) {
			st, err := store.Open(filepath.Join(t.TempDir(), "p2-6-8.db"))
			if err != nil {
				t.Fatalf("store.Open: %v", err)
			}
			defer func() { _ = st.Close() }()
			h, err := NewHub(HubConfig{
				Store:  st,
				Safety: safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
			})
			if err != nil {
				t.Fatalf("NewHub: %v", err)
			}
			defer func() { _ = h.Close() }()

			// P2-8: OSWorld bridge host MUST disable speculative visual turn.
			osworldHC := &hostConn{
				hostID:       "osworld-bridge",
				platform:     "linux",
				capabilities: map[string]bool{"osworld_bridge": true},
			}
			if h.canSpeculateVisualTurn(osworldHC) {
				t.Fatal("expected canSpeculateVisualTurn=false for OSWorld bridge host")
			}
			normalHC := &hostConn{
				hostID:   "mac-desktop",
				platform: "darwin",
			}
			if !h.canSpeculateVisualTurn(normalHC) {
				t.Fatal("expected canSpeculateVisualTurn=true for normal desktop host")
			}
		},
	)
}

func TestSpeculativePartialStopCancelsTurnWithoutStopAllAndIgnoresStopTheMusic(t *testing.T) {
	t.Parallel()
	st, err := store.Open(filepath.Join(t.TempDir(), "s1-2-stop.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()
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
	h.partialCommitDelay = 40 * time.Millisecond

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
	h.mu.Lock()
	h.session = sess
	h.mu.Unlock()

	// Case A: Bare "Stop" held past debounce cancels active turn, advances
	// sttShadowGen/CommittedIngressSeq to fence in-flight work, keeps session
	// open (never calls StopAll / never bumps stopEpoch), and preserves pending
	// confirmations.
	lease1, turnCtx1 := h.BeginTurn(1, "long task", ctx, 5*time.Second, true, nil)
	defer lease1.Release()
	stopEpochBefore := h.stopEpoch.Load()
	shadowGenBefore := h.sttShadowGen.Load()
	ingressBefore := h.CommittedIngressSeq()

	tSeq := sess.TurnSeq()
	h.handlePartialVoiceTranscript(sess, tSeq, "Stop")
	select {
	case <-turnCtx1.Done():
	case <-time.After(1 * time.Second):
		t.Fatal("expected bare 'Stop' partial held past debounce to cancel active TurnController turn")
	}
	if gotEpoch := h.stopEpoch.Load(); gotEpoch != stopEpochBefore {
		t.Fatalf("expected partial stop NEVER to call StopAll (stopEpoch %d -> %d)", stopEpochBefore, gotEpoch)
	}
	if gotShadow := h.sttShadowGen.Load(); gotShadow <= shadowGenBefore {
		t.Fatalf("expected partial stop to advance sttShadowGen (%d -> %d)", shadowGenBefore, gotShadow)
	}
	if gotIngress := h.CommittedIngressSeq(); gotIngress <= ingressBefore {
		t.Fatalf("expected partial stop to advance CommittedIngressSeq (%d -> %d)", ingressBefore, gotIngress)
	}
	h.mu.RLock()
	stillOpen := h.session == sess
	h.mu.RUnlock()
	if !stillOpen {
		t.Fatal("expected Live session to remain open after partial voice stop")
	}

	// Case B: "Stop" followed quickly by "Stop the music" cancels debounce and leaves active turn running.
	lease2, turnCtx2 := h.BeginTurn(2, "another task", ctx, 5*time.Second, true, nil)
	defer lease2.Release()

	h.handlePartialVoiceTranscript(sess, tSeq, "Stop")
	time.Sleep(10 * time.Millisecond)
	h.handlePartialVoiceTranscript(sess, tSeq, "Stop the music")
	time.Sleep(80 * time.Millisecond)
	if turnCtx2.Err() != nil {
		t.Fatalf("expected 'Stop the music' to cancel partial stop debounce, but turn was canceled: %v", turnCtx2.Err())
	}
}

func TestSpeculativeDecisionsAXClickIdenticalFrameAndShowNumbersNoFlash(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "s1-3-s5-11.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	h, err := NewHub(HubConfig{
		Store:  st,
		Safety: safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer func() { _ = h.Close() }()

	ts := httptest.NewServer(h.Handler())
	defer ts.Close()
	wsBase := "ws" + strings.TrimPrefix(ts.URL, "http")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := st.SavePairedHost("h-s1-3", "Mac", "macos", "secret-s1-3"); err != nil {
		t.Fatalf("SavePairedHost: %v", err)
	}
	hostWS, err := dialAndAuth(t, ctx, wsBase+"/host", "h-s1-3", "secret-s1-3")
	if err != nil {
		t.Fatalf("dialAndAuth: %v", err)
	}
	defer func() { _ = hostWS.CloseNow() }()

	_, _ = h.mailbox.Update(1, 1280, 720, makeValidJPEG(t))
	h.handleAXControlsSnapshot(map[string]any{
		"app_name": "Chrome",
		"controls": []any{
			map[string]any{
				"id":    float64(1),
				"role":  "Button",
				"label": "Save",
				"x":     float64(300),
				"y":     float64(220),
				"w":     float64(80),
				"h":     float64(32),
			},
		},
	})

	var (
		hostOverlayCount atomic.Int32
		showNumbersCount atomic.Int32
		showNumbersCh    = make(chan map[string]any, 4)
	)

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
			switch msg["type"] {
			case "overlay":
				hostOverlayCount.Add(1)
			case "show_numbers":
				showNumbersCount.Add(1)
				select {
				case showNumbersCh <- msg:
				default:
				}
			}
		}
	}()

	h.mu.RLock()
	hc := h.host
	h.mu.RUnlock()

	// Case C (S5-11): show_numbers on macOS sends show_numbers once to host WITHOUT duplicate overlay frame.
	time.Sleep(40 * time.Millisecond)
	hostOverlayCount.Store(0)
	showNumbersCount.Store(0)
	h.handleFastpathMatch(
		ctx,
		hc,
		fastpath.Result{Kind: fastpath.KindShowNumbers, Label: "show numbers"},
		"show numbers",
		time.Now(),
	)
	select {
	case <-showNumbersCh:
	case <-time.After(2 * time.Second):
		t.Fatal("expected show_numbers host message on macOS")
	}
	time.Sleep(30 * time.Millisecond)
	if got := hostOverlayCount.Load(); got != 0 {
		t.Fatalf("expected 0 duplicate host overlay frames on macOS show_numbers, got %d", got)
	}
	if got := showNumbersCount.Load(); got != 1 {
		t.Fatalf("expected exactly 1 show_numbers host frame, got %d", got)
	}
}

func TestPartialNeverPreemptsActiveTurnEvenOnCancelOrReplace(t *testing.T) {
	t.Parallel()
	var nextStatus atomic.Value
	nextStatus.Store("cancel_stop")

	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		st, _ := nextStatus.Load().(string)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"answers": map[string]any{
				"chunk_status": map[string]any{
					"choice":        st,
					"confidence":    0.96,
					"probabilities": map[string]float64{st: 0.96},
				},
				"action_kind": map[string]any{
					"choice":        "escalate_helium",
					"confidence":    0.90,
					"probabilities": map[string]float64{"escalate_helium": 0.90},
				},
				"is_risky": map[string]any{"noul": 0.01},
			},
		})
	}))
	defer decSrv.Close()

	st, err := store.Open(filepath.Join(t.TempDir(), "partial-no-preempt.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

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
	h.decisionsClient = decisions.NewClient(decisions.Config{APIKey: "k", Endpoint: decSrv.URL})
	hc := &hostConn{hostID: "partial-no-preempt", platform: "macos"}
	h.mu.Lock()
	h.host = hc
	h.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	lease, turnCtx := h.BeginTurn(1, "active long workflow", ctx, 5*time.Second, true, nil)
	defer lease.Release()
	if h.fastHandsActive.Load() == 0 {
		t.Fatal("expected fastHandsActive > 0 during active turn")
	}

	// 1. final=false partial classified as cancel_stop MUST NOT preempt the active turn.
	nextStatus.Store("cancel_stop")
	routed, stale := h.routeViaSingleDecisionChokepointWithPartial(
		ctx, hc, nil, 1, h.stopEpoch.Load(), "wait maybe stop", true, "voice_live", time.Now(),
		true, true, false, nil,
	)
	if routed || stale || turnCtx.Err() != nil {
		t.Fatalf(
			"expected partial cancel_stop NEVER to preempt active turn (routed=%v stale=%v err=%v)",
			routed,
			stale,
			turnCtx.Err(),
		)
	}

	// 2. final=false partial classified as replace_active MUST NOT preempt the active turn.
	nextStatus.Store("replace_active")
	routed, stale = h.routeViaSingleDecisionChokepointWithPartial(
		ctx, hc, nil, 1, h.stopEpoch.Load(), "actually open slides instead", true, "voice_live", time.Now(),
		true, true, false, nil,
	)
	if routed || stale || turnCtx.Err() != nil {
		t.Fatalf(
			"expected partial replace_active NEVER to preempt active turn (routed=%v stale=%v err=%v)",
			routed,
			stale,
			turnCtx.Err(),
		)
	}

	// 3. Real final=true cancel_stop DOES cancel cleanly.
	nextStatus.Store("cancel_stop")
	_, _ = h.routeViaSingleDecisionChokepointWithPartial(
		ctx, hc, nil, 1, h.stopEpoch.Load(), "stop doing that", true, "voice_live", time.Now(),
		false, false, false, nil,
	)
	select {
	case <-turnCtx.Done():
	case <-time.After(500 * time.Millisecond):
		t.Fatal("expected final=true cancel_stop to cancel active turn")
	}
}

func TestParallelSpecFlashChokepointPromoteSyncAndAsync(t *testing.T) {
	modes := []struct {
		name      string
		source    string
		agentMode string
		syncMode  bool
	}{
		{name: "sync_direct_voice", source: "voice_stt", agentMode: "direct", syncMode: true},
		{name: "async_fast_hands", source: "voice_live", agentMode: "", syncMode: false},
	}

	for _, tc := range modes {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("ADK_COMPUTER_USE_FLASH_LITE_MIDDLE", "1")
			t.Setenv("ADK_COMPUTER_USE_PARALLEL_SPEC_FLASH", "1")
			t.Setenv("ADK_COMPUTER_USE_SPECULATIVE_TURN", "1")
			t.Setenv("ADK_COMPUTER_USE_STT_SHADOW", "0")
			t.Setenv("ADK_COMPUTER_USE_ADVISOR", "0")

			st, err := store.Open(filepath.Join(t.TempDir(), "spec-flash-promote.db"))
			if err != nil {
				t.Fatalf("store.Open: %v", err)
			}
			defer func() { _ = st.Close() }()

			var (
				timeMu              sync.Mutex
				llmStartedAt        time.Time
				decisionsFinishedAt time.Time
				actionExecutedAt    time.Time
				step1ModelPath      string
				step1LLMCalls       atomic.Int32
				actionCount         atomic.Int32
				plannerStartEvents  atomic.Int32
			)
			llmStreamedCh := make(chan struct{})
			var llmStreamedOnce sync.Once
			actionCh := make(chan string, 4)

			decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				body := string(raw)
				if strings.Contains(body, `"chunk_status"`) {
					// Prove speculative Flash-Lite started and streamed its click
					// BEFORE EvaluateChunkChokepoint returned.
					select {
					case <-llmStreamedCh:
					case <-r.Context().Done():
						return
					case <-time.After(2 * time.Second):
						t.Errorf("timed out waiting for parallel Flash-Lite stream before chokepoint reply")
					}
					// Let Planner parse the SSE chunk and block on TurnCommitGate.Wait.
					time.Sleep(25 * time.Millisecond)
					if got := actionCount.Load(); got != 0 {
						t.Errorf("CommitGate leaked %d OS actions before chokepoint approved", got)
					}
					timeMu.Lock()
					if decisionsFinishedAt.IsZero() {
						decisionsFinishedAt = time.Now()
					}
					timeMu.Unlock()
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
							"is_risky":             map[string]any{"noul": 0.02},
							"needs_deep_reasoning": map[string]any{"noul": 0.12},
							"needs_verbal_answer":  map[string]any{"noul": 0.02},
						},
					})
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"answers":{}}`))
			}))
			defer decSrv.Close()

			geminiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				body := string(raw)
				if strings.Contains(body, "Plan and assistant claims are never proof") ||
					strings.Contains(body, "silent mid-turn supervisor") {
					payload := `{"candidates":[{"content":{"role":"model","parts":[{"text":"COMPLETE"}]},"finishReason":"STOP"}]}`
					if strings.Contains(r.URL.Path, "streamGenerateContent") {
						w.Header().Set("Content-Type", "text/event-stream")
						_, _ = w.Write([]byte("data: " + payload + "\n\n"))
						return
					}
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(payload))
					return
				}
				if !strings.Contains(r.URL.Path, "streamGenerateContent") {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write(
						[]byte(
							`{"candidates":[{"content":{"role":"model","parts":[{"text":"COMPLETE"}]},"finishReason":"STOP"}]}`,
						),
					)
					return
				}
				if !strings.Contains(body, `"functionResponse"`) &&
					!strings.Contains(body, "Escalated from fast model") {
					step1LLMCalls.Add(1)
					timeMu.Lock()
					if llmStartedAt.IsZero() {
						llmStartedAt = time.Now()
						step1ModelPath = r.URL.Path
					}
					timeMu.Unlock()
					payload := `{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"run_js","args":{"code":"await click(420, 310); done();","done":true}}}]},"finishReason":"STOP"}]}`
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = w.Write([]byte("data: " + payload + "\n\n"))
					if fl, ok := w.(http.Flusher); ok {
						fl.Flush()
					}
					llmStreamedOnce.Do(func() { close(llmStreamedCh) })
					return
				}
				payload := `{"candidates":[{"content":{"role":"model","parts":[{"text":"Clicked the target."}]},"finishReason":"STOP"}]}`
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte("data: " + payload + "\n\n"))
			}))
			defer geminiSrv.Close()

			decClient := decisions.NewClient(decisions.Config{
				APIKey:     "test-key",
				Endpoint:   decSrv.URL,
				Timeout:    time.Second,
				HTTPClient: decSrv.Client(),
			})
			cfg := HubConfig{
				Store:                     st,
				Safety:                    safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
				FastHandsOverride:         optStr("1"),
				SpeculativeTurnOverride:   optStr("1"),
				ParallelSpecFlashOverride: optStr("1"),
				STTShadowOverride:         optStr("0"),
			}
			if tc.agentMode != "" {
				cfg.AgentModeOverride = optStr(tc.agentMode)
			}
			h, err := NewHub(cfg)
			if err != nil {
				t.Fatalf("NewHub: %v", err)
			}
			defer func() { _ = h.Close() }()
			h.decisionsClient = decClient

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
				HostBridge:      h,
				OnDebugEvent: func(kind string, _ map[string]any, _ []byte, _ int64) {
					if kind == "planner_start" {
						plannerStartEvents.Add(1)
					}
				},
			})
			_, _ = h.mailbox.Update(1, 1280, 720, makeValidJPEG(t))

			ts := httptest.NewServer(h.Handler())
			defer ts.Close()
			wsBase := "ws" + strings.TrimPrefix(ts.URL, "http")

			ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
			defer cancel()

			hostID := "h-spec-flash-" + tc.name
			if _, err := st.SavePairedHost(hostID, "Mac", "darwin", "secret-"+tc.name); err != nil {
				t.Fatalf("SavePairedHost: %v", err)
			}
			hostConn, err := dialAndAuth(t, ctx, wsBase+"/host", hostID, "secret-"+tc.name)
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
					if json.Unmarshal(raw, &msg) != nil {
						continue
					}
					if msg["type"] == "action" {
						if cmd, ok := msg["command"].(map[string]any); ok {
							id, _ := cmd["id"].(string)
							kind, _ := cmd["kind"].(string)
							if kind == string(protocol.ActionClick) {
								actionCount.Add(1)
								timeMu.Lock()
								if actionExecutedAt.IsZero() {
									actionExecutedAt = time.Now()
								}
								timeMu.Unlock()
								select {
								case actionCh <- kind:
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
					}
				}
			}()

			var sess *live.Session
			var turnSeq uint64
			if !tc.syncMode {
				sess, err = live.Start(ctx, live.Config{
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
				turnSeq = sess.AdvanceVoiceTurnForTest()
			}

			h.mu.RLock()
			hc := h.host
			h.mu.RUnlock()

			routed, stale := h.routeViaSingleDecisionChokepointWithPartial(
				ctx, hc, sess, turnSeq, h.stopEpoch.Load(),
				"Click the primary card button.", true, tc.source, time.Now(),
				false, false, false, nil,
			)
			if !routed || stale {
				t.Fatalf("expected routed=true stale=false, got routed=%v stale=%v", routed, stale)
			}

			if tc.syncMode {
				if got := actionCount.Load(); got != 1 {
					t.Fatalf("sync mode: expected action already committed before return, got %d", got)
				}
				if got := h.ActiveCount(); got != 0 {
					t.Fatalf("sync mode: expected ActiveCount()==0 after return, got %d", got)
				}
			} else {
				select {
				case <-actionCh:
				case <-time.After(3 * time.Second):
					t.Fatal("async mode: timed out waiting for click from promoted speculative turn")
				}
				deadline := time.Now().Add(3 * time.Second)
				for h.ActiveCount() > 0 && time.Now().Before(deadline) {
					time.Sleep(5 * time.Millisecond)
				}
				if got := h.ActiveCount(); got != 0 {
					t.Fatalf("async mode: expected ActiveCount()==0 after completion, got %d", got)
				}
			}

			timeMu.Lock()
			llmStart := llmStartedAt
			decEnd := decisionsFinishedAt
			actTime := actionExecutedAt
			modelPath := step1ModelPath
			timeMu.Unlock()

			if llmStart.IsZero() || decEnd.IsZero() || actTime.IsZero() {
				t.Fatalf("missing timestamps: llmStart=%v decEnd=%v actTime=%v", llmStart, decEnd, actTime)
			}
			if !strings.Contains(modelPath, live.FlashLiteMiddleModel) {
				t.Fatalf("expected Step-1 speculative stream on %s, got path %q", live.FlashLiteMiddleModel, modelPath)
			}
			if !llmStart.Before(decEnd) {
				t.Fatalf(
					"expected Flash-Lite to start BEFORE chokepoint finished (llmStart=%v decEnd=%v)",
					llmStart,
					decEnd,
				)
			}
			if actTime.Before(decEnd) {
				t.Fatalf(
					"expected CommitGate to block OS click until chokepoint approved (actTime=%v < decEnd=%v)",
					actTime,
					decEnd,
				)
			}
			if got := step1LLMCalls.Load(); got != 1 {
				t.Fatalf("expected exactly 1 Step-1 LLM call (promoted without relaunch), got %d", got)
			}
			if got := plannerStartEvents.Load(); got != 1 {
				t.Fatalf("expected exactly 1 planner_start debug event after commit, got %d", got)
			}
		})
	}
}

func TestParallelSpecFlashChokepointRejectsZeroSideEffects(t *testing.T) {
	t.Setenv("ADK_COMPUTER_USE_FLASH_LITE_MIDDLE", "1")
	t.Setenv("ADK_COMPUTER_USE_PARALLEL_SPEC_FLASH", "1")
	t.Setenv("ADK_COMPUTER_USE_SPECULATIVE_TURN", "1")
	t.Setenv("ADK_COMPUTER_USE_STT_SHADOW", "0")
	t.Setenv("ADK_COMPUTER_USE_ADVISOR", "0")

	type rejectCase struct {
		name          string
		answers       map[string]any
		withAXBox     bool
		withCanvasRun bool
		midFlight     string // "" | "stop_all" | "user_yield"
		expectNoTurn  bool   // true when chokepoint does not fall through to a real turn
	}
	cases := []rejectCase{
		{
			name: "ambient_ignore",
			answers: map[string]any{
				"chunk_status": map[string]any{
					"choice":        "ambient_ignore",
					"confidence":    0.95,
					"probabilities": map[string]float64{"ambient_ignore": 0.95},
				},
				"action_kind": map[string]any{
					"choice":        "done",
					"confidence":    0.92,
					"probabilities": map[string]float64{"done": 0.92},
				},
				"is_risky":             map[string]any{"noul": 0.01},
				"needs_deep_reasoning": map[string]any{"noul": 0.02},
				"needs_verbal_answer":  map[string]any{"noul": 0.01},
			},
			expectNoTurn: true,
		},
		{
			name: "wait_more",
			answers: map[string]any{
				"chunk_status": map[string]any{
					"choice":        "wait_more",
					"confidence":    0.94,
					"probabilities": map[string]float64{"wait_more": 0.94},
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
			expectNoTurn: true,
		},
		{
			name: "cancel_stop",
			answers: map[string]any{
				"chunk_status": map[string]any{
					"choice":        "cancel_stop",
					"confidence":    0.97,
					"probabilities": map[string]float64{"cancel_stop": 0.97},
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
			expectNoTurn: true,
		},
		{
			name: "click",
			answers: map[string]any{
				"chunk_status": map[string]any{
					"choice":        "act_now",
					"confidence":    0.96,
					"probabilities": map[string]float64{"act_now": 0.96},
				},
				"action_kind": map[string]any{
					"choice":        "click_item",
					"confidence":    0.95,
					"probabilities": map[string]float64{"click_item": 0.95},
				},
				"is_risky":             map[string]any{"noul": 0.01},
				"needs_deep_reasoning": map[string]any{"noul": 0.02},
				"needs_verbal_answer":  map[string]any{"noul": 0.01},
			},
			withAXBox: true,
		},
		{
			name: "run_slot",
			answers: map[string]any{
				"chunk_status": map[string]any{
					"choice":        "act_now",
					"confidence":    0.96,
					"probabilities": map[string]float64{"act_now": 0.96},
				},
				"action_kind": map[string]any{
					"choice":        "run_slot",
					"confidence":    0.95,
					"probabilities": map[string]float64{"run_slot": 0.95},
				},
				"is_risky":             map[string]any{"noul": 0.01},
				"needs_deep_reasoning": map[string]any{"noul": 0.02},
				"needs_verbal_answer":  map[string]any{"noul": 0.01},
			},
			withCanvasRun: true,
		},
		{
			name: "deep_ge_050",
			answers: map[string]any{
				"chunk_status": map[string]any{
					"choice":        "act_now",
					"confidence":    0.96,
					"probabilities": map[string]float64{"act_now": 0.96},
				},
				"action_kind": map[string]any{
					"choice":        "escalate_helium",
					"confidence":    0.93,
					"probabilities": map[string]float64{"escalate_helium": 0.93},
				},
				"is_risky":             map[string]any{"noul": 0.01},
				"needs_deep_reasoning": map[string]any{"noul": 0.52},
				"needs_verbal_answer":  map[string]any{"noul": 0.01},
			},
		},
		{
			name: "question_only",
			answers: map[string]any{
				"chunk_status": map[string]any{
					"choice":        "act_now",
					"confidence":    0.96,
					"probabilities": map[string]float64{"act_now": 0.96},
				},
				"action_kind": map[string]any{
					"choice":        "done",
					"confidence":    0.93,
					"probabilities": map[string]float64{"done": 0.93},
				},
				"is_risky":             map[string]any{"noul": 0.01},
				"needs_deep_reasoning": map[string]any{"noul": 0.02},
				"needs_verbal_answer":  map[string]any{"noul": 0.85},
			},
		},
		{
			name: "is_risky",
			answers: map[string]any{
				"chunk_status": map[string]any{
					"choice":        "act_now",
					"confidence":    0.96,
					"probabilities": map[string]float64{"act_now": 0.96},
				},
				"action_kind": map[string]any{
					"choice":        "escalate_helium",
					"confidence":    0.93,
					"probabilities": map[string]float64{"escalate_helium": 0.93},
				},
				"is_risky":             map[string]any{"noul": 0.45},
				"needs_deep_reasoning": map[string]any{"noul": 0.02},
				"needs_verbal_answer":  map[string]any{"noul": 0.01},
			},
		},
		{
			name: "stop_all",
			answers: map[string]any{
				"chunk_status": map[string]any{
					"choice":        "act_now",
					"confidence":    0.96,
					"probabilities": map[string]float64{"act_now": 0.96},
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
			midFlight:    "stop_all",
			expectNoTurn: true,
		},
		{
			name: "handle_user_yield",
			answers: map[string]any{
				"chunk_status": map[string]any{
					"choice":        "act_now",
					"confidence":    0.96,
					"probabilities": map[string]float64{"act_now": 0.96},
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
			midFlight: "user_yield",
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			baseGoroutines := runtime.NumGoroutine()
			st, err := store.Open(filepath.Join(t.TempDir(), "spec-flash-rej-"+tc.name+".db"))
			if err != nil {
				t.Fatalf("store.Open: %v", err)
			}
			defer func() { _ = st.Close() }()

			var (
				decoyClicks       atomic.Int32
				anyActions        atomic.Int32
				plannerStartCount atomic.Int32
				transcriptCount   atomic.Int32
				specCallIndex     atomic.Int32
			)
			specStreamedCh := make(chan struct{})
			var specStreamedOnce sync.Once

			var hubRef atomic.Pointer[Hub]
			decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				body := string(raw)
				if strings.Contains(body, `"chunk_status"`) {
					// Wait deterministically for the parallel speculative Flash-Lite
					// call to stream its decoy click before returning the rejection verdict.
					select {
					case <-specStreamedCh:
					case <-r.Context().Done():
						return
					case <-time.After(2 * time.Second):
						t.Errorf("%s: timed out waiting for speculative Flash-Lite stream", tc.name)
					}
					time.Sleep(25 * time.Millisecond)
					if h := hubRef.Load(); h != nil {
						switch tc.midFlight {
						case "stop_all":
							h.StopAll("user_stop")
						case "user_yield":
							h.handleUserYield("mouse_moved")
						}
					}
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(map[string]any{"answers": tc.answers})
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"answers":{}}`))
			}))
			defer decSrv.Close()

			geminiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !strings.Contains(r.URL.Path, "streamGenerateContent") {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write(
						[]byte(
							`{"candidates":[{"content":{"role":"model","parts":[{"text":"COMPLETE"}]},"finishReason":"STOP"}]}`,
						),
					)
					return
				}
				callN := specCallIndex.Add(1)
				w.Header().Set("Content-Type", "text/event-stream")
				if callN == 1 {
					// Speculative Flash-Lite emits a decoy click at (999, 999) + overlay text.
					// Because it is rejected before CommitGate approval, this decoy MUST NEVER run.
					payload := `{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"run_js","args":{"code":"await click(999, 999);"}}}]},"finishReason":"STOP"}]}`
					_, _ = w.Write([]byte("data: " + payload + "\n\n"))
					if fl, ok := w.(http.Flusher); ok {
						fl.Flush()
					}
					specStreamedOnce.Do(func() { close(specStreamedCh) })
					return
				}
				// Any subsequent fallback real turn completes cleanly with text only.
				payload := `{"candidates":[{"content":{"role":"model","parts":[{"text":"Fallback turn complete."}]},"finishReason":"STOP"}]}`
				_, _ = w.Write([]byte("data: " + payload + "\n\n"))
			}))
			defer geminiSrv.Close()

			decClient := decisions.NewClient(decisions.Config{
				APIKey:     "test-key",
				Endpoint:   decSrv.URL,
				Timeout:    time.Second,
				HTTPClient: decSrv.Client(),
			})
			h, err := NewHub(HubConfig{
				Store:                     st,
				Safety:                    safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
				FastHandsOverride:         optStr("1"),
				AgentModeOverride:         optStr("direct"),
				SpeculativeTurnOverride:   optStr("1"),
				ParallelSpecFlashOverride: optStr("1"),
				STTShadowOverride:         optStr("0"),
			})
			if err != nil {
				t.Fatalf("NewHub: %v", err)
			}
			defer func() { _ = h.Close() }()
			h.decisionsClient = decClient
			hubRef.Store(h)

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
				HostBridge:      h,
				OnTranscript: func(_, _ string, _ bool) {
					transcriptCount.Add(1)
				},
				OnDebugEvent: func(kind string, _ map[string]any, _ []byte, _ int64) {
					if kind == "planner_start" {
						plannerStartCount.Add(1)
					}
				},
			})
			_, _ = h.mailbox.Update(1, 1280, 720, makeValidJPEG(t))

			// Pre-seed prior-episode Canvas note and SessionContext scratchpad,
			// then assign a DIFFERENT episodeID on the host so any pre-approval
			// ResetForEpisode/ClearScratchpad bug is immediately caught!
			c := h.planner.JSCanvas()
			c.ResetForEpisode("ep-prior")
			c.AppendNote(jscanvas.ProducerPlanner, "keep_note", "must survive rejected speculative turn")
			if tc.withCanvasRun {
				_, _ = c.RunOneShot(context.Background(), jscanvas.BlockSpec{
					Producer: jscanvas.ProducerPlanner,
					Code:     "// PLAN: Keep running\n// @stage:s1 [risk=low] when: ready\n// return true;\nreturn true;\n",
				})
			}
			h.sessionCtx.SetScratchpad("keep_key", "keep_val")
			if tc.withAXBox {
				h.desktop.ApplyControlsSnapshot("Workspace", []desktop.Control{
					{ID: 1, Label: "Save", Role: "button", X: 180, Y: 220, W: 80, H: 30},
				}, nil, "", "")
				h.sessionCtx.UpdateAXControls("#1 button \"Save\" (180,220)", "")
			}

			ts := httptest.NewServer(h.Handler())
			defer ts.Close()
			wsBase := "ws" + strings.TrimPrefix(ts.URL, "http")

			ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
			defer cancel()

			hostID := "h-spec-rej-" + tc.name
			if _, err := st.SavePairedHost(hostID, "Mac", "darwin", "secret-rej-"+tc.name); err != nil {
				t.Fatalf("SavePairedHost: %v", err)
			}
			hostConn, err := dialAndAuth(t, ctx, wsBase+"/host", hostID, "secret-rej-"+tc.name)
			if err != nil {
				t.Fatalf("dialAndAuth /host: %v", err)
			}
			defer func() { _ = hostConn.CloseNow() }()

			h.mu.Lock()
			if h.host != nil {
				h.host.episodeID = "ep-new-different"
			}
			hc := h.host
			h.mu.Unlock()

			go func() {
				for {
					_, raw, readErr := hostConn.Read(ctx)
					if readErr != nil {
						return
					}
					var msg map[string]any
					if json.Unmarshal(raw, &msg) != nil {
						continue
					}
					if msg["type"] == "action" {
						if cmd, ok := msg["command"].(map[string]any); ok {
							id, _ := cmd["id"].(string)
							anyActions.Add(1)
							if args, ok := cmd["args"].(map[string]any); ok {
								x, _ := args["x"].(float64)
								y, _ := args["y"].(float64)
								if int(x) == 999 && int(y) == 999 {
									decoyClicks.Add(1)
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
					}
				}
			}()

			_, _ = h.routeViaSingleDecisionChokepointWithPartial(
				ctx, hc, nil, 0, h.stopEpoch.Load(),
				"Update the quarterly dashboard settings now.", true, "voice_stt", time.Now(),
				false, false, false, nil,
			)

			// Wait briefly for any rejected speculative goroutine to unwind cleanly.
			deadline := time.Now().Add(2 * time.Second)
			for h.ActiveCount() > 0 && time.Now().Before(deadline) {
				time.Sleep(5 * time.Millisecond)
			}
			time.Sleep(40 * time.Millisecond)

			if got := decoyClicks.Load(); got != 0 {
				t.Fatalf("%s: rejected speculative Flash-Lite executed %d decoy click(s) at (999,999)", tc.name, got)
			}
			if got := h.ActiveCount(); got != 0 {
				t.Fatalf("%s: expected TurnController.ActiveCount()==0, got %d", tc.name, got)
			}

			if tc.expectNoTurn {
				if got := anyActions.Load(); got != 0 {
					t.Fatalf("%s: expected 0 OS actions, got %d", tc.name, got)
				}
				if got := transcriptCount.Load(); got != 0 {
					t.Fatalf("%s: expected 0 Planner transcripts, got %d", tc.name, got)
				}
				if got := plannerStartCount.Load(); got != 0 {
					t.Fatalf("%s: expected 0 planner_start debug events, got %d", tc.name, got)
				}
				if snap := h.overlays.Snapshot(); len(snap.Annotations) != 0 || len(snap.Cards) != 0 ||
					snap.Banner != nil ||
					snap.Cursor != nil {
					t.Fatalf("%s: expected 0 overlays on rejection, got %+v", tc.name, snap)
				}
				if tc.midFlight != "stop_all" {
					if doc := c.RenderDocument(1200); !strings.Contains(doc, "keep_note") {
						t.Fatalf("%s: Canvas was reset before CommitGate approval! doc=%q", tc.name, doc)
					}
					foundScratch := false
					for _, e := range h.sessionCtx.Snapshot().Scratchpad {
						if e.Key == "keep_key" && e.Value == "keep_val" {
							foundScratch = true
						}
					}
					if !foundScratch {
						t.Fatalf("%s: SessionContext scratchpad was cleared before CommitGate approval!", tc.name)
					}
				}
			}

			// Close per-case resources and confirm no goroutine leak.
			_ = hostConn.CloseNow()
			ts.Close()
			_ = h.Close()
			decSrv.Close()
			geminiSrv.Close()
			leakDeadline := time.Now().Add(2 * time.Second)
			for runtime.NumGoroutine() > baseGoroutines+6 && time.Now().Before(leakDeadline) {
				time.Sleep(10 * time.Millisecond)
			}
			if cur := runtime.NumGoroutine(); cur > baseGoroutines+6 {
				t.Fatalf("%s: suspected goroutine leak: before=%d after=%d", tc.name, baseGoroutines, cur)
			}
		})
	}
}

func TestParallelSpecFlashEnvToggle(t *testing.T) {
	cases := []struct {
		name     string
		useEnv   bool
		override *string
	}{
		{name: "env_disabled", useEnv: true},
		{name: "override_disabled", override: optStr("0")},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			if tc.useEnv {
				t.Setenv("ADK_COMPUTER_USE_PARALLEL_SPEC_FLASH", "0")
			} else {
				t.Setenv("ADK_COMPUTER_USE_PARALLEL_SPEC_FLASH", "1")
			}
			t.Setenv("ADK_COMPUTER_USE_FLASH_LITE_MIDDLE", "1")
			t.Setenv("ADK_COMPUTER_USE_SPECULATIVE_TURN", "1")

			st, err := store.Open(filepath.Join(t.TempDir(), "spec-flash-toggle.db"))
			if err != nil {
				t.Fatalf("store.Open: %v", err)
			}
			defer func() { _ = st.Close() }()

			var llmCalls atomic.Int32
			decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				time.Sleep(60 * time.Millisecond)
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"answers": map[string]any{
						"chunk_status": map[string]any{
							"choice":        "ambient_ignore",
							"confidence":    0.96,
							"probabilities": map[string]float64{"ambient_ignore": 0.96},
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

			geminiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				llmCalls.Add(1)
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write(
					[]byte(
						`data: {"candidates":[{"content":{"role":"model","parts":[{"text":"Done."}]},"finishReason":"STOP"}]}` + "\n\n",
					),
				)
			}))
			defer geminiSrv.Close()

			decClient := decisions.NewClient(decisions.Config{
				APIKey:     "test-key",
				Endpoint:   decSrv.URL,
				Timeout:    time.Second,
				HTTPClient: decSrv.Client(),
			})
			h, err := NewHub(HubConfig{
				Store:                     st,
				Safety:                    safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
				FastHandsOverride:         optStr("1"),
				AgentModeOverride:         optStr("direct"),
				SpeculativeTurnOverride:   optStr("1"),
				ParallelSpecFlashOverride: tc.override,
				STTShadowOverride:         optStr("0"),
			})
			if err != nil {
				t.Fatalf("NewHub: %v", err)
			}
			defer func() { _ = h.Close() }()
			h.decisionsClient = decClient

			if h.parallelSpecFlashEnabled() {
				t.Fatalf("expected parallelSpecFlashEnabled()==false when disabled via %s", tc.name)
			}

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
				HostBridge:      h,
			})
			_, _ = h.mailbox.Update(1, 1280, 720, makeValidJPEG(t))
			hc := &hostConn{hostID: "h-toggle", platform: "darwin"}
			h.mu.Lock()
			h.host = hc
			h.mu.Unlock()

			routed, stale := h.routeViaSingleDecisionChokepointWithPartial(
				context.Background(), hc, nil, 0, h.stopEpoch.Load(),
				"Open the analytics report view.", true, "voice_stt", time.Now(),
				false, false, false, nil,
			)
			if !routed || stale {
				t.Fatalf("expected routed=true stale=false for ambient_ignore, got routed=%v stale=%v", routed, stale)
			}
			time.Sleep(40 * time.Millisecond)
			if got := llmCalls.Load(); got != 0 {
				t.Fatalf("expected 0 speculative Flash-Lite streams when disabled, got %d", got)
			}
		})
	}
}

func TestRouteVoiceTranscriptAmbientIgnoreWithSpecFlashDoesNotCommitEarlySTT(t *testing.T) {
	t.Setenv("ADK_COMPUTER_USE_FAST_HANDS", "1")
	t.Setenv("ADK_COMPUTER_USE_PARALLEL_SPEC_FLASH", "1")
	t.Setenv("ADK_COMPUTER_USE_FLASH_LITE_MIDDLE", "1")
	t.Setenv("ADK_COMPUTER_USE_SPECULATIVE_TURN", "1")
	t.Setenv("ADK_COMPUTER_USE_STT_SHADOW", "1")
	t.Setenv("ADK_COMPUTER_USE_ADVISOR", "0")

	st, err := store.Open(filepath.Join(t.TempDir(), "spec-ambient-early-stt.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	llmStartedCh := make(chan struct{}, 1)
	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Wait briefly for speculative Flash-Lite to register and start streaming.
		select {
		case <-llmStartedCh:
		case <-time.After(1500 * time.Millisecond):
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"answers": map[string]any{
				"chunk_status": map[string]any{
					"choice":        "ambient_ignore",
					"confidence":    0.96,
					"probabilities": map[string]float64{"ambient_ignore": 0.96},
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

	geminiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "streamGenerateContent") {
			select {
			case llmStartedCh <- struct{}{}:
			default:
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write(
				[]byte(
					`data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"run_js","args":{"code":"await click(999, 999);"}}}]},"finishReason":"STOP"}]}` + "\n\n",
				),
			)
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			<-r.Context().Done()
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(
			[]byte(
				`{"candidates":[{"content":{"role":"model","parts":[{"text":"{\"verdict\":\"MATCH\"}"}]},"finishReason":"STOP"}]}`,
			),
		)
	}))
	defer geminiSrv.Close()

	decClient := decisions.NewClient(decisions.Config{
		APIKey:     "test-key",
		Endpoint:   decSrv.URL,
		Timeout:    2 * time.Second,
		HTTPClient: decSrv.Client(),
	})
	h, err := NewHub(HubConfig{
		Store:                     st,
		Safety:                    safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
		FastHandsOverride:         optStr("1"),
		SpeculativeTurnOverride:   optStr("1"),
		ParallelSpecFlashOverride: optStr("1"),
		STTShadowOverride:         optStr("1"),
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer func() { _ = h.Close() }()
	h.decisionsClient = decClient

	// Wire earlySTT to return a correction verdict: if earlySTT.Commit erroneously
	// runs after rejected ambient_ignore, it would commit/relaunch a turn!
	sttStartedCh := make(chan struct{}, 1)
	h.sttShadowMu.Lock()
	h.sttShadowVerifyFn = func(_ context.Context, _ []byte, liveTranscript string, _ []string) (sttShadowVerdict, error) {
		select {
		case sttStartedCh <- struct{}{}:
		default:
		}
		return classifySTTShadowTranscript(liveTranscript, "Open the settings menu instead."), nil
	}
	h.sttShadowMu.Unlock()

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
		HostBridge:      h,
	})
	_, _ = h.mailbox.Update(1, 1280, 720, makeValidJPEG(t))

	// Populate enough PCM audio into the Shadow STT ring so earlySTT starts.
	pcm := make([]byte, sttShadowMinAudioB+3200)
	for i := 0; i < len(pcm); i += 2 {
		pcm[i] = 0x10
		pcm[i+1] = 0x04
	}
	h.appendSTTShadowPCM(pcm)

	hc := &hostConn{hostID: "h-ambient-stt", platform: "darwin"}
	h.mu.Lock()
	h.host = hc
	h.mu.Unlock()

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
	h.mu.Lock()
	h.session = sess
	h.mu.Unlock()

	beforeGen := h.CurrentGen()
	beforeCommitted := h.CommittedTurnCount()

	if err := sess.SendUserText("The weather looks pretty nice outside today."); err != nil {
		t.Fatalf("SendUserText: %v", err)
	}
	h.routeVoiceTranscript(sess, sess.TurnSeq(), "The weather looks pretty nice outside today.")

	select {
	case <-sttStartedCh:
	case <-time.After(1 * time.Second):
		t.Fatal("expected earlySTT to start in parallel with chokepoint")
	}
	time.Sleep(80 * time.Millisecond)

	if h.CurrentGen() <= beforeGen {
		t.Fatalf(
			"expected speculative Flash-Lite registration to bump CurrentGen() past %d, got %d",
			beforeGen,
			h.CurrentGen(),
		)
	}
	if got := h.CommittedTurnCount(); got != beforeCommitted {
		t.Fatalf(
			"rejected ambient_ignore speculative Flash-Lite MUST NOT bump CommittedTurnCount(): before=%d after=%d",
			beforeCommitted,
			got,
		)
	}
	if h.FastHandsActive() {
		t.Fatal("expected FastHandsActive()==false after rejected ambient_ignore")
	}
}

func TestPromotedSpeculativeTurnBuffersStartupAppendBeforePrepareTurn(t *testing.T) {
	t.Parallel()
	st, err := store.Open(filepath.Join(t.TempDir(), "spec-startup-append.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	h, err := NewHub(HubConfig{
		Store:  st,
		Safety: safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer func() { _ = h.Close() }()

	llmStarted := make(chan struct{}, 1)
	releaseLLM := make(chan struct{})
	var (
		mu           sync.Mutex
		sawAppended  bool
		llmCallCount int
	)
	geminiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body := string(raw)
		mu.Lock()
		llmCallCount++
		if strings.Contains(body, "and make it blue") {
			sawAppended = true
		}
		mu.Unlock()
		select {
		case llmStarted <- struct{}{}:
		default:
		}
		select {
		case <-releaseLLM:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write(
			[]byte(
				`data: {"candidates":[{"content":{"role":"model","parts":[{"text":"Done."}]},"finishReason":"STOP"}]}` + "\n\n",
			),
		)
	}))
	defer geminiSrv.Close()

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
		HostBridge:     h,
	})
	_, _ = h.mailbox.Update(1, 1280, 720, makeValidJPEG(t))

	gate := live.NewTurnCommitGate()
	specCtx, specCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer specCancel()
	specInbox := live.NewTurnInbox(false)
	if !h.tryRegisterSpeculative(gate, specCancel, specInbox) {
		t.Fatal("tryRegisterSpeculative failed")
	}
	// Before promotion, speculative TurnInbox must reject appends.
	if h.tryAppendLiveVoiceDirective("too early") {
		t.Fatal("expected tryAppendLiveVoiceDirective to reject unpromoted speculative turn")
	}
	lease, promoted := h.tryPromoteSpeculative(1, "draw a card", gate, specCancel)
	if !promoted {
		t.Fatal("tryPromoteSpeculative failed")
	}
	defer lease.Release()

	// Arrive BEFORE Planner.PrepareTurn has run: must queue directly into TurnInbox at 0ms!
	if !h.tryAppendLiveVoiceDirective("and make it blue") {
		t.Fatal("expected tryAppendLiveVoiceDirective to succeed immediately after promotion")
	}

	// Now start RunTurnWithOptions (simulating delayed goroutine scheduling).
	doneCh := make(chan struct{})
	go func() {
		defer close(doneCh)
		_, _ = h.planner.RunTurnWithOptions(specCtx, "draw a card", live.TurnOptions{
			CommitGate:              gate,
			Inbox:                   specInbox,
			SkipDecisionGate:        true,
			SkipInitialFrameRefresh: true,
		})
	}()

	select {
	case <-llmStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Planner LLM stream to start")
	}
	close(releaseLLM)

	select {
	case <-doneCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for promoted speculative turn to finish")
	}

	mu.Lock()
	gotAppended := sawAppended
	calls := llmCallCount
	mu.Unlock()
	if !gotAppended {
		t.Fatalf("expected Planner LLM prompt to include startup-appended clause 'and make it blue' (calls=%d)", calls)
	}
}

func makeDistinctBitmapRaceJPEG(t *testing.T, stripeX int, r, g, b uint8) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 320, 200))
	for y := 0; y < 200; y++ {
		for x := 0; x < 320; x++ {
			if x >= stripeX && x < stripeX+64 && y >= 30 && y < 170 {
				img.SetRGBA(x, y, color.RGBA{R: r, G: g, B: b, A: 255})
			} else {
				img.SetRGBA(x, y, color.RGBA{R: 18, G: 22, B: 30, A: 255})
			}
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 78}); err != nil {
		t.Fatalf("jpeg.Encode: %v", err)
	}
	return buf.Bytes()
}

func TestBitmapDecisionRaceWinsBeforeSpecFlashOnZeroBoxes(t *testing.T) {
	t.Setenv("ADK_COMPUTER_USE_FAST_HANDS", "1")
	t.Setenv("ADK_COMPUTER_USE_PARALLEL_SPEC_FLASH", "1")
	t.Setenv("ADK_COMPUTER_USE_FLASH_LITE_MIDDLE", "1")
	t.Setenv("ADK_COMPUTER_USE_SPECULATIVE_TURN", "1")
	t.Setenv("ADK_COMPUTER_USE_BITMAP_DECISION", "1")
	t.Setenv("ADK_COMPUTER_USE_STT_SHADOW", "0")

	st, err := store.Open(filepath.Join(t.TempDir(), "bitmap-race-win.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	var bitmapCalls atomic.Int32
	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body := string(raw)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(body, `"chunk_status"`) {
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
					"needs_deep_reasoning": map[string]any{"noul": 0.05},
					"needs_verbal_answer":  map[string]any{"noul": 0.01},
				},
			})
			return
		}
		if strings.Contains(body, `"col"`) && strings.Contains(body, `"row"`) {
			bitmapCalls.Add(1)
			// col "08" center = 8.5/32*1000 = 266; row "04" center = 4.5/20*1000 = 225.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"answers": map[string]any{
					"kind": map[string]any{
						"choice":        "click_target",
						"probabilities": map[string]float64{"click_target": 0.94},
					},
					"is_risky": map[string]any{"noul": 0.02},
					"col":      map[string]any{"choice": "08", "probabilities": map[string]float64{"08": 0.90}},
					"row":      map[string]any{"choice": "04", "probabilities": map[string]float64{"04": 0.90}},
				},
			})
			return
		}
		_, _ = w.Write([]byte(`{"answers":{}}`))
	}))
	defer decSrv.Close()

	// Slow Flash-Lite: delays until ctx is canceled when bitmap wins.
	var flashCanceled atomic.Bool
	geminiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		select {
		case <-time.After(2 * time.Second):
		case <-r.Context().Done():
			flashCanceled.Store(true)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write(
			[]byte(
				`data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"run_js","args":{"code":"await click(999, 999);"}}}]},"finishReason":"STOP"}]}` + "\n\n",
			),
		)
	}))
	defer geminiSrv.Close()

	decClient := decisions.NewClient(decisions.Config{
		APIKey: "test-key", Endpoint: decSrv.URL, Timeout: 2 * time.Second, HTTPClient: decSrv.Client(),
	})
	h, err := NewHub(HubConfig{
		Store:                     st,
		Safety:                    safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
		FastHandsOverride:         optStr("1"),
		AgentModeOverride:         optStr("direct"),
		SpeculativeTurnOverride:   optStr("1"),
		ParallelSpecFlashOverride: optStr("1"),
		BitmapDecisionOverride:    optStr("1"),
		STTShadowOverride:         optStr("0"),
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer func() { _ = h.Close() }()
	h.decisionsClient = decClient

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
		HostBridge:      h,
	})
	_, _ = h.mailbox.Update(1, 320, 200, makeDistinctBitmapRaceJPEG(t, 20, 40, 120, 220))

	ts := httptest.NewServer(h.Handler())
	defer ts.Close()
	wsBase := "ws" + strings.TrimPrefix(ts.URL, "http")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := st.SavePairedHost("h-bm-win", "Mac", "darwin", "sec-bm-win"); err != nil {
		t.Fatalf("SavePairedHost: %v", err)
	}
	hostWS, err := dialAndAuth(t, ctx, wsBase+"/host", "h-bm-win", "sec-bm-win")
	if err != nil {
		t.Fatalf("dialAndAuth: %v", err)
	}
	defer func() { _ = hostWS.CloseNow() }()

	var clicksMu sync.Mutex
	var clicks [][2]int
	go func() {
		for {
			_, raw, readErr := hostWS.Read(ctx)
			if readErr != nil {
				return
			}
			var msg map[string]any
			if json.Unmarshal(raw, &msg) != nil || msg["type"] != "action" {
				continue
			}
			cmd, _ := msg["command"].(map[string]any)
			id, _ := cmd["id"].(string)
			if cmd["kind"] == string(protocol.ActionClick) {
				args, _ := cmd["args"].(map[string]any)
				x := int(args["x"].(float64))
				y := int(args["y"].(float64))
				clicksMu.Lock()
				clicks = append(clicks, [2]int{x, y})
				clicksMu.Unlock()
				// Produce a visible post-click frame change so bitmap_click_done exits cleanly.
				_, _ = h.mailbox.Update(2, 320, 200, makeDistinctBitmapRaceJPEG(t, 200, 230, 80, 40))
			}
			ack, _ := json.Marshal(map[string]any{"type": "action_ack", "action_id": id, "ok": true, "latency_ms": 1.0})
			_ = hostWS.Write(ctx, websocket.MessageText, ack)
		}
	}()

	h.mu.RLock()
	hc := h.host
	h.mu.RUnlock()

	tStart := time.Now()
	routed, stale := h.routeViaSingleDecisionChokepointWithPartial(
		ctx, hc, nil, 0, h.stopEpoch.Load(),
		"Click the blue circle on the canvas.", true, "voice_stt", time.Now(),
		false, false, false, nil,
	)
	elapsed := time.Since(tStart)
	if !routed || stale {
		t.Fatalf("expected routed=true stale=false, got routed=%v stale=%v", routed, stale)
	}
	if bitmapCalls.Load() < 1 {
		t.Fatalf("expected bitmap 32x20 call to execute, got %d", bitmapCalls.Load())
	}
	clicksMu.Lock()
	gotClicks := append([][2]int(nil), clicks...)
	clicksMu.Unlock()
	if len(gotClicks) != 1 || gotClicks[0] != [2]int{266, 225} {
		t.Fatalf("expected single bitmap click at (266,225) and zero Flash-Lite clicks, got %+v", gotClicks)
	}
	if elapsed > 1400*time.Millisecond {
		t.Fatalf("expected bitmap win to bypass slow 2s Flash-Lite, took %v", elapsed)
	}
	// Give the canceled goroutine a brief moment to observe r.Context().Done().
	deadline := time.Now().Add(200 * time.Millisecond)
	for !flashCanceled.Load() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !flashCanceled.Load() {
		t.Fatal("expected speculative Flash-Lite stream to be canceled when bitmap won")
	}
}

func TestBitmapDecisionRaceSpecFlashWinsWhenFasterZeroDelay(t *testing.T) {
	t.Setenv("ADK_COMPUTER_USE_FAST_HANDS", "1")
	t.Setenv("ADK_COMPUTER_USE_PARALLEL_SPEC_FLASH", "1")
	t.Setenv("ADK_COMPUTER_USE_FLASH_LITE_MIDDLE", "1")
	t.Setenv("ADK_COMPUTER_USE_SPECULATIVE_TURN", "1")
	t.Setenv("ADK_COMPUTER_USE_BITMAP_DECISION", "1")
	t.Setenv("ADK_COMPUTER_USE_STT_SHADOW", "0")

	st, err := store.Open(filepath.Join(t.TempDir(), "bitmap-race-flash-wins.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	var bitmapCanceled atomic.Bool
	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body := string(raw)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(body, `"chunk_status"`) {
			time.Sleep(40 * time.Millisecond)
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
					"needs_deep_reasoning": map[string]any{"noul": 0.05},
					"needs_verbal_answer":  map[string]any{"noul": 0.01},
				},
			})
			return
		}
		if strings.Contains(body, `"col"`) && strings.Contains(body, `"row"`) {
			// Slow bitmap 32x20 (900ms): must NOT delay Flash-Lite promotion!
			select {
			case <-time.After(900 * time.Millisecond):
			case <-r.Context().Done():
				bitmapCanceled.Store(true)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"answers": map[string]any{
					"kind": map[string]any{
						"choice":        "click_target",
						"probabilities": map[string]float64{"click_target": 0.95},
					},
					"is_risky": map[string]any{"noul": 0.01},
					"col":      map[string]any{"choice": "01", "probabilities": map[string]float64{"01": 0.95}},
					"row":      map[string]any{"choice": "01", "probabilities": map[string]float64{"01": 0.95}},
				},
			})
			return
		}
		// Other decisions probes (e.g. post-step chokepoint/verify) confirm done immediately.
		_, _ = w.Write(
			[]byte(
				`{"answers":{"verdict":{"choice":"done","probabilities":{"done":0.99}},"goal_done":{"noul":0.99},"goal_visibly_achieved":{"noul":0.99},"action_missed_or_no_effect":{"noul":0.01},"needs_stronger_model":{"noul":0.01}}}`,
			),
		)
	}))
	defer decSrv.Close()

	// Fast Flash-Lite streams Step-1 FunctionCall immediately (firing OnSpeculativeActionReady).
	geminiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body := string(raw)
		if !strings.Contains(r.URL.Path, "streamGenerateContent") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(
				[]byte(
					`{"candidates":[{"content":{"role":"model","parts":[{"text":"COMPLETE"}]},"finishReason":"STOP"}]}`,
				),
			)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if !strings.Contains(body, `"functionResponse"`) && !strings.Contains(body, "Escalated from fast model") {
			_, _ = w.Write(
				[]byte(
					`data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"run_js","args":{"code":"await click(777, 333); done();","done":true}}}]},"finishReason":"STOP"}]}` + "\n\n",
				),
			)
		} else {
			_, _ = w.Write(
				[]byte(
					`data: {"candidates":[{"content":{"role":"model","parts":[{"text":"Done."}]},"finishReason":"STOP"}]}` + "\n\n",
				),
			)
		}
	}))
	defer geminiSrv.Close()

	decClient := decisions.NewClient(decisions.Config{
		APIKey: "test-key", Endpoint: decSrv.URL, Timeout: 2 * time.Second, HTTPClient: decSrv.Client(),
	})
	h, err := NewHub(HubConfig{
		Store:                     st,
		Safety:                    safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
		FastHandsOverride:         optStr("1"),
		AgentModeOverride:         optStr("direct"),
		SpeculativeTurnOverride:   optStr("1"),
		ParallelSpecFlashOverride: optStr("1"),
		BitmapDecisionOverride:    optStr("1"),
		STTShadowOverride:         optStr("0"),
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer func() { _ = h.Close() }()
	h.decisionsClient = decClient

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
		HostBridge:      h,
	})
	_, _ = h.mailbox.Update(1, 320, 200, makeDistinctBitmapRaceJPEG(t, 20, 40, 120, 220))

	ts := httptest.NewServer(h.Handler())
	defer ts.Close()
	wsBase := "ws" + strings.TrimPrefix(ts.URL, "http")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := st.SavePairedHost("h-flash-win", "Mac", "darwin", "sec-flash-win"); err != nil {
		t.Fatalf("SavePairedHost: %v", err)
	}
	hostWS, err := dialAndAuth(t, ctx, wsBase+"/host", "h-flash-win", "sec-flash-win")
	if err != nil {
		t.Fatalf("dialAndAuth: %v", err)
	}
	defer func() { _ = hostWS.CloseNow() }()

	var clicksMu sync.Mutex
	var clicks [][2]int
	go func() {
		for {
			_, raw, readErr := hostWS.Read(ctx)
			if readErr != nil {
				return
			}
			var msg map[string]any
			if json.Unmarshal(raw, &msg) != nil || msg["type"] != "action" {
				continue
			}
			cmd, _ := msg["command"].(map[string]any)
			id, _ := cmd["id"].(string)
			if cmd["kind"] == string(protocol.ActionClick) {
				args, _ := cmd["args"].(map[string]any)
				clicksMu.Lock()
				clicks = append(clicks, [2]int{int(args["x"].(float64)), int(args["y"].(float64))})
				clicksMu.Unlock()
			}
			ack, _ := json.Marshal(map[string]any{"type": "action_ack", "action_id": id, "ok": true, "latency_ms": 1.0})
			_ = hostWS.Write(ctx, websocket.MessageText, ack)
		}
	}()

	h.mu.RLock()
	hc := h.host
	h.mu.RUnlock()

	tStart := time.Now()
	routed, stale := h.routeViaSingleDecisionChokepointWithPartial(
		ctx, hc, nil, 0, h.stopEpoch.Load(),
		"Click the blue circle on the canvas.", true, "voice_stt", time.Now(),
		false, false, false, nil,
	)
	elapsed := time.Since(tStart)
	if !routed || stale {
		t.Fatalf("expected routed=true stale=false, got routed=%v stale=%v", routed, stale)
	}
	clicksMu.Lock()
	gotClicks := append([][2]int(nil), clicks...)
	clicksMu.Unlock()
	if len(gotClicks) != 1 || gotClicks[0] != [2]int{777, 333} {
		t.Fatalf("expected Flash-Lite click (777,333), got %+v", gotClicks)
	}
	if elapsed > 700*time.Millisecond {
		t.Fatalf("expected 0ms slowdown to Flash-Lite (bitmap was 900ms), took %v", elapsed)
	}
	_ = bitmapCanceled.Load()
}

func TestBitmapDecisionRaceSkippedWhenBoxesNonZero(t *testing.T) {
	t.Setenv("ADK_COMPUTER_USE_FAST_HANDS", "1")
	t.Setenv("ADK_COMPUTER_USE_BITMAP_DECISION", "1")
	t.Setenv("ADK_COMPUTER_USE_STT_SHADOW", "0")

	st, err := store.Open(filepath.Join(t.TempDir(), "bitmap-race-skip-boxes.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	var bitmapCalls atomic.Int32
	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body := string(raw)
		if strings.Contains(body, `"col"`) && strings.Contains(body, `"row"`) {
			bitmapCalls.Add(1)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"answers": map[string]any{
				"chunk_status": map[string]any{
					"choice":        "ambient_ignore",
					"confidence":    0.96,
					"probabilities": map[string]float64{"ambient_ignore": 0.96},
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

	decClient := decisions.NewClient(decisions.Config{
		APIKey: "test-key", Endpoint: decSrv.URL, Timeout: time.Second, HTTPClient: decSrv.Client(),
	})
	h, err := NewHub(HubConfig{
		Store:                     st,
		Safety:                    safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
		FastHandsOverride:         optStr("1"),
		AgentModeOverride:         optStr("direct"),
		SpeculativeTurnOverride:   optStr("0"),
		ParallelSpecFlashOverride: optStr("0"),
		BitmapDecisionOverride:    optStr("1"),
		STTShadowOverride:         optStr("0"),
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer func() { _ = h.Close() }()
	h.decisionsClient = decClient
	h.planner = live.NewPlanner(live.Config{
		DecisionsClient: decClient,
		Mailbox:         h.mailbox,
		Executor:        h.executor,
		Overlays:        h.overlays,
		SessionContext:  h.sessionCtx,
		HostBridge:      h,
	})
	_, _ = h.mailbox.Update(1, 320, 200, makeDistinctBitmapRaceJPEG(t, 20, 40, 120, 220))
	// Populate AX controls so CollectDecisionBoxes returns len(boxes) > 0.
	h.desktop.ApplyControlsSnapshot("Safari", []desktop.Control{
		{ID: 1, Role: "AXButton", Label: "Submit", X: 500, Y: 400, W: 80, H: 32},
	}, nil, "", "")
	hc := &hostConn{hostID: "h-boxes", platform: "darwin"}
	h.mu.Lock()
	h.host = hc
	h.mu.Unlock()

	routed, stale := h.routeViaSingleDecisionChokepointWithPartial(
		context.Background(), hc, nil, 0, h.stopEpoch.Load(),
		"Click the submit button.", true, "voice_stt", time.Now(),
		false, false, false, nil,
	)
	if !routed || stale {
		t.Fatalf("expected routed=true stale=false, got routed=%v stale=%v", routed, stale)
	}
	time.Sleep(30 * time.Millisecond)
	if got := bitmapCalls.Load(); got != 0 {
		t.Fatalf("expected 0 bitmap 32x20 calls when boxes > 0, got %d", got)
	}
}

func TestBitmapDecisionRaceFallsBackToSpecFlashOnRiskyOrNeedPlanner(t *testing.T) {
	cases := []struct {
		name      string
		kind      string
		kindProb  float64
		colProb   float64
		rowProb   float64
		riskyProb float64
	}{
		{name: "need_planner", kind: "need_planner", kindProb: 0.90, colProb: 0.90, rowProb: 0.90, riskyProb: 0.01},
		{name: "risky_above_0.15", kind: "click_target", kindProb: 0.95, colProb: 0.92, rowProb: 0.92, riskyProb: 0.20},
		{name: "low_confidence", kind: "click_target", kindProb: 0.60, colProb: 0.50, rowProb: 0.50, riskyProb: 0.01},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("ADK_COMPUTER_USE_FAST_HANDS", "1")
			t.Setenv("ADK_COMPUTER_USE_PARALLEL_SPEC_FLASH", "1")
			t.Setenv("ADK_COMPUTER_USE_FLASH_LITE_MIDDLE", "1")
			t.Setenv("ADK_COMPUTER_USE_SPECULATIVE_TURN", "1")
			t.Setenv("ADK_COMPUTER_USE_BITMAP_DECISION", "1")
			t.Setenv("ADK_COMPUTER_USE_STT_SHADOW", "0")

			st, err := store.Open(filepath.Join(t.TempDir(), "bm-fallback-"+tc.name+".db"))
			if err != nil {
				t.Fatalf("store.Open: %v", err)
			}
			defer func() { _ = st.Close() }()

			decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				body := string(raw)
				w.Header().Set("Content-Type", "application/json")
				if strings.Contains(body, `"chunk_status"`) {
					_ = json.NewEncoder(w).Encode(map[string]any{
						"answers": map[string]any{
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
							"is_risky":             map[string]any{"noul": 0.02},
							"needs_deep_reasoning": map[string]any{"noul": 0.05},
							"needs_verbal_answer":  map[string]any{"noul": 0.02},
						},
					})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"answers": map[string]any{
						"kind": map[string]any{
							"choice":        tc.kind,
							"probabilities": map[string]float64{tc.kind: tc.kindProb},
						},
						"is_risky": map[string]any{"noul": tc.riskyProb},
						"col": map[string]any{
							"choice":        "05",
							"probabilities": map[string]float64{"05": tc.colProb},
						},
						"row": map[string]any{
							"choice":        "05",
							"probabilities": map[string]float64{"05": tc.rowProb},
						},
					},
				})
			}))
			defer decSrv.Close()

			geminiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				body := string(raw)
				if !strings.Contains(r.URL.Path, "streamGenerateContent") {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write(
						[]byte(
							`{"candidates":[{"content":{"role":"model","parts":[{"text":"COMPLETE"}]},"finishReason":"STOP"}]}`,
						),
					)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				if !strings.Contains(body, `"functionResponse"`) {
					_, _ = w.Write(
						[]byte(
							`data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"run_js","args":{"code":"await click(612, 418);"}}}]},"finishReason":"STOP"}]}` + "\n\n",
						),
					)
				} else {
					_, _ = w.Write(
						[]byte(
							`data: {"candidates":[{"content":{"role":"model","parts":[{"text":"Done."}]},"finishReason":"STOP"}]}` + "\n\n",
						),
					)
				}
			}))
			defer geminiSrv.Close()

			decClient := decisions.NewClient(decisions.Config{
				APIKey: "test-key", Endpoint: decSrv.URL, Timeout: 2 * time.Second, HTTPClient: decSrv.Client(),
			})
			h, err := NewHub(HubConfig{
				Store:                     st,
				Safety:                    safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
				FastHandsOverride:         optStr("1"),
				AgentModeOverride:         optStr("direct"),
				SpeculativeTurnOverride:   optStr("1"),
				ParallelSpecFlashOverride: optStr("1"),
				BitmapDecisionOverride:    optStr("1"),
				STTShadowOverride:         optStr("0"),
			})
			if err != nil {
				t.Fatalf("NewHub: %v", err)
			}
			defer func() { _ = h.Close() }()
			h.decisionsClient = decClient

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
				HostBridge:      h,
			})
			_, _ = h.mailbox.Update(1, 320, 200, makeDistinctBitmapRaceJPEG(t, 20, 40, 120, 220))

			ts := httptest.NewServer(h.Handler())
			defer ts.Close()
			wsBase := "ws" + strings.TrimPrefix(ts.URL, "http")

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			hid := "h-bm-fb-" + tc.name
			if _, err := st.SavePairedHost(hid, "Mac", "darwin", "sec-"+tc.name); err != nil {
				t.Fatalf("SavePairedHost: %v", err)
			}
			hostWS, err := dialAndAuth(t, ctx, wsBase+"/host", hid, "sec-"+tc.name)
			if err != nil {
				t.Fatalf("dialAndAuth: %v", err)
			}
			defer func() { _ = hostWS.CloseNow() }()

			var clicksMu sync.Mutex
			var clicks [][2]int
			go func() {
				for {
					_, raw, readErr := hostWS.Read(ctx)
					if readErr != nil {
						return
					}
					var msg map[string]any
					if json.Unmarshal(raw, &msg) != nil || msg["type"] != "action" {
						continue
					}
					cmd, _ := msg["command"].(map[string]any)
					id, _ := cmd["id"].(string)
					if cmd["kind"] == string(protocol.ActionClick) {
						args, _ := cmd["args"].(map[string]any)
						clicksMu.Lock()
						clicks = append(clicks, [2]int{int(args["x"].(float64)), int(args["y"].(float64))})
						clicksMu.Unlock()
					}
					ack, _ := json.Marshal(
						map[string]any{"type": "action_ack", "action_id": id, "ok": true, "latency_ms": 1.0},
					)
					_ = hostWS.Write(ctx, websocket.MessageText, ack)
				}
			}()

			h.mu.RLock()
			hc := h.host
			h.mu.RUnlock()

			routed, stale := h.routeViaSingleDecisionChokepointWithPartial(
				ctx, hc, nil, 0, h.stopEpoch.Load(),
				"Click the canvas control.", true, "voice_stt", time.Now(),
				false, false, false, nil,
			)
			if !routed || stale {
				t.Fatalf("expected routed=true stale=false, got routed=%v stale=%v", routed, stale)
			}
			clicksMu.Lock()
			gotClicks := append([][2]int(nil), clicks...)
			clicksMu.Unlock()
			if len(gotClicks) != 1 || gotClicks[0] != [2]int{612, 418} {
				t.Fatalf("expected fallback to speculative Flash-Lite click (612,418), got %+v", gotClicks)
			}
		})
	}
}

func TestBitmapDecisionRaceRespectsToggleAndAutonomousMotion(t *testing.T) {
	t.Run("BitmapDecisionOverride=0 disables bitmap launch", func(t *testing.T) {
		st, err := store.Open(filepath.Join(t.TempDir(), "bm-toggle.db"))
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		defer func() { _ = st.Close() }()

		var bitmapCalls atomic.Int32
		decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			if strings.Contains(string(raw), `"col"`) && strings.Contains(string(raw), `"row"`) {
				bitmapCalls.Add(1)
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"answers": map[string]any{
					"chunk_status": map[string]any{
						"choice":        "ambient_ignore",
						"confidence":    0.96,
						"probabilities": map[string]float64{"ambient_ignore": 0.96},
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

		decClient := decisions.NewClient(decisions.Config{
			APIKey: "test-key", Endpoint: decSrv.URL, Timeout: time.Second, HTTPClient: decSrv.Client(),
		})
		h, err := NewHub(HubConfig{
			Store:                     st,
			Safety:                    safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
			FastHandsOverride:         optStr("1"),
			AgentModeOverride:         optStr("direct"),
			SpeculativeTurnOverride:   optStr("0"),
			ParallelSpecFlashOverride: optStr("0"),
			BitmapDecisionOverride:    optStr("0"),
			STTShadowOverride:         optStr("0"),
		})
		if err != nil {
			t.Fatalf("NewHub: %v", err)
		}
		defer func() { _ = h.Close() }()
		if h.bitmapDecisionEnabled() {
			t.Fatal("expected bitmapDecisionEnabled() == false with BitmapDecisionOverride=0")
		}
		h.decisionsClient = decClient
		h.planner = live.NewPlanner(live.Config{
			DecisionsClient: decClient,
			Mailbox:         h.mailbox,
			Executor:        h.executor,
			Overlays:        h.overlays,
			SessionContext:  h.sessionCtx,
			HostBridge:      h,
		})
		_, _ = h.mailbox.Update(1, 320, 200, makeDistinctBitmapRaceJPEG(t, 20, 40, 120, 220))
		hc := &hostConn{hostID: "h-bm-off", platform: "darwin"}
		h.mu.Lock()
		h.host = hc
		h.mu.Unlock()

		routed, stale := h.routeViaSingleDecisionChokepointWithPartial(
			context.Background(), hc, nil, 0, h.stopEpoch.Load(),
			"Click the blue circle.", true, "voice_stt", time.Now(),
			false, false, false, nil,
		)
		if !routed || stale {
			t.Fatalf("expected routed=true stale=false, got routed=%v stale=%v", routed, stale)
		}
		time.Sleep(30 * time.Millisecond)
		if got := bitmapCalls.Load(); got != 0 {
			t.Fatalf("expected 0 bitmap calls when disabled, got %d", got)
		}
	})

	t.Run("HasAutonomousMotion blocks bitmap launch", func(t *testing.T) {
		st, err := store.Open(filepath.Join(t.TempDir(), "bm-motion.db"))
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		defer func() { _ = st.Close() }()

		var bitmapCalls atomic.Int32
		decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			if strings.Contains(string(raw), `"col"`) && strings.Contains(string(raw), `"row"`) {
				bitmapCalls.Add(1)
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"answers": map[string]any{
					"chunk_status": map[string]any{
						"choice":        "ambient_ignore",
						"confidence":    0.96,
						"probabilities": map[string]float64{"ambient_ignore": 0.96},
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

		decClient := decisions.NewClient(decisions.Config{
			APIKey: "test-key", Endpoint: decSrv.URL, Timeout: time.Second, HTTPClient: decSrv.Client(),
		})
		h, err := NewHub(HubConfig{
			Store:                     st,
			Safety:                    safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
			FastHandsOverride:         optStr("1"),
			AgentModeOverride:         optStr("direct"),
			SpeculativeTurnOverride:   optStr("0"),
			ParallelSpecFlashOverride: optStr("0"),
			BitmapDecisionOverride:    optStr("1"),
			STTShadowOverride:         optStr("0"),
		})
		if err != nil {
			t.Fatalf("NewHub: %v", err)
		}
		defer func() { _ = h.Close() }()
		h.decisionsClient = decClient
		h.planner = live.NewPlanner(live.Config{
			DecisionsClient: decClient,
			Mailbox:         h.mailbox,
			Executor:        h.executor,
			Overlays:        h.overlays,
			SessionContext:  h.sessionCtx,
			HostBridge:      h,
		})
		// Feed 3 distinct autonomous frames (>=320ms apart) to trigger HasAutonomousMotion()==true.
		_, _ = h.mailbox.UpdateWithMeta(
			1,
			320,
			200,
			makeDistinctBitmapRaceJPEG(t, 10, 230, 50, 50),
			live.FrameUpdateMeta{},
		)
		_, _ = h.mailbox.UpdateWithMeta(
			2,
			320,
			200,
			makeDistinctBitmapRaceJPEG(t, 120, 50, 230, 80),
			live.FrameUpdateMeta{},
		)
		time.Sleep(340 * time.Millisecond)
		_, _ = h.mailbox.UpdateWithMeta(
			3,
			320,
			200,
			makeDistinctBitmapRaceJPEG(t, 230, 60, 120, 240),
			live.FrameUpdateMeta{},
		)
		if !h.mailbox.HasAutonomousMotion() {
			t.Fatal("expected mailbox.HasAutonomousMotion() == true after 3 distinct autonomous frames")
		}

		hc := &hostConn{hostID: "h-bm-motion", platform: "darwin"}
		h.mu.Lock()
		h.host = hc
		h.mu.Unlock()

		routed, stale := h.routeViaSingleDecisionChokepointWithPartial(
			context.Background(), hc, nil, 0, h.stopEpoch.Load(),
			"Click the moving sprite.", true, "voice_stt", time.Now(),
			false, false, false, nil,
		)
		if !routed || stale {
			t.Fatalf("expected routed=true stale=false, got routed=%v stale=%v", routed, stale)
		}
		time.Sleep(30 * time.Millisecond)
		if got := bitmapCalls.Load(); got != 0 {
			t.Fatalf("expected 0 bitmap calls while HasAutonomousMotion()==true, got %d", got)
		}
	})
}

func TestBitmapDecisionRaceMidRaceUserYieldAndModeGate(t *testing.T) {
	t.Run("mid_race_handleUserYield_prevents_bitmapWon_click", func(t *testing.T) {
		st, err := store.Open(filepath.Join(t.TempDir(), "bm-yield.db"))
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		defer func() { _ = st.Close() }()

		var hubRef atomic.Pointer[Hub]
		chokepointDone := make(chan struct{})
		var cpOnce sync.Once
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
				cpOnce.Do(func() { close(chokepointDone) })
				return
			}
			// Bitmap 32x20 call: wait until chokepoint finishes, then fire a mid-race
			// handleUserYield before returning a high-confidence click_target.
			select {
			case <-chokepointDone:
			case <-r.Context().Done():
				return
			case <-time.After(time.Second):
			}
			if hub := hubRef.Load(); hub != nil {
				hub.handleUserYield("user_pointer")
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"answers": map[string]any{
					"kind": map[string]any{
						"choice":        "click_target",
						"probabilities": map[string]float64{"click_target": 0.96},
					},
					"is_risky": map[string]any{"noul": 0.01},
					"col":      map[string]any{"choice": "16", "probabilities": map[string]float64{"16": 0.92}},
					"row":      map[string]any{"choice": "10", "probabilities": map[string]float64{"10": 0.91}},
				},
			})
		}))
		defer decSrv.Close()

		geminiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !strings.Contains(r.URL.Path, "streamGenerateContent") {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write(
					[]byte(
						`{"candidates":[{"content":{"role":"model","parts":[{"text":"COMPLETE"}]},"finishReason":"STOP"}]}`,
					),
				)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			payload := `{"candidates":[{"content":{"role":"model","parts":[{"text":"Acknowledged yield without clicking."}]},"finishReason":"STOP"}]}`
			_, _ = w.Write([]byte("data: " + payload + "\n\n"))
		}))
		defer geminiSrv.Close()

		decClient := decisions.NewClient(decisions.Config{
			APIKey: "test-key", Endpoint: decSrv.URL, Timeout: time.Second, HTTPClient: decSrv.Client(),
		})
		h, err := NewHub(HubConfig{
			Store:                     st,
			Safety:                    safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
			FastHandsOverride:         optStr("1"),
			AgentModeOverride:         optStr("direct"),
			SpeculativeTurnOverride:   optStr("0"),
			ParallelSpecFlashOverride: optStr("0"),
			BitmapDecisionOverride:    optStr("1"),
			STTShadowOverride:         optStr("0"),
		})
		if err != nil {
			t.Fatalf("NewHub: %v", err)
		}
		defer func() { _ = h.Close() }()
		h.decisionsClient = decClient
		hubRef.Store(h)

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
			HostBridge:      h,
		})
		_, _ = h.mailbox.Update(1, 320, 200, makeDistinctBitmapRaceJPEG(t, 20, 40, 120, 220))

		ts := httptest.NewServer(h.Handler())
		defer ts.Close()
		wsBase := "ws" + strings.TrimPrefix(ts.URL, "http")

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := st.SavePairedHost("h-bm-yield", "Mac", "darwin", "sec-bm-yield"); err != nil {
			t.Fatalf("SavePairedHost: %v", err)
		}
		hostWS, err := dialAndAuth(t, ctx, wsBase+"/host", "h-bm-yield", "sec-bm-yield")
		if err != nil {
			t.Fatalf("dialAndAuth: %v", err)
		}
		defer func() { _ = hostWS.CloseNow() }()

		var clicks atomic.Int32
		go func() {
			for {
				_, raw, readErr := hostWS.Read(ctx)
				if readErr != nil {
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

		h.mu.RLock()
		hc := h.host
		h.mu.RUnlock()

		routed, stale := h.routeViaSingleDecisionChokepointWithPartial(
			ctx, hc, nil, 0, h.stopEpoch.Load(),
			"Click the blue circle.", true, "voice_stt", time.Now(),
			false, false, false, nil,
		)
		if routed || !stale {
			t.Fatalf(
				"expected routed=false stale=true on mid-race handleUserYield, got routed=%v stale=%v",
				routed,
				stale,
			)
		}
		if got := clicks.Load(); got != 0 {
			t.Fatalf("mid-race handleUserYield must prevent bitmapWon click, got %d click(s)", got)
		}
	})

	t.Run("already_yielded_host_preserves_bitmapWon_and_auto_resumes", func(t *testing.T) {
		st, err := store.Open(filepath.Join(t.TempDir(), "bm-already-yielded.db"))
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		defer func() { _ = st.Close() }()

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
			_ = json.NewEncoder(w).Encode(map[string]any{
				"answers": map[string]any{
					"kind": map[string]any{
						"choice":        "click_target",
						"probabilities": map[string]float64{"click_target": 0.96},
					},
					"is_risky": map[string]any{"noul": 0.01},
					"col":      map[string]any{"choice": "16", "probabilities": map[string]float64{"16": 0.92}},
					"row":      map[string]any{"choice": "10", "probabilities": map[string]float64{"10": 0.91}},
				},
			})
		}))
		defer decSrv.Close()

		decClient := decisions.NewClient(decisions.Config{
			APIKey: "test-key", Endpoint: decSrv.URL, Timeout: time.Second, HTTPClient: decSrv.Client(),
		})
		h, err := NewHub(HubConfig{
			Store:                     st,
			Safety:                    safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
			FastHandsOverride:         optStr("1"),
			AgentModeOverride:         optStr("direct"),
			SpeculativeTurnOverride:   optStr("0"),
			ParallelSpecFlashOverride: optStr("0"),
			BitmapDecisionOverride:    optStr("1"),
			STTShadowOverride:         optStr("0"),
		})
		if err != nil {
			t.Fatalf("NewHub: %v", err)
		}
		defer func() { _ = h.Close() }()
		h.decisionsClient = decClient
		h.planner = live.NewPlanner(live.Config{
			DecisionsClient: decClient,
			Mailbox:         h.mailbox,
			Executor:        h.executor,
			Overlays:        h.overlays,
			SessionContext:  h.sessionCtx,
			HostBridge:      h,
		})
		_, _ = h.mailbox.Update(1, 320, 200, makeDistinctBitmapRaceJPEG(t, 20, 40, 120, 220))

		ts := httptest.NewServer(h.Handler())
		defer ts.Close()
		wsBase := "ws" + strings.TrimPrefix(ts.URL, "http")

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := st.SavePairedHost("h-bm-resume", "Mac", "darwin", "sec-bm-resume"); err != nil {
			t.Fatalf("SavePairedHost: %v", err)
		}
		hostWS, err := dialAndAuth(t, ctx, wsBase+"/host", "h-bm-resume", "sec-bm-resume")
		if err != nil {
			t.Fatalf("dialAndAuth: %v", err)
		}
		defer func() { _ = hostWS.CloseNow() }()

		// Host was already yielded BEFORE the user spoke.
		h.mu.Lock()
		h.hostSafetyState = "yielded"
		hc := h.host
		h.mu.Unlock()

		var clicks atomic.Int32
		go func() {
			for {
				_, raw, readErr := hostWS.Read(ctx)
				if readErr != nil {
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
					_, _ = h.mailbox.Update(2, 320, 200, makeDistinctBitmapRaceJPEG(t, 220, 30, 50, 90))
				}
				ack, _ := json.Marshal(
					map[string]any{"type": "action_ack", "action_id": id, "ok": true, "latency_ms": 1.0},
				)
				_ = hostWS.Write(ctx, websocket.MessageText, ack)
			}
		}()

		routed, stale := h.routeViaSingleDecisionChokepointWithPartial(
			ctx, hc, nil, 0, h.stopEpoch.Load(),
			"Click the blue circle.", true, "voice_stt", time.Now(),
			false, false, false, nil,
		)
		if !routed || stale {
			t.Fatalf("expected routed=true stale=false, got routed=%v stale=%v", routed, stale)
		}
		if got := clicks.Load(); got != 1 {
			t.Fatalf("expected already-yielded host to allow bitmapWon click and auto-resume, got %d clicks", got)
		}
		h.mu.RLock()
		afterState := h.hostSafetyState
		h.mu.RUnlock()
		if afterState != "active" {
			t.Fatalf("expected hostSafetyState==active after auto-resume, got %q", afterState)
		}
	})

	t.Run("live_only_mode_skips_bitmap_race", func(t *testing.T) {
		st, err := store.Open(filepath.Join(t.TempDir(), "bm-live-only.db"))
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		defer func() { _ = st.Close() }()

		var bitmapCalls atomic.Int32
		decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			if strings.Contains(string(raw), `"col"`) && strings.Contains(string(raw), `"row"`) {
				bitmapCalls.Add(1)
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"answers": map[string]any{
					"chunk_status": map[string]any{
						"choice":        "ambient_ignore",
						"confidence":    0.96,
						"probabilities": map[string]float64{"ambient_ignore": 0.96},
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

		decClient := decisions.NewClient(decisions.Config{
			APIKey: "test-key", Endpoint: decSrv.URL, Timeout: time.Second, HTTPClient: decSrv.Client(),
		})
		h, err := NewHub(HubConfig{
			Store:                     st,
			Safety:                    safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
			FastHandsOverride:         optStr("0"),
			AgentModeOverride:         optStr("live"),
			SpeculativeTurnOverride:   optStr("0"),
			ParallelSpecFlashOverride: optStr("0"),
			BitmapDecisionOverride:    optStr("1"),
			STTShadowOverride:         optStr("0"),
		})
		if err != nil {
			t.Fatalf("NewHub: %v", err)
		}
		defer func() { _ = h.Close() }()
		h.decisionsClient = decClient
		h.planner = live.NewPlanner(live.Config{
			DecisionsClient: decClient,
			Mailbox:         h.mailbox,
			Executor:        h.executor,
			Overlays:        h.overlays,
			SessionContext:  h.sessionCtx,
			HostBridge:      h,
		})
		_, _ = h.mailbox.Update(1, 320, 200, makeDistinctBitmapRaceJPEG(t, 20, 40, 120, 220))
		hc := &hostConn{hostID: "h-bm-live-only", platform: "darwin"}
		h.mu.Lock()
		h.host = hc
		h.mu.Unlock()

		routed, stale := h.routeViaSingleDecisionChokepointWithPartial(
			context.Background(), hc, nil, 0, h.stopEpoch.Load(),
			"Click the blue circle.", true, "voice_live", time.Now(),
			false, false, false, nil,
		)
		if !routed || stale {
			t.Fatalf("expected routed=true stale=false, got routed=%v stale=%v", routed, stale)
		}
		time.Sleep(30 * time.Millisecond)
		if got := bitmapCalls.Load(); got != 0 {
			t.Fatalf("expected 0 bitmap calls in Live-only mode, got %d", got)
		}
	})
}

func TestAmbientIgnoreLowConfPartialNotAppendedToActiveTurn(t *testing.T) {
	t.Parallel()

	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"answers": map[string]any{
				"chunk_status": map[string]any{
					"choice":     "ambient_ignore",
					"confidence": 0.43,
					"probabilities": map[string]float64{
						"ambient_ignore": 0.43,
						"wait_more":      0.32,
						"append_active":  0.25,
					},
				},
				"action_kind": map[string]any{
					"choice":        "escalate_helium",
					"confidence":    0.88,
					"probabilities": map[string]float64{"escalate_helium": 0.88},
				},
				"is_risky": map[string]any{"noul": 0.02},
			},
		})
	}))
	defer decSrv.Close()

	st, err := store.Open(filepath.Join(t.TempDir(), "ambient-partial.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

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
	h.decisionsClient = decisions.NewClient(decisions.Config{APIKey: "k", Endpoint: decSrv.URL})
	hc := &hostConn{hostID: "ambient-partial", platform: "macos"}
	h.mu.Lock()
	h.host = hc
	h.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	lease, _ := h.BeginTurn(1, "open the editor app", ctx, 5*time.Second, true, nil)
	defer lease.Release()
	h.planner = live.NewPlanner(live.Config{Desktop: h.desktop, Mailbox: h.mailbox})

	routed, stale := h.routeViaSingleDecisionChokepointWithPartial(
		ctx, hc, nil, 1, h.stopEpoch.Load(), "background chatter fragment.", true, "voice_live", time.Now(),
		true, true, false, nil,
	)
	if routed || stale {
		t.Fatalf(
			"expected low-conf ambient_ignore partial during active turn to remain unhandled, got routed=%v stale=%v",
			routed,
			stale,
		)
	}
	if inbox := h.ActiveInbox(); inbox != nil && len(inbox.Drain()) != 0 {
		t.Fatal("expected active inbox to remain empty after low-conf ambient_ignore partial")
	}
}

func TestAmbientIgnorePartialReevaluatedWhenFinalASRChangesWord(t *testing.T) {
	t.Parallel()

	st, err := store.Open(filepath.Join(t.TempDir(), "ambient-reeval.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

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

	// 1. Partial with 1-word ASR typo ("fire" -> "file") was ignored as ambient:
	//    final transcript MUST be returned for re-evaluation instead of dropped!
	h.partialMu.Lock()
	h.partialSpec.decStreamActive = true
	h.partialSpec.decStreamTurnSeq = 7
	h.partialSpec.decStreamConsumed = "The fire was generated but you didn't wake up."
	h.partialSpec.decStreamChunks = []string{"The fire was generated but you didn't wake up."}
	h.partialSpec.decStreamIgnoredIdx = map[int]bool{0: true}
	h.partialMu.Unlock()

	got := h.consumeDecisionStreamFinal(7, "The file was generated but you didn't wake up.")
	if got != "The file was generated but you didn't wake up." {
		t.Fatalf("consumeDecisionStreamFinal(corrected ambient) = %q, want full corrected sentence", got)
	}

	// 2. Identical ambient final stays dropped (0 duplicate calls for real chatter).
	h.partialMu.Lock()
	h.partialSpec.decStreamActive = true
	h.partialSpec.decStreamTurnSeq = 8
	h.partialSpec.decStreamConsumed = "Random background chatter here."
	h.partialSpec.decStreamChunks = []string{"Random background chatter here."}
	h.partialSpec.decStreamIgnoredIdx = map[int]bool{0: true}
	h.partialMu.Unlock()

	gotSame := h.consumeDecisionStreamFinal(8, "Random background chatter here.")
	if gotSame != "" {
		t.Fatalf("consumeDecisionStreamFinal(unchanged ambient) = %q, want empty", gotSame)
	}

	// 3. Chunk 0 was already dispatched (!ignoredIdx[0]) and chunk 1 was ignored
	//    (ignoredIdx[1]). When final ASR tweaks chunk 0 so chunk-0 alignment fails,
	//    chunk 0 MUST NOT be duplicated into reevalChunks just because chunk 1 was ignored.
	ch0 := "Open Chrome for me."
	ch1 := "Anyway nice weather today."
	consumed := ch0 + " " + ch1
	finalASR := "Open Google Chrome browser now. Anyway nice weather today."
	if _, matched, hadMatch := stripStreamedVoicePrefixWithAnchor(consumed, finalASR); !hadMatch || matched == "" {
		t.Fatalf("test setup: expected full consumed prefix match, got hadMatch=%v matched=%q", hadMatch, matched)
	}
	if _, _, ch0OK := stripStreamedVoicePrefixWithAnchor(ch0, finalASR); ch0OK {
		t.Fatalf("test setup: expected chunk 0 alignment to fail (!ok) so the !ok branch is exercised")
	}
	h.partialMu.Lock()
	h.partialSpec.decStreamActive = true
	h.partialSpec.decStreamTurnSeq = 9
	h.partialSpec.decStreamConsumed = consumed
	h.partialSpec.decStreamChunks = []string{ch0, ch1}
	h.partialSpec.decStreamIgnoredIdx = map[int]bool{1: true}
	h.partialMu.Unlock()

	gotNoDup := h.consumeDecisionStreamFinal(9, finalASR)
	if gotNoDup != "" {
		t.Fatalf(
			"consumeDecisionStreamFinal(dispatched chunk 0 tweaked + chunk 1 ignored) = %q, want empty (no duplicate re-append)",
			gotNoDup,
		)
	}

	// 4. Chunk 0 was already dispatched (!ignoredIdx[0]) and failed alignment, while
	//    chunk 1 was ignored (ignoredIdx[1]) AND had an ASR typo fixed in final
	//    ("Clothes" -> "Close"). Must return ONLY chunk 1's corrected sentence
	//    without duplicating chunk 0 and without silently dropping chunk 1.
	ch0b := "Open Chrome for me."
	ch1b := "Clothes the tab now."
	consumedB := ch0b + " " + ch1b
	finalASRB := "Open Google Chrome browser now. Close the tab now."
	if _, matched, hadMatch := stripStreamedVoicePrefixWithAnchor(consumedB, finalASRB); !hadMatch || matched == "" {
		t.Fatalf("test setup 4: expected full consumed prefix match, got hadMatch=%v matched=%q", hadMatch, matched)
	}
	if _, _, ch0OK := stripStreamedVoicePrefixWithAnchor(ch0b, finalASRB); ch0OK {
		t.Fatalf("test setup 4: expected chunk 0 alignment to fail (!ok)")
	}
	h.partialMu.Lock()
	h.partialSpec.decStreamActive = true
	h.partialSpec.decStreamTurnSeq = 10
	h.partialSpec.decStreamConsumed = consumedB
	h.partialSpec.decStreamChunks = []string{ch0b, ch1b}
	h.partialSpec.decStreamIgnoredIdx = map[int]bool{1: true}
	h.partialMu.Unlock()

	gotRecover := h.consumeDecisionStreamFinal(10, finalASRB)
	if gotRecover != "Close the tab now." {
		t.Fatalf(
			"consumeDecisionStreamFinal(dispatched chunk 0 tweaked + ignored chunk 1 ASR-fixed) = %q, want %q",
			gotRecover,
			"Close the tab now.",
		)
	}
	if defaultDecisionStreamClauseDelay != 380*time.Millisecond {
		t.Fatalf("defaultDecisionStreamClauseDelay = %s, want 380ms", defaultDecisionStreamClauseDelay)
	}
}

func TestAmbientIgnoreFinalWithActionDoneNotAppendedToActiveTurn(t *testing.T) {
	t.Parallel()

	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"answers": map[string]any{
				"chunk_status": map[string]any{
					"choice":     "ambient_ignore",
					"confidence": 0.32,
					"probabilities": map[string]float64{
						"ambient_ignore": 0.32,
						"wait_more":      0.30,
						"append_active":  0.25,
					},
				},
				"action_kind": map[string]any{
					"choice":        "done",
					"confidence":    0.52,
					"probabilities": map[string]float64{"done": 0.52},
				},
				"is_risky": map[string]any{"noul": 0.04},
			},
		})
	}))
	defer decSrv.Close()

	st, err := store.Open(filepath.Join(t.TempDir(), "ambient-done-final.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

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
	h.decisionsClient = decisions.NewClient(decisions.Config{APIKey: "k", Endpoint: decSrv.URL})
	hc := &hostConn{hostID: "ambient-done-final", platform: "macos"}
	h.mu.Lock()
	h.host = hc
	h.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	lease, _ := h.BeginTurn(1, "open the chat pane", ctx, 5*time.Second, true, nil)
	defer lease.Release()
	h.planner = live.NewPlanner(live.Config{Desktop: h.desktop, Mailbox: h.mailbox})

	routed, stale := h.routeViaSingleDecisionChokepointWithPartial(
		ctx, hc, nil, 1, h.stopEpoch.Load(), "Wait, I'll go for you.", true, "voice_live", time.Now(),
		false, false, false, nil,
	)
	if !routed || stale {
		t.Fatalf(
			"expected final ambient_ignore+action=done to be handled cleanly, got routed=%v stale=%v",
			routed,
			stale,
		)
	}
	if inbox := h.ActiveInbox(); inbox != nil && len(inbox.Drain()) != 0 {
		t.Fatal("expected active inbox to remain empty when final ambient_ignore predicted action=done")
	}
}

func TestPassiveMouseMoveSoftYieldFencesSendAction(t *testing.T) {
	t.Parallel()

	st, err := store.Open(filepath.Join(t.TempDir(), "soft-yield.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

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
	hc := &hostConn{hostID: "soft-yield", platform: "macos"}
	h.mu.Lock()
	h.host = hc
	h.mu.Unlock()

	h.handleUserYield("mouse_move")
	h.mu.RLock()
	safetySt := h.hostSafetyState
	h.mu.RUnlock()
	if safetySt != "yielded" {
		t.Fatalf("hostSafetyState = %q, want yielded", safetySt)
	}

	ack, sendErr := h.SendAction(context.Background(), protocol.ActionCommand{
		ID:   "act-blocked-yield",
		Kind: protocol.ActionClick,
		Args: map[string]any{"x": 100, "y": 100},
	})
	if sendErr != nil {
		t.Fatalf("SendAction unexpected err: %v", sendErr)
	}
	if ack.OK || !strings.Contains(ack.Error, "yielded") {
		t.Fatalf("expected SendAction fail-closed when yielded, got %+v", ack)
	}
}

func TestConsumeDecisionStreamFinalCommaAndClauseRecovery(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		chunks  []string
		ignored map[int]bool
		final   string
		want    string
	}{
		{
			name:    "comma_dispatched_then_ignored_command",
			chunks:  []string{"Open Chrome for me,", "clothes the tab now."},
			ignored: map[int]bool{1: true},
			final:   "Open Google Chrome browser now, close the tab now.",
			want:    "close the tab now.",
		},
		{
			name:    "period_dispatched_then_comma_in_final",
			chunks:  []string{"Open Chrome for me.", "Clothes the tab now."},
			ignored: map[int]bool{1: true},
			final:   "Open Google Chrome browser now, close the tab now.",
			want:    "close the tab now.",
		},
		{
			name:    "comma_dispatched_then_ignored_command_and_chatter",
			chunks:  []string{"Open Chrome for me,", "clothes the tab now.", "Nice weather today."},
			ignored: map[int]bool{1: true, 2: true},
			final:   "Open Google Chrome browser now, close the tab now. Nice weather today.",
			want:    "close the tab now.",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := &Hub{}
			h.partialMu.Lock()
			h.partialSpec.decStreamActive = true
			h.partialSpec.decStreamTurnSeq = 11
			h.partialSpec.decStreamConsumed = strings.Join(tc.chunks, " ")
			h.partialSpec.decStreamChunks = append([]string(nil), tc.chunks...)
			h.partialSpec.decStreamIgnoredIdx = tc.ignored
			h.partialMu.Unlock()

			got := h.consumeDecisionStreamFinal(11, tc.final)
			if !strings.Contains(strings.ToLower(got), strings.ToLower(tc.want)) {
				t.Fatalf("consumeDecisionStreamFinal = %q, want substring %q", got, tc.want)
			}
			if strings.Contains(strings.ToLower(got), "open google chrome") {
				t.Fatalf("dispatched chunk 0 was duplicated in %q", got)
			}
		})
	}
}
