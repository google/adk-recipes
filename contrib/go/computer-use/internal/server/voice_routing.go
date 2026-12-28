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
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/adk-recipes/contrib/go/computer-use/internal/decisions/clickdriver"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/jscanvas"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/live"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/routing"
)

func (h *Hub) dispatchUserText(ctx context.Context, hc *hostConn, text, source string, filterAmbient bool) {
	h.OnFinal(ctx, FinalInput{
		Host:          hc,
		Text:          text,
		Source:        source,
		FilterAmbient: filterAmbient,
		Started:       time.Now(),
	})
}

func (h *Hub) hasDecisionRouting() bool {
	return h.chokepointEnabled()
}

func (h *Hub) handlePartialVoiceTranscript(sess *live.Session, turnSeq uint64, text string) {
	h.OnPartial(PartialInput{Session: sess, TurnSeq: turnSeq, Text: text})
}

func (h *Hub) handlePartialVoiceTranscriptChecked(
	sess *live.Session,
	turnSeq uint64,
	text string,
	staleFn func() bool,
) {
	h.OnPartial(PartialInput{Session: sess, TurnSeq: turnSeq, Text: text, StaleFn: staleFn})
}

func (h *Hub) resetSpeculativePartial(cancelInflight bool) {
	h.ResetPartial(cancelInflight)
}

func (h *Hub) consumeDecisionStreamFinal(turnSeq uint64, clean string) string {
	return h.ConsumeStreamFinal(turnSeq, clean)
}

type utterancePhase int

const (
	phaseFinal utterancePhase = iota
	phasePartial
	phaseProbe
)

type utterance struct {
	Host            *hostConn
	Session         *live.Session
	TurnSeq         uint64
	StartStopEpoch  uint64
	IngressSeq      uint64
	InitSafetyState string
	Text            string
	Source          string
	Started         time.Time
	Phase           utterancePhase
	FromPartial     bool
	FilterAmbient   bool
	StillCurrentFn  func() bool
	EarlySTTWav     []byte
	EarlySTTPCM     int
}

type routeStatus int

const (
	routeUnhandled routeStatus = iota
	routeHandled
	routeStale
)

type routeOutcome struct {
	Status         routeStatus
	CommittedGen   uint64
	IgnoredAmbient bool
	RouterErr      bool
}

// stillCurrent is the single source of truth for whether an in-flight utterance
// may still mutate state, promote speculation, or dispatch a turn.
func (u *utterance) stillCurrent(h *Hub, ctx context.Context, specGate *live.TurnCommitGate) bool {
	if h == nil || u == nil || (ctx != nil && ctx.Err() != nil) {
		return false
	}
	if h.stopEpoch.Load() != u.StartStopEpoch {
		return false
	}
	if u.IngressSeq > 0 && h.CommittedIngressSeq() > u.IngressSeq {
		return false
	}
	h.mu.RLock()
	safetyState := h.hostSafetyState
	h.mu.RUnlock()
	if (u.InitSafetyState != "yielded" && safetyState == "yielded") ||
		(u.InitSafetyState != "stopped" && safetyState == "stopped") {
		return false
	}
	if specGate != nil && specGate.Rejected() {
		reason := specGate.Reason()
		if reason == "user_yielded" || isStopCommitGateReason(reason) {
			return false
		}
		if isSupersededCommitGateReason(reason) {
			// Allow a newer utterance whose idle speculation was rejected when an
			// older user turn became active while this utterance was in chokepoint.
			if reason != "superseded" || (u.IngressSeq != 0 && h.CommittedIngressSeq() > u.IngressSeq) {
				return false
			}
		}
	}
	if u.Session != nil {
		if !h.isCurrentSession(u.Session) {
			return false
		}
		if u.TurnSeq > 0 {
			if u.Phase != phaseFinal {
				if !partialTurnSeqMatches(u.TurnSeq, u.Session.TurnSeq()) {
					return false
				}
			} else if !h.UseFastHandsMode() && u.Session.TurnSeq() != u.TurnSeq {
				return false
			}
		}
	}
	if u.Phase == phaseFinal && u.TurnSeq > 0 && h.IsStaleTurnSeq(u.TurnSeq) {
		return false
	}
	if u.StillCurrentFn != nil && !u.StillCurrentFn() {
		return false
	}
	return true
}

