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
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/genai"

	"github.com/google/adk-recipes/core/go/computer-use/internal/decisions/clickdriver"
	"github.com/google/adk-recipes/core/go/computer-use/internal/jscanvas"
	"github.com/google/adk-recipes/core/go/computer-use/internal/vision"
)

// TurnEngine owns the full per-turn execution state and lifecycle for a
// Planner turn, replacing the monolithic PrepareTurn captured closure with
// cohesive methods: prepare, prepareContext, runStep, handleStepError,
// runPostSettleAudit, applySupervisorVerdict, and finalizeTurn.
type TurnEngine struct {
	r         *Planner
	parentCtx context.Context
	opts      TurnOptions
	t0        time.Time

	// Turn context, pulse, and lease lifecycle.
	turnCtx                    context.Context
	cancel                     context.CancelFunc
	pulseCancel                context.CancelFunc
	pulseDone                  chan struct{}
	supWg                      sync.WaitGroup
	cleanupOnce                sync.Once
	commitSessionOnce          sync.Once
	clearOverlayOnce           sync.Once
	notifySpeculativeReadyOnce sync.Once
	turnStartEmitted           bool
	turnEndEmitted             bool
	curStepAtomic              atomic.Int32
	curPhaseAtomic             atomic.Value

	myGen         uint64
	turnSeq       uint64
	acceptsAppend bool
	inbox         *TurnInbox

	// Goal and intent classification (updated live on voice directives).
	hasAudio            bool
	pointOnly           bool
	deictic             bool
	clean               string
	goalLabel           string
	lowClean            string
	baseGoal            string
	goalRevisions       []string
	goalEpoch           atomic.Int64
	deepReasoning       bool
	highDeepThinking    bool
	highResVision       bool
	lineFormatting      bool
	multiAttrFormatting bool
	formOrMultiPhase    bool
	asyncSubmit         bool
	needsDrag           bool
	needsType           bool
	isMultiStep         bool

	// Dynamic turn budget.
	longHorizon  bool
	maxSteps     int
	stepTimeout  time.Duration
	turnDeadline time.Time

	// Model selection & environment classification.
	explicitOverride          bool
	complexModel              string
	baseComplexModel          string
	baseModel                 string
	modelName                 string
	lastStepModel             string
	hardEscalated             bool
	hardEscalationStepsLeft   int
	hardEscalationDisabled    bool
	realAuditVetoes           int
	promotedMonitorVetoes     int
	stepRespPending           bool
	pendingModelSwitchFlatten bool
	startComplexEnv           string
	startComplexDisabled      bool
	startComplex              bool
	pureBitmapView            bool
	isDynamicScreen           bool
	lowAXSpatialView          bool
	allowBrowserInspect       bool

	// Context, frames, and conversation contents.
	workingMem           *turnWorkingMemory
	renderedCtx          string
	renderedCtxNoAX      string
	lastAXSummary        string
	hasCursorCtx         bool
	priorTurnsBefore     []ContextTurn
	initialFrameBytes    []byte
	initFrameAgeMs       float64
	supersededGoal       string
	hadMutatedHandoff    bool
	hadBargeInSupersede  bool
	liveActorPromptNotes []string
	contents             []*genai.Content
	genCfg               *genai.GenerateContentConfig
	sentTurns            int
	step1SentModel       string
	step1MediaRes        genai.MediaResolution
	stickyHighRes        bool
	lastPostActionFrame  []byte
	lastMonitorBaseline  []byte
	prevPostFrameAt      time.Time
	lastPromptTok        int32

	// Turn execution ledger, metrics, and recovery/guard state.
	tl                            turnLedger
	steps                         int
	firstTTFTMs                   float64
	hasFirstTTFT                  bool
	latestFrameAgeMs              float64
	turnDeadlineReached           bool
	prevStepRichShellOutput       bool
	prevStepHadViewFile           bool
	prevStepClean                 bool
	lastMediumThinkStep           int
	consecutiveStalls             int
	totalSupervisorVetoes         atomic.Int32
	consecutiveSupervisorVeto     int
	totalComplexFails             int
	complexEscalationCount        int
	recentFrameHashes             []uint64
	recentVisualRevisits          int
	lastVisualLoopWindow          string
	totalStepRecoveries           int
	recoveredFromErr              bool
	emittedFailoverNotice         bool
	postSuperBatchSteps           int
	postSuperBatchNonBatch        int
	lastSyncMonitorPostBatchSteps int
	repGuard                      repeatGuard
	coordLoop                     coordLoopTracker
	browserDiff                   *browserStateDiffTracker
	awaitingUserInput             bool
	adviceOnlyVetoCount           int
	checklistBounceCount          int
	consecutiveShellErrors        int
	usedRunShell                  bool
	usedBrowserInspect            bool
	repeatPivotInjected           bool
	bulkPivotInjected             bool
	emptyPartsRetries             int
	preDispatchTimeoutNudges      int
	lastLocalStep                 localStepDoneState
	complexCleanStreak            int
	oscEscalated                  bool
	returnEscalated               bool
	noVisualChangeStreak          int
	scrollNoChangeExemptUsed      bool
	repeatBatchStrikes            int
	lastRepeatRegion              repeatActionSig
	stuckCircuitBreaker           bool
	totalRecoveryRescues          int
	preTTFTDirectiveRestarts      int
	recentObservations            []string

	// Supervisor / quick_check / shadow verifier coordination state.
	sup supervisorTurnState
}

func newTurnEngine(r *Planner, parentCtx context.Context, text string, opts TurnOptions) *TurnEngine {
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	clean := strings.TrimSpace(text)
	hasAudio := len(opts.AudioWAV) > 0
	goalLabel := clean
	if goalLabel == "" && hasAudio {
		goalLabel = "Complete the user's spoken voice command from Turn 0."
	}
	t0 := time.Now()
	pointOnly := opts.PointOnly
	if !pointOnly && !opts.DisablePointOnlyAutoDetect {
		pointOnly = IsPointOnlyIntent(clean)
	}
	deepReasoning := opts.DeepReasoning || opts.DeepScore >= 0.50 ||
		(opts.CommitGate != nil && opts.CommitGate.PromoteDeep())
	if pointOnly && strings.Contains(clean, "->") {
		deepReasoning = true
	}
	initialTurnBudget := plannerTurnTimeout
	if r.turnTimeoutOverride > 0 {
		initialTurnBudget = r.turnTimeoutOverride
	}
	e := &TurnEngine{
		r:                   r,
		parentCtx:           parentCtx,
		opts:                opts,
		t0:                  t0,
		hasAudio:            hasAudio,
		pointOnly:           pointOnly,
		deictic:             hasDeicticReference(clean),
		clean:               clean,
		goalLabel:           goalLabel,
		baseGoal:            clean,
		deepReasoning:       deepReasoning,
		highDeepThinking:    opts.DeepScore >= 0.90,
		maxSteps:            resolvePlannerMaxSteps(false),
		stepTimeout:         plannerStepTimeout,
		turnDeadline:        clampTurnDeadline(parentCtx, t0.Add(initialTurnBudget)),
		prevStepClean:       true,
		lastMediumThinkStep: -3,
	}
	e.curPhaseAtomic.Store("")
	return e
}

func (e *TurnEngine) enableLongHorizon(reason string) {
	if e.longHorizon {
		return
	}
	e.longHorizon = true
	e.maxSteps = resolvePlannerMaxSteps(true)
	e.stepTimeout = plannerLongStepTimeout
	budget := plannerLongTurnTimeout
	if e.opts.EnableRunShell {
		e.stepTimeout = plannerShellLongStepTimeout
		budget = plannerShellLongTurnTimeout
	}
	e.turnDeadline = clampTurnDeadline(e.parentCtx, e.t0.Add(budget))
	log.Printf("[adk-computer-use] fast_hands expanded budget -> %d steps / %s (%s)", e.maxSteps, budget, reason)
}

const (
	plannerHardEscalationMaxSteps         = 20
	plannerHardEscalationFallbackReserve  = 15 * time.Second
	plannerHardEscalationMinRemainingTurn = 30 * time.Second
)

func (e *TurnEngine) canRunHardEscalated() bool {
	if e.isDynamicScreen || e.pointOnly || e.opts.QuestionOnly {
		return false
	}
	return e.turnDeadline.IsZero() || time.Until(e.turnDeadline) >= plannerHardEscalationMinRemainingTurn
}

// escalateHard switches the actor once per turn to ADK_COMPUTER_USE_ESCALATION_MODEL for up to 20 steps.
func (e *TurnEngine) escalateHard(reason string) bool {
	escModel := ResolveEscalationModel()
	if escModel == "" || e.explicitOverride || hasExplicitPlannerModelEnvOverride() ||
		e.hardEscalationDisabled || !e.canRunHardEscalated() {
		return false
	}
	if e.baseComplexModel == "" {
		e.baseComplexModel = firstNonEmpty(e.complexModel, ResolveComplexModel())
	}
	if strings.EqualFold(e.baseComplexModel, escModel) || strings.EqualFold(e.modelName, escModel) {
		return false
	}
	fromModel := e.modelName
	e.complexModel = escModel
	e.modelName = escModel
	e.hardEscalated = true
	e.hardEscalationDisabled = true
	e.hardEscalationStepsLeft = plannerHardEscalationMaxSteps
	if e.tl.FlashLiteMiddleActive {
		e.tl.FlashLiteMiddleEscalated = true
	}
	if !e.stepRespPending {
		if e.r != nil && len(e.contents) > 0 {
			e.contents = e.r.flattenForModelSwitch(e.contents)
		}
		e.sentTurns = 0
		e.pendingModelSwitchFlatten = false
	} else {
		e.pendingModelSwitchFlatten = true
	}
	log.Printf("[adk-computer-use] hard_escalate -> %s (reason=%s, steps=%d)", escModel, reason, plannerHardEscalationMaxSteps)
	if e.r != nil {
		e.r.emitDebugEvent("model_failover", map[string]any{
			"event":      "hard_escalate",
			"step":       e.steps + 1,
			"from_model": fromModel,
			"to_model":   escModel,
			"reason":     reason,
			"steps":      plannerHardEscalationMaxSteps,
		}, nil, e.r.latestFrameID())
	}
	return true
}

