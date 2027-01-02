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
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"slices"
	"strings"
	"time"

	"google.golang.org/genai"

	"github.com/google/adk-recipes/core/go/computer-use/internal/decisions/clickdriver"
	"github.com/google/adk-recipes/core/go/computer-use/internal/jscanvas"
	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/core/go/computer-use/internal/recorder"
)

const (
	gateMaxMoves   = 4 // Decision moves in a row before the planner looks again
	gateMaxScrolls = 2
	// Kind and control are judged apart: their minimum hid sure picks behind an unsure plan.
	gateMinKind  = 0.80
	gateMinItem  = 0.90
	gateMinClear = 0.70
	// gateFactsNeeded is how sure Decision must be that the screen shows facts for a later step.
	gateFactsNeeded = 0.80
	// A wrong click on a deep-reasoning turn costs several planner steps to undo and saves only one.
	gateDeepMinConf = 0.90
	// The usual bound lets through "I Agree" on new terms. While a planner is at work, such a step is its decision.
	gateMaxRisk = 0.10
	// gateSameSpot matches the 16-unit buckets of the repeat-target breaker.
	gateSameSpot = 16
)

// gateScreen is what Decision and the deep check see in one round.
type gateScreen struct {
	perc     decisionPerception
	boxes    []clickdriver.Box
	fromText bool // the boxes are places where the host's text finder read the words, not controls
	manifest jscanvas.Manifest
	frame    []byte
	frameID  int64
	look     screenLook
}

func (e *TurnEngine) readScreen(ctx context.Context, sc *stepRunCtx) gateScreen {
	s := gateScreen{perc: e.r.collectDecisionPerception(ctx, e.opts.BrowserInspector)}
	canvas := e.r.JSCanvas()
	s.manifest = canvas.DecisionManifest()
	s.boxes = filterIgnoredBoxes(s.perc.Boxes, canvas.IgnoredObstacles())
	s.frame, s.frameID = e.r.captureCheckFrameBytes(), e.r.latestFrameID()
	s.look = screenLook{goal: e.goalEpoch.Load(), dom: s.perc.DOMHash}
	if e.r.cfg.Mailbox != nil {
		if f := e.r.cfg.Mailbox.Latest(); f != nil {
			s.look.frame = exactFrameHash(f.JPEG)
		}
	}
	if e.opts.EnableRunShell {
		s.look.shell = e.tl.MutateSeq
	}
	if e.r.cfg.Overlays != nil {
		s.look.drawn = drawings(e.r.cfg.Overlays.Snapshot())
	}
	return s
}

// drawings identifies what is drawn for the user. Speech and the pointer are not part of it.
func drawings(o protocol.OverlaySnapshot) uint64 {
	h := fnv.New64a()
	_ = json.NewEncoder(h).Encode([]any{o.Annotations, o.Cards})
	return h.Sum64()
}

// textHits are the places where the host reads the words of a plain "click X". They stand in for controls on a screen that has no
// control list, such as a drawn or remote desktop.
func (e *TurnEngine) textHits(ctx context.Context) []clickdriver.Box {
	target, ok := ExtractSimpleClickTarget(e.clean)
	finder := e.r.textLocater()
	if !ok || finder == nil || e.pointOnly || e.opts.QuestionOnly || isSessionPrivacyPaused(e.r.cfg.SessionContext) {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, hostLocateTextTimeout)
	defer cancel()
	var hits []TextCandidate
	var x, y int
	if many, has := finder.(TextCandidateLocater); has {
		x, y, ok, hits = many.LocateTextCandidates(ctx, target)
	} else {
		x, y, ok = finder.LocateText(ctx, target)
	}
	if ok {
		hits = []TextCandidate{{X: x, Y: y, Text: target}}
	}
	boxes := make([]clickdriver.Box, 0, len(hits))
	for i, h := range hits {
		x, y := clampCoord(h.X), clampCoord(h.Y)
		boxes = append(boxes, clickdriver.Box{
			ID: fmt.Sprintf("text-%d", i), Label: firstNonEmpty(h.Text, target), Role: "text", X1: x - 20, Y1: y - 10, X2: x + 20, Y2: y + 10,
		})
	}
	return boxes
}

