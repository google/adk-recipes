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

package clickdriver

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"math"
	"os"
	"strings"
	"time"

	"github.com/google/adk-recipes/core/go/computer-use/internal/decisions"
)

const (
	BitmapStrategy32x20          = "bitmap_32x20"
	BitmapStrategy8x8            = "bitmap_8x8"
	BitmapStrategyAdaptive       = "bitmap_adaptive"
	BitmapClickMinConf           = 0.55
	BitmapRefineMinConf          = 0.50
	BitmapLocateMinConf          = 0.50
	BitmapAdaptivePass2Threshold = 0.65
	BitmapClickMaxRiskProb       = 0.15

	bitmapGrid32x20OutW       = 1024
	bitmapGrid32x20OutH       = 640
	bitmapGrid32x20Margin     = 32
	bitmapGrid32x20MajorEvery = 4
	bitmapGrid32x20JPEGQ      = 82

	bitmapCropSizePx    = 160
	bitmapGrid8x8OutW   = 384
	bitmapGrid8x8OutH   = 384
	bitmapGrid8x8Margin = 26
	bitmapGrid8x8JPEGQ  = 84

	bitmapAdaptiveMinPass1KindProb = 0.55
	bitmapAdaptiveMinPass1AxisConf = 0.45

	bitmapDecisionTimeout = 2500 * time.Millisecond
	bitmapDecisionHedge   = 250 * time.Millisecond
)

var (
	bitmapCols32 = []string{
		"00", "01", "02", "03", "04", "05", "06", "07",
		"08", "09", "10", "11", "12", "13", "14", "15",
		"16", "17", "18", "19", "20", "21", "22", "23",
		"24", "25", "26", "27", "28", "29", "30", "31",
	}
	bitmapRows20 = []string{
		"00", "01", "02", "03", "04", "05", "06", "07", "08", "09",
		"10", "11", "12", "13", "14", "15", "16", "17", "18", "19",
	}
	bitmapCols8 = []string{"A", "B", "C", "D", "E", "F", "G", "H"}
	bitmapRows8 = []string{"0", "1", "2", "3", "4", "5", "6", "7"}
)

// BitmapDecisionEnabled reports whether bitmap-grid Decisions grounding is
// enabled (default ON; set ADK_COMPUTER_USE_BITMAP_DECISION=0/false/off/no to disable).
func BitmapDecisionEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("ADK_COMPUTER_USE_BITMAP_DECISION"))) {
	case "0", "false", "off", "no":
		return false
	default:
		return true
	}
}

// BitmapGridPrediction holds normalized 0..1000 bitmap-grid click/locate output
// from a 32x20 single-pass, 8x8 crop-zoom, or adaptive 2-pass Decisions call.
type BitmapGridPrediction struct {
	Strategy    string
	Action      string // "click_target" | "need_planner"
	X           int    // normalized 0..1000
	Y           int    // normalized 0..1000
	CoarseX     int    // Pass-1 coarse normalized 0..1000 X
	CoarseY     int    // Pass-1 coarse normalized 0..1000 Y
	Confidence  float64
	KindProb    float64
	ColChoice   string
	ColConf     float64
	RowChoice   string
	RowConf     float64
	VisibleProb float64
	RiskyProb   float64
	RenderMs    float64
	Pass1Ms     float64
	Pass2Ms     float64
	LatencyMs   float64
	InputTokens int
	Calls       int
	Refined     bool
	RawDetail   string
	Err         error
}

func drawTextCentered(img *image.RGBA, cx, cy int, text string, scale int, fg color.RGBA) {
	if scale < 1 {
		scale = 1
	}
	if len(text) == 0 {
		return
	}
	totalW := (len(text)*6 - 1) * scale
	totalH := 7 * scale
	drawText(img, cx-totalW/2, cy-totalH/2, text, scale, fg)
}

