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

package safety

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/adk-recipes/contrib/go/computer-use/internal/protocol"
)

func TestReasoningVerifierSendsClientHeaders(t *testing.T) {
	var mu sync.Mutex
	var gotHeaders http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotHeaders = r.Header.Clone()
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(
			[]byte(`{"candidates":[{"content":{"parts":[{"text":"{\"tier\":\"safe\",\"reason\":\"ok\"}"}]}}]}`),
		)
	}))
	defer srv.Close()

	v := NewReasoningVerifier(ReasoningVerifierConfig{
		Backend:    "aistudio",
		Endpoint:   srv.URL,
		APIKey:     "test-key",
		HTTPClient: srv.Client(),
		Timeout:    2 * time.Second,
	})
	verdict := v.Evaluate(context.Background(), Context{
		Action: protocol.ActionCommand{ID: "a1", Kind: protocol.ActionClick, Args: map[string]any{"x": 100, "y": 100}},
	}, nil)
	if verdict.Tier != protocol.TierSafe {
		t.Fatalf("verdict = %+v, want safe", verdict)
	}

	mu.Lock()
	h := gotHeaders
	mu.Unlock()
	for _, hdr := range []string{"User-Agent", "X-Goog-Api-Client"} {
		val := h.Get(hdr)
		for _, want := range []string{"google-adk/", "google-adk-computer-use/", "gl-go/"} {
			if !strings.Contains(val, want) {
				t.Fatalf("wire %s = %q, missing %q", hdr, val, want)
			}
		}
	}
}
