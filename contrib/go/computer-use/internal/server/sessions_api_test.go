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
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/adk-recipes/contrib/go/computer-use/internal/recorder"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/safety"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/store"
)

func TestSessionsAPIEndpoints(t *testing.T) {
	t.Parallel()
	recDir := t.TempDir()
	st, err := store.Open(filepath.Join(t.TempDir(), "sessions.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	hub, err := NewHub(HubConfig{
		Store:         st,
		Safety:        safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
		RecordingsDir: recDir,
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })

	handler := hub.Handler()

	// 1. Empty directory returns 200 with empty items array.
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7777/api/sessions", nil)
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /api/sessions empty = %d, want 200", rr.Code)
	}
	var emptyResp struct {
		Items []recorder.SessionSummary `json:"items"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &emptyResp); err != nil {
		t.Fatalf("decode empty list: %v", err)
	}
	if len(emptyResp.Items) != 0 {
		t.Fatalf("expected 0 items, got %d", len(emptyResp.Items))
	}

	// Seed a session on disk with a secret to verify scrubbing over HTTP.
	sessDir := filepath.Join(recDir, "20260405-112233-abc123")
	if err := os.MkdirAll(sessDir, 0o755); err != nil {
		t.Fatal(err)
	}
	metaRaw, _ := json.Marshal(recorder.Meta{
		SessionID:  "20260405-112233-abc123",
		StartedAt:  time.Date(2026, 4, 5, 11, 22, 33, 0, time.UTC),
		EndedAt:    time.Date(2026, 4, 5, 11, 22, 45, 0, time.UTC),
		DurationS:  12.0,
		EventCount: 2,
	})
	if err := os.WriteFile(filepath.Join(sessDir, "meta.json"), metaRaw, 0o644); err != nil {
		t.Fatal(err)
	}
	evLines := strings.Join([]string{
		`{"t_ms":250,"t_s":0.25,"ts":"2026-04-05T11:22:33Z","kind":"planner_start","detail":{"prompt":"Check inbox Bearer secret-token-9999"}}`,
		`{"t_ms":2100,"t_s":2.1,"ts":"2026-04-05T11:22:35Z","kind":"planner_step","detail":{"tool":"click","ok":true,"summary":"Click Refresh"}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(sessDir, "events.jsonl"), []byte(evLines), 0o644); err != nil {
		t.Fatal(err)
	}

	// 2. GET /api/sessions returns the seeded session scrubbed.
	req = httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7777/api/sessions?limit=10", nil)
	rr = httptest.NewRecorder()
	handler.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /api/sessions = %d, want 200", rr.Code)
	}
	var listResp struct {
		Items []recorder.SessionSummary `json:"items"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(listResp.Items) != 1 || listResp.Items[0].ID != "20260405-112233-abc123" {
		t.Fatalf("unexpected items: %+v", listResp.Items)
	}
	if strings.Contains(listResp.Items[0].Prompt, "secret-token-9999") {
		t.Fatalf("secret leaked in list response: %q", listResp.Items[0].Prompt)
	}

	// 3. GET /api/sessions/{id} returns 200 with scrubbed timeline + markdown.
	req = httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7777/api/sessions/20260405-112233-abc123", nil)
	rr = httptest.NewRecorder()
	handler.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /api/sessions/{id} = %d, want 200: %s", rr.Code, rr.Body.String())
	}
	var detail recorder.SessionDetail
	if err := json.Unmarshal(rr.Body.Bytes(), &detail); err != nil {
		t.Fatalf("decode detail: %v", err)
	}
	if len(detail.Events) != 2 || !strings.Contains(detail.ScrubbedMarkdown, "ADK Computer Use Session") {
		t.Fatalf("unexpected detail: %+v", detail)
	}
	if strings.Contains(detail.ScrubbedMarkdown, "secret-token-9999") {
		t.Fatalf("secret leaked in scrubbed_markdown: %s", detail.ScrubbedMarkdown)
	}

	// 4. Invalid / traversal IDs return 400 Bad Request.
	for _, badPath := range []string{
		"/api/sessions/..%2Fetc%2Fpasswd",
		"/api/sessions/foo..bar",
		"/api/sessions/bad%20id",
	} {
		req = httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7777"+badPath, nil)
		rr = httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		if rr.Code != http.StatusBadRequest {
			t.Errorf("GET %s = %d, want 400 (body=%s)", badPath, rr.Code, rr.Body.String())
		}
	}

	// 5. Unknown valid ID returns 404 Not Found.
	req = httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7777/api/sessions/20260405-000000-missing", nil)
	rr = httptest.NewRecorder()
	handler.ServeHTTP(rr, req)
	if rr.Code != http.StatusNotFound {
		t.Fatalf("GET missing session = %d, want 404", rr.Code)
	}

	// 6. Non-loopback Host header returns 403 Forbidden (same middleware as other /api/* routes).
	req = httptest.NewRequest(http.MethodGet, "http://evil.example.com/api/sessions", nil)
	rr = httptest.NewRecorder()
	handler.ServeHTTP(rr, req)
	if rr.Code != http.StatusForbidden {
		t.Fatalf("non-loopback Host = %d, want 403", rr.Code)
	}
}
