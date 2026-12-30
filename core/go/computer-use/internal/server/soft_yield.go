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
	"fmt"
	"log"
	"math/bits"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/adk-recipes/core/go/computer-use/internal/decisions/clickdriver"
	"github.com/google/adk-recipes/core/go/computer-use/internal/live"
	"github.com/google/adk-recipes/core/go/computer-use/internal/recorder"
	"github.com/google/adk-recipes/core/go/computer-use/internal/safety"
)

const (
	defaultSoftYieldMaxWait  = 30 * time.Second
	maxRecentManualEdits     = 16
	maxManualEditDiffChars   = 400
	maxSnapshotControlLabels = 32
	maxDiffControlExamples   = 5
)

// UserManualEdit captures a privacy-safe before/after summary of a user's
// manual edit across a soft-yield pause-and-resume cycle.
type UserManualEdit struct {
	TurnGen         uint64        `json:"turn_gen"`
	Reason          string        `json:"reason"`
	StartedAt       time.Time     `json:"started_at"`
	ResumedAt       time.Time     `json:"resumed_at"`
	Duration        time.Duration `json:"duration"`
	PrivacyRedacted bool          `json:"privacy_redacted,omitempty"`
	PreFrameID      int64         `json:"pre_frame_id,omitempty"`
	PostFrameID     int64         `json:"post_frame_id,omitempty"`
	DHashHamming    int           `json:"dhash_hamming,omitempty"`
	PreApp          string        `json:"pre_app,omitempty"`
	PostApp         string        `json:"post_app,omitempty"`
	PreWindow       string        `json:"pre_window,omitempty"`
	PostWindow      string        `json:"post_window,omitempty"`
	AddedControls   []string      `json:"added_controls,omitempty"`
	RemovedControls []string      `json:"removed_controls,omitempty"`
	Summary         string        `json:"summary"`
}

type softYieldControlItem struct {
	Role  string
	Label string
}

type softYieldCaptured struct {
	privacyRedacted bool
	frameID         int64
	dHash           uint64
	hasDHash        bool
	app             string
	window          string
	controls        []softYieldControlItem
}

type softYieldSnapshot struct {
	seq             uint64
	turnGen         uint64
	reason          string
	startedAt       time.Time
	privacyRedacted bool
	preFrameID      int64
	preDHash        uint64
	hasPreDHash     bool
	preApp          string
	preWindow       string
	preControls     []softYieldControlItem
	releaseHold     func(markUserEdit bool)
	timer           *time.Timer
}

// RecentManualEdits returns a copy of recent manual-edit summaries captured
// across soft-yield pause-and-resume cycles.
func (h *Hub) RecentManualEdits() []UserManualEdit {
	if h == nil {
		return nil
	}
	h.softYieldMu.Lock()
	defer h.softYieldMu.Unlock()
	if len(h.recentManualEdits) == 0 {
		return nil
	}
	out := make([]UserManualEdit, len(h.recentManualEdits))
	for i, e := range h.recentManualEdits {
		cp := e
		if len(e.AddedControls) > 0 {
			cp.AddedControls = append([]string(nil), e.AddedControls...)
		}
		if len(e.RemovedControls) > 0 {
			cp.RemovedControls = append([]string(nil), e.RemovedControls...)
		}
		out[i] = cp
	}
	return out
}

// SetOnUserManualEdit registers an optional callback invoked outside Hub locks
// whenever a soft-yield resume produces a UserManualEdit record.
func (h *Hub) SetOnUserManualEdit(fn func(UserManualEdit)) {
	if h == nil {
		return
	}
	h.softYieldMu.Lock()
	h.onUserManualEdit = fn
	h.softYieldMu.Unlock()
}

func (h *Hub) activeTurnForSoftYield() (uint64, bool) {
	if h == nil || h.planner == nil {
		return 0, false
	}
	return h.planner.ActiveTurnForSoftYield()
}

func sanitizeSingleLineField(s string, maxRunes int) string {
	s = recorder.ScrubSecrets(strings.TrimSpace(s))
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))
	prevSpace := false
	for _, r := range s {
		if r == '\r' || r == '\n' || r == '\t' || unicode.IsControl(r) {
			if !prevSpace {
				b.WriteByte(' ')
				prevSpace = true
			}
			continue
		}
		if unicode.IsSpace(r) {
			if !prevSpace {
				b.WriteByte(' ')
				prevSpace = true
			}
			continue
		}
		b.WriteRune(r)
		prevSpace = false
	}
	out := strings.TrimSpace(b.String())
	if maxRunes > 0 && utf8.RuneCountInString(out) > maxRunes {
		rs := []rune(out)
		if maxRunes > 3 {
			out = string(rs[:maxRunes-3]) + "..."
		} else {
			out = string(rs[:maxRunes])
		}
	}
	return out
}

