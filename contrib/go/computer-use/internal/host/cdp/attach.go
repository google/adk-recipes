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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

// InspectedTab describes one visible browser page target discovered over CDP.
type InspectedTab struct {
	Index    int    `json:"index"`
	TargetID string `json:"target_id"`
	Title    string `json:"title"`
	URL      string `json:"url"`
	Visible  bool   `json:"visible"`
	// Media lists http(s) <video>/<audio> sources on the page (InspectText only).
	Media []InspectedMedia `json:"media,omitempty"`
	// ValidationErrors lists visible form validation messages (InspectDOM only).
	ValidationErrors []ValidationError `json:"validation_errors,omitempty"`
}

// ValidationError is one visible form validation or alert message on the page.
type ValidationError struct {
	Selector string `json:"sel,omitempty"`
	Label    string `json:"label,omitempty"`
	Message  string `json:"message"`
}

// InspectedMedia is one page media element source read from DOM properties.
type InspectedMedia struct {
	Kind      string  `json:"kind"`
	Src       string  `json:"src"`
	DurationS float64 `json:"duration_s,omitempty"`
}

// InspectedDOMItem describes one visible interactive DOM control with normalized
// 0..1000 screen coordinates so callers can drive it through standard host GUI input.
type InspectedDOMItem struct {
	Index          int      `json:"idx"`
	Tag            string   `json:"tag"`
	Role           string   `json:"role,omitempty"`
	Type           string   `json:"type,omitempty"`
	Selector       string   `json:"sel,omitempty"`
	Text           string   `json:"text,omitempty"`
	Value          string   `json:"value,omitempty"`
	ValueLen       int      `json:"value_len,omitempty"`
	ValueTruncated bool     `json:"value_truncated,omitempty"`
	Checked        *bool    `json:"checked,omitempty"`
	Disabled       bool     `json:"disabled,omitempty"`
	Offscreen      bool     `json:"offscreen,omitempty"`
	Selected       bool     `json:"selected,omitempty"`
	IsSubmit       bool     `json:"is_submit,omitempty"`
	IsSearch       bool     `json:"is_search,omitempty"`
	Secret         bool     `json:"secret,omitempty"`
	Focused        bool     `json:"focused,omitempty"`
	SubmitsField   string   `json:"submits_field,omitempty"`
	Options        []string `json:"options,omitempty"`
	X              int      `json:"x"`
	Y              int      `json:"y"`
	W              int      `json:"w"`
	H              int      `json:"h"`
}

// DecisionDOMSnapshot is the single-eval perception packet for DecisionHands:
// interactive controls with active-tab / submit / focus / empty-vs-filled /
// secret markers, occlusion filtering, deduplicated non-control page text,
// exact scroll state, and a fast structural DOMHash for 8ms observe-until-changed.
type DecisionDOMSnapshot struct {
	Tab                   InspectedTab       `json:"-"`
	Items                 []InspectedDOMItem `json:"items"`
	PageText              string             `json:"page_text"`
	FocusedID             string             `json:"focused_id"`
	FocusedField          string             `json:"focused_field"`
	FocusedValue          string             `json:"focused_value"`
	FocusedValueTruncated bool               `json:"focused_value_truncated,omitempty"`
	ActiveTab             string             `json:"active_tab"`
	CanScrollDown         bool               `json:"can_scroll_down"`
	DOMHash               string             `json:"dom_hash"`
}

// AttachedInspector is a strictly read-only, non-intrusive Chrome DevTools Protocol
// client that attaches to an existing user or sandbox Chrome instance (via HTTP
// /json/version or direct browser WebSocket such as Chrome DevToolsActivePort).
//
// It never creates, closes, activates, navigates, or resizes tabs, and never
// exposes arbitrary JS evaluation, cookies, or browser storage.
type AttachedInspector struct {
	mu                  sync.Mutex
	closed              bool
	endpoint            string // normalized http://127.0.0.1:<port> or ws://127.0.0.1:<port>/...
	browserWS           string
	conn                *websocket.Conn
	httpClient          *http.Client
	nextID              atomic.Int64
	callMu              sync.Mutex
	screenW             int
	screenH             int
	lastVisibleTargetID string
}

