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
	"log"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/google/adk-recipes/core/go/computer-use/internal/actions"
	"github.com/google/adk-recipes/core/go/computer-use/internal/decisions/clickdriver"
	"github.com/google/adk-recipes/core/go/computer-use/internal/jscanvas"
	"github.com/google/adk-recipes/core/go/computer-use/internal/live"
)

const maxTurnFollowUps = 4

var (
	errTurnAborted       = errors.New("turn aborted")
	errTurnSuperseded    = errors.New("turn superseded")
	errHostSafetyStopped = errors.New("host safety stopped")
)

type interruptScope int

const (
	scopePreserveConfirms interruptScope = iota
	scopeCancelStop
	scopeDropConfirms
	scopeStopAll
)

// interrupt cancels active turns, planner streams, safety review gates, and
// executor actions according to scope.
func (h *Hub) interrupt(reason string, scope interruptScope) {
	if h == nil {
		return
	}
	clearedSoftYield := h.clearSoftYieldHold()
	switch scope {
	case scopePreserveConfirms:
		if h.controller != nil {
			h.controller.CancelAll(reason)
		}
		if h.executor != nil {
			h.executor.Cancel(reason, actions.PreservePendingConfirms)
		}
		h.CancelActive(reason)
		if h.planner != nil {
			h.planner.Cancel()
		}
		h.cancelShortcutCanvas(reason)
	case scopeCancelStop:
		h.sttShadowGen.Add(1)
		if h.controller != nil {
			h.controller.CancelAll(reason)
		}
		if h.executor != nil {
			h.executor.Cancel(reason, actions.PreservePendingConfirms)
		}
		h.CancelActive(reason)
		if h.planner != nil {
			h.planner.Cancel()
		}
		h.cancelShortcutCanvas(reason)
	case scopeDropConfirms:
		if h.controller != nil {
			h.controller.CancelAll(reason)
		}
		if h.executor != nil {
			h.executor.Cancel(reason, actions.DropPendingConfirms)
		}
		h.CancelActive(reason)
		if h.planner != nil {
			h.planner.Cancel()
		}
		h.cancelShortcutCanvas(reason)
	case scopeStopAll:
		h.stopEpoch.Add(1)
		h.sttShadowGen.Add(1)
		h.resetDirectVoiceVAD()
		h.resetDirectAudioVAD()
		h.resetWakeWindow()
		h.resetCanvasStageWatcher()
		if h.controller != nil {
			h.controller.CancelAll(reason)
		}
		h.CancelActive(reason)
		if h.planner != nil {
			h.planner.Cancel()
			h.distillSessionMemory()
			h.planner.ResetHistory()
		}
		h.cancelShortcutCanvas(reason)
		h.resetSessionContext()
		h.desktop.Reset()
		h.setAXControlsUpdatedAt(time.Time{})
		h.utteranceGate.Reset()
		h.desiredMuted.Store(true)
		h.clearPreConnectAudio()
		if h.executor != nil {
			h.executor.Cancel(reason, actions.DropPendingConfirms)
		}
		h.StopSession(reason)
		h.overlays.Clear(nil, false)
		h.broadcastOverlays()
	}
	if clearedSoftYield && scope != scopeStopAll {
		h.broadcastState()
	}
}

// cancelActivePlannerTurn preempts any active/speculative Planner turn without
// canceling queued or in-flight Tier-0 fastpath executor actions.
func (h *Hub) cancelActivePlannerTurn(reason string) {
	if h == nil {
		return
	}
	h.CancelActive(reason)
	if h.planner != nil && h.fastHandsActive.Load() > 0 {
		h.planner.Cancel()
	}
}

type turnOrigin int

const (
	originUserFastHands turnOrigin = iota
	originUserDirectVoice
	originRunCommand
	originExternalWorkflow
	originDirectAudio
	originProactive
	originShadowRelaunch
)

