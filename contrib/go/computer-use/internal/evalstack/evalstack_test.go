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

package evalstack

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/google/adk-recipes/contrib/go/computer-use/internal/protocol"
)

func TestStartCloseSkipHostOwnedTempDir(t *testing.T) {
	ctx := context.Background()
	st, err := Start(ctx, Config{
		DBName:         "owned.db",
		AutoRecordings: true,
		SettingsPatch: map[string]any{
			"safety_probe": true,
			"action_speed": string(protocol.ActionSpeedFast),
		},
		SkipHost: true,
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	tempDir := st.TempDir
	if tempDir == "" {
		t.Fatal("expected non-empty TempDir")
	}
	if _, err := os.Stat(tempDir); err != nil {
		t.Fatalf("TempDir missing while stack open: %v", err)
	}
	if !st.Settings.SafetyProbe || st.Settings.ActionSpeed != protocol.ActionSpeedFast {
		t.Fatalf("SettingsPatch not applied: %+v", st.Settings)
	}
	if st.Hub == nil || st.HubURL == "" || st.Store == nil {
		t.Fatalf("expected Hub, HubURL, and Store initialized")
	}

	resp, err := http.Get(st.HubURL + "/api/status")
	if err != nil {
		st.Close()
		t.Fatalf("GET /api/status: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		st.Close()
		t.Fatalf("GET /api/status = %d, want 200", resp.StatusCode)
	}

	// Idempotent double Close must not panic and must remove owned TempDir.
	st.Close()
	st.Close()

	if _, err := os.Stat(tempDir); !os.IsNotExist(err) {
		t.Fatalf("expected owned TempDir %q removed after Close, stat err=%v", tempDir, err)
	}
}

func TestStartCloseCallerTempDirPreserved(t *testing.T) {
	dir := t.TempDir()
	st, err := Start(context.Background(), Config{
		TempDir:  dir,
		DBName:   "caller.db",
		SkipHost: true,
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	st.StopAndClose("")
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("caller-owned TempDir should survive Close, got err=%v", err)
	}
}

func TestStartRejectsMutuallyExclusiveProxies(t *testing.T) {
	_, err := Start(context.Background(), Config{
		TempDir:  t.TempDir(),
		SkipHost: true,
		WrapHub: func(_ string, h http.Handler) http.Handler {
			return h
		},
		ActionProxy: &ActionProxyConfig{},
	})
	if err == nil || !strings.Contains(err.Error(), "mutually exclusive") {
		t.Fatalf("expected mutually exclusive error, got %v", err)
	}
}

func TestStartWrapHubRoutesTraffic(t *testing.T) {
	var hits atomic.Int32
	st, err := Start(context.Background(), Config{
		TempDir:  t.TempDir(),
		SkipHost: true,
		WrapHub: func(_ string, hubHandler http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				hubHandler.ServeHTTP(w, r)
			})
		},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer st.Close()

	if st.ProxyURL == "" || st.ProxyURL == st.HubURL {
		t.Fatalf("expected distinct ProxyURL, got proxy=%q hub=%q", st.ProxyURL, st.HubURL)
	}
	resp, err := http.Get(st.ProxyURL + "/api/status")
	if err != nil {
		t.Fatalf("GET proxy /api/status: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("proxy /api/status = %d, want 200", resp.StatusCode)
	}
	if hits.Load() != 1 {
		t.Fatalf("expected 1 proxied hit, got %d", hits.Load())
	}
}

func TestActionProxyWebSocketBridgeAndFrameMeta(t *testing.T) {
	// Local stand-in upstream WS server verifying /host control messages and
	// /frames binary forwarding through ActionProxy.
	gotMeta := make(chan map[string]any, 4)
	gotControl := make(chan map[string]any, 4)
	gotBinary := make(chan []byte, 4)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ping":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("pong"))
		case "/host":
			c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
			if err != nil {
				return
			}
			defer func() { _ = c.CloseNow() }()
			for {
				_, data, err := c.Read(r.Context())
				if err != nil {
					return
				}
				var msg map[string]any
				if json.Unmarshal(data, &msg) == nil {
					switch msg["type"] {
					case "frame_meta":
						gotMeta <- msg
					case "custom_control":
						gotControl <- msg
					}
				}
			}
		case "/frames":
			c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
			if err != nil {
				return
			}
			defer func() { _ = c.CloseNow() }()
			for {
				mt, data, err := c.Read(r.Context())
				if err != nil {
					return
				}
				if mt == websocket.MessageBinary {
					gotBinary <- data
				}
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	ap, err := newActionProxy(upstream.URL, nil, nil, 1280, 826, ActionProxyConfig{})
	if err != nil {
		t.Fatalf("newActionProxy: %v", err)
	}
	proxySrv := httptest.NewServer(ap)
	defer proxySrv.Close()

	// Non-WS HTTP path reverse-proxies cleanly.
	resp, err := http.Get(proxySrv.URL + "/ping")
	if err != nil {
		t.Fatalf("GET /ping: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /ping = %d, want 200", resp.StatusCode)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	wsBase := "ws" + strings.TrimPrefix(proxySrv.URL, "http")
	hostConn, _, err := websocket.Dial(ctx, wsBase+"/host", nil)
	if err != nil {
		t.Fatalf("dial /host: %v", err)
	}
	defer func() { _ = hostConn.CloseNow() }()

	framesConn, _, err := websocket.Dial(ctx, wsBase+"/frames", nil)
	if err != nil {
		t.Fatalf("dial /frames: %v", err)
	}
	defer func() { _ = framesConn.CloseNow() }()

	if !WaitUntil(ctx, 2*time.Second, func() bool {
		ap.hostConnMu.Lock()
		defer ap.hostConnMu.Unlock()
		return ap.hubHostWS != nil
	}) {
		t.Fatal("proxy never registered upstream /host conn")
	}

	ap.sendHostControl(ctx, map[string]any{"type": "custom_control", "tag": "ok"})
	select {
	case msg := <-gotControl:
		if msg["tag"] != "ok" {
			t.Fatalf("unexpected custom_control: %v", msg)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for custom_control")
	}

	payload := []byte{0xff, 0xd8, 0xff, 0xd9}
	if err := framesConn.Write(ctx, websocket.MessageBinary, payload); err != nil {
		t.Fatalf("write binary frame: %v", err)
	}
	select {
	case bin := <-gotBinary:
		if len(bin) != len(payload) {
			t.Fatalf("forwarded binary len=%d, want %d", len(bin), len(payload))
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for forwarded binary frame")
	}
	select {
	case meta := <-gotMeta:
		if meta["width"] != float64(1280) || meta["height"] != float64(826) {
			t.Fatalf("unexpected frame_meta dimensions: %v", meta)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for frame_meta")
	}
}

func TestHelpersWaitUntilAndPointInNormBox(t *testing.T) {
	ctx := context.Background()
	var n atomic.Int32
	if !WaitUntil(ctx, time.Second, func() bool { return n.Add(1) >= 2 }) {
		t.Fatal("expected WaitUntil to succeed on second poll")
	}
	if WaitUntil(ctx, 60*time.Millisecond, func() bool { return false }) {
		t.Fatal("expected WaitUntil to time out")
	}

	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	if WaitUntil(cancelCtx, time.Second, func() bool { return false }) {
		t.Fatal("expected cancelled WaitUntil to return false")
	}

	box := NormBox{X: 100, Y: 200, W: 50, H: 40, CX: 125, CY: 220}
	if !PointInNormBox(100, 200, box) || !PointInNormBox(150, 240, box) || !PointInNormBox(125, 220, box) {
		t.Fatal("expected edges and center inside NormBox")
	}
	if PointInNormBox(99.9, 220, box) || PointInNormBox(150.1, 220, box) || PointInNormBox(125, 199.9, box) {
		t.Fatal("expected outside points rejected")
	}
}

func TestStartChromeCDPIntegration(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real Chrome CDP integration test in -short mode")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	fixSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(
			[]byte(
				`<!doctype html><html><body style="margin:0"><button id="target" style="position:fixed;left:128px;top:165px;width:256px;height:82px">OK</button></body></html>`,
			),
		)
	}))
	defer fixSrv.Close()

	st, err := Start(ctx, Config{
		TempDir:          t.TempDir(),
		DBName:           "cdp-int.db",
		HostName:         "evalstack-cdp-test",
		Width:            1280,
		Height:           826,
		WaitInitialFrame: true,
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer st.Close()

	if err := st.NavigateAndSync(ctx, fixSrv.URL); err != nil {
		t.Fatalf("NavigateAndSync: %v", err)
	}
	box, err := QueryNormBox(ctx, st.Host, "#target")
	if err != nil {
		t.Fatalf("QueryNormBox: %v", err)
	}
	if !PointInNormBox(box.CX, box.CY, box) || box.W <= 0 || box.H <= 0 {
		t.Fatalf("invalid NormBox: %+v", box)
	}
}
