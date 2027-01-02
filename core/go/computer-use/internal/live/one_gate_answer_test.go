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
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"google.golang.org/genai"

	"github.com/google/adk-recipes/core/go/computer-use/internal/actions"
	"github.com/google/adk-recipes/core/go/computer-use/internal/decisions/clickdriver"
	"github.com/google/adk-recipes/core/go/computer-use/internal/jscanvas"
	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
)

// Decision ends a turn that the planner never called finished. The user hears what was done, and only what was.
func TestOneGateSaysWhatWasDone(t *testing.T) {
	const plan = "// PLAN: Set up the board\n// [ ] Open the panel\n// [ ] Name it \"Q4 launch\"\n// [ ] Invite the team\n"
	seed := func(r *ogRun, code string) {
		if res, err := r.planner.JSCanvas().RunOneShot(r.ctx, jscanvas.BlockSpec{Producer: jscanvas.ProducerPlanner, Code: code, Goal: "Set up the project board"}); err != nil || !res.OK {
			t.Fatalf("seed: %+v %v", res, err)
		}
	}
	for name, tc := range map[string]struct {
		goal    string
		setup   func(r *ogRun)
		scripts []string
		decide  []map[string]any
		onSend  func(r *ogRun, n int)
		want    string
	}{
		"ticked items": {
			scripts: []string{plan + "await click(700, 700);", "await click(400, 400);\n// [x] #a0\n// [x] #a2"},
			want:    "Done: Set up the board.",
		},
		"what was typed stays out": {
			scripts: []string{plan + "await click(700, 700);", "await type(\"Q4 launch\");\n// [x] #a0\n// [x] #a1"},
			want:    "Done: Set up the board.",
		},
		"a plan that is closed before the last fix": {
			scripts: []string{plan + "await click(700, 700);", "await click(400, 400);\n// [x] #a0\n// [x] #a2\n// @plan: done", "await click(500, 500);"},
			want:    "Done: Set up the board.",
		},
		"ticks of a script that failed": {
			scripts: []string{plan + "await click(700, 700);", "await click(400, 400);\n// [x] #a0\nthrow new Error(\"no\");"},
			want:    "Done.",
		},
		"items of the request before": {
			setup:   func(r *ogRun) { seed(r, plan); seed(r, "// [x] #a0\n// [x] #a1") },
			scripts: []string{"await click(700, 700);"},
			want:    "Done.",
		},
		"the plan of the request before": {
			setup: func(r *ogRun) {
				seed(r, "// PLAN: Delete the Acme invoice\n// [ ] Open the invoices\n// [ ] Delete Acme\n// [x] Open the invoices\n")
			},
			scripts: []string{"// @plan: done\nawait click(700, 700);", "await click(400, 400);"},
			want:    "Done.",
		},
		"the plan of the request before, after so many that the item numbers start again": {
			setup: func(r *ogRun) {
				for i := range 34 {
					seed(r, fmt.Sprintf("// PLAN: Job %d\n// [ ] a%d\n// [ ] b%d\n", i, i, i))
				}
				seed(r, "// PLAN: Delete the Acme invoice\n// [ ] Open the invoices\n// [ ] Delete Acme\n// [x] Open the invoices\n")
			},
			scripts: []string{"// @plan: done\nawait click(700, 700);", "await click(400, 400);"},
			want:    "Done.",
		},
		"new words start over": {
			scripts: []string{plan + "await click(700, 700);", "await click(400, 400);\n// [x] #a0", "await click(500, 500);\n// [x] #a2"},
			onSend: func(r *ogRun, n int) {
				if n == 2 {
					r.planner.AppendDirective("and invite the team")
				}
			},
			want: "Done: Invite the team.",
		},
		"only moves": {
			scripts: []string{"await click(700, 700);"},
			decide:  []map[string]any{ogPlan(), ogClick(1), ogClick(2), ogDone()},
			want:    `Done: clicked "Two" and "Three", plus 1 more step.`, // the script's click has no name
		},
		"moves before new words": {
			scripts: []string{"await click(700, 700);"},
			decide:  []map[string]any{ogPlan(), ogClick(1), ogClick(2), ogDone()},
			onSend: func(r *ogRun, n int) {
				if n == 2 {
					r.planner.AppendDirective("and press Three")
				}
			},
			want: `Done: clicked "Three".`,
		},
		"a move that changed nothing": {
			scripts: []string{"await click(700, 700);"},
			decide:  []map[string]any{ogPlan(), ogClick(1), ogDone()},
			onSend:  func(r *ogRun, n int) { r.still.Store(n == 2) },
			want:    "Done.",
		},
		"what the user said may be said back": {
			goal:    "Set up the board and name it Q4 launch",
			scripts: []string{plan + "await click(700, 700);", "await type(\"Q4 launch\");\nawait type(\"on hold\");\n// [x] #a0\n// [x] #a1"},
			want:    "Done: Set up the board.",
		},
		"nothing with a name": {scripts: []string{"await click(700, 700);"}, want: "Done."},
		"the planner's own answer": {
			scripts: []string{plan + "await click(700, 700);\n// [x] #a0\ndone(\"The board is ready.\");"},
			want:    "The board is ready.",
		},
		"done() without an answer": {
			scripts: []string{plan + "await click(700, 700);", "await click(400, 400);\n// [x] #a0\n// [x] #a1\n// [x] #a2\ndone();"},
			want:    "Done: Set up the board.",
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := ogTurn{
				goal:   tc.goal,
				setup:  tc.setup,
				onSend: tc.onSend,
				decide: func(_ *ogRun, n int) map[string]any {
					if tc.decide != nil {
						return tc.decide[n-1]
					}
					if n <= len(tc.scripts) {
						return ogPlan()
					}
					return ogDone()
				},
				plan: func(ctx context.Context, _ *ogRun, n int) (*genai.Part, error) {
					if n > len(tc.scripts) {
						return ogText("I also mailed the team."), nil // the draft that "finished" cancels was never judged
					}
					return ogJS(tc.scripts[n-1]), nil
				},
				deep: func(ctx context.Context, _ *ogRun, _ int) (*genai.Part, error) { return ogBlock(ctx) },
			}.run(t)
			if r.Text != tc.want || r.end["ended_by"] != "decision" || r.said[len(r.said)-1] != tc.want {
				t.Fatalf("text %q, want %q; ended by %v, said %q\nrounds %s %v", r.Text, tc.want, r.end["ended_by"], r.said, r.picks(), r.events)
			}
		})
	}
	t.Run("ended by the deep check", func(t *testing.T) {
		r := ogTurn{
			decide: func(_ *ogRun, n int) map[string]any { return []map[string]any{ogPlan(), ogUnsure()}[n-1] },
			plan: func(ctx context.Context, _ *ogRun, n int) (*genai.Part, error) {
				if n > 1 {
					return ogBlock(ctx)
				}
				return ogJS(plan + "await click(700, 700);\n// [x] Open the panel"), nil
			},
			deep: func(context.Context, *ogRun, int) (*genai.Part, error) { return ogText("no mistake found"), nil },
		}.run(t)
		if r.Text != "Done: Open the panel." {
			t.Fatalf("text %q", r.Text)
		}
	})
	t.Run("nothing judged a drawing", func(t *testing.T) {
		r := ogTurn{
			goal:   "Where is the panel? Just circle it, do not click it.",
			opts:   TurnOptions{PointOnly: true},
			decide: func(*ogRun, int) map[string]any { return ogPlan() },
			plan: func(context.Context, *ogRun, int) (*genai.Part, error) {
				return ogJS("// PLAN: Circle the panel\n// [ ] Circle the panel\n// [x] #a0\nawait draw({kind: \"circle\", x: 100, y: 100});\ndone();"), nil
			},
		}.run(t)
		if r.end["ended_by"] != "point_only" || r.Text != "Done." {
			t.Fatalf("ended by %v, text %q", r.end["ended_by"], r.Text)
		}
	})
}

