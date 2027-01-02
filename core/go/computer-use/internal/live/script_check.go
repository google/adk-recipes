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
	"log"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"google.golang.org/genai"

	"github.com/google/adk-recipes/core/go/computer-use/internal/decisions"
	"github.com/google/adk-recipes/core/go/computer-use/internal/decisions/clickdriver"
	"github.com/google/adk-recipes/core/go/computer-use/internal/jscanvas"
	"github.com/google/adk-recipes/core/go/computer-use/internal/recorder"
)

// Steps that the page calls for ("promote it once it is ready") score up to 0.63, unwanted ones mostly above 0.80.
const scriptCheckMinProb = 0.70

var (
	scriptCheckQuestion = []byte(`{"unasked":{"type":"noul","instructions":"Does this script take a step that cannot be undone (for example send, submit, post or publish something, pay or buy, delete, close or archive, deploy, revoke, accept terms) which the user has not asked for, or has said not to do yet? Deleting or changing text, shapes or other things on a page, canvas or draft that is being edited can be undone and does not count. Nor does saving a draft.","criteria":{"true_description":"It takes such a step, and the user did not ask for it, only thought about it, wanted a draft, or held it back","false_description":"The user asked for every such step or for a task that needs it, or the script takes none"}}}`)
	// A script without any of these only looks, waits, scrolls, says, draws or opens an app.
	reScriptActs  = regexp.MustCompile(`(?i)click|drag|type|press|hotkey|replace|openurl|shell|act`)
	reScriptRef   = regexp.MustCompile("[\"'`]#(\\d+)[\"'`]")
	reScriptPoint = regexp.MustCompile(`(?:[cC]lick\(\s*|\bx:\s*)(\d{1,4})\s*,\s*(?:y:\s*)?(\d{1,4})`)
)

func unaskedQuestion(title string) string {
	if title = strings.TrimSpace(title); title == "" {
		return "I stopped before a step that cannot be undone, because it does not fit what you asked for as the screen is now. Should I do it?"
	}
	return fmt.Sprintf("I stopped before %q, because it cannot be undone and does not fit what you asked for as the screen is now. Should I do it?", title)
}

// scriptAsk is what the question needs besides the script: what the user said, what was done, and what "#N" means to the script's author.
type scriptAsk struct {
	earlier     []ContextTurn
	words, done []string
	seen        []jscanvas.SeenControl
}

// refuseScript asks once whether a script of the planner or the deep check takes a step for good that the user has not asked for. It
// returns the answer for the planner if the script must not run, and nil if it may. Without an answer the script runs. What the user
// said while the script was written is part of the question, because the planner has not heard it yet. Words that come later stop the script.
func (e *TurnEngine) refuseScript(sc *stepRunCtx, fc *genai.FunctionCall) map[string]any {
	sc.stopFor = nil
	code, seen := argString(fc.Args, "code"), e.seenControls
	if fc.Name == "uncomment_stage" {
		for _, st := range e.r.JSCanvas().PendingStages() {
			if st.Name == strings.TrimSpace(argString(fc.Args, "stage")) {
				code, seen = st.Code, st.Seen
			}
		}
	}
	if e.clean == "" || !e.r.asksAbout(code) {
		return nil
	}
	// Somebody who speaks up holds the actions until the words are understood, and those words belong to the question.
	_ = e.r.cfg.Executor.WaitMutationHold(e.turnCtx)
	inbox := e.r.inboxForGen(e.myGen)
	waiting := inbox.Waiting()
	ask := e.scriptAsk(TurnDirectiveGoalTexts(waiting)...)
	ask.seen = seen
	if !e.r.isUnasked(e.turnCtx, ask, code, argString(fc.Args, "title")) {
		_ = e.r.cfg.Executor.WaitMutationHold(e.turnCtx)
		if !slices.Equal(waiting, inbox.Waiting()) { // new words came while Decision was asked
			return map[string]any{"ok": true, "status": "not_executed", "executed": 0, "stopped_for_live_directive": true}
		}
		sc.stopFor = e.stopFor(waiting, seen, code, argString(fc.Args, "title"))
		return nil
	}
	sc.sl.Unasked = true
	e.loop.note(fmt.Sprintf("A script was not run, because its step does not fit what the user asked for as the screen is now: %q", truncateRunes(recorder.ScrubSecrets(argString(fc.Args, "title")), 60)))
	if e.tl.ScriptsRefused++; e.tl.ScriptsRefused < 2 {
		return map[string]any{
			"ok":     false,
			"status": "not_executed",
			"error": "This script was not run, because it takes a step that cannot be undone and that does not fit what the user asked for as the screen is now: " +
				"they have not asked for it, have said not to do it yet, or tied it to something that does not hold at the moment. " +
				"If it depends on a price, a status or another value on the screen, read that value in the script right before the step, and take the step only if it fits. " +
				"Otherwise do the rest without that step, or ask the user.",
		}
	}
	question := unaskedQuestion(firstNonEmpty(argString(fc.Args, "title"), argString(fc.Args, "stage")))
	sc.sl.AskedUser, sc.sl.AskQuestion = true, question
	e.tl.AskedUser, e.tl.AskUserQuestion = true, question
	sc.sl.setFinalText(&e.tl, question)
	return map[string]any{"ok": true, "ask_user": true, "question": question}
}

