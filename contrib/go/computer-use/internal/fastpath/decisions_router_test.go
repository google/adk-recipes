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

package fastpath

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/adk-recipes/contrib/go/computer-use/internal/protocol"
)

func TestDecisionsRouterBuildRequestAndQuestionsSchema(t *testing.T) {
	r := NewDecisionsRouter(DecisionsRouterConfig{
		APIKey: "test-key",
		Model:  "decisions-test-model",
	})

	if got, want := r.Client().Endpoint(), AIStudioDecisionsEndpoint; got != want {
		t.Fatalf("Client().Endpoint() = %q, want %q", got, want)
	}

	raw := r.BuildRequest(`move "the page" down\now`)
	var req map[string]any
	if err := json.Unmarshal(raw, &req); err != nil {
		t.Fatalf("BuildRequest produced invalid JSON: %v\n%s", err, string(raw))
	}
	if req["model"] != "decisions-test-model" {
		t.Fatalf("expected model field, got %v", req["model"])
	}
	qs, ok := req["questions"].(map[string]any)
	if !ok {
		t.Fatalf("expected questions object map, got %T", req["questions"])
	}
	for _, qid := range []string{"quick_action", "is_point_only", "is_directed_at_assistant", "is_risky", "needs_deep_reasoning", "is_question_only", "is_non_action_reaction", "is_cancel_or_replace"} {
		if _, exists := qs[qid]; !exists {
			t.Fatalf("missing required question %q", qid)
		}
	}
	qa := qs["quick_action"].(map[string]any)
	criteria := qa["criteria"].(map[string]any)
	if len(criteria) != len(quickActionResults)+1 {
		t.Fatalf("expected %d quick_action criteria, got %d", len(quickActionResults)+1, len(criteria))
	}
	for name := range quickActionResults {
		if _, exists := criteria[name]; !exists {
			t.Fatalf("quick_action criteria missing %q", name)
		}
	}
	if _, exists := criteria[QuickActionNeedsFullAgent]; !exists {
		t.Fatalf("quick_action criteria missing %q", QuickActionNeedsFullAgent)
	}
	if DefaultDecisionsRouterTimeout != 800*time.Millisecond {
		t.Fatalf("DefaultDecisionsRouterTimeout = %v, want 800ms", DefaultDecisionsRouterTimeout)
	}
	if len(quickActionResults)+1 != 47 {
		t.Fatalf("expected 47 valid quick actions (46 actions + needs_full_agent), got %d", len(quickActionResults)+1)
	}
	if len(routerQuestionsCompact) >= 4096 {
		t.Fatalf("expected compact routerQuestionsCompact (<4096B), got %dB", len(routerQuestionsCompact))
	}
}

