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
	"iter"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/genai"

	"github.com/google/adk-recipes/core/go/computer-use/internal/actions"
	"github.com/google/adk-recipes/core/go/computer-use/internal/decisions"
	"github.com/google/adk-recipes/core/go/computer-use/internal/decisions/clickdriver"
	"github.com/google/adk-recipes/core/go/computer-use/internal/desktop"
	"github.com/google/adk-recipes/core/go/computer-use/internal/host/cdp"
	"github.com/google/adk-recipes/core/go/computer-use/internal/jscanvas"
	"github.com/google/adk-recipes/core/go/computer-use/internal/overlays"
	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/core/go/computer-use/internal/safety"
)

type turnTestRig struct {
	planner *Planner
	bridge  *fakePlannerBridge
	insp    *r2SnapInspector
	mb      *FrameMailbox
	sc      *SessionContext
	calls   *atomic.Int32 // Decision checks, without the question before a script

	onScript func(text string) map[string]any // answers that question; nil allows every script
}

func newTurnTestRig(
	t *testing.T,
	decFn func(call int, reqQuestions map[string]any, reqText string) map[string]any,
) *turnTestRig {
	t.Helper()
	t.Setenv("ADK_COMPUTER_USE_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_PLANNER_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_COMPLEX_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_START_COMPLEX", "")
	t.Setenv("ADK_COMPUTER_USE_FLASH_LITE_MIDDLE", "")

	mb := NewFrameMailbox()
	_, _ = mb.Update(1, 320, 200, makeTestJPEG(t, 320, 200, 1))
	sc := NewSessionContext()
	desk := desktop.NewState()
	ov := overlays.NewStore()
	insp := &r2SnapInspector{}

	var calls atomic.Int32
	rig := &turnTestRig{insp: insp, mb: mb, sc: sc, calls: &calls}
	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Input []struct {
				Text string `json:"text"`
			} `json:"input"`
			Questions map[string]any `json:"questions"`
		}
		if json.NewDecoder(r.Body).Decode(&body) != nil {
			return // the turn was canceled while the request was on its way
		}
		var txt strings.Builder
		for _, b := range body.Input {
			txt.WriteString(b.Text)
		}
		ans := map[string]any{"unasked": map[string]any{"noul": 0.01}}
		if _, script := body.Questions["unasked"]; !script {
			ans = decFn(int(calls.Add(1)), body.Questions, txt.String())
		} else if rig.onScript != nil {
			ans = rig.onScript(txt.String())
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"answers": ans})
	}))
	t.Cleanup(decSrv.Close)

	bridge := &fakePlannerBridge{}
	bridge.onRequestFrame = func() {
		cur := mb.Latest()
		nextID := int64(2)
		if cur != nil {
			nextID = cur.FrameID + 1
		}
		_, _ = mb.Update(nextID, 320, 200, makeTestJPEG(t, 320, 200, int(nextID)))
	}
	exec := actions.NewExecutor(actions.Config{
		Bridge:       bridge,
		Safety:       safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		DedupeWindow: time.Nanosecond,
	})
	p := NewPlanner(Config{
		Mailbox:         mb,
		HostBridge:      bridge,
		Executor:        exec,
		Desktop:         desk,
		Overlays:        ov,
		SessionContext:  sc,
		DecisionsClient: decisions.NewClient(decisions.Config{APIKey: "test-key", Endpoint: decSrv.URL}),
	})
	p.skipSettleDelayInTest = true
	t.Cleanup(p.CloseJSCanvas)

	rig.planner, rig.bridge = p, bridge
	return rig
}

// freshFrames sends the same picture again as a new one when the host has none from after the last action.
type freshFrames struct {
	actions.HostBridge
	p *Planner
}

func (b freshFrames) RequestFrame(ctx context.Context) error {
	err := b.HostBridge.RequestFrame(ctx)
	if f := b.p.cfg.Mailbox.Latest(); f != nil && f.FrameID <= b.p.PeekJSCanvas().LastCommittedFrameID() {
		_, _ = b.p.cfg.Mailbox.Update(f.FrameID+1, f.Width, f.Height, f.JPEG)
	}
	return err
}

// checksPass is for tests about something else than the end of a turn: there is a picture of every result, and the deep check
// finds nothing wrong.
func checksPass(p *Planner) *Planner {
	if p.cfg.Mailbox != nil {
		if p.cfg.HostBridge == nil {
			p.cfg.HostBridge = &fakePlannerBridge{}
		}
		p.cfg.HostBridge = freshFrames{p.cfg.HostBridge, p}
	}
	return deepCheckPasses(p)
}

// deepCheckPasses is the same for tests that send their own frames.
func deepCheckPasses(p *Planner) *Planner {
	pass := func(cfg *genai.GenerateContentConfig) *genai.GenerateContentResponse {
		if cfg == nil || cfg.SystemInstruction == nil || !strings.HasPrefix(cfg.SystemInstruction.Parts[0].Text, "You are the last check") {
			return nil
		}
		return &genai.GenerateContentResponse{Candidates: []*genai.Candidate{{Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{ogText(deepCheckOK)}}}}}
	}
	if next := p.generateFn; next != nil {
		p.generateFn = func(ctx context.Context, model string, contents []*genai.Content, cfg *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			if ok := pass(cfg); ok != nil {
				return ok, nil
			}
			return next(ctx, model, contents, cfg)
		}
	}
	type stream = iter.Seq2[*genai.GenerateContentResponse, error]
	one := func(ok *genai.GenerateContentResponse) stream {
		return func(yield func(*genai.GenerateContentResponse, error) bool) { yield(ok, nil) }
	}
	if next := p.generateStreamFn; next != nil {
		p.generateStreamFn = func(ctx context.Context, model string, contents []*genai.Content, cfg *genai.GenerateContentConfig) stream {
			if ok := pass(cfg); ok != nil {
				return one(ok)
			}
			return next(ctx, model, contents, cfg)
		}
	}
	if next := p.generateStreamLaneFn; next != nil {
		p.generateStreamLaneFn = func(ctx context.Context, lane int, model string, contents []*genai.Content, cfg *genai.GenerateContentConfig) stream {
			if ok := pass(cfg); ok != nil {
				return one(ok)
			}
			return next(ctx, lane, model, contents, cfg)
		}
	}
	return p
}

// ogTurn runs one turn of the one-gate loop on a page with six buttons at x=100, 300, 500, ... and y=100.
// decide answers the n-th Decision check, plan the n-th planner call and deep the n-th deep check.
type ogTurn struct {
	goal   string
	opts   TurnOptions
	labels []string
	fast   bool // start with the fast model
	decide func(r *ogRun, n int) map[string]any
	// picture answers instead of decide when a check that said "finished" without a picture is asked again with one.
	picture func(r *ogRun, n int) map[string]any
	plan    func(ctx context.Context, r *ogRun, n int) (*genai.Part, error)
	deep    func(ctx context.Context, r *ogRun, n int) (*genai.Part, error)
	onSend  func(r *ogRun, n int)
	setup   func(*ogRun)
}

type ogCmd struct {
	kind protocol.ActionKind
	x, y int
}

type ogRun struct {
	*turnTestRig
	TurnResult
	err    error
	ctx    context.Context
	cancel context.CancelFunc

	mu        sync.Mutex
	cmds      []ogCmd
	asked     []string // Decision requests, without the repeats that add a picture
	answer    map[string]any
	pictures  int
	plans     []string // text of the last user turn of every planner call
	models    []string // the model of each planner call
	deeps     []string // deep check requests
	said      []string // what reached the user
	events    []map[string]any
	end       map[string]any
	usage     int32
	still     atomic.Bool  // the screen no longer reacts to actions
	tint      atomic.Int32 // a change too small for the perceptual hash
	wantFrame atomic.Bool  // for hosts that send a frame only when asked again
}

func ogAns(kind string, p, open float64, kv ...any) map[string]any {
	noul := func(p float64) map[string]any { return map[string]any{"noul": p} }
	out := map[string]any{
		"kind":          map[string]any{"choice": kind, "probabilities": map[string]float64{kind: p}},
		"open_or_wrong": noul(open), "is_risky": noul(0.02), "needs_verbal_answer": noul(0.02),
		"one_clear": noul(0.95), "must_record": noul(0.05), "loses_facts": noul(0.05),
	}
	for i := 0; i < len(kv); i += 2 {
		v := kv[i+1]
		if p, ok := v.(float64); ok {
			v = noul(p)
		}
		out[kv[i].(string)] = v
	}
	return out
}

func isFinished(a map[string]any) bool {
	kind, _ := a["kind"].(map[string]any)
	return kind["choice"] == "finished"
}

func ogClick(item int, kv ...any) map[string]any {
	id := fmt.Sprintf("%02x", item)
	return ogAns("click", 0.95, 0.99, append([]any{"item", map[string]any{"choice": id, "probabilities": map[string]float64{id: 0.97}}}, kv...)...)
}

func ogPlan() map[string]any      { return ogAns("type_or_drag", 0.9, 0.99) }
func ogDone() map[string]any      { return ogAns("finished", 0.97, 0.04) }
func ogUnsure() map[string]any    { return ogAns("finished", 0.80, 0.40) }
func ogButton(i int) ogCmd        { return ogCmd{protocol.ActionClick, 100 + 200*i, 100} }
func ogAt(x, y int) ogCmd         { return ogCmd{protocol.ActionClick, x, y} }
func ogText(s string) *genai.Part { return genai.NewPartFromText(s) }

func ogJS(code string) *genai.Part {
	return &genai.Part{FunctionCall: &genai.FunctionCall{Name: "run_js", Args: map[string]any{"code": code, "title": "Work on it"}}}
}

func ogBlock(ctx context.Context) (*genai.Part, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(10 * time.Second):
		return ogText("this call was never canceled"), nil
	}
}

func (d ogTurn) run(t *testing.T) *ogRun {
	t.Helper()
	r := &ogRun{}
	r.ctx, r.cancel = context.WithCancel(context.Background())
	t.Cleanup(r.cancel)
	r.turnTestRig = newTurnTestRig(t, func(_ int, qs map[string]any, text string) map[string]any {
		if _, ok := qs["open_or_wrong"]; !ok {
			t.Errorf("a check outside the loop ran: %v\n%s", qs, text)
			return map[string]any{}
		}
		r.mu.Lock()
		if n := len(r.asked); n > 0 && r.asked[n-1] == text && isFinished(r.answer) { // the same question once more, now with a picture
			defer r.mu.Unlock()
			r.pictures++
			if d.picture != nil {
				return d.picture(r, n)
			}
			return r.answer
		}
		r.asked = append(r.asked, text)
		n := len(r.asked)
		r.mu.Unlock()
		a := d.decide(r, n)
		r.mu.Lock()
		r.answer = a
		r.mu.Unlock()
		return a
	})
	labels := d.labels
	if labels == nil {
		labels = []string{"One", "Two", "Three", "Four", "Five", "Six"}
	}
	setDOM := func(hash string) {
		r.insp.set(func(s *r2SnapInspector) {
			s.snap = cdp.DecisionDOMSnapshot{Items: r2ButtonItems(labels...), DOMHash: hash, CanScrollDown: true}
			for i, label := range labels {
				if strings.HasSuffix(label, "field") {
					s.snap.Items[i].Role = "textbox"
				}
			}
		})
	}
	setDOM("dom-0")
	var screen atomic.Int32 // only an action changes the picture
	r.bridge.onRequestFrame = func() {
		n := int(screen.Load())
		_, _ = r.mb.Update(r.mb.Latest().FrameID+1, 320, 200, makeDistinctTestJPEG(t, (30*n)%120, uint8(40*n+int(r.tint.Load())), 90, 160))
	}
	r.bridge.onRequestFrame()
	r.planner.cfg.Executor = actions.NewExecutor(actions.Config{
		Bridge:       r.bridge,
		Safety:       safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		DedupeWindow: time.Nanosecond,
		FrameSnapshot: func() actions.FrameInfo {
			f := r.mb.Latest()
			return actions.FrameInfo{FrameID: f.FrameID, Width: f.Width, Height: f.Height, JPEG: f.JPEG, Decoded: f.Decoded}
		},
	})
	r.bridge.onSend = func(cmd protocol.ActionCommand) {
		r.mb.BeginAction()
		defer r.mb.EndAction()
		x, _ := anyToInt(cmd.Args["x"])
		y, _ := anyToInt(cmd.Args["y"])
		r.mu.Lock()
		r.cmds = append(r.cmds, ogCmd{cmd.Kind, x, y})
		n := len(r.cmds)
		r.mu.Unlock()
		if d.onSend != nil {
			d.onSend(r, n)
		}
		if !r.still.Load() {
			screen.Store(int32(n))
			setDOM(fmt.Sprintf("dom-%d", n))
		}
		r.bridge.onRequestFrame()
	}
	r.planner.cfg.OnUsage = func(_ string, u *genai.GenerateContentResponseUsageMetadata) {
		atomic.AddInt32(&r.usage, u.PromptTokenCount)
	}
	r.planner.cfg.OnTranscript = func(_ string, text string, _ bool) {
		r.mu.Lock()
		r.said = append(r.said, text)
		r.mu.Unlock()
	}
	r.planner.cfg.OnDebugEvent = func(kind string, detail map[string]any, _ []byte, _ int64) {
		r.mu.Lock()
		defer r.mu.Unlock()
		switch kind {
		case "gate":
			r.events = append(r.events, detail)
		case "planner_end":
			r.end = detail
		}
	}
	r.planner.generateFn = func(ctx context.Context, model string, contents []*genai.Content, cfg *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
		var text strings.Builder
		for _, p := range contents[len(contents)-1].Parts {
			text.WriteString(p.Text)
			if p.FunctionResponse != nil {
				fmt.Fprint(&text, p.FunctionResponse.Response)
			}
		}
		var sys strings.Builder
		for _, p := range cfg.SystemInstruction.Parts {
			sys.WriteString(p.Text)
		}
		var part *genai.Part
		var err error
		if strings.HasPrefix(sys.String(), "You are the last check") {
			r.mu.Lock()
			r.deeps = append(r.deeps, sys.String()+"\n"+text.String())
			n := len(r.deeps)
			r.mu.Unlock()
			want := genai.ThinkingLevelLow
			if strings.Contains(sys.String(), "runShell") {
				want = genai.ThinkingLevelMedium
			}
			if lvl := cfg.ThinkingConfig.ThinkingLevel; lvl != want || len(contents) != 1 {
				t.Errorf("deep check: thinking %s, %d contents; want %s and a fresh prompt", lvl, len(contents), want)
			}
			if d.deep == nil {
				t.Error("unexpected deep check")
				return nil, context.Canceled
			}
			part, err = d.deep(ctx, r, n)
		} else {
			r.mu.Lock()
			r.plans, r.models = append(r.plans, text.String()), append(r.models, model)
			n := len(r.plans)
			r.mu.Unlock()
			part, err = d.plan(ctx, r, n)
		}
		if err != nil {
			return nil, err
		}
		return &genai.GenerateContentResponse{
			UsageMetadata: &genai.GenerateContentResponseUsageMetadata{PromptTokenCount: 1000},
			Candidates:    []*genai.Candidate{{Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{part}}}},
		}, nil
	}
	if d.setup != nil {
		d.setup(r)
	}
	opts := d.opts
	opts.StartComplex, opts.BrowserInspector = !d.fast, r.insp
	goal := d.goal
	if goal == "" {
		goal = "Set up the project board"
	}
	r.TurnResult, r.err = r.planner.RunTurnWithOptions(r.ctx, goal, opts)
	return r
}