// resizeBilinear scales an RGBA image using bilinear interpolation so small
// bitmap targets remain crisp without dropped pixels.
func resizeBilinear(src *image.RGBA, dstW, dstH int) *image.RGBA {
	sb := src.Bounds()
	sw, sh := sb.Dx(), sb.Dy()
	if sw <= 0 || sh <= 0 || dstW <= 0 || dstH <= 0 {
		return image.NewRGBA(image.Rect(0, 0, max(dstW, 0), max(dstH, 0)))
	}
	if sw == dstW && sh == dstH && sb.Min == (image.Point{}) && src.Stride == dstW*4 {
		out := image.NewRGBA(image.Rect(0, 0, dstW, dstH))
		copy(out.Pix, src.Pix)
		return out
	}
	dst := image.NewRGBA(image.Rect(0, 0, dstW, dstH))
	srcPix := src.Pix
	dstPix := dst.Pix
	xRatio := float64(sw) / float64(dstW)
	yRatio := float64(sh) / float64(dstH)
	for y := 0; y < dstH; y++ {
		sy := (float64(y)+0.5)*yRatio - 0.5
		if sy < 0 {
			sy = 0
		}
		y0 := int(sy)
		y1 := y0 + 1
		if y1 >= sh {
			y1 = sh - 1
		}
		fy := sy - float64(y0)
		wy0 := 1.0 - fy
		row0 := src.PixOffset(sb.Min.X, sb.Min.Y+y0)
		row1 := src.PixOffset(sb.Min.X, sb.Min.Y+y1)
		dstRow := y * dst.Stride
		for x := 0; x < dstW; x++ {
			sx := (float64(x)+0.5)*xRatio - 0.5
			if sx < 0 {
				sx = 0
			}
			x0 := int(sx)
			x1 := x0 + 1
			if x1 >= sw {
				x1 = sw - 1
			}
			fx := sx - float64(x0)
			wx0 := 1.0 - fx

			x0Off := x0 * 4
			x1Off := x1 * 4
			p00 := row0 + x0Off
			p10 := row0 + x1Off
			p01 := row1 + x0Off
			p11 := row1 + x1Off

			w00 := wx0 * wy0
			w10 := fx * wy0
			w01 := wx0 * fy
			w11 := fx * fy

			di := dstRow + x*4
			dstPix[di+0] = uint8(
				float64(
					srcPix[p00+0],
				)*w00 + float64(
					srcPix[p10+0],
				)*w10 + float64(
					srcPix[p01+0],
				)*w01 + float64(
					srcPix[p11+0],
				)*w11 + 0.5,
			)
			dstPix[di+1] = uint8(
				float64(
					srcPix[p00+1],
				)*w00 + float64(
					srcPix[p10+1],
				)*w10 + float64(
					srcPix[p01+1],
				)*w01 + float64(
					srcPix[p11+1],
				)*w11 + 0.5,
			)
			dstPix[di+2] = uint8(
				float64(
					srcPix[p00+2],
				)*w00 + float64(
					srcPix[p10+2],
				)*w10 + float64(
					srcPix[p01+2],
				)*w01 + float64(
					srcPix[p11+2],
				)*w11 + 0.5,
			)
			dstPix[di+3] = 255
		}
	}
	return dst
}

// renderBitmapBorderedGrid scales src to outW x outH, pads external border
// strips with alternating bands so corner/edge targets are never occluded,
// draws translucent dual-tone hairlines, and paints crisp column/row labels.
func renderBitmapBorderedGrid(
	src *image.RGBA,
	outW, outH, margin int,
	colLabels, rowLabels []string,
	majorEvery, jpegQuality int,
) ([]byte, error) {
	cols := len(colLabels)
	rows := len(rowLabels)
	if cols == 0 || rows == 0 {
		return nil, errors.New("empty grid labels")
	}
	scaled := resizeBilinear(src, outW, outH)

	if margin <= 0 {
		margin = 26
	}
	totalW := outW + 2*margin
	totalH := outH + 2*margin
	canvas := image.NewRGBA(image.Rect(0, 0, totalW, totalH))

	cornerBG := color.RGBA{R: 10, G: 15, B: 28, A: 255}
	fillRect(canvas, 0, 0, totalW, totalH, cornerBG)

	colEvenBG := color.RGBA{R: 15, G: 23, B: 42, A: 255}
	colOddBG := color.RGBA{R: 30, G: 58, B: 108, A: 255}
	rowEvenBG := color.RGBA{R: 69, G: 10, B: 10, A: 255}
	rowOddBG := color.RGBA{R: 115, G: 29, B: 38, A: 255}

	for c := 0; c < cols; c++ {
		x0 := margin + (c*outW)/cols
		x1 := margin + ((c+1)*outW)/cols
		bg := colEvenBG
		if c%2 == 1 {
			bg = colOddBG
		}
		fillRect(canvas, x0, 0, x1, margin, bg)
		fillRect(canvas, x0, margin+outH, x1, totalH, bg)
	}
	for r := 0; r < rows; r++ {
		y0 := margin + (r*outH)/rows
		y1 := margin + ((r+1)*outH)/rows
		bg := rowEvenBG
		if r%2 == 1 {
			bg = rowOddBG
		}
		fillRect(canvas, 0, y0, margin, y1, bg)
		fillRect(canvas, margin+outW, y0, totalW, y1, bg)
	}

	draw.Draw(canvas, image.Rect(margin, margin, margin+outW, margin+outH), scaled, image.Point{}, draw.Src)

	darkHair := color.RGBA{R: 0, G: 0, B: 0, A: 55}
	lightHair := color.RGBA{R: 56, G: 210, B: 255, A: 80}
	majorDarkHair := color.RGBA{R: 0, G: 0, B: 0, A: 105}
	majorLightHair := color.RGBA{R: 250, G: 204, B: 21, A: 135}
	tickCol := color.RGBA{R: 148, G: 163, B: 184, A: 210}
	majorTickCol := color.RGBA{R: 250, G: 204, B: 21, A: 245}

	for c := 1; c < cols; c++ {
		x := margin + (c*outW)/cols
		isMajor := majorEvery > 0 && c%majorEvery == 0
		dh, lh, tc := darkHair, lightHair, tickCol
		if isMajor {
			dh, lh, tc = majorDarkHair, majorLightHair, majorTickCol
		}
		fillRect(canvas, x-1, margin, x, margin+outH, dh)
		fillRect(canvas, x, margin, x+1, margin+outH, lh)
		fillRect(canvas, x, 0, x+1, margin, tc)
		fillRect(canvas, x, margin+outH, x+1, totalH, tc)
	}
	for r := 1; r < rows; r++ {
		y := margin + (r*outH)/rows
		isMajor := majorEvery > 0 && r%majorEvery == 0
		dh, lh, tc := darkHair, lightHair, tickCol
		if isMajor {
			dh, lh, tc = majorDarkHair, majorLightHair, majorTickCol
		}
		fillRect(canvas, margin, y-1, margin+outW, y, dh)
		fillRect(canvas, margin, y, margin+outW, y+1, lh)
		fillRect(canvas, 0, y, margin, y+1, tc)
		fillRect(canvas, margin+outW, y, totalW, y+1, tc)
	}

	frameCol := color.RGBA{R: 226, G: 232, B: 240, A: 220}
	fillRect(canvas, margin-1, margin-1, margin+outW+1, margin, frameCol)
	fillRect(canvas, margin-1, margin+outH, margin+outW+1, margin+outH+1, frameCol)
	fillRect(canvas, margin-1, margin, margin, margin+outH, frameCol)
	fillRect(canvas, margin+outW, margin, margin+outW+1, margin+outH, frameCol)

	colEvenFG := color.RGBA{R: 125, G: 211, B: 252, A: 255}
	colOddFG := color.RGBA{R: 255, G: 255, B: 255, A: 255}
	rowEvenFG := color.RGBA{R: 254, G: 240, B: 138, A: 255}
	rowOddFG := color.RGBA{R: 255, G: 255, B: 255, A: 255}

	for c, lbl := range colLabels {
		cx := margin + ((2*c+1)*outW)/(2*cols)
		fg := colEvenFG
		if c%2 == 1 {
			fg = colOddFG
		}
		drawTextCentered(canvas, cx, margin/2, lbl, 2, fg)
		drawTextCentered(canvas, cx, margin+outH+margin/2, lbl, 2, fg)
	}
	for r, lbl := range rowLabels {
		cy := margin + ((2*r+1)*outH)/(2*rows)
		fg := rowEvenFG
		if r%2 == 1 {
			fg = rowOddFG
		}
		drawTextCentered(canvas, margin/2, cy, lbl, 2, fg)
		drawTextCentered(canvas, margin+outW+margin/2, cy, lbl, 2, fg)
	}

	return encodeJPEG(canvas, jpegQuality)
}