// NewAttachedInspector creates a read-only CDP inspector bound to endpoint
// (e.g. "http://127.0.0.1:9222", "127.0.0.1:9222", or "ws://127.0.0.1:9222/devtools/browser/...").
// Non-loopback endpoints are rejected for security.
func NewAttachedInspector(endpoint string) (*AttachedInspector, error) {
	norm, err := normalizeLoopbackCDPEndpoint(endpoint)
	if err != nil {
		return nil, err
	}
	return &AttachedInspector{
		endpoint: norm,
		httpClient: &http.Client{
			Timeout: 4 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		screenW: 1920,
		screenH: 1080,
	}, nil
}

// SetScreenSize updates the logical screen dimensions used to normalize DOM bounding boxes.
func (a *AttachedInspector) SetScreenSize(w, h int) {
	if a == nil || w <= 0 || h <= 0 {
		return
	}
	a.mu.Lock()
	a.screenW = w
	a.screenH = h
	a.mu.Unlock()
}

// Endpoint returns the configured loopback CDP endpoint.
func (a *AttachedInspector) Endpoint() string {
	if a == nil {
		return ""
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.endpoint
}

// Close closes any active browser WebSocket connection immediately (non-blocking)
// without affecting Chrome, and permanently prevents future re-dials.
func (a *AttachedInspector) Close() error {
	if a == nil {
		return nil
	}
	a.mu.Lock()
	a.closed = true
	conn := a.conn
	a.conn = nil
	a.browserWS = ""
	a.lastVisibleTargetID = ""
	a.mu.Unlock()
	if conn != nil {
		return conn.CloseNow()
	}
	return nil
}

func normalizeLoopbackCDPEndpoint(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("empty CDP endpoint")
	}
	if !strings.Contains(trimmed, "://") {
		trimmed = "http://" + trimmed
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("invalid CDP endpoint %q: %w", raw, err)
	}
	switch u.Scheme {
	case "http", "ws":
	default:
		return "", fmt.Errorf("unsupported CDP scheme %q (want http or ws)", u.Scheme)
	}
	host := strings.ToLower(u.Hostname())
	if host != "127.0.0.1" && host != "localhost" && host != "::1" {
		return "", fmt.Errorf("refusing non-loopback CDP host %q", host)
	}
	if host == "localhost" {
		// Use IP literal so Chrome's Host-header DNS-rebinding check always passes.
		port := u.Port()
		if port != "" {
			u.Host = "127.0.0.1:" + port
		} else {
			u.Host = "127.0.0.1"
		}
	}
	return strings.TrimRight(u.String(), "/"), nil
}

// DiscoverLocalEndpoint returns the explicitly opted-in local Chrome DevTools
// endpoint from ADK_COMPUTER_USE_CDP_URL (loopback-only). Returns "" when unset so
// real desktop users' personal browser sessions are never probed silently.
func DiscoverLocalEndpoint(_ context.Context) string {
	if envURL := strings.TrimSpace(os.Getenv("ADK_COMPUTER_USE_CDP_URL")); envURL != "" {
		if norm, err := normalizeLoopbackCDPEndpoint(envURL); err == nil {
			return norm
		}
	}
	return ""
}

func readDevToolsActivePortFile(path string) string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) < 2 {
		return ""
	}
	port, err := strconv.Atoi(strings.TrimSpace(lines[0]))
	if err != nil || port <= 0 || port > 65535 {
		return ""
	}
	wsPath := strings.TrimSpace(lines[1])
	if !strings.HasPrefix(wsPath, "/") {
		return ""
	}
	return fmt.Sprintf("ws://127.0.0.1:%d%s", port, wsPath)
}

func (a *AttachedInspector) resolveBrowserWS(ctx context.Context) (string, error) {
	if strings.HasPrefix(a.endpoint, "ws://") {
		return a.endpoint, nil
	}
	// Retry up to 3 times on transient Docker port-forwarding socket hangups.
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			select {
			case <-time.After(time.Duration(attempt) * 250 * time.Millisecond):
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.endpoint+"/json/version", nil)
		if err != nil {
			return "", err
		}
		resp, err := a.httpClient.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		var ver struct {
			WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
		}
		decErr := json.NewDecoder(io.LimitReader(resp.Body, 256*1024)).Decode(&ver)
		_ = resp.Body.Close()
		if decErr != nil {
			lastErr = decErr
			continue
		}
		if ver.WebSocketDebuggerURL != "" {
			if rewritten := rewriteLoopbackWS(ver.WebSocketDebuggerURL, a.endpoint); rewritten != "" {
				return rewritten, nil
			}
			lastErr = errors.New("rejected non-devtools or non-ws webSocketDebuggerUrl")
			continue
		}
		lastErr = errors.New("empty webSocketDebuggerUrl in /json/version")
	}
	return "", fmt.Errorf("resolve CDP /json/version at %s: %w", a.endpoint, lastErr)
}

// rewriteLoopbackWS preserves the external forwarded host:port (e.g. Docker's
// 127.0.0.1:9228) when Chrome inside a container advertises 127.0.0.1:9222,
// strictly requiring ws:// scheme and /devtools/ path prefix.
func rewriteLoopbackWS(rawWS, endpoint string) string {
	wu, err1 := url.Parse(rawWS)
	eu, err2 := url.Parse(endpoint)
	if err1 != nil || err2 != nil || eu.Host == "" {
		return ""
	}
	if strings.ToLower(wu.Scheme) != "ws" || !strings.HasPrefix(wu.Path, "/devtools/") {
		return ""
	}
	wu.Host = eu.Host
	return wu.String()
}

func (a *AttachedInspector) ensureConn(ctx context.Context) (*websocket.Conn, error) {
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return nil, errors.New("CDP inspector is closed")
	}
	if a.conn != nil {
		conn := a.conn
		a.mu.Unlock()
		return conn, nil
	}
	a.mu.Unlock()

	wsURL, err := a.resolveBrowserWS(ctx)
	if err != nil {
		return nil, err
	}
	var (
		conn    *websocket.Conn
		dialErr error
	)
	dialOpts := &websocket.DialOptions{HTTPClient: a.httpClient}
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			select {
			case <-time.After(time.Duration(attempt) * 250 * time.Millisecond):
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		// Never send an Origin header; Chrome accepts originless loopback CDP clients.
		conn, _, dialErr = websocket.Dial(ctx, wsURL, dialOpts)
		if dialErr == nil {
			break
		}
	}
	if dialErr != nil {
		return nil, fmt.Errorf("dial CDP browser websocket %s: %w", wsURL, dialErr)
	}
	conn.SetReadLimit(cdpReadLimit)

	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		_ = conn.CloseNow()
		return nil, errors.New("CDP inspector is closed")
	}
	if a.conn != nil {
		_ = conn.CloseNow()
		conn = a.conn
	} else {
		a.conn = conn
		a.browserWS = wsURL
	}
	a.mu.Unlock()
	return conn, nil
}

