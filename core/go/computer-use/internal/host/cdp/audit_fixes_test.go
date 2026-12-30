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
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/core/go/computer-use/internal/vision"
)

func makeOversizedNoisyJPEG(t *testing.T, w, h int) []byte {
	t.Helper()
	rng := rand.New(rand.NewSource(42))
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	_, _ = rng.Read(img.Pix)
	for i := 3; i < len(img.Pix); i += 4 {
		img.Pix[i] = 255
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 98}); err != nil {
		t.Fatalf("encode oversized jpeg: %v", err)
	}
	if buf.Len() <= protocol.MaxJPEGFrameBytes {
		t.Fatalf("test fixture jpeg must exceed MaxJPEGFrameBytes (%d), got %d", protocol.MaxJPEGFrameBytes, buf.Len())
	}
	return buf.Bytes()
}

func makeSolidJPEG(t *testing.T, w, h int, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	rowBytes := w * 4
	firstRow := img.Pix[:rowBytes]
	for i := 0; i < rowBytes; i += 4 {
		firstRow[i] = c.R
		firstRow[i+1] = c.G
		firstRow[i+2] = c.B
		firstRow[i+3] = c.A
	}
	for y := 1; y < h; y++ {
		copy(img.Pix[y*img.Stride:y*img.Stride+rowBytes], firstRow)
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 70}); err != nil {
		t.Fatalf("encode solid jpeg: %v", err)
	}
	return buf.Bytes()
}

