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

package desktop_test

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/adk-recipes/contrib/go/computer-use/internal/desktop"
)

func strPtr(s string) *string { return &s }
func boolPtr(b bool) *bool    { return &b }
func intPtr(n int) *int       { return &n }
func i64Ptr(n int64) *int64   { return &n }

func TestApplyMetaFullAXSnapshotResetsOmittedFields(t *testing.T) {
	t.Parallel()

	st := desktop.NewState()

	// Seed full state including modal dialog, secure input, screen lock, and frame geometry.
	ch1 := st.ApplyMeta("ax_info", desktop.MetaUpdate{
		FocusedApp:    strPtr("System Settings"),
		FocusedWindow: strPtr("Privacy & Security"),
		AXRole:        strPtr("AXButton"),
		TargetLabel:   strPtr("Allow Always"),
		DialogText:    strPtr("Allow Screen Recording?"),
		Layer:         strPtr("sheet"),
		SecureInput:   boolPtr(true),
		ScreenLocked:  boolPtr(true),
		FrameID:       i64Ptr(42),
		Width:         intPtr(1440),
		Height:        intPtr(900),
	})
	if !ch1.Applied || ch1.ModalCleared {
		t.Fatalf("unexpected initial MetaChange: %+v", ch1)
	}
	if ch1.Snapshot.DialogText != "Allow Screen Recording?" || ch1.Snapshot.Layer != "sheet" ||
		!ch1.Snapshot.SecureInput ||
		!ch1.Snapshot.ScreenLocked {
		t.Fatalf("unexpected seeded snapshot: %+v", ch1.Snapshot)
	}

	// Next full "ax_info" omits DialogText, Layer, AXRole, TargetLabel, SecureInput -> all must reset.
	ch2 := st.ApplyMeta("ax_info", desktop.MetaUpdate{
		FocusedApp:    strPtr("Notes"),
		FocusedWindow: strPtr("Draft"),
	})
	if !ch2.Applied || !ch2.AppChanged || !ch2.WindowChanged || !ch2.ModalCleared || !ch2.WindowUpdated {
		t.Fatalf("expected full ax_info reset flags, got %+v", ch2)
	}
	snap := st.Snapshot()
	if snap.FocusedApp != "Notes" || snap.FocusedWindow != "Draft" {
		t.Fatalf("focus not updated: %+v", snap)
	}
	if snap.AXRole != "" || snap.TargetLabel != "" || snap.DialogText != "" || snap.Layer != "" || snap.SecureInput {
		t.Fatalf("omitted ax_info fields were not reset: %+v", snap)
	}
	// Frame geometry and ScreenLocked are outside AX focus fields and remain intact.
	if snap.FrameID != 42 || snap.Width != 1440 || snap.Height != 900 || !snap.ScreenLocked {
		t.Fatalf("frame geometry or screen_locked unexpectedly lost: %+v", snap)
	}
}

