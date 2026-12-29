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

package live

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"google.golang.org/genai"

	"github.com/google/adk-recipes/core/go/computer-use/internal/decisions"
	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
)

func TestVertexPriorityClientConfigs(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_API_KEY", "")
	t.Setenv("ADK_COMPUTER_USE_BACKEND", BackendVertex)
	t.Setenv("ADK_COMPUTER_USE_SERVICE_TIER", "")

	checkAllResolvers := func(t *testing.T, wantPresent bool) {
		t.Helper()
		settings := protocol.DefaultSettings()
		_, liveCfg, err := ResolveLiveConfig(settings)
		if err != nil {
			t.Fatalf("ResolveLiveConfig: %v", err)
		}
		plannerCfg, err := ResolvePlannerClientConfig(settings)
		if err != nil {
			t.Fatalf("ResolvePlannerClientConfig: %v", err)
		}
		transcribeCfg, err := ResolveTranscribeClientConfig(settings)
		if err != nil {
			t.Fatalf("ResolveTranscribeClientConfig: %v", err)
		}
		// Live and Transcribe models are not on the Priority PayGo list: never send headers.
		cases := []struct {
			name     string
			cfg      *genai.ClientConfig
			eligible bool
		}{
			{"live", liveCfg, false},
			{"planner", plannerCfg, true},
			{"transcribe", transcribeCfg, false},
		}
		for _, tc := range cases {
			reqType := tc.cfg.HTTPOptions.Headers.Get(decisions.VertexPriorityRequestTypeHeader)
			sharedType := tc.cfg.HTTPOptions.Headers.Get(decisions.VertexPrioritySharedRequestTypeHeader)
			if wantPresent && tc.eligible {
				if reqType != decisions.VertexPriorityRequestTypeValue ||
					sharedType != decisions.VertexPrioritySharedRequestTypeValue {
					t.Fatalf("%s: got headers (%q, %q), want (%q, %q)", tc.name, reqType, sharedType,
						decisions.VertexPriorityRequestTypeValue, decisions.VertexPrioritySharedRequestTypeValue)
				}
			} else {
				if reqType != "" || sharedType != "" {
					t.Fatalf("%s: expected no priority headers, got (%q, %q)", tc.name, reqType, sharedType)
				}
			}
		}
	}

	// Default (unset) and enabled ("1", "TRUE"): present only on the planner (generation) resolver; service_tier stays empty.
	for _, envVal := range []string{"", "1", "TRUE"} {
		t.Setenv(decisions.VertexPriorityEnv, envVal)
		checkAllResolvers(t, true)
		if tier := serviceTierForModel(DefaultFastModel); tier != "" {
			t.Fatalf("serviceTierForModel(%s) = %q on Vertex, want empty", DefaultFastModel, tier)
		}
	}

	// Explicitly disabled ("0", "false", "off", "no"): absent on all Vertex resolvers.
	for _, envVal := range []string{"0", "false", "off", "no"} {
		t.Setenv(decisions.VertexPriorityEnv, envVal)
		checkAllResolvers(t, false)
	}

	// Merging preserves caller's existing HTTPOptions.Headers without mutating caller map.
	t.Setenv(decisions.VertexPriorityEnv, "")
	origHeaders := http.Header{"X-Goog-User-Project": []string{"quota-proj"}}
	origCfg := &genai.ClientConfig{
		Backend:     genai.BackendVertexAI,
		Project:     "test-proj",
		Location:    "global",
		HTTPOptions: genai.HTTPOptions{Headers: origHeaders},
	}
	mergedCfg := ApplyVertexPriorityClientConfig(origCfg)
	if mergedCfg.HTTPOptions.Headers.Get("X-Goog-User-Project") != "quota-proj" ||
		mergedCfg.HTTPOptions.Headers.Get(
			decisions.VertexPriorityRequestTypeHeader,
		) != decisions.VertexPriorityRequestTypeValue ||
		mergedCfg.HTTPOptions.Headers.Get(
			decisions.VertexPrioritySharedRequestTypeHeader,
		) != decisions.VertexPrioritySharedRequestTypeValue {
		t.Fatalf("merged headers = %v", mergedCfg.HTTPOptions.Headers)
	}
	if origHeaders.Get(decisions.VertexPriorityRequestTypeHeader) != "" {
		t.Fatalf("ApplyVertexPriorityClientConfig mutated caller headers: %v", origHeaders)
	}

	// AI Studio backend: never attach Vertex priority headers even when env is set.
	t.Setenv("GEMINI_API_KEY", "test-aistudio-key")
	t.Setenv("ADK_COMPUTER_USE_BACKEND", BackendAIStudio)
	t.Setenv(decisions.VertexPriorityEnv, "1")
	checkAllResolvers(t, false)
}

