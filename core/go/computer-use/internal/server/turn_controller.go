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

package server

import (
	"context"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/adk-recipes/core/go/computer-use/internal/live"
)

// TurnControllerSnapshot is a JSON-serializable view of TurnController state
// exposed on GET /api/status.
type TurnControllerSnapshot struct {
	Active                      bool   `json:"active"`
	ActiveCount                 int32  `json:"active_count"`
	TurnID                      uint64 `json:"turn_id"`
	TurnSeq                     uint64 `json:"turn_seq"`
	TurnGen                     uint64 `json:"turn_gen"`
	LastCommittedReplaceTurnSeq uint64 `json:"last_committed_replace_turn_seq"`
}

// TurnController owns the Fast-Hands turn lifecycle state machine: active count,
// monotonic turn ID and generation, active cancellation and speculative commit
// gate tracking, and monotonic replace-turn sequence gating.
type TurnController struct {
	fastHandsActive             atomic.Int32
	backgroundActive            atomic.Int32
	fastHandsTurnGen            atomic.Uint64
	lastCommittedReplaceTurnSeq atomic.Uint64
	turnID                      atomic.Uint64
	nextIngressSeq              atomic.Uint64
	committedIngressSeq         atomic.Uint64
	lastCanceledTurnID          atomic.Uint64

	mu                 sync.Mutex
	activeTurnID       uint64
	activeTurnSeq      uint64
	activeCancel       context.CancelFunc
	activeGate         *live.TurnCommitGate
	activeInbox        *live.TurnInbox
	activeUtterance    string
	activeIsBackground bool

	// Unpromoted speculative turn (runs in parallel with DecisionsRouter while
	// fastHandsActive remains 0 until promoted).
	specGate   *live.TurnCommitGate
	specCancel context.CancelFunc
	specInbox  *live.TurnInbox
}

// TurnLease represents a single active turn acquisition from TurnController.
// Release is idempotent and safe to call on copies of TurnLease.
type TurnLease struct {
	ctrl         *TurnController
	turnID       uint64
	gen          uint64
	ingressSeq   uint64
	cancel       context.CancelFunc
	gate         *live.TurnCommitGate
	inbox        *live.TurnInbox
	isBackground bool
	once         *sync.Once
}

// TurnID returns the monotonic ID assigned to this turn lease.
func (l TurnLease) TurnID() uint64 { return l.turnID }

// Gen returns the TurnController generation assigned to this turn lease.
func (l TurnLease) Gen() uint64 { return l.gen }

// IngressSeq returns the monotonic ingress sequence associated with this turn lease.
func (l TurnLease) IngressSeq() uint64 { return l.ingressSeq }

// Inbox returns the per-turn TurnInbox created for this lease.
func (l TurnLease) Inbox() *live.TurnInbox { return l.inbox }

// IsBackground reports whether this lease belongs to a background watcher turn.
func (l TurnLease) IsBackground() bool { return l.isBackground }

// Release releases this turn lease idempotently, cancels its context, closes
// its TurnInbox, clears active metadata if this lease is still current, and
// returns true when the active turn count drops to 0.
func (l TurnLease) Release() bool {
	if l.ctrl == nil || l.once == nil {
		return false
	}
	droppedToZero := false
	l.once.Do(func() {
		l.inbox.Close()
		if l.cancel != nil {
			l.cancel()
		}
		l.ctrl.mu.Lock()
		if l.ctrl.activeTurnID == l.turnID {
			l.ctrl.activeTurnID = 0
			l.ctrl.activeTurnSeq = 0
			l.ctrl.activeCancel = nil
			l.ctrl.activeGate = nil
			l.ctrl.activeInbox = nil
			l.ctrl.activeUtterance = ""
			l.ctrl.activeIsBackground = false
		}
		remaining := l.ctrl.fastHandsActive.Add(-1)
		if remaining < 0 {
			l.ctrl.fastHandsActive.CompareAndSwap(remaining, 0)
			remaining = 0
		}
		if l.isBackground {
			remBG := l.ctrl.backgroundActive.Add(-1)
			if remBG < 0 {
				l.ctrl.backgroundActive.CompareAndSwap(remBG, 0)
			}
		}
		droppedToZero = remaining == 0
		l.ctrl.mu.Unlock()
	})
	return droppedToZero
}

