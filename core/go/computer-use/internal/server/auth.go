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
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"path"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/coder/websocket"

	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/core/go/computer-use/internal/store"
)

const (
	// StrictCSP is enforced on every served HTML/UI response.
	StrictCSP = "default-src 'self'; img-src 'self' data:; style-src 'self' 'unsafe-inline'; connect-src 'self' ws://127.0.0.1:* ws://localhost:*; object-src 'none'; frame-src 'none'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"

	// StatusAuthFailed is the custom WebSocket close code returned on bad HMAC auth.
	StatusAuthFailed websocket.StatusCode = 4403

	defaultPairTTL       = 5 * time.Minute
	maxPairCodeAttempts  = 5
	maxPendingPairs      = 16
	adminTokenCookieName = "adk_cu_admin"
	adminTokenHeaderName = "X-ADK-CU-Admin-Token"
	defaultAuthTimeout   = 10 * time.Second
)

type pendingPair struct {
	session  protocol.PairSession
	approved bool
	attempts int
	hostID   string
	secret   string
}

type publicPendingPair struct {
	PairID    string  `json:"pair_id"`
	HostName  string  `json:"host_name"`
	Platform  string  `json:"platform"`
	ExpiresAt float64 `json:"expires_at"`
}

// SetAdminToken configures (or clears when empty) the per-session admin token
// enforced on mutating admin REST routes.
func (h *Hub) SetAdminToken(token string) {
	if h == nil {
		return
	}
	h.mu.Lock()
	h.adminToken = strings.TrimSpace(token)
	h.mu.Unlock()
}

func isHeaderOnlyAdminRoute(method, urlPath string) bool {
	if method != http.MethodPost {
		return false
	}
	return urlPath == "/api/run" || path.Clean(urlPath) == "/api/run"
}

func isProtectedAdminRoute(method, urlPath string) bool {
	return matchProtectedAdminRoute(method, urlPath) || matchProtectedAdminRoute(method, path.Clean(urlPath))
}

func matchProtectedAdminRoute(method, urlPath string) bool {
	if isMutatingMethod(method) {
		switch {
		case urlPath == "/api/run":
			return true
		case urlPath == "/api/pair/approve":
			return true
		case urlPath == "/api/settings" || strings.HasPrefix(urlPath, "/api/settings/"):
			return true
		case urlPath == "/api/app-notes" || strings.HasPrefix(urlPath, "/api/app-notes/"):
			return true
		case strings.HasPrefix(urlPath, "/api/memory/"):
			return true
		case strings.HasPrefix(urlPath, "/api/hosts/"):
			return true
		default:
			return false
		}
	}
	if method == http.MethodGet || method == http.MethodHead {
		switch {
		case urlPath == "/api/sessions" || strings.HasPrefix(urlPath, "/api/sessions/"):
			return true
		case urlPath == "/api/audit":
			return true
		case urlPath == "/api/memory" || strings.HasPrefix(urlPath, "/api/memory/"):
			return true
		case urlPath == "/api/app-notes":
			return true
		case urlPath == "/api/settings":
			return true
		case urlPath == "/api/hosts":
			return true
		case urlPath == "/api/overlays":
			return true
		case urlPath == "/api/frame/latest":
			return true
		default:
			return false
		}
	}
	return false
}

func adminCookieName(r *http.Request) string {
	if r != nil {
		if _, port, err := net.SplitHostPort(strings.TrimSpace(r.Host)); err == nil && port != "" {
			clean := strings.Map(func(ch rune) rune {
				if ch >= '0' && ch <= '9' {
					return ch
				}
				return -1
			}, port)
			if clean != "" {
				return adminTokenCookieName + "_" + clean
			}
		}
	}
	return adminTokenCookieName
}

func (h *Hub) checkAdminAuth(r *http.Request) (int, string) {
	return h.checkAdminAuthMode(r, false)
}

func (h *Hub) isAuthorizedAdmin(r *http.Request) bool {
	code, _ := h.checkAdminAuth(r)
	return code == 0
}

func (h *Hub) checkAdminHeaderAuth(r *http.Request) (int, string) {
	return h.checkAdminAuthMode(r, true)
}

func (h *Hub) checkAdminAuthMode(r *http.Request, headerOnly bool) (int, string) {
	h.mu.RLock()
	want := h.adminToken
	h.mu.RUnlock()
	if want == "" {
		return 0, ""
	}
	provided := strings.TrimSpace(r.Header.Get(adminTokenHeaderName))
	if provided == "" && !headerOnly {
		if c, err := r.Cookie(adminCookieName(r)); err == nil {
			provided = strings.TrimSpace(c.Value)
		}
	}
	if provided == "" && !headerOnly {
		if c, err := r.Cookie(adminTokenCookieName); err == nil {
			provided = strings.TrimSpace(c.Value)
		}
	}
	if provided == "" {
		return http.StatusUnauthorized, "admin authentication required"
	}
	if subtle.ConstantTimeCompare([]byte(provided), []byte(want)) != 1 {
		return http.StatusForbidden, "invalid admin token"
	}
	return 0, ""
}