func (h *Hub) initUtteranceDefaults(u *utterance) {
	if u.Started.IsZero() {
		u.Started = time.Now()
	}
	if u.IngressSeq == 0 {
		u.IngressSeq = h.NextIngressSeq()
	}
	if u.InitSafetyState == "" {
		h.mu.RLock()
		u.InitSafetyState = h.hostSafetyState
		h.mu.RUnlock()
	}
}

func (h *Hub) emitAmbientIgnored(
	source, reason, text string,
	started time.Time,
	broadcast bool,
	privacyPaused bool,
	extraAudit map[string]any,
) {
	latencyMs := float64(time.Since(started).Microseconds()) / 1000.0
	auditSource := source
	if auditSource == "" {
		auditSource = "ambient_filter"
	}
	auditPayload := map[string]any{"source": auditSource, "latency_ms": latencyMs, "len": len(text)}
	if reason != "" && reason != "ambient_noise" {
		auditPayload["reason"] = reason
	}
	for k, v := range extraAudit {
		auditPayload[k] = v
	}
	auditMsg := "suppressed ambient chatter"
	switch reason {
	case "router_unavailable":
		auditMsg = "suppressed ambient voice while router unavailable"
	case "non_action_reaction":
		auditMsg = "suppressed non-action voice reaction"
	}
	_, _ = h.store.RecordAudit("ambient_ignored", auditMsg, auditPayload)
	h.sessionCtx.ExcludeFromMemory(text)
	if !broadcast {
		return
	}
	payload := map[string]any{
		"type":       "ambient_ignored",
		"source":     auditSource,
		"reason":     reason,
		"latency_ms": latencyMs,
	}
	if !privacyPaused && (h.sessionCtx == nil || !h.sessionCtx.Snapshot().Denylisted) {
		payload["text"] = truncateLog(text, 80)
	}
	h.broadcastAll(payload)
}

func (h *Hub) routeUserTextWithDecisions(
	ctx context.Context,
	hc *hostConn,
	text string,
	filterAmbient bool,
	source string,
	started time.Time,
) {
	h.OnFinal(ctx, FinalInput{
		Host:          hc,
		Text:          text,
		Source:        source,
		FilterAmbient: filterAmbient,
		Started:       started,
		SkipGate:      true,
	})
}

func isContinuousWatchGoal(goal string) bool {
	low := strings.ToLower(strings.TrimSpace(goal))
	if low == "" {
		return false
	}
	for _, kw := range []string{
		"watch", "monitor", "wait until", "stay on", "if any", "once ",
		"when ", "appears", "turns green", "keep track", "keep score", "play ",
	} {
		if strings.Contains(low, kw) {
			return true
		}
	}
	return false
}

func (h *Hub) routeViaSingleDecisionChokepoint(
	ctx context.Context,
	hc *hostConn,
	sess *live.Session,
	turnSeq uint64,
	startStopEpoch uint64,
	text string,
	filterAmbient bool,
	source string,
	started time.Time,
) bool {
	out := h.routeUtterance(
		ctx,
		utterance{
			Host:           hc,
			Session:        sess,
			TurnSeq:        turnSeq,
			StartStopEpoch: startStopEpoch,
			Text:           text,
			Source:         source,
			Started:        started,
			FilterAmbient:  filterAmbient,
		},
	)
	return out.Status != routeUnhandled
}

func (h *Hub) routeViaSingleDecisionChokepointWithPartial(
	ctx context.Context,
	hc *hostConn,
	sess *live.Session,
	turnSeq uint64,
	startStopEpoch uint64,
	text string,
	filterAmbient bool,
	source string,
	started time.Time,
	isPartial bool,
	fromPartialStream bool,
	isProbe bool,
	stillCurrentFn func() bool,
) (bool, bool) {
	routed, stale, _ := h.routeViaSingleDecisionChokepointWithPartialGen(
		ctx,
		hc,
		sess,
		turnSeq,
		startStopEpoch,
		text,
		filterAmbient,
		source,
		started,
		isPartial,
		fromPartialStream,
		isProbe,
		stillCurrentFn,
	)
	return routed, stale
}

