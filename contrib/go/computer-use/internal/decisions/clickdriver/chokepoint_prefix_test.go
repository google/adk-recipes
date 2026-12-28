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

package clickdriver

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/google/adk-recipes/contrib/go/computer-use/internal/decisions"
)

func longestCommonPrefixLen(a, b []byte) int {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	for i := 0; i < n; i++ {
		if a[i] != b[i] {
			return i
		}
	}
	return n
}

func TestKVCache_DecisionsStaticPrefixBeforeVolatile(t *testing.T) {
	t.Parallel()

	t.Run("EvaluateChunkChokepoint_static_prefix_identical", func(t *testing.T) {
		t.Parallel()
		var (
			mu     sync.Mutex
			bodies [][]byte
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			mu.Lock()
			bodies = append(bodies, raw)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"answers": map[string]any{
					"chunk_status": map[string]any{
						"choice":        "act_now",
						"probabilities": map[string]float64{"act_now": 0.95},
					},
					"action_kind": map[string]any{
						"choice":        "escalate_helium",
						"probabilities": map[string]float64{"escalate_helium": 0.92},
					},
					"is_risky":             map[string]any{"probabilities": map[string]float64{"true": 0.01}},
					"needs_verbal_answer":  map[string]any{"probabilities": map[string]float64{"true": 0.01}},
					"needs_deep_reasoning": map[string]any{"probabilities": map[string]float64{"true": 0.20}},
				},
			})
		}))
		defer srv.Close()

		cli := decisions.NewClient(decisions.Config{Endpoint: srv.URL, APIKey: "test-key"})
		boxes := []Box{
			{ID: "e000", Role: "button", Label: "STATIC_CTRL_SAVE", X1: 80, Y1: 180, X2: 140, Y2: 220},
			{ID: "e001", Role: "button", Label: "STATIC_CTRL_CANCEL", X1: 200, Y1: 180, X2: 260, Y2: 220},
		}
		baseReq := ChokepointRequest{
			ScreenContext: "STATIC_SCREEN_MARKER_991",
			CanvasTail:    "PLAN: STATIC_CANVAS_MARKER_882",
			Boxes:         boxes,
			PageText:      "STATIC_PAGETEXT_MARKER_773",
			Goal:          "Current goal: finish form",
			RecentContext: "Prior step completed",
			DisableHedge:  true,
		}

		req1 := baseReq
		req1.IsPartial = true
		req1.ActiveTurnRunning = false
		req1.Transcript = "VOLATILE_PARTIAL_UTTERANCE_111"
		_ = EvaluateChunkChokepoint(context.Background(), cli, req1)

		req2 := baseReq
		req2.IsPartial = false
		req2.ActiveTurnRunning = true
		req2.ActiveTurnGoal = "Active task"
		req2.Transcript = "VOLATILE_FINAL_UTTERANCE_222"
		_ = EvaluateChunkChokepoint(context.Background(), cli, req2)

		mu.Lock()
		defer mu.Unlock()
		if len(bodies) != 2 {
			t.Fatalf("expected 2 captured request bodies, got %d", len(bodies))
		}
		b0, b1 := string(bodies[0]), string(bodies[1])
		lcp := longestCommonPrefixLen(bodies[0], bodies[1])

		idxScreen := strings.Index(b0, "STATIC_SCREEN_MARKER_991")
		idxCanvas := strings.Index(b0, "STATIC_CANVAS_MARKER_882")
		idxCtrl := strings.Index(b0, "STATIC_CTRL_CANCEL")
		idxPage := strings.Index(b0, "STATIC_PAGETEXT_MARKER_773")
		idxUtter := strings.Index(b0, "VOLATILE_PARTIAL_UTTERANCE_111")

		if idxScreen < 0 || idxCanvas < 0 || idxCtrl < 0 || idxPage < 0 || idxUtter < 0 {
			t.Fatalf("missing markers in body: screen=%d canvas=%d ctrl=%d page=%d utter=%d",
				idxScreen, idxCanvas, idxCtrl, idxPage, idxUtter)
		}
		if idxScreen >= idxCanvas || idxCanvas >= idxCtrl || idxCtrl >= idxPage || idxPage >= idxUtter {
			t.Fatalf("unexpected static->volatile ordering: screen=%d canvas=%d ctrl=%d page=%d utter=%d",
				idxScreen, idxCanvas, idxCtrl, idxPage, idxUtter)
		}
		staticEnd := idxPage + len("STATIC_PAGETEXT_MARKER_773")
		if lcp < staticEnd {
			t.Fatalf("raw JSON shared prefix len = %d < staticEnd = %d\nb0=%s\nb1=%s", lcp, staticEnd, b0, b1)
		}
	})

	t.Run("EvaluateCanvasTick_stable_goal_and_canvas_before_volatile_and_image", func(t *testing.T) {
		t.Parallel()
		var (
			mu     sync.Mutex
			bodies [][]byte
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			mu.Lock()
			bodies = append(bodies, raw)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"answers": map[string]any{
					"slot_applies":  map[string]any{"probabilities": map[string]float64{"true": 0.90}},
					"click_applies": map[string]any{"probabilities": map[string]float64{"true": 0.10}},
					"is_risky":      map[string]any{"probabilities": map[string]float64{"true": 0.01}},
				},
			})
		}))
		defer srv.Close()

		cli := decisions.NewClient(decisions.Config{Endpoint: srv.URL, APIKey: "test-key"})
		jpg1 := makeTestJPEG(t, 320, 200)
		jpg2 := makeTestJPEG(t, 400, 240)

		_ = EvaluateCanvasTick(context.Background(), cli, CanvasTickRequest{
			Goal:         "STABLE_GOAL_MARKER_101",
			CanvasTail:   "PLAN: STABLE_CANVAS_MARKER_202\n> a1 [ ] wait for build",
			App:          "VOLATILE_APP_A",
			Window:       "VOLATILE_WIN_A",
			Dialog:       "VOLATILE_DLG_A",
			HasDialog:    true,
			Boxes:        []Box{{ID: "e000", Role: "button", Label: "VOLATILE_CTRL_A", X1: 40, Y1: 40, X2: 80, Y2: 60}},
			PageText:     "VOLATILE_PAGETEXT_A",
			SlotIDs:      []string{"a1"},
			FrameJPEG:    jpg1,
			WatchMode:    true,
			DisableHedge: true,
		})
		_ = EvaluateCanvasTick(context.Background(), cli, CanvasTickRequest{
			Goal:       "STABLE_GOAL_MARKER_101",
			CanvasTail: "PLAN: STABLE_CANVAS_MARKER_202\n> a1 [ ] wait for build",
			App:        "VOLATILE_APP_B",
			Window:     "VOLATILE_WIN_B",
			Dialog:     "VOLATILE_DLG_B",
			HasDialog:  true,
			Boxes: []Box{
				{ID: "e000", Role: "button", Label: "VOLATILE_CTRL_B", X1: 80, Y1: 80, X2: 120, Y2: 100},
			},
			PageText:     "VOLATILE_PAGETEXT_B",
			SlotIDs:      []string{"a1"},
			FrameJPEG:    jpg2,
			WatchMode:    true,
			DisableHedge: true,
		})

		mu.Lock()
		defer mu.Unlock()
		if len(bodies) != 2 {
			t.Fatalf("expected 2 captured request bodies, got %d", len(bodies))
		}
		b0 := string(bodies[0])
		lcp := longestCommonPrefixLen(bodies[0], bodies[1])

		idxGoal := strings.Index(b0, "STABLE_GOAL_MARKER_101")
		idxCanvas := strings.Index(b0, "STABLE_CANVAS_MARKER_202")
		idxApp := strings.Index(b0, "VOLATILE_APP_A")
		idxWin := strings.Index(b0, "VOLATILE_WIN_A")
		idxDlg := strings.Index(b0, "VOLATILE_DLG_A")
		idxCtrl := strings.Index(b0, "VOLATILE_CTRL_A")
		idxPage := strings.Index(b0, "VOLATILE_PAGETEXT_A")
		idxImage := strings.Index(b0, `"type":"image"`)

		if idxGoal < 0 || idxCanvas < 0 || idxApp < 0 || idxWin < 0 || idxDlg < 0 || idxCtrl < 0 || idxPage < 0 ||
			idxImage < 0 {
			t.Fatalf("missing markers: goal=%d canvas=%d app=%d win=%d dlg=%d ctrl=%d page=%d img=%d",
				idxGoal, idxCanvas, idxApp, idxWin, idxDlg, idxCtrl, idxPage, idxImage)
		}
		if idxGoal >= idxCanvas || idxCanvas >= idxApp || idxApp >= idxWin || idxWin >= idxDlg || idxDlg >= idxCtrl ||
			idxCtrl >= idxPage ||
			idxPage >= idxImage {
			t.Fatalf(
				"unexpected stable->volatile->image ordering: goal=%d canvas=%d app=%d win=%d dlg=%d ctrl=%d page=%d img=%d",
				idxGoal,
				idxCanvas,
				idxApp,
				idxWin,
				idxDlg,
				idxCtrl,
				idxPage,
				idxImage,
			)
		}
		stableEnd := idxCanvas + len("STABLE_CANVAS_MARKER_202")
		if lcp < stableEnd {
			t.Fatalf("raw JSON shared prefix len = %d < stableEnd = %d", lcp, stableEnd)
		}
	})
}