func TestApplyMetaFrameMetaFocusChangeAndExplicitClear(t *testing.T) {
	t.Parallel()

	st := desktop.NewState()

	// No-op empty frame_meta returns Applied=false.
	noop := st.ApplyMeta("frame_meta", desktop.MetaUpdate{})
	if noop.Applied {
		t.Fatalf("expected empty frame_meta to be no-op, got %+v", noop)
	}

	// Seed focus and modal dialog.
	st.ApplyMeta("ax_info", desktop.MetaUpdate{
		FocusedApp:    strPtr("Chrome"),
		FocusedWindow: strPtr("Checkout"),
		DialogText:    strPtr("Confirm purchase of $99?"),
		Layer:         strPtr("dialog"),
	})

	// Unrelated frame_meta on same app/window preserves modal state.
	same := st.ApplyMeta("frame_meta", desktop.MetaUpdate{
		FocusedApp:    strPtr("Chrome"),
		FocusedWindow: strPtr("Checkout"),
		FrameID:       i64Ptr(10),
		DisplayTimeMs: i64Ptr(123456),
		ChangedRect:   []float64{0.1, 0.2, 0.3, 0.4},
	})
	if !same.Applied || same.AppChanged || same.WindowChanged || same.ModalCleared || !same.FrameMetaUpdated {
		t.Fatalf("unexpected same-window frame_meta change: %+v", same)
	}
	if same.Snapshot.DialogText != "Confirm purchase of $99?" || same.Snapshot.Layer != "dialog" {
		t.Fatalf("same-window frame_meta unexpectedly cleared modal: %+v", same.Snapshot)
	}

	// Window switch clears stale DialogText and Layer.
	winSwitch := st.ApplyMeta("frame_meta", desktop.MetaUpdate{
		FocusedWindow: strPtr("Inbox"),
	})
	if !winSwitch.WindowChanged || !winSwitch.ModalCleared {
		t.Fatalf("expected window switch to clear modal, got %+v", winSwitch)
	}
	if winSwitch.Snapshot.DialogText != "" || winSwitch.Snapshot.Layer != "" {
		t.Fatalf("modal survived window switch: %+v", winSwitch.Snapshot)
	}

	// Re-seed modal, then verify app switch also clears it.
	st.ApplyMeta("frame_meta", desktop.MetaUpdate{
		DialogText: strPtr("Delete folder permanently?"),
		Layer:      strPtr("sheet"),
	})
	appSwitch := st.ApplyMeta("frame_meta", desktop.MetaUpdate{
		FocusedApp: strPtr("Finder"),
	})
	if !appSwitch.AppChanged || !appSwitch.ModalCleared {
		t.Fatalf("expected app switch to clear modal, got %+v", appSwitch)
	}
	if appSwitch.Snapshot.DialogText != "" || appSwitch.Snapshot.Layer != "" {
		t.Fatalf("modal survived app switch: %+v", appSwitch.Snapshot)
	}

	// Re-seed modal, then verify explicit empty strings clear it even on the same window.
	st.ApplyMeta("frame_meta", desktop.MetaUpdate{
		DialogText: strPtr("Move to Trash?"),
		Layer:      strPtr("popover"),
	})
	explicitClear := st.ApplyMeta("frame_meta", desktop.MetaUpdate{
		DialogText: strPtr(""),
		Layer:      strPtr(""),
	})
	if !explicitClear.ModalCleared || explicitClear.Snapshot.DialogText != "" || explicitClear.Snapshot.Layer != "" {
		t.Fatalf("explicit empty dialog/layer failed to clear modal: %+v", explicitClear)
	}
}

func TestApplyMetaSafetyStateUpdatesFlagsWithoutWipingFocus(t *testing.T) {
	t.Parallel()

	st := desktop.NewState()
	st.ApplyMeta("ax_info", desktop.MetaUpdate{
		FocusedApp:    strPtr("Terminal"),
		FocusedWindow: strPtr("bash"),
		DialogText:    strPtr("Approve sudo?"),
		Layer:         strPtr("dialog"),
	})

	ch := st.ApplyMeta("safety_state", desktop.MetaUpdate{
		ScreenLocked: boolPtr(true),
		SecureInput:  boolPtr(true),
	})
	if !ch.Applied || ch.ModalCleared {
		t.Fatalf("unexpected safety_state MetaChange: %+v", ch)
	}
	snap := st.Snapshot()
	if !snap.ScreenLocked || !snap.SecureInput {
		t.Fatalf("safety_state flags not applied: %+v", snap)
	}
	if snap.FocusedApp != "Terminal" || snap.FocusedWindow != "bash" || snap.DialogText != "Approve sudo?" ||
		snap.Layer != "dialog" {
		t.Fatalf("safety_state unexpectedly wiped focus/modal: %+v", snap)
	}

	// Clearing safety_state flags works cleanly.
	st.ApplyMeta("safety_state", desktop.MetaUpdate{
		ScreenLocked: boolPtr(false),
		SecureInput:  boolPtr(false),
	})
	snap2 := st.Snapshot()
	if snap2.ScreenLocked || snap2.SecureInput {
		t.Fatalf("safety_state flags failed to clear: %+v", snap2)
	}
}

