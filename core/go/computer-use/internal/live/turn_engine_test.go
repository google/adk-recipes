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
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/genai"

	"github.com/google/adk-recipes/core/go/computer-use/internal/actions"
	"github.com/google/adk-recipes/core/go/computer-use/internal/decisions"
	"github.com/google/adk-recipes/core/go/computer-use/internal/desktop"
	"github.com/google/adk-recipes/core/go/computer-use/internal/jscanvas"
)

func newTestTurnEngine(t *testing.T, goal string, opts TurnOptions) (*TurnEngine, *Planner, *SessionContext) {
	t.Helper()
	sc := NewSessionContext()
	mb := NewFrameMailbox()
	_, _ = mb.Update(1, 640, 400, makeTestJPEG(t, 640, 400, 1))
	p := NewPlanner(Config{
		Mailbox:        mb,
		SessionContext: sc,
	})
	e := newTurnEngine(p, context.Background(), goal, opts)
	e.turnCtx, e.cancel = context.WithCancel(e.parentCtx)
	t.Cleanup(func() { e.cancel() })
	e.inbox = NewTurnInbox(true)
	t.Cleanup(func() { e.inbox.Close() })
	e.workingMem = p.resolveWorkingMemory(opts.EpisodeID)
	e.complexModel = DefaultComplexModel
	e.baseModel = FlashLiteMiddleModel
	e.modelName = FlashLiteMiddleModel
	e.curStepAtomic.Store(2)
	e.steps = 2
	e.tl = turnLedger{
		MutatingSteps:        2,
		MutateSeq:            2,
		PostJSClickedTargets: make(map[string]int),
	}
	e.tl.MutateSeqAtomic.Store(2)
	return e, p, sc
}

func TestTurnEngineApplySupervisorVerdict_AsyncMonitorAndQuickCheck(t *testing.T) {
	t.Parallel()

	t.Run("async_monitor_complete_aborts_step_and_audit", func(t *testing.T) {
		t.Parallel()
		e, _, _ := newTestTurnEngine(t, "fill the form", TurnOptions{})
		var stepAborted, auditAborted int
		e.sup.stepAbort = func(seq int) bool { stepAborted = seq; return true }
		e.sup.auditAbort = func(seq int) bool { auditAborted = seq; return true }
		e.sup.sawUnresolvedGuidance = true

		e.applySupervisorVerdict(supervisorVerdictInput{
			Source:            verdictSourceAsyncMonitor,
			Mode:              "monitor",
			Reply:             "COMPLETE",
			CapturedStep:      2,
			CapturedMutateSeq: 2,
			CapturedGoalEpoch: 0,
			CapturedFrameID:   42,
		})

		if e.sup.completeFrameID != 42 || e.sup.completeMutateSeq != 2 {
			t.Fatalf(
				"expected completeFrameID=42 completeMutateSeq=2, got %d/%d",
				e.sup.completeFrameID,
				e.sup.completeMutateSeq,
			)
		}
		if e.sup.sawUnresolvedGuidance {
			t.Fatalf("expected sawUnresolvedGuidance cleared on COMPLETE")
		}
		if stepAborted != 2 || auditAborted != 2 {
			t.Fatalf(
				"expected both abort callbacks invoked with seq=2, got step=%d audit=%d",
				stepAborted,
				auditAborted,
			)
		}
	})

	t.Run("async_monitor_complete_ignores_stale_seq_epoch_and_mid_veto", func(t *testing.T) {
		t.Parallel()
		e, _, _ := newTestTurnEngine(t, "fill the form", TurnOptions{})
		// Stale mutateSeq
		e.applySupervisorVerdict(supervisorVerdictInput{
			Source:            verdictSourceAsyncMonitor,
			Mode:              "monitor",
			Reply:             "COMPLETE",
			CapturedMutateSeq: 1,
			CapturedGoalEpoch: 0,
			CapturedFrameID:   10,
		})
		if e.sup.completeMutateSeq != 0 {
			t.Fatalf("stale COMPLETE must not set completeMutateSeq, got %d", e.sup.completeMutateSeq)
		}
		// Epoch mismatch
		e.goalEpoch.Store(3)
		e.applySupervisorVerdict(supervisorVerdictInput{
			Source:            verdictSourceAsyncMonitor,
			Mode:              "monitor",
			Reply:             "COMPLETE",
			CapturedMutateSeq: 2,
			CapturedGoalEpoch: 2,
			CapturedFrameID:   11,
		})
		if e.sup.completeMutateSeq != 0 {
			t.Fatalf("mismatched epoch COMPLETE must be ignored, got %d", e.sup.completeMutateSeq)
		}
		// Mid veto recovery
		e.totalSupervisorVetoes.Store(1)
		e.applySupervisorVerdict(supervisorVerdictInput{
			Source:            verdictSourceAsyncMonitor,
			Mode:              "monitor",
			Reply:             "COMPLETE",
			CapturedMutateSeq: 2,
			CapturedGoalEpoch: 3,
			CapturedFrameID:   12,
		})
		if e.sup.completeMutateSeq != 0 {
			t.Fatalf("mid-veto COMPLETE must be ignored, got %d", e.sup.completeMutateSeq)
		}
	})

	t.Run("async_monitor_stale_guidance_synthesizes_after_two_discards", func(t *testing.T) {
		t.Parallel()
		e, _, _ := newTestTurnEngine(t, "save document", TurnOptions{})
		e.curStepAtomic.Store(6)
		e.tl.MutateSeq = 5
		e.tl.MutateSeqAtomic.Store(5)

		for i := 0; i < 2; i++ {
			e.applySupervisorVerdict(supervisorVerdictInput{
				Source:            verdictSourceAsyncMonitor,
				Mode:              "monitor",
				Reply:             "GUIDANCE: Click Save now",
				CapturedStep:      1,
				CapturedMutateSeq: 1,
				CapturedGoalEpoch: 0,
			})
		}
		if !e.sup.pendingIsSynthetic || !e.sup.sawUnresolvedGuidance ||
			!strings.Contains(e.sup.pendingGuidance, "Two consecutive background supervisor checks") {
			t.Fatalf("expected synthetic guidance after 2 stale discards, got pending=%q synthetic=%v unresolved=%v",
				e.sup.pendingGuidance, e.sup.pendingIsSynthetic, e.sup.sawUnresolvedGuidance)
		}
	})

	t.Run("agile_tactician_enforces_freshness_ttl", func(t *testing.T) {
		t.Parallel()
		e, _, _ := newTestTurnEngine(t, "dodge obstacles", TurnOptions{})
		e.curStepAtomic.Store(3)

		// Fresh plan accepted
		e.applySupervisorVerdict(supervisorVerdictInput{
			Source:            verdictSourceAgileTactician,
			Mode:              "agile_tactician",
			Reply:             "PLAN: Move to lane 2 at (400, 300)",
			CapturedStep:      2,
			CapturedMutateSeq: 2,
			CapturedGoalEpoch: 0,
			LaunchedAt:        time.Now(),
		})
		if !strings.Contains(e.sup.pendingGuidance, "[SYSTEM-2 STRATEGIC PRIORITY") {
			t.Fatalf("expected fresh agile_tactician guidance stored, got %q", e.sup.pendingGuidance)
		}

		// Stale (>2.5s old) rejected
		e.sup.pendingGuidance = ""
		e.applySupervisorVerdict(supervisorVerdictInput{
			Source:            verdictSourceAgileTactician,
			Mode:              "agile_tactician",
			Reply:             "PLAN: Old move",
			CapturedStep:      2,
			CapturedMutateSeq: 2,
			CapturedGoalEpoch: 0,
			LaunchedAt:        time.Now().Add(-5 * time.Second),
		})
		if e.sup.pendingGuidance != "" {
			t.Fatalf("expected stale agile_tactician guidance discarded, got %q", e.sup.pendingGuidance)
		}
	})

	t.Run("quick_check_complete_approves_exit_audit", func(t *testing.T) {
		t.Parallel()
		e, _, _ := newTestTurnEngine(t, "open settings", TurnOptions{})
		var auditAborted int
		e.sup.auditAbort = func(seq int) bool { auditAborted = seq; return true }
		lf := &LatestFrame{FrameID: 7}

		e.applySupervisorVerdict(supervisorVerdictInput{
			Source:             verdictSourceQuickCheck,
			Mode:               "audit",
			Reply:              "COMPLETE",
			CapturedStep:       2,
			CapturedMutateSeq:  2,
			CapturedGoalEpoch:  0,
			QuickApprovedFrame: lf,
		})
		if e.sup.quickApprovedMutateSeq != 2 || e.sup.quickApprovedFrame != lf || auditAborted != 2 {
			t.Fatalf("expected quick_check COMPLETE approval, got seq=%d frame=%v abort=%d",
				e.sup.quickApprovedMutateSeq, e.sup.quickApprovedFrame, auditAborted)
		}
	})
}

