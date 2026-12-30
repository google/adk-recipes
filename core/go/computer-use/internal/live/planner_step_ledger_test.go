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
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"google.golang.org/genai"

	"github.com/google/adk-recipes/core/go/computer-use/internal/actions"
	"github.com/google/adk-recipes/core/go/computer-use/internal/jscanvas"
)

func TestDecideStepExit(t *testing.T) {
	t.Parallel()

	baseCleanDone := func() stepExitInput {
		return stepExitInput{
			Step:              0,
			StepModel:         DefaultPlannerModel,
			Goal:              "click submit",
			AllOK:             true,
			VisualChanged:     true,
			HasTerminalAction: true,
			StepDeclaredDone:  true,
			StepMutateCalls:   1,
			StepTools:         []string{"run_js"},
			UsedRunJS:         true,
		}
	}

	tests := []struct {
		name  string
		in    func() stepExitInput
		check func(t *testing.T, dec stepExitDecision)
	}{
		{
			name: "model_done_exit_clean",
			in:   baseCleanDone,
			check: func(t *testing.T, dec stepExitDecision) {
				if !dec.ModelDoneExit || !dec.BaseCanEarlyExit || !dec.CanEarlyExit {
					t.Fatalf("expected clean model done early exit, got %+v", dec)
				}
				if !dec.AllowDoneFastExit || !dec.AllowWatchHandoff {
					t.Fatalf("expected AllowDoneFastExit and AllowWatchHandoff true, got %+v", dec)
				}
				if dec.ExitPath != "" {
					t.Fatalf("expected empty exitPath for standard early exit, got %q", dec.ExitPath)
				}
			},
		},
		{
			name: "deep_reasoning_blocks_done_fast_exit_but_preserves_watch_handoff",
			in: func() stepExitInput {
				in := baseCleanDone()
				in.DeepReasoning = true
				in.CurrentExitPath = "stale_path"
				return in
			},
			check: func(t *testing.T, dec stepExitDecision) {
				if dec.CanEarlyExit || dec.AllowDoneFastExit {
					t.Fatalf("expected deepReasoning to block early/fast exit, got %+v", dec)
				}
				if !dec.AllowWatchHandoff {
					t.Fatalf("expected AllowWatchHandoff=true on deepReasoning with no veto/guidance")
				}
				if dec.ExitPath != "" {
					t.Fatalf("expected ExitPath cleared on veto, got %q", dec.ExitPath)
				}
			},
		},
		{
			name: "long_horizon_blocks_done_fast_exit_but_preserves_watch_handoff",
			in: func() stepExitInput {
				in := baseCleanDone()
				in.LongHorizon = true
				return in
			},
			check: func(t *testing.T, dec stepExitDecision) {
				if dec.AllowDoneFastExit {
					t.Fatalf("expected AllowDoneFastExit=false on LongHorizon")
				}
				if !dec.AllowWatchHandoff {
					t.Fatalf("expected AllowWatchHandoff=true on >=5s LongHorizon watch")
				}
			},
		},
		{
			name: "supervisor_veto_blocks_both_done_fast_exit_and_watch_handoff",
			in: func() stepExitInput {
				in := baseCleanDone()
				in.ConsecutiveSupervisorVeto = 1
				return in
			},
			check: func(t *testing.T, dec stepExitDecision) {
				if dec.AllowDoneFastExit || dec.AllowWatchHandoff {
					t.Fatalf("expected supervisor veto to block both fast exit and watch handoff, got %+v", dec)
				}
			},
		},
		{
			name: "unresolved_monitor_guidance_blocks_both_done_fast_exit_and_watch_handoff",
			in: func() stepExitInput {
				in := baseCleanDone()
				in.UnresolvedMonitorGuidance = true
				return in
			},
			check: func(t *testing.T, dec stepExitDecision) {
				if dec.AllowDoneFastExit || dec.AllowWatchHandoff {
					t.Fatalf("expected unresolved monitor guidance to block fast exit and watch handoff, got %+v", dec)
				}
			},
		},
		{
			name: "post_js_confirmed_done_overrides_and_sets_exit_path",
			in: func() stepExitInput {
				in := baseCleanDone()
				in.DeepReasoning = true
				in.PostJSEvaluated = true
				in.PostJSConfirmedDone = true
				in.PostJSLastVerdictDone = true
				in.PostJSWatchedUnresolved = true
				in.StepHadOpenURL = true
				return in
			},
			check: func(t *testing.T, dec stepExitDecision) {
				if !dec.CanEarlyExit || dec.ExitPath != "post_js_chokepoint_done" {
					t.Fatalf("expected post_js_chokepoint_done early exit, got %+v", dec)
				}
				if !dec.OpenURLVerifiedAchieved {
					t.Fatalf("expected OpenURLVerifiedAchieved=true on PostJSConfirmedDone")
				}
				if !dec.WatchedUnresolved {
					t.Fatalf("expected WatchedUnresolved=true from PostJSWatchedUnresolved")
				}
				if dec.PrevStepHubRejectedDone {
					t.Fatalf("expected PrevStepHubRejectedDone=false on ConfirmedDone")
				}
			},
		},
		{
			name: "post_js_evaluated_not_confirmed_clears_early_exit_and_exit_path",
			in: func() stepExitInput {
				in := baseCleanDone()
				in.CurrentExitPath = "post_js_chokepoint_done"
				in.PostJSEvaluated = true
				in.PostJSConfirmedDone = false
				in.PostJSLastVerdictDone = false
				return in
			},
			check: func(t *testing.T, dec stepExitDecision) {
				if dec.CanEarlyExit {
					t.Fatalf("expected CanEarlyExit=false when PostJSEvaluated && !PostJSConfirmedDone")
				}
				if dec.ExitPath != "" {
					t.Fatalf("expected ExitPath cleared, got %q", dec.ExitPath)
				}
				if !dec.ClearFinalText {
					t.Fatalf("expected ClearFinalText=true")
				}
				if !dec.PrevStepHubRejectedDone {
					t.Fatalf("expected PrevStepHubRejectedDone=true when evaluated non-done without lastVerdictDone")
				}
			},
		},
		{
			name: "post_js_last_verdict_done_excluded_from_prev_step_hub_rejected_done",
			in: func() stepExitInput {
				in := baseCleanDone()
				in.PostJSEvaluated = true
				in.PostJSConfirmedDone = false
				in.PostJSLastVerdictDone = true
				return in
			},
			check: func(t *testing.T, dec stepExitDecision) {
				if dec.CanEarlyExit || dec.ExitPath != "" {
					t.Fatalf("expected CanEarlyExit=false and ExitPath=\"\", got %+v", dec)
				}
				if dec.PrevStepHubRejectedDone {
					t.Fatalf("expected PrevStepHubRejectedDone=false when PostJSLastVerdictDone=true")
				}
			},
		},
		{
			name: "post_js_only_needs_verbal_reply_clears_exit_without_trouble_or_rejected_flag",
			in: func() stepExitInput {
				in := baseCleanDone()
				in.PostJSEvaluated = true
				in.PostJSOnlyNeedsVerbalReply = true
				return in
			},
			check: func(t *testing.T, dec stepExitDecision) {
				if dec.CanEarlyExit || dec.ExitPath != "" || !dec.ClearFinalText {
					t.Fatalf("expected verbal-reply veto clearing exit/text, got %+v", dec)
				}
				if dec.MarkTurnTrouble || dec.PrevStepHubRejectedDone {
					t.Fatalf("expected MarkTurnTrouble=false and PrevStepHubRejectedDone=false, got %+v", dec)
				}
			},
		},
		{
			name: "post_js_rejected_premature_done_marks_trouble_and_rejected",
			in: func() stepExitInput {
				in := baseCleanDone()
				in.PostJSEvaluated = true
				in.PostJSRejectedPrematureDone = true
				return in
			},
			check: func(t *testing.T, dec stepExitDecision) {
				if dec.CanEarlyExit || dec.ExitPath != "" || !dec.ClearFinalText {
					t.Fatalf("expected premature done rejection to clear exit/text, got %+v", dec)
				}
				if !dec.MarkTurnTrouble || !dec.PrevStepHubRejectedDone {
					t.Fatalf("expected MarkTurnTrouble and PrevStepHubRejectedDone true, got %+v", dec)
				}
			},
		},
		{
			name: "flash_lite_dynamic_screen_veto_blocks_exit_and_escalates",
			in: func() stepExitInput {
				in := baseCleanDone()
				in.StepModel = FlashLiteMiddleModel
				in.FlashLiteMiddleActive = true
				in.DynamicScreenForFlashLite = true
				in.CurrentExitPath = "early_exit"
				return in
			},
			check: func(t *testing.T, dec stepExitDecision) {
				if dec.CanEarlyExit || dec.ExitPath != "" || !dec.ClearFinalText {
					t.Fatalf("expected dynamic-screen veto to block early exit & clear text/exitPath, got %+v", dec)
				}
				if !dec.EscalateFlashLiteMiddle || !dec.StepFlashLiteEscalate ||
					dec.FlashLiteEscalateReason != "flash_lite_dynamic_screen" {
					t.Fatalf("expected flash_lite_dynamic_screen escalation, got %+v", dec)
				}
			},
		},
		{
			name: "flash_lite_dynamic_screen_veto_skipped_when_post_js_confirmed_done",
			in: func() stepExitInput {
				in := baseCleanDone()
				in.StepModel = FlashLiteMiddleModel
				in.FlashLiteMiddleActive = true
				in.DynamicScreenForFlashLite = true
				in.PostJSEvaluated = true
				in.PostJSConfirmedDone = true
				return in
			},
			check: func(t *testing.T, dec stepExitDecision) {
				if !dec.CanEarlyExit || dec.ExitPath != "post_js_chokepoint_done" {
					t.Fatalf("expected PostJSConfirmedDone to skip Flash-Lite dynamic-screen veto, got %+v", dec)
				}
				if dec.EscalateFlashLiteMiddle || dec.StepFlashLiteEscalate || dec.FlashLiteEscalateReason != "" {
					t.Fatalf("expected no dynamic-screen escalation when PostJSConfirmedDone=true, got %+v", dec)
				}
			},
		},
		{
			name: "flash_lite_honesty_fail_closed_no_verifier",
			in: func() stepExitInput {
				in := baseCleanDone()
				in.StepModel = FlashLiteMiddleModel
				in.FlashLiteMiddleActive = true
				in.Verify = stepVerifyOutcome{Status: stepVerifyNoClient}
				return in
			},
			check: func(t *testing.T, dec stepExitDecision) {
				if dec.CanEarlyExit || dec.ExitPath != "" || !dec.ClearFinalText {
					t.Fatalf("expected Flash-Lite fail-closed on missing verifier, got %+v", dec)
				}
				if !dec.EscalateComplex || !dec.EscalateFlashLiteMiddle || !dec.MarkTurnTrouble {
					t.Fatalf("expected complex + flash-lite escalation and trouble flag, got %+v", dec)
				}
				if !slices.Contains(dec.ExtraStepNotes, "flash_lite_honesty_no_verifier") {
					t.Fatalf("expected no_verifier note, got %v", dec.ExtraStepNotes)
				}
			},
		},
		{
			name: "flash_lite_honesty_fail_closed_skipped_in_test_mode",
			in: func() stepExitInput {
				in := baseCleanDone()
				in.StepModel = FlashLiteMiddleModel
				in.FlashLiteMiddleActive = true
				in.SkipFastCleanAuditInTest = true
				in.Verify = stepVerifyOutcome{Status: stepVerifyNoClient}
				return in
			},
			check: func(t *testing.T, dec stepExitDecision) {
				if !dec.CanEarlyExit {
					t.Fatalf("expected SkipFastCleanAuditInTest to allow early exit without verifier, got %+v", dec)
				}
			},
		},
		{
			name: "flash_lite_honesty_fail_closed_empty_frame",
			in: func() stepExitInput {
				in := baseCleanDone()
				in.StepModel = FlashLiteMiddleModel
				in.FlashLiteMiddleActive = true
				in.Verify = stepVerifyOutcome{Status: stepVerifyEmptyFrame}
				return in
			},
			check: func(t *testing.T, dec stepExitDecision) {
				if dec.CanEarlyExit || !dec.EscalateComplex ||
					!slices.Contains(dec.ExtraStepNotes, "flash_lite_honesty_empty_frame") {
					t.Fatalf("expected empty_frame fail-closed veto, got %+v", dec)
				}
			},
		},
		{
			name: "flash_lite_honesty_fail_closed_verify_error",
			in: func() stepExitInput {
				in := baseCleanDone()
				in.StepModel = FlashLiteMiddleModel
				in.FlashLiteMiddleActive = true
				in.Verify = stepVerifyOutcome{Status: stepVerifyError}
				return in
			},
			check: func(t *testing.T, dec stepExitDecision) {
				if dec.CanEarlyExit || !dec.EscalateComplex ||
					!slices.Contains(dec.ExtraStepNotes, "flash_lite_honesty_verify_error") {
					t.Fatalf("expected verify_error fail-closed veto, got %+v", dec)
				}
			},
		},
		{
			name: "flash_lite_honesty_gate_low_achieved_vetoes_and_clears_text",
			in: func() stepExitInput {
				in := baseCleanDone()
				in.StepModel = FlashLiteMiddleModel
				in.FlashLiteMiddleActive = true
				in.Verify = stepVerifyOutcome{
					Status:       stepVerifyEvaluated,
					AchievedProb: plannerFlashLiteVerifyAchievedMinP - 0.1,
					MissedProb:   0.1,
				}
				return in
			},
			check: func(t *testing.T, dec stepExitDecision) {
				if dec.CanEarlyExit || dec.ExitPath != "" || !dec.ClearFinalText || !dec.EscalateComplex ||
					!dec.EscalateFlashLiteMiddle {
					t.Fatalf("expected flash-lite verify miss veto, got %+v", dec)
				}
				if dec.VerifyMissedNote != plannerFlashLiteVerifyIncompleteNote {
					t.Fatalf("unexpected VerifyMissedNote: %q", dec.VerifyMissedNote)
				}
			},
		},
		{
			name: "standard_step_verify_missed_with_unchanged_screen_escalates",
			in: func() stepExitInput {
				in := baseCleanDone()
				in.StepTools = []string{"click"}
				in.UsedRunJS = false
				in.Verify = stepVerifyOutcome{
					Status:          stepVerifyEvaluated,
					AchievedProb:    0.1,
					MissedProb:      plannerStepVerifyMissedMinP + 0.05,
					ScreenUnchanged: true,
				}
				return in
			},
			check: func(t *testing.T, dec stepExitDecision) {
				if dec.CanEarlyExit || dec.ExitPath != "" || !dec.MarkTurnTrouble || !dec.EscalateComplex {
					t.Fatalf("expected verify miss veto + escalation, got %+v", dec)
				}
				if dec.ClearFinalText {
					t.Fatalf("standard step verify veto should not set ClearFinalText")
				}
				if dec.VerifyMissedNote != plannerDecisionsVerifyMissedDirective {
					t.Fatalf("unexpected VerifyMissedNote: %q", dec.VerifyMissedNote)
				}
			},
		},
		{
			name: "step0_open_url_allowed_once_verify_confirms_achieved",
			in: func() stepExitInput {
				in := baseCleanDone()
				in.Step = 0
				in.StepHadOpenURL = true
				in.StepTools = []string{"run_js"}
				in.UsedRunJS = true
				in.Verify = stepVerifyOutcome{
					Status:       stepVerifyEvaluated,
					AchievedProb: plannerStepVerifyAchievedMinP + 0.1,
					MissedProb:   0.05,
				}
				return in
			},
			check: func(t *testing.T, dec stepExitDecision) {
				if !dec.CanEarlyExit || !dec.OpenURLVerifiedAchieved {
					t.Fatalf("expected verified Step-0 openUrl to early exit, got %+v", dec)
				}
			},
		},
		{
			name: "live_append_directive_vetoes_post_js_confirmed_done_and_clears_exit_path",
			in: func() stepExitInput {
				in := baseCleanDone()
				in.PostJSEvaluated = true
				in.PostJSConfirmedDone = true
				in.HasLiveAppendDirectives = true
				return in
			},
			check: func(t *testing.T, dec stepExitDecision) {
				if dec.CanEarlyExit || dec.ExitPath != "" {
					t.Fatalf("expected live append directive to veto exit and clear ExitPath, got %+v", dec)
				}
			},
		},
		{
			name: "question_prompt_without_spoken_reply_blocks_exit_and_needs_voice_reply",
			in: func() stepExitInput {
				in := baseCleanDone()
				in.Goal = "what is the total balance?"
				in.StepSpokeReply = false
				return in
			},
			check: func(t *testing.T, dec stepExitDecision) {
				if dec.CanEarlyExit || !dec.BlockQuestionEarlyExit || !dec.VoiceReplyNeeded {
					t.Fatalf("expected question prompt without spoken reply to block exit, got %+v", dec)
				}
			},
		},
		{
			name: "watched_unresolved_clears_on_fresh_mutation_without_wait",
			in: func() stepExitInput {
				in := baseCleanDone()
				in.PrevWatchedUnresolved = true
				in.StepMutateCalls = 1
				return in
			},
			check: func(t *testing.T, dec stepExitDecision) {
				if dec.WatchedUnresolved {
					t.Fatalf("expected fresh mutation without unresolved wait to clear WatchedUnresolved")
				}
			},
		},
		{
			name: "watched_unresolved_set_on_failed_wait_for_change",
			in: func() stepExitInput {
				in := baseCleanDone()
				in.StepHadWaitForChange = true
				in.StepWaitForChangeSuccess = false
				return in
			},
			check: func(t *testing.T, dec stepExitDecision) {
				if !dec.WatchedUnresolved {
					t.Fatalf("expected unresolved wait_for_change to set WatchedUnresolved")
				}
			},
		},
	}

	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dec := decideStepExit(tc.in())
			tc.check(t, dec)
		})
	}
}

