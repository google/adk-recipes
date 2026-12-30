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
	"errors"
	"fmt"
	"math/bits"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/google/adk-recipes/core/go/computer-use/internal/actions"
	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/core/go/computer-use/internal/vision"
)

const (
	defaultRuntimeFrameInterval = time.Second
	defaultRuntimeHeartbeat     = time.Second
	defaultRuntimeWriteTimeout  = 10 * time.Second
	maxSeenActionIDs            = 1024
)

// ParseActionCommand unwraps an incoming /host "action" JSON envelope
// ("command", "action", or flat) into a protocol.ActionCommand.
func ParseActionCommand(env map[string]any) (protocol.ActionCommand, bool) {
	var rawObj any = env
	if inner, ok := env["command"]; ok {
		rawObj = inner
	} else if inner, ok := env["action"]; ok {
		rawObj = inner
	}
	b, err := json.Marshal(rawObj)
	if err != nil {
		return protocol.ActionCommand{}, false
	}
	var cmd protocol.ActionCommand
	if json.Unmarshal(b, &cmd) != nil || cmd.ID == "" || cmd.Kind == "" {
		return protocol.ActionCommand{}, false
	}
	if cmd.Args == nil {
		cmd.Args = map[string]any{}
	}
	return cmd, true
}

// IsPreMoveCommand reports whether cmd is a pre_move probe.
func IsPreMoveCommand(cmd protocol.ActionCommand) bool {
	if string(cmd.Kind) == "pre_move" {
		return true
	}
	if cmd.Kind == protocol.ActionMove {
		if pm, ok := cmd.Args["pre_move"].(bool); ok && pm {
			return true
		}
	}
	return false
}

// ActionOutcome is returned by HostDriver.ExecuteAction to build action_result.
type ActionOutcome struct {
	Ack    actions.ActionAck
	Status string
	Extra  map[string]any
}

// HostDriver is the narrow port implemented by OS/browser desktop host adapters
// (Chrome CDP, native Linux, or an in-memory test fake) behind HostRuntime.
type HostDriver interface {
	Hello() map[string]any
	CaptureFrame(ctx context.Context, force bool) error
	CaptureCropPHash(ctx context.Context, x, y int) (string, error)
	ExecuteAction(ctx context.Context, cmd protocol.ActionCommand) (ActionOutcome, error)
}

// FrameGateConfig controls diff-gating and wire-cap normalization in PushFrame.
type FrameGateConfig struct {
	MaxDiffBits        int
	RequireSameLength  bool
	MaxStaticSkip      time.Duration
	NormalizeOversized bool
	MaxFrameWidth      int
}

// RuntimeConfig configures a HostRuntime instance.
type RuntimeConfig struct {
	ServerURL           string
	FrameInterval       time.Duration
	MotionFrameInterval time.Duration // Optional faster capture cadence while frames are changing.
	Heartbeat           time.Duration
	WriteTimeout        time.Duration
	FrameGate           FrameGateConfig
	Creds               func() (Creds, error)
	OnSessionStart      func(sessionCtx context.Context) (cleanup func(), err error)
	OnRequestFrame      func()
	OnControlMessage    func(ctx context.Context, msgType string, env map[string]any, raw []byte)
	LogError            func(format string, args ...any)
}

// FrameMeta describes metadata and follow-up messages emitted atomically with a frame.
type FrameMeta struct {
	Message     any
	EmitExtra   func(writeCtx context.Context)
	OnCommitted func()
}

// FrameInput describes a captured JPEG frame submitted to HostRuntime.PushFrame.
type FrameInput struct {
	JPEG        []byte
	Decoded     *vision.DecodedFrame
	DiffHash    uint64
	HasDiffHash bool
	Width       int
	Height      int
	Force       bool
	FetchMeta   func(ctx context.Context) any
	BuildMeta   func(frameID int64, diffHash uint64, fetched any) FrameMeta
}

type inFlightAction struct {
	cancel context.CancelFunc
	acked  bool
}