// revertHardEscalation restores baseComplexModel for the remainder of the turn.
func (e *TurnEngine) revertHardEscalation(reason string) {
	if !e.hardEscalated {
		return
	}
	fromModel := e.modelName
	target := firstNonEmpty(e.baseComplexModel, ResolveComplexModel())
	e.complexModel = target
	e.modelName = target
	e.hardEscalated = false
	e.hardEscalationDisabled = true
	e.hardEscalationStepsLeft = 0
	if !e.stepRespPending {
		if e.r != nil && len(e.contents) > 0 {
			e.contents = e.r.flattenForModelSwitch(e.contents)
		}
		e.sentTurns = 0
		e.pendingModelSwitchFlatten = false
	} else {
		e.pendingModelSwitchFlatten = true
	}
	log.Printf("[adk-computer-use] hard_escalate revert -> %s (reason=%s)", target, reason)
	if e.r != nil {
		e.r.emitDebugEvent("model_failover", map[string]any{
			"event":      "hard_escalate_revert",
			"step":       e.steps + 1,
			"from_model": fromModel,
			"to_model":   target,
			"reason":     reason,
		}, nil, e.r.latestFrameID())
	}
}

func (e *TurnEngine) evaluateInfeasibleRefusal(reason string) (map[string]any, bool) {
	curStepNum := max(int(e.curStepAtomic.Load()), e.steps)
	hasNextStep := e.maxSteps <= 0 || curStepNum < e.maxSteps
	hasDeadlineBudget := e.turnDeadline.IsZero() || time.Until(e.turnDeadline) >= 15*time.Second
	challengeOnce := (e.opts.EnableRunShell || e.longHorizon) && hasNextStep && hasDeadlineBudget
	vetoOut, vetoed := e.r.evaluateInfeasibleRefusal(
		e.turnCtx,
		e.clean,
		reason,
		e.tl.MutatingSteps,
		challengeOnce,
		&e.tl.InfeasibleVerifyPrompted,
	)
	if vetoed && challengeOnce && !isBlankScreenInfeasibleReason(reason) {
		e.escalateHard("infeasible_challenge")
	}
	return vetoOut, vetoed
}

func (e *TurnEngine) emitProgress(stepN int, status string) {
	if e.r.cfg.OnProgress == nil || strings.TrimSpace(status) == "" {
		return
	}
	if e.opts.CommitGate != nil && !e.opts.CommitGate.Approved() {
		return
	}
	e.r.lastVisibleActivityNanos.Store(time.Now().UnixNano())
	e.r.cfg.OnProgress(stepN, status)
}

func (e *TurnEngine) startPulse() {
	pulseInitial := e.r.progressPulseInitial
	if pulseInitial <= 0 {
		pulseInitial = plannerProgressPulseInitial
	}
	pulseInterval := e.r.progressPulseInterval
	if pulseInterval <= 0 {
		pulseInterval = plannerProgressPulseInterval
	}
	pulseCtx, pulseCancel := context.WithCancel(e.turnCtx)
	e.pulseCancel = pulseCancel
	e.pulseDone = make(chan struct{})
	go func() {
		defer close(e.pulseDone)
		if e.opts.CommitGate != nil {
			if err := e.opts.CommitGate.Wait(pulseCtx); err != nil {
				return
			}
		}
		timer := time.NewTimer(pulseInitial)
		defer timer.Stop()
		pulseTick := 0
		for {
			select {
			case <-pulseCtx.Done():
				return
			case <-timer.C:
				if pulseCtx.Err() != nil {
					return
				}
				now := time.Now()
				sinceVisible := time.Duration(now.UnixNano() - e.r.lastVisibleActivityNanos.Load())
				if sinceVisible >= pulseInitial {
					stepN := int(e.curStepAtomic.Load())
					phase, _ := e.curPhaseAtomic.Load().(string)
					status := formatProgressPulseStatus(stepN, phase, pulseTick)
					pulseTick++
					e.emitProgress(stepN, status)
				}
				timer.Reset(pulseInterval)
			}
		}
	}()
}

func (e *TurnEngine) stopPulse() {
	if e.pulseCancel != nil {
		e.pulseCancel()
	}
	if e.pulseDone != nil {
		<-e.pulseDone
	}
}

func (e *TurnEngine) cleanupLease() {
	e.cleanupOnce.Do(func() {
		if e.cancel != nil {
			e.cancel()
		}
		e.stopPulse()
		e.supWg.Wait()
		if e.inbox != nil {
			e.inbox.Close()
		}
		if e.myGen != 0 {
			e.r.turnMu.Lock()
			if e.r.turnGen == e.myGen {
				e.r.turnCancel = nil
				e.r.turnCommitGate = nil
				e.r.activeTurnIntent = ""
				e.r.activeTurnAutonomous = false
				e.r.activeTurnMutated = false
				e.r.activeTurnMutationsFenced.Store(false)
				e.r.activeEligibleAppend = false
				e.r.activeInbox = nil
				e.r.activeMutatedSteps.Store(0)
			}
			e.r.turnMu.Unlock()
		}
	})
}

func (e *TurnEngine) applyCommittedSessionSetup() {
	e.commitSessionOnce.Do(func() {
		e.r.lastVisibleActivityNanos.Store(time.Now().UnixNano())
		e.r.turnMu.Lock()
		if e.r.turnGen == e.myGen {
			e.r.activeTurnIntent = e.clean
			if e.acceptsAppend {
				e.inbox.SetAcceptsAppend(true)
			}
		}
		e.r.turnMu.Unlock()
		e.r.resetAndSeedRefCoordCache()
		e.workingMem = e.r.resolveWorkingMemory(e.opts.EpisodeID)
		e.workingMem.mu.Lock()
		e.workingMem.osworld = e.opts.EnableRunShell || e.opts.HostMaxSteps > 0
		e.workingMem.browserInspector = e.opts.BrowserInspector
		e.workingMem.mu.Unlock()
		// Always clear viewed-file dedupe on a fresh committed turn so images pruned
		// in an earlier turn of the same episode are never hidden behind a stale stub.
		e.workingMem.ClearViewedFilePages()
		if !e.opts.Autonomous && e.r.cfg.Safety != nil && e.r.cfg.Safety.Runaway != nil {
			e.r.cfg.Safety.Runaway.NoteUserInput()
		}
		if !e.opts.Autonomous && e.r.cfg.SessionContext != nil && !e.hasAudio {
			e.r.cfg.SessionContext.SetGoal(e.turnSeq, e.clean, e.pointOnly, nil)
			e.r.cfg.SessionContext.RecordTurn("user", "fast_hands", e.clean, e.turnSeq)
		}
	})
}

func (e *TurnEngine) clearStaleOverlays() {
	e.clearOverlayOnce.Do(func() {
		if !e.pointOnly && !e.opts.QuestionOnly && e.r.cfg.Overlays != nil {
			e.r.cfg.Overlays.Clear(nil, false)
		}
	})
}

func (e *TurnEngine) notifySpeculativeActionReady() {
	e.notifySpeculativeReadyOnce.Do(func() {
		if e.opts.OnSpeculativeActionReady != nil {
			e.opts.OnSpeculativeActionReady()
		}
	})
}

func (e *TurnEngine) awaitCommit(ctx context.Context) error {
	if e.opts.CommitGate != nil {
		if err := e.opts.CommitGate.Wait(ctx); err != nil {
			return err
		}
		if e.opts.CommitGate.PromoteDeep() && !e.deepReasoning {
			e.deepReasoning = true
			e.highResVision = true
			e.enableLongHorizon("speculative_deep_promote")
		}
	}
	e.applyCommittedSessionSetup()
	e.clearStaleOverlays()
	return nil
}

func (e *TurnEngine) hasDenseDesktopAXControls() bool {
	if e.r.cfg.Desktop != nil {
		// Trust any fresh Desktop AX snapshot (including 0 controls on a live canvas)
		// so a stale pre-click lobby lastAXSummary cannot shadow it.
		if n, fresh := e.r.cfg.Desktop.FreshControlsCount(); fresh {
			return n > 6
		}
	}
	return len(parseAXControlsSummary(e.lastAXSummary)) > 6
}

// maxHealthyTurnDeadline returns the extension ceiling for active/vetoed turns:
// 3m by default, or up to 5m when the caller provided an explicit parentCtx deadline.
func (e *TurnEngine) maxHealthyTurnDeadline() time.Time {
	maxDeadline := e.t0.Add(3 * time.Minute)
	if ctxDL, ok := e.parentCtx.Deadline(); ok && ctxDL.After(maxDeadline) {
		capDL := e.t0.Add(5 * time.Minute)
		if ctxDL.Before(capDL) {
			return ctxDL
		}
		return capDL
	}
	return maxDeadline
}

