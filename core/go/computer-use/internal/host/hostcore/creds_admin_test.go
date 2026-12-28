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

package hostcore

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestApproveLocalPairSendsAdminTokenFromFileAndEnv(t *testing.T) {
	const wantToken = "admin-token-pair-regression-99"
	var gotHeader string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/pair/start":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{
				"pair_id": "pair-1",
				"code":    "123456",
			})
		case "/api/pair/approve":
			gotHeader = r.Header.Get("X-ADK-CU-Admin-Token")
			if gotHeader != wantToken {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true}`))
		case "/api/pair/poll/pair-1":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{
				"status":  "approved",
				"host_id": "host-1",
				"secret":  "sec-1",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// 1. Read admin token from 0600 dataDir/admin_token file when env is unset.
	dataDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dataDir, "admin_token"), []byte(wantToken+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ADK_COMPUTER_USE_ADMIN_TOKEN", "")
	t.Setenv("ADK_COMPUTER_USE_DATA_DIR", dataDir)

	creds, err := PairWithServer(context.Background(), srv.Client(), srv.URL, "sandbox", "cdp", nil,
		WithAutoApproveLocal(true),
		WithPollInterval(10*time.Millisecond),
	)
	if err != nil {
		t.Fatalf("PairWithServer with admin_token file failed: %v", err)
	}
	if creds.HostID != "host-1" || gotHeader != wantToken {
		t.Fatalf("unexpected creds/header: creds=%+v header=%q", creds, gotHeader)
	}

	// 2. Env var takes precedence over file.
	gotHeader = ""
	t.Setenv("ADK_COMPUTER_USE_ADMIN_TOKEN", wantToken)
	t.Setenv("ADK_COMPUTER_USE_DATA_DIR", t.TempDir())
	if _, err := PairWithServer(context.Background(), srv.Client(), srv.URL, "sandbox", "cdp", nil,
		WithAutoApproveLocal(true),
		WithPollInterval(10*time.Millisecond),
	); err != nil {
		t.Fatalf("PairWithServer with ADK_COMPUTER_USE_ADMIN_TOKEN env failed: %v", err)
	}
	if gotHeader != wantToken {
		t.Fatalf("env token header = %q, want %q", gotHeader, wantToken)
	}
}
