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
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"iter"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"

	"github.com/google/adk-recipes/core/go/computer-use/internal/actions"
	"github.com/google/adk-recipes/core/go/computer-use/internal/decisions"
	"github.com/google/adk-recipes/core/go/computer-use/internal/fastpath"
	"github.com/google/adk-recipes/core/go/computer-use/internal/live"
	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/core/go/computer-use/internal/safety"
	"github.com/google/adk-recipes/core/go/computer-use/internal/store"
)

var (
	validJPEGOnce  sync.Once
	validJPEGBytes []byte
	validJPEGErr   error
)

func optStr(s string) *string { return &s }

func makeValidJPEG(t *testing.T) []byte {
	t.Helper()
	validJPEGOnce.Do(func() {
		img := image.NewRGBA(image.Rect(0, 0, 128, 128))
		for y := 0; y < 128; y++ {
			for x := 0; x < 128; x++ {
				img.SetRGBA(x, y, color.RGBA{R: uint8(x * 2), G: uint8(y * 2), B: 120, A: 255})
			}
		}
		var buf bytes.Buffer
		validJPEGErr = jpeg.Encode(&buf, img, &jpeg.Options{Quality: 80})
		validJPEGBytes = buf.Bytes()
	})
	if validJPEGErr != nil {
		t.Fatalf("encode jpeg: %v", validJPEGErr)
	}
	return bytes.Clone(validJPEGBytes)
}

type noopLiveSession struct {
	sent chan agent.LiveRequest
}

func (n *noopLiveSession) Send(req agent.LiveRequest) error {
	select {
	case n.sent <- req:
	default:
	}
	return nil
}

func (n *noopLiveSession) Close() error { return nil }

func newTestServer(t *testing.T) (*Hub, *httptest.Server, *store.Store, chan agent.LiveRequest) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "adk-computer-use.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	sentCh := make(chan agent.LiveRequest, 32)
	hub, err := NewHub(HubConfig{
		Store:  st,
		Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
		SessionFactory: func(ctx context.Context, cfg live.Config) (*live.Session, error) {
			cfg.LiveStarter = func(ctx context.Context, _ agent.Agent, _ agent.LiveRunConfig) (agent.LiveSession, iter.Seq2[*session.Event, error], error) {
				seq := func(yield func(*session.Event, error) bool) {
					<-ctx.Done()
				}
				return &noopLiveSession{sent: sentCh}, seq, nil
			}
			return live.Start(ctx, cfg)
		},
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })

	ts := httptest.NewServer(hub.Handler())
	t.Cleanup(ts.Close)
	return hub, ts, st, sentCh
}

func wsURL(baseHTTP, p string) string {
	return "ws" + strings.TrimPrefix(baseHTTP, "http") + p
}

func waitForHostConnected(t *testing.T, hub *Hub) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		hub.mu.RLock()
		ok := hub.host != nil
		hub.mu.RUnlock()
		if ok {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("timed out waiting for hub.host publication after auth_ok")
}

func dialAndAuth(t *testing.T, ctx context.Context, url, hostID, secret string) (*websocket.Conn, error) {
	t.Helper()
	conn, _, err := websocket.Dial(ctx, url, nil)
	if err != nil {
		return nil, err
	}

	// Read challenge.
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
		t.Fatalf("expected challenge frame, got %s", string(raw))
	}

	sig := protocol.SignChallenge(hostID, secret, chal.Challenge)
	authRaw, _ := json.Marshal(map[string]any{
		"type":      "auth",
		"host_id":   hostID,
		"signature": sig,
	})
	if err := conn.Write(ctx, websocket.MessageText, authRaw); err != nil {
		_ = conn.CloseNow()
		return nil, err
	}

	// Read auth_ok or error/close.
	_, respRaw, err := conn.Read(ctx)
	if err != nil {
		_ = conn.CloseNow()
		return nil, err
	}
	var resp struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(respRaw, &resp); err != nil || resp.Type != "auth_ok" {
		// Wait for server close status 4403.
		_, _, closeErr := conn.Read(ctx)
		_ = conn.CloseNow()
		return nil, closeErr
	}
	return conn, nil
}

func TestEmbeddedUIAndStrictCSP(t *testing.T) {
	t.Parallel()
	_, ts, _, _ := newTestServer(t)

	for _, path := range []string{"/", "/computer-use.html"} {
		resp, err := http.Get(ts.URL + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s: expected 200, got %d", path, resp.StatusCode)
		}
		csp := resp.Header.Get("Content-Security-Policy")
		if csp != StrictCSP {
			t.Fatalf("GET %s: unexpected CSP %q", path, csp)
		}
		if resp.Header.Get("X-Frame-Options") != "DENY" {
			t.Fatalf("GET %s: expected X-Frame-Options=DENY", path)
		}
	}
}

func TestRESTSettingsPairingAndHosts(t *testing.T) {
	t.Parallel()
	hub, ts, st, _ := newTestServer(t)

	// Settings GET + PATCH.
	resp, err := http.Get(ts.URL + "/api/settings")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/settings failed: err=%v resp=%v", err, resp)
	}
	_ = resp.Body.Close()

	req, _ := http.NewRequest(
		http.MethodPatch,
		ts.URL+"/api/settings",
		strings.NewReader(`{"model_speed":"fastest","review_pause_s":2.5,"safety_mode":"minimal"}`),
	)
	req.Header.Set("Content-Type", "application/json")
	resp, err = http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("PATCH /api/settings failed: err=%v resp=%v", err, resp)
	}
	var updated protocol.Settings
	_ = json.NewDecoder(resp.Body).Decode(&updated)
	_ = resp.Body.Close()
	if updated.ModelSpeed != protocol.ModelSpeedFastest || updated.ReviewPauseS != 2.5 ||
		updated.SafetyMode != protocol.SafetyModeMinimal {
		t.Fatalf("unexpected updated settings: %+v", updated)
	}
	if hub.safety.SafetyMode() != protocol.SafetyModeMinimal {
		t.Fatalf("hub.safety.SafetyMode() = %q, want minimal", hub.safety.SafetyMode())
	}

	// Memory + Audit + Overlays + Status + Stop.
	_, _ = st.AddMemory("User prefers dark mode", true)
	_, _ = st.RecordAudit("test_event", "hello", map[string]any{"ok": true})

	for _, ep := range []string{"/api/status", "/api/memory", "/api/audit", "/api/overlays", "/api/pair/status"} {
		r, err := http.Get(ts.URL + ep)
		if err != nil || r.StatusCode != http.StatusOK {
			t.Fatalf("GET %s failed: err=%v status=%d", ep, err, r.StatusCode)
		}
		_ = r.Body.Close()
	}

	// Full Pairing flow: start -> poll (pending) -> approve -> poll (approved + secret).
	startResp, err := http.Post(
		ts.URL+"/api/pair/start",
		"application/json",
		strings.NewReader(`{"device_name":"TestMac","platform":"macos"}`),
	)
	if err != nil || startResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/pair/start failed: err=%v", err)
	}
	var ps protocol.PairSession
	_ = json.NewDecoder(startResp.Body).Decode(&ps)
	_ = startResp.Body.Close()
	if ps.PairID == "" || len(ps.Code) != 6 {
		t.Fatalf("invalid PairSession: %+v", ps)
	}

	pollResp, err := http.Get(ts.URL + "/api/pair/poll/" + ps.PairID)
	if err != nil || pollResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/pair/poll failed: err=%v", err)
	}
	var poll1 map[string]any
	_ = json.NewDecoder(pollResp.Body).Decode(&poll1)
	_ = pollResp.Body.Close()
	if poll1["status"] != "pending" {
		t.Fatalf("expected pending pair poll, got %+v", poll1)
	}

	approveBody, _ := json.Marshal(map[string]string{"pair_id": ps.PairID, "code": ps.Code})
	appResp, err := http.Post(ts.URL+"/api/pair/approve", "application/json", bytes.NewReader(approveBody))
	if err != nil || appResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/pair/approve failed: err=%v status=%d", err, appResp.StatusCode)
	}
	_ = appResp.Body.Close()

	pollResp2, err := http.Get(ts.URL + "/api/pair/poll/" + ps.PairID)
	if err != nil || pollResp2.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/pair/poll after approve failed: err=%v", err)
	}
	var poll2 map[string]any
	_ = json.NewDecoder(pollResp2.Body).Decode(&poll2)
	_ = pollResp2.Body.Close()
	if poll2["status"] != "approved" || poll2["host_id"] == "" || poll2["secret"] == "" {
		t.Fatalf("expected approved credentials, got %+v", poll2)
	}
	hostID := poll2["host_id"].(string)

	// GET /api/hosts must NEVER return secret.
	hostsResp, err := http.Get(ts.URL + "/api/hosts")
	if err != nil || hostsResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/hosts failed: err=%v", err)
	}
	var hostsPayload map[string]any
	_ = json.NewDecoder(hostsResp.Body).Decode(&hostsPayload)
	_ = hostsResp.Body.Close()
	rawHosts, _ := json.Marshal(hostsPayload)
	if strings.Contains(string(rawHosts), poll2["secret"].(string)) {
		t.Fatal("GET /api/hosts leaked HMAC secret")
	}

	// DELETE /api/hosts/{id}.
	delReq, _ := http.NewRequest(http.MethodDelete, ts.URL+"/api/hosts/"+hostID, nil)
	delReq.Header.Set("Content-Type", "application/json")
	delResp, err := http.DefaultClient.Do(delReq)
	if err != nil || delResp.StatusCode != http.StatusOK {
		t.Fatalf("DELETE /api/hosts/%s failed: err=%v status=%d", hostID, err, delResp.StatusCode)
	}
	_ = delResp.Body.Close()

	// POST /api/stop.
	stopResp, err := http.Post(ts.URL+"/api/stop", "application/json", strings.NewReader(`{"reason":"test"}`))
	if err != nil || stopResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/stop failed: err=%v", err)
	}
	_ = stopResp.Body.Close()
}

func TestObserverWSAllowsOnlySafeCommands(t *testing.T) {
	t.Parallel()
	hub, ts, _, _ := newTestServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	_, _ = hub.Overlays().AddAnnotation(protocol.Annotation{
		ID:   "ann-1",
		Kind: protocol.AnnotationCircle,
		X:    100,
		Y:    100,
	})

	conn, _, err := websocket.Dial(ctx, wsURL(ts.URL, "/ws"), nil)
	if err != nil {
		t.Fatalf("dial /ws: %v", err)
	}
	defer func() { _ = conn.CloseNow() }()

	// First frame must be ready.
	_, raw, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("read ready: %v", err)
	}
	var ready map[string]any
	_ = json.Unmarshal(raw, &ready)
	if ready["type"] != "ready" {
		t.Fatalf("expected ready frame, got %s", string(raw))
	}

	// ping is allowed.
	_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"ping"}`))
	_, raw, err = conn.Read(ctx)
	if err != nil {
		t.Fatalf("read pong: %v", err)
	}
	if !strings.Contains(string(raw), `"pong"`) {
		t.Fatalf("expected pong, got %s", string(raw))
	}

	// Forbidden commands (prompts, actions, non-physical confirms) MUST be rejected.
	for _, forbidden := range []string{
		`{"type":"message","text":"delete everything"}`,
		`{"type":"user_text","text":"click button"}`,
		`{"type":"safety_decision","action_id":"a1","decision":"confirm","physical":true}`,
		`{"type":"confirm_respond","action_id":"a1","allow":true,"physical":true}`,
		`{"type":"start"}`,
	} {
		_ = conn.Write(ctx, websocket.MessageText, []byte(forbidden))
		_, raw, err = conn.Read(ctx)
		if err != nil {
			t.Fatalf("read error for %s: %v", forbidden, err)
		}
		var resp map[string]any
		_ = json.Unmarshal(raw, &resp)
		if resp["type"] != "error" {
			t.Fatalf("expected observer /ws to reject %s with error, got %s", forbidden, string(raw))
		}
	}

	// dismiss_overlay is allowed and updates overlay store.
	_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"dismiss_overlay","ids":["ann-1"]}`))
	_, raw, err = conn.Read(ctx)
	if err != nil {
		t.Fatalf("read overlay update: %v", err)
	}
	if !strings.Contains(string(raw), `"overlay"`) {
		t.Fatalf("expected overlay snapshot broadcast, got %s", string(raw))
	}
	if len(hub.Overlays().Snapshot().Annotations) != 0 {
		t.Fatal("expected ann-1 dismissed")
	}
}

func TestHostAndFramesWSHMAC4403AndStreaming(t *testing.T) {
	t.Parallel()
	hub, ts, st, sentCh := newTestServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	hostID := "host-test-1"
	secret := "super-secret-hmac-key"
	if _, err := st.SavePairedHost(hostID, "DevMac", "macos", secret); err != nil {
		t.Fatalf("SavePairedHost: %v", err)
	}

	// 1. Bad HMAC on /host MUST close with 4403.
	_, err := dialAndAuth(t, ctx, wsURL(ts.URL, "/host"), hostID, "wrong-secret")
	if websocket.CloseStatus(err) != StatusAuthFailed {
		t.Fatalf("expected 4403 on bad /host HMAC, got status=%v err=%v", websocket.CloseStatus(err), err)
	}

	// 2. Bad HMAC on /frames MUST close with 4403.
	_, err = dialAndAuth(t, ctx, wsURL(ts.URL, "/frames"), hostID, "wrong-secret")
	if websocket.CloseStatus(err) != StatusAuthFailed {
		t.Fatalf("expected 4403 on bad /frames HMAC, got status=%v err=%v", websocket.CloseStatus(err), err)
	}

	// 3. Valid HMAC on /host connects and handles session_start, binary 0x01 audio, user_text, ax_info.
	hostConn, err := dialAndAuth(t, ctx, wsURL(ts.URL, "/host"), hostID, secret)
	if err != nil {
		t.Fatalf("valid /host auth failed: %v", err)
	}
	defer func() { _ = hostConn.CloseNow() }()

	// Start session from authenticated /host.
	_ = hostConn.Write(ctx, websocket.MessageText, []byte(`{"type":"session_start"}`))
	// Send binary 0x01 audio PCM + composer user_text.
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		hub.mu.RLock()
		active := hub.session != nil
		hub.mu.RUnlock()
		if active {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	audioPkt := append([]byte{protocol.FrameAudioPCM}, []byte{10, 20, 30, 40}...)
	_ = hostConn.Write(ctx, websocket.MessageBinary, audioPkt)
	_ = hostConn.Write(ctx, websocket.MessageText, []byte(`{"type":"user_text","text":"open calendar"}`))

	gotAudio := false
	gotText := false
	waitEnd := time.After(time.Second)
	for !gotAudio || !gotText {
		select {
		case req := <-sentCh:
			if req.RealtimeInput != nil {
				gotAudio = true
			}
			if req.Content != nil {
				gotText = true
			}
		case <-waitEnd:
			t.Fatalf("timed out waiting for live session inputs; gotAudio=%v gotText=%v", gotAudio, gotText)
		}
	}

	// 4. Valid HMAC on /frames streams binary 0x02 JPEG into FrameMailbox.
	framesConn, err := dialAndAuth(t, ctx, wsURL(ts.URL, "/frames"), hostID, secret)
	if err != nil {
		t.Fatalf("valid /frames auth failed: %v", err)
	}
	defer func() { _ = framesConn.CloseNow() }()

	jpegBytes := makeValidJPEG(t)
	pkt, err := protocol.EncodeBinaryVideoFrame(77, 128, 128, jpegBytes)
	if err != nil {
		t.Fatalf("EncodeBinaryVideoFrame: %v", err)
	}
	if err := framesConn.Write(ctx, websocket.MessageBinary, pkt); err != nil {
		t.Fatalf("write binary video frame: %v", err)
	}

	// Invalid non-JPEG bytes must be ignored without overwriting the valid frame.
	_ = framesConn.Write(ctx, websocket.MessageBinary, []byte{protocol.FrameVideoJPEG, 0x00, 0x01, 0x02, 0x03})

	deadline = time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if f := hub.Mailbox().Latest(); f != nil && f.FrameID == 77 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	latest := hub.Mailbox().Latest()
	if latest == nil || latest.FrameID != 77 || !protocol.IsValidJPEG(latest.JPEG) {
		t.Fatalf("expected valid frame 77 in FrameMailbox, got %+v", latest)
	}

	// 5. Binary 0x03 frame with precomputed dHash stores Hash without eager jpeg.Decode.
	const wantPreHash uint64 = 0xf0e1d2c3b4a59687
	distinctImg := image.NewRGBA(image.Rect(0, 0, 64, 64))
	for i := 0; i < len(distinctImg.Pix); i += 4 {
		distinctImg.Pix[i] = 180
		distinctImg.Pix[i+1] = 60
		distinctImg.Pix[i+2] = 20
		distinctImg.Pix[i+3] = 255
	}
	var distinctBuf bytes.Buffer
	if err := jpeg.Encode(&distinctBuf, distinctImg, &jpeg.Options{Quality: 75}); err != nil {
		t.Fatalf("jpeg.Encode distinct: %v", err)
	}
	jpegBytes2 := distinctBuf.Bytes()
	pkt03, err := protocol.EncodeBinaryVideoFrameWithHash(78, 64, 64, wantPreHash, jpegBytes2)
	if err != nil {
		t.Fatalf("EncodeBinaryVideoFrameWithHash: %v", err)
	}
	if err := framesConn.Write(ctx, websocket.MessageBinary, pkt03); err != nil {
		t.Fatalf("write 0x03 binary video frame: %v", err)
	}
	deadline = time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if f := hub.Mailbox().Latest(); f != nil && f.FrameID == 78 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	latest03 := hub.Mailbox().Latest()
	if latest03 == nil || latest03.FrameID != 78 || latest03.Hash != wantPreHash {
		t.Fatalf("expected frame 78 with precomputed hash %016x, got %+v", wantPreHash, latest03)
	}
	if _, _, ok := latest03.Decoded.CachedBounds(); ok {
		t.Fatal("expected 0x03 /frames ingest to skip eager jpeg.Decode")
	}
}

func TestHostWSActionAckAndConfirmRespond(t *testing.T) {
	hub, ts, st, _ := newTestServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	hostID := "host-act-1"
	secret := "secret-act-key"
	if _, err := st.SavePairedHost(hostID, "LinuxHost", "linux", secret); err != nil {
		t.Fatalf("SavePairedHost: %v", err)
	}

	hostConn, err := dialAndAuth(t, ctx, wsURL(ts.URL, "/host"), hostID, secret)
	if err != nil {
		t.Fatalf("auth /host: %v", err)
	}
	defer func() { _ = hostConn.CloseNow() }()

	// Background responder simulates host executing actions and replying with action_ack.
	ackDone := make(chan struct{})
	go func() {
		defer close(ackDone)
		for {
			msgType, raw, err := hostConn.Read(ctx)
			if err != nil {
				return
			}
			if msgType != websocket.MessageText {
				continue
			}
			var msg map[string]any
			if err := json.Unmarshal(raw, &msg); err != nil {
				continue
			}
			if msg["type"] == "action" {
				if cmd, ok := msg["command"].(map[string]any); ok {
					id, _ := cmd["id"].(string)
					ackRaw, _ := json.Marshal(map[string]any{
						"type":       "action_ack",
						"action_id":  id,
						"ok":         true,
						"latency_ms": 3.5,
					})
					_ = hostConn.Write(ctx, websocket.MessageText, ackRaw)
				}
			}
		}
	}()

	// Trigger a confirm_required local rule (cmd+q).
	res := hub.Executor().Execute(ctx, protocol.ActionCommand{
		ID:      "act-quit",
		Kind:    protocol.ActionHotkey,
		FrameID: 1,
		Args:    map[string]any{"keys": []string{"cmd", "q"}},
	})
	if res.Status != "awaiting_user" {
		t.Fatalf("expected awaiting_user, got %+v", res)
	}

	// Non-physical confirm_respond must be rejected and keep pending confirm.
	_ = hostConn.Write(
		ctx,
		websocket.MessageText,
		[]byte(`{"type":"confirm_respond","action_id":"act-quit","allow":true,"physical":false}`),
	)
	time.Sleep(50 * time.Millisecond)
	if len(hub.Executor().PendingConfirmIDs()) != 1 {
		t.Fatalf("expected pending confirm preserved after physical=false")
	}

	// Physical confirm_respond executes action via host and resolves pending confirm.
	_ = hostConn.Write(
		ctx,
		websocket.MessageText,
		[]byte(`{"type":"confirm_respond","action_id":"act-quit","allow":true,"physical":true}`),
	)
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if len(hub.Executor().PendingConfirmIDs()) == 0 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if len(hub.Executor().PendingConfirmIDs()) != 0 {
		t.Fatal("expected physical confirm_respond to resolve and execute action")
	}
	cancel()
	<-ackDone
}

func TestDNSRebindingHostCheckAndCSRFContentType(t *testing.T) {
	t.Parallel()
	hub, ts, _, _ := newTestServer(t)
	handler := hub.Handler()

	// 1. Host header validation blocks DNS rebinding with HTTP 403.
	for _, badHost := range []string{"evil.test", "evil.test:8765", "127.0.0.1.evil.test:8765", "localhost.evil.com"} {
		req := httptest.NewRequest(http.MethodGet, "http://"+badHost+"/api/status", nil)
		req.Host = badHost
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("Host %q: expected 403, got %d", badHost, rec.Code)
		}
	}
	for _, goodHost := range []string{"127.0.0.1:8765", "localhost:8765", "[::1]:8765", "localhost"} {
		req := httptest.NewRequest(http.MethodGet, "http://"+goodHost+"/api/status", nil)
		req.Host = goodHost
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("Host %q: expected 200, got %d", goodHost, rec.Code)
		}
	}

	// 2. Mutating /api/* methods reject text/plain or missing Content-Type (blocks CSRF).
	badReq, _ := http.NewRequest(
		http.MethodPost,
		ts.URL+"/api/pair/approve",
		strings.NewReader(`{"pair_id":"p1","code":"123456"}`),
	)
	badReq.Header.Set("Content-Type", "text/plain")
	resp, err := http.DefaultClient.Do(badReq)
	if err != nil {
		t.Fatalf("POST text/plain: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("expected 415 for text/plain POST /api/pair/approve, got %d", resp.StatusCode)
	}

	patchBad, _ := http.NewRequest(http.MethodPatch, ts.URL+"/api/settings", strings.NewReader(`{"enabled":false}`))
	patchBad.Header.Set("Content-Type", "text/plain")
	resp, err = http.DefaultClient.Do(patchBad)
	if err != nil {
		t.Fatalf("PATCH text/plain: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("expected 415 for text/plain PATCH /api/settings, got %d", resp.StatusCode)
	}

	// 3. POST /api/stop is explicitly exempt so emergency stop always works.
	stopReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/stop", strings.NewReader("stop"))
	stopReq.Header.Set("Content-Type", "text/plain")
	stopResp, err := http.DefaultClient.Do(stopReq)
	if err != nil {
		t.Fatalf("POST /api/stop text/plain: %v", err)
	}
	_ = stopResp.Body.Close()
	if stopResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for POST /api/stop without application/json, got %d", stopResp.StatusCode)
	}
}

func TestPairApproveRequiresCodeRateLimitsAndRedactsStatus(t *testing.T) {
	t.Parallel()
	_, ts, _, _ := newTestServer(t)

	// Start a pending pair.
	startResp, err := http.Post(
		ts.URL+"/api/pair/start",
		"application/json",
		strings.NewReader(`{"device_name":"Laptop","platform":"linux"}`),
	)
	if err != nil || startResp.StatusCode != http.StatusOK {
		t.Fatalf("pair/start failed: %v", err)
	}
	var ps protocol.PairSession
	_ = json.NewDecoder(startResp.Body).Decode(&ps)
	_ = startResp.Body.Close()

	// GET /api/status and GET /api/pair/status MUST NEVER leak ps.Code.
	for _, ep := range []string{"/api/status", "/api/pair/status"} {
		r, err := http.Get(ts.URL + ep)
		if err != nil {
			t.Fatalf("GET %s: %v", ep, err)
		}
		raw, _ := io.ReadAll(r.Body)
		_ = r.Body.Close()
		if strings.Contains(string(raw), ps.Code) || strings.Contains(string(raw), `"code"`) {
			t.Fatalf("GET %s leaked pairing code! body=%s", ep, string(raw))
		}
		if !strings.Contains(string(raw), ps.PairID) {
			t.Fatalf("GET %s missing pair_id %s: body=%s", ep, ps.PairID, string(raw))
		}
	}

	// Self-pair without code MUST be rejected (400).
	noCodeBody, _ := json.Marshal(map[string]string{"pair_id": ps.PairID})
	r, err := http.Post(ts.URL+"/api/pair/approve", "application/json", bytes.NewReader(noCodeBody))
	if err != nil {
		t.Fatalf("approve without code: %v", err)
	}
	_ = r.Body.Close()
	if r.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 when approving without code, got %d", r.StatusCode)
	}

	// 5 wrong codes invalidate/delete the pending pair.
	wrongCode := "000000"
	if wrongCode == ps.Code {
		wrongCode = "999999"
	}
	for i := 0; i < 5; i++ {
		badBody, _ := json.Marshal(map[string]string{"pair_id": ps.PairID, "code": wrongCode})
		resp, err := http.Post(ts.URL+"/api/pair/approve", "application/json", bytes.NewReader(badBody))
		if err != nil {
			t.Fatalf("wrong code attempt %d: %v", i+1, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("attempt %d: expected 403, got %d", i+1, resp.StatusCode)
		}
	}

	// Even the real code MUST fail with 404 after 5 wrong attempts invalidated the pair.
	realBody, _ := json.Marshal(map[string]string{"pair_id": ps.PairID, "code": ps.Code})
	resp, err := http.Post(ts.URL+"/api/pair/approve", "application/json", bytes.NewReader(realBody))
	if err != nil {
		t.Fatalf("approve after invalidation: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 after pending pair invalidated, got %d", resp.StatusCode)
	}

	// Code-only pairing (pair_id omitted) MUST succeed via constant-time scan.
	startResp2, err := http.Post(
		ts.URL+"/api/pair/start",
		"application/json",
		strings.NewReader(`{"device_name":"CodeOnlyMac","platform":"macos"}`),
	)
	if err != nil || startResp2.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/pair/start #2 failed: err=%v", err)
	}
	var ps2 protocol.PairSession
	_ = json.NewDecoder(startResp2.Body).Decode(&ps2)
	_ = startResp2.Body.Close()

	noIDBody, _ := json.Marshal(map[string]string{"code": ps2.Code})
	r, err = http.Post(ts.URL+"/api/pair/approve", "application/json", bytes.NewReader(noIDBody))
	if err != nil {
		t.Fatalf("approve with code only: %v", err)
	}
	_ = r.Body.Close()
	if r.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 when approving with code only, got %d", r.StatusCode)
	}
}