func TestStepLedgerAbsorbPostJSOutcome(t *testing.T) {
	t.Parallel()

	t.Run("confirmed_done_with_mutation_and_watch", func(t *testing.T) {
		t.Parallel()
		sl := newStepLedger()
		sl.HadWaitForChange = true
		sl.WaitForChangeSuccess = true
		var tl turnLedger
		frame := []byte{0xff, 0xd8, 0xff}

		term := sl.absorbPostJSOutcome(postJSChokepointOutcome{
			Evaluated:         true,
			ConfirmedDone:     true,
			LastVerdictDone:   true,
			WatchedUnresolved: true,
			HadMutation:       true,
			ActionsExecuted:   2,
			ToolsRun:          []string{"decisions_click", "decisions_stage"},
			TotalLLMMs:        140.5,
			TotalExecMs:       55.2,
			LatestFrame:       frame,
			FinalText:         "  Submitted the form. ",
			HistoryEntries:    []string{"post_js: clicked Submit"},
			SummaryNote:       "[POST-JS]: confirmed done",
		}, &tl, DefaultPlannerModel, nil)

		if term != "" {
			t.Fatalf("expected non-terminal empty reason, got %q", term)
		}
		if !sl.PostJSEvaluated || !sl.PostJSConfirmedDone || !sl.PostJSLastVerdictDone || !sl.PostJSWatchedUnresolved ||
			!sl.OpenURLVerifiedAchieved {
			t.Fatalf("unexpected post-JS flags on stepLedger: %+v", sl)
		}
		if sl.ExitPath != "post_js_chokepoint_done" || tl.ExitPath != "post_js_chokepoint_done" {
			t.Fatalf("expected exitPath post_js_chokepoint_done, got sl=%q tl=%q", sl.ExitPath, tl.ExitPath)
		}
		if sl.FinalText != "Submitted the form." || tl.FinalText != "Submitted the form." {
			t.Fatalf("expected trimmed FinalText, got sl=%q tl=%q", sl.FinalText, tl.FinalText)
		}
		if tl.TotalToolCalls != 2 || tl.MutatingSteps != 1 || tl.MutateSeq != 1 || tl.MutateSeqAtomic.Load() != 1 ||
			sl.MutateCalls != 2 ||
			sl.ToolCalls != 2 {
			t.Fatalf(
				"unexpected mutation counters: sl.MutateCalls=%d tl.TotalToolCalls=%d tl.MutatingSteps=%d tl.MutateSeq=%d",
				sl.MutateCalls,
				tl.TotalToolCalls,
				tl.MutatingSteps,
				tl.MutateSeq,
			)
		}
		if tl.TotalLLMMs != 140.5 || tl.TotalExecMs != 55.2 {
			t.Fatalf("unexpected timings: llm=%v exec=%v", tl.TotalLLMMs, tl.TotalExecMs)
		}
		if len(sl.PreCapturedVerifyFrame) != 3 {
			t.Fatalf("expected LatestFrame stored in PreCapturedVerifyFrame")
		}
		if !slices.Equal(sl.CalledTools, []string{"decisions_click", "decisions_stage"}) ||
			!slices.Equal(tl.CalledTools, []string{"decisions_click", "decisions_stage"}) {
			t.Fatalf("unexpected CalledTools: sl=%v tl=%v", sl.CalledTools, tl.CalledTools)
		}
		if !slices.Contains(sl.ActionSummaries, "post_js: clicked Submit") ||
			!slices.Contains(sl.StepNotes, "[POST-JS]: confirmed done") {
			t.Fatalf("missing history/notes: summaries=%v notes=%v", sl.ActionSummaries, sl.StepNotes)
		}
		// WatchedUnresolved was true and LastStageExecuted was false, so HadWaitForChange stays true.
		if !sl.HadWaitForChange {
			t.Fatalf("expected HadWaitForChange preserved when WatchedUnresolved=true")
		}
	})

	t.Run("had_mutation_without_watch_clears_wait_and_last_stage_updates_wait", func(t *testing.T) {
		t.Parallel()
		sl := newStepLedger()
		sl.HadWaitForChange = true
		sl.WaitForChangeSuccess = true
		var tl turnLedger

		sl.absorbPostJSOutcome(postJSChokepointOutcome{
			Evaluated:       true,
			HadMutation:     true,
			ActionsExecuted: 1,
		}, &tl, DefaultPlannerModel, nil)
		if sl.HadWaitForChange || sl.WaitForChangeSuccess {
			t.Fatalf("expected HadMutation without WatchedUnresolved to clear wait state")
		}

		sl2 := newStepLedger()
		sl2.WaitForChangeSuccess = true
		sl2.absorbPostJSOutcome(postJSChokepointOutcome{
			Evaluated:                  true,
			LastStageExecuted:          true,
			LastStageWatchedUnresolved: true,
		}, &tl, DefaultPlannerModel, nil)
		if !sl2.HadWaitForChange || sl2.WaitForChangeSuccess {
			t.Fatalf("expected LastStageExecuted to set HadWaitForChange=true and WaitForChangeSuccess=false")
		}
	})

	t.Run("only_needs_verbal_reply_clears_text_and_exit_path_without_trouble", func(t *testing.T) {
		t.Parallel()
		sl := newStepLedger()
		var tl turnLedger
		sl.setFinalText(&tl, "stale")
		sl.setExitPath(&tl, "stale_exit")

		term := sl.absorbPostJSOutcome(postJSChokepointOutcome{
			Evaluated:            true,
			OnlyNeedsVerbalReply: true,
		}, &tl, DefaultPlannerModel, nil)

		if term != "" {
			t.Fatalf("expected empty term, got %q", term)
		}
		if !sl.PostJSOnlyNeedsVerbalReply {
			t.Fatalf("expected PostJSOnlyNeedsVerbalReply=true")
		}
		if tl.FinalText != "" || sl.FinalText != "" || tl.ExitPath != "" || sl.ExitPath != "" {
			t.Fatalf(
				"expected text and exitPath cleared, got sl=(%q,%q) tl=(%q,%q)",
				sl.FinalText,
				sl.ExitPath,
				tl.FinalText,
				tl.ExitPath,
			)
		}
		if tl.TurnHadTrouble {
			t.Fatalf("expected TurnHadTrouble=false for OnlyNeedsVerbalReply")
		}
	})

	t.Run("rejected_premature_done_marks_trouble_and_escalates_flash_lite", func(t *testing.T) {
		t.Parallel()
		sl := newStepLedger()
		var tl turnLedger
		sl.setFinalText(&tl, "Done!")
		sl.setExitPath(&tl, "early_exit")

		term := sl.absorbPostJSOutcome(postJSChokepointOutcome{
			Evaluated:             true,
			RejectedPrematureDone: true,
			EscalateToComplex:     true,
			EscalateReason:        "hub_premature_done",
		}, &tl, FlashLiteMiddleModel, nil)

		if term != "" {
			t.Fatalf("expected empty term, got %q", term)
		}
		if !sl.PostJSRejectedPrematureDone || !tl.TurnHadTrouble || !sl.VerifyEscalateComplex ||
			!tl.FlashLiteMiddleEscalated {
			t.Fatalf(
				"expected trouble + complex/flash-lite escalation, got sl=%+v tl.TurnHadTrouble=%v tl.FlashLiteMiddleEscalated=%v",
				sl,
				tl.TurnHadTrouble,
				tl.FlashLiteMiddleEscalated,
			)
		}
		if sl.StepFlashLiteEscalateReason != "hub_premature_done" {
			t.Fatalf("expected EscalateReason propagated, got %q", sl.StepFlashLiteEscalateReason)
		}
		if tl.FinalText != "" || tl.ExitPath != "" {
			t.Fatalf("expected text and exitPath cleared, got text=%q exit=%q", tl.FinalText, tl.ExitPath)
		}
	})

	t.Run("stopped_for_gate_terminal", func(t *testing.T) {
		t.Parallel()
		sl := newStepLedger()
		var tl turnLedger

		term := sl.absorbPostJSOutcome(postJSChokepointOutcome{
			Evaluated:      true,
			StoppedForGate: true,
		}, &tl, DefaultPlannerModel, nil)

		if term != "safety_gate" {
			t.Fatalf("expected safety_gate, got %q", term)
		}
		if !sl.StoppedForGate || !tl.StoppedForGate || !tl.CompletedNormally || tl.ExitPath != "safety_gate" {
			t.Fatalf(
				"unexpected gate state: sl.StoppedForGate=%v tl.StoppedForGate=%v tl.CompletedNormally=%v tl.ExitPath=%q",
				sl.StoppedForGate,
				tl.StoppedForGate,
				tl.CompletedNormally,
				tl.ExitPath,
			)
		}
		if tl.FinalText != "Confirmation required — please approve on screen." {
			t.Fatalf("unexpected default gate text: %q", tl.FinalText)
		}
	})

	t.Run("ask_user_terminal", func(t *testing.T) {
		t.Parallel()
		sl := newStepLedger()
		var tl turnLedger

		term := sl.absorbPostJSOutcome(postJSChokepointOutcome{
			Evaluated:   true,
			AskUser:     true,
			AskQuestion: "Which account should I use?",
		}, &tl, DefaultPlannerModel, nil)

		if term != "ask_user" {
			t.Fatalf("expected ask_user, got %q", term)
		}
		if !sl.AskedUser || !tl.AskedUser || tl.AskUserQuestion != "Which account should I use?" ||
			tl.FinalText != "Which account should I use?" ||
			tl.ExitPath != "ask_user" ||
			!tl.CompletedNormally {
			t.Fatalf(
				"unexpected ask_user state: sl.AskedUser=%v tl.AskedUser=%v q=%q text=%q exit=%q done=%v",
				sl.AskedUser,
				tl.AskedUser,
				tl.AskUserQuestion,
				tl.FinalText,
				tl.ExitPath,
				tl.CompletedNormally,
			)
		}
	})

	t.Run("infeasible_unvetoed_terminal", func(t *testing.T) {
		t.Parallel()
		sl := newStepLedger()
		var tl turnLedger

		term := sl.absorbPostJSOutcome(postJSChokepointOutcome{
			Evaluated:        true,
			Infeasible:       true,
			InfeasibleReason: "Export button does not exist.",
		}, &tl, DefaultPlannerModel, func(reason string) (map[string]any, bool) {
			return nil, false
		})

		if term != "infeasible" {
			t.Fatalf("expected infeasible, got %q", term)
		}
		if !sl.ReportedInfeasible || !tl.ReportedInfeasible || tl.InfeasibleReason != "Export button does not exist." ||
			tl.FinalText != "Export button does not exist." ||
			tl.ExitPath != "infeasible" ||
			!tl.CompletedNormally {
			t.Fatalf(
				"unexpected infeasible state: sl.ReportedInfeasible=%v tl.ReportedInfeasible=%v reason=%q text=%q exit=%q done=%v",
				sl.ReportedInfeasible,
				tl.ReportedInfeasible,
				tl.InfeasibleReason,
				tl.FinalText,
				tl.ExitPath,
				tl.CompletedNormally,
			)
		}
	})

	t.Run("infeasible_vetoed_appends_hint_and_continues", func(t *testing.T) {
		t.Parallel()
		sl := newStepLedger()
		var tl turnLedger

		term := sl.absorbPostJSOutcome(postJSChokepointOutcome{
			Evaluated:        true,
			Infeasible:       true,
			InfeasibleReason: "Cannot save as JPG.",
			SummaryNote:      "initial note",
		}, &tl, DefaultPlannerModel, func(reason string) (map[string]any, bool) {
			return map[string]any{"hint": "Flatten transparency first."}, true
		})

		if term != "" {
			t.Fatalf("expected vetoed infeasible to continue, got %q", term)
		}
		if sl.ReportedInfeasible || tl.ReportedInfeasible {
			t.Fatalf("expected ReportedInfeasible=false when vetoed")
		}
		if !strings.Contains(sl.PostJSSummaryNote, "[POST-JS INFEASIBLE VETOED]: Flatten transparency first.") {
			t.Fatalf("expected veto hint in PostJSSummaryNote, got %q", sl.PostJSSummaryNote)
		}
	})
}

