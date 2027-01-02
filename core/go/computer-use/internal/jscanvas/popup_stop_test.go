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
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/adk-recipes/core/go/computer-use/internal/desktop"
	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/core/go/computer-use/internal/safety"
)

func option(label string, x, y, w, h int) desktop.Control {
	return desktop.Control{Label: label, Role: "menuitem", X: x, Y: y, W: w, H: h}
}

func popup(kind string, opts ...desktop.Control) desktop.Popup { return desktop.PopupOf(kind, opts) }

// The menu of the recorded failure: the planner guessed (845,310) for High and hit Low.
var priorityMenu = popup("menu",
	option("Priority Low", 852, 303, 113, 41), option("Priority Medium", 852, 347, 113, 41),
	option("Priority High", 852, 392, 113, 41), option("Priority Urgent", 852, 437, 113, 41))

// menuScreen is a page whose popups change when the block acts, seen through the browser probe.
type menuScreen struct {
	mu     sync.Mutex
	open   []desktop.Popup
	onAct  func(s *menuScreen, cmd protocol.ActionCommand)
	probes int
	down   bool // the probe has no answer
}

func (s *menuScreen) probe(context.Context) ([]desktop.Popup, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.probes++
	return append([]desktop.Popup(nil), s.open...), !s.down
}

// opensAt opens p when a click lands on (x, y), and closes everything on any other click.
func opensAt(x, y int, p ...desktop.Popup) func(*menuScreen, protocol.ActionCommand) {
	return func(s *menuScreen, cmd protocol.ActionCommand) {
		if cmd.Kind != protocol.ActionClick {
			return
		}
		s.open = nil
		if cmd.Args["x"] == x && cmd.Args["y"] == y {
			s.open = p
		}
	}
}

func newMenuCanvas(t *testing.T, s *menuScreen) (*Canvas, *fakeBridge, *desktop.State) {
	t.Helper()
	bridge := &fakeBridge{}
	c, st, _ := newTestCanvas(t, safety.EngineConfig{ChecksDisabled: true}, bridge)
	if s != nil {
		c.cfg.OpenPopups = s.probe
		bridge.onSend = func(cmd protocol.ActionCommand) {
			s.mu.Lock()
			defer s.mu.Unlock()
			if s.onAct != nil {
				s.onAct(s, cmd)
			}
		}
	}
	return c, bridge, st
}

func runMenuBlock(t *testing.T, c *Canvas, goal, code string) BlockResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	res, err := c.RunOneShot(ctx, BlockSpec{Producer: ProducerPlanner, Goal: goal, Code: code, Seen: []SeenControl{}})
	if err != nil {
		t.Fatalf("RunOneShot: %v", err)
	}
	return res
}

func clicksOf(b *fakeBridge) string {
	var out []string
	for _, cmd := range b.Commands() {
		if isClickOp(string(cmd.Kind)) {
			out = append(out, fmt.Sprintf("%v,%v", cmd.Args["x"], cmd.Args["y"]))
		}
	}
	return strings.Join(out, " ")
}

const (
	highTaskGoal  = "Add a new High priority task called Fix audio latency."
	guessLowBlock = `
// PLAN: Add the task
// [ ] Type the title
// [ ] Set priority to High
await click(260, 247);
await type("Fix audio latency");
// [x] #a0
await click(845, 247);
await wait(5);
// Select High priority
await click(845, 310);
// [x] #a1
await click(943, 247);
await say("Added.");
// @plan: done
done("Added.");`
)

func TestPopupStopStopsTheRecordedWrongPriority(t *testing.T) {
	s := &menuScreen{onAct: opensAt(845, 247, priorityMenu)}
	c, bridge, st := newMenuCanvas(t, s)
	st.ApplyControlsSnapshot("Chrome", []desktop.Control{{ID: 9, Label: "Priority High", Role: "menuitem", X: 852, Y: 392, W: 113, H: 41}}, nil, "", "")
	res := runMenuBlock(t, c, highTaskGoal, guessLowBlock)

	if got := clicksOf(bridge); got != "260,247 845,247" {
		t.Fatalf("clicks = %s, want the block to stop with the menu open", got)
	}
	if !res.OK || res.Status != StatusDone || res.Done || len(res.Spoken) != 0 || res.Error != "" {
		t.Fatalf("res = %+v, want a clean stop that claims nothing", res)
	}
	m := res.MenuOpen
	if m == nil || m.Kind != "menu" || m.Stopped != "click x=845,y=310" || len(m.Options) != 4 ||
		m.Options[2] != `"Priority High" #9 (852,392)` {
		t.Fatalf("MenuOpen = %+v, want all four options and the ref of High", m)
	}
	if got := c.OpenChecklistItems(8, 400); len(got) != 2 {
		t.Fatalf("open items = %q, want no tick from a block that did not finish", got)
	}
}

