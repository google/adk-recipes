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

package actions

import (
	"context"
	"testing"

	"github.com/google/adk-recipes/contrib/go/computer-use/internal/overlays"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/safety"
)

func TestExecutorSetsSemanticGhostCursorActionKinds(t *testing.T) {
	ov := overlays.NewStore()
	bridge := &fakeBridge{connected: true}
	var lastVisible *protocol.GhostCursor
	exec := NewExecutor(Config{
		Bridge:   bridge,
		Overlays: ov,
		Safety:   safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		OnOverlayChanged: func() {
			if s := ov.Snapshot(); s.Cursor != nil && s.Cursor.Visible {
				cp := *s.Cursor
				lastVisible = &cp
			}
		},
	})

	cases := []struct {
		kind     protocol.ActionKind
		args     map[string]any
		wantKind string
	}{
		{protocol.ActionClick, map[string]any{"x": 120, "y": 240}, "click"},
		{protocol.ActionDoubleClick, map[string]any{"x": 140, "y": 260}, "double_click"},
		{protocol.ActionRightClick, map[string]any{"x": 160, "y": 280}, "right_click"},
		{protocol.ActionDrag, map[string]any{"x": 180, "y": 300, "to_x": 400, "to_y": 300}, "drag"},
	}

	for _, tc := range cases {
		lastVisible = nil
		res := exec.Execute(context.Background(), protocol.ActionCommand{
			Kind:             tc.kind,
			FrameID:          1,
			Args:             tc.args,
			SkipDedupe:       true,
			SkipVisualVerify: true,
		})
		if !res.OK {
			t.Fatalf("%s failed: %+v", tc.kind, res)
		}
		if lastVisible == nil || !lastVisible.Visible || lastVisible.ActionKind != tc.wantKind {
			t.Fatalf("%s visible cursor = %+v, want visible with action_kind=%q", tc.kind, lastVisible, tc.wantKind)
		}
	}

	// Hard-deny floor block on SecureInput emits safety_blocked semantic ripple.
	execBlock := NewExecutor(Config{
		Bridge:   bridge,
		Overlays: ov,
		Safety:   safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		FrameSnapshot: func() FrameInfo {
			return FrameInfo{FrameID: 2, SecureInput: true, AXRole: "AXSecureTextField"}
		},
	})
	resBlk := execBlock.Execute(context.Background(), protocol.ActionCommand{
		Kind:       protocol.ActionClick,
		FrameID:    2,
		Args:       map[string]any{"x": 300, "y": 400},
		SkipDedupe: true,
	})
	if resBlk.Status != "blocked" {
		t.Fatalf("expected blocked status on SecureInput, got %+v", resBlk)
	}
	snap := ov.Snapshot()
	if snap.Cursor == nil || !snap.Cursor.Visible || snap.Cursor.ActionKind != "safety_blocked" {
		t.Fatalf("blocked cursor = %+v, want visible with action_kind=safety_blocked", snap.Cursor)
	}
}