func TestConfirmRespondNoDeadlockAndNotifiesLiveSession(t *testing.T) {
	t.Parallel()
	hub, ts, st, sentCh := newTestServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	hostID := "host-deadlock-1"
	secret := "secret-deadlock-key"
	if _, err := st.SavePairedHost(hostID, "DevMac", "macos", secret); err != nil {
		t.Fatalf("SavePairedHost: %v", err)
	}
	if err := hub.StartSession(ctx, true); err != nil {
		t.Fatalf("StartSession: %v", err)
	}

	hostConn, err := dialAndAuth(t, ctx, wsURL(ts.URL, "/host"), hostID, secret)
	if err != nil {
		t.Fatalf("auth /host: %v", err)
	}
	defer func() { _ = hostConn.CloseNow() }()

	confirmResultCh := make(chan map[string]any, 1)
	go func() {
		for {
			msgType, raw, err := hostConn.Read(ctx)
			if err != nil {
				return
			}
			if msgType != websocket.MessageText {
				continue
			}
			var msg map[string]any
			if err := json.Unmarshal(raw, &msg); err != nil {
				continue
			}
			switch msg["type"] {
			case "action":
				if cmd, ok := msg["command"].(map[string]any); ok {
					id, _ := cmd["id"].(string)
					ackRaw, _ := json.Marshal(map[string]any{
						"type":       "action_ack",
						"action_id":  id,
						"ok":         true,
						"latency_ms": 2.0,
					})
					_ = hostConn.Write(ctx, websocket.MessageText, ackRaw)
				}
			case "confirm_result":
				select {
				case confirmResultCh <- msg:
				default:
				}
			}
		}
	}()

	waitHostDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(waitHostDeadline) {
		hub.mu.RLock()
		connected := hub.host != nil
		hub.mu.RUnlock()
		if connected {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	res := hub.Executor().Execute(ctx, protocol.ActionCommand{
		ID:      "act-nodl",
		Kind:    protocol.ActionHotkey,
		FrameID: 1,
		Args:    map[string]any{"keys": []string{"cmd", "q"}},
	})
	if res.Status != "awaiting_user" {
		t.Fatalf("expected awaiting_user, got %+v", res)
	}

	t0 := time.Now()
	_ = hostConn.Write(
		ctx,
		websocket.MessageText,
		[]byte(`{"type":"confirm_respond","action_id":"act-nodl","allow":true,"physical":true}`),
	)

	select {
	case msg := <-confirmResultCh:
		if elapsed := time.Since(t0); elapsed >= time.Second {
			t.Fatalf("confirm_respond took too long (%v), possible deadlock", elapsed)
		}
		resMap, _ := msg["result"].(map[string]any)
		if resMap["ok"] != true {
			t.Fatalf("expected confirm_result ok=true, got %+v", msg)
		}
	case <-time.After(time.Second):
		t.Fatal("confirm_respond deadlocked /host read loop (>1s)")
	}

	// Verify active LiveSession received [CONFIRMED ACTION COMPLETED] system note.
	gotNote := false
	deadline := time.After(time.Second)
	for !gotNote {
		select {
		case req := <-sentCh:
			if req.Content != nil && len(req.Content.Parts) > 0 &&
				strings.Contains(req.Content.Parts[0].Text, "[CONFIRMED ACTION COMPLETED]") {
				gotNote = true
			}
		case <-deadline:
			t.Fatal("expected [CONFIRMED ACTION COMPLETED] note sent to active LiveSession")
		}
	}
}

func TestHostReviewCancelReviewSkipAndUserYield(t *testing.T) {
	t.Parallel()
	hub, ts, st, _ := newTestServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	hostID := "host-gates-1"
	secret := "secret-gates-key"
	if _, err := st.SavePairedHost(hostID, "DevMac", "macos", secret); err != nil {
		t.Fatalf("SavePairedHost: %v", err)
	}
	hostConn, err := dialAndAuth(t, ctx, wsURL(ts.URL, "/host"), hostID, secret)
	if err != nil {
		t.Fatalf("auth /host: %v", err)
	}
	defer func() { _ = hostConn.CloseNow() }()

	// 1. review_cancel stops countdown immediately.
	outCh1 := make(chan safety.GateOutcome, 1)
	go func() {
		outCh1 <- hub.Controller().AwaitReviewPause(ctx, "rp-cancel", 5*time.Second, "sending mail")
	}()
	waitPendingGate(t, hub.Controller(), "rp-cancel")
	_ = hostConn.Write(ctx, websocket.MessageText, []byte(`{"type":"review_cancel","action_id":"rp-cancel"}`))
	select {
	case out := <-outCh1:
		if out != safety.OutcomeCancelled {
			t.Fatalf("expected OutcomeCancelled after review_cancel, got %s", out)
		}
	case <-time.After(time.Second):
		t.Fatal("review_cancel did not cancel countdown")
	}

	// 2. review_skip proceeds immediately (even without explicit physical field).
	outCh2 := make(chan safety.GateOutcome, 1)
	go func() {
		outCh2 <- hub.Controller().AwaitReviewPause(ctx, "rp-skip", 5*time.Second, "sending mail")
	}()
	waitPendingGate(t, hub.Controller(), "rp-skip")
	_ = hostConn.Write(ctx, websocket.MessageText, []byte(`{"type":"review_skip","action_id":"rp-skip"}`))
	select {
	case out := <-outCh2:
		if out != safety.OutcomeProceed {
			t.Fatalf("expected OutcomeProceed after review_skip, got %s", out)
		}
	case <-time.After(time.Second):
		t.Fatal("review_skip did not skip countdown")
	}

	// 3. safety_state: "yielded" cancels active review pauses immediately.
	outCh3 := make(chan safety.GateOutcome, 1)
	go func() {
		outCh3 <- hub.Controller().AwaitReviewPause(ctx, "rp-yield", 5*time.Second, "sending mail")
	}()
	waitPendingGate(t, hub.Controller(), "rp-yield")
	_ = hostConn.Write(
		ctx,
		websocket.MessageText,
		[]byte(`{"type":"safety_state","state":"yielded","reason":"mouse_moved"}`),
	)
	select {
	case out := <-outCh3:
		if out != safety.OutcomeCancelled {
			t.Fatalf("expected OutcomeCancelled on safety_state yielded, got %s", out)
		}
	case <-time.After(time.Second):
		t.Fatal("safety_state yielded did not cancel active review pause")
	}
}

func waitPendingGate(t *testing.T, ctrl *safety.ReviewPauseController, actionID string) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		for _, g := range ctrl.Pending() {
			if g.ActionID == actionID {
				return
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("gate %q never registered", actionID)
}

func TestStartSessionConcurrentSharesInFlight(t *testing.T) {
	t.Parallel()
	st, err := store.Open(filepath.Join(t.TempDir(), "conc.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	factoryStarted := make(chan struct{})
	releaseFactory := make(chan struct{})
	var factoryCalls atomic.Int32

	hub, err := NewHub(HubConfig{
		Store:  st,
		Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
		SessionFactory: func(ctx context.Context, cfg live.Config) (*live.Session, error) {
			if factoryCalls.Add(1) == 1 {
				close(factoryStarted)
				<-releaseFactory
			}
			cfg.LiveStarter = func(ctx context.Context, _ agent.Agent, _ agent.LiveRunConfig) (agent.LiveSession, iter.Seq2[*session.Event, error], error) {
				seq := func(yield func(*session.Event, error) bool) { <-ctx.Done() }
				return &noopLiveSession{sent: make(chan agent.LiveRequest, 4)}, seq, nil
			}
			return live.Start(ctx, cfg)
		},
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer func() { _ = hub.Close() }()

	var wg sync.WaitGroup
	err1Ch := make(chan error, 1)
	err2Ch := make(chan error, 1)
	wg.Add(1)
	go func() {
		defer wg.Done()
		err1Ch <- hub.StartSession(context.Background(), true)
	}()

	<-factoryStarted
	// Second concurrent start must wait on the in-flight start and reuse the session without error.
	wg.Add(1)
	go func() {
		defer wg.Done()
		err2Ch <- hub.StartSession(context.Background(), false)
	}()

	time.Sleep(15 * time.Millisecond)
	close(releaseFactory)
	wg.Wait()
	if err1 := <-err1Ch; err1 != nil {
		t.Fatalf("first StartSession failed: %v", err1)
	}
	if err2 := <-err2Ch; err2 != nil {
		t.Fatalf("second concurrent StartSession failed: %v", err2)
	}
	if factoryCalls.Load() != 1 {
		t.Fatalf("expected SessionFactory called once, got %d", factoryCalls.Load())
	}
	if hub.Session() == nil {
		t.Fatal("expected active shared session after concurrent StartSession")
	}
}

func TestMemoryApproveEndpoint(t *testing.T) {
	t.Parallel()
	_, ts, st, _ := newTestServer(t)

	pending, err := st.AddMemory("User uses Dvorak layout", false)
	if err != nil {
		t.Fatalf("AddMemory: %v", err)
	}
	approvedBefore, _ := st.ListApprovedMemories()
	if len(approvedBefore) != 0 {
		t.Fatalf("expected 0 approved before POST approve, got %d", len(approvedBefore))
	}

	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/memory/"+pending.ID+"/approve", strings.NewReader(`{}`))
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /api/memory/{id}/approve: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 approving memory, got %d", resp.StatusCode)
	}

	approvedAfter, _ := st.ListApprovedMemories()
	if len(approvedAfter) != 1 || approvedAfter[0].ID != pending.ID {
		t.Fatalf("expected %s approved after endpoint call, got %+v", pending.ID, approvedAfter)
	}
}

func TestFastpathUserTextOverlaysActionsSafetyAndStop(t *testing.T) {
	t.Parallel()
	hub, ts, st, sentCh := newTestServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	hostID := "host-fp-1"
	secret := "secret-fp-key"
	if _, err := st.SavePairedHost(hostID, "FastMac", "macos", secret); err != nil {
		t.Fatalf("SavePairedHost: %v", err)
	}

	// Connect observer /ws to capture fastpath HUD toasts.
	obsConn, _, err := websocket.Dial(ctx, wsURL(ts.URL, "/ws"), nil)
	if err != nil {
		t.Fatalf("dial /ws: %v", err)
	}
	defer func() { _ = obsConn.CloseNow() }()

	var (
		toastMu sync.Mutex
		toasts  []map[string]any
	)
	obsDone := make(chan struct{})
	go func() {
		defer close(obsDone)
		for {
			_, raw, err := obsConn.Read(ctx)
			if err != nil {
				return
			}
			var msg map[string]any
			if err := json.Unmarshal(raw, &msg); err != nil {
				continue
			}
			if msg["type"] == "fastpath" {
				toastMu.Lock()
				toasts = append(toasts, msg)
				toastMu.Unlock()
			}
		}
	}()

	hostConn, err := dialAndAuth(t, ctx, wsURL(ts.URL, "/host"), hostID, secret)
	if err != nil {
		t.Fatalf("auth /host: %v", err)
	}
	defer func() { _ = hostConn.CloseNow() }()

	var (
		actMu      sync.Mutex
		hostCmds   []map[string]any
		hostAckErr error
	)
	hostDone := make(chan struct{})
	go func() {
		defer close(hostDone)
		for {
			msgType, raw, err := hostConn.Read(ctx)
			if err != nil {
				return
			}
			if msgType != websocket.MessageText {
				continue
			}
			var msg map[string]any
			if err := json.Unmarshal(raw, &msg); err != nil {
				continue
			}
			if msg["type"] == "action" {
				if cmd, ok := msg["command"].(map[string]any); ok {
					actMu.Lock()
					hostCmds = append(hostCmds, cmd)
					actMu.Unlock()
					id, _ := cmd["id"].(string)
					ackRaw, _ := json.Marshal(map[string]any{
						"type":       "action_ack",
						"action_id":  id,
						"ok":         true,
						"latency_ms": 1.2,
					})
					if werr := hostConn.Write(ctx, websocket.MessageText, ackRaw); werr != nil {
						actMu.Lock()
						hostAckErr = werr
						actMu.Unlock()
					}
				}
			}
		}
	}()

	if err := hub.StartSession(context.Background(), true); err != nil {
		t.Fatalf("StartSession: %v", err)
	}

	waitForToastCount := func(want int) map[string]any {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			toastMu.Lock()
			n := len(toasts)
			var last map[string]any
			if n >= want {
				last = toasts[want-1]
			}
			toastMu.Unlock()
			if n >= want {
				return last
			}
			time.Sleep(10 * time.Millisecond)
		}
		toastMu.Lock()
		defer toastMu.Unlock()
		t.Fatalf("timed out waiting for %d fastpath toasts, got %d: %+v", want, len(toasts), toasts)
		return nil
	}

	// 1. label <text> applies overlay immediately without touching Gemini Live.
	_ = hostConn.Write(ctx, websocket.MessageText, []byte(`{"type":"user_text","text":"label Step 1: Check Logs"}`))
	t1 := waitForToastCount(1)
	if t1["kind"] != "overlay_text" || t1["ok"] != true {
		t.Fatalf("unexpected label fastpath toast: %+v", t1)
	}
	if _, hasLat := t1["latency_ms"].(float64); !hasLat {
		t.Fatalf("expected latency_ms in fastpath toast: %+v", t1)
	}
	if b := hub.Overlays().Snapshot().Banner; b == nil || b.Text != "Step 1: Check Logs" {
		t.Fatalf("expected overlay banner set by fastpath label, got %+v", b)
	}

	// 2. clear overlays removes transient overlays immediately.
	_, _ = hub.Overlays().
		AddAnnotation(protocol.Annotation{ID: "fp-a1", Kind: protocol.AnnotationCircle, X: 100, Y: 100})
	_ = hostConn.Write(ctx, websocket.MessageText, []byte(`{"type":"user_text","text":"clear overlays"}`))
	t2 := waitForToastCount(2)
	if t2["kind"] != "overlay_clear" || t2["ok"] != true {
		t.Fatalf("unexpected clear fastpath toast: %+v", t2)
	}
	if len(hub.Overlays().Snapshot().Annotations) != 0 {
		t.Fatal("expected overlays cleared by fastpath")
	}

	// 3. scroll down executes directly via Executor -> /host without waiting for Gemini Live.
	_ = hostConn.Write(ctx, websocket.MessageText, []byte(`{"type":"user_text","text":"scroll down"}`))
	t3 := waitForToastCount(3)
	if t3["kind"] != "action" || t3["ok"] != true || t3["status"] != "ok" {
		t.Fatalf("unexpected scroll fastpath toast: %+v", t3)
	}
	actMu.Lock()
	if hostAckErr != nil {
		t.Fatalf("host ack write err: %v", hostAckErr)
	}
	if len(hostCmds) != 1 || hostCmds[0]["kind"] != string(protocol.ActionScroll) {
		t.Fatalf("expected 1 scroll command sent to host, got %+v", hostCmds)
	}
	actMu.Unlock()

	// Verify none of the fastpath commands reached Gemini Live.
	select {
	case req := <-sentCh:
		t.Fatalf("expected fastpath commands to bypass Gemini Live, got %+v", req)
	case <-time.After(30 * time.Millisecond):
	}

	// 4. Local safety rules STILL apply on fastpath OS actions (denylisted 1Password blocks undo).
	_ = hostConn.Write(
		ctx,
		websocket.MessageText,
		[]byte(`{"type":"ax_info","focused_app":"1Password","focused_window":"Vault"}`),
	)
	time.Sleep(25 * time.Millisecond)
	_ = hostConn.Write(ctx, websocket.MessageText, []byte(`{"type":"user_text","text":"undo"}`))
	t4 := waitForToastCount(4)
	if t4["ok"] != false || t4["status"] != "blocked" {
		t.Fatalf("expected fastpath undo in 1Password blocked by safety rules, got %+v", t4)
	}
	actMu.Lock()
	if len(hostCmds) != 1 {
		t.Fatalf("blocked fastpath undo must not execute on host, got %d host cmds", len(hostCmds))
	}
	actMu.Unlock()

	// 5. Multi-clause sentence bypasses fastpath and reaches Gemini Live.
	_ = hostConn.Write(ctx, websocket.MessageText, []byte(`{"type":"user_text","text":"scroll down and click buy"}`))
	select {
	case req := <-sentCh:
		if req.Content == nil || len(req.Content.Parts) == 0 {
			t.Fatalf("expected multi-clause text forwarded to Gemini Live, got %+v", req)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for multi-clause user_text to reach Gemini Live")
	}

	// 6. stop cancels active session immediately and emits fastpath audit entry.
	_ = hostConn.Write(ctx, websocket.MessageText, []byte(`{"type":"user_text","text":"stop"}`))
	t5 := waitForToastCount(5)
	if t5["kind"] != "stop" || t5["ok"] != true {
		t.Fatalf("unexpected stop fastpath toast: %+v", t5)
	}
	if hub.Session() != nil {
		t.Fatal("expected fastpath stop to close active Live session")
	}

	auditItems, err := st.ListAudit(20, 0)
	if err != nil {
		t.Fatalf("ListAudit: %v", err)
	}
	fpAudits := 0
	for _, item := range auditItems {
		if item.Kind == "fastpath" {
			if _, ok := item.Detail["latency_ms"].(float64); !ok {
				t.Fatalf("fastpath audit entry missing latency_ms: %+v", item)
			}
			fpAudits++
		}
	}
	if fpAudits < 5 {
		t.Fatalf("expected >=5 fastpath audit entries, got %d", fpAudits)
	}

	cancel()
	<-obsDone
	<-hostDone
}

func TestHostLocateTextAndPointerToleranceSettings(t *testing.T) {
	t.Parallel()
	hub, ts, st, _ := newTestServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Verify pointer_tolerance round-trip and validation over PATCH /api/settings.
	req, _ := http.NewRequest(
		http.MethodPatch,
		ts.URL+"/api/settings",
		strings.NewReader(`{"pointer_tolerance":"controller"}`),
	)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("PATCH pointer_tolerance=controller failed: err=%v resp=%v", err, resp)
	}
	var updated protocol.Settings
	_ = json.NewDecoder(resp.Body).Decode(&updated)
	_ = resp.Body.Close()
	if updated.PointerTolerance != protocol.PointerToleranceController {
		t.Fatalf("expected pointer_tolerance=controller, got %q", updated.PointerTolerance)
	}

	badReq, _ := http.NewRequest(
		http.MethodPatch,
		ts.URL+"/api/settings",
		strings.NewReader(`{"pointer_tolerance":"invalid"}`),
	)
	badReq.Header.Set("Content-Type", "application/json")
	badResp, err := http.DefaultClient.Do(badReq)
	if err != nil {
		t.Fatalf("PATCH invalid pointer_tolerance: %v", err)
	}
	_ = badResp.Body.Close()
	if badResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid pointer_tolerance, got %d", badResp.StatusCode)
	}

	// Verify Hub implements live.TextLocater and wires locate_text / locate_text_result.
	var _ live.TextLocater = hub

	hostID := "host-ocr-1"
	secret := "secret-ocr-key"
	if _, err := st.SavePairedHost(hostID, "VisionMac", "macos", secret); err != nil {
		t.Fatalf("SavePairedHost: %v", err)
	}
	hostConn, err := dialAndAuth(t, ctx, wsURL(ts.URL, "/host"), hostID, secret)
	if err != nil {
		t.Fatalf("auth /host: %v", err)
	}
	defer func() { _ = hostConn.CloseNow() }()

	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			msgType, raw, err := hostConn.Read(ctx)
			if err != nil {
				return
			}
			if msgType != websocket.MessageText {
				continue
			}
			var msg map[string]any
			if err := json.Unmarshal(raw, &msg); err != nil {
				continue
			}
			if msg["type"] == "locate_text" {
				reqID, _ := msg["request_id"].(string)
				q, _ := msg["query"].(string)
				reply := map[string]any{
					"type":       "locate_text_result",
					"request_id": reqID,
					"ok":         false,
				}
				if q == "Submit" {
					reply["ok"] = true
					reply["x"] = 640
					reply["y"] = 220
				}
				b, _ := json.Marshal(reply)
				_ = hostConn.Write(ctx, websocket.MessageText, b)
			}
		}
	}()

	x, y, ok := hub.LocateText(ctx, "Submit")
	if !ok || x != 640 || y != 220 {
		t.Fatalf("expected LocateText(Submit)=(640,220,true), got (%d,%d,%v)", x, y, ok)
	}
	_, _, okMiss := hub.LocateText(ctx, "Nonexistent")
	if okMiss {
		t.Fatal("expected LocateText(Nonexistent)=false")
	}

	cancel()
	<-done
}

type warmupProbeStub struct {
	warmed atomic.Bool
}

func (w *warmupProbeStub) Evaluate(ctx context.Context, sctx safety.Context) protocol.SafetyVerdict {
	return protocol.SafetyVerdict{Tier: protocol.TierSafe, Source: protocol.SourceDecisionsAPI}
}

func (w *warmupProbeStub) Warmup(ctx context.Context) {
	w.warmed.Store(true)
}

func TestDecisionsRouterUserTextIntegrationWarmupAndPointOnly(t *testing.T) {
	t.Parallel()
	var (
		routerWarmupCalls atomic.Int32
		routerRouteCalls  atomic.Int32
	)
	decisionsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if qs, ok := req["questions"].(map[string]any); ok {
			if _, isWarmup := qs["ok"]; isWarmup {
				routerWarmupCalls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"answers":{"ok":{"noul":true}}}`))
				return
			}
		}
		routerRouteCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"answers": map[string]any{
				"chunk_status": map[string]any{
					"choice":        "act_now",
					"probabilities": map[string]any{"act_now": 0.97},
				},
				"action_kind": map[string]any{
					"choice":        "escalate_helium",
					"probabilities": map[string]any{"escalate_helium": 0.97},
				},
				"is_risky":             map[string]any{"probabilities": map[string]any{"true": 0.01}},
				"needs_deep_reasoning": map[string]any{"probabilities": map[string]any{"true": 0.02}},
			},
		})
	}))
	defer decisionsSrv.Close()

	st, err := store.Open(filepath.Join(t.TempDir(), "adk-computer-use-dr.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	probeStub := &warmupProbeStub{}
	router := fastpath.NewDecisionsRouter(fastpath.DecisionsRouterConfig{
		Endpoint:   decisionsSrv.URL,
		APIKey:     "test-api-key",
		Timeout:    time.Second,
		HTTPClient: decisionsSrv.Client(),
	})

	sentCh := make(chan agent.LiveRequest, 32)
	hub, err := NewHub(HubConfig{
		Store:           st,
		Safety:          safety.NewEngine(safety.EngineConfig{Probe: probeStub, ProbeEnabled: true}),
		DecisionsRouter: router,
		SessionFactory: func(ctx context.Context, cfg live.Config) (*live.Session, error) {
			cfg.LiveStarter = func(ctx context.Context, _ agent.Agent, _ agent.LiveRunConfig) (agent.LiveSession, iter.Seq2[*session.Event, error], error) {
				seq := func(yield func(*session.Event, error) bool) {
					<-ctx.Done()
				}
				return &noopLiveSession{sent: sentCh}, seq, nil
			}
			return live.Start(ctx, cfg)
		},
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })

	// Hub.Warmup warms safety engine and DecisionsRouter concurrently.
	hub.Warmup(context.Background())
	if !probeStub.warmed.Load() {
		t.Fatal("expected Hub.Warmup to warm safety engine")
	}
	if routerWarmupCalls.Load() < 1 {
		t.Fatal("expected Hub.Warmup to warm DecisionsRouter")
	}

	ts := httptest.NewServer(hub.Handler())
	t.Cleanup(ts.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	hostID := "host-dr-1"
	secret := "secret-dr-key"
	if _, err := st.SavePairedHost(hostID, "RouterMac", "macos", secret); err != nil {
		t.Fatalf("SavePairedHost: %v", err)
	}

	obsConn, _, err := websocket.Dial(ctx, wsURL(ts.URL, "/ws"), nil)
	if err != nil {
		t.Fatalf("dial /ws: %v", err)
	}
	defer func() { _ = obsConn.CloseNow() }()

	var (
		toastMu sync.Mutex
		toasts  []map[string]any
	)
	obsDone := make(chan struct{})
	go func() {
		defer close(obsDone)
		for {
			_, raw, err := obsConn.Read(ctx)
			if err != nil {
				return
			}
			var msg map[string]any
			if err := json.Unmarshal(raw, &msg); err != nil {
				continue
			}
			if msg["type"] == "fastpath" {
				toastMu.Lock()
				toasts = append(toasts, msg)
				toastMu.Unlock()
			}
		}
	}()

	hostConn, err := dialAndAuth(t, ctx, wsURL(ts.URL, "/host"), hostID, secret)
	if err != nil {
		t.Fatalf("auth /host: %v", err)
	}
	defer func() { _ = hostConn.CloseNow() }()

	var (
		actMu    sync.Mutex
		hostCmds []map[string]any
	)
	hostDone := make(chan struct{})
	go func() {
		defer close(hostDone)
		for {
			msgType, raw, err := hostConn.Read(ctx)
			if err != nil {
				return
			}
			if msgType != websocket.MessageText {
				continue
			}
			var msg map[string]any
			if err := json.Unmarshal(raw, &msg); err != nil {
				continue
			}
			if msg["type"] == "action" {
				if cmd, ok := msg["command"].(map[string]any); ok {
					actMu.Lock()
					hostCmds = append(hostCmds, cmd)
					actMu.Unlock()
					id, _ := cmd["id"].(string)
					ackRaw, _ := json.Marshal(map[string]any{
						"type":       "action_ack",
						"action_id":  id,
						"ok":         true,
						"latency_ms": 1.0,
					})
					_ = hostConn.Write(ctx, websocket.MessageText, ackRaw)
				}
			}
		}
	}()

	if err := hub.StartSession(context.Background(), true); err != nil {
		t.Fatalf("StartSession: %v", err)
	}

	waitToast := func(want int) map[string]any {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			toastMu.Lock()
			n := len(toasts)
			var item map[string]any
			if n >= want {
				item = toasts[want-1]
			}
			toastMu.Unlock()
			if n >= want {
				return item
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %d fastpath toasts", want)
		return nil
	}

	// 1. Tier-0 scroll executes in <10us and primes follow-up memory with 0 Decisions calls.
	_ = hostConn.Write(ctx, websocket.MessageText, []byte(`{"type":"user_text","text":"scroll down"}`))
	t1 := waitToast(1)
	if t1["kind"] != "action" || t1["ok"] != true {
		t.Fatalf("unexpected Tier-0 scroll toast: %+v", t1)
	}
	if routerRouteCalls.Load() != 0 {
		t.Fatalf("expected 0 router HTTP calls for Tier-0 scroll, got %d", routerRouteCalls.Load())
	}

	// 2. Follow-up "a little more" hits Tier-0 <10us without any Decisions HTTP call!
	_, _ = hub.Mailbox().Update(2, 128, 128, makeValidJPEG(t))
	_ = hostConn.Write(ctx, websocket.MessageText, []byte(`{"type":"user_text","text":"a little more"}`))
	t2 := waitToast(2)
	if t2["kind"] != "action" || t2["ok"] != true {
		t.Fatalf("unexpected Tier-0 scroll follow-up toast: %+v", t2)
	}
	if routerRouteCalls.Load() != 0 {
		t.Fatalf("expected Tier-0 follow-up to skip Decisions, got %d calls", routerRouteCalls.Load())
	}

	// 3. Tier-0 overlay clear executes immediately without waking Gemini Live.
	_, _ = hub.Overlays().
		AddAnnotation(protocol.Annotation{ID: "dr-a1", Kind: protocol.AnnotationCircle, X: 200, Y: 200})
	_ = hostConn.Write(ctx, websocket.MessageText, []byte(`{"type":"user_text","text":"clear overlays"}`))
	t3 := waitToast(3)
	if t3["kind"] != "overlay_clear" {
		t.Fatalf("unexpected Tier-0 overlay_clear toast: %+v", t3)
	}
	if len(hub.Overlays().Snapshot().Annotations) != 0 {
		t.Fatal("expected overlays cleared by Tier-0 fastpath")
	}

	waitUserContent := func() agent.LiveRequest {
		t.Helper()
		deadline := time.After(time.Second)
		for {
			select {
			case req := <-sentCh:
				if req.Content != nil {
					return req
				}
			case <-deadline:
				t.Fatal("timed out waiting for user Content turn on Gemini Live")
				return agent.LiveRequest{}
			}
		}
	}

	// 4. Point-only request sets pointOnlyTurn=true on Gemini Live without string-tagging.
	pointReqText := "where is the gear icon on the toolbar?"
	_ = hostConn.Write(ctx, websocket.MessageText, []byte(`{"type":"user_text","text":"`+pointReqText+`"}`))
	reqPoint := waitUserContent()
	if !hub.Session().IsPointOnlyTurn() {
		t.Fatal("expected point-only request to activate live.Session pointOnlyTurn guard")
	}
	lastPart := reqPoint.Content.Parts[len(reqPoint.Content.Parts)-1]
	if lastPart.Text != pointReqText {
		t.Fatalf("expected clean untagged text %q forwarded to Live, got %q", pointReqText, lastPart.Text)
	}

	// 5. Normal full-agent request falls through cleanly and clears pointOnlyTurn.
	_ = hostConn.Write(
		ctx,
		websocket.MessageText,
		[]byte(`{"type":"user_text","text":"click the blue Send button to email the board"}`),
	)
	_ = waitUserContent()
	if hub.Session().IsPointOnlyTurn() {
		t.Fatal("expected normal full-agent request to clear pointOnlyTurn")
	}

	// 6. Tier-0 stop closes active session immediately.
	_ = hostConn.Write(ctx, websocket.MessageText, []byte(`{"type":"user_text","text":"stop"}`))
	t4 := waitToast(4)
	if t4["kind"] != "stop" {
		t.Fatalf("unexpected Tier-0 stop toast: %+v", t4)
	}
	if hub.Session() != nil {
		t.Fatal("expected Tier-0 stop to close active Live session")
	}

	cancel()
	<-obsDone
	<-hostDone
}

func dialAndAuthWithHello(
	t *testing.T,
	ctx context.Context,
	url, hostID, secret string,
	capabilities []string,
) (*websocket.Conn, error) {
	t.Helper()
	conn, _, err := websocket.Dial(ctx, url, nil)
	if err != nil {
		return nil, err
	}
	helloRaw, _ := json.Marshal(map[string]any{
		"type":         "hello",
		"host_id":      hostID,
		"platform":     "chrome-cdp",
		"capabilities": capabilities,
	})
	if err := conn.Write(ctx, websocket.MessageText, helloRaw); err != nil {
		_ = conn.CloseNow()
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
		t.Fatalf("expected challenge frame, got %s", string(raw))
	}

	sig := protocol.SignChallenge(hostID, secret, chal.Challenge)
	authRaw, _ := json.Marshal(map[string]any{
		"type":      "auth",
		"host_id":   hostID,
		"signature": sig,
	})
	if err := conn.Write(ctx, websocket.MessageText, authRaw); err != nil {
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
		_ = conn.CloseNow()
		return nil, err
	}
	return conn, nil
}

func TestLocateTextSkipsImmediatelyWithoutCapability(t *testing.T) {
	t.Parallel()
	hub, ts, st, _ := newTestServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	hostID := "host-cdp-caps"
	secret := "secret-cdp-caps"
	if _, err := st.SavePairedHost(hostID, "ChromeCDP", "chrome-cdp", secret); err != nil {
		t.Fatalf("SavePairedHost: %v", err)
	}

	// Host advertises CDP capabilities WITHOUT "locate_text".
	hostConn, err := dialAndAuthWithHello(t, ctx, wsURL(ts.URL, "/host"), hostID, secret, []string{
		"capture_crop_phash", "request_frame", "inspect_ax",
	})
	if err != nil {
		t.Fatalf("auth /host with hello: %v", err)
	}
	defer func() { _ = hostConn.CloseNow() }()

	var locateRequests atomic.Int32
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			mt, raw, err := hostConn.Read(ctx)
			if err != nil {
				return
			}
			if mt != websocket.MessageText {
				continue
			}
			var msg map[string]any
			if json.Unmarshal(raw, &msg) == nil && msg["type"] == "locate_text" {
				locateRequests.Add(1)
			}
		}
	}()

	t0 := time.Now()
	x, y, ok := hub.LocateText(ctx, "Send")
	elapsed := time.Since(t0)
	if ok || x != 0 || y != 0 {
		t.Fatalf("expected LocateText=(0,0,false) without capability, got (%d,%d,%v)", x, y, ok)
	}
	if elapsed > 25*time.Millisecond {
		t.Fatalf(
			"expected immediate <25ms return without locate_text capability (avoiding 250ms timeout), took %v",
			elapsed,
		)
	}
	if locateRequests.Load() != 0 {
		t.Fatalf("expected 0 locate_text messages sent to non-OCR host, got %d", locateRequests.Load())
	}

	cancel()
	<-done
}

func TestUserTextCancelsStaleReviewPauseAndFiltersVoiceAmbient(t *testing.T) {
	t.Parallel()
	decisionsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		var text string
		if inputs, ok := req["input"].([]any); ok && len(inputs) > 0 {
			for _, raw := range inputs {
				if blk, ok := raw.(map[string]any); ok {
					if s, ok := blk["text"].(string); ok {
						text = s
						if strings.HasPrefix(s, "User utterance:") {
							break
						}
					}
				}
			}
		}
		directedProb := 0.98
		if strings.Contains(strings.ToLower(text), "grab lunch") {
			directedProb = 0.05
		}
		resp := map[string]any{
			"answers": map[string]any{
				"quick_action": map[string]any{
					"choice":        "needs_full_agent",
					"probabilities": map[string]any{"needs_full_agent": 0.99},
				},
				"is_point_only":            map[string]any{"probabilities": map[string]any{"true": 0.01}},
				"is_directed_at_assistant": map[string]any{"probabilities": map[string]any{"true": directedProb}},
				"is_risky":                 map[string]any{"probabilities": map[string]any{"true": 0.01}},
			},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer decisionsSrv.Close()

	st, err := store.Open(filepath.Join(t.TempDir(), "adk-computer-use-steer.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	router := fastpath.NewDecisionsRouter(fastpath.DecisionsRouterConfig{
		Endpoint:   decisionsSrv.URL,
		APIKey:     "test-api-key",
		Timeout:    time.Second,
		HTTPClient: decisionsSrv.Client(),
	})

	sentCh := make(chan agent.LiveRequest, 32)
	hub, err := NewHub(HubConfig{
		Store:           st,
		Safety:          safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
		DecisionsRouter: router,
		SessionFactory: func(ctx context.Context, cfg live.Config) (*live.Session, error) {
			cfg.LiveStarter = func(ctx context.Context, _ agent.Agent, _ agent.LiveRunConfig) (agent.LiveSession, iter.Seq2[*session.Event, error], error) {
				seq := func(yield func(*session.Event, error) bool) { <-ctx.Done() }
				return &noopLiveSession{sent: sentCh}, seq, nil
			}
			return live.Start(ctx, cfg)
		},
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })

	ts := httptest.NewServer(hub.Handler())
	t.Cleanup(ts.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	hostID := "host-steer-1"
	secret := "secret-steer-key"
	if _, err := st.SavePairedHost(hostID, "SteerMac", "macos", secret); err != nil {
		t.Fatalf("SavePairedHost: %v", err)
	}
	hostConn, err := dialAndAuth(t, ctx, wsURL(ts.URL, "/host"), hostID, secret)
	if err != nil {
		t.Fatalf("auth /host: %v", err)
	}
	defer func() { _ = hostConn.CloseNow() }()

	if err := hub.StartSession(ctx, true); err != nil {
		t.Fatalf("StartSession: %v", err)
	}

	// 1. Ambient voice chatter (!IsDirected with source="voice") is suppressed, logged as ambient_ignored,
	//    and does NOT cancel an active review pause.
	outCh := make(chan safety.GateOutcome, 1)
	go func() {
		outCh <- hub.Controller().AwaitReviewPause(ctx, "rp-ambient", 5*time.Second, "sending mail")
	}()
	waitPendingGate(t, hub.Controller(), "rp-ambient")

	_ = hostConn.Write(
		ctx,
		websocket.MessageText,
		[]byte(`{"type":"user_text","text":"hey Bob want to grab lunch later?","source":"voice"}`),
	)
	deadline := time.Now().Add(time.Second)
	foundAmbientAudit := false
	for time.Now().Before(deadline) {
		items, _ := st.ListAudit(20, 0)
		for _, it := range items {
			if it.Kind == "ambient_ignored" {
				foundAmbientAudit = true
				break
			}
		}
		if foundAmbientAudit {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !foundAmbientAudit {
		t.Fatal("expected ambient_ignored audit log entry for voice ambient chatter")
	}
	select {
	case req := <-sentCh:
		if req.Content != nil {
			t.Fatalf("ambient voice chatter must not be forwarded to Live, got %+v", req)
		}
	case <-time.After(30 * time.Millisecond):
	}
	select {
	case out := <-outCh:
		t.Fatalf("ambient voice chatter should not cancel active review pause, got %s", out)
	default:
	}

	// 2. Typed composer text is ALWAYS directed at ADK Computer Use (even if router scores !IsDirected)
	//    AND immediately cancels the stale review pause before forwarding.
	_ = hostConn.Write(
		ctx,
		websocket.MessageText,
		[]byte(`{"type":"user_text","text":"grab lunch menu from bookmarks"}`),
	)
	select {
	case out := <-outCh:
		if out != safety.OutcomeCancelled {
			t.Fatalf("expected stale review pause cancelled by new typed user_text, got %s", out)
		}
	case <-time.After(time.Second):
		t.Fatal("typed user_text did not cancel stale review pause")
	}
	select {
	case req := <-sentCh:
		if req.Content == nil || len(req.Content.Parts) == 0 ||
			req.Content.Parts[len(req.Content.Parts)-1].Text != "grab lunch menu from bookmarks" {
			t.Fatalf("expected typed composer text forwarded to Live, got %+v", req)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for typed composer text on Live")
	}

	// 3. action_result carrying pre_move AX fields updates Hub desktopMeta synchronously.
	_ = hostConn.Write(
		ctx,
		websocket.MessageText,
		[]byte(
			`{"type":"action_result","action_id":"premove-ax","ok":true,"focused_app":"Chrome (Sandbox)","focused_window":"CloudMail","ax_role":"AXButton","target_label":"Send"}`,
		),
	)
	deadline = time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		info := hub.currentFrameInfo()
		if info.AXRole == "AXButton" && info.TargetLabel == "Send" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	info := hub.currentFrameInfo()
	if info.AXRole != "AXButton" || info.TargetLabel != "Send" || info.FocusedApp != "Chrome (Sandbox)" {
		t.Fatalf("expected action_result AX fields applied to desktopMeta, got %+v", info)
	}
}

func TestNewHubAIStudioOnlyModeInitializesProbeAndRouter(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "AIzaSyHUBTESTKEY123") //gitleaks:allow
	t.Setenv("GOOGLE_API_KEY", "")
	t.Setenv("ADK_COMPUTER_USE_BACKEND", "aistudio")
	t.Setenv("ADK_COMPUTER_USE_PROJECT", "")
	t.Setenv("GOOGLE_CLOUD_PROJECT", "ambient-shell-gcp-project")
	t.Setenv("ADK_COMPUTER_USE_DECISIONS_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_LIVE_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_PLANNER_MODEL", "")

	st, err := store.Open(filepath.Join(t.TempDir(), "adk-computer-use-aistudio.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	hub, err := NewHub(HubConfig{Store: st})
	if err != nil {
		t.Fatalf("NewHub(AI Studio): %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })

	if hub.Safety() == nil || hub.Safety().Probe == nil || hub.Safety().Verifier == nil {
		t.Fatalf("expected NewHub to initialize DecisionsProbe and ReasoningVerifier in AI Studio mode")
	}
	probe, ok := hub.Safety().Probe.(*safety.DecisionsProbe)
	if !ok {
		t.Fatalf("expected *safety.DecisionsProbe, got %T", hub.Safety().Probe)
	}
	rawProbeReq, _, err := probe.BuildRequest(safety.Context{
		Action: protocol.ActionCommand{ID: "p1", Kind: protocol.ActionClick, Args: map[string]any{"x": 100, "y": 100}},
	}, nil)
	if err != nil {
		t.Fatalf("probe.BuildRequest: %v", err)
	}
	var probeBody map[string]any
	if err := json.Unmarshal(rawProbeReq, &probeBody); err != nil {
		t.Fatalf("unmarshal probe request: %v", err)
	}
	if probeBody["model"] != safety.DefaultAIStudioDecisionsModel {
		t.Fatalf("probe model = %v, want %q", probeBody["model"], safety.DefaultAIStudioDecisionsModel)
	}

	router := hub.DecisionsRouter()
	if router == nil || !router.Enabled() {
		t.Fatalf("expected NewHub to initialize enabled DecisionsRouter in AI Studio mode with zero GCP project")
	}
	if probe.Client() == nil || probe.Client() != router.Client() {
		t.Fatalf(
			"expected DecisionsProbe and DecisionsRouter to share ONE *decisions.Client, got probe=%p router=%p",
			probe.Client(),
			router.Client(),
		)
	}
	var routerBody map[string]any
	if err := json.Unmarshal(router.BuildRequest("scroll down please"), &routerBody); err != nil {
		t.Fatalf("unmarshal router request: %v", err)
	}
	if routerBody["model"] != fastpath.DefaultAIStudioDecisionsModel {
		t.Fatalf("router model = %v, want %q", routerBody["model"], fastpath.DefaultAIStudioDecisionsModel)
	}

	settings, err := st.GetSettings()
	if err != nil {
		t.Fatalf("GetSettings: %v", err)
	}
	liveModel, liveCfg, err := live.ResolveLiveConfig(settings)
	if err != nil {
		t.Fatalf("ResolveLiveConfig: %v", err)
	}
	if liveCfg.Backend != genai.BackendGeminiAPI || liveModel != live.DefaultAIStudioLiveModel {
		t.Fatalf(
			"ResolveLiveConfig = (backend=%v model=%q), want (BackendGeminiAPI, %q)",
			liveCfg.Backend,
			liveModel,
			live.DefaultAIStudioLiveModel,
		)
	}
	if got := live.ResolvePlannerModel(settings); got != live.DefaultAIStudioPlannerModel {
		t.Fatalf("ResolvePlannerModel = %q, want %q", got, live.DefaultAIStudioPlannerModel)
	}
}

func TestHubSharedDecisionsClientSingleWarmup(t *testing.T) {
	t.Parallel()
	var warmupHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		warmupHits.Add(1)
		time.Sleep(15 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"answers":{"ok":{"noul":true}}}`))
	}))
	defer srv.Close()

	st, err := store.Open(filepath.Join(t.TempDir(), "adk-computer-use-shared-warmup.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	shared := decisions.NewClient(decisions.Config{
		APIKey:     "shared-key",
		Endpoint:   srv.URL,
		HTTPClient: srv.Client(),
	})
	probe := safety.NewDecisionsProbe(safety.DecisionsProbeConfig{Client: shared})
	eng := safety.NewEngine(safety.EngineConfig{Probe: probe, ProbeEnabled: true})
	router := fastpath.NewDecisionsRouter(fastpath.DecisionsRouterConfig{Client: shared})

	hub, err := NewHub(HubConfig{
		Store:           st,
		Safety:          eng,
		DecisionsRouter: router,
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })

	hub.Warmup(context.Background())
	if got := warmupHits.Load(); got != 1 {
		t.Fatalf("Hub.Warmup with shared *decisions.Client sent %d HTTP requests, want 1", got)
	}
}

