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

package server

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/adk-recipes/core/go/computer-use/internal/decisions/clickdriver"
	"github.com/google/adk-recipes/core/go/computer-use/internal/fastpath"
	"github.com/google/adk-recipes/core/go/computer-use/internal/jscanvas"
	"github.com/google/adk-recipes/core/go/computer-use/internal/live"
	"github.com/google/adk-recipes/core/go/computer-use/internal/routing"
)

type fakeChokepointPort struct {
	mu           sync.Mutex
	enabled      bool
	boxes        []clickdriver.Box
	pageText     string
	canScroll    bool
	domHash      string
	percSrc      string
	voiceCtx     live.VoiceContext
	requests     []clickdriver.ChokepointRequest
	evaluateFunc func(ctx context.Context, req clickdriver.ChokepointRequest) clickdriver.ChokepointDecision
}

func (f *fakeChokepointPort) Enabled() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.enabled
}

func (f *fakeChokepointPort) CollectBoxes(
	_ context.Context,
	_ *hostConn,
	_ string,
) ([]clickdriver.Box, string, bool, string, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	src := f.percSrc
	if src == "" {
		src = "fake_ax"
	}
	return append([]clickdriver.Box(nil), f.boxes...), f.pageText, f.canScroll, f.domHash, src
}

func (f *fakeChokepointPort) VoiceContext(_ string, _ bool, _ []clickdriver.Box) live.VoiceContext {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.voiceCtx
}

func (f *fakeChokepointPort) Evaluate(
	ctx context.Context,
	req clickdriver.ChokepointRequest,
) clickdriver.ChokepointDecision {
	f.mu.Lock()
	f.requests = append(f.requests, req)
	fn := f.evaluateFunc
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return clickdriver.ChokepointDecision{
		Status:     clickdriver.ChunkActNow,
		StatusConf: 0.95,
		Prediction: clickdriver.ClickPrediction{Action: "need_planner", Confidence: 0.92},
	}
}

func (f *fakeChokepointPort) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.requests)
}

type fakeCanvasPort struct {
	mu            sync.Mutex
	manifest      jscanvas.Manifest
	frameID       int64
	retiredReason []string
}

func (f *fakeCanvasPort) Manifest() jscanvas.Manifest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.manifest
}

func (f *fakeCanvasPort) LatestFrameID() int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.frameID
}

func (f *fakeCanvasPort) RetireActivePlan(reason string) {
	f.mu.Lock()
	f.retiredReason = append(f.retiredReason, reason)
	f.mu.Unlock()
}

func (f *fakeCanvasPort) retiredCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.retiredReason)
}

type fakeAmbientEvent struct {
	source    string
	reason    string
	text      string
	broadcast bool
}

type fakeTurnRunner struct {
	mu               sync.Mutex
	state            ingressRuntimeState
	stale            bool
	appendAccept     bool
	pointLabels      map[string]bool
	syncSpecs        []turnSpec
	syncResult       live.TurnResult
	syncErr          error
	dispatched       []turnSpec
	appended         []string
	appendedDeep     []bool
	interrupts       []string
	fastpathHits     []fastpath.Result
	excludedMem      []string
	linkedMem        [][2]string
	ambientEvents    []fakeAmbientEvent
	patched          [][2]string
	holdsAcquired    atomic.Int32
	holdsReleased    atomic.Int32
	nextSeq          atomic.Uint64
	nextGen          atomic.Uint64
	onInterrupt      func()
	onDispatch       func(spec turnSpec)
	onAmbientIgnored func(ev fakeAmbientEvent)
}

func newFakeTurnRunner() *fakeTurnRunner {
	return &fakeTurnRunner{
		state: ingressRuntimeState{
			Host:          &hostConn{hostID: "fake-host", platform: "darwin"},
			HasPlanner:    true,
			FastHandsMode: true,
			StopEpoch:     1,
		},
		syncResult:   live.TurnResult{Text: "Done.", CompletedNormally: true},
		appendAccept: true,
	}
}

func (r *fakeTurnRunner) RunSyncTurn(_ context.Context, spec turnSpec) (live.TurnResult, error) {
	r.mu.Lock()
	r.syncSpecs = append(r.syncSpecs, spec)
	res, err := r.syncResult, r.syncErr
	r.mu.Unlock()
	return res, err
}

func (r *fakeTurnRunner) DispatchTurn(_ context.Context, spec turnSpec) uint64 {
	gen := r.nextGen.Add(1)
	r.mu.Lock()
	r.dispatched = append(r.dispatched, spec)
	cb := r.onDispatch
	r.mu.Unlock()
	if cb != nil {
		cb(spec)
	}
	return gen
}

func (r *fakeTurnRunner) AppendActive(u utterance, _ uint64, deepReasoning bool) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.appendAccept {
		return false
	}
	r.appended = append(r.appended, u.Text)
	r.appendedDeep = append(r.appendedDeep, deepReasoning)
	return true
}

func (r *fakeTurnRunner) Interrupt(reason string, _ interruptScope) {
	r.mu.Lock()
	r.interrupts = append(r.interrupts, reason)
	cb := r.onInterrupt
	r.mu.Unlock()
	if cb != nil {
		cb()
	}
}

func (r *fakeTurnRunner) HoldMutations() func() {
	r.holdsAcquired.Add(1)
	var once sync.Once
	return func() {
		once.Do(func() {
			r.holdsReleased.Add(1)
		})
	}
}

func (r *fakeTurnRunner) HandleFastpath(_ context.Context, _ *hostConn, hit fastpath.Result, _ string, _ time.Time) {
	r.mu.Lock()
	r.fastpathHits = append(r.fastpathHits, hit)
	r.mu.Unlock()
}

func (r *fakeTurnRunner) ResolvePointControl(label string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.pointLabels[label]
}

func (r *fakeTurnRunner) ExcludeFromMemory(text string) {
	r.mu.Lock()
	r.excludedMem = append(r.excludedMem, text)
	r.mu.Unlock()
}