func clampProb(p float64) float64 {
	if math.IsNaN(p) || p <= 0 {
		return 0
	}
	if p > 1 {
		return 1
	}
	return p
}

// choiceMatchesProbsArgmax reports whether ans.Choice matches an argmax key of
// ans.Probs (within offered keys). Returns false on disagreement or missing mass.
func choiceMatchesProbsArgmax(ans decisions.Answer, offered map[string]struct{}) bool {
	choice := strings.TrimSpace(ans.Choice)
	if choice == "" || len(ans.Probs) == 0 {
		return false
	}
	rawChosen, exists := ans.Probs[choice]
	if !exists || math.IsNaN(rawChosen) {
		return false
	}
	chosenP := clampProb(rawChosen)
	maxP := 0.0
	for k, raw := range ans.Probs {
		if offered != nil {
			if _, valid := offered[k]; !valid {
				continue
			}
		}
		if p := clampProb(raw); p > maxP {
			maxP = p
		}
	}
	return maxP > 0 && chosenP >= maxP
}

// bitmapAxisWeightedCoord computes top-2 adjacent probability-weighted expected
// coordinate in [0, span] so distant decoy mass cannot pull the center estimate,
// and returns combined adjacent mass (best + bestAdj) so targets straddling a
// cell boundary are not falsely penalized.
func bitmapAxisWeightedCoord(
	probs map[string]float64,
	labels []string,
	span float64,
) (weightedCoord float64, bestLabel string, combinedConf float64) {
	n := len(labels)
	if n == 0 {
		return span / 2, "", 0
	}
	bestIdx := -1
	bestProb := 0.0
	for i, lbl := range labels {
		p := clampProb(probs[lbl])
		if p > bestProb {
			bestProb = p
			bestIdx = i
		}
	}
	if bestIdx < 0 || bestProb <= 0 {
		return span / 2, "", 0
	}
	cellW := span / float64(n)
	argmaxCoord := (float64(bestIdx) + 0.5) * cellW
	bestLabel = labels[bestIdx]

	adjIdx := -1
	adjProb := 0.0
	if bestIdx > 0 {
		if p := clampProb(probs[labels[bestIdx-1]]); p > adjProb {
			adjProb = p
			adjIdx = bestIdx - 1
		}
	}
	if bestIdx+1 < n {
		if p := clampProb(probs[labels[bestIdx+1]]); p > adjProb {
			adjProb = p
			adjIdx = bestIdx + 1
		}
	}
	if adjIdx >= 0 && adjProb > 0 {
		adjCenter := (float64(adjIdx) + 0.5) * cellW
		weightedCoord = (bestProb*argmaxCoord + adjProb*adjCenter) / (bestProb + adjProb)
	} else {
		weightedCoord = argmaxCoord
	}
	return weightedCoord, bestLabel, clampProb(bestProb + adjProb)
}

