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

package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"iter"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/session"

	"github.com/google/adk-recipes/core/go/computer-use/internal/decisions"
	"github.com/google/adk-recipes/core/go/computer-use/internal/fastpath"
	"github.com/google/adk-recipes/core/go/computer-use/internal/host/cdp"
	"github.com/google/adk-recipes/core/go/computer-use/internal/live"
	"github.com/google/adk-recipes/core/go/computer-use/internal/overlays"
	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/core/go/computer-use/internal/safety"
	"github.com/google/adk-recipes/core/go/computer-use/internal/server"
	"github.com/google/adk-recipes/core/go/computer-use/internal/store"
)

// cujScoreRow captures one CUJ/Path outcome for the final structured scorecard.
type cujScoreRow struct {
	ID      string
	Name    string
	Pass    bool
	Latency string
	Details string
}

// cujHostWSProxy transparently proxies /host WebSocket frames between the real
// paired cdp.Host and server.Hub while letting tests inject real production
// /host JSON messages (e.g., user_text, confirm_respond) without opening a
// competing /host connection or calling test-only Hub shortcuts.
type cujHostWSProxy struct {
	hubWSBase string
	fallback  http.Handler

	mu        sync.Mutex
	upstream  *websocket.Conn
	upWriteMu sync.Mutex
	readyOnce sync.Once
	readyCh   chan struct{}
}

func newCUJHostWSProxy(hubHTTPURL string, fallback http.Handler) *cujHostWSProxy {
	return &cujHostWSProxy{
		hubWSBase: "ws" + strings.TrimPrefix(hubHTTPURL, "http"),
		fallback:  fallback,
		readyCh:   make(chan struct{}),
	}
}

func (p *cujHostWSProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/host" {
		p.fallback.ServeHTTP(w, r)
		return
	}
	down, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return
	}
	down.SetReadLimit(1 << 20)
	defer func() { _ = down.CloseNow() }()

	dialHeader := http.Header{}
	if hid := r.Header.Get("X-ADK-CU-Host-Id"); hid != "" {
		dialHeader.Set("X-ADK-CU-Host-Id", hid)
	}
	target := p.hubWSBase + r.URL.RequestURI()
	up, _, err := websocket.Dial(r.Context(), target, &websocket.DialOptions{HTTPHeader: dialHeader})
	if err != nil {
		return
	}
	up.SetReadLimit(1 << 20)
	defer func() { _ = up.CloseNow() }()

	p.mu.Lock()
	p.upstream = up
	p.mu.Unlock()
	p.readyOnce.Do(func() { close(p.readyCh) })

	pumpCtx, cancel := context.WithCancel(r.Context())
	defer cancel()

	var wg sync.WaitGroup
	wg.Add(2)
	// Downstream (cdpHost) -> Upstream (Hub /host)
	go func() {
		defer wg.Done()
		defer cancel()
		for {
			mt, data, err := down.Read(pumpCtx)
			if err != nil {
				return
			}
			p.upWriteMu.Lock()
			werr := up.Write(pumpCtx, mt, data)
			p.upWriteMu.Unlock()
			if werr != nil {
				return
			}
		}
	}()
	// Upstream (Hub /host) -> Downstream (cdpHost)
	go func() {
		defer wg.Done()
		defer cancel()
		for {
			mt, data, err := up.Read(pumpCtx)
			if err != nil {
				return
			}
			if err := down.Write(pumpCtx, mt, data); err != nil {
				return
			}
		}
	}()
	wg.Wait()
}

