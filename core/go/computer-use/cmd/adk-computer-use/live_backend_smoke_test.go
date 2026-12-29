// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/genai"

	"github.com/google/adk-recipes/core/go/computer-use/internal/decisions"
	"github.com/google/adk-recipes/core/go/computer-use/internal/decisions/clickdriver"
	"github.com/google/adk-recipes/core/go/computer-use/internal/evalstack"
	"github.com/google/adk-recipes/core/go/computer-use/internal/live"
	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/core/go/computer-use/internal/server"
)

const (
	liveBackendSmokeCode        = "SMOKE-7319"
	liveBackendSmokeFixtureHTML = `<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <title>Backend Smoke Fixture</title>
  <style>
    body {
      margin: 0;
      min-height: 100vh;
      display: flex;
      flex-direction: column;
      align-items: center;
      justify-content: center;
      gap: 24px;
      font-family: -apple-system, BlinkMacSystemFont, sans-serif;
      background: #0f172a;
      color: #f8fafc;
    }
    #activate-btn {
      font-size: 28px;
      font-weight: 700;
      padding: 24px 48px;
      border: none;
      border-radius: 12px;
      background: #2563eb;
      color: #ffffff;
      cursor: pointer;
    }
    #status {
      font-size: 26px;
      font-weight: 600;
      min-height: 36px;
      color: #34d399;
    }
  </style>
</head>
<body>
  <h1>Backend Smoke Test</h1>
  <button id="activate-btn" type="button">Activate</button>
  <div id="status" role="status">Ready</div>
  <script>
    window.__smokeState = { clicked: false, clicks: 0, code: "" };
    document.getElementById("activate-btn").addEventListener("click", function () {
      window.__smokeState.clicked = true;
      window.__smokeState.clicks += 1;
      window.__smokeState.code = "SMOKE-7319";
      document.getElementById("status").textContent = "Activated: SMOKE-7319";
    });
  </script>
</body>
</html>`
)

func liveBackendSmokeEnabled() bool {
	return os.Getenv("ADK_COMPUTER_USE_LIVE_EVAL") == "1"
}

func clearSavedAPIKeyForTest(t *testing.T) {
	t.Helper()
	prev := live.SavedAPIKey()
	live.SetSavedAPIKey("")
	t.Cleanup(func() { live.SetSavedAPIKey(prev) })
}