func TestStepLedgerAbsorbJSBlockResultAndRecordCompletion(t *testing.T) {
	t.Parallel()

	sl := newStepLedger()
	var tl turnLedger

	outMap := map[string]any{"ok": true}
	outMap, gated, axChanged := sl.absorbJSBlockResult(jscanvas.BlockResult{
		OK:              true,
		Done:            true,
		Spoken:          []string{"Saved file."},
		VisualChanged:   true,
		AXChanged:       true,
		ActionsExecuted: 6,
		TripleClicks:    2,
		HadSaveHotkey:   true,
		HadReturn:       true,
		HasPointer:      true,
		LastPointerX:    320,
		LastPointerY:    410,
	}, outMap, true, false, false, &tl, nil)

	if gated || !axChanged || !outMap["ok"].(bool) {
		t.Fatalf("unexpected return values: gated=%v axChanged=%v outMap=%v", gated, axChanged, outMap)
	}
	if !sl.UsedRunJS || !tl.UsedRunJS || !sl.StepSpokeReply || sl.StepDeclaredDone || !sl.SuperBatchDetected ||
		!tl.DidSuperBatch ||
		!tl.DidLineSelect {
		t.Fatalf(
			"unexpected JS absorption flags: sl=%+v tl.UsedRunJS=%v tl.DidSuperBatch=%v tl.DidLineSelect=%v",
			sl,
			tl.UsedRunJS,
			tl.DidSuperBatch,
			tl.DidLineSelect,
		)
	}
	if sl.FinalText != "Saved file." || tl.FinalText != "Saved file." {
		t.Fatalf("unexpected FinalText: sl=%q tl=%q", sl.FinalText, tl.FinalText)
	}

	// Say-only block (0 executed actions) implies turn done via jsSayImpliesTurnDone.
	saySL := newStepLedger()
	var sayTL turnLedger
	_, _, _ = saySL.absorbJSBlockResult(jscanvas.BlockResult{
		OK:     true,
		Done:   true,
		Spoken: []string{"Your balance is $42."},
	}, map[string]any{"ok": true}, false, false, false, &sayTL, nil)
	if !saySL.StepDeclaredDone || !saySL.StepSpokeReply || sayTL.FinalText != "Your balance is $42." {
		t.Fatalf(
			"expected say-only block to set StepDeclaredDone and Spoken text, got sl=%+v tl.FinalText=%q",
			saySL,
			sayTL.FinalText,
		)
	}

	sl.MutateCalls = 1
	sl.SingleClick = true
	sl.LastTool = "run_js"
	sl.ActionSummaries = []string{"run_js: formatted 2 rows"}
	sl.PostJSEvaluated = true
	sl.PostJSConfirmedDone = false
	sl.PostJSLastVerdictDone = true

	localState, quickMoves := tl.recordStepCompletion(&sl, 0, 1, false, " [@ Docs]")
	if !tl.PrevStepMutated || !tl.PrevStepVisualMutated || !tl.PrevStepPostJSEvaluated || !tl.Step0WasSingleClick {
		t.Fatalf(
			"unexpected prev-step flags: mutated=%v visual=%v postJS=%v step0Click=%v",
			tl.PrevStepMutated,
			tl.PrevStepVisualMutated,
			tl.PrevStepPostJSEvaluated,
			tl.Step0WasSingleClick,
		)
	}
	if tl.PrevStepHubRejectedDone {
		t.Fatalf("expected PrevStepHubRejectedDone=false when PostJSLastVerdictDone=true")
	}
	if quickMoves != "run_js: formatted 2 rows" || !localState.LastStepAXStateChanged ||
		!localState.LastStepSingleClick {
		t.Fatalf("unexpected completion return: local=%+v quickMoves=%q", localState, quickMoves)
	}
	if len(tl.RecentStepHistory) != 1 ||
		tl.RecentStepHistory[0] != "Step 1 [@ Docs]: run_js: formatted 2 rows (ok=true)" {
		t.Fatalf("unexpected RecentStepHistory: %v", tl.RecentStepHistory)
	}
}