func (r *fakeTurnRunner) LinkMemoryText(raw, clean string) {
	r.mu.Lock()
	r.linkedMem = append(r.linkedMem, [2]string{raw, clean})
	r.mu.Unlock()
}

func (r *fakeTurnRunner) OnAmbientIgnored(
	source, reason, text string,
	_ time.Time,
	broadcast, _ bool,
	_ map[string]any,
) {
	ev := fakeAmbientEvent{source: source, reason: reason, text: text, broadcast: broadcast}
	r.mu.Lock()
	r.ambientEvents = append(r.ambientEvents, ev)
	cb := r.onAmbientIgnored
	r.mu.Unlock()
	if cb != nil {
		cb(ev)
	}
}

func (r *fakeTurnRunner) RuntimeState(hc *hostConn) ingressRuntimeState {
	r.mu.Lock()
	st := r.state
	r.mu.Unlock()
	if hc != nil {
		st.Host = hc
	}
	return st
}

func (r *fakeTurnRunner) StillCurrent(ctx context.Context, u *utterance, _ *live.TurnCommitGate) bool {
	if ctx != nil && ctx.Err() != nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stale {
		return false
	}
	if u != nil && u.StartStopEpoch != 0 && u.StartStopEpoch != r.state.StopEpoch {
		return false
	}
	return true
}

func (r *fakeTurnRunner) InitUtterance(u *utterance) {
	if u.IngressSeq == 0 {
		u.IngressSeq = r.nextSeq.Add(1)
	}
	if u.InitSafetyState == "" {
		r.mu.Lock()
		u.InitSafetyState = r.state.HostSafetyState
		r.mu.Unlock()
	}
}

func (r *fakeTurnRunner) PatchActiveDirective(oldChunk, newChunk string) bool {
	r.mu.Lock()
	r.patched = append(r.patched, [2]string{oldChunk, newChunk})
	r.mu.Unlock()
	return true
}

func newStandaloneTurnIngress(t *testing.T) (*TurnIngress, *fakeChokepointPort, *fakeCanvasPort, *fakeTurnRunner) {
	t.Helper()
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	fp := fastpath.NewMatcherWithClock(clock)
	gate := routing.NewUtteranceGate(fp, clock)
	cp := &fakeChokepointPort{
		enabled: true,
		domHash: "dom-hash-42",
		boxes:   []clickdriver.Box{{ID: "1", Label: "Save", Role: "button"}},
		voiceCtx: live.VoiceContext{
			Screen: "App: Notes",
			Goal:   "Active goal: Draft memo",
			Memory: "recent turns",
		},
	}
	canvas := &fakeCanvasPort{
		frameID: 99,
		manifest: jscanvas.Manifest{
			Active: true,
			Text:   "canvas-tail",
			Runs:   []jscanvas.SlotRef{{ID: "slot-1"}, {ID: "slot-2"}},
		},
	}
	runner := newFakeTurnRunner()
	ti := NewTurnIngress(TurnIngressConfig{
		Chokepoint: cp,
		Canvas:     canvas,
		Runner:     runner,
		Gate:       gate,
		Fastpath:   fp,
		Clock:      clock,
	})
	return ti, cp, canvas, runner
}

func TestTurnIngressRunSync_ChokepointFieldsAndDryRun(t *testing.T) {
	t.Parallel()

	t.Run("deep_score_and_question_only", func(t *testing.T) {
		t.Parallel()
		ti, cp, _, runner := newStandaloneTurnIngress(t)
		cp.evaluateFunc = func(_ context.Context, req clickdriver.ChokepointRequest) clickdriver.ChokepointDecision {
			if req.ActiveTurnRunning || req.FilterAmbient || req.IsPartial {
				t.Errorf("RunSync chokepoint flags must be false: active=%v filterAmbient=%v partial=%v",
					req.ActiveTurnRunning, req.FilterAmbient, req.IsPartial)
			}
			if !slices.Equal(req.SlotIDs, []string{"slot-1", "slot-2"}) {
				t.Errorf("SlotIDs = %v, want [slot-1 slot-2]", req.SlotIDs)
			}
			return clickdriver.ChokepointDecision{
				Status:             clickdriver.ChunkActNow,
				StatusConf:         0.95,
				NeedsDeepReasoning: 0.55,
				Prediction:         clickdriver.ClickPrediction{Action: "click", PickedLabel: "Save", Confidence: 0.94},
			}
		}

		res, err := ti.RunSync(context.Background(), "Click Save", RunCommandOptions{})
		if err != nil || res.Text != "Done." {
			t.Fatalf("RunSync = (%+v, %v), want Done./nil", res, err)
		}
		if len(runner.syncSpecs) != 1 {
			t.Fatalf("syncSpecs len = %d, want 1", len(runner.syncSpecs))
		}
		spec := runner.syncSpecs[0]
		if !spec.DeepReasoning || spec.DeepScore != 0.55 {
			t.Fatalf("DeepReasoning=%v DeepScore=%.2f, want true/0.55", spec.DeepReasoning, spec.DeepScore)
		}
		if spec.QuestionOnly {
			t.Fatal("QuestionOnly should be false for click action")
		}
		if spec.PrecomputedDecision == nil || spec.PrecomputedDecision.Action != "click" {
			t.Fatalf("PrecomputedDecision = %+v", spec.PrecomputedDecision)
		}
	})

	t.Run("question_only_and_ambient_ignore_never_dropped", func(t *testing.T) {
		t.Parallel()
		ti, cp, _, runner := newStandaloneTurnIngress(t)
		cp.evaluateFunc = func(_ context.Context, _ clickdriver.ChokepointRequest) clickdriver.ChokepointDecision {
			return clickdriver.ChokepointDecision{
				Status:     clickdriver.ChunkAmbientIgnore,
				StatusConf: 0.99,
				Prediction: clickdriver.ClickPrediction{Action: "done", NeedsReplyP: 0.90},
			}
		}
		if _, err := ti.RunSync(context.Background(), "What is the total?", RunCommandOptions{}); err != nil {
			t.Fatalf("RunSync: %v", err)
		}
		if len(runner.syncSpecs) != 1 || !runner.syncSpecs[0].QuestionOnly {
			t.Fatalf("expected RunSync to execute with QuestionOnly=true, got %+v", runner.syncSpecs)
		}
	})

	t.Run("dry_run_skips_chokepoint", func(t *testing.T) {
		t.Parallel()
		ti, cp, _, runner := newStandaloneTurnIngress(t)
		if _, err := ti.RunSync(context.Background(), "Click Save", RunCommandOptions{DryRun: true}); err != nil {
			t.Fatalf("RunSync(DryRun): %v", err)
		}
		if cp.callCount() != 0 {
			t.Fatalf("chokepoint calls = %d, want 0 for DryRun", cp.callCount())
		}
		if len(runner.syncSpecs) != 1 || !runner.syncSpecs[0].DryRun {
			t.Fatalf("expected DryRun spec forwarded, got %+v", runner.syncSpecs)
		}
	})

	t.Run("chokepoint_error_falls_back_to_run_sync_turn", func(t *testing.T) {
		t.Parallel()
		ti, cp, _, runner := newStandaloneTurnIngress(t)
		cp.evaluateFunc = func(_ context.Context, _ clickdriver.ChokepointRequest) clickdriver.ChokepointDecision {
			return clickdriver.ChokepointDecision{Err: errors.New("backend 503")}
		}
		res, err := ti.RunSync(context.Background(), "Open settings", RunCommandOptions{})
		if err != nil || res.Text != "Done." || len(runner.syncSpecs) != 1 {
			t.Fatalf(
				"expected fallback RunSyncTurn on chokepoint error, got res=%+v err=%v specs=%d",
				res,
				err,
				len(runner.syncSpecs),
			)
		}
	})
}