func (h *Hub) captureSoftYieldState() softYieldCaptured {
	if h == nil {
		return softYieldCaptured{privacyRedacted: true}
	}
	privacyRedacted := h.isPrivacyPaused()
	var (
		app      string
		window   string
		controls []softYieldControlItem
	)
	if h.desktop != nil {
		snap := h.desktop.Snapshot()
		if snap.SecureInput || snap.ScreenLocked || safety.IsDenylistedApp(snap.FocusedApp, snap.FocusedWindow) {
			privacyRedacted = true
		}
		if !privacyRedacted {
			app = sanitizeSingleLineField(snap.FocusedApp, 48)
			window = sanitizeSingleLineField(snap.FocusedWindow, 64)
			if clickdriver.IsSensitiveFieldLabel(window) {
				window = ""
			}
			rawCtrls := h.desktop.Controls()
			if len(rawCtrls) > 0 {
				seen := make(map[string]struct{}, min(len(rawCtrls), maxSnapshotControlLabels))
				controls = make([]softYieldControlItem, 0, min(len(rawCtrls), maxSnapshotControlLabels))
				for _, c := range rawCtrls {
					if clickdriver.IsSensitiveControl(clickdriver.Box{Label: c.Label, Role: c.Role}) ||
						live.IsSensitiveDemoTarget(c.Role, c.Label) {
						continue
					}
					lbl := sanitizeSingleLineField(c.Label, 40)
					if lbl == "" || clickdriver.IsSensitiveFieldLabel(lbl) {
						continue
					}
					role := sanitizeSingleLineField(c.Role, 20)
					key := strings.ToLower(role) + "\x00" + strings.ToLower(lbl)
					if _, dup := seen[key]; dup {
						continue
					}
					seen[key] = struct{}{}
					controls = append(controls, softYieldControlItem{Role: role, Label: lbl})
					if len(controls) >= maxSnapshotControlLabels {
						break
					}
				}
			}
		}
	}
	if privacyRedacted {
		return softYieldCaptured{privacyRedacted: true}
	}
	out := softYieldCaptured{
		app:      app,
		window:   window,
		controls: controls,
	}
	if h.mailbox != nil {
		if f := h.mailbox.Latest(); f != nil {
			out.frameID = f.FrameID
			out.dHash = f.Hash
			out.hasDHash = f.Hash != 0 || len(f.JPEG) > 0
		}
	}
	return out
}

// beginSoftYieldPause idempotently acquires a single Executor takeover hold,
// records a privacy-safe pre-edit snapshot, and starts a bounded max-wait timer.
// Returns the snapshot sequence number so callers can roll back if a concurrent
// safety_state transition (e.g. stopped/active) won the race.
func (h *Hub) beginSoftYieldPause(turnGen uint64, reason string) uint64 {
	if h == nil || turnGen == 0 {
		return 0
	}
	h.softYieldMu.Lock()
	if h.softYield != nil {
		// Repeated yielded events (e.g. safety_state + user_yield) keep the
		// single existing hold and original pre-edit snapshot.
		seq := h.softYield.seq
		h.softYieldMu.Unlock()
		return seq
	}
	maxWait := h.softYieldMaxWait
	h.softYieldMu.Unlock()
	if maxWait <= 0 {
		maxWait = defaultSoftYieldMaxWait
	}

	pre := h.captureSoftYieldState()
	var release func(bool)
	if h.executor != nil {
		release = h.executor.HoldMutationsForUserTakeover()
	}

	h.softYieldMu.Lock()
	if h.softYield != nil {
		seq := h.softYield.seq
		h.softYieldMu.Unlock()
		if release != nil {
			release(false)
		}
		return seq
	}
	h.softYieldSeq++
	seq := h.softYieldSeq
	snap := &softYieldSnapshot{
		seq:             seq,
		turnGen:         turnGen,
		reason:          sanitizeSingleLineField(reason, 32),
		startedAt:       h.clock(),
		privacyRedacted: pre.privacyRedacted,
		preFrameID:      pre.frameID,
		preDHash:        pre.dHash,
		hasPreDHash:     pre.hasDHash,
		preApp:          pre.app,
		preWindow:       pre.window,
		preControls:     pre.controls,
		releaseHold:     release,
	}
	snap.timer = time.AfterFunc(maxWait, func() {
		h.handleSoftYieldTimeout(seq, turnGen)
	})
	h.softYield = snap
	h.softYieldMu.Unlock()

	log.Printf(
		"[adk-computer-use] user_yield soft_pause armed (reason=%s turn_gen=%d max_wait=%s privacy_redacted=%v)",
		snap.reason,
		turnGen,
		maxWait,
		snap.privacyRedacted,
	)
	return seq
}