// TestLiveBackendSmokeSkippedWithoutEnv verifies offline gating and dual-backend
// config resolution without making network calls.
func TestLiveBackendSmokeSkippedWithoutEnv(t *testing.T) {
	clearSavedAPIKeyForTest(t)

	t.Run("gate_disabled_by_default", func(t *testing.T) {
		t.Setenv("ADK_COMPUTER_USE_LIVE_EVAL", "")
		if liveBackendSmokeEnabled() {
			t.Fatal("expected liveBackendSmokeEnabled() == false when ADK_COMPUTER_USE_LIVE_EVAL is unset")
		}
		t.Setenv("ADK_COMPUTER_USE_LIVE_EVAL", "0")
		if liveBackendSmokeEnabled() {
			t.Fatal("expected liveBackendSmokeEnabled() == false when ADK_COMPUTER_USE_LIVE_EVAL=0")
		}
		t.Setenv("ADK_COMPUTER_USE_LIVE_EVAL", "1")
		if !liveBackendSmokeEnabled() {
			t.Fatal("expected liveBackendSmokeEnabled() == true when ADK_COMPUTER_USE_LIVE_EVAL=1")
		}
	})

	t.Run("aistudio_resolution", func(t *testing.T) {
		t.Setenv("GEMINI_API_KEY", "test-placeholder-key")
		t.Setenv("GOOGLE_API_KEY", "")
		t.Setenv("GOOGLE_GENAI_USE_VERTEXAI", "false")
		t.Setenv("ADK_COMPUTER_USE_BACKEND", "")
		t.Setenv("ADK_COMPUTER_USE_PROJECT", "")
		t.Setenv("GOOGLE_GEMINI_BASE_URL", "")
		t.Setenv("ADK_COMPUTER_USE_DECISIONS_LOCATION", "")

		settings := protocol.DefaultSettings()
		_, liveCfg, err := live.ResolveLiveConfig(settings)
		if err != nil {
			t.Fatalf("ResolveLiveConfig: %v", err)
		}
		if liveCfg.Backend != genai.BackendGeminiAPI {
			t.Fatalf("live backend = %v, want BackendGeminiAPI", liveCfg.Backend)
		}
		plannerCfg, err := live.ResolvePlannerClientConfig(settings)
		if err != nil {
			t.Fatalf("ResolvePlannerClientConfig: %v", err)
		}
		if plannerCfg.Backend != genai.BackendGeminiAPI {
			t.Fatalf("planner backend = %v, want BackendGeminiAPI", plannerCfg.Backend)
		}
		dec := decisions.NewClient(decisions.Config{})
		if !dec.Enabled() || !strings.Contains(dec.Endpoint(), "generativelanguage.googleapis.com") {
			t.Fatalf("decisions endpoint = %q (enabled=%v), want AI Studio endpoint", dec.Endpoint(), dec.Enabled())
		}
	})

	t.Run("vertex_resolution", func(t *testing.T) {
		t.Setenv("GOOGLE_GENAI_USE_VERTEXAI", "true")
		t.Setenv("GOOGLE_CLOUD_PROJECT", "example-smoke-project")
		t.Setenv("ADK_COMPUTER_USE_BACKEND", "")
		t.Setenv("ADK_COMPUTER_USE_PROJECT", "")
		t.Setenv("ADK_COMPUTER_USE_LOCATION", "")
		t.Setenv("ADK_COMPUTER_USE_PLANNER_LOCATION", "")
		t.Setenv("ADK_COMPUTER_USE_DECISIONS_LOCATION", "")

		settings := protocol.DefaultSettings()
		_, liveCfg, err := live.ResolveLiveConfig(settings)
		if err != nil {
			t.Fatalf("ResolveLiveConfig: %v", err)
		}
		if liveCfg.Backend != genai.BackendVertexAI {
			t.Fatalf("live backend = %v, want BackendVertexAI", liveCfg.Backend)
		}
		if liveCfg.Location != "us" && liveCfg.Location != "eu" {
			t.Fatalf("Vertex Live location = %q, want us or eu", liveCfg.Location)
		}
		plannerCfg, err := live.ResolvePlannerClientConfig(settings)
		if err != nil {
			t.Fatalf("ResolvePlannerClientConfig: %v", err)
		}
		if plannerCfg.Backend != genai.BackendVertexAI || plannerCfg.Location != "global" {
			t.Fatalf("planner config = (%v, %q), want (BackendVertexAI, global)", plannerCfg.Backend, plannerCfg.Location)
		}
		dec := decisions.NewClient(decisions.Config{})
		if !dec.Enabled() || !strings.Contains(dec.Endpoint(), "/locations/global/decisions") {
			t.Fatalf("decisions endpoint = %q (enabled=%v), want Vertex global endpoint", dec.Endpoint(), dec.Enabled())
		}
	})
}

