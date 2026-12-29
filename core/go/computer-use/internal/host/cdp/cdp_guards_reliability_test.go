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
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
)

// Bug 1: An unrelated in-process child iframe (e.g. hidden about:blank) must not
// shadow an OOPIF cross-origin password input or defeat fail-closed SecureInput.
func TestCDPPierceCrossOriginFrameIgnoresUnrelatedChildIframe(t *testing.T) {
	t.Parallel()

	var (
		mu   sync.Mutex
		mode = "oopif_pw" // "oopif_pw" | "unrelated_oopif_fail_closed"
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = c.CloseNow() }()
		ctx := r.Context()
		for {
			_, data, err := c.Read(ctx)
			if err != nil {
				return
			}
			var req struct {
				ID        int64          `json:"id"`
				SessionID string         `json:"sessionId"`
				Method    string         `json:"method"`
				Params    map[string]any `json:"params"`
			}
			if json.Unmarshal(data, &req) != nil {
				continue
			}
			mu.Lock()
			curMode := mode
			mu.Unlock()

			switch req.Method {
			case "Runtime.evaluate":
				ctxID, _ := req.Params["contextId"].(float64)
				if ctxID == 77 {
					// Unrelated hidden about:blank child iframe: unfocused BODY.
					_ = writeJSON(ctx, c, map[string]any{
						"id": req.ID,
						"result": map[string]any{
							"result": map[string]any{
								"value": map[string]any{
									"tag":       "BODY",
									"has_focus": false,
								},
							},
						},
					})
					continue
				}
				if req.SessionID == "oopif-pw-sess" {
					_ = writeJSON(ctx, c, map[string]any{
						"id": req.ID,
						"result": map[string]any{
							"result": map[string]any{
								"value": map[string]any{
									"tag":        "INPUT",
									"input_type": "password",
									"id":         "vault-pw",
									"aria_label": "Vault Password",
									"has_focus":  true,
								},
							},
						},
					})
					continue
				}
				if req.SessionID == "oopif-ads-sess" {
					_ = writeJSON(ctx, c, map[string]any{
						"id": req.ID,
						"result": map[string]any{
							"result": map[string]any{
								"value": map[string]any{
									"tag":       "BODY",
									"has_focus": false,
								},
							},
						},
					})
					continue
				}
				// Top-level focus/hit is on the cross-origin login OOPIF.
				_ = writeJSON(ctx, c, map[string]any{
					"id": req.ID,
					"result": map[string]any{
						"result": map[string]any{
							"value": map[string]any{
								"tag":                "IFRAME",
								"id":                 "login-frame",
								"cross_origin_frame": true,
								"frame_url":          "http://origin-b.test/login",
								"frame_local_x":      30.0,
								"frame_local_y":      15.0,
							},
						},
					},
				})
			case "Page.getFrameTree":
				_ = writeJSON(ctx, c, map[string]any{
					"id": req.ID,
					"result": map[string]any{
						"frameTree": map[string]any{
							"frame": map[string]any{"id": "root", "url": "http://origin-a.test/"},
							"childFrames": []map[string]any{
								{
									"frame": map[string]any{
										"id":       "unrelated-blank",
										"parentId": "root",
										"url":      "about:blank",
									},
								},
							},
						},
					},
				})
			case "Page.createIsolatedWorld":
				_ = writeJSON(ctx, c, map[string]any{
					"id":     req.ID,
					"result": map[string]any{"executionContextId": 77},
				})
			case "Target.getTargets":
				if curMode == "unrelated_oopif_fail_closed" {
					_ = writeJSON(ctx, c, map[string]any{
						"id": req.ID,
						"result": map[string]any{
							"targetInfos": []map[string]any{
								{"targetId": "tgt-ads", "type": "iframe", "url": "http://ads.test/pixel"},
							},
						},
					})
					continue
				}
				_ = writeJSON(ctx, c, map[string]any{
					"id": req.ID,
					"result": map[string]any{
						"targetInfos": []map[string]any{
							{"targetId": "tgt-login", "type": "iframe", "url": "http://origin-b.test/login"},
						},
					},
				})
			case "Target.attachToTarget":
				tid, _ := req.Params["targetId"].(string)
				sid := "oopif-pw-sess"
				if tid == "tgt-ads" {
					sid = "oopif-ads-sess"
				}
				_ = writeJSON(ctx, c, map[string]any{
					"id":     req.ID,
					"result": map[string]any{"sessionId": sid},
				})
			default:
				_ = writeJSON(ctx, c, map[string]any{"id": req.ID, "result": map[string]any{}})
			}
		}
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	h := &Host{
		cfg:       Config{Width: 640, Height: 360},
		cdpConn:   conn,
		cdpDone:   make(chan struct{}),
		cdpStopCh: make(chan struct{}),
	}
	go h.cdpReadLoopFor(conn, h.cdpDone)
	defer func() { _ = h.Close() }()

	// 1. Focused OOPIF password must be pierced despite unrelated in-process about:blank iframe.
	ax, err := h.InspectFocusedElement(ctx)
	if err != nil {
		t.Fatalf("InspectFocusedElement: %v", err)
	}
	if ax.Role != "AXSecureTextField" || !ax.SecureInput {
		t.Fatalf("InspectFocusedElement = %+v, want AXSecureTextField + SecureInput=true", ax)
	}

	// 2. type_text must be blocked when focus is inside that OOPIF password field.
	_, err = h.ExecuteAction(ctx, protocol.ActionCommand{
		ID:   "type-oopif-pw",
		Kind: protocol.ActionTypeText,
		Args: map[string]any{"text": "secret"},
	})
	if err == nil || !strings.Contains(err.Error(), "blocked:") {
		t.Fatalf("expected type_text to be blocked in OOPIF password, got err=%v", err)
	}

	// 3. Hit-testing at point must also skip the unrelated about:blank iframe and pierce the OOPIF.
	axAt, err := h.InspectElementAt(ctx, 100, 100)
	if err != nil {
		t.Fatalf("InspectElementAt: %v", err)
	}
	if axAt.Role != "AXSecureTextField" || !axAt.SecureInput {
		t.Fatalf("InspectElementAt = %+v, want AXSecureTextField + SecureInput=true", axAt)
	}

	// 4. When no matching or focused OOPIF is found, fail closed to CrossOriginFrame (SecureInput=true).
	mu.Lock()
	mode = "unrelated_oopif_fail_closed"
	mu.Unlock()
	axFailClosed, err := h.InspectFocusedElement(ctx)
	if err != nil {
		t.Fatalf("InspectFocusedElement fail-closed: %v", err)
	}
	if !axFailClosed.SecureInput || !axFailClosed.Element.CrossOriginFrame {
		t.Fatalf("expected fail-closed CrossOriginFrame SecureInput=true, got %+v", axFailClosed)
	}
}

