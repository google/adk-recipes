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
	"sync"
	"testing"
	"time"

	"github.com/google/adk-recipes/contrib/go/computer-use/internal/live"
)

func TestTurnControllerBeginPreemptAndIdempotentRelease(t *testing.T) {
	t.Parallel()
	var tc TurnController

	gate1 := live.NewTurnCommitGate()
	lease1, ctx1 := tc.BeginTurn(1, "open settings", context.Background(), 5*time.Second, true, gate1)
	if !tc.Active() || tc.ActiveCount() != 1 {
		t.Fatalf("expected active count=1, got active=%v count=%d", tc.Active(), tc.ActiveCount())
	}
	if lease1.TurnID() == 0 || lease1.Gen() == 0 {
		t.Fatalf("expected non-zero turnID/gen, got id=%d gen=%d", lease1.TurnID(), lease1.Gen())
	}
	if tc.CurrentTurnID() != lease1.TurnID() || tc.CurrentGen() != lease1.Gen() {
		t.Fatalf(
			"mismatch current id=%d gen=%d vs lease id=%d gen=%d",
			tc.CurrentTurnID(),
			tc.CurrentGen(),
			lease1.TurnID(),
			lease1.Gen(),
		)
	}

	// Preempting BeginTurn(cancelPrior=true) cancels ctx1 and rejects undecided gate1.
	gate2 := live.NewTurnCommitGate()
	lease2, ctx2 := tc.BeginTurn(2, "open docs", context.Background(), 5*time.Second, true, gate2)
	if ctx1.Err() == nil {
		t.Fatal("expected prior turn context to be canceled on preemption")
	}
	if !gate1.Rejected() || gate1.Reason() != "superseded" {
		t.Fatalf(
			"expected prior undecided gate rejected as superseded, rejected=%v reason=%q",
			gate1.Rejected(),
			gate1.Reason(),
		)
	}
	if ctx2.Err() != nil {
		t.Fatalf("expected new turn context alive, err=%v", ctx2.Err())
	}
	if tc.ActiveCount() != 2 || tc.CurrentTurnID() != lease2.TurnID() {
		t.Fatalf(
			"expected count=2 and currentTurnID=%d, got count=%d id=%d",
			lease2.TurnID(),
			tc.ActiveCount(),
			tc.CurrentTurnID(),
		)
	}

	// Releasing lease1 must NOT clear lease2's active metadata and must return false (count 2 -> 1).
	if lease1.Release() {
		t.Fatal("expected lease1.Release() to return false while lease2 is active")
	}
	if tc.ActiveCount() != 1 || tc.CurrentTurnID() != lease2.TurnID() {
		t.Fatalf("expected lease2 still current with count=1, got count=%d id=%d", tc.ActiveCount(), tc.CurrentTurnID())
	}

	// Idempotent Release on copy of lease1 must not decrement again.
	lease1Copy := lease1
	if lease1Copy.Release() {
		t.Fatal("expected duplicate Release() on copy to return false")
	}
	if tc.ActiveCount() != 1 {
		t.Fatalf("expected count to stay 1 after duplicate release, got %d", tc.ActiveCount())
	}

	// Releasing lease2 drops count to 0 and clears activeTurnID.
	if !lease2.Release() {
		t.Fatal("expected final lease2.Release() to return true")
	}
	if tc.Active() || tc.ActiveCount() != 0 || tc.CurrentTurnID() != 0 {
		t.Fatalf("expected idle after final release, snap=%+v", tc.Snapshot())
	}
	if lease2.Release() {
		t.Fatal("expected second lease2.Release() to return false")
	}
}

func TestTurnControllerTryBeginIdleTurnBusyGuard(t *testing.T) {
	t.Parallel()
	var tc TurnController

	lease1, ctx1, ok := tc.TryBeginIdleTurn(10, "proactive step", context.Background(), time.Second, nil)
	if !ok || ctx1 == nil {
		t.Fatal("expected TryBeginIdleTurn to succeed when idle")
	}
	if _, _, ok2 := tc.TryBeginIdleTurn(11, "concurrent proactive", context.Background(), time.Second, nil); ok2 {
		t.Fatal("expected TryBeginIdleTurn to fail while busy")
	}
	if !lease1.Release() {
		t.Fatal("expected lease1.Release() to return true")
	}

	lease3, _, ok3 := tc.TryBeginIdleTurn(12, "next idle step", context.Background(), time.Second, nil)
	if !ok3 {
		t.Fatal("expected TryBeginIdleTurn to succeed after release")
	}
	_ = lease3.Release()
}