func TestTurnEngineApplySupervisorVerdict_SyncAuditsAndRescue(t *testing.T) {
	t.Parallel()

	t.Run("post_super_batch_complete_and_guidance", func(t *testing.T) {
		t.Parallel()
		e, _, _ := newTestTurnEngine(t, "format rows", TurnOptions{})
		e.postSuperBatchSteps = 2

		// Guidance sets continueVetoed on CONTINUE
		e.applySupervisorVerdict(supervisorVerdictInput{
			Source: verdictSourcePostSuperBatch,
			Mode:   "monitor",
			Reply:  "CONTINUE: Row 3 is still unformatted",
			Step:   2,
		})
		if !e.sup.sawUnresolvedGuidance || !e.sup.continueVetoed ||
			e.sup.pendingGuidance != "Row 3 is still unformatted" {
			t.Fatalf("expected unresolved CONTINUE guidance, got %+v", e.sup.pendingGuidance)
		}

		// COMPLETE suppressed when awaiting verbal reply
		outSuppressed := e.applySupervisorVerdict(supervisorVerdictInput{
			Source:         verdictSourcePostSuperBatch,
			Mode:           "monitor",
			Reply:          "COMPLETE",
			AwaitingVerbal: true,
			Step:           2,
		})
		if outSuppressed.Complete {
			t.Fatalf("expected post_super_batch COMPLETE suppressed while awaiting verbal answer")
		}

		// COMPLETE accepted when clear
		outDone := e.applySupervisorVerdict(supervisorVerdictInput{
			Source: verdictSourcePostSuperBatch,
			Mode:   "monitor",
			Reply:  "COMPLETE",
			Step:   2,
		})
		if !outDone.Complete || !e.tl.CompletedNormally {
			t.Fatalf("expected post_super_batch COMPLETE to finish turn, got %+v", outDone)
		}
	})

	t.Run("diagnostic_rescue_guidance_resets_streaks_and_escalates", func(t *testing.T) {
		t.Parallel()
		e, _, _ := newTestTurnEngine(t, "click deploy", TurnOptions{})
		e.noVisualChangeStreak = 3
		e.repeatBatchStrikes = 2

		out := e.applySupervisorVerdict(supervisorVerdictInput{
			Source: verdictSourceDiagnosticRescue,
			Mode:   "monitor",
			Reply:  "GUIDANCE: Dismiss the blocking toast first",
			Step:   3,
		})
		if !out.Rescued || !out.Escalated || e.modelName != e.complexModel {
			t.Fatalf("expected diagnostic rescue + escalation, got out=%+v model=%s", out, e.modelName)
		}
		if e.noVisualChangeStreak != 0 || e.repeatBatchStrikes != 0 {
			t.Fatalf("expected stuck streaks reset to 0, got %d/%d", e.noVisualChangeStreak, e.repeatBatchStrikes)
		}
		if !strings.Contains(e.sup.pendingGuidance, "[DIAGNOSTIC RESCUE") {
			t.Fatalf("expected diagnostic rescue prefix, got %q", e.sup.pendingGuidance)
		}
	})

	t.Run("pre_exit_audit_overrides_complete_with_late_monitor_guidance", func(t *testing.T) {
		t.Parallel()
		e, _, _ := newTestTurnEngine(t, "submit form", TurnOptions{})
		e.tl.FinalText = "Submitted."
		e.prevStepRichShellOutput = true
		e.sup.pendingGuidance = "The Submit button is still enabled — click Submit"
		e.sup.pendingMutateSeq = 2
		e.sup.sawUnresolvedGuidance = true

		out := e.applySupervisorVerdict(supervisorVerdictInput{
			Source:     verdictSourcePreExitAudit,
			Mode:       "audit",
			Reply:      "COMPLETE",
			Step:       2,
			AuditFrame: makeTestJPEG(t, 64, 64, 2),
		})
		if !out.Continue || !out.SupervisorVeto || out.Complete {
			t.Fatalf("expected late monitor guidance to override COMPLETE into CONTINUE veto, got %+v", out)
		}
		if e.totalSupervisorVetoes.Load() != 1 || e.consecutiveSupervisorVeto != 1 {
			t.Fatalf("expected veto counts 1/1, got %d/%d", e.totalSupervisorVetoes.Load(), e.consecutiveSupervisorVeto)
		}
		if e.modelName != e.complexModel || e.tl.FinalText != "" || e.prevStepRichShellOutput {
			t.Fatalf(
				"expected escalation, cleared FinalText, and reset prevStepRichShellOutput; got model=%s text=%q rich=%v",
				e.modelName,
				e.tl.FinalText,
				e.prevStepRichShellOutput,
			)
		}
		if len(e.contents) == 0 {
			t.Fatalf("expected veto user turn appended to contents")
		}
	})

	t.Run("pre_exit_audit_blocks_degraded_fallback_complete_while_unresolved", func(t *testing.T) {
		t.Parallel()
		e, _, _ := newTestTurnEngine(t, "submit form", TurnOptions{})
		e.sup.sawUnresolvedGuidance = true
		e.sup.lastMonitorGuidance = "Item 4 is missing"

		out := e.applySupervisorVerdict(supervisorVerdictInput{
			Source:           verdictSourcePreExitAudit,
			Mode:             "audit",
			Reply:            "COMPLETE",
			DegradedFallback: true,
			Step:             2,
		})
		if !out.Continue || !out.SupervisorVeto || out.Detail != "Item 4 is missing" {
			t.Fatalf("expected degraded fallback COMPLETE blocked with lastMonitorGuidance, got %+v", out)
		}
	})

	t.Run("pre_exit_audit_complete_sets_exit_path", func(t *testing.T) {
		t.Parallel()
		e, _, _ := newTestTurnEngine(t, "submit form", TurnOptions{})
		out := e.applySupervisorVerdict(supervisorVerdictInput{
			Source: verdictSourcePreExitAudit,
			Mode:   "audit",
			Reply:  "DONE",
			Step:   2,
		})
		if !out.Complete || e.tl.ExitPath != "supervisor_complete" || !e.tl.CompletedNormally {
			t.Fatalf(
				"expected supervisor_complete, got out=%+v exitPath=%q done=%v",
				out,
				e.tl.ExitPath,
				e.tl.CompletedNormally,
			)
		}
	})

	t.Run("post_settle_strict_fallback_audit_continues_on_unknown_verdict", func(t *testing.T) {
		t.Parallel()
		e, _, _ := newTestTurnEngine(t, "drag box", TurnOptions{})
		e.sup.completeMutateSeq = 2
		out := e.applySupervisorVerdict(supervisorVerdictInput{
			Source:              verdictSourcePostSettleAudit,
			Mode:                "audit",
			ExitSource:          "early_exit",
			Reply:               "GUIDANCE: Box is still misaligned",
			Step:                2,
			StrictFallbackAudit: true,
		})
		if !out.Continue || !strings.Contains(out.Note, "[POST-SETTLE CHECK]: Box is still misaligned") {
			t.Fatalf("expected post-settle continue note, got %+v", out)
		}
		if e.sup.completeMutateSeq != 0 {
			t.Fatalf("expected monitor complete reset on post-settle continue")
		}
	})
}

func TestTurnEngineAbsorbLiveDirectives(t *testing.T) {
	t.Parallel()

	e, _, _ := newTestTurnEngine(t, "draw a red square", TurnOptions{})
	e.tl.DidSuperBatch = true
	e.postSuperBatchSteps = 4
	e.sup.completeMutateSeq = 2
	e.sup.sawUnresolvedGuidance = true

	var parts []*genai.Part
	e.absorbLiveDirectives([]TurnDirective{
		{Kind: DirectiveAppend, CleanGoalText: "and make it blue", PromptText: "and make it blue"},
		{
			Kind:          DirectiveCorrection,
			OriginalText:  "and make it blue",
			CleanGoalText: "and make it green",
			PromptText:    "correction: green",
		},
		{Kind: DirectiveAppend, CleanGoalText: "ambient cough", PromptText: "ambient cough"},
		{Kind: DirectiveRetraction, OriginalText: "ambient cough", PromptText: "[retract noise]"},
	}, &parts)

	if e.clean != "draw a red square and make it green" {
		t.Fatalf("unexpected clean goal after append+correction+retraction: %q", e.clean)
	}
	if !strings.Contains(e.formatStructuredGoal(), "[1] and make it green") {
		t.Fatalf("unexpected structured goal: %q", e.formatStructuredGoal())
	}
	if e.goalEpoch.Load() != 1 || e.tl.DidSuperBatch || e.postSuperBatchSteps != 0 || e.sup.completeMutateSeq != 0 ||
		e.sup.sawUnresolvedGuidance {
		t.Fatalf("expected goalEpoch=1 and super-batch/supervisor state reset")
	}
	if !e.longHorizon {
		t.Fatalf("expected live continuation to enable longHorizon")
	}
	if len(parts) < 3 {
		t.Fatalf("expected directive prompt parts appended, got %d", len(parts))
	}
}

func TestTurnEngineHandleStepError_PreAndPostDispatchRecovery(t *testing.T) {
	t.Parallel()

	t.Run("pre_dispatch_transient_error_rewinds_step_and_rebuilds_handoff", func(t *testing.T) {
		t.Parallel()
		e, _, _ := newTestTurnEngine(t, "open calendar", TurnOptions{})
		e.contents = []*genai.Content{
			{Role: genai.RoleUser, Parts: []*genai.Part{genai.NewPartFromText("Goal: open calendar")}},
		}
		sc := &stepRunCtx{step: 0, stepNum: 1, stepStart: time.Now(), sl: newStepLedger()}
		e.steps = 1

		out := e.handleStepError(sc, errors.New("503 service unavailable"))
		if out.action != stepActionContinue || !out.rewindStep {
			t.Fatalf("expected pre-dispatch recovery to continue with rewindStep=true, got %+v", out)
		}
		if e.totalStepRecoveries != 1 || e.modelName != e.complexModel {
			t.Fatalf(
				"expected recovery=1 and escalation to %s, got %d / %s",
				e.complexModel,
				e.totalStepRecoveries,
				e.modelName,
			)
		}
		if len(e.contents) != 1 || e.sentTurns != 0 {
			t.Fatalf(
				"expected single handoff content with sentTurns=0, got len=%d sent=%d",
				len(e.contents),
				e.sentTurns,
			)
		}
	})

	t.Run("post_dispatch_transient_error_preserves_kv_prefix", func(t *testing.T) {
		t.Parallel()
		e, _, _ := newTestTurnEngine(t, "run shell check", TurnOptions{})
		e.contents = []*genai.Content{
			{Role: genai.RoleUser, Parts: []*genai.Part{genai.NewPartFromText("Goal: run shell check")}},
		}
		fcPart := genai.NewPartFromFunctionCall("run_js", map[string]any{"code": "click(10,10)"})
		frPart := genai.NewPartFromFunctionResponse("run_js", map[string]any{"ok": true})
		sl := newStepLedger()
		sl.CalledTools = []string{"run_js"}
		sl.ActionSummaries = []string{"run_js: click(10,10)"}
		sl.RespParts = []*genai.Part{frPart}
		sl.MutateCalls = 1
		sc := &stepRunCtx{
			step:      1,
			stepNum:   2,
			stepStart: time.Now(),
			sl:        sl,
			streamRes: plannerStreamResult{Parts: []*genai.Part{fcPart}},
		}
		e.steps = 2

		out := e.handleStepError(sc, errors.New("stream EOF"))
		if out.action != stepActionContinue || out.rewindStep {
			t.Fatalf("expected post-dispatch recovery to continue without rewind, got %+v", out)
		}
		if len(e.contents) != 3 {
			t.Fatalf("expected preserved Turn0 + Model(FC) + User(FR+recovery), got %d turns", len(e.contents))
		}
		if !e.recoveredFromErr || e.tl.MutatingSteps != 3 {
			t.Fatalf(
				"expected recoveredFromErr=true and MutatingSteps incremented, got %v / %d",
				e.recoveredFromErr,
				e.tl.MutatingSteps,
			)
		}
	})
}

func TestTurnEngineRunPostSettleAudit_VetoAndFinalize(t *testing.T) {
	t.Parallel()

	e, p, sc := newTestTurnEngine(t, "create two cards", TurnOptions{})
	var gotTranscript string
	p.cfg.OnTranscript = func(role, text string, final bool) {
		if role == "computer_use" && final {
			gotTranscript = text
		}
	}
	p.supervisorFn = func(_ context.Context, mode, _ string, _ []byte, _ string) (string, error) {
		if mode == "audit" {
			return "CONTINUE: Second card is still missing", nil
		}
		return "OK", nil
	}
	sc.UpdateWorkspace("Chrome", "com.google.Chrome", "Board", false)

	stepCtx := &stepRunCtx{step: 1, stepNum: 2, stepStart: time.Now(), sl: newStepLedger()}
	res := e.runPostSettleAudit(stepCtx, "js_done_audit", false)
	if !res.Continue || !res.SupervisorVeto ||
		!strings.Contains(res.Note, "[SUPERVISOR AUDIT VETO]: Second card is still missing") {
		t.Fatalf("expected post-settle supervisor veto, got %+v", res)
	}
	if e.maxSteps < 48 {
		t.Fatalf("expected budget expansion to >=48 steps on supervisor veto, got %d", e.maxSteps)
	}

	// Now finalize cleanly and verify scratchpad + transcript + TurnResult.
	e.tl.CompletedNormally = true
	e.tl.FinalText = "Created both cards."
	e.tl.ExitPath = "js_done_audit"
	turnRes, err := e.finalizeTurn()
	if err != nil {
		t.Fatalf("finalizeTurn err=%v", err)
	}
	if !turnRes.CompletedNormally || turnRes.Text != "Created both cards." || turnRes.SupervisorVetoes != 1 {
		t.Fatalf("unexpected TurnResult: %+v", turnRes)
	}
	if gotTranscript != "Created both cards." {
		t.Fatalf("expected transcript emitted, got %q", gotTranscript)
	}
	snap := sc.Snapshot()
	var foundOutcome bool
	for _, ent := range snap.Scratchpad {
		if ent.Key == "last_outcome" && strings.Contains(ent.Value, "Created both cards.") {
			foundOutcome = true
		}
	}
	if !foundOutcome {
		t.Fatalf("expected last_outcome persisted in SessionContext scratchpad, got %+v", snap.Scratchpad)
	}
}

