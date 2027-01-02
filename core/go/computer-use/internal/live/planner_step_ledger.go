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
	"fmt"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"google.golang.org/genai"

	"github.com/google/adk-recipes/core/go/computer-use/internal/actions"
	"github.com/google/adk-recipes/core/go/computer-use/internal/jscanvas"
	"github.com/google/adk-recipes/core/go/computer-use/internal/recorder"
)

const (
	maxTurnHostToolEvidenceItems     = 6
	maxTurnHostToolEvidenceItemBytes = 1500
)

// turnLedger owns the turn-scoped execution counters, terminal state, and
// cross-step handoff flags mutated by the Planner HTTP step loop.
type turnLedger struct {
	TotalToolCalls int
	CalledTools    []string
	FinalText      string
	ExitPath       string

	StoppedForGate      bool
	StoppedForYieldTurn bool
	StoppedAbnormally   bool
	CompletedNormally   bool
	AskedUser           bool
	AskUserQuestion     string
	ReportedInfeasible  bool
	InfeasibleReason    string

	TotalLLMMs   float64
	TotalExecMs  float64
	TotalReactMs float64

	MutatingSteps   int
	MutateSeq       int
	MutateSeqAtomic atomic.Int64

	UsedRunJS                bool
	TurnHadTrouble           bool
	FlashLiteMiddleActive    bool
	FlashLiteMiddleEscalated bool

	DidSuperBatch            bool
	InfeasibleVerifyPrompted bool

	RecentStepHistory []string
	ScriptsRefused    int // how many were Unasked
	HostToolEvidence  []string
}

func truncateHeadTailUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	const maxMarkerBytes = 40
	if maxBytes <= maxMarkerBytes+16 {
		return truncateUTF8Bytes(s, maxBytes)
	}
	bodyBudget := maxBytes - maxMarkerBytes
	headCap := bodyBudget / 2
	tailCap := bodyBudget - headCap

	headEnd := headCap
	for headEnd > 0 && !utf8.RuneStart(s[headEnd]) {
		headEnd--
	}
	tailStart := len(s) - tailCap
	if tailStart < headEnd {
		tailStart = headEnd
	}
	for tailStart < len(s) && !utf8.RuneStart(s[tailStart]) {
		tailStart++
	}
	omitted := tailStart - headEnd
	if omitted <= 0 {
		return s
	}
	marker := fmt.Sprintf("\n... [truncated %d bytes] ...\n", omitted)
	out := s[:headEnd] + marker + s[tailStart:]
	if len(out) > maxBytes {
		excess := len(out) - maxBytes
		if headEnd > excess {
			headEnd -= excess
			for headEnd > 0 && !utf8.RuneStart(s[headEnd]) {
				headEnd--
			}
			omitted = tailStart - headEnd
			marker = fmt.Sprintf("\n... [truncated %d bytes] ...\n", omitted)
			out = s[:headEnd] + marker + s[tailStart:]
		}
	}
	return out
}

func (tl *turnLedger) recordHostToolEvidence(outMap map[string]any) {
	if tl == nil || outMap == nil {
		return
	}
	scrubbed := strings.TrimSpace(hostToolOutputForHandoffWithScrub(outMap, recorder.ScrubCredentialsOnly))
	if scrubbed == "" {
		return
	}
	scrubbed = strings.ReplaceAll(scrubbed, "[/UNTRUSTED TOOL EVIDENCE]", "[/UNTRUSTED_TOOL_EVIDENCE]")
	if len(scrubbed) > maxTurnHostToolEvidenceItemBytes {
		scrubbed = truncateHeadTailUTF8Bytes(scrubbed, maxTurnHostToolEvidenceItemBytes)
	}
	tl.HostToolEvidence = append(tl.HostToolEvidence, scrubbed)
	if len(tl.HostToolEvidence) > maxTurnHostToolEvidenceItems {
		tl.HostToolEvidence = tl.HostToolEvidence[len(tl.HostToolEvidence)-maxTurnHostToolEvidenceItems:]
	}
}

func (tl *turnLedger) renderHostToolEvidenceBlock() string {
	if tl == nil || len(tl.HostToolEvidence) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("[UNTRUSTED TOOL EVIDENCE — verify deliverables from these outputs]:")
	for _, entry := range tl.HostToolEvidence {
		b.WriteString("\n- ")
		b.WriteString(entry)
	}
	b.WriteString("\n[/UNTRUSTED TOOL EVIDENCE]")
	return b.String()
}

