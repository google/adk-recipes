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
	"fmt"
	"log"
	"math/bits"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/genai"

	"github.com/google/adk-recipes/core/go/computer-use/internal/actions"
	"github.com/google/adk-recipes/core/go/computer-use/internal/jscanvas"
	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/core/go/computer-use/internal/recorder"
)

type stepAction int

const (
	stepActionContinue stepAction = iota
	stepActionBreak
	stepActionReturn
)

type stepOutcome struct {
	action     stepAction
	rewindStep bool
	res        TurnResult
	err        error
}

type stepRunCtx struct {
	step       int
	stepNum    int
	stepStart  time.Time
	frameAgeMs float64

	sl stepLedger

	gateMu                   sync.Mutex
	dispatchedAny            bool
	textStarted              atomic.Bool
	cancelledByLiveDirective atomic.Bool
	commitGateRejected       bool

	primaryUsedAXRef     bool
	primaryVisualChanged bool
	primaryNoVisualChg   bool
	primaryAXChanged     bool
	primaryHadType       bool

	preFrameCaptured  bool
	preFrameID        int64
	preFrameDisplayMs int64
	preFrameTS        time.Time
	preFrameExact     uint64 // changes with a single pixel

	streamRes              plannerStreamResult
	requestedModel         string
	stepModel              string
	revertedHardEscalation bool
	stepTTFTMs             float64
	stepLLMMs              float64
	stepExecMs             float64
	stepHighRes            bool

	missingVersionedToken bool
	allowRichShellMedium  bool

	roiCropBytes       []byte
	roiCropCaption     string
	startUserEditEpoch uint64
	hasUserEditEpoch   bool

	gate       *TurnCommitGate // holds back the draft until Decision has answered
	gateWait   time.Duration
	judging    atomic.Bool // Decision has not answered yet
	seenScreen *jscanvas.ScreenMark
	stopFor    func(ctx context.Context, done []string) bool // whether new words hold back what a running script still does
	answered   *atomic.Bool                                  // set once the draft's stream has sent something
	draftReady atomic.Int64                                  // when the draft first had something to do or say, in Unix nanoseconds
}

func (e *TurnEngine) stepThinkingLevel(sc *stepRunCtx, m string) genai.ThinkingLevel {
	if e.isDynamicScreen && supportsMinimalThinkingModel(m) {
		return genai.ThinkingLevelMinimal
	}
	return thinkingLevelForShellDeepReasoningStep(
		m, e.opts.EnableRunShell, e.deepReasoning, e.highDeepThinking, e.tl.DidSuperBatch,
		e.tl.TurnHadTrouble, sc.missingVersionedToken, sc.allowRichShellMedium, sc.step,
	)
}

func (e *TurnEngine) buildCancelledResult(model string) TurnResult {
	return TurnResult{
		Model:      model,
		Source:     "planner",
		Steps:      e.steps,
		ToolCalls:  e.tl.TotalToolCalls,
		Tools:      e.tl.CalledTools,
		LatencyMs:  float64(time.Since(e.t0).Microseconds()) / 1000.0,
		TTFTMs:     e.firstTTFTMs,
		LLMMs:      e.tl.TotalLLMMs,
		ExecMs:     e.tl.TotalExecMs,
		ReactMs:    e.tl.TotalReactMs,
		FrameAgeMs: e.latestFrameAgeMs,
	}
}

func (e *TurnEngine) emitTerminalStep(sc *stepRunCtx, exitReason string) {
	if e.r.cfg.OnDebugEvent == nil {
		return
	}
	stepTotalMs := float64(time.Since(sc.stepStart).Microseconds()) / 1000.0
	termDetail := map[string]any{
		"step":           e.steps,
		"model":          sc.stepModel,
		"thinking":       string(e.stepThinkingLevel(sc, sc.stepModel)),
		"ok":             sc.sl.AllOK,
		"exit_reason":    exitReason,
		"tools":          sc.sl.CalledTools,
		"tool_calls":     len(sc.sl.CalledTools),
		"assistant_text": strings.TrimSpace(strings.Join(sc.sl.Texts, "")),
		"notes":          strings.Join(sc.sl.StepNotes, "; "),
		"ttft_ms":        sc.stepTTFTMs,
		"ttft_s":         roundSec(sc.stepTTFTMs),
		"llm_ms":         sc.stepLLMMs,
		"llm_s":          roundSec(sc.stepLLMMs),
		"exec_ms":        sc.stepExecMs,
		"exec_s":         roundSec(sc.stepExecMs),
		"react_ms":       0.0,
		"react_s":        0.0,
		"frame_age_ms":   sc.frameAgeMs,
		"frame_age_s":    roundSec(sc.frameAgeMs),
		"step_total_ms":  stepTotalMs,
		"step_total_s":   roundSec(stepTotalMs),
	}
	if sc.streamRes.RaceLanes > 0 {
		termDetail["race_lanes"] = sc.streamRes.RaceLanes
		termDetail["winner_lane"] = sc.streamRes.WinnerLane
	}
	attachUsageDebugFields(termDetail, sc.streamRes.Usage)
	e.r.emitDebugEvent(
		"planner_step",
		termDetail,
		e.r.capturePostActionFrameBytes(e.deepReasoning),
		e.r.latestFrameID(),
	)
}

// runStep executes one full Planner loop iteration: pre-step checks and
// compaction, parallel verification launch, streaming tool dispatch, error
// recovery, text-only exits, guards, chokepoint/exit evaluation, escalation,
// post-action frame capture, and background supervision.
func (e *TurnEngine) runStep(step int) stepOutcome {
	defer func() { e.stepRespPending = false }()
	if e.isTurnCancelled() {
		return stepOutcome{
			action: stepActionReturn,
			res:    e.buildCancelledResult(firstNonEmpty(e.lastStepModel, e.modelName)),
			err:    e.turnCtx.Err(),
		}
	}
	if e.turnCtx.Err() != nil {
		if errors.Is(e.turnCtx.Err(), context.DeadlineExceeded) ||
			errors.Is(e.parentCtx.Err(), context.DeadlineExceeded) {
			e.turnDeadlineReached = true
		}
		return stepOutcome{action: stepActionBreak}
	}
	if isSessionPrivacyPaused(e.r.cfg.SessionContext) {
		log.Printf("[adk-computer-use] fast_hands privacy_paused at step=%d — halting without model call", step)
		e.tl.StoppedForGate = true
		e.tl.ExitPath = "privacy_paused"
		if e.tl.FinalText == "" {
			e.tl.FinalText = "Paused — private app or secure input is active."
		}
		return stepOutcome{action: stepActionBreak}
	}

	remainingTurn := time.Until(e.turnDeadline)
	if remainingTurn <= 0 {
		log.Printf("[adk-computer-use] fast_hands turn deadline reached at step=%d", step)
		e.turnDeadlineReached = true
		return stepOutcome{action: stepActionBreak}
	}

	e.tl.ExitPath = ""
	e.compactContentsIfNeeded(step)
	e.applyPreStepEscalations(step)

	sc := &stepRunCtx{
		step:                  step,
		stepNum:               step + 1,
		sl:                    newStepLedger(),
		missingVersionedToken: step == 0 && promptHasMissingVersionedToken(e.clean, e.lastAXSummary),
		allowRichShellMedium: (e.prevStepRichShellOutput && (step-e.lastMediumThinkStep >= 3)) ||
			(e.prevStepHadViewFile && (step-e.lastMediumThinkStep >= 2)),
	}
	e.configureStepGenCfg(sc)

	e.curStepAtomic.Store(int32(sc.stepNum))
	e.curPhaseAtomic.Store("")
	skipStepStartProgress := e.recoveredFromErr
	e.recoveredFromErr = false
	if sc.stepNum >= 2 && !skipStepStartProgress {
		e.emitProgress(sc.stepNum, formatProgressPulseStatus(sc.stepNum, "", 0))
	}
	sc.stepStart = time.Now()
	// Capture UserEditEpoch BEFORE draining TurnInbox or requesting a fresh frame
	// so a soft-yield resume landing between inbox drain and epoch capture cannot
	// pair a pre-resume frame with the post-resume epoch.
	if e.r.cfg.Executor != nil {
		sc.startUserEditEpoch = e.r.cfg.Executor.UserEditEpoch()
		sc.hasUserEditEpoch = true
	}
	obs := e.inbox.DrainObservations()
	if len(obs) > 0 {
		e.absorbLiveDirectivesIntoContents(obs)
		e.refreshFrameAfterObservation(sc)
	} else {
		e.refreshIdleFrameIfNeeded(sc)
	}
	e.latestFrameAgeMs = sc.frameAgeMs

	baseTimeout, hardEscalated, stepModel := e.stepTimeout, e.hardEscalated, e.modelName
	timeoutFor := func(model string, cfg *genai.GenerateContentConfig) time.Duration {
		limit := stepTimeoutForTurnStep(model, baseTimeout, cfg)
		if hardEscalated {
			// Reserve time for Helium failover if a Neon actor step stalls.
			limit = min(limit, remainingTurn-plannerHardEscalationFallbackReserve)
		}
		return min(limit, remainingTurn)
	}
	thisStepTimeout := timeoutFor(e.modelName, e.genCfg)
	stepParentCtx, stepCancel := context.WithCancel(e.turnCtx)
	llmCallStart := time.Now()
	if sc.sl.MutateCalls == 0 && e.preTTFTDirectiveRestarts < 3 {
		e.inbox.SetPreTTFTCancel(func(kind DirectiveKind) {
			judging := sc.judging.Load() // nothing of this round counts yet, so new words may always restart it
			if !judging && kind == DirectiveAppend && time.Since(llmCallStart) > 450*time.Millisecond {
				return
			}
			if !judging && kind == DirectiveCorrection && e.tl.MutateSeqAtomic.Load() > 0 &&
				time.Since(llmCallStart) > 1200*time.Millisecond {
				return
			}
			sc.gateMu.Lock()
			if sc.dispatchedAny {
				sc.gateMu.Unlock()
				return
			}
			sc.cancelledByLiveDirective.Store(true)
			sc.gateMu.Unlock()
			stepCancel()
		})
	}

	onStreamPart := func(p *genai.Part) bool {
		return e.dispatchStreamPart(sc, p, stepCancel)
	}
	canFallback := func() bool {
		if e.turnCtx.Err() != nil {
			return false
		}
		sc.gateMu.Lock()
		ok := !sc.dispatchedAny && !sc.cancelledByLiveDirective.Load()
		sc.gateMu.Unlock()
		return ok
	}
	onFailover := func(fromModel, toModel string, cause error) {
		e.handleModelFailoverEvent(sc.stepNum, fromModel, toModel, cause, sc.judging.Load())
	}
	if isSessionPrivacyPaused(e.r.cfg.SessionContext) {
		e.inbox.SetPreTTFTCancel(nil)
		stepCancel()
		log.Printf("[adk-computer-use] fast_hands privacy_paused before step=%d model call — halting", sc.stepNum)
		e.tl.StoppedForGate = true
		e.tl.ExitPath = "privacy_paused"
		if e.tl.FinalText == "" {
			e.tl.FinalText = "Paused — private app or secure input is active."
		}
		return stepOutcome{action: stepActionBreak}
	}

	// Read now: the call runs beside the engine.
	turnDeadline, deepReasoning, highDeepThinking := e.turnDeadline, e.deepReasoning, e.highDeepThinking
	didSuperBatch, hadTrouble := e.tl.DidSuperBatch, e.tl.TurnHadTrouble
	send := func(ctx context.Context, c draftCall) (plannerStreamResult, error) {
		limit := thisStepTimeout
		if c.model != stepModel { // the strong model took over within the round
			limit = timeoutFor(c.model, c.cfg)
		}
		return e.r.streamModelWithFallback(
			ctx, c.model, c.contents, c.cfg, limit, turnDeadline,
			deepReasoning, sc.stepHighRes, highDeepThinking, didSuperBatch, hadTrouble,
			step, c.dual, onStreamPart, canFallback, onFailover,
		)
	}
	e.stepRespPending = true
	streamRes, streamErr, settled := e.race(stepParentCtx, sc, send)
	e.inbox.SetPreTTFTCancel(nil)
	stepCancel()
	if settled != nil {
		return *settled
	}
	sc.streamRes = streamRes

	sc.gateMu.Lock()
	rejectedByCommitGate := sc.commitGateRejected
	sc.gateMu.Unlock()

	if rejectedByCommitGate || (e.opts.CommitGate != nil && e.opts.CommitGate.Rejected()) {
		e.stopPulse()
		return stepOutcome{action: stepActionReturn, res: TurnResult{Cancelled: true}}
	}

	sc.sl.ExecMs = float64(sc.sl.ExecDur.Microseconds()) / 1000.0
	sc.stepExecMs = sc.sl.ExecMs
	llmDur := streamRes.StreamDuration - sc.sl.ExecDur - sc.gateWait
	if llmDur < 0 {
		llmDur = 0
	}
	sc.stepLLMMs = float64(llmDur.Microseconds()) / 1000.0
	sc.stepTTFTMs = streamRes.TTFTMs
	if u := streamRes.Usage; u != nil && u.PromptTokenCount > 0 {
		e.lastPromptTok = u.PromptTokenCount
	}
	if !e.hasFirstTTFT && (sc.stepTTFTMs > 0 || len(streamRes.Parts) > 0) {
		e.firstTTFTMs = sc.stepTTFTMs
		e.hasFirstTTFT = true
	}
	e.tl.TotalLLMMs += sc.stepLLMMs
	e.tl.TotalExecMs += sc.stepExecMs

	if sc.cancelledByLiveDirective.Load() && e.turnCtx.Err() == nil && !sc.dispatchedAny {
		if liveDirs := e.r.drainPendingDirectives(e.myGen); len(liveDirs) > 0 {
			e.takeWords(liveDirs)
		}
		log.Printf("[adk-computer-use] fast_hands step=%d pre_ttft_directive_restart model=%s ttft=%.0fms llm=%.0fms",
			sc.stepNum, e.modelName, sc.stepTTFTMs, sc.stepLLMMs)
		e.preTTFTDirectiveRestarts++
		return stepOutcome{action: stepActionContinue, rewindStep: true}
	}

	e.steps = sc.stepNum
	sc.stepModel = firstNonEmpty(sc.requestedModel, e.modelName)
	if streamErr != nil {
		e.stepRespPending = false
		if sc.requestedModel != "" && sc.requestedModel == ResolveEscalationModel() &&
			e.hardEscalated && !e.isTurnCancelled() {
			e.revertHardEscalation("escalated_model_error")
			sc.revertedHardEscalation = true
		}
		noToolDispatched := !sc.dispatchedAny && len(sc.sl.CalledTools) == 0 && len(sc.sl.RespParts) == 0
		if errors.Is(streamErr, errEmptyModelStream) && noToolDispatched {
			e.escalateToComplexForRetry(sc, "empty_model_stream")
			return e.handleEmptyPartsStep(sc, streamErr)
		}
		commitGateApproved := e.opts.CommitGate == nil || e.opts.CommitGate.Approved()
		if errors.Is(streamErr, context.DeadlineExceeded) &&
			noToolDispatched &&
			commitGateApproved &&
			e.turnCtx.Err() == nil &&
			time.Until(e.turnDeadline) > time.Second &&
			!e.tl.StoppedForGate &&
			!sc.sl.StoppedForYield &&
			e.preDispatchTimeoutNudges < maxPreDispatchTimeoutNudges &&
			e.totalStepRecoveries < plannerMaxStepRecoveries &&
			e.emptyPartsRetries < maxEmptyPartsRetries &&
			(sc.step == 0 || sc.step+1 < e.maxSteps) {
			return e.handlePreDispatchTimeoutNudge(sc, streamErr)
		}
		return e.handleStepError(sc, streamErr)
	}

	e.reconcileStepModelAfterStream(sc)

	var cleanModelParts []*genai.Part
	if len(sc.streamRes.Parts) > 0 {
		cleanModelParts = sanitizeContentParts(sc.streamRes.Parts, false)
	}
	visibleText := strings.TrimSpace(strings.Join(sc.sl.Texts, ""))
	emptyOrThoughtOnly := len(sc.streamRes.Parts) == 0 || len(cleanModelParts) == 0 ||
		(len(sc.sl.CalledTools) == 0 && visibleText == "")
	if emptyOrThoughtOnly {
		e.stepRespPending = false
		if sc.requestedModel != "" && sc.requestedModel == ResolveEscalationModel() &&
			e.hardEscalated && !e.isTurnCancelled() {
			e.revertHardEscalation("escalated_model_empty")
		}
		return e.handleEmptyPartsStep(sc, nil)
	}
	e.emptyPartsRetries = 0
	e.preDispatchTimeoutNudges = 0
	e.contents = append(e.contents, &genai.Content{
		Role:  genai.RoleModel,
		Parts: cleanModelParts,
	})
	if len(sc.sl.Texts) > 0 {
		e.tl.FinalText = strings.TrimSpace(strings.Join(sc.sl.Texts, ""))
	}

	if len(sc.sl.CalledTools) == 0 {
		e.stepRespPending = false
		return e.handleTextOnlyStep(sc)
	}

	return e.finishToolExecutingStep(sc)
}