// S3-2: cancel_action stops wait_for_change(then_click) before clicking, WS read loop
// is never blocked by long actions, actions execute in FIFO order with dedupe, and
// cancel_actions cancels both in-flight and queued actions.
func TestCDPCancelActionStopsWaitForChangeBeforeThenClick(t *testing.T) {
	t.Parallel()

	blackB64 := base64.StdEncoding.EncodeToString(makeSolidJPEG(t, 128, 128, color.RGBA{R: 10, G: 10, B: 10, A: 255}))
	whiteB64 := base64.StdEncoding.EncodeToString(
		makeSolidJPEG(t, 128, 128, color.RGBA{R: 250, G: 250, B: 250, A: 255}),
	)

	var (
		mu             sync.Mutex
		shotCount      int
		mouseEvents    []string
		secondShotSeen = make(chan struct{})
		releaseSecond  = make(chan struct{})
	)

	cdpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
			var res any = map[string]any{}
			switch req.Method {
			case "Page.captureScreenshot":
				mu.Lock()
				shotCount++
				n := shotCount
				mu.Unlock()
				if n == 1 {
					res = map[string]any{"data": blackB64}
				} else {
					if n == 2 {
						close(secondShotSeen)
						<-releaseSecond
					}
					res = map[string]any{"data": whiteB64}
				}
			case "Input.dispatchMouseEvent":
				typ, _ := req.Params["type"].(string)
				mu.Lock()
				mouseEvents = append(mouseEvents, typ)
				mu.Unlock()
			}
			_ = writeJSON(ctx, c, map[string]any{"id": req.ID, "result": res})
		}
	}))
	defer cdpSrv.Close()

	actionResults := make(chan map[string]any, 16)
	hubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
			var msg map[string]any
			if json.Unmarshal(data, &msg) == nil && msg["type"] == "action_result" {
				actionResults <- msg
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
	hostConn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(hubSrv.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial host: %v", err)
	}
	defer func() { _ = hostConn.CloseNow() }()

	h := &Host{
		cfg:       Config{Width: 1280, Height: 720},
		cdpConn:   cdpConn,
		cdpDone:   make(chan struct{}),
		cdpStopCh: make(chan struct{}),
	}
	h.runtime().AttachSession(ctx, hostConn, nil)
	defer func() { _ = h.Close() }()
	go h.cdpReadLoop()

	// Enqueue wait_for_change(then_click=true). handleHostControl must return immediately!
	start := time.Now()
	wfcRaw, _ := json.Marshal(map[string]any{
		"type": "action",
		"command": map[string]any{
			"id":   "wfc-1",
			"kind": "wait_for_change",
			"args": map[string]any{
				"x":          500,
				"y":          500,
				"timeout_ms": 5000,
				"then_click": true,
				"click_x":    500,
				"click_y":    500,
			},
		},
	})
	h.handleHostControl(ctx, wfcRaw)
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Fatalf("handleHostControl blocked read loop for %v", elapsed)
	}

	// Duplicate action ID must be ignored (seenActions dedupe).
	h.handleHostControl(ctx, wfcRaw)

	// Wait until wait_for_change is mid-poll on the 2nd screenshot.
	select {
	case <-secondShotSeen:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for wait_for_change poll")
	}

	// Cancel via cancel_action, then release the 2nd screenshot (which shows a huge visual change!).
	h.handleHostControl(ctx, []byte(`{"type":"cancel_action","action_id":"wfc-1"}`))
	close(releaseSecond)

	select {
	case res := <-actionResults:
		if res["action_id"] != "wfc-1" || res["ok"] != false {
			t.Fatalf("expected cancelled action_result for wfc-1, got %+v", res)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for cancelled action_result")
	}

	// Wait for worker to finish draining and verify NO click fired and no duplicate ack arrived.
	h.runtime().WaitActionWorker()
	mu.Lock()
	gotMouse := append([]string(nil), mouseEvents...)
	mu.Unlock()
	if len(gotMouse) != 0 {
		t.Fatalf("then_click must not fire after cancel_action, got mouse events: %v", gotMouse)
	}
	select {
	case extra := <-actionResults:
		t.Fatalf("unexpected duplicate action_result after cancel: %+v", extra)
	case <-time.After(50 * time.Millisecond):
	}

	// Now verify cancel_actions cancels both an active wait and a queued follow-up click.
	waitRaw, _ := json.Marshal(map[string]any{
		"type": "action",
		"command": map[string]any{
			"id":   "wait-1",
			"kind": "wait",
			"args": map[string]any{"duration_ms": 5000},
		},
	})
	queuedClickRaw, _ := json.Marshal(map[string]any{
		"type": "action",
		"command": map[string]any{
			"id":   "click-2",
			"kind": "click",
			"args": map[string]any{"x": 200, "y": 200},
		},
	})
	h.handleHostControl(ctx, waitRaw)
	h.handleHostControl(ctx, queuedClickRaw)
	h.handleHostControl(ctx, []byte(`{"type":"cancel_actions"}`))

	gotCancelled := map[string]bool{}
	for len(gotCancelled) < 2 {
		select {
		case res := <-actionResults:
			if res["ok"] != false {
				t.Fatalf("expected ok=false on cancel_actions, got %+v", res)
			}
			gotCancelled[res["action_id"].(string)] = true
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for cancel_actions acks, got %v", gotCancelled)
		}
	}
	if !gotCancelled["wait-1"] || !gotCancelled["click-2"] {
		t.Fatalf("expected wait-1 and click-2 cancelled, got %v", gotCancelled)
	}
	h.runtime().WaitActionWorker()
	mu.Lock()
	gotMouse = append([]string(nil), mouseEvents...)
	mu.Unlock()
	if len(gotMouse) != 0 {
		t.Fatalf("queued click-2 must not fire after cancel_actions, got mouse events: %v", gotMouse)
	}
}

// S3-2: step_click inside wait_for_change releases held mouse button on cancellation.
func TestCDPWaitForChangeStepClickReleasesMouseOnCancel(t *testing.T) {
	t.Parallel()

	sampleB64 := base64.StdEncoding.EncodeToString(makeSolidJPEG(t, 128, 128, color.RGBA{R: 50, G: 50, B: 50, A: 255}))

	var (
		mu            sync.Mutex
		events        []string
		cancelOnPress context.CancelFunc
	)
	cdpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
			var res any = map[string]any{}
			switch req.Method {
			case "Page.captureScreenshot":
				res = map[string]any{"data": sampleB64}
			case "Input.dispatchMouseEvent":
				typ, _ := req.Params["type"].(string)
				mu.Lock()
				events = append(events, typ)
				fn := cancelOnPress
				if typ == "mousePressed" && fn != nil {
					cancelOnPress = nil
				}
				mu.Unlock()
				if typ == "mousePressed" && fn != nil {
					fn()
				}
			}
			_ = writeJSON(ctx, c, map[string]any{"id": req.ID, "result": res})
		}
	}))
	defer cdpSrv.Close()

	baseCtx, baseCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer baseCancel()
	cdpConn, _, err := websocket.Dial(baseCtx, "ws"+strings.TrimPrefix(cdpSrv.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial cdp: %v", err)
	}
	h := &Host{
		cfg:       Config{Width: 1000, Height: 1000},
		cdpConn:   cdpConn,
		cdpDone:   make(chan struct{}),
		cdpStopCh: make(chan struct{}),
	}
	defer func() { _ = h.Close() }()
	go h.cdpReadLoop()

	actCtx, actCancel := context.WithCancel(baseCtx)
	mu.Lock()
	cancelOnPress = actCancel
	mu.Unlock()

	err = h.dispatchWaitForChange(actCtx, map[string]any{
		"step_click_x": 300,
		"step_click_y": 300,
		"timeout_ms":   2000,
	}, 500, 500, true, true)
	if err == nil {
		t.Fatal("expected cancelled dispatchWaitForChange error")
	}
	mu.Lock()
	got := append([]string(nil), events...)
	mu.Unlock()
	if !strings.Contains(strings.Join(got, ","), "mouseReleased") {
		t.Fatalf("wait_for_change step_click cancelled on mousePressed did not dispatch mouseReleased: %v", got)
	}
}

