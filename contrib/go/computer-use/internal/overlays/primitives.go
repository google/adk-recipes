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
	_ "embed"
	"encoding/json"
	"math"
	"strings"

	"github.com/google/adk-recipes/contrib/go/computer-use/internal/protocol"
)

//go:embed catalog.json
var catalogJSON []byte

// PathCmd is one normalized [0..1] vector path command in catalog.json.
type PathCmd struct {
	Op string    `json:"op"`
	P  []float64 `json:"p"`
}

// StickerSpec describes a canonical vector sticker from catalog.json.
type StickerSpec struct {
	Name   string `json:"name"`
	Accent string `json:"accent"`
	W      int    `json:"w"`
	H      int    `json:"h"`
}

// ShapeSpec describes a canonical geometric or diagram shape from catalog.json.
type ShapeSpec struct {
	Name            string      `json:"name"`
	Geometry        string      `json:"geometry"`
	W               int         `json:"w"`
	H               int         `json:"h"`
	LinearSpan      int         `json:"linearSpan"`
	Fillable        bool        `json:"fillable"`
	Closed          bool        `json:"closed"`
	DoubleArrow     bool        `json:"doubleArrow"`
	StrokeWidth     float64     `json:"strokeWidth"`
	Radius          float64     `json:"radius"`
	RadiusRatio     float64     `json:"radiusRatio"`
	RadiusMax       float64     `json:"radiusMax"`
	Sides           int         `json:"sides"`
	InnerRatio      float64     `json:"innerRatio"`
	StartAngleDeg   float64     `json:"startAngleDeg"`
	CurveBulgeRatio float64     `json:"curveBulgeRatio"`
	CurveBulgeMax   float64     `json:"curveBulgeMax"`
	Subpaths        [][]PathCmd `json:"subpaths"`
}

// TextFieldSpec describes a canonical textfield display variant from catalog.json.
type TextFieldSpec struct {
	Name      string `json:"name"`
	W         int    `json:"w"`
	AutoSize  bool   `json:"autoSize"`
	DefaultBg string `json:"defaultBg"`
	RenderBg  string `json:"renderBg"`
}

// ShapePlan holds pixel-space evaluated geometry for any boxed canonical shape.
type ShapePlan struct {
	Spec         ShapeSpec
	CornerRadius float64
	Ellipses     [][4]float64   // [cx, cy, rx, ry]
	Subpaths     [][][2]float64 // evaluated polylines/polygons in pixel space
	Closed       bool
	Fillable     bool
	StrokeWidth  float64
}

type primitiveCatalog struct {
	Defaults struct {
		Sticker   StickerSpec   `json:"sticker"`
		Shape     ShapeSpec     `json:"shape"`
		TextField TextFieldSpec `json:"textfield"`
	} `json:"defaults"`
	FontSizes  []string        `json:"fontSizes"`
	Stickers   []StickerSpec   `json:"stickers"`
	Shapes     []ShapeSpec     `json:"shapes"`
	TextFields []TextFieldSpec `json:"textFields"`
}

var (
	// CanonicalStickers enumerates the built-in vector sticker names.
	CanonicalStickers []string
	// CanonicalShapes enumerates the built-in geometric and diagramming shapes.
	CanonicalShapes []string
	// CanonicalTextFieldVariants enumerates the built-in textfield display variants.
	CanonicalTextFieldVariants []string
	// CanonicalFontSizes enumerates supported textfield size tokens.
	CanonicalFontSizes []string

	catalogData       primitiveCatalog
	stickerSpecByName map[string]StickerSpec
	shapeSpecByName   map[string]ShapeSpec
	tfSpecByName      map[string]TextFieldSpec
)

