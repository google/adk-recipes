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

package vision

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"math/bits"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
)

func makeTestJPEG(t *testing.T, w, h int, quality int, pixelFn func(x, y int) color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		row := img.Pix[y*img.Stride : y*img.Stride+w*4]
		for x := 0; x < w; x++ {
			c := pixelFn(x, y)
			off := x * 4
			row[off] = c.R
			row[off+1] = c.G
			row[off+2] = c.B
			row[off+3] = c.A
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: quality}); err != nil {
		t.Fatalf("jpeg.Encode: %v", err)
	}
	return buf.Bytes()
}

func TestExtractTargetCrop(t *testing.T) {
	t.Parallel()
	frame := makeTestJPEG(t, 640, 360, 85, func(x, y int) color.RGBA {
		return color.RGBA{R: uint8(x * 255 / 640), G: uint8(y * 255 / 360), B: 128, A: 255}
	})

	for _, pt := range [][2]int{{500, 500}, {0, 0}, {1000, 1000}, {-50, 1500}} {
		crop, err := ExtractTargetCrop(frame, pt[0], pt[1], 128, 60)
		if err != nil {
			t.Fatalf("ExtractTargetCrop(%v): %v", pt, err)
		}
		if !protocol.IsValidJPEG(crop) {
			t.Fatalf("ExtractTargetCrop(%v) returned invalid JPEG", pt)
		}
		decoded, err := jpeg.Decode(bytes.NewReader(crop))
		if err != nil {
			t.Fatalf("decode crop: %v", err)
		}
		b := decoded.Bounds()
		if b.Dx() != 128 || b.Dy() != 128 {
			t.Fatalf("crop(%v) size=%dx%d, want 128x128", pt, b.Dx(), b.Dy())
		}
	}

	if _, err := ExtractTargetCrop(nil, 500, 500, 128, 60); err == nil {
		t.Fatal("expected error for empty JPEG")
	}
}

func TestDownscaleJPEG(t *testing.T) {
	t.Parallel()
	frame := makeTestJPEG(t, 1280, 720, 80, func(x, y int) color.RGBA {
		return color.RGBA{R: uint8(x % 256), G: uint8(y % 256), B: 64, A: 255}
	})

	small, err := DownscaleJPEG(frame, 480, 480, 60)
	if err != nil {
		t.Fatalf("DownscaleJPEG: %v", err)
	}
	decoded, err := jpeg.Decode(bytes.NewReader(small))
	if err != nil {
		t.Fatalf("decode downscaled: %v", err)
	}
	b := decoded.Bounds()
	if b.Dx() != 480 || b.Dy() != 270 {
		t.Fatalf("downscaled size=%dx%d, want 480x270", b.Dx(), b.Dy())
	}

	// Already smaller than max bounds keeps dimensions.
	same, err := DownscaleJPEG(small, 1280, 720, 75)
	if err != nil {
		t.Fatalf("DownscaleJPEG no-op: %v", err)
	}
	decSame, _ := jpeg.Decode(bytes.NewReader(same))
	if decSame.Bounds().Dx() != 480 || decSame.Bounds().Dy() != 270 {
		t.Fatalf("unexpected size on no-op downscale: %dx%d", decSame.Bounds().Dx(), decSame.Bounds().Dy())
	}
}

func TestCropDHashAndHammingDistance(t *testing.T) {
	t.Parallel()
	// Green button vs red button at center (500, 500).
	greenFrame := makeTestJPEG(t, 400, 400, 90, func(x, y int) color.RGBA {
		if x >= 150 && x <= 250 && y >= 150 && y <= 250 {
			return color.RGBA{R: 30, G: 210, B: 60, A: 255}
		}
		return color.RGBA{R: 20, G: 25, B: 35, A: 255}
	})
	greenLowQ := makeTestJPEG(t, 400, 400, 45, func(x, y int) color.RGBA {
		if x >= 150 && x <= 250 && y >= 150 && y <= 250 {
			return color.RGBA{R: 30, G: 210, B: 60, A: 255}
		}
		return color.RGBA{R: 20, G: 25, B: 35, A: 255}
	})
	redFrame := makeTestJPEG(t, 400, 400, 90, func(x, y int) color.RGBA {
		if x >= 150 && x <= 250 && y >= 150 && y <= 250 {
			return color.RGBA{R: 220, G: 40, B: 40, A: 255}
		}
		return color.RGBA{R: 20, G: 25, B: 35, A: 255}
	})

	hGreen, err := CropDHash(greenFrame, 500, 500, 128)
	if err != nil {
		t.Fatalf("CropDHash green: %v", err)
	}
	hGreenLowQ, err := CropDHash(greenLowQ, 500, 500, 128)
	if err != nil {
		t.Fatalf("CropDHash greenLowQ: %v", err)
	}
	hRed, err := CropDHash(redFrame, 500, 500, 128)
	if err != nil {
		t.Fatalf("CropDHash red: %v", err)
	}

	if d := HammingDistance(hGreen, hGreen); d != 0 {
		t.Fatalf("identical hash distance=%d, want 0", d)
	}
	if d := HammingDistance(hGreen, hGreenLowQ); d > 4 {
		t.Fatalf("recompressed same-crop distance=%d, want <= 4 (%s vs %s)", d, hGreen, hGreenLowQ)
	}
	if d := HammingDistance(hGreen, hRed); d < 6 {
		t.Fatalf("green vs red button distance=%d, want >= 6 (%s vs %s)", d, hGreen, hRed)
	}
	if d := HammingDistance("short", hGreen); d != -1 {
		t.Fatalf("invalid hash distance=%d, want -1", d)
	}
}