// S3-4: Frames exceeding protocol.MaxJPEGFrameBytes (256 KB) are normalized via
// hostcore.NormalizeFrame and delivered cleanly, post_bytes matches sent bytes,
// and lastFrame/lastDiffHash are only updated after sendFrame succeeds.
func TestCDPOversizedFrameNormalizedAndLastFrameUpdatedOnlyOnSuccess(t *testing.T) {
	t.Parallel()

	oversized := makeOversizedNoisyJPEG(t, 640, 480)
	oversizedB64 := base64.StdEncoding.EncodeToString(oversized)

	cdpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
				ID     int64  `json:"id"`
				Method string `json:"method"`
			}
			if json.Unmarshal(data, &req) != nil {
				continue
			}
			var res any = map[string]any{}
			switch req.Method {
			case "Page.captureScreenshot":
				res = map[string]any{"data": oversizedB64}
			case "Runtime.evaluate":
				res = map[string]any{"result": map[string]any{"value": nil}}
			}
			_ = writeJSON(ctx, c, map[string]any{"id": req.ID, "result": res})
		}
	}))
	defer cdpSrv.Close()

	sentFrames := make(chan []byte, 8)
	hubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = c.CloseNow() }()
		c.SetReadLimit(1 << 20)
		ctx := r.Context()
		for {
			mt, data, err := c.Read(ctx)
			if err != nil {
				return
			}
			if r.URL.Path == "/frames" && mt == websocket.MessageBinary {
				_, _, _, jpg, decErr := protocol.ParseBinaryVideoFrame(data)
				if decErr == nil {
					sentFrames <- jpg
				}
			}
		}
	}))
	defer hubSrv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	cdpConn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(cdpSrv.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial cdp: %v", err)
	}
	cdpConn.SetReadLimit(cdpReadLimit)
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
		cfg:       Config{Width: 1280, Height: 720},
		cdpConn:   cdpConn,
		cdpDone:   make(chan struct{}),
		cdpStopCh: make(chan struct{}),
	}
	h.runtime().AttachSession(ctx, hostConn, framesConn)
	defer func() { _ = h.Close() }()
	go h.cdpReadLoop()

	// 1. CaptureJPEG must normalize oversized (>256 KB) screenshots to <= 256 KB.
	normJPEG, err := h.CaptureJPEG(ctx, defaultJPEGQuality)
	if err != nil {
		t.Fatalf("CaptureJPEG: %v", err)
	}
	if len(normJPEG) == 0 || len(normJPEG) > protocol.MaxJPEGFrameBytes {
		t.Fatalf("normalized JPEG size = %d, want 1..%d", len(normJPEG), protocol.MaxJPEGFrameBytes)
	}
	if !protocol.IsValidJPEG(normJPEG) {
		t.Fatal("normalized output is not a valid JPEG")
	}

	// 2. Failed write must NOT update lastFrame / lastDiffHash / hasDiffHash.
	brokenFramesConn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(hubSrv.URL, "http")+"/frames", nil)
	if err != nil {
		t.Fatalf("dial broken frames: %v", err)
	}
	_ = brokenFramesConn.CloseNow()

	h.runtime().AttachSession(ctx, hostConn, brokenFramesConn)
	if err := h.pushDecodedFrame(ctx, oversized, nil, false); err == nil {
		t.Fatal("expected error writing to closed framesConn")
	}
	gotLastLen := len(h.runtime().LastFrame())
	gotHasHash := h.runtime().HasDiffHash()
	if gotLastLen != 0 || gotHasHash {
		t.Fatalf(
			"failed pushDecodedFrame must not update lastFrame/hasDiffHash, got len=%d hasDiffHash=%v",
			gotLastLen,
			gotHasHash,
		)
	}

	// 3. Subsequent non-forced push on healthy conn succeeds (was not skipped!) and delivers normalized bytes.
	h.runtime().AttachSession(ctx, hostConn, framesConn)
	if err := h.pushDecodedFrame(ctx, oversized, nil, false); err != nil {
		t.Fatalf("pushDecodedFrame oversized on healthy conn: %v", err)
	}
	select {
	case jpg := <-sentFrames:
		if len(jpg) == 0 || len(jpg) > protocol.MaxJPEGFrameBytes {
			t.Fatalf("delivered frame len = %d, want <= %d", len(jpg), protocol.MaxJPEGFrameBytes)
		}
		storedLen := len(h.runtime().LastFrame())
		hasHash := h.runtime().HasDiffHash()
		if storedLen != len(jpg) || !hasHash {
			t.Fatalf(
				"expected lastFrame len=%d hasDiffHash=true after success, got len=%d has=%v",
				len(jpg),
				storedLen,
				hasHash,
			)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for normalized binary frame")
	}

	// 4. ExecuteActionAck computes post_bytes from the actual normalized sent bytes.
	ack, err := h.ExecuteActionAck(ctx, protocol.ActionCommand{
		ID:   "click-oversized",
		Kind: protocol.ActionClick,
		Args: map[string]any{"x": 500, "y": 500},
	})
	if err != nil {
		t.Fatalf("ExecuteActionAck: %v", err)
	}
	select {
	case jpg := <-sentFrames:
		if ack.PostBytes != len(jpg) {
			t.Fatalf("ack.PostBytes = %d, want exact sent len %d", ack.PostBytes, len(jpg))
		}
		if ack.PostBytes > protocol.MaxJPEGFrameBytes {
			t.Fatalf("ack.PostBytes = %d exceeds MaxJPEGFrameBytes", ack.PostBytes)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for post-action normalized binary frame")
	}
}

// S3-6: Navigate treats document.readyState == "interactive" (plus paint settle)
// as success instead of waiting 8s for "complete", while still propagating
// Page.navigate failures.
func TestCDPNavigateCompletesOnInteractiveUnit(t *testing.T) {
	t.Parallel()

	var (
		failNav   atomic.Bool
		rafCalled atomic.Int32
	)
	cdpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
			case "Page.navigate":
				if failNav.Load() {
					_ = writeJSON(ctx, c, map[string]any{
						"id":    req.ID,
						"error": map[string]any{"code": -32000, "message": "cannot navigate"},
					})
					continue
				}
				_ = writeJSON(ctx, c, map[string]any{"id": req.ID, "result": map[string]any{"frameId": "f1"}})
			case "Runtime.evaluate":
				expr, _ := req.Params["expression"].(string)
				if expr == "document.readyState" {
					_ = writeJSON(ctx, c, map[string]any{
						"id":     req.ID,
						"result": map[string]any{"result": map[string]any{"value": "interactive"}},
					})
				} else {
					if strings.Contains(expr, "requestAnimationFrame") {
						rafCalled.Add(1)
					}
					_ = writeJSON(ctx, c, map[string]any{
						"id":     req.ID,
						"result": map[string]any{"result": map[string]any{"value": true}},
					})
				}
			default:
				_ = writeJSON(ctx, c, map[string]any{"id": req.ID, "result": map[string]any{}})
			}
		}
	}))
	defer cdpSrv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cdpConn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(cdpSrv.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial cdp: %v", err)
	}
	h := &Host{
		cfg:       Config{Width: 1280, Height: 720},
		cdpConn:   cdpConn,
		cdpDone:   make(chan struct{}),
		cdpStopCh: make(chan struct{}),
	}
	defer func() { _ = h.Close() }()
	go h.cdpReadLoop()

	start := time.Now()
	if err := h.Navigate(ctx, "https://example.com/slow-img"); err != nil {
		t.Fatalf("Navigate interactive failed: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 1*time.Second {
		t.Fatalf("Navigate on interactive took %v, expected < 1s", elapsed)
	}
	if rafCalled.Load() < 1 {
		t.Fatal("expected Navigate to wait for requestAnimationFrame on interactive readyState")
	}

	failNav.Store(true)
	if err := h.Navigate(ctx, "https://example.com/fail"); err == nil {
		t.Fatal("expected Page.navigate failure to return error")
	}
}