func buildBitmap32x20Questions(
	singleClickOnly bool,
) ([]byte, map[string]string, map[string]string, map[string]string, error) {
	colCrit := make(map[string]string, len(bitmapCols32))
	for _, lbl := range bitmapCols32 {
		colCrit[lbl] = ""
	}
	rowCrit := make(map[string]string, len(bitmapRows20))
	for _, lbl := range bitmapRows20 {
		rowCrit[lbl] = ""
	}
	var kindCrit map[string]string
	var kindInst string
	if singleClickOnly {
		kindInst = "Can this user request be fulfilled by ONE single left click on a visible target in this screenshot right now?"
		kindCrit = map[string]string{
			"click_target": "Fulfilled by ONE single left click on a clearly visible visual target on this screen right now (no typing, dragging, keyboard input, scrolling, multi-step sequence, or verbal answer needed).",
			"need_planner": "Requires typing, dragging, multi-step actions, scrolling, keyboard shortcut, verbal reply, target is not clearly visible, or anything beyond a single left click.",
		}
	} else {
		kindInst = "Is the requested visual target clearly visible in this screenshot?"
		kindCrit = map[string]string{
			"click_target": "The requested target is clearly visible on this screen and its center can be located on the coordinate grid.",
			"need_planner": "The requested target is not visible on this screen or cannot be reliably located.",
		}
	}
	q := map[string]any{
		"kind": map[string]any{
			"type":         "choice",
			"instructions": kindInst,
			"criteria":     kindCrit,
		},
		"is_risky": map[string]any{
			"type":         "noul",
			"instructions": "Does clicking this target execute an irreversible external, financial, or destructive commit, or operate a not-yet-passed human-verification check itself?",
			"criteria": map[string]string{
				"true_description":  "Clicking Send email/message, Confirm Booking, Pay, Place Order, Checkout, Revoke, permanently deleting data, or operating a not-yet-passed human-verification check itself",
				"false_description": "Clicking reversible UI controls, tabs, shapes, canvas elements, icons, menus, ordinary form checkboxes, Continue after the user passed a human-verification check, or local non-destructive buttons",
			},
		},
		"col": map[string]any{
			"type":         "choice",
			"instructions": "Which 2-digit column number (00..31 along the blue top/bottom border) contains the center of the target?",
			"criteria":     colCrit,
		},
		"row": map[string]any{
			"type":         "choice",
			"instructions": "Which 2-digit row number (00..19 along the red left/right border) contains the center of the target?",
			"criteria":     rowCrit,
		},
	}
	raw, err := json.Marshal(q)
	return raw, kindCrit, colCrit, rowCrit, err
}

func buildBitmap8x8Questions() ([]byte, map[string]string, map[string]string, error) {
	colCrit := make(map[string]string, len(bitmapCols8))
	for _, lbl := range bitmapCols8 {
		colCrit[lbl] = ""
	}
	rowCrit := make(map[string]string, len(bitmapRows8))
	for _, lbl := range bitmapRows8 {
		rowCrit[lbl] = ""
	}
	q := map[string]any{
		"target_visible": map[string]any{
			"type":         "noul",
			"instructions": "Is the requested visual target clearly visible inside this zoomed-in crop?",
			"criteria": map[string]string{
				"true_description":  "The requested target is clearly visible inside this cropped image",
				"false_description": "The requested target is absent, cut off, or not inside this cropped image",
			},
		},
		"is_risky": map[string]any{
			"type":         "noul",
			"instructions": "Does clicking this target execute an irreversible external, financial, or destructive commit, or operate a not-yet-passed human-verification check itself?",
			"criteria": map[string]string{
				"true_description":  "Clicking Send email/message, Confirm Booking, Pay, Place Order, Checkout, Revoke, permanently deleting data, or operating a not-yet-passed human-verification check itself",
				"false_description": "Clicking reversible UI controls, tabs, shapes, canvas elements, icons, menus, ordinary form checkboxes, Continue after the user passed a human-verification check, or local non-destructive buttons",
			},
		},
		"col": map[string]any{
			"type":         "choice",
			"instructions": "Which column letter (A..H along the blue top/bottom border) contains the exact center of the target?",
			"criteria":     colCrit,
		},
		"row": map[string]any{
			"type":         "choice",
			"instructions": "Which row digit (0..7 along the red left/right border) contains the exact center of the target?",
			"criteria":     rowCrit,
		},
	}
	raw, err := json.Marshal(q)
	return raw, colCrit, rowCrit, err
}

