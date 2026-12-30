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
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestTurnInboxNilSafety(t *testing.T) {
	t.Parallel()
	var b *TurnInbox
	b.SetAcceptsAppend(true)
	if b.AcceptsAppend() {
		t.Fatal("nil inbox must not accept appends")
	}
	if id, ok := b.Append("hello", AppendDirectiveOptions{}); ok || id != 0 {
		t.Fatalf("nil Append = (%d, %v), want (0, false)", id, ok)
	}
	if b.Correct(1, "new") || b.CorrectWithOptions(1, "new", true) || b.Patch("old", "new", true) {
		t.Fatal("nil Correct/Patch must return false")
	}
	if b.Retract(1) {
		t.Fatal("nil Retract must return false")
	}
	if rm, ret := b.RetractText("hello"); rm || ret {
		t.Fatalf("nil RetractText = (%v, %v), want (false, false)", rm, ret)
	}
	if b.HasPending() || b.HasPendingUser() || b.TakePromoteDeep() {
		t.Fatal("nil inbox must report no pending state")
	}
	if b.Drain() != nil || b.DrainOrClose() != nil || b.Close() != nil || b.Wake() != nil {
		t.Fatal("nil Drain/DrainOrClose/Close/Wake must return nil")
	}
	b.SetPreTTFTCancel(func(DirectiveKind) { t.Fatal("nil inbox must not invoke cancel hook") })
	b.SetAuditCancel(func() { t.Fatal("nil inbox must not invoke audit cancel hook") })
}

func TestTurnInboxSpeculativeGateAndDedupe(t *testing.T) {
	t.Parallel()
	b := NewTurnInbox(false)
	if b.AcceptsAppend() {
		t.Fatal("expected unapproved speculative inbox to reject appends")
	}
	if _, ok := b.Append("too early", AppendDirectiveOptions{}); ok {
		t.Fatal("expected Append to fail while AcceptsAppend()==false")
	}

	b.SetAcceptsAppend(true)
	if !b.AcceptsAppend() {
		t.Fatal("expected AcceptsAppend()==true after SetAcceptsAppend(true)")
	}
	if _, ok := b.Append("   ", AppendDirectiveOptions{}); ok {
		t.Fatal("expected empty/whitespace Append to fail")
	}

	id1, ok := b.Append("make it blue", AppendDirectiveOptions{})
	if !ok || id1 == 0 {
		t.Fatalf("Append 1 = (%d, %v), want (>0, true)", id1, ok)
	}
	// Case-insensitive consecutive duplicate returns same ID and propagates deep promotion.
	idDup, ok := b.Append("  MAKE IT BLUE ", AppendDirectiveOptions{DeepReasoning: true})
	if !ok || idDup != id1 {
		t.Fatalf("duplicate Append = (%d, %v), want (%d, true)", idDup, ok, id1)
	}
	if !b.TakePromoteDeep() {
		t.Fatal("expected DeepReasoning on duplicate append to set promoteDeep")
	}
	if b.TakePromoteDeep() {
		t.Fatal("expected TakePromoteDeep to clear flag")
	}

	dirs := b.Drain()
	if len(dirs) != 1 || dirs[0].ID != id1 || dirs[0].CleanGoalText != "make it blue" ||
		dirs[0].Kind != DirectiveAppend {
		t.Fatalf("Drain() = %+v, want single 'make it blue' append", dirs)
	}
	if b.HasPending() {
		t.Fatal("expected HasPending()==false after Drain")
	}
}

