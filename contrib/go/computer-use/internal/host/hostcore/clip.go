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
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/color/palette"
	"image/gif"
	"image/jpeg"
	"image/png"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/adk-recipes/contrib/go/computer-use/internal/protocol"
)

const (
	maxRecordingWidth    = 640
	defaultGIFDelayCs    = 20 // 200ms (~5 fps)
	maxInlinePNGThumbLen = 200 * 1024
	minRecordingSeconds  = 1.0
	maxRecordingSeconds  = 5.0
	defaultRecordingSec  = 2.0
)

var (
	clipSeq atomic.Uint64

	plan9LUTOnce sync.Once
	plan9LUT     [32 * 32 * 32]uint8
)

// ClipSpec describes a normalized capture_clip request parsed from ActionCommand.Args.
type ClipSpec struct {
	Kind      string // "screenshot" | "region" | "recording"
	X         int
	Y         int
	W         int
	H         int
	DurationS float64 // Clamped to [1, 5] seconds for recording.
}

// ParseCaptureClipSpec normalizes capture_clip arguments across all hosts.
func ParseCaptureClipSpec(args map[string]any) (ClipSpec, error) {
	spec := ClipSpec{}
	if args != nil {
		if k, ok := args["kind"].(string); ok {
			spec.Kind = strings.ToLower(strings.TrimSpace(k))
		}
		spec.X, _ = clipArgInt(args, "x")
		spec.Y, _ = clipArgInt(args, "y")
		spec.W, _ = clipArgInt(args, "w")
		spec.H, _ = clipArgInt(args, "h")

		if ds, ok := clipArgFloat(args, "duration_s"); ok && ds > 0 {
			spec.DurationS = ds
		} else if dms, ok := clipArgFloat(args, "duration_ms"); ok && dms > 0 {
			spec.DurationS = dms / 1000.0
		}
	}

	if spec.Kind == "" {
		switch {
		case spec.DurationS > 0:
			spec.Kind = "recording"
		case spec.W > 0 && spec.H > 0:
			spec.Kind = "region"
		default:
			spec.Kind = "screenshot"
		}
	}

	switch spec.Kind {
	case "screenshot":
		spec.X, spec.Y, spec.W, spec.H = 0, 0, 0, 0
	case "region":
		spec.X = clampInt(spec.X, 0, protocol.CoordMax)
		spec.Y = clampInt(spec.Y, 0, protocol.CoordMax)
		spec.W = clampInt(spec.W, 0, protocol.CoordMax)
		spec.H = clampInt(spec.H, 0, protocol.CoordMax)
	case "recording":
		if spec.DurationS <= 0 {
			spec.DurationS = defaultRecordingSec
		}
		if spec.DurationS < minRecordingSeconds {
			spec.DurationS = minRecordingSeconds
		}
		if spec.DurationS > maxRecordingSeconds {
			spec.DurationS = maxRecordingSeconds
		}
	default:
		return ClipSpec{}, fmt.Errorf(
			"unsupported capture_clip kind %q (want screenshot, region, or recording)",
			spec.Kind,
		)
	}
	return spec, nil
}

// ClipOutputDir returns ~/Desktop if it exists as a directory, otherwise a
// private 0700 directory under $XDG_RUNTIME_DIR, ~/.cache, or os.TempDir().
func ClipOutputDir() string {
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		desktop := filepath.Join(home, "Desktop")
		if info, statErr := os.Stat(desktop); statErr == nil && info.IsDir() {
			return desktop
		}
	}
	if xdg := strings.TrimSpace(os.Getenv("XDG_RUNTIME_DIR")); xdg != "" {
		dir := filepath.Join(xdg, "adk-computer-use", "clips")
		if err := os.MkdirAll(dir, 0o700); err == nil {
			_ = os.Chmod(filepath.Dir(dir), 0o700)
			_ = os.Chmod(dir, 0o700)
			return dir
		}
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		dir := filepath.Join(home, ".cache", "adk-computer-use", "clips")
		if err := os.MkdirAll(dir, 0o700); err == nil {
			_ = os.Chmod(filepath.Dir(dir), 0o700)
			_ = os.Chmod(dir, 0o700)
			return dir
		}
	}
	dirName := fmt.Sprintf("adk-computer-use-clips-%d", os.Getuid())
	fallback := filepath.Join(os.TempDir(), dirName)
	_ = os.MkdirAll(fallback, 0o700)
	_ = os.Chmod(fallback, 0o700)
	return fallback
}

