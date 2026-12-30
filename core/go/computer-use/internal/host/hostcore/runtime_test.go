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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"math"
	"math/bits"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/google/adk-recipes/core/go/computer-use/internal/actions"
	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/core/go/computer-use/internal/vision"
)

type fakeHostDriver struct {
	hello        map[string]any
	captureFn    func(ctx context.Context, force bool) error
	cropPHashFn  func(ctx context.Context, x, y int) (string, error)
	execActionFn func(ctx context.Context, cmd protocol.ActionCommand) (ActionOutcome, error)
}

func (f *fakeHostDriver) Hello() map[string]any {
	if f.hello != nil {
		return f.hello
	}
	return map[string]any{
		"platform":     "fake-host",
		"version":      "0.1.0",
		"capabilities": []string{"capture_crop_phash", "request_frame"},
	}
}

func (f *fakeHostDriver) CaptureFrame(ctx context.Context, force bool) error {
	if f.captureFn != nil {
		return f.captureFn(ctx, force)
	}
	return nil
}

func (f *fakeHostDriver) CaptureCropPHash(ctx context.Context, x, y int) (string, error) {
	if f.cropPHashFn != nil {
		return f.cropPHashFn(ctx, x, y)
	}
	return "0123456789abcdef", nil
}

func (f *fakeHostDriver) ExecuteAction(ctx context.Context, cmd protocol.ActionCommand) (ActionOutcome, error) {
	if f.execActionFn != nil {
		return f.execActionFn(ctx, cmd)
	}
	return ActionOutcome{Ack: actions.ActionAck{OK: true}}, nil
}

func makeSolidTestJPEG(t *testing.T, w, h int, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 80}); err != nil {
		t.Fatalf("encode jpeg: %v", err)
	}
	return buf.Bytes()
}

func makeOversizedTestJPEG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	var state uint32 = 0x12345678
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			state ^= state << 13
			state ^= state >> 17
			state ^= state << 5
			img.SetRGBA(x, y, color.RGBA{
				R: uint8(state),
				G: uint8(state >> 8),
				B: uint8(state >> 16),
				A: 255,
			})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 100}); err != nil {
		t.Fatalf("encode noisy jpeg: %v", err)
	}
	if buf.Len() <= protocol.MaxJPEGFrameBytes {
		t.Fatalf("expected oversized JPEG > %d bytes, got %d", protocol.MaxJPEGFrameBytes, buf.Len())
	}
	return buf.Bytes()
}

func TestParseActionCommandAndPreMove(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		env    map[string]any
		wantOK bool
		wantID string
		wantK  protocol.ActionKind
	}{
		{
			name: "nested command",
			env: map[string]any{
				"type":    "action",
				"command": map[string]any{"id": "a1", "kind": "click", "args": map[string]any{"x": 10}},
			},
			wantOK: true,
			wantID: "a1",
			wantK:  protocol.ActionClick,
		},
		{
			name:   "nested action",
			env:    map[string]any{"type": "action", "action": map[string]any{"id": "a2", "kind": "wait"}},
			wantOK: true, wantID: "a2", wantK: protocol.ActionWait,
		},
		{
			name:   "flat envelope",
			env:    map[string]any{"type": "action", "id": "a3", "kind": "move"},
			wantOK: true, wantID: "a3", wantK: protocol.ActionMove,
		},
		{
			name:   "missing id",
			env:    map[string]any{"type": "action", "command": map[string]any{"kind": "click"}},
			wantOK: false,
		},
		{
			name:   "missing kind",
			env:    map[string]any{"type": "action", "command": map[string]any{"id": "a4"}},
			wantOK: false,
		},
	}

	for _, tc := range cases {
		cmd, ok := ParseActionCommand(tc.env)
		if ok != tc.wantOK {
			t.Fatalf("%s: ok=%v, want %v", tc.name, ok, tc.wantOK)
		}
		if ok {
			if cmd.ID != tc.wantID || cmd.Kind != tc.wantK || cmd.Args == nil {
				t.Fatalf("%s: unexpected cmd=%+v", tc.name, cmd)
			}
		}
	}

	if !IsPreMoveCommand(protocol.ActionCommand{Kind: "pre_move"}) {
		t.Fatal("expected pre_move kind to be true")
	}
	if !IsPreMoveCommand(protocol.ActionCommand{Kind: protocol.ActionMove, Args: map[string]any{"pre_move": true}}) {
		t.Fatal("expected move with pre_move=true to be true")
	}
	if IsPreMoveCommand(protocol.ActionCommand{Kind: protocol.ActionMove, Args: map[string]any{}}) {
		t.Fatal("expected plain move to be false")
	}
}