func TestApplyControlsSnapshotClearsStaleModalAndSanitizes(t *testing.T) {
	t.Parallel()

	now := time.Unix(1000, 0)
	st := desktop.NewState(desktop.WithClock(func() time.Time { return now }))

	// Seed a stale modal dialog via ax_info.
	st.ApplyMeta("ax_info", desktop.MetaUpdate{
		FocusedApp:    strPtr("Chrome"),
		FocusedWindow: strPtr("Settings"),
		DialogText:    strPtr("Delete browsing data?"),
		Layer:         strPtr("dialog"),
	})

	// Build 105 raw controls (including an empty label and out-of-bounds coords) to verify <=96 cap & sanitization.
	raw := make([]desktop.Control, 0, 105)
	raw = append(raw, desktop.Control{Label: "   ", Role: "AXButton", X: 100, Y: 100}) // skipped
	raw = append(raw, desktop.Control{ID: 1, Label: "Save\n\"Now\"", Role: "AXButton", X: -50, Y: 1500, W: 120, H: 40})
	raw = append(raw, desktop.Control{ID: 2, Label: "ZeroOrigin", Role: "", X: 0, Y: 0}) // excluded from router
	for i := 3; i <= 104; i++ {
		raw = append(raw, desktop.Control{
			ID:    i,
			Label: fmt.Sprintf("Item %d", i),
			Role:  "AXMenuItem",
			X:     100 + (i%50)*10,
			Y:     200 + (i%50)*5,
		})
	}

	// Dialog-free controls snapshot MUST clear the stale modal dialog.
	ch := st.ApplyControlsSnapshot("Chrome\tBeta", raw, &desktop.Cursor{
		X:     412,
		Y:     290,
		Label: "Save",
		Role:  "AXButton",
	}, "", "")

	if !ch.ModalCleared {
		t.Fatalf("expected dialog-free controls snapshot to clear stale modal")
	}
	if ch.Snapshot.DialogText != "" || ch.Snapshot.Layer != "" {
		t.Fatalf("stale modal survived dialog-free controls snapshot: %+v", ch.Snapshot)
	}
	if !ch.SummaryChanged {
		t.Fatalf("expected SummaryChanged=true on first snapshot")
	}
	if len(ch.Controls) != 96 {
		t.Fatalf("controls count = %d, want 96", len(ch.Controls))
	}
	if ch.Controls[0].Label != "Save 'Now'" || ch.Controls[0].Role != "Button" || ch.Controls[0].X != 0 ||
		ch.Controls[0].Y != 1000 {
		t.Fatalf("first control not sanitized as expected: %+v", ch.Controls[0])
	}
	if ch.Controls[1].Role != "Control" {
		t.Fatalf("empty role fallback = %q, want Control", ch.Controls[1].Role)
	}
	if len(ch.RouterControls) != 24 {
		t.Fatalf("router controls count = %d, want 24", len(ch.RouterControls))
	}
	for _, rc := range ch.RouterControls {
		if rc.Ref == 2 {
			t.Fatalf("expected (0,0) control ref=2 excluded from RouterControls")
		}
	}
	if !strings.HasPrefix(ch.Summary, `App: Chrome Beta | [#1 Button "Save 'Now'" (0,1000)]`) {
		t.Fatalf("unexpected Summary format: %q", ch.Summary)
	}
	if len(ch.Summary) > 720 {
		t.Fatalf("Summary exceeded 720 bytes: len=%d", len(ch.Summary))
	}
	wantCursor := `Cursor at (412, 290) over [Button "Save"]`
	if ch.CursorSummary != wantCursor || st.CursorSummary() != wantCursor {
		t.Fatalf("CursorSummary = %q / %q, want %q", ch.CursorSummary, st.CursorSummary(), wantCursor)
	}

	// Re-applying an identical snapshot sets SummaryChanged=false.
	chSame := st.ApplyControlsSnapshot("Chrome\tBeta", raw, &desktop.Cursor{X: 412, Y: 290}, "", "")
	if chSame.SummaryChanged {
		t.Fatalf("expected SummaryChanged=false for identical summary")
	}
	if st.CursorSummary() != "Cursor at (412, 290)" {
		t.Fatalf("unlabeled CursorSummary = %q", st.CursorSummary())
	}

	// A snapshot carrying dialog_text/layer updates Snapshot modal fields and formats layer=... in summary.
	chModal := st.ApplyControlsSnapshot("Finder", []desktop.Control{
		{ID: 1, Label: "Empty Trash", Role: "AXButton", X: 520, Y: 600},
	}, nil, "Are you sure you want to permanently erase items?", "sheet")
	if chModal.ModalCleared {
		t.Fatalf("expected ModalCleared=false when modal is set")
	}
	if chModal.Snapshot.DialogText != "Are you sure you want to permanently erase items?" ||
		chModal.Snapshot.Layer != "sheet" {
		t.Fatalf("modal fields not propagated from controls snapshot: %+v", chModal.Snapshot)
	}
	if !strings.Contains(chModal.Summary, "layer=sheet") {
		t.Fatalf("expected layer=sheet in summary, got %q", chModal.Summary)
	}
	if st.CursorSummary() != "" {
		t.Fatalf("expected empty CursorSummary for nil cursor, got %q", st.CursorSummary())
	}
}