func TestTurnEngineAbsorbLiveDirectives_InvalidatesCachedAgileTacticianComplete(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		dir  TurnDirective
	}{
		{
			name: "live_voice_continuation",
			dir:  TurnDirective{Kind: DirectiveAppend, CleanGoalText: "I think is a different name.", PromptText: "I think is a different name."},
		},
		{
			name: "live_voice_correction",
			dir:  TurnDirective{Kind: DirectiveCorrection, OriginalText: "open GarageBand", CleanGoalText: "open FL Studio", PromptText: "correction: open FL Studio"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e, p, _ := newTestTurnEngine(t, "open GarageBand", TurnOptions{})
			e.tl.TotalToolCalls = 2
			e.tl.MutatingSteps = 2
			e.tl.MutateSeq = 2
			e.tl.MutateSeqAtomic.Store(2)
			e.isDynamicScreen = true

			// Simulate agile_tactician caching COMPLETE on epoch 0 before the user speaks.
			e.applySupervisorVerdict(supervisorVerdictInput{
				Source:            verdictSourceAgileTactician,
				Mode:              "agile_tactician",
				Reply:             "COMPLETE",
				CapturedMutateSeq: 2,
				CapturedGoalEpoch: 0,
				CapturedFrameID:   77,
			})
			if e.sup.completeFrameID != 77 || e.sup.completeMutateSeq != 2 || e.sup.completeGoalEpoch != 0 {
				t.Fatalf("expected cached agile_tactician COMPLETE before directive, got frame=%d seq=%d epoch=%d",
					e.sup.completeFrameID, e.sup.completeMutateSeq, e.sup.completeGoalEpoch)
			}

			// User mid-turn continuation/correction must invalidate the cached COMPLETE and
			// block any pre-actor agile_tactician COMPLETE from re-arming before the next actor step.
			var parts []*genai.Part
			e.absorbLiveDirectives([]TurnDirective{tc.dir}, &parts)
			if e.sup.completeFrameID != 0 || e.sup.completeMutateSeq != 0 || e.sup.quickApprovedMutateSeq != 0 ||
				!e.sup.isAwaitingActorAfterDirective() {
				t.Fatalf(
					"expected cached COMPLETE invalidated and awaitingActorAfterDirective=true, got frame=%d seq=%d quick=%d awaiting=%v",
					e.sup.completeFrameID,
					e.sup.completeMutateSeq,
					e.sup.quickApprovedMutateSeq,
					e.sup.isAwaitingActorAfterDirective(),
				)
			}

			// Even if agile_tactician somehow returns COMPLETE at the new epoch before the actor acts, it must be ignored.
			e.applySupervisorVerdict(supervisorVerdictInput{
				Source:            verdictSourceAgileTactician,
				Mode:              "agile_tactician",
				Reply:             "COMPLETE",
				CapturedMutateSeq: 2,
				CapturedGoalEpoch: e.goalEpoch.Load(),
				CapturedFrameID:   77,
			})
			if e.sup.completeFrameID != 0 || e.sup.completeMutateSeq != 0 {
				t.Fatalf("pre-actor agile_tactician COMPLETE must be ignored, got frame=%d seq=%d",
					e.sup.completeFrameID, e.sup.completeMutateSeq)
			}

			// Pre-step short-circuit must NOT close the turn.
			if _, handled := e.checkPreStepMonitorComplete(2, false); handled {
				t.Fatal("checkPreStepMonitorComplete must NOT short-circuit after live voice directive")
			}

			// Pre-exit audit must invoke a fresh supervisor check instead of closing on cached COMPLETE.
			var auditCalls atomic.Int32
			p.supervisorFn = func(_ context.Context, mode, _ string, _ []byte, _ string) (string, error) {
				if mode == "audit" {
					auditCalls.Add(1)
					return "CONTINUE: Act on the user's updated directive first.", nil
				}
				return "OK", nil
			}
			e.sup.clearAwaitingActorAfterDirective()
			sc := &stepRunCtx{step: 2, stepNum: 3, stepStart: time.Now(), sl: newStepLedger()}
			handledExit, cont, earlyOut := e.runPreExitCompletionAudit(sc)
			if handledExit || !cont || earlyOut != nil {
				t.Fatalf(
					"expected fresh audit CONTINUE instead of cached COMPLETE, got handledExit=%v cont=%v earlyOut=%v",
					handledExit,
					cont,
					earlyOut,
				)
			}
			if auditCalls.Load() != 1 {
				t.Fatalf("expected 1 fresh supervisor audit call, got %d", auditCalls.Load())
			}
		})
	}
}

func TestTurnEngineRunPostSettleAudit_DeduplicatesQuickCheckComplete(t *testing.T) {
	t.Parallel()

	t.Run("reuses_quick_check_audit_complete_with_zero_duplicate_calls", func(t *testing.T) {
		t.Parallel()
		e, p, _ := newTestTurnEngine(t, "program kick on steps 1 5 9 13", TurnOptions{})
		var auditCalls atomic.Int32
		p.supervisorFn = func(_ context.Context, mode, _ string, _ []byte, _ string) (string, error) {
			if mode == "audit" {
				auditCalls.Add(1)
			}
			return "COMPLETE", nil
		}

		lf := &LatestFrame{FrameID: 11}
		e.applySupervisorVerdict(supervisorVerdictInput{
			Source:             verdictSourceQuickCheck,
			Mode:               "audit",
			Reply:              "COMPLETE",
			CapturedStep:       3,
			CapturedMutateSeq:  2,
			CapturedGoalEpoch:  0,
			QuickApprovedFrame: lf,
		})
		if !e.sup.cachedComplete || e.sup.completeMutateSeq != 2 || e.sup.completeGoalEpoch != 0 {
			t.Fatalf("expected cachedComplete=true seq=2 epoch=0, got cached=%v seq=%d epoch=%d",
				e.sup.cachedComplete, e.sup.completeMutateSeq, e.sup.completeGoalEpoch)
		}

		stepCtx := &stepRunCtx{step: 2, stepNum: 3, stepStart: time.Now(), sl: newStepLedger()}
		res := e.runPostSettleAudit(stepCtx, "early_exit", false)
		if res.Continue || res.SupervisorVeto {
			t.Fatalf("expected clean cached COMPLETE exit, got %+v", res)
		}
		if auditCalls.Load() != 0 {
			t.Fatalf("expected 0 duplicate supervisor audit calls, got %d", auditCalls.Load())
		}
	})

	t.Run("joins_in_flight_quick_check_audit_without_parallel_duplicate", func(t *testing.T) {
		t.Parallel()
		e, p, _ := newTestTurnEngine(t, "program kick on steps 1 5 9 13", TurnOptions{})
		var auditCalls atomic.Int32
		p.supervisorFn = func(_ context.Context, mode, _ string, _ []byte, _ string) (string, error) {
			if mode == "audit" {
				auditCalls.Add(1)
			}
			return "COMPLETE", nil
		}

		monDone := make(chan struct{})
		e.sup.mu.Lock()
		e.sup.inFlight = true
		e.sup.monitorDone = monDone
		e.sup.monitorMode = "audit"
		e.sup.monitorMutateSeq = 2
		e.sup.monitorGoalEpoch = 0
		e.sup.mu.Unlock()

		go func() {
			time.Sleep(25 * time.Millisecond)
			e.applySupervisorVerdict(supervisorVerdictInput{
				Source:             verdictSourceQuickCheck,
				Mode:               "audit",
				Reply:              "COMPLETE",
				CapturedStep:       3,
				CapturedMutateSeq:  2,
				CapturedGoalEpoch:  0,
				QuickApprovedFrame: &LatestFrame{FrameID: 12},
			})
			e.sup.mu.Lock()
			e.sup.inFlight = false
			e.sup.monitorDone = nil
			e.sup.monitorMode = ""
			e.sup.monitorMutateSeq = 0
			e.sup.monitorGoalEpoch = 0
			e.sup.mu.Unlock()
			close(monDone)
		}()

		stepCtx := &stepRunCtx{step: 2, stepNum: 3, stepStart: time.Now(), sl: newStepLedger()}
		res := e.runPostSettleAudit(stepCtx, "early_exit", false)
		if res.Continue || res.SupervisorVeto {
			t.Fatalf("expected clean exit after joining in-flight audit COMPLETE, got %+v", res)
		}
		if auditCalls.Load() != 0 {
			t.Fatalf("expected 0 parallel duplicate supervisor audit calls, got %d", auditCalls.Load())
		}
	})

	t.Run("subsequent_mutation_invalidates_cached_complete", func(t *testing.T) {
		t.Parallel()
		e, p, _ := newTestTurnEngine(t, "program kick and clap", TurnOptions{})
		var auditCalls atomic.Int32
		p.supervisorFn = func(_ context.Context, mode, _ string, _ []byte, _ string) (string, error) {
			if mode == "audit" {
				auditCalls.Add(1)
				return "CONTINUE: Clap step 13 is still off", nil
			}
			return "OK", nil
		}

		e.applySupervisorVerdict(supervisorVerdictInput{
			Source:            verdictSourceQuickCheck,
			Mode:              "audit",
			Reply:             "COMPLETE",
			CapturedStep:      2,
			CapturedMutateSeq: 2,
			CapturedGoalEpoch: 0,
		})

		// Advance mutateSeq to simulate a subsequent mutation after quick_check approved seq=2.
		e.tl.advanceMutateSeq()
		sl := newStepLedger()
		sl.MutateCalls = 1
		stepCtx := &stepRunCtx{step: 2, stepNum: 3, stepStart: time.Now(), sl: sl}
		res := e.runPostSettleAudit(stepCtx, "js_done_audit", false)
		if auditCalls.Load() != 1 {
			t.Fatalf("expected 1 fresh supervisor audit after mutateSeq++, got %d", auditCalls.Load())
		}
		if !res.Continue || !res.SupervisorVeto {
			t.Fatalf("expected fresh audit CONTINUE veto after mutateSeq++, got %+v", res)
		}
	})

	t.Run("new_voice_directive_invalidates_cached_complete", func(t *testing.T) {
		t.Parallel()
		e, p, _ := newTestTurnEngine(t, "program kick", TurnOptions{})
		var auditCalls atomic.Int32
		p.supervisorFn = func(_ context.Context, mode, _ string, _ []byte, _ string) (string, error) {
			if mode == "audit" {
				auditCalls.Add(1)
				return "CONTINUE: Add hi-hat pattern from voice update", nil
			}
			return "OK", nil
		}

		e.applySupervisorVerdict(supervisorVerdictInput{
			Source:            verdictSourceQuickCheck,
			Mode:              "audit",
			Reply:             "COMPLETE",
			CapturedStep:      2,
			CapturedMutateSeq: 2,
			CapturedGoalEpoch: 0,
		})

		// New voice directive increments goalEpoch and clears cachedComplete.
		var parts []*genai.Part
		e.absorbLiveDirectives([]TurnDirective{{
			Kind:          DirectiveAppend,
			CleanGoalText: "and add closed hi-hats",
			PromptText:    "and add closed hi-hats",
		}}, &parts)
		if e.sup.cachedComplete || e.sup.completeMutateSeq != 0 {
			t.Fatalf(
				"expected cachedComplete cleared on directive, got cached=%v seq=%d",
				e.sup.cachedComplete,
				e.sup.completeMutateSeq,
			)
		}
		e.sup.clearAwaitingActorAfterDirective()

		stepCtx := &stepRunCtx{step: 2, stepNum: 3, stepStart: time.Now(), sl: newStepLedger()}
		res := e.runPostSettleAudit(stepCtx, "early_exit", false)
		if auditCalls.Load() != 1 {
			t.Fatalf("expected 1 fresh supervisor audit after goalEpoch++, got %d", auditCalls.Load())
		}
		if !res.Continue || !res.SupervisorVeto {
			t.Fatalf("expected fresh audit CONTINUE veto after directive, got %+v", res)
		}
	})

	t.Run("post_mutate_paint_settle_requests_fresh_frame_and_respects_budget", func(t *testing.T) {
		t.Parallel()
		e, p, _ := newTestTurnEngine(t, "program pattern 3", TurnOptions{})
		var reqCalls atomic.Int32
		p.cfg.HostBridge = &fakePlannerBridge{
			onRequestFrame: func() {
				reqCalls.Add(1)
				_, _ = p.cfg.Mailbox.Update(2, 640, 400, makeTestJPEG(t, 640, 400, 2))
			},
		}
		p.supervisorFn = func(_ context.Context, mode, _ string, _ []byte, _ string) (string, error) {
			return "COMPLETE", nil
		}

		sl := newStepLedger()
		sl.MutateCalls = 1
		stepCtx := &stepRunCtx{step: 2, stepNum: 3, stepStart: time.Now(), sl: sl}
		start := time.Now()
		res := e.runPostSettleAudit(stepCtx, "early_exit", false)
		elapsed := time.Since(start)
		if res.Continue {
			t.Fatalf("expected COMPLETE, got %+v", res)
		}
		if elapsed < postMutateAuditPaintSettle-20*time.Millisecond {
			t.Fatalf("expected paint-settle wait >= %s, got %s", postMutateAuditPaintSettle, elapsed)
		}
		if reqCalls.Load() != 1 {
			t.Fatalf("expected 1 fresh frame request after paint settle, got %d", reqCalls.Load())
		}

		// With < 1s remaining on turnCtx, paint-settle sleep must be skipped.
		e.sup.resetMonitorComplete()
		shortCtx, shortCancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer shortCancel()
		e.turnCtx = shortCtx
		reqCalls.Store(0)
		startShort := time.Now()
		_ = e.runPostSettleAudit(stepCtx, "early_exit", false)
		if elapsedShort := time.Since(startShort); elapsedShort >= postMutateAuditPaintSettle {
			t.Fatalf("expected paint-settle skipped when <1s left, took %s", elapsedShort)
		}
	})
}

