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

// Package overlayrender renders protocol.OverlaySnapshot frames into
// premultiplied 32-bit BGRA/RGBA pixel buffers using pure Go stdlib (no CGo).
package overlayrender

import (
	"encoding/json"
	"image/color"
	"math"
	"strconv"
	"strings"

	"github.com/google/adk-recipes/contrib/go/computer-use/internal/overlays"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/protocol"
)

// PixelFormat selects the channel order of the premultiplied 32-bit output buffer.
type PixelFormat int

const (
	// PixelFormatBGRA writes premultiplied [B, G, R, A] bytes (X11 ARGB little-endian).
	PixelFormatBGRA PixelFormat = iota
	// PixelFormatRGBA writes premultiplied [R, G, B, A] bytes.
	PixelFormatRGBA
)

// Frame holds a rendered premultiplied 32-bit pixel buffer.
type Frame struct {
	Width  int
	Height int
	Format PixelFormat
	Pix    []byte
	Empty  bool
}

var (
	colorDefaultInk     = color.NRGBA{R: 59, G: 130, B: 246, A: 255} // #3b82f6
	colorCobalt         = color.NRGBA{R: 37, G: 99, B: 235, A: 255}  // #2563eb click / double_click
	colorAmber          = color.NRGBA{R: 245, G: 158, B: 11, A: 255} // #f59e0b right_click
	colorEmerald        = color.NRGBA{R: 16, G: 185, B: 129, A: 255} // #10b981 drag / checked step
	colorCoral          = color.NRGBA{R: 244, G: 63, B: 94, A: 255}  // #f43f5e safety_blocked
	colorObsidianBg     = color.NRGBA{R: 13, G: 15, B: 21, A: 242}   // rgba(13,15,21,0.95)
	colorSpotlightScrim = color.NRGBA{R: 7, G: 10, B: 18, A: 144}    // rgba(7,10,18,0.56)
	colorWhite          = color.NRGBA{R: 255, G: 255, B: 255, A: 255}
	colorLightInk       = color.NRGBA{R: 242, G: 244, B: 248, A: 255}
	colorDarkInk        = color.NRGBA{R: 15, G: 23, B: 42, A: 255}
)

// IsEmptySnapshot reports whether snap has no visible annotations, cards, banner, or cursor.
func IsEmptySnapshot(snap protocol.OverlaySnapshot) bool {
	if len(snap.Annotations) > 0 || len(snap.Cards) > 0 {
		return false
	}
	if snap.Banner != nil && strings.TrimSpace(snap.Banner.Text) != "" {
		return false
	}
	if snap.Cursor != nil && snap.Cursor.Visible {
		return false
	}
	return true
}

