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
	"fmt"
	"sync"
	"time"

	"github.com/google/adk-recipes/contrib/go/computer-use/internal/protocol"
)

// --- RunawayGuard ---

const runawaySandboxMaxConsecutiveMutating = 300

type charEvent struct {
	at    time.Time
	count int
}

// RunawayGuard enforces per-second action and typing budgets and requires
// confirmation after N consecutive mutating actions without user input.
type RunawayGuard struct {
	mu                     sync.Mutex
	maxActionsPerS         int
	maxCharsPerS           int
	maxConsecutiveMutating int
	clock                  func() time.Time
	actionTimes            []time.Time
	charEvents             []charEvent
	consecutiveMutating    int
}

// RunawayConfig configures RunawayGuard limits. Zero values select defaults.
type RunawayConfig struct {
	MaxActionsPerS         int
	MaxCharsPerS           int
	MaxConsecutiveMutating int
	Clock                  func() time.Time
}

// NewRunawayGuard creates a thread-safe RunawayGuard (defaults: 30 actions/s,
// 4000 chars/s, 100 consecutive mutating actions).
func NewRunawayGuard(cfg RunawayConfig) *RunawayGuard {
	if cfg.MaxActionsPerS <= 0 {
		cfg.MaxActionsPerS = 30
	}
	if cfg.MaxCharsPerS <= 0 {
		cfg.MaxCharsPerS = 4000
	}
	if cfg.MaxConsecutiveMutating <= 0 {
		cfg.MaxConsecutiveMutating = 100
	}
	if cfg.Clock == nil {
		cfg.Clock = time.Now
	}
	return &RunawayGuard{
		maxActionsPerS:         cfg.MaxActionsPerS,
		maxCharsPerS:           cfg.MaxCharsPerS,
		maxConsecutiveMutating: cfg.MaxConsecutiveMutating,
		clock:                  cfg.Clock,
	}
}

// ConsecutiveMutating returns the current consecutive mutating action count.
func (g *RunawayGuard) ConsecutiveMutating() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.consecutiveMutating
}

// NoteUserInput resets the consecutive mutating counter when the user acts.
func (g *RunawayGuard) NoteUserInput() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.consecutiveMutating = 0
}

func (g *RunawayGuard) pruneLocked(now time.Time) {
	cutoff := now.Add(-time.Second)
	ai := 0
	for ai < len(g.actionTimes) && !g.actionTimes[ai].After(cutoff) {
		ai++
	}
	if ai > 0 {
		g.actionTimes = append(g.actionTimes[:0], g.actionTimes[ai:]...)
	}

	ci := 0
	for ci < len(g.charEvents) && !g.charEvents[ci].at.After(cutoff) {
		ci++
	}
	if ci > 0 {
		g.charEvents = append(g.charEvents[:0], g.charEvents[ci:]...)
	}
}

// CheckAndRecord enforces rate/count budgets and records allowed actions.
func (g *RunawayGuard) CheckAndRecord(cmd protocol.ActionCommand) *protocol.SafetyVerdict {
	return g.CheckAndRecordWithLimit(cmd, 0)
}

// CheckAndRecordWithLimit enforces rate/count budgets and records allowed actions,
// allowing callers (e.g. sandboxed osworld_bridge minimal-mode sessions) to raise
// the consecutive mutating action ceiling above the default limit.
func (g *RunawayGuard) CheckAndRecordWithLimit(
	cmd protocol.ActionCommand,
	maxConsecutiveOverride int,
) *protocol.SafetyVerdict {
	if isNonMutatingAction(cmd) {
		return nil
	}

	g.mu.Lock()
	defer g.mu.Unlock()

	now := g.clock()
	g.pruneLocked(now)

	isSafeNav := IsSafeNavigationAction(cmd) || isReadOnlyRunShellAction(cmd)
	skipActionCount := cmd.SkipRunawayActionCount
	limit := g.maxConsecutiveMutating
	if maxConsecutiveOverride > limit {
		limit = maxConsecutiveOverride
	}
	if !skipActionCount {
		if !isSafeNav && g.consecutiveMutating >= limit {
			return &protocol.SafetyVerdict{
				Tier: protocol.TierConfirmRequired,
				Reason: fmt.Sprintf(
					"runaway guard: %d consecutive mutating actions without new user input",
					limit,
				),
				Source:        protocol.SourceLocalRule,
				Probabilities: map[string]float64{},
				ActionID:      cmd.ID,
				Summary:       "Pause and confirm before continuing automated actions",
			}
		}

		if len(g.actionTimes) >= g.maxActionsPerS {
			return &protocol.SafetyVerdict{
				Tier:          protocol.TierBlock,
				Reason:        fmt.Sprintf("runaway guard: exceeded %d actions/s", g.maxActionsPerS),
				Source:        protocol.SourceLocalRule,
				Probabilities: map[string]float64{},
				ActionID:      cmd.ID,
				Summary:       "Action rate limit exceeded",
			}
		}
	}

	typedChars := 0
	if cmd.Kind == protocol.ActionTypeText {
		typedChars = len([]rune(asString(cmd.Args["text"])))
		recentChars := 0
		for _, ev := range g.charEvents {
			recentChars += ev.count
		}
		if recentChars+typedChars > g.maxCharsPerS {
			return &protocol.SafetyVerdict{
				Tier:          protocol.TierBlock,
				Reason:        fmt.Sprintf("runaway guard: exceeded %d chars/s", g.maxCharsPerS),
				Source:        protocol.SourceLocalRule,
				Probabilities: map[string]float64{},
				ActionID:      cmd.ID,
				Summary:       "Typing rate limit exceeded",
			}
		}
	}

	if !skipActionCount {
		g.actionTimes = append(g.actionTimes, now)
	}
	if typedChars > 0 {
		g.charEvents = append(g.charEvents, charEvent{at: now, count: typedChars})
	}
	if !isSafeNav && !skipActionCount {
		g.consecutiveMutating++
	}
	return nil
}