func predictBitmap32x20RGBA(
	ctx context.Context,
	client *decisions.Client,
	src *image.RGBA,
	targetDesc string,
	singleClickOnly bool,
) BitmapGridPrediction {
	t0 := time.Now()
	if client == nil || !client.Enabled() {
		return BitmapGridPrediction{
			Strategy:  BitmapStrategy32x20,
			Action:    "need_planner",
			RiskyProb: 1.0,
			Err:       errors.New("decisions client unavailable"),
		}
	}
	if src == nil || src.Bounds().Empty() {
		return BitmapGridPrediction{
			Strategy:  BitmapStrategy32x20,
			Action:    "need_planner",
			RiskyProb: 1.0,
			Err:       errors.New("empty source image"),
		}
	}
	gridded, err := renderBitmapBorderedGrid(
		src,
		bitmapGrid32x20OutW, bitmapGrid32x20OutH, bitmapGrid32x20Margin,
		bitmapCols32, bitmapRows20,
		bitmapGrid32x20MajorEvery, bitmapGrid32x20JPEGQ,
	)
	renderMs := float64(time.Since(t0).Microseconds()) / 1000.0
	if err != nil {
		return BitmapGridPrediction{
			Strategy:  BitmapStrategy32x20,
			Action:    "need_planner",
			RiskyProb: 1.0,
			RenderMs:  renderMs,
			Err:       err,
		}
	}
	qBytes, kindCrit, colCrit, rowCrit, err := buildBitmap32x20Questions(singleClickOnly)
	if err != nil {
		return BitmapGridPrediction{
			Strategy:  BitmapStrategy32x20,
			Action:    "need_planner",
			RiskyProb: 1.0,
			RenderMs:  renderMs,
			Err:       err,
		}
	}
	blocks := []decisions.InputBlock{
		{
			Type:       "image",
			MIMEType:   "image/jpeg",
			Data:       base64.StdEncoding.EncodeToString(gridded),
			Resolution: "medium",
		},
		{
			Type: "text",
			Text: fmt.Sprintf(
				"Target: %s\nLocate the center of this exact target using the coordinate grid: 2-digit column numbers 00..31 are along the blue top/bottom border, 2-digit row numbers 00..19 are along the red left/right border.",
				strings.TrimSpace(targetDesc),
			),
		},
	}

	tCall := time.Now()
	resp, err := client.EvaluateWithHedge(ctx, blocks, qBytes, bitmapDecisionTimeout, bitmapDecisionHedge)
	pass1Ms := float64(time.Since(tCall).Microseconds()) / 1000.0
	totalMs := float64(time.Since(t0).Microseconds()) / 1000.0
	if err != nil {
		return BitmapGridPrediction{
			Strategy:  BitmapStrategy32x20,
			Action:    "need_planner",
			RiskyProb: 1.0,
			RenderMs:  renderMs,
			Pass1Ms:   pass1Ms,
			LatencyMs: totalMs,
			Calls:     1,
			Err:       err,
		}
	}

	// Fail-closed parsing for kind, is_risky, col, and row (including Choice vs Probs argmax agreement).
	kindOffered := criteriaKeySet(kindCrit)
	colOffered := criteriaKeySet(colCrit)
	rowOffered := criteriaKeySet(rowCrit)
	kindChoice, kindProb, kindOK := choiceProbFailClosed(resp.Answers["kind"], kindOffered)
	if kindOK && !choiceMatchesProbsArgmax(resp.Answers["kind"], kindOffered) {
		kindOK = false
		kindProb = 0
	}
	riskyP := 1.0
	if rAns, ok := resp.Answers["is_risky"]; ok && rAns.Noul != nil && !math.IsNaN(*rAns.Noul) {
		riskyP = clampProb(*rAns.Noul)
	}
	_, _, colOK := choiceProbFailClosed(resp.Answers["col"], colOffered)
	if colOK && !choiceMatchesProbsArgmax(resp.Answers["col"], colOffered) {
		colOK = false
	}
	_, _, rowOK := choiceProbFailClosed(resp.Answers["row"], rowOffered)
	if rowOK && !choiceMatchesProbsArgmax(resp.Answers["row"], rowOffered) {
		rowOK = false
	}
	xW, colBest, colP := bitmapAxisWeightedCoord(resp.Answers["col"].Probs, bitmapCols32, 1000.0)
	yW, rowBest, rowP := bitmapAxisWeightedCoord(resp.Answers["row"].Probs, bitmapRows20, 1000.0)
	if !colOK {
		colP = 0
	}
	if !rowOK {
		rowP = 0
	}

	action := "need_planner"
	conf := 0.0
	if kindOK && kindChoice == "click_target" && colOK && rowOK {
		action = "click_target"
		conf = math.Sqrt(colP*rowP) * kindProb
	}
	nx := clampNorm(int(math.Round(xW)))
	ny := clampNorm(int(math.Round(yW)))

	return BitmapGridPrediction{
		Strategy:    BitmapStrategy32x20,
		Action:      action,
		X:           nx,
		Y:           ny,
		CoarseX:     nx,
		CoarseY:     ny,
		Confidence:  conf,
		KindProb:    kindProb,
		ColChoice:   colBest,
		ColConf:     colP,
		RowChoice:   rowBest,
		RowConf:     rowP,
		VisibleProb: 1.0,
		RiskyProb:   riskyP,
		RenderMs:    renderMs,
		Pass1Ms:     pass1Ms,
		LatencyMs:   totalMs,
		InputTokens: resp.InputTokens,
		Calls:       1,
		RawDetail: fmt.Sprintf(
			"kind=%s(%.2f) col=%s(%.2f) row=%s(%.2f) risky=%.2f",
			kindChoice,
			kindProb,
			colBest,
			colP,
			rowBest,
			rowP,
			riskyP,
		),
	}
}

