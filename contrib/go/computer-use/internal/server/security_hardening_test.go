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
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/coder/websocket"

	"github.com/google/adk-recipes/contrib/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/store"
)

func TestSecurityAdminTokenAuthAndCookie(t *testing.T) {
	t.Parallel()
	hub, ts, _, _ := newTestServer(t)
	hub.SetAdminToken("super-secret-admin-token-32bytes")

	// 1. Missing token -> 401 Unauthorized on mutating admin routes.
	for _, tc := range []struct {
		method, path, body string
	}{
		{http.MethodPatch, "/api/settings", `{"enabled":false}`},
		{http.MethodPost, "/api/pair/approve", `{"pair_id":"p1","code":"123456"}`},
		{http.MethodPost, "/api/app-notes", `{"bundle_id":"com.example","note":"hello"}`},
		{http.MethodPost, "/api/memory/reset", `{}`},
		{http.MethodPut, "/api/memory/file", `{"content":"- x"}`},
		{http.MethodDelete, "/api/hosts/nonexistent", `{}`},
	} {
		req, _ := http.NewRequest(tc.method, ts.URL+tc.path, strings.NewReader(tc.body))
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", tc.method, tc.path, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("%s %s without token = %d, want 401", tc.method, tc.path, resp.StatusCode)
		}
	}

	// 2. Wrong token -> 403 Forbidden.
	badReq, _ := http.NewRequest(http.MethodPatch, ts.URL+"/api/settings", strings.NewReader(`{"enabled":false}`))
	badReq.Header.Set("Content-Type", "application/json")
	badReq.Header.Set(adminTokenHeaderName, "wrong-token")
	badResp, err := http.DefaultClient.Do(badReq)
	if err != nil {
		t.Fatalf("bad token PATCH: %v", err)
	}
	_ = badResp.Body.Close()
	if badResp.StatusCode != http.StatusForbidden {
		t.Fatalf("wrong admin token = %d, want 403", badResp.StatusCode)
	}

	// 3. Valid X-ADK-CU-Admin-Token header -> 200 OK.
	goodReq, _ := http.NewRequest(http.MethodPatch, ts.URL+"/api/settings", strings.NewReader(`{"enabled":true}`))
	goodReq.Header.Set("Content-Type", "application/json")
	goodReq.Header.Set(adminTokenHeaderName, "super-secret-admin-token-32bytes")
	goodResp, err := http.DefaultClient.Do(goodReq)
	if err != nil {
		t.Fatalf("good token PATCH: %v", err)
	}
	_ = goodResp.Body.Close()
	if goodResp.StatusCode != http.StatusOK {
		t.Fatalf("valid admin token header = %d, want 200", goodResp.StatusCode)
	}

	// 4. GET / sets HttpOnly SameSite=Strict port-suffixed adk_cu_admin_<port> cookie that authorizes PATCH /api/settings.
	uiResp, err := http.Get(ts.URL + "/")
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
	if adminCookie == nil || !adminCookie.HttpOnly || adminCookie.SameSite != http.SameSiteStrictMode {
		t.Fatalf(
			"expected HttpOnly SameSite=Strict port-suffixed %s_<port> cookie on GET /, got %+v",
			adminTokenCookieName,
			adminCookie,
		)
	}
	cookieReq, _ := http.NewRequest(http.MethodPatch, ts.URL+"/api/settings", strings.NewReader(`{"enabled":true}`))
	cookieReq.Header.Set("Content-Type", "application/json")
	cookieReq.AddCookie(adminCookie)
	cookieResp, err := http.DefaultClient.Do(cookieReq)
	if err != nil {
		t.Fatalf("cookie PATCH: %v", err)
	}
	_ = cookieResp.Body.Close()
	if cookieResp.StatusCode != http.StatusOK {
		t.Fatalf("valid admin cookie = %d, want 200", cookieResp.StatusCode)
	}

	// 5. POST /api/run rejects valid admin cookie with 401 and requires X-ADK-CU-Admin-Token header.
	runCookieReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/run", strings.NewReader(`{"text":"click save"}`))
	runCookieReq.Header.Set("Content-Type", "application/json")
	runCookieReq.AddCookie(adminCookie)
	runCookieResp, err := http.DefaultClient.Do(runCookieReq)
	if err != nil {
		t.Fatalf("cookie POST /api/run: %v", err)
	}
	_ = runCookieResp.Body.Close()
	if runCookieResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("POST /api/run with cookie only = %d, want 401", runCookieResp.StatusCode)
	}

	runHeaderReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/run", strings.NewReader(`{"text":"click save"}`))
	runHeaderReq.Header.Set("Content-Type", "application/json")
	runHeaderReq.Header.Set(adminTokenHeaderName, "super-secret-admin-token-32bytes")
	runHeaderResp, err := http.DefaultClient.Do(runHeaderReq)
	if err != nil {
		t.Fatalf("header POST /api/run: %v", err)
	}
	_ = runHeaderResp.Body.Close()
	if runHeaderResp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("POST /api/run with admin header (no host) = %d, want 503", runHeaderResp.StatusCode)
	}

	// 6. Sensitive read routes reject unauthenticated requests with 401 and succeed with cookie or header.
	for _, readPath := range []string{
		"/api/sessions",
		"/api/sessions/20260405-000000-missing",
		"/api/audit",
		"/api/memory",
		"/api/memory/file",
		"/api/app-notes",
		"/api/settings",
		"/api/hosts",
		"/api/overlays",
		"/api/pair/status",
	} {
		unauthResp, err := http.Get(ts.URL + readPath)
		if err != nil {
			t.Fatalf("unauth GET %s: %v", readPath, err)
		}
		_ = unauthResp.Body.Close()
		if unauthResp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("unauth GET %s = %d, want 401", readPath, unauthResp.StatusCode)
		}

		hdrReq, _ := http.NewRequest(http.MethodGet, ts.URL+readPath, nil)
		hdrReq.Header.Set(adminTokenHeaderName, "super-secret-admin-token-32bytes")
		hdrResp, err := http.DefaultClient.Do(hdrReq)
		if err != nil {
			t.Fatalf("header GET %s: %v", readPath, err)
		}
		_ = hdrResp.Body.Close()
		if hdrResp.StatusCode == http.StatusUnauthorized || hdrResp.StatusCode == http.StatusForbidden {
			t.Fatalf("header GET %s rejected with %d", readPath, hdrResp.StatusCode)
		}

		ckReq, _ := http.NewRequest(http.MethodGet, ts.URL+readPath, nil)
		ckReq.AddCookie(adminCookie)
		ckResp, err := http.DefaultClient.Do(ckReq)
		if err != nil {
			t.Fatalf("cookie GET %s: %v", readPath, err)
		}
		_ = ckResp.Body.Close()
		if ckResp.StatusCode == http.StatusUnauthorized || ckResp.StatusCode == http.StatusForbidden {
			t.Fatalf("cookie GET %s rejected with %d", readPath, ckResp.StatusCode)
		}
	}

	// 7. GET /api/status remains accessible without auth for preflight & health probes.
	statusResp, err := http.Get(ts.URL + "/api/status")
	if err != nil {
		t.Fatalf("GET /api/status: %v", err)
	}
	_ = statusResp.Body.Close()
	if statusResp.StatusCode != http.StatusOK {
		t.Fatalf("unauth GET /api/status = %d, want 200", statusResp.StatusCode)
	}
}