// S3-6 (real Chrome): Navigate completes quickly on a rendered page with a hanging <img>.
func TestCDPNavigateHangingSubresourceChrome(t *testing.T) {
	t.Parallel()
	if _, err := FindChrome(""); err != nil {
		t.Skipf("Chrome not available: %v", err)
	}

	unblockImg := make(chan struct{})
	defer close(unblockImg)
	pageSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/hang.png" {
			w.Header().Set("Content-Type", "image/png")
			w.WriteHeader(http.StatusOK)
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			select {
			case <-unblockImg:
			case <-r.Context().Done():
			}
			return
		}
		w.Header().Set("Content-Type", "text/html")
		_, _ = fmt.Fprint(
			w,
			`<!doctype html><html><head><title>Fast Text</title></head><body><h1>Rendered Immediately</h1><img src="/hang.png" width="10" height="10"></body></html>`,
		)
	}))
	defer pageSrv.Close()

	launchCtx, launchCancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer launchCancel()
	h, err := Launch(launchCtx, Config{Width: 640, Height: 360})
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	defer func() { _ = h.Close() }()

	navCtx, navCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer navCancel()
	start := time.Now()
	if err := h.Navigate(navCtx, pageSrv.URL+"/"); err != nil {
		t.Fatalf("Navigate with hanging image failed: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("Navigate with hanging image took %v, expected < 2s", elapsed)
	}
	txt, err := h.Eval(navCtx, "document.querySelector('h1').innerText")
	if err != nil || txt != "Rendered Immediately" {
		t.Fatalf("expected rendered heading, got (%v, %v)", txt, err)
	}
}

