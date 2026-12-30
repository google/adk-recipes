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
	"io/fs"
	"log"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/coder/websocket"

	"github.com/google/adk-recipes/core/go/computer-use/internal/live"
	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/core/go/computer-use/internal/recorder"
	"github.com/google/adk-recipes/core/go/computer-use/internal/safety"
	"github.com/google/adk-recipes/core/go/computer-use/internal/store"
)

const (
	maxJSONRequestBodyBytes = 256 * 1024
	maxRunTextBytes         = 4096
	defaultRunTimeoutS      = 90
	minRunTimeoutS          = 5
	maxRunTimeoutS          = 300
)

// ErrNoHostConnected is returned when a desktop command is requested without a
// connected paired host.
var ErrNoHostConnected = errors.New("no host connected")

// RunCommandOptions configures a synchronous Hub.RunTextCommand call.
type RunCommandOptions struct {
	PointOnly bool
	DryRun    bool
}

// Handler returns the HTTP handler serving embedded UI, REST APIs, and WebSockets.
func (h *Hub) Handler() http.Handler {
	mux := http.NewServeMux()

	// WebSocket endpoints.
	mux.HandleFunc("GET /ws", h.handleObserverWS)
	mux.HandleFunc("GET /host", h.handleHostWS)
	mux.HandleFunc("GET /frames", h.handleFramesWS)

	// REST API endpoints.
	mux.HandleFunc("GET /api/settings", h.handleGetSettings)
	mux.HandleFunc("PATCH /api/settings", h.handlePatchSettings)
	mux.HandleFunc("PUT /api/settings", h.handlePatchSettings)
	mux.HandleFunc("PUT /api/settings/api-key", h.handlePutAPIKey)
	mux.HandleFunc("DELETE /api/settings/api-key", h.handleDeleteAPIKey)
	mux.HandleFunc("GET /api/status", h.handleGetStatus)
	mux.HandleFunc("GET /api/memory", h.handleListMemory)
	mux.HandleFunc("POST /api/memory/{id}/approve", h.handleApproveMemory)
	mux.HandleFunc("DELETE /api/memory/{id}", h.handleDeleteMemory)
	mux.HandleFunc("POST /api/memory/reset", h.handleResetMemory)
	mux.HandleFunc("GET /api/memory/file", h.handleGetMemoryFile)
	mux.HandleFunc("PUT /api/memory/file", h.handlePutMemoryFile)
	mux.HandleFunc("GET /api/app-notes", h.handleGetAppNotes)
	mux.HandleFunc("POST /api/app-notes", h.handleSaveAppNote)
	mux.HandleFunc("DELETE /api/app-notes", h.handleDeleteAppNote)
	mux.HandleFunc("DELETE /api/app-notes/{bundle_id}", h.handleDeleteAppNote)
	mux.HandleFunc("GET /api/audit", h.handleListAudit)
	mux.HandleFunc("GET /api/sessions", h.handleListSessions)
	mux.HandleFunc("GET /api/sessions/{id}", h.handleGetSessionDetail)
	mux.HandleFunc("GET /api/overlays", h.handleGetOverlays)
	mux.HandleFunc("GET /api/frame/latest", h.handleGetLatestFrame)
	mux.HandleFunc("POST /api/run", h.handleRunCommand)
	mux.HandleFunc("POST /api/stop", h.handleStop)

	// Pairing & paired hosts endpoints.
	mux.HandleFunc("POST /api/pair/start", h.handlePairStart)
	mux.HandleFunc("GET /api/pair/poll/{id}", h.handlePairPoll)
	mux.HandleFunc("GET /api/pair/status", h.handlePairStatus)
	mux.HandleFunc("POST /api/pair/approve", h.handlePairApprove)
	mux.HandleFunc("GET /api/hosts", h.handleListHosts)
	mux.HandleFunc("DELETE /api/hosts/{id}", h.handleDeleteHost)

	// Embedded static UI with strict CSP headers.
	mux.HandleFunc("GET /", h.handleUI)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isLoopbackHostHeader(r.Host) {
			writeError(w, http.StatusForbidden, "forbidden host header")
			return
		}
		cleanPath := path.Clean(r.URL.Path)
		if strings.HasPrefix(r.URL.Path, "/api/") || strings.HasPrefix(cleanPath, "/api/") {
			if isMutatingMethod(r.Method) {
				ct := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Type")))
				if r.Method == http.MethodPost && (r.URL.Path == "/api/stop" || cleanPath == "/api/stop") {
					// L1: require application/json Content-Type OR an absent/loopback Origin header.
					if !strings.HasPrefix(ct, "application/json") && !isAbsentOrLoopbackOrigin(r.Header.Get("Origin")) {
						writeError(w, http.StatusForbidden, "forbidden origin")
						return
					}
				} else if !strings.HasPrefix(ct, "application/json") {
					writeError(w, http.StatusUnsupportedMediaType, "Content-Type must be application/json")
					return
				}
			}
			if isHeaderOnlyAdminRoute(r.Method, r.URL.Path) {
				if status, msg := h.checkAdminHeaderAuth(r); status != 0 {
					writeError(w, status, msg)
					return
				}
			} else if isProtectedAdminRoute(r.Method, r.URL.Path) {
				if status, msg := h.checkAdminAuth(r); status != 0 {
					writeError(w, status, msg)
					return
				}
			}
		}
		mux.ServeHTTP(w, r)
	})
}