func isAbsentOrLoopbackOrigin(origin string) bool {
	trimmed := strings.TrimSpace(origin)
	if trimmed == "" {
		return true
	}
	low := strings.ToLower(trimmed)
	if !strings.HasPrefix(low, "http://") && !strings.HasPrefix(low, "https://") {
		return false
	}
	if strings.Contains(trimmed, "@") {
		return false
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Host == "" || u.User != nil {
		return false
	}
	if u.Path != "" && u.Path != "/" {
		return false
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	return isLoopbackHostHeader(u.Host)
}

func parseHostHeader(hostHeader string) (string, bool) {
	h := strings.TrimSpace(hostHeader)
	if h == "" || strings.ContainsAny(h, "@/?#\\ \t\r\n") {
		return "", false
	}
	host := h
	if splitHost, portStr, err := net.SplitHostPort(h); err == nil {
		port, perr := strconv.Atoi(portStr)
		if perr != nil || port < 1 || port > 65535 {
			return "", false
		}
		host = splitHost
	} else {
		if strings.HasPrefix(h, "[") && strings.HasSuffix(h, "]") {
			host = strings.TrimSuffix(strings.TrimPrefix(h, "["), "]")
		} else if strings.Contains(h, ":") {
			return "", false
		}
	}
	host = strings.ToLower(strings.TrimSpace(host))
	if host == "" {
		return "", false
	}
	return host, true
}

func isLoopbackHostHeader(hostHeader string) bool {
	host, ok := parseHostHeader(hostHeader)
	if !ok {
		return false
	}
	return host == "127.0.0.1" || host == "localhost" || host == "::1"
}

func isMutatingMethod(method string) bool {
	switch method {
	case http.MethodPost, http.MethodPatch, http.MethodPut, http.MethodDelete:
		return true
	default:
		return false
	}
}

func (h *Hub) handlePairStart(w http.ResponseWriter, r *http.Request) {
	var req struct {
		DeviceName string `json:"device_name"`
		HostName   string `json:"host_name"`
		Platform   string `json:"platform"`
	}
	_ = decodeJSONBody(r, &req)
	hostName := strings.TrimSpace(req.HostName)
	if hostName == "" {
		hostName = strings.TrimSpace(req.DeviceName)
	}
	if hostName == "" {
		hostName = "Local Host"
	}
	platform := strings.TrimSpace(req.Platform)
	if platform == "" {
		platform = "unknown"
	}

	code, err := protocol.GeneratePairCode()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	pairID := "pair-" + randomHex(8)
	expiresAt := float64(h.clock().Add(h.pairTTL).UnixNano()) / 1e9

	ps := protocol.PairSession{
		PairID:    pairID,
		Code:      code,
		HostName:  hostName,
		Platform:  platform,
		ExpiresAt: expiresAt,
	}

	h.mu.Lock()
	h.prunePairsLocked()
	if len(h.pairs) >= maxPendingPairs {
		h.mu.Unlock()
		writeError(w, http.StatusTooManyRequests, "too many pending pairing sessions")
		return
	}
	h.pairs[pairID] = &pendingPair{session: ps}
	h.mu.Unlock()

	writeJSON(w, http.StatusOK, ps)
}

func (h *Hub) handlePairPoll(w http.ResponseWriter, r *http.Request) {
	pairID := r.PathValue("id")
	h.servePairPoll(w, pairID)
}

func (h *Hub) handlePairStatus(w http.ResponseWriter, r *http.Request) {
	if pairID := strings.TrimSpace(r.URL.Query().Get("pair_id")); pairID != "" {
		h.servePairPoll(w, pairID)
		return
	}
	if code, msg := h.checkAdminAuth(r); code != 0 {
		writeError(w, code, msg)
		return
	}
	hosts, _ := h.listHostsWithConnection()
	writeJSON(w, http.StatusOK, map[string]any{
		"pending": h.listPendingPairs(),
		"hosts":   hosts,
	})
}

func (h *Hub) servePairPoll(w http.ResponseWriter, pairID string) {
	now := float64(h.clock().UnixNano()) / 1e9
	h.mu.Lock()
	p, ok := h.pairs[pairID]
	if !ok {
		h.mu.Unlock()
		writeError(w, http.StatusNotFound, "pair session not found")
		return
	}
	if now > p.session.ExpiresAt {
		delete(h.pairs, pairID)
		h.mu.Unlock()
		writeJSON(w, http.StatusGone, map[string]any{"status": "expired"})
		return
	}
	if p.approved {
		hostID, secret := p.hostID, p.secret
		delete(h.pairs, pairID)
		h.mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{
			"status":  "approved",
			"host_id": hostID,
			"secret":  secret,
		})
		return
	}
	h.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{
		"status":     "pending",
		"pair_id":    p.session.PairID,
		"expires_at": p.session.ExpiresAt,
	})
}