// ParseOverlaySnapshot decodes a /host "overlay" JSON envelope into an OverlaySnapshot.
// Supports both top-level `snapshot` and `payload.snapshot`, plus `payload.type == "clear"`.
func ParseOverlaySnapshot(raw []byte) (protocol.OverlaySnapshot, bool) {
	var env struct {
		Type     string                    `json:"type"`
		Snapshot *protocol.OverlaySnapshot `json:"snapshot"`
		Payload  *struct {
			Type     string                    `json:"type"`
			Snapshot *protocol.OverlaySnapshot `json:"snapshot"`
		} `json:"payload"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return protocol.OverlaySnapshot{}, false
	}
	if env.Type != "overlay" {
		return protocol.OverlaySnapshot{}, false
	}
	if env.Payload != nil {
		if env.Payload.Snapshot != nil {
			return *env.Payload.Snapshot, true
		}
		if env.Payload.Type == "clear" {
			return protocol.OverlaySnapshot{}, true
		}
	}
	if env.Snapshot != nil {
		return *env.Snapshot, true
	}
	return protocol.OverlaySnapshot{}, false
}

// Render draws snap into a premultiplied 32-bit pixel buffer of size width x height.
func Render(snap protocol.OverlaySnapshot, width, height int, format PixelFormat) Frame {
	if width <= 0 || height <= 0 {
		return Frame{Format: format, Empty: true}
	}
	pix := make([]byte, width*height*4)
	if IsEmptySnapshot(snap) {
		return Frame{Width: width, Height: height, Format: format, Pix: pix, Empty: true}
	}

	c := &canvas{
		w:      width,
		h:      height,
		format: format,
		pix:    pix,
	}

	// Pass 1: Spotlights first so dim scrim stays behind all annotations, labels, and cursor.
	for _, ann := range snap.Annotations {
		if ann.Kind == protocol.AnnotationSpotlight {
			c.drawSpotlight(ann)
		}
	}

	// Pass 2: Vector annotations, badges, and notes.
	for _, ann := range snap.Annotations {
		if ann.Kind == protocol.AnnotationSpotlight {
			continue
		}
		c.drawAnnotation(ann)
	}

	// Pass 3: Lightweight card frames (title + accent border) on native fallback surfaces.
	for _, card := range snap.Cards {
		c.drawCard(card)
	}

	// Pass 4: Top-center caption banner.
	if snap.Banner != nil && strings.TrimSpace(snap.Banner.Text) != "" {
		c.drawBanner(snap.Banner)
	}

	// Pass 5: Ghost cursor & action-coded click ripple on top.
	if snap.Cursor != nil && snap.Cursor.Visible {
		c.drawGhostCursor(snap.Cursor)
	}

	return Frame{
		Width:  width,
		Height: height,
		Format: format,
		Pix:    pix,
		Empty:  false,
	}
}

type canvas struct {
	w, h   int
	format PixelFormat
	pix    []byte
}

func (c *canvas) sx(norm int) float64 {
	return (float64(norm) / 1000.0) * float64(c.w)
}

func (c *canvas) sy(norm int) float64 {
	return (float64(norm) / 1000.0) * float64(c.h)
}

// blendPixel Porter-Duff source-over blends straight-alpha color col with
// coverage cov in [0, 1] onto the premultiplied BGRA/RGBA destination pixel.
func (c *canvas) blendPixel(x, y int, col color.NRGBA, cov float64) {
	if x < 0 || y < 0 || x >= c.w || y >= c.h || cov <= 0 {
		return
	}
	if cov > 1 {
		cov = 1
	}
	sa := (float64(col.A) / 255.0) * cov
	if sa <= 0.001 {
		return
	}
	idx := (y*c.w + x) * 4
	inv := 1.0 - sa
	sr := float64(col.R) * sa
	sg := float64(col.G) * sa
	sb := float64(col.B) * sa
	sa255 := sa * 255.0

	if c.format == PixelFormatBGRA {
		db := float64(c.pix[idx+0])
		dg := float64(c.pix[idx+1])
		dr := float64(c.pix[idx+2])
		da := float64(c.pix[idx+3])
		c.pix[idx+0] = clampU8(sb + db*inv)
		c.pix[idx+1] = clampU8(sg + dg*inv)
		c.pix[idx+2] = clampU8(sr + dr*inv)
		c.pix[idx+3] = clampU8(sa255 + da*inv)
	} else {
		dr := float64(c.pix[idx+0])
		dg := float64(c.pix[idx+1])
		db := float64(c.pix[idx+2])
		da := float64(c.pix[idx+3])
		c.pix[idx+0] = clampU8(sr + dr*inv)
		c.pix[idx+1] = clampU8(sg + dg*inv)
		c.pix[idx+2] = clampU8(sb + db*inv)
		c.pix[idx+3] = clampU8(sa255 + da*inv)
	}
}

func (c *canvas) fillSpanPremul(x0, x1, y int, p0, p1, p2, p3 byte, inv float64) {
	if y < 0 || y >= c.h {
		return
	}
	if x0 < 0 {
		x0 = 0
	}
	if x1 > c.w {
		x1 = c.w
	}
	if x0 >= x1 {
		return
	}
	rowOff := y * c.w * 4
	f0, f1, f2, f3 := float64(p0), float64(p1), float64(p2), float64(p3)
	for x := x0; x < x1; x++ {
		i := rowOff + x*4
		if c.pix[i+3] == 0 {
			c.pix[i+0] = p0
			c.pix[i+1] = p1
			c.pix[i+2] = p2
			c.pix[i+3] = p3
		} else {
			c.pix[i+0] = clampU8(f0 + float64(c.pix[i+0])*inv)
			c.pix[i+1] = clampU8(f1 + float64(c.pix[i+1])*inv)
			c.pix[i+2] = clampU8(f2 + float64(c.pix[i+2])*inv)
			c.pix[i+3] = clampU8(f3 + float64(c.pix[i+3])*inv)
		}
	}
}

func (c *canvas) premulBytes(col color.NRGBA) (byte, byte, byte, byte, float64) {
	sa := float64(col.A) / 255.0
	pr := clampU8(float64(col.R) * sa)
	pg := clampU8(float64(col.G) * sa)
	pb := clampU8(float64(col.B) * sa)
	pa := col.A
	if c.format == PixelFormatBGRA {
		return pb, pg, pr, pa, 1.0 - sa
	}
	return pr, pg, pb, pa, 1.0 - sa
}

func clampU8(v float64) byte {
	if v <= 0 {
		return 0
	}
	if v >= 255 {
		return 255
	}
	return byte(v + 0.5)
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func roundedRectSDF(px, py, cx, cy, halfW, halfH, r float64) float64 {
	dx := math.Abs(px-cx) - (halfW - r)
	dy := math.Abs(py-cy) - (halfH - r)
	ox := math.Max(dx, 0)
	oy := math.Max(dy, 0)
	return math.Hypot(ox, oy) + math.Min(math.Max(dx, dy), 0) - r
}

func (c *canvas) drawRoundedBox(x, y, w, h, radius float64, fill *color.NRGBA, stroke *color.NRGBA, strokeW float64) {
	if w <= 1 || h <= 1 {
		return
	}
	r := math.Min(radius, math.Min(w/2, h/2))
	cx := x + w/2
	cy := y + h/2
	hw := w / 2
	hh := h / 2
	halfStroke := strokeW / 2
	pad := int(math.Ceil(halfStroke + 2))
	minX := clampInt(int(math.Floor(x))-pad, 0, c.w-1)
	maxX := clampInt(int(math.Ceil(x+w))+pad, 0, c.w-1)
	minY := clampInt(int(math.Floor(y))-pad, 0, c.h-1)
	maxY := clampInt(int(math.Ceil(y+h))+pad, 0, c.h-1)

	for py := minY; py <= maxY; py++ {
		fy := float64(py) + 0.5
		for px := minX; px <= maxX; px++ {
			d := roundedRectSDF(float64(px)+0.5, fy, cx, cy, hw, hh, r)
			if fill != nil && d < 0.75 {
				cov := clamp01(0.5 - d)
				if cov > 0 {
					c.blendPixel(px, py, *fill, cov)
				}
			}
			if stroke != nil && strokeW > 0 {
				sd := math.Abs(d) - halfStroke
				if sd < 0.75 {
					cov := clamp01(0.5 - sd)
					if cov > 0 {
						c.blendPixel(px, py, *stroke, cov)
					}
				}
			}
		}
	}
}

func (c *canvas) drawEllipse(cx, cy, rx, ry float64, fill *color.NRGBA, stroke *color.NRGBA, strokeW float64) {
	if rx < 1 || ry < 1 {
		return
	}
	halfStroke := strokeW / 2
	pad := int(math.Ceil(halfStroke + 2))
	minX := clampInt(int(math.Floor(cx-rx))-pad, 0, c.w-1)
	maxX := clampInt(int(math.Ceil(cx+rx))+pad, 0, c.w-1)
	minY := clampInt(int(math.Floor(cy-ry))-pad, 0, c.h-1)
	maxY := clampInt(int(math.Ceil(cy+ry))+pad, 0, c.h-1)
	invRx2 := 1.0 / (rx * rx)
	invRy2 := 1.0 / (ry * ry)

	for py := minY; py <= maxY; py++ {
		dy := (float64(py) + 0.5) - cy
		dy2 := dy * dy
		for px := minX; px <= maxX; px++ {
			dx := (float64(px) + 0.5) - cx
			// Approximate signed Euclidean distance to ellipse boundary via gradient magnitude.
			f := dx*dx*invRx2 + dy2*invRy2 - 1.0
			gx := 2.0 * dx * invRx2
			gy := 2.0 * dy * invRy2
			gLen := math.Hypot(gx, gy)
			var dist float64
			if gLen > 1e-6 {
				dist = f / gLen
			} else {
				dist = -math.Min(rx, ry)
			}
			if fill != nil && dist < 0.75 {
				if cov := clamp01(0.5 - dist); cov > 0 {
					c.blendPixel(px, py, *fill, cov)
				}
			}
			if stroke != nil && strokeW > 0 {
				sd := math.Abs(dist) - halfStroke
				if sd < 0.75 {
					if cov := clamp01(0.5 - sd); cov > 0 {
						c.blendPixel(px, py, *stroke, cov)
					}
				}
			}
		}
	}
}

func (c *canvas) drawSegment(x1, y1, x2, y2, thickness float64, col color.NRGBA) {
	dx := x2 - x1
	dy := y2 - y1
	len2 := dx*dx + dy*dy
	halfW := thickness / 2
	pad := int(math.Ceil(halfW + 2))
	minX := clampInt(int(math.Floor(math.Min(x1, x2)))-pad, 0, c.w-1)
	maxX := clampInt(int(math.Ceil(math.Max(x1, x2)))+pad, 0, c.w-1)
	minY := clampInt(int(math.Floor(math.Min(y1, y2)))-pad, 0, c.h-1)
	maxY := clampInt(int(math.Ceil(math.Max(y1, y2)))+pad, 0, c.h-1)

	for py := minY; py <= maxY; py++ {
		fy := float64(py) + 0.5
		for px := minX; px <= maxX; px++ {
			fx := float64(px) + 0.5
			var t float64
			if len2 > 1e-6 {
				t = ((fx-x1)*dx + (fy-y1)*dy) / len2
				if t < 0 {
					t = 0
				} else if t > 1 {
					t = 1
				}
			}
			dist := math.Hypot(fx-(x1+t*dx), fy-(y1+t*dy)) - halfW
			if dist < 0.75 {
				if cov := clamp01(0.5 - dist); cov > 0 {
					c.blendPixel(px, py, col, cov)
				}
			}
		}
	}
}

func (c *canvas) drawFilledTriangle(ax, ay, bx, by, cx, cy float64, col color.NRGBA) {
	minX := clampInt(int(math.Floor(math.Min(ax, math.Min(bx, cx))))-1, 0, c.w-1)
	maxX := clampInt(int(math.Ceil(math.Max(ax, math.Max(bx, cx))))+1, 0, c.w-1)
	minY := clampInt(int(math.Floor(math.Min(ay, math.Min(by, cy))))-1, 0, c.h-1)
	maxY := clampInt(int(math.Ceil(math.Max(ay, math.Max(by, cy))))+1, 0, c.h-1)

	edge := func(x0, y0, x1, y1, px, py float64) float64 {
		return (px-x0)*(y1-y0) - (py-y0)*(x1-x0)
	}
	area := edge(ax, ay, bx, by, cx, cy)
	if math.Abs(area) < 1e-4 {
		return
	}
	sign := 1.0
	if area < 0 {
		sign = -1.0
	}
	l0 := math.Hypot(bx-ax, by-ay)
	l1 := math.Hypot(cx-bx, cy-by)
	l2 := math.Hypot(ax-cx, ay-cy)
	if l0 < 1e-4 || l1 < 1e-4 || l2 < 1e-4 {
		return
	}

	for py := minY; py <= maxY; py++ {
		fy := float64(py) + 0.5
		for px := minX; px <= maxX; px++ {
			fx := float64(px) + 0.5
			d0 := (edge(ax, ay, bx, by, fx, fy) * sign) / l0
			d1 := (edge(bx, by, cx, cy, fx, fy) * sign) / l1
			d2 := (edge(cx, cy, ax, ay, fx, fy) * sign) / l2
			minD := math.Min(d0, math.Min(d1, d2))
			if minD > -0.75 {
				if cov := clamp01(minD + 0.5); cov > 0 {
					c.blendPixel(px, py, col, cov)
				}
			}
		}
	}
}

func (c *canvas) drawSpotlight(ann protocol.Annotation) {
	rx := c.sx(ann.X)
	ry := c.sy(ann.Y)
	rw := c.sx(ann.W)
	rh := c.sy(ann.H)
	if rw < 24 {
		rw = 180 * float64(c.w) / 1000.0
	}
	if rh < 24 {
		rh = 90 * float64(c.h) / 1000.0
	}
	radius := math.Min(12, math.Min(rw/2, rh/2))
	cx := rx + rw/2
	cy := ry + rh/2
	hw := rw / 2
	hh := rh / 2

	p0, p1, p2, p3, inv := c.premulBytes(colorSpotlightScrim)
	cutTop := clampInt(int(math.Floor(ry))-2, 0, c.h)
	cutBot := clampInt(int(math.Ceil(ry+rh))+2, 0, c.h)
	cutLeft := clampInt(int(math.Floor(rx))-2, 0, c.w)
	cutRight := clampInt(int(math.Ceil(rx+rw))+2, 0, c.w)

	// Fast solid span fills above and below the spotlight cutout.
	for y := 0; y < cutTop; y++ {
		c.fillSpanPremul(0, c.w, y, p0, p1, p2, p3, inv)
	}
	for y := cutBot; y < c.h; y++ {
		c.fillSpanPremul(0, c.w, y, p0, p1, p2, p3, inv)
	}
	// Rows overlapping the cutout: fast spans on left/right, SDF inside cutout bounds.
	for y := cutTop; y < cutBot; y++ {
		c.fillSpanPremul(0, cutLeft, y, p0, p1, p2, p3, inv)
		c.fillSpanPremul(cutRight, c.w, y, p0, p1, p2, p3, inv)
		fy := float64(y) + 0.5
		for x := cutLeft; x < cutRight; x++ {
			d := roundedRectSDF(float64(x)+0.5, fy, cx, cy, hw, hh, radius)
			if d > -0.75 {
				if cov := clamp01(d + 0.5); cov > 0 {
					c.blendPixel(x, y, colorSpotlightScrim, cov)
				}
			}
		}
	}

	ink := parseHexOrRGBA(ann.Color, colorDefaultInk)
	c.drawRoundedBox(rx, ry, rw, rh, radius, nil, &ink, 2.6)
	if ann.Label != "" {
		c.drawLabelPill(rx, ry+rh+8, ann.Label, colorObsidianBg, colorLightInk, ink)
	}
}

func (c *canvas) drawAnnotation(ann protocol.Annotation) {
	ink := parseHexOrRGBA(ann.Color, colorDefaultInk)
	switch ann.Kind {
	case protocol.AnnotationCircle:
		w := c.sx(ann.W)
		if w < 28 {
			w = 96
		}
		h := c.sy(ann.H)
		if h < 28 {
			h = 56
		}
		cx, cy := c.sx(ann.X), c.sy(ann.Y)
		halo := color.NRGBA{R: ink.R, G: ink.G, B: ink.B, A: 68}
		c.drawEllipse(cx, cy, w/2, h/2, nil, &halo, 9.0)
		c.drawEllipse(cx, cy, w/2, h/2, nil, &ink, 3.2)
		if ann.Label != "" {
			c.drawLabelPill(cx-w/2, cy+h/2+8, ann.Label, colorObsidianBg, colorLightInk, ink)
		}

	case protocol.AnnotationBox, protocol.AnnotationHighlight:
		x, y := c.sx(ann.X), c.sy(ann.Y)
		w := c.sx(ann.W)
		if w < 24 {
			w = 100
		}
		h := c.sy(ann.H)
		if h < 24 {
			h = 50
		}
		fillAlpha := byte(22)
		if ann.Kind == protocol.AnnotationHighlight {
			fillAlpha = 44
		}
		fill := color.NRGBA{R: ink.R, G: ink.G, B: ink.B, A: fillAlpha}
		c.drawRoundedBox(x, y, w, h, 10, &fill, &ink, 2.6)
		if ann.Label != "" {
			c.drawLabelPill(x, y+h+8, ann.Label, colorObsidianBg, colorLightInk, ink)
		}

	case protocol.AnnotationArrow:
		x1, y1 := c.sx(ann.X), c.sy(ann.Y)
		x2, y2 := c.sx(min(1000, ann.X+120)), c.sy(min(1000, ann.Y+60))
		if ann.X2 != nil {
			x2 = c.sx(*ann.X2)
		}
		if ann.Y2 != nil {
			y2 = c.sy(*ann.Y2)
		}
		c.drawCurvedArrow(x1, y1, x2, y2, ink, false)
		if ann.Label != "" {
			c.drawLabelPill(math.Min(x1, x2), math.Max(y1, y2)+10, ann.Label, colorObsidianBg, colorLightInk, ink)
		}

	case protocol.AnnotationDragPath:
		if len(ann.Points) >= 2 {
			c.drawDashedPolyline(ann.Points, ink)
			first := ann.Points[0]
			last := ann.Points[len(ann.Points)-1]
			prev := ann.Points[len(ann.Points)-2]
			c.drawEllipse(c.sx(first[0]), c.sy(first[1]), 6, 6, &ink, &colorWhite, 1.8)
			c.drawArrowHead(c.sx(prev[0]), c.sy(prev[1]), c.sx(last[0]), c.sy(last[1]), ink)
			if ann.Label != "" {
				c.drawLabelPill(c.sx(last[0])+10, c.sy(last[1])+10, ann.Label, colorObsidianBg, colorLightInk, ink)
			}
		} else {
			x1, y1 := c.sx(ann.X), c.sy(ann.Y)
			x2, y2 := c.sx(min(1000, ann.X+140)), c.sy(min(1000, ann.Y+60))
			if ann.X2 != nil {
				x2 = c.sx(*ann.X2)
			}
			if ann.Y2 != nil {
				y2 = c.sy(*ann.Y2)
			}
			c.drawEllipse(x1, y1, 6, 6, &ink, &colorWhite, 1.8)
			c.drawCurvedArrow(x1, y1, x2, y2, ink, true)
			if ann.Label != "" {
				c.drawLabelPill(x2+10, y2+10, ann.Label, colorObsidianBg, colorLightInk, ink)
			}
		}

	case protocol.AnnotationFreehand:
		if len(ann.Points) == 1 {
			c.drawEllipse(c.sx(ann.Points[0][0]), c.sy(ann.Points[0][1]), 3, 3, &ink, nil, 0)
		} else {
			for i := 0; i < len(ann.Points)-1; i++ {
				c.drawSegment(
					c.sx(ann.Points[i][0]), c.sy(ann.Points[i][1]),
					c.sx(ann.Points[i+1][0]), c.sy(ann.Points[i+1][1]),
					3.0, ink,
				)
			}
		}

	case protocol.AnnotationPointer:
		px, py := c.sx(ann.X), c.sy(ann.Y)
		ring1 := color.NRGBA{R: ink.R, G: ink.G, B: ink.B, A: 185}
		ring2 := color.NRGBA{R: ink.R, G: ink.G, B: ink.B, A: 95}
		c.drawEllipse(px, py, 14, 14, nil, &ring1, 2.2)
		c.drawEllipse(px, py, 24, 24, nil, &ring2, 1.6)
		c.drawPointerPolygon(px, py, ink)
		if ann.Label != "" {
			c.drawLabelPill(px+22, py-14, ann.Label, colorObsidianBg, colorLightInk, ink)
		}

	case protocol.AnnotationStep:
		cx, cy := c.sx(ann.X), c.sy(ann.Y)
		badgeCol := ink
		if ann.Checked {
			badgeCol = colorEmerald
		}
		c.drawEllipse(cx, cy, 14, 14, &badgeCol, &colorWhite, 2.0)
		if ann.Checked {
			// Crisp geometric checkmark inside the badge.
			c.drawSegment(cx-6, cy+0.5, cx-1.5, cy+5.0, 2.6, colorWhite)
			c.drawSegment(cx-1.5, cy+5.0, cx+6.5, cy-4.5, 2.6, colorWhite)
		} else {
			num := ann.StepNumber
			if num <= 0 {
				num = 1
			}
			txt := strconv.Itoa(num)
			tw := textWidth(txt, 2)
			c.drawBitmapText(int(cx)-tw/2, int(cy)-7, txt, 2, colorWhite)
		}
		if ann.Label != "" {
			c.drawLabelPill(cx+20, cy-13, ann.Label, colorObsidianBg, colorLightInk, badgeCol)
		}

	case protocol.AnnotationNote, protocol.AnnotationCallout:
		bg := parseHexOrRGBA(ann.BgColor, colorObsidianBg)
		fg := pickContrastingInk(bg, colorLightInk)
		text := strings.TrimSpace(ann.Label)
		if text == "" {
			if ann.Kind == protocol.AnnotationCallout {
				text = "Review pause"
			} else {
				text = "Note"
			}
		}
		c.drawLabelPill(c.sx(ann.X), c.sy(ann.Y), text, bg, fg, ink)

	case protocol.AnnotationSticker:
		c.drawSticker(ann, ink)

	case protocol.AnnotationShape:
		c.drawShape(ann, ink)

	case protocol.AnnotationTextField:
		c.drawTextField(ann, ink)
	}
}

func (c *canvas) drawPolyline(pts [][2]float64, closed bool, stroke color.NRGBA, strokeW float64) {
	if len(pts) < 2 {
		return
	}
	limit := len(pts) - 1
	if closed {
		limit = len(pts)
	}
	for i := 0; i < limit; i++ {
		a := pts[i]
		b := pts[(i+1)%len(pts)]
		if !isFiniteCoord(a[0], a[1], b[0], b[1]) {
			continue
		}
		c.drawSegment(a[0], a[1], b[0], b[1], strokeW, stroke)
	}
}

// drawFilledPolygon rasterizes convex or concave polygons via even-odd scanlines.
func (c *canvas) drawFilledPolygon(pts [][2]float64, col color.NRGBA) {
	n := len(pts)
	if n < 3 {
		return
	}
	minYF, maxYF := math.Inf(1), math.Inf(-1)
	for _, p := range pts {
		if !isFiniteCoord(p[0], p[1]) {
			return
		}
		if p[1] < minYF {
			minYF = p[1]
		}
		if p[1] > maxYF {
			maxYF = p[1]
		}
	}
	minY := clampInt(int(math.Floor(minYF)), 0, c.h-1)
	maxY := clampInt(int(math.Ceil(maxYF)), 0, c.h-1)
	if minY > maxY {
		return
	}
	p0, p1, p2, p3, inv := c.premulBytes(col)
	xs := make([]float64, 0, 16)
	for y := minY; y <= maxY; y++ {
		fy := float64(y) + 0.5
		xs = xs[:0]
		for i := 0; i < n; i++ {
			a := pts[i]
			b := pts[(i+1)%n]
			if (a[1] <= fy && b[1] > fy) || (b[1] <= fy && a[1] > fy) {
				xs = append(xs, a[0]+(fy-a[1])*(b[0]-a[0])/(b[1]-a[1]))
			}
		}
		// Insertion sort for small scanline crossing counts.
		for i := 1; i < len(xs); i++ {
			v := xs[i]
			j := i - 1
			for j >= 0 && xs[j] > v {
				xs[j+1] = xs[j]
				j--
			}
			xs[j+1] = v
		}
		for i := 0; i+1 < len(xs); i += 2 {
			x0 := int(math.Ceil(xs[i] - 0.5))
			x1 := int(math.Floor(xs[i+1] + 0.5))
			c.fillSpanPremul(x0, x1, y, p0, p1, p2, p3, inv)
		}
	}
}

func (c *canvas) drawQuadCurve(x1, y1, cx, cy, x2, y2, thickness float64, col color.NRGBA, dashed bool) {
	if !isFiniteCoord(x1, y1, cx, cy, x2, y2) {
		return
	}
	x1, y1 = c.clampCoord(x1, y1)
	cx, cy = c.clampCoord(cx, cy)
	x2, y2 = c.clampCoord(x2, y2)
	dist := math.Hypot(x2-x1, y2-y1)
	if !isFiniteCoord(dist) || dist < 1 {
		return
	}
	steps := clampInt(int(dist/10), 10, 48)
	prevX, prevY := x1, y1
	for i := 1; i <= steps; i++ {
		t := float64(i) / float64(steps)
		u := 1.0 - t
		nx := u*u*x1 + 2*u*t*cx + t*t*x2
		ny := u*u*y1 + 2*u*t*cy + t*t*y2
		if !dashed || (i%2 == 1) {
			c.drawSegment(prevX, prevY, nx, ny, thickness, col)
		}
		prevX, prevY = nx, ny
	}
}

func (c *canvas) drawSticker(ann protocol.Annotation, ink color.NRGBA) {
	spec := overlays.StickerSpecFor(ann.Sticker)
	cx, cy := c.sx(ann.X), c.sy(ann.Y)
	w := math.Max(44, c.sx(max(ann.W, 0)))
	if ann.W <= 0 {
		w = math.Max(44, c.sx(spec.W))
	}
	h := w
	if ann.H > 0 {
		h = math.Max(44, c.sy(ann.H))
	}
	r := math.Min(w, h) / 2
	// Die-cut white outer rim + canonical sticker accent badge body.
	bg := parseHexOrRGBA(spec.Accent, ink)
	c.drawEllipse(cx, cy, r, r, &colorWhite, nil, 0)
	innerR := math.Max(10, r-4)
	c.drawEllipse(cx, cy, innerR, innerR, &bg, nil, 0)

	fg := pickContrastingInk(bg, colorWhite)
	switch spec.Name {
	case "check":
		c.drawSegment(cx-innerR*0.42, cy+innerR*0.02, cx-innerR*0.1, cy+innerR*0.36, 3.2, fg)
		c.drawSegment(cx-innerR*0.1, cy+innerR*0.36, cx+innerR*0.46, cy-innerR*0.32, 3.2, fg)
	case "cross":
		d := innerR * 0.38
		c.drawSegment(cx-d, cy-d, cx+d, cy+d, 3.2, fg)
		c.drawSegment(cx+d, cy-d, cx-d, cy+d, 3.2, fg)
	case "star":
		starSpec := overlays.ShapeSpecFor("star")
		c.drawPolyline(
			overlays.StarPolygonPts(
				cx,
				cy,
				innerR*0.62,
				innerR*0.62,
				starSpec.Sides,
				starSpec.InnerRatio,
				starSpec.StartAngleDeg*math.Pi/180,
			),
			true,
			fg,
			2.4,
		)
	case "warning":
		c.drawPolyline(
			overlays.RegularPolygonPts(cx, cy+innerR*0.08, innerR*0.58, innerR*0.58, 3, -math.Pi/2),
			true,
			fg,
			2.4,
		)
	case "target":
		c.drawEllipse(cx, cy, innerR*0.62, innerR*0.62, nil, &fg, 2.2)
		c.drawEllipse(cx, cy, innerR*0.24, innerR*0.24, &fg, nil, 0)
	default:
		glyph := strings.ToUpper(spec.Name)
		if len(glyph) > 2 {
			glyph = glyph[:2]
		}
		tw := textWidth(glyph, 2)
		c.drawBitmapText(int(cx)-tw/2, int(cy)-7, glyph, 2, fg)
	}
	if ann.Label != "" {
		c.drawLabelPill(cx-w/2, cy+r+8, ann.Label, colorObsidianBg, colorLightInk, bg)
	}
}

func (c *canvas) drawShape(ann protocol.Annotation, ink color.NRGBA) {
	spec := overlays.ShapeSpecFor(ann.Shape)
	if spec.Geometry == "linear" {
		x1, y1 := c.sx(ann.X), c.sy(ann.Y)
		span := c.sx(ann.W)
		if ann.W <= 0 || span < 32 {
			span = math.Max(32, c.sx(spec.LinearSpan))
		}
		x2, y2 := x1+span, y1
		if ann.X2 != nil {
			x2 = c.sx(*ann.X2)
		}
		if ann.Y2 != nil {
			y2 = c.sy(*ann.Y2)
		}
		if spec.CurveBulgeRatio > 0 {
			bulge := math.Min(spec.CurveBulgeMax, math.Hypot(x2-x1, y2-y1)*spec.CurveBulgeRatio)
			c.drawQuadCurve(x1, y1, (x1+x2)/2, (y1+y2)/2+bulge, x2, y2, spec.StrokeWidth, ink, false)
		} else {
			c.drawSegment(x1, y1, x2, y2, spec.StrokeWidth, ink)
		}
		if spec.DoubleArrow {
			c.drawArrowHead(x1, y1, x2, y2, ink)
			c.drawArrowHead(x2, y2, x1, y1, ink)
		}
		if ann.Label != "" {
			c.drawLabelPill(math.Min(x1, x2), math.Max(y1, y2)+10, ann.Label, colorObsidianBg, colorLightInk, ink)
		}
		return
	}

	x, y := c.sx(ann.X), c.sy(ann.Y)
	defW, defH := ann.W, ann.H
	if defW <= 0 {
		defW = spec.W
	}
	if defH <= 0 {
		defH = spec.H
	}
	w, h := math.Max(28, c.sx(defW)), math.Max(28, c.sy(defH))
	plan := overlays.EvaluateShapePlan(spec.Name, x, y, w, h)
	var fillPtr *color.NRGBA
	if plan.Fillable {
		fillStr := strings.ToLower(strings.TrimSpace(ann.Fill))
		if fillStr != "none" && fillStr != "transparent" {
			fc := parseHexOrRGBA(ann.Fill, color.NRGBA{R: ink.R, G: ink.G, B: ink.B, A: 36})
			fillPtr = &fc
		}
	}

	switch plan.Spec.Geometry {
	case "rounded_rect":
		c.drawRoundedBox(x, y, w, h, plan.CornerRadius, fillPtr, &ink, plan.StrokeWidth)
	case "ellipse", "ring":
		for i, el := range plan.Ellipses {
			sw := plan.StrokeWidth
			if i > 0 {
				sw = math.Max(2.0, plan.StrokeWidth-0.8)
			}
			c.drawEllipse(el[0], el[1], el[2], el[3], fillPtr, &ink, sw)
		}
	default:
		for _, pts := range plan.Subpaths {
			if plan.Closed && fillPtr != nil {
				c.drawFilledPolygon(pts, *fillPtr)
			}
			c.drawPolyline(pts, plan.Closed, ink, plan.StrokeWidth)
		}
	}
	if ann.Label != "" {
		c.drawLabelPill(x, y+h+8, ann.Label, colorObsidianBg, colorLightInk, ink)
	}
}

func (c *canvas) drawTextField(ann protocol.Annotation, ink color.NRGBA) {
	spec := overlays.TextFieldSpecFor(ann.Variant)
	variant := spec.Name
	var defaultBg color.NRGBA
	if spec.RenderBg == "accent" {
		defaultBg = ink
	} else {
		defaultBg = parseHexOrRGBA(spec.RenderBg, colorObsidianBg)
	}
	bg := parseHexOrRGBA(ann.BgColor, defaultBg)
	fg := pickContrastingInk(bg, colorLightInk)

	title := strings.TrimSpace(ann.Title)
	body := strings.TrimSpace(ann.Text)
	if body == "" {
		body = strings.TrimSpace(ann.Label)
	}
	if body == "" && title == "" {
		body = "Text"
	}
	if variant == "badge" {
		txt := body
		if txt == "" {
			txt = title
		}
		c.drawLabelPill(c.sx(ann.X), c.sy(ann.Y), txt, bg, fg, ink)
		return
	}

	scale := 2
	if ann.FontSize == "lg" || ann.FontSize == "xl" || variant == "heading" {
		scale = 3
	}
	lines := make([]string, 0, 4)
	if title != "" {
		lines = append(lines, truncateASCII(title, 34))
	}
	for _, rawLine := range strings.Split(body, "\n") {
		t := truncateASCII(rawLine, 42)
		if t != "" {
			lines = append(lines, t)
		}
		if len(lines) >= 6 {
			break
		}
	}
	if len(lines) == 0 {
		lines = append(lines, "Text")
	}

	maxW := 0
	for _, l := range lines {
		if tw := textWidth(l, scale); tw > maxW {
			maxW = tw
		}
	}
	padX, padY := 14, 10
	lineH := 7*scale + 6
	bw := float64(maxW + padX*2)
	if reqW := c.sx(ann.W); reqW > bw {
		bw = reqW
	}
	if maxCanvasW := math.Max(48, float64(c.w)-16); bw > maxCanvasW {
		bw = maxCanvasW
	}
	bh := float64(len(lines)*lineH + padY*2)
	lx := clampFloat(c.sx(ann.X), 8, math.Max(8, float64(c.w)-bw-8))
	ly := clampFloat(c.sy(ann.Y), 8, math.Max(8, float64(c.h)-bh-8))

	border := color.NRGBA{R: ink.R, G: ink.G, B: ink.B, A: 200}
	radius := 10.0
	if variant == "sticky" {
		radius = 4.0
		border = color.NRGBA{R: 202, G: 138, B: 4, A: 160}
	}
	c.drawRoundedBox(lx, ly, bw, bh, radius, &bg, &border, 1.8)
	if variant == "quote" {
		c.drawSegment(lx+5, ly+8, lx+5, ly+bh-8, 4.0, ink)
	}
	if variant == "speech" && ann.X2 != nil && ann.Y2 != nil {
		c.drawSegment(lx+bw*0.25, ly+bh, c.sx(*ann.X2), c.sy(*ann.Y2), 2.2, border)
	}
	for i, line := range lines {
		c.drawBitmapText(int(lx)+padX, int(ly)+padY+i*lineH, line, scale, fg)
	}
}

func isFiniteCoord(vals ...float64) bool {
	for _, v := range vals {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return false
		}
	}
	return true
}

func (c *canvas) clampCoord(x, y float64) (float64, float64) {
	maxSpan := float64(c.w)
	if float64(c.h) > maxSpan {
		maxSpan = float64(c.h)
	}
	if maxSpan < 1024 {
		maxSpan = 1024
	}
	limit := maxSpan * 4
	if x < -limit {
		x = -limit
	} else if x > limit {
		x = limit
	}
	if y < -limit {
		y = -limit
	} else if y > limit {
		y = limit
	}
	return x, y
}

func (c *canvas) drawCurvedArrow(x1, y1, x2, y2 float64, ink color.NRGBA, dashed bool) {
	if !isFiniteCoord(x1, y1, x2, y2) {
		return
	}
	x1, y1 = c.clampCoord(x1, y1)
	x2, y2 = c.clampCoord(x2, y2)
	dx, dy := x2-x1, y2-y1
	dist := math.Hypot(dx, dy)
	if !isFiniteCoord(dist) || dist < 1 {
		return
	}
	bend := math.Min(48, dist*0.2)
	ctrlX := (x1+x2)/2 - (dy/dist)*bend
	ctrlY := (y1+y2)/2 + (dx/dist)*bend
	c.drawQuadCurve(x1, y1, ctrlX, ctrlY, x2, y2, 3.0, ink, dashed)
	c.drawArrowHead(ctrlX, ctrlY, x2, y2, ink)
}

func (c *canvas) drawDashedPolyline(pts [][2]int, ink color.NRGBA) {
	const dashLen = 10.0
	const gapLen = 6.0
	const maxDashIters = 2048
	drawOn := true
	rem := dashLen
	for i := 0; i < len(pts)-1; i++ {
		x0, y0 := c.sx(pts[i][0]), c.sy(pts[i][1])
		x1, y1 := c.sx(pts[i+1][0]), c.sy(pts[i+1][1])
		if !isFiniteCoord(x0, y0, x1, y1) {
			continue
		}
		x0, y0 = c.clampCoord(x0, y0)
		x1, y1 = c.clampCoord(x1, y1)
		segLen := math.Hypot(x1-x0, y1-y0)
		if !isFiniteCoord(segLen) || segLen < 0.5 {
			continue
		}
		ux, uy := (x1-x0)/segLen, (y1-y0)/segLen
		pos := 0.0
		for iters := 0; pos < segLen && iters < maxDashIters; iters++ {
			step := math.Min(rem, segLen-pos)
			if step <= 0 {
				break
			}
			if drawOn {
				c.drawSegment(x0+ux*pos, y0+uy*pos, x0+ux*(pos+step), y0+uy*(pos+step), 3.0, ink)
			}
			pos += step
			rem -= step
			if rem <= 0.01 {
				drawOn = !drawOn
				if drawOn {
					rem = dashLen
				} else {
					rem = gapLen
				}
			}
		}
	}
}

func (c *canvas) drawArrowHead(fromX, fromY, tipX, tipY float64, ink color.NRGBA) {
	tx := tipX - fromX
	ty := tipY - fromY
	tlen := math.Hypot(tx, ty)
	if tlen < 1e-4 {
		return
	}
	ux, uy := tx/tlen, ty/tlen
	headLen := 15.0
	headW := 7.5
	bx := tipX - ux*headLen
	by := tipY - uy*headLen
	px := -uy * headW
	py := ux * headW
	c.drawFilledTriangle(tipX, tipY, bx+px, by+py, bx-px, by-py, ink)
}

func (c *canvas) drawPointerPolygon(x, y float64, fill color.NRGBA) {
	// Crisp 2-triangle pointer arrow anchored at (x, y).
	c.drawFilledTriangle(x, y, x+17, y+8, x+9, y+11, fill)
	c.drawFilledTriangle(x, y, x+9, y+11, x+6, y+19, fill)
	c.drawSegment(x, y, x+17, y+8, 1.6, colorWhite)
	c.drawSegment(x+17, y+8, x+9, y+11, 1.6, colorWhite)
	c.drawSegment(x+9, y+11, x+6, y+19, 1.6, colorWhite)
	c.drawSegment(x+6, y+19, x, y, 1.6, colorWhite)
}

func (c *canvas) drawGhostCursor(cur *protocol.GhostCursor) {
	px, py := c.sx(cur.X), c.sy(cur.Y)
	rippleCol := colorCobalt
	doubleRing := false
	switch strings.ToLower(strings.TrimSpace(cur.ActionKind)) {
	case "double_click":
		rippleCol = colorCobalt
		doubleRing = true
	case "right_click":
		rippleCol = colorAmber
	case "drag":
		rippleCol = colorEmerald
	case "safety_blocked":
		rippleCol = colorCoral
		doubleRing = true
	}

	outer := color.NRGBA{R: rippleCol.R, G: rippleCol.G, B: rippleCol.B, A: 175}
	c.drawEllipse(px, py, 16, 16, nil, &outer, 2.4)
	if doubleRing {
		outer2 := color.NRGBA{R: rippleCol.R, G: rippleCol.G, B: rippleCol.B, A: 115}
		c.drawEllipse(px, py, 26, 26, nil, &outer2, 2.0)
	}
	c.drawPointerPolygon(px, py, rippleCol)
	if strings.TrimSpace(cur.Label) != "" {
		c.drawLabelPill(px+20, py+16, cur.Label, colorObsidianBg, colorLightInk, rippleCol)
	}
}

func (c *canvas) drawCard(card protocol.OverlayCard) {
	w := math.Max(180, math.Min(420, c.sx(card.W)))
	h := math.Max(72, math.Min(360, c.sy(card.H)))
	x := clampFloat(c.sx(card.X), 8, math.Max(8, float64(c.w)-w-8))
	y := clampFloat(c.sy(card.Y), 8, math.Max(8, float64(c.h)-h-8))
	bg := parseHexOrRGBA(card.BgColor, colorObsidianBg)
	fg := pickContrastingInk(bg, parseHexOrRGBA(card.FgColor, colorLightInk))
	accent := parseHexOrRGBA(card.AccentColor, colorDefaultInk)

	c.drawRoundedBox(x, y, w, h, 12, &bg, &accent, 2.0)
	if card.Title != "" {
		c.drawBitmapText(int(x)+12, int(y)+12, truncateASCII(card.Title, 34), 2, fg)
	}
	if card.Subtitle != "" {
		subFg := color.NRGBA{R: fg.R, G: fg.G, B: fg.B, A: 185}
		c.drawBitmapText(int(x)+12, int(y)+32, truncateASCII(card.Subtitle, 48), 1, subFg)
	}
}

func (c *canvas) drawBanner(b *protocol.OverlayTextBanner) {
	text := truncateASCII(strings.TrimSpace(b.Text), 72)
	if text == "" {
		return
	}
	bg := parseHexOrRGBA(b.BgColor, colorObsidianBg)
	fg := pickContrastingInk(bg, parseHexOrRGBA(b.FgColor, colorLightInk))
	border := color.NRGBA{R: 59, G: 130, B: 246, A: 140}
	scale := 2
	tw := textWidth(text, scale)
	padX := 16
	padY := 10
	bw := math.Min(float64(c.w-32), float64(tw+padX*2))
	bh := float64(7*scale + padY*2)
	bx := (float64(c.w) - bw) / 2
	by := 18.0
	c.drawRoundedBox(bx, by, bw, bh, 12, &bg, &border, 1.8)
	c.drawBitmapText(int(bx)+padX, int(by)+padY, text, scale, fg)
}

func (c *canvas) drawLabelPill(x, y float64, rawText string, bg, fg, accent color.NRGBA) {
	text := truncateASCII(strings.TrimSpace(rawText), 42)
	if text == "" {
		return
	}
	scale := 2
	tw := textWidth(text, scale)
	padX := 10
	padY := 6
	pw := float64(tw + padX*2)
	ph := float64(7*scale + padY*2)
	lx := clampFloat(x, 8, math.Max(8, float64(c.w)-pw-8))
	ly := clampFloat(y, 8, math.Max(8, float64(c.h)-ph-8))
	border := color.NRGBA{R: accent.R, G: accent.G, B: accent.B, A: 180}
	c.drawRoundedBox(lx, ly, pw, ph, 8, &bg, &border, 1.5)
	c.drawBitmapText(int(lx)+padX, int(ly)+padY, text, scale, fg)
}

func clamp01(v float64) float64 {
	if v <= 0 {
		return 0
	}
	if v >= 1 {
		return 1
	}
	return v
}

func clampFloat(v, lo, hi float64) float64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func truncateASCII(s string, maxChars int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) <= maxChars {
		return s
	}
	if maxChars <= 3 {
		return s[:maxChars]
	}
	return s[:maxChars-3] + "..."
}

func parseHexOrRGBA(raw string, fallback color.NRGBA) color.NRGBA {
	s := strings.TrimSpace(strings.ToLower(raw))
	if s == "" {
		return fallback
	}
	if strings.HasPrefix(s, "#") {
		hex := s[1:]
		switch len(hex) {
		case 3:
			r, e1 := strconv.ParseUint(string([]byte{hex[0], hex[0]}), 16, 8)
			g, e2 := strconv.ParseUint(string([]byte{hex[1], hex[1]}), 16, 8)
			b, e3 := strconv.ParseUint(string([]byte{hex[2], hex[2]}), 16, 8)
			if e1 == nil && e2 == nil && e3 == nil {
				return color.NRGBA{R: byte(r), G: byte(g), B: byte(b), A: 255}
			}
		case 6:
			r, e1 := strconv.ParseUint(hex[0:2], 16, 8)
			g, e2 := strconv.ParseUint(hex[2:4], 16, 8)
			b, e3 := strconv.ParseUint(hex[4:6], 16, 8)
			if e1 == nil && e2 == nil && e3 == nil {
				return color.NRGBA{R: byte(r), G: byte(g), B: byte(b), A: 255}
			}
		case 8:
			r, e1 := strconv.ParseUint(hex[0:2], 16, 8)
			g, e2 := strconv.ParseUint(hex[2:4], 16, 8)
			b, e3 := strconv.ParseUint(hex[4:6], 16, 8)
			a, e4 := strconv.ParseUint(hex[6:8], 16, 8)
			if e1 == nil && e2 == nil && e3 == nil && e4 == nil {
				return color.NRGBA{R: byte(r), G: byte(g), B: byte(b), A: byte(a)}
			}
		}
		return fallback
	}
	if strings.HasPrefix(s, "rgb(") || strings.HasPrefix(s, "rgba(") {
		open := strings.IndexByte(s, '(')
		closeIdx := strings.LastIndexByte(s, ')')
		if open > 0 && closeIdx > open {
			parts := strings.Split(s[open+1:closeIdx], ",")
			if len(parts) == 3 || len(parts) == 4 {
				r, e1 := strconv.ParseFloat(strings.TrimSpace(parts[0]), 64)
				g, e2 := strconv.ParseFloat(strings.TrimSpace(parts[1]), 64)
				b, e3 := strconv.ParseFloat(strings.TrimSpace(parts[2]), 64)
				a := 1.0
				if len(parts) == 4 {
					if af, err := strconv.ParseFloat(strings.TrimSpace(parts[3]), 64); err == nil {
						a = clamp01(af)
					}
				}
				if e1 == nil && e2 == nil && e3 == nil {
					return color.NRGBA{R: clampU8(r), G: clampU8(g), B: clampU8(b), A: clampU8(a * 255)}
				}
			}
		}
	}
	return fallback
}

func relativeLuminance(c color.NRGBA) float64 {
	lin := func(b byte) float64 {
		v := float64(b) / 255.0
		if v <= 0.04045 {
			return v / 12.92
		}
		return math.Pow((v+0.055)/1.055, 2.4)
	}
	return 0.2126*lin(c.R) + 0.7152*lin(c.G) + 0.0722*lin(c.B)
}

func pickContrastingInk(bg, preferred color.NRGBA) color.NRGBA {
	lBg := relativeLuminance(bg)
	lPref := relativeLuminance(preferred)
	hi, lo := math.Max(lBg, lPref), math.Min(lBg, lPref)
	if (hi+0.05)/(lo+0.05) >= 4.5 {
		return preferred
	}
	if lBg > 0.35 {
		return colorDarkInk
	}
	return colorLightInk
}

// Compact 5x7 uppercase/digits/punctuation bitmap font (5 columns x 7 rows, MSB = col 0).
var font5x7 = map[rune][7]byte{
	' ': {0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00},
	'0': {0x0E, 0x11, 0x13, 0x15, 0x19, 0x11, 0x0E},
	'1': {0x04, 0x0C, 0x04, 0x04, 0x04, 0x04, 0x0E},
	'2': {0x0E, 0x11, 0x01, 0x06, 0x08, 0x10, 0x1F},
	'3': {0x1F, 0x02, 0x04, 0x02, 0x01, 0x11, 0x0E},
	'4': {0x02, 0x06, 0x0A, 0x12, 0x1F, 0x02, 0x02},
	'5': {0x1F, 0x10, 0x1E, 0x01, 0x01, 0x11, 0x0E},
	'6': {0x06, 0x08, 0x10, 0x1E, 0x11, 0x11, 0x0E},
	'7': {0x1F, 0x01, 0x02, 0x04, 0x08, 0x08, 0x08},
	'8': {0x0E, 0x11, 0x11, 0x0E, 0x11, 0x11, 0x0E},
	'9': {0x0E, 0x11, 0x11, 0x0F, 0x01, 0x02, 0x0C},
	'A': {0x0E, 0x11, 0x11, 0x1F, 0x11, 0x11, 0x11},
	'B': {0x1E, 0x11, 0x11, 0x1E, 0x11, 0x11, 0x1E},
	'C': {0x0E, 0x11, 0x10, 0x10, 0x10, 0x11, 0x0E},
	'D': {0x1C, 0x12, 0x11, 0x11, 0x11, 0x12, 0x1C},
	'E': {0x1F, 0x10, 0x10, 0x1E, 0x10, 0x10, 0x1F},
	'F': {0x1F, 0x10, 0x10, 0x1E, 0x10, 0x10, 0x10},
	'G': {0x0E, 0x11, 0x10, 0x17, 0x11, 0x11, 0x0F},
	'H': {0x11, 0x11, 0x11, 0x1F, 0x11, 0x11, 0x11},
	'I': {0x0E, 0x04, 0x04, 0x04, 0x04, 0x04, 0x0E},
	'J': {0x07, 0x02, 0x02, 0x02, 0x02, 0x12, 0x0C},
	'K': {0x11, 0x12, 0x14, 0x18, 0x14, 0x12, 0x11},
	'L': {0x10, 0x10, 0x10, 0x10, 0x10, 0x10, 0x1F},
	'M': {0x11, 0x1B, 0x15, 0x15, 0x11, 0x11, 0x11},
	'N': {0x11, 0x19, 0x15, 0x13, 0x11, 0x11, 0x11},
	'O': {0x0E, 0x11, 0x11, 0x11, 0x11, 0x11, 0x0E},
	'P': {0x1E, 0x11, 0x11, 0x1E, 0x10, 0x10, 0x10},
	'Q': {0x0E, 0x11, 0x11, 0x11, 0x15, 0x12, 0x0D},
	'R': {0x1E, 0x11, 0x11, 0x1E, 0x14, 0x12, 0x11},
	'S': {0x0F, 0x10, 0x10, 0x0E, 0x01, 0x01, 0x1E},
	'T': {0x1F, 0x04, 0x04, 0x04, 0x04, 0x04, 0x04},
	'U': {0x11, 0x11, 0x11, 0x11, 0x11, 0x11, 0x0E},
	'V': {0x11, 0x11, 0x11, 0x11, 0x11, 0x0A, 0x04},
	'W': {0x11, 0x11, 0x11, 0x15, 0x15, 0x1B, 0x11},
	'X': {0x11, 0x11, 0x0A, 0x04, 0x0A, 0x11, 0x11},
	'Y': {0x11, 0x11, 0x0A, 0x04, 0x04, 0x04, 0x04},
	'Z': {0x1F, 0x01, 0x02, 0x04, 0x08, 0x10, 0x1F},
	'.': {0x00, 0x00, 0x00, 0x00, 0x00, 0x0C, 0x0C},
	',': {0x00, 0x00, 0x00, 0x00, 0x04, 0x04, 0x08},
	':': {0x00, 0x0C, 0x0C, 0x00, 0x0C, 0x0C, 0x00},
	'-': {0x00, 0x00, 0x00, 0x1F, 0x00, 0x00, 0x00},
	'/': {0x01, 0x02, 0x02, 0x04, 0x08, 0x08, 0x10},
	'!': {0x04, 0x04, 0x04, 0x04, 0x04, 0x00, 0x04},
	'?': {0x0E, 0x11, 0x02, 0x04, 0x04, 0x00, 0x04},
	'+': {0x00, 0x04, 0x04, 0x1F, 0x04, 0x04, 0x00},
	'(': {0x02, 0x04, 0x08, 0x08, 0x08, 0x04, 0x02},
	')': {0x08, 0x04, 0x02, 0x02, 0x02, 0x04, 0x08},
	'#': {0x0A, 0x1F, 0x0A, 0x0A, 0x1F, 0x0A, 0x00},
}

func textWidth(s string, scale int) int {
	n := len([]rune(s))
	if n == 0 {
		return 0
	}
	return (n*6 - 1) * scale
}

func (c *canvas) drawBitmapText(x, y int, text string, scale int, col color.NRGBA) {
	if scale < 1 {
		scale = 1
	}
	cx := x
	for _, r := range strings.ToUpper(text) {
		glyph, ok := font5x7[r]
		if !ok {
			glyph = font5x7[' ']
		}
		for row := 0; row < 7; row++ {
			bits := glyph[row]
			for colIdx := 0; colIdx < 5; colIdx++ {
				if (bits & (1 << (4 - colIdx))) != 0 {
					for sy := 0; sy < scale; sy++ {
						for sx := 0; sx < scale; sx++ {
							c.blendPixel(cx+colIdx*scale+sx, y+row*scale+sy, col, 1.0)
						}
					}
				}
			}
		}
		cx += 6 * scale
	}
}
