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
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/google/adk-recipes/contrib/go/computer-use/internal/host/cdp"
)

const (
	browserStateSnapshotTimeout = 400 * time.Millisecond
	browserStateDeltaMaxChars   = 900
	browserStateNoChangeText    = "STATE DELTA: no form/selection change (last clicks may not have registered)"
)

type browserStateSnapshot = cdp.BrowserStateSnapshot

// browserStateInspector is the optional read-only extension implemented by
// *cdp.AttachedInspector for capturing structured form/selection state snapshots.
type browserStateInspector interface {
	InspectState(ctx context.Context, tabIdx int, maxControls int) (cdp.BrowserStateSnapshot, error)
}

var _ browserStateInspector = (*cdp.AttachedInspector)(nil)

type browserValueChange struct {
	Label string
	Old   string
	New   string
}

type browserStateDelta struct {
	HasChange       bool
	URLChanged      bool
	OldURL          string
	NewURL          string
	TitleChanged    bool
	OldTitle        string
	NewTitle        string
	ValueChanges    []browserValueChange
	Checked         []string
	Unchecked       []string
	Selected        []string
	Deselected      []string
	Current         []string
	Toggled         []string
	DisabledChanged []string
	AddedCount      int
	AddedLabels     []string
	RemovedCount    int
	RemovedLabels   []string
	NewAlerts       []string
	NewStatuses     []string
	Text            string
}

func browserStateDiffEnabled() bool {
	return strings.TrimSpace(os.Getenv("ADK_COMPUTER_USE_BROWSER_STATE_DIFF")) != "0"
}

func isBrowserDiffMutatingTool(name string, _ map[string]any) bool {
	switch name {
	case "run_js", "uncomment_stage":
		return true
	default:
		return false
	}
}

type browserStateDiffTracker struct {
	mu      sync.Mutex
	bi      browserStateInspector
	timeout time.Duration
	hasPrev bool
	prev    browserStateSnapshot
}

func newBrowserStateDiffTracker(bi BrowserInspector, allowBrowserInspect bool) *browserStateDiffTracker {
	if !allowBrowserInspect || bi == nil || !browserStateDiffEnabled() {
		return nil
	}
	si, ok := bi.(browserStateInspector)
	if !ok {
		return nil
	}
	return &browserStateDiffTracker{
		bi:      si,
		timeout: browserStateSnapshotTimeout,
	}
}

func (t *browserStateDiffTracker) snapshot(ctx context.Context) (browserStateSnapshot, error) {
	snapCtx, cancel := context.WithTimeout(ctx, t.timeout)
	defer cancel()
	return t.bi.InspectState(snapCtx, -1, cdp.DefaultMaxStateControls)
}

// EnsureBaseline lazily captures the initial browser state before the first mutating GUI step.
func (t *browserStateDiffTracker) EnsureBaseline(ctx context.Context) {
	if t == nil {
		return
	}
	t.mu.Lock()
	has := t.hasPrev
	t.mu.Unlock()
	if has {
		return
	}
	snap, err := t.snapshot(ctx)
	if err != nil {
		return
	}
	t.mu.Lock()
	if !t.hasPrev {
		t.prev = snap
		t.hasPrev = true
	}
	t.mu.Unlock()
}

