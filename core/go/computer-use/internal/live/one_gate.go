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
	"log"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/genai"

	"github.com/google/adk-recipes/core/go/computer-use/internal/jscanvas"
	"github.com/google/adk-recipes/core/go/computer-use/internal/recorder"
)

const (
	// gateDoneMinProb is how sure Decision must be that nothing is open or wrong before it may end a turn.
	gateDoneMinProb = 0.90
	// gateMaxDeepChecks stops a screen that never looks the same twice from being checked forever.
	gateMaxDeepChecks = 4
)

// What Decision can pick in a round.
const (
	pickClick   = "click"
	pickScroll  = "scroll"
	pickStage   = "stage"
	pickPlanner = "planner"
	pickDeep    = "deep" // the planner looks for mistakes with a short fresh prompt

	oneGateSource = "one_gate" // of Decision's moves in the session context
	notChecked    = "Not checked yet: "
	pickDone      = "done"
	whyWaiting    = "waiting_on_stage" // the planner armed a stage, and the stage watcher does the rest
)

// gateLoop is what one turn remembers between rounds: fresh screen -> Decision -> do it -> fresh screen.
type gateLoop struct {
	round   int
	trigger string     // what led to this round: start, script, text, move, words or check
	claim   *gateClaim // the planner says it is finished
	stuck   bool       // the last actions did nothing, so the next draft is the deep check

	last      gateLast
	log       []string // earlier actions with the names of their controls, for Decision
	checked   []screenLook
	listAfter time.Time // a control list must be newer than this to click from it
	freshMs   float64   // how long the last action's result took to show
	fresh     string    // how that wait ended
	endedBy   string
	heldSay   heldSpeech

	work       work   // for the user when nobody wrote an answer
	objection  string // what the last deep check found wrong; new words start over
	objections int    // how often it found something
	leftFacts  bool   // the first move left a screen with facts that the task needs
	risky      bool   // Decision called a step risky, so the strong model writes it
	asks       bool   // the user wants to be told something
	waiting    bool   // for a change that has not come
}

// gateClaim is "I am done", which counts only after Decision or the deep check agrees.
type gateClaim struct {
	answer string // what the user would be told
}

// gateLast is the planner's last script and the Decision moves made since.
type gateLast struct {
	planner      jscanvas.ActionOutline
	screenChange string // state delta of that script; empty when nothing measured it
	clicks       []jscanvas.Click
	mayRepeat    bool // that script failed or changed nothing, so clicking the same target again can be right
	moves        int
	scrolls      int
	stopped      bool // the last move failed or had no effect
}

// screenLook identifies a screen that was already checked. It is exact, because a saved form can differ from the wrong
// one by a few pixels.
type screenLook struct {
	goal  int64
	dom   string
	frame uint64
	shell int    // changes made by shell commands leave the screen as it is
	drawn uint64 // so does what the agent draws on top of it
}

func (l *gateLoop) mayDeepCheck(look screenLook) bool {
	return len(l.checked) < gateMaxDeepChecks && !slices.Contains(l.checked, look)
}

// draft is a planner call that runs while Decision judges the screen. Its gate holds back everything it wants to do.
type draft struct {
	deep     bool
	tokens   int32       // prompt size, when the call does not report it
	answered atomic.Bool // the API sent something
	gate     *TurnCommitGate
	cancel   context.CancelFunc
	done     chan struct{}
	res      plannerStreamResult
	err      error
}

type draftCall struct {
	model    string
	contents []*genai.Content
	cfg      *genai.GenerateContentConfig
	dual     plannerDualFireOpts
}

type sendDraft func(ctx context.Context, c draftCall) (plannerStreamResult, error)

func (e *TurnEngine) startDraft(ctx context.Context, sc *stepRunCtx, send sendDraft, scr gateScreen, deep bool) *draft {
	call := draftCall{model: e.modelName, contents: e.contents, cfg: e.genCfg}
	if deep {
		call = e.deepCheckCall(scr)
	} else {
		call.dual = e.buildDualFireOpts(sc)
		e.sentTurns = len(e.contents)
	}
	d := &draft{deep: deep, gate: NewTurnCommitGate(), done: make(chan struct{}), tokens: e.lastPromptTok}
	if deep || d.tokens == 0 {
		d.tokens = estimatePromptTokens(call)
	}
	sc.sl, sc.requestedModel, sc.gate, sc.answered = newStepLedger(), call.model, d.gate, &d.answered
	sc.textStarted.Store(false)
	ctx, d.cancel = context.WithCancel(ctx)
	go func() {
		defer close(d.done)
		d.res, d.err = send(ctx, call)
	}()
	return d
}

