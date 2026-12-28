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
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