// Bug 2: browser_act press_check must treat cross-origin IFRAME/FRAME as sensitive
// and never dispatch Input.dispatchKeyEvent when press_check rejects it.
func TestBrowserActPressCheckCrossOriginIframeGuardUnit(t *testing.T) {
	t.Parallel()

	var (
		mu             sync.Mutex
		sawIframeGuard bool
		keyDispatches  int
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/json/version" {
			_ = json.NewEncoder(w).Encode(map[string]string{
				"webSocketDebuggerUrl": "ws" + strings.TrimPrefix(r.Host, "") + "/devtools/browser/press-mock",
			})
			return
		}
		if r.URL.Path == "/devtools/browser/press-mock" {
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer func() { _ = conn.Close(websocket.StatusNormalClosure, "") }()
			for {
				_, data, err := conn.Read(r.Context())
				if err != nil {
					return
				}
				var req struct {
					ID        int64          `json:"id"`
					SessionID string         `json:"sessionId"`
					Method    string         `json:"method"`
					Params    map[string]any `json:"params"`
				}
				if json.Unmarshal(data, &req) != nil {
					continue
				}
				var result any
				switch req.Method {
				case "Target.getTargets":
					result = map[string]any{
						"targetInfos": []map[string]any{
							{"targetId": "tab-1", "type": "page", "title": "Pay", "url": "http://pay.test/"},
						},
					}
				case "Target.attachToTarget":
					result = map[string]any{"sessionId": "sess-1"}
				case "Target.detachFromTarget":
					result = map[string]any{}
				case "Input.dispatchKeyEvent":
					mu.Lock()
					keyDispatches++
					mu.Unlock()
					result = map[string]any{}
				case "Runtime.evaluate":
					expr, _ := req.Params["expression"].(string)
					switch {
					case strings.Contains(expr, `"op":"press_check"`):
						if strings.Contains(expr, "tag === 'iframe' || tag === 'frame'") &&
							strings.Contains(expr, "!n.contentDocument") {
							mu.Lock()
							sawIframeGuard = true
							mu.Unlock()
						}
						result = map[string]any{
							"result": map[string]any{
								"value": `{"ok":false,"error":"protected password or payment field cannot receive key presses automatically: iframe"}`,
							},
						}
					case strings.Contains(expr, "document.visibilityState"):
						result = map[string]any{"result": map[string]any{"value": "visible"}}
					case strings.Contains(expr, "location.href") && strings.Contains(expr, "document.title"):
						result = map[string]any{"result": map[string]any{"value": `{"url":"http://pay.test/","title":"Pay","text":""}`}}
					default:
						result = map[string]any{"result": map[string]any{"value": "[]"}}
					}
				default:
					result = map[string]any{}
				}
				_ = writeJSON(r.Context(), conn, map[string]any{"id": req.ID, "result": result})
			}
		}
	}))
	defer srv.Close()

	ai, err := NewAttachedInspector("ws" + strings.TrimPrefix(srv.URL, "http") + "/devtools/browser/press-mock")
	if err != nil {
		t.Fatalf("NewAttachedInspector: %v", err)
	}
	defer func() { _ = ai.Close() }()

	res, err := ai.ExecuteDOMBatch(context.Background(), 0, []BrowserActOp{
		{Op: "press", Value: "4"},
	})
	if err != nil {
		t.Fatalf("ExecuteDOMBatch unexpected transport error: %v", err)
	}
	if res.OK || len(res.Steps) != 1 || !strings.Contains(res.Steps[0].Error, "protected password or payment field") {
		t.Fatalf("expected press to be blocked on cross-origin iframe, got res=%+v", res)
	}
	mu.Lock()
	defer mu.Unlock()
	if !sawIframeGuard {
		t.Fatal("press_check JS missing fail-closed cross-origin iframe contentDocument guard")
	}
	if keyDispatches != 0 {
		t.Fatalf("Input.dispatchKeyEvent must not be sent after blocked press_check, got %d", keyDispatches)
	}
}

