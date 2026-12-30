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
)

// InboxEntryID uniquely identifies a directive appended to a TurnInbox so
// asynchronous callers (such as Shadow STT) can later correct or retract the
// exact entry whether it is still queued or already drained by Planner.
type InboxEntryID uint64

// DirectiveKind classifies a mid-turn directive delivered through TurnInbox.
type DirectiveKind uint8

const (
	DirectiveAppend DirectiveKind = iota
	DirectiveCorrection
	DirectiveRetraction
	DirectiveObservation
)

// TurnDirective separates internal LLM steering markers ([LIVE ASR CORRECTION]
// / [LIVE ASR RETRACTION]) from clean user goal text so markers and retracted
// background noise never leak into SessionContext, UserIntent, or transcripts.
type TurnDirective struct {
	ID            InboxEntryID
	Kind          DirectiveKind
	PromptText    string
	CleanGoalText string
	OriginalText  string
}

// AppendDirectiveOptions configures a single TurnInbox.Append call.
type AppendDirectiveOptions struct {
	// DeepReasoning promotes the active turn to deep reasoning / complex model.
	DeepReasoning bool
	// SkipPreTTFTCancel avoids cancelling an in-flight pre-TTFT LLM stream
	// (used for optimistic appends awaiting async Shadow STT verification).
	SkipPreTTFTCancel bool
}

// TurnInbox is a nil-safe, thread-safe per-turn mailbox unifying mid-turn
// voice continuations, asynchronous Shadow-STT corrections, and retractions
// from the first nanosecond of BeginTurn through turn exit.
type TurnInbox struct {
	mu            sync.Mutex
	closed        bool
	acceptsAppend bool
	promoteDeep   bool
	nextID        InboxEntryID
	pending       []TurnDirective
	pendingCount  atomic.Int32
	entries       map[InboxEntryID]string
	wakeCh        chan struct{}
	preTTFTCancel func(DirectiveKind)
	auditCancel   func()
}

// NewTurnInbox creates a per-turn TurnInbox with the initial append gate state.
func NewTurnInbox(acceptsAppend bool) *TurnInbox {
	return &TurnInbox{
		acceptsAppend: acceptsAppend,
		wakeCh:        make(chan struct{}, 1),
	}
}

// SetAcceptsAppend enables or disables mid-turn appends (e.g. when a
// speculative turn's TurnCommitGate is approved). No-op once closed.
func (b *TurnInbox) SetAcceptsAppend(accepts bool) {
	if b == nil {
		return
	}
	b.mu.Lock()
	if !b.closed {
		b.acceptsAppend = accepts
	}
	b.mu.Unlock()
}

// AcceptsAppend reports whether the inbox currently accepts new appends.
func (b *TurnInbox) AcceptsAppend() bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	ok := !b.closed && b.acceptsAppend
	b.mu.Unlock()
	return ok
}

func (b *TurnInbox) notifyWakeLocked() {
	if b.wakeCh == nil {
		b.wakeCh = make(chan struct{}, 1)
	}
	select {
	case b.wakeCh <- struct{}{}:
	default:
	}
}

func (b *TurnInbox) drainWakeLocked() {
	if b.wakeCh == nil {
		return
	}
	select {
	case <-b.wakeCh:
	default:
	}
}

func formatASRCorrectionPrompt(corrected, original string) string {
	return fmt.Sprintf(
		"[LIVE ASR CORRECTION] The user actually said %q (earlier transcript %q was misheard). Adjust your next step immediately to follow the corrected instruction.",
		corrected,
		original,
	)
}

func formatASRRetractionPrompt(original string) string {
	return fmt.Sprintf(
		"[LIVE ASR RETRACTION] Disregard the earlier misheard audio fragment %q (background noise). Continue with the user's actual task.",
		original,
	)
}