func (e *TurnEngine) compactContentsIfNeeded(step int) {
	keepPairs := plannerKeepRecentStepPairs
	compactTarget := plannerCompactTargetPairs
	maxRetainedFrames := plannerMaxRetainedFrames
	if e.longHorizon || !e.isDynamicScreen {
		keepPairs = plannerLongKeepRecentStepPairs
		compactTarget = plannerLongCompactTargetPairs
		maxRetainedFrames = plannerLongMaxRetainedFrames
	}
	if e.isDynamicScreen {
		maxRetainedFrames = 1
	}
	pruneTarget := framePruneTarget(maxRetainedFrames)
	if pairs := (len(e.contents) - 1) / 2; e.lastPromptTok >= plannerCompactPromptTokens &&
		pairs >= plannerTokenCompactMinPairs {
		keepPairs = min(keepPairs, pairs-1)
		compactTarget = min(compactTarget, pairs/2)
	}
	if step >= 2 && len(e.contents) > 1+keepPairs*2 {
		e.lastPromptTok = 0
		var refreshedCtx string
		if e.r.cfg.SessionContext != nil {
			refreshedCtx = e.r.cfg.SessionContext.RenderPromptContext(ContextRenderOptions{
				IncludeTurns:    true,
				IncludeAX:       !hasControlsBlock(e.contents[len(e.contents)-1]),
				IncludeCursor:   e.deictic,
				IncludeInsights: true,
			})
		}
		if ledger := droppedStepLedger(e.tl.RecentStepHistory, compactTarget); ledger != "" {
			refreshedCtx = strings.TrimSpace(refreshedCtx + "\n" + ledger)
		}
		if canvasBlock := e.r.livingCanvasBlock(1200); canvasBlock != "" {
			if refreshedCtx != "" {
				refreshedCtx += "\n" + canvasBlock
			} else {
				refreshedCtx = canvasBlock
			}
		}
		e.contents = compactLongHorizonContentsWithMemory(
			e.contents,
			keepPairs,
			compactTarget,
			pruneTarget,
			e.clean,
			e.pointOnly,
			refreshedCtx,
			"",
			e.workingMem,
		)
		if e.sentTurns >= len(e.contents) {
			e.sentTurns = max(0, len(e.contents)-1)
		}
	} else if step >= 2 {
		if countIntermediateImages(e.contents) > maxRetainedFrames {
			pruneOlderFrames(e.contents, pruneTarget)
		}
	}
}

func (e *TurnEngine) applyPreStepEscalations(step int) {
	if e.hardEscalated {
		if e.hardEscalationStepsLeft <= 0 {
			e.revertHardEscalation("budget_expired")
		} else if !e.canRunHardEscalated() {
			e.revertHardEscalation("ineligible_for_rescue")
		}
	}
	if e.pendingModelSwitchFlatten {
		e.pendingModelSwitchFlatten = false
		if e.r != nil && len(e.contents) > 0 {
			e.contents = e.r.flattenForModelSwitch(e.contents)
		}
		e.sentTurns = 0
	}
	if step > 0 && !e.explicitOverride && e.totalComplexFails < 2 && e.modelName != e.complexModel {
		e.shadow.mu.Lock()
		curShadowStreak := e.shadow.mismatchStreak
		if curShadowStreak >= 2 {
			e.shadow.mismatchStreak = 0
		}
		e.shadow.mu.Unlock()
		if curShadowStreak >= 2 {
			log.Printf(
				"[adk-computer-use] fast_hands escalating mid-turn model=%s -> %s (step=%d shadow_mismatch_streak=%d)",
				e.modelName,
				e.complexModel,
				step+1,
				curShadowStreak,
			)
			e.r.emitDebugEvent("model_failover", map[string]any{
				"event":      "escalate_mid_turn",
				"step":       step + 1,
				"from_model": e.modelName,
				"to_model":   e.complexModel,
				"reason":     fmt.Sprintf("shadow_mismatch_streak=%d", curShadowStreak),
			}, nil, e.r.latestFrameID())
			e.modelName = e.complexModel
			e.tl.TurnHadTrouble = true
			e.contents = e.r.flattenForModelSwitch(e.contents)
			e.sentTurns = 0
		}
	}

	if e.fastModelRuns() {
		preEscReason := ""
		switch {
		case e.deepReasoning:
			preEscReason = "deep_reasoning_promoted"
		case e.loop.leftFacts:
			// The planner never saw the screen with the facts, and the fast model makes up what it did not see.
			preEscReason = "decision_left_facts"
		case e.loop.risky:
			preEscReason = "decision_risky"
		case step >= 4:
			preEscReason = "flash_lite_middle_step_cap"
		}
		if preEscReason != "" {
			log.Printf("[adk-computer-use] fast_hands escalating mid-turn model=%s -> %s (step=%d reason=%s)",
				e.modelName, e.complexModel, step+1, preEscReason)
			e.r.emitDebugEvent("model_failover", map[string]any{
				"event":      "escalate_mid_turn",
				"step":       step + 1,
				"from_model": e.modelName,
				"to_model":   e.complexModel,
				"reason":     preEscReason,
			}, nil, e.r.latestFrameID())
			e.modelName = e.complexModel
			e.tl.FlashLiteMiddleEscalated = true
			e.contents = e.r.flattenForModelSwitch(e.contents)
			e.sentTurns = 0
		}
	}
}

// fastModelRuns reports whether the planner is on the fast model and may move to the strong one.
func (e *TurnEngine) fastModelRuns() bool {
	return e.tl.FlashLiteMiddleActive && !e.explicitOverride && e.modelName != e.complexModel
}

func (e *TurnEngine) configureStepGenCfg(sc *stepRunCtx) {
	chosenThinking := e.stepThinkingLevel(sc, e.modelName)
	e.genCfg.ThinkingConfig = &genai.ThinkingConfig{ThinkingLevel: chosenThinking}
	if e.opts.EnableRunShell && e.deepReasoning && isComplexTierModel(e.modelName) &&
		chosenThinking == genai.ThinkingLevelMedium {
		e.lastMediumThinkStep = sc.step
	}
	if e.prevStepHadViewFile {
		e.stickyHighRes = true
	}
	sc.stepHighRes = (e.highResVision && !e.isDynamicScreen) || e.stickyHighRes
	if e.prevStepHadViewFile {
		e.genCfg.MediaResolution = genai.MediaResolutionHigh
	} else if e.step1SentModel != "" && e.modelName == e.step1SentModel && e.step1MediaRes != "" && !e.stickyHighRes {
		e.genCfg.MediaResolution = e.step1MediaRes
	} else if e.stickyHighRes && (supportsMinimalThinkingModel(e.modelName) || isComplexTierModel(e.modelName)) {
		e.genCfg.MediaResolution = genai.MediaResolutionHigh
	} else {
		e.genCfg.MediaResolution = mediaResolutionForPlannerTurn(e.modelName, sc.stepHighRes)
	}
	if e.genCfg.MediaResolution == genai.MediaResolutionHigh {
		e.stickyHighRes = true
	}
	if e.step1SentModel == "" || e.modelName != e.step1SentModel {
		e.step1SentModel = e.modelName
		e.step1MediaRes = e.genCfg.MediaResolution
	}
	e.genCfg.ServiceTier = e.r.serviceTierForModel(e.modelName)
}

func (e *TurnEngine) refreshIdleFrameIfNeeded(sc *stepRunCtx) {
	sc.frameAgeMs = e.r.currentFrameAgeMs()
	if sc.frameAgeMs >= staleFrameMs && e.loop.round > 0 &&
		!isSessionPrivacyPaused(e.r.cfg.SessionContext) &&
		e.r.cfg.HostBridge != nil && e.r.cfg.HostBridge.IsConnected() && e.r.cfg.Mailbox != nil && e.turnCtx.Err() == nil {
		staleID := e.r.latestFrameID()
		reqCtx, reqCancel := context.WithTimeout(e.turnCtx, 300*time.Millisecond)
		_ = e.r.cfg.HostBridge.RequestFrame(reqCtx)
		nf := e.r.cfg.Mailbox.WaitForFrameAfter(reqCtx, staleID, 300*time.Millisecond)
		reqCancel()
		sc.frameAgeMs = e.r.currentFrameAgeMs()
		if nf != nil && nf.FrameID > staleID && len(nf.JPEG) > 0 {
			if freshImg := e.r.capturePostActionFrameBytes(sc.stepHighRes); len(freshImg) > 0 {
				e.lastPostActionFrame = freshImg
				e.contents = refreshTrailingFrame(
					e.contents,
					e.sentTurns,
					freshImg,
					"[LIVE FRAME REFRESH]: Fresh screenshot captured after idle screen — verify current state before acting.",
				)
			}
		}
	}
}

func (e *TurnEngine) refreshFrameAfterObservation(sc *stepRunCtx) {
	sc.frameAgeMs = e.r.currentFrameAgeMs()
	if e.opts.QuestionOnly || isSessionPrivacyPaused(e.r.cfg.SessionContext) ||
		e.r.cfg.Mailbox == nil || e.turnCtx.Err() != nil {
		return
	}
	if e.r.cfg.HostBridge != nil && e.r.cfg.HostBridge.IsConnected() {
		staleID := e.r.latestFrameID()
		reqCtx, reqCancel := context.WithTimeout(e.turnCtx, 300*time.Millisecond)
		_ = e.r.cfg.HostBridge.RequestFrame(reqCtx)
		_ = e.r.cfg.Mailbox.WaitForFrameAfter(reqCtx, staleID, 300*time.Millisecond)
		reqCancel()
	}
	sc.frameAgeMs = e.r.currentFrameAgeMs()
	if freshImg := e.r.capturePostActionFrameBytes(sc.stepHighRes); len(freshImg) > 0 {
		if !bytes.Equal(freshImg, e.lastPostActionFrame) {
			e.lastPostActionFrame = freshImg
			e.contents = refreshTrailingFrame(
				e.contents,
				e.sentTurns,
				freshImg,
				"[POST-EDIT FRAME]: Fresh screenshot captured after user manual edit — inspect the updated screen before acting.",
			)
		}
	}
}

// handleModelFailoverEvent records a failover and tells the user about the first one, unless the call may still be dropped.
func (e *TurnEngine) handleModelFailoverEvent(stepNum int, fromModel, toModel string, cause error, mayBeDropped bool) {
	isSpeculativeHedge := errors.Is(cause, errSpeculativeTTFTHedge)
	eventKind := "failover"
	if isSpeculativeHedge {
		eventKind = "speculative_hedge"
	}
	if e.opts.CommitGate == nil || e.opts.CommitGate.Approved() {
		e.r.emitDebugEvent("model_failover", map[string]any{
			"event":      eventKind,
			"step":       stepNum,
			"from_model": fromModel,
			"to_model":   toModel,
			"reason":     fmt.Sprint(cause),
		}, nil, e.r.latestFrameID())
	}
	if isSpeculativeHedge || mayBeDropped || e.emittedFailoverNotice || (e.opts.CommitGate != nil && !e.opts.CommitGate.Approved()) {
		return
	}
	e.emittedFailoverNotice = true
	e.r.emitHiccupNotice(e.turnCtx, e.opts.CommitGate, friendlyFailoverMessage(cause))
}

func (e *TurnEngine) buildDualFireOpts(sc *stepRunCtx) plannerDualFireOpts {
	isDeepThinkingStep := isDeepThinkingConfig(e.genCfg)
	return plannerDualFireOpts{
		Enabled: sc.step == 0 &&
			e.r.dualFireEnabled(e.deepReasoning, e.modelName, e.complexModel, e.explicitOverride, e.totalComplexFails),
		VetoEscalated:              e.modelName == e.complexModel && (e.tl.TurnHadTrouble || (e.deepReasoning && e.pureBitmapView) || isDeepThinkingStep),
		ThinkingLevel:              thinkingLevelFromConfig(e.genCfg),
		BaseStepTimeout:            e.stepTimeout,
		PreferSameTierHedge:        true,
		DisableFlashLiteHedge:      isHighThinkingConfig(e.genCfg) && isComplexTierModel(e.modelName),
		DisableBufferedFlashBackup: isComplexTierModel(e.modelName),
		SingleLaneNo429:            isNeonModel(e.modelName),
		SkipCrossModelWave:         true,
		ShadowModel:                e.complexModel,
		ShadowTurnCtx:              e.turnCtx,
		SupWg:                      &e.supWg,
		OnShadowAgree: func() {
			e.shadow.mu.Lock()
			e.shadow.mismatchStreak = 0
			e.shadow.mu.Unlock()
		},
		OnShadowClick: func(primaryX, primaryY, shadowX, shadowY int) {
			dx := absInt(shadowX - primaryX)
			dy := absInt(shadowY - primaryY)
			severe := dx > plannerShadowSevereMismatchRadius || dy > plannerShadowSevereMismatchRadius
			msg := fmt.Sprintf(
				"[SHADOW 3.8-FLASH CORRECTION: On the previous step flash-lite clicked (%d, %d) while 3.8-flash targeted (%d, %d) — if the wrong adjacent control or non-interactive text was hit, aim at (%d, %d) next!]",
				primaryX,
				primaryY,
				shadowX,
				shadowY,
				shadowX,
				shadowY,
			)
			sc.gateMu.Lock()
			primUsedAXRef := sc.primaryUsedAXRef
			primVisualChg := (sc.primaryVisualChanged || sc.primaryAXChanged) && !sc.primaryNoVisualChg
			primHadType := sc.primaryHadType
			sc.gateMu.Unlock()
			if primHadType && primVisualChg {
				return
			}
			e.shadow.mu.Lock()
			e.shadow.guidance = msg
			if severe {
				if (primUsedAXRef || primaryY < 110) && primVisualChg {
					e.shadow.mismatchStreak++
				} else if e.shadow.mismatchStreak < 2 {
					e.shadow.mismatchStreak = 2
				}
			} else if dx > plannerShadowMajorMismatchRadius || dy > plannerShadowMajorMismatchRadius {
				e.shadow.mismatchStreak++
			} else {
				e.shadow.mismatchStreak = 0
			}
			e.shadow.mu.Unlock()
			log.Printf(
				"[adk-computer-use] fast_hands shadow_verifier mismatch: flash-lite=(%d,%d) vs %s=(%d,%d) (step=%d severe=%v)",
				primaryX,
				primaryY,
				e.complexModel,
				shadowX,
				shadowY,
				sc.stepNum,
				severe,
			)
			e.r.emitDebugEvent("shadow_verifier", map[string]any{
				"step":         sc.stepNum,
				"primary_x":    primaryX,
				"primary_y":    primaryY,
				"shadow_model": e.complexModel,
				"shadow_x":     shadowX,
				"shadow_y":     shadowY,
				"dx":           dx,
				"dy":           dy,
				"severe":       severe,
			}, nil, e.r.latestFrameID())
			if e.r.cfg.SessionContext != nil {
				e.r.cfg.SessionContext.RecordInsight(ContextInsight{
					Source: "shadow_verifier",
					Summary: fmt.Sprintf(
						"Shadow %s targeted (%d,%d) vs flash-lite (%d,%d)",
						e.complexModel,
						shadowX,
						shadowY,
						primaryX,
						primaryY,
					),
					TargetX:   shadowX,
					TargetY:   shadowY,
					HasTarget: true,
				})
			}
		},
	}
}