func TestHandleTextOnlyStepChecklistBounceEscalatesZeroActionFlashLite(t *testing.T) {
	t.Parallel()

	t.Run("zero_action_flash_lite_single_open_item_bounces_and_escalates_to_helium", func(t *testing.T) {
		t.Parallel()
		e, p, _ := newTestTurnEngine(t, "Fill the gaps in the arrangement", TurnOptions{})
		c := p.JSCanvas()
		t.Cleanup(func() { p.CloseJSCanvas() })

		// Flash-Lite authored a // PLAN: with 1 open // [ ] item and 0 mutating OS actions.
		if _, err := c.RunOneShot(context.Background(), jscanvas.BlockSpec{
			Producer: jscanvas.ProducerPlanner,
			Code:     "// PLAN: Fill the gaps in the arrangement\n// [ ] Add missing pattern bars\n",
		}); err != nil {
			t.Fatalf("seed canvas plan: %v", err)
		}

		e.modelName = FlashLiteMiddleModel
		e.complexModel = DefaultComplexModel
		e.tl.FlashLiteMiddleActive = true
		e.tl.MutatingSteps = 0
		e.tl.FinalText = "Filled the gaps across the arrangement."
		e.turnDeadline = time.Now().Add(time.Minute)
		e.maxSteps = 10
		e.steps = 2
		// Seed realistic prior run_js tool history + text-only model reply so
		// flattenForModelSwitch flattens the turn and merges the bounce prompt cleanly.
		e.contents = []*genai.Content{
			{Role: genai.RoleUser, Parts: []*genai.Part{genai.NewPartFromText("Fill the gaps in the arrangement")}},
			{
				Role: genai.RoleModel,
				Parts: []*genai.Part{
					{
						FunctionCall: &genai.FunctionCall{
							ID:   "c1",
							Name: "run_js",
							Args: map[string]any{"code": "// PLAN: Fill the gaps\n// [ ] Add missing pattern bars\n"},
						},
					},
				},
			},
			{
				Role: genai.RoleUser,
				Parts: []*genai.Part{
					{
						FunctionResponse: &genai.FunctionResponse{
							ID:       "c1",
							Name:     "run_js",
							Response: map[string]any{"ok": true},
						},
					},
				},
			},
			{
				Role:  genai.RoleModel,
				Parts: []*genai.Part{genai.NewPartFromText("Filled the gaps across the arrangement.")},
			},
		}

		sc := &stepRunCtx{
			step:      1,
			stepNum:   2,
			stepModel: FlashLiteMiddleModel,
			sl:        newStepLedger(),
		}
		out := e.handleTextOnlyStep(sc)
		if out.action != stepActionContinue {
			t.Fatalf("expected stepActionContinue on zero-action checklist bounce, got %v", out.action)
		}
		if e.modelName != DefaultComplexModel {
			t.Fatalf("expected escalation to %s, got %s", DefaultComplexModel, e.modelName)
		}
		if !e.tl.FlashLiteMiddleEscalated {
			t.Fatal("expected FlashLiteMiddleEscalated=true after checklist bounce")
		}
		if e.checklistBounceCount != 1 {
			t.Fatalf("checklistBounceCount = %d, want 1", e.checklistBounceCount)
		}
		if e.tl.FinalText != "" {
			t.Fatalf("expected hallucinated FinalText cleared on bounce, got %q", e.tl.FinalText)
		}
		for i := 1; i < len(e.contents); i++ {
			if e.contents[i].Role == genai.RoleUser && e.contents[i-1].Role == genai.RoleUser {
				t.Fatalf("checklist bounce + flattenForModelSwitch emitted consecutive user turns at %d..%d", i-1, i)
			}
		}
	})

	t.Run("flash_lite_multi_open_items_after_mutation_also_escalates_to_helium", func(t *testing.T) {
		t.Parallel()
		e, p, _ := newTestTurnEngine(t, "Build full multi-layer layout", TurnOptions{})
		c := p.JSCanvas()
		t.Cleanup(func() { p.CloseJSCanvas() })

		if _, err := c.RunOneShot(context.Background(), jscanvas.BlockSpec{
			Producer: jscanvas.ProducerPlanner,
			Code:     "// PLAN: Build full multi-layer layout\n// [ ] Layer A\n// [ ] Layer B\n",
		}); err != nil {
			t.Fatalf("seed canvas plan: %v", err)
		}

		e.modelName = FlashLiteMiddleModel
		e.complexModel = DefaultComplexModel
		e.tl.FlashLiteMiddleActive = true
		e.tl.MutatingSteps = 1
		e.tl.FinalText = "All done!"
		e.turnDeadline = time.Now().Add(time.Minute)
		e.maxSteps = 10
		e.steps = 2

		sc := &stepRunCtx{
			step:      1,
			stepNum:   2,
			stepModel: FlashLiteMiddleModel,
			sl:        newStepLedger(),
		}
		out := e.handleTextOnlyStep(sc)
		if out.action != stepActionContinue {
			t.Fatalf("expected stepActionContinue on checklist bounce, got %v", out.action)
		}
		if e.modelName != DefaultComplexModel || !e.tl.FlashLiteMiddleEscalated {
			t.Fatalf("expected escalation to %s with FlashLiteMiddleEscalated=true, got model=%s escalated=%v",
				DefaultComplexModel, e.modelName, e.tl.FlashLiteMiddleEscalated)
		}
	})

	t.Run("absorb_live_correction_replaces_misheard_append_in_revisions_and_base_goal", func(t *testing.T) {
		t.Parallel()
		// Case 1: drained into goalRevisions.
		e1, _, _ := newTestTurnEngine(t, "make a beat", TurnOptions{})
		var parts []*genai.Part
		e1.absorbLiveDirectives([]TurnDirective{{
			Kind:          DirectiveAppend,
			CleanGoalText: "guide",
			PromptText:    "guide",
		}}, &parts)
		e1.absorbLiveDirectives([]TurnDirective{{
			Kind:          DirectiveCorrection,
			OriginalText:  "guide",
			CleanGoalText: "Go ahead.",
			PromptText:    formatASRCorrectionPrompt("Go ahead.", "guide"),
		}}, &parts)
		if strings.Contains(strings.ToLower(e1.clean), "guide") || !strings.Contains(e1.clean, "Go ahead.") {
			t.Fatalf("expected cumulative goal to replace 'guide' with 'Go ahead.', got %q", e1.clean)
		}

		// Case 2: merged into baseGoal during startup drain.
		e2, _, _ := newTestTurnEngine(t, "make a beat guide", TurnOptions{})
		var parts2 []*genai.Part
		e2.absorbLiveDirectives([]TurnDirective{{
			Kind:          DirectiveCorrection,
			OriginalText:  "guide",
			CleanGoalText: "Go ahead.",
			PromptText:    formatASRCorrectionPrompt("Go ahead.", "guide"),
		}}, &parts2)
		if e2.clean != "make a beat Go ahead." {
			t.Fatalf("expected baseGoal substring replaced cleanly, got %q", e2.clean)
		}
	})
}