// Blocks whose author named no control list run as they always did.
func TestPopupStopNeedsAnAuthorsList(t *testing.T) {
	s := &menuScreen{onAct: opensAt(845, 247, priorityMenu)}
	c, bridge, _ := newMenuCanvas(t, s)
	res, err := c.RunOneShot(context.Background(), BlockSpec{Producer: ProducerPlanner, Goal: highTaskGoal, Code: guessLowBlock})
	if got := clicksOf(bridge); err != nil || got != "260,247 845,247 845,310 943,247" || !res.OK || !res.Done || res.MenuOpen != nil || s.probes != 0 {
		t.Fatalf("clicks=%s probes=%d err=%v res=%+v, want the usual run", got, s.probes, err, res)
	}
}

func TestPopupStopDecisions(t *testing.T) {
	sub := popup("menu", option("Copy", 600, 300, 100, 40), option("Move", 600, 340, 100, 40))
	file := popup("menu", option("Open", 400, 300, 100, 40), option("Share", 400, 340, 100, 40))
	list := popup("listbox", option("Paris, France", 300, 340, 200, 40), option("Paris, Texas", 300, 380, 200, 40))
	dialog := popup("dialog", option("Cancel", 450, 600, 80, 40), option("Delete", 560, 600, 80, 40))
	openPriority := opensAt(845, 247, priorityMenu)
	type tc struct {
		screen  *menuScreen
		goal    string
		before  string // an earlier block of the same request
		code    string
		stopped bool
		clicks  string
	}
	for name, c := range map[string]tc{
		"a_guess_that_would_be_right_stops_too": {
			screen: &menuScreen{onAct: openPriority}, goal: highTaskGoal,
			code: `await click(845, 247); await click(850, 390);`, stopped: true, clicks: "845,247",
		},

		"find_missed_so_the_script_guesses": {
			screen: &menuScreen{onAct: openPriority}, goal: highTaskGoal,
			code: `await click(845, 247); const o = await find("High") || { x: 845, y: 290 }; await click(o);`, stopped: true, clicks: "845,247",
		},

		"click_far_away_closes_the_menu": {
			screen: &menuScreen{onAct: openPriority}, goal: "Add a task",
			code: `await click(845, 247); await click(200, 700);`, clicks: "845,247 200,700",
		},
		"menu_opened_by_hover": {
			screen: &menuScreen{onAct: func(s *menuScreen, cmd protocol.ActionCommand) {
				if cmd.Kind == protocol.ActionHover {
					s.open = []desktop.Popup{priorityMenu}
				}
			}}, goal: "Add a task",
			code: `await hover(845, 247); await click(845, 310);`, stopped: true,
		},
		"menu_already_open_when_written": {
			screen: &menuScreen{open: []desktop.Popup{priorityMenu}}, goal: "Add a task",
			code: `await click(852, 392); await click(852, 437);`, clicks: "852,392 852,437",
		},
		"submenu_of_an_open_menu": {
			screen: &menuScreen{open: []desktop.Popup{file}, onAct: opensAt(400, 340, file, sub)}, goal: "Tidy up",
			code: `await click(400, 340); await click(600, 340);`, stopped: true, clicks: "400,340",
		},
		"menu_seen_in_an_earlier_step": {
			screen: &menuScreen{onAct: openPriority}, goal: "Add two tasks",
			before: `await click(845, 247);`,
			code:   `await click(852, 392); await click(845, 247); await click(852, 437);`, clicks: "845,247 852,392 845,247 852,437",
		},
		"seen_menu_on_another_row": {
			screen: &menuScreen{onAct: func(s *menuScreen, cmd protocol.ActionCommand) {
				s.open = nil
				if x, _ := intArgOK(cmd.Args, "x"); cmd.Kind == protocol.ActionClick && x == 700 {
					y, _ := intArgOK(cmd.Args, "y")
					s.open = []desktop.Popup{popup("menu", option("Valid", 700, y+40, 100, 40), option("Disputed", 700, y+80, 100, 40))}
				}
			}}, goal: "Update the rows",
			before: `await click(700, 200);`,
			code:   `await click(500, 280); await click(700, 400); await click(705, 480);`, clicks: "700,200 500,280 700,400 705,480",
		},
		"dialog": {
			screen: &menuScreen{onAct: opensAt(845, 247, dialog)}, goal: "Clean up",
			code: `await click(845, 247); await click(560, 600);`, stopped: true, clicks: "845,247",
		},
		"dialog_with_one_button": {
			screen: &menuScreen{onAct: opensAt(845, 247, popup("dialog", option("OK", 500, 600, 80, 40)))}, goal: "Clean up",
			code: `await click(845, 247); await click(500, 600);`, stopped: true, clicks: "845,247",
		},
		"suggestions_while_typing_guessed_pick": {
			screen: &menuScreen{onAct: func(s *menuScreen, cmd protocol.ActionCommand) {
				if cmd.Kind == protocol.ActionTypeText {
					s.open = []desktop.Popup{list}
				}
			}}, goal: "Book a flight to Paris",
			code: `await click(300, 300); await type("Paris"); await click(300, 340);`, stopped: true, clicks: "300,300",
		},
		"suggestions_while_typing_other_button": {
			screen: &menuScreen{onAct: func(s *menuScreen, cmd protocol.ActionCommand) {
				if cmd.Kind == protocol.ActionTypeText {
					s.open = []desktop.Popup{list}
				}
			}}, goal: "Book a flight to Paris",
			code: `await click(300, 300); await type("Paris"); await click(700, 300);`, clicks: "300,300 700,300",
		},

		"cell_editor_under_the_pointer": {
			screen: &menuScreen{onAct: opensAt(200, 200, popup("popup", desktop.Control{Label: "text field", Role: "textbox", X: 200, Y: 200, W: 200, H: 40}))},
			goal:   "Change the cell",
			code:   `await click(200, 200); await tripleClick(200, 200); await type("new");`, clicks: "200,200 200,200",
		},
		"field_and_buttons_in_a_dialog": {
			screen: &menuScreen{onAct: func(s *menuScreen, _ protocol.ActionCommand) { // it stays open
				s.open = []desktop.Popup{popup("dialog",
					desktop.Control{Label: "Name", Role: "textbox", X: 500, Y: 400, W: 200, H: 40}, option("Delete", 560, 600, 80, 40))}
			}},
			goal: "Clean up",
			code: `await click(845, 247); await click(500, 400); await click(560, 600);`, stopped: true, clicks: "845,247 500,400",
		},

		"probe_has_no_answer": {
			screen: &menuScreen{down: true, onAct: openPriority}, goal: "Add a task",
			code: `await click(845, 247); await click(845, 310);`, clicks: "845,247 845,310",
		},
	} {
		t.Run(name, func(t *testing.T) {
			canvas, bridge, _ := newMenuCanvas(t, c.screen)
			if c.before != "" {
				runMenuBlock(t, canvas, c.goal, c.before)
			}
			res := runMenuBlock(t, canvas, c.goal, c.code)
			if !res.OK || (res.MenuOpen != nil) != c.stopped || clicksOf(bridge) != c.clicks {
				t.Fatalf("ok=%v err=%q menu=%+v clicks=%q\nwant stopped=%v clicks=%q",
					res.OK, res.Error, res.MenuOpen, clicksOf(bridge), c.stopped, c.clicks)
			}
		})
	}
}