// Append enqueues an additive live user voice continuation, deduplicating
// identical consecutive appends and invoking any registered cancel hooks.
func (b *TurnInbox) Append(text string, opts AppendDirectiveOptions) (InboxEntryID, bool) {
	if b == nil {
		return 0, false
	}
	clean := strings.TrimSpace(text)
	if clean == "" {
		return 0, false
	}
	b.mu.Lock()
	if b.closed || !b.acceptsAppend {
		b.mu.Unlock()
		return 0, false
	}
	if n := len(b.pending); n > 0 && b.pending[n-1].Kind == DirectiveAppend &&
		strings.EqualFold(strings.TrimSpace(b.pending[n-1].CleanGoalText), clean) {
		id := b.pending[n-1].ID
		if opts.DeepReasoning {
			b.promoteDeep = true
		}
		b.mu.Unlock()
		return id, true
	}
	b.nextID++
	id := b.nextID
	if b.entries == nil {
		b.entries = make(map[InboxEntryID]string, 4)
	}
	b.entries[id] = clean
	b.pending = append(b.pending, TurnDirective{
		ID:            id,
		Kind:          DirectiveAppend,
		PromptText:    clean,
		CleanGoalText: clean,
	})
	b.pendingCount.Store(int32(len(b.pending)))
	if opts.DeepReasoning {
		b.promoteDeep = true
	}
	b.notifyWakeLocked()
	auditCancel := b.auditCancel
	var preTTFTCancel func(DirectiveKind)
	if !opts.SkipPreTTFTCancel {
		preTTFTCancel = b.preTTFTCancel
	}
	b.mu.Unlock()
	if auditCancel != nil {
		auditCancel()
	}
	if preTTFTCancel != nil {
		preTTFTCancel(DirectiveAppend)
	}
	return id, true
}

// Correct updates a queued entry in place or enqueues a structured correction
// directive if entry id was already drained by Planner.
func (b *TurnInbox) Correct(id InboxEntryID, newText string) bool {
	return b.CorrectWithOptions(id, newText, false)
}

// CorrectWithOptions updates entry id (in place if still queued, or as a
// correction directive if already drained) and optionally promotes deep reasoning.
func (b *TurnInbox) CorrectWithOptions(id InboxEntryID, newText string, promoteDeep bool) bool {
	if b == nil || id == 0 {
		return false
	}
	cleanNew := strings.TrimSpace(newText)
	if cleanNew == "" {
		return false
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return false
	}
	for i := len(b.pending) - 1; i >= 0; i-- {
		if b.pending[i].ID == id && b.pending[i].Kind == DirectiveAppend {
			b.pending[i].PromptText = cleanNew
			b.pending[i].CleanGoalText = cleanNew
			if b.entries != nil {
				b.entries[id] = cleanNew
			}
			if promoteDeep {
				b.promoteDeep = true
			}
			b.notifyWakeLocked()
			auditCancel := b.auditCancel
			preTTFTCancel := b.preTTFTCancel
			b.mu.Unlock()
			if auditCancel != nil {
				auditCancel()
			}
			if preTTFTCancel != nil {
				preTTFTCancel(DirectiveCorrection)
			}
			return true
		}
	}
	orig, ok := b.entries[id]
	if !ok || !b.acceptsAppend {
		b.mu.Unlock()
		return false
	}
	b.entries[id] = cleanNew
	b.pending = append(b.pending, TurnDirective{
		Kind:          DirectiveCorrection,
		PromptText:    formatASRCorrectionPrompt(cleanNew, orig),
		CleanGoalText: cleanNew,
		OriginalText:  orig,
	})
	b.pendingCount.Store(int32(len(b.pending)))
	if promoteDeep {
		b.promoteDeep = true
	}
	b.notifyWakeLocked()
	auditCancel := b.auditCancel
	preTTFTCancel := b.preTTFTCancel
	b.mu.Unlock()
	if auditCancel != nil {
		auditCancel()
	}
	if preTTFTCancel != nil {
		preTTFTCancel(DirectiveCorrection)
	}
	return true
}

// Patch enqueues a structured ASR correction directive for text that was not
// appended via an InboxEntryID (e.g. the initial turn utterance or a streamed chunk).
func (b *TurnInbox) Patch(original, corrected string, promoteDeep bool) bool {
	return b.patchInternal(original, corrected, promoteDeep, true)
}

// PatchWithoutPreTTFTCancel enqueues a structured ASR correction directive
// without cancelling an already-in-flight pre-TTFT LLM step (used for in-place
// post-mutation Shadow STT corrections that should fold cleanly into the next step).
func (b *TurnInbox) PatchWithoutPreTTFTCancel(original, corrected string, promoteDeep bool) bool {
	return b.patchInternal(original, corrected, promoteDeep, false)
}