func TestLocalHostEphemeralAutoPairAuth(t *testing.T) {
	t.Parallel()
	st, err := store.Open(filepath.Join(t.TempDir(), "adk-computer-use-local.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	const localID = "local-desktop"
	const localSecret = "a1b2c3d4e5f60718293a4b5c6d7e8f90a1b2c3d4e5f60718293a4b5c6d7e8f90" //gitleaks:allow

	hub, err := NewHub(HubConfig{
		Store:           st,
		Safety:          safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
		LocalHostID:     localID,
		LocalHostSecret: localSecret,
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })

	ts := httptest.NewServer(hub.Handler())
	t.Cleanup(ts.Close)

	// Ephemeral local credential must NEVER be persisted to SQLite.
	hosts, err := st.ListPairedHosts(true)
	if err != nil {
		t.Fatalf("ListPairedHosts: %v", err)
	}
	if len(hosts) != 0 {
		t.Fatalf("expected 0 paired hosts in SQLite, got %d", len(hosts))
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Wrong HMAC on /host must close with 4403.
	if _, err := dialAndAuth(
		t,
		ctx,
		wsURL(ts.URL, "/host"),
		localID,
		"wrong-secret",
	); websocket.CloseStatus(
		err,
	) != StatusAuthFailed {
		t.Fatalf("expected 4403 on bad /host HMAC, got status=%v err=%v", websocket.CloseStatus(err), err)
	}

	// Wrong HMAC on /frames must close with 4403.
	if _, err := dialAndAuth(
		t,
		ctx,
		wsURL(ts.URL, "/frames"),
		localID,
		"wrong-secret",
	); websocket.CloseStatus(
		err,
	) != StatusAuthFailed {
		t.Fatalf("expected 4403 on bad /frames HMAC, got status=%v err=%v", websocket.CloseStatus(err), err)
	}

	// Unknown host ID must close with 4403.
	if _, err := dialAndAuth(
		t,
		ctx,
		wsURL(ts.URL, "/host"),
		"other-host",
		localSecret,
	); websocket.CloseStatus(
		err,
	) != StatusAuthFailed {
		t.Fatalf("expected 4403 on unknown host_id, got status=%v err=%v", websocket.CloseStatus(err), err)
	}

	// Valid HMAC on /host authenticates immediately with zero pairing.
	hostConn, err := dialAndAuth(t, ctx, wsURL(ts.URL, "/host"), localID, localSecret)
	if err != nil {
		t.Fatalf("valid local /host auth failed: %v", err)
	}
	defer func() { _ = hostConn.CloseNow() }()

	// Valid HMAC on /frames authenticates immediately and accepts binary frames.
	framesConn, err := dialAndAuth(t, ctx, wsURL(ts.URL, "/frames"), localID, localSecret)
	if err != nil {
		t.Fatalf("valid local /frames auth failed: %v", err)
	}
	defer func() { _ = framesConn.CloseNow() }()

	jpegBytes := makeValidJPEG(t)
	pkt, err := protocol.EncodeBinaryVideoFrame(42, 128, 128, jpegBytes)
	if err != nil {
		t.Fatalf("EncodeBinaryVideoFrame: %v", err)
	}
	if err := framesConn.Write(ctx, websocket.MessageBinary, pkt); err != nil {
		t.Fatalf("write binary video frame: %v", err)
	}

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if f := hub.Mailbox().Latest(); f != nil && f.FrameID == 42 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	latest := hub.Mailbox().Latest()
	if latest == nil || latest.FrameID != 42 || !protocol.IsValidJPEG(latest.JPEG) {
		t.Fatalf("expected frame 42 in FrameMailbox, got %+v", latest)
	}

	// Confirm SQLite still has zero paired hosts after auth.
	hosts, err = st.ListPairedHosts(true)
	if err != nil {
		t.Fatalf("ListPairedHosts: %v", err)
	}
	if len(hosts) != 0 {
		t.Fatalf("expected 0 paired hosts in SQLite after local auth, got %d", len(hosts))
	}

	// Confirm /api/status and /api/hosts expose the active ephemeral local host.
	for _, ep := range []string{"/api/status", "/api/hosts"} {
		resp, err := http.Get(ts.URL + ep)
		if err != nil {
			t.Fatalf("GET %s: %v", ep, err)
		}
		var payload struct {
			Hosts []struct {
				HostID    string `json:"host_id"`
				Connected bool   `json:"connected"`
				Local     bool   `json:"local"`
			} `json:"hosts"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
			_ = resp.Body.Close()
			t.Fatalf("decode %s: %v", ep, err)
		}
		_ = resp.Body.Close()
		if len(payload.Hosts) != 1 || payload.Hosts[0].HostID != localID || !payload.Hosts[0].Connected ||
			!payload.Hosts[0].Local {
			t.Fatalf("GET %s hosts = %+v, want active local host %q", ep, payload.Hosts, localID)
		}
	}
}

func TestAutoStartSessionOnFirstUserTextAndUnmute(t *testing.T) {
	t.Parallel()
	st, err := store.Open(filepath.Join(t.TempDir(), "adk-computer-use-autostart.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	sentCh := make(chan agent.LiveRequest, 32)
	var startMu sync.Mutex
	var startedTextOnly []bool

	const localID = "local-desktop"
	const localSecret = "autostart-test-secret-0123456789abcdef"

	hub, err := NewHub(HubConfig{
		Store:           st,
		Safety:          safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
		LocalHostID:     localID,
		LocalHostSecret: localSecret,
		SessionFactory: func(ctx context.Context, cfg live.Config) (*live.Session, error) {
			startMu.Lock()
			startedTextOnly = append(startedTextOnly, cfg.TextOnly)
			startMu.Unlock()
			cfg.LiveStarter = func(ctx context.Context, _ agent.Agent, _ agent.LiveRunConfig) (agent.LiveSession, iter.Seq2[*session.Event, error], error) {
				seq := func(yield func(*session.Event, error) bool) {
					<-ctx.Done()
				}
				return &noopLiveSession{sent: sentCh}, seq, nil
			}
			return live.Start(ctx, cfg)
		},
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })

	ts := httptest.NewServer(hub.Handler())
	t.Cleanup(ts.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	hostConn, err := dialAndAuth(t, ctx, wsURL(ts.URL, "/host"), localID, localSecret)
	if err != nil {
		t.Fatalf("dial /host: %v", err)
	}
	defer func() { _ = hostConn.CloseNow() }()

	// Drain incoming /host frames in background and record session_state & error frames.
	var msgMu sync.Mutex
	var sessionStates []bool
	var hostErrors []string
	go func() {
		for {
			_, raw, err := hostConn.Read(ctx)
			if err != nil {
				return
			}
			var env map[string]any
			if json.Unmarshal(raw, &env) != nil {
				continue
			}
			switch env["type"] {
			case "session_state":
				if active, ok := env["active"].(bool); ok {
					msgMu.Lock()
					sessionStates = append(sessionStates, active)
					msgMu.Unlock()
				}
			case "error":
				msgMu.Lock()
				hostErrors = append(hostErrors, firstStr(env, "message"))
				msgMu.Unlock()
			}
		}
	}()

	// 1. Tier-0 fastpath when idle must NOT auto-start a Live session.
	if err := hostConn.Write(
		ctx,
		websocket.MessageText,
		[]byte(`{"type":"user_text","text":"clear overlays"}`),
	); err != nil {
		t.Fatalf("write fastpath user_text: %v", err)
	}
	time.Sleep(40 * time.Millisecond)
	if hub.Session() != nil {
		t.Fatal("expected Tier-0 fastpath not to auto-start Live session")
	}

	// 2. First non-fastpath typed prompt when idle MUST auto-start a text-only Live session and deliver the prompt.
	const prompt = "Circle the Compose button"
	if err := hostConn.Write(
		ctx,
		websocket.MessageText,
		[]byte(`{"type":"user_text","text":"`+prompt+`"}`),
	); err != nil {
		t.Fatalf("write user_text: %v", err)
	}

	var delivered bool
	waitEnd := time.After(2 * time.Second)
	for !delivered {
		select {
		case req := <-sentCh:
			if req.Content != nil {
				for _, part := range req.Content.Parts {
					if part.Text == prompt {
						delivered = true
					}
				}
			}
		case <-waitEnd:
			t.Fatal("timed out waiting for auto-started Live session to receive first user_text")
		}
	}

	startMu.Lock()
	if len(startedTextOnly) != 1 || !startedTextOnly[0] {
		startMu.Unlock()
		t.Fatalf("expected 1 text-only auto-start, got %v", startedTextOnly)
	}
	startMu.Unlock()

	msgMu.Lock()
	if len(hostErrors) != 0 {
		msgMu.Unlock()
		t.Fatalf("expected zero errors on first user_text, got %v", hostErrors)
	}
	msgMu.Unlock()

	// Stop session and confirm idle again.
	hub.StopSession("test_reset")
	if hub.Session() != nil {
		t.Fatal("expected session stopped")
	}

	// 3. mic_toggle with muted=true while idle must NOT auto-start a session.
	if err := hostConn.Write(ctx, websocket.MessageText, []byte(`{"type":"mic_toggle","muted":true}`)); err != nil {
		t.Fatalf("write mic_toggle muted=true: %v", err)
	}
	time.Sleep(40 * time.Millisecond)
	if hub.Session() != nil {
		t.Fatal("expected mic_toggle muted=true while idle not to auto-start Live session")
	}

	// 4. mic_toggle with muted=false while idle MUST auto-start a voice session (textOnly=false) and unmute it.
	if err := hostConn.Write(ctx, websocket.MessageText, []byte(`{"type":"mic_toggle","muted":false}`)); err != nil {
		t.Fatalf("write mic_toggle muted=false: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if hub.Session() != nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	sess := hub.Session()
	if sess == nil {
		t.Fatal("expected mic_toggle muted=false while idle to auto-start voice session")
	}
	if sess.IsMuted() {
		t.Fatal("expected auto-started voice session to be unmuted")
	}

	startMu.Lock()
	if len(startedTextOnly) != 2 || startedTextOnly[1] {
		startMu.Unlock()
		t.Fatalf("expected second auto-start to be voice (textOnly=false), got %v", startedTextOnly)
	}
	startMu.Unlock()

	deadline = time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		msgMu.Lock()
		activeCount := 0
		for _, a := range sessionStates {
			if a {
				activeCount++
			}
		}
		msgMu.Unlock()
		if activeCount >= 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	msgMu.Lock()
	activeCount := 0
	for _, a := range sessionStates {
		if a {
			activeCount++
		}
	}
	errsCopy := append([]string(nil), hostErrors...)
	msgMu.Unlock()
	if activeCount < 2 {
		t.Fatalf("expected at least 2 active session_state events, got %v", sessionStates)
	}
	if len(errsCopy) != 0 {
		t.Fatalf("expected zero host errors, got %v", errsCopy)
	}
}

func TestHostReadLoopNonBlockingAndCrossStackEvents(t *testing.T) {
	t.Parallel()
	st, err := store.Open(filepath.Join(t.TempDir(), "adk-computer-use.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	releaseStart := make(chan struct{})
	eventCh := make(chan *session.Event, 8)
	fatalCh := make(chan error, 1)

	hub, err := NewHub(HubConfig{
		Store:  st,
		Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
		SessionFactory: func(ctx context.Context, cfg live.Config) (*live.Session, error) {
			<-releaseStart
			cfg.TimerTick = 15 * time.Millisecond
			cfg.LiveStarter = func(lctx context.Context, _ agent.Agent, _ agent.LiveRunConfig) (agent.LiveSession, iter.Seq2[*session.Event, error], error) {
				seq := func(yield func(*session.Event, error) bool) {
					for {
						select {
						case <-lctx.Done():
							return
						case ev := <-eventCh:
							if !yield(ev, nil) {
								return
							}
						case err := <-fatalCh:
							yield(nil, err)
							return
						}
					}
				}
				return &noopLiveSession{sent: make(chan agent.LiveRequest, 16)}, seq, nil
			}
			return live.Start(ctx, cfg)
		},
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer func() { _ = hub.Close() }()

	ts := httptest.NewServer(hub.Handler())
	defer ts.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	hostID := "host-cross-1"
	secret := "secret-cross-key"
	if _, err := st.SavePairedHost(hostID, "CrossMac", "macos", secret); err != nil {
		t.Fatalf("SavePairedHost: %v", err)
	}

	// Dial observer /ws.
	obsConn, _, err := websocket.Dial(ctx, wsURL(ts.URL, "/ws"), nil)
	if err != nil {
		t.Fatalf("dial /ws: %v", err)
	}
	defer func() { _ = obsConn.CloseNow() }()
	_, _, _ = obsConn.Read(ctx) // consume ready

	obsCh := make(chan map[string]any, 64)
	go func() {
		for {
			_, raw, err := obsConn.Read(ctx)
			if err != nil {
				return
			}
			var msg map[string]any
			if json.Unmarshal(raw, &msg) == nil {
				obsCh <- msg
			}
		}
	}()

	// Dial /host manually to verify auth_ok carries "settings".
	hostConn, _, err := websocket.Dial(ctx, wsURL(ts.URL, "/host"), nil)
	if err != nil {
		t.Fatalf("dial /host: %v", err)
	}
	defer func() { _ = hostConn.CloseNow() }()

	_, chalRaw, err := hostConn.Read(ctx)
	if err != nil {
		t.Fatalf("read challenge: %v", err)
	}
	var chal struct {
		Challenge string `json:"challenge"`
	}
	_ = json.Unmarshal(chalRaw, &chal)
	authRaw, _ := json.Marshal(map[string]any{
		"type":      "auth",
		"host_id":   hostID,
		"signature": protocol.SignChallenge(hostID, secret, chal.Challenge),
	})
	if err := hostConn.Write(ctx, websocket.MessageText, authRaw); err != nil {
		t.Fatalf("write auth: %v", err)
	}
	_, okRaw, err := hostConn.Read(ctx)
	if err != nil {
		t.Fatalf("read auth_ok: %v", err)
	}
	var authOK map[string]any
	_ = json.Unmarshal(okRaw, &authOK)
	if authOK["type"] != "auth_ok" {
		t.Fatalf("expected auth_ok, got %s", string(okRaw))
	}
	if _, hasSettings := authOK["settings"].(map[string]any); !hasSettings {
		t.Fatalf("expected auth_ok to include settings object, got %s", string(okRaw))
	}

	hostCh := make(chan map[string]any, 64)
	go func() {
		for {
			_, raw, err := hostConn.Read(ctx)
			if err != nil {
				return
			}
			var msg map[string]any
			if json.Unmarshal(raw, &msg) == nil {
				hostCh <- msg
			}
		}
	}()

	waitForType := func(ch chan map[string]any, want string) map[string]any {
		t.Helper()
		deadline := time.After(2 * time.Second)
		for {
			select {
			case m := <-ch:
				if m["type"] == want {
					return m
				}
			case <-deadline:
				t.Fatalf("timed out waiting for message type %q", want)
			}
		}
	}

	// 1. P0-4: session_start must NOT block /host ping->pong while SessionFactory is slow.
	_ = hostConn.Write(ctx, websocket.MessageText, []byte(`{"type":"session_start"}`))
	_ = hostConn.Write(ctx, websocket.MessageText, []byte(`{"type":"ping"}`))
	waitForType(hostCh, "pong")

	// Unblock SessionFactory and verify session_state active=true.
	close(releaseStart)
	ss := waitForType(hostCh, "session_state")
	if ss["active"] != true {
		t.Fatalf("expected session_state active=true, got %+v", ss)
	}

	// 2. P1: session_timer includes muted on /ws (and /host never receives "hud" wrapper).
	timerMsg := waitForType(obsCh, "session_timer")
	if _, hasMuted := timerMsg["muted"].(bool); !hasMuted {
		t.Fatalf("expected session_timer to include boolean muted, got %+v", timerMsg)
	}

	// 3. P0 Cross-Stack #1: PATCH /api/settings broadcasts settings on /ws and /host directly.
	patchReq, _ := http.NewRequest(http.MethodPatch, ts.URL+"/api/settings", strings.NewReader(`{"review_pause_s":0}`))
	patchReq.Header.Set("Content-Type", "application/json")
	patchResp, err := http.DefaultClient.Do(patchReq)
	if err != nil || patchResp.StatusCode != http.StatusOK {
		t.Fatalf("PATCH /api/settings failed: err=%v resp=%v", err, patchResp)
	}
	_ = patchResp.Body.Close()
	waitForType(obsCh, "settings")
	waitForType(hostCh, "settings")

	// 4. P1: mic_toggle emits mic_state on /host.
	_ = hostConn.Write(ctx, websocket.MessageText, []byte(`{"type":"mic_toggle","muted":true}`))
	micMsg := waitForType(hostCh, "mic_state")
	if micMsg["muted"] != true {
		t.Fatalf("expected mic_state muted=true, got %+v", micMsg)
	}

	// 5. P1: action_result with clip_path broadcasts clip_saved on /ws.
	_ = hostConn.Write(
		ctx,
		websocket.MessageText,
		[]byte(`{"type":"action_result","action_id":"c1","ok":true,"clip_path":"/tmp/adk-computer-use-clip-123.png"}`),
	)
	clipMsg := waitForType(obsCh, "clip_saved")
	if clipMsg["path"] != "/tmp/adk-computer-use-clip-123.png" || clipMsg["name"] != "adk-computer-use-clip-123.png" {
		t.Fatalf("unexpected clip_saved: %+v", clipMsg)
	}

	// 6. P0-5: /frames enforces strict monotonic FrameID and frame_meta fallback width/height.
	_ = hostConn.Write(ctx, websocket.MessageText, []byte(`{"type":"frame_meta","width":1920,"height":1080}`))
	time.Sleep(30 * time.Millisecond)

	framesConn, err := dialAndAuth(t, ctx, wsURL(ts.URL, "/frames"), hostID, secret)
	if err != nil {
		t.Fatalf("auth /frames: %v", err)
	}
	defer func() { _ = framesConn.CloseNow() }()

	jpegBytes := makeValidJPEG(t)
	p1, _ := protocol.EncodeBinaryVideoFrame(10, 0, 0, jpegBytes)
	p2, _ := protocol.EncodeBinaryVideoFrame(5, 0, 0, jpegBytes) // regressed ID -> must bump to 11
	_ = framesConn.Write(ctx, websocket.MessageBinary, p1)
	_ = framesConn.Write(ctx, websocket.MessageBinary, p2)

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if f := hub.Mailbox().Latest(); f != nil && f.FrameID >= 11 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	latest := hub.Mailbox().Latest()
	if latest == nil || latest.FrameID != 11 || latest.Width != 1920 || latest.Height != 1080 {
		t.Fatalf("expected monotonic FrameID=11 with fallback 1920x1080, got %+v", latest)
	}

	// 7. P1: /host reconnect while session is active immediately receives session_state{active:true}.
	hostConn2, err := dialAndAuth(t, ctx, wsURL(ts.URL, "/host"), hostID, secret)
	if err != nil {
		t.Fatalf("reconnect /host: %v", err)
	}
	defer func() { _ = hostConn2.CloseNow() }()

	hostCh2 := make(chan map[string]any, 16)
	go func() {
		for {
			_, raw, err := hostConn2.Read(ctx)
			if err != nil {
				return
			}
			var msg map[string]any
			if json.Unmarshal(raw, &msg) == nil {
				hostCh2 <- msg
			}
		}
	}()
	reconnSS := waitForType(hostCh2, "session_state")
	if reconnSS["active"] != true {
		t.Fatalf("expected session_state active=true on reconnect, got %+v", reconnSS)
	}

	// 8. P0-3: Fatal Live exit clears hub.Session(), sets mode="idle", emits session_state{active:false}.
	fatalCh <- io.EOF
	fatalSS := waitForType(hostCh2, "session_state")
	if fatalSS["active"] != false {
		t.Fatalf("expected session_state active=false on fatal Live exit, got %+v", fatalSS)
	}
	if hub.Session() != nil {
		t.Fatal("expected hub.Session() == nil after fatal Live exit")
	}

	// 9. P0 Cross-Stack #3: Code-only pairing attempt limiting invalidates after 5 bad codes.
	pairStart, err := http.Post(
		ts.URL+"/api/pair/start",
		"application/json",
		strings.NewReader(`{"device_name":"LimitMac","platform":"macos"}`),
	)
	if err != nil || pairStart.StatusCode != http.StatusOK {
		t.Fatalf("pair start: err=%v", err)
	}
	var ps protocol.PairSession
	_ = json.NewDecoder(pairStart.Body).Decode(&ps)
	_ = pairStart.Body.Close()

	badCode := "000000"
	if badCode == ps.Code {
		badCode = "999999"
	}
	for i := 0; i < 5; i++ {
		body, _ := json.Marshal(map[string]string{"code": badCode})
		r, err := http.Post(ts.URL+"/api/pair/approve", "application/json", bytes.NewReader(body))
		if err != nil {
			t.Fatalf("code-only wrong attempt %d: %v", i+1, err)
		}
		_ = r.Body.Close()
		if r.StatusCode != http.StatusForbidden {
			t.Fatalf("attempt %d: got %d, want 403", i+1, r.StatusCode)
		}
	}
	goodBody, _ := json.Marshal(map[string]string{"code": ps.Code})
	r, err := http.Post(ts.URL+"/api/pair/approve", "application/json", bytes.NewReader(goodBody))
	if err != nil {
		t.Fatalf("code-only after limit: %v", err)
	}
	_ = r.Body.Close()
	if r.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 after 5 wrong code-only attempts, got %d", r.StatusCode)
	}
}

func TestAXInfoFullSnapshotResetsStaleSensitiveMetadata(t *testing.T) {
	t.Parallel()
	hub, ts, st, _ := newTestServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	hostID, secret := "host-ax-reset", "secret-ax-reset"
	if _, err := st.SavePairedHost(hostID, "Mac", "macos", secret); err != nil {
		t.Fatalf("SavePairedHost: %v", err)
	}
	hostConn, err := dialAndAuth(t, ctx, wsURL(ts.URL, "/host"), hostID, secret)
	if err != nil {
		t.Fatalf("dialAndAuth: %v", err)
	}

	// 1. Set frame_meta + sensitive ax_info (AXSecureTextField / Password / SecureInput=true).
	_ = hostConn.Write(
		ctx,
		websocket.MessageText,
		[]byte(`{"type":"frame_meta","frame_id":42,"width":1920,"height":1080}`),
	)
	_ = hostConn.Write(
		ctx,
		websocket.MessageText,
		[]byte(
			`{"type":"ax_info","focused_app":"1Password","focused_window":"Vault","ax_role":"AXSecureTextField","target_label":"Password","secure_input":true}`,
		),
	)

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		info := hub.currentFrameInfo()
		if info.AXRole == "AXSecureTextField" && info.TargetLabel == "Password" && info.SecureInput &&
			info.FrameID == 42 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	before := hub.currentFrameInfo()
	if before.AXRole != "AXSecureTextField" || before.TargetLabel != "Password" || !before.SecureInput {
		t.Fatalf("expected initial sensitive metadata set, got %+v", before)
	}

	// 2. Subsequent ax_info omitting ax_role / target_label / secure_input MUST reset those fields while keeping FrameID/Width/Height.
	_ = hostConn.Write(
		ctx,
		websocket.MessageText,
		[]byte(`{"type":"ax_info","focused_app":"Notes","focused_window":"Scratchpad"}`),
	)
	deadline = time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if hub.currentFrameInfo().FocusedApp == "Notes" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	after := hub.currentFrameInfo()
	if after.FocusedApp != "Notes" || after.FocusedWindow != "Scratchpad" {
		t.Fatalf("expected updated app/window, got %+v", after)
	}
	if after.AXRole != "" || after.TargetLabel != "" || after.SecureInput {
		t.Fatalf("expected stale sensitive AX metadata reset on full snapshot, got %+v", after)
	}
	if after.FrameID != 42 || after.Width != 1920 || after.Height != 1080 {
		t.Fatalf("expected FrameID/Width/Height preserved, got %+v", after)
	}

	// 3. Disconnecting /host clears desktopMeta completely.
	_ = hostConn.Close(websocket.StatusNormalClosure, "bye")
	deadline = time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if !hub.IsConnected() && hub.currentFrameInfo().FocusedApp == "" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cleared := hub.currentFrameInfo()
	if cleared.FocusedApp != "" || cleared.FocusedWindow != "" || cleared.FrameID != 0 {
		t.Fatalf("expected desktopMeta cleared on /host disconnect, got %+v", cleared)
	}
}

func TestBroadcastAllForwardsEventsToHost(t *testing.T) {
	t.Parallel()
	hub, ts, st, _ := newTestServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	hostID, secret := "host-bcast", "secret-bcast"
	if _, err := st.SavePairedHost(hostID, "Mac", "macos", secret); err != nil {
		t.Fatalf("SavePairedHost: %v", err)
	}
	hostConn, err := dialAndAuth(t, ctx, wsURL(ts.URL, "/host"), hostID, secret)
	if err != nil {
		t.Fatalf("dialAndAuth: %v", err)
	}
	defer func() { _ = hostConn.CloseNow() }()

	hostCh := make(chan map[string]any, 32)
	go func() {
		for {
			_, raw, rerr := hostConn.Read(ctx)
			if rerr != nil {
				return
			}
			var msg map[string]any
			if json.Unmarshal(raw, &msg) == nil {
				hostCh <- msg
			}
		}
	}()

	waitHostType := func(want string) map[string]any {
		t.Helper()
		timer := time.NewTimer(2 * time.Second)
		defer timer.Stop()
		for {
			select {
			case m := <-hostCh:
				if m["type"] == want {
					return m
				}
			case <-timer.C:
				t.Fatalf("timed out waiting for %q on /host", want)
			}
		}
	}

	// Verify initial overlay snapshot pushed on /host connect.
	ovMsg := waitHostType("overlay")
	if payload, ok := ovMsg["payload"].(map[string]any); !ok || payload["type"] != "snapshot" {
		t.Fatalf("expected initial overlay snapshot on /host connect, got %+v", ovMsg)
	}

	// Verify broadcastAll forwards transcript, state, and session_timer to /host.
	hub.broadcastAll(map[string]any{"type": "transcript", "role": "computer_use", "text": "Hello host", "final": true})
	hub.broadcastAll(
		map[string]any{"type": "state", "mode": "observing", "session_active": true, "host_connected": true},
	)
	hub.broadcastAll(map[string]any{"type": "session_timer", "elapsed_s": 5, "idle_s": 1, "muted": false})

	tr := waitHostType("transcript")
	if tr["text"] != "Hello host" {
		t.Fatalf("unexpected transcript on /host: %+v", tr)
	}
	stMsg := waitHostType("state")
	if stMsg["mode"] != "observing" {
		t.Fatalf("unexpected state on /host: %+v", stMsg)
	}
	tm := waitHostType("session_timer")
	if tm["elapsed_s"] != float64(5) {
		t.Fatalf("unexpected session_timer on /host: %+v", tm)
	}
}

func TestVoiceOutputDefaultSuppressesAudioOutAndSettingsPatch(t *testing.T) {
	t.Parallel()
	st, err := store.Open(filepath.Join(t.TempDir(), "silent.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	var onAudioOut atomic.Value
	sessionStarted := make(chan struct{}, 1)

	hub, err := NewHub(HubConfig{
		Store:  st,
		Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
		SessionFactory: func(ctx context.Context, liveCfg live.Config) (*live.Session, error) {
			onAudioOut.Store(liveCfg.OnAudioOut)
			select {
			case sessionStarted <- struct{}{}:
			default:
			}
			liveCfg.FrameInterval = time.Hour
			liveCfg.TimerTick = time.Hour
			liveCfg.LiveStarter = func(lctx context.Context, _ agent.Agent, _ agent.LiveRunConfig) (agent.LiveSession, iter.Seq2[*session.Event, error], error) {
				seq := func(yield func(*session.Event, error) bool) { <-lctx.Done() }
				return &noopLiveSession{sent: make(chan agent.LiveRequest, 4)}, seq, nil
			}
			return live.Start(ctx, liveCfg)
		},
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer func() { _ = hub.Close() }()

	ts := httptest.NewServer(hub.Handler())
	defer ts.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	hostID, secret := "host-silent", "secret-silent"
	if _, err := st.SavePairedHost(hostID, "Mac", "macos", secret); err != nil {
		t.Fatalf("SavePairedHost: %v", err)
	}
	hostConn, err := dialAndAuth(t, ctx, wsURL(ts.URL, "/host"), hostID, secret)
	if err != nil {
		t.Fatalf("dialAndAuth: %v", err)
	}
	defer func() { _ = hostConn.CloseNow() }()

	binCh := make(chan []byte, 8)
	textCh := make(chan map[string]any, 32)
	go func() {
		for {
			mtype, raw, rerr := hostConn.Read(ctx)
			if rerr != nil {
				return
			}
			if mtype == websocket.MessageBinary {
				cp := make([]byte, len(raw))
				copy(cp, raw)
				binCh <- cp
				continue
			}
			var msg map[string]any
			if json.Unmarshal(raw, &msg) == nil {
				textCh <- msg
			}
		}
	}()

	if err := hub.StartSession(ctx, false); err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	defer hub.StopAll("test_done")
	<-sessionStarted

	emitAudio := onAudioOut.Load().(func([]byte))

	// 1. Default voice_output=false suppresses OnAudioOut completely.
	emitAudio([]byte{1, 2, 3, 4})
	select {
	case got := <-binCh:
		t.Fatalf("expected zero binary audio frames when voice_output=false, got %v", got)
	case <-time.After(80 * time.Millisecond):
	}

	// 2. PATCH /api/settings with voice_output=true and explicit overlay_fade_s=0.
	patchReq, _ := http.NewRequest(
		http.MethodPatch,
		ts.URL+"/api/settings",
		strings.NewReader(`{"voice_output":true,"overlay_fade_s":0}`),
	)
	patchReq.Header.Set("Content-Type", "application/json")
	patchResp, err := http.DefaultClient.Do(patchReq)
	if err != nil || patchResp.StatusCode != http.StatusOK {
		t.Fatalf("PATCH /api/settings failed: err=%v resp=%v", err, patchResp)
	}
	var updated protocol.Settings
	if err := json.NewDecoder(patchResp.Body).Decode(&updated); err != nil {
		t.Fatalf("decode PATCH response: %v", err)
	}
	_ = patchResp.Body.Close()
	if !updated.VoiceOutput || updated.OverlayFadeS != 0 {
		t.Fatalf("unexpected PATCH response settings: %+v", updated)
	}

	// Verify settings broadcast reaches /host with voice_output=true and overlay_fade_s=0.
	sawSettings := false
	deadline := time.After(2 * time.Second)
	for !sawSettings {
		select {
		case msg := <-textCh:
			if msg["type"] == "settings" {
				if sm, ok := msg["settings"].(map[string]any); ok {
					if sm["voice_output"] == true && sm["overlay_fade_s"] == float64(0) {
						sawSettings = true
					}
				}
			}
		case <-deadline:
			t.Fatal("timed out waiting for settings broadcast on /host")
		}
	}

	// 3. With voice_output=true, OnAudioOut streams [0x01][PCM] to /host.
	emitAudio([]byte{5, 6, 7, 8})
	select {
	case got := <-binCh:
		if len(got) != 5 || got[0] != protocol.FrameAudioPCM || got[1] != 5 || got[4] != 8 {
			t.Fatalf("unexpected binary audio frame: %v", got)
		}
	case <-time.After(time.Second):
		t.Fatal("expected binary audio frame when voice_output=true")
	}

	// 4. PATCH back to voice_output=false drops audio again and preserves overlay_fade_s=0.
	patchReq2, _ := http.NewRequest(
		http.MethodPatch,
		ts.URL+"/api/settings",
		strings.NewReader(`{"voice_output":false}`),
	)
	patchReq2.Header.Set("Content-Type", "application/json")
	patchResp2, err := http.DefaultClient.Do(patchReq2)
	if err != nil || patchResp2.StatusCode != http.StatusOK {
		t.Fatalf("PATCH /api/settings voice_output=false failed: err=%v resp=%v", err, patchResp2)
	}
	var updated2 protocol.Settings
	_ = json.NewDecoder(patchResp2.Body).Decode(&updated2)
	_ = patchResp2.Body.Close()
	if updated2.VoiceOutput || updated2.OverlayFadeS != 0 {
		t.Fatalf("unexpected settings after re-disabling voice_output: %+v", updated2)
	}

	emitAudio([]byte{9, 10, 11, 12})
	select {
	case got := <-binCh:
		t.Fatalf("expected audio suppressed again after voice_output=false, got %v", got)
	case <-time.After(80 * time.Millisecond):
	}
}

type intentCaptureBackend struct {
	mu      sync.Mutex
	intents []string
	ch      chan string
}

func (b *intentCaptureBackend) Evaluate(_ context.Context, sctx safety.Context) protocol.SafetyVerdict {
	b.mu.Lock()
	b.intents = append(b.intents, sctx.UserIntent)
	b.mu.Unlock()
	select {
	case b.ch <- sctx.UserIntent:
	default:
	}
	return protocol.SafetyVerdict{
		Tier:   protocol.TierSafe,
		Reason: "allowed in test",
		Source: protocol.SourceDecisionsAPI,
	}
}

func TestQuickActionsUpdateUserIntentForSafetyProbeAndCommitVerifyCap(t *testing.T) {
	t.Parallel()
	st, err := store.Open(filepath.Join(t.TempDir(), "adk-computer-use-intent.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	decisionsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"answers": {
				"quick_action": {"choice": "undo", "probabilities": {"undo": 0.97}},
				"is_point_only": {"probabilities": {"true": 0.01}},
				"is_directed_at_assistant": {"probabilities": {"true": 0.99}},
				"is_risky": {"probabilities": {"true": 0.01}}
			}
		}`))
	}))
	defer decisionsSrv.Close()

	probe := &intentCaptureBackend{ch: make(chan string, 8)}
	eng := safety.NewEngine(safety.EngineConfig{
		Probe:        probe,
		ProbeEnabled: true,
	})
	router := fastpath.NewDecisionsRouter(fastpath.DecisionsRouterConfig{
		Endpoint:   decisionsSrv.URL,
		APIKey:     "test-key",
		Timeout:    time.Second,
		HTTPClient: decisionsSrv.Client(),
	})

	sentCh := make(chan agent.LiveRequest, 16)
	const localID = "local-desktop"
	const localSecret = "intent-test-secret-0123456789abcdef" //gitleaks:allow

	hub, err := NewHub(HubConfig{
		Store:           st,
		Safety:          eng,
		DecisionsRouter: router,
		LocalHostID:     localID,
		LocalHostSecret: localSecret,
		SessionFactory: func(ctx context.Context, cfg live.Config) (*live.Session, error) {
			cfg.LiveStarter = func(ctx context.Context, _ agent.Agent, _ agent.LiveRunConfig) (agent.LiveSession, iter.Seq2[*session.Event, error], error) {
				seq := func(yield func(*session.Event, error) bool) { <-ctx.Done() }
				return &noopLiveSession{sent: sentCh}, seq, nil
			}
			return live.Start(ctx, cfg)
		},
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })

	if hub.SupportsCommitCropVerify() {
		t.Fatal("expected SupportsCommitCropVerify()=false with no host connected")
	}

	ts := httptest.NewServer(hub.Handler())
	t.Cleanup(ts.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Connect host advertising capture_crop_phash -> SupportsCommitCropVerify() becomes true.
	hostConn, err := dialAndAuthWithHello(
		t,
		ctx,
		wsURL(ts.URL, "/host"),
		localID,
		localSecret,
		[]string{"capture_crop_phash", "request_frame"},
	)
	if err != nil {
		t.Fatalf("dial /host: %v", err)
	}
	defer func() { _ = hostConn.CloseNow() }()

	// Auto-ack all action commands from the server.
	ackedCh := make(chan string, 8)
	go func() {
		for {
			_, raw, err := hostConn.Read(ctx)
			if err != nil {
				return
			}
			var env map[string]any
			if json.Unmarshal(raw, &env) != nil {
				continue
			}
			if env["type"] == "action" {
				act, _ := env["action"].(map[string]any)
				id, _ := act["id"].(string)
				_ = hostConn.Write(
					ctx,
					websocket.MessageText,
					[]byte(`{"type":"action_ack","action_id":"`+id+`","ok":true}`),
				)
				select {
				case ackedCh <- id:
				default:
				}
			}
		}
	}()

	deadline := time.Now().Add(time.Second)
	for !hub.SupportsCommitCropVerify() {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for SupportsCommitCropVerify()=true")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Start an active Live session with a stale prior intent.
	if err := hub.StartSession(ctx, true); err != nil {
		t.Fatalf("StartSession: %v", err)
	}
	hub.Session().SetUserIntent("stale previous intent")

	// 1. Tier-0 quick action ("reload" -> cmd+r, probed by safety engine) must update session UserIntent!
	if err := hostConn.Write(ctx, websocket.MessageText, []byte(`{"type":"user_text","text":"reload"}`)); err != nil {
		t.Fatalf("write Tier-0 reload: %v", err)
	}
	select {
	case got := <-probe.ch:
		if got != "reload" {
			t.Fatalf("Tier-0 safety probe saw stale intent %q, want %q", got, "reload")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Tier-0 safety probe")
	}
	if got := hub.Session().UserIntent(); got != "reload" {
		t.Fatalf("session UserIntent = %q, want %q", got, "reload")
	}
	select {
	case <-ackedCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Tier-0 action ack")
	}
}

func TestDefaultSafetyChecksDisabledAndSettingsToggleReenablesGating(t *testing.T) {
	t.Parallel()
	st, err := store.Open(filepath.Join(t.TempDir(), "adk-computer-use-default-safety.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	// Default settings must have SafetyProbe == false.
	defaults, err := st.GetSettings()
	if err != nil {
		t.Fatalf("GetSettings: %v", err)
	}
	if defaults.SafetyProbe {
		t.Fatalf("expected default SafetyProbe == false, got true")
	}

	// Production NewHub (cfg.Safety == nil) wires SafetyProbe into ChecksEnabled.
	hub, err := NewHub(HubConfig{Store: st})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })
	ts := httptest.NewServer(hub.Handler())
	t.Cleanup(ts.Close)

	if hub.safety.ChecksEnabled() || hub.safety.IsProbeEnabled() {
		t.Fatalf("expected default hub safety checks & probe disabled, got checks=%v probe=%v",
			hub.safety.ChecksEnabled(), hub.safety.IsProbeEnabled())
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	const hostID = "host-default-safety"
	const secret = "secret-default-safety-key"
	if _, err := st.SavePairedHost(hostID, "TestMac", "macos", secret); err != nil {
		t.Fatalf("SavePairedHost: %v", err)
	}
	hostConn, err := dialAndAuth(t, ctx, wsURL(ts.URL, "/host"), hostID, secret)
	if err != nil {
		t.Fatalf("auth /host: %v", err)
	}
	defer func() { _ = hostConn.CloseNow() }()

	var executed atomic.Int32
	ackDone := make(chan struct{})
	go func() {
		defer close(ackDone)
		for {
			msgType, raw, readErr := hostConn.Read(ctx)
			if readErr != nil {
				return
			}
			if msgType != websocket.MessageText {
				continue
			}
			var msg map[string]any
			if err := json.Unmarshal(raw, &msg); err != nil {
				continue
			}
			if msg["type"] == "action" {
				if cmd, ok := msg["command"].(map[string]any); ok {
					id, _ := cmd["id"].(string)
					executed.Add(1)
					ackRaw, _ := json.Marshal(map[string]any{
						"type":      "action_ack",
						"action_id": id,
						"ok":        true,
					})
					_ = hostConn.Write(ctx, websocket.MessageText, ackRaw)
				}
			}
		}
	}()

	// 1. Default (SafetyProbe=false): cmd+q executes immediately with zero popup/gating.
	resDefault := hub.Executor().Execute(ctx, protocol.ActionCommand{
		ID:      "act-default-off",
		Kind:    protocol.ActionHotkey,
		FrameID: 1,
		Args:    map[string]any{"keys": []string{"cmd", "q"}},
	})
	if !resDefault.OK || resDefault.Status != "ok" {
		t.Fatalf("expected immediate ok with default safety off, got %+v", resDefault)
	}
	if executed.Load() != 1 {
		t.Fatalf("expected 1 executed host action, got %d", executed.Load())
	}

	// 2. PATCH /api/settings {"safety_probe": true}: re-enables gating cleanly.
	reqOn, _ := http.NewRequest(http.MethodPatch, ts.URL+"/api/settings", strings.NewReader(`{"safety_probe":true}`))
	reqOn.Header.Set("Content-Type", "application/json")
	respOn, err := http.DefaultClient.Do(reqOn)
	if err != nil || respOn.StatusCode != http.StatusOK {
		t.Fatalf("PATCH safety_probe=true failed: err=%v resp=%v", err, respOn)
	}
	_ = respOn.Body.Close()

	if !hub.safety.ChecksEnabled() || !hub.safety.IsProbeEnabled() {
		t.Fatalf("expected checks & probe enabled after PATCH true, got checks=%v probe=%v",
			hub.safety.ChecksEnabled(), hub.safety.IsProbeEnabled())
	}
	resOn := hub.Executor().Execute(ctx, protocol.ActionCommand{
		ID:      "act-toggled-on",
		Kind:    protocol.ActionHotkey,
		FrameID: 2,
		Args:    map[string]any{"keys": []string{"cmd", "q"}},
	})
	if resOn.OK || resOn.Status != "awaiting_user" {
		t.Fatalf("expected awaiting_user once safety_probe=true, got %+v", resOn)
	}
	if executed.Load() != 1 {
		t.Fatalf("expected gated cmd+q not to execute, got %d host actions", executed.Load())
	}

	// 3. PATCH /api/settings {"safety_probe": false}: turns checks back off cleanly.
	reqOff, _ := http.NewRequest(http.MethodPatch, ts.URL+"/api/settings", strings.NewReader(`{"safety_probe":false}`))
	reqOff.Header.Set("Content-Type", "application/json")
	respOff, err := http.DefaultClient.Do(reqOff)
	if err != nil || respOff.StatusCode != http.StatusOK {
		t.Fatalf("PATCH safety_probe=false failed: err=%v resp=%v", err, respOff)
	}
	_ = respOff.Body.Close()

	resOffAgain := hub.Executor().Execute(ctx, protocol.ActionCommand{
		ID:      "act-toggled-off",
		Kind:    protocol.ActionHotkey,
		FrameID: 3,
		Args:    map[string]any{"keys": []string{"cmd", "q"}},
	})
	if !resOffAgain.OK || resOffAgain.Status != "ok" {
		t.Fatalf("expected immediate ok after turning safety_probe off again, got %+v", resOffAgain)
	}
	if executed.Load() != 2 {
		t.Fatalf("expected 2 executed host actions, got %d", executed.Load())
	}

	cancel()
	<-ackDone
}

func TestPatchSettingsHotReloadsDecisionsModel(t *testing.T) {
	t.Setenv("ADK_COMPUTER_USE_DECISIONS_MODEL", "")
	st, err := store.Open(filepath.Join(t.TempDir(), "adk-computer-use-decisions-reload.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	hub, err := NewHub(HubConfig{Store: st})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })

	ts := httptest.NewServer(hub.Handler())
	t.Cleanup(ts.Close)

	if hub.decisionsClient == nil {
		t.Fatal("expected Hub.decisionsClient to be initialized")
	}
	if got := hub.decisionsClient.Model(); got != decisions.DefaultModel {
		t.Fatalf("initial decisionsClient.Model() = %q, want %q", got, decisions.DefaultModel)
	}

	req, _ := http.NewRequest(
		http.MethodPatch,
		ts.URL+"/api/settings",
		strings.NewReader(`{"decisions_model":"gemini-decision-custom-test"}`),
	)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("PATCH decisions_model failed: err=%v resp=%v", err, resp)
	}
	_ = resp.Body.Close()

	if got := hub.decisionsClient.Model(); got != "gemini-decision-custom-test" {
		t.Fatalf("hot-reloaded decisionsClient.Model() = %q, want gemini-decision-custom-test", got)
	}
}

func TestTier0VoiceFastpathSurvivesCallerCancel(t *testing.T) {
	t.Parallel()
	st, err := store.Open(filepath.Join(t.TempDir(), "adk-computer-use-voice-cancel.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	const localID = "local-desktop"
	const localSecret = "voice-cancel-test-secret-0123456789abcdef" //gitleaks:allow

	hub, err := NewHub(HubConfig{
		Store:           st,
		Safety:          safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		LocalHostID:     localID,
		LocalHostSecret: localSecret,
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })

	ts := httptest.NewServer(hub.Handler())
	t.Cleanup(ts.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	hostWS, err := dialAndAuth(t, ctx, wsURL(ts.URL, "/host"), localID, localSecret)
	if err != nil {
		t.Fatalf("dial /host: %v", err)
	}
	defer func() { _ = hostWS.CloseNow() }()

	actionReceived := make(chan map[string]any, 1)
	go func() {
		for {
			_, raw, err := hostWS.Read(ctx)
			if err != nil {
				return
			}
			var env map[string]any
			if json.Unmarshal(raw, &env) != nil {
				continue
			}
			if env["type"] == "action" {
				if cmdMap, ok := env["command"].(map[string]any); ok {
					select {
					case actionReceived <- cmdMap:
					default:
					}
					ackBytes, _ := json.Marshal(map[string]any{
						"type":      "action_ack",
						"action_id": cmdMap["id"],
						"ok":        true,
					})
					_ = hostWS.Write(ctx, websocket.MessageText, ackBytes)
				}
			}
		}
	}()

	// Wait for hub.host to be registered.
	deadline := time.Now().Add(2 * time.Second)
	var hc *hostConn
	for time.Now().Before(deadline) {
		hub.mu.RLock()
		hc = hub.host
		hub.mu.RUnlock()
		if hc != nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if hc == nil {
		t.Fatal("host did not connect")
	}

	hit, ok := hub.fastpath.Match("scroll down")
	if !ok || hit.Kind != fastpath.KindAction {
		t.Fatalf("expected fastpath KindAction for 'scroll down', got (%+v, %v)", hit, ok)
	}

	// Simulate transcribeAndRouteDirectVoice: caller context is canceled immediately after dispatch.
	callerCtx, callerCancel := context.WithCancel(context.Background())
	hub.handleFastpathMatchWithSource(callerCtx, hc, hit, "scroll down", time.Now(), "direct_voice")
	callerCancel()

	select {
	case cmdMap := <-actionReceived:
		if skip, _ := cmdMap["skip_visual_verify"].(bool); !skip {
			t.Fatalf("expected skip_visual_verify=true on Tier-0 fastpath command, got %+v", cmdMap)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Tier-0 voice fastpath action was canceled by caller defer cancel()")
	}
}

func makePCMChunk(bytesLen int, amp int16) []byte {
	buf := make([]byte, bytesLen)
	for i := 0; i+1 < len(buf); i += 2 {
		v := uint16(amp)
		buf[i] = byte(v)
		buf[i+1] = byte(v >> 8)
	}
	return buf
}

func TestPlannerVADByteThresholdsAndMuteFlush(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "adk-computer-use-vad.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	hub, err := NewHub(HubConfig{Store: st})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })
	// Disable actual network STT dispatch in unit test.
	hub.planner = nil

	hub.vadMu.Lock()
	hub.vadListening = true
	hub.vadMu.Unlock()

	// 20ms chunks = 640 bytes at 16kHz s16le mono.
	speech20ms := makePCMChunk(640, 1200)
	silence20ms := makePCMChunk(640, 0)

	// 1. Feed 20 chunks of pre-roll silence (400ms -> bounded to 9600B = 300ms).
	for i := 0; i < 20; i++ {
		hub.ingestDirectVoicePCM(silence20ms)
	}
	hub.vadMu.Lock()
	if hub.vadPreRollBytes != directVoiceVADPreRollBytes {
		hub.vadMu.Unlock()
		t.Fatalf("vadPreRollBytes = %d, want %d", hub.vadPreRollBytes, directVoiceVADPreRollBytes)
	}
	hub.vadMu.Unlock()

	// 2. Feed 15 chunks of speech (300ms) + 7 chunks of brief pause (140ms = 4480B < 22400B).
	// Previously endSilenceChunks=7 would split sentences at 140ms!
	for i := 0; i < 15; i++ {
		hub.ingestDirectVoicePCM(speech20ms)
	}
	for i := 0; i < 7; i++ {
		hub.ingestDirectVoicePCM(silence20ms)
	}
	hub.vadMu.Lock()
	stillActive := hub.vadActive
	silBytes := hub.vadSilenceBytes
	hub.vadMu.Unlock()
	if !stillActive || silBytes != 7*640 {
		t.Fatalf("20ms VAD split prematurely after 140ms pause: active=%v silBytes=%d", stillActive, silBytes)
	}

	// 3. Resume speech -> resets silence counter, then feed 35 chunks of silence (700ms = 22400B) -> completes utterance.
	hub.ingestDirectVoicePCM(speech20ms)
	for i := 0; i < 35; i++ {
		hub.ingestDirectVoicePCM(silence20ms)
	}
	hub.vadMu.Lock()
	activeAfter700ms := hub.vadActive
	bufAfter700ms := len(hub.vadBuf)
	hub.vadMu.Unlock()
	if activeAfter700ms || bufAfter700ms != 0 {
		t.Fatalf("expected VAD to finalize after 700ms silence, got active=%v buf=%d", activeAfter700ms, bufAfter700ms)
	}

	// 4. Planner mode mic_toggle(muted: true) flushes >= minSpeechBytes buffered speech before clearing.
	t.Setenv("ADK_COMPUTER_USE_AGENT_MODE", "direct")
	const localID = "local-desktop"
	const localSecret = "vad-mute-flush-secret-0123456789abcdef" //gitleaks:allow
	hub2, err := NewHub(HubConfig{
		Store:           st,
		LocalHostID:     localID,
		LocalHostSecret: localSecret,
	})
	if err != nil {
		t.Fatalf("NewHub hub2: %v", err)
	}
	t.Cleanup(func() { _ = hub2.Close() })
	hub2.planner = nil
	ts := httptest.NewServer(hub2.Handler())
	t.Cleanup(ts.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	hostWS, err := dialAndAuth(t, ctx, wsURL(ts.URL, "/host"), localID, localSecret)
	if err != nil {
		t.Fatalf("dial /host: %v", err)
	}
	defer func() { _ = hostWS.CloseNow() }()

	// Unmute -> listening, buffer 400ms speech (12800B >= 6400B), then mute -> flushed & cleared.
	if err := hostWS.Write(ctx, websocket.MessageText, []byte(`{"type":"mic_toggle","muted":false}`)); err != nil {
		t.Fatalf("write unmute: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && !hub2.isDirectVoiceListening() {
		time.Sleep(5 * time.Millisecond)
	}
	for i := 0; i < 20; i++ {
		hub2.ingestDirectVoicePCM(speech20ms)
	}
	hub2.vadMu.Lock()
	preMuteLen := len(hub2.vadBuf)
	hub2.vadMu.Unlock()
	if preMuteLen < directVoiceVADMinSpeechBytes {
		t.Fatalf("expected >=%d buffered speech bytes before mute, got %d", directVoiceVADMinSpeechBytes, preMuteLen)
	}
	if err := hostWS.Write(ctx, websocket.MessageText, []byte(`{"type":"mic_toggle","muted":true}`)); err != nil {
		t.Fatalf("write mute: %v", err)
	}
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && hub2.isDirectVoiceListening() {
		time.Sleep(5 * time.Millisecond)
	}
	hub2.vadMu.Lock()
	postMuteLen := len(hub2.vadBuf)
	postMuteActive := hub2.vadActive
	hub2.vadMu.Unlock()
	if postMuteLen != 0 || postMuteActive || hub2.isDirectVoiceListening() {
		t.Fatalf("expected mute flush to clear vadBuf & stop listening, got len=%d active=%v listening=%v",
			postMuteLen, postMuteActive, hub2.isDirectVoiceListening())
	}
}

func TestPTTHotMicRaceAndPreConnectAudioBuffer(t *testing.T) {
	t.Parallel()
	t.Run("ptt_release_during_connect_leaves_session_muted", func(t *testing.T) {
		st, err := store.Open(filepath.Join(t.TempDir(), "adk-computer-use-ptt-race.db"))
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		t.Cleanup(func() { _ = st.Close() })

		const localID = "local-desktop"
		const localSecret = "ptt-race-test-secret-0123456789abcdef" //gitleaks:allow

		inStart := make(chan struct{})
		releaseStart := make(chan struct{})
		sentCh := make(chan agent.LiveRequest, 32)

		hub, err := NewHub(HubConfig{
			Store:           st,
			Safety:          safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
			LocalHostID:     localID,
			LocalHostSecret: localSecret,
			SessionFactory: func(ctx context.Context, cfg live.Config) (*live.Session, error) {
				close(inStart)
				<-releaseStart
				cfg.LiveStarter = func(ctx context.Context, _ agent.Agent, _ agent.LiveRunConfig) (agent.LiveSession, iter.Seq2[*session.Event, error], error) {
					seq := func(yield func(*session.Event, error) bool) { <-ctx.Done() }
					return &noopLiveSession{sent: sentCh}, seq, nil
				}
				return live.Start(ctx, cfg)
			},
		})
		if err != nil {
			t.Fatalf("NewHub: %v", err)
		}
		t.Cleanup(func() { _ = hub.Close() })

		ts := httptest.NewServer(hub.Handler())
		t.Cleanup(ts.Close)

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		hostWS, err := dialAndAuth(t, ctx, wsURL(ts.URL, "/host"), localID, localSecret)
		if err != nil {
			t.Fatalf("dial /host: %v", err)
		}
		defer func() { _ = hostWS.CloseNow() }()

		micStates := make(chan bool, 16)
		go func() {
			for {
				_, raw, err := hostWS.Read(ctx)
				if err != nil {
					return
				}
				var env map[string]any
				if json.Unmarshal(raw, &env) != nil {
					continue
				}
				if env["type"] == "mic_state" {
					if m, ok := env["muted"].(bool); ok {
						micStates <- m
					}
				}
			}
		}()

		// Press PTT -> starts connecting Live session.
		if err := hostWS.Write(ctx, websocket.MessageText, []byte(`{"type":"mic_toggle","muted":false}`)); err != nil {
			t.Fatalf("write unmute: %v", err)
		}
		select {
		case <-inStart:
		case <-time.After(2 * time.Second):
			t.Fatal("StartSession did not begin")
		}

		// Speak 3 distinct PCM chunks BEFORE releasing PTT while StartSession is still connecting.
		wantAmps := []int16{500, 700, 900}
		const chunkLen = 3200
		wantBytes := len(wantAmps) * chunkLen
		for _, amp := range wantAmps {
			frame := append([]byte{protocol.FrameAudioPCM}, makePCMChunk(chunkLen, amp)...)
			if err := hostWS.Write(ctx, websocket.MessageBinary, frame); err != nil {
				t.Fatalf("write pre-connect audio amp=%d: %v", amp, err)
			}
		}
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			hub.preAudioMu.Lock()
			n := hub.preAudioBytes
			hub.preAudioMu.Unlock()
			if n == wantBytes {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		hub.preAudioMu.Lock()
		gotPreBytes := hub.preAudioBytes
		hub.preAudioMu.Unlock()
		if gotPreBytes != wantBytes {
			t.Fatalf("preAudioBytes before PTT release = %d, want %d", gotPreBytes, wantBytes)
		}

		// Release PTT BEFORE StartSession completes!
		if err := hostWS.Write(ctx, websocket.MessageText, []byte(`{"type":"mic_toggle","muted":true}`)); err != nil {
			t.Fatalf("write mute: %v", err)
		}
		// Wait for desiredMuted to flip to true before releasing connect gate.
		deadline = time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) && !hub.desiredMuted.Load() {
			time.Sleep(5 * time.Millisecond)
		}
		if !hub.desiredMuted.Load() {
			t.Fatal("expected desiredMuted=true after PTT release")
		}
		// Pre-connect speech MUST be preserved while StartSession is still connecting.
		hub.preAudioMu.Lock()
		preservedBytes := hub.preAudioBytes
		hub.preAudioMu.Unlock()
		if preservedBytes != wantBytes {
			t.Fatalf(
				"PTT release during connect cleared preConnectAudio: got %d bytes, want %d",
				preservedBytes,
				wantBytes,
			)
		}
		close(releaseStart)

		// Wait for session to attach and verify it stays muted (no hot mic!).
		deadline = time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) && hub.Session() == nil {
			time.Sleep(10 * time.Millisecond)
		}
		sess := hub.Session()
		if sess == nil {
			t.Fatal("expected session to connect")
		}
		time.Sleep(40 * time.Millisecond)
		if !sess.IsMuted() {
			t.Fatal("PTT hot-mic race: session was unmuted after user already released PTT")
		}

		// Verify all 3 buffered PCM chunks were delivered in strict FIFO order BEFORE AudioStreamEnd.
		var gotAmps []int16
		gotBytes := 0
		sawAudioStreamEnd := false
		waitReplay := time.After(2 * time.Second)
		for !sawAudioStreamEnd {
			select {
			case req := <-sentCh:
				if blob, ok := req.RealtimeInput.(*genai.Blob); ok && blob != nil &&
					strings.HasPrefix(blob.MIMEType, "audio/pcm") {
					if sawAudioStreamEnd {
						t.Fatal("received PCM audio after AudioStreamEnd")
					}
					if len(blob.Data) >= 2 {
						amp := int16(uint16(blob.Data[0]) | uint16(blob.Data[1])<<8)
						gotAmps = append(gotAmps, amp)
					}
					gotBytes += len(blob.Data)
				} else if req.RealtimeInput != nil &&
					strings.HasSuffix(fmt.Sprintf("%T", req.RealtimeInput), "audioStreamEndSignal") {
					if gotBytes != wantBytes {
						t.Fatalf(
							"AudioStreamEnd arrived before full pre-connect replay: got %d / %d bytes",
							gotBytes,
							wantBytes,
						)
					}
					sawAudioStreamEnd = true
				}
			case <-waitReplay:
				t.Fatalf("timed out waiting for pre-connect audio + AudioStreamEnd (bytes=%d/%d, amps=%v, sawEnd=%v)",
					gotBytes, wantBytes, gotAmps, sawAudioStreamEnd)
			}
		}
		if len(gotAmps) != len(wantAmps) {
			t.Fatalf("replayed chunk count = %d (%v), want %d (%v)", len(gotAmps), gotAmps, len(wantAmps), wantAmps)
		}
		for i, want := range wantAmps {
			if gotAmps[i] != want {
				t.Fatalf("replayed chunk[%d] amp = %d, want %d (full=%v)", i, gotAmps[i], want, gotAmps)
			}
		}

		// Ensure no unmuted (false) mic_state was emitted after PTT release.
		sawTrue := false
		waitMic := time.NewTimer(500 * time.Millisecond)
		defer waitMic.Stop()
	drainMic:
		for {
			select {
			case m := <-micStates:
				if m {
					sawTrue = true
				} else {
					t.Fatal("unexpected mic_state=false emitted after PTT was already released")
				}
			default:
				if sawTrue {
					break drainMic
				}
				select {
				case m := <-micStates:
					if m {
						sawTrue = true
					} else {
						t.Fatal("unexpected mic_state=false emitted after PTT was already released")
					}
				case <-waitMic.C:
					t.Fatal("expected mic_state=true to be emitted")
				}
			}
		}
	})

	t.Run("pre_connect_audio_ring_replays_on_session_start", func(t *testing.T) {
		st, err := store.Open(filepath.Join(t.TempDir(), "adk-computer-use-preaudio.db"))
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		t.Cleanup(func() { _ = st.Close() })

		const localID = "local-desktop"
		const localSecret = "preaudio-test-secret-0123456789abcdef"

		inStart := make(chan struct{})
		releaseStart := make(chan struct{})
		sentCh := make(chan agent.LiveRequest, 256)

		hub, err := NewHub(HubConfig{
			Store:           st,
			Safety:          safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
			LocalHostID:     localID,
			LocalHostSecret: localSecret,
			SessionFactory: func(ctx context.Context, cfg live.Config) (*live.Session, error) {
				close(inStart)
				<-releaseStart
				cfg.LiveStarter = func(ctx context.Context, _ agent.Agent, _ agent.LiveRunConfig) (agent.LiveSession, iter.Seq2[*session.Event, error], error) {
					seq := func(yield func(*session.Event, error) bool) { <-ctx.Done() }
					return &noopLiveSession{sent: sentCh}, seq, nil
				}
				return live.Start(ctx, cfg)
			},
		})
		if err != nil {
			t.Fatalf("NewHub: %v", err)
		}
		t.Cleanup(func() { _ = hub.Close() })

		ts := httptest.NewServer(hub.Handler())
		t.Cleanup(ts.Close)

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		hostWS, err := dialAndAuth(t, ctx, wsURL(ts.URL, "/host"), localID, localSecret)
		if err != nil {
			t.Fatalf("dial /host: %v", err)
		}
		defer func() { _ = hostWS.CloseNow() }()

		// Start connecting via mic_toggle(muted:false).
		if err := hostWS.Write(ctx, websocket.MessageText, []byte(`{"type":"mic_toggle","muted":false}`)); err != nil {
			t.Fatalf("write unmute: %v", err)
		}
		select {
		case <-inStart:
		case <-time.After(2 * time.Second):
			t.Fatal("StartSession did not begin")
		}

		// Stream 80,000 bytes (25 x 3200B) with distinct marker amps while sessionStartDone != nil -> ring caps at 64,000 bytes (chunks 5..24).
		for i := 0; i < 25; i++ {
			chunk := makePCMChunk(3200, int16(100+i*10))
			frame := append([]byte{protocol.FrameAudioPCM}, chunk...)
			if err := hostWS.Write(ctx, websocket.MessageBinary, frame); err != nil {
				t.Fatalf("write audio chunk %d: %v", i, err)
			}
		}
		wantLastAmp := int16(100 + 24*10)
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			hub.preAudioMu.Lock()
			n := hub.preAudioBytes
			var lastAmp int16
			if len(hub.preAudioChunks) > 0 && len(hub.preAudioChunks[len(hub.preAudioChunks)-1]) >= 2 {
				last := hub.preAudioChunks[len(hub.preAudioChunks)-1]
				lastAmp = int16(uint16(last[0]) | uint16(last[1])<<8)
			}
			hub.preAudioMu.Unlock()
			if n == maxPreConnectAudioBytes && lastAmp == wantLastAmp {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		hub.preAudioMu.Lock()
		buffered := hub.preAudioBytes
		var gotLastAmp int16
		if len(hub.preAudioChunks) > 0 && len(hub.preAudioChunks[len(hub.preAudioChunks)-1]) >= 2 {
			last := hub.preAudioChunks[len(hub.preAudioChunks)-1]
			gotLastAmp = int16(uint16(last[0]) | uint16(last[1])<<8)
		}
		hub.preAudioMu.Unlock()
		if buffered != maxPreConnectAudioBytes || gotLastAmp != wantLastAmp {
			t.Fatalf(
				"preAudioBytes = %d (lastAmp=%d), want capped %d (lastAmp=%d)",
				buffered,
				gotLastAmp,
				maxPreConnectAudioBytes,
				wantLastAmp,
			)
		}

		// Release connect gate -> buffered audio must replay in FIFO order BEFORE any live packet interleaves.
		close(releaseStart)

		// Send a distinct live packet once session is published.
		liveFrame := append([]byte{protocol.FrameAudioPCM}, makePCMChunk(3200, 9999)...)
		deadline = time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) && hub.Session() == nil {
			time.Sleep(5 * time.Millisecond)
		}
		if err := hostWS.Write(ctx, websocket.MessageBinary, liveFrame); err != nil {
			t.Fatalf("write post-connect live chunk: %v", err)
		}

		var gotAmps []int16
		replayedBytes := 0
		waitUntil := time.After(2 * time.Second)
		for len(gotAmps) < 21 {
			select {
			case req := <-sentCh:
				if blob, ok := req.RealtimeInput.(*genai.Blob); ok && blob != nil &&
					strings.HasPrefix(blob.MIMEType, "audio/pcm") {
					if len(blob.Data) >= 2 {
						gotAmps = append(gotAmps, int16(uint16(blob.Data[0])|uint16(blob.Data[1])<<8))
					}
					replayedBytes += len(blob.Data)
				}
			case <-waitUntil:
				t.Fatalf(
					"timed out waiting for FIFO audio replay: got %d chunks (%d bytes)",
					len(gotAmps),
					replayedBytes,
				)
			}
		}
		for idx := 0; idx < 20; idx++ {
			want := int16(100 + (idx+5)*10)
			if gotAmps[idx] != want {
				t.Fatalf(
					"pre-connect chunk[%d] amp = %d, want %d (interleaving or out-of-order replay: %v)",
					idx,
					gotAmps[idx],
					want,
					gotAmps,
				)
			}
		}
		if gotAmps[20] != 9999 {
			t.Fatalf("expected live packet (9999) after all 20 pre-connect chunks, got %d", gotAmps[20])
		}
	})
}

func TestPlannerVoiceSpeculativeDuplicateSkipped(t *testing.T) {
	var sttCalls atomic.Int32
	sttSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sttCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"candidates":[{"content":{"role":"model","parts":[{"text":"Next tab."}]}}]}`)
	}))
	t.Cleanup(sttSrv.Close)

	t.Setenv("ADK_COMPUTER_USE_AGENT_MODE", "direct")
	t.Setenv("GEMINI_API_KEY", "test-planner-stt-key")
	t.Setenv("GOOGLE_GEMINI_BASE_URL", sttSrv.URL)

	st, err := store.Open(filepath.Join(t.TempDir(), "adk-computer-use-planner-spec-dedupe.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	const localID = "local-desktop"
	const localSecret = "planner-spec-dedupe-secret-0123456789abcdef"

	hub, err := NewHub(HubConfig{
		Store:           st,
		Safety:          safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
		LocalHostID:     localID,
		LocalHostSecret: localSecret,
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })

	ts := httptest.NewServer(hub.Handler())
	t.Cleanup(ts.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	hostWS, err := dialAndAuth(t, ctx, wsURL(ts.URL, "/host"), localID, localSecret)
	if err != nil {
		t.Fatalf("dial /host: %v", err)
	}
	defer func() { _ = hostWS.CloseNow() }()

	var actionCount atomic.Int32
	go func() {
		for {
			_, raw, err := hostWS.Read(ctx)
			if err != nil {
				return
			}
			var env map[string]any
			if json.Unmarshal(raw, &env) != nil {
				continue
			}
			if env["type"] == "action" {
				actionCount.Add(1)
				id, _ := env["id"].(string)
				if id == "" {
					id, _ = env["action_id"].(string)
				}
				ack, _ := json.Marshal(map[string]any{
					"type":      "action_ack",
					"action_id": id,
					"ok":        true,
				})
				_ = hostWS.Write(ctx, websocket.MessageText, ack)
			}
		}
	}()

	// 1. Hold PTT in Planner mode and stream 400ms of speech into VAD buffer.
	if err := hostWS.Write(ctx, websocket.MessageText, []byte(`{"type":"mic_toggle","muted":false}`)); err != nil {
		t.Fatalf("write unmute: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && !hub.isDirectVoiceListening() {
		time.Sleep(5 * time.Millisecond)
	}
	speech20ms := makePCMChunk(640, 1200)
	frame := append([]byte{protocol.FrameAudioPCM}, speech20ms...)
	for i := 0; i < 20; i++ {
		if err := hostWS.Write(ctx, websocket.MessageBinary, frame); err != nil {
			t.Fatalf("write speech chunk %d: %v", i, err)
		}
	}

	// 2. LocalSpeechFastpath fires speculative_voice_text("next tab") before PTT release.
	if err := hostWS.Write(
		ctx,
		websocket.MessageText,
		[]byte(`{"type":"speculative_voice_text","text":"next tab"}`),
	); err != nil {
		t.Fatalf("write speculative_voice_text: %v", err)
	}
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && actionCount.Load() < 1 {
		time.Sleep(5 * time.Millisecond)
	}
	if got := actionCount.Load(); got != 1 {
		t.Fatalf("expected 1 speculative action before PTT release, got %d", got)
	}

	// 3. PTT release flushes VAD -> transcribeAndRouteDirectVoice receives "Next tab." -> MUST dedupe!
	if err := hostWS.Write(ctx, websocket.MessageText, []byte(`{"type":"mic_toggle","muted":true}`)); err != nil {
		t.Fatalf("write mute: %v", err)
	}
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && sttCalls.Load() < 1 {
		time.Sleep(5 * time.Millisecond)
	}
	if sttCalls.Load() < 1 {
		t.Fatal("expected flushed Planner voice utterance to invoke STT")
	}
	// Allow any erroneous duplicate dispatch to settle.
	time.Sleep(80 * time.Millisecond)
	if got := actionCount.Load(); got != 1 {
		t.Fatalf("Planner voice STT double-executed speculative command 'next tab': actionCount=%d, want 1", got)
	}

	// 4. After speculative dedupe entry is consumed (or expires), Planner voice STT executes normally.
	hub.utteranceGate.Reset()
	hub.transcribeAndRouteDirectVoice(makePCMChunk(6400, 1200))
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && actionCount.Load() < 2 {
		time.Sleep(5 * time.Millisecond)
	}
	if got := actionCount.Load(); got != 2 {
		t.Fatalf(
			"expected non-duplicate Planner voice STT command to execute after dedupe window, got actionCount=%d",
			got,
		)
	}
}

func TestHostOverlayClearAndHudReady(t *testing.T) {
	t.Parallel()
	st, err := store.Open(filepath.Join(t.TempDir(), "adk-computer-use-hud-ready.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	const localID = "local-desktop"
	const localSecret = "hud-ready-test-secret-0123456789abcdef"

	hub, err := NewHub(HubConfig{
		Store:           st,
		Safety:          safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
		LocalHostID:     localID,
		LocalHostSecret: localSecret,
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })

	_, _ = hub.overlays.AddAnnotation(
		protocol.Annotation{ID: "ann-1", Kind: protocol.AnnotationCircle, X: 100, Y: 100, W: 40, H: 40},
	)
	_, _ = hub.overlays.AddAnnotation(
		protocol.Annotation{ID: "ann-2", Kind: protocol.AnnotationBox, X: 300, Y: 300, W: 80, H: 80},
	)

	ts := httptest.NewServer(hub.Handler())
	t.Cleanup(ts.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	hostWS, err := dialAndAuth(t, ctx, wsURL(ts.URL, "/host"), localID, localSecret)
	if err != nil {
		t.Fatalf("dial /host: %v", err)
	}
	defer func() { _ = hostWS.CloseNow() }()

	// 1. hud_ready on /host returns ready + overlay snapshot directly on /host.
	if err := hostWS.Write(ctx, websocket.MessageText, []byte(`{"type":"hud_ready"}`)); err != nil {
		t.Fatalf("write hud_ready: %v", err)
	}
	var gotReady, gotOverlay bool
	for !gotReady || !gotOverlay {
		_, raw, err := hostWS.Read(ctx)
		if err != nil {
			t.Fatalf("read after hud_ready: %v", err)
		}
		var env map[string]any
		if json.Unmarshal(raw, &env) != nil {
			continue
		}
		switch env["type"] {
		case "ready":
			gotReady = true
			if env["settings"] == nil || env["overlays"] == nil {
				t.Fatalf("ready frame missing settings/overlays: %+v", env)
			}
		case "overlay":
			gotOverlay = true
		}
	}

	// 2. overlay_clear with specific ids removes only closed-window annotations and broadcasts.
	if err := hostWS.Write(ctx, websocket.MessageText, []byte(`{"type":"overlay_clear","ids":["ann-1"]}`)); err != nil {
		t.Fatalf("write overlay_clear: %v", err)
	}
	for {
		_, raw, err := hostWS.Read(ctx)
		if err != nil {
			t.Fatalf("read after overlay_clear: %v", err)
		}
		var env map[string]any
		if json.Unmarshal(raw, &env) != nil {
			continue
		}
		if env["type"] == "overlay" && len(hub.overlays.Snapshot().Annotations) == 1 {
			break
		}
	}
	snap := hub.overlays.Snapshot()
	if len(snap.Annotations) != 1 || snap.Annotations[0].ID != "ann-2" {
		t.Fatalf("expected only ann-2 remaining after overlay_clear([ann-1]), got %+v", snap.Annotations)
	}
}

func TestDirectionalVoiceDedupeAllowsIntentionalRepeats(t *testing.T) {
	t.Parallel()
	st, err := store.Open(filepath.Join(t.TempDir(), "directional-dedupe.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	hub, err := NewHub(HubConfig{
		Store:  st,
		Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
		Clock:  func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })

	// 1. Speculative STT -> Server STT dedupes once and consumes the slot.
	hub.recordSpeculativeMatch("next tab")
	if !hub.consumeSpeculativeDuplicate("Next tab.") {
		t.Fatal("expected first server STT after speculative STT to dedupe")
	}
	// Slot consumed: a second intentional "next tab" 500ms later executes!
	now = now.Add(500 * time.Millisecond)
	if hub.consumeSpeculativeDuplicate("next tab") {
		t.Fatal("expected second intentional 'next tab' not to be suppressed after slot consumed")
	}

	// 2. Server STT -> late PTT forceCommit speculative STT dedupes once and consumes.
	hub.recordServerVoiceMatch("scroll down")
	if !hub.consumeServerVoiceDuplicate("Scroll down!") {
		t.Fatal("expected late speculative STT after server STT to dedupe")
	}
	// Slot consumed: consecutive "scroll down" 500ms later is NOT suppressed!
	now = now.Add(500 * time.Millisecond)
	if hub.consumeServerVoiceDuplicate("scroll down") {
		t.Fatal("expected second intentional speculative 'scroll down' not to be suppressed")
	}

	// 3. Repeated server-only commands within 2.5s never suppress each other.
	hub.recordServerVoiceMatch("zoom in")
	now = now.Add(400 * time.Millisecond)
	if hub.consumeSpeculativeDuplicate("zoom in") {
		t.Fatal("server-recorded voice command must not block consecutive server-side repeat")
	}

	// 4. Repeated speculative-only commands within 2.5s never suppress each other.
	hub.recordSpeculativeMatch("scroll down")
	now = now.Add(400 * time.Millisecond)
	if hub.consumeServerVoiceDuplicate("scroll down") {
		t.Fatal("speculative-recorded voice command must not block consecutive speculative repeat")
	}

	// 5. Fast back-to-back repeats: two speculative "next tab" before either server
	// transcript arrives deduplicate 1:1 (producing 2 executions, never 3).
	hub.recordSpeculativeMatch("next tab")
	now = now.Add(300 * time.Millisecond)
	hub.recordSpeculativeMatch("next tab")
	now = now.Add(200 * time.Millisecond)
	if !hub.consumeSpeculativeDuplicate("next tab") {
		t.Fatal("expected first server transcript to match first queued speculative entry")
	}
	if !hub.consumeSpeculativeDuplicate("next tab") {
		t.Fatal("expected second server transcript to match second queued speculative entry")
	}
	if hub.consumeSpeculativeDuplicate("next tab") {
		t.Fatal("expected third server transcript not to be suppressed after queue drained")
	}
}

func TestAutoResumeYieldedHostOnExplicitUserTurnNotStopped(t *testing.T) {
	t.Parallel()
	st, err := store.Open(filepath.Join(t.TempDir(), "adk-computer-use-autoresume.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	const localID = "local-desktop"
	const localSecret = "autoresume-secret-0123456789abcdef"

	hub, err := NewHub(HubConfig{
		Store:           st,
		Safety:          safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		LocalHostID:     localID,
		LocalHostSecret: localSecret,
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })
	// Disable live LLM calls while testing Hub host safety/resume routing.
	hub.planner = nil

	ts := httptest.NewServer(hub.Handler())
	t.Cleanup(ts.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	hostWS, err := dialAndAuth(t, ctx, wsURL(ts.URL, "/host"), localID, localSecret)
	if err != nil {
		t.Fatalf("dial /host: %v", err)
	}
	defer func() { _ = hostWS.CloseNow() }()

	resumeCh := make(chan struct{}, 4)
	go func() {
		for {
			_, raw, err := hostWS.Read(ctx)
			if err != nil {
				return
			}
			var env map[string]any
			if json.Unmarshal(raw, &env) != nil {
				continue
			}
			if env["type"] == "resume" {
				select {
				case resumeCh <- struct{}{}:
				default:
				}
			}
		}
	}()

	// Put hub in acting mode, then host reports yielded (incidental mouse move).
	hub.mu.Lock()
	hub.mode = "acting"
	hub.mu.Unlock()

	if err := hostWS.Write(
		ctx,
		websocket.MessageText,
		[]byte(`{"type":"safety_state","state":"yielded","reason":"mouse_moved"}`),
	); err != nil {
		t.Fatalf("write safety_state yielded: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		hub.mu.RLock()
		stState := hub.hostSafetyState
		mode := hub.mode
		hub.mu.RUnlock()
		if stState == "yielded" && mode == "paused" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	hub.mu.RLock()
	if hub.hostSafetyState != "yielded" || hub.mode != "paused" {
		hub.mu.RUnlock()
		t.Fatalf("expected hostSafetyState=yielded mode=paused, got state=%q mode=%q", hub.hostSafetyState, hub.mode)
	}
	hub.mu.RUnlock()

	// (a) New explicit user turn MUST auto-resume yielded host and clear mode -> observing.
	hub.dispatchAgentTurn(ctx, turnSpec{Text: "click save", Source: "voice_stt"})

	select {
	case <-resumeCh:
	case <-time.After(1 * time.Second):
		t.Fatal("expected server to send {\"type\":\"resume\"} to yielded host on new explicit user turn")
	}
	hub.mu.RLock()
	if hub.hostSafetyState != "active" || hub.mode != "observing" {
		hub.mu.RUnlock()
		t.Fatalf(
			"expected hostSafetyState=active mode=observing after auto-resume, got state=%q mode=%q",
			hub.hostSafetyState,
			hub.mode,
		)
	}
	hub.mu.RUnlock()

	// (b) Explicit Esc x2 emergency stop ("stopped") MUST NOT auto-resume on new user turn.
	if err := hostWS.Write(
		ctx,
		websocket.MessageText,
		[]byte(`{"type":"safety_state","state":"stopped","reason":"emergency_stop"}`),
	); err != nil {
		t.Fatalf("write safety_state stopped: %v", err)
	}
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		hub.mu.RLock()
		stState := hub.hostSafetyState
		hub.mu.RUnlock()
		if stState == "stopped" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	hub.mu.RLock()
	if hub.hostSafetyState != "stopped" {
		hub.mu.RUnlock()
		t.Fatalf("expected hostSafetyState=stopped, got %q", hub.hostSafetyState)
	}
	hub.mu.RUnlock()

	hub.dispatchAgentTurn(ctx, turnSpec{Text: "click save again", Source: "voice_stt"})

	select {
	case <-resumeCh:
		t.Fatal("expected NO {\"type\":\"resume\"} after Esc x2 safety_state=stopped")
	case <-time.After(150 * time.Millisecond):
	}
	hub.mu.RLock()
	if hub.hostSafetyState != "stopped" {
		hub.mu.RUnlock()
		t.Fatalf("expected hostSafetyState to remain stopped, got %q", hub.hostSafetyState)
	}
	hub.mu.RUnlock()
}

func TestRequestFrameSentWhenFrameAgeExceeds1500ms(t *testing.T) {
	t.Parallel()
	st, err := store.Open(filepath.Join(t.TempDir(), "adk-computer-use-reqframe.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	const localID = "local-desktop"
	const localSecret = "reqframe-secret-0123456789abcdef" //gitleaks:allow

	var clockMu sync.Mutex
	now := time.Now()
	hub, err := NewHub(HubConfig{
		Store:           st,
		Safety:          safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		LocalHostID:     localID,
		LocalHostSecret: localSecret,
		Clock: func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return now
		},
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })

	ts := httptest.NewServer(hub.Handler())
	t.Cleanup(ts.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	hostWS, err := dialAndAuth(t, ctx, wsURL(ts.URL, "/host"), localID, localSecret)
	if err != nil {
		t.Fatalf("dial /host: %v", err)
	}
	defer func() { _ = hostWS.CloseNow() }()

	reqFrameCh := make(chan struct{}, 4)
	go func() {
		for {
			_, raw, err := hostWS.Read(ctx)
			if err != nil {
				return
			}
			var env map[string]any
			if json.Unmarshal(raw, &env) != nil {
				continue
			}
			if env["type"] == "request_frame" {
				select {
				case reqFrameCh <- struct{}{}:
				default:
				}
			}
		}
	}()

	jpegBytes := makeValidJPEG(t)
	if _, err := hub.mailbox.Update(1, 128, 128, jpegBytes); err != nil {
		t.Fatalf("mailbox.Update(1): %v", err)
	}

	// Fresh frame (<= 1500ms): MUST NOT send request_frame.
	hub.ensureFreshFrameForTurn(ctx)
	select {
	case <-reqFrameCh:
		t.Fatal("did not expect request_frame for fresh frame (age <= 1500ms)")
	case <-time.After(80 * time.Millisecond):
	}

	// Stale frame (> 1500ms): MUST send request_frame and wake when fresh frame arrives.
	clockMu.Lock()
	now = time.Now().Add(2 * time.Second)
	clockMu.Unlock()

	doneCh := make(chan struct{})
	go func() {
		defer close(doneCh)
		hub.ensureFreshFrameForTurn(ctx)
	}()

	select {
	case <-reqFrameCh:
	case <-time.After(1 * time.Second):
		t.Fatal("expected server to send {\"type\":\"request_frame\"} when frame_age > 1500ms")
	}

	if _, err := hub.mailbox.Update(2, 128, 128, jpegBytes); err != nil {
		t.Fatalf("mailbox.Update(2): %v", err)
	}
	select {
	case <-doneCh:
	case <-time.After(1 * time.Second):
		t.Fatal("expected ensureFreshFrameForTurn to return promptly after fresh frame arrived")
	}
	if f := hub.mailbox.Latest(); f == nil || f.FrameID != 2 {
		t.Fatalf("expected latest frame ID 2, got %+v", f)
	}
}

func TestWave2ASRJitterAndRuntimeStateGrounding(t *testing.T) {
	t.Parallel()

	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()
	h, err := NewHub(HubConfig{Store: st})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer func() { _ = h.Close() }()
	h.fastHandsActive.Store(1)
	h.sessionCtx.SetGoal(1, "Draw a diagram", false, nil)
	vcFalse := false
	h.sessionCtx.RecordAction(live.ContextAction{Kind: "click", OK: true, VisualChange: &vcFalse})
	ctxStr := h.voiceContext("try again", true, nil).String()
	if !strings.Contains(ctxStr, "[RUNTIME STATE]") || !strings.Contains(ctxStr, "agent_running=true") ||
		!strings.Contains(ctxStr, "vc=false") {
		t.Fatalf("expected [RUNTIME STATE] with agent_running=true and vc=false, got:\n%s", ctxStr)
	}
}

func TestEnsureFreshFrameForTurnEmptyMailbox(t *testing.T) {
	t.Parallel()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	const (
		localID     = "local-empty-frame-host"
		localSecret = "local-empty-frame-secret"
	)
	hub, err := NewHub(HubConfig{
		Store:           st,
		LocalHostID:     localID,
		LocalHostSecret: localSecret,
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })

	ts := httptest.NewServer(hub.Handler())
	t.Cleanup(ts.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	hostWS, err := dialAndAuth(t, ctx, wsURL(ts.URL, "/host"), localID, localSecret)
	if err != nil {
		t.Fatalf("dial /host: %v", err)
	}
	defer func() { _ = hostWS.CloseNow() }()
	waitForHostConnected(t, hub)

	reqFrameCh := make(chan struct{}, 2)
	go func() {
		for {
			_, raw, err := hostWS.Read(ctx)
			if err != nil {
				return
			}
			var env map[string]any
			if json.Unmarshal(raw, &env) != nil {
				continue
			}
			if env["type"] == "request_frame" {
				select {
				case reqFrameCh <- struct{}{}:
				default:
				}
			}
		}
	}()

	if hub.mailbox.HasFrame() {
		t.Fatal("precondition failed: expected empty mailbox")
	}

	doneCh := make(chan struct{})
	go func() {
		defer close(doneCh)
		hub.ensureFreshFrameForTurn(ctx)
	}()

	select {
	case <-reqFrameCh:
	case <-time.After(1 * time.Second):
		t.Fatal("expected ensureFreshFrameForTurn to send request_frame when mailbox is empty")
	}

	jpegBytes := makeValidJPEG(t)
	if _, err := hub.mailbox.Update(1, 128, 128, jpegBytes); err != nil {
		t.Fatalf("mailbox.Update(1): %v", err)
	}

	select {
	case <-doneCh:
	case <-time.After(1 * time.Second):
		t.Fatal("expected ensureFreshFrameForTurn to wake promptly when first frame arrives")
	}
	if !hub.mailbox.HasFrame() || hub.mailbox.Latest().FrameID != 1 {
		t.Fatalf("expected frame 1 in mailbox, got %+v", hub.mailbox.Latest())
	}
}

func TestOSWorldBridgeHostModeAndInfeasibleTurnEnd(t *testing.T) {
	t.Parallel()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if _, err := st.UpdateSettings(map[string]any{"safety_mode": protocol.SafetyModeMinimal}); err != nil {
		t.Fatalf("UpdateSettings: %v", err)
	}

	var (
		decisionsCalled atomic.Int32
		geminiCalled    atomic.Int32
		sawPointOnly    atomic.Bool
		sawSandboxEnv   atomic.Bool
	)
	decisionsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		decisionsCalled.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer decisionsSrv.Close()

	var hubRef *Hub
	geminiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "POINT-ONLY MODE") {
			sawPointOnly.Store(true)
		}
		if strings.Contains(string(body), "[SANDBOX ENV:") &&
			strings.Contains(string(body), "echo osworld-pass | sudo -S") {
			sawSandboxEnv.Store(true)
		}
		if strings.Contains(r.URL.Path, "streamGenerateContent") {
			geminiCalled.Add(1)
			if hubRef != nil && hubRef.sessionCtx != nil && hubRef.sessionCtx.Snapshot().GoalPointOnly {
				sawPointOnly.Store(true)
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write(
				[]byte(
					"data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"functionCall\":{\"name\":\"report_infeasible\",\"args\":{\"reason\":\"Two .code-workspace files cannot be merged natively\"}}}]}}]}\n\n",
				),
			)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"COMPLETE"}]}}]}`))
	}))
	defer geminiSrv.Close()

	const (
		localID     = "osworld-bridge-host"
		localSecret = "osworld-bridge-secret"
	)
	dClient := decisions.NewClient(decisions.Config{
		Endpoint:   decisionsSrv.URL,
		APIKey:     "test-key",
		HTTPClient: decisionsSrv.Client(),
	})
	hub, err := NewHub(HubConfig{
		Store:           st,
		LocalHostID:     localID,
		LocalHostSecret: localSecret,
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })
	hub.decisionsClient = dClient
	hub.decisionsRouter = fastpath.NewDecisionsRouter(fastpath.DecisionsRouterConfig{Client: dClient})
	hubRef = hub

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
		SessionContext: hub.sessionCtx,
		HostBridge:     hub,
		OnTranscript: func(role, text string, final bool) {
			hub.broadcastAll(map[string]any{
				"type":  "transcript",
				"role":  role,
				"text":  text,
				"final": final,
			})
		},
		Settings: func() protocol.Settings {
			s, err := st.GetSettings()
			if err != nil {
				return protocol.DefaultSettings()
			}
			return s
		},
	})
	_, _ = hub.mailbox.Update(1, 320, 200, makeValidJPEG(t))

	ts := httptest.NewServer(hub.Handler())
	t.Cleanup(ts.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	hostWS, err := dialAndAuth(t, ctx, wsURL(ts.URL, "/host"), localID, localSecret)
	if err != nil {
		t.Fatalf("dial /host: %v", err)
	}
	defer func() { _ = hostWS.CloseNow() }()

	// Normal host before declaring osworld_bridge capability: sudo MUST stay blocked
	// and sandbox_password MUST be ignored!
	nonOSWorldHello, _ := json.Marshal(map[string]any{
		"type":             "hello",
		"sandbox_password": "should-be-ignored",
	})
	if err := hostWS.Write(ctx, websocket.MessageText, nonOSWorldHello); err != nil {
		t.Fatalf("write non-osworld hello: %v", err)
	}
	time.Sleep(40 * time.Millisecond)
	if isOSW, pwd, _ := hub.hostTurnContext(nil); isOSW || pwd != "" {
		t.Fatalf("expected non-osworld host to ignore sandbox_password, got isOSWorld=%v pwd=%q", isOSW, pwd)
	}

	sudoCmd := protocol.ActionCommand{
		ID:   "sudo-check",
		Kind: protocol.ActionTypeText,
		Args: map[string]any{"text": "sudo apt-get update"},
	}
	if v := hub.safety.Evaluate(ctx, safety.Context{Action: sudoCmd}); v.Tier != protocol.TierBlock {
		t.Fatalf("expected sudo blocked for non-osworld host even in minimal mode, got %+v", v)
	}

	// Send hello declaring capabilities=["osworld_bridge"], sandbox_password, and max_steps.
	helloRaw, _ := json.Marshal(map[string]any{
		"type":             "hello",
		"capabilities":     []string{"osworld_bridge"},
		"sandbox_password": "osworld-pass",
		"max_steps":        25,
	})
	if err := hostWS.Write(ctx, websocket.MessageText, helloRaw); err != nil {
		t.Fatalf("write hello: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for !hub.safety.AllowSudo() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !hub.safety.AllowSudo() {
		t.Fatal("expected AllowSudo=true once osworld_bridge capability is registered")
	}
	if isOSW, pwd, maxS := hub.hostTurnContext(nil); !isOSW || pwd != "osworld-pass" || maxS != 25 {
		t.Fatalf("expected hostTurnContext=(true, %q, 25), got (%v, %q, %d)", "osworld-pass", isOSW, pwd, maxS)
	}
	if v := hub.safety.Evaluate(ctx, safety.Context{Action: sudoCmd}); v.Tier != protocol.TierSafe {
		t.Fatalf("expected sudo allowed for osworld_bridge host in minimal safety mode, got %+v", v)
	}

	turnEndCh := make(chan map[string]any, 4)
	assistantTranscriptCh := make(chan map[string]any, 4)
	go func() {
		for {
			_, raw, err := hostWS.Read(ctx)
			if err != nil {
				return
			}
			var env map[string]any
			if json.Unmarshal(raw, &env) != nil {
				continue
			}
			switch env["type"] {
			case "turn_end":
				select {
				case turnEndCh <- env:
				default:
				}
			case "transcript":
				if role, _ := env["role"].(string); role == "computer_use" {
					select {
					case assistantTranscriptCh <- env:
					default:
					}
				}
			}
		}
	}()

	// Send a user_text that matches BOTH point-only intent ("highlight the send button")
	// and would normally trigger DecisionsRouter: osworld_bridge must bypass both!
	utRaw, _ := json.Marshal(map[string]any{
		"type":   "user_text",
		"text":   "highlight the send button",
		"source": "typed",
	})
	if err := hostWS.Write(ctx, websocket.MessageText, utRaw); err != nil {
		t.Fatalf("write user_text: %v", err)
	}

	var turnEnd map[string]any
	select {
	case turnEnd = <-turnEndCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for turn_end message on osworld_bridge host")
	}
	var assistantTranscript map[string]any
	select {
	case assistantTranscript = <-assistantTranscriptCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for assistant transcript message on osworld_bridge host")
	}
	if decisionsCalled.Load() != 0 {
		t.Fatalf("expected DecisionsRouter skipped for osworld_bridge host, got %d calls", decisionsCalled.Load())
	}
	if geminiCalled.Load() < 1 {
		t.Fatal("expected Planner to run for osworld_bridge host")
	}
	if sawPointOnly.Load() {
		t.Fatal("expected osworld_bridge host NEVER to enable PointOnly mode")
	}
	if !sawSandboxEnv.Load() {
		t.Fatal("expected [SANDBOX ENV: ... echo osworld-pass | sudo -S ...] propagated to Planner")
	}
	if txt, _ := assistantTranscript["text"].(string); !strings.Contains(
		txt,
		"Two .code-workspace files cannot be merged natively",
	) {
		t.Fatalf("expected infeasible reason in assistant transcript, got %+v", assistantTranscript)
	}
	if turnEnd["reason"] != "infeasible" {
		t.Fatalf("expected turn_end reason=\"infeasible\", got %+v", turnEnd)
	}
	if inf, _ := turnEnd["infeasible"].(bool); !inf {
		t.Fatalf("expected turn_end infeasible=true, got %+v", turnEnd)
	}
}

func TestTurnEndEmittedWhenPendingDirectivesCannotContinue(t *testing.T) {
	t.Parallel()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	const (
		localID     = "pending-dir-host"
		localSecret = "pending-dir-secret"
	)
	hub, err := NewHub(HubConfig{
		Store:           st,
		LocalHostID:     localID,
		LocalHostSecret: localSecret,
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })

	hubRef := hub
	geminiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "streamGenerateContent") {
			// Inject a pending directive AND mark hostSafetyState="stopped" so
			// res.PendingDirectives is non-empty when the turn exits via
			// report_infeasible, while canContinue is false.
			_ = hubRef.planner.AppendDirective("follow up after stop")
			hubRef.mu.Lock()
			hubRef.hostSafetyState = "stopped"
			hubRef.mu.Unlock()

			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write(
				[]byte(
					"data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"functionCall\":{\"name\":\"report_infeasible\",\"args\":{\"reason\":\"Cannot proceed while stopped\"}}}]}}]}\n\n",
				),
			)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"COMPLETE"}]}}]}`))
	}))
	defer geminiSrv.Close()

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
	_, _ = hub.mailbox.Update(1, 320, 200, makeValidJPEG(t))

	ts := httptest.NewServer(hub.Handler())
	t.Cleanup(ts.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	hostWS, err := dialAndAuth(t, ctx, wsURL(ts.URL, "/host"), localID, localSecret)
	if err != nil {
		t.Fatalf("dial /host: %v", err)
	}
	defer func() { _ = hostWS.CloseNow() }()

	turnEndCh := make(chan map[string]any, 4)
	go func() {
		for {
			_, raw, err := hostWS.Read(ctx)
			if err != nil {
				return
			}
			var env map[string]any
			if json.Unmarshal(raw, &env) != nil {
				continue
			}
			if env["type"] == "turn_end" {
				select {
				case turnEndCh <- env:
				default:
				}
			}
		}
	}()

	hub.startTurn(context.Background(), turnSpec{Origin: originUserFastHands, Text: "Do something"})

	select {
	case turnEnd := <-turnEndCh:
		if turnEnd["reason"] != "infeasible" {
			t.Fatalf("expected turn_end reason=\"infeasible\", got %+v", turnEnd)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("expected turn_end emitted even when len(res.PendingDirectives) > 0 && !canContinue")
	}
}

func TestPreAuthHelloPopulatesSandboxPasswordAndMaxSteps(t *testing.T) {
	t.Parallel()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	const (
		localID     = "preauth-osworld-host"
		localSecret = "preauth-osworld-secret"
	)
	hub, err := NewHub(HubConfig{
		Store:           st,
		LocalHostID:     localID,
		LocalHostSecret: localSecret,
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })

	// Helper that performs a REAL pre-auth hello handshake over /host (no post-auth hello).
	dialWithPreAuthHello := func(ctx context.Context, url string, helloPayload map[string]any) *websocket.Conn {
		t.Helper()
		conn, _, err := websocket.Dial(ctx, url, nil)
		if err != nil {
			t.Fatalf("websocket.Dial: %v", err)
		}
		_, rawChal, err := conn.Read(ctx)
		if err != nil {
			_ = conn.CloseNow()
			t.Fatalf("read challenge: %v", err)
		}
		var chal struct {
			Type      string `json:"type"`
			Challenge string `json:"challenge"`
		}
		if err := json.Unmarshal(rawChal, &chal); err != nil || chal.Type != "challenge" {
			_ = conn.CloseNow()
			t.Fatalf("expected challenge frame, got %s", string(rawChal))
		}
		helloRaw, _ := json.Marshal(helloPayload)
		if err := conn.Write(ctx, websocket.MessageText, helloRaw); err != nil {
			_ = conn.CloseNow()
			t.Fatalf("write pre-auth hello: %v", err)
		}
		sig := protocol.SignChallenge(localID, localSecret, chal.Challenge)
		authRaw, _ := json.Marshal(map[string]any{
			"type":      "auth",
			"host_id":   localID,
			"signature": sig,
		})
		if err := conn.Write(ctx, websocket.MessageText, authRaw); err != nil {
			_ = conn.CloseNow()
			t.Fatalf("write auth: %v", err)
		}
		_, rawOK, err := conn.Read(ctx)
		if err != nil {
			_ = conn.CloseNow()
			t.Fatalf("read auth_ok: %v", err)
		}
		var resp struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(rawOK, &resp); err != nil || resp.Type != "auth_ok" {
			_ = conn.CloseNow()
			t.Fatalf("expected auth_ok, got %s", string(rawOK))
		}
		return conn
	}

	var (
		stepCounter   atomic.Int32
		sawSandboxEnv atomic.Bool
		sawBudget15   atomic.Bool
	)
	geminiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		bodyStr := string(body)
		if strings.Contains(bodyStr, "[SANDBOX ENV:") && strings.Contains(bodyStr, "echo preauth-pass | sudo -S") {
			sawSandboxEnv.Store(true)
		}
		if strings.Contains(bodyStr, "[STEP BUDGET CHECK (step 12/15):") {
			sawBudget15.Store(true)
		}
		if strings.Contains(r.URL.Path, "streamGenerateContent") {
			w.Header().Set("Content-Type", "text/event-stream")
			if sawBudget15.Load() {
				_, _ = w.Write(
					[]byte(
						"data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"Finished task.\"}]}}]}\n\n",
					),
				)
				return
			}
			n := int(stepCounter.Add(1))
			// Distinct coordinates per step so repeat/coord-loop/dedupe guards do not fire.
			x := 60 + ((n * 73) % 860)
			y := 80 + ((n * 97) % 820)
			_, _ = fmt.Fprintf(
				w,
				"data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"functionCall\":{\"name\":\"run_js\",\"args\":{\"code\":\"await click(%d, %d);\"}}}]}}]}\n\n",
				x,
				y,
			)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(bodyStr, "silent mid-turn supervisor") {
			_, _ = w.Write([]byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"OK"}]}}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"COMPLETE"}]}}]}`))
	}))
	defer geminiSrv.Close()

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

	// Build two distinct valid JPEGs so each post-click frame registers a visual change.
	frameA := makeValidJPEG(t)
	var bufB bytes.Buffer
	imgB := image.NewRGBA(image.Rect(0, 0, 160, 100))
	for y := 0; y < 100; y++ {
		for x := 0; x < 160; x++ {
			imgB.Set(x, y, color.RGBA{R: uint8((x * 7) % 255), G: uint8((y * 11) % 255), B: 180, A: 255})
		}
	}
	if err := jpeg.Encode(&bufB, imgB, &jpeg.Options{Quality: 70}); err != nil {
		t.Fatalf("jpeg.Encode frameB: %v", err)
	}
	frameB := bufB.Bytes()
	_, _ = hub.mailbox.Update(1, 160, 100, frameA)

	ts := httptest.NewServer(hub.Handler())
	t.Cleanup(ts.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// 1. Pre-auth hello WITHOUT osworld_bridge capability MUST drop sandbox_password
	// while still preserving max_steps.
	nonOSWorldWS := dialWithPreAuthHello(ctx, wsURL(ts.URL, "/host"), map[string]any{
		"type":             "hello",
		"host_id":          localID,
		"capabilities":     []string{"request_frame"},
		"sandbox_password": "must-be-dropped",
		"max_steps":        20,
	})
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, _, maxS := hub.hostTurnContext(nil); maxS == 20 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if isOSW, pwd, maxS := hub.hostTurnContext(nil); isOSW || pwd != "" || maxS != 20 {
		t.Fatalf(
			"non-osworld pre-auth hello: got hostTurnContext=(%v, %q, %d), want (false, \"\", 20)",
			isOSW,
			pwd,
			maxS,
		)
	}
	if hub.safety.AllowSudo() {
		t.Fatal("expected AllowSudo=false for non-osworld pre-auth host")
	}
	_ = nonOSWorldWS.CloseNow()

	// 2. Pre-auth hello WITH osworld_bridge capability MUST populate BOTH
	// sandboxPassword and maxSteps (with NO post-auth hello sent!) and pass
	// them into TurnOptions during Planner execution.
	hostWS := dialWithPreAuthHello(ctx, wsURL(ts.URL, "/host"), map[string]any{
		"type":             "hello",
		"host_id":          localID,
		"capabilities":     []string{"osworld_bridge", "request_frame"},
		"sandbox_password": "preauth-pass",
		"max_steps":        15,
	})
	defer func() { _ = hostWS.CloseNow() }()

	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if isOSW, pwd, maxS := hub.hostTurnContext(nil); isOSW && pwd == "preauth-pass" && maxS == 15 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if isOSW, pwd, maxS := hub.hostTurnContext(nil); !isOSW || pwd != "preauth-pass" || maxS != 15 {
		t.Fatalf(
			"osworld pre-auth hello: got hostTurnContext=(%v, %q, %d), want (true, %q, 15)",
			isOSW,
			pwd,
			maxS,
			"preauth-pass",
		)
	}
	if !hub.safety.AllowSudo() {
		t.Fatal("expected AllowSudo=true immediately from pre-auth osworld_bridge hello")
	}

	turnEndCh := make(chan map[string]any, 4)
	var frameSeq atomic.Int64
	frameSeq.Store(1)
	go func() {
		for {
			_, raw, err := hostWS.Read(ctx)
			if err != nil {
				return
			}
			var env map[string]any
			if json.Unmarshal(raw, &env) != nil {
				continue
			}
			switch env["type"] {
			case "action":
				if cmdMap, ok := env["command"].(map[string]any); ok {
					if id, _ := cmdMap["id"].(string); id != "" {
						ackRaw, _ := json.Marshal(map[string]any{
							"type":      "action_result",
							"action_id": id,
							"ok":        true,
						})
						_ = hostWS.Write(ctx, websocket.MessageText, ackRaw)
						n := frameSeq.Add(1)
						if n%2 == 0 {
							_, _ = hub.mailbox.Update(n, 160, 100, frameB)
						} else {
							_, _ = hub.mailbox.Update(n, 160, 100, frameA)
						}
					}
				}
			case "request_frame":
				n := frameSeq.Add(1)
				if n%2 == 0 {
					_, _ = hub.mailbox.Update(n, 160, 100, frameB)
				} else {
					_, _ = hub.mailbox.Update(n, 160, 100, frameA)
				}
			case "turn_end":
				select {
				case turnEndCh <- env:
				default:
				}
			}
		}
	}()

	utRaw, _ := json.Marshal(map[string]any{
		"type":   "user_text",
		"text":   "Update 20 slides",
		"source": "typed",
	})
	if err := hostWS.Write(ctx, websocket.MessageText, utRaw); err != nil {
		t.Fatalf("write user_text: %v", err)
	}

	select {
	case turnEnd := <-turnEndCh:
		if turnEnd["reason"] != "completed" {
			t.Fatalf("expected turn_end reason=\"completed\", got %+v", turnEnd)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("timed out waiting for turn_end after pre-auth hello")
	}

	if !sawSandboxEnv.Load() {
		t.Fatal("expected TurnOptions.SandboxPassword populated from pre-auth hello and injected as [SANDBOX ENV: ...]")
	}
	if !sawBudget15.Load() {
		t.Fatal(
			"expected TurnOptions.HostMaxSteps=15 populated from pre-auth hello and reflected in [STEP BUDGET CHECK (step 12/15):]",
		)
	}
}

func TestSendActionWaitDurationRunShell(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_700_000_000, 0)

	// Default click uses defaultSendActionTimeout (10s) and caps DeadlineMs at 30s.
	clickDef := sendActionWaitDuration(protocol.ActionCommand{Kind: protocol.ActionClick}, now)
	if clickDef != defaultSendActionTimeout {
		t.Fatalf("expected click default wait=%v, got %v", defaultSendActionTimeout, clickDef)
	}
	clickLong := sendActionWaitDuration(protocol.ActionCommand{
		Kind:       protocol.ActionClick,
		DeadlineMs: now.Add(60 * time.Second).UnixMilli(),
	}, now)
	if clickLong != 30*time.Second {
		t.Fatalf("expected click wait capped at 30s, got %v", clickLong)
	}

	// ActionRunShell defaults to 30s + 14s = 44s without DeadlineMs.
	shDef := sendActionWaitDuration(protocol.ActionCommand{Kind: protocol.ActionRunShell}, now)
	if shDef != 44*time.Second {
		t.Fatalf("expected run_shell default wait=44s, got %v", shDef)
	}
	// Small timeout_s=2 gets 2s + 14s = 16s (> defaultSendActionTimeout).
	shShort := sendActionWaitDuration(protocol.ActionCommand{
		Kind: protocol.ActionRunShell,
		Args: map[string]any{"timeout_s": 2},
	}, now)
	if shShort != 16*time.Second {
		t.Fatalf("expected run_shell timeout_s=2 wait=16s, got %v", shShort)
	}
	// timeout_s=240 (or 241+ clamped) gets 240s + 14s = 254s (<= 255s cap).
	for _, ts := range []any{240, 241, 5000.0} {
		shMax := sendActionWaitDuration(protocol.ActionCommand{
			Kind: protocol.ActionRunShell,
			Args: map[string]any{"timeout_s": ts},
		}, now)
		if shMax != 254*time.Second {
			t.Fatalf("expected run_shell timeout_s=%v wait=254s, got %v", ts, shMax)
		}
	}
	// The tool-set deadline for a 240s command (240+14s) is honored, not cut by the cap.
	shDeadline240 := sendActionWaitDuration(protocol.ActionCommand{
		Kind:       protocol.ActionRunShell,
		Args:       map[string]any{"timeout_s": 240},
		DeadlineMs: now.Add(254 * time.Second).UnixMilli(),
	}, now)
	if shDeadline240 != 254*time.Second+250*time.Millisecond {
		t.Fatalf("expected run_shell 240s deadline wait=254.25s, got %v", shDeadline240)
	}
	// Explicit DeadlineMs is respected up to the 255s cap.
	shDeadline := sendActionWaitDuration(protocol.ActionCommand{
		Kind:       protocol.ActionRunShell,
		Args:       map[string]any{"timeout_s": 60},
		DeadlineMs: now.Add(74 * time.Second).UnixMilli(),
	}, now)
	if shDeadline != 74*time.Second+250*time.Millisecond {
		t.Fatalf("expected run_shell deadline wait=74.25s, got %v", shDeadline)
	}
	shDeadlineCap := sendActionWaitDuration(protocol.ActionCommand{
		Kind:       protocol.ActionRunShell,
		Args:       map[string]any{"timeout_s": 90},
		DeadlineMs: now.Add(400 * time.Second).UnixMilli(),
	}, now)
	if shDeadlineCap != 255*time.Second {
		t.Fatalf("expected run_shell deadline capped at 255s, got %v", shDeadlineCap)
	}
	// ActionViewFile defaults to 40s wait budget and respects DeadlineMs up to 45s.
	vfDef := sendActionWaitDuration(protocol.ActionCommand{Kind: protocol.ActionViewFile}, now)
	if vfDef != 40*time.Second {
		t.Fatalf("expected view_file default wait=40s, got %v", vfDef)
	}
	vfDeadline := sendActionWaitDuration(protocol.ActionCommand{
		Kind:       protocol.ActionViewFile,
		DeadlineMs: now.Add(35 * time.Second).UnixMilli(),
	}, now)
	if vfDeadline != 35*time.Second+250*time.Millisecond {
		t.Fatalf("expected view_file deadline wait=35.25s, got %v", vfDeadline)
	}
	vfDeadlineCap := sendActionWaitDuration(protocol.ActionCommand{
		Kind:       protocol.ActionViewFile,
		DeadlineMs: now.Add(90 * time.Second).UnixMilli(),
	}, now)
	if vfDeadlineCap != 45*time.Second {
		t.Fatalf("expected view_file deadline capped at 45s, got %v", vfDeadlineCap)
	}
}