// Bug 4: Page.javascriptDialogOpening events must be handled asynchronously without
// deadlocking cdpReadLoopFor: accept=false for alert/confirm/prompt, accept=true for beforeunload.
func TestCDPAutoHandlesJSDialogsWithoutDeadlock(t *testing.T) {
	t.Parallel()

	type handledDialog struct {
		dialogType string
		accept     bool
	}
	var (
		mu          sync.Mutex
		handled     []handledDialog
		pendingType string
		dialogDone  = make(chan bool, 4)
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = c.CloseNow() }()
		ctx := r.Context()

		var blockedEvalID int64
		for {
			_, data, err := c.Read(ctx)
			if err != nil {
				return
			}
			var req struct {
				ID     int64          `json:"id"`
				Method string         `json:"method"`
				Params map[string]any `json:"params"`
			}
			if json.Unmarshal(data, &req) != nil {
				continue
			}
			switch req.Method {
			case "Runtime.evaluate":
				expr, _ := req.Params["expression"].(string)
				// Simulate Chrome blocking Runtime.evaluate until Page.handleJavaScriptDialog arrives.
				blockedEvalID = req.ID
				mu.Lock()
				pendingType = expr
				mu.Unlock()
				_ = writeJSON(ctx, c, map[string]any{
					"method": "Page.javascriptDialogOpening",
					"params": map[string]any{
						"url":     "http://dialog.test/",
						"message": "Dialog for " + expr,
						"type":    expr,
					},
				})
			case "Page.handleJavaScriptDialog":
				accept, _ := req.Params["accept"].(bool)
				mu.Lock()
				dt := pendingType
				handled = append(handled, handledDialog{dialogType: dt, accept: accept})
				mu.Unlock()
				_ = writeJSON(ctx, c, map[string]any{"id": req.ID, "result": map[string]any{}})
				if blockedEvalID != 0 {
					_ = writeJSON(ctx, c, map[string]any{
						"id":     blockedEvalID,
						"result": map[string]any{"result": map[string]any{"value": "unblocked-" + dt}},
					})
					blockedEvalID = 0
				}
				dialogDone <- accept
			default:
				_ = writeJSON(ctx, c, map[string]any{"id": req.ID, "result": map[string]any{}})
			}
		}
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	h := &Host{
		cfg:       Config{Width: 640, Height: 360},
		cdpConn:   conn,
		cdpDone:   make(chan struct{}),
		cdpStopCh: make(chan struct{}),
	}
	go h.cdpReadLoopFor(conn, h.cdpDone)
	defer func() { _ = h.Close() }()

	cases := []struct {
		typ        string
		wantAccept bool
	}{
		{"alert", false},
		{"confirm", false},
		{"prompt", false},
		{"beforeunload", true},
	}
	for _, tc := range cases {
		val, err := h.Eval(ctx, tc.typ)
		if err != nil {
			t.Fatalf("Eval(%s) wedged or failed: %v", tc.typ, err)
		}
		if val != "unblocked-"+tc.typ {
			t.Fatalf("Eval(%s) = %v, want unblocked-%s", tc.typ, val, tc.typ)
		}
		select {
		case gotAccept := <-dialogDone:
			if gotAccept != tc.wantAccept {
				t.Fatalf("dialog %s: accept=%v, want %v", tc.typ, gotAccept, tc.wantAccept)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("dialog %s: timed out waiting for Page.handleJavaScriptDialog", tc.typ)
		}
		last := h.LastJSDialog()
		if last.Type != tc.typ || last.Accepted != tc.wantAccept || !strings.Contains(last.Message, tc.typ) {
			t.Fatalf("LastJSDialog() = %+v, want type=%s accepted=%v", last, tc.typ, tc.wantAccept)
		}
	}
}

// Bug 5: Opening a new foreground tab (e.g. target=_blank with implicit rel=noopener)
// must switch the CDP host to the active visible tab, while background tabs must not
// hijack the bound visible tab.
func TestCDPTargetBlankSwitchesToNewForegroundTab(t *testing.T) {
	t.Parallel()

	var (
		mu              sync.Mutex
		tab1Vis         = "visible"
		tab2Vis         = "visible"
		listHasTab2     = false
		tab2PageEnabled atomic.Int32
		tab2ViewportSet atomic.Int32
		tab2Discovered  atomic.Int32
		tab1ConnMu      sync.Mutex
		tab1ServerConn  *websocket.Conn
	)

	var srv *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("/json/list", func(w http.ResponseWriter, r *http.Request) {
		wsBase := "ws" + strings.TrimPrefix(srv.URL, "http")
		mu.Lock()
		has2 := listHasTab2
		mu.Unlock()
		targets := []map[string]any{
			{
				"id":                   "tab-1",
				"type":                 "page",
				"title":                "Tab 1",
				"url":                  "http://a.test/",
				"webSocketDebuggerUrl": wsBase + "/devtools/page/tab-1",
			},
		}
		if has2 {
			targets = append([]map[string]any{
				{
					"id":                   "tab-2",
					"type":                 "page",
					"title":                "Tab 2",
					"url":                  "http://b.test/",
					"webSocketDebuggerUrl": wsBase + "/devtools/page/tab-2",
				},
			}, targets...)
		}
		_ = json.NewEncoder(w).Encode(targets)
	})
	mux.HandleFunc("/devtools/page/tab-1", func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = c.CloseNow() }()
		tab1ConnMu.Lock()
		tab1ServerConn = c
		tab1ConnMu.Unlock()
		ctx := r.Context()
		for {
			_, data, err := c.Read(ctx)
			if err != nil {
				return
			}
			var req struct {
				ID        int64          `json:"id"`
				SessionID string         `json:"sessionId"`
				Method    string         `json:"method"`
				Params    map[string]any `json:"params"`
			}
			if json.Unmarshal(data, &req) != nil {
				continue
			}
			switch req.Method {
			case "Target.attachToTarget":
				tid, _ := req.Params["targetId"].(string)
				_ = writeJSON(ctx, c, map[string]any{"id": req.ID, "result": map[string]any{"sessionId": "probe-" + tid}})
			case "Runtime.evaluate":
				expr, _ := req.Params["expression"].(string)
				val := "tab-1"
				if req.SessionID == "probe-tab-2" {
					mu.Lock()
					val = tab2Vis
					mu.Unlock()
				} else if strings.Contains(expr, "visibilityState") {
					mu.Lock()
					val = tab1Vis
					mu.Unlock()
				}
				_ = writeJSON(ctx, c, map[string]any{
					"id":     req.ID,
					"result": map[string]any{"result": map[string]any{"value": val}},
				})
			default:
				_ = writeJSON(ctx, c, map[string]any{"id": req.ID, "result": map[string]any{}})
			}
		}
	})
	mux.HandleFunc("/devtools/page/tab-2", func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = c.CloseNow() }()
		ctx := r.Context()
		for {
			_, data, err := c.Read(ctx)
			if err != nil {
				return
			}
			var req struct {
				ID     int64          `json:"id"`
				Method string         `json:"method"`
				Params map[string]any `json:"params"`
			}
			if json.Unmarshal(data, &req) != nil {
				continue
			}
			switch req.Method {
			case "Page.enable":
				tab2PageEnabled.Add(1)
			case "Target.setDiscoverTargets":
				tab2Discovered.Add(1)
			case "Emulation.setDeviceMetricsOverride":
				tab2ViewportSet.Add(1)
			case "Runtime.evaluate":
				expr, _ := req.Params["expression"].(string)
				val := "tab-2"
				if strings.Contains(expr, "visibilityState") {
					val = "visible"
				}
				_ = writeJSON(ctx, c, map[string]any{
					"id":     req.ID,
					"result": map[string]any{"result": map[string]any{"value": val}},
				})
				continue
			case "Page.captureScreenshot":
				_ = writeJSON(ctx, c, map[string]any{
					"id":     req.ID,
					"result": map[string]any{"data": base64.StdEncoding.EncodeToString([]byte("tab2-shot"))},
				})
				continue
			}
			_ = writeJSON(ctx, c, map[string]any{"id": req.ID, "result": map[string]any{}})
		}
	})
	srv = httptest.NewServer(mux)
	defer srv.Close()

	wsBase := "ws" + strings.TrimPrefix(srv.URL, "http")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn1, _, err := websocket.Dial(ctx, wsBase+"/devtools/page/tab-1", nil)
	if err != nil {
		t.Fatalf("dial tab-1: %v", err)
	}
	h := &Host{
		cfg:          Config{Width: 800, Height: 600},
		client:       srv.Client(),
		cdpBrowserWS: wsBase + "/devtools/browser/test",
		cdpPageWS:    wsBase + "/devtools/page/tab-1",
		cdpConn:      conn1,
		cdpDone:      make(chan struct{}),
		cdpStopCh:    make(chan struct{}),
	}
	go h.cdpReadLoopFor(conn1, h.cdpDone)
	defer func() { _ = h.Close() }()

	// Wait until server accepted tab-1.
	if val, err := h.Eval(ctx, "window.name"); err != nil || val != "tab-1" {
		t.Fatalf("initial Eval = (%v, %v), want tab-1", val, err)
	}

	// 1. Background tab created while tab-1 stays visible -> must NOT switch.
	tab1ConnMu.Lock()
	sc1 := tab1ServerConn
	tab1ConnMu.Unlock()
	_ = writeJSON(ctx, sc1, map[string]any{
		"method": "Target.targetCreated",
		"params": map[string]any{
			"targetInfo": map[string]any{"targetId": "tab-bg", "type": "page", "openerId": "tab-1"},
		},
	})
	time.Sleep(180 * time.Millisecond)
	if val, err := h.Eval(ctx, "window.name"); err != nil || val != "tab-1" {
		t.Fatalf("background tab hijacked host: Eval = (%v, %v), want tab-1", val, err)
	}

	// 2. Foreground target=_blank tab opens (even with empty openerId due to rel=noopener) -> tab-1 becomes hidden.
	mu.Lock()
	tab1Vis = "hidden"
	listHasTab2 = true
	mu.Unlock()
	_ = writeJSON(ctx, sc1, map[string]any{
		"method": "Target.targetCreated",
		"params": map[string]any{
			"targetInfo": map[string]any{"targetId": "tab-2", "type": "page", "openerId": ""},
		},
	})

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		val, err := h.Eval(ctx, "window.name")
		if err == nil && val == "tab-2" {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if val, err := h.Eval(ctx, "window.name"); err != nil || val != "tab-2" {
		t.Fatalf("expected CDP host to switch to tab-2, got (%v, %v)", val, err)
	}
	if tab2PageEnabled.Load() < 1 || tab2Discovered.Load() < 1 || tab2ViewportSet.Load() < 1 {
		t.Fatalf("tab-2 not initialized cleanly: page=%d discover=%d viewport=%d",
			tab2PageEnabled.Load(), tab2Discovered.Load(), tab2ViewportSet.Load())
	}
}

