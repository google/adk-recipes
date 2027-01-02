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
	"testing"
	"time"

	"github.com/google/adk-recipes/core/go/computer-use/internal/desktop"
	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/core/go/computer-use/internal/safety"
)

// refList parses lines like `button "Save" 100,200` into a control list numbered from 1.
func refList(t *testing.T, lines string) ([]desktop.Control, []SeenControl) {
	t.Helper()
	var live []desktop.Control
	var seen []SeenControl
	for _, line := range strings.Split(strings.TrimSpace(lines), "\n") {
		role, rest, _ := strings.Cut(strings.TrimSpace(line), " ")
		var label string
		var x, y int
		if _, err := fmt.Sscanf(rest, "%q %d,%d", &label, &x, &y); err != nil {
			t.Fatalf("%q: %v", line, err)
		}
		n := len(live) + 1
		live = append(live, desktop.Control{ID: n, Role: role, Label: label, X: x, Y: y, W: 40, H: 20})
		seen = append(seen, SeenControl{Ref: n, Role: role, Label: label, X: x, Y: y})
	}
	return live, seen
}

// A "#N" means the control its author saw, or the click is refused.
func TestNumberedRefKeepsItsMeaning(t *testing.T) {
	const tabs, dialog = "tab \"IDE tab\" 106,50\ntab \"Board tab\" 223,50\n", "button \"Cancel\" 597,690\nbutton \"I Agree\" 659,690\n"
	rows := func(names ...string) string {
		var b strings.Builder
		for i, n := range names {
			fmt.Fprintf(&b, "button %q 700,%d\n", n, 200+40*i)
		}
		return b.String()
	}
	for name, tc := range map[string]struct {
		seen, now string // empty seen: nobody recorded what the author saw
		code      string
		want      string // clicked points
		err       string
		shift     string
	}{
		"dialog_controls_now_come_last":  {seen: dialog + tabs, now: tabs + dialog, code: `await click("#2");`, want: "659,690", shift: "[{2 I Agree 4}]"},
		"dialog_controls_now_come_first": {seen: tabs + dialog, now: dialog + tabs, code: `await click("#4");`, want: "659,690", shift: "[{4 I Agree 2}]"},
		"dialog_opened_over_the_page":    {seen: tabs, now: dialog + tabs, code: `await click("#2");`, want: "223,50", shift: "[{2 Board tab 4}]"},
		"control_is_gone":                {seen: dialog + tabs, now: tabs, code: `await click("#2");`, err: `control "#2" not found in live AX snapshot: it was "I Agree"`, shift: "[{2 I Agree 0}]"},
		"unchanged":                      {seen: tabs, now: tabs, code: `await click("#2");`, want: "223,50", shift: "[]"},
		"unrecorded_number_is_live":      {now: tabs, code: `await click("#2");`, want: "223,50", shift: "[]"},
		"number_beyond_the_seen_list":    {seen: tabs, now: tabs + dialog, code: `await click("#4");`, want: "659,690", shift: "[]"},
		"moved_but_unique":               {seen: tabs + rows("Save"), now: tabs + `button "Save" 700,480`, code: `await click("#3");`, want: "700,480", shift: "[]"},
		"replaced_in_place":              {seen: rows("Next"), now: rows("Deploy now"), code: `await click("#1");`, err: `it was "Next"`, shift: "[{1 Next 0}]"},
		"typing_changes_the_label": {
			seen: `textfield "Name (empty)" 300,100` + "\n" + tabs, now: tabs + `textfield "Name" 300,160`, code: `await click("#1");`, want: "300,160", shift: "[{1 Name (empty) 3}]",
		},
		"gauges_beside_the_buttons": {
			seen: rows("Throttle (-35%) [worker v4.10.5 61%]", "Throttle (-35%) [gateway 40%]"), now: rows("Throttle (-35%) [worker v4.10.5 74.5%]", "Throttle (-35%) [gateway 100%]"),
			code: `await click("#1"); await click("#2");`, want: "700,200 700,240", shift: "[]",
		},
		"rows_with_gauges_swapped": {
			seen: rows("Throttle [worker 61%]", "Throttle [gateway 40%]"), now: rows("Throttle [gateway 62%]", "Throttle [worker 39%]"), code: `await click("#1");`, err: `it was "Throttle [worker 61%]"`, shift: "[{1 Throttle [worker 61%] 0}]",
		},
		"gauges_of_two_alike": {
			seen: rows("Stop [disk 61%]", "Stop [disk 40%]"), now: rows("Stop [disk 62%]", "Stop [disk 41%]"), code: `await click("#1");`, err: `it was "Stop [disk 61%]"`, shift: "[{1 Stop [disk 61%] 0}]",
		},
		"gauge_with_no_name": {seen: rows("Stop [61%]"), now: rows("Stop [62%]"), code: `await click("#1");`, err: `it was "Stop [61%]"`, shift: "[{1 Stop [61%] 0}]"},
		"another_gauge_name": {seen: rows("Stop [disk 61%]"), now: rows("Stop [cpu 61%]"), code: `await click("#1");`, err: `it was "Stop [disk 61%]"`, shift: "[{1 Stop [disk 61%] 0}]"},
		"time_beside_the_button": {
			seen: rows("Book [Anna 10:30]"), now: rows("Book [Anna 15:45]"), code: `await click("#1");`, err: `it was "Book [Anna 10:30]"`, shift: "[{1 Book [Anna 10:30] 0}]",
		},
		"slot_gone_one_other_left": {seen: rows("Book 10:30"), now: `button "Book 15:45" 700,500`, code: `await click("#1");`, err: `it was "Book 10:30"`, shift: "[{1 Book 10:30 0}]"},
		"slots_moved_up_by_one": {
			seen: rows("Book 10:30", "Book 11:30"), now: rows("Book 11:30", "Book 12:00"), code: `await click("#1");`, err: `it was "Book 10:30"`, shift: "[{1 Book 10:30 0}]",
		},
		"slots_of_the_next_day":             {seen: rows("Book 10:30", "Book 11:30"), now: rows("Book 9:00", "Book 9:30"), code: `await click("#1");`, err: `it was "Book 10:30"`, shift: "[{1 Book 10:30 0}]"},
		"tip_buttons":                       {seen: rows("Tip 10%"), now: rows("Tip 25%"), code: `await click("#1");`, err: `it was "Tip 10%"`, shift: "[{1 Tip 10% 0}]"},
		"order_number_in_brackets":          {seen: rows("Cancel order (1042)"), now: `button "Cancel order (1043)" 700,500`, code: `await click("#1");`, err: `it was "Cancel order (1042)"`, shift: "[{1 Cancel order (1042) 0}]"},
		"another_number_is_another_control": {seen: rows("Pay invoice 41"), now: rows("Pay invoice 42"), code: `await click("#1");`, err: `it was "Pay invoice 41"`, shift: "[{1 Pay invoice 41 0}]"},
		"only_a_value":                      {seen: rows("15%"), now: rows("20%"), code: `await click("#1");`, err: `it was "15%"`, shift: "[{1 15% 0}]"},
		"label_grew_in_place":               {seen: rows("Acme Vendor, Ready to si"), now: rows("Acme Vendor, Ready to sign for $40,000?"), code: `await click("#1");`, want: "700,200", shift: "[]"},
		"twin_rows_unchanged":               {seen: rows("Edit", "Edit", "Edit"), now: rows("Edit", "Edit", "Edit"), code: `await click("#2");`, want: "700,240", shift: "[]"},
		"twin_rows_after_one_left":          {seen: rows("Edit", "Edit", "Edit"), now: rows("Edit", "Edit"), code: `await click("#2");`, err: `it was "Edit"`, shift: "[{2 Edit 0}]"},
		"renamed_twin":                      {seen: rows("Follow", "Follow"), now: rows("Following", "Follow"), code: `await click("#1");`, err: `it was "Follow"`, shift: "[{1 Follow 0}]"},
		"twin_appeared_elsewhere":           {seen: rows("Cancel"), now: dialog + rows("Cancel"), code: `await click("#1");`, want: "700,200", shift: "[{1 Cancel 3}]"},

		// Numbers that the script reads itself belong to the list it read.
		"ref_from_find":        {seen: tabs, now: dialog + tabs, code: `const b = await find("I Agree"); await click(b.ref);`, want: "659,690", shift: "[]"},
		"object_from_find":     {seen: tabs, now: dialog + tabs, code: `await click("#2"); const b = await find("I Agree"); await click(b);`, want: "223,50 659,690", shift: "[{2 Board tab 4}]"},
		"ref_from_controls":    {seen: tabs, now: dialog + tabs, code: `const cs = await controls(); await click(cs[0].ref);`, want: "597,690", shift: "[]"},
		"literal_after_a_look": {seen: tabs, now: dialog + tabs, code: `await controls(); await click("#2");`, want: "223,50", shift: "[{2 Board tab 4}]"},
		"number_of_the_prompt_and_of_a_look": {
			seen: tabs, now: dialog + tabs, code: `const b = await find("I Agree"); await click(b.ref); await click("#2");`, want: "659,690 223,50", shift: "[{2 Board tab 4}]",
		},
		"built_number": {seen: tabs, now: dialog + tabs, code: `for (let i = 1; i <= 2; i++) await click("#" + i);`, want: "106,50 223,50", shift: "[{1 IDE tab 3} {2 Board tab 4}]"},
	} {
		t.Run(name, func(t *testing.T) {
			bridge := &fakeBridge{}
			c, st, _ := newTestCanvas(t, safety.EngineConfig{ChecksDisabled: true}, bridge)
			live, _ := refList(t, tc.now)
			st.ApplyControlsSnapshot("App", live, nil, "", "")
			var seen []SeenControl
			if tc.seen != "" {
				_, seen = refList(t, tc.seen)
			}
			res, _ := c.RunOneShot(context.Background(), BlockSpec{Code: tc.code, Seen: seen})
			var got []string
			for _, cmd := range bridge.Commands() {
				got = append(got, fmt.Sprintf("%v,%v", cmd.Args["x"], cmd.Args["y"]))
			}
			if res.OK != (tc.err == "") || !strings.Contains(res.Error, tc.err) || (tc.err == "" && strings.Join(got, " ") != tc.want) {
				t.Fatalf("ok=%v error=%q clicks=%v, want error %q clicks %q", res.OK, res.Error, got, tc.err, tc.want)
			}
			if tc.shift == "[]" && len(res.RefShifts) == 0 {
				return
			}
			if fmt.Sprint(res.RefShifts) != tc.shift {
				t.Fatalf("shifts = %v, want %v", res.RefShifts, tc.shift)
			}
		})
	}
}