func TestStaleStep1FinalTextClearedOnLaterMutatingStep(t *testing.T) {
	t.Parallel()

	var tl turnLedger
	sl1 := newStepLedger()
	sl1.absorbJSBlockResult(jscanvas.BlockResult{
		OK:              true,
		Status:          jscanvas.StatusDone,
		ActionsExecuted: 1,
		VisualChanged:   true,
		Spoken:          []string{"Opened Chrome."},
	}, map[string]any{"ok": true}, true, false, false, &tl, nil)
	sl1.MutateCalls = 1
	tl.recordStepCompletion(&sl1, 0, 1, false, "")
	if tl.FinalText != "Opened Chrome." {
		t.Fatalf("after step 1 tl.FinalText = %q, want %q", tl.FinalText, "Opened Chrome.")
	}

	// Step 2 mutates without calling say(...) -> stale Step-1 narration must be cleared.
	sl2 := newStepLedger()
	sl2.absorbJSBlockResult(jscanvas.BlockResult{
		OK:              true,
		Status:          jscanvas.StatusDone,
		ActionsExecuted: 2,
		VisualChanged:   true,
	}, map[string]any{"ok": true}, true, false, false, &tl, nil)
	sl2.MutateCalls = 2
	tl.recordStepCompletion(&sl2, 1, 2, false, "")
	if tl.FinalText != "" {
		t.Fatalf("after mutating step 2 without say(), tl.FinalText = %q, want empty", tl.FinalText)
	}

	// If a later mutating step DOES call done("Saved report.") without say(), the fresh
	// done() summary is accepted cleanly because stale Step-1 text was cleared first.
	tl.FinalText = "Opened Chrome."
	sl3 := newStepLedger()
	sl3.absorbJSBlockResult(jscanvas.BlockResult{
		OK:              true,
		Status:          jscanvas.StatusDone,
		ActionsExecuted: 1,
		VisualChanged:   true,
		Done:            true,
		Summary:         "Saved report.",
	}, map[string]any{"ok": true, "done": true}, true, false, false, &tl, nil)
	if tl.FinalText != "Saved report." {
		t.Fatalf("expected fresh done() summary after clearing stale Step-1 text, got %q", tl.FinalText)
	}
}

