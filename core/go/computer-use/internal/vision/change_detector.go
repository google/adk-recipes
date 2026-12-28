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
	"fmt"
	"image"
	"image/color"
	_ "image/png" // Support PNG region captures alongside JPEG.
	"math"
	"math/bits"
)

const (
	// SettleMinHamming is the minimum full-frame dHash Hamming distance that
	// wakes an event-driven post-action settle early.
	SettleMinHamming = 4
	// RegionWatchDefaultRGBDelta is the default L1 mean-RGB delta for wait_for_change.
	RegionWatchDefaultRGBDelta = 22.0
	// RegionWatchMinDHashHamming is the minimum regional dHash Hamming distance for wait_for_change.
	RegionWatchMinDHashHamming = 6
	// BitmapRetryCropSize is the pixel size of the local crop checked for stale-bitmap retries.
	BitmapRetryCropSize = 96
)

// ROI selects a pixel or normalized region of interest on an image.
// The zero value selects the full image bounds. When Rect is set (or created
// via RectROI), it is intersected with image bounds. Otherwise SizePx > 0
// selects a clamped SizePx x SizePx square centered on normalized (NormX, NormY)
// in 0..1000 coordinates.
type ROI struct {
	Rect         image.Rectangle
	NormX        int
	NormY        int
	SizePx       int
	explicitRect bool
}

// CenteredROI returns an ROI centered on normalized (normX, normY) in 0..1000
// coordinates with side length sizePx pixels.
func CenteredROI(normX, normY, sizePx int) ROI {
	return ROI{NormX: normX, NormY: normY, SizePx: sizePx}
}

// RectROI returns an ROI bound to an explicit pixel rectangle.
// Passing an empty rectangle causes ROI resolution to return an empty-ROI error.
func RectROI(r image.Rectangle) ROI {
	return ROI{Rect: r, explicitRect: true}
}

func (r ROI) resolve(bounds image.Rectangle) (image.Rectangle, error) {
	if bounds.Empty() {
		return image.Rectangle{}, errors.New("empty image bounds")
	}
	if r.SizePx < 0 {
		return image.Rectangle{}, errors.New("empty ROI")
	}
	if r.explicitRect || r.Rect != (image.Rectangle{}) {
		rect := r.Rect.Intersect(bounds)
		if rect.Empty() {
			return image.Rectangle{}, errors.New("empty ROI")
		}
		return rect, nil
	}
	if r.SizePx > 0 {
		return targetCropRect(bounds, r.NormX, r.NormY, r.SizePx), nil
	}
	return bounds, nil
}

// RegionStats holds mean RGB and 64-bit perceptual dHash for a watched region.
type RegionStats struct {
	MeanR float64
	MeanG float64
	MeanB float64
	DHash uint64
}

// Fingerprint wraps s as a FrameFingerprint for Changed with PolicyRegionWatch.
func (s RegionStats) Fingerprint() FrameFingerprint {
	return FrameFingerprint{Region: s, HasRegion: true}
}

// BitmapSig holds the multi-scale visual signature used for stale-bitmap
// verification between prediction and click execution.
type BitmapSig struct {
	FrameHash    uint64
	HasFrameHash bool
	Luma4x4      [16]uint8
	HasLuma4x4   bool
	BlockLuma    BlockLumaSignature
	HasBlockLuma bool
	CropHash     uint64
	HasCropHash  bool
}

// Fingerprint converts s into a FrameFingerprint for Changed with PolicyBitmapRetry.
func (s BitmapSig) Fingerprint() FrameFingerprint {
	return FrameFingerprint{
		FrameHash:    s.FrameHash,
		HasFrameHash: s.HasFrameHash,
		Luma4x4:      s.Luma4x4,
		HasLuma4x4:   s.HasLuma4x4,
		BlockLuma:    s.BlockLuma,
		HasBlockLuma: s.HasBlockLuma,
		CropHash:     s.CropHash,
		HasCropHash:  s.HasCropHash,
	}
}