func TestLookupByRefAndLabelAndTTL(t *testing.T) {
	t.Parallel()

	now := time.Unix(2000, 0)
	st := desktop.NewState(desktop.WithClock(func() time.Time { return now }))

	st.ApplyControlsSnapshot("Mail", []desktop.Control{
		{ID: 1, Label: "Send", Role: "AXButton", X: 100, Y: 200},
		{ID: 2, Label: "Send Later", Role: "AXButton", X: 150, Y: 200},
		{ID: 3, Label: "Archive", Role: "AXButton", X: 250, Y: 200},
		{ID: 4, Label: "Delete Draft", Role: "AXButton", X: 350, Y: 200},
		{ID: 5, Label: "Delete Account", Role: "AXButton", X: 450, Y: 200},
	}, &desktop.Cursor{X: 100, Y: 200}, "", "")

	// LookupByRef.
	c1, ok := st.LookupByRef(1)
	if !ok || c1.Label != "Send" || c1.X != 100 || c1.Y != 200 {
		t.Fatalf("LookupByRef(1) = (%+v, %v)", c1, ok)
	}
	if _, ok := st.LookupByRef(0); ok {
		t.Fatalf("LookupByRef(0) should fail")
	}
	if _, ok := st.LookupByRef(99); ok {
		t.Fatalf("LookupByRef(99) should fail")
	}

	// Exact case-insensitive match wins over substring ("send" matches "Send" exactly, not "Send Later").
	exact, ok := st.LookupByLabel("  sEnD ")
	if !ok || exact.ID != 1 {
		t.Fatalf("LookupByLabel(send) = (%+v, %v), want ID=1", exact, ok)
	}

	// Unique substring match succeeds.
	sub, ok := st.LookupByLabel("later")
	if !ok || sub.ID != 2 {
		t.Fatalf("LookupByLabel(later) = (%+v, %v), want ID=2", sub, ok)
	}

	// Ambiguous substring match ("delete" matches both Delete Draft and Delete Account) returns false.
	if c, ok := st.LookupByLabel("delete"); ok {
		t.Fatalf("expected ambiguous LookupByLabel(delete) to return false, got %+v", c)
	}

	// Empty query returns false.
	if _, ok := st.LookupByLabel("   "); ok {
		t.Fatalf("expected empty LookupByLabel to return false")
	}

	// Expire TTL (>15s): all lookups and summaries return empty/false.
	now = now.Add(desktop.DefaultControlsTTL + time.Second)
	if _, ok := st.LookupByRef(1); ok {
		t.Fatalf("expected stale LookupByRef to return false")
	}
	if _, ok := st.LookupByLabel("Archive"); ok {
		t.Fatalf("expected stale LookupByLabel to return false")
	}
	if got := st.ControlsSummary(); got != "" {
		t.Fatalf("expected stale ControlsSummary empty, got %q", got)
	}
	if got := st.CursorSummary(); got != "" {
		t.Fatalf("expected stale CursorSummary empty, got %q", got)
	}
	if got := st.Controls(); got != nil {
		t.Fatalf("expected stale Controls nil, got %+v", got)
	}
	if got := st.RouterControls(); got != nil {
		t.Fatalf("expected stale RouterControls nil, got %+v", got)
	}
}

func TestClearControlsResetAndDefensiveCopies(t *testing.T) {
	t.Parallel()

	st := desktop.NewState()
	st.ApplyMeta("ax_info", desktop.MetaUpdate{
		FocusedApp:    strPtr("Safari"),
		FocusedWindow: strPtr("Home"),
		ChangedRect:   []float64{1, 2, 3, 4},
	})
	st.ApplyControlsSnapshot("Safari", []desktop.Control{
		{ID: 1, Label: "Reload", Role: "AXButton", X: 50, Y: 50},
	}, &desktop.Cursor{X: 50, Y: 50}, "", "")

	// Mutating returned slices must not alter internal state.
	snap := st.Snapshot()
	snap.ChangedRect[0] = 999
	if st.Snapshot().ChangedRect[0] != 1 {
		t.Fatalf("Snapshot.ChangedRect aliased internal slice")
	}
	ctrls := st.Controls()
	ctrls[0].Label = "Mutated"
	if got, _ := st.LookupByRef(1); got.Label != "Reload" {
		t.Fatalf("Controls() aliased internal slice")
	}

	// ClearControls drops AX cache while keeping focus state.
	st.ClearControls()
	if st.ControlsSummary() != "" || st.CursorSummary() != "" || st.Controls() != nil {
		t.Fatalf("ClearControls did not clear cached controls")
	}
	if st.Snapshot().FocusedApp != "Safari" {
		t.Fatalf("ClearControls unexpectedly wiped focus state")
	}

	// Reset clears everything.
	st.Reset()
	if s := st.Snapshot(); s.FocusedApp != "" || s.FocusedWindow != "" || len(s.ChangedRect) != 0 {
		t.Fatalf("Reset did not clear focus state: %+v", s)
	}
}

