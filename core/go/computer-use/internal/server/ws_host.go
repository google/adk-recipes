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
	"log"
	"math"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/coder/websocket"

	"github.com/google/adk-recipes/core/go/computer-use/internal/actions"
	"github.com/google/adk-recipes/core/go/computer-use/internal/desktop"
	"github.com/google/adk-recipes/core/go/computer-use/internal/host/cdp"
	"github.com/google/adk-recipes/core/go/computer-use/internal/live"
	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/core/go/computer-use/internal/routing"
	"github.com/google/adk-recipes/core/go/computer-use/internal/safety"
)

const (
	maxAXControlsSnapshot    = 96
	maxAXSummaryBytes        = 720
	defaultHostHeartbeat     = time.Second
	maxHostWSReadBytes       = 512 * 1024
	maxHostAuthedWSReadBytes = 24 * 1024 * 1024
	hostWriteTimeout         = 5 * time.Second
	hostNormalQueueCap       = 128
	decisionsWarmupCooldown  = 30 * time.Second
)

type hostWriteMsg struct {
	class   hostWriteClass
	msgType websocket.MessageType
	data    []byte
}

type hostWriteClass int

const (
	hostWriteNormal hostWriteClass = iota
	hostWriteHigh
	hostWriteState
	hostWriteOverlay
)

type hostConn struct {
	hostID           string
	epoch            uint64
	name             string
	platform         string
	capabilities     map[string]bool
	supportsRunShell bool
	sandboxPassword  string
	maxSteps         int
	cdpEndpoint      string
	cdpInspector     *cdp.AttachedInspector
	episodeID        string
	installedApps    []string // in-memory only, denylist-filtered app display names for STT biasing
	conn             *websocket.Conn
	connCtx          context.Context
	mu               sync.Mutex

	// Bounded async priority writer (started after synchronous auth_ok).
	writeMu       sync.Mutex
	writerStarted bool
	writerClosed  bool
	writeWake     chan struct{}
	writeDone     chan struct{}
	highQueue     []hostWriteMsg
	normalQueue   []hostWriteMsg
}

func (hc *hostConn) setCDPEndpointLocked(endpoint string) {
	if hc == nil {
		return
	}
	trimmed := strings.TrimSpace(endpoint)
	if trimmed == hc.cdpEndpoint && (trimmed == "" || hc.cdpInspector != nil) {
		return
	}
	if hc.cdpInspector != nil {
		_ = hc.cdpInspector.Close()
		hc.cdpInspector = nil
	}
	hc.cdpEndpoint = ""
	if trimmed == "" {
		return
	}
	if ins, err := cdp.NewAttachedInspector(trimmed); err == nil {
		hc.cdpEndpoint = trimmed
		hc.cdpInspector = ins
	}
}

func isOSWorldBridgeHostLocked(hc *hostConn) bool {
	return hc != nil && hc.capabilities != nil && hc.capabilities["osworld_bridge"]
}

func (h *Hub) isOSWorldBridgeHost(hc *hostConn) bool {
	if h == nil || hc == nil {
		return false
	}
	h.mu.RLock()
	caps := hc.capabilities
	h.mu.RUnlock()
	return caps != nil && caps["osworld_bridge"]
}

func (h *Hub) hostTurnContext(hc *hostConn) (isOSWorld bool, sandboxPassword string, maxSteps int) {
	if h == nil {
		return false, "", 0
	}
	h.mu.RLock()
	target := hc
	if target == nil {
		target = h.host
	}
	if target != nil {
		isOSWorld = isOSWorldBridgeHostLocked(target)
		if isOSWorld {
			sandboxPassword = target.sandboxPassword
		}
		maxSteps = target.maxSteps
	}
	h.mu.RUnlock()
	return isOSWorld, sandboxPassword, maxSteps
}

func (h *Hub) hostSupportsRunShell(hc *hostConn) bool {
	if h == nil {
		return false
	}
	h.mu.RLock()
	target := hc
	if target == nil {
		target = h.host
	}
	ok := target != nil && (target.supportsRunShell || (target.capabilities != nil && target.capabilities["run_shell"]))
	h.mu.RUnlock()
	return ok
}

func (h *Hub) hostBrowserInspectorAndEpisode(hc *hostConn) (live.BrowserInspector, string) {
	if h == nil {
		return nil, ""
	}
	h.mu.RLock()
	target := hc
	if target == nil {
		target = h.host
	}
	var (
		ins       live.BrowserInspector
		episodeID string
		isOSWorld bool
		hasExpl   bool
	)
	if target != nil {
		if target.cdpInspector != nil {
			ins = target.cdpInspector
		}
		episodeID = target.episodeID
		isOSWorld = isOSWorldBridgeHostLocked(target)
		hasExpl = target.cdpEndpoint != ""
	}
	h.mu.RUnlock()
	// For real desktop users (non-OSWorld) without an explicit cdp_endpoint,
	// only attach if ADK_COMPUTER_USE_CDP_URL is explicitly opted in.
	if ins == nil && !isOSWorld && !hasExpl && target != nil {
		if ep := cdp.DiscoverLocalEndpoint(context.Background()); ep != "" {
			h.mu.Lock()
			if (hc != nil || h.host == target) && target.cdpInspector == nil && target.cdpEndpoint == "" {
				target.setCDPEndpointLocked(ep)
			}
			if target.cdpInspector != nil {
				ins = target.cdpInspector
			}
			h.mu.Unlock()
		}
	}
	return ins, episodeID
}

func (h *Hub) sendTurnEnd(res live.TurnResult) {
	reason := "completed"
	switch {
	case res.AskUser:
		reason = "ask_user"
	case res.Infeasible:
		reason = "infeasible"
	case res.StoppedForGate:
		reason = "gate"
	case res.HitStepLimit:
		reason = "step_limit"
	case !res.CompletedNormally:
		reason = "stopped"
	}
	h.sendHostJSON(map[string]any{
		"type":               "turn_end",
		"reason":             reason,
		"exit_path":          res.ExitPath,
		"ask_user":           res.AskUser,
		"infeasible":         res.Infeasible,
		"completed_normally": res.CompletedNormally,
		"hit_step_limit":     res.HitStepLimit,
		"stopped_for_gate":   res.StoppedForGate,
		"text":               res.Text,
	})
}

func (h *Hub) syncHostSafetyLocked() {
	if isOSWorldBridgeHostLocked(h.host) {
		h.sessionHadOSWorldHost.Store(true)
	}
	if h.safety != nil {
		h.safety.SetAllowSudo(isOSWorldBridgeHostLocked(h.host))
	}
}

func classifyHostMessage(v any) hostWriteClass {
	m, ok := v.(map[string]any)
	if !ok {
		return hostWriteNormal
	}
	t, _ := m["type"].(string)
	switch t {
	case "action", "cancel_action", "cancel_actions", "audio_flush",
		"safety", "safety_resolved", "safety_state",
		"confirm", "confirm_result", "review_cancel_result", "review_skip_result":
		return hostWriteHigh
	case "state":
		return hostWriteState
	case "overlay":
		return hostWriteOverlay
	default:
		return hostWriteNormal
	}
}

func (h *hostConn) startWriter() {
	if h == nil || h.conn == nil {
		return
	}
	h.writeMu.Lock()
	if h.writerStarted || h.writerClosed {
		h.writeMu.Unlock()
		return
	}
	h.writerStarted = true
	h.writeWake = make(chan struct{}, 1)
	h.writeDone = make(chan struct{})
	h.writeMu.Unlock()
	go h.writeLoop()
}

func (h *hostConn) closeWriter() {
	if h == nil {
		return
	}
	h.writeMu.Lock()
	h.writerClosed = true
	wake := h.writeWake
	h.writeMu.Unlock()
	if wake != nil {
		select {
		case wake <- struct{}{}:
		default:
		}
	}
}

func (h *hostConn) popNextWrite() (hostWriteMsg, bool, bool) {
	h.writeMu.Lock()
	defer h.writeMu.Unlock()
	if len(h.highQueue) > 0 {
		msg := h.highQueue[0]
		h.highQueue[0] = hostWriteMsg{}
		h.highQueue = h.highQueue[1:]
		return msg, true, false
	}
	if len(h.normalQueue) > 0 {
		msg := h.normalQueue[0]
		h.normalQueue[0] = hostWriteMsg{}
		h.normalQueue = h.normalQueue[1:]
		return msg, true, false
	}
	return hostWriteMsg{}, false, h.writerClosed
}

func (h *hostConn) writeLoop() {
	defer close(h.writeDone)
	baseCtx := h.connCtx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	for {
		msg, ok, closed := h.popNextWrite()
		if !ok {
			if closed {
				return
			}
			select {
			case <-h.writeWake:
				continue
			case <-baseCtx.Done():
				h.writeMu.Lock()
				h.writerClosed = true
				h.writeMu.Unlock()
				return
			}
		}
		h.mu.Lock()
		wctx, cancel := context.WithTimeout(baseCtx, hostWriteTimeout)
		err := h.conn.Write(wctx, msg.msgType, msg.data)
		cancel()
		h.mu.Unlock()
		if err != nil {
			h.writeMu.Lock()
			h.writerClosed = true
			h.writeMu.Unlock()
			_ = h.conn.Close(websocket.StatusPolicyViolation, "host write failed")
			return
		}
	}
}

func (h *hostConn) enqueueWrite(
	class hostWriteClass,
	msgType websocket.MessageType,
	data []byte,
) (queued bool, err error) {
	h.writeMu.Lock()
	if !h.writerStarted {
		h.writeMu.Unlock()
		return false, nil
	}
	if h.writerClosed {
		h.writeMu.Unlock()
		return true, errors.New("host connection closed")
	}
	msg := hostWriteMsg{class: class, msgType: msgType, data: data}
	switch class {
	case hostWriteHigh:
		// Never drop action, cancel, audio_flush, safety, or confirmation frames.
		h.highQueue = append(h.highQueue, msg)
	case hostWriteState, hostWriteOverlay:
		// Coalesce latest state/overlay in-place while preserving FIFO relative
		// to surrounding normal frames (e.g. transcript -> state -> session_timer).
		replaced := false
		for i := range h.normalQueue {
			if h.normalQueue[i].class == class {
				h.normalQueue[i] = msg
				replaced = true
				break
			}
		}
		if !replaced {
			if len(h.normalQueue) >= hostNormalQueueCap {
				h.normalQueue[0] = hostWriteMsg{}
				h.normalQueue = h.normalQueue[1:]
			}
			h.normalQueue = append(h.normalQueue, msg)
		}
	default:
		if len(h.normalQueue) >= hostNormalQueueCap {
			h.normalQueue[0] = hostWriteMsg{}
			h.normalQueue = h.normalQueue[1:]
		}
		h.normalQueue = append(h.normalQueue, msg)
	}
	wake := h.writeWake
	h.writeMu.Unlock()
	if wake != nil {
		select {
		case wake <- struct{}{}:
		default:
		}
	}
	return true, nil
}

func (h *hostConn) writeSync(ctx context.Context, msgType websocket.MessageType, data []byte) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	baseCtx := h.connCtx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	wctx, cancel := context.WithTimeout(baseCtx, hostWriteTimeout)
	defer cancel()
	return h.conn.Write(wctx, msgType, data)
}

