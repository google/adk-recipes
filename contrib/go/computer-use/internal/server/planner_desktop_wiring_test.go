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

package server

import (
	"context"
	"strings"
	"testing"

	"github.com/google/adk-recipes/contrib/go/computer-use/internal/desktop"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/jscanvas"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/store"
)

func TestHubWiresDesktopStateIntoPlannerJSCanvas(t *testing.T) {
	st, err := store.Open(t.TempDir() + "/hub-desktop.db")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	hub, err := NewHub(HubConfig{Store: st})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })

	hub.desktop.ApplyControlsSnapshot("Chrome", []desktop.Control{
		{ID: 1, Label: "Export CSV", Role: "AXButton", X: 420, Y: 180, W: 110, H: 32, Layer: "window"},
		{ID: 2, Label: "Refresh Data", Role: "AXButton", X: 560, Y: 180, W: 110, H: 32, Layer: "window"},
	}, nil, "", "window")

	res, err := hub.planner.JSCanvas().RunOneShot(context.Background(), jscanvas.BlockSpec{
		Producer: jscanvas.ProducerPlanner,
		Title:    "inspect-controls",
		Code:     "const list = await controls(); return list;",
	})
	if err != nil {
		t.Fatalf("RunOneShot controls(): %v", err)
	}
	if !res.OK {
		t.Fatalf("expected OK block result, got %+v", res)
	}
	items, ok := res.Result.([]any)
	if !ok || len(items) < 2 {
		t.Fatalf("expected live desktop controls returned by controls(), got %#v", res.Result)
	}
	joined := ""
	for _, raw := range items {
		if m, ok := raw.(map[string]any); ok {
			if lbl, _ := m["label"].(string); lbl != "" {
				joined += lbl + "|"
			}
		}
	}
	if !strings.Contains(joined, "Export CSV") || !strings.Contains(joined, "Refresh Data") {
		t.Fatalf("expected Export CSV and Refresh Data in controls(), got %q", joined)
	}
}