// A stage keeps the numbers of the prompt it was written for, even when a later step or Decision runs it.
func TestStageKeepsTheNumbersOfItsAuthor(t *testing.T) {
	bridge := &fakeBridge{}
	c, st, _ := newTestCanvas(t, safety.EngineConfig{ChecksDisabled: true}, bridge)
	live, seen := refList(t, "tab \"IDE tab\" 106,50\nbutton \"Save\" 300,400")
	st.ApplyControlsSnapshot("App", live, nil, "", "")
	if res, err := c.RunOneShot(context.Background(), BlockSpec{Code: "// @stage:save [risk=low] when: ready\n// await click(\"#2\");\nlog(1);", Seen: seen}); err != nil || !res.OK {
		t.Fatalf("err=%v res=%+v", err, res)
	}
	live, _ = refList(t, "button \"Cancel\" 500,500\nbutton \"Delete\" 600,500\ntab \"IDE tab\" 106,50\nbutton \"Save\" 300,400")
	st.ApplyControlsSnapshot("App", live, nil, "", "")
	id, err := c.UncommentStage(StageRef{Name: "save"}, UncommentOpts{Producer: ProducerPlanner})
	if err != nil {
		t.Fatal(err)
	}
	res, err := c.WaitBlock(context.Background(), id)
	if cmds := bridge.Commands(); err != nil || !res.OK || len(cmds) != 1 || cmds[0].Args["x"] != 300 {
		t.Fatalf("err=%v res=%+v commands=%v, want one click on Save", err, res, cmds)
	}
}

