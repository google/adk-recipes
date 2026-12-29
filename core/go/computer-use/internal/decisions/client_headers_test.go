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
	"net/url"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/oauth2"
)

func clearRuntimeTagEnvs(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		"GOOGLE_CLOUD_AGENT_ENGINE_ID",
		"K_SERVICE",
		"CLOUD_RUN_JOB",
		"KUBERNETES_SERVICE_HOST",
	} {
		t.Setenv(k, "")
	}
}

func TestClientHeaderFormatAndVersion(t *testing.T) {
	clearRuntimeTagEnvs(t)
	origVer := AppVersion()
	t.Cleanup(func() { SetAppVersion(origVer) })

	SetAppVersion("v1.2.3")
	got := ClientHeader(nil)
	wantGo := "gl-go/" + strings.TrimPrefix(runtime.Version(), "go")
	tokens := strings.Fields(got)
	if len(tokens) < 3 {
		t.Fatalf("ClientHeader = %q, want at least 3 tokens", got)
	}
	if !strings.HasPrefix(tokens[0], "google-adk/") {
		t.Fatalf("token[0] = %q, want google-adk/<ver>", tokens[0])
	}
	if tokens[1] != "google-adk-computer-use/1.2.3" {
		t.Fatalf("token[1] = %q, want google-adk-computer-use/1.2.3", tokens[1])
	}
	if !strings.Contains(got, wantGo) {
		t.Fatalf("ClientHeader = %q, missing %q", got, wantGo)
	}

	SetAppVersion("bad\r\nver")
	if AppVersion() != DefaultAppVersion {
		t.Fatalf("AppVersion(control) = %q, want %q", AppVersion(), DefaultAppVersion)
	}
	SetAppVersion("   ")
	if AppVersion() != DefaultAppVersion {
		t.Fatalf("AppVersion(blank) = %q, want %q", AppVersion(), DefaultAppVersion)
	}
}

func TestClientHeaderRuntimeTag(t *testing.T) {
	googleURL, _ := url.Parse("https://aiplatform.googleapis.com/v1beta1/test")
	nonGoogleURL, _ := url.Parse("https://example.com/v1")
	httpGoogleURL, _ := url.Parse("http://aiplatform.googleapis.com/v1")

	cases := []struct {
		name string
		env  map[string]string
		dest *url.URL
		want string
	}{
		{
			name: "agent_engine_on_googleapis",
			env:  map[string]string{"GOOGLE_CLOUD_AGENT_ENGINE_ID": "1", "K_SERVICE": "svc"},
			dest: googleURL,
			want: "+remote_reasoning_engine",
		},
		{
			name: "cloud_run_on_googleapis",
			env:  map[string]string{"K_SERVICE": "svc", "KUBERNETES_SERVICE_HOST": "10.0.0.1"},
			dest: googleURL,
			want: "+cloud_run",
		},
		{
			name: "k8s_on_googleapis",
			env:  map[string]string{"KUBERNETES_SERVICE_HOST": "10.0.0.1"},
			dest: googleURL,
			want: "+k8s",
		},
		{
			name: "non_google_omits_runtime_tag",
			env:  map[string]string{"K_SERVICE": "svc"},
			dest: nonGoogleURL,
			want: "",
		},
		{
			name: "non_https_omits_runtime_tag",
			env:  map[string]string{"K_SERVICE": "svc"},
			dest: httpGoogleURL,
			want: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clearRuntimeTagEnvs(t)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			first := strings.Fields(ClientHeader(tc.dest))[0]
			if tc.want == "" {
				if strings.Contains(first, "+") {
					t.Fatalf("token %q unexpectedly has runtime suffix", first)
				}
			} else if !strings.HasSuffix(first, tc.want) {
				t.Fatalf("token %q does not end with %q", first, tc.want)
			}
		})
	}
}