func TestVertexPriorityHeadersGenAIClientWire(t *testing.T) {
	var mu sync.Mutex
	var lastHeaders http.Header
	var lastBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		mu.Lock()
		lastHeaders = r.Header.Clone()
		lastBody = body
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]}}]}`))
	}))
	defer srv.Close()

	takeWire := func() (http.Header, map[string]any) {
		mu.Lock()
		defer mu.Unlock()
		h := lastHeaders
		b := lastBody
		lastHeaders = nil
		lastBody = nil
		return h, b
	}

	callGenerate := func(t *testing.T, cc *genai.ClientConfig) (http.Header, map[string]any) {
		t.Helper()
		cc.HTTPOptions.BaseURL = srv.URL
		cc.HTTPClient = srv.Client()
		client, err := genai.NewClient(context.Background(), cc)
		if err != nil {
			t.Fatalf("genai.NewClient: %v", err)
		}
		if _, err := client.Models.GenerateContent(
			context.Background(),
			DefaultFastModel,
			genai.Text("ping"),
			&genai.GenerateContentConfig{ServiceTier: serviceTierForModel(DefaultFastModel)},
		); err != nil {
			t.Fatalf("GenerateContent: %v", err)
		}
		return takeWire()
	}

	// 1. Vertex mode + default (ADK_COMPUTER_USE_VERTEX_PRIORITY unset): both headers arrive on the wire
	//    alongside existing HTTPOptions.Headers (e.g. X-Goog-User-Project), and serviceTier is omitted.
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_API_KEY", "")
	t.Setenv("ADK_COMPUTER_USE_BACKEND", BackendVertex)
	t.Setenv(decisions.VertexPriorityEnv, "")
	t.Setenv(decisions.ServiceTierEnv, "")

	cc, err := ResolvePlannerClientConfig(protocol.DefaultSettings())
	if err != nil {
		t.Fatalf("ResolvePlannerClientConfig(vertex, default): %v", err)
	}
	if cc.HTTPOptions.Headers == nil {
		cc.HTTPOptions.Headers = http.Header{}
	}
	cc.HTTPOptions.Headers.Set("X-Goog-User-Project", "quota-proj")
	h, body := callGenerate(t, cc)
	if h.Get(decisions.VertexPriorityRequestTypeHeader) != decisions.VertexPriorityRequestTypeValue {
		t.Fatalf("wire %s = %q, want %q", decisions.VertexPriorityRequestTypeHeader,
			h.Get(decisions.VertexPriorityRequestTypeHeader), decisions.VertexPriorityRequestTypeValue)
	}
	if h.Get(decisions.VertexPrioritySharedRequestTypeHeader) != decisions.VertexPrioritySharedRequestTypeValue {
		t.Fatalf("wire %s = %q, want %q", decisions.VertexPrioritySharedRequestTypeHeader,
			h.Get(decisions.VertexPrioritySharedRequestTypeHeader), decisions.VertexPrioritySharedRequestTypeValue)
	}
	if h.Get("X-Goog-User-Project") != "quota-proj" {
		t.Fatalf("wire X-Goog-User-Project = %q, want quota-proj", h.Get("X-Goog-User-Project"))
	}
	if _, hasTier := body["serviceTier"]; hasTier {
		t.Fatalf("vertex wire request must omit serviceTier, got %v", body["serviceTier"])
	}

	// 2. Vertex mode + ADK_COMPUTER_USE_VERTEX_PRIORITY=0: both headers absent on the wire.
	t.Setenv(decisions.VertexPriorityEnv, "0")
	ccDisabled, err := ResolvePlannerClientConfig(protocol.DefaultSettings())
	if err != nil {
		t.Fatalf("ResolvePlannerClientConfig(vertex, disabled): %v", err)
	}
	hDisabled, _ := callGenerate(t, ccDisabled)
	if hDisabled.Get(decisions.VertexPriorityRequestTypeHeader) != "" ||
		hDisabled.Get(decisions.VertexPrioritySharedRequestTypeHeader) != "" {
		t.Fatalf("expected priority headers absent when disabled, got %v", hDisabled)
	}

	// 3. AI Studio mode + default priority: Vertex headers absent, serviceTier="priority" present.
	t.Setenv("GEMINI_API_KEY", "test-aistudio-key")
	t.Setenv("ADK_COMPUTER_USE_BACKEND", BackendAIStudio)
	t.Setenv(decisions.VertexPriorityEnv, "")
	t.Setenv(decisions.ServiceTierEnv, "")
	ccAI, err := ResolvePlannerClientConfig(protocol.DefaultSettings())
	if err != nil {
		t.Fatalf("ResolvePlannerClientConfig(aistudio, default): %v", err)
	}
	hAI, bodyAI := callGenerate(t, ccAI)
	if hAI.Get(decisions.VertexPriorityRequestTypeHeader) != "" ||
		hAI.Get(decisions.VertexPrioritySharedRequestTypeHeader) != "" {
		t.Fatalf("AI Studio client must not send Vertex priority headers, got %v", hAI)
	}
	if bodyAI["serviceTier"] != "priority" {
		t.Fatalf("AI Studio default wire serviceTier = %v, want priority", bodyAI["serviceTier"])
	}

	// 4. AI Studio mode + ADK_COMPUTER_USE_SERVICE_TIER=0: serviceTier omitted.
	t.Setenv(decisions.ServiceTierEnv, "0")
	ccAIOff, err := ResolvePlannerClientConfig(protocol.DefaultSettings())
	if err != nil {
		t.Fatalf("ResolvePlannerClientConfig(aistudio, off): %v", err)
	}
	_, bodyAIOff := callGenerate(t, ccAIOff)
	if _, hasTier := bodyAIOff["serviceTier"]; hasTier {
		t.Fatalf("AI Studio opt-out wire request still included serviceTier: %v", bodyAIOff["serviceTier"])
	}
}

func TestIsVertexBackendEnvAPIKeyOnly(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "test-aistudio-key")
	t.Setenv("GOOGLE_API_KEY", "")
	t.Setenv("ADK_COMPUTER_USE_BACKEND", "")
	t.Setenv("ADK_COMPUTER_USE_PROJECT", "")
	t.Setenv("GOOGLE_GENAI_USE_VERTEXAI", "")
	t.Setenv("GOOGLE_CLOUD_PROJECT", "")
	t.Setenv("ADK_COMPUTER_USE_SERVICE_TIER", "")

	if isVertexBackendEnv() {
		t.Fatal("isVertexBackendEnv() = true with only GEMINI_API_KEY set, want false")
	}
	if got := serviceTierForModel("gemini-3.5-flash-lite"); got != genai.ServiceTierPriority {
		t.Fatalf(
			"serviceTierForModel(gemini-3.5-flash-lite) = %q with only GEMINI_API_KEY set, want %q",
			got,
			genai.ServiceTierPriority,
		)
	}

	// Ambient GOOGLE_CLOUD_PROJECT must still default to AI Studio when GEMINI_API_KEY is set.
	t.Setenv("GOOGLE_CLOUD_PROJECT", "ambient-project")
	if isVertexBackendEnv() {
		t.Fatal("isVertexBackendEnv() = true with GEMINI_API_KEY and ambient GOOGLE_CLOUD_PROJECT, want false")
	}

	// Explicit Vertex opt-in returns true and suppresses serviceTier even when ADK_COMPUTER_USE_SERVICE_TIER is set.
	t.Setenv("GOOGLE_GENAI_USE_VERTEXAI", "true")
	if !isVertexBackendEnv() {
		t.Fatal("isVertexBackendEnv() = false with GOOGLE_GENAI_USE_VERTEXAI=true, want true")
	}
	for _, tierEnv := range []string{"", "priority", "standard", "flex"} {
		t.Setenv(decisions.ServiceTierEnv, tierEnv)
		if got := serviceTierForModel(DefaultComplexModel); got != "" {
			t.Fatalf("serviceTierForModel on Vertex with SERVICE_TIER=%q = %q, want empty", tierEnv, got)
		}
	}

	// Settings.Project with GEMINI_API_KEY resolves to Vertex and must omit serviceTier.
	t.Setenv("GOOGLE_GENAI_USE_VERTEXAI", "")
	t.Setenv("GOOGLE_CLOUD_PROJECT", "")
	t.Setenv(decisions.ServiceTierEnv, "priority")
	sWithProj := protocol.DefaultSettings()
	sWithProj.Project = "settings-vertex-proj"
	if got := serviceTierForSettings(sWithProj); got != "" {
		t.Fatalf("serviceTierForSettings(Settings.Project) = %q, want empty", got)
	}
	p := NewPlanner(Config{
		Settings: func() protocol.Settings { return sWithProj },
	})
	if got := p.serviceTierForModel(DefaultComplexModel); got != "" {
		t.Fatalf("Planner.serviceTierForModel(Settings.Project) = %q, want empty", got)
	}
}

func TestTranscribePCM16kExcludesVertexPriorityAndUsesPriorityOnFallback(t *testing.T) {
	type capturedReq struct {
		path    string
		headers http.Header
		body    map[string]any
	}
	var mu sync.Mutex
	var reqs []capturedReq
	failTranscribe := false

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		mu.Lock()
		reqs = append(reqs, capturedReq{path: r.URL.Path, headers: r.Header.Clone(), body: body})
		shouldFail := failTranscribe && strings.Contains(r.URL.Path, "gemini-transcribe-1")
		mu.Unlock()
		if shouldFail {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"code":503,"message":"unavailable"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"open chrome"}]}}]}`))
	}))
	defer srv.Close()

	pcm := make([]byte, 3200) // 100ms of silence

	// 1. Vertex mode: gemini-transcribe-1 uses ResolveTranscribeClientConfig (us, NO priority headers),
	//    and on 503 falls back to gemini-helium using planner client (global, WITH priority headers, NO serviceTier).
	t.Run("vertex", func(t *testing.T) {
		t.Setenv("GEMINI_API_KEY", "")
		t.Setenv("GOOGLE_API_KEY", "")
		t.Setenv("ADK_COMPUTER_USE_BACKEND", BackendVertex)
		t.Setenv("GOOGLE_CLOUD_PROJECT", "test-vertex-proj")
		t.Setenv(decisions.VertexPriorityEnv, "")
		t.Setenv(decisions.ServiceTierEnv, "priority")

		trCfg, err := ResolveTranscribeClientConfig(protocol.DefaultSettings())
		if err != nil {
			t.Fatalf("ResolveTranscribeClientConfig: %v", err)
		}
		trCfg.HTTPOptions.BaseURL = srv.URL
		trCfg.HTTPClient = srv.Client()
		trClient, err := NewGenAIClient(context.Background(), trCfg)
		if err != nil {
			t.Fatalf("NewGenAIClient(transcribe): %v", err)
		}

		plCfg, err := ResolvePlannerClientConfig(protocol.DefaultSettings())
		if err != nil {
			t.Fatalf("ResolvePlannerClientConfig: %v", err)
		}
		plCfg.HTTPOptions.BaseURL = srv.URL
		plCfg.HTTPClient = srv.Client()
		plClient, err := NewGenAIClient(context.Background(), plCfg)
		if err != nil {
			t.Fatalf("NewGenAIClient(planner): %v", err)
		}

		p := NewPlanner(Config{})
		p.transcribeClient = trClient
		p.client = plClient
		p.lanePool[0] = plClient

		mu.Lock()
		reqs = nil
		failTranscribe = true
		mu.Unlock()

		text, err := p.TranscribePCM16k(context.Background(), pcm)
		if err != nil {
			t.Fatalf("TranscribePCM16k(vertex failover): %v", err)
		}
		if text != "open chrome" {
			t.Fatalf("transcript = %q, want %q", text, "open chrome")
		}
		mu.Lock()
		got := append([]capturedReq(nil), reqs...)
		mu.Unlock()
		if len(got) != 2 {
			t.Fatalf("captured %d requests, want 2 (transcribe + helium fallback)", len(got))
		}
		// Request 0: gemini-transcribe-1 on us, NO Vertex Priority headers, NO serviceTier.
		if !strings.Contains(got[0].path, "/locations/us/") || !strings.Contains(got[0].path, "gemini-transcribe-1") {
			t.Fatalf("transcribe path = %q, want /locations/us/...gemini-transcribe-1", got[0].path)
		}
		if got[0].headers.Get(decisions.VertexPriorityRequestTypeHeader) != "" ||
			got[0].headers.Get(decisions.VertexPrioritySharedRequestTypeHeader) != "" {
			t.Fatalf("gemini-transcribe-1 must not receive Vertex priority headers: %v", got[0].headers)
		}
		if _, hasTier := got[0].body["serviceTier"]; hasTier {
			t.Fatalf("gemini-transcribe-1 must not receive serviceTier: %v", got[0].body["serviceTier"])
		}
		// Request 1: gemini-helium fallback on global, WITH Vertex Priority headers, NO serviceTier.
		if !strings.Contains(got[1].path, "/locations/global/") || !strings.Contains(got[1].path, "gemini-helium") {
			t.Fatalf("fallback path = %q, want /locations/global/...gemini-helium", got[1].path)
		}
		if got[1].headers.Get(decisions.VertexPriorityRequestTypeHeader) != decisions.VertexPriorityRequestTypeValue ||
			got[1].headers.Get(decisions.VertexPrioritySharedRequestTypeHeader) != decisions.VertexPrioritySharedRequestTypeValue {
			t.Fatalf("gemini-helium fallback missing Vertex priority headers: %v", got[1].headers)
		}
		if _, hasTier := got[1].body["serviceTier"]; hasTier {
			t.Fatalf("Vertex gemini-helium fallback must not receive serviceTier: %v", got[1].body["serviceTier"])
		}
	})

	// 2. AI Studio mode: gemini-transcribe-1 omits serviceTier; gemini-helium fallback sends serviceTier="priority".
	t.Run("aistudio", func(t *testing.T) {
		t.Setenv("GEMINI_API_KEY", "test-aistudio-key")
		t.Setenv("ADK_COMPUTER_USE_BACKEND", BackendAIStudio)
		t.Setenv(decisions.ServiceTierEnv, "")

		trCfg, err := ResolveTranscribeClientConfig(protocol.DefaultSettings())
		if err != nil {
			t.Fatalf("ResolveTranscribeClientConfig: %v", err)
		}
		trCfg.HTTPOptions.BaseURL = srv.URL
		trCfg.HTTPClient = srv.Client()
		trClient, err := NewGenAIClient(context.Background(), trCfg)
		if err != nil {
			t.Fatalf("NewGenAIClient(transcribe): %v", err)
		}

		plCfg, err := ResolvePlannerClientConfig(protocol.DefaultSettings())
		if err != nil {
			t.Fatalf("ResolvePlannerClientConfig: %v", err)
		}
		plCfg.HTTPOptions.BaseURL = srv.URL
		plCfg.HTTPClient = srv.Client()
		plClient, err := NewGenAIClient(context.Background(), plCfg)
		if err != nil {
			t.Fatalf("NewGenAIClient(planner): %v", err)
		}

		p := NewPlanner(Config{})
		p.transcribeClient = trClient
		p.client = plClient
		p.lanePool[0] = plClient

		mu.Lock()
		reqs = nil
		failTranscribe = true
		mu.Unlock()

		text, err := p.TranscribePCM16k(context.Background(), pcm)
		if err != nil {
			t.Fatalf("TranscribePCM16k(aistudio failover): %v", err)
		}
		if text != "open chrome" {
			t.Fatalf("transcript = %q, want %q", text, "open chrome")
		}
		mu.Lock()
		got := append([]capturedReq(nil), reqs...)
		mu.Unlock()
		if len(got) != 2 {
			t.Fatalf("captured %d requests, want 2", len(got))
		}
		if _, hasTier := got[0].body["serviceTier"]; hasTier {
			t.Fatalf("AI Studio gemini-transcribe-1 must omit serviceTier: %v", got[0].body["serviceTier"])
		}
		if got[1].body["serviceTier"] != "priority" {
			t.Fatalf("AI Studio gemini-helium fallback serviceTier = %v, want priority", got[1].body["serviceTier"])
		}
	})
}