func (b *TurnInbox) patchInternal(original, corrected string, promoteDeep, firePreTTFT bool) bool {
	if b == nil {
		return false
	}
	cleanCorrected := strings.TrimSpace(corrected)
	if cleanCorrected == "" {
		return false
	}
	cleanOriginal := strings.TrimSpace(original)
	b.mu.Lock()
	if b.closed || !b.acceptsAppend {
		b.mu.Unlock()
		return false
	}
	b.pending = append(b.pending, TurnDirective{
		Kind:          DirectiveCorrection,
		PromptText:    formatASRCorrectionPrompt(cleanCorrected, cleanOriginal),
		CleanGoalText: cleanCorrected,
		OriginalText:  cleanOriginal,
	})
	b.pendingCount.Store(int32(len(b.pending)))
	if promoteDeep {
		b.promoteDeep = true
	}
	b.notifyWakeLocked()
	auditCancel := b.auditCancel
	var preTTFTCancel func(DirectiveKind)
	if firePreTTFT {
		preTTFTCancel = b.preTTFTCancel
	}
	b.mu.Unlock()
	if auditCancel != nil {
		auditCancel()
	}
	if preTTFTCancel != nil {
		preTTFTCancel(DirectiveCorrection)
	}
	return true
}

// Retract removes entry id if still queued, or enqueues a structured retraction
// directive if entry id was already drained by Planner.
func (b *TurnInbox) Retract(id InboxEntryID) bool {
	if b == nil || id == 0 {
		return false
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return false
	}
	for i := len(b.pending) - 1; i >= 0; i-- {
		if b.pending[i].ID == id && b.pending[i].Kind == DirectiveAppend {
			b.pending = append(b.pending[:i], b.pending[i+1:]...)
			delete(b.entries, id)
			b.pendingCount.Store(int32(len(b.pending)))
			if len(b.pending) == 0 {
				b.drainWakeLocked()
			}
			b.mu.Unlock()
			return true
		}
	}
	orig, ok := b.entries[id]
	if !ok {
		b.mu.Unlock()
		return false
	}
	delete(b.entries, id)
	if !b.acceptsAppend {
		b.mu.Unlock()
		return false
	}
	b.pending = append(b.pending, TurnDirective{
		Kind:          DirectiveRetraction,
		PromptText:    formatASRRetractionPrompt(orig),
		CleanGoalText: "",
		OriginalText:  orig,
	})
	b.pendingCount.Store(int32(len(b.pending)))
	b.notifyWakeLocked()
	auditCancel := b.auditCancel
	preTTFTCancel := b.preTTFTCancel
	b.mu.Unlock()
	if auditCancel != nil {
		auditCancel()
	}
	if preTTFTCancel != nil {
		preTTFTCancel(DirectiveRetraction)
	}
	return true
}

// RetractText removes a matching queued append by text or enqueues a structured
// retraction notice if the text was already consumed.
func (b *TurnInbox) RetractText(text string) (removedQueued bool, retractedActive bool) {
	if b == nil {
		return false, false
	}
	clean := strings.TrimSpace(text)
	if clean == "" {
		return false, false
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return false, false
	}
	for i := len(b.pending) - 1; i >= 0; i-- {
		if b.pending[i].Kind == DirectiveAppend && strings.TrimSpace(b.pending[i].CleanGoalText) == clean {
			delete(b.entries, b.pending[i].ID)
			b.pending = append(b.pending[:i], b.pending[i+1:]...)
			b.pendingCount.Store(int32(len(b.pending)))
			if len(b.pending) == 0 {
				b.drainWakeLocked()
			}
			b.mu.Unlock()
			return true, false
		}
	}
	if !b.acceptsAppend {
		b.mu.Unlock()
		return false, false
	}
	b.pending = append(b.pending, TurnDirective{
		Kind:          DirectiveRetraction,
		PromptText:    formatASRRetractionPrompt(clean),
		CleanGoalText: "",
		OriginalText:  clean,
	})
	b.pendingCount.Store(int32(len(b.pending)))
	b.notifyWakeLocked()
	auditCancel := b.auditCancel
	preTTFTCancel := b.preTTFTCancel
	b.mu.Unlock()
	if auditCancel != nil {
		auditCancel()
	}
	if preTTFTCancel != nil {
		preTTFTCancel(DirectiveRetraction)
	}
	return false, true
}