func TestTurnIngressRunSync_CancelStopAndStaleness(t *testing.T) {
	t.Parallel()

	t.Run("cancel_stop_retires_plan_and_interrupts", func(t *testing.T) {
		t.Parallel()
		ti, cp, canvas, runner := newStandaloneTurnIngress(t)
		cp.evaluateFunc = func(_ context.Context, _ clickdriver.ChokepointRequest) clickdriver.ChokepointDecision {
			return clickdriver.ChokepointDecision{Status: clickdriver.ChunkCancelStop, StatusConf: 0.97}
		}
		res, err := ti.RunSync(context.Background(), "Stop watching the build", RunCommandOptions{})
		if err != nil || res.Text != "Stopped." || !res.CompletedNormally {
			t.Fatalf("RunSync(cancel_stop) = (%+v, %v)", res, err)
		}
		if canvas.retiredCount() != 1 || len(runner.interrupts) != 1 || len(runner.syncSpecs) != 0 {
			t.Fatalf(
				"retired=%d interrupts=%v syncSpecs=%d",
				canvas.retiredCount(),
				runner.interrupts,
				len(runner.syncSpecs),
			)
		}
	})

	t.Run("stale_after_chokepoint_aborts", func(t *testing.T) {
		t.Parallel()
		ti, cp, _, runner := newStandaloneTurnIngress(t)
		cp.evaluateFunc = func(_ context.Context, _ clickdriver.ChokepointRequest) clickdriver.ChokepointDecision {
			runner.mu.Lock()
			runner.stale = true
			runner.mu.Unlock()
			return clickdriver.ChokepointDecision{Status: clickdriver.ChunkActNow, StatusConf: 0.95}
		}
		res, err := ti.RunSync(context.Background(), "Open settings", RunCommandOptions{})
		if !res.Cancelled || !errors.Is(err, errTurnAborted) || len(runner.syncSpecs) != 0 {
			t.Fatalf(
				"expected cancelled/errTurnAborted with 0 syncSpecs, got res=%+v err=%v specs=%d",
				res,
				err,
				len(runner.syncSpecs),
			)
		}
	})

	t.Run("canceled_context_returns_context_err", func(t *testing.T) {
		t.Parallel()
		ti, cp, _, runner := newStandaloneTurnIngress(t)
		ctx, cancel := context.WithCancel(context.Background())
		cp.evaluateFunc = func(_ context.Context, _ clickdriver.ChokepointRequest) clickdriver.ChokepointDecision {
			cancel()
			return clickdriver.ChokepointDecision{Status: clickdriver.ChunkActNow}
		}
		res, err := ti.RunSync(ctx, "Open settings", RunCommandOptions{})
		if !res.Cancelled || !errors.Is(err, context.Canceled) || len(runner.syncSpecs) != 0 {
			t.Fatalf(
				"expected cancelled/context.Canceled, got res=%+v err=%v specs=%d",
				res,
				err,
				len(runner.syncSpecs),
			)
		}
	})
}

func TestTurnIngressOnFinal_GateAndTier0Fastpath(t *testing.T) {
	t.Parallel()

	ti, cp, _, runner := newStandaloneTurnIngress(t)
	ctx := context.Background()

	// 1. Voice noise -> suppressed by UtteranceGate + excluded from memory, 0 chokepoint calls.
	out := ti.OnFinal(ctx, FinalInput{Text: "Hmm...", Source: routing.SourceVoiceSTT, FilterAmbient: true})
	if out.Status != routeHandled || !out.IgnoredAmbient {
		t.Fatalf("noise outcome = %+v, want handled+IgnoredAmbient", out)
	}
	if !slices.Contains(runner.excludedMem, "Hmm...") {
		t.Fatalf("expected voice noise excluded from memory, got %v", runner.excludedMem)
	}

	// 2. Third-party addressed chatter -> suppressed + excluded from memory, 0 chokepoint calls.
	out = ti.OnFinal(
		ctx,
		FinalInput{Text: "Hey Sarah, grab the keys", Source: routing.SourceVoiceSTT, FilterAmbient: true},
	)
	if out.Status != routeHandled || !out.IgnoredAmbient {
		t.Fatalf("third-party outcome = %+v, want handled+IgnoredAmbient", out)
	}
	if !slices.Contains(runner.excludedMem, "Hey Sarah, grab the keys") {
		t.Fatalf("expected third-party chatter excluded from memory, got %v", runner.excludedMem)
	}

	// 3. Tier-0 fastpath ("stop") -> HandleFastpath with 0 chokepoint calls.
	out = ti.OnFinal(ctx, FinalInput{Text: "stop", Source: routing.SourceTextTyped, FilterAmbient: false})
	if out.Status != routeHandled || len(runner.fastpathHits) != 1 || runner.fastpathHits[0].Kind != fastpath.KindStop {
		t.Fatalf("fastpath stop = out=%+v hits=%+v", out, runner.fastpathHits)
	}
	if cp.callCount() != 0 {
		t.Fatalf("expected 0 chokepoint calls across gate/fastpath cases, got %d", cp.callCount())
	}
}

