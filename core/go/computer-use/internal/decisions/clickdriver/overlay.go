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

// Package clickdriver provides structured interactive control bounding boxes
// and Decisions-driven UI action selection for desktop and web interfaces.
package clickdriver

import (
	"bytes"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
)

// Box represents an interactive UI control in 0..1000 normalized screen coords.
type Box struct {
	ID             string
	Label          string
	Role           string
	Value          string
	Shown          string // visible text that the label leaves out, such as a dropdown's current choice
	ValueTruncated bool
	Checked        *bool
	Selected       bool
	IsSubmit       bool
	IsSearch       bool
	Secret         bool
	Focused        bool
	SubmitsField   string
	X1             int
	Y1             int
	X2             int
	Y2             int
}

// Center returns the clamped 0..1000 center point of the box.
func (b Box) Center() (int, int) {
	return clampNorm((b.X1 + b.X2) / 2), clampNorm((b.Y1 + b.Y2) / 2)
}

// Contains reports whether (x, y) on the 0..1000 grid lies inside the box with
// optional padding pad.
func (b Box) Contains(x, y, pad int) bool {
	return x >= b.X1-pad && x <= b.X2+pad && y >= b.Y1-pad && y <= b.Y2+pad
}

func clampNorm(v int) int {
	if v < 0 {
		return 0
	}
	if v > 1000 {
		return 1000
	}
	return v
}

// Minimal crisp 5x7 uppercase/digit bitmap font for pure-Go <1ms label rendering.
var font5x7 = map[rune][7]uint8{
	'0': {0b01110, 0b10001, 0b10011, 0b10101, 0b11001, 0b10001, 0b01110},
	'1': {0b00100, 0b01100, 0b00100, 0b00100, 0b00100, 0b00100, 0b01110},
	'2': {0b01110, 0b10001, 0b00001, 0b00110, 0b01000, 0b10000, 0b11111},
	'3': {0b11110, 0b00001, 0b00001, 0b01110, 0b00001, 0b00001, 0b11110},
	'4': {0b00010, 0b00110, 0b01010, 0b10010, 0b11111, 0b00010, 0b00010},
	'5': {0b11111, 0b10000, 0b11110, 0b00001, 0b00001, 0b10001, 0b01110},
	'6': {0b00110, 0b01000, 0b10000, 0b11110, 0b10001, 0b10001, 0b01110},
	'7': {0b11111, 0b00001, 0b00010, 0b00100, 0b01000, 0b01000, 0b01000},
	'8': {0b01110, 0b10001, 0b10001, 0b01110, 0b10001, 0b10001, 0b01110},
	'9': {0b01110, 0b10001, 0b10001, 0b01111, 0b00001, 0b00010, 0b01100},
	'A': {0b01110, 0b10001, 0b10001, 0b11111, 0b10001, 0b10001, 0b10001},
	'B': {0b11110, 0b10001, 0b10001, 0b11110, 0b10001, 0b10001, 0b11110},
	'C': {0b01110, 0b10001, 0b10000, 0b10000, 0b10000, 0b10001, 0b01110},
	'D': {0b11100, 0b10010, 0b10001, 0b10001, 0b10001, 0b10010, 0b11100},
	'E': {0b11111, 0b10000, 0b10000, 0b11110, 0b10000, 0b10000, 0b11111},
	'F': {0b11111, 0b10000, 0b10000, 0b11110, 0b10000, 0b10000, 0b10000},
	'G': {0b01110, 0b10001, 0b10000, 0b10111, 0b10001, 0b10001, 0b01110},
	'H': {0b10001, 0b10001, 0b10001, 0b11111, 0b10001, 0b10001, 0b10001},
	'I': {0b01110, 0b00100, 0b00100, 0b00100, 0b00100, 0b00100, 0b01110},
	'J': {0b00111, 0b00010, 0b00010, 0b00010, 0b10010, 0b10010, 0b01100},
	'K': {0b10001, 0b10010, 0b10100, 0b11000, 0b10100, 0b10010, 0b10001},
	'L': {0b10000, 0b10000, 0b10000, 0b10000, 0b10000, 0b10000, 0b11111},
	'M': {0b10001, 0b11011, 0b10101, 0b10101, 0b10001, 0b10001, 0b10001},
	'N': {0b10001, 0b11001, 0b10101, 0b10011, 0b10001, 0b10001, 0b10001},
	'O': {0b01110, 0b10001, 0b10001, 0b10001, 0b10001, 0b10001, 0b01110},
	'P': {0b11110, 0b10001, 0b10001, 0b11110, 0b10000, 0b10000, 0b10000},
	'Q': {0b01110, 0b10001, 0b10001, 0b10001, 0b10101, 0b10010, 0b01101},
	'R': {0b11110, 0b10001, 0b10001, 0b11110, 0b10100, 0b10010, 0b10001},
	'S': {0b01111, 0b10000, 0b10000, 0b01110, 0b00001, 0b00001, 0b11110},
	'T': {0b11111, 0b00100, 0b00100, 0b00100, 0b00100, 0b00100, 0b00100},
}

