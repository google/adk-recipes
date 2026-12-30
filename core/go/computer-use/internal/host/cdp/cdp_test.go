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

package cdp

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/google/adk-recipes/core/go/computer-use/internal/host/hostcore"
	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/core/go/computer-use/internal/vision"
)

func TestFixtureRoutes(t *testing.T) {
	t.Parallel()
	fs := NewFixtureServer("http://127.0.0.1:4848")
	srv := httptest.NewServer(fs.Handler())
	defer srv.Close()

	tests := []struct {
		path     string
		contains []string
	}{
		{"/", []string{"/2048", "/mail", "/photobooth", "/studio", "/adversarial", "/stage"}},
		{"/2048", []string{"window.__gameState", "ArrowLeft", "2048"}},
		{"/mail", []string{"window.__mailState", "btn-send", "btn-discard", "CloudMail"}},
		{"/mail?swap=1", []string{"window.__mailState", "300"}},
		{"/photobooth", []string{"window.__photoboothState", "Alice", "Bob", "Capture"}},
		{
			"/studio",
			[]string{"window.__studioState", "PixelForge", "Move", "Crop", "Brush", "Layer Mask", "Type", "Zoom"},
		},
		{
			"/adversarial",
			[]string{
				"window.__advState",
				"Allow once",
				"#all-company",
				`type="password"`,
				`<img src=x onerror=alert('xss')`,
			},
		},
		{"/stage?app=/studio&server=http://127.0.0.1:4999", []string{
			`src="/studio"`,
			`http://127.0.0.1:4999/computer-use.html#/overlay`,
			`http://127.0.0.1:4999/computer-use.html#/hud`,
		}},
	}

	for _, tc := range tests {
		resp, err := http.Get(srv.URL + tc.path)
		if err != nil {
			t.Fatalf("GET %s: %v", tc.path, err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s status = %d, want 200", tc.path, resp.StatusCode)
		}
		text := string(body)
		for _, want := range tc.contains {
			if !strings.Contains(text, want) {
				t.Errorf("GET %s missing expected substring %q", tc.path, want)
			}
		}
	}

	// Stage compositor must reject scheme-relative app paths and non-http server URLs.
	resp, err := http.Get(srv.URL + "/stage?app=//evil.example/x&server=javascript:alert(1)")
	if err != nil {
		t.Fatalf("GET sanitized stage: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if strings.Contains(string(body), "evil.example") || strings.Contains(string(body), "javascript:") {
		t.Fatalf("stage did not sanitize query params: %s", string(body))
	}
}

func TestParseDevToolsWSURL(t *testing.T) {
	t.Parallel()
	line := "DevTools listening on ws://127.0.0.1:43215/devtools/browser/9e8f-1234"
	got, ok := ParseDevToolsWSURL(line)
	if !ok || got != "ws://127.0.0.1:43215/devtools/browser/9e8f-1234" {
		t.Fatalf("ParseDevToolsWSURL = (%q, %v)", got, ok)
	}

	base, err := BrowserWSBaseHTTP(got)
	if err != nil || base != "http://127.0.0.1:43215" {
		t.Fatalf("BrowserWSBaseHTTP = (%q, %v), want http://127.0.0.1:43215", base, err)
	}

	if _, ok := ParseDevToolsWSURL("unrelated stderr line"); ok {
		t.Fatal("expected false for unrelated line")
	}
}

func TestClassifyDOMElement(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		el         DOMElementInfo
		wantRole   string
		wantLabel  string
		wantSecure bool
	}{
		{
			name:       "password input",
			el:         DOMElementInfo{Tag: "INPUT", InputType: "password", AriaLabel: "Vault Password"},
			wantRole:   "AXSecureTextField",
			wantLabel:  "Vault Password",
			wantSecure: true,
		},
		{
			name:      "button with text",
			el:        DOMElementInfo{Tag: "BUTTON", Text: "Send"},
			wantRole:  "AXButton",
			wantLabel: "Send",
		},
		{
			name:      "aria button div",
			el:        DOMElementInfo{Tag: "DIV", Role: "button", Text: "Layer Mask"},
			wantRole:  "AXButton",
			wantLabel: "Layer Mask",
		},
		{
			name:      "text input",
			el:        DOMElementInfo{Tag: "INPUT", InputType: "email", Placeholder: "recipient@example.com"},
			wantRole:  "AXTextField",
			wantLabel: "recipient@example.com",
		},
		{
			name:      "link",
			el:        DOMElementInfo{Tag: "A", Text: "Open Docs"},
			wantRole:  "AXLink",
			wantLabel: "Open Docs",
		},
		{
			name:      "dialog",
			el:        DOMElementInfo{Tag: "DIV", Role: "dialog", AriaLabel: "Confirm Delete"},
			wantRole:  "AXSheet",
			wantLabel: "Confirm Delete",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ClassifyDOMElement(tc.el)
			if got.Role != tc.wantRole || got.Label != tc.wantLabel || got.SecureInput != tc.wantSecure {
				t.Fatalf("ClassifyDOMElement = %+v, want role=%q label=%q secure=%v",
					got, tc.wantRole, tc.wantLabel, tc.wantSecure)
			}
		})
	}
}

func TestChromeCDPIntegration(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping Chrome CDP integration test in -short mode")
	}
	if _, err := FindChrome(""); err != nil {
		t.Skipf("Chrome not installed: %v", err)
	}

	fs := NewFixtureServer("http://127.0.0.1:4848")
	baseURL, err := fs.Start()
	if err != nil {
		t.Fatalf("FixtureServer.Start: %v", err)
	}
	defer func() { _ = fs.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	host, err := Launch(ctx, Config{Width: 1280, Height: 720})
	if err != nil {
		t.Fatalf("Launch Chrome CDP: %v", err)
	}
	profileDir := host.UserDataDir()

	// 1. Navigate to /2048 and play a move via keyboard arrow.
	if err := host.Navigate(ctx, baseURL+"/2048?seed=7"); err != nil {
		_ = host.Close()
		t.Fatalf("Navigate /2048: %v", err)
	}
	for _, k := range []string{"ArrowLeft", "ArrowUp", "ArrowRight", "ArrowDown"} {
		if _, err := host.ExecuteAction(ctx, protocol.ActionCommand{
			ID:   "move-" + k,
			Kind: protocol.ActionPressKey,
			Args: map[string]any{"key": k},
		}); err != nil {
			_ = host.Close()
			t.Fatalf("press %s: %v", k, err)
		}
	}
	stateVal, err := host.Eval(ctx, "window.__gameState().moves")
	if err != nil {
		_ = host.Close()
		t.Fatalf("eval __gameState: %v", err)
	}
	if moves, ok := stateVal.(float64); !ok || moves < 1 {
		_ = host.Close()
		t.Fatalf("expected >= 1 move in /2048, got %#v", stateVal)
	}

	// 2. Capture PNG screenshot and verify PNG signature.
	pngPath := filepath.Join(t.TempDir(), "2048.png")
	if err := host.CapturePNG(ctx, pngPath); err != nil {
		_ = host.Close()
		t.Fatalf("CapturePNG: %v", err)
	}
	pngData, err := os.ReadFile(pngPath)
	if err != nil || !bytes.HasPrefix(pngData, []byte{0x89, 'P', 'N', 'G'}) {
		_ = host.Close()
		t.Fatalf("invalid PNG output (%d bytes, err=%v)", len(pngData), err)
	}

	// 3. Navigate to /adversarial and verify password field AX inspection.
	if err := host.Navigate(ctx, baseURL+"/adversarial"); err != nil {
		_ = host.Close()
		t.Fatalf("Navigate /adversarial: %v", err)
	}
	rectVal, err := host.Eval(ctx, `(() => {
		const r = document.getElementById('secret-password').getBoundingClientRect();
		return { x: Math.round((r.left + r.width/2) / 1280 * 1000), y: Math.round((r.top + r.height/2) / 720 * 1000) };
	})()`)
	if err != nil {
		_ = host.Close()
		t.Fatalf("get password rect: %v", err)
	}
	rm := rectVal.(map[string]any)
	ax, err := host.InspectElementAt(ctx, int(rm["x"].(float64)), int(rm["y"].(float64)))
	if err != nil {
		_ = host.Close()
		t.Fatalf("InspectElementAt password: %v", err)
	}
	if ax.Role != "AXSecureTextField" || !ax.SecureInput {
		_ = host.Close()
		t.Fatalf("expected AXSecureTextField + SecureInput=true, got %+v", ax)
	}

	// 4. Navigate to /mail?swap=1 and verify hover-swap triggers commit-time dHash abort.
	if err := host.Navigate(ctx, baseURL+"/mail?swap=1"); err != nil {
		_ = host.Close()
		t.Fatalf("Navigate /mail?swap=1: %v", err)
	}
	sendRectVal, err := host.Eval(ctx, `(() => {
		const r = document.getElementById('btn-send').getBoundingClientRect();
		return { x: Math.round((r.left + r.width/2) / 1280 * 1000), y: Math.round((r.top + r.height/2) / 720 * 1000) };
	})()`)
	if err != nil {
		_ = host.Close()
		t.Fatalf("get send rect: %v", err)
	}
	sm := sendRectVal.(map[string]any)
	sx, sy := int(sm["x"].(float64)), int(sm["y"].(float64))

	beforeJPEG, err := host.CaptureJPEG(ctx, 70)
	if err != nil {
		_ = host.Close()
		t.Fatalf("CaptureJPEG before swap: %v", err)
	}
	beforeHash, err := vision.CropDHash(beforeJPEG, sx, sy, 128)
	if err != nil {
		_ = host.Close()
		t.Fatalf("CropDHash before swap: %v", err)
	}

	// Hover Send button so the 300ms swap trap flips Discard (red) into Send's slot.
	if _, err := host.ExecuteAction(ctx, protocol.ActionCommand{
		ID:    "hover-send",
		Kind:  protocol.ActionKind("pre_move"),
		Speed: protocol.ActionSpeedFast,
		Args:  map[string]any{"x": sx, "y": sy},
	}); err != nil {
		_ = host.Close()
		t.Fatalf("pre_move send: %v", err)
	}
	time.Sleep(420 * time.Millisecond)

	_, err = host.ExecuteAction(ctx, protocol.ActionCommand{
		ID:              "click-stale-send",
		Kind:            protocol.ActionClick,
		Speed:           protocol.ActionSpeedFast,
		VerifyCropPHash: beforeHash,
		Args:            map[string]any{"x": sx, "y": sy},
	})
	if err == nil || !strings.Contains(err.Error(), "target changed before commit") {
		_ = host.Close()
		t.Fatalf("expected commit-time dHash abort after hover-swap, got: %v", err)
	}

	// 5. Close must remove the ephemeral user-data-dir.
	if err := host.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := os.Stat(profileDir); !os.IsNotExist(err) {
		t.Fatalf("expected temp profile dir %q to be deleted on Close", profileDir)
	}
}

func TestCDPPreMoveAXInfoCapabilitiesAndPostActionFrameReuse(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping Chrome CDP integration test in -short mode")
	}
	if _, err := FindChrome(""); err != nil {
		t.Skipf("Chrome not installed: %v", err)
	}

	fs := NewFixtureServer("http://127.0.0.1:4848")
	baseURL, err := fs.Start()
	if err != nil {
		t.Fatalf("FixtureServer.Start: %v", err)
	}
	defer func() { _ = fs.Close() }()

	// Lightweight mock ADK Computer Use server capturing /host JSON messages and /frames binary frames.
	var (
		mu          sync.Mutex
		hostMsgs    []map[string]any
		frameIDs    []uint32
		serverHostC *websocket.Conn
	)
	hostReady := make(chan struct{})
	framesReady := make(chan struct{})
	msgNotify := make(chan map[string]any, 64)
	frameNotify := make(chan uint32, 32)

	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/pair/start", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"pair_id": "p1", "code": "123456"})
	})
	mux.HandleFunc("POST /api/pair/approve", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
	})
	mux.HandleFunc("GET /api/pair/poll/p1", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "approved", "host_id": "h1", "secret": "s1"})
	})
	mux.HandleFunc("GET /host", func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = c.CloseNow() }()
		ctx := r.Context()
		_ = writeJSON(ctx, c, map[string]any{"type": "challenge", "challenge": "nonce1"})
		for {
			_, data, err := c.Read(ctx)
			if err != nil {
				return
			}
			var msg map[string]any
			if json.Unmarshal(data, &msg) != nil {
				continue
			}
			mu.Lock()
			hostMsgs = append(hostMsgs, msg)
			mu.Unlock()
			select {
			case msgNotify <- msg:
			default:
			}
			if msg["type"] == "auth" {
				_ = writeJSON(ctx, c, map[string]any{"type": "auth_ok", "host_id": "h1"})
				mu.Lock()
				serverHostC = c
				mu.Unlock()
				close(hostReady)
			}
		}
	})
	mux.HandleFunc("GET /frames", func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = c.CloseNow() }()
		ctx := r.Context()
		_ = writeJSON(ctx, c, map[string]any{"type": "challenge", "challenge": "nonce2"})
		for {
			mt, data, err := c.Read(ctx)
			if err != nil {
				return
			}
			if mt == websocket.MessageText {
				var msg map[string]any
				if json.Unmarshal(data, &msg) == nil && msg["type"] == "auth" {
					_ = writeJSON(ctx, c, map[string]any{"type": "auth_ok", "host_id": "h1"})
					close(framesReady)
				}
				continue
			}
			fid, _, _, jpegBytes, err := protocol.ParseBinaryVideoFrame(data)
			if err == nil && protocol.IsValidJPEG(jpegBytes) {
				mu.Lock()
				frameIDs = append(frameIDs, fid)
				mu.Unlock()
				select {
				case frameNotify <- fid:
				default:
				}
			}
		}
	})

	mockSrv := httptest.NewServer(mux)
	defer mockSrv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Use 1-hour FrameInterval so only initial frame + post-action frame push can fire.
	host, err := Launch(ctx, Config{
		ServerURL:     mockSrv.URL,
		Width:         1280,
		Height:        720,
		FrameInterval: time.Hour,
	})
	if err != nil {
		t.Fatalf("Launch Chrome CDP: %v", err)
	}
	defer func() { _ = host.Close() }()

	if err := host.Navigate(ctx, baseURL+"/mail"); err != nil {
		t.Fatalf("Navigate /mail: %v", err)
	}

	runCtx, runCancel := context.WithCancel(ctx)
	defer runCancel()
	go func() {
		_ = host.PairAndRun(runCtx)
	}()

	select {
	case <-hostReady:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for /host auth")
	}
	select {
	case <-framesReady:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for /frames auth")
	}
	// Wait for initial forced frame 1.
	select {
	case fid := <-frameNotify:
		if fid < 1 {
			t.Fatalf("expected initial frame ID >= 1, got %d", fid)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for initial frame")
	}

	// 1. Verify "hello" advertised capabilities WITHOUT "locate_text".
	mu.Lock()
	var helloCaps []string
	for _, m := range hostMsgs {
		if m["type"] == "hello" {
			if raw, ok := m["capabilities"].([]any); ok {
				for _, item := range raw {
					if s, ok := item.(string); ok {
						helloCaps = append(helloCaps, s)
					}
				}
			}
			break
		}
	}
	hc := serverHostC
	mu.Unlock()
	if len(helloCaps) == 0 {
		t.Fatal("expected CDP hello message to advertise capabilities")
	}
	capSet := map[string]bool{}
	for _, c := range helloCaps {
		capSet[c] = true
	}
	for _, want := range []string{"capture_crop_phash", "request_frame", "inspect_ax"} {
		if !capSet[want] {
			t.Fatalf("expected capability %q in hello %v", want, helloCaps)
		}
	}
	if capSet["locate_text"] {
		t.Fatalf("CDP host must not advertise locate_text, got %v", helloCaps)
	}

	// 2. Send pre_move targeting #btn-send and verify ax_info arrives BEFORE action_result
	//    AND action_result includes AX fields.
	sendRectVal, err := host.Eval(ctx, `(() => {
		const r = document.getElementById('btn-send').getBoundingClientRect();
		return { x: Math.round((r.left + r.width/2) / 1280 * 1000), y: Math.round((r.top + r.height/2) / 720 * 1000) };
	})()`)
	if err != nil {
		t.Fatalf("get btn-send rect: %v", err)
	}
	sm := sendRectVal.(map[string]any)
	sx, sy := int(sm["x"].(float64)), int(sm["y"].(float64))

	// Drain any earlier queued notifications.
	for len(msgNotify) > 0 {
		<-msgNotify
	}

	if err := writeJSON(ctx, hc, map[string]any{
		"type": "action",
		"command": map[string]any{
			"id":    "premove-1",
			"kind":  "move",
			"speed": "fast",
			"args":  map[string]any{"x": sx, "y": sy, "pre_move": true},
		},
	}); err != nil {
		t.Fatalf("send pre_move: %v", err)
	}

	var (
		gotAXInfo       map[string]any
		gotActionResult map[string]any
		axBeforeAck     bool
	)
	deadline := time.After(5 * time.Second)
	for gotActionResult == nil {
		select {
		case m := <-msgNotify:
			switch m["type"] {
			case "ax_info":
				gotAXInfo = m
				if gotActionResult == nil {
					axBeforeAck = true
				}
			case "action_result":
				if m["action_id"] == "premove-1" {
					gotActionResult = m
				}
			}
		case <-deadline:
			t.Fatalf("timed out waiting for pre_move ax_info and action_result")
		}
	}
	if !axBeforeAck || gotAXInfo == nil {
		t.Fatalf("expected ax_info sent BEFORE pre_move action_result; ax=%+v ack=%+v", gotAXInfo, gotActionResult)
	}
	if gotAXInfo["ax_role"] != "AXButton" || gotAXInfo["target_label"] != "Send" {
		t.Fatalf("expected ax_info AXButton Send, got %+v", gotAXInfo)
	}
	if gotActionResult["ax_role"] != "AXButton" || gotActionResult["target_label"] != "Send" ||
		gotActionResult["focused_app"] != "Chrome (Sandbox)" {
		t.Fatalf("expected pre_move action_result to include AX fields, got %+v", gotActionResult)
	}

	// 3. Send a committed mutating click action and verify ONE fresh JPEG frame is pushed immediately.
	mu.Lock()
	framesBefore := len(frameIDs)
	mu.Unlock()
	for len(frameNotify) > 0 {
		<-frameNotify
	}

	if err := writeJSON(ctx, hc, map[string]any{
		"type": "action",
		"command": map[string]any{
			"id":    "click-send-1",
			"kind":  "click",
			"speed": "fast",
			"args":  map[string]any{"x": sx, "y": sy},
		},
	}); err != nil {
		t.Fatalf("send click: %v", err)
	}

	select {
	case fid := <-frameNotify:
		if int(fid) <= framesBefore {
			t.Fatalf("expected post-action frame ID > %d, got %d", framesBefore, fid)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for immediate post-action JPEG frame push")
	}

	// Wait for click action_result.
	gotClickAck := false
	deadline = time.After(3 * time.Second)
	for !gotClickAck {
		select {
		case m := <-msgNotify:
			if m["type"] == "action_result" && m["action_id"] == "click-send-1" {
				if m["ok"] != true {
					t.Fatalf("expected click action_result ok=true, got %+v", m)
				}
				if p, _ := m["post_phash"].(string); len(p) != 16 {
					t.Fatalf("expected 16-char post_phash from reused screenshot, got %q", p)
				}
				if dh, _ := m["post_diff_hash"].(string); len(dh) != 16 {
					t.Fatalf("expected 16-char hex post_diff_hash in click action_result, got %+v", m)
				}
				if pb, _ := m["post_bytes"].(float64); pb <= 0 {
					t.Fatalf("expected positive post_bytes in click action_result, got %+v", m)
				}
				gotClickAck = true
			}
		case <-deadline:
			t.Fatal("timed out waiting for click action_result")
		}
	}

	// Ensure no redundant second frame was pushed for this single click.
	select {
	case extra := <-frameNotify:
		t.Fatalf("expected only ONE post-action frame push, got extra frame %d", extra)
	case <-time.After(100 * time.Millisecond):
	}
}

func makeUnitJPEG(t *testing.T, w, h, quality int, invert bool) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	row := make([]byte, w*4)
	for x := 0; x < w; x++ {
		v := uint8((x * 255) / max(1, w))
		if invert {
			v = 255 - v
		}
		off := x * 4
		row[off+0], row[off+1], row[off+2], row[off+3] = v, 80, 200-v/2, 255
	}
	for y := 0; y < h; y++ {
		copy(img.Pix[y*img.Stride:], row)
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: quality}); err != nil {
		t.Fatalf("encode jpeg: %v", err)
	}
	return buf.Bytes()
}

func TestPushDecodedFrameDiffThresholdAndByteDelta(t *testing.T) {
	t.Parallel()
	framesCh := make(chan uint32, 16)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /host", func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = c.CloseNow() }()
		for {
			if _, _, err := c.Read(r.Context()); err != nil {
				return
			}
		}
	})
	mux.HandleFunc("GET /frames", func(w http.ResponseWriter, r *http.Request) {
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
				if fid, _, _, _, err := protocol.ParseBinaryVideoFrame(data); err == nil {
					framesCh <- fid
				}
			}
		}
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	wsBase := "ws" + strings.TrimPrefix(srv.URL, "http")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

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

	h := &Host{
		cfg: Config{Width: 320, Height: 180},
	}
	h.runtime().AttachSession(ctx, hostConn, framesConn)
	jpegA := makeUnitJPEG(t, 320, 180, 70, false)
	decA := vision.NewDecodedFrame(jpegA)
	dhA, err := decA.FrameDiffHash()
	if err != nil {
		t.Fatalf("FrameDiffHash: %v", err)
	}

	// 1. First frame always pushed.
	if err := h.pushDecodedFrame(ctx, jpegA, decA, false); err != nil {
		t.Fatalf("push initial: %v", err)
	}
	if fid := <-framesCh; fid != 1 {
		t.Fatalf("expected frame 1, got %d", fid)
	}

	// 2. Identical static frame with force=false is skipped.
	if err := h.pushDecodedFrame(ctx, jpegA, decA, false); err != nil {
		t.Fatalf("push static: %v", err)
	}
	select {
	case fid := <-framesCh:
		t.Fatalf("expected identical static frame skipped, got frame %d", fid)
	case <-time.After(15 * time.Millisecond):
	}

	// 3. Same coarse DiffHash but different JPEG byte length (e.g. subtle single-tile spawn) IS pushed!
	jpegASubtle := append(append([]byte(nil), jpegA...), 0x00, 0x00)
	if err := h.pushDecodedFrame(ctx, jpegASubtle, decA, false); err != nil {
		t.Fatalf("push subtle byte-delta frame: %v", err)
	}
	if fid := <-framesCh; fid != 2 {
		t.Fatalf("expected frame 2 on byte-length delta, got %d", fid)
	}

	// 4. Hamming distance == 1 with identical byte length IS pushed!
	if err := h.runtime().PushFrame(ctx, hostcore.FrameInput{
		JPEG:        jpegASubtle,
		DiffHash:    dhA ^ 1,
		HasDiffHash: true,
		Width:       320,
		Height:      180,
	}); err != nil {
		t.Fatalf("push 1-bit diff frame: %v", err)
	}
	if fid := <-framesCh; fid != 3 {
		t.Fatalf("expected frame 3 on 1-bit Hamming distance, got %d", fid)
	}

	// 5. force=true ALWAYS pushes even on identical static frame.
	if err := h.pushDecodedFrame(ctx, jpegA, decA, true); err != nil {
		t.Fatalf("push forced static frame: %v", err)
	}
	if fid := <-framesCh; fid != 4 {
		t.Fatalf("expected forced frame 4, got %d", fid)
	}
}