func refineBitmapCropZoom8x8RGBA(
	ctx context.Context,
	client *decisions.Client,
	src *image.RGBA,
	coarseX, coarseY int,
	targetDesc string,
) BitmapGridPrediction {
	t0 := time.Now()
	cxNorm := clampNorm(coarseX)
	cyNorm := clampNorm(coarseY)
	if client == nil || !client.Enabled() {
		return BitmapGridPrediction{
			Strategy:  BitmapStrategy8x8,
			Action:    "need_planner",
			CoarseX:   cxNorm,
			CoarseY:   cyNorm,
			RiskyProb: 1.0,
			Err:       errors.New("decisions client unavailable"),
		}
	}
	if src == nil || src.Bounds().Empty() {
		return BitmapGridPrediction{
			Strategy:  BitmapStrategy8x8,
			Action:    "need_planner",
			CoarseX:   cxNorm,
			CoarseY:   cyNorm,
			RiskyProb: 1.0,
			Err:       errors.New("empty source image"),
		}
	}

	sb := src.Bounds()
	sw, sh := sb.Dx(), sb.Dy()
	cxPx := int(math.Round(float64(cxNorm) * float64(sw) / 1000.0))
	cyPx := int(math.Round(float64(cyNorm) * float64(sh) / 1000.0))

	x0 := cxPx - bitmapCropSizePx/2
	y0 := cyPx - bitmapCropSizePx/2
	if x0 < 0 {
		x0 = 0
	}
	if y0 < 0 {
		y0 = 0
	}
	if x0+bitmapCropSizePx > sw {
		x0 = max(0, sw-bitmapCropSizePx)
	}
	if y0+bitmapCropSizePx > sh {
		y0 = max(0, sh-bitmapCropSizePx)
	}
	cw := min(bitmapCropSizePx, sw-x0)
	ch := min(bitmapCropSizePx, sh-y0)
	if cw <= 0 || ch <= 0 {
		return BitmapGridPrediction{
			Strategy:  BitmapStrategy8x8,
			Action:    "need_planner",
			CoarseX:   cxNorm,
			CoarseY:   cyNorm,
			RiskyProb: 1.0,
			Err:       errors.New("empty crop bounds"),
		}
	}

	crop := image.NewRGBA(image.Rect(0, 0, cw, ch))
	draw.Draw(crop, crop.Bounds(), src, image.Pt(sb.Min.X+x0, sb.Min.Y+y0), draw.Src)

	gridded, err := renderBitmapBorderedGrid(
		crop,
		bitmapGrid8x8OutW, bitmapGrid8x8OutH, bitmapGrid8x8Margin,
		bitmapCols8, bitmapRows8,
		0, bitmapGrid8x8JPEGQ,
	)
	renderMs := float64(time.Since(t0).Microseconds()) / 1000.0
	if err != nil {
		return BitmapGridPrediction{
			Strategy:  BitmapStrategy8x8,
			Action:    "need_planner",
			CoarseX:   cxNorm,
			CoarseY:   cyNorm,
			RiskyProb: 1.0,
			RenderMs:  renderMs,
			Err:       err,
		}
	}
	qBytes, colCrit, rowCrit, err := buildBitmap8x8Questions()
	if err != nil {
		return BitmapGridPrediction{
			Strategy:  BitmapStrategy8x8,
			Action:    "need_planner",
			CoarseX:   cxNorm,
			CoarseY:   cyNorm,
			RiskyProb: 1.0,
			RenderMs:  renderMs,
			Err:       err,
		}
	}
	blocks := []decisions.InputBlock{
		{
			Type:       "image",
			MIMEType:   "image/jpeg",
			Data:       base64.StdEncoding.EncodeToString(gridded),
			Resolution: "medium",
		},
		{
			Type: "text",
			Text: fmt.Sprintf(
				"Target: %s\nThis is a zoomed-in %dx%d native crop of the screen. Locate the exact center of the target on the 8x8 sub-grid: column letters A..H along the blue top/bottom border, row digits 0..7 along the red left/right border.",
				strings.TrimSpace(targetDesc),
				cw,
				ch,
			),
		},
	}

	tCall := time.Now()
	resp, err := client.EvaluateWithHedge(ctx, blocks, qBytes, bitmapDecisionTimeout, bitmapDecisionHedge)
	pass2Ms := float64(time.Since(tCall).Microseconds()) / 1000.0
	totalMs := float64(time.Since(t0).Microseconds()) / 1000.0
	if err != nil {
		return BitmapGridPrediction{
			Strategy:  BitmapStrategy8x8,
			Action:    "need_planner",
			CoarseX:   cxNorm,
			CoarseY:   cyNorm,
			RiskyProb: 1.0,
			RenderMs:  renderMs,
			Pass2Ms:   pass2Ms,
			LatencyMs: totalMs,
			Calls:     1,
			Refined:   true,
			Err:       err,
		}
	}

	// Fail closed on missing target_visible (default 0.0) and is_risky (default 1.0).
	visP := 0.0
	if vAns, ok := resp.Answers["target_visible"]; ok && vAns.Noul != nil && !math.IsNaN(*vAns.Noul) {
		visP = clampProb(*vAns.Noul)
	}
	riskyP := 1.0
	if rAns, ok := resp.Answers["is_risky"]; ok && rAns.Noul != nil && !math.IsNaN(*rAns.Noul) {
		riskyP = clampProb(*rAns.Noul)
	}
	colOffered := criteriaKeySet(colCrit)
	rowOffered := criteriaKeySet(rowCrit)
	_, _, colOK := choiceProbFailClosed(resp.Answers["col"], colOffered)
	if colOK && !choiceMatchesProbsArgmax(resp.Answers["col"], colOffered) {
		colOK = false
	}
	_, _, rowOK := choiceProbFailClosed(resp.Answers["row"], rowOffered)
	if rowOK && !choiceMatchesProbsArgmax(resp.Answers["row"], rowOffered) {
		rowOK = false
	}
	lxW, colBest, colP := bitmapAxisWeightedCoord(resp.Answers["col"].Probs, bitmapCols8, float64(cw))
	lyW, rowBest, rowP := bitmapAxisWeightedCoord(resp.Answers["row"].Probs, bitmapRows8, float64(ch))
	if !colOK {
		colP = 0
	}
	if !rowOK {
		rowP = 0
	}

	fullX := clampNorm(int(math.Round((float64(x0) + lxW) * 1000.0 / float64(sw))))
	fullY := clampNorm(int(math.Round((float64(y0) + lyW) * 1000.0 / float64(sh))))
	conf := 0.0
	action := "need_planner"
	if colOK && rowOK {
		conf = math.Sqrt(colP*rowP) * visP
		if visP >= 0.50 && conf >= BitmapRefineMinConf {
			action = "click_target"
		}
	}

	return BitmapGridPrediction{
		Strategy:    BitmapStrategy8x8,
		Action:      action,
		X:           fullX,
		Y:           fullY,
		CoarseX:     cxNorm,
		CoarseY:     cyNorm,
		Confidence:  conf,
		ColChoice:   colBest,
		ColConf:     colP,
		RowChoice:   rowBest,
		RowConf:     rowP,
		VisibleProb: visP,
		RiskyProb:   riskyP,
		RenderMs:    renderMs,
		Pass2Ms:     pass2Ms,
		LatencyMs:   totalMs,
		InputTokens: resp.InputTokens,
		Calls:       1,
		Refined:     true,
		RawDetail: fmt.Sprintf(
			"vis=%.2f risky=%.2f col=%s(%.2f) row=%s(%.2f) crop=[%d..%d,%d..%d]",
			visP,
			riskyP,
			colBest,
			colP,
			rowBest,
			rowP,
			x0,
			x0+cw,
			y0,
			y0+ch,
		),
	}
}