func (h *Hub) routeViaSingleDecisionChokepointWithPartialGen(
	ctx context.Context,
	hc *hostConn,
	sess *live.Session,
	turnSeq uint64,
	startStopEpoch uint64,
	text string,
	filterAmbient bool,
	source string,
	started time.Time,
	isPartial bool,
	fromPartialStream bool,
	isProbe bool,
	stillCurrentFn func() bool,
) (bool, bool, uint64) {
	phase := phaseFinal
	if isProbe {
		phase = phaseProbe
	} else if isPartial {
		phase = phasePartial
	}
	out := h.routeUtterance(
		ctx,
		utterance{
			Host:           hc,
			Session:        sess,
			TurnSeq:        turnSeq,
			StartStopEpoch: startStopEpoch,
			Text:           text,
			Source:         source,
			Started:        started,
			Phase:          phase,
			FromPartial:    fromPartialStream,
			FilterAmbient:  filterAmbient,
			StillCurrentFn: stillCurrentFn,
		},
	)
	return out.Status == routeHandled, out.Status == routeStale, out.CommittedGen
}

// isShorthandRepeatOfActiveGoal reports true only when utterance is a short,
// non-negated, contiguous word-boundary substring of a much richer active goal.
func isShorthandRepeatOfActiveGoal(utterance, activeGoal string) bool {
	uClean, gClean := strings.TrimSpace(utterance), strings.TrimSpace(activeGoal)
	if uClean == "" || gClean == "" || len(gClean) < 2*len(uClean) || hasClausePrefixNegationOrCorrection(uClean) {
		return false
	}
	normWords := func(s string) ([]string, bool) {
		toks := tokenizeStreamWords(s)
		out := make([]string, 0, len(toks))
		hasSubstantive := false
		for _, t := range toks {
			if t.norm != "" {
				out = append(out, t.norm)
				if len([]rune(t.norm)) >= 4 {
					hasSubstantive = true
				}
			}
		}
		return out, hasSubstantive
	}
	uWords, hasSubstantive := normWords(uClean)
	if len(uWords) < 1 || len(uWords) > 6 || !hasSubstantive {
		return false
	}
	gWords, _ := normWords(gClean)
	if len(gWords) < len(uWords) {
		return false
	}
	return strings.Contains(" "+strings.Join(gWords, " ")+" ", " "+strings.Join(uWords, " ")+" ")
}

type speculativeTurnResult struct {
	res live.TurnResult
	err error
}

type speculativeTurnHandle struct {
	gate             *live.TurnCommitGate
	ctx              context.Context
	cancel           context.CancelFunc
	promoteCh        chan *turnRun
	resultCh         chan speculativeTurnResult
	actionReadyCh    chan struct{}
	doneCh           chan struct{}
	exited           *atomic.Bool
	resolved         bool
	directMode       bool
	supportsRunShell bool
	startedAt        time.Time
}

func (s *speculativeTurnHandle) commitGate() *live.TurnCommitGate {
	if s == nil {
		return nil
	}
	return s.gate
}

func (s *speculativeTurnHandle) reject(h *Hub, reason string) {
	if s == nil || s.gate == nil || s.resolved {
		return
	}
	s.resolved = true
	h.clearSpeculative(s.gate)
	s.gate.Reject(reason)
	if s.cancel != nil {
		s.cancel()
	}
	if s.promoteCh != nil {
		close(s.promoteCh)
	}
}

