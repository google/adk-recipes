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
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestAttachedInspectorSecurityAndHelpers(t *testing.T) {
	t.Parallel()

	if _, err := NewAttachedInspector("http://10.0.0.5:9222"); err == nil {
		t.Fatal("expected non-loopback endpoint to be rejected")
	}
	if _, err := NewAttachedInspector("https://127.0.0.1:9222"); err == nil {
		t.Fatal("expected https scheme to be rejected")
	}
	ai, err := NewAttachedInspector("localhost:9228")
	if err != nil {
		t.Fatalf("NewAttachedInspector(localhost:9228): %v", err)
	}
	if got := ai.Endpoint(); got != "http://127.0.0.1:9228" {
		t.Fatalf("Endpoint() = %q, want http://127.0.0.1:9228", got)
	}

	rewritten := rewriteLoopbackWS("ws://127.0.0.1:9222/devtools/browser/abc-123", "http://127.0.0.1:9228")
	if rewritten != "ws://127.0.0.1:9228/devtools/browser/abc-123" {
		t.Fatalf("rewriteLoopbackWS = %q", rewritten)
	}

	tmp := t.TempDir()
	portFile := filepath.Join(tmp, "DevToolsActivePort")
	if err := os.WriteFile(portFile, []byte("9333\n/devtools/browser/xyz-999\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := readDevToolsActivePortFile(portFile); got != "ws://127.0.0.1:9333/devtools/browser/xyz-999" {
		t.Fatalf("readDevToolsActivePortFile = %q", got)
	}
}

func TestAttachedInspectorEndToEndMockCDP(t *testing.T) {
	t.Parallel()

	largeText := strings.Repeat("Order Confirmed TM-9999 ", 2000) // ~48 KiB (>32 KiB default WS limit!)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/json/version" {
			// Simulate Docker container advertising internal port 9222; client must rewrite to srv port.
			_ = json.NewEncoder(w).Encode(map[string]string{
				"webSocketDebuggerUrl": "ws://127.0.0.1:9222/devtools/browser/mock-id",
			})
			return
		}
		if r.URL.Path == "/devtools/browser/mock-id" {
			if r.Header.Get("Origin") != "" {
				t.Errorf("unexpected Origin header on CDP dial: %q", r.Header.Get("Origin"))
			}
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
				if err := json.Unmarshal(data, &req); err != nil {
					continue
				}
				var result any
				switch req.Method {
				case "Target.getTargets":
					result = map[string]any{
						"targetInfos": []map[string]any{
							{
								"targetId": "bg-1",
								"type":     "background_page",
								"title":    "bg",
								"url":      "chrome-extension://abc",
							},
							{
								"targetId": "p-1",
								"type":     "page",
								"title":    "Checkout",
								"url":      "http://shop.test/checkout",
							},
						},
					}
				case "Target.attachToTarget":
					result = map[string]any{"sessionId": "sess-1"}
				case "Target.detachFromTarget":
					result = map[string]any{}
				case "Runtime.evaluate":
					expr, _ := req.Params["expression"].(string)
					switch {
					case expr == "document.visibilityState":
						result = map[string]any{"result": map[string]any{"type": "string", "value": "visible"}}
					case strings.Contains(expr, "querySelectorAll"):
						items := []InspectedDOMItem{
							{Index: 0, Tag: "button", Text: "Submit Order", X: 520, Y: 740, W: 80, H: 36},
						}
						b, _ := json.Marshal(items)
						result = map[string]any{"result": map[string]any{"type": "string", "value": string(b)}}
					case strings.Contains(expr, "innerText"):
						result = map[string]any{"result": map[string]any{"type": "string", "value": largeText}}
					case strings.Contains(expr, "getElementsByTagName('video')"):
						result = map[string]any{
							"result": map[string]any{
								"type":  "string",
								"value": `[{"kind":"video","src":"http://shop.test/media/howto.mp4","duration_s":42.5}]`,
							},
						}
					}
				}
				respBytes, _ := json.Marshal(map[string]any{"id": req.ID, "result": result})
				_ = conn.Write(r.Context(), websocket.MessageText, respBytes)
			}
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	ai, err := NewAttachedInspector(srv.URL)
	if err != nil {
		t.Fatalf("NewAttachedInspector: %v", err)
	}
	defer func() { _ = ai.Close() }()

	ctx := context.Background()
	tabs, err := ai.InspectTabs(ctx)
	if err != nil {
		t.Fatalf("InspectTabs: %v", err)
	}
	if len(tabs) != 1 || tabs[0].Title != "Checkout" {
		t.Fatalf("unexpected tabs: %+v", tabs)
	}

	tab, text, err := ai.InspectText(ctx, -1, 60000)
	if err != nil {
		t.Fatalf("InspectText (>32KiB): %v", err)
	}
	if tab.TargetID != "p-1" || len(text) < 40000 {
		t.Fatalf("unexpected InspectText result: tab=%+v len=%d", tab, len(text))
	}
	if len(tab.Media) != 1 || tab.Media[0].Src != "http://shop.test/media/howto.mp4" ||
		strings.Contains(text, "howto.mp4") {
		t.Fatalf("InspectText media must come from the separate DOM-property read: media=%+v", tab.Media)
	}

	_, items, err := ai.InspectDOM(ctx, 0, "submit", 50)
	if err != nil {
		t.Fatalf("InspectDOM: %v", err)
	}
	if len(items) != 1 || items[0].Text != "Submit Order" || items[0].X != 520 || items[0].Y != 740 {
		t.Fatalf("unexpected InspectDOM items: %+v", items)
	}

	// Out-of-range explicit tabIdx must return an error instead of falling back to visible tab.
	if _, err := ai.pickTarget(ctx, 1); err == nil || !strings.Contains(err.Error(), "out of range") {
		t.Fatalf("pickTarget(1) with 1 open tab = err %v, want out of range error", err)
	}
	if _, err := ai.pickTarget(ctx, 99); err == nil || !strings.Contains(err.Error(), "out of range") {
		t.Fatalf("pickTarget(99) with 1 open tab = err %v, want out of range error", err)
	}
	if tab, err := ai.pickTarget(ctx, -1); err != nil || tab.TargetID != "p-1" {
		t.Fatalf("pickTarget(-1) auto-select = (%+v, %v), want p-1", tab, err)
	}
}