func TestTurnInboxCorrectQueuedAndPostDrain(t *testing.T) {
	t.Parallel()
	b := NewTurnInbox(true)
	id1, _ := b.Append("search acme docks", AppendDirectiveOptions{})
	id2, _ := b.Append("also save draft", AppendDirectiveOptions{})

	// Unknown IDs fail cleanly.
	if b.Correct(0, "x") || b.Correct(999, "x") || b.Correct(id1, "   ") {
		t.Fatal("expected invalid Correct calls to return false")
	}

	// Queued in-place correction preserves order and promotes deep reasoning.
	if !b.CorrectWithOptions(id1, "search AcmeTool docs", true) {
		t.Fatal("expected queued CorrectWithOptions to succeed")
	}
	dirs := b.Drain()
	if len(dirs) != 2 || dirs[0].CleanGoalText != "search AcmeTool docs" || dirs[0].Kind != DirectiveAppend ||
		dirs[1].CleanGoalText != "also save draft" {
		t.Fatalf("Drain() after queued correction = %+v", dirs)
	}
	if !b.TakePromoteDeep() {
		t.Fatal("expected queued CorrectWithOptions(..., true) to promote deep")
	}

	// Post-drain correction enqueues a DirectiveCorrection referencing latest text.
	if !b.Correct(id1, "search AcmeTool API docs") {
		t.Fatal("expected post-drain Correct to succeed")
	}
	if !b.HasPending() {
		t.Fatal("expected HasPending()==true after post-drain Correct")
	}
	if b.HasPendingUser() {
		t.Fatal("expected HasPendingUser()==false when only DirectiveCorrection is queued")
	}
	corrDirs := b.Drain()
	if len(corrDirs) != 1 || corrDirs[0].Kind != DirectiveCorrection ||
		corrDirs[0].OriginalText != "search AcmeTool docs" ||
		corrDirs[0].CleanGoalText != "search AcmeTool API docs" ||
		!strings.Contains(corrDirs[0].PromptText, "[LIVE ASR CORRECTION]") {
		t.Fatalf("unexpected post-drain correction directive: %+v", corrDirs)
	}

	// Post-drain retraction of id2 after id1 was corrected still tracks id2 accurately.
	if !b.Retract(id2) {
		t.Fatal("expected post-drain Retract(id2) to succeed")
	}
	if !b.HasPendingUser() {
		t.Fatal("expected HasPendingUser()==true for DirectiveRetraction")
	}
	retDirs := b.Drain()
	if len(retDirs) != 1 || retDirs[0].Kind != DirectiveRetraction || retDirs[0].OriginalText != "also save draft" ||
		retDirs[0].CleanGoalText != "" {
		t.Fatalf("unexpected post-drain retraction: %+v", retDirs)
	}
	// Already retracted entry cannot be retracted or corrected again.
	if b.Retract(id2) || b.Correct(id2, "again") {
		t.Fatal("expected Retract/Correct on already-retracted entry to return false")
	}
}

func TestTurnInboxRetractQueuedDrainsWakeAndClosePreservesPending(t *testing.T) {
	t.Parallel()
	b := NewTurnInbox(true)
	wake := b.Wake()

	idNoise, ok := b.Append("phantom cough", AppendDirectiveOptions{})
	if !ok {
		t.Fatal("Append failed")
	}
	// Retracting the sole queued entry removes it and clears the wake signal.
	if !b.Retract(idNoise) {
		t.Fatal("expected queued Retract to succeed")
	}
	if b.HasPending() {
		t.Fatal("expected HasPending()==false after retracting sole queued entry")
	}
	select {
	case <-wake:
		t.Fatal("expected wake channel to be drained when last queued directive was retracted")
	default:
	}

	// DrainOrClose keeps inbox open when pending directives exist, closes when empty.
	_, _ = b.Append("first follow-up", AppendDirectiveOptions{})
	if got := b.DrainOrClose(); len(got) != 1 || got[0].CleanGoalText != "first follow-up" {
		t.Fatalf("DrainOrClose non-empty = %+v", got)
	}
	if !b.AcceptsAppend() {
		t.Fatal("expected inbox to stay open after DrainOrClose drained pending directives")
	}
	if got := b.DrainOrClose(); got != nil {
		t.Fatalf("DrainOrClose empty = %+v, want nil", got)
	}
	if b.AcceptsAppend() {
		t.Fatal("expected inbox closed after DrainOrClose on empty queue")
	}
	b.SetAcceptsAppend(true)
	if b.AcceptsAppend() {
		t.Fatal("SetAcceptsAppend(true) must be a no-op once closed")
	}

	// Close atomically returns unconsumed pending directives and blocks further writes.
	b2 := NewTurnInbox(true)
	idA, _ := b2.Append("and save file", AppendDirectiveOptions{})
	_, _ = b2.Append("then close tab", AppendDirectiveOptions{})
	remaining := b2.Close()
	gotTexts := TurnDirectiveGoalTexts(remaining)
	if len(gotTexts) != 2 || gotTexts[0] != "and save file" || gotTexts[1] != "then close tab" {
		t.Fatalf("Close() goal texts = %v, want [and save file, then close tab]", gotTexts)
	}
	if b2.Close() != nil {
		t.Fatal("second Close() must return nil")
	}
	if _, ok := b2.Append("late", AppendDirectiveOptions{}); ok {
		t.Fatal("Append after Close must return false")
	}
	if b2.Correct(idA, "late") || b2.Retract(idA) || b2.Patch("a", "b", false) {
		t.Fatal("Correct/Retract/Patch after Close must return false")
	}
}

