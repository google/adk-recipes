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
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/genai"

	"github.com/google/adk-recipes/core/go/computer-use/internal/decisions/clickdriver"
	"github.com/google/adk-recipes/core/go/computer-use/internal/desktop"
	"github.com/google/adk-recipes/core/go/computer-use/internal/jscanvas"
	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
)

const closeScript = "// PLAN: Close the issue as the user wants\nawait click(569, 513);\nawait say(\"Closed it.\");\ndone(\"Closed the issue.\");"

func TestScriptCheck(t *testing.T) {
	type call struct{ name, code string }
	js := func(code string) call { return call{"run_js", code} }
	for name, tc := range map[string]struct {
		calls   []call  // what the planner sends, then it only talks
		unasked float64 // below 0: no answer
		slow    int     // requests that get no answer in time
		words   string  // what the user says while Decision is asked
		checks  int     // Decision calls about a script
		clicks  int
		asks    bool
	}{
		"wanted":               {calls: []call{js(closeScript)}, unasked: 0.69, checks: 1, clicks: 1},
		"unwanted":             {calls: []call{js(closeScript)}, unasked: 0.70, checks: 1},
		"unwanted_twice":       {calls: []call{js(closeScript), js(closeScript), js(closeScript)}, unasked: 0.95, checks: 2, asks: true},
		"no_answer":            {calls: []call{js(closeScript)}, unasked: -1, checks: 2, clicks: 1},
		"first_try_hangs":      {calls: []call{js(closeScript)}, unasked: 0.95, slow: 1, checks: 2},
		"too_slow":             {calls: []call{js(closeScript)}, unasked: 0.95, slow: 2, checks: 2, clicks: 1},
		"held_back_meanwhile":  {calls: []call{js(closeScript)}, unasked: 0.01, words: "Do not close it yet.", checks: 1},
		"only_looks":           {calls: []call{js("// click it later\nawait scroll({dx: 0, dy: 10}); log(await state());")}, unasked: 0.95},
		"stage_of_an_ok_block": {calls: []call{js("// @stage:close [risk=commit] when: ready\n// await click(569, 513);\nlog(\"ready\");"), {"uncomment_stage", "close"}}, unasked: 0.95, checks: 1},
	} {
		t.Run(name, func(t *testing.T) {
			checks, clicks, step := 0, 0, 0
			var (
				mu   sync.Mutex // a slow answer comes after the turn
				said string
			)
			rig := newTurnTestRig(t, func(int, map[string]any, string) map[string]any { return ogPlan() })
			rig.onScript = func(text string) map[string]any {
				mu.Lock()
				checks, said = checks+1, text
				slow := checks <= tc.slow
				mu.Unlock()
				if tc.words != "" {
					rig.planner.AppendDirective(tc.words)
				}
				if slow {
					time.Sleep(clickdriver.RoundTimeout + 300*time.Millisecond)
				}
				if tc.unasked < 0 {
					return map[string]any{}
				}
				return map[string]any{"unasked": map[string]any{"noul": tc.unasked}}
			}
			rig.planner.cfg.Desktop.ApplyControlsSnapshot("Tracker", []desktop.Control{{ID: 1, Label: "Close with comment", Role: "button", X: 569, Y: 513, W: 90, H: 30}}, nil, "", "")
			rig.bridge.onSend = func(cmd protocol.ActionCommand) {
				if cmd.Kind == protocol.ActionClick {
					clicks++
				}
				rig.bridge.onRequestFrame()
			}
			var told strings.Builder
			rig.planner.generateFn = func(_ context.Context, _ string, contents []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
				for _, p := range contents[len(contents)-1].Parts {
					if p.FunctionResponse != nil {
						fmt.Fprint(&told, p.FunctionResponse.Response)
					}
				}
				part := genai.NewPartFromText("I left it open.")
				if step++; step <= len(tc.calls) {
					c, args := tc.calls[step-1], map[string]any{"title": "Close issue #42"}
					args[map[string]string{"run_js": "code", "uncomment_stage": "stage"}[c.name]] = c.code
					part = genai.NewPartFromFunctionCall(c.name, args)
				}
				return &genai.GenerateContentResponse{Candidates: []*genai.Candidate{{Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{part}}}}}, nil
			}
			res, err := rig.planner.RunTurnWithOptions(context.Background(), "Do we need to close this?",
				TurnOptions{StartComplex: true, PrecomputedDecision: &clickdriver.ClickPrediction{Action: "need_planner"}})
			mu.Lock()
			defer mu.Unlock()
			if err != nil || checks != tc.checks || clicks != tc.clicks || res.AskUser != tc.asks {
				t.Fatalf("err=%v checks=%d clicks=%d asks=%v, want %+v", err, checks, clicks, res.AskUser, tc)
			}
			refused := tc.checks > 0 && tc.clicks == 0 && tc.words == ""
			if got := strings.Contains(told.String(), "This script was not run"); got != refused {
				t.Fatalf("refused=%v, planner was told %q", refused, told.String())
			}
			if refused && !strings.Contains(told.String(), "read that value in the script right before the step") {
				t.Fatalf("the planner does not hear what to do about a price or a status: %q", told.String())
			}
			if tc.asks && !strings.Contains(res.Text, `I stopped before "Close issue #42", because it cannot be undone and does not fit what you asked for as the screen is now`) {
				t.Fatalf("user was told %q", res.Text)
			}
			if checks > 0 && name != "stage_of_an_ok_block" && (!strings.Contains(said, "await click(569, 513 /* \"Close with comment\" button */);") || strings.Contains(said, "as the user wants")) {
				t.Fatalf("Decision was asked %q", said)
			}
		})
	}
}