// sameFrame reports whether the screen still looks exactly as it did when the round began.
func (e *TurnEngine) sameFrame(scr gateScreen) bool {
	f := e.r.cfg.Mailbox.Latest()
	return f != nil && exactFrameHash(f.JPEG) == scr.look.frame
}

// shows reports whether the picture is from after the last action. An older one proves nothing about its result.
func (e *TurnEngine) shows(scr gateScreen) bool {
	return len(scr.frame) > 0 && scr.frameID > e.r.JSCanvas().LastCommittedFrameID()
}

// verdict is Decision's answer for one round after the acceptance rule.
type verdict struct {
	pick     string
	why      string                     // why a sure-looking pick was not taken
	op       *jscanvas.DecisionCanvasOp // the accepted move
	pred     clickdriver.RoundPrediction
	rereadMs float64

	picture   bool // Decision saw the frame
	fromStart bool // the check on the user's words answered, so this round asked nothing
}

// risky reports whether the next step needs the strong model, whoever takes it.
func (v verdict) risky() bool { return v.op == nil && v.pred.RiskyProb >= DecisionClickMaxRisk }

// heldAnswer is what the user would be told if the turn ended now. Only a step that claims to be the last one answers;
// "Opening the panel." before that is a remark.
func (e *TurnEngine) heldAnswer() string {
	if e.loop.claim != nil {
		return e.loop.claim.answer
	}
	return ""
}

// ScreenKey identifies the controls on a screen. Hosts without a page hash are compared by the controls themselves.
func ScreenKey(domHash string, boxes []clickdriver.Box) string {
	if domHash != "" {
		return domHash
	}
	h := fnv.New64a()
	_ = json.NewEncoder(h).Encode(boxes)
	return fmt.Sprintf("boxes-%016x", h.Sum64())
}

// startVerdict is round 1 of a turn whose words were already checked on this very screen, so that nobody asks twice.
// It reports false when the screen has changed since, or when the check saw no screen.
func (e *TurnEngine) startVerdict(ctx context.Context, sc *stepRunCtx, scr gateScreen) (verdict, bool) {
	l, p, screen := &e.loop, e.opts.PrecomputedDecision, e.opts.StartScreen
	if c := e.opts.StartCheck; c != nil {
		p, screen = c.Decision, c.Screen
	}
	if why := e.unjudged(); why != "" {
		return verdict{pick: pickPlanner, why: why, fromStart: true}, true
	}
	if l.round != 1 || l.trigger != "start" {
		return verdict{}, false
	}
	if e.opts.QuestionOnly {
		return verdict{pick: pickPlanner, why: "needs_answer", fromStart: true}, true
	}
	if p == nil || screen == "" || screen != ScreenKey(scr.perc.DOMHash, scr.perc.Boxes) {
		return verdict{}, false
	}
	v := verdict{pick: pickPlanner, fromStart: true}
	v.pred.ClickPrediction = *p
	v.pred.Calls, v.pred.InputTokens, v.pred.LatencyMs = 0, 0, 0 // they belong to the check on the words
	if p.Action == "done" {
		v.why = "no_picture" // only a picture shows that nothing is wrong, and the check on the words has none
		return v, true
	}
	v = e.accept(ctx, sc, scr, v)
	// Facts do not hold up the first move, because the planner can go back for them.
	l.leftFacts = v.op != nil && p.FactsP >= gateFactsNeeded
	return v, true
}