func (e *TurnEngine) dispatchStreamPart(
	sc *stepRunCtx,
	p *genai.Part,
	stepCancel context.CancelFunc,
) bool {
	if sc.answered != nil {
		sc.answered.Store(true)
	}
	if p == nil || p.Thought {
		return true
	}
	sc.draftReady.CompareAndSwap(0, time.Now().UnixNano())
	if strings.TrimSpace(p.Text) != "" && !strings.EqualFold(strings.TrimSpace(p.Text), "thought") {
		sc.textStarted.Store(true)
		sc.sl.Texts = append(sc.sl.Texts, p.Text)
	}
	if p.FunctionCall == nil {
		return true
	}
	if sc.gate != nil {
		waitStart := time.Now()
		err := sc.gate.Wait(e.turnCtx)
		sc.gateWait += time.Since(waitStart)
		if err != nil {
			return false
		}
	}

	e.inbox.SetPreTTFTCancel(nil)

	if e.opts.CommitGate != nil {
		if gErr := e.awaitCommit(e.turnCtx); gErr != nil {
			sc.gateMu.Lock()
			if errors.Is(gErr, ErrTurnCommitRejected) || e.opts.CommitGate.Rejected() {
				sc.commitGateRejected = true
			}
			sc.gateMu.Unlock()
			stepCancel()
			return false
		}
		if !e.hasAudio {
			e.emitTurnStart()
		}
	}

	sc.gateMu.Lock()
	if sc.cancelledByLiveDirective.Load() {
		sc.gateMu.Unlock()
		return false
	}
	sc.dispatchedAny = true
	sc.gateMu.Unlock()

	sc.capturePreFrame(e.r)

	fc := p.FunctionCall
	if sc.sl.MutateCalls > 0 {
		skipped := map[string]any{"status": "not_executed", "executed": 0}
		if e.r.hasPendingDirectives(e.myGen) {
			sc.sl.StoppedForLiveDirective = true
			skipped["ok"], skipped["stopped_for_live_directive"] = true, true
			sc.sl.RespParts = append(sc.sl.RespParts, genai.NewPartFromFunctionResponse(fc.Name, skipped))
			return false
		}
		if callUsesRef(fc) && e.r.numberedControls() != sc.sl.Controls {
			sc.sl.AllOK = false
			skipped["ok"], skipped["error"] = false, "the numbered controls changed after the previous batch; read the new list and use the new #N"
			sc.sl.RespParts = append(sc.sl.RespParts, genai.NewPartFromFunctionResponse(fc.Name, skipped))
			return false
		}
	} else {
		sc.sl.Controls = e.r.numberedControls()
	}
	if phaseLabel, immediate := formatToolProgressPhase(fc.Name, fc.Args); phaseLabel != "" {
		e.curPhaseAtomic.Store(phaseLabel)
		defer e.curPhaseAtomic.Store("")
		if immediate {
			e.emitProgress(sc.stepNum, phaseLabel)
		}
	}
	e.tl.TotalToolCalls++
	sc.sl.ToolCalls++
	e.tl.CalledTools = append(e.tl.CalledTools, fc.Name)
	sc.sl.CalledTools = append(sc.sl.CalledTools, fc.Name)

	e.emitTurnStart()
	if sig, ok := e.r.extractRepeatActionSig(fc.Name, fc.Args); ok {
		sc.sl.SigCount++
		sc.sl.RepeatSig = sig
	} else {
		sc.sl.HasUntrackedAction = true
	}
	sc.sl.LastTool = fc.Name

	if e.browserDiff != nil && isBrowserDiffMutatingTool(fc.Name, fc.Args) {
		e.browserDiff.EnsureBaseline(e.turnCtx)
	}
	execStart := time.Now()
	outMap, mutated, gated := e.executeToolCall(sc, fc)
	toolDur := time.Since(execStart)
	sc.sl.ExecDur += toolDur
	if e.browserDiff != nil && mutated && !gated && isBrowserDiffMutatingTool(fc.Name, fc.Args) && outMap != nil {
		if deltaText, ok := e.browserDiff.SnapshotAndDiff(e.turnCtx); ok && deltaText != "" {
			outMap["state_delta"] = deltaText
			e.loop.last.screenChange = deltaText
		}
	}
	if e.r.cfg.OnDebugEvent != nil {
		toolDurMs := float64(toolDur.Microseconds()) / 1000.0
		toolDetail := map[string]any{
			"step":        sc.stepNum,
			"tool":        fc.Name,
			"args":        fc.Args,
			"mutated":     mutated,
			"gated":       gated,
			"duration_ms": toolDurMs,
			"duration_s":  roundSec(toolDurMs),
			"frame_id":    sc.preFrameID,
		}
		if okVal, hasOK := outMap["ok"]; hasOK {
			toolDetail["ok"] = okVal
		}
		if st, _ := outMap["status"].(string); st != "" {
			toolDetail["status"] = st
		}
		if errStr, _ := outMap["error"].(string); errStr != "" {
			toolDetail["error"] = errStr
		}
		if hintStr, _ := outMap["hint"].(string); hintStr != "" {
			toolDetail["hint"] = hintStr
		}
		if vc, hasVC := outMap["visual_change"]; hasVC {
			toolDetail["visual_change"] = vc
		}
		if sd, _ := outMap["state_delta"].(string); sd != "" {
			toolDetail["state_delta"] = sd
		}
		if n := len(sc.sl.RefShifts); n > 0 {
			shifts := make([]string, n)
			for i, s := range sc.sl.RefShifts {
				shifts[i] = fmt.Sprintf("#%d %q -> #%d", s.Ref, recorder.ScrubSecrets(s.Label), s.Now) // #0: refused
			}
			toolDetail["ref_shifts"] = shifts
		}
		if m, _ := outMap["menu_open"].(*jscanvas.MenuOpen); m != nil {
			toolDetail["menu_stop"] = m.Kind + ": " + m.Stopped
		}
		e.r.emitDebugEvent("planner_tool", toolDetail, nil, sc.preFrameID)
	}

	executedWait, _ := outMap["executed_wait"].(bool)
	if executedWait {
		sc.sl.ExecutedWait = true
	}
	if mutated {
		e.noteMutation(sc)
	} else if executedWait || fc.Name == "wait_seconds" {
		sc.sl.NeedFreshFrame = true
		if fc.Name == "wait_seconds" {
			sc.sl.ExecutedWait = true
		}
		sc.sl.ActionPostedTime = time.Now()
		sc.sl.PostMutateFrameID = e.r.latestFrameID()
	}

	sig := sc.sl.recordToolOutcome(fc, outMap, mutated, gated, toolOutcomeContext{
		Goal:          e.clean,
		QuestionOnly:  e.opts.QuestionOnly,
		DeepReasoning: e.deepReasoning,
		TurnCanceled:  e.turnCtx.Err() != nil,
	}, &e.tl)
	if sig.PrimaryAXChanged || sig.PrimaryUsedAXRef || sig.PrimaryVisualChanged || sig.PrimaryNoVisualChg ||
		sig.PrimaryHadType {
		sc.gateMu.Lock()
		if sig.PrimaryAXChanged {
			sc.primaryAXChanged = true
		}
		if sig.PrimaryUsedAXRef {
			sc.primaryUsedAXRef = true
		}
		if sig.PrimaryVisualChanged {
			sc.primaryVisualChanged = true
		}
		if sig.PrimaryNoVisualChg {
			sc.primaryNoVisualChg = true
		}
		if sig.PrimaryHadType {
			sc.primaryHadType = true
		}
		sc.gateMu.Unlock()
	}
	stop := sig.ShouldStop || e.r.hasPendingUserDirectives(e.myGen)
	return !stop
}

func (e *TurnEngine) noteMutation(sc *stepRunCtx) {
	sc.sl.NeedFreshFrame = true
	if !sc.sl.MutateSeqAdvanced {
		sc.sl.MutateSeqAdvanced = true
		e.tl.advanceMutateSeq()
	}
	sc.sl.MutateCalls++
	e.r.recordActiveMutation(e.myGen)
	sc.sl.ActionPostedTime = time.Now()
	sc.sl.PostMutateFrameID = e.r.latestFrameID()
}

// capturePreFrame remembers the screen before the step's first action.
func (sc *stepRunCtx) capturePreFrame(r *Planner) {
	if sc.preFrameCaptured {
		return
	}
	sc.preFrameCaptured = true
	if r.cfg.Mailbox != nil {
		if f := r.cfg.Mailbox.Latest(); f != nil {
			sc.preFrameID = f.FrameID
			sc.preFrameDisplayMs = f.DisplayTimeMs
			sc.preFrameTS = f.TS
			sc.preFrameExact = exactFrameHash(f.JPEG)
		}
	}
}

func (e *TurnEngine) executeToolCall(
	sc *stepRunCtx,
	fc *genai.FunctionCall,
) (outMap map[string]any, mutated bool, gated bool) {
	switch fc.Name {
	case "report_infeasible":
		reason := strings.TrimSpace(argString(fc.Args, "reason"))
		if reason == "" {
			reason = "Task is infeasible."
		}
		if vetoOut, vetoed := e.evaluateInfeasibleRefusal(reason); vetoed {
			if isBlankScreenInfeasibleReason(reason) {
				sc.sl.NeedFreshFrame = true
			}
			return vetoOut, false, false
		}
		outMap, mutated, gated = e.r.dispatchToolCall(e.turnCtx, fc.Name, fc.Args, e.clean, e.pointOnly, e.turnSeq)
		sc.sl.ReportedInfeasible = true
		sc.sl.InfeasibleReason = reason
		e.tl.ReportedInfeasible = true
		e.tl.InfeasibleReason = reason
		sc.sl.setFinalText(&e.tl, reason)
		return outMap, mutated, gated

	case "run_js", "uncomment_stage":
		if refusal := e.refuseScript(sc, fc); refusal != nil {
			return refusal, false, false
		}
		if isSessionPrivacyPaused(e.r.cfg.SessionContext) { // it happened while Decision was asked
			return map[string]any{"ok": true, "status": "not_executed", "executed": 0, "stopped_for_live_directive": true}, false, false
		}
		jsTimeout := 30 * time.Second
		if e.opts.EnableRunShell || e.longHorizon {
			jsTimeout = 60 * time.Second
		}
		jsOpts := jsToolExecOpts{
			Producer:       jscanvas.ProducerPlanner,
			CommitGate:     e.opts.CommitGate,
			DefaultTimeout: jsTimeout,
			PointOnly:      e.pointOnly,
			Goal:           e.clean,
			EpisodeID:      e.opts.EpisodeID,
			Seen:           e.seenControls,
			SeenScreen:     sc.seenScreen,
			StopFor:        sc.stopFor,
		}
		if sc.hasUserEditEpoch {
			ep := sc.startUserEditEpoch
			jsOpts.ExpectedUserEditEpoch = &ep
		}
		hostTools, releaseHostTools := e.buildJSHostTools(sc)
		jsOpts.HostTools = hostTools
		// Host RPCs pause the JS timer, so bound the whole block by the turn
		// deadline. A turn that is not long-horizon yet gets the long-horizon
		// deadline here, because a healthy block extends the budget after it returns.
		blockDeadline := e.turnDeadline
		if !e.longHorizon && !blockDeadline.IsZero() {
			budget := plannerLongTurnTimeout
			if e.opts.EnableRunShell {
				budget = plannerShellLongTurnTimeout
			}
			blockDeadline = clampTurnDeadline(e.parentCtx, e.t0.Add(budget))
		}
		jsCtx, jsCancel := e.turnCtx, context.CancelFunc(func() {})
		if !blockDeadline.IsZero() {
			jsCtx, jsCancel = context.WithDeadline(e.turnCtx, blockDeadline)
		}
		var jsRes jscanvas.BlockResult
		if fc.Name == "run_js" {
			outMap, jsRes, mutated, gated = e.r.handleRunJSToolWithOptions(jsCtx, fc.Args, jsOpts)
		} else {
			outMap, jsRes, mutated, gated = e.r.handleUncommentStageToolWithOptions(jsCtx, fc.Args, jsOpts)
		}
		e.notePlannerScript(sc.stepNum, jsRes)
		hitTurnDeadline := errors.Is(jsCtx.Err(), context.DeadlineExceeded) && e.turnCtx.Err() == nil
		jsCancel()
		// A cancelled block may still be inside a host callback; stop late writes.
		releaseHostTools()
		if hitTurnDeadline {
			e.turnDeadlineReached = true
			outMap["status"] = "timeout"
			outMap["error"] = "turn time budget reached while the run_js block was still running"
		}
		if jsRes.UsedRunShell {
			e.enableLongHorizon("run_shell")
		}
		if jsRes.UsedViewFile {
			e.enableLongHorizon("view_file")
		}
		if jsRes.HadRichOutput {
			sc.sl.HadRichShellOutput = true
		}
		if jsRes.WaitOnlyBlock {
			sc.sl.HadWaitOnlyBatch = true
		}
		isUserManualEdit := isUserManualEditJSResult(jsRes) ||
			(e.r.cfg.Executor != nil && sc.hasUserEditEpoch && e.r.cfg.Executor.UserEditEpoch() != sc.startUserEditEpoch)
		if mutated || isUserManualEdit || jsRes.Status == "screen_changed" {
			sc.sl.NeedFreshFrame = true
		}
		if jsRes.HadSensing && jsRes.ElapsedMs >= 5000 {
			e.enableLongHorizon("js_wait_polling")
		}
		isLiveDirectiveCancel := jsRes.Status == jscanvas.StatusCancelled && jsRes.InterruptedByDirective &&
			e.turnCtx.Err() == nil
		var jsAXChanged bool
		outMap, gated, jsAXChanged = sc.sl.absorbJSBlockResult(
			jsRes,
			outMap,
			mutated,
			gated,
			isLiveDirectiveCancel,
			&e.tl,
			e.evaluateInfeasibleRefusal,
		)
		if jsAXChanged {
			sc.gateMu.Lock()
			sc.primaryAXChanged = true
			sc.gateMu.Unlock()
		}
		return outMap, mutated, gated

	case "ask_user":
		if !e.opts.EnableRunShell {
			return map[string]any{
				"ok":    false,
				"error": "ask_user is not a top-level tool; call await ask(\"...\") inside run_js",
			}, false, false
		}
		question := strings.TrimSpace(argString(fc.Args, "question"))
		if question == "" {
			question = "Could you please provide the missing information needed to continue?"
		}
		sc.sl.AskedUser = true
		sc.sl.AskQuestion = question
		e.tl.AskedUser = true
		e.tl.AskUserQuestion = question
		sc.sl.setFinalText(&e.tl, question)
		return map[string]any{"ok": true, "ask_user": true, "question": question}, false, false

	case "save_note":
		key := strings.TrimSpace(argString(fc.Args, "key"))
		val := strings.TrimSpace(argString(fc.Args, "value"))
		totalNotes, saveErr := e.workingMem.SaveNote(key, val)
		if saveErr != nil {
			return map[string]any{"ok": false, "error": saveErr.Error()}, false, false
		}
		if e.r.cfg.SessionContext != nil {
			e.r.cfg.SessionContext.SetScratchpad(key, val)
		}
		return map[string]any{"ok": true, "key": key, "total_notes": totalNotes}, false, false

	default:
		return map[string]any{
			"ok": false,
			"error": fmt.Sprintf(
				"unknown tool %q — all desktop, shell, file, and browser actions execute inside run_js(...) on the JS Canvas",
				fc.Name,
			),
		}, false, false
	}
}

// buildJSHostTools wires per-step host callbacks. The returned release func must
// run after the block returns: it makes any callback still in flight a no-op so
// a cancelled block cannot write step or turn state after the engine moved on.
func (e *TurnEngine) buildJSHostTools(sc *stepRunCtx) (*jscanvas.HostTools, func()) {
	if !e.opts.EnableRunShell && !e.allowBrowserInspect && e.r.waitSecondsSleepFn == nil {
		return nil, func() {}
	}
	var (
		mu       sync.Mutex
		released bool
	)
	// live runs fn under the guard and reports whether it ran.
	live := func(fn func()) bool {
		mu.Lock()
		defer mu.Unlock()
		if released {
			return false
		}
		fn()
		return true
	}
	release := func() {
		mu.Lock()
		released = true
		mu.Unlock()
	}
	ht := &jscanvas.HostTools{
		AllowShell:   e.opts.EnableRunShell,
		AllowBrowser: e.allowBrowserInspect,
		WaitSeconds:  e.r.waitSecondsSleepFn,
	}
	if e.opts.EnableRunShell {
		ht.HasViewedPage = func(path string, page int) (seen bool) {
			live(func() { seen = e.workingMem != nil && e.workingMem.HasViewedFilePage(path, page) })
			return seen
		}
		ht.MarkViewedPage = func(path string, page int) {
			live(func() {
				if e.workingMem != nil {
					e.workingMem.MarkViewedFilePage(path, page)
				}
			})
		}
		ht.OnInlineImage = func(img jscanvas.InlineImage) {
			live(func() {
				if e.workingMem != nil {
					e.workingMem.AddPendingInlineImage(inlineImageAttachment{
						Path:     img.Path,
						Page:     img.Page,
						MIMEType: img.MIMEType,
						Data:     img.Data,
					})
				}
				sc.sl.HadViewFile = true
				sc.sl.HadRichShellOutput = true
			})
		}
		ht.OnArchiveDoc = func(command, stdout string) (docID string) {
			live(func() {
				if e.workingMem != nil {
					docID = e.workingMem.ArchiveDoc(command, stdout)
				}
			})
			return docID
		}
		ht.RecallDoc = func(docID string) map[string]any {
			mu.Lock()
			defer mu.Unlock()
			if released {
				return map[string]any{"ok": false, "error": "turn step already finished"}
			}
			if e.workingMem != nil {
				if doc, found := e.workingMem.RecallDoc(docID); found {
					return map[string]any{
						"ok":      true,
						"id":      doc.ID,
						"command": doc.CmdPreview,
						"bytes":   doc.Bytes,
						"content": truncateShellOutput(doc.Content, turnWorkingMemoryRecallMaxChars),
					}
				}
			}
			var avail []string
			if e.workingMem != nil {
				avail = e.workingMem.DocIDs()
			}
			return map[string]any{
				"ok":             false,
				"error":          fmt.Sprintf("unknown doc id %q", docID),
				"available_docs": avail,
			}
		}
		ht.OnShellResult = func(command string, out map[string]any, ok bool, exitCode int, latMs float64) {
			live(func() {
				if !isLikelyReadOnlyShellForCache(command) {
					st := argString(out, "status")
					dryRun := st == "previewed" || st == "dry_run"
					blockedOrGated := st == "blocked" || st == "denied" || st == "awaiting_user" || st == "cancelled"
					timedOut, _ := out["timed_out"].(bool)
					ran := ok || exitCode != 0 || timedOut || st == "error"
					if !dryRun && !blockedOrGated && ran {
						if e.workingMem != nil {
							e.workingMem.ClearViewedFilePages()
						}
						if !sc.sl.MutateSeqAdvanced {
							sc.sl.MutateSeqAdvanced = true
							e.tl.advanceMutateSeq()
						}
					}
				}
				if !ok || exitCode != 0 {
					e.consecutiveShellErrors++
				} else {
					e.consecutiveShellErrors = 0
				}
				if len(argString(out, "stdout")) > turnWorkingMemoryRichShellMinChars {
					sc.sl.HadRichShellOutput = true
				}
			})
			if e.r.cfg.SessionContext != nil {
				e.r.cfg.SessionContext.RecordAction(ContextAction{
					Kind:      string(protocol.ActionRunShell),
					Summary:   summarizePlannerAction(protocol.ActionRunShell, map[string]any{"command": command}, ""),
					OK:        ok,
					Status:    argString(out, "status"),
					Error:     argString(out, "error"),
					Source:    "fast_hands",
					LatencyMs: latMs,
				})
			}
		}
		ht.OnViewFileDone = func(path string, page int, res actions.Result, latMs float64) {
			if e.r.cfg.SessionContext != nil {
				e.r.cfg.SessionContext.RecordAction(ContextAction{
					Kind: string(protocol.ActionViewFile),
					Summary: summarizePlannerAction(
						protocol.ActionViewFile,
						map[string]any{"path": path, "page": page},
						"",
					),
					OK:        res.OK,
					Status:    res.Status,
					Error:     res.Error,
					Source:    "fast_hands",
					LatencyMs: latMs,
				})
			}
		}
	}
	if e.allowBrowserInspect && e.opts.BrowserInspector != nil {
		bi := e.opts.BrowserInspector
		ht.BrowserInspect = func(ctx context.Context, args map[string]any) map[string]any {
			return e.r.handleBrowserInspectTool(ctx, bi, args)
		}
		ht.BrowserAct = func(ctx context.Context, args map[string]any) (map[string]any, bool) {
			return e.r.handleBrowserActTool(ctx, bi, args)
		}
	}
	return ht, release
}