func writeExclusive0600(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(path)
		return err
	}
	return nil
}

func clipTimestamp() string {
	seq := clipSeq.Add(1) % 1000
	return fmt.Sprintf("%s-%03d", time.Now().UTC().Format("20060102-150405"), seq)
}

// SaveRegionPNG decodes frameJPEG, crops either the full frame (if normW<=0 ||
// normH<=0) or the normalized 0..1000 region, writes a crisp PNG to
// adk-computer-use-clip-<timestamp>.png inside outDir, and returns the saved file path,
// a base64-encoded PNG thumbnail, and the cropped PNG dimensions.
func SaveRegionPNG(
	frameJPEG []byte,
	normX, normY, normW, normH int,
	outDir string,
) (path string, pngB64 string, w, h int, err error) {
	if len(frameJPEG) == 0 {
		return "", "", 0, 0, errors.New("empty frame JPEG for capture_clip")
	}
	img, err := jpeg.Decode(bytes.NewReader(frameJPEG))
	if err != nil {
		return "", "", 0, 0, fmt.Errorf("decode clip jpeg: %w", err)
	}
	bounds := img.Bounds()
	srcW, srcH := bounds.Dx(), bounds.Dy()
	if srcW <= 0 || srcH <= 0 {
		return "", "", 0, 0, errors.New("decoded clip frame has empty bounds")
	}

	cropRect := bounds
	if normW > 0 && normH > 0 {
		nx := clampInt(normX, 0, protocol.CoordMax)
		ny := clampInt(normY, 0, protocol.CoordMax)
		nw := clampInt(normW, 1, protocol.CoordMax)
		nh := clampInt(normH, 1, protocol.CoordMax)

		x0 := bounds.Min.X + int(math.Round(float64(nx)/float64(protocol.CoordMax)*float64(srcW)))
		y0 := bounds.Min.Y + int(math.Round(float64(ny)/float64(protocol.CoordMax)*float64(srcH)))
		cw := max(1, int(math.Round(float64(nw)/float64(protocol.CoordMax)*float64(srcW))))
		ch := max(1, int(math.Round(float64(nh)/float64(protocol.CoordMax)*float64(srcH))))

		x0 = clampInt(x0, bounds.Min.X, bounds.Max.X-1)
		y0 = clampInt(y0, bounds.Min.Y, bounds.Max.Y-1)
		x1 := clampInt(x0+cw, x0+1, bounds.Max.X)
		y1 := clampInt(y0+ch, y0+1, bounds.Max.Y)
		cropRect = image.Rect(x0, y0, x1, y1)
	}

	cropped := copyToRGBA(img, cropRect)
	w, h = cropped.Bounds().Dx(), cropped.Bounds().Dy()

	var fullBuf bytes.Buffer
	if err := png.Encode(&fullBuf, cropped); err != nil {
		return "", "", 0, 0, fmt.Errorf("encode clip png: %w", err)
	}

	if strings.TrimSpace(outDir) == "" {
		outDir = ClipOutputDir()
	}
	if err := os.MkdirAll(outDir, 0o700); err != nil {
		return "", "", 0, 0, fmt.Errorf("create clip output dir: %w", err)
	}
	path = filepath.Join(outDir, fmt.Sprintf("adk-computer-use-clip-%s.png", clipTimestamp()))
	if err := writeExclusive0600(path, fullBuf.Bytes()); err != nil {
		return "", "", 0, 0, fmt.Errorf("write clip png: %w", err)
	}

	thumbBytes := fullBuf.Bytes()
	if len(thumbBytes) > maxInlinePNGThumbLen && w > maxRecordingWidth {
		thumbW := maxRecordingWidth
		thumbH := max(1, int(math.Round(float64(h)*float64(thumbW)/float64(w))))
		thumb := subsampleRGBA(cropped, thumbW, thumbH)
		var thumbBuf bytes.Buffer
		if err := png.Encode(&thumbBuf, thumb); err == nil {
			thumbBytes = thumbBuf.Bytes()
		}
	}
	pngB64 = base64.StdEncoding.EncodeToString(thumbBytes)
	return path, pngB64, w, h, nil
}

