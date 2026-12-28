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
	"sync"
)

// ErrTurnCommitRejected is returned by TurnCommitGate.Wait when a speculative
// turn is rejected (e.g. ambient chatter, fastpath handled, or superseded)
// before committing any OS side effects, overlays, transcripts, or history.
var ErrTurnCommitRejected = errors.New("turn commit rejected")

// TurnCommitGate coordinates speculative turn execution with asynchronous
// routing / classification (e.g. DecisionsRouter). Frame capture, prompt
// construction, and LLM streaming may proceed before the gate resolves, while
// every mutating tool call, overlay, transcript, and history write blocks on
// Wait(ctx) so a rejected speculative turn has zero externally visible effects.
type TurnCommitGate struct {
	mu          sync.Mutex
	decided     bool
	approved    bool
	promoteDeep bool
	reason      string
	done        chan struct{}
}

// NewTurnCommitGate creates an unresolved TurnCommitGate.
func NewTurnCommitGate() *TurnCommitGate {
	return &TurnCommitGate{
		done: make(chan struct{}),
	}
}

// Approve marks the gate approved and unblocks all current and future waiters
// with nil. It is idempotent; if the gate was already decided, Approve is a no-op.
func (g *TurnCommitGate) Approve() {
	if g == nil {
		return
	}
	g.mu.Lock()
	if g.decided {
		g.mu.Unlock()
		return
	}
	g.decided = true
	g.approved = true
	close(g.done)
	g.mu.Unlock()
}

// ApproveWithDeepReasoning marks the gate approved with deep-reasoning
// promotion enabled atomically before unblocking waiters. It is idempotent;
// if the gate was already decided, ApproveWithDeepReasoning is a no-op.
func (g *TurnCommitGate) ApproveWithDeepReasoning() {
	if g == nil {
		return
	}
	g.mu.Lock()
	if g.decided {
		g.mu.Unlock()
		return
	}
	g.decided = true
	g.approved = true
	g.promoteDeep = true
	close(g.done)
	g.mu.Unlock()
}

// PromoteDeep reports whether the gate was approved with deep-reasoning
// promotion enabled (nil gate returns false).
func (g *TurnCommitGate) PromoteDeep() bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.promoteDeep
}

// Reject marks the gate rejected with reason and unblocks all current and
// future waiters with ErrTurnCommitRejected. It is idempotent; if the gate was
// already decided, Reject is a no-op.
func (g *TurnCommitGate) Reject(reason string) {
	if g == nil {
		return
	}
	g.mu.Lock()
	if g.decided {
		g.mu.Unlock()
		return
	}
	g.decided = true
	g.approved = false
	g.reason = reason
	close(g.done)
	g.mu.Unlock()
}

// Wait blocks until the gate is Approved, Rejected, or ctx is done.
// A nil gate is treated as immediately approved.
func (g *TurnCommitGate) Wait(ctx context.Context) error {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	if g.decided {
		approved, reason := g.approved, g.reason
		g.mu.Unlock()
		return formatCommitGateOutcome(approved, reason)
	}
	done := g.done
	g.mu.Unlock()

	select {
	case <-done:
		g.mu.Lock()
		approved, reason := g.approved, g.reason
		g.mu.Unlock()
		return formatCommitGateOutcome(approved, reason)
	case <-ctx.Done():
		return ctx.Err()
	}
}

func formatCommitGateOutcome(approved bool, reason string) error {
	if approved {
		return nil
	}
	if reason != "" {
		return fmt.Errorf("%w: %s", ErrTurnCommitRejected, reason)
	}
	return ErrTurnCommitRejected
}

// Approved reports whether the gate has been approved (nil gate returns true).
func (g *TurnCommitGate) Approved() bool {
	if g == nil {
		return true
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.decided && g.approved
}

// Rejected reports whether the gate has been rejected (nil gate returns false).
func (g *TurnCommitGate) Rejected() bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.decided && !g.approved
}

// Reason returns the rejection reason if rejected, or empty string otherwise.
func (g *TurnCommitGate) Reason() string {
	if g == nil {
		return ""
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.reason
}