func TestSecurityPairStartCapAndStopOriginAndWSOrigin(t *testing.T) {
	t.Parallel()
	_, ts, _, _ := newTestServer(t)

	// M2: Cap pending pairs to maxPendingPairs (16), returning 429 on 17th.
	for i := 0; i < maxPendingPairs; i++ {
		r, err := http.Post(
			ts.URL+"/api/pair/start",
			"application/json",
			bytes.NewReader([]byte(`{"host_name":"Test"}`)),
		)
		if err != nil {
			t.Fatalf("pair start #%d: %v", i, err)
		}
		_ = r.Body.Close()
		if r.StatusCode != http.StatusOK {
			t.Fatalf("pair start #%d status = %d, want 200", i, r.StatusCode)
		}
	}
	r17, err := http.Post(
		ts.URL+"/api/pair/start",
		"application/json",
		bytes.NewReader([]byte(`{"host_name":"Overflow"}`)),
	)
	if err != nil {
		t.Fatalf("pair start #17: %v", err)
	}
	_ = r17.Body.Close()
	if r17.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("pair start #17 status = %d, want 429", r17.StatusCode)
	}

	// L1: Cross-origin non-JSON POST /api/stop rejected with 403.
	stopBad, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/stop", strings.NewReader("reason=csrf"))
	stopBad.Header.Set("Content-Type", "text/plain")
	stopBad.Header.Set("Origin", "https://evil.example")
	stopBadResp, err := http.DefaultClient.Do(stopBad)
	if err != nil {
		t.Fatalf("cross-origin stop: %v", err)
	}
	_ = stopBadResp.Body.Close()
	if stopBadResp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin non-JSON /api/stop = %d, want 403", stopBadResp.StatusCode)
	}

	// M1: Cross-origin browser WebSocket to /host rejected.
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/host"
	_, resp, err := websocket.Dial(context.Background(), wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Origin": []string{"https://evil.example"}},
	})
	if err == nil {
		t.Fatal("expected cross-origin /host WebSocket dial to be rejected")
	}
	if resp != nil && resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin /host status = %d, want 403", resp.StatusCode)
	}

	// M1: Unknown host_id returns generic "authentication failed" (no host enumeration).
	conn, _, err := websocket.Dial(context.Background(), wsURL, nil)
	if err != nil {
		t.Fatalf("dial /host: %v", err)
	}
	defer func() { _ = conn.CloseNow() }()
	_, _, _ = conn.Read(context.Background()) // challenge
	badAuth, _ := json.Marshal(map[string]any{"type": "auth", "host_id": "nonexistent", "signature": "deadbeef"})
	_ = conn.Write(context.Background(), websocket.MessageText, badAuth)
	_, errRaw, _ := conn.Read(context.Background())
	if !strings.Contains(string(errRaw), "authentication failed") ||
		strings.Contains(string(errRaw), "unknown host_id") {
		t.Fatalf("expected generic authentication failed error, got %s", string(errRaw))
	}
}