// drop cancels the draft and waits until it no longer touches the turn.
func (d *draft) drop() {
	if d == nil {
		return
	}
	d.gate.Reject("decision_took_the_round")
	d.cancel()
	<-d.done
}

// release lets the draft act and waits for it.
func (d *draft) release() {
	d.gate.Approve()
	<-d.done
	d.cancel()
}

// race runs one round. The planner drafts while Decision judges the screen; nothing the draft wrote counts before Decision
// has answered. A nil outcome means that the draft was let through and its step still has to be finished.
func (e *TurnEngine) race(ctx context.Context, sc *stepRunCtx, send sendDraft) (plannerStreamResult, error, *stepOutcome) {
	l := &e.loop
	if l.claim != nil {
		if by := e.outsideTheLoop(); by != "" {
			return plannerStreamResult{}, nil, e.endTurn(sc, by, by, "")
		}
	}
	l.round++
	start := time.Now()
	seen := e.r.JSCanvas().MarkScreen()
	sc.seenScreen = &seen
	if l.claim != nil {
		e.awaitPicture(ctx)
	}
	scr := e.readScreen(ctx, sc)
	l.work.look(scr.boxes)
	claim := l.claim
	deep := (claim != nil || l.stuck) && e.shows(scr) && l.mayDeepCheck(scr.look)
	var d *draft
	if e.opts.CommitGate != nil && l.round == 1 {
		var out *stepOutcome
		if d, out = e.raceTheWords(ctx, sc, send, scr, start); out != nil {
			return plannerStreamResult{}, nil, out
		}
	}
	v, known := e.startVerdict(ctx, sc, scr)
	if d == nil && v.op == nil && (claim == nil || deep) {
		d = e.startDraft(ctx, sc, send, scr, deep)
	}
	if l.round == 1 && len(scr.boxes) == 0 {
		if hits := e.textHits(ctx); len(hits) > 0 {
			scr.boxes, scr.fromText, known = hits, true, false
		}
	}
	if !known {
		sc.judging.Store(true)
		v = e.decide(ctx, sc, scr)
		sc.judging.Store(false)
	}
	if v.pred.Err == nil {
		l.asks = e.opts.QuestionOnly || v.pred.NeedsReplyP >= DecisionReplyMinProb
	}
	ev := gateEvent{Round: l.round, Trigger: l.trigger, Claimed: claim != nil, verdict: v, JudgedMs: msSince(start), FreshMs: l.freshMs, Fresh: l.fresh}
	if at := sc.draftReady.Load(); at > 0 {
		ev.DraftWaitedMs = msSince(time.Unix(0, at))
	}

	// New words change the goal and a private screen stops the turn, so neither this verdict nor this draft counts any more.
	if ctx.Err() != nil || e.r.hasPendingDirectives(e.myGen) || isSessionPrivacyPaused(e.r.cfg.SessionContext) {
		d.drop()
		ev.Pick, ev.Why = "none", "interrupted"
		e.emitGate(ev, d, true)
		return e.interruptedRound(sc, d)
	}

	if v.op != nil {
		if out := e.applyMove(sc, &ev, d); out != nil {
			return plannerStreamResult{}, nil, out
		}
		v = ev.verdict // nothing ran, so the planner goes on
	}
	if d == nil && claim == nil && v.pick != pickDone { // it was not started because a move was expected
		d = e.startDraft(ctx, sc, send, scr, false)
	}
	switch {
	case v.pick == pickDone:
		l.waiting = l.waiting || v.why == whyWaiting
		d.drop()
		e.emitGate(ev, d, true)
		return plannerStreamResult{}, nil, e.endTurn(sc, "decision", "decision_done", firstNonEmpty(e.heldAnswer(), e.whatWasDone()))
	case d == nil:
		// The planner says that it is finished, and there is no further deep check: this screen had one, or the cap is reached.
		ev.Pick, ev.Why = pickPlanner, "already_checked"
		e.emitGate(ev, nil, false)
		if !e.shows(scr) {
			return plannerStreamResult{}, nil, e.endUnsure(sc, "unchecked", "no_picture")
		}
		return plannerStreamResult{}, nil, e.endUnsure(sc, "planner_after_check", "planner_after_check")
	case v.pick == pickDeep && !d.deep && e.shows(scr) && l.mayDeepCheck(scr.look):
		d.drop()
		e.emitGate(ev, d, true)
		d = e.startDraft(ctx, sc, send, scr, true)
	case !d.deep && v.risky() && e.fastModelRuns():
		// The fast model clicks where the strong one asks the user first.
		d.drop()
		e.emitGate(ev, d, true)
		l.risky = true
		e.applyPreStepEscalations(sc.step)
		e.configureStepGenCfg(sc)
		d = e.startDraft(ctx, sc, send, scr, false)
	default:
		ev.Pick = pickPlanner
		if d.deep {
			ev.Pick = pickDeep
		}
		e.emitGate(ev, d, false)
	}

	e.tickItem(ctx, scr, v)
	if d.deep {
		l.checked = append(l.checked, scr.look)
	}
	l.last = gateLast{} // the planner acts now
	d.release()
	if d.deep {
		return e.finishDeepCheck(sc, d)
	}
	return d.res, d.err, nil
}

