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

package overlayrender

import (
	"testing"
	"time"

	"github.com/google/adk-recipes/contrib/go/computer-use/internal/overlays"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/protocol"
)

func alphaAt(f Frame, x, y int) byte {
	return f.Pix[(y*f.Width+x)*4+3]
}

func countNonZeroAlpha(f Frame) int {
	n := 0
	for i := 3; i < len(f.Pix); i += 4 {
		if f.Pix[i] > 0 {
			n++
		}
	}
	return n
}

func intPtr(v int) *int { return &v }

func TestRenderPrimitivesAndEmptySafety(t *testing.T) {
	// Empty / invalid bounds safety.
	if f := Render(protocol.OverlaySnapshot{}, 0, 0, PixelFormatBGRA); !f.Empty || len(f.Pix) != 0 {
		t.Fatalf("expected empty 0x0 frame, got %+v", f)
	}
	if f := Render(protocol.OverlaySnapshot{}, 320, 200, PixelFormatBGRA); !f.Empty || countNonZeroAlpha(f) != 0 {
		t.Fatalf("expected empty 320x200 frame with 0 opaque pixels")
	}

	cases := []struct {
		name string
		snap protocol.OverlaySnapshot
	}{
		{
			name: "circle",
			snap: protocol.OverlaySnapshot{
				Annotations: []protocol.Annotation{
					{
						ID:    "c1",
						Kind:  protocol.AnnotationCircle,
						X:     500,
						Y:     500,
						W:     140,
						H:     90,
						Color: "#3b82f6",
						Label: "Click",
					},
				},
			},
		},
		{
			name: "box_and_highlight",
			snap: protocol.OverlaySnapshot{
				Annotations: []protocol.Annotation{
					{ID: "b1", Kind: protocol.AnnotationBox, X: 100, Y: 100, W: 180, H: 90, Color: "#2563eb"},
					{ID: "h1", Kind: protocol.AnnotationHighlight, X: 400, Y: 200, W: 160, H: 80, Color: "#f59e0b"},
				},
			},
		},
		{
			name: "arrow",
			snap: protocol.OverlaySnapshot{
				Annotations: []protocol.Annotation{
					{
						ID:    "a1",
						Kind:  protocol.AnnotationArrow,
						X:     200,
						Y:     300,
						X2:    intPtr(650),
						Y2:    intPtr(500),
						Color: "#3b82f6",
					},
				},
			},
		},
		{
			name: "drag_path",
			snap: protocol.OverlaySnapshot{
				Annotations: []protocol.Annotation{
					{
						ID:     "d1",
						Kind:   protocol.AnnotationDragPath,
						X:      150,
						Y:      200,
						Points: [][2]int{{150, 200}, {420, 280}, {700, 420}},
						Color:  "#10b981",
						Label:  "Drag",
					},
				},
			},
		},
		{
			name: "step_unchecked_and_checked",
			snap: protocol.OverlaySnapshot{
				Annotations: []protocol.Annotation{
					{
						ID:         "s1",
						Kind:       protocol.AnnotationStep,
						X:          250,
						Y:          250,
						StepNumber: 1,
						Checked:    false,
						Label:      "Open",
					},
					{
						ID:         "s2",
						Kind:       protocol.AnnotationStep,
						X:          450,
						Y:          250,
						StepNumber: 2,
						Checked:    true,
						Label:      "Done",
					},
				},
			},
		},
		{
			name: "note_and_banner",
			snap: protocol.OverlaySnapshot{
				Annotations: []protocol.Annotation{
					{ID: "n1", Kind: protocol.AnnotationNote, X: 200, Y: 400, Label: "Check total", BgColor: "#fde047"},
				},
				Banner: &protocol.OverlayTextBanner{
					Text:    "Step 1 complete",
					BgColor: "#0f172a",
					FgColor: "#f8fafc",
				},
			},
		},
		{
			name: "stickers",
			snap: protocol.OverlaySnapshot{
				Annotations: []protocol.Annotation{
					{
						ID:      "st1",
						Kind:    protocol.AnnotationSticker,
						Sticker: "check",
						X:       200,
						Y:       250,
						W:       80,
						H:       80,
						Label:   "Done",
					},
					{ID: "st2", Kind: protocol.AnnotationSticker, Sticker: "star", X: 450, Y: 250, W: 80, H: 80},
					{ID: "st3", Kind: protocol.AnnotationSticker, Sticker: "rocket", X: 700, Y: 250, W: 80, H: 80},
				},
			},
		},
		{
			name: "shapes",
			snap: protocol.OverlaySnapshot{
				Annotations: []protocol.Annotation{
					{
						ID:    "sh1",
						Kind:  protocol.AnnotationShape,
						Shape: "diamond",
						X:     120,
						Y:     140,
						W:     140,
						H:     140,
						Color: "#8b5cf6",
					},
					{
						ID:    "sh2",
						Kind:  protocol.AnnotationShape,
						Shape: "double_arrow",
						X:     340,
						Y:     200,
						X2:    intPtr(620),
						Y2:    intPtr(200),
						Color: "#10b981",
					},
					{
						ID:    "sh3",
						Kind:  protocol.AnnotationShape,
						Shape: "star",
						X:     700,
						Y:     140,
						W:     120,
						H:     120,
						Color: "#f59e0b",
					},
				},
			},
		},
		{
			name: "textfields",
			snap: protocol.OverlaySnapshot{
				Annotations: []protocol.Annotation{
					{
						ID:      "tf1",
						Kind:    protocol.AnnotationTextField,
						Variant: "sticky",
						X:       100,
						Y:       120,
						W:       220,
						Title:   "Todo",
						Text:    "Verify build",
					},
					{
						ID:      "tf2",
						Kind:    protocol.AnnotationTextField,
						Variant: "code",
						X:       400,
						Y:       120,
						W:       260,
						Title:   "sh",
						Text:    "go test ./...",
					},
					{
						ID:      "tf3",
						Kind:    protocol.AnnotationTextField,
						Variant: "badge",
						X:       100,
						Y:       320,
						Text:    "READY",
						Color:   "#10b981",
					},
				},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := Render(tc.snap, 640, 360, PixelFormatBGRA)
			if f.Empty {
				t.Fatalf("%s: expected non-empty frame", tc.name)
			}
			if got := countNonZeroAlpha(f); got < 50 {
				t.Fatalf("%s: expected >=50 visible pixels, got %d", tc.name, got)
			}
		})
	}

	// Out-of-bounds coordinates must never panic.
	oob := protocol.OverlaySnapshot{
		Annotations: []protocol.Annotation{
			{ID: "oob1", Kind: protocol.AnnotationCircle, X: -200, Y: 1500, W: 500, H: 500},
			{ID: "oob2", Kind: protocol.AnnotationDragPath, Points: [][2]int{{-100, -100}, {1400, 1200}}},
		},
		Cursor: &protocol.GhostCursor{X: 1200, Y: -50, Visible: true, ActionKind: "safety_blocked", Label: "Blocked"},
	}
	_ = Render(oob, 320, 200, PixelFormatRGBA)
}

