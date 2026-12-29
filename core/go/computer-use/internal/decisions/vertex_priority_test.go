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

package decisions

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"golang.org/x/oauth2"
)

func TestVertexPriorityHeadersHelper(t *testing.T) {
	disabledVals := []string{"0", "false", "FALSE", "False", "off", "OFF", "no", "NO", "none", "NONE", " 0 ", " off "}
	for _, val := range disabledVals {
		t.Run("disabled_"+val, func(t *testing.T) {
			t.Setenv(VertexPriorityEnv, val)
			if VertexPriorityEnabled() {
				t.Fatalf("VertexPriorityEnabled() = true for %q, want false", val)
			}
			if got := VertexPriorityHeaders(true); got != nil {
				t.Fatalf("VertexPriorityHeaders(true) = %v, want nil", got)
			}
			if got := VertexPriorityHeaders(false); got != nil {
				t.Fatalf("VertexPriorityHeaders(false) = %v, want nil", got)
			}
			existing := http.Header{"X-Existing": []string{"keep"}}
			merged := MergeVertexPriorityHeaders(existing, true)
			if merged.Get("X-Existing") != "keep" ||
				merged.Get(VertexPriorityRequestTypeHeader) != "" ||
				merged.Get(VertexPrioritySharedRequestTypeHeader) != "" {
				t.Fatalf("unexpected headers when disabled: %v", merged)
			}
		})
	}

	enabledVals := []string{"", "1", "true", "TRUE", "True", "on", "yes", " 1 ", " True "}
	for _, val := range enabledVals {
		t.Run("enabled_"+val, func(t *testing.T) {
			t.Setenv(VertexPriorityEnv, val)
			if !VertexPriorityEnabled() {
				t.Fatalf("VertexPriorityEnabled() = false for %q, want true", val)
			}
			got := VertexPriorityHeaders(true)
			if got.Get(VertexPriorityRequestTypeHeader) != VertexPriorityRequestTypeValue {
				t.Fatalf(
					"%s = %q, want %q",
					VertexPriorityRequestTypeHeader,
					got.Get(VertexPriorityRequestTypeHeader),
					VertexPriorityRequestTypeValue,
				)
			}
			if got.Get(VertexPrioritySharedRequestTypeHeader) != VertexPrioritySharedRequestTypeValue {
				t.Fatalf(
					"%s = %q, want %q",
					VertexPrioritySharedRequestTypeHeader,
					got.Get(VertexPrioritySharedRequestTypeHeader),
					VertexPrioritySharedRequestTypeValue,
				)
			}
			// AI Studio backend must never receive Vertex priority headers.
			if aiStudio := VertexPriorityHeaders(false); aiStudio != nil {
				t.Fatalf("VertexPriorityHeaders(false) = %v, want nil", aiStudio)
			}
			aiDst := http.Header{"X-Existing": []string{"keep"}}
			MergeVertexPriorityHeaders(aiDst, false)
			if aiDst.Get(VertexPriorityRequestTypeHeader) != "" ||
				aiDst.Get(VertexPrioritySharedRequestTypeHeader) != "" {
				t.Fatalf("AI Studio merge unexpectedly attached priority headers: %v", aiDst)
			}
			// Merging into existing Vertex headers preserves existing entries.
			vertexDst := http.Header{"X-Goog-User-Project": []string{"quota-proj"}}
			merged := MergeVertexPriorityHeaders(vertexDst, true)
			if merged.Get("X-Goog-User-Project") != "quota-proj" ||
				merged.Get(VertexPriorityRequestTypeHeader) != VertexPriorityRequestTypeValue ||
				merged.Get(VertexPrioritySharedRequestTypeHeader) != VertexPrioritySharedRequestTypeValue {
				t.Fatalf("unexpected merged headers: %v", merged)
			}
		})
	}

	// Link-time defaultVertexPriority="0" disables when env is unset, and env="1" overrides it.
	prevDefault := defaultVertexPriority
	t.Cleanup(func() { defaultVertexPriority = prevDefault })
	defaultVertexPriority = "0"
	t.Setenv(VertexPriorityEnv, "")
	if VertexPriorityEnabled() {
		t.Fatal("VertexPriorityEnabled() = true with defaultVertexPriority=0 and unset env, want false")
	}
	t.Setenv(VertexPriorityEnv, "1")
	if !VertexPriorityEnabled() {
		t.Fatal("VertexPriorityEnabled() = false with defaultVertexPriority=0 and env=1, want true")
	}
}

func TestResolveServiceTierName(t *testing.T) {
	cases := []struct {
		env  string
		want string
	}{
		{"", "priority"},
		{"priority", "priority"},
		{"PRIORITY", "priority"},
		{"standard", "standard"},
		{"flex", "flex"},
		{"off", ""},
		{"none", ""},
		{"unspecified", ""},
		{"0", ""},
		{"false", ""},
		{"no", ""},
	}
	for _, tc := range cases {
		t.Setenv(ServiceTierEnv, tc.env)
		if got := ResolveServiceTierName(); got != tc.want {
			t.Fatalf("ResolveServiceTierName(%q) = %q, want %q", tc.env, got, tc.want)
		}
	}
}