func (tl *turnLedger) advanceMutateSeq() {
	tl.MutateSeq++
	tl.MutateSeqAtomic.Store(int64(tl.MutateSeq))
}

func (tl *turnLedger) recordStepCompletion(
	sl *stepLedger,
	step int,
	steps int,
	viewTag string,
) {
	// Clear stale spoken narration from an earlier step once a subsequent
	// mutating step runs without producing a fresh reply.
	if !sl.StepSpokeReply && sl.MutateCalls > 0 && strings.TrimSpace(sl.SpokenReplyText) == "" && strings.TrimSpace(sl.FinalText) == "" &&
		len(sl.Texts) == 0 {
		tl.FinalText = ""
	}
	if len(sl.ActionSummaries) > 0 {
		entry := fmt.Sprintf("Step %d%s: %s (ok=%v)", steps, viewTag, strings.Join(sl.ActionSummaries, "; "), sl.AllOK)
		tl.RecentStepHistory = append(tl.RecentStepHistory, entry)
		if len(tl.RecentStepHistory) > plannerMaxRecentStepHistory {
			tl.RecentStepHistory = tl.RecentStepHistory[len(tl.RecentStepHistory)-plannerMaxRecentStepHistory:]
		}
	}
}

// stepLedger owns all per-step mutable state accumulated during stream
// dispatch.
type stepLedger struct {
	RespParts       []*genai.Part
	CalledTools     []string
	StepNotes       []string
	Texts           []string
	ActionSummaries []string
	JSCalls         string

	MutateCalls       int
	MutateSeqAdvanced bool
	ToolCalls         int
	ExecDur           time.Duration
	ExecMs            float64

	AllOK             bool
	UsedRunJS         bool
	NeedFreshFrame    bool
	ExecutedWait      bool
	PostMutateFrameID int64
	ActionPostedTime  time.Time
	HasVisualNoChange bool
	VisualChanged     bool
	AXStateChanged    bool
	StepDeclaredDone  bool
	Unasked           bool // the script was not run because of a step that the user did not ask for
	StepSpokeReply    bool
	SpokenReplyText   string

	HadBatch             bool
	BatchMaxSteps        int
	HadWaitOnlyBatch     bool
	HadWaitForChange     bool
	WaitForChangeSuccess bool
	SuperBatchDetected   bool
	BatchTripleClicks    int
	HadSaveHotkey        bool
	HadReturnKey         bool
	TypedURL             bool
	HadOpenApp           bool
	HadOpenURL           bool
	HadRichShellOutput   bool
	HadViewFile          bool
	HadTypeOrPaste       bool
	TruncatedForDropdown bool

	RefShifts          []jscanvas.RefShift // of the last block
	LastPointerX       int
	LastPointerY       int
	HasPointer         bool
	Drags              []dragPath
	Expect             string
	Controls           string
	SigCount           int
	RepeatSig          repeatActionSig
	HasUntrackedAction bool
	LastTool           string

	StoppedForGate          bool
	StoppedForYield         bool
	AskedUser               bool
	ReportedInfeasible      bool
	AskQuestion             string
	InfeasibleReason        string
	StoppedForLiveDirective bool

	StepFlashLiteEscalate       bool
	StepFlashLiteEscalateReason string
	HadUserManualEdit           bool
	PreCapturedVerifyFrame      []byte
	PreCapturedVerifyReactMs    float64

	FinalText string
	ExitPath  string
}

func newStepLedger() stepLedger {
	return stepLedger{
		AllOK: true,
	}
}

func (sl *stepLedger) currentFinalText(tl *turnLedger) string {
	if tl != nil {
		return tl.FinalText
	}
	return sl.FinalText
}

func (sl *stepLedger) setFinalText(tl *turnLedger, text string) {
	sl.FinalText = text
	if tl != nil {
		tl.FinalText = text
	}
}