func TestHostRuntimeSessionLifecycleHeartbeatFramesAndControl(t *testing.T) {
	t.Parallel()

	creds := Creds{HostID: "fake-host-1", Secret: "top-secret-hmac"}
	nonce := "nonce-rt-1"
	frameJPEG := makeSolidTestJPEG(t, 160, 90, color.RGBA{R: 40, G: 120, B: 200, A: 255})

	var (
		mu             sync.Mutex
		sawHeartbeat   bool
		sawPong        bool
		sawCustom      string
		gotCropPHash   string
		gotActionExtra string
		frameCount     int
		reqFrameHooks  int
		sessionStarted bool
		sessionCleaned bool
	)
	readyCh := make(chan struct{}, 1)
	checkReady := func() {
		if sawHeartbeat && sawPong && sawCustom == "hello-custom" &&
			gotCropPHash == "deadbeefcafebabe" && gotActionExtra == "AXButton" &&
			frameCount >= 2 && reqFrameHooks >= 1 {
			select {
			case readyCh <- struct{}{}:
			default:
			}
		}
	}

	mux := http.NewServeMux()
	authConn := func(ctx context.Context, c *websocket.Conn) bool {
		_, _, err := c.Read(ctx) // hello
		if err != nil {
			return false
		}
		if err := writeWSJSON(ctx, c, map[string]any{"type": "challenge", "challenge": nonce}); err != nil {
			return false
		}
		_, authRaw, err := c.Read(ctx)
		if err != nil {
			return false
		}
		var auth struct {
			HostID    string `json:"host_id"`
			Signature string `json:"signature"`
		}
		if json.Unmarshal(authRaw, &auth) != nil ||
			!protocol.VerifyChallenge(auth.HostID, creds.Secret, nonce, auth.Signature) {
			_ = writeWSJSON(ctx, c, map[string]any{"type": "auth_error"})
			return false
		}
		return writeWSJSON(ctx, c, map[string]any{"type": "auth_ok"}) == nil
	}

	mux.HandleFunc("/host", func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = c.CloseNow() }()
		ctx := r.Context()
		if !authConn(ctx, c) {
			return
		}

		// Drive every core control message + a custom message.
		_ = writeWSJSON(ctx, c, map[string]any{"type": "ping"})
		_ = writeWSJSON(ctx, c, map[string]any{"type": "capture_crop_phash", "request_id": "cp-1", "x": 400, "y": 300})
		_ = writeWSJSON(ctx, c, map[string]any{"type": "request_frame"})
		_ = writeWSJSON(ctx, c, map[string]any{"type": "custom_ext", "note": "hello-custom"})
		_ = writeWSJSON(ctx, c, map[string]any{
			"type":    "action",
			"command": map[string]any{"id": "act-1", "kind": "click", "args": map[string]any{"x": 500, "y": 500}},
		})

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
			switch msg["type"] {
			case "heartbeat":
				sawHeartbeat = true
			case "pong":
				sawPong = true
			case "crop_phash":
				if msg["request_id"] == "cp-1" {
					gotCropPHash, _ = msg["phash"].(string)
				}
			case "action_result":
				if msg["action_id"] == "act-1" && msg["ok"] == true {
					gotActionExtra, _ = msg["ax_role"].(string)
				}
			}
			checkReady()
			mu.Unlock()
		}
	})
	mux.HandleFunc("/frames", func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = c.CloseNow() }()
		ctx := r.Context()
		if !authConn(ctx, c) {
			return
		}
		for {
			mt, data, err := c.Read(ctx)
			if err != nil {
				return
			}
			if mt == websocket.MessageBinary {
				if _, _, _, _, decErr := protocol.ParseBinaryVideoFrame(data); decErr == nil {
					mu.Lock()
					frameCount++
					checkReady()
					mu.Unlock()
				}
			}
		}
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	var rt *HostRuntime
	driver := &fakeHostDriver{
		captureFn: func(ctx context.Context, force bool) error {
			return rt.PushFrame(ctx, FrameInput{
				JPEG:   frameJPEG,
				Width:  160,
				Height: 90,
				Force:  force,
			})
		},
		cropPHashFn: func(ctx context.Context, x, y int) (string, error) {
			if x != 400 || y != 300 {
				return "", fmt.Errorf("unexpected coords (%d,%d)", x, y)
			}
			return "deadbeefcafebabe", nil
		},
		execActionFn: func(ctx context.Context, cmd protocol.ActionCommand) (ActionOutcome, error) {
			return ActionOutcome{
				Ack:   actions.ActionAck{OK: true, PostPHash: "1111222233334444", PostBytes: len(frameJPEG)},
				Extra: map[string]any{"ax_role": "AXButton"},
			}, nil
		},
	}

	rt = NewHostRuntime(driver, RuntimeConfig{
		ServerURL:     srv.URL,
		FrameInterval: 5 * time.Second,
		Heartbeat:     25 * time.Millisecond,
		Creds:         func() (Creds, error) { return creds, nil },
		OnSessionStart: func(sessionCtx context.Context) (func(), error) {
			mu.Lock()
			sessionStarted = true
			mu.Unlock()
			return func() {
				mu.Lock()
				sessionCleaned = true
				mu.Unlock()
			}, nil
		},
		OnRequestFrame: func() {
			mu.Lock()
			reqFrameHooks++
			checkReady()
			mu.Unlock()
		},
		OnControlMessage: func(ctx context.Context, msgType string, env map[string]any, raw []byte) {
			if msgType == "custom_ext" {
				mu.Lock()
				sawCustom, _ = env["note"].(string)
				checkReady()
				mu.Unlock()
			}
		},
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	doneCh := make(chan error, 1)
	go func() {
		doneCh <- rt.RunSession(ctx)
	}()

	select {
	case <-readyCh:
	case <-ctx.Done():
		t.Fatal("timed out waiting for HostRuntime session lifecycle signals")
	}

	cancel()
	select {
	case err := <-doneCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled on shutdown, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("RunSession did not exit after cancel")
	}

	mu.Lock()
	defer mu.Unlock()
	if !sessionStarted || !sessionCleaned {
		t.Fatalf("expected OnSessionStart + cleanup to run, got started=%v cleaned=%v", sessionStarted, sessionCleaned)
	}
}

func TestHostRuntimeActionQueueDedupeCancelAndOutcome(t *testing.T) {
	t.Parallel()

	resultsCh := make(chan map[string]any, 16)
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
			var msg map[string]any
			if json.Unmarshal(data, &msg) == nil && msg["type"] == "action_result" {
				resultsCh <- msg
			}
		}
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	hostConn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = hostConn.CloseNow() }()

	var (
		mu          sync.Mutex
		execOrder   []string
		blockCh     = make(chan struct{})
		enteredCh   = make(chan string, 4)
		activeCount atomic.Int32
		maxActive   atomic.Int32
	)
	driver := &fakeHostDriver{
		execActionFn: func(actCtx context.Context, cmd protocol.ActionCommand) (ActionOutcome, error) {
			cur := activeCount.Add(1)
			for {
				prev := maxActive.Load()
				if cur <= prev || maxActive.CompareAndSwap(prev, cur) {
					break
				}
			}
			defer activeCount.Add(-1)

			mu.Lock()
			execOrder = append(execOrder, cmd.ID)
			mu.Unlock()
			enteredCh <- cmd.ID

			switch cmd.ID {
			case "slow-1", "slow-2", "yield-1":
				select {
				case <-actCtx.Done():
					return ActionOutcome{}, actCtx.Err()
				case <-blockCh:
				}
			case "unsup-1":
				return ActionOutcome{Status: "unsupported"}, errors.New("unsupported op")
			}
			return ActionOutcome{
				Ack: actions.ActionAck{
					OK:       true,
					ClipB64:  "YWJj",
					ClipPath: "/tmp/clip.png",
				},
			}, nil
		},
	}

	rt := NewHostRuntime(driver, RuntimeConfig{})
	rt.AttachSession(ctx, hostConn, nil)
	defer func() { _ = rt.Close() }()

	sendAction := func(id, kind string) {
		raw, _ := json.Marshal(map[string]any{
			"type":    "action",
			"command": map[string]any{"id": id, "kind": kind},
		})
		rt.HandleControl(ctx, raw)
	}

	// 1. FIFO serialization + dedupe + Status + Clip fields.
	sendAction("ok-1", "click")
	sendAction("ok-1", "click") // duplicate, must be ignored
	sendAction("unsup-1", "wait_for_change")

	r1 := <-resultsCh
	r2 := <-resultsCh
	<-enteredCh // ok-1
	<-enteredCh // unsup-1
	if r1["action_id"] != "ok-1" || r1["ok"] != true || r1["clip_b64"] != "YWJj" || r1["clip_path"] != "/tmp/clip.png" {
		t.Fatalf("unexpected first result: %+v", r1)
	}
	if r2["action_id"] != "unsup-1" || r2["ok"] != false || r2["status"] != "unsupported" {
		t.Fatalf("unexpected unsupported result: %+v", r2)
	}
	if maxActive.Load() != 1 {
		t.Fatalf("expected serialized action execution (maxActive=1), got %d", maxActive.Load())
	}

	// 2. cancel_action cancels in-flight action with a single ack.
	sendAction("slow-1", "wait")
	if id := <-enteredCh; id != "slow-1" {
		t.Fatalf("expected slow-1 entered, got %q", id)
	}
	rt.HandleControl(ctx, []byte(`{"type":"cancel_action","action_id":"slow-1"}`))
	rc := <-resultsCh
	if rc["action_id"] != "slow-1" || rc["ok"] != false {
		t.Fatalf("unexpected cancel_action result: %+v", rc)
	}
	rt.WaitActionWorker()
	select {
	case dup := <-resultsCh:
		t.Fatalf("unexpected duplicate ack after cancel_action: %+v", dup)
	case <-time.After(30 * time.Millisecond):
	}

	// 3. cancel_actions cancels both active and queued actions; queued never executes.
	sendAction("slow-2", "wait")
	if id := <-enteredCh; id != "slow-2" {
		t.Fatalf("expected slow-2 entered, got %q", id)
	}
	sendAction("queued-never-runs", "click")
	rt.HandleControl(ctx, []byte(`{"type":"cancel_actions"}`))

	gotCanceled := map[string]bool{}
	for len(gotCanceled) < 2 {
		res := <-resultsCh
		if res["ok"] != false {
			t.Fatalf("expected ok=false on cancel_actions, got %+v", res)
		}
		gotCanceled[res["action_id"].(string)] = true
	}
	if !gotCanceled["slow-2"] || !gotCanceled["queued-never-runs"] {
		t.Fatalf("expected both slow-2 and queued-never-runs canceled, got %v", gotCanceled)
	}
	rt.WaitActionWorker()
	mu.Lock()
	for _, id := range execOrder {
		if id == "queued-never-runs" {
			mu.Unlock()
			t.Fatal("queued-never-runs executed despite cancel_actions")
		}
	}
	mu.Unlock()

	// 4. CancelAllAndNotify delivers custom yield reason.
	sendAction("yield-1", "wait")
	<-enteredCh
	rt.CancelAllAndNotify(ctx, "user_yielded: physical_mouse")
	ry := <-resultsCh
	if ry["action_id"] != "yield-1" || ry["error"] != "user_yielded: physical_mouse" {
		t.Fatalf("unexpected yield cancel result: %+v", ry)
	}
	rt.WaitActionWorker()
}

