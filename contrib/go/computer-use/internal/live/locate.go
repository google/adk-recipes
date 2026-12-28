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
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/draw"
	"image/jpeg"
	"math"
	"strings"
	"time"

	"github.com/google/adk-recipes/contrib/go/computer-use/internal/decisions"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/decisions/clickdriver"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/vision"
)

const (
	bitmapLocateStageTimeout    = 1100 * time.Millisecond
	bitmapLocateHintTimeout     = 500 * time.Millisecond
	bitmapLocateAdaptiveTimeout = 900 * time.Millisecond

	defaultLocateFallbackMaxW    = 1280
	defaultLocateFallbackMaxH    = 840
	defaultLocateFallbackQuality = 75
	defaultLocatePromptFormat    = `Measure exact center pixel coordinates of the requested UI button/control on this image. Target: %q. Return ONLY JSON {"x": int, "y": int} where x is 0..1000 left-to-right and y is 0..1000 top-to-bottom within THIS image (or {"found": false, "reason": str} if absent).`
)

// PrecisionLocateROI specifies an optional normalized 0..1000 crop rectangle
// (top-left X, Y and size W, H) for zoomed precision_locate queries.
type PrecisionLocateROI struct {
	X int `json:"roi_x,omitempty"`
	Y int `json:"roi_y,omitempty"`
	W int `json:"roi_w,omitempty"`
	H int `json:"roi_h,omitempty"`
}

func (r *PrecisionLocateROI) validBounds() (x0, y0, x1, y1 int, ok bool) {
	if r == nil || r.W <= 0 || r.H <= 0 {
		return 0, 0, 0, 0, false
	}
	x0 = clampCoord(r.X)
	y0 = clampCoord(r.Y)
	x1 = clampCoord(x0 + r.W)
	y1 = clampCoord(y0 + r.H)
	if x1 <= x0 || y1 <= y0 {
		return 0, 0, 0, 0, false
	}
	return x0, y0, x1, y1, true
}

// LocateQuery describes a single precision UI-target localization request.
type LocateQuery struct {
	Query           string
	UserIntent      string
	HintX           int
	HintY           int
	HasHint         bool
	ROI             *PrecisionLocateROI
	Frame           *LatestFrame
	RequireNonEmpty bool
}

// LocateDeps supplies the host OCR, Decisions client, frame mailbox, and
// vision-model fallback used by Locate.
type LocateDeps struct {
	Mailbox              *FrameMailbox
	TextLocater          TextLocater
	DecisionsClient      *decisions.Client
	FallbackMaxW         int
	FallbackMaxH         int
	FallbackQuality      int
	FallbackPromptFormat string
	FallbackLLM          func(ctx context.Context, imgBytes []byte, prompt string, frameID int64, hasROI bool) (LocateResult, error)
}