// FrameFingerprint captures unified multi-scale visual signals for a frame and ROI.
// Presence booleans distinguish legitimate zero hashes (e.g. solid-color frames)
// from uncomputed signals.
type FrameFingerprint struct {
	FrameHash       uint64
	HasFrameHash    bool
	BlockLuma       BlockLumaSignature
	HasBlockLuma    bool
	Luma4x4         [16]uint8
	HasLuma4x4      bool
	CropHash        uint64
	HasCropHash     bool
	Region          RegionStats
	HasRegion       bool
	ROIPixelHash    uint64
	HasROIPixelHash bool
	ByteLen         int
}

// FrameHashFingerprint builds a minimal FrameFingerprint carrying only a
// full-frame 64-bit dHash (suitable for PolicySettle).
func FrameHashFingerprint(hash uint64) FrameFingerprint {
	return FrameFingerprint{FrameHash: hash, HasFrameHash: true}
}

// ChangePolicy configures which signals and thresholds count as a visual change.
// Zero thresholds disable their respective checks.
type ChangePolicy struct {
	MinFrameHamming          int
	MinCropHamming           int
	MinBlockLumaCells        int
	RequireBlockLumaAdjacent bool
	MinLuma4x4TotalDiff      int
	MinLuma4x4MaxCellDiff    int
	MinRegionRGBDelta        float64
	MinRegionDHashHamming    int
	CheckROIPixelHash        bool
	CheckByteLenFallback     bool
}

var (
	// PolicyBitmapRetry detects stale bitmap frames between prediction and click
	// across global dHash, 32x20 block luma, pooled 4x4 luma drift, and local crop dHash.
	PolicyBitmapRetry = ChangePolicy{
		MinFrameHamming:       1,
		MinCropHamming:        3,
		MinBlockLumaCells:     3,
		MinLuma4x4TotalDiff:   33,
		MinLuma4x4MaxCellDiff: 14,
	}

	// PolicySettle detects meaningful post-action screen changes to wake
	// event-driven UI settles early.
	PolicySettle = ChangePolicy{
		MinFrameHamming: SettleMinHamming,
	}

	// PolicyRegionWatch detects watched-region changes for wait_for_change
	// via L1 mean RGB delta or regional 64-bit dHash Hamming distance.
	PolicyRegionWatch = ChangePolicy{
		MinRegionRGBDelta:     RegionWatchDefaultRGBDelta,
		MinRegionDHashHamming: RegionWatchMinDHashHamming,
	}

	// PolicyActionVerify detects post-action visual mutations via local crop
	// dHash, exact FNV-1a ROI pixel hash, full-frame dHash fallback, or byte-length
	// fallback when no exact ROI pixel hash is present.
	PolicyActionVerify = ChangePolicy{
		MinFrameHamming:      1,
		MinCropHamming:       1,
		CheckROIPixelHash:    true,
		CheckByteLenFallback: true,
	}
)

// ChangeDetector binds a ChangePolicy for repeated in-process visual change checks.
type ChangeDetector struct {
	Policy ChangePolicy
}

// NewChangeDetector returns a pure in-process ChangeDetector configured with policy.
func NewChangeDetector(policy ChangePolicy) ChangeDetector {
	return ChangeDetector{Policy: policy}
}

// Changed reports whether after differs from before under d.Policy.
func (d ChangeDetector) Changed(before, after FrameFingerprint) bool {
	return Changed(before, after, d.Policy)
}

// HammingDistance64 returns the bitwise Hamming distance between two 64-bit hashes.
func HammingDistance64(a, b uint64) int {
	return bits.OnesCount64(a ^ b)
}

// PoolBlockLuma4x4 pools a 32x20 BlockLumaSignature into a coarse 4x4 grid
// (each cell averages a 5-row by 8-column block of 40 cells).
func PoolBlockLuma4x4(sig BlockLumaSignature) [16]uint8 {
	var out [16]uint8
	for br := 0; br < 4; br++ {
		for bc := 0; bc < 4; bc++ {
			sum := 0
			for r := br * 5; r < (br+1)*5; r++ {
				rowOff := r * BlockLumaCols
				for c := bc * 8; c < (bc+1)*8; c++ {
					sum += int(sig[rowOff+c])
				}
			}
			out[br*4+bc] = uint8(sum / 40)
		}
	}
	return out
}