func (h *hostConn) sendJSON(ctx context.Context, v any) error {
	if h == nil || h.conn == nil {
		return errors.New("host connection unavailable")
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if queued, qerr := h.enqueueWrite(classifyHostMessage(v), websocket.MessageText, raw); queued {
		return qerr
	}
	return h.writeSync(ctx, websocket.MessageText, raw)
}

func (h *hostConn) sendBinary(ctx context.Context, b []byte) error {
	if h == nil || h.conn == nil {
		return errors.New("host connection unavailable")
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	cp := make([]byte, len(b))
	copy(cp, b)
	if queued, qerr := h.enqueueWrite(hostWriteNormal, websocket.MessageBinary, cp); queued {
		return qerr
	}
	return h.writeSync(ctx, websocket.MessageBinary, cp)
}

type axControlEntry = desktop.Control

func (h *Hub) handleHostWS(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		OriginPatterns: []string{"127.0.0.1:*", "localhost:*", "[::1]:*"},
	})
	if err != nil {
		return
	}
	conn.SetReadLimit(maxHostWSReadBytes)

	paired, helloMeta, err := h.authenticateHostWS(r.Context(), conn, r.Header.Get("X-ADK-CU-Host-Id"))
	if err != nil {
		closeAuthFailed(r.Context(), conn, err.Error())
		return
	}
	conn.SetReadLimit(maxHostAuthedWSReadBytes)

	hc := &hostConn{
		hostID:           paired.HostID,
		name:             paired.Name,
		platform:         paired.Platform,
		capabilities:     helloMeta.capabilities,
		supportsRunShell: helloMeta.capabilities != nil && helloMeta.capabilities["run_shell"],
		maxSteps:         helloMeta.maxSteps,
		episodeID:        helloMeta.episodeID,
		conn:             conn,
		connCtx:          r.Context(),
	}
	if helloMeta.cdpEndpoint != "" {
		hc.setCDPEndpointLocked(helloMeta.cdpEndpoint)
	}
	if isOSWorldBridgeHostLocked(hc) {
		hc.sandboxPassword = helloMeta.sandboxPassword
	}

	st := h.currentSettings()
	authOKRaw, err := json.Marshal(map[string]any{
		"type":           "auth_ok",
		"host_id":        paired.HostID,
		"session_id":     "adkcu-host-" + paired.HostID,
		"server_time_ms": h.clock().UnixMilli(),
		"settings":       st,
	})
	if err != nil {
		_ = conn.Close(websocket.StatusInternalError, "")
		return
	}

	// Publish h.host and start the async writer while holding hc.mu so auth_ok
	// is guaranteed to be the first frame on the wire and h.host is already
	// registered when the client receives auth_ok.
	hc.mu.Lock()
	hc.startWriter()

	// Replace any stale host connection cleanly.
	h.mu.Lock()
	old := h.host
	h.hostEpoch++
	hc.epoch = h.hostEpoch
	h.host = hc
	h.syncHostSafetyLocked()
	h.hostSafetyState = "active"
	hostReplaced := old != nil && old != hc
	differentHost := (hostReplaced && old.hostID != hc.hostID) ||
		(h.lastHostID != "" && h.lastHostID != hc.hostID)
	h.lastHostID = hc.hostID
	var staleFrames *websocket.Conn
	if hostReplaced {
		h.desktop.Reset()
		h.failPendingHostWaitersLocked("host replaced")
		h.resetPreRouteFrameState()
		h.setAXControlsUpdatedAt(time.Time{})
	}
	if (hostReplaced || differentHost) && h.framesConn != nil && h.framesHostID != "" && h.framesHostID != hc.hostID {
		staleFrames = h.framesConn
		h.framesConn = nil
		h.framesHostID = ""
	}
	activeSess := h.session
	h.mu.Unlock()
	if hostReplaced || differentHost {
		if differentHost {
			h.StopSession("host_changed")
			activeSess = nil
		}
		h.sttShadowGen.Add(1)
		h.resetDirectVoiceVAD()
		h.resetDirectAudioVAD()
		h.clearPreConnectAudio()
		h.interrupt("host_replaced", scopeDropConfirms)
		h.resetSpeculativePartial(true)
		h.resetCanvasStageWatcher()
		h.frameMetaSyncMu.Lock()
		if h.mailbox != nil {
			h.mailbox.Clear()
		}
		h.frameMetaSyncMu.Unlock()
		if differentHost {
			h.mu.Lock()
			if h.session == nil {
				h.mode = "idle"
			}
			h.mu.Unlock()
			if h.planner != nil {
				h.planner.ResetHistory()
			}
			h.resetSessionContext()
			// Privacy flags describe the previous host's screen and only macOS re-emits them.
			// Clear them only after cancelling prior turns, clearing the mailbox, and resetting
			// SessionContext so Host A's locked-screen frame is never readable with privacy off.
			h.setRecorderWorkspacePrivacy(false)
			h.setRecorderUserIdlePrivacy(false, false)
			h.sessionCtx.ClearHostPrivacy()
		}
	}

	authCtx, authCancel := context.WithTimeout(r.Context(), hostWriteTimeout)
	authErr := conn.Write(authCtx, websocket.MessageText, authOKRaw)
	authCancel()
	hc.mu.Unlock()
	if hostReplaced {
		old.closeWriter()
		go func(c *websocket.Conn) {
			_ = c.Close(websocket.StatusGoingAway, "replaced by newer host connection")
		}(old.conn)
	}
	if staleFrames != nil {
		go func(c *websocket.Conn) {
			_ = c.Close(websocket.StatusGoingAway, "replaced by newer host connection")
		}(staleFrames)
	}
	if authErr != nil {
		hc.closeWriter()
		h.mu.Lock()
		if h.host == hc {
			h.host = nil
		}
		h.mu.Unlock()
		_ = conn.Close(websocket.StatusNormalClosure, "")
		return
	}

	_ = hc.sendJSON(r.Context(), map[string]any{
		"type":    "overlay",
		"payload": map[string]any{"type": "snapshot", "snapshot": h.overlays.Snapshot()},
	})
	if activeSess != nil {
		_ = hc.sendJSON(r.Context(), map[string]any{
			"type":   "session_state",
			"active": true,
		})
		_ = hc.sendJSON(r.Context(), map[string]any{
			"type":  "mic_state",
			"muted": activeSess.IsMuted(),
		})
	} else if h.isDirectVoiceListening() {
		_ = hc.sendJSON(r.Context(), map[string]any{
			"type":   "session_state",
			"active": true,
		})
		_ = hc.sendJSON(r.Context(), map[string]any{
			"type":  "mic_state",
			"muted": false,
		})
	} else if differentHost {
		_ = hc.sendJSON(r.Context(), map[string]any{
			"type":  "mic_state",
			"muted": true,
		})
	}
	h.broadcastState()
	log.Printf("[adk-computer-use] host connected (id=%s platform=%s)", hc.hostID, hc.platform)
	if hc.platform == "chrome-cdp" && h.sessionCtx != nil &&
		strings.TrimSpace(h.sessionCtx.Snapshot().ActiveApp) == "" {
		h.sessionCtx.UpdateWorkspace("Google Chrome", "com.google.Chrome", "", false)
	}
	h.prewarmPlannerLanes()

	// Heartbeat loop keeps paired macOS 2-second watchdog satisfied.
	hbCtx, hbCancel := context.WithCancel(r.Context())
	defer hbCancel()
	go func() {
		ticker := time.NewTicker(defaultHostHeartbeat)
		defer ticker.Stop()
		for {
			select {
			case <-hbCtx.Done():
				return
			case <-ticker.C:
				if err := hc.sendJSON(hbCtx, map[string]any{
					"type":  "heartbeat",
					"ts_ms": h.clock().UnixMilli(),
				}); err != nil {
					return
				}
			}
		}
	}()

	defer func() {
		var wasCurrent bool
		h.mu.Lock()
		hc.setCDPEndpointLocked("")
		if h.host == hc {
			wasCurrent = true
			h.host = nil
			h.hostEpoch++
			h.syncHostSafetyLocked()
			h.hostSafetyState = "active"
			h.desktop.Reset()
			h.failPendingHostWaitersLocked("host disconnected")
			h.resetPreRouteFrameState()
			h.setAXControlsUpdatedAt(time.Time{})
		}
		h.mu.Unlock()
		if wasCurrent {
			h.clearSoftYieldHold()
			h.sttShadowGen.Add(1)
			h.resetDirectVoiceVAD()
			h.resetDirectAudioVAD()
			h.clearPreConnectAudio()
			h.interrupt("host_disconnected", scopeDropConfirms)
			h.CancelBackgroundWatcher("host_disconnected")
		}
		h.resetSpeculativePartial(true)
		hc.closeWriter()
		h.broadcastState()
		_ = conn.Close(websocket.StatusNormalClosure, "")
	}()

	for {
		msgType, data, err := conn.Read(r.Context())
		if err != nil {
			return
		}
		h.mu.RLock()
		isCurrent := h.host == hc
		h.mu.RUnlock()
		if !isCurrent {
			return
		}
		if msgType == websocket.MessageBinary {
			h.handleHostAudioBinary(data)
			continue
		}
		h.handleHostControlJSON(r.Context(), hc, data)
	}
}

const audioUplinkQueueCap = 32

type audioUplinkItem struct {
	sess      *live.Session
	pcm       []byte
	flushDone chan struct{}
}

func (h *Hub) enqueueAudioUplink(sess *live.Session, pcm []byte) {
	if sess == nil || len(pcm) == 0 || h.audioUplinkCh == nil {
		return
	}
	chunk := make([]byte, len(pcm))
	copy(chunk, pcm)
	item := audioUplinkItem{sess: sess, pcm: chunk}

	h.audioUplinkMu.Lock()
	if h.audioUplinkClosed {
		h.audioUplinkMu.Unlock()
		return
	}
	select {
	case h.audioUplinkCh <- item:
	default:
		// Drop oldest PCM frame when uplink is saturated so /host control frames never stall.
		// Never drop an in-flight flush barrier; re-queue it and discard the incoming PCM frame.
		select {
		case dropped := <-h.audioUplinkCh:
			if dropped.flushDone != nil {
				select {
				case h.audioUplinkCh <- dropped:
				default:
					close(dropped.flushDone)
				}
			} else {
				select {
				case h.audioUplinkCh <- item:
				default:
				}
			}
		default:
		}
	}
	h.audioUplinkMu.Unlock()
}

// flushAudioUplink enqueues a barrier item on audioUplinkCh and waits up to
// timeout for queued trailing PCM chunks to dispatch in-order before a mute or
// stop transition emits AudioStreamEnd.
func (h *Hub) flushAudioUplink(sess *live.Session, timeout time.Duration) {
	if h == nil || sess == nil || h.audioUplinkCh == nil {
		return
	}
	if timeout <= 0 {
		timeout = 150 * time.Millisecond
	}
	h.audioUplinkMu.Lock()
	closed := h.audioUplinkClosed
	h.audioUplinkMu.Unlock()
	if closed {
		return
	}
	var ctxDone <-chan struct{}
	if h.hubCtx != nil {
		if h.hubCtx.Err() != nil {
			return
		}
		ctxDone = h.hubCtx.Done()
	}
	done := make(chan struct{})
	item := audioUplinkItem{sess: sess, flushDone: done}
	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case h.audioUplinkCh <- item:
	case <-ctxDone:
		return
	case <-timer.C:
		return
	}
	select {
	case <-done:
	case <-ctxDone:
	case <-timer.C:
	}
}

