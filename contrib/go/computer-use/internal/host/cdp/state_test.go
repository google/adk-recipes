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
	"strings"
	"testing"

	"github.com/coder/websocket"
)

func TestShouldRedactControl(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		ctrl BrowserControlState
		want bool
	}{
		{"password_input", BrowserControlState{Tag: "input", Type: "password", Value: "s3cr3t"}, true},
		{"cc_number", BrowserControlState{Tag: "input", Type: "text", Autocomplete: "cc-number", Value: "4111"}, true},
		{
			"section_cc_csc",
			BrowserControlState{
				Tag:          "input",
				Type:         "text",
				Autocomplete: "section-billing billing cc-csc",
				Value:        "123",
			},
			true,
		},
		{
			"one_time_code",
			BrowserControlState{Tag: "input", Type: "text", Autocomplete: "one-time-code", Value: "999888"},
			true,
		},
		{
			"current_password",
			BrowserControlState{Tag: "input", Type: "text", Autocomplete: "current-password", Value: "pw"},
			true,
		},
		{
			"normal_email",
			BrowserControlState{Tag: "input", Type: "email", Autocomplete: "email", Value: "a@b.test"},
			false,
		},
		{"normal_select", BrowserControlState{Tag: "select", Label: "Lines", Value: "3"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ShouldRedactControl(tc.ctrl); got != tc.want {
				t.Fatalf("ShouldRedactControl(%+v) = %v, want %v", tc.ctrl, got, tc.want)
			}
			redacted := RedactControlValue(tc.ctrl)
			if tc.want && tc.ctrl.Value != "" && redacted != "<redacted>" {
				t.Fatalf("RedactControlValue = %q, want <redacted>", redacted)
			}
			if !tc.want && redacted != tc.ctrl.Value {
				t.Fatalf("RedactControlValue = %q, want %q", redacted, tc.ctrl.Value)
			}
		})
	}
	emptyPwd := BrowserControlState{Tag: "input", Type: "password", Value: ""}
	if got := RedactControlValue(emptyPwd); got != "" {
		t.Fatalf("empty password redacted to %q, want empty", got)
	}
}

func TestAttachedInspectorInspectStateMockCDP(t *testing.T) {
	t.Parallel()

	checked := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/json/version" {
			_ = json.NewEncoder(w).Encode(map[string]string{
				"webSocketDebuggerUrl": "ws://127.0.0.1:9222/devtools/browser/state-mock",
			})
			return
		}
		if r.URL.Path == "/devtools/browser/state-mock" {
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
				if err := json.Unmarshal(data, &req); err != nil {
					continue
				}
				var result any
				switch req.Method {
				case "Target.getTargets":
					result = map[string]any{
						"targetInfos": []map[string]any{
							{
								"targetId": "p-1",
								"type":     "page",
								"title":    "Configure",
								"url":      "http://example.test/form",
							},
						},
					}
				case "Target.attachToTarget":
					result = map[string]any{"sessionId": "sess-state"}
				case "Target.detachFromTarget":
					result = map[string]any{}
				case "Runtime.evaluate":
					expr, _ := req.Params["expression"].(string)
					if !strings.Contains(expr, "live_regions") {
						t.Errorf("expected InspectState JS expression, got: %s", expr[:min(len(expr), 80)])
					}
					payload := BrowserStateSnapshot{
						URL:   "http://example.test/form#step2",
						Title: "Configure - Step 2",
						Controls: []BrowserControlState{
							{ID: "qty", Tag: "select", Label: "Lines", Value: "3"},
							{
								ID:      "opt-a",
								Name:    "tier",
								Tag:     "input",
								Type:    "radio",
								Label:   "Tier Plus",
								Checked: &checked,
							},
							{ID: "pw", Tag: "input", Type: "password", Label: "Password", Value: "should-be-redacted"},
							{
								ID:           "card",
								Tag:          "input",
								Type:         "text",
								Autocomplete: "cc-number",
								Label:        "Card",
								Value:        "4111222233334444",
							},
						},
						LiveRegions: []BrowserLiveRegion{
							{Role: "alert", Text: "ZIP code required"},
						},
					}
					b, _ := json.Marshal(payload)
					result = map[string]any{"result": map[string]any{"type": "string", "value": string(b)}}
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

	snap, err := ai.InspectState(context.Background(), -1, 150)
	if err != nil {
		t.Fatalf("InspectState: %v", err)
	}
	if snap.URL != "http://example.test/form#step2" || snap.Title != "Configure - Step 2" {
		t.Fatalf("unexpected tab metadata: %+v", snap)
	}
	if len(snap.Controls) != 4 {
		t.Fatalf("controls len = %d, want 4", len(snap.Controls))
	}
	if snap.Controls[2].Value != "<redacted>" || snap.Controls[3].Value != "<redacted>" {
		t.Fatalf(
			"expected Go defense-in-depth redaction, got pw=%q card=%q",
			snap.Controls[2].Value,
			snap.Controls[3].Value,
		)
	}
	if len(snap.LiveRegions) != 1 || snap.LiveRegions[0].Role != "alert" ||
		snap.LiveRegions[0].Text != "ZIP code required" {
		t.Fatalf("unexpected live regions: %+v", snap.LiveRegions)
	}
}