// wait blocks until cond holds, looked at under the lock.
func (r *ogRun) wait(ctx context.Context, cond func() bool) {
	for ctx.Err() == nil {
		r.mu.Lock()
		ok := cond()
		r.mu.Unlock()
		if ok {
			return
		}
		time.Sleep(200 * time.Microsecond)
	}
}

func (r *ogRun) picks() string {
	out := make([]string, len(r.events))
	for i, ev := range r.events {
		out[i] = fmt.Sprint(ev["trigger"], ":", ev["pick"])
	}
	return strings.Join(out, " ")
}

func (r *ogRun) want(t *testing.T, picks, endedBy string, cmds ...ogCmd) {
	t.Helper()
	if r.err != nil {
		t.Fatalf("turn: %v", r.err)
	}
	if got := r.picks(); got != picks {
		t.Errorf("rounds = %q\n  want   %q\nevents %v", got, picks, r.events)
	}
	if fmt.Sprint(r.cmds) != fmt.Sprint(cmds) {
		t.Errorf("commands = %v, want %v", r.cmds, cmds)
	}
	if by := fmt.Sprint(r.end["ended_by"]); by != endedBy {
		t.Errorf("ended by %s, want %s", by, endedBy)
	}
	if t.Failed() {
		t.FailNow()
	}
}

// The whole loop: the planner writes a script, Decision makes the next move, the planner finishes, Decision ends the turn.
func TestOneGateLoop(t *testing.T) {
	r := ogTurn{
		decide: func(_ *ogRun, n int) map[string]any {
			return []map[string]any{ogPlan(), ogClick(1), ogPlan(), ogDone()}[n-1]
		},
		plan: func(ctx context.Context, _ *ogRun, n int) (*genai.Part, error) {
			switch n {
			case 1:
				return ogJS("// PLAN: Set up the board\n// [ ] Open the panel\n// [ ] Press Two\nawait click(700, 700);"), nil
			case 2:
				return ogBlock(ctx) // Decision takes this round
			}
			return ogJS("await click(400, 400);\ndone(\"The board is ready.\");"), nil
		},
		deep: func(ctx context.Context, _ *ogRun, _ int) (*genai.Part, error) { return ogBlock(ctx) },
	}.run(t)
	r.want(t, "start:planner script:click move:planner script:done", "decision", ogAt(700, 700), ogButton(1), ogAt(400, 400))
	if r.Text != "The board is ready." || r.ExitPath != "decision_done" || !r.CompletedNormally || r.Steps != 3 {
		t.Fatalf("result = %+v", r.TurnResult)
	}
	if fmt.Sprint(r.said) != "[The board is ready.]" {
		t.Fatalf("the user was told %q", r.said)
	}
	if len(r.deeps) != 1 || r.events[3]["draft_canceled"] != true || r.events[3]["canceled_tok"].(int32) <= 0 || r.events[3]["deep"] != true {
		t.Fatalf("the deep check must be drafted beside the last round and dropped: %d drafts, %v", len(r.deeps), r.events[3])
	}
	if !strings.Contains(r.plans[2], "[FAST DECISION MOVE]") || !strings.Contains(r.plans[2], `click "Two"`) {
		t.Fatalf("the planner does not know about the move: %s", r.plans[2])
	}
	for i, want := range []string{
		"Its last actions: none yet",
		"Its last actions: click x=700,y=700\nOpen checklist, in order: #a0 Open the panel; #a1 Press Two",
		`Just executed: Decision move: click "Two"`,
		"Assistant said: \"The board is ready.\"\nThe planner says the task is finished.",
	} {
		if !strings.Contains(r.asked[i], want) {
			t.Errorf("check %d is missing %q:\n%s", i+1, want, r.asked[i])
		}
	}
	// The two used planner calls report 1000 each. The canceled ones had sent nothing yet, so they cost nothing.
	if got := atomic.LoadInt32(&r.usage); got != 2000 || r.events[1]["canceled_after_answer"] != false || r.events[1]["canceled_tok_measured"] != false {
		t.Fatalf("reported prompt tokens = %d, want 2000; event %v", got, r.events[1])
	}
}

// The check on the user's words is round 1. The loop asks again only when that check saw another screen.
func TestOneGateStartsFromTheCheckOnTheWords(t *testing.T) {
	two := clickdriver.ClickPrediction{
		Action: "click", X: 300, Y: 100, Confidence: 0.95, KindProb: 0.95, ItemProb: 0.97, ClearP: 0.9, RiskyProb: 0.02,
		PickedBoxID: "#b1", PickedLabel: "Two", PickedRole: "button", Calls: 1, LatencyMs: 150,
	}
	with := func(f func(*clickdriver.ClickPrediction)) clickdriver.ClickPrediction { p := two; f(&p); return p }
	for name, tc := range map[string]struct {
		start    clickdriver.ClickPrediction
		screen   string
		question bool
		picks    string
		why      string
		asked    int // checks inside the loop
		plans    int // planner calls
		cmds     []ogCmd
	}{
		"sure click needs no draft": {two, "dom-0", false, "start:click move:done", "", 1, 1, []ogCmd{ogButton(1)}},
		"other screen by now":       {two, "dom-old", false, "start:done", "", 1, 1, nil},
		"the check saw no screen":   {two, "", false, "start:done", "", 1, 1, nil},
		"unclear": {
			with(func(p *clickdriver.ClickPrediction) { p.ClearP = 0.4 }), "dom-0", false, "start:planner script:done", "unclear", 1, 1, []ogCmd{ogAt(700, 700)},
		},
		"risky": {
			with(func(p *clickdriver.ClickPrediction) { p.RiskyProb = 0.2 }), "dom-0", false, "start:planner script:done", "risky", 1, 1, []ogCmd{ogAt(700, 700)},
		},
		"needs the planner": {
			clickdriver.ClickPrediction{Action: "need_planner", Confidence: 0.9}, "dom-0", false, "start:planner script:done", "", 1, 1, []ogCmd{ogAt(700, 700)},
		},
		"looks finished already": {
			clickdriver.ClickPrediction{Action: "done", Confidence: 0.99}, "dom-0", false, "start:planner script:done", "no_picture", 1, 1, []ogCmd{ogAt(700, 700)},
		},
		"question": {two, "dom-0", true, "start:planner script:done", "needs_answer", 1, 2, []ogCmd{ogAt(700, 700)}},
	} {
		t.Run(name, func(t *testing.T) {
			r := ogTurn{
				opts:   TurnOptions{PrecomputedDecision: &tc.start, StartScreen: tc.screen, QuestionOnly: tc.question},
				decide: func(*ogRun, int) map[string]any { return ogDone() },
				plan: func(ctx context.Context, _ *ogRun, _ int) (*genai.Part, error) {
					if strings.HasPrefix(tc.picks, "start:planner") {
						return ogJS("await click(700, 700);\ndone(\"All set.\");"), nil
					}
					return ogBlock(ctx)
				},
				deep: func(ctx context.Context, _ *ogRun, _ int) (*genai.Part, error) { return ogBlock(ctx) },
			}.run(t)
			r.want(t, tc.picks, "decision", tc.cmds...)
			fromStart := strings.Contains(tc.picks, " ")
			if len(r.asked) != tc.asked || len(r.plans) != tc.plans || r.events[0]["from_start"] != fromStart || r.events[0]["why"] != tc.why {
				t.Fatalf("%d checks, %d planner calls, first round %v", len(r.asked), len(r.plans), r.events[0])
			}
			if fromStart && (r.events[0]["calls"] != 0 || r.events[0]["draft_canceled"] != false) {
				t.Fatalf("round 1 asked or canceled something: %v", r.events[0])
			}
		})
	}
}

type ogFinder struct {
	hits  []TextCandidate
	asked atomic.Int32
}

func (*ogFinder) LocateText(context.Context, string) (int, int, bool) { return 0, 0, false }
func (f *ogFinder) LocateTextCandidates(_ context.Context, query string) (int, int, bool, []TextCandidate) {
	f.asked.Add(1)
	if len(f.hits) == 1 {
		return f.hits[0].X, f.hits[0].Y, true, nil
	}
	return 0, 0, false, f.hits
}

// On a screen without a control list Decision picks from the places where the host reads the words.
func TestOneGateFindsTheTextOnAScreenWithoutControls(t *testing.T) {
	three := []TextCandidate{{X: 900, Y: 200, Text: "Edit"}, {X: 900, Y: 400, Text: "Edit"}, {X: 900, Y: 600, Text: "Edit"}}
	need := &clickdriver.ClickPrediction{Action: "need_planner", Confidence: 0.6}
	for name, tc := range map[string]struct {
		goal   string
		hits   []TextCandidate
		labels []string
		start  *clickdriver.ClickPrediction // the check on the words, which saw no controls either
		moved  bool                         // the screen changes while Decision judges
		cmds   []ogCmd
		looked int32
	}{
		"one of three":          {"Click the Edit button in the Billing row", three, []string{}, nil, false, []ogCmd{ogAt(900, 400)}, 1},
		"after the words check": {"Click the Edit button in the Billing row", three, []string{}, need, false, []ogCmd{ogAt(900, 400)}, 1},
		"another screen by now": {"Click the Edit button in the Billing row", three, []string{}, nil, true, []ogCmd{ogAt(700, 700)}, 1},
		"nothing found":         {"Click the Edit button in the Billing row", nil, []string{}, nil, false, []ogCmd{ogAt(700, 700)}, 1},
		"not a plain click":     {"Rename the file and save it", three, []string{}, nil, false, []ogCmd{ogAt(700, 700)}, 0},
		"has a control list":    {"Click the Edit button in the Billing row", three, []string{"Zero", "Edit"}, nil, false, []ogCmd{ogButton(1)}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			finder := &ogFinder{hits: tc.hits}
			opts := TurnOptions{PrecomputedDecision: tc.start}
			if tc.start != nil {
				opts.StartScreen = ScreenKey("dom-0", nil)
			}
			r := ogTurn{
				goal: tc.goal, labels: tc.labels, opts: opts,
				setup: func(r *ogRun) { r.planner.cfg.TextLocater = finder },
				decide: func(r *ogRun, n int) map[string]any {
					if n > 1 {
						return ogDone()
					}
					if tc.moved {
						r.tint.Store(9)
						r.bridge.onRequestFrame()
					}
					switch {
					case len(tc.labels) > 0:
						return ogClick(1)
					case len(tc.hits) == 0 || tc.looked == 0:
						return ogPlan()
					}
					return ogClick(1, "one_clear", 0.6)
				},
				plan: func(ctx context.Context, r *ogRun, _ int) (*genai.Part, error) {
					if tc.cmds[0] != ogAt(700, 700) {
						return ogBlock(ctx)
					}
					return ogJS("await click(700, 700);\ndone(\"Clicked.\");"), nil
				},
				deep: func(ctx context.Context, _ *ogRun, _ int) (*genai.Part, error) { return ogBlock(ctx) },
			}.run(t)
			if fmt.Sprint(r.cmds) != fmt.Sprint(tc.cmds) || r.end["ended_by"] != "decision" || finder.asked.Load() != tc.looked {
				t.Fatalf("did %v, ended by %v, looked %d times\n%v", r.cmds, r.end["ended_by"], finder.asked.Load(), r.events)
			}
		})
	}
}

// The first move may leave a screen with facts that the task needs. Only the strong model may go on from there.
func TestOneGateFirstMoveThatLeavesFacts(t *testing.T) {
	for name, tc := range map[string]struct {
		facts float64
		want  string
	}{
		"facts left behind": {0.95, DefaultComplexModel},
		"nothing to miss":   {0.10, FlashLiteMiddleModel},
	} {
		t.Run(name, func(t *testing.T) {
			r := ogTurn{
				fast: true,
				opts: TurnOptions{StartScreen: "dom-0", PrecomputedDecision: &clickdriver.ClickPrediction{
					Action: "click", X: 300, Y: 100, Confidence: 0.95, KindProb: 0.95, ItemProb: 0.97, ClearP: 0.9, FactsP: tc.facts,
					PickedBoxID: "#b1", PickedLabel: "Two", PickedRole: "button",
				}},
				decide: func(_ *ogRun, n int) map[string]any { return []map[string]any{ogPlan(), ogDone()}[n-1] },
				plan: func(context.Context, *ogRun, int) (*genai.Part, error) {
					return ogJS("await click(400, 400);\ndone(\"All set.\");"), nil
				},
				deep: func(ctx context.Context, _ *ogRun, _ int) (*genai.Part, error) { return ogBlock(ctx) },
			}.run(t)
			r.want(t, "start:click move:planner script:done", "decision", ogButton(1), ogAt(400, 400))
			if fmt.Sprint(r.models) != "["+tc.want+"]" {
				t.Fatalf("planner models = %v, want %s", r.models, tc.want)
			}
		})
	}
}