// S3-7: sampleClipStats and CaptureCropDHash both pass captureBeyondViewport: false
// and do not fire synthetic resize events in real Chrome.
func TestCDPCroppedScreenshotsSetCaptureBeyondViewportFalse(t *testing.T) {
	t.Parallel()

	sampleB64 := base64.StdEncoding.EncodeToString(makeSolidJPEG(t, 128, 128, color.RGBA{R: 120, G: 80, B: 40, A: 255}))

	var (
		mu            sync.Mutex
		captureParams []map[string]any
	)
	cdpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
			if req.Method == "Page.captureScreenshot" {
				mu.Lock()
				captureParams = append(captureParams, req.Params)
				mu.Unlock()
				_ = writeJSON(ctx, c, map[string]any{"id": req.ID, "result": map[string]any{"data": sampleB64}})
			}
		}
	}))
	defer cdpSrv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cdpConn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(cdpSrv.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial cdp: %v", err)
	}
	h := &Host{
		cfg:       Config{Width: 1280, Height: 720},
		cdpConn:   cdpConn,
		cdpDone:   make(chan struct{}),
		cdpStopCh: make(chan struct{}),
	}
	defer func() { _ = h.Close() }()
	go h.cdpReadLoop()

	if _, err := h.sampleClipStats(ctx, 500, 500, 128); err != nil {
		t.Fatalf("sampleClipStats: %v", err)
	}
	if _, err := h.CaptureCropDHash(ctx, 500, 500); err != nil {
		t.Fatalf("CaptureCropDHash: %v", err)
	}

	mu.Lock()
	paramsCopy := append([]map[string]any(nil), captureParams...)
	mu.Unlock()
	if len(paramsCopy) != 2 {
		t.Fatalf("expected 2 Page.captureScreenshot calls, got %d", len(paramsCopy))
	}
	for i, p := range paramsCopy {
		cbv, ok := p["captureBeyondViewport"].(bool)
		if !ok || cbv {
			t.Fatalf("call #%d captureBeyondViewport = %#v, want false", i+1, p["captureBeyondViewport"])
		}
	}
}