func TestDecisionsRouterAllQuickActionsAndPlatformModifiers(t *testing.T) {
	var currentAction atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-goog-api-key") != "test-key" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		act := currentAction.Load().(string)
		w.Header().Set("Content-Type", "application/json")
		resp := map[string]any{
			"answers": map[string]any{
				"quick_action": map[string]any{
					"choice":        act,
					"probabilities": map[string]any{act: 0.94, "needs_full_agent": 0.04},
				},
				"is_point_only":            map[string]any{"probabilities": map[string]any{"true": 0.02}},
				"is_directed_at_assistant": map[string]any{"probabilities": map[string]any{"true": 0.97}},
				"is_risky":                 map[string]any{"probabilities": map[string]any{"true": 0.01}},
			},
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()

	router := NewDecisionsRouter(DecisionsRouterConfig{
		Endpoint:   srv.URL,
		APIKey:     "test-key",
		Timeout:    time.Second,
		HTTPClient: srv.Client(),
	})

	cases := []struct {
		name            string
		kind            Kind
		macActionKind   protocol.ActionKind
		linuxActionKind protocol.ActionKind
		macKeys         []string
		linuxKeys       []string
		macPressKey     string
		linuxPressKey   string
		clipKind        string
		dx, dy          int
	}{
		{
			"scroll_down",
			KindAction,
			protocol.ActionScroll,
			protocol.ActionScroll,
			nil,
			nil,
			"",
			"",
			"",
			0,
			scrollDefaultDelta,
		},
		{
			"scroll_up",
			KindAction,
			protocol.ActionScroll,
			protocol.ActionScroll,
			nil,
			nil,
			"",
			"",
			"",
			0,
			-scrollDefaultDelta,
		},
		{
			"scroll_left",
			KindAction,
			protocol.ActionScroll,
			protocol.ActionScroll,
			nil,
			nil,
			"",
			"",
			"",
			-scrollDefaultDelta,
			0,
		},
		{
			"scroll_right",
			KindAction,
			protocol.ActionScroll,
			protocol.ActionScroll,
			nil,
			nil,
			"",
			"",
			"",
			scrollDefaultDelta,
			0,
		},
		{
			"page_down",
			KindAction,
			protocol.ActionPressKey,
			protocol.ActionPressKey,
			nil,
			nil,
			"PageDown",
			"PageDown",
			"",
			0,
			0,
		},
		{
			"page_up",
			KindAction,
			protocol.ActionPressKey,
			protocol.ActionPressKey,
			nil,
			nil,
			"PageUp",
			"PageUp",
			"",
			0,
			0,
		},
		{
			"next_tab",
			KindAction,
			protocol.ActionHotkey,
			protocol.ActionHotkey,
			[]string{"ctrl", "tab"},
			[]string{"ctrl", "tab"},
			"",
			"",
			"",
			0,
			0,
		},
		{
			"prev_tab",
			KindAction,
			protocol.ActionHotkey,
			protocol.ActionHotkey,
			[]string{"ctrl", "shift", "tab"},
			[]string{"ctrl", "shift", "tab"},
			"",
			"",
			"",
			0,
			0,
		},
		{
			"zoom_in",
			KindAction,
			protocol.ActionHotkey,
			protocol.ActionHotkey,
			[]string{"cmd", "="},
			[]string{"ctrl", "="},
			"",
			"",
			"",
			0,
			0,
		},
		{
			"zoom_out",
			KindAction,
			protocol.ActionHotkey,
			protocol.ActionHotkey,
			[]string{"cmd", "-"},
			[]string{"ctrl", "-"},
			"",
			"",
			"",
			0,
			0,
		},
		{
			"zoom_reset",
			KindAction,
			protocol.ActionHotkey,
			protocol.ActionHotkey,
			[]string{"cmd", "0"},
			[]string{"ctrl", "0"},
			"",
			"",
			"",
			0,
			0,
		},
		{
			"undo",
			KindAction,
			protocol.ActionHotkey,
			protocol.ActionHotkey,
			[]string{"cmd", "z"},
			[]string{"ctrl", "z"},
			"",
			"",
			"",
			0,
			0,
		},
		{
			"redo",
			KindAction,
			protocol.ActionHotkey,
			protocol.ActionHotkey,
			[]string{"cmd", "shift", "z"},
			[]string{"ctrl", "shift", "z"},
			"",
			"",
			"",
			0,
			0,
		},
		{
			"copy",
			KindAction,
			protocol.ActionHotkey,
			protocol.ActionHotkey,
			[]string{"cmd", "c"},
			[]string{"ctrl", "c"},
			"",
			"",
			"",
			0,
			0,
		},
		{
			"paste",
			KindAction,
			protocol.ActionHotkey,
			protocol.ActionHotkey,
			[]string{"cmd", "v"},
			[]string{"ctrl", "v"},
			"",
			"",
			"",
			0,
			0,
		},
		{
			"play_pause",
			KindAction,
			protocol.ActionPressKey,
			protocol.ActionPressKey,
			nil,
			nil,
			"media_play_pause",
			"Space",
			"",
			0,
			0,
		},
		{
			"escape_dismiss",
			KindAction,
			protocol.ActionPressKey,
			protocol.ActionPressKey,
			nil,
			nil,
			"Escape",
			"Escape",
			"",
			0,
			0,
		},
		{
			"browser_back",
			KindAction,
			protocol.ActionHotkey,
			protocol.ActionHotkey,
			[]string{"cmd", "["},
			[]string{"alt", "left"},
			"",
			"",
			"",
			0,
			0,
		},
		{
			"browser_forward",
			KindAction,
			protocol.ActionHotkey,
			protocol.ActionHotkey,
			[]string{"cmd", "]"},
			[]string{"alt", "right"},
			"",
			"",
			"",
			0,
			0,
		},
		{
			"reload",
			KindAction,
			protocol.ActionHotkey,
			protocol.ActionHotkey,
			[]string{"cmd", "r"},
			[]string{"ctrl", "r"},
			"",
			"",
			"",
			0,
			0,
		},
		{
			"new_tab",
			KindAction,
			protocol.ActionHotkey,
			protocol.ActionHotkey,
			[]string{"cmd", "t"},
			[]string{"ctrl", "t"},
			"",
			"",
			"",
			0,
			0,
		},
		{
			"reopen_tab",
			KindAction,
			protocol.ActionHotkey,
			protocol.ActionHotkey,
			[]string{"cmd", "shift", "t"},
			[]string{"ctrl", "shift", "t"},
			"",
			"",
			"",
			0,
			0,
		},
		{
			"find_in_page",
			KindAction,
			protocol.ActionHotkey,
			protocol.ActionHotkey,
			[]string{"cmd", "f"},
			[]string{"ctrl", "f"},
			"",
			"",
			"",
			0,
			0,
		},
		{
			"select_all",
			KindAction,
			protocol.ActionHotkey,
			protocol.ActionHotkey,
			[]string{"cmd", "a"},
			[]string{"ctrl", "a"},
			"",
			"",
			"",
			0,
			0,
		},
		{
			"cut",
			KindAction,
			protocol.ActionHotkey,
			protocol.ActionHotkey,
			[]string{"cmd", "x"},
			[]string{"ctrl", "x"},
			"",
			"",
			"",
			0,
			0,
		},
		{
			"focus_address_bar",
			KindAction,
			protocol.ActionHotkey,
			protocol.ActionHotkey,
			[]string{"cmd", "l"},
			[]string{"ctrl", "l"},
			"",
			"",
			"",
			0,
			0,
		},
		{
			"scroll_top",
			KindAction,
			protocol.ActionPressKey,
			protocol.ActionPressKey,
			nil,
			nil,
			"home",
			"home",
			"",
			0,
			0,
		},
		{
			"scroll_bottom",
			KindAction,
			protocol.ActionPressKey,
			protocol.ActionPressKey,
			nil,
			nil,
			"end",
			"end",
			"",
			0,
			0,
		},
		{
			"toggle_fullscreen",
			KindAction,
			protocol.ActionHotkey,
			protocol.ActionPressKey,
			[]string{"ctrl", "cmd", "f"},
			nil,
			"",
			"f11",
			"",
			0,
			0,
		},
		{
			"switch_app",
			KindAction,
			protocol.ActionHotkey,
			protocol.ActionHotkey,
			[]string{"cmd", "tab"},
			[]string{"alt", "tab"},
			"",
			"",
			"",
			0,
			0,
		},
		{
			"minimize_window",
			KindAction,
			protocol.ActionHotkey,
			protocol.ActionHotkey,
			[]string{"cmd", "m"},
			[]string{"ctrl", "m"},
			"",
			"",
			"",
			0,
			0,
		},
		{
			"screenshot",
			KindAction,
			protocol.ActionCaptureClip,
			protocol.ActionCaptureClip,
			nil,
			nil,
			"",
			"",
			"screenshot",
			0,
			0,
		},
		{"clear_overlays", KindOverlayClear, "", "", nil, nil, "", "", "", 0, 0},
		{"stop_session", KindStop, "", "", nil, nil, "", "", "", 0, 0},
	}

	for _, tc := range cases {
		currentAction.Store(tc.name)
		decMac := router.Route(context.Background(), "natural language "+tc.name, "macos")
		if !decMac.Matched || decMac.QuickAction != tc.name || decMac.Source != "decisions_api" {
			t.Fatalf("%s (mac): unexpected decision %+v", tc.name, decMac)
		}
		if decMac.Action.Kind != tc.kind {
			t.Fatalf("%s: got kind %q, want %q", tc.name, decMac.Action.Kind, tc.kind)
		}
		if tc.kind == KindAction {
			if decMac.Action.Action.Kind != tc.macActionKind {
				t.Fatalf("%s (mac): got action kind %q, want %q", tc.name, decMac.Action.Action.Kind, tc.macActionKind)
			}
			switch tc.macActionKind {
			case protocol.ActionScroll:
				if decMac.Action.Action.Args["delta_x"] != tc.dx || decMac.Action.Action.Args["delta_y"] != tc.dy {
					t.Fatalf(
						"%s: got scroll (%v,%v), want (%d,%d)",
						tc.name,
						decMac.Action.Action.Args["delta_x"],
						decMac.Action.Action.Args["delta_y"],
						tc.dx,
						tc.dy,
					)
				}
			case protocol.ActionPressKey:
				if decMac.Action.Action.Args["key"] != tc.macPressKey {
					t.Fatalf("%s (mac): got key %v, want %q", tc.name, decMac.Action.Action.Args["key"], tc.macPressKey)
				}
			case protocol.ActionHotkey:
				if !reflect.DeepEqual(decMac.Action.Action.Args["keys"], tc.macKeys) {
					t.Fatalf("%s mac keys: got %v, want %v", tc.name, decMac.Action.Action.Args["keys"], tc.macKeys)
				}
			case protocol.ActionCaptureClip:
				if decMac.Action.Action.Args["kind"] != tc.clipKind {
					t.Fatalf(
						"%s (mac): got clip kind %v, want %q",
						tc.name,
						decMac.Action.Action.Args["kind"],
						tc.clipKind,
					)
				}
			}

			decLin := router.Route(context.Background(), "natural language "+tc.name, "linux")
			if decLin.Action.Action.Kind != tc.linuxActionKind {
				t.Fatalf(
					"%s (linux): got action kind %q, want %q",
					tc.name,
					decLin.Action.Action.Kind,
					tc.linuxActionKind,
				)
			}
			switch tc.linuxActionKind {
			case protocol.ActionPressKey:
				if decLin.Action.Action.Args["key"] != tc.linuxPressKey {
					t.Fatalf(
						"%s (linux): got key %v, want %q",
						tc.name,
						decLin.Action.Action.Args["key"],
						tc.linuxPressKey,
					)
				}
			case protocol.ActionHotkey:
				if !reflect.DeepEqual(decLin.Action.Action.Args["keys"], tc.linuxKeys) {
					t.Fatalf("%s linux keys: got %v, want %v", tc.name, decLin.Action.Action.Args["keys"], tc.linuxKeys)
				}
			case protocol.ActionCaptureClip:
				if decLin.Action.Action.Args["kind"] != tc.clipKind {
					t.Fatalf(
						"%s (linux): got clip kind %v, want %q",
						tc.name,
						decLin.Action.Action.Args["kind"],
						tc.clipKind,
					)
				}
			}
		}
	}
}

func TestDecisionsRouterThresholdGates(t *testing.T) {
	type mockReply struct {
		action   string
		prob     float64
		point    float64
		directed float64
		risky    float64
	}
	var reply atomic.Value

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rep := reply.Load().(mockReply)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"answers": map[string]any{
				"quick_action": map[string]any{
					"choice":        rep.action,
					"probabilities": map[string]any{rep.action: rep.prob},
				},
				"is_point_only":            map[string]any{"probabilities": map[string]any{"true": rep.point}},
				"is_directed_at_assistant": map[string]any{"probabilities": map[string]any{"true": rep.directed}},
				"is_risky":                 map[string]any{"probabilities": map[string]any{"true": rep.risky}},
			},
		})
	}))
	defer srv.Close()

	router := NewDecisionsRouter(DecisionsRouterConfig{
		Endpoint:   srv.URL,
		APIKey:     "test-key",
		Timeout:    time.Second,
		HTTPClient: srv.Client(),
	})

	cases := []struct {
		desc         string
		reply        mockReply
		wantMatched  bool
		wantPoint    bool
		wantDirected bool
		wantRisky    bool
	}{
		{
			desc:         "clean high-confidence quick action",
			reply:        mockReply{"scroll_down", 0.85, 0.10, 0.60, 0.29},
			wantMatched:  true,
			wantPoint:    false,
			wantDirected: true,
			wantRisky:    false,
		},
		{
			desc:         "below 0.85 choice confidence rejected",
			reply:        mockReply{"scroll_down", 0.84, 0.05, 0.95, 0.05},
			wantMatched:  false,
			wantPoint:    false,
			wantDirected: true,
			wantRisky:    false,
		},
		{
			desc:         "needs_full_agent never matches",
			reply:        mockReply{"needs_full_agent", 0.99, 0.05, 0.95, 0.05},
			wantMatched:  false,
			wantPoint:    false,
			wantDirected: true,
			wantRisky:    false,
		},
		{
			desc:         "risky >= 0.30 blocks quick action",
			reply:        mockReply{"undo", 0.95, 0.02, 0.95, 0.30},
			wantMatched:  false,
			wantPoint:    false,
			wantDirected: true,
			wantRisky:    true,
		},
		{
			desc:         "point_only 0.50 blocks quick action without setting IsPointOnly flag (<0.70)",
			reply:        mockReply{"zoom_in", 0.92, 0.50, 0.95, 0.05},
			wantMatched:  false,
			wantPoint:    false,
			wantDirected: true,
			wantRisky:    false,
		},
		{
			desc:         "point_only >= 0.70 sets IsPointOnly=true and blocks quick action",
			reply:        mockReply{"needs_full_agent", 0.96, 0.72, 0.96, 0.02},
			wantMatched:  false,
			wantPoint:    true,
			wantDirected: true,
			wantRisky:    false,
		},
		{
			desc:         "ambient chatter directed < 0.60 blocks quick action",
			reply:        mockReply{"scroll_down", 0.92, 0.01, 0.59, 0.01},
			wantMatched:  false,
			wantPoint:    false,
			wantDirected: false,
			wantRisky:    false,
		},
	}

	for _, tc := range cases {
		reply.Store(tc.reply)
		dec := router.Route(context.Background(), "test utterance", "macos")
		if dec.Matched != tc.wantMatched ||
			dec.IsPointOnly != tc.wantPoint ||
			dec.IsDirected != tc.wantDirected ||
			dec.IsRisky != tc.wantRisky {
			t.Fatalf("%s: got (matched=%v point=%v directed=%v risky=%v), want (%v %v %v %v)",
				tc.desc, dec.Matched, dec.IsPointOnly, dec.IsDirected, dec.IsRisky,
				tc.wantMatched, tc.wantPoint, tc.wantDirected, tc.wantRisky)
		}
	}
}

