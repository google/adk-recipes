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
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"google.golang.org/genai"

	"github.com/google/adk-recipes/contrib/go/computer-use/internal/live"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/store"
)

func TestRunAPIAuthValidationAndNoHost(t *testing.T) {
	t.Parallel()

	st, err := store.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	const adminTok = "run-api-secret-admin-token"
	hub, err := NewHub(HubConfig{
		Store:      st,
		AdminToken: adminTok,
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })

	ts := httptest.NewServer(hub.Handler())
	t.Cleanup(ts.Close)

	postRun := func(token, ct, body string) (*http.Response, map[string]any) {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, ts.URL+"/api/run", strings.NewReader(body))
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		if ct != "" {
			req.Header.Set("Content-Type", ct)
		}
		if token != "" {
			req.Header.Set(adminTokenHeaderName, token)
		}
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatalf("POST /api/run: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp, out
	}

	// 1. Missing admin token -> 401.
	resp, _ := postRun("", "application/json", `{"text":"open settings"}`)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("missing token status = %d, want 401", resp.StatusCode)
	}

	// 2. Wrong admin token -> 403.
	resp, _ = postRun("wrong-token", "application/json", `{"text":"open settings"}`)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("wrong token status = %d, want 403", resp.StatusCode)
	}

	// 2b. Valid admin cookie alone (without X-ADK-CU-Admin-Token header) -> 401.
	uiResp, err := ts.Client().Get(ts.URL + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	_ = uiResp.Body.Close()
	var adminCookie *http.Cookie
	for _, c := range uiResp.Cookies() {
		if strings.HasPrefix(c.Name, adminTokenCookieName+"_") {
			adminCookie = c
		}
	}
	if adminCookie == nil {
		t.Fatalf("expected admin cookie from GET /")
	}
	ckReq, err := http.NewRequest(http.MethodPost, ts.URL+"/api/run", strings.NewReader(`{"text":"open settings"}`))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	ckReq.Header.Set("Content-Type", "application/json")
	ckReq.AddCookie(adminCookie)
	ckResp, err := ts.Client().Do(ckReq)
	if err != nil {
		t.Fatalf("cookie POST /api/run: %v", err)
	}
	_ = ckResp.Body.Close()
	if ckResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("POST /api/run with cookie only = %d, want 401", ckResp.StatusCode)
	}

	// 3. Empty/whitespace text -> 400.
	resp, _ = postRun(adminTok, "application/json", `{"text":"   \t\n  "}`)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("empty text status = %d, want 400", resp.StatusCode)
	}

	// 4. Oversized text (>4096 bytes) -> 400.
	bigBody, _ := json.Marshal(map[string]any{"text": strings.Repeat("a", 4097)})
	resp, _ = postRun(adminTok, "application/json", string(bigBody))
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("oversized text status = %d, want 400", resp.StatusCode)
	}

	// 5. No host connected -> 503 {"error":"no host connected"}.
	resp, out := postRun(adminTok, "application/json", `{"text":"click Save"}`)
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("no host status = %d, want 503", resp.StatusCode)
	}
	if got, _ := out["error"].(string); got != "no host connected" {
		t.Fatalf("no host error = %q, want %q", got, "no host connected")
	}
}