func TestReservedForPlanner(t *testing.T) {
	for name, tc := range map[string]struct {
		stage string
		want  bool
	}{
		"by_label":         {"// @stage:s [risk=commit] when: checked\n// await click(\"Send invoice\");", true},
		"part_of_label":    {"// @stage:s [risk=commit] when: checked\n// const b = await find('send');\n// await click(b.ref);", true},
		"by_number":        {"// @stage:s [risk=commit] when: checked\n// await click(\"#2\");", true},
		"by_place":         {"// @stage:s [risk=commit] when: checked\n// await click(305, 395);", true},
		"by_named_place":   {"// @stage:s [risk=commit] when: checked\n// await click({ x: 305, y: 395 });", true},
		"no_risk_given":    {"// @stage:s when: checked\n// await click(\"Send invoice\");", true},
		"low_risk":         {"// @stage:s [risk=low] when: checked\n// await click(\"Send invoice\");", false},
		"another_control":  {"// @stage:s [risk=commit] when: checked\n// await click(\"Delete\"); await say(\"ok\");", false},
		"no_stage_pending": {"log(1);", false},
	} {
		t.Run(name, func(t *testing.T) {
			c, st, _ := newTestCanvas(t, safety.EngineConfig{ChecksDisabled: true}, &fakeBridge{})
			live, seen := refList(t, "button \"Ledger\" 100,100\nbutton \"Send invoice\" 300,400\nbutton \"Delete\" 500,400")
			st.ApplyControlsSnapshot("App", live, nil, "", "")
			if res, err := c.RunOneShot(context.Background(), BlockSpec{Code: tc.stage + "\nlog(1);", Seen: seen}); err != nil || !res.OK {
				t.Fatalf("err=%v res=%+v", err, res)
			}
			if got := c.ReservedForPlanner("Send invoice", 300, 400); got != tc.want {
				t.Fatalf("reserved = %v, want %v", got, tc.want)
			}
		})
	}
}

