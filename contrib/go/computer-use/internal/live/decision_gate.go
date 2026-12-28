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
	"strings"

	"github.com/google/adk-recipes/contrib/go/computer-use/internal/decisions/clickdriver"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/jscanvas"
)

// Single source of truth for Decision-to-Canvas gating thresholds across
// ingress chokepoint, entry DecisionHands, post-JS chokepoint, and proactive
// Canvas ticks.
const (
	DecisionClickMinConf             = 0.48
	DecisionClickMaxRisk             = 0.30 // aligned with DecisionsRouter fail-closed threshold
	DecisionScrollMinConf            = 0.72
	DecisionScrollStepDY             = 420
	DecisionIgnoreMinConf            = 0.48
	DecisionPostJSClickMinConf       = 0.78
	DecisionPostJSDoneMinConf        = 0.65
	DecisionPostJSOmittedDoneMinConf = 0.85
	DecisionPostJSDoneMaxRisk        = 0.15
	DecisionPostJSReplyMinProb       = 0.55
	DecisionEntryZeroActionDoneConf  = 0.80

	DecisionDenseBoxCount      = 20
	DecisionDenseMinKindProb   = 0.75
	DecisionDenseMinItemProb   = 0.28
	DecisionDenseMinItemMargin = 0.08
	DecisionDenseMaxRiskProb   = 0.12

	// Unexported alias kept for internal tests.
	decisionHandsMinConf = DecisionClickMinConf
)

// DecisionGateMode identifies which caller is gating a Decision prediction
// into a jscanvas.DecisionCanvasOp.
type DecisionGateMode int

const (
	DecisionGateIngress DecisionGateMode = iota
	DecisionGateEntry
	DecisionGatePostJS
	DecisionGateCanvasTick
)

// DecisionGateInput carries the pure, lock-free inputs needed to validate a
// ClickPrediction and construct a jscanvas.DecisionCanvasOp.
type DecisionGateInput struct {
	Mode             DecisionGateMode
	Manifest         jscanvas.Manifest
	FrameID          int64
	Prediction       clickdriver.ClickPrediction
	BoxCount         int
	StepDeclaredDone bool
	FromPartial      bool // ingress partial-stream safety restriction
	TickItem         bool // optional checklist item tick
}

// decisionHandsMeetsConfidence checks the default confidence floor plus a
// low-risk dense-screen click fallback where softmax splits across >= 20 boxes.
func decisionHandsMeetsConfidence(pred clickdriver.ClickPrediction, boxCount int) bool {
	if pred.Confidence >= DecisionClickMinConf {
		return true
	}
	return pred.Action == "click" &&
		!pred.PickedSecret &&
		!pred.PickedSubmit &&
		boxCount >= DecisionDenseBoxCount &&
		pred.RiskyProb < DecisionDenseMaxRiskProb &&
		pred.KindProb >= DecisionDenseMinKindProb &&
		pred.ItemProb >= DecisionDenseMinItemProb &&
		pred.ItemMargin >= DecisionDenseMinItemMargin
}

func decisionActionMaxRisk(pred clickdriver.ClickPrediction) float64 {
	if pred.Strategy == clickdriver.BitmapStrategy32x20 || pred.Strategy == clickdriver.BitmapStrategy8x8 {
		return clickdriver.BitmapClickMaxRiskProb
	}
	if pred.Action == "run_slot" {
		return clickdriver.CanvasTickMaxRiskProb
	}
	return DecisionClickMaxRisk
}

func findManifestSlot(manifest jscanvas.Manifest, slotID string) (jscanvas.SlotRef, bool) {
	id := strings.TrimSpace(slotID)
	if id == "" {
		return jscanvas.SlotRef{}, false
	}
	for _, ref := range manifest.Runs {
		if ref.ID == id {
			return ref, true
		}
	}
	return jscanvas.SlotRef{}, false
}

func attachDecisionCheck(op *jscanvas.DecisionCanvasOp, in DecisionGateInput) {
	if !in.FromPartial && in.TickItem && in.Manifest.Item.ID != "" {
		op.Check = in.Manifest.Item
	}
}