func (h *Hub) handleHostAudioBinary(data []byte) {
	if len(data) < 2 || data[0] != protocol.FrameAudioPCM {
		return
	}
	pcm := data[1:]
	if len(pcm) > protocol.MaxAudioFrameBytes {
		return
	}
	if rec := h.ensureRecorder(); rec != nil {
		rec.RecordAudioPCM16k(pcm)
	}
	h.appendSTTShadowPCM(pcm)
	h.mu.RLock()
	sess := h.session
	starting := h.sessionStartDone != nil
	if sess == nil && starting && !h.desiredMuted.Load() {
		h.bufferPreConnectAudio(pcm)
		h.mu.RUnlock()
		return
	}
	h.mu.RUnlock()
	if sess != nil {
		if n := h.audioPacketsIn.Add(1); n == 1 || n%1000 == 0 {
			log.Printf("[adk-computer-use] mic audio streaming to Live (packets=%d bytes=%d)", n, len(pcm))
		}
		if !h.desiredMuted.Load() && !h.isDecisionsWarmupCoolingDown() &&
			pcmChunkRMS(pcm) >= directVoiceVADSpeechRMSThreshold {
			h.warmupDecisionsAsync()
		}
		h.enqueueAudioUplink(sess, pcm)
		return
	}
	if h.UseDirectVoiceMode("") {
		h.ingestDirectVoicePCM(pcm)
	}
}

func (h *Hub) isDecisionsWarmupCoolingDown() bool {
	if h == nil || h.decisionsRouter == nil || !h.decisionsRouter.Enabled() {
		return true
	}
	now := h.clock()
	h.decisionsWarmupMu.Lock()
	cooling := !h.lastDecisionsWarmupAt.IsZero() && now.Sub(h.lastDecisionsWarmupAt) < decisionsWarmupCooldown
	h.decisionsWarmupMu.Unlock()
	return cooling
}

func (h *Hub) warmupDecisionsAsync() {
	if h == nil || h.decisionsRouter == nil || !h.decisionsRouter.Enabled() {
		return
	}
	now := h.clock()
	h.decisionsWarmupMu.Lock()
	if !h.lastDecisionsWarmupAt.IsZero() && now.Sub(h.lastDecisionsWarmupAt) < decisionsWarmupCooldown {
		h.decisionsWarmupMu.Unlock()
		return
	}
	h.lastDecisionsWarmupAt = now
	h.decisionsWarmupMu.Unlock()

	router := h.decisionsRouter
	parent := h.hubCtx
	if parent == nil {
		parent = context.Background()
	}
	go func() {
		ctx, cancel := context.WithTimeout(parent, 3*time.Second)
		defer cancel()
		router.Warmup(ctx)
	}()
}