// SaveRecordingGIF decodes JPEG frames, downscales each to <=640px wide,
// quantizes to palette.Plan9 via fast subsampling, encodes an animated GIF to
// adk-computer-use-recording-<timestamp>.gif inside outDir, and returns the saved file
// path and encoded frame count.
func SaveRecordingGIF(frames [][]byte, delayCs int, outDir string) (path string, frameCount int, err error) {
	if len(frames) == 0 {
		return "", 0, errors.New("no frames provided for recording")
	}
	if delayCs <= 0 {
		delayCs = defaultGIFDelayCs
	}

	initPlan9LUT()

	paletted := make([]*image.Paletted, 0, len(frames))
	delays := make([]int, 0, len(frames))
	var targetW, targetH int

	for _, raw := range frames {
		if len(raw) == 0 {
			continue
		}
		img, decErr := jpeg.Decode(bytes.NewReader(raw))
		if decErr != nil {
			continue
		}
		b := img.Bounds()
		sw, sh := b.Dx(), b.Dy()
		if sw <= 0 || sh <= 0 {
			continue
		}
		if targetW == 0 {
			if sw > maxRecordingWidth {
				targetW = maxRecordingWidth
				targetH = max(1, int(math.Round(float64(sh)*float64(maxRecordingWidth)/float64(sw))))
			} else {
				targetW = sw
				targetH = sh
			}
		}
		paletted = append(paletted, quantizeSubsamplePlan9(img, targetW, targetH))
		delays = append(delays, delayCs)
	}
	if len(paletted) == 0 {
		return "", 0, errors.New("no valid JPEG frames decoded for GIF recording")
	}

	var buf bytes.Buffer
	anim := &gif.GIF{
		Image:     paletted,
		Delay:     delays,
		LoopCount: 0,
		Config: image.Config{
			ColorModel: color.Palette(palette.Plan9),
			Width:      targetW,
			Height:     targetH,
		},
	}
	if err := gif.EncodeAll(&buf, anim); err != nil {
		return "", 0, fmt.Errorf("encode recording gif: %w", err)
	}

	if strings.TrimSpace(outDir) == "" {
		outDir = ClipOutputDir()
	}
	if err := os.MkdirAll(outDir, 0o700); err != nil {
		return "", 0, fmt.Errorf("create recording output dir: %w", err)
	}
	path = filepath.Join(outDir, fmt.Sprintf("adk-computer-use-recording-%s.gif", clipTimestamp()))
	if err := writeExclusive0600(path, buf.Bytes()); err != nil {
		return "", 0, fmt.Errorf("write recording gif: %w", err)
	}
	return path, len(paletted), nil
}