func TestTurnEngineRunPostSettleAudit_DragRespectsVisionCompleteAndSkipsBlindChokepoint(t *testing.T) {
	t.Parallel()

	t.Run(
		"pre_settle_monitor_complete_on_drag_still_runs_settled_vision_audit_and_skips_blind_chokepoint",
		func(t *testing.T) {
			t.Parallel()
			var decCalls, supCalls atomic.Int32
			decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				decCalls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write(
					[]byte(
						`{"answers":{"verdict":{"choice":"stop_need_writer","probabilities":{"stop_need_writer":0.95}}}}`,
					),
				)
			}))
			defer decSrv.Close()

			e, _, _ := newTestTurnEngine(t, "Draw mind map on canvas", TurnOptions{})
			e.r.cfg.DecisionsClient = decisions.NewClient(decisions.Config{APIKey: "test-key", Endpoint: decSrv.URL})
			e.r.supervisorFn = func(_ context.Context, mode, _ string, _ []byte, _ string) (string, error) {
				if mode == "audit" {
					supCalls.Add(1)
					return "CONTINUE: Dragged box snapped back after settle; re-drag it cleanly.", nil
				}
				return "OK", nil
			}
			e.tl.DidDrag = true
			e.tl.MutatingSteps = 5
			e.tl.MutateSeq = 5
			e.tl.MutateSeqAtomic.Store(5)
			e.steps = 5

			// Pre-settle Vision monitor emitted COMPLETE before the 700ms drag settle.
			e.applySupervisorVerdict(supervisorVerdictInput{
				Source:            verdictSourceAsyncMonitor,
				Mode:              "monitor",
				Reply:             "COMPLETE",
				CapturedStep:      5,
				CapturedMutateSeq: 5,
				CapturedGoalEpoch: e.goalEpoch.Load(),
				CapturedFrameID:   1,
			})

			sc := &stepRunCtx{step: 5, stepNum: 6, sl: stepLedger{}}
			res := e.runPostSettleAudit(sc, "early_exit", false)
			if !res.Continue || !res.SupervisorVeto {
				t.Fatalf(
					"expected settled Vision Audit to catch drag snap-back despite pre-settle monitor COMPLETE, got %+v",
					res,
				)
			}
			if got := supCalls.Load(); got != 1 {
				t.Fatalf("expected 1 settled Vision Audit call, got %d", got)
			}
			if got := decCalls.Load(); got != 0 {
				t.Fatalf("expected 0 blind Decisions chokepoint calls, got %d", got)
			}
		},
	)

	t.Run("drag_early_exit_with_vision_audit_skips_blind_decisions_chokepoint", func(t *testing.T) {
		t.Parallel()
		var decCalls, supCalls atomic.Int32
		decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			decCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(
				[]byte(
					`{"answers":{"verdict":{"choice":"stop_need_writer","probabilities":{"stop_need_writer":0.95}}}}`,
				),
			)
		}))
		defer decSrv.Close()

		e, _, _ := newTestTurnEngine(t, "Move Monte Arci box cleanly", TurnOptions{})
		e.r.cfg.DecisionsClient = decisions.NewClient(decisions.Config{APIKey: "test-key", Endpoint: decSrv.URL})
		e.r.supervisorFn = func(_ context.Context, mode, _ string, _ []byte, _ string) (string, error) {
			if mode == "audit" {
				supCalls.Add(1)
				return "COMPLETE", nil
			}
			return "OK", nil
		}
		e.tl.DidDrag = true
		e.tl.MutatingSteps = 3
		e.tl.MutateSeq = 3
		e.tl.MutateSeqAtomic.Store(3)
		e.steps = 3

		sc := &stepRunCtx{step: 3, stepNum: 4, sl: stepLedger{}}
		res := e.runPostSettleAudit(sc, "early_exit", false)
		if res.Continue {
			t.Fatalf("expected Vision Supervisor Audit COMPLETE on drag early_exit, got %+v", res)
		}
		if got := decCalls.Load(); got != 0 {
			t.Fatalf("expected 0 blind Decisions calls when Vision Audit is scheduled, got %d", got)
		}
		if got := supCalls.Load(); got != 1 {
			t.Fatalf("expected 1 Vision Supervisor Audit call, got %d", got)
		}
	})
}

func TestTurnEngineLaunchBackgroundMonitor_TroubleTriggerBypassesAwaitingDirective(t *testing.T) {
	t.Parallel()

	t.Run("trouble_guidance_runs_while_awaiting_directive_and_routine_periodic_skips", func(t *testing.T) {
		t.Parallel()
		e, _, _ := newTestTurnEngine(t, "Build beat", TurnOptions{})
		e.sup.resetOnDirective(true)
		e.lastPostActionFrame = makeTestJPEG(t, 64, 64, 1)
		e.curStepAtomic.Store(2)
		e.tl.MutateSeq = 2
		e.tl.MutateSeqAtomic.Store(2)

		var calls atomic.Int32
		e.r.supervisorFn = func(_ context.Context, _, _ string, _ []byte, _ string) (string, error) {
			calls.Add(1)
			return "GUIDANCE: Click the toolbar button instead.", nil
		}

		// Routine periodic step without trouble must stay skipped while awaitingActorAfterDirective.
		routineSC := &stepRunCtx{step: 2, stepNum: 3, sl: stepLedger{}}
		e.launchBackgroundMonitor(routineSC, false, "", "", false)
		e.supWg.Wait()
		if calls.Load() != 0 {
			t.Fatalf("expected routine monitor skipped while awaiting directive, got %d calls", calls.Load())
		}

		// Trouble trigger (HasVisualNoChange) must bypass awaitingActorAfterDirective and deliver guidance.
		troubleSC := &stepRunCtx{step: 2, stepNum: 3, sl: stepLedger{HasVisualNoChange: true}}
		e.launchBackgroundMonitor(troubleSC, false, "", "", false)
		e.supWg.Wait()
		if calls.Load() != 1 {
			t.Fatalf("expected trouble monitor to run while awaiting directive, got %d calls", calls.Load())
		}
		if !strings.Contains(e.sup.pendingGuidance, "Click the toolbar button instead.") {
			t.Fatalf("expected trouble monitor guidance stored, got %q", e.sup.pendingGuidance)
		}
	})

	t.Run("trouble_complete_verdict_still_rejected_while_awaiting_directive", func(t *testing.T) {
		t.Parallel()
		e, _, _ := newTestTurnEngine(t, "Build beat", TurnOptions{})
		e.sup.resetOnDirective(true)
		e.lastPostActionFrame = makeTestJPEG(t, 64, 64, 2)
		e.curStepAtomic.Store(2)
		e.tl.MutateSeq = 2
		e.tl.MutateSeqAtomic.Store(2)

		var calls atomic.Int32
		e.r.supervisorFn = func(_ context.Context, _, _ string, _ []byte, _ string) (string, error) {
			calls.Add(1)
			return "COMPLETE", nil
		}

		troubleSC := &stepRunCtx{step: 2, stepNum: 3, sl: stepLedger{HasVisualNoChange: true}}
		e.launchBackgroundMonitor(troubleSC, false, "", "", false)
		e.supWg.Wait()
		if calls.Load() != 1 {
			t.Fatalf("expected trouble monitor invoked once, got %d", calls.Load())
		}
		e.sup.mu.Lock()
		cached := e.sup.cachedComplete
		e.sup.mu.Unlock()
		if cached {
			t.Fatal("COMPLETE verdict must remain rejected while awaitingActorAfterDirective=true")
		}
	})
}

func TestTurnEngineRunPostSettleAudit_JoinedInFlightAuditVetoNotDropped(t *testing.T) {
	t.Parallel()
	e, _, _ := newTestTurnEngine(t, "Insert Q4 chart", TurnOptions{})
	e.tl.MutatingSteps = 3
	e.tl.MutateSeq = 3
	e.tl.MutateSeqAtomic.Store(3)
	e.curStepAtomic.Store(3)
	e.steps = 3

	var secondAuditCalls atomic.Int32
	e.r.supervisorFn = func(_ context.Context, mode, _ string, _ []byte, _ string) (string, error) {
		if mode == "audit" {
			secondAuditCalls.Add(1)
			return "COMPLETE", nil
		}
		return "OK", nil
	}

	joinDone := make(chan struct{})
	e.sup.mu.Lock()
	e.sup.inFlight = true
	e.sup.monitorDone = joinDone
	e.sup.monitorMode = "audit"
	e.sup.monitorMutateSeq = 3
	e.sup.monitorGoalEpoch = e.goalEpoch.Load()
	e.sup.mu.Unlock()

	go func() {
		time.Sleep(15 * time.Millisecond)
		e.applySupervisorVerdict(supervisorVerdictInput{
			Source:            verdictSourceQuickCheck,
			Mode:              "audit",
			Reply:             "CONTINUE: Q4 chart is still missing from slide 2.",
			CapturedStep:      3,
			CapturedMutateSeq: 3,
			CapturedGoalEpoch: e.goalEpoch.Load(),
		})
		e.sup.mu.Lock()
		e.sup.inFlight = false
		e.sup.monitorDone = nil
		e.sup.monitorMode = ""
		e.sup.mu.Unlock()
		close(joinDone)
	}()

	sc := &stepRunCtx{step: 3, stepNum: 4, sl: stepLedger{}}
	res := e.runPostSettleAudit(sc, "early_exit", false)
	if !res.Continue || !res.SupervisorVeto {
		t.Fatalf("expected joined in-flight audit CONTINUE returned as veto, got %+v", res)
	}
	if !strings.Contains(res.Note, "Q4 chart is still missing from slide 2.") {
		t.Fatalf("expected joined audit veto detail in Note, got %q", res.Note)
	}
	if got := secondAuditCalls.Load(); got != 0 {
		t.Fatalf("expected 0 redundant second audit calls after joined veto, got %d", got)
	}
	e.sup.mu.Lock()
	remPending := e.sup.pendingGuidance
	e.sup.mu.Unlock()
	if remPending != "" {
		t.Fatalf("expected pendingGuidance consumed cleanly on joined veto, got %q", remPending)
	}
}

func makeDistinctTestJPEG(t *testing.T, stripeX int, r, g, b uint8) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 160, 100))
	for y := 0; y < 100; y++ {
		for x := 0; x < 160; x++ {
			if x >= stripeX && x < stripeX+36 && y >= 20 && y < 80 {
				img.SetRGBA(x, y, color.RGBA{R: r, G: g, B: b, A: 255})
			} else {
				img.SetRGBA(x, y, color.RGBA{R: 20, G: 24, B: 32, A: 255})
			}
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 75}); err != nil {
		t.Fatalf("encode test jpeg: %v", err)
	}
	return buf.Bytes()
}