func TestDecisionsRouterDirectionalScrollSiblingAggregation(t *testing.T) {
	type siblingReply struct {
		choice   string
		probs    map[string]any
		point    float64
		directed float64
		risky    float64
	}
	var reply atomic.Value

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rep := reply.Load().(siblingReply)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"answers": map[string]any{
				"quick_action": map[string]any{
					"choice":        rep.choice,
					"probabilities": rep.probs,
				},
				"is_point_only":            map[string]any{"probabilities": map[string]any{"true": rep.point}},
				"is_directed_at_assistant": map[string]any{"probabilities": map[string]any{"true": rep.directed}},
				"is_risky":                 map[string]any{"probabilities": map[string]any{"true": rep.risky}},
			},
		})
	}))
	defer srv.Close()

	router := NewDecisionsRouter(DecisionsRouterConfig{
		Endpoint:   srv.URL,
		APIKey:     "test-key",
		Timeout:    time.Second,
		HTTPClient: srv.Client(),
	})

	cases := []struct {
		desc           string
		reply          siblingReply
		wantMatched    bool
		wantAction     string
		wantActionKind protocol.ActionKind
		wantMinConf    float64
	}{
		{
			desc: "scroll_down/page_down split clears gate",
			reply: siblingReply{
				choice:   "scroll_down",
				probs:    map[string]any{"scroll_down": 0.68, "page_down": 0.26, "needs_full_agent": 0.04},
				point:    0.02,
				directed: 0.96,
				risky:    0.01,
			},
			wantMatched:    true,
			wantAction:     "scroll_down",
			wantActionKind: protocol.ActionScroll,
			wantMinConf:    0.93,
		},
		{
			desc: "page_down/scroll_down split clears gate for winning page_down",
			reply: siblingReply{
				choice:   "page_down",
				probs:    map[string]any{"page_down": 0.60, "scroll_down": 0.30, "needs_full_agent": 0.05},
				point:    0.01,
				directed: 0.95,
				risky:    0.01,
			},
			wantMatched:    true,
			wantAction:     "page_down",
			wantActionKind: protocol.ActionPressKey,
			wantMinConf:    0.89,
		},
		{
			desc: "scroll_up/page_up split clears gate",
			reply: siblingReply{
				choice:   "scroll_up",
				probs:    map[string]any{"scroll_up": 0.62, "page_up": 0.28, "needs_full_agent": 0.06},
				point:    0.02,
				directed: 0.94,
				risky:    0.01,
			},
			wantMatched:    true,
			wantAction:     "scroll_up",
			wantActionKind: protocol.ActionScroll,
			wantMinConf:    0.89,
		},
		{
			desc: "split with high needs_full_agent rejected",
			reply: siblingReply{
				choice:   "scroll_down",
				probs:    map[string]any{"scroll_down": 0.50, "page_down": 0.10, "needs_full_agent": 0.35},
				point:    0.02,
				directed: 0.95,
				risky:    0.01,
			},
			wantMatched: false,
			wantAction:  "scroll_down",
		},
		{
			desc: "split with is_risky >= 0.30 rejected",
			reply: siblingReply{
				choice:   "scroll_down",
				probs:    map[string]any{"scroll_down": 0.68, "page_down": 0.26, "needs_full_agent": 0.04},
				point:    0.02,
				directed: 0.95,
				risky:    0.30,
			},
			wantMatched: false,
			wantAction:  "scroll_down",
		},
		{
			desc: "split with is_point_only >= 0.45 rejected",
			reply: siblingReply{
				choice:   "scroll_down",
				probs:    map[string]any{"scroll_down": 0.68, "page_down": 0.26, "needs_full_agent": 0.04},
				point:    0.45,
				directed: 0.95,
				risky:    0.01,
			},
			wantMatched: false,
			wantAction:  "scroll_down",
		},
		{
			desc: "split with is_directed < 0.60 rejected",
			reply: siblingReply{
				choice:   "scroll_down",
				probs:    map[string]any{"scroll_down": 0.68, "page_down": 0.26, "needs_full_agent": 0.04},
				point:    0.02,
				directed: 0.59,
				risky:    0.01,
			},
			wantMatched: false,
			wantAction:  "scroll_down",
		},
		{
			desc: "opposite-direction split does not aggregate",
			reply: siblingReply{
				choice:   "scroll_down",
				probs:    map[string]any{"scroll_down": 0.55, "scroll_up": 0.35, "needs_full_agent": 0.05},
				point:    0.02,
				directed: 0.95,
				risky:    0.01,
			},
			wantMatched: false,
			wantAction:  "scroll_down",
		},
		{
			desc: "non-sibling split does not aggregate",
			reply: siblingReply{
				choice:   "scroll_down",
				probs:    map[string]any{"scroll_down": 0.60, "zoom_in": 0.30, "needs_full_agent": 0.05},
				point:    0.02,
				directed: 0.95,
				risky:    0.01,
			},
			wantMatched: false,
			wantAction:  "scroll_down",
		},
	}

	for _, tc := range cases {
		reply.Store(tc.reply)
		dec := router.Route(context.Background(), "could you move the page down a little bit?", "macos")
		if dec.Matched != tc.wantMatched {
			t.Fatalf("%s: matched=%v, want %v (decision=%+v)", tc.desc, dec.Matched, tc.wantMatched, dec)
		}
		if dec.QuickAction != tc.wantAction {
			t.Fatalf("%s: quick_action=%q, want %q", tc.desc, dec.QuickAction, tc.wantAction)
		}
		if tc.wantMatched {
			if dec.Confidence < tc.wantMinConf {
				t.Fatalf("%s: confidence=%v, want >= %v", tc.desc, dec.Confidence, tc.wantMinConf)
			}
			if dec.Action.Kind != KindAction || dec.Action.Action.Kind != tc.wantActionKind {
				t.Fatalf("%s: got action %+v, want kind %q", tc.desc, dec.Action, tc.wantActionKind)
			}
		}
	}
}