// ExecuteCaptureClip dispatches a screenshot, region crop, or animated GIF
// recording clip using nextFrame to obtain the freshest JPEG frame.
func ExecuteCaptureClip(
	ctx context.Context,
	args map[string]any,
	outDir string,
	nextFrame func(context.Context) []byte,
) (pngB64 string, path string, err error) {
	spec, err := ParseCaptureClipSpec(args)
	if err != nil {
		return "", "", err
	}
	if nextFrame == nil {
		return "", "", errors.New("no frame provider for capture_clip")
	}

	switch spec.Kind {
	case "screenshot", "region":
		frame := nextFrame(ctx)
		if len(frame) == 0 {
			return "", "", errors.New("no frame available for capture_clip")
		}
		path, pngB64, _, _, err = SaveRegionPNG(frame, spec.X, spec.Y, spec.W, spec.H, outDir)
		if err != nil {
			return "", "", err
		}
		return pngB64, path, nil

	case "recording":
		const frameStep = 200 * time.Millisecond
		dur := time.Duration(spec.DurationS * float64(time.Second))
		deadline := time.Now().Add(dur)
		var frames [][]byte
		if f := nextFrame(ctx); len(f) > 0 {
			frames = append(frames, f)
		}
		ticker := time.NewTicker(frameStep)
		defer ticker.Stop()
		for time.Now().Before(deadline) {
			select {
			case <-ctx.Done():
				return "", "", ctx.Err()
			case <-ticker.C:
				if f := nextFrame(ctx); len(f) > 0 {
					frames = append(frames, f)
				}
			}
		}
		path, _, err = SaveRecordingGIF(frames, defaultGIFDelayCs, outDir)
		if err != nil {
			return "", "", err
		}
		return "", path, nil

	default:
		return "", "", fmt.Errorf("unsupported capture_clip kind %q", spec.Kind)
	}
}

func initPlan9LUT() {
	plan9LUTOnce.Do(func() {
		pal := color.Palette(palette.Plan9)
		for r5 := 0; r5 < 32; r5++ {
			r8 := uint8((r5 << 3) | (r5 >> 2))
			for g5 := 0; g5 < 32; g5++ {
				g8 := uint8((g5 << 3) | (g5 >> 2))
				for b5 := 0; b5 < 32; b5++ {
					b8 := uint8((b5 << 3) | (b5 >> 2))
					idx := pal.Index(color.RGBA{R: r8, G: g8, B: b8, A: 255})
					plan9LUT[(r5<<10)|(g5<<5)|b5] = uint8(idx)
				}
			}
		}
	})
}

func quantizeSubsamplePlan9(src image.Image, dstW, dstH int) *image.Paletted {
	b := src.Bounds()
	srcW, srcH := b.Dx(), b.Dy()
	dst := image.NewPaletted(image.Rect(0, 0, dstW, dstH), palette.Plan9)

	xMap := make([]int, dstW)
	for x := 0; x < dstW; x++ {
		xMap[x] = b.Min.X + (x*srcW)/dstW
	}

	switch s := src.(type) {
	case *image.YCbCr:
		for y := 0; y < dstH; y++ {
			sy := b.Min.Y + (y*srcH)/dstH
			dstRow := dst.Pix[y*dst.Stride:]
			for x := 0; x < dstW; x++ {
				sx := xMap[x]
				yv := s.Y[s.YOffset(sx, sy)]
				ci := s.COffset(sx, sy)
				r8, g8, b8 := color.YCbCrToRGB(yv, s.Cb[ci], s.Cr[ci])
				dstRow[x] = plan9LUT[(int(r8>>3)<<10)|(int(g8>>3)<<5)|int(b8>>3)]
			}
		}
	case *image.RGBA:
		for y := 0; y < dstH; y++ {
			sy := b.Min.Y + (y*srcH)/dstH
			srcRow := s.Pix[(sy-s.Rect.Min.Y)*s.Stride:]
			dstRow := dst.Pix[y*dst.Stride:]
			for x := 0; x < dstW; x++ {
				off := (xMap[x] - s.Rect.Min.X) * 4
				r8, g8, b8 := srcRow[off], srcRow[off+1], srcRow[off+2]
				dstRow[x] = plan9LUT[(int(r8>>3)<<10)|(int(g8>>3)<<5)|int(b8>>3)]
			}
		}
	default:
		for y := 0; y < dstH; y++ {
			sy := b.Min.Y + (y*srcH)/dstH
			dstRow := dst.Pix[y*dst.Stride:]
			for x := 0; x < dstW; x++ {
				r, g, bl, _ := src.At(xMap[x], sy).RGBA()
				r8, g8, b8 := uint8(r>>8), uint8(g>>8), uint8(bl>>8)
				dstRow[x] = plan9LUT[(int(r8>>3)<<10)|(int(g8>>3)<<5)|int(b8>>3)]
			}
		}
	}
	return dst
}