func TestTurnControllerTryBeginIdleTurnBlockedByPendingSpeculative(t *testing.T) {
	t.Parallel()
	var tc TurnController

	specGate := live.NewTurnCommitGate()
	_, specCancel := context.WithCancel(context.Background())
	defer specCancel()
	if !tc.tryRegisterSpeculative(specGate, specCancel, nil) {
		t.Fatal("expected tryRegisterSpeculative to succeed when idle")
	}

	// While a speculative turn is registered, TryBeginIdleTurn MUST fail.
	if _, _, ok := tc.TryBeginIdleTurn(20, "proactive step", context.Background(), time.Second, nil); ok {
		t.Fatal("expected TryBeginIdleTurn to return false while speculative turn is registered")
	}
	if tc.Active() || tc.ActiveCount() != 0 {
		t.Fatalf("expected ActiveCount==0 after blocked TryBeginIdleTurn, snap=%+v", tc.Snapshot())
	}

	// Once cleared, TryBeginIdleTurn succeeds.
	tc.clearSpeculative(specGate)
	lease, _, ok := tc.TryBeginIdleTurn(21, "proactive after clear", context.Background(), time.Second, nil)
	if !ok {
		t.Fatal("expected TryBeginIdleTurn to succeed after clearSpeculative")
	}
	_ = lease.Release()

	// Register another speculative turn and reject via CancelActive -> TryBeginIdleTurn succeeds.
	specGate2 := live.NewTurnCommitGate()
	_, specCancel2 := context.WithCancel(context.Background())
	if !tc.tryRegisterSpeculative(specGate2, specCancel2, nil) {
		t.Fatal("expected second tryRegisterSpeculative to succeed when idle")
	}
	if _, _, ok := tc.TryBeginIdleTurn(22, "blocked again", context.Background(), time.Second, nil); ok {
		t.Fatal("expected TryBeginIdleTurn to return false while second speculative turn is registered")
	}
	tc.CancelActive("stop_all")
	if !specGate2.Rejected() || specGate2.Reason() != "stop_all" {
		t.Fatalf(
			"expected specGate2 rejected with stop_all, rejected=%v reason=%q",
			specGate2.Rejected(),
			specGate2.Reason(),
		)
	}
	lease2, _, ok2 := tc.TryBeginIdleTurn(23, "proactive after cancel", context.Background(), time.Second, nil)
	if !ok2 {
		t.Fatal("expected TryBeginIdleTurn to succeed after CancelActive cleared speculative turn")
	}
	_ = lease2.Release()
}

func TestTurnControllerTryPromoteSpeculativeApprovesAtomically(t *testing.T) {
	t.Parallel()
	var tc TurnController

	specGate := live.NewTurnCommitGate()
	specInbox := live.NewTurnInbox(false)
	_, specCancel := context.WithCancel(context.Background())
	if !tc.tryRegisterSpeculative(specGate, specCancel, specInbox) {
		t.Fatal("expected tryRegisterSpeculative to succeed")
	}
	if specInbox.AcceptsAppend() {
		t.Fatal("unpromoted speculative inbox must not accept appends")
	}
	lease, promoted := tc.tryPromoteSpeculative(30, "click button", specGate, specCancel)
	if !promoted {
		t.Fatal("expected tryPromoteSpeculative to succeed")
	}
	if !specInbox.AcceptsAppend() || lease.Inbox() != specInbox || tc.ActiveInbox() != specInbox {
		t.Fatal("promoted speculative lease must atomically enable and expose specInbox")
	}
	// Gate MUST already be Approved immediately upon promotion so a concurrent
	// CancelActive/BeginTurn cannot reject it before Approve runs.
	if !specGate.Approved() || specGate.Rejected() {
		t.Fatalf(
			"expected specGate approved atomically on promotion, approved=%v rejected=%v",
			specGate.Approved(),
			specGate.Rejected(),
		)
	}
	// Subsequent CancelActive cannot flip an already-approved gate to rejected.
	tc.CancelActive("later_cancel")
	if !specGate.Approved() || specGate.Rejected() {
		t.Fatalf(
			"expected approved gate to remain approved after CancelActive, approved=%v rejected=%v",
			specGate.Approved(),
			specGate.Rejected(),
		)
	}
	if !lease.Release() {
		t.Fatal("expected lease.Release() to drop active count to 0")
	}
}

