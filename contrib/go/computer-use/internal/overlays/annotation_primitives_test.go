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

package overlays

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/adk-recipes/contrib/go/computer-use/internal/protocol"
)

func TestAnnotationPrimitivesAndSemanticCursor(t *testing.T) {
	st := NewStore()

	// 1. drag_path with explicit waypoints populates x2/y2 from last waypoint.
	dp, err := st.AddAnnotation(protocol.Annotation{
		ID:     "dp-1",
		Kind:   protocol.AnnotationDragPath,
		X:      100,
		Y:      200,
		Points: [][2]int{{100, 200}, {320, 260}, {600, 420}},
		Label:  "Drag card to Done",
	})
	if err != nil {
		t.Fatalf("AddAnnotation(drag_path): %v", err)
	}
	if dp.X2 == nil || dp.Y2 == nil || *dp.X2 != 600 || *dp.Y2 != 420 {
		t.Fatalf("drag_path end = (%v, %v), want (600, 420)", dp.X2, dp.Y2)
	}

	// 2. step annotation preserves step_number, checked, and emerald default color.
	tx, ty := 450, 320
	stepAnn, err := st.AddAnnotation(protocol.Annotation{
		ID:         "step-2",
		Kind:       protocol.AnnotationStep,
		X:          300,
		Y:          250,
		X2:         &tx,
		Y2:         &ty,
		StepNumber: 2,
		Checked:    true,
		Label:      "Click Export",
	})
	if err != nil {
		t.Fatalf("AddAnnotation(step): %v", err)
	}
	if stepAnn.StepNumber != 2 || !stepAnn.Checked || stepAnn.Color != "#10b981" {
		t.Fatalf("unexpected step annotation: %+v", stepAnn)
	}

	// 3. spotlight defaults sensible w/h when omitted.
	spot, err := st.AddAnnotation(protocol.Annotation{
		ID:   "spot-1",
		Kind: protocol.AnnotationSpotlight,
		X:    220,
		Y:    180,
	})
	if err != nil {
		t.Fatalf("AddAnnotation(spotlight): %v", err)
	}
	if spot.W != 180 || spot.H != 90 {
		t.Fatalf("spotlight dims = %dx%d, want 180x90", spot.W, spot.H)
	}

	// 4. Semantic action-coded GhostCursor round-trips cleanly in JSON.
	cur := st.SetCursorWithAction(400, 500, true, "Blocked", "safety_blocked")
	if cur.ActionKind != "safety_blocked" || !cur.Visible {
		t.Fatalf("unexpected GhostCursor: %+v", cur)
	}
	raw, err := json.Marshal(cur)
	if err != nil {
		t.Fatalf("marshal cursor: %v", err)
	}
	var decoded protocol.GhostCursor
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal cursor: %v", err)
	}
	if decoded.ActionKind != "safety_blocked" {
		t.Fatalf("decoded ActionKind = %q, want safety_blocked", decoded.ActionKind)
	}
}