func (h *Hub) handlePairApprove(w http.ResponseWriter, r *http.Request) {
	var req struct {
		PairID string `json:"pair_id"`
		Code   string `json:"code"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	req.PairID = strings.TrimSpace(req.PairID)
	req.Code = strings.TrimSpace(req.Code)
	if req.Code == "" {
		writeError(w, http.StatusBadRequest, "code is required")
		return
	}

	now := float64(h.clock().UnixNano()) / 1e9
	h.mu.Lock()
	h.prunePairsLocked()
	var match *pendingPair
	if req.PairID != "" {
		p, ok := h.pairs[req.PairID]
		if !ok || p.approved || now > p.session.ExpiresAt {
			h.mu.Unlock()
			writeError(w, http.StatusNotFound, "no matching pending pairing session")
			return
		}
		if subtle.ConstantTimeCompare([]byte(p.session.Code), []byte(req.Code)) != 1 {
			p.attempts++
			if p.attempts >= maxPairCodeAttempts {
				delete(h.pairs, req.PairID)
				h.mu.Unlock()
				writeError(w, http.StatusForbidden, "pairing invalidated after too many invalid codes")
				return
			}
			h.mu.Unlock()
			writeError(w, http.StatusForbidden, "invalid pairing code")
			return
		}
		match = p
	} else {
		activePairs := make([]string, 0, len(h.pairs))
		for id, p := range h.pairs {
			if p.approved || now > p.session.ExpiresAt {
				continue
			}
			activePairs = append(activePairs, id)
			if subtle.ConstantTimeCompare([]byte(p.session.Code), []byte(req.Code)) == 1 {
				match = p
			}
		}
		if len(activePairs) == 0 {
			h.mu.Unlock()
			writeError(w, http.StatusNotFound, "no matching pending pairing session")
			return
		}
		if match == nil {
			invalidated := false
			for _, id := range activePairs {
				p := h.pairs[id]
				p.attempts++
				if p.attempts >= maxPairCodeAttempts {
					delete(h.pairs, id)
					invalidated = true
				}
			}
			h.mu.Unlock()
			if invalidated {
				writeError(w, http.StatusForbidden, "pairing invalidated after too many invalid codes")
				return
			}
			writeError(w, http.StatusForbidden, "invalid pairing code")
			return
		}
	}

	hostID := "host-" + randomHex(8)
	secret := randomHex(32)
	host, err := h.store.SavePairedHost(hostID, match.session.HostName, match.session.Platform, secret)
	if err != nil {
		h.mu.Unlock()
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	match.approved = true
	match.hostID = hostID
	match.secret = secret
	h.mu.Unlock()

	_, _ = h.store.RecordAudit("host_paired", fmt.Sprintf("paired host %s", host.Name), map[string]any{
		"host_id":  host.HostID,
		"name":     host.Name,
		"platform": host.Platform,
	})

	host.Secret = "" // Never return secret to the UI response.
	writeJSON(w, http.StatusOK, map[string]any{"host": host})
}

func (h *Hub) listPendingPairs() []publicPendingPair {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.prunePairsLocked()
	out := make([]publicPendingPair, 0, len(h.pairs))
	for _, p := range h.pairs {
		if !p.approved {
			out = append(out, publicPendingPair{
				PairID:    p.session.PairID,
				HostName:  p.session.HostName,
				Platform:  p.session.Platform,
				ExpiresAt: p.session.ExpiresAt,
			})
		}
	}
	return out
}

func (h *Hub) prunePairsLocked() {
	now := float64(h.clock().UnixNano()) / 1e9
	for id, p := range h.pairs {
		if now > p.session.ExpiresAt {
			delete(h.pairs, id)
		}
	}
}

type hostHelloMeta struct {
	capabilities    map[string]bool
	sandboxPassword string
	maxSteps        int
	cdpEndpoint     string
	episodeID       string
}

func (h *Hub) authenticateHostWS(
	ctx context.Context,
	conn *websocket.Conn,
	headerHostID string,
) (*store.PairedHost, hostHelloMeta, error) {
	nonce, err := protocol.GenerateChallenge()
	if err != nil {
		return nil, hostHelloMeta{}, err
	}

	authCtx, cancel := context.WithTimeout(ctx, defaultAuthTimeout)
	defer cancel()

	// Send HMAC challenge immediately.
	chalRaw, _ := json.Marshal(map[string]any{
		"type":      "challenge",
		"challenge": nonce,
		"nonce":     nonce,
	})
	if err := conn.Write(authCtx, websocket.MessageText, chalRaw); err != nil {
		return nil, hostHelloMeta{}, err
	}

	hintHostID := strings.TrimSpace(headerHostID)
	var meta hostHelloMeta
	for attempts := 0; attempts < 3; attempts++ {
		msgType, data, err := conn.Read(authCtx)
		if err != nil {
			return nil, hostHelloMeta{}, err
		}
		if msgType != websocket.MessageText {
			return nil, hostHelloMeta{}, errors.New("expected text auth message")
		}
		var msg struct {
			Type            string   `json:"type"`
			HostID          string   `json:"host_id"`
			Signature       string   `json:"signature"`
			Capabilities    []string `json:"capabilities"`
			SandboxPassword string   `json:"sandbox_password"`
			MaxSteps        int      `json:"max_steps"`
			CDPEndpoint     string   `json:"cdp_endpoint"`
			EpisodeID       string   `json:"episode_id"`
		}
		if err := json.Unmarshal(data, &msg); err != nil {
			return nil, hostHelloMeta{}, errors.New("malformed auth JSON")
		}
		if msg.Type == "hello" {
			if msg.HostID != "" {
				hintHostID = msg.HostID
			}
			if msg.Capabilities != nil {
				caps := make(map[string]bool, len(msg.Capabilities))
				for _, c := range msg.Capabilities {
					if trimmed := strings.TrimSpace(c); trimmed != "" {
						caps[trimmed] = true
					}
				}
				meta.capabilities = caps
			}
			if pwd := strings.TrimSpace(msg.SandboxPassword); pwd != "" {
				meta.sandboxPassword = pwd
			}
			if msg.MaxSteps > 0 {
				meta.maxSteps = msg.MaxSteps
			}
			if ep := strings.TrimSpace(msg.CDPEndpoint); ep != "" {
				meta.cdpEndpoint = ep
			}
			if eid := strings.TrimSpace(msg.EpisodeID); eid != "" {
				meta.episodeID = eid
			}
			continue
		}
		if msg.Type != "auth" {
			return nil, hostHelloMeta{}, fmt.Errorf("expected auth message, got %q", msg.Type)
		}
		hostID := strings.TrimSpace(msg.HostID)
		if hostID == "" {
			hostID = hintHostID
		}
		if hostID == "" {
			return nil, hostHelloMeta{}, errors.New("missing host_id")
		}
		// Check in-memory ephemeral local auto-pair credential first.
		if h.localHostSecret != "" && h.localHostID != "" &&
			subtle.ConstantTimeCompare([]byte(hostID), []byte(h.localHostID)) == 1 {
			if !protocol.VerifyChallenge(hostID, h.localHostSecret, nonce, strings.TrimSpace(msg.Signature)) {
				return nil, hostHelloMeta{}, errors.New("invalid HMAC signature")
			}
			now := float64(h.clock().UnixNano()) / 1e9
			platform := runtime.GOOS
			if platform == "darwin" {
				platform = "macos"
			}
			return &store.PairedHost{
				HostID:    h.localHostID,
				Name:      "Local Desktop",
				Platform:  platform,
				CreatedAt: now,
				LastSeen:  now,
			}, meta, nil
		}
		paired, err := h.store.GetPairedHost(hostID)
		if err != nil || paired == nil ||
			!protocol.VerifyChallenge(hostID, paired.Secret, nonce, strings.TrimSpace(msg.Signature)) {
			return nil, hostHelloMeta{}, errors.New("authentication failed")
		}
		_, _ = h.store.TouchPairedHost(hostID, float64(h.clock().UnixNano())/1e9)
		return paired, meta, nil
	}
	return nil, hostHelloMeta{}, errors.New("authentication handshake exceeded max messages")
}

func closeAuthFailed(ctx context.Context, conn *websocket.Conn, reason string) {
	errRaw, _ := json.Marshal(map[string]any{"type": "auth_error", "error": reason})
	wctx, cancel := context.WithTimeout(ctx, time.Second)
	_ = conn.Write(wctx, websocket.MessageText, errRaw)
	cancel()
	_ = conn.Close(StatusAuthFailed, reason)
}