func (h *Hub) handleHostControlJSON(ctx context.Context, hc *hostConn, raw []byte) {
	var env map[string]any
	if err := json.Unmarshal(raw, &env); err != nil {
		return
	}
	msgType, _ := env["type"].(string)

	switch msgType {
	case "hello":
		h.mu.Lock()
		if rawCaps, ok := env["capabilities"].([]any); ok {
			caps := make(map[string]bool, len(rawCaps))
			for _, item := range rawCaps {
				if s, ok := item.(string); ok {
					if trimmed := strings.TrimSpace(s); trimmed != "" {
						caps[trimmed] = true
					}
				}
			}
			hc.capabilities = caps
			hc.supportsRunShell = caps["run_shell"]
			if h.host == hc {
				h.syncHostSafetyLocked()
			}
		}
		if pwd, ok := env["sandbox_password"].(string); ok && isOSWorldBridgeHostLocked(hc) {
			hc.sandboxPassword = strings.TrimSpace(pwd)
		}
		if cdpEP, ok := env["cdp_endpoint"].(string); ok {
			hc.setCDPEndpointLocked(cdpEP)
		}
		if rawApps, ok := env["installed_apps"].([]any); ok {
			const maxInstalledApps = 300
			apps := make([]string, 0, min(len(rawApps), maxInstalledApps))
			seen := make(map[string]struct{}, len(rawApps))
			for _, item := range rawApps {
				s, ok := item.(string)
				if !ok {
					continue
				}
				name := strings.TrimSpace(s)
				if len(name) < 2 || len(name) > 60 {
					continue
				}
				if safety.IsDenylistedApp(name, "") {
					continue
				}
				key := strings.ToLower(name)
				if _, dup := seen[key]; dup {
					continue
				}
				seen[key] = struct{}{}
				apps = append(apps, name)
				if len(apps) >= maxInstalledApps {
					break
				}
			}
			hc.installedApps = apps
		}
		if epID, ok := env["episode_id"].(string); ok {
			hc.episodeID = strings.TrimSpace(epID)
		}
		switch rawMax := env["max_steps"].(type) {
		case float64:
			if int(rawMax) > 0 {
				hc.maxSteps = int(rawMax)
			}
		case int:
			if rawMax > 0 {
				hc.maxSteps = rawMax
			}
		}
		h.mu.Unlock()

	case "heartbeat", "ping":
		_ = hc.sendJSON(ctx, map[string]any{
			"type":  "pong",
			"ts_ms": h.clock().UnixMilli(),
		})

	case "pong":
		// Keepalive acknowledgement.

	case "session_start":
		textOnly, _ := env["text_only"].(bool)
		h.mu.Lock()
		h.hostSafetyState = "active"
		h.sessionStartSeq.Add(1)
		h.desiredMuted.Store(textOnly)
		startGen := h.desiredMutedGen.Add(1)
		startStopEpoch := h.stopEpoch.Load()
		h.mu.Unlock()
		h.notifyCanvasStageWatcher()
		if h.UseDirectVoiceMode("") {
			h.vadMu.Lock()
			h.vadListening = !textOnly
			h.vadMu.Unlock()
			h.mu.Lock()
			h.mode = "observing"
			h.mu.Unlock()
			activeMsg := map[string]any{"type": "session_state", "active": true}
			_ = hc.sendJSON(ctx, activeMsg)
			h.broadcastAll(activeMsg)
			micMsg := map[string]any{"type": "mic_state", "muted": textOnly}
			_ = hc.sendJSON(ctx, micMsg)
			h.broadcastAll(micMsg)
			h.broadcastState()
			return
		}
		go func() {
			if h.stopEpoch.Load() != startStopEpoch {
				return
			}
			effectiveTextOnly := textOnly
			if h.desiredMutedGen.Load() != startGen {
				effectiveTextOnly = h.desiredMuted.Load()
			}
			startCtx, cancel := context.WithTimeout(context.Background(), defaultSessionConnectTimeout)
			defer cancel()
			if err := h.StartSession(startCtx, effectiveTextOnly); err != nil {
				if h.desiredMutedGen.Load() == startGen && h.stopEpoch.Load() == startStopEpoch {
					h.desiredMuted.Store(true)
					h.clearPreConnectAudio()
				}
				h.broadcastAll(map[string]any{"type": "error", "message": err.Error()})
				return
			}
			if h.stopEpoch.Load() != startStopEpoch {
				return
			}
			activeMsg := map[string]any{"type": "session_state", "active": true}
			_ = hc.sendJSON(ctx, activeMsg)
			h.broadcastAll(activeMsg)
			h.mu.RLock()
			sess := h.session
			h.mu.RUnlock()
			if sess != nil {
				wantMuted := h.desiredMuted.Load()
				if wantMuted != sess.IsMuted() {
					sess.SetMuted(wantMuted)
				}
				micMsg := map[string]any{"type": "mic_state", "muted": sess.IsMuted()}
				_ = hc.sendJSON(ctx, micMsg)
				h.broadcastAll(micMsg)
			}
		}()

	case "cdp_endpoint", "task_context":
		h.mu.Lock()
		if rawEP, has := env["cdp_endpoint"]; has {
			epStr, _ := rawEP.(string)
			hc.setCDPEndpointLocked(epStr)
		}
		if rawID, has := env["episode_id"]; has {
			idStr, _ := rawID.(string)
			hc.episodeID = strings.TrimSpace(idStr)
		}
		h.mu.Unlock()

	case "session_stop":
		h.mu.Lock()
		hc.setCDPEndpointLocked("")
		hc.episodeID = ""
		sess := h.session
		h.mu.Unlock()
		h.desiredMuted.Store(true)
		h.desiredMutedGen.Add(1)
		h.clearPreConnectAudio()
		h.cancelDirectVoiceSTT()
		// Cancel active turns and executor synchronously before the 150ms async
		// audio flush so a rapid session_start cannot leave prior work running.
		h.interrupt("host_session_stop", scopeDropConfirms)
		stopEp := h.stopEpoch.Add(1)
		startSeq := h.sessionStartSeq.Load()
		go func() {
			if sess != nil {
				h.flushAudioUplink(sess, 150*time.Millisecond)
			}
			h.stopAllIfSessionUnchanged(stopEp, startSeq, "host_session_stop")
		}()

	case "overlay_clear":
		var ids []string
		if rawIDs, hasIDs := env["ids"]; hasIDs && rawIDs != nil {
			ids = []string{}
			if list, ok := rawIDs.([]any); ok {
				for _, item := range list {
					if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
						ids = append(ids, strings.TrimSpace(s))
					}
				}
			}
		}
		includePinned, _ := env["include_pinned"].(bool)
		h.overlays.Clear(ids, includePinned)
		h.broadcastOverlays()

	case "hud_ready":
		h.mu.RLock()
		sessionActive := h.session != nil || h.isDirectVoiceListening()
		hostConnected := h.host != nil
		hostName := ""
		if h.host != nil {
			hostName = h.host.name
		}
		mode := h.mode
		h.mu.RUnlock()
		settings := h.currentSettings()
		snap := h.overlays.Snapshot()
		wakeMode, wakeWord, wakeAwake := h.wakeHUDState()
		_ = hc.sendJSON(ctx, map[string]any{
			"type":           "ready",
			"settings":       settings,
			"session_active": sessionActive,
			"host_connected": hostConnected,
			"host_name":      hostName,
			"mode":           mode,
			"wake_mode":      wakeMode,
			"wake_word":      wakeWord,
			"wake_awake":     wakeAwake,
			"overlays":       snap,
		})
		_ = hc.sendJSON(ctx, map[string]any{
			"type":     "overlay",
			"snapshot": snap,
			"payload":  map[string]any{"type": "snapshot", "snapshot": snap},
		})

	case "speculative_voice_text":
		text, _ := env["text"].(string)
		h.handleSpeculativeVoiceText(ctx, hc, text)

	case "ax_controls_snapshot":
		h.handleAXControlsSnapshot(env)

	case "ax_status":
		log.Printf("[adk-computer-use] host ax_status: accessibility=%s enabled=%v detail=%q",
			firstStr(env, "accessibility"), env["enabled"], firstStr(env, "detail"))

	case "os_reactive_event":
		h.handleOSReactiveEvent(env)

	case "composer_focus":
		h.CancelBackgroundWatcher("user_busy")
		h.handleComposerFocus()

	case "user_text":
		text, _ := env["text"].(string)
		text = strings.TrimSpace(text)
		if text == "" {
			return
		}
		log.Printf("[adk-computer-use] user_text (%s): %q", firstStr(env, "source"), truncateLog(text, 80))
		source := strings.ToLower(strings.TrimSpace(firstStr(env, "source")))
		ambientFilter, _ := env["ambient_filter"].(bool)
		filterAmbient := source == "voice" || source == "voice_stt" || ambientFilter
		t0 := time.Now()
		if filterAmbient {
			allowed, stripped, _ := h.gateWakeWordVoice(text, nil, 0, routingSourceFor(source, true))
			if !allowed {
				return
			}
			text = stripped
		} else if h.isWakeWordMode() {
			h.activateWakeWindow()
		}
		dec := h.evaluateUtterance(text, source, filterAmbient)
		if dec.Kind == routing.GateDuplicate || dec.Kind == routing.GateIgnore {
			h.handleGateSuppressed(source, text, dec, t0, nil, 0)
			return
		}
		if src := routingSourceFor(
			source,
			filterAmbient,
		); src == routing.SourceVoiceSTT ||
			src == routing.SourceVoiceLive {
			h.recordServerVoiceMatch(text)
		}
		if !filterAmbient {
			h.clearHostSafetyStopped()
			h.interrupt("new_user_turn", scopeDropConfirms)
		}
		// OSWorld benchmark bridge hosts bypass voice-assistant Tier-0/Tier-1
		// fastpaths, QuestionOnly, and PointOnly routing completely.
		if h.isOSWorldBridgeHost(hc) {
			go h.dispatchAgentTurn(ctx, turnSpec{
				Host:          hc,
				Text:          text,
				Source:        source,
				DeepReasoning: true,
			})
			return
		}
		// 1. Tier-0 local matcher (<10us, zero network; KindPointControl requires unique AX match).
		if dec.Kind == routing.GateFastpath {
			if hit, ok := h.resolveGateFastpath(dec.FastpathResult); ok {
				if filterAmbient {
					h.interrupt("voice_stop", scopePreserveConfirms)
				}
				h.broadcastAll(map[string]any{
					"type":  "transcript",
					"role":  "user",
					"text":  text,
					"final": true,
				})
				h.handleFastpathMatch(ctx, hc, hit, text, t0)
				return
			}
		}
		// 2. Tier-1 Decisions API quick-action & intent router (~180ms, 0 output tokens).
		if h.hasDecisionRouting() {
			go h.routeUserTextWithDecisions(ctx, hc, text, filterAmbient, source, t0)
			return
		}
		// 3. Forward cleanly to Planner (silent mode) or Gemini Live off the /host read loop.
		go func() {
			if filterAmbient {
				h.interrupt("voice_stop", scopePreserveConfirms)
			}
			h.dispatchAgentTurn(ctx, turnSpec{
				Host:   hc,
				Text:   text,
				Source: source,
			})
		}()

	case "audio_stream_end":
		if h.directAudioActive.Load() {
			h.flushDirectAudioVAD("audio_stream_end")
		}

	case "mic_toggle":
		muted, hasMuted := env["muted"].(bool)
		h.mu.RLock()
		sess := h.session
		h.mu.RUnlock()
		log.Printf(
			"[adk-computer-use] mic_toggle (has_muted=%v muted=%v session_active=%v planner=%v)",
			hasMuted,
			muted,
			sess != nil,
			h.UseDirectVoiceMode(""),
		)
		if sess == nil && h.UseDirectVoiceMode("") {
			nextMuted := false
			if hasMuted {
				nextMuted = muted
			}
			if !nextMuted {
				// Explicit user unmute resumes from emergency_stop, matching session_start and user_text.
				h.clearHostSafetyStopped()
			}
			h.desiredMuted.Store(nextMuted)
			var flushUtterance []byte
			h.vadMu.Lock()
			h.vadListening = !nextMuted
			if nextMuted {
				if len(h.vadBuf) >= directVoiceVADMinSpeechBytes {
					flushUtterance = make([]byte, len(h.vadBuf))
					copy(flushUtterance, h.vadBuf)
				}
				h.vadBuf = h.vadBuf[:0]
				h.vadActive = false
				h.vadSilenceBytes = 0
			}
			h.vadMu.Unlock()
			if len(flushUtterance) > 0 && h.planner != nil {
				log.Printf(
					"[adk-computer-use] planner VAD utterance flushed on mute (bytes=%d dur=%.1fs)",
					len(flushUtterance),
					float64(len(flushUtterance))/32000.0,
				)
				startEpoch := h.stopEpoch.Load()
				go h.transcribeAndRouteDirectVoiceAt(flushUtterance, startEpoch, hc)
			}
			h.mu.Lock()
			if !nextMuted {
				h.mode = "observing"
			} else {
				h.mode = "idle"
			}
			h.mu.Unlock()
			if nextMuted {
				h.resetWakeWindow()
			}
			activeMsg := map[string]any{"type": "session_state", "active": !nextMuted}
			_ = hc.sendJSON(ctx, activeMsg)
			h.broadcastAll(activeMsg)
			stateMsg := map[string]any{"type": "mic_state", "muted": nextMuted}
			_ = hc.sendJSON(ctx, stateMsg)
			h.broadcastAll(stateMsg)
			h.broadcastState()
			return
		}
		if sess == nil {
			if !hasMuted || !muted {
				// Explicit user unmute starts a fresh session and clears emergency_stop, matching session_start.
				h.clearHostSafetyStopped()
				h.desiredMuted.Store(false)
				muteGen := h.desiredMutedGen.Add(1)
				startStopEpoch := h.stopEpoch.Load()
				go func() {
					if h.stopEpoch.Load() != startStopEpoch {
						return
					}
					startTextOnly := h.desiredMutedGen.Load() != muteGen && h.desiredMuted.Load()
					startCtx, cancel := context.WithTimeout(context.Background(), defaultSessionConnectTimeout)
					defer cancel()
					if err := h.StartSession(startCtx, startTextOnly); err != nil {
						log.Printf("[adk-computer-use] session start failed: %v", err)
						if h.desiredMutedGen.Load() == muteGen && h.stopEpoch.Load() == startStopEpoch {
							h.desiredMuted.Store(true)
							h.clearPreConnectAudio()
						}
						h.broadcastAll(map[string]any{"type": "error", "message": err.Error()})
						muteMsg := map[string]any{"type": "mic_state", "muted": h.desiredMuted.Load()}
						_ = hc.sendJSON(ctx, muteMsg)
						h.broadcastAll(muteMsg)
						return
					}
					if h.stopEpoch.Load() != startStopEpoch {
						return
					}
					h.mu.RLock()
					sess := h.session
					h.mu.RUnlock()
					if sess == nil {
						if h.desiredMutedGen.Load() == muteGen {
							h.desiredMuted.Store(true)
							h.clearPreConnectAudio()
						}
						muteMsg := map[string]any{"type": "mic_state", "muted": h.desiredMuted.Load()}
						_ = hc.sendJSON(ctx, muteMsg)
						h.broadcastAll(muteMsg)
						return
					}
					activeMsg := map[string]any{"type": "session_state", "active": true}
					_ = hc.sendJSON(ctx, activeMsg)
					h.broadcastAll(activeMsg)
					if h.desiredMuted.Load() {
						h.flushAudioUplink(sess, 150*time.Millisecond)
						sess.SetMuted(true)
						muteMsg := map[string]any{"type": "mic_state", "muted": true}
						_ = hc.sendJSON(ctx, muteMsg)
						h.broadcastAll(muteMsg)
						return
					}
					sess.SetMuted(false)
					unmuteMsg := map[string]any{"type": "mic_state", "muted": false}
					_ = hc.sendJSON(ctx, unmuteMsg)
					h.broadcastAll(unmuteMsg)
				}()
			} else {
				h.desiredMuted.Store(true)
				h.desiredMutedGen.Add(1)
				wakeReset := h.resetWakeWindowAndReport()
				// Preserve buffered pre-connect speech while StartSession is in flight
				// so StartSession replays it into Live before sending AudioStreamEnd.
				muteMsg := map[string]any{"type": "mic_state", "muted": true}
				_ = hc.sendJSON(ctx, muteMsg)
				h.broadcastAll(muteMsg)
				if wakeReset {
					h.broadcastState()
				}
			}
			return
		}
		nextMuted := !sess.IsMuted()
		if hasMuted {
			nextMuted = muted
		}
		h.desiredMuted.Store(nextMuted)
		h.desiredMutedGen.Add(1)
		if nextMuted {
			wakeReset := h.resetWakeWindowAndReport()
			// Flush queued audio uplink asynchronously off the /host read loop
			// so action_ack, emergency_stop, and other control frames never stall.
			go func(s *live.Session, resetWake bool) {
				h.flushAudioUplink(s, 150*time.Millisecond)
				if !h.desiredMuted.Load() {
					return
				}
				s.SetMuted(true)
				stateMsg := map[string]any{"type": "mic_state", "muted": true}
				_ = hc.sendJSON(ctx, stateMsg)
				h.broadcastAll(stateMsg)
				if resetWake {
					h.broadcastState()
				}
			}(sess, wakeReset)
			return
		}
		h.clearHostSafetyStopped()
		sess.SetMuted(false)
		stateMsg := map[string]any{"type": "mic_state", "muted": false}
		_ = hc.sendJSON(ctx, stateMsg)
		h.broadcastAll(stateMsg)

	case "confirm_respond":
		actionID := firstStr(env, "action_id", "id")
		approved := firstBool(env, "allow", "approved")
		physical, _ := env["physical"].(bool)
		// Run off the /host read loop so action_ack, emergency_stop, and audio keep flowing.
		go func() {
			// Moving the mouse to click "Allow once" transitions hostSafetyState to "yielded"
			// while preserving pending confirms. Resume "yielded" (never "stopped") before
			// RespondConfirm so commitAction -> SendAction executes the approved action cleanly.
			if approved && physical && h.executor != nil && h.executor.PendingConfirmCount() > 0 {
				h.maybeAutoResumeYieldedHost()
			}
			res, err := h.executor.RespondConfirm(ctx, actionID, approved, physical)
			if err != nil {
				_ = hc.sendJSON(ctx, map[string]any{"type": "error", "message": err.Error()})
				return
			}
			_ = hc.sendJSON(ctx, map[string]any{
				"type":      "confirm_result",
				"action_id": actionID,
				"result":    res,
			})
			if approved && res.OK {
				h.mu.RLock()
				sess := h.session
				h.mu.RUnlock()
				if sess != nil {
					note := fmt.Sprintf(
						"[CONFIRMED ACTION COMPLETED] action_id=%s status=%s. Do not retry this action.",
						actionID,
						res.Status,
					)
					_ = sess.SendSystemNote(note)
				}
				h.triggerPostProactiveFrameRefresh()
			}
			h.notifyCanvasStageWatcher()
		}()

	case "review_cancel":
		actionID := firstStr(env, "action_id", "id")
		reason := firstStr(env, "reason")
		if reason == "" {
			reason = "cancelled by user"
		}
		ok := h.controller.Deny(actionID, reason)
		if ok {
			h.broadcastAll(map[string]any{
				"type":      "safety_resolved",
				"action_id": actionID,
				"decision":  string(safety.OutcomeCancelled),
				"reason":    reason,
			})
			h.broadcastState()
		}
		_ = hc.sendJSON(ctx, map[string]any{
			"type":      "review_cancel_result",
			"action_id": actionID,
			"ok":        ok,
		})
		if ok {
			h.notifyCanvasStageWatcher()
		}

	case "review_skip":
		actionID := firstStr(env, "action_id", "id")
		physical := true
		if p, exists := env["physical"].(bool); exists {
			physical = p
		}
		ok, err := h.controller.SkipCountdown(actionID, physical)
		if err != nil {
			_ = hc.sendJSON(ctx, map[string]any{"type": "error", "message": err.Error()})
			return
		}
		_ = hc.sendJSON(ctx, map[string]any{
			"type":      "review_skip_result",
			"action_id": actionID,
			"ok":        ok,
		})
		if ok {
			h.notifyCanvasStageWatcher()
		}

	case "yield_state", "user_yield":
		reason := firstStr(env, "reason")
		h.handleUserYield(reason)

	case "emergency_stop":
		h.mu.Lock()
		h.hostSafetyState = "stopped"
		h.mu.Unlock()
		h.resetCanvasStageWatcher()
		h.desiredMuted.Store(true)
		h.desiredMutedGen.Add(1)
		h.resetWakeWindow()
		h.clearPreConnectAudio()
		h.cancelDirectVoiceSTT()
		go h.StopAll("emergency_stop")

	case "action_ack", "action_result":
		h.applyDesktopMeta(env)
		actionID := firstStr(env, "action_id", "id")
		okVal, _ := env["ok"].(bool)
		errStr, _ := env["error"].(string)
		lat, _ := env["latency_ms"].(float64)
		prePHash, _ := env["pre_phash"].(string)
		postPHash, _ := env["post_phash"].(string)
		clipB64, _ := env["clip_b64"].(string)
		clipPath := strings.TrimSpace(firstStr(env, "clip_path"))
		var postDiffHash uint64
		switch v := env["post_diff_hash"].(type) {
		case string:
			s := strings.TrimSpace(v)
			s = strings.TrimPrefix(s, "0x")
			s = strings.TrimPrefix(s, "0X")
			if s != "" {
				if parsed, err := strconv.ParseUint(s, 16, 64); err == nil {
					postDiffHash = parsed
				}
			}
		case float64:
			if v >= 0 {
				postDiffHash = uint64(v)
			}
		}
		postBytes := 0
		if f, ok := env["post_bytes"].(float64); ok && f >= 0 {
			postBytes = int(f)
		}
		stdout, _ := env["stdout"].(string)
		stderr, _ := env["stderr"].(string)
		exitCode := 0
		switch v := env["exit_code"].(type) {
		case float64:
			exitCode = int(v)
		case int:
			exitCode = v
		}
		timedOut := firstBool(env, "timed_out")
		imageB64, _ := env["image_b64"].(string)
		imageMime := strings.TrimSpace(firstStr(env, "image_mime"))
		h.deliverActionAck(actionID, actions.ActionAck{
			OK:             okVal,
			Error:          errStr,
			LatencyMs:      lat,
			PrePHash:       prePHash,
			PostPHash:      postPHash,
			PostDiffHash:   postDiffHash,
			PostBytes:      postBytes,
			ClipB64:        clipB64,
			ClipPath:       clipPath,
			AXStateChanged: firstBool(env, "ax_state_changed"),
			AXPressStatus:  firstStr(env, "ax_press_status"),
			Stdout:         stdout,
			Stderr:         stderr,
			ExitCode:       exitCode,
			TimedOut:       timedOut,
			ImageB64:       imageB64,
			ImageMime:      imageMime,
		})
		if clipPath != "" {
			clipName := filepath.Base(clipPath)
			lowerName := strings.ToLower(clipName)
			mode := "screenshot"
			if strings.HasSuffix(lowerName, ".gif") || strings.HasSuffix(lowerName, ".mp4") {
				mode = "recording"
			}
			h.broadcastAll(map[string]any{
				"type":      "clip_saved",
				"path":      clipPath,
				"clip_path": clipPath,
				"name":      clipName,
				"filename":  clipName,
				"mode":      mode,
			})
		}

	case "ax_info", "frame_meta", "safety_state":
		h.applyDesktopMeta(env)

		if msgType == "safety_state" {
			state := strings.ToLower(strings.TrimSpace(firstStr(env, "state")))
			switch state {
			case "yielded":
				h.handleUserYield(firstStr(env, "reason"))
			case "stopped":
				h.mu.Lock()
				h.hostSafetyState = "stopped"
				h.mu.Unlock()
				clearedSoftYield := h.clearSoftYieldHold()
				h.resetCanvasStageWatcher()
				h.interrupt("host_safety_stopped", scopeDropConfirms)
				if clearedSoftYield {
					h.broadcastState()
				}
				h.broadcastAll(map[string]any{
					"type":  "safety_state",
					"state": "stopped",
				})
			case "active", "resumed", "observing":
				h.resumeFromSoftYield(state)
			}
		}

	case "crop_phash":
		reqID := firstStr(env, "request_id", "id")
		phash := firstStr(env, "phash", "dhash", "hash")
		h.deliverCropPHash(reqID, phash)

	case "locate_text_result":
		reqID := firstStr(env, "request_id", "id")
		found := firstBool(env, "ok", "found")
		x, okX := jsonInt(env["x"])
		y, okY := jsonInt(env["y"])
		var candidates []live.TextCandidate
		if rawCands, ok := env["candidates"].([]any); ok {
			for _, rc := range rawCands {
				cm, ok := rc.(map[string]any)
				if !ok {
					continue
				}
				cx, hasX := jsonInt(cm["x"])
				cy, hasY := jsonInt(cm["y"])
				if !hasX || !hasY {
					continue
				}
				conf, _ := cm["confidence"].(float64)
				candidates = append(candidates, live.TextCandidate{
					X:          cx,
					Y:          cy,
					Text:       firstStr(cm, "text", "matched_text"),
					Quadrant:   firstStr(cm, "quadrant"),
					Confidence: conf,
				})
			}
		}
		h.deliverLocateText(reqID, locateTextResp{
			x:          x,
			y:          y,
			ok:         found && okX && okY,
			candidates: candidates,
		})

	case "preopen_hint":
		h.handlePreOpenHint(ctx, hc, env)
	}
}