type queuedAction struct {
	sessionCtx context.Context
	conn       *websocket.Conn
	cmd        protocol.ActionCommand
	actCtx     context.Context
	entry      *inFlightAction
}

// HostRuntime owns dual-WebSocket (/host + /frames) session lifecycle,
// 1s heartbeat, periodic/on-demand frame loop, diff-gated monotonic frame
// emission, control routing, FIFO action queue with bounded dedupe, and cancel/ack.
type HostRuntime struct {
	driver HostDriver
	cfg    RuntimeConfig

	// Lock order: frameEmitMu (outer) -> mu; hostWriteMu/framesWriteMu are leaf locks.
	frameEmitMu   sync.Mutex
	hostWriteMu   sync.Mutex
	framesWriteMu sync.Mutex

	mu                  sync.Mutex
	closed              bool
	sessionGen          uint64
	sessionCtx          context.Context
	sessionErrCh        chan error
	hostConn            *websocket.Conn
	framesConn          *websocket.Conn
	framesSupportsHash  bool
	frameReqCh          chan struct{}
	lastFrame           []byte
	lastFrameID         int64
	lastEmittedFrameID  int64
	lastDiffHash        uint64
	hasDiffHash         bool
	lastSentAt          time.Time
	consecutiveStatic   atomic.Int32
	seenActions         map[string]struct{}
	seenOrder           []string
	activeActions       map[string]*inFlightAction
	actionQueue         []queuedAction
	actionWorkerRunning bool
	actionWorkerWG      sync.WaitGroup
}

// NewHostRuntime constructs a HostRuntime bound to driver and cfg.
func NewHostRuntime(driver HostDriver, cfg RuntimeConfig) *HostRuntime {
	if cfg.FrameInterval <= 0 {
		cfg.FrameInterval = defaultRuntimeFrameInterval
	}
	if cfg.Heartbeat <= 0 {
		cfg.Heartbeat = defaultRuntimeHeartbeat
	}
	if cfg.WriteTimeout <= 0 {
		cfg.WriteTimeout = defaultRuntimeWriteTimeout
	}
	return &HostRuntime{
		driver:        driver,
		cfg:           cfg,
		seenActions:   make(map[string]struct{}),
		activeActions: make(map[string]*inFlightAction),
	}
}