func (h *Hub) launchSpeculativeTurn(
	ctx context.Context,
	hc *hostConn,
	text string,
	directMode, skipDecisionGate bool,
) *speculativeTurnHandle {
	gate := live.NewTurnCommitGate()
	specInbox := live.NewTurnInbox(false)
	parentCtx := context.Background()
	if directMode && ctx != nil {
		parentCtx = ctx
	}
	sCtx, sCancel := context.WithTimeout(parentCtx, h.fastHandsTurnTimeout())
	if !h.tryRegisterSpeculative(gate, sCancel, specInbox) {
		sCancel()
		return nil
	}
	s := &speculativeTurnHandle{
		gate: gate, ctx: sCtx, cancel: sCancel,
		actionReadyCh: make(chan struct{}), doneCh: make(chan struct{}),
		exited: &atomic.Bool{}, directMode: directMode,
		supportsRunShell: h.hostSupportsRunShell(hc), startedAt: time.Now(),
	}
	if directMode {
		s.resultCh = make(chan speculativeTurnResult, 1)
	} else {
		s.promoteCh = make(chan *turnRun, 1)
	}
	var actionReadyOnce, doneOnce sync.Once
	markActionReady := func() { actionReadyOnce.Do(func() { close(s.actionReadyCh) }) }
	markDone := func() { doneOnce.Do(func() { close(s.doneCh) }) }
	specOpts := h.buildTurnOptions(hc, turnSpec{
		Origin: originUserFastHands, CommitGate: gate, Inbox: specInbox,
		OnSpeculativeActionReady: markActionReady, SkipDecisionGate: skipDecisionGate,
	}, false, false, nil)
	ta := h.planner
	go func() {
		defer func() {
			s.exited.Store(true)
			markDone()
			sCancel()
		}()
		res, err := ta.RunTurnWithOptions(sCtx, text, specOpts)
		gate.Reject("speculative_exited")
		if !gate.Approved() {
			s.exited.Store(true)
			h.clearSpeculative(gate)
			return
		}
		if directMode {
			s.resultCh <- speculativeTurnResult{res: res, err: err}
			return
		}
		if tr, ok := <-s.promoteCh; ok && tr != nil {
			tr.finish(res, err)
		}
	}()
	return s
}

// stripActiveGoalBoilerplate removes the internal " | Live user updates (...):"
// framing from ActiveGoal so boilerplate words like "later" never pollute
// priorIntent grounding while preserving real user updates.
func stripActiveGoalBoilerplate(goal string) string {
	goal = strings.TrimSpace(goal)
	const marker = " | Live user updates"
	if idx := strings.Index(goal, marker); idx >= 0 {
		base := strings.TrimSpace(goal[:idx])
		rest := goal[idx+len(marker):]
		if colon := strings.Index(rest, ":"); colon >= 0 {
			if updates := strings.TrimSpace(rest[colon+1:]); updates != "" {
				return strings.TrimSpace(base + " " + updates)
			}
		}
		return base
	}
	return goal
}

func (h *Hub) activeTurnPriorIntent() string {
	if h == nil {
		return ""
	}
	if h.sessionCtx != nil {
		if goal := stripActiveGoalBoilerplate(h.sessionCtx.Snapshot().ActiveGoal); goal != "" {
			return goal
		}
	}
	h.mu.RLock()
	last := strings.TrimSpace(h.lastUserIntent)
	h.mu.RUnlock()
	if last != "" {
		return stripActiveGoalBoilerplate(last)
	}
	return stripActiveGoalBoilerplate(h.currentUserIntent())
}

func (h *Hub) appendActiveVoiceTurn(u utterance, effectiveTurnSeq uint64, deepReasoning bool) bool {
	if u.Session != nil && u.Phase == phaseFinal && len(u.EarlySTTWav) > 0 && h.sttShadowEnabled() {
		// Read the committed active goal / lastUserIntent BEFORE Live's input
		// transcription overwrote sess.UserIntent() with u.Text itself.
		priorIntent := h.activeTurnPriorIntent()
		capturedTurnGen := h.CurrentGen()
		if inbox, entryID, ok := h.tryAppendLiveVoiceDirectiveWithInbox(u.Text, deepReasoning, false); ok {
			u.Session.SuppressTurn(effectiveTurnSeq, "fast_hands_append")
			h.launchAsyncAppendSTTShadow(
				effectiveTurnSeq,
				capturedTurnGen,
				inbox,
				entryID,
				u.Text,
				priorIntent,
				deepReasoning,
				u.EarlySTTWav,
				u.EarlySTTPCM,
			)
			return true
		}
		return false
	}
	if h.tryAppendLiveVoiceDirectiveWithDeep(u.Text, deepReasoning) {
		if u.Session != nil && u.Phase == phaseFinal {
			u.Session.SuppressTurn(effectiveTurnSeq, "fast_hands_append")
		}
		return true
	}
	return false
}

func (h *Hub) routeUtterance(ctx context.Context, u utterance) routeOutcome {
	return h.TurnIngress.routeUtterance(ctx, u)
}

