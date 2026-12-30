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
	"math/bits"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"google.golang.org/genai"

	"github.com/google/adk-recipes/core/go/computer-use/internal/actions"
	"github.com/google/adk-recipes/core/go/computer-use/internal/jscanvas"
	"github.com/google/adk-recipes/core/go/computer-use/internal/recorder"
	"github.com/google/adk-recipes/core/go/computer-use/internal/vision"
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
	WatchedUnresolved   bool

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

	PrevStepMutated              bool
	PrevStepVisualMutated        bool
	PrevStepVerifyMissed         bool
	PrevStepPostJSEvaluated      bool
	PrevStepHubRejectedDone      bool
	PrevStepOnlyNeedsVerbalReply bool
	PrevStepSpokenReply          string
	NeedsVerbalReply             bool

	DidDrag                  bool
	DidType                  bool
	DidLineSelect            bool
	DidSuperBatch            bool
	Step0WasSingleClick      bool
	PostSettleVisualAuditRan bool
	InfeasibleVerifyPrompted bool

	RecentStepHistory    []string
	HostToolEvidence     []string
	PostJSClickedTargets map[string]int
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
	isMultiStep bool,
	viewTag string,
) (localStepDoneState, string) {
	tl.PrevStepMutated = sl.MutateCalls > 0
	tl.PrevStepVisualMutated = sl.MutateCalls > 0 && !sl.HasVisualNoChange
	quickMoves := sl.Expect
	if quickMoves == "" {
		quickMoves = strings.Join(sl.ActionSummaries, "; ")
	}
	tl.PrevStepVerifyMissed = sl.VerifyMissedNote != ""
	tl.PrevStepPostJSEvaluated = sl.PostJSEvaluated
	tl.PrevStepHubRejectedDone = sl.PostJSRejectedPrematureDone ||
		(sl.PostJSEvaluated && !sl.PostJSConfirmedDone && !sl.PostJSOnlyNeedsVerbalReply && !sl.PostJSLastVerdictDone)
	tl.PrevStepOnlyNeedsVerbalReply = sl.PostJSOnlyNeedsVerbalReply
	if sl.StepSpokeReply {
		tl.PrevStepSpokenReply = strings.TrimSpace(firstNonEmpty(sl.SpokenReplyText, sl.currentFinalText(tl)))
	} else {
		tl.PrevStepSpokenReply = ""
		// Clear stale spoken narration from an earlier step once a subsequent
		// mutating step runs without producing a fresh reply.
		if sl.MutateCalls > 0 && strings.TrimSpace(sl.SpokenReplyText) == "" && strings.TrimSpace(sl.FinalText) == "" &&
			len(sl.Texts) == 0 {
			tl.FinalText = ""
		}
	}
	if sl.StepSpokeReply && !sl.PostJSEvaluated {
		tl.NeedsVerbalReply = false
	}
	if step == 0 && sl.SingleClick {
		tl.Step0WasSingleClick = true
	}
	if len(sl.ActionSummaries) > 0 {
		entry := fmt.Sprintf("Step %d%s: %s (ok=%v)", steps, viewTag, strings.Join(sl.ActionSummaries, "; "), sl.AllOK)
		tl.RecentStepHistory = append(tl.RecentStepHistory, entry)
		if len(tl.RecentStepHistory) > plannerMaxRecentStepHistory {
			tl.RecentStepHistory = tl.RecentStepHistory[len(tl.RecentStepHistory)-plannerMaxRecentStepHistory:]
		}
	}
	return localStepDoneState{
		LastStepTool:           sl.LastTool,
		LastStepTargetApp:      sl.TargetApp,
		LastStepAXStateChanged: sl.AllOK && sl.AXStateChanged,
		LastStepSingleClick:    sl.AllOK && sl.SingleClick,
		IsMultiStep:            isMultiStep,
	}, quickMoves
}

// stepLedger owns all per-step mutable state accumulated during stream
// dispatch, post-JS chokepoint absorption, and step-exit evaluation.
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
	HasTerminalAction bool
	SingleClick       bool
	StepDeclaredDone  bool
	StepSpokeReply    bool
	SpokenReplyText   string

	HadBatch             bool
	BatchMaxSteps        int
	HadDrag              bool
	HadWaitOnlyBatch     bool
	HadNonWaitTool       bool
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
	TargetApp          string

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
	VerifyMissedNote            string
	VerifyEscalateComplex       bool
	OpenURLVerifiedAchieved     bool
	PreCapturedVerifyFrame      []byte
	PreCapturedVerifyReactMs    float64

	FinalText string
	ExitPath  string

	PostJSEvaluated             bool
	PostJSConfirmedDone         bool
	PostJSLastVerdictDone       bool
	PostJSWatchedUnresolved     bool
	PostJSRejectedPrematureDone bool
	PostJSOnlyNeedsVerbalReply  bool
	PostJSSummaryNote           string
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