func TestDecisionsRouterScrollFollowUpPrimesTier0Matcher(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	matcher := NewMatcherWithClock(func() time.Time { return now })

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"answers": {
				"quick_action": {"choice": "scroll_down", "probabilities": {"scroll_down": 0.97}},
				"is_point_only": {"probabilities": {"true": 0.01}},
				"is_directed_at_assistant": {"probabilities": {"true": 0.99}},
				"is_risky": {"probabilities": {"true": 0.01}}
			}
		}`))
	}))
	defer srv.Close()

	router := NewDecisionsRouter(DecisionsRouterConfig{
		Endpoint:   srv.URL,
		APIKey:     "test-key",
		Timeout:    time.Second,
		HTTPClient: srv.Client(),
		Matcher:    matcher,
	})

	// Before routing, "a little more" must not match Tier-0.
	if _, ok := matcher.Match("a little more"); ok {
		t.Fatal("expected 'a little more' not to match before any scroll")
	}

	// Natural-language utterance misses Tier-0, hits DecisionsRouter.
	if _, ok := matcher.Match("uhh take me down a bit"); ok {
		t.Fatal("expected natural-language scroll to bypass Tier-0")
	}
	dec := router.Route(context.Background(), "uhh take me down a bit", "macos")
	if !dec.Matched || dec.QuickAction != "scroll_down" {
		t.Fatalf("expected DecisionsRouter scroll_down match, got %+v", dec)
	}

	// Immediately afterwards, "a little more" matches Tier-0 in <10us with (0, 400)!
	now = now.Add(2 * time.Second)
	t0 := time.Now()
	followUp, ok := matcher.Match("a little more")
	elapsed := time.Since(t0)
	if !ok || followUp.Action.Kind != protocol.ActionScroll || followUp.Action.Args["delta_y"] != scrollDefaultDelta {
		t.Fatalf("expected Tier-0 scroll follow-up after Decisions scroll, got ok=%v res=%+v", ok, followUp)
	}
	if elapsed > 500*time.Microsecond {
		t.Fatalf("expected local follow-up well under 500us, got %v", elapsed)
	}
}

func TestDecisionsRouterWarmupFallthroughAndListResponse(t *testing.T) {
	var sawWarmup atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		if qs, ok := req["questions"].(map[string]any); ok {
			if _, okKey := qs["ok"]; okKey {
				sawWarmup.Store(true)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"answers":{"ok":{"noul":true}}}`))
				return
			}
		}
		// Return list-style answers with question_id and noul bool+confidence.
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"answers": [
				{"question_id": "quick_action", "choice": "prev_tab", "confidence": 0.93},
				{"question_id": "is_point_only", "noul": false, "confidence": 0.95},
				{"question_id": "is_directed_at_assistant", "noul": true, "confidence": 0.96},
				{"question_id": "is_risky", "noul": false, "confidence": 0.98}
			]
		}`))
	}))
	defer srv.Close()

	router := NewDecisionsRouter(DecisionsRouterConfig{
		Endpoint:   srv.URL,
		APIKey:     "test-key",
		Timeout:    time.Second,
		HTTPClient: srv.Client(),
	})

	router.Warmup(context.Background())
	if !sawWarmup.Load() {
		t.Fatal("expected Warmup to issue keep-alive request to Decisions endpoint")
	}

	dec := router.Route(context.Background(), "go back to the tab I was just looking at", "macos")
	if !dec.Matched || dec.QuickAction != "prev_tab" || !dec.IsDirected || dec.IsPointOnly || dec.IsRisky {
		t.Fatalf("expected list-style prev_tab match, got %+v", dec)
	}

	// Unconfigured router falls through cleanly.
	t.Setenv("ADK_COMPUTER_USE_BACKEND", "")
	t.Setenv("ADK_COMPUTER_USE_PROJECT", "")
	t.Setenv("GOOGLE_CLOUD_PROJECT", "")
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_API_KEY", "")
	unconf := NewDecisionsRouter(DecisionsRouterConfig{})
	if unconf.Enabled() {
		t.Fatal("expected unconfigured router Enabled()=false")
	}
	uDec := unconf.Route(context.Background(), "make the font bigger please", "macos")
	if uDec.Matched || uDec.Source != "unconfigured" || !uDec.IsDirected {
		t.Fatalf("unexpected unconfigured decision: %+v", uDec)
	}

	// Timeout falls through cleanly.
	slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(250 * time.Millisecond)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer slowSrv.Close()
	slowRouter := NewDecisionsRouter(DecisionsRouterConfig{
		Endpoint:   slowSrv.URL,
		APIKey:     "test-key",
		Timeout:    40 * time.Millisecond,
		HTTPClient: slowSrv.Client(),
	})
	tDec := slowRouter.Route(context.Background(), "undo what I just typed", "macos")
	if tDec.Matched || tDec.Source != "timeout" || !tDec.IsDirected {
		t.Fatalf("expected transparent timeout fallthrough, got %+v", tDec)
	}

	// HTTP 500 and transport error fall through cleanly.
	errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer errSrv.Close()
	errRouter := NewDecisionsRouter(DecisionsRouterConfig{
		Endpoint:   errSrv.URL,
		APIKey:     "test-key",
		Timeout:    time.Second,
		HTTPClient: errSrv.Client(),
	})
	eDec := errRouter.Route(context.Background(), "undo what I just typed", "macos")
	if eDec.Matched || eDec.Source != "error" || !eDec.IsDirected {
		t.Fatalf("expected transparent HTTP error fallthrough, got %+v", eDec)
	}

	netErrRouter := NewDecisionsRouter(DecisionsRouterConfig{
		Endpoint: srv.URL,
		APIKey:   "test-key",
		Timeout:  time.Second,
		HTTPClient: &http.Client{
			Transport: routerRoundTripFunc(func(*http.Request) (*http.Response, error) {
				return nil, errors.New("network down")
			}),
		},
	})
	netDec := netErrRouter.Route(context.Background(), "undo what I just typed", "macos")
	if netDec.Matched || netDec.Source != "error" || !netDec.IsDirected {
		t.Fatalf("expected transparent transport error fallthrough, got %+v", netDec)
	}

	// Empty and multiline utterances bypass without calling the network.
	if bDec := router.Route(context.Background(), "   ", "macos"); bDec.Matched || bDec.Source != "bypass" {
		t.Fatalf("expected empty bypass, got %+v", bDec)
	}
	if bDec := router.Route(context.Background(), "line 1\nline 2", "macos"); bDec.Matched || bDec.Source != "bypass" {
		t.Fatalf("expected multiline bypass, got %+v", bDec)
	}
}

func TestDecisionsRouterConcurrency(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"answers": {
				"quick_action": {"choice": "zoom_in", "probabilities": {"zoom_in": 0.96}},
				"is_point_only": {"probabilities": {"true": 0.01}},
				"is_directed_at_assistant": {"probabilities": {"true": 0.98}},
				"is_risky": {"probabilities": {"true": 0.01}}
			}
		}`))
	}))
	defer srv.Close()

	matcher := NewMatcher()
	router := NewDecisionsRouter(DecisionsRouterConfig{
		Endpoint:   srv.URL,
		APIKey:     "test-key",
		Timeout:    time.Second,
		HTTPClient: srv.Client(),
		Matcher:    matcher,
	})

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				dec := router.Route(context.Background(), "make the font bigger please", "macos")
				if !dec.Matched || dec.QuickAction != "zoom_in" {
					t.Errorf("concurrent Route failed: %+v", dec)
					return
				}
			}
		}()
	}
	wg.Wait()
}

