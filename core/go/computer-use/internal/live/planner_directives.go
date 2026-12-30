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
	"strings"
	"unicode"
	"unicode/utf8"
)

func (r *Planner) currentInbox() *TurnInbox {
	if r == nil {
		return nil
	}
	r.turnMu.Lock()
	inbox := r.activeInbox
	r.turnMu.Unlock()
	return inbox
}

func (r *Planner) inboxForGen(gen uint64) *TurnInbox {
	if r == nil {
		return nil
	}
	r.turnMu.Lock()
	defer r.turnMu.Unlock()
	if gen != 0 && r.turnGen != gen {
		return nil
	}
	return r.activeInbox
}

func (r *Planner) activeInboxForAppend(expectedGen uint64) (*TurnInbox, uint64) {
	if r == nil {
		return nil, 0
	}
	r.turnMu.Lock()
	defer r.turnMu.Unlock()
	if r.turnCancel == nil || r.activeInbox == nil || (expectedGen != 0 && r.turnGen != expectedGen) {
		return nil, 0
	}
	if r.activeEligibleAppend && r.turnCommitGate != nil && r.turnCommitGate.Approved() {
		r.activeInbox.SetAcceptsAppend(true)
	}
	return r.activeInbox, r.turnGen
}

func (r *Planner) directiveWakeSignalForGen(gen uint64) <-chan struct{} {
	return r.inboxForGen(gen).Wake()
}

func (r *Planner) directiveWakeSignal() <-chan struct{} {
	return r.currentInbox().Wake()
}

func (r *Planner) currentTurnGen() uint64 {
	if r == nil {
		return 0
	}
	r.turnMu.Lock()
	gen := r.turnGen
	r.turnMu.Unlock()
	return gen
}

// CurrentTurnGen returns the current active Planner generation.
func (r *Planner) CurrentTurnGen() uint64 { return r.currentTurnGen() }

func (r *Planner) hasPendingDirectives(gen uint64) bool {
	return r.inboxForGen(gen).HasPending()
}

func (r *Planner) hasPendingUserDirectives(gen uint64) bool {
	return r.inboxForGen(gen).HasPendingUser()
}

// AppendDirective enqueues an additive live user voice continuation into the
// active turn's TurnInbox.
func (r *Planner) AppendDirective(text string) bool {
	_, ok := r.AppendDirectiveWithGen(text, false)
	return ok
}

// AppendDirectiveWithOptions enqueues an additive live user voice continuation
// and optionally promotes deep reasoning.
func (r *Planner) AppendDirectiveWithOptions(text string, deepReasoning bool) bool {
	_, ok := r.AppendDirectiveWithGen(text, deepReasoning)
	return ok
}

// AppendDirectiveWithGen enqueues an additive live user voice continuation and
// returns the active turn generation on success.
func (r *Planner) AppendDirectiveWithGen(text string, deepReasoning bool) (uint64, bool) {
	inbox, gen := r.activeInboxForAppend(0)
	if _, ok := inbox.Append(text, AppendDirectiveOptions{DeepReasoning: deepReasoning}); !ok {
		return 0, false
	}
	return gen, true
}

// AppendDirectivePendingShadowWithGen enqueues an optimistic live directive
// awaiting async Shadow STT verification without cancelling a pre-TTFT stream.
func (r *Planner) AppendDirectivePendingShadowWithGen(text string, deepReasoning bool) (uint64, bool) {
	inbox, gen := r.activeInboxForAppend(0)
	if _, ok := inbox.Append(text, AppendDirectiveOptions{DeepReasoning: deepReasoning, SkipPreTTFTCancel: true}); !ok {
		return 0, false
	}
	return gen, true
}

// AppendObservationWithGen enqueues a structured non-goal observation into the
// active turn's TurnInbox when the current Planner generation matches gen
// (or any active turn when gen == 0).
func (r *Planner) AppendObservationWithGen(gen uint64, promptText string) bool {
	inbox, _ := r.activeInboxForAppend(gen)
	return inbox.AppendObservation(promptText)
}