func waitBitmapOrSpec(
	ctx context.Context,
	bitmapDoneCh <-chan clickdriver.BitmapGridPrediction,
	spec *speculativeTurnHandle,
) (clickdriver.BitmapGridPrediction, bool) {
	select {
	case bm := <-bitmapDoneCh:
		return bm, true
	default:
	}
	bmTimer := time.NewTimer(1200 * time.Millisecond)
	defer bmTimer.Stop()
	if spec != nil {
		select {
		case bm := <-bitmapDoneCh:
			return bm, true
		case <-spec.actionReadyCh:
			return clickdriver.BitmapGridPrediction{}, false
		case <-spec.doneCh:
			select {
			case bm := <-bitmapDoneCh:
				return bm, true
			case <-bmTimer.C:
			case <-ctx.Done():
			}
			return clickdriver.BitmapGridPrediction{}, false
		case <-bmTimer.C:
		case <-ctx.Done():
		}
		return clickdriver.BitmapGridPrediction{}, false
	}
	select {
	case bm := <-bitmapDoneCh:
		return bm, true
	case <-bmTimer.C:
	case <-ctx.Done():
	}
	return clickdriver.BitmapGridPrediction{}, false
}

func (h *Hub) promoteSpeculativeFlash(
	ctx context.Context,
	u utterance,
	spec *speculativeTurnHandle,
	pointOnly, deepReasoning bool,
	deepScore float64,
) (routeOutcome, bool) {
	promoSess := u.Session
	if promoSess == nil {
		h.mu.RLock()
		promoSess = h.session
		h.mu.RUnlock()
	}
	promoTurnSeq := u.TurnSeq
	if promoSess != nil {
		promoTurnSeq = max(promoTurnSeq, promoSess.TurnSeq())
	}
	h.maybeAutoResumeYieldedHost()
	h.ensureRecorder()
	_ = h.lastAXRoutedFrameID.Swap(0)
	lease, promoted := h.tryPromoteSpeculativeWithIngress(
		promoTurnSeq,
		u.IngressSeq,
		strings.TrimSpace(u.Text),
		spec.gate,
		spec.cancel,
		false,
	)
	if !promoted {
		return routeOutcome{}, false
	}
	spec.resolved = true
	savedMs := float64(time.Since(spec.startedAt).Microseconds()) / 1000.0
	modeLabel := "async"
	origin := originUserFastHands
	if spec.directMode {
		modeLabel, origin = "sync", originUserDirectVoice
	}
	log.Printf(
		"[adk-computer-use] speculative_flash_promoted (saved_chokepoint_ms=%.0f mode=%s turn=%d)",
		savedMs,
		modeLabel,
		promoTurnSeq,
	)
	h.recordEvent(
		"speculative_flash_promoted",
		map[string]any{"saved_chokepoint_ms": savedMs, "mode": modeLabel, "turn_seq": promoTurnSeq},
	)
	tr, beginErr := h.beginTurn(ctx, turnSpec{
		Origin: origin, Host: u.Host, Text: u.Text, TurnSeq: promoTurnSeq, IngressSeq: u.IngressSeq,
		StartStopEpoch: u.StartStopEpoch, Source: u.Source, PointOnly: pointOnly,
		DeepReasoning: deepReasoning, DeepScore: deepScore, InitialFrameFresh: true,
		SkipCancelPrior: true, ExistingLease: &lease, ExistingCtx: spec.ctx,
	})
	if beginErr != nil {
		if spec.promoteCh != nil {
			close(spec.promoteCh)
		}
		return routeOutcome{Status: routeStale}, true
	}
	committedGen := tr.lease.Gen()
	if spec.directMode {
		out := <-spec.resultCh
		tr.finish(out.res, out.err)
		return routeOutcome{Status: routeHandled, CommittedGen: committedGen}, true
	}
	spec.promoteCh <- tr
	return routeOutcome{Status: routeHandled, CommittedGen: committedGen}, true
}

func (h *Hub) buildCanvasOpFromPrediction(
	manifest jscanvas.Manifest,
	frameID int64,
	pred clickdriver.ClickPrediction,
	isPartial bool,
) *jscanvas.DecisionCanvasOp {
	if manifest.Epoch == 0 && h.planner != nil &&
		(pred.Action == "click" || pred.Action == "scroll_down" || pred.Action == "scroll_up") {
		if c := h.planner.JSCanvas(); c != nil {
			manifest.Epoch = c.DecisionManifest().Epoch
		}
	}
	op, _ := live.GateDecision(live.DecisionGateInput{
		Mode: live.DecisionGateIngress, Manifest: manifest, FrameID: frameID,
		Prediction: pred, FromPartial: isPartial,
	})
	return op
}