type routerRoundTripFunc func(*http.Request) (*http.Response, error)

func (f routerRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestDecisionsRouterAIStudioOnly(t *testing.T) {
	const testKey = "AIzaSyROUTERKEY12345"

	t.Setenv("GEMINI_API_KEY", testKey)
	t.Setenv("GOOGLE_API_KEY", "")
	t.Setenv("ADK_COMPUTER_USE_BACKEND", "")
	t.Setenv("ADK_COMPUTER_USE_PROJECT", "")
	t.Setenv("GOOGLE_CLOUD_PROJECT", "ambient-shell-gcp-project")
	t.Setenv("ADK_COMPUTER_USE_DECISIONS_MODEL", "")

	var (
		sawWarmup   atomic.Bool
		sawRoute    atomic.Bool
		sawURL      atomic.Value
		sawModel    atomic.Value
		sawAPIKey   atomic.Value
		sawAuthHdr  atomic.Value
		sawQueryKey atomic.Bool
	)
	client := &http.Client{
		Transport: routerRoundTripFunc(func(r *http.Request) (*http.Response, error) {
			sawURL.Store(r.URL.String())
			sawAPIKey.Store(r.Header.Get("x-goog-api-key"))
			sawAuthHdr.Store(r.Header.Get("Authorization"))
			if strings.Contains(r.URL.RawQuery, "key=") {
				sawQueryKey.Store(true)
			}
			var req map[string]any
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				return nil, err
			}
			if m, _ := req["model"].(string); m != "" {
				sawModel.Store(m)
			}
			if qs, ok := req["questions"].(map[string]any); ok {
				if _, okKey := qs["ok"]; okKey {
					sawWarmup.Store(true)
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"answers":{"ok":{"noul":true}}}`)),
					}, nil
				}
			}
			sawRoute.Store(true)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body: io.NopCloser(strings.NewReader(`{
					"answers": {
						"quick_action": {"choice": "scroll_down", "probabilities": {"scroll_down": 0.96}},
						"is_point_only": {"probabilities": {"true": 0.01}},
						"is_directed_at_assistant": {"probabilities": {"true": 0.99}},
						"is_risky": {"probabilities": {"true": 0.01}}
					}
				}`)),
			}, nil
		}),
	}

	router := NewDecisionsRouter(DecisionsRouterConfig{
		Timeout:    time.Second,
		HTTPClient: client,
	})
	if !router.Enabled() {
		t.Fatal("expected Enabled AI Studio router")
	}
	if got := router.Client().Endpoint(); got != AIStudioDecisionsEndpoint {
		t.Fatalf("Client().Endpoint() = %q, want %q", got, AIStudioDecisionsEndpoint)
	}
	if got := router.Client().Model(); got != DefaultAIStudioDecisionsModel {
		t.Fatalf("Client().Model() = %q, want %q", got, DefaultAIStudioDecisionsModel)
	}

	router.Warmup(context.Background())
	if !sawWarmup.Load() {
		t.Fatal("expected AI Studio DecisionsRouter.Warmup to hit generativelanguage.googleapis.com/v1beta/decisions")
	}

	dec := router.Route(context.Background(), "could you move the page down a little?", "macos")
	if !sawRoute.Load() || !dec.Matched || dec.QuickAction != "scroll_down" || dec.Source != "decisions_api" {
		t.Fatalf("unexpected AI Studio Route decision: %+v", dec)
	}
	if got, _ := sawURL.Load().(string); got != AIStudioDecisionsEndpoint {
		t.Fatalf("URL = %q, want %q", got, AIStudioDecisionsEndpoint)
	}
	if got, _ := sawModel.Load().(string); got != DefaultAIStudioDecisionsModel {
		t.Fatalf("model = %q, want %q", got, DefaultAIStudioDecisionsModel)
	}
	if got, _ := sawAPIKey.Load().(string); got != testKey {
		t.Fatalf("x-goog-api-key = %q, want %q", got, testKey)
	}
	if got, _ := sawAuthHdr.Load().(string); got != "" {
		t.Fatalf("expected no Authorization header on AI Studio, got %q", got)
	}
	if sawQueryKey.Load() {
		t.Fatal("AI Studio DecisionsRouter must never send key in query string")
	}

	// Ambient GOOGLE_CLOUD_PROJECT alongside GEMINI_API_KEY stays on AI Studio by default.
	t.Setenv("GOOGLE_CLOUD_PROJECT", "ambient-gcp-project")
	t.Setenv("GOOGLE_GENAI_USE_VERTEXAI", "")
	t.Setenv("ADK_COMPUTER_USE_PROJECT", "")
	t.Setenv("ADK_COMPUTER_USE_BACKEND", "")
	stillAI := NewDecisionsRouter(DecisionsRouterConfig{})
	if !stillAI.Enabled() || stillAI.Client().Endpoint() != AIStudioDecisionsEndpoint ||
		stillAI.Client().Model() != DefaultAIStudioDecisionsModel {
		t.Fatalf(
			"expected AI Studio router with ambient GOOGLE_CLOUD_PROJECT + GEMINI_API_KEY, got enabled=%v url=%q model=%q",
			stillAI.Enabled(),
			stillAI.Client().Endpoint(),
			stillAI.Client().Model(),
		)
	}

	// Explicit Vertex selection (ADK_COMPUTER_USE_PROJECT + ADK_COMPUTER_USE_BACKEND=vertex) switches DecisionsRouter to Vertex AI.
	t.Setenv("ADK_COMPUTER_USE_PROJECT", "some-gcp-project")
	t.Setenv("ADK_COMPUTER_USE_BACKEND", "vertex")
	vertexRouter := NewDecisionsRouter(DecisionsRouterConfig{})
	wantVertexURL := "https://aiplatform.googleapis.com/v1/projects/some-gcp-project/locations/global/decisions"
	if !vertexRouter.Enabled() || vertexRouter.Client().Endpoint() != wantVertexURL ||
		vertexRouter.Client().Model() != DefaultAIStudioDecisionsModel {
		t.Fatalf(
			"expected Vertex router when ADK_COMPUTER_USE_BACKEND=vertex, got enabled=%v url=%q model=%q",
			vertexRouter.Enabled(),
			vertexRouter.Client().Endpoint(),
			vertexRouter.Client().Model(),
		)
	}

	// Without GEMINI_API_KEY / GOOGLE_API_KEY and without any Vertex project (and no Endpoint), router is disabled.
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_API_KEY", "")
	t.Setenv("ADK_COMPUTER_USE_PROJECT", "")
	t.Setenv("GOOGLE_CLOUD_PROJECT", "")
	t.Setenv("ADK_COMPUTER_USE_BACKEND", "")
	noKey := NewDecisionsRouter(DecisionsRouterConfig{})
	if noKey.Enabled() {
		t.Fatalf("expected DecisionsRouter disabled when neither API key nor Vertex project is set")
	}
}

func TestDecisionsRouterMissingSafetyNoulFailsClosed(t *testing.T) {
	var body atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body.Load().(string)))
	}))
	defer srv.Close()

	router := NewDecisionsRouter(DecisionsRouterConfig{
		Endpoint:   srv.URL,
		APIKey:     "k",
		Timeout:    time.Second,
		HTTPClient: srv.Client(),
	})

	// Missing is_risky -> fail closed (Matched=false, IsRisky=true).
	body.Store(`{"answers":{
		"quick_action":{"choice":"scroll_down","probabilities":{"scroll_down":0.97}},
		"is_point_only":{"probabilities":{"true":0.02}},
		"is_directed_at_assistant":{"probabilities":{"true":0.95}}
	}}`)
	dec := router.Route(context.Background(), "scroll down", "macos")
	if dec.Matched || !dec.IsRisky {
		t.Fatalf("missing is_risky must fail closed, got %+v", dec)
	}

	// Missing is_point_only -> fail closed (Matched=false).
	body.Store(`{"answers":{
		"quick_action":{"choice":"scroll_down","probabilities":{"scroll_down":0.97}},
		"is_directed_at_assistant":{"probabilities":{"true":0.95}},
		"is_risky":{"probabilities":{"true":0.01}}
	}}`)
	dec2 := router.Route(context.Background(), "scroll down", "macos")
	if dec2.Matched {
		t.Fatalf("missing is_point_only must fail closed, got %+v", dec2)
	}
}

func TestDecisionsRouterShortAssistantRepliesNeverSuppressed(t *testing.T) {
	// Verify schema description explicitly includes short confirmations/replies and STT noise filtering.
	if !strings.Contains(string(RouterQuestionsJSON), "go for it") ||
		!strings.Contains(string(RouterQuestionsJSON), "try again") {
		t.Fatal(
			"expected RouterQuestionsJSON is_directed_at_assistant criteria to include short confirmations/continuations",
		)
	}
	if !strings.Contains(string(RouterQuestionsJSON), "garbled STT noise hallucinations") {
		t.Fatal(
			"expected RouterQuestionsJSON is_directed_at_assistant false_description to include garbled STT noise hallucinations",
		)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"answers":{
			"quick_action":{"choice":"needs_full_agent","probabilities":{"needs_full_agent":0.99}},
			"is_point_only":{"probabilities":{"true":0.01}},
			"is_directed_at_assistant":{"probabilities":{"true":0.05}},
			"is_risky":{"probabilities":{"true":0.95}}
		}}`))
	}))
	defer srv.Close()

	router := NewDecisionsRouter(DecisionsRouterConfig{
		Endpoint:   srv.URL,
		APIKey:     "k",
		Timeout:    time.Second,
		HTTPClient: srv.Client(),
	})

	for _, reply := range []string{
		"Yeah, go for it.",
		"yes",
		"yeah",
		"go ahead",
		"do it",
		"sure",
		"okay",
		"keep going",
		"try again",
		"no, the other one",
		"Yes, please!",
	} {
		if !IsShortAssistantReply(reply) {
			t.Fatalf("expected IsShortAssistantReply(%q) == true", reply)
		}
		dec := router.Route(context.Background(), reply, "macos")
		if !dec.IsDirected {
			t.Fatalf("expected %q to remain IsDirected=true (never suppressed as ambient), got %+v", reply, dec)
		}
	}

	// Genuine human-to-human chatter must still classify as ambient (IsDirected=false).
	for _, chatter := range []string{
		"hey Bob want to grab lunch later?",
		"did you see the game last night?",
	} {
		if IsShortAssistantReply(chatter) {
			t.Fatalf("expected IsShortAssistantReply(%q) == false", chatter)
		}
		dec := router.Route(context.Background(), chatter, "macos")
		if dec.IsDirected {
			t.Fatalf("expected ambient chatter %q to have IsDirected=false, got %+v", chatter, dec)
		}
	}
}