// ActiveTurnForSoftYield reports whether Planner currently has a committed,
// user-initiated turn whose TurnInbox can accept a resume observation.
func (r *Planner) ActiveTurnForSoftYield() (uint64, bool) {
	inbox, gen := r.activeInboxForAppend(0)
	if inbox == nil || gen == 0 || !inbox.AcceptsAppend() {
		return 0, false
	}
	return gen, true
}

// PatchActiveDirectiveForGen injects a structured live ASR correction into an
// active turn (optionally pinned to expectedGen and promoting deep reasoning).
func (r *Planner) PatchActiveDirectiveForGen(expectedGen uint64, original, corrected string, promoteDeep bool) bool {
	inbox, _ := r.activeInboxForAppend(expectedGen)
	return inbox.Patch(original, corrected, promoteDeep)
}

// PatchActiveDirective injects a structured live ASR correction into the active turn.
func (r *Planner) PatchActiveDirective(original, corrected string) bool {
	return r.PatchActiveDirectiveForGen(0, original, corrected, false)
}

// PatchActiveDirectiveIfMutated atomically checks that the active turn has
// already executed at least one mutating step before injecting a correction.
func (r *Planner) PatchActiveDirectiveIfMutated(original, corrected string) bool {
	if r == nil {
		return false
	}
	r.turnMu.Lock()
	if r.activeMutatedSteps.Load() <= 0 || r.turnCancel == nil || r.activeInbox == nil {
		r.turnMu.Unlock()
		return false
	}
	if r.activeEligibleAppend && r.turnCommitGate != nil && r.turnCommitGate.Approved() {
		r.activeInbox.SetAcceptsAppend(true)
	}
	inbox := r.activeInbox
	r.turnMu.Unlock()
	return inbox.PatchWithoutPreTTFTCancel(original, corrected, false)
}

// RetractDirectiveForGen removes a misheard queued directive for expectedGen
// or appends a structured retraction notice if already drained.
func (r *Planner) RetractDirectiveForGen(expectedGen uint64, text string) (removedQueued bool, retractedActive bool) {
	if r == nil || expectedGen == 0 {
		return false, false
	}
	r.turnMu.Lock()
	if r.turnGen != expectedGen || r.activeInbox == nil {
		r.turnMu.Unlock()
		return false, false
	}
	if r.turnCancel != nil && r.activeEligibleAppend && r.turnCommitGate != nil && r.turnCommitGate.Approved() {
		r.activeInbox.SetAcceptsAppend(true)
	}
	inbox := r.activeInbox
	r.turnMu.Unlock()
	return inbox.RetractText(text)
}

func (r *Planner) takePendingDeepPromotion(gen uint64) bool {
	return r.inboxForGen(gen).TakePromoteDeep()
}

func (r *Planner) drainPendingDirectives(gen uint64) []TurnDirective {
	return r.inboxForGen(gen).Drain()
}

func (r *Planner) finishTurnAcceptingAppend(gen uint64) []TurnDirective {
	return r.inboxForGen(gen).DrainOrClose()
}

func (r *Planner) drainAndCloseAppend(gen uint64) []string {
	return TurnDirectiveGoalTexts(r.inboxForGen(gen).Close())
}