func TestInspectMediaExprReadOnlyAndParse(t *testing.T) {
	for _, banned := range []string{"click(", "dispatchEvent", "fetch(", "XMLHttpRequest", ".play(", ".load(", "location", "setAttribute", "innerHTML", "createElement"} {
		if strings.Contains(inspectMediaExpr, banned) {
			t.Fatalf("inspectMediaExpr must be read-only, found %q", banned)
		}
	}
	raw := `[{"kind":"video","src":"https://media.example.test/a.mp4","duration_s":1332},` +
		`{"kind":"audio","src":"blob:https://media.example.test/x"},{"kind":"video","src":"javascript:alert(1)"},{"kind":"video","src":"http://"}]`
	got := parseInspectedMedia(raw)
	if len(got) != 1 || got[0].Src != "https://media.example.test/a.mp4" || got[0].DurationS != 1332 {
		t.Fatalf("parseInspectedMedia = %+v", got)
	}
	if parseInspectedMedia("null") != nil || parseInspectedMedia("not json") != nil {
		t.Fatal("invalid media JSON must yield nil")
	}
}

func TestAttachedInspectorInspectTabsPopulatesVisibleAndMatchesPickTarget(t *testing.T) {
	t.Parallel()

	var (
		mu               sync.Mutex
		visibleTabID     = "tab-1"
		visibilityChecks int
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/json/version" {
			_ = json.NewEncoder(w).Encode(map[string]string{
				"webSocketDebuggerUrl": "ws://127.0.0.1:9222/devtools/browser/vis-tabs",
			})
			return
		}
		if r.URL.Path != "/devtools/browser/vis-tabs" {
			http.NotFound(w, r)
			return
		}
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close(websocket.StatusNormalClosure, "") }()
		sessToTarget := map[string]string{}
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
			var result any = map[string]any{}
			switch req.Method {
			case "Target.getTargets":
				result = map[string]any{
					"targetInfos": []map[string]any{
						{"targetId": "tab-0", "type": "page", "title": "Docs", "url": "http://docs.example.test/notes"},
						{"targetId": "tab-1", "type": "page", "title": "Password Manager", "url": "chrome://password-manager/passwords"},
					},
				}
			case "Target.attachToTarget":
				tid, _ := req.Params["targetId"].(string)
				sid := "sess-" + tid
				sessToTarget[sid] = tid
				result = map[string]any{"sessionId": sid}
			case "Runtime.evaluate":
				expr, _ := req.Params["expression"].(string)
				tid := sessToTarget[req.SessionID]
				if expr == "document.visibilityState" {
					mu.Lock()
					visibilityChecks++
					vis := "hidden"
					if tid == visibleTabID {
						vis = "visible"
					}
					mu.Unlock()
					result = map[string]any{"result": map[string]any{"type": "string", "value": vis}}
				}
			}
			b, _ := json.Marshal(map[string]any{"id": req.ID, "result": result})
			_ = conn.Write(r.Context(), websocket.MessageText, b)
		}
	}))
	defer srv.Close()

	ai, err := NewAttachedInspector(srv.URL)
	if err != nil {
		t.Fatalf("NewAttachedInspector: %v", err)
	}
	defer func() { _ = ai.Close() }()

	ctx := context.Background()
	tabs, err := ai.InspectTabs(ctx)
	if err != nil {
		t.Fatalf("InspectTabs: %v", err)
	}
	if len(tabs) != 2 || tabs[0].Visible || !tabs[1].Visible {
		t.Fatalf("expected tab-1 visible and tab-0 hidden, got %+v", tabs)
	}

	// pickTarget(-1) must agree with InspectTabs and reuse the warm visible-tab cache (1 probe).
	mu.Lock()
	beforePick := visibilityChecks
	mu.Unlock()
	picked, err := ai.pickTarget(ctx, -1)
	if err != nil || picked.TargetID != "tab-1" || !picked.Visible {
		t.Fatalf("pickTarget(-1) = (%+v, %v), want visible tab-1", picked, err)
	}
	mu.Lock()
	pickProbes := visibilityChecks - beforePick
	visibleTabID = "tab-0"
	mu.Unlock()
	if pickProbes != 1 {
		t.Fatalf("expected 1 cached visibility probe in pickTarget after InspectTabs, got %d", pickProbes)
	}

	// Switching active tab must invalidate the cache and report tab-0 visible.
	tabs, err = ai.InspectTabs(ctx)
	if err != nil {
		t.Fatalf("InspectTabs after switch: %v", err)
	}
	if len(tabs) != 2 || !tabs[0].Visible || tabs[1].Visible {
		t.Fatalf("expected tab-0 visible after switch, got %+v", tabs)
	}
	picked, err = ai.pickTarget(ctx, -1)
	if err != nil || picked.TargetID != "tab-0" || !picked.Visible {
		t.Fatalf("pickTarget(-1) after switch = (%+v, %v), want visible tab-0", picked, err)
	}

	// Minimized window (all hidden): InspectTabs marks no tab visible.
	mu.Lock()
	visibleTabID = ""
	mu.Unlock()
	tabs, err = ai.InspectTabs(ctx)
	if err != nil {
		t.Fatalf("InspectTabs all hidden: %v", err)
	}
	if tabs[0].Visible || tabs[1].Visible {
		t.Fatalf("expected no visible tabs when all hidden, got %+v", tabs)
	}
}