func TestHostWSRunShellCapabilityGatingAndActionAckRoundTrip(t *testing.T) {
	t.Parallel()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if _, err := st.UpdateSettings(map[string]any{
		"safety_mode":  protocol.SafetyModeMinimal,
		"safety_probe": false,
		"voice_output": false,
	}); err != nil {
		t.Fatalf("UpdateSettings: %v", err)
	}

	const (
		localID     = "run-shell-test-host"
		localSecret = "run-shell-test-secret"
	)
	hub, err := NewHub(HubConfig{
		Store:           st,
		LocalHostID:     localID,
		LocalHostSecret: localSecret,
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })

	var (
		sawRunShellDecl      atomic.Bool
		sawLifecycleDir      atomic.Bool
		sawShellOutputInNext atomic.Bool
		streamCalls          atomic.Int32
	)
	geminiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		bodyStr := string(body)
		if strings.Contains(bodyStr, "declare function runShell(") && !strings.Contains(bodyStr, `"name":"run_shell"`) {
			sawRunShellDecl.Store(true)
		}
		if strings.Contains(bodyStr, "[SHELL & DOCUMENT LIFECYCLE]") ||
			strings.Contains(bodyStr, `[SHELL \u0026 DOCUMENT LIFECYCLE]`) {
			sawLifecycleDir.Store(true)
		}
		if strings.Contains(bodyStr, "disk-ok-42") && strings.Contains(bodyStr, "warn-99") {
			sawShellOutputInNext.Store(true)
		}
		if strings.Contains(r.URL.Path, "streamGenerateContent") {
			w.Header().Set("Content-Type", "text/event-stream")
			if !strings.Contains(bodyStr, "disk-ok-42") && strings.Contains(bodyStr, "declare function runShell(") {
				streamCalls.Add(1)
				_, _ = w.Write(
					[]byte(
						"data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"functionCall\":{\"name\":\"run_js\",\"args\":{\"code\":\"return await runShell(\\\"echo disk-ok-42\\\", { timeout_s: 15 });\"}}}]}}]}\n\n",
					),
				)
				return
			}
			_, _ = w.Write(
				[]byte(
					"data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"Done verifying.\"}]}}]}\n\n",
				),
			)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"COMPLETE"}]}}]}`))
	}))
	defer geminiSrv.Close()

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
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	dialHost := func(caps []string) *websocket.Conn {
		conn, _, err := websocket.Dial(ctx, wsURL(ts.URL, "/host"), nil)
		if err != nil {
			t.Fatalf("dial /host: %v", err)
		}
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
			"capabilities": caps,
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
		_, _, err = conn.Read(ctx)
		if err != nil {
			t.Fatalf("read auth_ok: %v", err)
		}
		return conn
	}

	// 1. Host WITHOUT "run_shell" capability MUST NOT enable run_shell.
	plainWS := dialHost([]string{"request_frame"})
	deadline := time.Now().Add(2 * time.Second)
	for !hub.IsConnected() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if hub.hostSupportsRunShell(nil) {
		t.Fatal("expected hostSupportsRunShell=false when host does not advertise run_shell")
	}
	_ = plainWS.Close(websocket.StatusNormalClosure, "")

	// 2. Host WITH ["osworld_bridge", "run_shell"] gets EnableRunShell=true and round-trips action_ack fields.
	shellWS := dialHost([]string{"osworld_bridge", "run_shell"})
	defer func() { _ = shellWS.CloseNow() }()
	deadline = time.Now().Add(2 * time.Second)
	for !hub.hostSupportsRunShell(nil) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !hub.hostSupportsRunShell(nil) {
		t.Fatal("expected hostSupportsRunShell=true when host advertises run_shell")
	}

	// Direct SendAction round-trip verifies stdout/stderr/exit_code/timed_out parsing on action_ack.
	turnEndCh := make(chan map[string]any, 2)
	go func() {
		for {
			_, raw, err := shellWS.Read(ctx)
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
				ackPayload := map[string]any{
					"type":      "action_ack",
					"action_id": id,
					"ok":        true,
					"stdout":    "disk-ok-42\n",
					"stderr":    "warn-99\n",
					"exit_code": 7,
					"timed_out": true,
				}
				if kind == string(protocol.ActionViewFile) {
					ackPayload = map[string]any{
						"type":       "action_ack",
						"action_id":  id,
						"ok":         true,
						"image_b64":  "/9j/4AAQSkZJRgABAQ==",
						"image_mime": "image/jpeg",
					}
				}
				ackRaw, _ := json.Marshal(ackPayload)
				_ = shellWS.Write(ctx, websocket.MessageText, ackRaw)
			case "turn_end":
				select {
				case turnEndCh <- env:
				default:
				}
			}
		}
	}()

	ack, err := hub.SendAction(ctx, protocol.ActionCommand{
		ID:   "direct-sh-1",
		Kind: protocol.ActionRunShell,
		Args: map[string]any{"command": "echo hi", "timeout_s": 20},
	})
	if err != nil {
		t.Fatalf("SendAction(ActionRunShell): %v", err)
	}
	if !ack.OK || ack.Stdout != "disk-ok-42\n" || ack.Stderr != "warn-99\n" || ack.ExitCode != 7 || !ack.TimedOut {
		t.Fatalf("unexpected ActionRunShell ack round-trip: %+v", ack)
	}

	// Direct SendAction(ActionViewFile) verifies image_b64 / image_mime parsing on action_ack.
	vfAck, err := hub.SendAction(ctx, protocol.ActionCommand{
		ID:   "direct-vf-1",
		Kind: protocol.ActionViewFile,
		Args: map[string]any{"path": "/home/user/report.pdf", "page": 2},
	})
	if err != nil {
		t.Fatalf("SendAction(ActionViewFile): %v", err)
	}
	if !vfAck.OK || vfAck.ImageB64 != "/9j/4AAQSkZJRgABAQ==" || vfAck.ImageMime != "image/jpeg" {
		t.Fatalf("unexpected ActionViewFile ack round-trip: %+v", vfAck)
	}

	// Full user_text turn over /host: verifies run_shell tool declaration, lifecycle prompt,
	// and shell output returned to model.
	utRaw, _ := json.Marshal(map[string]any{
		"type":   "user_text",
		"text":   "Inspect the output file on disk",
		"source": "typed",
	})
	if err := shellWS.Write(ctx, websocket.MessageText, utRaw); err != nil {
		t.Fatalf("write user_text: %v", err)
	}
	select {
	case <-turnEndCh:
	case <-time.After(8 * time.Second):
		t.Fatal("timed out waiting for turn_end")
	}
	if !sawRunShellDecl.Load() {
		t.Fatal("expected run_shell FunctionDeclaration exposed when host advertises run_shell")
	}
	if !sawLifecycleDir.Load() {
		t.Fatal("expected [SHELL & DOCUMENT LIFECYCLE] directive injected when host advertises run_shell")
	}
	if !sawShellOutputInNext.Load() {
		t.Fatal("expected run_shell stdout/stderr fed back into next model step")
	}
}

func TestWave8AskUserTurnEndReason(t *testing.T) {
	t.Parallel()
	st, err := store.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if _, err := st.UpdateSettings(map[string]any{
		"voice_output": false,
	}); err != nil {
		t.Fatalf("UpdateSettings: %v", err)
	}

	const (
		localID     = "ask-user-test-host"
		localSecret = "ask-user-test-secret"
	)
	hub, err := NewHub(HubConfig{
		Store:           st,
		LocalHostID:     localID,
		LocalHostSecret: localSecret,
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })

	var sawAskUserDecl atomic.Bool
	geminiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), `"name":"run_js"`) {
			sawAskUserDecl.Store(true)
		}
		if strings.Contains(r.URL.Path, "streamGenerateContent") {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write(
				[]byte(
					"data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"functionCall\":{\"name\":\"ask_user\",\"args\":{\"question\":\"Please provide the missing funding proof PDF.\"}}}]} }]}\n\n",
				),
			)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"COMPLETE"}]}}]}`))
	}))
	defer geminiSrv.Close()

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
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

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
		"capabilities": []string{"osworld_bridge", "run_shell"},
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
	if _, _, err := conn.Read(ctx); err != nil {
		t.Fatalf("read auth_ok: %v", err)
	}

	turnEndCh := make(chan map[string]any, 2)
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
			if env["type"] == "turn_end" {
				select {
				case turnEndCh <- env:
				default:
				}
			}
		}
	}()

	utRaw, _ := json.Marshal(map[string]any{
		"type":   "user_text",
		"text":   "Submit visa application with funding proof",
		"source": "typed",
	})
	if err := conn.Write(ctx, websocket.MessageText, utRaw); err != nil {
		t.Fatalf("write user_text: %v", err)
	}

	select {
	case env := <-turnEndCh:
		if env["reason"] != "ask_user" {
			t.Fatalf("turn_end reason = %v, want ask_user (env=%+v)", env["reason"], env)
		}
		if askVal, _ := env["ask_user"].(bool); !askVal {
			t.Fatalf("turn_end ask_user = %v, want true (env=%+v)", env["ask_user"], env)
		}
		if env["text"] != "Please provide the missing funding proof PDF." {
			t.Fatalf("turn_end text = %v, want question (env=%+v)", env["text"], env)
		}
		if compVal, _ := env["completed_normally"].(bool); !compVal {
			t.Fatalf("turn_end completed_normally = %v, want true (env=%+v)", env["completed_normally"], env)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("timed out waiting for turn_end(reason=ask_user)")
	}
	if !sawAskUserDecl.Load() {
		t.Fatal("expected ask_user FunctionDeclaration exposed when host advertises run_shell")
	}
}

