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

package actions

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/core/go/computer-use/internal/safety"
)

type funcSafetyBackend struct {
	fn func(ctx context.Context, sctx safety.Context) protocol.SafetyVerdict
}

func (f funcSafetyBackend) Evaluate(ctx context.Context, sctx safety.Context) protocol.SafetyVerdict {
	return f.fn(ctx, sctx)
}

func TestExecutorMutationHoldRefCountZeroAllocAndCancel(t *testing.T) {
	var sent atomic.Int32
	br := &fakeBridge{
		connected: true,
		sendActionFn: func(_ context.Context, _ protocol.ActionCommand) (ActionAck, error) {
			sent.Add(1)
			return ActionAck{OK: true}, nil
		},
	}
	exec := NewExecutor(Config{
		Bridge:       br,
		Safety:       safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		DedupeWindow: time.Nanosecond,
	})

	// 1. 0-alloc fast path when holdCount == 0.
	ctx := context.Background()
	allocs := testing.AllocsPerRun(50, func() {
		if err := exec.WaitMutationHold(ctx); err != nil {
			t.Fatalf("WaitMutationHold fast path error: %v", err)
		}
	})
	if allocs != 0 {
		t.Fatalf("WaitMutationHold fast path allocs = %v, want 0", allocs)
	}

	// 2. Reference counting + idempotent release: two holds require both releases.
	rel1 := exec.HoldMutations()
	rel2 := exec.HoldMutations()

	// Non-mutating wait action must NOT block on mutation hold.
	waitRes := exec.Execute(ctx, protocol.ActionCommand{
		Kind: protocol.ActionWait,
		Args: map[string]any{"duration_ms": 1},
	})
	if !waitRes.OK {
		t.Fatalf("non-mutating wait failed under hold: %+v", waitRes)
	}

	// Mutating click blocks until BOTH holds release.
	clickDone := make(chan Result, 1)
	go func() {
		clickDone <- exec.Execute(ctx, protocol.ActionCommand{
			Kind: protocol.ActionClick,
			Args: map[string]any{"x": 100, "y": 100},
		})
	}()

	// Releasing rel1 twice (idempotent sync.Once) must still keep rel2 active.
	rel1()
	rel1()
	select {
	case res := <-clickDone:
		t.Fatalf("click committed while second hold still active: %+v", res)
	case <-time.After(40 * time.Millisecond):
	}

	rel2()
	select {
	case res := <-clickDone:
		if !res.OK {
			t.Fatalf("click failed after all holds released: %+v", res)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("timed out waiting for click after holds released")
	}

	// 3. Context cancellation while held aborts without ever committing.
	beforeSent := sent.Load()
	rel3 := exec.HoldMutations()
	cctx, cancel := context.WithCancel(context.Background())
	cancelDone := make(chan Result, 1)
	go func() {
		cancelDone <- exec.Execute(cctx, protocol.ActionCommand{
			Kind: protocol.ActionClick,
			Args: map[string]any{"x": 200, "y": 200},
		})
	}()
	time.Sleep(20 * time.Millisecond)
	cancel()
	rel3()

	select {
	case res := <-cancelDone:
		if res.OK || res.Status != "cancelled" {
			t.Fatalf("expected cancelled result on ctx cancel while held, got %+v", res)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("timed out waiting for cancelled click")
	}
	if got := sent.Load(); got != beforeSent {
		t.Fatalf("cancelled click committed to bridge: sent %d -> %d", beforeSent, got)
	}
}

func TestMutationHoldAcquiredDuringSafetyEvaluateBlocksAndCancels(t *testing.T) {
	t.Run("BlocksUntilReleased", func(t *testing.T) {
		var sent atomic.Int32
		br := &fakeBridge{
			connected: true,
			sendActionFn: func(_ context.Context, _ protocol.ActionCommand) (ActionAck, error) {
				sent.Add(1)
				return ActionAck{OK: true}, nil
			},
		}
		probeEntered := make(chan struct{})
		probeProceed := make(chan struct{})
		eng := safety.NewEngine(safety.EngineConfig{
			ProbeEnabled: true,
			Probe: funcSafetyBackend{
				fn: func(_ context.Context, _ safety.Context) protocol.SafetyVerdict {
					close(probeEntered)
					<-probeProceed
					return protocol.SafetyVerdict{Tier: protocol.TierSafe, Source: protocol.SourceDecisionsAPI}
				},
			},
		})
		exec := NewExecutor(Config{
			Bridge:       br,
			Safety:       eng,
			DedupeWindow: time.Nanosecond,
		})

		done := make(chan Result, 1)
		go func() {
			done <- exec.Execute(context.Background(), protocol.ActionCommand{
				Kind:    protocol.ActionTypeText,
				FrameID: 1,
				Args:    map[string]any{"text": "hello"},
			})
		}()

		<-probeEntered
		rel := exec.HoldMutations()
		close(probeProceed)

		select {
		case res := <-done:
			t.Fatalf("action committed while HoldMutations active after safety.Evaluate: %+v", res)
		case <-time.After(50 * time.Millisecond):
		}
		if got := sent.Load(); got != 0 {
			t.Fatalf("expected 0 bridge actions while held, got %d", got)
		}

		rel()
		select {
		case res := <-done:
			if !res.OK || res.Status != "ok" {
				t.Fatalf("expected ok after hold released, got %+v", res)
			}
		case <-time.After(1 * time.Second):
			t.Fatal("timed out waiting for action after hold released")
		}
		if got := sent.Load(); got != 1 {
			t.Fatalf("expected 1 committed action after hold released, got %d", got)
		}
	})

	t.Run("CancelsCleanlyOnCtxCancel", func(t *testing.T) {
		var sent atomic.Int32
		br := &fakeBridge{
			connected: true,
			sendActionFn: func(_ context.Context, _ protocol.ActionCommand) (ActionAck, error) {
				sent.Add(1)
				return ActionAck{OK: true}, nil
			},
		}
		probeEntered := make(chan struct{})
		probeProceed := make(chan struct{})
		eng := safety.NewEngine(safety.EngineConfig{
			ProbeEnabled: true,
			Probe: funcSafetyBackend{
				fn: func(_ context.Context, _ safety.Context) protocol.SafetyVerdict {
					close(probeEntered)
					<-probeProceed
					return protocol.SafetyVerdict{Tier: protocol.TierSafe, Source: protocol.SourceDecisionsAPI}
				},
			},
		})
		exec := NewExecutor(Config{
			Bridge:       br,
			Safety:       eng,
			DedupeWindow: time.Nanosecond,
		})

		cctx, cancel := context.WithCancel(context.Background())
		done := make(chan Result, 1)
		go func() {
			done <- exec.Execute(cctx, protocol.ActionCommand{
				Kind:    protocol.ActionTypeText,
				FrameID: 1,
				Args:    map[string]any{"text": "don't send"},
			})
		}()

		<-probeEntered
		rel := exec.HoldMutations()
		close(probeProceed)
		time.Sleep(40 * time.Millisecond)
		if got := sent.Load(); got != 0 {
			t.Fatalf("expected 0 bridge actions while held, got %d", got)
		}

		cancel()
		rel()
		select {
		case res := <-done:
			if res.OK || res.Status != "cancelled" {
				t.Fatalf("expected cancelled result on ctx cancel during post-probe hold, got %+v", res)
			}
		case <-time.After(1 * time.Second):
			t.Fatal("timed out waiting for cancelled action")
		}
		if got := sent.Load(); got != 0 {
			t.Fatalf("cancelled action committed to bridge: sent=%d", got)
		}
	})
}

func TestMutationHoldAcquiredDuringReviewPauseBlocksAndCancels(t *testing.T) {
	t.Run("BlocksUntilReleased", func(t *testing.T) {
		var sent atomic.Int32
		br := &fakeBridge{
			connected: true,
			sendActionFn: func(_ context.Context, _ protocol.ActionCommand) (ActionAck, error) {
				sent.Add(1)
				return ActionAck{OK: true}, nil
			},
		}
		ctrl := safety.NewReviewPauseController(30 * time.Millisecond)
		eng := safety.NewEngine(safety.EngineConfig{
			ProbeEnabled: false,
			ReviewPauseS: 0.03,
		})
		pauseStarted := make(chan struct{}, 1)
		exec := NewExecutor(Config{
			Bridge:       br,
			Safety:       eng,
			Controller:   ctrl,
			DedupeWindow: time.Nanosecond,
			FrameSnapshot: func() FrameInfo {
				return FrameInfo{FrameID: 1, FocusedApp: "Slack"}
			},
			OnSafetyEvent: func(v protocol.SafetyVerdict, _ *protocol.ActionCommand) {
				if v.Tier == protocol.TierReviewPause {
					select {
					case pauseStarted <- struct{}{}:
					default:
					}
				}
			},
		})

		done := make(chan Result, 1)
		go func() {
			done <- exec.Execute(context.Background(), protocol.ActionCommand{
				Kind:    protocol.ActionPressKey,
				FrameID: 1,
				Args:    map[string]any{"key": "Return"},
			})
		}()

		<-pauseStarted
		rel := exec.HoldMutations()

		// Wait past the 30ms review-pause countdown: SendAction must still be held.
		select {
		case res := <-done:
			t.Fatalf("review-pause action committed while HoldMutations active: %+v", res)
		case <-time.After(80 * time.Millisecond):
		}
		if got := sent.Load(); got != 0 {
			t.Fatalf("expected 0 bridge actions while held after review pause, got %d", got)
		}

		rel()
		select {
		case res := <-done:
			if !res.OK || res.Status != "ok" {
				t.Fatalf("expected ok after hold released, got %+v", res)
			}
		case <-time.After(1 * time.Second):
			t.Fatal("timed out waiting for review-pause action after hold release")
		}
		if got := sent.Load(); got != 1 {
			t.Fatalf("expected 1 committed action after hold released, got %d", got)
		}
	})

	t.Run("CancelsCleanlyAfterPauseExpiresWhileHeld", func(t *testing.T) {
		var sent atomic.Int32
		br := &fakeBridge{
			connected: true,
			sendActionFn: func(_ context.Context, _ protocol.ActionCommand) (ActionAck, error) {
				sent.Add(1)
				return ActionAck{OK: true}, nil
			},
		}
		ctrl := safety.NewReviewPauseController(30 * time.Millisecond)
		eng := safety.NewEngine(safety.EngineConfig{
			ProbeEnabled: false,
			ReviewPauseS: 0.03,
		})
		pauseStarted := make(chan struct{}, 1)
		pauseResolved := make(chan safety.GateOutcome, 1)
		exec := NewExecutor(Config{
			Bridge:       br,
			Safety:       eng,
			Controller:   ctrl,
			DedupeWindow: time.Nanosecond,
			FrameSnapshot: func() FrameInfo {
				return FrameInfo{FrameID: 1, FocusedApp: "Slack"}
			},
			OnSafetyEvent: func(v protocol.SafetyVerdict, _ *protocol.ActionCommand) {
				if v.Tier == protocol.TierReviewPause {
					select {
					case pauseStarted <- struct{}{}:
					default:
					}
				}
			},
			OnSafetyResolved: func(_ string, outcome safety.GateOutcome) {
				select {
				case pauseResolved <- outcome:
				default:
				}
			},
		})

		done := make(chan Result, 1)
		go func() {
			done <- exec.Execute(context.Background(), protocol.ActionCommand{
				Kind:    protocol.ActionPressKey,
				FrameID: 1,
				Args:    map[string]any{"key": "Return"},
			})
		}()

		<-pauseStarted
		rel := exec.HoldMutations()

		// Wait until AwaitReviewPause finishes with OutcomeProceed while hold is active.
		select {
		case outcome := <-pauseResolved:
			if outcome != safety.OutcomeProceed {
				t.Fatalf("expected OutcomeProceed from expired review pause, got %v", outcome)
			}
		case <-time.After(1 * time.Second):
			t.Fatal("timed out waiting for review pause to resolve")
		}
		time.Sleep(30 * time.Millisecond)
		if got := sent.Load(); got != 0 {
			t.Fatalf("expected 0 bridge actions while held after OutcomeProceed, got %d", got)
		}

		// Simulate chokepoint returning cancel_stop before releasing the hold.
		exec.CancelAll("stop")
		rel()

		select {
		case res := <-done:
			if res.OK || res.Status != "cancelled" {
				t.Fatalf("expected cancelled after CancelAll during post-pause hold, got %+v", res)
			}
		case <-time.After(1 * time.Second):
			t.Fatal("timed out waiting for cancelled review-pause action")
		}
		if got := sent.Load(); got != 0 {
			t.Fatalf("cancelled review-pause action committed to bridge: sent=%d", got)
		}
	})
}

func TestMutationHoldDryRunAndRespondConfirmNoDeadlock(t *testing.T) {
	var sent atomic.Int32
	br := &fakeBridge{
		connected: true,
		sendActionFn: func(_ context.Context, _ protocol.ActionCommand) (ActionAck, error) {
			sent.Add(1)
			return ActionAck{OK: true}, nil
		},
	}
	exec := NewExecutor(Config{
		Bridge:       br,
		Safety:       safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
		DedupeWindow: time.Nanosecond,
		FrameSnapshot: func() FrameInfo {
			return FrameInfo{FrameID: 1, FocusedApp: "Finder"}
		},
	})

	// Register three pending confirmations before acquiring a mutation hold.
	for _, id := range []string{"cf-deny", "cf-dry", "cf-live"} {
		res := exec.Execute(context.Background(), protocol.ActionCommand{
			ID:      id,
			Kind:    protocol.ActionHotkey,
			FrameID: 1,
			Args:    map[string]any{"keys": []string{"cmd", "q"}},
		})
		if res.Status != "awaiting_user" {
			t.Fatalf("confirm %s: expected awaiting_user, got %+v", id, res)
		}
	}

	rel := exec.HoldMutations()

	// Dry-run Execute must not block on HoldMutations.
	dryRes := exec.Execute(WithDryRun(context.Background()), protocol.ActionCommand{
		Kind:    protocol.ActionClick,
		FrameID: 1,
		Args:    map[string]any{"x": 100, "y": 100},
	})
	if !dryRes.OK || dryRes.Status != "dry_run" {
		t.Fatalf("expected dry_run without blocking under hold, got %+v", dryRes)
	}

	// RespondConfirm Deny must not block on HoldMutations.
	denyRes, err := exec.RespondConfirm(context.Background(), "cf-deny", false, false)
	if err != nil || denyRes.Status != "denied" {
		t.Fatalf("expected denied without blocking under hold, got res=%+v err=%v", denyRes, err)
	}

	// RespondConfirm in dry-run mode must not block on HoldMutations.
	dryConfRes, err := exec.RespondConfirm(WithDryRun(context.Background()), "cf-dry", true, true)
	if err != nil || !dryConfRes.OK || dryConfRes.Status != "dry_run" {
		t.Fatalf("expected dry_run confirm without blocking under hold, got res=%+v err=%v", dryConfRes, err)
	}

	// Live RespondConfirm waits for the hold and commits cleanly on release (no deadlock).
	liveDone := make(chan Result, 1)
	go func() {
		r, _ := exec.RespondConfirm(context.Background(), "cf-live", true, true)
		liveDone <- r
	}()
	select {
	case res := <-liveDone:
		t.Fatalf("live RespondConfirm committed while HoldMutations active: %+v", res)
	case <-time.After(40 * time.Millisecond):
	}
	rel()
	select {
	case res := <-liveDone:
		if !res.OK || res.Status != "ok" {
			t.Fatalf("expected live RespondConfirm ok after hold release, got %+v", res)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("timed out waiting for live RespondConfirm after hold release")
	}
	if got := sent.Load(); got != 1 {
		t.Fatalf("expected 1 committed action total, got %d", got)
	}
}

func TestExecutorUserTakeoverHoldManualEditUnwindsAsScreenChanged(t *testing.T) {
	t.Parallel()

	t.Run("release_with_manual_edit_unwinds_blocked_action_as_screen_changed", func(t *testing.T) {
		t.Parallel()
		var sent atomic.Int32
		br := &fakeBridge{
			connected: true,
			sendActionFn: func(_ context.Context, _ protocol.ActionCommand) (ActionAck, error) {
				sent.Add(1)
				return ActionAck{OK: true}, nil
			},
		}
		exec := NewExecutor(Config{
			Bridge:       br,
			Safety:       safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
			DedupeWindow: time.Nanosecond,
		})

		beforeEpoch := exec.UserEditEpoch()
		rel := exec.HoldMutationsForUserTakeover()
		if exec.HoldCount() != 1 || !exec.IsUserTakeoverHoldActive() {
			t.Fatalf("expected holdCount=1 and takeover active, got count=%d active=%v", exec.HoldCount(), exec.IsUserTakeoverHoldActive())
		}

		done := make(chan Result, 1)
		go func() {
			done <- exec.Execute(context.Background(), protocol.ActionCommand{
				Kind: protocol.ActionClick,
				Args: map[string]any{"x": 120, "y": 240},
			})
		}()

		select {
		case res := <-done:
			t.Fatalf("click committed while user takeover hold was active: %+v", res)
		case <-time.After(40 * time.Millisecond):
		}

		// Resume with markUserEdit=true -> must unwind cleanly as screen_changed without committing!
		rel(true)
		// Idempotent second release must not underflow HoldCount.
		rel(true)

		select {
		case res := <-done:
			if res.OK || res.Status != "screen_changed" || res.Error != ErrUserManualEdit.Error() {
				t.Fatalf("expected screen_changed ErrUserManualEdit, got %+v", res)
			}
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for blocked action after takeover release")
		}
		if got := sent.Load(); got != 0 {
			t.Fatalf("expected 0 committed actions on manual edit unwind, got %d", got)
		}
		if exec.HoldCount() != 0 || exec.IsUserTakeoverHoldActive() {
			t.Fatalf("expected holdCount=0 and takeover inactive, got count=%d active=%v", exec.HoldCount(), exec.IsUserTakeoverHoldActive())
		}
		if exec.UserEditEpoch() != beforeEpoch+1 {
			t.Fatalf("expected UserEditEpoch=%d, got %d", beforeEpoch+1, exec.UserEditEpoch())
		}
	})

	t.Run("inflight_sendaction_yield_error_during_takeover_waits_and_unwinds_as_screen_changed", func(t *testing.T) {
		t.Parallel()
		var exec *Executor
		var rel func(bool)
		inSend := make(chan struct{})
		proceedSend := make(chan struct{})
		br := &fakeBridge{
			connected: true,
			sendActionFn: func(_ context.Context, _ protocol.ActionCommand) (ActionAck, error) {
				close(inSend)
				<-proceedSend
				return ActionAck{OK: false, Error: "Action aborted: yielded to user input."}, nil
			},
		}
		exec = NewExecutor(Config{
			Bridge:       br,
			Safety:       safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
			DedupeWindow: time.Nanosecond,
		})

		done := make(chan Result, 1)
		go func() {
			done <- exec.Execute(context.Background(), protocol.ActionCommand{
				Kind: protocol.ActionClick,
				Args: map[string]any{"x": 300, "y": 400},
			})
		}()

		<-inSend
		rel = exec.HoldMutationsForUserTakeover()
		close(proceedSend)

		select {
		case res := <-done:
			t.Fatalf("in-flight yield error returned before takeover hold resumed: %+v", res)
		case <-time.After(40 * time.Millisecond):
		}

		rel(true)
		select {
		case res := <-done:
			if res.OK || res.Status != "screen_changed" || res.Error != ErrUserManualEdit.Error() {
				t.Fatalf("expected screen_changed after resume, got %+v", res)
			}
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for in-flight action unwind")
		}
		if exec.HoldCount() != 0 {
			t.Fatalf("expected HoldCount=0, got %d", exec.HoldCount())
		}
	})
}