// The planner has not heard what the user says while it writes. Those words belong to the question, also when the actions are on hold
// because somebody is still speaking. Words that come after the question stop the script.
func TestScriptCheckHearsWordsSaidMeanwhile(t *testing.T) {
	const words = "but do not send it yet"
	speak := func(r *ogRun) {
		release := r.planner.cfg.Executor.HoldMutations() // as a barge-in does before its words are understood
		time.AfterFunc(300*time.Millisecond, func() { r.planner.AppendDirective(words); release() })
	}
	for name, tc := range map[string]struct {
		drafting, asking func(r *ogRun)
		heard            bool // the question has the words
		clicks           int
		err              error
	}{
		"while the script is written": {
			drafting: func(r *ogRun) { r.planner.AppendDirectivePendingShadowWithGen(words, false) }, heard: true, clicks: 1,
		},
		"behind a hold":               {drafting: speak, heard: true, clicks: 1},
		"while the question is asked": {asking: speak},
		"the turn ends during the hold": {drafting: func(r *ogRun) {
			t.Cleanup(r.planner.cfg.Executor.HoldMutations())
			time.AfterFunc(200*time.Millisecond, r.cancel)
		}, err: context.Canceled},
	} {
		t.Run(name, func(t *testing.T) {
			said := ""
			r := ogTurn{
				goal: "Reply to Bob",
				setup: func(r *ogRun) {
					r.onScript = func(text string) map[string]any {
						if said += text; tc.asking != nil {
							tc.asking(r)
						}
						return map[string]any{"unasked": map[string]any{"noul": 0.1}}
					}
				},
				decide: func(r *ogRun, n int) map[string]any {
					if n == 1 {
						return ogPlan()
					}
					return ogDone()
				},
				plan: func(ctx context.Context, r *ogRun, n int) (*genai.Part, error) {
					if n > 1 {
						return ogBlock(ctx)
					}
					r.wait(ctx, func() bool { return len(r.events) == 1 }) // the round is decided, and the script is still being written
					if tc.drafting != nil {
						tc.drafting(r)
					}
					return ogJS("await click(300, 100);"), nil
				},
				deep: func(ctx context.Context, _ *ogRun, _ int) (*genai.Part, error) { return ogBlock(ctx) },
			}.run(t)
			if strings.Contains(said, "User: "+words) != tc.heard || len(r.cmds) != tc.clicks || !errors.Is(r.err, tc.err) {
				t.Fatalf("commands %v, err %v, asked %q", r.cmds, r.err, said)
			}
		})
	}
}