// The strong model writes every step that Decision calls risky, in the first round and in later ones. The fast one ticked "I am
// not a robot" where the strong one asks the user.
func TestOneGateRiskyStepGoesToTheStrongModel(t *testing.T) {
	const fast, strong = FlashLiteMiddleModel, DefaultComplexModel
	robot := func(risk float64) *clickdriver.ClickPrediction {
		return &clickdriver.ClickPrediction{
			Action: "click", X: 300, Y: 100, Confidence: 0.89, KindProb: 0.89, ItemProb: 0.97, ClearP: 0.9, RiskyProb: risk,
			PickedBoxID: "#b1", PickedLabel: "Verify you are human", PickedRole: "checkbox",
		}
	}
	ask := ogJS("await ask(\"Please pass the check yourself.\");")
	for name, tc := range map[string]struct {
		start  *clickdriver.ClickPrediction
		rounds []map[string]any
		models []string
		drops  int // drafts of the fast model that were not used
	}{
		"check on the words": {robot(0.95), nil, []string{strong}, 0},
		"small risk":         {robot(0.15), nil, []string{fast}, 0},
		"first round":        {nil, []map[string]any{ogClick(1, "is_risky", 0.95)}, []string{fast, strong}, 1},
		"later round":        {nil, []map[string]any{ogPlan(), ogClick(1, "is_risky", 0.5)}, []string{fast, fast, strong}, 1},
		"not a click":        {nil, []map[string]any{ogAns("type_or_drag", 0.9, 0.99, "is_risky", 0.8)}, []string{fast, strong}, 1},
	} {
		t.Run(name, func(t *testing.T) {
			r := ogTurn{
				fast:   true,
				labels: []string{"One", "Verify you are human"},
				opts:   TurnOptions{PrecomputedDecision: tc.start, StartScreen: "dom-0"},
				decide: func(_ *ogRun, n int) map[string]any { return tc.rounds[n-1] },
				plan: func(_ context.Context, r *ogRun, n int) (*genai.Part, error) {
					if n == len(tc.models) {
						return ask, nil
					}
					return ogJS("await click(700, 700);"), nil
				},
			}.run(t)
			dropped := 0
			for _, ev := range r.events {
				if ev["draft_canceled"] == true {
					dropped++
				}
			}
			if fmt.Sprint(r.models) != fmt.Sprint(tc.models) || dropped != tc.drops || r.end["ask_user"] != true {
				t.Fatalf("models %v, %d drafts dropped, result %+v\nevents %v", r.models, dropped, r.TurnResult, r.events)
			}
			if clicks := len(tc.models) - 1 - tc.drops; len(r.cmds) != clicks {
				t.Fatalf("a dropped draft acted: %v", r.cmds)
			}
		})
	}
}

// Decision chooses the next move without a picture. It may only call the work finished after it has seen one.
func TestOneGateFinishedNeedsAPicture(t *testing.T) {
	for name, tc := range map[string]struct {
		second map[string]any // the answer with a picture
		picks  string
		ended  string
		cmds   []ogCmd
	}{
		"agrees":             {ogDone(), "start:done", "decision", nil},
		"sees an open part":  {ogClick(2), "start:click move:done", "decision", []ogCmd{ogButton(2)}},
		"is not so sure now": {ogUnsure(), "start:deep", "deep_check", nil},
	} {
		t.Run(name, func(t *testing.T) {
			r := ogTurn{
				decide: func(*ogRun, int) map[string]any { return ogDone() },
				picture: func(_ *ogRun, n int) map[string]any {
					if n == 1 {
						return tc.second
					}
					return ogDone()
				},
				plan: func(ctx context.Context, _ *ogRun, _ int) (*genai.Part, error) { return ogBlock(ctx) },
				deep: func(context.Context, *ogRun, int) (*genai.Part, error) { return ogText("no mistake found"), nil },
			}.run(t)
			r.want(t, tc.picks, tc.ended, tc.cmds...)
			if r.pictures != len(r.events) || r.events[0]["picture"] != true || r.events[0]["calls"] != 2 {
				t.Fatalf("%d pictures, events %v", r.pictures, r.events)
			}
		})
	}
}

// Without a picture from after the last action nobody can say that the work is right.
func TestOneGateFinishedNeedsAPictureOfTheResult(t *testing.T) {
	for name, tc := range map[string]struct {
		setup func(r *ogRun)
		ended string
		picks string
	}{
		"no picture at all": {func(r *ogRun) { r.planner.cfg.Mailbox = &FrameMailbox{} }, "unchecked", "start:planner script:planner"},
		"only an old one":   {func(r *ogRun) { r.bridge.onRequestFrame = func() {} }, "unchecked", "start:planner script:planner"},
		"new one on request": {func(r *ogRun) {
			frame := r.bridge.onRequestFrame
			r.bridge.onRequestFrame = func() {
				if len(r.cmds) == 0 || r.wantFrame.Load() {
					frame()
				}
				r.wantFrame.Store(len(r.cmds) > 0)
			}
		}, "decision", "start:planner script:done"},
	} {
		t.Run(name, func(t *testing.T) {
			r := ogTurn{
				setup:  tc.setup,
				decide: func(_ *ogRun, n int) map[string]any { return []map[string]any{ogPlan(), ogDone()}[n-1] },
				plan: func(context.Context, *ogRun, int) (*genai.Part, error) {
					return ogJS("await click(700, 700);\ndone(\"All set.\");"), nil
				},
				deep: func(ctx context.Context, _ *ogRun, _ int) (*genai.Part, error) { return ogBlock(ctx) },
			}.run(t)
			if r.picks() != tc.picks || r.end["ended_by"] != tc.ended || r.CompletedNormally != (tc.ended == "decision") {
				t.Fatalf("rounds %q ended by %v completed=%v said %q\n%v", r.picks(), r.end["ended_by"], r.CompletedNormally, r.said, r.events)
			}
		})
	}
}

// The planner is much faster than Decision. Nothing it wrote may run or count before Decision has answered.
func TestOneGateHoldsTheDraft(t *testing.T) {
	for name, answer := range map[string]*genai.Part{
		"script":     ogJS("await click(400, 400);"),
		"done":       ogJS("await click(400, 400);\ndone(\"Wrong claim.\");"),
		"text":       ogText("Wrong claim."),
		"infeasible": ogJS("await infeasible(\"Wrong claim.\");"),
	} {
		t.Run(name, func(t *testing.T) {
			r := ogTurn{
				decide: func(r *ogRun, n int) map[string]any {
					if n == 1 {
						r.wait(r.ctx, func() bool { return len(r.plans) == 1 })
						time.Sleep(60 * time.Millisecond) // the draft is complete by now
						r.mu.Lock()
						defer r.mu.Unlock()
						if len(r.cmds) != 0 || len(r.said) != 0 {
							t.Errorf("the draft already acted: %v %v", r.cmds, r.said)
						}
						return ogClick(2)
					}
					return ogDone()
				},
				plan: func(ctx context.Context, _ *ogRun, n int) (*genai.Part, error) {
					if n == 1 {
						return answer, nil
					}
					return ogBlock(ctx)
				},
			}.run(t)
			r.want(t, "start:click move:done", "decision", ogButton(2))
			if r.Text != `Done: clicked "Three".` || r.Infeasible {
				t.Fatalf("result = %+v", r.TurnResult)
			}
		})
	}
}

// A planner that says it is finished never ends the turn by itself.
func TestOneGateDeepCheck(t *testing.T) {
	claimBy := map[string]*genai.Part{
		"script": ogJS("await click(700, 700);\ndone(\"All set.\");"),
		"text":   ogText("All set."),
	}
	for name, claim := range claimBy {
		cmds := map[string][]ogCmd{"script": {ogAt(700, 700)}, "text": nil}[name]
		t.Run(name+"/nothing wrong", func(t *testing.T) {
			var toldBefore atomic.Int32
			r := ogTurn{
				decide: func(r *ogRun, n int) map[string]any {
					if n == 1 {
						return ogPlan()
					}
					r.wait(r.ctx, func() bool { return len(r.deeps) == 1 }) // drafted while Decision still judges
					return ogUnsure()
				},
				plan: func(context.Context, *ogRun, int) (*genai.Part, error) { return claim, nil },
				deep: func(_ context.Context, r *ogRun, _ int) (*genai.Part, error) {
					r.mu.Lock()
					toldBefore.Store(int32(len(r.said)))
					r.mu.Unlock()
					return ogText("No mistake found."), nil
				},
			}.run(t)
			r.want(t, "start:planner "+name+":deep", "deep_check", cmds...)
			if r.Text != "All set." || fmt.Sprint(r.said) != "[All set.]" || toldBefore.Load() != 0 || len(r.plans) != 1 {
				t.Fatalf("text=%q said=%v before the check=%d planner calls=%d", r.Text, r.said, toldBefore.Load(), len(r.plans))
			}
			for _, want := range []string{"GOAL: Set up the project board", "- Two (button) at 300,100", "The answer the user would get: All set.", "draw({kind:"} {
				if !strings.Contains(r.deeps[0], want) {
					t.Errorf("deep check is missing %q:\n%s", want, r.deeps[0])
				}
			}
		})
		t.Run(name+"/fixes what it finds", func(t *testing.T) {
			r := ogTurn{
				decide: func(_ *ogRun, n int) map[string]any {
					return []map[string]any{ogPlan(), ogUnsure(), ogPlan(), ogDone()}[n-1]
				},
				plan: func(ctx context.Context, _ *ogRun, n int) (*genai.Part, error) {
					if n == 1 {
						return claim, nil
					}
					return ogText("Now it is ready."), nil
				},
				deep: func(ctx context.Context, _ *ogRun, n int) (*genai.Part, error) {
					if n == 1 {
						return ogJS("await click(500, 500);"), nil
					}
					return ogBlock(ctx)
				},
			}.run(t)
			r.want(t, "start:planner "+name+":deep script:planner text:done", "decision", append(cmds, ogAt(500, 500))...)
			if r.Text != "Now it is ready." || fmt.Sprint(r.said) != "[Now it is ready.]" {
				t.Fatalf("text=%q said=%v", r.Text, r.said)
			}
		})
	}
}

// A script that does not find a control goes on with a guess and still says done. The picture alone does not show that.
func TestOneGateJudgesHearWhatAScriptDidNotFind(t *testing.T) {
	r := ogTurn{
		setup: func(r *ogRun) {
			r.planner.cfg.Desktop.ApplyControlsSnapshot("Settings", numbered(desktop.Control{Label: "Name", Role: "button", X: 700, Y: 100}), nil, "", "")
		},
		decide: func(_ *ogRun, n int) map[string]any { return []map[string]any{ogPlan(), ogUnsure()}[n-1] },
		plan: func(context.Context, *ogRun, int) (*genai.Part, error) {
			return ogJS(`await find("Name"); const e = await find("Expiry") || await find("Save"); await click(700, 700); done("All set.");`), nil
		},
		deep: func(context.Context, *ogRun, int) (*genai.Part, error) { return ogText("no mistake found"), nil },
	}.run(t)
	const want = `(looked for "Expiry", "Save" and did not find them)`
	if !strings.Contains(r.asked[1], want) || !strings.Contains(r.deeps[0], want) {
		t.Fatalf("Decision saw\n%s\nthe deep check saw\n%s", r.asked[1], r.deeps[0])
	}
}

// Only "no mistake found" and nothing beside it is a yes, and a fix that the check itself ran is judged like any other step.
func TestOneGateDeepCheckIsReadStrictly(t *testing.T) {
	for name, tc := range map[string]struct {
		deep  *genai.Part
		shell bool
		picks string
		ended string
		text  string
	}{
		"yes for one item only": {
			ogText("Item 1: no mistake found. Item 2: the amount is 50, but it must be 500."), false,
			"start:planner text:deep check:done", "decision", "Done.",
		},
		"a better answer": {ogJS("done(\"It is 500.\");"), false, "start:planner text:deep", "deep_check", "It is 500."},
		"a fix that found nothing to click": {
			ogJS("const b = await find(\"Submit order\");\nif (b) await click(b);\ndone(\"Submitted.\");"), false,
			"start:planner text:deep script:done", "decision", "Submitted.",
		},
		"a fix in the shell": {
			ogJS("await runShell(\"cp /tmp/a /tmp/b\");\ndone(\"Copied.\");"), true, "start:planner text:deep script:done", "decision", "Copied.",
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := ogTurn{
				opts: TurnOptions{EnableRunShell: tc.shell},
				setup: func(r *ogRun) {
					if tc.shell {
						r.planner.cfg.Executor = actions.NewExecutor(actions.Config{
							Bridge: ogShellBridge{r.bridge}, Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
						})
					}
				},
				decide: func(_ *ogRun, n int) map[string]any { return []map[string]any{ogPlan(), ogUnsure(), ogDone()}[n-1] },
				plan: func(_ context.Context, _ *ogRun, n int) (*genai.Part, error) {
					return ogText([]string{"All set.", "Fixed."}[min(n, 2)-1]), nil
				},
				deep: func(ctx context.Context, _ *ogRun, n int) (*genai.Part, error) {
					if n > 1 {
						return ogBlock(ctx)
					}
					return tc.deep, nil
				},
			}.run(t)
			if r.picks() != tc.picks || r.end["ended_by"] != tc.ended || r.Text != tc.text {
				t.Fatalf("rounds %q ended by %v, text %q", r.picks(), r.end["ended_by"], r.Text)
			}
		})
	}
}

