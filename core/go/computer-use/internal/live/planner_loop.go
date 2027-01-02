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
	"context"
	"time"
)

const parentDeadlineWindDown = 6 * time.Second

// clampTurnDeadline caps a candidate turn deadline against parentCtx's deadline,
// reserving a wind-down buffer when enough headroom exists so the turn returns
// a clean TurnResult instead of bubbling context.DeadlineExceeded.
func clampTurnDeadline(parentCtx context.Context, candidate time.Time) time.Time {
	if parentCtx == nil {
		return candidate
	}
	if parentDeadline, ok := parentCtx.Deadline(); ok {
		capAt := parentDeadline
		if time.Until(parentDeadline) > 10*time.Second {
			capAt = parentDeadline.Add(-parentDeadlineWindDown)
		}
		if candidate.After(capAt) {
			return capAt
		}
	}
	return candidate
}

// RunTurn executes one directed user utterance.
func (r *Planner) RunTurn(parentCtx context.Context, text string, pointOnly bool) (TurnResult, error) {
	return r.RunTurnWithOptions(parentCtx, text, TurnOptions{PointOnly: pointOnly})
}

// RunTurnWithOptions executes one directed user utterance with explicit
// point-only and semantic deep-reasoning routing options (e.g. from the
// Decisions API needs_deep_reasoning signal).
func (r *Planner) RunTurnWithOptions(parentCtx context.Context, text string, opts TurnOptions) (TurnResult, error) {
	pt := r.PrepareTurn(parentCtx, text, opts)
	if pt.Cleanup != nil {
		defer pt.Cleanup()
	}
	if pt.Immediate {
		return pt.EarlyResult, nil
	}
	return r.runTurnWorkflow(pt)
}

// PrepareTurn sets up a turn for RunTurnWithOptions or for an external ADK runner (Hub.TurnWorkflowAgent).
func (r *Planner) PrepareTurn(parentCtx context.Context, text string, opts TurnOptions) *PreparedTurn {
	return newTurnEngine(r, parentCtx, text, opts).prepare()
}
