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

package jscanvas

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/google/adk-recipes/core/go/computer-use/internal/decisions/clickdriver"
	"github.com/google/adk-recipes/core/go/computer-use/internal/desktop"
	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/core/go/computer-use/internal/recorder"
)

const (
	maxMenuOpenOptions = 12
	menuGuardSamePoint = 2
	menuGuardSameSpot  = 11
)

// PopupProbe lists the open popups. ok is false when it cannot tell.
type PopupProbe func(ctx context.Context) (popups []desktop.Popup, ok bool)

// MenuOpen describes the popup that made a block stop.
type MenuOpen struct {
	Kind     string   `json:"kind"`
	OpenedBy string   `json:"opened_by,omitempty"`
	Stopped  string   `json:"stopped_before"`
	Options  []string `json:"options,omitempty"` // label, #ref when known, and center
}

// menuGuard remembers which popups were open before the block acted and which controls the script was shown since.
type menuGuard struct {
	on       bool
	planner  bool // the planner wrote the block
	sawStart bool // the planner saw the screen the block starts from: it wrote this block or the one before
	started  bool
	noInfo   bool
	fromHost bool
	base     []desktop.Popup
	shown    []ControlView // controls() without a filter: only an exact center counts as chosen
	picked   []ControlView // find() or controls(filter): anywhere on the control counts
	known    popupMemory
	x, y     int // last pointer action
	pointed  bool
	field    Field // has the focus, as far as it is known
	lastOp   string
	open     *desktop.Popup
	stopped  string
}

// popupMemory holds the popups that were open when a planner block of this request began or ended,
// so the planner has seen them and can aim at them after they close.
type popupMemory struct {
	goal string
	seen []seenPopup
}

// seenPopup also keeps where the popup sat relative to the click that opened it, because menus move with their button.
type seenPopup struct {
	desktop.Popup
	dx, dy   int
	anchored bool
}

const (
	maxSeenPopups  = 24
	seenPopupDrift = 8
)

// remember stores the popups on screen as the block starts. x and y are the last pointer action before it.
func (m *popupMemory) remember(goal string, open []desktop.Popup, x, y int, pointed bool) {
	if goal != m.goal {
		*m = popupMemory{goal: goal}
	}
	for _, p := range open {
		if len(m.seen) < maxSeenPopups && !m.has(p, x, y, pointed) {
			m.seen = append(m.seen, seenPopup{Popup: p, dx: p.X - x, dy: p.Y - y, anchored: pointed})
		}
	}
}

func (m *popupMemory) has(p desktop.Popup, x, y int, pointed bool) bool {
	near := func(a, b int) bool { return absInt(a-b) <= seenPopupDrift }
	for _, s := range m.seen {
		if s.Kind != p.Kind || !near(s.W, p.W) || !near(s.H, p.H) || !sameLabels(s.Controls, p.Controls) {
			continue
		}
		if (near(s.X, p.X) && near(s.Y, p.Y)) ||
			(pointed && s.anchored && near(s.dx, p.X-x) && near(s.dy, p.Y-y)) {
			return true
		}
	}
	return false
}

func sameLabels(a, b []desktop.Control) bool {
	return slices.EqualFunc(a, b, func(x, y desktop.Control) bool { return x.Label == y.Label })
}

func isClickOp(op string) bool {
	switch op {
	case "click", "double_click", "triple_click", "right_click":
		return true
	default:
		return false
	}
}

// next starts a block's guard with what the earlier blocks learned.
func (g *menuGuard) next(on, planner bool) menuGuard {
	return menuGuard{on: on, planner: planner, sawStart: planner || g.planner, known: g.known, x: g.x, y: g.y, pointed: g.pointed, field: g.field}
}

func (g *menuGuard) sense(filtered bool, ctrls ...ControlView) {
	if !g.on {
		return
	}
	if filtered {
		g.picked = append(g.picked, ctrls...)
	} else {
		g.shown = append(g.shown, ctrls...)
	}
}

// rebase accepts the current screen as known, for sensing whose coordinates the guard cannot see.
func (g *menuGuard) rebase() { g.started, g.sawStart = false, false }

// chose reports that the script read (x, y) from a sensed control and that the control is the option
// now at that point, not something the popup has since covered.
func (g *menuGuard) chose(opts []desktop.Control, x, y int) bool {
	at := optionAt(opts, x, y)
	isOption := func(c ControlView) bool { return at < 0 || sameSpot(c, opts[at]) }
	for _, c := range g.shown {
		if absInt(x-c.X) <= menuGuardSamePoint && absInt(y-c.Y) <= menuGuardSamePoint && isOption(c) {
			return true
		}
	}
	for _, c := range g.picked {
		if inBox(x, y, c.X, c.Y, c.W, c.H, menuGuardSamePoint) && isOption(c) {
			return true
		}
	}
	return false
}

func sameSpot(c ControlView, o desktop.Control) bool {
	return absInt(c.X-o.X) <= menuGuardSameSpot && absInt(c.Y-o.Y) <= menuGuardSameSpot
}