func TestFrameDiffHashAndPoolConcurrency(t *testing.T) {
	t.Parallel()
	leftToRight := makeTestJPEG(t, 320, 180, 80, func(x, y int) color.RGBA {
		v := uint8(x * 255 / 320)
		return color.RGBA{R: v, G: v, B: v, A: 255}
	})
	rightToLeft := makeTestJPEG(t, 320, 180, 80, func(x, y int) color.RGBA {
		v := uint8((319 - x) * 255 / 320)
		return color.RGBA{R: v, G: v, B: v, A: 255}
	})

	h1, err := FrameDiffHash(leftToRight)
	if err != nil {
		t.Fatalf("FrameDiffHash h1: %v", err)
	}
	h2, err := FrameDiffHash(rightToLeft)
	if err != nil {
		t.Fatalf("FrameDiffHash h2: %v", err)
	}
	if dist := bits.OnesCount64(h1 ^ h2); dist < 32 {
		t.Fatalf("opposite horizontal gradients diff=%d, want >= 32", dist)
	}

	// Verify pooled buffer concurrency under -race.
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := ExtractTargetCrop(leftToRight, 500, 500, 128, 55); err != nil {
				t.Errorf("ExtractTargetCrop: %v", err)
			}
			if _, err := DownscaleJPEG(leftToRight, 160, 160, 55); err != nil {
				t.Errorf("DownscaleJPEG: %v", err)
			}
		}()
	}
	wg.Wait()
}

type genericImageWrapper struct {
	inner image.Image
}

func (g genericImageWrapper) ColorModel() color.Model { return g.inner.ColorModel() }
func (g genericImageWrapper) Bounds() image.Rectangle { return g.inner.Bounds() }
func (g genericImageWrapper) At(x, y int) color.Color { return g.inner.At(x, y) }

func TestDecodedFrameAndConcurrency(t *testing.T) {
	t.Parallel()
	frameBytes := makeTestJPEG(t, 640, 360, 80, func(x, y int) color.RGBA {
		return color.RGBA{R: uint8(x * 255 / 640), G: uint8(y * 255 / 360), B: 96, A: 255}
	})

	df := NewDecodedFrame(frameBytes)

	wantDiff, err := FrameDiffHash(frameBytes)
	if err != nil {
		t.Fatalf("FrameDiffHash: %v", err)
	}
	wantCropHash, err := CropDHash(frameBytes, 500, 500, 128)
	if err != nil {
		t.Fatalf("CropDHash: %v", err)
	}

	// Concurrent Image() + vision operations must share the single decoded image cleanly under -race.
	imgs := make([]image.Image, 16)
	var wg sync.WaitGroup
	for i := range imgs {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			img, imgErr := df.Image()
			if imgErr != nil {
				t.Errorf("df.Image: %v", imgErr)
				return
			}
			imgs[idx] = img

			gotDiff, err := df.FrameDiffHash()
			if err != nil || gotDiff != wantDiff {
				t.Errorf("df.FrameDiffHash()=%x err=%v, want %x", gotDiff, err, wantDiff)
			}
			gotCropHash, err := df.CropDHash(500, 500, 128)
			if err != nil || gotCropHash != wantCropHash {
				t.Errorf("df.CropDHash()=%q err=%v, want %q", gotCropHash, err, wantCropHash)
			}
			crop, err := df.ExtractTargetCrop(500, 500, 128, 55)
			if err != nil || !protocol.IsValidJPEG(crop) {
				t.Errorf("df.ExtractTargetCrop err=%v valid=%v", err, protocol.IsValidJPEG(crop))
			}
			scaled, err := df.Downscale(320, 180, 70)
			if err != nil || !protocol.IsValidJPEG(scaled) {
				t.Errorf("df.Downscale err=%v valid=%v", err, protocol.IsValidJPEG(scaled))
			}
		}(i)
	}
	wg.Wait()

	for i := 1; i < len(imgs); i++ {
		if imgs[i] != imgs[0] {
			t.Fatalf("DecodedFrame decoded more than once: imgs[%d] != imgs[0]", i)
		}
	}

	// Empty and nil receivers return errors.
	var nilDF *DecodedFrame
	if _, err := nilDF.Image(); err == nil {
		t.Fatal("expected error for nil DecodedFrame")
	}
	if _, err := NewDecodedFrame(nil).Image(); err == nil {
		t.Fatal("expected error for empty DecodedFrame")
	}
	if _, err := NewDecodedFrame([]byte("not a jpeg")).Image(); err == nil {
		t.Fatal("expected error for invalid JPEG")
	}
}