func TestRenderSpotlightDimsOutsideAndKeepsCutoutClear(t *testing.T) {
	snap := protocol.OverlaySnapshot{
		Annotations: []protocol.Annotation{{
			ID:    "spot-1",
			Kind:  protocol.AnnotationSpotlight,
			X:     350,
			Y:     350,
			W:     300,
			H:     300,
			Color: "#3b82f6",
		}},
	}
	f := Render(snap, 400, 400, PixelFormatBGRA)
	if aOut := alphaAt(f, 10, 10); aOut < 100 {
		t.Fatalf("expected spotlight outside pixel (10,10) dimmed (alpha>=100), got %d", aOut)
	}
	if aIn := alphaAt(f, 200, 200); aIn != 0 {
		t.Fatalf("expected spotlight center cutout (200,200) completely clear (alpha=0), got %d", aIn)
	}
}

func TestRenderActionCodedCursorRipplesAndBGRAOrder(t *testing.T) {
	tests := []struct {
		kind  string
		wantR byte
		wantG byte
		wantB byte
	}{
		{"click", 37, 99, 235},
		{"right_click", 245, 158, 11},
		{"drag", 16, 185, 129},
		{"safety_blocked", 244, 63, 94},
	}
	for _, tc := range tests {
		f := Render(protocol.OverlaySnapshot{
			Cursor: &protocol.GhostCursor{X: 500, Y: 500, Visible: true, ActionKind: tc.kind},
		}, 400, 400, PixelFormatBGRA)
		// Check ring pixel at (200 + 16, 200) -> premultiplied BGRA matches expected action color channel dominance.
		idx := (200*400 + 216) * 4
		b, g, r, a := f.Pix[idx+0], f.Pix[idx+1], f.Pix[idx+2], f.Pix[idx+3]
		if a == 0 {
			t.Fatalf("action=%s: expected non-zero ripple ring alpha at (216,200)", tc.kind)
		}
		if tc.wantB > tc.wantR && b <= r {
			t.Fatalf("action=%s: expected blue-dominant BGRA ripple, got B=%d G=%d R=%d A=%d", tc.kind, b, g, r, a)
		}
		if tc.wantG > tc.wantR && tc.wantG > tc.wantB && g <= b {
			t.Fatalf("action=%s: expected green-dominant BGRA ripple, got B=%d G=%d R=%d A=%d", tc.kind, b, g, r, a)
		}
		if tc.wantR > tc.wantB && r <= b {
			t.Fatalf("action=%s: expected red/amber-dominant BGRA ripple, got B=%d G=%d R=%d A=%d", tc.kind, b, g, r, a)
		}
	}
}

