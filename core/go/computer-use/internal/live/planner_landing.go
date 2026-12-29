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

package live

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"strings"

	"google.golang.org/genai"
)

const (
	landingPatch        = 0.022 // patch edge as a fraction of frame width
	landingMinLumaDelta = 16    // per pixel
	landingMinPixels    = 0.02  // share of a patch that must change
	landingMinCovered   = 0.5
)

// dragPath is one drag in 0..1000 coordinates.
type dragPath struct{ X0, Y0, X1, Y1 int }

func dragsInCall(fc *genai.FunctionCall) []dragPath {
	if fc == nil {
		return nil
	}
	one := func(m map[string]any) (dragPath, bool) {
		var v [4]int
		for i, k := range []string{"x", "y", "to_x", "to_y"} {
			n, ok := anyToInt(m[k])
			if !ok {
				return dragPath{}, false
			}
			v[i] = n
		}
		return dragPath{v[0], v[1], v[2], v[3]}, true
	}
	var out []dragPath
	if fc.Name == "drag" {
		if d, ok := one(fc.Args); ok {
			out = append(out, d)
		}
	}
	return out
}

// dragsWithoutMark compares the frame the model acted on with the frame after
// its batch and returns the drags that left nothing behind: no change along the
// dragged box outline, none along its diagonal, and not at both ends (a move).
func dragsWithoutMark(before, after []byte, drags []dragPath) []dragPath {
	if len(drags) == 0 || len(before) == 0 || len(after) == 0 {
		return nil
	}
	pre, errPre := jpeg.Decode(bytes.NewReader(before))
	post, errPost := jpeg.Decode(bytes.NewReader(after))
	if errPre != nil || errPost != nil {
		return nil
	}
	changed := func(x, y float64) bool {
		return patchChanged(pre, post, x, y)
	}
	var missed []dragPath
	for _, d := range drags {
		x0, y0, x1, y1 := float64(d.X0), float64(d.Y0), float64(d.X1), float64(d.Y1)
		line := func(ax, ay, bx, by float64) (hit, n int) {
			const samples = 9
			for i := 0; i < samples; i++ {
				t := float64(i) / (samples - 1)
				if changed(ax+(bx-ax)*t, ay+(by-ay)*t) {
					hit++
				}
			}
			return hit, samples
		}
		diagHit, diagN := line(x0, y0, x1, y1)
		boxHit, boxN := 0, 0
		for _, e := range [][4]float64{{x0, y0, x1, y0}, {x1, y0, x1, y1}, {x1, y1, x0, y1}, {x0, y1, x0, y0}} {
			h, n := line(e[0], e[1], e[2], e[3])
			boxHit, boxN = boxHit+h, boxN+n
		}
		// Diamonds and ellipses only touch the middle of each box edge.
		mx, my := (x0+x1)/2, (y0+y1)/2
		innerHit, innerN := 0, 0
		for _, e := range [][4]float64{{mx, y0, x1, my}, {x1, my, mx, y1}, {mx, y1, x0, my}, {x0, my, mx, y0}} {
			h, n := line(e[0], e[1], e[2], e[3])
			innerHit, innerN = innerHit+h, innerN+n
		}
		if float64(innerHit) >= landingMinCovered*float64(innerN) ||
			float64(diagHit) >= landingMinCovered*float64(diagN) ||
			float64(boxHit) >= landingMinCovered*float64(boxN) ||
			(changed(x0, y0) && changed(x1, y1)) {
			continue
		}
		missed = append(missed, d)
	}
	return missed
}

// patchChanged reports whether enough pixels differ in a small square around a
// 0..1000 point. Comparing pixels, not averages, keeps thin or light strokes and
// a replaced object of similar brightness visible.
func patchChanged(pre, post image.Image, nx, ny float64) bool {
	pb, qb := pre.Bounds(), post.Bounds()
	half := max(int(float64(pb.Dx())*landingPatch/2), 2)
	at := func(b image.Rectangle, dx, dy int) (int, int) {
		return b.Min.X + int(
				(nx/1000+float64(dx)/float64(pb.Dx()))*float64(b.Dx()),
			), b.Min.Y + int(
				(ny/1000+float64(dy)/float64(pb.Dy()))*float64(b.Dy()),
			)
	}
	luma := func(img image.Image, x, y int) (int, bool) {
		if !(image.Point{X: x, Y: y}).In(img.Bounds()) {
			return 0, false
		}
		if yc, ok := img.(*image.YCbCr); ok {
			return int(yc.Y[yc.YOffset(x, y)]), true
		}
		return int(color.GrayModel.Convert(img.At(x, y)).(color.Gray).Y), true
	}
	diff, n := 0, 0
	for dy := -half; dy < half; dy++ {
		for dx := -half; dx < half; dx++ {
			px, py := at(pb, dx, dy)
			qx, qy := at(qb, dx, dy)
			a, okA := luma(pre, px, py)
			b, okB := luma(post, qx, qy)
			if !okA || !okB {
				continue
			}
			n++
			if d := a - b; d >= landingMinLumaDelta || d <= -landingMinLumaDelta {
				diff++
			}
		}
	}
	return n > 0 && float64(diff) >= landingMinPixels*float64(n)
}

func formatMissedDrags(missed []dragPath) string {
	parts := make([]string, len(missed))
	for i, d := range missed {
		parts[i] = fmt.Sprintf("(%d,%d)->(%d,%d)", d.X0, d.Y0, d.X1, d.Y1)
	}
	return "[NO MARK: could not confirm that these drags drew anything at their target: " + strings.Join(parts, ", ") +
		". Check the screenshot. If something should be there, a panel or toolbar that opened with the tool may have covered that spot, even if it is closed now: use a clear area instead of the same coordinates.]"
}