func TestChainedStageSaySurvivesRecordStepCompletion(t *testing.T) {
	t.Parallel()

	var tl turnLedger
	sl := newStepLedger()
	sl.absorbJSBlockResult(jscanvas.BlockResult{
		OK:              true,
		Status:          jscanvas.StatusDone,
		ActionsExecuted: 1,
		VisualChanged:   true,
	}, map[string]any{"ok": true}, true, false, false, &tl, nil)
	sl.MutateCalls = 1

	// Simulate chained TryDecisionsUncommentStage emitting a non-terminal say().
	const chainedReply = "Downloaded the invoice."
	sl.setFinalText(&tl, chainedReply)
	sl.StepSpokeReply = true
	sl.SpokenReplyText = chainedReply

	tl.recordStepCompletion(&sl, 0, 1, false, "")
	if tl.FinalText != chainedReply {
		t.Fatalf("chained stage say() cleared by recordStepCompletion: got %q, want %q", tl.FinalText, chainedReply)
	}
	if tl.PrevStepSpokenReply != chainedReply {
		t.Fatalf("tl.PrevStepSpokenReply = %q, want %q", tl.PrevStepSpokenReply, chainedReply)
	}
}

func TestSummarizeJSCallsAndStepLedgerIncludesRunJSActions(t *testing.T) {
	t.Parallel()

	// 1. Executed run_js actions are attached to step history via sl.JSCalls.
	var tl turnLedger
	sl := newStepLedger()
	traces := []jscanvas.ActionTrace{
		{Seq: 1, Op: "click", Target: "x=400,y=600", OK: true, Status: "ok"},
		{Seq: 2, Op: "type_text", Target: `text="Bearer sk-live-secret-token-1234567890"`, OK: true, Status: "ok"},
		{Seq: 3, Op: "hotkey", Target: "hotkey=[ctrl,s]", OK: true, Status: "ok"},
		{Seq: 4, Op: "type_text", Target: `text="super-secret-password"`, OK: false, Status: "blocked"},
		{Seq: 5, Op: "type_text", Target: `text="vault-pin-9999"`, OK: false, Status: "secure_input"},
	}
	outMap := map[string]any{
		"ok":               true,
		"actions_executed": 3,
		"status":           "done",
	}
	sl.absorbJSBlockResult(jscanvas.BlockResult{
		OK:              true,
		Status:          jscanvas.StatusDone,
		ActionsExecuted: 3,
		VisualChanged:   true,
		ActionTraces:    traces,
	}, outMap, true, false, false, &tl, nil)
	if sl.JSCalls == "" {
		t.Fatal("expected sl.JSCalls populated after absorbJSBlockResult")
	}

	fc := &genai.FunctionCall{
		Name: "run_js",
		Args: map[string]any{"code": `await click(400, 600);`},
	}
	sl.recordToolOutcome(fc, outMap, true, false, toolOutcomeContext{}, &tl)
	if sl.JSCalls != "" {
		t.Fatalf("expected sl.JSCalls consumed by recordToolOutcome, got %q", sl.JSCalls)
	}
	if len(sl.ActionSummaries) != 1 {
		t.Fatalf("expected 1 action summary, got %d (%v)", len(sl.ActionSummaries), sl.ActionSummaries)
	}
	sum := sl.ActionSummaries[0]
	if !strings.Contains(sum, "calls=[") {
		t.Fatalf("expected calls=[...] in run_js step summary, got %q", sum)
	}
	if !strings.Contains(sum, "click x=400,y=600") {
		t.Fatalf("expected executed click target in step summary, got %q", sum)
	}
	if !strings.Contains(sum, "hotkey hotkey=[ctrl,s]") {
		t.Fatalf("expected hotkey in step summary, got %q", sum)
	}
	if strings.Contains(sum, "sk-live-secret-token-1234567890") {
		t.Fatalf("secret token leaked into step summary: %q", sum)
	}
	if !strings.Contains(sum, "[REDACTED]") {
		t.Fatalf("expected scrubbed [REDACTED] marker in step summary, got %q", sum)
	}
	if strings.Contains(sum, "super-secret-password") || strings.Contains(sum, "vault-pin-9999") {
		t.Fatalf("safety-blocked targets leaked into step summary: %q", sum)
	}
	if !strings.Contains(sum, "type_text FAILED") {
		t.Fatalf("expected blocked op preserved without target as 'type_text FAILED', got %q", sum)
	}

	// 2. Direct UTF-8 rune-boundary truncation check on multibyte targets.
	longTraces := []jscanvas.ActionTrace{
		{Seq: 1, Op: "type_text", Target: strings.Repeat("日本語🚀", 30), OK: true, Status: "ok"},
		{Seq: 2, Op: "click", Target: "x=999,y=888", OK: true, Status: "ok"},
	}
	got := summarizeJSCalls(longTraces, 80)
	if len(got) > 80 {
		t.Fatalf("summarizeJSCalls exceeded maxBytes=80: got %d bytes (%q)", len(got), got)
	}
	if !utf8.ValidString(got) {
		t.Fatalf("summarizeJSCalls produced invalid UTF-8: %q", got)
	}
	if !strings.Contains(got, " ... ") {
		t.Fatalf("expected middle ellipsis in truncated summary, got %q", got)
	}
	if !strings.Contains(got, "x=999,y=888") {
		t.Fatalf("expected tail preserved after truncation, got %q", got)
	}
}