func cloneRGBA(src image.Image) *image.RGBA {
	b := src.Bounds()
	dst := image.NewRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	draw.Draw(dst, dst.Bounds(), src, b.Min, draw.Src)
	return dst
}

func blendPixel(img *image.RGBA, x, y int, c color.RGBA) {
	if !image.Pt(x, y).In(img.Bounds()) {
		return
	}
	if c.A == 255 {
		img.SetRGBA(x, y, c)
		return
	}
	off := img.PixOffset(x, y)
	a := uint32(c.A)
	inv := 255 - a
	img.Pix[off+0] = uint8((uint32(c.R)*a + uint32(img.Pix[off+0])*inv) / 255)
	img.Pix[off+1] = uint8((uint32(c.G)*a + uint32(img.Pix[off+1])*inv) / 255)
	img.Pix[off+2] = uint8((uint32(c.B)*a + uint32(img.Pix[off+2])*inv) / 255)
	img.Pix[off+3] = 255
}

func fillRect(img *image.RGBA, x0, y0, x1, y1 int, c color.RGBA) {
	b := img.Bounds()
	if x0 < b.Min.X {
		x0 = b.Min.X
	}
	if y0 < b.Min.Y {
		y0 = b.Min.Y
	}
	if x1 > b.Max.X {
		x1 = b.Max.X
	}
	if y1 > b.Max.Y {
		y1 = b.Max.Y
	}
	for y := y0; y < y1; y++ {
		for x := x0; x < x1; x++ {
			blendPixel(img, x, y, c)
		}
	}
}

func drawText(img *image.RGBA, x, y int, text string, scale int, fg color.RGBA) {
	if scale < 1 {
		scale = 1
	}
	curX := x
	for _, r := range text {
		glyph, ok := font5x7[r]
		if !ok {
			curX += 6 * scale
			continue
		}
		for row := 0; row < 7; row++ {
			bits := glyph[row]
			for col := 0; col < 5; col++ {
				if (bits>>(4-col))&1 == 1 {
					fillRect(img, curX+col*scale, y+row*scale, curX+(col+1)*scale, y+(row+1)*scale, fg)
				}
			}
		}
		curX += 6 * scale
	}
}

func encodeJPEG(img image.Image, quality int) ([]byte, error) {
	if quality <= 0 {
		quality = 75
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: quality}); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func decodeJPEG(raw []byte) (image.Image, error) {
	return jpeg.Decode(bytes.NewReader(raw))
}

func resizeNearestOrBilinear(src image.Image, dstW, dstH int) *image.RGBA {
	sb := src.Bounds()
	sw, sh := sb.Dx(), sb.Dy()
	if sw == dstW && sh == dstH {
		return cloneRGBA(src)
	}
	dst := image.NewRGBA(image.Rect(0, 0, dstW, dstH))
	switch s := src.(type) {
	case *image.YCbCr:
		for y := 0; y < dstH; y++ {
			sy := sb.Min.Y + (y*sh)/dstH
			yOff := s.YOffset(sb.Min.X, sy)
			cOff := s.COffset(sb.Min.X, sy)
			dstRow := y * dst.Stride
			for x := 0; x < dstW; x++ {
				sx := (x * sw) / dstW
				yy := s.Y[yOff+sx]
				var ci int
				switch s.SubsampleRatio {
				case image.YCbCrSubsampleRatio420, image.YCbCrSubsampleRatio422:
					ci = cOff + (sx >> 1)
				default:
					ci = cOff + sx
				}
				r, g, b := color.YCbCrToRGB(yy, s.Cb[ci], s.Cr[ci])
				di := dstRow + x*4
				dst.Pix[di+0] = r
				dst.Pix[di+1] = g
				dst.Pix[di+2] = b
				dst.Pix[di+3] = 255
			}
		}
		return dst
	case *image.RGBA:
		for y := 0; y < dstH; y++ {
			sy := sb.Min.Y + (y*sh)/dstH
			srcRow := (sy - sb.Min.Y) * s.Stride
			dstRow := y * dst.Stride
			for x := 0; x < dstW; x++ {
				sx := (x * sw) / dstW
				si := srcRow + sx*4
				di := dstRow + x*4
				copy(dst.Pix[di:di+4], s.Pix[si:si+4])
			}
		}
		return dst
	default:
		for y := 0; y < dstH; y++ {
			sy := sb.Min.Y + (y*sh)/dstH
			for x := 0; x < dstW; x++ {
				sx := sb.Min.X + (x*sw)/dstW
				dst.Set(x, y, src.At(sx, sy))
			}
		}
		return dst
	}
}