// RunSession opens authenticated /host and /frames WebSockets and runs the
// heartbeat, frame capture, and control loops until ctx cancels or I/O fails.
func (r *HostRuntime) RunSession(ctx context.Context) error {
	if r.cfg.Creds == nil {
		return ErrAuthRejected
	}
	creds, err := r.cfg.Creds()
	if err != nil {
		return err
	}

	hostConn, _, err := r.dialWS(ctx, "/host", creds)
	if err != nil {
		return err
	}
	defer func() { _ = hostConn.CloseNow() }()

	framesConn, framesAuthOK, err := r.dialWS(ctx, "/frames", creds)
	if err != nil {
		return err
	}
	defer func() { _ = framesConn.CloseNow() }()
	supportsFrameHash, _ := framesAuthOK["frame_hash"].(bool)

	sessionCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	frameReqCh := make(chan struct{}, 1)
	errCh := make(chan error, 4)
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return context.Canceled
	}
	r.sessionGen++
	gen := r.sessionGen
	r.hostConn = hostConn
	r.framesConn = framesConn
	r.framesSupportsHash = supportsFrameHash
	r.sessionCtx = sessionCtx
	r.sessionErrCh = errCh
	r.frameReqCh = frameReqCh
	r.mu.Unlock()

	var cleanup func()
	defer func() {
		cancel()
		r.mu.Lock()
		r.cancelAllLocked()
		if r.sessionGen == gen {
			if r.hostConn == hostConn {
				r.hostConn = nil
			}
			if r.framesConn == framesConn {
				r.framesConn = nil
				r.framesSupportsHash = false
			}
			if r.sessionCtx == sessionCtx {
				r.sessionCtx = nil
			}
			if r.sessionErrCh == errCh {
				r.sessionErrCh = nil
			}
			if r.frameReqCh == frameReqCh {
				r.frameReqCh = nil
			}
		}
		r.mu.Unlock()
		if cleanup != nil {
			cleanup()
		}
		r.actionWorkerWG.Wait()
	}()

	if r.cfg.OnSessionStart != nil {
		var startErr error
		if cleanup, startErr = r.cfg.OnSessionStart(sessionCtx); startErr != nil {
			return startErr
		}
	}

	go func() {
		ticker := time.NewTicker(r.cfg.Heartbeat)
		defer ticker.Stop()
		for {
			select {
			case <-sessionCtx.Done():
				return
			case <-ticker.C:
				if err := r.WriteHostJSON(sessionCtx, map[string]any{
					"type":  "heartbeat",
					"ts_ms": time.Now().UnixMilli(),
				}); err != nil {
					if sessionCtx.Err() == nil {
						select {
						case errCh <- err:
						default:
						}
					}
					return
				}
			}
		}
	}()

	// Monitor /frames for server-side close/EOF even while the screen is static.
	go func() {
		for {
			if _, _, err := framesConn.Read(sessionCtx); err != nil {
				if sessionCtx.Err() == nil {
					select {
					case errCh <- fmt.Errorf("frames socket closed: %w", err):
					default:
					}
				}
				return
			}
		}
	}()

	go func() {
		r.consecutiveStatic.Store(0)
		nextInterval := func() time.Duration {
			if r.cfg.MotionFrameInterval > 0 && r.cfg.MotionFrameInterval < r.cfg.FrameInterval &&
				r.consecutiveStatic.Load() < 3 {
				return r.cfg.MotionFrameInterval
			}
			return r.cfg.FrameInterval
		}
		if err := r.driver.CaptureFrame(sessionCtx, true); err != nil && sessionCtx.Err() == nil {
			r.logError("initial frame capture failed: %v", err)
		}
		timer := time.NewTimer(nextInterval())
		defer timer.Stop()
		for {
			select {
			case <-sessionCtx.Done():
				return
			case <-frameReqCh:
				if err := r.driver.CaptureFrame(sessionCtx, true); err != nil {
					if errors.Is(err, context.Canceled) || sessionCtx.Err() != nil {
						return
					}
					r.logError("request_frame capture failed: %v", err)
				}
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				timer.Reset(nextInterval())
			case <-timer.C:
				if err := r.driver.CaptureFrame(sessionCtx, false); err != nil {
					if errors.Is(err, context.Canceled) || sessionCtx.Err() != nil {
						return
					}
					// Count failed captures toward static backoff so a dead tab does not spin at MotionFrameInterval.
					r.consecutiveStatic.Add(1)
					r.logError("periodic frame capture failed: %v", err)
				}
				timer.Reset(nextInterval())
			}
		}
	}()

	go func() {
		for {
			mt, data, err := hostConn.Read(sessionCtx)
			if err != nil {
				if sessionCtx.Err() == nil {
					select {
					case errCh <- err:
					default:
					}
				}
				return
			}
			if mt == websocket.MessageText {
				r.HandleControl(sessionCtx, data)
			}
		}
	}()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-errCh:
		cancel()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
}

func (r *HostRuntime) dialWS(ctx context.Context, path string, creds Creds) (*websocket.Conn, map[string]any, error) {
	wsURL, err := HTTPToWSURL(r.cfg.ServerURL, path)
	if err != nil {
		return nil, nil, err
	}
	return DialAuthenticatedWSWithAuthOK(ctx, wsURL, creds, r.driver.Hello())
}

// AttachSession binds already-dialed /host and /frames WebSockets to the runtime.
func (r *HostRuntime) AttachSession(sessionCtx context.Context, hostConn, framesConn *websocket.Conn) {
	r.mu.Lock()
	r.sessionGen++
	r.sessionCtx = sessionCtx
	r.sessionErrCh = nil
	r.hostConn = hostConn
	r.framesConn = framesConn
	r.framesSupportsHash = false
	r.frameReqCh = nil
	r.mu.Unlock()
}

