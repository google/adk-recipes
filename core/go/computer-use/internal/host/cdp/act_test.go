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
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/coder/websocket"
)

func TestValidateAndParseBrowserActOps(t *testing.T) {
	t.Parallel()

	if _, err := ValidateBrowserActOp(BrowserActOp{Op: "eval", Value: "alert(1)"}); err == nil {
		t.Fatal("expected arbitrary eval op to be rejected")
	}
	if _, err := ValidateBrowserActOp(BrowserActOp{Op: "fill", Value: "abc"}); err == nil {
		t.Fatal("expected fill without selector/text to be rejected")
	}
	if _, err := ValidateBrowserActOp(BrowserActOp{Op: "select", Selector: "#plan"}); err == nil {
		t.Fatal("expected select without value to be rejected")
	}
	if _, err := ValidateBrowserActOp(BrowserActOp{Op: "press"}); err == nil {
		t.Fatal("expected press without key value to be rejected")
	}
	wf, err := ValidateBrowserActOp(BrowserActOp{Op: "wait_for", Text: "Confirmed", TimeoutMs: 99999})
	if err != nil || wf.TimeoutMs != 8000 {
		t.Fatalf("wait_for clamp failed: op=%+v err=%v", wf, err)
	}
	// wait_for / wait without selector or text gracefully defaults to 400ms settle sleep (clamped <=2000ms).
	wfEmpty, err := ValidateBrowserActOp(BrowserActOp{Op: "wait_for"})
	if err != nil || wfEmpty.TimeoutMs != 400 {
		t.Fatalf("wait_for empty sleep failed: op=%+v err=%v", wfEmpty, err)
	}
	wfWaitAlias, err := ValidateBrowserActOp(BrowserActOp{Op: "wait", TimeoutMs: 5000})
	if err != nil || wfWaitAlias.Op != "wait_for" || wfWaitAlias.TimeoutMs != 2000 {
		t.Fatalf("wait alias clamp failed: op=%+v err=%v", wfWaitAlias, err)
	}

	parsed, err := ParseBrowserActOps([]any{
		map[string]any{"op": "fill", "selector": "#email", "value": "alex@example.com"},
		map[string]any{"op": "click", "text": "Submit", "nth": float64(1)},
	})
	if err != nil || len(parsed) != 2 || parsed[0].Value != "alex@example.com" || parsed[1].Nth != 1 {
		t.Fatalf("ParseBrowserActOps unexpected: %+v err=%v", parsed, err)
	}
}