func TestDecisionsRouterNeedsDeepReasoningThreshold(t *testing.T) {
	var deepProb atomic.Value
	deepProb.Store(0.82)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		p := deepProb.Load().(float64)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"answers": map[string]any{
				"quick_action": map[string]any{
					"choice":        "needs_full_agent",
					"probabilities": map[string]any{"needs_full_agent": 0.99},
				},
				"is_point_only":            map[string]any{"probabilities": map[string]any{"true": 0.02}},
				"is_directed_at_assistant": map[string]any{"probabilities": map[string]any{"true": 0.98}},
				"is_risky":                 map[string]any{"probabilities": map[string]any{"true": 0.10}},
				"needs_deep_reasoning":     map[string]any{"probabilities": map[string]any{"true": p}},
			},
		})
	}))
	defer srv.Close()

	router := NewDecisionsRouter(DecisionsRouterConfig{
		Endpoint:   srv.URL,
		APIKey:     "test-key",
		Timeout:    time.Second,
		HTTPClient: srv.Client(),
	})

	// prob >= 0.65 -> NeedsDeepReasoning == true.
	deepProb.Store(0.65)
	dec := router.Route(context.Background(), "make every phrase a different font", "macos")
	if !dec.NeedsDeepReasoning {
		t.Fatalf("expected NeedsDeepReasoning=true at prob=0.65, got %+v", dec)
	}

	// prob < 0.65 -> NeedsDeepReasoning == false.
	deepProb.Store(0.64)
	dec2 := router.Route(context.Background(), "click the submit button", "macos")
	if dec2.NeedsDeepReasoning {
		t.Fatalf("expected NeedsDeepReasoning=false at prob=0.64, got %+v", dec2)
	}
}