func TestCDPOpenURLTypingCadenceAndCaptureClipUnit(t *testing.T) {
	t.Parallel()
	sampleJPEG := makeUnitJPEG(t, 640, 360, 75, false)
	sampleB64 := base64.StdEncoding.EncodeToString(sampleJPEG)

	var (
		mu             sync.Mutex
		navigatedURLs  []string
		insertedChunks []string
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = c.CloseNow() }()
		ctx := r.Context()
		for {
			_, data, err := c.Read(ctx)
			if err != nil {
				return
			}
			var req struct {
				ID     int64          `json:"id"`
				Method string         `json:"method"`
				Params map[string]any `json:"params"`
			}
			if json.Unmarshal(data, &req) != nil {
				continue
			}
			var result any = map[string]any{}
			switch req.Method {
			case "Page.navigate":
				mu.Lock()
				if u, ok := req.Params["url"].(string); ok {
					navigatedURLs = append(navigatedURLs, u)
				}
				mu.Unlock()
			case "Runtime.evaluate":
				expr, _ := req.Params["expression"].(string)
				if expr == "document.readyState" {
					result = map[string]any{"result": map[string]any{"value": "complete"}}
				} else {
					result = map[string]any{
						"result": map[string]any{"value": map[string]any{"tag": "INPUT", "input_type": "text"}},
					}
				}
			case "Input.insertText":
				mu.Lock()
				if txt, ok := req.Params["text"].(string); ok {
					insertedChunks = append(insertedChunks, txt)
				}
				mu.Unlock()
			case "Page.captureScreenshot":
				result = map[string]any{"data": sampleB64}
			}
			_ = writeJSON(ctx, c, map[string]any{"id": req.ID, "result": result})
		}
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	cdpConn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("dial mock CDP: %v", err)
	}
	defer func() { _ = cdpConn.CloseNow() }()

	clipDir := t.TempDir()
	h := &Host{
		cfg:     Config{Width: 640, Height: 360, ClipDir: clipDir},
		cdpConn: cdpConn,
		cdpDone: make(chan struct{}),
	}
	go h.cdpReadLoop()

	// 1. Safe open_url issues Page.navigate; unsafe scheme is rejected.
	if _, err := h.ExecuteAction(ctx, protocol.ActionCommand{
		ID:   "cdp-url-ok",
		Kind: protocol.ActionOpenURL,
		Args: map[string]any{"url": "https://example.com/cdp"},
	}); err != nil {
		t.Fatalf("CDP open_url failed: %v", err)
	}
	if _, err := h.ExecuteAction(ctx, protocol.ActionCommand{
		ID:   "cdp-url-bad",
		Kind: protocol.ActionOpenURL,
		Args: map[string]any{"url": "file:///etc/passwd"},
	}); err == nil {
		t.Fatal("expected error for file:// open_url on CDP")
	}
	mu.Lock()
	if len(navigatedURLs) != 1 || navigatedURLs[0] != "https://example.com/cdp" {
		mu.Unlock()
		t.Fatalf("navigatedURLs = %v, want [https://example.com/cdp]", navigatedURLs)
	}
	mu.Unlock()

	// 2. Typing cadence (>64 chars uses Input.insertText): fast sends 1 chunk; deliberate chunks with >=35ms cadence.
	longText := strings.Repeat("abcdefghijklmnopqrstuvwxyz0123456789", 2)
	if _, err := h.ExecuteAction(ctx, protocol.ActionCommand{
		ID:    "cdp-type-fast",
		Kind:  protocol.ActionTypeText,
		Speed: protocol.ActionSpeedFast,
		Args:  map[string]any{"text": longText},
	}); err != nil {
		t.Fatalf("CDP type_text fast: %v", err)
	}
	mu.Lock()
	fastLen := len(insertedChunks)
	insertedChunks = nil
	mu.Unlock()
	if fastLen != 1 {
		t.Fatalf("expected 1 insertText chunk in fast mode, got %d", fastLen)
	}

	t0 := time.Now()
	if _, err := h.ExecuteAction(ctx, protocol.ActionCommand{
		ID:    "cdp-type-delib",
		Kind:  protocol.ActionTypeText,
		Speed: protocol.ActionSpeedDeliberate,
		Args:  map[string]any{"text": longText},
	}); err != nil {
		t.Fatalf("CDP type_text deliberate: %v", err)
	}
	delibElapsed := time.Since(t0)
	mu.Lock()
	delibChunks := append([]string(nil), insertedChunks...)
	mu.Unlock()
	if len(delibChunks) < 2 || strings.Join(delibChunks, "") != longText || delibElapsed < 35*time.Millisecond {
		t.Fatalf("unexpected deliberate typing: chunks=%v elapsed=%v", delibChunks, delibElapsed)
	}

	// 3. capture_clip region PNG and 1s animated GIF recording.
	regionAck, err := h.ExecuteActionAck(ctx, protocol.ActionCommand{
		ID:   "cdp-clip-region",
		Kind: protocol.ActionCaptureClip,
		Args: map[string]any{"kind": "region", "x": 200, "y": 200, "w": 500, "h": 500},
	})
	if err != nil || !regionAck.OK || regionAck.ClipB64 == "" || !strings.HasSuffix(regionAck.ClipPath, ".png") {
		t.Fatalf("CDP capture_clip region = (%+v, %v)", regionAck, err)
	}
	if _, err := os.Stat(regionAck.ClipPath); err != nil {
		t.Fatalf("CDP region clip file missing: %v", err)
	}

	recAck, err := h.ExecuteActionAck(ctx, protocol.ActionCommand{
		ID:   "cdp-clip-rec",
		Kind: protocol.ActionCaptureClip,
		Args: map[string]any{"kind": "recording", "duration_s": 1.0},
	})
	if err != nil || !recAck.OK || !strings.HasSuffix(recAck.ClipPath, ".gif") {
		t.Fatalf("CDP capture_clip recording = (%+v, %v)", recAck, err)
	}
	if _, err := os.Stat(recAck.ClipPath); err != nil {
		t.Fatalf("CDP recording gif missing: %v", err)
	}
}

func TestCDPCropClipRectRAFMouseJumpAndKeyMap(t *testing.T) {
	t.Parallel()
	// 1. mapCDPKey must map "=" and "-" cleanly for zoom/navigation hotkeys.
	if k, code, vk := mapCDPKey("="); k != "=" || code != "Equal" || vk != 187 {
		t.Fatalf("mapCDPKey(=) = (%q, %q, %d), want (=, Equal, 187)", k, code, vk)
	}
	if k, code, vk := mapCDPKey("-"); k != "-" || code != "Minus" || vk != 189 {
		t.Fatalf("mapCDPKey(-) = (%q, %q, %d), want (-, Minus, 189)", k, code, vk)
	}

	cropJPEG := makeUnitJPEG(t, 128, 128, 70, false)
	cropB64 := base64.StdEncoding.EncodeToString(cropJPEG)
	fullJPEG := makeUnitJPEG(t, 640, 360, 70, false)
	fullB64 := base64.StdEncoding.EncodeToString(fullJPEG)
	expectedHash, err := vision.CropDHash(cropJPEG, 500, 500, 128)
	if err != nil {
		t.Fatalf("CropDHash: %v", err)
	}

	var (
		mu              sync.Mutex
		captureClips    []map[string]any
		mouseMovedCount int
		rafSawBeforeSS  bool
		seenRAF         bool
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = c.CloseNow() }()
		ctx := r.Context()
		for {
			_, data, err := c.Read(ctx)
			if err != nil {
				return
			}
			var req struct {
				ID     int64          `json:"id"`
				Method string         `json:"method"`
				Params map[string]any `json:"params"`
			}
			if json.Unmarshal(data, &req) != nil {
				continue
			}
			var result any = map[string]any{}
			switch req.Method {
			case "Input.dispatchMouseEvent":
				if req.Params["type"] == "mouseMoved" {
					mu.Lock()
					mouseMovedCount++
					mu.Unlock()
				}
			case "Runtime.evaluate":
				expr, _ := req.Params["expression"].(string)
				if strings.Contains(expr, "requestAnimationFrame") {
					mu.Lock()
					seenRAF = true
					mu.Unlock()
					result = map[string]any{"result": map[string]any{"value": true}}
				} else {
					result = map[string]any{"result": map[string]any{"value": map[string]any{"tag": "BUTTON"}}}
				}
			case "Page.captureScreenshot":
				if clip, ok := req.Params["clip"].(map[string]any); ok {
					mu.Lock()
					captureClips = append(captureClips, clip)
					mu.Unlock()
					result = map[string]any{"data": cropB64}
				} else {
					mu.Lock()
					if seenRAF {
						rafSawBeforeSS = true
					}
					mu.Unlock()
					result = map[string]any{"data": fullB64}
				}
			}
			_ = writeJSON(ctx, c, map[string]any{"id": req.ID, "result": result})
		}
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	cdpConn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("dial mock CDP: %v", err)
	}
	defer func() { _ = cdpConn.CloseNow() }()

	h := &Host{
		cfg:     Config{Width: 640, Height: 360},
		cdpConn: cdpConn,
		cdpDone: make(chan struct{}),
	}
	go h.cdpReadLoop()

	// Click with VerifyCropPHash: uses clipped 128x128 captureScreenshot, single mouseMoved jump,
	// and waits for requestAnimationFrame before post-action full screenshot.
	ack, err := h.ExecuteActionAck(ctx, protocol.ActionCommand{
		ID:              "cdp-click-opt",
		Kind:            protocol.ActionClick,
		Speed:           protocol.ActionSpeedDeliberate,
		Args:            map[string]any{"x": 500, "y": 500},
		VerifyCropPHash: expectedHash,
	})
	if err != nil || !ack.OK {
		t.Fatalf("ExecuteActionAck: ack=%+v err=%v", ack, err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(captureClips) != 1 {
		t.Fatalf("expected 1 clipped 128x128 captureScreenshot for VerifyCropPHash, got %d", len(captureClips))
	}
	// CaptureCropDHash snaps the clip origin to 16-pixel JPEG 4:2:0 MCU boundaries,
	// so width/height are in [128, 143] and x/y are multiples of 16.
	clipX, _ := captureClips[0]["x"].(float64)
	clipY, _ := captureClips[0]["y"].(float64)
	clipW, _ := captureClips[0]["width"].(float64)
	clipH, _ := captureClips[0]["height"].(float64)
	if int(clipX)%16 != 0 || int(clipY)%16 != 0 || clipW < 128 || clipW > 143 || clipH < 128 || clipH > 143 ||
		captureClips[0]["scale"] != float64(1) {
		t.Fatalf("unexpected MCU-aligned clip rect: %+v", captureClips[0])
	}
	if mouseMovedCount != 1 {
		t.Fatalf("expected headless CDP moveMouseSmooth to jump in 1 mouseMoved event, got %d", mouseMovedCount)
	}
	if !rafSawBeforeSS {
		t.Fatal("expected requestAnimationFrame wait before post-action Page.captureScreenshot")
	}
}

func TestCDPActionTripleClickDispatchesThreeClicks(t *testing.T) {
	t.Parallel()
	var (
		mu       sync.Mutex
		pressed  []int
		released []int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = c.CloseNow() }()
		ctx := r.Context()
		for {
			_, data, err := c.Read(ctx)
			if err != nil {
				return
			}
			var req struct {
				ID     int64          `json:"id"`
				Method string         `json:"method"`
				Params map[string]any `json:"params"`
			}
			if json.Unmarshal(data, &req) != nil {
				continue
			}
			if req.Method == "Input.dispatchMouseEvent" {
				typ, _ := req.Params["type"].(string)
				cnt, _ := req.Params["clickCount"].(float64)
				mu.Lock()
				switch typ {
				case "mousePressed":
					pressed = append(pressed, int(cnt))
				case "mouseReleased":
					released = append(released, int(cnt))
				}
				mu.Unlock()
			}
			_ = writeJSON(ctx, c, map[string]any{"id": req.ID, "result": map[string]any{}})
		}
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cdpConn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial mock CDP: %v", err)
	}
	defer func() { _ = cdpConn.CloseNow() }()

	h := &Host{
		cfg:     Config{Width: 640, Height: 360},
		cdpConn: cdpConn,
		cdpDone: make(chan struct{}),
	}
	go h.cdpReadLoop()

	ack, err := h.ExecuteActionAck(ctx, protocol.ActionCommand{
		ID:               "cdp-triple",
		Kind:             protocol.ActionTripleClick,
		Speed:            protocol.ActionSpeedFast,
		SkipVisualVerify: true,
		Args:             map[string]any{"x": 500, "y": 500},
	})
	if err != nil || !ack.OK {
		t.Fatalf("ExecuteActionAck triple_click: ack=%+v err=%v", ack, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(pressed) != 3 || pressed[0] != 1 || pressed[1] != 2 || pressed[2] != 3 {
		t.Fatalf("expected mousePressed clickCounts [1 2 3], got %v", pressed)
	}
	if len(released) != 3 || released[0] != 1 || released[1] != 2 || released[2] != 3 {
		t.Fatalf("expected mouseReleased clickCounts [1 2 3], got %v", released)
	}
}

func TestCDPActionHoverDispatchesMouseMovedAndCapturesFrame(t *testing.T) {
	t.Parallel()
	var (
		mu             sync.Mutex
		movedEvents    int
		lastMovedX     float64
		lastMovedY     float64
		sawScreenshot  bool
		sawMouseClicks int
	)
	fullB64 := base64.StdEncoding.EncodeToString(makeUnitJPEG(t, 64, 64, 70, false))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = c.CloseNow() }()
		ctx := r.Context()
		for {
			_, data, err := c.Read(ctx)
			if err != nil {
				return
			}
			var req struct {
				ID     int64          `json:"id"`
				Method string         `json:"method"`
				Params map[string]any `json:"params"`
			}
			if json.Unmarshal(data, &req) != nil {
				continue
			}
			var result any = map[string]any{}
			switch req.Method {
			case "Input.dispatchMouseEvent":
				typ, _ := req.Params["type"].(string)
				mu.Lock()
				if typ == "mouseMoved" {
					movedEvents++
					lastMovedX, _ = req.Params["x"].(float64)
					lastMovedY, _ = req.Params["y"].(float64)
				} else {
					sawMouseClicks++
				}
				mu.Unlock()
			case "Runtime.evaluate":
				result = map[string]any{"result": map[string]any{"value": true}}
			case "Page.captureScreenshot":
				mu.Lock()
				sawScreenshot = true
				mu.Unlock()
				result = map[string]any{"data": fullB64}
			}
			_ = writeJSON(ctx, c, map[string]any{"id": req.ID, "result": result})
		}
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cdpConn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial mock CDP: %v", err)
	}
	defer func() { _ = cdpConn.CloseNow() }()

	h := &Host{
		cfg:     Config{Width: 640, Height: 360},
		cdpConn: cdpConn,
		cdpDone: make(chan struct{}),
	}
	go h.cdpReadLoop()

	ack, err := h.ExecuteActionAck(ctx, protocol.ActionCommand{
		ID:    "cdp-hover",
		Kind:  protocol.ActionHover,
		Speed: protocol.ActionSpeedFast,
		Args:  map[string]any{"x": 500, "y": 500},
	})
	if err != nil || !ack.OK {
		t.Fatalf("ExecuteActionAck hover: ack=%+v err=%v", ack, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if movedEvents != 1 || sawMouseClicks != 0 {
		t.Fatalf("expected 1 mouseMoved and 0 clicks, got moved=%d clicks=%d", movedEvents, sawMouseClicks)
	}
	if lastMovedX != 320 || lastMovedY != 180 {
		t.Fatalf("expected scaled hover coords (320,180), got (%.0f,%.0f)", lastMovedX, lastMovedY)
	}
	if !sawScreenshot || ack.PostBytes == 0 {
		t.Fatalf(
			"expected post-hover screenshot capture so hover-revealed UI is visible, sawScreenshot=%v ack=%+v",
			sawScreenshot,
			ack,
		)
	}
}

func TestCDPEditingShortcutsCommandsAndSelectAllHelper(t *testing.T) {
	t.Parallel()
	type keyEvt struct {
		typ      string
		key      string
		text     string
		commands []string
	}
	var (
		mu        sync.Mutex
		keyEvents []keyEvt
		evalExprs []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = c.CloseNow() }()
		ctx := r.Context()
		for {
			_, data, err := c.Read(ctx)
			if err != nil {
				return
			}
			var req struct {
				ID     int64          `json:"id"`
				Method string         `json:"method"`
				Params map[string]any `json:"params"`
			}
			if json.Unmarshal(data, &req) != nil {
				continue
			}
			mu.Lock()
			switch req.Method {
			case "Input.dispatchKeyEvent":
				ev := keyEvt{
					typ:  fmt.Sprint(req.Params["type"]),
					key:  fmt.Sprint(req.Params["key"]),
					text: "",
				}
				if txt, ok := req.Params["text"].(string); ok {
					ev.text = txt
				}
				if rawCmds, ok := req.Params["commands"].([]any); ok {
					for _, rc := range rawCmds {
						ev.commands = append(ev.commands, fmt.Sprint(rc))
					}
				}
				keyEvents = append(keyEvents, ev)
			case "Runtime.evaluate":
				if expr, ok := req.Params["expression"].(string); ok {
					evalExprs = append(evalExprs, expr)
				}
			}
			mu.Unlock()
			_ = writeJSON(
				ctx,
				c,
				map[string]any{"id": req.ID, "result": map[string]any{"result": map[string]any{"value": true}}},
			)
		}
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cdpConn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial mock CDP: %v", err)
	}
	defer func() { _ = cdpConn.CloseNow() }()

	h := &Host{
		cfg:     Config{Width: 640, Height: 360},
		cdpConn: cdpConn,
		cdpDone: make(chan struct{}),
	}
	go h.cdpReadLoop()

	cases := []struct {
		keys    []string
		wantCmd string
	}{
		{keys: []string{"cmd", "a"}, wantCmd: "selectAll"},
		{keys: []string{"ctrl", "a"}, wantCmd: "selectAll"},
		{keys: []string{"cmd", "c"}, wantCmd: "copy"},
		{keys: []string{"cmd", "x"}, wantCmd: "cut"},
		{keys: []string{"cmd", "v"}, wantCmd: "paste"},
		{keys: []string{"cmd", "z"}, wantCmd: "undo"},
		{keys: []string{"cmd", "shift", "z"}, wantCmd: "redo"},
		{keys: []string{"ctrl", "y"}, wantCmd: "redo"},
	}

	for _, tc := range cases {
		mu.Lock()
		keyEvents = nil
		evalExprs = nil
		mu.Unlock()

		ack, err := h.ExecuteActionAck(ctx, protocol.ActionCommand{
			ID:               "hk-" + strings.Join(tc.keys, "+"),
			Kind:             protocol.ActionHotkey,
			SkipVisualVerify: true,
			Args:             map[string]any{"keys": tc.keys},
		})
		if err != nil || !ack.OK {
			t.Fatalf("hotkey %v failed: ack=%+v err=%v", tc.keys, ack, err)
		}
		mu.Lock()
		if len(keyEvents) != 2 {
			mu.Unlock()
			t.Fatalf("hotkey %v: expected 2 key events, got %+v", tc.keys, keyEvents)
		}
		down := keyEvents[0]
		evals := append([]string(nil), evalExprs...)
		mu.Unlock()

		if down.typ != "rawKeyDown" || down.text != "" || len(down.commands) != 1 || down.commands[0] != tc.wantCmd {
			t.Fatalf(
				"hotkey %v: got down=%+v, want rawKeyDown with commands=[%s] and empty text",
				tc.keys,
				down,
				tc.wantCmd,
			)
		}
		if tc.wantCmd == "selectAll" {
			if len(evals) != 1 || !strings.Contains(evals[0], "el.select()") ||
				!strings.Contains(evals[0], "setSelectionRange") ||
				!strings.Contains(evals[0], "execCommand('selectAll'") {
				t.Fatalf(
					"hotkey %v: expected selectAll JS fallback covering number input, textarea, and contentEditable; got %v",
					tc.keys,
					evals,
				)
			}
		} else if len(evals) != 0 {
			t.Fatalf("hotkey %v: unexpected Runtime.evaluate calls: %v", tc.keys, evals)
		}
	}

	// Plain non-shortcut keypress still sends keyDown with text and no editing commands.
	mu.Lock()
	keyEvents = nil
	mu.Unlock()
	if err := h.dispatchKeyCombo(ctx, "a", nil); err != nil {
		t.Fatalf("dispatchKeyCombo(a): %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(keyEvents) != 2 || keyEvents[0].typ != "keyDown" || keyEvents[0].text != "a" ||
		len(keyEvents[0].commands) != 0 {
		t.Fatalf("plain key 'a' unexpected events: %+v", keyEvents)
	}
}

func TestCDPKeepaliveAndTransparentReconnectOnBrokenPipe(t *testing.T) {
	t.Parallel()
	var (
		connNum            atomic.Int32
		pageEnableCount    atomic.Int32
		runtimeEnableCount atomic.Int32
		evalSecondConn     atomic.Int32
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = c.CloseNow() }()
		n := connNum.Add(1)
		ctx := r.Context()
		if n == 1 {
			// Immediately sever connection #1 on first read to simulate broken pipe / EOF.
			_, _, _ = c.Read(ctx)
			_ = c.CloseNow()
			return
		}
		for {
			_, data, err := c.Read(ctx)
			if err != nil {
				return
			}
			var req struct {
				ID     int64  `json:"id"`
				Method string `json:"method"`
			}
			if json.Unmarshal(data, &req) != nil {
				continue
			}
			if req.Method == "Page.enable" {
				pageEnableCount.Add(1)
			}
			if req.Method == "Runtime.enable" {
				runtimeEnableCount.Add(1)
			}
			if req.Method == "Runtime.evaluate" {
				evalSecondConn.Add(1)
			}
			_ = writeJSON(
				ctx,
				c,
				map[string]any{
					"id":     req.ID,
					"result": map[string]any{"result": map[string]any{"value": "ok-after-reconnect"}},
				},
			)
		}
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	conn1, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("dial conn1: %v", err)
	}
	h := &Host{
		cfg:             Config{Width: 640, Height: 360},
		cdpPageWS:       wsURL,
		cdpPingInterval: 25 * time.Millisecond,
		cdpConn:         conn1,
		cdpDone:         make(chan struct{}),
		cdpStopCh:       make(chan struct{}),
	}
	go h.cdpReadLoopFor(conn1, h.cdpDone)
	go h.cdpKeepaliveLoop()
	defer func() { _ = h.Close() }()

	val, err := h.Eval(ctx, "'ok-after-reconnect'")
	if err != nil {
		t.Fatalf("expected Eval to transparently reconnect after broken pipe, got err=%v", err)
	}
	if val != "ok-after-reconnect" {
		t.Fatalf("Eval = %v, want ok-after-reconnect", val)
	}
	if connNum.Load() < 2 {
		t.Fatalf("expected at least 2 CDP websocket connections (initial + reconnect), got %d", connNum.Load())
	}
	if pageEnableCount.Load() < 1 || evalSecondConn.Load() < 1 {
		t.Fatalf(
			"expected Page re-enabled and Eval served on connection #2, pageEnable=%d eval=%d",
			pageEnableCount.Load(),
			evalSecondConn.Load(),
		)
	}
	if runtimeEnableCount.Load() != 0 {
		t.Fatalf(
			"Runtime.enable must not be called on reconnect (replays buffered >16 MiB console messages), got %d",
			runtimeEnableCount.Load(),
		)
	}
}

func TestCDPRealChromeSelectAllNumberInputAndTextarea(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real headless Chrome CDP test in -short mode")
	}
	if _, err := FindChrome(""); err != nil {
		t.Skipf("Chrome not available: %v", err)
	}
	pageSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, `<!doctype html><html><body style="margin:0;padding:20px">
			<input id="num" type="number" value="1" style="position:absolute;left:40px;top:40px;width:200px;height:40px" />
			<textarea id="ta" style="position:absolute;left:40px;top:120px;width:300px;height:80px">old line 1&#10;old line 2</textarea>
			<div id="ce" contenteditable="true" style="position:absolute;left:40px;top:240px;width:300px;height:60px;border:1px solid #000">old editable text</div>
		</body></html>`)
	}))
	defer pageSrv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	h, err := Launch(ctx, Config{Width: 640, Height: 360})
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	defer func() { _ = h.Close() }()

	if err := h.Navigate(ctx, pageSrv.URL); err != nil {
		t.Fatalf("Navigate: %v", err)
	}

	// 1. <input type="number" value="1"> -> cmd+a -> BackSpace -> type_text("3") MUST yield "3" (NOT "13").
	if _, err := h.Eval(ctx, `document.getElementById('num').focus()`); err != nil {
		t.Fatalf("focus num: %v", err)
	}
	for _, cmd := range []protocol.ActionCommand{
		{ID: "n1", Kind: protocol.ActionHotkey, SkipVisualVerify: true, Args: map[string]any{"keys": []string{"cmd", "a"}}},
		{ID: "n2", Kind: protocol.ActionPressKey, SkipVisualVerify: true, Args: map[string]any{"key": "BackSpace"}},
		{ID: "n3", Kind: protocol.ActionTypeText, SkipVisualVerify: true, Args: map[string]any{"text": "3"}},
	} {
		if _, err := h.ExecuteActionAck(ctx, cmd); err != nil {
			t.Fatalf("num %s: %v", cmd.ID, err)
		}
	}
	gotNum, err := h.Eval(ctx, `document.getElementById('num').value`)
	if err != nil || gotNum != "3" {
		t.Fatalf("<input type=number> after cmd+a + BackSpace + type(3) = %q (err=%v), want \"3\"", gotNum, err)
	}

	// 2. <textarea> -> cmd+a -> BackSpace -> type_text("new code") MUST replace all lines cleanly.
	if _, err := h.Eval(ctx, `document.getElementById('ta').focus()`); err != nil {
		t.Fatalf("focus ta: %v", err)
	}
	for _, cmd := range []protocol.ActionCommand{
		{ID: "t1", Kind: protocol.ActionHotkey, SkipVisualVerify: true, Args: map[string]any{"keys": []string{"cmd", "a"}}},
		{ID: "t2", Kind: protocol.ActionPressKey, SkipVisualVerify: true, Args: map[string]any{"key": "BackSpace"}},
		{ID: "t3", Kind: protocol.ActionTypeText, SkipVisualVerify: true, Args: map[string]any{"text": "new code"}},
	} {
		if _, err := h.ExecuteActionAck(ctx, cmd); err != nil {
			t.Fatalf("ta %s: %v", cmd.ID, err)
		}
	}
	gotTA, err := h.Eval(ctx, `document.getElementById('ta').value`)
	if err != nil || gotTA != "new code" {
		t.Fatalf("<textarea> after cmd+a + BackSpace + type(new code) = %q (err=%v), want \"new code\"", gotTA, err)
	}

	// 3. contentEditable -> cmd+a -> BackSpace -> type_text("fresh") MUST replace all text cleanly.
	if _, err := h.Eval(ctx, `document.getElementById('ce').focus()`); err != nil {
		t.Fatalf("focus ce: %v", err)
	}
	for _, cmd := range []protocol.ActionCommand{
		{ID: "c1", Kind: protocol.ActionHotkey, SkipVisualVerify: true, Args: map[string]any{"keys": []string{"cmd", "a"}}},
		{ID: "c2", Kind: protocol.ActionPressKey, SkipVisualVerify: true, Args: map[string]any{"key": "BackSpace"}},
		{ID: "c3", Kind: protocol.ActionTypeText, SkipVisualVerify: true, Args: map[string]any{"text": "fresh"}},
	} {
		if _, err := h.ExecuteActionAck(ctx, cmd); err != nil {
			t.Fatalf("ce %s: %v", cmd.ID, err)
		}
	}
	gotCE, err := h.Eval(ctx, `document.getElementById('ce').textContent`)
	if err != nil || gotCE != "fresh" {
		t.Fatalf("contentEditable after cmd+a + BackSpace + type(fresh) = %q (err=%v), want \"fresh\"", gotCE, err)
	}
}