// decide is the one Decision check of a round.
func (e *TurnEngine) decide(ctx context.Context, sc *stepRunCtx, scr gateScreen) verdict {
	l := &e.loop
	slots := make([]string, 0, len(scr.manifest.Runs))
	for _, ref := range scr.manifest.Runs {
		slots = append(slots, ref.ID)
	}
	req := clickdriver.RoundRequest{
		Goal: e.formatStructuredGoal(), SharedContext: e.r.buildConversationMemorySnippet(e.clean),
		CanvasTail: scr.manifest.Text, SlotIDs: slots, HasItem: scr.manifest.Item.ID != "",
		Boxes: scr.boxes, PageText: scr.perc.PageText, FocusedField: scr.perc.FocusedField, CanScrollDown: scr.perc.CanScrollDown,
		PlannerState: e.plannerState(), History: slices.Clone(l.log),
		Claimed: l.claim != nil, Answer: recorder.ScrubSecrets(e.heldAnswer()), Evidence: e.gateEvidence(),
		NoActions: e.opts.QuestionOnly,
	}
	if n := len(l.log); n > 0 {
		req.LastStep = l.log[n-1]
	}
	ask := func() clickdriver.RoundPrediction { return clickdriver.PredictRound(ctx, e.r.cfg.DecisionsClient, req) }
	// A picture that the service has not seen yet costs about half a second whatever its size, and the next move is as
	// clear without it. Only a picture shows that the work is right, so nothing counts as finished without one.
	if l.claim != nil || len(scr.boxes) == 0 || scr.fromText {
		req.FrameJPEG = scr.frame
	}
	v := verdict{pick: pickPlanner, pred: ask()}
	if v.pred.Action == "done" && req.FrameJPEG == nil {
		text := v.pred
		req.FrameJPEG = scr.frame
		v.pred = ask()
		v.pred.LatencyMs += text.LatencyMs
		v.pred.InputTokens += text.InputTokens
		v.pred.Calls += text.Calls
	}
	v.picture = len(req.FrameJPEG) > 0
	return e.accept(ctx, sc, scr, v)
}

// accept is the one rule for what counts as sure, in every round.
func (e *TurnEngine) accept(ctx context.Context, sc *stepRunCtx, scr gateScreen, v verdict) verdict {
	l, p := &e.loop, v.pred
	doubt := func(why string) verdict {
		v.why = why
		if l.claim != nil {
			v.pick = pickDeep
		}
		return v
	}
	if p.Err != nil {
		return doubt("decision_error")
	}
	if p.Action == "done" {
		switch {
		case !v.picture || !e.shows(scr):
			return doubt("no_fresh_picture")
		case e.heldAnswer() == "" && (p.NeedsReplyP >= DecisionReplyMinProb || e.tl.ScriptsRefused > 0): // the user should hear what was left out
			return doubt("needs_answer")
		case 1-p.OpenP >= gateDoneMinProb:
			v.pick = pickDone
		case l.claim == nil && e.isDynamicScreen:
			v.why = "not_sure" // one picture does not show where a moving target will be; the planner has seen it move
		default:
			v.pick, v.why = pickDeep, "not_sure"
		}
		return v
	}
	if p.Action == "wait_stage" && p.KindProb >= gateMinKind {
		v.pick, v.why = pickDone, whyWaiting
		return v
	}
	if p.Action == "need_planner" || p.Action == "wait_stage" {
		return doubt("")
	}

	op, reject := GateDecision(DecisionGateInput{
		Manifest: scr.manifest, FrameID: scr.frameID, Prediction: p.ClickPrediction, TickItem: p.TickItem,
	})
	if op == nil {
		return doubt(reject)
	}
	if why := e.refuseMove(sc, scr, p, *op); why != "" {
		return doubt(why)
	}
	if op.Do == jscanvas.OpClick {
		t := time.Now()
		same := scr.fromText && e.sameFrame(scr)
		if !scr.fromText {
			same = sameControlStillThere(scr.boxes, e.r.collectDecisionPerception(ctx, e.opts.BrowserInspector).Boxes, p.PickedBoxID, op.X, op.Y)
		}
		v.rereadMs = msSince(t)
		if !same {
			return doubt("control_moved")
		}
	}
	v.op = op
	switch op.Do {
	case jscanvas.OpScroll:
		v.pick = pickScroll
	case jscanvas.OpRun:
		v.pick = pickStage
	default:
		v.pick = pickClick
	}
	return v
}