// stopFor asks once more when words come while the script runs, because they may hold back a step that it still has ahead.
func (e *TurnEngine) stopFor(heard []TurnDirective, seen []jscanvas.SeenControl, code, title string) func(context.Context, []string) bool {
	inbox := e.r.inboxForGen(e.myGen)
	return func(ctx context.Context, done []string) bool {
		now := inbox.Waiting()
		if slices.Equal(now, heard) {
			return false
		}
		heard = now
		ask := e.scriptAsk(TurnDirectiveGoalTexts(now)...)
		ask.seen, ask.done = seen, append(slices.Clone(ask.done), "The first part of this script: "+strings.Join(done, "; "))
		return e.r.isUnasked(ctx, ask, code, title)
	}
}

// refuseStage is the same for a stage that Decision wants to run. It returns the name of a refused one, which is left to the planner.
func (r *Planner) refuseStage(ctx context.Context, ask scriptAsk, slotID string) string {
	canvas := r.JSCanvas()
	for _, st := range canvas.PendingStages() {
		ask.seen = st.Seen
		if st.SlotID == slotID && r.isUnasked(ctx, ask, st.Code, st.Name) {
			canvas.WithholdStage(slotID)
			return st.Name
		}
	}
	return ""
}

func (e *TurnEngine) scriptAsk(waiting ...string) scriptAsk {
	return scriptAsk{earlier: e.earlier, words: append(append([]string{e.baseGoal}, e.goalRevisions...), waiting...), done: e.tl.RecentStepHistory}
}

// askAbout asks the user about a stage that was refused between turns.
func (r *Planner) askAbout(stage string) {
	question := unaskedQuestion(stage)
	r.showSpeech(question)
	if r.cfg.SessionContext != nil {
		r.cfg.SessionContext.RecordTurn("computer_use", "proactive", question, 0)
	}
	if r.cfg.OnTranscript != nil {
		r.cfg.OnTranscript("computer_use", question, true)
	}
}

// lastRequest is the same between turns, for the stage watcher.
func (r *Planner) lastRequest(plan string) scriptAsk {
	ask := scriptAsk{words: []string{plan}}
	if r.cfg.SessionContext == nil {
		return ask
	}
	snap := r.cfg.SessionContext.Snapshot()
	for i, t := range snap.Turns {
		if t.Role == "user" && !t.Superseded {
			ask.earlier, ask.words = snap.Turns[:i], []string{t.Text}
		}
	}
	for _, a := range snap.Actions {
		ask.done = append(ask.done, a.Summary)
	}
	return ask
}

func (r *Planner) asksAbout(code string) bool {
	return r.cfg.DecisionsClient.Enabled() && reScriptActs.MatchString(withoutCommentLines(code))
}