func TestTurnInboxWakeAndPreTTFTCancelHooks(t *testing.T) {
	t.Parallel()
	b := NewTurnInbox(true)
	wake := b.Wake()

	var preTTFTCount atomic.Int32
	var auditCount atomic.Int32
	b.SetPreTTFTCancel(func(DirectiveKind) { preTTFTCount.Add(1) })
	b.SetAuditCancel(func() { auditCount.Add(1) })

	// SkipPreTTFTCancel=true wakes and cancels audit, but preserves preTTFTCancel hook.
	id1, ok := b.Append("unverified shadow clause", AppendDirectiveOptions{SkipPreTTFTCancel: true})
	if !ok {
		t.Fatal("Append failed")
	}
	select {
	case <-wake:
	default:
		t.Fatal("expected Wake() signal on Append")
	}
	if preTTFTCount.Load() != 0 {
		t.Fatalf("expected SkipPreTTFTCancel=true not to invoke preTTFTCancel, got %d", preTTFTCount.Load())
	}
	if auditCount.Load() != 1 {
		t.Fatalf("expected auditCancel count=1, got %d", auditCount.Load())
	}

	// Correct invokes preTTFTCancel (once) and wakes.
	if !b.Correct(id1, "verified clause") {
		t.Fatal("Correct failed")
	}
	select {
	case <-wake:
	default:
		t.Fatal("expected Wake() signal on Correct")
	}
	if preTTFTCount.Load() != 1 {
		t.Fatalf("expected Correct to invoke preTTFTCancel once, got %d", preTTFTCount.Load())
	}

	// Registering SetPreTTFTCancel while directives are ALREADY pending invokes it immediately (no TOCTOU race).
	var immediateFired atomic.Bool
	b.SetPreTTFTCancel(func(DirectiveKind) { immediateFired.Store(true) })
	if !immediateFired.Load() {
		t.Fatal("expected SetPreTTFTCancel to fire immediately when directives are already pending")
	}

	// After Drain, registering SetPreTTFTCancel arms cleanly for the next Append.
	_ = b.Drain()
	var armedFired atomic.Int32
	b.SetPreTTFTCancel(func(DirectiveKind) { armedFired.Add(1) })
	if armedFired.Load() != 0 {
		t.Fatal("expected SetPreTTFTCancel not to fire when queue is empty")
	}
	_, _ = b.Append("next clause", AppendDirectiveOptions{})
	if armedFired.Load() != 1 {
		t.Fatalf("expected armed preTTFTCancel to fire on Append, got %d", armedFired.Load())
	}
	// Stays armed until explicitly cleared via SetPreTTFTCancel(nil) so a
	// declined >450ms additive append never disarms a subsequent Patch/Retract.
	if !b.Patch("next clause", "corrected clause", false) {
		t.Fatal("expected Patch to succeed")
	}
	if armedFired.Load() != 2 {
		t.Fatalf("expected preTTFTCancel to fire on Patch, got %d", armedFired.Load())
	}
	_ = b.Drain()
	if _, retracted := b.RetractText("corrected clause"); !retracted {
		t.Fatal("expected RetractText to queue DirectiveRetraction")
	}
	if armedFired.Load() != 3 {
		t.Fatalf("expected preTTFTCancel to fire on RetractText, got %d", armedFired.Load())
	}
	b.SetPreTTFTCancel(nil)
	_, _ = b.Append("after clear", AppendDirectiveOptions{})
	if armedFired.Load() != 3 {
		t.Fatalf("expected preTTFTCancel not to fire after SetPreTTFTCancel(nil), got %d", armedFired.Load())
	}
}