func TestAttachedInspectorExecuteDOMBatchMockCDP(t *testing.T) {
	t.Parallel()

	var (
		mu             sync.Mutex
		sawReactSetter bool
		sawTracker     bool
		sawKeyEvents   []string
		failNextClick  bool
		evalCount      int
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/json/version" {
			_ = json.NewEncoder(w).Encode(map[string]string{
				"webSocketDebuggerUrl": "ws://127.0.0.1:9222/devtools/browser/act-mock",
			})
			return
		}
		if r.URL.Path == "/devtools/browser/act-mock" {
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
								"targetId": "tab-1",
								"type":     "page",
								"title":    "Booking Form",
								"url":      "http://portal.test/form",
							},
						},
					}
				case "Target.attachToTarget":
					result = map[string]any{"sessionId": "sess-act-1"}
				case "Target.detachFromTarget":
					result = map[string]any{}
				case "Input.dispatchKeyEvent":
					mu.Lock()
					typ, _ := req.Params["type"].(string)
					key, _ := req.Params["key"].(string)
					sawKeyEvents = append(sawKeyEvents, typ+":"+key)
					mu.Unlock()
					result = map[string]any{}
				case "Runtime.evaluate":
					expr, _ := req.Params["expression"].(string)
					mu.Lock()
					evalCount++
					shouldFail := failNextClick
					if strings.Contains(expr, "HTMLInputElement.prototype") &&
						strings.Contains(expr, "setReactNativeValue") {
						sawReactSetter = true
					}
					if strings.Contains(expr, "_valueTracker") {
						sawTracker = true
					}
					mu.Unlock()
					switch {
					case expr == "document.visibilityState":
						result = map[string]any{"result": map[string]any{"type": "string", "value": "visible"}}
					case strings.HasPrefix(expr, "window.location.href"):
						result = map[string]any{
							"result": map[string]any{"type": "string", "value": "http://portal.test/form"},
						}
					case strings.HasPrefix(expr, "(document.body"):
						result = map[string]any{
							"result": map[string]any{"type": "string", "value": "Passenger Form\nSubmit"},
						}
					case strings.HasPrefix(expr, "JSON.stringify({url:"):
						meta := map[string]string{
							"url":   "http://portal.test/confirmed",
							"title": "Confirmed",
							"text":  "Passenger Form\nBooking Confirmed #BK-42\nTotal: $120",
						}
						b, _ := json.Marshal(meta)
						result = map[string]any{"result": map[string]any{"type": "string", "value": string(b)}}
					case strings.Contains(expr, "maxMsg"):
						// A hostile page returning too many / too long messages is re-clamped in Go.
						verrs := make([]ValidationError, 25)
						for i := range verrs {
							verrs[i] = ValidationError{
								Selector: "#f" + strconv.Itoa(i),
								Label:    "Field",
								Message:  "required",
							}
						}
						verrs[0].Message = strings.Repeat("é", 300)
						verrs[1].Message = "  "
						b, _ := json.Marshal(verrs)
						result = map[string]any{"result": map[string]any{"type": "string", "value": string(b)}}
					case strings.Contains(expr, fmt.Sprintf("const maxN = %d;", browserActMaxDOMItems)):
						// Return large DOM list to also exercise <=8KB clamping cleanly.
						items := []InspectedDOMItem{
							{Index: 0, Tag: "button", Text: "Download Receipt", X: 500, Y: 600, W: 120, H: 40},
						}
						b, _ := json.Marshal(items)
						result = map[string]any{"result": map[string]any{"type": "string", "value": string(b)}}
					case strings.Contains(expr, "const op ="):
						if shouldFail && strings.Contains(expr, `"op":"click"`) {
							result = map[string]any{
								"result": map[string]any{
									"type":  "string",
									"value": `{"ok":false,"error":"element not found"}`,
								},
							}
						} else {
							result = map[string]any{
								"result": map[string]any{
									"type":  "string",
									"value": `{"ok":true,"target":"input(Passenger Name)"}`,
								},
							}
						}
					default:
						result = map[string]any{"result": map[string]any{"type": "string", "value": ""}}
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

	// 1. Full happy-path batch: fill + select + click + press(Enter) + scroll + wait_for.
	ops := []BrowserActOp{
		{Op: "fill", Selector: "#name", Value: "Alex Rivera"},
		{Op: "select", Text: "Class", Value: "2nd Class"},
		{Op: "click", Text: "Search"},
		{Op: "press", Value: "Enter"},
		{Op: "scroll", Value: "down"},
		{Op: "wait_for", Text: "Booking Confirmed", TimeoutMs: 1000},
	}
	res, err := ai.ExecuteDOMBatch(context.Background(), -1, ops)
	if err != nil {
		t.Fatalf("ExecuteDOMBatch: %v", err)
	}
	if !res.OK || res.Completed != 6 || res.Total != 6 {
		t.Fatalf(
			"unexpected batch result: ok=%v completed=%d total=%d steps=%+v",
			res.OK,
			res.Completed,
			res.Total,
			res.Steps,
		)
	}
	if !res.URLChanged || res.URL != "http://portal.test/confirmed" {
		t.Fatalf("expected URLChanged=true url=/confirmed, got changed=%v url=%q", res.URLChanged, res.URL)
	}
	if !strings.Contains(res.TextDiff, "Booking Confirmed #BK-42") {
		t.Fatalf("expected TextDiff to include newly added confirmation line, got %q", res.TextDiff)
	}
	if len(res.DOM) != 1 || res.DOM[0].Text != "Download Receipt" {
		t.Fatalf("expected updated DOM items, got %+v", res.DOM)
	}
	if len(res.ValidationErrors) != maxValidationErrors ||
		len([]rune(res.ValidationErrors[0].Message)) != maxValidationMessageRunes ||
		res.ValidationErrors[1].Selector != "#f2" {
		t.Fatalf(
			"validation_errors must be capped at %d entries of <= %d runes with blanks dropped, got %d: %+v",
			maxValidationErrors,
			maxValidationMessageRunes,
			len(res.ValidationErrors),
			res.ValidationErrors[:2],
		)
	}
	mu.Lock()
	if !sawReactSetter || !sawTracker {
		t.Fatalf(
			"expected React native value setter + _valueTracker in fill JS (setter=%v tracker=%v)",
			sawReactSetter,
			sawTracker,
		)
	}
	if len(sawKeyEvents) != 2 || sawKeyEvents[0] != "keyDown:Enter" || sawKeyEvents[1] != "keyUp:Enter" {
		t.Fatalf("expected keyDown+keyUp Enter via Input.dispatchKeyEvent, got %v", sawKeyEvents)
	}
	// 2. Early-stop on failed op: op 1 fails, op 2 MUST NOT execute!
	failNextClick = true
	mu.Unlock()

	resFail, err := ai.ExecuteDOMBatch(context.Background(), 0, []BrowserActOp{
		{Op: "fill", Selector: "#name", Value: "Alex"},
		{Op: "wait_for", TimeoutMs: 50},
		{Op: "click", Text: "Missing Button"},
		{Op: "click", Text: "Submit Order"},
	})
	if err != nil {
		t.Fatalf("ExecuteDOMBatch early-stop err: %v", err)
	}
	if resFail.OK || resFail.Completed != 2 || len(resFail.Steps) != 3 {
		t.Fatalf(
			"expected early stop after op 2 failure (completed=2, steps=3), got ok=%v completed=%d steps=%+v",
			resFail.OK,
			resFail.Completed,
			resFail.Steps,
		)
	}
	if !strings.Contains(resFail.Error, "op[2] click failed") {
		t.Fatalf("expected top-level actionable res.Error, got %q", resFail.Error)
	}
	if resFail.Steps[1].Target != "sleep(50ms)" {
		t.Fatalf("expected bare wait_for to sleep gracefully, got step=%+v", resFail.Steps[1])
	}

	// 3. Size clamping guarantees <= 8KB JSON output.
	huge := BrowserActResult{
		OK:       true,
		TextDiff: strings.Repeat("+ line\n", 500),
		DOM:      make([]InspectedDOMItem, 200),
	}
	for i := range huge.DOM {
		huge.DOM[i] = InspectedDOMItem{Index: i, Tag: "button", Text: strings.Repeat("ButtonLabel", 8)}
	}
	clamped := clampBrowserActResultSize(huge, browserActMaxOutputBytes)
	b, _ := json.Marshal(clamped)
	if len(b) > browserActMaxOutputBytes {
		t.Fatalf("clamped BrowserActResult len=%d > %d", len(b), browserActMaxOutputBytes)
	}
}