func (h *Hub) handleUI(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Security-Policy", StrictCSP)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")

	clean := path.Clean("/" + r.URL.Path)
	if clean == "/" {
		clean = "/index.html"
	}
	target := strings.TrimPrefix(clean, "/")
	data, err := fs.ReadFile(h.uiFS, target)
	if err != nil {
		http.NotFound(w, r)
		return
	}

	switch path.Ext(target) {
	case ".html":
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		h.mu.RLock()
		tok := h.adminToken
		disableCookie := h.disableUICookie
		h.mu.RUnlock()
		if tok != "" && !disableCookie {
			http.SetCookie(w, &http.Cookie{
				Name:     adminCookieName(r),
				Value:    tok,
				Path:     "/",
				HttpOnly: true,
				SameSite: http.SameSiteStrictMode,
			})
		}
	case ".js":
		w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
	case ".css":
		w.Header().Set("Content-Type", "text/css; charset=utf-8")
	case ".svg":
		w.Header().Set("Content-Type", "image/svg+xml")
	case ".json":
		w.Header().Set("Content-Type", "application/json")
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"error": msg})
}

func decodeJSONBody(r *http.Request, dst any) error {
	defer func() { _ = r.Body.Close() }()
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, maxJSONRequestBodyBytes))
	return dec.Decode(dst)
}

type settingsResponse struct {
	protocol.Settings
	BackendInfo protocol.BackendInfo `json:"backend_info"`
}

func (h *Hub) handleGetSettings(w http.ResponseWriter, _ *http.Request) {
	st, err := h.store.GetSettings()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	st = applySettingsEnvOverrides(st)
	writeJSON(w, http.StatusOK, settingsResponse{
		Settings:    st,
		BackendInfo: live.ResolveBackendInfo(st),
	})
}