func TestTurnIngressOnFinal_ChokepointDecisionsAndMemoryHooks(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("ambient_ignore_excludes_memory_and_broadcasts", func(t *testing.T) {
		t.Parallel()
		ti, cp, _, runner := newStandaloneTurnIngress(t)
		cp.evaluateFunc = func(_ context.Context, _ clickdriver.ChokepointRequest) clickdriver.ChokepointDecision {
			return clickdriver.ChokepointDecision{
				Status:     clickdriver.ChunkAmbientIgnore,
				StatusConf: 0.96,
				Prediction: clickdriver.ClickPrediction{Action: "need_planner", Confidence: 0.4},
			}
		}
		out := ti.OnFinal(
			ctx,
			FinalInput{Text: "did you see the game last night", Source: routing.SourceVoiceSTT, FilterAmbient: true},
		)
		if out.Status != routeHandled || !out.IgnoredAmbient || len(runner.dispatched) != 0 {
			t.Fatalf("out=%+v dispatched=%d", out, len(runner.dispatched))
		}
		if !slices.Contains(runner.excludedMem, "did you see the game last night") {
			t.Fatalf("excludedMem = %v", runner.excludedMem)
		}
		if len(runner.ambientEvents) != 1 || !runner.ambientEvents[0].broadcast {
			t.Fatalf("ambientEvents = %+v", runner.ambientEvents)
		}
	})

	t.Run("mid_turn_append_holds_mutations_and_appends", func(t *testing.T) {
		t.Parallel()
		ti, cp, _, runner := newStandaloneTurnIngress(t)
		runner.state.ActiveTurn = true
		runner.state.FastHandsActive = true
		runner.state.ActiveGoal = "Draft an email to Alice"
		cp.evaluateFunc = func(_ context.Context, req clickdriver.ChokepointRequest) clickdriver.ChokepointDecision {
			if runner.holdsAcquired.Load() != 1 || runner.holdsReleased.Load() != 0 {
				t.Errorf("expected active mutation hold during chokepoint: acquired=%d released=%d",
					runner.holdsAcquired.Load(), runner.holdsReleased.Load())
			}
			if !req.ActiveTurnRunning || strings.Contains(req.Goal, "Active goal: ") {
				t.Errorf(
					"expected ActiveTurnRunning=true and deduplicated Goal, got active=%v goal=%q",
					req.ActiveTurnRunning,
					req.Goal,
				)
			}
			return clickdriver.ChokepointDecision{
				Status:             clickdriver.ChunkAppendActive,
				StatusConf:         0.92,
				NeedsDeepReasoning: 0.65,
				Prediction:         clickdriver.ClickPrediction{Action: "need_planner", Confidence: 0.90},
			}
		}
		out := ti.OnFinal(
			ctx,
			FinalInput{Text: "also CC Bob on the email", Source: routing.SourceVoiceSTT, FilterAmbient: true},
		)
		if out.Status != routeHandled {
			t.Fatalf("out = %+v, want routeHandled", out)
		}
		if runner.holdsReleased.Load() != 1 {
			t.Fatalf(
				"mutation hold not released: acquired=%d released=%d",
				runner.holdsAcquired.Load(),
				runner.holdsReleased.Load(),
			)
		}
		if !slices.Equal(runner.appended, []string{"also CC Bob on the email"}) ||
			!slices.Equal(runner.appendedDeep, []bool{true}) {
			t.Fatalf("appended=%v deep=%v", runner.appended, runner.appendedDeep)
		}
		if len(runner.dispatched) != 0 {
			t.Fatalf("expected 0 new turns dispatched on append, got %d", len(runner.dispatched))
		}
	})

	t.Run("replace_active_ignores_shorthand_repeat_and_replaces_new_goal", func(t *testing.T) {
		t.Parallel()
		ti, cp, _, runner := newStandaloneTurnIngress(t)
		runner.state.ActiveTurn = true
		runner.state.FastHandsActive = true
		runner.state.ActiveGoal = "Open system settings and turn on dark mode across every display"
		cp.evaluateFunc = func(_ context.Context, _ clickdriver.ChokepointRequest) clickdriver.ChokepointDecision {
			return clickdriver.ChokepointDecision{
				Status:     clickdriver.ChunkReplaceActive,
				StatusConf: 0.93,
				Prediction: clickdriver.ClickPrediction{Action: "need_planner", Confidence: 0.90},
			}
		}

		// Shorthand repeat of active goal must be ignored without interrupting.
		out := ti.OnFinal(ctx, FinalInput{Text: "system settings", Source: routing.SourceVoiceSTT, FilterAmbient: true})
		if out.Status != routeHandled || len(runner.interrupts) != 0 || len(runner.dispatched) != 0 {
			t.Fatalf(
				"shorthand repeat should be ignored: out=%+v interrupts=%v dispatched=%d",
				out,
				runner.interrupts,
				len(runner.dispatched),
			)
		}

		// Distinct replacement goal must interrupt and dispatch.
		out = ti.OnFinal(
			ctx,
			FinalInput{
				Text:          "Switch to Calendar and create a lunch invite",
				Source:        routing.SourceVoiceSTT,
				FilterAmbient: true,
			},
		)
		if out.Status != routeHandled || len(runner.interrupts) != 1 || len(runner.dispatched) != 1 {
			t.Fatalf(
				"distinct replace should interrupt+dispatch: out=%+v interrupts=%v dispatched=%d",
				out,
				runner.interrupts,
				len(runner.dispatched),
			)
		}
	})

	t.Run("only_sure_words_replace_the_running_turn", func(t *testing.T) {
		t.Parallel()
		const held = "Save draft, do NOT deploy now."
		for name, tc := range map[string]struct {
			words  string
			status clickdriver.ChokepointStatus
			conf   float64
			risky  float64
			closed bool // the running turn takes no more words
			added  bool
		}{
			"not sure":                 {words: "Actually change replicas to 6.", status: clickdriver.ChunkReplaceActive, conf: 0.77, added: true},
			"not sure, many words":     {words: "Actually write six short lines about Security and make the first two red", status: clickdriver.ChunkReplaceActive, conf: 0.50, added: true},
			"not sure, held back":      {words: held, status: clickdriver.ChunkReplaceActive, conf: 0.56, added: true},
			"held back, called risky":  {words: held, status: clickdriver.ChunkReplaceActive, conf: 0.56, risky: 0.79, added: true},
			"sure":                     {words: "Wait, do the Security guidelines instead.", status: clickdriver.ChunkReplaceActive, conf: 0.78},
			"not sure, turn is ending": {words: "Actually change replicas to 6.", status: clickdriver.ChunkReplaceActive, conf: 0.50, closed: true},
			"stop, hardly sure":        {words: "Okay leave it", status: clickdriver.ChunkCancelStop, conf: 0.40},
		} {
			ti, cp, _, runner := newStandaloneTurnIngress(t)
			runner.state.ActiveTurn, runner.state.FastHandsActive, runner.appendAccept = true, true, !tc.closed
			runner.state.ActiveGoal = "Set the environment to Production, set replicas to 4 and enable Canary"
			cp.evaluateFunc = func(context.Context, clickdriver.ChokepointRequest) clickdriver.ChokepointDecision {
				return clickdriver.ChokepointDecision{
					Status: tc.status, StatusConf: tc.conf,
					Prediction: clickdriver.ClickPrediction{Action: "need_planner", Confidence: 0.90, RiskyProb: tc.risky},
				}
			}
			ti.OnFinal(ctx, FinalInput{Text: tc.words, Source: routing.SourceVoiceSTT, FilterAmbient: true})
			if added := slices.Equal(runner.appended, []string{tc.words}); added != tc.added || (len(runner.interrupts) == 0) != tc.added {
				t.Errorf("%s: added %v, interrupts %v, new turns %d; want added %v", name, runner.appended, runner.interrupts, len(runner.dispatched), tc.added)
			}
		}
	})

	t.Run("chokepoint_error_fails_closed_for_uncorroborated_ambient_voice", func(t *testing.T) {
		t.Parallel()
		ti, cp, _, runner := newStandaloneTurnIngress(t)
		cp.evaluateFunc = func(_ context.Context, _ clickdriver.ChokepointRequest) clickdriver.ChokepointDecision {
			return clickdriver.ChokepointDecision{Err: errors.New("timeout")}
		}
		ti.OnFinal(ctx, FinalInput{Text: "maybe check the oven", Source: routing.SourceVoiceSTT, FilterAmbient: true})
		if len(runner.dispatched) != 0 {
			t.Fatalf(
				"expected 0 turns dispatched when router unavailable without corroboration, got %d",
				len(runner.dispatched),
			)
		}
		if !slices.Contains(runner.excludedMem, "maybe check the oven") {
			t.Fatalf("expected unrouted ambient voice excluded from memory, got %v", runner.excludedMem)
		}
		if len(runner.ambientEvents) != 1 || runner.ambientEvents[0].reason != "router_unavailable" {
			t.Fatalf("ambientEvents = %+v", runner.ambientEvents)
		}
	})

	t.Run("live_voice_wake_word_links_raw_memory_text", func(t *testing.T) {
		t.Parallel()
		ti, cp, _, runner := newStandaloneTurnIngress(t)
		runner.state.WakeWordMode = true
		runner.state.WakeWord = "Hey ADK"
		cp.evaluateFunc = func(_ context.Context, _ clickdriver.ChokepointRequest) clickdriver.ChokepointDecision {
			return clickdriver.ChokepointDecision{
				Status:     clickdriver.ChunkAmbientIgnore,
				StatusConf: 0.96,
				Prediction: clickdriver.ClickPrediction{Action: "need_planner", Confidence: 0.3},
			}
		}
		out := ti.OnFinal(ctx, FinalInput{
			TurnSeq: 1, Text: "Hey ADK, did you see the game last night",
			Source: routing.SourceVoiceLive, FilterAmbient: true,
		})
		if out.Status != routeHandled || !out.IgnoredAmbient {
			t.Fatalf("out = %+v, want handled+IgnoredAmbient", out)
		}
		wantLink := [2]string{"Hey ADK, did you see the game last night", "did you see the game last night"}
		if !slices.Contains(runner.linkedMem, wantLink) {
			t.Fatalf("linkedMem = %v, want %v", runner.linkedMem, wantLink)
		}
		if !slices.Contains(runner.excludedMem, "did you see the game last night") {
			t.Fatalf("excludedMem = %v", runner.excludedMem)
		}
	})
}

