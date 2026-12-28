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

package hostcore

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	_ "image/png" // Support PNG screenshots from grim and xdg-desktop-portal.
	"math"

	"github.com/google/adk-recipes/contrib/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/vision"
)

// DefaultDHashMaxDist is the maximum 64-bit Hamming distance tolerated by
// commit-time 128px crop dHash verification before aborting an action.
const DefaultDHashMaxDist = 8

var (
	frameQualityLadder = []int{75, 60, 45, 35, 25}
	frameFallbackQuals = []int{18, 12, 8}
	onNormalizeResize  func()
	onNormalizeJPEGEnc func(quality int)
)

const (
	bilinearShift = 11
	bilinearOne   = 1 << bilinearShift
	bilinearHalf  = 1 << (2*bilinearShift - 1)
)

type xBilinearSample struct {
	x0, x1 int
	wx     int32
}

// NormalizeFrame normalizes a raw JPEG or PNG screenshot to fit within
// maxWidth pixels wide and maxBytes bytes (always capped at
// protocol.MaxJPEGFrameBytes), preserving the original full-res dimensions
// (nativeW, nativeH) before downscaling and returning a once-decoded
// *vision.DecodedFrame for the output JPEG.
func NormalizeFrame(rawJPEG []byte, maxWidth, maxBytes int) (
	jpegBytes []byte,
	nativeW, nativeH int,
	outW, outH int,
	decoded *vision.DecodedFrame,
	err error,
) {
	if len(rawJPEG) == 0 {
		return nil, 0, 0, 0, 0, nil, errors.New("empty raw frame")
	}

	targetMaxBytes := effectiveMaxFrameBytes(maxBytes)

	// Fast path: input is already a valid JPEG within width and byte budgets.
	if protocol.IsValidJPEG(rawJPEG) {
		origCfg, decErr := jpeg.DecodeConfig(bytes.NewReader(rawJPEG))
		if decErr != nil {
			return nil, 0, 0, 0, 0, nil, fmt.Errorf("decode jpeg config: %w", decErr)
		}
		nativeW = origCfg.Width
		nativeH = origCfg.Height
		if (maxWidth <= 0 || nativeW <= maxWidth) && len(rawJPEG) <= targetMaxBytes {
			return rawJPEG, nativeW, nativeH, nativeW, nativeH, vision.NewDecodedFrame(rawJPEG), nil
		}
	}

	img, _, decErr := image.Decode(bytes.NewReader(rawJPEG))
	if decErr != nil {
		return nil, 0, 0, 0, 0, nil, fmt.Errorf("decode screenshot: %w", decErr)
	}
	return NormalizeImage(img, maxWidth, targetMaxBytes)
}

// NormalizeImage encodes and downscales an already-decoded image to fit within
// maxWidth and maxBytes (always capped at protocol.MaxJPEGFrameBytes) while
// preserving original native dimensions before downscaling. It resizes once and
// selects subsequent JPEG quality rungs proportionally when the first encode
// exceeds the byte cap.
func NormalizeImage(img image.Image, maxWidth, maxBytes int) (
	jpegBytes []byte,
	nativeW, nativeH int,
	outW, outH int,
	decoded *vision.DecodedFrame,
	err error,
) {
	if img == nil || img.Bounds().Empty() {
		return nil, 0, 0, 0, 0, nil, errors.New("empty capture image")
	}

	bounds := img.Bounds()
	nativeW = bounds.Dx()
	nativeH = bounds.Dy()
	targetMaxBytes := effectiveMaxFrameBytes(maxBytes)

	resized := resizeImageToMaxWidth(img, maxWidth)
	rBounds := resized.Bounds()
	outW, outH = rBounds.Dx(), rBounds.Dy()

	out, encErr := encodeJPEGWithQuality(resized, frameQualityLadder[0])
	if encErr != nil {
		return nil, 0, 0, 0, 0, nil, fmt.Errorf("encode frame: %w", encErr)
	}

	if len(out) > targetMaxBytes {
		startIdx := selectNextQualityIndex(len(out), targetMaxBytes)
		for i := startIdx; i < len(frameQualityLadder); i++ {
			cand, qErr := encodeJPEGWithQuality(resized, frameQualityLadder[i])
			if qErr != nil {
				return nil, 0, 0, 0, 0, nil, fmt.Errorf("encode frame: %w", qErr)
			}
			out = cand
			if len(out) <= targetMaxBytes {
				break
			}
		}
	}

	// Emergency quality fallback for extreme high-entropy frames so we stay
	// strictly within the byte budget without extra resizes.
	if len(out) > targetMaxBytes {
		for _, q := range frameFallbackQuals {
			cand, qErr := encodeJPEGWithQuality(resized, q)
			if qErr != nil {
				return nil, 0, 0, 0, 0, nil, fmt.Errorf("encode frame: %w", qErr)
			}
			out = cand
			if len(out) <= targetMaxBytes {
				break
			}
		}
	}

	// Final hard wire-cap guard: downscale dimensions once if a pathological
	// noise frame still exceeds protocol.MaxJPEGFrameBytes at q=8.
	if len(out) > protocol.MaxJPEGFrameBytes && outW > 64 {
		scale := math.Sqrt(float64(protocol.MaxJPEGFrameBytes)/float64(len(out))) * 0.9
		shrinkW := max(64, int(math.Floor(float64(outW)*scale)))
		if shrinkW < outW {
			shrunk := resizeImageToMaxWidth(resized, shrinkW)
			if cand, qErr := encodeJPEGWithQuality(shrunk, frameFallbackQuals[len(frameFallbackQuals)-1]); qErr == nil {
				out = cand
				sb := shrunk.Bounds()
				outW, outH = sb.Dx(), sb.Dy()
			}
		}
	}

	return out, nativeW, nativeH, outW, outH, vision.NewDecodedFrame(out), nil
}

