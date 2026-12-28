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
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"math"
	"strconv"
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

func TestChangeDetectorEmptyROIAndInvalidInputs(t *testing.T) {
	img := makeSolidRGBA(120, 80, color.RGBA{R: 50, G: 60, B: 70, A: 255})
	emptyImg := image.NewRGBA(image.Rect(0, 0, 0, 0))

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
			if _, err := Fingerprint(img, tc.roi); err == nil {
				t.Fatalf("Fingerprint(%s): expected error, got nil", tc.name)
			}
			if _, err := ComputeBitmapSig(img, tc.roi); err == nil {
				t.Fatalf("ComputeBitmapSig(%s): expected error, got nil", tc.name)
			}
			if _, err := ComputeRegionStats(img, tc.roi); err == nil {
				t.Fatalf("ComputeRegionStats(%s): expected error, got nil", tc.name)
			}
			if _, err := ROIPixelHash(img, tc.roi); err == nil {
				t.Fatalf("ROIPixelHash(%s): expected error, got nil", tc.name)
			}
		})
	}

	if _, err := Fingerprint(nil, ROI{}); err == nil {
		t.Fatal("Fingerprint(nil): expected error")
	}
	if _, err := Fingerprint(emptyImg, ROI{}); err == nil {
		t.Fatal("Fingerprint(emptyImg): expected error")
	}
	if _, err := ComputeBitmapSig(nil, ROI{}); err == nil {
		t.Fatal("ComputeBitmapSig(nil): expected error")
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
	if _, err := FingerprintFromDecoded(nil, ROI{}); err == nil {
		t.Fatal("FingerprintFromDecoded(nil): expected error")
	}
	if _, err := ComputeBitmapSigFromDecoded(nil, ROI{}); err == nil {
		t.Fatal("ComputeBitmapSigFromDecoded(nil): expected error")
	}
}