// raceTheWords is the start of a turn that began beside the check on the user's words. The planner drafts, and nothing else
// happens until that check wants the turn. An outcome means that it does not.
func (e *TurnEngine) raceTheWords(ctx context.Context, sc *stepRunCtx, send sendDraft, scr gateScreen, start time.Time) (*draft, *stepOutcome) {
	var d *draft
	gate := e.opts.CommitGate
	if !gate.Approved() && !gate.Rejected() {
		d = e.startDraft(ctx, sc, send, scr, false)
	}
	err := e.awaitCommit(ctx)
	if err == nil {
		e.emitTurnStart()
		return d, nil
	}
	if d != nil {
		d.drop()
		e.emitGate(gateEvent{Round: e.loop.round, Trigger: e.loop.trigger, Pick: "none", Why: firstNonEmpty(gate.Reason(), "canceled"), JudgedMs: msSince(start)}, d, true)
	}
	if gate.Rejected() {
		err = nil
	}
	return nil, &stepOutcome{action: stepActionReturn, res: TurnResult{Cancelled: true}, err: err}
}

// interruptedRound repeats the round after new words; a stop or a deadline is left to the step's usual handling.
func (e *TurnEngine) interruptedRound(sc *stepRunCtx, d *draft) (plannerStreamResult, error, *stepOutcome) {
	if e.turnCtx.Err() != nil {
		err := e.turnCtx.Err()
		if d != nil && d.err != nil {
			err = d.err
		}
		return plannerStreamResult{}, err, nil
	}
	sc.sl = newStepLedger()
	if dirs := e.r.drainPendingDirectives(e.myGen); len(dirs) > 0 {
		e.takeWords(dirs)
	}
	return plannerStreamResult{}, nil, &stepOutcome{action: stepActionContinue, rewindStep: true}
}

// takeWords folds new words into the goal. What was claimed or checked belonged to the old goal.
func (e *TurnEngine) takeWords(dirs []TurnDirective) {
	if len(dirs) > 0 {
		e.absorbLiveDirectivesIntoContents(dirs)
	}
	// An answer to the old words is still an answer, and the user has not seen it yet. But nobody has judged it.
	if e.loop.claim == nil {
		e.r.tellHeld(&e.loop.heldSay)
	} else if texts := e.loop.heldSay.take(); len(texts) > 0 {
		e.r.showSpeech(notChecked + strings.Join(texts, " "))
	} else if a := e.loop.claim.answer; a != "" {
		e.r.showSpeech(notChecked + a)
	}
	e.loop.trigger, e.loop.claim, e.loop.stuck, e.loop.objection = "words", nil, false, ""
	e.tl.FinalText = ""
	e.loop.work.start(e.r.PeekJSCanvas())
}

// claimDone records that the planner says it is finished. The next round decides whether that is true.
func (e *TurnEngine) claimDone(trigger string) stepOutcome {
	e.loop.trigger, e.loop.claim = trigger, &gateClaim{answer: strings.TrimSpace(e.tl.FinalText)}
	e.tl.FinalText = "" // it must not reach the user before it is accepted
	return stepOutcome{action: stepActionContinue}
}