func init() {
	if err := json.Unmarshal(catalogJSON, &catalogData); err != nil {
		panic("overlays: invalid embedded catalog.json: " + err.Error())
	}

	CanonicalFontSizes = append([]string(nil), catalogData.FontSizes...)

	CanonicalStickers = make([]string, len(catalogData.Stickers))
	stickerSpecByName = make(map[string]StickerSpec, len(catalogData.Stickers))
	for i, s := range catalogData.Stickers {
		if s.W <= 0 {
			s.W = catalogData.Defaults.Sticker.W
		}
		if s.H <= 0 {
			s.H = catalogData.Defaults.Sticker.H
		}
		CanonicalStickers[i] = s.Name
		stickerSpecByName[s.Name] = s
	}

	CanonicalShapes = make([]string, len(catalogData.Shapes))
	shapeSpecByName = make(map[string]ShapeSpec, len(catalogData.Shapes))
	for i, sh := range catalogData.Shapes {
		if sh.W <= 0 {
			sh.W = catalogData.Defaults.Shape.W
		}
		if sh.H <= 0 {
			sh.H = catalogData.Defaults.Shape.H
		}
		if sh.LinearSpan <= 0 {
			sh.LinearSpan = catalogData.Defaults.Shape.LinearSpan
		}
		if sh.StrokeWidth <= 0 {
			sh.StrokeWidth = catalogData.Defaults.Shape.StrokeWidth
		}
		CanonicalShapes[i] = sh.Name
		shapeSpecByName[sh.Name] = sh
	}

	CanonicalTextFieldVariants = make([]string, len(catalogData.TextFields))
	tfSpecByName = make(map[string]TextFieldSpec, len(catalogData.TextFields))
	for i, tf := range catalogData.TextFields {
		if !tf.AutoSize && tf.W <= 0 {
			tf.W = catalogData.Defaults.TextField.W
		}
		if tf.RenderBg == "" {
			tf.RenderBg = catalogData.Defaults.TextField.RenderBg
		}
		CanonicalTextFieldVariants[i] = tf.Name
		tfSpecByName[tf.Name] = tf
	}
}

// normalizeToken collapses runs of spaces, hyphens, and underscores into a single '_'.
func normalizeToken(s string) string {
	parts := strings.FieldsFunc(strings.ToLower(strings.TrimSpace(s)), func(r rune) bool {
		return r == ' ' || r == '\t' || r == '\n' || r == '\r' || r == '-' || r == '_'
	})
	return strings.Join(parts, "_")
}

// NormalizeSticker validates a canonical sticker name after separator normalization.
func NormalizeSticker(name string) (string, bool) {
	tok := normalizeToken(name)
	_, ok := stickerSpecByName[tok]
	return tok, ok
}

// NormalizeShape validates a canonical shape name after separator normalization.
func NormalizeShape(name string) (string, bool) {
	tok := normalizeToken(name)
	_, ok := shapeSpecByName[tok]
	return tok, ok
}

// NormalizeTextFieldVariant validates a canonical textfield variant after separator normalization.
func NormalizeTextFieldVariant(name string) (string, bool) {
	tok := normalizeToken(name)
	_, ok := tfSpecByName[tok]
	return tok, ok
}

// StickerSpecFor returns the resolved StickerSpec for name, falling back to the catalog default.
func StickerSpecFor(name string) StickerSpec {
	if tok, ok := NormalizeSticker(name); ok {
		return stickerSpecByName[tok]
	}
	return stickerSpecByName[catalogData.Defaults.Sticker.Name]
}

// ShapeSpecFor returns the resolved ShapeSpec for name, falling back to the catalog default.
func ShapeSpecFor(name string) ShapeSpec {
	if tok, ok := NormalizeShape(name); ok {
		return shapeSpecByName[tok]
	}
	return shapeSpecByName[catalogData.Defaults.Shape.Name]
}

// TextFieldSpecFor returns the resolved TextFieldSpec for name, falling back to the catalog default.
func TextFieldSpecFor(name string) TextFieldSpec {
	if tok, ok := NormalizeTextFieldVariant(name); ok {
		return tfSpecByName[tok]
	}
	return tfSpecByName[catalogData.Defaults.TextField.Name]
}

// IsLinearShape reports whether a canonical shape uses two endpoints (x,y)->(x2,y2).
func IsLinearShape(shape string) bool {
	if tok, ok := NormalizeShape(shape); ok {
		return shapeSpecByName[tok].Geometry == "linear"
	}
	return false
}

// RegularPolygonPts returns vertices of a regular n-gon inscribed in (cx, cy, rx, ry).
func RegularPolygonPts(cx, cy, rx, ry float64, sides int, startAngleRad float64) [][2]float64 {
	if sides < 3 {
		return nil
	}
	pts := make([][2]float64, sides)
	for i := 0; i < sides; i++ {
		ang := startAngleRad + 2*math.Pi*float64(i)/float64(sides)
		pts[i] = [2]float64{cx + rx*math.Cos(ang), cy + ry*math.Sin(ang)}
	}
	return pts
}