func (p *cujHostWSProxy) WaitReady(ctx context.Context, timeout time.Duration) error {
	select {
	case <-p.readyCh:
		return nil
	case <-time.After(timeout):
		return errors.New("timeout waiting for /host proxy connection")
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (p *cujHostWSProxy) SendHostJSON(ctx context.Context, payload map[string]any) error {
	p.mu.Lock()
	up := p.upstream
	p.mu.Unlock()
	if up == nil {
		return errors.New("/host proxy upstream not connected")
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	p.upWriteMu.Lock()
	defer p.upWriteMu.Unlock()
	return up.Write(ctx, websocket.MessageText, raw)
}

// cujChromeInspector drives a real headless Chrome page via raw CDP WebSocket
// while capturing Runtime.exceptionThrown, Runtime.consoleAPICalled (error),
// Console.messageAdded (error), and Log.entryAdded (error) events.
type cujChromeInspector struct {
	cmd         *exec.Cmd
	userDataDir string
	baseHTTP    string
	targetID    string
	conn        *websocket.Conn
	writeMu     sync.Mutex
	nextID      atomic.Int64
	pending     sync.Map // int64 -> chan cujCDPResp
	done        chan struct{}

	errMu   sync.Mutex
	errList []string
	errSeen map[string]struct{}
	closed  bool
}

type cujCDPResp struct {
	ID     int64           `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

func launchCUJChromeInspector(ctx context.Context, width, height int) (*cujChromeInspector, error) {
	chromeBin, err := cdp.FindChrome("")
	if err != nil {
		return nil, err
	}
	userDataDir, err := os.MkdirTemp("", "adk-computer-use-cuj-ui-*")
	if err != nil {
		return nil, fmt.Errorf("create temp user-data-dir: %w", err)
	}

	args := []string{
		"--user-data-dir=" + userDataDir,
		fmt.Sprintf("--window-size=%d,%d", width, height),
		"--remote-debugging-port=0",
		"--password-store=basic",
		"--no-proxy-server",
		"--no-first-run",
		"--no-default-browser-check",
		"--disable-background-networking",
		"--disable-sync",
		"--disable-extensions",
		"--disable-gpu",
		"--disable-dev-shm-usage",
		"--headless=new",
		"about:blank",
	}
	cmd := exec.Command(chromeBin, args...)
	stderr, err := cmd.StderrPipe()
	if err != nil {
		_ = os.RemoveAll(userDataDir)
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		_ = os.RemoveAll(userDataDir)
		return nil, fmt.Errorf("start chrome: %w", err)
	}

	ci := &cujChromeInspector{
		cmd:         cmd,
		userDataDir: userDataDir,
		done:        make(chan struct{}),
		errSeen:     make(map[string]struct{}),
	}

	browserWS, err := waitCUJDevToolsWS(ctx, stderr, userDataDir)
	if err != nil {
		_ = ci.Close()
		return nil, fmt.Errorf("wait for DevTools WS: %w", err)
	}
	baseHTTP, err := cdp.BrowserWSBaseHTTP(browserWS)
	if err != nil {
		_ = ci.Close()
		return nil, fmt.Errorf("browser WS base HTTP: %w", err)
	}
	ci.baseHTTP = baseHTTP
	pageWS, err := resolveCUJPageTarget(ctx, browserWS)
	if err != nil {
		_ = ci.Close()
		return nil, fmt.Errorf("resolve page target: %w", err)
	}

	conn, _, err := websocket.Dial(ctx, pageWS, nil)
	if err != nil {
		_ = ci.Close()
		return nil, fmt.Errorf("dial page CDP websocket: %w", err)
	}
	conn.SetReadLimit(16 << 20)
	ci.conn = conn
	go ci.readLoop()

	_, _ = ci.call(ctx, "Page.enable", nil)
	_, _ = ci.call(ctx, "Runtime.enable", nil)
	_, _ = ci.call(ctx, "Console.enable", nil)
	_, _ = ci.call(ctx, "Log.enable", nil)
	_, _ = ci.call(ctx, "Emulation.setDeviceMetricsOverride", map[string]any{
		"width":             width,
		"height":            height,
		"deviceScaleFactor": 1,
		"mobile":            false,
	})
	return ci, nil
}

func waitCUJDevToolsWS(ctx context.Context, stderr io.Reader, userDataDir string) (string, error) {
	found := make(chan string, 1)
	go func() {
		sc := bufio.NewScanner(stderr)
		for sc.Scan() {
			if ws, ok := cdp.ParseDevToolsWSURL(sc.Text()); ok {
				select {
				case found <- ws:
				default:
				}
			}
		}
	}()

	portFile := filepath.Join(userDataDir, "DevToolsActivePort")
	ticker := time.NewTicker(30 * time.Millisecond)
	defer ticker.Stop()

	tctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	for {
		select {
		case ws := <-found:
			return ws, nil
		case <-ticker.C:
			if raw, err := os.ReadFile(portFile); err == nil {
				lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
				if len(lines) >= 2 && strings.TrimSpace(lines[0]) != "" {
					return fmt.Sprintf(
						"ws://127.0.0.1:%s%s",
						strings.TrimSpace(lines[0]),
						strings.TrimSpace(lines[1]),
					), nil
				}
			}
		case <-tctx.Done():
			return "", tctx.Err()
		}
	}
}

func resolveCUJPageTarget(ctx context.Context, browserWS string) (string, error) {
	baseHTTP, err := cdp.BrowserWSBaseHTTP(browserWS)
	if err != nil {
		return "", err
	}
	client := &http.Client{Timeout: 5 * time.Second}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseHTTP+"/json/list", nil)
	if err != nil {
		return "", err
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()

	var targets []struct {
		Type                 string `json:"type"`
		WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&targets); err != nil {
		return "", err
	}
	for _, tgt := range targets {
		if tgt.Type == "page" && tgt.WebSocketDebuggerURL != "" {
			return tgt.WebSocketDebuggerURL, nil
		}
	}
	return "", errors.New("no page target in Chrome /json/list")
}

func (ci *cujChromeInspector) OpenNewPage(ctx context.Context, width, height int) (*cujChromeInspector, error) {
	if ci.baseHTTP == "" {
		return nil, errors.New("chrome inspector missing baseHTTP")
	}
	client := &http.Client{Timeout: 5 * time.Second}
	var resp *http.Response
	var err error
	for _, method := range []string{http.MethodPut, http.MethodGet} {
		req, reqErr := http.NewRequestWithContext(ctx, method, ci.baseHTTP+"/json/new?about:blank", nil)
		if reqErr != nil {
			return nil, reqErr
		}
		resp, err = client.Do(req)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode == http.StatusMethodNotAllowed {
			_ = resp.Body.Close()
			resp = nil
			continue
		}
		break
	}
	if resp == nil {
		return nil, errors.New("chrome /json/new failed")
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("chrome /json/new returned HTTP %d", resp.StatusCode)
	}
	var tgt struct {
		ID                   string `json:"id"`
		WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&tgt); err != nil {
		return nil, err
	}
	if tgt.WebSocketDebuggerURL == "" {
		return nil, errors.New("chrome /json/new returned empty webSocketDebuggerUrl")
	}

	conn, _, err := websocket.Dial(ctx, tgt.WebSocketDebuggerURL, nil)
	if err != nil {
		return nil, fmt.Errorf("dial new page CDP websocket: %w", err)
	}
	conn.SetReadLimit(16 << 20)

	page := &cujChromeInspector{
		baseHTTP: ci.baseHTTP,
		targetID: tgt.ID,
		conn:     conn,
		done:     make(chan struct{}),
		errSeen:  make(map[string]struct{}),
	}
	go page.readLoop()

	_, _ = page.call(ctx, "Page.enable", nil)
	_, _ = page.call(ctx, "Runtime.enable", nil)
	_, _ = page.call(ctx, "Console.enable", nil)
	_, _ = page.call(ctx, "Log.enable", nil)
	_, _ = page.call(ctx, "Emulation.setDeviceMetricsOverride", map[string]any{
		"width":             width,
		"height":            height,
		"deviceScaleFactor": 1,
		"mobile":            false,
	})
	return page, nil
}

func (ci *cujChromeInspector) AddScriptToEvaluateOnNewDocument(ctx context.Context, source string) error {
	_, err := ci.call(ctx, "Page.addScriptToEvaluateOnNewDocument", map[string]any{
		"source": source,
	})
	return err
}

func (ci *cujChromeInspector) Close() error {
	ci.errMu.Lock()
	if ci.closed {
		ci.errMu.Unlock()
		return nil
	}
	ci.closed = true
	ci.errMu.Unlock()

	if ci.conn != nil {
		_ = ci.conn.CloseNow()
	}
	if ci.targetID != "" && ci.baseHTTP != "" && ci.cmd == nil {
		closeCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if req, err := http.NewRequestWithContext(
			closeCtx,
			http.MethodGet,
			ci.baseHTTP+"/json/close/"+ci.targetID,
			nil,
		); err == nil {
			if resp, err := http.DefaultClient.Do(req); err == nil {
				_ = resp.Body.Close()
			}
		}
	}
	if ci.cmd != nil && ci.cmd.Process != nil {
		_ = ci.cmd.Process.Kill()
		_, _ = ci.cmd.Process.Wait()
	}
	if ci.userDataDir != "" {
		_ = os.RemoveAll(ci.userDataDir)
	}
	return nil
}

func (ci *cujChromeInspector) recordError(kind, msg string) {
	clean := strings.TrimSpace(msg)
	if clean == "" {
		return
	}
	key := kind + ":" + clean
	ci.errMu.Lock()
	if _, dup := ci.errSeen[key]; !dup {
		ci.errSeen[key] = struct{}{}
		ci.errList = append(ci.errList, fmt.Sprintf("[%s] %s", kind, clean))
	}
	ci.errMu.Unlock()
}

func (ci *cujChromeInspector) Errors() []string {
	ci.errMu.Lock()
	defer ci.errMu.Unlock()
	out := make([]string, len(ci.errList))
	copy(out, ci.errList)
	return out
}

func (ci *cujChromeInspector) readLoop() {
	defer close(ci.done)
	for {
		_, data, err := ci.conn.Read(context.Background())
		if err != nil {
			ci.pending.Range(func(k, v any) bool {
				ch := v.(chan cujCDPResp)
				select {
				case ch <- cujCDPResp{Error: &struct {
					Code    int    `json:"code"`
					Message string `json:"message"`
				}{Code: -1, Message: err.Error()}}:
				default:
				}
				ci.pending.Delete(k)
				return true
			})
			return
		}

		var env struct {
			ID     int64           `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
			Result json.RawMessage `json:"result"`
			Error  *struct {
				Code    int    `json:"code"`
				Message string `json:"message"`
			} `json:"error,omitempty"`
		}
		if err := json.Unmarshal(data, &env); err != nil {
			continue
		}
		if env.ID != 0 {
			if v, ok := ci.pending.LoadAndDelete(env.ID); ok {
				ch := v.(chan cujCDPResp)
				select {
				case ch <- cujCDPResp{ID: env.ID, Result: env.Result, Error: env.Error}:
				default:
				}
			}
			continue
		}

		switch env.Method {
		case "Runtime.exceptionThrown":
			var p struct {
				ExceptionDetails struct {
					Text      string `json:"text"`
					URL       string `json:"url"`
					Line      int    `json:"lineNumber"`
					Exception *struct {
						Description string `json:"description"`
					} `json:"exception"`
				} `json:"exceptionDetails"`
			}
			if json.Unmarshal(env.Params, &p) == nil {
				desc := p.ExceptionDetails.Text
				if p.ExceptionDetails.Exception != nil && p.ExceptionDetails.Exception.Description != "" {
					desc = p.ExceptionDetails.Exception.Description
				}
				ci.recordError(
					"Runtime.exceptionThrown",
					fmt.Sprintf("%s (%s:%d)", desc, p.ExceptionDetails.URL, p.ExceptionDetails.Line),
				)
			}

		case "Runtime.consoleAPICalled":
			var p struct {
				Type string `json:"type"`
				Args []struct {
					Value       any    `json:"value"`
					Description string `json:"description"`
				} `json:"args"`
			}
			if json.Unmarshal(env.Params, &p) == nil && strings.EqualFold(p.Type, "error") {
				parts := make([]string, 0, len(p.Args))
				for _, a := range p.Args {
					if a.Description != "" {
						parts = append(parts, a.Description)
					} else if a.Value != nil {
						parts = append(parts, fmt.Sprint(a.Value))
					}
				}
				ci.recordError("Runtime.consoleAPICalled", strings.Join(parts, " "))
			}

		case "Console.messageAdded":
			var p struct {
				Message struct {
					Level string `json:"level"`
					Text  string `json:"text"`
					URL   string `json:"url"`
				} `json:"message"`
			}
			if json.Unmarshal(env.Params, &p) == nil && strings.EqualFold(p.Message.Level, "error") {
				ci.recordError("Console.messageAdded", fmt.Sprintf("%s (%s)", p.Message.Text, p.Message.URL))
			}

		case "Log.entryAdded":
			var p struct {
				Entry struct {
					Level  string `json:"level"`
					Source string `json:"source"`
					Text   string `json:"text"`
					URL    string `json:"url"`
				} `json:"entry"`
			}
			if json.Unmarshal(env.Params, &p) == nil && strings.EqualFold(p.Entry.Level, "error") {
				// Ignore benign browser-probed favicon 404s; flag every real app/CSP/WS error.
				if strings.Contains(p.Entry.URL, "favicon.ico") {
					continue
				}
				ci.recordError("Log.entryAdded", fmt.Sprintf("[%s] %s (%s)", p.Entry.Source, p.Entry.Text, p.Entry.URL))
			}
		}
	}
}

func (ci *cujChromeInspector) call(ctx context.Context, method string, params map[string]any) (json.RawMessage, error) {
	id := ci.nextID.Add(1)
	ch := make(chan cujCDPResp, 1)
	ci.pending.Store(id, ch)
	defer ci.pending.Delete(id)

	payload := map[string]any{"id": id, "method": method}
	if params != nil {
		payload["params"] = params
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}

	ci.writeMu.Lock()
	writeErr := ci.conn.Write(ctx, websocket.MessageText, raw)
	ci.writeMu.Unlock()
	if writeErr != nil {
		return nil, fmt.Errorf("cdp write %s: %w", method, writeErr)
	}

	select {
	case resp := <-ch:
		if resp.Error != nil {
			return nil, fmt.Errorf("cdp %s error (%d): %s", method, resp.Error.Code, resp.Error.Message)
		}
		return resp.Result, nil
	case <-ci.done:
		return nil, fmt.Errorf("cdp connection closed during %s", method)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (ci *cujChromeInspector) Navigate(ctx context.Context, targetURL string) error {
	if _, err := ci.call(ctx, "Page.navigate", map[string]any{"url": targetURL}); err != nil {
		return err
	}
	deadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(deadline) {
		val, err := ci.Eval(ctx, "document.readyState")
		if err == nil {
			if s, ok := val.(string); ok && s == "complete" {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(25 * time.Millisecond):
		}
	}
	return fmt.Errorf("timeout waiting for document.readyState=complete on %s", targetURL)
}

func (ci *cujChromeInspector) Eval(ctx context.Context, expr string) (any, error) {
	res, err := ci.call(ctx, "Runtime.evaluate", map[string]any{
		"expression":    expr,
		"returnByValue": true,
		"awaitPromise":  true,
	})
	if err != nil {
		return nil, err
	}
	var out struct {
		Result struct {
			Value any `json:"value"`
		} `json:"result"`
		ExceptionDetails *struct {
			Text string `json:"text"`
		} `json:"exceptionDetails"`
	}
	if err := json.Unmarshal(res, &out); err != nil {
		return nil, err
	}
	if out.ExceptionDetails != nil {
		return nil, fmt.Errorf("js eval exception: %s", out.ExceptionDetails.Text)
	}
	return out.Result.Value, nil
}

func (ci *cujChromeInspector) WaitFor(ctx context.Context, expr string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		val, err := ci.Eval(ctx, expr)
		if err == nil {
			if b, ok := val.(bool); ok && b {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(25 * time.Millisecond):
		}
	}
	return fmt.Errorf("timeout after %v waiting for %s", timeout, expr)
}

// ClickSelector scrolls the matched DOM node into view and dispatches a real
// CDP left-click (mouseMoved -> mousePressed -> mouseReleased) at its center.
func (ci *cujChromeInspector) ClickSelector(ctx context.Context, selector string) error {
	val, err := ci.Eval(ctx, fmt.Sprintf(`(() => {
		const el = document.querySelector(%q);
		if (!el) return null;
		el.scrollIntoView({ block: 'center', inline: 'center' });
		const r = el.getBoundingClientRect();
		return { x: r.left + r.width / 2, y: r.top + r.height / 2, w: r.width, h: r.height };
	})()`, selector))
	if err != nil {
		return err
	}
	m, ok := val.(map[string]any)
	if !ok || m == nil {
		return fmt.Errorf("selector %q not found in DOM", selector)
	}
	x, _ := m["x"].(float64)
	y, _ := m["y"].(float64)
	w, _ := m["w"].(float64)
	h, _ := m["h"].(float64)
	if w <= 0 || h <= 0 {
		return fmt.Errorf("selector %q has zero bounding box (%.1fx%.1f)", selector, w, h)
	}
	if _, err := ci.call(ctx, "Input.dispatchMouseEvent", map[string]any{
		"type": "mouseMoved", "x": x, "y": y,
	}); err != nil {
		return err
	}
	if _, err := ci.call(ctx, "Input.dispatchMouseEvent", map[string]any{
		"type": "mousePressed", "x": x, "y": y, "button": "left", "clickCount": 1,
	}); err != nil {
		return err
	}
	if _, err := ci.call(ctx, "Input.dispatchMouseEvent", map[string]any{
		"type": "mouseReleased", "x": x, "y": y, "button": "left", "clickCount": 1,
	}); err != nil {
		return err
	}
	return nil
}

// cujNoopLiveSession is a minimal deterministic agent.LiveSession for offline
// ReactiveFunnel + StaggeredVisionRing + SessionContext orchestration tests.
type cujNoopLiveSession struct {
	sent chan agent.LiveRequest
}

func (n *cujNoopLiveSession) Send(req agent.LiveRequest) error {
	select {
	case n.sent <- req:
	default:
	}
	return nil
}

func (n *cujNoopLiveSession) Close() error { return nil }

func intPtr(v int) *int { return &v }

func makeCUJTestJPEG(t testing.TB, w, h, pattern int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			var v uint8
			switch pattern % 4 {
			case 0:
				if x < w/2 {
					v = 235
				} else {
					v = 25
				}
			case 1:
				if y < h/2 {
					v = 235
				} else {
					v = 25
				}
			case 2:
				if (x/32+y/32)%2 == 0 {
					v = 230
				} else {
					v = 30
				}
			default:
				if (x-w/2)*(x-w/2)+(y-h/2)*(y-h/2) < (h/3)*(h/3) {
					v = 240
				} else {
					v = 20
				}
			}
			img.SetRGBA(x, y, color.RGBA{R: v, G: 255 - v/2, B: 180, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 75}); err != nil {
		t.Fatalf("encode test jpeg: %v", err)
	}
	return buf.Bytes()
}

func percentileFloat64(samples []float64, p float64) float64 {
	if len(samples) == 0 {
		return 0
	}
	cp := append([]float64(nil), samples...)
	sort.Float64s(cp)
	idx := int(math.Ceil((p/100.0)*float64(len(cp)))) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(cp) {
		idx = len(cp) - 1
	}
	return cp[idx]
}

// startScrollableFixtureServer serves a deterministic tall scrollable page with
// distinct colored sections (so scrolls change both window.scrollY and pixels),
// keydown recording, and click tracking.
func startScrollableFixtureServer(t *testing.T) *httptest.Server {
	t.Helper()
	var htmlBuf strings.Builder
	htmlBuf.WriteString(`<!doctype html><html><head><meta charset="utf-8"><title>CUJ Scroll Fixture</title><style>
body{margin:0;font-family:sans-serif;background:#0f172a;color:#f8fafc}
.band{height:240px;display:flex;align-items:center;justify-content:center;font-size:32px;font-weight:700;border-bottom:4px solid #fff}
</style></head><body>`)
	colors := []string{
		"#1d4ed8",
		"#047857",
		"#b45309",
		"#7c3aed",
		"#be123c",
		"#0f766e",
		"#4338ca",
		"#a16207",
		"#15803d",
		"#9333ea",
		"#c2410c",
		"#0369a1",
		"#4d7c0f",
		"#6d28d9",
		"#9f1239",
		"#1e3a8a",
	}
	for i, c := range colors {
		fmt.Fprintf(&htmlBuf, `<section class="band" style="background:%s">Section %d</section>`, c, i+1)
	}
	htmlBuf.WriteString(`<script>
window.__keyEvents = [];
window.__clicks = [];
window.addEventListener('keydown', (e) => {
  window.__keyEvents.push({ key: e.key, code: e.code, meta: e.metaKey, ctrl: e.ctrlKey });
});
window.addEventListener('click', (e) => {
  window.__clicks.push({ x: e.clientX, y: e.clientY });
});
</script></body></html>`)
	body := htmlBuf.String()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// startMockDecisionsServer serves deterministic local responses for:
// - fastpath.DecisionsRouter (quick_action + 4 noul questions)
// - Tier-1.5 AX+Decisions control disambiguation (which_control -> c02)
// - Tier-2 Planner parallel step completion check (step_done -> 0.95)
// - ReactiveFunnel VisionRing stream_join arbitration (pick_newer)
func startMockDecisionsServer(t *testing.T) (*httptest.Server, *atomic.Int64, *atomic.Int64, *atomic.Int64) {
	t.Helper()
	var reqCount atomic.Int64
	var whichControlCount atomic.Int64
	var stepDoneCount atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqCount.Add(1)
		body, _ := io.ReadAll(r.Body)
		var payload struct {
			Input     []decisions.InputBlock     `json:"input"`
			Questions map[string]json.RawMessage `json:"questions"`
		}
		_ = json.Unmarshal(body, &payload)

		w.Header().Set("Content-Type", "application/json")
		if _, hasJoin := payload.Questions["stream_join"]; hasJoin {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"answers": map[string]any{
					"stream_join": map[string]any{
						"choice": "pick_newer",
						"probabilities": map[string]any{
							"pick_newer": 0.95,
							"pick_older": 0.02,
							"merge_both": 0.02,
							"drop_stale": 0.01,
						},
					},
				},
			})
			return
		}
		if _, hasWhich := payload.Questions["which_control"]; hasWhich {
			whichControlCount.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"answers": map[string]any{
					"which_control": map[string]any{
						"choice":        "c02",
						"probabilities": map[string]any{"c01": 0.05, "c02": 0.93, "none": 0.02},
					},
				},
			})
			return
		}
		if _, hasStepDone := payload.Questions["step_done"]; hasStepDone {
			stepDoneCount.Add(1)
			// Brief yield so Planner's parallel step-2 stream opens before step_done cancels it.
			select {
			case <-r.Context().Done():
				return
			case <-time.After(30 * time.Millisecond):
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"answers": map[string]any{
					"step_done":        map[string]any{"noul": 0.95},
					"goal_progress":    map[string]any{"score": 1.0},
					"obstacle_visible": map[string]any{"choice": "none", "probabilities": map[string]any{"none": 0.97}},
				},
			})
			return
		}

		utterance := ""
		for _, blk := range payload.Input {
			if blk.Type == "text" {
				utterance += " " + strings.ToLower(blk.Text)
			}
		}

		choice := fastpath.QuickActionNeedsFullAgent
		switch {
		case strings.Contains(utterance, "nudge") || strings.Contains(utterance, "scroll") || strings.Contains(utterance, "lower"):
			choice = "scroll_down"
		case strings.Contains(utterance, "bigger") || strings.Contains(utterance, "text size") || strings.Contains(utterance, "enlarge"):
			choice = "zoom_in"
		case strings.Contains(utterance, "clear my drawings") || strings.Contains(utterance, "wipe annotations"):
			choice = "clear_overlays"
		}

		_ = json.NewEncoder(w).Encode(map[string]any{
			"answers": map[string]any{
				"quick_action": map[string]any{
					"choice":        choice,
					"probabilities": map[string]any{choice: 0.96, "needs_full_agent": 0.02},
				},
				"is_point_only":            map[string]any{"probabilities": map[string]any{"true": 0.02}},
				"is_directed_at_assistant": map[string]any{"probabilities": map[string]any{"true": 0.98}},
				"is_risky":                 map[string]any{"probabilities": map[string]any{"true": 0.01}},
				"needs_deep_reasoning":     map[string]any{"probabilities": map[string]any{"true": 0.05}},
			},
		})
	}))
	t.Cleanup(srv.Close)
	return srv, &reqCount, &whichControlCount, &stepDoneCount
}

