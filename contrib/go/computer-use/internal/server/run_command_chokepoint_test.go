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
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/genai"

	"github.com/google/adk-recipes/contrib/go/computer-use/internal/decisions"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/jscanvas"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/live"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/store"
)

func TestRunTextCommandChokepointDeepScoreAndFilterAmbientFalse(t *testing.T) {
	t.Setenv("ADK_COMPUTER_USE_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_PLANNER_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_COMPLEX_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_START_COMPLEX", "")
	t.Setenv("ADK_COMPUTER_USE_FLASH_LITE_MIDDLE", "")

	cases := []struct {
		name             string
		prompt           string
		status           string
		actionKind       string
		deepScore        float64
		needsReplyP      float64
		deepThinkEnv     string
		dryRun           bool
		wantCPCalls      int32
		wantModelSubstr  string
		wantThinking     string
		wantQuestionOnly bool
	}{
		{
			name:            "deep_035_flash_lite_minimal",
			prompt:          "Disegna un fiore",
			status:          "act_now",
			actionKind:      "escalate_helium",
			deepScore:       0.35,
			wantCPCalls:     1,
			wantModelSubstr: live.FlashLiteMiddleModel,
			wantThinking:    string(genai.ThinkingLevelMinimal),
		},
		{
			name:            "deep_055_helium_minimal",
			prompt:          "Disegna un fiore",
			status:          "act_now",
			actionKind:      "escalate_helium",
			deepScore:       0.55,
			wantCPCalls:     1,
			wantModelSubstr: live.DefaultComplexModel,
			wantThinking:    string(genai.ThinkingLevelMinimal),
		},
		{
			name:            "deep_092_helium_medium_default",
			prompt:          "Disegna un razzo rosso e blu",
			status:          "act_now",
			actionKind:      "escalate_helium",
			deepScore:       0.92,
			wantCPCalls:     1,
			wantModelSubstr: live.DefaultComplexModel,
			wantThinking:    string(genai.ThinkingLevelLow),
		},
		{
			name:            "deep_092_helium_low_env",
			prompt:          "Disegna un razzo rosso e blu",
			status:          "act_now",
			actionKind:      "escalate_helium",
			deepScore:       0.92,
			deepThinkEnv:    "low",
			wantCPCalls:     1,
			wantModelSubstr: live.DefaultComplexModel,
			wantThinking:    string(genai.ThinkingLevelLow),
		},
		{
			name:            "ambient_ignore_never_dropped",
			prompt:          "Apri il menu",
			status:          "ambient_ignore",
			actionKind:      "escalate_helium",
			deepScore:       0.20,
			wantCPCalls:     1,
			wantModelSubstr: live.FlashLiteMiddleModel,
			wantThinking:    string(genai.ThinkingLevelMinimal),
		},
		{
			name:             "done_high_reply_sets_question_only",
			prompt:           "What is the total shown on screen?",
			status:           "act_now",
			actionKind:       "done",
			deepScore:        0.10,
			needsReplyP:      0.90,
			wantCPCalls:      1,
			wantModelSubstr:  live.DefaultComplexModel,
			wantThinking:     string(genai.ThinkingLevelMinimal),
			wantQuestionOnly: true,
		},
		{
			name:            "dry_run_skips_chokepoint",
			prompt:          "Click save",
			status:          "act_now",
			actionKind:      "escalate_helium",
			deepScore:       0.95,
			dryRun:          true,
			wantCPCalls:     0,
			wantModelSubstr: live.FlashLiteMiddleModel,
			wantThinking:    string(genai.ThinkingLevelMinimal),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("ADK_COMPUTER_USE_DEEP_THINKING", tc.deepThinkEnv)

			var (
				cpCalls          atomic.Int32
				mu               sync.Mutex
				sawChunkStatus   bool
				sawAmbientChoice bool
				sawWaitChoice    bool
				gotModelPath     string
				gotThinking      string
				gotToolsLen      int
				gotQuestionOnly  bool
			)

			decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				cpCalls.Add(1)
				var reqBody map[string]any
				_ = json.NewDecoder(r.Body).Decode(&reqBody)
				raw, _ := json.Marshal(reqBody)
				rawStr := string(raw)
				mu.Lock()
				if strings.Contains(rawStr, `"chunk_status"`) {
					sawChunkStatus = true
				}
				if strings.Contains(rawStr, `"ambient_ignore"`) {
					sawAmbientChoice = true
				}
				if strings.Contains(rawStr, `"wait_more"`) {
					sawWaitChoice = true
				}
				mu.Unlock()

				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"answers": map[string]any{
						"chunk_status": map[string]any{
							"choice":        tc.status,
							"confidence":    0.95,
							"probabilities": map[string]float64{tc.status: 0.95},
						},
						"action_kind": map[string]any{
							"choice":        tc.actionKind,
							"confidence":    0.93,
							"probabilities": map[string]float64{tc.actionKind: 0.93},
						},
						"is_risky":             map[string]any{"noul": 0.01},
						"needs_verbal_answer":  map[string]any{"noul": tc.needsReplyP},
						"needs_deep_reasoning": map[string]any{"noul": tc.deepScore},
					},
				})
			}))
			defer decSrv.Close()

			genaiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				rawBytes, _ := json.Marshal(body)
				bodyStr := string(rawBytes)

				mu.Lock()
				if gotModelPath == "" {
					gotModelPath = r.URL.Path
					if genCfg, ok := body["generationConfig"].(map[string]any); ok {
						if tcMap, ok := genCfg["thinkingConfig"].(map[string]any); ok {
							gotThinking, _ = tcMap["thinkingLevel"].(string)
						}
					}
					if toolsSlice, ok := body["tools"].([]any); ok {
						gotToolsLen = len(toolsSlice)
					}
					gotQuestionOnly = strings.Contains(bodyStr, "VISUAL QUESTION")
				}
				mu.Unlock()

				payload := []byte(
					`{"candidates":[{"content":{"role":"model","parts":[{"text":"Done."}]},"finishReason":"STOP"}]}`,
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

			t.Setenv("GOOGLE_GEMINI_BASE_URL", genaiSrv.URL)
			t.Setenv("GEMINI_API_KEY", "test-key")
			t.Setenv("GOOGLE_GENAI_USE_VERTEXAI", "false")

			st, err := store.Open(filepath.Join(t.TempDir(), "run-cp-"+tc.name+".db"))
			if err != nil {
				t.Fatalf("store.Open: %v", err)
			}
			defer func() { _ = st.Close() }()

			hub, err := NewHub(HubConfig{
				Store:             st,
				FastHandsOverride: optStr("1"),
				STTShadowOverride: optStr("0"),
			})
			if err != nil {
				t.Fatalf("NewHub: %v", err)
			}
			defer func() { _ = hub.Close() }()
			hub.decisionsClient = decisions.NewClient(decisions.Config{Endpoint: decSrv.URL, APIKey: "test-key"})
			_, _ = hub.mailbox.Update(1, 1280, 720, makeValidJPEG(t))

			hc := &hostConn{hostID: "run-cp-host", platform: "darwin"}
			hub.mu.Lock()
			hub.host = hc
			hub.mu.Unlock()

			res, err := hub.RunTextCommand(context.Background(), tc.prompt, RunCommandOptions{DryRun: tc.dryRun})
			if err != nil {
				t.Fatalf("RunTextCommand: %v", err)
			}
			if strings.TrimSpace(res.Text) == "" {
				t.Fatalf("expected non-empty reply from Planner, got %+v", res)
			}
			if got := cpCalls.Load(); got != tc.wantCPCalls {
				t.Fatalf("chokepoint calls = %d, want %d", got, tc.wantCPCalls)
			}

			mu.Lock()
			defer mu.Unlock()
			if sawChunkStatus || sawAmbientChoice || sawWaitChoice {
				t.Fatalf(
					"RunTextCommand idle call must omit 1-option chunk_status and set FilterAmbient=false, IsPartial=false (sawChunkStatus=%v sawAmbient=%v sawWait=%v)",
					sawChunkStatus,
					sawAmbientChoice,
					sawWaitChoice,
				)
			}
			if !strings.Contains(gotModelPath, tc.wantModelSubstr) {
				t.Fatalf("model URL path = %q, want substring %q", gotModelPath, tc.wantModelSubstr)
			}
			if !strings.EqualFold(gotThinking, tc.wantThinking) {
				t.Fatalf("thinkingLevel = %q, want %q", gotThinking, tc.wantThinking)
			}
			if tc.wantQuestionOnly {
				if !gotQuestionOnly || gotToolsLen != 0 {
					t.Fatalf(
						"expected QuestionOnly=true with 0 tools, got questionOnly=%v toolsLen=%d",
						gotQuestionOnly,
						gotToolsLen,
					)
				}
			}
		})
	}
}