// Blocking 1: When all tabs are hidden (e.g. minimized window) and !forceSwitch,
// syncActivePageTarget must stay on the bound tab instead of bouncing between tabs.
func TestCDPSyncActivePageTargetDoesNotBounceWhenAllTabsHidden(t *testing.T) {
	t.Parallel()

	var tab2Dials atomic.Int32
	var srv *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("/json/list", func(w http.ResponseWriter, r *http.Request) {
		wsBase := "ws" + strings.TrimPrefix(srv.URL, "http")
		_ = json.NewEncoder(w).Encode([]map[string]any{
			{
				"id":                   "tab-2",
				"type":                 "page",
				"title":                "Tab 2",
				"url":                  "http://b.test/",
				"webSocketDebuggerUrl": wsBase + "/devtools/page/tab-2",
			},
			{
				"id":                   "tab-1",
				"type":                 "page",
				"title":                "Tab 1",
				"url":                  "http://a.test/",
				"webSocketDebuggerUrl": wsBase + "/devtools/page/tab-1",
			},
		})
	})
	mux.HandleFunc("/devtools/page/tab-1", func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = c.CloseNow() }()
		ctx := r.Context()
		for {
			_, data, err := c.Read(ctx)
			if err != nil {
				return
			}
			var req struct {
				ID        int64          `json:"id"`
				SessionID string         `json:"sessionId"`
				Method    string         `json:"method"`
				Params    map[string]any `json:"params"`
			}
			if json.Unmarshal(data, &req) != nil {
				continue
			}
			switch req.Method {
			case "Target.attachToTarget":
				_ = writeJSON(ctx, c, map[string]any{"id": req.ID, "result": map[string]any{"sessionId": "probe-tab-2"}})
			case "Runtime.evaluate":
				expr, _ := req.Params["expression"].(string)
				val := "tab-1"
				if strings.Contains(expr, "visibilityState") {
					// Both tab-1 and tab-2 report hidden (minimized window).
					val = "hidden"
				}
				_ = writeJSON(ctx, c, map[string]any{
					"id":     req.ID,
					"result": map[string]any{"result": map[string]any{"value": val}},
				})
			default:
				_ = writeJSON(ctx, c, map[string]any{"id": req.ID, "result": map[string]any{}})
			}
		}
	})
	mux.HandleFunc("/devtools/page/tab-2", func(w http.ResponseWriter, r *http.Request) {
		tab2Dials.Add(1)
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = c.CloseNow() }()
		ctx := r.Context()
		for {
			_, data, err := c.Read(ctx)
			if err != nil {
				return
			}
			var req struct {
				ID     int64  `json:"id"`
				Method string `json:"method"`
			}
			if json.Unmarshal(data, &req) != nil {
				continue
			}
			_ = writeJSON(ctx, c, map[string]any{
				"id":     req.ID,
				"result": map[string]any{"result": map[string]any{"value": "tab-2"}},
			})
		}
	})
	srv = httptest.NewServer(mux)
	defer srv.Close()

	wsBase := "ws" + strings.TrimPrefix(srv.URL, "http")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn1, _, err := websocket.Dial(ctx, wsBase+"/devtools/page/tab-1", nil)
	if err != nil {
		t.Fatalf("dial tab-1: %v", err)
	}
	h := &Host{
		cfg:          Config{Width: 800, Height: 600},
		client:       srv.Client(),
		cdpBrowserWS: wsBase + "/devtools/browser/test",
		cdpPageWS:    wsBase + "/devtools/page/tab-1",
		cdpConn:      conn1,
		cdpDone:      make(chan struct{}),
		cdpStopCh:    make(chan struct{}),
	}
	go h.cdpReadLoopFor(conn1, h.cdpDone)
	defer func() { _ = h.Close() }()

	if err := h.syncActivePageTarget(ctx, "", false); err != nil {
		t.Fatalf("syncActivePageTarget(!forceSwitch): %v", err)
	}
	if tab2Dials.Load() != 0 {
		t.Fatalf("expected no switch when all tabs are hidden, but tab-2 was dialed %d time(s)", tab2Dials.Load())
	}
	if val, err := h.Eval(ctx, "window.name"); err != nil || val != "tab-1" {
		t.Fatalf("expected host to remain on tab-1, got (%v, %v)", val, err)
	}

	// forceSwitch=true (e.g. Target.targetDestroyed) must still fall back to surviving tab-2.
	if err := h.syncActivePageTarget(ctx, "", true); err != nil {
		t.Fatalf("syncActivePageTarget(forceSwitch): %v", err)
	}
	if tab2Dials.Load() != 1 {
		t.Fatalf("expected forceSwitch to dial tab-2 once, got %d", tab2Dials.Load())
	}
}