// Hosts send the list only when it changes. A slow planner answer must not lose its numbers to the age limit.
func TestNumberedRefSurvivesAnOldList(t *testing.T) {
	for name, tc := range map[string]struct {
		seen bool
		want int
	}{"shown to the author": {true, 1}, "looked up when used": {false, 0}} {
		t.Run(name, func(t *testing.T) {
			bridge := &fakeBridge{}
			c, _, _ := newTestCanvas(t, safety.EngineConfig{ChecksDisabled: true}, bridge)
			now := time.Now()
			c.cfg.Desktop = desktop.NewState(desktop.WithClock(func() time.Time { return now }))
			live, seen := refList(t, `button "Save" 300,400`)
			c.cfg.Desktop.ApplyControlsSnapshot("App", live, nil, "", "")
			now = now.Add(time.Minute)
			spec := BlockSpec{Code: `await click("#1");`}
			if tc.seen {
				spec.Seen = seen
			}
			_, _ = c.RunOneShot(context.Background(), spec)
			if got := len(bridge.Commands()); got != tc.want {
				t.Fatalf("%d clicks, want %d", got, tc.want)
			}
			c.cfg.Desktop.ClearControls()
			if res, _ := c.RunOneShot(context.Background(), spec); res.OK {
				t.Fatal("a cleared list must not be used")
			}
		})
	}
}

// The host sends the new list a moment after the action that opened a menu. One look waits for it, not every one.
func TestFindWaitsForTheListAfterAnAction(t *testing.T) {
	bridge := &fakeBridge{}
	c, st, _ := newTestCanvas(t, safety.EngineConfig{ChecksDisabled: true}, bridge)
	before, _ := refList(t, "button \"Priority\" 800,200")
	after, _ := refList(t, "button \"Priority\" 800,200\nmenuitem \"Urgent\" 800,300")
	st.ApplyControlsSnapshot("App", before, nil, "", "")
	bridge.onSend = func(protocol.ActionCommand) {
		time.AfterFunc(80*time.Millisecond, func() { st.ApplyControlsSnapshot("App", after, nil, "", "") })
	}
	res, err := c.RunOneShot(context.Background(), BlockSpec{Code: `const early = await find("Urgent"); await click(800, 200); const u = await find("Urgent"); const t = Date.now(); return [early, u && u.y, await find("Gone"), Date.now() - t < 100];`})
	if err != nil || fmt.Sprint(res.Result) != "[<nil> 300 <nil> true]" || fmt.Sprint(res.Outline.Missed) != "[Gone]" {
		t.Fatalf("err=%v result=%v missed=%q", err, res.Result, res.Outline.Missed)
	}
}

// Two lookups of one script can return the same number for two controls. Each result stays on its own.
func TestEachLookupKeepsItsControl(t *testing.T) {
	const board, save, del = "button \"Board\" 700,100\n", "button \"Save draft\" 700,200\n", "button \"Delete\" 700,150\n"
	for name, tc := range map[string]struct {
		now, code string
		want      string // y of the clicks
		err       string
	}{
		"find_twice":        {board + del + save, `const b = await find("Delete"); await click(a); await click(b);`, "200 150", ""},
		"controls_after":    {board + del + save, `const cs = await controls(); await click(a); await click(cs[1]); await click(cs[2]);`, "200 150 200", ""},
		"same_one_moved":    {board + `button "Save draft" 700,400`, `const b = await find("Save draft"); await click(a); await click(b);`, "400 400", ""},
		"first_one_is_gone": {board + del, `const b = await find("Delete"); await click(a);`, "", `it was "Save draft"`},
		"built_from_the_id": {board + del + save, `const b = await find("Delete"); await click("#" + b.id);`, "", `"#-2" not found`},
		"kept_by_id":        {"button \"A\" 700,110\nbutton \"B\" 700,150\n", `const m = new Map(); for (const c of await controls()) m.set(c.id, c); for (const c of m.values()) await click(c);`, "110 150", ""},
		"a_twin_came":       {save + "button \"Save draft\" 700,300", `await controls(); await click(a);`, "200", ""},
	} {
		t.Run(name, func(t *testing.T) {
			bridge := &fakeBridge{}
			c, st, _ := newTestCanvas(t, safety.EngineConfig{ChecksDisabled: true}, bridge)
			before, _ := refList(t, board+save)
			now, _ := refList(t, tc.now)
			st.ApplyControlsSnapshot("Ledger", before, nil, "", "")
			var clicks []string
			bridge.onSend = func(cmd protocol.ActionCommand) {
				if cmd.Kind == protocol.ActionClick {
					clicks = append(clicks, fmt.Sprint(cmd.Args["y"]))
				} else {
					st.ApplyControlsSnapshot("Ledger", now, nil, "", "")
				}
			}
			res, _ := c.RunOneShot(t.Context(), BlockSpec{Code: `const [, a] = await controls(); await press("Tab"); ` + tc.code})
			if got := strings.Join(clicks, " "); got != tc.want || res.OK != (tc.err == "") || !strings.Contains(res.Error, tc.err) {
				t.Fatalf("clicked %q ok=%v err=%q, want %q %q", got, res.OK, res.Error, tc.want, tc.err)
			}
		})
	}
}

