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

package safety

import (
	"context"
	"errors"
	"sort"
	"sync"
	"time"

	"github.com/google/adk-recipes/contrib/go/computer-use/internal/protocol"
)

// ErrNonPhysicalConfirmation is returned when non-physical input (such as voice
// or remote model output) tries to confirm a gate or skip a review pause.
var ErrNonPhysicalConfirmation = errors.New("safety gate requires physical confirmation")

// --- ReviewPauseController ---

// GateOutcome is the resolution of a review_pause or confirm_required gate.
type GateOutcome string

const (
	OutcomeProceed   GateOutcome = "proceed"
	OutcomeCancelled GateOutcome = "cancelled"
	OutcomeConfirmed GateOutcome = "confirmed"
	OutcomeDenied    GateOutcome = "denied"
	OutcomeTimeout   GateOutcome = "timeout"
)

// PendingGateInfo describes a currently waiting safety gate.
type PendingGateInfo struct {
	ActionID string `json:"action_id"`
	Kind     string `json:"kind"` // review_pause | confirm_required
	Summary  string `json:"summary"`
}

type pendingGate struct {
	actionID string
	kind     string
	summary  string
	done     chan struct{}
	closed   bool
	outcome  GateOutcome
	reason   string
}

// ReviewPauseController manages cancellable review_pause countdowns and
// physical confirm_required gates.
//
// Invariants:
//   - Stop / Esc x2 / mouse yield / voice "stop" cancel any pending gate.
//   - Non-physical input (physical=false) can NEVER confirm a gate or skip a
//     review_pause countdown: it returns ErrNonPhysicalConfirmation.
//   - Physical input (physical=true) skips review_pause immediately or unlocks
//     confirm_required.
type ReviewPauseController struct {
	mu               sync.Mutex
	defaultCountdown time.Duration
	gates            map[string]*pendingGate
}

// NewReviewPauseController creates a controller with defaultCountdown (defaults to 3s).
func NewReviewPauseController(defaultCountdown time.Duration) *ReviewPauseController {
	if defaultCountdown <= 0 {
		defaultCountdown = 3 * time.Second
	}
	return &ReviewPauseController{
		defaultCountdown: defaultCountdown,
		gates:            make(map[string]*pendingGate),
	}
}

// Pending returns a snapshot of all currently active gates.
func (c *ReviewPauseController) Pending() []PendingGateInfo {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]PendingGateInfo, 0, len(c.gates))
	for _, g := range c.gates {
		out = append(out, PendingGateInfo{
			ActionID: g.actionID,
			Kind:     g.kind,
			Summary:  g.summary,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ActionID < out[j].ActionID })
	return out
}

// AwaitReviewPause waits for countdown (or defaultCountdown when countdown < 0).
// Returns OutcomeProceed when countdown elapses or physical skip occurs, or
// OutcomeCancelled if cancelled or ctx is done.
func (c *ReviewPauseController) AwaitReviewPause(
	ctx context.Context,
	actionID string,
	countdown time.Duration,
	summary string,
) GateOutcome {
	if countdown < 0 {
		countdown = c.defaultCountdown
	}
	if countdown == 0 {
		if ctx.Err() != nil {
			return OutcomeCancelled
		}
		return OutcomeProceed
	}

	gate := &pendingGate{
		actionID: actionID,
		kind:     string(protocol.TierReviewPause),
		summary:  summary,
		done:     make(chan struct{}),
	}
	c.mu.Lock()
	if old := c.gates[actionID]; old != nil {
		resolveGateLocked(old, OutcomeCancelled, "superseded")
	}
	c.gates[actionID] = gate
	c.mu.Unlock()

	defer func() {
		c.mu.Lock()
		if c.gates[actionID] == gate {
			delete(c.gates, actionID)
		}
		c.mu.Unlock()
	}()

	timer := time.NewTimer(countdown)
	defer timer.Stop()

	select {
	case <-gate.done:
		c.mu.Lock()
		out := gate.outcome
		c.mu.Unlock()
		if out == OutcomeProceed {
			return OutcomeProceed
		}
		return OutcomeCancelled
	case <-timer.C:
		c.mu.Lock()
		if gate.closed {
			out := gate.outcome
			c.mu.Unlock()
			if out == OutcomeProceed {
				return OutcomeProceed
			}
			return OutcomeCancelled
		}
		gate.outcome = OutcomeProceed
		gate.reason = "countdown_elapsed"
		gate.closed = true
		if c.gates[actionID] == gate {
			delete(c.gates, actionID)
		}
		c.mu.Unlock()
		return OutcomeProceed
	case <-ctx.Done():
		c.mu.Lock()
		if gate.closed {
			out := gate.outcome
			c.mu.Unlock()
			if out == OutcomeProceed {
				return OutcomeProceed
			}
			return OutcomeCancelled
		}
		gate.outcome = OutcomeCancelled
		gate.reason = "context_done"
		gate.closed = true
		if c.gates[actionID] == gate {
			delete(c.gates, actionID)
		}
		c.mu.Unlock()
		return OutcomeCancelled
	}
}

