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
	"strings"
	"testing"
	"unicode/utf8"

	"google.golang.org/genai"

	"github.com/google/adk-recipes/core/go/computer-use/internal/actions"
	"github.com/google/adk-recipes/core/go/computer-use/internal/jscanvas"
)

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
		!tl.DidSuperBatch {
		t.Fatalf("unexpected JS absorption flags: sl=%+v tl.UsedRunJS=%v tl.DidSuperBatch=%v", sl, tl.UsedRunJS, tl.DidSuperBatch)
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
	sl.LastTool = "run_js"
	sl.ActionSummaries = []string{"run_js: formatted 2 rows"}
	tl.recordStepCompletion(&sl, 0, 1, " [@ Docs]")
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
	tl.recordStepCompletion(&sl1, 0, 1, "")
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
	tl.recordStepCompletion(&sl2, 1, 2, "")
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

	// A stage that ran after the script says something that does not end the turn.
	const chainedReply = "Downloaded the invoice."
	sl.setFinalText(&tl, chainedReply)
	sl.StepSpokeReply = true
	sl.SpokenReplyText = chainedReply

	tl.recordStepCompletion(&sl, 0, 1, "")
	if tl.FinalText != chainedReply {
		t.Fatalf("chained stage say() cleared by recordStepCompletion: got %q, want %q", tl.FinalText, chainedReply)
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