func TestMemoryDistillAndPrecisionLocatePriorityWire(t *testing.T) {
	var mu sync.Mutex
	var lastHeaders http.Header
	var lastBody map[string]any
	respText := "- Prefer Chrome"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		mu.Lock()
		lastHeaders = r.Header.Clone()
		lastBody = body
		txt := respText
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		b, _ := json.Marshal(map[string]any{
			"candidates": []map[string]any{{
				"finishReason": "STOP",
				"content":      map[string]any{"role": "model", "parts": []map[string]any{{"text": txt}}},
			}},
		})
		_, _ = w.Write(b)
	}))
	defer srv.Close()

	take := func() (http.Header, map[string]any) {
		mu.Lock()
		defer mu.Unlock()
		return lastHeaders, lastBody
	}

	// 1. DistillSessionMemory on AI Studio (default priority + opt-out) and Vertex (headers, no serviceTier).
	t.Run("memory_distill", func(t *testing.T) {
		t.Setenv("GEMINI_API_KEY", "test-aistudio-key")
		t.Setenv("ADK_COMPUTER_USE_BACKEND", BackendAIStudio)
		t.Setenv(decisions.ServiceTierEnv, "")

		aiCfg, err := ResolvePlannerClientConfig(protocol.DefaultSettings())
		if err != nil {
			t.Fatalf("ResolvePlannerClientConfig(ai): %v", err)
		}
		aiCfg.HTTPOptions.BaseURL = srv.URL
		aiCfg.HTTPClient = srv.Client()
		aiClient, err := NewGenAIClient(context.Background(), aiCfg)
		if err != nil {
			t.Fatalf("NewGenAIClient(ai): %v", err)
		}
		if _, _, err := DistillSessionMemory(context.Background(), aiClient, FlashLiteMiddleModel, "", []string{"Use Chrome", "Always dark mode"}); err != nil {
			t.Fatalf("DistillSessionMemory(ai): %v", err)
		}
		h, body := take()
		if body["serviceTier"] != "priority" {
			t.Fatalf("DistillSessionMemory(ai) serviceTier = %v, want priority", body["serviceTier"])
		}
		if h.Get(decisions.VertexPrioritySharedRequestTypeHeader) != "" {
			t.Fatalf("DistillSessionMemory(ai) sent Vertex priority headers: %v", h)
		}

		t.Setenv("GEMINI_API_KEY", "")
		t.Setenv("ADK_COMPUTER_USE_BACKEND", BackendVertex)
		t.Setenv("GOOGLE_CLOUD_PROJECT", "test-vertex-proj")
		t.Setenv(decisions.VertexPriorityEnv, "")
		t.Setenv(decisions.ServiceTierEnv, "priority")

		vCfg, err := ResolvePlannerClientConfig(protocol.DefaultSettings())
		if err != nil {
			t.Fatalf("ResolvePlannerClientConfig(vertex): %v", err)
		}
		vCfg.HTTPOptions.BaseURL = srv.URL
		vCfg.HTTPClient = srv.Client()
		vClient, err := NewGenAIClient(context.Background(), vCfg)
		if err != nil {
			t.Fatalf("NewGenAIClient(vertex): %v", err)
		}
		if _, _, err := DistillSessionMemory(context.Background(), vClient, FlashLiteMiddleModel, "", []string{"Use Chrome", "Always dark mode"}); err != nil {
			t.Fatalf("DistillSessionMemory(vertex): %v", err)
		}
		h, body = take()
		if _, hasTier := body["serviceTier"]; hasTier {
			t.Fatalf("DistillSessionMemory(vertex) must omit serviceTier: %v", body["serviceTier"])
		}
		if h.Get(decisions.VertexPrioritySharedRequestTypeHeader) != decisions.VertexPrioritySharedRequestTypeValue {
			t.Fatalf("DistillSessionMemory(vertex) missing priority header: %v", h)
		}
	})

	// 2. PrecisionLocateWithROI on AI Studio and Vertex (including Settings.Project override).
	t.Run("precision_locate", func(t *testing.T) {
		mu.Lock()
		respText = `{"x":500,"y":500}`
		mu.Unlock()

		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 320, 180, makeTestJPEG(t, 320, 180, 128))

		t.Setenv("GEMINI_API_KEY", "test-aistudio-key")
		t.Setenv("ADK_COMPUTER_USE_BACKEND", BackendAIStudio)
		t.Setenv(decisions.ServiceTierEnv, "")

		aiCfg, err := ResolvePlannerClientConfig(protocol.DefaultSettings())
		if err != nil {
			t.Fatalf("ResolvePlannerClientConfig(ai): %v", err)
		}
		aiCfg.HTTPOptions.BaseURL = srv.URL
		aiCfg.HTTPClient = srv.Client()
		aiClient, err := NewGenAIClient(context.Background(), aiCfg)
		if err != nil {
			t.Fatalf("NewGenAIClient(ai): %v", err)
		}
		sAI := &Session{cfg: Config{Mailbox: mb, Settings: protocol.DefaultSettings}, plannerClient: aiClient, plannerReady: true}
		if _, err := sAI.PrecisionLocateWithROI(context.Background(), "Search button", nil); err != nil {
			t.Fatalf("PrecisionLocateWithROI(ai): %v", err)
		}
		h, body := take()
		if body["serviceTier"] != "priority" {
			t.Fatalf("PrecisionLocateWithROI(ai) serviceTier = %v, want priority", body["serviceTier"])
		}
		if h.Get(decisions.VertexPrioritySharedRequestTypeHeader) != "" {
			t.Fatalf("PrecisionLocateWithROI(ai) sent Vertex priority headers: %v", h)
		}

		// Vertex via Settings.Project even with GEMINI_API_KEY + SERVICE_TIER=priority set.
		t.Setenv("ADK_COMPUTER_USE_BACKEND", "")
		t.Setenv(decisions.VertexPriorityEnv, "")
		t.Setenv(decisions.ServiceTierEnv, "priority")
		sProj := protocol.DefaultSettings()
		sProj.Project = "settings-vertex-proj"
		vCfg, err := ResolvePlannerClientConfig(sProj)
		if err != nil {
			t.Fatalf("ResolvePlannerClientConfig(settings vertex): %v", err)
		}
		vCfg.HTTPOptions.BaseURL = srv.URL
		vCfg.HTTPClient = srv.Client()
		vClient, err := NewGenAIClient(context.Background(), vCfg)
		if err != nil {
			t.Fatalf("NewGenAIClient(settings vertex): %v", err)
		}
		sV := &Session{
			cfg: Config{
				Mailbox:  mb,
				Settings: func() protocol.Settings { return sProj },
			},
			plannerClient: vClient,
			plannerReady:  true,
		}
		if _, err := sV.PrecisionLocateWithROI(context.Background(), "Search button", nil); err != nil {
			t.Fatalf("PrecisionLocateWithROI(vertex): %v", err)
		}
		h, body = take()
		if _, hasTier := body["serviceTier"]; hasTier {
			t.Fatalf("PrecisionLocateWithROI(vertex) must omit serviceTier: %v", body["serviceTier"])
		}
		if h.Get(decisions.VertexPrioritySharedRequestTypeHeader) != decisions.VertexPrioritySharedRequestTypeValue {
			t.Fatalf("PrecisionLocateWithROI(vertex) missing Vertex priority header: %v", h)
		}
	})
}
