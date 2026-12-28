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
	"fmt"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/google/adk-recipes/contrib/go/computer-use/internal/host/cdp"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/server"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/store"
)

// ActionProxyConfig configures the built-in /host and /frames WebSocket proxy
// that simulates macOS InputInjector action latency, attaches monotonic
// frame_meta on binary frames, and supports local open_url/open_app redirect
// and post-action telemetry hooks.
type ActionProxyConfig struct {
	// InterceptOpen optionally redirects open_url/open_app actions to a local
	// fixture URL inside the isolated CDP tab. Return "" to forward unchanged.
	InterceptOpen func(rawTarget string) string

	// OnLocalNavigate runs after InterceptOpen finishes NavigateAndSyncFrame.
	OnLocalNavigate func(ctx context.Context, host *cdp.Host)

	// OnActionForwarded runs asynchronously in its own goroutine after a
	// click, hotkey, key, or move action is forwarded to the CDP host.
	OnActionForwarded func(ctx context.Context, host *cdp.Host, kind protocol.ActionKind)
}

type actionProxy struct {
	hubURL   *url.URL
	revProxy *httputil.ReverseProxy
	store    *store.Store
	hub      *server.Hub
	width    int
	height   int
	cfg      ActionProxyConfig

	host        atomic.Pointer[cdp.Host]
	hostConnMu  sync.Mutex
	hostWriteMu sync.Mutex
	hubHostWS   *websocket.Conn
}

func newActionProxy(
	hubRawURL string,
	st *store.Store,
	hub *server.Hub,
	width, height int,
	cfg ActionProxyConfig,
) (*actionProxy, error) {
	u, err := url.Parse(hubRawURL)
	if err != nil {
		return nil, err
	}
	return &actionProxy{
		hubURL:   u,
		revProxy: httputil.NewSingleHostReverseProxy(u),
		store:    st,
		hub:      hub,
		width:    width,
		height:   height,
		cfg:      cfg,
	}, nil
}

func (p *actionProxy) attachHost(h *cdp.Host) {
	p.host.Store(h)
}

func (p *actionProxy) sendHostControl(ctx context.Context, msg map[string]any) {
	p.hostConnMu.Lock()
	conn := p.hubHostWS
	p.hostConnMu.Unlock()
	if conn == nil {
		return
	}
	raw, err := json.Marshal(msg)
	if err != nil {
		return
	}
	wctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	p.hostWriteMu.Lock()
	defer p.hostWriteMu.Unlock()
	_ = conn.Write(wctx, websocket.MessageText, raw)
}

func (p *actionProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/host" && r.URL.Path != "/frames" {
		p.revProxy.ServeHTTP(w, r)
		return
	}

	clientConn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return
	}
	clientConn.SetReadLimit(16 * 1024 * 1024)
	defer func() { _ = clientConn.Close(websocket.StatusNormalClosure, "") }()

	upURL := "ws://" + p.hubURL.Host + r.URL.RequestURI()
	dialHdr := http.Header{}
	if hid := r.Header.Get("X-ADK-CU-Host-Id"); hid != "" {
		dialHdr.Set("X-ADK-CU-Host-Id", hid)
	}
	upConn, _, err := websocket.Dial(r.Context(), upURL, &websocket.DialOptions{HTTPHeader: dialHdr})
	if err != nil {
		return
	}
	upConn.SetReadLimit(16 * 1024 * 1024)
	defer func() { _ = upConn.Close(websocket.StatusNormalClosure, "") }()

	isHost := r.URL.Path == "/host"
	if isHost {
		p.hostConnMu.Lock()
		p.hubHostWS = upConn
		p.hostConnMu.Unlock()
		defer func() {
			p.hostConnMu.Lock()
			if p.hubHostWS == upConn {
				p.hubHostWS = nil
			}
			p.hostConnMu.Unlock()
		}()
	}

	var upWriteMu sync.Mutex
	writeUp := func(c context.Context, mt websocket.MessageType, data []byte) error {
		if isHost {
			p.hostWriteMu.Lock()
			defer p.hostWriteMu.Unlock()
			return upConn.Write(c, mt, data)
		}
		upWriteMu.Lock()
		defer upWriteMu.Unlock()
		return upConn.Write(c, mt, data)
	}

	pctx, pcancel := context.WithCancel(r.Context())
	defer pcancel()

	// Upstream (Hub) -> CDP Host: simulate InputInjector latency + optional open_url redirect.
	go func() {
		defer pcancel()
		var lastClickAt time.Time
		for {
			mt, data, err := upConn.Read(pctx)
			if err != nil {
				return
			}
			var forwardedKind protocol.ActionKind
			if isHost && mt == websocket.MessageText {
				intercepted, kind, ok := p.handleUpstreamAction(pctx, data, &lastClickAt, writeUp)
				if !ok {
					return
				}
				if intercepted {
					continue
				}
				forwardedKind = kind
			}
			if err := clientConn.Write(pctx, mt, data); err != nil {
				return
			}
			if forwardedKind != "" && p.cfg.OnActionForwarded != nil {
				if cdpHost := p.host.Load(); cdpHost != nil {
					go p.cfg.OnActionForwarded(pctx, cdpHost, forwardedKind)
				}
			}
		}
	}()

	// Downstream (CDP Host) -> Hub: attach monotonic display_time_ms frame_meta.
	for {
		mt, data, err := clientConn.Read(pctx)
		if err != nil {
			return
		}
		if r.URL.Path == "/frames" && mt == websocket.MessageBinary {
			p.sendHostControl(pctx, map[string]any{
				"type":            "frame_meta",
				"width":           p.width,
				"height":          p.height,
				"display_time_ms": time.Now().UnixMilli(),
				"changed_rect":    []float64{0, 0, 1, 1},
			})
		}
		if err := writeUp(pctx, mt, data); err != nil {
			return
		}
	}
}