// refuseMove holds the conditions, besides GateDecision's, under which Decision may act without the planner.
func (e *TurnEngine) refuseMove(sc *stepRunCtx, scr gateScreen, p clickdriver.RoundPrediction, op jscanvas.DecisionCanvasOp) string {
	last, canvas := &e.loop.last, e.r.JSCanvas()
	click := op.Do == jscanvas.OpClick
	minConf, minKind := 0.0, gateMinKind
	if e.deepReasoning {
		minConf, minKind = gateDeepMinConf, gateDeepMinConf
	}
	switch {
	case last.stopped:
		return "last_move_failed"
	case last.moves >= gateMaxMoves:
		return "move_limit"
	case op.Do == jscanvas.OpScroll && last.scrolls >= gateMaxScrolls:
		return "scroll_limit"
	case last.moves == 0 && last.screenChange == browserStateNoChangeText:
		return "no_screen_change" // the planner's click may have missed, and only the planner knows what it wanted
	case p.FactsAtRisk:
		return "facts_unrecorded"
	case click && p.KindProb < minKind:
		return "kind_confidence"
	case click && p.ItemProb < gateMinItem:
		return "item_confidence"
	case click && !scr.fromText && p.ClearP < gateMinClear: // a text hit answers a plain "click X", which leaves no doubt what comes next
		return "unclear"
	case p.Confidence < minConf:
		return "deep_confidence"
	case p.RiskyProb >= gateMaxRisk:
		return "risky"
	case click && isTextInputRole(p.PickedRole):
		return "text_field" // the planner clicks a field and types in one step
	case click && canvas.ReservedForPlanner(op.Label, op.X, op.Y):
		return "reserved_stage"
	case click && last.clickedBefore(op, p.PickedBoxID, scr.boxes):
		return "just_clicked"
	case op.FrameID <= canvas.LastCommittedFrameID():
		return "stale_frame"
	case click && e.oldControls():
		return "old_controls"
	case isSessionPrivacyPaused(e.r.cfg.SessionContext):
		return "privacy"
	case e.r.cfg.Executor.HoldCount() > 0:
		return "held"
	case sc.hasUserEditEpoch && e.r.cfg.Executor.UserEditEpoch() != sc.startUserEditEpoch:
		return "user_edit"
	}
	return ""
}

// clickedBefore reports whether a click lands on a control that was clicked since the planner last looked. A second click
// unticks a checkbox or skips a page, and only the planner knows how often it wants to click "Next" or "+".
func (g *gateLast) clickedBefore(op jscanvas.DecisionCanvasOp, boxID string, boxes []clickdriver.Box) bool {
	var box clickdriver.Box
	if i := slices.IndexFunc(boxes, func(b clickdriver.Box) bool { return b.ID == boxID && b.Contains(op.X, op.Y, 1) }); i >= 0 {
		box = boxes[i]
	}
	if g.mayRepeat && !isToggleBox(box) {
		return false
	}
	return slices.ContainsFunc(g.clicks, func(c jscanvas.Click) bool {
		near := absInt(op.X-c.X) <= gateSameSpot && absInt(op.Y-c.Y) <= gateSameSpot
		if !near && (box.ID == "" || !box.Contains(c.X, c.Y, 0)) {
			return false
		}
		if c.Label == "" || strings.EqualFold(c.Label, strings.TrimSpace(op.Label)) {
			return true
		}
		// Another control took the place of the clicked one, unless the clicked one is still listed.
		return slices.ContainsFunc(boxes, func(b clickdriver.Box) bool { return strings.EqualFold(b.Label, c.Label) && b.Contains(c.X, c.Y, 0) })
	})
}