func TestHostRuntimePushFrameDiffGateStaleDropNormalizeAndPerActionCancel(t *testing.T) {
	t.Parallel()

	frameMetaCh := make(chan protocol.HostFrameMeta, 16)
	frameBinCh := make(chan []byte, 16)
	mux := http.NewServeMux()
	mux.HandleFunc("/host", func(w http.ResponseWriter, r *http.Request) {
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
			var meta protocol.HostFrameMeta
			if json.Unmarshal(data, &meta) == nil && meta.Type == "frame_meta" {
				frameMetaCh <- meta
			}
		}
	})
	mux.HandleFunc("/frames", func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = c.CloseNow() }()
		c.SetReadLimit(1 << 20)
		for {
			mt, data, err := c.Read(r.Context())
			if err != nil {
				return
			}
			if mt == websocket.MessageBinary {
				if _, _, _, jpg, decErr := protocol.ParseBinaryVideoFrame(data); decErr == nil {
					frameBinCh <- jpg
				}
			}
		}
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	wsBase := "ws" + strings.TrimPrefix(srv.URL, "http")
	sessionCtx, sessionCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer sessionCancel()

	hostConn, _, err := websocket.Dial(sessionCtx, wsBase+"/host", nil)
	if err != nil {
		t.Fatalf("dial /host: %v", err)
	}
	defer func() { _ = hostConn.CloseNow() }()
	framesConn, _, err := websocket.Dial(sessionCtx, wsBase+"/frames", nil)
	if err != nil {
		t.Fatalf("dial /frames: %v", err)
	}
	defer func() { _ = framesConn.CloseNow() }()

	brokenFramesConn, _, err := websocket.Dial(sessionCtx, wsBase+"/frames", nil)
	if err != nil {
		t.Fatalf("dial broken /frames: %v", err)
	}
	_ = brokenFramesConn.CloseNow()

	rt := NewHostRuntime(&fakeHostDriver{}, RuntimeConfig{
		FrameGate: FrameGateConfig{
			MaxDiffBits:        0,
			RequireSameLength:  true,
			NormalizeOversized: true,
			MaxFrameWidth:      640,
		},
	})
	defer func() { _ = rt.Close() }()

	oversized := makeOversizedTestJPEG(t, 640, 480)

	// 1. Failed write on broken framesConn must NOT commit LastFrame or HasDiffHash.
	rt.AttachSession(sessionCtx, hostConn, brokenFramesConn)
	if err := rt.PushFrame(sessionCtx, FrameInput{JPEG: oversized, Width: 640, Height: 480}); err == nil {
		t.Fatal("expected error pushing to closed framesConn")
	}
	<-frameMetaCh // drain metadata written before brokenFramesConn write failed
	if len(rt.LastFrame()) != 0 || rt.HasDiffHash() {
		t.Fatalf("failed PushFrame must not commit state, got len=%d hasDiff=%v", len(rt.LastFrame()), rt.HasDiffHash())
	}

	// 2. Healthy non-forced push normalizes oversized frame and commits LastFrame.
	rt.AttachSession(sessionCtx, hostConn, framesConn)
	if err := rt.PushFrame(sessionCtx, FrameInput{JPEG: oversized, Width: 640, Height: 480}); err != nil {
		t.Fatalf("PushFrame oversized: %v", err)
	}
	<-frameMetaCh
	delivered := <-frameBinCh
	if len(delivered) == 0 || len(delivered) > protocol.MaxJPEGFrameBytes {
		t.Fatalf("expected normalized JPEG <= %d, got %d", protocol.MaxJPEGFrameBytes, len(delivered))
	}
	if len(rt.LastFrame()) != len(delivered) || !rt.HasDiffHash() {
		t.Fatalf("expected committed LastFrame len=%d, got %d", len(delivered), len(rt.LastFrame()))
	}

	// 3. Static identical frame is skipped when Force=false.
	if err := rt.PushFrame(sessionCtx, FrameInput{JPEG: delivered, Width: 640, Height: 480}); err != nil {
		t.Fatalf("PushFrame static: %v", err)
	}
	select {
	case m := <-frameMetaCh:
		t.Fatalf("expected identical static frame skipped, got %+v", m)
	case <-time.After(30 * time.Millisecond):
	}

	// 4. Stale concurrent FetchMeta frame is dropped without emitting or calling OnCommitted.
	jpegB := makeSolidTestJPEG(t, 160, 90, color.RGBA{R: 220, G: 40, B: 40, A: 255})
	staleEntered := make(chan struct{})
	releaseStale := make(chan struct{})
	staleCommitted := false
	staleErrCh := make(chan error, 1)
	go func() {
		staleErrCh <- rt.PushFrame(sessionCtx, FrameInput{
			JPEG:   delivered,
			Width:  640,
			Height: 480,
			Force:  true,
			FetchMeta: func(ctx context.Context) any {
				close(staleEntered)
				<-releaseStale
				return "stale"
			},
			BuildMeta: func(frameID int64, dh uint64, fetched any) FrameMeta {
				return FrameMeta{
					OnCommitted: func() { staleCommitted = true },
				}
			},
		})
	}()
	<-staleEntered

	if err := rt.PushFrame(sessionCtx, FrameInput{JPEG: jpegB, Width: 160, Height: 90, Force: true}); err != nil {
		t.Fatalf("PushFrame newer: %v", err)
	}
	freshMeta := <-frameMetaCh
	<-frameBinCh

	close(releaseStale)
	if err := <-staleErrCh; err != nil {
		t.Fatalf("stale PushFrame returned error: %v", err)
	}
	if staleCommitted {
		t.Fatal("stale frame must not invoke OnCommitted")
	}
	_, emittedID := rt.FrameIDs()
	if emittedID != freshMeta.FrameID {
		t.Fatalf("expected lastEmittedFrameID=%d, got %d", freshMeta.FrameID, emittedID)
	}

	// 5. Canceled per-action context returns context.Canceled without closing shared WS.
	actCtx, actCancel := context.WithCancel(sessionCtx)
	actCancel()
	if err := rt.PushFrame(
		actCtx,
		FrameInput{JPEG: jpegB, Width: 160, Height: 90, Force: true},
	); !errors.Is(
		err,
		context.Canceled,
	) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if err := rt.PushFrame(sessionCtx, FrameInput{JPEG: jpegB, Width: 160, Height: 90, Force: true}); err != nil {
		t.Fatalf("shared WS closed after per-action cancel: %v", err)
	}
	<-frameMetaCh
	<-frameBinCh
}