func TestParseOverlaySnapshotVariants(t *testing.T) {
	snap, ok := ParseOverlaySnapshot(
		[]byte(
			`{"type":"overlay","payload":{"type":"snapshot","snapshot":{"version":7,"annotations":[{"id":"a1","kind":"box","x":10,"y":20,"w":50,"h":30}]}}}`,
		),
	)
	if !ok || snap.Version != 7 || len(snap.Annotations) != 1 || snap.Annotations[0].ID != "a1" {
		t.Fatalf("unexpected parsed payload snapshot: ok=%v snap=%+v", ok, snap)
	}
	cleared, ok := ParseOverlaySnapshot([]byte(`{"type":"overlay","payload":{"type":"clear"}}`))
	if !ok || !IsEmptySnapshot(cleared) {
		t.Fatalf("expected empty snapshot on clear, ok=%v snap=%+v", ok, cleared)
	}
	if _, ok := ParseOverlaySnapshot([]byte(`{"type":"ping"}`)); ok {
		t.Fatal("non-overlay frame must return ok=false")
	}
}

func TestRender1280x720PerformanceBudget(t *testing.T) {
	snap := protocol.OverlaySnapshot{
		Annotations: []protocol.Annotation{
			{ID: "spot", Kind: protocol.AnnotationSpotlight, X: 300, Y: 250, W: 360, H: 280, Color: "#3b82f6"},
			{
				ID:    "c1",
				Kind:  protocol.AnnotationCircle,
				X:     480,
				Y:     390,
				W:     120,
				H:     80,
				Color: "#3b82f6",
				Label: "Target",
			},
			{
				ID:    "d1",
				Kind:  protocol.AnnotationDragPath,
				X:     180,
				Y:     600,
				X2:    intPtr(480),
				Y2:    intPtr(390),
				Color: "#10b981",
			},
			{ID: "s1", Kind: protocol.AnnotationStep, X: 300, Y: 250, StepNumber: 1, Checked: true, Label: "Verified"},
		},
		Banner: &protocol.OverlayTextBanner{Text: "Moving file into target folder"},
		Cursor: &protocol.GhostCursor{X: 480, Y: 390, Visible: true, ActionKind: "drag", Label: "Dragging"},
	}
	// Warmup once, then measure median of 3 runs.
	_ = Render(snap, 1280, 720, PixelFormatBGRA)
	best := time.Hour
	for i := 0; i < 3; i++ {
		t0 := time.Now()
		f := Render(snap, 1280, 720, PixelFormatBGRA)
		dur := time.Since(t0)
		if f.Empty {
			t.Fatal("expected non-empty 1280x720 frame")
		}
		if dur < best {
			best = dur
		}
	}
	t.Logf("1280x720 full composite overlay render best=%v (race=%v)", best, overlayRaceEnabled)
	budget := 25 * time.Millisecond
	if overlayRaceEnabled {
		budget = 500 * time.Millisecond
	}
	if best > budget {
		t.Fatalf("1280x720 render too slow: %v (budget=%v, race=%v)", best, budget, overlayRaceEnabled)
	}
}

func TestRenderExtremeCoordinatesDoesNotHang(t *testing.T) {
	huge := 1 << 50
	negHuge := -(1 << 50)
	snap := protocol.OverlaySnapshot{
		Annotations: []protocol.Annotation{
			{
				ID:   "huge-drag",
				Kind: protocol.AnnotationDragPath,
				X:    negHuge,
				Y:    negHuge,
				X2:   intPtr(huge),
				Y2:   intPtr(huge),
				Points: [][2]int{
					{negHuge, negHuge},
					{huge, huge},
					{0, huge},
				},
				Color: "#10b981",
			},
			{
				ID:    "huge-arrow",
				Kind:  protocol.AnnotationArrow,
				X:     huge,
				Y:     negHuge,
				X2:    intPtr(negHuge),
				Y2:    intPtr(huge),
				Color: "#3b82f6",
			},
			{
				ID:    "huge-box",
				Kind:  protocol.AnnotationBox,
				X:     negHuge,
				Y:     huge,
				W:     huge,
				H:     huge,
				Color: "#ef4444",
			},
		},
	}
	t0 := time.Now()
	f := Render(snap, 640, 360, PixelFormatBGRA)
	if dur := time.Since(t0); dur > 500*time.Millisecond {
		t.Fatalf("extreme-coordinate render took %v (want <500ms)", dur)
	}
	if len(f.Pix) != 640*360*4 {
		t.Fatalf("unexpected pixel buffer len: %d", len(f.Pix))
	}
}