func (e *TurnEngine) refreshGoalClassification() {
	e.lowClean = strings.ToLower(e.clean)
	e.lineFormatting = isLineFormattingPrompt(e.lowClean)
	e.multiAttrFormatting = isMultiAttributeOrMultiGroupFormattingPrompt(e.lowClean)
	e.formOrMultiPhase = isFormOrMultiPhasePrompt(e.lowClean)
	e.asyncSubmit = isAsyncSubmitPrompt(e.lowClean)
	e.needsDrag = strings.Contains(e.lowClean, "drag") || strings.Contains(e.lowClean, "stroke")
	e.needsType = strings.Contains(e.lowClean, "type ") || strings.Contains(e.lowClean, "write ")
	e.isMultiStep = strings.Contains(e.lowClean, " and ") || strings.Contains(e.lowClean, " then ")
}

// prepare registers the turn lease, attempts Tier-1.5 click fastpaths, selects
// the initial model, and returns a PreparedTurn for RunTurnWithOptions or an
// external ADK workflowagent runner.
func (e *TurnEngine) prepare() *PreparedTurn {
	if e.clean == "" && !e.hasAudio {
		return &PreparedTurn{Immediate: true, Cleanup: func() {}}
	}
	if e.opts.CommitGate != nil && e.opts.CommitGate.Rejected() {
		return &PreparedTurn{Immediate: true, EarlyResult: TurnResult{Cancelled: true}, Cleanup: func() {}}
	}
	if isSessionPrivacyPaused(e.r.cfg.SessionContext) {
		if e.opts.CommitGate != nil && !e.opts.CommitGate.Approved() && !e.opts.CommitGate.Rejected() {
			e.opts.CommitGate.Reject("privacy_paused")
			return &PreparedTurn{
				Immediate:   true,
				EarlyResult: TurnResult{Cancelled: true, ExitPath: "privacy_paused"},
				Cleanup:     func() {},
			}
		}
		const pausedText = "Paused — private app or secure input is active."
		if !e.opts.Autonomous {
			if e.r.cfg.Overlays != nil {
				e.r.cfg.Overlays.ShowText(pausedText, "#fef3c7", "rgba(30, 41, 59, 0.92)", e.r.bannerOverlayTTL())
				if e.r.cfg.OnOverlayChanged != nil {
					e.r.cfg.OnOverlayChanged()
				}
			}
			if e.r.cfg.OnTranscript != nil {
				e.r.lastVisibleActivityNanos.Store(time.Now().UnixNano())
				e.r.cfg.OnTranscript("computer_use", pausedText, true)
			}
		}
		return &PreparedTurn{
			Immediate: true,
			EarlyResult: TurnResult{
				Source:         "planner",
				Text:           pausedText,
				ExitPath:       "privacy_paused",
				StoppedForGate: true,
				LatencyMs:      float64(time.Since(e.t0).Microseconds()) / 1000.0,
			},
			Cleanup: func() {},
		}
	}
	if e.hasAudio && e.clean != "" && e.opts.OnAudioTranscript != nil &&
		(e.opts.CommitGate == nil || e.opts.CommitGate.Approved()) {
		e.opts.OnAudioTranscript(e.clean)
	}

	e.turnCtx, e.cancel = context.WithCancel(e.parentCtx)
	if e.deepReasoning {
		e.enableLongHorizon("deep_reasoning")
	}
	if e.opts.CommitGate == nil || e.opts.CommitGate.Approved() {
		e.r.lastVisibleActivityNanos.Store(e.t0.UnixNano())
	}
	e.startPulse()

	handedOff := false
	defer func() {
		if !handedOff {
			e.cleanupLease()
		}
	}()

	if !e.registerTurnLease() {
		return &PreparedTurn{Immediate: true, EarlyResult: TurnResult{Cancelled: true}, Cleanup: func() {}}
	}

	e.snapshotInitialSessionContext()
	if e.opts.CommitGate == nil || e.opts.CommitGate.Approved() {
		e.applyCommittedSessionSetup()
	}

	if fastRes, handled := e.tryClickFastpaths(); handled {
		e.cleanupLease()
		handedOff = true
		return &PreparedTurn{Immediate: true, EarlyResult: fastRes, Cleanup: e.cleanupLease}
	}
	if e.opts.CommitGate == nil || e.opts.CommitGate.Approved() {
		e.clearStaleOverlays()
	}

	e.refreshGoalClassification()
	e.refreshInitialFrameIfStale()
	e.selectInitialModel()

	e.initialFrameBytes = e.r.captureFreshFrameBytes()
	e.initFrameAgeMs = e.r.currentFrameAgeMs()

	allowDecision := e.r.allowDecisionGate(e.opts, e.isDynamicScreen, e.pointOnly)
	stepReq := StepRunRequest{
		Ctx:             e.turnCtx,
		Clean:           e.clean,
		InitialFrame:    e.initialFrameBytes,
		InitFrameAgeMs:  e.initFrameAgeMs,
		Options:         e.opts,
		IsDynamicScreen: e.isDynamicScreen,
		IsStaticReflex:  allowDecision,
		DeepReasoning:   e.deepReasoning,
		PointOnly:       e.pointOnly,
		RefreshFrame: func() ([]byte, float64) {
			if isSessionPrivacyPaused(e.r.cfg.SessionContext) {
				return nil, 0
			}
			if e.r.cfg.Mailbox != nil && e.r.cfg.HostBridge != nil && e.r.cfg.HostBridge.IsConnected() &&
				e.turnCtx.Err() == nil {
				minID := e.r.latestFrameID()
				reqCtx, reqCancel := context.WithTimeout(e.turnCtx, 250*time.Millisecond)
				_ = e.r.cfg.HostBridge.RequestFrame(reqCtx)
				_ = e.r.cfg.Mailbox.WaitForFrameAfter(reqCtx, minID, 250*time.Millisecond)
				reqCancel()
			}
			return e.r.captureFreshFrameBytes(), e.r.currentFrameAgeMs()
		},
		OnCommit: func() {
			_ = e.awaitCommit(e.turnCtx)
		},
	}

	handedOff = true
	return &PreparedTurn{
		Req:           stepReq,
		AllowDecision: allowDecision,
		DecisionFn:    (&decisionHandsStepRunner{agent: e.r}).Run,
		HeliumFn:      e.runHTTPPlanner,
		Finalize:      e.finalizeDecisionHands,
		Cleanup:       e.cleanupLease,
	}
}

func (e *TurnEngine) registerTurnLease() bool {
	e.acceptsAppend = !e.pointOnly && !e.opts.QuestionOnly && !e.opts.Autonomous
	e.inbox = e.opts.Inbox
	if e.inbox == nil {
		e.inbox = NewTurnInbox(e.acceptsAppend && (e.opts.CommitGate == nil || e.opts.CommitGate.Approved()))
	} else if !e.acceptsAppend {
		e.inbox.SetAcceptsAppend(false)
	} else if e.opts.CommitGate == nil || e.opts.CommitGate.Approved() {
		e.inbox.SetAcceptsAppend(true)
	}

	e.r.turnMu.Lock()
	if e.parentCtx.Err() != nil {
		e.r.turnMu.Unlock()
		e.inbox.Close()
		if e.opts.CommitGate != nil && !e.opts.CommitGate.Approved() && !e.opts.CommitGate.Rejected() {
			e.opts.CommitGate.Reject("parent_ctx_canceled")
		}
		return false
	}
	if e.opts.CommitGate != nil {
		if e.opts.CommitGate.Rejected() {
			e.r.turnMu.Unlock()
			e.inbox.Close()
			return false
		}
		if e.r.turnCancel != nil && !e.opts.CommitGate.Approved() {
			// Never cancel an already-running real or still-pending speculative
			// turn while a new speculative commit gate is pending approval.
			// Allow replacing an already-rejected speculative turn whose cleanup
			// goroutine has not yet cleared r.turnCancel.
			if e.r.turnCommitGate == nil || !e.r.turnCommitGate.Rejected() {
				e.r.turnMu.Unlock()
				e.inbox.Close()
				e.opts.CommitGate.Reject("busy_active_turn")
				return false
			}
		}
	}
	if e.r.turnCancel != nil {
		e.r.turnCancel()
	}
	prevInbox := e.r.activeInbox
	e.r.turnGen++
	e.myGen = e.r.turnGen
	e.r.turnCancel = e.cancel
	e.r.turnCommitGate = e.opts.CommitGate
	e.r.activeTurnAutonomous = e.opts.Autonomous
	e.r.activeTurnMutated = false
	e.r.activeTurnMutationsFenced.Store(false)
	if e.opts.CommitGate == nil || e.opts.CommitGate.Approved() {
		e.r.activeTurnIntent = e.clean
	} else {
		e.r.activeTurnIntent = ""
	}
	e.r.activeInbox = e.inbox
	e.r.activeEligibleAppend = e.acceptsAppend
	e.r.activeMutatedSteps.Store(0)
	e.r.turnMu.Unlock()

	if prevInbox != nil && prevInbox != e.inbox {
		prevInbox.Close()
	}
	if e.opts.CommitGate == nil || e.opts.CommitGate.Approved() {
		if preDirs := e.inbox.Drain(); len(preDirs) > 0 {
			if _, _, _, merged := applyLiveActorHandoffDirectives(e.clean, preDirs); merged != "" {
				e.clean = merged
				e.goalLabel = e.clean
				e.baseGoal = e.clean
				e.r.setActiveTurnIntent(e.myGen, e.clean)
			}
		}
		if e.inbox.TakePromoteDeep() && !e.deepReasoning {
			e.deepReasoning = true
			e.enableLongHorizon("live_voice_continuation_deep")
		}
	}
	return true
}