func TestExecuteCaptureClipAndRunWaitForChange(t *testing.T) {
	t.Parallel()

	t.Run("ExecuteCaptureClip screenshot region and recording", func(t *testing.T) {
		outDir := t.TempDir()
		frame := makeSolidTestJPEG(t, 128, 96, color.RGBA{R: 10, G: 180, B: 90, A: 255})
		provider := func(context.Context) []byte { return frame }

		b64, path, err := ExecuteCaptureClip(
			context.Background(),
			map[string]any{"kind": "screenshot"},
			outDir,
			provider,
		)
		if err != nil || b64 == "" || path == "" {
			t.Fatalf("screenshot clip failed: b64=%d path=%q err=%v", len(b64), path, err)
		}
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("clip file missing: %v", err)
		}

		b64, path, err = ExecuteCaptureClip(
			context.Background(),
			map[string]any{"kind": "region", "x": 100, "y": 100, "w": 400, "h": 400},
			outDir,
			provider,
		)
		if err != nil || b64 == "" || path == "" {
			t.Fatalf("region clip failed: b64=%d path=%q err=%v", len(b64), path, err)
		}

		if _, _, err := ExecuteCaptureClip(
			context.Background(),
			map[string]any{"kind": "screenshot"},
			outDir,
			func(context.Context) []byte { return nil },
		); err == nil {
			t.Fatal("expected error when no frame available")
		}
	})

	t.Run("ComputeEncodedStats JPEG and PNG", func(t *testing.T) {
		makeImg := func(c color.RGBA) *image.RGBA {
			img := image.NewRGBA(image.Rect(0, 0, 64, 64))
			for y := 0; y < 64; y++ {
				for x := 0; x < 64; x++ {
					img.SetRGBA(x, y, c)
				}
			}
			return img
		}
		var redJPEG, greenPNG bytes.Buffer
		_ = jpeg.Encode(&redJPEG, makeImg(color.RGBA{R: 220, G: 30, B: 30, A: 255}), &jpeg.Options{Quality: 90})
		_ = png.Encode(&greenPNG, makeImg(color.RGBA{R: 20, G: 210, B: 40, A: 255}))

		s0, err := ComputeEncodedStats(redJPEG.Bytes())
		if err != nil {
			t.Fatalf("ComputeEncodedStats red: %v", err)
		}
		s1, err := ComputeEncodedStats(greenPNG.Bytes())
		if err != nil {
			t.Fatalf("ComputeEncodedStats green: %v", err)
		}
		if !RegionChanged(s0, s1, 22.0) {
			t.Fatalf("expected red->green RegionChanged=true, got s0=%+v s1=%+v", s0, s1)
		}
		if delta := math.Abs(
			s1.MeanR-s0.MeanR,
		) + math.Abs(
			s1.MeanG-s0.MeanG,
		) + math.Abs(
			s1.MeanB-s0.MeanB,
		); delta < 350 {
			t.Fatalf("expected RGB delta >= 350, got %.1f", delta)
		}
		s0Again, err := ComputeEncodedStats(redJPEG.Bytes())
		if err != nil {
			t.Fatalf("ComputeEncodedStats red repeat: %v", err)
		}
		if bits.OnesCount64(s0.DHash^s0Again.DHash) != 0 {
			t.Fatal("self dHash distance must be 0")
		}
	})

	t.Run("RunWaitForChange passive polling and active stepping with sameAsStepper guard", func(t *testing.T) {
		// Passive polling detects change on 3rd sample and fires then_click.
		var polls int
		var clicked []Point
		spec := ParseWaitForChangeSpec(map[string]any{
			"timeout_ms": "1500",
			"threshold":  "20",
			"then_click": true,
			"click_x":    600,
			"click_y":    400,
		}, 500, 500, true, true)
		err := RunWaitForChange(context.Background(), spec, WaitForChangeHooks{
			PollInterval: 5 * time.Millisecond,
			Sample: func(ctx context.Context, wx, wy, sz int) (RegionStats, error) {
				polls++
				if polls >= 3 {
					return RegionStats{MeanR: 200, MeanG: 200, MeanB: 200}, nil
				}
				return RegionStats{MeanR: 10, MeanG: 10, MeanB: 10}, nil
			},
			Click: func(ctx context.Context, x, y int) error {
				clicked = append(clicked, Point{X: x, Y: y})
				return nil
			},
		})
		if err != nil {
			t.Fatalf("RunWaitForChange passive: %v", err)
		}
		if len(clicked) != 1 || clicked[0] != (Point{X: 600, Y: 400}) {
			t.Fatalf("expected single then_click at (600,400), got %+v", clicked)
		}

		// Active stepping suppresses duplicate click when click_{x,y} matches step_click_{x,y}.
		var stepClicks int
		var keys []string
		stepSpec := ParseWaitForChangeSpec(map[string]any{
			"timeout_ms":   1500,
			"step_click_x": 800,
			"step_click_y": 900,
			"then_click":   true,
			"click_x":      810,
			"click_y":      905,
			"then_key":     "Enter",
		}, 500, 500, true, true)
		stepSample := 0
		err = RunWaitForChange(context.Background(), stepSpec, WaitForChangeHooks{
			PollInterval: 5 * time.Millisecond,
			Sample: func(ctx context.Context, wx, wy, sz int) (RegionStats, error) {
				stepSample++
				if stepSample >= 3 {
					return RegionStats{MeanR: 240, MeanG: 240, MeanB: 240}, nil
				}
				return RegionStats{MeanR: 20, MeanG: 20, MeanB: 20}, nil
			},
			Click: func(ctx context.Context, x, y int) error {
				stepClicks++
				return nil
			},
			Key: func(ctx context.Context, k string) error {
				keys = append(keys, k)
				return nil
			},
		})
		if err != nil {
			t.Fatalf("RunWaitForChange active stepping: %v", err)
		}
		if stepClicks != 2 {
			t.Fatalf("expected 2 step clicks (no duplicate then_click on stepper), got %d", stepClicks)
		}
		if len(keys) != 1 || keys[0] != "Enter" {
			t.Fatalf("expected fallback then_key Enter, got %v", keys)
		}

		// Guard failure aborts immediately without clicking.
		guardErr := errors.New("user yielded")
		err = RunWaitForChange(context.Background(), stepSpec, WaitForChangeHooks{
			PollInterval: 5 * time.Millisecond,
			Sample:       func(context.Context, int, int, int) (RegionStats, error) { return RegionStats{}, nil },
			Guard:        func(context.Context) error { return guardErr },
			Click: func(context.Context, int, int) error {
				t.Fatal("Click must not fire when Guard fails")
				return nil
			},
		})
		if !errors.Is(err, guardErr) {
			t.Fatalf("expected guardErr, got %v", err)
		}
	})
}