// GateDecision is the single pure safety, confidence, risk, and manifest gate
// mapping a ClickPrediction into an executable jscanvas.DecisionCanvasOp.
// On rejection it returns (nil, reason) with zero side effects, I/O, or locks.
func GateDecision(in DecisionGateInput) (*jscanvas.DecisionCanvasOp, string) {
	pred := in.Prediction
	if pred.PickedSecret {
		return nil, "secret_field_refused"
	}

	switch pred.Action {
	case "run_slot":
		if in.FromPartial {
			return nil, "partial_disallowed"
		}
		if pred.RiskyProb >= clickdriver.CanvasTickMaxRiskProb {
			return nil, "risky_boundary"
		}
		if pred.Confidence < clickdriver.CanvasTickSlotMinProb {
			return nil, "low_confidence"
		}
		slotRef, ok := findManifestSlot(in.Manifest, pred.PickedSlot)
		if !ok {
			return nil, "stage_slot_unavailable"
		}
		op := &jscanvas.DecisionCanvasOp{
			Epoch:   in.Manifest.Epoch,
			FrameID: in.FrameID,
			Do:      jscanvas.OpRun,
			Slot:    slotRef,
			Label:   slotRef.ID,
		}
		attachDecisionCheck(op, in)
		return op, ""

	case "click":
		isBitmap32x20 := pred.Strategy == clickdriver.BitmapStrategy32x20
		isBitmap8x8 := pred.Strategy == clickdriver.BitmapStrategy8x8
		if pred.RiskyProb >= decisionActionMaxRisk(pred) {
			return nil, "risky_boundary"
		}
		if in.Mode == DecisionGateCanvasTick && clickdriver.IsEditableTextRole(pred.PickedRole) {
			return nil, "editable_input_disallowed"
		}
		switch {
		case isBitmap32x20:
			if pred.Confidence < clickdriver.BitmapClickMinConf {
				return nil, "low_confidence"
			}
		case isBitmap8x8:
			if pred.Confidence < clickdriver.BitmapRefineMinConf {
				return nil, "low_confidence"
			}
		case in.Mode == DecisionGateCanvasTick:
			if pred.Confidence < clickdriver.CanvasTickClickMinProb {
				return nil, "low_confidence"
			}
		case in.Mode == DecisionGatePostJS:
			if pred.Confidence < DecisionPostJSClickMinConf {
				return nil, "low_confidence"
			}
		default:
			if !decisionHandsMeetsConfidence(pred, in.BoxCount) {
				return nil, "low_confidence"
			}
		}
		label := strings.TrimSpace(pred.PickedLabel)
		if in.Mode == DecisionGateIngress {
			if label == "" {
				return nil, "missing_label"
			}
			if in.Manifest.Epoch == 0 {
				return nil, "missing_canvas_epoch"
			}
		} else if label == "" {
			label = strings.TrimSpace(pred.PickedBoxID)
		}
		op := &jscanvas.DecisionCanvasOp{
			Epoch:   in.Manifest.Epoch,
			FrameID: in.FrameID,
			Do:      jscanvas.OpClick,
			X:       clampCoord(pred.X),
			Y:       clampCoord(pred.Y),
			Label:   label,
		}
		attachDecisionCheck(op, in)
		return op, ""

	case "scroll_down", "scroll_up":
		if in.Mode != DecisionGateIngress && in.Mode != DecisionGateEntry {
			return nil, "action_disallowed_in_mode"
		}
		if pred.RiskyProb >= DecisionClickMaxRisk {
			return nil, "risky_boundary"
		}
		if pred.Confidence < DecisionScrollMinConf {
			return nil, "low_confidence"
		}
		if in.Mode == DecisionGateIngress && in.Manifest.Epoch == 0 {
			return nil, "missing_canvas_epoch"
		}
		dy := DecisionScrollStepDY
		if pred.Action == "scroll_up" {
			dy = -DecisionScrollStepDY
		}
		op := &jscanvas.DecisionCanvasOp{
			Epoch:   in.Manifest.Epoch,
			FrameID: in.FrameID,
			Do:      jscanvas.OpScroll,
			DY:      dy,
			Label:   pred.Action,
		}
		attachDecisionCheck(op, in)
		return op, ""

	case "ignore_item":
		if in.Mode != DecisionGateIngress && in.Mode != DecisionGateEntry {
			return nil, "action_disallowed_in_mode"
		}
		if in.FromPartial {
			return nil, "partial_disallowed"
		}
		if in.Mode == DecisionGateIngress && !in.Manifest.Active {
			return nil, "canvas_inactive"
		}
		if pred.Confidence < DecisionIgnoreMinConf {
			return nil, "low_confidence"
		}
		label := strings.TrimSpace(pred.PickedLabel)
		if label == "" {
			return nil, "ignore_missing_label"
		}
		if in.Mode == DecisionGateIngress && in.Manifest.Epoch == 0 {
			return nil, "missing_canvas_epoch"
		}
		op := &jscanvas.DecisionCanvasOp{
			Epoch:   in.Manifest.Epoch,
			FrameID: in.FrameID,
			Do:      jscanvas.OpIgnore,
			Label:   label,
		}
		attachDecisionCheck(op, in)
		return op, ""

	case "":
		if in.Mode == DecisionGateCanvasTick && !in.FromPartial && in.TickItem && in.Manifest.Item.ID != "" {
			return &jscanvas.DecisionCanvasOp{
				Epoch:   in.Manifest.Epoch,
				FrameID: in.FrameID,
				Check:   in.Manifest.Item,
				Do:      jscanvas.OpNone,
			}, ""
		}
		return nil, "noop"

	default:
		return nil, "unknown_action"
	}
}