// Locate resolves a UI target to full-screen 0..1000 coordinates through the
// unified cascade:
//  1. host_ocr -> host_ocr+decisions (with optional ROI filtering)
//  2. Decisions bitmap grid (RefineBitmapCropZoom8x8 on hint -> PredictBitmapAdaptive) within a 1100 ms budget
//  3. Vision LLM fallback (with native ROI crop or hint crop + global remapping)
func Locate(ctx context.Context, deps LocateDeps, q LocateQuery) (LocateResult, error) {
	query := q.Query
	if q.RequireNonEmpty {
		query = strings.TrimSpace(query)
		if query == "" {
			return LocateResult{}, errors.New("precision_locate requires a non-empty query")
		}
	}

	rx0, ry0, rx1, ry1, hasROI := q.ROI.validBounds()
	inROI := func(x, y int) bool {
		if !hasROI {
			return true
		}
		return x >= rx0 && x <= rx1 && y >= ry0 && y <= ry1
	}

	frame := q.Frame
	if frame == nil && deps.Mailbox != nil {
		frame = deps.Mailbox.Latest()
	}
	var frameID int64
	if frame != nil {
		frameID = frame.FrameID
	}

	if deps.TextLocater != nil {
		snapCtx, cancel := context.WithTimeout(ctx, hostLocateTextTimeout)
		var (
			x, y       int
			ok         bool
			candidates []TextCandidate
		)
		if tcl, hasCand := deps.TextLocater.(TextCandidateLocater); hasCand {
			x, y, ok, candidates = tcl.LocateTextCandidates(snapCtx, query)
		} else {
			x, y, ok = deps.TextLocater.LocateText(snapCtx, query)
		}
		cancel()
		if ok && inROI(clampCoord(x), clampCoord(y)) {
			return LocateResult{
				Found:   true,
				X:       clampCoord(x),
				Y:       clampCoord(y),
				Label:   query,
				FrameID: frameID,
				Model:   "host_ocr",
			}, nil
		}
		if hasROI && len(candidates) > 0 {
			filtered := make([]TextCandidate, 0, len(candidates))
			for _, c := range candidates {
				if inROI(clampCoord(c.X), clampCoord(c.Y)) {
					filtered = append(filtered, c)
				}
			}
			candidates = filtered
			if len(candidates) == 1 {
				return LocateResult{
					Found:   true,
					X:       clampCoord(candidates[0].X),
					Y:       clampCoord(candidates[0].Y),
					Label:   firstNonEmpty(candidates[0].Text, query),
					FrameID: frameID,
					Model:   "host_ocr",
				}, nil
			}
		}
		if len(candidates) >= 2 && deps.DecisionsClient != nil && deps.DecisionsClient.Enabled() {
			if picked, pickedOK := disambiguateCandidates(
				ctx,
				deps.DecisionsClient,
				query,
				q.UserIntent,
				candidates,
				frame,
			); pickedOK {
				return LocateResult{
					Found:   true,
					X:       clampCoord(picked.X),
					Y:       clampCoord(picked.Y),
					Label:   firstNonEmpty(picked.Text, query),
					FrameID: frameID,
					Model:   "host_ocr+decisions",
				}, nil
			}
		}
	}

	if frame == nil || len(frame.JPEG) == 0 {
		return LocateResult{Found: false, Reason: "no screen frame available"}, nil
	}

	var (
		roiRGBA    *image.RGBA
		cropRect   image.Rectangle
		fullBounds image.Rectangle
		err        error
	)
	if hasROI {
		roiRGBA, cropRect, fullBounds, err = cropFrameForROINative(frame, rx0, ry0, rx1, ry1)
		if err != nil {
			return LocateResult{}, err
		}
	}

	if deps.DecisionsClient != nil && deps.DecisionsClient.Enabled() && clickdriver.BitmapDecisionEnabled() {
		bmStageCtx, bmStageCancel := context.WithTimeout(ctx, bitmapLocateStageTimeout)
		if q.HasHint && !hasROI {
			hintCtx, hintCancel := context.WithTimeout(bmStageCtx, bitmapLocateHintTimeout)
			pred := clickdriver.RefineBitmapCropZoom8x8(
				hintCtx,
				deps.DecisionsClient,
				frame.JPEG,
				q.HintX,
				q.HintY,
				query,
			)
			hintCancel()
			if pred.Err == nil && pred.Action == "click_target" && pred.Confidence >= clickdriver.BitmapLocateMinConf {
				bmStageCancel()
				return LocateResult{
					Found:   true,
					X:       clampCoord(pred.X),
					Y:       clampCoord(pred.Y),
					Label:   query,
					FrameID: frameID,
					Model:   "gemini-decision-2:bitmap_8x8",
				}, nil
			}
		}
		if bmStageCtx.Err() == nil {
			bmJPEG := frame.JPEG
			if hasROI {
				var nativeBuf bytes.Buffer
				if encErr := jpeg.Encode(&nativeBuf, roiRGBA, &jpeg.Options{Quality: 85}); encErr != nil {
					bmStageCancel()
					return LocateResult{}, fmt.Errorf("encode native ROI crop: %w", encErr)
				}
				bmJPEG = nativeBuf.Bytes()
			}
			adaptCtx := bmStageCtx
			var adaptCancel context.CancelFunc
			if q.HasHint {
				adaptCtx, adaptCancel = context.WithTimeout(bmStageCtx, bitmapLocateAdaptiveTimeout)
			}
			pred := clickdriver.PredictBitmapAdaptive(adaptCtx, deps.DecisionsClient, bmJPEG, query, true)
			if adaptCancel != nil {
				adaptCancel()
			}
			if pred.Err == nil && pred.Action == "click_target" && pred.Confidence >= clickdriver.BitmapLocateMinConf {
				bmStageCancel()
				gx, gy := clampCoord(pred.X), clampCoord(pred.Y)
				if hasROI {
					gx, gy = mapROICoordToFullScreen(gx, gy, cropRect, fullBounds)
				}
				return LocateResult{
					Found:   true,
					X:       gx,
					Y:       gy,
					Label:   query,
					FrameID: frameID,
					Model:   "gemini-decision-2:bitmap_adaptive",
				}, nil
			}
		}
		bmStageCancel()
	}

	if deps.FallbackLLM == nil {
		return LocateResult{Found: false, FrameID: frameID, Reason: "no locate fallback configured"}, nil
	}

	maxW, maxH, qual := deps.FallbackMaxW, deps.FallbackMaxH, deps.FallbackQuality
	if maxW <= 0 {
		maxW = defaultLocateFallbackMaxW
	}
	if maxH <= 0 {
		maxH = defaultLocateFallbackMaxH
	}
	if qual <= 0 {
		qual = defaultLocateFallbackQuality
	}

	var (
		imgBytes       []byte
		hintCropBounds vision.NormRect
		usedHintCrop   bool
	)
	switch {
	case hasROI:
		imgBytes, err = vision.DownscaleImage(roiRGBA, maxW, maxH, qual)
		if err != nil {
			return LocateResult{}, fmt.Errorf("encode ROI crop: %w", err)
		}
	case q.HasHint && frame.Decoded != nil:
		imgBytes, hintCropBounds, err = frame.Decoded.ExtractROICrop(q.HintX, q.HintY, 360, 82, false)
		if err == nil && len(imgBytes) > 0 {
			usedHintCrop = true
		}
	}
	if !hasROI && !usedHintCrop {
		if frame.Decoded != nil {
			imgBytes, err = frame.Decoded.Downscale(maxW, maxH, qual)
		} else {
			imgBytes, err = vision.DownscaleJPEG(frame.JPEG, maxW, maxH, qual)
		}
		if err != nil {
			return LocateResult{}, fmt.Errorf("downscale frame: %w", err)
		}
	}

	promptFmt := deps.FallbackPromptFormat
	if promptFmt == "" {
		promptFmt = defaultLocatePromptFormat
	}
	prompt := fmt.Sprintf(promptFmt, query)

	res, err := deps.FallbackLLM(ctx, imgBytes, prompt, frameID, hasROI)
	if err != nil {
		return LocateResult{}, err
	}
	if res.Found {
		switch {
		case usedHintCrop:
			res.X, res.Y = vision.RemapCropCoordToGlobal(res.X, res.Y, hintCropBounds)
		case hasROI:
			res.X, res.Y = mapROICoordToFullScreen(res.X, res.Y, cropRect, fullBounds)
		}
		if res.Label == "" {
			res.Label = query
		}
	}
	if res.FrameID == 0 {
		res.FrameID = frameID
	}
	return res, nil
}