func TestFromImageFastPathsAndParity(t *testing.T) {
	t.Parallel()
	// Build a rich test RGBA image and convert to NRGBA, Gray, and YCbCr (multiple subsampling ratios + SubImage).
	const w, h = 320, 200
	rgba := image.NewRGBA(image.Rect(0, 0, w, h))
	nrgba := image.NewNRGBA(image.Rect(0, 0, w, h))
	gray := image.NewGray(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			c := color.RGBA{
				R: uint8((x*255/w + y/2) % 256),
				G: uint8((y*255/h + x/3) % 256),
				B: uint8((x ^ y) & 0xff),
				A: 255,
			}
			rgba.SetRGBA(x, y, c)
			nrgba.SetNRGBA(x, y, color.NRGBA(c))
			yv, _, _ := color.RGBToYCbCr(c.R, c.G, c.B)
			gray.SetGray(x, y, color.Gray{Y: yv})
		}
	}

	var jpegBuf bytes.Buffer
	if err := jpeg.Encode(&jpegBuf, rgba, &jpeg.Options{Quality: 85}); err != nil {
		t.Fatalf("jpeg.Encode: %v", err)
	}
	ycbcrDecoded, err := jpeg.Decode(bytes.NewReader(jpegBuf.Bytes()))
	if err != nil {
		t.Fatalf("jpeg.Decode: %v", err)
	}
	ycbcrSub := ycbcrDecoded.(*image.YCbCr).SubImage(image.Rect(13, 17, 291, 183))

	cases := []struct {
		name string
		img  image.Image
	}{
		{name: "RGBA", img: rgba},
		{name: "NRGBA", img: nrgba},
		{name: "Gray", img: gray},
		{name: "YCbCr420", img: ycbcrDecoded},
		{name: "YCbCrSubImageOddMin", img: ycbcrSub},
		{name: "GenericWrapper", img: genericImageWrapper{inner: rgba}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotDiff, err := FrameDiffHashFromImage(tc.img)
			if err != nil {
				t.Fatalf("FrameDiffHashFromImage: %v", err)
			}
			gotCrop, err := CropDHashFromImage(tc.img, 500, 500, 128)
			if err != nil {
				t.Fatalf("CropDHashFromImage: %v", err)
			}

			// Exact parity with generic image.Image path for RGB/Gray/NRGBA images.
			// (YCbCr.At converts YCbCr->RGB->YCbCr which can differ by +-1 LSB from raw Y/Cb/Cr planes.)
			if _, isYCbCr := tc.img.(*image.YCbCr); !isYCbCr {
				refDiff, err := FrameDiffHashFromImage(genericImageWrapper{inner: tc.img})
				if err != nil {
					t.Fatalf("ref FrameDiffHashFromImage: %v", err)
				}
				if gotDiff != refDiff {
					t.Fatalf("FrameDiffHash mismatch: got %016x, want %016x", gotDiff, refDiff)
				}
				refCrop, err := CropDHashFromImage(genericImageWrapper{inner: tc.img}, 500, 500, 128)
				if err != nil {
					t.Fatalf("ref CropDHashFromImage: %v", err)
				}
				if gotCrop != refCrop {
					t.Fatalf("CropDHash mismatch: got %s, want %s", gotCrop, refCrop)
				}
			}

			cropJPEG, err := ExtractTargetCropFromImage(tc.img, 500, 500, 96, 60)
			if err != nil {
				t.Fatalf("ExtractTargetCropFromImage: %v", err)
			}
			decCrop, err := jpeg.Decode(bytes.NewReader(cropJPEG))
			if err != nil {
				t.Fatalf("decode crop: %v", err)
			}
			if decCrop.Bounds().Dx() != 96 || decCrop.Bounds().Dy() != 96 {
				t.Fatalf("crop size=%dx%d, want 96x96", decCrop.Bounds().Dx(), decCrop.Bounds().Dy())
			}

			scaledJPEG, err := DownscaleImage(tc.img, 160, 100, 75)
			if err != nil {
				t.Fatalf("DownscaleImage: %v", err)
			}
			decScaled, err := jpeg.Decode(bytes.NewReader(scaledJPEG))
			if err != nil {
				t.Fatalf("decode scaled: %v", err)
			}
			if decScaled.Bounds().Dx() > 160 || decScaled.Bounds().Dy() > 100 || decScaled.Bounds().Empty() {
				t.Fatalf("unexpected scaled size: %v", decScaled.Bounds())
			}
		})
	}

	// Nil / empty image error checks.
	if _, err := FrameDiffHashFromImage(nil); err == nil {
		t.Fatal("expected error for nil image in FrameDiffHashFromImage")
	}
	if _, err := CropDHashFromImage(nil, 500, 500, 128); err == nil {
		t.Fatal("expected error for nil image in CropDHashFromImage")
	}
	if _, err := ExtractTargetCropFromImage(nil, 500, 500, 128, 55); err == nil {
		t.Fatal("expected error for nil image in ExtractTargetCropFromImage")
	}
	if _, err := DownscaleImage(nil, 160, 100, 75); err == nil {
		t.Fatal("expected error for nil image in DownscaleImage")
	}
}

func TestDownscaleYCbCrAllSubsampleRatios(t *testing.T) {
	t.Parallel()
	ratios := []image.YCbCrSubsampleRatio{
		image.YCbCrSubsampleRatio444,
		image.YCbCrSubsampleRatio422,
		image.YCbCrSubsampleRatio420,
		image.YCbCrSubsampleRatio440,
		image.YCbCrSubsampleRatio411,
		image.YCbCrSubsampleRatio410,
	}
	for _, ratio := range ratios {
		src := image.NewYCbCr(image.Rect(0, 0, 256, 144), ratio)
		for i := range src.Y {
			src.Y[i] = uint8(i % 251)
		}
		for i := range src.Cb {
			src.Cb[i] = 90
			src.Cr[i] = 170
		}
		out, err := DownscaleImage(src, 128, 72, 80)
		if err != nil {
			t.Fatalf("ratio %v: DownscaleImage: %v", ratio, err)
		}
		dec, err := jpeg.Decode(bytes.NewReader(out))
		if err != nil {
			t.Fatalf("ratio %v: decode: %v", ratio, err)
		}
		if dec.Bounds().Dx() != 128 || dec.Bounds().Dy() != 72 {
			t.Fatalf("ratio %v: got %dx%d, want 128x72", ratio, dec.Bounds().Dx(), dec.Bounds().Dy())
		}
		// Verify chroma survived accurately at center pixel.
		ycbcr := dec.(*image.YCbCr)
		ci := ycbcr.COffset(64, 36)
		if d := int(ycbcr.Cb[ci]) - 90; d < -8 || d > 8 {
			t.Fatalf("ratio %v: Cb=%d, want ~90", ratio, ycbcr.Cb[ci])
		}
		if d := int(ycbcr.Cr[ci]) - 170; d < -8 || d > 8 {
			t.Fatalf("ratio %v: Cr=%d, want ~170", ratio, ycbcr.Cr[ci])
		}
	}
}