// NextIngressSeq allocates a strictly monotonic ingress sequence for an
// incoming user utterance so older out-of-order chokepoint evaluations never
// supersede a newer committed turn.
func (tc *TurnController) NextIngressSeq() uint64 {
	if tc == nil {
		return 0
	}
	return tc.nextIngressSeq.Add(1)
}

// CommittedIngressSeq returns the highest ingress sequence committed so far.
func (tc *TurnController) CommittedIngressSeq() uint64 {
	if tc == nil {
		return 0
	}
	return tc.committedIngressSeq.Load()
}

// RecordCommittedIngress monotonically advances the committed ingress sequence.
func (tc *TurnController) RecordCommittedIngress(seq uint64) {
	if tc == nil || seq == 0 {
		return
	}
	tc.recordCommittedIngressLocked(seq)
}

func (tc *TurnController) recordCommittedIngressLocked(seq uint64) {
	if seq == 0 {
		return
	}
	for {
		cur := tc.committedIngressSeq.Load()
		if seq <= cur {
			return
		}
		if tc.committedIngressSeq.CompareAndSwap(cur, seq) {
			return
		}
	}
}

func (tc *TurnController) recordCanceledTurnIDLocked(id uint64) {
	if id == 0 {
		return
	}
	for {
		cur := tc.lastCanceledTurnID.Load()
		if id <= cur {
			return
		}
		if tc.lastCanceledTurnID.CompareAndSwap(cur, id) {
			return
		}
	}
}

// WasTurnCanceled reports whether turnID was explicitly canceled or preempted
// rather than completing normally.
func (tc *TurnController) WasTurnCanceled(turnID uint64) bool {
	if tc == nil || turnID == 0 {
		return false
	}
	return tc.lastCanceledTurnID.Load() >= turnID
}

func makeTurnContext(parentCtx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	if timeout > 0 {
		return context.WithTimeout(parentCtx, timeout)
	}
	return context.WithCancel(parentCtx)
}

// BeginTurn starts a new active turn, optionally canceling any prior active or
// unpromoted speculative turn.
func (tc *TurnController) BeginTurn(
	turnSeq uint64,
	utterance string,
	parentCtx context.Context,
	timeout time.Duration,
	cancelPrior bool,
	gate *live.TurnCommitGate,
) (TurnLease, context.Context) {
	lease, ctx, _ := tc.TryBeginTurnForIngress(turnSeq, 0, utterance, parentCtx, timeout, cancelPrior, gate)
	return lease, ctx
}

// TryBeginTurnForIngress atomically starts a new active user turn unless a
// newer ingress sequence has already committed (when ingressSeq > 0).
func (tc *TurnController) TryBeginTurnForIngress(
	turnSeq uint64,
	ingressSeq uint64,
	utterance string,
	parentCtx context.Context,
	timeout time.Duration,
	cancelPrior bool,
	gate *live.TurnCommitGate,
) (TurnLease, context.Context, bool) {
	var (
		prevCancel context.CancelFunc
		prevGate   *live.TurnCommitGate
		prevInbox  *live.TurnInbox
		specCancel context.CancelFunc
		specGate   *live.TurnCommitGate
		specInbox  *live.TurnInbox
	)
	tc.mu.Lock()
	if ingressSeq > 0 && tc.committedIngressSeq.Load() > ingressSeq {
		tc.mu.Unlock()
		return TurnLease{}, nil, false
	}
	ctx, cancel := makeTurnContext(parentCtx, timeout)
	inbox := live.NewTurnInbox(gate == nil || gate.Approved())
	tc.fastHandsActive.Add(1)
	gen := tc.fastHandsTurnGen.Add(1)
	id := tc.turnID.Add(1)
	effectiveIngressSeq := ingressSeq
	if effectiveIngressSeq == 0 {
		effectiveIngressSeq = tc.nextIngressSeq.Add(1)
	}
	tc.recordCommittedIngressLocked(effectiveIngressSeq)
	if cancelPrior {
		if tc.activeCancel != nil || tc.activeGate != nil {
			tc.recordCanceledTurnIDLocked(tc.activeTurnID)
		}
		prevCancel = tc.activeCancel
		prevGate = tc.activeGate
		prevInbox = tc.activeInbox
		specCancel = tc.specCancel
		specGate = tc.specGate
		specInbox = tc.specInbox
		tc.specCancel = nil
		tc.specGate = nil
		tc.specInbox = nil
	}
	tc.activeTurnID = id
	tc.activeTurnSeq = turnSeq
	tc.activeCancel = cancel
	tc.activeGate = gate
	tc.activeInbox = inbox
	tc.activeUtterance = strings.TrimSpace(utterance)
	tc.activeIsBackground = false
	tc.mu.Unlock()

	prevInbox.Close()
	if prevGate != nil {
		prevGate.Reject("superseded")
	}
	if prevCancel != nil {
		prevCancel()
	}
	specInbox.Close()
	if specGate != nil {
		specGate.Reject("superseded")
	}
	if specCancel != nil {
		specCancel()
	}

	lease := TurnLease{
		ctrl:       tc,
		turnID:     id,
		gen:        gen,
		ingressSeq: effectiveIngressSeq,
		cancel:     cancel,
		gate:       gate,
		inbox:      inbox,
		once:       &sync.Once{},
	}
	return lease, ctx, true
}

