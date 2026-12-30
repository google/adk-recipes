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

// Package vision provides pure-Go, zero-CGo JPEG cropping, downscaling, and
// perceptual hashing utilities for ADK Computer Use's safety probe and anti-stale checks.
package vision

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"math"
	"math/bits"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
)

const (
	defaultCropSize     = 128
	defaultCropQuality  = 55
	defaultJPEGQuality  = 75
	maxPooledBufCap     = 512 * 1024
	maxPooledImageBytes = 4 * 1024 * 1024
	maxPooledSamples    = 4096
	maxJPEGDimension    = 16384
	maxJPEGPixels       = 64_000_000

	bilinearShift = 11
	bilinearOne   = 1 << bilinearShift
	bilinearHalf  = 1 << (2*bilinearShift - 1)
)

const hexDigits = "0123456789abcdef"

type downscaleKey struct {
	maxW    int
	maxH    int
	quality int
}

type downscaleEntry struct {
	once sync.Once
	data []byte
	err  error
}

// DecodedFrame lazily decodes a JPEG frame at most once so callers computing
// diff hashes, target crop hashes, crops, and downscales share one jpeg.Decode,
// one FrameDiffHash computation, and deduplicated concurrent Downscale results.
type DecodedFrame struct {
	JPEG      []byte
	once      sync.Once
	img       image.Image
	err       error
	decodedOK atomic.Bool

	hashOnce sync.Once
	hashVal  uint64
	hashErr  error

	blockLumaOnce sync.Once
	blockLumaVal  BlockLumaSignature
	blockLumaErr  error

	downscaleMu sync.Mutex
	downscales  map[downscaleKey]*downscaleEntry
}

// NewDecodedFrame wraps raw JPEG bytes for lazy once-decoded reuse.
func NewDecodedFrame(jpegBytes []byte) *DecodedFrame {
	return &DecodedFrame{JPEG: jpegBytes}
}

// ValidateJPEGConfig parses only the JPEG header and enforces dimension/pixel safety caps.
func ValidateJPEGConfig(data []byte) (image.Config, error) {
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return image.Config{}, err
	}
	if cfg.Width <= 0 || cfg.Height <= 0 ||
		cfg.Width > maxJPEGDimension || cfg.Height > maxJPEGDimension ||
		int64(cfg.Width)*int64(cfg.Height) > maxJPEGPixels {
		return image.Config{}, fmt.Errorf("jpeg dimensions %dx%d exceed safety limits", cfg.Width, cfg.Height)
	}
	return cfg, nil
}

// hasJPEGEOI reports whether data ends with the JPEG End-Of-Image marker (FF D9),
// tolerating trailing NUL padding.
func hasJPEGEOI(data []byte) bool {
	end := len(data)
	for end > 0 && data[end-1] == 0x00 {
		end--
	}
	return end >= 2 && data[end-2] == 0xff && data[end-1] == 0xd9
}

// NewDecodedFrameWithHash wraps raw JPEG bytes with a host-computed 64-bit
// FrameDiffHash after validating the JPEG header, EOI trailer, and safety bounds.
// FrameDiffHash returns diffHash without decoding pixels; pixel operations still
// lazily decode the JPEG on first demand.
func NewDecodedFrameWithHash(jpegBytes []byte, diffHash uint64) (*DecodedFrame, error) {
	if len(jpegBytes) == 0 {
		return nil, errors.New("empty frame JPEG")
	}
	if !hasJPEGEOI(jpegBytes) {
		return nil, errors.New("validate frame jpeg: truncated JPEG missing EOI marker")
	}
	if _, err := ValidateJPEGConfig(jpegBytes); err != nil {
		return nil, fmt.Errorf("validate frame jpeg: %w", err)
	}
	f := &DecodedFrame{JPEG: jpegBytes}
	f.hashOnce.Do(func() {
		f.hashVal = diffHash
	})
	return f, nil
}

func decodeJPEGChecked(data []byte) (image.Image, error) {
	if _, err := ValidateJPEGConfig(data); err != nil {
		return nil, err
	}
	return jpeg.Decode(bytes.NewReader(data))
}

// Image decodes f.JPEG on first call and caches the result for concurrent callers.
func (f *DecodedFrame) Image() (image.Image, error) {
	if f == nil || len(f.JPEG) == 0 {
		return nil, errors.New("empty frame JPEG")
	}
	f.once.Do(func() {
		f.img, f.err = decodeJPEGChecked(f.JPEG)
		if f.err != nil {
			f.err = fmt.Errorf("decode frame jpeg: %w", f.err)
		} else if f.img != nil {
			f.decodedOK.Store(true)
		}
	})
	return f.img, f.err
}

// CachedBounds returns the decoded image dimensions without triggering a JPEG
// decode if the frame has not been decoded yet.
func (f *DecodedFrame) CachedBounds() (w, h int, ok bool) {
	if f == nil || !f.decodedOK.Load() {
		return 0, 0, false
	}
	b := f.img.Bounds()
	return b.Dx(), b.Dy(), !b.Empty()
}

// ExtractNormBoxCrop extracts a native-resolution JPEG crop for normalized
// 0..1000 rectangle [x0, y0, x1, y1] from the cached decoded image.
func (f *DecodedFrame) ExtractNormBoxCrop(x0, y0, x1, y1, quality int) ([]byte, error) {
	img, err := f.Image()
	if err != nil {
		return nil, err
	}
	return ExtractNormBoxCropFromImage(img, x0, y0, x1, y1, quality)
}

// ExtractNormBoxCropFromImage crops normalized 0..1000 box [x0, y0, x1, y1]
// at native pixel resolution from img and encodes it as JPEG.
func ExtractNormBoxCropFromImage(img image.Image, x0, y0, x1, y1, quality int) ([]byte, error) {
	if img == nil {
		return nil, errors.New("nil image")
	}
	bounds := img.Bounds()
	if bounds.Empty() {
		return nil, errors.New("decoded frame has empty bounds")
	}
	x0 = max(0, min(1000, x0))
	y0 = max(0, min(1000, y0))
	x1 = max(0, min(1000, x1))
	y1 = max(0, min(1000, y1))
	if x0 > x1 {
		x0, x1 = x1, x0
	}
	if y0 > y1 {
		y0, y1 = y1, y0
	}
	w, h := bounds.Dx(), bounds.Dy()
	px0 := bounds.Min.X + int(math.Floor(float64(x0)*float64(w)/1000.0))
	py0 := bounds.Min.Y + int(math.Floor(float64(y0)*float64(h)/1000.0))
	px1 := bounds.Min.X + int(math.Ceil(float64(x1)*float64(w)/1000.0))
	py1 := bounds.Min.Y + int(math.Ceil(float64(y1)*float64(h)/1000.0))
	if px1-px0 < 8 {
		px1 = min(bounds.Max.X, px0+8)
		px0 = max(bounds.Min.X, px1-8)
	}
	if py1-py0 < 8 {
		py1 = min(bounds.Max.Y, py0+8)
		py0 = max(bounds.Min.Y, py1-8)
	}
	rect := image.Rect(px0, py0, px1, py1).Intersect(bounds)
	if rect.Empty() {
		return nil, errors.New("empty crop rectangle")
	}
	q := normalizeQuality(quality, 82)
	switch src := img.(type) {
	case *image.YCbCr:
		return encodeJPEG(src.SubImage(rect), q)
	case subImager:
		return encodeJPEG(src.SubImage(rect), q)
	}
	dst := getPooledRGBA(rect.Dx(), rect.Dy())
	defer putPooledRGBA(dst)
	for y := rect.Min.Y; y < rect.Max.Y; y++ {
		rowOff := (y - rect.Min.Y) * dst.Stride
		for x := rect.Min.X; x < rect.Max.X; x++ {
			r, g, b, _ := img.At(x, y).RGBA()
			off := rowOff + (x-rect.Min.X)*4
			dst.Pix[off] = uint8(r >> 8)
			dst.Pix[off+1] = uint8(g >> 8)
			dst.Pix[off+2] = uint8(b >> 8)
			dst.Pix[off+3] = 255
		}
	}
	return encodeJPEG(dst, q)
}

// ExtractROICrop extracts a native-resolution ROI crop from the cached decoded
// image (with optional landing crosshair), returning JPEG bytes and exact global
// normalized bounds.
func (f *DecodedFrame) ExtractROICrop(normX, normY, cropSize, quality int, drawReticle bool) ([]byte, NormRect, error) {
	img, err := f.Image()
	if err != nil {
		return nil, NormRect{}, err
	}
	return ExtractROICropFromImage(img, normX, normY, cropSize, quality, drawReticle)
}