func TestDownscaleImageRejectsInvalidStridesWithoutPanic(t *testing.T) {
	t.Parallel()
	// Malformed *image.YCbCr with YStride < w.
	badYCbCr := &image.YCbCr{
		Y:              make([]byte, 100),
		Cb:             make([]byte, 100),
		Cr:             make([]byte, 100),
		SubsampleRatio: image.YCbCrSubsampleRatio420,
		YStride:        4,
		CStride:        2,
		Rect:           image.Rect(0, 0, 20, 20),
	}
	if _, _, ok := yCbCrPlaneDims(badYCbCr); ok {
		t.Fatal("expected yCbCrPlaneDims to reject YStride < w")
	}
	if _, err := DownscaleImage(badYCbCr, 10, 10, 70); err == nil {
		t.Fatal("expected error for malformed YCbCr stride")
	}

	// Malformed *image.Gray with Stride < srcW.
	badGray := &image.Gray{
		Pix:    make([]byte, 400),
		Stride: 4,
		Rect:   image.Rect(0, 0, 20, 20),
	}
	if _, err := DownscaleImage(badGray, 10, 10, 70); err == nil {
		t.Fatal("expected error for malformed Gray stride")
	}

	// Malformed *image.RGBA with Stride < srcW*4 and short Pix.
	badRGBA := &image.RGBA{
		Pix:    make([]byte, 16),
		Stride: 8,
		Rect:   image.Rect(0, 0, 20, 20),
	}
	if _, err := DownscaleImage(badRGBA, 10, 10, 70); err == nil {
		t.Fatal("expected error for malformed RGBA stride/pix")
	}

	// Malformed *image.NRGBA with Stride < srcW*4.
	badNRGBA := &image.NRGBA{
		Pix:    make([]byte, 1600),
		Stride: 8,
		Rect:   image.Rect(0, 0, 20, 20),
	}
	if _, err := DownscaleImage(badNRGBA, 10, 10, 70); err == nil {
		t.Fatal("expected error for malformed NRGBA stride")
	}
}

func makeBenchJPEG(tb testing.TB) []byte {
	tb.Helper()
	const w, h = 1280, 720
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			// Synthesize a realistic ~30KB browser-like UI frame with panels, text-like stripes, and buttons.
			r := uint8((x * 200 / w) + ((y / 16) % 32))
			g := uint8((y * 180 / h) + ((x / 24) % 40))
			b := uint8(120 + ((x ^ y) & 0x3f))
			if x >= 560 && x <= 720 && y >= 320 && y <= 400 {
				r, g, b = 34, 197, 94
			} else if y < 64 {
				r, g, b = 30, 41, 59
			} else if (y%18 < 6) && (x%10 < 5) && x > 100 && x < 1180 {
				r, g, b = 220, 226, 234
			}
			img.SetRGBA(x, y, color.RGBA{R: r, G: g, B: b, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 75}); err != nil {
		tb.Fatalf("jpeg.Encode: %v", err)
	}
	return buf.Bytes()
}