// sameControlStillThere reports whether the control picked from before is still at (x, y) and in the same state.
func sameControlStillThere(before, now []clickdriver.Box, id string, x, y int) bool {
	at := func(b clickdriver.Box) bool { return b.ID == id && b.Contains(x, y, 0) }
	i, j := slices.IndexFunc(before, at), slices.IndexFunc(now, at)
	if i < 0 || j < 0 {
		return false
	}
	a, b := before[i], now[j]
	return a.Label == b.Label && a.Role == b.Role && a.Selected == b.Selected && (a.Checked == nil) == (b.Checked == nil) &&
		(a.Checked == nil || *a.Checked == *b.Checked)
}

func isToggleBox(b clickdriver.Box) bool {
	switch strings.TrimPrefix(strings.ToLower(b.Role), "ax") {
	case "checkbox", "switch", "togglebutton", "menuitemcheckbox":
		return true
	}
	return b.Checked != nil
}

// plannerState tells Decision what the planner was doing, so that a move cannot jump ahead of its plan.
func (e *TurnEngine) plannerState() string {
	last := &e.loop.last
	lines := []string{"Its last actions: " + firstNonEmpty(strings.Join(last.planner.Steps, "; "), "none yet")}
	if d := strings.TrimPrefix(last.screenChange, "STATE DELTA: "); d != "" && last.moves == 0 {
		lines = append(lines, "Screen change after them: "+recorder.ScrubSecrets(d))
	}
	if c := e.r.PeekJSCanvas(); c != nil {
		if items := c.OpenChecklistItems(8, 480); len(items) > 0 {
			lines = append(lines, "Open checklist, in order: "+strings.Join(items, "; "))
		}
		if notes := c.Notes(4); len(notes) > 0 {
			lines = append(lines, "Facts it already wrote down: "+strings.Join(notes, "; "))
		}
	}
	return strings.Join(lines, "\n")
}

// gateEvidence is proof that the screenshot does not show: tool output and what the agent drew on top of the screen.
func (e *TurnEngine) gateEvidence() string {
	ev := e.tl.renderHostToolEvidenceBlock()
	if e.r.cfg.Overlays != nil {
		ev = strings.TrimSpace(ev + "\n" + formatActiveOverlays(e.r.cfg.Overlays.Snapshot()))
	}
	return ev
}

// spokenMeanwhile says whether the user spoke while Decision was asked about a stage. A hold means that the words are still being understood.
func (e *TurnEngine) spokenMeanwhile() bool {
	_ = e.r.cfg.Executor.WaitMutationHold(e.turnCtx)
	return e.r.hasPendingDirectives(e.myGen)
}