// Close cancels active/queued actions silently, closes sockets, and drains the worker.
func (r *HostRuntime) Close() error {
	r.mu.Lock()
	r.closed = true
	hostConn, framesConn := r.hostConn, r.framesConn
	r.hostConn, r.framesConn, r.sessionCtx, r.sessionErrCh, r.frameReqCh = nil, nil, nil, nil, nil
	r.cancelAllLocked()
	r.mu.Unlock()

	if hostConn != nil {
		_ = hostConn.CloseNow()
	}
	if framesConn != nil {
		_ = framesConn.CloseNow()
	}
	r.actionWorkerWG.Wait()
	return nil
}

// Connected reports whether both /host and /frames WebSockets are attached.
func (r *HostRuntime) Connected() bool {
	r.mu.Lock()
	ok := r.hostConn != nil && r.framesConn != nil
	r.mu.Unlock()
	return ok
}

// ControlConnected reports whether the /host control WebSocket is attached.
func (r *HostRuntime) ControlConnected() bool {
	r.mu.Lock()
	ok := r.hostConn != nil
	r.mu.Unlock()
	return ok
}

// SessionContext returns the active session context, or nil if disconnected.
func (r *HostRuntime) SessionContext() context.Context {
	r.mu.Lock()
	sctx := r.sessionCtx
	r.mu.Unlock()
	return sctx
}

// SessionGen returns the monotonic generation incremented on each session bind.
func (r *HostRuntime) SessionGen() uint64 {
	r.mu.Lock()
	gen := r.sessionGen
	r.mu.Unlock()
	return gen
}

// LastFrame returns the last committed (or seeded) JPEG frame.
func (r *HostRuntime) LastFrame() []byte {
	r.mu.Lock()
	b := r.lastFrame
	r.mu.Unlock()
	return b
}

// SeedLastFrame stores an offline fallback JPEG without altering diff-gate state.
func (r *HostRuntime) SeedLastFrame(jpegBytes []byte) {
	r.mu.Lock()
	r.lastFrame = jpegBytes
	r.mu.Unlock()
}

// HasDiffHash reports whether at least one frame has been committed.
func (r *HostRuntime) HasDiffHash() bool {
	r.mu.Lock()
	ok := r.hasDiffHash
	r.mu.Unlock()
	return ok
}

// FrameIDs returns (lastFrameID, lastEmittedFrameID) for staleness checks.
func (r *HostRuntime) FrameIDs() (int64, int64) {
	r.mu.Lock()
	lastID, emittedID := r.lastFrameID, r.lastEmittedFrameID
	r.mu.Unlock()
	return lastID, emittedID
}

// WaitActionWorker blocks until the serialized action worker has drained.
func (r *HostRuntime) WaitActionWorker() {
	r.actionWorkerWG.Wait()
}

// WithFrameEmitLock serializes out-of-band metadata emission against PushFrame.
func (r *HostRuntime) WithFrameEmitLock(fn func()) {
	r.frameEmitMu.Lock()
	defer r.frameEmitMu.Unlock()
	fn()
}

// WriteHostJSON writes v to /host using the session context for timeouts so a
// canceled per-action context never tears down the shared WebSocket.
func (r *HostRuntime) WriteHostJSON(ctx context.Context, v any) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	r.mu.Lock()
	conn, baseCtx := r.hostConn, r.sessionCtx
	r.mu.Unlock()
	if conn == nil {
		return errors.New("host control socket not connected")
	}
	if baseCtx == nil {
		baseCtx = ctx
	}
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	writeCtx, cancel := context.WithTimeout(baseCtx, r.cfg.WriteTimeout)
	defer cancel()
	return r.writeConnJSON(writeCtx, conn, v)
}