// AwaitConfirmation blocks until physically confirmed, denied, cancelled,
// timed out (when timeout > 0), or ctx is done.
func (c *ReviewPauseController) AwaitConfirmation(
	ctx context.Context,
	actionID, summary string,
	timeout time.Duration,
) GateOutcome {
	gate := &pendingGate{
		actionID: actionID,
		kind:     string(protocol.TierConfirmRequired),
		summary:  summary,
		done:     make(chan struct{}),
	}
	c.mu.Lock()
	if old := c.gates[actionID]; old != nil {
		resolveGateLocked(old, OutcomeCancelled, "superseded")
	}
	c.gates[actionID] = gate
	c.mu.Unlock()

	defer func() {
		c.mu.Lock()
		if c.gates[actionID] == gate {
			delete(c.gates, actionID)
		}
		c.mu.Unlock()
	}()

	var timerC <-chan time.Time
	if timeout > 0 {
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		timerC = timer.C
	}

	select {
	case <-gate.done:
		c.mu.Lock()
		out := gate.outcome
		c.mu.Unlock()
		switch out {
		case OutcomeConfirmed, OutcomeDenied:
			return out
		default:
			return OutcomeCancelled
		}
	case <-timerC:
		c.mu.Lock()
		if gate.closed {
			out := gate.outcome
			c.mu.Unlock()
			switch out {
			case OutcomeConfirmed, OutcomeDenied:
				return out
			default:
				return OutcomeCancelled
			}
		}
		gate.outcome = OutcomeTimeout
		gate.reason = "timeout"
		gate.closed = true
		if c.gates[actionID] == gate {
			delete(c.gates, actionID)
		}
		c.mu.Unlock()
		return OutcomeTimeout
	case <-ctx.Done():
		c.mu.Lock()
		if gate.closed {
			out := gate.outcome
			c.mu.Unlock()
			switch out {
			case OutcomeConfirmed, OutcomeDenied:
				return out
			default:
				return OutcomeCancelled
			}
		}
		gate.outcome = OutcomeCancelled
		gate.reason = "context_done"
		gate.closed = true
		if c.gates[actionID] == gate {
			delete(c.gates, actionID)
		}
		c.mu.Unlock()
		return OutcomeCancelled
	}
}

func resolveGateLocked(g *pendingGate, outcome GateOutcome, reason string) bool {
	if g == nil || g.closed {
		return false
	}
	g.outcome = outcome
	g.reason = reason
	g.closed = true
	close(g.done)
	return true
}

// SkipCountdown skips a pending review_pause countdown. Requires physical=true.
func (c *ReviewPauseController) SkipCountdown(actionID string, physical bool) (bool, error) {
	if !physical {
		return false, ErrNonPhysicalConfirmation
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	g := c.gates[actionID]
	if g == nil || g.kind != string(protocol.TierReviewPause) {
		return false, nil
	}
	return resolveGateLocked(g, OutcomeProceed, "physical_proceed"), nil
}

// Confirm unlocks a pending confirm_required gate. Requires physical=true.
func (c *ReviewPauseController) Confirm(actionID string, physical bool) (bool, error) {
	if !physical {
		return false, ErrNonPhysicalConfirmation
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	g := c.gates[actionID]
	if g == nil || g.kind != string(protocol.TierConfirmRequired) {
		return false, nil
	}
	return resolveGateLocked(g, OutcomeConfirmed, "physical_confirm"), nil
}

// Deny denies a pending confirm_required gate or cancels a review_pause gate.
func (c *ReviewPauseController) Deny(actionID, reason string) bool {
	if reason == "" {
		reason = "user_denied"
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	g := c.gates[actionID]
	if g == nil {
		return false
	}
	outcome := OutcomeCancelled
	if g.kind == string(protocol.TierConfirmRequired) {
		outcome = OutcomeDenied
	}
	return resolveGateLocked(g, outcome, reason)
}

// Cancel cancels one pending gate by actionID.
func (c *ReviewPauseController) Cancel(actionID, reason string) bool {
	if reason == "" {
		reason = "cancelled"
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return resolveGateLocked(c.gates[actionID], OutcomeCancelled, reason)
}

// CancelAll cancels every pending review_pause or confirm_required gate.
func (c *ReviewPauseController) CancelAll(reason string) int {
	if reason == "" {
		reason = "stop"
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	count := 0
	for _, g := range c.gates {
		if resolveGateLocked(g, OutcomeCancelled, reason) {
			count++
		}
	}
	return count
}

// HandleUserYield cancels all pending gates when the user takes over input.
func (c *ReviewPauseController) HandleUserYield(reason string) int {
	if reason == "" {
		reason = "mouse_moved"
	}
	return c.CancelAll("yield:" + reason)
}

// HandleVoiceStop cancels all pending gates on a spoken "stop" command.
func (c *ReviewPauseController) HandleVoiceStop() int {
	return c.CancelAll("voice_stop")
}