func effectiveMaxFrameBytes(maxBytes int) int {
	if maxBytes <= 0 || maxBytes > protocol.MaxJPEGFrameBytes {
		return protocol.MaxJPEGFrameBytes
	}
	return maxBytes
}

// selectNextQualityIndex picks the first lower rung in frameQualityLadder whose
// quality is proportionally scaled by maxBytes / firstSize.
func selectNextQualityIndex(firstSize, maxBytes int) int {
	if firstSize <= maxBytes || maxBytes <= 0 || len(frameQualityLadder) <= 1 {
		return 0
	}
	targetQ := int(math.Floor(float64(frameQualityLadder[0]) * float64(maxBytes) / float64(firstSize)))
	idx := 1
	for i := 1; i < len(frameQualityLadder); i++ {
		idx = i
		if frameQualityLadder[i] <= targetQ {
			break
		}
	}
	return idx
}

func encodeJPEGWithQuality(img image.Image, quality int) ([]byte, error) {
	if fn := onNormalizeJPEGEnc; fn != nil {
		fn(quality)
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: quality}); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// resizeImageToMaxWidth downscales img at most once using bilinear sampling so
// quality retries reuse the same resized image buffer.
func resizeImageToMaxWidth(img image.Image, maxWidth int) image.Image {
	b := img.Bounds()
	srcW, srcH := b.Dx(), b.Dy()
	if maxWidth <= 0 || srcW <= maxWidth || srcW <= 0 || srcH <= 0 {
		return img
	}
	if fn := onNormalizeResize; fn != nil {
		fn()
	}

	dstW := maxWidth
	dstH := max(1, int(math.Round(float64(srcH)*float64(maxWidth)/float64(srcW))))
	dst := image.NewRGBA(image.Rect(0, 0, dstW, dstH))

	samples := make([]xBilinearSample, dstW)
	scaleX := float64(srcW) / float64(dstW)
	maxX := srcW - 1
	for dx := 0; dx < dstW; dx++ {
		sx := (float64(dx)+0.5)*scaleX - 0.5
		if sx <= 0 {
			samples[dx] = xBilinearSample{x0: 0, x1: 0, wx: 0}
			continue
		}
		if sx >= float64(maxX) {
			samples[dx] = xBilinearSample{x0: maxX, x1: maxX, wx: 0}
			continue
		}
		x0 := int(sx)
		samples[dx] = xBilinearSample{
			x0: x0,
			x1: x0 + 1,
			wx: int32((sx-float64(x0))*bilinearOne + 0.5),
		}
	}

	scaleY := float64(srcH) / float64(dstH)
	maxY := srcH - 1
	switch src := img.(type) {
	case *image.RGBA:
		resizeRGBXBilinear(dst, src.Pix, src.Stride, srcW, srcH, samples, scaleY, maxY)
	case *image.NRGBA:
		resizeRGBXBilinear(dst, src.Pix, src.Stride, srcW, srcH, samples, scaleY, maxY)
	case *image.YCbCr:
		for dy := 0; dy < dstH; dy++ {
			y0, y1, wy := yBilinearCoords(dy, scaleY, maxY)
			dstRow := dst.Pix[dy*dst.Stride:]
			for dx, s := range samples {
				r00, g00, b00 := yCbCrAtRGB(src, b.Min.X+s.x0, b.Min.Y+y0)
				r10, g10, b10 := yCbCrAtRGB(src, b.Min.X+s.x1, b.Min.Y+y0)
				r01, g01, b01 := yCbCrAtRGB(src, b.Min.X+s.x0, b.Min.Y+y1)
				r11, g11, b11 := yCbCrAtRGB(src, b.Min.X+s.x1, b.Min.Y+y1)
				off := dx * 4
				dstRow[off+0] = lerp2D(r00, r10, r01, r11, s.wx, wy)
				dstRow[off+1] = lerp2D(g00, g10, g01, g11, s.wx, wy)
				dstRow[off+2] = lerp2D(b00, b10, b01, b11, s.wx, wy)
				dstRow[off+3] = 0xFF
			}
		}
	default:
		for dy := 0; dy < dstH; dy++ {
			y0, y1, wy := yBilinearCoords(dy, scaleY, maxY)
			dstRow := dst.Pix[dy*dst.Stride:]
			for dx, s := range samples {
				r00, g00, b00, _ := img.At(b.Min.X+s.x0, b.Min.Y+y0).RGBA()
				r10, g10, b10, _ := img.At(b.Min.X+s.x1, b.Min.Y+y0).RGBA()
				r01, g01, b01, _ := img.At(b.Min.X+s.x0, b.Min.Y+y1).RGBA()
				r11, g11, b11, _ := img.At(b.Min.X+s.x1, b.Min.Y+y1).RGBA()
				off := dx * 4
				dstRow[off+0] = lerp2D(uint8(r00>>8), uint8(r10>>8), uint8(r01>>8), uint8(r11>>8), s.wx, wy)
				dstRow[off+1] = lerp2D(uint8(g00>>8), uint8(g10>>8), uint8(g01>>8), uint8(g11>>8), s.wx, wy)
				dstRow[off+2] = lerp2D(uint8(b00>>8), uint8(b10>>8), uint8(b01>>8), uint8(b11>>8), s.wx, wy)
				dstRow[off+3] = 0xFF
			}
		}
	}
	return dst
}