func (r *HostRuntime) writeConnJSON(ctx context.Context, conn *websocket.Conn, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	r.hostWriteMu.Lock()
	defer r.hostWriteMu.Unlock()
	return conn.Write(ctx, websocket.MessageText, b)
}

func (r *HostRuntime) notifySessionError(conn *websocket.Conn, err error) {
	if err == nil || conn == nil {
		return
	}
	r.mu.Lock()
	errCh := r.sessionErrCh
	match := errCh != nil && (r.framesConn == conn || r.hostConn == conn)
	r.mu.Unlock()
	if !match {
		return
	}
	select {
	case errCh <- err:
	default:
	}
}

func (r *HostRuntime) writeConnBinary(ctx context.Context, conn *websocket.Conn, pkt []byte) error {
	r.framesWriteMu.Lock()
	defer r.framesWriteMu.Unlock()
	return conn.Write(ctx, websocket.MessageBinary, pkt)
}

func (r *HostRuntime) shouldSkipLocked(diffHash uint64, jpegLen int, now time.Time) bool {
	if !r.hasDiffHash || bits.OnesCount64(r.lastDiffHash^diffHash) > r.cfg.FrameGate.MaxDiffBits {
		return false
	}
	if r.cfg.FrameGate.RequireSameLength && jpegLen != len(r.lastFrame) {
		return false
	}
	if r.cfg.FrameGate.MaxStaticSkip > 0 && now.Sub(r.lastSentAt) >= r.cfg.FrameGate.MaxStaticSkip {
		return false
	}
	return true
}

