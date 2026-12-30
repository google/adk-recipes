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
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/google/adk-recipes/core/go/computer-use/internal/fastpath"
	"github.com/google/adk-recipes/core/go/computer-use/internal/live"
)

const (
	maxObserverWSReadBytes = 64 * 1024
)

const (
	observerSendQueueCap = 64
	observerWriteTimeout = 2 * time.Second
)

type observerClient struct {
	conn      *websocket.Conn
	mu        sync.Mutex
	sendCh    chan []byte
	closeOnce sync.Once
	closed    chan struct{}
	hub       *Hub
}

func newObserverClient(hub *Hub, conn *websocket.Conn) *observerClient {
	c := &observerClient{
		conn:   conn,
		sendCh: make(chan []byte, observerSendQueueCap),
		closed: make(chan struct{}),
		hub:    hub,
	}
	go c.writeLoop()
	return c
}

func (c *observerClient) writeLoop() {
	defer c.closeWithStatus(websocket.StatusNormalClosure, "")
	for {
		select {
		case <-c.closed:
			return
		case raw := <-c.sendCh:
			c.mu.Lock()
			wctx, cancel := context.WithTimeout(context.Background(), observerWriteTimeout)
			err := c.conn.Write(wctx, websocket.MessageText, raw)
			cancel()
			c.mu.Unlock()
			if err != nil {
				c.closeWithStatus(websocket.StatusPolicyViolation, "slow observer write timeout")
				return
			}
		}
	}
}

func (c *observerClient) closeWithStatus(code websocket.StatusCode, reason string) {
	c.closeOnce.Do(func() {
		close(c.closed)
		if c.hub != nil {
			c.hub.mu.Lock()
			delete(c.hub.observers, c)
			c.hub.mu.Unlock()
		}
		_ = c.conn.Close(code, reason)
	})
}

func (c *observerClient) enqueueRaw(raw []byte) bool {
	if len(raw) == 0 {
		return true
	}
	select {
	case <-c.closed:
		return false
	default:
	}
	select {
	case c.sendCh <- raw:
		return true
	case <-c.closed:
		return false
	default:
		// Slow observer queue overflow: evict and close without blocking caller.
		go c.closeWithStatus(websocket.StatusPolicyViolation, "slow observer overflow")
		return false
	}
}

func (c *observerClient) sendJSON(_ context.Context, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if !c.enqueueRaw(raw) {
		return errors.New("observer closed or slow")
	}
	return nil
}