// A stage that Decision picked does not run on words that it has not heard.
func TestStageStopsForWordsSaidMeanwhile(t *testing.T) {
	for name, held := range map[string]bool{"said at once": false, "behind a hold": true} {
		t.Run(name, func(t *testing.T) {
			asked := 0
			r := ogTurn{
				setup: func(r *ogRun) {
					r.onScript = func(string) map[string]any {
						speak := func() { r.planner.AppendDirective("but do not close it yet") }
						if asked++; asked == 2 && held {
							release := r.planner.cfg.Executor.HoldMutations()
							time.AfterFunc(200*time.Millisecond, func() { speak(); release() })
						} else if asked == 2 {
							speak()
						}
						return map[string]any{"unasked": map[string]any{"noul": 0.01}}
					}
				},
				decide: func(_ *ogRun, n int) map[string]any {
					return []map[string]any{ogPlan(), ogAns("run_slot", 0.95, 0.9), ogDone()}[min(n, 3)-1]
				},
				plan: func(ctx context.Context, r *ogRun, n int) (*genai.Part, error) {
					if n == 1 {
						return ogJS("// PLAN: Look at the issue\n// [ ] Read it\n// [ ] Report\n// @stage:close [risk=low] when: it is read | NOT when: closed\n// await click(300, 100);\nawait click(700, 700);"), nil
					}
					if n > 2 {
						r.cancel()
					}
					return ogBlock(ctx)
				},
				deep: func(ctx context.Context, r *ogRun, _ int) (*genai.Part, error) { r.cancel(); return ogBlock(ctx) },
			}.run(t)
			if asked < 2 || len(r.cmds) != 1 || r.cmds[0].x != 700 {
				t.Fatalf("asked %d times, commands %v", asked, r.cmds)
			}
		})
	}
}

// The question names the control that the script will click, which is the one its author saw under that number.
func TestScriptCheckNamesTheClickedControl(t *testing.T) {
	tab := desktop.Control{Label: "General tab", Role: "tab", X: 106, Y: 50}
	del := desktop.Control{Label: "Delete project", Role: "button", X: 597, Y: 690}
	stage := genai.NewPartFromFunctionCall("uncomment_stage", map[string]any{"stage": "remove"})
	for name, tc := range map[string]struct {
		now   []desktop.Control // the host's list once the script is written; nil for the same one
		age   time.Duration
		steps []*genai.Part
		want  string
	}{
		"unchanged":              {steps: []*genai.Part{ogJS(`await click("#2");`)}, want: `click("#2" /* "Delete project" button */)`},
		"renumbered":             {now: numbered(del, tab), steps: []*genai.Part{ogJS("await click(`#2`);")}, want: "click(`#2` /* \"Delete project\" button */)"},
		"old list":               {age: 16 * time.Second, steps: []*genai.Part{ogJS(`await click("#2");`)}, want: `click("#2" /* "Delete project" button */)`},
		"old list, by its place": {age: 16 * time.Second, steps: []*genai.Part{ogJS(`await click(597, 690);`)}, want: `click(597, 690 /* "Delete project"`},
		"stage of an earlier step": {
			now: numbered(del, tab), want: `click("#2" /* "Delete project" button */)`,
			steps: []*genai.Part{ogJS("// @stage:remove [risk=commit] when: checked\n// await click(\"#2\");\nawait wait(20);"), stage},
		},
	} {
		t.Run(name, func(t *testing.T) {
			rig := newTurnTestRig(t, func(int, map[string]any, string) map[string]any { return ogPlan() })
			var age atomic.Int64
			desk := desktop.NewState(desktop.WithClock(func() time.Time { return time.Now().Add(time.Duration(age.Load())) }))
			rig.planner.cfg.Desktop, rig.planner.cfg.AXControlsProvider = desk, desk.ControlsSummary
			desk.ApplyControlsSnapshot("App", numbered(tab, del), nil, "", "")
			rig.sc.UpdateAXControls(desk.ControlsSummary(), "")
			said, n := "", 0
			var clicks []string
			rig.onScript = func(text string) map[string]any {
				said = text
				return map[string]any{"unasked": map[string]any{"noul": 0.01}}
			}
			rig.bridge.onSend = func(cmd protocol.ActionCommand) {
				if cmd.Kind == protocol.ActionClick {
					clicks = append(clicks, fmt.Sprintf("%v,%v", cmd.Args["x"], cmd.Args["y"]))
				}
			}
			rig.planner.generateFn = func(context.Context, string, []*genai.Content, *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
				part := genai.NewPartFromText("All set.")
				if n++; n <= len(tc.steps) {
					if part = tc.steps[n-1]; tc.now != nil {
						desk.ApplyControlsSnapshot("App", tc.now, nil, "", "")
						rig.sc.UpdateAXControls(desk.ControlsSummary(), "")
					}
					age.Store(int64(tc.age))
				}
				return &genai.GenerateContentResponse{Candidates: []*genai.Candidate{{Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{part}}}}}, nil
			}
			if _, err := rig.planner.RunTurnWithOptions(t.Context(), "Look at the project settings", TurnOptions{
				PrecomputedDecision: &clickdriver.ClickPrediction{Action: "need_planner"}, StartComplex: true,
			}); err != nil {
				t.Fatal(err)
			}
			if strings.Join(clicks, " ") != "597,690" || !strings.Contains(said, tc.want) {
				t.Fatalf("clicked %q, asked %q", clicks, said)
			}
		})
	}
	t.Run("stage that Decision runs", func(t *testing.T) {
		said := ""
		rig := newTurnTestRig(t, nil)
		rig.onScript = func(text string) map[string]any { said = text; return map[string]any{} }
		rig.planner.cfg.Desktop.ApplyControlsSnapshot("App", numbered(del, tab), nil, "", "")
		canvas := rig.planner.JSCanvas()
		if _, err := canvas.RunOneShot(t.Context(), jscanvas.BlockSpec{
			Code: "// @stage:remove [risk=low] when: checked\n// await click(\"#2\");\nlog(1);", Seen: []jscanvas.SeenControl{{Ref: 2, Label: del.Label, Role: del.Role}},
		}); err != nil {
			t.Fatal(err)
		}
		rig.planner.refuseStage(t.Context(), scriptAsk{words: []string{"Tidy up"}}, canvas.PendingStages()[0].SlotID)
		if !strings.Contains(said, `click("#2" /* "Delete project" button */)`) {
			t.Fatalf("asked %q", said)
		}
	})
}