func TestUserManualEditExemptFromFlashLiteEscalation(t *testing.T) {
	t.Parallel()

	t.Run("user_manual_edit_does_not_escalate_flash_lite", func(t *testing.T) {
		t.Parallel()
		sl := newStepLedger()
		var tl turnLedger
		jsRes := jscanvas.BlockResult{
			OK:     false,
			Status: jscanvas.StatusFailed,
			Error:  actions.ErrUserManualEdit.Error(),
			ActionTraces: []jscanvas.ActionTrace{
				{Seq: 1, Op: "click", Status: "screen_changed", OK: false, Error: actions.ErrUserManualEdit.Error()},
			},
		}
		outMap := map[string]any{
			"ok":     false,
			"status": "screen_changed",
			"error":  actions.ErrUserManualEdit.Error(),
		}
		outMap, _, _ = sl.absorbJSBlockResult(jsRes, outMap, false, false, false, &tl, nil)
		sl.recordToolOutcome(
			&genai.FunctionCall{Name: "run_js", Args: map[string]any{"code": "await click(900, 900);"}},
			outMap,
			false,
			false,
			toolOutcomeContext{},
			&tl,
		)
		if sl.StepFlashLiteEscalate {
			t.Fatalf("user manual edit must NOT escalate Flash-Lite -> Helium, got reason=%q", sl.StepFlashLiteEscalateReason)
		}
	})

	t.Run("non_takeover_screen_changed_still_escalates", func(t *testing.T) {
		t.Parallel()
		sl := newStepLedger()
		var tl turnLedger
		jsRes := jscanvas.BlockResult{
			OK:     false,
			Status: "screen_changed",
			Error:  "unexpected modal dialog appeared",
		}
		outMap := map[string]any{
			"ok":     false,
			"status": "screen_changed",
			"error":  "unexpected modal dialog appeared",
		}
		outMap, _, _ = sl.absorbJSBlockResult(jsRes, outMap, false, false, false, &tl, nil)
		sl.recordToolOutcome(
			&genai.FunctionCall{Name: "run_js", Args: map[string]any{"code": "await click(900, 900);"}},
			outMap,
			false,
			false,
			toolOutcomeContext{},
			&tl,
		)
		if !sl.StepFlashLiteEscalate {
			t.Fatal("expected non-takeover screen_changed to still escalate Flash-Lite")
		}
	})
}