func (o turnOrigin) String() string {
	switch o {
	case originUserFastHands:
		return "user_fast_hands"
	case originUserDirectVoice:
		return "user_direct_voice"
	case originRunCommand:
		return "run_command"
	case originExternalWorkflow:
		return "external_workflow"
	case originDirectAudio:
		return "direct_audio"
	case originProactive:
		return "proactive"
	case originShadowRelaunch:
		return "shadow_relaunch"
	default:
		return "unknown"
	}
}

func (o turnOrigin) isUserInitiated() bool {
	return o != originProactive
}

func (o turnOrigin) isSync() bool {
	return o == originUserDirectVoice || o == originRunCommand || o == originExternalWorkflow
}

func (o turnOrigin) requiresHostAndText() bool {
	return o == originRunCommand || o == originExternalWorkflow
}

func (o turnOrigin) clearsSafetyStopped() bool {
	return o == originRunCommand || o == originExternalWorkflow
}

func (o turnOrigin) autoResumesYielded() bool {
	switch o {
	case originUserFastHands, originUserDirectVoice, originRunCommand, originExternalWorkflow, originDirectAudio:
		return true
	default:
		return false
	}
}

func (o turnOrigin) broadcastsUserTranscript() bool {
	switch o {
	case originUserFastHands, originUserDirectVoice, originRunCommand, originExternalWorkflow:
		return true
	default:
		return false
	}
}

func (o turnOrigin) setsFunnelGoal() bool {
	switch o {
	case originUserFastHands, originUserDirectVoice, originRunCommand, originExternalWorkflow:
		return true
	default:
		return false
	}
}

func (o turnOrigin) auditEventKind() string {
	switch o {
	case originRunCommand:
		return "api_run"
	case originExternalWorkflow:
		return "workflow_run"
	default:
		return "fast_hands"
	}
}

type turnSpec struct {
	Origin              turnOrigin
	Host                *hostConn
	Text                string
	IntentText          string
	TurnSeq             uint64
	IngressSeq          uint64
	StartStopEpoch      uint64
	Source              string
	PointOnly           bool
	DeepReasoning       bool
	DeepScore           float64
	QuestionOnly        bool
	DryRun              bool
	AudioWAV            []byte
	AudioDurationMs     float64
	AudioPeakRMS        float64
	PrecomputedDecision *clickdriver.ClickPrediction
	PrecomputedDOMHash  string
	CanvasOp            *jscanvas.DecisionCanvasOp
	InitialFrameFresh   bool
	SkipCancelPrior     bool
	ExistingLease       *TurnLease
	ExistingCtx         context.Context
	Timeout             time.Duration
	FollowUpDepth       int

	// Optional speculative Step-0 options so live.TurnOptions is assembled in one place.
	CommitGate               *live.TurnCommitGate
	Inbox                    *live.TurnInbox
	OnSpeculativeActionReady func()
	SkipDecisionGate         bool
}

type turnRun struct {
	hub            *Hub
	spec           turnSpec
	host           *hostConn
	parentCtx      context.Context
	startStopEpoch uint64
	turnSeq        uint64
	pointOnly      bool
	deepReasoning  bool
	deepScore      float64
	questionOnly   bool
	startSess      *live.Session
	funnel         *live.ReactiveFunnel
	lease          TurnLease
	ctx            context.Context
	opts           live.TurnOptions
	releaseOnce    sync.Once

	cleanMu sync.RWMutex
	clean   string
}

func (tr *turnRun) cleanText() string {
	tr.cleanMu.RLock()
	s := tr.clean
	tr.cleanMu.RUnlock()
	return s
}

func (tr *turnRun) setCleanText(s string) {
	tr.cleanMu.Lock()
	tr.clean = s
	tr.cleanMu.Unlock()
}

func (tr *turnRun) runText() string {
	if tr.spec.Origin == originDirectAudio {
		return ""
	}
	if tr.spec.Origin.requiresHostAndText() {
		return tr.cleanText()
	}
	return tr.spec.Text
}