// S3-7 (real Chrome): cropped screenshots never fire synthetic window resize events.
func TestCDPCroppedScreenshotsNoResizeChrome(t *testing.T) {
	t.Parallel()
	if _, err := FindChrome(""); err != nil {
		t.Skipf("Chrome not available: %v", err)
	}

	pageSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = fmt.Fprint(
			w,
			`<!doctype html><html><body><div id="menu">Open Menu</div><script>window.__resizes = 0; window.addEventListener('resize', () => { window.__resizes++; });</script></body></html>`,
		)
	}))
	defer pageSrv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	h, err := Launch(ctx, Config{Width: 640, Height: 360})
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	defer func() { _ = h.Close() }()

	if err := h.Navigate(ctx, pageSrv.URL+"/"); err != nil {
		t.Fatalf("Navigate: %v", err)
	}
	for i := 0; i < 5; i++ {
		if _, err := h.sampleClipStats(ctx, 500, 500, 128); err != nil {
			t.Fatalf("sampleClipStats #%d: %v", i, err)
		}
		if _, err := h.CaptureCropDHash(ctx, 500, 500); err != nil {
			t.Fatalf("CaptureCropDHash #%d: %v", i, err)
		}
	}
	val, err := h.Eval(ctx, "window.__resizes")
	if err != nil {
		t.Fatalf("eval __resizes: %v", err)
	}
	if n, ok := val.(float64); !ok || n != 0 {
		t.Fatalf("expected 0 window resize events from cropped captures, got %#v", val)
	}
}