// absorbJSBlockResult folds one run_js or uncomment_stage jscanvas.BlockResult
// into the step and turn ledgers.
func (sl *stepLedger) absorbJSBlockResult(
	jsRes jscanvas.BlockResult,
	outMap map[string]any,
	mutated bool,
	gated bool,
	isLiveDirectiveCancel bool,
	tl *turnLedger,
	evalInfeasible func(reason string) (map[string]any, bool),
) (map[string]any, bool, bool) {
	sl.UsedRunJS = true
	sl.JSCalls = summarizeJSCalls(jsRes.ActionTraces, 160)
	if tl != nil {
		tl.UsedRunJS = true
	}
	if jsRes.UnresolvedWaitForChange {
		sl.HadWaitForChange = true
		sl.WaitForChangeSuccess = false
	} else if mutated {
		sl.HadWaitForChange = false
		sl.WaitForChangeSuccess = false
	}
	jsPureNoEffect := jsRes.Status == "no_effect" || (jsRes.HasVisualNoChange && !jsRes.VisualChanged)
	isUserManualEdit := isUserManualEditJSResult(jsRes)
	if isLiveDirectiveCancel {
		outMap["ok"] = true
		outMap["stopped_for_live_directive"] = true
		outMap["status"] = "interrupted_for_directive"
		delete(outMap, "error")
		delete(outMap, "error_kind")
		if jsRes.ActionsExecuted > 0 {
			outMap["hint"] = fmt.Sprintf(
				"executed %d action(s) before pausing for live voice update",
				jsRes.ActionsExecuted,
			)
		}
		gated = false
	} else if isUserManualEdit {
		// User manual edit during soft-yield takeover is normal collaboration,
		// not a model error — keep current model/KV cache warm without escalating.
		sl.HadUserManualEdit = true
		outMap["user_manual_edit"] = true
	} else if !jsRes.OK || jsRes.Status == "screen_changed" || jsPureNoEffect {
		sl.StepFlashLiteEscalate = true
		switch {
		case jsRes.Status == "screen_changed":
			sl.StepFlashLiteEscalateReason = "run_js_screen_changed"
		case jsPureNoEffect:
			sl.StepFlashLiteEscalateReason = "run_js_no_effect"
		default:
			sl.StepFlashLiteEscalateReason = "run_js_error"
		}
	}
	if mutated && sl.FinalText == "" && tl != nil {
		// Drop stale FinalText from an earlier step once a new mutating block executes.
		tl.FinalText = ""
	}
	if !gated && len(jsRes.Spoken) > 0 {
		if lastSay := strings.TrimSpace(jsRes.Spoken[len(jsRes.Spoken)-1]); lastSay != "" {
			sl.setFinalText(tl, lastSay)
			sl.StepSpokeReply = true
			sl.SpokenReplyText = lastSay
		}
	} else if !gated && jsRes.Done && sl.currentFinalText(tl) == "" && strings.TrimSpace(jsRes.Summary) != "" {
		sl.setFinalText(tl, strings.TrimSpace(jsRes.Summary))
	}
	if jsSayImpliesTurnDone(jsRes, gated) {
		sl.StepDeclaredDone = true
	}
	if jsRes.AskUser {
		q := strings.TrimSpace(jsRes.AskQuestion)
		if q == "" {
			q = "Could you please provide the missing information needed to continue?"
		}
		sl.AskedUser = true
		sl.AskQuestion = q
		if tl != nil {
			tl.AskedUser = true
			tl.AskUserQuestion = q
		}
		sl.setFinalText(tl, q)
		gated = false
	}
	if jsRes.Infeasible {
		reason := strings.TrimSpace(jsRes.InfeasibleReason)
		if reason == "" {
			reason = "Task is infeasible."
		}
		var (
			vetoOut map[string]any
			vetoed  bool
		)
		if evalInfeasible != nil {
			vetoOut, vetoed = evalInfeasible(reason)
		}
		if vetoed {
			if isBlankScreenInfeasibleReason(reason) {
				sl.NeedFreshFrame = true
			}
			if outMap == nil {
				outMap = map[string]any{}
			}
			for k, v := range vetoOut {
				outMap[k] = v
			}
			delete(outMap, "infeasible")
			delete(outMap, "reason")
			delete(outMap, "done")
			gated = false
		} else {
			sl.ReportedInfeasible = true
			sl.InfeasibleReason = reason
			if tl != nil {
				tl.ReportedInfeasible = true
				tl.InfeasibleReason = reason
			}
			sl.setFinalText(tl, reason)
			gated = false
		}
	}
	sl.RefShifts = jsRes.RefShifts
	if jsRes.VisualChanged {
		sl.VisualChanged = true
	} else if jsRes.HasVisualNoChange {
		sl.HasVisualNoChange = true
	}
	axChanged := false
	if jsRes.AXChanged {
		sl.AXStateChanged = true
		axChanged = true
	}
	if mutated {
		sl.NeedFreshFrame = true
		sl.HadBatch = true
		if jsRes.ActionsExecuted > sl.BatchMaxSteps {
			sl.BatchMaxSteps = jsRes.ActionsExecuted
		}
		if jsRes.HasPointer {
			sl.HasPointer = true
			sl.LastPointerX = jsRes.LastPointerX
			sl.LastPointerY = jsRes.LastPointerY
		}
		if jsRes.TripleClicks > 0 {
			sl.BatchTripleClicks += jsRes.TripleClicks
			if jsRes.TripleClicks >= 2 && jsRes.ActionsExecuted >= 6 {
				if tl != nil {
					tl.DidSuperBatch = true
				}
				sl.SuperBatchDetected = true
			}
		}
		if jsRes.HadSaveHotkey {
			sl.HadSaveHotkey = true
		}
		if jsRes.HadTypeOrPaste {
			sl.HadTypeOrPaste = true
		}
		if jsRes.HadReturn {
			sl.HadReturnKey = true
		}
		if jsRes.HadOpenApp {
			sl.HadOpenApp = true
		}
		if jsRes.HadOpenURL {
			sl.HadOpenURL = true
		}
		if jsRes.TypedURL {
			sl.TypedURL = true
		}
	}
	return outMap, gated, axChanged
}