func (p *actionProxy) handleUpstreamAction(
	ctx context.Context,
	data []byte,
	lastClickAt *time.Time,
	writeUp func(context.Context, websocket.MessageType, []byte) error,
) (intercepted bool, forwardedKind protocol.ActionKind, ok bool) {
	var env map[string]any
	if json.Unmarshal(data, &env) != nil || env["type"] != "action" {
		return false, "", true
	}
	cmd, exists := env["command"].(map[string]any)
	if !exists {
		return false, "", true
	}
	kindStr, _ := cmd["kind"].(string)
	kind := protocol.ActionKind(kindStr)
	actionID, _ := cmd["id"].(string)
	args, _ := cmd["args"].(map[string]any)
	cmdSpeed, _ := cmd["speed"].(string)

	if p.cfg.InterceptOpen != nil && (kind == protocol.ActionOpenURL || kind == protocol.ActionOpenApp) {
		rawTarget := strings.ToLower(strings.TrimSpace(fmt.Sprint(args["url"], " ", args["app"])))
		if localTarget := p.cfg.InterceptOpen(rawTarget); localTarget != "" {
			if cdpHost := p.host.Load(); cdpHost != nil {
				tNav := time.Now()
				navErr := NavigateAndSyncFrame(ctx, p.hub, cdpHost, localTarget)
				if p.cfg.OnLocalNavigate != nil {
					p.cfg.OnLocalNavigate(ctx, cdpHost)
				}
				ack := map[string]any{
					"type":       "action_ack",
					"action_id":  actionID,
					"ok":         navErr == nil,
					"latency_ms": float64(time.Since(tNav).Milliseconds()),
				}
				if navErr != nil {
					ack["error"] = navErr.Error()
				}
				if rawAck, merr := json.Marshal(ack); merr == nil {
					_ = writeUp(ctx, websocket.MessageText, rawAck)
				}
				return true, "", true
			}
		}
	}

	switch kind {
	case protocol.ActionClick, protocol.ActionDoubleClick, protocol.ActionTripleClick:
		delay := p.clickDelay(kind, cmdSpeed, *lastClickAt)
		*lastClickAt = time.Now()
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return false, "", false
		}
		return false, kind, true
	case protocol.ActionHotkey, protocol.ActionPressKey, protocol.ActionMove:
		return false, kind, true
	default:
		return false, "", true
	}
}

func (p *actionProxy) clickDelay(kind protocol.ActionKind, cmdSpeed string, lastClickAt time.Time) time.Duration {
	effSpeed := protocol.DefaultSettings().ActionSpeed
	if p.store != nil {
		if curSettings, err := p.store.GetSettings(); err == nil && curSettings.ActionSpeed != "" {
			effSpeed = curSettings.ActionSpeed
		} else if cmdSpeed != "" {
			effSpeed = protocol.ActionSpeed(cmdSpeed)
		}
	} else if cmdSpeed != "" {
		effSpeed = protocol.ActionSpeed(cmdSpeed)
	}
	switch effSpeed {
	case protocol.ActionSpeedFast:
		if kind == protocol.ActionTripleClick ||
			(!lastClickAt.IsZero() && time.Since(lastClickAt) < 120*time.Millisecond) {
			return 18 * time.Millisecond
		}
		return 12 * time.Millisecond
	case protocol.ActionSpeedDeliberate:
		return 450 * time.Millisecond
	default:
		return 280 * time.Millisecond
	}
}