func TestDecisionsClientVertexPriorityHeadersWire(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_API_KEY", "")

	var mu sync.Mutex
	var lastHeaders http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		lastHeaders = r.Header.Clone()
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"answers":{"ok":{"noul":0.91}}}`))
	}))
	defer srv.Close()

	takeHeaders := func() http.Header {
		mu.Lock()
		defer mu.Unlock()
		h := lastHeaders
		lastHeaders = nil
		return h
	}

	vertexClient := NewClient(Config{
		VertexProject: "test-vertex-project",
		Endpoint:      srv.URL,
		TokenSource:   oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "test-vertex-tok"}),
		HTTPClient:    srv.Client(),
	})

	// 1. Default (unset) and explicit opt-in ("1", "True"): both priority headers arrive on Evaluate and Warmup.
	for _, envVal := range []string{"", "1", "True"} {
		t.Setenv(VertexPriorityEnv, envVal)
		if _, err := vertexClient.Evaluate(
			context.Background(),
			warmupInputBlocks,
			warmupQuestionsCompact,
			2*time.Second,
		); err != nil {
			t.Fatalf("Evaluate(%q): %v", envVal, err)
		}
		h := takeHeaders()
		if h.Get("Authorization") != "Bearer test-vertex-tok" {
			t.Fatalf("Authorization(%q) = %q, want Bearer token", envVal, h.Get("Authorization"))
		}
		if h.Get(VertexPriorityRequestTypeHeader) != VertexPriorityRequestTypeValue {
			t.Fatalf(
				"Evaluate(%q) %s = %q, want %q",
				envVal,
				VertexPriorityRequestTypeHeader,
				h.Get(VertexPriorityRequestTypeHeader),
				VertexPriorityRequestTypeValue,
			)
		}
		if h.Get(VertexPrioritySharedRequestTypeHeader) != VertexPrioritySharedRequestTypeValue {
			t.Fatalf(
				"Evaluate(%q) %s = %q, want %q",
				envVal,
				VertexPrioritySharedRequestTypeHeader,
				h.Get(VertexPrioritySharedRequestTypeHeader),
				VertexPrioritySharedRequestTypeValue,
			)
		}
	}

	t.Setenv(VertexPriorityEnv, "")
	if !vertexClient.doWarmup(context.Background()) {
		t.Fatal("doWarmup(vertex, default) returned false")
	}
	h := takeHeaders()
	if h.Get(VertexPriorityRequestTypeHeader) != VertexPriorityRequestTypeValue ||
		h.Get(VertexPrioritySharedRequestTypeHeader) != VertexPrioritySharedRequestTypeValue {
		t.Fatalf("doWarmup missing priority headers: %v", h)
	}

	// 2. Explicitly disabled ("0", "false", "off"): priority headers must be absent on the wire.
	for _, envVal := range []string{"0", "false", "off"} {
		t.Setenv(VertexPriorityEnv, envVal)
		if _, err := vertexClient.Evaluate(
			context.Background(),
			warmupInputBlocks,
			warmupQuestionsCompact,
			2*time.Second,
		); err != nil {
			t.Fatalf("Evaluate(%q): %v", envVal, err)
		}
		h = takeHeaders()
		if h.Get("Authorization") != "Bearer test-vertex-tok" {
			t.Fatalf("Authorization(%q) = %q, want Bearer token", envVal, h.Get("Authorization"))
		}
		if h.Get(VertexPriorityRequestTypeHeader) != "" || h.Get(VertexPrioritySharedRequestTypeHeader) != "" {
			t.Fatalf("expected priority headers absent when %s=%q, got %v", VertexPriorityEnv, envVal, h)
		}
	}

	// 3. AI Studio mode with default (unset) or ADK_COMPUTER_USE_VERTEX_PRIORITY=1: headers must NOT be sent.
	t.Setenv(VertexPriorityEnv, "")
	aiStudioClient := NewClient(Config{
		APIKey:     "test-aistudio-key",
		Endpoint:   srv.URL,
		HTTPClient: srv.Client(),
	})
	if _, err := aiStudioClient.Evaluate(
		context.Background(),
		warmupInputBlocks,
		warmupQuestionsCompact,
		2*time.Second,
	); err != nil {
		t.Fatalf("Evaluate(aistudio): %v", err)
	}
	h = takeHeaders()
	if h.Get("x-goog-api-key") != "test-aistudio-key" {
		t.Fatalf("x-goog-api-key = %q, want test-aistudio-key", h.Get("x-goog-api-key"))
	}
	if h.Get(VertexPriorityRequestTypeHeader) != "" || h.Get(VertexPrioritySharedRequestTypeHeader) != "" {
		t.Fatalf("AI Studio client must not send Vertex priority headers, got %v", h)
	}
}