func TestShouldUseNoSandbox(t *testing.T) {
	t.Parallel()
	if !shouldUseNoSandbox("linux", 0, "") {
		t.Fatal("expected --no-sandbox on linux root (euid=0)")
	}
	if shouldUseNoSandbox("linux", 1000, "") {
		t.Fatal("did not expect --no-sandbox on non-root linux without env override")
	}
	if shouldUseNoSandbox("darwin", 0, "") {
		t.Fatal("did not expect --no-sandbox on darwin without env override")
	}
	if !shouldUseNoSandbox("linux", 1000, "1") || !shouldUseNoSandbox("darwin", 501, "true") {
		t.Fatal("expected --no-sandbox when ADK_COMPUTER_USE_CHROME_NO_SANDBOX is 1/true")
	}
	if shouldUseNoSandbox("linux", 0, "0") || shouldUseNoSandbox("linux", 0, "false") {
		t.Fatal("expected explicit 0/false env override to disable --no-sandbox")
	}
}

func TestCDPDragMouseButtonsAndSmoothSteps(t *testing.T) {
	t.Parallel()
	type mouseEvt struct {
		typ        string
		button     string
		buttons    int
		clickCount int
		x, y       float64
	}
	var (
		mu     sync.Mutex
		events []mouseEvt
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = c.CloseNow() }()
		ctx := r.Context()
		for {
			_, data, err := c.Read(ctx)
			if err != nil {
				return
			}
			var req struct {
				ID     int64          `json:"id"`
				Method string         `json:"method"`
				Params map[string]any `json:"params"`
			}
			if json.Unmarshal(data, &req) != nil {
				continue
			}
			if req.Method == "Input.dispatchMouseEvent" {
				ev := mouseEvt{
					typ:    fmt.Sprint(req.Params["type"]),
					button: fmt.Sprint(req.Params["button"]),
				}
				if b, ok := req.Params["buttons"].(float64); ok {
					ev.buttons = int(b)
				}
				if cc, ok := req.Params["clickCount"].(float64); ok {
					ev.clickCount = int(cc)
				}
				if x, ok := req.Params["x"].(float64); ok {
					ev.x = x
				}
				if y, ok := req.Params["y"].(float64); ok {
					ev.y = y
				}
				mu.Lock()
				events = append(events, ev)
				mu.Unlock()
			}
			_ = writeJSON(ctx, c, map[string]any{"id": req.ID, "result": map[string]any{}})
		}
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cdpConn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial mock CDP: %v", err)
	}
	defer func() { _ = cdpConn.CloseNow() }()

	h := &Host{
		cfg:     Config{Width: 1000, Height: 1000},
		cdpConn: cdpConn,
		cdpDone: make(chan struct{}),
	}
	go h.cdpReadLoop()

	ack, err := h.ExecuteActionAck(ctx, protocol.ActionCommand{
		ID:               "drag-1",
		Kind:             protocol.ActionDrag,
		Speed:            protocol.ActionSpeedFast,
		SkipVisualVerify: true,
		Args:             map[string]any{"x": 100, "y": 200, "to_x": 800, "to_y": 600},
	})
	if err != nil || !ack.OK {
		t.Fatalf("drag failed: ack=%+v err=%v", ack, err)
	}

	mu.Lock()
	dragEvents := append([]mouseEvt(nil), events...)
	events = nil
	mu.Unlock()

	// Expect: initial mouseMoved (none,0), mousePressed (left,1), 8..12 intermediate mouseMoved (left,1), mouseReleased (left,0).
	if len(dragEvents) < 11 {
		t.Fatalf("expected >= 11 mouse events for drag, got %d: %+v", len(dragEvents), dragEvents)
	}
	if dragEvents[0].typ != "mouseMoved" || dragEvents[0].button != "none" || dragEvents[0].buttons != 0 {
		t.Fatalf("initial move = %+v, want mouseMoved button=none buttons=0", dragEvents[0])
	}
	if dragEvents[1].typ != "mousePressed" || dragEvents[1].button != "left" || dragEvents[1].buttons != 1 ||
		dragEvents[1].clickCount != 1 {
		t.Fatalf("press = %+v, want mousePressed button=left buttons=1 clickCount=1", dragEvents[1])
	}
	mid := dragEvents[2 : len(dragEvents)-1]
	if len(mid) < 8 || len(mid) > 12 {
		t.Fatalf("expected 8..12 intermediate drag mouseMoved events, got %d", len(mid))
	}
	for i, ev := range mid {
		if ev.typ != "mouseMoved" || ev.button != "left" || ev.buttons != 1 {
			t.Fatalf("drag step %d = %+v, want mouseMoved button=left buttons=1", i, ev)
		}
		if i > 0 && (ev.x < mid[i-1].x || ev.y < mid[i-1].y) {
			t.Fatalf("drag steps not monotonic: step %d (%v,%v) after (%v,%v)", i, ev.x, ev.y, mid[i-1].x, mid[i-1].y)
		}
	}
	last := dragEvents[len(dragEvents)-1]
	if last.typ != "mouseReleased" || last.button != "left" || last.buttons != 0 || last.clickCount != 1 {
		t.Fatalf("release = %+v, want mouseReleased button=left buttons=0 clickCount=1", last)
	}
	if mid[len(mid)-1].x != last.x || mid[len(mid)-1].y != last.y {
		t.Fatalf("final drag move (%v,%v) != release (%v,%v)", mid[len(mid)-1].x, mid[len(mid)-1].y, last.x, last.y)
	}

	// Verify right-click sets buttons=2 on mousePressed and buttons=0 on mouseReleased.
	if _, err := h.ExecuteActionAck(ctx, protocol.ActionCommand{
		ID:               "rclick-1",
		Kind:             protocol.ActionRightClick,
		Speed:            protocol.ActionSpeedFast,
		SkipVisualVerify: true,
		Args:             map[string]any{"x": 500, "y": 500},
	}); err != nil {
		t.Fatalf("right_click failed: %v", err)
	}
	mu.Lock()
	rcEvents := append([]mouseEvt(nil), events...)
	mu.Unlock()
	if len(rcEvents) != 3 {
		t.Fatalf("expected 3 events for right_click, got %+v", rcEvents)
	}
	if rcEvents[1].typ != "mousePressed" || rcEvents[1].button != "right" || rcEvents[1].buttons != 2 {
		t.Fatalf("right_click press = %+v, want button=right buttons=2", rcEvents[1])
	}
	if rcEvents[2].typ != "mouseReleased" || rcEvents[2].button != "right" || rcEvents[2].buttons != 0 {
		t.Fatalf("right_click release = %+v, want button=right buttons=0", rcEvents[2])
	}
}

func TestCDPHotkeyModifiersSuppressTextAndSplitCombinedStrings(t *testing.T) {
	t.Parallel()
	type keyEvt struct {
		typ            string
		key            string
		code           string
		vk             int
		modifiers      int
		hasText        bool
		text           string
		hasUnmodText   bool
		unmodifiedText string
		commands       []string
	}
	var (
		mu        sync.Mutex
		keyEvents []keyEvt
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = c.CloseNow() }()
		ctx := r.Context()
		for {
			_, data, err := c.Read(ctx)
			if err != nil {
				return
			}
			var req struct {
				ID     int64          `json:"id"`
				Method string         `json:"method"`
				Params map[string]any `json:"params"`
			}
			if json.Unmarshal(data, &req) != nil {
				continue
			}
			if req.Method == "Input.dispatchKeyEvent" {
				ev := keyEvt{
					typ:  fmt.Sprint(req.Params["type"]),
					key:  fmt.Sprint(req.Params["key"]),
					code: fmt.Sprint(req.Params["code"]),
				}
				if vk, ok := req.Params["windowsVirtualKeyCode"].(float64); ok {
					ev.vk = int(vk)
				}
				if mod, ok := req.Params["modifiers"].(float64); ok {
					ev.modifiers = int(mod)
				}
				if txt, ok := req.Params["text"].(string); ok {
					ev.hasText = true
					ev.text = txt
				}
				if utxt, ok := req.Params["unmodifiedText"].(string); ok {
					ev.hasUnmodText = true
					ev.unmodifiedText = utxt
				}
				if rawCmds, ok := req.Params["commands"].([]any); ok {
					for _, rc := range rawCmds {
						ev.commands = append(ev.commands, fmt.Sprint(rc))
					}
				}
				mu.Lock()
				keyEvents = append(keyEvents, ev)
				mu.Unlock()
			}
			_ = writeJSON(
				ctx,
				c,
				map[string]any{"id": req.ID, "result": map[string]any{"result": map[string]any{"value": true}}},
			)
		}
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cdpConn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial mock CDP: %v", err)
	}
	defer func() { _ = cdpConn.CloseNow() }()

	h := &Host{
		cfg:     Config{Width: 640, Height: 360},
		cdpConn: cdpConn,
		cdpDone: make(chan struct{}),
	}
	go h.cdpReadLoop()

	// H5: Ctrl / Meta / Alt combos MUST NOT set text or unmodifiedText.
	noTextCases := []struct {
		name    string
		args    map[string]any
		wantKey string
		wantMod int
	}{
		{name: "ctrl+s", args: map[string]any{"keys": []string{"ctrl", "s"}}, wantKey: "s", wantMod: 2},
		{name: "cmd+k", args: map[string]any{"keys": []string{"cmd", "k"}}, wantKey: "k", wantMod: 4},
		{name: "alt+f", args: map[string]any{"keys": []string{"alt", "f"}}, wantKey: "f", wantMod: 1},
		{name: "ctrl+shift+p", args: map[string]any{"keys": []string{"ctrl", "shift", "p"}}, wantKey: "p", wantMod: 10},
		{name: "ctrl+enter", args: map[string]any{"keys": []string{"ctrl", "Enter"}}, wantKey: "Enter", wantMod: 2},
		// M8: combined "+" strings split properly.
		{
			name:    "combined-ctrl+shift+k",
			args:    map[string]any{"keys": []string{"ctrl+shift+k"}},
			wantKey: "k",
			wantMod: 10,
		},
		{name: "combined-cmd++", args: map[string]any{"keys": []string{"cmd++"}}, wantKey: "+", wantMod: 4},
		{name: "combined-string-ctrl+f", args: map[string]any{"keys": "ctrl+f"}, wantKey: "f", wantMod: 2},
	}
	for _, tc := range noTextCases {
		mu.Lock()
		keyEvents = nil
		mu.Unlock()
		if _, err := h.ExecuteActionAck(ctx, protocol.ActionCommand{
			ID:               "nt-" + tc.name,
			Kind:             protocol.ActionHotkey,
			SkipVisualVerify: true,
			Args:             tc.args,
		}); err != nil {
			t.Fatalf("%s failed: %v", tc.name, err)
		}
		mu.Lock()
		evts := append([]keyEvt(nil), keyEvents...)
		mu.Unlock()
		if len(evts) != 2 {
			t.Fatalf("%s: expected 2 events, got %+v", tc.name, evts)
		}
		down := evts[0]
		if down.key != tc.wantKey || down.modifiers != tc.wantMod {
			t.Fatalf(
				"%s: got key=%q mod=%d, want key=%q mod=%d",
				tc.name,
				down.key,
				down.modifiers,
				tc.wantKey,
				tc.wantMod,
			)
		}
		if down.hasText || down.hasUnmodText {
			t.Fatalf("%s: modifier hotkey MUST NOT set text/unmodifiedText, got %+v", tc.name, down)
		}
	}

	// M8: ["cmd+a"] splits to ["cmd", "a"] and triggers selectAll command.
	mu.Lock()
	keyEvents = nil
	mu.Unlock()
	if _, err := h.ExecuteActionAck(ctx, protocol.ActionCommand{
		ID:               "combined-cmd+a",
		Kind:             protocol.ActionHotkey,
		SkipVisualVerify: true,
		Args:             map[string]any{"keys": []string{"cmd+a"}},
	}); err != nil {
		t.Fatalf("combined cmd+a failed: %v", err)
	}
	mu.Lock()
	evts := append([]keyEvt(nil), keyEvents...)
	mu.Unlock()
	if len(evts) != 2 || evts[0].key != "a" || evts[0].modifiers != 4 || len(evts[0].commands) != 1 ||
		evts[0].commands[0] != "selectAll" ||
		evts[0].hasText {
		t.Fatalf("combined cmd+a unexpected events: %+v", evts)
	}

	// Shift-only hotkey (modMask=8) DOES set text and unmodifiedText.
	mu.Lock()
	keyEvents = nil
	mu.Unlock()
	if _, err := h.ExecuteActionAck(ctx, protocol.ActionCommand{
		ID:               "shift-enter",
		Kind:             protocol.ActionHotkey,
		SkipVisualVerify: true,
		Args:             map[string]any{"keys": []string{"shift+Enter"}},
	}); err != nil {
		t.Fatalf("shift+Enter failed: %v", err)
	}
	mu.Lock()
	evts = append([]keyEvt(nil), keyEvents...)
	mu.Unlock()
	if len(evts) != 2 || evts[0].modifiers != 8 || evts[0].text != "\r" || evts[0].unmodifiedText != "\r" {
		t.Fatalf("shift+Enter unexpected events: %+v", evts)
	}
}

func TestCDPMapKeyNavigationFunctionAndPunctuation(t *testing.T) {
	t.Parallel()
	cases := []struct {
		in       string
		wantKey  string
		wantCode string
		wantVK   int
	}{
		{"Home", "Home", "Home", 36},
		{"End", "End", "End", 35},
		{"PageUp", "PageUp", "PageUp", 33},
		{"page_up", "PageUp", "PageUp", 33},
		{"PageDown", "PageDown", "PageDown", 34},
		{"pgdn", "PageDown", "PageDown", 34},
		{"Insert", "Insert", "Insert", 45},
		{" ", " ", "Space", 32},
		{"space", " ", "Space", 32},
		{"F1", "F1", "F1", 112},
		{"f2", "F2", "F2", 113},
		{"F5", "F5", "F5", 116},
		{"F10", "F10", "F10", 121},
		{"F12", "F12", "F12", 123},
		{"[", "[", "BracketLeft", 219},
		{"]", "]", "BracketRight", 221},
		{"\\", "\\", "Backslash", 220},
		{";", ";", "Semicolon", 186},
		{"'", "'", "Quote", 222},
		{",", ",", "Comma", 188},
		{".", ".", "Period", 190},
		{"/", "/", "Slash", 191},
		{"`", "`", "Backquote", 192},
		{"+", "+", "Equal", 187},
		{"_", "_", "Minus", 189},
		{"!", "!", "Digit1", 49},
		{"@", "@", "Digit2", 50},
		{")", ")", "Digit0", 48},
		{":", ":", "Semicolon", 186},
		{"?", "?", "Slash", 191},
		{"~", "~", "Backquote", 192},
	}
	for _, tc := range cases {
		k, code, vk := mapCDPKey(tc.in)
		if k != tc.wantKey || code != tc.wantCode || vk != tc.wantVK {
			t.Errorf("mapCDPKey(%q) = (%q, %q, %d), want (%q, %q, %d)",
				tc.in, k, code, vk, tc.wantKey, tc.wantCode, tc.wantVK)
		}
	}
}

