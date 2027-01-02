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
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"math"
	"testing"
)

func makeSolidRGBA(w, h int, c color.RGBA) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, c)
		}
	}
	return img
}

func makeGradientRGBA(w, h int) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, color.RGBA{
				R: uint8((x * 255) / max(1, w-1)),
				G: uint8((y * 255) / max(1, h-1)),
				B: uint8(((x + y) * 127) / max(1, w+h-2)),
				A: 255,
			})
		}
	}
	return img
}

func encodeTestJPEG(t *testing.T, img image.Image, quality int) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: quality}); err != nil {
		t.Fatalf("jpeg.Encode: %v", err)
	}
	return buf.Bytes()
}

func encodeTestPNG(t *testing.T, img image.Image) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

// customImage wraps an image.Image without implementing SubImage to test generic fallback paths.
type customImage struct {
	inner image.Image
}

func (c customImage) ColorModel() color.Model { return c.inner.ColorModel() }
func (c customImage) Bounds() image.Rectangle { return c.inner.Bounds() }
func (c customImage) At(x, y int) color.Color { return c.inner.At(x, y) }

func fingerprint(t *testing.T, img image.Image, roi ROI) FrameFingerprint {
	t.Helper()
	frame, frameErr := FrameDiffHashFromImage(img)
	region, regionErr := ComputeRegionStats(img, roi)
	pixels, pixelErr := ROIPixelHash(img, roi)
	if err := errors.Join(frameErr, regionErr, pixelErr); err != nil {
		t.Fatal(err)
	}
	return FrameFingerprint{FrameHash: frame, HasFrameHash: true, Region: region, HasRegion: true, ROIPixelHash: pixels, HasROIPixelHash: true}
}

func TestChangeDetectorEmptyROIAndInvalidInputs(t *testing.T) {
	img := makeSolidRGBA(120, 80, color.RGBA{R: 50, G: 60, B: 70, A: 255})

	badROIs := []struct {
		name string
		roi  ROI
	}{
		{name: "explicit empty RectROI", roi: RectROI(image.Rectangle{})},
		{name: "degenerate non-zero rect", roi: ROI{Rect: image.Rect(10, 10, 10, 10)}},
		{name: "out-of-bounds rect", roi: ROI{Rect: image.Rect(500, 500, 600, 600)}},
		{name: "negative SizePx", roi: ROI{NormX: 500, NormY: 500, SizePx: -1}},
	}

	for _, tc := range badROIs {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ComputeRegionStats(img, tc.roi); err == nil {
				t.Fatalf("ComputeRegionStats(%s): expected error, got nil", tc.name)
			}
			if _, err := ROIPixelHash(img, tc.roi); err == nil {
				t.Fatalf("ROIPixelHash(%s): expected error, got nil", tc.name)
			}
		})
	}

	if _, err := ComputeRegionStats(nil, ROI{}); err == nil {
		t.Fatal("ComputeRegionStats(nil): expected error")
	}
	if _, err := ComputeRegionStatsEncoded(nil); err == nil {
		t.Fatal("ComputeRegionStatsEncoded(nil): expected error")
	}
	if _, err := ComputeRegionStatsEncoded([]byte("not-an-image")); err == nil {
		t.Fatal("ComputeRegionStatsEncoded(garbage): expected error")
	}
}

func TestChangeDetectorIdenticalFramesAllPresets(t *testing.T) {
	img := makeGradientRGBA(320, 200)
	roi := CenteredROI(500, 500, 96)
	fpA, fpB := fingerprint(t, img, roi), fingerprint(t, img, roi)

	presets := []struct {
		name   string
		policy ChangePolicy
	}{
		{"PolicySettle", PolicySettle},
		{"PolicyRegionWatch", PolicyRegionWatch},
		{"PolicyActionVerify", PolicyActionVerify},
	}
	for _, p := range presets {
		if Changed(fpA, fpB, p.policy) {
			t.Fatalf("%s reported changed for identical frames", p.name)
		}
	}
}