// handleStepError classifies step streaming errors, handles turn deadlines,
// and executes never-die transient step recovery (preserving KV-cache prefixes
// and tool responses when tools executed before the error, or rebuilding a
// clean handoff otherwise).
func (e *TurnEngine) handleStepError(sc *stepRunCtx, err error) stepOutcome {
	stepTotalMs := float64(time.Since(sc.stepStart).Microseconds()) / 1000.0
	failedModel := firstNonEmpty(sc.stepModel, e.modelName)
	log.Printf(
		"[adk-computer-use] fast_hands step=%d model=%s tools=%v ok=false ttft=%.0fms llm=%.0fms exec=%.0fms react=0ms frame_age=%.0fms err=%v",
		e.steps,
		failedModel,
		sc.sl.CalledTools,
		sc.stepTTFTMs,
		sc.stepLLMMs,
		sc.stepExecMs,
		sc.frameAgeMs,
		err,
	)
	isDeadlineErr := errors.Is(e.turnCtx.Err(), context.DeadlineExceeded) ||
		errors.Is(e.parentCtx.Err(), context.DeadlineExceeded) ||
		(errors.Is(err, context.DeadlineExceeded) && time.Until(e.turnDeadline) <= time.Second)
	if isDeadlineErr && e.steps >= 1 && !e.tl.StoppedForGate && !sc.sl.StoppedForYield {
		log.Printf("[adk-computer-use] fast_hands turn deadline reached (step=%d)", e.steps)
		e.turnDeadlineReached = true
		e.emitTerminalStep(sc, "deadline")
		return stepOutcome{action: stepActionBreak}
	}
	if e.opts.CommitGate == nil || e.opts.CommitGate.Approved() {
		e.r.emitDebugEvent("planner_step", map[string]any{
			"step":          e.steps,
			"model":         failedModel,
			"thinking":      string(e.stepThinkingLevel(sc, failedModel)),
			"ok":            false,
			"tools":         sc.sl.CalledTools,
			"tool_calls":    len(sc.sl.CalledTools),
			"ttft_ms":       sc.stepTTFTMs,
			"ttft_s":        roundSec(sc.stepTTFTMs),
			"llm_ms":        sc.stepLLMMs,
			"llm_s":         roundSec(sc.stepLLMMs),
			"exec_ms":       sc.stepExecMs,
			"exec_s":        roundSec(sc.stepExecMs),
			"frame_age_ms":  sc.frameAgeMs,
			"frame_age_s":   roundSec(sc.frameAgeMs),
			"step_total_ms": stepTotalMs,
			"step_total_s":  roundSec(stepTotalMs),
			"error":         err.Error(),
		}, e.lastPostActionFrame, e.r.latestFrameID())
	}

	dispatchedBeforeErr := len(sc.sl.CalledTools) > 0 || len(sc.sl.RespParts) > 0
	commitGateApproved := e.opts.CommitGate == nil || e.opts.CommitGate.Approved()
	canPreDispatchRecovery := !dispatchedBeforeErr && !sc.commitGateRejected &&
		!e.tl.StoppedForGate &&
		!sc.sl.StoppedForYield
	allowPostDispatchRecovery := dispatchedBeforeErr && !e.tl.StoppedForGate && !sc.sl.StoppedForYield &&
		!sc.commitGateRejected
	isCredErr := IsCredentialOrAuthError(err)
	// Allow a single recovery onto gemini-helium when an escalated model (e.g.
	// gemini-4-neon) fails with a model-access 403/PERMISSION_DENIED.
	allowEscalationRevertRecovery := sc.revertedHardEscalation && !IsMissingCredentialError(err)
	if (!isCredErr || allowEscalationRevertRecovery) && e.turnCtx.Err() == nil && !errors.Is(err, context.Canceled) && commitGateApproved &&
		(canPreDispatchRecovery || allowPostDispatchRecovery) &&
		(e.totalStepRecoveries < plannerMaxStepRecoveries || sc.revertedHardEscalation) && time.Until(e.turnDeadline) > time.Second {
		return e.recoverFromStepError(sc, err, dispatchedBeforeErr)
	}

	if !isCredErr && e.turnCtx.Err() == nil && !errors.Is(err, context.Canceled) {
		e.r.emitHiccupNotice(
			e.turnCtx,
			e.opts.CommitGate,
			"Paused after a temporary hiccup — say 'continue' to pick up where I left off.",
		)
	}
	res := e.buildCancelledResult(failedModel)
	res.PendingPlanSteps = e.r.canvasOpenItemCount(e.clean, e.opts.QuestionOnly)
	return stepOutcome{action: stepActionReturn, res: res, err: err}
}

func (e *TurnEngine) recoverFromStepError(sc *stepRunCtx, err error, dispatchedBeforeErr bool) stepOutcome {
	e.stepRespPending = false
	e.totalStepRecoveries++
	e.tl.TurnHadTrouble = true
	errClass := classifyRecoveryErrorClass(err)
	lowRecErr := strings.ToLower(err.Error())
	isBadReq400 := strings.Contains(lowRecErr, "error 400") ||
		(strings.Contains(lowRecErr, "400") && strings.Contains(lowRecErr, "bad request")) ||
		strings.Contains(lowRecErr, "invalid_argument") ||
		strings.Contains(lowRecErr, "too long") ||
		strings.Contains(lowRecErr, "token limit") ||
		strings.Contains(lowRecErr, "exceeds the maximum number of tokens")

	var dispatchedModelParts []*genai.Part
	if dispatchedBeforeErr && !isBadReq400 && len(e.contents) > 0 {
		dispatchedModelParts = filterDispatchedModelParts(sc.streamRes.Parts, sc.sl.RespParts)
	}
	preserveContents := len(dispatchedModelParts) > 0

	var recoveryActionSummary string
	if !dispatchedBeforeErr {
		if e.modelName == e.complexModel || isNeonModel(e.modelName) {
			e.totalComplexFails++
		}
		if !isNeonModel(e.modelName) || e.totalComplexFails >= 4 {
			if e.tl.FlashLiteMiddleActive && e.modelName != e.complexModel {
				e.tl.FlashLiteMiddleEscalated = true
			}
			e.modelName = e.complexModel
		}
		notice := FriendlyHiccupMessage(err)
		if sc.revertedHardEscalation || strings.HasPrefix(notice, "Paused ") {
			notice = "Hit a brief hiccup — retrying…"
		}
		e.r.emitHiccupNotice(e.turnCtx, e.opts.CommitGate, notice)
	} else {
		if e.tl.FlashLiteMiddleActive && e.modelName != e.complexModel {
			e.modelName = e.complexModel
			e.tl.FlashLiteMiddleEscalated = true
		}
		summaryList := sc.sl.ActionSummaries
		if len(summaryList) == 0 && len(sc.sl.CalledTools) > 0 {
			summaryList = sc.sl.CalledTools
		}
		if len(summaryList) > 0 {
			viewTag := e.activeWorkspaceViewTag()
			recoveryActionSummary = strings.Join(summaryList, "; ")
			if len(sc.sl.StepNotes) > 0 {
				recoveryActionSummary += " [" + strings.Join(sc.sl.StepNotes, "; ") + "]"
			}
			entry := fmt.Sprintf(
				"Step %d%s: %s (ok=%v; interrupted by %s — inspect the fresh screenshot and continue only what remains)",
				e.steps,
				viewTag,
				recoveryActionSummary,
				sc.sl.AllOK,
				errClass,
			)
			e.tl.RecentStepHistory = append(e.tl.RecentStepHistory, entry)
			if len(e.tl.RecentStepHistory) > plannerMaxRecentStepHistory {
				e.tl.RecentStepHistory = e.tl.RecentStepHistory[len(e.tl.RecentStepHistory)-plannerMaxRecentStepHistory:]
			}
		}
		e.curPhaseAtomic.Store("")
		e.emitProgress(e.steps, "Continuing…")
		e.recoveredFromErr = true
	}

	log.Printf(
		"[adk-computer-use] fast_hands step=%d recovering on %s (attempt %d/%d, dispatched=%v, err_class=%s, preserve_contents=%v)",
		e.steps,
		e.modelName,
		e.totalStepRecoveries,
		plannerMaxStepRecoveries,
		dispatchedBeforeErr,
		errClass,
		preserveContents,
	)
	e.r.emitDebugEvent("model_failover", map[string]any{
		"event":             "recovery_handoff",
		"step":              e.steps,
		"to_model":          e.modelName,
		"attempt":           e.totalStepRecoveries,
		"dispatched":        dispatchedBeforeErr,
		"err_class":         errClass,
		"preserve_contents": preserveContents,
		"reason":            err.Error(),
	}, nil, e.r.latestFrameID())

	if e.totalStepRecoveries >= 2 {
		backoff := e.r.recoveryBackoff
		if backoff <= 0 {
			backoff = plannerRecoveryBackoff
		}
		backoffTimer := time.NewTimer(backoff)
		select {
		case <-backoffTimer.C:
		case <-e.turnCtx.Done():
			backoffTimer.Stop()
			if (errors.Is(e.turnCtx.Err(), context.DeadlineExceeded) || errors.Is(e.parentCtx.Err(), context.DeadlineExceeded)) &&
				e.steps >= 1 &&
				!e.tl.StoppedForGate &&
				!sc.sl.StoppedForYield {
				log.Printf(
					"[adk-computer-use] fast_hands turn deadline reached during recovery backoff (step=%d)",
					e.steps,
				)
				e.turnDeadlineReached = true
				e.emitTerminalStep(sc, "deadline")
				return stepOutcome{action: stepActionBreak}
			}
			res := e.buildCancelledResult(e.modelName)
			res.PendingPlanSteps = e.r.canvasOpenItemCount(e.clean, e.opts.QuestionOnly)
			return stepOutcome{action: stepActionReturn, res: res, err: e.turnCtx.Err()}
		}
	}
	if isSessionPrivacyPaused(e.r.cfg.SessionContext) {
		e.tl.StoppedForGate = true
		e.tl.ExitPath = "privacy_paused"
		if e.tl.FinalText == "" {
			e.tl.FinalText = "Paused — private app or secure input is active."
		}
		return stepOutcome{action: stepActionBreak}
	}

	var handoffFrame []byte
	if dispatchedBeforeErr {
		handoffFrame = e.r.captureFreshFrameBytes()
		if len(handoffFrame) == 0 {
			handoffFrame = e.r.capturePostActionFrameBytes(e.deepReasoning)
		}
		if len(handoffFrame) == 0 {
			handoffFrame = e.lastPostActionFrame
		}
		if len(handoffFrame) > 0 {
			e.lastPostActionFrame = handoffFrame
		}
		if sc.sl.MutateCalls > 0 {
			e.tl.MutatingSteps++
			e.workingMem.ClearViewedFilePages()
		}
	} else {
		handoffFrame = e.lastPostActionFrame
		if len(handoffFrame) == 0 {
			handoffFrame = e.r.capturePostActionFrameBytes(e.deepReasoning)
		}
		if len(handoffFrame) == 0 {
			handoffFrame = e.r.captureFreshFrameBytes()
		}
	}

	if len(dispatchedModelParts) > 0 && len(sc.sl.RespParts) > 0 {
		if sc.streamRes.FailedOver && len(sc.streamRes.BaseContents) > 0 {
			e.contents = sc.streamRes.BaseContents
			e.sentTurns = len(e.contents)
		}
		e.contents = append(e.contents, &genai.Content{
			Role:  genai.RoleModel,
			Parts: dispatchedModelParts,
		})
		recoveryInlineImages := e.workingMem.DrainPendingInlineImages()
		if len(recoveryInlineImages) > plannerMaxRetainedViewFileImages {
			recoveryInlineImages = recoveryInlineImages[len(recoveryInlineImages)-plannerMaxRetainedViewFileImages:]
		}
		recoveryParts := make([]*genai.Part, 0, len(sc.sl.RespParts)+len(recoveryInlineImages)*2+2)
		recoveryParts = append(recoveryParts, sc.sl.RespParts...)
		for _, img := range recoveryInlineImages {
			recoveryParts = append(recoveryParts, genai.NewPartFromBytes(img.Data, img.MIMEType))
			recoveryParts = append(
				recoveryParts,
				genai.NewPartFromText(fmt.Sprintf("[view_file inline image: %s (page %d)]", img.Path, img.Page)),
			)
		}
		if len(handoffFrame) > 0 {
			recoveryParts = append(recoveryParts, genai.NewPartFromBytes(handoffFrame, "image/jpeg"))
		}
		recoveryNote := fmt.Sprintf(
			"[AUTO-CONTINUE RECOVERY: Step %d was interrupted by %s after the tool responses above (ok=%v). Inspect the fresh screenshot and continue only what remains.]",
			e.steps,
			errClass,
			sc.sl.AllOK,
		)
		if recoveryActionSummary != "" {
			recoveryNote = fmt.Sprintf(
				"[AUTO-CONTINUE RECOVERY: Step %d was interrupted by %s after the tool responses above (%s, ok=%v). Inspect the fresh screenshot and continue only what remains.]",
				e.steps,
				errClass,
				recoveryActionSummary,
				sc.sl.AllOK,
			)
		}
		recoveryParts = append(recoveryParts, genai.NewPartFromText(recoveryNote))
		e.contents = append(e.contents, &genai.Content{
			Role:  genai.RoleUser,
			Parts: recoveryParts,
		})
		if sc.streamRes.Model != "" && sc.streamRes.Model != e.modelName {
			e.contents = e.r.flattenForModelSwitch(e.contents)
			e.sentTurns = 0
		}
		return stepOutcome{action: stepActionContinue}
	}

	var handoffCtx string
	if e.r.cfg.SessionContext != nil {
		handoffCtx = e.r.cfg.SessionContext.RenderPromptContext(ContextRenderOptions{
			IncludeTurns:    true,
			IncludeActions:  true,
			IncludeAX:       true,
			IncludeCursor:   e.deictic,
			IncludeInsights: true,
		})
	}
	handoffContent := buildModelHandoffContent(
		e.initialFrameBytes,
		handoffFrame,
		firstNonEmpty(e.formatStructuredGoal(), e.goalLabel),
		e.pointOnly,
		handoffCtx,
		"",
		sc.step,
		e.tl.RecentStepHistory,
		nil,
		"",
		e.r.livingCanvasBlock(1200),
	)
	if mem := e.r.renderStandingUserMemory(); mem != "" {
		handoffContent.Parts = append(handoffContent.Parts, genai.NewPartFromText(mem))
	}
	if e.hasAudio {
		handoffContent.Parts = append(handoffContent.Parts, genai.NewPartFromBytes(e.opts.AudioWAV, "audio/wav"))
	}
	for _, obs := range e.recentObservations {
		handoffContent.Parts = append(handoffContent.Parts, genai.NewPartFromText(obs))
	}
	e.recentObservations = nil
	e.contents = []*genai.Content{handoffContent}
	e.sentTurns = 0
	return stepOutcome{action: stepActionContinue, rewindStep: !dispatchedBeforeErr}
}

func (e *TurnEngine) reconcileStepModelAfterStream(sc *stepRunCtx) {
	prevStepModel := firstNonEmpty(sc.requestedModel, e.modelName)
	midStreamEscalated := sc.requestedModel != "" && e.modelName != sc.requestedModel
	sc.stepModel = prevStepModel
	prevIsNeon := isNeonModel(prevStepModel)
	if sc.streamRes.FailedOver && e.hardEscalated && !midStreamEscalated {
		if sc.streamRes.Model != "" {
			sc.stepModel = sc.streamRes.Model
		}
		e.lastStepModel = sc.stepModel
		if len(sc.streamRes.BaseContents) > 0 && !sc.streamRes.KeepPrimaryModel {
			e.contents = sc.streamRes.BaseContents
			e.sentTurns = len(e.contents)
		}
		e.revertHardEscalation("escalated_model_failover")
		if sc.stepModel == e.modelName {
			e.pendingModelSwitchFlatten = false
		}
		return
	}
	if sc.streamRes.FailedOver && (prevStepModel == e.complexModel || prevIsNeon) && !sc.streamRes.KeepPrimaryModel {
		e.totalComplexFails++
	}
	if sc.streamRes.Model != "" {
		sc.stepModel = sc.streamRes.Model
		if !midStreamEscalated {
			keepPrimary := sc.streamRes.KeepPrimaryModel && (prevStepModel != e.complexModel || e.totalComplexFails < 2)
			if prevIsNeon && e.totalComplexFails < 4 {
				keepPrimary = true
			}
			if e.tl.FlashLiteMiddleActive && prevStepModel != e.complexModel && sc.streamRes.Model == e.complexModel {
				keepPrimary = false
				e.tl.FlashLiteMiddleEscalated = true
			}
			if !keepPrimary {
				e.modelName = sc.streamRes.Model
			}
		}
	}
	e.lastStepModel = sc.stepModel
	if sc.streamRes.FailedOver && !sc.streamRes.KeepPrimaryModel {
		if len(sc.streamRes.BaseContents) > 0 {
			e.contents = sc.streamRes.BaseContents
			e.sentTurns = len(e.contents)
		}
	} else if !sc.streamRes.FailedOver && ((sc.stepModel == e.complexModel && sc.sl.AllOK) || isNeonModel(sc.stepModel)) {
		e.totalComplexFails = 0
	}
	if e.hardEscalated && !midStreamEscalated && e.hardEscalationStepsLeft > 0 {
		e.hardEscalationStepsLeft--
	}
}

const (
	maxEmptyPartsRetries        = 2
	maxPreDispatchTimeoutNudges = 1
)