// AppendObservation enqueues a non-goal system observation (such as a before/after
// user manual edit diff on soft-yield resume). CleanGoalText stays empty so
// internal markers never leak into SessionContext, UserIntent, or MEMORY.md.
// It wakes Wake() and cancels any in-flight pre-exit audit without cancelling
// an active pre-TTFT LLM stream.
func (b *TurnInbox) AppendObservation(promptText string) bool {
	if b == nil {
		return false
	}
	clean := strings.TrimSpace(promptText)
	if clean == "" {
		return false
	}
	b.mu.Lock()
	if b.closed || !b.acceptsAppend {
		b.mu.Unlock()
		return false
	}
	b.pending = append(b.pending, TurnDirective{
		Kind:          DirectiveObservation,
		PromptText:    clean,
		CleanGoalText: "",
	})
	b.pendingCount.Store(int32(len(b.pending)))
	b.notifyWakeLocked()
	auditCancel := b.auditCancel
	b.mu.Unlock()
	if auditCancel != nil {
		auditCancel()
	}
	return true
}

// DrainObservations removes and returns only queued DirectiveObservation entries,
// preserving any queued user appends, corrections, or retractions in order.
func (b *TurnInbox) DrainObservations() []TurnDirective {
	if b == nil || b.pendingCount.Load() == 0 {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.pending) == 0 {
		return nil
	}
	var obs []TurnDirective
	kept := b.pending[:0]
	for _, d := range b.pending {
		if d.Kind == DirectiveObservation {
			obs = append(obs, d)
		} else {
			kept = append(kept, d)
		}
	}
	if len(obs) == 0 {
		return nil
	}
	if len(kept) == 0 {
		b.pending = nil
		b.drainWakeLocked()
	} else {
		b.pending = kept
	}
	b.pendingCount.Store(int32(len(b.pending)))
	return obs
}

// HasPending reports whether at least one directive is currently queued.
func (b *TurnInbox) HasPending() bool {
	return b != nil && b.pendingCount.Load() > 0
}