func TestTurnIngressOnPartial_StopDebounceAndCancel(t *testing.T) {
	t.Parallel()

	t.Run("partial_stop_fires_after_debounce", func(t *testing.T) {
		t.Parallel()
		ti, _, canvas, runner := newStandaloneTurnIngress(t)
		ti.partialCommitDelay = 20 * time.Millisecond
		fired := make(chan struct{}, 1)
		runner.onInterrupt = func() {
			select {
			case fired <- struct{}{}:
			default:
			}
		}

		ti.OnPartial(PartialInput{TurnSeq: 1, Text: "Stop"})
		select {
		case <-fired:
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for partial_voice_stop")
		}
		if canvas.retiredCount() != 1 {
			t.Fatalf("retiredCount = %d, want 1", canvas.retiredCount())
		}
	})

	t.Run("continuation_cancels_partial_stop", func(t *testing.T) {
		t.Parallel()
		ti, cp, canvas, runner := newStandaloneTurnIngress(t)
		cp.enabled = false
		ti.partialCommitDelay = 40 * time.Millisecond

		ti.OnPartial(PartialInput{TurnSeq: 1, Text: "Stop"})
		ti.OnPartial(PartialInput{TurnSeq: 1, Text: "Stop the music player"})
		time.Sleep(80 * time.Millisecond)

		runner.mu.Lock()
		nInt := len(runner.interrupts)
		runner.mu.Unlock()
		if nInt != 0 || canvas.retiredCount() != 0 {
			t.Fatalf("continuation should cancel partial stop: interrupts=%d retired=%d", nInt, canvas.retiredCount())
		}
	})

	t.Run("stale_partial_is_ignored", func(t *testing.T) {
		t.Parallel()
		ti, cp, _, runner := newStandaloneTurnIngress(t)
		ti.partialCommitDelay = 15 * time.Millisecond
		ti.OnPartial(PartialInput{TurnSeq: 1, Text: "Stop", StaleFn: func() bool { return true }})
		time.Sleep(40 * time.Millisecond)
		if cp.callCount() != 0 || len(runner.interrupts) != 0 {
			t.Fatalf("stale partial must not fire: cp=%d interrupts=%d", cp.callCount(), len(runner.interrupts))
		}
	})
}