func intoSomeField(texts ...string) (out []jscanvas.Typed) {
	for _, s := range texts {
		out = append(out, jscanvas.Typed{Text: s})
	}
	return out
}

// "Clicked Dark Mode: Off" says the opposite of what happened.
func TestOneClickSaysWhatItDid(t *testing.T) {
	boxes := func(names ...string) (out []clickdriver.Box) {
		for _, n := range names {
			out = append(out, clickdriver.Box{Label: n})
		}
		return out
	}
	for name, tc := range map[string]struct {
		clicked       string
		before, after []clickdriver.Box
		more          []jscanvas.Deed
		typed         []string
		want          string
	}{
		"a switch":              {clicked: "Dark Mode: Off", before: boxes("Dark Mode: Off", "Export", "Move"), after: boxes("Dark Mode: On", "Export", "Move"), want: `Done: it now says "Dark Mode: On".`},
		"another order":         {clicked: "Skip Ad", before: boxes("Vol", "Skip Ad", "Vol"), after: boxes("Vol", "Vol", "Ad Skipped"), want: `Done: it now says "Ad Skipped".`},
		"another page":          {clicked: "Board tab", before: boxes("Board tab", "Save"), after: boxes("Board tab", "Sprint 12", "Add"), want: `Done: clicked "Board tab".`},
		"another control":       {clicked: "Add", before: boxes("Add", "0 items"), after: boxes("Add", "1 item"), want: `Done: clicked "Add".`},
		"gone":                  {clicked: "Dismiss", before: boxes("Dismiss", "Save"), after: boxes("Save"), want: `Done: clicked "Dismiss".`},
		"one of two alike":      {clicked: "Follow", before: boxes("Follow", "Follow"), after: boxes("Following", "Follow"), want: `Done: it now says "Following".`},
		"no controls":           {clicked: "Dismiss", want: `Done: clicked "Dismiss".`},
		"more than one action":  {clicked: "Dark Mode: Off", before: boxes("Dark Mode: Off"), after: boxes("Dark Mode: On"), more: []jscanvas.Deed{{Kind: protocol.ActionTypeText}}, want: `Done: clicked "Dark Mode: Off" and typed text.`},
		"a name with a secret":  {clicked: "Show key", before: boxes("Show key"), after: boxes("sk-abcdefghijklmnop1234"), want: `Done: it now says "[REDACTED]".`},
		"a name that was typed": {clicked: "Save", before: boxes("Save"), after: boxes("Saved: blue heron at dawn"), typed: []string{"blue heron at dawn"}, want: `Done: it now says "Saved: …".`},
	} {
		t.Run(name, func(t *testing.T) {
			e := &TurnEngine{r: NewPlanner(Config{}), clean: "Do it", turnCtx: t.Context()}
			w := &e.loop.work
			w.look(tc.before)
			w.add(jscanvas.BlockResult{OK: true, Outline: jscanvas.ActionOutline{Deeds: append([]jscanvas.Deed{{Kind: protocol.ActionClick, Label: tc.clicked}}, tc.more...), Typed: intoSomeField(tc.typed...)}})
			w.look(tc.after)
			if got := e.whatWasDone(); got != tc.want {
				t.Fatalf("got  %s\nwant %s", got, tc.want)
			}
		})
	}
}