func TestChangeDetectorSinglePixelChange(t *testing.T) {
	base := makeSolidRGBA(240, 180, color.RGBA{R: 80, G: 90, B: 100, A: 255})
	inside := makeSolidRGBA(240, 180, color.RGBA{R: 80, G: 90, B: 100, A: 255})
	// Flip a single pixel near the center ROI (120, 90).
	inside.SetRGBA(120, 90, color.RGBA{R: 81, G: 90, B: 100, A: 255})

	outside := makeSolidRGBA(240, 180, color.RGBA{R: 80, G: 90, B: 100, A: 255})
	outside.SetRGBA(2, 2, color.RGBA{R: 81, G: 90, B: 100, A: 255})

	roi := CenteredROI(500, 500, 64)
	fpBase, fpInside, fpOutside := fingerprint(t, base, roi), fingerprint(t, inside, roi), fingerprint(t, outside, roi)

	if !Changed(fpBase, fpInside, PolicyActionVerify) {
		t.Fatal("PolicyActionVerify failed to detect single-pixel change inside ROI")
	}
	if Changed(fpBase, fpOutside, PolicyActionVerify) {
		t.Fatal("PolicyActionVerify unexpectedly triggered on single-pixel change outside ROI")
	}
	// When exact ROI pixel hash matches, ByteLen jitter alone must not trigger PolicyActionVerify.
	fpByteJitter := fpBase
	fpByteJitter.ByteLen = 1000
	fpBaseWithLen := fpBase
	fpBaseWithLen.ByteLen = 1234
	if Changed(fpBaseWithLen, fpByteJitter, PolicyActionVerify) {
		t.Fatal("PolicyActionVerify must not fall back to ByteLen when exact ROI pixel hash matches")
	}
	// Without ROI exact pixel hash, ByteLen fallback triggers.
	noROIBefore := FrameFingerprint{FrameHash: 0xAA, HasFrameHash: true, ByteLen: 1000}
	noROIAfter := FrameFingerprint{FrameHash: 0xAA, HasFrameHash: true, ByteLen: 1024}
	if !Changed(noROIBefore, noROIAfter, PolicyActionVerify) {
		t.Fatal("PolicyActionVerify failed to trigger ByteLen fallback without ROI exact hash")
	}

	// Perceptual policies ignore single-pixel noise.
	if Changed(fpBase, fpInside, PolicySettle) {
		t.Fatal("PolicySettle should ignore a 1-pixel change")
	}
	if Changed(fpBase, fpInside, PolicyRegionWatch) {
		t.Fatal("PolicyRegionWatch should ignore a 1-pixel change")
	}
}

func TestChangeDetectorPolicySettleBoundaries(t *testing.T) {
	before := FrameHashFingerprint(0x0000000000000000)
	if Changed(before, FrameHashFingerprint(0x0000000000000007), PolicySettle) {
		t.Fatal("PolicySettle triggered at Hamming=3 (below SettleMinHamming=4)")
	}
	if !Changed(before, FrameHashFingerprint(0x000000000000000F), PolicySettle) {
		t.Fatal("PolicySettle did not trigger at Hamming=4")
	}
}