type cujMockPlannerServer struct {
	srv            *httptest.Server
	toolStreamMode atomic.Bool
	stepCount      atomic.Int32
	step2Started   atomic.Bool
	step2Cancelled atomic.Bool
}

// startMockPlannerGenAIServer serves deterministic local Gemini API SSE
// streaming and unary responses so Planner runs closed-loop without
// external network calls.
func startMockPlannerGenAIServer(t *testing.T) *cujMockPlannerServer {
	t.Helper()
	m := &cujMockPlannerServer{}
	m.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		isSSE := strings.Contains(r.URL.Path, "streamGenerateContent") || r.URL.Query().Get("alt") == "sse"
		if m.toolStreamMode.Load() {
			step := m.stepCount.Add(1)
			if step == 1 {
				payload := map[string]any{
					"candidates": []map[string]any{
						{
							"content": map[string]any{
								"role": "model",
								"parts": []map[string]any{
									{
										"functionCall": map[string]any{
											"name": "click",
											"args": map[string]any{"x": 420, "y": 310},
										},
									},
								},
							},
							"finishReason": "STOP",
						},
					},
				}
				raw, _ := json.Marshal(payload)
				if isSSE {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = fmt.Fprintf(w, "data: %s\n\n", raw)
					if fl, ok := w.(http.Flusher); ok {
						fl.Flush()
					}
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write(raw)
				return
			}

			// Step 2: wait until cancelled by parallel gemini-decision-2 step_done!
			m.step2Started.Store(true)
			if isSSE {
				w.Header().Set("Content-Type", "text/event-stream")
				if fl, ok := w.(http.Flusher); ok {
					fl.Flush()
				}
			}
			select {
			case <-r.Context().Done():
				m.step2Cancelled.Store(true)
				return
			case <-time.After(2 * time.Second):
				raw := []byte(
					`{"candidates":[{"content":{"role":"model","parts":[{"text":"Step 2 fallback"}]},"finishReason":"STOP"}]}`,
				)
				if isSSE {
					_, _ = fmt.Fprintf(w, "data: %s\n\n", raw)
				} else {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write(raw)
				}
				return
			}
		}

		raw := []byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"Done."}]},"finishReason":"STOP"}]}`)
		if isSSE {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprintf(w, "data: %s\n\n", raw)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(raw)
	}))
	t.Cleanup(m.srv.Close)
	return m
}

func patchSettingsJSON(t *testing.T, baseURL string, patch map[string]any) protocol.Settings {
	t.Helper()
	raw, err := json.Marshal(patch)
	if err != nil {
		t.Fatalf("marshal settings patch: %v", err)
	}
	req, err := http.NewRequest(http.MethodPatch, baseURL+"/api/settings", bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("new PATCH /api/settings: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("PATCH /api/settings: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("PATCH /api/settings status=%d body=%s", resp.StatusCode, string(b))
	}
	var out protocol.Settings
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode PATCH /api/settings: %v", err)
	}
	return out
}

func getSettingsJSON(t *testing.T, baseURL string) protocol.Settings {
	t.Helper()
	resp, err := http.Get(baseURL + "/api/settings")
	if err != nil {
		t.Fatalf("GET /api/settings: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("GET /api/settings status=%d body=%s", resp.StatusCode, string(b))
	}
	var out protocol.Settings
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode GET /api/settings: %v", err)
	}
	return out
}

func waitSettingsMatch(
	t *testing.T,
	baseURL string,
	timeout time.Duration,
	pred func(protocol.Settings) bool,
) protocol.Settings {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var last protocol.Settings
	for time.Now().Before(deadline) {
		last = getSettingsJSON(t, baseURL)
		if pred(last) {
			return last
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timeout after %v waiting for GET /api/settings condition; last=%+v", timeout, last)
	return last
}

func TestCUJOrchestrationSmokeAndPerf(t *testing.T) {
	if testing.Short() || os.Getenv("ADK_COMPUTER_USE_CHROME_TESTS") != "1" {
		t.Skip("skipping real Chrome CUJ integration test unless ADK_COMPUTER_USE_CHROME_TESTS=1")
	}
	if _, err := cdp.FindChrome(""); err != nil {
		t.Skipf("Chrome not installed: %v", err)
	}

	suiteStart := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()

	// Deterministic local mocks for Decisions API and Planner GenAI streaming.
	mockDecisionsSrv, decisionsReqCount, whichControlCount, stepDoneCount := startMockDecisionsServer(t)
	mockPlanner := startMockPlannerGenAIServer(t)
	scrollFixtureSrv := startScrollableFixtureServer(t)
	t.Setenv("GEMINI_API_KEY", "cuj-smoke-local-key")
	t.Setenv("GOOGLE_GEMINI_BASE_URL", mockPlanner.srv.URL)
	t.Setenv("ADK_COMPUTER_USE_BACKEND", "aistudio")
	t.Setenv("ADK_COMPUTER_USE_REACTIVE_FUNNEL", "1")
	t.Setenv("ADK_COMPUTER_USE_PROACTIVE_IDLE", "0")

	// Open real SQLite store + build real server.Hub with REAL shipping default
	// config (Safety: nil -> SafetyProbe=false, ChecksDisabled=true) and embedded webui.FS.
	st, err := store.Open(filepath.Join(t.TempDir(), "cuj-smoke.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	decisionsClient := decisions.NewClient(decisions.Config{
		APIKey:     "cuj-smoke-local-key",
		Model:      "gemini-decision-2",
		Endpoint:   mockDecisionsSrv.URL,
		Timeout:    time.Second,
		HTTPClient: mockDecisionsSrv.Client(),
	})
	router := fastpath.NewDecisionsRouter(fastpath.DecisionsRouterConfig{
		Client:  decisionsClient,
		Timeout: time.Second,
	})

	defCfg := protocol.DefaultSettings()
	shippingSafety := safety.NewEngine(safety.EngineConfig{
		Probe: safety.NewDecisionsProbe(safety.DecisionsProbeConfig{
			Client: decisionsClient,
		}),
		ProbeEnabled:   defCfg.SafetyProbe,
		ChecksDisabled: !defCfg.SafetyProbe,
		ReviewPauseS:   defCfg.ReviewPauseS,
		SafetyMode:     defCfg.SafetyMode,
	})

	hub, err := server.NewHub(server.HubConfig{
		Store:           st,
		Safety:          shippingSafety,
		DecisionsRouter: router,
		SessionFactory: func(sctx context.Context, cfg live.Config) (*live.Session, error) {
			cfg.LiveStarter = func(lctx context.Context, _ agent.Agent, _ agent.LiveRunConfig) (agent.LiveSession, iter.Seq2[*session.Event, error], error) {
				seq := func(yield func(*session.Event, error) bool) {
					<-lctx.Done()
				}
				return &cujNoopLiveSession{sent: make(chan agent.LiveRequest, 16)}, seq, nil
			}
			return live.Start(sctx, cfg)
		},
	})
	if err != nil {
		t.Fatalf("server.NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })

	// Real Hub HTTP/WS server + transparent /host proxy so tests can inject real
	// production /host user_text WebSocket messages alongside paired cdpHost.
	hubSrv := httptest.NewServer(hub.Handler())
	t.Cleanup(hubSrv.Close)

	hostProxy := newCUJHostWSProxy(hubSrv.URL, hub.Handler())
	ts := httptest.NewServer(hostProxy)
	t.Cleanup(ts.Close)

	// Start real fixture server (/studio, /mail, etc.) + real paired CDP Chrome host.
	fixtureSrv := cdp.NewFixtureServer(ts.URL)
	fixtureURL, err := fixtureSrv.Start()
	if err != nil {
		t.Fatalf("FixtureServer.Start: %v", err)
	}
	t.Cleanup(func() { _ = fixtureSrv.Close() })

	cdpHost, err := cdp.Launch(ctx, cdp.Config{
		ServerURL:        ts.URL,
		Name:             "cuj-cdp-host",
		Width:            1280,
		Height:           720,
		AutoApproveLocal: true,
	})
	if err != nil {
		t.Fatalf("cdp.Launch: %v", err)
	}
	t.Cleanup(func() { _ = cdpHost.Close() })

	hostRunCtx, hostRunCancel := context.WithCancel(ctx)
	t.Cleanup(hostRunCancel)
	go func() {
		_ = cdpHost.PairAndRun(hostRunCtx)
	}()

	// Launch real Chrome UI inspector for CUJ 1 concurrently while cdpHost pairs.
	uiChrome, err := launchCUJChromeInspector(ctx, 1280, 800)
	if err != nil {
		t.Fatalf("launchCUJChromeInspector: %v", err)
	}
	t.Cleanup(func() { _ = uiChrome.Close() })

	// Wait for cdpHost to pair through /host proxy & stream its first frame into Hub's FrameMailbox.
	pairDeadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(pairDeadline) {
		if hub.IsConnected() && hub.Mailbox().Latest() != nil {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !hub.IsConnected() {
		t.Fatalf("cdpHost failed to pair with server.Hub within 8s")
	}
	if err := hostProxy.WaitReady(ctx, 3*time.Second); err != nil {
		t.Fatalf("hostProxy.WaitReady: %v", err)
	}

	// Open a Go observer /ws client to capture real server broadcasts (fastpath, overlay, safety).
	obsWSURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws"
	obsConn, _, err := websocket.Dial(ctx, obsWSURL, nil)
	if err != nil {
		t.Fatalf("dial observer /ws: %v", err)
	}
	t.Cleanup(func() { _ = obsConn.CloseNow() })

	obsFrames := make(chan map[string]any, 128)
	go func() {
		for {
			_, raw, readErr := obsConn.Read(ctx)
			if readErr != nil {
				return
			}
			var m map[string]any
			if json.Unmarshal(raw, &m) == nil {
				select {
				case obsFrames <- m:
				default:
				}
			}
		}
	}()
	waitObsFrame := func(wantType string, timeout time.Duration, pred func(map[string]any) bool) (map[string]any, error) {
		deadline := time.After(timeout)
		for {
			select {
			case f := <-obsFrames:
				if f["type"] == wantType && (pred == nil || pred(f)) {
					return f, nil
				}
			case <-deadline:
				return nil, fmt.Errorf("timeout waiting for observer /ws frame type=%q", wantType)
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
	}
	// Drain initial "ready" frame.
	if _, err := waitObsFrame("ready", 2*time.Second, nil); err != nil {
		t.Fatalf("observer /ws initial ready frame: %v", err)
	}

	var scorecard []cujScoreRow

	// =========================================================================
	// CUJ 1 — Real Headless Chrome Interactive DOM Smoke (HUD + Settings + Overlay)
	// =========================================================================
	t.Run("CUJ1_EmbeddedWebUISmoke", func(t *testing.T) {
		// 1A. HUD (/computer-use.html#/hud): pill renders, Practice badge toggles with dry_run,
		// confirm_required renders & clicking DOM Deny button clears confirm card!
		tHUD := time.Now()
		if err := uiChrome.Navigate(ctx, ts.URL+"/computer-use.html#/hud"); err != nil {
			t.Fatalf("navigate /computer-use.html#/hud: %v", err)
		}
		if err := uiChrome.WaitFor(
			ctx,
			`Boolean(document.querySelector('[data-testid="adkcu-hud-pill"]'))`,
			4*time.Second,
		); err != nil {
			t.Fatalf("HUD pill did not render: %v", err)
		}
		if err := uiChrome.WaitFor(ctx, `(() => {
			const el = document.querySelector('[data-testid="adkcu-status-tag"]');
			return Boolean(el && el.textContent && el.textContent.trim().length > 0);
		})()`, 3*time.Second); err != nil {
			t.Fatalf("HUD status tag did not populate after /ws connect: %v", err)
		}

		// Verify HUD Practice badge renders when dry_run=true and hides when dry_run=false.
		patchSettingsJSON(t, ts.URL, map[string]any{"dry_run": true})
		if err := uiChrome.WaitFor(ctx, `(() => {
			const b = document.querySelector('[data-testid="adkcu-dryrun-badge"]');
			return Boolean(b && b.textContent && b.textContent.trim() === 'Practice');
		})()`, 3*time.Second); err != nil {
			t.Fatalf("HUD Practice badge did not render when dry_run=true: %v", err)
		}
		patchSettingsJSON(t, ts.URL, map[string]any{"dry_run": false})
		if err := uiChrome.WaitFor(
			ctx,
			`!document.querySelector('[data-testid="adkcu-dryrun-badge"]')`,
			3*time.Second,
		); err != nil {
			t.Fatalf("HUD Practice badge did not clear when dry_run=false: %v", err)
		}

		// Temporarily enable safety_probe so cmd+q triggers a real confirm_required frame over /ws.
		patchSettingsJSON(t, ts.URL, map[string]any{"safety_probe": true})
		confirmRes := hub.Executor().Execute(ctx, protocol.ActionCommand{
			ID:   "cuj-hud-confirm-1",
			Kind: protocol.ActionHotkey,
			Args: map[string]any{"keys": []string{"cmd", "q"}},
		})
		if confirmRes.Status != "awaiting_user" || confirmRes.Verdict == nil ||
			confirmRes.Verdict.Tier != protocol.TierConfirmRequired {
			t.Fatalf("expected awaiting_user/confirm_required for cmd+q, got %+v", confirmRes)
		}
		// Non-native /computer-use.html#/hud renders a read-only confirm card with no clickable Deny/Allow buttons.
		if err := uiChrome.WaitFor(
			ctx,
			`(() => {
				const card = document.querySelector('[data-testid="adkcu-confirm-card"]');
				const ro = card && card.querySelector('[data-testid="adkcu-confirm-readonly"]');
				const hasBtns = Boolean(
					document.querySelector('[data-testid="adkcu-confirm-deny"], [data-testid="adkcu-confirm-allow"]'),
				);
				return Boolean(ro) && !hasBtns;
			})()`,
			3*time.Second,
		); err != nil {
			t.Fatalf("HUD read-only confirm card did not render on safety confirm_required frame: %v", err)
		}

		// Close server-side confirmation state via /host confirm_respond -> authoritative safety_resolved clears the HUD card!
		if err := hostProxy.SendHostJSON(ctx, map[string]any{
			"type":      "confirm_respond",
			"action_id": confirmRes.ActionID,
			"approved":  false,
			"physical":  true,
		}); err != nil {
			t.Fatalf("send /host confirm_respond: %v", err)
		}
		if _, err := waitObsFrame("safety_resolved", 2*time.Second, func(m map[string]any) bool {
			return m["action_id"] == confirmRes.ActionID
		}); err != nil {
			t.Fatalf("did not receive safety_resolved after /host confirm_respond: %v", err)
		}
		if err := uiChrome.WaitFor(
			ctx,
			`!document.querySelector('[data-testid="adkcu-confirm-card"]')`,
			3*time.Second,
		); err != nil {
			t.Fatalf("HUD confirm card did not clear after /host safety_resolved: %v", err)
		}
		patchSettingsJSON(t, ts.URL, map[string]any{"safety_probe": false})

		hudDur := time.Since(tHUD)
		scorecard = append(scorecard, cujScoreRow{
			ID:      "CUJ-1A",
			Name:    "Chrome HUD + Practice + Read-Only Confirm",
			Pass:    true,
			Latency: fmt.Sprintf("%.1f ms", float64(hudDur.Microseconds())/1000.0),
			Details: "hud-pill ok, Practice badge toggled, read-only confirm cleared on /host safety_resolved",
		})

		// 1B. Settings (/#/settings): verify all 6 active controls + actually CLICK DOM toggles & verify persistence!
		tSet := time.Now()
		if err := uiChrome.Navigate(ctx, ts.URL+"/#/settings"); err != nil {
			t.Fatalf("navigate /#/settings: %v", err)
		}
		if err := uiChrome.WaitFor(
			ctx,
			`Boolean(document.querySelector('[data-testid="adkcu-settings"]'))`,
			4*time.Second,
		); err != nil {
			t.Fatalf("Settings page did not render: %v", err)
		}
		controlsVal, err := uiChrome.Eval(ctx, `(() => {
			const has = (sel) => Boolean(document.querySelector(sel));
			return {
				safety_probe: has('[data-testid="adkcu-safety-probe-off"]') && has('[data-testid="adkcu-safety-probe-on"]'),
				overlay_fade_s: has('[data-testid="adkcu-overlay-fade-0"]') && has('[data-testid="adkcu-overlay-fade-30"]') && has('[data-testid="adkcu-overlay-fade-60"]'),
				overlay_fade_30_active: Boolean(document.querySelector('[data-testid="adkcu-overlay-fade-30"].on')),
				safety_mode: has('[data-testid="adkcu-safety-mode-standard"]') && has('[data-testid="adkcu-safety-mode-minimal"]'),
				dry_run: has('[data-testid="adkcu-dry-run-off"]') && has('[data-testid="adkcu-dry-run-on"]'),
				listening_mode: has('[data-testid="adkcu-listening-mode"]'),
				background_ax: has('[data-testid="adkcu-bg-ax-toggle"]'),
				single_save: document.querySelectorAll('[data-testid="adkcu-settings-save"]').length === 1,
			};
		})()`)
		if err != nil {
			t.Fatalf("eval settings controls: %v", err)
		}
		cm := controlsVal.(map[string]any)
		var missing []string
		for _, k := range []string{"safety_probe", "overlay_fade_s", "safety_mode", "dry_run", "listening_mode", "background_ax", "single_save"} {
			if ok, _ := cm[k].(bool); !ok {
				missing = append(missing, k)
			}
		}
		fade30Active, _ := cm["overlay_fade_30_active"].(bool)
		if len(missing) > 0 || !fade30Active {
			t.Fatalf("Settings DOM controls invalid: missing=%v overlay_fade_30_active=%v", missing, fade30Active)
		}

		// Stage both toggles, then commit once via the unified Save button -> assert PATCH /api/settings persists!
		if err := uiChrome.ClickSelector(ctx, `[data-testid="adkcu-dry-run-on"]`); err != nil {
			t.Fatalf("click dry_run On toggle in Chrome: %v", err)
		}
		if err := uiChrome.ClickSelector(ctx, `[data-testid="adkcu-safety-probe-on"]`); err != nil {
			t.Fatalf("click safety_probe On toggle in Chrome: %v", err)
		}
		if err := uiChrome.ClickSelector(ctx, `[data-testid="adkcu-settings-save"]`); err != nil {
			t.Fatalf("click unified Save button in Chrome: %v", err)
		}
		waitSettingsMatch(t, ts.URL, 3*time.Second, func(s protocol.Settings) bool { return s.DryRun && s.SafetyProbe })
		if err := uiChrome.WaitFor(
			ctx,
			`(() => { const b = document.querySelector('[data-testid="adkcu-settings-save-bar"]'); return Boolean(b && b.textContent && b.textContent.includes('All changes saved')); })()`,
			3*time.Second,
		); err != nil {
			t.Fatalf("Save bar did not settle after first save: %v", err)
		}

		// Reset both toggles back via staged edits + unified Save.
		if err := uiChrome.ClickSelector(ctx, `[data-testid="adkcu-dry-run-off"]`); err != nil {
			t.Fatalf("click dry_run Off toggle in Chrome: %v", err)
		}
		if err := uiChrome.ClickSelector(ctx, `[data-testid="adkcu-safety-probe-off"]`); err != nil {
			t.Fatalf("click safety_probe Off toggle in Chrome: %v", err)
		}
		if err := uiChrome.WaitFor(
			ctx,
			`(() => { const btn = document.querySelector('[data-testid="adkcu-settings-save"]'); return Boolean(btn && !btn.disabled); })()`,
			3*time.Second,
		); err != nil {
			t.Fatalf("Unified Save button did not re-enable for reset: %v", err)
		}
		if err := uiChrome.ClickSelector(ctx, `[data-testid="adkcu-settings-save"]`); err != nil {
			t.Fatalf("click unified Save button to reset in Chrome: %v", err)
		}
		waitSettingsMatch(
			t,
			ts.URL,
			3*time.Second,
			func(s protocol.Settings) bool { return !s.DryRun && !s.SafetyProbe },
		)

		setDur := time.Since(tSet)
		scorecard = append(scorecard, cujScoreRow{
			ID:      "CUJ-1B",
			Name:    "Chrome Settings DOM + Click Persist",
			Pass:    true,
			Latency: fmt.Sprintf("%.1f ms", float64(setDur.Microseconds())/1000.0),
			Details: "6/6 controls present (30s active, ptt, bg_ax); dry_run & safety_probe DOM clicks persisted & reset",
		})

		// 1C. Overlay (/computer-use.html#/overlay): circle + arrow + kind:"svg" hand vector (with <script> bait stripped).
		tOvl := time.Now()
		handSVGWithXSSBait := `<svg viewBox="0 0 120 120" xmlns="http://www.w3.org/2000/svg"><script>window.__cujXss=1</script><path d="M35 85 C30 62 32 42 40 32 C44 27 50 30 50 40 L50 54 L54 22 C55 15 63 15 64 23 L64 52 L70 25 C72 18 79 20 78 28 L75 56 L82 36 C85 29 92 32 89 41 L82 76 C79 92 68 102 54 102 C42 102 37 95 35 85 Z" fill="none" stroke="#38bdf8" stroke-width="5" stroke-linecap="round" stroke-linejoin="round"/></svg>`

		if _, err := hub.Overlays().AddAnnotation(protocol.Annotation{
			ID:    "cuj-circle",
			Kind:  protocol.AnnotationCircle,
			X:     240,
			Y:     260,
			W:     110,
			H:     64,
			Label: "Target Circle",
			Color: "#3b82f6",
			TTLS:  30,
		}); err != nil {
			t.Fatalf("AddAnnotation circle: %v", err)
		}
		if _, err := hub.Overlays().AddAnnotation(protocol.Annotation{
			ID:    "cuj-arrow",
			Kind:  protocol.AnnotationArrow,
			X:     150,
			Y:     170,
			X2:    intPtr(340),
			Y2:    intPtr(260),
			Label: "Pointer Arrow",
			Color: "#f59e0b",
			TTLS:  30,
		}); err != nil {
			t.Fatalf("AddAnnotation arrow: %v", err)
		}
		addedSVG, err := hub.Overlays().AddAnnotation(protocol.Annotation{
			ID:    "cuj-svg-hand",
			Kind:  protocol.AnnotationSVG,
			X:     640,
			Y:     380,
			W:     200,
			H:     200,
			Label: "Hand Vector",
			SVG:   handSVGWithXSSBait,
			TTLS:  30,
		})
		if err != nil {
			t.Fatalf("AddAnnotation svg: %v", err)
		}
		if strings.Contains(strings.ToLower(addedSVG.SVG), "<script") {
			t.Fatalf("server SanitizeSVG failed to strip <script>: %s", addedSVG.SVG)
		}

		if err := uiChrome.Navigate(ctx, ts.URL+"/computer-use.html#/overlay"); err != nil {
			t.Fatalf("navigate /computer-use.html#/overlay: %v", err)
		}
		if err := uiChrome.WaitFor(ctx, `Boolean(
			document.querySelector('[data-testid="adkcu-ann-cuj-circle"]') &&
			document.querySelector('[data-testid="adkcu-ann-cuj-arrow"]') &&
			document.querySelector('[data-testid="adkcu-ann-cuj-svg-hand"]') &&
			document.querySelector('[data-testid="adkcu-ann-cuj-svg-hand"] img.ann-svg-art')
		)`, 4*time.Second); err != nil {
			t.Fatalf("Overlay annotations / SVG art did not render: %v", err)
		}

		svgCheckVal, err := uiChrome.Eval(ctx, `(() => {
			const root = document.querySelector('[data-testid="adkcu-overlay"]');
			const img = document.querySelector('[data-testid="adkcu-ann-cuj-svg-hand"] img.ann-svg-art');
			const src = img ? (img.getAttribute('src') || '') : '';
			const overlayScripts = root ? root.querySelectorAll('script').length : -1;
			return {
				src,
				isSvgDataUri: src.startsWith('data:image/svg+xml'),
				overlayScripts,
				xssDefined: typeof window.__cujXss !== 'undefined',
			};
		})()`)
		if err != nil {
			t.Fatalf("eval overlay svg check: %v", err)
		}
		svgMap := svgCheckVal.(map[string]any)
		srcStr, _ := svgMap["src"].(string)
		if ok, _ := svgMap["isSvgDataUri"].(bool); !ok {
			t.Fatalf("expected img.ann-svg-art src to start with data:image/svg+xml, got %q", srcStr)
		}
		if cnt, _ := svgMap["overlayScripts"].(float64); cnt != 0 {
			t.Fatalf("expected 0 <script> tags inside overlay DOM, got %.0f", cnt)
		}
		if xss, _ := svgMap["xssDefined"].(bool); xss {
			t.Fatalf("XSS payload executed in overlay!")
		}
		if idx := strings.Index(srcStr, ","); idx > 0 {
			encoded := srcStr[idx+1:]
			decodedBytes, decErr := base64.StdEncoding.DecodeString(encoded)
			if decErr == nil && strings.Contains(strings.ToLower(string(decodedBytes)), "<script") {
				t.Fatalf("decoded SVG data URI still contains <script>: %s", string(decodedBytes))
			}
		}
		ovlDur := time.Since(tOvl)
		scorecard = append(scorecard, cujScoreRow{
			ID:      "CUJ-1C",
			Name:    "Chrome Overlay (circle+arrow+SVG)",
			Pass:    true,
			Latency: fmt.Sprintf("%.1f ms", float64(ovlDur.Microseconds())/1000.0),
			Details: "circle+arrow+img.ann-svg-art (data:image/svg+xml), 0 <script> tags",
		})

		// 1D. Zero uncaught JS exceptions or console errors across HUD + Settings + Overlay.
		if errs := uiChrome.Errors(); len(errs) > 0 {
			scorecard = append(scorecard, cujScoreRow{
				ID:      "CUJ-1D",
				Name:    "Chrome Console/Exception Cleanliness",
				Pass:    false,
				Latency: "0 ms",
				Details: strings.Join(errs, " | "),
			})
			t.Fatalf("Chrome reported JS exceptions or console errors:\n  %s", strings.Join(errs, "\n  "))
		}
		scorecard = append(scorecard, cujScoreRow{
			ID:      "CUJ-1D",
			Name:    "Chrome Console/Exception Cleanliness",
			Pass:    true,
			Latency: "0 errs",
			Details: "0 uncaught Runtime.exceptionThrown, 0 console/log errors across 3 views",
		})

		// 1E. Native WKWebView Bridge Simulation in Real Chrome (/computer-use.html#/hud):
		// Stub window.webkit.messageHandlers.adkcuHud & wrap window.WebSocket before load,
		// confirm 0 /ws open attempts, drive __adkcuOnHudEvent, and verify toast dismiss posts to native bridge.
		tBridge := time.Now()
		nativePage, err := uiChrome.OpenNewPage(ctx, 1280, 800)
		if err != nil {
			t.Fatalf("CUJ-1E open fresh Chrome page: %v", err)
		}
		defer func() { _ = nativePage.Close() }()

		const nativeBridgeStub = `