func TestWorkNamesItsActions(t *testing.T) {
	click := func(l string) jscanvas.Deed { return jscanvas.Deed{Kind: protocol.ActionClick, Label: l} }
	typed := jscanvas.Deed{Kind: protocol.ActionTypeText}
	done := func(typed []string, deeds ...jscanvas.Deed) jscanvas.BlockResult {
		return jscanvas.BlockResult{OK: true, VisualChanged: true, Outline: jscanvas.ActionOutline{Deeds: deeds, Typed: intoSomeField(typed...)}}
	}
	failed := done([]string{"hunter2"}, click("Sign in"))
	failed.OK = false
	many := make([]jscanvas.Deed, 12)
	for i := range many {
		many[i] = click(fmt.Sprintf("Button number %d", i))
	}
	for name, tc := range map[string]struct {
		blocks []jscanvas.BlockResult
		want   string
	}{
		"mixed": {
			[]jscanvas.BlockResult{done([]string{"Fix it"}, click("New task"), typed, typed, click("Add")), done(nil, jscanvas.Deed{Kind: protocol.ActionOpenApp, Label: "Notes"})},
			`Done: clicked "New task", typed text, clicked "Add" and opened "Notes".`,
		},
		"a label that shows what was typed": {[]jscanvas.BlockResult{done([]string{"Fix audio latency"}, typed, click("Mark done: Fix audio latency"))}, `Done: typed text and clicked "Mark done: …".`},
		"a label that is only that":         {[]jscanvas.BlockResult{done([]string{"Fix audio latency"}, click("Fix audio latency"))}, ""},
		"some without a name":               {[]jscanvas.BlockResult{done(nil, click("Invoices tab"), click(""), click("  "), jscanvas.Deed{Kind: protocol.ActionScroll})}, `Done: clicked "Invoices tab", plus 2 more steps.`},
		"typed by a script that failed":     {[]jscanvas.BlockResult{failed, done(nil, click("Account hunter2"))}, `Done: clicked "Account …".`},
		"a secret in a label":               {[]jscanvas.BlockResult{done(nil, click("Copy sk-abcdefghijklmnop1234"))}, `Done: clicked "Copy [REDACTED]".`},
		"quotes and line breaks":            {[]jscanvas.BlockResult{done(nil, click("Open\n \"Plan\""))}, `Done: clicked "Open 'Plan'".`},
		"without a name or a result":        {[]jscanvas.BlockResult{done(nil, click(""), jscanvas.Deed{Kind: protocol.ActionScroll}, jscanvas.Deed{Kind: protocol.ActionPressKey})}, ""},
		"twice":                             {[]jscanvas.BlockResult{done(nil, click("Next"), click("Next"))}, `Done: clicked "Next".`},
		"more than fits":                    {[]jscanvas.BlockResult{done(nil, many...)}, `Done: clicked "Button number 7", "Button number 8", "Button number 9", "Button number 10" and "Button number 11", plus 7 more steps.`},
		"one long name":                     {[]jscanvas.BlockResult{done(nil, click(strings.Repeat("ä", 200)))}, `Done: clicked "` + strings.Repeat("ä", 59) + `…".`},
	} {
		t.Run(name, func(t *testing.T) {
			var w work
			for _, b := range tc.blocks {
				w.add(b)
			}
			deeds, unnamed := w.named("")
			if got := doneSentence(deeds, unnamed, joinDeeds); got != tc.want || utf8.RuneCountInString(got) > doneMaxRunes {
				t.Fatalf("got  %s\nwant %s", got, tc.want)
			}
		})
	}
}