func emptyPartsRetryNudge(finishReason genai.FinishReason, attempt int) string {
	switch finishReason {
	case genai.FinishReasonMaxTokens:
		return "[RETRY: Your previous response hit the output token limit before emitting an action. Emit a much shorter run_js block and split large scripts or multi-part edits across smaller steps.]"
	case genai.FinishReasonMalformedFunctionCall:
		return "[RETRY: Your previous tool call was malformed and dropped. Emit a shorter, cleanly escaped run_js block and split large scripts across smaller steps.]"
	case genai.FinishReasonSafety,
		genai.FinishReasonRecitation,
		genai.FinishReasonProhibitedContent,
		genai.FinishReasonBlocklist,
		genai.FinishReasonSPII:
		return fmt.Sprintf(
			"[RETRY: Your previous response produced no output (finish_reason=%s). Take a minimal next step or reply briefly if the task cannot proceed.]",
			finishReason,
		)
	default:
		if attempt >= 2 {
			return "[RETRY: Your previous responses emitted no action. Emit a single short, minimal run_js step now (split large scripts into smaller steps) or reply briefly if the task is already finished.]"
		}
		return "[RETRY: Your previous response produced no action or visible reply. Emit a shorter, focused run_js block (split large scripts across smaller steps) or reply briefly if done.]"
	}
}

func (e *TurnEngine) emitFailedStepDebugEvent(sc *stepRunCtx, err error, finishReason genai.FinishReason) {
	if e.opts.CommitGate != nil && !e.opts.CommitGate.Approved() {
		return
	}
	var stepTotalMs float64
	if !sc.stepStart.IsZero() {
		stepTotalMs = float64(time.Since(sc.stepStart).Microseconds()) / 1000.0
	}
	model := firstNonEmpty(sc.stepModel, e.modelName)
	detail := map[string]any{
		"step":          e.steps,
		"model":         model,
		"thinking":      string(e.stepThinkingLevel(sc, model)),
		"ok":            false,
		"tools":         sc.sl.CalledTools,
		"tool_calls":    len(sc.sl.CalledTools),
		"ttft_ms":       sc.stepTTFTMs,
		"ttft_s":        roundSec(sc.stepTTFTMs),
		"llm_ms":        sc.stepLLMMs,
		"llm_s":         roundSec(sc.stepLLMMs),
		"exec_ms":       sc.stepExecMs,
		"exec_s":        roundSec(sc.stepExecMs),
		"frame_age_ms":  sc.frameAgeMs,
		"frame_age_s":   roundSec(sc.frameAgeMs),
		"step_total_ms": stepTotalMs,
		"step_total_s":  roundSec(stepTotalMs),
	}
	if err != nil {
		detail["error"] = err.Error()
	}
	if finishReason != "" {
		detail["finish_reason"] = string(finishReason)
	}
	if sc.streamRes.RaceLanes > 0 {
		detail["race_lanes"] = sc.streamRes.RaceLanes
		detail["winner_lane"] = sc.streamRes.WinnerLane
	}
	attachUsageDebugFields(detail, sc.streamRes.Usage)
	e.r.emitDebugEvent("planner_step", detail, e.lastPostActionFrame, e.r.latestFrameID())
}

func (e *TurnEngine) escalateToComplexForRetry(sc *stepRunCtx, reason string) {
	if e.explicitOverride || e.complexModel == "" || isNeonModel(e.modelName) {
		return
	}
	if e.modelName == e.complexModel && (sc == nil || sc.stepModel == "" || sc.stepModel == e.complexModel) {
		return
	}
	prevModel := e.modelName
	e.modelName = e.complexModel
	e.tl.FlashLiteMiddleActive = false
	e.tl.FlashLiteMiddleEscalated = true
	e.tl.TurnHadTrouble = true
	if prevModel != e.complexModel {
		log.Printf(
			"[adk-computer-use] fast_hands step=%d escalating %s -> %s (%s)",
			e.steps,
			prevModel,
			e.complexModel,
			reason,
		)
		if e.opts.CommitGate == nil || e.opts.CommitGate.Approved() {
			e.r.emitDebugEvent("model_failover", map[string]any{
				"event":      "escalate_mid_turn",
				"step":       e.steps,
				"from_model": prevModel,
				"to_model":   e.complexModel,
				"reason":     reason,
			}, nil, e.r.latestFrameID())
		}
		e.contents = e.r.flattenForModelSwitch(e.contents)
		e.sentTurns = 0
	}
}

func (e *TurnEngine) appendTailUserNote(note string) {
	if strings.TrimSpace(note) == "" {
		return
	}
	if len(e.contents) == 0 {
		log.Printf("[adk-computer-use] fast_hands appendTailUserNote skipped: empty contents")
		return
	}
	lastIdx := len(e.contents) - 1
	last := e.contents[lastIdx]
	if last == nil || last.Role != genai.RoleUser {
		role := "<nil>"
		if last != nil {
			role = string(last.Role)
		}
		log.Printf(
			"[adk-computer-use] fast_hands appendTailUserNote skipped: trailing turn role=%s (want %s)",
			role,
			genai.RoleUser,
		)
		return
	}
	cp := *last
	parts := append([]*genai.Part(nil), last.Parts...)
	if strings.HasPrefix(note, "[RETRY:") && len(parts) > 0 {
		if tail := parts[len(parts)-1]; tail != nil && strings.HasPrefix(tail.Text, "[RETRY:") {
			parts[len(parts)-1] = genai.NewPartFromText(note)
			cp.Parts = parts
			e.contents[lastIdx] = &cp
			return
		}
	}
	cp.Parts = append(parts, genai.NewPartFromText(note))
	e.contents[lastIdx] = &cp
}

func (e *TurnEngine) handlePreDispatchTimeoutNudge(sc *stepRunCtx, streamErr error) stepOutcome {
	e.preDispatchTimeoutNudges++
	e.emptyPartsRetries++
	e.totalStepRecoveries++
	e.tl.TurnHadTrouble = true
	e.emitFailedStepDebugEvent(sc, streamErr, sc.streamRes.FinishReason)
	e.escalateToComplexForRetry(sc, "step_timeout_nudge")
	log.Printf(
		"[adk-computer-use] fast_hands step=%d model=%s timed out before emitting an action - retrying in-place with nudge (%d/%d, recovery=%d/%d)",
		e.steps,
		sc.stepModel,
		e.preDispatchTimeoutNudges,
		maxPreDispatchTimeoutNudges,
		e.totalStepRecoveries,
		plannerMaxStepRecoveries,
	)
	e.appendTailUserNote(
		"[RETRY: Your previous response timed out before emitting an action. Emit a shorter run_js block or split large scripts into smaller steps.]",
	)
	return stepOutcome{action: stepActionContinue, rewindStep: sc.step == 0}
}

func (e *TurnEngine) handleEmptyPartsStep(sc *stepRunCtx, streamErr error) stepOutcome {
	finishReason := sc.streamRes.FinishReason
	if finishReason == "" && streamErr != nil {
		finishReason = finishReasonFromEmptyStreamErr(streamErr)
	}
	debugErr := streamErr
	if debugErr == nil {
		debugErr = wrapEmptyModelStreamError(finishReason)
	}
	e.emitFailedStepDebugEvent(sc, debugErr, finishReason)
	reasonTag := ""
	if finishReason != "" {
		reasonTag = " finish_reason=" + string(finishReason)
	}
	if e.emptyPartsRetries < maxEmptyPartsRetries && sc.step+1 < e.maxSteps && e.turnCtx.Err() == nil {
		e.emptyPartsRetries++
		e.escalateToComplexForRetry(sc, "empty_parts_retry")
		log.Printf(
			"[adk-computer-use] fast_hands step=%d model=%s returned empty/thought-only parts%s - retrying (%d/%d)",
			e.steps,
			sc.stepModel,
			reasonTag,
			e.emptyPartsRetries,
			maxEmptyPartsRetries,
		)
		e.appendTailUserNote(emptyPartsRetryNudge(finishReason, e.emptyPartsRetries))
		return stepOutcome{action: stepActionContinue}
	}
	log.Printf(
		"[adk-computer-use] fast_hands step=%d model=%s exhausted empty-parts retries (%d/%d)%s",
		e.steps,
		sc.stepModel,
		e.emptyPartsRetries,
		maxEmptyPartsRetries,
		reasonTag,
	)
	if e.turnCtx.Err() != nil {
		if errors.Is(e.turnCtx.Err(), context.DeadlineExceeded) ||
			errors.Is(e.parentCtx.Err(), context.DeadlineExceeded) {
			e.turnDeadlineReached = true
			return stepOutcome{action: stepActionBreak}
		}
		res := e.buildCancelledResult(sc.stepModel)
		res.PendingPlanSteps = e.r.canvasOpenItemCount(e.clean, e.opts.QuestionOnly)
		return stepOutcome{action: stepActionReturn, res: res, err: e.turnCtx.Err()}
	}
	if e.tl.TotalToolCalls == 0 && e.tl.FinalText == "" && e.opts.CommitGate != nil && !e.opts.CommitGate.Approved() {
		e.stopPulse()
		return stepOutcome{
			action: stepActionReturn,
			res: TurnResult{
				Model:      sc.stepModel,
				Source:     "planner",
				Steps:      e.steps,
				LatencyMs:  float64(time.Since(e.t0).Microseconds()) / 1000.0,
				TTFTMs:     e.firstTTFTMs,
				LLMMs:      e.tl.TotalLLMMs,
				ExecMs:     e.tl.TotalExecMs,
				ReactMs:    e.tl.TotalReactMs,
				FrameAgeMs: e.latestFrameAgeMs,
				Cancelled:  e.opts.CommitGate.Rejected(),
			},
		}
	}
	pendingPlan := e.r.canvasOpenItemCount(e.clean, e.opts.QuestionOnly)
	softFinishReason := finishReason == "" || finishReason == genai.FinishReasonStop
	isSoftCompletion := e.tl.TotalToolCalls > 0 && pendingPlan == 0 &&
		(finishReason == genai.FinishReasonStop || (finishReason == "" && streamErr == nil))
	if isSoftCompletion {
		return e.claimDone("text")
	}
	hardEmptyFailure := !softFinishReason || streamErr != nil || pendingPlan > 0
	if hardEmptyFailure {
		if sc.step+1 < e.maxSteps && e.turnCtx.Err() == nil {
			if liveDirs := e.r.drainPendingDirectives(e.myGen); len(liveDirs) > 0 {
				e.absorbLiveDirectivesIntoContents(liveDirs)
				return stepOutcome{action: stepActionContinue}
			}
		}
		retErr := streamErr
		if retErr == nil {
			retErr = wrapEmptyModelStreamError(finishReason)
		}
		e.tl.ExitPath = "empty_retry_error"
		res := e.buildCancelledResult(sc.stepModel)
		res.ExitPath = "empty_retry_error"
		res.PendingPlanSteps = pendingPlan
		return stepOutcome{action: stepActionReturn, res: res, err: retErr}
	}
	return stepOutcome{action: stepActionBreak}
}

func (e *TurnEngine) handleTextOnlyStep(sc *stepRunCtx) stepOutcome {
	if e.hasAudio && e.tl.TotalToolCalls == 0 && isDirectAudioNOOP(e.tl.FinalText) {
		log.Printf("[adk-computer-use] fast_hands direct_audio -> NOOP (ignored ambient/filler, lat=%.0fms)",
			float64(time.Since(e.t0).Microseconds())/1000.0)
		e.r.emitDebugEvent("direct_audio_noop", map[string]any{
			"model":       sc.stepModel,
			"audio_bytes": len(e.opts.AudioWAV),
			"ttft_ms":     sc.stepTTFTMs,
			"latency_ms":  float64(time.Since(e.t0).Microseconds()) / 1000.0,
		}, nil, e.r.latestFrameID())
		return stepOutcome{
			action: stepActionReturn,
			res: TurnResult{
				Model:             sc.stepModel,
				Source:            "planner",
				Steps:             0,
				LatencyMs:         float64(time.Since(e.t0).Microseconds()) / 1000.0,
				TTFTMs:            e.firstTTFTMs,
				LLMMs:             e.tl.TotalLLMMs,
				CompletedNormally: true,
				IgnoredNOOP:       true,
			},
		}
	}
	if e.opts.CommitGate != nil {
		if gErr := e.awaitCommit(e.turnCtx); gErr != nil {
			e.stopPulse()
			if errors.Is(gErr, ErrTurnCommitRejected) || e.opts.CommitGate.Rejected() {
				return stepOutcome{action: stepActionReturn, res: TurnResult{Cancelled: true}}
			}
			return stepOutcome{action: stepActionReturn, err: gErr}
		}
	}
	e.emitTurnStart()
	stepTotalMs := float64(time.Since(sc.stepStart).Microseconds()) / 1000.0
	log.Printf(
		"[adk-computer-use] fast_hands step=%d model=%s tools=[] ok=true ttft=%.0fms llm=%.0fms exec=0ms react=0ms frame_age=%.0fms%s%s",
		e.steps,
		sc.stepModel,
		sc.stepTTFTMs,
		sc.stepLLMMs,
		sc.frameAgeMs,
		formatRaceLog(sc.streamRes.RaceLanes, sc.streamRes.WinnerLane),
		formatUsageLog(sc.streamRes.Usage),
	)
	stepDetail := map[string]any{
		"step":           e.steps,
		"model":          sc.stepModel,
		"thinking":       string(e.stepThinkingLevel(sc, sc.stepModel)),
		"ok":             true,
		"tools":          []string{},
		"tool_calls":     0,
		"assistant_text": e.tl.FinalText,
		"ttft_ms":        sc.stepTTFTMs,
		"ttft_s":         roundSec(sc.stepTTFTMs),
		"llm_ms":         sc.stepLLMMs,
		"llm_s":          roundSec(sc.stepLLMMs),
		"exec_ms":        0.0,
		"exec_s":         0.0,
		"react_ms":       0.0,
		"react_s":        0.0,
		"frame_age_ms":   sc.frameAgeMs,
		"frame_age_s":    roundSec(sc.frameAgeMs),
		"step_total_ms":  stepTotalMs,
		"step_total_s":   roundSec(stepTotalMs),
	}
	if sc.streamRes.RaceLanes > 0 {
		stepDetail["race_lanes"] = sc.streamRes.RaceLanes
		stepDetail["winner_lane"] = sc.streamRes.WinnerLane
	}
	attachUsageDebugFields(stepDetail, sc.streamRes.Usage)
	e.r.emitDebugEvent("planner_step", stepDetail, e.lastPostActionFrame, e.r.latestFrameID())

	if liveDirs := e.r.drainPendingDirectives(e.myGen); len(liveDirs) > 0 && sc.step+1 < e.maxSteps {
		e.appendFreshFrameAndDirectives(liveDirs)
		e.tl.FinalText = ""
		return stepOutcome{action: stepActionContinue}
	}

	if !e.isDynamicScreen && !e.pointOnly && !e.opts.QuestionOnly && !e.hasDenseDesktopAXControls() &&
		e.r.cfg.HostBridge != nil && e.r.cfg.HostBridge.IsConnected() &&
		e.r.cfg.Mailbox != nil && e.r.cfg.Mailbox.HasAutonomousMotion() {
		e.isDynamicScreen = true
		e.highResVision = true
	}

	return e.claimDone("text")
}

func (e *TurnEngine) finishToolExecutingStep(sc *stepRunCtx) stepOutcome {
	if out, handled := e.checkTerminalStepFlags(sc); handled {
		return out
	}

	// A step that says it is the last one is judged first. A guard may stop the turn at the next step.
	claims := sc.sl.StepDeclaredDone
	var gRes repeatStuckGuardResult
	if !claims {
		e.tl.FinalText = "" // a remark on the way is not the answer of a turn that a guard stops
		gRes = e.evaluateRepeatAndStuckGuards(sc)
	}
	if gRes.done {
		return stepOutcome{action: stepActionBreak}
	}

	if sc.sl.MutateCalls > 0 {
		e.tl.MutatingSteps++
		e.workingMem.ClearViewedFilePages()
	}
	stepIsSuperBatch := sc.sl.SuperBatchDetected && sc.sl.AllOK && !sc.sl.HasVisualNoChange
	if stepIsSuperBatch {
		e.tl.DidSuperBatch = true
	}

	stallPivotNote, stallStop := "", false
	if !claims {
		stallPivotNote, stallStop = e.evaluateStallGuard(sc)
	}
	if stallStop {
		return stepOutcome{action: stepActionBreak}
	}

	e.loop.last.mayRepeat = sc.sl.clicksMayRepeat(e.loop.last.screenChange)
	e.afterAction(sc, "script")
	sc.sl.PreCapturedVerifyFrame = e.awaitFreshScreen(sc)
	sc.sl.PreCapturedVerifyReactMs = e.loop.freshMs
	liveStepDirs := e.r.drainPendingDirectives(e.myGen)
	if len(liveStepDirs) > 0 {
		e.takeWords(nil) // the words themselves go into this step's reply to the planner
	}

	visualStateLoopDetected := e.detectVisualStateLoop(sc)
	escalatedThisStep := e.evaluateMidTurnEscalation(sc, gRes, visualStateLoopDetected)
	e.autoExtendHealthyBudget(sc, gRes.repeatStreak)

	if !sc.sl.AllOK && e.r.cfg.Mailbox != nil {
		e.r.cfg.Mailbox.TriggerPushNow()
		if !sc.sl.NeedFreshFrame && e.r.cfg.HostBridge != nil && e.r.cfg.HostBridge.IsConnected() {
			reqCtx, cancel := context.WithTimeout(e.turnCtx, 200*time.Millisecond)
			_ = e.r.cfg.HostBridge.RequestFrame(reqCtx)
			cancel()
		}
	}

	stepReactMs, stepInlineImages := e.captureAndAttachPostActionFrame(
		sc,
		gRes.repeatWarning,
		liveStepDirs,
	)

	directive, recovery, guidance := e.appendRecoveryAndStepNotes(
		sc,
		stepIsSuperBatch,
		visualStateLoopDetected,
		stallPivotNote,
		gRes.repeatWarning,
		gRes.coordLoopWarning,
		liveStepDirs,
	)

	viewTag := ""
	if len(sc.sl.ActionSummaries) > 0 {
		viewTag = e.activeWorkspaceViewTag()
	}
	e.tl.recordStepCompletion(&sc.sl, sc.step, e.steps, viewTag)

	e.latchDynamicScreenIfDetected(sc)
	e.emitCompletedStepTelemetry(sc, stepReactMs)
	e.appendStepTurnToContents(sc, escalatedThisStep, directive, recovery, guidance, stepInlineImages)

	e.prevStepRichShellOutput = sc.sl.HadRichShellOutput
	e.prevStepHadViewFile = sc.sl.HadViewFile
	e.prevStepClean = sc.sl.AllOK && !sc.sl.HasVisualNoChange && !e.tl.StoppedForGate && !sc.sl.StoppedForYield
	if e.prevStepClean && sc.sl.MutateCalls > 0 && sc.sl.VisualChanged &&
		gRes.repeatWarning == "" && gRes.coordLoopWarning == "" && !visualStateLoopDetected &&
		!escalatedThisStep {
		e.tl.TurnHadTrouble = false
	}
	return stepOutcome{action: stepActionContinue}
}