// Fingerprint computes a full multi-scale FrameFingerprint for img and roi.
func Fingerprint(img image.Image, roi ROI) (FrameFingerprint, error) {
	if img == nil {
		return FrameFingerprint{}, errors.New("nil image")
	}
	bounds := img.Bounds()
	rect, err := roi.resolve(bounds)
	if err != nil {
		return FrameFingerprint{}, err
	}

	frameHash := frameDiffHashRect(img, bounds)
	blockLuma := BlockLumaSignatureFromImage(img)
	cropHash := cropDHashUint64Rect(img, rect)
	region, err := computeRegionStatsRect(img, rect)
	if err != nil {
		return FrameFingerprint{}, err
	}
	roiHash := roiPixelHashRect(img, rect)

	return FrameFingerprint{
		FrameHash:       frameHash,
		HasFrameHash:    true,
		BlockLuma:       blockLuma,
		HasBlockLuma:    true,
		Luma4x4:         PoolBlockLuma4x4(blockLuma),
		HasLuma4x4:      true,
		CropHash:        cropHash,
		HasCropHash:     true,
		Region:          region,
		HasRegion:       true,
		ROIPixelHash:    roiHash,
		HasROIPixelHash: true,
	}, nil
}

// FingerprintFromDecoded computes a FrameFingerprint reusing cached decode,
// FrameDiffHash, and BlockLumaSignature results on f.
func FingerprintFromDecoded(f *DecodedFrame, roi ROI) (FrameFingerprint, error) {
	if f == nil || len(f.JPEG) == 0 {
		return FrameFingerprint{}, errors.New("empty frame JPEG")
	}
	img, err := f.Image()
	if err != nil {
		return FrameFingerprint{}, err
	}
	rect, err := roi.resolve(img.Bounds())
	if err != nil {
		return FrameFingerprint{}, err
	}
	frameHash, err := f.FrameDiffHash()
	if err != nil {
		return FrameFingerprint{}, err
	}
	blockLuma, err := f.BlockLumaSignature()
	if err != nil {
		return FrameFingerprint{}, err
	}
	region, err := computeRegionStatsRect(img, rect)
	if err != nil {
		return FrameFingerprint{}, err
	}

	return FrameFingerprint{
		FrameHash:       frameHash,
		HasFrameHash:    true,
		BlockLuma:       blockLuma,
		HasBlockLuma:    true,
		Luma4x4:         PoolBlockLuma4x4(blockLuma),
		HasLuma4x4:      true,
		CropHash:        cropDHashUint64Rect(img, rect),
		HasCropHash:     true,
		Region:          region,
		HasRegion:       true,
		ROIPixelHash:    roiPixelHashRect(img, rect),
		HasROIPixelHash: true,
		ByteLen:         len(f.JPEG),
	}, nil
}

// ComputeBitmapSig computes the global dHash, 32x20 block luma, pooled 4x4 luma,
// and local ROI crop dHash for stale-bitmap verification.
func ComputeBitmapSig(img image.Image, roi ROI) (BitmapSig, error) {
	if img == nil {
		return BitmapSig{}, errors.New("nil image")
	}
	bounds := img.Bounds()
	rect, err := roi.resolve(bounds)
	if err != nil {
		return BitmapSig{}, err
	}
	blockLuma := BlockLumaSignatureFromImage(img)
	return BitmapSig{
		FrameHash:    frameDiffHashRect(img, bounds),
		HasFrameHash: true,
		BlockLuma:    blockLuma,
		HasBlockLuma: true,
		Luma4x4:      PoolBlockLuma4x4(blockLuma),
		HasLuma4x4:   true,
		CropHash:     cropDHashUint64Rect(img, rect),
		HasCropHash:  true,
	}, nil
}