// TryBeginIdleTurn atomically acquires the turn slot only when idle (0 -> 1)
// and no speculative turn is pending. Used for proactive turns that must never
// preempt a user or speculative turn.
func (tc *TurnController) TryBeginIdleTurn(
	turnSeq uint64,
	utterance string,
	parentCtx context.Context,
	timeout time.Duration,
	gate *live.TurnCommitGate,
) (TurnLease, context.Context, bool) {
	return tc.tryBeginIdleTurnWithBackground(turnSeq, utterance, parentCtx, timeout, gate, false)
}

// TryBeginBackgroundTurn atomically acquires the turn slot when idle (0 -> 1)
// and tags the lease as a background watcher turn so it never masquerades as
// an active user turn or hijacks incoming voice commands.
func (tc *TurnController) TryBeginBackgroundTurn(
	turnSeq uint64,
	utterance string,
	parentCtx context.Context,
	timeout time.Duration,
	gate *live.TurnCommitGate,
) (TurnLease, context.Context, bool) {
	return tc.tryBeginIdleTurnWithBackground(turnSeq, utterance, parentCtx, timeout, gate, true)
}

func (tc *TurnController) tryBeginIdleTurnWithBackground(
	turnSeq uint64,
	utterance string,
	parentCtx context.Context,
	timeout time.Duration,
	gate *live.TurnCommitGate,
	isBackground bool,
) (TurnLease, context.Context, bool) {
	tc.mu.Lock()
	if tc.specGate != nil || !tc.fastHandsActive.CompareAndSwap(0, 1) {
		tc.mu.Unlock()
		return TurnLease{}, nil, false
	}
	if isBackground {
		tc.backgroundActive.Add(1)
	}
	ctx, cancel := makeTurnContext(parentCtx, timeout)
	inbox := live.NewTurnInbox(false)
	gen := tc.fastHandsTurnGen.Add(1)
	id := tc.turnID.Add(1)
	tc.activeTurnID = id
	tc.activeTurnSeq = turnSeq
	tc.activeCancel = cancel
	tc.activeGate = gate
	tc.activeInbox = inbox
	tc.activeUtterance = strings.TrimSpace(utterance)
	tc.activeIsBackground = isBackground
	tc.mu.Unlock()

	lease := TurnLease{
		ctrl:         tc,
		turnID:       id,
		gen:          gen,
		cancel:       cancel,
		gate:         gate,
		inbox:        inbox,
		isBackground: isBackground,
		once:         &sync.Once{},
	}
	return lease, ctx, true
}

// HasActiveUserTurn reports whether at least one non-background user/proactive
// turn is currently active (excludes background canvas watcher leases).
func (tc *TurnController) HasActiveUserTurn() bool {
	if tc == nil {
		return false
	}
	tc.mu.Lock()
	defer tc.mu.Unlock()
	return tc.fastHandsActive.Load() > tc.backgroundActive.Load()
}

