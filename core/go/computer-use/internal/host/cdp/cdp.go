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
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/coder/websocket"

	"github.com/google/adk-recipes/core/go/computer-use/internal/actions"
	"github.com/google/adk-recipes/core/go/computer-use/internal/host/hostcore"
	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/core/go/computer-use/internal/safety"
	"github.com/google/adk-recipes/core/go/computer-use/internal/vision"
)

const (
	defaultWidth           = 1280
	defaultHeight          = 720
	defaultJPEGQuality     = 70
	defaultFrameInterval   = 750 * time.Millisecond
	defaultCDPPingInterval = 15 * time.Second
	wsWriteTimeout         = 10 * time.Second
	cdpReadLimit           = 16 << 20 // 16 MiB for full-resolution PNG/JPEG screenshots
	hostVersion            = "0.1.0"
	maxAXControlsSnapshot  = 32
	maxAXControlLabelLen   = 76
	maxAXDialogTextLen     = 200
)

// Config configures the isolated ephemeral Chrome CDP host.
type Config struct {
	ServerURL        string
	ChromePath       string
	Name             string
	ClipDir          string
	Width            int
	Height           int
	Headless         *bool // defaults to true
	FrameInterval    time.Duration
	AutoApproveLocal bool
	HTTPClient       *http.Client
}

// DOMElementInfo describes the DOM element hit-tested at a viewport point.
type DOMElementInfo struct {
	Tag               string `json:"tag"`
	InputType         string `json:"input_type"`
	Role              string `json:"role"`
	AriaLabel         string `json:"aria_label"`
	Text              string `json:"text"`
	Placeholder       string `json:"placeholder"`
	Title             string `json:"title"`
	ID                string `json:"id"`
	IsContentEditable bool   `json:"is_content_editable"`
	CrossOriginFrame  bool   `json:"cross_origin_frame,omitempty"`
}

// AXInspection summarizes the accessibility classification of a DOM element.
type AXInspection struct {
	Role        string
	Label       string
	SecureInput bool
	Element     DOMElementInfo
}

// AXControl describes one visible interactive DOM control emitted in ax_controls_snapshot.
type AXControl struct {
	ID         int    `json:"id"`
	Label      string `json:"label"`
	Role       string `json:"role"`
	X          int    `json:"x"`
	Y          int    `json:"y"`
	W          int    `json:"w"`
	H          int    `json:"h"`
	Layer      string `json:"layer,omitempty"`
	DialogText string `json:"dialog_text,omitempty"`
}

// PageAXSnapshot holds visible interactive controls and any active modal dialog.
type PageAXSnapshot struct {
	Controls   []AXControl `json:"controls"`
	DialogText string      `json:"dialog_text,omitempty"`
	Layer      string      `json:"layer,omitempty"`
}

// ClassifyDOMElement maps a DOM hit-test result to macOS-compatible AX role,
// human-readable label, and secure_input flag.
func ClassifyDOMElement(el DOMElementInfo) AXInspection {
	tag := strings.ToLower(strings.TrimSpace(el.Tag))
	inputType := strings.ToLower(strings.TrimSpace(el.InputType))
	ariaRole := strings.ToLower(strings.TrimSpace(el.Role))

	label := firstNonEmpty(
		strings.TrimSpace(el.AriaLabel),
		strings.TrimSpace(el.Text),
		strings.TrimSpace(el.Placeholder),
		strings.TrimSpace(el.Title),
		strings.TrimSpace(el.ID),
	)
	if len(label) > 80 {
		label = strings.TrimSpace(label[:80])
	}

	if el.CrossOriginFrame {
		return AXInspection{Role: "AXWebArea", Label: label, SecureInput: true, Element: el}
	}
	if tag == "input" && inputType == "password" {
		return AXInspection{Role: "AXSecureTextField", Label: label, SecureInput: true, Element: el}
	}

	switch {
	case tag == "button" || ariaRole == "button" ||
		(tag == "input" && (inputType == "submit" || inputType == "button" || inputType == "reset")):
		return AXInspection{Role: "AXButton", Label: label, Element: el}
	case tag == "a" || ariaRole == "link":
		return AXInspection{Role: "AXLink", Label: label, Element: el}
	case tag == "textarea" || el.IsContentEditable || ariaRole == "textbox" ||
		(tag == "input" && (inputType == "" || inputType == "text" || inputType == "email" ||
			inputType == "search" || inputType == "url" || inputType == "tel" || inputType == "number")):
		return AXInspection{Role: "AXTextField", Label: label, Element: el}
	case tag == "input" && inputType == "checkbox" || ariaRole == "checkbox":
		return AXInspection{Role: "AXCheckBox", Label: label, Element: el}
	case tag == "input" && inputType == "radio" || ariaRole == "radio":
		return AXInspection{Role: "AXRadioButton", Label: label, Element: el}
	case tag == "select" || ariaRole == "combobox" || ariaRole == "listbox":
		return AXInspection{Role: "AXPopUpButton", Label: label, Element: el}
	case ariaRole == "dialog" || ariaRole == "alertdialog":
		return AXInspection{Role: "AXSheet", Label: label, Element: el}
	case tag == "canvas" || tag == "img" || tag == "svg":
		return AXInspection{Role: "AXImage", Label: label, Element: el}
	default:
		return AXInspection{Role: "AXGroup", Label: label, Element: el}
	}
}

// FindChrome locates a Chrome or Chromium executable across Linux and macOS.
func FindChrome(override string) (string, error) {
	if p := strings.TrimSpace(override); p != "" {
		if _, err := os.Stat(p); err == nil {
			return p, nil
		}
		return "", fmt.Errorf("configured Chrome binary not found at %q", p)
	}
	if p := strings.TrimSpace(os.Getenv("ADK_COMPUTER_USE_CHROME_PATH")); p != "" {
		if _, err := os.Stat(p); err == nil {
			return p, nil
		}
	}
	if p := strings.TrimSpace(os.Getenv("CHROME_BIN")); p != "" {
		if _, err := os.Stat(p); err == nil {
			return p, nil
		}
	}

	candidates := []string{
		"/usr/bin/google-chrome",
		"/usr/bin/google-chrome-stable",
		"/usr/bin/chromium",
		"/usr/bin/chromium-browser",
		"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
		"/Applications/Chromium.app/Contents/MacOS/Chromium",
	}
	for _, p := range candidates {
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			return p, nil
		}
	}
	for _, bin := range []string{"google-chrome", "google-chrome-stable", "chromium", "chromium-browser"} {
		if p, err := exec.LookPath(bin); err == nil {
			return p, nil
		}
	}
	return "", errors.New("no Chrome/Chromium binary found (set ADK_COMPUTER_USE_CHROME_PATH or CHROME_BIN)")
}

// shouldUseNoSandbox returns true when Chrome needs --no-sandbox (explicit opt-in
// via ADK_COMPUTER_USE_CHROME_NO_SANDBOX=1/true or running as root UID 0 on Linux
// containers where Chrome's setuid/userns sandbox is unavailable).
func shouldUseNoSandbox(goos string, euid int, envVal string) bool {
	v := strings.ToLower(strings.TrimSpace(envVal))
	if v == "1" || v == "true" || v == "yes" {
		return true
	}
	if v == "0" || v == "false" || v == "no" {
		return false
	}
	return goos == "linux" && euid == 0
}

var devToolsWSRegex = regexp.MustCompile(`DevTools listening on (ws://[^\s]+)`)

// ParseDevToolsWSURL extracts the ws:// DevTools URL from a Chrome stderr line.
func ParseDevToolsWSURL(line string) (string, bool) {
	m := devToolsWSRegex.FindStringSubmatch(line)
	if len(m) < 2 {
		return "", false
	}
	return m[1], true
}

// BrowserWSBaseHTTP converts a ws://127.0.0.1:<port>/devtools/... URL into its
// corresponding http://127.0.0.1:<port> JSON endpoint base URL.
func BrowserWSBaseHTTP(wsURL string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(wsURL))
	if err != nil {
		return "", err
	}
	if u.Host == "" {
		return "", fmt.Errorf("missing host in DevTools URL %q", wsURL)
	}
	scheme := "http"
	if strings.EqualFold(u.Scheme, "wss") {
		scheme = "https"
	}
	return scheme + "://" + u.Host, nil
}

// JSDialogEvent records a JavaScript dialog auto-handled by the CDP host.
type JSDialogEvent struct {
	Type     string
	Message  string
	URL      string
	Accepted bool
	At       time.Time
}

// Host is an isolated ephemeral Chrome CDP browser and paired ADK Computer Use host.
type Host struct {
	cfg    Config
	client *http.Client

	cmd                   *exec.Cmd
	stderrDone            chan struct{}
	userDataDir           string
	cdpBrowserWS          string
	cdpPageWS             string
	cdpPingInterval       time.Duration
	cdpConnMu             sync.RWMutex
	cdpReconnectMu        sync.Mutex
	cdpConn               *websocket.Conn
	cdpWriteMu            sync.Mutex
	cdpScreenshotMu       sync.Mutex
	cdpNextID             atomic.Int64
	cdpDiscoveringTargets atomic.Int32
	cdpPending            sync.Map // int64 -> chan cdpResponse
	cdpDone               chan struct{}
	cdpStopCh             chan struct{}

	mu              sync.Mutex
	rt              *hostcore.HostRuntime
	lifecycleCtx    context.Context
	lifecycleCancel context.CancelFunc
	hostID          string
	secret          string
	lastAXDigest    string
	lastTitle       string
	lastAX          AXInspection
	lastDialogText  string
	lastLayer       string
	lastJSDialog    JSDialogEvent
	cursorX         float64
	cursorY         float64
	closed          bool

	axRefreshCancel context.CancelFunc
	axRefreshWG     sync.WaitGroup
	axRefreshActive bool
	axRefreshDirty  bool
	axRefreshGen    uint64
	axRefreshFrame  int64
}

type cdpDriver Host

type cdpFrameMeta struct {
	protocol.HostFrameMeta
	TargetLabel string `json:"target_label,omitempty"`
}

