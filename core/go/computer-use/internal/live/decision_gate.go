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
	"slices"
	"strings"

	"github.com/google/adk-recipes/core/go/computer-use/internal/decisions/clickdriver"
	"github.com/google/adk-recipes/core/go/computer-use/internal/jscanvas"
)

// Thresholds that the loop, the check on the words and the stage watcher share.
const (
	DecisionClickMaxRisk      = 0.30 // aligned with DecisionsRouter fail-closed threshold
	DecisionScrollMinConf     = 0.72
	DecisionScrollStepDY      = 420
	DecisionRoundClickMinConf = 0.78
	DecisionReplyMinProb      = 0.55
)

// DecisionGateInput carries the pure, lock-free inputs needed to validate a
// ClickPrediction and construct a jscanvas.DecisionCanvasOp.
type DecisionGateInput struct {
	Watching   bool // the stage watcher acts without a planner behind it: surer clicks, no text fields and no scrolling
	Manifest   jscanvas.Manifest
	FrameID    int64
	Prediction clickdriver.ClickPrediction
	TickItem   bool // tick the manifest's checklist item too
}

// GateDecision is the single pure safety, confidence, risk, and manifest gate
// mapping a ClickPrediction into an executable jscanvas.DecisionCanvasOp.
// On rejection it returns (nil, reason) with zero side effects, I/O, or locks.
func GateDecision(in DecisionGateInput) (*jscanvas.DecisionCanvasOp, string) {
	pred := in.Prediction
	op := &jscanvas.DecisionCanvasOp{Epoch: in.Manifest.Epoch, FrameID: in.FrameID}
	if in.TickItem {
		op.Check = in.Manifest.Item
	}
	minConf := DecisionRoundClickMinConf
	if in.Watching {
		minConf = clickdriver.CanvasTickClickMinProb
	}
	scroll := pred.Action == "scroll_down" || pred.Action == "scroll_up"
	switch {
	case pred.PickedSecret:
		return nil, "secret_field_refused"
	case pred.Action == "run_slot":
		if pred.RiskyProb >= clickdriver.CanvasTickMaxRiskProb {
			return nil, "risky_boundary"
		}
		if pred.Confidence < clickdriver.CanvasTickSlotMinProb {
			return nil, "low_confidence"
		}
		i := slices.IndexFunc(in.Manifest.Runs, func(ref jscanvas.SlotRef) bool { return ref.ID == strings.TrimSpace(pred.PickedSlot) })
		if i < 0 {
			return nil, "stage_slot_unavailable"
		}
		op.Do, op.Slot, op.Label = jscanvas.OpRun, in.Manifest.Runs[i], in.Manifest.Runs[i].ID
	case pred.Action == "click":
		if pred.RiskyProb >= DecisionClickMaxRisk {
			return nil, "risky_boundary"
		}
		if in.Watching && clickdriver.IsEditableTextRole(pred.PickedRole) {
			return nil, "editable_input_disallowed"
		}
		if pred.Confidence < minConf {
			return nil, "low_confidence"
		}
		op.Do, op.X, op.Y = jscanvas.OpClick, clampCoord(pred.X), clampCoord(pred.Y)
		op.Label = firstNonEmpty(strings.TrimSpace(pred.PickedLabel), strings.TrimSpace(pred.PickedBoxID))
	case scroll && !in.Watching:
		if pred.RiskyProb >= DecisionClickMaxRisk {
			return nil, "risky_boundary"
		}
		if pred.Confidence < DecisionScrollMinConf {
			return nil, "low_confidence"
		}
		op.Do, op.DY, op.Label = jscanvas.OpScroll, DecisionScrollStepDY, pred.Action
		if pred.Action == "scroll_up" {
			op.DY = -DecisionScrollStepDY
		}
	case pred.Action == "" && in.Watching && op.Check.ID != "":
		op.Do = jscanvas.OpNone
	case pred.Action == "":
		return nil, "noop"
	default:
		return nil, "action_disallowed"
	}
	return op, ""
}