func TestSecurityObserverWSAuthAndSameHostOriginAndLoopbackValidation(t *testing.T) {
	t.Parallel()
	hub, ts, _, _ := newTestServer(t)
	hub.SetAdminToken("ws-secret-admin-token")
	obsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws"

	// 1. Missing admin token -> 401 Unauthorized on /ws.
	if _, resp, err := websocket.Dial(context.Background(), obsURL, nil); err == nil {
		t.Fatal("expected /ws without admin token to be rejected")
	} else if resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("/ws without token status = %v, want 401", resp)
	}

	// 2. Wrong admin token -> 403 Forbidden on /ws.
	if _, resp, err := websocket.Dial(context.Background(), obsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{adminTokenHeaderName: []string{"wrong"}},
	}); err == nil {
		t.Fatal("expected /ws with wrong admin token to be rejected")
	} else if resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("/ws with wrong token status = %v, want 403", resp)
	}

	// 3. Valid admin token but cross-port loopback Origin -> 403 Forbidden.
	if _, resp, err := websocket.Dial(context.Background(), obsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{
			adminTokenHeaderName: []string{"ws-secret-admin-token"},
			"Origin":             []string{"http://127.0.0.1:1"},
		},
	}); err == nil {
		t.Fatal("expected /ws with cross-port loopback Origin to be rejected")
	} else if resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("/ws with cross-port Origin status = %v, want 403", resp)
	}

	// 4. Valid admin token with matching Origin -> succeeds.
	conn, _, err := websocket.Dial(context.Background(), obsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{
			adminTokenHeaderName: []string{"ws-secret-admin-token"},
			"Origin":             []string{ts.URL},
		},
	})
	if err != nil {
		t.Fatalf("expected /ws with valid admin token & same-host Origin to succeed: %v", err)
	}
	_ = conn.CloseNow()

	// 5. Strict loopback Host & Origin validation (ports 1..65535, no @ userinfo).
	validHosts := []string{"127.0.0.1", "127.0.0.1:8080", "localhost", "localhost:65535", "[::1]", "[::1]:1"}
	for _, h := range validHosts {
		if !isLoopbackHostHeader(h) {
			t.Errorf("isLoopbackHostHeader(%q) = false, want true", h)
		}
	}
	invalidHosts := []string{
		"", "127.0.0.1:0", "127.0.0.1:65536", "127.0.0.1:abc", "127.0.0.1:",
		"127.0.0.1@evil.example", "evil.example:8080", "localhost:80/foo", "127.0.0.1:80:80",
	}
	for _, h := range invalidHosts {
		if isLoopbackHostHeader(h) {
			t.Errorf("isLoopbackHostHeader(%q) = true, want false", h)
		}
	}
	validOrigins := []string{"", "http://127.0.0.1:43210", "https://localhost:8443", "http://[::1]:8080"}
	for _, o := range validOrigins {
		if !isAbsentOrLoopbackOrigin(o) {
			t.Errorf("isAbsentOrLoopbackOrigin(%q) = false, want true", o)
		}
	}
	invalidOrigins := []string{
		"null",
		"http://127.0.0.1@evil.example",
		"http://user@127.0.0.1:8080",
		"http://127.0.0.1:0",
		"http://127.0.0.1:70000",
		"http://127.0.0.1:abc",
		"http://127.0.0.1:8080/path",
		"ftp://127.0.0.1:8080",
	}
	for _, o := range invalidOrigins {
		if isAbsentOrLoopbackOrigin(o) {
			t.Errorf("isAbsentOrLoopbackOrigin(%q) = true, want false", o)
		}
	}
}