func TestStateConcurrencyRaceFree(t *testing.T) {
	t.Parallel()

	st := desktop.NewState()
	var wg sync.WaitGroup

	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				switch (id + j) % 5 {
				case 0:
					st.ApplyMeta("ax_info", desktop.MetaUpdate{
						FocusedApp:    strPtr(fmt.Sprintf("App%d", j%3)),
						FocusedWindow: strPtr(fmt.Sprintf("Win%d", j%4)),
						DialogText:    strPtr("Confirm action?"),
						Layer:         strPtr("dialog"),
					})
				case 1:
					st.ApplyMeta("frame_meta", desktop.MetaUpdate{
						FocusedWindow: strPtr(fmt.Sprintf("Win%d", (j+1)%4)),
						FrameID:       i64Ptr(int64(j + 1)),
						ChangedRect:   []float64{0, 0, 1, 1},
					})
				case 2:
					st.ApplyMeta("safety_state", desktop.MetaUpdate{
						ScreenLocked: boolPtr(j%2 == 0),
						SecureInput:  boolPtr(j%3 == 0),
					})
				case 3:
					st.ApplyControlsSnapshot("App0", []desktop.Control{
						{ID: 1, Label: "Submit", Role: "AXButton", X: 200, Y: 300},
						{ID: 2, Label: "Cancel", Role: "AXButton", X: 300, Y: 300},
					}, &desktop.Cursor{X: 200, Y: 300, Label: "Submit", Role: "AXButton"}, "", "")
				case 4:
					if j%10 == 0 {
						st.Reset()
					} else {
						st.ClearControls()
					}
				}
			}
		}(i)
	}

	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 150; j++ {
				_ = st.Snapshot()
				_, _ = st.LookupByRef(1)
				_, _ = st.LookupByLabel("Submit")
				_ = st.ControlsSummary()
				_ = st.CursorSummary()
				_ = st.Controls()
				_ = st.RouterControls()
			}
		}()
	}

	wg.Wait()
}

func TestControlAtReturnsSmallestAreaFreshControl(t *testing.T) {
	t.Parallel()

	now := time.Unix(2000, 0)
	st := desktop.NewState(desktop.WithClock(func() time.Time { return now }), desktop.WithControlsTTL(5*time.Second))

	// Empty cache returns false.
	if _, ok := st.ControlAt(500, 500); ok {
		t.Fatal("expected ControlAt false on empty cache")
	}

	st.ApplyControlsSnapshot("Chrome", []desktop.Control{
		// Equal-area overlap: background button before any modal layer control.
		{ID: 5, Label: "BackgroundBtn", Role: "AXButton", X: 200, Y: 200, W: 40, H: 20},
		// Large container covering (300..700, 300..700).
		{ID: 1, Label: "Dialog Container", Role: "AXGroup", X: 500, Y: 500, W: 400, H: 400, Layer: "dialog"},
		// Smaller Delete button inside container covering (560..640, 580..620).
		{ID: 2, Label: "Delete", Role: "AXButton", X: 600, Y: 600, W: 80, H: 40, Layer: "dialog"},
		// Smaller Cancel button covering (360..440, 580..620).
		{ID: 3, Label: "Cancel", Role: "AXButton", X: 400, Y: 600, W: 80, H: 40, Layer: "dialog"},
		// Zero-sized control must be ignored even at exact center.
		{ID: 4, Label: "ZeroSize", Role: "AXButton", X: 100, Y: 100, W: 0, H: 0},
		// Equal-area overlap: modal layer wins tie over background.
		{ID: 6, Label: "ModalBtn", Role: "AXButton", X: 200, Y: 200, W: 40, H: 20, Layer: "dialog"},
	}, nil, "Delete all files? This cannot be undone.", "")

	// Smallest-area Delete button wins over enclosing container.
	got, ok := st.ControlAt(600, 600)
	if !ok || got.Label != "Delete" || got.Role != "Button" {
		t.Fatalf("ControlAt(600,600) = (%+v, %v), want Delete/Button", got, ok)
	}
	// Edge of Delete button (600 + 80/2 = 640, 600 - 40/2 = 580) is included.
	if got, ok := st.ControlAt(640, 580); !ok || got.Label != "Delete" {
		t.Fatalf("ControlAt(640,580) = (%+v, %v), want Delete", got, ok)
	}
	// Just outside Delete button falls back to enclosing container.
	if got, ok := st.ControlAt(641, 600); !ok || got.Label != "Dialog Container" {
		t.Fatalf("ControlAt(641,600) = (%+v, %v), want Dialog Container", got, ok)
	}
	// Cancel button resolved accurately.
	if got, ok := st.ControlAt(400, 600); !ok || got.Label != "Cancel" {
		t.Fatalf("ControlAt(400,600) = (%+v, %v), want Cancel", got, ok)
	}
	// Zero-sized control ignored.
	if _, ok := st.ControlAt(100, 100); ok {
		t.Fatal("expected zero-sized control to be ignored")
	}
	// Equal-area tie prefers modal layer.
	if got, ok := st.ControlAt(200, 200); !ok || got.Label != "ModalBtn" {
		t.Fatalf("ControlAt(200,200) = (%+v, %v), want ModalBtn", got, ok)
	}
	// Out-of-bounds coordinates return false.
	if _, ok := st.ControlAt(-1, 500); ok {
		t.Fatal("expected negative coord to return false")
	}
	if _, ok := st.ControlAt(1001, 500); ok {
		t.Fatal("expected >1000 coord to return false")
	}
	// Stale snapshot returns false.
	now = now.Add(6 * time.Second)
	if _, ok := st.ControlAt(600, 600); ok {
		t.Fatal("expected stale snapshot to return false")
	}
}

