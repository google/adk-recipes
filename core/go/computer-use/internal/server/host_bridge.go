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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/google/adk-recipes/core/go/computer-use/internal/actions"
	"github.com/google/adk-recipes/core/go/computer-use/internal/live"
	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/core/go/computer-use/internal/vision"
)

const (
	defaultCropPHashTimeout  = 400 * time.Millisecond
	defaultLocateTextTimeout = 250 * time.Millisecond
	defaultSendActionTimeout = 10 * time.Second
)

type locateTextResp struct {
	x          int
	y          int
	ok         bool
	candidates []live.TextCandidate
}

type hostBinding struct {
	hostID string
	epoch  uint64
}

type hostBindingKey struct{}

func withHostBinding(ctx context.Context, hc *hostConn) context.Context {
	if ctx == nil || hc == nil || (hc.epoch == 0 && hc.hostID == "") {
		return ctx
	}
	return context.WithValue(ctx, hostBindingKey{}, hostBinding{
		hostID: hc.hostID,
		epoch:  hc.epoch,
	})
}

func (h *Hub) isStaleHost(hc *hostConn) bool {
	if hc == nil || (hc.epoch == 0 && hc.hostID == "") {
		return false
	}
	h.mu.RLock()
	curHost := h.host
	curEpoch := h.hostEpoch
	h.mu.RUnlock()
	if hc.epoch > 0 {
		return curHost == nil || curHost != hc || curHost.hostID != hc.hostID || curEpoch != hc.epoch
	}
	return curHost != nil && curHost.hostID != "" && curHost.hostID != hc.hostID
}

func hostBindingFromContext(ctx context.Context) (hostBinding, bool) {
	if ctx == nil {
		return hostBinding{}, false
	}
	b, ok := ctx.Value(hostBindingKey{}).(hostBinding)
	return b, ok
}

func hostMatchesContext(ctx context.Context, hc *hostConn) bool {
	if hc == nil {
		return false
	}
	b, ok := hostBindingFromContext(ctx)
	if !ok {
		return true
	}
	return hc.hostID == b.hostID && hc.epoch == b.epoch
}

// IsConnected reports whether a paired host control socket is currently connected.
func (h *Hub) IsConnected() bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.host != nil
}

// SendPreMove dispatches a non-committing cursor move to the paired host.
func (h *Hub) SendPreMove(ctx context.Context, x, y int, speed protocol.ActionSpeed) error {
	id := fmt.Sprintf("premove-%d-%s", h.reqSeq.Add(1), randomHex(4))
	cmd := protocol.ActionCommand{
		ID:         id,
		Kind:       protocol.ActionMove,
		Args:       map[string]any{"x": x, "y": y, "pre_move": true},
		Speed:      speed,
		DeadlineMs: h.clock().Add(2 * time.Second).UnixMilli(),
	}
	ack, err := h.SendAction(ctx, cmd)
	if err != nil {
		return err
	}
	if !ack.OK {
		return errors.New(ack.Error)
	}
	return nil
}

func sendActionWaitDuration(cmd protocol.ActionCommand, now time.Time) time.Duration {
	waitDur := defaultSendActionTimeout
	maxWait := 30 * time.Second
	if cmd.Kind == protocol.ActionRunShell {
		maxWait = (protocol.MaxRunShellTimeoutS + protocol.RunShellAckGraceS + 1) * time.Second
		timeoutS := 30
		if cmd.Args != nil {
			switch v := cmd.Args["timeout_s"].(type) {
			case int:
				timeoutS = v
			case int64:
				timeoutS = int(v)
			case float64:
				if !math.IsNaN(v) && !math.IsInf(v, 0) {
					timeoutS = int(math.Round(v))
				}
			case json.Number:
				if f, err := v.Float64(); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
					timeoutS = int(math.Round(f))
				}
			}
		}
		if timeoutS < 1 {
			timeoutS = 1
		} else if timeoutS > protocol.MaxRunShellTimeoutS {
			timeoutS = protocol.MaxRunShellTimeoutS
		}
		shellWait := time.Duration(timeoutS+protocol.RunShellAckGraceS) * time.Second
		if shellWait > waitDur {
			waitDur = shellWait
		}
		if waitDur > maxWait {
			waitDur = maxWait
		}
	}
	if cmd.Kind == protocol.ActionViewFile {
		maxWait = 45 * time.Second
		if waitDur < 40*time.Second {
			waitDur = 40 * time.Second
		}
	}
	if cmd.DeadlineMs > 0 {
		rem := time.UnixMilli(cmd.DeadlineMs).Sub(now)
		if rem <= 0 {
			waitDur = 100 * time.Millisecond
		} else {
			waitDur = rem + 250*time.Millisecond
			if waitDur > maxWait {
				waitDur = maxWait
			}
		}
	}
	return waitDur
}