func TestStickersShapesAndTextFieldsNormalizationAndSecurity(t *testing.T) {
	st := NewStore()

	// 1. Canonical stickers normalize separator variants and clamp rotation.
	for _, name := range CanonicalStickers {
		if got, ok := NormalizeSticker(name); !ok || got != name {
			t.Fatalf("NormalizeSticker(%q) = (%q, %v), want (%q, true)", name, got, ok, name)
		}
	}
	if got, ok := NormalizeSticker("thumbs - up"); !ok || got != "thumbs_up" {
		t.Fatalf("NormalizeSticker('thumbs - up') = (%q, %v), want (thumbs_up, true)", got, ok)
	}
	stk, err := st.AddAnnotation(protocol.Annotation{
		ID:       "stk-1",
		Kind:     protocol.AnnotationSticker,
		Sticker:  "thumbs-up",
		X:        400,
		Y:        300,
		Rotation: 240, // clamps to 180
		Label:    "Approved",
	})
	if err != nil {
		t.Fatalf("AddAnnotation(sticker): %v", err)
	}
	if stk.Sticker != "thumbs_up" || stk.W != 72 || stk.H != 72 || stk.Rotation != 180 {
		t.Fatalf("unexpected sticker: %+v", stk)
	}

	// 2. Canonical shapes normalize; linear shapes populate non-zero x2/y2 even at right edge.
	for _, name := range CanonicalShapes {
		if got, ok := NormalizeShape(name); !ok || got != name {
			t.Fatalf("NormalizeShape(%q) = (%q, %v), want (%q, true)", name, got, ok, name)
		}
	}
	ul, err := st.AddAnnotation(protocol.Annotation{
		ID:    "sh-ul",
		Kind:  protocol.AnnotationShape,
		Shape: "underline",
		X:     200,
		Y:     500,
		W:     220,
	})
	if err != nil {
		t.Fatalf("AddAnnotation(shape underline): %v", err)
	}
	if ul.X2 == nil || ul.Y2 == nil || *ul.X2 != 420 || *ul.Y2 != 500 {
		t.Fatalf("underline end = (%v, %v), want (420, 500)", ul.X2, ul.Y2)
	}
	rightEdgeLine, err := st.AddAnnotation(protocol.Annotation{
		ID:    "sh-edge",
		Kind:  protocol.AnnotationShape,
		Shape: "line",
		X:     1000,
		Y:     500,
	})
	if err != nil {
		t.Fatalf("AddAnnotation(shape edge line): %v", err)
	}
	if rightEdgeLine.X2 == nil || *rightEdgeLine.X2 != 840 {
		t.Fatalf("right-edge line X2 = %v, want 840", rightEdgeLine.X2)
	}
	hex, err := st.AddAnnotation(protocol.Annotation{
		ID:    "sh-hex",
		Kind:  protocol.AnnotationShape,
		Shape: "hexagon",
		X:     100,
		Y:     120,
		Fill:  "#22c55e",
	})
	if err != nil {
		t.Fatalf("AddAnnotation(shape hexagon): %v", err)
	}
	if hex.W != 110 || hex.H != 110 || hex.Fill != "#22c55e" {
		t.Fatalf("unexpected hexagon shape: %+v", hex)
	}

	// 3. Textfields normalize variants, fallback text from label, sticky bg, font_size.
	for _, v := range CanonicalTextFieldVariants {
		if got, ok := NormalizeTextFieldVariant(v); !ok || got != v {
			t.Fatalf("NormalizeTextFieldVariant(%q) = (%q, %v), want (%q, true)", v, got, ok, v)
		}
	}
	sticky, err := st.AddAnnotation(protocol.Annotation{
		ID:       "tf-sticky",
		Kind:     protocol.AnnotationTextField,
		Variant:  "sticky",
		X:        600,
		Y:        220,
		Title:    "Reminder",
		Label:    "Ship v2 today",
		FontSize: "LG",
	})
	if err != nil {
		t.Fatalf("AddAnnotation(textfield sticky): %v", err)
	}
	if sticky.Variant != "sticky" || sticky.BgColor != "#fef08a" || sticky.Text != "Ship v2 today" ||
		sticky.FontSize != "lg" {
		t.Fatalf("unexpected sticky textfield: %+v", sticky)
	}

	// 4. Explicit valid kinds are never overridden by stray subtype fields (I6).
	keptBox := ResolveAnnotation(
		protocol.Annotation{ID: "r0", Kind: protocol.AnnotationBox, Variant: "sticky", X: 100, Y: 100},
	)
	if keptBox.Kind != protocol.AnnotationBox {
		t.Fatalf("explicit kind=box was overridden to %q", keptBox.Kind)
	}
	// Unrecognized shorthand canonical names still promote cleanly.
	if got := ResolveAnnotation(
		protocol.Annotation{ID: "r1", Kind: "sticky", X: 100, Y: 100, Text: "Hi"},
	); got.Kind != protocol.AnnotationTextField ||
		got.Variant != "sticky" {
		t.Fatalf("shorthand sticky resolved to %+v", got)
	}
	if got := ResolveAnnotation(
		protocol.Annotation{ID: "r2", Kind: "diamond", X: 200, Y: 200},
	); got.Kind != protocol.AnnotationShape ||
		got.Shape != "diamond" {
		t.Fatalf("shorthand diamond resolved to %+v", got)
	}
	if got := ResolveAnnotation(
		protocol.Annotation{ID: "r3", Kind: "rocket", X: 300, Y: 300},
	); got.Kind != protocol.AnnotationSticker ||
		got.Sticker != "rocket" {
		t.Fatalf("shorthand rocket resolved to %+v", got)
	}

	// 5. Security regression (I1): AddAnnotation(sticker + raw malicious SVG) must NOT store unsanitized SVG or switch kind.
	smuggled, err := st.AddAnnotation(protocol.Annotation{
		ID:      "sec-svg",
		Kind:    protocol.AnnotationSticker,
		Sticker: "star",
		SVG:     `<svg onload="alert(1)"><script>evil()</script></svg>`,
		X:       300,
		Y:       300,
	})
	if err != nil {
		t.Fatalf("AddAnnotation(sticker+svg): %v", err)
	}
	if smuggled.Kind != protocol.AnnotationSticker || smuggled.SVG != "" {
		t.Fatalf("expected non-SVG annotation to strip raw SVG, got kind=%q svg=%q", smuggled.Kind, smuggled.SVG)
	}

	// 6. Security regression (B1): CSS injection payloads in color/bg_color/fill are stripped in Clamp().
	injected, err := st.AddAnnotation(protocol.Annotation{
		ID:      "sec-css",
		Kind:    protocol.AnnotationTextField,
		Variant: "box",
		X:       200,
		Y:       200,
		Text:    "Hello",
		Color:   "#fff; position:fixed; inset:0",
		BgColor: "#000; position:fixed; inset:0; background-image:url(data:image/png;base64,AA==)",
		Fill:    "red; z-index:9999",
	})
	if err != nil {
		t.Fatalf("AddAnnotation(css injection): %v", err)
	}
	if injected.Color != "#38bdf8" || injected.BgColor != "" || injected.Fill != "" {
		t.Fatalf(
			"expected CSS injection payloads rejected, got color=%q bg=%q fill=%q",
			injected.Color,
			injected.BgColor,
			injected.Fill,
		)
	}
	// Length cap regression (Minor 4).
	longAnn, err := st.AddAnnotation(protocol.Annotation{
		ID:      "sec-len",
		Kind:    protocol.AnnotationTextField,
		Variant: "box",
		X:       100,
		Y:       100,
		Title:   strings.Repeat("T", 500),
		Text:    strings.Repeat("A", 5000),
	})
	if err != nil {
		t.Fatalf("AddAnnotation(long text): %v", err)
	}
	if len(longAnn.Title) != 240 || len(longAnn.Text) != 2000 {
		t.Fatalf("expected Title<=240 and Text<=2000, got %d and %d", len(longAnn.Title), len(longAnn.Text))
	}
}

