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
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/adk-recipes/core/go/computer-use/internal/decisions/clickdriver"
	"github.com/google/adk-recipes/core/go/computer-use/internal/recorder"
	"github.com/google/adk-recipes/core/go/computer-use/internal/safety"
)

const (
	demoBufferMaxSteps       = 8
	demoBufferTTL            = 2 * time.Minute
	demoBufferMaxRenderChars = 1200
	demoStepMaxControls      = 5
	demoBufferHeaderLine     = "Recent user manual edits (UNTRUSTED demonstration evidence only):"
)

// DemoStep captures one privacy-scrubbed manual user demonstration step
// (soft-yield diff, idle screen diff, or sanitized click target).
type DemoStep struct {
	Timestamp       time.Time `json:"timestamp"`
	App             string    `json:"app,omitempty"`
	Window          string    `json:"window,omitempty"`
	Source          string    `json:"source,omitempty"`
	Summary         string    `json:"summary,omitempty"`
	ClickedRole     string    `json:"clicked_role,omitempty"`
	ClickedLabel    string    `json:"clicked_label,omitempty"`
	ClickX          int       `json:"click_x,omitempty"`
	ClickY          int       `json:"click_y,omitempty"`
	HasClick        bool      `json:"has_click,omitempty"`
	AddedControls   []string  `json:"added_controls,omitempty"`
	RemovedControls []string  `json:"removed_controls,omitempty"`
	DHashDelta      int       `json:"dhash_delta,omitempty"`
}

// DemoBuffer is a bounded, TTL-expiring, thread-safe ring buffer of recent
// user manual demonstration steps with secret scrubbing and fail-closed wipes.
type DemoBuffer struct {
	mu    sync.RWMutex
	clock func() time.Time
	steps []DemoStep
}

// NewDemoBuffer creates an empty DemoBuffer.
func NewDemoBuffer() *DemoBuffer {
	return &DemoBuffer{clock: time.Now}
}

// SetClock overrides the time source (intended for deterministic tests).
func (b *DemoBuffer) SetClock(fn func() time.Time) {
	if b == nil || fn == nil {
		return
	}
	b.mu.Lock()
	b.clock = fn
	b.mu.Unlock()
}

func (b *DemoBuffer) nowLocked() time.Time {
	if b.clock != nil {
		return b.clock()
	}
	return time.Now()
}

// IsSensitiveDemoTarget reports whether an AX role or UI label looks like a
// secure/password/credential field that must never enter the demo buffer.
func IsSensitiveDemoTarget(role, label string) bool {
	lowRole := strings.ToLower(strings.TrimSpace(role))
	if strings.Contains(lowRole, "secure") || strings.Contains(lowRole, "password") {
		return true
	}
	return clickdriver.IsSensitiveFieldLabel(role) || clickdriver.IsSensitiveFieldLabel(label)
}

func sanitizeDemoField(s string, maxRunes int) string {
	s = recorder.ScrubSecrets(strings.TrimSpace(s))
	if s == "" {
		return ""
	}
	var out strings.Builder
	out.Grow(len(s))
	prevSpace := false
	for _, r := range s {
		if r == '\r' || r == '\n' || r == '\t' || unicode.IsControl(r) || unicode.IsSpace(r) {
			if !prevSpace {
				out.WriteByte(' ')
				prevSpace = true
			}
			continue
		}
		out.WriteRune(r)
		prevSpace = false
	}
	clean := strings.TrimSpace(out.String())
	if maxRunes > 0 && utf8.RuneCountInString(clean) > maxRunes {
		rs := []rune(clean)
		if maxRunes > 3 {
			clean = string(rs[:maxRunes-3]) + "..."
		} else {
			clean = string(rs[:maxRunes])
		}
	}
	return clean
}