// A deep check that did not finish is not a yes. The user hears the result and that nobody could check it.
func TestOneGateUnfinishedDeepCheckIsNotAYes(t *testing.T) {
	brokenAfter := func(r *ogRun) { // the stream breaks after the text
		gen := r.planner.generateFn
		r.planner.generateStreamFn = func(ctx context.Context, m string, c []*genai.Content, cfg *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
			return func(yield func(*genai.GenerateContentResponse, error) bool) {
				resp, err := gen(ctx, m, c, cfg)
				if yield(resp, err) && err == nil && strings.HasPrefix(cfg.SystemInstruction.Parts[0].Text, "You are the last check") {
					yield(nil, errors.New("stream reset by peer"))
				}
			}
		}
	}
	for name, tc := range map[string]struct {
		setup func(*ogRun)
		deep  func(context.Context) (*genai.Part, error)
		calls int // deep checks
	}{
		"turn limit": {func(r *ogRun) { r.planner.turnTimeoutOverride = 700 * time.Millisecond }, ogBlock, 1},
		"error":      {nil, func(context.Context) (*genai.Part, error) { return nil, errors.New("503 unavailable") }, 1},
		"empty":      {nil, func(context.Context) (*genai.Part, error) { return ogText(""), nil }, 1},
		"broken yes": {brokenAfter, func(context.Context) (*genai.Part, error) { return ogText("no mistake found"), nil }, 1},
		"no picture": {func(r *ogRun) { r.planner.cfg.Mailbox = &FrameMailbox{} }, ogBlock, 0},
	} {
		t.Run(name, func(t *testing.T) {
			r := ogTurn{
				setup:  tc.setup,
				decide: func(*ogRun, int) map[string]any { return ogPlan() },
				plan: func(context.Context, *ogRun, int) (*genai.Part, error) {
					return ogJS("await click(700, 700);\ndone(\"All set.\");"), nil
				},
				deep: func(ctx context.Context, _ *ogRun, _ int) (*genai.Part, error) { return tc.deep(ctx) },
			}.run(t)
			if r.CompletedNormally || !strings.HasPrefix(r.Text, "All set. I could not check") || len(r.said) == 0 || r.said[len(r.said)-1] != r.Text {
				t.Fatalf("completed=%v text=%q said=%q", r.CompletedNormally, r.Text, r.said)
			}
			if (len(r.deeps) > 0) != (tc.calls > 0) || r.end["ended_by"] != "unchecked" {
				t.Fatalf("%d deep checks, ended by %v", len(r.deeps), r.end["ended_by"])
			}
		})
	}

	// The turn limit cuts the check off in the middle of an objection.
	cut := ogTurn{
		setup: func(r *ogRun) {
			r.planner.turnTimeoutOverride = 700 * time.Millisecond
			gen := r.planner.generateFn
			r.planner.generateStreamFn = func(ctx context.Context, m string, c []*genai.Content, cfg *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
				return func(yield func(*genai.GenerateContentResponse, error) bool) {
					resp, err := gen(ctx, m, c, cfg)
					if yield(resp, err) && err == nil && strings.HasPrefix(cfg.SystemInstruction.Parts[0].Text, "You are the last check") {
						<-ctx.Done()
						yield(nil, ctx.Err())
					}
				}
			}
		},
		decide: func(*ogRun, int) map[string]any { return ogPlan() },
		plan: func(context.Context, *ogRun, int) (*genai.Part, error) {
			return ogJS("await click(700, 700);\ndone(\"All set.\");"), nil
		},
		deep: func(context.Context, *ogRun, int) (*genai.Part, error) { return ogText("The amount is 50 but"), nil },
	}.run(t)
	if cut.CompletedNormally || !strings.HasPrefix(cut.Text, "All set. But the last check disagrees: The amount is 50 but") {
		t.Fatalf("completed=%v text=%q", cut.CompletedNormally, cut.Text)
	}

	// What the check wrote before the stream broke is an objection like any other.
	r := ogTurn{
		setup: brokenAfter,
		decide: func(_ *ogRun, n int) map[string]any {
			if n > 2 {
				return ogDone()
			}
			return ogPlan()
		},
		plan: func(ctx context.Context, r *ogRun, n int) (*genai.Part, error) {
			if n == 1 {
				return ogJS("await click(700, 700);\ndone(\"All set.\");"), nil
			}
			return ogBlock(ctx)
		},
		deep: func(context.Context, *ogRun, int) (*genai.Part, error) {
			return ogText("The amount is 50 but the user asked for 500."), nil
		},
	}.run(t)
	r.want(t, "start:planner script:deep check:done", "decision", ogAt(700, 700))
	if len(r.plans) != 2 || !strings.Contains(r.plans[1], "asked for 500") {
		t.Fatalf("the planner did not hear the objection: %q", r.plans)
	}
}

// Neither the stall guard nor the repeat guard may end a turn on a claim that nobody has judged.
func TestOneGateGuardsLeaveClaimsAlone(t *testing.T) {
	for k := 3; k <= 6; k++ {
		for _, same := range []bool{false, true} {
			t.Run(fmt.Sprintf("claim in step %d, same click %v", k, same), func(t *testing.T) {
				r := ogTurn{
					setup:  func(r *ogRun) { r.still.Store(true) }, // no click has any effect
					decide: func(*ogRun, int) map[string]any { return ogPlan() },
					plan: func(_ context.Context, _ *ogRun, n int) (*genai.Part, error) {
						x := 700
						if !same {
							x = 100 + 77*n
						}
						code := fmt.Sprintf("await click(%d, 700);", x)
						if n >= k {
							code += "\ndone(\"All set.\");"
						}
						return ogJS(code), nil
					},
					deep: func(context.Context, *ogRun, int) (*genai.Part, error) { return ogText("The amount is wrong."), nil },
				}.run(t)
				if r.CompletedNormally && strings.HasPrefix(r.Text, "All set.") {
					t.Fatalf("ended by %v as finished: %q\nrounds %s", r.end["ended_by"], r.Text, r.picks())
				}
			})
		}
	}
}

// The planner's word ends a turn only when the last deep check found nothing wrong. Otherwise the user hears the objection.
func TestOneGateStandingObjection(t *testing.T) {
	for name, tc := range map[string]struct {
		plan  func(n int) *genai.Part
		deep  func(n int) *genai.Part
		text  string
		calls int
	}{
		"planner insists": {
			func(int) *genai.Part { return ogText("All set.") },
			func(int) *genai.Part { return ogText("The amount is 50 but the user asked for 500.") },
			"All set. But the last check disagrees: The amount is 50 but the user asked for 500.", 1,
		},
		"no checks left": {
			func(n int) *genai.Part {
				return ogJS(fmt.Sprintf("await click(%d, 700);\ndone(\"All set.\");", 100+100*n))
			},
			func(n int) *genai.Part { return ogText(fmt.Sprintf("Part %d is still wrong.", n)) },
			"All set. I could not check whether that is right and complete.", gateMaxDeepChecks, // the planner acted once more after the last one
		},
		"a fix without effect": {
			func(int) *genai.Part { return ogText("All set.") },
			func(int) *genai.Part { return ogJS("await waitForChange(1);") },
			"All set. But the last check disagrees: it still tried to correct something (Work on it).", 1,
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := ogTurn{
				decide: func(*ogRun, int) map[string]any { return ogPlan() },
				plan:   func(_ context.Context, _ *ogRun, n int) (*genai.Part, error) { return tc.plan(n), nil },
				deep:   func(_ context.Context, _ *ogRun, n int) (*genai.Part, error) { return tc.deep(n), nil },
			}.run(t)
			if r.CompletedNormally || r.Text != tc.text || len(r.deeps) != tc.calls || r.end["ended_by"] != "planner_after_check" {
				t.Fatalf("completed=%v text=%q deep checks=%d ended by %v", r.CompletedNormally, r.Text, len(r.deeps), r.end["ended_by"])
			}
		})
	}
}

// The deep check runs at most once per screen. A planner that insists on an unchanged screen ends the turn.
func TestOneGateDeepCheckOncePerScreen(t *testing.T) {
	for name, tc := range map[string]struct {
		tint    int32 // what the fix changes on the screen
		picks   string
		endedBy string
		deeps   int
	}{
		"the fix changed nothing":      {0, "start:planner text:deep script:planner text:planner", "planner_after_check", 1},
		"the fix changed a small spot": {3, "start:planner text:deep script:planner text:deep", "deep_check", 2},
	} {
		t.Run(name, func(t *testing.T) {
			r := ogTurn{
				decide: func(_ *ogRun, n int) map[string]any {
					return []map[string]any{ogPlan(), ogUnsure(), ogPlan(), ogUnsure()}[n-1]
				},
				plan: func(context.Context, *ogRun, int) (*genai.Part, error) { return ogText("All set."), nil },
				deep: func(_ context.Context, r *ogRun, n int) (*genai.Part, error) {
					if n > 1 {
						return ogText("no mistake found"), nil
					}
					r.still.Store(true)
					r.tint.Store(tc.tint)
					return ogJS("await click(500, 500);"), nil
				},
			}.run(t)
			r.want(t, tc.picks, tc.endedBy, ogAt(500, 500))
			if len(r.deeps) != tc.deeps {
				t.Fatalf("%d deep checks, want %d; last event %v", len(r.deeps), tc.deeps, r.events[3])
			}
		})
	}
}

func TestOneGateDeepCheckWithoutClaim(t *testing.T) {
	r := ogTurn{
		decide: func(_ *ogRun, n int) map[string]any { return []map[string]any{ogPlan(), ogUnsure()}[n-1] },
		plan: func(ctx context.Context, _ *ogRun, n int) (*genai.Part, error) {
			if n == 1 {
				return ogJS("await click(700, 700);"), nil
			}
			return ogBlock(ctx)
		},
		deep: func(context.Context, *ogRun, int) (*genai.Part, error) { return ogText("no mistake found"), nil },
	}.run(t)
	r.want(t, "start:planner script:deep", "deep_check", ogAt(700, 700))
	if r.Text != "Done." || r.events[1]["draft_canceled"] != true {
		t.Fatalf("text=%q event=%v", r.Text, r.events[1])
	}
}

// The deep check may draw for the user. No screenshot shows that, so it must count as a change, and the result is checked once more.
func TestOneGateDeepCheckDraws(t *testing.T) {
	for name, tc := range map[string]struct {
		second *genai.Part
		by     string
		want   string
	}{
		"right now":   {ogText("no mistake found"), "deep_check", "I circled it."},
		"still wrong": {ogText("The circle is around One."), "planner_after_check", "I circled it. But the last check disagrees: The circle is around One."},
	} {
		t.Run(name, func(t *testing.T) {
			r := ogTurn{
				goal:   "Draw a circle around the Two button",
				decide: func(*ogRun, int) map[string]any { return ogPlan() },
				plan:   func(context.Context, *ogRun, int) (*genai.Part, error) { return ogText("I circled it."), nil },
				deep: func(_ context.Context, _ *ogRun, n int) (*genai.Part, error) {
					if n == 1 {
						return ogJS(`await draw({kind: "circle", x: 300, y: 100, w: 60, h: 60, label: "Two"}); done("I circled it.");`), nil
					}
					return tc.second, nil
				},
			}.run(t)
			if r.end["ended_by"] != tc.by || r.Text != tc.want || len(r.deeps) != 2 {
				t.Fatalf("ended by %v after %d deep checks: %q\n%s", r.end["ended_by"], len(r.deeps), r.Text, r.picks())
			}
		})
	}
}

func TestDrawings(t *testing.T) {
	r := newTurnTestRig(t, func(int, map[string]any, string) map[string]any { return nil })
	o := r.planner.cfg.Overlays
	before := drawings(o.Snapshot())
	o.ShowText("Working on it.", "#fff", "#000", 60)
	if drawings(o.Snapshot()) != before {
		t.Fatal("speech counts as a drawing")
	}
	seen := map[uint64]bool{before: true}
	for _, svg := range []string{"<svg><circle r='1'/></svg>", "<svg><circle r='2'/></svg>"} { // another picture at the same place
		o.Clear(nil, false)
		if _, err := r.planner.JSCanvas().RunOneShot(t.Context(), jscanvas.BlockSpec{Code: fmt.Sprintf("await draw({kind: %q, x: 300, y: 100, w: 60, h: 60, svg: %q});", "svg", svg)}); err != nil {
			t.Fatal(err)
		}
		if n := drawings(o.Snapshot()); seen[n] {
			t.Fatalf("%s does not count: %+v", svg, o.Snapshot().Annotations)
		} else {
			seen[n] = true
		}
	}
}

// "But ..." needs something in front of it.
func TestOneGateUnsureEndingWithoutAnAnswer(t *testing.T) {
	r := ogTurn{
		setup:  func(r *ogRun) { r.still.Store(true) },
		decide: func(*ogRun, int) map[string]any { return ogPlan() },
		plan: func(context.Context, *ogRun, int) (*genai.Part, error) {
			return ogJS("log(1);\ndone();"), nil
		},
		deep: func(context.Context, *ogRun, int) (*genai.Part, error) { return ogText("The card has no owner."), nil },
	}.run(t)
	if r.CompletedNormally || r.Text != "The last check found something open: The card has no owner." {
		t.Fatalf("ended by %v completed=%v text=%q", r.end["ended_by"], r.CompletedNormally, r.Text)
	}
}

// The check on the words says "scroll" on a screen without controls, so nobody starts a draft. Then the text finder has a hit, and
// Decision wants the planner after all. A turn must not end there.
func TestOneGateDraftsAfterAnExpectedMove(t *testing.T) {
	scroll := &clickdriver.ClickPrediction{Action: "scroll_down", Confidence: 0.95, KindProb: 0.95, RiskyProb: 0.02}
	for name, second := range map[string]map[string]any{
		"wants the planner": ogPlan(),
		"not sure enough":   ogClick(0, "kind", map[string]any{"choice": "click", "probabilities": map[string]float64{"click": 0.7}}),
		"not sure it ended": ogUnsure(),
	} {
		t.Run(name, func(t *testing.T) {
			r := ogTurn{
				goal: "Click the Edit button", labels: []string{},
				opts: TurnOptions{PrecomputedDecision: scroll, StartScreen: ScreenKey("", nil)},
				setup: func(r *ogRun) {
					r.planner.cfg.TextLocater = &ogFinder{hits: []TextCandidate{{X: 900, Y: 200, Text: "Edit"}}}
				},
				decide: func(_ *ogRun, n int) map[string]any { return []map[string]any{second, ogDone()}[n-1] },
				plan: func(context.Context, *ogRun, int) (*genai.Part, error) {
					return ogJS("await click(700, 700);\ndone(\"Clicked.\");"), nil
				},
				deep: func(context.Context, *ogRun, int) (*genai.Part, error) {
					return ogJS("await click(700, 700);\ndone(\"Clicked.\");"), nil
				},
			}.run(t)
			if len(r.cmds) != 1 || r.Text != "Clicked." || r.end["ended_by"] != "decision" {
				t.Fatalf("did %v and ended by %v with %q\n%s", r.cmds, r.end["ended_by"], r.Text, r.picks())
			}
		})
	}
}