func TestTurnIngressOnPartial_DecisionStreamingAndConsumeFinal(t *testing.T) {
	t.Parallel()

	t.Run("streams_first_sentence_and_only_evaluates_trailing_suffix_on_final", func(t *testing.T) {
		t.Parallel()
		ti, cp, _, runner := newStandaloneTurnIngress(t)
		ti.partialCommitDelay = 15 * time.Millisecond

		dispatchedCh := make(chan string, 2)
		runner.onDispatch = func(spec turnSpec) {
			dispatchedCh <- spec.Text
		}
		cp.evaluateFunc = func(_ context.Context, req clickdriver.ChokepointRequest) clickdriver.ChokepointDecision {
			return clickdriver.ChokepointDecision{
				Status:          clickdriver.ChunkActNow,
				StatusConf:      0.95,
				PartialSafeFire: true,
				Prediction:      clickdriver.ClickPrediction{Action: "need_planner", Confidence: 0.92},
			}
		}

		ti.OnPartial(PartialInput{TurnSeq: 5, Text: "Open the calendar app."})
		select {
		case got := <-dispatchedCh:
			if got != "Open the calendar app." {
				t.Fatalf("streamed chunk = %q, want %q", got, "Open the calendar app.")
			}
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for streamed partial sentence dispatch")
		}

		ti.OnFinal(context.Background(), FinalInput{
			TurnSeq: 5, Text: "Open the calendar app. Create a lunch event.",
			Source: routing.SourceVoiceLive, FilterAmbient: true,
		})
		select {
		case got := <-dispatchedCh:
			if got != "Create a lunch event." {
				t.Fatalf("trailing final suffix = %q, want %q", got, "Create a lunch event.")
			}
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for trailing final suffix dispatch")
		}
	})

	t.Run("ignored_streaming_chunk_excludes_final_from_memory_and_reevaluates_asr_fix", func(t *testing.T) {
		t.Parallel()
		ti, cp, _, runner := newStandaloneTurnIngress(t)
		ti.partialCommitDelay = 15 * time.Millisecond

		ignoredCh := make(chan fakeAmbientEvent, 1)
		runner.onAmbientIgnored = func(ev fakeAmbientEvent) {
			select {
			case ignoredCh <- ev:
			default:
			}
		}
		cp.evaluateFunc = func(_ context.Context, req clickdriver.ChokepointRequest) clickdriver.ChokepointDecision {
			if strings.Contains(req.Transcript, "file") {
				return clickdriver.ChokepointDecision{
					Status:     clickdriver.ChunkActNow,
					StatusConf: 0.96,
					Prediction: clickdriver.ClickPrediction{Action: "need_planner", Confidence: 0.93},
				}
			}
			return clickdriver.ChokepointDecision{
				Status:     clickdriver.ChunkAmbientIgnore,
				StatusConf: 0.96,
				Prediction: clickdriver.ClickPrediction{Action: "need_planner", Confidence: 0.3},
			}
		}

		// Case 1: unchanged ambient final excludes full utterance from memory without re-dispatching.
		ti.OnPartial(PartialInput{TurnSeq: 10, Text: "Did you see the game tonight."})
		select {
		case ev := <-ignoredCh:
			if ev.broadcast {
				t.Fatal("partial ambient ignore must not broadcast to HUD")
			}
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for partial ambient ignore")
		}
		ti.OnFinal(context.Background(), FinalInput{
			TurnSeq: 10, Text: "Did you see the game tonight.",
			Source: routing.SourceVoiceLive, FilterAmbient: true,
		})
		runner.mu.Lock()
		nDisp := len(runner.dispatched)
		excl := append([]string(nil), runner.excludedMem...)
		runner.mu.Unlock()
		if nDisp != 0 || !slices.Contains(excl, "Did you see the game tonight.") {
			t.Fatalf("expected 0 dispatches and full utterance excluded from memory, got disp=%d excl=%v", nDisp, excl)
		}

		// Case 2: ASR-corrected ambient chunk ("fire" -> "file") is re-evaluated on final and dispatched!
		ti.OnPartial(PartialInput{TurnSeq: 12, Text: "The fire was generated on disk."})
		select {
		case <-ignoredCh:
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for second partial ambient ignore")
		}
		ti.OnFinal(context.Background(), FinalInput{
			TurnSeq: 12, Text: "The file was generated on disk.",
			Source: routing.SourceVoiceLive, FilterAmbient: true,
		})
		runner.mu.Lock()
		dispatched := append([]turnSpec(nil), runner.dispatched...)
		runner.mu.Unlock()
		if len(dispatched) != 1 || dispatched[0].Text != "The file was generated on disk." {
			t.Fatalf("expected ASR-corrected ambient chunk re-evaluated & dispatched, got %+v", dispatched)
		}
	})
}