func (e *TurnEngine) checkTerminalStepFlags(sc *stepRunCtx) (stepOutcome, bool) {
	if sc.sl.StoppedForYield || e.turnCtx.Err() != nil {
		log.Printf(
			"[adk-computer-use] fast_hands step=%d model=%s tools=%v ok=%v ttft=%.0fms llm=%.0fms exec=%.0fms react=0ms frame_age=%.0fms",
			e.steps,
			sc.stepModel,
			sc.sl.CalledTools,
			sc.sl.AllOK,
			sc.stepTTFTMs,
			sc.stepLLMMs,
			sc.stepExecMs,
			sc.frameAgeMs,
		)
		if len(sc.sl.StepNotes) > 0 {
			log.Printf("[adk-computer-use] fast_hands step=%d notes=%s", e.steps, strings.Join(sc.sl.StepNotes, "; "))
		}
		if sc.sl.StoppedForYield {
			log.Printf("[adk-computer-use] fast_hands hard-stop: yielded to user input (step=%d)", e.steps)
			e.tl.StoppedForYieldTurn = true
			if e.tl.FinalText == "" {
				e.tl.FinalText = "Paused — you took control of the mouse."
			}
			e.emitTerminalStep(sc, "user_yield")
			e.tl.StoppedAbnormally = true
			e.tl.CompletedNormally = true
			return stepOutcome{action: stepActionBreak}, true
		}
		if errors.Is(e.turnCtx.Err(), context.DeadlineExceeded) ||
			errors.Is(e.parentCtx.Err(), context.DeadlineExceeded) {
			log.Printf("[adk-computer-use] fast_hands turn deadline reached (step=%d)", e.steps)
			e.turnDeadlineReached = true
			e.emitTerminalStep(sc, "deadline")
			return stepOutcome{action: stepActionBreak}, true
		}
		log.Printf("[adk-computer-use] fast_hands turn canceled (step=%d)", e.steps)
		e.emitTerminalStep(sc, "canceled")
		return stepOutcome{
			action: stepActionReturn,
			res:    e.buildCancelledResult(sc.stepModel),
			err:    e.turnCtx.Err(),
		}, true
	}

	if e.tl.AskedUser {
		if sc.step+1 < e.maxSteps && e.turnCtx.Err() == nil {
			if liveDirs := e.r.finishTurnAcceptingAppend(e.myGen); len(liveDirs) > 0 {
				log.Printf(
					"[adk-computer-use] fast_hands step=%d suppressed stale ask_user because %d live_voice_continuation(s) arrived",
					e.steps,
					len(liveDirs),
				)
				e.tl.AskedUser = false
				e.tl.AskUserQuestion = ""
				e.tl.FinalText = ""
				sc.sl.AskedUser = false
				if sc.sl.MutateCalls > 0 {
					e.tl.MutatingSteps++
				}
				if len(sc.sl.ActionSummaries) > 0 {
					e.tl.RecentStepHistory = append(
						e.tl.RecentStepHistory,
						fmt.Sprintf("step %d: %s", e.steps, strings.Join(sc.sl.ActionSummaries, "; ")),
					)
				}
				if freshImg := e.r.capturePostActionFrameBytes(sc.stepHighRes); len(freshImg) > 0 {
					sc.sl.RespParts = append(sc.sl.RespParts, genai.NewPartFromBytes(freshImg, "image/jpeg"))
				}
				e.absorbLiveDirectives(liveDirs, &sc.sl.RespParts)
				e.contents = append(e.contents, &genai.Content{Role: genai.RoleUser, Parts: sc.sl.RespParts})
				if sc.stepModel != e.modelName {
					e.contents = e.r.flattenForModelSwitch(e.contents)
					e.sentTurns = 0
				}
				return stepOutcome{action: stepActionContinue}, true
			}
		}
		log.Printf("[adk-computer-use] fast_hands step=%d model=%s tools=%v ask_user=true question=%q",
			e.steps, sc.stepModel, sc.sl.CalledTools, e.tl.AskUserQuestion)
		if e.tl.FinalText == "" {
			e.tl.FinalText = e.tl.AskUserQuestion
		}
		e.emitTerminalStep(sc, "ask_user")
		e.tl.ExitPath = "ask_user"
		e.tl.CompletedNormally = true
		return stepOutcome{action: stepActionBreak}, true
	}

	if e.tl.ReportedInfeasible {
		log.Printf("[adk-computer-use] fast_hands step=%d model=%s tools=%v infeasible=true reason=%q",
			e.steps, sc.stepModel, sc.sl.CalledTools, e.tl.InfeasibleReason)
		if e.tl.FinalText == "" {
			e.tl.FinalText = e.tl.InfeasibleReason
		}
		e.emitTerminalStep(sc, "infeasible")
		e.tl.ExitPath = "infeasible"
		e.tl.CompletedNormally = true
		return stepOutcome{action: stepActionBreak}, true
	}

	if e.tl.StoppedForGate {
		log.Printf(
			"[adk-computer-use] fast_hands step=%d model=%s tools=%v ok=%v ttft=%.0fms llm=%.0fms exec=%.0fms react=0ms frame_age=%.0fms",
			e.steps,
			sc.stepModel,
			sc.sl.CalledTools,
			sc.sl.AllOK,
			sc.stepTTFTMs,
			sc.stepLLMMs,
			sc.stepExecMs,
			sc.frameAgeMs,
		)
		if len(sc.sl.StepNotes) > 0 {
			log.Printf("[adk-computer-use] fast_hands step=%d notes=%s", e.steps, strings.Join(sc.sl.StepNotes, "; "))
		}
		if e.tl.FinalText == "" {
			e.tl.FinalText = "Confirmation required — please approve on screen."
		}
		e.emitTerminalStep(sc, "safety_gate")
		e.tl.ExitPath = "safety_gate"
		e.tl.CompletedNormally = true
		return stepOutcome{action: stepActionBreak}, true
	}

	return stepOutcome{}, false
}

type repeatStuckGuardResult struct {
	repeatWarning        string
	coordLoopWarning     string
	repeatStreak         int
	oscCycles            int
	returnOnlyStreak     int
	repeatWarnThreshold  int
	repeatPivotTriggered bool
	done                 bool
}

func (e *TurnEngine) evaluateRepeatAndStuckGuards(sc *stepRunCtx) repeatStuckGuardResult {
	var res repeatStuckGuardResult
	var oscA, oscB repeatActionSig
	if sc.sl.SigCount == 1 && !sc.sl.HasUntrackedAction {
		if sc.sl.RepeatSig.Kind == "scroll" && !sc.sl.HasVisualNoChange {
			e.repGuard.Reset()
		} else {
			res.repeatStreak, res.oscCycles, oscA, oscB = e.repGuard.RecordWithOscillation(sc.sl.RepeatSig)
		}
	} else {
		e.repGuard.Reset()
	}
	stepIsReturnOnly := sc.sl.HadReturnKey && !sc.sl.HadTypeOrPaste
	res.returnOnlyStreak = e.repGuard.RecordReturnOnly(stepIsReturnOnly)
	repeatHardStop := plannerRepeatHardStopThreshold
	if !sc.sl.HasVisualNoChange && sc.sl.VisualChanged &&
		(sc.sl.RepeatSig.Kind == "press_key" && isRepeatableNavKey(sc.sl.RepeatSig.KeyOrText) || (sc.sl.RepeatSig.Kind == "click" && sc.sl.RepeatSig.HasCoord && isRepeatableStepperLabel(e.r.nearestAXControlLabelAt(sc.sl.RepeatSig.X, sc.sl.RepeatSig.Y, 30)))) {
		repeatHardStop = 10
	}
	repeatHardStopAfterPivot := repeatHardStop + 2
	if repeatHardStopAfterPivot < 6 {
		repeatHardStopAfterPivot = 6
	}
	if res.repeatStreak >= repeatHardStop {
		if !e.repeatPivotInjected {
			e.repeatPivotInjected = true
			res.repeatPivotTriggered = true
			e.tl.TurnHadTrouble = true
			res.repeatWarning = plannerRepeatPivotNote
			log.Printf(
				"[adk-computer-use] fast_hands repeat-guard strategy-pivot: %s x%d (step=%d)",
				sc.sl.RepeatSig.Describe(),
				res.repeatStreak,
				e.steps,
			)
			sc.sl.StepNotes = append(sc.sl.StepNotes, plannerRepeatPivotNote)
		} else if res.repeatStreak >= repeatHardStopAfterPivot {
			log.Printf(
				"[adk-computer-use] fast_hands step=%d model=%s tools=%v ok=%v ttft=%.0fms llm=%.0fms exec=%.0fms react=0ms frame_age=%.0fms",
				e.steps,
				sc.stepModel,
				sc.sl.CalledTools,
				sc.sl.AllOK,
				sc.stepTTFTMs,
				sc.stepLLMMs,
				sc.stepExecMs,
				sc.frameAgeMs,
			)
			log.Printf(
				"[adk-computer-use] fast_hands repeat-guard hard-stop: %s x%d (step=%d)",
				sc.sl.RepeatSig.Describe(),
				res.repeatStreak,
				e.steps,
			)
			if e.tl.FinalText == "" {
				e.tl.FinalText = fmt.Sprintf(
					"Stopped after repeating %s %d times without making progress.",
					sc.sl.RepeatSig.Describe(),
					res.repeatStreak,
				)
			}
			e.emitTerminalStep(sc, "repeat_guard")
			e.tl.ExitPath = "repeat_guard"
			e.tl.StoppedAbnormally = true
			e.tl.CompletedNormally = true
			res.done = true
			return res
		}
	}
	oscHardStopAfterPivot := plannerRepeatHardStopThreshold + 2
	if oscHardStopAfterPivot < 6 {
		oscHardStopAfterPivot = 6
	}
	if res.oscCycles >= plannerRepeatHardStopThreshold {
		if !e.repeatPivotInjected {
			e.repeatPivotInjected = true
			res.repeatPivotTriggered = true
			e.tl.TurnHadTrouble = true
			res.repeatWarning = plannerRepeatPivotNote
			log.Printf(
				"[adk-computer-use] fast_hands oscillation strategy-pivot: (%d,%d)<->(%d,%d) x%d (step=%d)",
				oscA.X,
				oscA.Y,
				oscB.X,
				oscB.Y,
				res.oscCycles,
				e.steps,
			)
			sc.sl.StepNotes = append(sc.sl.StepNotes, plannerRepeatPivotNote)
		} else if res.oscCycles >= oscHardStopAfterPivot {
			log.Printf(
				"[adk-computer-use] fast_hands step=%d model=%s tools=%v ok=%v ttft=%.0fms llm=%.0fms exec=%.0fms react=0ms frame_age=%.0fms",
				e.steps,
				sc.stepModel,
				sc.sl.CalledTools,
				sc.sl.AllOK,
				sc.stepTTFTMs,
				sc.stepLLMMs,
				sc.stepExecMs,
				sc.frameAgeMs,
			)
			log.Printf(
				"[adk-computer-use] fast_hands oscillation hard-stop: (%d,%d)<->(%d,%d) x%d (step=%d)",
				oscA.X,
				oscA.Y,
				oscB.X,
				oscB.Y,
				res.oscCycles,
				e.steps,
			)
			if e.tl.FinalText == "" {
				e.tl.FinalText = fmt.Sprintf(
					"Stopped after oscillating between (%d,%d) and (%d,%d) %d times without making progress.",
					oscA.X,
					oscA.Y,
					oscB.X,
					oscB.Y,
					res.oscCycles,
				)
			}
			e.emitTerminalStep(sc, "repeat_guard")
			e.tl.ExitPath = "oscillation"
			e.tl.StoppedAbnormally = true
			e.tl.CompletedNormally = true
			res.done = true
			return res
		}
	}
	res.repeatWarnThreshold = plannerRepeatWarnThreshold
	if !sc.sl.HasVisualNoChange && sc.sl.RepeatSig.Kind == "press_key" &&
		isRepeatableNavKey(sc.sl.RepeatSig.KeyOrText) {
		res.repeatWarnThreshold = 6
	} else if sc.sl.VisualChanged && !sc.sl.HasVisualNoChange &&
		sc.sl.RepeatSig.Kind == "click" {
		if sc.sl.RepeatSig.HasCoord &&
			isRepeatableStepperLabel(e.r.nearestAXControlLabelAt(sc.sl.RepeatSig.X, sc.sl.RepeatSig.Y, 30)) {
			res.repeatWarnThreshold = 8
		} else {
			res.repeatWarnThreshold = 4
		}
	}
	if !res.repeatPivotTriggered {
		if res.repeatStreak >= res.repeatWarnThreshold {
			e.tl.TurnHadTrouble = true
			res.repeatWarning = sc.sl.RepeatSig.FormatWarning(res.repeatStreak)
			log.Printf(
				"[adk-computer-use] fast_hands repeat-guard warning: %s x%d (step=%d)",
				sc.sl.RepeatSig.Describe(),
				res.repeatStreak,
				e.steps,
			)
			sc.sl.StepNotes = append(sc.sl.StepNotes, res.repeatWarning)
		} else if res.oscCycles >= plannerRepeatWarnThreshold {
			e.tl.TurnHadTrouble = true
			res.repeatWarning = fmt.Sprintf(
				"[OSCILLATION WARNING: You are alternating between two targets (~%d, %d) and (~%d, %d) (%d cycles) — STOP switching back and forth and perform the next action now! If you are clicking a native dropdown/<select> whose popup does not appear in screenshots, focus it once and use keyboard keys (ArrowDown/ArrowUp or type_text the option prefix + Return) instead of re-clicking!]",
				oscA.X,
				oscA.Y,
				oscB.X,
				oscB.Y,
				res.oscCycles,
			)
			log.Printf(
				"[adk-computer-use] fast_hands oscillation warning: (%d,%d)<->(%d,%d) x%d (step=%d)",
				oscA.X,
				oscA.Y,
				oscB.X,
				oscB.Y,
				res.oscCycles,
				e.steps,
			)
			sc.sl.StepNotes = append(sc.sl.StepNotes, res.repeatWarning)
		}
	}
	if res.returnOnlyStreak >= plannerRepeatWarnThreshold {
		e.tl.TurnHadTrouble = true
		if res.repeatWarning != "" {
			res.repeatWarning = res.repeatWarning + "\n" + plannerRepeatReturnWarning
		} else {
			res.repeatWarning = plannerRepeatReturnWarning
		}
		log.Printf(
			"[adk-computer-use] fast_hands repeat-return-guard warning: return_only x%d (step=%d)",
			res.returnOnlyStreak,
			e.steps,
		)
		sc.sl.StepNotes = append(sc.sl.StepNotes, plannerRepeatReturnWarning)
	}
	if sc.sl.HasPointer && !sc.sl.VisualChanged && !e.isDynamicScreen && !sc.sl.HadTypeOrPaste &&
		sc.sl.BatchTripleClicks == 0 {
		isStepper := isRepeatableStepperLabel(e.r.nearestAXControlLabelAt(sc.sl.LastPointerX, sc.sl.LastPointerY, 30))
		if !isStepper && e.coordLoop.Record(sc.step, sc.sl.LastPointerX, sc.sl.LastPointerY) {
			e.tl.TurnHadTrouble = true
			res.coordLoopWarning = plannerCoordLoopSteeringNote
			log.Printf(
				"[adk-computer-use] fast_hands coord-loop warning: (%d,%d) (step=%d)",
				sc.sl.LastPointerX,
				sc.sl.LastPointerY,
				e.steps,
			)
			sc.sl.StepNotes = append(sc.sl.StepNotes, res.coordLoopWarning)
		}
	}

	isWaitOrWaitForChange := sc.sl.HadWaitOnlyBatch || sc.sl.ExecutedWait || sc.sl.HadWaitForChange
	isLegitMultiRowTypeOrFmt := (sc.sl.BatchTripleClicks >= 1 && sc.sl.AllOK) ||
		(sc.sl.HadTypeOrPaste && sc.sl.VisualChanged)
	isFirstScrollNoChange := sc.sl.RepeatSig.Kind == "scroll" && !e.scrollNoChangeExemptUsed
	if sc.sl.VisualChanged || sc.sl.AXStateChanged || sc.sl.WaitForChangeSuccess {
		e.noVisualChangeStreak = 0
		e.scrollNoChangeExemptUsed = false
	} else if sc.sl.MutateCalls > 0 && sc.sl.HasVisualNoChange && !sc.sl.VisualChanged && !isWaitOrWaitForChange && !isLegitMultiRowTypeOrFmt {
		if isFirstScrollNoChange {
			e.scrollNoChangeExemptUsed = true
		} else {
			e.noVisualChangeStreak++
		}
	} else if sc.sl.MutateCalls > 0 && sc.sl.AllOK && !sc.sl.HasVisualNoChange {
		e.noVisualChangeStreak = 0
		e.scrollNoChangeExemptUsed = false
	}
	isRepeatClick := sc.sl.RepeatSig.Kind == "click"
	if res.repeatPivotTriggered {
		e.repeatBatchStrikes = 0
	} else if res.repeatWarning != "" && isRepeatClick && sc.sl.RepeatSig.HasCoord && sc.sl.MutateCalls > 0 && !sc.sl.AXStateChanged && !sc.sl.WaitForChangeSuccess && !isLegitMultiRowTypeOrFmt {
		if e.repeatBatchStrikes == 0 || !e.lastRepeatRegion.HasCoord || e.lastRepeatRegion.matches(sc.sl.RepeatSig) {
			e.repeatBatchStrikes++
			e.lastRepeatRegion = sc.sl.RepeatSig
		} else {
			e.repeatBatchStrikes = 1
			e.lastRepeatRegion = sc.sl.RepeatSig
		}
	} else if sc.sl.VisualChanged && res.repeatWarning == "" && (!e.lastRepeatRegion.HasCoord || !sc.sl.RepeatSig.HasCoord || !e.lastRepeatRegion.matches(sc.sl.RepeatSig)) {
		e.repeatBatchStrikes = 0
		e.lastRepeatRegion = repeatActionSig{}
	}
	stuckNoChangeLimit := 3
	if e.opts.EnableRunShell {
		stuckNoChangeLimit = plannerShellMaxStallSteps
	}
	repeatBatchStrikeLimit := 2
	if e.opts.EnableRunShell {
		repeatBatchStrikeLimit = 4
	}
	if (e.noVisualChangeStreak >= stuckNoChangeLimit && (!sc.sl.HadTypeOrPaste || e.noVisualChangeStreak >= stuckNoChangeLimit+1)) ||
		e.repeatBatchStrikes >= repeatBatchStrikeLimit {
		e.rescueStuck()
		if (e.noVisualChangeStreak >= stuckNoChangeLimit && (!sc.sl.HadTypeOrPaste || e.noVisualChangeStreak >= stuckNoChangeLimit+1)) ||
			e.repeatBatchStrikes >= repeatBatchStrikeLimit {
			e.stuckCircuitBreaker = true
			log.Printf(
				"[adk-computer-use] fast_hands step=%d model=%s tools=%v ok=%v ttft=%.0fms llm=%.0fms exec=%.0fms react=0ms frame_age=%.0fms",
				e.steps,
				sc.stepModel,
				sc.sl.CalledTools,
				sc.sl.AllOK,
				sc.stepTTFTMs,
				sc.stepLLMMs,
				sc.stepExecMs,
				sc.frameAgeMs,
			)
			log.Printf(
				"[adk-computer-use] fast_hands stuck-circuit-breaker: noVisualChangeStreak=%d repeatBatchStrikes=%d (step=%d) — stopping immediately",
				e.noVisualChangeStreak,
				e.repeatBatchStrikes,
				e.steps,
			)
			if e.tl.FinalText == "" {
				e.tl.FinalText = "Stopped — that area isn't responding to clicks or looks stuck loading. Want me to try another tab or approach?"
			}
			e.emitTerminalStep(sc, "stuck_circuit_breaker")
			e.tl.ExitPath = "stuck_breaker"
			e.tl.StoppedAbnormally = true
			e.tl.CompletedNormally = true
			res.done = true
			return res
		}
	}
	return res
}