// HasPendingUser reports whether a user continuation or retraction is pending,
// excluding background shadow-STT corrections and system observations so
// mid-batch atomic edits and healthy streams finish cleanly.
func (b *TurnInbox) HasPendingUser() bool {
	if b == nil || b.pendingCount.Load() == 0 {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, d := range b.pending {
		if d.Kind != DirectiveCorrection && d.Kind != DirectiveObservation {
			return true
		}
	}
	return false
}

// HasPendingRetraction reports whether a Shadow-STT retraction is pending.
// Additive continuations (DirectiveAppend) return false so in-flight run_js
// blocks finish executing concurrently instead of starving during continuous speech.
func (b *TurnInbox) HasPendingRetraction() bool {
	if b == nil || b.pendingCount.Load() == 0 {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, d := range b.pending {
		if d.Kind == DirectiveRetraction {
			return true
		}
	}
	return false
}

// HasPendingCorrectionOrRetraction reports whether a non-additive ASR
// correction or retraction is pending in the inbox.
func (b *TurnInbox) HasPendingCorrectionOrRetraction() bool {
	if b == nil || b.pendingCount.Load() == 0 {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, d := range b.pending {
		if d.Kind == DirectiveCorrection || d.Kind == DirectiveRetraction {
			return true
		}
	}
	return false
}

// LatestUserAppendID returns the highest entry ID among currently queued
// additive user continuations (0 if none are queued).
func (b *TurnInbox) LatestUserAppendID() InboxEntryID {
	if b == nil || b.pendingCount.Load() == 0 {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	var maxID InboxEntryID
	for _, d := range b.pending {
		if d.Kind == DirectiveAppend && d.ID > maxID {
			maxID = d.ID
		}
	}
	return maxID
}

// TakePromoteDeep atomically consumes any pending deep-reasoning promotion.
func (b *TurnInbox) TakePromoteDeep() bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	v := b.promoteDeep
	b.promoteDeep = false
	b.mu.Unlock()
	return v
}

// Drain removes and returns all currently queued directives without closing.
func (b *TurnInbox) Drain() []TurnDirective {
	if b == nil || b.pendingCount.Load() == 0 {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.pending) == 0 {
		return nil
	}
	out := b.pending
	b.pending = nil
	b.pendingCount.Store(0)
	b.drainWakeLocked()
	return out
}

// DrainOrClose atomically drains any late-arriving directives or closes the
// inbox when empty so no spoken clause is lost racing with turn exit.
func (b *TurnInbox) DrainOrClose() []TurnDirective {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.pending) > 0 {
		out := b.pending
		b.pending = nil
		b.pendingCount.Store(0)
		b.drainWakeLocked()
		return out
	}
	b.closed = true
	b.acceptsAppend = false
	b.preTTFTCancel = nil
	b.auditCancel = nil
	b.drainWakeLocked()
	return nil
}

// Close atomically closes the inbox and returns any unconsumed pending directives.
func (b *TurnInbox) Close() []TurnDirective {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closed = true
	b.acceptsAppend = false
	b.preTTFTCancel = nil
	b.auditCancel = nil
	if len(b.pending) == 0 {
		b.drainWakeLocked()
		return nil
	}
	out := b.pending
	b.pending = nil
	b.pendingCount.Store(0)
	b.drainWakeLocked()
	return out
}

// Wake returns a buffered non-blocking wake signal channel triggered on
// Append/Correct/Patch/Retract (or nil when b is nil).
func (b *TurnInbox) Wake() <-chan struct{} {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	if b.wakeCh == nil {
		b.wakeCh = make(chan struct{}, 1)
	}
	ch := b.wakeCh
	b.mu.Unlock()
	return ch
}

// SetPreTTFTCancel registers an optional pre-TTFT LLM cancel hook invoked on
// Append (unless SkipPreTTFTCancel), Correct, Patch, Retract, and RetractText
// with the triggering DirectiveKind. The hook stays registered until cleared
// with SetPreTTFTCancel(nil) so a declined additive append never disarms a
// subsequent correction/retraction. If directives are already pending at
// registration time, cancel runs immediately with the highest-priority kind.
func (b *TurnInbox) SetPreTTFTCancel(cancel func(DirectiveKind)) {
	if b == nil {
		return
	}
	b.mu.Lock()
	if cancel == nil {
		b.preTTFTCancel = nil
		b.mu.Unlock()
		return
	}
	b.preTTFTCancel = cancel
	hasPending := false
	pendingKind := DirectiveAppend
	for _, d := range b.pending {
		if d.Kind == DirectiveObservation {
			continue
		}
		hasPending = true
		if d.Kind == DirectiveRetraction {
			pendingKind = DirectiveRetraction
			break
		}
		if d.Kind == DirectiveCorrection {
			pendingKind = DirectiveCorrection
		}
	}
	b.mu.Unlock()
	if hasPending {
		cancel(pendingKind)
	}
}

// SetAuditCancel registers an optional cancel hook for an in-flight pre-exit
// supervisor audit. Passing nil clears the hook. If directives are already
// pending at registration time, cancel runs immediately.
func (b *TurnInbox) SetAuditCancel(cancel func()) {
	if b == nil {
		return
	}
	b.mu.Lock()
	if cancel == nil {
		b.auditCancel = nil
		b.mu.Unlock()
		return
	}
	if len(b.pending) > 0 {
		b.auditCancel = nil
		b.mu.Unlock()
		cancel()
		return
	}
	b.auditCancel = cancel
	b.mu.Unlock()
}

// TurnDirectivePromptTexts extracts non-empty LLM prompt texts from dirs.
func TurnDirectivePromptTexts(dirs []TurnDirective) []string {
	if len(dirs) == 0 {
		return nil
	}
	out := make([]string, 0, len(dirs))
	for _, d := range dirs {
		if s := strings.TrimSpace(d.PromptText); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// TurnDirectiveGoalTexts extracts clean user goal texts from dirs (omitting
// retractions and internal ASR marker text).
func TurnDirectiveGoalTexts(dirs []TurnDirective) []string {
	if len(dirs) == 0 {
		return nil
	}
	out := make([]string, 0, len(dirs))
	for _, d := range dirs {
		if s := strings.TrimSpace(d.CleanGoalText); s != "" {
			out = append(out, s)
		}
	}
	return out
}