// TestLiveBackendSmokeAIStudio exercises the real 4-model core roster
// (gemini-transcribe-live-1 Live WebSocket, gemini-decision-2 Chokepoint, and
// Planner + JS Canvas + headless Chrome CDP click) against Google AI Studio.
//
// Run with:
//
//	make live-smoke-aistudio
func TestLiveBackendSmokeAIStudio(t *testing.T) {
	if !liveBackendSmokeEnabled() {
		t.Skip("set ADK_COMPUTER_USE_LIVE_EVAL=1 to run TestLiveBackendSmokeAIStudio")
	}
	if strings.TrimSpace(os.Getenv("GEMINI_API_KEY")) == "" {
		t.Skip("GEMINI_API_KEY is unset; export GEMINI_API_KEY or run 'make live-smoke-aistudio'")
	}

	clearSavedAPIKeyForTest(t)
	t.Setenv("GOOGLE_GENAI_USE_VERTEXAI", "false")
	t.Setenv("ADK_COMPUTER_USE_BACKEND", "")
	t.Setenv("ADK_COMPUTER_USE_PROJECT", "")
	t.Setenv("GOOGLE_GEMINI_BASE_URL", "")

	runLiveBackendSmoke(t, "aistudio", genai.BackendGeminiAPI)
}

// TestLiveBackendSmokeVertex exercises the exact same 3-stage full-roster live
// smoke against Vertex AI (us/eu multi-region Live + global Decisions + global
// Planner + headless Chrome CDP click).
//
// Run with:
//
//	make live-smoke-vertex
func TestLiveBackendSmokeVertex(t *testing.T) {
	if !liveBackendSmokeEnabled() {
		t.Skip("set ADK_COMPUTER_USE_LIVE_EVAL=1 to run TestLiveBackendSmokeVertex")
	}
	if strings.TrimSpace(os.Getenv("GOOGLE_CLOUD_PROJECT")) == "" {
		t.Skip("GOOGLE_CLOUD_PROJECT is unset; export GOOGLE_CLOUD_PROJECT or run 'make live-smoke-vertex'")
	}

	clearSavedAPIKeyForTest(t)
	t.Setenv("GOOGLE_GENAI_USE_VERTEXAI", "true")
	t.Setenv("ADK_COMPUTER_USE_BACKEND", "")
	t.Setenv("ADK_COMPUTER_USE_PROJECT", "")
	t.Setenv("GOOGLE_GEMINI_BASE_URL", "")

	runLiveBackendSmoke(t, "vertex", genai.BackendVertexAI)
}