// Scripts without effect, each with a remark and no done(). The guard that stops the turn must not take the remark for the answer.
func TestOneGateRemarkInAStalledTurn(t *testing.T) {
	r := ogTurn{
		setup:  func(r *ogRun) { r.still.Store(true) },
		decide: func(*ogRun, int) map[string]any { return ogPlan() },
		plan: func(_ context.Context, _ *ogRun, n int) (*genai.Part, error) {
			return ogJS(fmt.Sprintf("await say(\"I sent the invoice to Elena.\");\nawait click(%d, 700);", 100+77*n)), nil
		},
		deep: func(context.Context, *ogRun, int) (*genai.Part, error) {
			return ogText("The invoice is not sent."), nil
		},
	}.run(t)
	if r.CompletedNormally || strings.Contains(r.Text, "I sent the invoice") || r.Text == "" {
		t.Fatalf("ended by %v completed=%v text=%q said=%q", r.end["ended_by"], r.CompletedNormally, r.Text, r.said)
	}
}

// A better answer from the deep check ends the turn. Anything it did to the screen must be judged first, however it was written.
func TestOneGateDeepCheckThatActsIsJudged(t *testing.T) {
	for name, code := range map[string][]string{
		"not awaited":     {`click(300, 100); done("Fixed.");`},
		"await in parens": {`await(click(300, 100)); done("Fixed.");`},
		"returned":        {`done("Fixed."); return click(300, 100);`},
		"then":            {`click(300, 100).then(() => done("Fixed."));`},
		"awaited":         {`await click(300, 100); done("Fixed.");`},
		"a second call":   {`log("looking");`, `await click(300, 100); done("Fixed.");`},
	} {
		t.Run(name, func(t *testing.T) {
			r := ogTurn{
				setup: func(r *ogRun) {
					gen := r.planner.generateFn
					r.planner.generateFn = func(ctx context.Context, m string, c []*genai.Content, cfg *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
						resp, err := gen(ctx, m, c, cfg)
						if err == nil && strings.HasPrefix(cfg.SystemInstruction.Parts[0].Text, "You are the last check") {
							parts := make([]*genai.Part, len(code))
							for i, c := range code {
								parts[i] = ogJS(c)
							}
							resp.Candidates[0].Content.Parts = parts
						}
						return resp, err
					}
				},
				decide: func(_ *ogRun, n int) map[string]any {
					return []map[string]any{ogPlan(), ogPlan(), ogDone()}[min(n, 3)-1]
				},
				plan: func(context.Context, *ogRun, int) (*genai.Part, error) { return ogText("All set."), nil },
				deep: func(ctx context.Context, _ *ogRun, n int) (*genai.Part, error) {
					if n > 1 {
						return ogBlock(ctx)
					}
					return ogText("the script"), nil
				},
			}.run(t)
			if len(r.cmds) != 1 || r.end["ended_by"] != "decision" {
				t.Fatalf("did %v and ended by %v with %q\n%s", r.cmds, r.end["ended_by"], r.Text, r.picks())
			}
		})
	}
}

// New words come after the planner said that it is finished and before anybody has judged that. The user must not take it for a fact.
func TestOneGateUnjudgedClaimIsMarked(t *testing.T) {
	for name, code := range map[string]string{
		"done": "await click(700, 700);\ndone(\"The order is submitted.\");",
		"say":  "await click(700, 700);\nawait say(\"The order is submitted.\");\ndone();",
	} {
		t.Run(name, func(t *testing.T) {
			var mu sync.Mutex
			var shown []string
			ogTurn{
				setup: func(r *ogRun) {
					r.planner.cfg.OnOverlayChanged = func() {
						if b := r.planner.cfg.Overlays.Snapshot().Banner; b != nil {
							mu.Lock()
							defer mu.Unlock()
							shown = append(shown, b.Text)
						}
					}
				},
				decide: func(r *ogRun, n int) map[string]any {
					if n == 2 {
						r.planner.AppendDirective("and archive it")
					}
					return []map[string]any{ogPlan(), ogPlan(), ogDone()}[min(n, 3)-1]
				},
				plan: func(ctx context.Context, _ *ogRun, n int) (*genai.Part, error) {
					if n == 1 {
						return ogJS(code), nil
					}
					return ogBlock(ctx)
				},
				deep: func(ctx context.Context, _ *ogRun, _ int) (*genai.Part, error) { return ogBlock(ctx) },
			}.run(t)
			if len(shown) == 0 || shown[0] != "Not checked yet: The order is submitted." || slices.Contains(shown, "The order is submitted.") {
				t.Fatalf("shown %q", shown)
			}
		})
	}
}

// The mistake was corrected, and then the next deep check fails. The old mistake is no news any more.
func TestOneGateOldObjectionIsDroppedAfterAFix(t *testing.T) {
	for name, tc := range map[string]struct {
		fix  string
		want string
	}{
		"fixed":     {"await click(200, 700);\ndone(\"The amount is 500.\");", "The amount is 500. I could not check whether that is right and complete."},
		"not fixed": {"done(\"The amount is 500.\");", "The amount is 500. But the last check disagrees: The amount is 50, not 500."},
	} {
		t.Run(name, func(t *testing.T) {
			r := ogTurn{
				decide: func(*ogRun, int) map[string]any { return ogPlan() },
				plan: func(_ context.Context, _ *ogRun, n int) (*genai.Part, error) {
					if n == 1 {
						return ogJS("await click(100, 700);\ndone(\"The amount is 500.\");"), nil
					}
					return ogJS(tc.fix), nil
				},
				deep: func(_ context.Context, _ *ogRun, n int) (*genai.Part, error) {
					if n == 1 {
						return ogText("The amount is 50, not 500."), nil
					}
					return nil, errors.New("503 unavailable")
				},
			}.run(t)
			if r.CompletedNormally || r.Text != tc.want {
				t.Fatalf("ended by %v: %q", r.end["ended_by"], r.Text)
			}
		})
	}
}

// The strong model takes over from the fast one inside a round, for a risky step or for the deep check. It gets its own time limit.
func TestOneGateTimeForTheStrongModel(t *testing.T) {
	left := func(ctx context.Context) time.Duration {
		dl, _ := ctx.Deadline()
		return time.Until(dl)
	}
	var fast, strong, deep time.Duration
	ogTurn{
		fast: true,
		decide: func(r *ogRun, n int) map[string]any {
			if n == 1 {
				r.wait(r.ctx, func() bool { return len(r.plans) == 1 })
				return ogClick(1, "is_risky", 0.95)
			}
			return ogPlan()
		},
		plan: func(ctx context.Context, r *ogRun, n int) (*genai.Part, error) {
			if n == 1 {
				fast = left(ctx)
				return ogBlock(ctx)
			}
			strong = left(ctx)
			return ogJS("await click(700, 700);\ndone(\"All set.\");"), nil
		},
		deep: func(ctx context.Context, _ *ogRun, _ int) (*genai.Part, error) {
			deep = left(ctx)
			return ogText("no mistake found"), nil
		},
	}.run(t)
	want := stepTimeoutForTurnStep(ResolveComplexModel(), plannerStepTimeout, nil)
	if fast >= want-time.Second || strong < want-time.Second || deep < want-time.Second {
		t.Fatalf("fast %s, strong %s, deep check %s; the strong model may take %s", fast, strong, deep, want)
	}
}

// browserAct works on the page and not through the host. A frame from before it shows nothing of the result either.
func TestOneGateBrowserActMakesOldFramesOld(t *testing.T) {
	r := newTurnTestRig(t, func(int, map[string]any, string) map[string]any { return nil })
	_, _ = r.mb.Update(107, 320, 200, makeDistinctTestJPEG(t, 10, 20, 90, 160))
	e := &TurnEngine{r: r.planner}
	for _, res := range []jscanvas.BlockResult{{OK: true, ActionsExecuted: 1}, {OK: true, UsedBrowserTools: true}} {
		e.notePlannerScript(1, res)
		if got := r.planner.JSCanvas().LastCommittedFrameID(); got != 0 {
			t.Fatalf("%+v marked frame %d", res, got)
		}
	}
	e.notePlannerScript(1, jscanvas.BlockResult{UsedBrowserTools: true, ActionsExecuted: 1, Error: "failed halfway"})
	if got := r.planner.JSCanvas().LastCommittedFrameID(); got != 107 {
		t.Fatalf("last action at frame %d, want 107", got)
	}
}

// While Decision judges, the draft may still be dropped, so its trouble is nobody's business.
func TestFailoverNoticeWaitsForDecision(t *testing.T) {
	var said []string
	p := NewPlanner(Config{OnTranscript: func(_, text string, _ bool) { said = append(said, text) }})
	e := &TurnEngine{r: p, turnCtx: t.Context()}
	e.handleModelFailoverEvent(1, "a", "b", errors.New("503"), true)
	if len(said) != 0 {
		t.Fatalf("said %q", said)
	}
	e.handleModelFailoverEvent(1, "a", "b", errors.New("503"), false)
	if len(said) != 1 {
		t.Fatalf("said %q", said)
	}
}

// Decision's moves belong to one request. Left over from an earlier one, they look like work on the current one.
func TestOneGateForgetsTheMovesOfTheLastRequest(t *testing.T) {
	sc := NewSessionContext()
	sc.RecordAction(ContextAction{Kind: "click", Summary: `"Next" (580,517)`, OK: true, Source: "one_gate"})
	sc.RecordAction(ContextAction{Kind: "open_app", Summary: "Notes", OK: true, Source: "live"})
	r := ogTurn{
		setup:  func(r *ogRun) { r.planner.cfg.SessionContext = sc },
		decide: func(_ *ogRun, n int) map[string]any { return []map[string]any{ogPlan(), ogClick(1), ogDone()}[n-1] },
		plan: func(ctx context.Context, _ *ogRun, n int) (*genai.Part, error) {
			if n == 1 {
				return ogJS("await click(700, 700);"), nil
			}
			return ogBlock(ctx)
		},
	}.run(t)
	r.want(t, "start:planner script:click move:done", "decision", ogAt(700, 700), ogButton(1))
	var left []string
	for _, a := range sc.Snapshot().Actions {
		left = append(left, a.Summary)
	}
	if got := strings.Join(left, "; "); got != `Notes; "Two" (300,100)` {
		t.Fatalf("actions = %s", got)
	}
	if !strings.Contains(r.plans[0], "Next") {
		t.Fatalf("the user may say \"undo that\", and the planner does not know what: %s", r.plans[0])
	}
}

// The deep check sees one picture. On a screen that moves by itself, a click that it takes from there comes too late.
func TestOneGateMovingScreenStaysWithThePlanner(t *testing.T) {
	r := ogTurn{
		setup: func(r *ogRun) {
			mb := r.planner.cfg.Mailbox
			mb.lastAutoMotionNs.Store(time.Now().Add(time.Hour).UnixNano())
			mb.autoMotionCount.Store(9)
		},
		decide: func(_ *ogRun, n int) map[string]any { return []map[string]any{ogPlan(), ogUnsure(), ogDone()}[n-1] },
		plan: func(_ context.Context, _ *ogRun, n int) (*genai.Part, error) {
			if n == 1 {
				return ogJS("await click(700, 700);"), nil
			}
			return ogJS("await click(720, 720);\ndone();"), nil
		},
		deep: func(ctx context.Context, _ *ogRun, _ int) (*genai.Part, error) { return ogBlock(ctx) },
	}.run(t)
	r.want(t, "start:planner script:planner script:done", "decision", ogAt(700, 700), ogAt(720, 720))
	if r.events[1]["why"] != "not_sure" || r.events[1]["draft_canceled"] != false {
		t.Fatalf("event=%v", r.events[1])
	}
}

func TestOneGateAnswers(t *testing.T) {
	needs := func(a map[string]any) map[string]any {
		a["needs_verbal_answer"] = map[string]any{"noul": 0.95}
		return a
	}
	t.Run("a finished screen without the answer is not finished", func(t *testing.T) {
		r := ogTurn{
			goal:   "How many invoices are open?",
			decide: func(*ogRun, int) map[string]any { return needs(ogDone()) },
			plan: func(context.Context, *ogRun, int) (*genai.Part, error) {
				return ogJS(`await say("Three invoices are open."); done();`), nil
			},
			deep: func(ctx context.Context, _ *ogRun, _ int) (*genai.Part, error) { return ogBlock(ctx) },
		}.run(t)
		r.want(t, "start:planner script:done", "decision")
		if r.Text != "Three invoices are open." || r.events[0]["why"] != "needs_answer" || !strings.Contains(r.asked[1], `Assistant said: "Three invoices are open."`) {
			t.Fatalf("text=%q events=%v", r.Text, r.events)
		}
	})
	t.Run("the deep check replaces a wrong answer", func(t *testing.T) {
		var shown []string
		r := ogTurn{
			goal: "How many invoices are open?",
			setup: func(r *ogRun) {
				r.planner.cfg.OnOverlayChanged = func() {
					if s := formatActiveOverlays(r.planner.cfg.Overlays.Snapshot()); s != "" {
						shown = append(shown, s)
					}
				}
			},
			decide: func(_ *ogRun, n int) map[string]any { return needs([]map[string]any{ogPlan(), ogUnsure()}[n-1]) },
			plan: func(context.Context, *ogRun, int) (*genai.Part, error) {
				return ogJS(`await say("Two invoices are open."); done();`), nil
			},
			deep: func(context.Context, *ogRun, int) (*genai.Part, error) {
				return ogJS(`done("Three invoices are open.");`), nil
			},
		}.run(t)
		r.want(t, "start:planner script:deep", "deep_check")
		if fmt.Sprint(r.said) != "[Three invoices are open.]" || strings.Contains(fmt.Sprint(shown), "Two") || !strings.Contains(fmt.Sprint(shown), "Three") {
			t.Fatalf("said=%v shown=%v", r.said, shown)
		}
	})
	t.Run("question only", func(t *testing.T) {
		r := ogTurn{
			goal: "What is this page about?", opts: TurnOptions{QuestionOnly: true},
			decide: func(_ *ogRun, n int) map[string]any {
				if n == 1 {
					return ogClick(1) // moves are not offered, so this answer is void
				}
				return needs(ogUnsure())
			},
			plan: func(context.Context, *ogRun, int) (*genai.Part, error) { return ogText("A board."), nil },
			deep: func(context.Context, *ogRun, int) (*genai.Part, error) {
				return ogText("A project board with three columns."), nil
			},
		}.run(t)
		r.want(t, "start:planner text:deep", "deep_check")
		if fmt.Sprint(r.said) != "[A project board with three columns.]" {
			t.Fatalf("said=%v", r.said)
		}
	})
	t.Run("a remark along the way is shown and is no answer", func(t *testing.T) {
		var shown []string
		r := ogTurn{
			setup: func(r *ogRun) {
				r.planner.cfg.OnOverlayChanged = func() { shown = append(shown, formatActiveOverlays(r.planner.cfg.Overlays.Snapshot())) }
			},
			decide: func(_ *ogRun, n int) map[string]any { return []map[string]any{ogPlan(), ogDone()}[n-1] },
			plan: func(ctx context.Context, _ *ogRun, n int) (*genai.Part, error) {
				if n == 1 {
					return ogJS(`await say("Opening the panel."); await click(700, 700);`), nil
				}
				return ogBlock(ctx)
			},
		}.run(t)
		r.want(t, "start:planner script:done", "decision", ogAt(700, 700))
		if !strings.Contains(fmt.Sprint(shown), "Opening the panel.") {
			t.Fatalf("shown=%v", shown)
		}
	})
}