func TestFrameMailboxHasAutonomousMotionSurvivesInterTickStaticFrames(t *testing.T) {
	t.Parallel()
	mb := NewFrameMailbox()
	f0 := makeDistinctTestJPEG(t, 10, 230, 50, 50)
	f1 := makeDistinctTestJPEG(t, 60, 50, 230, 80)
	f2 := makeDistinctTestJPEG(t, 110, 60, 120, 240)

	if _, err := mb.UpdateWithMeta(1, 160, 100, f0, FrameUpdateMeta{}); err != nil {
		t.Fatalf("frame 1: %v", err)
	}
	// Tick 1 arrives (autonomous change).
	if _, err := mb.UpdateWithMeta(2, 160, 100, f1, FrameUpdateMeta{}); err != nil {
		t.Fatalf("frame 2: %v", err)
	}
	// Identical inter-tick frames at 10 FPS must not wipe autoMotionCount back to 0.
	time.Sleep(350 * time.Millisecond)
	if _, err := mb.UpdateWithMeta(3, 160, 100, f1, FrameUpdateMeta{}); err != nil {
		t.Fatalf("frame 3 (identical inter-tick): %v", err)
	}
	if _, err := mb.UpdateWithMeta(4, 160, 100, f1, FrameUpdateMeta{}); err != nil {
		t.Fatalf("frame 4 (identical inter-tick): %v", err)
	}
	// Tick 2 arrives (>=150ms after tick 1).
	if _, err := mb.UpdateWithMeta(5, 160, 100, f2, FrameUpdateMeta{}); err != nil {
		t.Fatalf("frame 5: %v", err)
	}

	if !mb.HasAutonomousMotion() {
		t.Fatalf("expected HasAutonomousMotion() == true after 2 ticks separated by identical inter-tick frames")
	}
	if tickMs := mb.EstimatedTickMs(); tickMs < 150 {
		t.Fatalf("expected EstimatedTickMs() >= 150, got %d", tickMs)
	}
	prev := mb.PrevAutoFrame()
	if !bytes.Equal(prev, f1) {
		t.Fatalf("expected PrevAutoFrame() to match f1 (%d bytes), got %d bytes", len(f1), len(prev))
	}
}

func TestFrameMailboxHasAutonomousMotionSurvivesSubTickAnimations(t *testing.T) {
	t.Parallel()
	mb := NewFrameMailbox()
	f0 := makeDistinctTestJPEG(t, 10, 230, 50, 50)
	f1 := makeDistinctTestJPEG(t, 40, 50, 230, 80)
	fSub1 := makeDistinctTestJPEG(t, 50, 180, 180, 50)
	fSub2 := makeDistinctTestJPEG(t, 60, 120, 200, 180)
	fSub3 := makeDistinctTestJPEG(t, 70, 200, 120, 180)
	f2 := makeDistinctTestJPEG(t, 110, 60, 120, 240)

	if _, err := mb.UpdateWithMeta(1, 160, 100, f0, FrameUpdateMeta{}); err != nil {
		t.Fatalf("frame 1: %v", err)
	}
	if _, err := mb.UpdateWithMeta(2, 160, 100, f1, FrameUpdateMeta{}); err != nil {
		t.Fatalf("frame 2: %v", err)
	}
	// Rapid sub-tick animations (<320ms apart) must not reset lastAutoMotionNs
	// and starve autoMotionCount at 1.
	for i, frame := range [][]byte{fSub1, fSub2, fSub3} {
		time.Sleep(100 * time.Millisecond)
		if _, err := mb.UpdateWithMeta(int64(3+i), 160, 100, frame, FrameUpdateMeta{}); err != nil {
			t.Fatalf("sub-tick frame %d: %v", 3+i, err)
		}
	}
	time.Sleep(80 * time.Millisecond) // >=380ms total since frame 2
	if _, err := mb.UpdateWithMeta(6, 160, 100, f2, FrameUpdateMeta{}); err != nil {
		t.Fatalf("frame 6: %v", err)
	}
	if !mb.HasAutonomousMotion() {
		t.Fatalf("expected HasAutonomousMotion() == true despite <320ms sub-tick animations")
	}
}

func TestPruneDynamicFramesKeepLatest(t *testing.T) {
	t.Parallel()
	img0 := []byte("frame-0")
	img1 := []byte("frame-1")
	img2 := []byte("frame-2")

	contents := []*genai.Content{
		{
			Role:  genai.RoleUser,
			Parts: []*genai.Part{genai.NewPartFromText("goal"), genai.NewPartFromBytes(img0, "image/jpeg")},
		},
		{Role: genai.RoleModel, Parts: []*genai.Part{genai.NewPartFromText("step1")}},
		{
			Role:  genai.RoleUser,
			Parts: []*genai.Part{genai.NewPartFromBytes(img1, "image/jpeg"), genai.NewPartFromText("clock1")},
		},
		{Role: genai.RoleModel, Parts: []*genai.Part{genai.NewPartFromText("step2")}},
		{
			Role:  genai.RoleUser,
			Parts: []*genai.Part{genai.NewPartFromBytes(img2, "image/jpeg"), genai.NewPartFromText("clock2")},
		},
	}
	pruneDynamicFramesKeepLatest(contents)

	imgCount := 0
	var kept []byte
	for _, c := range contents {
		for _, p := range c.Parts {
			if p.InlineData != nil && strings.HasPrefix(p.InlineData.MIMEType, "image/") {
				imgCount++
				kept = p.InlineData.Data
			}
		}
	}
	if imgCount != 1 || !bytes.Equal(kept, img2) {
		t.Fatalf("expected exactly 1 retained image (img2), got count=%d data=%q", imgCount, string(kept))
	}
}

func TestTacticianParseAndFreshGuidance(t *testing.T) {
	t.Parallel()
	verdict, detail := parseSupervisorReply("PLAN: Move right twice then press Space.")
	if verdict != "GUIDANCE" || !strings.Contains(detail, "Move right twice") {
		t.Fatalf("expected PLAN -> GUIDANCE, got verdict=%q detail=%q", verdict, detail)
	}
	sys, usr := buildSupervisorSystemAndUser("agile_tactician", "cross safely", "Step 1: ArrowUp")
	if !strings.Contains(sys, "System-2 real-time tactical planner") || !strings.Contains(usr, "cross safely") {
		t.Fatalf("unexpected tactician prompt: sys=%q usr=%q", sys, usr)
	}
	if !strings.Contains(sys, "NEVER output literal wait(T)") {
		t.Fatalf("tactician prompt must forbid literal wait(T) / relative key sequences: %q", sys)
	}
	if !strings.Contains(plannerJSOnlyDynamicSystemInstruction, "2-to-3 action") {
		t.Fatalf(
			"JS dynamic system instruction should guide 2-to-3 action blocks: %q",
			plannerJSOnlyDynamicSystemInstruction,
		)
	}
	now := time.Now()
	if !isFreshStrategicGuidance(now.Add(-2*time.Second), 3, 5, now) {
		t.Fatalf("expected guidance 2s old and 2 steps old to be fresh")
	}
	if isFreshStrategicGuidance(now.Add(-2600*time.Millisecond), 3, 4, now) {
		t.Fatalf("expected guidance >2.5s old to be expired")
	}
	if isFreshStrategicGuidance(now.Add(-500*time.Millisecond), 3, 6, now) {
		t.Fatalf("expected guidance >2 steps old to be expired")
	}
}

func TestTurnEngineDryRunSkipsSupervisorAudits(t *testing.T) {
	t.Parallel()
	e, _, _ := newTestTurnEngine(t, "press right arrow", TurnOptions{})
	e.r.cfg.Executor = actions.NewExecutor(actions.Config{})
	e.turnCtx = actions.WithDryRun(context.Background())
	e.r.skipFastCleanAuditInTest = false
	e.r.supervisorFn = func(_ context.Context, _, _ string, _ []byte, _ string) (string, error) {
		t.Fatal("supervisor must not be invoked in dry-run preview mode")
		return "", nil
	}

	if !e.isDryRun() {
		t.Fatal("expected TurnEngine.isDryRun() == true when context carries actions.WithDryRun")
	}
	sc := &stepRunCtx{step: 0, sl: newStepLedger()}
	res := e.runPostSettleAudit(sc, "early_exit", false)
	if res.Continue || res.SupervisorVeto || res.TerminalReason != "" {
		t.Fatalf("expected dry-run runPostSettleAudit to return zero result, got %+v", res)
	}
	handled, cont, early := e.runPreExitCompletionAudit(sc)
	if handled || cont || early != nil {
		t.Fatalf(
			"expected dry-run runPreExitCompletionAudit to skip audit, got handled=%v cont=%v early=%+v",
			handled,
			cont,
			early,
		)
	}
}

func TestTurnEnginePrivacyPausedBlocksEntryMidTurnFramesAndAudits(t *testing.T) {
	t.Parallel()

	t.Run("turn_entry_refuses_without_reading_frames_or_calling_model", func(t *testing.T) {
		t.Parallel()
		r, _ := newFlashLiteMiddleTestPlanner(t, true)
		var (
			genCalls       atomic.Int32
			supCalls       atomic.Int32
			overlayChanged atomic.Int32
			transcripts    []string
		)
		r.cfg.OnTranscript = func(_, text string, _ bool) {
			transcripts = append(transcripts, text)
		}
		r.cfg.OnOverlayChanged = func() {
			overlayChanged.Add(1)
		}
		r.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			genCalls.Add(1)
			return &genai.GenerateContentResponse{}, nil
		}
		r.supervisorFn = func(_ context.Context, _, _ string, _ []byte, _ string) (string, error) {
			supCalls.Add(1)
			return "COMPLETE", nil
		}
		r.cfg.SessionContext.UpdateWorkspace("System Settings", "com.apple.systempreferences", "", true)

		res, err := r.RunTurnWithOptions(context.Background(), "Read my passwords", TurnOptions{StartComplex: true})
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if !res.StoppedForGate || res.CompletedNormally || res.ExitPath != "privacy_paused" {
			t.Fatalf("expected privacy_paused gate stop, got %+v", res)
		}
		if genCalls.Load() != 0 || supCalls.Load() != 0 {
			t.Fatalf("expected 0 model and 0 supervisor calls while PrivacyPaused, got gen=%d sup=%d",
				genCalls.Load(), supCalls.Load())
		}
		if len(transcripts) != 1 || !strings.Contains(transcripts[0], "Paused") {
			t.Fatalf("expected HUD/voice pause transcript on non-autonomous turn entry, got %+v", transcripts)
		}
		if overlayChanged.Load() != 1 {
			t.Fatalf("expected HUD banner overlay update on non-autonomous turn entry, got %d", overlayChanged.Load())
		}

		// Autonomous turns stay silent on privacy pause.
		transcripts = nil
		overlayChanged.Store(0)
		resAuto, err := r.RunTurnWithOptions(context.Background(), "Watch page", TurnOptions{StartComplex: true, Autonomous: true})
		if err != nil {
			t.Fatalf("RunTurnWithOptions (autonomous): %v", err)
		}
		if !resAuto.StoppedForGate || resAuto.ExitPath != "privacy_paused" {
			t.Fatalf("expected autonomous privacy_paused stop, got %+v", resAuto)
		}
		if len(transcripts) != 0 || overlayChanged.Load() != 0 {
			t.Fatalf("expected autonomous turn not to emit transcript/banner, got transcripts=%+v overlay=%d",
				transcripts, overlayChanged.Load())
		}
	})

	t.Run("mid_turn_privacy_blocks_post_action_frame_monitor_and_next_step", func(t *testing.T) {
		t.Parallel()
		r, _ := newFlashLiteMiddleTestPlanner(t, true)
		r.skipFastCleanAuditInTest = false
		r.skipSettleDelayInTest = true

		var genCalls, supCalls atomic.Int32
		r.supervisorFn = func(_ context.Context, _, _ string, _ []byte, _ string) (string, error) {
			supCalls.Add(1)
			return "OK", nil
		}
		r.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			n := genCalls.Add(1)
			if n == 1 {
				// Simulate opening a denylisted pane / enabling SecureInput during step 1.
				r.cfg.SessionContext.UpdateUserActivity(false, false, true, false)
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
							Name: "run_js",
							Args: map[string]any{"code": `await click(120, 120);`},
						}}},
					}}},
				}, nil
			}
			t.Fatalf("step %d must not call model after PrivacyPaused became active", n)
			return nil, nil
		}

		res, err := r.RunTurnWithOptions(context.Background(), "Click settings", TurnOptions{StartComplex: true})
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if !res.StoppedForGate || res.CompletedNormally || res.ExitPath != "privacy_paused" {
			t.Fatalf("expected mid-turn privacy_paused stop, got %+v", res)
		}
		if genCalls.Load() != 1 {
			t.Fatalf("expected exactly 1 model call before privacy pause, got %d", genCalls.Load())
		}
		if supCalls.Load() != 0 {
			t.Fatalf("expected 0 supervisor calls while PrivacyPaused, got %d", supCalls.Load())
		}
	})

	t.Run("unit_gates_on_post_action_frame_pre_exit_audit_and_monitor", func(t *testing.T) {
		t.Parallel()
		e, p, sctx := newTestTurnEngine(t, "Inspect settings", TurnOptions{})
		sctx.UpdateWorkspace("Passwords", "com.apple.Passwords", "", true)
		var supCalls atomic.Int32
		p.supervisorFn = func(_ context.Context, _, _ string, _ []byte, _ string) (string, error) {
			supCalls.Add(1)
			return "COMPLETE", nil
		}

		if got := p.captureFreshFrameBytes(); len(got) != 0 {
			t.Fatalf("expected captureFreshFrameBytes nil while PrivacyPaused, got %d bytes", len(got))
		}
		if got := p.capturePostActionFrameBytes(true); len(got) != 0 {
			t.Fatalf("expected capturePostActionFrameBytes nil while PrivacyPaused, got %d bytes", len(got))
		}

		sc := &stepRunCtx{step: 2, stepNum: 3, sl: newStepLedger()}
		sc.sl.NeedFreshFrame = true
		sc.sl.PreCapturedVerifyFrame = makeTestJPEG(t, 320, 200, 9)
		e.captureAndAttachPostActionFrame(sc, "", false, nil)
		for _, part := range sc.sl.RespParts {
			if part != nil && part.InlineData != nil {
				t.Fatalf("expected no screenshot attached in captureAndAttachPostActionFrame while PrivacyPaused")
			}
		}

		e.tl.TotalToolCalls = 3
		e.tl.MutatingSteps = 2
		handled, cont, early := e.runPreExitCompletionAudit(sc)
		if handled || cont || early != nil {
			t.Fatalf("expected runPreExitCompletionAudit skipped while PrivacyPaused, got handled=%v cont=%v early=%+v",
				handled, cont, early)
		}

		e.launchBackgroundMonitor(sc, true, "repeat", "", false)
		e.supWg.Wait()
		if supCalls.Load() != 0 {
			t.Fatalf("expected 0 supervisor calls from audit/monitor while PrivacyPaused, got %d", supCalls.Load())
		}
	})
}