func BenchmarkFrameDiffHash(b *testing.B) {
	frame := makeBenchJPEG(b)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := FrameDiffHash(frame); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkFrameDiffHashFromImage(b *testing.B) {
	frame := makeBenchJPEG(b)
	img, err := jpeg.Decode(bytes.NewReader(frame))
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := FrameDiffHashFromImage(img); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkCropDHash(b *testing.B) {
	frame := makeBenchJPEG(b)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := CropDHash(frame, 500, 500, 128); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkCropDHashFromImage(b *testing.B) {
	frame := makeBenchJPEG(b)
	img, err := jpeg.Decode(bytes.NewReader(frame))
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := CropDHashFromImage(img, 500, 500, 128); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkExtractTargetCrop(b *testing.B) {
	frame := makeBenchJPEG(b)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := ExtractTargetCrop(frame, 500, 500, 128, 55); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkExtractTargetCropFromImage(b *testing.B) {
	frame := makeBenchJPEG(b)
	img, err := jpeg.Decode(bytes.NewReader(frame))
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := ExtractTargetCropFromImage(img, 500, 500, 128, 55); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDownscaleJPEG(b *testing.B) {
	frame := makeBenchJPEG(b)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := DownscaleJPEG(frame, 768, 432, 75); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDownscaleImage(b *testing.B) {
	frame := makeBenchJPEG(b)
	img, err := jpeg.Decode(bytes.NewReader(frame))
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := DownscaleImage(img, 768, 432, 75); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDecodedFramePipeline(b *testing.B) {
	frame := makeBenchJPEG(b)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		df := NewDecodedFrame(frame)
		if _, err := df.FrameDiffHash(); err != nil {
			b.Fatal(err)
		}
		if _, err := df.CropDHash(500, 500, 128); err != nil {
			b.Fatal(err)
		}
		if _, err := df.ExtractTargetCrop(500, 500, 128, 55); err != nil {
			b.Fatal(err)
		}
	}
}

type goldenRectSpec struct {
	X    int      `json:"x"`
	Y    int      `json:"y"`
	W    int      `json:"w"`
	H    int      `json:"h"`
	RGBA [4]uint8 `json:"rgba"`
}

type goldenDHashVector struct {
	Name              string           `json:"name"`
	Description       string           `json:"description"`
	Width             int              `json:"width"`
	Height            int              `json:"height"`
	NormX             int              `json:"norm_x"`
	NormY             int              `json:"norm_y"`
	CropSize          int              `json:"crop_size"`
	Background        [4]uint8         `json:"background"`
	Rects             []goldenRectSpec `json:"rects"`
	JPEGB64           string           `json:"jpeg_b64"`
	ExpectedRGBADHash string           `json:"expected_rgba_dhash"`
	ExpectedJPEGDHash string           `json:"expected_jpeg_dhash"`
}

type goldenHammingPair struct {
	A           string `json:"a"`
	B           string `json:"b"`
	MinDistance int    `json:"min_distance"`
}

type goldenDHashFile struct {
	SchemaVersion int                 `json:"schema_version"`
	Algorithm     string              `json:"algorithm"`
	Notes         string              `json:"notes"`
	Vectors       []goldenDHashVector `json:"vectors"`
	HammingPairs  []goldenHammingPair `json:"hamming_pairs"`
}

func renderGoldenRGBA(v goldenDHashVector) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, v.Width, v.Height))
	paintSolidRect(
		img,
		0,
		0,
		v.Width,
		v.Height,
		color.RGBA{R: v.Background[0], G: v.Background[1], B: v.Background[2], A: v.Background[3]},
	)
	for _, rc := range v.Rects {
		paintSolidRect(
			img,
			rc.X,
			rc.Y,
			rc.W,
			rc.H,
			color.RGBA{R: rc.RGBA[0], G: rc.RGBA[1], B: rc.RGBA[2], A: rc.RGBA[3]},
		)
	}
	return img
}

func TestCropDHashGoldenVectors(t *testing.T) {
	t.Parallel()
	goldenPath := filepath.Join("..", "..", "testdata", "dhash_vectors.json")
	raw, err := os.ReadFile(goldenPath)
	if err != nil {
		t.Fatalf("read %s: %v", goldenPath, err)
	}
	var gf goldenDHashFile
	if err := json.Unmarshal(raw, &gf); err != nil {
		t.Fatalf("unmarshal %s: %v", goldenPath, err)
	}
	if gf.SchemaVersion != 1 || gf.Algorithm != "computer_use_crop_dhash_v1" {
		t.Fatalf("unexpected golden metadata: schema=%d algorithm=%q", gf.SchemaVersion, gf.Algorithm)
	}
	if len(gf.Vectors) < 3 {
		t.Fatalf("expected at least 3 golden vectors, got %d", len(gf.Vectors))
	}

	gotRGBA := make(map[string]string, len(gf.Vectors))
	for _, v := range gf.Vectors {
		v := v
		t.Run(v.Name, func(t *testing.T) {
			rgba := renderGoldenRGBA(v)
			rgbaHash, err := CropDHashFromImage(rgba, v.NormX, v.NormY, v.CropSize)
			if err != nil {
				t.Fatalf("CropDHashFromImage(%s): %v", v.Name, err)
			}
			if rgbaHash != v.ExpectedRGBADHash {
				t.Fatalf("%s RGBA dHash = %q, want golden %q", v.Name, rgbaHash, v.ExpectedRGBADHash)
			}

			jpegBytes, err := base64.StdEncoding.DecodeString(v.JPEGB64)
			if err != nil {
				t.Fatalf("decode jpeg_b64 for %s: %v", v.Name, err)
			}
			jpegHash, err := CropDHash(jpegBytes, v.NormX, v.NormY, v.CropSize)
			if err != nil {
				t.Fatalf("CropDHash(%s): %v", v.Name, err)
			}
			if jpegHash != v.ExpectedJPEGDHash {
				t.Fatalf("%s JPEG dHash = %q, want golden %q", v.Name, jpegHash, v.ExpectedJPEGDHash)
			}
			if dist := HammingDistance(rgbaHash, jpegHash); dist < 0 || dist > 4 {
				t.Fatalf("%s RGBA vs JPEG dHash distance = %d, want 0..4 (%s vs %s)", v.Name, dist, rgbaHash, jpegHash)
			}
		})
		gotRGBA[v.Name] = v.ExpectedRGBADHash
	}

	for _, pair := range gf.HammingPairs {
		ha, okA := gotRGBA[pair.A]
		hb, okB := gotRGBA[pair.B]
		if !okA || !okB {
			t.Fatalf("hamming pair references unknown vector: %+v", pair)
		}
		if dist := HammingDistance(ha, hb); dist < pair.MinDistance {
			t.Fatalf("HammingDistance(%s, %s) = %d, want >= %d (%s vs %s)",
				pair.A, pair.B, dist, pair.MinDistance, ha, hb)
		}
	}
}

func TestDecodedFrameDownscaleCacheAndCachedBounds(t *testing.T) {
	t.Parallel()
	frameBytes := makeTestJPEG(t, 1280, 720, 80, func(x, y int) color.RGBA {
		return color.RGBA{R: uint8(x % 256), G: uint8(y % 256), B: 100, A: 255}
	})
	df := NewDecodedFrame(frameBytes)

	// CachedBounds must not trigger decode before Image() is called.
	if w, h, ok := df.CachedBounds(); ok || w != 0 || h != 0 {
		t.Fatalf("expected CachedBounds=(0,0,false) before decode, got (%d,%d,%v)", w, h, ok)
	}

	// Concurrent Downscale calls for the same (maxW, maxH, quality) must share one encode.
	results := make([][]byte, 8)
	var wg sync.WaitGroup
	for i := range results {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			b, err := df.Downscale(768, 480, 60)
			if err != nil {
				t.Errorf("df.Downscale: %v", err)
				return
			}
			results[idx] = b
		}(i)
	}
	wg.Wait()

	if len(results[0]) == 0 {
		t.Fatal("expected non-empty downscaled JPEG")
	}
	for i := 1; i < len(results); i++ {
		if &results[i][0] != &results[0][0] {
			t.Fatalf("expected cached backing slice on concurrent Downscale call %d", i)
		}
	}

	// CachedBounds now returns decoded dimensions with zero extra decode.
	if w, h, ok := df.CachedBounds(); !ok || w != 1280 || h != 720 {
		t.Fatalf("expected CachedBounds=(1280,720,true), got (%d,%d,%v)", w, h, ok)
	}

	// Distinct quality/size produces a separate cached entry.
	other, err := df.Downscale(640, 360, 75)
	if err != nil || len(other) == 0 {
		t.Fatalf("df.Downscale(640,360,75): err=%v len=%d", err, len(other))
	}
	if &other[0] == &results[0][0] {
		t.Fatal("expected distinct cache entry for different (maxW, maxH, quality)")
	}
}

func BenchmarkDecodedFrameDownscaleCached(b *testing.B) {
	img := image.NewRGBA(image.Rect(0, 0, 1280, 720))
	for y := 0; y < 720; y++ {
		for x := 0; x < 1280; x++ {
			img.SetRGBA(x, y, color.RGBA{R: uint8(x % 256), G: uint8(y % 256), B: 80, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 80}); err != nil {
		b.Fatal(err)
	}
	df := NewDecodedFrame(buf.Bytes())
	if _, err := df.Downscale(768, 480, 60); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := df.Downscale(768, 480, 60); err != nil {
			b.Fatal(err)
		}
	}
}

func makeFakeJPEGHeader(t *testing.T, w, h uint16) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 1, 1)), &jpeg.Options{Quality: 50}); err != nil {
		t.Fatalf("jpeg.Encode: %v", err)
	}
	raw := append([]byte(nil), buf.Bytes()...)
	// Locate SOF0 (0xFF 0xC0) and overwrite height (bytes +5,+6) and width (bytes +7,+8).
	for i := 2; i+9 < len(raw); i++ {
		if raw[i] == 0xFF && raw[i+1] == 0xC0 {
			raw[i+5] = byte(h >> 8)
			raw[i+6] = byte(h)
			raw[i+7] = byte(w >> 8)
			raw[i+8] = byte(w)
			return raw
		}
	}
	t.Fatal("SOF0 marker not found in encoded JPEG")
	return nil
}