func (a *AttachedInspector) dropConn(failed *websocket.Conn) {
	a.mu.Lock()
	if a.conn == failed {
		a.conn = nil
	}
	a.mu.Unlock()
	if failed != nil {
		_ = failed.CloseNow()
	}
}

func (a *AttachedInspector) call(
	ctx context.Context,
	sessionID, method string,
	params map[string]any,
) (json.RawMessage, error) {
	a.callMu.Lock()
	defer a.callMu.Unlock()

	conn, err := a.ensureConn(ctx)
	if err != nil {
		return nil, err
	}
	res, err := a.callOnce(ctx, conn, sessionID, method, params)
	if err != nil && ctx.Err() == nil && sessionID == "" {
		a.dropConn(conn)
		conn, err2 := a.ensureConn(ctx)
		if err2 != nil {
			return nil, err
		}
		return a.callOnce(ctx, conn, sessionID, method, params)
	}
	return res, err
}

func (a *AttachedInspector) callOnce(
	ctx context.Context,
	conn *websocket.Conn,
	sessionID, method string,
	params map[string]any,
) (json.RawMessage, error) {
	id := a.nextID.Add(1)
	req := map[string]any{
		"id":     id,
		"method": method,
	}
	if sessionID != "" {
		req["sessionId"] = sessionID
	}
	if params != nil {
		req["params"] = params
	}
	raw, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	if err := conn.Write(ctx, websocket.MessageText, raw); err != nil {
		a.dropConn(conn)
		return nil, err
	}
	for {
		_, msgBytes, err := conn.Read(ctx)
		if err != nil {
			a.dropConn(conn)
			return nil, err
		}
		var resp struct {
			ID     int64           `json:"id"`
			Result json.RawMessage `json:"result"`
			Error  *struct {
				Code    int    `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(msgBytes, &resp); err != nil {
			continue
		}
		if resp.ID != id {
			// Skip async CDP events.
			continue
		}
		if resp.Error != nil {
			return nil, fmt.Errorf("cdp %s error (%d): %s", method, resp.Error.Code, resp.Error.Message)
		}
		return resp.Result, nil
	}
}

// InspectTabs lists all open Chrome page targets without activating or modifying them.
func (a *AttachedInspector) InspectTabs(ctx context.Context) ([]InspectedTab, error) {
	raw, err := a.call(ctx, "", "Target.getTargets", nil)
	if err != nil {
		return nil, err
	}
	var out struct {
		TargetInfos []struct {
			TargetID string `json:"targetId"`
			Type     string `json:"type"`
			Title    string `json:"title"`
			URL      string `json:"url"`
		} `json:"targetInfos"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	tabs := make([]InspectedTab, 0, len(out.TargetInfos))
	for _, ti := range out.TargetInfos {
		if ti.Type != "page" {
			continue
		}
		// Skip internal DevTools/blank helper pages unless they are the only tab.
		if strings.HasPrefix(ti.URL, "devtools://") || strings.HasPrefix(ti.URL, "chrome-extension://") {
			continue
		}
		tabs = append(tabs, InspectedTab{
			Index:    len(tabs),
			TargetID: ti.TargetID,
			Title:    ti.Title,
			URL:      ti.URL,
		})
	}
	return tabs, nil
}

func (a *AttachedInspector) withPageSession(
	ctx context.Context,
	targetID string,
	fn func(sessionID string) error,
) error {
	attachRaw, err := a.call(ctx, "", "Target.attachToTarget", map[string]any{
		"targetId": targetID,
		"flatten":  true,
	})
	if err != nil {
		return err
	}
	var attached struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(attachRaw, &attached); err != nil || attached.SessionID == "" {
		return errors.New("Target.attachToTarget returned empty sessionId")
	}
	defer func() {
		detCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_, _ = a.call(detCtx, "", "Target.detachFromTarget", map[string]any{
			"sessionId": attached.SessionID,
		})
	}()
	return fn(attached.SessionID)
}

func (a *AttachedInspector) invalidateVisibleTargetCache() {
	if a == nil {
		return
	}
	a.mu.Lock()
	a.lastVisibleTargetID = ""
	a.mu.Unlock()
}

func (a *AttachedInspector) pickTarget(ctx context.Context, tabIdx int) (InspectedTab, error) {
	tabs, err := a.InspectTabs(ctx)
	if err != nil {
		return InspectedTab{}, err
	}
	if len(tabs) == 0 {
		a.invalidateVisibleTargetCache()
		return InspectedTab{}, errors.New("no open Chrome page tabs")
	}
	if tabIdx >= 0 {
		if tabIdx >= len(tabs) {
			return InspectedTab{}, fmt.Errorf("tab index %d out of range (open tabs: %d)", tabIdx, len(tabs))
		}
		return tabs[tabIdx], nil
	}
	// Fast path: re-verify the last known visible targetID in 1 RPC before
	// scanning every open tab (avoids N*3 serial attach/eval/detach RPCs).
	a.mu.Lock()
	cachedID := a.lastVisibleTargetID
	a.mu.Unlock()
	if cachedID != "" {
		for _, tab := range tabs {
			if tab.TargetID != cachedID {
				continue
			}
			visible := false
			_ = a.withPageSession(ctx, tab.TargetID, func(sid string) error {
				val, err := a.evalReadOnlyString(ctx, sid, "document.visibilityState")
				if err == nil && val == "visible" {
					visible = true
				}
				return nil
			})
			if visible {
				tab.Visible = true
				return tab, nil
			}
			break
		}
		a.invalidateVisibleTargetCache()
	}
	// Auto-select the visible tab (document.visibilityState === 'visible') without activating any tab.
	for _, tab := range tabs {
		if tab.TargetID == cachedID {
			continue
		}
		visible := false
		_ = a.withPageSession(ctx, tab.TargetID, func(sid string) error {
			val, err := a.evalReadOnlyString(ctx, sid, "document.visibilityState")
			if err == nil && val == "visible" {
				visible = true
			}
			return nil
		})
		if visible {
			tab.Visible = true
			a.mu.Lock()
			a.lastVisibleTargetID = tab.TargetID
			a.mu.Unlock()
			return tab, nil
		}
	}
	return tabs[0], nil
}

func (a *AttachedInspector) evalReadOnlyString(ctx context.Context, sessionID, expr string) (string, error) {
	raw, err := a.call(ctx, sessionID, "Runtime.evaluate", map[string]any{
		"expression":    expr,
		"returnByValue": true,
		"awaitPromise":  false,
	})
	if err != nil {
		return "", err
	}
	var out struct {
		Result struct {
			Type  string `json:"type"`
			Value any    `json:"value"`
		} `json:"result"`
		ExceptionDetails *struct {
			Text string `json:"text"`
		} `json:"exceptionDetails"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", err
	}
	if out.ExceptionDetails != nil {
		return "", errors.New(out.ExceptionDetails.Text)
	}
	switch v := out.Result.Value.(type) {
	case string:
		return v, nil
	default:
		b, _ := json.Marshal(v)
		return string(b), nil
	}
}

// InspectText returns the tab metadata and rendered visible text (document.body.innerText)
// of the selected or currently visible Chrome tab.
func (a *AttachedInspector) InspectText(ctx context.Context, tabIdx int, maxChars int) (InspectedTab, string, error) {
	if maxChars <= 0 {
		maxChars = 8000
	}
	tab, err := a.pickTarget(ctx, tabIdx)
	if err != nil {
		return InspectedTab{}, "", err
	}
	var pageText string
	err = a.withPageSession(ctx, tab.TargetID, func(sid string) error {
		expr := fmt.Sprintf(`(() => {
			const t = (document.body && document.body.innerText) ? document.body.innerText : '';
			return t.replace(/\r/g, '').replace(/\n{3,}/g, '\n\n').trim().slice(0, %d);
		})()`, maxChars)
		val, e := a.evalReadOnlyString(ctx, sid, expr)
		if e != nil {
			return e
		}
		pageText = val
		// Media sources come from DOM properties in a separate read-only call so page text cannot spoof them.
		if raw, e := a.evalReadOnlyString(ctx, sid, inspectMediaExpr); e == nil {
			tab.Media = parseInspectedMedia(raw)
		}
		return nil
	})
	return tab, pageText, err
}

// inspectMediaExpr lists up to 6 <video>/<audio> http(s) sources via property reads only.
const inspectMediaExpr = `(() => {
	const out = [];
	const els = Array.from(document.getElementsByTagName('video')).concat(Array.from(document.getElementsByTagName('audio')));
	for (const el of els) {
		if (out.length >= 6) break;
		let src = el.currentSrc || el.src || '';
		if (!src) {
			for (const s of Array.from(el.getElementsByTagName('source'))) {
				if (s.src) { src = s.src; break; }
			}
		}
		if (!/^https?:\/\//i.test(src) || src.length > 2048) continue;
		out.push({kind: el.tagName.toLowerCase(), src: src, duration_s: Number.isFinite(el.duration) ? Math.round(el.duration * 10) / 10 : 0});
	}
	return JSON.stringify(out);
})()`

func parseInspectedMedia(raw string) []InspectedMedia {
	var items []InspectedMedia
	if json.Unmarshal([]byte(raw), &items) != nil {
		return nil
	}
	out := items[:0]
	for _, m := range items {
		u, err := url.Parse(m.Src)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			continue
		}
		out = append(out, m)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// InspectDOM returns visible interactive DOM elements with normalized 0..1000 screen
// coordinates so the agent can inspect labels/values/options and click via standard GUI tools.
func (a *AttachedInspector) InspectDOM(
	ctx context.Context,
	tabIdx int,
	filter string,
	maxItems int,
) (InspectedTab, []InspectedDOMItem, error) {
	if maxItems <= 0 || maxItems > 200 {
		maxItems = 100
	}
	tab, err := a.pickTarget(ctx, tabIdx)
	if err != nil {
		return InspectedTab{}, nil, err
	}
	a.mu.Lock()
	sw, sh := a.screenW, a.screenH
	a.mu.Unlock()

	filterJSON, _ := json.Marshal(strings.ToLower(strings.TrimSpace(filter)))
	var items []InspectedDOMItem
	err = a.withPageSession(ctx, tab.TargetID, func(sid string) error {
		expr := fmt.Sprintf(`(() => {
			const flt = %s;
			const maxN = %d;
			const rawSW = (window.screen && window.screen.width) || %d;
			const rawSH = (window.screen && window.screen.height) || %d;
			const vw = window.innerWidth || rawSW;
			const vh = window.innerHeight || rawSH;
			const headlessViewport = (vw > rawSW || vh > rawSH || navigator.webdriver === true);
			const sw = headlessViewport ? vw : rawSW;
			const sh = headlessViewport ? vh : rawSH;
			const sx = headlessViewport ? 0 : (typeof window.screenX === 'number' ? window.screenX : 0);
			const sy = headlessViewport ? 0 : (typeof window.screenY === 'number' ? window.screenY : 0);
			const chromeTop = headlessViewport ? 0 : Math.max(0, (window.outerHeight || vh) - vh);
			const chromeLeft = headlessViewport ? 0 : Math.max(0, Math.round(((window.outerWidth || vw) - vw) / 2));
			const sel = 'a[href],button,input,select,textarea,[role="button"],[role="link"],[role="tab"],[role="menuitem"],[role="option"],[role="checkbox"],[role="radio"],[role="combobox"],[role="textbox"],[contenteditable="true"],[tabindex]:not([tabindex="-1"])';
			const out = [];
			function collectDoc(doc, offX, offY) {
				if (!doc || out.length >= maxN) return;
				const roots = [doc];
				const allNodes = [];
				for (let ri = 0; ri < roots.length && allNodes.length < 400; ri++) {
					const root = roots[ri];
					const found = root.querySelectorAll(sel);
					for (let k = 0; k < found.length; k++) allNodes.push(found[k]);
					const hosts = root.querySelectorAll('*');
					for (let k = 0; k < hosts.length && roots.length < 30; k++) {
						if (hosts[k].shadowRoot) roots.push(hosts[k].shadowRoot);
					}
				}
				const win = doc.defaultView || window;
				for (let i = 0; i < allNodes.length && out.length < maxN; i++) {
					const el = allNodes[i];
					const st = win.getComputedStyle(el);
					if (!st || st.display === 'none' || st.visibility === 'hidden' || parseFloat(st.opacity) === 0 || st.pointerEvents === 'none') continue;
					const r = el.getBoundingClientRect();
					if (r.width < 2 || r.height < 2) continue;
					const vx = offX + r.left + r.width / 2;
					const vy = offY + r.top + r.height / 2;
					if (vy < 0 || vy > window.innerHeight || vx < 0 || vx > window.innerWidth) continue;
					// Occlusion check: skip controls covered by a foreground modal/popup.
					const topEl = doc.elementFromPoint(r.left + r.width / 2, r.top + r.height / 2);
					if (topEl && topEl !== el && !el.contains(topEl) && !topEl.contains(el)) continue;
					const tag = el.tagName.toLowerCase();
					const role = el.getAttribute('role') || '';
					const typ = (tag === 'input') ? (el.type || 'text') : '';
					let text = (el.getAttribute('aria-label') || el.innerText || el.textContent || el.getAttribute('placeholder') || el.getAttribute('title') || '').replace(/\s+/g, ' ').trim();
					if (text.length > 120) text = text.slice(0, 120);
					let val = '';
					if (tag === 'input' || tag === 'textarea' || tag === 'select') {
						const ac = String(el.getAttribute('autocomplete') || '').toLowerCase().trim();
						const redactVal = (tag === 'input' && typ === 'password') || (ac !== '' && ac.split(/\s+/).some(tk => tk.startsWith('cc-') || tk === 'one-time-code' || tk === 'current-password' || tk === 'new-password'));
						val = redactVal ? '***' : String(el.value || '').slice(0, 80);
					}
					let opts = [];
					if (tag === 'select' && el.options) {
						for (let j = 0; j < el.options.length && j < 15; j++) {
							opts.push(String(el.options[j].text || '').trim().slice(0, 50));
						}
					}
					if (flt) {
						const hay = (tag + ' ' + role + ' ' + text + ' ' + val + ' ' + opts.join(' ')).toLowerCase();
						if (!hay.includes(flt)) continue;
					}
					const cx = Math.max(0, Math.min(1000, Math.round(((sx + chromeLeft + vx) / sw) * 1000)));
					const cy = Math.max(0, Math.min(1000, Math.round(((sy + chromeTop + vy) / sh) * 1000)));
					const nw = Math.max(1, Math.min(1000, Math.round((r.width / sw) * 1000)));
					const nh = Math.max(1, Math.min(1000, Math.round((r.height / sh) * 1000)));
					const item = { idx: out.length, tag, role, type: typ, text, value: val, disabled: !!el.disabled, x: cx, y: cy, w: nw, h: nh };
					if (tag === 'input' && (typ === 'checkbox' || typ === 'radio')) item.checked = !!el.checked;
					if (opts.length > 0) item.options = opts;
					out.push(item);
				}
				const iframes = doc.querySelectorAll('iframe');
				for (let fi = 0; fi < iframes.length && out.length < maxN; fi++) {
					try {
						const fdoc = iframes[fi].contentDocument;
						const fr = iframes[fi].getBoundingClientRect();
						if (fdoc && fr.width > 10 && fr.height > 10) collectDoc(fdoc, offX + fr.left, offY + fr.top);
					} catch (_) {}
				}
			}
			collectDoc(document, 0, 0);
			return JSON.stringify(out);
		})()`, string(filterJSON), maxItems, sw, sh)
		val, e := a.evalReadOnlyString(ctx, sid, expr)
		if e != nil {
			return e
		}
		if e := json.Unmarshal([]byte(val), &items); e != nil {
			return e
		}
		tab.ValidationErrors = a.evalValidationErrors(ctx, sid)
		return nil
	})
	return tab, items, err
}

// InspectDecisionSnapshot captures interactive controls, deduplicated page
// text, focused input, active tab, scroll state, and a structural DOMHash in
// ONE single Runtime.evaluate call (cutting ~10 sequential CDP RPCs to 1).
func (a *AttachedInspector) InspectDecisionSnapshot(
	ctx context.Context,
	tabIdx, maxItems, maxTextChars int,
) (DecisionDOMSnapshot, error) {
	if maxItems <= 0 || maxItems > 250 {
		maxItems = 160
	}
	if maxTextChars <= 0 {
		maxTextChars = 2400
	}
	tab, err := a.pickTarget(ctx, tabIdx)
	if err != nil {
		return DecisionDOMSnapshot{}, err
	}
	a.mu.Lock()
	sw, sh := a.screenW, a.screenH
	a.mu.Unlock()

	var snap DecisionDOMSnapshot
	err = a.withPageSession(ctx, tab.TargetID, func(sid string) error {
		expr := fmt.Sprintf(`(() => {
			const maxN = %d;
			const maxTxt = %d;
			const rawSW = (window.screen && window.screen.width) || %d;
			const rawSH = (window.screen && window.screen.height) || %d;
			const vw = window.innerWidth || rawSW;
			const vh = window.innerHeight || rawSH;
			const headless = (vw > rawSW || vh > rawSH || navigator.webdriver === true);
			const sw = headless ? vw : rawSW;
			const sh = headless ? vh : rawSH;
			const sx = headless ? 0 : (typeof window.screenX === 'number' ? window.screenX : 0);
			const sy = headless ? 0 : (typeof window.screenY === 'number' ? window.screenY : 0);
			const chromeTop = headless ? 0 : Math.max(0, (window.outerHeight || vh) - vh);
			const chromeLeft = headless ? 0 : Math.max(0, Math.round(((window.outerWidth || vw) - vw) / 2));

			const clean = (s) => String(s || '').replace(/\s+/g, ' ').trim();
			const isSensitiveLabel = (s) => {
				const low = clean(s).toLowerCase();
				if (!low) return false;
				const subs = ['password','passwd','passcode','passphrase','one-time','credit card','card number','cardnumber','api key','apikey','private key'];
				for (let k = 0; k < subs.length; k++) {
					if (low.includes(subs[k])) return true;
				}
				// Whole-token matching so "businessName", "className", "Secretary", "Footprint" never false-positive!
				return /(^|[^a-z0-9])(secret|secrets|cvv|cvc|ssn|2fa|otp|pin|mfa)([^a-z0-9]|$)/.test(low);
			};
			const isSecret = (el, tag, typ, lbl) => {
				if (tag === 'input' && typ === 'password') return true;
				const ac = clean(el.getAttribute && el.getAttribute('autocomplete')).toLowerCase();
				if (ac !== '' && ac.split(/\s+/).some(tk => tk.startsWith('cc-') || tk === 'one-time-code' || tk === 'current-password' || tk === 'new-password')) return true;
				const nm = clean(el.getAttribute && el.getAttribute('name'));
				const ph = clean(el.getAttribute && el.getAttribute('placeholder'));
				return isSensitiveLabel(lbl) || isSensitiveLabel(nm) || isSensitiveLabel(ph);
			};
			const assocLabel = (el) => {
				if (el.labels && el.labels.length > 0) {
					const t = clean(el.labels[0].innerText || el.labels[0].textContent || '');
					if (t) return t;
				}
				return '';
			};
			const labelOf = (el) => clean(
				(el.getAttribute && el.getAttribute('aria-label')) ||
				assocLabel(el) ||
				el.innerText || el.textContent ||
				(el.getAttribute && el.getAttribute('placeholder')) ||
				(el.getAttribute && el.getAttribute('title')) ||
				el.id || ''
			).slice(0, 100);
			const isEditableText = (el, tag, typ, role) => {
				if (tag === 'textarea' || el.isContentEditable || role === 'textbox' || role === 'searchbox') return true;
				if (tag === 'input') {
					return typ === '' || typ === 'text' || typ === 'search' || typ === 'email' || typ === 'url' || typ === 'tel' || typ === 'number';
				}
				return false;
			};

			// P1 #8: descend through open shadow roots to find the real focused element.
			let ae = document.activeElement;
			for (let depth = 0; depth < 8 && ae && ae.shadowRoot && ae.shadowRoot.activeElement; depth++) {
				ae = ae.shadowRoot.activeElement;
			}
			const sel = 'a[href],button,input,select,textarea,[role="button"],[role="link"],[role="tab"],[role="menuitem"],[role="option"],[role="checkbox"],[role="radio"],[role="combobox"],[role="textbox"],[role="searchbox"],[contenteditable="true"],[tabindex]:not([tabindex="-1"])';
			// Collect document + open shadow roots first, then prioritize modals across ALL roots.
			const roots = [document];
			for (let ri = 0; ri < roots.length && ri < 24; ri++) {
				const root = roots[ri];
				const all = root.querySelectorAll ? root.querySelectorAll('*') : [];
				for (let k = 0; k < all.length && roots.length < 24; k++) {
					if (all[k].shadowRoot) roots.push(all[k].shadowRoot);
				}
			}
			const orderedNodes = [];
			const seenEl = new Set();
			const pushNode = (n) => {
				if (!n || seenEl.has(n)) return;
				seenEl.add(n);
				orderedNodes.push(n);
			};
			for (let ri = roots.length - 1; ri >= 0; ri--) {
				const modals = roots[ri].querySelectorAll ? roots[ri].querySelectorAll('[role="dialog"],[role="alertdialog"],[aria-modal="true"],dialog[open]') : [];
				for (let mi = modals.length - 1; mi >= 0; mi--) {
					const mNodes = modals[mi].querySelectorAll(sel);
					for (let k = 0; k < mNodes.length; k++) pushNode(mNodes[k]);
				}
			}
			for (let ri = 0; ri < roots.length; ri++) {
				const found = roots[ri].querySelectorAll ? roots[ri].querySelectorAll(sel) : [];
				for (let k = 0; k < found.length; k++) pushNode(found[k]);
			}

			// Shadow-DOM-aware hit test: verifies light-DOM overlay doesn't cover the element/host
			// and verifies the element (or its associated <label>) is visible in its own root.
			const isVisibleAtPoint = (el, vx, vy) => {
				const sameControl = (hit, target) => {
					if (!hit) return true;
					if (hit === target || target.contains(hit)) return true;
					// Allow styled <label> wrappers (e.g. custom checkbox spans) without letting body::before pass.
					if (hit !== document.body && hit !== document.documentElement) {
						const lbl = hit.closest && hit.closest('label');
						if (lbl && lbl.contains(target)) return true;
						if (hit.tagName && /^(A|BUTTON|LABEL)$/i.test(hit.tagName) && hit.contains(target)) return true;
					}
					return false;
				};
				const root = el.getRootNode && el.getRootNode();
				if (root && root !== document && root.host) {
					// Walk up to top-most shadow host and confirm light-DOM point hits it.
					let host = root.host;
					while (host && host.getRootNode && host.getRootNode() !== document && host.getRootNode().host) {
						host = host.getRootNode().host;
					}
					const topDoc = document.elementFromPoint(vx, vy);
					if (topDoc && topDoc !== host && !host.contains(topDoc)) return false;
					if (typeof root.elementFromPoint === 'function') {
						const topShadow = root.elementFromPoint(vx, vy);
						if (!sameControl(topShadow, el)) return false;
					}
					return true;
				}
				const topEl = document.elementFromPoint(vx, vy);
				return sameControl(topEl, el);
			};

			const items = [];
			const seenPos = new Set();
			const ctrlLabels = new Set();
			const rootIndex = new Map();
			for (let ri = 0; ri < roots.length; ri++) rootIndex.set(roots[ri], ri);
			let activeTab = '';
			let focusedID = '';
			let focusedField = '';
			let focusedValue = '';
			let focusedValueTruncated = false;

			for (let i = 0; i < orderedNodes.length && items.length < maxN; i++) {
				const el = orderedNodes[i];
				// Viewport rect check BEFORE getComputedStyle.
				const r = el.getBoundingClientRect();
				if (r.width < 4 || r.height < 4) continue;
				const vx = r.left + r.width / 2;
				const vy = r.top + r.height / 2;
				if (vx < 0 || vx > vw || vy < 0 || vy > vh) continue;
				const cs = window.getComputedStyle(el);
				if (!cs || cs.display === 'none' || cs.visibility === 'hidden' || cs.pointerEvents === 'none' || parseFloat(cs.opacity || '1') < 0.05) continue;
				// Occlusion guard (P0 #5 + P1 #8 shadow-DOM-aware): skip controls hidden behind modals/overlays.
				if (!isVisibleAtPoint(el, vx, vy)) continue;

				const tag = (el.tagName || '').toLowerCase();
				const typ = (tag === 'input') ? String(el.type || 'text').toLowerCase() : '';
				if (tag === 'input' && typ === 'hidden') continue;
				const role = clean(el.getAttribute && el.getAttribute('role')).toLowerCase();
				const text = labelOf(el);
				if (text) ctrlLabels.add(text.toLowerCase());

				const cx = Math.max(0, Math.min(1000, Math.round(((sx + chromeLeft + vx) / sw) * 1000)));
				const cy = Math.max(0, Math.min(1000, Math.round(((sy + chromeTop + vy) / sh) * 1000)));
				const nw = Math.max(1, Math.min(1000, Math.round((r.width / sw) * 1000)));
				const nh = Math.max(1, Math.min(1000, Math.round((r.height / sh) * 1000)));
				const pkey = cx + ',' + cy + ',' + tag + ',' + text;
				if (seenPos.has(pkey)) continue;
				seenPos.add(pkey);

				const secret = isSecret(el, tag, typ, text);
				let rawVal = '';
				if (tag === 'input' || tag === 'textarea' || tag === 'select') {
					rawVal = secret ? '' : String(el.value || '');
				} else if (el.isContentEditable) {
					rawVal = secret ? '' : clean(el.innerText || '');
				}
				const valLen = secret ? 0 : rawVal.length;
				const valTrunc = !secret && valLen > 80;
				const val = secret ? '***' : rawVal.slice(0, 80);
				const isTab = role === 'tab' || (el.className && String(el.className).includes('tab'));
				const selected = (el.getAttribute && (el.getAttribute('aria-selected') === 'true' || el.getAttribute('aria-current') === 'page' || el.getAttribute('aria-current') === 'true')) ||
					(isTab && el.classList && el.classList.contains('active'));
				if (selected && isTab && text) activeTab = text;

				const isSubmit = (tag === 'button' && String(el.type || '').toLowerCase() === 'submit') || (tag === 'input' && typ === 'submit');
				let submitsField = '';
				if (isSubmit && el.form) {
					const fi = el.form.querySelector('input:not([type="hidden"]):not([type="submit"]),textarea');
					if (fi) submitsField = labelOf(fi).slice(0, 60);
				}
				// P1 #7: strict search check — never substring-match words like "research-grant".
				const isSearch = typ === 'search' || role === 'searchbox' ||
					(tag === 'input' && typ === 'text' && !!(el.closest && el.closest('form[role="search"],[role="search"]')));

				// P1 #15 + P2: scope shadow-root IDs by root index so duplicate #input across
				// shadow roots never collide on focus verification; keep id-less inputs stable.
				const ri = rootIndex.get(el.getRootNode && el.getRootNode()) || 0;
				const rootPrefix = ri > 0 ? ('r' + ri + ':') : '';
				const stableKey = clean(el.getAttribute && el.getAttribute('name')) || clean(el.getAttribute && el.getAttribute('placeholder')) || text.slice(0, 24) || typ;
				const stableSel = el.id ? (rootPrefix + '#' + el.id) : (rootPrefix + tag + ':' + stableKey + ':' + Math.round(cx / 10) + ',' + Math.round(cy / 10));
				const isFocused = (el === ae);
				if (isFocused && !secret && isEditableText(el, tag, typ, role)) {
					focusedID = stableSel;
					focusedField = text || el.id || tag;
					focusedValue = val;
					focusedValueTruncated = valTrunc;
				}

				const item = {
					idx: items.length, tag, role, type: typ, sel: stableSel, text, value: val,
					value_len: valLen, value_truncated: valTrunc,
					disabled: !!el.disabled, selected: !!selected, is_submit: !!isSubmit,
					is_search: !!isSearch, secret: !!secret, focused: !!isFocused,
					submits_field: submitsField, x: cx, y: cy, w: nw, h: nh
				};
				if (tag === 'input' && (typ === 'checkbox' || typ === 'radio')) item.checked = !!el.checked;
				items.push(item);
			}

			// Collect deduplicated visible non-control page text (excluding inputs/textareas).
			const textBlocks = [];
			const seenTxt = new Set();
			let textLen = 0;
			const tw = document.createTreeWalker(document.body || document.documentElement, NodeFilter.SHOW_TEXT);
			let n;
			while ((n = tw.nextNode()) && textLen < maxTxt && textBlocks.length < 80) {
				const raw = clean(n.nodeValue);
				if (raw.length < 2) continue;
				const p = n.parentElement;
				if (!p) continue;
				const ptag = (p.tagName || '').toLowerCase();
				if (ptag === 'script' || ptag === 'style' || ptag === 'noscript' || ptag === 'input' || ptag === 'textarea' || ptag === 'button' || ptag === 'select') continue;
				if (p.closest && p.closest('button,input,textarea,select,[contenteditable="true"]')) continue;
				const pr = p.getBoundingClientRect();
				if (pr.width < 2 || pr.height < 2 || pr.bottom < 0 || pr.top > vh || pr.right < 0 || pr.left > vw) continue;
				const pcs = window.getComputedStyle(p);
				if (!pcs || pcs.display === 'none' || pcs.visibility === 'hidden') continue;
				const low = raw.toLowerCase();
				if (ctrlLabels.has(low) || seenTxt.has(low)) continue;
				seenTxt.add(low);
				const chunk = raw.slice(0, 200);
				textBlocks.push(chunk);
				textLen += chunk.length + 1;
			}

			const scrollY = Math.round(window.scrollY || document.documentElement.scrollTop || 0);
			const scrollH = Math.round((document.documentElement && document.documentElement.scrollHeight) || vh);
			const canScrollDown = (scrollY + vh) < (scrollH - 8);
			const sigParts = [
				location.href, scrollY, activeTab, focusedField, focusedValue.length,
				items.map(it => it.text + ':' + it.x + ',' + it.y + ':' + (it.checked ? '1' : '0') + ':' + (it.selected ? 's' : '') + ':' + it.value.length).join('|'),
				textBlocks.slice(0, 12).join('|')
			];
			return JSON.stringify({
				items,
				page_text: textBlocks.join('\n'),
				focused_id: focusedID,
				focused_field: focusedField,
				focused_value: focusedValue,
				focused_value_truncated: focusedValueTruncated,
				active_tab: activeTab,
				can_scroll_down: canScrollDown,
				dom_hash: sigParts.join('##')
			});
		})()`, maxItems, maxTextChars, sw, sh)
		val, e := a.evalReadOnlyString(ctx, sid, expr)
		if e != nil {
			return e
		}
		if e := json.Unmarshal([]byte(val), &snap); e != nil {
			return e
		}
		snap.Tab = tab
		return nil
	})
	return snap, err
}