func TestMergeClientHeadersAndTransport(t *testing.T) {
	clearRuntimeTagEnvs(t)
	orig := http.Header{
		"user-agent":        []string{"custom-tool/1.0"},
		"X-Goog-Api-Client": []string{"google-genai-sdk/1.82.0", "custom-tool/1.0"},
		"X-Custom":          []string{"keep"},
	}
	merged := MergeClientHeaders(orig, nil)
	if orig.Get("X-Goog-Api-Client") != "google-genai-sdk/1.82.0" {
		t.Fatalf("MergeClientHeaders mutated caller map: %v", orig)
	}
	if merged.Get("X-Custom") != "keep" {
		t.Fatalf("lost unrelated header: %v", merged)
	}
	for _, name := range []string{"User-Agent", "X-Goog-Api-Client"} {
		vals := merged.Values(name)
		if len(vals) != 1 {
			t.Fatalf("%s values = %v, want single value", name, vals)
		}
		if !strings.Contains(vals[0], "google-adk-computer-use/") || !strings.Contains(vals[0], "custom-tool/1.0") {
			t.Fatalf("%s = %q, missing expected tokens", name, vals[0])
		}
	}

	var captured http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		captured = r.Header.Clone()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	hc := &http.Client{Transport: WrapClientHeaderTransport(srv.Client().Transport)}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Add("User-Agent", ClientHeader(nil))
	req.Header.Add("User-Agent", "google-genai-sdk/1.82.0")
	req.Header.Add("X-Goog-Api-Client", ClientHeader(nil))
	req.Header.Add("X-Goog-Api-Client", "google-genai-sdk/1.82.0")

	resp, err := hc.Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	_ = resp.Body.Close()

	if len(req.Header.Values("User-Agent")) != 2 {
		t.Fatalf("WrapClientHeaderTransport mutated caller req.Header: %v", req.Header.Values("User-Agent"))
	}
	for _, name := range []string{"User-Agent", "X-Goog-Api-Client"} {
		vals := captured.Values(name)
		if len(vals) != 1 {
			t.Fatalf("wire %s values = %v, want 1", name, vals)
		}
		if !strings.Contains(vals[0], "google-adk/") ||
			!strings.Contains(vals[0], "google-adk-computer-use/") ||
			!strings.Contains(vals[0], "google-genai-sdk/1.82.0") {
			t.Fatalf("wire %s = %q, missing tokens", name, vals[0])
		}
	}
}

func TestDecisionsClientSendsClientHeadersOnWire(t *testing.T) {
	clearRuntimeTagEnvs(t)
	var mu sync.Mutex
	var gotHeaders http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotHeaders = r.Header.Clone()
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"answers":{"ok":{"noul":0.9}}}`))
	}))
	defer srv.Close()

	checkWire := func(t *testing.T, client *Client) {
		t.Helper()
		mu.Lock()
		gotHeaders = nil
		mu.Unlock()
		if _, err := client.Evaluate(
			context.Background(),
			warmupInputBlocks,
			warmupQuestionsCompact,
			2*time.Second,
		); err != nil {
			t.Fatalf("Evaluate: %v", err)
		}
		mu.Lock()
		h := gotHeaders
		mu.Unlock()
		for _, name := range []string{"User-Agent", "X-Goog-Api-Client"} {
			v := h.Get(name)
			if !strings.Contains(v, "google-adk/") || !strings.Contains(v, "google-adk-computer-use/") ||
				!strings.Contains(v, "gl-go/") {
				t.Fatalf("wire %s = %q, missing client header tokens", name, v)
			}
		}
	}

	t.Run("aistudio", func(t *testing.T) {
		cli := NewClient(Config{Endpoint: srv.URL, APIKey: "test-key", HTTPClient: srv.Client()})
		checkWire(t, cli)
	})

	t.Run("vertex", func(t *testing.T) {
		cli := NewClient(Config{
			Endpoint:      srv.URL,
			VertexProject: "test-proj",
			TokenSource:   oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "tok"}),
			HTTPClient:    srv.Client(),
		})
		checkWire(t, cli)
	})
}