// PushFrame normalizes (when configured), diff-gates, reserves a monotonic
// FrameID, fetches metadata unlocked, drops stale frames, writes metadata +
// binary frame, and commits LastFrame/diff-hash only after writes succeed.
func (r *HostRuntime) PushFrame(ctx context.Context, in FrameInput) error {
	jpegBytes := in.JPEG
	if len(jpegBytes) == 0 {
		return errors.New("empty jpeg frame")
	}
	decoded, diffHash, hasDiff := in.Decoded, in.DiffHash, in.HasDiffHash
	if r.cfg.FrameGate.NormalizeOversized && len(jpegBytes) > protocol.MaxJPEGFrameBytes {
		norm, _, _, _, _, normDec, err := NormalizeFrame(
			jpegBytes,
			r.cfg.FrameGate.MaxFrameWidth,
			protocol.MaxJPEGFrameBytes,
		)
		if err != nil {
			return err
		}
		jpegBytes, decoded, hasDiff = norm, normDec, false
	}
	if !hasDiff {
		if decoded == nil {
			decoded = vision.NewDecodedFrame(jpegBytes)
		}
		var err error
		if diffHash, err = decoded.FrameDiffHash(); err != nil {
			return err
		}
	}

	now := time.Now()
	var (
		frameID            int64
		fetched            any
		pkt                []byte
		pktSupportsHash    bool
		framesSupportsHash bool
	)
	if in.FetchMeta != nil {
		r.mu.Lock()
		if !in.Force && r.shouldSkipLocked(diffHash, len(jpegBytes), now) {
			r.consecutiveStatic.Add(1)
			r.mu.Unlock()
			return nil
		}
		r.lastFrameID++
		frameID = r.lastFrameID
		framesSupportsHash = r.framesSupportsHash
		r.mu.Unlock()

		fetched = in.FetchMeta(ctx)
		pktSupportsHash = framesSupportsHash
		var err error
		if framesSupportsHash {
			pkt, err = protocol.EncodeBinaryVideoFrameWithHash(
				uint32(frameID),
				uint16(in.Width),
				uint16(in.Height),
				diffHash,
				jpegBytes,
			)
		} else {
			pkt, err = protocol.EncodeBinaryVideoFrame(
				uint32(frameID),
				uint16(in.Width),
				uint16(in.Height),
				jpegBytes,
			)
		}
		if err != nil {
			return err
		}
	}

	r.frameEmitMu.Lock()
	defer r.frameEmitMu.Unlock()

	r.mu.Lock()
	if in.FetchMeta != nil {
		// Drop stale frame if a newer one was assigned or emitted during FetchMeta.
		if frameID < r.lastFrameID || frameID <= r.lastEmittedFrameID {
			r.mu.Unlock()
			return nil
		}
	} else {
		if !in.Force && r.shouldSkipLocked(diffHash, len(jpegBytes), now) {
			r.consecutiveStatic.Add(1)
			r.mu.Unlock()
			return nil
		}
		r.lastFrameID++
		frameID = r.lastFrameID
	}
	hostConn, framesConn, writeBase := r.hostConn, r.framesConn, r.sessionCtx
	framesSupportsHash = r.framesSupportsHash
	r.mu.Unlock()

	if pkt == nil || pktSupportsHash != framesSupportsHash {
		var err error
		if framesSupportsHash {
			pkt, err = protocol.EncodeBinaryVideoFrameWithHash(
				uint32(frameID),
				uint16(in.Width),
				uint16(in.Height),
				diffHash,
				jpegBytes,
			)
		} else {
			pkt, err = protocol.EncodeBinaryVideoFrame(
				uint32(frameID),
				uint16(in.Width),
				uint16(in.Height),
				jpegBytes,
			)
		}
		if err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if hostConn == nil || framesConn == nil {
		return errors.New("host session not connected")
	}
	if writeBase == nil {
		writeBase = ctx
	}

	var fm FrameMeta
	if in.BuildMeta != nil {
		fm = in.BuildMeta(frameID, diffHash, fetched)
	}
	if fm.Message == nil {
		fm.Message = protocol.HostFrameMeta{
			Type:    "frame_meta",
			FrameID: frameID,
			Width:   in.Width,
			Height:  in.Height,
			PHash:   fmt.Sprintf("%016x", diffHash),
			TS:      protocol.NowUnix(),
		}
	}

	writeCtx, writeCancel := context.WithTimeout(writeBase, r.cfg.WriteTimeout)
	defer writeCancel()
	if err := r.writeConnJSON(writeCtx, hostConn, fm.Message); err != nil {
		if writeBase.Err() == nil {
			r.notifySessionError(hostConn, fmt.Errorf("host frame_meta write failed: %w", err))
		}
		return err
	}
	if fm.EmitExtra != nil {
		fm.EmitExtra(writeCtx)
	}
	if err := r.writeConnBinary(writeCtx, framesConn, pkt); err != nil {
		if writeBase.Err() == nil {
			r.notifySessionError(framesConn, fmt.Errorf("frames write failed: %w", err))
		}
		return err
	}

	r.mu.Lock()
	r.lastEmittedFrameID = frameID
	r.lastFrame = jpegBytes
	r.lastDiffHash = diffHash
	r.hasDiffHash = true
	r.lastSentAt = now
	r.consecutiveStatic.Store(0)
	r.mu.Unlock()

	if fm.OnCommitted != nil {
		fm.OnCommitted()
	}
	return nil
}

// HandleControl parses and dispatches one JSON control message from /host.
func (r *HostRuntime) HandleControl(ctx context.Context, raw []byte) {
	var env map[string]any
	if json.Unmarshal(raw, &env) != nil {
		return
	}
	msgType, _ := env["type"].(string)
	switch msgType {
	case "ping", "heartbeat":
		_ = r.WriteHostJSON(ctx, map[string]any{"type": "pong", "ts_ms": time.Now().UnixMilli()})

	case "request_frame":
		if r.cfg.OnRequestFrame != nil {
			r.cfg.OnRequestFrame()
		}
		r.mu.Lock()
		reqCh, hasFrames := r.frameReqCh, r.framesConn != nil
		r.mu.Unlock()
		if reqCh != nil {
			select {
			case reqCh <- struct{}{}:
			default:
			}
		} else if hasFrames {
			go func() {
				if err := r.driver.CaptureFrame(ctx, true); err != nil && ctx.Err() == nil {
					r.logError("request_frame capture failed: %v", err)
				}
			}()
		}

	case "capture_crop_phash":
		reqID, _ := env["request_id"].(string)
		if reqID == "" {
			reqID, _ = env["id"].(string)
		}
		x, hasX := waitArgInt(env, "x")
		y, hasY := waitArgInt(env, "y")
		go func() {
			phash := ""
			if hasX && hasY {
				phash, _ = r.driver.CaptureCropPHash(ctx, x, y)
			}
			_ = r.WriteHostJSON(ctx, map[string]any{"type": "crop_phash", "request_id": reqID, "phash": phash})
		}()

	case "cancel_action":
		actionID, _ := env["action_id"].(string)
		if actionID == "" {
			actionID, _ = env["id"].(string)
		}
		if actionID != "" {
			r.cancelAction(ctx, actionID, "canceled by server")
		}

	case "cancel_actions", "clear_queue":
		r.CancelAllAndNotify(ctx, "canceled by server")

	case "action":
		if cmd, ok := ParseActionCommand(env); ok {
			r.enqueueAction(ctx, cmd)
		}

	default:
		if r.cfg.OnControlMessage != nil {
			r.cfg.OnControlMessage(ctx, msgType, env, raw)
		}
	}
}

func (r *HostRuntime) enqueueAction(ctx context.Context, cmd protocol.ActionCommand) {
	actCtx, actCancel := context.WithCancel(ctx)
	entry := &inFlightAction{cancel: actCancel}

	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		actCancel()
		return
	}
	if _, dup := r.seenActions[cmd.ID]; dup {
		r.mu.Unlock()
		actCancel()
		return
	}
	r.seenActions[cmd.ID] = struct{}{}
	r.seenOrder = append(r.seenOrder, cmd.ID)
	if len(r.seenOrder) > maxSeenActionIDs {
		delete(r.seenActions, r.seenOrder[0])
		r.seenOrder = r.seenOrder[1:]
	}
	r.activeActions[cmd.ID] = entry
	sctx := r.sessionCtx
	if sctx == nil {
		sctx = ctx
	}
	r.actionQueue = append(r.actionQueue, queuedAction{
		sessionCtx: sctx,
		conn:       r.hostConn,
		cmd:        cmd,
		actCtx:     actCtx,
		entry:      entry,
	})
	if !r.actionWorkerRunning {
		r.actionWorkerRunning = true
		r.actionWorkerWG.Add(1)
		go r.runActionWorker()
	}
	r.mu.Unlock()
}