type cdpResponse struct {
	ID     int64           `json:"id"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

// LastJSDialog returns the most recent JavaScript dialog auto-handled by the CDP host.
func (h *Host) LastJSDialog() JSDialogEvent {
	h.mu.Lock()
	ev := h.lastJSDialog
	h.mu.Unlock()
	return ev
}

// Launch starts an isolated Chrome process with a fresh temporary
// --user-data-dir and attaches a raw CDP WebSocket client to its active page.
func Launch(ctx context.Context, cfg Config) (*Host, error) {
	if cfg.Width <= 0 {
		cfg.Width = defaultWidth
	}
	if cfg.Height <= 0 {
		cfg.Height = defaultHeight
	}
	if cfg.FrameInterval <= 0 {
		cfg.FrameInterval = defaultFrameInterval
	}
	if strings.TrimSpace(cfg.Name) == "" {
		cfg.Name = "chrome-cdp-sandbox"
	}
	cfg.ServerURL = strings.TrimRight(strings.TrimSpace(cfg.ServerURL), "/")
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: 15 * time.Second}
	}

	chromeBin, err := FindChrome(cfg.ChromePath)
	if err != nil {
		return nil, err
	}

	userDataDir, err := os.MkdirTemp("", "adk-computer-use-cdp-*")
	if err != nil {
		return nil, fmt.Errorf("create temp user-data-dir: %w", err)
	}

	headless := true
	if cfg.Headless != nil {
		headless = *cfg.Headless
	}

	args := []string{
		"--user-data-dir=" + userDataDir,
		fmt.Sprintf("--window-size=%d,%d", cfg.Width, cfg.Height),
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
	}
	if headless {
		args = append(args, "--headless=new")
	}
	if shouldUseNoSandbox(runtime.GOOS, os.Geteuid(), os.Getenv("ADK_COMPUTER_USE_CHROME_NO_SANDBOX")) {
		args = append(args, "--no-sandbox")
	}
	args = append(args, "about:blank")

	cmd := exec.Command(chromeBin, args...)
	configureChromeProcAttr(cmd)
	stderr, err := cmd.StderrPipe()
	if err != nil {
		_ = os.RemoveAll(userDataDir)
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		_ = os.RemoveAll(userDataDir)
		return nil, fmt.Errorf("start chrome: %w", err)
	}

	stderrDone := make(chan struct{})
	h := &Host{
		cfg:             cfg,
		client:          cfg.HTTPClient,
		cmd:             cmd,
		stderrDone:      stderrDone,
		userDataDir:     userDataDir,
		cdpPingInterval: defaultCDPPingInterval,
		cdpDone:         make(chan struct{}),
		cdpStopCh:       make(chan struct{}),
	}

	browserWS, err := waitForDevToolsURL(ctx, stderr, userDataDir, stderrDone)
	if err != nil {
		_ = h.Close()
		return nil, fmt.Errorf("wait for DevTools port: %w", err)
	}
	h.cdpConnMu.Lock()
	h.cdpBrowserWS = browserWS
	h.cdpConnMu.Unlock()

	pageWS, err := h.resolvePageTarget(ctx, browserWS)
	if err != nil {
		_ = h.Close()
		return nil, fmt.Errorf("resolve page target: %w", err)
	}

	conn, _, err := websocket.Dial(ctx, pageWS, nil)
	if err != nil {
		_ = h.Close()
		return nil, fmt.Errorf("dial CDP page websocket: %w", err)
	}
	conn.SetReadLimit(cdpReadLimit)
	h.cdpConnMu.Lock()
	h.cdpPageWS = pageWS
	h.cdpConn = conn
	doneCh := h.cdpDone
	h.cdpConnMu.Unlock()
	go h.cdpReadLoopFor(conn, doneCh)
	go h.cdpKeepaliveLoop()

	// Enable Page + target discovery (never Runtime.enable, which replays buffered >16 MiB console entries)
	// and set exact viewport dimensions.
	h.initCDPPageConn(ctx, conn, doneCh, true)

	return h, nil
}

// Close terminates the ephemeral Chrome process, closes all WebSockets, and
// deletes the temporary --user-data-dir.
func (h *Host) Close() error {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return nil
	}
	h.closed = true
	rt := h.rt
	cmd := h.cmd
	stderrDone := h.stderrDone
	userDataDir := h.userDataDir
	stopCh := h.cdpStopCh
	axCancel := h.axRefreshCancel
	h.axRefreshCancel = nil
	h.axRefreshDirty = false
	lifecycleCancel := h.lifecycleCancel
	h.cdpConnMu.RLock()
	cdpConn := h.cdpConn
	h.cdpConnMu.RUnlock()
	h.mu.Unlock()

	if lifecycleCancel != nil {
		lifecycleCancel()
	}
	if axCancel != nil {
		axCancel()
	}
	if stopCh != nil {
		close(stopCh)
	}
	if rt != nil {
		_ = rt.Close()
	}
	if cdpConn != nil {
		_ = cdpConn.CloseNow()
	}
	h.axRefreshWG.Wait()
	killChromeProcessTree(cmd, stderrDone)
	if userDataDir != "" {
		_ = os.RemoveAll(userDataDir)
	}
	return nil
}

// lifecycleContext returns a context tied to the Host lifecycle (cancelled on
// Close or cdpStopCh), never to per-call RPC timeouts that would permanently
// tear down shared coder/websocket connections if a write hit a short deadline.
func (h *Host) lifecycleContext() context.Context {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.lifecycleCtx == nil {
		ctx, cancel := context.WithCancel(context.Background())
		h.lifecycleCtx = ctx
		h.lifecycleCancel = cancel
		if h.closed {
			cancel()
		} else if h.cdpStopCh != nil {
			stopCh := h.cdpStopCh
			go func() {
				select {
				case <-stopCh:
					cancel()
				case <-ctx.Done():
				}
			}()
		}
	}
	return h.lifecycleCtx
}

// UserDataDir returns the temporary profile directory created for this sandbox.
func (h *Host) UserDataDir() string {
	return h.userDataDir
}

func waitForDevToolsURL(ctx context.Context, stderr io.Reader, userDataDir string, done chan struct{}) (string, error) {
	found := make(chan string, 1)
	go func() {
		if done != nil {
			defer close(done)
		}
		sc := bufio.NewScanner(stderr)
		for sc.Scan() {
			if ws, ok := ParseDevToolsWSURL(sc.Text()); ok {
				select {
				case found <- ws:
				default:
				}
			}
		}
	}()

	portFile := filepath.Join(userDataDir, "DevToolsActivePort")
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()

	timeoutCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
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
		case <-timeoutCtx.Done():
			return "", timeoutCtx.Err()
		}
	}
}

type cdpPageTarget struct {
	ID                   string `json:"id"`
	Type                 string `json:"type"`
	Title                string `json:"title"`
	URL                  string `json:"url"`
	WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
}

func pageTargetIDFromWS(wsURL string) string {
	const marker = "/devtools/page/"
	idx := strings.LastIndex(wsURL, marker)
	if idx < 0 {
		return ""
	}
	id := wsURL[idx+len(marker):]
	if q := strings.IndexAny(id, "?#/"); q >= 0 {
		id = id[:q]
	}
	return id
}

func (h *Host) listPageTargets(ctx context.Context, browserWS string) ([]cdpPageTarget, error) {
	baseHTTP, err := BrowserWSBaseHTTP(browserWS)
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseHTTP+"/json/list", nil)
	if err != nil {
		return nil, err
	}
	client := h.client
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	var targets []cdpPageTarget
	if err := json.NewDecoder(io.LimitReader(resp.Body, 256*1024)).Decode(&targets); err != nil {
		return nil, err
	}
	pages := make([]cdpPageTarget, 0, len(targets))
	for _, t := range targets {
		if t.Type == "page" && t.WebSocketDebuggerURL != "" {
			pages = append(pages, t)
		}
	}
	return pages, nil
}

func (h *Host) resolvePageTarget(ctx context.Context, browserWS string) (string, error) {
	pages, err := h.listPageTargets(ctx, browserWS)
	if err != nil {
		return "", err
	}
	if len(pages) == 0 {
		return "", errors.New("no page target found in Chrome /json/list")
	}
	return pages[0].WebSocketDebuggerURL, nil
}

func (h *Host) initCDPPageConn(ctx context.Context, conn *websocket.Conn, done chan struct{}, applyViewport bool) {
	_, _, _ = h.callCDPOnce(ctx, conn, done, "Page.enable", nil)
	h.cdpConnMu.RLock()
	hasBrowser := h.cdpBrowserWS != ""
	h.cdpConnMu.RUnlock()
	if hasBrowser {
		h.cdpDiscoveringTargets.Add(1)
		_, _, _ = h.callCDPOnce(ctx, conn, done, "Target.setDiscoverTargets", map[string]any{
			"discover": true,
		})
		h.cdpDiscoveringTargets.Add(-1)
	}
	if applyViewport && h.cfg.Width > 0 && h.cfg.Height > 0 {
		_, _, _ = h.callCDPOnce(ctx, conn, done, "Emulation.setDeviceMetricsOverride", map[string]any{
			"width":             h.cfg.Width,
			"height":            h.cfg.Height,
			"deviceScaleFactor": 1,
			"mobile":            false,
		})
	}
}

func (h *Host) evalVisibilityStateOn(
	ctx context.Context,
	conn *websocket.Conn,
	done chan struct{},
	sessionID string,
) (string, error) {
	res, _, err := h.callCDPSessionOnce(ctx, conn, done, sessionID, "Runtime.evaluate", map[string]any{
		"expression":    "document.visibilityState",
		"returnByValue": true,
	})
	if err != nil {
		return "", err
	}
	var out struct {
		Result struct {
			Value string `json:"value"`
		} `json:"result"`
	}
	if err := json.Unmarshal(res, &out); err != nil {
		return "", err
	}
	return out.Result.Value, nil
}

func (h *Host) probeTargetVisibility(
	ctx context.Context,
	conn *websocket.Conn,
	done chan struct{},
	targetID string,
) (string, bool) {
	if conn == nil || targetID == "" {
		return "", false
	}
	attRes, _, err := h.callCDPOnce(ctx, conn, done, "Target.attachToTarget", map[string]any{
		"targetId": targetID,
		"flatten":  true,
	})
	if err != nil {
		return "", false
	}
	var att struct {
		SessionID string `json:"sessionId"`
	}
	if json.Unmarshal(attRes, &att) != nil || att.SessionID == "" {
		return "", false
	}
	vis, evalErr := h.evalVisibilityStateOn(ctx, conn, done, att.SessionID)
	detachCtx, detachCancel := context.WithTimeout(h.lifecycleContext(), 250*time.Millisecond)
	_, _, _ = h.callCDPOnce(detachCtx, conn, done, "Target.detachFromTarget", map[string]any{
		"sessionId": att.SessionID,
	})
	detachCancel()
	if evalErr != nil {
		return "", false
	}
	return vis, true
}

func (h *Host) switchPageTargetLocked(ctx context.Context, newPageWS string, oldConn *websocket.Conn) error {
	dialCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	newConn, _, err := websocket.Dial(dialCtx, newPageWS, nil)
	if err != nil {
		return fmt.Errorf("cdp switch page target dial: %w", err)
	}
	newConn.SetReadLimit(cdpReadLimit)

	newDone := make(chan struct{})
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		_ = newConn.CloseNow()
		return errors.New("cdp host closed")
	}
	h.cdpConnMu.Lock()
	h.cdpPageWS = newPageWS
	h.cdpConn = newConn
	h.cdpDone = newDone
	h.cdpConnMu.Unlock()
	h.lastAXDigest = ""
	h.lastTitle = ""
	h.lastDialogText = ""
	h.lastLayer = ""
	h.mu.Unlock()

	if oldConn != nil {
		_ = oldConn.CloseNow()
	}
	go h.cdpReadLoopFor(newConn, newDone)

	h.initCDPPageConn(dialCtx, newConn, newDone, true)
	return nil
}

// syncActivePageTarget checks whether the bound page target became hidden (or was
// destroyed when forceSwitch is true) and switches the CDP host to the active
// foreground page target (e.g. after clicking a target=_blank link).
func (h *Host) syncActivePageTarget(ctx context.Context, preferTargetID string, forceSwitch bool) error {
	h.cdpReconnectMu.Lock()
	defer h.cdpReconnectMu.Unlock()

	h.mu.Lock()
	closed := h.closed
	h.mu.Unlock()
	if closed {
		return errors.New("cdp host closed")
	}

	h.cdpConnMu.RLock()
	curConn := h.cdpConn
	curDone := h.cdpDone
	curPageWS := h.cdpPageWS
	browserWS := h.cdpBrowserWS
	h.cdpConnMu.RUnlock()
	if browserWS == "" {
		return nil
	}

	switchCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	if !forceSwitch && curConn != nil {
		if vis, err := h.evalVisibilityStateOn(switchCtx, curConn, curDone, ""); err == nil && vis == "visible" {
			return nil
		}
	}

	pages, err := h.listPageTargets(switchCtx, browserWS)
	if err != nil || len(pages) == 0 {
		return err
	}

	curID := pageTargetIDFromWS(curPageWS)
	isCurrent := func(p cdpPageTarget) bool {
		if curPageWS != "" && p.WebSocketDebuggerURL == curPageWS {
			return true
		}
		return curID != "" && p.ID == curID
	}

	ordered := make([]cdpPageTarget, 0, len(pages))
	if preferTargetID != "" {
		for _, p := range pages {
			if p.ID == preferTargetID && !isCurrent(p) {
				ordered = append(ordered, p)
			}
		}
	}
	for _, p := range pages {
		if isCurrent(p) || (preferTargetID != "" && p.ID == preferTargetID) {
			continue
		}
		ordered = append(ordered, p)
	}
	if len(ordered) == 0 {
		return nil
	}

	var chosen cdpPageTarget
	if !forceSwitch && curConn != nil {
		for _, p := range ordered {
			probeCtx, probeCancel := context.WithTimeout(switchCtx, 500*time.Millisecond)
			vis, ok := h.probeTargetVisibility(probeCtx, curConn, curDone, p.ID)
			probeCancel()
			if ok && vis == "visible" {
				chosen = p
				break
			}
		}
	}
	if chosen.WebSocketDebuggerURL == "" {
		// Never bounce between tabs when all tabs are hidden (e.g. minimized window).
		if !forceSwitch && curConn != nil {
			return nil
		}
		chosen = ordered[0]
	}
	if chosen.WebSocketDebuggerURL == "" || chosen.WebSocketDebuggerURL == curPageWS {
		return nil
	}
	return h.switchPageTargetLocked(switchCtx, chosen.WebSocketDebuggerURL, curConn)
}

func (h *Host) maybeFollowOpenedTab(conn *websocket.Conn, done chan struct{}, targetID string) {
	ctx, cancel := context.WithTimeout(h.lifecycleContext(), 15*time.Second)
	defer cancel()

	initialDelays := []time.Duration{0, 40 * time.Millisecond, 100 * time.Millisecond}
	for attempt := 0; ; attempt++ {
		d := 250 * time.Millisecond
		if attempt < len(initialDelays) {
			d = initialDelays[attempt]
		}
		if d > 0 {
			select {
			case <-ctx.Done():
				return
			case <-done:
				return
			case <-time.After(d):
			}
		}
		curConn, _ := h.getCDPConn()
		if curConn != conn {
			return
		}
		vis, err := h.evalVisibilityStateOn(ctx, conn, done, "")
		if err != nil {
			return
		}
		if vis == "hidden" {
			_ = h.syncActivePageTarget(ctx, targetID, false)
			curConn, _ = h.getCDPConn()
			if curConn != conn {
				return
			}
			// Retry while the old tab stays hidden so slow-loading target=_blank tabs
			// whose initial 500ms visibility probes time out still get followed.
			continue
		}
		if attempt+1 >= len(initialDelays) {
			return
		}
	}
}

func (h *Host) getCDPConn() (*websocket.Conn, chan struct{}) {
	h.cdpConnMu.RLock()
	conn := h.cdpConn
	done := h.cdpDone
	h.cdpConnMu.RUnlock()
	return conn, done
}

func (h *Host) canReconnectCDP() bool {
	h.mu.Lock()
	closed := h.closed
	h.mu.Unlock()
	if closed {
		return false
	}
	h.cdpConnMu.RLock()
	ok := h.cdpPageWS != "" || h.cdpBrowserWS != ""
	h.cdpConnMu.RUnlock()
	return ok
}

func isCDPBrokenConnErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.ECONNRESET) || errors.Is(err, io.EOF) ||
		errors.Is(err, net.ErrClosed) {
		return true
	}
	low := strings.ToLower(err.Error())
	return strings.Contains(low, "broken pipe") ||
		strings.Contains(low, "connection reset") ||
		strings.Contains(low, "use of closed network connection") ||
		strings.Contains(low, "cdp connection closed") ||
		strings.Contains(low, "eof")
}

func (h *Host) cdpKeepaliveLoop() {
	interval := h.cdpPingInterval
	if interval <= 0 {
		interval = defaultCDPPingInterval
	}
	stopCh := h.cdpStopCh
	if stopCh == nil {
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-stopCh:
			return
		case <-ticker.C:
			conn, _ := h.getCDPConn()
			if conn == nil {
				continue
			}
			pingCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			err := conn.Ping(pingCtx)
			cancel()
			if err != nil && h.canReconnectCDP() {
				reconnCtx, rcancel := context.WithTimeout(context.Background(), 5*time.Second)
				_ = h.reconnectCDP(reconnCtx, conn)
				rcancel()
			}
		}
	}
}

func (h *Host) reconnectCDP(ctx context.Context, failedConn *websocket.Conn) error {
	h.cdpReconnectMu.Lock()
	defer h.cdpReconnectMu.Unlock()

	h.mu.Lock()
	closed := h.closed
	h.mu.Unlock()
	if closed {
		return errors.New("cdp host closed")
	}

	h.cdpConnMu.RLock()
	curConn := h.cdpConn
	pageWS := h.cdpPageWS
	browserWS := h.cdpBrowserWS
	h.cdpConnMu.RUnlock()

	if curConn != nil && curConn != failedConn {
		// Another goroutine already reconnected cleanly.
		return nil
	}

	dialCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	var (
		newConn *websocket.Conn
		err     error
	)
	if pageWS != "" {
		newConn, _, err = websocket.Dial(dialCtx, pageWS, nil)
	}
	if (newConn == nil || err != nil) && browserWS != "" {
		if freshPageWS, rerr := h.resolvePageTarget(dialCtx, browserWS); rerr == nil && freshPageWS != "" {
			pageWS = freshPageWS
			newConn, _, err = websocket.Dial(dialCtx, pageWS, nil)
		}
	}
	if err != nil || newConn == nil {
		if err == nil {
			err = errors.New("no CDP websocket URL available for reconnect")
		}
		return fmt.Errorf("cdp reconnect failed: %w", err)
	}
	newConn.SetReadLimit(cdpReadLimit)

	newDone := make(chan struct{})
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		_ = newConn.CloseNow()
		return errors.New("cdp host closed")
	}
	h.cdpConnMu.Lock()
	h.cdpPageWS = pageWS
	h.cdpConn = newConn
	h.cdpDone = newDone
	h.cdpConnMu.Unlock()
	h.mu.Unlock()

	if failedConn != nil {
		_ = failedConn.CloseNow()
	}
	go h.cdpReadLoopFor(newConn, newDone)

	// Re-enable Page (+ target discovery when browserWS is set) best-effort on the fresh socket.
	// Never enable Runtime: buffered >16 MiB console entries would replay and kill the socket.
	h.initCDPPageConn(dialCtx, newConn, newDone, browserWS != "")
	return nil
}

func (h *Host) handleCDPEvent(conn *websocket.Conn, done chan struct{}, method string, params json.RawMessage) {
	switch method {
	case "Page.javascriptDialogOpening":
		var ev struct {
			URL     string `json:"url"`
			Message string `json:"message"`
			Type    string `json:"type"`
		}
		_ = json.Unmarshal(params, &ev)
		// Dismiss alert/confirm/prompt safely; allow beforeunload so navigation never wedges.
		accept := strings.EqualFold(ev.Type, "beforeunload")
		h.mu.Lock()
		h.lastJSDialog = JSDialogEvent{
			Type:     ev.Type,
			Message:  ev.Message,
			URL:      ev.URL,
			Accepted: accept,
			At:       time.Now(),
		}
		closed := h.closed
		h.mu.Unlock()
		if closed {
			return
		}
		msg := ev.Message
		if len(msg) > 120 {
			msg = msg[:120]
		}
		log.Printf("cdp host: auto-handling JS %s dialog (accept=%v): %q", ev.Type, accept, msg)
		go func() {
			ctx, cancel := context.WithTimeout(h.lifecycleContext(), 5*time.Second)
			defer cancel()
			if _, _, err := h.callCDPOnce(ctx, conn, done, "Page.handleJavaScriptDialog", map[string]any{
				"accept": accept,
			}); err != nil && ctx.Err() == nil && !isCDPBrokenConnErr(err) {
				log.Printf("cdp host: Page.handleJavaScriptDialog (%s) failed: %v", ev.Type, err)
			}
		}()

	case "Target.targetCreated":
		if h.cdpDiscoveringTargets.Load() > 0 {
			return
		}
		var ev struct {
			TargetInfo struct {
				TargetID string `json:"targetId"`
				Type     string `json:"type"`
				OpenerID string `json:"openerId"`
			} `json:"targetInfo"`
		}
		if json.Unmarshal(params, &ev) != nil || ev.TargetInfo.Type != "page" || ev.TargetInfo.TargetID == "" {
			return
		}
		h.cdpConnMu.RLock()
		curPageWS := h.cdpPageWS
		hasBrowser := h.cdpBrowserWS != ""
		h.cdpConnMu.RUnlock()
		if !hasBrowser || ev.TargetInfo.TargetID == pageTargetIDFromWS(curPageWS) {
			return
		}
		go h.maybeFollowOpenedTab(conn, done, ev.TargetInfo.TargetID)

	case "Target.targetDestroyed":
		var ev struct {
			TargetID string `json:"targetId"`
		}
		if json.Unmarshal(params, &ev) != nil || ev.TargetID == "" {
			return
		}
		h.cdpConnMu.RLock()
		curPageWS := h.cdpPageWS
		hasBrowser := h.cdpBrowserWS != ""
		h.cdpConnMu.RUnlock()
		if !hasBrowser || ev.TargetID != pageTargetIDFromWS(curPageWS) {
			return
		}
		go func() {
			ctx, cancel := context.WithTimeout(h.lifecycleContext(), 5*time.Second)
			defer cancel()
			_ = h.syncActivePageTarget(ctx, "", true)
		}()
	}
}

func (h *Host) cdpReadLoop() {
	conn, done := h.getCDPConn()
	h.cdpReadLoopFor(conn, done)
}

func (h *Host) cdpReadLoopFor(conn *websocket.Conn, done chan struct{}) {
	if done != nil {
		defer close(done)
	}
	if conn == nil {
		return
	}
	for {
		_, data, err := conn.Read(context.Background())
		if err != nil {
			h.cdpPending.Range(func(k, v any) bool {
				entry := v.(cdpPendingEntry)
				if entry.conn != conn {
					return true
				}
				select {
				case entry.ch <- cdpResponse{Error: &struct {
					Code    int    `json:"code"`
					Message string `json:"message"`
				}{Code: -1, Message: err.Error()}}:
				default:
				}
				h.cdpPending.Delete(k)
				return true
			})
			return
		}
		var resp cdpResponse
		if err := json.Unmarshal(data, &resp); err != nil {
			continue
		}
		if resp.ID == 0 {
			if resp.Method != "" {
				h.handleCDPEvent(conn, done, resp.Method, resp.Params)
			}
			continue
		}
		if v, ok := h.cdpPending.LoadAndDelete(resp.ID); ok {
			entry := v.(cdpPendingEntry)
			select {
			case entry.ch <- resp:
			default:
			}
		}
	}
}

type cdpPendingEntry struct {
	conn *websocket.Conn
	ch   chan cdpResponse
}

func (h *Host) callCDP(ctx context.Context, method string, params map[string]any) (json.RawMessage, error) {
	return h.callCDPSession(ctx, "", method, params)
}

func (h *Host) callCDPSession(
	ctx context.Context,
	sessionID, method string,
	params map[string]any,
) (json.RawMessage, error) {
	conn, done := h.getCDPConn()
	if conn == nil {
		if sessionID != "" || !h.canReconnectCDP() {
			return nil, fmt.Errorf("cdp connection not initialized during %s", method)
		}
		if rerr := h.reconnectCDP(ctx, nil); rerr != nil {
			return nil, fmt.Errorf("cdp connection not initialized during %s: %w", method, rerr)
		}
		conn, done = h.getCDPConn()
	}

	res, triedConn, err := h.callCDPSessionOnce(ctx, conn, done, sessionID, method, params)
	// Never retry Input.* or attached target session calls after a broken socket.
	if err != nil && ctx.Err() == nil && sessionID == "" && isCDPBrokenConnErr(err) && h.canReconnectCDP() &&
		!strings.HasPrefix(method, "Input.") {
		if rerr := h.reconnectCDP(ctx, triedConn); rerr == nil {
			freshConn, freshDone := h.getCDPConn()
			if freshConn != nil {
				res, _, err = h.callCDPSessionOnce(ctx, freshConn, freshDone, "", method, params)
			}
		}
	}
	return res, err
}

func (h *Host) callCDPOnce(
	ctx context.Context,
	conn *websocket.Conn,
	done chan struct{},
	method string,
	params map[string]any,
) (json.RawMessage, *websocket.Conn, error) {
	return h.callCDPSessionOnce(ctx, conn, done, "", method, params)
}

func (h *Host) callCDPSessionOnce(
	ctx context.Context,
	conn *websocket.Conn,
	done chan struct{},
	sessionID, method string,
	params map[string]any,
) (json.RawMessage, *websocket.Conn, error) {
	if conn == nil {
		return nil, nil, fmt.Errorf("cdp connection not initialized during %s", method)
	}
	id := h.cdpNextID.Add(1)
	ch := make(chan cdpResponse, 1)
	h.cdpPending.Store(id, cdpPendingEntry{conn: conn, ch: ch})
	defer h.cdpPending.Delete(id)

	reqPayload := map[string]any{
		"id":     id,
		"method": method,
	}
	if sessionID != "" {
		reqPayload["sessionId"] = sessionID
	}
	if params != nil {
		reqPayload["params"] = params
	}
	raw, err := json.Marshal(reqPayload)
	if err != nil {
		return nil, conn, err
	}

	if err := ctx.Err(); err != nil {
		return nil, conn, err
	}
	lifecycleCtx := h.lifecycleContext()
	h.cdpWriteMu.Lock()
	writeCtx, writeCancel := context.WithTimeout(lifecycleCtx, wsWriteTimeout)
	writeErr := conn.Write(writeCtx, websocket.MessageText, raw)
	writeCancel()
	h.cdpWriteMu.Unlock()
	if writeErr != nil {
		return nil, conn, fmt.Errorf("cdp write %s: %w", method, writeErr)
	}

	select {
	case resp := <-ch:
		if resp.Error != nil {
			return nil, conn, fmt.Errorf("cdp %s error (%d): %s", method, resp.Error.Code, resp.Error.Message)
		}
		return resp.Result, conn, nil
	case <-done:
		return nil, conn, fmt.Errorf("cdp connection closed during %s", method)
	case <-ctx.Done():
		return nil, conn, ctx.Err()
	}
}

// Navigate loads targetURL in the isolated Chrome page and waits briefly for
// document.readyState to reach "complete" or "interactive" (plus a paint settle).
func (h *Host) Navigate(ctx context.Context, targetURL string) error {
	if _, err := h.callCDP(ctx, "Page.navigate", map[string]any{"url": targetURL}); err != nil {
		return err
	}
	// Cap wait below the 5s action deadline so a single slow subresource never
	// fails open_url on an already-rendered page.
	const maxNavWait = 3500 * time.Millisecond
	waitBudget := maxNavWait
	if dl, ok := ctx.Deadline(); ok {
		rem := time.Until(dl)
		if rem <= 0 {
			return ctx.Err()
		}
		if rem > 500*time.Millisecond {
			if capped := rem - 500*time.Millisecond; capped < waitBudget {
				waitBudget = capped
			}
		} else if rem < waitBudget {
			waitBudget = rem
		}
	}
	deadline := time.Now().Add(waitBudget)
	waitCtx, waitCancel := context.WithDeadline(ctx, deadline)
	defer waitCancel()
	for time.Now().Before(deadline) {
		val, err := h.Eval(waitCtx, "document.readyState")
		if err == nil {
			if s, ok := val.(string); ok {
				if s == "complete" {
					return nil
				}
				if s == "interactive" {
					h.waitForAnimationFrame(waitCtx)
					select {
					case <-ctx.Done():
						return ctx.Err()
					case <-time.After(50 * time.Millisecond):
					}
					return nil
				}
			}
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-waitCtx.Done():
			return nil
		case <-time.After(80 * time.Millisecond):
		}
	}
	return nil
}

// Eval evaluates a JavaScript expression in the page and returns its JSON value.
func (h *Host) Eval(ctx context.Context, expr string) (any, error) {
	return h.evalRaw(ctx, "", 0, expr)
}

func (h *Host) evalRaw(ctx context.Context, sessionID string, contextID int64, expr string) (any, error) {
	params := map[string]any{
		"expression":    expr,
		"returnByValue": true,
		"awaitPromise":  true,
	}
	if contextID > 0 {
		params["contextId"] = contextID
	}
	res, err := h.callCDPSession(ctx, sessionID, "Runtime.evaluate", params)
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
		return nil, fmt.Errorf("js exception: %s", out.ExceptionDetails.Text)
	}
	return out.Result.Value, nil
}

// callCDPScreenshot serializes Page.captureScreenshot calls on a Host.
// Chromium temporarily shifts visual viewport metrics during clipped captures;
// overlapping calls (including after caller cancellation) corrupt Chrome's
// restore state and permanently shift subsequent viewport screenshots.
func (h *Host) callCDPScreenshot(ctx context.Context, params map[string]any) (json.RawMessage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	h.cdpScreenshotMu.Lock()
	if err := ctx.Err(); err != nil {
		h.cdpScreenshotMu.Unlock()
		return nil, err
	}

	timeout := 5 * time.Second
	if dl, ok := ctx.Deadline(); ok {
		if rem := time.Until(dl); rem > 0 && rem < timeout {
			timeout = rem
		}
	}

	type shotRes struct {
		res json.RawMessage
		err error
	}
	resCh := make(chan shotRes, 1)
	go func() {
		defer h.cdpScreenshotMu.Unlock()
		callCtx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		if stopCh := h.cdpStopCh; stopCh != nil {
			go func() {
				select {
				case <-stopCh:
					cancel()
				case <-callCtx.Done():
				}
			}()
		}
		res, err := h.callCDP(callCtx, "Page.captureScreenshot", params)
		resCh <- shotRes{res: res, err: err}
	}()

	select {
	case r := <-resCh:
		return r.res, r.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// CaptureJPEG takes a JPEG screenshot of the current Chrome viewport.
func (h *Host) CaptureJPEG(ctx context.Context, quality int) ([]byte, error) {
	if quality <= 0 {
		quality = defaultJPEGQuality
	}
	res, err := h.callCDPScreenshot(ctx, map[string]any{
		"format":      "jpeg",
		"quality":     quality,
		"fromSurface": true,
	})
	if err != nil {
		return nil, err
	}
	var out struct {
		Data string `json:"data"`
	}
	if err := json.Unmarshal(res, &out); err != nil {
		return nil, err
	}
	raw, err := base64.StdEncoding.DecodeString(out.Data)
	if err != nil {
		return nil, err
	}
	norm, _, err := h.normalizeWireJPEG(raw)
	if err != nil {
		return nil, err
	}
	return norm, nil
}

// normalizeWireJPEG ensures a captured JPEG fits within protocol.MaxJPEGFrameBytes.
func (h *Host) normalizeWireJPEG(raw []byte) ([]byte, *vision.DecodedFrame, error) {
	if len(raw) <= protocol.MaxJPEGFrameBytes {
		return raw, nil, nil
	}
	maxW := h.cfg.Width
	if maxW <= 0 {
		maxW = defaultWidth
	}
	var (
		out     []byte
		decoded *vision.DecodedFrame
		err     error
	)
	for attempt := 0; attempt < 4; attempt++ {
		out, _, _, _, _, decoded, err = hostcore.NormalizeFrame(raw, maxW, protocol.MaxJPEGFrameBytes)
		if err != nil {
			return nil, nil, err
		}
		if len(out) <= protocol.MaxJPEGFrameBytes {
			return out, decoded, nil
		}
		nextW := (maxW * 3) / 4
		if nextW < 320 || nextW == maxW {
			break
		}
		maxW = nextW
	}
	return out, decoded, nil
}

func cropClipRect(normX, normY, width, height, cropSize int) map[string]any {
	if cropSize <= 0 {
		cropSize = 128
	}
	if width <= 0 {
		width = defaultWidth
	}
	if height <= 0 {
		height = defaultHeight
	}
	if normX < 0 {
		normX = 0
	} else if normX > protocol.CoordMax {
		normX = protocol.CoordMax
	}
	if normY < 0 {
		normY = 0
	} else if normY > protocol.CoordMax {
		normY = protocol.CoordMax
	}
	cw := min(cropSize, width)
	ch := min(cropSize, height)
	cx := int(math.Round(float64(normX) / float64(protocol.CoordMax) * float64(width)))
	cy := int(math.Round(float64(normY) / float64(protocol.CoordMax) * float64(height)))
	left := cx - cw/2
	if left < 0 {
		left = 0
	} else if left > width-cw {
		left = width - cw
	}
	top := cy - ch/2
	if top < 0 {
		top = 0
	} else if top > height-ch {
		top = height - ch
	}
	return map[string]any{
		"x":      float64(left),
		"y":      float64(top),
		"width":  float64(cw),
		"height": float64(ch),
		"scale":  1,
	}
}

func (h *Host) sampleClipStats(ctx context.Context, normX, normY, sizePx int) (hostcore.RegionStats, error) {
	res, err := h.callCDPScreenshot(ctx, map[string]any{
		"format":                "jpeg",
		"quality":               65,
		"fromSurface":           true,
		"captureBeyondViewport": false,
		"clip":                  cropClipRect(normX, normY, h.cfg.Width, h.cfg.Height, sizePx),
	})
	if err != nil {
		return hostcore.RegionStats{}, err
	}
	var out struct {
		Data string `json:"data"`
	}
	if err := json.Unmarshal(res, &out); err != nil {
		return hostcore.RegionStats{}, err
	}
	raw, err := base64.StdEncoding.DecodeString(out.Data)
	if err != nil {
		return hostcore.RegionStats{}, err
	}
	return hostcore.ComputeEncodedStats(raw)
}

// mcuAlignedCropClip snaps a target crop origin down to 16-pixel JPEG 4:2:0
// MCU boundaries so CDP's clipped JPEG shares the same DCT/chroma grid as the
// full-frame screenshot, returning the CDP clip and the exact inner sub-rect.
func mcuAlignedCropClip(normX, normY, width, height, cropSize int) (map[string]any, image.Rectangle) {
	raw := cropClipRect(normX, normY, width, height, cropSize)
	left := int(raw["x"].(float64))
	top := int(raw["y"].(float64))
	cw := int(raw["width"].(float64))
	ch := int(raw["height"].(float64))
	clipLeft := left &^ 15
	clipTop := top &^ 15
	dx := left - clipLeft
	dy := top - clipTop
	clip := map[string]any{
		"x":      float64(clipLeft),
		"y":      float64(clipTop),
		"width":  float64(dx + cw),
		"height": float64(dy + ch),
		"scale":  1,
	}
	return clip, image.Rect(dx, dy, dx+cw, dy+ch)
}

// CaptureCropDHash captures a 128x128 clipped JPEG screenshot around normalized
// (normX, normY) via CDP and computes its 64-bit perceptual crop dHash.
func (h *Host) CaptureCropDHash(ctx context.Context, normX, normY int) (string, error) {
	clip, subRect := mcuAlignedCropClip(normX, normY, h.cfg.Width, h.cfg.Height, 128)
	res, err := h.callCDPScreenshot(ctx, map[string]any{
		"format":                "jpeg",
		"quality":               defaultJPEGQuality,
		"fromSurface":           true,
		"captureBeyondViewport": false,
		"clip":                  clip,
	})
	if err != nil {
		return "", err
	}
	var out struct {
		Data string `json:"data"`
	}
	if err := json.Unmarshal(res, &out); err != nil {
		return "", err
	}
	cropJPEG, err := base64.StdEncoding.DecodeString(out.Data)
	if err != nil {
		return "", err
	}
	img, err := vision.NewDecodedFrame(cropJPEG).Image()
	if err != nil {
		return "", err
	}
	type subImager interface {
		SubImage(r image.Rectangle) image.Image
	}
	if si, ok := img.(subImager); ok && subRect.In(img.Bounds()) {
		return vision.CropDHashFromImage(si.SubImage(subRect), 500, 500, 128)
	}
	return vision.CropDHashFromImage(img, 500, 500, 128)
}

func (h *Host) waitForAnimationFrame(ctx context.Context) {
	rafCtx, cancel := context.WithTimeout(ctx, 60*time.Millisecond)
	defer cancel()
	val, err := h.evalRaw(
		rafCtx,
		"",
		0,
		"document.visibilityState === 'hidden' ? 'hidden' : new Promise(r => requestAnimationFrame(() => r('visible')))",
	)
	if err == nil {
		if s, ok := val.(string); ok && s == "hidden" {
			h.cdpConnMu.RLock()
			hasBrowser := h.cdpBrowserWS != ""
			h.cdpConnMu.RUnlock()
			if hasBrowser {
				_ = h.syncActivePageTarget(ctx, "", false)
				raf2Ctx, cancel2 := context.WithTimeout(ctx, 60*time.Millisecond)
				_, _ = h.callCDP(raf2Ctx, "Runtime.evaluate", map[string]any{
					"expression":    "new Promise(r => requestAnimationFrame(() => r(true)))",
					"returnByValue": true,
					"awaitPromise":  true,
				})
				cancel2()
			}
		}
	}
}

// CapturePNG captures a lossless PNG screenshot of the current viewport and
// writes it to path for visual UX verification.
func (h *Host) CapturePNG(ctx context.Context, path string) error {
	res, err := h.callCDPScreenshot(ctx, map[string]any{
		"format":      "png",
		"fromSurface": true,
	})
	if err != nil {
		return err
	}
	var out struct {
		Data string `json:"data"`
	}
	if err := json.Unmarshal(res, &out); err != nil {
		return err
	}
	pngBytes, err := base64.StdEncoding.DecodeString(out.Data)
	if err != nil {
		return err
	}
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
	}
	return os.WriteFile(path, pngBytes, 0o600)
}

type domElementResult struct {
	DOMElementInfo
	FrameURL    string  `json:"frame_url,omitempty"`
	FrameName   string  `json:"frame_name,omitempty"`
	FrameLocalX float64 `json:"frame_local_x,omitempty"`
	FrameLocalY float64 `json:"frame_local_y,omitempty"`
	HasFocus    bool    `json:"has_focus,omitempty"`
}

func inspectElementAtExpr(px, py float64) string {
	return fmt.Sprintf(`(() => {
		let x = %f, y = %f;
		let el = document.elementFromPoint(x, y);
		let crossOriginFrame = false;
		let frameURL = "";
		let frameName = "";
		let frameLocalX = 0;
		let frameLocalY = 0;
		for (let depth = 0; el && depth < 32; depth++) {
			while (el && el.shadowRoot && typeof el.shadowRoot.elementFromPoint === "function") {
				const inner = el.shadowRoot.elementFromPoint(x, y);
				if (!inner || inner === el) break;
				el = inner;
			}
			const tag = (el && el.tagName ? el.tagName : "").toUpperCase();
			if (tag !== "IFRAME" && tag !== "FRAME") break;
			const rect = el.getBoundingClientRect();
			const localX = x - rect.left;
			const localY = y - rect.top;
			try {
				const doc = el.contentDocument;
				if (!doc) {
					crossOriginFrame = true;
					frameURL = el.src || "";
					frameName = el.name || "";
					frameLocalX = localX;
					frameLocalY = localY;
					break;
				}
				x = localX;
				y = localY;
				const inner = doc.elementFromPoint(x, y);
				if (!inner || inner === el) break;
				el = inner;
			} catch (_) {
				crossOriginFrame = true;
				frameURL = el.src || "";
				frameName = el.name || "";
				frameLocalX = localX;
				frameLocalY = localY;
				break;
			}
		}
		if (!el) return null;
		const isPassword = (el.tagName || "").toUpperCase() === "INPUT" && (el.type || "").toLowerCase() === "password";
		return {
			tag: el.tagName || "",
			input_type: el.type || "",
			role: el.getAttribute ? (el.getAttribute("role") || "") : "",
			aria_label: el.getAttribute ? (el.getAttribute("aria-label") || "") : "",
			text: (isPassword ? "" : (el.innerText || el.value || "")).trim().slice(0, 80),
			placeholder: el.getAttribute ? (el.getAttribute("placeholder") || "") : "",
			title: el.getAttribute ? (el.getAttribute("title") || "") : "",
			id: el.id || "",
			is_content_editable: !!el.isContentEditable,
			cross_origin_frame: crossOriginFrame,
			frame_url: frameURL,
			frame_name: frameName,
			frame_local_x: frameLocalX,
			frame_local_y: frameLocalY
		};
	})()`, px, py)
}

const inspectFocusedElementExpr = `(() => {
	let el = document.activeElement;
	let crossOriginFrame = false;
	let frameURL = "";
	let frameName = "";
	for (let depth = 0; el && depth < 32; depth++) {
		while (el && el.shadowRoot && el.shadowRoot.activeElement) {
			const next = el.shadowRoot.activeElement;
			if (next === el) break;
			el = next;
		}
		const tag = (el && el.tagName ? el.tagName : "").toUpperCase();
		if (tag !== "IFRAME" && tag !== "FRAME") break;
		try {
			const doc = el.contentDocument;
			if (!doc) {
				crossOriginFrame = true;
				frameURL = el.src || "";
				frameName = el.name || "";
				break;
			}
			const inner = doc.activeElement;
			if (!inner || inner === el) break;
			el = inner;
		} catch (_) {
			crossOriginFrame = true;
			frameURL = el.src || "";
			frameName = el.name || "";
			break;
		}
	}
	if (!el) return null;
	const isPassword = (el.tagName || "").toUpperCase() === "INPUT" && (el.type || "").toLowerCase() === "password";
	const isButtonInput = (el.tagName || "").toUpperCase() === "INPUT" && ["submit", "button", "reset"].includes((el.type || "").toLowerCase());
	return {
		tag: el.tagName || "",
		input_type: el.type || "",
		role: el.getAttribute ? (el.getAttribute("role") || "") : "",
		aria_label: el.getAttribute ? (el.getAttribute("aria-label") || "") : "",
		text: (isPassword ? "" : (el.innerText || (isButtonInput ? el.value : "") || "")).trim().slice(0, 80),
		placeholder: el.getAttribute ? (el.getAttribute("placeholder") || "") : "",
		title: el.getAttribute ? (el.getAttribute("title") || "") : "",
		id: el.id || "",
		is_content_editable: !!el.isContentEditable,
		cross_origin_frame: crossOriginFrame,
		frame_url: frameURL,
		frame_name: frameName,
		has_focus: typeof document.hasFocus === "function" ? !!document.hasFocus() : false
	};
})()`

// InspectElementAt inspects the DOM element at normalized 0..1000 (normX, normY)
// and classifies its AX role, label, and secure_input status, piercing open
// Shadow DOM roots, same-origin iframes, and cross-origin iframes via CDP.
func (h *Host) InspectElementAt(ctx context.Context, normX, normY int) (AXInspection, error) {
	px, py := h.scaleCoord(normX, normY)
	res, ok, err := h.evalDOMElementResult(ctx, "", 0, inspectElementAtExpr(px, py))
	if err != nil {
		return AXInspection{}, err
	}
	if !ok {
		return AXInspection{Role: "AXGroup"}, nil
	}
	if res.CrossOriginFrame {
		if pierced, piercedOK := h.pierceCrossOriginFrame(ctx, res, true); piercedOK {
			return pierced, nil
		}
	}
	return ClassifyDOMElement(res.DOMElementInfo), nil
}

// InspectFocusedElement classifies document.activeElement for frame metadata,
// piercing open Shadow DOM roots, same-origin iframes, and cross-origin iframes
// via CDP, failing closed to SecureInput: true only if inspection fails.
func (h *Host) InspectFocusedElement(ctx context.Context) (AXInspection, error) {
	res, ok, err := h.evalDOMElementResult(ctx, "", 0, inspectFocusedElementExpr)
	if err != nil {
		return AXInspection{}, err
	}
	if !ok {
		return AXInspection{Role: "AXGroup"}, nil
	}
	if res.CrossOriginFrame {
		if pierced, piercedOK := h.pierceCrossOriginFrame(ctx, res, false); piercedOK {
			return pierced, nil
		}
	}
	return ClassifyDOMElement(res.DOMElementInfo), nil
}

func (h *Host) evalDOMElementResult(
	ctx context.Context,
	sessionID string,
	contextID int64,
	expr string,
) (domElementResult, bool, error) {
	val, err := h.evalRaw(ctx, sessionID, contextID, expr)
	if err != nil {
		return domElementResult{}, false, err
	}
	if val == nil {
		return domElementResult{}, false, nil
	}
	b, err := json.Marshal(val)
	if err != nil {
		return domElementResult{}, false, err
	}
	var res domElementResult
	if err := json.Unmarshal(b, &res); err != nil {
		return domElementResult{}, false, err
	}
	return res, true, nil
}

type cdpFrameInfo struct {
	ID       string `json:"id"`
	ParentID string `json:"parentId"`
	Name     string `json:"name"`
	URL      string `json:"url"`
}

type cdpFrameTreeNode struct {
	Frame       cdpFrameInfo       `json:"frame"`
	ChildFrames []cdpFrameTreeNode `json:"childFrames"`
}

func collectChildFrames(nodes []cdpFrameTreeNode, out *[]cdpFrameInfo) {
	for _, n := range nodes {
		if n.Frame.ID != "" {
			*out = append(*out, n.Frame)
		}
		if len(n.ChildFrames) > 0 {
			collectChildFrames(n.ChildFrames, out)
		}
	}
}

func normalizeFrameURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return strings.TrimRight(strings.TrimSpace(raw), "/")
	}
	u.Fragment = ""
	s := u.String()
	return strings.TrimRight(s, "/")
}

func frameURLOrigin(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	return strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host)
}

func frameMatchRank(candidateURL, candidateName, wantURL, wantName string) int {
	wantNorm := normalizeFrameURL(wantURL)
	candNorm := normalizeFrameURL(candidateURL)
	if wantNorm != "" && candNorm == wantNorm {
		if wantName != "" && candidateName == wantName {
			return 0
		}
		return 1
	}
	if wantName != "" && candidateName == wantName {
		return 2
	}
	wantOrigin := frameURLOrigin(wantURL)
	if wantOrigin != "" && frameURLOrigin(candidateURL) == wantOrigin {
		return 3
	}
	return 4
}

func isFocusedLeafResult(r domElementResult) bool {
	tag := strings.ToUpper(strings.TrimSpace(r.Tag))
	return tag != "" && tag != "BODY" && tag != "HTML"
}

func focusedResultScore(r domElementResult, matchRank int) int {
	score := 0
	if r.HasFocus {
		score += 100
	}
	if isFocusedLeafResult(r) {
		score += 50
	}
	score += (4 - matchRank) * 10
	return score
}

func (h *Host) pierceCrossOriginFrame(ctx context.Context, topRes domElementResult, atPoint bool) (AXInspection, bool) {
	expr := inspectFocusedElementExpr
	if atPoint {
		expr = inspectElementAtExpr(topRes.FrameLocalX, topRes.FrameLocalY)
	}

	// 1. Try Page.getFrameTree + Page.createIsolatedWorld on matching child frames.
	if res, err := h.callCDP(ctx, "Page.getFrameTree", nil); err == nil {
		var treeResp struct {
			FrameTree cdpFrameTreeNode `json:"frameTree"`
		}
		if json.Unmarshal(res, &treeResp) == nil {
			var children []cdpFrameInfo
			collectChildFrames(treeResp.FrameTree.ChildFrames, &children)
			if len(children) > 0 {
				var (
					bestRes   domElementResult
					bestScore = -1
				)
				for rank := 0; rank <= 4; rank++ {
					for _, f := range children {
						if frameMatchRank(f.URL, f.Name, topRes.FrameURL, topRes.FrameName) != rank {
							continue
						}
						iwRes, iwErr := h.callCDP(ctx, "Page.createIsolatedWorld", map[string]any{
							"frameId":   f.ID,
							"worldName": "computer_use_inspect",
						})
						if iwErr != nil {
							continue
						}
						var iw struct {
							ExecutionContextID int64 `json:"executionContextId"`
						}
						if json.Unmarshal(iwRes, &iw) != nil || iw.ExecutionContextID <= 0 {
							continue
						}
						childRes, ok, evalErr := h.evalDOMElementResult(ctx, "", iw.ExecutionContextID, expr)
						if evalErr != nil || !ok || childRes.CrossOriginFrame {
							continue
						}
						if atPoint {
							if rank == 4 {
								continue
							}
							return ClassifyDOMElement(childRes.DOMElementInfo), true
						}
						if childRes.HasFocus && isFocusedLeafResult(childRes) {
							return ClassifyDOMElement(childRes.DOMElementInfo), true
						}
						if rank > 2 && !childRes.HasFocus {
							continue
						}
						sc := focusedResultScore(childRes, rank)
						if sc > bestScore {
							bestScore = sc
							bestRes = childRes
						}
					}
					if bestScore >= 0 && rank <= 2 {
						return ClassifyDOMElement(bestRes.DOMElementInfo), true
					}
				}
				if bestScore >= 0 {
					return ClassifyDOMElement(bestRes.DOMElementInfo), true
				}
			}
		}
	}

	// 2. Fallback for out-of-process iframes (OOPIFs): Target.getTargets + Target.attachToTarget(flatten:true).
	if pierced, ok := h.pierceOOPIFTarget(ctx, topRes, atPoint, expr); ok {
		return pierced, true
	}

	return AXInspection{}, false
}

func (h *Host) pierceOOPIFTarget(
	ctx context.Context,
	topRes domElementResult,
	atPoint bool,
	expr string,
) (AXInspection, bool) {
	tRes, err := h.callCDP(ctx, "Target.getTargets", nil)
	if err != nil {
		return AXInspection{}, false
	}
	var targetsResp struct {
		TargetInfos []struct {
			TargetID string `json:"targetId"`
			Type     string `json:"type"`
			Title    string `json:"title"`
			URL      string `json:"url"`
		} `json:"targetInfos"`
	}
	if json.Unmarshal(tRes, &targetsResp) != nil {
		return AXInspection{}, false
	}
	var (
		bestRes   domElementResult
		bestScore = -1
	)
	for rank := 0; rank <= 4; rank++ {
		for _, ti := range targetsResp.TargetInfos {
			if ti.Type != "iframe" || ti.TargetID == "" {
				continue
			}
			if frameMatchRank(ti.URL, "", topRes.FrameURL, topRes.FrameName) != rank {
				continue
			}
			attRes, attErr := h.callCDP(ctx, "Target.attachToTarget", map[string]any{
				"targetId": ti.TargetID,
				"flatten":  true,
			})
			if attErr != nil {
				continue
			}
			var att struct {
				SessionID string `json:"sessionId"`
			}
			if json.Unmarshal(attRes, &att) != nil || att.SessionID == "" {
				continue
			}
			childRes, ok, evalErr := h.evalDOMElementResult(ctx, att.SessionID, 0, expr)
			detachCtx, detachCancel := context.WithTimeout(context.Background(), time.Second)
			_, _ = h.callCDP(detachCtx, "Target.detachFromTarget", map[string]any{
				"sessionId": att.SessionID,
			})
			detachCancel()
			if evalErr != nil || !ok || childRes.CrossOriginFrame {
				continue
			}
			if atPoint {
				if rank == 4 {
					continue
				}
				return ClassifyDOMElement(childRes.DOMElementInfo), true
			}
			if childRes.HasFocus && isFocusedLeafResult(childRes) {
				return ClassifyDOMElement(childRes.DOMElementInfo), true
			}
			if rank > 2 && !childRes.HasFocus {
				continue
			}
			sc := focusedResultScore(childRes, rank)
			if sc > bestScore {
				bestScore = sc
				bestRes = childRes
			}
		}
		if bestScore >= 0 && rank <= 2 {
			return ClassifyDOMElement(bestRes.DOMElementInfo), true
		}
	}
	if bestScore >= 0 {
		return ClassifyDOMElement(bestRes.DOMElementInfo), true
	}
	return AXInspection{}, false
}

// CaptureAXSnapshot collects up to 32 visible interactive DOM controls (piercing
// open Shadow DOM roots) with normalized 0..1000 center coordinates and detects
// any visible modal dialog for frame_meta and ax_controls_snapshot.
func (h *Host) CaptureAXSnapshot(ctx context.Context) (PageAXSnapshot, error) {
	vw := h.cfg.Width
	if vw <= 0 {
		vw = defaultWidth
	}
	vh := h.cfg.Height
	if vh <= 0 {
		vh = defaultHeight
	}
	expr := fmt.Sprintf(`(() => {
		const vw = %d || window.innerWidth || 1280;
		const vh = %d || window.innerHeight || 720;
		const maxControls = %d;
		const maxLabel = %d;
		const maxDialog = %d;
		const sel = 'button, a[href], input, textarea, select, [role="button"], [role="tab"], [role="menuitem"], [contenteditable="true"]';
		const dlgSel = '[role="dialog"], [role="alertdialog"], [aria-modal="true"], dialog[open]';

		const clean = (s) => (s || '').replace(/\s+/g, ' ').trim();
		const clamp = (v, lo, hi) => Math.max(lo, Math.min(hi, v));

		const isVisible = (el) => {
			if (!el || !el.getBoundingClientRect) return false;
			if (el.hasAttribute && (el.hasAttribute('hidden') || el.getAttribute('aria-hidden') === 'true')) return false;
			const tag = (el.tagName || '').toUpperCase();
			if (tag === 'INPUT' && (el.type || '').toLowerCase() === 'hidden') return false;
			const cs = window.getComputedStyle(el);
			if (!cs || cs.display === 'none' || cs.visibility === 'hidden' || parseFloat(cs.opacity || '1') <= 0) return false;
			const r = el.getBoundingClientRect();
			if (r.width < 2 || r.height < 2) return false;
			const cx = r.left + r.width / 2;
			const cy = r.top + r.height / 2;
			return cx >= 0 && cx <= vw && cy >= 0 && cy <= vh;
		};

		const roots = [];
		const collectRoots = (root, depth) => {
			if (!root || depth > 8 || roots.length >= 64) return;
			roots.push(root);
			const all = root.querySelectorAll ? root.querySelectorAll('*') : [];
			for (let i = 0; i < all.length && roots.length < 64; i++) {
				if (all[i].shadowRoot) collectRoots(all[i].shadowRoot, depth + 1);
			}
		};
		collectRoots(document, 0);

		let activeDialog = null;
		let bestZ = -Infinity;
		for (const root of roots) {
			const dlgs = root.querySelectorAll ? root.querySelectorAll(dlgSel) : [];
			for (const d of dlgs) {
				if (!isVisible(d)) continue;
				const cs = window.getComputedStyle(d);
				const z = parseInt(cs && cs.zIndex, 10);
				const score = (d.getAttribute && d.getAttribute('aria-modal') === 'true' ? 100000 : 0) + (Number.isFinite(z) ? z : 0);
				if (!activeDialog || score >= bestZ) {
					activeDialog = d;
					bestZ = score;
				}
			}
		}

		let dialogText = '';
		let layer = '';
		if (activeDialog) {
			layer = 'dialog';
			dialogText = clean(activeDialog.innerText || (activeDialog.getAttribute ? activeDialog.getAttribute('aria-label') : '') || '').slice(0, maxDialog);
		}

		const roleFor = (el) => {
			const tag = (el.tagName || '').toLowerCase();
			const type = (el.type || '').toLowerCase();
			const ar = (el.getAttribute ? (el.getAttribute('role') || '') : '').toLowerCase();
			if (tag === 'input' && type === 'password') return 'securetextfield';
			if (ar === 'tab') return 'tab';
			if (ar === 'menuitem') return 'menuitem';
			if (tag === 'button' || ar === 'button' || (tag === 'input' && (type === 'submit' || type === 'button' || type === 'reset'))) return 'button';
			if (tag === 'a' || ar === 'link') return 'link';
			if (tag === 'select' || ar === 'combobox' || ar === 'listbox') return 'combobox';
			if ((tag === 'input' && type === 'checkbox') || ar === 'checkbox') return 'checkbox';
			if ((tag === 'input' && type === 'radio') || ar === 'radio') return 'radio';
			if (tag === 'input' && type === 'search') return 'searchfield';
			if (tag === 'input' && type === 'range') return 'slider';
			if (tag === 'textarea' || el.isContentEditable || ar === 'textbox' || tag === 'input') return 'textfield';
			return 'button';
		};

		const isTextInput = (el) => {
			const tag = (el.tagName || '').toLowerCase();
			if (tag === 'textarea') return true;
			if (el.isContentEditable) return true;
			if (tag === 'input') {
				const t = (el.type || '').toLowerCase();
				return t === '' || t === 'text' || t === 'email' || t === 'search' || t === 'url' || t === 'tel' || t === 'number';
			}
			return false;
		};

		const isEmptyTextInput = (el) => {
			if (!isTextInput(el)) return false;
			const tag = (el.tagName || '').toLowerCase();
			if (tag === 'input' || tag === 'textarea') return clean(el.value || '') === '';
			return clean(el.innerText || '') === '';
		};

		const assocLabel = (el) => {
			if (el.labels && el.labels.length > 0) {
				const t = clean(el.labels[0].innerText || el.labels[0].textContent || '');
				if (t) return t;
			}
			if (el.id) {
				const root = el.getRootNode ? el.getRootNode() : document;
				if (root && root.querySelector) {
					try {
						const l = root.querySelector('label[for="' + CSS.escape(el.id) + '"]');
						if (l) {
							const t = clean(l.innerText || l.textContent || '');
							if (t) return t;
						}
					} catch (_) {}
				}
			}
			return '';
		};

		const labelFor = (el) => {
			const tag = (el.tagName || '').toLowerCase();
			const type = (el.type || '').toLowerCase();
			let base = '';
			if (el.getAttribute) {
				base = clean(el.getAttribute('aria-label') || '');
				if (!base) {
					const lby = clean(el.getAttribute('aria-labelledby') || '');
					if (lby) {
						const root = el.getRootNode ? el.getRootNode() : document;
						const parts = [];
						for (const id of lby.split(' ')) {
							const ref = root && root.getElementById ? root.getElementById(id) : document.getElementById(id);
							if (ref) parts.push(clean(ref.innerText || ref.textContent || ''));
						}
						base = clean(parts.join(' '));
					}
				}
			}
			if (!base && (tag === 'input' || tag === 'textarea' || tag === 'select')) {
				base = assocLabel(el);
			}
			if (!base && tag !== 'input' && tag !== 'textarea' && tag !== 'select') {
				base = clean(el.innerText || el.textContent || '');
			}
			if (!base && tag === 'input' && (type === 'submit' || type === 'button' || type === 'reset')) {
				base = clean(el.value || '');
			}
			if (!base && el.getAttribute) {
				base = clean(el.getAttribute('placeholder') || el.getAttribute('title') || el.getAttribute('name') || '');
			}
			if (!base && el.id) {
				base = clean(el.id);
			}
			if (tag === 'input' && type === 'range') {
				if (!base) base = 'Slider';
				const suffix = ' (' + clean(el.value || '0') + '/' + clean(el.min || '0') + '..' + clean(el.max || '100') + ')';
				return base.slice(0, Math.max(1, maxLabel - suffix.length)).trim() + suffix;
			}
			if (isEmptyTextInput(el)) {
				if (!base) base = tag === 'textarea' ? 'Textarea' : 'Input';
				const suffix = ' (empty)';
				return base.slice(0, Math.max(1, maxLabel - suffix.length)).trim() + suffix;
			}
			return base.slice(0, maxLabel).trim();
		};

		const seen = new Set();
		const controls = [];
		const controlEls = [];
		const addEl = (el, inDialog) => {
			if (controls.length >= maxControls || seen.has(el)) return;
			seen.add(el);
			if (!isVisible(el)) return;
			const label = labelFor(el);
			if (!label) return;
			const r = el.getBoundingClientRect();
			const item = {
				id: controls.length + 1,
				label: label,
				role: roleFor(el),
				x: clamp(Math.round(((r.left + r.width / 2) / vw) * 1000), 0, 1000),
				y: clamp(Math.round(((r.top + r.height / 2) / vh) * 1000), 0, 1000),
				w: clamp(Math.round((r.width / vw) * 1000), 1, 1000),
				h: clamp(Math.round((r.height / vh) * 1000), 1, 1000)
			};
			if (inDialog) {
				item.layer = 'dialog';
				if (dialogText) item.dialog_text = dialogText;
			}
			controls.push(item);
			controlEls.push(el);
		};

		if (activeDialog && activeDialog.querySelectorAll) {
			for (const el of activeDialog.querySelectorAll(sel)) {
				addEl(el, true);
			}
		}
		const isInDialog = (el) => {
			if (!activeDialog) return false;
			let cur = el;
			while (cur) {
				if (cur === activeDialog) return true;
				cur = cur.parentNode || cur.host || null;
			}
			return false;
		};
		for (const root of roots) {
			const nodes = root.querySelectorAll ? root.querySelectorAll(sel) : [];
			for (const el of nodes) {
				if (controls.length >= maxControls) break;
				addEl(el, isInDialog(el));
			}
			if (controls.length >= maxControls) break;
		}

		const labelCounts = Object.create(null);
		for (const item of controls) {
			const key = clean(item.label).toLowerCase();
			labelCounts[key] = (labelCounts[key] || 0) + 1;
		}
		const isInteractiveSkip = (node) => {
			if (!node || node.nodeType !== 1) return false;
			const tag = (node.tagName || '').toLowerCase();
			if (tag === 'button' || tag === 'input' || tag === 'select' || tag === 'textarea' || tag === 'script' || tag === 'style') return true;
			if (node.getAttribute) {
				const ar = (node.getAttribute('role') || '').toLowerCase();
				if (ar === 'button' || ar === 'menuitem' || ar === 'tab') return true;
				if (node.hasAttribute('hidden') || node.getAttribute('aria-hidden') === 'true') return true;
			}
			return false;
		};
		const extractRowText = (container, selfEl) => {
			if (!container) return '';
			const parts = [];
			let totalLen = 0;
			const walk = (node) => {
				if (!node || totalLen >= maxLabel) return;
				if (node === selfEl) return;
				if (node.nodeType === 3) {
					const t = clean(node.nodeValue || '');
					if (t) {
						parts.push(t);
						totalLen += t.length + 1;
					}
					return;
				}
				if (node.nodeType !== 1) return;
				if (isInteractiveSkip(node)) return;
				const cs = window.getComputedStyle(node);
				if (cs && (cs.display === 'none' || cs.visibility === 'hidden')) return;
				for (let c = node.firstChild; c && totalLen < maxLabel; c = c.nextSibling) {
					walk(c);
				}
			};
			walk(container);
			return clean(parts.join(' '));
		};
		const rowContextFor = (el) => {
			const row = (el.closest ? el.closest('tr,[role="row"],li') : null) || el.parentElement;
			let ctx = extractRowText(row, el);
			if (!ctx && row && row.parentElement) {
				const pt = (row.parentElement.tagName || '').toLowerCase();
				if (pt !== 'body' && pt !== 'html' && pt !== 'main' && pt !== 'table' && pt !== 'tbody' && pt !== 'ul' && pt !== 'ol') {
					ctx = extractRowText(row.parentElement, el);
				}
			}
			return ctx;
		};
		for (let i = 0; i < controls.length; i++) {
			const item = controls[i];
			const key = clean(item.label).toLowerCase();
			if ((labelCounts[key] || 0) < 2) continue;
			const rowCtx = rowContextFor(controlEls[i]);
			if (!rowCtx || rowCtx.toLowerCase() === key) continue;
			let baseLabel = item.label;
			let avail = maxLabel - (baseLabel.length + 3);
			if (avail < 4 && baseLabel.length > 24) {
				const reserve = Math.min(rowCtx.length, 20);
				baseLabel = baseLabel.slice(0, Math.max(1, maxLabel - 3 - reserve)).trim();
				avail = maxLabel - (baseLabel.length + 3);
			}
			if (avail >= 2) {
				const ctxText = rowCtx.slice(0, avail).trim();
				if (ctxText) {
					item.label = baseLabel + ' [' + ctxText + ']';
				}
			}
		}

		return { controls: controls, dialog_text: dialogText, layer: layer };
	})()`, vw, vh, maxAXControlsSnapshot, maxAXControlLabelLen, maxAXDialogTextLen)

	val, err := h.Eval(ctx, expr)
	if err != nil {
		return PageAXSnapshot{}, err
	}
	if val == nil {
		return PageAXSnapshot{Controls: []AXControl{}}, nil
	}
	b, err := json.Marshal(val)
	if err != nil {
		return PageAXSnapshot{}, err
	}
	var snap PageAXSnapshot
	if err := json.Unmarshal(b, &snap); err != nil {
		return PageAXSnapshot{}, err
	}
	if snap.Controls == nil {
		snap.Controls = []AXControl{}
	}
	return snap, nil
}

func axSnapshotDigest(snap PageAXSnapshot) string {
	b, err := json.Marshal(snap)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func (h *Host) maybeEmitAXControlsSnapshot(ctx context.Context, snap PageAXSnapshot) {
	if snap.Controls == nil {
		snap.Controls = []AXControl{}
	}
	digest := axSnapshotDigest(snap)
	h.mu.Lock()
	if digest == h.lastAXDigest {
		h.mu.Unlock()
		return
	}
	h.lastAXDigest = digest
	h.mu.Unlock()

	msg := map[string]any{
		"type":     "ax_controls_snapshot",
		"app":      "Google Chrome",
		"controls": snap.Controls,
		"ts_ms":    time.Now().UnixMilli(),
	}
	if snap.DialogText != "" {
		msg["dialog_text"] = snap.DialogText
	}
	if snap.Layer != "" {
		msg["layer"] = snap.Layer
	}
	if err := h.runtime().WriteHostJSON(ctx, msg); err != nil {
		h.mu.Lock()
		if h.lastAXDigest == digest {
			h.lastAXDigest = ""
		}
		h.mu.Unlock()
	}
}

func (h *Host) runtime() *hostcore.HostRuntime {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.rt == nil {
		var motionInterval time.Duration
		if h.cfg.FrameInterval <= defaultFrameInterval {
			motionInterval = 150 * time.Millisecond
		}
		h.rt = hostcore.NewHostRuntime((*cdpDriver)(h), hostcore.RuntimeConfig{
			ServerURL:           h.cfg.ServerURL,
			FrameInterval:       h.cfg.FrameInterval,
			MotionFrameInterval: motionInterval,
			WriteTimeout:        wsWriteTimeout,
			FrameGate: hostcore.FrameGateConfig{
				MaxDiffBits:        0,
				RequireSameLength:  true,
				NormalizeOversized: true,
				MaxFrameWidth:      h.cfg.Width,
			},
			Creds: func() (hostcore.Creds, error) {
				h.mu.Lock()
				creds := hostcore.Creds{
					HostID:    h.hostID,
					Secret:    h.secret,
					ServerURL: h.cfg.ServerURL,
					HostName:  h.cfg.Name,
				}
				h.mu.Unlock()
				return creds, nil
			},
			OnSessionStart: func(sessionCtx context.Context) (func(), error) {
				h.mu.Lock()
				h.lastAXDigest = ""
				h.mu.Unlock()
				h.cdpConnMu.RLock()
				browserWS := h.cdpBrowserWS
				h.cdpConnMu.RUnlock()
				if browserWS != "" {
					_ = h.runtime().WriteHostJSON(sessionCtx, map[string]any{
						"type":         "cdp_endpoint",
						"cdp_endpoint": browserWS,
					})
				}
				return func() {
					h.mu.Lock()
					axCancel := h.axRefreshCancel
					h.axRefreshCancel = nil
					h.axRefreshDirty = false
					h.mu.Unlock()
					if axCancel != nil {
						axCancel()
					}
					h.axRefreshWG.Wait()
				}, nil
			},
			OnRequestFrame: func() {
				h.mu.Lock()
				h.lastAXDigest = ""
				h.mu.Unlock()
			},
			LogError: func(format string, args ...any) {
				log.Printf("cdp host: "+format, args...)
			},
		})
	}
	return h.rt
}

func (d *cdpDriver) Hello() map[string]any {
	return map[string]any{
		"platform":     "chrome-cdp",
		"version":      hostVersion,
		"capabilities": []string{"capture_crop_phash", "request_frame", "inspect_ax", "drag_points"},
	}
}

func (d *cdpDriver) CaptureFrame(ctx context.Context, force bool) error {
	return (*Host)(d).sendFrame(ctx, force)
}

func (d *cdpDriver) CaptureCropPHash(ctx context.Context, x, y int) (string, error) {
	return (*Host)(d).CaptureCropDHash(ctx, x, y)
}

func (d *cdpDriver) ExecuteAction(ctx context.Context, cmd protocol.ActionCommand) (hostcore.ActionOutcome, error) {
	h := (*Host)(d)
	var extra map[string]any
	if hostcore.IsPreMoveCommand(cmd) {
		if x, hasX := argInt(cmd.Args, "x"); hasX {
			if y, hasY := argInt(cmd.Args, "y"); hasY {
				if ax, axErr := h.InspectElementAt(ctx, x, y); axErr == nil {
					axTitle := h.pageTitle(ctx)
					h.runtime().WithFrameEmitLock(func() {
						_ = h.runtime().WriteHostJSON(ctx, map[string]any{
							"type":           "ax_info",
							"focused_app":    "Chrome (Sandbox)",
							"focused_window": axTitle,
							"ax_role":        ax.Role,
							"target_label":   ax.Label,
							"secure_input":   ax.SecureInput,
						})
					})
					extra = map[string]any{
						"focused_app":    "Chrome (Sandbox)",
						"focused_window": axTitle,
						"ax_role":        ax.Role,
						"target_label":   ax.Label,
						"secure_input":   ax.SecureInput,
					}
				}
			}
		}
	}
	ack, err := h.ExecuteActionAck(ctx, cmd)
	return hostcore.ActionOutcome{Ack: ack, Extra: extra}, err
}

// PairAndRun pairs this isolated Chrome CDP host with Config.ServerURL
// (/api/pair/start -> /api/pair/approve -> /api/pair/poll/{id}), opens dual
// HMAC-SHA256 authenticated WebSockets (/host + /frames), streams frames, and
// executes incoming ActionCommands until ctx is canceled.
func (h *Host) PairAndRun(ctx context.Context) error {
	if h.cfg.ServerURL == "" {
		return errors.New("ServerURL is required for PairAndRun")
	}
	if err := h.pairLocal(ctx); err != nil {
		return err
	}
	return h.runtime().RunSession(ctx)
}

func (h *Host) pairLocal(ctx context.Context) error {
	creds, err := hostcore.PairWithServer(
		ctx,
		h.client,
		h.cfg.ServerURL,
		h.cfg.Name,
		"chrome-cdp",
		nil,
		hostcore.WithAutoApproveLocal(true),
		hostcore.WithPollInterval(150*time.Millisecond),
		hostcore.WithHostVersion(hostVersion),
	)
	if err != nil {
		return err
	}
	h.mu.Lock()
	h.hostID = creds.HostID
	h.secret = creds.Secret
	h.mu.Unlock()
	return nil
}

func (h *Host) pageTitle(ctx context.Context) string {
	title, err := h.Eval(ctx, "document.title")
	if err != nil {
		return ""
	}
	s, _ := title.(string)
	return s
}

func frameMetaTargetLabel(ax AXInspection) string {
	tag := strings.ToLower(strings.TrimSpace(ax.Element.Tag))
	if tag == "body" || tag == "html" {
		return ""
	}
	return strings.TrimSpace(ax.Label)
}

func (h *Host) sendFrame(ctx context.Context, force bool) error {
	jpegBytes, err := h.CaptureJPEG(ctx, defaultJPEGQuality)
	if err != nil {
		return err
	}
	return h.pushDecodedFrame(ctx, jpegBytes, vision.NewDecodedFrame(jpegBytes), force)
}

type cdpFetchedMeta struct {
	title     string
	ax        AXInspection
	axErr     error
	axSnap    PageAXSnapshot
	axSnapErr error
}

func (h *Host) pushDecodedFrame(ctx context.Context, jpegBytes []byte, decoded *vision.DecodedFrame, force bool) error {
	return h.runtime().PushFrame(ctx, hostcore.FrameInput{
		JPEG:    jpegBytes,
		Decoded: decoded,
		Width:   h.cfg.Width,
		Height:  h.cfg.Height,
		Force:   force,
		FetchMeta: func(fctx context.Context) any {
			titleStr := h.pageTitle(fctx)
			ax, axErr := h.InspectFocusedElement(fctx)
			axSnap, axSnapErr := h.CaptureAXSnapshot(fctx)
			return cdpFetchedMeta{
				title:     titleStr,
				ax:        ax,
				axErr:     axErr,
				axSnap:    axSnap,
				axSnapErr: axSnapErr,
			}
		},
		BuildMeta: func(frameID int64, dh uint64, raw any) hostcore.FrameMeta {
			f := raw.(cdpFetchedMeta)
			h.mu.Lock()
			ax := f.ax
			if f.axErr != nil {
				ax = h.lastAX
				ax.SecureInput = true
			}
			dialogText := h.lastDialogText
			layer := h.lastLayer
			if f.axSnapErr == nil {
				dialogText = f.axSnap.DialogText
				layer = f.axSnap.Layer
			}
			h.mu.Unlock()

			return hostcore.FrameMeta{
				Message: h.buildFrameMeta(frameID, dh, f.title, ax, dialogText, layer),
				EmitExtra: func(writeCtx context.Context) {
					if f.axSnapErr == nil {
						h.maybeEmitAXControlsSnapshot(writeCtx, f.axSnap)
					}
				},
				OnCommitted: func() {
					h.mu.Lock()
					h.lastTitle = f.title
					h.lastAX = ax
					h.lastDialogText = dialogText
					h.lastLayer = layer
					h.mu.Unlock()
				},
			}
		},
	})
}

func (h *Host) buildFrameMeta(
	frameID int64,
	dh uint64,
	titleStr string,
	ax AXInspection,
	dialogText, layer string,
) cdpFrameMeta {
	return cdpFrameMeta{
		HostFrameMeta: protocol.HostFrameMeta{
			Type:          "frame_meta",
			FrameID:       frameID,
			Width:         h.cfg.Width,
			Height:        h.cfg.Height,
			FocusedApp:    "Chrome (Sandbox)",
			FocusedWindow: titleStr,
			AXRole:        ax.Role,
			SecureInput:   ax.SecureInput,
			PHash:         fmt.Sprintf("%016x", dh),
			TS:            protocol.NowUnix(),
			DisplayTimeMs: time.Now().UnixMilli(),
			DialogText:    dialogText,
			Layer:         layer,
		},
		TargetLabel: frameMetaTargetLabel(ax),
	}
}

// pushDecodedFrameFast transmits the post-action JPEG frame and frame_meta
// immediately without blocking on heavy DOM/AX snapshot evals, then schedules
// a coalesced background metadata + AX controls refresh. For focus-changing
// actions, it runs one lightweight InspectFocusedElement synchronously so
// SecureInput and AXRole are fresh before the next step.
func (h *Host) pushDecodedFrameFast(ctx context.Context, jpegBytes []byte, dh uint64, inspectFocus bool) error {
	var committedID int64
	in := hostcore.FrameInput{
		JPEG:        jpegBytes,
		DiffHash:    dh,
		HasDiffHash: true,
		Width:       h.cfg.Width,
		Height:      h.cfg.Height,
		Force:       true,
	}
	if inspectFocus {
		in.FetchMeta = func(fctx context.Context) any {
			ax, err := h.InspectFocusedElement(fctx)
			return cdpFetchedMeta{ax: ax, axErr: err}
		}
	}
	in.BuildMeta = func(frameID int64, finalDH uint64, raw any) hostcore.FrameMeta {
		h.mu.Lock()
		ax := h.lastAX
		if inspectFocus {
			f := raw.(cdpFetchedMeta)
			if f.axErr == nil {
				ax = f.ax
			} else {
				// Fail closed on focus inspection failure rather than silently leaving SecureInput=false.
				ax.SecureInput = true
			}
		}
		titleStr := h.lastTitle
		dialogText := h.lastDialogText
		layer := h.lastLayer
		h.mu.Unlock()

		return hostcore.FrameMeta{
			Message: h.buildFrameMeta(frameID, finalDH, titleStr, ax, dialogText, layer),
			OnCommitted: func() {
				committedID = frameID
				h.mu.Lock()
				h.lastAX = ax
				h.mu.Unlock()
			},
		}
	}
	if err := h.runtime().PushFrame(ctx, in); err != nil {
		return err
	}
	if committedID > 0 {
		h.scheduleAsyncAXRefresh(committedID)
	}
	return nil
}

func (h *Host) scheduleAsyncAXRefresh(frameID int64) {
	rt := h.runtime()
	gen := rt.SessionGen()
	baseCtx := rt.SessionContext()
	lifecycleCtx := h.lifecycleContext()

	h.mu.Lock()
	if h.closed || gen == 0 || !rt.Connected() {
		h.mu.Unlock()
		return
	}
	h.axRefreshGen = gen
	h.axRefreshFrame = frameID
	h.axRefreshDirty = true
	if h.axRefreshActive {
		h.mu.Unlock()
		return
	}
	h.axRefreshActive = true
	if baseCtx == nil {
		baseCtx = lifecycleCtx
	}
	refreshCtx, cancel := context.WithCancel(baseCtx)
	h.axRefreshCancel = cancel
	h.axRefreshWG.Add(1)
	h.mu.Unlock()

	go func() {
		defer h.axRefreshWG.Done()
		defer cancel()
		for {
			h.mu.Lock()
			if h.closed || !h.axRefreshDirty {
				h.axRefreshActive = false
				h.axRefreshCancel = nil
				h.mu.Unlock()
				return
			}
			wantGen := h.axRefreshGen
			fid := h.axRefreshFrame
			h.axRefreshDirty = false
			if rt.SessionGen() != wantGen || !rt.Connected() {
				h.axRefreshActive = false
				h.axRefreshCancel = nil
				h.mu.Unlock()
				return
			}
			h.mu.Unlock()

			stepCtx, stepCancel := context.WithTimeout(refreshCtx, 1500*time.Millisecond)
			titleStr := h.pageTitle(stepCtx)
			ax, axErr := h.InspectFocusedElement(stepCtx)
			axSnap, axSnapErr := h.CaptureAXSnapshot(stepCtx)
			stepCancel()

			if refreshCtx.Err() != nil {
				h.mu.Lock()
				h.axRefreshActive = false
				h.axRefreshCancel = nil
				h.mu.Unlock()
				return
			}

			done := false
			rt.WithFrameEmitLock(func() {
				lastID, emittedID := rt.FrameIDs()
				h.mu.Lock()
				if h.closed || rt.SessionGen() != wantGen || !rt.Connected() {
					h.axRefreshActive = false
					h.axRefreshCancel = nil
					h.mu.Unlock()
					done = true
					return
				}
				if h.axRefreshDirty || fid < lastID || fid < emittedID {
					h.mu.Unlock()
					return
				}
				if axErr != nil {
					ax = h.lastAX
					ax.SecureInput = true
				}
				metaChanged := titleStr != h.lastTitle ||
					ax.Role != h.lastAX.Role ||
					ax.Label != h.lastAX.Label ||
					ax.SecureInput != h.lastAX.SecureInput ||
					(axSnapErr == nil && (axSnap.DialogText != h.lastDialogText || axSnap.Layer != h.lastLayer))
				h.lastTitle = titleStr
				h.lastAX = ax
				if axSnapErr == nil {
					h.lastDialogText = axSnap.DialogText
					h.lastLayer = axSnap.Layer
				}
				dialogText := h.lastDialogText
				layer := h.lastLayer
				h.mu.Unlock()

				if metaChanged {
					_ = rt.WriteHostJSON(refreshCtx, map[string]any{
						"type":           "ax_info",
						"focused_app":    "Chrome (Sandbox)",
						"focused_window": titleStr,
						"ax_role":        ax.Role,
						"target_label":   frameMetaTargetLabel(ax),
						"secure_input":   ax.SecureInput,
						"dialog_text":    dialogText,
						"layer":          layer,
					})
				}
				if axSnapErr == nil {
					h.maybeEmitAXControlsSnapshot(refreshCtx, axSnap)
				}
			})
			if done {
				return
			}
		}
	}()
}

// PushFrame captures and transmits a forced frame + AX metadata snapshot over
// the active paired /host and /frames connections.
func (h *Host) PushFrame(ctx context.Context) error {
	if !h.runtime().Connected() {
		return errors.New("host session not connected")
	}
	return h.sendFrame(ctx, true)
}

func (h *Host) handleHostControl(ctx context.Context, raw []byte) {
	h.runtime().HandleControl(ctx, raw)
}

func isFocusChangingCDPAction(kind protocol.ActionKind) bool {
	switch string(kind) {
	case string(protocol.ActionClick),
		string(protocol.ActionDoubleClick),
		string(protocol.ActionTripleClick),
		string(protocol.ActionRightClick),
		string(protocol.ActionTypeText),
		string(protocol.ActionPressKey),
		string(protocol.ActionHotkey),
		string(protocol.ActionDrag),
		string(protocol.ActionOpenURL),
		"wait_for_change":
		return true
	default:
		return false
	}
}

func isMutatingCDPAction(cmd protocol.ActionCommand) bool {
	switch string(cmd.Kind) {
	case string(protocol.ActionClick),
		string(protocol.ActionDoubleClick),
		string(protocol.ActionTripleClick),
		string(protocol.ActionRightClick),
		string(protocol.ActionDrag),
		string(protocol.ActionScroll),
		string(protocol.ActionTypeText),
		string(protocol.ActionPressKey),
		string(protocol.ActionHotkey),
		string(protocol.ActionOpenURL),
		"wait_for_change":
		return true
	default:
		return false
	}
}

// ExecuteAction executes an ADK Computer Use ActionCommand inside the isolated Chrome
// page via CDP, enforcing commit-time 128px crop dHash checks and returning
// the post-action perceptual hash.
func (h *Host) ExecuteAction(ctx context.Context, cmd protocol.ActionCommand) (string, error) {
	ack, err := h.ExecuteActionAck(ctx, cmd)
	return ack.PostPHash, err
}

// ExecuteActionAck executes cmd inside the isolated Chrome page via CDP and
// returns the full ActionAck including post-action visual metadata and any
// captured clip results.
func (h *Host) ExecuteActionAck(ctx context.Context, cmd protocol.ActionCommand) (actions.ActionAck, error) {
	if cmd.Kind == protocol.ActionCaptureClip {
		if cmd.DeadlineMs > 0 && time.Now().UnixMilli() > cmd.DeadlineMs {
			return actions.ActionAck{}, errors.New("expired: action passed deadline_ms")
		}
		clipB64, clipPath, err := h.dispatchCaptureClip(ctx, cmd.Args)
		if err != nil {
			return actions.ActionAck{}, err
		}
		return actions.ActionAck{
			OK:       true,
			ClipB64:  clipB64,
			ClipPath: clipPath,
		}, nil
	}

	x, hasX := argInt(cmd.Args, "x")
	y, hasY := argInt(cmd.Args, "y")
	if abortHash, err := h.dispatchAction(ctx, cmd, x, y, hasX, hasY); err != nil {
		return actions.ActionAck{PostPHash: abortHash}, err
	}

	if hostcore.IsPreMoveCommand(cmd) || (!isMutatingCDPAction(cmd) && cmd.Kind != protocol.ActionHover) ||
		cmd.SkipVisualVerify {
		return actions.ActionAck{OK: true}, nil
	}

	h.waitForAnimationFrame(ctx)

	ack := actions.ActionAck{OK: true}
	afterJPEG, capErr := h.CaptureJPEG(ctx, defaultJPEGQuality)
	if capErr != nil {
		if ctx.Err() == nil {
			log.Printf("cdp host: post-action CaptureJPEG failed: %v", capErr)
		}
		return ack, nil
	}
	decoded := vision.NewDecodedFrame(afterJPEG)
	dh, dhErr := decoded.FrameDiffHash()
	if dhErr == nil {
		ack.PostDiffHash = dh
	}
	ack.PostBytes = len(afterJPEG)
	if hasX && hasY {
		ack.PostPHash, _ = decoded.CropDHash(x, y, 128)
	} else if dhErr == nil {
		ack.PostPHash = fmt.Sprintf("%016x", dh)
	}

	rt := h.runtime()
	if rt.Connected() && dhErr == nil {
		if pushErr := h.pushDecodedFrameFast(
			ctx,
			afterJPEG,
			dh,
			isFocusChangingCDPAction(cmd.Kind),
		); pushErr != nil &&
			ctx.Err() == nil {
			log.Printf("cdp host: post-action pushDecodedFrameFast failed: %v", pushErr)
		}
	} else if rt.Connected() {
		if pushErr := h.pushDecodedFrame(ctx, afterJPEG, decoded, true); pushErr != nil && ctx.Err() == nil {
			log.Printf("cdp host: post-action pushDecodedFrame failed: %v", pushErr)
		}
	} else {
		rt.SeedLastFrame(afterJPEG)
	}
	return ack, nil
}

func (h *Host) dispatchAction(
	ctx context.Context,
	cmd protocol.ActionCommand,
	x, y int,
	hasX, hasY bool,
) (string, error) {
	if cmd.DeadlineMs > 0 && time.Now().UnixMilli() > cmd.DeadlineMs {
		return "", errors.New("expired: action passed deadline_ms")
	}

	// Commit-time 128px crop dHash verification before pointer commit.
	if cmd.VerifyCropPHash != "" && hasX && hasY {
		actual, err := h.CaptureCropDHash(ctx, x, y)
		if err != nil {
			return "", fmt.Errorf("commit-time CaptureCropDHash: %w", err)
		}
		if err := hostcore.VerifyCropDHash(cmd.VerifyCropPHash, actual); err != nil {
			return actual, err
		}
	}

	// Refuse typing into password fields unless explicitly allowed by caller.
	var (
		focusedAX  AXInspection
		focusedErr error
	)
	if cmd.Kind == protocol.ActionTypeText {
		focusedAX, focusedErr = h.InspectFocusedElement(ctx)
		if focusedErr != nil || focusedAX.SecureInput {
			if focusedErr != nil {
				return "", fmt.Errorf("blocked: failed to inspect focused element before type_text: %w", focusedErr)
			}
			return "", errors.New("blocked: focused element is AXSecureTextField (password input)")
		}
	}

	switch string(cmd.Kind) {
	case "wait":
		ms := 300
		if v, ok := argInt(cmd.Args, "duration_ms"); ok && v > 0 {
			ms = v
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(time.Duration(ms) * time.Millisecond):
		}

	case "wait_for_change":
		if err := h.dispatchWaitForChange(ctx, cmd.Args, x, y, hasX, hasY); err != nil {
			return "", err
		}

	case "pre_move", string(protocol.ActionMove), string(protocol.ActionHover):
		if !hasX || !hasY {
			return "", fmt.Errorf("%s requires x and y", cmd.Kind)
		}
		if err := h.moveMouseSmooth(ctx, x, y, cmd.Speed); err != nil {
			return "", err
		}

	case string(protocol.ActionClick),
		string(protocol.ActionDoubleClick),
		string(protocol.ActionTripleClick),
		string(protocol.ActionRightClick):
		if !hasX || !hasY {
			return "", fmt.Errorf("%s requires x and y", cmd.Kind)
		}
		if err := h.moveMouseSmooth(ctx, x, y, cmd.Speed); err != nil {
			return "", err
		}
		px, py := h.scaleCoord(x, y)
		button := "left"
		buttons := 1
		clicks := 1
		switch cmd.Kind {
		case protocol.ActionRightClick:
			button = "right"
			buttons = 2
		case protocol.ActionDoubleClick:
			clicks = 2
		case protocol.ActionTripleClick:
			clicks = 3
		}
		for i := 1; i <= clicks; i++ {
			if err := h.dispatchMouseClick(ctx, px, py, button, buttons, i); err != nil {
				return "", err
			}
		}

	case string(protocol.ActionDrag):
		toX, ok1 := argInt(cmd.Args, "to_x")
		if !ok1 {
			toX, ok1 = argInt(cmd.Args, "x2")
		}
		toY, ok2 := argInt(cmd.Args, "to_y")
		if !ok2 {
			toY, ok2 = argInt(cmd.Args, "y2")
		}
		if !hasX || !hasY || !ok1 || !ok2 {
			return "", errors.New("drag requires x, y, to_x, to_y")
		}
		waypoints := parseCDPDragPoints(cmd.Args["points"])
		if len(waypoints) < 2 {
			waypoints = [][2]int{{x, y}, {toX, toY}}
		}
		if err := h.moveMouseSmooth(ctx, waypoints[0][0], waypoints[0][1], cmd.Speed); err != nil {
			return "", err
		}
		pxStart, pyStart := h.scaleCoord(waypoints[0][0], waypoints[0][1])
		lastPt := waypoints[len(waypoints)-1]
		pxEnd, pyEnd := h.scaleCoord(lastPt[0], lastPt[1])
		if err := ctx.Err(); err != nil {
			return "", err
		}
		var upErr error
		released := false
		curX, curY := pxStart, pyStart
		release := func() {
			if released {
				return
			}
			released = true
			relCtx, relCancel := context.WithTimeout(context.Background(), time.Second)
			defer relCancel()
			upErr = h.dispatchMouse(relCtx, "mouseReleased", curX, curY, "left", 0, 1)
		}
		pressErr := h.dispatchMouse(ctx, "mousePressed", pxStart, pyStart, "left", 1, 1)
		if pressErr != nil && !errors.Is(pressErr, context.Canceled) && !errors.Is(pressErr, context.DeadlineExceeded) {
			return "", pressErr
		}
		defer release()
		if pressErr != nil {
			release()
			return "", pressErr
		}
		var moveErr error
		// Keep multi-waypoint paths within the action deadline even at deliberate speed.
		stepsPerSeg := 10
		if segs := len(waypoints) - 1; segs > 1 {
			stepsPerSeg = max(2, 24/segs)
		}
		for i := 1; i < len(waypoints); i++ {
			nx, ny := h.scaleCoord(waypoints[i][0], waypoints[i][1])
			if err := h.dragMouseSmoothSteps(ctx, curX, curY, nx, ny, cmd.Speed, stepsPerSeg); err != nil {
				moveErr = err
				break
			}
			curX, curY = nx, ny
		}
		if moveErr == nil {
			curX, curY = pxEnd, pyEnd
		}
		release()
		if moveErr != nil {
			return "", moveErr
		}
		if upErr != nil {
			return "", upErr
		}

	case string(protocol.ActionScroll):
		px, py := float64(h.cfg.Width)/2, float64(h.cfg.Height)/2
		if hasX && hasY {
			px, py = h.scaleCoord(x, y)
		}
		dx, _ := argInt(cmd.Args, "delta_x")
		if dx == 0 {
			dx, _ = argInt(cmd.Args, "dx")
		}
		dy, _ := argInt(cmd.Args, "delta_y")
		if dy == 0 {
			dy, _ = argInt(cmd.Args, "dy")
		}
		if _, err := h.callCDP(ctx, "Input.dispatchMouseEvent", map[string]any{
			"type":   "mouseWheel",
			"x":      px,
			"y":      py,
			"deltaX": dx,
			"deltaY": dy,
		}); err != nil {
			return "", err
		}

	case string(protocol.ActionTypeText):
		text, _ := cmd.Args["text"].(string)
		if text == "" {
			return "", errors.New("type_text requires text")
		}
		maybeSelect := focusedErr != nil || strings.EqualFold(focusedAX.Element.Tag, "select")
		if err := h.dispatchTypeText(ctx, text, cmd.Speed, maybeSelect); err != nil {
			return "", err
		}

	case string(protocol.ActionOpenURL):
		rawURL, _ := cmd.Args["url"].(string)
		safeURL, err := safety.ValidateSafeURL(rawURL)
		if err != nil {
			return "", err
		}
		if err := h.Navigate(ctx, safeURL); err != nil {
			return "", err
		}

	case string(protocol.ActionPressKey):
		key, _ := cmd.Args["key"].(string)
		if key == "" {
			return "", errors.New("press_key requires key")
		}
		if err := h.dispatchKeyCombo(ctx, key, nil); err != nil {
			return "", err
		}

	case string(protocol.ActionHotkey):
		keys := argStringSlice(cmd.Args, "keys")
		if len(keys) == 0 {
			if s, ok := cmd.Args["keys"].(string); ok && s != "" {
				keys = []string{s}
			}
		}
		if len(keys) == 0 {
			keys = argStringSlice(cmd.Args, "modifiers")
			if k, _ := cmd.Args["key"].(string); k != "" {
				keys = append(keys, k)
			}
		}
		keys = splitHotkeyTokens(keys)
		if len(keys) == 0 {
			return "", errors.New("hotkey requires keys")
		}
		if err := h.dispatchKeyCombo(ctx, keys[len(keys)-1], keys[:len(keys)-1]); err != nil {
			return "", err
		}

	default:
		return "", fmt.Errorf("unsupported CDP action kind %q", cmd.Kind)
	}
	return "", nil
}

func (h *Host) dispatchKeySpec(ctx context.Context, rawKey string) error {
	if rawKey == " " {
		return h.dispatchKeyCombo(ctx, " ", nil)
	}
	keys := splitHotkeyTokens([]string{rawKey})
	if len(keys) == 0 {
		return nil
	}
	return h.dispatchKeyCombo(ctx, keys[len(keys)-1], keys[:len(keys)-1])
}

func (h *Host) dispatchWaitForChange(ctx context.Context, args map[string]any, x, y int, hasX, hasY bool) error {
	spec := hostcore.ParseWaitForChangeSpec(args, x, y, hasX, hasY)
	return hostcore.RunWaitForChange(ctx, spec, hostcore.WaitForChangeHooks{
		Sample: h.sampleClipStats,
		Click: func(cctx context.Context, normX, normY int) error {
			px, py := h.scaleCoord(normX, normY)
			if err := h.dispatchMouseClick(cctx, px, py, "left", 1, 1); err != nil {
				return err
			}
			h.mu.Lock()
			h.cursorX = px
			h.cursorY = py
			h.mu.Unlock()
			return nil
		},
		Key: h.dispatchKeySpec,
	})
}

func isShortPrintableASCII(s string) bool {
	if len(s) == 0 || len(s) > 64 {
		return false
	}
	for _, r := range s {
		if r < 0x20 || r > 0x7e {
			return false
		}
	}
	return true
}

func isShiftedASCII(r rune) bool {
	if r >= 'A' && r <= 'Z' {
		return true
	}
	switch r {
	case '!', '@', '#', '$', '%', '^', '&', '*', '(', ')', '_', '+', '{', '}', '|', ':', '"', '<', '>', '?', '~':
		return true
	}
	return false
}

func splitHotkeyTokens(raw []string) []string {
	out := make([]string, 0, len(raw))
	for _, tok := range raw {
		trimmed := strings.TrimSpace(tok)
		if trimmed == "" {
			continue
		}
		if trimmed == "+" {
			out = append(out, "+")
			continue
		}
		trailingPlus := false
		if strings.HasSuffix(trimmed, "++") {
			trailingPlus = true
			trimmed = trimmed[:len(trimmed)-2]
		}
		for _, part := range strings.Split(trimmed, "+") {
			if p := strings.TrimSpace(part); p != "" {
				out = append(out, p)
			}
		}
		if trailingPlus {
			out = append(out, "+")
		}
	}
	return out
}

type cdpBatchCall struct {
	method string
	params map[string]any
}

func (h *Host) pipelineCDPCalls(ctx context.Context, calls []cdpBatchCall) error {
	if len(calls) == 0 {
		return nil
	}
	conn, done := h.getCDPConn()
	if conn == nil {
		for _, c := range calls {
			if _, err := h.callCDP(ctx, c.method, c.params); err != nil {
				return err
			}
		}
		return nil
	}

	const maxInFlight = 32
	retried := false
	for start := 0; start < len(calls); {
		if err := ctx.Err(); err != nil {
			return err
		}
		end := start + maxInFlight
		if end > len(calls) {
			end = len(calls)
		}
		batch := calls[start:end]
		ids := make([]int64, len(batch))
		chs := make([]chan cdpResponse, len(batch))
		payloads := make([][]byte, len(batch))

		for i, c := range batch {
			id := h.cdpNextID.Add(1)
			ch := make(chan cdpResponse, 1)
			reqPayload := map[string]any{
				"id":     id,
				"method": c.method,
			}
			if c.params != nil {
				reqPayload["params"] = c.params
			}
			raw, err := json.Marshal(reqPayload)
			if err != nil {
				return err
			}
			ids[i] = id
			chs[i] = ch
			payloads[i] = raw
		}

		cleanup := func() {
			for _, id := range ids {
				h.cdpPending.Delete(id)
			}
		}
		for i, id := range ids {
			h.cdpPending.Store(id, cdpPendingEntry{conn: conn, ch: chs[i]})
		}

		if err := ctx.Err(); err != nil {
			cleanup()
			return err
		}
		lifecycleCtx := h.lifecycleContext()
		h.cdpWriteMu.Lock()
		var writeErr error
		failedIdx := -1
		for i, raw := range payloads {
			writeCtx, writeCancel := context.WithTimeout(lifecycleCtx, wsWriteTimeout)
			err := conn.Write(writeCtx, websocket.MessageText, raw)
			writeCancel()
			if err != nil {
				writeErr = fmt.Errorf("cdp write %s: %w", batch[i].method, err)
				failedIdx = i
				break
			}
		}
		h.cdpWriteMu.Unlock()
		if writeErr != nil {
			cleanup()
			// Never retry Input.* or partially-written batches after a broken socket.
			if !retried && start == 0 && failedIdx == 0 &&
				!strings.HasPrefix(batch[0].method, "Input.") &&
				ctx.Err() == nil && isCDPBrokenConnErr(writeErr) && h.canReconnectCDP() {
				if reconnErr := h.reconnectCDP(ctx, conn); reconnErr == nil {
					if freshConn, freshDone := h.getCDPConn(); freshConn != nil {
						conn, done = freshConn, freshDone
						retried = true
						continue
					}
				}
			}
			return writeErr
		}

		for i, ch := range chs {
			select {
			case resp := <-ch:
				h.cdpPending.Delete(ids[i])
				if resp.Error != nil {
					cleanup()
					return fmt.Errorf("cdp %s error (%d): %s", batch[i].method, resp.Error.Code, resp.Error.Message)
				}
			case <-done:
				cleanup()
				return fmt.Errorf("cdp connection closed during %s", batch[i].method)
			case <-ctx.Done():
				cleanup()
				return ctx.Err()
			}
		}
		start += maxInFlight
	}
	return nil
}

func parseCDPDragPoints(raw any) [][2]int {
	clamp := func(v int) int {
		if v < 0 {
			return 0
		}
		if v > 1000 {
			return 1000
		}
		return v
	}
	switch pts := raw.(type) {
	case [][2]int:
		if len(pts) < 2 || len(pts) > 32 {
			return nil
		}
		out := make([][2]int, len(pts))
		for i, p := range pts {
			out[i] = [2]int{clamp(p[0]), clamp(p[1])}
		}
		return out
	case []any:
		if len(pts) < 2 || len(pts) > 32 {
			return nil
		}
		out := make([][2]int, 0, len(pts))
		for _, item := range pts {
			pair, ok := item.([]any)
			if !ok || len(pair) < 2 {
				return nil
			}
			px, ok1 := argInt(map[string]any{"v": pair[0]}, "v")
			py, ok2 := argInt(map[string]any{"v": pair[1]}, "v")
			if !ok1 || !ok2 {
				return nil
			}
			out = append(out, [2]int{clamp(px), clamp(py)})
		}
		return out
	default:
		return nil
	}
}

func (h *Host) dispatchTypeText(ctx context.Context, text string, speed protocol.ActionSpeed, maybeSelect bool) error {
	// Native <select> elements in headless Chrome do not accept character
	// insertion via Input.dispatchKeyEvent/Input.insertText; match option prefix
	// only when the focused element may be a <select>.
	if maybeSelect {
		if handled, err := h.trySelectActiveOptionByPrefix(ctx, text); err == nil && handled {
			return nil
		}
	}
	delay := hostcore.TypingChunkDelay(speed)
	if isShortPrintableASCII(text) {
		if delay == 0 {
			calls := make([]cdpBatchCall, 0, len(text)*2)
			for i := 0; i < len(text); i++ {
				ch := string(text[i])
				domKey, domCode, vk := mapCDPKey(ch)
				modMask := 0
				if isShiftedASCII(rune(text[i])) {
					modMask = 8
				}
				calls = append(calls,
					cdpBatchCall{
						method: "Input.dispatchKeyEvent",
						params: map[string]any{
							"type":                  "keyDown",
							"key":                   domKey,
							"code":                  domCode,
							"windowsVirtualKeyCode": vk,
							"modifiers":             modMask,
							"text":                  ch,
							"unmodifiedText":        ch,
						},
					},
					cdpBatchCall{
						method: "Input.dispatchKeyEvent",
						params: map[string]any{
							"type":                  "keyUp",
							"key":                   domKey,
							"code":                  domCode,
							"windowsVirtualKeyCode": vk,
							"modifiers":             modMask,
						},
					},
				)
			}
			return h.pipelineCDPCalls(ctx, calls)
		}
		for i := 0; i < len(text); i++ {
			if err := ctx.Err(); err != nil {
				return err
			}
			ch := string(text[i])
			domKey, domCode, vk := mapCDPKey(ch)
			modMask := 0
			if isShiftedASCII(rune(text[i])) {
				modMask = 8
			}
			down := map[string]any{
				"type":                  "keyDown",
				"key":                   domKey,
				"code":                  domCode,
				"windowsVirtualKeyCode": vk,
				"modifiers":             modMask,
				"text":                  ch,
				"unmodifiedText":        ch,
			}
			if _, err := h.callCDP(ctx, "Input.dispatchKeyEvent", down); err != nil {
				return err
			}
			up := map[string]any{
				"type":                  "keyUp",
				"key":                   domKey,
				"code":                  domCode,
				"windowsVirtualKeyCode": vk,
				"modifiers":             modMask,
			}
			if _, err := h.callCDP(ctx, "Input.dispatchKeyEvent", up); err != nil {
				return err
			}
			if delay > 0 && (i+1)%16 == 0 && i+1 < len(text) {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(delay):
				}
			}
		}
		return nil
	}
	chunks := []string{text}
	if delay > 0 {
		chunks = hostcore.ChunkTextRunes(text, 16)
	}
	for i, chunk := range chunks {
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, err := h.callCDP(ctx, "Input.insertText", map[string]any{"text": chunk}); err != nil {
			return err
		}
		if delay > 0 && i+1 < len(chunks) {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(delay):
			}
		}
	}
	return nil
}

func (h *Host) freshestClipFrame(ctx context.Context) []byte {
	if conn, _ := h.getCDPConn(); conn != nil {
		if b, err := h.CaptureJPEG(ctx, defaultJPEGQuality); err == nil && len(b) > 0 {
			h.runtime().SeedLastFrame(b)
			return b
		}
	}
	return h.runtime().LastFrame()
}

func (h *Host) dispatchCaptureClip(ctx context.Context, args map[string]any) (string, string, error) {
	return hostcore.ExecuteCaptureClip(ctx, args, h.cfg.ClipDir, h.freshestClipFrame)
}

func (h *Host) scaleCoord(normX, normY int) (float64, float64) {
	px, py := hostcore.ScaleNorm(normX, normY, h.cfg.Width, h.cfg.Height)
	return float64(px), float64(py)
}

func (h *Host) moveMouseSmooth(ctx context.Context, normX, normY int, speed protocol.ActionSpeed) error {
	px1, py1 := hostcore.ScaleNorm(normX, normY, h.cfg.Width, h.cfg.Height)
	headless := h.cfg.Headless == nil || *h.cfg.Headless
	if headless {
		if err := h.dispatchMouse(ctx, "mouseMoved", float64(px1), float64(py1), "none", 0, 0); err != nil {
			return err
		}
		h.mu.Lock()
		h.cursorX = float64(px1)
		h.cursorY = float64(py1)
		h.mu.Unlock()
		return nil
	}
	h.mu.Lock()
	from := hostcore.Point{X: int(math.Round(h.cursorX)), Y: int(math.Round(h.cursorY))}
	h.mu.Unlock()

	pts, delay := hostcore.BezierPath(from, hostcore.Point{X: px1, Y: py1}, speed)
	for i, pt := range pts {
		if err := h.dispatchMouse(ctx, "mouseMoved", float64(pt.X), float64(pt.Y), "none", 0, 0); err != nil {
			return err
		}
		if delay > 0 && i+1 < len(pts) {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(delay):
			}
		}
	}

	h.mu.Lock()
	h.cursorX = float64(px1)
	h.cursorY = float64(py1)
	h.mu.Unlock()
	return nil
}

func (h *Host) dragMouseSmooth(ctx context.Context, x0, y0, x1, y1 float64, speed protocol.ActionSpeed) error {
	return h.dragMouseSmoothSteps(ctx, x0, y0, x1, y1, speed, 10)
}

func (h *Host) dragMouseSmoothSteps(ctx context.Context, x0, y0, x1, y1 float64, speed protocol.ActionSpeed, dragSteps int) error {
	if dragSteps < 1 {
		dragSteps = 1
	}
	var stepDelay time.Duration
	if speed == protocol.ActionSpeedDeliberate {
		stepDelay = 10 * time.Millisecond
	}
	if speed != protocol.ActionSpeedDeliberate {
		// Each awaited move costs a display frame. Wait on up to three groups instead of
		// every individual move; the page still receives every move.
		groups := min(3, dragSteps)
		calls := make([]cdpBatchCall, 0, dragSteps)
		for i := 1; i <= dragSteps; i++ {
			t := float64(i) / float64(dragSteps)
			u := t * t * (3 - 2*t)
			calls = append(calls, cdpBatchCall{method: "Input.dispatchMouseEvent", params: map[string]any{
				"type":       "mouseMoved",
				"x":          x0 + (x1-x0)*u,
				"y":          y0 + (y1-y0)*u,
				"button":     "left",
				"buttons":    1,
				"clickCount": 0,
			}})
		}
		for g := 0; g < groups; g++ {
			if err := h.pipelineCDPCalls(ctx, calls[g*dragSteps/groups:(g+1)*dragSteps/groups]); err != nil {
				return err
			}
		}
		h.mu.Lock()
		h.cursorX, h.cursorY = x1, y1
		h.mu.Unlock()
		return nil
	}
	for i := 1; i <= dragSteps; i++ {
		t := float64(i) / float64(dragSteps)
		u := t * t * (3 - 2*t)
		mx := x0 + (x1-x0)*u
		my := y0 + (y1-y0)*u
		if i == dragSteps {
			mx, my = x1, y1
		}
		if err := h.dispatchMouse(ctx, "mouseMoved", mx, my, "left", 1, 0); err != nil {
			return err
		}
		if stepDelay > 0 && i < dragSteps {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(stepDelay):
			}
		}
	}
	h.mu.Lock()
	h.cursorX = x1
	h.cursorY = y1
	h.mu.Unlock()
	return nil
}

func (h *Host) dispatchMouse(
	ctx context.Context,
	eventType string,
	x, y float64,
	button string,
	buttons, clickCount int,
) error {
	params := map[string]any{
		"type":       eventType,
		"x":          x,
		"y":          y,
		"button":     button,
		"buttons":    buttons,
		"clickCount": clickCount,
	}
	_, err := h.callCDP(ctx, "Input.dispatchMouseEvent", params)
	return err
}

// dispatchMouseClick presses and always releases the mouse button using a
// background context so cancellation cannot leave a button stuck down.
func (h *Host) dispatchMouseClick(ctx context.Context, px, py float64, button string, buttons, clickNum int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	released := false
	release := func() error {
		if released {
			return nil
		}
		released = true
		relCtx, relCancel := context.WithTimeout(context.Background(), time.Second)
		defer relCancel()
		return h.dispatchMouse(relCtx, "mouseReleased", px, py, button, 0, clickNum)
	}
	pressErr := h.dispatchMouse(ctx, "mousePressed", px, py, button, buttons, clickNum)
	if pressErr != nil && !errors.Is(pressErr, context.Canceled) && !errors.Is(pressErr, context.DeadlineExceeded) {
		return pressErr
	}
	defer func() { _ = release() }()
	relErr := release()
	if pressErr != nil {
		return pressErr
	}
	return relErr
}

// cdpEditingCommands maps primary editing shortcuts (Cmd/Ctrl + A/C/X/V/Z/Shift+Z/Y)
// to Blink CDP Input.dispatchKeyEvent editing command names so macOS/headless Chrome
// executes SelectAll, Undo, Redo, Copy, Cut, and Paste reliably.
func cdpEditingCommands(domKey string, modMask int) []string {
	hasPrimary := (modMask&2) != 0 || (modMask&4) != 0 // Ctrl or Cmd/Meta
	hasAlt := (modMask & 1) != 0
	if !hasPrimary || hasAlt {
		return nil
	}
	hasShift := (modMask & 8) != 0
	switch strings.ToLower(strings.TrimSpace(domKey)) {
	case "a":
		if !hasShift {
			return []string{"selectAll"}
		}
	case "c":
		if !hasShift {
			return []string{"copy"}
		}
	case "x":
		if !hasShift {
			return []string{"cut"}
		}
	case "v":
		if !hasShift {
			return []string{"paste"}
		}
	case "z":
		if hasShift {
			return []string{"redo"}
		}
		return []string{"undo"}
	case "y":
		if !hasShift {
			return []string{"redo"}
		}
	}
	return nil
}

const selectAllActiveElementExpr = `(() => {
	const el = document.activeElement;
	if (!el) return false;
	const tag = (el.tagName || '').toUpperCase();
	if (tag === 'INPUT' || tag === 'TEXTAREA') {
		try {
			if (typeof el.select === 'function') { el.select(); }
		} catch (_) {}
		try {
			const len = (el.value || '').length;
			if (len > 0 && typeof el.setSelectionRange === 'function') {
				el.setSelectionRange(0, len);
			}
		} catch (_) {
			// <input type="number"> throws on setSelectionRange; el.select() already selected digits.
		}
		return true;
	}
	try {
		const sel = window.getSelection ? window.getSelection() : null;
		if (!sel || sel.isCollapsed) {
			if (typeof document.execCommand === 'function') {
				document.execCommand('selectAll', false, null);
			}
		}
	} catch (_) {}
	return true;
})()`

// browserHistoryDirection returns -1 for standard browser back hotkeys
// (alt+arrowleft, cmd+arrowleft, cmd+[), +1 for forward hotkeys
// (alt+arrowright, cmd+arrowright, cmd+]), and 0 otherwise.
func browserHistoryDirection(domKey string, modMask int) int {
	switch modMask {
	case 1: // Alt/Option only
		switch domKey {
		case "ArrowLeft":
			return -1
		case "ArrowRight":
			return 1
		}
	case 4: // Cmd/Meta only
		switch domKey {
		case "ArrowLeft", "[":
			return -1
		case "ArrowRight", "]":
			return 1
		}
	}
	return 0
}

func (h *Host) navigateHistory(ctx context.Context, delta int) error {
	if res, err := h.callCDP(ctx, "Page.getNavigationHistory", nil); err == nil {
		var hist struct {
			CurrentIndex int `json:"currentIndex"`
			Entries      []struct {
				ID  int    `json:"id"`
				URL string `json:"url"`
			} `json:"entries"`
		}
		if json.Unmarshal(res, &hist) == nil && len(hist.Entries) > 0 {
			targetIdx := hist.CurrentIndex + delta
			if targetIdx < 0 || targetIdx >= len(hist.Entries) {
				return nil
			}
			prevURL := ""
			if hist.CurrentIndex >= 0 && hist.CurrentIndex < len(hist.Entries) {
				prevURL = hist.Entries[hist.CurrentIndex].URL
			}
			targetEntry := hist.Entries[targetIdx]
			if _, navErr := h.callCDP(ctx, "Page.navigateToHistoryEntry", map[string]any{
				"entryId": targetEntry.ID,
			}); navErr == nil {
				h.waitForHistoryNavigation(ctx, prevURL, targetEntry.URL)
				return nil
			}
		}
	}
	// Fallback to DOM history API when CDP navigation history calls are unavailable.
	expr := "window.history.forward(); true"
	if delta < 0 {
		expr = "window.history.back(); true"
	}
	_, err := h.Eval(ctx, expr)
	return err
}

func (h *Host) waitForHistoryNavigation(ctx context.Context, prevURL, targetURL string) {
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		val, err := h.Eval(ctx, `({href: window.location.href, ready: document.readyState})`)
		if err == nil {
			if m, ok := val.(map[string]any); ok {
				href, _ := m["href"].(string)
				ready, _ := m["ready"].(string)
				if ready == "complete" && (targetURL == "" || href == targetURL || (prevURL != "" && href != prevURL)) {
					return
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(40 * time.Millisecond):
		}
	}
}

func (h *Host) dispatchKeyCombo(ctx context.Context, key string, modifiers []string) error {
	modMask := 0
	for _, m := range modifiers {
		switch strings.ToLower(strings.TrimSpace(m)) {
		case "alt", "opt", "option":
			modMask |= 1
		case "ctrl", "control":
			modMask |= 2
		case "cmd", "command", "meta", "super":
			modMask |= 4
		case "shift":
			modMask |= 8
		}
	}

	domKey, domCode, vk := mapCDPKey(key)
	if dir := browserHistoryDirection(domKey, modMask); dir != 0 {
		return h.navigateHistory(ctx, dir)
	}
	commands := cdpEditingCommands(domKey, modMask)
	downType := "keyDown"
	if len(commands) > 0 {
		downType = "rawKeyDown"
	}
	down := map[string]any{
		"type":                  downType,
		"key":                   domKey,
		"code":                  domCode,
		"windowsVirtualKeyCode": vk,
		"modifiers":             modMask,
	}
	if len(commands) > 0 {
		down["commands"] = commands
	} else if (modMask &^ 8) == 0 {
		// Only attach printable text when no Ctrl, Meta, or Alt modifier is held.
		if len(domKey) == 1 {
			down["text"] = domKey
			down["unmodifiedText"] = domKey
		} else if domKey == "Enter" {
			down["text"] = "\r"
			down["unmodifiedText"] = "\r"
		}
	}
	// On headless macOS Chromium, ArrowDown/ArrowUp on a focused native <select>
	// attempts to open an offscreen Cocoa popup menu without moving selectedIndex.
	// Snapshot selectedIndex before dispatching so we can step it if Blink leaves it unchanged.
	var selectBefore int
	checkSelectStep := modMask == 0 && (domKey == "ArrowDown" || domKey == "ArrowUp")
	if checkSelectStep {
		selectBefore = h.activeSelectIndex(ctx)
	}
	if _, err := h.callCDP(ctx, "Input.dispatchKeyEvent", down); err != nil {
		return err
	}
	up := map[string]any{
		"type":                  "keyUp",
		"key":                   domKey,
		"code":                  domCode,
		"windowsVirtualKeyCode": vk,
		"modifiers":             modMask,
	}
	if _, err := h.callCDP(ctx, "Input.dispatchKeyEvent", up); err != nil {
		return err
	}
	if checkSelectStep && selectBefore >= 0 {
		delta := 1
		if domKey == "ArrowUp" {
			delta = -1
		}
		h.stepActiveSelectIfUnchanged(ctx, selectBefore, delta)
	}
	if len(commands) == 1 && commands[0] == "selectAll" {
		// Ensure <input type="number">, <textarea>, and contentEditable reliably select
		// all contents even in headless Blink where rawKeyDown selectAll can miss number inputs.
		_, _ = h.callCDP(ctx, "Runtime.evaluate", map[string]any{
			"expression":    selectAllActiveElementExpr,
			"returnByValue": true,
		})
	}
	return nil
}

func (h *Host) activeSelectIndex(ctx context.Context) int {
	val, err := h.Eval(ctx, `(() => {
		const el = document.activeElement;
		if (!el || (el.tagName || '').toUpperCase() !== 'SELECT') return -1;
		return typeof el.selectedIndex === 'number' ? el.selectedIndex : -1;
	})()`)
	if err != nil {
		return -1
	}
	if f, ok := val.(float64); ok {
		return int(f)
	}
	return -1
}

func (h *Host) stepActiveSelectIfUnchanged(ctx context.Context, beforeIdx, delta int) {
	expr := fmt.Sprintf(`(() => {
		const el = document.activeElement;
		if (!el || (el.tagName || '').toUpperCase() !== 'SELECT') return false;
		if (el.selectedIndex !== %d) return false;
		const next = Math.max(0, Math.min((el.options ? el.options.length : 1) - 1, el.selectedIndex + (%d)));
		if (next === el.selectedIndex) return false;
		el.selectedIndex = next;
		el.dispatchEvent(new Event('input', { bubbles: true }));
		el.dispatchEvent(new Event('change', { bubbles: true }));
		return true;
	})()`, beforeIdx, delta)
	_, _ = h.Eval(ctx, expr)
}

func (h *Host) trySelectActiveOptionByPrefix(ctx context.Context, text string) (bool, error) {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return false, nil
	}
	encoded, err := json.Marshal(strings.ToLower(trimmed))
	if err != nil {
		return false, err
	}
	expr := fmt.Sprintf(`(() => {
		const el = document.activeElement;
		if (!el || (el.tagName || '').toUpperCase() !== 'SELECT') return false;
		const needle = %s;
		const opts = Array.from(el.options || []);
		let idx = opts.findIndex(o => (o.textContent || o.value || '').trim().toLowerCase() === needle);
		if (idx < 0) idx = opts.findIndex(o => (o.textContent || o.value || '').trim().toLowerCase().startsWith(needle));
		if (idx < 0) idx = opts.findIndex(o => (o.textContent || o.value || '').trim().toLowerCase().includes(needle));
		if (idx < 0) return false;
		if (el.selectedIndex !== idx) {
			el.selectedIndex = idx;
			el.dispatchEvent(new Event('input', { bubbles: true }));
			el.dispatchEvent(new Event('change', { bubbles: true }));
		}
		return true;
	})()`, string(encoded))
	val, err := h.Eval(ctx, expr)
	if err != nil {
		return false, err
	}
	b, _ := val.(bool)
	return b, nil
}

func mapCDPKey(k string) (key, code string, vk int) {
	if k == " " {
		return " ", "Space", 32
	}
	switch strings.ToLower(strings.TrimSpace(k)) {
	case "enter", "return":
		return "Enter", "Enter", 13
	case "tab":
		return "Tab", "Tab", 9
	case "esc", "escape":
		return "Escape", "Escape", 27
	case "backspace":
		return "Backspace", "Backspace", 8
	case "delete", "del":
		return "Delete", "Delete", 46
	case "insert", "ins":
		return "Insert", "Insert", 45
	case "space":
		return " ", "Space", 32
	case "home":
		return "Home", "Home", 36
	case "end":
		return "End", "End", 35
	case "pageup", "page_up", "pgup":
		return "PageUp", "PageUp", 33
	case "pagedown", "page_down", "pgdn":
		return "PageDown", "PageDown", 34
	case "up", "arrowup":
		return "ArrowUp", "ArrowUp", 38
	case "down", "arrowdown":
		return "ArrowDown", "ArrowDown", 40
	case "left", "arrowleft":
		return "ArrowLeft", "ArrowLeft", 37
	case "right", "arrowright":
		return "ArrowRight", "ArrowRight", 39
	case "f1":
		return "F1", "F1", 112
	case "f2":
		return "F2", "F2", 113
	case "f3":
		return "F3", "F3", 114
	case "f4":
		return "F4", "F4", 115
	case "f5":
		return "F5", "F5", 116
	case "f6":
		return "F6", "F6", 117
	case "f7":
		return "F7", "F7", 118
	case "f8":
		return "F8", "F8", 119
	case "f9":
		return "F9", "F9", 120
	case "f10":
		return "F10", "F10", 121
	case "f11":
		return "F11", "F11", 122
	case "f12":
		return "F12", "F12", 123
	case "=", "equal":
		return "=", "Equal", 187
	case "+", "plus":
		return "+", "Equal", 187
	case "-", "minus":
		return "-", "Minus", 189
	case "_":
		return "_", "Minus", 189
	case "[", "bracketleft":
		return "[", "BracketLeft", 219
	case "{":
		return "{", "BracketLeft", 219
	case "]", "bracketright":
		return "]", "BracketRight", 221
	case "}":
		return "}", "BracketRight", 221
	case "\\", "backslash":
		return "\\", "Backslash", 220
	case "|":
		return "|", "Backslash", 220
	case ";", "semicolon":
		return ";", "Semicolon", 186
	case ":":
		return ":", "Semicolon", 186
	case "'", "quote":
		return "'", "Quote", 222
	case "\"":
		return "\"", "Quote", 222
	case ",", "comma":
		return ",", "Comma", 188
	case "<":
		return "<", "Comma", 188
	case ".", "period":
		return ".", "Period", 190
	case ">":
		return ">", "Period", 190
	case "/", "slash":
		return "/", "Slash", 191
	case "?":
		return "?", "Slash", 191
	case "`", "backquote":
		return "`", "Backquote", 192
	case "~":
		return "~", "Backquote", 192
	case "!":
		return "!", "Digit1", 49
	case "@":
		return "@", "Digit2", 50
	case "#":
		return "#", "Digit3", 51
	case "$":
		return "$", "Digit4", 52
	case "%":
		return "%", "Digit5", 53
	case "^":
		return "^", "Digit6", 54
	case "&":
		return "&", "Digit7", 55
	case "*":
		return "*", "Digit8", 56
	case "(":
		return "(", "Digit9", 57
	case ")":
		return ")", "Digit0", 48
	default:
		if len(k) == 1 {
			r := strings.ToUpper(k)[0]
			if r >= 'A' && r <= 'Z' {
				return k, "Key" + string(r), int(r)
			}
			if r >= '0' && r <= '9' {
				return k, "Digit" + string(r), int(r)
			}
		}
		return k, k, 0
	}
}

func argInt(args map[string]any, key string) (int, bool) {
	v, ok := args[key]
	if !ok || v == nil {
		return 0, false
	}
	switch n := v.(type) {
	case float64:
		return int(math.Round(n)), true
	case int:
		return n, true
	case int64:
		return int(n), true
	case string:
		if i, err := strconv.Atoi(n); err == nil {
			return i, true
		}
	}
	return 0, false
}

func argStringSlice(args map[string]any, key string) []string {
	v, ok := args[key]
	if !ok || v == nil {
		return nil
	}
	switch s := v.(type) {
	case []string:
		return s
	case []any:
		out := make([]string, 0, len(s))
		for _, item := range s {
			if str, ok := item.(string); ok && str != "" {
				out = append(out, str)
			}
		}
		return out
	}
	return nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}