// check runs before a mutating op and reports whether the op is a guess at a popup that its author has not seen.
func (g *menuGuard) check(ctx context.Context, c *Canvas, op string, args map[string]any, goal string) (stop bool) {
	if !g.on || g.noInfo {
		return false
	}
	if !g.started {
		popups, fromHost, ok := c.openPopups(ctx)
		g.started, g.noInfo, g.fromHost, g.base = true, !ok, fromHost, popups
		if g.sawStart {
			g.known.remember(goal, popups, g.x, g.y, g.pointed)
		}
		return false
	}
	x, okX := intArgOK(args, "x")
	y, okY := intArgOK(args, "y")
	if !isClickOp(op) || strArg(args, "target") != "" || !okX || !okY {
		return false
	}
	cur, fromHost, ok := c.openPopups(ctx)
	if !ok || fromHost != g.fromHost {
		return false
	}
	var hit *desktop.Popup
	for _, p := range newPopups(g.base, cur) {
		if inBox(x, y, p.X, p.Y, p.W, p.H, 0) && !g.known.has(p, g.x, g.y, g.pointed) && (hit == nil || p.W*p.H < hit.W*hit.H) {
			hit = &p
		}
	}
	if hit == nil || g.chose(hit.Controls, x, y) {
		return false
	}
	// A table cell that turns into an editor under the pointer is no menu, and a click into a text field chooses nothing.
	if at := optionAt(hit.Controls, x, y); at >= 0 && clickdriver.IsEditableTextRole(hit.Controls[at].Role) {
		return false
	}
	g.open, g.stopped = hit, strings.TrimSpace(op+" "+summarizeActionTarget(op, args, protocol.ActionCommand{}))
	return true
}

// openPopups asks the browser when one is attached, and otherwise reads the controls the host already pushed.
func (c *Canvas) openPopups(ctx context.Context) (popups []desktop.Popup, fromHost, ok bool) {
	if c.isPrivacyPaused() {
		return nil, false, false
	}
	if c.cfg.OpenPopups != nil {
		if popups, ok = c.cfg.OpenPopups(ctx); ok {
			return popups, true, true
		}
	}
	if c.cfg.Desktop == nil {
		return nil, false, false
	}
	ctrls := c.cfg.Desktop.LastControls() // hosts send the list only when it changes
	return desktop.PopupsOf(ctrls), false, len(ctrls) > 0
}

// newPopups returns the popups in cur that base did not have. A menu or list that stayed
// open counts as new only where it shows other options, such as a submenu or new suggestions.
func newPopups(base, cur []desktop.Popup) []desktop.Popup {
	var out []desktop.Popup
	for _, p := range cur {
		known := false
		for _, b := range base {
			if b.Kind == p.Kind && overlapsMostly(b, p) {
				known = true
				break
			}
		}
		if !known {
			out = append(out, p)
			continue
		}
		if p.Kind != "menu" && p.Kind != "listbox" {
			continue
		}
		var fresh []desktop.Control
		for _, ctrl := range p.Controls {
			if !hasControl(base, ctrl) {
				fresh = append(fresh, ctrl)
			}
		}
		if len(fresh) > 0 {
			out = append(out, desktop.PopupOf(p.Kind, fresh))
		}
	}
	return out
}

func hasControl(popups []desktop.Popup, want desktop.Control) bool {
	for _, p := range popups {
		for _, c := range p.Controls {
			if strings.EqualFold(c.Label, want.Label) && c.Role == want.Role {
				return true
			}
		}
	}
	return false
}

func overlapsMostly(a, b desktop.Popup) bool {
	w := min(a.X+a.W/2, b.X+b.W/2) - max(a.X-a.W/2, b.X-b.W/2)
	h := min(a.Y+a.H/2, b.Y+b.H/2) - max(a.Y-a.H/2, b.Y-b.H/2)
	return w > 0 && h > 0 && 2*w*h >= min(a.W*a.H, b.W*b.H)
}

func inBox(x, y, cx, cy, w, h, margin int) bool {
	return 2*absInt(x-cx) <= w+2*margin && 2*absInt(y-cy) <= h+2*margin
}

func absInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

func optionAt(opts []desktop.Control, x, y int) int {
	for i, o := range opts {
		if inBox(x, y, o.X, o.Y, o.W, o.H, 0) {
			return i
		}
	}
	return -1
}

// menuOpen describes the popup after the block ended, when the host has numbered its options.
func (g *menuGuard) menuOpen(c *Canvas) *MenuOpen {
	if g.open == nil {
		return nil
	}
	out := &MenuOpen{Kind: g.open.Kind, OpenedBy: g.lastOp, Stopped: g.stopped}
	listed := c.listControls("")
	for i, o := range g.open.Controls {
		if i >= maxMenuOpenOptions {
			out.Options = append(out.Options, fmt.Sprintf("and %d more", len(g.open.Controls)-i))
			break
		}
		ref := ""
		for _, l := range listed {
			if sameSpot(l, o) {
				ref = l.Ref + " "
				break
			}
		}
		out.Options = append(out.Options, fmt.Sprintf("%q %s(%d,%d)", truncateRunes(recorder.ScrubSecrets(o.Label), 60), ref, o.X, o.Y))
	}
	return out
}

var headProgressComment = regexp.MustCompile(`//\s*(\[[xX]\]|@(?i:plan):\s*(?i:done))[^\n]*`)

// dropHeadProgress removes the ticks of a stopped block, because they may belong to steps that never ran.
func dropHeadProgress(code string) string {
	return headProgressComment.ReplaceAllString(code, "")
}