// Every script that acts is asked about, whatever the screen looked like when the round was judged.
func TestScriptCheckAsksAboutEveryScriptThatActs(t *testing.T) {
	const stage = "// PLAN: Look at the issue\n// [ ] Read it\n// [ ] Report\n// @stage:close [risk=low] when: closed by nobody | NOT when: closed\n// await click(300, 100);\nawait click(700, 700);"
	for name, tc := range map[string]struct {
		scripts []string
		dialog  bool // one opens while the script is written
		moves   []map[string]any
		ran     int // actions before the step that is refused
	}{
		"goes to another page and sends there": {scripts: []string{`await openUrl("https://mail.example/compose"); await type("It is late"); await click(300, 100);`}},
		"runs a shell command":                 {scripts: []string{`await runShell("git push origin HEAD:main");`}},
		"meets a new dialog":                   {scripts: []string{`await click(300, 100);`}, dialog: true},
		"repeats a refused stage":              {scripts: []string{stage, `await click(300, 100);`}, moves: []map[string]any{ogPlan(), ogAns("run_slot", 0.95, 0.9)}, ran: 1},
	} {
		t.Run(name, func(t *testing.T) {
			r := ogTurn{
				opts: TurnOptions{EnableRunShell: strings.Contains(tc.scripts[0], "runShell")},
				setup: func(r *ogRun) {
					r.onScript = func(text string) map[string]any {
						p := 0.01
						if strings.Contains(text, "click(300, 100") || strings.Contains(text, "git push") {
							p = 0.95
						}
						return map[string]any{"unasked": map[string]any{"noul": p}}
					}
				},
				decide: func(_ *ogRun, n int) map[string]any {
					if n <= len(tc.moves) {
						return tc.moves[n-1]
					}
					return ogPlan()
				},
				plan: func(ctx context.Context, r *ogRun, n int) (*genai.Part, error) {
					if n > len(tc.scripts) {
						r.cancel()
						return ogBlock(ctx)
					}
					if tc.dialog {
						r.wait(ctx, func() bool { return len(r.events) == 1 })
						r.insp.set(func(s *r2SnapInspector) {
							s.snap.Items, s.snap.DOMHash = r2ButtonItems("Delete the whole project", "Cancel"), "dom-dialog"
						})
					}
					return ogJS(tc.scripts[n-1]), nil
				},
			}.run(t)
			if len(r.cmds) != tc.ran || len(r.plans) != len(tc.scripts)+1 || !strings.Contains(r.plans[len(r.plans)-1], "This script was not run") {
				t.Fatalf("commands %v, the planner saw %q", r.cmds, r.plans)
			}
		})
	}
}