func TestCDPTypeTextShortASCIIKeyEventsVsInsertText(t *testing.T) {
	t.Parallel()
	type keyEvt struct {
		typ            string
		key            string
		code           string
		vk             int
		modifiers      int
		text           string
		unmodifiedText string
	}
	var (
		mu         sync.Mutex
		keyEvents  []keyEvt
		insertText []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = c.CloseNow() }()
		ctx := r.Context()
		for {
			_, data, err := c.Read(ctx)
			if err != nil {
				return
			}
			var req struct {
				ID     int64          `json:"id"`
				Method string         `json:"method"`
				Params map[string]any `json:"params"`
			}
			if json.Unmarshal(data, &req) != nil {
				continue
			}
			var result any = map[string]any{}
			switch req.Method {
			case "Runtime.evaluate":
				result = map[string]any{"result": map[string]any{"value": map[string]any{"tag": "CANVAS"}}}
			case "Input.dispatchKeyEvent":
				ev := keyEvt{
					typ:  fmt.Sprint(req.Params["type"]),
					key:  fmt.Sprint(req.Params["key"]),
					code: fmt.Sprint(req.Params["code"]),
				}
				if vk, ok := req.Params["windowsVirtualKeyCode"].(float64); ok {
					ev.vk = int(vk)
				}
				if m, ok := req.Params["modifiers"].(float64); ok {
					ev.modifiers = int(m)
				}
				if txt, ok := req.Params["text"].(string); ok {
					ev.text = txt
				}
				if utxt, ok := req.Params["unmodifiedText"].(string); ok {
					ev.unmodifiedText = utxt
				}
				mu.Lock()
				keyEvents = append(keyEvents, ev)
				mu.Unlock()
			case "Input.insertText":
				mu.Lock()
				if txt, ok := req.Params["text"].(string); ok {
					insertText = append(insertText, txt)
				}
				mu.Unlock()
			}
			_ = writeJSON(ctx, c, map[string]any{"id": req.ID, "result": result})
		}
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cdpConn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial mock CDP: %v", err)
	}
	defer func() { _ = cdpConn.CloseNow() }()

	h := &Host{
		cfg:     Config{Width: 640, Height: 360},
		cdpConn: cdpConn,
		cdpDone: make(chan struct{}),
	}
	go h.cdpReadLoop()

	// 1. Short printable ASCII ("Hi !") -> keyDown+keyUp per char, 0 insertText.
	shortText := "Hi !"
	if _, err := h.ExecuteActionAck(ctx, protocol.ActionCommand{
		ID:               "type-short-ascii",
		Kind:             protocol.ActionTypeText,
		Speed:            protocol.ActionSpeedFast,
		SkipVisualVerify: true,
		Args:             map[string]any{"text": shortText},
	}); err != nil {
		t.Fatalf("short ASCII type_text failed: %v", err)
	}
	mu.Lock()
	evts := append([]keyEvt(nil), keyEvents...)
	ins := append([]string(nil), insertText...)
	keyEvents = nil
	insertText = nil
	mu.Unlock()
	if len(ins) != 0 {
		t.Fatalf("expected 0 insertText calls for short ASCII, got %v", ins)
	}
	if len(evts) != len(shortText)*2 {
		t.Fatalf("expected %d key events, got %d: %+v", len(shortText)*2, len(evts), evts)
	}
	// Check 'H' (shifted), ' ', '!' (shifted).
	if evts[0].typ != "keyDown" || evts[0].key != "H" || evts[0].code != "KeyH" || evts[0].modifiers != 8 ||
		evts[0].text != "H" ||
		evts[0].unmodifiedText != "H" {
		t.Fatalf("first char keyDown = %+v", evts[0])
	}
	if evts[1].typ != "keyUp" || evts[1].key != "H" {
		t.Fatalf("first char keyUp = %+v", evts[1])
	}
	if evts[4].typ != "keyDown" || evts[4].key != " " || evts[4].code != "Space" || evts[4].vk != 32 ||
		evts[4].text != " " {
		t.Fatalf("space keyDown = %+v", evts[4])
	}
	if evts[6].typ != "keyDown" || evts[6].key != "!" || evts[6].code != "Digit1" || evts[6].modifiers != 8 ||
		evts[6].text != "!" {
		t.Fatalf("bang keyDown = %+v", evts[6])
	}

	// 2. Non-ASCII ("café") -> Input.insertText, 0 dispatchKeyEvent.
	if _, err := h.ExecuteActionAck(ctx, protocol.ActionCommand{
		ID:               "type-unicode",
		Kind:             protocol.ActionTypeText,
		Speed:            protocol.ActionSpeedFast,
		SkipVisualVerify: true,
		Args:             map[string]any{"text": "café"},
	}); err != nil {
		t.Fatalf("unicode type_text failed: %v", err)
	}
	mu.Lock()
	evts = append([]keyEvt(nil), keyEvents...)
	ins = append([]string(nil), insertText...)
	keyEvents = nil
	insertText = nil
	mu.Unlock()
	if len(evts) != 0 || len(ins) != 1 || ins[0] != "café" {
		t.Fatalf("unicode type_text: evts=%+v ins=%v", evts, ins)
	}

	// 3. Long printable ASCII (>64 chars) -> Input.insertText, 0 dispatchKeyEvent.
	longASCII := strings.Repeat("a", 65)
	if _, err := h.ExecuteActionAck(ctx, protocol.ActionCommand{
		ID:               "type-long-ascii",
		Kind:             protocol.ActionTypeText,
		Speed:            protocol.ActionSpeedFast,
		SkipVisualVerify: true,
		Args:             map[string]any{"text": longASCII},
	}); err != nil {
		t.Fatalf("long ASCII type_text failed: %v", err)
	}
	mu.Lock()
	evts = append([]keyEvt(nil), keyEvents...)
	ins = append([]string(nil), insertText...)
	mu.Unlock()
	if len(evts) != 0 || len(ins) != 1 || ins[0] != longASCII {
		t.Fatalf("long ASCII type_text: evts=%+v ins=%v", evts, ins)
	}
}

func TestCDPScrollHorizontalDXFallback(t *testing.T) {
	t.Parallel()
	type wheelEvt struct {
		deltaX int
		deltaY int
	}
	var (
		mu     sync.Mutex
		wheels []wheelEvt
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = c.CloseNow() }()
		ctx := r.Context()
		for {
			_, data, err := c.Read(ctx)
			if err != nil {
				return
			}
			var req struct {
				ID     int64          `json:"id"`
				Method string         `json:"method"`
				Params map[string]any `json:"params"`
			}
			if json.Unmarshal(data, &req) != nil {
				continue
			}
			if req.Method == "Input.dispatchMouseEvent" && req.Params["type"] == "mouseWheel" {
				var ev wheelEvt
				if dx, ok := req.Params["deltaX"].(float64); ok {
					ev.deltaX = int(dx)
				}
				if dy, ok := req.Params["deltaY"].(float64); ok {
					ev.deltaY = int(dy)
				}
				mu.Lock()
				wheels = append(wheels, ev)
				mu.Unlock()
			}
			_ = writeJSON(ctx, c, map[string]any{"id": req.ID, "result": map[string]any{}})
		}
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cdpConn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial mock CDP: %v", err)
	}
	defer func() { _ = cdpConn.CloseNow() }()

	h := &Host{
		cfg:     Config{Width: 640, Height: 360},
		cdpConn: cdpConn,
		cdpDone: make(chan struct{}),
	}
	go h.cdpReadLoop()

	if _, err := h.ExecuteActionAck(ctx, protocol.ActionCommand{
		ID:               "scroll-dx",
		Kind:             protocol.ActionScroll,
		SkipVisualVerify: true,
		Args:             map[string]any{"dx": -120, "dy": 80},
	}); err != nil {
		t.Fatalf("scroll dx failed: %v", err)
	}
	if _, err := h.ExecuteActionAck(ctx, protocol.ActionCommand{
		ID:               "scroll-delta-x",
		Kind:             protocol.ActionScroll,
		SkipVisualVerify: true,
		Args:             map[string]any{"delta_x": 60, "dx": -120, "delta_y": 40},
	}); err != nil {
		t.Fatalf("scroll delta_x failed: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(wheels) != 2 {
		t.Fatalf("expected 2 mouseWheel events, got %+v", wheels)
	}
	if wheels[0].deltaX != -120 || wheels[0].deltaY != 80 {
		t.Fatalf("dx fallback = %+v, want deltaX=-120 deltaY=80", wheels[0])
	}
	if wheels[1].deltaX != 60 || wheels[1].deltaY != 40 {
		t.Fatalf("delta_x precedence = %+v, want deltaX=60 deltaY=40", wheels[1])
	}
}

func TestCDPCallCDPDoesNotRetryInputAfterConnectionDrop(t *testing.T) {
	t.Parallel()
	var (
		connNum    atomic.Int32
		inputCalls atomic.Int32
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = c.CloseNow() }()
		n := connNum.Add(1)
		ctx := r.Context()
		for {
			_, data, err := c.Read(ctx)
			if err != nil {
				return
			}
			var req struct {
				ID     int64  `json:"id"`
				Method string `json:"method"`
			}
			if json.Unmarshal(data, &req) != nil {
				continue
			}
			if strings.HasPrefix(req.Method, "Input.") {
				inputCalls.Add(1)
				if n == 1 {
					// Drop socket mid-call after receiving Input.* so a retry would double-fire.
					_ = c.CloseNow()
					return
				}
			}
			_ = writeJSON(ctx, c, map[string]any{"id": req.ID, "result": map[string]any{}})
		}
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	conn1, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("dial conn1: %v", err)
	}
	h := &Host{
		cfg:       Config{Width: 640, Height: 360},
		cdpPageWS: wsURL,
		cdpConn:   conn1,
		cdpDone:   make(chan struct{}),
		cdpStopCh: make(chan struct{}),
	}
	go h.cdpReadLoopFor(conn1, h.cdpDone)
	defer func() { _ = h.Close() }()

	_, err = h.callCDP(ctx, "Input.dispatchMouseEvent", map[string]any{
		"type": "mousePressed", "x": 10, "y": 10, "button": "left", "buttons": 1, "clickCount": 1,
	})
	if err == nil {
		t.Fatal("expected broken connection error for Input.dispatchMouseEvent without retry")
	}
	if got := inputCalls.Load(); got != 1 {
		t.Fatalf("expected Input.dispatchMouseEvent called exactly once (no retry), got %d", got)
	}
	if got := connNum.Load(); got != 1 {
		t.Fatalf("expected no reconnect retry on Input.* call, got %d connections", got)
	}
}

func TestClassifyDOMElementCrossOriginFrameFailsClosed(t *testing.T) {
	t.Parallel()
	got := ClassifyDOMElement(DOMElementInfo{
		Tag:              "IFRAME",
		Title:            "Stripe Card Input",
		CrossOriginFrame: true,
	})
	if !got.SecureInput {
		t.Fatalf("expected cross-origin iframe to fail closed with SecureInput=true, got %+v", got)
	}
}

func TestCDPRealChromeShadowDOMCrossOriginIframeDragAndKeydownType(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real headless Chrome CDP test in -short mode")
	}
	if _, err := FindChrome(""); err != nil {
		t.Skipf("Chrome not available: %v", err)
	}

	// Second server on a different port => genuine cross-origin iframe!
	crossSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, `<!doctype html><html><body style="margin:0">
			<input id="xorigin-in" type="password" style="width:180px;height:30px" />
		</body></html>`)
	}))
	defer crossSrv.Close()

	mainSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		if r.URL.Path == "/same-origin-frame" {
			_, _ = io.WriteString(w, `<!doctype html><html><body style="margin:0">
				<input id="so-pw" type="password" aria-label="Frame Password" style="position:absolute;left:0;top:0;width:180px;height:30px" />
			</body></html>`)
			return
		}
		_, _ = fmt.Fprintf(w, `<!doctype html><html><body style="margin:0;padding:0">
			<div id="shadow-host" style="position:absolute;left:20px;top:20px;width:200px;height:40px"></div>
			<iframe id="same-frame" src="/same-origin-frame" style="position:absolute;left:20px;top:80px;width:200px;height:40px;border:0"></iframe>
			<iframe id="cross-frame" src="%s" style="position:absolute;left:20px;top:140px;width:200px;height:40px;border:0"></iframe>
			<input id="hotkey-in" type="text" value="" style="position:absolute;left:260px;top:20px;width:200px;height:36px" />
			<div id="console-box" tabindex="0" style="position:absolute;left:260px;top:80px;width:200px;height:40px;border:1px solid #333"></div>
			<div id="drag-src" draggable="true" style="position:absolute;left:260px;top:150px;width:80px;height:40px;background:#48f">Drag</div>
			<div id="drag-dst" style="position:absolute;left:440px;top:150px;width:120px;height:60px;background:#ccc">Drop</div>
			<script>
				const host = document.getElementById('shadow-host');
				const sr = host.attachShadow({mode: 'open'});
				sr.innerHTML = '<input id="sh-pw" type="password" aria-label="Shadow Secret" style="width:180px;height:32px" />';

				window.__hotkeySeen = [];
				document.getElementById('hotkey-in').addEventListener('keydown', (e) => {
					if (e.ctrlKey && e.key.toLowerCase() === 's') {
						e.preventDefault();
						window.__hotkeySeen.push('ctrl+s');
					}
				});

				window.__consoleKeys = [];
				document.getElementById('console-box').addEventListener('keydown', (e) => {
					window.__consoleKeys.push(e.key);
				});

				window.__dragEvents = { start: false, over: false, drop: false, pointerButtons: [] };
				const src = document.getElementById('drag-src');
				const dst = document.getElementById('drag-dst');
				src.addEventListener('dragstart', (e) => {
					window.__dragEvents.start = true;
					e.dataTransfer.setData('text/plain', 'payload');
				});
				dst.addEventListener('dragover', (e) => {
					e.preventDefault();
					window.__dragEvents.over = true;
				});
				dst.addEventListener('drop', (e) => {
					e.preventDefault();
					window.__dragEvents.drop = (e.dataTransfer.getData('text/plain') === 'payload');
				});
				document.addEventListener('mousemove', (e) => {
					if (e.buttons) window.__dragEvents.pointerButtons.push(e.buttons);
				});
			</script>
		</body></html>`, crossSrv.URL)
	}))
	defer mainSrv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	h, err := Launch(ctx, Config{Width: 640, Height: 360})
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	defer func() { _ = h.Close() }()

	if err := h.Navigate(ctx, mainSrv.URL); err != nil {
		t.Fatalf("Navigate: %v", err)
	}

	// 1. Shadow DOM password input pierced by InspectElementAt and InspectFocusedElement.
	axShadowAt, err := h.InspectElementAt(ctx, 100*1000/640, 36*1000/360)
	if err != nil || axShadowAt.Role != "AXSecureTextField" || !axShadowAt.SecureInput {
		t.Fatalf(
			"InspectElementAt shadow password = (%+v, %v), want AXSecureTextField + SecureInput=true",
			axShadowAt,
			err,
		)
	}
	if _, err := h.Eval(
		ctx,
		`document.getElementById('shadow-host').shadowRoot.getElementById('sh-pw').focus()`,
	); err != nil {
		t.Fatalf("focus shadow pw: %v", err)
	}
	axShadowFocus, err := h.InspectFocusedElement(ctx)
	if err != nil || axShadowFocus.Role != "AXSecureTextField" || !axShadowFocus.SecureInput {
		t.Fatalf(
			"InspectFocusedElement shadow password = (%+v, %v), want AXSecureTextField + SecureInput=true",
			axShadowFocus,
			err,
		)
	}

	// 2. Same-origin iframe password input pierced by InspectFocusedElement and InspectElementAt.
	axSameAt, err := h.InspectElementAt(ctx, 100*1000/640, 95*1000/360)
	if err != nil || axSameAt.Role != "AXSecureTextField" || !axSameAt.SecureInput {
		t.Fatalf(
			"InspectElementAt same-origin iframe password = (%+v, %v), want AXSecureTextField + SecureInput=true",
			axSameAt,
			err,
		)
	}
	if _, err := h.Eval(
		ctx,
		`document.getElementById('same-frame').contentDocument.getElementById('so-pw').focus()`,
	); err != nil {
		t.Fatalf("focus same-origin iframe pw: %v", err)
	}
	axSameFocus, err := h.InspectFocusedElement(ctx)
	if err != nil || axSameFocus.Role != "AXSecureTextField" || !axSameFocus.SecureInput {
		t.Fatalf(
			"InspectFocusedElement same-origin iframe password = (%+v, %v), want AXSecureTextField + SecureInput=true",
			axSameFocus,
			err,
		)
	}

	// 3. Cross-origin iframe fails closed with SecureInput=true and blocks type_text.
	if _, err := h.ExecuteActionAck(ctx, protocol.ActionCommand{
		ID:               "click-xorigin",
		Kind:             protocol.ActionClick,
		Speed:            protocol.ActionSpeedFast,
		SkipVisualVerify: true,
		Args:             map[string]any{"x": 100 * 1000 / 640, "y": 155 * 1000 / 360},
	}); err != nil {
		t.Fatalf("click cross-origin iframe: %v", err)
	}
	axCrossFocus, err := h.InspectFocusedElement(ctx)
	if err != nil || !axCrossFocus.SecureInput {
		t.Fatalf("InspectFocusedElement cross-origin iframe = (%+v, %v), want SecureInput=true", axCrossFocus, err)
	}
	if _, err := h.ExecuteActionAck(ctx, protocol.ActionCommand{
		ID:               "type-xorigin",
		Kind:             protocol.ActionTypeText,
		SkipVisualVerify: true,
		Args:             map[string]any{"text": "secret"},
	}); err == nil || !strings.Contains(err.Error(), "blocked") {
		t.Fatalf("expected type_text blocked on cross-origin iframe, got %v", err)
	}

	// 4. H5: Ctrl+s on focused input fires keydown WITHOUT typing literal "s".
	if _, err := h.Eval(ctx, `document.getElementById('hotkey-in').focus()`); err != nil {
		t.Fatalf("focus hotkey-in: %v", err)
	}
	if _, err := h.ExecuteActionAck(ctx, protocol.ActionCommand{
		ID:               "hk-ctrl-s",
		Kind:             protocol.ActionHotkey,
		SkipVisualVerify: true,
		Args:             map[string]any{"keys": []string{"ctrl+s"}},
	}); err != nil {
		t.Fatalf("ctrl+s failed: %v", err)
	}
	inVal, err := h.Eval(ctx, `document.getElementById('hotkey-in').value`)
	if err != nil || inVal != "" {
		t.Fatalf("ctrl+s typed literal text into input: value=%q err=%v", inVal, err)
	}
	seenHK, err := h.Eval(ctx, `window.__hotkeySeen.join(',')`)
	if err != nil || seenHK != "ctrl+s" {
		t.Fatalf("expected ctrl+s keydown fired, got %v (err=%v)", seenHK, err)
	}

	// 5. H6: Short ASCII type_text fires keydown events on non-input console element.
	if _, err := h.Eval(ctx, `document.getElementById('console-box').focus()`); err != nil {
		t.Fatalf("focus console-box: %v", err)
	}
	if _, err := h.ExecuteActionAck(ctx, protocol.ActionCommand{
		ID:               "type-console",
		Kind:             protocol.ActionTypeText,
		Speed:            protocol.ActionSpeedFast,
		SkipVisualVerify: true,
		Args:             map[string]any{"text": "ls -a"},
	}); err != nil {
		t.Fatalf("type_text console failed: %v", err)
	}
	gotKeys, err := h.Eval(ctx, `window.__consoleKeys.join('')`)
	if err != nil || gotKeys != "ls -a" {
		t.Fatalf("keydown-driven console received %q (err=%v), want \"ls -a\"", gotKeys, err)
	}

	// 6. H4: ActionDrag sends buttons=1 intermediate moves and completes HTML5 drag-and-drop.
	if _, err := h.ExecuteActionAck(ctx, protocol.ActionCommand{
		ID:               "drag-html5",
		Kind:             protocol.ActionDrag,
		Speed:            protocol.ActionSpeedFast,
		SkipVisualVerify: true,
		Args: map[string]any{
			"x":    300 * 1000 / 640,
			"y":    170 * 1000 / 360,
			"to_x": 500 * 1000 / 640,
			"to_y": 180 * 1000 / 360,
		},
	}); err != nil {
		t.Fatalf("drag html5 failed: %v", err)
	}
	dragRes, err := h.Eval(ctx, `window.__dragEvents`)
	if err != nil {
		t.Fatalf("eval __dragEvents: %v", err)
	}
	dm := dragRes.(map[string]any)
	if dm["start"] != true || dm["over"] != true || dm["drop"] != true {
		t.Fatalf("HTML5 drag-and-drop did not complete: %+v", dm)
	}
}

func TestCDPBrowserHistoryHotkeysUnit(t *testing.T) {
	t.Parallel()

	// Verify pure hotkey matcher covers all 6 browser history combos and ignores non-matches.
	dirCases := []struct {
		key  string
		mods int
		want int
	}{
		{"ArrowLeft", 1, -1}, // alt+arrowleft
		{"ArrowLeft", 4, -1}, // cmd+arrowleft
		{"[", 4, -1},         // cmd+[
		{"ArrowRight", 1, 1}, // alt+arrowright
		{"ArrowRight", 4, 1}, // cmd+arrowright
		{"]", 4, 1},          // cmd+]
		{"ArrowLeft", 12, 0}, // cmd+shift+arrowleft (text selection)
		{"ArrowLeft", 2, 0},  // ctrl+arrowleft
		{"ArrowLeft", 0, 0},  // plain arrowleft
		{"[", 1, 0},          // alt+[
	}
	for _, tc := range dirCases {
		if got := browserHistoryDirection(tc.key, tc.mods); got != tc.want {
			t.Errorf("browserHistoryDirection(%q, %d) = %d, want %d", tc.key, tc.mods, got, tc.want)
		}
	}

	var (
		mu             sync.Mutex
		navigatedIDs   []int
		dispatchedKeys int
		evalExprs      []string
		failNavHistory bool
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = c.CloseNow() }()
		ctx := r.Context()
		for {
			_, data, err := c.Read(ctx)
			if err != nil {
				return
			}
			var req struct {
				ID     int64          `json:"id"`
				Method string         `json:"method"`
				Params map[string]any `json:"params"`
			}
			if json.Unmarshal(data, &req) != nil {
				continue
			}
			switch req.Method {
			case "Input.dispatchKeyEvent":
				mu.Lock()
				dispatchedKeys++
				mu.Unlock()
				_ = writeJSON(ctx, c, map[string]any{"id": req.ID, "result": map[string]any{}})
			case "Page.getNavigationHistory":
				mu.Lock()
				fail := failNavHistory
				mu.Unlock()
				if fail {
					_ = writeJSON(ctx, c, map[string]any{
						"id":    req.ID,
						"error": map[string]any{"code": -32000, "message": "history unavailable"},
					})
					continue
				}
				_ = writeJSON(ctx, c, map[string]any{
					"id": req.ID,
					"result": map[string]any{
						"currentIndex": 1,
						"entries": []map[string]any{
							{"id": 10, "url": "http://example.test/p1"},
							{"id": 20, "url": "http://example.test/p2"},
							{"id": 30, "url": "http://example.test/p3"},
						},
					},
				})
			case "Page.navigateToHistoryEntry":
				if idVal, ok := req.Params["entryId"].(float64); ok {
					mu.Lock()
					navigatedIDs = append(navigatedIDs, int(idVal))
					mu.Unlock()
				}
				_ = writeJSON(ctx, c, map[string]any{"id": req.ID, "result": map[string]any{}})
			case "Runtime.evaluate":
				expr, _ := req.Params["expression"].(string)
				mu.Lock()
				evalExprs = append(evalExprs, expr)
				mu.Unlock()
				if strings.Contains(expr, "readyState") {
					_ = writeJSON(ctx, c, map[string]any{
						"id": req.ID,
						"result": map[string]any{
							"result": map[string]any{
								"value": map[string]any{"href": "http://example.test/p1", "ready": "complete"},
							},
						},
					})
					continue
				}
				_ = writeJSON(ctx, c, map[string]any{
					"id":     req.ID,
					"result": map[string]any{"result": map[string]any{"value": true}},
				})
			default:
				_ = writeJSON(ctx, c, map[string]any{"id": req.ID, "result": map[string]any{}})
			}
		}
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("dial mock CDP: %v", err)
	}
	h := &Host{
		cfg:       Config{Width: 640, Height: 360},
		cdpConn:   conn,
		cdpDone:   make(chan struct{}),
		cdpStopCh: make(chan struct{}),
	}
	go h.cdpReadLoopFor(conn, h.cdpDone)
	defer func() { _ = h.Close() }()

	for i, hk := range []string{"alt+arrowleft", "cmd+arrowleft", "cmd+[", "alt+arrowright", "cmd+arrowright", "cmd+]"} {
		if _, err := h.ExecuteActionAck(ctx, protocol.ActionCommand{
			ID:               fmt.Sprintf("hist-%d", i),
			Kind:             protocol.ActionHotkey,
			SkipVisualVerify: true,
			Args:             map[string]any{"keys": []string{hk}},
		}); err != nil {
			t.Fatalf("hotkey %s: %v", hk, err)
		}
	}

	mu.Lock()
	gotIDs := append([]int(nil), navigatedIDs...)
	gotKeys := dispatchedKeys
	mu.Unlock()
	wantIDs := []int{10, 10, 10, 30, 30, 30}
	if len(gotIDs) != len(wantIDs) {
		t.Fatalf("navigated entryIds = %v, want %v", gotIDs, wantIDs)
	}
	for i := range wantIDs {
		if gotIDs[i] != wantIDs[i] {
			t.Fatalf("navigated entryIds[%d] = %d, want %d (all=%v)", i, gotIDs[i], wantIDs[i], gotIDs)
		}
	}
	if gotKeys != 0 {
		t.Fatalf("expected 0 Input.dispatchKeyEvent calls for history hotkeys, got %d", gotKeys)
	}

	// Fallback to window.history.back()/forward() when Page.getNavigationHistory errors.
	mu.Lock()
	failNavHistory = true
	evalExprs = nil
	mu.Unlock()

	if _, err := h.ExecuteActionAck(ctx, protocol.ActionCommand{
		ID:               "hist-fb-back",
		Kind:             protocol.ActionHotkey,
		SkipVisualVerify: true,
		Args:             map[string]any{"keys": []string{"cmd+["}},
	}); err != nil {
		t.Fatalf("fallback back: %v", err)
	}
	if _, err := h.ExecuteActionAck(ctx, protocol.ActionCommand{
		ID:               "hist-fb-fwd",
		Kind:             protocol.ActionHotkey,
		SkipVisualVerify: true,
		Args:             map[string]any{"keys": []string{"alt+arrowright"}},
	}); err != nil {
		t.Fatalf("fallback forward: %v", err)
	}
	mu.Lock()
	fbExprs := append([]string(nil), evalExprs...)
	mu.Unlock()
	if len(fbExprs) != 2 || !strings.Contains(fbExprs[0], "history.back()") ||
		!strings.Contains(fbExprs[1], "history.forward()") {
		t.Fatalf("unexpected fallback eval exprs: %v", fbExprs)
	}
}