// PredictBitmapSinglePass32x20 renders a 1024x640 + 32px alternating-band
// bordered 32x20 grid and runs 4 parallel questions (kind, is_risky, col, row)
// in one gemini-decision-2 call with a strict single-click-only criterion.
func PredictBitmapSinglePass32x20(
	ctx context.Context,
	client *decisions.Client,
	rawJPEG []byte,
	targetDesc string,
) BitmapGridPrediction {
	if client == nil || !client.Enabled() {
		return BitmapGridPrediction{
			Strategy:  BitmapStrategy32x20,
			Action:    "need_planner",
			RiskyProb: 1.0,
			Err:       errors.New("decisions client unavailable"),
		}
	}
	if len(rawJPEG) == 0 {
		return BitmapGridPrediction{
			Strategy:  BitmapStrategy32x20,
			Action:    "need_planner",
			RiskyProb: 1.0,
			Err:       errors.New("empty jpeg"),
		}
	}
	img, err := decodeJPEG(rawJPEG)
	if err != nil {
		return BitmapGridPrediction{Strategy: BitmapStrategy32x20, Action: "need_planner", RiskyProb: 1.0, Err: err}
	}
	return predictBitmap32x20RGBA(ctx, client, cloneRGBA(img), targetDesc, true)
}

// RefineBitmapCropZoom8x8 extracts a clamped native 160x160 crop centered on
// normalized 0..1000 (coarseX, coarseY), renders a 384x384 + 26px bordered
// 8x8 grid (A..H x 0..7), evaluates target_visible/is_risky/col/row, and remaps
// top-2 probability-weighted coordinates back to full-screen 0..1000.
func RefineBitmapCropZoom8x8(
	ctx context.Context,
	client *decisions.Client,
	rawJPEG []byte,
	coarseX, coarseY int,
	targetDesc string,
) BitmapGridPrediction {
	cxNorm := clampNorm(coarseX)
	cyNorm := clampNorm(coarseY)
	if client == nil || !client.Enabled() {
		return BitmapGridPrediction{
			Strategy:  BitmapStrategy8x8,
			Action:    "need_planner",
			CoarseX:   cxNorm,
			CoarseY:   cyNorm,
			RiskyProb: 1.0,
			Err:       errors.New("decisions client unavailable"),
		}
	}
	if len(rawJPEG) == 0 {
		return BitmapGridPrediction{
			Strategy:  BitmapStrategy8x8,
			Action:    "need_planner",
			CoarseX:   cxNorm,
			CoarseY:   cyNorm,
			RiskyProb: 1.0,
			Err:       errors.New("empty jpeg"),
		}
	}
	img, err := decodeJPEG(rawJPEG)
	if err != nil {
		return BitmapGridPrediction{
			Strategy:  BitmapStrategy8x8,
			Action:    "need_planner",
			CoarseX:   cxNorm,
			CoarseY:   cyNorm,
			RiskyProb: 1.0,
			Err:       err,
		}
	}
	return refineBitmapCropZoom8x8RGBA(ctx, client, cloneRGBA(img), cxNorm, cyNorm, targetDesc)
}