func (r *HostRuntime) runActionWorker() {
	defer r.actionWorkerWG.Done()
	for {
		r.mu.Lock()
		if len(r.actionQueue) == 0 {
			r.actionWorkerRunning = false
			r.mu.Unlock()
			return
		}
		item := r.actionQueue[0]
		r.actionQueue[0] = queuedAction{}
		r.actionQueue = r.actionQueue[1:]
		r.mu.Unlock()

		r.runQueuedAction(item)
	}
}

func (r *HostRuntime) runQueuedAction(item queuedAction) {
	defer func() {
		item.entry.cancel()
		r.mu.Lock()
		if cur, ok := r.activeActions[item.cmd.ID]; ok && cur == item.entry {
			delete(r.activeActions, item.cmd.ID)
		}
		r.mu.Unlock()
	}()

	if item.actCtx.Err() != nil {
		r.mu.Lock()
		alreadyAcked := item.entry.acked
		item.entry.acked = true
		r.mu.Unlock()
		if !alreadyAcked && item.conn != nil {
			r.writeCancelAck(item.sessionCtx, item.conn, item.cmd.ID, item.actCtx.Err().Error())
		}
		return
	}

	start := time.Now()
	outcome, execErr := r.driver.ExecuteAction(item.actCtx, item.cmd)
	latencyMs := float64(time.Since(start).Microseconds()) / 1000.0

	r.mu.Lock()
	if item.entry.acked {
		r.mu.Unlock()
		return
	}
	item.entry.acked = true
	r.mu.Unlock()

	errMsg := ""
	if execErr != nil {
		errMsg = execErr.Error()
	}
	reply := map[string]any{
		"type":       "action_result",
		"action_id":  item.cmd.ID,
		"ok":         execErr == nil,
		"error":      errMsg,
		"latency_ms": latencyMs,
		"post_phash": outcome.Ack.PostPHash,
	}
	if outcome.Status != "" {
		reply["status"] = outcome.Status
	}
	if outcome.Ack.PostBytes > 0 {
		reply["post_diff_hash"] = fmt.Sprintf("%016x", outcome.Ack.PostDiffHash)
		reply["post_bytes"] = outcome.Ack.PostBytes
	}
	if outcome.Ack.ClipB64 != "" {
		reply["clip_b64"] = outcome.Ack.ClipB64
	}
	if outcome.Ack.ClipPath != "" {
		reply["clip_path"] = outcome.Ack.ClipPath
	}
	for k, v := range outcome.Extra {
		reply[k] = v
	}

	if item.conn != nil {
		writeBase := item.sessionCtx
		if writeBase == nil {
			writeBase = context.Background()
		}
		writeCtx, cancel := context.WithTimeout(writeBase, r.cfg.WriteTimeout)
		_ = r.writeConnJSON(writeCtx, item.conn, reply)
		cancel()
	}
}