// applyMove runs an accepted move and turns its result into the next round. It returns nil when nothing ran.
func (e *TurnEngine) applyMove(sc *stepRunCtx, ev *gateEvent, d *draft) *stepOutcome {
	op, l := *ev.op, &e.loop
	sc.capturePreFrame(e.r)
	t := time.Now()
	var res jscanvas.BlockResult
	var err error
	var stop func(context.Context, []string) bool
	for _, st := range e.r.JSCanvas().PendingStages() {
		if op.Do == jscanvas.OpRun && st.SlotID == op.Slot.ID {
			stop = e.stopFor(nil, st.Seen, st.Code, st.Name)
		}
	}
	if op.Do == jscanvas.OpRun && e.r.refuseStage(e.turnCtx, e.scriptAsk(), op.Slot.ID) != "" {
		err = errors.New("unasked step")
	} else if op.Do == jscanvas.OpRun && e.spokenMeanwhile() {
		err = errors.New("new words")
	} else {
		res, err = e.r.JSCanvas().ApplyDecision(e.turnCtx, op, jscanvas.UncommentOpts{
			Producer: jscanvas.ProducerDecisions, CommitGate: e.opts.CommitGate, Goal: e.clean, EpisodeID: e.opts.EpisodeID, StopFor: stop,
		})
	}
	if err != nil && res.ActionsExecuted == 0 && !errors.Is(err, context.Canceled) {
		ev.verdict.op, ev.verdict.pick, ev.verdict.why = nil, pickPlanner, "not_applied: "+err.Error()
		if l.claim != nil {
			ev.verdict.pick = pickDeep
		}
		return nil
	}
	d.drop()
	execMs := msSince(t)
	ev.Moved = map[string]any{"moved": decisionOpKindName(op.Do), "x": op.X, "y": op.Y, "ok": res.OK, "status": string(res.Status), "exec_ms": execMs}
	e.emitTurnStart()

	name := map[jscanvas.OpKind]string{jscanvas.OpScroll: "decisions_scroll", jscanvas.OpRun: "decisions_uncomment:" + op.Slot.ID}[op.Do]
	fc := &genai.FunctionCall{Name: "run_js", Args: map[string]any{"title": firstNonEmpty(res.Title, name)}}
	sc.sl = newStepLedger()
	out, mutated, gated := formatJSBlockToolResponse(res, "")
	out, gated, _ = sc.sl.absorbJSBlockResult(res, out, mutated, gated, false, &e.tl, e.evaluateInfeasibleRefusal)
	if mutated {
		e.noteMutation(sc)
	}
	sc.sl.recordToolOutcome(fc, out, mutated, gated, toolOutcomeContext{
		Goal: e.clean, TurnCanceled: e.turnCtx.Err() != nil,
	}, &e.tl)
	e.tl.TotalToolCalls++
	e.tl.CalledTools = append(e.tl.CalledTools, firstNonEmpty(name, "decisions_click"))
	e.tl.TotalLLMMs += ev.pred.LatencyMs
	e.tl.TotalExecMs += execMs
	if mutated {
		e.tl.MutatingSteps++
	}
	e.steps = max(e.steps, sc.stepNum)
	e.recordMove(op, res, execMs)
	if op.Do == jscanvas.OpClick && op.Label != "" {
		res.Outline.Deeds = []jscanvas.Deed{{Kind: protocol.ActionClick, Label: op.Label}} // a text hit has no control to take a name from
	}
	if l.work.add(res) {
		l.objection = ""
	}
	l.waiting = l.waiting && res.ActionsExecuted == 0

	last := &l.last
	last.moves++
	last.clicks = append(last.clicks, res.Clicks...)
	last.mayRepeat = false
	if op.Do == jscanvas.OpScroll {
		last.scrolls++
	}
	noEffect := res.HasVisualNoChange && !res.VisualChanged && !res.AXChanged
	last.stopped = !res.OK || noEffect
	done := fmt.Sprintf("%s %q", decisionOpKindName(op.Do), firstNonEmpty(op.Label, op.Slot.ID))
	if !res.OK {
		done += " (failed: " + firstNonEmpty(res.Error, string(res.Status)) + ")"
	} else if noEffect {
		done += " (nothing changed)"
	}
	l.note("Decision move: " + done)

	if out, handled := e.checkTerminalStepFlags(sc); handled {
		l.endedBy = "stopped"
		e.emitGate(*ev, d, true)
		return &out
	}
	e.afterAction(sc, "move") // a stage may call done()
	frame := e.awaitFreshScreen(sc)
	e.showMove(sc, done, frame)
	e.tl.recordStepCompletion(&sc.sl, sc.step, e.steps, e.activeWorkspaceViewTag())
	e.emitGate(*ev, d, true)
	return &stepOutcome{action: stepActionContinue, rewindStep: true}
}

// tickItem ticks a checklist item that is visibly finished. That changes nothing on screen, so the round goes on.
func (e *TurnEngine) tickItem(ctx context.Context, scr gateScreen, v verdict) {
	if !v.pred.TickItem || scr.manifest.Item.ID == "" {
		return
	}
	if _, err := e.r.JSCanvas().ApplyDecision(ctx, jscanvas.DecisionCanvasOp{
		Epoch: scr.manifest.Epoch, FrameID: scr.frameID, Check: scr.manifest.Item, Do: jscanvas.OpNone,
	}, jscanvas.UncommentOpts{Producer: jscanvas.ProducerDecisions, Goal: e.clean, EpisodeID: e.opts.EpisodeID}); err == nil {
		e.loop.note("Checklist item #" + scr.manifest.Item.ID + " ticked: it is visibly finished")
	}
}