func TestRenderHeartAndCloudCanonicalGeometryNotRoundedPill(t *testing.T) {
	// 500x500 canvas so normalized 200..800 maps cleanly to 100..400 (300x300 box).
	heartSnap := protocol.OverlaySnapshot{
		Annotations: []protocol.Annotation{{
			ID:    "heart-1",
			Kind:  protocol.AnnotationShape,
			Shape: "heart",
			X:     200,
			Y:     200,
			W:     600,
			H:     600,
			Color: "#f43f5e",
			Fill:  "#f43f5e",
		}},
	}
	hf := Render(heartSnap, 500, 500, PixelFormatBGRA)
	// Top-center notch (u=0.5, v=0.08 -> x=250, y=124) must be empty (unlike a rounded pill).
	if a := alphaAt(hf, 250, 124); a != 0 {
		t.Fatalf("heart top-center notch (250,124) should be empty, got alpha=%d", a)
	}
	// Left lobe (u=0.28, v=0.28 -> x=184, y=184), right lobe (u=0.72, v=0.28 -> x=316, y=184),
	// and center body (250, 250) must be filled.
	for _, pt := range [][2]int{{184, 184}, {316, 184}, {250, 250}} {
		if a := alphaAt(hf, pt[0], pt[1]); a < 200 {
			t.Fatalf("heart interior (%d,%d) should be filled, got alpha=%d", pt[0], pt[1], a)
		}
	}
	// Bottom-left corner (u=0.10, v=0.88 -> x=130, y=364) must be empty (pointed tip, not pill).
	if a := alphaAt(hf, 130, 364); a != 0 {
		t.Fatalf("heart bottom-left corner (130,364) should be empty, got alpha=%d", a)
	}

	cloudSnap := protocol.OverlaySnapshot{
		Annotations: []protocol.Annotation{{
			ID:    "cloud-1",
			Kind:  protocol.AnnotationShape,
			Shape: "cloud",
			X:     200,
			Y:     200,
			W:     600,
			H:     400, // 300x200 box at (100,100)
			Color: "#3b82f6",
			Fill:  "#3b82f6",
		}},
	}
	cf := Render(cloudSnap, 500, 500, PixelFormatBGRA)
	// Upper-left corner (u=0.06, v=0.10 -> x=118, y=120) and upper-right (u=0.94, v=0.10 -> x=382, y=120) must be empty.
	for _, pt := range [][2]int{{118, 120}, {382, 120}} {
		if a := alphaAt(cf, pt[0], pt[1]); a != 0 {
			t.Fatalf("cloud upper corner (%d,%d) should be empty, got alpha=%d", pt[0], pt[1], a)
		}
	}
	// Upper-center puff (u=0.52, v=0.24 -> x=256, y=148) and mid-body (u=0.50, v=0.60 -> x=250, y=220) must be filled.
	for _, pt := range [][2]int{{256, 148}, {250, 220}} {
		if a := alphaAt(cf, pt[0], pt[1]); a < 200 {
			t.Fatalf("cloud interior (%d,%d) should be filled, got alpha=%d", pt[0], pt[1], a)
		}
	}

	// Render every canonical shape and sticker from the single catalog without empty frames.
	for _, sh := range overlays.CanonicalShapes {
		f := Render(protocol.OverlaySnapshot{
			Annotations: []protocol.Annotation{
				{ID: "sh-" + sh, Kind: protocol.AnnotationShape, Shape: sh, X: 200, Y: 200},
			},
		}, 320, 240, PixelFormatBGRA)
		if f.Empty || countNonZeroAlpha(f) < 20 {
			t.Fatalf("canonical shape %q rendered too few pixels: empty=%v count=%d", sh, f.Empty, countNonZeroAlpha(f))
		}
	}
	for _, st := range overlays.CanonicalStickers {
		f := Render(protocol.OverlaySnapshot{
			Annotations: []protocol.Annotation{
				{ID: "st-" + st, Kind: protocol.AnnotationSticker, Sticker: st, X: 500, Y: 500},
			},
		}, 320, 240, PixelFormatBGRA)
		if f.Empty || countNonZeroAlpha(f) < 50 {
			t.Fatalf(
				"canonical sticker %q rendered too few pixels: empty=%v count=%d",
				st,
				f.Empty,
				countNonZeroAlpha(f),
			)
		}
	}
}
