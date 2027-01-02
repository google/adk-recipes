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

// Package desktop owns all in-process desktop focus, window, modal, safety-flag,
// and Accessibility controls state under a single mutex and modal-clearing invariant.
package desktop

import (
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode"
)

const (
	// DefaultControlsTTL is the freshness window for cached AX control snapshots.
	DefaultControlsTTL = 15 * time.Second

	maxControlsSnapshot     = 96
	maxRouterControls       = 24
	maxRouterControlRef     = 32
	maxControlLabelLen      = 48
	maxControlRoleLen       = 24
	maxAppNameLen           = 48
	maxDialogTextLen        = 200
	maxSummaryBytes         = 720
	maxDecisionSummaryBytes = 4096
)

// Control describes a visible Accessibility control in normalized 0..1000 coordinates.
type Control struct {
	ID         int
	Label      string
	Role       string
	X          int
	Y          int
	W          int
	H          int
	Layer      string
	DialogText string
}

// Popup is one open menu, list, dialog or other overlay. X and Y are its center.
type Popup struct {
	Kind       string
	X, Y, W, H int
	Controls   []Control
}

// PopupOf returns the popup that spans controls.
func PopupOf(kind string, controls []Control) Popup {
	x1, y1, x2, y2 := 1000, 1000, 0, 0
	for _, c := range controls {
		x1, y1 = min(x1, c.X-c.W/2), min(y1, c.Y-c.H/2)
		x2, y2 = max(x2, c.X+c.W/2), max(y2, c.Y+c.H/2)
	}
	return Popup{Kind: kind, X: (x1 + x2) / 2, Y: (y1 + y2) / 2, W: x2 - x1, H: y2 - y1, Controls: controls}
}

// PopupsOf groups the controls that the host marked as part of an overlay layer.
func PopupsOf(controls []Control) []Popup {
	var kinds []string
	byKind := map[string][]Control{}
	for _, c := range controls {
		if c.Layer == "" {
			continue
		}
		if _, seen := byKind[c.Layer]; !seen {
			kinds = append(kinds, c.Layer)
		}
		byKind[c.Layer] = append(byKind[c.Layer], c)
	}
	out := make([]Popup, 0, len(kinds))
	for _, k := range kinds {
		out = append(out, PopupOf(k, byKind[k]))
	}
	return out
}

// RouterControl is a sanitized, click-eligible control reference for fast-path routing.
type RouterControl struct {
	Ref   int
	Label string
	Role  string
	Zone  string
}

// Cursor describes the host pointer position and optional hovered AX element.
type Cursor struct {
	X     int
	Y     int
	Label string
	Role  string
}

// Snapshot is a pure, cycle-free point-in-time view of desktop focus, modal,
// safety-flag, and frame geometry state.
type Snapshot struct {
	FrameID       int64
	Width         int
	Height        int
	FocusedApp    string
	FocusedWindow string
	AXRole        string
	TargetLabel   string
	DialogText    string
	Layer         string
	SecureInput   bool
	ScreenLocked  bool
	DisplayTimeMs int64
	ChangedRect   []float64
	CaptureRegion []float64
}

// MetaUpdate carries fields from host "ax_info", "frame_meta", or "safety_state"
// messages. Pointer fields distinguish omitted values (nil) from explicit empty
// or false values.
type MetaUpdate struct {
	FocusedApp    *string
	FocusedWindow *string
	AXRole        *string
	TargetLabel   *string
	DialogText    *string
	Layer         *string
	SecureInput   *bool
	ScreenLocked  *bool
	FrameID       *int64
	Width         *int
	Height        *int
	DisplayTimeMs *int64
	ChangedRect   []float64
	CaptureRegion []float64
}

// MetaChange summarizes what ApplyMeta modified along with the resulting Snapshot.
type MetaChange struct {
	Applied          bool
	AppChanged       bool
	WindowChanged    bool
	ModalCleared     bool
	WindowUpdated    bool
	FrameMetaUpdated bool
	Snapshot         Snapshot
}

// ControlsChange summarizes what ApplyControlsSnapshot updated.
type ControlsChange struct {
	App            string
	Summary        string
	CursorSummary  string
	SummaryChanged bool
	ModalCleared   bool
	Controls       []Control
	RouterControls []RouterControl
	Snapshot       Snapshot
}

// Option configures a desktop State instance.
type Option func(*State)