// endTurn is the only way a turn of this loop ends as finished.
func (e *TurnEngine) endTurn(sc *stepRunCtx, by, exitPath, answer string) *stepOutcome {
	if e.isTurnCancelled() {
		return &stepOutcome{action: stepActionReturn, res: e.buildCancelledResult(firstNonEmpty(e.lastStepModel, e.modelName)), err: e.turnCtx.Err()}
	}
	if dirs := e.r.finishTurnAcceptingAppend(e.myGen); len(dirs) > 0 {
		e.takeWords(dirs)
		return &stepOutcome{action: stepActionContinue, rewindStep: true}
	}
	e.emitTurnStart()
	if e.tl.FinalText = firstNonEmpty(answer, e.heldAnswer()); e.tl.FinalText == "" && !e.opts.Autonomous { // a watch that saw nothing new stays silent
		e.tl.FinalText = "Done."
	}
	if e.loop.heldSay.drop() {
		e.r.showSpeech(e.tl.FinalText)
	}
	e.steps = max(e.steps, sc.stepNum)
	e.loop.endedBy, e.tl.ExitPath, e.tl.CompletedNormally = by, exitPath, true
	log.Printf("[adk-computer-use] one_gate round=%d turn ended by %s", e.loop.round, by)
	return &stepOutcome{action: stepActionBreak}
}

// endUnsure ends a turn whose result nobody could confirm. The user hears what is known and what speaks against it, and the turn
// does not count as finished.
func (e *TurnEngine) endUnsure(sc *stepRunCtx, by, exitPath string) *stepOutcome {
	why := "I could not check whether that is right and complete."
	switch o := e.loop.objection; {
	case o != "" && e.heldAnswer() != "":
		why = "But the last check disagrees: " + o
	case o != "":
		why = "The last check found something open: " + o
	case e.heldAnswer() == "":
		why = "I could not check whether this is done."
	}
	out := e.endTurn(sc, by, exitPath, strings.TrimSpace(e.heldAnswer()+" "+why))
	if out.action == stepActionBreak {
		e.tl.CompletedNormally, e.tl.StoppedAbnormally = false, true
	}
	return out
}

// afterAction takes the place of the old exit checks: it only notes whether the script or stage claims that the task is finished.
func (e *TurnEngine) afterAction(sc *stepRunCtx, trigger string) {
	l := &e.loop
	l.trigger, l.claim = trigger, nil
	if !sc.sl.StepDeclaredDone {
		e.r.tellHeld(&l.heldSay) // said along the way, not an answer
		e.tl.FinalText = ""
		return
	}
	e.claimDone(trigger)
}

// unjudged names why no picture can show what was done, so that nobody judges this turn and the planner's word has to do.
func (e *TurnEngine) unjudged() string {
	switch {
	case e.pointOnly:
		return "point_only" // pointing and drawing are not part of the captured screen
	case e.isDryRun():
		return "dry_run" // nothing changes on screen
	case e.clean == "":
		return "audio_only" // the request is a recording that only the planner hears
	}
	return ""
}

// outsideTheLoop is unjudged, or a plan whose rest happens later, in the stage watcher.
func (e *TurnEngine) outsideTheLoop() string {
	if c := e.r.PeekJSCanvas(); e.unjudged() == "" && c != nil {
		if mode, _, _ := jscanvas.ParsePlanWatchSpec(c.ActivePlanHeader()); mode != "" {
			return "standing_watch"
		}
	}
	return e.unjudged()
}

// rescueStuck asks once for a deep check instead of giving up on a screen that does not react.
func (e *TurnEngine) rescueStuck() {
	if e.totalRecoveryRescues != 0 || e.unjudged() != "" {
		return
	}
	e.totalRecoveryRescues++
	e.loop.stuck = true
	e.noVisualChangeStreak, e.repeatBatchStrikes = 0, 0
	e.repGuard.Reset()
}

func (l *gateLoop) note(entry string) {
	l.log = append(l.log, entry)
	if extra := len(l.log) - plannerMaxRecentStepHistory; extra > 0 {
		l.log = l.log[extra:]
	}
}

// gateEvent is one "gate" line of the session recording.
type gateEvent struct {
	verdict
	Round         int
	Trigger       string
	Pick          string // overrides the verdict's pick
	Why           string
	Claimed       bool
	JudgedMs      float64
	FreshMs       float64
	Fresh         string
	DraftWaitedMs float64 // how long the draft was ready before Decision had answered
	Moved         map[string]any
}