func TestClampBrowserActResultSizeTrimsLowPriorityDOMAndKeepsValidationErrors(t *testing.T) {
	t.Parallel()
	res := BrowserActResult{OK: true, TextDiff: "+ Saved"}
	for i := 0; i < browserActMaxDOMItems; i++ {
		it := InspectedDOMItem{Index: i, Tag: "a", Text: strings.Repeat("Link ", 10), X: 10, Y: 10, W: 5, H: 5}
		switch i % 4 {
		case 0:
			it.Tag, it.Selector = "input", "#field"+strconv.Itoa(i)
		case 1:
			it.Tag, it.Offscreen = "input", true
		}
		res.DOM = append(res.DOM, it)
	}
	for i := 0; i < maxValidationErrors; i++ {
		res.ValidationErrors = append(
			res.ValidationErrors,
			ValidationError{
				Selector: "#field" + strconv.Itoa(i),
				Label:    "Field label",
				Message:  strings.Repeat("must be filled in ", 4),
			},
		)
	}
	clamped := clampBrowserActResultSize(res, browserActMaxOutputBytes)
	b, _ := json.Marshal(clamped)
	if len(b) > browserActMaxOutputBytes {
		t.Fatalf("clamped len=%d > %d", len(b), browserActMaxOutputBytes)
	}
	if len(clamped.ValidationErrors) != maxValidationErrors || clamped.TextDiff != "+ Saved" {
		t.Fatalf(
			"validation_errors and short text_diff must survive the clamp, got %d errors, diff %q",
			len(clamped.ValidationErrors),
			clamped.TextDiff,
		)
	}
	var links []int
	inputs := 0
	for _, it := range clamped.DOM {
		if it.Offscreen {
			t.Fatalf("offscreen items must be trimmed first, kept %+v", it)
		}
		if it.Tag == "input" {
			inputs++
		} else {
			links = append(links, it.Index)
		}
	}
	if inputs != browserActMaxDOMItems/4 || len(links) == 0 {
		t.Fatalf("visible form controls must outlive links (kept %d inputs, links %v)", inputs, links)
	}
	for i, idx := range links {
		if want := 2 + (i/2)*4 + i%2; idx != want {
			t.Fatalf("links must be trimmed latest-first, kept %v", links)
		}
	}
	if len(res.DOM) != browserActMaxDOMItems {
		t.Fatal("clamp must not mutate the caller's DOM slice")
	}

	// A hostile page whose messages expand under JSON escaping still cannot break the bound.
	hostile := BrowserActResult{OK: true, DOM: res.DOM}
	for i := 0; i < maxValidationErrors; i++ {
		hostile.ValidationErrors = append(
			hostile.ValidationErrors,
			ValidationError{
				Selector: "#f",
				Label:    strings.Repeat("<", 60),
				Message:  strings.Repeat("<", maxValidationMessageRunes),
			},
		)
	}
	clamped = clampBrowserActResultSize(hostile, browserActMaxOutputBytes)
	if b, _ := json.Marshal(clamped); len(b) > browserActMaxOutputBytes || len(clamped.ValidationErrors) == 0 {
		t.Fatalf(
			"hostile validation_errors: %d bytes with %d entries, want <= %d bytes and >= 1 entry",
			len(b),
			len(clamped.ValidationErrors),
			browserActMaxOutputBytes,
		)
	}
}