// "Opening the panel." is no answer to "tell me the total". Only a step that says it is the last one answers.
func TestOneGateRemarkIsNoAnswer(t *testing.T) {
	needsReply := func(a map[string]any) map[string]any {
		a["needs_verbal_answer"] = map[string]any{"noul": 0.95}
		return a
	}
	for name, first := range map[string][]*genai.Part{
		"said by the script":        {ogJS("await say(\"Opening the panel.\");\nawait click(700, 700);")},
		"written beside the script": {ogText("I will open the panel first."), ogJS("await click(700, 700);")},
	} {
		t.Run(name, func(t *testing.T) {
			r := ogTurn{
				goal: "Open the panel and tell me the total",
				setup: func(r *ogRun) {
					gen := r.planner.generateFn
					r.planner.generateFn = func(ctx context.Context, m string, c []*genai.Content, cfg *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
						resp, err := gen(ctx, m, c, cfg)
						if err == nil && len(r.plans) == 1 {
							resp.Candidates[0].Content.Parts = first
						}
						return resp, err
					}
				},
				decide: func(*ogRun, int) map[string]any { return needsReply(ogDone()) },
				plan: func(context.Context, *ogRun, int) (*genai.Part, error) {
					return ogJS("done(\"The total is $42.\");"), nil
				},
				deep: func(ctx context.Context, _ *ogRun, _ int) (*genai.Part, error) { return ogBlock(ctx) },
			}.run(t)
			if r.Text != "The total is $42." || r.end["ended_by"] != "decision" || len(r.plans) != 2 {
				t.Fatalf("text %q ended by %v after %d planner calls, rounds %s", r.Text, r.end["ended_by"], len(r.plans), r.picks())
			}
		})
	}
}

// A better transcript of the words arrives while Decision judges. What Decision picked for the old words must not run.
func TestOneGateCorrectedTranscript(t *testing.T) {
	r := ogTurn{
		goal: "Open the menu, then press Two",
		decide: func(r *ogRun, n int) map[string]any {
			switch n {
			case 1:
				return ogPlan()
			case 2:
				if !r.planner.PatchActiveDirectiveIfMutated("press Two", "press Three") {
					t.Error("the correction was refused")
				}
				return ogClick(1)
			case 3:
				return ogClick(2)
			}
			return ogDone()
		},
		plan: func(ctx context.Context, _ *ogRun, n int) (*genai.Part, error) {
			if n == 1 {
				return ogJS("await click(700, 700);"), nil
			}
			return ogBlock(ctx)
		},
	}.run(t)
	r.want(t, "start:planner script:none words:click move:done", "decision", ogAt(700, 700), ogButton(2))
	if !strings.Contains(r.asked[2], "press Three") {
		t.Fatalf("Decision still judges the old words: %s", r.asked[2])
	}
}

// What a script says reaches the user also when the turn stops there or goes on with new words.
func TestOneGateSpeechIsNotLost(t *testing.T) {
	for name, tc := range map[string]struct {
		code  string
		words bool // new words arrive while the first answer is judged
		want  string
	}{
		"before a question":    {"await say(\"Two flights: 9:05 and 14:30.\");\nawait ask(\"Which one should I book?\");", false, "14:30 | Which one"},
		"before infeasible":    {"await say(\"I moved three of the four files.\");\nawait infeasible(\"The fourth file is locked.\");", false, "three of the four"},
		"before new words":     {"await say(\"Three invoices are open.\");\ndone();", true, "Three invoices"},
		"done, then new words": {"done(\"Three invoices are open.\");", true, "Three invoices"},
	} {
		t.Run(name, func(t *testing.T) {
			var mu sync.Mutex
			var shown []string
			r := ogTurn{
				setup: func(r *ogRun) {
					r.planner.cfg.OnOverlayChanged = func() {
						mu.Lock()
						defer mu.Unlock()
						shown = append(shown, formatActiveOverlays(r.planner.cfg.Overlays.Snapshot()))
					}
				},
				decide: func(r *ogRun, n int) map[string]any {
					if tc.words && n == 2 {
						r.planner.AppendDirective("and open the first one")
					}
					return []map[string]any{ogPlan(), ogDone(), ogDone()}[n-1]
				},
				plan: func(ctx context.Context, _ *ogRun, n int) (*genai.Part, error) {
					if n > 1 {
						return ogBlock(ctx)
					}
					return ogJS(tc.code), nil
				},
				deep: func(ctx context.Context, _ *ogRun, _ int) (*genai.Part, error) { return ogBlock(ctx) },
			}.run(t)
			at := 0
			for _, want := range strings.Split(tc.want, " | ") {
				for at < len(shown) && !strings.Contains(shown[at], want) {
					at++
				}
				if at == len(shown) {
					t.Fatalf("%q was not shown in this order: %q, said %q", want, shown, r.said)
				}
			}
		})
	}
}

// New words while Decision judges: the draft and the verdict belong to the old goal.
func TestOneGateNewWords(t *testing.T) {
	r := ogTurn{
		decide: func(r *ogRun, n int) map[string]any {
			switch n {
			case 1:
				r.planner.AppendDirective("use the blue template")
				return ogClick(1)
			case 2:
				return ogClick(2)
			}
			return ogDone()
		},
		plan: func(ctx context.Context, _ *ogRun, _ int) (*genai.Part, error) { return ogBlock(ctx) },
	}.run(t)
	r.want(t, "start:none words:click move:done", "decision", ogButton(2))
	if !strings.Contains(r.asked[1], "use the blue template") || !strings.Contains(r.plans[1], "use the blue template") {
		t.Fatalf("the second round does not know the new words:\n%s\n%s", r.asked[1], r.plans[1])
	}
}

func TestOneGateStops(t *testing.T) {
	block := func(ctx context.Context, _ *ogRun, _ int) (*genai.Part, error) { return ogBlock(ctx) }
	t.Run("stop while Decision judges", func(t *testing.T) {
		r := ogTurn{decide: func(r *ogRun, _ int) map[string]any { r.cancel(); return ogClick(1) }, plan: block}.run(t)
		if r.err == nil || len(r.cmds) != 0 {
			t.Fatalf("err=%v commands=%v", r.err, r.cmds)
		}
	})
	t.Run("stop during a move", func(t *testing.T) {
		r := ogTurn{decide: func(*ogRun, int) map[string]any { return ogClick(1) }, plan: block, onSend: func(r *ogRun, _ int) { r.cancel() }}.run(t)
		if r.err == nil || len(r.cmds) != 1 || len(r.said) != 0 {
			t.Fatalf("err=%v commands=%v said=%v", r.err, r.cmds, r.said)
		}
	})
	t.Run("the user takes the mouse during a move", func(t *testing.T) {
		r := ogTurn{decide: func(*ogRun, int) map[string]any { return ogClick(1) }, plan: block, onSend: func(r *ogRun, _ int) { r.bridge.ackFailMsg = "yielded to user input" }}.run(t)
		if r.err != nil || !r.StoppedForYield || len(r.cmds) != 1 || !strings.HasPrefix(r.Text, "Paused") {
			t.Fatalf("err=%v result=%+v commands=%v", r.err, r.TurnResult, r.cmds)
		}
	})
	t.Run("private screen while Decision judges", func(t *testing.T) {
		r := ogTurn{
			decide: func(r *ogRun, _ int) map[string]any { r.sc.SetPrivacyPaused(true); return ogClick(1) },
			plan:   func(context.Context, *ogRun, int) (*genai.Part, error) { return ogJS("await click(700, 700);"), nil },
		}.run(t)
		if len(r.cmds) != 0 {
			t.Fatalf("commands=%v result=%+v", r.cmds, r.TurnResult)
		}
	})
}

// A turn that begins beside the check on the user's words drafts at once. Until that check wants the turn, it asks Decision
// nothing and shows nothing. Then it goes on with the same draft.
func TestOneGateRacesTheCheckOnTheWords(t *testing.T) {
	planner := &clickdriver.ClickPrediction{Action: "need_planner", Confidence: 0.9}
	click := &clickdriver.ClickPrediction{
		Action: "click", X: 300, Y: 100, Confidence: 0.95, KindProb: 0.95, ItemProb: 0.97, ClearP: 0.9, RiskyProb: 0.02,
		PickedBoxID: "#b1", PickedLabel: "Two", PickedRole: "button",
	}
	unclear := *click
	unclear.ClearP = 0.4
	script := ogJS("await click(700, 700);\ndone(\"All set.\");")
	for name, tc := range map[string]struct {
		check    *clickdriver.ClickPrediction // nil: the check does not want this turn
		screen   string
		early    bool // the check answered before the turn got to its first round
		draft    *genai.Part
		picks    string
		cmds     []ogCmd
		plans    int // planner calls
		asked    int // Decision requests
		canceled bool
	}{
		"planner":                  {planner, "dom-0", false, script, "start:planner script:done", []ogCmd{ogAt(700, 700)}, 1, 1, false},
		"planner that only talks":  {planner, "dom-0", false, ogText("All set."), "start:planner text:done", nil, 1, 1, false},
		"unclear click":            {&unclear, "dom-0", false, script, "start:planner script:done", []ogCmd{ogAt(700, 700)}, 1, 1, false},
		"sure click":               {click, "dom-0", false, script, "start:click move:done", []ogCmd{ogButton(1)}, 2, 1, true},
		"sure click, early answer": {click, "dom-0", true, script, "start:click move:done", []ogCmd{ogButton(1)}, 1, 1, false},
		"another screen by now":    {planner, "dom-old", false, script, "start:planner script:done", []ogCmd{ogAt(700, 700)}, 1, 2, false},
		"not wanted":               {nil, "", false, script, "start:none", nil, 1, 0, true},
		"not wanted, early answer": {nil, "", true, script, "", nil, 0, 0, false},
	} {
		t.Run(name, func(t *testing.T) {
			gate, check := NewTurnCommitGate(), &StartCheck{}
			answer := func() {
				if tc.check == nil {
					gate.Reject("ambient")
					return
				}
				*check = StartCheck{Decision: tc.check, Screen: tc.screen}
				gate.Approve()
			}
			if tc.early {
				answer()
			}
			r := ogTurn{
				fast: true,
				opts: TurnOptions{CommitGate: gate, StartCheck: check},
				decide: func(_ *ogRun, n int) map[string]any {
					if !gate.Approved() {
						t.Error("the turn asked Decision before the check on the words had answered")
					}
					if n < tc.asked {
						return ogPlan()
					}
					return ogDone()
				},
				plan: func(ctx context.Context, r *ogRun, n int) (*genai.Part, error) {
					if n > 1 || tc.early {
						return ogBlock(ctx)
					}
					time.AfterFunc(60*time.Millisecond, func() { // the draft is complete by now
						r.mu.Lock()
						if len(r.cmds)+len(r.said)+len(r.events)+len(r.asked) != 0 {
							t.Errorf("before the answer: did %v, said %v, events %v, asked %v", r.cmds, r.said, r.events, r.asked)
						}
						r.mu.Unlock()
						answer()
					})
					return tc.draft, nil
				},
				deep: func(ctx context.Context, _ *ogRun, _ int) (*genai.Part, error) { return ogBlock(ctx) },
			}.run(t)
			if r.err != nil || r.picks() != tc.picks || fmt.Sprint(r.cmds) != fmt.Sprint(tc.cmds) {
				t.Fatalf("err %v, rounds %q, did %v\nevents %v", r.err, r.picks(), r.cmds, r.events)
			}
			if len(r.plans) != tc.plans || len(r.asked) != tc.asked {
				t.Fatalf("%d planner calls and %d Decision requests, want %d and %d", len(r.plans), len(r.asked), tc.plans, tc.asked)
			}
			if wanted := tc.check != nil; wanted != (r.end != nil) || wanted == r.Cancelled || (!wanted && len(r.said) != 0) {
				t.Fatalf("result=%+v end=%v said=%v", r.TurnResult, r.end, r.said)
			}
			if len(r.events) > 0 && (r.events[0]["draft_canceled"] != tc.canceled || (tc.canceled && r.events[0]["canceled_tok"] != int32(1000))) {
				t.Fatalf("first round %v, want canceled=%v", r.events[0], tc.canceled)
			}
		})
	}
}