func (e *TurnEngine) emitGate(ev gateEvent, d *draft, canceled bool) {
	p := ev.verdict.pred
	detail := map[string]any{
		"round": ev.Round, "trigger": ev.Trigger, "claimed": ev.Claimed, "step": e.steps,
		"pick": firstNonEmpty(ev.Pick, ev.verdict.pick), "why": firstNonEmpty(ev.Why, ev.verdict.why),
		"conf": p.Confidence, "wrong_or_open": p.OpenP, "risky": p.RiskyProb, "target": recorder.ScrubSecrets(p.PickedLabel),
		"latency_ms": p.LatencyMs, "judged_ms": ev.JudgedMs, "prompt_tok": p.InputTokens, "detail": p.RawDetail,
		"fresh_wait_ms": ev.FreshMs, "fresh": ev.Fresh, "draft_waited_ms": ev.DraftWaitedMs, "reread_ms": ev.verdict.rereadMs,
		"deep": d != nil && d.deep, "draft_canceled": d != nil && canceled,
		"calls": p.Calls, "picture": ev.verdict.picture, "from_start": ev.verdict.fromStart,
	}
	if d != nil && canceled {
		// The API bills a canceled stream only once it has sent something (https://aistudio.google.com/docs/billing).
		tok, measured, answered := d.tokens, false, d.answered.Load()
		if u := d.res.Usage; u != nil && u.PromptTokenCount > 0 {
			tok, measured, answered = u.PromptTokenCount, true, true
		} else if answered {
			e.r.emitUsage(e.modelName, &genai.GenerateContentResponseUsageMetadata{PromptTokenCount: tok, TotalTokenCount: tok})
		}
		// The recorder redacts keys with "token".
		detail["canceled_tok"], detail["canceled_tok_measured"], detail["canceled_after_answer"] = tok, measured, answered
	}
	for k, x := range ev.Moved {
		detail[k] = x
	}
	log.Printf("[adk-computer-use] one_gate round=%d trigger=%s claimed=%v pick=%v why=%v lat=%.0fms calls=%d picture=%v from_start=%v fresh=%.0fms(%s) canceled=%v | %s",
		ev.Round, ev.Trigger, ev.Claimed, detail["pick"], detail["why"], p.LatencyMs, p.Calls, ev.verdict.picture, ev.verdict.fromStart, ev.FreshMs, ev.Fresh, detail["draft_canceled"], p.RawDetail)
	e.r.emitDebugEvent("gate", detail, nil, e.r.latestFrameID())
}

func msSince(t time.Time) float64 { return float64(time.Since(t).Microseconds()) / 1000 }

// estimatePromptTokens is a rough size for calls that were canceled before they reported one.
func estimatePromptTokens(c draftCall) int32 {
	text, images := 0, 0
	count := func(parts []*genai.Part) {
		for _, p := range parts {
			text += len(p.Text)
			if p.InlineData != nil {
				images++
			}
			if p.FunctionCall != nil {
				text += len(argString(p.FunctionCall.Args, "code"))
			}
		}
	}
	for _, content := range c.contents {
		count(content.Parts)
	}
	if s := c.cfg.SystemInstruction; s != nil {
		count(s.Parts)
	}
	return int32(text/4 + 1100*images)
}

// heldSpeech keeps what a script says until it is clear whether that is an answer or a remark along the way.
type heldSpeech struct {
	mu    sync.Mutex
	texts []string
}

func (h *heldSpeech) add(text string) {
	h.mu.Lock()
	h.texts = append(h.texts, text)
	h.mu.Unlock()
}

func (h *heldSpeech) take() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	t := h.texts
	h.texts = nil
	return t
}

func (h *heldSpeech) drop() bool { return len(h.take()) > 0 }

// speechHold is set while a turn of this loop runs.
type speechHold = atomic.Pointer[heldSpeech]

// tellHeld shows what was held back and reports whether there was anything.
func (r *Planner) tellHeld(h *heldSpeech) bool {
	texts := h.take()
	for _, s := range texts {
		r.showSpeech(s)
	}
	return len(texts) > 0
}

func (r *Planner) showSpeech(text string) {
	if text = strings.TrimSpace(text); text == "" || r.cfg.Overlays == nil {
		return
	}
	r.cfg.Overlays.ShowText(text, "#ffffff", "rgba(15, 23, 42, 0.92)", r.bannerOverlayTTL())
	if r.cfg.OnOverlayChanged != nil {
		r.cfg.OnOverlayChanged()
	}
}