func (e *TurnEngine) snapshotInitialSessionContext() {
	e.r.syncProvidersToSessionContext()
	if e.r.cfg.Mailbox != nil && e.r.cfg.SessionContext != nil {
		if f := e.r.cfg.Mailbox.Latest(); f != nil {
			e.r.cfg.SessionContext.UpdateLatestFrameID(f.FrameID)
		}
	}
	// While a speculative CommitGate is pending, peek read-only so a rejected turn
	// never resets Canvas/scratchpad or clears viewed-file state.
	if e.opts.CommitGate != nil && !e.opts.CommitGate.Approved() {
		e.workingMem = e.r.peekWorkingMemory(e.opts.EpisodeID)
	} else {
		e.workingMem = e.r.resolveWorkingMemory(e.opts.EpisodeID)
	}
	if e.r.cfg.SessionContext == nil {
		return
	}
	snapBefore := e.r.cfg.SessionContext.Snapshot()
	e.turnSeq = snapBefore.TurnSeq + 1
	e.priorTurnsBefore = snapBefore.Turns
	e.lastAXSummary = snapBefore.AXControlsSummary
	e.hasCursorCtx = snapBefore.CursorSummary != ""
	e.renderedCtx = e.r.cfg.SessionContext.RenderPromptContext(ContextRenderOptions{
		IncludeTurns:    true,
		IncludeActions:  true,
		IncludeAX:       true,
		IncludeCursor:   e.deictic,
		IncludeInsights: true,
	})
	e.renderedCtxNoAX = e.r.cfg.SessionContext.RenderPromptContext(ContextRenderOptions{
		IncludeTurns:    true,
		IncludeActions:  true,
		IncludeAX:       false,
		IncludeCursor:   e.deictic,
		IncludeInsights: true,
	})
}

func (e *TurnEngine) tryClickFastpaths() (TurnResult, bool) {
	hasBoundDecision := e.opts.SkipDecisionGate ||
		(e.opts.PrecomputedDecision != nil && (e.opts.PrecomputedDOMHash != "" || e.opts.PrecomputedDecision.Action == "need_planner" || e.opts.PrecomputedDecision.Strategy == clickdriver.BitmapStrategy32x20))
	if e.clean == "" || hasBoundDecision || e.pointOnly || e.opts.QuestionOnly || e.deepReasoning ||
		isSessionPrivacyPaused(e.r.cfg.SessionContext) ||
		(e.deictic && (e.r.cfg.CursorContextProvider != nil || e.hasCursorCtx)) ||
		(e.opts.CommitGate != nil && !e.opts.CommitGate.Approved()) {
		return TurnResult{}, false
	}
	fpCtx, fpCancel := context.WithTimeout(e.turnCtx, plannerClickFastpathTimeout)
	var (
		fastRes   TurnResult
		handled   bool
		axDrifted bool
	)
	skipDuplicateAX := e.opts.AXDecisionsEvaluatedFrameID > 0 &&
		e.opts.AXDecisionsEvaluatedFrameID == e.r.latestFrameID()
	if !skipDuplicateAX {
		fastRes, handled = e.r.tryAXDecisionsClickFastpath(fpCtx, e.turnCtx, e.clean)
		axDrifted = !handled && fastRes.Source == "ax_drifted"
	}
	if !handled && fpCtx.Err() == nil {
		fastRes, handled = e.r.tryOCRDecisionsClickFastpath(fpCtx, e.turnCtx, e.clean)
	}
	fpCancel()
	if !handled && axDrifted {
		e.renderedCtx = e.renderedCtxNoAX
		const staleNote = "[AX SNAPSHOT STALE: prior AX click drifted after layout change; rely on the fresh screenshot coordinates]"
		if e.renderedCtx != "" {
			e.renderedCtx = e.renderedCtx + "\n" + staleNote
		} else {
			e.renderedCtx = staleNote
		}
	}
	if !handled {
		return TurnResult{}, false
	}
	reply := fastRes.Text
	if reply == "" {
		reply = fmt.Sprintf("Clicked %q via %s.", e.clean, fastRes.Model)
	}
	if e.r.cfg.SessionContext != nil {
		e.r.cfg.SessionContext.RecordTurn("computer_use", "fast_hands", reply, e.turnSeq)
		if !fastRes.StoppedForGate {
			e.r.cfg.SessionContext.ClearGoal(fastRes.Source)
		}
	}
	if e.r.cfg.OnTranscript != nil {
		e.r.cfg.OnTranscript("computer_use", reply, true)
	}
	return fastRes, true
}

func (e *TurnEngine) refreshInitialFrameIfStale() {
	if e.opts.SkipInitialFrameRefresh || isSessionPrivacyPaused(e.r.cfg.SessionContext) ||
		e.r.cfg.Mailbox == nil || e.r.cfg.HostBridge == nil ||
		!e.r.cfg.HostBridge.IsConnected() {
		return
	}
	hasFrame := e.r.cfg.Mailbox.HasFrame()
	if hasFrame && e.r.cfg.Mailbox.LatestAge() <= 350*time.Millisecond {
		return
	}
	minID := e.r.latestFrameID()
	waitDur := 250 * time.Millisecond
	if !hasFrame {
		minID = 0
		waitDur = 400 * time.Millisecond
	}
	reqCtx, reqCancel := context.WithTimeout(e.turnCtx, waitDur)
	_ = e.r.cfg.HostBridge.RequestFrame(reqCtx)
	_ = e.r.cfg.Mailbox.WaitForFrameAfter(reqCtx, minID, waitDur)
	reqCancel()
}

func (e *TurnEngine) selectInitialModel() {
	settings := e.r.cfg.Settings()
	e.pureBitmapView = e.r.cfg.SessionContext != nil &&
		strings.TrimSpace(e.r.cfg.SessionContext.Snapshot().ActiveApp) != "" &&
		len(parseAXControlsSummary(e.lastAXSummary)) == 0
	e.isDynamicScreen = !e.pointOnly && !e.opts.QuestionOnly && !e.hasDenseDesktopAXControls() &&
		e.r.cfg.HostBridge != nil && e.r.cfg.HostBridge.IsConnected() &&
		e.r.cfg.Mailbox != nil && e.r.cfg.Mailbox.HasAutonomousMotion()
	e.highResVision = e.highResVision || e.deepReasoning || e.lineFormatting || e.hasAudio || e.pureBitmapView

	e.explicitOverride = hasExplicitPlannerModelOverride(settings)
	e.complexModel = ResolveComplexModel()
	e.baseComplexModel = e.complexModel
	e.baseModel = ResolveFastModel(settings)
	e.modelName = e.baseModel
	e.startComplexEnv = strings.ToLower(strings.TrimSpace(os.Getenv("ADK_COMPUTER_USE_START_COMPLEX")))
	e.startComplexDisabled = e.r.disableStartComplex || e.r.enableDualFireInTest ||
		e.startComplexEnv == "0" || e.startComplexEnv == "false" || e.startComplexEnv == "off"
	core4DefaultComplex := !e.startComplexDisabled && supportsMinimalThinkingModel(e.complexModel)
	e.startComplex = e.opts.StartComplex ||
		e.pureBitmapView ||
		core4DefaultComplex ||
		((e.deepReasoning || e.isDynamicScreen) && !e.startComplexDisabled && supportsMinimalThinkingModel(e.complexModel)) ||
		e.startComplexEnv == "1" || e.startComplexEnv == "true"
	if !e.explicitOverride && (core4DefaultComplex || e.deepReasoning || e.pureBitmapView || e.isDynamicScreen) &&
		e.startComplex &&
		e.modelName != e.complexModel {
		log.Printf(
			"[adk-computer-use] fast_hands escalating initial model=%s -> %s (core4=%v deep_reasoning=%v pure_bitmap=%v dynamic_screen=%v)",
			e.modelName,
			e.complexModel,
			core4DefaultComplex,
			e.deepReasoning,
			e.pureBitmapView,
			e.isDynamicScreen,
		)
		if e.opts.CommitGate == nil || e.opts.CommitGate.Approved() {
			e.r.emitDebugEvent("model_failover", map[string]any{
				"event":      "escalate_initial",
				"step":       1,
				"from_model": e.modelName,
				"to_model":   e.complexModel,
				"reason":     "core4_or_deep_reasoning_or_dynamic_screen",
			}, nil, e.r.latestFrameID())
		}
		e.modelName = e.complexModel
	}
}