func TestTurnControllerCancelActiveRejectsGateAndSpeculative(t *testing.T) {
	t.Parallel()
	var tc TurnController

	gate := live.NewTurnCommitGate()
	lease, ctx := tc.BeginTurn(3, "delete draft", context.Background(), 5*time.Second, true, gate)
	tc.CancelActive("user_stop")

	if ctx.Err() == nil {
		t.Fatal("expected CancelActive to cancel active turn context")
	}
	if !gate.Rejected() || gate.Reason() != "user_stop" {
		t.Fatalf(
			"expected CancelActive to reject undecided gate with reason=user_stop, rejected=%v reason=%q",
			gate.Rejected(),
			gate.Reason(),
		)
	}
	_ = lease.Release()

	// Unpromoted speculative turn stays Active()==false until promoted, and CancelActive rejects it too.
	specGate := live.NewTurnCommitGate()
	specCtx, specCancel := context.WithCancel(context.Background())
	if !tc.tryRegisterSpeculative(specGate, specCancel, nil) {
		t.Fatal("expected tryRegisterSpeculative to succeed when idle")
	}
	if tc.Active() || tc.ActiveCount() != 0 {
		t.Fatalf("expected unpromoted speculative turn to keep Active()==false, snap=%+v", tc.Snapshot())
	}
	// Duplicate speculative registration is rejected.
	if tc.tryRegisterSpeculative(live.NewTurnCommitGate(), func() {}, nil) {
		t.Fatal("expected duplicate speculative registration to return false")
	}
	tc.CancelActive("stop_all")
	if !specGate.Rejected() || specGate.Reason() != "stop_all" || specCtx.Err() == nil {
		t.Fatalf(
			"expected CancelActive to reject+cancel speculative turn, rejected=%v reason=%q err=%v",
			specGate.Rejected(),
			specGate.Reason(),
			specCtx.Err(),
		)
	}
	if _, promoted := tc.tryPromoteSpeculative(4, "hello", specGate, specCancel); promoted {
		t.Fatal("expected canceled speculative turn NOT to promote")
	}
}

func TestTurnControllerStaleTurnSeqAndResetSession(t *testing.T) {
	t.Parallel()
	var tc TurnController

	if tc.IsStaleTurnSeq(1) {
		t.Fatal("expected seq=1 not stale initially")
	}
	tc.RecordReplaceTurnSeq(5)
	// Recording a lower seq must not regress the monotonic watermark.
	tc.RecordReplaceTurnSeq(3)
	if !tc.IsStaleTurnSeq(4) || !tc.IsStaleTurnSeq(1) {
		t.Fatal("expected seq < 5 to be stale")
	}
	if tc.IsStaleTurnSeq(5) || tc.IsStaleTurnSeq(6) {
		t.Fatal("expected seq >= 5 not to be stale")
	}

	gate := live.NewTurnCommitGate()
	lease, ctx := tc.BeginTurn(6, "active turn", context.Background(), 5*time.Second, true, gate)
	snap := tc.Snapshot()
	if !snap.Active || snap.TurnSeq != 6 || snap.LastCommittedReplaceTurnSeq != 5 {
		t.Fatalf("unexpected snapshot: %+v", snap)
	}

	tc.ResetSession()
	if ctx.Err() == nil || !gate.Rejected() {
		t.Fatalf(
			"expected ResetSession to cancel active turn and reject gate, err=%v rejected=%v",
			ctx.Err(),
			gate.Rejected(),
		)
	}
	if tc.IsStaleTurnSeq(1) {
		t.Fatal("expected ResetSession to clear stale turnSeq watermark")
	}
	if !lease.Release() {
		t.Fatal("expected lease.Release() after ResetSession to drop count to 0")
	}
}

