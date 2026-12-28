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
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"google.golang.org/genai"

	"github.com/google/adk-recipes/contrib/go/computer-use/internal/decisions"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/protocol"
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

	// Unset: absent on all Vertex resolvers.
	t.Setenv(decisions.VertexPriorityEnv, "")
	checkAllResolvers(t, false)

	// Enabled ("1" and "TRUE"): present only on the planner (generation) resolver; service_tier stays empty.
	for _, envVal := range []string{"1", "TRUE"} {
		t.Setenv(decisions.VertexPriorityEnv, envVal)
		checkAllResolvers(t, true)
		if tier := serviceTierForModel(DefaultFastModel); tier != "" {
			t.Fatalf("serviceTierForModel(%s) = %q on Vertex, want empty", DefaultFastModel, tier)
		}
	}

	// Merging preserves caller's existing HTTPOptions.Headers without mutating caller map.
	t.Setenv(decisions.VertexPriorityEnv, "1")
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
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		lastHeaders = r.Header.Clone()
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]}}]}`))
	}))
	defer srv.Close()

	takeHeaders := func() http.Header {
		mu.Lock()
		defer mu.Unlock()
		h := lastHeaders
		lastHeaders = nil
		return h
	}

	callGenerate := func(t *testing.T, cc *genai.ClientConfig) http.Header {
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
			nil,
		); err != nil {
			t.Fatalf("GenerateContent: %v", err)
		}
		return takeHeaders()
	}

	// 1. Vertex mode + ADK_COMPUTER_USE_VERTEX_PRIORITY=1: both headers arrive on the wire
	//    alongside existing HTTPOptions.Headers (e.g. X-Goog-User-Project).
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_API_KEY", "")
	t.Setenv("ADK_COMPUTER_USE_BACKEND", BackendVertex)
	t.Setenv(decisions.VertexPriorityEnv, "1")

	cc, err := ResolvePlannerClientConfig(protocol.DefaultSettings())
	if err != nil {
		t.Fatalf("ResolvePlannerClientConfig(vertex, priority=1): %v", err)
	}
	if cc.HTTPOptions.Headers == nil {
		cc.HTTPOptions.Headers = http.Header{}
	}
	cc.HTTPOptions.Headers.Set("X-Goog-User-Project", "quota-proj")
	h := callGenerate(t, cc)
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

	// 2. Vertex mode + ADK_COMPUTER_USE_VERTEX_PRIORITY unset: both headers absent on the wire.
	t.Setenv(decisions.VertexPriorityEnv, "")
	ccUnset, err := ResolvePlannerClientConfig(protocol.DefaultSettings())
	if err != nil {
		t.Fatalf("ResolvePlannerClientConfig(vertex, unset): %v", err)
	}
	hUnset := callGenerate(t, ccUnset)
	if hUnset.Get(decisions.VertexPriorityRequestTypeHeader) != "" ||
		hUnset.Get(decisions.VertexPrioritySharedRequestTypeHeader) != "" {
		t.Fatalf("expected priority headers absent when unset, got %v", hUnset)
	}

	// 3. AI Studio mode + ADK_COMPUTER_USE_VERTEX_PRIORITY=1: both headers absent on the wire.
	t.Setenv("GEMINI_API_KEY", "test-aistudio-key")
	t.Setenv("ADK_COMPUTER_USE_BACKEND", BackendAIStudio)
	t.Setenv(decisions.VertexPriorityEnv, "1")
	ccAI, err := ResolvePlannerClientConfig(protocol.DefaultSettings())
	if err != nil {
		t.Fatalf("ResolvePlannerClientConfig(aistudio, priority=1): %v", err)
	}
	hAI := callGenerate(t, ccAI)
	if hAI.Get(decisions.VertexPriorityRequestTypeHeader) != "" ||
		hAI.Get(decisions.VertexPrioritySharedRequestTypeHeader) != "" {
		t.Fatalf("AI Studio client must not send Vertex priority headers, got %v", hAI)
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

	// Explicit Vertex opt-in returns true.
	t.Setenv("GOOGLE_GENAI_USE_VERTEXAI", "true")
	if !isVertexBackendEnv() {
		t.Fatal("isVertexBackendEnv() = false with GOOGLE_GENAI_USE_VERTEXAI=true, want true")
	}
}