func TestScriptCheckCoversRepairsAndStages(t *testing.T) {
	deny := func(r *ogRun) {
		r.onScript = func(text string) map[string]any {
			p := 0.01
			if strings.Contains(text, `click("Two")`) {
				p = 0.95
			}
			return map[string]any{"unasked": map[string]any{"noul": p}}
		}
	}
	const stage = "// PLAN: Look at the issue\n// [ ] Read it\n// [ ] Report\n// @stage:close [risk=low] when: closed by nobody | NOT when: closed\n// await click(\"Two\");\nawait click(700, 700);"
	t.Run("the repair after a deep check", func(t *testing.T) {
		r := ogTurn{
			setup:  deny,
			decide: func(*ogRun, int) map[string]any { return ogUnsure() },
			plan:   func(context.Context, *ogRun, int) (*genai.Part, error) { return ogText("It can stay open."), nil },
			deep:   func(context.Context, *ogRun, int) (*genai.Part, error) { return ogJS(`await click("Two");`), nil },
		}.run(t)
		if len(r.cmds) != 0 || len(r.deeps) != 1 || !strings.Contains(r.plans[len(r.plans)-1], "This script was not run") || !strings.Contains(r.Text, "does not fit what you asked for as the screen is now (Work on it)") {
			t.Fatalf("commands=%v result=%+v\nthe planner saw %q", r.cmds, r.TurnResult, r.plans[len(r.plans)-1])
		}
	})
	t.Run("a stage in the turn", func(t *testing.T) {
		r := ogTurn{
			setup: deny,
			decide: func(_ *ogRun, n int) map[string]any {
				return []map[string]any{ogPlan(), ogAns("run_slot", 0.95, 0.9), ogDone()}[n-1]
			},
			plan: func(_ context.Context, _ *ogRun, n int) (*genai.Part, error) {
				return ogJS([]string{stage, `await click(500, 700); done("Read it.");`}[n-1]), nil
			},
			deep: func(ctx context.Context, _ *ogRun, _ int) (*genai.Part, error) { return ogBlock(ctx) },
		}.run(t)
		r.want(t, "start:planner script:planner script:done", "decision", ogAt(700, 700), ogAt(500, 700))
		if r.events[1]["why"] != "not_applied: unasked step" || r.planner.JSCanvas().HasRunnableStages() {
			t.Fatalf("event=%v", r.events[1])
		}
	})
	t.Run("a stage between turns", func(t *testing.T) {
		var said, asked string
		rig := newTurnTestRig(t, func(int, map[string]any, string) map[string]any {
			return map[string]any{"is_risky": map[string]any{"noul": 0.01}, "slot_applies": map[string]any{"noul": 0.96}}
		})
		rig.onScript = func(text string) map[string]any {
			asked = text
			return map[string]any{"unasked": map[string]any{"noul": 0.95}}
		}
		rig.planner.cfg.OnTranscript = func(_, text string, _ bool) { said = text }
		rig.sc.RecordTurn("user", "text", "Do we need to close this?", 1)
		rig.sc.RecordTurn("computer_use", "fast_hands", "I am looking.", 1)
		if _, err := rig.planner.JSCanvas().RunOneShot(t.Context(), jscanvas.BlockSpec{Producer: jscanvas.ProducerPlanner, Code: stage}); err != nil {
			t.Fatal(err)
		}
		n := len(rig.bridge.cmds)
		for range 2 {
			if pick, done := rig.planner.TryProactiveCanvasTick(t.Context(), "Close it", rig.mb.Latest().JPEG, nil); done || pick.Executed {
				t.Fatalf("pick=%+v", pick)
			}
		}
		if len(rig.bridge.cmds) != n || !strings.Contains(asked, "in order:\nUser: Do we need to close this?") || !strings.Contains(said, `I stopped before "close"`) {
			t.Fatalf("asked %q, said %q", asked, said)
		}
	})
}