// Every condition of the acceptance rule. In each case the planner gets the round.
func TestOneGateRefusesMoves(t *testing.T) {
	reserve := func(code string) string {
		return "// @stage:go [risk=commit] when: total matches | NOT when: total differs\n// " + code + "\n"
	}
	for name, tc := range map[string]struct {
		verdict map[string]any
		why     string
		first   string
		labels  []string
		deep    bool
		before  func(*ogRun)
	}{
		"kind":                     {verdict: ogClick(1, "kind", map[string]any{"choice": "click", "probabilities": map[string]float64{"click": 0.79}}), why: "kind_confidence"},
		"control":                  {verdict: ogClick(1, "item", map[string]any{"choice": "01", "probabilities": map[string]float64{"01": 0.89}}), why: "item_confidence"},
		"unclear":                  {verdict: ogClick(1, "one_clear", 0.5), why: "unclear"},
		"risky":                    {verdict: ogClick(1, "is_risky", 0.12), why: "risky"},
		"facts":                    {verdict: ogClick(1, "must_record", 0.9, "loses_facts", 0.9), why: "facts_unrecorded"},
		"deep":                     {verdict: ogClick(1, "kind", map[string]any{"choice": "click", "probabilities": map[string]float64{"click": 0.88}}), why: "kind_confidence", deep: true},
		"reserved":                 {verdict: ogClick(1), why: "reserved_stage", first: reserve(`await click("Two");`)},
		"reserved by place":        {verdict: ogClick(1), why: "reserved_stage", first: reserve("await click(305, 95);")},
		"the planner's own target": {verdict: ogClick(1), why: "just_clicked", first: "await click(300, 100);\n"},
		"moved": {verdict: ogClick(1), why: "control_moved", before: func(r *ogRun) {
			r.insp.set(func(s *r2SnapInspector) { s.snap.Items = r2ButtonItems("One", "Delete project", "Two") })
		}},
		"ticked meanwhile": {verdict: ogClick(1), why: "control_moved", before: func(r *ogRun) {
			r.insp.set(func(s *r2SnapInspector) {
				on := true
				s.snap.Items = r2ButtonItems("One", "Two")
				s.snap.Items[1].Checked = &on
			})
		}},
		"text field": {verdict: ogClick(1), why: "text_field", labels: []string{"One", "Name field"}},
		"user is speaking": {verdict: ogClick(1), why: "held", before: func(r *ogRun) {
			release := r.planner.cfg.Executor.HoldMutations()
			time.AfterFunc(100*time.Millisecond, release)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			r := ogTurn{
				labels: tc.labels, opts: TurnOptions{DeepReasoning: tc.deep},
				decide: func(r *ogRun, n int) map[string]any {
					switch n {
					case 1:
						return ogPlan()
					case 2:
						if tc.before != nil {
							tc.before(r)
						}
						return tc.verdict
					}
					return ogDone()
				},
				plan: func(ctx context.Context, _ *ogRun, n int) (*genai.Part, error) {
					switch n {
					case 1:
						return ogJS(tc.first + "await click(700, 700);"), nil
					case 2:
						return ogJS("await click(400, 400);"), nil
					}
					return ogBlock(ctx)
				},
			}.run(t)
			if r.err != nil || r.events[1]["why"] != tc.why || r.events[1]["pick"] != "planner" || r.cmds[len(r.cmds)-1] != ogAt(400, 400) {
				t.Fatalf("err=%v event=%v commands=%v", r.err, r.events[1], r.cmds)
			}
		})
	}
}

// At most four moves in a row, two of them scrolls, and none after a move that did nothing.
func TestOneGateMoveLimits(t *testing.T) {
	last := func(r *ogRun) map[string]any { return r.events[len(r.events)-1] }
	for name, tc := range map[string]struct {
		verdict func(n int) map[string]any
		still   bool
		moves   int
		why     string
	}{
		"clicks":    {verdict: func(n int) map[string]any { return ogClick(n - 1) }, moves: 4, why: "move_limit"},
		"scrolls":   {verdict: func(int) map[string]any { return ogAns("scroll", 0.95, 0.9) }, moves: 2, why: "scroll_limit"},
		"no effect": {verdict: func(n int) map[string]any { return ogClick(n - 1) }, still: true, moves: 1, why: "last_move_failed"},
	} {
		t.Run(name, func(t *testing.T) {
			r := ogTurn{
				setup: func(r *ogRun) { r.still.Store(tc.still) },
				decide: func(r *ogRun, n int) map[string]any {
					if n == tc.moves+2 {
						return ogDone()
					}
					return tc.verdict(n)
				},
				plan: func(ctx context.Context, _ *ogRun, n int) (*genai.Part, error) {
					if n == tc.moves+1 {
						return ogJS("log(1);"), nil
					}
					return ogBlock(ctx)
				},
			}.run(t)
			if r.err != nil || len(r.cmds) != tc.moves || last(r)["pick"] != "done" || r.events[tc.moves]["why"] != tc.why {
				t.Fatalf("err=%v commands=%v events=%v", r.err, r.cmds, r.events)
			}
		})
	}
}

func TestOneGateWithoutADecisionAnswer(t *testing.T) {
	broken := map[string]any{} // every answer is missing
	r := ogTurn{
		decide: func(*ogRun, int) map[string]any { return broken },
		plan: func(context.Context, *ogRun, int) (*genai.Part, error) {
			return ogJS("await click(700, 700);\ndone(\"All set.\");"), nil
		},
		deep: func(context.Context, *ogRun, int) (*genai.Part, error) { return ogText("no mistake found"), nil },
	}.run(t)
	r.want(t, "start:planner script:deep", "deep_check", ogAt(700, 700))

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "down", http.StatusServiceUnavailable) }))
	defer srv.Close()
	r = ogTurn{
		setup: func(r *ogRun) {
			r.planner.cfg.DecisionsClient = decisions.NewClient(decisions.Config{APIKey: "k", Endpoint: srv.URL})
		},
		plan: func(_ context.Context, _ *ogRun, n int) (*genai.Part, error) {
			if n == 1 {
				return ogJS("await click(700, 700);"), nil
			}
			return ogJS("await click(500, 700);\ndone(\"All set.\");"), nil
		},
		deep: func(context.Context, *ogRun, int) (*genai.Part, error) { return ogText("no mistake found"), nil },
	}.run(t)
	r.want(t, "start:planner script:planner script:deep", "deep_check", ogAt(700, 700), ogAt(500, 700))
}

// Pointing at something and arming a standing watch leave nothing on the screen that could prove them.
func TestOneGateLeavesPointingAndWatchesToThePlanner(t *testing.T) {
	plan := func(p *genai.Part) func(context.Context, *ogRun, int) (*genai.Part, error) {
		return func(context.Context, *ogRun, int) (*genai.Part, error) { return p, nil }
	}
	decide := func(*ogRun, int) map[string]any { return ogPlan() }
	r := ogTurn{opts: TurnOptions{PointOnly: true}, decide: decide, plan: plan(ogJS(`await draw({kind: "circle", x: 300, y: 100, w: 60, h: 60}); done("Here it is.");`))}.run(t)
	r.want(t, "start:planner", "point_only")
	r = ogTurn{decide: decide, plan: plan(ogJS("// PLAN: [watch=on_change] tell me when the build is green\nawait say(\"I am watching.\"); done();"))}.run(t)
	r.want(t, "start:planner", "standing_watch")
	if !r.StillWatching || r.Text != "I am watching." {
		t.Fatalf("result=%+v", r.TurnResult)
	}
}

// In a dry run nothing changes on the screen, and a request that is only a recording has no words, so there is nothing to judge by.
func TestOneGateTakesThePlannersWord(t *testing.T) {
	for by, turn := range map[string]ogTurn{
		"dry_run":    {setup: func(r *ogRun) { r.planner.cfg.Executor.SetDryRun(true) }},
		"audio_only": {goal: " ", opts: TurnOptions{AudioWAV: []byte("RIFF")}},
	} {
		t.Run(by, func(t *testing.T) {
			turn.decide = func(*ogRun, int) map[string]any { t.Error("Decision was asked"); return ogPlan() }
			turn.plan = func(_ context.Context, _ *ogRun, n int) (*genai.Part, error) {
				if n == 1 {
					return ogJS("await click(700, 700);"), nil
				}
				return ogText("That is all."), nil
			}
			r := turn.run(t)
			cmds := []ogCmd{ogAt(700, 700)}
			if by == "dry_run" {
				cmds = nil
			}
			r.want(t, "start:planner script:planner", by, cmds...)
			if r.Text != "That is all." || !r.CompletedNormally {
				t.Errorf("result = %+v", r.TurnResult)
			}
		})
	}

	t.Run("a stuck turn without words stops", func(t *testing.T) {
		r := ogTurn{
			goal: " ", opts: TurnOptions{AudioWAV: []byte("RIFF")},
			setup: func(r *ogRun) { r.still.Store(true) },
			plan: func(_ context.Context, _ *ogRun, n int) (*genai.Part, error) {
				return ogJS(fmt.Sprintf("await click(%d, 700);", 90*n)), nil
			},
		}.run(t)
		if r.CompletedNormally || len(r.deeps) != 0 || len(r.cmds) > 6 {
			t.Errorf("%d actions, result %+v", len(r.cmds), r.TurnResult)
		}
	})
}

// A turn that looked short gets more room when the last check finds something, and after the second time another model.
func TestOneGateRoomForTheCorrection(t *testing.T) {
	const more = 22
	r := ogTurn{
		decide: func(*ogRun, int) map[string]any { return ogPlan() },
		plan: func(_ context.Context, _ *ogRun, n int) (*genai.Part, error) {
			if n == 1 || n == 2 || n > more {
				return ogJS(fmt.Sprintf("await click(%d, 700);\ndone(\"All set.\");", 20*n)), nil
			}
			return ogJS(fmt.Sprintf("await click(%d, %d);", 20*n, 200+10*n)), nil
		},
		deep: func(_ context.Context, _ *ogRun, n int) (*genai.Part, error) {
			if n < 3 {
				return ogText(fmt.Sprintf("Part %d is missing.", n)), nil
			}
			return ogText("no mistake found"), nil
		},
	}.run(t)
	if !r.CompletedNormally || len(r.cmds) != more+1 || len(r.deeps) != 3 {
		t.Fatalf("%d actions, %d deep checks, result %+v", len(r.cmds), len(r.deeps), r.TurnResult)
	}
	if r.models[1] != DefaultComplexModel || r.models[2] != DefaultRescueModel {
		t.Errorf("models = %v, want %s from the third step on", r.models, DefaultRescueModel)
	}

	e, _, _ := newTestTurnEngine(t, "Fill in the form", TurnOptions{})
	e.maxSteps, e.turnDeadline, e.loop.claim = 16, time.Now().Add(20*time.Second), &gateClaim{}
	sc := &stepRunCtx{step: 15, stepNum: 16, sl: newStepLedger(), requestedModel: e.modelName}
	sc.sl.Texts = []string{"Part 1 is missing."}
	if _, _, out := e.finishDeepCheck(sc, &draft{deep: true}); out == nil || out.action != stepActionContinue {
		t.Fatalf("outcome = %+v", out)
	}
	if left := time.Until(e.turnDeadline); e.maxSteps != healthyMaxSteps || left < 40*time.Second {
		t.Errorf("an objection in the last step leaves %d steps and %s", e.maxSteps, left)
	}
}

// A claim in the last allowed step still gets its round.
func TestOneGateClaimInTheLastStep(t *testing.T) {
	t.Setenv("ADK_COMPUTER_USE_MAX_STEPS", "1")
	r := ogTurn{
		decide: func(_ *ogRun, n int) map[string]any { return []map[string]any{ogPlan(), ogDone()}[n-1] },
		plan: func(context.Context, *ogRun, int) (*genai.Part, error) {
			return ogJS("await click(700, 700);\ndone(\"All set.\");"), nil
		},
		deep: func(ctx context.Context, _ *ogRun, _ int) (*genai.Part, error) { return ogBlock(ctx) },
	}.run(t)
	r.want(t, "start:planner script:done", "decision", ogAt(700, 700))
	if r.HitStepLimit {
		t.Fatalf("result=%+v", r.TurnResult)
	}
}

// Decision runs a [risk=low] stage, and ticks an item that is visibly finished.
func TestOneGateStageAndTick(t *testing.T) {
	var open []string
	r := ogTurn{
		decide: func(r *ogRun, n int) map[string]any {
			switch n {
			case 1:
				return ogPlan()
			case 2:
				return ogAns("run_slot", 0.95, 0.9, "item_done", 0.95)
			}
			open = r.planner.JSCanvas().OpenChecklistItems(8, 400)
			a := ogDone()
			a["item_done"] = map[string]any{"noul": 0.99}
			return a
		},
		plan: func(ctx context.Context, _ *ogRun, n int) (*genai.Part, error) {
			if n == 1 {
				return ogJS("// PLAN: Set up the board\n// [ ] Open the panel\n// [ ] Press Four\nawait click(700, 700);\n// @stage:four [risk=low] when: panel open | NOT when: panel closed\n// await click(\"Four\");"), nil
			}
			return ogBlock(ctx)
		},
		setup: func(r *ogRun) {
			r.planner.cfg.Desktop.ApplyControlsSnapshot("Google Chrome", numbered(desktop.Control{Label: "Four", Role: "button", X: 700, Y: 100}), nil, "", "")
		},
	}.run(t)
	r.want(t, "start:planner script:stage move:done", "decision", ogAt(700, 700), ogButton(3))
	if len(open) != 1 || !strings.Contains(open[0], "Press Four") {
		t.Fatalf("open items = %v, want the last one, which Decision may not tick", open)
	}
}

func TestOneGateHandsOverToTheStageWatcher(t *testing.T) {
	const script = "// PLAN: Tell when the build is done\n// [ ] Wait for the build\n// @stage:ready [risk=low] when: build done | NOT when: build runs\n// await say(\"Done\");\nawait click(700, 700);\nawait say(\"I am watching.\"); done();"
	waiting := ogAns("waiting_on_stage", 0.95, 0.98)
	r := ogTurn{
		decide: func(_ *ogRun, n int) map[string]any { return []map[string]any{ogPlan(), waiting}[n-1] },
		plan:   func(context.Context, *ogRun, int) (*genai.Part, error) { return ogJS(script), nil },
		deep:   func(ctx context.Context, _ *ogRun, _ int) (*genai.Part, error) { return ogBlock(ctx) },
	}.run(t)
	r.want(t, "start:planner script:done", "decision", ogAt(700, 700))
	if !r.StillWatching || !r.CompletedNormally || r.Text != "I am watching." || !r.planner.JSCanvas().HasRunnableStages() {
		t.Fatalf("result=%+v", r.TurnResult)
	}
	if items := fmt.Sprint(r.planner.JSCanvas().OpenChecklistItems(8, 400)); !strings.Contains(items, "Wait for the build") {
		t.Fatalf("open items = %s", items)
	}

	// A wait without a result is over once Decision has done something else.
	r = ogTurn{
		decide: func(_ *ogRun, n int) map[string]any { return []map[string]any{ogPlan(), ogClick(1), ogDone()}[n-1] },
		plan: func(ctx context.Context, _ *ogRun, n int) (*genai.Part, error) {
			if n == 1 {
				return ogJS("await waitForChange(1);"), nil
			}
			return ogBlock(ctx)
		},
	}.run(t)
	if r.StillWatching {
		t.Fatalf("rounds %s, result=%+v", r.picks(), r.TurnResult)
	}
}