// ComputeBitmapSigFromDecoded computes BitmapSig reusing cached decode,
// FrameDiffHash, and BlockLumaSignature results on f.
func ComputeBitmapSigFromDecoded(f *DecodedFrame, roi ROI) (BitmapSig, error) {
	if f == nil || len(f.JPEG) == 0 {
		return BitmapSig{}, errors.New("empty frame JPEG")
	}
	img, err := f.Image()
	if err != nil {
		return BitmapSig{}, err
	}
	rect, err := roi.resolve(img.Bounds())
	if err != nil {
		return BitmapSig{}, err
	}
	frameHash, err := f.FrameDiffHash()
	if err != nil {
		return BitmapSig{}, err
	}
	blockLuma, err := f.BlockLumaSignature()
	if err != nil {
		return BitmapSig{}, err
	}
	return BitmapSig{
		FrameHash:    frameHash,
		HasFrameHash: true,
		BlockLuma:    blockLuma,
		HasBlockLuma: true,
		Luma4x4:      PoolBlockLuma4x4(blockLuma),
		HasLuma4x4:   true,
		CropHash:     cropDHashUint64Rect(img, rect),
		HasCropHash:  true,
	}, nil
}

// ComputeRegionStats computes mean RGB and 64-bit perceptual dHash over roi in img.
func ComputeRegionStats(img image.Image, roi ROI) (RegionStats, error) {
	if img == nil {
		return RegionStats{}, errors.New("nil image")
	}
	rect, err := roi.resolve(img.Bounds())
	if err != nil {
		return RegionStats{}, err
	}
	return computeRegionStatsRect(img, rect)
}

// ComputeRegionStatsEncoded decodes a JPEG or PNG image (enforcing dimension
// safety bounds) and computes its full-image RegionStats.
func ComputeRegionStatsEncoded(raw []byte) (RegionStats, error) {
	if len(raw) == 0 {
		return RegionStats{}, errors.New("empty image bytes")
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil {
		return RegionStats{}, err
	}
	if cfg.Width <= 0 || cfg.Height <= 0 ||
		cfg.Width > maxJPEGDimension || cfg.Height > maxJPEGDimension ||
		int64(cfg.Width)*int64(cfg.Height) > maxJPEGPixels {
		return RegionStats{}, fmt.Errorf("image dimensions %dx%d exceed safety limits", cfg.Width, cfg.Height)
	}
	img, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return RegionStats{}, err
	}
	return ComputeRegionStats(img, ROI{})
}