// Numbers are given anew for each list. A script means the control that had the number when it was told of it.
func TestNumberInAScriptStaysOnItsControl(t *testing.T) {
	row := func(id int, label string, y int) desktop.Control {
		return desktop.Control{ID: id, Label: label, Role: "button", X: 700, Y: y, W: 90, H: 28}
	}
	before := []desktop.Control{row(1, "Board", 100), row(2, "Mark Duplicate [INV-108]", 200), row(3, "Mark Duplicate [DUP-632]", 260), row(4, "Edit", 380), row(5, "Edit", 440)}
	for name, tc := range map[string]struct {
		click string
		now   []desktop.Control
		want  int // y of the click, 0 for none
	}{
		"nothing_changed":          {`"#1"`, before, 100},
		"scrolled_away":            {`"#1"`, []desktop.Control{row(1, "Mark Duplicate [INV-108]", 50), row(2, "Mark Duplicate [DUP-632]", 110)}, 0},
		"looked_again":             {`((await controls()), "#1")`, []desktop.Control{row(1, "Mark Duplicate [INV-108]", 50), row(2, "Mark Duplicate [DUP-632]", 110)}, 0},
		"renumbered":               {`"#3"`, []desktop.Control{row(1, "Banner", 60), row(2, "Board", 100), row(3, "Mark Duplicate [INV-108]", 200), row(4, "Mark Duplicate [DUP-632]", 260)}, 260},
		"looked_up_by_name":        {`b.ref`, []desktop.Control{row(2, "Mark Duplicate [DUP-632]", 200), row(3, "Mark Duplicate [INV-109]", 320)}, 200},
		"renamed_in_place":         {`"#1"`, []desktop.Control{row(1, "Board (2 new)", 100)}, 100},
		"one_of_two_remains":       {`"#4"`, []desktop.Control{row(4, "Save", 500), row(5, "Edit", 400)}, 0}, // it can be either of the two, and "Edit" on the wrong row is worse than another look
		"wider_by_its_name":        {`"#1"`, []desktop.Control{{ID: 1, Label: "Board (10)", Role: "button", X: 706, Y: 100, W: 102, H: 28}}, 100},
		"found_with_an_old_number": {`(log("#1"), (await find("Archive")).ref)`, []desktop.Control{row(1, "Archive", 300), row(2, "Board", 100)}, 300},
		"twins_moved":              {`"#4"`, []desktop.Control{row(4, "Edit", 400), row(5, "Edit", 460)}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			bridge := &fakeBridge{}
			c, st, _ := newTestCanvas(t, safety.EngineConfig{ChecksDisabled: true}, bridge)
			st.ApplyControlsSnapshot("Ledger", before, nil, "", "")
			y := 0
			bridge.onSend = func(cmd protocol.ActionCommand) {
				switch cmd.Kind {
				case protocol.ActionPressKey:
					st.ApplyControlsSnapshot("Ledger", tc.now, nil, "", "")
				case protocol.ActionClick:
					y, _ = cmd.Args["y"].(int)
				}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			code := `await press("Tab"); await click(` + tc.click + `);`
			if tc.click == "b.ref" {
				code = `const b = (await controls()).find(c => c.label.includes("DUP-632")); ` + code
			}
			res, _ := c.RunOneShot(ctx, BlockSpec{Producer: ProducerPlanner, Code: code})
			if y != tc.want || res.OK != (tc.want > 0) {
				t.Fatalf("clicked y=%d ok=%v err=%q, want y=%d", y, res.OK, res.Error, tc.want)
			}
		})
	}
}