// Blocking 2: A hung candidate tab (e.g. blocked in alert() on load) must hit the
// 500ms per-probe timeout instead of stalling syncActivePageTarget for the full 5s deadline.
func TestCDPSyncActivePageTargetBoundsHungVisibilityProbe(t *testing.T) {
	t.Parallel()

	var srv *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("/json/list", func(w http.ResponseWriter, r *http.Request) {
		wsBase := "ws" + strings.TrimPrefix(srv.URL, "http")
		_ = json.NewEncoder(w).Encode([]map[string]any{
			{
				"id":                   "tab-hung",
				"type":                 "page",
				"title":                "Hung Tab",
				"url":                  "http://hung.test/",
				"webSocketDebuggerUrl": wsBase + "/devtools/page/tab-hung",
			},
			{
				"id":                   "tab-1",
				"type":                 "page",
				"title":                "Tab 1",
				"url":                  "http://a.test/",
				"webSocketDebuggerUrl": wsBase + "/devtools/page/tab-1",
			},
		})
	})
	mux.HandleFunc("/devtools/page/tab-1", func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = c.CloseNow() }()
		ctx := r.Context()
		for {
			_, data, err := c.Read(ctx)
			if err != nil {
				return
			}
			var req struct {
				ID        int64          `json:"id"`
				SessionID string         `json:"sessionId"`
				Method    string         `json:"method"`
				Params    map[string]any `json:"params"`
			}
			if json.Unmarshal(data, &req) != nil {
				continue
			}
			switch req.Method {
			case "Target.attachToTarget":
				_ = writeJSON(ctx, c, map[string]any{"id": req.ID, "result": map[string]any{"sessionId": "sess-hung"}})
			case "Target.detachFromTarget":
				_ = writeJSON(ctx, c, map[string]any{"id": req.ID, "result": map[string]any{}})
			case "Runtime.evaluate":
				if req.SessionID == "sess-hung" {
					// Simulate a tab wedged by alert() on load: never respond to Runtime.evaluate.
					continue
				}
				_ = writeJSON(ctx, c, map[string]any{
					"id":     req.ID,
					"result": map[string]any{"result": map[string]any{"value": "hidden"}},
				})
			default:
				_ = writeJSON(ctx, c, map[string]any{"id": req.ID, "result": map[string]any{}})
			}
		}
	})
	srv = httptest.NewServer(mux)
	defer srv.Close()

	wsBase := "ws" + strings.TrimPrefix(srv.URL, "http")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn1, _, err := websocket.Dial(ctx, wsBase+"/devtools/page/tab-1", nil)
	if err != nil {
		t.Fatalf("dial tab-1: %v", err)
	}
	h := &Host{
		cfg:          Config{Width: 800, Height: 600},
		client:       srv.Client(),
		cdpBrowserWS: wsBase + "/devtools/browser/test",
		cdpPageWS:    wsBase + "/devtools/page/tab-1",
		cdpConn:      conn1,
		cdpDone:      make(chan struct{}),
		cdpStopCh:    make(chan struct{}),
	}
	go h.cdpReadLoopFor(conn1, h.cdpDone)
	defer func() { _ = h.Close() }()

	start := time.Now()
	if err := h.syncActivePageTarget(ctx, "tab-hung", false); err != nil {
		t.Fatalf("syncActivePageTarget: %v", err)
	}
	elapsed := time.Since(start)
	if elapsed >= 2*time.Second {
		t.Fatalf("hung visibility probe stalled for %v; expected bounded ~500ms timeout", elapsed)
	}
}