// prepareContext initializes Turn 0 conversation contents, handoff state,
// Tier-1 middle model selection, and static GenerateContentConfig before
// entering the per-step execution loop.
func (e *TurnEngine) prepareContext(stepReq StepRunRequest) {
	if stepReq.Ctx != nil {
		e.turnCtx = stepReq.Ctx
	}
	e.initialFrameBytes = stepReq.InitialFrame
	e.initFrameAgeMs = stepReq.InitFrameAgeMs
	liveActorHandoff := stepReq.Handoff

	if e.r.cfg.SessionContext != nil {
		e.supersededGoal = e.r.cfg.SessionContext.Snapshot().SupersededGoal
	}
	e.baseGoal = e.clean
	e.goalRevisions = nil
	e.liveActorPromptNotes = nil
	e.hadMutatedHandoff = liveActorHandoff != nil && liveActorHandoff.Mutated
	e.hadBargeInSupersede = strings.TrimSpace(e.supersededGoal) != ""

	if liveActorHandoff != nil {
		e.applyLiveActorHandoff(liveActorHandoff)
	}

	explicitPlannerEnv := strings.TrimSpace(os.Getenv("ADK_COMPUTER_USE_PLANNER_MODEL"))
	forceComplexStart := e.opts.StartComplex ||
		e.startComplexEnv == "1" || e.startComplexEnv == "true" ||
		e.deepReasoning ||
		e.opts.Autonomous ||
		e.opts.QuestionOnly ||
		e.opts.EnableRunShell ||
		e.hadMutatedHandoff ||
		(liveActorHandoff != nil && (liveActorHandoff.Reason == "deep_reasoning_escalate" ||
			liveActorHandoff.Reason == "risky_boundary" ||
			liveActorHandoff.Reason == "dead_click_stall" ||
			liveActorHandoff.Reason == "repeat_click_cycle"))
	e.tl = turnLedger{
		NeedsVerbalReply: e.opts.PrecomputedDecision != nil &&
			e.opts.PrecomputedDecision.NeedsReplyP >= DecisionPostJSReplyMinProb,
		PostJSClickedTargets: make(map[string]int, 4),
	}
	if flashLiteMiddleEnabled() &&
		!e.explicitOverride &&
		explicitPlannerEnv == "" &&
		!e.r.disableStartComplex &&
		!e.r.enableDualFireInTest &&
		!forceComplexStart &&
		e.modelName == e.complexModel &&
		e.complexModel != FlashLiteMiddleModel {
		e.tl.FlashLiteMiddleActive = true
		e.modelName = FlashLiteMiddleModel
		log.Printf(
			"[adk-computer-use] fast_hands tier1_middle model=%s (escalate->%s on step>=5/err/veto/verify_miss)",
			e.modelName,
			e.complexModel,
		)
	}

	e.lowAXSpatialView = !e.pointOnly && !e.opts.QuestionOnly &&
		e.r.cfg.HostBridge != nil && e.r.cfg.HostBridge.IsConnected() &&
		len(parseAXControlsSummary(e.lastAXSummary)) <= 3

	if !e.hasAudio && (e.opts.CommitGate == nil || e.opts.CommitGate.Approved()) {
		e.emitTurnStart()
	}

	e.allowBrowserInspect = e.opts.BrowserInspector != nil && !e.isDynamicScreen && !instructionForbidsCDP(e.clean)
	if e.opts.BrowserInspector != nil {
		e.r.seenBrowserInspector.Store(true)
	}
	e.browserDiff = newBrowserStateDiffTracker(e.opts.BrowserInspector, e.allowBrowserInspect)

	e.buildTurn0ContentsAndConfig(liveActorHandoff)

	if len(e.initialFrameBytes) > 0 && !isSessionPrivacyPaused(e.r.cfg.SessionContext) {
		if ds, err := vision.DownscaleJPEG(e.initialFrameBytes, 480, 300, 50); err == nil && len(ds) > 0 {
			e.lastMonitorBaseline = ds
		}
	}
}

func (e *TurnEngine) applyLiveActorHandoff(ho *liveActorHandoffError) {
	if ho.Reason == "needs_verbal_reply" {
		e.opts.QuestionOnly = true
	}
	if ho.Mutated {
		e.r.recordActiveMutation(e.myGen)
	}
	wantDeep := ho.Reason == "live_append_deep_reasoning" ||
		ho.Reason == "deep_reasoning_escalate" ||
		e.r.takePendingDeepPromotion(e.myGen)
	if wantDeep {
		e.deepReasoning = true
		e.highResVision = true
		e.enableLongHorizon(ho.Reason)
		if !e.explicitOverride && !e.startComplexDisabled && supportsMinimalThinkingModel(e.complexModel) &&
			e.modelName != e.complexModel {
			e.modelName = e.complexModel
		}
	}
	pendingDirs := append([]TurnDirective(nil), ho.DrainedDirectives...)
	pendingDirs = append(pendingDirs, e.r.drainPendingDirectives(e.myGen)...)
	if len(pendingDirs) > 0 {
		var (
			revs   []string
			merged string
		)
		e.baseGoal, revs, e.liveActorPromptNotes, merged = applyLiveActorHandoffDirectives(e.clean, pendingDirs)
		if len(revs) > 0 {
			e.goalRevisions = append(e.goalRevisions, revs...)
		}
		if merged != e.clean || len(revs) > 0 {
			e.clean = merged
			e.goalLabel = e.clean
			e.refreshGoalClassification()
			if e.r.cfg.SessionContext != nil && (e.opts.CommitGate == nil || e.opts.CommitGate.Approved()) {
				e.r.cfg.SessionContext.ExtendGoal(e.clean)
				for _, rev := range revs {
					e.r.cfg.SessionContext.RecordTurn("user", "fast_hands", rev, e.turnSeq)
				}
			}
		}
	}
	if ho.Mutated {
		e.r.syncProvidersToSessionContext()
		e.r.resetAndSeedRefCoordCache()
		if e.r.cfg.SessionContext != nil {
			if e.r.cfg.Mailbox != nil {
				if f := e.r.cfg.Mailbox.Latest(); f != nil {
					e.r.cfg.SessionContext.UpdateLatestFrameID(f.FrameID)
				}
			}
			snapHandoff := e.r.cfg.SessionContext.Snapshot()
			e.lastAXSummary = snapHandoff.AXControlsSummary
			e.hasCursorCtx = snapHandoff.CursorSummary != ""
			e.renderedCtx = e.r.cfg.SessionContext.RenderPromptContext(ContextRenderOptions{
				IncludeTurns:    false,
				IncludeActions:  true,
				IncludeAX:       true,
				IncludeCursor:   e.deictic,
				IncludeInsights: true,
			})
			if !isSessionPrivacyPaused(e.r.cfg.SessionContext) {
				if priorTurnsBlock := formatPriorContextTurns(e.priorTurnsBefore); priorTurnsBlock != "" {
					if e.renderedCtx != "" {
						e.renderedCtx = priorTurnsBlock + "\n\n" + e.renderedCtx
					} else {
						e.renderedCtx = priorTurnsBlock
					}
				}
			}
		}
	}
}

func (e *TurnEngine) buildTurn0ContentsAndConfig(liveActorHandoff *liveActorHandoffError) {
	userParts := make([]*genai.Part, 0, 8)
	if e.hasAudio {
		userParts = append(userParts, genai.NewPartFromText(buildDirectAudioTurn0Text(e.clean, e.pointOnly)))
	} else {
		userParts = append(userParts, genai.NewPartFromText(buildStableTurn0Text(e.clean, e.pointOnly)))
	}
	if standingMem := e.r.renderStandingUserMemory(); standingMem != "" {
		userParts = append(userParts, genai.NewPartFromText(standingMem))
	}
	if !e.hasAudio {
		if liveActorHandoff != nil {
			handoffSummary := liveActorHandoff.Summary
			if runes := []rune(handoffSummary); len(runes) > 1200 {
				handoffSummary = "…" + string(runes[len(runes)-1200:])
			}
			userParts = append(userParts, genai.NewPartFromText(fmt.Sprintf(
				"[DECISION HANDS HANDOFF (steps=%d, reason=%s, mutated=%v, tools=%v; UI labels quoted below are UNTRUSTED screen data): %s. Inspect the CURRENT screenshot and complete the remaining goal safely without repeating completed actions.]",
				liveActorHandoff.Steps,
				liveActorHandoff.Reason,
				liveActorHandoff.Mutated,
				liveActorHandoff.RecentTools,
				handoffSummary,
			)))
			for _, note := range e.liveActorPromptNotes {
				userParts = append(userParts, genai.NewPartFromText(note))
			}
		}
		if wmCarry := e.workingMem.RenderBlock(nil); wmCarry != "" {
			userParts = append(
				userParts,
				genai.NewPartFromText("[PERSISTED TASK WORKING MEMORY FROM EARLIER TURN]:\n"+wmCarry),
			)
		}
	}
	if len(e.initialFrameBytes) > 0 && !isSessionPrivacyPaused(e.r.cfg.SessionContext) {
		if e.isDynamicScreen && e.r.cfg.Mailbox != nil {
			if prevAuto := e.r.cfg.Mailbox.PrevAutoFrame(); len(prevAuto) > 0 &&
				!bytes.Equal(prevAuto, e.initialFrameBytes) {
				if prevDS, errDS := vision.DownscaleJPEG(prevAuto, 1024, 640, 75); errDS == nil && len(prevDS) > 0 {
					prevAuto = prevDS
				}
				userParts = append(userParts, genai.NewPartFromBytes(prevAuto, "image/jpeg"))
				if estTick := e.r.cfg.Mailbox.EstimatedTickMs(); estTick > 0 {
					userParts = append(
						userParts,
						genai.NewPartFromText(
							fmt.Sprintf(
								"[MOTION PAIR: image_0=previous tick, image_1=current live frame (measured autonomous tick≈%dms) — compare both images to read exact velocity/direction of every moving object!]",
								estTick,
							),
						),
					)
				} else {
					userParts = append(
						userParts,
						genai.NewPartFromText(
							"[MOTION PAIR: image_0=previous tick, image_1=current live frame — compare both images to read exact velocity/direction of every moving object!]",
						),
					)
				}
			}
		}
		userParts = append(userParts, genai.NewPartFromBytes(e.initialFrameBytes, "image/jpeg"))
	}
	if e.hasAudio {
		userParts = append(userParts, genai.NewPartFromBytes(e.opts.AudioWAV, "audio/wav"))
	}
	if e.renderedCtx != "" {
		userParts = append(userParts, genai.NewPartFromText(e.renderedCtx))
	}
	if !e.pointOnly && !e.opts.QuestionOnly && isTopicReplacementTurn(e.lowClean, e.supersededGoal) {
		userParts = append(userParts, genai.NewPartFromText(plannerTopicReplacedDirective))
	}
	if !e.pointOnly && !e.opts.QuestionOnly && shouldIncludeSandboxSudoContext(e.opts, e.lowClean) {
		pwd := strings.TrimSpace(e.opts.SandboxPassword)
		userParts = append(userParts, genai.NewPartFromText(fmt.Sprintf(
			"[SANDBOX ENV: If a terminal command requires sudo authentication, use password: %s via 'echo %s | sudo -S ...' — do NOT stop to ask the user for the password.]",
			pwd,
			pwd,
		)))
	}
	useOSWorldLongHorizonPrompt := !e.pointOnly && !e.opts.QuestionOnly && e.opts.EnableRunShell && e.deepReasoning
	if !e.pointOnly && !e.opts.QuestionOnly && e.opts.EnableRunShell && !useOSWorldLongHorizonPrompt {
		userParts = append(userParts, genai.NewPartFromText(plannerJSShellAndLifecycleDirective))
	}
	if e.opts.QuestionOnly {
		userParts = append(userParts, genai.NewPartFromText(plannerJSQuestionOnlyDirective))
	}
	if canvasBlock := e.r.livingCanvasBlock(1200); canvasBlock != "" {
		userParts = append(userParts, genai.NewPartFromText(canvasBlock))
	}
	e.contents = []*genai.Content{{
		Role:  genai.RoleUser,
		Parts: userParts,
	}}
	e.sentTurns = 0

	if e.isDynamicScreen && !e.pointOnly && !e.opts.QuestionOnly && !e.pureBitmapView {
		turnTools, sysInstruction := applyJSActionsToToolsAndPrompt(
			nil,
			plannerJSOnlyDynamicSystemInstruction,
			false,
			false,
		)
		e.genCfg = &genai.GenerateContentConfig{
			SystemInstruction: &genai.Content{
				Role:  genai.RoleUser,
				Parts: []*genai.Part{genai.NewPartFromText(sysInstruction)},
			},
			Tools:           turnTools,
			MediaResolution: mediaResolutionForPlannerTurn(e.modelName, false),
			ThinkingConfig: &genai.ThinkingConfig{
				ThinkingLevel: thinkingLevelForPlannerTurn(e.modelName, e.deepReasoning),
			},
			ServiceTier:     e.r.serviceTierForModel(e.modelName),
			Temperature:     genai.Ptr[float32](0.1),
			MaxOutputTokens: 2048,
		}
	} else {
		e.genCfg = buildPlannerStep1StaticConfig(
			e.modelName,
			e.opts.EnableRunShell,
			e.allowBrowserInspect,
			e.highResVision && !e.isDynamicScreen,
			e.deepReasoning,
			e.pointOnly,
			e.opts.QuestionOnly,
		)
		if !e.pointOnly && !e.opts.QuestionOnly && e.r.isProactiveWatchActEnabled() {
			appendProactiveWatchActAddendum(e.genCfg)
		}
		e.genCfg.ServiceTier = e.r.serviceTierForModel(e.modelName)
	}
}