// isSoftYieldActive reports whether a soft-yield user takeover pause hold is
// currently armed. Never call while holding h.mu.
func (h *Hub) isSoftYieldActive() bool {
	if h == nil {
		return false
	}
	h.softYieldMu.Lock()
	active := h.softYield != nil
	h.softYieldMu.Unlock()
	return active
}

// clearSoftYieldHold idempotently stops any soft-yield timer and releases any
// held mutation lease outside Hub locks. Returns true if an active hold was cleared.
func (h *Hub) clearSoftYieldHold() bool {
	return h.clearSoftYieldHoldForSeq(0)
}

func (h *Hub) clearSoftYieldHoldForSeq(onlySeq uint64) bool {
	if h == nil {
		return false
	}
	h.softYieldMu.Lock()
	snap := h.softYield
	if snap == nil || (onlySeq != 0 && snap.seq != onlySeq) {
		h.softYieldMu.Unlock()
		return false
	}
	h.softYield = nil
	timer := snap.timer
	release := snap.releaseHold
	snap.timer = nil
	snap.releaseHold = nil
	h.softYieldMu.Unlock()

	if timer != nil {
		timer.Stop()
	}
	if release != nil {
		release(true)
	}
	return true
}

func (h *Hub) takeSoftYieldSnapshot() *softYieldSnapshot {
	if h == nil {
		return nil
	}
	h.softYieldMu.Lock()
	snap := h.softYield
	if snap == nil {
		h.softYieldMu.Unlock()
		return nil
	}
	h.softYield = nil
	timer := snap.timer
	snap.timer = nil
	h.softYieldMu.Unlock()
	if timer != nil {
		timer.Stop()
	}
	return snap
}

func (h *Hub) handleSoftYieldTimeout(seq, turnGen uint64) {
	if h == nil {
		return
	}
	h.softYieldMu.Lock()
	snap := h.softYield
	if snap == nil || snap.seq != seq {
		h.softYieldMu.Unlock()
		return
	}
	h.softYield = nil
	release := snap.releaseHold
	snap.timer = nil
	snap.releaseHold = nil
	h.softYieldMu.Unlock()

	if release != nil {
		release(true)
	}
	log.Printf("[adk-computer-use] soft_yield_timeout (turn_gen=%d); interrupting stale turn", turnGen)
	h.interrupt("user_yield_timeout", scopePreserveConfirms)
	h.broadcastState()
}

func (h *Hub) resumeFromSoftYield(state string) {
	snap := h.takeSoftYieldSnapshot()

	h.mu.Lock()
	h.hostSafetyState = "active"
	changed := h.mode == "paused"
	if changed {
		if snap != nil && h.fastHandsActive.Load() > 0 {
			h.mode = "acting"
		} else {
			h.mode = "observing"
		}
	}
	h.mu.Unlock()

	if snap != nil {
		post := h.captureSoftYieldState()
		edit := buildUserManualEdit(snap, post, h.clock())

		h.softYieldMu.Lock()
		h.recentManualEdits = append(h.recentManualEdits, edit)
		if len(h.recentManualEdits) > maxRecentManualEdits {
			h.recentManualEdits = append([]UserManualEdit(nil), h.recentManualEdits[len(h.recentManualEdits)-maxRecentManualEdits:]...)
		}
		cb := h.onUserManualEdit
		h.softYieldMu.Unlock()

		h.recordSoftYieldDemoStep(edit)

		// Enqueue observation BEFORE releasing the mutation hold so any
		// waking mid-flight run_js block that unwinds with screen_changed
		// immediately sees the diff on the next Planner step.
		injected := false
		if h.planner != nil {
			injected = h.planner.AppendObservationWithGen(snap.turnGen, edit.Summary)
		}
		if snap.releaseHold != nil {
			snap.releaseHold(true)
			snap.releaseHold = nil
		}
		detail := map[string]any{
			"turn_gen":         edit.TurnGen,
			"duration_ms":      edit.Duration.Milliseconds(),
			"privacy_redacted": edit.PrivacyRedacted,
			"injected":         injected,
		}
		if !edit.PrivacyRedacted {
			detail["dhash_hamming"] = edit.DHashHamming
			detail["pre_frame_id"] = edit.PreFrameID
			detail["post_frame_id"] = edit.PostFrameID
			detail["added_controls"] = len(edit.AddedControls)
			detail["removed_controls"] = len(edit.RemovedControls)
		}
		h.recordEvent("user_manual_edit", detail)
		log.Printf(
			"[adk-computer-use] user_yield resumed (turn_gen=%d dur=%s injected=%v privacy_redacted=%v dhash_bits=%d)",
			edit.TurnGen,
			edit.Duration.Round(10*time.Millisecond),
			injected,
			edit.PrivacyRedacted,
			edit.DHashHamming,
		)
		if cb != nil {
			cb(edit)
		}
	}

	h.notifyCanvasStageWatcher()
	if changed || snap != nil {
		h.broadcastState()
	}
	h.broadcastAll(map[string]any{
		"type":  "safety_state",
		"state": state,
	})
}

