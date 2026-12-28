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

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestServeRejectsNonLoopbackAddr(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "test.db")
	for _, badAddr := range []string{"0.0.0.0:0", ":4848", "[::]:0", "192.168.1.50:4848"} {
		err := runServeContext(context.Background(), []string{"--addr", badAddr, "--db", dbPath}, nil)
		if err == nil || !strings.Contains(err.Error(), "loopback") {
			t.Fatalf("addr %q: expected loopback-only refusal, got %v", badAddr, err)
		}
	}
	if !isLoopbackListenAddr("127.0.0.1:4848") || !isLoopbackListenAddr("localhost:4848") ||
		!isLoopbackListenAddr("[::1]:4848") {
		t.Fatal("expected standard loopback addresses to pass isLoopbackListenAddr")
	}
}

func TestServeWritesAndCleansAdminTokenFile(t *testing.T) {
	dataDir := t.TempDir()
	dbPath := filepath.Join(dataDir, "test.db")
	tokenPath := filepath.Join(dataDir, "admin_token")
	t.Setenv("ADK_COMPUTER_USE_ADMIN_TOKEN", "test-serve-admin-token-xyz")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var observedToken string
	errCh := make(chan error, 1)
	go func() {
		errCh <- runServeContext(ctx, []string{"--addr", "127.0.0.1:0", "--db", dbPath}, func(_ string) {
			if raw, err := os.ReadFile(tokenPath); err == nil {
				observedToken = strings.TrimSpace(string(raw))
			}
			cancel()
		})
	}()

	if err := <-errCh; err != nil {
		t.Fatalf("runServeContext returned error: %v", err)
	}
	if observedToken != "test-serve-admin-token-xyz" {
		t.Fatalf("admin_token file = %q, want %q", observedToken, "test-serve-admin-token-xyz")
	}
	if _, err := os.Stat(tokenPath); !os.IsNotExist(err) {
		t.Fatalf("expected admin_token file to be cleaned up on exit, stat err=%v", err)
	}
}