func (h *Hub) forwardUserTextToLive(ctx context.Context, hc *hostConn, text string, pointOnly bool) {
	h.mu.RLock()
	sess := h.session
	h.mu.RUnlock()
	if sess == nil {
		startCtx, cancel := context.WithTimeout(context.Background(), defaultSessionConnectTimeout)
		err := h.StartSession(startCtx, true)
		cancel()
		if err != nil {
			h.broadcastAll(map[string]any{"type": "error", "message": err.Error()})
			return
		}
		activeMsg := map[string]any{"type": "session_state", "active": true}
		if hc != nil {
			_ = hc.sendJSON(ctx, activeMsg)
		}
		h.broadcastAll(activeMsg)
		h.mu.RLock()
		sess = h.session
		h.mu.RUnlock()
		if sess == nil {
			h.broadcastAll(map[string]any{"type": "error", "message": "no active session"})
			return
		}
		micMsg := map[string]any{"type": "mic_state", "muted": sess.IsMuted()}
		if hc != nil {
			_ = hc.sendJSON(ctx, micMsg)
		}
		h.broadcastAll(micMsg)
	}
	if pointOnly {
		sess.SetPointOnlyTurn(true)
	}
	if err := sess.SendUserText(text); err != nil {
		h.broadcastAll(map[string]any{"type": "error", "message": err.Error()})
		return
	}
	h.broadcastAll(map[string]any{"type": "transcript", "role": "user", "text": text, "final": true})
}

// routeVoiceTranscript runs Tier-0 local fastpath (<10us) and the unified
// EvaluateChunkChokepoint pipeline on finalized voice transcripts via TurnIngress.
func (h *Hub) routeVoiceTranscript(sess *live.Session, turnSeq uint64, text string) {
	if strings.TrimSpace(text) == "" || sess == nil || turnSeq == 0 {
		return
	}
	h.voiceRoutingPending.Add(1)
	defer func() {
		if h.voiceRoutingPending.Add(-1) == 0 {
			h.notifyCanvasStageWatcher()
		}
	}()
	h.OnFinal(context.Background(), FinalInput{
		Session:       sess,
		TurnSeq:       turnSeq,
		Text:          text,
		Source:        routing.SourceVoiceLive,
		FilterAmbient: true,
	})
}

// hasVoiceRouterFailureCorroboration reports whether an ambient-filtered voice
// utterance has independent intent corroboration (PTT, wake window, or 12s reply window).
func (h *Hub) hasVoiceRouterFailureCorroboration() bool {
	if h == nil {
		return false
	}
	st := h.currentSettings()
	if st.PushToTalk {
		return true
	}
	if st.VoiceActivation == protocol.VoiceActivationWakeWord && h.isWakeWindowActiveForSettings(st) {
		return true
	}
	return h.withinAssistantReplyWindow()
}

func isStopCommitGateReason(reason string) bool {
	return reason != "" &&
		(strings.Contains(reason, "stop") || reason == "session_reset" || reason == "server_shutdown")
}

func isSupersededCommitGateReason(reason string) bool {
	return reason == "superseded" || reason == "new_user_turn"
}

func (h *Hub) canSpeculateVisualTurn(hc *hostConn) bool {
	if h == nil || h.isPrivacyPaused() || h.isOSWorldBridgeHost(hc) {
		return false
	}
	if h.sessionCtx != nil {
		sc := h.sessionCtx.Snapshot()
		if sc.Denylisted || sc.SecureInput || sc.ScreenLocked {
			return false
		}
	}
	return true
}

func speculativeTurnEnabledFromValue(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "0", "false", "off", "no":
		return false
	default:
		return true
	}
}

func (h *Hub) speculativeTurnEnabled() bool {
	var ov *string
	if h != nil {
		ov = h.speculativeTurnOverride
	}
	return speculativeTurnEnabledFromValue(hubEnvOrOverride(ov, "ADK_COMPUTER_USE_SPECULATIVE_TURN"))
}