// applyLiveActorHandoffDirectives applies drained live voice directives
// (append, correction, retraction) to baseGoal on handoff to Planner,
// preserving replacement/retraction semantics instead of blindly
// concatenating corrections or retracted text onto the goal.
func applyLiveActorHandoffDirectives(
	baseGoal string,
	dirs []TurnDirective,
) (newBaseGoal string, revisions []string, notes []string, mergedClean string) {
	newBaseGoal = strings.TrimSpace(baseGoal)
	for _, dir := range dirs {
		pt := strings.TrimSpace(dir.PromptText)
		switch dir.Kind {
		case DirectiveRetraction:
			if pt != "" {
				notes = append(notes, pt)
			}
			orig := strings.TrimSpace(dir.OriginalText)
			if orig == "" {
				continue
			}
			removed := false
			for i := len(revisions) - 1; i >= 0; i-- {
				if strings.TrimSpace(revisions[i]) == orig {
					revisions = append(revisions[:i], revisions[i+1:]...)
					removed = true
					break
				}
			}
			if !removed {
				if stripped, ok := stripLastDirectiveOccurrence(newBaseGoal, orig); ok {
					newBaseGoal = stripped
				}
			}
		case DirectiveCorrection:
			if pt != "" {
				notes = append(notes, pt)
			}
			corr := strings.TrimSpace(dir.CleanGoalText)
			orig := strings.TrimSpace(dir.OriginalText)
			if corr == "" {
				continue
			}
			replaced := false
			if orig != "" {
				for i := len(revisions) - 1; i >= 0; i-- {
					if strings.EqualFold(strings.TrimSpace(revisions[i]), orig) {
						revisions[i] = corr
						replaced = true
						break
					}
				}
				if !replaced {
					if strings.EqualFold(newBaseGoal, orig) {
						newBaseGoal = corr
						replaced = true
					} else if updated, ok := replaceLastDirectiveOccurrence(newBaseGoal, orig, corr); ok {
						newBaseGoal = updated
						replaced = true
					}
				}
			}
			if !replaced {
				revisions = append(revisions, corr)
			}
		case DirectiveObservation:
			if pt != "" {
				notes = append(notes, pt)
			}
		default:
			goalText := strings.TrimSpace(dir.CleanGoalText)
			if goalText == "" {
				continue
			}
			revisions = append(revisions, goalText)
		}
	}
	parts := make([]string, 0, 1+len(revisions))
	if newBaseGoal != "" {
		parts = append(parts, newBaseGoal)
	}
	for _, rev := range revisions {
		if rev = strings.TrimSpace(rev); rev != "" {
			parts = append(parts, rev)
		}
	}
	mergedClean = strings.Join(parts, " ")
	return newBaseGoal, revisions, notes, mergedClean
}

func isWordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r)
}

// stripLastDirectiveOccurrence removes the last whole-token occurrence of
// target from base, collapsing extra whitespace at the splice boundary.
func stripLastDirectiveOccurrence(base, target string) (string, bool) {
	return replaceLastDirectiveOccurrence(base, target, "")
}

// replaceLastDirectiveOccurrence replaces the last whole-token occurrence of
// target in base with replacement (or removes it when replacement is empty).
func replaceLastDirectiveOccurrence(base, target, replacement string) (string, bool) {
	base = strings.TrimSpace(base)
	target = strings.TrimSpace(target)
	replacement = strings.TrimSpace(replacement)
	if base == "" || target == "" {
		return base, false
	}
	if strings.EqualFold(base, target) {
		return replacement, true
	}
	firstTargetRune, _ := utf8.DecodeRuneInString(target)
	lastTargetRune, _ := utf8.DecodeLastRuneInString(target)
	lowBase := strings.ToLower(base)
	lowTarget := strings.ToLower(target)
	useLower := len(lowBase) == len(base) && len(lowTarget) == len(target)
	searchEnd := len(base)
	for searchEnd >= len(target) {
		var idx int
		if useLower {
			idx = strings.LastIndex(lowBase[:searchEnd], lowTarget)
		} else {
			idx = strings.LastIndex(base[:searchEnd], target)
		}
		if idx < 0 {
			return base, false
		}
		leftOK := idx == 0 || !isWordRune(firstTargetRune)
		if !leftOK {
			prevRune, _ := utf8.DecodeLastRuneInString(base[:idx])
			leftOK = !isWordRune(prevRune)
		}
		endIdx := idx + len(target)
		rightOK := endIdx == len(base) || !isWordRune(lastTargetRune)
		if !rightOK {
			nextRune, _ := utf8.DecodeRuneInString(base[endIdx:])
			rightOK = !isWordRune(nextRune)
		}
		if leftOK && rightOK {
			left := strings.TrimSpace(base[:idx])
			right := strings.TrimSpace(base[endIdx:])
			parts := make([]string, 0, 3)
			if left != "" {
				parts = append(parts, left)
			}
			if replacement != "" {
				parts = append(parts, replacement)
			}
			if right != "" {
				parts = append(parts, right)
			}
			return strings.Join(parts, " "), true
		}
		searchEnd = idx + len(target) - 1
	}
	return base, false
}