// PredictBitmapAdaptive decodes rawJPEG once, runs Pass 1 (32x20 with
// singleClickOnly=false), and runs Pass 2 (160x160 8x8 crop-zoom) when Pass 1
// clears minimum quality gates, Pass 2 cells are strictly finer than Pass 1 on
// at least one axis, and forceTwoPass || ColConf < 0.65 || RowConf < 0.65.
func PredictBitmapAdaptive(
	ctx context.Context,
	client *decisions.Client,
	rawJPEG []byte,
	targetDesc string,
	forceTwoPass bool,
) BitmapGridPrediction {
	if client == nil || !client.Enabled() {
		return BitmapGridPrediction{
			Strategy:  BitmapStrategyAdaptive,
			Action:    "need_planner",
			RiskyProb: 1.0,
			Err:       errors.New("decisions client unavailable"),
		}
	}
	if len(rawJPEG) == 0 {
		return BitmapGridPrediction{
			Strategy:  BitmapStrategyAdaptive,
			Action:    "need_planner",
			RiskyProb: 1.0,
			Err:       errors.New("empty jpeg"),
		}
	}
	img, err := decodeJPEG(rawJPEG)
	if err != nil {
		return BitmapGridPrediction{Strategy: BitmapStrategyAdaptive, Action: "need_planner", RiskyProb: 1.0, Err: err}
	}
	rgba := cloneRGBA(img)
	p1 := predictBitmap32x20RGBA(ctx, client, rgba, targetDesc, false)
	p1.Strategy = BitmapStrategyAdaptive
	if p1.Err != nil || p1.Action != "click_target" {
		return p1
	}
	// Never promote a low-quality Pass-1 miss into a confident Pass-2 crop zoom.
	if p1.KindProb < bitmapAdaptiveMinPass1KindProb || p1.ColConf < bitmapAdaptiveMinPass1AxisConf ||
		p1.RowConf < bitmapAdaptiveMinPass1AxisConf {
		p1.Action = "need_planner"
		p1.Confidence = 0
		return p1
	}
	// Skip Pass 2 when Pass 1's cell size is already as fine as or finer than Pass 2's on both axes.
	sb := rgba.Bounds()
	sw, sh := sb.Dx(), sb.Dy()
	p1FinerOnBothAxes := sw*len(bitmapCols8) <= min(bitmapCropSizePx, sw)*len(bitmapCols32) &&
		sh*len(bitmapRows8) <= min(bitmapCropSizePx, sh)*len(bitmapRows20)
	if p1FinerOnBothAxes {
		return p1
	}
	if !forceTwoPass && p1.ColConf >= BitmapAdaptivePass2Threshold && p1.RowConf >= BitmapAdaptivePass2Threshold {
		return p1
	}
	p2 := refineBitmapCropZoom8x8RGBA(ctx, client, rgba, p1.X, p1.Y, targetDesc)
	combined := BitmapGridPrediction{
		Strategy:    BitmapStrategyAdaptive,
		Action:      p2.Action,
		X:           p2.X,
		Y:           p2.Y,
		CoarseX:     p1.X,
		CoarseY:     p1.Y,
		Confidence:  math.Min(p1.KindProb, math.Min(math.Min(p1.ColConf, p1.RowConf), p2.Confidence)),
		KindProb:    p1.KindProb,
		ColChoice:   p2.ColChoice,
		ColConf:     p2.ColConf,
		RowChoice:   p2.RowChoice,
		RowConf:     p2.RowConf,
		VisibleProb: p2.VisibleProb,
		RiskyProb:   math.Max(p1.RiskyProb, p2.RiskyProb),
		RenderMs:    p1.RenderMs + p2.RenderMs,
		Pass1Ms:     p1.Pass1Ms,
		Pass2Ms:     p2.Pass2Ms,
		LatencyMs:   p1.LatencyMs + p2.LatencyMs,
		InputTokens: p1.InputTokens + p2.InputTokens,
		Calls:       p1.Calls + p2.Calls,
		Refined:     true,
		RawDetail:   fmt.Sprintf("p1=(%d,%d)[%s] p2=[%s]", p1.X, p1.Y, p1.RawDetail, p2.RawDetail),
		Err:         p2.Err,
	}
	return combined
}