func TestHostRuntimeNegotiatesFrameHashCapability(t *testing.T) {
	t.Parallel()

	for _, advertise := range []bool{false, true} {
		name := "legacy_0x02"
		if advertise {
			name = "negotiated_0x03"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			gotPkt := make(chan []byte, 4)
			const hostID = "host-cap"
			const secret = "secret-cap"

			authOK := map[string]any{"type": "auth_ok"}
			if advertise {
				authOK["frame_hash"] = true
			}

			mux := http.NewServeMux()
			mux.HandleFunc("/host", func(w http.ResponseWriter, r *http.Request) {
				c, err := websocket.Accept(w, r, nil)
				if err != nil {
					return
				}
				defer func() { _ = c.CloseNow() }()
				ctx := r.Context()
				if _, _, err := c.Read(ctx); err != nil {
					return
				}
				_ = writeWSJSON(ctx, c, map[string]any{"type": "challenge", "challenge": "nonce-h"})
				if _, _, err := c.Read(ctx); err != nil {
					return
				}
				_ = writeWSJSON(ctx, c, map[string]any{"type": "auth_ok"})
				for {
					if _, _, err := c.Read(ctx); err != nil {
						return
					}
				}
			})
			mux.HandleFunc("/frames", func(w http.ResponseWriter, r *http.Request) {
				c, err := websocket.Accept(w, r, nil)
				if err != nil {
					return
				}
				defer func() { _ = c.CloseNow() }()
				ctx := r.Context()
				if _, _, err := c.Read(ctx); err != nil {
					return
				}
				_ = writeWSJSON(ctx, c, map[string]any{"type": "challenge", "challenge": "nonce-f"})
				if _, _, err := c.Read(ctx); err != nil {
					return
				}
				_ = writeWSJSON(ctx, c, authOK)
				for {
					mt, data, err := c.Read(ctx)
					if err != nil {
						return
					}
					if mt == websocket.MessageBinary {
						cp := append([]byte(nil), data...)
						select {
						case gotPkt <- cp:
						default:
						}
					}
				}
			})
			ts := httptest.NewServer(mux)
			defer ts.Close()

			jpegBytes := makeSolidTestJPEG(t, 64, 48, color.RGBA{R: 40, G: 120, B: 200, A: 255})
			var rt *HostRuntime
			drv := &fakeHostDriver{
				captureFn: func(ctx context.Context, force bool) error {
					return rt.PushFrame(ctx, FrameInput{
						JPEG:   jpegBytes,
						Width:  64,
						Height: 48,
						Force:  force,
					})
				},
			}
			rt = NewHostRuntime(drv, RuntimeConfig{
				ServerURL:     ts.URL,
				FrameInterval: time.Hour,
				Heartbeat:     time.Hour,
				Creds:         func() (Creds, error) { return Creds{HostID: hostID, Secret: secret}, nil },
			})

			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- rt.RunSession(ctx) }()

			select {
			case pkt := <-gotPkt:
				_, _, _, gotHash, hasHash, _, err := protocol.ParseBinaryVideoFrameWithHash(pkt)
				if err != nil {
					t.Fatalf("ParseBinaryVideoFrameWithHash: %v", err)
				}
				if advertise {
					if pkt[0] != protocol.FrameVideoJPEGWithHash || !hasHash {
						t.Fatalf("expected 0x03 frame with hash when advertised, got prefix=0x%02x hasHash=%v", pkt[0], hasHash)
					}
					wantHash, err := vision.FrameDiffHash(jpegBytes)
					if err != nil || gotHash != wantHash {
						t.Fatalf("got hash=%016x want=%016x err=%v", gotHash, wantHash, err)
					}
				} else if pkt[0] != protocol.FrameVideoJPEG || hasHash {
					t.Fatalf("expected legacy 0x02 frame without hash when unadvertised, got prefix=0x%02x hasHash=%v", pkt[0], hasHash)
				}
			case <-ctx.Done():
				t.Fatal("timed out waiting for binary video frame")
			}
			cancel()
			<-done
		})
	}
}