func TestAttachedInspectorVisibleTargetCacheAndFullFormDOM(t *testing.T) {
	t.Parallel()

	var (
		mu                  sync.Mutex
		visibleTabID        = "tab-3"
		visibilityChecks    int
		sawImplicitTextSel  bool
		sawOffscreenFormDOM bool
		sawSelectOptionsDOM bool
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/json/version" {
			_ = json.NewEncoder(w).Encode(map[string]string{
				"webSocketDebuggerUrl": "ws://127.0.0.1:9222/devtools/browser/cache-mock",
			})
			return
		}
		if r.URL.Path == "/devtools/browser/cache-mock" {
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
				if err := json.Unmarshal(data, &req); err != nil {
					continue
				}
				var result any
				switch req.Method {
				case "Target.getTargets":
					result = map[string]any{
						"targetInfos": []map[string]any{
							{"targetId": "tab-0", "type": "page", "title": "Mail", "url": "http://mail.test"},
							{"targetId": "tab-1", "type": "page", "title": "Chat", "url": "http://chat.test"},
							{"targetId": "tab-2", "type": "page", "title": "Docs", "url": "http://docs.test"},
							{"targetId": "tab-3", "type": "page", "title": "Portal", "url": "http://portal.test"},
						},
					}
				case "Target.attachToTarget":
					tid, _ := req.Params["targetId"].(string)
					sid := "sess-" + tid
					sessToTarget[sid] = tid
					result = map[string]any{"sessionId": sid}
				case "Target.detachFromTarget":
					result = map[string]any{}
				case "Runtime.evaluate":
					expr, _ := req.Params["expression"].(string)
					tid := sessToTarget[req.SessionID]
					switch {
					case expr == "document.visibilityState":
						mu.Lock()
						visibilityChecks++
						vis := "hidden"
						if tid == visibleTabID {
							vis = "visible"
						}
						mu.Unlock()
						result = map[string]any{"result": map[string]any{"type": "string", "value": vis}}
					case strings.HasPrefix(expr, "window.location.href"):
						result = map[string]any{
							"result": map[string]any{"type": "string", "value": "http://portal.test"},
						}
					case strings.HasPrefix(expr, "(document.body"):
						result = map[string]any{"result": map[string]any{"type": "string", "value": "Form"}}
					case strings.HasPrefix(expr, "JSON.stringify({url:"):
						result = map[string]any{
							"result": map[string]any{
								"type":  "string",
								"value": `{"url":"http://portal.test","title":"Portal","text":"Form"}`,
							},
						}
					case strings.Contains(expr, "offscreenFormOut"):
						mu.Lock()
						if strings.Contains(expr, "item.offscreen = true") {
							sawOffscreenFormDOM = true
						}
						if strings.Contains(expr, "item.options = opts") {
							sawSelectOptionsDOM = true
						}
						mu.Unlock()
						items := []InspectedDOMItem{
							{Index: 0, Tag: "select", Selector: "#cat", Options: []string{"Meals", "Travel"}},
							{Index: 1, Tag: "input", Type: "checkbox", Selector: "#agree", Offscreen: true},
						}
						b, _ := json.Marshal(items)
						result = map[string]any{"result": map[string]any{"type": "string", "value": string(b)}}
					case strings.Contains(expr, "const op ="):
						mu.Lock()
						if strings.Contains(expr, "input:not([type])") {
							sawImplicitTextSel = true
						}
						mu.Unlock()
						result = map[string]any{
							"result": map[string]any{"type": "string", "value": `{"ok":true,"target":"input(Name)"}`},
						}
					default:
						result = map[string]any{"result": map[string]any{"type": "string", "value": ""}}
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

	// 1st call: cold cache scans tab-0..tab-3 (4 visibility checks).
	res1, err := ai.ExecuteDOMBatch(context.Background(), -1, []BrowserActOp{
		{Op: "fill", Selector: `input[type="text"]`, Value: "Alex"},
	})
	if err != nil || !res1.OK {
		t.Fatalf("1st ExecuteDOMBatch failed: res=%+v err=%v", res1, err)
	}
	mu.Lock()
	c1 := visibilityChecks
	mu.Unlock()
	if c1 != 4 {
		t.Fatalf("expected 4 visibility probes on cold cache, got %d", c1)
	}
	if len(res1.DOM) != 2 || !res1.DOM[1].Offscreen || len(res1.DOM[0].Options) != 2 {
		t.Fatalf("expected offscreen form control + select options in DOM, got %+v", res1.DOM)
	}

	// 2nd call: warm cache re-verifies tab-3 in 1 single probe (delta == 1, NOT 4!).
	res2, err := ai.ExecuteDOMBatch(context.Background(), -1, []BrowserActOp{
		{Op: "fill", Selector: `input[type="text"]`, Value: "Jordan"},
	})
	if err != nil || !res2.OK {
		t.Fatalf("2nd ExecuteDOMBatch failed: res=%+v err=%v", res2, err)
	}
	mu.Lock()
	c2 := visibilityChecks - c1
	// Switch active tab to tab-1 -> cache must invalidate and find tab-1 cleanly.
	visibleTabID = "tab-1"
	mu.Unlock()
	if c2 != 1 {
		t.Fatalf("expected 1 visibility probe on warm target cache hit, got %d", c2)
	}

	tabAfterSwitch, err := ai.pickTarget(context.Background(), -1)
	if err != nil || tabAfterSwitch.TargetID != "tab-1" {
		t.Fatalf("expected cache miss to discover tab-1, got tab=%+v err=%v", tabAfterSwitch, err)
	}

	mu.Lock()
	if !sawImplicitTextSel || !sawOffscreenFormDOM || !sawSelectOptionsDOM {
		t.Fatalf("missing expected DOM enhancements: implicitText=%v offscreen=%v options=%v",
			sawImplicitTextSel, sawOffscreenFormDOM, sawSelectOptionsDOM)
	}
	mu.Unlock()
}

func TestAttachedInspectorExecuteDOMBatchRefusesHiddenFallbackTab(t *testing.T) {
	t.Parallel()

	var (
		mu       sync.Mutex
		mutateOn []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/json/version" {
			_ = json.NewEncoder(w).
				Encode(map[string]string{"webSocketDebuggerUrl": "ws://127.0.0.1:9222/devtools/browser/hidden-mock"})
			return
		}
		if r.URL.Path != "/devtools/browser/hidden-mock" {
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
				result = map[string]any{"targetInfos": []map[string]any{
					{"targetId": "tab-0", "type": "page", "title": "A", "url": "http://a.test"},
					{"targetId": "tab-1", "type": "page", "title": "B", "url": "http://b.test"},
				}}
			case "Target.attachToTarget":
				tid, _ := req.Params["targetId"].(string)
				result = map[string]any{"sessionId": "sess-" + tid}
			case "Runtime.evaluate":
				expr, _ := req.Params["expression"].(string)
				val := ""
				switch {
				case expr == "document.visibilityState":
					val = "hidden"
				case strings.Contains(expr, "const op ="):
					mu.Lock()
					mutateOn = append(mutateOn, req.SessionID)
					mu.Unlock()
					val = `{"ok":true}`
				}
				result = map[string]any{"result": map[string]any{"type": "string", "value": val}}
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

	ops := []BrowserActOp{{Op: "click", Selector: "#go"}}
	// Minimized window: every tab is hidden, so the visible-tab pick must not fall back to tab 0.
	if _, err := ai.ExecuteDOMBatch(
		context.Background(),
		-1,
		ops,
	); err == nil ||
		!strings.Contains(err.Error(), "no visible Chrome tab") {
		t.Fatalf("expected refusal without a visible tab, got err=%v", err)
	}
	if _, err := ai.ExecuteDOMBatch(context.Background(), 9, ops); err == nil {
		t.Fatal("out-of-range tab_index must not fall back to a hidden tab")
	}
	mu.Lock()
	n := len(mutateOn)
	mu.Unlock()
	if n != 0 {
		t.Fatalf("hidden tab was mutated %d time(s)", n)
	}
	// An explicit in-range tab_index is still honored.
	if res, err := ai.ExecuteDOMBatch(context.Background(), 1, ops); err != nil || !res.OK {
		t.Fatalf("explicit tab_index=1 failed: res=%+v err=%v", res, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(mutateOn) != 1 || mutateOn[0] != "sess-tab-1" {
		t.Fatalf("expected one op on tab-1, got %v", mutateOn)
	}
}

func TestReplaceTextValidationParseAndReadbackCompare(t *testing.T) {
	t.Parallel()
	if _, err := ValidateBrowserActOp(BrowserActOp{Op: "replace_text", Value: "x"}); err == nil {
		t.Fatal("replace_text without a target must be rejected")
	}
	if _, err := ValidateBrowserActOp(
		BrowserActOp{Op: "replace_text", Selector: "#ed", Value: strings.Repeat("a", browserActMaxReplaceBytes+1)},
	); err == nil ||
		!strings.Contains(err.Error(), "max 65536") {
		t.Fatalf("replace_text over 64KB must be rejected, got %v", err)
	}
	v, err := ValidateBrowserActOp(BrowserActOp{Op: " Replace_Text ", Selector: "#ed", Value: "  indented\n"})
	if err != nil || v.Op != "replace_text" || v.Value != "  indented\n" {
		t.Fatalf("replace_text must keep its value verbatim, got %+v err=%v", v, err)
	}

	ops, err := ParseBrowserActOps([]any{
		map[string]any{"op": "replace_text", "selector": "#ed", "text": "def f():\n    pass\n"},
		map[string]any{"op": "replace_text", "selector": "#ed", "text": "Editor", "value": ""},
	})
	if err != nil || ops[0].Value != "def f():\n    pass\n" || ops[0].Text != "" {
		t.Fatalf("replace_text content passed as text with a selector must become the value, got %+v err=%v", ops, err)
	}
	if ops[1].Value != "" || ops[1].Text != "Editor" {
		t.Fatalf("an explicit empty value (clear) must not be remapped, got %+v", ops[1])
	}

	for _, tc := range []struct {
		want, got string
		match     bool
		diffAt    int
		near      string
	}{
		{"a\r\nb", "a\nb\n", true, -1, ""},
		{"x y", "x\u00a0y", true, -1, ""},
		{"f(x)", "f()x)", false, 2, "f()x)"},
		{"if x:\nreturn", "if x:\n    return", false, 6, "if x:\n    return"},
		{"abc", "ab", false, 2, "ab"},
	} {
		match, diffAt, near := compareReadback(tc.want, tc.got, false)
		if match != tc.match || diffAt != tc.diffAt || near != tc.near {
			t.Fatalf(
				"compareReadback(%q, %q) = %v %d %q, want %v %d %q",
				tc.want,
				tc.got,
				match,
				diffAt,
				near,
				tc.match,
				tc.diffAt,
				tc.near,
			)
		}
	}
	// Editor view text carries line-number gutters (interleaved or as a column) and zero-width empty lines.
	for _, got := range []string{"1\na = 1\n2\n\u200b\n3\nb = 2", "1\n2\n3\na = 1\n\nb = 2"} {
		if match, _, near := compareReadback("a = 1\n\nb = 2\n", got, true); !match {
			t.Fatalf("gutter digits in view text must not count as a mismatch: %q (near %q)", got, near)
		}
	}
	if match, diffAt, _ := compareReadback("f(x)", "1\nf()x)", true); match || diffAt != 2 {
		t.Fatalf("view text rewrites must still be reported, got match=%v at %d", match, diffAt)
	}
	if _, err := ParseBrowserActOps([]any{map[string]any{"op": "replace_text", "text": "Name"}}); err == nil {
		t.Fatal("replace_text without value or selector must be rejected instead of clearing the matched field")
	}
}