func copyToRGBA(src image.Image, rect image.Rectangle) *image.RGBA {
	w, h := rect.Dx(), rect.Dy()
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	switch s := src.(type) {
	case *image.YCbCr:
		for y := 0; y < h; y++ {
			sy := rect.Min.Y + y
			dstRow := dst.Pix[y*dst.Stride:]
			for x := 0; x < w; x++ {
				sx := rect.Min.X + x
				yv := s.Y[s.YOffset(sx, sy)]
				ci := s.COffset(sx, sy)
				r8, g8, b8 := color.YCbCrToRGB(yv, s.Cb[ci], s.Cr[ci])
				off := x * 4
				dstRow[off+0] = r8
				dstRow[off+1] = g8
				dstRow[off+2] = b8
				dstRow[off+3] = 255
			}
		}
	case *image.RGBA:
		for y := 0; y < h; y++ {
			sy := rect.Min.Y + y
			srcOff := (sy-s.Rect.Min.Y)*s.Stride + (rect.Min.X-s.Rect.Min.X)*4
			copy(dst.Pix[y*dst.Stride:y*dst.Stride+w*4], s.Pix[srcOff:srcOff+w*4])
		}
	default:
		for y := 0; y < h; y++ {
			sy := rect.Min.Y + y
			dstRow := dst.Pix[y*dst.Stride:]
			for x := 0; x < w; x++ {
				r, g, b, a := src.At(rect.Min.X+x, sy).RGBA()
				off := x * 4
				dstRow[off+0] = uint8(r >> 8)
				dstRow[off+1] = uint8(g >> 8)
				dstRow[off+2] = uint8(b >> 8)
				dstRow[off+3] = uint8(a >> 8)
			}
		}
	}
	return dst
}

func subsampleRGBA(src *image.RGBA, dstW, dstH int) *image.RGBA {
	b := src.Bounds()
	srcW, srcH := b.Dx(), b.Dy()
	dst := image.NewRGBA(image.Rect(0, 0, dstW, dstH))
	for y := 0; y < dstH; y++ {
		sy := (y * srcH) / dstH
		srcRow := src.Pix[sy*src.Stride:]
		dstRow := dst.Pix[y*dst.Stride:]
		for x := 0; x < dstW; x++ {
			sx := (x * srcW) / dstW
			sOff := sx * 4
			dOff := x * 4
			dstRow[dOff+0] = srcRow[sOff+0]
			dstRow[dOff+1] = srcRow[sOff+1]
			dstRow[dOff+2] = srcRow[sOff+2]
			dstRow[dOff+3] = srcRow[sOff+3]
		}
	}
	return dst
}

func clipArgInt(args map[string]any, key string) (int, bool) {
	v, ok := args[key]
	if !ok || v == nil {
		return 0, false
	}
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return int(n), true
	case float64:
		return int(math.Round(n)), true
	case string:
		if i, err := strconv.Atoi(strings.TrimSpace(n)); err == nil {
			return i, true
		}
	}
	return 0, false
}

func clipArgFloat(args map[string]any, key string) (float64, bool) {
	v, ok := args[key]
	if !ok || v == nil {
		return 0, false
	}
	switch n := v.(type) {
	case float64:
		return n, true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case string:
		if f, err := strconv.ParseFloat(strings.TrimSpace(n), 64); err == nil {
			return f, true
		}
	}
	return 0, false
}