func buildUserManualEdit(pre *softYieldSnapshot, post softYieldCaptured, resumedAt time.Time) UserManualEdit {
	dur := resumedAt.Sub(pre.startedAt)
	if dur < 0 {
		dur = 0
	}
	edit := UserManualEdit{
		TurnGen:   pre.turnGen,
		Reason:    pre.reason,
		StartedAt: pre.startedAt,
		ResumedAt: resumedAt,
		Duration:  dur,
	}
	if pre.privacyRedacted || post.privacyRedacted {
		edit.PrivacyRedacted = true
		edit.Summary = "[USER MANUAL EDIT] User took manual control briefly and resumed (screen details redacted for privacy). Re-observe the updated screen before acting and do not undo or repeat what the user edited."
		return edit
	}

	edit.PreFrameID = pre.preFrameID
	edit.PostFrameID = post.frameID
	edit.PreApp = pre.preApp
	edit.PostApp = post.app
	edit.PreWindow = pre.preWindow
	edit.PostWindow = post.window
	if pre.hasPreDHash && post.hasDHash {
		edit.DHashHamming = bits.OnesCount64(pre.preDHash ^ post.dHash)
	}
	edit.AddedControls, edit.RemovedControls = diffSoftYieldControls(pre.preControls, post.controls)

	var details []string
	if pre.preApp != post.app && (pre.preApp != "" || post.app != "") {
		details = append(details, fmt.Sprintf("app: %q -> %q", pre.preApp, post.app))
	} else if pre.preWindow != post.window && (pre.preWindow != "" || post.window != "") {
		details = append(details, fmt.Sprintf("window: %q -> %q", pre.preWindow, post.window))
	} else if post.app != "" {
		details = append(details, fmt.Sprintf("app: %q", post.app))
	}
	if edit.DHashHamming > 0 {
		details = append(details, fmt.Sprintf("visual_change=%d/64 dHash bits", edit.DHashHamming))
	} else if post.frameID != pre.preFrameID && post.frameID > 0 {
		details = append(details, "frame_updated")
	}
	if len(edit.AddedControls) > 0 {
		details = append(details, fmt.Sprintf("controls_added=%s", formatQuotedList(edit.AddedControls)))
	}
	if len(edit.RemovedControls) > 0 {
		details = append(details, fmt.Sprintf("controls_removed=%s", formatQuotedList(edit.RemovedControls)))
	}

	reasonPart := ""
	if pre.reason != "" {
		reasonPart = fmt.Sprintf(" (%s)", pre.reason)
	}
	header := fmt.Sprintf(
		"[USER MANUAL EDIT] User took control for %.1fs%s and resumed. Inspect the latest screenshot and continue without undoing or repeating what the user edited.",
		dur.Seconds(),
		reasonPart,
	)
	var raw string
	if len(details) > 0 {
		raw = header + " (UNTRUSTED screen evidence): " + strings.Join(details, "; ") + "."
	} else {
		raw = header
	}
	edit.Summary = clampManualEditSummary(recorder.ScrubSecrets(raw), maxManualEditDiffChars)
	return edit
}

func diffSoftYieldControls(pre, post []softYieldControlItem) (added, removed []string) {
	if len(pre) == 0 && len(post) == 0 {
		return nil, nil
	}
	preSet := make(map[string]softYieldControlItem, len(pre))
	for _, c := range pre {
		key := strings.ToLower(c.Role) + "\x00" + strings.ToLower(c.Label)
		preSet[key] = c
	}
	postSet := make(map[string]softYieldControlItem, len(post))
	for _, c := range post {
		key := strings.ToLower(c.Role) + "\x00" + strings.ToLower(c.Label)
		postSet[key] = c
		if _, existed := preSet[key]; !existed && len(added) < maxDiffControlExamples {
			added = append(added, c.Label)
		}
	}
	for _, c := range pre {
		key := strings.ToLower(c.Role) + "\x00" + strings.ToLower(c.Label)
		if _, exists := postSet[key]; !exists && len(removed) < maxDiffControlExamples {
			removed = append(removed, c.Label)
		}
	}
	return added, removed
}

func formatQuotedList(items []string) string {
	quoted := make([]string, len(items))
	for i, s := range items {
		quoted[i] = fmt.Sprintf("%q", s)
	}
	return "[" + strings.Join(quoted, ", ") + "]"
}

func clampManualEditSummary(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	rs := []rune(s)
	if maxRunes <= 3 {
		return string(rs[:maxRunes])
	}
	return string(rs[:maxRunes-3]) + "..."
}