func computeRegionStatsRect(img image.Image, rect image.Rectangle) (RegionStats, error) {
	sw, sh := rect.Dx(), rect.Dy()
	if sw <= 0 || sh <= 0 {
		return RegionStats{}, errors.New("empty ROI")
	}
	dhash := frameDiffHashRect(img, rect)

	step := 1
	if sw*sh > 16384 {
		step = 2
	}

	var sumR, sumG, sumB, count uint64
	switch src := img.(type) {
	case *image.RGBA:
		baseX, baseY := src.Rect.Min.X, src.Rect.Min.Y
		for y := rect.Min.Y; y < rect.Max.Y; y += step {
			rowOff := (y - baseY) * src.Stride
			for x := rect.Min.X; x < rect.Max.X; x += step {
				off := rowOff + (x-baseX)*4
				sumR += uint64(src.Pix[off])
				sumG += uint64(src.Pix[off+1])
				sumB += uint64(src.Pix[off+2])
				count++
			}
		}
	case *image.NRGBA:
		baseX, baseY := src.Rect.Min.X, src.Rect.Min.Y
		for y := rect.Min.Y; y < rect.Max.Y; y += step {
			rowOff := (y - baseY) * src.Stride
			for x := rect.Min.X; x < rect.Max.X; x += step {
				off := rowOff + (x-baseX)*4
				sumR += uint64(src.Pix[off])
				sumG += uint64(src.Pix[off+1])
				sumB += uint64(src.Pix[off+2])
				count++
			}
		}
	case *image.YCbCr:
		for y := rect.Min.Y; y < rect.Max.Y; y += step {
			for x := rect.Min.X; x < rect.Max.X; x += step {
				yi := src.YOffset(x, y)
				ci := src.COffset(x, y)
				r, g, b := color.YCbCrToRGB(src.Y[yi], src.Cb[ci], src.Cr[ci])
				sumR += uint64(r)
				sumG += uint64(g)
				sumB += uint64(b)
				count++
			}
		}
	case *image.Gray:
		baseX, baseY := src.Rect.Min.X, src.Rect.Min.Y
		for y := rect.Min.Y; y < rect.Max.Y; y += step {
			rowOff := (y - baseY) * src.Stride
			for x := rect.Min.X; x < rect.Max.X; x += step {
				v := uint64(src.Pix[rowOff+(x-baseX)])
				sumR += v
				sumG += v
				sumB += v
				count++
			}
		}
	default:
		for y := rect.Min.Y; y < rect.Max.Y; y += step {
			for x := rect.Min.X; x < rect.Max.X; x += step {
				r, g, b, _ := img.At(x, y).RGBA()
				sumR += uint64(r >> 8)
				sumG += uint64(g >> 8)
				sumB += uint64(b >> 8)
				count++
			}
		}
	}
	if count == 0 {
		return RegionStats{}, errors.New("no pixels sampled")
	}
	fc := float64(count)
	return RegionStats{
		MeanR: float64(sumR) / fc,
		MeanG: float64(sumG) / fc,
		MeanB: float64(sumB) / fc,
		DHash: dhash,
	}, nil
}

// ROIPixelHash computes a zero-allocation FNV-1a 64-bit exact pixel hash over
// the resolved ROI inside img.
func ROIPixelHash(img image.Image, roi ROI) (uint64, error) {
	if img == nil {
		return 0, errors.New("nil image")
	}
	rect, err := roi.resolve(img.Bounds())
	if err != nil {
		return 0, err
	}
	return roiPixelHashRect(img, rect), nil
}

func roiPixelHashRect(img image.Image, rect image.Rectangle) uint64 {
	const (
		fnvOffset64 = 14695981039346656037
		fnvPrime64  = 1099511628211
	)
	h := uint64(fnvOffset64)
	h ^= uint64(rect.Dx())
	h *= fnvPrime64
	h ^= uint64(rect.Dy())
	h *= fnvPrime64

	switch src := img.(type) {
	case *image.YCbCr:
		minX, minY := src.Rect.Min.X, src.Rect.Min.Y
		yStride := src.YStride
		yPlane, cbPlane, crPlane := src.Y, src.Cb, src.Cr
		for y := rect.Min.Y; y < rect.Max.Y; y++ {
			yRow := yPlane[(y-minY)*yStride:]
			for x := rect.Min.X; x < rect.Max.X; x++ {
				ci := src.COffset(x, y)
				h ^= uint64(yRow[x-minX])
				h *= fnvPrime64
				h ^= uint64(cbPlane[ci])
				h *= fnvPrime64
				h ^= uint64(crPlane[ci])
				h *= fnvPrime64
			}
		}
	case *image.RGBA:
		minX, minY := src.Rect.Min.X, src.Rect.Min.Y
		for y := rect.Min.Y; y < rect.Max.Y; y++ {
			rowOff := (y - minY) * src.Stride
			for x := rect.Min.X; x < rect.Max.X; x++ {
				off := rowOff + (x-minX)*4
				h ^= uint64(src.Pix[off])
				h *= fnvPrime64
				h ^= uint64(src.Pix[off+1])
				h *= fnvPrime64
				h ^= uint64(src.Pix[off+2])
				h *= fnvPrime64
			}
		}
	case *image.NRGBA:
		minX, minY := src.Rect.Min.X, src.Rect.Min.Y
		for y := rect.Min.Y; y < rect.Max.Y; y++ {
			rowOff := (y - minY) * src.Stride
			for x := rect.Min.X; x < rect.Max.X; x++ {
				off := rowOff + (x-minX)*4
				h ^= uint64(src.Pix[off])
				h *= fnvPrime64
				h ^= uint64(src.Pix[off+1])
				h *= fnvPrime64
				h ^= uint64(src.Pix[off+2])
				h *= fnvPrime64
			}
		}
	case *image.Gray:
		minX, minY := src.Rect.Min.X, src.Rect.Min.Y
		for y := rect.Min.Y; y < rect.Max.Y; y++ {
			rowOff := (y - minY) * src.Stride
			for x := rect.Min.X; x < rect.Max.X; x++ {
				h ^= uint64(src.Pix[rowOff+(x-minX)])
				h *= fnvPrime64
			}
		}
	default:
		for y := rect.Min.Y; y < rect.Max.Y; y++ {
			for x := rect.Min.X; x < rect.Max.X; x++ {
				r, g, b, _ := img.At(x, y).RGBA()
				h ^= uint64(uint8(r >> 8))
				h *= fnvPrime64
				h ^= uint64(uint8(g >> 8))
				h *= fnvPrime64
				h ^= uint64(uint8(b >> 8))
				h *= fnvPrime64
			}
		}
	}
	return h
}