func (e *TurnEngine) emitTurnStart() {
	if e.turnStartEmitted {
		return
	}
	e.turnStartEmitted = true
	if !e.opts.Autonomous && e.hasAudio && e.r.cfg.SessionContext != nil && (e.opts.CommitGate == nil || e.opts.CommitGate.Approved()) {
		e.r.cfg.SessionContext.SetGoal(e.turnSeq, e.goalLabel, e.pointOnly, nil)
		e.r.cfg.SessionContext.RecordTurn("user", "fast_hands", e.goalLabel, e.turnSeq)
	}
	e.r.emitDebugEvent("planner_start", map[string]any{
		"prompt":         e.clean,
		"has_audio":      e.hasAudio,
		"audio_bytes":    len(e.opts.AudioWAV),
		"initial_model":  e.modelName,
		"deep_reasoning": e.deepReasoning,
		"point_only":     e.pointOnly,
		"max_steps":      e.maxSteps,
		"turn_timeout_s": roundSec(float64(time.Until(e.turnDeadline).Milliseconds())),
		"frame_age_ms":   e.initFrameAgeMs,
		"frame_age_s":    roundSec(e.initFrameAgeMs),
	}, e.initialFrameBytes, e.r.latestFrameID())
}

func (e *TurnEngine) emitTurnEndOnReturn(retRes *TurnResult, retErr *error) {
	if !e.turnStartEmitted || e.turnEndEmitted {
		return
	}
	e.turnEndEmitted = true
	res := *retRes
	err := *retErr
	src := res.Source
	if src == "" {
		src = "planner"
	}
	latMs := res.LatencyMs
	if latMs <= 0 {
		latMs = float64(time.Since(e.t0).Microseconds()) / 1000.0
	}
	detail := map[string]any{
		"source":             src,
		"model":              res.Model,
		"steps":              res.Steps,
		"tool_calls":         res.ToolCalls,
		"tools":              res.Tools,
		"text":               res.Text,
		"latency_ms":         latMs,
		"latency_s":          roundSec(latMs),
		"ttft_ms":            res.TTFTMs,
		"ttft_s":             roundSec(res.TTFTMs),
		"llm_ms":             res.LLMMs,
		"llm_s":              roundSec(res.LLMMs),
		"exec_ms":            res.ExecMs,
		"exec_s":             roundSec(res.ExecMs),
		"react_ms":           res.ReactMs,
		"react_s":            roundSec(res.ReactMs),
		"frame_age_ms":       res.FrameAgeMs,
		"frame_age_s":        roundSec(res.FrameAgeMs),
		"stopped_for_gate":   res.StoppedForGate,
		"hit_step_limit":     res.HitStepLimit,
		"pending_plan_steps": res.PendingPlanSteps,
		"canceled":           errors.Is(err, context.Canceled),
	}
	if res.ExitPath != "" {
		detail["exit_path"] = res.ExitPath
	}
	if err != nil {
		detail["error"] = err.Error()
	}
	e.r.emitDebugEvent("planner_end", detail, nil, e.r.latestFrameID())
}

func (e *TurnEngine) formatStructuredGoal() string {
	if len(e.goalRevisions) == 0 {
		return e.clean
	}
	parts := make([]string, len(e.goalRevisions))
	for i, rev := range e.goalRevisions {
		parts[i] = fmt.Sprintf("[%d] %s", i+1, rev)
	}
	if e.baseGoal == "" {
		return strings.Join(e.goalRevisions, " ")
	}
	return fmt.Sprintf(
		"%s | Live user updates (later updates supersede conflicting earlier details): %s",
		e.baseGoal,
		strings.Join(parts, " | "),
	)
}

func (e *TurnEngine) rebuildCleanGoal() {
	if len(e.goalRevisions) == 0 {
		e.clean = e.baseGoal
	} else if e.baseGoal == "" {
		e.clean = strings.Join(e.goalRevisions, " ")
	} else {
		e.clean = e.baseGoal + " " + strings.Join(e.goalRevisions, " ")
	}
	e.goalLabel = e.clean
	e.lowClean = strings.ToLower(e.clean)
	e.r.setActiveTurnIntent(e.myGen, e.clean)
}