// WithClock overrides the clock used for AX controls TTL checks.
func WithClock(clock func() time.Time) Option {
	return func(s *State) {
		if clock != nil {
			s.clock = clock
		}
	}
}

// WithControlsTTL overrides the freshness TTL for cached AX controls snapshots.
func WithControlsTTL(ttl time.Duration) Option {
	return func(s *State) {
		if ttl > 0 {
			s.ttl = ttl
		}
	}
}

// State owns desktop focus, window, modal dialog, safety-flag, and Accessibility
// controls state under a single sync.RWMutex.
type State struct {
	mu    sync.RWMutex
	clock func() time.Time
	ttl   time.Duration

	focus Snapshot

	axApp             string
	axControls        []Control
	axRouterControls  []RouterControl
	axSummary         string
	axDecisionSummary string
	axCursorSummary   string
	axCapturedAt      time.Time
	axArrived         chan struct{} // closed when the next list arrives
}

// NewState constructs a State with default wall clock and 15s controls TTL.
func NewState(opts ...Option) *State {
	s := &State{
		clock: time.Now,
		ttl:   DefaultControlsTTL,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s
}

// ApplyMeta applies a host "ax_info", "frame_meta", or "safety_state" update
// under the canonical modal-clearing invariant:
//   - "ax_info" is a full focus snapshot and resets omitted focus/modal fields.
//   - "frame_meta" (and other incremental updates) clears DialogText/Layer on
//     app/window focus switches or explicit empty strings.
//   - "safety_state" updates screen_locked and secure_input without wiping focus.
func (s *State) ApplyMeta(msgType string, meta MetaUpdate) MetaChange {
	isFullAXSnapshot := msgType == "ax_info"
	hasFrameID := meta.FrameID != nil && *meta.FrameID > 0
	hasWidth := meta.Width != nil && *meta.Width > 0
	hasHeight := meta.Height != nil && *meta.Height > 0
	hasDisplayTime := meta.DisplayTimeMs != nil && *meta.DisplayTimeMs > 0
	hasChangedRect := len(meta.ChangedRect) > 0
	hasCaptureRegion := len(meta.CaptureRegion) > 0

	hasAnyField := meta.FocusedApp != nil ||
		meta.FocusedWindow != nil ||
		meta.AXRole != nil ||
		meta.TargetLabel != nil ||
		meta.DialogText != nil ||
		meta.Layer != nil ||
		meta.SecureInput != nil ||
		meta.ScreenLocked != nil ||
		hasFrameID || hasWidth || hasHeight ||
		hasDisplayTime || hasChangedRect || hasCaptureRegion

	if !isFullAXSnapshot && !hasAnyField {
		s.mu.RLock()
		snap := s.snapshotLocked()
		s.mu.RUnlock()
		return MetaChange{Applied: false, Snapshot: snap}
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	prevApp := s.focus.FocusedApp
	prevWin := s.focus.FocusedWindow
	hadModal := s.focus.DialogText != "" || s.focus.Layer != ""

	if isFullAXSnapshot {
		s.focus.FocusedApp = ""
		s.focus.FocusedWindow = ""
		s.focus.AXRole = ""
		s.focus.TargetLabel = ""
		s.focus.DialogText = ""
		s.focus.Layer = ""
		s.focus.SecureInput = false
	}

	appChanged := false
	winChanged := false
	windowUpdated := false

	if meta.FocusedApp != nil {
		if prevApp != "" && *meta.FocusedApp != prevApp {
			appChanged = true
		}
		s.focus.FocusedApp = *meta.FocusedApp
	} else if isFullAXSnapshot && prevApp != "" {
		appChanged = true
	}

	if meta.FocusedWindow != nil {
		if prevWin != "" && *meta.FocusedWindow != prevWin {
			winChanged = true
		}
		s.focus.FocusedWindow = *meta.FocusedWindow
		windowUpdated = true
	} else if isFullAXSnapshot && prevWin != "" {
		winChanged = true
	}

	// Reset stale modal state whenever focus moves to another app or window.
	if (appChanged || winChanged) && !isFullAXSnapshot {
		s.focus.DialogText = ""
		s.focus.Layer = ""
	}

	if meta.AXRole != nil {
		s.focus.AXRole = *meta.AXRole
	}
	if meta.TargetLabel != nil {
		s.focus.TargetLabel = *meta.TargetLabel
	}
	if meta.DialogText != nil {
		s.focus.DialogText = sanitizeToken(*meta.DialogText, maxDialogTextLen)
	}
	if meta.Layer != nil {
		s.focus.Layer = sanitizeLayer(*meta.Layer)
	}
	if meta.SecureInput != nil {
		s.focus.SecureInput = *meta.SecureInput
	}
	if meta.ScreenLocked != nil {
		s.focus.ScreenLocked = *meta.ScreenLocked
	}
	// Keep cached AX controls fresh on static pages while the exact same
	// non-secure app+window remains frontmost (prevents 15s silent expiry to boxes=0).
	if !appChanged && !winChanged && !s.focus.SecureInput && !s.focus.ScreenLocked &&
		s.axSummary != "" && s.axApp != "" && s.focus.FocusedApp != "" &&
		strings.EqualFold(s.axApp, s.focus.FocusedApp) {
		s.axCapturedAt = s.clock()
	}
	if hasFrameID {
		s.focus.FrameID = *meta.FrameID
	}
	if hasWidth {
		s.focus.Width = *meta.Width
	}
	if hasHeight {
		s.focus.Height = *meta.Height
	}

	frameMetaUpdated := false
	if hasDisplayTime {
		s.focus.DisplayTimeMs = *meta.DisplayTimeMs
		frameMetaUpdated = true
	}
	if hasChangedRect {
		s.focus.ChangedRect = cloneFloats(meta.ChangedRect)
		frameMetaUpdated = true
	}
	if hasCaptureRegion {
		s.focus.CaptureRegion = cloneFloats(meta.CaptureRegion)
		frameMetaUpdated = true
	}

	modalCleared := hadModal && s.focus.DialogText == "" && s.focus.Layer == ""
	return MetaChange{
		Applied:          true,
		AppChanged:       appChanged,
		WindowChanged:    winChanged,
		ModalCleared:     modalCleared,
		WindowUpdated:    windowUpdated,
		FrameMetaUpdated: frameMetaUpdated,
		Snapshot:         s.snapshotLocked(),
	}
}

// ApplyControlsSnapshot sanitizes an Accessibility controls snapshot (<=96 controls),
// rebuilds the compact summary, expanded decision summary, and router-ready list,
// and ALWAYS overwrites DialogText and Layer so stale modal dialogs never survive
// a dialog-free snapshot.
func (s *State) ApplyControlsSnapshot(
	app string,
	controls []Control,
	cursor *Cursor,
	topDialogText, topLayer string,
) ControlsChange {
	cleanApp := sanitizeToken(app, maxAppNameLen)
	cleanTopDialog := sanitizeToken(topDialogText, maxDialogTextLen)
	cleanTopLayer := sanitizeLayer(topLayer)

	capN := len(controls)
	if capN > maxControlsSnapshot {
		capN = maxControlsSnapshot
	}
	sanitized := make([]Control, 0, capN)
	for _, raw := range controls {
		if len(sanitized) >= maxControlsSnapshot {
			break
		}
		label := sanitizeToken(raw.Label, maxControlLabelLen)
		if label == "" {
			continue
		}
		id := raw.ID
		if id <= 0 {
			id = len(sanitized) + 1
		}
		layer := sanitizeLayer(raw.Layer)
		if layer == "" {
			layer = cleanTopLayer
		}
		dialogText := sanitizeToken(raw.DialogText, maxDialogTextLen)
		if dialogText == "" {
			dialogText = cleanTopDialog
		}
		if cleanTopDialog == "" && dialogText != "" {
			cleanTopDialog = dialogText
		}
		if cleanTopLayer == "" && layer != "" {
			cleanTopLayer = layer
		}
		sanitized = append(sanitized, Control{
			ID:         id,
			Label:      label,
			Role:       sanitizeRole(raw.Role),
			X:          clampCoord(raw.X),
			Y:          clampCoord(raw.Y),
			W:          clampCoord(raw.W),
			H:          clampCoord(raw.H),
			Layer:      layer,
			DialogText: dialogText,
		})
	}

	summary := formatControlsSummaryWithLimit(cleanApp, sanitized, maxSummaryBytes)
	decisionSummary := formatControlsSummaryWithLimit(cleanApp, sanitized, maxDecisionSummaryBytes)
	cursorSummary := formatCursorSummary(cursor)
	routerControls := buildRouterControls(sanitized)

	s.mu.Lock()
	hadModal := s.focus.DialogText != "" || s.focus.Layer != ""
	// Always overwrite modal state so closed dialogs never linger across snapshots.
	s.focus.DialogText = cleanTopDialog
	s.focus.Layer = cleanTopLayer

	summaryChanged := summary != s.axSummary
	s.axApp = cleanApp
	s.axControls = sanitized
	s.axRouterControls = routerControls
	s.axSummary = summary
	s.axDecisionSummary = decisionSummary
	s.axCursorSummary = cursorSummary
	s.axCapturedAt = s.clock()
	if s.axArrived != nil {
		close(s.axArrived)
		s.axArrived = nil
	}

	modalCleared := hadModal && s.focus.DialogText == "" && s.focus.Layer == ""
	snap := s.snapshotLocked()
	s.mu.Unlock()

	return ControlsChange{
		App:            cleanApp,
		Summary:        summary,
		CursorSummary:  cursorSummary,
		SummaryChanged: summaryChanged,
		ModalCleared:   modalCleared,
		Controls:       cloneControls(sanitized),
		RouterControls: cloneRouterControls(routerControls),
		Snapshot:       snap,
	}
}

// ControlsArrival reports when the last control list arrived and a channel that closes with the next one.
func (s *State) ControlsArrival() (time.Time, <-chan struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.axArrived == nil {
		s.axArrived = make(chan struct{})
	}
	return s.axCapturedAt, s.axArrived
}

// Snapshot returns a point-in-time copy of focus, modal, safety, and frame state.
func (s *State) Snapshot() Snapshot {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.snapshotLocked()
}

// LookupByRef resolves a 1-based `#N` control reference from the latest fresh snapshot.
func (s *State) LookupByRef(ref int) (Control, bool) {
	if ref <= 0 {
		return Control{}, false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if !s.controlsFreshLocked() {
		return Control{}, false
	}
	for i, c := range s.axControls {
		id := c.ID
		if id <= 0 {
			id = i + 1
		}
		if id == ref {
			return c, true
		}
	}
	return Control{}, false
}

// LookupByLabel searches the fresh AX controls cache for a unique match against
// query (exact case-insensitive first, then unique substring). Ambiguous (2+)
// or missing matches return (zero, false).
func (s *State) LookupByLabel(query string) (Control, bool) {
	want := strings.ToLower(strings.TrimSpace(query))
	if want == "" {
		return Control{}, false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if !s.controlsFreshLocked() {
		return Control{}, false
	}

	var exactMatch Control
	exactCount := 0
	var subMatch Control
	subCount := 0
	for _, c := range s.axControls {
		lbl := strings.ToLower(strings.TrimSpace(c.Label))
		if lbl == "" {
			continue
		}
		if lbl == want {
			exactMatch = c
			exactCount++
			continue
		}
		if strings.Contains(lbl, want) {
			subMatch = c
			subCount++
		}
	}
	if exactCount == 1 {
		return exactMatch, true
	}
	if exactCount > 1 {
		return Control{}, false
	}
	if subCount == 1 {
		return subMatch, true
	}
	return Control{}, false
}

// ControlAt returns the smallest-area fresh cached AX control whose normalized
// 0..1000 bounding box (centered at X, Y with dimensions W, H) contains (x, y).
func (s *State) ControlAt(x, y int) (Control, bool) {
	if x < 0 || x > 1000 || y < 0 || y > 1000 {
		return Control{}, false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if !s.controlsFreshLocked() {
		return Control{}, false
	}
	var best Control
	bestArea := 0
	found := false
	x2 := 2 * x
	y2 := 2 * y
	for _, c := range s.axControls {
		if c.W <= 0 || c.H <= 0 {
			continue
		}
		if x2 < 2*c.X-c.W || x2 > 2*c.X+c.W || y2 < 2*c.Y-c.H || y2 > 2*c.Y+c.H {
			continue
		}
		area := c.W * c.H
		if !found || area < bestArea || (area == bestArea && best.Layer == "" && c.Layer != "") {
			best = c
			bestArea = area
			found = true
		}
	}
	return best, found
}

// ControlsSummary returns the compact AX controls summary, or "" if empty or stale.
func (s *State) ControlsSummary() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.axSummary == "" || !s.snapshotFreshLocked() {
		return ""
	}
	return s.axSummary
}

// DecisionControlsSummary returns the expanded AX controls summary (up to 96
// controls / 4096 bytes) for the Decision chokepoint and fast click lane.
func (s *State) DecisionControlsSummary() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.axDecisionSummary == "" || !s.snapshotFreshLocked() {
		return ""
	}
	return s.axDecisionSummary
}

// CursorSummary returns the compact cursor context summary, or "" if empty or stale.
func (s *State) CursorSummary() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.axCursorSummary == "" || !s.snapshotFreshLocked() {
		return ""
	}
	return s.axCursorSummary
}

// FreshControlsCount reports the number of controls in the latest fresh AX snapshot
// (including 0 on a zero-control canvas) and whether a fresh snapshot exists.
func (s *State) FreshControlsCount() (int, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if !s.snapshotFreshLocked() {
		return 0, false
	}
	return len(s.axControls), true
}

// Controls returns a defensive copy of the cached controls, or nil if empty or stale.
func (s *State) Controls() []Control {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if !s.controlsFreshLocked() {
		return nil
	}
	return cloneControls(s.axControls)
}

// LastControls returns the last control list whatever its age. It is empty once the list was cleared.
func (s *State) LastControls() []Control {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return cloneControls(s.axControls)
}

// RouterControls returns a defensive copy of router-ready controls, or nil if empty or stale.
func (s *State) RouterControls() []RouterControl {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if len(s.axRouterControls) == 0 || !s.snapshotFreshLocked() {
		return nil
	}
	return cloneRouterControls(s.axRouterControls)
}

// ClearControls drops cached AX controls and summaries (e.g. on denylisted app switch).
func (s *State) ClearControls() {
	s.mu.Lock()
	s.axApp = ""
	s.axControls = nil
	s.axRouterControls = nil
	s.axSummary = ""
	s.axDecisionSummary = ""
	s.axCursorSummary = ""
	s.axCapturedAt = time.Time{}
	s.mu.Unlock()
}

// Reset clears all focus, modal, safety-flag, frame metadata, and AX controls state.
func (s *State) Reset() {
	s.mu.Lock()
	s.focus = Snapshot{}
	s.axApp = ""
	s.axControls = nil
	s.axRouterControls = nil
	s.axSummary = ""
	s.axDecisionSummary = ""
	s.axCursorSummary = ""
	s.axCapturedAt = time.Time{}
	s.mu.Unlock()
}

func (s *State) snapshotFreshLocked() bool {
	if s.axCapturedAt.IsZero() {
		return false
	}
	age := s.clock().Sub(s.axCapturedAt)
	return age >= 0 && age <= s.ttl
}

func (s *State) controlsFreshLocked() bool {
	return len(s.axControls) > 0 && s.snapshotFreshLocked()
}

func (s *State) snapshotLocked() Snapshot {
	snap := s.focus
	snap.ChangedRect = cloneFloats(s.focus.ChangedRect)
	snap.CaptureRegion = cloneFloats(s.focus.CaptureRegion)
	return snap
}

func buildRouterControls(controls []Control) []RouterControl {
	if len(controls) == 0 {
		return nil
	}
	limit := len(controls)
	if limit > maxRouterControls {
		limit = maxRouterControls
	}
	out := make([]RouterControl, 0, limit)
	seen := make(map[int]struct{}, limit)
	// Prioritize active dialog/modal controls ahead of background chrome so
	// modal buttons are never displaced by the maxRouterControls cap.
	ordered := make([]Control, 0, len(controls))
	for _, c := range controls {
		if strings.EqualFold(strings.TrimSpace(c.Layer), "dialog") || strings.TrimSpace(c.DialogText) != "" {
			ordered = append(ordered, c)
		}
	}
	for _, c := range controls {
		if !strings.EqualFold(strings.TrimSpace(c.Layer), "dialog") && strings.TrimSpace(c.DialogText) == "" {
			ordered = append(ordered, c)
		}
	}
	for i, c := range ordered {
		if len(out) >= maxRouterControls {
			break
		}
		ref := c.ID
		if ref <= 0 {
			ref = i + 1
		}
		if ref < 1 || ref > maxRouterControlRef {
			continue
		}
		if _, dup := seen[ref]; dup {
			continue
		}
		label := strings.TrimSpace(c.Label)
		if label == "" || !isValidClickCenter(c) {
			continue
		}
		seen[ref] = struct{}{}
		out = append(out, RouterControl{
			Ref:   ref,
			Label: label,
			Role:  strings.TrimSpace(c.Role),
			Zone:  controlSpatialZone(c),
		})
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func isValidClickCenter(c Control) bool {
	return c.X >= 0 && c.X <= 1000 && c.Y >= 0 && c.Y <= 1000 && (c.X > 0 || c.Y > 0)
}

func controlSpatialZone(c Control) string {
	if strings.EqualFold(strings.TrimSpace(c.Layer), "dialog") || strings.TrimSpace(c.DialogText) != "" {
		return "modal"
	}
	vZone := "mid"
	if c.Y < 240 {
		vZone = "top"
	} else if c.Y > 760 {
		vZone = "bottom"
	}
	hZone := "center"
	if c.X < 330 {
		hZone = "left"
	} else if c.X > 670 {
		hZone = "right"
	}
	if vZone == "mid" && hZone == "center" {
		return "center"
	}
	return vZone + "-" + hZone
}

func formatCursorSummary(cursor *Cursor) string {
	if cursor == nil {
		return ""
	}
	cx := clampCoord(cursor.X)
	cy := clampCoord(cursor.Y)
	label := sanitizeToken(cursor.Label, maxControlLabelLen)
	role := sanitizeRole(cursor.Role)
	if label != "" {
		return fmt.Sprintf("Cursor at (%d, %d) over [%s %q]", cx, cy, role, label)
	}
	return fmt.Sprintf("Cursor at (%d, %d)", cx, cy)
}

func formatControlsSummaryWithLimit(app string, controls []Control, limitBytes int) string {
	if len(controls) == 0 {
		return ""
	}
	var b strings.Builder
	b.Grow(256)
	if app != "" {
		b.WriteString("App: ")
		b.WriteString(app)
		b.WriteString(" | ")
	}
	written := 0
	for i, c := range controls {
		id := c.ID
		if id <= 0 {
			id = i + 1
		}
		var entry string
		if c.Layer != "" {
			entry = fmt.Sprintf("[#%d %s %q (%d,%d) layer=%s]", id, c.Role, c.Label, c.X, c.Y, c.Layer)
		} else {
			entry = fmt.Sprintf("[#%d %s %q (%d,%d)]", id, c.Role, c.Label, c.X, c.Y)
		}
		sepLen := 0
		if written > 0 {
			sepLen = 2 // ", "
		}
		if b.Len()+sepLen+len(entry) > limitBytes {
			break
		}
		if written > 0 {
			b.WriteString(", ")
		}
		b.WriteString(entry)
		written++
	}
	if written == 0 {
		return ""
	}
	return b.String()
}

func sanitizeToken(raw string, maxRunes int) string {
	if raw == "" || maxRunes <= 0 {
		return ""
	}
	var b strings.Builder
	b.Grow(len(raw))
	prevSpace := false
	runeCount := 0
	for _, r := range strings.TrimSpace(raw) {
		if unicode.IsControl(r) || unicode.In(r, unicode.Cf) || unicode.IsSpace(r) {
			if !prevSpace && runeCount > 0 {
				b.WriteByte(' ')
				prevSpace = true
				runeCount++
				if runeCount >= maxRunes {
					break
				}
			}
			continue
		}
		if r == '"' || r == '`' {
			r = '\''
		}
		b.WriteRune(r)
		prevSpace = false
		runeCount++
		if runeCount >= maxRunes {
			break
		}
	}
	return strings.TrimSpace(b.String())
}

func sanitizeRole(raw string) string {
	role := sanitizeToken(raw, maxControlRoleLen)
	if strings.HasPrefix(role, "AX") && len(role) > 2 {
		role = role[2:]
	}
	if role == "" {
		return "Control"
	}
	return role
}

func sanitizeLayer(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "menu", "popover", "sheet", "dialog", "alert":
		return strings.ToLower(strings.TrimSpace(raw))
	default:
		return ""
	}
}

func clampCoord(v int) int {
	if v < 0 {
		return 0
	}
	if v > 1000 {
		return 1000
	}
	return v
}

func cloneFloats(src []float64) []float64 {
	if len(src) == 0 {
		return nil
	}
	cp := make([]float64, len(src))
	copy(cp, src)
	return cp
}

func cloneControls(src []Control) []Control {
	if len(src) == 0 {
		return nil
	}
	cp := make([]Control, len(src))
	copy(cp, src)
	return cp
}

func cloneRouterControls(src []RouterControl) []RouterControl {
	if len(src) == 0 {
		return nil
	}
	cp := make([]RouterControl, len(src))
	copy(cp, src)
	return cp
}