func TestStateDecisionControlsAndSameWindowKeepalive(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	st := desktop.NewState(desktop.WithClock(func() time.Time { return now }))

	app := "Google Chrome"
	win := "news.example.com"
	st.ApplyMeta("ax_info", desktop.MetaUpdate{FocusedApp: &app, FocusedWindow: &win})

	raw := make([]desktop.Control, 0, 70)
	for i := 1; i <= 70; i++ {
		raw = append(raw, desktop.Control{
			ID:    i,
			Label: fmt.Sprintf("Article Headline %02d", i),
			Role:  "link",
			X:     200 + (i%5)*120,
			Y:     150 + (i/5)*40,
			W:     100,
			H:     24,
		})
	}
	ch := st.ApplyControlsSnapshot(app, raw, nil, "", "")
	if len(ch.Controls) != 70 {
		t.Fatalf("controls count = %d, want 70", len(ch.Controls))
	}
	if len(st.Controls()) != 70 {
		t.Fatalf("stored Controls() count = %d, want 70", len(st.Controls()))
	}
	if c65, ok := st.LookupByRef(65); !ok || c65.Label != "Article Headline 65" {
		t.Fatalf("LookupByRef(65) = (%+v, %v), want Article Headline 65", c65, ok)
	}
	if c65, ok := st.LookupByLabel("Article Headline 65"); !ok || c65.ID != 65 {
		t.Fatalf("LookupByLabel(Article Headline 65) = (%+v, %v), want ID 65", c65, ok)
	}
	if len(st.ControlsSummary()) > 720 {
		t.Fatalf("compact ControlsSummary exceeded 720 bytes: %d", len(st.ControlsSummary()))
	}
	decSum := st.DecisionControlsSummary()
	if !strings.Contains(decSum, "Article Headline 65") {
		t.Fatalf("expected DecisionControlsSummary to include >32 web controls, len=%d", len(decSum))
	}

	// Advance 12s and send a same-window frame_meta heartbeat: controls stay fresh past 15s!
	now = now.Add(12 * time.Second)
	st.ApplyMeta("frame_meta", desktop.MetaUpdate{FocusedApp: &app, FocusedWindow: &win})
	now = now.Add(10 * time.Second) // 22s since snapshot, 10s since heartbeat
	if st.DecisionControlsSummary() == "" || len(st.Controls()) != 70 {
		t.Fatal("expected AX controls and DecisionControlsSummary to stay fresh on same-window heartbeat")
	}

	// Without heartbeat for >15s, expires cleanly.
	now = now.Add(desktop.DefaultControlsTTL + time.Second)
	if st.DecisionControlsSummary() != "" || st.Controls() != nil {
		t.Fatal("expected AX controls and DecisionControlsSummary to expire after TTL without heartbeat")
	}
}