// A preview did nothing, and on a private screen no name may leave the turn.
func TestWhatWasDoneStaysSilent(t *testing.T) {
	for name, tc := range map[string]struct {
		dryRun, private bool
		want            string
	}{"normal": {want: `Done: clicked "Add".`}, "preview": {dryRun: true}, "private": {private: true}} {
		t.Run(name, func(t *testing.T) {
			ctx, sc := t.Context(), NewSessionContext()
			if tc.dryRun {
				ctx = actions.WithDryRun(ctx)
			}
			sc.SetPrivacyPaused(tc.private)
			e := &TurnEngine{r: NewPlanner(Config{SessionContext: sc, Executor: actions.NewExecutor(actions.Config{})}), turnCtx: ctx}
			e.loop.work.deeds = []jscanvas.Deed{{Kind: protocol.ActionClick, Label: "Add"}}
			if got := e.whatWasDone(); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

// A question is not finished before the user has heard an answer, whoever looks at the screen last.
func TestOneGateQuestionNeedsItsAnswer(t *testing.T) {
	asks := func(a map[string]any) map[string]any {
		a["needs_verbal_answer"] = map[string]any{"noul": 0.97}
		return a
	}
	script := "// PLAN: Count the unread mails\nawait click(700, 700);\ndone();"
	for name, tc := range map[string]struct {
		decide []map[string]any
		later  string // what the planner writes once it hears that the answer is missing
		want   string
		by     string
	}{
		"the deep check finds no mistake": {[]map[string]any{ogPlan(), asks(ogDone()), asks(ogDone())}, `done("You have 3 unread mails.");`, "You have 3 unread mails.", "decision"},
		"the check on the answer fails":   {[]map[string]any{asks(ogPlan()), {}, asks(ogDone())}, `done("You have 3 unread mails.");`, "You have 3 unread mails.", "decision"},
		"it never answers":                {[]map[string]any{ogPlan(), asks(ogDone()), asks(ogDone())}, `done();`, "The last check found something open: the question has no answer yet.", "planner_after_check"},
	} {
		t.Run(name, func(t *testing.T) {
			r := ogTurn{
				goal:   "How many unread mails do I have?",
				decide: func(_ *ogRun, n int) map[string]any { return tc.decide[min(n, len(tc.decide))-1] },
				plan: func(_ context.Context, _ *ogRun, n int) (*genai.Part, error) {
					if n == 1 {
						return ogJS(script), nil
					}
					return ogJS(tc.later), nil
				},
				deep: func(context.Context, *ogRun, int) (*genai.Part, error) { return ogText("no mistake found"), nil },
			}.run(t)
			if r.Text != tc.want || r.end["ended_by"] != tc.by {
				t.Fatalf("text %q ended by %v, want %q by %s\nrounds %s said %q", r.Text, r.end["ended_by"], tc.want, tc.by, r.picks(), r.said)
			}
		})
	}
}

// What went into a field for a credential is never said, also when the user said it. Without a known field it depends on the request.
// Names, amounts and dates that the user said stay readable.
func TestNoSecretInTheClosingSentence(t *testing.T) {
	const pass, name, blank, pin = 1, 2, 3, 4
	screen := []clickdriver.Box{
		{ID: "#p", Label: "Password", Role: "input_text", X1: 100, Y1: 90, X2: 200, Y2: 110},
		{ID: "#n", Label: "Full name", Role: "textbox", X1: 100, Y1: 190, X2: 200, Y2: 210},
		{ID: "#x", Label: "x", Role: "input_text", X1: 100, Y1: 290, X2: 200, Y2: 310},
		{ID: "#c", Label: "Digits", Role: "input_text", Secret: true, X1: 100, Y1: 390, X2: 200, Y2: 410}, // autocomplete="one-time-code"
	}
	into := func(field int, texts ...string) (out []jscanvas.Typed) {
		for _, s := range texts {
			ty := jscanvas.Typed{Text: s}
			if field > 0 {
				ty.Field = jscanvas.Field{X: 150, Y: 100 * field, Clicked: true}
			}
			out = append(out, ty)
		}
		return out
	}
	boxes := func(digits ...string) (out []jscanvas.Typed) { // one box for each digit
		for i, s := range digits {
			out = append(out, jscanvas.Typed{Text: s, Field: jscanvas.Field{X: 500 + 20*i, Y: 500, Clicked: true}})
		}
		return out
	}
	secure := func(ty []jscanvas.Typed, which int) []jscanvas.Typed { ty[which].Secure = true; return ty }
	for title, tc := range map[string]struct {
		said, line string
		typed      []jscanvas.Typed
		focus      string // the field that has the focus on the next screen
		want       string
	}{
		"password that the user said":        {said: "Log in, it is tulip-garden", line: "Log in with tulip-garden", typed: into(pass, "tulip-garden"), want: "Log in with …"},
		"in other spelling":                  {said: "Log in, it is tulip garden", line: "Log in with Tulip Garden", typed: into(pass, "tulip-garden"), want: "Log in with …"},
		"a part of it":                       {said: "Log in, it is tulip-garden", line: "Log in with tulip and the rest", typed: into(pass, "tulip-garden"), want: "Log in with … and the rest"},
		"inside another word":                {said: "Log in", line: "Open /login?p=xtulipgardenx", typed: into(pass, "tulipgarden"), want: "Open /login?p=x…x"},
		"typed in two parts":                 {said: "Enter the code 492113", line: "Enter code 492113", typed: into(pin, "492", "113"), want: "Enter code …"},
		"shown in two parts":                 {said: "Enter the code 492113", line: "Enter code 492 113", typed: into(pin, "492113"), want: "Enter code …"},
		"the host noticed one part only":     {said: "Enter the code 492113", line: "Enter code 492113", typed: secure(into(blank, "492", "113"), 1), want: "Enter code …"},
		"one box for each digit":             {said: "Enter the code from the mail", line: "Enter code 492113", typed: boxes("4", "9", "2", "1", "1", "3"), want: "Enter code …"},
		"no field known, request names it":   {said: "Log in, my password is tulip-garden", line: "Log in with tulip-garden", typed: into(0, "tulip-garden"), want: "Log in with …"},
		"field without a name, the same":     {said: "Log in, my password is tulip-garden", line: "Log in with tulip-garden", typed: into(blank, "tulip-garden"), want: "Log in with …"},
		"the focus tells it afterwards":      {said: "Log in with tulip-garden", line: "Log in with tulip-garden", typed: into(0, "tulip-garden"), focus: "#p", want: "Log in with …"},
		"nobody typed it, the line names it": {said: "My password is tulip-garden", line: "Log in with password tulip-garden", want: ""},
		"the same in a line that was cut":    {said: "My password is tulip-garden", line: "Log in with password tulip-garden and…", want: ""},
		"key in the request":                 {said: "Use sk-abcdefghijklmnop1234", line: "Use sk-abcdefghijklmnop1234", typed: into(name, "sk-abcdefghijklmnop1234"), want: "Use …"},
		"no field known, not said":           {said: "Log in with my saved login", line: "Log in with tulip-garden", typed: into(0, "tulip-garden"), want: "Log in with …"},
		"browserAct":                         {said: "Log in, it is tulip-garden", line: "Log in with tulip-garden", typed: []jscanvas.Typed{{Text: "tulip-garden", Field: jscanvas.Field{Selector: "#p"}}}, want: "Log in with …"},

		"name in the same form":        {said: "Log in as Anna Berg, my password is tulip-garden", line: "Log in as Anna Berg", typed: append(into(name, "Anna Berg"), into(pass, "tulip-garden")...), want: "Log in as Anna Berg"},
		"name, no field known":         {said: "Set the owner to Elena Rossi", line: "Set the owner to Elena Rossi", typed: into(0, "Elena Rossi"), want: "Set the owner to Elena Rossi"},
		"amount":                       {said: "Set the budget to $38,500", line: "Set the budget to $38,500", typed: into(0, "38500"), want: "Set the budget to $38,500"},
		"date":                         {said: "Book it for 12 March 2027", line: "Book it for 12 March 2027", typed: into(0, "12 March 2027"), want: "Book it for 12 March 2027"},
		"two values side by side":      {said: "Set LOG_LEVEL to warn", line: "Set LOG_LEVEL=warn", typed: into(0, "LOG_LEVEL", "warn"), want: "Set LOG_LEVEL=warn"},
		"title in two parts":           {said: "Add the task Fix audio latency", line: "Add the task Fix audio latency", typed: into(0, "Fix audio", " latency"), want: "Add the task Fix audio latency"},
		"one letter as a shortcut":     {said: "Write a note", line: "Add a note", typed: into(0, "a"), want: "Add a note"},
		"password changed, not quoted": {said: "Change the reset link", line: "Change the reset link", typed: into(pass, "tulip-garden"), want: "Change the reset link"},
	} {
		t.Run(title, func(t *testing.T) {
			var w work
			w.look(screen)
			w.add(jscanvas.BlockResult{OK: true, Outline: jscanvas.ActionOutline{Typed: tc.typed}})
			next := slices.Clone(screen)
			for i := range next {
				next[i].Focused = next[i].ID == tc.focus
			}
			w.look(next)
			if got := w.line(tc.line, tc.said); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

// The same with a real script, a real plan and the whole turn around them.
func TestOneGateKeepsSecretsOut(t *testing.T) {
	for name, tc := range map[string]struct {
		goal, plan, code, want string
	}{
		"password":           {"Log in, it is tulip-garden", "Log in with tulip-garden", `await click(100, 100); await type("tulip-garden");`, "Done: Log in with …"},
		"password, no field": {"Log in, my password is tulip-garden", "Log in with password tulip-garden", `await click(700, 700); await type("tulip-garden");`, "Done: Log in with password …"},
		"code in two parts":  {"Enter the code 492113", "Enter code 492113", `await click(100, 100); await type("492"); await press("1"); await type("13");`, "Done: Enter code …"},
		"name":               {"Set the owner to Elena", "Set the owner to Elena", `await click(300, 100); await type("Elena");`, "Done: Set the owner to Elena."},
	} {
		t.Run(name, func(t *testing.T) {
			r := ogTurn{
				goal: tc.goal, labels: []string{"Passcode", "Owner"},
				decide: func(_ *ogRun, n int) map[string]any { return []map[string]any{ogPlan(), ogPlan(), ogDone()}[n-1] },
				plan: func(ctx context.Context, _ *ogRun, n int) (*genai.Part, error) {
					return []func() (*genai.Part, error){
						func() (*genai.Part, error) { return ogJS("// PLAN: " + tc.plan + "\n" + tc.code), nil },
						func() (*genai.Part, error) { return ogJS("await click(500, 500);"), nil },
						func() (*genai.Part, error) { return ogBlock(ctx) },
					}[n-1]()
				},
			}.run(t)
			if r.Text != tc.want {
				t.Fatalf("text %q, want %q; %s", r.Text, tc.want, r.picks())
			}
		})
	}
}

func TestHideTyped(t *testing.T) {
	for _, tc := range []struct{ s, typed, want string }{
		{`Type "Fix audio latency" in the title`, "Fix audio latency", `Type "…" in the title`},
		{`Name it q4  LAUNCH`, "Q4 launch", "Name it …"},
		{"Enter the code 4921", "4921", "Enter the code …"},
		{"Set min 3, max 38", "3", "Set min …, max 38"},
		{"Log in with hunter2", "me@example.com\thunter2", "Log in with …"},
		{"Use code 7714 there", "my code is 7714, thanks", "Use code … there"},
		{"Write: strong unique pass...", "Use strong unique passwords for every account.", "Write: …..."},
		{"Set the owner to Elena", "Elena", "Set the owner to …"},
		{"Write six lines about Security", "Security first.\nKeep it safe.", "Write six lines about Security"},
		{"Größe ÄNDERN", "größe", "… ÄNDERN"},
		{"Open the panel", "", "Open the panel"},
		{"Open the panel", " \n\t.", "Open the panel"},
	} {
		if got := hideTyped(tc.s, []typedText{{text: tc.typed}}, ""); got != tc.want {
			t.Errorf("hideTyped(%q, %q) = %q, want %q", tc.s, tc.typed, got, tc.want)
		}
	}
}