func TestTurnEngineCancelDuringCompletionAuditReturnsCancelledWithoutFinalizing(t *testing.T) {
	t.Parallel()

	t.Run("pre_exit_completion_audit_canceled", func(t *testing.T) {
		t.Parallel()
		r, _ := newFlashLiteMiddleTestPlanner(t, true)
		r.skipFastCleanAuditInTest = false
		r.skipSettleDelayInTest = true

		var transcripts []string
		r.cfg.OnTranscript = func(_, text string, _ bool) {
			transcripts = append(transcripts, text)
		}

		ctx, cancel := context.WithCancel(context.Background())
		var step atomic.Int32
		r.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			switch step.Add(1) {
			case 1:
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
							Name: "run_js",
							Args: map[string]any{"code": `await click(120, 120);`},
						}}},
					}}},
				}, nil
			case 2:
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
							Name: "run_js",
							Args: map[string]any{"code": `await click(240, 180);`},
						}}},
					}}},
				}, nil
			default:
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role:  genai.RoleModel,
						Parts: []*genai.Part{genai.NewPartFromText("Stale completion reply.")},
					}}},
				}, nil
			}
		}
		var auditCalled atomic.Int32
		r.supervisorFn = func(supCtx context.Context, mode, _ string, _ []byte, _ string) (string, error) {
			if mode == "audit" {
				auditCalled.Add(1)
				// Simulate a barge-in setting a new goal and cancelling the old turn during audit.
				r.cfg.SessionContext.SetGoal(99, "New barge-in goal", false, nil)
				cancel()
				<-supCtx.Done()
				return "", supCtx.Err()
			}
			return "OK", nil
		}

		res, err := r.RunTurnWithOptions(ctx, "Format the table", TurnOptions{StartComplex: true, DeepReasoning: true})
		if auditCalled.Load() == 0 {
			t.Fatal("expected pre-exit completion audit to be invoked")
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got err=%v res=%+v", err, res)
		}
		if res.CompletedNormally {
			t.Fatalf("expected CompletedNormally=false on audit cancel, got %+v", res)
		}
		if len(transcripts) != 0 {
			t.Fatalf("expected no stale completion transcript broadcast on cancel, got %+v", transcripts)
		}
		if gotGoal := r.cfg.SessionContext.Snapshot().ActiveGoal; gotGoal != "New barge-in goal" {
			t.Fatalf("expected barge-in goal preserved (ClearGoal not called), got %q", gotGoal)
		}
	})

	t.Run("post_settle_audit_canceled", func(t *testing.T) {
		t.Parallel()
		r, _ := newFlashLiteMiddleTestPlanner(t, true)
		r.skipFastCleanAuditInTest = false
		r.skipSettleDelayInTest = true

		var transcripts []string
		r.cfg.OnTranscript = func(_, text string, _ bool) {
			transcripts = append(transcripts, text)
		}

		ctx, cancel := context.WithCancel(context.Background())
		var step atomic.Int32
		r.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			switch step.Add(1) {
			case 1:
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
							Name: "run_js",
							Args: map[string]any{"code": `await click(120, 120);`},
						}}},
					}}},
				}, nil
			default:
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
							Name: "run_js",
							Args: map[string]any{
								"code": `await click(240, 180); await say("Stale done."); done();`,
								"done": true,
							},
						}}},
					}}},
				}, nil
			}
		}
		var auditCalled atomic.Int32
		r.supervisorFn = func(supCtx context.Context, mode, _ string, _ []byte, _ string) (string, error) {
			if mode == "audit" {
				auditCalled.Add(1)
				r.cfg.SessionContext.SetGoal(100, "Barge-in after post-settle", false, nil)
				cancel()
				<-supCtx.Done()
				return "", supCtx.Err()
			}
			return "OK", nil
		}

		res, err := r.RunTurnWithOptions(ctx, "Move the card", TurnOptions{StartComplex: true})
		if auditCalled.Load() == 0 {
			t.Fatal("expected post-settle completion audit to be invoked")
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got err=%v res=%+v", err, res)
		}
		if res.CompletedNormally {
			t.Fatalf("expected CompletedNormally=false on post-settle audit cancel, got %+v", res)
		}
		if len(transcripts) != 0 {
			t.Fatalf("expected no stale completion transcript broadcast on cancel, got %+v", transcripts)
		}
		if gotGoal := r.cfg.SessionContext.Snapshot().ActiveGoal; gotGoal != "Barge-in after post-settle" {
			t.Fatalf("expected barge-in goal preserved (ClearGoal not called), got %q", gotGoal)
		}
	})

	t.Run("audit_sub_timeout_with_live_turn_ctx_still_finishes_gracefully", func(t *testing.T) {
		t.Parallel()
		r, _ := newFlashLiteMiddleTestPlanner(t, true)
		r.skipFastCleanAuditInTest = false
		r.skipSettleDelayInTest = true

		var step atomic.Int32
		r.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			switch step.Add(1) {
			case 1:
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
							Name: "run_js",
							Args: map[string]any{"code": `await click(120, 120);`},
						}}},
					}}},
				}, nil
			case 2:
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
							Name: "run_js",
							Args: map[string]any{"code": `await click(240, 180);`},
						}}},
					}}},
				}, nil
			default:
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role:  genai.RoleModel,
						Parts: []*genai.Part{genai.NewPartFromText("All done.")},
					}}},
				}, nil
			}
		}
		var auditCalled atomic.Int32
		r.supervisorFn = func(_ context.Context, mode, _ string, _ []byte, _ string) (string, error) {
			if mode == "audit" {
				auditCalled.Add(1)
				return "", context.DeadlineExceeded
			}
			return "OK", nil
		}

		res, err := r.RunTurnWithOptions(context.Background(), "Format the table", TurnOptions{StartComplex: true, DeepReasoning: true})
		if auditCalled.Load() == 0 {
			t.Fatal("expected pre-exit completion audit to be invoked")
		}
		if err != nil {
			t.Fatalf("expected nil err on benign audit sub-timeout, got %v", err)
		}
		if !res.CompletedNormally || res.Text != "All done." {
			t.Fatalf("expected CompletedNormally=true and Text='All done.', got %+v", res)
		}
	})

	t.Run("cancel_between_steps_returns_cancelled_without_finalizing", func(t *testing.T) {
		t.Parallel()
		e, _, sctx := newTestTurnEngine(t, "Multi-step task", TurnOptions{})
		sctx.SetGoal(50, "Barge-in replacement goal", false, nil)
		var transcripts []string
		e.r.cfg.OnTranscript = func(_, text string, _ bool) {
			transcripts = append(transcripts, text)
		}
		e.tl.FinalText = "Stale partial reply"
		e.cancel()

		out := e.runStep(1)
		if out.action != stepActionReturn {
			t.Fatalf("expected stepActionReturn on top-of-runStep cancel, got action=%v res=%+v err=%v",
				out.action, out.res, out.err)
		}
		if !errors.Is(out.err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", out.err)
		}
		if out.res.CompletedNormally {
			t.Fatalf("expected CompletedNormally=false on between-step cancel, got %+v", out.res)
		}
		if len(transcripts) != 0 {
			t.Fatalf("expected no transcript emitted on between-step cancel, got %+v", transcripts)
		}
		if gotGoal := sctx.Snapshot().ActiveGoal; gotGoal != "Barge-in replacement goal" {
			t.Fatalf("expected barge-in goal preserved, got %q", gotGoal)
		}
	})
}