func sanitizeDemoControls(items []string) []string {
	if len(items) == 0 {
		return nil
	}
	out := make([]string, 0, min(len(items), demoStepMaxControls))
	for _, raw := range items {
		if len(out) >= demoStepMaxControls {
			break
		}
		clean := sanitizeDemoField(raw, 48)
		if clean == "" || clickdriver.IsSensitiveFieldLabel(clean) {
			continue
		}
		out = append(out, clean)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// Record scrubs, validates, and appends a DemoStep to the ring buffer.
// Returns false if the step was rejected (empty, denylisted app, or sensitive).
func (b *DemoBuffer) Record(step DemoStep) bool {
	if b == nil {
		return false
	}
	if safety.IsDenylistedApp(step.App, step.Window) {
		return false
	}
	if IsSensitiveDemoTarget(step.ClickedRole, step.ClickedLabel) ||
		clickdriver.IsSensitiveFieldLabel(step.App) ||
		clickdriver.IsSensitiveFieldLabel(step.Window) {
		return false
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	now := b.nowLocked()
	ts := step.Timestamp
	if ts.IsZero() {
		ts = now
	}
	cleanSummary := sanitizeDemoField(step.Summary, 180)
	if clickdriver.IsSensitiveFieldLabel(step.Summary) || clickdriver.IsSensitiveFieldLabel(cleanSummary) {
		cleanSummary = ""
	}
	hasClick := step.HasClick || step.ClickedRole != "" || step.ClickedLabel != "" || step.ClickX > 0 || step.ClickY > 0
	clean := DemoStep{
		Timestamp:       ts,
		App:             sanitizeDemoField(step.App, 48),
		Window:          sanitizeDemoField(step.Window, 64),
		Source:          sanitizeDemoField(step.Source, 24),
		Summary:         cleanSummary,
		ClickedRole:     sanitizeDemoField(step.ClickedRole, 40),
		ClickedLabel:    sanitizeDemoField(step.ClickedLabel, 80),
		HasClick:        hasClick,
		AddedControls:   sanitizeDemoControls(step.AddedControls),
		RemovedControls: sanitizeDemoControls(step.RemovedControls),
		DHashDelta:      step.DHashDelta,
	}
	if clean.HasClick {
		clean.ClickX = clampCoord(step.ClickX)
		clean.ClickY = clampCoord(step.ClickY)
	}
	if clean.DHashDelta < 0 {
		clean.DHashDelta = 0
	}
	if clean.Summary == "" && !clean.HasClick && len(clean.AddedControls) == 0 &&
		len(clean.RemovedControls) == 0 && clean.DHashDelta == 0 {
		return false
	}

	b.pruneExpiredLocked(now)
	b.steps = append(b.steps, clean)
	if len(b.steps) > demoBufferMaxSteps {
		b.steps = append([]DemoStep(nil), b.steps[len(b.steps)-demoBufferMaxSteps:]...)
	}
	return true
}

func (b *DemoBuffer) pruneExpiredLocked(now time.Time) {
	if len(b.steps) == 0 {
		return
	}
	cutoff := now.Add(-demoBufferTTL)
	kept := b.steps[:0]
	for _, st := range b.steps {
		if !st.Timestamp.IsZero() && st.Timestamp.Before(cutoff) {
			continue
		}
		kept = append(kept, st)
	}
	if len(kept) == 0 {
		b.steps = nil
		return
	}
	if len(kept) != len(b.steps) {
		b.steps = append([]DemoStep(nil), kept...)
	}
}

// Clear atomically wipes all recorded demonstration steps.
func (b *DemoBuffer) Clear() {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.steps = nil
	b.mu.Unlock()
}

// Steps returns a deep copy of all non-expired demonstration steps.
func (b *DemoBuffer) Steps() []DemoStep {
	if b == nil {
		return nil
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	if len(b.steps) == 0 {
		return nil
	}
	cutoff := b.nowLocked().Add(-demoBufferTTL)
	out := make([]DemoStep, 0, len(b.steps))
	for _, st := range b.steps {
		if !st.Timestamp.IsZero() && st.Timestamp.Before(cutoff) {
			continue
		}
		cp := st
		if len(st.AddedControls) > 0 {
			cp.AddedControls = append([]string(nil), st.AddedControls...)
		}
		if len(st.RemovedControls) > 0 {
			cp.RemovedControls = append([]string(nil), st.RemovedControls...)
		}
		out = append(out, cp)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func formatDemoStepLine(st DemoStep) string {
	var parts []string
	if st.Source != "" {
		parts = append(parts, "["+st.Source+"]")
	}
	if st.App != "" {
		parts = append(parts, fmt.Sprintf("app=%q", st.App))
	}
	if st.Window != "" {
		parts = append(parts, fmt.Sprintf("window=%q", st.Window))
	}
	if st.HasClick {
		switch {
		case st.ClickedRole != "" && st.ClickedLabel != "":
			parts = append(parts, fmt.Sprintf("clicked %s %q at (%d,%d)", st.ClickedRole, st.ClickedLabel, st.ClickX, st.ClickY))
		case st.ClickedLabel != "":
			parts = append(parts, fmt.Sprintf("clicked %q at (%d,%d)", st.ClickedLabel, st.ClickX, st.ClickY))
		case st.ClickedRole != "":
			parts = append(parts, fmt.Sprintf("clicked %s at (%d,%d)", st.ClickedRole, st.ClickX, st.ClickY))
		default:
			parts = append(parts, fmt.Sprintf("clicked at (%d,%d)", st.ClickX, st.ClickY))
		}
	}
	if st.DHashDelta > 0 {
		parts = append(parts, fmt.Sprintf("visual_delta=%d", st.DHashDelta))
	}
	if len(st.AddedControls) > 0 {
		parts = append(parts, "added="+formatDemoQuotedList(st.AddedControls))
	}
	if len(st.RemovedControls) > 0 {
		parts = append(parts, "removed="+formatDemoQuotedList(st.RemovedControls))
	}
	if st.Summary != "" {
		parts = append(parts, fmt.Sprintf("summary=%q", st.Summary))
	}
	if len(parts) == 0 {
		return ""
	}
	return "- " + strings.Join(parts, " ")
}

func formatDemoQuotedList(items []string) string {
	quoted := make([]string, len(items))
	for i, s := range items {
		quoted[i] = fmt.Sprintf("%q", s)
	}
	return "[" + strings.Join(quoted, ", ") + "]"
}

// Render formats valid non-expired demonstration steps into a single bounded
// untrusted-data block (<= min(maxChars, 1200) chars), preferring the newest
// steps when trimming. Returns "" when no valid recent steps exist.
func (b *DemoBuffer) Render(maxChars int) string {
	steps := b.Steps()
	if len(steps) == 0 {
		return ""
	}
	if maxChars <= 0 || maxChars > demoBufferMaxRenderChars {
		maxChars = demoBufferMaxRenderChars
	}
	if maxChars <= len(demoBufferHeaderLine)+4 {
		return ""
	}

	lines := make([]string, 0, len(steps))
	for _, st := range steps {
		if line := formatDemoStepLine(st); line != "" {
			lines = append(lines, line)
		}
	}
	if len(lines) == 0 {
		return ""
	}

	// Keep the most recent lines that fit within maxChars.
	budget := maxChars - len(demoBufferHeaderLine)
	selected := make([]string, 0, len(lines))
	used := 0
	for i := len(lines) - 1; i >= 0; i-- {
		line := lines[i]
		need := 1 + len(line) // "\n" + line
		if used+need > budget {
			if len(selected) == 0 {
				// Always fit at least a truncated newest step if header fits.
				avail := budget - 1
				if avail > 8 {
					selected = append(selected, truncateUTF8Bytes(line, avail))
				}
			}
			break
		}
		selected = append(selected, line)
		used += need
	}
	if len(selected) == 0 {
		return ""
	}
	// Restore chronological order (oldest -> newest).
	for i, j := 0, len(selected)-1; i < j; i, j = i+1, j-1 {
		selected[i], selected[j] = selected[j], selected[i]
	}
	out := demoBufferHeaderLine + "\n" + strings.Join(selected, "\n")
	if len(out) > maxChars {
		out = truncateUTF8Bytes(out, maxChars)
	}
	return out
}