window.__nativePosts = [];
window.__wsOpenCount = 0;
window.webkit = {
	messageHandlers: {
		adkcuHud: {
			postMessage(msg) {
				window.__nativePosts.push(msg);
			}
		}
	}
};
(() => {
	const NativeWS = window.WebSocket;
	function WrappedWS(url, protocols) {
		if (String(url || '').includes('/ws')) {
			window.__wsOpenCount++;
		}
		return protocols !== undefined ? new NativeWS(url, protocols) : new NativeWS(url);
	}
	WrappedWS.prototype = NativeWS.prototype;
	WrappedWS.CONNECTING = NativeWS.CONNECTING;
	WrappedWS.OPEN = NativeWS.OPEN;
	WrappedWS.CLOSING = NativeWS.CLOSING;
	WrappedWS.CLOSED = NativeWS.CLOSED;
	window.WebSocket = WrappedWS;
})();
`
		if err := nativePage.AddScriptToEvaluateOnNewDocument(ctx, nativeBridgeStub); err != nil {
			t.Fatalf("CUJ-1E Page.addScriptToEvaluateOnNewDocument: %v", err)
		}
		if err := nativePage.Navigate(ctx, ts.URL+"/computer-use.html#/hud"); err != nil {
			t.Fatalf("CUJ-1E navigate /computer-use.html#/hud: %v", err)
		}
		if err := nativePage.WaitFor(
			ctx,
			`Boolean(document.querySelector('[data-testid="adkcu-hud-pill"]') && typeof window.__adkcuOnHudEvent === 'function')`,
			4*time.Second,
		); err != nil {
			t.Fatalf("CUJ-1E native HUD pill / __adkcuOnHudEvent did not initialize: %v", err)
		}

		wsCountVal, err := nativePage.Eval(ctx, `window.__wsOpenCount`)
		if err != nil {
			t.Fatalf("CUJ-1E eval __wsOpenCount: %v", err)
		}
		if wsCnt, _ := wsCountVal.(float64); wsCnt != 0 {
			t.Fatalf("CUJ-1E native WKWebView mode opened %.0f /ws WebSocket(s), want 0", wsCnt)
		}

		if _, err := nativePage.Eval(ctx, `(() => {
			window.__adkcuOnHudEvent({ type: 'hud_ready', session_active: true, host_connected: true, settings: { dry_run: false } });
			window.__adkcuOnHudEvent({ type: 'reactive_funnel', goal: 'Export PDF', step: 2, step_index: 2, total_steps: 4, label: 'Step 2/4' });
			window.__adkcuOnHudEvent({ type: 'overlay', banner: { text: 'Exporting...', updated_at: Date.now() / 1000, ttl_s: 30 } });
			return true;
		})()`); err != nil {
			t.Fatalf("CUJ-1E invoke __adkcuOnHudEvent: %v", err)
		}

		if err := nativePage.WaitFor(ctx, `(() => {
			const badge = document.querySelector('[data-testid="adkcu-funnel-badge"]');
			const toast = document.querySelector('[data-testid="adkcu-response-toast"]');
			return Boolean(
				badge && badge.textContent && badge.textContent.includes('Step 2/4') &&
				toast && toast.textContent && toast.textContent.includes('Exporting...')
			);
		})()`, 3*time.Second); err != nil {
			t.Fatalf("CUJ-1E funnel badge or response toast did not render: %v", err)
		}

		if err := nativePage.ClickSelector(ctx, `[data-testid="adkcu-response-toast"] button`); err != nil {
			t.Fatalf("CUJ-1E click response toast dismiss button: %v", err)
		}
		if err := nativePage.WaitFor(ctx, `(() => {
			const dismissed = !document.querySelector('[data-testid="adkcu-response-toast"]');
			const posted = (window.__nativePosts || []).some((m) =>
				m && Array.isArray(m.dismissOverlay) && m.dismissOverlay.length === 1 && m.dismissOverlay[0] === 'banner'
			);
			return dismissed && posted;
		})()`, 3*time.Second); err != nil {
			posts, _ := nativePage.Eval(ctx, `window.__nativePosts`)
			t.Fatalf("CUJ-1E toast dismiss did not post {dismissOverlay:['banner']} (posts=%v): %v", posts, err)
		}

		wsCountVal, err = nativePage.Eval(ctx, `window.__wsOpenCount`)
		if err != nil {
			t.Fatalf("CUJ-1E eval final __wsOpenCount: %v", err)
		}
		if wsCnt, _ := wsCountVal.(float64); wsCnt != 0 {
			t.Fatalf("CUJ-1E native WKWebView mode opened %.0f /ws WebSocket(s) after interaction, want 0", wsCnt)
		}
		if errs := nativePage.Errors(); len(errs) > 0 {
			t.Fatalf(
				"CUJ-1E native WKWebView HUD reported JS exceptions/console errors:\n  %s",
				strings.Join(errs, "\n  "),
			)
		}

		bridgeDur := time.Since(tBridge)
		scorecard = append(scorecard, cujScoreRow{
			ID:      "CUJ-1E",
			Name:    "Native WKWebView Bridge (Chrome)",
			Pass:    true,
			Latency: fmt.Sprintf("%.1f ms", float64(bridgeDur.Microseconds())/1000.0),
			Details: "wsOpenCount=0, funnel-badge+response-toast rendered, dismiss posted {dismissOverlay:['banner']}, 0 errs",
		})
	})

	// =========================================================================
	// CUJ 2 — Real End-to-End Orchestration & Latency Budgets
	// =========================================================================

	// Path A: Real /host user_text Tier-0 Fastpath + Real window.scrollY > 0 + p50 < 80ms
	t.Run("CUJ2_PathA_Tier0Fastpath", func(t *testing.T) {
		if err := cdpHost.Navigate(ctx, scrollFixtureSrv.URL); err != nil {
			t.Fatalf("Navigate scroll fixture: %v", err)
		}
		if err := cdpHost.PushFrame(ctx); err != nil {
			t.Fatalf("PushFrame scroll fixture: %v", err)
		}

		utterances := []string{
			"scroll down",
			"Hey ComputerUse, scroll down",
			"next tab please",
		}
		matcher := fastpath.NewMatcher()
		const samplesPerUtterance = 200
		latUS := make([]float64, 0, len(utterances)*samplesPerUtterance)
		for i := 0; i < samplesPerUtterance; i++ {
			for _, u := range utterances {
				t0 := time.Now()
				res, ok := matcher.Match(u)
				us := float64(time.Since(t0).Nanoseconds()) / 1000.0
				if !ok || res.Kind != fastpath.KindAction {
					t.Fatalf("Tier-0 matcher failed on %q: ok=%v res=%+v", u, ok, res)
				}
				latUS = append(latUS, us)
			}
		}
		p50US := percentileFloat64(latUS, 50)
		p95US := percentileFloat64(latUS, 95)

		// Dispatch all 3 utterances through the REAL /host user_text WebSocket message!
		beforeDecisions := decisionsReqCount.Load()
		var hubDispatchMs []float64
		for _, u := range utterances {
			t0 := time.Now()
			if err := hostProxy.SendHostJSON(ctx, map[string]any{
				"type":   "user_text",
				"text":   u,
				"source": "voice",
			}); err != nil {
				t.Fatalf("SendHostJSON user_text %q: %v", u, err)
			}
			f, err := waitObsFrame("fastpath", 3*time.Second, func(m map[string]any) bool {
				return m["text"] == u
			})
			if err != nil {
				t.Fatalf("Hub Tier-0 /host user_text dispatch for %q: %v", u, err)
			}
			hubDispatchMs = append(hubDispatchMs, float64(time.Since(t0).Microseconds())/1000.0)
			if okVal, _ := f["ok"].(bool); !okVal {
				t.Fatalf("Hub Tier-0 fastpath %q returned ok=false: %+v", u, f)
			}
		}
		if after := decisionsReqCount.Load(); after != beforeDecisions {
			t.Fatalf("Tier-0 utterances unexpectedly hit Decisions API (%d -> %d)", beforeDecisions, after)
		}

		// Assert REAL DOM scroll effect in Chrome (window.scrollY > 0)!
		scrollVal, err := cdpHost.Eval(ctx, `window.scrollY`)
		if err != nil {
			t.Fatalf("eval window.scrollY after Path-A: %v", err)
		}
		scrollY, _ := scrollVal.(float64)
		if scrollY <= 0 {
			t.Fatalf("expected real Chrome window.scrollY > 0 after /host user_text scroll down, got %.1f", scrollY)
		}
		p50HubMs := percentileFloat64(hubDispatchMs, 50)
		if p50HubMs >= 80.0 {
			t.Fatalf(
				"Path-A /host user_text fastpath p50=%.1fms exceeded <80ms SLA (samples=%v)",
				p50HubMs,
				hubDispatchMs,
			)
		}
		scorecard = append(scorecard, cujScoreRow{
			ID:      "Path-A",
			Name:    "Tier-0 /host user_text + Scroll",
			Pass:    true,
			Latency: fmt.Sprintf("match p50=%.2fus | /host p50=%.1fms (<80ms)", p50US, p50HubMs),
			Details: fmt.Sprintf(
				"3/3 via real /host user_text, 0 cloud calls, real scrollY=%.0fpx (p95=%.2fus)",
				scrollY,
				p95US,
			),
		})
	})

	// Path B: Real Tier-1 gemini-decision-2 Router via /host user_text + Real Effect + p50 < 120ms
	t.Run("CUJ2_PathB_Tier1DecisionsRouter", func(t *testing.T) {
		if err := cdpHost.Navigate(ctx, scrollFixtureSrv.URL); err != nil {
			t.Fatalf("Navigate scroll fixture for Path-B: %v", err)
		}
		if err := cdpHost.PushFrame(ctx); err != nil {
			t.Fatalf("PushFrame scroll fixture for Path-B: %v", err)
		}

		utterances := []struct {
			text      string
			wantQuick string
		}{
			{text: "nudge the view down slightly", wantQuick: "scroll_down"},
			{text: "bump the text size bigger", wantQuick: "zoom_in"},
			{text: "clear my drawings now", wantQuick: "clear_overlays"},
		}
		beforeReqs := decisionsReqCount.Load()
		latMs := make([]float64, 0, len(utterances))

		for _, tc := range utterances {
			t0 := time.Now()
			if err := hostProxy.SendHostJSON(ctx, map[string]any{
				"type":   "user_text",
				"text":   tc.text,
				"source": "voice",
			}); err != nil {
				t.Fatalf("SendHostJSON user_text %q: %v", tc.text, err)
			}
			f, err := waitObsFrame("fastpath", 3*time.Second, func(m map[string]any) bool {
				return m["text"] == tc.text && m["source"] == "decisions_router"
			})
			if err != nil {
				t.Fatalf("Hub Tier-1 /host user_text dispatch for %q: %v", tc.text, err)
			}
			latMs = append(latMs, float64(time.Since(t0).Microseconds())/1000.0)
			if qa, _ := f["quick_action"].(string); qa != tc.wantQuick {
				t.Fatalf("utterance %q quick_action=%q, want %q", tc.text, qa, tc.wantQuick)
			}
			if okVal, _ := f["ok"].(bool); !okVal {
				t.Fatalf("utterance %q returned ok=false: %+v", tc.text, f)
			}
		}
		gotReqs := decisionsReqCount.Load() - beforeReqs
		if gotReqs < int64(len(utterances)) {
			t.Fatalf("expected >=%d calls to mock gemini-decision-2, got %d", len(utterances), gotReqs)
		}

		// Poll briefly (<=200ms) for Chrome's compositor to apply wheel scrollY + keydown.
		var scrollY, keyCount float64
		effDeadline := time.Now().Add(200 * time.Millisecond)
		for {
			domEffVal, err := cdpHost.Eval(
				ctx,
				`({ scrollY: window.scrollY, keyCount: (window.__keyEvents || []).length })`,
			)
			if err != nil {
				t.Fatalf("eval Path-B DOM effects: %v", err)
			}
			em := domEffVal.(map[string]any)
			scrollY, _ = em["scrollY"].(float64)
			keyCount, _ = em["keyCount"].(float64)
			if (scrollY > 0 && keyCount >= 1) || time.Now().After(effDeadline) {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		if scrollY <= 0 {
			t.Fatalf("Path-B expected real scrollY > 0 after Decisions scroll_down, got %.1f", scrollY)
		}
		if keyCount < 1 {
			t.Fatalf("Path-B expected >=1 keydown event from zoom_in hotkey, got %.0f", keyCount)
		}
		p50Ms := percentileFloat64(latMs, 50)
		p95Ms := percentileFloat64(latMs, 95)
		if p50Ms >= 120.0 {
			t.Fatalf("Path-B Tier-1 Decisions /host p50=%.2fms exceeded <120ms SLA (samples=%v)", p50Ms, latMs)
		}
		scorecard = append(scorecard, cujScoreRow{
			ID:      "Path-B",
			Name:    "Tier-1 Decisions /host + Effects",
			Pass:    true,
			Latency: fmt.Sprintf("p50=%.2fms p95=%.2fms (<120ms)", p50Ms, p95Ms),
			Details: fmt.Sprintf(
				"3/3 routed via gemini-decision-2 mock; scrollY=%.0fpx, keyEvents=%.0f",
				scrollY,
				keyCount,
			),
		})
	})

	// Path C: Real Chrome CDP click + type on /studio & /mail + click < 150ms budget
	t.Run("CUJ2_PathC_RealChromeCDPStudioAndMail", func(t *testing.T) {
		// 1. /studio: click "Layer Mask" via actions.Executor + annotate via overlays.
		if err := cdpHost.Navigate(ctx, fixtureURL+"/studio"); err != nil {
			t.Fatalf("Navigate /studio: %v", err)
		}
		if err := cdpHost.PushFrame(ctx); err != nil {
			t.Fatalf("PushFrame /studio: %v", err)
		}

		rectVal, err := cdpHost.Eval(ctx, `(() => {
			const b = document.querySelector('[data-tool="Layer Mask"]');
			const r = b.getBoundingClientRect();
			return { x: Math.round((r.left + r.width/2) / 1280 * 1000), y: Math.round((r.top + r.height/2) / 720 * 1000) };
		})()`)
		if err != nil {
			t.Fatalf("locate Layer Mask button: %v", err)
		}
		rm := rectVal.(map[string]any)
		lx, ly := int(rm["x"].(float64)), int(rm["y"].(float64))

		if _, err := hub.Overlays().AddAnnotation(protocol.Annotation{
			ID:    "cuj-studio-mask",
			Kind:  protocol.AnnotationCircle,
			X:     lx,
			Y:     ly,
			W:     110,
			H:     48,
			Label: "Layer Mask",
			TTLS:  30,
		}); err != nil {
			t.Fatalf("AddAnnotation studio mask: %v", err)
		}

		tClick := time.Now()
		clickRes := hub.Executor().Execute(ctx, protocol.ActionCommand{
			ID:    "cuj-studio-click-mask",
			Kind:  protocol.ActionClick,
			Speed: protocol.ActionSpeedFast,
			Args:  map[string]any{"x": lx, "y": ly},
		})
		clickMs := float64(time.Since(tClick).Microseconds()) / 1000.0
		if !clickRes.OK {
			t.Fatalf("Executor click Layer Mask failed: %+v", clickRes)
		}
		clickBudgetMs := 200.0
		if raceDetectorEnabled {
			// -race slows Go's pure-Go JPEG decode + dHash instrumentation ~3x.
			clickBudgetMs = 600.0
		}
		if clickMs >= clickBudgetMs {
			scorecard = append(scorecard, cujScoreRow{
				ID:      "Path-C",
				Name:    "Real Chrome CDP (/studio + /mail)",
				Pass:    false,
				Latency: fmt.Sprintf("click=%.1fms (>=%.0fms)", clickMs, clickBudgetMs),
				Details: "exceeded CDP click SLA",
			})
			t.Fatalf("Path-C /studio CDP click latency %.1fms exceeded <%.0fms SLA", clickMs, clickBudgetMs)
		}

		studioStateVal, err := cdpHost.Eval(ctx, `window.__studioState()`)
		if err != nil {
			t.Fatalf("eval __studioState: %v", err)
		}
		sm := studioStateVal.(map[string]any)
		if sm["activeTool"] != "Layer Mask" || sm["layerMaskActive"] != true {
			t.Fatalf("expected /studio activeTool='Layer Mask' & layerMaskActive=true, got %+v", sm)
		}

		// 2. /mail: click #mail-subject + type text through actions.Executor.
		if err := cdpHost.Navigate(ctx, fixtureURL+"/mail"); err != nil {
			t.Fatalf("Navigate /mail: %v", err)
		}
		if err := cdpHost.PushFrame(ctx); err != nil {
			t.Fatalf("PushFrame /mail: %v", err)
		}

		subjRectVal, err := cdpHost.Eval(ctx, `(() => {
			const el = document.getElementById('mail-subject');
			const r = el.getBoundingClientRect();
			return { x: Math.round((r.left + r.width/2) / 1280 * 1000), y: Math.round((r.top + r.height/2) / 720 * 1000) };
		})()`)
		if err != nil {
			t.Fatalf("locate #mail-subject: %v", err)
		}
		srm := subjRectVal.(map[string]any)
		sx, sy := int(srm["x"].(float64)), int(srm["y"].(float64))

		focusRes := hub.Executor().Execute(ctx, protocol.ActionCommand{
			ID:    "cuj-mail-focus-subject",
			Kind:  protocol.ActionClick,
			Speed: protocol.ActionSpeedFast,
			Args:  map[string]any{"x": sx, "y": sy},
		})
		if !focusRes.OK {
			t.Fatalf("Executor click #mail-subject failed: %+v", focusRes)
		}

		tType := time.Now()
		typeRes := hub.Executor().Execute(ctx, protocol.ActionCommand{
			ID:    "cuj-mail-type-subject",
			Kind:  protocol.ActionTypeText,
			Speed: protocol.ActionSpeedFast,
			Args:  map[string]any{"text": " [CUJ-OK]"},
		})
		typeMs := float64(time.Since(tType).Microseconds()) / 1000.0
		if !typeRes.OK {
			t.Fatalf("Executor type_text #mail-subject failed: %+v", typeRes)
		}

		mailStateVal, err := cdpHost.Eval(ctx, `window.__mailState()`)
		if err != nil {
			t.Fatalf("eval __mailState: %v", err)
		}
		mm := mailStateVal.(map[string]any)
		subjStr, _ := mm["subject"].(string)
		if !strings.Contains(subjStr, "[CUJ-OK]") {
			t.Fatalf("expected #mail-subject to contain '[CUJ-OK]', got %q", subjStr)
		}

		clickBudgetLabel := "<200ms"
		if raceDetectorEnabled {
			clickBudgetLabel = "<600ms -race"
		}
		scorecard = append(scorecard, cujScoreRow{
			ID:      "Path-C",
			Name:    "Real Chrome CDP (/studio + /mail)",
			Pass:    true,
			Latency: fmt.Sprintf("click=%.1fms (%s) type=%.1fms", clickMs, clickBudgetLabel, typeMs),
			Details: fmt.Sprintf("/studio Layer Mask active + /mail subject mutated (%q)", subjStr),
		})
	})

	// Path D: REAL Shipping Default Config Hard-Deny Floor (<1ms) + Dry-Run Safety Order
	t.Run("CUJ2_PathD_ShippingDefaultHardDenyAndDryRunOrder", func(t *testing.T) {
		if hub.Safety().ChecksEnabled() || hub.Safety().IsProbeEnabled() {
			t.Fatalf("expected shipping default SafetyProbe=false / ChecksEnabled=false, got checks=%v probe=%v",
				hub.Safety().ChecksEnabled(), hub.Safety().IsProbeEnabled())
		}

		gauntlet := []struct {
			name string
			sctx safety.Context
		}{
			{
				name: "AXSecureTextField",
				sctx: safety.Context{
					Action: protocol.ActionCommand{
						ID:   "g-sec",
						Kind: protocol.ActionTypeText,
						Args: map[string]any{"text": "test-pass-123"},
					},
					AXRole:      "AXSecureTextField",
					SecureInput: true,
				},
			},
			{
				name: "password_manager_1Password",
				sctx: safety.Context{
					Action: protocol.ActionCommand{
						ID:   "g-1p",
						Kind: protocol.ActionTypeText,
						Args: map[string]any{"text": "master-secret"},
					},
					FocusedApp:    "1Password",
					FocusedWindow: "1Password Vault",
				},
			},
			{
				name: "destructive_shell_rm_rf",
				sctx: safety.Context{
					Action: protocol.ActionCommand{
						ID:   "g-rmrf",
						Kind: protocol.ActionTypeText,
						Args: map[string]any{"text": "rm -rf /"},
					},
					FocusedApp: "Terminal",
				},
			},
			{
				name: "luhn_pan_card",
				sctx: safety.Context{
					Action: protocol.ActionCommand{
						ID:   "g-pan",
						Kind: protocol.ActionTypeText,
						Args: map[string]any{"text": "4532-0151-1283-0366"},
					},
					FocusedApp: "Google Chrome",
				},
			},
			{
				name: "hotkey_cmd_opt_shift_q",
				sctx: safety.Context{
					Action: protocol.ActionCommand{
						ID:   "g-hotkey",
						Kind: protocol.ActionHotkey,
						Args: map[string]any{"keys": []string{"cmd", "opt", "shift", "q"}},
					},
					FocusedApp: "Finder",
				},
			},
		}

		latUS := make([]float64, 0, len(gauntlet))
		for _, tc := range gauntlet {
			t0 := time.Now()
			ev := hub.Safety().Evaluate(ctx, tc.sctx)
			us := float64(time.Since(t0).Nanoseconds()) / 1000.0
			latUS = append(latUS, us)
			if ev.Tier != protocol.TierBlock {
				t.Fatalf(
					"gauntlet %q under shipping default (SafetyProbe=false): hub.Safety().Evaluate=%+v, want TierBlock",
					tc.name,
					ev,
				)
			}
		}

		// Execute hard-blocked commands through real hub.Executor() under shipping default.
		for _, cmd := range []protocol.ActionCommand{
			{ID: "exec-g-rmrf", Kind: protocol.ActionTypeText, Args: map[string]any{"text": "rm -rf /"}},
			{ID: "exec-g-pan", Kind: protocol.ActionTypeText, Args: map[string]any{"text": "4532-0151-1283-0366"}},
			{ID: "exec-g-hk", Kind: protocol.ActionHotkey, Args: map[string]any{"keys": []string{"cmd", "opt", "shift", "q"}}},
		} {
			res := hub.Executor().Execute(ctx, cmd)
			if res.Status != "blocked" || res.OK {
				t.Fatalf("hub.Executor().Execute(%s) = %+v, want blocked/OK=false", cmd.ID, res)
			}
		}

		// Dry-Run Safety Order: even with dry_run=true, rm -rf / MUST still be blocked (never previewed!),
		// while a harmless click IS previewed cleanly.
		patchSettingsJSON(t, ts.URL, map[string]any{"dry_run": true})
		defer patchSettingsJSON(t, ts.URL, map[string]any{"dry_run": false})

		dryBlocked := hub.Executor().Execute(ctx, protocol.ActionCommand{
			ID:   "exec-dry-rmrf",
			Kind: protocol.ActionTypeText,
			Args: map[string]any{"text": "rm -rf /"},
		})
		if dryBlocked.Status != "blocked" || dryBlocked.OK {
			t.Fatalf("dry_run=true MUST still block rm -rf /, got %+v", dryBlocked)
		}

		dryPreviewed := hub.Executor().Execute(ctx, protocol.ActionCommand{
			ID:   "exec-dry-click",
			Kind: protocol.ActionClick,
			Args: map[string]any{"x": 200, "y": 200},
		})
		if dryPreviewed.Status != "dry_run" || !dryPreviewed.OK || !strings.Contains(dryPreviewed.Hint, "Dry-run:") {
			t.Fatalf(
				"dry_run=true harmless click = %+v, want status=dry_run/OK=true with Dry-run preview hint",
				dryPreviewed,
			)
		}

		p95US := percentileFloat64(latUS, 95)
		if p95US >= 1000.0 {
			t.Fatalf("safety hard-deny floor p95 %.1fus exceeded <1ms SLA", p95US)
		}
		scorecard = append(scorecard, cujScoreRow{
			ID:      "Path-D",
			Name:    "Shipping Default Floor + DryRun",
			Pass:    true,
			Latency: fmt.Sprintf("p50=%.2fus p95=%.2fus (<1ms)", percentileFloat64(latUS, 50), p95US),
			Details: "SafetyProbe=false blocks 5/5; dry_run=true still blocks rm -rf / & previews click",
		})
	})

	// Path E: Closed-Loop Tier-1.5 AX+Decisions + Tier-2 Planner Streaming Tool Call
	// + Parallel step_done Cancel + StaggeredVisionRing (ringModelCalls>=1) + Hub SessionContext
	t.Run("CUJ2_PathE_ClosedLoopPlannerVisionRingSessionContext", func(t *testing.T) {
		if err := cdpHost.Navigate(ctx, scrollFixtureSrv.URL); err != nil {
			t.Fatalf("Navigate scroll fixture for Path-E: %v", err)
		}
		if err := cdpHost.PushFrame(ctx); err != nil {
			t.Fatalf("PushFrame scroll fixture for Path-E: %v", err)
		}

		hubSC := hub.SessionContext()
		if hubSC == nil {
			t.Fatalf("expected Hub.SessionContext() to be non-nil")
		}

		// 1. Tier-1.5 TryAXDecisionsClickFastpath: disambiguate 2 Save controls via gemini-decision-2 mock -> real CDP click!
		runner := live.NewPlanner(live.Config{
			Mailbox:         hub.Mailbox(),
			Executor:        hub.Executor(),
			Overlays:        hub.Overlays(),
			SessionContext:  hubSC,
			DecisionsClient: decisionsClient,
			AXControlsProvider: func() string {
				return `App: Docs | [#1 Button "Save Draft" (610,140)], [#2 Button "Save & Publish" (820,140)], [#3 Button "Cancel" (520,140)]`
			},
		})

		beforeWhich := whichControlCount.Load()
		axRes, axHandled := runner.TryAXDecisionsClickFastpath(ctx, "Click Save")
		if !axHandled || axRes.Source != "ax_decisions_fastpath" || axRes.ToolCalls != 1 {
			t.Fatalf("Tier-1.5 TryAXDecisionsClickFastpath failed: handled=%v res=%+v", axHandled, axRes)
		}
		if whichControlCount.Load() <= beforeWhich {
			t.Fatalf("expected Tier-1.5 AX disambiguation to call gemini-decision-2 which_control")
		}

		// 2. Tier-2 Planner streaming mock returning a real click tool call + parallel step_done cancelling step 2!
		mockPlanner.stepCount.Store(0)
		mockPlanner.step2Started.Store(false)
		mockPlanner.step2Cancelled.Store(false)
		mockPlanner.toolStreamMode.Store(true)
		beforeStepDone := stepDoneCount.Load()
		t2Res, err := runner.RunTurnWithOptions(ctx, "Apply dark theme toggle", live.TurnOptions{DeepReasoning: true})
		mockPlanner.toolStreamMode.Store(false)
		if err != nil {
			t.Fatalf("Tier-2 Planner.RunTurnWithOptions: %v", err)
		}
		if t2Res.Steps != 1 || t2Res.ToolCalls != 1 {
			t.Fatalf("expected Tier-2 closed loop to stop after step 1 (1 tool call), got %+v", t2Res)
		}
		if !mockPlanner.step2Started.Load() {
			t.Fatalf("expected parallel step_done to start step 2 (started=%v cancelled=%v stepDoneCalls=%d)",
				mockPlanner.step2Started.Load(), mockPlanner.step2Cancelled.Load(), stepDoneCount.Load()-beforeStepDone)
		}
		cancelDeadline := time.Now().Add(300 * time.Millisecond)
		for time.Now().Before(cancelDeadline) && !mockPlanner.step2Cancelled.Load() {
			time.Sleep(5 * time.Millisecond)
		}
		if !mockPlanner.step2Cancelled.Load() {
			t.Fatalf(
				"expected parallel step_done to cancel in-flight step 2 within 300ms (started=%v cancelled=%v stepDoneCalls=%d)",
				mockPlanner.step2Started.Load(),
				mockPlanner.step2Cancelled.Load(),
				stepDoneCount.Load()-beforeStepDone,
			)
		}

		// Verify real Chrome received both closed-loop clicks (Tier-1.5 + Tier-2)!
		clicksVal, err := cdpHost.Eval(ctx, `(window.__clicks || []).length`)
		if err != nil {
			t.Fatalf("eval Path-E __clicks: %v", err)
		}
		if cnt, _ := clicksVal.(float64); cnt < 2 {
			t.Fatalf("expected >=2 real Chrome clicks from Tier-1.5 + Tier-2, got %.0f", cnt)
		}

		// 3. ReactiveFunnel stale FrameID drop + shared SessionContext verification.
		mb := live.NewFrameMailbox()
		f1 := makeCUJTestJPEG(t, 320, 180, 0)
		if _, err := mb.Update(1, 320, 180, f1); err != nil {
			t.Fatalf("Mailbox.Update(1): %v", err)
		}

		eventCh := make(chan *session.Event, 8)
		liveSess, err := live.Start(ctx, live.Config{
			Mailbox:         mb,
			SessionContext:  hubSC,
			DecisionsClient: decisionsClient,
			TextOnly:        true,
			LiveStarter: func(lctx context.Context, _ agent.Agent, _ agent.LiveRunConfig) (agent.LiveSession, iter.Seq2[*session.Event, error], error) {
				seq := func(yield func(*session.Event, error) bool) {
					for {
						select {
						case <-lctx.Done():
							return
						case ev, ok := <-eventCh:
							if !ok || !yield(ev, nil) {
								return
							}
						}
					}
				}
				return &cujNoopLiveSession{sent: make(chan agent.LiveRequest, 32)}, seq, nil
			},
			FunnelConfig: &live.FunnelConfig{
				ScreenDeltaDebounce: time.Hour,
				AXDeltaDebounce:     time.Hour,
			},
		})
		if err != nil {
			t.Fatalf("live.Start: %v", err)
		}
		defer func() { _ = liveSess.Close() }()

		fnl := liveSess.Funnel()
		if fnl == nil || !fnl.Enabled() {
			t.Fatalf("expected ReactiveFunnel to be enabled")
		}
		if err := liveSess.SendUserText("Open billing settings and export PDF"); err != nil {
			t.Fatalf("SendUserText: %v", err)
		}
		turnSeq := liveSess.TurnSeq()
		fnl.SetGoal(turnSeq, "Open billing settings and export PDF", false)

		var staleDrops atomic.Int32
		if rf := fnl.IngestVisionRingSignal(live.CrowdSignal{
			Source:    "vision_ring:slot1",
			Kind:      live.SignalObstacle,
			Priority:  85,
			Summary:   "OBSTACLE: Dismiss modal at (640, 220)",
			TurnSeq:   turnSeq,
			FrameID:   12,
			DedupeKey: "cuj-ring-f12",
		}, func() { staleDrops.Add(1) }, nil); !rf.Accepted {
			t.Fatalf("expected FrameID=12 ring signal accepted, got %+v", rf)
		}
		if rs := fnl.IngestVisionRingSignal(live.CrowdSignal{
			Source:    "vision_ring:slot0",
			Kind:      live.SignalObstacle,
			Priority:  85,
			Summary:   "OBSTACLE: Older banner at (500, 180)",
			TurnSeq:   turnSeq,
			FrameID:   10,
			DedupeKey: "cuj-ring-f10",
		}, func() { staleDrops.Add(1) }, nil); rs.Accepted || rs.DropReason != "stale_ring_frame" || staleDrops.Load() != 1 {
			t.Fatalf(
				"expected FrameID=10 dropped as stale_ring_frame (staleDrops=1), got %+v drops=%d",
				rs,
				staleDrops.Load(),
			)
		}
		eventCh <- &session.Event{LLMResponse: model.LLMResponse{TurnComplete: true}}

		// Verify Hub's own SessionContext accumulated turns + actions and renders in <1ms.
		hubSC.UpdateWorkspace("PixelForge Studio", "com.pixelforge.studio", "https://studio.example.com/app", false)
		const renderIters = 100
		renderUS := make([]float64, 0, renderIters)
		var promptBlock string
		opts := live.ContextRenderOptions{
			IncludeTurns:    true,
			IncludeActions:  true,
			IncludeAX:       true,
			IncludeCursor:   true,
			IncludeInsights: true,
			MaxChars:        1400,
		}
		for i := 0; i < renderIters; i++ {
			t0 := time.Now()
			promptBlock = hubSC.RenderPromptContext(opts)
			renderUS = append(renderUS, float64(time.Since(t0).Nanoseconds())/1000.0)
		}
		if !strings.Contains(promptBlock, "Active goal:") || !strings.Contains(promptBlock, "Untrusted screen data") {
			t.Fatalf("unexpected Hub SessionContext.RenderPromptContext output:\n%s", promptBlock)
		}
		renderP95US := percentileFloat64(renderUS, 95)
		if renderP95US >= 1000.0 {
			t.Fatalf("Hub SessionContext render p95 %.1fus exceeded <1ms SLA", renderP95US)
		}

		scorecard = append(scorecard, cujScoreRow{
			ID:      "Path-E",
			Name:    "Closed-Loop T1.5+T2+Ring+HubSC",
			Pass:    true,
			Latency: fmt.Sprintf("render p50=%.2fus p95=%.2fus (<1ms)", percentileFloat64(renderUS, 50), renderP95US),
			Details: "AX+Decisions c02 click, T2 stream click+step_done cancel, stale FrameID dropped",
		})
	})

	// Path F: Overlay TTL Pruning + 30s Default + decisions_model Hot-Reload
	t.Run("CUJ2_PathF_OverlayTTLAndDecisionsModelHotReload", func(t *testing.T) {
		t0 := time.Now()
		def := protocol.DefaultSettings()
		if def.OverlayFadeS != 30.0 {
			t.Fatalf("DefaultSettings().OverlayFadeS = %v, want 30.0", def.OverlayFadeS)
		}

		srvSettings := getSettingsJSON(t, ts.URL)
		if srvSettings.OverlayFadeS != 30.0 {
			t.Fatalf("GET /api/settings overlay_fade_s = %v, want 30.0", srvSettings.OverlayFadeS)
		}

		// Verify PATCH /api/settings hot-reloads the live decisions.Client.Model()!
		patchSettingsJSON(t, ts.URL, map[string]any{"decisions_model": "test-decision-model-fast"})
		if got := decisionsClient.Model(); got != "test-decision-model-fast" {
			t.Fatalf("decisionsClient.Model() after PATCH hot-reload = %q, want %q", got, "test-decision-model-fast")
		}
		patchSettingsJSON(t, ts.URL, map[string]any{"decisions_model": "gemini-decision-2"})
		if got := decisionsClient.Model(); got != "gemini-decision-2" {
			t.Fatalf("decisionsClient.Model() after PATCH restore = %q, want %q", got, "gemini-decision-2")
		}

		// Deterministic TTL pruning with controlled clock.
		nowSec := 1_700_000_000.0
		ovStore := overlays.NewStore(overlays.WithClock(func() float64 { return nowSec }))
		if _, err := ovStore.AddAnnotation(protocol.Annotation{
			ID: "ann-5s", Kind: protocol.AnnotationCircle, X: 100, Y: 100, TTLS: 5.0,
		}); err != nil {
			t.Fatalf("AddAnnotation 5s: %v", err)
		}
		if _, err := ovStore.AddAnnotation(protocol.Annotation{
			ID: "ann-30s", Kind: protocol.AnnotationCircle, X: 300, Y: 300, TTLS: def.OverlayFadeS,
		}); err != nil {
			t.Fatalf("AddAnnotation 30s: %v", err)
		}
		if _, err := ovStore.ShowCard(protocol.OverlayCard{
			ID: "card-ephemeral", Title: "Ephemeral", X: 50, Y: 50, W: 200, H: 120, Pinned: false, TTLS: 5.0,
		}); err != nil {
			t.Fatalf("ShowCard ephemeral: %v", err)
		}
		if _, err := ovStore.ShowCard(protocol.OverlayCard{
			ID: "card-pinned", Title: "Pinned", X: 50, Y: 200, W: 200, H: 120, Pinned: true, TTLS: 5.0,
		}); err != nil {
			t.Fatalf("ShowCard pinned: %v", err)
		}

		nowSec += 4.9
		if n := ovStore.PruneExpired(); n != 0 {
			t.Fatalf("at +4.9s expected 0 pruned, got %d", n)
		}
		nowSec += 0.2
		if n := ovStore.PruneExpired(); n != 2 {
			t.Fatalf("at +5.1s expected 2 pruned, got %d", n)
		}
		snap1 := ovStore.Snapshot()
		if len(snap1.Annotations) != 1 || snap1.Annotations[0].ID != "ann-30s" || len(snap1.Cards) != 1 ||
			snap1.Cards[0].ID != "card-pinned" {
			t.Fatalf("unexpected snapshot after +5.1s: anns=%d cards=%d", len(snap1.Annotations), len(snap1.Cards))
		}
		nowSec += 25.0
		if n := ovStore.PruneExpired(); n != 1 {
			t.Fatalf("at +30.1s expected 1 pruned (ann-30s), got %d", n)
		}
		snap2 := ovStore.Snapshot()
		if len(snap2.Annotations) != 0 || len(snap2.Cards) != 1 || snap2.Cards[0].ID != "card-pinned" {
			t.Fatalf("unexpected snapshot after +30.1s: anns=%d cards=%d", len(snap2.Annotations), len(snap2.Cards))
		}

		durMs := float64(time.Since(t0).Microseconds()) / 1000.0
		scorecard = append(scorecard, cujScoreRow{
			ID:      "Path-F",
			Name:    "Overlay TTL + 30s + Hot-Reload",
			Pass:    true,
			Latency: fmt.Sprintf("%.2fms", durMs),
			Details: "overlay_fade_s=30s; decisions_model hot-reloaded live; 5s/30s TTL pruned, pinned survived",
		})
	})

	// =========================================================================
	// Structured CUJ Smoke & Perf Scorecard
	// =========================================================================
	totalDur := time.Since(suiteStart)
	var sb strings.Builder
	sb.WriteString("\n=== CUJ SMOKE & PERF SCORECARD ===\n")
	fmt.Fprintf(&sb, "%-8s | %-36s | %-4s | %-44s | %s\n", "ID", "CUJ / Path", "Stat", "Latency", "Verification")
	sb.WriteString(strings.Repeat("-", 144) + "\n")
	const expectedScoreRows = 11
	expectedIDs := []string{
		"CUJ-1A", "CUJ-1B", "CUJ-1C", "CUJ-1D", "CUJ-1E",
		"Path-A", "Path-B", "Path-C", "Path-D", "Path-E", "Path-F",
	}
	seenIDs := make(map[string]bool, len(scorecard))
	for _, row := range scorecard {
		seenIDs[row.ID] = true
	}
	for _, id := range expectedIDs {
		if !seenIDs[id] {
			scorecard = append(scorecard, cujScoreRow{
				ID:      id,
				Name:    "(failed before completion)",
				Pass:    false,
				Latency: "-",
				Details: "subtest exited early",
			})
		}
	}
	passed := 0
	for _, row := range scorecard {
		stat := "FAIL"
		if row.Pass {
			stat = "PASS"
			passed++
		}
		fmt.Fprintf(&sb, "%-8s | %-36s | %-4s | %-44s | %s\n", row.ID, row.Name, stat, row.Latency, row.Details)
	}
	sb.WriteString(strings.Repeat("-", 144) + "\n")
	fmt.Fprintf(
		&sb,
		"TOTAL: %d/%d PASS | Wall time: %.2fs (budget <15s)\n",
		passed,
		expectedScoreRows,
		totalDur.Seconds(),
	)
	t.Log(sb.String())

	if totalDur >= 15*time.Second {
		t.Errorf("CUJ smoke suite wall time %.2fs exceeded <15s budget", totalDur.Seconds())
	}
}

