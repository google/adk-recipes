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
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"reflect"
	"testing"
)

func TestDragsWithoutMark(t *testing.T) {
	t.Parallel()
	const w, h = 1280, 840
	canvas := func(paint func(*image.RGBA)) []byte {
		img := image.NewRGBA(image.Rect(0, 0, w, h))
		draw.Draw(img, img.Bounds(), image.White, image.Point{}, draw.Src)
		if paint != nil {
			paint(img)
		}
		var b bytes.Buffer
		if err := jpeg.Encode(&b, img, &jpeg.Options{Quality: 75}); err != nil {
			t.Fatal(err)
		}
		return b.Bytes()
	}
	fill := func(img *image.RGBA, x0, y0, x1, y1 int, c color.Color) {
		draw.Draw(
			img,
			image.Rect(x0*w/1000, y0*h/1000, x1*w/1000, y1*h/1000),
			image.NewUniform(c),
			image.Point{},
			draw.Src,
		)
	}
	outline := func(img *image.RGBA, d dragPath) {
		fill(img, d.X0, d.Y0, d.X1, d.Y0+3, color.Black)
		fill(img, d.X0, d.Y1-3, d.X1, d.Y1, color.Black)
		fill(img, d.X0, d.Y0, d.X0+2, d.Y1, color.Black)
		fill(img, d.X1-2, d.Y0, d.X1, d.Y1, color.Black)
	}
	hidden, box := dragPath{130, 460, 270, 540}, dragPath{330, 460, 470, 540}
	arrow, move := dragPath{500, 280, 600, 440}, dragPath{700, 200, 850, 700}
	grey := color.Gray{Y: 225}
	before := canvas(func(img *image.RGBA) { fill(img, 680, 180, 720, 220, color.Black) })
	after := canvas(func(img *image.RGBA) {
		fill(img, 10, 100, 168, 900, grey) // panel that opened with the tool
		outline(img, box)
		for i := 0; i <= 200; i++ {
			x, y := 500+i/2, 280+i*160/200
			fill(img, x, y, x+3, y+4, color.Black)
		}
		fill(img, 830, 680, 870, 720, color.Black)
	})
	got := dragsWithoutMark(before, after, []dragPath{hidden, box, arrow, move})
	if !reflect.DeepEqual(got, []dragPath{hidden}) {
		t.Fatalf("missed = %v, want only %v", got, hidden)
	}
	if got := dragsWithoutMark(nil, after, []dragPath{hidden}); got != nil {
		t.Fatalf("no before frame must report nothing, got %v", got)
	}
}