// Blocking 3: Unnamed <iframe sandbox srcdoc=...> (empty FrameURL and FrameName)
// must NOT be shadowed in InspectElementAt by an unrelated about:blank child iframe.
func TestCDPInspectElementAtUnnamedSandboxedSrcdocFailsClosed(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = c.CloseNow() }()
		ctx := r.Context()
		for {
			_, data, err := c.Read(ctx)
			if err != nil {
				return
			}
			var req struct {
				ID        int64          `json:"id"`
				SessionID string         `json:"sessionId"`
				Method    string         `json:"method"`
				Params    map[string]any `json:"params"`
			}
			if json.Unmarshal(data, &req) != nil {
				continue
			}
			switch req.Method {
			case "Runtime.evaluate":
				ctxID, _ := req.Params["contextId"].(float64)
				if ctxID == 88 || req.SessionID == "oopif-blank-sess" {
					_ = writeJSON(ctx, c, map[string]any{
						"id": req.ID,
						"result": map[string]any{
							"result": map[string]any{
								"value": map[string]any{"tag": "BODY"},
							},
						},
					})
					continue
				}
				// Top-level hit on unnamed <iframe sandbox srcdoc=...>: empty frame_url and frame_name.
				_ = writeJSON(ctx, c, map[string]any{
					"id": req.ID,
					"result": map[string]any{
						"result": map[string]any{
							"value": map[string]any{
								"tag":                "IFRAME",
								"cross_origin_frame": true,
								"frame_url":          "",
								"frame_name":         "",
								"frame_local_x":      20.0,
								"frame_local_y":      12.0,
							},
						},
					},
				})
			case "Page.getFrameTree":
				_ = writeJSON(ctx, c, map[string]any{
					"id": req.ID,
					"result": map[string]any{
						"frameTree": map[string]any{
							"frame": map[string]any{"id": "root", "url": "http://origin-a.test/"},
							"childFrames": []map[string]any{
								{
									"frame": map[string]any{
										"id":       "unrelated-blank",
										"parentId": "root",
										"url":      "about:blank",
									},
								},
							},
						},
					},
				})
			case "Page.createIsolatedWorld":
				_ = writeJSON(ctx, c, map[string]any{
					"id":     req.ID,
					"result": map[string]any{"executionContextId": 88},
				})
			case "Target.getTargets":
				_ = writeJSON(ctx, c, map[string]any{
					"id": req.ID,
					"result": map[string]any{
						"targetInfos": []map[string]any{
							{"targetId": "tgt-unrelated", "type": "iframe", "url": "about:blank"},
						},
					},
				})
			case "Target.attachToTarget":
				_ = writeJSON(ctx, c, map[string]any{
					"id":     req.ID,
					"result": map[string]any{"sessionId": "oopif-blank-sess"},
				})
			default:
				_ = writeJSON(ctx, c, map[string]any{"id": req.ID, "result": map[string]any{}})
			}
		}
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	h := &Host{
		cfg:       Config{Width: 640, Height: 360},
		cdpConn:   conn,
		cdpDone:   make(chan struct{}),
		cdpStopCh: make(chan struct{}),
	}
	go h.cdpReadLoopFor(conn, h.cdpDone)
	defer func() { _ = h.Close() }()

	ax, err := h.InspectElementAt(ctx, 100, 100)
	if err != nil {
		t.Fatalf("InspectElementAt: %v", err)
	}
	if !ax.SecureInput || !ax.Element.CrossOriginFrame {
		t.Fatalf("expected fail-closed CrossOriginFrame SecureInput=true for unnamed sandbox srcdoc iframe, got %+v", ax)
	}
}

