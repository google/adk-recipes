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
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/core/go/computer-use/internal/server"
)

func TestHostTargetsRegistered(t *testing.T) {
	hostMu.RLock()
	defer hostMu.RUnlock()

	for _, target := range []string{"linux", "sandbox"} {
		if _, ok := hostRunners[target]; !ok {
			t.Errorf("expected host target %q to be registered via init()", target)
		}
	}
}

func TestBenchSubcommandsPointToMakeEval(t *testing.T) {
	for _, sub := range []string{"bench", "bench-v2"} {
		err := run([]string{sub})
		if err == nil {
			t.Fatalf("expected pointer error for %q", sub)
		}
		if !strings.Contains(err.Error(), "make eval") {
			t.Fatalf("unexpected error for %q: %v", sub, err)
		}
	}
}

func TestHostHelpAndVersion(t *testing.T) {
	for _, argv := range [][]string{
		{"--help"},
		{"serve", "--help"},
		{"stop", "--help"},
		{"host", "--help"},
		{"host", "linux", "--help"},
		{"host", "sandbox", "--help"},
		{"version"},
	} {
		if err := run(argv); err != nil {
			t.Fatalf("run(%v) failed: %v", argv, err)
		}
	}
}

func TestDefaultAddrAndDBPathEnvVars(t *testing.T) {
	t.Setenv("ADK_COMPUTER_USE_ADDR", "")
	if got := defaultAddr(); got != "127.0.0.1:4848" {
		t.Fatalf("defaultAddr() = %q, want 127.0.0.1:4848", got)
	}

	t.Setenv("ADK_COMPUTER_USE_ADDR", "127.0.0.1:9090")
	if got := defaultAddr(); got != "127.0.0.1:9090" {
		t.Fatalf("defaultAddr() with ADK_COMPUTER_USE_ADDR = %q, want 127.0.0.1:9090", got)
	}

	tmp := t.TempDir()
	t.Setenv("ADK_COMPUTER_USE_DATA_DIR", tmp)
	t.Setenv("XDG_DATA_HOME", filepath.Join(tmp, "xdg"))
	if got, want := defaultDBPath(), filepath.Join(tmp, "adk-computer-use.db"); got != want {
		t.Fatalf("defaultDBPath() with ADK_COMPUTER_USE_DATA_DIR = %q, want %q", got, want)
	}

	t.Setenv("ADK_COMPUTER_USE_DATA_DIR", "")
	if got, want := defaultDBPath(), filepath.Join(tmp, "xdg", "adk-computer-use", "adk-computer-use.db"); got != want {
		t.Fatalf("defaultDBPath() with XDG_DATA_HOME = %q, want %q", got, want)
	}
}

func TestHostLinuxRejectsAutoApproveFlag(t *testing.T) {
	err := runHostLinux(context.Background(), []string{"--auto-approve"})
	if err == nil {
		t.Fatal("expected --auto-approve flag to be rejected on production CLI")
	}
}