func (e *TurnEngine) evaluateStallGuard(sc *stepRunCtx) (stallPivotNote string, shouldBreak bool) {
	maxStallSteps := plannerMaxStallSteps
	if e.opts.EnableRunShell {
		maxStallSteps = plannerShellMaxStallSteps
	}
	if sc.sl.AllOK && (!sc.sl.HasVisualNoChange || sc.sl.VisualChanged) {
		e.consecutiveStalls = 0
		return "", false
	}
	e.tl.TurnHadTrouble = true
	e.consecutiveStalls++
	if e.opts.EnableRunShell && (e.consecutiveStalls == 4 || e.consecutiveStalls == 7) {
		stallPivotNote = plannerVisualStallPivotNote
		if !configHasBrowserInspect(e.genCfg) {
			stallPivotNote = plannerVisualStallPivotNoteNoBrowserInspect
		}
		e.noVisualChangeStreak = 0
		e.repeatBatchStrikes = 0
		e.repGuard.Reset()
		log.Printf(
			"[adk-computer-use] fast_hands stall-guard non-fatal pivot (step=%d consecutiveStalls=%d/%d)",
			e.steps,
			e.consecutiveStalls,
			maxStallSteps,
		)
		sc.sl.StepNotes = append(sc.sl.StepNotes, stallPivotNote)
		return stallPivotNote, false
	}
	if e.consecutiveStalls >= maxStallSteps {
		log.Printf(
			"[adk-computer-use] fast_hands step=%d model=%s tools=%v ok=%v ttft=%.0fms llm=%.0fms exec=%.0fms react=0ms frame_age=%.0fms",
			e.steps,
			sc.stepModel,
			sc.sl.CalledTools,
			sc.sl.AllOK,
			sc.stepTTFTMs,
			sc.stepLLMMs,
			sc.stepExecMs,
			sc.frameAgeMs,
		)
		log.Printf(
			"[adk-computer-use] fast_hands stall-guard: %d consecutive steps with no progress — stopping cleanly",
			e.consecutiveStalls,
		)
		if e.tl.FinalText == "" {
			e.tl.FinalText = "Stopped after repeated actions made no visible progress."
		}
		e.emitTerminalStep(sc, "stall_guard")
		e.tl.ExitPath = "stall_guard"
		e.tl.StoppedAbnormally = true
		e.tl.CompletedNormally = true
		return "", true
	}
	return "", false
}

func (e *TurnEngine) detectVisualStateLoop(sc *stepRunCtx) bool {
	if isSessionPrivacyPaused(e.r.cfg.SessionContext) ||
		sc.sl.MutateCalls <= 0 || sc.sl.HadTypeOrPaste || sc.sl.LastTool == "scroll" || sc.sl.HasVisualNoChange ||
		e.r.cfg.HostBridge == nil ||
		!e.r.cfg.HostBridge.IsConnected() ||
		e.r.cfg.Mailbox == nil {
		return false
	}
	curWin := ""
	if e.r.cfg.SessionContext != nil {
		s := e.r.cfg.SessionContext.Snapshot()
		curWin = s.ActiveWindow + "|" + s.URLHost
	}
	if curWin != e.lastVisualLoopWindow {
		e.lastVisualLoopWindow = curWin
		e.recentFrameHashes = e.recentFrameHashes[:0]
		e.recentVisualRevisits = 0
		return false
	}
	latest := e.r.cfg.Mailbox.Latest()
	if latest == nil || latest.Decoded == nil {
		return false
	}
	curHash, errH := latest.Decoded.FrameDiffHash()
	if errH != nil || curHash == 0 {
		return false
	}
	revisited := false
	if len(e.recentFrameHashes) >= 2 {
		prevHash := e.recentFrameHashes[len(e.recentFrameHashes)-1]
		if bits.OnesCount64(curHash^prevHash) > 2 {
			startIdx := len(e.recentFrameHashes) - 8
			if startIdx < 0 {
				startIdx = 0
			}
			for idx := startIdx; idx < len(e.recentFrameHashes)-1; idx++ {
				if bits.OnesCount64(curHash^e.recentFrameHashes[idx]) <= 2 {
					revisited = true
					break
				}
			}
		}
	}
	e.recentFrameHashes = append(e.recentFrameHashes, curHash)
	if len(e.recentFrameHashes) > 12 {
		e.recentFrameHashes = e.recentFrameHashes[len(e.recentFrameHashes)-12:]
	}
	if revisited {
		e.recentVisualRevisits++
		if e.recentVisualRevisits >= 2 {
			e.recentVisualRevisits = 0
			return true
		}
	} else if e.recentVisualRevisits > 0 {
		e.recentVisualRevisits--
	}
	return false
}

func (e *TurnEngine) evaluateMidTurnEscalation(
	sc *stepRunCtx,
	gRes repeatStuckGuardResult,
	visualStateLoopDetected bool,
) bool {
	escalatedThisStep := false
	escalationReason := ""
	e.shadow.mu.Lock()
	curShadowStreak := e.shadow.mismatchStreak
	e.shadow.mu.Unlock()
	oscShouldEscalate := gRes.oscCycles >= plannerRepeatWarnThreshold && !e.oscEscalated
	returnShouldEscalate := gRes.returnOnlyStreak >= 3 && !e.returnEscalated
	flashLiteMiddleStepCap := e.tl.FlashLiteMiddleActive && sc.step+2 >= 5
	flashLiteMiddleTrigger := e.tl.FlashLiteMiddleActive && (flashLiteMiddleStepCap || sc.sl.StepFlashLiteEscalate)
	if sc.sl.StepFlashLiteEscalateReason != "" {
		escalationReason = sc.sl.StepFlashLiteEscalateReason
	} else if flashLiteMiddleStepCap {
		escalationReason = "flash_lite_middle_step_cap"
	}
	stepFailedForEscalation := !sc.sl.AllOK && !sc.sl.HadUserManualEdit
	shouldMidTurnEscalate := stepFailedForEscalation || sc.sl.HasVisualNoChange || gRes.repeatStreak >= gRes.repeatWarnThreshold ||
		gRes.repeatPivotTriggered ||
		oscShouldEscalate ||
		returnShouldEscalate ||
		curShadowStreak >= 2 ||
		visualStateLoopDetected ||
		flashLiteMiddleTrigger
	if !e.explicitOverride && e.totalComplexFails < 2 && e.modelName != e.complexModel && shouldMidTurnEscalate {
		if curShadowStreak >= 2 {
			e.shadow.mu.Lock()
			e.shadow.mismatchStreak = 0
			e.shadow.mu.Unlock()
		}
		if oscShouldEscalate {
			e.oscEscalated = true
		}
		if returnShouldEscalate {
			e.returnEscalated = true
		}
		if visualStateLoopDetected {
			e.tl.TurnHadTrouble = true
		}
		log.Printf(
			"[adk-computer-use] fast_hands escalating mid-turn model=%s -> %s (next_step=%d reason=%s ok=%v vc_miss=%v shell_errs=%d vc_streak=%d repeat_streak=%d return_only=%d osc=%d shadow_streak=%d)",
			e.modelName,
			e.complexModel,
			sc.step+2,
			escalationReason,
			sc.sl.AllOK,
			sc.sl.HasVisualNoChange,
			e.consecutiveShellErrors,
			e.noVisualChangeStreak,
			gRes.repeatStreak,
			gRes.returnOnlyStreak,
			gRes.oscCycles,
			curShadowStreak,
		)
		e.r.emitDebugEvent("model_failover", map[string]any{
			"event":      "escalate_mid_turn",
			"step":       sc.step + 2,
			"from_model": e.modelName,
			"to_model":   e.complexModel,
			"reason": fmt.Sprintf(
				"trigger=%s ok=%v vc_miss=%v shell_errs=%d vc_streak=%d repeat_streak=%d return_only=%d osc=%d shadow_streak=%d",
				escalationReason,
				sc.sl.AllOK,
				sc.sl.HasVisualNoChange,
				e.consecutiveShellErrors,
				e.noVisualChangeStreak,
				gRes.repeatStreak,
				gRes.returnOnlyStreak,
				gRes.oscCycles,
				curShadowStreak,
			),
		}, nil, e.r.latestFrameID())
		e.modelName = e.complexModel
		if e.tl.FlashLiteMiddleActive {
			e.tl.FlashLiteMiddleEscalated = true
		}
		e.complexCleanStreak = 0
		e.complexEscalationCount++
		escalatedThisStep = true
		if !flashLiteMiddleStepCap || !sc.sl.AllOK || sc.sl.HasVisualNoChange || sc.sl.StepFlashLiteEscalate || visualStateLoopDetected {
			e.tl.TurnHadTrouble = true
		}
	} else if !e.explicitOverride && !e.hardEscalated && !e.startComplex && !e.tl.FlashLiteMiddleEscalated && !e.isDynamicScreen && e.modelName == e.complexModel && e.baseModel != e.complexModel && !e.multiAttrFormatting && (!e.deepReasoning || (!e.pureBitmapView && !e.lowAXSpatialView)) && e.complexEscalationCount < 2 {
		if sc.sl.AllOK && !sc.sl.HasVisualNoChange && gRes.repeatWarning == "" && curShadowStreak == 0 {
			e.complexCleanStreak++
			if e.complexCleanStreak >= 2 {
				log.Printf(
					"[adk-computer-use] fast_hands de-escalating mid-turn model=%s -> %s (next_step=%d clean_streak=%d)",
					e.modelName,
					e.baseModel,
					sc.step+2,
					e.complexCleanStreak,
				)
				e.r.emitDebugEvent("model_failover", map[string]any{
					"event":      "deescalate_mid_turn",
					"step":       sc.step + 2,
					"from_model": e.modelName,
					"to_model":   e.baseModel,
					"reason":     fmt.Sprintf("clean_streak=%d", e.complexCleanStreak),
				}, nil, e.r.latestFrameID())
				e.modelName = e.baseModel
				e.complexCleanStreak = 0
			}
		} else {
			e.complexCleanStreak = 0
		}
	}
	return escalatedThisStep
}

// healthyMaxSteps is the limit of a turn that makes progress or still has something to correct.
const healthyMaxSteps = 48

func (e *TurnEngine) autoExtendHealthyBudget(sc *stepRunCtx, repeatStreak int) {
	if e.longHorizon || e.tl.MutatingSteps < 4 || !sc.sl.AllOK || e.stuckCircuitBreaker || repeatStreak >= 2 ||
		e.noVisualChangeStreak != 0 ||
		e.turnCtx.Err() != nil {
		return
	}
	if sc.step+1 >= e.maxSteps && e.maxSteps < healthyMaxSteps {
		e.maxSteps = healthyMaxSteps
		log.Printf(
			"[adk-computer-use] fast_hands auto-extended healthy active steps -> %d (step=%d mutating=%d)",
			e.maxSteps,
			sc.step+1,
			e.tl.MutatingSteps,
		)
	}
	e.extendDeadline("healthy", 12*time.Second)
}

// extendDeadline gives a turn that has less than atLeast left 45 s more, up to its ceiling.
func (e *TurnEngine) extendDeadline(why string, atLeast time.Duration) {
	if e.longHorizon || time.Until(e.turnDeadline) >= atLeast {
		return
	}
	extended := time.Now().Add(45 * time.Second)
	if ceiling := e.maxHealthyTurnDeadline(); extended.After(ceiling) {
		extended = ceiling
	}
	if extended = clampTurnDeadline(e.parentCtx, extended); extended.After(e.turnDeadline) {
		e.turnDeadline = extended
		log.Printf("[adk-computer-use] fast_hands extended deadline -> +%s (step=%d %s)", time.Until(e.turnDeadline).Round(time.Second), e.steps, why)
	}
}