func (h *Hub) applyDesktopMeta(env map[string]any) {
	msgType, _ := env["type"].(string)
	var meta desktop.MetaUpdate
	if v, ok := env["focused_app"].(string); ok {
		meta.FocusedApp = &v
	}
	if v, ok := env["focused_window"].(string); ok {
		meta.FocusedWindow = &v
	}
	if v, ok := env["ax_role"].(string); ok {
		meta.AXRole = &v
	}
	if v, ok := env["target_label"].(string); ok {
		meta.TargetLabel = &v
	}
	if v, ok := env["dialog_text"].(string); ok {
		meta.DialogText = &v
	}
	if v, ok := env["layer"].(string); ok {
		meta.Layer = &v
	}
	if v, ok := env["secure_input"].(bool); ok {
		meta.SecureInput = &v
	} else if v, ok := env["secure_input_enabled"].(bool); ok {
		meta.SecureInput = &v
	}
	if v, ok := env["screen_locked"].(bool); ok {
		meta.ScreenLocked = &v
	}
	if fid, ok := env["frame_id"].(float64); ok && fid > 0 {
		id := int64(fid)
		meta.FrameID = &id
	}
	if w, ok := jsonInt(env["width"]); ok && w > 0 {
		meta.Width = &w
	}
	if ht, ok := jsonInt(env["height"]); ok && ht > 0 {
		meta.Height = &ht
	}
	if displayTimeMs, ok := jsonInt64(env["display_time_ms"]); ok && displayTimeMs > 0 {
		meta.DisplayTimeMs = &displayTimeMs
	}
	if changedRect, ok := jsonFloatRect(env["changed_rect"]); ok {
		meta.ChangedRect = changedRect
	}
	if captureRegion, ok := jsonFloatRect(env["capture_region"]); ok {
		meta.CaptureRegion = captureRegion
	}

	h.frameMetaSyncMu.Lock()
	change := h.desktop.ApplyMeta(msgType, meta)
	if !change.Applied {
		h.frameMetaSyncMu.Unlock()
		return
	}
	if change.FrameMetaUpdated {
		frameMeta := live.FrameUpdateMeta{
			DisplayTimeMs: change.Snapshot.DisplayTimeMs,
			ChangedRect:   change.Snapshot.ChangedRect,
			CaptureRegion: change.Snapshot.CaptureRegion,
		}
		if latest := h.mailbox.Latest(); latest != nil && len(latest.JPEG) > 0 {
			if meta.FrameID == nil || *meta.FrameID <= 0 || *meta.FrameID == latest.FrameID {
				_, _ = h.mailbox.UpdateWithMeta(latest.FrameID, latest.Width, latest.Height, latest.JPEG, frameMeta)
			}
		}
	}
	h.frameMetaSyncMu.Unlock()
	if change.WindowUpdated && h.sessionCtx != nil {
		h.sessionCtx.UpdateWindowTitle(change.Snapshot.FocusedWindow)
	}
	if (meta.SecureInput != nil && !*meta.SecureInput) || (meta.ScreenLocked != nil && !*meta.ScreenLocked) {
		h.notifyCanvasStageWatcher()
	}
}

func (h *Hub) handleAXControlsSnapshot(env map[string]any) {
	app := firstStr(env, "app", "focused_app")
	topDialogText := firstStr(env, "dialog_text")
	topLayer := firstStr(env, "layer")
	var controls []desktop.Control
	if rawList, ok := env["controls"].([]any); ok {
		controls = make([]desktop.Control, 0, len(rawList))
		for _, item := range rawList {
			cm, ok := item.(map[string]any)
			if !ok {
				continue
			}
			x, okX := jsonInt(cm["x"])
			y, okY := jsonInt(cm["y"])
			if !okX || !okY {
				continue
			}
			w, _ := jsonInt(cm["w"])
			ht, _ := jsonInt(cm["h"])
			id, okID := jsonInt(cm["id"])
			if !okID || id < 0 {
				id = 0
			}
			controls = append(controls, desktop.Control{
				ID:         id,
				Label:      firstStr(cm, "label", "name", "title"),
				Role:       firstStr(cm, "role"),
				X:          x,
				Y:          y,
				W:          w,
				H:          ht,
				Layer:      firstStr(cm, "layer"),
				DialogText: firstStr(cm, "dialog_text"),
			})
		}
	}
	var cursor *desktop.Cursor
	if cx, okX := jsonInt(env["cursor_x"]); okX {
		if cy, okY := jsonInt(env["cursor_y"]); okY {
			cursor = &desktop.Cursor{
				X:     cx,
				Y:     cy,
				Label: firstStr(env, "cursor_label"),
				Role:  firstStr(env, "cursor_role"),
			}
		}
	}

	change := h.desktop.ApplyControlsSnapshot(app, controls, cursor, topDialogText, topLayer)
	h.setAXControlsUpdatedAt(h.clock())
	prevAXCount := h.lastAXSnapshotCount.Swap(int32(len(controls)))
	if (prevAXCount <= 0 && len(controls) > 0) || (prevAXCount > 0 && len(controls) == 0) {
		log.Printf(
			"[adk-computer-use] ax_controls_snapshot app=%q raw=%d compact=%d",
			change.App,
			len(controls),
			len(change.Controls),
		)
	}

	h.axSnapMu.RLock()
	notifyHook := h.onAXControlsChanged
	h.axSnapMu.RUnlock()

	if h.sessionCtx != nil {
		h.sessionCtx.UpdateAXControls(change.Summary, change.CursorSummary)
	}

	if change.SummaryChanged && change.Summary != "" {
		axSeq := h.axSnapSeq.Add(1)
		h.mu.RLock()
		sess := h.session
		h.mu.RUnlock()
		if sess != nil {
			summary := change.Summary
			h.enqueueOSEvent(func() {
				if h.axSnapSeq.Load() == axSeq && !h.isPrivacyPaused() {
					sess.NotifyAXControlsChanged(summary)
				}
			})
		}
		if notifyHook != nil {
			go notifyHook(change.Summary)
		}
	}
	h.notifyCanvasStageWatcher()
}

// LatestAXControlsSummary returns a compact (<200 tokens) summary of the most
// recent foreground Accessibility controls snapshot, or "" if empty or stale (>15s).
func (h *Hub) LatestAXControlsSummary() string {
	return h.desktop.ControlsSummary()
}

// LatestDecisionAXControlsSummary returns the expanded AX controls summary
// (up to 96 controls / 4096 bytes) for the Decision chokepoint and fast click lane.
func (h *Hub) LatestDecisionAXControlsSummary() string {
	return h.desktop.DecisionControlsSummary()
}