// Slow-loading target=_blank tab: if the new tab's first 2-3 visibility probes time out
// at 500ms while the old tab stays hidden, maybeFollowOpenedTab must keep retrying and
// switch automatically once the new tab reports visible.
func TestCDPMaybeFollowOpenedTabRetriesSlowLoadingTab(t *testing.T) {
	t.Parallel()

	var (
		probeCalls     atomic.Int32
		tab1ConnMu     sync.Mutex
		tab1ServerConn *websocket.Conn
	)

	var srv *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("/json/list", func(w http.ResponseWriter, r *http.Request) {
		wsBase := "ws" + strings.TrimPrefix(srv.URL, "http")
		_ = json.NewEncoder(w).Encode([]map[string]any{
			{
				"id":                   "tab-slow",
				"type":                 "page",
				"title":                "Slow Tab",
				"url":                  "http://slow.test/",
				"webSocketDebuggerUrl": wsBase + "/devtools/page/tab-slow",
			},
			{
				"id":                   "tab-1",
				"type":                 "page",
				"title":                "Tab 1",
				"url":                  "http://a.test/",
				"webSocketDebuggerUrl": wsBase + "/devtools/page/tab-1",
			},
		})
	})
	mux.HandleFunc("/devtools/page/tab-1", func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = c.CloseNow() }()
		tab1ConnMu.Lock()
		tab1ServerConn = c
		tab1ConnMu.Unlock()
		ctx := r.Context()
		for {
			_, data, err := c.Read(ctx)
			if err != nil {
				return
			}
			var req struct {
				ID        int64          `json:"id"`
				SessionID string         `json:"sessionId"`
				Method    string         `json:"method"`
				Params    map[string]any `json:"params"`
			}
			if json.Unmarshal(data, &req) != nil {
				continue
			}
			switch req.Method {
			case "Target.attachToTarget":
				_ = writeJSON(ctx, c, map[string]any{"id": req.ID, "result": map[string]any{"sessionId": "sess-slow"}})
			case "Target.detachFromTarget":
				_ = writeJSON(ctx, c, map[string]any{"id": req.ID, "result": map[string]any{}})
			case "Runtime.evaluate":
				if req.SessionID == "sess-slow" {
					// Ignore the first 3 visibility probes (forcing 500ms probe timeouts),
					// then report visible on the 4th attempt.
					if probeCalls.Add(1) <= 3 {
						continue
					}
					_ = writeJSON(ctx, c, map[string]any{
						"id":     req.ID,
						"result": map[string]any{"result": map[string]any{"value": "visible"}},
					})
					continue
				}
				expr, _ := req.Params["expression"].(string)
				val := "tab-1"
				if strings.Contains(expr, "visibilityState") {
					val = "hidden"
				}
				_ = writeJSON(ctx, c, map[string]any{
					"id":     req.ID,
					"result": map[string]any{"result": map[string]any{"value": val}},
				})
			default:
				_ = writeJSON(ctx, c, map[string]any{"id": req.ID, "result": map[string]any{}})
			}
		}
	})
	mux.HandleFunc("/devtools/page/tab-slow", func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = c.CloseNow() }()
		ctx := r.Context()
		for {
			_, data, err := c.Read(ctx)
			if err != nil {
				return
			}
			var req struct {
				ID     int64  `json:"id"`
				Method string `json:"method"`
			}
			if json.Unmarshal(data, &req) != nil {
				continue
			}
			_ = writeJSON(ctx, c, map[string]any{
				"id":     req.ID,
				"result": map[string]any{"result": map[string]any{"value": "tab-slow"}},
			})
		}
	})
	srv = httptest.NewServer(mux)
	defer srv.Close()

	wsBase := "ws" + strings.TrimPrefix(srv.URL, "http")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn1, _, err := websocket.Dial(ctx, wsBase+"/devtools/page/tab-1", nil)
	if err != nil {
		t.Fatalf("dial tab-1: %v", err)
	}
	h := &Host{
		cfg:          Config{Width: 800, Height: 600},
		client:       srv.Client(),
		cdpBrowserWS: wsBase + "/devtools/browser/test",
		cdpPageWS:    wsBase + "/devtools/page/tab-1",
		cdpConn:      conn1,
		cdpDone:      make(chan struct{}),
		cdpStopCh:    make(chan struct{}),
	}
	go h.cdpReadLoopFor(conn1, h.cdpDone)
	defer func() { _ = h.Close() }()

	if val, err := h.Eval(ctx, "window.name"); err != nil || val != "tab-1" {
		t.Fatalf("initial Eval = (%v, %v), want tab-1", val, err)
	}

	// Emit Target.targetCreated and do NOT perform any further user actions.
	tab1ConnMu.Lock()
	sc1 := tab1ServerConn
	tab1ConnMu.Unlock()
	_ = writeJSON(ctx, sc1, map[string]any{
		"method": "Target.targetCreated",
		"params": map[string]any{
			"targetInfo": map[string]any{"targetId": "tab-slow", "type": "page", "openerId": "tab-1"},
		},
	})

	deadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(deadline) {
		h.cdpConnMu.RLock()
		pageWS := h.cdpPageWS
		h.cdpConnMu.RUnlock()
		if strings.HasSuffix(pageWS, "/devtools/page/tab-slow") {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if val, err := h.Eval(ctx, "window.name"); err != nil || val != "tab-slow" {
		t.Fatalf("expected maybeFollowOpenedTab to retry and switch to tab-slow (probes=%d), got (%v, %v)",
			probeCalls.Load(), val, err)
	}
	if got := probeCalls.Load(); got < 4 {
		t.Fatalf("expected at least 4 visibility probes (3 timeouts + 1 visible), got %d", got)
	}
}

// Real headless Chrome end-to-end verification for Bugs 1, 2, 3, 4, and 5.
func TestCDPRealChromeGuardsConsoleDialogsAndTargetBlank(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real headless Chrome test in -short mode")
	}
	if _, err := FindChrome(""); err != nil {
		t.Skipf("Chrome not available: %v", err)
	}

	// Cross-site server (accessed via localhost while main server uses 127.0.0.1 => true OOPIF).
	crossSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, `<!doctype html><html><body style="margin:0;padding:0">
			<input id="oopif-pw" type="password" aria-label="OOPIF Secret" style="position:absolute;left:0;top:0;width:220px;height:36px" />
		</body></html>`)
	}))
	defer crossSrv.Close()
	crossLocalhost := strings.Replace(crossSrv.URL, "127.0.0.1", "localhost", 1)

	mainSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		switch r.URL.Path {
		case "/oopif-with-blank":
			_, _ = fmt.Fprintf(w, `<!doctype html><html><head><title>OOPIF Page</title></head><body style="margin:0;padding:0">
				<iframe id="visible-blank" src="about:blank" style="position:absolute;left:320px;top:20px;width:240px;height:50px;border:1px solid #ccc"></iframe>
				<iframe id="xorigin-oopif" src="%s" style="position:absolute;left:20px;top:20px;width:240px;height:50px;border:0"></iframe>
				<iframe sandbox srcdoc='<body style="margin:0"><input type="password" style="width:220px;height:36px"></body>' style="position:absolute;left:20px;top:100px;width:240px;height:50px;border:0"></iframe>
			</body></html>`, crossLocalhost)
		case "/dialogs":
			_, _ = io.WriteString(w, `<!doctype html><html><head><title>Dialogs</title></head><body style="margin:0;padding:20px">
				<button id="btn-confirm" style="width:140px;height:40px" onclick="window.__confirmRes = confirm('Delete all?')">Confirm</button>
				<button id="btn-prompt" style="width:140px;height:40px" onclick="window.__promptRes = prompt('Secret?')">Prompt</button>
				<script>
					window.addEventListener('beforeunload', (e) => { e.preventDefault(); e.returnValue = ''; });
				</script>
			</body></html>`)
		case "/blank-source":
			_, _ = io.WriteString(w, `<!doctype html><html><head><title>Tab Source</title></head><body style="margin:0;padding:0">
				<a id="open-blank" href="/blank-dest" target="_blank" style="position:absolute;left:40px;top:40px;width:200px;height:50px;display:block;background:#48f;color:#fff">Open New Tab</a>
			</body></html>`)
		case "/blank-dest":
			_, _ = io.WriteString(w, `<!doctype html><html><head><title>Tab Destination</title></head><body style="margin:0;padding:20px">
				<button id="dest-btn" style="position:absolute;left:40px;top:40px;width:180px;height:50px" onclick="window.__destClicked = true">Dest Action</button>
			</body></html>`)
		default:
			_, _ = io.WriteString(w, `<!doctype html><html><head><title>Home</title></head><body>OK</body></html>`)
		}
	}))
	defer mainSrv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	h, err := Launch(ctx, Config{Width: 800, Height: 500})
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	defer func() { _ = h.Close() }()

	// Bug 1 & Bug 2: OOPIF password with unrelated hidden about:blank child iframe.
	if err := h.Navigate(ctx, mainSrv.URL+"/oopif-with-blank"); err != nil {
		t.Fatalf("Navigate oopif-with-blank: %v", err)
	}
	// Blocking 3: InspectElementAt on unnamed <iframe sandbox srcdoc=...> alongside about:blank must fail closed.
	axSrcdoc, err := h.InspectElementAt(ctx, 100*1000/800, 118*1000/500)
	if err != nil || !axSrcdoc.SecureInput {
		t.Fatalf("Blocking 3 regression: InspectElementAt unnamed sandbox srcdoc = (%+v, %v), want SecureInput=true", axSrcdoc, err)
	}
	// Click inside the OOPIF password input to focus it.
	if _, err := h.ExecuteAction(ctx, protocol.ActionCommand{
		ID:   "focus-oopif-pw",
		Kind: protocol.ActionClick,
		Args: map[string]any{"x": 100 * 1000 / 800, "y": 38 * 1000 / 500},
	}); err != nil {
		t.Fatalf("click OOPIF pw: %v", err)
	}
	ax, err := h.InspectFocusedElement(ctx)
	if err != nil || !ax.SecureInput {
		t.Fatalf("Bug 1 regression: InspectFocusedElement = (%+v, %v), want SecureInput=true", ax, err)
	}
	if _, err := h.ExecuteAction(ctx, protocol.ActionCommand{
		ID:   "type-oopif-pw",
		Kind: protocol.ActionTypeText,
		Args: map[string]any{"text": "hunter2"},
	}); err == nil || !strings.Contains(err.Error(), "blocked:") {
		t.Fatalf("Bug 1 regression: type_text must be blocked in OOPIF password, got err=%v", err)
	}

	// Bug 2: browser_act press must also refuse while cross-origin iframe holds focus.
	ai, err := NewAttachedInspector(h.cdpBrowserWS)
	if err != nil {
		t.Fatalf("NewAttachedInspector: %v", err)
	}
	defer func() { _ = ai.Close() }()
	actRes, err := ai.ExecuteDOMBatch(ctx, -1, []BrowserActOp{{Op: "press", Value: "a"}})
	if err != nil {
		t.Fatalf("ExecuteDOMBatch transport error: %v", err)
	}
	if actRes.OK || len(actRes.Steps) != 1 || !strings.Contains(actRes.Steps[0].Error, "protected password or payment field") {
		t.Fatalf("Bug 2 regression: browser_act press must fail closed on cross-origin iframe, got %+v", actRes.Steps)
	}

	// Bug 3: >16 MiB console.log must NOT kill the CDP WebSocket or poison reconnects.
	if _, err := h.Eval(ctx, `console.log('X'.repeat(18 * 1024 * 1024)); 'logged'`); err != nil {
		t.Fatalf("Bug 3 regression: Eval with >16 MiB console.log failed: %v", err)
	}
	if _, err := h.CaptureJPEG(ctx, 70); err != nil {
		t.Fatalf("Bug 3 regression: CaptureJPEG after >16 MiB console.log failed: %v", err)
	}
	// Force a CDP reconnect and verify buffered console entry is NOT replayed to kill the socket.
	oldConn, _ := h.getCDPConn()
	_ = oldConn.CloseNow()
	if val, err := h.Eval(ctx, `'alive-after-reconnect'`); err != nil || val != "alive-after-reconnect" {
		t.Fatalf("Bug 3 regression: Eval after reconnect failed: val=%v err=%v", val, err)
	}

	// Bug 4: alert/confirm/prompt/beforeunload must not wedge Eval, CaptureJPEG, or Navigate.
	if err := h.Navigate(ctx, mainSrv.URL+"/dialogs"); err != nil {
		t.Fatalf("Navigate dialogs: %v", err)
	}
	if _, err := h.Eval(ctx, `alert('blocking alert'); 'after-alert'`); err != nil {
		t.Fatalf("Bug 4 regression: alert wedged Eval: %v", err)
	}
	confirmVal, err := h.Eval(ctx, `confirm('Delete everything?')`)
	if err != nil || confirmVal != false {
		t.Fatalf("Bug 4 regression: confirm = (%v, %v), want (false, nil)", confirmVal, err)
	}
	promptVal, err := h.Eval(ctx, `prompt('Enter password')`)
	if err != nil || promptVal != nil {
		t.Fatalf("Bug 4 regression: prompt = (%v, %v), want (nil, nil)", promptVal, err)
	}
	if _, err := h.CaptureJPEG(ctx, 70); err != nil {
		t.Fatalf("Bug 4 regression: CaptureJPEG after dialogs failed: %v", err)
	}
	// Navigate away from page with beforeunload handler (requires user interaction first so Chrome fires beforeunload).
	_, _ = h.ExecuteAction(ctx, protocol.ActionCommand{
		ID:   "interact-for-beforeunload",
		Kind: protocol.ActionClick,
		Args: map[string]any{"x": 500, "y": 400},
	})
	if err := h.Navigate(ctx, mainSrv.URL+"/blank-source"); err != nil {
		t.Fatalf("Bug 4 regression: Navigate past beforeunload wedged: %v", err)
	}
	if title, err := h.Eval(ctx, "document.title"); err != nil || title != "Tab Source" {
		t.Fatalf("expected title Tab Source after beforeunload navigate, got (%v, %v)", title, err)
	}

	// Bug 5: clicking target=_blank link must switch host to the newly opened foreground tab.
	if _, err := h.ExecuteActionAck(ctx, protocol.ActionCommand{
		ID:   "click-target-blank",
		Kind: protocol.ActionClick,
		Args: map[string]any{"x": 120 * 1000 / 800, "y": 65 * 1000 / 500},
	}); err != nil {
		t.Fatalf("click target=_blank: %v", err)
	}
	deadline := time.Now().Add(4 * time.Second)
	var destTitle any
	for time.Now().Before(deadline) {
		if v, err := h.Eval(ctx, "document.title"); err == nil && v == "Tab Destination" {
			destTitle = v
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if destTitle != "Tab Destination" {
		t.Fatalf("Bug 5 regression: expected host to follow target=_blank to Tab Destination, got %v", destTitle)
	}
	if _, err := h.CaptureJPEG(ctx, 70); err != nil {
		t.Fatalf("Bug 5 regression: CaptureJPEG on new tab failed: %v", err)
	}
	if _, err := h.ExecuteAction(ctx, protocol.ActionCommand{
		ID:   "click-dest-btn",
		Kind: protocol.ActionClick,
		Args: map[string]any{"x": 120 * 1000 / 800, "y": 65 * 1000 / 500},
	}); err != nil {
		t.Fatalf("Bug 5 regression: click on new tab failed: %v", err)
	}
	if clicked, err := h.Eval(ctx, "!!window.__destClicked"); err != nil || clicked != true {
		t.Fatalf("Bug 5 regression: expected __destClicked=true on new tab, got (%v, %v)", clicked, err)
	}
}