func TestVoiceRoutingChokepointDeep055EliminatesDeadZone(t *testing.T) {
	t.Setenv("ADK_COMPUTER_USE_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_PLANNER_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_COMPLEX_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_START_COMPLEX", "")
	t.Setenv("ADK_COMPUTER_USE_FLASH_LITE_MIDDLE", "")
	t.Setenv("ADK_COMPUTER_USE_DEEP_THINKING", "")

	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
					"confidence":    0.94,
					"probabilities": map[string]float64{"escalate_helium": 0.94},
				},
				"is_risky":             map[string]any{"noul": 0.01},
				"needs_verbal_answer":  map[string]any{"noul": 0.01},
				"needs_deep_reasoning": map[string]any{"noul": 0.55},
			},
		})
	}))
	defer decSrv.Close()

	var (
		mu           sync.Mutex
		gotModelPath string
		gotThinking  string
	)
	genaiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		if gotModelPath == "" {
			gotModelPath = r.URL.Path
			if genCfg, ok := body["generationConfig"].(map[string]any); ok {
				if tcMap, ok := genCfg["thinkingConfig"].(map[string]any); ok {
					gotThinking, _ = tcMap["thinkingLevel"].(string)
				}
			}
		}
		mu.Unlock()

		payload := []byte(
			`{"candidates":[{"content":{"role":"model","parts":[{"text":"Done."}]},"finishReason":"STOP"}]}`,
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

	t.Setenv("GOOGLE_GEMINI_BASE_URL", genaiSrv.URL)
	t.Setenv("GEMINI_API_KEY", "test-key")
	t.Setenv("GOOGLE_GENAI_USE_VERTEXAI", "false")

	st, err := store.Open(filepath.Join(t.TempDir(), "voice-deep-055.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	hub, err := NewHub(HubConfig{
		Store:             st,
		FastHandsOverride: optStr("1"),
		STTShadowOverride: optStr("0"),
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer func() { _ = hub.Close() }()
	hub.decisionsClient = decisions.NewClient(decisions.Config{Endpoint: decSrv.URL, APIKey: "test-key"})
	_, _ = hub.mailbox.Update(1, 1280, 720, makeValidJPEG(t))

	hc := &hostConn{hostID: "voice-deep-host", platform: "darwin"}
	hub.mu.Lock()
	hub.host = hc
	hub.mu.Unlock()

	_ = hub.routeViaSingleDecisionChokepoint(
		context.Background(),
		hc,
		nil,
		0,
		hub.stopEpoch.Load(),
		"Disegna una casa semplice",
		true,
		"voice_live",
		time.Now(),
	)

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		done := gotModelPath != ""
		mu.Unlock()
		if done && !hub.FastHandsActive() {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	mu.Lock()
	defer mu.Unlock()
	if !strings.Contains(gotModelPath, live.DefaultComplexModel) {
		t.Fatalf(
			"deep=0.55 model URL path = %q, want %q (no 0.50..0.59 dead zone)",
			gotModelPath,
			live.DefaultComplexModel,
		)
	}
	if !strings.EqualFold(gotThinking, string(genai.ThinkingLevelMinimal)) {
		t.Fatalf("deep=0.55 thinkingLevel = %q, want MINIMAL", gotThinking)
	}
}

func TestRunTextCommandChokepointHonorsStopYieldAndSupersede(t *testing.T) {
	cases := []struct {
		name      string
		trigger   func(t *testing.T, h *Hub)
		wantState string // optional expected hostSafetyState after abort
	}{
		{
			name: "stop_all_during_chokepoint",
			trigger: func(t *testing.T, h *Hub) {
				h.StopAll("test_stop")
			},
		},
		{
			name: "emergency_stop_during_chokepoint",
			trigger: func(t *testing.T, h *Hub) {
				h.mu.Lock()
				h.hostSafetyState = "stopped"
				h.mu.Unlock()
			},
			wantState: "stopped",
		},
		{
			name: "user_yield_during_chokepoint",
			trigger: func(t *testing.T, h *Hub) {
				h.mu.Lock()
				h.hostSafetyState = "yielded"
				h.mu.Unlock()
			},
			wantState: "yielded",
		},
		{
			name: "newer_turn_supersedes_during_chokepoint",
			trigger: func(t *testing.T, h *Hub) {
				seq := h.NextIngressSeq()
				lease, _ := h.BeginTurn(
					99,
					"newer turn",
					context.Background(),
					5*time.Second,
					false,
					nil,
				)
				h.RecordCommittedIngress(seq)
				t.Cleanup(func() { h.releaseFastHandsLease(lease) })
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			inChokepoint := make(chan struct{})
			releaseChokepoint := make(chan struct{})
			decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				select {
				case <-inChokepoint:
				default:
					close(inChokepoint)
				}
				select {
				case <-releaseChokepoint:
				case <-r.Context().Done():
					return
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
							"confidence":    0.95,
							"probabilities": map[string]float64{"escalate_helium": 0.95},
						},
						"is_risky":             map[string]any{"noul": 0.01},
						"needs_verbal_answer":  map[string]any{"noul": 0.01},
						"needs_deep_reasoning": map[string]any{"noul": 0.20},
					},
				})
			}))
			defer decSrv.Close()

			var plannerHits atomic.Int32
			genaiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				plannerHits.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write(
					[]byte(
						`{"candidates":[{"content":{"role":"model","parts":[{"text":"Done."}]},"finishReason":"STOP"}]}`,
					),
				)
			}))
			defer genaiSrv.Close()

			t.Setenv("GOOGLE_GEMINI_BASE_URL", genaiSrv.URL)
			t.Setenv("GEMINI_API_KEY", "test-key")
			t.Setenv("GOOGLE_GENAI_USE_VERTEXAI", "false")

			st, err := store.Open(filepath.Join(t.TempDir(), tc.name+".db"))
			if err != nil {
				t.Fatalf("store.Open: %v", err)
			}
			defer func() { _ = st.Close() }()

			hub, err := NewHub(HubConfig{
				Store:             st,
				FastHandsOverride: optStr("1"),
				STTShadowOverride: optStr("0"),
			})
			if err != nil {
				t.Fatalf("NewHub: %v", err)
			}
			defer func() { _ = hub.Close() }()
			hub.decisionsClient = decisions.NewClient(decisions.Config{Endpoint: decSrv.URL, APIKey: "test-key"})
			_, _ = hub.mailbox.Update(1, 1280, 720, makeValidJPEG(t))
			hc := &hostConn{hostID: "run-abort-host", platform: "darwin"}
			hub.mu.Lock()
			hub.host = hc
			hub.mu.Unlock()

			doneCh := make(chan struct{})
			var (
				res    live.TurnResult
				runErr error
			)
			go func() {
				defer close(doneCh)
				res, runErr = hub.RunTextCommand(context.Background(), "Open settings", RunCommandOptions{})
			}()

			select {
			case <-inChokepoint:
			case <-time.After(3 * time.Second):
				t.Fatal("timed out waiting for chokepoint call")
			}
			tc.trigger(t, hub)
			close(releaseChokepoint)

			select {
			case <-doneCh:
			case <-time.After(3 * time.Second):
				t.Fatal("RunTextCommand did not return after chokepoint")
			}
			if !res.Cancelled || runErr == nil {
				t.Fatalf("expected cancelled result & error, got res=%+v err=%v", res, runErr)
			}
			if plannerHits.Load() != 0 {
				t.Fatalf("expected 0 planner calls after abort, got %d", plannerHits.Load())
			}
			if tc.wantState != "" {
				hub.mu.RLock()
				gotState := hub.hostSafetyState
				hub.mu.RUnlock()
				if gotState != tc.wantState {
					t.Fatalf("hostSafetyState = %q, want %q (must not be reset)", gotState, tc.wantState)
				}
			}
		})
	}
}