// FrameDiffHash computes the 64-bit grayscale dHash using the cached decoded
// image and caches the hash for repeated callers on the same frame.
func (f *DecodedFrame) FrameDiffHash() (uint64, error) {
	if f == nil || len(f.JPEG) == 0 {
		return 0, errors.New("empty frame JPEG")
	}
	f.hashOnce.Do(func() {
		img, err := f.Image()
		if err != nil {
			f.hashErr = err
			return
		}
		f.hashVal, f.hashErr = FrameDiffHashFromImage(img)
	})
	return f.hashVal, f.hashErr
}

// BlockLumaSignature computes the 32x20 block-mean luma signature using the
// cached decoded image and caches it for repeated callers on the same frame.
func (f *DecodedFrame) BlockLumaSignature() (BlockLumaSignature, error) {
	if f == nil || len(f.JPEG) == 0 {
		return BlockLumaSignature{}, errors.New("empty frame JPEG")
	}
	f.blockLumaOnce.Do(func() {
		img, err := f.Image()
		if err != nil {
			f.blockLumaErr = err
			return
		}
		f.blockLumaVal = BlockLumaSignatureFromImage(img)
	})
	return f.blockLumaVal, f.blockLumaErr
}

// CropDHash computes the 64-bit target crop perceptual hash using the cached decoded image.
func (f *DecodedFrame) CropDHash(normX, normY, cropSize int) (string, error) {
	img, err := f.Image()
	if err != nil {
		return "", err
	}
	return CropDHashFromImage(img, normX, normY, cropSize)
}

// CropDHashUint64 computes the 64-bit target crop perceptual hash as uint64
// using the cached decoded image without hex formatting overhead.
func (f *DecodedFrame) CropDHashUint64(normX, normY, cropSize int) (uint64, error) {
	img, err := f.Image()
	if err != nil {
		return 0, err
	}
	return CropDHashUint64FromImage(img, normX, normY, cropSize)
}

// ExtractTargetCrop extracts and JPEG-encodes the target crop using the cached decoded image.
func (f *DecodedFrame) ExtractTargetCrop(normX, normY, cropSize, quality int) ([]byte, error) {
	img, err := f.Image()
	if err != nil {
		return nil, err
	}
	return ExtractTargetCropFromImage(img, normX, normY, cropSize, quality)
}

// Downscale shrinks and JPEG-encodes the frame using the cached decoded image,
// deduplicating concurrent or repeated calls for identical (maxW, maxH, quality).
// Callers must treat the returned JPEG slice as read-only.
func (f *DecodedFrame) Downscale(maxW, maxH, quality int) ([]byte, error) {
	if f == nil || len(f.JPEG) == 0 {
		return nil, errors.New("empty frame JPEG")
	}
	q := normalizeQuality(quality, defaultJPEGQuality)
	key := downscaleKey{maxW: maxW, maxH: maxH, quality: q}

	f.downscaleMu.Lock()
	if f.downscales == nil {
		f.downscales = make(map[downscaleKey]*downscaleEntry, 4)
	}
	entry, ok := f.downscales[key]
	if !ok {
		entry = &downscaleEntry{}
		f.downscales[key] = entry
	}
	f.downscaleMu.Unlock()

	entry.once.Do(func() {
		img, err := f.Image()
		if err != nil {
			entry.err = err
			return
		}
		entry.data, entry.err = DownscaleImage(img, maxW, maxH, q)
	})
	return entry.data, entry.err
}

type flushableBuffer struct {
	bytes.Buffer
}

// Flush satisfies image/jpeg's internal buffered writer interface, avoiding a
// 4 KB bufio.Writer allocation and double-buffering on every encode.
func (*flushableBuffer) Flush() error { return nil }

var bufPool = sync.Pool{
	New: func() any {
		fb := &flushableBuffer{}
		fb.Grow(16 * 1024)
		return fb
	},
}

func getBuffer() *flushableBuffer {
	buf := bufPool.Get().(*flushableBuffer)
	buf.Reset()
	return buf
}

func putBuffer(buf *flushableBuffer) {
	if buf.Cap() <= maxPooledBufCap {
		buf.Reset()
		bufPool.Put(buf)
	}
}

type pooledYCbCr struct {
	img image.YCbCr
	buf []byte
}

var ycbcrPool = sync.Pool{
	New: func() any { return &pooledYCbCr{} },
}

func getPooledYCbCr420(w, h int) *pooledYCbCr {
	p := ycbcrPool.Get().(*pooledYCbCr)
	cw := (w + 1) / 2
	ch := (h + 1) / 2
	yLen := w * h
	cLen := cw * ch
	total := yLen + 2*cLen
	if cap(p.buf) < total {
		p.buf = make([]byte, total)
	}
	b := p.buf[:total]
	p.img = image.YCbCr{
		Y:              b[:yLen:yLen],
		Cb:             b[yLen : yLen+cLen : yLen+cLen],
		Cr:             b[yLen+cLen : total : total],
		SubsampleRatio: image.YCbCrSubsampleRatio420,
		YStride:        w,
		CStride:        cw,
		Rect:           image.Rect(0, 0, w, h),
	}
	return p
}

func putPooledYCbCr(p *pooledYCbCr) {
	if cap(p.buf) <= maxPooledImageBytes {
		ycbcrPool.Put(p)
	}
}

var rgbaPool = sync.Pool{
	New: func() any { return &image.RGBA{} },
}

func getPooledRGBA(w, h int) *image.RGBA {
	img := rgbaPool.Get().(*image.RGBA)
	n := w * h * 4
	if cap(img.Pix) < n {
		img.Pix = make([]byte, n)
	} else {
		img.Pix = img.Pix[:n]
	}
	img.Stride = w * 4
	img.Rect = image.Rect(0, 0, w, h)
	return img
}

func putPooledRGBA(img *image.RGBA) {
	if cap(img.Pix) <= maxPooledImageBytes {
		rgbaPool.Put(img)
	}
}

var grayPool = sync.Pool{
	New: func() any { return &image.Gray{} },
}

func getPooledGray(w, h int) *image.Gray {
	img := grayPool.Get().(*image.Gray)
	n := w * h
	if cap(img.Pix) < n {
		img.Pix = make([]byte, n)
	} else {
		img.Pix = img.Pix[:n]
	}
	img.Stride = w
	img.Rect = image.Rect(0, 0, w, h)
	return img
}

func putPooledGray(img *image.Gray) {
	if cap(img.Pix) <= maxPooledImageBytes {
		grayPool.Put(img)
	}
}

type xSample struct {
	x0 int
	x1 int
	wx int32
}

type sampleBuf struct {
	s []xSample
}

var xSamplePool = sync.Pool{
	New: func() any { return &sampleBuf{} },
}

func getXSamples(n int) *sampleBuf {
	sb := xSamplePool.Get().(*sampleBuf)
	if cap(sb.s) < n {
		sb.s = make([]xSample, n)
	} else {
		sb.s = sb.s[:n]
	}
	return sb
}