func cropFrameForROINative(
	frame *LatestFrame,
	rx0, ry0, rx1, ry1 int,
) (dst *image.RGBA, cropRect, fullBounds image.Rectangle, err error) {
	var img image.Image
	if frame.Decoded != nil {
		img, err = frame.Decoded.Image()
	} else {
		img, err = jpeg.Decode(bytes.NewReader(frame.JPEG))
	}
	if err != nil {
		return nil, image.Rectangle{}, image.Rectangle{}, fmt.Errorf("decode frame for ROI crop: %w", err)
	}
	fullBounds = img.Bounds()
	imgW, imgH := fullBounds.Dx(), fullBounds.Dy()
	if imgW <= 0 || imgH <= 0 {
		return nil, image.Rectangle{}, fullBounds, errors.New("empty decoded frame bounds")
	}
	px0 := fullBounds.Min.X + int(math.Round(float64(rx0)*float64(imgW)/1000.0))
	py0 := fullBounds.Min.Y + int(math.Round(float64(ry0)*float64(imgH)/1000.0))
	px1 := fullBounds.Min.X + int(math.Round(float64(rx1)*float64(imgW)/1000.0))
	py1 := fullBounds.Min.Y + int(math.Round(float64(ry1)*float64(imgH)/1000.0))
	if px0 < fullBounds.Min.X {
		px0 = fullBounds.Min.X
	}
	if py0 < fullBounds.Min.Y {
		py0 = fullBounds.Min.Y
	}
	if px1 > fullBounds.Max.X {
		px1 = fullBounds.Max.X
	}
	if py1 > fullBounds.Max.Y {
		py1 = fullBounds.Max.Y
	}
	if px1 <= px0 {
		if px0+1 <= fullBounds.Max.X {
			px1 = px0 + 1
		} else {
			px0 = max(fullBounds.Min.X, px1-1)
		}
	}
	if py1 <= py0 {
		if py0+1 <= fullBounds.Max.Y {
			py1 = py0 + 1
		} else {
			py0 = max(fullBounds.Min.Y, py1-1)
		}
	}
	cropRect = image.Rect(px0, py0, px1, py1)
	dst = image.NewRGBA(image.Rect(0, 0, cropRect.Dx(), cropRect.Dy()))
	draw.Draw(dst, dst.Bounds(), img, cropRect.Min, draw.Src)
	return dst, cropRect, fullBounds, nil
}