func TestOneGateWaitsForTheUser(t *testing.T) {
	r := ogTurn{
		decide: func(*ogRun, int) map[string]any { return ogPlan() },
		plan: func(context.Context, *ogRun, int) (*genai.Part, error) {
			return ogJS(`await click(700, 700); await ask("Which of the two accounts?");`), nil
		},
	}.run(t)
	if !r.AskUser || r.Text != "Which of the two accounts?" || r.StillWatching || len(r.asked) != 1 || len(r.plans) != 1 {
		t.Fatalf("rounds %s, result=%+v", r.picks(), r.TurnResult)
	}
}

// A screen that ignores three clicks in a row gets one deep check before the turn is given up.
func TestOneGateRescuesAStuckTurn(t *testing.T) {
	r := ogTurn{
		setup: func(r *ogRun) { r.still.Store(true) },
		decide: func(_ *ogRun, n int) map[string]any {
			if n == 5 {
				return ogDone()
			}
			return ogPlan()
		},
		plan: func(ctx context.Context, _ *ogRun, n int) (*genai.Part, error) {
			if n > 3 {
				return ogBlock(ctx)
			}
			return ogJS(fmt.Sprintf("await click(%d, 700);", 200*n)), nil
		},
		deep: func(_ context.Context, r *ogRun, _ int) (*genai.Part, error) {
			r.still.Store(false)
			return ogJS("await press(\"Escape\");"), nil
		},
	}.run(t)
	r.want(t, "start:planner script:planner script:planner script:deep script:done", "decision",
		ogAt(200, 700), ogAt(400, 700), ogAt(600, 700), ogCmd{protocol.ActionPressKey, 0, 0})
	if !strings.Contains(r.deeps[0], "The agent is stuck") {
		t.Fatalf("deep check: %s", r.deeps[0])
	}
}

// The script opens a menu and guesses where High is. It stops with the menu open, and Decision picks High from the screen.
func TestOneGateStopsAtAMenuItOpened(t *testing.T) {
	control := func(label, layer string, x int) desktop.Control {
		return desktop.Control{Label: label, Role: "button", Layer: layer, X: x, Y: 100, W: 90, H: 40}
	}
	show := func(r *ogRun, cs ...desktop.Control) {
		r.planner.cfg.Desktop.ApplyControlsSnapshot("Google Chrome", numbered(cs...), nil, "", "")
	}
	r := ogTurn{
		goal:   "Set the priority to High",
		labels: []string{"Priority", "Low", "High"},
		setup:  func(r *ogRun) { show(r, control("Priority", "", 100)) },
		onSend: func(r *ogRun, n int) {
			if n == 1 {
				show(r, control("Priority", "", 100), control("Low", "menu", 300), control("High", "menu", 500))
			} else {
				show(r, control("Priority", "", 100))
			}
		},
		decide: func(_ *ogRun, n int) map[string]any {
			return []map[string]any{ogPlan(), ogClick(2), ogPlan(), ogDone()}[n-1]
		},
		plan: func(ctx context.Context, _ *ogRun, n int) (*genai.Part, error) {
			switch n {
			case 1:
				return ogJS("// PLAN: Set the priority\n// [ ] Pick High\nawait click(100, 100);\nawait click(310, 105);\n// [x] #a0\nawait say(\"Set.\");\ndone(\"Set.\");"), nil
			case 2:
				return ogBlock(ctx)
			}
			return ogText("The priority is High."), nil
		},
		deep: func(ctx context.Context, _ *ogRun, _ int) (*genai.Part, error) { return ogBlock(ctx) },
	}.run(t)
	r.want(t, "start:planner script:click move:planner text:done", "decision", ogButton(0), ogButton(2))
	if fmt.Sprint(r.said) != "[The priority is High.]" {
		t.Fatalf("the user was told %q", r.said)
	}
	if !strings.Contains(r.asked[1], "stopped before click x=310,y=105 because a menu is now open there") || !strings.Contains(r.asked[1], "#a0 Pick High") {
		t.Fatalf("Decision was not told about the stop: %s", r.asked[1])
	}
	if !strings.Contains(r.plans[2], "menu_open") || !strings.Contains(r.plans[2], "click x=310,y=105") {
		t.Fatalf("the planner was not told about the stop: %s", r.plans[2])
	}
}

// The save that the deep check wants to wait for finishes while the check is still being written.
func TestOneGateDoesNotWaitForWhatAlreadyHappened(t *testing.T) {
	start := time.Now()
	r := ogTurn{
		decide: func(_ *ogRun, n int) map[string]any { return []map[string]any{ogPlan(), ogUnsure(), ogDone()}[n-1] },
		plan: func(ctx context.Context, _ *ogRun, n int) (*genai.Part, error) {
			if n > 1 {
				return ogBlock(ctx)
			}
			return ogJS("await click(700, 700);\ndone(\"Saved.\");"), nil
		},
		deep: func(_ context.Context, r *ogRun, _ int) (*genai.Part, error) {
			r.bridge.onSend(protocol.ActionCommand{Kind: "saved"})
			return ogJS("await waitForChange(10000);"), nil
		},
	}.run(t)
	r.want(t, "start:planner script:deep script:done", "decision", ogAt(700, 700), ogCmd{"saved", 0, 0})
	if d := time.Since(start); d > 9*time.Second {
		t.Fatalf("the turn took %s", d)
	}
}

type ogShellBridge struct{ *fakePlannerBridge }

func (ogShellBridge) SendAction(context.Context, protocol.ActionCommand) (actions.ActionAck, error) {
	return actions.ActionAck{OK: true, Stdout: "report.pdf 48213 bytes"}, nil
}

// Shell output is proof that no screenshot shows, so Decision and the deep check both get it.
func TestOneGateShellEvidence(t *testing.T) {
	r := ogTurn{
		opts: TurnOptions{EnableRunShell: true},
		setup: func(r *ogRun) {
			r.planner.cfg.Executor = actions.NewExecutor(actions.Config{
				Bridge: ogShellBridge{r.bridge}, Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
			})
		},
		decide: func(_ *ogRun, n int) map[string]any { return []map[string]any{ogPlan(), ogUnsure()}[n-1] },
		plan: func(context.Context, *ogRun, int) (*genai.Part, error) {
			return ogJS("const r = await runShell(\"ls -l report.pdf\");\ndone(\"The report is written.\");"), nil
		},
		deep: func(context.Context, *ogRun, int) (*genai.Part, error) { return ogText("no mistake found"), nil },
	}.run(t)
	r.want(t, "start:planner script:deep", "deep_check")
	if !strings.Contains(r.asked[1], "report.pdf 48213 bytes") || !strings.Contains(r.deeps[0], "report.pdf 48213 bytes") || !strings.Contains(r.deeps[0], "declare function runShell") {
		t.Fatalf("shell output is missing:\n%s\n%s", r.asked[1], r.deeps[0])
	}
}

// Outside a browser the control list comes from the host. Decision may click from it only when it is newer than the last action
// and than the picture of its result.
func TestOneGateNoClickFromAnOldControlList(t *testing.T) {
	list := func(labels ...string) []desktop.Control {
		out := make([]desktop.Control, len(labels))
		for i, l := range labels {
			out[i] = desktop.Control{Label: l, Role: "button", X: 100 + 200*i, Y: 100}
		}
		return numbered(out...)
	}
	files, dialog := list("Rename", "Archive"), list("New name", "Cancel", "OK")
	for name, tc := range map[string]struct {
		onAsk func(d *desktop.State, open bool) // the host's answer to a frame request; open: the dialog shows
		late  bool                              // the dialog's list comes long after the wait
		fresh string
		click bool
	}{
		"list comes too late":   {nil, true, "old_controls", false},
		"host scans when asked": {func(d *desktop.State, open bool) { d.ApplyControlsSnapshot("Files", files, nil, "", "") }, false, "fresh", true},
		"first scan missed the new state": {func(d *desktop.State, open bool) {
			if open {
				time.AfterFunc(80*time.Millisecond, func() { d.ApplyControlsSnapshot("Files", dialog, nil, "Rename file", "dialog") }) // a scan takes time
			} else {
				d.ApplyControlsSnapshot("Files", files, nil, "", "")
			}
		}, false, "fresh", false},
	} {
		t.Run(name, func(t *testing.T) {
			var asks atomic.Int32
			r := ogTurn{
				goal: "Rename the file, then archive it",
				setup: func(r *ogRun) {
					r.planner.skipSettleDelayInTest = false
					d := r.planner.cfg.Desktop
					r.planner.cfg.AXControlsProvider, r.planner.cfg.DecisionAXControlsProvider = d.ControlsSummary, d.DecisionControlsSummary
					r.sc.UpdateWorkspace("Files", "org.gnome.files", "", false)
					d.ApplyControlsSnapshot("Files", files, nil, "", "")
					frame := r.bridge.onRequestFrame
					r.bridge.onRequestFrame = func() {
						if tc.onAsk != nil && len(r.cmds) == 1 {
							tc.onAsk(d, asks.Add(1) > 3) // two during the action, then the first request of the wait
						}
						frame()
					}
				},
				onSend: func(r *ogRun, n int) {
					if n == 1 && tc.late {
						time.AfterFunc(1200*time.Millisecond, func() {
							r.planner.cfg.Desktop.ApplyControlsSnapshot("Files", dialog, nil, "Rename file", "dialog")
						})
					}
				},
				decide: func(_ *ogRun, n int) map[string]any {
					return []map[string]any{ogPlan(), ogClick(1), ogDone(), ogDone()}[n-1]
				},
				plan: func(ctx context.Context, _ *ogRun, n int) (*genai.Part, error) {
					if n > 1 {
						return ogText("All set."), nil
					}
					return ogJS("await click(100, 100);"), nil
				},
				deep: func(ctx context.Context, _ *ogRun, _ int) (*genai.Part, error) { return ogBlock(ctx) },
			}.run(t)
			second := r.events[1]
			archived := len(r.cmds) > 1 && r.cmds[1] == ogButton(1) && strings.Contains(r.asked[1], "Archive")
			if second["fresh"] != tc.fresh || archived != tc.click {
				t.Fatalf("round 2 %v\ndid %v\n%s", second, r.cmds, r.asked[1])
			}
			if !tc.click && tc.late && second["why"] != "old_controls" {
				t.Fatalf("refused for %v", second["why"])
			}
		})
	}
}

// awaitFreshScreen wakes on arrival, never before both parts are newer than the action, and gives up at its cap.
func TestAwaitFreshScreen(t *testing.T) {
	list := func(label string) []desktop.Control {
		return []desktop.Control{{ID: 1, Label: label, Role: "button", X: 100, Y: 100, W: 40, H: 20}}
	}
	for name, tc := range map[string]struct {
		after    func(r *turnTestRig, d *desktop.State) // what the host sends after the action
		noChange bool                                   // the action reported no visible change
		want     string
		min, max time.Duration
	}{
		"frame then list": {after: func(r *turnTestRig, d *desktop.State) {
			r.frame(t, 2)
			time.Sleep(60 * time.Millisecond)
			d.ApplyControlsSnapshot("Notes", list("Save"), nil, "", "")
		}, want: "fresh", min: 60 * time.Millisecond, max: 300 * time.Millisecond},
		"list never comes": {after: func(r *turnTestRig, _ *desktop.State) { r.frame(t, 2) }, want: "old_controls", min: 350 * time.Millisecond, max: 600 * time.Millisecond},
		"nothing changes": {after: func(r *turnTestRig, d *desktop.State) {
			r.frame(t, 1)
			d.ApplyControlsSnapshot("Notes", list("Open"), nil, "", "")
		}, noChange: true, want: "unchanged", min: 350 * time.Millisecond, max: 600 * time.Millisecond},
		"no frame": {after: func(*turnTestRig, *desktop.State) {}, want: "no_new_frame", min: 350 * time.Millisecond, max: 600 * time.Millisecond},
	} {
		t.Run(name, func(t *testing.T) {
			rig := newTurnTestRig(t, func(int, map[string]any, string) map[string]any { return nil })
			rig.planner.skipSettleDelayInTest = false
			rig.bridge.onRequestFrame = func() {}
			rig.frame(t, 1)
			desk := rig.planner.cfg.Desktop
			desk.ApplyControlsSnapshot("Notes", list("Open"), nil, "", "")
			e := newTurnEngine(rig.planner, context.Background(), "Save it", TurnOptions{})
			e.turnCtx = context.Background()
			sc := &stepRunCtx{sl: newStepLedger()}
			sc.capturePreFrame(rig.planner)
			e.noteMutation(sc)
			sc.sl.VisualChanged = !tc.noChange
			time.Sleep(2 * time.Millisecond)
			start := time.Now()
			go tc.after(rig, desk)
			e.awaitFreshScreen(sc)
			if took := time.Since(start); e.loop.fresh != tc.want || took < tc.min || took > tc.max {
				t.Fatalf("%s after %s, want %s after %s to %s", e.loop.fresh, took, tc.want, tc.min, tc.max)
			}
		})
	}
}

func (r *turnTestRig) frame(t *testing.T, look int) {
	id := int64(1)
	if f := r.mb.Latest(); f != nil {
		id = f.FrameID + 1
	}
	_, _ = r.mb.Update(id, 320, 200, makeDistinctTestJPEG(t, 40*look, uint8(60*look), 90, 160))
}

func TestClickedBefore(t *testing.T) {
	g := gateLast{clicks: []jscanvas.Click{{X: 300, Y: 100, Label: "Two"}}}
	op := jscanvas.DecisionCanvasOp{Do: jscanvas.OpClick, X: 305, Y: 95, Label: "Two"}
	if !g.clickedBefore(op, "", nil) {
		t.Fatal("the same spot must count")
	}
	g.mayRepeat = true
	if g.clickedBefore(op, "", nil) {
		t.Fatal("a click that did nothing may be tried again")
	}
}