func TestAttachedInspectorSingleHiddenTabAndHungTabProbeTimeout(t *testing.T) {
	t.Parallel()

	t.Run("single_hidden_tab_is_not_marked_visible", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/json/version" {
				_ = json.NewEncoder(w).Encode(map[string]string{
					"webSocketDebuggerUrl": "ws://127.0.0.1:9222/devtools/browser/single-hidden",
				})
				return
			}
			if r.URL.Path != "/devtools/browser/single-hidden" {
				http.NotFound(w, r)
				return
			}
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
					ID     int64          `json:"id"`
					Method string         `json:"method"`
					Params map[string]any `json:"params"`
				}
				if json.Unmarshal(data, &req) != nil {
					continue
				}
				var result any = map[string]any{}
				switch req.Method {
				case "Target.getTargets":
					result = map[string]any{
						"targetInfos": []map[string]any{
							{"targetId": "only-tab", "type": "page", "title": "Minimized", "url": "http://app.test"},
						},
					}
				case "Target.attachToTarget":
					result = map[string]any{"sessionId": "sess-only"}
				case "Runtime.evaluate":
					result = map[string]any{"result": map[string]any{"type": "string", "value": "hidden"}}
				}
				b, _ := json.Marshal(map[string]any{"id": req.ID, "result": result})
				_ = conn.Write(r.Context(), websocket.MessageText, b)
			}
		}))
		defer srv.Close()

		ai, err := NewAttachedInspector(srv.URL)
		if err != nil {
			t.Fatalf("NewAttachedInspector: %v", err)
		}
		defer func() { _ = ai.Close() }()

		tabs, err := ai.InspectTabs(context.Background())
		if err != nil {
			t.Fatalf("InspectTabs: %v", err)
		}
		if len(tabs) != 1 || tabs[0].Visible {
			t.Fatalf("expected sole hidden tab to have Visible=false, got %+v", tabs)
		}
	})

	t.Run("hung_tab0_probe_times_out_without_dropping_ws_and_list_tabs_skips_probes", func(t *testing.T) {
		t.Parallel()
		var (
			wsDials       atomic.Int32
			tab0EvalCalls atomic.Int32
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/json/version" {
				_ = json.NewEncoder(w).Encode(map[string]string{
					"webSocketDebuggerUrl": "ws://127.0.0.1:9222/devtools/browser/hung-tab",
				})
				return
			}
			if r.URL.Path != "/devtools/browser/hung-tab" {
				http.NotFound(w, r)
				return
			}
			wsDials.Add(1)
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer func() { _ = conn.Close(websocket.StatusNormalClosure, "") }()
			sessToTarget := map[string]string{}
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
				var result any = map[string]any{}
				switch req.Method {
				case "Target.getTargets":
					result = map[string]any{
						"targetInfos": []map[string]any{
							{"targetId": "tab-0", "type": "page", "title": "Hung Alert", "url": "http://hung.test"},
							{"targetId": "tab-1", "type": "page", "title": "Healthy", "url": "http://healthy.test"},
						},
					}
				case "Target.attachToTarget":
					tid, _ := req.Params["targetId"].(string)
					sid := "sess-" + tid
					sessToTarget[sid] = tid
					result = map[string]any{"sessionId": sid}
				case "Runtime.evaluate":
					tid := sessToTarget[req.SessionID]
					if tid == "tab-0" {
						// Simulate a renderer frozen in alert(): never reply for this request ID
						// while the browser process continues serving detach and other sessions.
						tab0EvalCalls.Add(1)
						continue
					}
					result = map[string]any{"result": map[string]any{"type": "string", "value": "visible"}}
				}
				b, _ := json.Marshal(map[string]any{"id": req.ID, "result": result})
				_ = conn.Write(r.Context(), websocket.MessageText, b)
			}
		}))
		defer srv.Close()

		ai, err := NewAttachedInspector(srv.URL)
		if err != nil {
			t.Fatalf("NewAttachedInspector: %v", err)
		}
		defer func() { _ = ai.Close() }()

		rawTabs, err := ai.ListTabs(context.Background())
		if err != nil || len(rawTabs) != 2 {
			t.Fatalf("ListTabs = (%+v, %v), want 2 tabs", rawTabs, err)
		}
		if tab0EvalCalls.Load() != 0 {
			t.Fatalf("ListTabs must not probe tab-0, got %d evals", tab0EvalCalls.Load())
		}

		start := time.Now()
		tabs, err := ai.InspectTabs(context.Background())
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("InspectTabs with hung tab-0: %v", err)
		}
		if len(tabs) != 2 || tabs[0].Visible || !tabs[1].Visible {
			t.Fatalf("expected tab-1 visible despite hung tab-0, got %+v", tabs)
		}
		if elapsed > 1200*time.Millisecond {
			t.Fatalf("InspectTabs stalled too long on hung tab-0: %v", elapsed)
		}
		if dials := wsDials.Load(); dials != 1 {
			t.Fatalf("hung probe must not drop/redial the browser websocket, got %d dials", dials)
		}

		// Verify ErrTargetTabUnverified when a pinned target does not exist.
		if _, err := ai.ExecuteDOMBatchForTarget(
			context.Background(),
			"tab-missing",
			true,
			nil,
			[]BrowserActOp{{Op: "click", Text: "Go"}},
		); !errors.Is(err, ErrTargetTabUnverified) {
			t.Fatalf("expected ErrTargetTabUnverified for missing target, got %v", err)
		}
	})
}