// LookupAXControlByRef resolves a 1-based numbered `#N` AX control reference
// from the latest fresh snapshot into normalized 0..1000 coordinates and label.
func (h *Hub) LookupAXControlByRef(ref int) (int, int, string, bool) {
	c, ok := h.desktop.LookupByRef(ref)
	if !ok {
		return 0, 0, "", false
	}
	return c.X, c.Y, c.Label, true
}

// LookupAXControlByLabel searches the fresh AX controls cache for a unique
// match against target (exact case-insensitive first, then unique substring).
// Returns (zero, false) when 0 or >1 controls match so ambiguous requests fall
// through cleanly to Fast Hands / Live.
func (h *Hub) LookupAXControlByLabel(target string) (axControlEntry, bool) {
	return h.desktop.LookupByLabel(target)
}

// LatestCursorSummary returns a compact description of the current desktop
// cursor position and hovered Accessibility element (e.g.
// `Cursor at (412, 290) over [Button "Save"]`), or "" if unavailable or stale.
func (h *Hub) LatestCursorSummary() string {
	return h.desktop.CursorSummary()
}

func sanitizeAXToken(raw string, maxRunes int) string {
	if raw == "" || maxRunes <= 0 {
		return ""
	}
	var b strings.Builder
	b.Grow(len(raw))
	prevSpace := false
	runeCount := 0
	for _, r := range strings.TrimSpace(raw) {
		if unicode.IsControl(r) || unicode.In(r, unicode.Cf) || unicode.IsSpace(r) {
			if !prevSpace && runeCount > 0 {
				b.WriteByte(' ')
				prevSpace = true
				runeCount++
				if runeCount >= maxRunes {
					break
				}
			}
			continue
		}
		if r == '"' || r == '`' {
			r = '\''
		}
		b.WriteRune(r)
		prevSpace = false
		runeCount++
		if runeCount >= maxRunes {
			break
		}
	}
	return strings.TrimSpace(b.String())
}

func clampCoord(v int) int {
	if v < 0 {
		return 0
	}
	if v > 1000 {
		return 1000
	}
	return v
}

func (h *Hub) snapshotAXControls() []axControlEntry {
	return h.desktop.Controls()
}

func (h *Hub) lookupAXControlEntryByRef(ref int) (axControlEntry, bool) {
	return h.desktop.LookupByRef(ref)
}

func (h *Hub) handleFramesWS(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		OriginPatterns: []string{"127.0.0.1:*", "localhost:*", "[::1]:*"},
	})
	if err != nil {
		return
	}
	conn.SetReadLimit(maxHostWSReadBytes)

	paired, _, err := h.authenticateHostWS(r.Context(), conn, r.Header.Get("X-ADK-CU-Host-Id"))
	if err != nil {
		closeAuthFailed(r.Context(), conn, err.Error())
		return
	}
	conn.SetReadLimit(maxHostAuthedWSReadBytes)

	h.mu.Lock()
	if h.host != nil && h.host.hostID != paired.HostID {
		h.mu.Unlock()
		_ = conn.Close(websocket.StatusPolicyViolation, "frames host does not match active host")
		return
	}
	old := h.framesConn
	h.framesConn = conn
	h.framesHostID = paired.HostID
	h.mu.Unlock()
	if old != nil && old != conn {
		_ = old.Close(websocket.StatusGoingAway, "replaced by newer frames connection")
	}

	okRaw, _ := json.Marshal(map[string]any{
		"type":           "auth_ok",
		"host_id":        paired.HostID,
		"server_time_ms": h.clock().UnixMilli(),
		"frame_hash":     true,
	})
	_ = conn.Write(r.Context(), websocket.MessageText, okRaw)

	defer func() {
		h.mu.Lock()
		if h.framesConn == conn {
			h.framesConn = nil
			h.framesHostID = ""
		}
		h.mu.Unlock()
		_ = conn.Close(websocket.StatusNormalClosure, "")
	}()

	var lastFID int64
	if latest := h.mailbox.Latest(); latest != nil {
		lastFID = latest.FrameID
	}
	// The mailbox is empty after another host or connection took over, but the mark of the last action is still there. A number
	// below it would make every action and every picture look old.
	lastFID = max(lastFID, h.lastFrameNumber.Load())
	for {
		msgType, data, err := conn.Read(r.Context())
		if err != nil {
			if r.Context().Err() == nil && websocket.CloseStatus(err) != websocket.StatusNormalClosure &&
				websocket.CloseStatus(err) != websocket.StatusGoingAway {
				log.Printf("[adk-computer-use] /frames read closed (host=%s): %v", paired.HostID, err)
			}
			return
		}
		if msgType != websocket.MessageBinary {
			continue
		}
		frameID, width, height, diffHash, hasDiffHash, jpegBytes, err := protocol.ParseBinaryVideoFrameWithHash(data)
		if err != nil {
			continue
		}
		snap := h.desktop.Snapshot()
		fid := int64(frameID)
		if fid == 0 && snap.FrameID > lastFID {
			fid = snap.FrameID
		}
		if fid <= lastFID {
			fid = lastFID + 1
		}
		lastFID = fid
		w, ht := int(width), int(height)
		if w <= 0 {
			w = snap.Width
		}
		if ht <= 0 {
			ht = snap.Height
		}
		meta := live.FrameUpdateMeta{
			DisplayTimeMs: snap.DisplayTimeMs,
			ChangedRect:   snap.ChangedRect,
			CaptureRegion: snap.CaptureRegion,
			DiffHash:      diffHash,
			HasDiffHash:   hasDiffHash,
		}
		h.frameMetaSyncMu.Lock()
		h.mu.RLock()
		framesActive := h.framesConn == conn && (h.host == nil || h.host.hostID == paired.HostID)
		h.mu.RUnlock()
		if !framesActive {
			h.frameMetaSyncMu.Unlock()
			return
		}
		h.lastFrameNumber.Store(fid)
		_, _ = h.mailbox.UpdateWithMeta(fid, w, ht, jpegBytes, meta)
		// Reconcile metadata that arrived on /host while this JPEG was decoding.
		postSnap := h.desktop.Snapshot()
		if (postSnap.FrameID <= 0 || postSnap.FrameID == fid) &&
			(postSnap.DisplayTimeMs != meta.DisplayTimeMs ||
				!slices.Equal(postSnap.ChangedRect, meta.ChangedRect) ||
				!slices.Equal(postSnap.CaptureRegion, meta.CaptureRegion)) {
			if latest := h.mailbox.Latest(); latest != nil && latest.FrameID == fid && len(latest.JPEG) > 0 {
				postMeta := live.FrameUpdateMeta{
					DisplayTimeMs: postSnap.DisplayTimeMs,
					ChangedRect:   postSnap.ChangedRect,
					CaptureRegion: postSnap.CaptureRegion,
					DiffHash:      latest.Hash,
					HasDiffHash:   true,
				}
				_, _ = h.mailbox.UpdateWithMeta(latest.FrameID, latest.Width, latest.Height, latest.JPEG, postMeta)
			}
		}
		h.frameMetaSyncMu.Unlock()
		h.notifyCanvasStageWatcher()
		if rec := h.activeRecorder(); rec != nil {
			if latest := h.mailbox.Latest(); latest != nil {
				rec.RecordFrame(latest.FrameID, latest.JPEG, latest.Decoded, latest.Hash)
			}
		}
	}
}

const (
	staleFrameRefreshThreshold = 200 * time.Millisecond
	staleFrameRefreshWait      = 250 * time.Millisecond
	emptyFrameInitialWait      = 400 * time.Millisecond
)

func (h *Hub) setAXControlsUpdatedAt(ts time.Time) {
	h.axSnapMu.Lock()
	h.axControlsUpdatedAt = ts
	h.axSnapMu.Unlock()
}

func (h *Hub) axControlsLastUpdatedAt() time.Time {
	h.axSnapMu.RLock()
	ts := h.axControlsUpdatedAt
	h.axSnapMu.RUnlock()
	return ts
}

func (h *Hub) clearDesktopControls() {
	if h.desktop != nil {
		h.desktop.ClearControls()
	}
	h.setAXControlsUpdatedAt(time.Time{})
}

func (h *Hub) resetPreRouteFrameState() {
	h.preRouteFrameMu.Lock()
	h.preRouteFrameSentAt = time.Time{}
	h.preRouteFrameBaseID = 0
	h.preRouteFrameMu.Unlock()
}

// requestFramePreRouteAsync fires a single non-blocking RequestFrame in parallel
// with DecisionsRouter and records its base FrameID + timestamp so
// ensureFreshFrameForTurn can reuse the in-flight refresh instead of issuing a
// redundant second RequestFrame.
func (h *Hub) requestFramePreRouteAsync() {
	if h.mailbox == nil {
		return
	}
	h.mu.RLock()
	hasHost := h.host != nil
	h.mu.RUnlock()
	if !hasHost {
		return
	}
	var baseID int64
	if lf := h.mailbox.Latest(); lf != nil {
		baseID = lf.FrameID
	}
	now := time.Now()
	if h.clock != nil {
		now = h.clock()
	}
	h.preRouteFrameMu.Lock()
	if !h.preRouteFrameSentAt.IsZero() && baseID <= h.preRouteFrameBaseID &&
		now.Sub(h.preRouteFrameSentAt) < staleFrameRefreshThreshold {
		h.preRouteFrameMu.Unlock()
		return
	}
	h.preRouteFrameSentAt = now
	h.preRouteFrameBaseID = baseID
	h.preRouteFrameMu.Unlock()

	parent := h.hubCtx
	if parent == nil {
		parent = context.Background()
	}
	go func() {
		rfCtx, rfCancel := context.WithTimeout(parent, staleFrameRefreshWait)
		defer rfCancel()
		if err := h.RequestFrame(rfCtx); err != nil {
			h.preRouteFrameMu.Lock()
			if h.preRouteFrameSentAt.Equal(now) {
				h.preRouteFrameSentAt = time.Time{}
				h.preRouteFrameBaseID = 0
			}
			h.preRouteFrameMu.Unlock()
		}
	}()
}

// latestFrameAge returns the age and FrameID of the latest frame in the mailbox.
func (h *Hub) latestFrameAge() (time.Duration, int64, bool) {
	if h.mailbox == nil {
		return 0, 0, false
	}
	f := h.mailbox.Latest()
	if f == nil || f.TS.IsZero() {
		return 0, 0, false
	}
	now := time.Now()
	if h.clock != nil {
		now = h.clock()
	}
	age := now.Sub(f.TS)
	if age < 0 {
		age = 0
	}
	return age, f.FrameID, true
}

func frameContentTS(f *live.LatestFrame) time.Time {
	if f == nil {
		return time.Time{}
	}
	if !f.ContentTS.IsZero() {
		return f.ContentTS
	}
	return f.TS
}