func TestChangeDetectorIdenticalFramesAllPresets(t *testing.T) {
	img := makeGradientRGBA(320, 200)
	roi := CenteredROI(500, 500, BitmapRetryCropSize)
	fpA, err := Fingerprint(img, roi)
	if err != nil {
		t.Fatalf("Fingerprint A: %v", err)
	}
	fpB, err := Fingerprint(img, roi)
	if err != nil {
		t.Fatalf("Fingerprint B: %v", err)
	}

	presets := []struct {
		name   string
		policy ChangePolicy
	}{
		{"PolicyBitmapRetry", PolicyBitmapRetry},
		{"PolicySettle", PolicySettle},
		{"PolicyRegionWatch", PolicyRegionWatch},
		{"PolicyActionVerify", PolicyActionVerify},
	}
	for _, p := range presets {
		det := NewChangeDetector(p.policy)
		if det.Changed(fpA, fpB) {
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
	fpBase, err := Fingerprint(base, roi)
	if err != nil {
		t.Fatalf("Fingerprint base: %v", err)
	}
	fpInside, err := Fingerprint(inside, roi)
	if err != nil {
		t.Fatalf("Fingerprint inside: %v", err)
	}
	fpOutside, err := Fingerprint(outside, roi)
	if err != nil {
		t.Fatalf("Fingerprint outside: %v", err)
	}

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
	if Changed(fpBase, fpInside, PolicyBitmapRetry) {
		t.Fatal("PolicyBitmapRetry should ignore a 1-pixel 1-level change")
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
	if d := HammingDistance64(0x0, 0xF); d != 4 {
		t.Fatalf("HammingDistance64(0, 0xF) = %d, want 4", d)
	}
}

func TestChangeDetectorPolicyBitmapRetryLumaDriftAndCropDHash(t *testing.T) {
	// 1. Zero-hash solid black -> solid white caught by Luma4x4/BlockLuma.
	black := makeSolidRGBA(320, 200, color.RGBA{R: 0, G: 0, B: 0, A: 255})
	white := makeSolidRGBA(320, 200, color.RGBA{R: 255, G: 255, B: 255, A: 255})
	roi := CenteredROI(500, 500, BitmapRetryCropSize)

	sigBlack, err := ComputeBitmapSig(black, roi)
	if err != nil {
		t.Fatalf("ComputeBitmapSig black: %v", err)
	}
	sigWhite, err := ComputeBitmapSig(white, roi)
	if err != nil {
		t.Fatalf("ComputeBitmapSig white: %v", err)
	}
	if sigBlack.FrameHash != 0 || sigWhite.FrameHash != 0 {
		t.Fatalf("expected solid frames to have FrameHash==0, got %x and %x", sigBlack.FrameHash, sigWhite.FrameHash)
	}
	if !Changed(sigBlack.Fingerprint(), sigWhite.Fingerprint(), PolicyBitmapRetry) {
		t.Fatal("PolicyBitmapRetry failed to catch solid black -> solid white luma shift")
	}

	// 2. Pooled 4x4 luma drift exact boundaries: totalDiff 32 vs 33, maxCellDiff 13 vs 14.
	var baseLuma [16]uint8
	for i := range baseLuma {
		baseLuma[i] = 100
	}
	drift32 := baseLuma
	for i := range drift32 {
		drift32[i] = 102 // 16 * 2 = 32 (below 33)
	}
	drift33 := drift32
	drift33[0] = 103 // 33 (at threshold)

	spike13 := baseLuma
	spike13[5] = 113 // maxCellDiff=13, totalDiff=13 (below both)
	spike14 := baseLuma
	spike14[5] = 114 // maxCellDiff=14 (at threshold)

	fpBase := BitmapSig{FrameHash: 1, HasFrameHash: true, Luma4x4: baseLuma, HasLuma4x4: true}.Fingerprint()
	if Changed(
		fpBase,
		BitmapSig{FrameHash: 1, HasFrameHash: true, Luma4x4: drift32, HasLuma4x4: true}.Fingerprint(),
		PolicyBitmapRetry,
	) {
		t.Fatal("PolicyBitmapRetry triggered at Luma4x4 totalDiff=32")
	}
	if !Changed(
		fpBase,
		BitmapSig{FrameHash: 1, HasFrameHash: true, Luma4x4: drift33, HasLuma4x4: true}.Fingerprint(),
		PolicyBitmapRetry,
	) {
		t.Fatal("PolicyBitmapRetry did not trigger at Luma4x4 totalDiff=33")
	}
	if Changed(
		fpBase,
		BitmapSig{FrameHash: 1, HasFrameHash: true, Luma4x4: spike13, HasLuma4x4: true}.Fingerprint(),
		PolicyBitmapRetry,
	) {
		t.Fatal("PolicyBitmapRetry triggered at Luma4x4 maxCellDiff=13")
	}
	if !Changed(
		fpBase,
		BitmapSig{FrameHash: 1, HasFrameHash: true, Luma4x4: spike14, HasLuma4x4: true}.Fingerprint(),
		PolicyBitmapRetry,
	) {
		t.Fatal("PolicyBitmapRetry did not trigger at Luma4x4 maxCellDiff=14")
	}

	// 3. Local 96x96 crop dHash swap with identical global FrameHash and Luma4x4.
	btnA := makeSolidRGBA(320, 200, color.RGBA{R: 120, G: 120, B: 120, A: 255})
	btnB := makeSolidRGBA(320, 200, color.RGBA{R: 120, G: 120, B: 120, A: 255})
	for y := 82; y < 118; y++ {
		for x := 125; x < 195; x++ {
			if x < 160 {
				btnA.SetRGBA(x, y, color.RGBA{R: 230, G: 40, B: 40, A: 255})
				btnB.SetRGBA(x, y, color.RGBA{R: 30, G: 40, B: 230, A: 255})
			} else {
				btnA.SetRGBA(x, y, color.RGBA{R: 30, G: 40, B: 230, A: 255})
				btnB.SetRGBA(x, y, color.RGBA{R: 230, G: 40, B: 40, A: 255})
			}
		}
	}
	sigA, err := ComputeBitmapSig(btnA, roi)
	if err != nil {
		t.Fatalf("ComputeBitmapSig btnA: %v", err)
	}
	sigB, err := ComputeBitmapSig(btnB, roi)
	if err != nil {
		t.Fatalf("ComputeBitmapSig btnB: %v", err)
	}
	// Force equal global hash & luma to isolate CropHash detection.
	sigA.FrameHash, sigB.FrameHash = 0x55, 0x55
	sigA.HasBlockLuma, sigB.HasBlockLuma = false, false
	sigB.Luma4x4 = sigA.Luma4x4
	if HammingDistance64(sigA.CropHash, sigB.CropHash) < PolicyBitmapRetry.MinCropHamming {
		t.Fatalf(
			"expected crop dHash Hamming >= %d, got %d",
			PolicyBitmapRetry.MinCropHamming,
			HammingDistance64(sigA.CropHash, sigB.CropHash),
		)
	}
	if !Changed(sigA.Fingerprint(), sigB.Fingerprint(), PolicyBitmapRetry) {
		t.Fatal("PolicyBitmapRetry failed to detect local 96x96 crop dHash swap")
	}
	if Changed(sigA.Fingerprint(), sigB.Fingerprint(), PolicySettle) {
		t.Fatal("PolicySettle should ignore local crop swap when global FrameHash matches")
	}

	// 4. Verify CropDHashUint64 matches hex CropDHash across DecodedFrame and raw JPEG.
	jpgA := encodeTestJPEG(t, btnA, 90)
	df := NewDecodedFrame(jpgA)
	hexH, err := df.CropDHash(500, 500, BitmapRetryCropSize)
	if err != nil {
		t.Fatalf("DecodedFrame.CropDHash: %v", err)
	}
	u64H, err := df.CropDHashUint64(500, 500, BitmapRetryCropSize)
	if err != nil {
		t.Fatalf("DecodedFrame.CropDHashUint64: %v", err)
	}
	parsed, err := strconv.ParseUint(hexH, 16, 64)
	if err != nil {
		t.Fatalf("ParseUint(%q): %v", hexH, err)
	}
	if u64H != parsed {
		t.Fatalf("CropDHashUint64=%016x != parsed CropDHash=%016x", u64H, parsed)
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
	jpg := encodeTestJPEG(t, grad, 92)
	df := NewDecodedFrame(jpg)
	img, err := df.Image()
	if err != nil {
		t.Fatalf("DecodedFrame.Image: %v", err)
	}
	roi := RectROI(image.Rect(40, 30, 160, 130))

	fpDecoded, err := FingerprintFromDecoded(df, roi)
	if err != nil {
		t.Fatalf("FingerprintFromDecoded: %v", err)
	}
	fpImg, err := Fingerprint(img, roi)
	if err != nil {
		t.Fatalf("Fingerprint(img): %v", err)
	}
	if fpDecoded.FrameHash != fpImg.FrameHash ||
		fpDecoded.CropHash != fpImg.CropHash ||
		fpDecoded.ROIPixelHash != fpImg.ROIPixelHash ||
		fpDecoded.Luma4x4 != fpImg.Luma4x4 ||
		fpDecoded.Region != fpImg.Region {
		t.Fatalf("FingerprintFromDecoded mismatch vs Fingerprint:\ndecoded=%+v\nimg=%+v", fpDecoded, fpImg)
	}
	if fpDecoded.ByteLen != len(jpg) {
		t.Fatalf("FingerprintFromDecoded.ByteLen=%d, want %d", fpDecoded.ByteLen, len(jpg))
	}

	sigDecoded, err := ComputeBitmapSigFromDecoded(df, roi)
	if err != nil {
		t.Fatalf("ComputeBitmapSigFromDecoded: %v", err)
	}
	sigImg, err := ComputeBitmapSig(img, roi)
	if err != nil {
		t.Fatalf("ComputeBitmapSig: %v", err)
	}
	if sigDecoded != sigImg {
		t.Fatalf("ComputeBitmapSigFromDecoded != ComputeBitmapSig")
	}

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