func (tr *turnRun) release() {
	if tr == nil || tr.hub == nil {
		return
	}
	tr.releaseOnce.Do(func() {
		tr.hub.releaseFastHandsLease(tr.lease)
	})
}

func (tr *turnRun) refreshInitialFrame() {
	if tr == nil || tr.hub == nil {
		return
	}
	if tr.spec.Origin == originProactive {
		return
	}
	if tr.spec.InitialFrameFresh {
		tr.opts.SkipInitialFrameRefresh = true
		return
	}
	if pred := tr.spec.PrecomputedDecision; pred != nil &&
		(pred.Strategy == clickdriver.BitmapStrategy32x20 || pred.Action == "scroll_down" || pred.Action == "scroll_up") &&
		tr.hub.mailbox != nil && tr.hub.mailbox.Latest() != nil {
		tr.opts.SkipInitialFrameRefresh = true
		return
	}
	tr.opts.SkipInitialFrameRefresh = tr.hub.ensureFreshFrameForTurn(tr.ctx)
}

func (h *Hub) buildTurnOptions(
	hc *hostConn,
	spec turnSpec,
	pointOnly bool,
	frameFresh bool,
	onAudioTranscript func(string),
) live.TurnOptions {
	isOSWorld, sandboxPwd, hostMaxSteps := h.hostTurnContext(hc)
	supportsRunShell := h.hostSupportsRunShell(hc)
	browserIns, episodeID := h.hostBrowserInspectorAndEpisode(hc)

	var axFrameID int64
	if spec.CommitGate == nil &&
		(spec.Origin == originUserFastHands || spec.Origin == originProactive || spec.Origin == originShadowRelaunch) {
		axFrameID = h.lastAXRoutedFrameID.Swap(0)
	}

	return live.TurnOptions{
		PointOnly:                   pointOnly,
		DisablePointOnlyAutoDetect:  isOSWorld,
		DeepReasoning:               spec.DeepReasoning,
		DeepScore:                   spec.DeepScore,
		QuestionOnly:                spec.QuestionOnly,
		Autonomous:                  !spec.Origin.isUserInitiated(),
		AudioWAV:                    spec.AudioWAV,
		OnAudioTranscript:           onAudioTranscript,
		AXDecisionsEvaluatedFrameID: axFrameID,
		SandboxPassword:             sandboxPwd,
		HostMaxSteps:                hostMaxSteps,
		EnableRunShell:              supportsRunShell,
		BrowserInspector:            browserIns,
		EpisodeID:                   episodeID,
		PrecomputedDecision:         spec.PrecomputedDecision,
		PrecomputedDOMHash:          spec.PrecomputedDOMHash,
		CanvasOp:                    spec.CanvasOp,
		CommitGate:                  spec.CommitGate,
		Inbox:                       spec.Inbox,
		OnSpeculativeActionReady:    spec.OnSpeculativeActionReady,
		SkipDecisionGate:            spec.SkipDecisionGate,
		SkipInitialFrameRefresh:     frameFresh,
	}
}