func TestTurnIngress_PartialAppendActiveQuestionDoneDoesNotKillActiveTurn(t *testing.T) {
	t.Parallel()
	ti, cp, _, runner := newStandaloneTurnIngress(t)
	runner.state.ActiveTurn = true
	runner.state.ActiveGoal = "Can you go in the channel rack?"
	runner.appendAccept = true

	evaluated := make(chan struct{}, 2)
	cp.evaluateFunc = func(_ context.Context, _ clickdriver.ChokepointRequest) clickdriver.ChokepointDecision {
		select {
		case evaluated <- struct{}{}:
		default:
		}
		return clickdriver.ChokepointDecision{
			Status:     clickdriver.ChunkAppendActive,
			StatusConf: 0.88,
			Prediction: clickdriver.ClickPrediction{
				Action:      "done",
				Confidence:  0.80,
				NeedsReplyP: 0.70,
				RiskyProb:   0.01,
			},
		}
	}

	ti.OnPartial(PartialInput{
		TurnSeq: 15,
		Text:    "of pattern one?",
	})
	select {
	case <-evaluated:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for partial chokepoint evaluation")
	}
	// Let handleDecisionStreamingPartial finish processing the verdict.
	time.Sleep(50 * time.Millisecond)

	runner.mu.Lock()
	interrupts := append([]string(nil), runner.interrupts...)
	runner.mu.Unlock()
	if len(interrupts) != 0 {
		t.Fatalf(
			"partial ChunkAppendActive + action=done must NOT voice_stop active turn, got interrupts=%v",
			interrupts,
		)
	}
}

func TestTurnIngress_PartialAppendActiveRiskyDoesNotKillActiveTurn(t *testing.T) {
	t.Parallel()
	ti, cp, _, runner := newStandaloneTurnIngress(t)
	runner.state.ActiveTurn = true
	runner.state.ActiveGoal = "Draft an email to Alice"
	runner.appendAccept = true

	evaluated := make(chan struct{}, 2)
	cp.evaluateFunc = func(_ context.Context, _ clickdriver.ChokepointRequest) clickdriver.ChokepointDecision {
		select {
		case evaluated <- struct{}{}:
		default:
		}
		return clickdriver.ChokepointDecision{
			Status:     clickdriver.ChunkAppendActive,
			StatusConf: 0.85,
			Prediction: clickdriver.ClickPrediction{
				Action:     "click",
				Confidence: 0.78,
				RiskyProb:  0.45, // in [0.30, 0.60)
			},
		}
	}

	ti.OnPartial(PartialInput{
		TurnSeq: 16,
		Text:    "and send it after review.",
	})
	select {
	case <-evaluated:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for partial chokepoint evaluation")
	}
	time.Sleep(50 * time.Millisecond)

	runner.mu.Lock()
	interrupts := append([]string(nil), runner.interrupts...)
	runner.mu.Unlock()
	if len(interrupts) != 0 {
		t.Fatalf(
			"partial ChunkAppendActive with RiskyProb in [0.30,0.60) must NOT voice_stop active turn, got interrupts=%v",
			interrupts,
		)
	}
}

func TestTurnIngress_RepeatedMultiWordFinalsAllDispatchCleanly(t *testing.T) {
	t.Parallel()
	ti, cp, _, runner := newStandaloneTurnIngress(t)
	cp.evaluateFunc = func(_ context.Context, _ clickdriver.ChokepointRequest) clickdriver.ChokepointDecision {
		return clickdriver.ChokepointDecision{
			Status:     clickdriver.ChunkActNow,
			StatusConf: 0.92,
			Prediction: clickdriver.ClickPrediction{Action: "canvas_act", Confidence: 0.90},
		}
	}

	cmds := []string{
		"Click the next button.",
		"Click the next button.",
		"Click the next button.",
		"Click the next button.",
		"Open the settings panel.",
		"Click the next button.",
	}
	for i, cmd := range cmds {
		ti.OnFinal(context.Background(), FinalInput{
			TurnSeq:       uint64(100 + i),
			Text:          cmd,
			Source:        routing.SourceVoiceLive,
			FilterAmbient: true,
		})
	}

	runner.mu.Lock()
	dispatched := append([]turnSpec(nil), runner.dispatched...)
	runner.mu.Unlock()
	if len(dispatched) != len(cmds) {
		t.Fatalf(
			"expected all %d repeated/ABA commands dispatched, got %d: %+v",
			len(cmds),
			len(dispatched),
			dispatched,
		)
	}
	for i, want := range cmds {
		if dispatched[i].Text != want {
			t.Fatalf("dispatched[%d] = %q, want %q", i, dispatched[i].Text, want)
		}
	}
}