// CancelBackgroundWatcher cancels ONLY an active background watcher lease,
// leaving any user or speculative turn untouched.
func (tc *TurnController) CancelBackgroundWatcher(reason string) bool {
	if tc == nil {
		return false
	}
	if reason == "" {
		reason = "background_canceled"
	}
	tc.mu.Lock()
	if !tc.activeIsBackground {
		tc.mu.Unlock()
		return false
	}
	cancel := tc.activeCancel
	gate := tc.activeGate
	inbox := tc.activeInbox
	tc.activeCancel = nil
	tc.activeGate = nil
	tc.activeInbox = nil
	tc.activeIsBackground = false
	tc.mu.Unlock()

	inbox.Close()
	if gate != nil {
		gate.Reject(reason)
	}
	if cancel != nil {
		cancel()
	}
	return gate != nil || cancel != nil
}

// ActiveInbox returns the TurnInbox of the currently active committed turn, or nil when idle.
func (tc *TurnController) ActiveInbox() *live.TurnInbox {
	if tc == nil {
		return nil
	}
	tc.mu.Lock()
	inbox := tc.activeInbox
	tc.mu.Unlock()
	return inbox
}

// tryRegisterSpeculative registers an unpromoted speculative turn while idle
// without incrementing fastHandsActive, and bumps fastHandsTurnGen so any prior
// turn's capturedTurnGen can never match or cancel this speculative turn.
// Returns false if busy or another speculative turn is already registered.
func (tc *TurnController) tryRegisterSpeculative(
	gate *live.TurnCommitGate,
	cancel context.CancelFunc,
	inbox *live.TurnInbox,
) bool {
	if tc == nil || gate == nil || cancel == nil {
		return false
	}
	if tc.fastHandsActive.Load() != 0 {
		return false
	}
	tc.mu.Lock()
	defer tc.mu.Unlock()
	if tc.fastHandsActive.Load() != 0 || tc.specGate != nil {
		return false
	}
	if inbox == nil {
		inbox = live.NewTurnInbox(false)
	}
	tc.fastHandsTurnGen.Add(1)
	tc.specGate = gate
	tc.specCancel = cancel
	tc.specInbox = inbox
	return true
}

// clearSpeculative removes an unpromoted speculative turn if it is still registered.
func (tc *TurnController) clearSpeculative(gate *live.TurnCommitGate) {
	if tc == nil || gate == nil {
		return
	}
	var inbox *live.TurnInbox
	tc.mu.Lock()
	if tc.specGate == gate {
		tc.specGate = nil
		tc.specCancel = nil
		inbox = tc.specInbox
		tc.specInbox = nil
	}
	tc.mu.Unlock()
	inbox.Close()
}

// tryPromoteSpeculative atomically promotes a registered speculative turn into
// the committed active turn slot (fastHandsActive 0 -> 1). Returns false if
// another turn preempted, the session stopped, or the gate was already rejected.
func (tc *TurnController) tryPromoteSpeculative(
	turnSeq uint64,
	utterance string,
	gate *live.TurnCommitGate,
	cancel context.CancelFunc,
) (TurnLease, bool) {
	return tc.tryPromoteSpeculativeWithDeep(turnSeq, utterance, gate, cancel, false)
}

// tryPromoteSpeculativeWithDeep atomically promotes a registered speculative
// turn into the committed active turn slot (fastHandsActive 0 -> 1), approving
// the commit gate with optional deep-reasoning promotion under tc.mu.
func (tc *TurnController) tryPromoteSpeculativeWithDeep(
	turnSeq uint64,
	utterance string,
	gate *live.TurnCommitGate,
	cancel context.CancelFunc,
	promoteDeep bool,
) (TurnLease, bool) {
	return tc.tryPromoteSpeculativeWithIngress(turnSeq, 0, utterance, gate, cancel, promoteDeep)
}