func (h *Hub) handleObserverWS(w http.ResponseWriter, r *http.Request) {
	if status, msg := h.checkAdminAuth(r); status != 0 {
		writeError(w, status, msg)
		return
	}
	originPatterns := []string{r.Host}
	if strings.TrimSpace(r.Host) == "" {
		originPatterns = []string{"127.0.0.1:*", "localhost:*", "[::1]:*"}
	}
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		OriginPatterns: originPatterns,
	})
	if err != nil {
		return
	}
	conn.SetReadLimit(maxObserverWSReadBytes)

	client := newObserverClient(h, conn)
	defer client.closeWithStatus(websocket.StatusNormalClosure, "")

	h.mu.Lock()
	if h.hubCtx == nil || h.hubCtx.Err() == nil {
		h.observers[client] = struct{}{}
	}
	sessionActive := h.session != nil || h.isDirectVoiceListening()
	hostConnected := h.host != nil
	hostName := ""
	if h.host != nil {
		hostName = h.host.name
	}
	h.mu.Unlock()

	settings := h.currentSettings()
	wakeMode, wakeWord, wakeAwake := h.wakeHUDState()
	_ = client.sendJSON(r.Context(), map[string]any{
		"type":           "ready",
		"settings":       settings,
		"backend_info":   live.ResolveBackendInfo(settings),
		"session_active": sessionActive,
		"host_connected": hostConnected,
		"host_name":      hostName,
		"wake_mode":      wakeMode,
		"wake_word":      wakeWord,
		"wake_awake":     wakeAwake,
		"overlays":       h.overlays.Snapshot(),
	})

	for {
		msgType, data, err := conn.Read(r.Context())
		if err != nil {
			return
		}
		if msgType != websocket.MessageText {
			_ = client.sendJSON(r.Context(), map[string]any{
				"type":    "error",
				"message": "binary frames are not allowed on observer /ws",
			})
			continue
		}
		var frame struct {
			Type          string   `json:"type"`
			Reason        string   `json:"reason"`
			IDs           []string `json:"ids"`
			IncludePinned bool     `json:"include_pinned"`
		}
		if err := json.Unmarshal(data, &frame); err != nil {
			_ = client.sendJSON(r.Context(), map[string]any{
				"type":    "error",
				"message": "invalid JSON frame",
			})
			continue
		}

		// Observer /ws allows ONLY stop, dismiss_overlay, clear_overlays, and ping.
		switch frame.Type {
		case "ping":
			_ = client.sendJSON(r.Context(), map[string]any{"type": "pong"})

		case "stop":
			reason := frame.Reason
			if reason == "" {
				reason = "observer_stop"
			}
			h.StopAll(reason)

		case "dismiss_overlay":
			if len(frame.IDs) > 0 {
				h.overlays.Clear(frame.IDs, true)
				h.broadcastOverlays()
			}

		case "clear_overlays":
			h.overlays.Clear(nil, frame.IncludePinned)
			h.broadcastOverlays()

		default:
			// Strictly reject prompts, actions, and non-physical confirmations on /ws!
			_ = client.sendJSON(r.Context(), map[string]any{
				"type":    "error",
				"message": fmt.Sprintf("command %q is forbidden on observer /ws; use authenticated /host", frame.Type),
			})
		}
	}
}

func (h *Hub) clearUnpinnedOverlays() {
	if h == nil || h.overlays == nil {
		return
	}
	if h.overlays.Clear(nil, false) > 0 {
		h.broadcastOverlays()
	}
}

func (h *Hub) emitDecisionsTelemetry(
	hit fastpath.Result,
	rawText string,
	ok bool,
	status string,
	started time.Time,
	extra map[string]any,
) {
	latencyMs := float64(time.Since(started).Microseconds()) / 1000.0
	toast := ""
	if ok {
		toast = fmt.Sprintf("Quick action · %.0f ms", latencyMs)
	}
	src := "decisions_router"
	if s, okSrc := extra["source"].(string); okSrc && s != "" {
		src = s
	}
	frame := map[string]any{
		"type":       "fastpath",
		"kind":       string(hit.Kind),
		"label":      hit.Label,
		"text":       rawText,
		"ok":         ok,
		"status":     status,
		"latency_ms": latencyMs,
		"latency_s":  float64(int64(latencyMs+0.5)) / 1000.0,
		"toast":      toast,
		"source":     src,
	}
	if qa, okQA := extra["quick_action"].(string); okQA && qa != "" {
		frame["quick_action"] = qa
	}
	if conf, okConf := extra["confidence"].(float64); okConf {
		frame["confidence"] = conf
	}
	if ok {
		h.recordUserTurnCompleted()
		if hit.Kind != fastpath.KindStop {
			h.refreshWakeWindowIfActive()
		}
	}
	h.broadcastAll(frame)
	if ok {
		reply := "Done."
		if tgt, okT := extra["target"].(string); okT && strings.TrimSpace(tgt) != "" {
			reply = fmt.Sprintf("Clicked %s.", strings.TrimSpace(tgt))
		} else if lbl := strings.TrimSpace(hit.Label); lbl != "" {
			reply = lbl + "."
		}
		h.recordComputerUseTranscript()
		h.broadcastAll(map[string]any{
			"type":  "transcript",
			"role":  "computer_use",
			"text":  reply,
			"final": true,
		})
	}

	detail := map[string]any{
		"kind":       string(hit.Kind),
		"label":      hit.Label,
		"status":     status,
		"ok":         ok,
		"latency_ms": latencyMs,
		"toast":      toast,
	}
	for k, v := range extra {
		if v != nil && v != "" {
			detail[k] = v
		}
	}
	_, _ = h.store.RecordAudit("fastpath", fmt.Sprintf("quick action %s (%s)", hit.Label, status), detail)
	if h.sessionCtx != nil {
		actKind := string(hit.Action.Kind)
		if actKind == "" {
			actKind = string(hit.Kind)
		}
		errStr, _ := extra["error"].(string)
		h.sessionCtx.RecordAction(live.ContextAction{
			Kind:      actKind,
			Summary:   hit.Label,
			OK:        ok,
			Status:    status,
			Error:     errStr,
			Source:    "fastpath",
			LatencyMs: latencyMs,
			At:        h.clock(),
		})
	}
}