// SnapshotAndDiff captures the post-action state, diffs it against the previous
// snapshot, advances the baseline, and returns the compact delta string.
func (t *browserStateDiffTracker) SnapshotAndDiff(ctx context.Context) (string, bool) {
	if t == nil {
		return "", false
	}
	cur, err := t.snapshot(ctx)
	if err != nil {
		return "", false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.hasPrev {
		t.prev = cur
		t.hasPrev = true
		return "", false
	}
	delta := diffBrowserState(t.prev, cur)
	t.prev = cur
	return delta.Text, true
}

func diffBrowserState(prev, cur browserStateSnapshot) browserStateDelta {
	var d browserStateDelta

	oldURL := strings.TrimSpace(prev.URL)
	newURL := strings.TrimSpace(cur.URL)
	if oldURL != newURL {
		d.URLChanged = true
		d.OldURL = oldURL
		d.NewURL = newURL
	}
	oldTitle := collapseCompactWS(prev.Title)
	newTitle := collapseCompactWS(cur.Title)
	if oldTitle != newTitle {
		d.TitleChanged = true
		d.OldTitle = oldTitle
		d.NewTitle = newTitle
	}

	prevOrder, prevMap := indexBrowserControls(prev.Controls)
	curOrder, curMap := indexBrowserControls(cur.Controls)

	addedLabelSeen := make(map[string]struct{})
	for _, key := range curOrder {
		curC := curMap[key]
		prevC, existed := prevMap[key]
		lbl := controlDisplayLabel(curC)
		if !existed {
			d.AddedCount++
			if len(d.AddedLabels) < 4 && lbl != "" {
				if _, dup := addedLabelSeen[lbl]; !dup {
					addedLabelSeen[lbl] = struct{}{}
					d.AddedLabels = append(d.AddedLabels, lbl)
				}
			}
			if curAria := strings.ToLower(strings.TrimSpace(curC.AriaCurrent)); curAria != "" && curAria != "false" {
				d.Current = append(d.Current, lbl)
			}
			continue
		}
		if lbl == "" {
			lbl = controlDisplayLabel(prevC)
		}

		if !isCheckableInput(curC) && !isCheckableInput(prevC) {
			oldVal := sanitizedDisplayValue(prevC)
			newVal := sanitizedDisplayValue(curC)
			if oldVal != newVal {
				d.ValueChanges = append(d.ValueChanges, browserValueChange{
					Label: lbl,
					Old:   oldVal,
					New:   newVal,
				})
			}
		}

		if prevC.Checked != nil || curC.Checked != nil {
			prevOn := prevC.Checked != nil && *prevC.Checked
			curOn := curC.Checked != nil && *curC.Checked
			if !prevOn && curOn {
				d.Checked = append(d.Checked, lbl)
			} else if prevOn && !curOn {
				d.Unchecked = append(d.Unchecked, lbl)
			}
		} else {
			oldAC := strings.ToLower(strings.TrimSpace(prevC.AriaChecked))
			newAC := strings.ToLower(strings.TrimSpace(curC.AriaChecked))
			if oldAC != newAC {
				switch {
				case newAC == "true":
					d.Checked = append(d.Checked, lbl)
				case oldAC == "true":
					d.Unchecked = append(d.Unchecked, lbl)
				case newAC != "":
					d.Toggled = append(d.Toggled, fmt.Sprintf("%q %s", lbl, newAC))
				}
			}
		}

		oldAS := strings.ToLower(strings.TrimSpace(prevC.AriaSelected))
		newAS := strings.ToLower(strings.TrimSpace(curC.AriaSelected))
		if oldAS != newAS {
			if newAS == "true" {
				d.Selected = append(d.Selected, lbl)
			} else if oldAS == "true" {
				d.Deselected = append(d.Deselected, lbl)
			}
		}

		oldAP := strings.ToLower(strings.TrimSpace(prevC.AriaPressed))
		newAP := strings.ToLower(strings.TrimSpace(curC.AriaPressed))
		if oldAP != newAP {
			switch {
			case newAP == "true":
				d.Toggled = append(d.Toggled, fmt.Sprintf("%q pressed", lbl))
			case oldAP == "true":
				d.Toggled = append(d.Toggled, fmt.Sprintf("%q unpressed", lbl))
			case newAP != "":
				d.Toggled = append(d.Toggled, fmt.Sprintf("%q %s", lbl, newAP))
			}
		}

		oldAE := strings.ToLower(strings.TrimSpace(prevC.AriaExpanded))
		newAE := strings.ToLower(strings.TrimSpace(curC.AriaExpanded))
		if oldAE != newAE {
			if newAE == "true" {
				d.Toggled = append(d.Toggled, fmt.Sprintf("%q expanded", lbl))
			} else if oldAE == "true" {
				d.Toggled = append(d.Toggled, fmt.Sprintf("%q collapsed", lbl))
			}
		}

		oldCur := strings.ToLower(strings.TrimSpace(prevC.AriaCurrent))
		newCur := strings.ToLower(strings.TrimSpace(curC.AriaCurrent))
		if oldCur != newCur && newCur != "" && newCur != "false" {
			d.Current = append(d.Current, lbl)
		}

		if prevC.Disabled != curC.Disabled {
			if curC.Disabled {
				d.DisabledChanged = append(d.DisabledChanged, fmt.Sprintf("%q disabled", lbl))
			} else {
				d.DisabledChanged = append(d.DisabledChanged, fmt.Sprintf("%q enabled", lbl))
			}
		}
	}

	removedLabelSeen := make(map[string]struct{})
	for _, key := range prevOrder {
		if _, exists := curMap[key]; exists {
			continue
		}
		d.RemovedCount++
		lbl := controlDisplayLabel(prevMap[key])
		if len(d.RemovedLabels) < 4 && lbl != "" {
			if _, dup := removedLabelSeen[lbl]; !dup {
				removedLabelSeen[lbl] = struct{}{}
				d.RemovedLabels = append(d.RemovedLabels, lbl)
			}
		}
	}

	prevLive := make(map[string]struct{}, len(prev.LiveRegions))
	for _, lr := range prev.LiveRegions {
		txt := collapseCompactWS(lr.Text)
		if txt == "" {
			continue
		}
		prevLive[normalizeLiveRole(lr.Role)+"|"+txt] = struct{}{}
	}
	curLiveSeen := make(map[string]struct{}, len(cur.LiveRegions))
	for _, lr := range cur.LiveRegions {
		txt := truncateCompactText(lr.Text, 100)
		if txt == "" {
			continue
		}
		role := normalizeLiveRole(lr.Role)
		key := role + "|" + collapseCompactWS(lr.Text)
		if _, existed := prevLive[key]; existed {
			continue
		}
		if _, dup := curLiveSeen[key]; dup {
			continue
		}
		curLiveSeen[key] = struct{}{}
		if role == "alert" {
			d.NewAlerts = append(d.NewAlerts, txt)
		} else {
			d.NewStatuses = append(d.NewStatuses, txt)
		}
	}

	d.HasChange = d.URLChanged || d.TitleChanged ||
		len(d.ValueChanges) > 0 ||
		len(d.Checked) > 0 || len(d.Unchecked) > 0 ||
		len(d.Selected) > 0 || len(d.Deselected) > 0 ||
		len(d.Current) > 0 || len(d.Toggled) > 0 ||
		len(d.DisabledChanged) > 0 ||
		d.AddedCount > 0 || d.RemovedCount > 0 ||
		len(d.NewAlerts) > 0 || len(d.NewStatuses) > 0

	d.Text = formatBrowserStateDelta(d)
	return d
}

func indexBrowserControls(controls []cdp.BrowserControlState) ([]string, map[string]cdp.BrowserControlState) {
	order := make([]string, 0, len(controls))
	byKey := make(map[string]cdp.BrowserControlState, len(controls))
	seen := make(map[string]int, len(controls))
	for _, c := range controls {
		base, stableAttr := controlKeyBase(c)
		ord := seen[base]
		seen[base] = ord + 1
		key := base
		if !stableAttr || ord > 0 {
			key = fmt.Sprintf("%s#%d", base, ord)
		}
		order = append(order, key)
		byKey[key] = c
	}
	return order, byKey
}

func controlKeyBase(c cdp.BrowserControlState) (string, bool) {
	if id := strings.TrimSpace(c.ID); id != "" {
		return "id:" + id, true
	}
	if nm := strings.TrimSpace(c.Name); nm != "" {
		if isRadioControl(c) {
			// Radio inputs in a group share name; distinguish each option by label/value.
			disc := normalizeKeyPart(c.Label)
			if disc == "" && !cdp.ShouldRedactControl(c) {
				disc = normalizeKeyPart(c.Value)
			}
			if disc != "" {
				return "name:" + nm + "|" + disc, true
			}
		}
		return "name:" + nm, true
	}
	role := strings.ToLower(strings.TrimSpace(c.Role))
	if role == "" {
		role = strings.ToLower(strings.TrimSpace(c.Tag))
	}
	return role + "|" + normalizeKeyPart(c.Label), false
}

func isRadioControl(c cdp.BrowserControlState) bool {
	return strings.EqualFold(strings.TrimSpace(c.Type), "radio") ||
		strings.EqualFold(strings.TrimSpace(c.Role), "radio")
}

func isCheckableInput(c cdp.BrowserControlState) bool {
	if !strings.EqualFold(strings.TrimSpace(c.Tag), "input") {
		return false
	}
	t := strings.ToLower(strings.TrimSpace(c.Type))
	return t == "checkbox" || t == "radio"
}

func normalizeKeyPart(s string) string {
	return strings.ToLower(collapseCompactWS(s))
}

func normalizeLiveRole(role string) string {
	r := strings.ToLower(strings.TrimSpace(role))
	if r == "alert" {
		return "alert"
	}
	return "status"
}

func controlDisplayLabel(c cdp.BrowserControlState) string {
	for _, cand := range []string{c.Label, c.Name, c.ID, c.Role, c.Tag} {
		if s := truncateCompactText(cand, 60); s != "" {
			return s
		}
	}
	return "control"
}

func sanitizedDisplayValue(c cdp.BrowserControlState) string {
	return truncateCompactText(cdp.RedactControlValue(c), 60)
}

func collapseCompactWS(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func truncateCompactText(s string, maxRunes int) string {
	s = collapseCompactWS(s)
	if maxRunes <= 0 || len(s) <= maxRunes {
		return s
	}
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	if maxRunes <= 3 {
		return string(runes[:maxRunes])
	}
	return string(runes[:maxRunes-3]) + "..."
}

func formatDeltaValue(v string) string {
	if v == "" {
		return `""`
	}
	if v == "<redacted>" {
		return v
	}
	for _, r := range v {
		if unicode.IsSpace(r) || r == '"' || r == ';' || r == ',' {
			return fmt.Sprintf("%q", v)
		}
	}
	return v
}

func formatQuotedList(items []string, maxItems int) string {
	if len(items) == 0 {
		return ""
	}
	n := len(items)
	if maxItems > 0 && n > maxItems {
		n = maxItems
	}
	parts := make([]string, 0, n+1)
	for i := 0; i < n; i++ {
		parts = append(parts, fmt.Sprintf("%q", items[i]))
	}
	if len(items) > n {
		parts = append(parts, fmt.Sprintf("+%d more", len(items)-n))
	}
	return strings.Join(parts, ", ")
}

func compactURLForDelta(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return `""`
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return truncateCompactText(raw, 60)
	}
	pathPart := u.Path
	if pathPart == "" {
		pathPart = "/"
	}
	if u.RawQuery != "" {
		pathPart += "?" + u.RawQuery
	}
	if u.Fragment != "" {
		pathPart += "#" + u.Fragment
	}
	return truncateCompactText(u.Host+pathPart, 70)
}

func formatBrowserStateDelta(d browserStateDelta) string {
	if !d.HasChange {
		return browserStateNoChangeText
	}
	parts := make([]string, 0, 10)
	if d.URLChanged {
		parts = append(parts, fmt.Sprintf("url %s -> %s", compactURLForDelta(d.OldURL), compactURLForDelta(d.NewURL)))
	} else {
		parts = append(parts, "url same")
	}
	if d.TitleChanged {
		parts = append(
			parts,
			fmt.Sprintf("title %q -> %q", truncateCompactText(d.OldTitle, 35), truncateCompactText(d.NewTitle, 35)),
		)
	}
	if len(d.ValueChanges) > 0 {
		limit := min(len(d.ValueChanges), 6)
		vals := make([]string, 0, limit+1)
		for i := 0; i < limit; i++ {
			vc := d.ValueChanges[i]
			vals = append(vals, fmt.Sprintf("%q %s->%s", vc.Label, formatDeltaValue(vc.Old), formatDeltaValue(vc.New)))
		}
		if len(d.ValueChanges) > limit {
			vals = append(vals, fmt.Sprintf("+%d more", len(d.ValueChanges)-limit))
		}
		parts = append(parts, "changed: "+strings.Join(vals, ", "))
	}
	if len(d.Checked) > 0 {
		parts = append(parts, "checked: "+formatQuotedList(d.Checked, 5))
	}
	if len(d.Unchecked) > 0 {
		parts = append(parts, "unchecked: "+formatQuotedList(d.Unchecked, 5))
	}
	if len(d.Selected) > 0 {
		parts = append(parts, "selected: "+formatQuotedList(d.Selected, 5))
	}
	if len(d.Deselected) > 0 {
		parts = append(parts, "deselected: "+formatQuotedList(d.Deselected, 5))
	}
	if len(d.Current) > 0 {
		parts = append(parts, "current: "+formatQuotedList(d.Current, 4))
	}
	if len(d.Toggled) > 0 {
		limit := min(len(d.Toggled), 5)
		items := append([]string(nil), d.Toggled[:limit]...)
		if len(d.Toggled) > limit {
			items = append(items, fmt.Sprintf("+%d more", len(d.Toggled)-limit))
		}
		parts = append(parts, "toggled: "+strings.Join(items, ", "))
	}
	if len(d.DisabledChanged) > 0 {
		limit := min(len(d.DisabledChanged), 5)
		items := append([]string(nil), d.DisabledChanged[:limit]...)
		if len(d.DisabledChanged) > limit {
			items = append(items, fmt.Sprintf("+%d more", len(d.DisabledChanged)-limit))
		}
		parts = append(parts, "state: "+strings.Join(items, ", "))
	}
	if d.AddedCount > 0 {
		noun := "controls"
		if d.AddedCount == 1 {
			noun = "control"
		}
		if len(d.AddedLabels) > 0 {
			parts = append(
				parts,
				fmt.Sprintf("added %d %s (%s)", d.AddedCount, noun, formatQuotedList(d.AddedLabels, 4)),
			)
		} else {
			parts = append(parts, fmt.Sprintf("added %d %s", d.AddedCount, noun))
		}
	}
	if d.RemovedCount > 0 {
		noun := "controls"
		if d.RemovedCount == 1 {
			noun = "control"
		}
		if len(d.RemovedLabels) > 0 {
			parts = append(
				parts,
				fmt.Sprintf("removed %d %s (%s)", d.RemovedCount, noun, formatQuotedList(d.RemovedLabels, 4)),
			)
		} else {
			parts = append(parts, fmt.Sprintf("removed %d %s", d.RemovedCount, noun))
		}
	}
	if len(d.NewAlerts) > 0 {
		parts = append(parts, "new alert: "+formatQuotedList(d.NewAlerts, 3))
	}
	if len(d.NewStatuses) > 0 {
		parts = append(parts, "new status: "+formatQuotedList(d.NewStatuses, 3))
	}

	out := "STATE DELTA: " + strings.Join(parts, "; ")
	if len(out) > browserStateDeltaMaxChars {
		out = capDeltaBytes(out, browserStateDeltaMaxChars)
	}
	return out
}

func capDeltaBytes(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	if maxBytes <= 3 {
		return s[:maxBytes]
	}
	cut := maxBytes - 3
	// Avoid splitting a multi-byte UTF-8 rune.
	for cut > 0 && (s[cut]&0xc0) == 0x80 {
		cut--
	}
	return strings.TrimRight(s[:cut], " ;,") + "..."
}