// Without a browser probe the guard reads the controls the host pushed, as on macOS.
func TestPopupStopReadsPushedControls(t *testing.T) {
	button := desktop.Control{ID: 1, Label: "Priority", Role: "button", X: 845, Y: 247, W: 108, H: 46}
	withMenu := []desktop.Control{button}
	for i, o := range priorityMenu.Controls {
		o.ID, o.Layer = i+2, "menu"
		withMenu = append(withMenu, o)
	}
	toast := append([]desktop.Control{button}, desktop.Control{ID: 2, Label: "Undo", Role: "button", X: 845, Y: 330, W: 60, H: 30})
	for name, tc := range map[string]struct {
		start, after []desktop.Control
		code         string
		clicks       string
		stopped      bool
	}{
		"raw_guess":           {[]desktop.Control{button}, withMenu, `await click(845, 247); await click(845, 310);`, "845,247", true},
		"by_label_after_open": {[]desktop.Control{button}, withMenu, `await click(845, 247); await click("Priority High");`, "845,247 852,392", false},
		"by_ref_after_open":   {[]desktop.Control{button}, withMenu, `await click(845, 247); await click("#4");`, "845,247 852,392", false},
		"by_find_object":      {[]desktop.Control{button}, withMenu, `await click(845, 247); await click(await find("High"));`, "845,247 852,392", false},
		"by_find_coordinates": {[]desktop.Control{button}, withMenu, `await click(845, 247); const o = await find("High"); await click(o.x - 9, o.y);`, "845,247 843,392", false},
		"by_controls_center":  {[]desktop.Control{button}, withMenu, `await click(845, 247); const o = (await controls())[3]; await click(o.x, o.y);`, "845,247 852,392", false},
		"controls_then_guess": {[]desktop.Control{button}, withMenu, `await click(845, 247); await controls(); await click(845, 310);`, "845,247", true},
		"control_the_menu_covered": {append([]desktop.Control{button}, desktop.Control{ID: 2, Label: "Archive", Role: "button", X: 845, Y: 320, W: 90, H: 60}), withMenu,
			`const cs = await controls(); await click(845, 247); await click(cs[1].x, cs[1].y);`, "845,247", true},
		"toast":           {[]desktop.Control{button}, toast, `await click(845, 247); await click(845, 310);`, "845,247 845,310", false},
		"no_control_list": {nil, withMenu, `await click(845, 247); await click(845, 310);`, "845,247 845,310", false},
	} {
		t.Run(name, func(t *testing.T) {
			c, bridge, st := newMenuCanvas(t, nil)
			st.ApplyControlsSnapshot("Notes", tc.start, nil, "", "")
			var once sync.Once
			bridge.onSend = func(protocol.ActionCommand) {
				once.Do(func() { st.ApplyControlsSnapshot("Notes", tc.after, nil, "", "") })
			}
			res := runMenuBlock(t, c, "Add a task", tc.code)
			if !res.OK || clicksOf(bridge) != tc.clicks || (res.MenuOpen != nil) != tc.stopped {
				t.Fatalf("ok=%v err=%q clicks=%q menu=%+v, want clicks=%q stopped=%v", res.OK, res.Error, clicksOf(bridge), res.MenuOpen, tc.clicks, tc.stopped)
			}
		})
	}
}