func (e *TurnEngine) captureAndAttachPostActionFrame(
	sc *stepRunCtx,
	repeatWarning string,
	liveStepDirs []TurnDirective,
) (float64, []inlineImageAttachment) {
	var stepReactMs float64
	actedOnFrame := e.lastPostActionFrame
	if len(actedOnFrame) == 0 {
		actedOnFrame = e.initialFrameBytes
	}
	e.lastPostActionFrame = nil

	stepInlineImages := e.workingMem.DrainPendingInlineImages()
	if len(stepInlineImages) > plannerMaxRetainedViewFileImages {
		stepInlineImages = stepInlineImages[len(stepInlineImages)-plannerMaxRetainedViewFileImages:]
	}
	for _, img := range stepInlineImages {
		sc.sl.RespParts = append(sc.sl.RespParts, genai.NewPartFromBytes(img.Data, img.MIMEType))
		sc.sl.RespParts = append(
			sc.sl.RespParts,
			genai.NewPartFromText(fmt.Sprintf("[view_file inline image: %s (page %d)]", img.Path, img.Page)),
		)
	}
	if !sc.sl.NeedFreshFrame || isSessionPrivacyPaused(e.r.cfg.SessionContext) {
		return stepReactMs, stepInlineImages
	}

	var imgBytes []byte
	waitAnchorID := sc.preFrameID
	var settleDelay time.Duration
	needsAsyncSubmitSettle := shouldApplyAsyncSubmitSettle(
		e.asyncSubmit,
		sc.step,
		e.lowClean,
		sc.sl.HadSaveHotkey,
		sc.sl.HadReturnKey,
		false,
		false,
		"",
	) && e.r.cfg.HostBridge != nil && e.r.cfg.HostBridge.IsConnected()
	isMultiActionBatch := (sc.sl.HadBatch && sc.sl.BatchMaxSteps > 1) || sc.sl.MutateCalls > 1
	switch {
	case sc.sl.TypedURL && sc.sl.HadReturnKey:
		if sc.sl.PostMutateFrameID > waitAnchorID {
			waitAnchorID = sc.sl.PostMutateFrameID
		}
		settleDelay = 900 * time.Millisecond
	case sc.sl.HadOpenURL:
		if sc.sl.PostMutateFrameID > waitAnchorID {
			waitAnchorID = sc.sl.PostMutateFrameID
		}
		settleDelay = 450 * time.Millisecond
	case sc.sl.HadOpenApp:
		if sc.sl.PostMutateFrameID > waitAnchorID {
			waitAnchorID = sc.sl.PostMutateFrameID
		}
		settleDelay = 260 * time.Millisecond
	case needsAsyncSubmitSettle:
		if sc.sl.PostMutateFrameID > waitAnchorID {
			waitAnchorID = sc.sl.PostMutateFrameID
		}
		if sc.sl.PostMutateFrameID > sc.preFrameID && !sc.sl.HasVisualNoChange && !sc.sl.HadBatch {
			settleDelay = 120 * time.Millisecond
		} else {
			settleDelay = plannerAsyncSubmitSettleDelay
		}
	case isMultiActionBatch:
		if sc.sl.PostMutateFrameID > waitAnchorID {
			waitAnchorID = sc.sl.PostMutateFrameID
		}
		settleDelay = 90 * time.Millisecond
	case sc.sl.HadBatch && sc.sl.BatchMaxSteps == 1 && !sc.sl.TruncatedForDropdown && sc.sl.PostMutateFrameID > sc.preFrameID && e.lowAXSpatialView:
		waitAnchorID = sc.preFrameID
		settleDelay = 0
	case sc.sl.PostMutateFrameID > sc.preFrameID && e.r.cfg.HostBridge != nil && e.r.cfg.HostBridge.IsConnected():
		waitAnchorID = sc.sl.PostMutateFrameID
		settleDelay = 60 * time.Millisecond
	}
	if sc.sl.ExecutedWait {
		if sc.sl.PostMutateFrameID > waitAnchorID {
			waitAnchorID = sc.sl.PostMutateFrameID
		}
		if latestID := e.r.latestFrameID(); latestID > waitAnchorID {
			waitAnchorID = latestID
		}
	}
	if e.isDynamicScreen || len(liveStepDirs) > 0 || e.r.skipSettleDelayInTest {
		settleDelay = 0
	}
	if len(sc.sl.PreCapturedVerifyFrame) > 0 {
		imgBytes = sc.sl.PreCapturedVerifyFrame
		stepReactMs = sc.sl.PreCapturedVerifyReactMs
	} else {
		actionPostedAtMs := computeActionPostedDisplayMs(
			sc.preFrameDisplayMs,
			sc.preFrameTS,
			sc.sl.ActionPostedTime,
			e.r.cfg.Mailbox,
		)
		imgBytes, stepReactMs = e.r.waitAndCapturePostActionFrame(
			e.turnCtx,
			waitAnchorID,
			actionPostedAtMs,
			sc.stepHighRes,
			settleDelay,
		)
	}
	e.tl.TotalReactMs += stepReactMs
	if isSessionPrivacyPaused(e.r.cfg.SessionContext) {
		imgBytes = nil
	}
	if len(imgBytes) > 0 {
		e.lastPostActionFrame = imgBytes
		sc.sl.RespParts = append(sc.sl.RespParts, genai.NewPartFromBytes(imgBytes, "image/jpeg"))
		if !e.isDynamicScreen {
			if missed := dragsWithoutMark(actedOnFrame, imgBytes, sc.sl.Drags); len(missed) > 0 {
				note := formatMissedDrags(missed)
				sc.sl.RespParts = append(sc.sl.RespParts, genai.NewPartFromText(note))
				sc.sl.StepNotes = append(sc.sl.StepNotes, note)
			}
		}
		nowFrameAt := time.Now()
		if e.lowAXSpatialView || e.isDynamicScreen || sc.sl.ExecutedWait {
			var clockNote string
			if e.prevPostFrameAt.IsZero() {
				clockNote = fmt.Sprintf(
					"[Frame t=+%.2fs, prev_llm=%.0fms]",
					nowFrameAt.Sub(e.t0).Seconds(),
					sc.stepLLMMs,
				)
			} else {
				clockNote = fmt.Sprintf(
					"[Frame t=+%.2fs, dt=%dms since previous frame, prev_llm=%.0fms]",
					nowFrameAt.Sub(e.t0).Seconds(),
					nowFrameAt.Sub(e.prevPostFrameAt).Milliseconds(),
					sc.stepLLMMs,
				)
			}
			sc.sl.RespParts = append(sc.sl.RespParts, genai.NewPartFromText(clockNote))
		}
		e.prevPostFrameAt = nowFrameAt
		if (sc.sl.HasVisualNoChange || repeatWarning != "" || sc.sl.TruncatedForDropdown) && sc.sl.HasPointer &&
			e.r.cfg.Mailbox != nil && !isSessionPrivacyPaused(e.r.cfg.SessionContext) {
			if latest := e.r.cfg.Mailbox.Latest(); latest != nil && latest.Decoded != nil {
				drawReticle := sc.sl.HasVisualNoChange || repeatWarning != ""
				if cropBytes, cropBounds, errC := latest.Decoded.ExtractROICrop(
					sc.sl.LastPointerX,
					sc.sl.LastPointerY,
					360,
					82,
					drawReticle,
				); errC == nil &&
					len(cropBytes) > 0 {
					sc.roiCropBytes = cropBytes
					if drawReticle {
						sc.roiCropCaption = fmt.Sprintf(
							"[1:1 NATIVE ZOOM CROP attached covering global x=%d..%d, y=%d..%d; red crosshair marks where your previous click landed at (%d, %d) — inspect exact pixel offset and adjust coordinates accordingly.]",
							cropBounds.X0,
							cropBounds.X1,
							cropBounds.Y0,
							cropBounds.Y1,
							sc.sl.LastPointerX,
							sc.sl.LastPointerY,
						)
					} else {
						sc.roiCropCaption = fmt.Sprintf(
							"[1:1 NATIVE ZOOM CROP of opened menu/popover attached covering global x=%d..%d, y=%d..%d — measure exact global coordinates of the target option.]",
							cropBounds.X0,
							cropBounds.X1,
							cropBounds.Y0,
							cropBounds.Y1,
						)
					}
					sc.sl.RespParts = append(sc.sl.RespParts, genai.NewPartFromBytes(sc.roiCropBytes, "image/jpeg"))
					sc.sl.RespParts = append(sc.sl.RespParts, genai.NewPartFromText(sc.roiCropCaption))
				}
			}
		}
	}
	e.r.syncProvidersToSessionContext()
	if e.r.cfg.SessionContext != nil {
		if axSummary := e.r.cfg.SessionContext.Snapshot().AXControlsSummary; axSummary != "" &&
			(axSummary != e.lastAXSummary || sc.sl.ExecutedWait) {
			e.showControls(axSummary)
			sc.sl.RespParts = append(
				sc.sl.RespParts,
				genai.NewPartFromText(sessionContextUntrustedFence+"\nControls: "+axSummary),
			)
		}
	}
	return stepReactMs, stepInlineImages
}

func (e *TurnEngine) appendRecoveryAndStepNotes(
	sc *stepRunCtx,
	stepIsSuperBatch, visualStateLoopDetected bool,
	stallPivotNote, repeatWarning, coordLoopWarning string,
	liveStepDirs []TurnDirective,
) (directive string, recovery []string, guidance string) {
	var loopNote string
	if visualStateLoopDetected && !e.isDynamicScreen {
		e.tl.TurnHadTrouble = true
		loopNote = plannerVisualLoopNote
		sc.sl.StepNotes = append(sc.sl.StepNotes, loopNote)
	}
	guidance = e.shadow.takeGuidance()
	recovery = []string{
		guidance,
		stallPivotNote,
		repeatWarning,
		loopNote,
		coordLoopWarning,
	}
	directive = firstNonEmpty(recovery...)
	if directive != "" {
		sc.sl.RespParts = append(sc.sl.RespParts, genai.NewPartFromText(directive))
	}
	if stepIsSuperBatch && directive == "" {
		sc.sl.RespParts = append(
			sc.sl.RespParts,
			genai.NewPartFromText(
				"[CHECK COMPLETION FIRST]: Your multi-row batch just executed cleanly. Inspect the screenshot carefully: if ALL target rows ALREADY satisfy the user's goal, reply with tools=[] (text only) to STOP immediately! Only act if a SPECIFIC row is clearly still unchanged.",
			),
		)
	}
	if e.opts.HostMaxSteps > 0 && !e.bulkPivotInjected && !e.isDynamicScreen && !e.pointOnly && !e.opts.QuestionOnly &&
		e.steps >= 12 && e.tl.MutatingSteps >= 6 && !stepIsSuperBatch {
		e.bulkPivotInjected = true
		bulkPivotNote := fmt.Sprintf(
			"[STEP BUDGET CHECK (step %d/%d): You have spent %d steps on repetitive GUI actions without finishing. Pause and check whether an O(1) bulk operation (Master Slide, Ctrl+H Regex Find & Replace, formula/fill, or a compound terminal/Python script when not restricted to a specific GUI app) can finish all remaining items in 1-2 steps — remember to save (Ctrl+S) and verify before finishing.]",
			e.steps,
			e.opts.HostMaxSteps,
			e.steps,
		)
		sc.sl.RespParts = append(sc.sl.RespParts, genai.NewPartFromText(bulkPivotNote))
		sc.sl.StepNotes = append(sc.sl.StepNotes, bulkPivotNote)
	}
	if moreDirs := e.r.drainPendingDirectives(e.myGen); len(moreDirs) > 0 {
		liveStepDirs = append(liveStepDirs, moreDirs...)
	}
	if len(liveStepDirs) > 0 {
		e.absorbLiveDirectives(liveStepDirs, &sc.sl.RespParts)
	}
	return directive, recovery, guidance
}

func (e *TurnEngine) activeWorkspaceViewTag() string {
	if e.r.cfg.SessionContext == nil {
		return ""
	}
	snap := e.r.cfg.SessionContext.Snapshot()
	if title := strings.TrimSpace(snap.ActiveWindow); title != "" {
		if len(title) > 28 {
			title = title[:28]
		}
		return " [@ " + title + "]"
	}
	if host := strings.TrimSpace(snap.URLHost); host != "" {
		return " [@ " + host + "]"
	}
	return ""
}

func (e *TurnEngine) latchDynamicScreenIfDetected(sc *stepRunCtx) {
	if !e.isDynamicScreen && !e.pointOnly && !e.opts.QuestionOnly &&
		e.r.cfg.HostBridge != nil && e.r.cfg.HostBridge.IsConnected() &&
		!e.hasDenseDesktopAXControls() && e.r.cfg.Mailbox != nil && e.r.cfg.Mailbox.HasAutonomousMotion() {
		e.isDynamicScreen = true
		if !e.pureBitmapView {
			dynTools, dynSys := applyJSActionsToToolsAndPrompt(
				buildPlannerToolsWithFullOptions(e.pointOnly, e.opts.EnableRunShell, false),
				plannerJSOnlyDynamicSystemInstruction,
				e.pointOnly,
				e.opts.QuestionOnly,
			)
			e.genCfg.SystemInstruction = &genai.Content{
				Role:  genai.RoleUser,
				Parts: []*genai.Part{genai.NewPartFromText(dynSys)},
			}
			e.genCfg.Tools = dynTools
			e.genCfg.MaxOutputTokens = 2048
		}
		if !e.explicitOverride && !e.startComplexDisabled && e.totalComplexFails == 0 &&
			e.modelName != e.complexModel &&
			supportsMinimalThinkingModel(e.complexModel) {
			log.Printf(
				"[adk-computer-use] fast_hands latched isDynamicScreen=true at step=%d -> escalating %s -> %s (lean dynamic profile, MEDIUM res, MINIMAL thinking)",
				sc.stepNum,
				e.modelName,
				e.complexModel,
			)
			e.modelName = e.complexModel
			if e.tl.FlashLiteMiddleActive {
				e.tl.FlashLiteMiddleEscalated = true
			}
			e.contents = e.r.flattenForModelSwitch(e.contents)
			e.sentTurns = 0
		} else {
			log.Printf(
				"[adk-computer-use] fast_hands latched isDynamicScreen=true at step=%d (lean dynamic profile)",
				sc.stepNum,
			)
		}
	}
	if e.isDynamicScreen {
		pruneDynamicFramesKeepLatest(e.contents)
	}
}

func (e *TurnEngine) emitCompletedStepTelemetry(sc *stepRunCtx, stepReactMs float64) {
	stepTotalMs := float64(time.Since(sc.stepStart).Microseconds()) / 1000.0
	log.Printf(
		"[adk-computer-use] fast_hands step=%d model=%s tools=%v ok=%v ttft=%.0fms llm=%.0fms exec=%.0fms react=%.0fms frame_age=%.0fms%s%s",
		e.steps,
		sc.stepModel,
		sc.sl.CalledTools,
		sc.sl.AllOK,
		sc.stepTTFTMs,
		sc.stepLLMMs,
		sc.stepExecMs,
		stepReactMs,
		sc.frameAgeMs,
		formatRaceLog(sc.streamRes.RaceLanes, sc.streamRes.WinnerLane),
		formatUsageLog(sc.streamRes.Usage),
	)
	if len(sc.sl.StepNotes) > 0 {
		log.Printf("[adk-computer-use] fast_hands step=%d notes=%s", e.steps, strings.Join(sc.sl.StepNotes, "; "))
	}
	if e.r.cfg.OnDebugEvent == nil {
		return
	}
	stepShot := e.lastPostActionFrame
	if len(stepShot) == 0 {
		stepShot = e.r.capturePostActionFrameBytes(e.deepReasoning)
	}
	stepDetail := map[string]any{
		"step":           e.steps,
		"model":          sc.stepModel,
		"thinking":       string(e.stepThinkingLevel(sc, sc.stepModel)),
		"ok":             sc.sl.AllOK,
		"tools":          sc.sl.CalledTools,
		"tool_calls":     len(sc.sl.CalledTools),
		"assistant_text": strings.TrimSpace(strings.Join(sc.sl.Texts, "")),
		"notes":          strings.Join(sc.sl.StepNotes, "; "),
		"visual_no_chg":  sc.sl.HasVisualNoChange,
		"ttft_ms":        sc.stepTTFTMs,
		"ttft_s":         roundSec(sc.stepTTFTMs),
		"llm_ms":         sc.stepLLMMs,
		"llm_s":          roundSec(sc.stepLLMMs),
		"exec_ms":        sc.stepExecMs,
		"exec_s":         roundSec(sc.stepExecMs),
		"react_ms":       stepReactMs,
		"react_s":        roundSec(stepReactMs),
		"frame_age_ms":   sc.frameAgeMs,
		"frame_age_s":    roundSec(sc.frameAgeMs),
		"step_total_ms":  stepTotalMs,
		"step_total_s":   roundSec(stepTotalMs),
	}
	if sc.streamRes.RaceLanes > 0 {
		stepDetail["race_lanes"] = sc.streamRes.RaceLanes
		stepDetail["winner_lane"] = sc.streamRes.WinnerLane
	}
	attachUsageDebugFields(stepDetail, sc.streamRes.Usage)
	e.r.emitDebugEvent("planner_step", stepDetail, stepShot, e.r.latestFrameID())
}

func (e *TurnEngine) appendStepTurnToContents(
	sc *stepRunCtx,
	escalatedThisStep bool,
	directive string,
	recovery []string,
	guidance string,
	stepInlineImages []inlineImageAttachment,
) {
	e.stepRespPending = false
	if !escalatedThisStep {
		e.recentObservations = nil
		e.contents = append(e.contents, &genai.Content{
			Role:  genai.RoleUser,
			Parts: sc.sl.RespParts,
		})
		if sc.stepModel != e.modelName || e.pendingModelSwitchFlatten {
			e.pendingModelSwitchFlatten = false
			e.contents = e.r.flattenForModelSwitch(e.contents)
			e.sentTurns = 0
		}
		return
	}
	e.pendingModelSwitchFlatten = false

	handoffFrame := e.lastPostActionFrame
	if len(handoffFrame) == 0 {
		handoffFrame = e.r.capturePostActionFrameBytes(e.deepReasoning)
	}
	if len(handoffFrame) == 0 {
		handoffFrame = e.r.captureFreshFrameBytes()
	}
	var handoffCtx string
	if e.r.cfg.SessionContext != nil {
		handoffCtx = e.r.cfg.SessionContext.RenderPromptContext(ContextRenderOptions{
			IncludeTurns:    true,
			IncludeActions:  true,
			IncludeAX:       true,
			IncludeCursor:   e.deictic,
			IncludeInsights: true,
		})
	}
	handoffContent := buildModelHandoffContent(
		e.initialFrameBytes,
		handoffFrame,
		firstNonEmpty(e.formatStructuredGoal(), e.goalLabel),
		e.pointOnly,
		handoffCtx,
		"",
		e.steps,
		e.tl.RecentStepHistory,
		slices.DeleteFunc(slices.Clone(sc.sl.StepNotes), func(n string) bool {
			return !strings.Contains(directive, n) &&
				slices.ContainsFunc(recovery, func(r string) bool { return strings.Contains(r, n) })
		}),
		guidance,
		e.r.livingCanvasBlock(1200),
	)
	if len(sc.roiCropBytes) > 0 {
		handoffContent.Parts = append(handoffContent.Parts, genai.NewPartFromBytes(sc.roiCropBytes, "image/jpeg"))
		if sc.roiCropCaption != "" {
			handoffContent.Parts = append(handoffContent.Parts, genai.NewPartFromText(sc.roiCropCaption))
		}
	}
	for _, img := range stepInlineImages {
		handoffContent.Parts = append(handoffContent.Parts, genai.NewPartFromBytes(img.Data, img.MIMEType))
		handoffContent.Parts = append(
			handoffContent.Parts,
			genai.NewPartFromText(fmt.Sprintf("[view_file inline image: %s (page %d)]", img.Path, img.Page)),
		)
	}
	if e.hasAudio {
		handoffContent.Parts = append(handoffContent.Parts, genai.NewPartFromBytes(e.opts.AudioWAV, "audio/wav"))
	}
	if mem := e.r.renderStandingUserMemory(); mem != "" {
		handoffContent.Parts = append(handoffContent.Parts, genai.NewPartFromText(mem))
	}
	if wmBlock := e.workingMem.RenderBlock(nil); wmBlock != "" {
		handoffContent.Parts = append(handoffContent.Parts, genai.NewPartFromText(wmBlock))
	}
	for _, obs := range e.recentObservations {
		handoffContent.Parts = append(handoffContent.Parts, genai.NewPartFromText(obs))
	}
	e.recentObservations = nil
	e.workingMem.ClearViewedFilePages()
	e.contents = []*genai.Content{handoffContent}
	e.sentTurns = 0
}