func TestHardeningJPEGDecompressionBombRejectedAcrossAllEntrypoints(t *testing.T) {
	t.Parallel()
	bombs := map[string][]byte{
		"width_over_16384":  makeFakeJPEGHeader(t, 20000, 100),
		"height_over_16384": makeFakeJPEGHeader(t, 100, 20000),
		"pixels_over_64m":   makeFakeJPEGHeader(t, 10000, 10000),
	}
	for name, data := range bombs {
		t.Run(name, func(t *testing.T) {
			if _, err := NewDecodedFrame(
				data,
			).Image(); err == nil ||
				!strings.Contains(err.Error(), "exceed safety limits") {
				t.Fatalf("DecodedFrame.Image: expected safety limits error, got %v", err)
			}
			if _, err := ExtractTargetCrop(
				data,
				500,
				500,
				128,
				55,
			); err == nil ||
				!strings.Contains(err.Error(), "exceed safety limits") {
				t.Fatalf("ExtractTargetCrop: expected safety limits error, got %v", err)
			}
			if _, err := DownscaleJPEG(
				data,
				640,
				360,
				70,
			); err == nil ||
				!strings.Contains(err.Error(), "exceed safety limits") {
				t.Fatalf("DownscaleJPEG: expected safety limits error, got %v", err)
			}
			if _, err := CropDHash(
				data,
				500,
				500,
				128,
			); err == nil ||
				!strings.Contains(err.Error(), "exceed safety limits") {
				t.Fatalf("CropDHash: expected safety limits error, got %v", err)
			}
			if _, err := FrameDiffHash(data); err == nil || !strings.Contains(err.Error(), "exceed safety limits") {
				t.Fatalf("FrameDiffHash: expected safety limits error, got %v", err)
			}
		})
	}
}

func makeSyntheticPageRGBA(w, h int) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	paintSolidRect(img, 0, 0, w, h, color.RGBA{R: 248, G: 249, B: 250, A: 255})
	return img
}

func cloneRGBA(src *image.RGBA) *image.RGBA {
	dst := image.NewRGBA(src.Rect)
	copy(dst.Pix, src.Pix)
	return dst
}

func paintSolidRect(img *image.RGBA, x0, y0, rw, rh int, c color.RGBA) {
	b := img.Bounds()
	minX := max(b.Min.X, x0)
	maxX := min(b.Max.X, x0+rw)
	minY := max(b.Min.Y, y0)
	maxY := min(b.Max.Y, y0+rh)
	if minX >= maxX || minY >= maxY {
		return
	}
	firstOff := img.PixOffset(minX, minY)
	rowBytes := (maxX - minX) * 4
	firstRow := img.Pix[firstOff : firstOff+rowBytes]
	for i := 0; i < rowBytes; i += 4 {
		firstRow[i] = c.R
		firstRow[i+1] = c.G
		firstRow[i+2] = c.B
		firstRow[i+3] = c.A
	}
	for y := minY + 1; y < maxY; y++ {
		off := img.PixOffset(minX, y)
		copy(img.Pix[off:off+rowBytes], firstRow)
	}
}

