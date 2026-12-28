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
	"errors"
	"fmt"
)

// errLiveActorFallback signals RunTurnWithOptions to transparently fall back
// to the standard HTTP GenerateContentStream Planner loop when the primary
// step runner cannot execute on Step 0 before any tool call is dispatched.
var errLiveActorFallback = errors.New("step_runner fallback to HTTP planner")

// liveActorHandoffError signals RunTurnWithOptions that the primary step runner
// (decision_hands) executed 0..N steps and cleanly handed control back to the
// HTTP streaming Planner (on need_planner, stall, risky boundary, or step cap).
type liveActorHandoffError struct {
	Reason            string
	Summary           string
	Steps             int
	Mutated           bool
	RecentTools       []string
	DrainedDirectives []TurnDirective
}

func (e *liveActorHandoffError) Error() string {
	if e == nil {
		return "step_runner handoff to planner"
	}
	return fmt.Sprintf("step_runner handoff (%s after %d steps): %s", e.Reason, e.Steps, e.Summary)
}

// StepRunRequest carries the per-turn state passed into the turn workflow nodes.
type StepRunRequest struct {
	Ctx             context.Context
	Clean           string
	InitialFrame    []byte
	InitFrameAgeMs  float64
	Options         TurnOptions
	IsDynamicScreen bool
	IsStaticReflex  bool
	DeepReasoning   bool
	PointOnly       bool
	Handoff         *liveActorHandoffError
	// RefreshFrame is invoked by NewTurnWorkflow when decision_gate hands off
	// after mutating the screen so helium_canvas starts with a fresh frame.
	RefreshFrame func() ([]byte, float64)
	// OnCommit is invoked immediately after CommitGate approval before any OS tool runs.
	OnCommit func()
}

// allowDecisionGate reports whether a turn is eligible for the DecisionHands
// fast DOM/AX gate before escalating to the HTTP streaming Helium planner.
func (r *Planner) allowDecisionGate(opts TurnOptions, isDynamicScreen, pointOnly bool) bool {
	if opts.SkipDecisionGate || len(opts.AudioWAV) > 0 {
		return false
	}
	deep := opts.DeepReasoning || opts.DeepScore >= 0.50 || (opts.CommitGate != nil && opts.CommitGate.PromoteDeep())
	if deep &&
		(opts.PrecomputedDecision == nil || opts.PrecomputedDecision.Action != "click" || !isNavigationControlRole(opts.PrecomputedDecision.PickedRole)) {
		return false
	}
	// Exclude shell/OSWorld/autonomous/dynamic/pointOnly/questionOnly so verbal
	// answers and free-form composition route directly to gemini-helium.
	return !pointOnly && !isDynamicScreen && !opts.QuestionOnly &&
		!opts.EnableRunShell && !opts.DisablePointOnlyAutoDetect && !opts.Autonomous &&
		r.cfg.DecisionsClient != nil && r.cfg.DecisionsClient.Enabled() &&
		(opts.PrecomputedDecision == nil || opts.PrecomputedDecision.Action != "need_planner")
}