func TestTurnInboxConcurrentRace(t *testing.T) {
	t.Parallel()
	b := NewTurnInbox(false)
	var wg sync.WaitGroup

	wg.Add(1)
	go func() {
		defer wg.Done()
		b.SetAcceptsAppend(true)
	}()

	for w := 0; w < 8; w++ {
		w := w
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				id, ok := b.Append(fmt.Sprintf("worker-%d-msg-%d", w, i), AppendDirectiveOptions{
					DeepReasoning:     i%7 == 0,
					SkipPreTTFTCancel: i%3 == 0,
				})
				if ok {
					switch i % 3 {
					case 0:
						b.Correct(id, fmt.Sprintf("worker-%d-fixed-%d", w, i))
					case 1:
						b.Retract(id)
					}
				}
				_ = b.HasPending()
				_ = b.HasPendingUser()
				_ = b.TakePromoteDeep()
			}
		}()
	}

	for r := 0; r < 3; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 60; i++ {
				b.SetPreTTFTCancel(func(DirectiveKind) {})
				b.SetAuditCancel(func() {})
				_ = b.Drain()
				select {
				case <-b.Wake():
				default:
				}
			}
		}()
	}

	wg.Wait()
	_ = b.Close()
	if b.AcceptsAppend() {
		t.Fatal("expected closed inbox to reject appends")
	}
}

func TestTurnInboxObservationSemantics(t *testing.T) {
	t.Parallel()

	b := NewTurnInbox(true)
	var preTTFTFired atomic.Int32
	var auditFired atomic.Int32
	b.SetPreTTFTCancel(func(DirectiveKind) { preTTFTFired.Add(1) })
	b.SetAuditCancel(func() { auditFired.Add(1) })

	if !b.AppendObservation("[USER MANUAL EDIT] User edited title field.") {
		t.Fatal("expected AppendObservation to succeed on open accepting inbox")
	}
	if !b.HasPending() {
		t.Fatal("expected HasPending()==true for DirectiveObservation")
	}
	if b.HasPendingUser() {
		t.Fatal("expected HasPendingUser()==false for DirectiveObservation")
	}
	if preTTFTFired.Load() != 0 {
		t.Fatalf("expected DirectiveObservation NOT to trigger preTTFTCancel, got %d", preTTFTFired.Load())
	}
	if auditFired.Load() != 1 {
		t.Fatalf("expected DirectiveObservation to cancel in-flight pre-exit audit, got %d", auditFired.Load())
	}
	select {
	case <-b.Wake():
	default:
		t.Fatal("expected DirectiveObservation to signal Wake()")
	}

	// Registering SetPreTTFTCancel while only DirectiveObservation is queued must not fire immediately.
	b.SetPreTTFTCancel(func(DirectiveKind) { preTTFTFired.Add(1) })
	if preTTFTFired.Load() != 0 {
		t.Fatalf("expected SetPreTTFTCancel NOT to fire for pending DirectiveObservation, got %d", preTTFTFired.Load())
	}

	// DrainObservations extracts only observations and preserves user appends.
	_, _ = b.Append("and bold the heading", AppendDirectiveOptions{SkipPreTTFTCancel: true})
	obs := b.DrainObservations()
	if len(obs) != 1 || obs[0].Kind != DirectiveObservation || obs[0].CleanGoalText != "" {
		t.Fatalf("unexpected DrainObservations result: %+v", obs)
	}
	if got := TurnDirectiveGoalTexts(obs); len(got) != 0 {
		t.Fatalf("expected empty CleanGoalText for DirectiveObservation, got %+v", got)
	}
	rest := b.Drain()
	if len(rest) != 1 || rest[0].Kind != DirectiveAppend || rest[0].CleanGoalText != "and bold the heading" {
		t.Fatalf("expected user append preserved after DrainObservations, got %+v", rest)
	}

	// Handoff helper preserves user goal verbatim while routing observation to prompt notes.
	base, revs, notes, merged := applyLiveActorHandoffDirectives("fill invoice", []TurnDirective{
		{Kind: DirectiveObservation, PromptText: "[USER MANUAL EDIT] user updated row 1", CleanGoalText: ""},
	})
	if base != "fill invoice" || merged != "fill invoice" || len(revs) != 0 {
		t.Fatalf("observation mutated user goal: base=%q merged=%q revs=%+v", base, merged, revs)
	}
	if len(notes) != 1 || notes[0] != "[USER MANUAL EDIT] user updated row 1" {
		t.Fatalf("expected observation in handoff notes, got %+v", notes)
	}

	// Closed or non-accepting inbox rejects observations cleanly.
	bNo := NewTurnInbox(false)
	if bNo.AppendObservation("[USER MANUAL EDIT] ignored") {
		t.Fatal("expected non-accepting inbox to reject AppendObservation")
	}
	_ = b.Close()
	if b.AppendObservation("[USER MANUAL EDIT] after close") {
		t.Fatal("expected closed inbox to reject AppendObservation")
	}
}