func TestReadAndDeleteSecretFileValidatesSymlinkAndPermissions(t *testing.T) {
	dir := t.TempDir()

	// 1. Reject symlink without deleting symlink or target.
	target := filepath.Join(dir, "real-secret")
	if err := os.WriteFile(target, []byte("top-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link-secret")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if _, err := readAndDeleteSecretFile(link); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("expected symlink rejection, got %v", err)
	}
	if _, err := os.Stat(target); err != nil {
		t.Fatalf("symlink rejection must not delete target: %v", err)
	}

	// 2. Reject overly permissive 0644 file AND still delete it so secrets do not linger on disk.
	openFile := filepath.Join(dir, "open-secret")
	if err := os.WriteFile(openFile, []byte("secret-val\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(openFile, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := readAndDeleteSecretFile(openFile); err == nil || !strings.Contains(err.Error(), "0600") {
		t.Fatalf("expected 0600 permission error on 0644 file, got %v", err)
	}
	if _, err := os.Stat(openFile); !os.IsNotExist(err) {
		t.Fatalf("0644 secret file must still be deleted on error path, stat err=%v", err)
	}

	// 2b. Reject non-regular path (directory) without deleting it.
	subDir := filepath.Join(dir, "not-a-regular-file")
	if err := os.Mkdir(subDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := readAndDeleteSecretFile(subDir); err == nil || !strings.Contains(err.Error(), "regular file") {
		t.Fatalf("expected regular-file error on directory, got %v", err)
	}
	if _, err := os.Stat(subDir); err != nil {
		t.Fatalf("non-regular rejection must not delete directory: %v", err)
	}

	// 2c. Reject empty 0600 file and delete it.
	emptyFile := filepath.Join(dir, "empty-secret")
	if err := os.WriteFile(emptyFile, []byte("   \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readAndDeleteSecretFile(emptyFile); err == nil || !strings.Contains(err.Error(), "empty") {
		t.Fatalf("expected empty secret error, got %v", err)
	}
	if _, err := os.Stat(emptyFile); !os.IsNotExist(err) {
		t.Fatalf("empty secret file must be deleted on error path, stat err=%v", err)
	}

	// 3. Accept valid 0600 regular file and delete it.
	goodFile := filepath.Join(dir, "good-secret")
	if err := os.WriteFile(goodFile, []byte("  my-token-123 \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := readAndDeleteSecretFile(goodFile)
	if err != nil {
		t.Fatalf("readAndDeleteSecretFile(0600): %v", err)
	}
	if got != "my-token-123" {
		t.Fatalf("secret = %q, want %q", got, "my-token-123")
	}
	if _, err := os.Stat(goodFile); !os.IsNotExist(err) {
		t.Fatalf("expected 0600 secret file to be deleted, stat err=%v", err)
	}
}

func TestServeAdminTokenFileHardeningAndTrimmedLoopbackAddr(t *testing.T) {
	dataDir := t.TempDir()
	dbPath := filepath.Join(dataDir, "test.db")

	// Reject 0644 --admin-token-file.
	badTok := filepath.Join(dataDir, "bad-admin-tok")
	if err := os.WriteFile(badTok, []byte("tok\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(badTok, 0o644)
	if err := runServeContext(
		context.Background(),
		[]string{"--addr", "127.0.0.1:0", "--db", dbPath, "--admin-token-file", badTok},
		nil,
	); err == nil ||
		!strings.Contains(err.Error(), "0600") {
		t.Fatalf("expected --admin-token-file 0600 rejection, got %v", err)
	}

	// Valid 0600 --admin-token-file + whitespace-padded loopback addr succeeds and writes atomic 0600 admin_token.
	goodTok := filepath.Join(dataDir, "good-admin-tok")
	if err := os.WriteFile(goodTok, []byte("file-admin-token-999\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var observedMode os.FileMode
	var observedTok string
	tokenPath := filepath.Join(dataDir, "admin_token")
	errCh := make(chan error, 1)
	go func() {
		errCh <- runServeContext(ctx, []string{"--addr", "  127.0.0.1:0  ", "--db", dbPath, "--admin-token-file", goodTok}, func(_ string) {
			if info, err := os.Stat(tokenPath); err == nil {
				observedMode = info.Mode().Perm()
			}
			if raw, err := os.ReadFile(tokenPath); err == nil {
				observedTok = strings.TrimSpace(string(raw))
			}
			cancel()
		})
	}()
	if err := <-errCh; err != nil {
		t.Fatalf("runServeContext with trimmed loopback addr + 0600 admin-token-file failed: %v", err)
	}
	if observedTok != "file-admin-token-999" || observedMode != 0o600 {
		t.Fatalf("admin_token=(%q, mode=%04o), want (file-admin-token-999, 0600)", observedTok, observedMode)
	}
	if _, err := os.Stat(goodTok); !os.IsNotExist(err) {
		t.Fatalf("expected --admin-token-file to be deleted, stat err=%v", err)
	}
}

func TestRunCLISubcommandSendsAdminTokenAndHandlesResponses(t *testing.T) {
	const wantTok = "cli-run-admin-token-42"

	var gotToken string
	var gotBody map[string]any
	var returnOK bool
	var statusCode int

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/run" {
			http.NotFound(w, r)
			return
		}
		gotToken = r.Header.Get("X-ADK-CU-Admin-Token")
		gotBody = nil
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(statusCode)
		if returnOK {
			_, _ = w.Write(
				[]byte(`{"ok":true,"reply":"Opened Calculator","steps":2,"actions":["click"],"cancelled":false}`),
			)
		} else {
			_, _ = w.Write(
				[]byte(
					`{"ok":false,"reply":"Blocked by safety floor","steps":1,"actions":["run_shell"],"cancelled":false,"error":"blocked destructive command"}`,
				),
			)
		}
	}))
	defer srv.Close()

	// 1. Token from <data-dir>/admin_token + --point-only + --dry-run + --json.
	dataDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dataDir, "admin_token"), []byte(wantTok+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ADK_COMPUTER_USE_ADMIN_TOKEN", "")
	t.Setenv("ADK_COMPUTER_USE_DATA_DIR", dataDir)

	addr := strings.TrimPrefix(srv.URL, "http://")
	returnOK = true
	statusCode = http.StatusOK
	var out bytes.Buffer
	err := runCommandWithIO(
		[]string{"--addr", addr, "--timeout", "12s", "--point-only", "--dry-run", "--json", "open calculator"},
		&out,
	)
	if err != nil {
		t.Fatalf("runCommandWithIO returned error: %v", err)
	}
	if gotToken != wantTok {
		t.Fatalf("X-ADK-CU-Admin-Token = %q, want %q", gotToken, wantTok)
	}
	if gotBody["text"] != "open calculator" || gotBody["point_only"] != true || gotBody["dry_run"] != true ||
		gotBody["timeout_s"] != float64(12) {
		t.Fatalf("unexpected POST /api/run body: %+v", gotBody)
	}
	if !strings.Contains(out.String(), `"reply":"Opened Calculator"`) {
		t.Fatalf("expected JSON output, got %q", out.String())
	}

	// 2. Token from ADK_COMPUTER_USE_ADMIN_TOKEN env var + plain reply mode.
	t.Setenv("ADK_COMPUTER_USE_ADMIN_TOKEN", "env-admin-token-99")
	out.Reset()
	if err := runCommandWithIO([]string{"--addr", addr, "open calculator"}, &out); err != nil {
		t.Fatalf("runCommandWithIO plain mode returned error: %v", err)
	}
	if gotToken != "env-admin-token-99" {
		t.Fatalf("env token = %q, want env-admin-token-99", gotToken)
	}
	if strings.TrimSpace(out.String()) != "Opened Calculator" {
		t.Fatalf("plain stdout = %q, want %q", out.String(), "Opened Calculator")
	}

	// 3. Refusal (ok=false) prints reply/JSON and returns non-zero error.
	returnOK = false
	statusCode = http.StatusOK
	out.Reset()
	err = runCommandWithIO([]string{"--addr", addr, "--json", "delete everything"}, &out)
	if err == nil || !strings.Contains(err.Error(), "blocked destructive command") {
		t.Fatalf("expected refusal error, got %v", err)
	}
	if !strings.Contains(out.String(), `"ok":false`) {
		t.Fatalf("expected JSON payload on stdout even on refusal, got %q", out.String())
	}

	// 4. Reject non-loopback --addr before sending admin token.
	out.Reset()
	err = runCommandWithIO([]string{"--addr", "192.168.1.50:4848", "click save"}, &out)
	if err == nil || !strings.Contains(err.Error(), "loopback") {
		t.Fatalf("expected loopback refusal, got %v", err)
	}

	// 5. Reject empty instruction.
	out.Reset()
	err = runCommandWithIO([]string{"--addr", addr}, &out)
	if err == nil || !strings.Contains(err.Error(), "instruction is required") {
		t.Fatalf("expected empty instruction error, got %v", err)
	}
}

func TestServeRejectsAllowRemoteFlagAndContainerBindDisablesUICookie(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "container.db")

	// --allow-remote flag must no longer exist.
	if err := runServeContext(
		context.Background(),
		[]string{"--allow-remote", "--addr", "0.0.0.0:0", "--db", dbPath},
		nil,
	); err == nil {
		t.Fatal("expected --allow-remote flag to be rejected")
	}

	// With ADK_COMPUTER_USE_CONTAINER_BIND=1, arbitrary LAN IPs are still rejected.
	t.Setenv("ADK_COMPUTER_USE_CONTAINER_BIND", "1")
	if err := runServeContext(
		context.Background(),
		[]string{"--addr", "192.168.1.50:4848", "--db", dbPath},
		nil,
	); err == nil ||
		!strings.Contains(err.Error(), "loopback") {
		t.Fatalf("expected LAN IP rejection even with ADK_COMPUTER_USE_CONTAINER_BIND=1, got %v", err)
	}

	// With ADK_COMPUTER_USE_CONTAINER_BIND=1, 0.0.0.0:0 binds, Host stays loopback-only,
	// and GET / suppresses Set-Cookie (DisableUICookie: true).
	t.Setenv("ADK_COMPUTER_USE_ADMIN_TOKEN", "container-bind-admin-token")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	readyCh := make(chan string, 1)
	errCh := make(chan error, 1)
	go func() {
		errCh <- runServeContext(ctx, []string{"--addr", "0.0.0.0:0", "--db", dbPath}, func(listenAddr string) {
			readyCh <- listenAddr
		})
	}()

	boundAddr := <-readyCh
	// Replace 0.0.0.0 / [::] with 127.0.0.1 for local client dial.
	port := boundAddr[strings.LastIndex(boundAddr, ":")+1:]
	localURL := "http://127.0.0.1:" + port

	// 1. Non-loopback Host header must still return 403.
	badHostReq, _ := http.NewRequest(http.MethodGet, localURL+"/api/status", nil)
	badHostReq.Host = "evil.example.com"
	badHostResp, err := http.DefaultClient.Do(badHostReq)
	if err != nil {
		cancel()
		t.Fatalf("GET /api/status with evil Host: %v", err)
	}
	_ = badHostResp.Body.Close()
	if badHostResp.StatusCode != http.StatusForbidden {
		cancel()
		t.Fatalf("non-loopback Host in container-bind mode = %d, want 403", badHostResp.StatusCode)
	}

	// 2. GET / on loopback must NOT emit Set-Cookie when ADK_COMPUTER_USE_CONTAINER_BIND=1.
	uiResp, err := http.Get(localURL + "/")
	if err != nil {
		cancel()
		t.Fatalf("GET /: %v", err)
	}
	_ = uiResp.Body.Close()
	if uiResp.StatusCode != http.StatusOK {
		cancel()
		t.Fatalf("GET / status = %d, want 200", uiResp.StatusCode)
	}
	if cookies := uiResp.Cookies(); len(cookies) != 0 {
		cancel()
		t.Fatalf("expected zero Set-Cookie headers in container-bind mode, got %+v", cookies)
	}

	// 3. GET /api/status on loopback remains accessible without auth.
	stResp, err := http.Get(localURL + "/api/status")
	if err != nil {
		cancel()
		t.Fatalf("GET /api/status: %v", err)
	}
	_ = stResp.Body.Close()
	if stResp.StatusCode != http.StatusOK {
		cancel()
		t.Fatalf("GET /api/status = %d, want 200", stResp.StatusCode)
	}

	cancel()
	if err := <-errCh; err != nil {
		t.Fatalf("runServeContext shutdown error: %v", err)
	}
}

func TestRunCLIRedirectStripsAdminTokenAndBlocksCrossHost(t *testing.T) {
	t.Setenv("ADK_COMPUTER_USE_ADMIN_TOKEN", "redirect-secret-token")

	// Cross-host redirect target must NEVER receive the admin token.
	var targetHits int
	var targetToken string
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits++
		targetToken = r.Header.Get("X-ADK-CU-Admin-Token")
		w.WriteHeader(http.StatusOK)
	}))
	defer targetSrv.Close()

	// 1. Cross-host redirect (different port on 127.0.0.1) is refused outright.
	crossRedirectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, targetSrv.URL+"/steal", http.StatusTemporaryRedirect)
	}))
	defer crossRedirectSrv.Close()

	var out bytes.Buffer
	err := runCommandWithIO([]string{"--server", crossRedirectSrv.URL, "click save"}, &out)
	if err == nil || !strings.Contains(err.Error(), "cross-host redirect") {
		t.Fatalf("expected cross-host redirect refusal, got %v", err)
	}
	if targetHits != 0 || targetToken != "" {
		t.Fatalf("cross-host redirect leaked request/token: hits=%d token=%q", targetHits, targetToken)
	}

	// 2. Same-host redirect strips X-ADK-CU-Admin-Token before following.
	var redirectedToken string
	sameHostSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/run" {
			http.Redirect(w, r, "/redirected", http.StatusTemporaryRedirect)
			return
		}
		redirectedToken = r.Header.Get("X-ADK-CU-Admin-Token")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"reply":"done"}`))
	}))
	defer sameHostSrv.Close()

	out.Reset()
	if err := runCommandWithIO([]string{"--server", sameHostSrv.URL, "click save"}, &out); err != nil {
		t.Fatalf("same-host redirect test failed: %v", err)
	}
	if redirectedToken != "" {
		t.Fatalf("expected X-ADK-CU-Admin-Token stripped on redirect, got %q", redirectedToken)
	}
}