func TestCanonicalCatalogDefaultsAndShapePlans(t *testing.T) {
	if len(CanonicalStickers) != 24 || len(CanonicalShapes) != 20 || len(CanonicalTextFieldVariants) != 9 ||
		len(CanonicalFontSizes) != 4 {
		t.Fatalf("unexpected catalog counts: stickers=%d shapes=%d variants=%d fontSizes=%d",
			len(CanonicalStickers), len(CanonicalShapes), len(CanonicalTextFieldVariants), len(CanonicalFontSizes))
	}

	// Verify canonical default bounding boxes and geometry ratios from catalog.json.
	for _, name := range []string{"pill", "cloud"} {
		sp := ShapeSpecFor(name)
		if sp.W != 150 || sp.H != 72 {
			t.Fatalf("%s default size = %dx%d, want 150x72", name, sp.W, sp.H)
		}
	}
	if sp := ShapeSpecFor("bracket"); sp.W != 36 || sp.H != 140 {
		t.Fatalf("bracket default size = %dx%d, want 36x140", sp.W, sp.H)
	}
	if sp := ShapeSpecFor("hexagon"); sp.W != 110 || sp.H != 110 || sp.LinearSpan != 160 {
		t.Fatalf("hexagon defaults = %+v", sp)
	}
	if sp := ShapeSpecFor("ring"); sp.InnerRatio != 0.62 || sp.Fillable {
		t.Fatalf("ring spec = %+v, want InnerRatio=0.62 Fillable=false", sp)
	}
	if sp := ShapeSpecFor("star"); sp.InnerRatio != 0.44 || sp.Sides != 5 {
		t.Fatalf("star spec = %+v, want Sides=5 InnerRatio=0.44", sp)
	}

	// Verify every non-linear canonical shape evaluates non-empty geometry.
	for _, name := range CanonicalShapes {
		if IsLinearShape(name) {
			continue
		}
		plan := EvaluateShapePlan(name, 100, 100, 200, 120)
		hasGeom := plan.CornerRadius > 0 || len(plan.Ellipses) > 0 || len(plan.Subpaths) > 0
		if !hasGeom {
			t.Fatalf("shape %q evaluated empty ShapePlan: %+v", name, plan)
		}
	}
	// Verify cubic Bezier contours produce smooth multi-segment polylines.
	for _, curved := range []string{"heart", "cloud", "bracket"} {
		plan := EvaluateShapePlan(curved, 0, 0, 200, 200)
		if len(plan.Subpaths) != 1 || len(plan.Subpaths[0]) < 30 {
			t.Fatalf("curved shape %q expected >=30 sampled points, got %d subpaths", curved, len(plan.Subpaths))
		}
	}
}