func mapROICoordToFullScreen(cx, cy int, cropRect, fullBounds image.Rectangle) (int, int) {
	imgW, imgH := fullBounds.Dx(), fullBounds.Dy()
	if imgW <= 0 || imgH <= 0 || cropRect.Empty() {
		return clampCoord(cx), clampCoord(cy)
	}
	fullPxX := float64(cropRect.Min.X-fullBounds.Min.X) + (float64(clampCoord(cx))/1000.0)*float64(cropRect.Dx())
	fullPxY := float64(cropRect.Min.Y-fullBounds.Min.Y) + (float64(clampCoord(cy))/1000.0)*float64(cropRect.Dy())
	fullX := clampCoord(int(math.Round(fullPxX * 1000.0 / float64(imgW))))
	fullY := clampCoord(int(math.Round(fullPxY * 1000.0 / float64(imgH))))
	return fullX, fullY
}

func disambiguateCandidates(
	ctx context.Context,
	client *decisions.Client,
	query string,
	userIntent string,
	candidates []TextCandidate,
	frame *LatestFrame,
) (TextCandidate, bool) {
	if len(candidates) < 2 || client == nil || !client.Enabled() {
		return TextCandidate{}, false
	}
	if len(candidates) > 6 {
		candidates = candidates[:6]
	}

	criteria := make(map[string]string, len(candidates)+1)
	var desc strings.Builder
	fmt.Fprintf(&desc, "Target query: %q\nUser intent: %q\nOCR candidates (0..1000 grid):\n", query, userIntent)
	for i, c := range candidates {
		id := fmt.Sprintf("cand_%d", i)
		quad := c.Quadrant
		if quad == "" {
			quad = fmt.Sprintf("(%d,%d)", c.X, c.Y)
		}
		summary := fmt.Sprintf("text=%q at %s (%d,%d)", c.Text, quad, c.X, c.Y)
		criteria[id] = summary
		fmt.Fprintf(&desc, "- %s: %s\n", id, summary)
	}
	criteria["none"] = "None of the candidates match the requested target"

	qPayload, err := json.Marshal(map[string]any{
		"which_candidate": map[string]any{
			"type":         "choice",
			"instructions": "Pick the single OCR candidate that best matches the requested UI target on this desktop screenshot, or none if uncertain.",
			"criteria":     criteria,
		},
	})
	if err != nil {
		return TextCandidate{}, false
	}

	blocks := make([]decisions.InputBlock, 0, 2)
	if frame != nil && len(frame.JPEG) > 0 {
		var imgBytes []byte
		if frame.Decoded != nil {
			imgBytes, _ = frame.Decoded.Downscale(640, 400, 55)
		} else {
			imgBytes, _ = vision.DownscaleJPEG(frame.JPEG, 640, 400, 55)
		}
		if len(imgBytes) == 0 {
			imgBytes = frame.JPEG
		}
		blocks = append(blocks, decisions.InputBlock{
			Type:       "image",
			MIMEType:   "image/jpeg",
			Data:       base64.StdEncoding.EncodeToString(imgBytes),
			Resolution: "low",
		})
	}
	blocks = append(blocks, decisions.InputBlock{
		Type: "text",
		Text: desc.String(),
	})

	resp, err := client.Evaluate(ctx, blocks, qPayload, decisionsCandidateDisambigTTL)
	if err != nil {
		return TextCandidate{}, false
	}
	ans, ok := resp.Answers["which_candidate"]
	if !ok || ans.Choice == "" || ans.Choice == "none" {
		return TextCandidate{}, false
	}
	prob := ans.ChoiceProb
	if prob == 0 && ans.Confidence > 0 {
		prob = ans.Confidence
	}
	if prob < decisionsCandidateMinProb {
		return TextCandidate{}, false
	}
	for i, c := range candidates {
		if ans.Choice == fmt.Sprintf("cand_%d", i) {
			return c, true
		}
	}
	return TextCandidate{}, false
}