func shouldLaunchSpeculativeTurn(raw string) bool {
	clean := strings.TrimSpace(raw)
	if clean == "" || strings.HasSuffix(clean, "?") || strings.HasSuffix(clean, "？") {
		return false
	}
	words := strings.Fields(clean)
	if len(words) < 2 && len([]rune(clean)) < 8 {
		return false
	}
	if isVoiceNoiseHallucination(clean) || isBareAcknowledgementFiller(clean) || isAddressedToOtherPerson(clean) ||
		addressesOtherPerson(words) {
		return false
	}
	return true
}

func (h *Hub) markSTTRingTurnBoundary() {
	if h == nil {
		return
	}
	h.sttShadowMu.Lock()
	ring := h.sttShadowRing
	h.sttShadowMu.Unlock()
	if ring != nil {
		ring.MarkTurnBoundary()
	}
}

func (h *Hub) allowFullscreenToggle(cmd protocol.ActionCommand) bool {
	if h == nil || !live.IsFullscreenToggleCommand(cmd) {
		return true
	}
	now := h.clock()
	h.fullscreenToggleMu.Lock()
	if !h.lastFullscreenToggleAt.IsZero() && now.Sub(h.lastFullscreenToggleAt) < live.FullscreenToggleCooldown {
		h.fullscreenToggleMu.Unlock()
		return false
	}
	h.lastFullscreenToggleAt = now
	h.fullscreenToggleMu.Unlock()
	if h.planner != nil {
		h.planner.RecordFullscreenToggle()
	}
	return true
}

var nonActionableMidTurnParticles = map[string]struct{}{
	"a":         {},
	"an":        {},
	"the":       {},
	"this":      {},
	"that":      {},
	"these":     {},
	"those":     {},
	"should":    {},
	"would":     {},
	"could":     {},
	"might":     {},
	"may":       {},
	"must":      {},
	"will":      {},
	"shall":     {},
	"can":       {},
	"is":        {},
	"are":       {},
	"was":       {},
	"were":      {},
	"be":        {},
	"been":      {},
	"being":     {},
	"have":      {},
	"has":       {},
	"had":       {},
	"do":        {},
	"does":      {},
	"did":       {},
	"and":       {},
	"or":        {},
	"but":       {},
	"if":        {},
	"then":      {},
	"because":   {},
	"so":        {},
	"than":      {},
	"as":        {},
	"of":        {},
	"to":        {},
	"in":        {},
	"on":        {},
	"at":        {},
	"by":        {},
	"for":       {},
	"with":      {},
	"from":      {},
	"into":      {},
	"about":     {},
	"just":      {},
	"really":    {},
	"very":      {},
	"quite":     {},
	"maybe":     {},
	"perhaps":   {},
	"actually":  {},
	"basically": {},
	"probably":  {},
	"literally": {},
	"honestly":  {},
	"well":      {},
	"like":      {},
	"almost":    {},
	"even":      {},
	"still":     {},
	"already":   {},
	"yet":       {},
	"also":      {},
	"too":       {},
	"only":      {},
	"i":         {},
	"you":       {},
	"we":        {},
	"they":      {},
	"he":        {},
	"she":       {},
	"it":        {},
	"me":        {},
	"us":        {},
	"them":      {},
	"my":        {},
	"your":      {},
	"our":       {},
	"their":     {},
}

func isNonActionableMidTurnFragment(text string) bool {
	fields := strings.Fields(strings.ToLower(strings.TrimSpace(text)))
	if len(fields) != 1 {
		return false
	}
	tok := strings.Trim(fields[0], ".,!?;:\"'`()[]{}-–—…")
	if tok == "" {
		return true
	}
	_, ok := nonActionableMidTurnParticles[tok]
	return ok
}

func (h *Hub) tryAppendLiveVoiceDirective(text string) bool {
	return h.tryAppendLiveVoiceDirectiveWithDeep(text, false)
}

func (h *Hub) tryAppendLiveVoiceDirectiveWithDeep(text string, deepReasoning bool) bool {
	_, _, ok := h.tryAppendLiveVoiceDirectiveWithInbox(text, deepReasoning, true)
	return ok
}