func TestAttachedInspectorBusyActiveTabNeverFallsBackToTab0(t *testing.T) {
	t.Parallel()

	var (
		mu             sync.Mutex
		tab1VisDelay   = 400 * time.Millisecond
		snapshotTarget []string
		mutatedTarget  []string
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/json/version" {
			_ = json.NewEncoder(w).Encode(map[string]string{
				"webSocketDebuggerUrl": "ws://127.0.0.1:9222/devtools/browser/busy-tab",
			})
			return
		}
		if r.URL.Path != "/devtools/browser/busy-tab" {
			http.NotFound(w, r)
			return
		}
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close(websocket.StatusNormalClosure, "") }()
		var writeMu sync.Mutex
		sendResp := func(id int64, res any) {
			b, _ := json.Marshal(map[string]any{"id": id, "result": res})
			writeMu.Lock()
			_ = conn.Write(r.Context(), websocket.MessageText, b)
			writeMu.Unlock()
		}
		sessToTarget := map[string]string{}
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
			switch req.Method {
			case "Target.getTargets":
				sendResp(req.ID, map[string]any{
					"targetInfos": []map[string]any{
						{"targetId": "tab-0", "type": "page", "title": "Password Manager", "url": "chrome://password-manager/passwords"},
						{"targetId": "tab-1", "type": "page", "title": "Portal", "url": "http://portal.test/form"},
					},
				})
			case "Target.attachToTarget":
				tid, _ := req.Params["targetId"].(string)
				sid := "sess-" + tid
				sessToTarget[sid] = tid
				sendResp(req.ID, map[string]any{"sessionId": sid})
			case "Target.detachFromTarget":
				sendResp(req.ID, map[string]any{})
			case "Runtime.evaluate":
				expr, _ := req.Params["expression"].(string)
				tid := sessToTarget[req.SessionID]
				switch {
				case expr == "document.visibilityState":
					if tid == "tab-1" {
						mu.Lock()
						delay := tab1VisDelay
						mu.Unlock()
						reqID := req.ID
						go func() {
							select {
							case <-time.After(delay):
								sendResp(reqID, map[string]any{"result": map[string]any{"type": "string", "value": "visible"}})
							case <-r.Context().Done():
							}
						}()
						continue
					}
					sendResp(req.ID, map[string]any{"result": map[string]any{"type": "string", "value": "hidden"}})
				case strings.Contains(expr, "dom_hash"):
					mu.Lock()
					snapshotTarget = append(snapshotTarget, tid)
					mu.Unlock()
					snapJSON := `{"items":[],"page_text":"Portal","focused_id":"","focused_field":"","focused_value":"","active_tab":"","can_scroll_down":false,"dom_hash":"h1"}`
					sendResp(req.ID, map[string]any{"result": map[string]any{"type": "string", "value": snapJSON}})
				case strings.Contains(expr, "const op ="):
					mu.Lock()
					mutatedTarget = append(mutatedTarget, tid)
					mu.Unlock()
					sendResp(req.ID, map[string]any{"result": map[string]any{"type": "string", "value": `{"ok":true,"target":"button(Save)"}`}})
				case strings.HasPrefix(expr, "window.location.href"):
					sendResp(req.ID, map[string]any{"result": map[string]any{"type": "string", "value": "http://portal.test/form"}})
				case strings.HasPrefix(expr, "(document.body"):
					sendResp(req.ID, map[string]any{"result": map[string]any{"type": "string", "value": "Portal"}})
				case strings.HasPrefix(expr, "JSON.stringify({url:"):
					sendResp(req.ID, map[string]any{"result": map[string]any{"type": "string", "value": `{"url":"http://portal.test/form","title":"Portal","text":"Portal"}`}})
				default:
					sendResp(req.ID, map[string]any{"result": map[string]any{"type": "string", "value": "[]"}})
				}
			}
		}
	}))
	defer srv.Close()

	ai, err := NewAttachedInspector(srv.URL)
	if err != nil {
		t.Fatalf("NewAttachedInspector: %v", err)
	}
	defer func() { _ = ai.Close() }()

	ctx := context.Background()

	// 1. Cold scan with tab-1 busy (400ms > 250ms scan timeout): pickTarget(-1) and
	// InspectDecisionSnapshot(-1) must error instead of silently falling back to tab-0.
	if tab, err := ai.pickTarget(ctx, -1); err == nil {
		t.Fatalf("expected inconclusive cold pickTarget(-1) to error rather than fall back to tab-0, got %+v", tab)
	}
	if snap, err := ai.InspectDecisionSnapshot(ctx, -1, 50, 500); err == nil {
		t.Fatalf("expected inconclusive cold InspectDecisionSnapshot(-1) to error, got %+v", snap)
	}
	mu.Lock()
	if len(snapshotTarget) != 0 {
		t.Fatalf("cold inconclusive scan must never inspect tab-0, got %v", snapshotTarget)
	}
	// 2. Warm the visible-tab cache while tab-1 is fast, then make tab-1 busy (400ms < 1s cached timeout).
	tab1VisDelay = 0
	mu.Unlock()

	tabs, err := ai.InspectTabs(ctx)
	if err != nil || len(tabs) != 2 || !tabs[1].Visible {
		t.Fatalf("warm InspectTabs = (%+v, %v), want tab-1 visible", tabs, err)
	}
	mu.Lock()
	tab1VisDelay = 400 * time.Millisecond
	mu.Unlock()

	picked, err := ai.pickTarget(ctx, -1)
	if err != nil || picked.TargetID != "tab-1" || !picked.Visible {
		t.Fatalf("cached pickTarget(-1) with 400ms busy tab-1 = (%+v, %v), want visible tab-1", picked, err)
	}
	snap, err := ai.InspectDecisionSnapshot(ctx, -1, 50, 500)
	if err != nil || snap.Tab.TargetID != "tab-1" {
		t.Fatalf("cached InspectDecisionSnapshot(-1) with 400ms busy tab-1 = (%+v, %v), want tab-1", snap.Tab, err)
	}
	res, err := ai.ExecuteDOMBatchForTarget(ctx, "tab-1", true, nil, []BrowserActOp{{Op: "click", Text: "Save"}})
	if err != nil || !res.OK {
		t.Fatalf("pinned ExecuteDOMBatchForTarget with 400ms busy tab-1 = (%+v, %v), want ok", res, err)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, tid := range snapshotTarget {
		if tid != "tab-1" {
			t.Fatalf("expected snapshots exclusively on tab-1, got %v", snapshotTarget)
		}
	}
	if len(mutatedTarget) != 1 || mutatedTarget[0] != "tab-1" {
		t.Fatalf("expected mutation exclusively on tab-1, got %v", mutatedTarget)
	}
}