func TestTurnControllerConcurrentPreemptionRace(t *testing.T) {
	t.Parallel()
	var tc TurnController

	const workers = 24
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		i := i
		go func() {
			defer wg.Done()
			gate := live.NewTurnCommitGate()
			lease, _ := tc.BeginTurn(uint64(i+1), "concurrent turn", context.Background(), time.Second, true, gate)
			if i%3 == 0 {
				tc.RecordReplaceTurnSeq(uint64(i + 1))
			}
			_ = tc.Snapshot()
			if i%4 == 0 {
				tc.CancelActive("race_cancel")
			}
			if i%5 == 0 {
				tc.ResetSession()
			}
			_ = lease.Release()
			_ = lease.Release() // idempotent
		}()
	}
	wg.Wait()
	if tc.Active() || tc.ActiveCount() != 0 || tc.CurrentTurnID() != 0 {
		t.Fatalf("expected clean idle state after concurrent preemption, snap=%+v", tc.Snapshot())
	}
}

func TestTurnControllerSpeculativeGenIsolationAndCancelActiveForGen(t *testing.T) {
	t.Parallel()
	var tc TurnController

	// Turn 1 commits and completes at gen1.
	lease1, ctx1 := tc.BeginTurn(1, "turn 1", context.Background(), time.Second, true, nil)
	gen1 := lease1.Gen()
	if !tc.CancelActiveForGen(gen1, "stt_shadow_noise") {
		t.Fatal("expected CancelActiveForGen(gen1) to cancel active Turn 1")
	}
	if ctx1.Err() == nil {
		t.Fatal("expected Turn 1 ctx canceled by CancelActiveForGen(gen1)")
	}
	lease1.Release()

	// Turn 2 registers speculatively while idle -> MUST bump CurrentGen() past gen1.
	specGate := live.NewTurnCommitGate()
	specCtx, specCancel := context.WithCancel(context.Background())
	defer specCancel()
	if !tc.tryRegisterSpeculative(specGate, specCancel, nil) {
		t.Fatal("expected tryRegisterSpeculative to succeed when idle")
	}
	if tc.CurrentGen() == gen1 {
		t.Fatalf("expected tryRegisterSpeculative to bump CurrentGen() past prior gen=%d", gen1)
	}
	// Late Shadow STT NOISE from Turn 1 (using gen1) MUST NOT cancel Turn 2's speculative turn!
	if tc.CancelActiveForGen(gen1, "stt_shadow_noise") {
		t.Fatal("stale CancelActiveForGen(gen1) must return false after new speculative turn registered")
	}
	// Even CancelActiveForGen with the speculative gen itself must never cancel an unpromoted speculative turn.
	if tc.CancelActiveForGen(tc.CurrentGen(), "stt_shadow_noise") {
		t.Fatal("CancelActiveForGen must never cancel an unpromoted speculative turn")
	}
	if specGate.Rejected() || specCtx.Err() != nil {
		t.Fatalf(
			"speculative turn must remain alive after stale CancelActiveForGen, rejected=%v err=%v",
			specGate.Rejected(),
			specCtx.Err(),
		)
	}
	tc.clearSpeculative(specGate)
}