func putXSamples(sb *sampleBuf) {
	if cap(sb.s) <= maxPooledSamples {
		xSamplePool.Put(sb)
	}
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

func normalizeQuality(q, fallback int) int {
	if q <= 0 {
		q = fallback
	}
	return clampInt(q, 1, 100)
}

func encodeJPEG(img image.Image, quality int) ([]byte, error) {
	buf := getBuffer()
	defer putBuffer(buf)
	if err := jpeg.Encode(buf, img, &jpeg.Options{Quality: quality}); err != nil {
		return nil, fmt.Errorf("encode jpeg: %w", err)
	}
	out := make([]byte, buf.Len())
	copy(out, buf.Bytes())
	return out, nil
}

func formatHash64(h uint64) string {
	var b [16]byte
	for i := 15; i >= 0; i-- {
		b[i] = hexDigits[h&0xf]
		h >>= 4
	}
	return string(b[:])
}

type subImager interface {
	SubImage(r image.Rectangle) image.Image
}

func targetCropRect(bounds image.Rectangle, normX, normY, cropSize int) image.Rectangle {
	w := bounds.Dx()
	h := bounds.Dy()
	if cropSize <= 0 {
		cropSize = defaultCropSize
	}
	nx := clampInt(normX, 0, protocol.CoordMax)
	ny := clampInt(normY, 0, protocol.CoordMax)

	cx := bounds.Min.X + int(math.Round(float64(nx)/float64(protocol.CoordMax)*float64(w)))
	cy := bounds.Min.Y + int(math.Round(float64(ny)/float64(protocol.CoordMax)*float64(h)))

	cw := min(cropSize, w)
	ch := min(cropSize, h)
	left := clampInt(cx-cw/2, bounds.Min.X, bounds.Max.X-cw)
	top := clampInt(cy-ch/2, bounds.Min.Y, bounds.Max.Y-ch)
	return image.Rect(left, top, left+cw, top+ch)
}

// ExtractTargetCrop decodes frameJPEG, extracts a cropSize x cropSize region
// centered around normalized (normX, normY) in 0..1000 coordinates, and
// encodes it as JPEG.
func ExtractTargetCrop(frameJPEG []byte, normX, normY, cropSize, quality int) ([]byte, error) {
	if len(frameJPEG) == 0 {
		return nil, errors.New("empty frame JPEG")
	}
	img, err := decodeJPEGChecked(frameJPEG)
	if err != nil {
		return nil, fmt.Errorf("decode frame jpeg: %w", err)
	}
	return ExtractTargetCropFromImage(img, normX, normY, cropSize, quality)
}

// ExtractTargetCropFromImage extracts a cropSize x cropSize region centered
// around normalized (normX, normY) in 0..1000 coordinates from an already
// decoded image and encodes it as JPEG.
func ExtractTargetCropFromImage(img image.Image, normX, normY, cropSize, quality int) ([]byte, error) {
	if img == nil {
		return nil, errors.New("nil image")
	}
	bounds := img.Bounds()
	if bounds.Empty() {
		return nil, errors.New("decoded frame has empty bounds")
	}

	rect := targetCropRect(bounds, normX, normY, cropSize)
	q := normalizeQuality(quality, defaultCropQuality)

	switch src := img.(type) {
	case *image.YCbCr:
		// Zero-copy sub-image: jpeg.Encode reads Y/Cb/Cr directly with no RGB conversion.
		return encodeJPEG(src.SubImage(rect), q)
	case subImager:
		return encodeJPEG(src.SubImage(rect), q)
	default:
		dst := getPooledRGBA(rect.Dx(), rect.Dy())
		defer putPooledRGBA(dst)
		for y := rect.Min.Y; y < rect.Max.Y; y++ {
			rowOff := (y - rect.Min.Y) * dst.Stride
			for x := rect.Min.X; x < rect.Max.X; x++ {
				r, g, b, _ := img.At(x, y).RGBA()
				off := rowOff + (x-rect.Min.X)*4
				dst.Pix[off] = uint8(r >> 8)
				dst.Pix[off+1] = uint8(g >> 8)
				dst.Pix[off+2] = uint8(b >> 8)
				dst.Pix[off+3] = 255
			}
		}
		return encodeJPEG(dst, q)
	}
}

// NormRect represents a normalized 0..1000 bounding rectangle on the desktop frame.
type NormRect struct {
	X0 int
	Y0 int
	X1 int
	Y1 int
}

// RemapCropCoordToGlobal maps local 0..1000 coordinates measured inside a crop
// covering bounds back to global 0..1000 desktop coordinates.
func RemapCropCoordToGlobal(localX, localY int, bounds NormRect) (int, int) {
	lx := max(0, min(1000, localX))
	ly := max(0, min(1000, localY))
	gx := bounds.X0 + int(math.Round(float64(lx)*float64(bounds.X1-bounds.X0)/1000.0))
	gy := bounds.Y0 + int(math.Round(float64(ly)*float64(bounds.Y1-bounds.Y0)/1000.0))
	return max(0, min(1000, gx)), max(0, min(1000, gy))
}

// ExtractROICropFromImage extracts a native-resolution cropSize x cropSize
// region centered around normalized (normX, normY) in 0..1000 coordinates from
// an already-decoded image, returning the JPEG bytes and the exact global
// normalized bounds covered by the crop. When drawReticle is true, a high-contrast
// crosshair is drawn at the exact (normX, normY) landing pixel so vision models
// can immediately see coordinate offset on missed clicks.
func ExtractROICropFromImage(
	img image.Image,
	normX, normY, cropSize, quality int,
	drawReticle bool,
) ([]byte, NormRect, error) {
	if img == nil {
		return nil, NormRect{}, errors.New("nil image")
	}
	bounds := img.Bounds()
	if bounds.Empty() {
		return nil, NormRect{}, errors.New("decoded frame has empty bounds")
	}
	w := bounds.Dx()
	h := bounds.Dy()
	rect := targetCropRect(bounds, normX, normY, cropSize)
	normBounds := NormRect{
		X0: max(0, min(1000, int(math.Round(float64(rect.Min.X-bounds.Min.X)*1000.0/float64(w))))),
		Y0: max(0, min(1000, int(math.Round(float64(rect.Min.Y-bounds.Min.Y)*1000.0/float64(h))))),
		X1: max(0, min(1000, int(math.Round(float64(rect.Max.X-bounds.Min.X)*1000.0/float64(w))))),
		Y1: max(0, min(1000, int(math.Round(float64(rect.Max.Y-bounds.Min.Y)*1000.0/float64(h))))),
	}
	q := normalizeQuality(quality, 80)

	if !drawReticle {
		switch src := img.(type) {
		case *image.YCbCr:
			b, err := encodeJPEG(src.SubImage(rect), q)
			return b, normBounds, err
		case subImager:
			b, err := encodeJPEG(src.SubImage(rect), q)
			return b, normBounds, err
		}
	}

	dst := getPooledRGBA(rect.Dx(), rect.Dy())
	defer putPooledRGBA(dst)
	for y := rect.Min.Y; y < rect.Max.Y; y++ {
		rowOff := (y - rect.Min.Y) * dst.Stride
		for x := rect.Min.X; x < rect.Max.X; x++ {
			r, g, b, _ := img.At(x, y).RGBA()
			off := rowOff + (x-rect.Min.X)*4
			dst.Pix[off] = uint8(r >> 8)
			dst.Pix[off+1] = uint8(g >> 8)
			dst.Pix[off+2] = uint8(b >> 8)
			dst.Pix[off+3] = 255
		}
	}

	if drawReticle {
		cx := bounds.Min.X + int(math.Round(float64(max(0, min(1000, normX)))*float64(w)/1000.0)) - rect.Min.X
		cy := bounds.Min.Y + int(math.Round(float64(max(0, min(1000, normY)))*float64(h)/1000.0)) - rect.Min.Y
		setPx := func(px, py int, r, g, b uint8) {
			if px < 0 || py < 0 || px >= dst.Rect.Dx() || py >= dst.Rect.Dy() {
				return
			}
			off := py*dst.Stride + px*4
			dst.Pix[off] = r
			dst.Pix[off+1] = g
			dst.Pix[off+2] = b
			dst.Pix[off+3] = 255
		}
		// White halo + vivid red crosshair (10px arms) visible on both dark & light UIs.
		for d := -10; d <= 10; d++ {
			setPx(cx+d, cy-1, 255, 255, 255)
			setPx(cx+d, cy+1, 255, 255, 255)
			setPx(cx-1, cy+d, 255, 255, 255)
			setPx(cx+1, cy+d, 255, 255, 255)
		}
		for d := -10; d <= 10; d++ {
			setPx(cx+d, cy, 239, 35, 60)
			setPx(cx, cy+d, 239, 35, 60)
		}
	}

	b, err := encodeJPEG(dst, q)
	return b, normBounds, err
}

// DownscaleJPEG shrinks frameJPEG to fit within maxW x maxH while preserving
// aspect ratio, using fast bilinear sampling.
func DownscaleJPEG(frameJPEG []byte, maxW, maxH, quality int) ([]byte, error) {
	if len(frameJPEG) == 0 {
		return nil, errors.New("empty frame JPEG")
	}
	img, err := decodeJPEGChecked(frameJPEG)
	if err != nil {
		return nil, fmt.Errorf("decode frame jpeg: %w", err)
	}
	return DownscaleImage(img, maxW, maxH, quality)
}

// DownscaleImage shrinks an already decoded image to fit within maxW x maxH
// while preserving aspect ratio, using direct plane bilinear sampling into
// pooled buffers, and encodes it as JPEG.
func DownscaleImage(img image.Image, maxW, maxH, quality int) ([]byte, error) {
	if img == nil {
		return nil, errors.New("nil image")
	}
	bounds := img.Bounds()
	srcW := bounds.Dx()
	srcH := bounds.Dy()
	if srcW <= 0 || srcH <= 0 {
		return nil, errors.New("decoded frame has empty bounds")
	}

	scale := 1.0
	if maxW > 0 && srcW > maxW {
		scale = min(scale, float64(maxW)/float64(srcW))
	}
	if maxH > 0 && srcH > maxH {
		scale = min(scale, float64(maxH)/float64(srcH))
	}

	q := normalizeQuality(quality, defaultJPEGQuality)
	if scale >= 1.0 {
		return encodeJPEG(img, q)
	}

	dstW := max(1, int(math.Round(float64(srcW)*scale)))
	dstH := max(1, int(math.Round(float64(srcH)*scale)))

	switch src := img.(type) {
	case *image.YCbCr:
		if srcCW, srcCH, ok := yCbCrPlaneDims(src); ok {
			p := getPooledYCbCr420(dstW, dstH)
			defer putPooledYCbCr(p)
			resizeYCbCrInto(&p.img, src, srcW, srcH, srcCW, srcCH)
			return encodeJPEG(&p.img, q)
		}
	case *image.Gray:
		if src.Stride >= srcW && len(src.Pix) >= (srcH-1)*src.Stride+srcW {
			dst := getPooledGray(dstW, dstH)
			defer putPooledGray(dst)
			sb := getXSamples(dstW)
			defer putXSamples(sb)
			buildXSamples(sb.s, srcW, dstW)
			resizePlaneBilinear(dst.Pix, dst.Stride, dstW, dstH, src.Pix, src.Stride, srcW, srcH, sb.s)
			return encodeJPEG(dst, q)
		}
		return nil, errors.New("invalid Gray image stride or pixel buffer")
	}

	dst := getPooledRGBA(dstW, dstH)
	defer putPooledRGBA(dst)
	if err := resizeBilinearInto(dst, img); err != nil {
		return nil, err
	}
	return encodeJPEG(dst, q)
}

func yCbCrPlaneDims(src *image.YCbCr) (cw, ch int, ok bool) {
	r := src.Rect
	if r.Min.X < 0 || r.Min.Y < 0 {
		return 0, 0, false
	}
	w, h := r.Dx(), r.Dy()
	if w <= 0 || h <= 0 {
		return 0, 0, false
	}
	switch src.SubsampleRatio {
	case image.YCbCrSubsampleRatio444:
		cw, ch = w, h
	case image.YCbCrSubsampleRatio422:
		cw, ch = (r.Max.X+1)/2-r.Min.X/2, h
	case image.YCbCrSubsampleRatio420:
		cw, ch = (r.Max.X+1)/2-r.Min.X/2, (r.Max.Y+1)/2-r.Min.Y/2
	case image.YCbCrSubsampleRatio440:
		cw, ch = w, (r.Max.Y+1)/2-r.Min.Y/2
	case image.YCbCrSubsampleRatio411:
		cw, ch = (r.Max.X+3)/4-r.Min.X/4, h
	case image.YCbCrSubsampleRatio410:
		cw, ch = (r.Max.X+3)/4-r.Min.X/4, (r.Max.Y+1)/2-r.Min.Y/2
	default:
		return 0, 0, false
	}
	if cw <= 0 || ch <= 0 {
		return 0, 0, false
	}
	if src.YStride < w || src.CStride < cw {
		return 0, 0, false
	}
	if len(src.Y) < (h-1)*src.YStride+w || len(src.Cb) < (ch-1)*src.CStride+cw || len(src.Cr) < (ch-1)*src.CStride+cw {
		return 0, 0, false
	}
	return cw, ch, true
}

func buildXSamples(dst []xSample, srcW, dstW int) {
	scaleX := float64(srcW) / float64(dstW)
	maxX := srcW - 1
	for dx := 0; dx < dstW; dx++ {
		sx := (float64(dx)+0.5)*scaleX - 0.5
		if sx <= 0 {
			dst[dx] = xSample{x0: 0, x1: 0, wx: 0}
			continue
		}
		if sx >= float64(maxX) {
			dst[dx] = xSample{x0: maxX, x1: maxX, wx: 0}
			continue
		}
		x0 := int(sx)
		wx := int32((sx-float64(x0))*bilinearOne + 0.5)
		dst[dx] = xSample{x0: x0, x1: x0 + 1, wx: wx}
	}
}

func ySampleCoords(dy int, scaleY float64, maxY int) (y0, y1 int, wy int32) {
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

func resizeYCbCrInto(dst, src *image.YCbCr, srcW, srcH, srcCW, srcCH int) {
	dstW := dst.Rect.Dx()
	dstH := dst.Rect.Dy()
	dstCW := (dstW + 1) / 2
	dstCH := (dstH + 1) / 2

	sb := getXSamples(dstW)
	defer putXSamples(sb)

	// Luma plane (Y).
	buildXSamples(sb.s, srcW, dstW)
	resizePlaneBilinear(dst.Y, dst.YStride, dstW, dstH, src.Y, src.YStride, srcW, srcH, sb.s)

	// Chroma planes (Cb + Cr) share coordinates and subsample dimensions.
	cSamples := sb.s[:dstCW]
	buildXSamples(cSamples, srcCW, dstCW)
	resizeDualPlaneBilinear(
		dst.Cb, dst.Cr, dst.CStride, dstCW, dstCH,
		src.Cb, src.Cr, src.CStride, srcCW, srcCH,
		cSamples,
	)
}

func resizePlaneBilinear(
	dst []byte,
	dstStride, dstW, dstH int,
	src []byte,
	srcStride, srcW, srcH int,
	samples []xSample,
) {
	scaleY := float64(srcH) / float64(dstH)
	maxY := srcH - 1
	for dy := 0; dy < dstH; dy++ {
		y0, y1, wy := ySampleCoords(dy, scaleY, maxY)
		r0 := src[y0*srcStride : y0*srcStride+srcW]
		r1 := src[y1*srcStride : y1*srcStride+srcW]
		drow := dst[dy*dstStride : dy*dstStride+dstW]
		for dx, s := range samples {
			p00 := int32(r0[s.x0])
			v0 := (p00 << bilinearShift) + (int32(r0[s.x1])-p00)*s.wx
			p01 := int32(r1[s.x0])
			v1 := (p01 << bilinearShift) + (int32(r1[s.x1])-p01)*s.wx
			drow[dx] = uint8(((v0 << bilinearShift) + (v1-v0)*wy + bilinearHalf) >> (2 * bilinearShift))
		}
	}
}

func resizeDualPlaneBilinear(
	dstA, dstB []byte, dstStride, dstW, dstH int,
	srcA, srcB []byte, srcStride, srcW, srcH int,
	samples []xSample,
) {
	scaleY := float64(srcH) / float64(dstH)
	maxY := srcH - 1
	for dy := 0; dy < dstH; dy++ {
		y0, y1, wy := ySampleCoords(dy, scaleY, maxY)
		a0 := srcA[y0*srcStride : y0*srcStride+srcW]
		a1 := srcA[y1*srcStride : y1*srcStride+srcW]
		b0 := srcB[y0*srcStride : y0*srcStride+srcW]
		b1 := srcB[y1*srcStride : y1*srcStride+srcW]
		da := dstA[dy*dstStride : dy*dstStride+dstW]
		db := dstB[dy*dstStride : dy*dstStride+dstW]
		for dx, s := range samples {
			x0, x1, wx := s.x0, s.x1, s.wx
			ap00 := int32(a0[x0])
			av0 := (ap00 << bilinearShift) + (int32(a0[x1])-ap00)*wx
			ap01 := int32(a1[x0])
			av1 := (ap01 << bilinearShift) + (int32(a1[x1])-ap01)*wx
			da[dx] = uint8(((av0 << bilinearShift) + (av1-av0)*wy + bilinearHalf) >> (2 * bilinearShift))

			bp00 := int32(b0[x0])
			bv0 := (bp00 << bilinearShift) + (int32(b0[x1])-bp00)*wx
			bp01 := int32(b1[x0])
			bv1 := (bp01 << bilinearShift) + (int32(b1[x1])-bp01)*wx
			db[dx] = uint8(((bv0 << bilinearShift) + (bv1-bv0)*wy + bilinearHalf) >> (2 * bilinearShift))
		}
	}
}

func resizeBilinearInto(dst *image.RGBA, img image.Image) error {
	bounds := img.Bounds()
	srcW := bounds.Dx()
	srcH := bounds.Dy()
	dstW := dst.Rect.Dx()
	dstH := dst.Rect.Dy()

	sb := getXSamples(dstW)
	defer putXSamples(sb)
	buildXSamples(sb.s, srcW, dstW)

	scaleY := float64(srcH) / float64(dstH)
	maxY := srcH - 1

	switch src := img.(type) {
	case *image.RGBA:
		if src.Stride < srcW*4 || len(src.Pix) < (srcH-1)*src.Stride+srcW*4 {
			return errors.New("invalid RGBA image stride or pixel buffer")
		}
		resizeRGBXInto(dst, src.Pix, src.Stride, srcW, srcH, sb.s)
		return nil
	case *image.NRGBA:
		if src.Stride < srcW*4 || len(src.Pix) < (srcH-1)*src.Stride+srcW*4 {
			return errors.New("invalid NRGBA image stride or pixel buffer")
		}
		resizeRGBXInto(dst, src.Pix, src.Stride, srcW, srcH, sb.s)
		return nil
	case *image.YCbCr:
		minX, minY := bounds.Min.X, bounds.Min.Y
		maxYOff := src.YOffset(bounds.Max.X-1, bounds.Max.Y-1)
		maxCOff := src.COffset(bounds.Max.X-1, bounds.Max.Y-1)
		if src.YStride < srcW || src.CStride <= 0 || maxYOff < 0 || maxYOff >= len(src.Y) || maxCOff < 0 ||
			maxCOff >= len(src.Cb) ||
			maxCOff >= len(src.Cr) {
			return errors.New("invalid YCbCr image stride or plane buffer")
		}
		for dy := 0; dy < dstH; dy++ {
			y0, y1, wy := ySampleCoords(dy, scaleY, maxY)
			sy0, sy1 := minY+y0, minY+y1
			drow := dst.Pix[dy*dst.Stride : dy*dst.Stride+dstW*4]
			for dx, s := range sb.s {
				sx0, sx1 := minX+s.x0, minX+s.x1
				r00, g00, b00 := color.YCbCrToRGB(
					src.Y[src.YOffset(sx0, sy0)],
					src.Cb[src.COffset(sx0, sy0)],
					src.Cr[src.COffset(sx0, sy0)],
				)
				r10, g10, b10 := color.YCbCrToRGB(
					src.Y[src.YOffset(sx1, sy0)],
					src.Cb[src.COffset(sx1, sy0)],
					src.Cr[src.COffset(sx1, sy0)],
				)
				r01, g01, b01 := color.YCbCrToRGB(
					src.Y[src.YOffset(sx0, sy1)],
					src.Cb[src.COffset(sx0, sy1)],
					src.Cr[src.COffset(sx0, sy1)],
				)
				r11, g11, b11 := color.YCbCrToRGB(
					src.Y[src.YOffset(sx1, sy1)],
					src.Cb[src.COffset(sx1, sy1)],
					src.Cr[src.COffset(sx1, sy1)],
				)
				off := dx * 4
				drow[off] = lerp2D(r00, r10, r01, r11, s.wx, wy)
				drow[off+1] = lerp2D(g00, g10, g01, g11, s.wx, wy)
				drow[off+2] = lerp2D(b00, b10, b01, b11, s.wx, wy)
				drow[off+3] = 255
			}
		}
		return nil
	}

	minX, minY := bounds.Min.X, bounds.Min.Y
	for dy := 0; dy < dstH; dy++ {
		y0, y1, wy := ySampleCoords(dy, scaleY, maxY)
		sy0, sy1 := minY+y0, minY+y1
		drow := dst.Pix[dy*dst.Stride : dy*dst.Stride+dstW*4]
		for dx, s := range sb.s {
			sx0, sx1 := minX+s.x0, minX+s.x1
			r00, g00, b00, _ := img.At(sx0, sy0).RGBA()
			r10, g10, b10, _ := img.At(sx1, sy0).RGBA()
			r01, g01, b01, _ := img.At(sx0, sy1).RGBA()
			r11, g11, b11, _ := img.At(sx1, sy1).RGBA()
			off := dx * 4
			drow[off] = lerp2D(uint8(r00>>8), uint8(r10>>8), uint8(r01>>8), uint8(r11>>8), s.wx, wy)
			drow[off+1] = lerp2D(uint8(g00>>8), uint8(g10>>8), uint8(g01>>8), uint8(g11>>8), s.wx, wy)
			drow[off+2] = lerp2D(uint8(b00>>8), uint8(b10>>8), uint8(b01>>8), uint8(b11>>8), s.wx, wy)
			drow[off+3] = 255
		}
	}
	return nil
}

func lerp2D(c00, c10, c01, c11 uint8, wx, wy int32) uint8 {
	p00 := int32(c00)
	v0 := (p00 << bilinearShift) + (int32(c10)-p00)*wx
	p01 := int32(c01)
	v1 := (p01 << bilinearShift) + (int32(c11)-p01)*wx
	return uint8(((v0 << bilinearShift) + (v1-v0)*wy + bilinearHalf) >> (2 * bilinearShift))
}

func resizeRGBXInto(dst *image.RGBA, srcPix []byte, srcStride, srcW, srcH int, samples []xSample) {
	dstW := dst.Rect.Dx()
	dstH := dst.Rect.Dy()
	scaleY := float64(srcH) / float64(dstH)
	maxY := srcH - 1
	rowBytes := srcW * 4
	for dy := 0; dy < dstH; dy++ {
		y0, y1, wy := ySampleCoords(dy, scaleY, maxY)
		r0 := srcPix[y0*srcStride : y0*srcStride+rowBytes]
		r1 := srcPix[y1*srcStride : y1*srcStride+rowBytes]
		drow := dst.Pix[dy*dst.Stride : dy*dst.Stride+dstW*4]
		for dx, s := range samples {
			o0, o1, wx := s.x0*4, s.x1*4, s.wx
			off := dx * 4
			drow[off] = lerp2D(r0[o0], r0[o1], r1[o0], r1[o1], wx, wy)
			drow[off+1] = lerp2D(r0[o0+1], r0[o1+1], r1[o0+1], r1[o1+1], wx, wy)
			drow[off+2] = lerp2D(r0[o0+2], r0[o1+2], r1[o0+2], r1[o1+2], wx, wy)
			drow[off+3] = 255
		}
	}
}

// CropDHash computes a 64-bit luminance+chroma perceptual hash (16 lowercase
// hex chars) for the target crop centered at normalized (normX, normY).
//
// Bit layout (64 bits):
//   - bits  0..39 (40 bits): horizontal luminance gradient on a 9x5 grid (Y[r,c] > Y[r,c+1])
//   - bits 40..47 ( 8 bits): coarse luminance level on a 4x2 grid (Y > 128)
//   - bits 48..55 ( 8 bits): Cr red-green chroma on a 4x2 grid (Cr > 128)
//   - bits 56..63 ( 8 bits): Cb blue-yellow chroma on a 4x2 grid (Cb > 128)
func CropDHash(frameJPEG []byte, normX, normY, cropSize int) (string, error) {
	h, err := CropDHashUint64(frameJPEG, normX, normY, cropSize)
	if err != nil {
		return "", err
	}
	return formatHash64(h), nil
}

// CropDHashUint64 computes the 64-bit luminance+chroma perceptual hash as a
// uint64 for the target crop centered at normalized (normX, normY).
func CropDHashUint64(frameJPEG []byte, normX, normY, cropSize int) (uint64, error) {
	if len(frameJPEG) == 0 {
		return 0, errors.New("empty frame JPEG")
	}
	img, err := decodeJPEGChecked(frameJPEG)
	if err != nil {
		return 0, fmt.Errorf("decode frame jpeg: %w", err)
	}
	return CropDHashUint64FromImage(img, normX, normY, cropSize)
}

// CropDHashFromImage computes the 64-bit luminance+chroma target crop hash from
// an already decoded image using direct plane readers.
func CropDHashFromImage(img image.Image, normX, normY, cropSize int) (string, error) {
	h, err := CropDHashUint64FromImage(img, normX, normY, cropSize)
	if err != nil {
		return "", err
	}
	return formatHash64(h), nil
}

// CropDHashUint64FromImage computes the 64-bit luminance+chroma target crop
// hash as a uint64 from an already decoded image using direct plane readers.
func CropDHashUint64FromImage(img image.Image, normX, normY, cropSize int) (uint64, error) {
	if img == nil {
		return 0, errors.New("nil image")
	}
	bounds := img.Bounds()
	if bounds.Empty() {
		return 0, errors.New("decoded frame has empty bounds")
	}
	return cropDHashUint64Rect(img, targetCropRect(bounds, normX, normY, cropSize)), nil
}

func cropDHashUint64Rect(img image.Image, rect image.Rectangle) uint64 {
	switch src := img.(type) {
	case *image.YCbCr:
		return cropDHashYCbCr(src, rect)
	case *image.RGBA:
		return cropDHashRGBX(src.Pix, src.Stride, src.Rect.Min.X, src.Rect.Min.Y, rect)
	case *image.NRGBA:
		return cropDHashRGBX(src.Pix, src.Stride, src.Rect.Min.X, src.Rect.Min.Y, rect)
	case *image.Gray:
		return cropDHashGray(src, rect)
	default:
		return cropDHashGeneric(img, rect)
	}
}

func cellSpan(minVal, maxVal, total, gridN, idx int) (lo, hi, step int) {
	lo = minVal + (idx*total)/gridN
	hi = minVal + ((idx+1)*total)/gridN
	if hi <= lo {
		hi = min(maxVal, lo+1)
	}
	step = max(1, (hi-lo)/4)
	return lo, hi, step
}

func cropDHashYCbCr(src *image.YCbCr, rect image.Rectangle) uint64 {
	w := rect.Dx()
	h := rect.Dy()
	yPlane := src.Y
	cbPlane := src.Cb
	crPlane := src.Cr
	yStride := src.YStride
	minX := src.Rect.Min.X
	minY := src.Rect.Min.Y

	var hash uint64
	var bit uint
	// 9x5 horizontal luminance gradient (reads only Y plane).
	for r := 0; r < 5; r++ {
		y0, y1, stepY := cellSpan(rect.Min.Y, rect.Max.Y, h, 5, r)
		var prev uint8
		for c := 0; c < 9; c++ {
			x0, x1, stepX := cellSpan(rect.Min.X, rect.Max.X, w, 9, c)
			var sumY, count uint64
			for y := y0; y < y1; y += stepY {
				row := yPlane[(y-minY)*yStride:]
				for x := x0; x < x1; x += stepX {
					sumY += uint64(row[x-minX])
					count++
				}
			}
			var curr uint8
			if count == 0 {
				curr = yPlane[src.YOffset(clampInt(x0, rect.Min.X, rect.Max.X-1), clampInt(y0, rect.Min.Y, rect.Max.Y-1))]
			} else {
				curr = uint8(sumY / count)
			}
			if c > 0 {
				if prev > curr {
					hash |= 1 << bit
				}
				bit++
			}
			prev = curr
		}
	}

	// Coarse 4x2 luminance + chroma bits catch uniform-color or dark/light target flips.
	cStride := src.CStride
	subRatio := src.SubsampleRatio
	var coarseIdx uint
	for r := 0; r < 2; r++ {
		y0, y1, stepY := cellSpan(rect.Min.Y, rect.Max.Y, h, 2, r)
		for c := 0; c < 4; c++ {
			x0, x1, stepX := cellSpan(rect.Min.X, rect.Max.X, w, 4, c)
			var sumY, sumCb, sumCr, count uint64
			switch subRatio {
			case image.YCbCrSubsampleRatio420:
				for y := y0; y < y1; y += stepY {
					yRow := yPlane[(y-minY)*yStride:]
					cRowBase := (y/2 - minY/2) * cStride
					for x := x0; x < x1; x += stepX {
						ci := cRowBase + (x/2 - minX/2)
						sumY += uint64(yRow[x-minX])
						sumCb += uint64(cbPlane[ci])
						sumCr += uint64(crPlane[ci])
						count++
					}
				}
			case image.YCbCrSubsampleRatio422:
				for y := y0; y < y1; y += stepY {
					yRow := yPlane[(y-minY)*yStride:]
					cRowBase := (y - minY) * cStride
					for x := x0; x < x1; x += stepX {
						ci := cRowBase + (x/2 - minX/2)
						sumY += uint64(yRow[x-minX])
						sumCb += uint64(cbPlane[ci])
						sumCr += uint64(crPlane[ci])
						count++
					}
				}
			case image.YCbCrSubsampleRatio444:
				for y := y0; y < y1; y += stepY {
					yRow := yPlane[(y-minY)*yStride:]
					cRowBase := (y - minY) * cStride
					for x := x0; x < x1; x += stepX {
						ci := cRowBase + (x - minX)
						sumY += uint64(yRow[x-minX])
						sumCb += uint64(cbPlane[ci])
						sumCr += uint64(crPlane[ci])
						count++
					}
				}
			default:
				for y := y0; y < y1; y += stepY {
					yRow := yPlane[(y-minY)*yStride:]
					for x := x0; x < x1; x += stepX {
						ci := src.COffset(x, y)
						sumY += uint64(yRow[x-minX])
						sumCb += uint64(cbPlane[ci])
						sumCr += uint64(crPlane[ci])
						count++
					}
				}
			}
			var yv, cb, cr uint8
			if count == 0 {
				cx := clampInt(x0, rect.Min.X, rect.Max.X-1)
				cy := clampInt(y0, rect.Min.Y, rect.Max.Y-1)
				yv = yPlane[src.YOffset(cx, cy)]
				ci := src.COffset(cx, cy)
				cb = cbPlane[ci]
				cr = crPlane[ci]
			} else {
				yv = uint8(sumY / count)
				cb = uint8(sumCb / count)
				cr = uint8(sumCr / count)
			}
			if yv > 128 {
				hash |= 1 << (40 + coarseIdx)
			}
			if cr > 128 {
				hash |= 1 << (48 + coarseIdx)
			}
			if cb > 128 {
				hash |= 1 << (56 + coarseIdx)
			}
			coarseIdx++
		}
	}
	return hash
}

func cropDHashRGBX(pix []byte, stride, minX, minY int, rect image.Rectangle) uint64 {
	w := rect.Dx()
	h := rect.Dy()

	var hash uint64
	var bit uint
	for r := 0; r < 5; r++ {
		y0, y1, stepY := cellSpan(rect.Min.Y, rect.Max.Y, h, 5, r)
		var prev uint8
		for c := 0; c < 9; c++ {
			x0, x1, stepX := cellSpan(rect.Min.X, rect.Max.X, w, 9, c)
			var sumY, count uint64
			for y := y0; y < y1; y += stepY {
				row := pix[(y-minY)*stride:]
				for x := x0; x < x1; x += stepX {
					off := (x - minX) * 4
					yv, _, _ := color.RGBToYCbCr(row[off], row[off+1], row[off+2])
					sumY += uint64(yv)
					count++
				}
			}
			var curr uint8
			if count == 0 {
				off := (clampInt(y0, rect.Min.Y, rect.Max.Y-1)-minY)*stride + (clampInt(x0, rect.Min.X, rect.Max.X-1)-minX)*4
				curr, _, _ = color.RGBToYCbCr(pix[off], pix[off+1], pix[off+2])
			} else {
				curr = uint8(sumY / count)
			}
			if c > 0 {
				if prev > curr {
					hash |= 1 << bit
				}
				bit++
			}
			prev = curr
		}
	}

	var coarseIdx uint
	for r := 0; r < 2; r++ {
		y0, y1, stepY := cellSpan(rect.Min.Y, rect.Max.Y, h, 2, r)
		for c := 0; c < 4; c++ {
			x0, x1, stepX := cellSpan(rect.Min.X, rect.Max.X, w, 4, c)
			var sumY, sumCb, sumCr, count uint64
			for y := y0; y < y1; y += stepY {
				row := pix[(y-minY)*stride:]
				for x := x0; x < x1; x += stepX {
					off := (x - minX) * 4
					yv, cb, cr := color.RGBToYCbCr(row[off], row[off+1], row[off+2])
					sumY += uint64(yv)
					sumCb += uint64(cb)
					sumCr += uint64(cr)
					count++
				}
			}
			var yv, cb, cr uint8
			if count == 0 {
				off := (clampInt(y0, rect.Min.Y, rect.Max.Y-1)-minY)*stride + (clampInt(x0, rect.Min.X, rect.Max.X-1)-minX)*4
				yv, cb, cr = color.RGBToYCbCr(pix[off], pix[off+1], pix[off+2])
			} else {
				yv = uint8(sumY / count)
				cb = uint8(sumCb / count)
				cr = uint8(sumCr / count)
			}
			if yv > 128 {
				hash |= 1 << (40 + coarseIdx)
			}
			if cr > 128 {
				hash |= 1 << (48 + coarseIdx)
			}
			if cb > 128 {
				hash |= 1 << (56 + coarseIdx)
			}
			coarseIdx++
		}
	}
	return hash
}

func cropDHashGray(src *image.Gray, rect image.Rectangle) uint64 {
	w := rect.Dx()
	h := rect.Dy()
	pix := src.Pix
	stride := src.Stride
	minX := src.Rect.Min.X
	minY := src.Rect.Min.Y

	var hash uint64
	var bit uint
	for r := 0; r < 5; r++ {
		y0, y1, stepY := cellSpan(rect.Min.Y, rect.Max.Y, h, 5, r)
		var prev uint8
		for c := 0; c < 9; c++ {
			x0, x1, stepX := cellSpan(rect.Min.X, rect.Max.X, w, 9, c)
			var sumY, count uint64
			for y := y0; y < y1; y += stepY {
				row := pix[(y-minY)*stride:]
				for x := x0; x < x1; x += stepX {
					sumY += uint64(row[x-minX])
					count++
				}
			}
			var curr uint8
			if count == 0 {
				curr = pix[src.PixOffset(clampInt(x0, rect.Min.X, rect.Max.X-1), clampInt(y0, rect.Min.Y, rect.Max.Y-1))]
			} else {
				curr = uint8(sumY / count)
			}
			if c > 0 {
				if prev > curr {
					hash |= 1 << bit
				}
				bit++
			}
			prev = curr
		}
	}

	// Gray has Cb=128, Cr=128 so only coarse luminance bits 40..47 can be set.
	var coarseIdx uint
	for r := 0; r < 2; r++ {
		y0, y1, stepY := cellSpan(rect.Min.Y, rect.Max.Y, h, 2, r)
		for c := 0; c < 4; c++ {
			x0, x1, stepX := cellSpan(rect.Min.X, rect.Max.X, w, 4, c)
			var sumY, count uint64
			for y := y0; y < y1; y += stepY {
				row := pix[(y-minY)*stride:]
				for x := x0; x < x1; x += stepX {
					sumY += uint64(row[x-minX])
					count++
				}
			}
			var yv uint8
			if count == 0 {
				yv = pix[src.PixOffset(clampInt(x0, rect.Min.X, rect.Max.X-1), clampInt(y0, rect.Min.Y, rect.Max.Y-1))]
			} else {
				yv = uint8(sumY / count)
			}
			if yv > 128 {
				hash |= 1 << (40 + coarseIdx)
			}
			coarseIdx++
		}
	}
	return hash
}

func cropDHashGeneric(img image.Image, rect image.Rectangle) uint64 {
	w := rect.Dx()
	h := rect.Dy()

	var hash uint64
	var bit uint
	for r := 0; r < 5; r++ {
		y0, y1, stepY := cellSpan(rect.Min.Y, rect.Max.Y, h, 5, r)
		var prev uint8
		for c := 0; c < 9; c++ {
			x0, x1, stepX := cellSpan(rect.Min.X, rect.Max.X, w, 9, c)
			var sumY, count uint64
			for y := y0; y < y1; y += stepY {
				for x := x0; x < x1; x += stepX {
					rv, gv, bv, _ := img.At(x, y).RGBA()
					yv, _, _ := color.RGBToYCbCr(uint8(rv>>8), uint8(gv>>8), uint8(bv>>8))
					sumY += uint64(yv)
					count++
				}
			}
			var curr uint8
			if count == 0 {
				rv, gv, bv, _ := img.At(clampInt(x0, rect.Min.X, rect.Max.X-1), clampInt(y0, rect.Min.Y, rect.Max.Y-1)).
					RGBA()
				curr, _, _ = color.RGBToYCbCr(uint8(rv>>8), uint8(gv>>8), uint8(bv>>8))
			} else {
				curr = uint8(sumY / count)
			}
			if c > 0 {
				if prev > curr {
					hash |= 1 << bit
				}
				bit++
			}
			prev = curr
		}
	}

	var coarseIdx uint
	for r := 0; r < 2; r++ {
		y0, y1, stepY := cellSpan(rect.Min.Y, rect.Max.Y, h, 2, r)
		for c := 0; c < 4; c++ {
			x0, x1, stepX := cellSpan(rect.Min.X, rect.Max.X, w, 4, c)
			var sumY, sumCb, sumCr, count uint64
			for y := y0; y < y1; y += stepY {
				for x := x0; x < x1; x += stepX {
					rv, gv, bv, _ := img.At(x, y).RGBA()
					yv, cb, cr := color.RGBToYCbCr(uint8(rv>>8), uint8(gv>>8), uint8(bv>>8))
					sumY += uint64(yv)
					sumCb += uint64(cb)
					sumCr += uint64(cr)
					count++
				}
			}
			var yv, cb, cr uint8
			if count == 0 {
				rv, gv, bv, _ := img.At(clampInt(x0, rect.Min.X, rect.Max.X-1), clampInt(y0, rect.Min.Y, rect.Max.Y-1)).
					RGBA()
				yv, cb, cr = color.RGBToYCbCr(uint8(rv>>8), uint8(gv>>8), uint8(bv>>8))
			} else {
				yv = uint8(sumY / count)
				cb = uint8(sumCb / count)
				cr = uint8(sumCr / count)
			}
			if yv > 128 {
				hash |= 1 << (40 + coarseIdx)
			}
			if cr > 128 {
				hash |= 1 << (48 + coarseIdx)
			}
			if cb > 128 {
				hash |= 1 << (56 + coarseIdx)
			}
			coarseIdx++
		}
	}
	return hash
}

// HammingDistance returns the bitwise Hamming distance between two 16-char hex
// 64-bit hashes, or -1 if either hash is malformed.
func HammingDistance(h1, h2 string) int {
	s1 := strings.TrimSpace(h1)
	s2 := strings.TrimSpace(h2)
	if len(s1) != 16 || len(s2) != 16 {
		return -1
	}
	v1, err1 := strconv.ParseUint(s1, 16, 64)
	v2, err2 := strconv.ParseUint(s2, 16, 64)
	if err1 != nil || err2 != nil {
		return -1
	}
	return bits.OnesCount64(v1 ^ v2)
}

// FrameDiffHash computes an ultra-fast 64-bit 9x8 grayscale dHash over the full
// frame for static frame diff-gating.
func FrameDiffHash(frameJPEG []byte) (uint64, error) {
	if len(frameJPEG) == 0 {
		return 0, errors.New("empty frame JPEG")
	}
	img, err := decodeJPEGChecked(frameJPEG)
	if err != nil {
		return 0, fmt.Errorf("decode frame jpeg: %w", err)
	}
	return FrameDiffHashFromImage(img)
}

// FrameDiffHashFromImage computes a 64-bit 9x8 grayscale dHash over an already
// decoded image using direct luma plane access.
func FrameDiffHashFromImage(img image.Image) (uint64, error) {
	if img == nil {
		return 0, errors.New("nil image")
	}
	bounds := img.Bounds()
	if bounds.Empty() {
		return 0, errors.New("decoded frame has empty bounds")
	}
	return frameDiffHashRect(img, bounds), nil
}

func frameDiffHashRect(img image.Image, rect image.Rectangle) uint64 {
	w := rect.Dx()
	h := rect.Dy()
	minX, minY := rect.Min.X, rect.Min.Y
	maxX, maxY := rect.Max.X-1, rect.Max.Y-1

	var xs [9]int
	for c := 0; c < 9; c++ {
		sx := minX + ((2*c+1)*w)/18
		if sx > maxX {
			sx = maxX
		}
		xs[c] = sx
	}
	var ys [8]int
	for r := 0; r < 8; r++ {
		sy := minY + ((2*r+1)*h)/16
		if sy > maxY {
			sy = maxY
		}
		ys[r] = sy
	}

	var hash uint64
	var bit uint
	switch src := img.(type) {
	case *image.YCbCr:
		yPlane := src.Y
		yStride := src.YStride
		baseX, baseY := src.Rect.Min.X, src.Rect.Min.Y
		for r := 0; r < 8; r++ {
			row := yPlane[(ys[r]-baseY)*yStride:]
			prev := row[xs[0]-baseX]
			for c := 1; c < 9; c++ {
				curr := row[xs[c]-baseX]
				if prev > curr {
					hash |= 1 << bit
				}
				prev = curr
				bit++
			}
		}
	case *image.Gray:
		pix := src.Pix
		stride := src.Stride
		baseX, baseY := src.Rect.Min.X, src.Rect.Min.Y
		for r := 0; r < 8; r++ {
			row := pix[(ys[r]-baseY)*stride:]
			prev := row[xs[0]-baseX]
			for c := 1; c < 9; c++ {
				curr := row[xs[c]-baseX]
				if prev > curr {
					hash |= 1 << bit
				}
				prev = curr
				bit++
			}
		}
	case *image.RGBA:
		hash = frameDiffHashRGBX(src.Pix, src.Stride, src.Rect.Min.X, src.Rect.Min.Y, &xs, &ys)
	case *image.NRGBA:
		hash = frameDiffHashRGBX(src.Pix, src.Stride, src.Rect.Min.X, src.Rect.Min.Y, &xs, &ys)
	default:
		for r := 0; r < 8; r++ {
			sy := ys[r]
			pr, pg, pb, _ := img.At(xs[0], sy).RGBA()
			prev, _, _ := color.RGBToYCbCr(uint8(pr>>8), uint8(pg>>8), uint8(pb>>8))
			for c := 1; c < 9; c++ {
				cr, cg, cb, _ := img.At(xs[c], sy).RGBA()
				curr, _, _ := color.RGBToYCbCr(uint8(cr>>8), uint8(cg>>8), uint8(cb>>8))
				if prev > curr {
					hash |= 1 << bit
				}
				prev = curr
				bit++
			}
		}
	}
	return hash
}

func frameDiffHashRGBX(pix []byte, stride, minX, minY int, xs *[9]int, ys *[8]int) uint64 {
	var hash uint64
	var bit uint
	for r := 0; r < 8; r++ {
		row := pix[(ys[r]-minY)*stride:]
		off0 := (xs[0] - minX) * 4
		prev, _, _ := color.RGBToYCbCr(row[off0], row[off0+1], row[off0+2])
		for c := 1; c < 9; c++ {
			off := (xs[c] - minX) * 4
			curr, _, _ := color.RGBToYCbCr(row[off], row[off+1], row[off+2])
			if prev > curr {
				hash |= 1 << bit
			}
			prev = curr
			bit++
		}
	}
	return hash
}

const (
	// BlockLumaCols and BlockLumaRows define the 32x20 block-mean luma grid
	// used alongside FrameDiffHash to catch localized dialogs, toasts, and
	// inline errors while ignoring single-cell cursor/caret blinks.
	BlockLumaCols = 32
	BlockLumaRows = 20

	blockLumaDiffThreshold = 14
	blockLumaMinCells      = 3
)

// BlockLumaSignature stores per-cell mean luminance (0..255) over a 32x20 grid.
type BlockLumaSignature [BlockLumaCols * BlockLumaRows]uint8

func blockLumaSpans(minVal, maxVal, total, gridN int, lo, hi, step []int) {
	for i := 0; i < gridN; i++ {
		a := minVal + (i*total)/gridN
		b := minVal + ((i+1)*total)/gridN
		if a >= maxVal {
			a = maxVal - 1
		}
		if b <= a {
			b = a + 1
		}
		lo[i] = a
		hi[i] = b
		s := (b - a) / 8
		if s < 1 {
			s = 1
		}
		step[i] = s
	}
}

// BlockLumaSignatureFromImage computes a 32x20 block-mean luma signature
// directly over an already-decoded image with zero heap allocations.
func BlockLumaSignatureFromImage(img image.Image) BlockLumaSignature {
	var sig BlockLumaSignature
	if img == nil {
		return sig
	}
	bounds := img.Bounds()
	w := bounds.Dx()
	h := bounds.Dy()
	if w <= 0 || h <= 0 {
		return sig
	}
	minX, minY := bounds.Min.X, bounds.Min.Y

	var xLo, xHi, xStep [BlockLumaCols]int
	var yLo, yHi, yStep [BlockLumaRows]int
	blockLumaSpans(minX, bounds.Max.X, w, BlockLumaCols, xLo[:], xHi[:], xStep[:])
	blockLumaSpans(minY, bounds.Max.Y, h, BlockLumaRows, yLo[:], yHi[:], yStep[:])

	switch src := img.(type) {
	case *image.YCbCr:
		yPlane := src.Y
		yStride := src.YStride
		baseX := src.Rect.Min.X
		baseY := src.Rect.Min.Y
		for r := 0; r < BlockLumaRows; r++ {
			y0, y1, sy := yLo[r], yHi[r], yStep[r]
			rowIdx := r * BlockLumaCols
			for c := 0; c < BlockLumaCols; c++ {
				x0, x1, sx := xLo[c], xHi[c], xStep[c]
				var sum, count uint64
				for y := y0; y < y1; y += sy {
					row := yPlane[(y-baseY)*yStride:]
					for x := x0; x < x1; x += sx {
						sum += uint64(row[x-baseX])
						count++
					}
				}
				sig[rowIdx+c] = uint8(sum / count)
			}
		}
	case *image.Gray:
		pix := src.Pix
		stride := src.Stride
		baseX := src.Rect.Min.X
		baseY := src.Rect.Min.Y
		for r := 0; r < BlockLumaRows; r++ {
			y0, y1, sy := yLo[r], yHi[r], yStep[r]
			rowIdx := r * BlockLumaCols
			for c := 0; c < BlockLumaCols; c++ {
				x0, x1, sx := xLo[c], xHi[c], xStep[c]
				var sum, count uint64
				for y := y0; y < y1; y += sy {
					row := pix[(y-baseY)*stride:]
					for x := x0; x < x1; x += sx {
						sum += uint64(row[x-baseX])
						count++
					}
				}
				sig[rowIdx+c] = uint8(sum / count)
			}
		}
	case *image.RGBA:
		blockLumaRGBX(&sig, src.Pix, src.Stride, src.Rect.Min.X, src.Rect.Min.Y, &xLo, &xHi, &xStep, &yLo, &yHi, &yStep)
	case *image.NRGBA:
		blockLumaRGBX(&sig, src.Pix, src.Stride, src.Rect.Min.X, src.Rect.Min.Y, &xLo, &xHi, &xStep, &yLo, &yHi, &yStep)
	default:
		for r := 0; r < BlockLumaRows; r++ {
			y0, y1, sy := yLo[r], yHi[r], yStep[r]
			rowIdx := r * BlockLumaCols
			for c := 0; c < BlockLumaCols; c++ {
				x0, x1, sx := xLo[c], xHi[c], xStep[c]
				var sum, count uint64
				for y := y0; y < y1; y += sy {
					for x := x0; x < x1; x += sx {
						rv, gv, bv, _ := img.At(x, y).RGBA()
						yv, _, _ := color.RGBToYCbCr(uint8(rv>>8), uint8(gv>>8), uint8(bv>>8))
						sum += uint64(yv)
						count++
					}
				}
				sig[rowIdx+c] = uint8(sum / count)
			}
		}
	}
	return sig
}

func blockLumaRGBX(
	sig *BlockLumaSignature,
	pix []byte,
	stride, baseX, baseY int,
	xLo, xHi, xStep *[BlockLumaCols]int,
	yLo, yHi, yStep *[BlockLumaRows]int,
) {
	for r := 0; r < BlockLumaRows; r++ {
		y0, y1, sy := yLo[r], yHi[r], yStep[r]
		rowIdx := r * BlockLumaCols
		for c := 0; c < BlockLumaCols; c++ {
			x0, x1, sx := xLo[c], xHi[c], xStep[c]
			var sum, count uint64
			for y := y0; y < y1; y += sy {
				row := pix[(y-baseY)*stride:]
				for x := x0; x < x1; x += sx {
					off := (x - baseX) * 4
					yv, _, _ := color.RGBToYCbCr(row[off], row[off+1], row[off+2])
					sum += uint64(yv)
					count++
				}
			}
			sig[rowIdx+c] = uint8(sum / count)
		}
	}
}

// BlockLumaSignatureFromJPEG decodes jpegBytes and returns its 32x20
// block-mean luma signature.
func BlockLumaSignatureFromJPEG(jpegBytes []byte) (BlockLumaSignature, error) {
	if len(jpegBytes) == 0 {
		return BlockLumaSignature{}, errors.New("empty frame JPEG")
	}
	img, err := decodeJPEGChecked(jpegBytes)
	if err != nil {
		return BlockLumaSignature{}, fmt.Errorf("decode frame jpeg: %w", err)
	}
	return BlockLumaSignatureFromImage(img), nil
}

// BlockLumaChanged counts 32x20 cells whose mean luma shifted by >= 14 and
// reports adjacentChanged=true when >= 3 changed cells include at least one
// 4-neighbor adjacent pair (filtering 1-cell cursor/caret blinks).
func BlockLumaChanged(a, b BlockLumaSignature) (changedCells int, adjacentChanged bool) {
	var mask [BlockLumaCols * BlockLumaRows]bool
	hasAdj := false
	for r := 0; r < BlockLumaRows; r++ {
		rowOff := r * BlockLumaCols
		for c := 0; c < BlockLumaCols; c++ {
			idx := rowOff + c
			d := int(a[idx]) - int(b[idx])
			if d < 0 {
				d = -d
			}
			if d >= blockLumaDiffThreshold {
				mask[idx] = true
				changedCells++
				if !hasAdj {
					if c > 0 && mask[idx-1] {
						hasAdj = true
					} else if r > 0 && mask[idx-BlockLumaCols] {
						hasAdj = true
					}
				}
			}
		}
	}
	adjacentChanged = changedCells >= blockLumaMinCells && hasAdj
	return changedCells, adjacentChanged
}