func (h *Hub) tryAppendLiveVoiceDirectiveWithInbox(
	text string,
	deepReasoning, cancelPreTTFT bool,
) (*live.TurnInbox, live.InboxEntryID, bool) {
	if h == nil || h.planner == nil {
		return nil, 0, false
	}
	clean := strings.TrimSpace(text)
	if clean == "" || isNonActionableMidTurnFragment(clean) {
		return nil, 0, false
	}
	inbox := h.ActiveInbox()
	entryID, ok := inbox.Append(clean, live.AppendDirectiveOptions{
		DeepReasoning:     deepReasoning,
		SkipPreTTFTCancel: !cancelPreTTFT,
	})
	if !ok {
		return nil, 0, false
	}
	cumulativeIntent := clean
	base := strings.TrimSpace(h.currentUserIntent())
	if base == "" && h.sessionCtx != nil {
		base = strings.TrimSpace(h.sessionCtx.Snapshot().ActiveGoal)
	}
	if base != "" {
		if strings.Contains(strings.ToLower(base), strings.ToLower(clean)) {
			cumulativeIntent = base
		} else {
			cumulativeIntent = base + " " + clean
		}
	}
	h.setUserIntent(cumulativeIntent)
	if h.sessionCtx != nil && h.ActiveInbox() == inbox {
		h.sessionCtx.ExtendGoal(cumulativeIntent)
	}
	if !h.isPrivacyPaused() && h.planner != nil {
		if c := h.planner.PeekJSCanvas(); c != nil {
			c.AppendNote(jscanvas.ProducerUserAppend, "user", clean)
		}
	}
	h.broadcastAll(map[string]any{"type": "transcript", "role": "user", "text": clean, "final": true})
	log.Printf("[adk-computer-use] live_voice_append -> injected into active Planner: %q", truncateLog(clean, 90))
	h.recordEvent("live_voice_append", map[string]any{"text": clean})
	return inbox, entryID, true
}

func isBareAcknowledgementFiller(raw string) bool {
	dec := routing.NewUtteranceGate(nil, nil).Evaluate(routing.UtteranceInput{
		Text: raw, Source: routing.SourceTextTyped, FilterAmbient: true,
	})
	return dec.Kind == routing.GateIgnore &&
		(dec.IgnoreReason == routing.IgnoreBareFiller || dec.IgnoreReason == routing.IgnoreVoiceNoise)
}

func isThinkingOutLoudHesitation(raw string) bool { return isBareAcknowledgementFiller(raw) }

func (h *Hub) shouldIgnoreBareVoiceFiller(text string) bool {
	if h.hasPendingConfirm() {
		return false
	}
	dec := routing.NewUtteranceGate(nil, nil).Evaluate(routing.UtteranceInput{
		Text: text, Source: routing.SourceTextTyped, FilterAmbient: true,
	})
	return dec.Kind == routing.GateIgnore &&
		(dec.IgnoreReason == routing.IgnoreBareFiller || dec.IgnoreReason == routing.IgnoreVoiceNoise)
}

func (h *Hub) fastHandsTurnTimeout() time.Duration {
	if h.hostSupportsRunShell(nil) {
		return 20*time.Minute + 15*time.Second
	}
	return 10*time.Minute + 15*time.Second
}

func (h *Hub) releaseFastHandsLease(lease TurnLease) {
	h.releaseFastHandsLeaseWithOptions(lease, true)
}

func (h *Hub) releaseFastHandsLeaseWithOptions(lease TurnLease, notifyWatcher bool) {
	if lease.Release() {
		h.mu.Lock()
		curSess := h.session
		if h.mode == "acting" {
			if curSess != nil || h.isDirectVoiceListening() {
				h.mode = "observing"
			} else {
				h.mode = "idle"
			}
		}
		h.mu.Unlock()
		h.broadcastStateWithThinking(false)
		if curSess != nil {
			if fnl := curSess.Funnel(); fnl != nil {
				fnl.SetToolRunning(false)
				hasPendingConfirm := h.executor != nil && h.executor.PendingConfirmCount() > 0
				hasPendingGate := h.controller != nil && len(h.controller.Pending()) > 0
				if !hasPendingConfirm && !hasPendingGate {
					fnl.FlushPending()
				}
			}
		}
		if !lease.IsBackground() {
			h.touchCanvasStageWatcherActivity()
		}
		if notifyWatcher {
			h.notifyCanvasStageWatcher()
		}
	}
}