func TestTurnIngressDispatchesChokepointQuickAction(t *testing.T) {
	runner := newFakeTurnRunner()
	riskyP := 0.02
	cp := &fakeChokepointPort{
		enabled: true,
		evaluateFunc: func(_ context.Context, _ clickdriver.ChokepointRequest) clickdriver.ChokepointDecision {
			return clickdriver.ChokepointDecision{
				Status:          clickdriver.ChunkActNow,
				StatusConf:      0.95,
				QuickAction:     "volume_down",
				QuickActionProb: 0.95,
				Prediction: clickdriver.ClickPrediction{
					Action:     "need_planner",
					Confidence: 0.90,
					RiskyProb:  riskyP,
				},
			}
		},
	}
	ti := NewTurnIngress(TurnIngressConfig{
		Chokepoint: cp,
		Canvas:     &fakeCanvasPort{},
		Runner:     runner,
	})
	out := ti.OnFinal(context.Background(), FinalInput{
		Text:          "Could you lower the volume please?",
		Source:        "voice_stt",
		FilterAmbient: true,
		Host:          runner.state.Host,
	})
	if out.Status != routeHandled || len(runner.fastpathHits) != 1 || runner.fastpathHits[0].Label != "volume down" ||
		len(runner.dispatched) != 0 {
		t.Fatalf(
			"expected volume_down fastpath without planner dispatch, got out=%+v hits=%+v dispatched=%d",
			out,
			runner.fastpathHits,
			len(runner.dispatched),
		)
	}

	// Risky prediction must NOT fire blind quick_action.
	runner.fastpathHits = nil
	runner.dispatched = nil
	riskyP = 0.85
	_ = ti.OnFinal(context.Background(), FinalInput{
		Text:          "Could you lower the volume please?",
		Source:        "voice_stt",
		FilterAmbient: true,
		Host:          runner.state.Host,
	})
	if len(runner.fastpathHits) != 0 {
		t.Fatalf("risky chokepoint must not fire quick_action, got hits=%+v", runner.fastpathHits)
	}

	// Confident click on a visible UI control must NOT be hijacked by quick_action.
	riskyP = 0.02
	cp.evaluateFunc = func(_ context.Context, _ clickdriver.ChokepointRequest) clickdriver.ChokepointDecision {
		return clickdriver.ChokepointDecision{
			Status:          clickdriver.ChunkActNow,
			StatusConf:      0.95,
			QuickAction:     "browser_back",
			QuickActionProb: 0.90,
			Prediction: clickdriver.ClickPrediction{
				Action:      "click",
				PickedLabel: "Back",
				Confidence:  0.96,
				RiskyProb:   0.02,
			},
		}
	}
	runner.fastpathHits = nil
	runner.dispatched = nil
	_ = ti.OnFinal(context.Background(), FinalInput{
		Text:          "go back one screen",
		Source:        "voice_stt",
		FilterAmbient: true,
		Host:          runner.state.Host,
	})
	if len(runner.fastpathHits) != 0 || len(runner.dispatched) == 0 {
		t.Fatalf(
			"confident UI click must dispatch turn instead of quick_action: hits=%+v dispatched=%d",
			runner.fastpathHits,
			len(runner.dispatched),
		)
	}
}

func TestTurnIngressOnFinal_ActiveTurnVoiceNoiseRespectsSTTLanguages(t *testing.T) {
	// 1. Default English-only STT during an active turn: Devanagari cough hallucination
	// must be dropped locally before HoldMutations / chokepoint (0 calls, 0 interrupts, 0 appends).
	t.Setenv("ADK_COMPUTER_USE_STT_LANGUAGES", "")
	ti, cp, _, runner := newStandaloneTurnIngress(t)
	runner.state.ActiveTurn = true
	runner.state.FastHandsActive = true

	out := ti.OnFinal(context.Background(), FinalInput{
		Text:          "हम्म",
		Source:        "voice_stt",
		FilterAmbient: true,
		Host:          runner.state.Host,
	})
	if out.Status != routeHandled || !out.IgnoredAmbient {
		t.Fatalf("English-only active turn 'हम्म': got out=%+v, want IgnoredAmbient=true", out)
	}
	if cp.callCount() != 0 {
		t.Fatalf("expected 0 chokepoint calls for English-only active turn noise, got %d", cp.callCount())
	}
	if runner.holdsAcquired.Load() != 0 {
		t.Fatalf("expected 0 HoldMutations acquisitions for English-only active turn noise, got %d", runner.holdsAcquired.Load())
	}
	runner.mu.Lock()
	nInterrupts, nAppends, nDispatched := len(runner.interrupts), len(runner.appended), len(runner.dispatched)
	runner.mu.Unlock()
	if nInterrupts != 0 || nAppends != 0 || nDispatched != 0 {
		t.Fatalf("expected 0 interrupts/appends/dispatches, got interrupts=%d appends=%d dispatched=%d",
			nInterrupts, nAppends, nDispatched)
	}

	// 2. Under ADK_COMPUTER_USE_STT_LANGUAGES=auto during an active turn: short non-Latin
	// stop/barge-in ("Стоп!") must NOT be dropped as voice_noise and must reach the chokepoint.
	t.Setenv("ADK_COMPUTER_USE_STT_LANGUAGES", "auto")
	tiAuto, cpAuto, _, runnerAuto := newStandaloneTurnIngress(t)
	runnerAuto.state.ActiveTurn = true
	runnerAuto.state.FastHandsActive = true
	cpAuto.evaluateFunc = func(_ context.Context, _ clickdriver.ChokepointRequest) clickdriver.ChokepointDecision {
		return clickdriver.ChokepointDecision{
			Status:     clickdriver.ChunkCancelStop,
			StatusConf: 0.99,
		}
	}

	outAuto := tiAuto.OnFinal(context.Background(), FinalInput{
		Text:          "Стоп!",
		Source:        "voice_stt",
		FilterAmbient: true,
		Host:          runnerAuto.state.Host,
	})
	if outAuto.IgnoredAmbient {
		t.Fatalf("auto active turn 'Стоп!' must not be ignored as ambient: out=%+v", outAuto)
	}
	if cpAuto.callCount() != 1 {
		t.Fatalf("expected 1 chokepoint call for auto active turn 'Стоп!', got %d", cpAuto.callCount())
	}
	runnerAuto.mu.Lock()
	autoInterrupts := len(runnerAuto.interrupts)
	runnerAuto.mu.Unlock()
	if autoInterrupts == 0 {
		t.Fatalf("expected active turn to be interrupted on chokepoint ChunkStop for 'Стоп!'")
	}
}