func TestLatchDynamicScreenLatchesWithAutonomousMotionEvenWhenDragMentioned(t *testing.T) {
	t.Parallel()
	e, _, _ := newTestTurnEngine(t, "Drag from bank to bank and draw a stroke across the gap", TurnOptions{})
	e.needsDrag = true
	e.genCfg = &genai.GenerateContentConfig{}
	e.r.cfg.HostBridge = &fakePlannerBridge{}
	mb := NewFrameMailbox()
	e.r.cfg.Mailbox = mb
	// Simulate autonomous motion (>=2 distinct frames >=320ms apart, no recent mutating action).
	mb.lastAutoMotionNs.Store(time.Now().UnixNano())
	mb.autoMotionCount.Store(3)

	e.latchDynamicScreenIfDetected(&stepRunCtx{stepNum: 1})
	if !e.isDynamicScreen {
		t.Fatalf("expected isDynamicScreen=true when HasAutonomousMotion() is true even with drag/stroke prompt")
	}

	// Without autonomous motion (static canvas), isDynamicScreen must remain false.
	eStatic, _, _ := newTestTurnEngine(t, "Drag a rectangle on the static canvas", TurnOptions{})
	eStatic.needsDrag = true
	eStatic.genCfg = &genai.GenerateContentConfig{}
	eStatic.r.cfg.HostBridge = &fakePlannerBridge{}
	eStatic.r.cfg.Mailbox = NewFrameMailbox()
	eStatic.latchDynamicScreenIfDetected(&stepRunCtx{stepNum: 1})
	if eStatic.isDynamicScreen {
		t.Fatalf("expected isDynamicScreen=false on static canvas without autonomous motion")
	}

	// Build a genuine dense 8-control lobby summary via Desktop.ApplyControlsSnapshot so parseAXControlsSummary sees 8 controls.
	lobbyDS := desktop.NewState()
	lobbyCtrls := make([]desktop.Control, 8)
	for i := range lobbyCtrls {
		lobbyCtrls[i] = desktop.Control{
			ID: i + 1, Label: "Btn" + string(rune('A'+i)), Role: "button",
			X: 100 + i*80, Y: 50, W: 60, H: 24,
		}
	}
	lobbyChange := lobbyDS.ApplyControlsSnapshot("Google Chrome", lobbyCtrls, nil, "", "")
	if got := len(parseAXControlsSummary(lobbyChange.Summary)); got != 8 {
		t.Fatalf("test setup error: expected 8 parsed lobby controls, got %d from %q", got, lobbyChange.Summary)
	}

	// Live Desktop controls (2) must override a stale 8-control lastAXSummary from a lobby screen.
	eTransition, _, _ := newTestTurnEngine(t, "Play live canvas", TurnOptions{})
	eTransition.genCfg = &genai.GenerateContentConfig{}
	eTransition.r.cfg.HostBridge = &fakePlannerBridge{}
	eTransition.r.cfg.Mailbox = mb
	eTransition.lastAXSummary = lobbyChange.Summary
	ds := desktop.NewState()
	ds.ApplyControlsSnapshot("Google Chrome", []desktop.Control{
		{ID: 1, Label: "Exit", Role: "button", X: 950, Y: 40, W: 40, H: 20},
		{ID: 2, Label: "Sound", Role: "button", X: 880, Y: 40, W: 40, H: 20},
	}, nil, "", "")
	eTransition.r.cfg.Desktop = ds
	eTransition.latchDynamicScreenIfDetected(&stepRunCtx{stepNum: 1})
	if !eTransition.isDynamicScreen {
		t.Fatalf("expected live low-control Desktop snapshot to override stale dense lastAXSummary and latch isDynamicScreen")
	}

	// Fresh zero-control Desktop snapshot (pure bitmap canvas) must ALSO override a stale 8-control lastAXSummary.
	eZero, _, _ := newTestTurnEngine(t, "Play pure bitmap canvas", TurnOptions{})
	eZero.genCfg = &genai.GenerateContentConfig{}
	eZero.r.cfg.HostBridge = &fakePlannerBridge{}
	eZero.r.cfg.Mailbox = mb
	eZero.lastAXSummary = lobbyChange.Summary
	dsZero := desktop.NewState()
	dsZero.ApplyControlsSnapshot("Google Chrome", nil, nil, "", "")
	eZero.r.cfg.Desktop = dsZero
	eZero.latchDynamicScreenIfDetected(&stepRunCtx{stepNum: 1})
	if !eZero.isDynamicScreen {
		t.Fatalf("expected fresh 0-control Desktop snapshot to override stale dense lastAXSummary and latch isDynamicScreen")
	}
}

func TestFrameMailboxHasAutonomousMotionWithoutLiveMarkSent(t *testing.T) {
	t.Parallel()
	mb := NewFrameMailbox()
	f1 := makeDistinctTestJPEG(t, 10, 230, 50, 50)
	f2 := makeDistinctTestJPEG(t, 60, 50, 230, 80)
	f3 := makeDistinctTestJPEG(t, 110, 60, 120, 240)
	f4 := makeDistinctTestJPEG(t, 35, 220, 180, 40)
	f5 := makeDistinctTestJPEG(t, 85, 190, 40, 210)

	if _, err := mb.Put(1, 64, 36, f1); err != nil {
		t.Fatalf("put f1: %v", err)
	}
	// Simulate 2 own clicks spaced ~1s apart where CDP pushes the post-action frame
	// BEFORE action_ack / TriggerPushAfter (guarded by BeginAction/EndAction).
	mb.BeginAction()
	if _, err := mb.Put(2, 64, 36, f2); err != nil {
		t.Fatalf("put post-click1 f2: %v", err)
	}
	mb.EndAction()
	mb.TriggerPushAfter(1)
	mb.lastActionNs.Store(time.Now().Add(-1100 * time.Millisecond).UnixNano())

	mb.BeginAction()
	if _, err := mb.Put(3, 64, 36, f3); err != nil {
		t.Fatalf("put post-click2 f3: %v", err)
	}
	mb.EndAction()
	mb.TriggerPushAfter(2)
	if mb.HasAutonomousMotion() {
		t.Fatal("own clicks whose post-action frames arrive before TriggerPushAfter must NOT set HasAutonomousMotion")
	}

	// Long in-flight action (>500ms after BeginAction) must still block motion counting until EndAction.
	mb.BeginAction()
	mb.lastActionNs.Store(time.Now().Add(-600 * time.Millisecond).UnixNano())
	for i, img := range [][]byte{f1, f2, f4, f5} {
		if _, err := mb.Put(int64(20+i), 64, 36, img); err != nil {
			t.Fatalf("put in-flight %d: %v", i, err)
		}
		mb.lastAutoMotionNs.Store(time.Now().Add(-400 * time.Millisecond).UnixNano())
	}
	mb.EndAction()
	if mb.HasAutonomousMotion() {
		t.Fatal("frames arriving while BeginAction is still in flight (>500ms) must NOT set HasAutonomousMotion")
	}

	// Identical static frames must not trigger autonomous motion even while postActionTarget is still set.
	mb.lastActionNs.Store(time.Now().Add(-700 * time.Millisecond).UnixNano())
	if _, err := mb.Put(4, 64, 36, f3); err != nil {
		t.Fatalf("put static f3: %v", err)
	}
	if mb.HasAutonomousMotion() {
		t.Fatal("static identical frame must not set HasAutonomousMotion")
	}

	// One-off loading + result repaints (2 transitions) within 3s of an own action must not falsely latch,
	// AND must not flip to true later once >3s elapses after the click.
	if _, err := mb.Put(5, 64, 36, f1); err != nil {
		t.Fatalf("put paint1: %v", err)
	}
	mb.lastAutoMotionNs.Store(time.Now().Add(-400 * time.Millisecond).UnixNano())
	if _, err := mb.Put(6, 64, 36, f2); err != nil {
		t.Fatalf("put paint2: %v", err)
	}
	if mb.HasAutonomousMotion() {
		t.Fatal("2 one-off post-click repaints within 3s must not falsely latch HasAutonomousMotion")
	}
	// Simulate 3.4s having elapsed since the click (lastAutoMotionNs was 1.3s after click -> still within 3s of lastAct).
	now := time.Now()
	mb.lastActionNs.Store(now.Add(-3400 * time.Millisecond).UnixNano())
	mb.lastAutoMotionNs.Store(now.Add(-2100 * time.Millisecond).UnixNano())
	if mb.HasAutonomousMotion() {
		t.Fatal("2 one-off post-click repaints must not flip to true once 3s elapses after click")
	}

	// A second click 2s later followed by 2 more repaints must restart the count (not accumulate 2+2=4).
	mb.lastActionNs.Store(now.Add(-1400 * time.Millisecond).UnixNano())
	if _, err := mb.Put(7, 64, 36, f4); err != nil {
		t.Fatalf("put second-click paint1: %v", err)
	}
	mb.lastAutoMotionNs.Store(time.Now().Add(-400 * time.Millisecond).UnixNano())
	if _, err := mb.Put(8, 64, 36, f5); err != nil {
		t.Fatalf("put second-click paint2: %v", err)
	}
	if mb.HasAutonomousMotion() {
		t.Fatal("post-click repaints across separate clicks must not accumulate into HasAutonomousMotion")
	}

	// Continuous autonomous motion (4 transitions >=320ms apart) must latch even without MarkSent.
	mb.lastAutoMotionNs.Store(time.Now().Add(-400 * time.Millisecond).UnixNano())
	if _, err := mb.Put(9, 64, 36, f1); err != nil {
		t.Fatalf("put auto3: %v", err)
	}
	mb.lastAutoMotionNs.Store(time.Now().Add(-400 * time.Millisecond).UnixNano())
	if _, err := mb.Put(10, 64, 36, f2); err != nil {
		t.Fatalf("put auto4: %v", err)
	}
	if !mb.HasAutonomousMotion() {
		t.Fatal("expected HasAutonomousMotion=true after 4 autonomous frames >500ms after TriggerPushAfter without MarkSent")
	}
}

func TestHealthyActiveDeadlineHonorsExplicitParentCtxUpTo5m(t *testing.T) {
	t.Parallel()
	now := time.Now()
	parentCtx, cancel := context.WithDeadline(context.Background(), now.Add(5*time.Minute))
	defer cancel()
	e, _, _ := newTestTurnEngine(t, "multi-round active task", TurnOptions{})
	e.parentCtx = parentCtx
	e.t0 = now.Add(-175 * time.Second)
	e.turnDeadline = now.Add(5 * time.Second)
	e.maxSteps = 48
	e.tl.MutatingSteps = 20

	sc := &stepRunCtx{
		step: 20,
		sl:   stepLedger{AllOK: true},
	}
	e.autoExtendHealthyBudget(sc, 0)
	if !e.turnDeadline.After(e.t0.Add(3 * time.Minute)) {
		t.Fatalf("expected healthy active deadline to extend past 3m when parentCtx allows 5m, got +%s",
			e.turnDeadline.Sub(e.t0).Round(time.Second))
	}

	// Without a parentCtx deadline, cap remains at 3m.
	eNoDL, _, _ := newTestTurnEngine(t, "voice active task", TurnOptions{})
	eNoDL.parentCtx = context.Background()
	eNoDL.t0 = now.Add(-175 * time.Second)
	eNoDL.turnDeadline = now.Add(5 * time.Second)
	eNoDL.maxSteps = 48
	eNoDL.tl.MutatingSteps = 20
	eNoDL.autoExtendHealthyBudget(sc, 0)
	if eNoDL.turnDeadline.After(eNoDL.t0.Add(3*time.Minute + time.Second)) {
		t.Fatalf("expected unbounded parentCtx to remain capped at 3m, got +%s",
			eNoDL.turnDeadline.Sub(eNoDL.t0).Round(time.Second))
	}
}