// ensureFreshFrameForTurn asks the connected host for an immediate frame when
// the latest cached frame is older than staleFrameRefreshThreshold (200ms) and
// waits up to staleFrameRefreshWait (250ms) for a fresh frame before Planner
// captures Step 0. If a pre-route RequestFrame is already in flight, reuses it
// instead of firing a redundant second RequestFrame. Returns true when a fresh
// frame is verified in h.mailbox.
func (h *Hub) ensureFreshFrameForTurn(ctx context.Context) bool {
	h.mu.RLock()
	hc := h.host
	h.mu.RUnlock()
	if hc == nil || h.mailbox == nil {
		return false
	}
	prevContentTS := frameContentTS(h.mailbox.Latest())
	age, minFrameID, hasFrame := h.latestFrameAge()
	if hasFrame && age <= staleFrameRefreshThreshold {
		return true
	}
	now := time.Now()
	if h.clock != nil {
		now = h.clock()
	}
	h.preRouteFrameMu.Lock()
	preSentAt := h.preRouteFrameSentAt
	preBaseID := h.preRouteFrameBaseID
	h.preRouteFrameMu.Unlock()
	if !preSentAt.IsZero() {
		elapsed := now.Sub(preSentAt)
		if elapsed >= 0 && elapsed < staleFrameRefreshWait && minFrameID <= preBaseID {
			rem := staleFrameRefreshWait - elapsed
			waitCtx, cancel := context.WithTimeout(ctx, rem)
			arrived := h.mailbox.WaitForFrameAfter(waitCtx, preBaseID, rem)
			cancel()
			if arrived != nil && arrived.FrameID > preBaseID {
				// Preserve AX controls when the refreshed frame is byte-identical
				// (ContentTS unchanged); only clear when pixels actually changed.
				pixelsChanged := prevContentTS.IsZero() || !frameContentTS(arrived).Equal(prevContentTS)
				if pixelsChanged && h.axControlsLastUpdatedAt().Before(preSentAt) {
					h.clearDesktopControls()
				}
				return true
			}
		}
	}

	waitDur := staleFrameRefreshWait
	if !hasFrame {
		minFrameID = 0
		waitDur = emptyFrameInitialWait
	}
	reqSentAt := now
	reqCtx, cancel := context.WithTimeout(ctx, waitDur)
	defer cancel()
	if err := h.RequestFrame(reqCtx); err != nil {
		return false
	}
	arrived := h.mailbox.WaitForFrameAfter(reqCtx, minFrameID, waitDur)
	if arrived == nil {
		return false
	}
	// Preserve AX controls on byte-identical refreshes (ContentTS unchanged);
	// clear stale pre-refresh controls only when pixels genuinely changed.
	pixelsChanged := prevContentTS.IsZero() || !frameContentTS(arrived).Equal(prevContentTS)
	if pixelsChanged && h.axControlsLastUpdatedAt().Before(reqSentAt) {
		h.clearDesktopControls()
	}
	return true
}

func (h *Hub) currentFrameInfo() actions.FrameInfo {
	snap := h.desktop.Snapshot()
	info := actions.FrameInfo{
		FrameID:       snap.FrameID,
		Width:         snap.Width,
		Height:        snap.Height,
		FocusedApp:    snap.FocusedApp,
		FocusedWindow: snap.FocusedWindow,
		AXRole:        snap.AXRole,
		TargetLabel:   snap.TargetLabel,
		DialogText:    snap.DialogText,
		Layer:         snap.Layer,
		SecureInput:   snap.SecureInput,
		DisplayTimeMs: snap.DisplayTimeMs,
		ChangedRect:   snap.ChangedRect,
		CaptureRegion: snap.CaptureRegion,
	}
	if f := h.mailbox.Latest(); f != nil {
		info.FrameID = f.FrameID
		if f.Width > 0 {
			info.Width = f.Width
		}
		if f.Height > 0 {
			info.Height = f.Height
		}
		info.JPEG = f.JPEG
		info.Decoded = f.Decoded
	}
	return info
}

// --- OS reactive events, safety yield/resume, pre-open hints & frame refresh ---

const maxOSEventQueueLen = 512

func (h *Hub) triggerPostProactiveFrameRefresh() {
	parent := h.hubCtx
	if parent == nil {
		parent = context.Background()
	}
	go func() {
		timer := time.NewTimer(250 * time.Millisecond)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-parent.Done():
			return
		}
		reqCtx, reqCancel := context.WithTimeout(parent, 500*time.Millisecond)
		defer reqCancel()
		_ = h.RequestFrame(reqCtx)
	}()
}

func (h *Hub) runOSEventWorker(ctx context.Context) {
	defer close(h.osEventDone)
	for {
		if ctx.Err() != nil {
			return
		}
		h.osEventMu.Lock()
		if h.osEventClosed {
			h.osEventQueue = nil
			h.osEventMu.Unlock()
			return
		}
		if len(h.osEventQueue) == 0 {
			h.osEventMu.Unlock()
			select {
			case <-ctx.Done():
				return
			case <-h.osEventWake:
				continue
			}
		}
		fn := h.osEventQueue[0]
		h.osEventQueue[0] = nil
		h.osEventQueue = h.osEventQueue[1:]
		if len(h.osEventQueue) == 0 {
			h.osEventQueue = h.osEventQueue[:0]
		}
		h.osEventMu.Unlock()
		if fn != nil {
			fn()
		}
	}
}

func (h *Hub) enqueueOSEvent(fn func()) {
	if h == nil || fn == nil {
		return
	}
	if h.osEventWake == nil {
		fn()
		return
	}
	h.osEventMu.Lock()
	if h.osEventClosed {
		h.osEventMu.Unlock()
		return
	}
	if len(h.osEventQueue) >= maxOSEventQueueLen {
		h.osEventQueue[0] = nil
		h.osEventQueue = h.osEventQueue[1:]
	}
	h.osEventQueue = append(h.osEventQueue, fn)
	h.osEventMu.Unlock()
	select {
	case h.osEventWake <- struct{}{}:
	default:
	}
}

var allowedOSReactivePayloadKeys = map[string]struct{}{
	"user_active": {}, "user_idle": {}, "idle_ms": {}, "composer_focused": {},
	"secure_input": {}, "screen_locked": {}, "epoch": {}, "app": {},
	"app_name": {}, "source_app": {}, "bundle_id": {}, "url_host": {},
	"denylisted": {}, "event": {}, "space_changed": {}, "notification": {},
	"role": {}, "label": {}, "summary": {}, "action": {},
	"window": {}, "ax_role": {}, "target_label": {},
	"x": {}, "y": {}, "w": {}, "h": {},
	"visible": {}, "present": {}, "dismissed": {}, "cleared": {},
	"frame_id": {}, "quad_mask": {}, "audio_output_active": {},
	"external_mic_active": {}, "user_speaking": {}, "change_count": {},
	"content_type": {}, "length_bucket": {}, "loaded": {}, "reason": {},
}

func (h *Hub) handleOSReactiveEvent(env map[string]any) {
	ev, ok := h.parseAndSanitizeOSReactiveEvent(env)
	if !ok {
		return
	}

	var (
		wsSeq   uint64
		idleSeq uint64
	)
	if ev.Source == "os:user_click_target" || ev.Kind == "os:user_click_target" {
		if !h.handleUserClickTargetEvent(ev) {
			return
		}
	} else if ev.Source == "os:workspace" {
		wsSeq = h.osWorkspaceSeq.Add(1)
		deny, _ := ev.Payload["denylisted"].(bool)
		h.setRecorderWorkspacePrivacy(deny)
		if deny {
			h.clearIdleDemoBaseline()
			h.clearDesktopControls()
			h.clearRouterFrameCache()
		}
		if h.sessionCtx != nil {
			appName, _ := ev.Payload["app_name"].(string)
			if appName == "" {
				appName, _ = ev.Payload["app"].(string)
			}
			bundleID, _ := ev.Payload["bundle_id"].(string)
			urlHost, _ := ev.Payload["url_host"].(string)
			h.sessionCtx.UpdateWorkspace(appName, bundleID, urlHost, deny)
		}
	} else if ev.Source == "os:user_idle" {
		idleSeq = h.osUserIdleSeq.Add(1)
		userActive, _ := ev.Payload["user_active"].(bool)
		composerFocused, _ := ev.Payload["composer_focused"].(bool)
		secureInput, _ := ev.Payload["secure_input"].(bool)
		screenLocked, _ := ev.Payload["screen_locked"].(bool)
		h.setRecorderUserIdlePrivacy(screenLocked, secureInput)
		if secureInput || screenLocked {
			h.clearRouterFrameCache()
		}
		if h.sessionCtx != nil {
			reason, _ := ev.Payload["reason"].(string)
			h.sessionCtx.UpdateUserActivityWithReason(userActive, composerFocused, secureInput, screenLocked, reason)
		}
		h.handleIdleDemoTransition(userActive, composerFocused, secureInput, screenLocked)
		reason, _ := ev.Payload["reason"].(string)
		pointerOnlyMove := userActive &&
			strings.EqualFold(strings.TrimSpace(reason), "mouse_move") &&
			!composerFocused && !secureInput && !screenLocked
		if (userActive && !pointerOnlyMove) || composerFocused || secureInput || screenLocked {
			h.CancelBackgroundWatcher("user_busy")
		}
		if (!userActive || pointerOnlyMove) && !composerFocused && !secureInput && !screenLocked {
			h.touchCanvasStageWatcherActivity()
			h.notifyCanvasStageWatcher()
		}
	} else if ev.Source == "os:notification_banner" && h.sessionCtx != nil {
		if isBannerDismissed(ev.Payload) {
			h.sessionCtx.UpdateBanner("")
		} else {
			bx, okX := ev.Payload["x"].(int)
			by, okY := ev.Payload["y"].(int)
			bw, okW := ev.Payload["w"].(int)
			bh, okH := ev.Payload["h"].(int)
			if okX && okY && okW && okH {
				h.sessionCtx.UpdateBanner(fmt.Sprintf("(%d,%d,%d,%d)", bx, by, bw, bh))
			} else if srcApp, _ := ev.Payload["source_app"].(string); srcApp != "" {
				h.sessionCtx.UpdateBanner(srcApp)
			} else {
				h.sessionCtx.UpdateBanner("top-right")
			}
		}
	}

	h.mu.RLock()
	sess := h.session
	h.mu.RUnlock()
	hasActiveGoal := sess != nil && sess.Funnel() != nil && sess.Funnel().HasActiveGoal()

	h.auditHighSignalOSEvent(ev, hasActiveGoal)
	h.recordEvent("os_reactive_event", map[string]any{
		"source":   ev.Source,
		"kind":     ev.Kind,
		"priority": ev.Priority,
		"payload":  ev.Payload,
	})

	h.axSnapMu.RLock()
	hook := h.onOSReactiveEvent
	h.axSnapMu.RUnlock()
	if sess != nil {
		h.enqueueOSEvent(func() {
			superseded := (wsSeq != 0 && h.osWorkspaceSeq.Load() != wsSeq) ||
				(idleSeq != 0 && h.osUserIdleSeq.Load() != idleSeq)
			if !superseded {
				sess.NotifyOSReactiveEvent(ev)
			}
		})
	}
	if hook != nil {
		go hook(ev)
	}
}

func (h *Hub) parseAndSanitizeOSReactiveEvent(env map[string]any) (live.OSReactiveEvent, bool) {
	source := strings.ToLower(sanitizeAXToken(firstStr(env, "source"), 48))
	if source == "" {
		return live.OSReactiveEvent{}, false
	}
	kind := strings.ToLower(sanitizeAXToken(firstStr(env, "kind"), 32))
	dedupeKey := sanitizeAXToken(firstStr(env, "dedupe_key"), 96)
	priority, _ := jsonInt(env["priority"])
	if priority < 0 {
		priority = 0
	} else if priority > 100 {
		priority = 100
	}
	var tsMs int64
	switch v := env["ts_ms"].(type) {
	case float64:
		if !math.IsNaN(v) && !math.IsInf(v, 0) && v > 0 {
			tsMs = int64(v)
		}
	case int64:
		if v > 0 {
			tsMs = v
		}
	}
	if tsMs <= 0 {
		tsMs = h.clock().UnixMilli()
	}

	var payload map[string]any
	if rawPayload, ok := env["payload"].(map[string]any); ok && len(rawPayload) > 0 {
		payload = sanitizeOSReactivePayload(rawPayload)
	}

	return live.OSReactiveEvent{
		Source:    source,
		Kind:      kind,
		Priority:  priority,
		DedupeKey: dedupeKey,
		Payload:   payload,
		TSMs:      tsMs,
	}, true
}