func (e *TurnEngine) recordMove(op jscanvas.DecisionCanvasOp, res jscanvas.BlockResult, execMs float64) {
	if e.r.cfg.SessionContext == nil {
		return
	}
	summary := firstNonEmpty(op.Label, res.Summary, res.Title)
	if op.Do == jscanvas.OpClick {
		summary = fmt.Sprintf("%q (%d,%d)", op.Label, op.X, op.Y)
	}
	action := ContextAction{
		Kind: decisionOpKindName(op.Do), Summary: summary, OK: res.OK, Status: string(res.Status),
		AXStateChanged: res.AXChanged, Error: res.Error, Source: oneGateSource, LatencyMs: execMs,
	}
	if res.VisualChanged || res.HasVisualNoChange {
		action.VisualChange = &res.VisualChanged
	}
	e.r.cfg.SessionContext.RecordAction(action)
}

// showMove puts the move, its frame and its controls where the next planner call looks for the last step.
func (e *TurnEngine) showMove(sc *stepRunCtx, done string, frame []byte) {
	note := "[FAST DECISION MOVE]: after your last step a faster model did one more: " + done + ". Do not repeat it; continue your plan from the current screen."
	if e.loop.last.stopped {
		note = "[FAST DECISION MOVE]: after your last step a faster model tried one more: " + done + ". Choose the next action yourself."
	}
	if len(frame) > 0 {
		e.lastPostActionFrame, e.prevPostFrameAt = frame, time.Now()
		note += " The last screenshot was taken after it."
	}
	e.contents = refreshTrailingFrame(e.contents, e.sentTurns, frame, note)
	if e.browserDiff != nil {
		_, _ = e.browserDiff.SnapshotAndDiff(e.turnCtx) // the planner's next step must not be credited with what this move changed
	}
	e.r.syncProvidersToSessionContext()
	if e.r.cfg.SessionContext != nil {
		if ax := e.r.cfg.SessionContext.Snapshot().AXControlsSummary; ax != "" && ax != e.lastAXSummary {
			e.showControls(ax)
			e.contents = refreshTrailingFrame(e.contents, e.sentTurns, nil, sessionContextUntrustedFence+"\nControls: "+ax)
		}
	}
}

// notePlannerScript keeps what a script did under the names of its controls, because Decision never sees what a #N meant.
func (e *TurnEngine) notePlannerScript(step int, res jscanvas.BlockResult) {
	if e.loop.work.add(res) {
		e.loop.objection = "" // it was about the screen before
	}
	if res.UsedBrowserTools && res.ActionsExecuted > 0 {
		e.r.JSCanvas().MarkActed() // an action through the page counts like one through the host
	}
	e.loop.waiting = res.UnresolvedWaitForChange || (e.loop.waiting && res.ActionsExecuted == 0)
	o, last := res.Outline, &e.loop.last
	last.planner.Steps = append(last.planner.Steps, o.Steps...)
	last.clicks = append(last.clicks, res.Clicks...)
	if len(o.Steps) > 0 || res.Title != "" {
		what := firstNonEmpty(strings.Join(o.Steps, "; "), "no screen action")
		if !res.OK {
			what += " (failed: " + truncateRunes(firstNonEmpty(res.Error, string(res.Status)), 80) + ")"
		}
		if len(o.Missed) > 0 {
			what += fmt.Sprintf(" (looked for \"%s\" and did not find them)", truncateRunes(recorder.ScrubSecrets(strings.Join(o.Missed, `", "`)), 160))
		}
		e.loop.note(fmt.Sprintf("Step %d %q: %s", step, truncateRunes(recorder.ScrubSecrets(res.Title), 60), what))
	}
}