func TestTurnControllerTryPromoteSpeculativeRaceNoLeaseLeak(t *testing.T) {
	t.Parallel()
	var tc TurnController

	for i := 0; i < 400; i++ {
		gate := live.NewTurnCommitGate()
		_, cancel := context.WithCancel(context.Background())
		if !tc.tryRegisterSpeculative(gate, cancel, nil) {
			cancel()
			t.Fatalf("iter %d: tryRegisterSpeculative failed while idle (active=%d)", i, tc.ActiveCount())
		}

		start := make(chan struct{})
		var (
			wg       sync.WaitGroup
			lease    TurnLease
			promoted bool
		)
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			gate.Reject("concurrent_stop")
		}()
		go func() {
			defer wg.Done()
			<-start
			lease, promoted = tc.tryPromoteSpeculative(uint64(i+1), "open settings", gate, cancel)
		}()
		close(start)
		wg.Wait()

		if promoted {
			if !gate.Approved() {
				t.Fatalf("iter %d: promoted lease MUST have gate.Approved()==true", i)
			}
			if tc.ActiveCount() != 1 {
				t.Fatalf("iter %d: promoted lease must have ActiveCount()==1, got %d", i, tc.ActiveCount())
			}
			lease.Release()
		} else {
			if tc.ActiveCount() != 0 {
				t.Fatalf("iter %d: failed promotion leaked fastHandsActive=%d", i, tc.ActiveCount())
			}
			if tc.CurrentTurnID() != 0 {
				t.Fatalf("iter %d: failed promotion mutated activeTurnID=%d", i, tc.CurrentTurnID())
			}
			tc.clearSpeculative(gate)
			cancel()
		}
		if tc.ActiveCount() != 0 {
			t.Fatalf("iter %d: expected ActiveCount()==0 at end of iter, got %d", i, tc.ActiveCount())
		}
	}
}

func TestTurnControllerInboxAppendRetractAndCorrect(t *testing.T) {
	t.Parallel()
	var tc TurnController
	lease, _ := tc.BeginTurn(1, "open mail", context.Background(), time.Minute, true, nil)
	defer lease.Release()

	inbox := tc.ActiveInbox()
	if inbox == nil || inbox != lease.Inbox() {
		t.Fatalf("expected ActiveInbox() == lease.Inbox(), got active=%v lease=%v", inbox, lease.Inbox())
	}
	idNoise, ok := inbox.Append("misheard noise", live.AppendDirectiveOptions{})
	if !ok || idNoise == 0 {
		t.Fatalf("Append(noise) = (%d, %v), want (>0, true)", idNoise, ok)
	}
	idDraft, ok := inbox.Append("also check draft", live.AppendDirectiveOptions{})
	if !ok || idDraft == 0 {
		t.Fatalf("Append(draft) = (%d, %v), want (>0, true)", idDraft, ok)
	}

	// Wrong entry IDs must fail cleanly.
	if inbox.Retract(idDraft + 99) {
		t.Fatal("Retract with unknown entryID must return false")
	}
	if inbox.CorrectWithOptions(idDraft+99, "also check inbox", true) {
		t.Fatal("CorrectWithOptions with unknown entryID must return false")
	}

	// Exact entryIDs retract and correct in-place cleanly before Drain.
	if !inbox.Retract(idNoise) {
		t.Fatal("expected Retract to remove queued noise")
	}
	if !inbox.CorrectWithOptions(idDraft, "also check AcmeTool inbox", true) {
		t.Fatal("expected CorrectWithOptions to patch queued clause")
	}

	dirs := inbox.Drain()
	if !inbox.TakePromoteDeep() {
		t.Fatal("expected CorrectWithOptions(..., true) to set promoteDeep")
	}
	if len(dirs) != 1 || dirs[0].CleanGoalText != "also check AcmeTool inbox" {
		t.Fatalf("Drain() = %+v, want [also check AcmeTool inbox]", dirs)
	}

	// Even AFTER Drain, CorrectWithOptions queues a structured correction and Retract queues a retraction.
	if !inbox.CorrectWithOptions(idDraft, "also check AcmeTool billing", false) {
		t.Fatal("expected post-drain CorrectWithOptions to enqueue correction")
	}
	corrDirs := inbox.Drain()
	if len(corrDirs) != 1 || corrDirs[0].Kind != live.DirectiveCorrection ||
		corrDirs[0].CleanGoalText != "also check AcmeTool billing" {
		t.Fatalf("post-drain correction = %+v", corrDirs)
	}

	// After Close (or Release), further Retract/Correct/Append return false.
	lease.Release()
	if inbox.Retract(idDraft) || inbox.Correct(idDraft, "other") {
		t.Fatal("expected Retract/Correct after Release to return false")
	}
	if tc.ActiveInbox() != nil {
		t.Fatal("expected ActiveInbox() == nil after Release")
	}
}