func encodeRGBAJPEG(t *testing.T, img *image.RGBA, quality int) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: quality}); err != nil {
		t.Fatalf("jpeg.Encode: %v", err)
	}
	return buf.Bytes()
}

func TestBlockLumaSignatureDetectsInlineErrorAndToastIgnoresCaret(t *testing.T) {
	// Keep top-level sequential so testing.AllocsPerRun below runs with no concurrent test goroutines.
	const w, h = 1512, 982
	baseRGBA := makeSyntheticPageRGBA(w, h)
	baseJPEG := encodeRGBAJPEG(t, baseRGBA, 80)
	baseDF := NewDecodedFrame(baseJPEG)
	baseSig, err := baseDF.BlockLumaSignature()
	if err != nil {
		t.Fatalf("base BlockLumaSignature: %v", err)
	}
	baseSigFromJPEG, err := BlockLumaSignatureFromJPEG(baseJPEG)
	if err != nil || baseSigFromJPEG != baseSig {
		t.Fatalf("BlockLumaSignatureFromJPEG mismatch: err=%v", err)
	}

	// Run JPEG encode/decode variants in parallel inside a scoped group that completes before AllocsPerRun.
	t.Run("variants", func(t *testing.T) {
		// 1. 1-pixel and 2-pixel blinking carets must be ignored (adjacentChanged == false).
		for _, caretW := range []int{1, 2} {
			t.Run("caret", func(t *testing.T) {
				t.Parallel()
				caretImg := cloneRGBA(baseRGBA)
				paintSolidRect(caretImg, 412, 310, caretW, 20, color.RGBA{R: 15, G: 15, B: 15, A: 255})
				caretSig, err := BlockLumaSignatureFromJPEG(encodeRGBAJPEG(t, caretImg, 80))
				if err != nil {
					t.Fatalf("caret BlockLumaSignatureFromJPEG: %v", err)
				}
				if cells, adj := BlockLumaChanged(baseSig, caretSig); adj {
					t.Fatalf("expected %dx20 caret blink ignored, got cells=%d adjacent=%v", caretW, cells, adj)
				}
			})
		}

		// 2. 260x40 inline error detected across multiple placements (including row-boundary splits).
		errorPlacements := [][2]int{
			{100, 120},
			{200, 225}, // straddles a 32x20 row boundary (982/20 ≈ 49.1 -> 245.5)
			{610, 470},
			{980, 740},
			{1190, 880},
		}
		for _, pt := range errorPlacements {
			t.Run("inline_error", func(t *testing.T) {
				t.Parallel()
				errImg := cloneRGBA(baseRGBA)
				paintSolidRect(errImg, pt[0], pt[1], 260, 40, color.RGBA{R: 205, G: 45, B: 45, A: 255})
				errSig, err := BlockLumaSignatureFromJPEG(encodeRGBAJPEG(t, errImg, 80))
				if err != nil {
					t.Fatalf("inline error BlockLumaSignatureFromJPEG: %v", err)
				}
				cells, adj := BlockLumaChanged(baseSig, errSig)
				if !adj || cells < 3 {
					t.Fatalf("inline error 260x40 at %v missed: cells=%d adjacent=%v", pt, cells, adj)
				}
			})
		}

		// 3. 320x72 toast detected across corner/edge placements.
		toastPlacements := [][2]int{
			{20, 20},
			{1160, 28},
			{1160, 880},
			{596, 860},
		}
		for _, pt := range toastPlacements {
			t.Run("toast", func(t *testing.T) {
				t.Parallel()
				toastImg := cloneRGBA(baseRGBA)
				paintSolidRect(toastImg, pt[0], pt[1], 320, 72, color.RGBA{R: 35, G: 42, B: 56, A: 255})
				toastSig, err := BlockLumaSignatureFromJPEG(encodeRGBAJPEG(t, toastImg, 80))
				if err != nil {
					t.Fatalf("toast BlockLumaSignatureFromJPEG: %v", err)
				}
				cells, adj := BlockLumaChanged(baseSig, toastSig)
				if !adj || cells < 3 {
					t.Fatalf("toast 320x72 at %v missed: cells=%d adjacent=%v", pt, cells, adj)
				}
			})
		}
	})

	// 4. Adjacency rule: 3 isolated non-adjacent cells or 2 adjacent cells return adjacentChanged=false.
	var isolatedA, isolatedB BlockLumaSignature
	isolatedB[0] = 30
	isolatedB[2] = 30
	isolatedB[4] = 30
	if cells, adj := BlockLumaChanged(isolatedA, isolatedB); cells != 3 || adj {
		t.Fatalf("3 non-adjacent cells: got cells=%d adj=%v, want 3, false", cells, adj)
	}
	var twoAdjA, twoAdjB BlockLumaSignature
	twoAdjB[0] = 30
	twoAdjB[1] = 30
	if cells, adj := BlockLumaChanged(twoAdjA, twoAdjB); cells != 2 || adj {
		t.Fatalf("2 adjacent cells: got cells=%d adj=%v, want 2, false", cells, adj)
	}
	twoAdjB[BlockLumaCols] = 30 // 3rd cell, adjacent to [0]
	if cells, adj := BlockLumaChanged(twoAdjA, twoAdjB); cells != 3 || !adj {
		t.Fatalf("3 cells with 4-neighbor pair: got cells=%d adj=%v, want 3, true", cells, adj)
	}

	// 5. Zero heap allocations on already-decoded YCbCr and RGBA images.
	decodedYCbCr, err := baseDF.Image()
	if err != nil {
		t.Fatalf("baseDF.Image: %v", err)
	}
	var sink BlockLumaSignature
	if allocs := testing.AllocsPerRun(20, func() {
		sink = BlockLumaSignatureFromImage(decodedYCbCr)
	}); allocs != 0 {
		t.Fatalf("BlockLumaSignatureFromImage(YCbCr) allocs=%.1f, want 0", allocs)
	}
	if allocs := testing.AllocsPerRun(20, func() {
		sink = BlockLumaSignatureFromImage(baseRGBA)
	}); allocs != 0 {
		t.Fatalf("BlockLumaSignatureFromImage(RGBA) allocs=%.1f, want 0", allocs)
	}
	_ = sink

	// 6. Empty/nil safety.
	if _, err := BlockLumaSignatureFromJPEG(nil); err == nil {
		t.Fatal("expected error for empty JPEG")
	}
	if sig := BlockLumaSignatureFromImage(nil); sig != (BlockLumaSignature{}) {
		t.Fatal("expected zero signature for nil image")
	}
}

