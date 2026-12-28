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
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"google.golang.org/genai"

	"github.com/google/adk-recipes/contrib/go/computer-use/internal/protocol"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestResolvedConfigsWithNewGenAIClientSingleADKToken(t *testing.T) {
	t.Setenv("GOOGLE_CLOUD_AGENT_ENGINE_ID", "")
	t.Setenv("CLOUD_RUN_JOB", "")
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	t.Setenv("K_SERVICE", "cu-svc")

	for _, backend := range []string{BackendAIStudio, BackendVertex} {
		t.Run(backend, func(t *testing.T) {
			if backend == BackendAIStudio {
				t.Setenv("GEMINI_API_KEY", "test-key")
				t.Setenv("ADK_COMPUTER_USE_BACKEND", BackendAIStudio)
			} else {
				t.Setenv("GEMINI_API_KEY", "")
				t.Setenv("GOOGLE_API_KEY", "")
				t.Setenv("GOOGLE_CLOUD_PROJECT", "test-proj")
				t.Setenv("ADK_COMPUTER_USE_BACKEND", BackendVertex)
			}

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

			for name, cfg := range map[string]*genai.ClientConfig{
				"live":       liveCfg,
				"planner":    plannerCfg,
				"transcribe": transcribeCfg,
			} {
				var captured http.Header
				cfg.HTTPClient = &http.Client{
					Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
						captured = r.Header.Clone()
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"Content-Type": []string{"application/json"}},
							Body: io.NopCloser(
								strings.NewReader(
									`{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]}}]}`,
								),
							),
						}, nil
					}),
				}

				client, err := NewGenAIClient(context.Background(), cfg)
				if err != nil {
					t.Fatalf("%s NewGenAIClient: %v", name, err)
				}
				// Verify Live.Connect's header map has a single tagged google-adk/ token.
				for _, hdr := range []string{"User-Agent", "X-Goog-Api-Client"} {
					v := client.ClientConfig().HTTPOptions.Headers.Get(hdr)
					if strings.Count(v, "google-adk/") != 1 || !strings.Contains(v, "+cloud_run") {
						t.Fatalf("%s clientConfig %s = %q, want single +cloud_run google-adk/ token", name, hdr, v)
					}
				}
				if _, err := client.Models.GenerateContent(
					context.Background(),
					DefaultFastModel,
					genai.Text("ping"),
					nil,
				); err != nil {
					t.Fatalf("%s GenerateContent: %v", name, err)
				}
				for _, hdr := range []string{"User-Agent", "X-Goog-Api-Client"} {
					vals := captured.Values(hdr)
					if len(vals) != 1 {
						t.Fatalf("%s wire %s had %d values %v, want 1", name, hdr, len(vals), vals)
					}
					v := vals[0]
					if strings.Count(v, "google-adk/") != 1 {
						t.Fatalf("%s wire %s = %q, want exactly one google-adk/ token", name, hdr, v)
					}
					for _, want := range []string{"+cloud_run", "google-adk-computer-use/", "gl-go/", "google-genai-sdk/"} {
						if !strings.Contains(v, want) {
							t.Fatalf("%s wire %s = %q, missing %q", name, hdr, v, want)
						}
					}
				}
			}
		})
	}
}

func TestNewGenAIClientSendsCollapsedClientHeaders(t *testing.T) {
	var mu sync.Mutex
	var gotHeaders http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotHeaders = r.Header.Clone()
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]}}]}`))
	}))
	defer srv.Close()

	callerClient := srv.Client()
	origTransport := callerClient.Transport
	origHeaders := http.Header{"X-Custom": []string{"v1"}}
	cc := &genai.ClientConfig{
		Backend:    genai.BackendGeminiAPI,
		APIKey:     "test-key",
		HTTPClient: callerClient,
		HTTPOptions: genai.HTTPOptions{
			BaseURL: srv.URL,
			Headers: origHeaders,
		},
	}

	client, err := NewGenAIClient(context.Background(), cc)
	if err != nil {
		t.Fatalf("NewGenAIClient: %v", err)
	}
	if _, err := client.Models.GenerateContent(
		context.Background(),
		DefaultFastModel,
		genai.Text("ping"),
		nil,
	); err != nil {
		t.Fatalf("GenerateContent: %v", err)
	}

	if callerClient.Transport != origTransport {
		t.Fatal("NewGenAIClient mutated caller HTTPClient.Transport")
	}
	if origHeaders.Get("User-Agent") != "" {
		t.Fatalf("NewGenAIClient mutated caller Headers: %v", origHeaders)
	}

	mu.Lock()
	h := gotHeaders
	mu.Unlock()
	if h.Get("X-Custom") != "v1" {
		t.Fatalf("lost custom header: %v", h)
	}
	for _, hdr := range []string{"User-Agent", "X-Goog-Api-Client"} {
		vals := h.Values(hdr)
		if len(vals) != 1 {
			t.Fatalf("wire %s had %d values %v, want 1 collapsed value", hdr, len(vals), vals)
		}
		v := vals[0]
		for _, want := range []string{"google-adk/", "google-adk-computer-use/", "gl-go/", "google-genai-sdk/"} {
			if !strings.Contains(v, want) {
				t.Fatalf("wire %s = %q, missing %q", hdr, v, want)
			}
		}
	}
}
