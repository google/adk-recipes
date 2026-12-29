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
	"log"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/google/adk-recipes/core/go/computer-use/internal/actions"
	"github.com/google/adk-recipes/core/go/computer-use/internal/decisions/clickdriver"
	"github.com/google/adk-recipes/core/go/computer-use/internal/fastpath"
	"github.com/google/adk-recipes/core/go/computer-use/internal/jscanvas"
	"github.com/google/adk-recipes/core/go/computer-use/internal/live"
	"github.com/google/adk-recipes/core/go/computer-use/internal/routing"
)

const defaultPartialStopDelay = 150 * time.Millisecond

// ChokepointPort adapts perception collection, voice-routing context, and
// Decision Chokepoint evaluation for TurnIngress.
type ChokepointPort interface {
	Enabled() bool
	CollectBoxes(
		ctx context.Context,
		hc *hostConn,
		activeApp string,
	) (boxes []clickdriver.Box, pageText string, canScrollDown bool, domHash string, percSrc string)
	VoiceContext(utterance string, running bool, boxes []clickdriver.Box) live.VoiceContext
	Evaluate(ctx context.Context, req clickdriver.ChokepointRequest) clickdriver.ChokepointDecision
}

// CanvasPort adapts JS Canvas manifest inspection, decision-op gating, and
// active watch-plan retirement for TurnIngress.
type CanvasPort interface {
	Manifest() jscanvas.Manifest
	LatestFrameID() int64
	BuildCanvasOp(
		manifest jscanvas.Manifest,
		frameID int64,
		pred clickdriver.ClickPrediction,
		isPartial bool,
	) *jscanvas.DecisionCanvasOp
	RetireActivePlan(reason string)
}

// ingressRuntimeState is a point-in-time read-only snapshot of host, session,
// and mode state required by TurnIngress decisions.
type ingressRuntimeState struct {
	Host             *hostConn
	HasPlanner       bool
	FastHandsMode    bool
	DirectVoiceMode  bool
	ActiveTurn       bool
	ActiveTurnID     uint64
	FastHandsActive  bool
	PrivacyPaused    bool
	Denylisted       bool
	PendingConfirm   bool
	IsOSWorldHost    bool
	StopEpoch        uint64
	HostSafetyState  string
	ActiveApp        string
	ActiveGoal       string
	WakeWordMode     bool
	WakeWord         string
	WakeWindowActive bool
}

// TurnRunner adapts turn execution, barge-in hold, Tier-0 fastpath execution,
// and MEMORY.md exclusion hooks for TurnIngress.
type TurnRunner interface {
	RunSyncTurn(ctx context.Context, spec turnSpec) (live.TurnResult, error)
	DispatchTurn(ctx context.Context, spec turnSpec) uint64
	AppendActive(u utterance, effectiveTurnSeq uint64, deepReasoning bool) bool
	Interrupt(reason string, scope interruptScope)
	HoldMutations() func()
	HandleFastpath(ctx context.Context, hc *hostConn, hit fastpath.Result, rawText string, started time.Time)
	ResolvePointControl(label string) bool
	ExcludeFromMemory(text string)
	LinkMemoryText(raw, clean string)
	OnAmbientIgnored(
		source, reason, text string,
		started time.Time,
		broadcast, privacyPaused bool,
		extraAudit map[string]any,
	)
	RuntimeState(hc *hostConn) ingressRuntimeState
	StillCurrent(ctx context.Context, u *utterance, gate *live.TurnCommitGate) bool
	InitUtterance(u *utterance)
	PatchActiveDirective(oldChunk, newChunk string) bool
}

// TurnIngressConfig wires the ports and dependencies for TurnIngress.
type TurnIngressConfig struct {
	Chokepoint ChokepointPort
	Canvas     CanvasPort
	Runner     TurnRunner
	Gate       *routing.UtteranceGate
	Fastpath   *fastpath.Matcher
	Clock      func() time.Time
	// Hub is optional (nil in standalone unit tests). When set, enables full
	// production wiring (3-way parallel race, Shadow STT, Live session hooks).
	Hub *Hub
}

// PartialInput describes a streaming interim voice transcript entering TurnIngress.
type PartialInput struct {
	Session *live.Session
	TurnSeq uint64
	Text    string
	StaleFn func() bool
}

// FinalInput describes a finalized voice transcript or typed HUD utterance
// entering TurnIngress.
type FinalInput struct {
	Host           *hostConn
	Session        *live.Session
	TurnSeq        uint64
	StartStopEpoch uint64
	Text           string
	Source         string
	FilterAmbient  bool
	Started        time.Time
	// SkipGate bypasses UtteranceGate and Tier-0 fastpath when the caller
	// (e.g. /host user_text) has already evaluated them.
	SkipGate bool
}

type partialSpecState struct {
	stopTimer   *time.Timer
	stopGen     uint64
	stopTurnSeq uint64

	decStreamActive           bool
	decStreamTurnSeq          uint64
	decStreamConsumed         string
	decStreamInFlight         string
	decStreamInFlightCancel   context.CancelFunc
	decStreamInFlightDone     chan struct{}
	decStreamPending          string
	decStreamLatest           string
	decStreamLastWaitMoreRaw  string
	decStreamChunks           []string
	decStreamIgnoredIdx       map[int]bool
	decStreamProbedNorm       string
	decStreamLastProbeAt      time.Time
	decStreamProbeInFlight    bool
	decStreamPrevTurnTail     string
	decStreamPrevPrevTurnTail string
	decStreamLastGrowthAt     time.Time
	decStreamTimer            *time.Timer
	decStreamGen              uint64
}

// TurnIngress is the single deep ingress module for all user turns across
// streaming voice partials (OnPartial), finalized voice and HUD text utterances
// (OnFinal), and synchronous API commands (RunSync).
type TurnIngress struct {
	chokepoint      ChokepointPort
	canvas          CanvasPort
	runner          TurnRunner
	ingressGate     *routing.UtteranceGate
	ingressFastpath *fastpath.Matcher
	ingressClock    func() time.Time
	hub             *Hub

	partialMu          sync.Mutex
	partialSpec        partialSpecState
	partialCommitDelay time.Duration
}

// NewTurnIngress constructs a standalone TurnIngress wired to the provided ports.
func NewTurnIngress(cfg TurnIngressConfig) *TurnIngress {
	ti := &TurnIngress{}
	ti.init(cfg)
	return ti
}

func (ti *TurnIngress) init(cfg TurnIngressConfig) {
	ti.chokepoint = cfg.Chokepoint
	ti.canvas = cfg.Canvas
	ti.runner = cfg.Runner
	ti.ingressGate = cfg.Gate
	ti.ingressFastpath = cfg.Fastpath
	ti.ingressClock = cfg.Clock
	ti.hub = cfg.Hub
}

func (ti *TurnIngress) now() time.Time {
	if ti != nil && ti.ingressClock != nil {
		return ti.ingressClock()
	}
	return time.Now()
}

func (ti *TurnIngress) gate() *routing.UtteranceGate {
	if ti != nil && ti.hub != nil && ti.hub.utteranceGate != nil {
		return ti.hub.utteranceGate
	}
	if ti != nil {
		return ti.ingressGate
	}
	return nil
}

func (ti *TurnIngress) matcher() *fastpath.Matcher {
	if ti != nil && ti.hub != nil {
		return ti.hub.fastpath
	}
	if ti != nil {
		return ti.ingressFastpath
	}
	return nil
}

func (ti *TurnIngress) chokepointEnabled() bool {
	return ti != nil && ti.chokepoint != nil && ti.chokepoint.Enabled()
}

func (ti *TurnIngress) runtimeState(hc *hostConn) ingressRuntimeState {
	if ti == nil || ti.runner == nil {
		return ingressRuntimeState{Host: hc}
	}
	return ti.runner.RuntimeState(hc)
}

func (ti *TurnIngress) initUtterance(u *utterance) {
	if u.Started.IsZero() {
		u.Started = ti.now()
	}
	if ti != nil && ti.runner != nil {
		ti.runner.InitUtterance(u)
	}
}

func (ti *TurnIngress) stillCurrent(ctx context.Context, u *utterance, gate *live.TurnCommitGate) bool {
	if ti == nil || ti.runner == nil {
		return ctx == nil || ctx.Err() == nil
	}
	return ti.runner.StillCurrent(ctx, u, gate)
}

func (ti *TurnIngress) isSessionCurrent(sess *live.Session, turnSeq uint64) bool {
	if ti == nil {
		return false
	}
	if ti.hub != nil {
		return sess != nil && ti.hub.isCurrentSession(sess) && partialTurnSeqMatches(turnSeq, sess.TurnSeq())
	}
	if sess != nil {
		return partialTurnSeqMatches(turnSeq, sess.TurnSeq())
	}
	return turnSeq > 0
}

func (ti *TurnIngress) partialStopDebounceDelay() time.Duration {
	if ti.partialCommitDelay > 0 && ti.partialCommitDelay < defaultPartialStopDelay {
		return ti.partialCommitDelay
	}
	return defaultPartialStopDelay
}

func partialTurnSeqMatches(specTurnSeq, finalTurnSeq uint64) bool {
	return finalTurnSeq == specTurnSeq || finalTurnSeq == specTurnSeq+1
}

var clausePrefixNegationOrCorrectionWords = map[string]struct{}{
	"not": {}, "don't": {}, "dont": {}, "never": {}, "wait": {},
	"actually": {}, "instead": {}, "cancel": {}, "stop": {},
	"nevermind": {}, "forget": {}, "scratch": {}, "nope": {},
}