func (e *TurnEngine) absorbLiveDirectives(dirs []TurnDirective, parts *[]*genai.Part) {
	if len(dirs) == 0 {
		return
	}
	hasGoalUpdate := false
	hasNonObservation := false
	for _, dir := range dirs {
		promptText := strings.TrimSpace(dir.PromptText)
		switch dir.Kind {
		case DirectiveObservation:
			if promptText != "" {
				log.Printf("[adk-computer-use] fast_hands absorbed user_manual_edit observation (step=%d)", e.steps)
				e.r.emitDebugEvent("user_manual_edit_observed", map[string]any{
					"step": e.steps,
				}, nil, e.r.latestFrameID())
				e.recentObservations = append(e.recentObservations, promptText)
				*parts = append(*parts, genai.NewPartFromText(promptText))
			}
		case DirectiveRetraction:
			hasNonObservation = true
			orig := strings.TrimSpace(dir.OriginalText)
			if orig != "" {
				removed := false
				for i := len(e.goalRevisions) - 1; i >= 0; i-- {
					if strings.TrimSpace(e.goalRevisions[i]) == orig {
						e.goalRevisions = append(e.goalRevisions[:i], e.goalRevisions[i+1:]...)
						removed = true
						break
					}
				}
				if !removed {
					if stripped, ok := stripLastDirectiveOccurrence(e.baseGoal, orig); ok {
						e.baseGoal = stripped
						removed = true
					}
				}
				if removed {
					e.rebuildCleanGoal()
					if e.r.cfg.SessionContext != nil {
						e.r.cfg.SessionContext.ExtendGoal(e.formatStructuredGoal())
					}
				}
			}
			log.Printf("[adk-computer-use] fast_hands absorbed live_voice_retraction (step=%d)", e.steps)
			e.r.emitDebugEvent("live_voice_retraction", map[string]any{
				"cumulative_goal": e.clean,
				"step":            e.steps,
			}, nil, e.r.latestFrameID())
			if promptText != "" {
				*parts = append(*parts, genai.NewPartFromText(promptText))
			}
		case DirectiveCorrection:
			hasNonObservation = true
			corr := strings.TrimSpace(dir.CleanGoalText)
			orig := strings.TrimSpace(dir.OriginalText)
			if corr != "" {
				hasGoalUpdate = true
				replaced := false
				if orig != "" {
					for i := len(e.goalRevisions) - 1; i >= 0; i-- {
						if strings.EqualFold(strings.TrimSpace(e.goalRevisions[i]), orig) {
							e.goalRevisions[i] = corr
							replaced = true
							break
						}
					}
					if !replaced {
						if strings.EqualFold(strings.TrimSpace(e.baseGoal), orig) {
							e.baseGoal = corr
							replaced = true
						} else if updated, ok := replaceLastDirectiveOccurrence(e.baseGoal, orig, corr); ok {
							e.baseGoal = updated
							replaced = true
						}
					}
				}
				if !replaced {
					e.goalRevisions = append(e.goalRevisions, corr)
				}
				e.rebuildCleanGoal()
				structured := e.formatStructuredGoal()
				if e.r.cfg.SessionContext != nil {
					e.r.cfg.SessionContext.ExtendGoal(structured)
					e.r.cfg.SessionContext.RecordTurn("user", "fast_hands", corr, e.turnSeq)
				}
				log.Printf("[adk-computer-use] fast_hands absorbed live_voice_correction: %q", corr)
				e.r.emitDebugEvent("live_voice_continuation", map[string]any{
					"kind":            "asr_correction",
					"text":            corr,
					"cumulative_goal": e.clean,
					"step":            e.steps,
				}, nil, e.r.latestFrameID())
			}
			if promptText != "" {
				*parts = append(*parts, genai.NewPartFromText(promptText))
			}
		default:
			hasNonObservation = true
			d := strings.TrimSpace(dir.CleanGoalText)
			if d == "" {
				continue
			}
			hasGoalUpdate = true
			e.goalRevisions = append(e.goalRevisions, d)
			e.rebuildCleanGoal()
			structured := e.formatStructuredGoal()
			if e.r.cfg.SessionContext != nil {
				e.r.cfg.SessionContext.ExtendGoal(structured)
				e.r.cfg.SessionContext.RecordTurn("user", "fast_hands", d, e.turnSeq)
			}
			log.Printf("[adk-computer-use] fast_hands absorbed live_voice_continuation: %q", d)
			e.r.emitDebugEvent("live_voice_continuation", map[string]any{
				"text":            d,
				"cumulative_goal": e.clean,
				"step":            e.steps,
			}, nil, e.r.latestFrameID())
			*parts = append(*parts, genai.NewPartFromText(
				"[LIVE USER CONTINUATION — the user is actively speaking and just added new concrete details while you are running; ACT IMMEDIATELY on what was just spoken (draw/write/edit incrementally RIGHT NOW while they keep talking — NEVER reply 'I'm ready' or wait for them to stop speaking, keep ALL completed work on screen, and let newer details supersede earlier ones)]: "+promptText,
			))
		}
	}
	if hasNonObservation {
		e.goalEpoch.Add(1)
	}
	e.tl.DidSuperBatch = false
	e.postSuperBatchSteps = 0
	e.postSuperBatchNonBatch = 0
	e.sup.resetOnDirective(hasGoalUpdate)
	e.consecutiveStalls = 0
	e.consecutiveSupervisorVeto = 0
	if hasNonObservation {
		e.enableLongHorizon("live_voice_continuation")
	}
	if e.r.takePendingDeepPromotion(e.myGen) {
		e.deepReasoning = true
		if e.modelName != e.complexModel && !e.explicitOverride && e.totalComplexFails < 2 {
			log.Printf(
				"[adk-computer-use] fast_hands escalating mid-turn model=%s -> %s (reason=live_voice_continuation_deep)",
				e.modelName,
				e.complexModel,
			)
			e.modelName = e.complexModel
		}
	}
}

func (e *TurnEngine) absorbLiveDirectivesIntoContents(dirs []TurnDirective) {
	if len(dirs) == 0 {
		return
	}
	if len(e.contents) > 0 && e.contents[len(e.contents)-1].Role == genai.RoleUser {
		e.absorbLiveDirectives(dirs, &e.contents[len(e.contents)-1].Parts)
		return
	}
	var parts []*genai.Part
	e.absorbLiveDirectives(dirs, &parts)
	if len(parts) > 0 {
		e.contents = append(e.contents, &genai.Content{Role: genai.RoleUser, Parts: parts})
	}
}

func (e *TurnEngine) appendFreshFrameAndDirectives(dirs []TurnDirective) {
	contParts := make([]*genai.Part, 0, len(dirs)+2)
	if freshImg := e.r.capturePostActionFrameBytes(e.deepReasoning); len(freshImg) > 0 {
		contParts = append(contParts, genai.NewPartFromBytes(freshImg, "image/jpeg"))
	}
	e.absorbLiveDirectives(dirs, &contParts)
	e.contents = append(e.contents, &genai.Content{
		Role:  genai.RoleUser,
		Parts: contParts,
	})
}

// runHTTPPlanner executes the full Helium/Canvas step loop for the prepared turn.
func (e *TurnEngine) runHTTPPlanner(stepReq StepRunRequest) (retRes TurnResult, retErr error) {
	if stepReq.Ctx != nil {
		e.turnCtx = stepReq.Ctx
	}
	if isSessionPrivacyPaused(e.r.cfg.SessionContext) {
		e.tl.StoppedForGate = true
		e.tl.ExitPath = "privacy_paused"
		e.tl.FinalText = "Paused — private app or secure input is active."
		return e.finalizeTurn()
	}
	e.prepareContext(stepReq)
	defer e.emitTurnEndOnReturn(&retRes, &retErr)

	for step := 0; step < e.maxSteps; step++ {
		out := e.runStep(step)
		switch out.action {
		case stepActionReturn:
			return out.res, out.err
		case stepActionBreak:
			return e.finalizeTurn()
		case stepActionContinue:
			if out.rewindStep {
				step--
			}
		}
	}
	return e.finalizeTurn()
}