func TestHostAuthedWSReadLimitAllowsLargeMediaAck(t *testing.T) {
	t.Parallel()
	if maxHostAuthedWSReadBytes < 24*1024*1024 {
		t.Fatalf("maxHostAuthedWSReadBytes = %d, want >= %d", maxHostAuthedWSReadBytes, 24*1024*1024)
	}
	if maxHostWSReadBytes != 512*1024 {
		t.Fatalf(
			"maxHostWSReadBytes = %d, want %d (unauthenticated limit must stay unchanged)",
			maxHostWSReadBytes,
			512*1024,
		)
	}
	if maxObserverWSReadBytes != 64*1024 {
		t.Fatalf("maxObserverWSReadBytes = %d, want %d", maxObserverWSReadBytes, 64*1024)
	}

	hub, ts, st, _ := newTestServer(t)
	if _, err := st.SavePairedHost("h-large-ack", "large-ack-host", "linux", "secret-large-ack"); err != nil {
		t.Fatalf("SavePairedHost: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	conn, err := dialAndAuth(t, ctx, wsURL(ts.URL, "/host"), "h-large-ack", "secret-large-ack")
	if err != nil {
		t.Fatalf("dialAndAuth /host: %v", err)
	}
	defer func() { _ = conn.CloseNow() }()

	ackCh := make(chan actions.ActionAck, 1)
	hub.mu.Lock()
	hub.actionWaiters["big-media-ack"] = ackCh
	hub.mu.Unlock()

	const payloadSize = 7 * 1024 * 1024 // > old 6MB limit, well within 24MB limit
	ackRaw, err := json.Marshal(map[string]any{
		"type":      "action_ack",
		"action_id": "big-media-ack",
		"ok":        true,
		"clip_b64":  strings.Repeat("A", payloadSize),
	})
	if err != nil {
		t.Fatalf("marshal large action_ack: %v", err)
	}
	if err := conn.Write(ctx, websocket.MessageText, ackRaw); err != nil {
		t.Fatalf("write >6MB action_ack: %v", err)
	}

	select {
	case ack := <-ackCh:
		if !ack.OK {
			t.Fatalf("expected ack.OK=true, got %+v", ack)
		}
		if len(ack.ClipB64) != payloadSize {
			t.Fatalf("len(ack.ClipB64) = %d, want %d", len(ack.ClipB64), payloadSize)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for >6MB authenticated action_ack delivery")
	}

	hub.mu.Lock()
	stillConnected := hub.host != nil && hub.host.hostID == "h-large-ack"
	hub.mu.Unlock()
	if !stillConnected {
		t.Fatal("expected authenticated /host connection to remain connected after >6MB message")
	}
}

func TestEnsureFreshFrameReusesInflightPreRouteRequest(t *testing.T) {
	t.Parallel()
	if staleFrameRefreshThreshold != 200*time.Millisecond {
		t.Fatalf("staleFrameRefreshThreshold = %v, want 200ms", staleFrameRefreshThreshold)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "preroute_frame.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	var clockMu sync.Mutex
	now := time.Now()
	hub, err := NewHub(HubConfig{
		Store: st,
		Clock: func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return now
		},
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer func() { _ = hub.Close() }()

	// Calling requestFramePreRouteAsync when no host is connected must NOT record preRouteFrameSentAt.
	hub.requestFramePreRouteAsync()
	hub.preRouteFrameMu.Lock()
	if !hub.preRouteFrameSentAt.IsZero() {
		hub.preRouteFrameMu.Unlock()
		t.Fatal("expected requestFramePreRouteAsync with h.host==nil not to stamp preRouteFrameSentAt")
	}
	hub.preRouteFrameMu.Unlock()

	ts := httptest.NewServer(hub.Handler())
	defer ts.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if _, err := st.SavePairedHost("h-preroute", "Mac", "darwin", "secret-preroute"); err != nil {
		t.Fatalf("SavePairedHost: %v", err)
	}
	hostWS, err := dialAndAuth(t, ctx, wsURL(ts.URL, "/host"), "h-preroute", "secret-preroute")
	if err != nil {
		t.Fatalf("dial /host: %v", err)
	}
	defer func() { _ = hostWS.CloseNow() }()

	var reqCount atomic.Int32
	reqFrameCh := make(chan struct{}, 8)
	go func() {
		for {
			_, raw, err := hostWS.Read(ctx)
			if err != nil {
				return
			}
			var env map[string]any
			if json.Unmarshal(raw, &env) != nil {
				continue
			}
			if env["type"] == "request_frame" {
				reqCount.Add(1)
				select {
				case reqFrameCh <- struct{}{}:
				default:
				}
			}
		}
	}()

	jpegBytes := makeValidJPEG(t)
	// Build a second JPEG with distinct pixels so mailbox.Update advances ContentTS.
	img2 := image.NewRGBA(image.Rect(0, 0, 128, 128))
	for y := 0; y < 128; y++ {
		for x := 0; x < 128; x++ {
			img2.SetRGBA(x, y, color.RGBA{R: uint8(255 - x*2), G: uint8(255 - y*2), B: 40, A: 255})
		}
	}
	var buf2 bytes.Buffer
	if err := jpeg.Encode(&buf2, img2, &jpeg.Options{Quality: 80}); err != nil {
		t.Fatalf("encode jpeg2: %v", err)
	}
	jpegBytesChanged := buf2.Bytes()

	if _, err := hub.mailbox.Update(1, 128, 128, jpegBytes); err != nil {
		t.Fatalf("mailbox.Update(1): %v", err)
	}
	// Stale AX controls captured BEFORE preSentAt.
	hub.handleAXControlsSnapshot(map[string]any{
		"controls": []any{
			map[string]any{
				"ref":   float64(1),
				"label": "StaleSubmit",
				"role":  "button",
				"x":     float64(500),
				"y":     float64(500),
			},
		},
	})

	// Advance clock by 250ms (> 200ms threshold) and fire pre-route RequestFrame.
	clockMu.Lock()
	now = time.Now().Add(250 * time.Millisecond)
	clockMu.Unlock()

	hub.requestFramePreRouteAsync()
	select {
	case <-reqFrameCh:
	case <-time.After(1 * time.Second):
		t.Fatal("expected requestFramePreRouteAsync to send request_frame")
	}

	// Simulate DecisionsRouter finishing 80ms later while FrameID 2 is still in flight.
	clockMu.Lock()
	now = now.Add(80 * time.Millisecond)
	clockMu.Unlock()

	doneCh := make(chan struct{})
	go func() {
		defer close(doneCh)
		hub.ensureFreshFrameForTurn(ctx)
	}()

	// Frame 2 arrives 20ms later with DIFFERENT pixel bytes (WITHOUT a fresh ax_controls_snapshot).
	time.Sleep(20 * time.Millisecond)
	if _, err := hub.mailbox.Update(2, 128, 128, jpegBytesChanged); err != nil {
		t.Fatalf("mailbox.Update(2): %v", err)
	}
	select {
	case <-doneCh:
	case <-time.After(1 * time.Second):
		t.Fatal("expected ensureFreshFrameForTurn to wake on in-flight pre-route frame")
	}
	if got := reqCount.Load(); got != 1 {
		t.Fatalf("expected exactly 1 request_frame (reused pre-route request), got %d", got)
	}
	// Case A: Stale controls captured before preSentAt MUST be cleared when pixels genuinely changed!
	if _, ok := hub.LookupAXControlByLabel("StaleSubmit"); ok {
		t.Fatal("expected stale pre-preSentAt AX controls to be cleared when pixels changed on pre-route frame")
	}

	// Case B: Back-to-back turn after FrameID 2 arrived (baseID 2 > preBaseID 1) must NOT be throttled,
	// AND fresh controls captured AT OR AFTER the new preSentAt MUST be preserved!
	clockMu.Lock()
	now = time.Now().Add(500 * time.Millisecond)
	clockMu.Unlock()
	hub.requestFramePreRouteAsync()
	select {
	case <-reqFrameCh:
	case <-time.After(1 * time.Second):
		t.Fatal("expected second pre-route request after newer FrameID not to be throttled")
	}

	// Fresh AX snapshot arrives AFTER preSentAt!
	clockMu.Lock()
	now = now.Add(30 * time.Millisecond)
	clockMu.Unlock()
	hub.handleAXControlsSnapshot(map[string]any{
		"controls": []any{
			map[string]any{
				"ref":   float64(1),
				"label": "FreshSubmit",
				"role":  "button",
				"x":     float64(600),
				"y":     float64(600),
			},
		},
	})

	doneCh2 := make(chan struct{})
	go func() {
		defer close(doneCh2)
		hub.ensureFreshFrameForTurn(ctx)
	}()
	time.Sleep(20 * time.Millisecond)
	if _, err := hub.mailbox.Update(3, 128, 128, jpegBytes); err != nil {
		t.Fatalf("mailbox.Update(3): %v", err)
	}
	select {
	case <-doneCh2:
	case <-time.After(1 * time.Second):
		t.Fatal("expected second ensureFreshFrameForTurn to wake on FrameID 3")
	}
	if got := reqCount.Load(); got != 2 {
		t.Fatalf("expected exactly 2 request_frame calls total, got %d", got)
	}
	if _, ok := hub.LookupAXControlByLabel("FreshSubmit"); !ok {
		t.Fatal("expected fresh post-preSentAt AX controls to be preserved when reusing pre-route frame")
	}

	// Case C (S1-3): Byte-identical frame refresh (ContentTS unchanged) MUST preserve AX controls
	// on a static screen since hosts do not resend unchanged AX snapshots.
	clockMu.Lock()
	now = time.Now().Add(1200 * time.Millisecond)
	clockMu.Unlock()
	doneCh3 := make(chan struct{})
	go func() {
		defer close(doneCh3)
		hub.ensureFreshFrameForTurn(ctx)
	}()
	select {
	case <-reqFrameCh:
	case <-time.After(1 * time.Second):
		t.Fatal("expected third request_frame for stale frame")
	}
	if _, err := hub.mailbox.Update(4, 128, 128, jpegBytes); err != nil {
		t.Fatalf("mailbox.Update(4): %v", err)
	}
	select {
	case <-doneCh3:
	case <-time.After(1 * time.Second):
		t.Fatal("expected third ensureFreshFrameForTurn to wake on byte-identical FrameID 4")
	}
	if _, ok := hub.LookupAXControlByLabel("FreshSubmit"); !ok {
		t.Fatal("expected AX controls to be preserved when refreshed frame is byte-identical (ContentTS unchanged)")
	}
}

type blockingAudioLiveSession struct {
	blockCh    chan struct{}
	firstAudio chan struct{}
	once       sync.Once
	recvMu     sync.Mutex
	received   []int16
}

func (b *blockingAudioLiveSession) Send(req agent.LiveRequest) error {
	if blob, ok := req.RealtimeInput.(*genai.Blob); ok && blob != nil && strings.HasPrefix(blob.MIMEType, "audio/pcm") {
		b.once.Do(func() { close(b.firstAudio) })
		<-b.blockCh
		if len(blob.Data) >= 2 {
			amp := int16(uint16(blob.Data[0]) | uint16(blob.Data[1])<<8)
			b.recvMu.Lock()
			b.received = append(b.received, amp)
			b.recvMu.Unlock()
		}
	}
	return nil
}

func (b *blockingAudioLiveSession) Close() error {
	select {
	case <-b.blockCh:
	default:
		close(b.blockCh)
	}
	return nil
}

func TestHostAudioUplinkDecoupledFromReadLoop(t *testing.T) {
	t.Parallel()
	st, err := store.Open(filepath.Join(t.TempDir(), "audio_uplink.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	blocker := &blockingAudioLiveSession{
		blockCh:    make(chan struct{}),
		firstAudio: make(chan struct{}),
	}

	hub, err := NewHub(HubConfig{
		Store: st,
		SessionFactory: func(ctx context.Context, cfg live.Config) (*live.Session, error) {
			cfg.LiveStarter = func(lctx context.Context, _ agent.Agent, _ agent.LiveRunConfig) (agent.LiveSession, iter.Seq2[*session.Event, error], error) {
				seq := func(yield func(*session.Event, error) bool) {
					<-lctx.Done()
				}
				return blocker, seq, nil
			}
			cfg.FrameInterval = time.Hour
			cfg.TimerTick = time.Hour
			return live.Start(ctx, cfg)
		},
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer func() { _ = hub.Close() }()

	ts := httptest.NewServer(hub.Handler())
	defer ts.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if _, err := st.SavePairedHost("h-uplink", "Mac", "darwin", "secret-uplink"); err != nil {
		t.Fatalf("SavePairedHost: %v", err)
	}
	hostWS, err := dialAndAuth(t, ctx, wsURL(ts.URL, "/host"), "h-uplink", "secret-uplink")
	if err != nil {
		t.Fatalf("dial /host: %v", err)
	}
	defer func() { _ = hostWS.CloseNow() }()

	if err := hub.StartSession(ctx, false); err != nil {
		t.Fatalf("StartSession: %v", err)
	}

	// Stream 50 audio frames (> queue cap 32) while SendAudioPCM is completely blocked.
	for i := 0; i < 50; i++ {
		chunk := makePCMChunk(640, int16(1000+i))
		frame := append([]byte{protocol.FrameAudioPCM}, chunk...)
		if err := hostWS.Write(ctx, websocket.MessageBinary, frame); err != nil {
			t.Fatalf("write audio frame %d: %v", i, err)
		}
	}

	// Confirm worker is actually blocked on the first audio frame.
	select {
	case <-blocker.firstAudio:
	case <-time.After(2 * time.Second):
		t.Fatal("expected audio uplink worker to receive first audio frame")
	}

	// Immediately send a control JSON frame (action_ack) over the SAME /host WS:
	// it MUST be delivered promptly while audio uplink is stalled!
	ackCh := make(chan actions.ActionAck, 1)
	hub.mu.Lock()
	hub.actionWaiters["ctrl-while-audio-stalled"] = ackCh
	hub.mu.Unlock()

	ackRaw, _ := json.Marshal(map[string]any{
		"type":      "action_ack",
		"action_id": "ctrl-while-audio-stalled",
		"ok":        true,
	})
	if err := hostWS.Write(ctx, websocket.MessageText, ackRaw); err != nil {
		t.Fatalf("write control ack: %v", err)
	}
	select {
	case ack := <-ackCh:
		if !ack.OK {
			t.Fatalf("expected ack.OK=true, got %+v", ack)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("/host control message was stalled by blocked SendAudioPCM!")
	}

	// Unblock audio uplink and confirm remaining queued frames drain in FIFO order
	// with drop-oldest having bounded the queue to <= 33 (1 in-flight + 32 buffered).
	close(blocker.blockCh)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		blocker.recvMu.Lock()
		n := len(blocker.received)
		blocker.recvMu.Unlock()
		if n > 0 && len(hub.audioUplinkCh) == 0 {
			time.Sleep(25 * time.Millisecond)
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	blocker.recvMu.Lock()
	got := append([]int16(nil), blocker.received...)
	blocker.recvMu.Unlock()
	if len(got) == 0 || len(got) > audioUplinkQueueCap+1 {
		t.Fatalf("expected 1..%d delivered audio frames after drop-oldest, got %d", audioUplinkQueueCap+1, len(got))
	}
	for i := 1; i < len(got); i++ {
		if got[i] <= got[i-1] {
			t.Fatalf("expected strictly increasing FIFO audio frames, got %v", got)
		}
	}
}

type orderedMuteAudioLiveSession struct {
	mu       sync.Mutex
	events   []string
	pcmDelay time.Duration
}

func (o *orderedMuteAudioLiveSession) Send(req agent.LiveRequest) error {
	if blob, ok := req.RealtimeInput.(*genai.Blob); ok && blob != nil && strings.HasPrefix(blob.MIMEType, "audio/pcm") {
		if o.pcmDelay > 0 {
			time.Sleep(o.pcmDelay)
		}
		var amp int16
		if len(blob.Data) >= 2 {
			amp = int16(uint16(blob.Data[0]) | uint16(blob.Data[1])<<8)
		}
		o.mu.Lock()
		o.events = append(o.events, fmt.Sprintf("pcm:%d", amp))
		o.mu.Unlock()
		return nil
	}
	if req.RealtimeInput != nil {
		typeName := fmt.Sprintf("%T", req.RealtimeInput)
		if strings.Contains(typeName, "audioStreamEnd") {
			o.mu.Lock()
			o.events = append(o.events, "audio_stream_end")
			o.mu.Unlock()
		}
	}
	return nil
}

func (o *orderedMuteAudioLiveSession) Close() error { return nil }

func TestHostAudioUplinkMuteFlushBarrierOrdering(t *testing.T) {
	t.Parallel()
	st, err := store.Open(filepath.Join(t.TempDir(), "audio_mute_barrier.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	rec := &orderedMuteAudioLiveSession{pcmDelay: 5 * time.Millisecond}
	hub, err := NewHub(HubConfig{
		Store: st,
		SessionFactory: func(ctx context.Context, cfg live.Config) (*live.Session, error) {
			cfg.LiveStarter = func(lctx context.Context, _ agent.Agent, _ agent.LiveRunConfig) (agent.LiveSession, iter.Seq2[*session.Event, error], error) {
				seq := func(yield func(*session.Event, error) bool) {
					<-lctx.Done()
				}
				return rec, seq, nil
			}
			cfg.FrameInterval = time.Hour
			cfg.TimerTick = time.Hour
			return live.Start(ctx, cfg)
		},
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer func() { _ = hub.Close() }()

	ts := httptest.NewServer(hub.Handler())
	defer ts.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if _, err := st.SavePairedHost("h-mute-bar", "Mac", "darwin", "secret-mute-bar"); err != nil {
		t.Fatalf("SavePairedHost: %v", err)
	}
	hostWS, err := dialAndAuth(t, ctx, wsURL(ts.URL, "/host"), "h-mute-bar", "secret-mute-bar")
	if err != nil {
		t.Fatalf("dial /host: %v", err)
	}
	defer func() { _ = hostWS.CloseNow() }()

	if err := hub.StartSession(ctx, false); err != nil {
		t.Fatalf("StartSession: %v", err)
	}

	// Send 5 trailing PCM chunks followed immediately by mic_toggle(muted=true).
	for i := 1; i <= 5; i++ {
		chunk := makePCMChunk(640, int16(100*i))
		frame := append([]byte{protocol.FrameAudioPCM}, chunk...)
		if err := hostWS.Write(ctx, websocket.MessageBinary, frame); err != nil {
			t.Fatalf("write pcm %d: %v", i, err)
		}
	}
	muteMsg, _ := json.Marshal(map[string]any{"type": "mic_toggle", "muted": true})
	if err := hostWS.Write(ctx, websocket.MessageText, muteMsg); err != nil {
		t.Fatalf("write mic_toggle: %v", err)
	}

	// Wait until AudioStreamEnd is observed.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		rec.mu.Lock()
		n := len(rec.events)
		last := ""
		if n > 0 {
			last = rec.events[n-1]
		}
		rec.mu.Unlock()
		if last == "audio_stream_end" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	rec.mu.Lock()
	events := append([]string(nil), rec.events...)
	rec.mu.Unlock()
	want := []string{"pcm:100", "pcm:200", "pcm:300", "pcm:400", "pcm:500", "audio_stream_end"}
	if len(events) != len(want) {
		t.Fatalf("expected ordered flush before mute %v, got %v", want, events)
	}
	for i := range want {
		if events[i] != want[i] {
			t.Fatalf("event[%d] = %q, want %q (all=%v)", i, events[i], want[i], events)
		}
	}
}

func TestActionResultPostDiffHashHexAndNumeric(t *testing.T) {
	t.Parallel()
	st, err := store.Open(filepath.Join(t.TempDir(), "post_diff_hash.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	hub, err := NewHub(HubConfig{Store: st})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer func() { _ = hub.Close() }()

	ts := httptest.NewServer(hub.Handler())
	defer ts.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if _, err := st.SavePairedHost("h-hash", "Linux", "linux", "secret-hash"); err != nil {
		t.Fatalf("SavePairedHost: %v", err)
	}
	hostWS, err := dialAndAuth(t, ctx, wsURL(ts.URL, "/host"), "h-hash", "secret-hash")
	if err != nil {
		t.Fatalf("dial /host: %v", err)
	}
	defer func() { _ = hostWS.CloseNow() }()

	// 1. 16-char hex string preserves full 64-bit precision (beyond 53-bit float64).
	hexCh := make(chan actions.ActionAck, 1)
	hub.mu.Lock()
	hub.actionWaiters["act-hex"] = hexCh
	hub.mu.Unlock()
	rawHex, _ := json.Marshal(map[string]any{
		"type":           "action_result",
		"action_id":      "act-hex",
		"ok":             true,
		"post_diff_hash": "fedcba9876543211",
	})
	if err := hostWS.Write(ctx, websocket.MessageText, rawHex); err != nil {
		t.Fatalf("write hex action_result: %v", err)
	}
	select {
	case ack := <-hexCh:
		const want uint64 = 0xfedcba9876543211
		if ack.PostDiffHash != want {
			t.Fatalf("hex post_diff_hash = 0x%x, want 0x%x", ack.PostDiffHash, want)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("timed out waiting for hex action_result")
	}

	// 2. Legacy numeric float64 continues to parse cleanly.
	numCh := make(chan actions.ActionAck, 1)
	hub.mu.Lock()
	hub.actionWaiters["act-num"] = numCh
	hub.mu.Unlock()
	rawNum, _ := json.Marshal(map[string]any{
		"type":           "action_result",
		"action_id":      "act-num",
		"ok":             true,
		"post_diff_hash": float64(424242),
	})
	if err := hostWS.Write(ctx, websocket.MessageText, rawNum); err != nil {
		t.Fatalf("write num action_result: %v", err)
	}
	select {
	case ack := <-numCh:
		if ack.PostDiffHash != 424242 {
			t.Fatalf("numeric post_diff_hash = %d, want 424242", ack.PostDiffHash)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("timed out waiting for numeric action_result")
	}
}

func TestSettingsAndStatusReportBackendInfo(t *testing.T) {
	t.Setenv("ADK_COMPUTER_USE_BACKEND", "")
	t.Setenv("ADK_COMPUTER_USE_PROJECT", "")
	t.Setenv("ADK_COMPUTER_USE_LOCATION", "")
	t.Setenv("ADK_COMPUTER_USE_PLANNER_LOCATION", "")
	t.Setenv("GOOGLE_GENAI_USE_VERTEXAI", "")
	t.Setenv("GOOGLE_CLOUD_PROJECT", "")
	t.Setenv("GOOGLE_GEMINI_BASE_URL", "")
	t.Setenv("GOOGLE_API_KEY", "")
	const secretKey = "AIzaTestSecretNeverExpose12345" //gitleaks:allow
	t.Setenv("GEMINI_API_KEY", secretKey)

	_, ts, _, _ := newTestServer(t)

	// 1. GET /api/settings reports AI Studio without leaking the key.
	resp, err := http.Get(ts.URL + "/api/settings")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/settings failed: err=%v resp=%v", err, resp)
	}
	rawSettings, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if strings.Contains(string(rawSettings), secretKey) {
		t.Fatal("GET /api/settings leaked GEMINI_API_KEY")
	}
	var got struct {
		protocol.Settings
		BackendInfo protocol.BackendInfo `json:"backend_info"`
	}
	if err := json.Unmarshal(rawSettings, &got); err != nil {
		t.Fatalf("unmarshal GET /api/settings: %v", err)
	}
	if got.BackendInfo.Backend != "aistudio" || !got.BackendInfo.Configured {
		t.Fatalf("GET /api/settings backend_info = %+v, want aistudio configured", got.BackendInfo)
	}

	// 2. GET /api/status reports backend="aistudio" without leaking secrets.
	stResp, err := http.Get(ts.URL + "/api/status")
	if err != nil || stResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/status failed: err=%v resp=%v", err, stResp)
	}
	rawStatus, _ := io.ReadAll(stResp.Body)
	_ = stResp.Body.Close()
	if strings.Contains(string(rawStatus), secretKey) {
		t.Fatal("GET /api/status leaked GEMINI_API_KEY")
	}
	var statusMap map[string]any
	if err := json.Unmarshal(rawStatus, &statusMap); err != nil {
		t.Fatalf("unmarshal GET /api/status: %v", err)
	}
	if statusMap["backend"] != "aistudio" {
		t.Fatalf("GET /api/status backend = %v, want aistudio", statusMap["backend"])
	}

	// 3. PATCH /api/settings setting project switches backend_info to Vertex AI.
	patchReq, _ := http.NewRequest(
		http.MethodPatch,
		ts.URL+"/api/settings",
		strings.NewReader(`{"project":"test-vertex-proj"}`),
	)
	patchReq.Header.Set("Content-Type", "application/json")
	patchResp, err := http.DefaultClient.Do(patchReq)
	if err != nil || patchResp.StatusCode != http.StatusOK {
		t.Fatalf("PATCH /api/settings failed: err=%v resp=%v", err, patchResp)
	}
	var patched struct {
		protocol.Settings
		BackendInfo protocol.BackendInfo `json:"backend_info"`
	}
	if err := json.NewDecoder(patchResp.Body).Decode(&patched); err != nil {
		_ = patchResp.Body.Close()
		t.Fatalf("decode PATCH /api/settings: %v", err)
	}
	_ = patchResp.Body.Close()
	if patched.BackendInfo.Backend != "vertex" || !patched.BackendInfo.Configured ||
		patched.BackendInfo.Project != "test-vertex-proj" ||
		patched.BackendInfo.LiveLocation != "us" ||
		patched.BackendInfo.PlannerLocation != "global" {
		t.Fatalf("PATCH /api/settings backend_info = %+v, want vertex test-vertex-proj us/global", patched.BackendInfo)
	}

	// GET /api/status now reports backend="vertex" (and still does not expose project ID).
	stResp2, err := http.Get(ts.URL + "/api/status")
	if err != nil || stResp2.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/status (vertex) failed: err=%v resp=%v", err, stResp2)
	}
	rawStatus2, _ := io.ReadAll(stResp2.Body)
	_ = stResp2.Body.Close()
	if strings.Contains(string(rawStatus2), "test-vertex-proj") {
		t.Fatal("GET /api/status exposed GCP project ID on unauthenticated endpoint")
	}
	var statusMap2 map[string]any
	if err := json.Unmarshal(rawStatus2, &statusMap2); err != nil {
		t.Fatalf("unmarshal GET /api/status (vertex): %v", err)
	}
	if statusMap2["backend"] != "vertex" {
		t.Fatalf("GET /api/status backend = %v, want vertex", statusMap2["backend"])
	}

	// 4. Clearing project switches back to AI Studio.
	clearReq, _ := http.NewRequest(http.MethodPatch, ts.URL+"/api/settings", strings.NewReader(`{"project":""}`))
	clearReq.Header.Set("Content-Type", "application/json")
	clearResp, err := http.DefaultClient.Do(clearReq)
	if err != nil || clearResp.StatusCode != http.StatusOK {
		t.Fatalf("PATCH /api/settings clear project failed: err=%v resp=%v", err, clearResp)
	}
	var cleared struct {
		protocol.Settings
		BackendInfo protocol.BackendInfo `json:"backend_info"`
	}
	if err := json.NewDecoder(clearResp.Body).Decode(&cleared); err != nil {
		_ = clearResp.Body.Close()
		t.Fatalf("decode cleared PATCH /api/settings: %v", err)
	}
	_ = clearResp.Body.Close()
	if cleared.BackendInfo.Backend != "aistudio" || !cleared.BackendInfo.Configured {
		t.Fatalf("cleared backend_info = %+v, want aistudio configured", cleared.BackendInfo)
	}
}

func TestShortcutCanvasIsolatedFromPlannerAndCloseGuard(t *testing.T) {
	t.Parallel()
	st, err := store.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	hub, err := NewHub(HubConfig{
		Store:  st,
		Safety: safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}

	sc := hub.getShortcutCanvas()
	if sc == nil {
		t.Fatal("expected dedicated shortcut Canvas")
	}
	if sc == hub.planner.JSCanvas() {
		t.Fatal(
			"H6: shortcut Canvas must be separate from Planner Canvas so Planner.Cancel and watcher stages never interfere",
		)
	}

	// Closing Hub must prevent late fastpath goroutines from spawning a new Canvas.
	if err := hub.Close(); err != nil {
		t.Fatalf("hub.Close: %v", err)
	}
	if got := hub.getShortcutCanvas(); got != nil {
		t.Fatalf("expected nil shortcut Canvas after Hub.Close(), got %p", got)
	}
}

func TestBackendSwitchAndAPIKeyEndpointsHotReload(t *testing.T) {
	t.Setenv("ADK_COMPUTER_USE_BACKEND", "")
	t.Setenv("ADK_COMPUTER_USE_PROJECT", "")
	t.Setenv("ADK_COMPUTER_USE_LOCATION", "")
	t.Setenv("ADK_COMPUTER_USE_PLANNER_LOCATION", "")
	t.Setenv("GOOGLE_GENAI_USE_VERTEXAI", "")
	t.Setenv("GOOGLE_CLOUD_PROJECT", "")
	t.Setenv("GOOGLE_GEMINI_BASE_URL", "")
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_API_KEY", "")
	live.SetSavedAPIKey("")
	t.Cleanup(func() { live.SetSavedAPIKey("") })

	dir := t.TempDir()
	keyPath := filepath.Join(dir, "api_key")
	st, err := store.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	const adminTok = "test-admin-secret-token"
	hub, err := NewHub(HubConfig{
		Store:          st,
		AdminToken:     adminTok,
		APIKeyFilePath: keyPath,
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })
	ts := httptest.NewServer(hub.Handler())
	t.Cleanup(ts.Close)

	// Unauthenticated PUT /api/settings/api-key must be rejected.
	unauthReq, _ := http.NewRequest(
		http.MethodPut,
		ts.URL+"/api/settings/api-key",
		strings.NewReader(`{"api_key":"AIzaUnauthKey"}`),
	)
	unauthReq.Header.Set("Content-Type", "application/json")
	unauthResp, err := http.DefaultClient.Do(unauthReq)
	if err != nil {
		t.Fatalf("unauth PUT api-key: %v", err)
	}
	_ = unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth PUT api-key status = %d, want 401", unauthResp.StatusCode)
	}

	doAuthJSON := func(method, path, body string) (int, []byte) {
		t.Helper()
		req, _ := http.NewRequest(method, ts.URL+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(adminTokenHeaderName, adminTok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		defer func() { _ = resp.Body.Close() }()
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, raw
	}

	// 1. Save AI Studio key via PUT /api/settings/api-key: persists 0600 file, hot-reloads client, never echoes key.
	const savedKey = "AIzaSavedHotReloadKey98765" //gitleaks:allow
	status, raw := doAuthJSON(http.MethodPut, "/api/settings/api-key", `{"api_key":"`+savedKey+`"}`)
	if status != http.StatusOK {
		t.Fatalf("PUT api-key status = %d body=%s", status, string(raw))
	}
	if strings.Contains(string(raw), savedKey) {
		t.Fatal("PUT /api/settings/api-key leaked the API key in response")
	}
	var resp1 struct {
		protocol.Settings
		BackendInfo protocol.BackendInfo `json:"backend_info"`
	}
	if err := json.Unmarshal(raw, &resp1); err != nil {
		t.Fatalf("unmarshal PUT api-key: %v", err)
	}
	if resp1.BackendInfo.Backend != "aistudio" || !resp1.BackendInfo.Configured ||
		!resp1.BackendInfo.HasAPIKey || resp1.BackendInfo.APIKeySource != "file" {
		t.Fatalf("after PUT api-key backend_info = %+v", resp1.BackendInfo)
	}
	if gotFile, err := store.ReadAPIKeyFile(keyPath); err != nil || gotFile != savedKey {
		t.Fatalf("ReadAPIKeyFile = (%q, %v), want %q", gotFile, err, savedKey)
	}
	if !hub.decisionsClient.Enabled() || hub.decisionsClient.Endpoint() != decisions.DefaultEndpoint {
		t.Fatalf("decisionsClient not hot-reloaded to AI Studio: enabled=%v endpoint=%q",
			hub.decisionsClient.Enabled(), hub.decisionsClient.Endpoint())
	}

	// 2. Switch explicitly to Vertex AI + project without losing the saved AI Studio key.
	status, raw = doAuthJSON(http.MethodPatch, "/api/settings", `{"backend":"vertex","project":"hot-vertex-proj","location":"eu"}`)
	if status != http.StatusOK {
		t.Fatalf("PATCH backend=vertex status = %d body=%s", status, string(raw))
	}
	var resp2 struct {
		protocol.Settings
		BackendInfo protocol.BackendInfo `json:"backend_info"`
	}
	if err := json.Unmarshal(raw, &resp2); err != nil {
		t.Fatalf("unmarshal PATCH vertex: %v", err)
	}
	if resp2.Settings.Backend != protocol.BackendVertex ||
		resp2.BackendInfo.Backend != "vertex" || !resp2.BackendInfo.Configured ||
		resp2.BackendInfo.Project != "hot-vertex-proj" ||
		resp2.BackendInfo.LiveLocation != "eu" || resp2.BackendInfo.PlannerLocation != "global" ||
		!resp2.BackendInfo.HasAPIKey || resp2.BackendInfo.APIKeySource != "file" {
		t.Fatalf("after PATCH vertex = settings.Backend=%q info=%+v", resp2.Settings.Backend, resp2.BackendInfo)
	}
	wantVertexEP := decisions.VertexEndpoint("hot-vertex-proj", "global")
	if hub.decisionsClient.Endpoint() != wantVertexEP {
		t.Fatalf("decisionsClient endpoint = %q, want %q", hub.decisionsClient.Endpoint(), wantVertexEP)
	}

	// 3. Switch back to AI Studio in one click; project stays saved and AI Studio key is still active.
	status, raw = doAuthJSON(http.MethodPatch, "/api/settings", `{"backend":"aistudio"}`)
	if status != http.StatusOK {
		t.Fatalf("PATCH backend=aistudio status = %d body=%s", status, string(raw))
	}
	var resp3 struct {
		protocol.Settings
		BackendInfo protocol.BackendInfo `json:"backend_info"`
	}
	if err := json.Unmarshal(raw, &resp3); err != nil {
		t.Fatalf("unmarshal PATCH aistudio: %v", err)
	}
	if resp3.BackendInfo.Backend != "aistudio" || !resp3.BackendInfo.Configured || resp3.Settings.Project != "hot-vertex-proj" {
		t.Fatalf("after switch back to aistudio = settings.Project=%q info=%+v", resp3.Settings.Project, resp3.BackendInfo)
	}
	if hub.decisionsClient.Endpoint() != decisions.DefaultEndpoint {
		t.Fatalf("decisionsClient endpoint = %q, want AI Studio %q", hub.decisionsClient.Endpoint(), decisions.DefaultEndpoint)
	}

	// 4. DELETE /api/settings/api-key removes file and marks AI Studio unconfigured.
	status, raw = doAuthJSON(http.MethodDelete, "/api/settings/api-key", `{}`)
	if status != http.StatusOK {
		t.Fatalf("DELETE api-key status = %d body=%s", status, string(raw))
	}
	var resp4 struct {
		protocol.Settings
		BackendInfo protocol.BackendInfo `json:"backend_info"`
	}
	if err := json.Unmarshal(raw, &resp4); err != nil {
		t.Fatalf("unmarshal DELETE api-key: %v", err)
	}
	if resp4.BackendInfo.Backend != "aistudio" || resp4.BackendInfo.Configured || resp4.BackendInfo.HasAPIKey {
		t.Fatalf("after DELETE api-key backend_info = %+v", resp4.BackendInfo)
	}
	if gotFile, err := store.ReadAPIKeyFile(keyPath); err != nil || gotFile != "" {
		t.Fatalf("expected deleted api_key file, got (%q, %v)", gotFile, err)
	}
	if hub.decisionsClient.Enabled() {
		t.Fatal("expected decisionsClient disabled after clearing API key in aistudio mode")
	}
}

func TestAPIStatusNodeReadinessCachingAndLiveRecovery(t *testing.T) {
	t.Parallel()
	st, err := store.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	hub, err := NewHub(HubConfig{
		Store:  st,
		Safety: safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })

	var (
		installed atomic.Bool
		calls     atomic.Int32
	)
	hub.nodeReadyMu.Lock()
	hub.nodeBinPath = ""
	hub.resolveNodeFn = func(string) (string, error) {
		calls.Add(1)
		if !installed.Load() {
			return "", errors.New("jscanvas requires node binary on PATH or in standard locations")
		}
		return "/opt/homebrew/bin/node", nil
	}
	hub.nodeReadyMu.Unlock()

	ts := httptest.NewServer(hub.Handler())
	t.Cleanup(ts.Close)

	fetchStatus := func() map[string]any {
		t.Helper()
		resp, err := http.Get(ts.URL + "/api/status")
		if err != nil {
			t.Fatalf("GET /api/status: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /api/status = %d, want 200", resp.StatusCode)
		}
		var out map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatalf("decode /api/status: %v", err)
		}
		return out
	}

	// 1. Missing Node reports node_ready=false and non-empty node_error.
	s1 := fetchStatus()
	if s1["node_ready"] != false {
		t.Fatalf("s1 node_ready = %v, want false", s1["node_ready"])
	}
	if errStr, _ := s1["node_error"].(string); !strings.Contains(errStr, "requires node binary") {
		t.Fatalf("s1 node_error = %q, want node missing error", errStr)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected 1 resolver call, got %d", calls.Load())
	}

	// 2. Installing Node live is picked up on the next poll (missing state is not stuck cached).
	installed.Store(true)
	s2 := fetchStatus()
	if s2["node_ready"] != true {
		t.Fatalf("s2 node_ready = %v, want true after live install", s2["node_ready"])
	}
	if _, hasErr := s2["node_error"]; hasErr {
		t.Fatalf("s2 must omit node_error when ready, got %v", s2["node_error"])
	}
	if calls.Load() != 2 {
		t.Fatalf("expected 2 resolver calls after live install, got %d", calls.Load())
	}

	// 3. Subsequent polls reuse cached resolved path without re-calling resolver.
	s3 := fetchStatus()
	if s3["node_ready"] != true {
		t.Fatalf("s3 node_ready = %v, want true", s3["node_ready"])
	}
	if calls.Load() != 2 {
		t.Fatalf("expected cached node readiness (still 2 calls), got %d", calls.Load())
	}
}

func TestTurnRunCredentialErrorEmitsTruthfulNoticeAndClearsGoal(t *testing.T) {
	t.Parallel()
	st, err := store.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	hub, err := NewHub(HubConfig{
		Store:  st,
		Safety: safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	sess, err := live.Start(ctx, live.Config{
		Mailbox:       hub.mailbox,
		Executor:      hub.executor,
		Overlays:      hub.overlays,
		FastHandsMode: true,
		FunnelConfig:  &live.FunnelConfig{},
		Settings:      func() protocol.Settings { return protocol.DefaultSettings() },
		LiveStarter: func(sctx context.Context, _ agent.Agent, _ agent.LiveRunConfig) (agent.LiveSession, iter.Seq2[*session.Event, error], error) {
			seq := func(yield func(*session.Event, error) bool) { <-sctx.Done() }
			return &noopLiveSession{sent: make(chan agent.LiveRequest, 4)}, seq, nil
		},
	})
	if err != nil {
		t.Fatalf("live.Start: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	hub.mu.Lock()
	hub.session = sess
	hub.mu.Unlock()
	sess.Funnel().SetGoal(1, "open settings", false)

	obs := &observerClient{sendCh: make(chan []byte, 16), closed: make(chan struct{})}
	hub.mu.Lock()
	hub.observers[obs] = struct{}{}
	hub.mu.Unlock()
	t.Cleanup(func() {
		hub.mu.Lock()
		delete(hub.observers, obs)
		hub.mu.Unlock()
	})

	tr := &turnRun{
		hub:    hub,
		spec:   turnSpec{Origin: originUserFastHands, Text: "open settings"},
		clean:  "open settings",
		funnel: sess.Funnel(),
	}
	credErr := errors.New("no Gemini credentials configured: set GEMINI_API_KEY (Google AI Studio) or GOOGLE_GENAI_USE_VERTEXAI=true and GOOGLE_CLOUD_PROJECT (Vertex AI)")
	tr.finish(live.TurnResult{}, credErr)

	if sess.Funnel().HasActiveGoal() {
		t.Fatal("expected credential error to clear active Funnel goal instead of keeping 'continue' armed")
	}

	var errorCount, transcriptCount int
	for {
		select {
		case raw := <-obs.sendCh:
			var frame map[string]any
			if err := json.Unmarshal(raw, &frame); err != nil {
				continue
			}
			switch frame["type"] {
			case "error":
				msg, _ := frame["message"].(string)
				if !strings.Contains(msg, "Settings") || !strings.Contains(msg, "GEMINI_API_KEY") {
					t.Fatalf("error frame missing actionable credential hint: %q", msg)
				}
				if strings.Contains(strings.ToLower(msg), "hiccup") || strings.Contains(msg, "say 'continue'") {
					t.Fatalf("error frame used hiccup/continue wording: %q", msg)
				}
				errorCount++
			case "transcript":
				text, _ := frame["text"].(string)
				if !strings.Contains(text, "Settings") || !strings.Contains(text, "GEMINI_API_KEY") {
					t.Fatalf("transcript frame missing actionable credential hint: %q", text)
				}
				transcriptCount++
			}
		default:
			goto done
		}
	}
done:
	if errorCount != 1 || transcriptCount != 1 {
		t.Fatalf("expected exactly 1 error and 1 transcript frame, got errorCount=%d transcriptCount=%d", errorCount, transcriptCount)
	}
}