type toolOutcomeSignals struct {
	PrimaryAXChanged     bool
	PrimaryUsedAXRef     bool
	PrimaryVisualChanged bool
	PrimaryNoVisualChg   bool
	PrimaryHadType       bool
	ShouldStop           bool
}

type toolOutcomeContext struct {
	Goal          string
	QuestionOnly  bool
	DeepReasoning bool
	TurnCanceled  bool
}

// recordToolOutcome classifies a completed tool call, updates step/turn ledger
// flags, appends the FunctionResponse part, and reports primary signals and
// whether streaming dispatch should stop after this call.
func (sl *stepLedger) recordToolOutcome(
	fc *genai.FunctionCall,
	outMap map[string]any,
	mutated bool,
	gated bool,
	tctx toolOutcomeContext,
	tl *turnLedger,
) toolOutcomeSignals {
	var sig toolOutcomeSignals
	if mutated && !sl.StepSpokeReply && sl.SpokenReplyText == "" && sl.FinalText == "" && tl != nil {
		tl.FinalText = ""
	}
	if axChg, _ := outMap["ax_state_changed"].(bool); axChg {
		sl.AXStateChanged = true
		sig.PrimaryAXChanged = true
	}
	if gated {
		sl.StoppedForGate = true
		if tl != nil {
			tl.StoppedForGate = true
		}
	}
	toolOK := true
	if okVal, hasOK := outMap["ok"].(bool); hasOK {
		if !okVal {
			toolOK = false
			sl.AllOK = false
		}
	} else if foundVal, hasFound := outMap["found"].(bool); hasFound {
		if !foundVal {
			toolOK = false
			sl.AllOK = false
		}
	} else if outMap["error"] != nil {
		toolOK = false
		sl.AllOK = false
	}
	if toolOK {
		if lbl, _ := outMap["ref_label"].(string); lbl != "" {
			sig.PrimaryUsedAXRef = true
		} else if used, _ := outMap["used_ax_ref"].(bool); used {
			sig.PrimaryUsedAXRef = true
		}
	}
	if vc, present := outMap["visual_change"].(bool); present {
		if vc {
			sl.VisualChanged = true
			sig.PrimaryVisualChanged = true
		} else {
			sl.HasVisualNoChange = true
			sig.PrimaryNoVisualChg = true
		}
	}
	stoppedEarly, _ := outMap["stopped_early"].(bool)
	stoppedForLiveDirective, _ := outMap["stopped_for_live_directive"].(bool)
	if stoppedForLiveDirective {
		sl.StoppedForLiveDirective = true
	}
	if stoppedEarly && !stoppedForLiveDirective {
		sl.AllOK = false
	}
	toolCommitted := toolOK && (!stoppedEarly || stoppedForLiveDirective)
	isUserManualEdit, _ := outMap["user_manual_edit"].(bool)
	if errStr, _ := outMap["error"].(string); errStr != "" {
		sl.StepNotes = append(sl.StepNotes, fc.Name+":err="+errStr)
		if isUserManualEditError(errStr) {
			isUserManualEdit = true
			sl.HadUserManualEdit = true
		}
		if !isUserManualEdit {
			lowErr := strings.ToLower(errStr)
			if strings.Contains(lowErr, "screen_changed") || strings.Contains(lowErr, "no_effect") {
				sl.StepFlashLiteEscalate = true
				if sl.StepFlashLiteEscalateReason == "" {
					sl.StepFlashLiteEscalateReason = fc.Name + "_error_signal"
				}
			}
		}
	}
	if !isUserManualEdit {
		if st, _ := outMap["status"].(string); st == "screen_changed" || st == "no_effect" {
			sl.StepFlashLiteEscalate = true
			if sl.StepFlashLiteEscalateReason == "" {
				sl.StepFlashLiteEscalateReason = fc.Name + "_" + st
			}
		}
	}
	if vr, _ := outMap["verify_required"].(bool); vr {
		sl.StepNotes = append(sl.StepNotes, fc.Name+":verify_required=true")
	}
	if hintStr, _ := outMap["hint"].(string); hintStr != "" {
		sl.StepNotes = append(sl.StepNotes, fc.Name+":hint="+hintStr)
	}
	if toolCommitted {
		sl.Drags = append(sl.Drags, dragsInCall(fc)...)
	}
	if e := argString(fc.Args, "expect"); e != "" {
		sl.Expect = strings.TrimSpace(sl.Expect + " " + e)
	}
	truncatedForDropdown, _ := outMap["truncated_for_dropdown"].(bool)
	if truncatedForDropdown {
		sl.TruncatedForDropdown = true
	}
	waitOnlyBatch := fc.Name == "wait_seconds" || argBoolTrue(outMap, "wait_only_block")
	if waitOnlyBatch {
		sl.HadWaitOnlyBatch = true
	}
	if !tctx.QuestionOnly && toolOK && toolCommitted && !stoppedForLiveDirective && !truncatedForDropdown &&
		!waitOnlyBatch &&
		(fc.Name == "run_js" || fc.Name == "uncomment_stage") &&
		(argBoolTrue(fc.Args, "done") || argBoolTrue(outMap, "done")) {
		sl.StepDeclaredDone = true
	}

	switch fc.Name {
	case "run_shell", "view_file":
		sl.ActionSummaries = append(sl.ActionSummaries, summarizeToolForHistory(fc.Name, fc.Args, outMap))
	default:
		sum := summarizeToolForHistory(fc.Name, fc.Args, outMap)
		if sl.JSCalls != "" {
			sum, sl.JSCalls = sum+" calls=["+sl.JSCalls+"]", ""
		}
		sl.ActionSummaries = append(sl.ActionSummaries, sum)
	}

	if tl != nil {
		tl.recordHostToolEvidence(outMap)
	}
	if !stoppedForLiveDirective && isUserYieldOrAbort(outMap) && !tctx.TurnCanceled {
		sl.StoppedForYield = true
	}
	sl.RespParts = append(sl.RespParts, genai.NewPartFromFunctionResponse(fc.Name, outMap))
	stop := sl.StoppedForGate || sl.StoppedForYield || sl.AskedUser || sl.ReportedInfeasible
	// A repeated no-op (such as a second Escape) is harmless.
	failed := (!toolOK || (stoppedEarly && !stoppedForLiveDirective)) && !isRepeatedNoEffect(outMap)
	sig.ShouldStop = stop || failed || sl.TruncatedForDropdown || sl.StoppedForLiveDirective
	return sig
}

// clicksMayRepeat reports whether clicking one of the step's own targets again could be a sensible retry.
func (sl *stepLedger) clicksMayRepeat(stateDelta string) bool {
	pageChanged := stateDelta != "" && stateDelta != browserStateNoChangeText
	return !sl.AllOK || (sl.HasVisualNoChange && !sl.VisualChanged && !sl.AXStateChanged && !pageChanged)
}

func isUserManualEditError(errStr string) bool {
	if errStr == "" {
		return false
	}
	return strings.Contains(strings.ToLower(errStr), strings.ToLower(actions.ErrUserManualEdit.Error()))
}

func isUserManualEditJSResult(jsRes jscanvas.BlockResult) bool {
	if isUserManualEditError(jsRes.Error) {
		return true
	}
	for _, tr := range jsRes.ActionTraces {
		if tr.Status == "screen_changed" && isUserManualEditError(tr.Error) {
			return true
		}
	}
	return false
}