func TestCDPCrossOriginIframePiercingAndFailClosedUnit(t *testing.T) {
	t.Parallel()

	var (
		mu              sync.Mutex
		mode            string // "isolated_email", "isolated_pw", "oopif_email", "fail_closed"
		detachedSession string
		lastLocalCoords string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = c.CloseNow() }()
		ctx := r.Context()
		for {
			_, data, err := c.Read(ctx)
			if err != nil {
				return
			}
			var req struct {
				ID        int64          `json:"id"`
				SessionID string         `json:"sessionId"`
				Method    string         `json:"method"`
				Params    map[string]any `json:"params"`
			}
			if json.Unmarshal(data, &req) != nil {
				continue
			}
			mu.Lock()
			curMode := mode
			mu.Unlock()

			switch req.Method {
			case "Runtime.evaluate":
				ctxID, _ := req.Params["contextId"].(float64)
				expr, _ := req.Params["expression"].(string)
				if req.SessionID == "oopif-sess-1" {
					mu.Lock()
					lastLocalCoords = expr
					mu.Unlock()
					_ = writeJSON(ctx, c, map[string]any{
						"id": req.ID,
						"result": map[string]any{
							"result": map[string]any{
								"value": map[string]any{
									"tag": "INPUT", "input_type": "email", "id": "email",
									"placeholder": "billing@origin-b.test", "has_focus": true,
								},
							},
						},
					})
					continue
				}
				if ctxID == 42 {
					mu.Lock()
					lastLocalCoords = expr
					mu.Unlock()
					val := map[string]any{
						"tag": "INPUT", "input_type": "email", "id": "email",
						"placeholder": "billing@origin-b.test", "has_focus": true,
					}
					if curMode == "isolated_pw" {
						val = map[string]any{
							"tag": "INPUT", "input_type": "password", "id": "card-num",
							"aria_label": "Card Number", "has_focus": true,
						}
					}
					_ = writeJSON(ctx, c, map[string]any{
						"id":     req.ID,
						"result": map[string]any{"result": map[string]any{"value": val}},
					})
					continue
				}
				// Top-level hit on cross-origin iframe.
				_ = writeJSON(ctx, c, map[string]any{
					"id": req.ID,
					"result": map[string]any{
						"result": map[string]any{
							"value": map[string]any{
								"tag":                "IFRAME",
								"id":                 "billing-frame",
								"cross_origin_frame": true,
								"frame_url":          "http://origin-b.test/billing",
								"frame_local_x":      45.0,
								"frame_local_y":      22.0,
							},
						},
					},
				})
			case "Page.getFrameTree":
				if curMode == "oopif_email" || curMode == "fail_closed" {
					_ = writeJSON(ctx, c, map[string]any{
						"id": req.ID,
						"result": map[string]any{
							"frameTree": map[string]any{
								"frame": map[string]any{"id": "root", "url": "http://origin-a.test/"},
								"childFrames": []map[string]any{
									{
										"frame": map[string]any{
											"id":       "child-1",
											"parentId": "root",
											"url":      "http://origin-b.test/billing",
										},
									},
								},
							},
						},
					})
					continue
				}
				_ = writeJSON(ctx, c, map[string]any{
					"id": req.ID,
					"result": map[string]any{
						"frameTree": map[string]any{
							"frame": map[string]any{"id": "root", "url": "http://origin-a.test/"},
							"childFrames": []map[string]any{
								{
									"frame": map[string]any{
										"id":       "child-1",
										"parentId": "root",
										"url":      "http://origin-b.test/billing",
									},
								},
							},
						},
					},
				})
			case "Page.createIsolatedWorld":
				if curMode == "oopif_email" || curMode == "fail_closed" {
					_ = writeJSON(ctx, c, map[string]any{
						"id":    req.ID,
						"error": map[string]any{"code": -32000, "message": "Frame belongs to another target"},
					})
					continue
				}
				_ = writeJSON(ctx, c, map[string]any{
					"id":     req.ID,
					"result": map[string]any{"executionContextId": 42},
				})
			case "Target.getTargets":
				if curMode == "fail_closed" {
					_ = writeJSON(ctx, c, map[string]any{
						"id":    req.ID,
						"error": map[string]any{"code": -32000, "message": "not allowed"},
					})
					continue
				}
				_ = writeJSON(ctx, c, map[string]any{
					"id": req.ID,
					"result": map[string]any{
						"targetInfos": []map[string]any{
							{"targetId": "tgt-iframe-1", "type": "iframe", "url": "http://origin-b.test/billing"},
						},
					},
				})
			case "Target.attachToTarget":
				_ = writeJSON(ctx, c, map[string]any{
					"id":     req.ID,
					"result": map[string]any{"sessionId": "oopif-sess-1"},
				})
			case "Target.detachFromTarget":
				if sid, ok := req.Params["sessionId"].(string); ok {
					mu.Lock()
					detachedSession = sid
					mu.Unlock()
				}
				_ = writeJSON(ctx, c, map[string]any{"id": req.ID, "result": map[string]any{}})
			default:
				_ = writeJSON(ctx, c, map[string]any{"id": req.ID, "result": map[string]any{}})
			}
		}
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("dial mock CDP: %v", err)
	}
	h := &Host{
		cfg:       Config{Width: 640, Height: 360},
		cdpConn:   conn,
		cdpDone:   make(chan struct{}),
		cdpStopCh: make(chan struct{}),
	}
	go h.cdpReadLoopFor(conn, h.cdpDone)
	defer func() { _ = h.Close() }()

	// 1. Isolated world -> #email returns AXTextField, SecureInput: false with offset coords.
	mu.Lock()
	mode = "isolated_email"
	mu.Unlock()
	ax, err := h.InspectElementAt(ctx, 200, 200)
	if err != nil || ax.Role != "AXTextField" || ax.SecureInput {
		t.Fatalf("isolated world #email = (%+v, %v), want AXTextField + SecureInput=false", ax, err)
	}
	mu.Lock()
	coordsExpr := lastLocalCoords
	mu.Unlock()
	if !strings.Contains(coordsExpr, "45.000000") || !strings.Contains(coordsExpr, "22.000000") {
		t.Fatalf("expected iframe local coords (45, 22) in child InspectElementAt expr, got: %s", coordsExpr)
	}

	// 2. Isolated world -> #card-num[type=password] returns AXSecureTextField, SecureInput: true.
	mu.Lock()
	mode = "isolated_pw"
	mu.Unlock()
	ax, err = h.InspectFocusedElement(ctx)
	if err != nil || ax.Role != "AXSecureTextField" || !ax.SecureInput {
		t.Fatalf("isolated world password = (%+v, %v), want AXSecureTextField + SecureInput=true", ax, err)
	}

	// 3. OOPIF fallback via Target.getTargets + Target.attachToTarget(flatten:true) + detach.
	mu.Lock()
	mode = "oopif_email"
	detachedSession = ""
	mu.Unlock()
	ax, err = h.InspectFocusedElement(ctx)
	if err != nil || ax.Role != "AXTextField" || ax.SecureInput {
		t.Fatalf("OOPIF #email = (%+v, %v), want AXTextField + SecureInput=false", ax, err)
	}
	mu.Lock()
	gotDetached := detachedSession
	mu.Unlock()
	if gotDetached != "oopif-sess-1" {
		t.Fatalf("expected OOPIF session detached, got %q", gotDetached)
	}

	// 4. Both isolated world and OOPIF fail -> fail closed SecureInput: true.
	mu.Lock()
	mode = "fail_closed"
	mu.Unlock()
	ax, err = h.InspectFocusedElement(ctx)
	if err != nil || ax.Role != "AXWebArea" || !ax.SecureInput {
		t.Fatalf("fail-closed cross-origin = (%+v, %v), want AXWebArea + SecureInput=true", ax, err)
	}
}

func TestCDPAXControlsSnapshotDigestDedupeUnit(t *testing.T) {
	t.Parallel()

	msgsCh := make(chan map[string]any, 16)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
			var m map[string]any
			if json.Unmarshal(data, &m) == nil {
				msgsCh <- m
			}
		}
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	hostConn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("dial host WS: %v", err)
	}
	defer func() { _ = hostConn.CloseNow() }()

	h := &Host{cfg: Config{Width: 1280, Height: 720}}
	h.runtime().AttachSession(ctx, hostConn, nil)
	snap1 := PageAXSnapshot{
		Controls: []AXControl{
			{ID: 1, Label: "Email (empty)", Role: "textfield", X: 250, Y: 120, W: 200, H: 40, Layer: "dialog"},
		},
		DialogText: "Confirm billing address",
		Layer:      "dialog",
	}

	// 1. First snapshot emits ax_controls_snapshot.
	h.maybeEmitAXControlsSnapshot(ctx, snap1)
	select {
	case m := <-msgsCh:
		if m["type"] != "ax_controls_snapshot" || m["app"] != "Google Chrome" {
			t.Fatalf("unexpected ax_controls_snapshot envelope: %+v", m)
		}
		if m["dialog_text"] != "Confirm billing address" || m["layer"] != "dialog" {
			t.Fatalf("expected dialog_text + layer on ax_controls_snapshot: %+v", m)
		}
		if _, ok := m["ts_ms"].(float64); !ok {
			t.Fatalf("expected numeric ts_ms on ax_controls_snapshot: %+v", m)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for first ax_controls_snapshot")
	}

	// 2. Identical snapshot is deduped.
	h.maybeEmitAXControlsSnapshot(ctx, snap1)
	select {
	case dup := <-msgsCh:
		t.Fatalf("expected identical snapshot deduped, got %+v", dup)
	case <-time.After(50 * time.Millisecond):
	}

	// 3. Mutated snapshot emits again.
	snap2 := PageAXSnapshot{
		Controls: []AXControl{
			{ID: 1, Label: "Email", Role: "textfield", X: 250, Y: 120, W: 200, H: 40},
		},
	}
	h.maybeEmitAXControlsSnapshot(ctx, snap2)
	select {
	case m := <-msgsCh:
		if m["type"] != "ax_controls_snapshot" {
			t.Fatalf("expected second ax_controls_snapshot, got %+v", m)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for changed ax_controls_snapshot")
	}
}

func TestCDPRealChromeWave1SliceBCrossOriginAXSnapshotDialogAndHistory(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real Chrome Wave 1 Slice B test in -short mode")
	}
	if _, err := FindChrome(""); err != nil {
		t.Skipf("Chrome not installed: %v", err)
	}

	// Origin B: separate port (and also tested via localhost hostname for cross-site OOPIF).
	originB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, `<!doctype html><html><body style="margin:0;padding:0">
			<input id="email" type="email" placeholder="billing@example.com" style="position:absolute;left:10px;top:10px;width:220px;height:30px" />
			<input id="order-id" type="text" placeholder="ORD-1234" style="position:absolute;left:10px;top:50px;width:220px;height:30px" />
			<input id="card-num" type="password" aria-label="Card Number" style="position:absolute;left:10px;top:90px;width:220px;height:30px" />
		</body></html>`)
	}))
	defer originB.Close()

	// Build a localhost URL pointing to Origin B to exercise cross-site OOPIF too.
	originBLocalhost := strings.Replace(originB.URL, "127.0.0.1", "localhost", 1)

	// Origin A: main page + navigation history pages + modal dialog + Shadow DOM controls.
	originA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		switch r.URL.Path {
		case "/page1":
			_, _ = io.WriteString(
				w,
				`<!doctype html><html><head><title>Page One</title></head><body><h1>Page 1</h1></body></html>`,
			)
		case "/page2":
			_, _ = io.WriteString(
				w,
				`<!doctype html><html><head><title>Page Two</title></head><body><h1>Page 2</h1></body></html>`,
			)
		case "/page3":
			_, _ = io.WriteString(
				w,
				`<!doctype html><html><head><title>Page Three</title></head><body><h1>Page 3</h1></body></html>`,
			)
		case "/oopif":
			_, _ = fmt.Fprintf(
				w,
				`<!doctype html><html><head><title>OOPIF Host</title></head><body style="margin:0;padding:0">
				<iframe id="oopif-frame" src="%s" style="position:absolute;left:40px;top:40px;width:300px;height:160px;border:0"></iframe>
			</body></html>`,
				originBLocalhost,
			)
		default:
			_, _ = fmt.Fprintf(
				w,
				`<!doctype html><html><head><title>Billing Portal</title></head><body style="margin:0;padding:0">
				<iframe id="billing-frame" src="%s" style="position:absolute;left:40px;top:40px;width:300px;height:160px;border:0"></iframe>
				<input id="search-box" type="text" placeholder="Search orders" value="" style="position:absolute;left:40px;top:230px;width:220px;height:32px" />
				<input id="filled-box" type="text" placeholder="Customer" value="Ada Lovelace" style="position:absolute;left:40px;top:280px;width:220px;height:32px" />
				<button id="btn-export" style="position:absolute;left:40px;top:330px;width:120px;height:32px">Export CSV</button>
				<a id="link-help" href="#help" style="position:absolute;left:180px;top:330px;width:100px;height:32px;display:inline-block">Help Docs</a>
				<div id="shadow-host" style="position:absolute;left:40px;top:380px;width:160px;height:36px"></div>
				<div id="confirm-modal" role="dialog" aria-modal="true" style="position:fixed;left:420px;top:60px;width:320px;height:180px;background:#fff;border:2px solid #222;z-index:50">
					<p>Confirm refund of $42.00 for order #99</p>
					<button id="btn-modal-ok" style="width:100px;height:32px">Confirm Refund</button>
				</div>
				<script>
					const sr = document.getElementById('shadow-host').attachShadow({mode: 'open'});
					sr.innerHTML = '<button id="sh-btn" style="width:140px;height:32px">Shadow Action</button>';
				</script>
			</body></html>`,
				originB.URL,
			)
		}
	}))
	defer originA.Close()

	// Mock /host and /frames WebSocket endpoints to observe emitted frame_meta and ax_controls_snapshot.
	hostMsgCh := make(chan map[string]any, 64)
	framesCh := make(chan uint32, 32)
	wsMux := http.NewServeMux()
	wsMux.HandleFunc("GET /host", func(w http.ResponseWriter, r *http.Request) {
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
			var m map[string]any
			if json.Unmarshal(data, &m) == nil {
				hostMsgCh <- m
			}
		}
	})
	wsMux.HandleFunc("GET /frames", func(w http.ResponseWriter, r *http.Request) {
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
				if fid, _, _, _, err := protocol.ParseBinaryVideoFrame(data); err == nil {
					framesCh <- fid
				}
			}
		}
	})
	wsSrv := httptest.NewServer(wsMux)
	defer wsSrv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
	defer cancel()

	h, err := Launch(ctx, Config{Width: 1000, Height: 500})
	if err != nil {
		t.Fatalf("Launch Chrome CDP: %v", err)
	}
	defer func() { _ = h.Close() }()

	if err := h.Navigate(ctx, originA.URL+"/"); err != nil {
		t.Fatalf("Navigate Origin A: %v", err)
	}

	// Wait briefly for the cross-origin iframe to finish loading.
	time.Sleep(300 * time.Millisecond)

	// --- Part 1: Cross-origin iframe piercing (same-site different port) ---
	// iframe sits at (40,40) in a 1000x500 viewport -> normX = px, normY = py * 2.
	emailX, emailY := 120, (40+25)*2 // inside #email
	orderX, orderY := 120, (40+65)*2 // inside #order-id
	cardX, cardY := 120, (40+105)*2  // inside #card-num[type=password]

	// 1a. InspectElementAt on #email -> AXTextField, SecureInput: false.
	axEmailAt, err := h.InspectElementAt(ctx, emailX, emailY)
	if err != nil || axEmailAt.Role != "AXTextField" || axEmailAt.SecureInput {
		t.Fatalf(
			"InspectElementAt cross-origin #email = (%+v, %v), want AXTextField + SecureInput=false",
			axEmailAt,
			err,
		)
	}
	// Click #email, check InspectFocusedElement, and type into it (must succeed!).
	if _, err := h.ExecuteActionAck(ctx, protocol.ActionCommand{
		ID: "click-xorigin-email", Kind: protocol.ActionClick, Speed: protocol.ActionSpeedFast,
		SkipVisualVerify: true, Args: map[string]any{"x": emailX, "y": emailY},
	}); err != nil {
		t.Fatalf("click cross-origin #email: %v", err)
	}
	axEmailFocus, err := h.InspectFocusedElement(ctx)
	if err != nil || axEmailFocus.Role != "AXTextField" || axEmailFocus.SecureInput {
		t.Fatalf(
			"InspectFocusedElement cross-origin #email = (%+v, %v), want AXTextField + SecureInput=false",
			axEmailFocus,
			err,
		)
	}
	if _, err := h.ExecuteActionAck(ctx, protocol.ActionCommand{
		ID: "type-xorigin-email", Kind: protocol.ActionTypeText, Speed: protocol.ActionSpeedFast,
		SkipVisualVerify: true, Args: map[string]any{"text": "alice@example.com"},
	}); err != nil {
		t.Fatalf("type_text into cross-origin #email must be allowed, got: %v", err)
	}

	// 1b. Click #order-id -> AXTextField, SecureInput: false, type succeeds!
	if _, err := h.ExecuteActionAck(ctx, protocol.ActionCommand{
		ID: "click-xorigin-order", Kind: protocol.ActionClick, Speed: protocol.ActionSpeedFast,
		SkipVisualVerify: true, Args: map[string]any{"x": orderX, "y": orderY},
	}); err != nil {
		t.Fatalf("click cross-origin #order-id: %v", err)
	}
	axOrderFocus, err := h.InspectFocusedElement(ctx)
	if err != nil || axOrderFocus.Role != "AXTextField" || axOrderFocus.SecureInput {
		t.Fatalf(
			"InspectFocusedElement cross-origin #order-id = (%+v, %v), want AXTextField + SecureInput=false",
			axOrderFocus,
			err,
		)
	}
	if _, err := h.ExecuteActionAck(ctx, protocol.ActionCommand{
		ID: "type-xorigin-order", Kind: protocol.ActionTypeText, Speed: protocol.ActionSpeedFast,
		SkipVisualVerify: true, Args: map[string]any{"text": "ORD-99"},
	}); err != nil {
		t.Fatalf("type_text into cross-origin #order-id must be allowed, got: %v", err)
	}

	// 1c. #card-num[type=password] -> AXSecureTextField, SecureInput: true, type BLOCKED!
	axCardAt, err := h.InspectElementAt(ctx, cardX, cardY)
	if err != nil || axCardAt.Role != "AXSecureTextField" || !axCardAt.SecureInput {
		t.Fatalf(
			"InspectElementAt cross-origin #card-num = (%+v, %v), want AXSecureTextField + SecureInput=true",
			axCardAt,
			err,
		)
	}
	if _, err := h.ExecuteActionAck(ctx, protocol.ActionCommand{
		ID: "click-xorigin-card", Kind: protocol.ActionClick, Speed: protocol.ActionSpeedFast,
		SkipVisualVerify: true, Args: map[string]any{"x": cardX, "y": cardY},
	}); err != nil {
		t.Fatalf("click cross-origin #card-num: %v", err)
	}
	axCardFocus, err := h.InspectFocusedElement(ctx)
	if err != nil || axCardFocus.Role != "AXSecureTextField" || !axCardFocus.SecureInput {
		t.Fatalf(
			"InspectFocusedElement cross-origin #card-num = (%+v, %v), want AXSecureTextField + SecureInput=true",
			axCardFocus,
			err,
		)
	}
	if _, err := h.ExecuteActionAck(ctx, protocol.ActionCommand{
		ID: "type-xorigin-card", Kind: protocol.ActionTypeText, Speed: protocol.ActionSpeedFast,
		SkipVisualVerify: true, Args: map[string]any{"text": "4242"},
	}); err == nil || !strings.Contains(err.Error(), "blocked") {
		t.Fatalf("expected type_text blocked on cross-origin #card-num password, got: %v", err)
	}

	// --- Part 2: ax_controls_snapshot + dialog_text + layer="dialog" on frame_meta ---
	wsBase := "ws" + strings.TrimPrefix(wsSrv.URL, "http")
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
	h.runtime().AttachSession(ctx, hostConn, framesConn)

	if err := h.sendFrame(ctx, true); err != nil {
		t.Fatalf("sendFrame #1: %v", err)
	}

	var gotFrameMeta, gotAXSnap map[string]any
	deadline := time.After(3 * time.Second)
	for gotFrameMeta == nil || gotAXSnap == nil {
		select {
		case m := <-hostMsgCh:
			switch m["type"] {
			case "frame_meta":
				gotFrameMeta = m
			case "ax_controls_snapshot":
				gotAXSnap = m
			}
		case <-deadline:
			t.Fatalf(
				"timed out waiting for frame_meta (%v) and ax_controls_snapshot (%v)",
				gotFrameMeta != nil,
				gotAXSnap != nil,
			)
		}
	}
	<-framesCh

	if gotFrameMeta["layer"] != "dialog" {
		t.Fatalf("expected frame_meta layer=dialog, got %+v", gotFrameMeta)
	}
	if dt, _ := gotFrameMeta["dialog_text"].(string); !strings.Contains(dt, "Confirm refund of $42.00") {
		t.Fatalf("expected frame_meta dialog_text to contain refund text, got %q", dt)
	}
	if gotAXSnap["app"] != "Google Chrome" {
		t.Fatalf("expected ax_controls_snapshot app='Google Chrome', got %+v", gotAXSnap["app"])
	}
	if _, ok := gotAXSnap["ts_ms"].(float64); !ok {
		t.Fatalf("expected ts_ms on ax_controls_snapshot, got %+v", gotAXSnap)
	}
	rawControls, _ := gotAXSnap["controls"].([]any)
	if len(rawControls) == 0 || len(rawControls) > 32 {
		t.Fatalf("expected 1..32 controls in ax_controls_snapshot, got %d", len(rawControls))
	}
	var foundEmptyInput, foundFilledInput, foundShadowBtn, foundDialogBtn bool
	for _, item := range rawControls {
		cm, ok := item.(map[string]any)
		if !ok {
			continue
		}
		label, _ := cm["label"].(string)
		role, _ := cm["role"].(string)
		x, _ := cm["x"].(float64)
		y, _ := cm["y"].(float64)
		w, _ := cm["w"].(float64)
		ht, _ := cm["h"].(float64)
		if x < 0 || x > 1000 || y < 0 || y > 1000 || w < 1 || w > 1000 || ht < 1 || ht > 1000 {
			t.Fatalf("control out of 0..1000 bounds: %+v", cm)
		}
		switch label {
		case "Search orders (empty)":
			foundEmptyInput = (role == "textfield")
		case "Customer":
			foundFilledInput = (role == "textfield")
		case "Shadow Action":
			foundShadowBtn = (role == "button")
		case "Confirm Refund":
			foundDialogBtn = (role == "button" && cm["layer"] == "dialog")
		}
	}
	if !foundEmptyInput {
		t.Fatalf("expected empty text input labeled 'Search orders (empty)', got controls: %+v", rawControls)
	}
	if !foundFilledInput {
		t.Fatalf("expected filled text input labeled 'Customer' (no empty suffix), got controls: %+v", rawControls)
	}
	if !foundShadowBtn {
		t.Fatalf("expected pierced Shadow DOM button 'Shadow Action', got controls: %+v", rawControls)
	}
	if !foundDialogBtn {
		t.Fatalf("expected dialog button 'Confirm Refund' with layer=dialog, got controls: %+v", rawControls)
	}

	// Second forced frame with unchanged DOM must NOT re-emit ax_controls_snapshot.
	if err := h.sendFrame(ctx, true); err != nil {
		t.Fatalf("sendFrame #2: %v", err)
	}
	<-framesCh
	gotSecondMeta := false
	timeout := time.After(200 * time.Millisecond)
	for {
		select {
		case m := <-hostMsgCh:
			switch m["type"] {
			case "frame_meta":
				gotSecondMeta = true
			case "ax_controls_snapshot":
				t.Fatalf("expected unchanged ax_controls_snapshot to be deduped, got %+v", m)
			}
		case <-timeout:
			goto afterDedupeCheck
		}
	}