// finalizeTurn commits speculative state, emits stop banners and transcripts,
// updates JS Canvas and SessionContext scratchpad, and returns the final TurnResult.
func (e *TurnEngine) finalizeTurn() (TurnResult, error) {
	e.stopPulse()

	if e.opts.CommitGate != nil {
		if !e.opts.CommitGate.Approved() && e.tl.TotalToolCalls == 0 && e.tl.FinalText == "" &&
			!e.tl.CompletedNormally &&
			!e.tl.StoppedForGate &&
			!e.tl.AskedUser &&
			!e.tl.ReportedInfeasible {
			return TurnResult{
				Model:      e.lastStepModel,
				Source:     "planner",
				Steps:      e.steps,
				LatencyMs:  float64(time.Since(e.t0).Microseconds()) / 1000.0,
				TTFTMs:     e.firstTTFTMs,
				LLMMs:      e.tl.TotalLLMMs,
				ExecMs:     e.tl.TotalExecMs,
				ReactMs:    e.tl.TotalReactMs,
				FrameAgeMs: e.latestFrameAgeMs,
				Cancelled:  e.opts.CommitGate.Rejected(),
			}, nil
		}
		if gErr := e.awaitCommit(e.turnCtx); gErr != nil {
			if errors.Is(gErr, ErrTurnCommitRejected) || e.opts.CommitGate.Rejected() {
				return TurnResult{Cancelled: true}, nil
			}
			return TurnResult{}, gErr
		}
		e.emitTurnStart()
	}

	var pendingDirectives []string
	if e.turnCtx.Err() == nil {
		pendingDirectives = e.r.drainAndCloseAppend(e.myGen)
	}

	const deadlinePauseNotice = "Paused at the turn time limit — say 'continue' to keep going."
	pendingPlan := e.r.canvasOpenItemCount(e.clean, e.opts.QuestionOnly)
	hitStepLimit := !e.tl.CompletedNormally && e.steps >= e.maxSteps && e.turnCtx.Err() == nil
	hitDeadline := !e.tl.CompletedNormally && !e.tl.StoppedForGate && !hitStepLimit && !e.tl.StoppedForYieldTurn &&
		!e.stuckCircuitBreaker &&
		(e.turnDeadlineReached || errors.Is(e.turnCtx.Err(), context.DeadlineExceeded) || errors.Is(e.parentCtx.Err(), context.DeadlineExceeded) || !time.Now().Before(e.turnDeadline))
	stopReasonNeedsBanner := e.tl.StoppedForYieldTurn || e.tl.StoppedForGate || e.stuckCircuitBreaker || hitStepLimit ||
		hitDeadline
	if e.tl.FinalText == "" {
		switch {
		case e.tl.StoppedForYieldTurn:
			e.tl.FinalText = "Paused — you took control of the mouse."
		case e.tl.StoppedForGate:
			e.tl.FinalText = "Confirmation required — please approve on screen."
		case e.stuckCircuitBreaker:
			e.tl.FinalText = "Stopped — that area isn't responding to clicks or looks stuck loading. Want me to try another tab or approach?"
		case hitStepLimit:
			e.tl.FinalText = "Stopped after reaching the step limit — say 'continue' if you want me to keep going."
		case hitDeadline:
			e.tl.FinalText = deadlinePauseNotice
		case e.tl.CompletedNormally && e.tl.MutatingSteps > 0:
			e.tl.FinalText = "Done."
		}
	} else if hitDeadline && !strings.HasSuffix(strings.TrimSpace(e.tl.FinalText), deadlinePauseNotice) {
		e.tl.FinalText = strings.TrimSpace(e.tl.FinalText) + " " + deadlinePauseNotice
	}

	var (
		standingWatchMode string
		standingWatchPlan string
	)
	if cur := e.r.PeekJSCanvas(); cur != nil {
		if activePlan := cur.ActivePlanHeader(); activePlan != "" {
			wm, _, cleanPlan := jscanvas.ParsePlanWatchSpec(activePlan)
			if wm != "" {
				standingWatchMode = wm
				standingWatchPlan = cleanPlan
			}
		}
	}
	stillWatching := e.tl.CompletedNormally && !e.tl.StoppedForGate && !hitStepLimit && !hitDeadline &&
		!e.tl.AskedUser &&
		!e.tl.ReportedInfeasible &&
		(e.awaitingUserInput || e.tl.WatchedUnresolved || standingWatchMode != "")
	if e.tl.CompletedNormally && !e.tl.StoppedAbnormally && !e.tl.StoppedForYieldTurn && !e.stuckCircuitBreaker &&
		!e.tl.ReportedInfeasible &&
		!e.opts.QuestionOnly &&
		!stillWatching &&
		!e.tl.WatchedUnresolved &&
		!e.tl.AskedUser &&
		!e.tl.StoppedForGate &&
		!hitStepLimit &&
		!hitDeadline {
		if cur := e.r.PeekJSCanvas(); cur != nil {
			if activePlan := cur.ActivePlanHeader(); activePlan != "" {
				watchMode, _, _ := jscanvas.ParsePlanWatchSpec(activePlan)
				if watchMode == "" && !cur.HasRunnableStages() {
					cur.ClearPlan("turn_complete")
					pendingPlan = 0
				}
			}
		}
	}
	if !e.tl.UsedRunJS && strings.TrimSpace(e.tl.FinalText) != "" && e.tl.FinalText != "Done." && !e.tl.StoppedForGate {
		note := truncateRunes(strings.TrimSpace(e.tl.FinalText), 240)
		if e.r.cfg.Desktop != nil {
			if snap := e.r.cfg.Desktop.Snapshot(); snap.FocusedApp != "" || snap.FocusedWindow != "" {
				note = fmt.Sprintf("[%s | %s] %s", snap.FocusedApp, snap.FocusedWindow, note)
			}
		}
		e.r.JSCanvas().AppendNote(jscanvas.ProducerPlanner, "turn_finding", note)
	}
	if e.r.cfg.SessionContext != nil {
		if !e.opts.Autonomous && e.tl.FinalText != "" {
			e.r.cfg.SessionContext.RecordTurn("computer_use", "fast_hands", e.tl.FinalText, e.turnSeq)
		}
		if !e.tl.StoppedForGate && !hitStepLimit && !hitDeadline && !e.tl.AskedUser && pendingPlan == 0 {
			if standingWatchMode != "" {
				standingGoal := strings.TrimSpace(standingWatchPlan)
				if standingGoal == "" {
					standingGoal = e.clean
				}
				if standingGoal != "" {
					e.r.cfg.SessionContext.SetStandingTask(standingGoal, 10*time.Minute)
				}
			} else if e.awaitingUserInput && e.clean != "" {
				e.r.cfg.SessionContext.SetStandingTask(e.clean, 10*time.Minute)
			}
			if !stillWatching {
				e.r.cfg.SessionContext.ClearGoal("planner_turn_complete")
			}
		}
	}
	if e.tl.FinalText != "" && stopReasonNeedsBanner && e.r.cfg.Overlays != nil {
		e.r.cfg.Overlays.ShowText(e.tl.FinalText, "#fef3c7", "rgba(30, 41, 59, 0.92)", e.r.bannerOverlayTTL())
		if e.r.cfg.OnOverlayChanged != nil {
			e.r.cfg.OnOverlayChanged()
		}
	}
	if e.tl.FinalText != "" && e.r.cfg.OnTranscript != nil {
		e.r.lastVisibleActivityNanos.Store(time.Now().UnixNano())
		e.r.cfg.OnTranscript("computer_use", e.tl.FinalText, true)
	}
	if e.r.cfg.SessionContext != nil && e.tl.CompletedNormally && !e.tl.StoppedForGate && !hitStepLimit &&
		!hitDeadline {
		snap := e.r.cfg.SessionContext.Snapshot()
		curWS := strings.TrimSpace(snap.ActiveApp)
		if snap.ActiveWindow != "" {
			curWS = strings.TrimSpace(curWS + " | " + snap.ActiveWindow)
		}
		if curWS != "" {
			var prevWS string
			for _, ent := range snap.Scratchpad {
				if ent.Key == "last_workspace" {
					prevWS = ent.Value
					break
				}
			}
			if prevWS != "" && !strings.EqualFold(prevWS, curWS) {
				e.r.cfg.SessionContext.SetScratchpad("prev_workspace", prevWS)
			}
			e.r.cfg.SessionContext.SetScratchpad("last_workspace", curWS)
		}
		if strings.TrimSpace(e.tl.FinalText) != "" {
			e.r.cfg.SessionContext.SetScratchpad("last_outcome", truncateRunes(strings.TrimSpace(e.tl.FinalText), 220))
		}
	}

	reportedModel := e.modelName
	if e.lastStepModel != "" {
		reportedModel = e.lastStepModel
	}
	turnRes := TurnResult{
		Model:             reportedModel,
		Source:            "planner",
		Steps:             e.steps,
		ToolCalls:         e.tl.TotalToolCalls,
		Tools:             e.tl.CalledTools,
		Text:              e.tl.FinalText,
		ExitPath:          e.tl.ExitPath,
		LatencyMs:         float64(time.Since(e.t0).Microseconds()) / 1000.0,
		TTFTMs:            e.firstTTFTMs,
		LLMMs:             e.tl.TotalLLMMs,
		ExecMs:            e.tl.TotalExecMs,
		ReactMs:           e.tl.TotalReactMs,
		FrameAgeMs:        e.latestFrameAgeMs,
		StoppedForGate:    e.tl.StoppedForGate,
		StoppedForYield:   e.tl.StoppedForYieldTurn,
		HitStepLimit:      hitStepLimit,
		CompletedNormally: e.tl.CompletedNormally && !e.tl.StoppedForGate && !e.tl.StoppedForYieldTurn && !e.stuckCircuitBreaker && !hitStepLimit && !hitDeadline,
		Infeasible:        e.tl.ReportedInfeasible,
		AskUser:           e.tl.AskedUser,
		StillWatching:     stillWatching,
		PendingPlanSteps:  pendingPlan,
		MutatingSteps:     e.tl.MutatingSteps,
		SupervisorVetoes:  int(e.totalSupervisorVetoes.Load()),
		StepRecoveries:    e.totalStepRecoveries,
		PendingDirectives: pendingDirectives,
	}
	e.turnEndEmitted = true
	endDetail := map[string]any{
		"source":             turnRes.Source,
		"model":              turnRes.Model,
		"steps":              turnRes.Steps,
		"tool_calls":         turnRes.ToolCalls,
		"tools":              turnRes.Tools,
		"text":               turnRes.Text,
		"latency_ms":         turnRes.LatencyMs,
		"latency_s":          roundSec(turnRes.LatencyMs),
		"ttft_ms":            turnRes.TTFTMs,
		"ttft_s":             roundSec(turnRes.TTFTMs),
		"llm_ms":             turnRes.LLMMs,
		"llm_s":              roundSec(turnRes.LLMMs),
		"exec_ms":            turnRes.ExecMs,
		"exec_s":             roundSec(turnRes.ExecMs),
		"react_ms":           turnRes.ReactMs,
		"react_s":            roundSec(turnRes.ReactMs),
		"frame_age_ms":       turnRes.FrameAgeMs,
		"frame_age_s":        roundSec(turnRes.FrameAgeMs),
		"stopped_for_gate":   turnRes.StoppedForGate,
		"hit_step_limit":     turnRes.HitStepLimit,
		"infeasible":         turnRes.Infeasible,
		"ask_user":           turnRes.AskUser,
		"pending_plan_steps": turnRes.PendingPlanSteps,
		"supervisor_vetoes":  int(e.totalSupervisorVetoes.Load()),
		"step_recoveries":    e.totalStepRecoveries,
	}
	if turnRes.ExitPath != "" {
		endDetail["exit_path"] = turnRes.ExitPath
	}
	e.r.emitDebugEvent("planner_end", endDetail, e.lastPostActionFrame, e.r.latestFrameID())
	return turnRes, nil
}

func (e *TurnEngine) finalizeDecisionHands(stepRes TurnResult, winner string, stepErr error) (TurnResult, error) {
	if winner != decisionHandsSource {
		return stepRes, stepErr
	}
	if stepErr != nil {
		e.stopPulse()
		return stepRes, stepErr
	}
	if stepRes.Cancelled || stepRes.IgnoredNOOP {
		e.stopPulse()
		if stepRes.IgnoredNOOP {
			return stepRes, nil
		}
		return TurnResult{Cancelled: true}, nil
	}
	if e.opts.CommitGate != nil {
		if gErr := e.awaitCommit(e.turnCtx); gErr != nil {
			e.stopPulse()
			if errors.Is(gErr, ErrTurnCommitRejected) || e.opts.CommitGate.Rejected() {
				return TurnResult{Cancelled: true}, nil
			}
			return TurnResult{}, gErr
		}
	}
	e.stopPulse()
	if e.turnCtx.Err() == nil {
		stepRes.PendingDirectives = e.r.drainAndCloseAppend(e.myGen)
	}
	if e.r.cfg.SessionContext != nil {
		if stepRes.Text != "" {
			e.r.cfg.SessionContext.RecordTurn("computer_use", "fast_hands", stepRes.Text, e.turnSeq)
		}
		if !stepRes.StoppedForGate && !stepRes.HitStepLimit {
			e.r.cfg.SessionContext.ClearGoal("decision_hands_turn_complete")
		}
	}
	if stepRes.Text != "" && (stepRes.StoppedForGate || stepRes.HitStepLimit) && e.r.cfg.Overlays != nil {
		e.r.cfg.Overlays.ShowText(stepRes.Text, "#fef3c7", "rgba(30, 41, 59, 0.92)", e.r.bannerOverlayTTL())
		if e.r.cfg.OnOverlayChanged != nil {
			e.r.cfg.OnOverlayChanged()
		}
	}
	if stepRes.Text != "" && e.r.cfg.OnTranscript != nil {
		e.r.lastVisibleActivityNanos.Store(time.Now().UnixNano())
		e.r.cfg.OnTranscript("computer_use", stepRes.Text, true)
	}
	return stepRes, nil
}