func TestPopupStopStopHoldsAgainstTryCatchAndFailsOtherProducers(t *testing.T) {
	const code = `
await click(845, 247);
try { await click(845, 310); } catch (e) {}
await click(943, 247);
await say("Added.");`
	s := &menuScreen{onAct: opensAt(845, 247, priorityMenu)}
	c, bridge, _ := newMenuCanvas(t, s)
	if res := runMenuBlock(t, c, "Add a task", code); !res.OK || res.MenuOpen == nil || clicksOf(bridge) != "845,247" || len(res.Spoken) != 0 {
		t.Fatalf("clicks=%q res=%+v, want nothing to run after the stop", clicksOf(bridge), res)
	}

	// Decision runs a stored stage and would report success, so there the stop must be a failure.
	s = &menuScreen{onAct: opensAt(845, 247, priorityMenu)}
	c, _, _ = newMenuCanvas(t, s)
	res, _ := c.RunOneShot(context.Background(), BlockSpec{Producer: ProducerDecisions, Goal: "Add a task", Code: code, Seen: []SeenControl{}})
	if res.OK || res.Status != StatusFailed || res.MenuOpen == nil {
		t.Fatalf("res = %+v, want a failed stage", res)
	}
}

// A menu that only Decision saw is still a guess for the planner, and Wipe forgets the ones it saw.
func TestPopupStopRemembersOnlyWhatThePlannerSaw(t *testing.T) {
	const reopen = `await click(200, 700); await click(845, 247); await click(845, 310);`
	for _, tc := range []struct {
		name    string
		first   Producer // opens the menu
		second  Producer // picks from it
		wipe    bool
		stopped bool
	}{
		{"planner opens, planner picks", ProducerPlanner, ProducerPlanner, false, false},
		{"planner opens, Decision picks", ProducerPlanner, ProducerDecisions, false, false},
		{"Decision opens and picks", ProducerDecisions, ProducerDecisions, false, true},
		{"wiped", ProducerPlanner, ProducerPlanner, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _, _ := newMenuCanvas(t, &menuScreen{onAct: opensAt(845, 247, priorityMenu)})
			for _, b := range []BlockSpec{
				{Producer: tc.first, Goal: "Add two tasks", Code: `await click(845, 247);`, Seen: []SeenControl{}},
				{Producer: tc.second, Goal: "Add two tasks", Code: `await click(852, 392);`, Seen: []SeenControl{}},
			} {
				if _, err := c.RunOneShot(context.Background(), b); err != nil {
					t.Fatal(err)
				}
			}
			if tc.wipe {
				c.Wipe("test")
			}
			if res := runMenuBlock(t, c, "Add two tasks", reopen); (res.MenuOpen != nil) != tc.stopped {
				t.Fatalf("menu = %+v, want stopped=%v", res.MenuOpen, tc.stopped)
			}
		})
	}
}