// tryPromoteSpeculativeWithIngress atomically promotes a registered speculative
// turn into the committed active turn slot unless a newer ingress sequence has
// already committed (when ingressSeq > 0).
func (tc *TurnController) tryPromoteSpeculativeWithIngress(
	turnSeq uint64,
	ingressSeq uint64,
	utterance string,
	gate *live.TurnCommitGate,
	cancel context.CancelFunc,
	promoteDeep bool,
) (TurnLease, bool) {
	if tc == nil || gate == nil || cancel == nil {
		return TurnLease{}, false
	}
	tc.mu.Lock()
	if ingressSeq > 0 && tc.committedIngressSeq.Load() > ingressSeq {
		tc.mu.Unlock()
		return TurnLease{}, false
	}
	if tc.specGate != gate || gate.Rejected() {
		tc.mu.Unlock()
		return TurnLease{}, false
	}
	if !tc.fastHandsActive.CompareAndSwap(0, 1) {
		tc.mu.Unlock()
		return TurnLease{}, false
	}
	if promoteDeep {
		gate.ApproveWithDeepReasoning()
	} else {
		gate.Approve()
	}
	if !gate.Approved() {
		tc.fastHandsActive.Add(-1)
		tc.specGate = nil
		tc.specCancel = nil
		specInbox := tc.specInbox
		tc.specInbox = nil
		tc.mu.Unlock()
		specInbox.Close()
		return TurnLease{}, false
	}
	gen := tc.fastHandsTurnGen.Add(1)
	id := tc.turnID.Add(1)
	effectiveIngressSeq := ingressSeq
	if effectiveIngressSeq == 0 {
		effectiveIngressSeq = tc.nextIngressSeq.Add(1)
	}
	tc.recordCommittedIngressLocked(effectiveIngressSeq)
	inbox := tc.specInbox
	if inbox == nil {
		inbox = live.NewTurnInbox(false)
	}
	inbox.SetAcceptsAppend(true)
	tc.specGate = nil
	tc.specCancel = nil
	tc.specInbox = nil
	tc.activeTurnID = id
	tc.activeTurnSeq = turnSeq
	tc.activeCancel = cancel
	tc.activeGate = gate
	tc.activeInbox = inbox
	tc.activeUtterance = strings.TrimSpace(utterance)
	tc.activeIsBackground = false
	tc.mu.Unlock()

	lease := TurnLease{
		ctrl:       tc,
		turnID:     id,
		gen:        gen,
		ingressSeq: effectiveIngressSeq,
		cancel:     cancel,
		gate:       gate,
		inbox:      inbox,
		once:       &sync.Once{},
	}
	return lease, true
}

// CancelActive cancels any active turn and any unpromoted speculative turn,
// rejecting undecided commit gates fail-closed before canceling contexts.
func (tc *TurnController) CancelActive(reason string) {
	if tc == nil {
		return
	}
	if reason == "" {
		reason = "canceled"
	}
	tc.mu.Lock()
	cancel := tc.activeCancel
	gate := tc.activeGate
	inbox := tc.activeInbox
	if cancel != nil || gate != nil {
		tc.recordCanceledTurnIDLocked(tc.activeTurnID)
	}
	tc.activeCancel = nil
	tc.activeGate = nil
	tc.activeInbox = nil
	tc.activeIsBackground = false
	specCancel := tc.specCancel
	specGate := tc.specGate
	specInbox := tc.specInbox
	tc.specCancel = nil
	tc.specGate = nil
	tc.specInbox = nil
	tc.mu.Unlock()

	if cancel != nil || specCancel != nil {
		log.Printf(
			"[adk-computer-use] turn_canceled reason=%s gen=%d active=%v spec=%v",
			reason,
			tc.fastHandsTurnGen.Load(),
			cancel != nil,
			specCancel != nil,
		)
	}
	inbox.Close()
	if gate != nil {
		gate.Reject(reason)
	}
	if cancel != nil {
		cancel()
	}
	specInbox.Close()
	if specGate != nil {
		specGate.Reject(reason)
	}
	if specCancel != nil {
		specCancel()
	}
}

// CancelActiveForGen cancels ONLY the committed active turn whose generation
// still equals expectedGen, never canceling a newer turn or an unpromoted
// speculative turn.
func (tc *TurnController) CancelActiveForGen(expectedGen uint64, reason string) bool {
	if tc == nil || expectedGen == 0 {
		return false
	}
	if reason == "" {
		reason = "canceled"
	}
	tc.mu.Lock()
	if tc.fastHandsTurnGen.Load() != expectedGen || tc.specGate != nil {
		tc.mu.Unlock()
		return false
	}
	cancel := tc.activeCancel
	gate := tc.activeGate
	inbox := tc.activeInbox
	if cancel != nil || gate != nil {
		tc.recordCanceledTurnIDLocked(tc.activeTurnID)
	}
	tc.activeCancel = nil
	tc.activeGate = nil
	tc.activeInbox = nil
	tc.mu.Unlock()

	inbox.Close()
	if gate != nil {
		gate.Reject(reason)
	}
	if cancel != nil {
		cancel()
	}
	return gate != nil || cancel != nil
}