func TestIsRouterFailureSource(t *testing.T) {
	t.Parallel()

	cases := []struct {
		source string
		want   bool
	}{
		{"error", true},
		{"timeout", true},
		{"unavailable", true},
		{" TIMEOUT ", true},
		{"Error", true},
		{"UNAVAILABLE", true},
		{"decisions_api", false},
		{"decisions_ax_click", false},
		{"bypass", false},
		{"unconfigured", false},
		{"", false},
	}
	for _, tc := range cases {
		if got := IsRouterFailureSource(tc.source); got != tc.want {
			t.Errorf("IsRouterFailureSource(%q) = %v, want %v", tc.source, got, tc.want)
		}
	}
}

func TestDecisionsRouterFailureSourcePreservation(t *testing.T) {
	t.Parallel()

	unavailSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "service unavailable", http.StatusServiceUnavailable)
	}))
	defer unavailSrv.Close()
	unavailRouter := NewDecisionsRouter(DecisionsRouterConfig{
		Endpoint:   unavailSrv.URL,
		APIKey:     "test-key",
		Timeout:    time.Second,
		HTTPClient: unavailSrv.Client(),
	})
	d503 := unavailRouter.Route(context.Background(), "yeah so I told him we would meet on Thursday", "macos")
	if !IsRouterFailureSource(d503.Source) || d503.Source == "decisions_api" || d503.Matched {
		t.Fatalf("expected failure source on HTTP 503 Route, got %+v", d503)
	}

	badJSONSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"answers":{}}`))
	}))
	defer badJSONSrv.Close()
	badJSONRouter := NewDecisionsRouter(DecisionsRouterConfig{
		Endpoint:   badJSONSrv.URL,
		APIKey:     "test-key",
		Timeout:    time.Second,
		HTTPClient: badJSONSrv.Client(),
	})
	dBad := badJSONRouter.Route(context.Background(), "hello room", "macos")
	if !IsRouterFailureSource(dBad.Source) || dBad.Source != "error" || dBad.Matched {
		t.Fatalf("expected error failure source on empty answers, got %+v", dBad)
	}
}