func TestRunTextCommandChokepointCancelStopRetiresActivePlan(t *testing.T) {
	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"answers": map[string]any{
				"chunk_status": map[string]any{
					"choice":        "cancel_stop",
					"confidence":    0.95,
					"probabilities": map[string]float64{"cancel_stop": 0.95},
				},
				"action_kind": map[string]any{
					"choice":        "done",
					"confidence":    0.95,
					"probabilities": map[string]float64{"done": 0.95},
				},
				"is_risky":             map[string]any{"noul": 0.01},
				"needs_verbal_answer":  map[string]any{"noul": 0.01},
				"needs_deep_reasoning": map[string]any{"noul": 0.02},
			},
		})
	}))
	defer decSrv.Close()

	var plannerHits atomic.Int32
	genaiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		plannerHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(
			[]byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"Done."}]},"finishReason":"STOP"}]}`),
		)
	}))
	defer genaiSrv.Close()

	t.Setenv("GOOGLE_GEMINI_BASE_URL", genaiSrv.URL)
	t.Setenv("GEMINI_API_KEY", "test-key")
	t.Setenv("GOOGLE_GENAI_USE_VERTEXAI", "false")

	st, err := store.Open(filepath.Join(t.TempDir(), "cancel-stop.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	hub, err := NewHub(HubConfig{
		Store:             st,
		FastHandsOverride: optStr("1"),
		STTShadowOverride: optStr("0"),
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer func() { _ = hub.Close() }()
	hub.decisionsClient = decisions.NewClient(decisions.Config{Endpoint: decSrv.URL, APIKey: "test-key"})
	_, _ = hub.mailbox.Update(1, 1280, 720, makeValidJPEG(t))
	hc := &hostConn{hostID: "cancel-stop-host", platform: "darwin"}
	hub.mu.Lock()
	hub.host = hc
	hub.mu.Unlock()

	if res, err := hub.planner.JSCanvas().RunOneShot(context.Background(), jscanvas.BlockSpec{
		Producer: jscanvas.ProducerPlanner,
		Goal:     "Poll build status",
		Code:     "// PLAN: [watch=2s] Poll build status\n// [ ] Check build\nlog('armed');",
	}); err != nil || !res.OK {
		t.Fatalf("seed watch plan: err=%v res=%+v", err, res)
	}
	if !hub.planner.JSCanvas().DecisionManifest().Active {
		t.Fatal("expected watch plan active before cancel_stop")
	}

	res, err := hub.RunTextCommand(context.Background(), "Stop watching the build", RunCommandOptions{})
	if err != nil {
		t.Fatalf("RunTextCommand(cancel_stop): %v", err)
	}
	if res.Text != "Stopped." {
		t.Fatalf("res.Text = %q, want %q", res.Text, "Stopped.")
	}
	if hub.planner.JSCanvas().DecisionManifest().Active {
		t.Fatal("expected cancel_stop to retire active Canvas watch plan")
	}
	if plannerHits.Load() != 0 {
		t.Fatalf("expected 0 planner calls on cancel_stop, got %d", plannerHits.Load())
	}
}

func TestHandleRunCommandStopAllDuringChokepointReturns200Cancelled(t *testing.T) {
	inChokepoint := make(chan struct{})
	releaseChokepoint := make(chan struct{})
	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-inChokepoint:
		default:
			close(inChokepoint)
		}
		select {
		case <-releaseChokepoint:
		case <-r.Context().Done():
			return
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
					"confidence":    0.95,
					"probabilities": map[string]float64{"escalate_helium": 0.95},
				},
				"is_risky":             map[string]any{"noul": 0.01},
				"needs_verbal_answer":  map[string]any{"noul": 0.01},
				"needs_deep_reasoning": map[string]any{"noul": 0.20},
			},
		})
	}))
	defer decSrv.Close()

	var plannerHits atomic.Int32
	genaiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		plannerHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(
			[]byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"Done."}]},"finishReason":"STOP"}]}`),
		)
	}))
	defer genaiSrv.Close()

	t.Setenv("GOOGLE_GEMINI_BASE_URL", genaiSrv.URL)
	t.Setenv("GEMINI_API_KEY", "test-key")
	t.Setenv("GOOGLE_GENAI_USE_VERTEXAI", "false")

	st, err := store.Open(filepath.Join(t.TempDir(), "http-stop-all.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	hub, err := NewHub(HubConfig{
		Store:             st,
		FastHandsOverride: optStr("1"),
		STTShadowOverride: optStr("0"),
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer func() { _ = hub.Close() }()
	hub.decisionsClient = decisions.NewClient(decisions.Config{Endpoint: decSrv.URL, APIKey: "test-key"})
	_, _ = hub.mailbox.Update(1, 1280, 720, makeValidJPEG(t))
	hub.mu.Lock()
	hub.host = &hostConn{hostID: "http-stop-host", platform: "darwin"}
	hub.mu.Unlock()

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/run", strings.NewReader(`{"text":"Open settings"}`))
	req.Header.Set("Content-Type", "application/json")

	doneCh := make(chan struct{})
	go func() {
		defer close(doneCh)
		hub.handleRunCommand(rec, req)
	}()

	select {
	case <-inChokepoint:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for chokepoint call")
	}
	hub.StopAll("test_stop")
	close(releaseChokepoint)

	select {
	case <-doneCh:
	case <-time.After(3 * time.Second):
		t.Fatal("handleRunCommand did not return after StopAll")
	}

	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/run status = %d, want %d (body=%s)", rec.Code, http.StatusOK, rec.Body.String())
	}
	var resp runCommandResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode runCommandResponse: %v (body=%s)", err, rec.Body.String())
	}
	if !resp.Cancelled || resp.OK {
		t.Fatalf("expected cancelled=true ok=false, got %+v", resp)
	}
	if plannerHits.Load() != 0 {
		t.Fatalf("expected 0 planner calls after StopAll, got %d", plannerHits.Load())
	}
}