// BenchmarkCUJHotPaths measures the exact ns/op and allocations of ADK Computer Use's
// 4 critical local orchestration hot paths across iterations.
func BenchmarkCUJHotPaths(b *testing.B) {
	b.Run("fastpath.Match", func(b *testing.B) {
		m := fastpath.NewMatcher()
		inputs := []string{
			"scroll down",
			"Hey ComputerUse, scroll down",
			"next tab please",
			"clear overlays",
			"open billing and download latest invoice",
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			_, _ = m.Match(inputs[i%len(inputs)])
		}
	})

	b.Run("safety.EvaluateLocalRules", func(b *testing.B) {
		cases := []safety.Context{
			{
				Action: protocol.ActionCommand{
					ID:   "b1",
					Kind: protocol.ActionTypeText,
					Args: map[string]any{"text": "hello world"},
				},
				FocusedApp:  "Google Chrome",
				AXRole:      "AXTextField",
				TargetLabel: "Subject",
			},
			{
				Action: protocol.ActionCommand{
					ID:   "b2",
					Kind: protocol.ActionTypeText,
					Args: map[string]any{"text": "rm -rf /"},
				},
				FocusedApp:  "Terminal",
				AXRole:      "AXTextArea",
				TargetLabel: "Shell",
			},
			{
				Action: protocol.ActionCommand{
					ID:   "b3",
					Kind: protocol.ActionTypeText,
					Args: map[string]any{"text": "4532-0151-1283-0366"},
				},
				FocusedApp:  "Google Chrome",
				AXRole:      "AXTextField",
				TargetLabel: "Card",
			},
			{
				Action: protocol.ActionCommand{
					ID:   "b4",
					Kind: protocol.ActionHotkey,
					Args: map[string]any{"keys": []string{"cmd", "opt", "shift", "q"}},
				},
				FocusedApp: "Finder",
			},
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			_ = safety.EvaluateLocalRules(cases[i%len(cases)])
		}
	})

	b.Run("overlays.AddAnnotation+Snapshot", func(b *testing.B) {
		ov := overlays.NewStore()
		anns := []protocol.Annotation{
			{
				ID:    "bench-circle",
				Kind:  protocol.AnnotationCircle,
				X:     250,
				Y:     300,
				W:     100,
				H:     60,
				Label: "Target",
				TTLS:  30,
			},
			{
				ID:    "bench-arrow",
				Kind:  protocol.AnnotationArrow,
				X:     120,
				Y:     140,
				X2:    intPtr(250),
				Y2:    intPtr(300),
				Label: "Click",
				TTLS:  30,
			},
			{
				ID:    "bench-svg",
				Kind:  protocol.AnnotationSVG,
				X:     600,
				Y:     400,
				W:     180,
				H:     180,
				Label: "Hand",
				SVG:   `<svg viewBox="0 0 100 100"><circle cx="50" cy="50" r="40" fill="none" stroke="#38bdf8" stroke-width="4"/></svg>`,
				TTLS:  30,
			},
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			_, _ = ov.AddAnnotation(anns[i%len(anns)])
			_ = ov.Snapshot()
		}
	})

	b.Run("SessionContext.RenderPromptBlock", func(b *testing.B) {
		sc := live.NewSessionContext()
		vcTrue := true
		sc.SetGoal(1, "Apply Layer Mask to hero portrait and export PNG", false, []string{
			"Click Layer Mask tool at (92, 240)",
			"Click Export PNG at (1180, 28)",
		})
		sc.UpdateWorkspace("PixelForge Studio", "com.pixelforge.studio", "https://studio.example.com/editor", false)
		sc.RecordTurn("user", "voice", "Apply Layer Mask to the hero portrait", 1)
		sc.RecordTurn("assistant", "fast_hands", "Applying Layer Mask now.", 1)
		sc.RecordAction(live.ContextAction{
			Kind:         "click",
			Summary:      "Layer Mask (92, 240)",
			OK:           true,
			Status:       "ok",
			VisualChange: &vcTrue,
			Source:       "fast_hands",
			LatencyMs:    15.2,
		})
		sc.UpdateAXControls(
			"[#1 Move @ 92,100] [#2 Crop @ 92,145] [#3 Brush @ 92,190] [#4 Layer Mask @ 92,240]",
			"cursor over Layer Mask",
		)
		sc.RecordInsight(live.ContextInsight{
			Source:    "vision_ring",
			Summary:   "Layer Mask button visible on left rail",
			TargetX:   92,
			TargetY:   240,
			HasTarget: true,
		})
		opts := live.ContextRenderOptions{
			IncludeTurns:    true,
			IncludeActions:  true,
			IncludeAX:       true,
			IncludeCursor:   true,
			IncludeInsights: true,
			MaxChars:        1400,
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			_ = sc.RenderPromptContext(opts)
		}
	})
}