func (h *Hub) emitFastpathTelemetry(
	hit fastpath.Result,
	rawText string,
	ok bool,
	status string,
	started time.Time,
	extra map[string]any,
) {
	if ok && h.utteranceGate != nil && strings.TrimSpace(hit.Label) != "" {
		h.utteranceGate.NoteAssistantReply(hit.Label)
	}
	latencyMs := float64(time.Since(started).Microseconds()) / 1000.0
	ev := map[string]any{
		"type":       "fastpath",
		"kind":       string(hit.Kind),
		"label":      hit.Label,
		"text":       rawText,
		"ok":         ok,
		"status":     status,
		"latency_ms": latencyMs,
		"latency_s":  float64(int64(latencyMs+0.5)) / 1000.0,
	}
	if src, _ := extra["source"].(string); src != "" {
		ev["source"] = src
	}
	if ok {
		h.recordUserTurnCompleted()
		if hit.Kind != fastpath.KindStop {
			h.refreshWakeWindowIfActive()
		}
	}
	h.broadcastAll(ev)
	detail := map[string]any{
		"kind":       string(hit.Kind),
		"label":      hit.Label,
		"status":     status,
		"ok":         ok,
		"latency_ms": latencyMs,
	}
	for k, v := range extra {
		if v != nil && v != "" {
			detail[k] = v
		}
	}
	_, _ = h.store.RecordAudit("fastpath", fmt.Sprintf("fastpath %s (%s)", hit.Label, status), detail)
	if h.sessionCtx != nil {
		actKind := string(hit.Action.Kind)
		if actKind == "" {
			actKind = string(hit.Kind)
		}
		errStr, _ := extra["error"].(string)
		h.sessionCtx.RecordAction(live.ContextAction{
			Kind:      actKind,
			Summary:   hit.Label,
			OK:        ok,
			Status:    status,
			Error:     errStr,
			Source:    "fastpath",
			LatencyMs: latencyMs,
			At:        h.clock(),
		})
	}
}

func (h *Hub) broadcastStateWithThinking(thinking bool) {
	h.mu.RLock()
	sessionActive := h.session != nil || h.isDirectVoiceListening()
	hostConnected := h.host != nil
	hostName := ""
	if h.host != nil {
		hostName = h.host.name
	}
	mode := h.mode
	h.mu.RUnlock()

	softYieldActive := h.isSoftYieldActive()
	wakeMode, wakeWord, wakeAwake := h.wakeHUDState()
	h.broadcastAll(map[string]any{
		"type":              "state",
		"session_active":    sessionActive,
		"host_connected":    hostConnected,
		"host_name":         hostName,
		"mode":              mode,
		"soft_yield_active": softYieldActive,
		"thinking":          thinking,
		"wake_mode":         wakeMode,
		"wake_word":         wakeWord,
		"wake_awake":        wakeAwake,
	})
}