func (r *HostRuntime) cancelAction(ctx context.Context, actionID, reason string) {
	r.mu.Lock()
	entry, ok := r.activeActions[actionID]
	conn, baseCtx := r.hostConn, r.sessionCtx
	shouldAck := false
	if ok {
		entry.cancel()
		if !entry.acked {
			entry.acked = true
			shouldAck = true
		}
		delete(r.activeActions, actionID)
	}
	r.mu.Unlock()

	if shouldAck && conn != nil {
		if baseCtx == nil {
			baseCtx = ctx
		}
		r.writeCancelAck(baseCtx, conn, actionID, reason)
	}
}

func (r *HostRuntime) cancelAllLocked() {
	for id, entry := range r.activeActions {
		entry.cancel()
		entry.acked = true
		delete(r.activeActions, id)
	}
	for i := range r.actionQueue {
		if r.actionQueue[i].entry != nil {
			r.actionQueue[i].entry.cancel()
			r.actionQueue[i].entry.acked = true
		}
		r.actionQueue[i] = queuedAction{}
	}
	r.actionQueue = nil
}

// CancelAllAndNotify cancels all active and queued actions and sends one
// failed action_result per unacknowledged action.
func (r *HostRuntime) CancelAllAndNotify(ctx context.Context, reason string) {
	r.mu.Lock()
	conn, baseCtx := r.hostConn, r.sessionCtx
	toAck := make([]string, 0, len(r.activeActions))
	for id, entry := range r.activeActions {
		entry.cancel()
		if !entry.acked {
			entry.acked = true
			toAck = append(toAck, id)
		}
		delete(r.activeActions, id)
	}
	r.mu.Unlock()

	if conn == nil {
		return
	}
	if baseCtx == nil {
		baseCtx = ctx
	}
	for _, id := range toAck {
		r.writeCancelAck(baseCtx, conn, id, reason)
	}
}

func (r *HostRuntime) writeCancelAck(baseCtx context.Context, conn *websocket.Conn, actionID, reason string) {
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	writeCtx, cancel := context.WithTimeout(baseCtx, r.cfg.WriteTimeout)
	_ = r.writeConnJSON(writeCtx, conn, map[string]any{
		"type":      "action_result",
		"action_id": actionID,
		"ok":        false,
		"error":     reason,
	})
	cancel()
}

func (r *HostRuntime) logError(format string, args ...any) {
	if r.cfg.LogError != nil {
		r.cfg.LogError(format, args...)
	}
}