func TestLoopbackHostStrictAndDisableUICookie(t *testing.T) {
	t.Parallel()
	st, err := store.Open(filepath.Join(t.TempDir(), "disable_cookie.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	// Non-loopback Host headers are always strictly rejected with 403.
	hub, err := NewHub(HubConfig{Store: st, AdminToken: "tok-strict", DisableUICookie: true})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer func() { _ = hub.Close() }()

	for _, badHost := range []string{"agent.example.run.app", "10.0.0.5:8080", "", "evil.example/path", "user@evil.example", "127.0.0.1:99999"} {
		r := httptest.NewRequest(http.MethodGet, "/api/status", nil)
		r.Host = badHost
		w := httptest.NewRecorder()
		hub.Handler().ServeHTTP(w, r)
		if w.Code != http.StatusForbidden {
			t.Fatalf("GET /api/status Host=%q got %d, want 403", badHost, w.Code)
		}
	}

	// DisableUICookie: true suppresses Set-Cookie on GET / even when AdminToken is set.
	uiReq := httptest.NewRequest(http.MethodGet, "/", nil)
	uiReq.Host = "127.0.0.1:4848"
	uiRec := httptest.NewRecorder()
	hub.Handler().ServeHTTP(uiRec, uiReq)
	if uiRec.Code != http.StatusOK {
		t.Fatalf("GET / status = %d, want 200", uiRec.Code)
	}
	if cookies := uiRec.Result().Cookies(); len(cookies) != 0 {
		t.Fatalf("DisableUICookie=true must suppress Set-Cookie on GET /, got %+v", cookies)
	}

	// GET /api/status remains unauthenticated on loopback Host.
	stReq := httptest.NewRequest(http.MethodGet, "/api/status", nil)
	stReq.Host = "127.0.0.1:4848"
	stRec := httptest.NewRecorder()
	hub.Handler().ServeHTTP(stRec, stReq)
	if stRec.Code != http.StatusOK {
		t.Fatalf("GET /api/status on loopback got %d, want 200", stRec.Code)
	}
}

func TestSecurityGetLatestFrameEndpoint(t *testing.T) {
	t.Parallel()
	hub, ts, _, _ := newTestServer(t)
	hub.SetAdminToken("frame-secret-admin-token-32bytes")

	jpegBytes := makeValidJPEG(t)
	if _, err := hub.mailbox.Update(1, 128, 128, jpegBytes); err != nil {
		t.Fatalf("mailbox.Update: %v", err)
	}

	// 1. Missing admin auth -> 401 Unauthorized.
	resp, err := http.Get(ts.URL + "/api/frame/latest")
	if err != nil {
		t.Fatalf("GET /api/frame/latest: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("GET /api/frame/latest without auth = %d, want 401", resp.StatusCode)
	}

	// 2. Authorized with X-ADK-CU-Admin-Token -> 200 OK with image/jpeg and Cache-Control: no-store.
	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/frame/latest", nil)
	req.Header.Set(adminTokenHeaderName, "frame-secret-admin-token-32bytes")
	okResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("authorized GET /api/frame/latest: %v", err)
	}
	var gotBody bytes.Buffer
	_, _ = gotBody.ReadFrom(okResp.Body)
	_ = okResp.Body.Close()
	if okResp.StatusCode != http.StatusOK {
		t.Fatalf("authorized GET /api/frame/latest = %d, want 200", okResp.StatusCode)
	}
	if ct := okResp.Header.Get("Content-Type"); ct != "image/jpeg" {
		t.Fatalf("Content-Type = %q, want image/jpeg", ct)
	}
	if cc := okResp.Header.Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", cc)
	}
	if !bytes.Equal(gotBody.Bytes(), jpegBytes) {
		t.Fatalf("body length = %d, want %d matching latest JPEG", gotBody.Len(), len(jpegBytes))
	}

	// 3. Denylisted workspace -> 204 No Content with Cache-Control: no-store.
	hub.sessionCtx.UpdateWorkspace("1Password", "com.1password.1password", "", true)
	denyReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/frame/latest", nil)
	denyReq.Header.Set(adminTokenHeaderName, "frame-secret-admin-token-32bytes")
	denyResp, err := http.DefaultClient.Do(denyReq)
	if err != nil {
		t.Fatalf("denylisted GET /api/frame/latest: %v", err)
	}
	_ = denyResp.Body.Close()
	if denyResp.StatusCode != http.StatusNoContent {
		t.Fatalf("denylisted GET /api/frame/latest = %d, want 204", denyResp.StatusCode)
	}
	if cc := denyResp.Header.Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("denylisted Cache-Control = %q, want no-store", cc)
	}

	// 4. SecureInput or ScreenLocked -> 204 No Content.
	hub.sessionCtx.UpdateWorkspace("Notes", "com.apple.Notes", "", false)
	hub.sessionCtx.UpdateUserActivity(true, false, true, false)
	secReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/frame/latest", nil)
	secReq.Header.Set(adminTokenHeaderName, "frame-secret-admin-token-32bytes")
	secResp, err := http.DefaultClient.Do(secReq)
	if err != nil {
		t.Fatalf("secure input GET /api/frame/latest: %v", err)
	}
	_ = secResp.Body.Close()
	if secResp.StatusCode != http.StatusNoContent {
		t.Fatalf("secure input GET /api/frame/latest = %d, want 204", secResp.StatusCode)
	}
}