func runLiveBackendSmoke(t *testing.T, label string, wantBackend genai.Backend) {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	settings := protocol.DefaultSettings()
	liveModel, liveCfg, err := live.ResolveLiveConfig(settings)
	if err != nil {
		t.Fatalf("[%s] ResolveLiveConfig: %v", label, err)
	}
	if liveCfg.Backend != wantBackend {
		t.Fatalf("[%s] ResolveLiveConfig backend = %v, want %v", label, liveCfg.Backend, wantBackend)
	}
	if wantBackend == genai.BackendVertexAI {
		loc := strings.ToLower(strings.TrimSpace(liveCfg.Location))
		if loc != "us" && loc != "eu" {
			t.Fatalf("[%s] Vertex Live location = %q, want multi-region us or eu", label, liveCfg.Location)
		}
	}

	plannerCfg, err := live.ResolvePlannerClientConfig(settings)
	if err != nil {
		t.Fatalf("[%s] ResolvePlannerClientConfig: %v", label, err)
	}
	if plannerCfg.Backend != wantBackend {
		t.Fatalf("[%s] ResolvePlannerClientConfig backend = %v, want %v", label, plannerCfg.Backend, wantBackend)
	}
	if wantBackend == genai.BackendVertexAI && strings.TrimSpace(os.Getenv("ADK_COMPUTER_USE_PLANNER_LOCATION")) == "" {
		if !strings.EqualFold(plannerCfg.Location, "global") {
			t.Fatalf("[%s] Vertex Planner location = %q, want global", label, plannerCfg.Location)
		}
	}
	t.Logf("[%s] config: live=%s (loc=%q) planner_loc=%q",
		label, liveModel, liveCfg.Location, plannerCfg.Location)

	// Stage 1: Real gemini-transcribe-live-1 WebSocket connect via ADK Runner.RunLive
	// and the real google.golang.org/genai Live converter (no mock LiveStarter).
	t.Run("stage1_live_websocket", func(t *testing.T) {
		stageCtx, stageCancel := context.WithTimeout(ctx, 20*time.Second)
		defer stageCancel()

		var (
			errMu      sync.Mutex
			earlyErr   error
			closedOnce atomic.Bool
		)
		recordErr := func(e error) {
			if e == nil {
				return
			}
			errMu.Lock()
			if earlyErr == nil {
				earlyErr = e
			}
			errMu.Unlock()
		}

		t0 := time.Now()
		sess, err := live.Start(stageCtx, live.Config{
			Settings: protocol.DefaultSettings,
			OnError:  recordErr,
			OnClosed: func(cerr error) {
				closedOnce.Store(true)
				recordErr(cerr)
			},
		})
		if err != nil {
			t.Fatalf("[%s] stage1 live.Start(%s): %v", label, liveModel, err)
		}
		if !sess.IsTranscribeLive() {
			_ = sess.Close()
			t.Fatalf("[%s] stage1 expected IsTranscribeLive() == true for %q", label, liveModel)
		}

		// Send 100ms of silent 16kHz s16le mono PCM to verify realtime input
		// conversion and open WebSocket delivery.
		if err := sess.SendAudioPCM(make([]byte, 3200)); err != nil {
			_ = sess.Close()
			t.Fatalf("[%s] stage1 SendAudioPCM: %v", label, err)
		}

		select {
		case <-time.After(300 * time.Millisecond):
		case <-stageCtx.Done():
		}

		errMu.Lock()
		gotEarlyErr := earlyErr
		errMu.Unlock()
		if gotEarlyErr != nil {
			_ = sess.Close()
			t.Fatalf("[%s] stage1 live session errored after connect: %v", label, gotEarlyErr)
		}
		if closedOnce.Load() {
			_ = sess.Close()
			t.Fatalf("[%s] stage1 live session closed unexpectedly before Close()", label)
		}

		if err := sess.Close(); err != nil {
			t.Fatalf("[%s] stage1 live session Close: %v", label, err)
		}
		t.Logf("[%s] stage1 ok: %s connected + PCM sent + closed (%dms)",
			label, liveModel, time.Since(t0).Milliseconds())
	})

	// Stage 2: Real gemini-decision-2 Chokepoint classification call.
	t.Run("stage2_decisions_chokepoint", func(t *testing.T) {
		stageCtx, stageCancel := context.WithTimeout(ctx, 15*time.Second)
		defer stageCancel()

		decClient := decisions.NewClient(decisions.Config{})
		if !decClient.Enabled() {
			t.Fatalf("[%s] stage2 decisions.NewClient disabled (endpoint=%q)", label, decClient.Endpoint())
		}
		ep := decClient.Endpoint()
		if wantBackend == genai.BackendVertexAI {
			if !strings.Contains(ep, "aiplatform.googleapis.com") {
				t.Fatalf("[%s] stage2 Decisions endpoint = %q, want Vertex aiplatform.googleapis.com", label, ep)
			}
			if strings.TrimSpace(os.Getenv("ADK_COMPUTER_USE_DECISIONS_LOCATION")) == "" &&
				!strings.Contains(ep, "/locations/global/decisions") {
				t.Fatalf("[%s] stage2 Vertex Decisions endpoint = %q, want /locations/global/decisions", label, ep)
			}
		} else if !strings.Contains(ep, "generativelanguage.googleapis.com") {
			t.Fatalf("[%s] stage2 Decisions endpoint = %q, want AI Studio generativelanguage.googleapis.com", label, ep)
		}

		dec := clickdriver.EvaluateChunkChokepoint(stageCtx, decClient, clickdriver.ChokepointRequest{
			Transcript:    "Click the Activate button",
			ScreenContext: "App: Backend Smoke Fixture",
			Boxes: []clickdriver.Box{
				{ID: "activate-btn", Label: "Activate", Role: "button", X1: 410, Y1: 430, X2: 590, Y2: 550},
				{ID: "reset-btn", Label: "Reset", Role: "button", X1: 80, Y1: 820, X2: 200, Y2: 880},
			},
			FilterAmbient: true,
		})
		if dec.Err != nil {
			t.Fatalf("[%s] stage2 EvaluateChunkChokepoint(%s): %v", label, decClient.Model(), dec.Err)
		}
		if dec.Status != clickdriver.ChunkActNow {
			t.Fatalf("[%s] stage2 chokepoint status = %q (conf=%.2f), want %q",
				label, dec.Status, dec.StatusConf, clickdriver.ChunkActNow)
		}
		if dec.StatusConf <= 0 || dec.InputTokens <= 0 {
			t.Fatalf("[%s] stage2 invalid chokepoint metadata: conf=%.2f input_tokens=%d",
				label, dec.StatusConf, dec.InputTokens)
		}
		t.Logf("[%s] stage2 ok: %s status=%s conf=%.2f action=%s box=%q lat=%.0fms tokens=%d",
			label, decClient.Model(), dec.Status, dec.StatusConf,
			dec.Prediction.Action, dec.Prediction.PickedBoxID, dec.LatencyMs, dec.InputTokens)
	})

	// Stage 3: Real Planner + JS Canvas + isolated ephemeral headless Chrome CDP
	// sandbox clicking a fixture button and returning the revealed status code.
	t.Run("stage3_planner_cdp_click", func(t *testing.T) {
		stageCtx, stageCancel := context.WithTimeout(ctx, 45*time.Second)
		defer stageCancel()

		fixtureSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(liveBackendSmokeFixtureHTML))
		}))
		defer fixtureSrv.Close()

		t0 := time.Now()
		stack, err := evalstack.Start(stageCtx, evalstack.Config{
			TempDir:          t.TempDir(),
			DBName:           fmt.Sprintf("smoke-%s.db", label),
			HostName:         fmt.Sprintf("smoke-%s", label),
			Width:            1280,
			Height:           720,
			WaitInitialFrame: true,
			StartSession:     false,
		})
		if err != nil {
			t.Fatalf("[%s] stage3 evalstack.Start: %v", label, err)
		}
		defer stack.Close()

		if err := stack.NavigateAndSync(stageCtx, fixtureSrv.URL); err != nil {
			t.Fatalf("[%s] stage3 NavigateAndSync: %v", label, err)
		}

		res, err := stack.Hub.RunTextCommand(
			stageCtx,
			"Click the Activate button and reply with the verification code that appears.",
			server.RunCommandOptions{},
		)
		if err != nil {
			t.Fatalf("[%s] stage3 RunTextCommand: %v (res=%+v)", label, err, res)
		}

		clicked := evalstack.WaitUntil(stageCtx, 2*time.Second, func() bool {
			val, evalErr := stack.Host.Eval(stageCtx, "Boolean(window.__smokeState && window.__smokeState.clicked)")
			if evalErr != nil {
				return false
			}
			b, _ := val.(bool)
			return b
		})
		if !clicked {
			t.Fatalf("[%s] stage3 expected #activate-btn DOM click state == true (res=%+v)", label, res)
		}
		if strings.TrimSpace(res.Model) == "" {
			t.Fatalf("[%s] stage3 expected non-empty planner model in TurnResult (res=%+v)", label, res)
		}
		if !strings.Contains(strings.ToUpper(res.Text), "7319") {
			t.Fatalf("[%s] stage3 expected Planner reply to contain %q, got %q (model=%s source=%s)",
				label, liveBackendSmokeCode, res.Text, res.Model, res.Source)
		}

		t.Logf("[%s] stage3 ok: model=%s source=%s steps=%d tools=%v reply=%q (%dms)",
			label, res.Model, res.Source, res.Steps, res.Tools, res.Text, time.Since(t0).Milliseconds())
	})
}