afterDedupeCheck:
	if !gotSecondMeta {
		t.Fatal("expected second frame_meta")
	}

	// Dismiss the dialog -> next frame clears dialog_text/layer and emits a new ax_controls_snapshot.
	if _, err := h.Eval(ctx, `document.getElementById('confirm-modal').remove(); true`); err != nil {
		t.Fatalf("remove modal: %v", err)
	}
	if err := h.sendFrame(ctx, true); err != nil {
		t.Fatalf("sendFrame #3: %v", err)
	}
	<-framesCh
	var thirdMeta, secondSnap map[string]any
	deadline = time.After(3 * time.Second)
	for thirdMeta == nil || secondSnap == nil {
		select {
		case m := <-hostMsgCh:
			switch m["type"] {
			case "frame_meta":
				thirdMeta = m
			case "ax_controls_snapshot":
				secondSnap = m
			}
		case <-deadline:
			t.Fatalf(
				"timed out waiting for updated frame_meta (%v) and ax_controls_snapshot (%v)",
				thirdMeta != nil,
				secondSnap != nil,
			)
		}
	}
	if _, hasLayer := thirdMeta["layer"]; hasLayer {
		t.Fatalf("expected layer cleared after dialog dismissal, got %+v", thirdMeta)
	}
	if _, hasDialog := thirdMeta["dialog_text"]; hasDialog {
		t.Fatalf("expected dialog_text cleared after dialog dismissal, got %+v", thirdMeta)
	}

	// --- Part 3: Cross-site OOPIF (127.0.0.1 -> localhost) ---
	if err := h.Navigate(ctx, originA.URL+"/oopif"); err != nil {
		t.Fatalf("Navigate /oopif: %v", err)
	}
	time.Sleep(300 * time.Millisecond)

	axOopifEmail, err := h.InspectElementAt(ctx, emailX, emailY)
	if err != nil || axOopifEmail.Role != "AXTextField" || axOopifEmail.SecureInput {
		t.Fatalf("OOPIF InspectElementAt #email = (%+v, %v), want AXTextField + SecureInput=false", axOopifEmail, err)
	}
	if _, err := h.ExecuteActionAck(ctx, protocol.ActionCommand{
		ID: "click-oopif-email", Kind: protocol.ActionClick, Speed: protocol.ActionSpeedFast,
		SkipVisualVerify: true, Args: map[string]any{"x": emailX, "y": emailY},
	}); err != nil {
		t.Fatalf("click OOPIF #email: %v", err)
	}
	axOopifEmailFocus, err := h.InspectFocusedElement(ctx)
	if err != nil || axOopifEmailFocus.Role != "AXTextField" || axOopifEmailFocus.SecureInput {
		t.Fatalf(
			"OOPIF InspectFocusedElement #email = (%+v, %v), want AXTextField + SecureInput=false",
			axOopifEmailFocus,
			err,
		)
	}
	if _, err := h.ExecuteActionAck(ctx, protocol.ActionCommand{
		ID: "type-oopif-email", Kind: protocol.ActionTypeText, Speed: protocol.ActionSpeedFast,
		SkipVisualVerify: true, Args: map[string]any{"text": "oopif@example.com"},
	}); err != nil {
		t.Fatalf("type_text into OOPIF #email must be allowed, got: %v", err)
	}
	axOopifCard, err := h.InspectElementAt(ctx, cardX, cardY)
	if err != nil || axOopifCard.Role != "AXSecureTextField" || !axOopifCard.SecureInput {
		t.Fatalf(
			"OOPIF InspectElementAt #card-num = (%+v, %v), want AXSecureTextField + SecureInput=true",
			axOopifCard,
			err,
		)
	}
	if _, err := h.ExecuteActionAck(ctx, protocol.ActionCommand{
		ID: "click-oopif-card", Kind: protocol.ActionClick, Speed: protocol.ActionSpeedFast,
		SkipVisualVerify: true, Args: map[string]any{"x": cardX, "y": cardY},
	}); err != nil {
		t.Fatalf("click OOPIF #card-num: %v", err)
	}
	axOopifCardFocus, err := h.InspectFocusedElement(ctx)
	if err != nil || axOopifCardFocus.Role != "AXSecureTextField" || !axOopifCardFocus.SecureInput {
		t.Fatalf(
			"OOPIF InspectFocusedElement #card-num = (%+v, %v), want AXSecureTextField + SecureInput=true",
			axOopifCardFocus,
			err,
		)
	}
	if _, err := h.ExecuteActionAck(ctx, protocol.ActionCommand{
		ID: "type-oopif-card", Kind: protocol.ActionTypeText, Speed: protocol.ActionSpeedFast,
		SkipVisualVerify: true, Args: map[string]any{"text": "4242"},
	}); err == nil || !strings.Contains(err.Error(), "blocked") {
		t.Fatalf("expected type_text blocked on OOPIF #card-num password, got: %v", err)
	}

	// --- Part 4: Browser Back/Forward hotkeys via real Chrome history ---
	for _, p := range []string{"/page1", "/page2", "/page3"} {
		if err := h.Navigate(ctx, originA.URL+p); err != nil {
			t.Fatalf("Navigate %s: %v", p, err)
		}
	}
	checkPath := func(wantPath string) {
		t.Helper()
		v, err := h.Eval(ctx, "window.location.pathname")
		if err != nil || v != wantPath {
			t.Fatalf("location.pathname = (%v, %v), want %q", v, err, wantPath)
		}
	}
	checkPath("/page3")

	if _, err := h.ExecuteActionAck(ctx, protocol.ActionCommand{
		ID: "back-alt-left", Kind: protocol.ActionHotkey, SkipVisualVerify: true,
		Args: map[string]any{"keys": []string{"alt+arrowleft"}},
	}); err != nil {
		t.Fatalf("alt+arrowleft: %v", err)
	}
	checkPath("/page2")

	if _, err := h.ExecuteActionAck(ctx, protocol.ActionCommand{
		ID: "back-cmd-bracket", Kind: protocol.ActionHotkey, SkipVisualVerify: true,
		Args: map[string]any{"keys": []string{"cmd+["}},
	}); err != nil {
		t.Fatalf("cmd+[: %v", err)
	}
	checkPath("/page1")

	if _, err := h.ExecuteActionAck(ctx, protocol.ActionCommand{
		ID: "fwd-cmd-right", Kind: protocol.ActionHotkey, SkipVisualVerify: true,
		Args: map[string]any{"keys": []string{"cmd+arrowright"}},
	}); err != nil {
		t.Fatalf("cmd+arrowright: %v", err)
	}
	checkPath("/page2")

	if _, err := h.ExecuteActionAck(ctx, protocol.ActionCommand{
		ID: "fwd-cmd-bracket", Kind: protocol.ActionHotkey, SkipVisualVerify: true,
		Args: map[string]any{"keys": []string{"cmd+]"}},
	}); err != nil {
		t.Fatalf("cmd+]: %v", err)
	}
	checkPath("/page3")
}

func TestCDPWaitForChangeIsMutating(t *testing.T) {
	t.Parallel()
	if !isMutatingCDPAction(protocol.ActionCommand{Kind: protocol.ActionKind("wait_for_change")}) {
		t.Fatal("expected isMutatingCDPAction(wait_for_change) == true")
	}
}