// RecordReplaceTurnSeq monotonically records the latest committed replace/cancel
// turn sequence so older out-of-order voice clauses are dropped cleanly.
func (tc *TurnController) RecordReplaceTurnSeq(seq uint64) {
	if tc == nil || seq == 0 {
		return
	}
	for {
		cur := tc.lastCommittedReplaceTurnSeq.Load()
		if seq <= cur {
			return
		}
		if tc.lastCommittedReplaceTurnSeq.CompareAndSwap(cur, seq) {
			return
		}
	}
}

// IsStaleTurnSeq reports whether seq is strictly older than the latest
// committed replace/cancel turn sequence.
func (tc *TurnController) IsStaleTurnSeq(seq uint64) bool {
	if tc == nil {
		return false
	}
	return seq < tc.lastCommittedReplaceTurnSeq.Load()
}

// resetReplaceTurnSeq clears lastCommittedReplaceTurnSeq when a new session starts.
func (tc *TurnController) resetReplaceTurnSeq() {
	if tc == nil {
		return
	}
	tc.lastCommittedReplaceTurnSeq.Store(0)
}

// ResetSession cancels any active or speculative turn and resets per-session
// turn sequence state cleanly. Running goroutines release their own leases.
func (tc *TurnController) ResetSession() {
	if tc == nil {
		return
	}
	tc.mu.Lock()
	cancel := tc.activeCancel
	gate := tc.activeGate
	inbox := tc.activeInbox
	if cancel != nil || gate != nil {
		tc.recordCanceledTurnIDLocked(tc.activeTurnID)
	}
	tc.activeTurnID = 0
	tc.activeTurnSeq = 0
	tc.activeCancel = nil
	tc.activeGate = nil
	tc.activeInbox = nil
	tc.activeUtterance = ""
	tc.activeIsBackground = false
	specCancel := tc.specCancel
	specGate := tc.specGate
	specInbox := tc.specInbox
	tc.specCancel = nil
	tc.specGate = nil
	tc.specInbox = nil
	tc.lastCommittedReplaceTurnSeq.Store(0)
	tc.recordCommittedIngressLocked(tc.nextIngressSeq.Add(1))
	tc.mu.Unlock()

	inbox.Close()
	if gate != nil {
		gate.Reject("session_reset")
	}
	if cancel != nil {
		cancel()
	}
	specInbox.Close()
	if specGate != nil {
		specGate.Reject("session_reset")
	}
	if specCancel != nil {
		specCancel()
	}
}

// Active reports whether at least one committed Fast-Hands turn is running.
func (tc *TurnController) Active() bool {
	if tc == nil {
		return false
	}
	return tc.fastHandsActive.Load() > 0
}

// ActiveCount returns the current committed Fast-Hands active turn count.
func (tc *TurnController) ActiveCount() int32 {
	if tc == nil {
		return 0
	}
	return tc.fastHandsActive.Load()
}

// CurrentGen returns the latest TurnController turn generation.
func (tc *TurnController) CurrentGen() uint64 {
	if tc == nil {
		return 0
	}
	return tc.fastHandsTurnGen.Load()
}

// CurrentTurnID returns the ID of the currently active turn, or 0 when idle.
func (tc *TurnController) CurrentTurnID() uint64 {
	if tc == nil {
		return 0
	}
	tc.mu.Lock()
	defer tc.mu.Unlock()
	return tc.activeTurnID
}

// CommittedTurnCount returns the total monotonic count of committed turns.
func (tc *TurnController) CommittedTurnCount() uint64 {
	if tc == nil {
		return 0
	}
	return tc.turnID.Load()
}

// Snapshot returns a consistent point-in-time snapshot for /api/status.
func (tc *TurnController) Snapshot() TurnControllerSnapshot {
	if tc == nil {
		return TurnControllerSnapshot{}
	}
	tc.mu.Lock()
	id := tc.activeTurnID
	seq := tc.activeTurnSeq
	tc.mu.Unlock()
	cnt := tc.fastHandsActive.Load()
	return TurnControllerSnapshot{
		Active:                      cnt > 0,
		ActiveCount:                 cnt,
		TurnID:                      id,
		TurnSeq:                     seq,
		TurnGen:                     tc.fastHandsTurnGen.Load(),
		LastCommittedReplaceTurnSeq: tc.lastCommittedReplaceTurnSeq.Load(),
	}
}