// Changed reports whether after differs from before according to policy.
func Changed(before, after FrameFingerprint, policy ChangePolicy) bool {
	if policy.MinFrameHamming > 0 && before.HasFrameHash && after.HasFrameHash {
		if bits.OnesCount64(before.FrameHash^after.FrameHash) >= policy.MinFrameHamming {
			return true
		}
	}
	if policy.MinBlockLumaCells > 0 && before.HasBlockLuma && after.HasBlockLuma {
		changedCells, adjacent := BlockLumaChanged(before.BlockLuma, after.BlockLuma)
		if changedCells >= policy.MinBlockLumaCells && (!policy.RequireBlockLumaAdjacent || adjacent) {
			return true
		}
	}
	if (policy.MinLuma4x4TotalDiff > 0 || policy.MinLuma4x4MaxCellDiff > 0) && before.HasLuma4x4 && after.HasLuma4x4 {
		totalDiff := 0
		maxCellDiff := 0
		for i := range before.Luma4x4 {
			d := int(after.Luma4x4[i]) - int(before.Luma4x4[i])
			if d < 0 {
				d = -d
			}
			totalDiff += d
			if d > maxCellDiff {
				maxCellDiff = d
			}
		}
		if policy.MinLuma4x4TotalDiff > 0 && totalDiff >= policy.MinLuma4x4TotalDiff {
			return true
		}
		if policy.MinLuma4x4MaxCellDiff > 0 && maxCellDiff >= policy.MinLuma4x4MaxCellDiff {
			return true
		}
	}
	if policy.MinCropHamming > 0 && before.HasCropHash && after.HasCropHash {
		if bits.OnesCount64(before.CropHash^after.CropHash) >= policy.MinCropHamming {
			return true
		}
	}
	if before.HasRegion && after.HasRegion {
		if policy.MinRegionRGBDelta > 0 {
			rgbDelta := math.Abs(after.Region.MeanR-before.Region.MeanR) +
				math.Abs(after.Region.MeanG-before.Region.MeanG) +
				math.Abs(after.Region.MeanB-before.Region.MeanB)
			if rgbDelta >= policy.MinRegionRGBDelta {
				return true
			}
		}
		if policy.MinRegionDHashHamming > 0 &&
			bits.OnesCount64(before.Region.DHash^after.Region.DHash) >= policy.MinRegionDHashHamming {
			return true
		}
	}
	if policy.CheckROIPixelHash && before.HasROIPixelHash && after.HasROIPixelHash {
		if before.ROIPixelHash != after.ROIPixelHash {
			return true
		}
	} else if policy.CheckByteLenFallback && before.ByteLen > 0 && after.ByteLen > 0 && before.ByteLen != after.ByteLen {
		return true
	}
	return false
}