func (sl *stepLedger) setExitPath(tl *turnLedger, path string) {
	sl.ExitPath = path
	if tl != nil {
		tl.ExitPath = path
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
		if jsRes.Drags > 0 {
			sl.HadDrag = true
			if tl != nil {
				tl.DidDrag = true
			}
		}
		if jsRes.TripleClicks > 0 {
			sl.BatchTripleClicks += jsRes.TripleClicks
			if tl != nil {
				tl.DidLineSelect = true
			}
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
			if tl != nil {
				tl.DidType = true
			}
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
	IsMultiStep   bool
	NeedsDrag     bool
	NeedsType     bool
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
	if sl.MutateCalls > 1 {
		sl.SingleClick = false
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
	} else {
		sl.HadNonWaitTool = true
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

// absorbPostJSOutcome folds a 31-field postJSChokepointOutcome into the step
// and turn ledgers. If the chokepoint ended in a hard terminal state
// ("safety_gate", "ask_user", or unvetoed "infeasible"), it marks the ledgers
// completed and returns that terminal exit reason; otherwise it returns "".
func (sl *stepLedger) absorbPostJSOutcome(
	cpOut postJSChokepointOutcome,
	tl *turnLedger,
	stepModel string,
	evalInfeasible func(reason string) (map[string]any, bool),
) string {
	sl.PostJSEvaluated = cpOut.Evaluated
	sl.PostJSConfirmedDone = cpOut.ConfirmedDone
	sl.PostJSLastVerdictDone = cpOut.LastVerdictDone
	sl.PostJSRejectedPrematureDone = cpOut.RejectedPrematureDone
	sl.PostJSOnlyNeedsVerbalReply = cpOut.OnlyNeedsVerbalReply

	if cpOut.LastStageExecuted {
		sl.HadWaitForChange = cpOut.LastStageWatchedUnresolved
		sl.WaitForChangeSuccess = false
	} else if cpOut.HadMutation && !cpOut.WatchedUnresolved {
		sl.HadWaitForChange = false
		sl.WaitForChangeSuccess = false
	}

	if tl != nil {
		tl.TotalLLMMs += cpOut.TotalLLMMs
		tl.TotalExecMs += cpOut.TotalExecMs
	}
	if len(cpOut.LatestFrame) > 0 {
		sl.PreCapturedVerifyFrame = cpOut.LatestFrame
	}
	if cpOut.HadMutation {
		if tl != nil {
			tl.TotalToolCalls += cpOut.ActionsExecuted
			tl.MutatingSteps++
			tl.advanceMutateSeq()
			tl.CalledTools = append(tl.CalledTools, cpOut.ToolsRun...)
		}
		sl.ToolCalls += cpOut.ActionsExecuted
		sl.CalledTools = append(sl.CalledTools, cpOut.ToolsRun...)
		sl.MutateCalls += cpOut.ActionsExecuted
	} else if len(cpOut.ToolsRun) > 0 {
		if tl != nil {
			tl.CalledTools = append(tl.CalledTools, cpOut.ToolsRun...)
		}
		sl.CalledTools = append(sl.CalledTools, cpOut.ToolsRun...)
	}
	if trimmed := strings.TrimSpace(cpOut.FinalText); trimmed != "" {
		sl.setFinalText(tl, trimmed)
	}
	if len(cpOut.HistoryEntries) > 0 {
		sl.ActionSummaries = append(sl.ActionSummaries, cpOut.HistoryEntries...)
	}
	if cpOut.SummaryNote != "" {
		sl.PostJSSummaryNote = cpOut.SummaryNote
		sl.StepNotes = append(sl.StepNotes, sl.PostJSSummaryNote)
	}

	if cpOut.StoppedForGate {
		sl.StoppedForGate = true
		if tl != nil {
			tl.StoppedForGate = true
			tl.CompletedNormally = true
		}
		if sl.currentFinalText(tl) == "" {
			sl.setFinalText(tl, "Confirmation required — please approve on screen.")
		}
		sl.setExitPath(tl, "safety_gate")
		return "safety_gate"
	}
	if cpOut.AskUser {
		sl.AskedUser = true
		sl.AskQuestion = cpOut.AskQuestion
		if tl != nil {
			tl.AskedUser = true
			tl.AskUserQuestion = cpOut.AskQuestion
			tl.CompletedNormally = true
		}
		sl.setFinalText(tl, cpOut.AskQuestion)
		sl.setExitPath(tl, "ask_user")
		return "ask_user"
	}
	if cpOut.Infeasible {
		reason := firstNonEmpty(strings.TrimSpace(cpOut.InfeasibleReason), "Task is infeasible.")
		var (
			vetoOut map[string]any
			vetoed  bool
		)
		if evalInfeasible != nil {
			vetoOut, vetoed = evalInfeasible(reason)
		}
		if !vetoed {
			sl.ReportedInfeasible = true
			sl.InfeasibleReason = reason
			if tl != nil {
				tl.ReportedInfeasible = true
				tl.InfeasibleReason = reason
				tl.CompletedNormally = true
			}
			sl.setFinalText(tl, reason)
			sl.setExitPath(tl, "infeasible")
			return "infeasible"
		}
		if hint := strings.TrimSpace(argString(vetoOut, "hint")); hint != "" {
			vetoNote := "[POST-JS INFEASIBLE VETOED]: " + hint
			if sl.PostJSSummaryNote == "" {
				sl.PostJSSummaryNote = vetoNote
			} else {
				sl.PostJSSummaryNote += "\n" + vetoNote
			}
			sl.StepNotes = append(sl.StepNotes, vetoNote)
		}
	}

	if cpOut.ConfirmedDone {
		sl.OpenURLVerifiedAchieved = true
		sl.PostJSWatchedUnresolved = cpOut.WatchedUnresolved
		sl.setExitPath(tl, "post_js_chokepoint_done")
		return ""
	}
	if tl != nil && (cpOut.OnlyNeedsVerbalReply || cpOut.NeedsReplyProb >= DecisionPostJSReplyMinProb) {
		tl.NeedsVerbalReply = true
	}
	if cpOut.Evaluated || cpOut.RejectedPrematureDone || cpOut.OnlyNeedsVerbalReply {
		sl.setExitPath(tl, "")
		sl.setFinalText(tl, "")
	}
	if cpOut.RejectedPrematureDone && tl != nil {
		tl.TurnHadTrouble = true
	}
	if cpOut.EscalateToComplex {
		sl.VerifyEscalateComplex = true
		if stepModel == FlashLiteMiddleModel && tl != nil {
			tl.FlashLiteMiddleEscalated = true
		}
		if cpOut.EscalateReason != "" && sl.StepFlashLiteEscalateReason == "" {
			sl.StepFlashLiteEscalateReason = cpOut.EscalateReason
		}
	}
	return ""
}

// stepVerifyStatus classifies the optional non-chokepoint step-outcome
// verification probe performed before early-exiting a step.
type stepVerifyStatus int

const (
	stepVerifyNotRun stepVerifyStatus = iota
	stepVerifyNoClient
	stepVerifyEmptyFrame
	stepVerifyError
	stepVerifyEvaluated
)

type stepVerifyOutcome struct {
	Status          stepVerifyStatus
	AchievedProb    float64
	MissedProb      float64
	StrongerProb    float64
	ScreenUnchanged bool
}

// stepExitInput holds all pure inputs to decideStepExit (zero I/O, zero locks).
type stepExitInput struct {
	Step                     int
	StepModel                string
	Goal                     string
	LowGoal                  string
	HasAudio                 bool
	NeedsDrag                bool
	NeedsType                bool
	IsMultiStep              bool
	LineFormatting           bool
	MultiAttrFormatting      bool
	FormOrMultiPhase         bool
	AsyncSubmit              bool
	DeepReasoning            bool
	LongHorizon              bool
	QuestionOnly             bool
	DisableAutoDetect        bool
	VoiceOutput              bool
	SupervisorEnabled        bool
	SkipFastCleanAuditInTest bool

	DidDrag                   bool
	DidType                   bool
	DidLineSelect             bool
	Step0WasSingleClick       bool
	UsedRunJS                 bool
	FlashLiteMiddleActive     bool
	DynamicScreenForFlashLite bool
	ConsecutiveSupervisorVeto int
	UnresolvedMonitorGuidance bool
	PrevWatchedUnresolved     bool
	CurrentExitPath           string

	AllOK                       bool
	HasVisualNoChange           bool
	VisualChanged               bool
	PrimaryAXChanged            bool
	HasTerminalAction           bool
	StepMutateCalls             int
	StepTools                   []string
	StepDeclaredDone            bool
	StepSpokeReply              bool
	StepHadDrag                 bool
	StepHadBatch                bool
	StepBatchMaxSteps           int
	StepBatchTripleClicks       int
	StepSuperBatchDetected      bool
	StepHadTypeOrPaste          bool
	StepHadOpenURL              bool
	StepHadWaitOnlyBatch        bool
	StepHadNonWaitTool          bool
	StepHadWaitForChange        bool
	StepWaitForChangeSuccess    bool
	StepExecutedWait            bool
	StepStoppedForLiveDirective bool
	HasPendingDirectives        bool
	StreamTailCut               bool
	PlanPending                 int
	RepeatWarning               string
	CoordLoopWarning            string

	PostJSEvaluated             bool
	PostJSConfirmedDone         bool
	PostJSLastVerdictDone       bool
	PostJSWatchedUnresolved     bool
	PostJSRejectedPrematureDone bool
	PostJSOnlyNeedsVerbalReply  bool

	Verify                  stepVerifyOutcome
	HasLiveAppendDirectives bool
}

// stepExitDecision is the complete pure verdict of decideStepExit.
type stepExitDecision struct {
	ModelDoneExit               bool
	BaseCanEarlyExit            bool
	AllowDoneFastExit           bool
	AllowWatchHandoff           bool
	VoiceReplyNeeded            bool
	BlockQuestionEarlyExit      bool
	BlockModelDoneOnAsyncSubmit bool
	StepWaitOnly                bool

	CanEarlyExitBeforeVerify bool
	NeedsOutcomeVerify       bool
	ShouldRunStepVerify      bool

	CanEarlyExit            bool
	ExitPath                string
	OpenURLVerifiedAchieved bool
	ClearFinalText          bool
	MarkTurnTrouble         bool
	EscalateComplex         bool
	EscalateFlashLiteMiddle bool
	StepFlashLiteEscalate   bool
	FlashLiteEscalateReason string
	VerifyMissedNote        string
	ExtraStepNotes          []string

	WatchedUnresolved       bool
	PrevStepHubRejectedDone bool
}

// populateExitInput fills all step- and turn-ledger fields into a base
// stepExitInput containing prompt/policy context, keeping ledger-to-policy
// projection local to this module.
func (sl *stepLedger) populateExitInput(
	base stepExitInput,
	tl *turnLedger,
	primaryAXChanged bool,
	verify stepVerifyOutcome,
	hasLiveAppend bool,
) stepExitInput {
	in := base
	if tl != nil {
		in.DidDrag = tl.DidDrag
		in.DidType = tl.DidType
		in.DidLineSelect = tl.DidLineSelect
		in.Step0WasSingleClick = tl.Step0WasSingleClick
		in.UsedRunJS = tl.UsedRunJS
		in.FlashLiteMiddleActive = tl.FlashLiteMiddleActive
		in.PrevWatchedUnresolved = tl.WatchedUnresolved
		in.CurrentExitPath = tl.ExitPath
	} else {
		in.UsedRunJS = sl.UsedRunJS
		in.CurrentExitPath = sl.ExitPath
	}
	in.AllOK = sl.AllOK
	in.HasVisualNoChange = sl.HasVisualNoChange
	in.VisualChanged = sl.VisualChanged
	in.PrimaryAXChanged = primaryAXChanged
	in.HasTerminalAction = sl.HasTerminalAction
	in.StepMutateCalls = sl.MutateCalls
	in.StepTools = sl.CalledTools
	in.StepDeclaredDone = sl.StepDeclaredDone
	in.StepSpokeReply = sl.StepSpokeReply
	in.StepHadDrag = sl.HadDrag
	in.StepHadBatch = sl.HadBatch
	in.StepBatchMaxSteps = sl.BatchMaxSteps
	in.StepBatchTripleClicks = sl.BatchTripleClicks
	in.StepSuperBatchDetected = sl.SuperBatchDetected
	in.StepHadTypeOrPaste = sl.HadTypeOrPaste
	in.StepHadOpenURL = sl.HadOpenURL
	in.StepHadWaitOnlyBatch = sl.HadWaitOnlyBatch
	in.StepHadNonWaitTool = sl.HadNonWaitTool
	in.StepHadWaitForChange = sl.HadWaitForChange
	in.StepWaitForChangeSuccess = sl.WaitForChangeSuccess
	in.StepExecutedWait = sl.ExecutedWait
	in.StepStoppedForLiveDirective = sl.StoppedForLiveDirective
	in.PostJSEvaluated = sl.PostJSEvaluated
	in.PostJSConfirmedDone = sl.PostJSConfirmedDone
	in.PostJSLastVerdictDone = sl.PostJSLastVerdictDone
	in.PostJSWatchedUnresolved = sl.PostJSWatchedUnresolved
	in.PostJSRejectedPrematureDone = sl.PostJSRejectedPrematureDone
	in.PostJSOnlyNeedsVerbalReply = sl.PostJSOnlyNeedsVerbalReply
	in.Verify = verify
	in.HasLiveAppendDirectives = hasLiveAppend
	return in
}

// decideStepExit centralizes all step-exit, early-exit, post-JS chokepoint,
// Flash-Lite honesty/dynamic-screen, watch-handoff, and exitPath-clearing
// invariants in one pure function.
func decideStepExit(in stepExitInput) stepExitDecision {
	lowGoal := in.LowGoal
	if lowGoal == "" && in.Goal != "" {
		lowGoal = strings.ToLower(in.Goal)
	}

	satisfiedAll := (!in.NeedsDrag || in.DidDrag) && (!in.NeedsType || in.DidType)
	deferMultiStepAfterStep1 := in.Step == 0 && in.IsMultiStep
	blockFormattingEarlyExit := !in.DeepReasoning && in.LineFormatting && (in.Step == 0 || !in.DidLineSelect)
	blockTypingEarlyExit := !in.DeepReasoning && isTypingOrTextEditPrompt(lowGoal) && !in.DidType
	blockFormOrMultiPhaseEarlyExit := !in.DeepReasoning && in.FormOrMultiPhase
	blockAudioUncertainEarlyExit := in.HasAudio &&
		(in.StepSuperBatchDetected || (in.Step == 0 && in.StepHadBatch && !in.DidType))
	blockModelDoneOnAsyncSubmit := in.AsyncSubmit
	blockModelDoneMissingDrag := in.NeedsDrag && !in.DidDrag
	blockMultiRowBatchEarlyExit := in.StepBatchTripleClicks >= 2 ||
		(in.MultiAttrFormatting && in.StepBatchTripleClicks >= 1)
	stepWaitOnly := in.StepHadWaitOnlyBatch && !in.StepHadNonWaitTool
	blockQuestionEarlyExit := (in.QuestionOnly || strings.HasSuffix(strings.TrimSpace(in.Goal), "?")) &&
		!in.StepSpokeReply

	modelDoneExit := in.StepDeclaredDone && in.AllOK && !in.HasVisualNoChange && !in.DeepReasoning &&
		!in.DisableAutoDetect &&
		!in.StepHadDrag &&
		!stepWaitOnly &&
		!blockQuestionEarlyExit &&
		!in.StepStoppedForLiveDirective &&
		!in.HasPendingDirectives &&
		in.PlanPending == 0 &&
		in.RepeatWarning == "" &&
		in.CoordLoopWarning == "" &&
		!blockModelDoneOnAsyncSubmit &&
		!blockModelDoneMissingDrag &&
		!blockMultiRowBatchEarlyExit &&
		(!in.VoiceOutput || in.StepSpokeReply)

	baseCanEarlyExit := (modelDoneExit || (in.AllOK && !in.HasVisualNoChange && in.HasTerminalAction && !stepWaitOnly && !blockQuestionEarlyExit &&
		satisfiedAll &&
		in.PlanPending == 0 && !in.DeepReasoning &&
		in.RepeatWarning == "" && in.CoordLoopWarning == "" && !blockFormattingEarlyExit && !blockTypingEarlyExit && !blockFormOrMultiPhaseEarlyExit && !blockAudioUncertainEarlyExit && !blockMultiRowBatchEarlyExit &&
		(!in.SupervisorEnabled || in.Step < 2) && !deferMultiStepAfterStep1 && !in.VoiceOutput)) &&
		!in.StepStoppedForLiveDirective &&
		!in.HasPendingDirectives &&
		!in.StreamTailCut

	voiceReplyNeeded := (in.VoiceOutput && !in.StepSpokeReply) || blockQuestionEarlyExit
	allowDoneFastExit := in.AllOK && !in.HasVisualNoChange && !in.StepHadDrag && !stepWaitOnly &&
		!in.DeepReasoning && !in.LongHorizon && in.ConsecutiveSupervisorVeto == 0 && !in.UnresolvedMonitorGuidance &&
		in.RepeatWarning == "" && in.CoordLoopWarning == "" &&
		!blockModelDoneMissingDrag && !blockMultiRowBatchEarlyExit &&
		!in.StepStoppedForLiveDirective && !in.HasPendingDirectives
	// Watch handoff preserves >=5 s and deep watches whenever no supervisor veto
	// or unresolved monitor guidance is active.
	allowWatchHandoff := in.ConsecutiveSupervisorVeto == 0 && !in.UnresolvedMonitorGuidance

	dec := stepExitDecision{
		ModelDoneExit:               modelDoneExit,
		BaseCanEarlyExit:            baseCanEarlyExit,
		AllowDoneFastExit:           allowDoneFastExit,
		AllowWatchHandoff:           allowWatchHandoff,
		VoiceReplyNeeded:            voiceReplyNeeded,
		BlockQuestionEarlyExit:      blockQuestionEarlyExit,
		BlockModelDoneOnAsyncSubmit: blockModelDoneOnAsyncSubmit,
		StepWaitOnly:                stepWaitOnly,
	}

	canEarlyExit := baseCanEarlyExit
	exitPath := in.CurrentExitPath
	openURLVerified := false

	if in.PostJSConfirmedDone {
		canEarlyExit = true
		openURLVerified = true
		exitPath = "post_js_chokepoint_done"
	} else {
		if in.PostJSEvaluated {
			canEarlyExit = false
			exitPath = ""
			dec.ClearFinalText = true
		}
		if in.PostJSRejectedPrematureDone {
			canEarlyExit = false
			exitPath = ""
			dec.ClearFinalText = true
			dec.MarkTurnTrouble = true
		} else if in.PostJSOnlyNeedsVerbalReply {
			canEarlyExit = false
			exitPath = ""
			dec.ClearFinalText = true
		}
	}

	// Never allow unverified Step-1 Flash-Lite done=true early-exit on dynamic
	// screens; skip this veto when the post-JS chokepoint already confirmed done.
	if in.FlashLiteMiddleActive && in.StepModel == FlashLiteMiddleModel && !in.PostJSConfirmedDone &&
		in.DynamicScreenForFlashLite {
		if canEarlyExit {
			canEarlyExit = false
			exitPath = ""
			dec.ClearFinalText = true
		}
		dec.EscalateFlashLiteMiddle = true
		dec.StepFlashLiteEscalate = true
		dec.FlashLiteEscalateReason = "flash_lite_dynamic_screen"
	}

	needsOutcomeVerify := false
	flashLitePureSayUnverified := in.FlashLiteMiddleActive &&
		in.StepModel == FlashLiteMiddleModel &&
		in.UsedRunJS &&
		in.StepMutateCalls == 0 &&
		in.StepSpokeReply &&
		in.StepDeclaredDone &&
		!in.QuestionOnly
	flashLiteHonestyGate := in.StepModel == FlashLiteMiddleModel &&
		(in.StepMutateCalls > 0 || flashLitePureSayUnverified)
	// Pure-say() exits cleanly when no DecisionsClient is configured
	// (stepVerifyNoClient), whereas mutating Flash-Lite claims fail closed.
	flashLiteHonestyFailClosed := in.FlashLiteMiddleActive && in.StepModel == FlashLiteMiddleModel && in.UsedRunJS &&
		in.StepDeclaredDone &&
		in.StepMutateCalls > 0
	for _, tn := range in.StepTools {
		switch tn {
		case "run_js", "uncomment_stage":
			if in.StepMutateCalls > 0 {
				confirmedRunJS := in.UsedRunJS && in.StepDeclaredDone && in.AllOK && !in.HasVisualNoChange &&
					(in.VisualChanged || in.PrimaryAXChanged || in.StepMutateCalls >= 2 || in.StepBatchMaxSteps >= 2) &&
					(in.StepBatchMaxSteps > 1 || in.VisualChanged || in.PrimaryAXChanged)
				if !confirmedRunJS || flashLiteHonestyGate {
					needsOutcomeVerify = true
				}
			} else if flashLitePureSayUnverified {
				needsOutcomeVerify = true
			}
		}
	}
	dec.CanEarlyExitBeforeVerify = canEarlyExit
	dec.NeedsOutcomeVerify = needsOutcomeVerify
	dec.ShouldRunStepVerify = canEarlyExit && !in.PostJSEvaluated && needsOutcomeVerify

	if canEarlyExit && !in.PostJSEvaluated {
		switch in.Verify.Status {
		case stepVerifyNoClient:
			if flashLiteHonestyFailClosed && !in.SkipFastCleanAuditInTest {
				canEarlyExit = false
				exitPath = ""
				dec.ClearFinalText = true
				dec.MarkTurnTrouble = true
				dec.EscalateComplex = true
				dec.EscalateFlashLiteMiddle = true
				dec.VerifyMissedNote = plannerFlashLiteVerifyIncompleteNote
				dec.ExtraStepNotes = append(dec.ExtraStepNotes, "flash_lite_honesty_no_verifier")
			}
		case stepVerifyEmptyFrame:
			if flashLiteHonestyFailClosed {
				canEarlyExit = false
				exitPath = ""
				dec.ClearFinalText = true
				dec.MarkTurnTrouble = true
				dec.EscalateComplex = true
				dec.EscalateFlashLiteMiddle = true
				dec.VerifyMissedNote = plannerFlashLiteVerifyIncompleteNote
				dec.ExtraStepNotes = append(dec.ExtraStepNotes, "flash_lite_honesty_empty_frame")
			}
		case stepVerifyEvaluated:
			if flashLiteHonestyGate {
				if in.Verify.AchievedProb < plannerFlashLiteVerifyAchievedMinP ||
					in.Verify.MissedProb >= plannerFlashLiteVerifyMissedMinP {
					canEarlyExit = false
					exitPath = ""
					dec.ClearFinalText = true
					dec.MarkTurnTrouble = true
					dec.EscalateComplex = true
					dec.EscalateFlashLiteMiddle = true
					dec.VerifyMissedNote = plannerFlashLiteVerifyIncompleteNote
					dec.ExtraStepNotes = append(dec.ExtraStepNotes, plannerFlashLiteVerifyIncompleteNote)
				} else {
					openURLVerified = true
				}
			} else {
				missed := in.Verify.MissedProb >= plannerStepVerifyMissedMinP
				needsStronger := in.Verify.StrongerProb >= plannerStepVerifyStrongerMinP
				achieved := in.Verify.AchievedProb >= plannerStepVerifyAchievedMinP
				notAchieved := in.Verify.AchievedProb < plannerStepVerifyNotAchievedMaxP
				if missed || (needsStronger && !achieved) || notAchieved {
					canEarlyExit = false
					exitPath = ""
					dec.MarkTurnTrouble = true
					dec.VerifyMissedNote = plannerDecisionsVerifyMissedDirective
					dec.ExtraStepNotes = append(dec.ExtraStepNotes, plannerDecisionsVerifyMissedDirective)
				} else if achieved {
					openURLVerified = true
				}
				if (needsStronger && !achieved) || ((missed || notAchieved) && in.Verify.ScreenUnchanged) {
					dec.EscalateComplex = true
				}
			}
		case stepVerifyError:
			if flashLiteHonestyFailClosed {
				canEarlyExit = false
				exitPath = ""
				dec.ClearFinalText = true
				dec.MarkTurnTrouble = true
				dec.EscalateComplex = true
				dec.EscalateFlashLiteMiddle = true
				dec.VerifyMissedNote = plannerFlashLiteVerifyIncompleteNote
				dec.ExtraStepNotes = append(dec.ExtraStepNotes, "flash_lite_honesty_verify_error")
			}
		}
	}

	if canEarlyExit && in.Step == 0 && in.StepHadOpenURL && in.StepMutateCalls <= 1 && !openURLVerified {
		canEarlyExit = false
		exitPath = ""
	}
	if canEarlyExit && in.HasLiveAppendDirectives {
		canEarlyExit = false
		exitPath = ""
	}
	if !canEarlyExit {
		exitPath = ""
	}

	watchedUnresolved := in.PrevWatchedUnresolved
	if in.PostJSWatchedUnresolved || (in.StepHadWaitForChange && !in.StepWaitForChangeSuccess) ||
		(in.StepExecutedWait && in.StepMutateCalls == 0) ||
		in.StepHadWaitOnlyBatch {
		watchedUnresolved = true
	} else if in.StepMutateCalls > 0 {
		watchedUnresolved = false
	}

	dec.CanEarlyExit = canEarlyExit
	dec.ExitPath = exitPath
	dec.OpenURLVerifiedAchieved = openURLVerified
	dec.WatchedUnresolved = watchedUnresolved
	dec.PrevStepHubRejectedDone = in.PostJSRejectedPrematureDone ||
		(in.PostJSEvaluated && !in.PostJSConfirmedDone && !in.PostJSOnlyNeedsVerbalReply && !in.PostJSLastVerdictDone)
	return dec
}

// applyExitDecision commits the pure decideStepExit verdict to the step and
// turn ledgers.
func (sl *stepLedger) applyExitDecision(dec stepExitDecision, tl *turnLedger) {
	sl.OpenURLVerifiedAchieved = sl.OpenURLVerifiedAchieved || dec.OpenURLVerifiedAchieved
	sl.setExitPath(tl, dec.ExitPath)
	if dec.ClearFinalText {
		sl.setFinalText(tl, "")
	}
	if dec.MarkTurnTrouble && tl != nil {
		tl.TurnHadTrouble = true
	}
	if dec.EscalateComplex {
		sl.VerifyEscalateComplex = true
	}
	if dec.EscalateFlashLiteMiddle && tl != nil {
		tl.FlashLiteMiddleEscalated = true
	}
	if dec.StepFlashLiteEscalate {
		sl.StepFlashLiteEscalate = true
	}
	if dec.FlashLiteEscalateReason != "" && sl.StepFlashLiteEscalateReason == "" {
		sl.StepFlashLiteEscalateReason = dec.FlashLiteEscalateReason
	}
	if dec.VerifyMissedNote != "" {
		sl.VerifyMissedNote = dec.VerifyMissedNote
	}
	if len(dec.ExtraStepNotes) > 0 {
		sl.StepNotes = append(sl.StepNotes, dec.ExtraStepNotes...)
	}
	if tl != nil {
		tl.WatchedUnresolved = dec.WatchedUnresolved
	}
}

// computeStepVerifyDelta compares pre-step workspace/frame state against the
// post-action verify frame for verifyStepOutcomeWithDecisions.
func (r *Planner) computeStepVerifyDelta(
	verifyFrame []byte,
	preStepApp, preStepWindow, preStepURL string,
	preFrameHash uint64,
	preFrameHasHash bool,
) (osDelta string, screenUnchanged bool) {
	r.syncProvidersToSessionContext()
	var (
		deltaParts     []string
		appUnchanged   = true
		winUnchanged   = true
		urlUnchanged   = true
		visualDiffBits = -1
	)
	if r.cfg.SessionContext != nil {
		postSnap := r.cfg.SessionContext.Snapshot()
		postApp := strings.TrimSpace(postSnap.ActiveApp)
		postWin := strings.TrimSpace(postSnap.ActiveWindow)
		postURL := strings.TrimSpace(postSnap.URLHost)
		if preStepApp != "" || postApp != "" {
			appUnchanged = postApp == preStepApp
			if appUnchanged {
				deltaParts = append(deltaParts, fmt.Sprintf("app=%q (unchanged)", postApp))
			} else {
				deltaParts = append(deltaParts, fmt.Sprintf("app=%q -> %q", preStepApp, postApp))
			}
		}
		if preStepWindow != "" || postWin != "" {
			winUnchanged = postWin == preStepWindow
			if winUnchanged {
				deltaParts = append(deltaParts, fmt.Sprintf("window=%q (unchanged)", postWin))
			} else {
				deltaParts = append(deltaParts, fmt.Sprintf("window=%q -> %q", preStepWindow, postWin))
			}
		}
		if preStepURL != "" || postURL != "" {
			urlUnchanged = postURL == preStepURL
			if urlUnchanged {
				deltaParts = append(deltaParts, fmt.Sprintf("url_host=%q (unchanged)", postURL))
			} else {
				deltaParts = append(deltaParts, fmt.Sprintf("url_host=%q -> %q", preStepURL, postURL))
			}
		}
	}
	if preFrameHasHash {
		var (
			postHash uint64
			hasPost  bool
		)
		if r.cfg.Mailbox != nil {
			if lf := r.cfg.Mailbox.Latest(); lf != nil && lf.Decoded != nil {
				if h, herr := lf.Decoded.FrameDiffHash(); herr == nil {
					postHash = h
					hasPost = true
				}
			}
		}
		if !hasPost {
			if h, herr := vision.FrameDiffHash(verifyFrame); herr == nil {
				postHash = h
				hasPost = true
			}
		}
		if hasPost {
			visualDiffBits = bits.OnesCount64(preFrameHash ^ postHash)
			if visualDiffBits <= 2 {
				deltaParts = append(
					deltaParts,
					fmt.Sprintf("screen_diff_bits=%d/64 (virtually unchanged)", visualDiffBits),
				)
			} else {
				deltaParts = append(deltaParts, fmt.Sprintf("screen_diff_bits=%d/64 (changed)", visualDiffBits))
			}
		}
	}
	screenUnchanged = visualDiffBits >= 0 && visualDiffBits <= 2 && appUnchanged && winUnchanged && urlUnchanged
	return strings.Join(deltaParts, ", "), screenUnchanged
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