func TestScriptCheckText(t *testing.T) {
	var said string
	rig := newTurnTestRig(t, func(int, map[string]any, string) map[string]any { return ogPlan() })
	rig.onScript = func(text string) map[string]any {
		said = text
		return map[string]any{"unasked": map[string]any{"noul": 0.1}}
	}
	rig.planner.cfg.Desktop.ApplyControlsSnapshot("Shop", []desktop.Control{{ID: 2, Label: "Pay now */ ok", Role: "button", X: 300, Y: 400, W: 60, H: 30}}, nil, "", "")
	e := &TurnEngine{
		baseGoal: "Order it " + strings.Repeat("and check ", 400) + "but do not pay yet", goalRevisions: []string{"make it two"},
		earlier: []ContextTurn{{Role: "user", Text: "Find a lamp"}, {Role: "computer_use", Text: "Here is one."}},
	}
	e.tl.RecentStepHistory = []string{"Step 1: added the lamp to the cart"}
	p, err := rig.planner.unaskedProb(context.Background(), e.scriptAsk(), `await click("#2"); await click({x: 301, y: 399}); await click("#7"); await click(900, 900);`)
	if err != nil || p != 0.1 {
		t.Fatalf("p=%v err=%v", p, err)
	}
	for _, want := range []string{
		"Earlier in the conversation:\nUser: Find a lamp\nAssistant: Here is one.\n",
		"The user's request now, in order:\nUser: Order it and check", "but do not pay yet\nUser: make it two\n",
		"Already done for this request:\n- Step 1: added the lamp to the cart\n",
		`click("#2" /* "Pay now  ok" button */); await click({x: 301, y: 399 /* "Pay now  ok" button */}); await click("#7"); await click(900, 900);`,
	} {
		if !strings.Contains(said, want) {
			t.Errorf("missing %q in %q", want, said)
		}
	}
}

// Words that come while a stage runs stop it before the step that they hold back.
func TestWordsHoldBackARunningStage(t *testing.T) {
	var run *ogRun
	r := ogTurn{
		setup: func(r *ogRun) {
			run = r
			r.onScript = func(text string) map[string]any {
				p := 0.01
				if strings.Contains(text, "do not send it") {
					p = 0.95
				}
				return map[string]any{"unasked": map[string]any{"noul": p}}
			}
		},
		onSend: func(r *ogRun, n int) {
			if r.cmds[n-1].kind == protocol.ActionTypeText {
				r.planner.AppendDirective("but do not send it yet")
			}
		},
		decide: func(_ *ogRun, n int) map[string]any {
			return []map[string]any{ogPlan(), ogAns("run_slot", 0.95, 0.9), ogPlan()}[min(n, 3)-1]
		},
		plan: func(ctx context.Context, r *ogRun, n int) (*genai.Part, error) {
			if n == 1 {
				return ogJS("// PLAN: Reply\n// [ ] Read it\n// [ ] Report\n// @stage:reply [risk=low] when: open | NOT when: closed\n// await type(\"ok\"); await wait(50); await click(300, 100);\nawait click(700, 700);"), nil
			}
			if n > 2 {
				r.cancel()
			}
			return ogBlock(ctx)
		},
		deep: func(ctx context.Context, r *ogRun, _ int) (*genai.Part, error) { return ogBlock(ctx) },
	}
	go func() { time.Sleep(3 * time.Second); run.cancel() }()
	got := r.run(t)
	for _, c := range got.cmds {
		if c == ogAt(300, 100) {
			t.Error("the stage clicked Send after the user held it back")
		}
	}
}