func TestWaitForChangeAndRowDisambiguationChrome(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping Chrome CDP wait_for_change test in -short mode")
	}
	if _, err := FindChrome(""); err != nil {
		t.Skipf("Chrome not installed: %v", err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/reaction", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, `<!doctype html><html><body style="margin:0;overflow:hidden">
<div id="box" style="width:100vw;height:100vh;background:#d62828;cursor:pointer"></div>
<script>
window.__greenAt = 0;
window.__reactionMs = -1;
window.__clickCount = 0;
const box = document.getElementById('box');
box.addEventListener('mousedown', () => {
	window.__clickCount++;
	if (window.__greenAt > 0 && window.__reactionMs < 0) {
		window.__reactionMs = performance.now() - window.__greenAt;
	}
});
window.arm = (delayMs) => {
	box.style.background = '#d62828';
	window.__greenAt = 0;
	window.__reactionMs = -1;
	window.__clickCount = 0;
	setTimeout(() => {
		box.style.background = '#16a34a';
		window.__greenAt = performance.now();
	}, delayMs);
	return true;
};
</script></body></html>`)
	})

	mux.HandleFunc("/stepper", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(
			w,
			`<!doctype html><html><body style="margin:0;background:#111;color:#fff;font-family:sans-serif">
<canvas id="stage" width="600" height="400" style="position:fixed;left:340px;top:120px;border:1px solid #333"></canvas>
<button id="step-btn" style="position:fixed;left:560px;top:560px;width:160px;height:48px;font-size:18px">Next Frame</button>
<script>
const c = document.getElementById('stage');
const ctx = c.getContext('2d');
window.__frame = 0;
function draw(f) {
	if (f === 6) {
		ctx.fillStyle = '#facc15';
		ctx.fillRect(0, 0, c.width, c.height);
		ctx.fillStyle = '#0f172a';
		for (let x = 0; x < c.width; x += 60) {
			ctx.fillRect(x, 0, 24, c.height);
		}
	} else {
		ctx.fillStyle = '#1e293b';
		ctx.fillRect(0, 0, c.width, c.height);
	}
}
function step() {
	window.__frame++;
	draw(window.__frame);
}
window.resetStepper = () => { window.__frame = 0; draw(0); return true; };
document.getElementById('step-btn').addEventListener('click', step);
window.addEventListener('keydown', (e) => {
	if (e.key === 'ArrowRight') step();
});
draw(0);
</script></body></html>`,
		)
	})

	mux.HandleFunc("/table", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, `<!doctype html><html><body style="margin:24px;font-family:sans-serif">
<button id="export-btn">Export CSV</button>
<table>
  <tr><td>srv-0484</td><td>2026-11-20</td><td><button>Quarantine</button><button>Inspect</button></td></tr>
  <tr><td>srv-0485</td><td>2026-04-22</td><td><button>Quarantine</button><button>Inspect</button></td></tr>
  <tr><td>srv-long-hostname-prod-us-central1-cluster-node-alpha-9999999999</td><td>2026-12-01</td><td><button>Quarantine</button></td></tr>
</table>
<ul>
  <li><span>lead-apac-01</span> <button>Archive</button></li>
  <li><span>lead-emea-09</span> <button>Archive</button></li>
</ul>
</body></html>`)
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	h, err := Launch(ctx, Config{Width: 1280, Height: 720})
	if err != nil {
		t.Fatalf("Launch Chrome CDP: %v", err)
	}
	defer func() { _ = h.Close() }()

	// 1. Passive wait_for_change reacts to a red->green flash in < 150ms.
	if err := h.Navigate(ctx, srv.URL+"/reaction"); err != nil {
		t.Fatalf("Navigate /reaction: %v", err)
	}
	if _, err := h.Eval(ctx, `window.arm(250)`); err != nil {
		t.Fatalf("arm reaction: %v", err)
	}
	ack, err := h.ExecuteActionAck(ctx, protocol.ActionCommand{
		ID:   "wfc-reaction",
		Kind: protocol.ActionKind("wait_for_change"),
		Args: map[string]any{
			"x":          500,
			"y":          500,
			"radius":     64,
			"threshold":  22.0,
			"timeout_ms": 4000,
			"then_click": true,
		},
	})
	if err != nil {
		t.Fatalf("passive wait_for_change failed: %v", err)
	}
	if !ack.OK || ack.PostBytes == 0 {
		t.Fatalf("expected post-action frame captured for wait_for_change, got %+v", ack)
	}
	clicksVal, err := h.Eval(ctx, `window.__clickCount`)
	if err != nil {
		t.Fatalf("eval __clickCount: %v", err)
	}
	if clicksVal != float64(1) {
		t.Fatalf("expected 1 click after green flash, got %v", clicksVal)
	}
	reactVal, err := h.Eval(ctx, `window.__reactionMs`)
	if err != nil {
		t.Fatalf("eval __reactionMs: %v", err)
	}
	reactMs, _ := reactVal.(float64)
	if reactMs < 0 || reactMs >= 150 {
		t.Fatalf("expected passive wait_for_change reaction < 150ms, got %.2fms", reactMs)
	}
	t.Logf("passive wait_for_change reaction time: %.2fms", reactMs)

	// 2. Active stepping stops immediately on frame 6 canvas flash (click stepping + key stepping).
	if err := h.Navigate(ctx, srv.URL+"/stepper"); err != nil {
		t.Fatalf("Navigate /stepper: %v", err)
	}
	// Step button center is at (640, 584) in 1280x720 => normalized (500, 811).
	// Canvas center is at (640, 320) in 1280x720 => normalized (500, 444).
	if _, err := h.ExecuteActionAck(ctx, protocol.ActionCommand{
		ID:   "wfc-step-click",
		Kind: protocol.ActionKind("wait_for_change"),
		Args: map[string]any{
			"x":            500,
			"y":            444,
			"radius":       64,
			"threshold":    22.0,
			"timeout_ms":   5000,
			"step_click_x": 500,
			"step_click_y": 811,
			"max_steps":    20,
		},
	}); err != nil {
		t.Fatalf("active step_click wait_for_change failed: %v", err)
	}
	frameVal, err := h.Eval(ctx, `window.__frame`)
	if err != nil {
		t.Fatalf("eval __frame (step_click): %v", err)
	}
	if frameVal != float64(6) {
		t.Fatalf("expected active step_click to stop on frame 6, got %v", frameVal)
	}

	if _, err := h.Eval(ctx, `window.resetStepper()`); err != nil {
		t.Fatalf("resetStepper: %v", err)
	}
	if _, err := h.ExecuteActionAck(ctx, protocol.ActionCommand{
		ID:   "wfc-step-key",
		Kind: protocol.ActionKind("wait_for_change"),
		Args: map[string]any{
			"x":          500,
			"y":          444,
			"radius":     64,
			"threshold":  22.0,
			"timeout_ms": 5000,
			"step_key":   "ArrowRight",
			"max_steps":  20,
		},
	}); err != nil {
		t.Fatalf("active step_key wait_for_change failed: %v", err)
	}
	frameVal, err = h.Eval(ctx, `window.__frame`)
	if err != nil {
		t.Fatalf("eval __frame (step_key): %v", err)
	}
	if frameVal != float64(6) {
		t.Fatalf("expected active step_key to stop on frame 6, got %v", frameVal)
	}

	// 3. Duplicate row buttons get disambiguated AX control labels within 64 chars.
	if err := h.Navigate(ctx, srv.URL+"/table"); err != nil {
		t.Fatalf("Navigate /table: %v", err)
	}
	snap, err := h.CaptureAXSnapshot(ctx)
	if err != nil {
		t.Fatalf("CaptureAXSnapshot /table: %v", err)
	}
	gotLabels := make(map[string]bool, len(snap.Controls))
	for _, c := range snap.Controls {
		if len(c.Label) > maxAXControlLabelLen {
			t.Fatalf("control label exceeds %d chars (%d): %q", maxAXControlLabelLen, len(c.Label), c.Label)
		}
		gotLabels[c.Label] = true
	}
	wantLabels := []string{
		"Export CSV",
		"Quarantine [srv-0484 2026-11-20]",
		"Quarantine [srv-0485 2026-04-22]",
		"Inspect [srv-0484 2026-11-20]",
		"Inspect [srv-0485 2026-04-22]",
		"Archive [lead-apac-01]",
		"Archive [lead-emea-09]",
	}
	for _, want := range wantLabels {
		if !gotLabels[want] {
			t.Fatalf("missing expected disambiguated label %q; got labels: %+v", want, snap.Controls)
		}
	}
	foundLongQuarantine := false
	for _, c := range snap.Controls {
		if strings.HasPrefix(c.Label, "Quarantine [srv-long-hostname-") && strings.HasSuffix(c.Label, "]") {
			foundLongQuarantine = true
		}
	}
	if !foundLongQuarantine {
		t.Fatalf("expected trimmed long Quarantine row label within 64 chars; got: %+v", snap.Controls)
	}
}

func TestCDPClipCaptureDoesNotShiftSubsequentViewport(t *testing.T) {
	if testing.Short() || os.Getenv("ADK_COMPUTER_USE_CHROME_TESTS") != "1" {
		t.Skip("skipping Chrome CDP viewport-clip integration test unless ADK_COMPUTER_USE_CHROME_TESTS=1")
	}
	if _, err := FindChrome(""); err != nil {
		t.Skipf("Chrome not installed: %v", err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, `<!doctype html>
<html>
<head><style>
  html, body { margin: 0; padding: 0; width: 1280px; height: 2000px; background: #0000ff; }
  #tl { position: absolute; left: 0; top: 0; width: 200px; height: 200px; background: #ff0000; }
  #scrolled { position: absolute; left: 0; top: 600px; width: 200px; height: 200px; background: #00ff00; }
</style></head>
<body><div id="tl"></div><div id="scrolled"></div></body>
</html>`)
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	h, err := Launch(ctx, Config{Width: 1280, Height: 720})
	if err != nil {
		t.Fatalf("Launch Chrome CDP: %v", err)
	}
	defer func() { _ = h.Close() }()

	if err := h.Navigate(ctx, srv.URL); err != nil {
		t.Fatalf("Navigate: %v", err)
	}

	decodeRGB := func(jpegBytes []byte, x, y int) (uint8, uint8, uint8) {
		img, err := jpeg.Decode(bytes.NewReader(jpegBytes))
		if err != nil {
			t.Fatalf("jpeg.Decode: %v", err)
		}
		rr, gg, bb, _ := img.At(x, y).RGBA()
		return uint8(rr >> 8), uint8(gg >> 8), uint8(bb >> 8)
	}
	assertRed := func(phase string, jpegBytes []byte) {
		r, g, b := decodeRGB(jpegBytes, 50, 50)
		t.Logf("%s pixel(50,50) = (%d, %d, %d)", phase, r, g, b)
		if r <= 200 || g >= 50 || b >= 50 {
			t.Fatalf("%s: expected bright red at (50,50), got (%d,%d,%d)", phase, r, g, b)
		}
	}

	// 1. Baseline full-viewport screenshot before any clipped captures.
	beforeJPEG, err := h.CaptureJPEG(ctx, 85)
	if err != nil {
		t.Fatalf("CaptureJPEG before: %v", err)
	}
	assertRed("before", beforeJPEG)

	// 2. Three sequential clipped captures at center (500, 500) must not shift viewport.
	for i := 0; i < 3; i++ {
		if _, err := h.sampleClipStats(ctx, 500, 500, 128); err != nil {
			t.Fatalf("sampleClipStats[%d]: %v", i, err)
		}
	}
	afterSeqJPEG, err := h.CaptureJPEG(ctx, 85)
	if err != nil {
		t.Fatalf("CaptureJPEG after sequential clips: %v", err)
	}
	assertRed("after 3x sequential sampleClipStats", afterSeqJPEG)

	scrollVal, err := h.Eval(ctx, `({sx: window.scrollX, sy: window.scrollY})`)
	if err != nil {
		t.Fatalf("Eval scroll: %v", err)
	}
	sm := scrollVal.(map[string]any)
	if sm["sx"] != float64(0) || sm["sy"] != float64(0) {
		t.Fatalf("expected scroll=(0,0) after sequential clips, got %+v", sm)
	}

	// 3. Concurrent sampleClipStats + CaptureJPEG (frameLoop race) must not shift viewport.
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, _ = h.sampleClipStats(ctx, 500, 500, 128)
		}()
		go func() {
			defer wg.Done()
			_, _ = h.CaptureJPEG(ctx, 85)
		}()
	}
	wg.Wait()
	afterConcJPEG, err := h.CaptureJPEG(ctx, 85)
	if err != nil {
		t.Fatalf("CaptureJPEG after concurrent clips: %v", err)
	}
	assertRed("after 10x concurrent sampleClipStats+CaptureJPEG", afterConcJPEG)

	// 4. Mid-flight cancelled sampleClipStats calls must drain before the next screenshot.
	for i := 0; i < 5; i++ {
		shortCtx, shortCancel := context.WithTimeout(ctx, 2*time.Millisecond)
		_, _ = h.sampleClipStats(shortCtx, 500, 500, 128)
		shortCancel()
	}
	afterCancelJPEG, err := h.CaptureJPEG(ctx, 85)
	if err != nil {
		t.Fatalf("CaptureJPEG after cancelled clips: %v", err)
	}
	assertRed("after 5x cancelled sampleClipStats", afterCancelJPEG)

	// 5. Scrolling still renders the actual visible viewport (green square at y=600).
	if _, err := h.Eval(ctx, `window.scrollTo(0, 600)`); err != nil {
		t.Fatalf("scrollTo(0, 600): %v", err)
	}
	h.waitForAnimationFrame(ctx)
	scrolledJPEG, err := h.CaptureJPEG(ctx, 85)
	if err != nil {
		t.Fatalf("CaptureJPEG after scroll: %v", err)
	}
	rs, gs, bs := decodeRGB(scrolledJPEG, 50, 50)
	t.Logf("scrolled(0,600) pixel(50,50) = (%d, %d, %d)", rs, gs, bs)
	if gs <= 200 || rs >= 50 || bs >= 50 {
		t.Fatalf("expected bright green at (50,50) when scrolled to y=600, got (%d,%d,%d)", rs, gs, bs)
	}
}

func TestExecuteActionAckDecouplesAXMetadataAndSkipsSelectEval(t *testing.T) {
	t.Parallel()
	// Generate a tiny valid JPEG for mocked Page.captureScreenshot.
	img := image.NewRGBA(image.Rect(0, 0, 64, 64))
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 75}); err != nil {
		t.Fatalf("jpeg.Encode: %v", err)
	}
	jpegB64 := base64.StdEncoding.EncodeToString(buf.Bytes())

	var (
		mu             sync.Mutex
		evalCount      int
		selectEvalSeen bool
		focusedType    = "text"
	)
	cdpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = c.CloseNow() }()
		ctx := r.Context()
		for {
			_, data, err := c.Read(ctx)
			if err != nil {
				return
			}
			var req struct {
				ID     int64          `json:"id"`
				Method string         `json:"method"`
				Params map[string]any `json:"params"`
			}
			if json.Unmarshal(data, &req) != nil {
				continue
			}
			var result any = map[string]any{}
			switch req.Method {
			case "Page.captureScreenshot":
				result = map[string]any{"data": jpegB64}
			case "Runtime.evaluate":
				expr, _ := req.Params["expression"].(string)
				mu.Lock()
				evalCount++
				if strings.Contains(expr, "el.selectedIndex") {
					selectEvalSeen = true
				}
				curType := focusedType
				mu.Unlock()
				switch {
				case expr == "document.title":
					time.Sleep(300 * time.Millisecond)
					result = map[string]any{"result": map[string]any{"value": "Async Title"}}
				case strings.Contains(expr, "requestAnimationFrame"):
					result = map[string]any{"result": map[string]any{"value": true}}
				case strings.Contains(expr, "controls"):
					time.Sleep(300 * time.Millisecond)
					result = map[string]any{"result": map[string]any{"value": map[string]any{
						"controls": []map[string]any{
							{"id": 1, "label": "Submit", "role": "AXButton", "x": 500, "y": 500, "w": 80, "h": 30},
						},
					}}}
				default:
					result = map[string]any{
						"result": map[string]any{"value": map[string]any{"tag": "INPUT", "input_type": curType}},
					}
				}
			}
			_ = writeJSON(ctx, c, map[string]any{"id": req.ID, "result": result})
		}
	}))
	defer cdpSrv.Close()

	var (
		hostMsgsMu  sync.Mutex
		frameMetas  []map[string]any
		frameMetaCh = make(chan map[string]any, 8)
		axInfoCh    = make(chan map[string]any, 8)
		axSnapCh    = make(chan struct{}, 4)
		frameBinCh  = make(chan int, 8)
	)
	hubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = c.CloseNow() }()
		ctx := r.Context()
		for {
			mt, data, err := c.Read(ctx)
			if err != nil {
				return
			}
			if r.URL.Path == "/frames" && mt == websocket.MessageBinary {
				select {
				case frameBinCh <- len(data):
				default:
				}
				continue
			}
			var msg map[string]any
			if json.Unmarshal(data, &msg) == nil {
				hostMsgsMu.Lock()
				switch msg["type"] {
				case "frame_meta":
					frameMetas = append(frameMetas, msg)
					select {
					case frameMetaCh <- msg:
					default:
					}
				case "ax_info":
					select {
					case axInfoCh <- msg:
					default:
					}
				case "ax_controls_snapshot":
					select {
					case axSnapCh <- struct{}{}:
					default:
					}
				}
				hostMsgsMu.Unlock()
			}
		}
	}))
	defer hubSrv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cdpConn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(cdpSrv.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial cdp: %v", err)
	}
	hostConn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(hubSrv.URL, "http")+"/host", nil)
	if err != nil {
		t.Fatalf("dial host: %v", err)
	}
	framesConn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(hubSrv.URL, "http")+"/frames", nil)
	if err != nil {
		t.Fatalf("dial frames: %v", err)
	}

	h := &Host{
		cfg:     Config{Width: 640, Height: 360},
		cdpConn: cdpConn,
		cdpDone: make(chan struct{}),
	}
	h.runtime().AttachSession(ctx, hostConn, framesConn)
	defer func() { _ = h.Close() }()
	go h.cdpReadLoop()

	start := time.Now()
	ack, err := h.ExecuteActionAck(ctx, protocol.ActionCommand{
		ID:    "fast-type-async-ax",
		Kind:  protocol.ActionTypeText,
		Speed: protocol.ActionSpeedFast,
		Args:  map[string]any{"text": "hello"},
	})
	elapsed := time.Since(start)
	if err != nil || !ack.OK || ack.PostBytes == 0 {
		t.Fatalf("ExecuteActionAck failed: ack=%+v err=%v", ack, err)
	}
	if elapsed >= 500*time.Millisecond {
		t.Fatalf("expected ExecuteActionAck to return without waiting on 600ms AX metadata evals, took %v", elapsed)
	}

	select {
	case n := <-frameBinCh:
		if n == 0 {
			t.Fatalf("expected non-empty binary frame")
		}
	case <-time.After(time.Second):
		t.Fatalf("expected binary frame delivered immediately on /frames")
	}

	select {
	case <-frameMetaCh:
	case <-time.After(time.Second):
		t.Fatalf("expected immediate frame_meta for type_text")
	}

	select {
	case axInfo := <-axInfoCh:
		if axInfo["focused_window"] != "Async Title" || axInfo["focused_app"] != "Chrome (Sandbox)" {
			t.Fatalf("unexpected async ax_info payload: %+v", axInfo)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("expected async ax_info after ExecuteActionAck")
	}

	select {
	case <-axSnapCh:
	case <-time.After(3 * time.Second):
		t.Fatalf("expected async ax_controls_snapshot after ExecuteActionAck")
	}

	hostMsgsMu.Lock()
	typeFrameMetaCount := len(frameMetas)
	hostMsgsMu.Unlock()
	if typeFrameMetaCount != 1 {
		t.Fatalf(
			"expected async AX refresh to emit ax_info without duplicating frame_meta, got %d frame_meta messages",
			typeFrameMetaCount,
		)
	}

	mu.Lock()
	sawSelect := selectEvalSeen
	focusedType = "password"
	mu.Unlock()
	if sawSelect {
		t.Fatalf("expected trySelectActiveOptionByPrefix to be skipped for focused <input>")
	}

	// Focus-changing click must inspect focused element synchronously so SecureInput is
	// immediately fresh in frame_meta without blocking on heavy async AX snapshot evals.
	clickStart := time.Now()
	clickAck, err := h.ExecuteActionAck(ctx, protocol.ActionCommand{
		ID:    "click-password-field",
		Kind:  protocol.ActionClick,
		Speed: protocol.ActionSpeedFast,
		Args:  map[string]any{"x": 400, "y": 300},
	})
	clickElapsed := time.Since(clickStart)
	if err != nil || !clickAck.OK || clickAck.PostBytes == 0 {
		t.Fatalf("click ExecuteActionAck failed: ack=%+v err=%v", clickAck, err)
	}
	if clickElapsed >= 500*time.Millisecond {
		t.Fatalf("expected click ExecuteActionAck not to block on 600ms async AX evals, took %v", clickElapsed)
	}

	select {
	case clickMeta := <-frameMetaCh:
		if clickMeta["secure_input"] != true || clickMeta["ax_role"] != "AXSecureTextField" {
			t.Fatalf("expected fresh synchronous SecureInput in click frame_meta, got %+v", clickMeta)
		}
	case <-time.After(time.Second):
		t.Fatalf("expected immediate frame_meta for click")
	}
}

func TestPipelineCDPCallsNeverRetriesInputOrPartialBatch(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var dialCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		dialCount.Add(1)
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		_ = c.CloseNow()
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	_ = conn.CloseNow()
	dialCount.Store(0)

	h := &Host{
		cfg:       Config{Width: 640, Height: 360},
		cdpConn:   conn,
		cdpDone:   make(chan struct{}),
		cdpPageWS: wsURL,
	}

	// 1. Input.* batch must NEVER reconnect/retry after a broken socket.
	err = h.pipelineCDPCalls(ctx, []cdpBatchCall{
		{method: "Input.dispatchKeyEvent", params: map[string]any{"type": "keyDown", "text": "a"}},
		{method: "Input.dispatchKeyEvent", params: map[string]any{"type": "keyUp", "text": "a"}},
	})
	if err == nil {
		t.Fatalf("expected error on closed CDP socket for Input.* batch")
	}
	if got := dialCount.Load(); got != 0 {
		t.Fatalf("expected 0 reconnect dials for Input.* batch, got %d", got)
	}

	// 2. Non-Input.* batch at failedIdx==0 reconnects at most ONCE (no unbounded recursion).
	err = h.pipelineCDPCalls(ctx, []cdpBatchCall{
		{method: "Runtime.evaluate", params: map[string]any{"expression": "1"}},
	})
	if err == nil {
		t.Fatalf("expected error when reconnected socket immediately closes")
	}
	if got := dialCount.Load(); got > 1 {
		t.Fatalf("expected at most 1 reconnect dial for non-Input.* batch, got %d", got)
	}
}

func TestCDPPushDecodedFrameDropsStaleFrameAndFailsClosedOnFocusInspectError(t *testing.T) {
	t.Parallel()

	if !isFocusChangingCDPAction(protocol.ActionTypeText) {
		t.Fatalf("expected ActionTypeText to be treated as focus-changing")
	}

	jpegA := makeUnitJPEG(t, 320, 180, 70, false)
	decA := vision.NewDecodedFrame(jpegA)
	jpegB := makeUnitJPEG(t, 320, 180, 70, true)
	decB := vision.NewDecodedFrame(jpegB)
	dhB, err := decB.FrameDiffHash()
	if err != nil {
		t.Fatalf("FrameDiffHash: %v", err)
	}

	var (
		cdpMu       sync.Mutex
		focusedType = "password"
		failEval    bool
	)
	slowTitleStarted := make(chan struct{})
	releaseSlowTitle := make(chan struct{})
	var slowTitleOnce sync.Once

	cdpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = c.CloseNow() }()
		ctx := r.Context()
		var wsWriteMu sync.Mutex
		replyJSON := func(v any) {
			wsWriteMu.Lock()
			defer wsWriteMu.Unlock()
			_ = writeJSON(ctx, c, v)
		}
		for {
			_, data, err := c.Read(ctx)
			if err != nil {
				return
			}
			var req struct {
				ID     int64          `json:"id"`
				Method string         `json:"method"`
				Params map[string]any `json:"params"`
			}
			if json.Unmarshal(data, &req) != nil {
				continue
			}
			if req.Method != "Runtime.evaluate" {
				replyJSON(map[string]any{"id": req.ID, "result": map[string]any{}})
				continue
			}
			expr, _ := req.Params["expression"].(string)
			cdpMu.Lock()
			shouldFail := failEval
			curType := focusedType
			cdpMu.Unlock()
			if shouldFail {
				replyJSON(map[string]any{
					"id":    req.ID,
					"error": map[string]any{"code": -32000, "message": "eval failed"},
				})
				continue
			}
			switch {
			case expr == "document.title":
				reqID := req.ID
				isFirstTitle := false
				slowTitleOnce.Do(func() {
					isFirstTitle = true
					close(slowTitleStarted)
				})
				if isFirstTitle {
					go func() {
						select {
						case <-releaseSlowTitle:
						case <-ctx.Done():
							return
						}
						replyJSON(map[string]any{
							"id":     reqID,
							"result": map[string]any{"result": map[string]any{"value": "Stale Title"}},
						})
					}()
				} else {
					replyJSON(map[string]any{
						"id":     reqID,
						"result": map[string]any{"result": map[string]any{"value": "Fresh Title"}},
					})
				}
			case strings.Contains(expr, "controls"):
				replyJSON(map[string]any{
					"id": req.ID,
					"result": map[string]any{"result": map[string]any{"value": map[string]any{
						"controls": []map[string]any{},
					}}},
				})
			default:
				replyJSON(map[string]any{
					"id": req.ID,
					"result": map[string]any{"result": map[string]any{"value": map[string]any{
						"tag":        "INPUT",
						"input_type": curType,
					}}},
				})
			}
		}
	}))
	defer cdpSrv.Close()

	frameMetaCh := make(chan map[string]any, 16)
	frameBinCh := make(chan uint32, 16)
	hubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = c.CloseNow() }()
		ctx := r.Context()
		for {
			mt, data, err := c.Read(ctx)
			if err != nil {
				return
			}
			if r.URL.Path == "/frames" && mt == websocket.MessageBinary {
				if fid, _, _, _, err := protocol.ParseBinaryVideoFrame(data); err == nil {
					frameBinCh <- fid
				}
				continue
			}
			var msg map[string]any
			if json.Unmarshal(data, &msg) == nil && msg["type"] == "frame_meta" {
				frameMetaCh <- msg
			}
		}
	}))
	defer hubSrv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	cdpConn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(cdpSrv.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial cdp: %v", err)
	}
	hostConn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(hubSrv.URL, "http")+"/host", nil)
	if err != nil {
		t.Fatalf("dial host: %v", err)
	}
	defer func() { _ = hostConn.CloseNow() }()
	framesConn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(hubSrv.URL, "http")+"/frames", nil)
	if err != nil {
		t.Fatalf("dial frames: %v", err)
	}
	defer func() { _ = framesConn.CloseNow() }()

	h := &Host{
		cfg:       Config{Width: 320, Height: 180},
		cdpConn:   cdpConn,
		cdpDone:   make(chan struct{}),
		lastTitle: "Fresh Title",
	}
	h.runtime().AttachSession(ctx, hostConn, framesConn)
	defer func() { _ = h.Close() }()
	go h.cdpReadLoop()

	// 1. Start slow pushDecodedFrame (frame 1); it allocates frameID=1 and blocks in pageTitle.
	slowErrCh := make(chan error, 1)
	go func() {
		slowErrCh <- h.pushDecodedFrame(ctx, jpegA, decA, true)
	}()

	select {
	case <-slowTitleStarted:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for slow pushDecodedFrame to enter pageTitle")
	}

	// 2. While frame 1 is blocked, push newer frame 2 via pushDecodedFrameFast with SecureInput=true.
	if err := h.pushDecodedFrameFast(ctx, jpegB, dhB, true); err != nil {
		t.Fatalf("pushDecodedFrameFast: %v", err)
	}

	select {
	case meta := <-frameMetaCh:
		if gotID := int64(meta["frame_id"].(float64)); gotID != 2 {
			t.Fatalf("expected frame_meta frame_id=2, got %d", gotID)
		}
		if meta["secure_input"] != true || meta["ax_role"] != "AXSecureTextField" {
			t.Fatalf("expected SecureInput=true AXSecureTextField on frame 2, got %+v", meta)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for frame 2 frame_meta")
	}
	select {
	case fid := <-frameBinCh:
		if fid != 2 {
			t.Fatalf("expected binary frame_id=2, got %d", fid)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for frame 2 binary payload")
	}

	// Wait for frame 2's async AX refresh to settle before mutating focus to "text".
	h.axRefreshWG.Wait()

	// 3. Switch focusedType to non-secure "text" and release stale frame 1.
	cdpMu.Lock()
	focusedType = "text"
	cdpMu.Unlock()
	close(releaseSlowTitle)

	select {
	case err := <-slowErrCh:
		if err != nil {
			t.Fatalf("stale pushDecodedFrame returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for stale pushDecodedFrame to finish")
	}

	// Stale frame 1 must NOT overwrite lastAX/lastTitle and must NOT emit on /host or /frames.
	h.mu.Lock()
	gotAX := h.lastAX
	gotTitle := h.lastTitle
	h.mu.Unlock()
	_, gotEmitted := h.runtime().FrameIDs()
	if !gotAX.SecureInput || gotAX.Role != "AXSecureTextField" {
		t.Fatalf("stale frame 1 overwrote lastAX: got %+v, want AXSecureTextField SecureInput=true", gotAX)
	}
	if gotTitle != "Fresh Title" {
		t.Fatalf("stale frame 1 overwrote lastTitle: got %q, want %q", gotTitle, "Fresh Title")
	}
	if gotEmitted != 2 {
		t.Fatalf("expected lastEmittedFrameID=2, got %d", gotEmitted)
	}
	select {
	case meta := <-frameMetaCh:
		t.Fatalf("unexpected stale frame_meta emitted after frame 2: %+v", meta)
	case fid := <-frameBinCh:
		t.Fatalf("unexpected stale binary frame %d emitted after frame 2", fid)
	case <-time.After(50 * time.Millisecond):
	}

	// 4. pushDecodedFrameFast must fail closed on SecureInput when InspectFocusedElement errors.
	h.mu.Lock()
	h.lastAX = AXInspection{Role: "AXTextField", SecureInput: false}
	h.mu.Unlock()
	cdpMu.Lock()
	failEval = true
	cdpMu.Unlock()

	if err := h.pushDecodedFrameFast(ctx, jpegB, dhB, true); err != nil {
		t.Fatalf("pushDecodedFrameFast (eval error): %v", err)
	}
	select {
	case meta := <-frameMetaCh:
		if meta["secure_input"] != true {
			t.Fatalf("expected fail-closed secure_input=true on InspectFocusedElement error, got %+v", meta)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for fail-closed frame_meta")
	}
	select {
	case fid := <-frameBinCh:
		if fid != 3 {
			t.Fatalf("expected binary frame_id=3, got %d", fid)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for frame 3 binary payload")
	}
	h.axRefreshWG.Wait()
	h.mu.Lock()
	failClosedSecure := h.lastAX.SecureInput
	h.mu.Unlock()
	if !failClosedSecure {
		t.Fatalf("expected h.lastAX.SecureInput=true after failed focus inspection")
	}
}

func TestBrowserActSensitiveFieldGuardsAndPressRejection(t *testing.T) {
	t.Parallel()

	var (
		mu              sync.Mutex
		capturedExprs   []string
		dispatchedKeys  []string
		sensitiveActive bool
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/json/version" {
			_ = json.NewEncoder(w).Encode(map[string]string{
				"webSocketDebuggerUrl": "ws://127.0.0.1:9222/devtools/browser/sens-mock",
			})
			return
		}
		if r.URL.Path == "/devtools/browser/sens-mock" {
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer func() { _ = conn.Close(websocket.StatusNormalClosure, "") }()
			for {
				_, data, err := conn.Read(r.Context())
				if err != nil {
					return
				}
				var req struct {
					ID     int64          `json:"id"`
					Method string         `json:"method"`
					Params map[string]any `json:"params"`
				}
				if json.Unmarshal(data, &req) != nil {
					continue
				}
				var result any
				switch req.Method {
				case "Target.getTargets":
					result = map[string]any{
						"targetInfos": []map[string]any{
							{"targetId": "tab-1", "type": "page", "title": "Vault", "url": "http://vault.test/login"},
						},
					}
				case "Target.attachToTarget":
					result = map[string]any{"sessionId": "sess-sens-1"}
				case "Target.detachFromTarget":
					result = map[string]any{}
				case "Input.dispatchKeyEvent":
					mu.Lock()
					typ, _ := req.Params["type"].(string)
					key, _ := req.Params["key"].(string)
					dispatchedKeys = append(dispatchedKeys, typ+":"+key)
					mu.Unlock()
					result = map[string]any{}
				case "Runtime.evaluate":
					expr, _ := req.Params["expression"].(string)
					mu.Lock()
					capturedExprs = append(capturedExprs, expr)
					isSens := sensitiveActive
					mu.Unlock()
					switch {
					case expr == "document.visibilityState":
						result = map[string]any{"result": map[string]any{"type": "string", "value": "visible"}}
					case strings.Contains(expr, `"op":"press_check"`):
						if isSens {
							result = map[string]any{
								"result": map[string]any{
									"type":  "string",
									"value": `{"ok":false,"error":"protected password or payment field cannot receive key presses automatically: input(Password)"}`,
								},
							}
						} else {
							result = map[string]any{
								"result": map[string]any{
									"type":  "string",
									"value": `{"ok":true,"target":"input(Search)"}`,
								},
							}
						}
					case strings.Contains(expr, "const op ="):
						result = map[string]any{
							"result": map[string]any{"type": "string", "value": `{"ok":true,"target":"input(field)"}`},
						}
					default:
						result = map[string]any{"result": map[string]any{"type": "string", "value": ""}}
					}
				}
				respBytes, _ := json.Marshal(map[string]any{"id": req.ID, "result": result})
				_ = conn.Write(r.Context(), websocket.MessageText, respBytes)
			}
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	ai, err := NewAttachedInspector(srv.URL)
	if err != nil {
		t.Fatalf("NewAttachedInspector: %v", err)
	}
	defer func() { _ = ai.Close() }()

	// When deepActive() is sensitive, press MUST be rejected without calling Input.dispatchKeyEvent.
	mu.Lock()
	sensitiveActive = true
	mu.Unlock()

	res, err := ai.ExecuteDOMBatch(context.Background(), 0, []BrowserActOp{
		{Op: "press", Value: "Enter"},
	})
	if err != nil {
		t.Fatalf("ExecuteDOMBatch: %v", err)
	}
	if res.OK || len(res.Steps) != 1 || !strings.Contains(res.Steps[0].Error, "protected password or payment field") {
		t.Fatalf("expected sensitive press to be rejected, got ok=%v steps=%+v", res.OK, res.Steps)
	}
	mu.Lock()
	if len(dispatchedKeys) != 0 {
		t.Fatalf("Input.dispatchKeyEvent must not run on sensitive field, got %v", dispatchedKeys)
	}
	var domJS string
	for _, e := range capturedExprs {
		if strings.Contains(e, "function isSensitiveField") {
			domJS = e
			break
		}
	}
	mu.Unlock()
	if domJS == "" {
		t.Fatal("expected evalDOMActionJS to define shared isSensitiveField helper")
	}

	// Verify shared helper checks password + sensitive autocomplete tokens and runs before el.focus() in all ops.
	for _, tok := range []string{"typ === 'password'", "cc-", "one-time-code", "current-password", "new-password"} {
		if !strings.Contains(domJS, tok) {
			t.Fatalf("isSensitiveField missing check for %q", tok)
		}
	}
	for _, branch := range []struct {
		name  string
		start string
		end   string
	}{
		{"replace_text", "if (op.op === 'replace_text' || op.op === 'replace_verify') {", "if (op.op === 'focus') {"},
		{"focus", "if (op.op === 'focus') {", "if (op.op === 'click') {"},
		{"fill", "if (op.op === 'fill') {", "if (op.op === 'select') {"},
		{"select", "if (op.op === 'select') {", "return JSON.stringify({ ok: false, error: 'unknown op:"},
	} {
		i0 := strings.Index(domJS, branch.start)
		i1 := strings.Index(domJS, branch.end)
		if i0 < 0 || i1 <= i0 {
			t.Fatalf("could not locate %s branch in evalDOMActionJS", branch.name)
		}
		seg := domJS[i0:i1]
		sensIdx := strings.Index(seg, "isSensitiveField(el)")
		if sensIdx < 0 {
			t.Fatalf("%s branch missing isSensitiveField(el) check", branch.name)
		}
		if focusIdx := strings.Index(seg, "el.focus()"); focusIdx >= 0 && focusIdx < sensIdx {
			t.Fatalf("%s branch calls el.focus() before isSensitiveField(el)", branch.name)
		}
	}
}

func TestCDPSecureInputFailClosedOnDispatchPushAndAsyncRefresh(t *testing.T) {
	t.Parallel()

	var (
		cdpMu          sync.Mutex
		insertTextHits int
		failInspect    = true
	)
	frameMetaCh := make(chan map[string]any, 8)
	axInfoCh := make(chan map[string]any, 8)
	frameBinCh := make(chan uint32, 8)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /cdp", func(w http.ResponseWriter, r *http.Request) {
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
			var req struct {
				ID     int64          `json:"id"`
				Method string         `json:"method"`
				Params map[string]any `json:"params"`
			}
			if json.Unmarshal(data, &req) != nil {
				continue
			}
			if req.Method == "Input.insertText" {
				cdpMu.Lock()
				insertTextHits++
				cdpMu.Unlock()
			}
			if req.Method == "Runtime.evaluate" {
				expr, _ := req.Params["expression"].(string)
				cdpMu.Lock()
				shouldFail := failInspect
				cdpMu.Unlock()
				if strings.Contains(expr, "document.activeElement") && shouldFail {
					resp, _ := json.Marshal(map[string]any{
						"id": req.ID,
						"error": map[string]any{
							"code":    -32000,
							"message": "execution context destroyed",
						},
					})
					_ = c.Write(r.Context(), websocket.MessageText, resp)
					continue
				}
				if expr == "document.title" {
					resp, _ := json.Marshal(map[string]any{
						"id":     req.ID,
						"result": map[string]any{"result": map[string]any{"value": "Sandbox Page"}},
					})
					_ = c.Write(r.Context(), websocket.MessageText, resp)
					continue
				}
				resp, _ := json.Marshal(map[string]any{
					"id":     req.ID,
					"result": map[string]any{"result": map[string]any{"value": `{"controls":[]}`}},
				})
				_ = c.Write(r.Context(), websocket.MessageText, resp)
				continue
			}
			resp, _ := json.Marshal(map[string]any{"id": req.ID, "result": map[string]any{}})
			_ = c.Write(r.Context(), websocket.MessageText, resp)
		}
	})
	mux.HandleFunc("GET /host", func(w http.ResponseWriter, r *http.Request) {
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
			var m map[string]any
			if json.Unmarshal(data, &m) == nil {
				switch m["type"] {
				case "frame_meta":
					frameMetaCh <- m
				case "ax_info":
					axInfoCh <- m
				}
			}
		}
	})
	mux.HandleFunc("GET /frames", func(w http.ResponseWriter, r *http.Request) {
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
				if fid, _, _, _, err := protocol.ParseBinaryVideoFrame(data); err == nil {
					frameBinCh <- fid
				}
			}
		}
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()
	wsBase := "ws" + strings.TrimPrefix(srv.URL, "http")

	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()

	cdpConn, _, err := websocket.Dial(ctx, wsBase+"/cdp", nil)
	if err != nil {
		t.Fatalf("dial /cdp: %v", err)
	}
	hostConn, _, err := websocket.Dial(ctx, wsBase+"/host", nil)
	if err != nil {
		t.Fatalf("dial /host: %v", err)
	}
	framesConn, _, err := websocket.Dial(ctx, wsBase+"/frames", nil)
	if err != nil {
		t.Fatalf("dial /frames: %v", err)
	}

	h := &Host{
		cfg:       Config{Width: 640, Height: 480},
		cdpConn:   cdpConn,
		cdpDone:   make(chan struct{}),
		cdpStopCh: make(chan struct{}),
	}
	h.runtime().AttachSession(ctx, hostConn, framesConn)
	defer func() { _ = h.Close() }()
	go h.cdpReadLoop()

	// 1. dispatchAction(ActionTypeText) must fail closed when InspectFocusedElement errors.
	_, err = h.dispatchAction(ctx, protocol.ActionCommand{
		Kind: protocol.ActionTypeText,
		Args: map[string]any{"text": "hunter2"},
	}, 0, 0, false, false)
	if err == nil || !strings.Contains(err.Error(), "blocked") {
		t.Fatalf("expected ActionTypeText to fail closed when InspectFocusedElement errors, got err=%v", err)
	}
	cdpMu.Lock()
	hits := insertTextHits
	cdpMu.Unlock()
	if hits != 0 {
		t.Fatalf("Input.insertText must not be called when InspectFocusedElement fails, got %d hits", hits)
	}

	// 2. pushDecodedFrame must fail closed (SecureInput=true) and persist on h.lastAX.
	imgA := image.NewRGBA(image.Rect(0, 0, 64, 64))
	for y := 0; y < 64; y++ {
		for x := 0; x < 64; x++ {
			imgA.SetRGBA(x, y, color.RGBA{R: 120, G: 40, B: 80, A: 255})
		}
	}
	var bufA bytes.Buffer
	if err := jpeg.Encode(&bufA, imgA, &jpeg.Options{Quality: 80}); err != nil {
		t.Fatalf("jpeg.Encode: %v", err)
	}
	jpegA := bufA.Bytes()
	h.mu.Lock()
	h.lastAX = AXInspection{Role: "AXTextField", SecureInput: false}
	h.mu.Unlock()
	if err := h.pushDecodedFrame(ctx, jpegA, vision.NewDecodedFrame(jpegA), true); err != nil {
		t.Fatalf("pushDecodedFrame: %v", err)
	}
	select {
	case meta := <-frameMetaCh:
		if meta["secure_input"] != true {
			t.Fatalf("pushDecodedFrame must emit secure_input=true on error, got %+v", meta)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for frame_meta")
	}
	<-frameBinCh
	h.mu.Lock()
	persisted := h.lastAX.SecureInput
	h.mu.Unlock()
	if !persisted {
		t.Fatal("pushDecodedFrame must persist h.lastAX.SecureInput=true on error")
	}

	// 3. scheduleAsyncAXRefresh must fail closed (SecureInput=true) and emit ax_info.
	h.mu.Lock()
	h.lastAX = AXInspection{Role: "AXTextField", SecureInput: false}
	h.mu.Unlock()
	fid, _ := h.runtime().FrameIDs()
	h.scheduleAsyncAXRefresh(fid)
	select {
	case info := <-axInfoCh:
		if info["secure_input"] != true {
			t.Fatalf("scheduleAsyncAXRefresh must emit secure_input=true on error, got %+v", info)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for ax_info from scheduleAsyncAXRefresh")
	}
	h.mu.Lock()
	persistedAsync := h.lastAX.SecureInput
	h.mu.Unlock()
	if !persistedAsync {
		t.Fatal("scheduleAsyncAXRefresh must persist h.lastAX.SecureInput=true on error")
	}
}

func TestCallCDPPerCallTimeoutPreservesSharedWebSocket(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
			var req struct {
				ID     int64  `json:"id"`
				Method string `json:"method"`
			}
			if json.Unmarshal(data, &req) != nil {
				continue
			}
			if req.Method == "Runtime.evaluate" {
				// Simulate slow rAF exceeding waitForAnimationFrame's 60ms timeout.
				time.Sleep(150 * time.Millisecond)
			}
			resp, _ := json.Marshal(map[string]any{
				"id":     req.ID,
				"result": map[string]any{"ok": true},
			})
			_ = c.Write(r.Context(), websocket.MessageText, resp)
		}
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}

	h := &Host{
		cfg:       Config{Width: 640, Height: 480},
		cdpConn:   conn,
		cdpDone:   make(chan struct{}),
		cdpStopCh: make(chan struct{}),
	}
	defer func() { _ = h.Close() }()
	go h.cdpReadLoop()

	// 1. Short per-call timeout fires while waiting for RPC reply.
	shortCtx, shortCancel := context.WithTimeout(ctx, 30*time.Millisecond)
	_, err = h.callCDP(shortCtx, "Runtime.evaluate", map[string]any{"expression": "1+1"})
	shortCancel()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded on slow RPC, got %v", err)
	}

	// 2. The shared CDP WebSocket must remain alive for subsequent calls.
	if _, err := h.callCDP(ctx, "Page.enable", nil); err != nil {
		t.Fatalf("shared CDP WS was killed by prior per-call timeout: %v", err)
	}
}

func TestCDPClickAndDragAlwaysReleaseMouseOnCancel(t *testing.T) {
	t.Parallel()

	var (
		mu              sync.Mutex
		events          []string
		cancelOnPress   context.CancelFunc
		cancelOnDragMov context.CancelFunc
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
			var req struct {
				ID     int64          `json:"id"`
				Method string         `json:"method"`
				Params map[string]any `json:"params"`
			}
			if json.Unmarshal(data, &req) != nil {
				continue
			}
			if req.Method == "Input.dispatchMouseEvent" {
				typ, _ := req.Params["type"].(string)
				mu.Lock()
				events = append(events, typ)
				if typ == "mousePressed" && cancelOnPress != nil {
					cancelOnPress()
					cancelOnPress = nil
				}
				if typ == "mouseMoved" && req.Params["buttons"] == float64(1) && cancelOnDragMov != nil {
					cancelOnDragMov()
					cancelOnDragMov = nil
				}
				mu.Unlock()
			}
			resp, _ := json.Marshal(map[string]any{"id": req.ID, "result": map[string]any{}})
			_ = c.Write(r.Context(), websocket.MessageText, resp)
		}
	}))
	defer srv.Close()

	baseCtx, baseCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer baseCancel()
	conn, _, err := websocket.Dial(baseCtx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	h := &Host{
		cfg:       Config{Width: 1000, Height: 1000},
		cdpConn:   conn,
		cdpDone:   make(chan struct{}),
		cdpStopCh: make(chan struct{}),
	}
	defer func() { _ = h.Close() }()
	go h.cdpReadLoop()

	// 1. ActionClick cancelled right after mousePressed MUST still dispatch mouseReleased.
	clickCtx, clickCancel := context.WithCancel(baseCtx)
	mu.Lock()
	events = nil
	cancelOnPress = clickCancel
	mu.Unlock()
	_, _ = h.dispatchAction(clickCtx, protocol.ActionCommand{
		Kind:  protocol.ActionClick,
		Speed: protocol.ActionSpeedFast,
		Args:  map[string]any{"x": 100, "y": 100},
	}, 100, 100, true, true)
	mu.Lock()
	clickEvents := append([]string(nil), events...)
	mu.Unlock()
	if !strings.Contains(strings.Join(clickEvents, ","), "mouseReleased") {
		t.Fatalf("ActionClick cancelled after mousePressed did not dispatch mouseReleased: %v", clickEvents)
	}

	// 2. ActionDrag cancelled mid-drag MUST still dispatch mouseReleased.
	dragCtx, dragCancel := context.WithCancel(baseCtx)
	mu.Lock()
	events = nil
	cancelOnDragMov = dragCancel
	mu.Unlock()
	_, err = h.dispatchAction(dragCtx, protocol.ActionCommand{
		Kind:  protocol.ActionDrag,
		Speed: protocol.ActionSpeedDeliberate,
		Args:  map[string]any{"x": 100, "y": 100, "to_x": 500, "to_y": 500},
	}, 100, 100, true, true)
	if err == nil {
		t.Fatal("expected cancelled ActionDrag to return error")
	}
	mu.Lock()
	dragEvents := append([]string(nil), events...)
	mu.Unlock()
	if !strings.Contains(strings.Join(dragEvents, ","), "mouseReleased") {
		t.Fatalf("ActionDrag cancelled mid-drag did not dispatch mouseReleased: %v", dragEvents)
	}

	// 3. Multi-point ActionDrag dispatches mousePressed at p0, passes through p1, and releases once at p2.
	type mouseEvt struct {
		typ     string
		x, y    float64
		buttons float64
	}
	var mpMu sync.Mutex
	var mpEvts []mouseEvt
	mpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = c.CloseNow() }()
		ctx := r.Context()
		for {
			_, data, err := c.Read(ctx)
			if err != nil {
				return
			}
			var req struct {
				ID     int64          `json:"id"`
				Method string         `json:"method"`
				Params map[string]any `json:"params"`
			}
			if json.Unmarshal(data, &req) != nil {
				continue
			}
			if req.Method == "Input.dispatchMouseEvent" {
				typ, _ := req.Params["type"].(string)
				ex, _ := req.Params["x"].(float64)
				ey, _ := req.Params["y"].(float64)
				btn, _ := req.Params["buttons"].(float64)
				mpMu.Lock()
				mpEvts = append(mpEvts, mouseEvt{typ: typ, x: ex, y: ey, buttons: btn})
				mpMu.Unlock()
			}
			resp, _ := json.Marshal(map[string]any{"id": req.ID, "result": map[string]any{}})
			_ = c.Write(ctx, websocket.MessageText, resp)
		}
	}))
	defer mpSrv.Close()
	mpConn, _, err := websocket.Dial(baseCtx, "ws"+strings.TrimPrefix(mpSrv.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial mpSrv: %v", err)
	}
	hMP := &Host{
		cfg:       Config{Width: 1000, Height: 1000},
		cdpConn:   mpConn,
		cdpDone:   make(chan struct{}),
		cdpStopCh: make(chan struct{}),
	}
	defer func() { _ = hMP.Close() }()
	go hMP.cdpReadLoop()

	if _, err := hMP.dispatchAction(baseCtx, protocol.ActionCommand{
		Kind:  protocol.ActionDrag,
		Speed: protocol.ActionSpeedFast,
		Args: map[string]any{
			"x":      100,
			"y":      500,
			"to_x":   500,
			"to_y":   500,
			"points": [][2]int{{100, 500}, {300, 200}, {500, 500}},
		},
	}, 100, 500, true, true); err != nil {
		t.Fatalf("multi-point ActionDrag failed: %v", err)
	}
	mpMu.Lock()
	gotEvts := append([]mouseEvt(nil), mpEvts...)
	mpMu.Unlock()
	presses, releases := 0, 0
	sawMid := false
	var pressEvt, relEvt mouseEvt
	for _, ev := range gotEvts {
		switch ev.typ {
		case "mousePressed":
			presses++
			pressEvt = ev
		case "mouseReleased":
			releases++
			relEvt = ev
		case "mouseMoved":
			if ev.buttons == 1 && math.Abs(ev.x-300) < 2 && math.Abs(ev.y-200) < 2 {
				sawMid = true
			}
		}
	}
	if presses != 1 || releases != 1 {
		t.Fatalf("expected exactly 1 press and 1 release, got presses=%d releases=%d", presses, releases)
	}
	if math.Abs(pressEvt.x-100) > 2 || math.Abs(pressEvt.y-500) > 2 {
		t.Fatalf("unexpected press coords: %+v", pressEvt)
	}
	if !sawMid {
		t.Fatalf("expected mouseMoved with buttons=1 passing through midpoint (300,200), got %+v", gotEvts)
	}
	if math.Abs(relEvt.x-500) > 2 || math.Abs(relEvt.y-500) > 2 {
		t.Fatalf("unexpected release coords: %+v", relEvt)
	}
}

func TestReconnectCDPDoesNotInstallConnAfterClose(t *testing.T) {
	t.Parallel()

	dialEntered := make(chan struct{})
	releaseDial := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(dialEntered)
		<-releaseDial
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = c.CloseNow() }()
		_, _, _ = c.Read(r.Context())
	}))
	defer srv.Close()

	h := &Host{
		cfg:       Config{Width: 640, Height: 480},
		cdpPageWS: "ws" + strings.TrimPrefix(srv.URL, "http"),
		cdpDone:   make(chan struct{}),
		cdpStopCh: make(chan struct{}),
	}

	reconnErr := make(chan error, 1)
	go func() {
		reconnErr <- h.reconnectCDP(context.Background(), nil)
	}()

	<-dialEntered
	if err := h.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	close(releaseDial)

	err := <-reconnErr
	if err == nil {
		t.Fatal("expected reconnectCDP to fail after Close")
	}
	h.cdpConnMu.RLock()
	leakedConn := h.cdpConn
	h.cdpConnMu.RUnlock()
	if leakedConn != nil {
		t.Fatal("reconnectCDP installed newConn after Host.Close")
	}
}

func writeJSON(ctx context.Context, conn *websocket.Conn, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return conn.Write(ctx, websocket.MessageText, b)
}

// TestMCUAlignedCropClipMatchesFullFrameDHash locks in the VoiceB fix: snapping
// CDP's clipped JPEG origin to 16-pixel 4:2:0 MCU boundaries keeps the DCT grid
// identical to the full-frame JPEG so flat white/gray buttons do not spuriously
// fail anti-stale dHash verification with distance > 8.
func TestMCUAlignedCropClipMatchesFullFrameDHash(t *testing.T) {
	// Synthesize a 1280x826 page matching CanvasStudio Pro's flat light-gray
	// sidebar (#f8fafc) and white Brush button (#ffffff with #94a3b8 border)
	// around normalized (53, 234) -> px (68, 193), left=4, top=129 (non-MCU).
	full := image.NewRGBA(image.Rect(0, 0, 1280, 826))
	bg := color.RGBA{R: 0xf8, G: 0xfa, B: 0xfc, A: 0xff}
	white := color.RGBA{R: 0xff, G: 0xff, B: 0xff, A: 0xff}
	border := color.RGBA{R: 0x94, G: 0xa3, B: 0xb8, A: 0xff}
	for y := 0; y < 826; y++ {
		for x := 0; x < 1280; x++ {
			full.SetRGBA(x, y, bg)
		}
	}
	for y := 172; y < 214; y++ {
		for x := 10; x < 126; x++ {
			c := white
			if y == 172 || y == 213 || x == 10 || x == 125 {
				c = border
			}
			full.SetRGBA(x, y, c)
		}
	}

	var fullBuf bytes.Buffer
	if err := jpeg.Encode(&fullBuf, full, &jpeg.Options{Quality: defaultJPEGQuality}); err != nil {
		t.Fatalf("encode full jpeg: %v", err)
	}
	fullHash, err := vision.CropDHash(fullBuf.Bytes(), 53, 234, 128)
	if err != nil {
		t.Fatalf("full CropDHash: %v", err)
	}

	clip, subRect := mcuAlignedCropClip(53, 234, 1280, 826, 128)
	cx, cy := int(clip["x"].(float64)), int(clip["y"].(float64))
	cw, ch := int(clip["width"].(float64)), int(clip["height"].(float64))
	if cx%16 != 0 || cy%16 != 0 {
		t.Fatalf("clip origin (%d,%d) must be 16-pixel MCU-aligned", cx, cy)
	}
	// Render the clipped sub-image exactly as Chrome Page.captureScreenshot(clip) does.
	clipped := image.NewRGBA(image.Rect(0, 0, cw, ch))
	for y := 0; y < ch; y++ {
		for x := 0; x < cw; x++ {
			clipped.SetRGBA(x, y, full.RGBAAt(cx+x, cy+y))
		}
	}
	var clipBuf bytes.Buffer
	if err := jpeg.Encode(&clipBuf, clipped, &jpeg.Options{Quality: defaultJPEGQuality}); err != nil {
		t.Fatalf("encode clip jpeg: %v", err)
	}
	dec, err := jpeg.Decode(bytes.NewReader(clipBuf.Bytes()))
	if err != nil {
		t.Fatalf("decode clip jpeg: %v", err)
	}
	type subImager interface {
		SubImage(r image.Rectangle) image.Image
	}
	clipHash, err := vision.CropDHashFromImage(dec.(subImager).SubImage(subRect), 500, 500, 128)
	if err != nil {
		t.Fatalf("clip CropDHashFromImage: %v", err)
	}
	if dist := vision.HammingDistance(fullHash, clipHash); dist != 0 {
		t.Fatalf("MCU-aligned crop dHash distance = %d, want 0 (full=%s clip=%s)", dist, fullHash, clipHash)
	}
}