func TestHostRuntimeRunSessionExitsWhenFramesSocketDropsWhileHostHealthy(t *testing.T) {
	t.Parallel()

	creds := Creds{HostID: "frames-drop-host", Secret: "frames-drop-secret"}
	nonce := "nonce-frames-drop"
	frameJPEG := makeSolidTestJPEG(t, 64, 48, color.RGBA{R: 30, G: 90, B: 180, A: 255})

	authConn := func(ctx context.Context, c *websocket.Conn) bool {
		if _, _, err := c.Read(ctx); err != nil {
			return false
		}
		if err := writeWSJSON(ctx, c, map[string]any{"type": "challenge", "challenge": nonce}); err != nil {
			return false
		}
		_, authRaw, err := c.Read(ctx)
		if err != nil {
			return false
		}
		var auth struct {
			HostID    string `json:"host_id"`
			Signature string `json:"signature"`
		}
		if json.Unmarshal(authRaw, &auth) != nil ||
			!protocol.VerifyChallenge(auth.HostID, creds.Secret, nonce, auth.Signature) {
			return false
		}
		return writeWSJSON(ctx, c, map[string]any{"type": "auth_ok"}) == nil
	}

	var (
		heartbeats atomic.Int32
		dropFrames = make(chan struct{})
		gotFrame   = make(chan struct{}, 1)
	)

	mux := http.NewServeMux()
	mux.HandleFunc("/host", func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = c.CloseNow() }()
		ctx := r.Context()
		if !authConn(ctx, c) {
			return
		}
		for {
			_, data, err := c.Read(ctx)
			if err != nil {
				return
			}
			var msg map[string]any
			if json.Unmarshal(data, &msg) == nil && msg["type"] == "heartbeat" {
				heartbeats.Add(1)
			}
		}
	})
	mux.HandleFunc("/frames", func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = c.CloseNow() }()
		ctx := r.Context()
		if !authConn(ctx, c) {
			return
		}
		// Read the initial frame, then wait for dropFrames and close ONLY /frames.
		if _, _, err := c.Read(ctx); err != nil {
			return
		}
		select {
		case gotFrame <- struct{}{}:
		default:
		}
		select {
		case <-dropFrames:
			_ = c.Close(websocket.StatusGoingAway, "frames dropped")
		case <-ctx.Done():
		}
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	var rt *HostRuntime
	var transientFail atomic.Bool
	transientFail.Store(true)
	driver := &fakeHostDriver{
		captureFn: func(ctx context.Context, force bool) error {
			// Also prove a transient non-transport capture error does NOT terminate RunSession.
			if !force && transientFail.Swap(false) {
				return errors.New("transient capture error")
			}
			return rt.PushFrame(ctx, FrameInput{
				JPEG:   frameJPEG,
				Width:  64,
				Height: 48,
				Force:  force,
			})
		},
	}
	rt = NewHostRuntime(driver, RuntimeConfig{
		ServerURL:     srv.URL,
		FrameInterval: 20 * time.Millisecond,
		Heartbeat:     20 * time.Millisecond,
		Creds:         func() (Creds, error) { return creds, nil },
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- rt.RunSession(ctx) }()

	select {
	case <-gotFrame:
	case <-ctx.Done():
		t.Fatal("timed out waiting for initial frame")
	}

	// Let at least one heartbeat + transient capture error pass while session stays healthy.
	deadline := time.Now().Add(time.Second)
	for heartbeats.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(15 * time.Millisecond)
	}
	select {
	case err := <-done:
		t.Fatalf("RunSession exited prematurely before /frames drop: %v", err)
	default:
	}

	// Now drop ONLY /frames while /host remains alive and healthy.
	close(dropFrames)

	select {
	case err := <-done:
		if err == nil || errors.Is(err, context.Canceled) {
			t.Fatalf("expected non-cancel error when /frames dropped, got %v", err)
		}
		if !strings.Contains(err.Error(), "frames") {
			t.Fatalf("expected frames error, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("RunSession stayed blind forever after /frames dropped while /host stayed alive")
	}
}

func TestHostRuntimeAdaptiveMotionFrameInterval(t *testing.T) {
	t.Parallel()
	creds := Creds{HostID: "h-adapt", Secret: "sec-adapt"}
	authConn := func(ctx context.Context, c *websocket.Conn) bool {
		if err := writeWSJSON(ctx, c, map[string]any{"type": "challenge", "challenge": "n1"}); err != nil {
			return false
		}
		if _, _, err := c.Read(ctx); err != nil {
			return false
		}
		return writeWSJSON(ctx, c, map[string]any{"type": "auth_ok", "supports_frame_hash": true}) == nil
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/host", func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = c.CloseNow() }()
		ctx := r.Context()
		if !authConn(ctx, c) {
			return
		}
		for {
			if _, _, err := c.Read(ctx); err != nil {
				return
			}
		}
	})
	mux.HandleFunc("/frames", func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = c.CloseNow() }()
		ctx := r.Context()
		if !authConn(ctx, c) {
			return
		}
		for {
			if _, _, err := c.Read(ctx); err != nil {
				return
			}
		}
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	// Two distinct JPEGs with different DiffHashes.
	jpegA := makeSolidTestJPEG(t, 64, 48, color.RGBA{R: 20, G: 40, B: 220, A: 255})
	jpegB := makeSolidTestJPEG(t, 64, 48, color.RGBA{R: 220, G: 40, B: 40, A: 255})

	var (
		rt           *HostRuntime
		moving       atomic.Bool
		captureCount atomic.Int32
		flip         atomic.Bool
	)
	moving.Store(true)
	driver := &fakeHostDriver{
		captureFn: func(ctx context.Context, force bool) error {
			captureCount.Add(1)
			img := jpegA
			dh := uint64(0x00ff00ff00ff00ff)
			if moving.Load() && flip.Swap(!flip.Load()) {
				img = jpegB
				dh = uint64(0xff00ff00ff00ff00)
			}
			return rt.PushFrame(ctx, FrameInput{
				JPEG:        img,
				DiffHash:    dh,
				HasDiffHash: true,
				Width:       64,
				Height:      48,
				Force:       force,
			})
		},
	}
	rt = NewHostRuntime(driver, RuntimeConfig{
		ServerURL:           srv.URL,
		FrameInterval:       400 * time.Millisecond,
		MotionFrameInterval: 25 * time.Millisecond,
		Heartbeat:           time.Second,
		Creds:               func() (Creds, error) { return creds, nil },
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- rt.RunSession(ctx) }()

	// While moving, fast 25ms cadence should produce >=4 captures well inside 250ms.
	deadline := time.Now().Add(400 * time.Millisecond)
	for captureCount.Load() < 5 && time.Now().Before(deadline) {
		time.Sleep(15 * time.Millisecond)
	}
	if got := captureCount.Load(); got < 5 {
		t.Fatalf("expected >=5 rapid captures at 25ms MotionFrameInterval, got %d", got)
	}

	// Stop motion -> after 3 static frames, cadence backs off to 400ms FrameInterval.
	moving.Store(false)
	time.Sleep(150 * time.Millisecond) // allow 3 static ticks (~75ms) to enter backoff
	before := captureCount.Load()
	time.Sleep(220 * time.Millisecond)
	after := captureCount.Load()
	if delta := after - before; delta > 2 {
		t.Fatalf("expected static backoff to 400ms FrameInterval (<=2 captures in 220ms), got %d", delta)
	}
	cancel()
	<-done
}