func (h *Hub) handlePatchSettings(w http.ResponseWriter, r *http.Request) {
	var patch map[string]any
	if err := decodeJSONBody(r, &patch); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	prevSettings := h.currentSettings()
	updated, err := h.store.UpdateSettings(patch)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	updated = applySettingsEnvOverrides(updated)
	h.overlays.SetTextStyle(&updated.TextFg, &updated.TextBg)
	h.safety.ApplyPolicy(safety.Policy{
		Mode:          updated.SafetyMode,
		ChecksEnabled: updated.SafetyProbe,
		ProbeEnabled:  updated.SafetyProbe,
		ReviewPause:   time.Duration(updated.ReviewPauseS * float64(time.Second)),
	})
	if updated.ReviewPauseS == 0 {
		h.safety.SetReviewPauseS(0)
	}
	h.executor.SetDryRun(updated.DryRun)
	_, hasBackend := patch["backend"]
	_, hasProject := patch["project"]
	_, hasLocation := patch["location"]
	_, hasPlannerModel := patch["planner_model"]
	_, hasDecisionsModel := patch["decisions_model"]
	if hasBackend || hasProject || hasLocation || hasPlannerModel {
		h.reconfigureBackend(prevSettings, updated, false)
	} else if hasDecisionsModel && h.decisionsClient != nil {
		h.decisionsClient.SetModel(updated.DecisionsModel)
	}
	if updated.VoiceActivation != prevSettings.VoiceActivation {
		h.resetWakeWindow()
	}
	if _, ok := patch["demo_observe"]; ok && !updated.DemoObserve {
		h.clearIdleDemoBaseline()
		if h.sessionCtx != nil {
			h.sessionCtx.ClearDemoSteps()
		}
	}
	if _, ok := patch["proactive_watch_act"]; ok {
		if prevSettings.ProactiveWatchAct && !updated.ProactiveWatchAct {
			h.CancelBackgroundWatcher("proactive_watch_act_disabled")
		}
		h.notifyCanvasStageWatcher()
	}
	if _, ok := patch["voice_output"]; ok {
		if h.Session() != nil && h.directAudioActive.Load() != h.UseDirectAudioMode() {
			go func() {
				wasMuted := h.desiredMuted.Load()
				h.StopSession("voice_output_toggled")
				restartCtx, cancel := context.WithTimeout(context.Background(), defaultSessionConnectTimeout)
				defer cancel()
				if startErr := h.StartSession(restartCtx, wasMuted); startErr != nil {
					log.Printf("[adk-computer-use] voice_output toggle restart skipped: %v", startErr)
				}
			}()
		}
	}
	h.broadcastOverlays()
	backendInfo := live.ResolveBackendInfo(updated)
	h.broadcastAll(map[string]any{
		"type":         "settings",
		"settings":     updated,
		"backend_info": backendInfo,
	})
	_, hasVA := patch["voice_activation"]
	_, hasWW := patch["wake_word"]
	_, hasPTT := patch["push_to_talk"]
	if hasVA || hasWW || hasPTT {
		h.broadcastState()
	}
	writeJSON(w, http.StatusOK, settingsResponse{
		Settings:    updated,
		BackendInfo: backendInfo,
	})
}