// S1-3 (CDP) + S3-1 (CDP): request_frame resets cached AX snapshot digest on a static screen,
// and frame_meta populates target_label when a focused control has a label (omitting body text).
func TestCDPRequestFrameResetsAXDigestAndFrameMetaTargetLabel(t *testing.T) {
	t.Parallel()

	sampleJPEG := makeSolidJPEG(t, 320, 180, color.RGBA{R: 20, G: 100, B: 200, A: 255})
	sampleB64 := base64.StdEncoding.EncodeToString(sampleJPEG)

	var (
		mu          sync.Mutex
		focusedElem = map[string]any{"tag": "BUTTON", "text": "Delete"}
	)
	axSnapVal := map[string]any{
		"controls": []any{
			map[string]any{"id": 1, "label": "Delete", "role": "AXButton", "x": 500, "y": 500, "w": 80, "h": 30},
		},
		"dialog_text": "Delete all files?",
		"layer":       "dialog",
	}

	cdpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
			var res any = map[string]any{}
			switch req.Method {
			case "Page.captureScreenshot":
				res = map[string]any{"data": sampleB64}
			case "Runtime.evaluate":
				expr, _ := req.Params["expression"].(string)
				switch {
				case expr == "document.title":
					res = map[string]any{"result": map[string]any{"value": "Confirm Dialog"}}
				case strings.Contains(expr, "document.activeElement"):
					mu.Lock()
					fe := focusedElem
					mu.Unlock()
					res = map[string]any{"result": map[string]any{"value": fe}}
				case strings.Contains(expr, "ax_controls") || strings.Contains(expr, "controls"):
					res = map[string]any{"result": map[string]any{"value": axSnapVal}}
				default:
					res = map[string]any{"result": map[string]any{"value": nil}}
				}
			}
			_ = writeJSON(ctx, c, map[string]any{"id": req.ID, "result": res})
		}
	}))
	defer cdpSrv.Close()

	frameMetas := make(chan map[string]any, 8)
	axSnaps := make(chan map[string]any, 8)
	hubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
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
			if r.URL.Path == "/host" && mt == websocket.MessageText {
				var msg map[string]any
				if json.Unmarshal(data, &msg) == nil {
					switch msg["type"] {
					case "frame_meta":
						frameMetas <- msg
					case "ax_controls_snapshot":
						axSnaps <- msg
					}
				}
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
		cdpStopCh: make(chan struct{}),
	}
	h.runtime().AttachSession(ctx, hostConn, framesConn)
	defer func() { _ = h.Close() }()
	go h.cdpReadLoop()

	// 1. Initial frame emits frame_meta with target_label="Delete" + ax_controls_snapshot #1.
	if err := h.sendFrame(ctx, true); err != nil {
		t.Fatalf("sendFrame #1: %v", err)
	}
	select {
	case meta := <-frameMetas:
		if meta["target_label"] != "Delete" || meta["ax_role"] != "AXButton" {
			t.Fatalf("expected target_label=Delete ax_role=AXButton on frame_meta, got %+v", meta)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for frame_meta #1")
	}
	select {
	case <-axSnaps:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for ax_controls_snapshot #1")
	}

	// 2. Direct forced sendFrame on static screen suppresses duplicate ax_controls_snapshot.
	if err := h.sendFrame(ctx, true); err != nil {
		t.Fatalf("sendFrame #2: %v", err)
	}
	<-frameMetas
	select {
	case snap := <-axSnaps:
		t.Fatalf("unexpected duplicate ax_controls_snapshot on static screen: %+v", snap)
	case <-time.After(50 * time.Millisecond):
	}

	// 3. request_frame via handleHostControl MUST reset cached AX digest and re-emit ax_controls_snapshot!
	h.handleHostControl(ctx, []byte(`{"type":"request_frame"}`))
	select {
	case <-frameMetas:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for frame_meta after request_frame")
	}
	select {
	case <-axSnaps:
	case <-time.After(2 * time.Second):
		t.Fatal("expected ax_controls_snapshot re-emitted after request_frame on static screen")
	}

	// 4. Focused <body> must NOT leak whole-page innerText into frame_meta target_label.
	mu.Lock()
	focusedElem = map[string]any{"tag": "BODY", "text": "Entire page text should not become target_label"}
	mu.Unlock()
	if err := h.sendFrame(ctx, true); err != nil {
		t.Fatalf("sendFrame #4: %v", err)
	}
	select {
	case meta := <-frameMetas:
		if lbl, present := meta["target_label"]; present && lbl != "" {
			t.Fatalf("BODY activeElement must not populate target_label, got %+v", meta)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for frame_meta #4")
	}

	// 5. pushDecodedFrameFast also populates target_label when focused element has a label.
	mu.Lock()
	focusedElem = map[string]any{"tag": "BUTTON", "text": "Confirm Erase"}
	mu.Unlock()
	dh, _ := vision.NewDecodedFrame(sampleJPEG).FrameDiffHash()
	if err := h.pushDecodedFrameFast(ctx, sampleJPEG, dh, true); err != nil {
		t.Fatalf("pushDecodedFrameFast: %v", err)
	}
	select {
	case meta := <-frameMetas:
		if meta["target_label"] != "Confirm Erase" || meta["ax_role"] != "AXButton" {
			t.Fatalf("expected pushDecodedFrameFast target_label='Confirm Erase', got %+v", meta)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for pushDecodedFrameFast frame_meta")
	}

	// 6. Lobby -> request_frame (clears lastAXDigest) -> empty 0-control canvas MUST emit
	// an empty ax_controls_snapshot so the server clears the stale dense lobby controls.
	h.mu.Lock()
	h.lastAXDigest = "" // simulates OnRequestFrame clearing cached digest
	h.mu.Unlock()
	h.maybeEmitAXControlsSnapshot(ctx, PageAXSnapshot{Controls: nil})
	select {
	case snap := <-axSnaps:
		ctrls, ok := snap["controls"].([]any)
		if !ok || len(ctrls) != 0 {
			t.Fatalf("expected empty controls [] in ax_controls_snapshot after request_frame, got %+v", snap)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("expected empty ax_controls_snapshot emitted after request_frame cleared lastAXDigest")
	}
}

func TestParseCDPDragPointsClampsAndValidates(t *testing.T) {
	t.Parallel()
	got := parseCDPDragPoints([]any{
		[]any{float64(-10), float64(500)},
		[]any{float64(450), float64(320)},
		[]any{float64(1200), float64(700)},
	})
	want := [][2]int{{0, 500}, {450, 320}, {1000, 700}}
	if len(got) != len(want) {
		t.Fatalf("len=%d, want %d (%v)", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("pt[%d]=%v, want %v", i, got[i], want[i])
		}
	}
	if bad := parseCDPDragPoints([]any{[]any{float64(10), float64(20)}}); bad != nil {
		t.Fatalf("expected nil for <2 points, got %v", bad)
	}
}