// SendAction dispatches cmd to the paired host and waits for action_ack/action_result.
func (h *Hub) SendAction(ctx context.Context, cmd protocol.ActionCommand) (actions.ActionAck, error) {
	h.mu.Lock()
	if h.hostSafetyState == "yielded" || h.hostSafetyState == "stopped" {
		st := h.hostSafetyState
		h.mu.Unlock()
		return actions.ActionAck{OK: false, Error: "yielded to user input: host safety state is " + st}, nil
	}
	hc := h.host
	if hc == nil {
		h.mu.Unlock()
		return actions.ActionAck{}, errors.New("no paired host connected")
	}
	if !hostMatchesContext(ctx, hc) {
		h.mu.Unlock()
		return actions.ActionAck{}, errors.New("host replaced")
	}
	ch := make(chan actions.ActionAck, 1)
	h.actionWaiters[cmd.ID] = ch
	h.mu.Unlock()

	defer func() {
		h.mu.Lock()
		delete(h.actionWaiters, cmd.ID)
		h.mu.Unlock()
	}()

	nowMs := h.clock().UnixMilli()
	actionEnv := map[string]any{
		"type": "action",
	}
	if cmd.DeadlineMs > 0 {
		ttlMs := cmd.DeadlineMs - nowMs
		if ttlMs < 0 {
			ttlMs = 0
		}
		if cmd.TTLMs <= 0 {
			cmd.TTLMs = ttlMs
		}
		actionEnv["ttl_ms"] = cmd.TTLMs
	} else if cmd.TTLMs > 0 {
		actionEnv["ttl_ms"] = cmd.TTLMs
	}
	actionEnv["command"] = cmd

	if err := hc.sendJSON(ctx, actionEnv); err != nil {
		return actions.ActionAck{}, err
	}

	waitDur := sendActionWaitDuration(cmd, h.clock())
	timer := time.NewTimer(waitDur)
	defer timer.Stop()

	select {
	case ack := <-ch:
		return ack, nil
	case <-timer.C:
		// Cancel the timed-out action on the host so delayed keystrokes/clicks cannot fire late.
		cancelCtx, cancelDone := context.WithTimeout(context.Background(), 500*time.Millisecond)
		_ = hc.sendJSON(cancelCtx, map[string]any{"type": "cancel_action", "action_id": cmd.ID})
		cancelDone()
		return actions.ActionAck{}, context.DeadlineExceeded
	case <-ctx.Done():
		cancelCtx, cancelDone := context.WithTimeout(context.Background(), 500*time.Millisecond)
		_ = hc.sendJSON(cancelCtx, map[string]any{"type": "cancel_action", "action_id": cmd.ID})
		cancelDone()
		return actions.ActionAck{}, ctx.Err()
	}
}

// CancelAction instructs the paired host to cancel one action (or all when actionID is empty).
func (h *Hub) CancelAction(ctx context.Context, actionID string) error {
	h.mu.RLock()
	hc := h.host
	h.mu.RUnlock()
	if hc == nil || !hostMatchesContext(ctx, hc) {
		return nil
	}
	if actionID == "" {
		return hc.sendJSON(ctx, map[string]any{"type": "cancel_actions"})
	}
	return hc.sendJSON(ctx, map[string]any{"type": "cancel_action", "action_id": actionID})
}

// CaptureFreshCropDHash asks the paired host for a fresh crop dHash, falling
// back to computing vision.CropDHash from the freshest FrameMailbox frame.
func (h *Hub) CaptureFreshCropDHash(ctx context.Context, x, y int) (string, error) {
	h.mu.Lock()
	hc := h.host
	if hc == nil || !hostMatchesContext(ctx, hc) {
		h.mu.Unlock()
		if hc != nil {
			return "", errors.New("host replaced")
		}
		return h.localCropDHash(x, y)
	}
	reqID := fmt.Sprintf("crop-%d", h.reqSeq.Add(1))
	ch := make(chan string, 1)
	h.cropHashWaiters[reqID] = ch
	h.mu.Unlock()

	defer func() {
		h.mu.Lock()
		delete(h.cropHashWaiters, reqID)
		h.mu.Unlock()
	}()

	_ = hc.sendJSON(ctx, map[string]any{
		"type":       "capture_crop_phash",
		"request_id": reqID,
		"x":          x,
		"y":          y,
	})

	timer := time.NewTimer(defaultCropPHashTimeout)
	defer timer.Stop()
	select {
	case hash := <-ch:
		if strings.TrimSpace(hash) != "" {
			return strings.TrimSpace(hash), nil
		}
	case <-timer.C:
	case <-ctx.Done():
		return "", ctx.Err()
	}
	return h.localCropDHash(x, y)
}

// SupportsCommitCropVerify reports whether the currently paired host enforces
// cmd.VerifyCropPHash atomically during SendAction.
func (h *Hub) SupportsCommitCropVerify() bool {
	h.mu.RLock()
	hc := h.host
	h.mu.RUnlock()
	if hc == nil || hc.capabilities == nil {
		return false
	}
	return hc.capabilities["verify_crop_phash"] || hc.capabilities["capture_crop_phash"]
}

// SupportsDragPoints reports whether the currently paired host executes
// multi-waypoint (>2) ActionDrag paths natively.
func (h *Hub) SupportsDragPoints() bool {
	h.mu.RLock()
	hc := h.host
	h.mu.RUnlock()
	if hc == nil || hc.capabilities == nil {
		return false
	}
	return hc.capabilities["drag_points"]
}