func TestChangeDetectorPolicyRegionWatchAndEncodedStats(t *testing.T) {
	imgBase := makeSolidRGBA(400, 400, color.RGBA{R: 20, G: 40, B: 60, A: 255})
	imgOutside := makeSolidRGBA(400, 400, color.RGBA{R: 20, G: 40, B: 60, A: 255})
	for y := 300; y < 400; y++ {
		for x := 300; x < 400; x++ {
			imgOutside.SetRGBA(x, y, color.RGBA{R: 250, G: 250, B: 250, A: 255})
		}
	}
	imgInside := makeSolidRGBA(400, 400, color.RGBA{R: 20, G: 40, B: 60, A: 255})
	for y := 10; y < 70; y++ {
		for x := 10; x < 70; x++ {
			imgInside.SetRGBA(x, y, color.RGBA{R: 240, G: 220, B: 30, A: 255})
		}
	}

	roi := CenteredROI(100, 100, 64)
	sBase, err := ComputeRegionStats(imgBase, roi)
	if err != nil {
		t.Fatalf("ComputeRegionStats base: %v", err)
	}
	sOut, err := ComputeRegionStats(imgOutside, roi)
	if err != nil {
		t.Fatalf("ComputeRegionStats outside: %v", err)
	}
	sIn, err := ComputeRegionStats(imgInside, roi)
	if err != nil {
		t.Fatalf("ComputeRegionStats inside: %v", err)
	}
	if Changed(sBase.Fingerprint(), sOut.Fingerprint(), PolicyRegionWatch) {
		t.Fatal("PolicyRegionWatch unexpectedly triggered on change outside ROI")
	}
	if !Changed(sBase.Fingerprint(), sIn.Fingerprint(), PolicyRegionWatch) {
		t.Fatal("PolicyRegionWatch failed to trigger on change inside ROI")
	}

	// Exact RGB delta & DHash boundaries.
	r0 := RegionStats{MeanR: 100, MeanG: 100, MeanB: 100, DHash: 0}
	rBelow := RegionStats{MeanR: 110, MeanG: 106, MeanB: 105.9, DHash: 0x1F} // RGB=21.9, Hamming=5
	rRGB := RegionStats{MeanR: 110, MeanG: 106, MeanB: 106, DHash: 0}        // RGB=22.0
	rHash := RegionStats{MeanR: 100, MeanG: 100, MeanB: 100, DHash: 0x3F}    // Hamming=6
	if Changed(r0.Fingerprint(), rBelow.Fingerprint(), PolicyRegionWatch) {
		t.Fatal("PolicyRegionWatch triggered below both RGB (21.9) and DHash (5) thresholds")
	}
	if !Changed(r0.Fingerprint(), rRGB.Fingerprint(), PolicyRegionWatch) {
		t.Fatal("PolicyRegionWatch did not trigger at RGB delta=22.0")
	}
	if !Changed(r0.Fingerprint(), rHash.Fingerprint(), PolicyRegionWatch) {
		t.Fatal("PolicyRegionWatch did not trigger at DHash Hamming=6")
	}

	// Encoded JPEG and PNG round-trip.
	redJPEG := encodeTestJPEG(t, makeSolidRGBA(64, 64, color.RGBA{R: 220, G: 30, B: 30, A: 255}), 90)
	greenPNG := encodeTestPNG(t, makeSolidRGBA(64, 64, color.RGBA{R: 20, G: 210, B: 40, A: 255}))
	es0, err := ComputeRegionStatsEncoded(redJPEG)
	if err != nil {
		t.Fatalf("ComputeRegionStatsEncoded JPEG: %v", err)
	}
	es1, err := ComputeRegionStatsEncoded(greenPNG)
	if err != nil {
		t.Fatalf("ComputeRegionStatsEncoded PNG: %v", err)
	}
	if !Changed(es0.Fingerprint(), es1.Fingerprint(), PolicyRegionWatch) {
		t.Fatalf("expected red JPEG -> green PNG change, got %+v vs %+v", es0, es1)
	}
	if delta := math.Abs(
		es1.MeanR-es0.MeanR,
	) + math.Abs(
		es1.MeanG-es0.MeanG,
	) + math.Abs(
		es1.MeanB-es0.MeanB,
	); delta < 350 {
		t.Fatalf("expected RGB delta >= 350, got %.1f", delta)
	}
}

func TestChangeDetectorDecodedFrameAndSubImageFormats(t *testing.T) {
	grad := makeGradientRGBA(320, 200)
	// Non-zero origin sub-image and generic image.Image fallback agree on RegionStats and ROIPixelHash.
	subRGBA := grad.SubImage(image.Rect(20, 30, 180, 150))
	subGeneric := customImage{inner: subRGBA}
	subROI := RectROI(image.Rect(40, 50, 120, 110))

	stRGBA, err := ComputeRegionStats(subRGBA, subROI)
	if err != nil {
		t.Fatalf("ComputeRegionStats subRGBA: %v", err)
	}
	stGen, err := ComputeRegionStats(subGeneric, subROI)
	if err != nil {
		t.Fatalf("ComputeRegionStats subGeneric: %v", err)
	}
	if stRGBA != stGen {
		t.Fatalf("sub-image RegionStats mismatch: rgba=%+v generic=%+v", stRGBA, stGen)
	}

	hRGBA, err := ROIPixelHash(subRGBA, subROI)
	if err != nil {
		t.Fatalf("ROIPixelHash subRGBA: %v", err)
	}
	hGen, err := ROIPixelHash(subGeneric, subROI)
	if err != nil {
		t.Fatalf("ROIPixelHash subGeneric: %v", err)
	}
	if hRGBA != hGen {
		t.Fatalf("sub-image ROIPixelHash mismatch: rgba=%x generic=%x", hRGBA, hGen)
	}

	// Grayscale fast-path agreement with generic fallback.
	gray := image.NewGray(image.Rect(0, 0, 80, 60))
	for y := 0; y < 60; y++ {
		for x := 0; x < 80; x++ {
			gray.SetGray(x, y, color.Gray{Y: uint8((x*3 + y*2) % 256)})
		}
	}
	stGray, err := ComputeRegionStats(gray, RectROI(image.Rect(10, 10, 50, 40)))
	if err != nil {
		t.Fatalf("ComputeRegionStats gray: %v", err)
	}
	stGrayGen, err := ComputeRegionStats(customImage{inner: gray}, RectROI(image.Rect(10, 10, 50, 40)))
	if err != nil {
		t.Fatalf("ComputeRegionStats gray generic: %v", err)
	}
	if stGray != stGrayGen {
		t.Fatalf("gray RegionStats mismatch: gray=%+v generic=%+v", stGray, stGrayGen)
	}
}