func (h *Hub) broadcastState() {
	h.mu.RLock()
	sessionActive := h.session != nil || h.isDirectVoiceListening()
	hostConnected := h.host != nil
	hostName := ""
	if h.host != nil {
		hostName = h.host.name
	}
	mode := h.mode
	h.mu.RUnlock()

	softYieldActive := h.isSoftYieldActive()
	wakeMode, wakeWord, wakeAwake := h.wakeHUDState()
	h.broadcastAll(map[string]any{
		"type":              "state",
		"session_active":    sessionActive,
		"host_connected":    hostConnected,
		"host_name":         hostName,
		"mode":              mode,
		"soft_yield_active": softYieldActive,
		"wake_mode":         wakeMode,
		"wake_word":         wakeWord,
		"wake_awake":        wakeAwake,
	})
}

func (h *Hub) broadcastOverlays() {
	snap := h.overlays.Snapshot()
	frame := map[string]any{
		"type":     "overlay",
		"snapshot": snap,
	}
	h.broadcastObservers(frame)
	h.sendHostJSON(map[string]any{
		"type":    "overlay",
		"payload": map[string]any{"type": "snapshot", "snapshot": snap},
	})
}

func (h *Hub) broadcastAll(frame map[string]any) {
	h.broadcastObservers(frame)
	switch t, _ := frame["type"].(string); t {
	case "transcript",
		"fastpath",
		"reactive_funnel",
		"error",
		"safety",
		"safety_resolved",
		"interrupted",
		"ambient_ignored",
		"stt_corrected":
		h.recordEvent(t, frame)
		h.sendHostJSON(frame)
	case "settings", "state", "session_timer", "memory_proposal", "clip_saved", "safety_state", "status_pulse":
		h.sendHostJSON(frame)
	}
}

const hiccupDedupeWindow = 5 * time.Second

// emitFriendlyHiccupNotice translates a technical error into a calm,
// human-friendly 1-line transcript message (never leaking raw URLs or proto
// paths) and displays a short auto-fading overlay banner if one is not already
// visible. Duplicate messages within 5s are suppressed so one failure never
// spams transcript + error + OnClose. It intentionally preserves any active
// Live session and Funnel goal.
func (h *Hub) emitFriendlyHiccupNotice(err error, bannerTTLS float64) string {
	friendly, _ := h.emitFriendlyHiccupNoticeDeduped(err, bannerTTLS)
	return friendly
}

func (h *Hub) emitFriendlyHiccupNoticeDeduped(err error, bannerTTLS float64) (string, bool) {
	friendly := strings.TrimSpace(live.FriendlyHiccupMessage(err))
	if friendly == "" {
		friendly = "Paused after a temporary hiccup — say 'continue' to pick up where I left off."
	}
	now := h.clock()
	h.hiccupMu.Lock()
	if friendly == h.lastHiccupMsg && !h.lastHiccupAt.IsZero() && now.Sub(h.lastHiccupAt) < hiccupDedupeWindow {
		h.hiccupMu.Unlock()
		return friendly, false
	}
	h.lastHiccupMsg = friendly
	h.lastHiccupAt = now
	h.hiccupMu.Unlock()

	h.recordComputerUseTranscript()
	h.broadcastAll(map[string]any{
		"type":  "transcript",
		"role":  "computer_use",
		"text":  friendly,
		"final": true,
	})
	if h.overlays != nil && bannerTTLS > 0 {
		if snap := h.overlays.Snapshot(); snap.Banner == nil {
			h.overlays.ShowText(friendly, "#fef3c7", "rgba(30, 41, 59, 0.92)", bannerTTLS)
			h.broadcastOverlays()
		}
	}
	return friendly, true
}

func (h *Hub) broadcastObservers(frame any) {
	h.mu.RLock()
	if len(h.observers) == 0 {
		h.mu.RUnlock()
		return
	}
	obs := make([]*observerClient, 0, len(h.observers))
	for c := range h.observers {
		obs = append(obs, c)
	}
	h.mu.RUnlock()

	raw, err := json.Marshal(frame)
	if err != nil {
		return
	}
	for _, c := range obs {
		c.enqueueRaw(raw)
	}
}