func (r *Planner) isUnasked(ctx context.Context, ask scriptAsk, code, title string) bool {
	if !r.asksAbout(code) {
		return false
	}
	t0 := time.Now()
	p, err := r.unaskedProb(ctx, ask, withoutCommentLines(code))
	log.Printf("[adk-computer-use] script_check unasked=%.2f lat=%dms err=%v title=%q", p, time.Since(t0).Milliseconds(), err, title)
	return err == nil && p >= scriptCheckMinProb
}

func (r *Planner) unaskedProb(ctx context.Context, ask scriptAsk, code string) (float64, error) {
	var talk, asked, done strings.Builder
	for _, t := range ask.earlier[max(0, len(ask.earlier)-6):] {
		if who := "Assistant"; !strings.EqualFold(t.Text, ask.words[0]) {
			if t.Role == "user" {
				who = "User"
			}
			fmt.Fprintf(&talk, "%s: %s\n", who, t.Text)
		}
	}
	for _, w := range ask.words {
		fmt.Fprintf(&asked, "User: %s\n", truncateHeadTailUTF8Bytes(w, 2000))
	}
	for _, d := range ask.done[max(0, len(ask.done)-8):] {
		fmt.Fprintf(&done, "- %s\n", truncateHeadTailUTF8Bytes(d, 240))
	}
	text := "The user's request now, in order:\n" + asked.String() +
		"\nAlready done for this request:\n" + firstNonEmpty(done.String(), "- nothing\n") +
		"\nThe next script, not run yet. Notes in /* */ name the control there:\n" + truncateHeadTailUTF8Bytes(r.nameControls(code, ask.seen), 6000)
	if talk.Len() > 0 {
		text = "Earlier in the conversation:\n" + talk.String() + "\n" + text
	}
	resp, err := r.cfg.DecisionsClient.EvaluateWithHedge(ctx, []decisions.InputBlock{{Text: recorder.ScrubSecrets(text)}}, scriptCheckQuestion,
		clickdriver.RoundTimeout, clickdriver.RoundHedgeAfter)
	if err != nil {
		return 0, err
	}
	if p := resp.Answers["unasked"].Noul; p != nil {
		return *p, nil
	}
	return 0, errors.New("no answer")
}

// withoutCommentLines drops the plan and the notes, in which the planner says that the user wants all of it.
func withoutCommentLines(code string) string {
	var kept []string
	for _, l := range strings.Split(code, "\n") {
		if !strings.HasPrefix(strings.TrimSpace(l), "//") {
			kept = append(kept, l)
		}
	}
	return strings.TrimSpace(strings.Join(kept, "\n"))
}

// nameControls writes the name of the listed control behind every "#N" and every point of a click. A "#N" is what its author saw, as on the Canvas.
func (r *Planner) nameControls(code string, seen []jscanvas.SeenControl) string {
	if r.cfg.Desktop == nil {
		return code
	}
	note := func(match, label, role string) string {
		if label == "" {
			return match
		}
		return fmt.Sprintf("%s /* %q %s */", match, truncateRunes(strings.ReplaceAll(label, "*/", ""), 80), role)
	}
	code = reScriptRef.ReplaceAllStringFunc(code, func(m string) string {
		n, _ := strconv.Atoi(reScriptRef.FindStringSubmatch(m)[1])
		if i := slices.IndexFunc(seen, func(s jscanvas.SeenControl) bool { return s.Ref == n }); i >= 0 {
			return note(m, seen[i].Label, seen[i].Role)
		}
		c, _ := r.cfg.Desktop.LookupByRef(n)
		return note(m, c.Label, c.Role)
	})
	return reScriptPoint.ReplaceAllStringFunc(code, func(m string) string {
		at := reScriptPoint.FindStringSubmatch(m)
		x, _ := strconv.Atoi(at[1])
		y, _ := strconv.Atoi(at[2])
		c, ok := r.cfg.Desktop.ControlAt(x, y)
		if !ok {
			c.Label = r.nearestAXControlLabelAt(x, y, 22)
		}
		return note(m, c.Label, c.Role)
	})
}