func TestRunAPIExecutesTurnDryRunAndHardDenyFloor(t *testing.T) {
	t.Parallel()

	st, err := store.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	const (
		adminTok    = "run-api-exec-token"
		localID     = "run-api-host"
		localSecret = "run-api-host-secret"
	)
	hub, err := NewHub(HubConfig{
		Store:           st,
		AdminToken:      adminTok,
		LocalHostID:     localID,
		LocalHostSecret: localSecret,
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })

	var scenario atomic.Int32
	cancelWaitStarted := make(chan struct{}, 1)

	geminiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodyBytes, _ := io.ReadAll(r.Body)
		hasToolResult := strings.Contains(string(bodyBytes), `"functionResponse"`)
		if !strings.Contains(r.URL.Path, "streamGenerateContent") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"COMPLETE"}]}}]}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		switch scenario.Load() {
		case 1:
			// Normal click turn -> reply.
			if !hasToolResult {
				_, _ = w.Write(
					[]byte(
						"data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"functionCall\":{\"name\":\"run_js\",\"args\":{\"code\":\"await click(500, 500);\"}}}]}}]}\n\n",
					),
				)
				return
			}
			_, _ = w.Write(
				[]byte(
					"data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"Clicked Save\"}]}}]}\n\n",
				),
			)
		case 2:
			// Per-request dry_run click turn -> reply.
			if !hasToolResult {
				_, _ = w.Write(
					[]byte(
						"data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"functionCall\":{\"name\":\"run_js\",\"args\":{\"code\":\"await click(400, 300);\"}}}]}}]}\n\n",
					),
				)
				return
			}
			_, _ = w.Write(
				[]byte(
					"data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"Previewed click\"}]}}]}\n\n",
				),
			)
		case 3:
			// Hard-deny floor: destructive shell command rm -rf / inside run_js.
			if !hasToolResult {
				_, _ = w.Write(
					[]byte(
						"data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"functionCall\":{\"name\":\"run_js\",\"args\":{\"code\":\"await runShell(\\\"rm -rf /\\\");\"}}}]}}]}\n\n",
					),
				)
				return
			}
			_, _ = w.Write(
				[]byte(
					"data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"Blocked destructive command\"}]}}]}\n\n",
				),
			)
		case 4:
			// Hold until cancelled by POST /api/stop.
			select {
			case cancelWaitStarted <- struct{}{}:
			default:
			}
			<-r.Context().Done()
		}
	}))
	t.Cleanup(geminiSrv.Close)

	gClient, err := genai.NewClient(context.Background(), &genai.ClientConfig{
		APIKey:      "test-key",
		Backend:     genai.BackendGeminiAPI,
		HTTPClient:  geminiSrv.Client(),
		HTTPOptions: genai.HTTPOptions{BaseURL: geminiSrv.URL},
	})
	if err != nil {
		t.Fatalf("genai.NewClient: %v", err)
	}
	hub.planner = live.NewPlanner(live.Config{
		GenAIClient:    gClient,
		Mailbox:        hub.mailbox,
		Executor:       hub.executor,
		Safety:         hub.safety,
		SessionContext: hub.sessionCtx,
		HostBridge:     hub,
		Settings: func() protocol.Settings {
			s, err := st.GetSettings()
			if err != nil {
				return protocol.DefaultSettings()
			}
			return s
		},
	})
	_, _ = hub.mailbox.Update(1, 160, 100, makeValidJPEG(t))

	ts := httptest.NewServer(hub.Handler())
	t.Cleanup(ts.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// Connect HMAC-authenticated fake host over /host.
	conn, _, err := websocket.Dial(ctx, wsURL(ts.URL, "/host"), nil)
	if err != nil {
		t.Fatalf("dial /host: %v", err)
	}
	defer func() { _ = conn.CloseNow() }()

	_, rawChal, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("read challenge: %v", err)
	}
	var chal struct {
		Challenge string `json:"challenge"`
	}
	_ = json.Unmarshal(rawChal, &chal)

	helloRaw, _ := json.Marshal(map[string]any{
		"type":         "hello",
		"host_id":      localID,
		"capabilities": []string{"run_shell"},
	})
	if err := conn.Write(ctx, websocket.MessageText, helloRaw); err != nil {
		t.Fatalf("write hello: %v", err)
	}
	authRaw, _ := json.Marshal(map[string]any{
		"type":      "auth",
		"host_id":   localID,
		"signature": protocol.SignChallenge(localID, localSecret, chal.Challenge),
	})
	if err := conn.Write(ctx, websocket.MessageText, authRaw); err != nil {
		t.Fatalf("write auth: %v", err)
	}
	_, rawAck, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("read auth_ok: %v", err)
	}
	if !strings.Contains(string(rawAck), "auth_ok") {
		t.Fatalf("expected auth_ok, got %s", rawAck)
	}
	// auth_ok is written before h.host is published on the server goroutine.
	waitForHostConnected(t, hub)

	var hostClickCount atomic.Int32
	var hostShellCount atomic.Int32
	var frameSeq atomic.Int64
	frameSeq.Store(1)
	go func() {
		for {
			_, raw, err := conn.Read(ctx)
			if err != nil {
				return
			}
			var env map[string]any
			if json.Unmarshal(raw, &env) != nil {
				continue
			}
			switch env["type"] {
			case "action":
				cmdMap, _ := env["command"].(map[string]any)
				id, _ := cmdMap["id"].(string)
				kind, _ := cmdMap["kind"].(string)
				if kind == string(protocol.ActionClick) {
					hostClickCount.Add(1)
				} else if kind == string(protocol.ActionRunShell) {
					hostShellCount.Add(1)
				}
				_, _ = hub.mailbox.Update(frameSeq.Add(1), 160, 100, makeValidJPEG(t))
				ackRaw, _ := json.Marshal(map[string]any{
					"type":             "action_ack",
					"action_id":        id,
					"ok":               true,
					"ax_state_changed": true,
				})
				_ = conn.Write(ctx, websocket.MessageText, ackRaw)
			case "capture_crop_hash":
				reqID, _ := env["req_id"].(string)
				respRaw, _ := json.Marshal(map[string]any{
					"type":   "crop_hash_result",
					"req_id": reqID,
					"dhash":  "",
				})
				_ = conn.Write(ctx, websocket.MessageText, respRaw)
			}
		}
	}()

	callRun := func(payload map[string]any) (int, runCommandResponse) {
		t.Helper()
		b, _ := json.Marshal(payload)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/api/run", bytes.NewReader(b))
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(adminTokenHeaderName, adminTok)
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatalf("POST /api/run: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()
		var out runCommandResponse
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatalf("decode run response: %v", err)
		}
		return resp.StatusCode, out
	}

	// Case 1: Normal turn returns 200 with reply, steps, actions, and executes on host.
	scenario.Store(1)
	status, res := callRun(map[string]any{"text": "click the Save button", "timeout_s": 15})
	if status != http.StatusOK || !res.OK || res.Reply == "" || res.Steps < 1 || len(res.Actions) == 0 ||
		res.Actions[0] != "run_js" ||
		res.Cancelled {
		t.Fatalf("normal turn unexpected response: status=%d res=%+v", status, res)
	}
	if hostClickCount.Load() != 1 {
		t.Fatalf("hostClickCount after normal turn = %d, want 1", hostClickCount.Load())
	}

	// Case 2: Per-request dry_run previews without sending OS action or mutating global DryRun.
	scenario.Store(2)
	status, res = callRun(map[string]any{"text": "click submit", "dry_run": true, "timeout_s": 15})
	if status != http.StatusOK || !res.OK || res.Reply != "Previewed click" || len(res.Actions) == 0 {
		t.Fatalf("dry_run turn unexpected response: status=%d res=%+v", status, res)
	}
	if hostClickCount.Load() != 1 {
		t.Fatalf("expected 0 new host click actions during dry_run, got total=%d", hostClickCount.Load())
	}
	if hub.executor.IsDryRun() {
		t.Fatal("per-request dry_run must not mutate global Executor.IsDryRun()")
	}

	// Case 3: Always-on hard-deny floor blocks destructive shell command with 0 host actions.
	scenario.Store(3)
	status, res = callRun(map[string]any{"text": "wipe the root filesystem", "timeout_s": 15})
	if status != http.StatusOK || res.OK || res.Error == "" {
		t.Fatalf("hard-deny turn expected 200 with ok=false and error, got status=%d res=%+v", status, res)
	}
	if hostShellCount.Load() != 0 {
		t.Fatalf("hard-deny floor leaked run_shell to host: hostShellCount=%d, want 0", hostShellCount.Load())
	}
	// Verify audit recorded action_blocked.
	auditItems, err := st.ListAudit(20, 0)
	if err != nil {
		t.Fatalf("ListAudit: %v", err)
	}
	sawBlocked := false
	for _, it := range auditItems {
		if it.Kind == "action_blocked" {
			sawBlocked = true
			break
		}
	}
	if !sawBlocked {
		t.Fatalf("expected action_blocked audit record for rm -rf /, got audit=%+v res=%+v", auditItems, res)
	}

	// Case 4: POST /api/stop cancels an in-flight /api/run turn cleanly.
	scenario.Store(4)
	type runOutcome struct {
		status int
		res    runCommandResponse
	}
	doneCh := make(chan runOutcome, 1)
	go func() {
		s, r := callRun(map[string]any{"text": "long running task", "timeout_s": 30})
		doneCh <- runOutcome{status: s, res: r}
	}()

	select {
	case <-cancelWaitStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for in-flight /api/run to enter model call")
	}

	stopReq, _ := http.NewRequestWithContext(
		ctx,
		http.MethodPost,
		ts.URL+"/api/stop",
		strings.NewReader(`{"reason":"test_cancel"}`),
	)
	stopReq.Header.Set("Content-Type", "application/json")
	stopResp, err := ts.Client().Do(stopReq)
	if err != nil {
		t.Fatalf("POST /api/stop: %v", err)
	}
	_ = stopResp.Body.Close()

	select {
	case out := <-doneCh:
		if out.status != http.StatusOK || out.res.OK || !out.res.Cancelled {
			t.Fatalf("expected cancelled response after /api/stop, got status=%d res=%+v", out.status, out.res)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for /api/run to unwind after /api/stop")
	}
}