func hasClausePrefixNegationOrCorrection(raw string) bool {
	low := strings.ToLower(strings.TrimSpace(raw))
	if low == "" {
		return false
	}
	if strings.Contains(low, "do not ") || strings.Contains(low, "never mind") {
		return true
	}
	fields := strings.Fields(low)
	clean := func(tok string) string { return strings.Trim(tok, ".,!?;:\"'`()[]{}") }
	if len(fields) > 0 && clean(fields[0]) == "no" {
		return true
	}
	for _, f := range fields {
		if _, bad := clausePrefixNegationOrCorrectionWords[clean(f)]; bad {
			return true
		}
	}
	return false
}

func extractDigitSpan(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func isVoiceNoiseHallucination(raw string) bool {
	dec := routing.NewUtteranceGate(nil, nil).Evaluate(routing.UtteranceInput{
		Text: raw, Source: routing.SourceTextTyped, FilterAmbient: true,
	})
	return dec.Kind == routing.GateIgnore && dec.IgnoreReason == routing.IgnoreVoiceNoise
}

func (ti *TurnIngress) stopPendingPartialStopLocked() {
	if ti.partialSpec.stopTimer != nil {
		ti.partialSpec.stopTimer.Stop()
		ti.partialSpec.stopTimer = nil
	}
	ti.partialSpec.stopGen++
	ti.partialSpec.stopTurnSeq = 0
}

func (ti *TurnIngress) armPartialStopLocked(sess *live.Session, turnSeq uint64) {
	if ti.partialSpec.decStreamTimer != nil {
		ti.partialSpec.decStreamTimer.Stop()
		ti.partialSpec.decStreamTimer = nil
	}
	ti.partialSpec.decStreamGen++
	ti.partialSpec.decStreamPending = ""
	if ti.partialSpec.stopTimer == nil || !partialTurnSeqMatches(ti.partialSpec.stopTurnSeq, turnSeq) {
		if ti.partialSpec.stopTimer != nil {
			ti.partialSpec.stopTimer.Stop()
		}
		ti.partialSpec.stopGen++
		myStopGen := ti.partialSpec.stopGen
		ti.partialSpec.stopTurnSeq = turnSeq
		startStopEpoch := ti.runtimeState(nil).StopEpoch
		ti.partialSpec.stopTimer = time.AfterFunc(ti.partialStopDebounceDelay(), func() {
			ti.firePartialVoiceStop(sess, myStopGen, turnSeq, startStopEpoch)
		})
	}
}

// ResetPartial clears all pending partial stop timers and streaming chunk state,
// optionally canceling any in-flight chokepoint probe/chunk.
func (ti *TurnIngress) ResetPartial(cancelInflight bool) {
	ti.partialMu.Lock()
	ti.stopPendingPartialStopLocked()
	var decCancelFn context.CancelFunc
	if cancelInflight {
		decCancelFn = ti.clearDecStreamInFlightLocked()
	}
	ti.clearDecStreamFieldsLocked(true)
	ti.partialMu.Unlock()
	if decCancelFn != nil {
		decCancelFn()
	}
}

// ResetPartialPreserveConsumed cancels pending partial stop timers and
// unexecuted speculative partial/probe state while retaining already-consumed
// chunk tracking for FastHands Live sessions whose transcript buffer survives
// Interrupted events.
func (ti *TurnIngress) ResetPartialPreserveConsumed() {
	ti.partialMu.Lock()
	ti.stopPendingPartialStopLocked()
	decCancelFn := ti.clearDecStreamInFlightLocked()
	if ti.partialSpec.decStreamTimer != nil {
		ti.partialSpec.decStreamTimer.Stop()
		ti.partialSpec.decStreamTimer = nil
	}
	ti.partialSpec.decStreamGen++
	ti.partialSpec.decStreamPending = ""
	ti.partialSpec.decStreamLastWaitMoreRaw = ""
	ti.partialSpec.decStreamProbedNorm = ""
	ti.partialMu.Unlock()
	if decCancelFn != nil {
		decCancelFn()
	}
}

// CancelPendingPartialStop cancels any armed partial-stop debounce timer.
func (ti *TurnIngress) CancelPendingPartialStop() {
	ti.partialMu.Lock()
	if ti.partialSpec.stopTimer != nil {
		ti.stopPendingPartialStopLocked()
	}
	ti.partialMu.Unlock()
}

func (ti *TurnIngress) stripWakeWordForPartial(clean string) (string, bool) {
	rt := ti.runtimeState(nil)
	if !rt.WakeWordMode {
		return clean, true
	}
	matched, rem := MatchWakeWord(clean, rt.WakeWord)
	if (!rt.WakeWindowActive && (!matched || rem == "")) || (matched && rem == "") {
		return "", false
	}
	if matched {
		return rem, true
	}
	return clean, true
}

func (ti *TurnIngress) matchTier0Fastpath(text string) (fastpath.Result, bool) {
	fp := ti.matcher()
	if fp == nil {
		return fastpath.Result{}, false
	}
	hit, matched := fp.Match(text)
	if !matched {
		return fastpath.Result{}, false
	}
	if hit.Kind == fastpath.KindPointControl {
		if ti.runner == nil || !ti.runner.ResolvePointControl(hit.Target) {
			return fastpath.Result{}, false
		}
	}
	return hit, true
}

func (ti *TurnIngress) evaluateGate(text, source string, filterAmbient bool) routing.GateDecision {
	g := ti.gate()
	if g == nil {
		return routing.GateDecision{Kind: routing.GateProceed, NormalizedText: strings.TrimSpace(text)}
	}
	rt := ti.runtimeState(nil)
	return g.Evaluate(routing.UtteranceInput{
		Text:              text,
		Source:            routingSourceFor(source, filterAmbient),
		FilterAmbient:     filterAmbient,
		HasActiveGoal:     rt.FastHandsActive,
		HasPendingConfirm: rt.PendingConfirm,
		Denylisted:        rt.Denylisted,
	})
}

func (ti *TurnIngress) resolveGateFastpath(hit fastpath.Result) (fastpath.Result, bool) {
	if hit.Kind == fastpath.KindPointControl {
		if ti.runner == nil || !ti.runner.ResolvePointControl(hit.Target) {
			return fastpath.Result{}, false
		}
	}
	return hit, true
}

func (ti *TurnIngress) handleGateSuppressed(
	source, rawText string,
	dec routing.GateDecision,
	started time.Time,
	sess *live.Session,
	turnSeq uint64,
) {
	recordFiltered := func(suppressReason string) {
		if ti.hub != nil {
			ev := map[string]any{"reason": dec.HUDReason, "source": source}
			if dec.NormalizedText != "" {
				ev["text"] = dec.NormalizedText
			}
			ti.hub.recordEvent("transcript_filtered", ev)
		}
		if sess != nil {
			sess.SuppressTurn(turnSeq, suppressReason)
		}
	}
	switch dec.IgnoreReason {
	case routing.IgnoreEmpty:
		return
	case routing.IgnoreSpeculativeDedupe:
		log.Printf("[adk-computer-use] %s skipped speculative duplicate: %q", source, truncateLog(rawText, 100))
		recordFiltered("speculative_local_stt")
	case routing.IgnoreVoiceNoise:
		log.Printf("[adk-computer-use] voice noise ignored: %q", rawText)
		recordFiltered(dec.HUDReason)
		if ti.runner != nil {
			ti.runner.ExcludeFromMemory(rawText)
		}
	case routing.IgnoreAddressedToOtherPerson:
		log.Printf("[adk-computer-use] voice third-party chatter ignored: %q", truncateLog(rawText, 80))
		if sess != nil {
			sess.SuppressTurn(turnSeq, "ambient")
		}
		if ti.runner != nil {
			ti.runner.ExcludeFromMemory(rawText)
		}
		if ti.hub != nil {
			latencyMs := float64(time.Since(started).Microseconds()) / 1000.0
			_, _ = ti.hub.store.RecordAudit(
				"ambient_ignored",
				"suppressed third-party addressed chatter",
				map[string]any{
					"source": source, "reason": dec.HUDReason, "latency_ms": latencyMs, "len": len(rawText),
				},
			)
			ti.hub.broadcastAll(map[string]any{
				"type": "ambient_ignored", "source": source, "reason": dec.HUDReason, "latency_ms": latencyMs,
			})
		}
	case routing.IgnoreBareFiller:
		log.Printf("[adk-computer-use] voice bare ack/hesitation ignored: %q", rawText)
		recordFiltered(dec.HUDReason)
	}
}

func (ti *TurnIngress) handleCancelStop(reason string, resetPartial bool, ingressSeq uint64) {
	if ti.hub != nil {
		if ingressSeq == 0 {
			ingressSeq = ti.hub.NextIngressSeq()
		}
		ti.hub.RecordCommittedIngress(ingressSeq)
	}
	if resetPartial {
		ti.ResetPartial(true)
	}
	if ti.canvas != nil {
		ti.canvas.RetireActivePlan(reason)
	}
	if ti.runner != nil {
		ti.runner.Interrupt(reason, scopeCancelStop)
	}
}

// OnPartial ingests a streaming interim voice transcript, handling wake-word
// stripping, Tier-0 partial stop debounce, and decision-streaming chunks/probes.
func (ti *TurnIngress) OnPartial(in PartialInput) {
	if ti == nil || !ti.runtimeState(nil).FastHandsMode || (in.StaleFn != nil && in.StaleFn()) {
		return
	}
	if ti.hub != nil && in.Session == nil {
		return
	}
	if ti.hub == nil && in.Session == nil && in.TurnSeq == 0 {
		return
	}
	clean, ok := ti.stripWakeWordForPartial(strings.TrimSpace(in.Text))
	if !ok {
		return
	}
	if hit, ok := ti.matchTier0Fastpath(clean); ok && hit.Kind == fastpath.KindStop {
		ti.partialMu.Lock()
		if in.StaleFn != nil && in.StaleFn() {
			ti.partialMu.Unlock()
			return
		}
		decCancel := ti.clearDecStreamInFlightLocked()
		ti.armPartialStopLocked(in.Session, in.TurnSeq)
		ti.partialMu.Unlock()
		if decCancel != nil {
			decCancel()
		}
		return
	}
	ti.partialMu.Lock()
	if in.StaleFn != nil && in.StaleFn() {
		ti.partialMu.Unlock()
		return
	}
	if ti.partialSpec.stopTimer != nil {
		ti.stopPendingPartialStopLocked()
	}
	ti.partialMu.Unlock()
	ti.handleDecisionStreamingPartial(in.Session, in.TurnSeq, clean, in.StaleFn)
}

func (ti *TurnIngress) firePartialVoiceStop(sess *live.Session, stopGen, turnSeq, startStopEpoch uint64) {
	if ti == nil || !ti.runtimeState(nil).FastHandsMode {
		return
	}
	if ti.hub != nil && sess == nil {
		return
	}
	ti.partialMu.Lock()
	if ti.partialSpec.stopGen != stopGen || ti.runtimeState(nil).StopEpoch != startStopEpoch ||
		!ti.isSessionCurrent(sess, turnSeq) {
		ti.partialMu.Unlock()
		return
	}
	ti.partialSpec.stopTimer = nil
	ti.partialSpec.stopTurnSeq = 0
	decCancel := ti.clearDecStreamInFlightLocked()
	latest := ti.partialSpec.decStreamLatest
	ti.clearDecStreamFieldsLocked(false)
	ti.partialSpec.decStreamConsumed = latest
	ti.partialMu.Unlock()
	if decCancel != nil {
		decCancel()
	}
	log.Printf(
		"[adk-computer-use] partial_voice_stop (turn=%d) — canceling active turn without closing session",
		turnSeq,
	)
	if ti.hub != nil {
		ti.hub.recordEvent("partial_voice_stop", map[string]any{"turn_seq": turnSeq})
	}
	ti.handleCancelStop("voice_stop", false, 0)
}

type chokepointSnapshot struct {
	manifest      jscanvas.Manifest
	slotIDs       []string
	frameID       int64
	boxes         []clickdriver.Box
	pageText      string
	canScrollDown bool
	domHash       string
	percSrc       string
	activeApp     string
	activeGoal    string
}

func (ti *TurnIngress) collectChokepointSnapshot(
	ctx context.Context,
	hc *hostConn,
	activeRunning, fromPartial, privacyPaused bool,
) chokepointSnapshot {
	rt := ti.runtimeState(hc)
	snap := chokepointSnapshot{
		percSrc:    "privacy_paused",
		activeApp:  rt.ActiveApp,
		activeGoal: rt.ActiveGoal,
	}
	if ti.canvas != nil {
		snap.frameID = ti.canvas.LatestFrameID()
	}
	if privacyPaused {
		return snap
	}
	if ti.canvas != nil {
		snap.manifest = ti.canvas.Manifest()
	}
	if !activeRunning {
		if ti.chokepoint != nil {
			snap.boxes, snap.pageText, snap.canScrollDown, snap.domHash, snap.percSrc = ti.chokepoint.CollectBoxes(
				ctx,
				hc,
				snap.activeApp,
			)
		}
		if !fromPartial && len(snap.manifest.Runs) > 0 {
			snap.slotIDs = make([]string, 0, len(snap.manifest.Runs))
			for _, ref := range snap.manifest.Runs {
				snap.slotIDs = append(snap.slotIDs, ref.ID)
			}
		}
	} else {
		snap.percSrc = "active_turn_fast"
	}
	return snap
}

func (ti *TurnIngress) buildChokepointRequest(
	u utterance,
	snap chokepointSnapshot,
	activeRunning, isPartialPhase, disableHedge, privacyPaused bool,
) clickdriver.ChokepointRequest {
	var screenCtx, goalCtx, memoryCtx string
	if !privacyPaused && ti.chokepoint != nil {
		vc := ti.chokepoint.VoiceContext(u.Text, activeRunning, snap.boxes)
		screenCtx, goalCtx, memoryCtx = vc.Screen, vc.Goal, vc.Memory
		if activeRunning && snap.activeGoal != "" {
			var kept []string
			for _, ln := range strings.Split(goalCtx, "\n") {
				if !strings.HasPrefix(ln, "Active goal: ") {
					if t := strings.TrimSpace(ln); t != "" {
						kept = append(kept, t)
					}
				}
			}
			goalCtx = strings.Join(kept, "\n")
		}
	}
	return clickdriver.ChokepointRequest{
		Transcript:        u.Text,
		ScreenContext:     screenCtx,
		Goal:              goalCtx,
		RecentContext:     memoryCtx,
		CanvasTail:        snap.manifest.Text,
		SlotIDs:           snap.slotIDs,
		CanvasActive:      snap.manifest.Active,
		Boxes:             snap.boxes,
		PageText:          snap.pageText,
		ActiveTurnRunning: activeRunning,
		ActiveTurnGoal:    snap.activeGoal,
		FilterAmbient:     u.FilterAmbient,
		IsPartial:         isPartialPhase,
		DisableHedge:      disableHedge,
		CanScrollDown:     snap.canScrollDown,
	}
}

func (ti *TurnIngress) resolveChokepointTurnFields(
	snap chokepointSnapshot,
	cpDec clickdriver.ChokepointDecision,
	pointOnly, activeRunning, fromPartial, privacyPaused, hasPlanner bool,
) (deepReasoning, questionOnly bool, predPtr *clickdriver.ClickPrediction, canvasOp *jscanvas.DecisionCanvasOp) {
	deepReasoning = cpDec.NeedsDeepReasoning >= 0.50
	isQuestionDone := cpDec.Prediction.Action == "done" &&
		cpDec.Prediction.NeedsReplyP >= live.DecisionPostJSReplyMinProb
	questionOnly = !activeRunning && !pointOnly && isQuestionDone
	if !activeRunning && !pointOnly {
		predCopy := cpDec.Prediction
		predPtr = &predCopy
		if !privacyPaused && hasPlanner && ti.canvas != nil {
			canvasOp = ti.canvas.BuildCanvasOp(snap.manifest, snap.frameID, predCopy, fromPartial)
		}
		if (predCopy.Action == "run_slot" || predCopy.Action == "ignore_item" || predCopy.Action == "scroll_down" || predCopy.Action == "scroll_up") &&
			canvasOp == nil {
			predPtr = nil
		}
	} else if activeRunning && !pointOnly && cpDec.Status == clickdriver.ChunkReplaceActive && cpDec.Prediction.Action == "need_planner" {
		predCopy := cpDec.Prediction
		predPtr = &predCopy
	}
	return deepReasoning, questionOnly, predPtr, canvasOp
}

func logChokepointDecision(percSrc string, boxCount int, cpDec clickdriver.ChokepointDecision, isProbe bool) {
	log.Printf(
		"[adk-computer-use] decision_chokepoint src=%s boxes=%d status=%s(%.2f) action=%s target=%q conf=%.2f risky=%.2f deep=%.2f safe_partial=%v probe=%v lat=%.0fms",
		percSrc,
		boxCount,
		cpDec.Status,
		cpDec.StatusConf,
		cpDec.Prediction.Action,
		cpDec.Prediction.PickedLabel,
		cpDec.Prediction.Confidence,
		cpDec.Prediction.RiskyProb,
		cpDec.NeedsDeepReasoning,
		cpDec.PartialSafeFire,
		isProbe,
		cpDec.LatencyMs,
	)
}

// RunSync executes a directed desktop instruction synchronously (POST /api/run
// and Hub.RunTextCommand) through the shared Decision Chokepoint and TurnRunner.
func (ti *TurnIngress) RunSync(ctx context.Context, text string, opts RunCommandOptions) (live.TurnResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	clean := strings.TrimSpace(text)
	rt := ti.runtimeState(nil)
	hc := rt.Host

	u := utterance{
		Host:           hc,
		StartStopEpoch: rt.StopEpoch,
		Text:           clean,
		Phase:          phaseFinal,
	}
	ti.initUtterance(&u)

	pointOnly := opts.PointOnly || (!rt.IsOSWorldHost && clean != "" && live.IsPointOnlyIntent(clean))
	spec := turnSpec{
		Origin:         originRunCommand,
		Host:           hc,
		Text:           text,
		PointOnly:      pointOnly,
		DryRun:         opts.DryRun,
		StartStopEpoch: u.StartStopEpoch,
		IngressSeq:     u.IngressSeq,
	}

	if !opts.DryRun && clean != "" && hc != nil && rt.HasPlanner &&
		rt.FastHandsMode && ti.chokepointEnabled() && !rt.PrivacyPaused {
		cpCtx, cpCancel := context.WithTimeout(ctx, 2500*time.Millisecond)
		snap := ti.collectChokepointSnapshot(cpCtx, hc, false, false, false)
		req := ti.buildChokepointRequest(u, snap, false, false, false, false)
		req.SkipQuickAction = true
		cpDec := ti.chokepoint.Evaluate(cpCtx, req)
		cpCancel()
		if ctx.Err() != nil {
			return live.TurnResult{Cancelled: true}, ctx.Err()
		}
		if !ti.stillCurrent(ctx, &u, nil) {
			return live.TurnResult{Cancelled: true}, errTurnAborted
		}
		if cpDec.Err != nil {
			log.Printf("[adk-computer-use] decision_chokepoint err=%v lat=%.0fms", cpDec.Err, cpDec.LatencyMs)
		} else {
			logChokepointDecision(snap.percSrc, len(snap.boxes), cpDec, false)
			if cpDec.Status == clickdriver.ChunkCancelStop {
				ti.handleCancelStop("voice_stop", false, u.IngressSeq)
				return live.TurnResult{Text: "Stopped.", CompletedNormally: true}, nil
			}
			deepReasoning, questionOnly, predPtr, canvasOp := ti.resolveChokepointTurnFields(
				snap,
				cpDec,
				pointOnly,
				false,
				false,
				false,
				true,
			)
			spec.DeepReasoning = deepReasoning
			spec.DeepScore = cpDec.NeedsDeepReasoning
			spec.QuestionOnly = questionOnly
			if !pointOnly {
				spec.PrecomputedDecision = predPtr
				spec.PrecomputedDOMHash = snap.domHash
				spec.CanvasOp = canvasOp
			}
		}
	}

	return ti.runner.RunSyncTurn(ctx, spec)
}

// OnFinal ingests a finalized live voice transcript, VAD voice transcript, or
// typed HUD text command through wake-word gating, stream reconciliation,
// UtteranceGate, Tier-0 fastpath, and the unified Decision Chokepoint.
func (ti *TurnIngress) OnFinal(ctx context.Context, in FinalInput) routeOutcome {
	if ti == nil {
		return routeOutcome{Status: routeUnhandled}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	started := in.Started
	if started.IsZero() {
		started = ti.now()
	}
	if in.Session != nil || in.TurnSeq > 0 {
		return ti.onLiveVoiceFinal(ctx, in, started)
	}
	return ti.onTextFinal(ctx, in, started)
}

func (ti *TurnIngress) onLiveVoiceFinal(ctx context.Context, in FinalInput, started time.Time) routeOutcome {
	clean := strings.TrimSpace(in.Text)
	if clean == "" {
		return routeOutcome{Status: routeHandled}
	}
	source := in.Source
	if source == "" {
		source = routing.SourceVoiceLive
	}

	if ti.hub != nil {
		allowed, stripped, wakeOnly := ti.hub.gateWakeWordVoice(clean, in.Session, in.TurnSeq, source)
		if !allowed {
			if wakeOnly || !ti.hub.isWakeWindowActive() {
				ti.ResetPartial(true)
			}
			ti.hub.markSTTRingTurnBoundary()
			return routeOutcome{Status: routeHandled}
		}
		clean = stripped
	} else {
		stripped, ok := ti.stripWakeWordForPartial(clean)
		if !ok {
			ti.ResetPartial(true)
			return routeOutcome{Status: routeHandled}
		}
		clean = stripped
	}

	// The Live session records the unstripped transcript as a "user" turn.
	rawText := strings.TrimSpace(in.Text)
	if ti.runner != nil {
		ti.runner.LinkMemoryText(rawText, clean)
	}
	if ti.hub != nil {
		ti.hub.CancelBackgroundWatcher("user_voice_command")
	}
	var (
		earlySTTWav []byte
		earlySTTPCM int
		earlySTTGen uint64
	)
	if ti.hub != nil {
		earlySTTWav, earlySTTPCM, earlySTTGen = ti.hub.snapshotSTTShadowClipEarly()
	}
	startStopEpoch := ti.runtimeState(in.Host).StopEpoch
	ti.CancelPendingPartialStop()

	clean = ti.ConsumeStreamFinal(in.TurnSeq, clean)
	if clean == "" {
		if in.Session != nil {
			in.Session.SuppressTurn(in.TurnSeq, "fast_hands")
		}
		return routeOutcome{Status: routeHandled}
	}
	if ti.runner != nil {
		ti.runner.LinkMemoryText(rawText, clean)
	}

	dec := ti.evaluateGate(clean, source, true)
	if dec.Kind == routing.GateDuplicate || dec.Kind == routing.GateIgnore {
		ti.handleGateSuppressed(source, clean, dec, started, in.Session, in.TurnSeq)
		return routeOutcome{
			Status: routeHandled,
			IgnoredAmbient: dec.IgnoreReason == routing.IgnoreVoiceNoise ||
				dec.IgnoreReason == routing.IgnoreAddressedToOtherPerson,
		}
	}
	if g := ti.gate(); g != nil {
		g.RecordServerVoiceExecuted(clean)
	}

	rt := ti.runtimeState(in.Host)
	hc := in.Host
	if hc == nil {
		hc = rt.Host
	}
	if hc == nil {
		return routeOutcome{Status: routeHandled}
	}

	if dec.Kind == routing.GateFastpath {
		if hit, ok := ti.resolveGateFastpath(dec.FastpathResult); ok {
			if in.Session != nil {
				in.Session.SuppressTurn(in.TurnSeq, "fastpath")
			}
			ti.runner.HandleFastpath(ctx, hc, hit, clean, started)
			return routeOutcome{Status: routeHandled}
		}
	}

	var (
		earlySTT          *sttShadowEarlyRun
		earlySTTCommitted bool
	)
	if ti.hub != nil && rt.FastHandsMode && !rt.ActiveTurn && shouldLaunchSpeculativeTurn(clean) &&
		len(earlySTTWav) > 0 &&
		earlySTTPCM >= sttShadowMinAudioB {
		earlySTT = ti.hub.startSTTShadowEarly(ti.hub.hubCtx, earlySTTWav, earlySTTPCM, earlySTTGen, clean, nil)
	}
	defer func() {
		if !earlySTTCommitted && earlySTT != nil {
			earlySTT.Cancel()
		}
	}()

	u := utterance{
		Host: hc, Session: in.Session, TurnSeq: in.TurnSeq, StartStopEpoch: startStopEpoch,
		Text: clean, Source: source, Started: started,
		Phase: phaseFinal, FilterAmbient: true,
		EarlySTTWav: earlySTTWav, EarlySTTPCM: earlySTTPCM,
	}
	ti.initUtterance(&u)
	pointOnly := live.IsPointOnlyIntent(clean)
	commitSTT := func(committedGen uint64) {
		if committedGen == 0 || ti.hub == nil {
			return
		}
		if earlySTT != nil {
			earlySTTCommitted = true
			earlySTT.CommitWithGen(in.TurnSeq, committedGen, pointOnly, false, false)
		} else if len(earlySTTWav) > 0 {
			if run := ti.hub.startSTTShadowEarly(
				ti.hub.hubCtx,
				earlySTTWav,
				earlySTTPCM,
				earlySTTGen,
				clean,
				nil,
			); run != nil {
				run.CommitWithGen(in.TurnSeq, committedGen, pointOnly, false, false)
			}
		}
	}

	var routerErr bool
	if (rt.FastHandsMode && pointOnly) || ti.chokepointEnabled() {
		if rt.FastHandsMode && in.Session != nil {
			in.Session.SuppressTurn(in.TurnSeq, "fast_hands")
		}
		out := ti.routeUtterance(ctx, u)
		if out.Status != routeUnhandled {
			commitSTT(out.CommittedGen)
			return out
		}
		routerErr = out.RouterErr
	}
	committedGen := ti.dispatchUnroutedTurn(ctx, u, routerErr)
	commitSTT(committedGen)
	return routeOutcome{Status: routeHandled, CommittedGen: committedGen}
}

func (ti *TurnIngress) gateWakeWordText(text, source string, filterAmbient bool) (string, bool) {
	if filterAmbient {
		if ti.hub != nil {
			allowed, stripped, _ := ti.hub.gateWakeWordVoice(
				strings.TrimSpace(text),
				nil,
				0,
				routingSourceFor(source, true),
			)
			return stripped, allowed
		}
		return ti.stripWakeWordForPartial(strings.TrimSpace(text))
	}
	if ti.hub != nil && ti.hub.isWakeWordMode() {
		ti.hub.activateWakeWindow()
	}
	return text, true
}

func (ti *TurnIngress) onTextFinal(ctx context.Context, in FinalInput, started time.Time) routeOutcome {
	text := in.Text
	rt := ti.runtimeState(in.Host)
	if in.StartStopEpoch > 0 && rt.StopEpoch != in.StartStopEpoch {
		return routeOutcome{Status: routeStale}
	}
	hc := in.Host
	if hc == nil {
		hc = rt.Host
	}

	if !in.SkipGate {
		var ok bool
		if text, ok = ti.gateWakeWordText(text, in.Source, in.FilterAmbient); !ok {
			return routeOutcome{Status: routeHandled}
		}

		dec := ti.evaluateGate(text, in.Source, in.FilterAmbient)
		if dec.Kind == routing.GateDuplicate || dec.Kind == routing.GateIgnore {
			ti.handleGateSuppressed(in.Source, text, dec, started, nil, 0)
			return routeOutcome{
				Status: routeHandled,
				IgnoredAmbient: dec.IgnoreReason == routing.IgnoreVoiceNoise ||
					dec.IgnoreReason == routing.IgnoreAddressedToOtherPerson,
			}
		}
		if src := routingSourceFor(
			in.Source,
			in.FilterAmbient,
		); src == routing.SourceVoiceSTT ||
			src == routing.SourceVoiceLive {
			if g := ti.gate(); g != nil {
				g.RecordServerVoiceExecuted(text)
			}
		}
		// 1. Tier-0 local matcher (<10us, zero network).
		if dec.Kind == routing.GateFastpath {
			if hit, ok := ti.resolveGateFastpath(dec.FastpathResult); ok {
				if in.FilterAmbient {
					ti.runner.Interrupt("voice_stop", scopePreserveConfirms)
				}
				if ti.hub != nil {
					ti.hub.broadcastAll(
						map[string]any{"type": "transcript", "role": "user", "text": text, "final": true},
					)
				}
				ti.runner.HandleFastpath(ctx, hc, hit, text, started)
				return routeOutcome{Status: routeHandled}
			}
		}
		// 2. If Decision Chokepoint is unavailable, dispatch directly.
		if !ti.chokepointEnabled() {
			if in.FilterAmbient {
				ti.runner.Interrupt("voice_stop", scopePreserveConfirms)
			}
			gen := ti.runner.DispatchTurn(ctx, turnSpec{
				Host: hc, Text: text, Source: in.Source, StartStopEpoch: in.StartStopEpoch,
			})
			return routeOutcome{Status: routeHandled, CommittedGen: gen}
		}
	}

	if rt.IsOSWorldHost {
		gen := ti.runner.DispatchTurn(ctx, turnSpec{
			Host: hc, Text: text, Source: in.Source, DeepReasoning: true, StartStopEpoch: in.StartStopEpoch,
		})
		return routeOutcome{Status: routeHandled, CommittedGen: gen}
	}
	if in.SkipGate {
		var ok bool
		if text, ok = ti.gateWakeWordText(text, in.Source, in.FilterAmbient); !ok {
			return routeOutcome{Status: routeHandled}
		}
	}

	startStopEpoch := in.StartStopEpoch
	if startStopEpoch == 0 {
		startStopEpoch = ti.runtimeState(hc).StopEpoch
	}
	u := utterance{
		Host:           hc,
		StartStopEpoch: startStopEpoch,
		Text:           text,
		Source:         in.Source,
		Started:        started,
		Phase:          phaseFinal,
		FilterAmbient:  in.FilterAmbient,
	}
	ti.initUtterance(&u)
	if out := ti.routeUtterance(ctx, u); out.Status != routeUnhandled {
		return out
	} else {
		gen := ti.dispatchUnroutedTurn(ctx, u, out.RouterErr)
		return routeOutcome{Status: routeHandled, CommittedGen: gen}
	}
}

func (ti *TurnIngress) dispatchUnroutedTurn(ctx context.Context, u utterance, routerErr bool) uint64 {
	if !ti.stillCurrent(ctx, &u, nil) {
		return 0
	}
	rt := ti.runtimeState(u.Host)
	if routerErr && u.FilterAmbient && !ti.hasVoiceRouterFailureCorroboration() {
		if u.Session != nil {
			u.Session.SuppressTurn(max(u.TurnSeq, u.Session.TurnSeq()), "ambient")
		}
		if ti.hub != nil {
			ti.hub.broadcastAll(map[string]any{
				"type":    "error",
				"message": "Voice router unavailable — please try again or type your command.",
			})
		}
		ti.emitAmbient(
			u.Source,
			"router_unavailable",
			u.Text,
			u.Started,
			!u.FromPartial,
			rt.PrivacyPaused,
			map[string]any{"router_source": "error"},
		)
		return 0
	}
	pointOnly := !rt.IsOSWorldHost && live.IsPointOnlyIntent(u.Text)
	if u.Session != nil {
		if !rt.FastHandsMode {
			return 0
		}
		effectiveTurnSeq := max(u.TurnSeq, u.Session.TurnSeq())
		if pointOnly {
			u.Session.SetPointOnlyTurn(true)
		}
		if rt.FastHandsActive && !pointOnly {
			if ti.runner.AppendActive(u, effectiveTurnSeq, false) {
				return 0
			}
		}
		u.Session.SuppressTurn(effectiveTurnSeq, "fast_hands")
		return ti.runner.DispatchTurn(context.Background(), turnSpec{
			Host: u.Host, Text: u.Text, TurnSeq: effectiveTurnSeq, Source: "voice_live",
			PointOnly: pointOnly, StartStopEpoch: u.StartStopEpoch, IngressSeq: u.IngressSeq,
		})
	}
	if u.FilterAmbient && rt.FastHandsActive && !pointOnly {
		if ti.runner.AppendActive(u, u.TurnSeq, false) {
			return 0
		}
	}
	if u.FilterAmbient {
		ti.runner.Interrupt("voice_stop", scopePreserveConfirms)
	}
	return ti.runner.DispatchTurn(ctx, turnSpec{
		Host: u.Host, Text: u.Text, Source: u.Source, PointOnly: pointOnly,
		StartStopEpoch: u.StartStopEpoch, IngressSeq: u.IngressSeq,
	})
}

func (ti *TurnIngress) hasVoiceRouterFailureCorroboration() bool {
	if ti.hub != nil {
		return ti.hub.hasVoiceRouterFailureCorroboration()
	}
	rt := ti.runtimeState(nil)
	if rt.WakeWordMode && rt.WakeWindowActive {
		return true
	}
	if g := ti.gate(); g != nil {
		return g.WithinAssistantReplyWindow()
	}
	return false
}

func (ti *TurnIngress) emitAmbient(
	source, reason, text string,
	started time.Time,
	broadcast, privacyPaused bool,
	extraAudit map[string]any,
) {
	if ti.runner != nil {
		ti.runner.ExcludeFromMemory(text)
		ti.runner.OnAmbientIgnored(source, reason, text, started, broadcast, privacyPaused, extraAudit)
	}
}

// routeUtterance is the unified voice/text ingress router covering phaseProbe,
// phasePartial, and phaseFinal via EvaluateChunkChokepoint + optional 3-way
// parallel race (decision_chokepoint || specFlash || 32x20 bitmap) behind TurnCommitGate.
func (ti *TurnIngress) routeUtterance(ctx context.Context, u utterance) routeOutcome {
	ti.initUtterance(&u)
	isPartialPhase := u.Phase != phaseFinal
	fromPartial := isPartialPhase || u.FromPartial
	if u.Phase == phaseFinal && ti.hub != nil {
		ti.hub.CancelBackgroundWatcher("user_voice_command")
	}

	effectiveTurnSeq := u.TurnSeq
	if u.Session != nil {
		effectiveTurnSeq = max(effectiveTurnSeq, u.Session.TurnSeq())
	}

	rt := ti.runtimeState(u.Host)

	// Typed point-only utterances route directly with PointOnly=true.
	// Voice point-only utterances (FilterAmbient=true) continue into
	// EvaluateChunkChokepoint so ambient chatter is still suppressed.
	pointOnly := !rt.IsOSWorldHost && live.IsPointOnlyIntent(u.Text)
	if pointOnly && !fromPartial && !u.FilterAmbient && rt.FastHandsMode && rt.HasPlanner {
		if !ti.stillCurrent(ctx, &u, nil) {
			return routeOutcome{Status: routeStale}
		}
		if u.Session != nil {
			u.Session.SetPointOnlyTurn(true)
			u.Session.SuppressTurn(effectiveTurnSeq, "fast_hands")
		}
		committedGen := ti.runner.DispatchTurn(ctx, turnSpec{
			Host: u.Host, Text: u.Text, TurnSeq: effectiveTurnSeq, Source: u.Source,
			PointOnly: true, StartStopEpoch: u.StartStopEpoch, IngressSeq: u.IngressSeq,
		})
		if committedGen == 0 && !ti.stillCurrent(ctx, &u, nil) {
			return routeOutcome{Status: routeStale}
		}
		return routeOutcome{Status: routeHandled, CommittedGen: committedGen}
	}

	if !ti.chokepointEnabled() {
		return routeOutcome{Status: routeUnhandled}
	}

	privacyPaused := rt.PrivacyPaused
	if ti.hub != nil && ti.hub.mailbox != nil && !rt.ActiveTurn {
		ti.hub.requestFramePreRouteAsync()
	}
	activeRunning := rt.ActiveTurn
	entryActiveRunning := activeRunning
	entryTurnID := rt.ActiveTurnID

	var (
		spec              *speculativeTurnHandle
		baseSpecEligible  bool
		latestBitmapFrame *live.LatestFrame
		bitmapFrameID     int64
		bitmapDoneCh      chan clickdriver.BitmapGridPrediction
		bitmapCancel      context.CancelFunc
	)
	if ti.hub != nil {
		h := ti.hub
		isDirectMode := h.UseDirectVoiceMode(u.Source)
		baseSpecEligible = !fromPartial && !activeRunning && !privacyPaused && !pointOnly &&
			u.InitSafetyState != "stopped" && h.planner != nil &&
			(isDirectMode || (u.Source != "voice_stt" && h.UseFastHandsMode())) &&
			!h.hostSupportsRunShell(u.Host) && shouldLaunchSpeculativeTurn(u.Text)

		// Lane 1: Parallel Speculative Flash-Lite behind TurnCommitGate.
		if baseSpecEligible && h.parallelSpecFlashEnabled() && live.FlashLiteMiddleEnabled() &&
			!h.FastHandsActive() && h.canSpeculateVisualTurn(u.Host) && ti.stillCurrent(ctx, &u, nil) {
			spec = h.launchSpeculativeTurn(ctx, u.Host, u.Text, isDirectMode, true)
		}
		defer func() { spec.reject(h, "chokepoint_not_promoted") }()

		if h.mailbox != nil {
			if latest := h.mailbox.Latest(); latest != nil {
				latestBitmapFrame, bitmapFrameID = latest, latest.FrameID
			}
		}
		defer func() {
			if bitmapCancel != nil {
				bitmapCancel()
			}
		}()
	}

	snap := ti.collectChokepointSnapshot(ctx, u.Host, activeRunning, fromPartial, privacyPaused)

	// Lane 2: Parallel 32x20 Bitmap Decision Race strictly on boxes == 0.
	if ti.hub != nil && baseSpecEligible && len(snap.boxes) == 0 && ti.hub.bitmapDecisionEnabled() &&
		!rt.IsOSWorldHost &&
		latestBitmapFrame != nil &&
		len(latestBitmapFrame.JPEG) > 0 &&
		(ti.hub.mailbox == nil || !ti.hub.mailbox.HasAutonomousMotion()) &&
		ti.stillCurrent(ctx, &u, nil) {
		var bitmapCtx context.Context
		bitmapCtx, bitmapCancel = context.WithTimeout(ctx, 2500*time.Millisecond)
		localCh := make(chan clickdriver.BitmapGridPrediction, 1)
		bitmapDoneCh = localCh
		jpegCopy, decClient := latestBitmapFrame.JPEG, ti.hub.decisionsClient
		go func() { localCh <- clickdriver.PredictBitmapSinglePass32x20(bitmapCtx, decClient, jpegCopy, u.Text) }()
	}
	cancelBitmap := func() {
		if bitmapCancel != nil {
			bitmapCancel()
			bitmapDoneCh = nil
		}
	}
	abortStale := func(reason string) routeOutcome {
		cancelBitmap()
		if ti.hub != nil {
			spec.reject(ti.hub, reason)
		}
		return routeOutcome{Status: routeStale}
	}

	var releaseHold func()
	if activeRunning && u.Phase == phaseFinal && ti.runner != nil {
		if rel := ti.runner.HoldMutations(); rel != nil {
			var relOnce sync.Once
			releaseHold = func() { relOnce.Do(rel) }
			defer releaseHold()
		}
	}

	// Lane 3: Single Decision Chokepoint.
	req := ti.buildChokepointRequest(u, snap, activeRunning, isPartialPhase, u.Phase != phaseFinal, privacyPaused)
	cpDec := ti.chokepoint.Evaluate(ctx, req)

	// Checkpoint 1: re-check staleness before cpDec.Err so a late error never bypasses Stop/Yield.
	if !ti.stillCurrent(ctx, &u, spec.commitGate()) {
		return abortStale("chokepoint_aborted_stale_or_yield")
	}
	if cpDec.Err != nil {
		cancelBitmap()
		return routeOutcome{Status: routeUnhandled, RouterErr: true}
	}
	logChokepointDecision(snap.percSrc, len(snap.boxes), cpDec, u.Phase == phaseProbe)

	if !entryActiveRunning {
		if postRT := ti.runtimeState(u.Host); postRT.ActiveTurn {
			activeRunning = true
			entryTurnID = postRT.ActiveTurnID
			cancelBitmap()
			if ti.hub != nil {
				spec.reject(ti.hub, "older_user_turn_active")
			}
		}
	}

	if u.Phase == phaseProbe && (!cpDec.PartialSafeFire || activeRunning || ti.runtimeState(u.Host).ActiveTurn) {
		return routeOutcome{Status: routeUnhandled}
	}

	deepReasoning := cpDec.NeedsDeepReasoning >= 0.50
	isRisky := cpDec.Prediction.RiskyProb >= 0.30
	isQuestionDone := cpDec.Prediction.Action == "done" &&
		cpDec.Prediction.NeedsReplyP >= live.DecisionPostJSReplyMinProb
	if fromPartial && isRisky && cpDec.Status != clickdriver.ChunkCancelStop &&
		!(activeRunning && cpDec.Status == clickdriver.ChunkAppendActive && cpDec.Prediction.RiskyProb < 0.60) {
		return routeOutcome{Status: routeUnhandled}
	}
	tryAppendOrDrop := func(maxDropWords int, excludeMem, dropIfTargetCanceled bool) (routeOutcome, bool) {
		if fromPartial {
			if g := ti.gate(); g != nil {
				if u.Phase == phaseProbe {
					if g.HasSpeculativeDuplicate(u.Text) {
						log.Printf("[adk-computer-use] voice_live_partial probe skipped speculative duplicate: %q", truncateLog(u.Text, 100))
						return routeOutcome{Status: routeUnhandled}, true
					}
				} else if g.ConsumeSpeculativeDuplicate(u.Text) {
					log.Printf("[adk-computer-use] voice_live_partial skipped speculative duplicate: %q", truncateLog(u.Text, 100))
					if u.Session != nil {
						u.Session.SuppressTurn(effectiveTurnSeq, "speculative_local_stt")
					}
					return routeOutcome{Status: routeHandled}, true
				}
			}
		}
		if ti.runner.AppendActive(u, effectiveTurnSeq, deepReasoning) {
			if fromPartial {
				if g := ti.gate(); g != nil {
					g.RecordServerVoiceExecuted(u.Text)
				}
			}
			return routeOutcome{Status: routeHandled}, true
		}
		if !ti.stillCurrent(ctx, &u, spec.commitGate()) {
			return abortStale("append_aborted_stale"), true
		}
		if dropIfTargetCanceled && entryTurnID > 0 && ti.hub != nil && ti.hub.WasTurnCanceled(entryTurnID) {
			return abortStale("append_target_canceled"), true
		}
		if ti.runtimeState(u.Host).ActiveTurn &&
			(isNonActionableMidTurnFragment(u.Text) || (maxDropWords > 0 && len(strings.Fields(strings.TrimSpace(u.Text))) <= maxDropWords)) {
			if excludeMem {
				ti.runner.ExcludeFromMemory(u.Text)
			}
			return routeOutcome{Status: routeHandled, IgnoredAmbient: excludeMem}, true
		}
		return routeOutcome{}, false
	}

	switch cpDec.Status {
	case clickdriver.ChunkWaitMore:
		return routeOutcome{Status: routeUnhandled}
	case clickdriver.ChunkAmbientIgnore:
		g := ti.gate()
		askedQuestion := g != nil && g.WithinQuestionReplyWindow()
		inReplyWin := g != nil && g.WithinAssistantReplyWindow() && len(strings.Fields(strings.TrimSpace(u.Text))) >= 2
		minIgnoreConf := 0.62
		if inReplyWin && askedQuestion {
			minIgnoreConf = 0.90
		} else if inReplyWin && cpDec.Prediction.Action != "done" && cpDec.Prediction.Confidence >= 0.78 {
			minIgnoreConf = 0.82
		}
		highConfNoActionFiller := cpDec.Prediction.Action == "done" && cpDec.StatusConf >= 0.62 && !askedQuestion
		groundedAction := (cpDec.Prediction.Action == "click" && strings.TrimSpace(cpDec.Prediction.PickedLabel) != "") ||
			(cpDec.Prediction.Action == "run_slot" && strings.TrimSpace(cpDec.Prediction.PickedSlot) != "")
		strongActionOverride := cpDec.Prediction.Action != "done" && cpDec.Prediction.Action != "canvas_act" &&
			cpDec.Prediction.Confidence >= 0.78 && ((groundedAction && cpDec.StatusConf < 0.85) || cpDec.StatusConf < 0.70)
		preserveReply := (ti.runtimeState(u.Host).PendingConfirm && routing.IsBareNegativeReply(u.Text)) ||
			(g != nil && g.ShouldPreserveAsAssistantReply(u.Text, false) && (askedQuestion || (!highConfNoActionFiller && cpDec.StatusConf < 0.85)))
		if u.FilterAmbient && !preserveReply &&
			(highConfNoActionFiller || (((activeRunning && cpDec.StatusConf >= 0.55) || cpDec.StatusConf >= minIgnoreConf) && !strongActionOverride)) {
			if u.Session != nil {
				u.Session.SuppressTurn(effectiveTurnSeq, "ambient")
			}
			ti.emitAmbient(u.Source, "ambient_noise", u.Text, u.Started, !u.FromPartial, privacyPaused, nil)
			return routeOutcome{Status: routeHandled, IgnoredAmbient: true}
		}
		if u.FilterAmbient && activeRunning {
			if cpDec.StatusConf >= 0.55 && !strongActionOverride {
				ti.runner.ExcludeFromMemory(u.Text)
				return routeOutcome{Status: routeHandled, IgnoredAmbient: true}
			}
			if fromPartial {
				return routeOutcome{Status: routeUnhandled}
			}
			if !preserveReply && cpDec.Prediction.Action == "done" && cpDec.Prediction.NeedsReplyP < 0.55 {
				ti.emitAmbient(u.Source, "ambient_noise", u.Text, u.Started, !u.FromPartial, privacyPaused, nil)
				return routeOutcome{Status: routeHandled, IgnoredAmbient: true}
			}
			if out, done := tryAppendOrDrop(2, true, false); done {
				return out
			}
		}
		if fromPartial {
			return routeOutcome{Status: routeUnhandled}
		}
	case clickdriver.ChunkCancelStop:
		if fromPartial && (activeRunning || ti.runtimeState(u.Host).ActiveTurn) {
			return routeOutcome{Status: routeUnhandled}
		}
		ti.handleCancelStop("voice_stop", !isPartialPhase, u.IngressSeq)
		if isPartialPhase {
			return routeOutcome{Status: routeHandled}
		}
		return routeOutcome{Status: routeStale}
	case clickdriver.ChunkReplaceActive:
		if fromPartial && (activeRunning || ti.runtimeState(u.Host).ActiveTurn) {
			return routeOutcome{Status: routeUnhandled}
		}
		if activeRunning && isShorthandRepeatOfActiveGoal(u.Text, snap.activeGoal) {
			log.Printf(
				"[adk-computer-use] decision_chokepoint ignored shorthand repeat %q of richer active goal",
				truncateLog(u.Text, 60),
			)
			return routeOutcome{Status: routeHandled}
		}
		if u.FilterAmbient && activeRunning && !isRisky && cpDec.StatusConf < 0.70 &&
			len(strings.Fields(strings.TrimSpace(u.Text))) <= 5 {
			if ti.runner.AppendActive(u, effectiveTurnSeq, deepReasoning) {
				return routeOutcome{Status: routeHandled}
			}
		}
		if activeRunning {
			ti.runner.Interrupt("voice_stop", scopePreserveConfirms)
		}
		if ti.hub != nil && u.IngressSeq > 0 {
			ti.hub.RecordCommittedIngress(u.IngressSeq)
		}
		if ti.hub != nil && u.Session != nil && effectiveTurnSeq > 0 {
			ti.hub.RecordReplaceTurnSeq(effectiveTurnSeq)
		}
	case clickdriver.ChunkAppendActive, clickdriver.ChunkActNow:
		if u.FilterAmbient && activeRunning && (cpDec.Status == clickdriver.ChunkAppendActive || !pointOnly) {
			if fromPartial && (isRisky || isQuestionDone) {
				return routeOutcome{Status: routeUnhandled}
			} else if isRisky || isQuestionDone {
				ti.runner.Interrupt("voice_stop", scopePreserveConfirms)
				if ti.hub != nil && u.IngressSeq > 0 {
					ti.hub.RecordCommittedIngress(u.IngressSeq)
				}
			} else {
				maxDrop := 0
				if cpDec.Status == clickdriver.ChunkAppendActive {
					maxDrop = 2
				}
				if out, done := tryAppendOrDrop(maxDrop, false, cpDec.Status == clickdriver.ChunkAppendActive); done {
					return out
				}
			}
		}
	}

	if fromPartial &&
		(activeRunning || ti.runtimeState(u.Host).ActiveTurn || cpDec.Prediction.Action == "run_slot" || cpDec.Prediction.Action == "ignore_item") {
		return routeOutcome{Status: routeUnhandled}
	}

	// Natural-language OS blind shortcut classified inside the same chokepoint pass.
	// Never override a confident click on a visible UI control, a deep task, or a Q&A turn.
	confidentClick := cpDec.Prediction.Action == "click" && cpDec.Prediction.Confidence >= 0.80
	if !fromPartial && !activeRunning && !pointOnly && !isRisky && !confidentClick &&
		cpDec.Status == clickdriver.ChunkActNow &&
		cpDec.NeedsDeepReasoning < 0.50 && cpDec.Prediction.NeedsReplyP < 0.50 &&
		cpDec.QuickAction != "" && cpDec.QuickActionProb >= 0.85 && cpDec.Prediction.RiskyProb < 0.30 {
		if hit, ok := fastpath.LookupQuickAction(cpDec.QuickAction); ok {
			cancelBitmap()
			if ti.hub != nil {
				spec.reject(ti.hub, "chokepoint_quick_action")
			}
			if releaseHold != nil {
				releaseHold()
			}
			if u.Session != nil {
				u.Session.SuppressTurn(effectiveTurnSeq, "fastpath")
			}
			if ti.hub != nil {
				if ti.hub.fastpath != nil {
					ti.hub.fastpath.RecordExternalAction(hit)
				}
				// Match Tier-0 fastpath (line 941): non-Live utterances (including macOS
				// composer user_text with empty source) need a user transcript frame.
				if u.Session == nil {
					ti.hub.broadcastAll(map[string]any{
						"type":  "transcript",
						"role":  "user",
						"text":  u.Text,
						"final": true,
					})
				}
				ti.hub.handleFastpathMatchWithSource(ctx, u.Host, hit, u.Text, u.Started, "decisions_chokepoint")
			} else {
				ti.runner.HandleFastpath(ctx, u.Host, hit, u.Text, u.Started)
			}
			return routeOutcome{Status: routeHandled}
		}
	}

	if u.FilterAmbient && ti.hub != nil {
		ti.hub.controller.CancelAll("voice_stop")
		ti.hub.executor.Cancel("voice_stop", actions.PreservePendingConfirms)
	}

	deepReasoning, questionOnly, predPtr, canvasOp := ti.resolveChokepointTurnFields(
		snap, cpDec, pointOnly, activeRunning, fromPartial, privacyPaused, rt.HasPlanner,
	)
	if releaseHold != nil {
		releaseHold()
	}

	// Checkpoint 2: pre-race staleness guard.
	if !ti.stillCurrent(ctx, &u, spec.commitGate()) {
		return abortStale("aborted_before_race")
	}

	// Race parallel 32x20 bitmap decision vs speculative Flash-Lite (production Hub only).
	if ti.hub != nil && bitmapDoneCh != nil && cpDec.Status == clickdriver.ChunkActNow && !deepReasoning &&
		!questionOnly &&
		!isRisky &&
		canvasOp == nil {
		h := ti.hub
		bmPred, bmGotRes := waitBitmapOrSpec(ctx, bitmapDoneCh, spec)
		// Checkpoint 3: post-race staleness guard.
		if !ti.stillCurrent(ctx, &u, spec.commitGate()) {
			return abortStale("bitmap_race_aborted_stale")
		}
		if !activeRunning && h.isUserPlannerTurnActive() {
			cancelBitmap()
			spec.reject(h, "older_user_turn_active")
			if u.FilterAmbient {
				if out, done := tryAppendOrDrop(0, false, false); done {
					return out
				}
			}
			activeRunning = true
		}
		combinedRisky := math.Max(cpDec.Prediction.RiskyProb, bmPred.RiskyProb)
		if !activeRunning && bmGotRes && (h.mailbox == nil || !h.mailbox.HasAutonomousMotion()) &&
			bmPred.Err == nil && bmPred.Action == "click_target" &&
			bmPred.Confidence >= clickdriver.BitmapClickMinConf && combinedRisky < clickdriver.BitmapClickMaxRiskProb {
			bmClick := clickdriver.ClickPrediction{
				Strategy:    clickdriver.BitmapStrategy32x20,
				Action:      "click",
				X:           bmPred.X,
				Y:           bmPred.Y,
				Confidence:  bmPred.Confidence,
				KindProb:    bmPred.KindProb,
				RiskyProb:   combinedRisky,
				XConf:       bmPred.ColConf,
				YConf:       bmPred.RowConf,
				PickedLabel: strings.TrimSpace(u.Text),
				LatencyMs:   bmPred.LatencyMs,
				RenderMs:    bmPred.RenderMs,
				InputTokens: bmPred.InputTokens,
				Calls:       bmPred.Calls,
				RawDetail:   bmPred.RawDetail,
			}
			if bmOp := ti.canvas.BuildCanvasOp(snap.manifest, bitmapFrameID, bmClick, false); bmOp != nil {
				bmOp.FrameHash, bmOp.FrameLumaSig, bmOp.CropHash, bmOp.HasFrameSig = live.ComputeBitmapFrameSig(
					latestBitmapFrame,
					bmPred.X,
					bmPred.Y,
				)
				spec.reject(h, "bitmap_decision_won")
				predPtr, canvasOp = &bmClick, bmOp
				log.Printf(
					"[adk-computer-use] bitmap_decision_won target=%q x=%d y=%d conf=%.2f col=%s(%.2f) row=%s(%.2f) risky=%.2f lat=%.0fms",
					truncateLog(
						u.Text,
						80,
					),
					bmPred.X,
					bmPred.Y,
					bmPred.Confidence,
					bmPred.ColChoice,
					bmPred.ColConf,
					bmPred.RowChoice,
					bmPred.RowConf,
					combinedRisky,
					bmPred.LatencyMs,
				)
			} else {
				cancelBitmap()
			}
		} else {
			cancelBitmap()
		}
	} else {
		cancelBitmap()
	}

	canPromoteSpec := ti.hub != nil && spec != nil && !spec.resolved && !activeRunning &&
		cpDec.Status == clickdriver.ChunkActNow && cpDec.Prediction.Action == "need_planner" &&
		!deepReasoning && !questionOnly && !pointOnly && !isRisky && canvasOp == nil &&
		!spec.gate.Rejected() && !spec.exited.Load() && spec.ctx != nil && spec.ctx.Err() == nil &&
		ti.stillCurrent(ctx, &u, spec.gate)
	if canPromoteSpec {
		if out, handled := ti.hub.promoteSpeculativeFlash(
			ctx,
			u,
			spec,
			pointOnly,
			deepReasoning,
			cpDec.NeedsDeepReasoning,
		); handled {
			return out
		}
		if !ti.stillCurrent(ctx, &u, spec.gate) {
			return abortStale("promote_aborted_stale")
		}
	}

	// Checkpoint 4: final pre-dispatch staleness guard.
	if !ti.stillCurrent(ctx, &u, spec.commitGate()) {
		return abortStale("aborted_before_dispatch")
	}
	if ti.hub != nil {
		spec.reject(ti.hub, "chokepoint_not_promoted")
	}

	if pointOnly && u.Session != nil {
		u.Session.SetPointOnlyTurn(true)
	}
	if u.Session != nil && !rt.FastHandsMode {
		return routeOutcome{Status: routeHandled}
	}
	if fromPartial {
		if g := ti.gate(); g != nil {
			if u.Phase == phaseProbe {
				if g.HasSpeculativeDuplicate(u.Text) {
					log.Printf("[adk-computer-use] voice_live_partial probe skipped speculative duplicate: %q", truncateLog(u.Text, 100))
					return routeOutcome{Status: routeUnhandled}
				}
			} else if g.ConsumeSpeculativeDuplicate(u.Text) {
				log.Printf("[adk-computer-use] voice_live_partial skipped speculative duplicate: %q", truncateLog(u.Text, 100))
				if u.Session != nil {
					u.Session.SuppressTurn(effectiveTurnSeq, "speculative_local_stt")
				}
				return routeOutcome{Status: routeHandled}
			}
		}
	}
	committedGen := ti.runner.DispatchTurn(ctx, turnSpec{
		Host: u.Host, Text: u.Text, TurnSeq: effectiveTurnSeq, Source: u.Source,
		PointOnly: pointOnly, DeepReasoning: deepReasoning, DeepScore: cpDec.NeedsDeepReasoning,
		QuestionOnly: questionOnly, PrecomputedDecision: predPtr, PrecomputedDOMHash: snap.domHash,
		CanvasOp: canvasOp, StartStopEpoch: u.StartStopEpoch, IngressSeq: u.IngressSeq,
	})
	if committedGen == 0 && !ti.stillCurrent(ctx, &u, nil) {
		return routeOutcome{Status: routeStale}
	}
	if fromPartial && committedGen > 0 {
		if g := ti.gate(); g != nil {
			g.RecordServerVoiceExecuted(u.Text)
		}
	}
	return routeOutcome{Status: routeHandled, CommittedGen: committedGen}
}

// hubIngressAdapter is the production adapter wiring Hub to TurnIngress's
// ChokepointPort, CanvasPort, and TurnRunner seams.
type hubIngressAdapter struct {
	h *Hub
}

var (
	_ ChokepointPort = hubIngressAdapter{}
	_ CanvasPort     = hubIngressAdapter{}
	_ TurnRunner     = hubIngressAdapter{}
)

func (a hubIngressAdapter) Enabled() bool {
	return a.h != nil && a.h.decisionsClient != nil && a.h.decisionsClient.Enabled()
}

func (a hubIngressAdapter) CollectBoxes(
	ctx context.Context,
	hc *hostConn,
	activeApp string,
) ([]clickdriver.Box, string, bool, string, string) {
	browserIns, _ := a.h.hostBrowserInspectorAndEpisode(hc)
	return live.CollectDecisionBoxes(ctx, browserIns, a.h.LatestDecisionAXControlsSummary(), activeApp)
}

func (a hubIngressAdapter) VoiceContext(utterance string, running bool, boxes []clickdriver.Box) live.VoiceContext {
	return a.h.voiceContext(utterance, running, boxes)
}

func (a hubIngressAdapter) Evaluate(
	ctx context.Context,
	req clickdriver.ChokepointRequest,
) clickdriver.ChokepointDecision {
	return clickdriver.EvaluateChunkChokepoint(ctx, a.h.decisionsClient, req)
}

func (a hubIngressAdapter) Manifest() jscanvas.Manifest {
	if a.h != nil && a.h.planner != nil {
		if c := a.h.planner.PeekJSCanvas(); c != nil {
			return c.DecisionManifest()
		}
	}
	return jscanvas.Manifest{}
}

func (a hubIngressAdapter) LatestFrameID() int64 {
	if a.h != nil && a.h.mailbox != nil {
		if latest := a.h.mailbox.Latest(); latest != nil {
			return latest.FrameID
		}
	}
	return 0
}

func (a hubIngressAdapter) BuildCanvasOp(
	manifest jscanvas.Manifest,
	frameID int64,
	pred clickdriver.ClickPrediction,
	isPartial bool,
) *jscanvas.DecisionCanvasOp {
	return a.h.buildCanvasOpFromPrediction(manifest, frameID, pred, isPartial)
}

func (a hubIngressAdapter) RetireActivePlan(reason string) {
	a.h.retireActivePlan(reason)
}

func (a hubIngressAdapter) RunSyncTurn(ctx context.Context, spec turnSpec) (live.TurnResult, error) {
	tr, err := a.h.beginTurn(ctx, spec)
	if err != nil {
		return live.TurnResult{}, err
	}
	return tr.runSync()
}

func (a hubIngressAdapter) DispatchTurn(ctx context.Context, spec turnSpec) uint64 {
	return a.h.dispatchAgentTurn(ctx, spec)
}

func (a hubIngressAdapter) AppendActive(u utterance, effectiveTurnSeq uint64, deepReasoning bool) bool {
	if u.Session != nil {
		return a.h.appendActiveVoiceTurn(u, effectiveTurnSeq, deepReasoning)
	}
	return a.h.tryAppendLiveVoiceDirectiveWithDeep(u.Text, deepReasoning)
}

func (a hubIngressAdapter) Interrupt(reason string, scope interruptScope) {
	a.h.interrupt(reason, scope)
}

func (a hubIngressAdapter) HoldMutations() func() {
	if a.h != nil && a.h.executor != nil {
		return a.h.executor.HoldMutations()
	}
	return nil
}

func (a hubIngressAdapter) HandleFastpath(
	ctx context.Context,
	hc *hostConn,
	hit fastpath.Result,
	rawText string,
	started time.Time,
) {
	a.h.handleFastpathMatch(ctx, hc, hit, rawText, started)
}

func (a hubIngressAdapter) ResolvePointControl(label string) bool {
	_, found := a.h.LookupAXControlByLabel(label)
	return found
}

func (a hubIngressAdapter) ExcludeFromMemory(text string) {
	if a.h != nil && a.h.sessionCtx != nil {
		a.h.sessionCtx.ExcludeFromMemory(text)
	}
}

func (a hubIngressAdapter) LinkMemoryText(raw, clean string) {
	if a.h != nil && a.h.sessionCtx != nil {
		a.h.sessionCtx.LinkMemoryText(raw, clean)
	}
}

func (a hubIngressAdapter) OnAmbientIgnored(
	source, reason, text string,
	started time.Time,
	broadcast, privacyPaused bool,
	extraAudit map[string]any,
) {
	a.h.emitAmbientIgnored(source, reason, text, started, broadcast, privacyPaused, extraAudit)
}

func (a hubIngressAdapter) RuntimeState(hc *hostConn) ingressRuntimeState {
	h := a.h
	h.mu.RLock()
	curHost := h.host
	safetyState := h.hostSafetyState
	h.mu.RUnlock()
	if hc == nil {
		hc = curHost
	}
	var activeApp, activeGoal string
	if h.sessionCtx != nil {
		snap := h.sessionCtx.Snapshot()
		activeApp, activeGoal = snap.ActiveApp, snap.ActiveGoal
	}
	st := h.currentSettings()
	wakeMode := h.isWakeWordMode()
	return ingressRuntimeState{
		Host:             hc,
		HasPlanner:       h.planner != nil,
		FastHandsMode:    h.UseFastHandsMode(),
		DirectVoiceMode:  h.UseDirectVoiceMode("voice_live"),
		ActiveTurn:       h.isUserPlannerTurnActive(),
		ActiveTurnID:     h.CurrentTurnID(),
		FastHandsActive:  h.FastHandsActive(),
		PrivacyPaused:    h.isPrivacyPaused(),
		Denylisted:       h.isDenylistedWorkspace(),
		PendingConfirm:   h.hasPendingConfirm(),
		IsOSWorldHost:    h.isOSWorldBridgeHost(hc),
		StopEpoch:        h.stopEpoch.Load(),
		HostSafetyState:  safetyState,
		ActiveApp:        activeApp,
		ActiveGoal:       activeGoal,
		WakeWordMode:     wakeMode,
		WakeWord:         st.WakeWord,
		WakeWindowActive: wakeMode && h.isWakeWindowActiveForSettings(st),
	}
}

func (a hubIngressAdapter) StillCurrent(ctx context.Context, u *utterance, gate *live.TurnCommitGate) bool {
	return u.stillCurrent(a.h, ctx, gate)
}

func (a hubIngressAdapter) InitUtterance(u *utterance) {
	a.h.initUtteranceDefaults(u)
}

func (a hubIngressAdapter) PatchActiveDirective(oldChunk, newChunk string) bool {
	if a.h == nil || a.h.planner == nil || a.h.fastHandsActive.Load() == 0 {
		return false
	}
	return a.h.planner.PatchActiveDirective(oldChunk, newChunk)
}