func (h *Hub) handlePutAPIKey(w http.ResponseWriter, r *http.Request) {
	var req struct {
		APIKey string `json:"api_key"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	clean, err := store.ValidateAPIKey(req.APIKey)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if h.apiKeyFilePath != "" {
		if err := store.WriteAPIKeyFile(h.apiKeyFilePath, clean); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	st := h.currentSettings()
	live.SetSavedAPIKey(clean)
	h.reconfigureBackend(st, st, true)

	backendInfo := live.ResolveBackendInfo(st)
	h.broadcastAll(map[string]any{
		"type":         "settings",
		"settings":     st,
		"backend_info": backendInfo,
	})
	writeJSON(w, http.StatusOK, settingsResponse{
		Settings:    st,
		BackendInfo: backendInfo,
	})
}

func (h *Hub) handleDeleteAPIKey(w http.ResponseWriter, _ *http.Request) {
	if h.apiKeyFilePath != "" {
		if err := store.DeleteAPIKeyFile(h.apiKeyFilePath); err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	st := h.currentSettings()
	live.SetSavedAPIKey("")
	h.reconfigureBackend(st, st, true)

	backendInfo := live.ResolveBackendInfo(st)
	h.broadcastAll(map[string]any{
		"type":         "settings",
		"settings":     st,
		"backend_info": backendInfo,
	})
	writeJSON(w, http.StatusOK, settingsResponse{
		Settings:    st,
		BackendInfo: backendInfo,
	})
}

func (h *Hub) isDirectVoiceListening() bool {
	h.vadMu.Lock()
	v := h.vadListening
	h.vadMu.Unlock()
	return v
}

func (h *Hub) handleGetStatus(w http.ResponseWriter, r *http.Request) {
	st := h.currentSettings()

	h.mu.RLock()
	sess := h.session
	sessionActive := sess != nil || h.isDirectVoiceListening()
	hostConnected := h.host != nil
	hostName := ""
	hostPlatform := ""
	if h.host != nil {
		hostName = h.host.name
		hostPlatform = h.host.platform
	}
	mode := h.mode
	h.mu.RUnlock()

	reactiveFunnelEnabled := live.ReactiveFunnelEnabled()
	if sess != nil && sess.Funnel() != nil {
		reactiveFunnelEnabled = sess.Funnel().Enabled()
	}

	wakeMode, wakeWord, wakeAwake := h.wakeHUDState()
	nodeReady, nodeErr := h.checkNodeReady()
	resp := map[string]any{
		"enabled":                 st.Enabled,
		"backend":                 live.ResolveBackendInfo(st).Backend,
		"session_active":          sessionActive,
		"host_connected":          hostConnected,
		"host_name":               hostName,
		"host_platform":           hostPlatform,
		"mode":                    mode,
		"wake_mode":               wakeMode,
		"wake_word":               wakeWord,
		"wake_awake":              wakeAwake,
		"reactive_funnel_enabled": reactiveFunnelEnabled,
		"proactive_watch_act":     st.ProactiveWatchAct,
		"demo_observe":            st.DemoObserve,
		"direct_audio":            h.directAudioActive.Load(),
		"node_ready":              nodeReady,
	}
	if nodeErr != "" {
		resp["node_error"] = nodeErr
	}
	if h.isAuthorizedAdmin(r) {
		hosts, _ := h.listHostsWithConnection()
		resp["pending_pairs"] = h.listPendingPairs()
		resp["hosts"] = hosts
		resp["turn_controller"] = h.Snapshot()
		if h.sessionCtx != nil {
			resp["session_context"] = scrubSessionContextSnapshot(h.sessionCtx.Snapshot())
		}
		if rec := h.activeRecorder(); rec != nil {
			resp["recording_dir"] = rec.Dir()
		}
		if sess != nil {
			resp["vision_ring"] = sess.VisionRingStats()
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

func (h *Hub) handleListMemory(w http.ResponseWriter, r *http.Request) {
	limit := parseIntQuery(r, "limit", 100, 1, 500)
	items, err := h.store.ListMemory(limit)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (h *Hub) handleApproveMemory(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeError(w, http.StatusBadRequest, "memory id is required")
		return
	}
	approved, err := h.store.ApproveMemory(id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !approved {
		writeError(w, http.StatusNotFound, "memory entry not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "id": id, "approved": true})
}

func (h *Hub) handleDeleteMemory(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	deleted, err := h.store.DeleteMemoryByID(id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !deleted {
		writeError(w, http.StatusNotFound, "memory entry not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "id": id})
}

func (h *Hub) handleResetMemory(w http.ResponseWriter, _ *http.Request) {
	res, err := h.store.ResetMemory()
	if err == nil {
		err = h.store.WriteMemoryFile("")
	}
	if err != nil && !errors.Is(err, store.ErrNoMemoryFile) {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (h *Hub) handleGetMemoryFile(w http.ResponseWriter, _ *http.Request) {
	content, err := h.store.ReadMemoryFile()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"path":        h.store.MemoryFilePath(),
		"content":     content,
		"used_tokens": store.EstimateMemoryTokens(content),
		"max_tokens":  store.MaxMemoryFileTokens,
	})
}

func (h *Hub) handlePutMemoryFile(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Content *string `json:"content"`
	}
	if err := decodeJSONBody(r, &req); err != nil || req.Content == nil {
		writeError(w, http.StatusBadRequest, "content is required")
		return
	}
	if err := h.store.WriteMemoryFile(*req.Content); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	h.handleGetMemoryFile(w, r)
}

func (h *Hub) handleListAudit(w http.ResponseWriter, r *http.Request) {
	limit := parseIntQuery(r, "limit", 50, 1, 500)
	var beforeSeq int64
	if raw := r.URL.Query().Get("before_seq"); raw != "" {
		if v, err := strconv.ParseInt(raw, 10, 64); err == nil && v > 0 {
			beforeSeq = v
		}
	}
	items, err := h.store.ListAudit(limit, beforeSeq)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (h *Hub) handleListSessions(w http.ResponseWriter, r *http.Request) {
	limit := parseIntQuery(r, "limit", 30, 1, 200)
	items, err := recorder.ListSessions(h.recordingsDir, limit)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (h *Hub) handleGetSessionDetail(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	detail, err := recorder.LoadSessionDetail(h.recordingsDir, id)
	if err != nil {
		switch {
		case errors.Is(err, recorder.ErrInvalidSessionID):
			writeError(w, http.StatusBadRequest, err.Error())
		case errors.Is(err, recorder.ErrSessionNotFound):
			writeError(w, http.StatusNotFound, err.Error())
		default:
			writeError(w, http.StatusInternalServerError, err.Error())
		}
		return
	}
	writeJSON(w, http.StatusOK, detail)
}

func (h *Hub) handleGetOverlays(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, h.overlays.Snapshot())
}

func (h *Hub) handleStop(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Reason string `json:"reason"`
	}
	_ = decodeJSONBody(r, &body)
	if body.Reason == "" {
		body.Reason = "api_stop"
	}
	h.StopAll(body.Reason)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

type runCommandRequest struct {
	Text      string `json:"text"`
	PointOnly bool   `json:"point_only,omitempty"`
	DryRun    bool   `json:"dry_run,omitempty"`
	TimeoutS  int    `json:"timeout_s,omitempty"`
}

type runCommandResponse struct {
	OK        bool     `json:"ok"`
	Reply     string   `json:"reply"`
	Steps     int      `json:"steps"`
	Actions   []string `json:"actions"`
	Cancelled bool     `json:"cancelled"`
	Error     string   `json:"error,omitempty"`
}

// RunTextCommand executes a directed desktop instruction synchronously through
// TurnIngress (Decision Chokepoint, TurnController, Safety, DryRun, and TurnWorkflowAgent).
func (h *Hub) RunTextCommand(ctx context.Context, text string, opts RunCommandOptions) (live.TurnResult, error) {
	return h.RunSync(ctx, text, opts)
}

func (h *Hub) handleRunCommand(w http.ResponseWriter, r *http.Request) {
	var req runCommandRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if len(req.Text) > maxRunTextBytes {
		writeError(w, http.StatusBadRequest, "text exceeds maximum length of 4096 bytes")
		return
	}
	text := strings.TrimSpace(req.Text)
	if text == "" {
		writeError(w, http.StatusBadRequest, "text is required")
		return
	}

	h.mu.RLock()
	hasHost := h.host != nil
	h.mu.RUnlock()
	if !hasHost {
		writeError(w, http.StatusServiceUnavailable, ErrNoHostConnected.Error())
		return
	}

	timeoutS := req.TimeoutS
	if timeoutS == 0 {
		timeoutS = defaultRunTimeoutS
	} else if timeoutS < minRunTimeoutS {
		timeoutS = minRunTimeoutS
	} else if timeoutS > maxRunTimeoutS {
		timeoutS = maxRunTimeoutS
	}

	runCtx, cancel := context.WithTimeout(r.Context(), time.Duration(timeoutS)*time.Second)
	defer cancel()

	res, err := h.RunTextCommand(runCtx, text, RunCommandOptions{
		PointOnly: req.PointOnly,
		DryRun:    req.DryRun,
	})
	if errors.Is(err, ErrNoHostConnected) {
		writeError(w, http.StatusServiceUnavailable, ErrNoHostConnected.Error())
		return
	}

	acts := res.Tools
	if acts == nil {
		acts = []string{}
	}
	reply := recorder.ScrubSecrets(strings.TrimSpace(res.Text))

	if errors.Is(err, context.DeadlineExceeded) || (err != nil && runCtx.Err() == context.DeadlineExceeded) {
		writeJSON(w, http.StatusGatewayTimeout, runCommandResponse{
			OK:        false,
			Reply:     reply,
			Steps:     res.Steps,
			Actions:   acts,
			Cancelled: true,
			Error:     "command timed out",
		})
		return
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, errTurnAborted) || errors.Is(err, errHostSafetyStopped) ||
		errors.Is(err, errTurnSuperseded) ||
		res.Cancelled {
		writeJSON(w, http.StatusOK, runCommandResponse{
			OK:        false,
			Reply:     reply,
			Steps:     res.Steps,
			Actions:   acts,
			Cancelled: true,
			Error:     "cancelled",
		})
		return
	}
	if err != nil {
		errMsg := recorder.ScrubSecrets(err.Error())
		if live.IsCredentialOrAuthError(err) {
			errMsg = live.FriendlyHiccupMessage(err)
		}
		writeJSON(w, http.StatusInternalServerError, runCommandResponse{
			OK:        false,
			Reply:     reply,
			Steps:     res.Steps,
			Actions:   acts,
			Cancelled: false,
			Error:     errMsg,
		})
		return
	}
	if res.StoppedForGate {
		gateErr := reply
		if gateErr == "" {
			gateErr = "stopped for safety gate"
		}
		writeJSON(w, http.StatusOK, runCommandResponse{
			OK:        false,
			Reply:     reply,
			Steps:     res.Steps,
			Actions:   acts,
			Cancelled: false,
			Error:     gateErr,
		})
		return
	}
	if res.Infeasible {
		infErr := reply
		if infErr == "" {
			infErr = "task infeasible"
		}
		writeJSON(w, http.StatusOK, runCommandResponse{
			OK:        false,
			Reply:     reply,
			Steps:     res.Steps,
			Actions:   acts,
			Cancelled: false,
			Error:     infErr,
		})
		return
	}
	writeJSON(w, http.StatusOK, runCommandResponse{
		OK:        true,
		Reply:     reply,
		Steps:     res.Steps,
		Actions:   acts,
		Cancelled: false,
	})
}

func (h *Hub) handleListHosts(w http.ResponseWriter, _ *http.Request) {
	hosts, err := h.listHostsWithConnection()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"hosts": hosts})
}

func (h *Hub) handleDeleteHost(w http.ResponseWriter, r *http.Request) {
	hostID := r.PathValue("id")
	removed, err := h.store.RemovePairedHost(hostID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !removed {
		writeError(w, http.StatusNotFound, "host not found")
		return
	}

	// Disconnect active host/frames connections if they belonged to the revoked host.
	h.mu.Lock()
	var toClose []*websocket.Conn
	var revokedActive bool
	if h.host != nil && h.host.hostID == hostID {
		revokedActive = true
		toClose = append(toClose, h.host.conn)
		h.host = nil
		h.hostEpoch++
		h.syncHostSafetyLocked()
		h.desktop.Reset()
		h.failPendingHostWaitersLocked("host revoked")
		h.resetPreRouteFrameState()
		h.setAXControlsUpdatedAt(time.Time{})
	}
	if h.framesHostID == hostID && h.framesConn != nil {
		toClose = append(toClose, h.framesConn)
		h.framesConn = nil
		h.framesHostID = ""
	}
	h.mu.Unlock()

	if revokedActive {
		h.sttShadowGen.Add(1)
		h.resetDirectVoiceVAD()
		h.resetDirectAudioVAD()
		h.clearPreConnectAudio()
		h.interrupt("host_revoked", scopeDropConfirms)
		h.resetCanvasStageWatcher()
		h.frameMetaSyncMu.Lock()
		if h.mailbox != nil {
			h.mailbox.Clear()
		}
		h.frameMetaSyncMu.Unlock()
	}

	for _, c := range toClose {
		_ = c.Close(StatusAuthFailed, "host revoked")
	}
	h.broadcastState()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "host_id": hostID})
}

func (h *Hub) listHostsWithConnection() ([]map[string]any, error) {
	hosts, err := h.store.ListPairedHosts(false)
	if err != nil {
		return nil, err
	}
	h.mu.RLock()
	activeID := ""
	activeName := ""
	activePlatform := ""
	if h.host != nil {
		activeID = h.host.hostID
		activeName = h.host.name
		activePlatform = h.host.platform
	}
	h.mu.RUnlock()

	out := make([]map[string]any, 0, len(hosts)+1)
	activeIncluded := false
	for _, item := range hosts {
		connected := item.HostID == activeID
		if connected {
			activeIncluded = true
		}
		out = append(out, map[string]any{
			"host_id":    item.HostID,
			"name":       item.Name,
			"platform":   item.Platform,
			"created_at": item.CreatedAt,
			"last_seen":  item.LastSeen,
			"connected":  connected,
		})
	}
	// Include active ephemeral local host (e.g. --local-token-file) so /api/status
	// and /api/hosts reflect the connected desktop even though it is never stored in SQLite.
	if activeID != "" && !activeIncluded {
		now := float64(h.clock().UnixNano()) / 1e9
		if activeName == "" {
			activeName = "Local Desktop"
		}
		localEntry := map[string]any{
			"host_id":    activeID,
			"name":       activeName,
			"platform":   activePlatform,
			"created_at": now,
			"last_seen":  now,
			"connected":  true,
			"local":      true,
		}
		out = append([]map[string]any{localEntry}, out...)
	}
	return out, nil
}

func scrubSessionContextSnapshot(snap live.SessionContextSnapshot) live.SessionContextSnapshot {
	snap.ActiveGoal = recorder.ScrubSecrets(snap.ActiveGoal)
	snap.LastCompletedGoal = recorder.ScrubSecrets(snap.LastCompletedGoal)
	snap.SupersededGoal = recorder.ScrubSecrets(snap.SupersededGoal)
	snap.ActiveApp = recorder.ScrubSecrets(snap.ActiveApp)
	snap.ActiveWindow = recorder.ScrubSecrets(snap.ActiveWindow)
	snap.URLHost = recorder.ScrubSecrets(snap.URLHost)
	snap.AppNote = recorder.ScrubSecrets(snap.AppNote)
	snap.BannerRect = recorder.ScrubSecrets(snap.BannerRect)
	snap.AXControlsSummary = recorder.ScrubSecrets(snap.AXControlsSummary)
	snap.CursorSummary = recorder.ScrubSecrets(snap.CursorSummary)
	if len(snap.GoalSteps) > 0 {
		steps := make([]string, len(snap.GoalSteps))
		for i, s := range snap.GoalSteps {
			steps[i] = recorder.ScrubSecrets(s)
		}
		snap.GoalSteps = steps
	}
	if len(snap.Turns) > 0 {
		turns := make([]live.ContextTurn, len(snap.Turns))
		copy(turns, snap.Turns)
		for i := range turns {
			turns[i].Text = recorder.ScrubSecrets(turns[i].Text)
		}
		snap.Turns = turns
	}
	if len(snap.Actions) > 0 {
		acts := make([]live.ContextAction, len(snap.Actions))
		copy(acts, snap.Actions)
		for i := range acts {
			acts[i].Summary = recorder.ScrubSecrets(acts[i].Summary)
			acts[i].Error = recorder.ScrubSecrets(acts[i].Error)
		}
		snap.Actions = acts
	}
	if len(snap.Insights) > 0 {
		ins := make([]live.ContextInsight, len(snap.Insights))
		copy(ins, snap.Insights)
		for i := range ins {
			ins[i].Summary = recorder.ScrubSecrets(ins[i].Summary)
		}
		snap.Insights = ins
	}
	if len(snap.VisitedViews) > 0 {
		views := make([]string, len(snap.VisitedViews))
		for i, v := range snap.VisitedViews {
			views[i] = recorder.ScrubSecrets(v)
		}
		snap.VisitedViews = views
	}
	if len(snap.RecentFacts) > 0 {
		facts := make([]string, len(snap.RecentFacts))
		for i, f := range snap.RecentFacts {
			facts[i] = recorder.ScrubSecrets(f)
		}
		snap.RecentFacts = facts
	}
	return snap
}

func parseIntQuery(r *http.Request, key string, def, minVal, maxVal int) int {
	raw := strings.TrimSpace(r.URL.Query().Get(key))
	if raw == "" {
		return def
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return def
	}
	if v < minVal {
		return minVal
	}
	if v > maxVal {
		return maxVal
	}
	return v
}

func isValidAppNoteBundleID(bundleID string) bool {
	if bundleID == "" || len(bundleID) > 128 {
		return false
	}
	for _, r := range bundleID {
		if r <= 32 || r == 127 || r == '/' || r == '\\' {
			return false
		}
	}
	return true
}

func (h *Hub) handleGetAppNotes(w http.ResponseWriter, _ *http.Request) {
	h.appNotesMu.Lock()
	notes, err := store.LoadAppNotes(h.appNotesPath)
	h.appNotesMu.Unlock()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"notes": notes})
}

func (h *Hub) handleSaveAppNote(w http.ResponseWriter, r *http.Request) {
	var body struct {
		BundleID string `json:"bundle_id"`
		Note     string `json:"note"`
	}
	if err := decodeJSONBody(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	body.BundleID = strings.TrimSpace(body.BundleID)
	if !isValidAppNoteBundleID(body.BundleID) {
		writeError(w, http.StatusBadRequest, "invalid bundle_id")
		return
	}
	h.appNotesMu.Lock()
	notes, err := store.SaveAppNote(h.appNotesPath, body.BundleID, body.Note)
	if err == nil {
		h.syncAppNotesToSessionContext(notes)
	}
	h.appNotesMu.Unlock()
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"notes": notes})
}

func (h *Hub) handleDeleteAppNote(w http.ResponseWriter, r *http.Request) {
	bundleID := strings.TrimSpace(r.PathValue("bundle_id"))
	if bundleID == "" {
		bundleID = strings.TrimSpace(r.URL.Query().Get("bundle_id"))
	}
	if bundleID == "" {
		var body struct {
			BundleID string `json:"bundle_id"`
		}
		if err := decodeJSONBody(r, &body); err == nil {
			bundleID = strings.TrimSpace(body.BundleID)
		}
	}
	if !isValidAppNoteBundleID(bundleID) {
		writeError(w, http.StatusBadRequest, "valid bundle_id is required")
		return
	}
	h.appNotesMu.Lock()
	notes, err := store.DeleteAppNote(h.appNotesPath, bundleID)
	if err == nil {
		h.syncAppNotesToSessionContext(notes)
	}
	h.appNotesMu.Unlock()
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"notes": notes})
}

func (h *Hub) handleGetLatestFrame(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if h.isPrivacyPaused() {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if h.mailbox == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	latest := h.mailbox.Latest()
	if latest == nil || len(latest.JPEG) == 0 {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Content-Length", strconv.Itoa(len(latest.JPEG)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(latest.JPEG)
	}
}