func TestRunStopSubcommand(t *testing.T) {
	var hits atomic.Int32
	var gotMethod, gotPath, gotReason string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		gotMethod = r.Method
		gotPath = r.URL.Path
		var body struct {
			Reason string `json:"reason"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		gotReason = body.Reason
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	if err := run([]string{"stop", "--server", srv.URL}); err != nil {
		t.Fatalf("adk-computer-use stop failed: %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("expected 1 request, got %d", hits.Load())
	}
	if gotMethod != http.MethodPost || gotPath != "/api/stop" {
		t.Fatalf("request = %s %s, want POST /api/stop", gotMethod, gotPath)
	}
	if gotReason != "cli_stop" {
		t.Fatalf("reason = %q, want cli_stop", gotReason)
	}

	errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer errSrv.Close()

	if err := run([]string{"stop", "--server", errSrv.URL}); err == nil {
		t.Fatal("expected error on HTTP 500 from /api/stop")
	}
}

func TestServeBackendFlagValidation(t *testing.T) {
	t.Setenv("ADK_COMPUTER_USE_BACKEND", "")
	if err := run(
		[]string{"serve", "--backend", "invalid"},
	); err == nil ||
		!strings.Contains(err.Error(), "invalid --backend") {
		t.Fatalf("expected invalid --backend error on serve, got %v", err)
	}
}

func TestParseLocalToken(t *testing.T) {
	id, sec, err := parseLocalToken("raw-hex-secret-123\n")
	if err != nil {
		t.Fatalf("parseLocalToken(raw): %v", err)
	}
	if id != defaultLocalHostID || sec != "raw-hex-secret-123" {
		t.Fatalf("got (%q, %q), want (%q, %q)", id, sec, defaultLocalHostID, "raw-hex-secret-123")
	}

	id, sec, err = parseLocalToken("custom-host:my-secret")
	if err != nil {
		t.Fatalf("parseLocalToken(host:secret): %v", err)
	}
	if id != "custom-host" || sec != "my-secret" {
		t.Fatalf("got (%q, %q), want (%q, %q)", id, sec, "custom-host", "my-secret")
	}

	if _, _, err := parseLocalToken("only-host:"); err == nil {
		t.Fatal("expected error for empty secret")
	}
	if _, _, err := parseLocalToken("   "); err == nil {
		t.Fatal("expected error for blank token")
	}
}

func dialLocalWS(t *testing.T, ctx context.Context, url, hostID, secret string) (*websocket.Conn, error) {
	t.Helper()
	conn, _, err := websocket.Dial(ctx, url, nil)
	if err != nil {
		return nil, err
	}
	_, raw, err := conn.Read(ctx)
	if err != nil {
		_ = conn.CloseNow()
		return nil, err
	}
	var chal struct {
		Type      string `json:"type"`
		Challenge string `json:"challenge"`
	}
	if err := json.Unmarshal(raw, &chal); err != nil || chal.Type != "challenge" {
		_ = conn.CloseNow()
		t.Fatalf("expected challenge message, got %s", string(raw))
	}
	sig := protocol.SignChallenge(hostID, secret, chal.Challenge)
	authMsg, _ := json.Marshal(map[string]any{
		"type":      "auth",
		"host_id":   hostID,
		"signature": sig,
	})
	if err := conn.Write(ctx, websocket.MessageText, authMsg); err != nil {
		_ = conn.CloseNow()
		return nil, err
	}
	_, respRaw, err := conn.Read(ctx)
	if err != nil {
		_ = conn.CloseNow()
		return nil, err
	}
	var resp struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(respRaw, &resp); err != nil || resp.Type != "auth_ok" {
		_, _, closeErr := conn.Read(ctx)
		_ = conn.CloseNow()
		return nil, closeErr
	}
	return conn, nil
}

func TestServeLocalTokenFileAndAPIKeyFile(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "")
	tmp := t.TempDir()

	const localSecret = "deadbeef0123456789abcdef0123456789abcdef0123456789abcdef01234567"
	const testAPIKey = "AIzaSyTestLocalKeyFile12345"

	tokPath := filepath.Join(tmp, "local-token")
	if err := os.WriteFile(tokPath, []byte(localSecret+"\n"), 0o600); err != nil {
		t.Fatalf("write token file: %v", err)
	}
	keyPath := filepath.Join(tmp, "api-key")
	if err := os.WriteFile(keyPath, []byte(testAPIKey+"\n"), 0o600); err != nil {
		t.Fatalf("write api-key file: %v", err)
	}
	dbPath := filepath.Join(tmp, "adk-computer-use.db")

	srvCtx, srvCancel := context.WithCancel(context.Background())
	defer srvCancel()

	addrCh := make(chan string, 1)
	errCh := make(chan error, 1)
	go func() {
		errCh <- runServeContext(srvCtx, []string{
			"--addr", "127.0.0.1:0",
			"--db", dbPath,
			"--local-token-file", tokPath,
			"--api-key-file", keyPath,
		}, func(addr string) {
			addrCh <- addr
		})
	}()

	var listenAddr string
	select {
	case listenAddr = <-addrCh:
	case err := <-errCh:
		t.Fatalf("runServeContext exited early: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for server ready")
	}

	// Both secret files must be deleted immediately after read.
	if _, err := os.Stat(tokPath); !os.IsNotExist(err) {
		t.Fatalf("expected --local-token-file to be deleted, stat err=%v", err)
	}
	if _, err := os.Stat(keyPath); !os.IsNotExist(err) {
		t.Fatalf("expected --api-key-file to be deleted, stat err=%v", err)
	}
	if got := os.Getenv("GEMINI_API_KEY"); got != testAPIKey {
		t.Fatalf("GEMINI_API_KEY = %q, want %q", got, testAPIKey)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Wrong HMAC must be rejected with 4403 on both /host and /frames.
	if _, err := dialLocalWS(
		t,
		ctx,
		"ws://"+listenAddr+"/host",
		defaultLocalHostID,
		"bad-secret",
	); websocket.CloseStatus(
		err,
	) != server.StatusAuthFailed {
		t.Fatalf("expected 4403 on bad /host HMAC, got status=%v err=%v", websocket.CloseStatus(err), err)
	}
	if _, err := dialLocalWS(
		t,
		ctx,
		"ws://"+listenAddr+"/frames",
		defaultLocalHostID,
		"bad-secret",
	); websocket.CloseStatus(
		err,
	) != server.StatusAuthFailed {
		t.Fatalf("expected 4403 on bad /frames HMAC, got status=%v err=%v", websocket.CloseStatus(err), err)
	}

	// Valid HMAC authenticates immediately with zero pairing step.
	hostConn, err := dialLocalWS(t, ctx, "ws://"+listenAddr+"/host", defaultLocalHostID, localSecret)
	if err != nil {
		t.Fatalf("expected /host auth_ok, got err=%v", err)
	}
	_ = hostConn.CloseNow()

	framesConn, err := dialLocalWS(t, ctx, "ws://"+listenAddr+"/frames", defaultLocalHostID, localSecret)
	if err != nil {
		t.Fatalf("expected /frames auth_ok, got err=%v", err)
	}
	_ = framesConn.CloseNow()

	srvCancel()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("server shutdown error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for server shutdown")
	}
}

func TestResolveRecordingsDirDevModeGating(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "adk-computer-use.db")
	wantDir := filepath.Join(filepath.Dir(dbPath), "recordings")

	// Default production launch: no flag, no env -> strictly OFF ("").
	t.Setenv("ADK_COMPUTER_USE_RECORD_SESSION", "")
	t.Setenv("ADK_COMPUTER_USE_DEV", "")
	if got := resolveRecordingsDir(dbPath, false); got != "" {
		t.Fatalf("default launch must keep recording OFF, got %q", got)
	}

	// Explicit --record-session flag enables recording.
	if got := resolveRecordingsDir(dbPath, true); got != wantDir {
		t.Fatalf("--record-session flag: got %q, want %q", got, wantDir)
	}

	// ADK_COMPUTER_USE_RECORD_SESSION=1 enables recording.
	t.Setenv("ADK_COMPUTER_USE_RECORD_SESSION", "1")
	if got := resolveRecordingsDir(dbPath, false); got != wantDir {
		t.Fatalf("ADK_COMPUTER_USE_RECORD_SESSION=1: got %q, want %q", got, wantDir)
	}

	// ADK_COMPUTER_USE_DEV=1 enables recording when not explicitly opted out.
	t.Setenv("ADK_COMPUTER_USE_RECORD_SESSION", "")
	t.Setenv("ADK_COMPUTER_USE_DEV", "1")
	if got := resolveRecordingsDir(dbPath, false); got != wantDir {
		t.Fatalf("ADK_COMPUTER_USE_DEV=1: got %q, want %q", got, wantDir)
	}

	// Explicit ADK_COMPUTER_USE_RECORD_SESSION=0 overrides ADK_COMPUTER_USE_DEV=1.
	t.Setenv("ADK_COMPUTER_USE_RECORD_SESSION", "0")
	if got := resolveRecordingsDir(dbPath, false); got != "" {
		t.Fatalf("ADK_COMPUTER_USE_RECORD_SESSION=0 must override DEV=1, got %q", got)
	}
}

func TestRunStopDiscoversLocalServerURL(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/api/stop" {
			hits.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	tmp := t.TempDir()
	t.Setenv("ADK_COMPUTER_USE_SERVER", "")
	t.Setenv("ADK_COMPUTER_USE_ADDR", "")
	t.Setenv("ADK_COMPUTER_USE_DATA_DIR", tmp)

	urlFile := filepath.Join(tmp, "local-server.url")
	if err := os.WriteFile(urlFile, []byte(srv.URL+"\n"), 0o600); err != nil {
		t.Fatalf("write local-server.url: %v", err)
	}

	if err := run([]string{"stop"}); err != nil {
		t.Fatalf("stop with local-server.url failed: %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("expected 1 hit on discovered server, got %d", hits.Load())
	}

	// Explicit --addr overrides local-server.url.
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv2.Close()

	if err := run([]string{"stop", "--addr", strings.TrimPrefix(srv2.URL, "http://")}); err != nil {
		t.Fatalf("stop with explicit --addr failed: %v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("explicit --addr should not hit local-server.url server, got %d hits", hits.Load())
	}
}

func TestServeExitOnStdinEOF(t *testing.T) {
	pr, pw := io.Pipe()
	orig := serveStdin
	serveStdin = pr
	t.Cleanup(func() {
		serveStdin = orig
		_ = pr.Close()
		_ = pw.Close()
	})

	dbPath := filepath.Join(t.TempDir(), "adk-computer-use-eof.db")
	srvCtx, srvCancel := context.WithCancel(context.Background())
	defer srvCancel()

	addrCh := make(chan string, 1)
	errCh := make(chan error, 1)
	go func() {
		errCh <- runServeContext(srvCtx, []string{
			"--addr", "127.0.0.1:0",
			"--db", dbPath,
			"--exit-on-stdin-eof",
		}, func(addr string) {
			addrCh <- addr
		})
	}()

	select {
	case <-addrCh:
	case err := <-errCh:
		t.Fatalf("runServeContext exited before ready: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for server ready")
	}

	// Closing the stdin pipe must trigger graceful shutdown even though srvCtx is still live.
	_ = pw.Close()

	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("runServeContext returned error on stdin EOF: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for server shutdown on stdin EOF")
	}
}

func TestCLIConnectionRefusedHint(t *testing.T) {
	// Bind and immediately close a loopback listener so dialing it fails with ECONNREFUSED.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	closedAddr := ln.Addr().String()
	_ = ln.Close()

	var out bytes.Buffer
	runErr := runCommandWithIO([]string{"--addr", closedAddr, "click ok"}, &out)
	if runErr == nil {
		t.Fatal("expected runCommandWithIO to fail against closed port")
	}
	if !strings.Contains(runErr.Error(), serverNotRunningHint) {
		t.Fatalf("run error missing server hint:\ngot:  %v\nwant substring: %q", runErr, serverNotRunningHint)
	}

	stopErr := runStop([]string{"--addr", closedAddr})
	if stopErr == nil {
		t.Fatal("expected runStop to fail against closed port")
	}
	if !strings.Contains(stopErr.Error(), serverNotRunningHint) {
		t.Fatalf("stop error missing server hint:\ngot:  %v\nwant substring: %q", stopErr, serverNotRunningHint)
	}

	// Register a temporary host target returning a dial error and verify runHost wraps it.
	const testHostName = "test-dial-hint"
	RegisterHost(testHostName, func(context.Context, []string) error {
		return &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}
	})
	t.Cleanup(func() {
		hostMu.Lock()
		delete(hostRunners, testHostName)
		hostMu.Unlock()
	})
	hostErr := runHost([]string{testHostName})
	if hostErr == nil {
		t.Fatal("expected runHost to return dial error")
	}
	if !strings.Contains(hostErr.Error(), serverNotRunningHint) {
		t.Fatalf("host error missing server hint:\ngot:  %v\nwant substring: %q", hostErr, serverNotRunningHint)
	}
	if !errors.Is(hostErr, syscall.ECONNREFUSED) {
		t.Fatalf("expected wrapped ECONNREFUSED, got %v", hostErr)
	}
}