func yBilinearCoords(dy int, scaleY float64, maxY int) (y0, y1 int, wy int32) {
	sy := (float64(dy)+0.5)*scaleY - 0.5
	if sy <= 0 {
		return 0, 0, 0
	}
	if sy >= float64(maxY) {
		return maxY, maxY, 0
	}
	y0 = int(sy)
	return y0, y0 + 1, int32((sy-float64(y0))*bilinearOne + 0.5)
}

func lerp2D(c00, c10, c01, c11 uint8, wx, wy int32) uint8 {
	top := int32(c00)*bilinearOne + (int32(c10)-int32(c00))*wx
	bot := int32(c01)*bilinearOne + (int32(c11)-int32(c01))*wx
	val := (top*(bilinearOne-wy) + bot*wy + bilinearHalf) >> (2 * bilinearShift)
	return uint8(val)
}

func yCbCrAtRGB(src *image.YCbCr, x, y int) (uint8, uint8, uint8) {
	yi := src.YOffset(x, y)
	ci := src.COffset(x, y)
	return color.YCbCrToRGB(src.Y[yi], src.Cb[ci], src.Cr[ci])
}

func resizeRGBXBilinear(
	dst *image.RGBA,
	srcPix []byte,
	srcStride, srcW, srcH int,
	samples []xBilinearSample,
	scaleY float64,
	maxY int,
) {
	if srcStride < srcW*4 || len(srcPix) < (srcH-1)*srcStride+srcW*4 {
		return
	}
	dstH := dst.Bounds().Dy()
	for dy := 0; dy < dstH; dy++ {
		y0, y1, wy := yBilinearCoords(dy, scaleY, maxY)
		row0 := srcPix[y0*srcStride:]
		row1 := srcPix[y1*srcStride:]
		dstRow := dst.Pix[dy*dst.Stride:]
		for dx, s := range samples {
			o0 := s.x0 * 4
			o1 := s.x1 * 4
			do := dx * 4
			dstRow[do+0] = lerp2D(row0[o0+0], row0[o1+0], row1[o0+0], row1[o1+0], s.wx, wy)
			dstRow[do+1] = lerp2D(row0[o0+1], row0[o1+1], row1[o0+1], row1[o1+1], s.wx, wy)
			dstRow[do+2] = lerp2D(row0[o0+2], row0[o1+2], row1[o0+2], row1[o1+2], s.wx, wy)
			dstRow[do+3] = 0xFF
		}
	}
}

// VerifyCropDHash compares an expected 16-hex-char target crop dHash against
// the freshly captured actual hash and returns an abort error if the Hamming
// distance exceeds DefaultDHashMaxDist.
func VerifyCropDHash(expected, actual string) error {
	if expected == "" {
		return nil
	}
	dist := vision.HammingDistance(expected, actual)
	if dist < 0 || dist > DefaultDHashMaxDist {
		return fmt.Errorf("aborted: target changed before commit (dHash distance %d > %d)", dist, DefaultDHashMaxDist)
	}
	return nil
}