func TestNewDecodedFrameWithHashSkipsEagerDecodeAndValidatesBounds(t *testing.T) {
	t.Parallel()

	img := makeSyntheticPageRGBA(160, 120)
	paintSolidRect(img, 10, 10, 60, 80, color.RGBA{R: 25, G: 80, B: 200, A: 255})
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85}); err != nil {
		t.Fatalf("jpeg.Encode: %v", err)
	}
	validJPEG := buf.Bytes()
	wantHash, err := FrameDiffHash(validJPEG)
	if err != nil {
		t.Fatalf("FrameDiffHash: %v", err)
	}

	df, err := NewDecodedFrameWithHash(validJPEG, wantHash)
	if err != nil {
		t.Fatalf("NewDecodedFrameWithHash: %v", err)
	}
	// CachedBounds must be false before Image() is called, proving zero jpeg.Decode occurred.
	if _, _, ok := df.CachedBounds(); ok {
		t.Fatal("expected CachedBounds()==false before lazy pixel decode")
	}
	gotHash, err := df.FrameDiffHash()
	if err != nil || gotHash != wantHash {
		t.Fatalf("FrameDiffHash() = (%016x, %v), want (%016x, nil)", gotHash, err, wantHash)
	}
	if _, _, ok := df.CachedBounds(); ok {
		t.Fatal("FrameDiffHash() with precomputed hash must NOT trigger jpeg.Decode")
	}

	// Pixel consumers still lazily decode once and cache bounds.
	decImg, err := df.Image()
	if err != nil || decImg == nil {
		t.Fatalf("lazy Image() failed: %v", err)
	}
	w, h, ok := df.CachedBounds()
	if !ok || w != 160 || h != 120 {
		t.Fatalf("CachedBounds() after Image() = (%d,%d,%v), want (160,120,true)", w, h, ok)
	}

	// Empty, truncated, invalid, and oversized (decompression bomb) JPEGs must still be rejected.
	if _, err := NewDecodedFrameWithHash(nil, wantHash); err == nil {
		t.Fatal("expected error for empty JPEG")
	}
	if _, err := NewDecodedFrameWithHash(validJPEG[:len(validJPEG)/2], wantHash); err == nil || !strings.Contains(err.Error(), "EOI") {
		t.Fatalf("expected truncated JPEG EOI error, got %v", err)
	}
	if _, err := NewDecodedFrameWithHash([]byte{0xff, 0xd8, 0xff, 0x00, 0x01, 0xff, 0xd9}, wantHash); err == nil {
		t.Fatal("expected error for corrupt JPEG header")
	}
	bomb := makeFakeJPEGHeader(t, 20000, 100)
	if _, err := NewDecodedFrameWithHash(bomb, wantHash); err == nil || !strings.Contains(err.Error(), "exceed safety limits") {
		t.Fatalf("expected safety limits error for oversized JPEG, got %v", err)
	}
}

func TestExtractNormBoxCrop(t *testing.T) {
	t.Parallel()
	img := image.NewRGBA(image.Rect(0, 0, 1000, 500))
	for y := 0; y < 500; y++ {
		for x := 0; x < 1000; x++ {
			if x >= 200 && x < 400 && y >= 100 && y < 300 {
				img.SetRGBA(x, y, color.RGBA{R: 220, G: 30, B: 30, A: 255})
			} else {
				img.SetRGBA(x, y, color.RGBA{R: 20, G: 30, B: 220, A: 255})
			}
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatalf("encode test JPEG: %v", err)
	}
	df := NewDecodedFrame(buf.Bytes())

	cropBytes, err := df.ExtractNormBoxCrop(200, 200, 400, 600, 85)
	if err != nil {
		t.Fatalf("ExtractNormBoxCrop: %v", err)
	}
	dec, err := jpeg.Decode(bytes.NewReader(cropBytes))
	if err != nil {
		t.Fatalf("decode crop: %v", err)
	}
	b := dec.Bounds()
	if b.Dx() != 200 || b.Dy() != 200 {
		t.Fatalf("crop size = %dx%d, want 200x200", b.Dx(), b.Dy())
	}
	r, _, bl, _ := dec.At(b.Min.X+100, b.Min.Y+100).RGBA()
	if r <= bl {
		t.Fatalf("expected red ROI interior, got R=%d B=%d", r>>8, bl>>8)
	}

	// Inverted and out-of-range coords clamp cleanly without error.
	if _, err := df.ExtractNormBoxCrop(500, 500, 499, 499, 80); err != nil {
		t.Fatalf("tiny inverted crop failed: %v", err)
	}
}