// StarPolygonPts returns alternating outer/inner vertices for a star inscribed in (cx, cy, rx, ry).
func StarPolygonPts(cx, cy, rx, ry float64, points int, innerRatio, startAngleRad float64) [][2]float64 {
	if points < 2 {
		return nil
	}
	n := points * 2
	pts := make([][2]float64, n)
	for i := 0; i < n; i++ {
		ang := startAngleRad + math.Pi*float64(i)/float64(points)
		scale := 1.0
		if i%2 == 1 {
			scale = innerRatio
		}
		pts[i] = [2]float64{cx + rx*scale*math.Cos(ang), cy + ry*scale*math.Sin(ang)}
	}
	return pts
}

// EvaluateShapePlan resolves a canonical boxed shape into pixel-space primitives.
func EvaluateShapePlan(name string, x, y, w, h float64) ShapePlan {
	spec := ShapeSpecFor(name)
	plan := ShapePlan{
		Spec:        spec,
		Closed:      spec.Closed,
		Fillable:    spec.Fillable,
		StrokeWidth: spec.StrokeWidth,
	}
	cx, cy := x+w/2, y+h/2
	rx, ry := w/2, h/2

	switch spec.Geometry {
	case "rounded_rect":
		r := spec.Radius
		if r <= 0 && spec.RadiusRatio > 0 {
			r = math.Min(w, h) * spec.RadiusRatio
			if spec.RadiusMax > 0 && r > spec.RadiusMax {
				r = spec.RadiusMax
			}
		}
		plan.CornerRadius = math.Min(r, math.Min(w/2, h/2))
	case "ellipse":
		plan.Ellipses = [][4]float64{{cx, cy, rx, ry}}
	case "ring":
		plan.Ellipses = [][4]float64{{cx, cy, rx, ry}, {cx, cy, rx * spec.InnerRatio, ry * spec.InnerRatio}}
	case "polygon":
		plan.Subpaths = [][][2]float64{RegularPolygonPts(cx, cy, rx, ry, spec.Sides, spec.StartAngleDeg*math.Pi/180)}
	case "star":
		plan.Subpaths = [][][2]float64{
			StarPolygonPts(cx, cy, rx, ry, spec.Sides, spec.InnerRatio, spec.StartAngleDeg*math.Pi/180),
		}
	case "path":
		plan.Subpaths = make([][][2]float64, 0, len(spec.Subpaths))
		for _, sp := range spec.Subpaths {
			if pts := sampleNormalizedSubpath(sp, x, y, w, h, spec.Closed); len(pts) >= 2 {
				plan.Subpaths = append(plan.Subpaths, pts)
			}
		}
	}
	return plan
}

func sampleNormalizedSubpath(cmds []PathCmd, x, y, w, h float64, closed bool) [][2]float64 {
	const cubicSteps = 20
	pts := make([][2]float64, 0, len(cmds)*4)
	var curX, curY float64
	hasCur := false
	for _, cmd := range cmds {
		switch cmd.Op {
		case "M":
			if len(cmd.P) < 2 {
				continue
			}
			curX, curY = x+w*cmd.P[0], y+h*cmd.P[1]
			pts = append(pts, [2]float64{curX, curY})
			hasCur = true
		case "L":
			if len(cmd.P) < 2 {
				continue
			}
			curX, curY = x+w*cmd.P[0], y+h*cmd.P[1]
			pts = append(pts, [2]float64{curX, curY})
			hasCur = true
		case "C":
			if !hasCur || len(cmd.P) < 6 {
				continue
			}
			x0, y0 := curX, curY
			x1, y1 := x+w*cmd.P[0], y+h*cmd.P[1]
			x2, y2 := x+w*cmd.P[2], y+h*cmd.P[3]
			x3, y3 := x+w*cmd.P[4], y+h*cmd.P[5]
			for step := 1; step <= cubicSteps; step++ {
				t := float64(step) / float64(cubicSteps)
				u := 1.0 - t
				u2, t2 := u*u, t*t
				px := u2*u*x0 + 3*u2*t*x1 + 3*u*t2*x2 + t2*t*x3
				py := u2*u*y0 + 3*u2*t*y1 + 3*u*t2*y2 + t2*t*y3
				pts = append(pts, [2]float64{px, py})
			}
			curX, curY = x3, y3
		}
	}
	if closed && len(pts) > 2 {
		first, last := pts[0], pts[len(pts)-1]
		if math.Hypot(last[0]-first[0], last[1]-first[1]) < 1e-4 {
			pts = pts[:len(pts)-1]
		}
	}
	return pts
}