func (h *Hub) beginTurn(ctx context.Context, spec turnSpec) (*turnRun, error) {
	releaseExistingOnErr := func() {
		if spec.ExistingLease != nil {
			h.releaseFastHandsLease(*spec.ExistingLease)
		}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if spec.DryRun {
		ctx = actions.WithDryRun(ctx)
	}

	clean := strings.TrimSpace(spec.Text)
	if spec.Origin.requiresHostAndText() && clean == "" {
		releaseExistingOnErr()
		return nil, errors.New("text is required")
	}
	if spec.Origin == originDirectAudio && len(spec.AudioWAV) == 0 {
		releaseExistingOnErr()
		return nil, errors.New("audio is required")
	}

	hc := spec.Host
	if hc == nil {
		h.mu.RLock()
		hc = h.host
		h.mu.RUnlock()
	} else if h.isStaleHost(hc) {
		releaseExistingOnErr()
		return nil, errTurnAborted
	}
	if spec.Origin.requiresHostAndText() && hc == nil {
		releaseExistingOnErr()
		return nil, ErrNoHostConnected
	}
	if h.planner == nil {
		releaseExistingOnErr()
		return nil, errors.New("planner unavailable")
	}
	h.clearIdleDemoBaseline()

	startStopEpoch := spec.StartStopEpoch
	if startStopEpoch > 0 && h.stopEpoch.Load() != startStopEpoch {
		releaseExistingOnErr()
		return nil, errTurnAborted
	}
	if startStopEpoch == 0 {
		startStopEpoch = h.stopEpoch.Load()
	}

	switch spec.Origin {
	case originRunCommand:
		h.interrupt("api_run", scopeDropConfirms)
		h.sttShadowGen.Add(1)
	case originExternalWorkflow:
		h.interrupt("workflow_run", scopeDropConfirms)
		h.sttShadowGen.Add(1)
	}
	if spec.Origin.clearsSafetyStopped() {
		h.clearHostSafetyStopped()
	}

	initStopped := h.isHostSafetyStopped()
	isMidFlightStop := func() bool { return !initStopped && h.isHostSafetyStopped() }

	if spec.Origin.autoResumesYielded() && spec.FollowUpDepth == 0 {
		h.maybeAutoResumeYieldedHost()
	}
	if h.stopEpoch.Load() != startStopEpoch || isMidFlightStop() {
		releaseExistingOnErr()
		return nil, errHostSafetyStopped
	}

	isOSWorld, _, _ := h.hostTurnContext(hc)
	if isOSWorld {
		h.sessionHadOSWorldHost.Store(true)
	}
	pointOnly := spec.PointOnly
	if spec.FollowUpDepth == 0 && !isOSWorld && !pointOnly && clean != "" &&
		(spec.Origin == originUserFastHands || spec.Origin == originUserDirectVoice || spec.Origin == originRunCommand || spec.Origin == originExternalWorkflow) &&
		live.IsPointOnlyIntent(clean) {
		pointOnly = true
	}

	h.mu.RLock()
	startSess := h.session
	h.mu.RUnlock()

	turnSeq := spec.TurnSeq
	if turnSeq == 0 && startSess != nil && spec.Origin != originProactive && spec.Origin != originDirectAudio {
		turnSeq = startSess.TurnSeq()
	}
	var fnl *live.ReactiveFunnel
	if startSess != nil {
		fnl = startSess.Funnel()
	}

	var (
		lease   TurnLease
		turnCtx context.Context
	)
	if spec.ExistingLease != nil {
		lease = *spec.ExistingLease
		turnCtx = spec.ExistingCtx
		if turnCtx == nil {
			turnCtx = ctx
		}
	} else {
		parentCtx := ctx
		timeout := spec.Timeout
		if !spec.Origin.isSync() {
			parentCtx = context.Background()
			if spec.DryRun {
				parentCtx = actions.WithDryRun(parentCtx)
			}
			if timeout == 0 {
				timeout = h.fastHandsTurnTimeout()
			}
		}
		cancelPrior := !spec.SkipCancelPrior
		var ok bool
		lease, turnCtx, ok = h.TryBeginTurnForIngress(
			turnSeq,
			spec.IngressSeq,
			clean,
			parentCtx,
			timeout,
			cancelPrior,
			nil,
		)
		if !ok {
			return nil, errTurnSuperseded
		}
	}

	if hc != nil {
		turnCtx = withHostBinding(turnCtx, hc)
	}

	lease.Inbox().SetAcceptsAppend(!pointOnly && !spec.QuestionOnly && spec.Origin.isUserInitiated())

	if h.stopEpoch.Load() != startStopEpoch || isMidFlightStop() {
		h.releaseFastHandsLease(lease)
		return nil, errHostSafetyStopped
	}

	if !spec.SkipCancelPrior && spec.ExistingLease == nil && !spec.Origin.requiresHostAndText() &&
		spec.Origin != originProactive {
		h.planner.Cancel()
	}
	if (spec.Origin == originUserFastHands || spec.Origin == originUserDirectVoice) && spec.Source != "voice_live" &&
		spec.FollowUpDepth == 0 {
		h.sttShadowGen.Add(1)
	}

	h.ensureRecorder()

	intentText := strings.TrimSpace(spec.IntentText)
	if intentText == "" {
		intentText = clean
	}
	if spec.Origin.isUserInitiated() && spec.Origin != originDirectAudio && intentText != "" {
		h.setUserIntent(intentText)
	}
	if !spec.Origin.isUserInitiated() || isOSWorld {
		// Planner records screen-derived directives and sandbox tasks as "user"
		// turns, possibly after a stop has reset the OSWorld latch.
		h.sessionCtx.ExcludeFromMemory(clean)
	}
	if spec.Origin == originUserDirectVoice && spec.FollowUpDepth == 0 && h.sessionCtx != nil && clean != "" {
		h.sessionCtx.RecordTurn("user", spec.Source, clean, turnSeq)
	}
	if spec.Origin.broadcastsUserTranscript() && spec.FollowUpDepth == 0 {
		txText := spec.Text
		if spec.Origin.requiresHostAndText() {
			txText = clean
		}
		if strings.TrimSpace(txText) != "" {
			h.broadcastAll(map[string]any{
				"type":  "transcript",
				"role":  "user",
				"text":  txText,
				"final": true,
			})
		}
	}

	h.mu.Lock()
	h.mode = "acting"
	h.mu.Unlock()
	if fnl != nil {
		if spec.Origin.setsFunnelGoal() && spec.FollowUpDepth == 0 {
			fnl.SetGoal(turnSeq, clean, pointOnly)
		}
		fnl.SetToolRunning(true)
	}
	h.broadcastStateWithThinking(true)

	tr := &turnRun{
		hub:            h,
		spec:           spec,
		host:           hc,
		parentCtx:      ctx,
		startStopEpoch: startStopEpoch,
		turnSeq:        turnSeq,
		pointOnly:      pointOnly,
		deepReasoning:  spec.DeepReasoning,
		deepScore:      spec.DeepScore,
		questionOnly:   spec.QuestionOnly,
		startSess:      startSess,
		funnel:         fnl,
		lease:          lease,
		ctx:            turnCtx,
		clean:          clean,
	}

	var onAudioTranscript func(string)
	if spec.Origin == originDirectAudio {
		onAudioTranscript = func(heard string) {
			trimmed := strings.TrimSpace(heard)
			if trimmed == "" {
				return
			}
			tr.setCleanText(trimmed)
			h.setUserIntent(trimmed)
			h.broadcastAll(map[string]any{
				"type":  "transcript",
				"role":  "user",
				"text":  trimmed,
				"final": true,
			})
		}
	}

	spec.Inbox = lease.Inbox()
	tr.opts = h.buildTurnOptions(hc, spec, pointOnly, spec.InitialFrameFresh, onAudioTranscript)
	if spec.Origin.isSync() {
		tr.refreshInitialFrame()
	}
	return tr, nil
}

func (tr *turnRun) runSync() (live.TurnResult, error) {
	res, err := tr.hub.planner.RunTurnWithOptions(tr.ctx, tr.runText(), tr.opts)
	return tr.finish(res, err), err
}

func (tr *turnRun) launchAsync() {
	go func() {
		h := tr.hub
		if tr.spec.SkipCancelPrior && tr.spec.Origin.isUserInitiated() && tr.turnSeq > 0 {
			h.mu.RLock()
			curSess := h.session
			h.mu.RUnlock()
			if curSess == nil || curSess.TurnSeq() != tr.turnSeq {
				tr.release()
				return
			}
		}

		tr.refreshInitialFrame()
		res, err := h.planner.RunTurnWithOptions(tr.ctx, tr.runText(), tr.opts)
		tr.finish(res, err)
	}()
}

func mergeUserIntent(priorIntent, followUp string) string {
	prior := strings.TrimSpace(priorIntent)
	next := strings.TrimSpace(followUp)
	if prior == "" {
		return next
	}
	if next == "" || strings.Contains(strings.ToLower(prior), strings.ToLower(next)) {
		return prior
	}
	return strings.TrimSpace(prior + " " + next)
}

func (tr *turnRun) resolveFunnel(isLatestTurn bool, requireSeqMatch bool) *live.ReactiveFunnel {
	h := tr.hub
	h.mu.RLock()
	curSess := h.session
	h.mu.RUnlock()
	if curSess != nil {
		if !requireSeqMatch || isLatestTurn || tr.turnSeq == 0 || partialTurnSeqMatches(tr.turnSeq, curSess.TurnSeq()) {
			return curSess.Funnel()
		}
		return nil
	}
	if !requireSeqMatch && tr.funnel != nil {
		return tr.funnel
	}
	return nil
}

func (tr *turnRun) finish(res live.TurnResult, err error) live.TurnResult {
	h := tr.hub
	defer tr.release()

	clean := tr.cleanText()
	isLatestTurn := tr.lease.Gen() == 0 || h.CurrentGen() == tr.lease.Gen()

	if err != nil {
		if isLatestTurn &&
			(errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || (tr.ctx != nil && tr.ctx.Err() != nil)) {
			if fnl := tr.resolveFunnel(
				isLatestTurn,
				true,
			); fnl != nil && !isContinuousWatchGoal(clean) &&
				h.activeCanvasPlanHeader() == "" {
				fnl.ClearGoal("turn_done")
			}
		}
		if !errors.Is(err, context.Canceled) {
			log.Printf("[adk-computer-use] turn error (%s): %v", tr.spec.Origin, err)
			errMsg := err.Error()
			if live.IsCredentialOrAuthError(err) {
				if isLatestTurn {
					if fnl := tr.resolveFunnel(isLatestTurn, true); fnl != nil {
						fnl.ClearGoal("credential_error")
					}
				}
				errMsg = live.FriendlyHiccupMessage(err)
				switch tr.spec.Origin {
				case originUserDirectVoice, originUserFastHands, originDirectAudio, originProactive, originShadowRelaunch:
					if friendly, emitted := h.emitFriendlyHiccupNoticeDeduped(err, 6.0); emitted {
						h.broadcastAll(map[string]any{"type": "error", "message": friendly})
					}
				}
			} else {
				switch tr.spec.Origin {
				case originUserDirectVoice:
					if friendly, emitted := h.emitFriendlyHiccupNoticeDeduped(err, 4.0); emitted {
						h.broadcastAll(map[string]any{"type": "error", "message": friendly})
					}
				case originUserFastHands, originDirectAudio, originProactive, originShadowRelaunch:
					h.emitFriendlyHiccupNotice(err, 4.0)
				}
			}
			turnEnd := map[string]any{
				"type":   "turn_end",
				"reason": "error",
				"error":  errMsg,
			}
			if res.ExitPath != "" {
				turnEnd["exit_path"] = res.ExitPath
			}
			h.sendHostJSON(turnEnd)
		}
		return res
	}

	if res.Cancelled {
		if isLatestTurn {
			if fnl := tr.resolveFunnel(
				isLatestTurn,
				true,
			); fnl != nil && !isContinuousWatchGoal(clean) &&
				h.activeCanvasPlanHeader() == "" {
				fnl.ClearGoal("turn_done")
			}
		}
		return res
	}

	if res.IgnoredNOOP {
		log.Printf("[adk-computer-use] direct_audio turn ignored (NOOP, dur=%.0fms rms=%.0f lat=%.0fms)",
			tr.spec.AudioDurationMs, tr.spec.AudioPeakRMS, res.LatencyMs)
		return res
	}

	if tr.spec.Origin.isUserInitiated() {
		if res.MutatingSteps > 0 {
			h.recordUserTurnCompleted()
		} else {
			h.recordUserTurnReplyOnly()
		}
		h.refreshWakeWindowIfActive()
	}

	followUp := ""
	canLaunchFollowUp := false
	if isLatestTurn && tr.spec.FollowUpDepth < maxTurnFollowUps && len(res.PendingDirectives) > 0 && h.planner != nil &&
		!h.isPrivacyPaused() {
		cand := strings.TrimSpace(strings.Join(res.PendingDirectives, " "))
		if cand != "" {
			h.mu.RLock()
			canLaunchFollowUp = h.hostSafetyState == "active" && (tr.startSess == nil || h.session == tr.startSess)
			h.mu.RUnlock()
			if canLaunchFollowUp && tr.spec.Origin == originUserDirectVoice && tr.parentCtx != nil &&
				tr.parentCtx.Err() != nil {
				canLaunchFollowUp = false
			}
			if canLaunchFollowUp {
				followUp = cand
			}
		}
	}

	if !canLaunchFollowUp && isLatestTurn {
		if fnl := tr.resolveFunnel(isLatestTurn, true); fnl != nil {
			canvasPlan := h.activeCanvasPlanHeader()
			keepWatching := res.StillWatching || isContinuousWatchGoal(clean) || canvasPlan != ""
			ctxDone := tr.ctx != nil && tr.ctx.Err() != nil
			switch {
			case res.StoppedForGate || res.HitStepLimit:
				fnl.ClearPending("fast_hands_paused")
			case (res.CompletedNormally || ctxDone) && keepWatching:
				if canvasPlan != "" {
					fnl.AdoptCanvasPlan(tr.turnSeq, canvasPlan, tr.spec.Origin.isUserInitiated())
				}
			case res.CompletedNormally || ctxDone:
				fnl.ClearGoal("turn_done")
			default:
				fnl.ClearPending("fast_hands_paused")
			}
		}
	}

	log.Printf(
		"[adk-computer-use] turn done (%s): src=%s model=%s deep=%v steps=%d tools=%d(%v) hitStepLimit=%v pendingPlan=%d lat=%.0fms",
		tr.spec.Origin,
		res.Source,
		res.Model,
		tr.deepReasoning,
		res.Steps,
		res.ToolCalls,
		res.Tools,
		res.HitStepLimit,
		res.PendingPlanSteps,
		res.LatencyMs,
	)
	evPayload := map[string]any{
		"phase":              "done",
		"origin":             tr.spec.Origin.String(),
		"source":             res.Source,
		"model":              res.Model,
		"point_only":         tr.pointOnly,
		"deep":               tr.deepReasoning,
		"steps":              res.Steps,
		"tool_calls":         res.ToolCalls,
		"tools":              res.Tools,
		"hit_step_limit":     res.HitStepLimit,
		"pending_plan_steps": res.PendingPlanSteps,
		"latency_ms":         res.LatencyMs,
		"latency_s":          float64(int64(res.LatencyMs+0.5)) / 1000.0,
	}
	if tr.spec.Origin == originRunCommand {
		evPayload["dry_run"] = tr.spec.DryRun
	}
	if tr.spec.Origin == originDirectAudio {
		evPayload["direct_audio"] = true
		evPayload["audio_duration_ms"] = math.Round(tr.spec.AudioDurationMs)
	}
	h.recordEvent(tr.spec.Origin.auditEventKind(), evPayload)

	launchedFollowUp := false
	if canLaunchFollowUp {
		h.mu.RLock()
		stillEligible := h.hostSafetyState == "active" && (tr.startSess == nil || h.session == tr.startSess)
		h.mu.RUnlock()
		if stillEligible && !h.isPrivacyPaused() {
			priorIntent := strings.TrimSpace(h.currentUserIntent())
			if priorIntent == "" {
				priorIntent = clean
			}
			cumulativeIntent := mergeUserIntent(priorIntent, followUp)
			log.Printf("[adk-computer-use] launching pending live_voice_continuation (%s depth=%d): %q",
				tr.spec.Origin, tr.spec.FollowUpDepth+1, truncateLog(followUp, 90))
			if tr.spec.Origin == originUserDirectVoice {
				nextRun, nextErr := h.beginTurn(tr.parentCtx, turnSpec{
					Origin:         originUserDirectVoice,
					Host:           tr.host,
					Text:           followUp,
					IntentText:     cumulativeIntent,
					TurnSeq:        tr.turnSeq,
					IngressSeq:     tr.lease.IngressSeq(),
					StartStopEpoch: tr.startStopEpoch,
					DeepReasoning:  tr.deepReasoning,
					DeepScore:      tr.deepScore,
					FollowUpDepth:  tr.spec.FollowUpDepth + 1,
				})
				if nextErr == nil {
					tr.release()
					nextRes, _ := nextRun.runSync()
					return nextRes
				}
			} else {
				nextRun, nextErr := h.beginTurn(context.Background(), turnSpec{
					Origin:         originShadowRelaunch,
					Host:           tr.host,
					Text:           followUp,
					IntentText:     cumulativeIntent,
					TurnSeq:        tr.turnSeq,
					IngressSeq:     tr.lease.IngressSeq(),
					StartStopEpoch: tr.startStopEpoch,
					DryRun:         tr.spec.DryRun,
					FollowUpDepth:  tr.spec.FollowUpDepth + 1,
				})
				if nextErr == nil {
					launchedFollowUp = true
					nextRun.launchAsync()
				}
			}
		}
	}
	if !launchedFollowUp {
		h.sendTurnEnd(res)
	}
	return res
}

// startTurn launches an asynchronous Planner turn via beginTurn + launchAsync
// and returns the committed TurnController generation (0 if aborted/superseded).
func (h *Hub) startTurn(ctx context.Context, spec turnSpec) uint64 {
	tr, err := h.beginTurn(ctx, spec)
	if err != nil {
		return 0
	}
	gen := tr.lease.Gen()
	tr.launchAsync()
	return gen
}

// dispatchAgentTurn routes a directed user utterance to synchronous Direct Voice
// Planner, asynchronous Fast-Hands Planner, or Gemini Live fallback.
func (h *Hub) dispatchAgentTurn(ctx context.Context, spec turnSpec) uint64 {
	if spec.StartStopEpoch > 0 && h.stopEpoch.Load() != spec.StartStopEpoch {
		return 0
	}
	if h.UseDirectVoiceMode(spec.Source) && h.planner != nil {
		spec.Origin = originUserDirectVoice
		tr, err := h.beginTurn(ctx, spec)
		if err != nil {
			return 0
		}
		gen := tr.lease.Gen()
		_, _ = tr.runSync()
		return gen
	}
	if spec.Source != "voice_stt" && h.UseFastHandsMode() && h.planner != nil {
		spec.Origin = originUserFastHands
		tr, err := h.beginTurn(ctx, spec)
		if err != nil {
			return 0
		}
		gen := tr.lease.Gen()
		tr.launchAsync()
		log.Printf("[adk-computer-use] typed_fast_hands -> %q (pointOnly=%v deep=%v questionOnly=%v)",
			truncateLog(spec.Text, 120), tr.pointOnly, tr.deepReasoning, tr.questionOnly)
		return gen
	}

	initStopped := h.isHostSafetyStopped()
	startEpoch := spec.StartStopEpoch
	if startEpoch == 0 {
		startEpoch = h.stopEpoch.Load()
	}
	h.maybeAutoResumeYieldedHost()
	if h.stopEpoch.Load() != startEpoch || (!initStopped && h.isHostSafetyStopped()) {
		return 0
	}
	h.forwardUserTextToLive(ctx, spec.Host, spec.Text, spec.PointOnly)
	return 0
}