func (h *Hub) localCropDHash(x, y int) (string, error) {
	f := h.mailbox.Latest()
	if f == nil || len(f.JPEG) == 0 {
		return "", nil
	}
	if f.Decoded != nil {
		return f.Decoded.CropDHash(x, y, 128)
	}
	return vision.CropDHash(f.JPEG, x, y, 128)
}

// RequestFrame asks the paired host to capture and send a fresh frame immediately.
func (h *Hub) RequestFrame(ctx context.Context) error {
	h.mu.RLock()
	hc := h.host
	h.mu.RUnlock()
	if hc == nil || !hostMatchesContext(ctx, hc) {
		return nil
	}
	// The loop needs the controls that go with the frame. Hosts that send both anyway ignore this.
	if err := hc.sendJSON(ctx, map[string]any{"type": "request_controls"}); err != nil {
		return err
	}
	return hc.sendJSON(ctx, map[string]any{"type": "request_frame"})
}

// LocateText asks the paired host for instant local OCR text snapping (for
// example macOS Apple Vision VNRecognizeTextRequest) on the 0..1000 grid.
func (h *Hub) LocateText(ctx context.Context, query string) (int, int, bool) {
	x, y, ok, _ := h.LocateTextCandidates(ctx, query)
	return x, y, ok
}

// LocateTextCandidates asks the paired host for instant local OCR text snapping
// and returns either a single unambiguous hit or top-K candidates for Decisions
// API disambiguation.
func (h *Hub) LocateTextCandidates(ctx context.Context, query string) (int, int, bool, []live.TextCandidate) {
	query = strings.TrimSpace(query)
	if query == "" {
		return 0, 0, false, nil
	}
	h.mu.Lock()
	hc := h.host
	if hc == nil || !hostMatchesContext(ctx, hc) || (hc.capabilities != nil && !hc.capabilities["locate_text"]) {
		h.mu.Unlock()
		return 0, 0, false, nil
	}
	reqID := fmt.Sprintf("loc-%d", h.reqSeq.Add(1))
	ch := make(chan locateTextResp, 1)
	h.locateTextWaiters[reqID] = ch
	h.mu.Unlock()

	defer func() {
		h.mu.Lock()
		delete(h.locateTextWaiters, reqID)
		h.mu.Unlock()
	}()

	if err := hc.sendJSON(ctx, map[string]any{
		"type":       "locate_text",
		"request_id": reqID,
		"query":      query,
	}); err != nil {
		return 0, 0, false, nil
	}

	timer := time.NewTimer(defaultLocateTextTimeout)
	defer timer.Stop()
	select {
	case resp := <-ch:
		if resp.ok {
			return resp.x, resp.y, true, nil
		}
		return 0, 0, false, resp.candidates
	case <-timer.C:
		return 0, 0, false, nil
	case <-ctx.Done():
		return 0, 0, false, nil
	}
}

func (h *Hub) deliverLocateText(reqID string, resp locateTextResp) {
	h.mu.Lock()
	ch := h.locateTextWaiters[reqID]
	delete(h.locateTextWaiters, reqID)
	h.mu.Unlock()
	if ch != nil {
		select {
		case ch <- resp:
		default:
		}
	}
}

func (h *Hub) deliverActionAck(actionID string, ack actions.ActionAck) {
	h.mu.Lock()
	ch := h.actionWaiters[actionID]
	delete(h.actionWaiters, actionID)
	h.mu.Unlock()
	if ch != nil {
		select {
		case ch <- ack:
		default:
		}
	}
}

func (h *Hub) deliverCropPHash(reqID, hash string) {
	h.mu.Lock()
	ch := h.cropHashWaiters[reqID]
	delete(h.cropHashWaiters, reqID)
	h.mu.Unlock()
	if ch != nil {
		select {
		case ch <- hash:
		default:
		}
	}
}

func (h *Hub) failPendingHostWaitersLocked(reason string) {
	for id, ch := range h.actionWaiters {
		select {
		case ch <- actions.ActionAck{OK: false, Error: reason}:
		default:
		}
		delete(h.actionWaiters, id)
	}
	for id, ch := range h.cropHashWaiters {
		select {
		case ch <- "":
		default:
		}
		delete(h.cropHashWaiters, id)
	}
	for id, ch := range h.locateTextWaiters {
		select {
		case ch <- locateTextResp{ok: false}:
		default:
		}
		delete(h.locateTextWaiters, id)
	}
}

func (h *Hub) sendHostJSON(v any) {
	h.mu.RLock()
	hc := h.host
	h.mu.RUnlock()
	if hc == nil {
		return
	}
	_ = hc.sendJSON(context.Background(), v)
}

func (h *Hub) sendHostAudioOut(pcm []byte) {
	h.mu.RLock()
	hc := h.host
	h.mu.RUnlock()
	if hc == nil || len(pcm) == 0 {
		return
	}
	pkt := make([]byte, 1+len(pcm))
	pkt[0] = protocol.FrameAudioPCM
	copy(pkt[1:], pcm)
	_ = hc.sendBinary(context.Background(), pkt)
}