// ResolveAnnotation normalizes annotation kind/subtype parameters and fills safe
// default geometry when dimensions are omitted. Explicit valid kinds are always
// honored; subtype inference only runs when kind is empty or unrecognized.
func ResolveAnnotation(ann protocol.Annotation) protocol.Annotation {
	rawKind := normalizeToken(string(ann.Kind))
	ann.SVG = strings.TrimSpace(ann.SVG)
	ann.Sticker = strings.TrimSpace(ann.Sticker)
	ann.Shape = strings.TrimSpace(ann.Shape)
	ann.Variant = strings.TrimSpace(ann.Variant)

	if protocol.AnnotationKind(rawKind).Valid() {
		ann.Kind = protocol.AnnotationKind(rawKind)
	} else if ann.SVG != "" {
		ann.Kind = protocol.AnnotationSVG
	} else if ann.Sticker != "" {
		ann.Kind = protocol.AnnotationSticker
	} else if ann.Shape != "" {
		ann.Kind = protocol.AnnotationShape
	} else if ann.Variant != "" {
		ann.Kind = protocol.AnnotationTextField
	} else if rawKind == "" {
		switch {
		case strings.TrimSpace(ann.Title) != "" || strings.TrimSpace(ann.Text) != "":
			ann.Kind = protocol.AnnotationTextField
		case len(ann.Points) >= 2:
			ann.Kind = protocol.AnnotationFreehand
		case ann.X2 != nil && ann.Y2 != nil:
			ann.Kind = protocol.AnnotationArrow
		default:
			ann.Kind = protocol.AnnotationCircle
		}
	} else if v, ok := NormalizeTextFieldVariant(rawKind); ok {
		ann.Kind = protocol.AnnotationTextField
		ann.Variant = v
	} else if sh, ok := NormalizeShape(rawKind); ok {
		ann.Kind = protocol.AnnotationShape
		ann.Shape = sh
	} else if st, ok := NormalizeSticker(rawKind); ok {
		ann.Kind = protocol.AnnotationSticker
		ann.Sticker = st
	} else if len(ann.Points) >= 2 {
		ann.Kind = protocol.AnnotationFreehand
	} else {
		ann.Kind = protocol.AnnotationCircle
	}

	return applyPrimitiveDefaults(ann)
}

func applyPrimitiveDefaults(ann protocol.Annotation) protocol.Annotation {
	switch ann.Kind {
	case protocol.AnnotationSticker:
		spec := StickerSpecFor(ann.Sticker)
		ann.Sticker = spec.Name
		if ann.W <= 0 {
			ann.W = spec.W
		}
		if ann.H <= 0 {
			ann.H = ann.W
		}

	case protocol.AnnotationShape:
		spec := ShapeSpecFor(ann.Shape)
		ann.Shape = spec.Name
		if spec.Geometry == "linear" {
			if ann.X2 == nil || ann.Y2 == nil {
				span := ann.W
				if span <= 0 {
					span = spec.LinearSpan
				}
				tx := ann.X + span
				if tx > protocol.CoordMax {
					tx = ann.X - span
				}
				if tx < 0 {
					tx = 0
				}
				ty := ann.Y
				ann.X2 = &tx
				ann.Y2 = &ty
			}
		} else {
			if ann.W <= 0 {
				ann.W = spec.W
			}
			if ann.H <= 0 {
				if spec.W == spec.H {
					ann.H = ann.W
				} else {
					ann.H = spec.H
				}
			}
		}

	case protocol.AnnotationTextField:
		spec := TextFieldSpecFor(ann.Variant)
		ann.Variant = spec.Name
		if strings.TrimSpace(ann.Text) == "" && strings.TrimSpace(ann.Label) != "" {
			ann.Text = ann.Label
		}
		if ann.W <= 0 && !spec.AutoSize {
			ann.W = spec.W
		}
		if ann.BgColor == "" && spec.DefaultBg != "" {
			ann.BgColor = spec.DefaultBg
		}
	}
	return ann
}