func sanitizeOSReactivePayload(raw map[string]any) map[string]any {
	if len(raw) == 0 {
		return nil
	}
	out := make(map[string]any, min(len(raw), 16))
	for k, v := range raw {
		if len(out) >= 16 {
			break
		}
		lk := strings.ToLower(strings.TrimSpace(k))
		if _, allowed := allowedOSReactivePayloadKeys[lk]; !allowed {
			continue
		}
		switch val := v.(type) {
		case bool:
			out[lk] = val
		case float64:
			if math.IsNaN(val) || math.IsInf(val, 0) {
				continue
			}
			iv := int(math.Round(val))
			switch lk {
			case "x", "y", "w", "h":
				out[lk] = clampCoord(iv)
			default:
				out[lk] = iv
			}
		case int:
			switch lk {
			case "x", "y", "w", "h":
				out[lk] = clampCoord(val)
			default:
				out[lk] = val
			}
		case int64:
			out[lk] = val
		case string:
			if lk == "url_host" {
				if host := sanitizeOSURLHost(val); host != "" {
					out[lk] = host
				}
				continue
			}
			maxLen := 96
			if lk == "label" || lk == "target_label" || lk == "summary" {
				maxLen = 120
			}
			if clean := sanitizeAXToken(val, maxLen); clean != "" {
				out[lk] = clean
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func sanitizeOSURLHost(raw string) string {
	s := sanitizeAXToken(raw, 128)
	if s == "" {
		return ""
	}
	if idx := strings.Index(s, "://"); idx >= 0 {
		s = s[idx+3:]
	}
	if idx := strings.IndexAny(s, "/?#"); idx >= 0 {
		s = s[:idx]
	}
	if at := strings.LastIndexByte(s, '@'); at >= 0 {
		s = s[at+1:]
	}
	s = strings.TrimSpace(strings.ToLower(s))
	if len(s) > 96 {
		s = s[:96]
	}
	return s
}

func (h *Hub) auditHighSignalOSEvent(ev live.OSReactiveEvent, hasActiveGoal bool) {
	var transition string
	switch ev.Source {
	case "os:workspace":
		if deny, _ := ev.Payload["denylisted"].(bool); deny {
			transition = "denylisted_pause"
		}
	case "os:notification_banner":
		if !isBannerDismissed(ev.Payload) {
			transition = "obstacle_banner"
		}
	case "os:user_idle":
		userActive, _ := ev.Payload["user_active"].(bool)
		composerFocused, _ := ev.Payload["composer_focused"].(bool)
		secureInput, _ := ev.Payload["secure_input"].(bool)
		screenLocked, _ := ev.Payload["screen_locked"].(bool)
		if hasActiveGoal && !userActive && !composerFocused && !secureInput && !screenLocked {
			transition = "user_idle_flush"
		}
	default:
		if ev.Kind == "obstacle" {
			transition = "obstacle_detected"
		}
	}
	if transition == "" {
		return
	}
	log.Printf(
		"[adk-computer-use] os_reactive_event (%s src=%s kind=%s prio=%d)",
		transition,
		ev.Source,
		ev.Kind,
		ev.Priority,
	)
	detail := map[string]any{
		"source":     ev.Source,
		"kind":       ev.Kind,
		"priority":   ev.Priority,
		"transition": transition,
	}
	if ev.DedupeKey != "" {
		detail["dedupe_key"] = ev.DedupeKey
	}
	if app, _ := ev.Payload["app_name"].(string); app != "" {
		detail["app_name"] = app
	} else if app, _ := ev.Payload["app"].(string); app != "" {
		detail["app_name"] = app
	}
	_, _ = h.store.RecordAudit(
		"os_reactive_event",
		fmt.Sprintf("os_reactive_event %s (%s)", transition, ev.Source),
		detail,
	)
}

func (h *Hub) isHostSafetyPaused() bool {
	h.mu.RLock()
	st := h.hostSafetyState
	h.mu.RUnlock()
	return st == "yielded" || st == "stopped"
}

func (h *Hub) isHostSafetyYielded() bool {
	h.mu.RLock()
	st := h.hostSafetyState
	h.mu.RUnlock()
	return st == "yielded"
}

func (h *Hub) emitAssistantTranscript(text string) {
	clean := strings.TrimSpace(text)
	if h == nil || clean == "" {
		return
	}
	if h.sessionCtx != nil {
		var turnSeq uint64
		h.mu.RLock()
		sess := h.session
		h.mu.RUnlock()
		if sess != nil {
			turnSeq = sess.TurnSeq()
		}
		h.sessionCtx.RecordTurn("computer_use", "proactive", clean, turnSeq)
	}
	log.Printf("[adk-computer-use] transcript (computer_use): %q", truncateLog(clean, 100))
	h.broadcastAll(map[string]any{
		"type":  "transcript",
		"role":  "computer_use",
		"text":  clean,
		"final": true,
	})
}

func (h *Hub) handleUserYield(reason string) {
	if reason == "" {
		reason = "user_yielded"
	}
	log.Printf("[adk-computer-use] user_yield (reason=%s)", reason)
	h.sttShadowGen.Add(1)

	// Preserve passive mouse-move zero-mutation fencing before arming soft pause;
	// for mutated turns or deliberate takeovers, arm HoldMutations BEFORE flipping
	// hostSafetyState="yielded" so no concurrent Execute slips into SendAction.
	hasPendingConfirm := h.hasPendingConfirm()
	softYieldPassiveMouse := reason == "mouse_move" &&
		!hasPendingConfirm &&
		h.planner != nil &&
		h.planner.TrySoftFenceZeroMutationTurn()
	var (
		softYieldSeq uint64
		softPaused   bool
	)
	if !hasPendingConfirm && !softYieldPassiveMouse {
		if turnGen, ok := h.activeTurnForSoftYield(); ok {
			softYieldSeq = h.beginSoftYieldPause(turnGen, reason)
			softPaused = softYieldSeq != 0
		}
	}

	h.mu.Lock()
	if h.hostSafetyState == "stopped" {
		h.mu.Unlock()
		if softPaused {
			h.clearSoftYieldHoldForSeq(softYieldSeq)
		}
		return
	}
	h.hostSafetyState = "yielded"
	if h.session != nil || h.isDirectVoiceListening() || h.mode == "acting" {
		h.mode = "paused"
	}
	h.mu.Unlock()

	if hasPendingConfirm || h.hasPendingConfirm() {
		h.clearSoftYieldHold()
		if h.controller != nil {
			h.controller.CancelAll("user_yielded")
		}
		if h.executor != nil {
			h.executor.Cancel("user_yielded", actions.PreservePendingConfirms)
		}
	} else if softYieldPassiveMouse {
		if h.controller != nil {
			h.controller.CancelAll("user_yielded")
		}
		if h.executor != nil {
			h.executor.Cancel("user_yielded", actions.PreservePendingConfirms)
		}
		log.Printf(
			"[adk-computer-use] user_yield soft (reason=%s, zero_mutation_turn=true; OS mutations fenced)",
			reason,
		)
	} else if softPaused {
		if h.controller != nil {
			h.controller.CancelAll("user_yielded")
		}
		if !h.isHostSafetyYielded() {
			h.clearSoftYieldHoldForSeq(softYieldSeq)
		}
	} else {
		h.interrupt("user_yielded", scopePreserveConfirms)
	}
	h.touchCanvasStageWatcherActivity()
	h.broadcastState()
	h.broadcastAll(map[string]any{
		"type":   "safety_state",
		"state":  "yielded",
		"reason": reason,
	})
}

// maybeAutoResumeYieldedHost auto-resumes a host whose safety state is "yielded"
// when the user issues a new explicit voice or text turn. It NEVER auto-resumes
// a host that was explicitly emergency-stopped ("stopped", e.g. Esc x2).
func (h *Hub) maybeAutoResumeYieldedHost() {
	h.clearSoftYieldHold()
	h.mu.Lock()
	if h.hostSafetyState != "yielded" {
		h.mu.Unlock()
		return
	}
	h.hostSafetyState = "active"
	if h.mode == "paused" {
		h.mode = "observing"
	}
	hc := h.host
	h.mu.Unlock()
	h.notifyCanvasStageWatcher()

	if hc != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = hc.sendJSON(ctx, map[string]any{"type": "resume"})
		cancel()
	}
	h.broadcastState()
}

func isBannerDismissed(payload map[string]any) bool {
	if dismissed, _ := payload["dismissed"].(bool); dismissed {
		return true
	}
	if cleared, _ := payload["cleared"].(bool); cleared {
		return true
	}
	if present, ok := payload["present"].(bool); ok && !present {
		return true
	}
	return false
}

var preOpenAllowedApps = map[string]string{
	"safari": "Safari", "chrome": "Google Chrome", "google chrome": "Google Chrome",
	"firefox": "Firefox", "arc": "Arc", "calculator": "Calculator",
	"calendar": "Calendar", "notes": "Notes", "finder": "Finder",
	"maps": "Maps", "music": "Music", "messages": "Messages",
	"mail": "Mail", "slack": "Slack", "spotify": "Spotify",
	"preview": "Preview", "textedit": "TextEdit", "reminders": "Reminders",
	"clock": "Clock", "weather": "Weather", "photos": "Photos",
	"settings": "System Settings", "system settings": "System Settings",
}

func preOpenHintEnabledFromValue(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

func (h *Hub) preOpenHintEnabled() bool {
	var ov *string
	if h != nil {
		ov = h.preOpenHintOverride
	}
	return preOpenHintEnabledFromValue(hubEnvOrOverride(ov, "ADK_COMPUTER_USE_PREOPEN_HINT"))
}

func (h *Hub) handlePreOpenHint(ctx context.Context, hc *hostConn, env map[string]any) {
	if hc == nil || !h.preOpenHintEnabled() || h.isPrivacyPaused() {
		return
	}
	rawApp := strings.TrimSpace(firstStr(env, "app", "app_name", "name"))
	if rawApp == "" || strings.ContainsAny(rawApp, "/\\;\r\n\t|&$`") {
		return
	}
	canonical, ok := preOpenAllowedApps[strings.ToLower(rawApp)]
	if !ok {
		return
	}

	now := h.clock()
	h.preOpenMu.Lock()
	if !h.lastPreOpenAt.IsZero() && now.Sub(h.lastPreOpenAt) < 3*time.Second {
		h.preOpenMu.Unlock()
		return
	}
	h.lastPreOpenAt = now
	h.preOpenMu.Unlock()

	_, _ = h.store.RecordAudit("preopen_hint", fmt.Sprintf("speculative pre-open %s", canonical), map[string]any{
		"app":    canonical,
		"source": "local_speech_fastpath",
	})
	h.recordEvent("preopen_hint", map[string]any{
		"app":    canonical,
		"source": "local_speech_fastpath",
	})
	go func() {
		execCtx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		defer cancel()
		_ = h.runFastpathAction(execCtx, protocol.ActionCommand{
			Kind: protocol.ActionOpenApp,
			Args: map[string]any{"app": canonical},
		}, "preopen:"+canonical)
	}()
}

func (h *Hub) handleLiveInterrupted() {
	if h.UseFastHandsMode() {
		h.ResetPartialPreserveConsumed()
	} else {
		h.resetSpeculativePartial(false)
	}
	h.broadcastAll(map[string]any{"type": "interrupted"})
}