func TestSecurityStatusPairStatusAndOverlaysLockdown(t *testing.T) {
	t.Parallel()
	const token = "status-lockdown-admin-token-32b"

	st, err := store.Open(filepath.Join(t.TempDir(), "lockdown.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	if _, err := st.SavePairedHost("host-paired-1", "OfficeMac", "macos", "paired-secret-123456"); err != nil {
		t.Fatalf("SavePairedHost: %v", err)
	}

	hub, err := NewHub(HubConfig{
		Store:         st,
		AdminToken:    token,
		RecordingsDir: filepath.Join(t.TempDir(), "recordings"),
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })

	hub.sessionCtx.UpdateWorkspace("Notes", "com.apple.Notes", "Private Draft", false)
	if rec := hub.ensureRecorder(); rec == nil {
		t.Fatal("expected active recorder when RecordingsDir is configured")
	}

	ts := httptest.NewServer(hub.Handler())
	t.Cleanup(ts.Close)

	// Start two pending pairs so we can verify pair_id polling never leaks other pairs or hosts.
	startPair := func(name string) protocol.PairSession {
		t.Helper()
		resp, err := http.Post(
			ts.URL+"/api/pair/start",
			"application/json",
			strings.NewReader(`{"host_name":"`+name+`","platform":"macos"}`),
		)
		if err != nil {
			t.Fatalf("POST /api/pair/start: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("POST /api/pair/start = %d, want 200", resp.StatusCode)
		}
		var ps protocol.PairSession
		if err := json.NewDecoder(resp.Body).Decode(&ps); err != nil {
			t.Fatalf("decode PairSession: %v", err)
		}
		return ps
	}
	pair1 := startPair("LaptopOne")
	pair2 := startPair("LaptopTwo")

	// 1. Unauthenticated GET /api/status exposes only basic liveness/HUD bootstrap fields
	// and omits session_context, recording_dir, hosts, pending_pairs, and turn_controller.
	unauthResp, err := http.Get(ts.URL + "/api/status")
	if err != nil {
		t.Fatalf("unauth GET /api/status: %v", err)
	}
	var unauthStatus map[string]any
	if err := json.NewDecoder(unauthResp.Body).Decode(&unauthStatus); err != nil {
		t.Fatalf("decode unauth /api/status: %v", err)
	}
	_ = unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusOK {
		t.Fatalf("unauth GET /api/status = %d, want 200", unauthResp.StatusCode)
	}
	for _, pubField := range []string{
		"enabled", "backend", "session_active", "host_connected",
		"host_name", "host_platform", "mode", "wake_mode", "wake_word",
		"wake_awake", "reactive_funnel_enabled", "direct_audio",
	} {
		if _, ok := unauthStatus[pubField]; !ok {
			t.Fatalf("unauth GET /api/status missing public field %q: %+v", pubField, unauthStatus)
		}
	}
	for _, privField := range []string{
		"session_context", "recording_dir", "hosts", "pending_pairs", "turn_controller", "vision_ring",
	} {
		if _, ok := unauthStatus[privField]; ok {
			t.Fatalf("unauth GET /api/status leaked sensitive field %q: %+v", privField, unauthStatus[privField])
		}
	}

	// 2. Authenticated GET /api/status includes session_context, recording_dir, hosts, pending_pairs, turn_controller.
	authReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/status", nil)
	authReq.Header.Set(adminTokenHeaderName, token)
	authResp, err := http.DefaultClient.Do(authReq)
	if err != nil {
		t.Fatalf("auth GET /api/status: %v", err)
	}
	var authStatus map[string]any
	if err := json.NewDecoder(authResp.Body).Decode(&authStatus); err != nil {
		t.Fatalf("decode auth /api/status: %v", err)
	}
	_ = authResp.Body.Close()
	if authResp.StatusCode != http.StatusOK {
		t.Fatalf("auth GET /api/status = %d, want 200", authResp.StatusCode)
	}
	for _, privField := range []string{
		"session_context", "recording_dir", "hosts", "pending_pairs", "turn_controller",
	} {
		if _, ok := authStatus[privField]; !ok {
			t.Fatalf("auth GET /api/status missing field %q: %+v", privField, authStatus)
		}
	}

	// 3. GET /api/pair/status without ?pair_id= requires admin auth; with ?pair_id= works unauthenticated
	// and returns only that pair's status without leaking hosts or other pending pairs.
	pairNoIDResp, err := http.Get(ts.URL + "/api/pair/status")
	if err != nil {
		t.Fatalf("unauth GET /api/pair/status: %v", err)
	}
	_ = pairNoIDResp.Body.Close()
	if pairNoIDResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth GET /api/pair/status without pair_id = %d, want 401", pairNoIDResp.StatusCode)
	}

	pairBadTokReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/pair/status", nil)
	pairBadTokReq.Header.Set(adminTokenHeaderName, "wrong-token")
	pairBadTokResp, err := http.DefaultClient.Do(pairBadTokReq)
	if err != nil {
		t.Fatalf("bad token GET /api/pair/status: %v", err)
	}
	_ = pairBadTokResp.Body.Close()
	if pairBadTokResp.StatusCode != http.StatusForbidden {
		t.Fatalf("bad token GET /api/pair/status = %d, want 403", pairBadTokResp.StatusCode)
	}

	pairPollResp, err := http.Get(ts.URL + "/api/pair/status?pair_id=" + pair1.PairID)
	if err != nil {
		t.Fatalf("unauth GET /api/pair/status?pair_id=: %v", err)
	}
	var pairPollBody map[string]any
	if err := json.NewDecoder(pairPollResp.Body).Decode(&pairPollBody); err != nil {
		t.Fatalf("decode /api/pair/status?pair_id=: %v", err)
	}
	_ = pairPollResp.Body.Close()
	if pairPollResp.StatusCode != http.StatusOK {
		t.Fatalf("unauth GET /api/pair/status?pair_id= = %d, want 200", pairPollResp.StatusCode)
	}
	if pairPollBody["status"] != "pending" || pairPollBody["pair_id"] != pair1.PairID {
		t.Fatalf("unexpected pair poll response: %+v", pairPollBody)
	}
	if _, hasHosts := pairPollBody["hosts"]; hasHosts {
		t.Fatalf("GET /api/pair/status?pair_id= leaked hosts: %+v", pairPollBody)
	}
	if _, hasPending := pairPollBody["pending"]; hasPending {
		t.Fatalf("GET /api/pair/status?pair_id= leaked pending list: %+v", pairPollBody)
	}
	rawPoll, _ := json.Marshal(pairPollBody)
	if strings.Contains(string(rawPoll), pair2.PairID) || strings.Contains(string(rawPoll), "OfficeMac") {
		t.Fatalf("GET /api/pair/status?pair_id= leaked unrelated pair/host data: %s", string(rawPoll))
	}

	pairAuthReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/pair/status", nil)
	pairAuthReq.Header.Set(adminTokenHeaderName, token)
	pairAuthResp, err := http.DefaultClient.Do(pairAuthReq)
	if err != nil {
		t.Fatalf("auth GET /api/pair/status: %v", err)
	}
	var pairAuthBody map[string]any
	if err := json.NewDecoder(pairAuthResp.Body).Decode(&pairAuthBody); err != nil {
		t.Fatalf("decode auth /api/pair/status: %v", err)
	}
	_ = pairAuthResp.Body.Close()
	if pairAuthResp.StatusCode != http.StatusOK {
		t.Fatalf("auth GET /api/pair/status = %d, want 200", pairAuthResp.StatusCode)
	}
	if _, hasHosts := pairAuthBody["hosts"]; !hasHosts {
		t.Fatalf("auth GET /api/pair/status missing hosts: %+v", pairAuthBody)
	}
	if _, hasPending := pairAuthBody["pending"]; !hasPending {
		t.Fatalf("auth GET /api/pair/status missing pending: %+v", pairAuthBody)
	}

	// 4. GET /api/overlays requires admin auth.
	ovUnauth, err := http.Get(ts.URL + "/api/overlays")
	if err != nil {
		t.Fatalf("unauth GET /api/overlays: %v", err)
	}
	_ = ovUnauth.Body.Close()
	if ovUnauth.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth GET /api/overlays = %d, want 401", ovUnauth.StatusCode)
	}

	ovAuthReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/overlays", nil)
	ovAuthReq.Header.Set(adminTokenHeaderName, token)
	ovAuthResp, err := http.DefaultClient.Do(ovAuthReq)
	if err != nil {
		t.Fatalf("auth GET /api/overlays: %v", err)
	}
	_ = ovAuthResp.Body.Close()
	if ovAuthResp.StatusCode != http.StatusOK {
		t.Fatalf("auth GET /api/overlays = %d, want 200", ovAuthResp.StatusCode)
	}
}
