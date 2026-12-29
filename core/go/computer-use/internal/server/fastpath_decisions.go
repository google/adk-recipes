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
	"fmt"
	"log"
	"strings"
	"time"
	"unicode"

	"github.com/google/adk-recipes/core/go/computer-use/internal/actions"
	"github.com/google/adk-recipes/core/go/computer-use/internal/decisions/clickdriver"
	"github.com/google/adk-recipes/core/go/computer-use/internal/fastpath"
	"github.com/google/adk-recipes/core/go/computer-use/internal/live"
	"github.com/google/adk-recipes/core/go/computer-use/internal/overlays"
	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/core/go/computer-use/internal/recorder"
	"github.com/google/adk-recipes/core/go/computer-use/internal/routing"
)

const (
	proactivePostTurnCooldown = 3 * time.Second
	maxFastpathQueueLen       = 32
)

type fastpathJob struct {
	ctx      context.Context
	timeout  time.Duration
	deadline time.Time
	cmd      protocol.ActionCommand
	label    string
	onDone   func(actions.Result)
}

func notifyDroppedFastpathJobs(jobs []fastpathJob, reason string) {
	for _, j := range jobs {
		if j.onDone != nil {
			j.onDone(actions.Result{OK: false, Status: "cancelled", Error: reason})
		}
	}
}

func (h *Hub) runFastpathWorker(ctx context.Context) {
	defer close(h.fastpathDone)
	for {
		if ctx.Err() != nil {
			return
		}
		h.fastpathMu.Lock()
		if h.fastpathClosed {
			dropped := h.fastpathQueue
			h.fastpathQueue = nil
			h.fastpathMu.Unlock()
			notifyDroppedFastpathJobs(dropped, "server_shutdown")
			return
		}
		if len(h.fastpathQueue) == 0 {
			h.fastpathMu.Unlock()
			select {
			case <-ctx.Done():
				return
			case <-h.fastpathWake:
				continue
			}
		}
		job := h.fastpathQueue[0]
		h.fastpathQueue[0] = fastpathJob{}
		h.fastpathQueue = h.fastpathQueue[1:]
		if len(h.fastpathQueue) == 0 {
			h.fastpathQueue = h.fastpathQueue[:0]
		}
		if !job.deadline.IsZero() && !time.Now().Before(job.deadline) {
			h.fastpathMu.Unlock()
			if job.onDone != nil {
				job.onDone(actions.Result{OK: false, Status: "cancelled", Error: "fastpath_expired"})
			}
			continue
		}
		baseCtx := job.ctx
		if baseCtx == nil {
			baseCtx = context.Background()
		}
		// Detach from caller cancel so in-flight Tier-0 commands finish after
		// the /host read loop returns, while StopAll/Close cancels via fastpathActiveCancel.
		var (
			execCtx context.Context
			cancel  context.CancelFunc
		)
		if !job.deadline.IsZero() {
			execCtx, cancel = context.WithDeadline(context.WithoutCancel(baseCtx), job.deadline)
		} else {
			execCtx, cancel = context.WithTimeout(context.WithoutCancel(baseCtx), job.timeout)
		}
		h.fastpathActiveCancel = cancel
		h.fastpathMu.Unlock()

		res := h.runFastpathAction(execCtx, job.cmd, job.label)

		h.fastpathMu.Lock()
		h.fastpathActiveCancel = nil
		h.fastpathMu.Unlock()
		cancel()

		if job.onDone != nil {
			job.onDone(res)
		}
	}
}

func (h *Hub) enqueueFastpathJob(job fastpathJob) {
	if h == nil {
		return
	}
	if job.deadline.IsZero() && job.timeout > 0 {
		job.deadline = time.Now().Add(job.timeout)
	}
	if h.fastpathWake == nil {
		go func() {
			baseCtx := job.ctx
			if baseCtx == nil {
				baseCtx = context.Background()
			}
			execCtx, cancel := context.WithDeadline(context.WithoutCancel(baseCtx), job.deadline)
			defer cancel()
			res := h.runFastpathAction(execCtx, job.cmd, job.label)
			if job.onDone != nil {
				job.onDone(res)
			}
		}()
		return
	}
	var dropped []fastpathJob
	h.fastpathMu.Lock()
	if h.fastpathClosed {
		h.fastpathMu.Unlock()
		notifyDroppedFastpathJobs([]fastpathJob{job}, "server_shutdown")
		return
	}
	if len(h.fastpathQueue) >= maxFastpathQueueLen {
		dropped = append(dropped, h.fastpathQueue[0])
		h.fastpathQueue[0] = fastpathJob{}
		h.fastpathQueue = h.fastpathQueue[1:]
	}
	h.fastpathQueue = append(h.fastpathQueue, job)
	h.fastpathMu.Unlock()
	if len(dropped) > 0 {
		notifyDroppedFastpathJobs(dropped, "fastpath_queue_full")
	}
	select {
	case h.fastpathWake <- struct{}{}:
	default:
	}
}

func (h *Hub) clearRouterFrameCache() {}

// voiceContext builds the compact, privacy-gated voice-routing projection of
// SessionContext combined with live hub/desktop runtime flags.
func (h *Hub) voiceContext(utterance string, running bool, boxes []clickdriver.Box) live.VoiceContext {
	if h == nil || h.sessionCtx == nil || h.isPrivacyPaused() {
		return live.VoiceContext{}
	}
	h.mu.RLock()
	safetyState := h.hostSafetyState
	h.mu.RUnlock()

	rt := live.VoiceRuntimeState{
		AgentRunning:   running,
		PendingConfirm: h.hasPendingConfirm(),
		AskedQuestion:  h.utteranceGate != nil && h.utteranceGate.WithinQuestionReplyWindow(),
		SafetyState:    safetyState,
	}
	for _, b := range boxes {
		if b.Focused && !b.Secret && !clickdriver.IsSensitiveControl(b) {
			if lbl := strings.TrimSpace(b.Label); lbl != "" {
				rt.FocusedField = lbl
				break
			}
		}
	}
	if h.desktop != nil {
		ds := h.desktop.Snapshot()
		if !ds.SecureInput && !ds.ScreenLocked {
			if dlg := strings.TrimSpace(ds.DialogText); dlg != "" {
				rt.ModalDialog = recorder.ScrubSecrets(dlg)
			}
			if rt.FocusedField == "" && clickdriver.IsEditableTextRole(ds.AXRole) {
				lbl := strings.TrimSpace(ds.TargetLabel)
				if lbl != "" && !clickdriver.IsSensitiveControl(clickdriver.Box{Role: ds.AXRole, Label: lbl}) {
					rt.FocusedField = lbl
				}
			}
		}
	}
	return h.sessionCtx.VoiceContext(utterance, rt)
}

func (h *Hub) handleFastpathMatch(
	ctx context.Context,
	hc *hostConn,
	hit fastpath.Result,
	rawText string,
	started time.Time,
) {
	h.handleFastpathMatchWithSource(ctx, hc, hit, rawText, started, "")
}

func (h *Hub) handleFastpathMatchWithSource(
	ctx context.Context,
	hc *hostConn,
	hit fastpath.Result,
	rawText string,
	started time.Time,
	source string,
) {
	if hc != nil {
		if h.isStaleHost(hc) {
			return
		}
		ctx = withHostBinding(ctx, hc)
	}
	h.sttShadowGen.Add(1)
	h.setUserIntent(rawText)
	withSource := func(extra map[string]any) map[string]any {
		if source == "" {
			return extra
		}
		if extra == nil {
			extra = make(map[string]any, 1)
		}
		extra["source"] = source
		return extra
	}
	execAsync := func(cmd protocol.ActionCommand, timeout time.Duration, buildExtra func(actionsRes actions.Result) map[string]any) {
		h.cancelActivePlannerTurn("fastpath_preempt")
		h.clearUnpinnedOverlays()
		if cmd.FrameID == 0 {
			if info := h.currentFrameInfo(); info.FrameID > 0 {
				cmd.FrameID = info.FrameID
			}
		}
		// Run off the /host read loop in strict FIFO arrival order so rapid
		// Tier-0 shortcuts never race each other into stale_frame rejections.
		h.enqueueFastpathJob(fastpathJob{
			ctx:     ctx,
			timeout: timeout,
			cmd:     cmd,
			label:   hit.Label,
			onDone: func(res actions.Result) {
				h.emitFastpathTelemetry(hit, rawText, res.OK, res.Status, started, withSource(buildExtra(res)))
			},
		})
	}

	switch hit.Kind {
	case fastpath.KindStop:
		h.StopAll("fastpath_stop")
		h.emitFastpathTelemetry(hit, rawText, true, "ok", started, withSource(nil))

	case fastpath.KindOverlayText:
		h.overlays.ShowText(hit.Text, "", "", h.defaultOverlayFadeS())
		h.broadcastOverlays()
		h.emitFastpathTelemetry(hit, rawText, true, "ok", started, withSource(map[string]any{"overlay_text": hit.Text}))

	case fastpath.KindOverlayClear:
		removed := h.overlays.Clear(nil, false)
		h.broadcastOverlays()
		h.emitFastpathTelemetry(hit, rawText, true, "ok", started, withSource(map[string]any{"removed": removed}))

	case fastpath.KindPointControl:
		ctrl, found := h.LookupAXControlByLabel(hit.Target)
		if !found {
			return
		}
		w, ht := max(ctrl.W, 48), max(ctrl.H, 36)
		if ctrl.W >= 36 {
			w = ctrl.W
		}
		if ctrl.H >= 28 {
			ht = ctrl.H
		}
		_, _ = h.overlays.AddAnnotation(protocol.Annotation{
			ID: fmt.Sprintf("fp-point-%d", h.reqSeq.Add(1)), Kind: protocol.AnnotationCircle,
			X: ctrl.X, Y: ctrl.Y, W: w, H: ht, Label: ctrl.Label, TTLS: h.defaultOverlayFadeS(),
		})
		h.broadcastOverlays()
		h.emitFastpathTelemetry(hit, rawText, true, "ok", started, withSource(map[string]any{
			"target": ctrl.Label, "x": ctrl.X, "y": ctrl.Y, "ax_ref": ctrl.ID,
		}))

	case fastpath.KindShowNumbers:
		controls := h.snapshotAXControls()
		items := make([]overlays.NumberBadge, 0, len(controls))
		for i, c := range controls {
			ref := c.ID
			if ref <= 0 {
				ref = i + 1
			}
			items = append(items, overlays.NumberBadge{Ref: ref, X: c.X, Y: c.Y, W: c.W, H: c.H, Label: c.Label})
		}
		badges := h.overlays.ShowNumberedBadges(items, 20.0)
		// Avoid flashing badges twice on macOS (which renders both overlay snapshots and show_numbers).
		isMac := hc != nil && (strings.EqualFold(hc.platform, "darwin") || strings.EqualFold(hc.platform, "macos"))
		if isMac {
			h.broadcastObservers(map[string]any{"type": "overlay", "snapshot": h.overlays.Snapshot()})
			h.sendHostJSON(map[string]any{"type": "show_numbers", "ttl_s": 20.0, "badges": items})
		} else {
			h.broadcastOverlays()
		}
		h.emitFastpathTelemetry(
			hit,
			rawText,
			true,
			"ok",
			started,
			withSource(map[string]any{"badge_count": len(badges)}),
		)

	case fastpath.KindClickNumber:
		ctrl, found := h.lookupAXControlEntryByRef(hit.Ref)
		if !found {
			h.emitFastpathTelemetry(hit, rawText, false, "not_found", started, withSource(map[string]any{
				"ax_ref": hit.Ref, "error": fmt.Sprintf("control #%d not found in current view", hit.Ref),
			}))
			return
		}
		cmd := protocol.ActionCommand{
			Kind: protocol.ActionClick, Args: map[string]any{"x": ctrl.X, "y": ctrl.Y, "label": ctrl.Label},
			DialogText: ctrl.DialogText, Layer: ctrl.Layer, SkipDedupe: true,
		}
		execAsync(cmd, 5*time.Second, func(res actions.Result) map[string]any {
			return map[string]any{
				"ax_ref": ctrl.ID, "target": ctrl.Label, "x": ctrl.X, "y": ctrl.Y,
				"action_id": res.ActionID, "ax_state_changed": res.AXStateChanged, "error": res.Error,
			}
		})

	case fastpath.KindOpenURL:
		targetURL := strings.TrimSpace(hit.URL)
		if targetURL == "" {
			if raw, ok := hit.Action.Args["url"].(string); ok {
				targetURL = strings.TrimSpace(raw)
			}
		}
		if targetURL == "" {
			h.emitFastpathTelemetry(hit, rawText, false, "error", started, withSource(map[string]any{
				"action": string(protocol.ActionOpenURL), "error": "empty target URL",
			}))
			return
		}
		cmd := protocol.ActionCommand{
			Kind: protocol.ActionOpenURL, Args: map[string]any{"url": targetURL},
			SkipVisualVerify: true, SkipDedupe: true,
		}
		execAsync(cmd, 10*time.Second, func(res actions.Result) map[string]any {
			return map[string]any{"action": string(cmd.Kind), "url": targetURL, "error": res.Error}
		})

	case fastpath.KindAction:
		cmd := hit.CommandForPlatform(hc.platform)
		if !h.allowFullscreenToggle(cmd) {
			log.Printf(
				"[adk-computer-use] fastpath toggle_fullscreen suppressed during settle cooldown (%s)",
				live.FullscreenToggleCooldown,
			)
			h.emitFastpathTelemetry(
				hit,
				rawText,
				true,
				"suppressed_fullscreen_cooldown",
				started,
				withSource(map[string]any{"action": string(cmd.Kind)}),
			)
			return
		}
		cmd.SkipVisualVerify = true
		cmd.SkipDedupe = true
		execAsync(cmd, 10*time.Second, func(res actions.Result) map[string]any {
			return map[string]any{"action": string(cmd.Kind), "error": res.Error}
		})
	}
}

func (h *Hub) matchTier0(text string) (fastpath.Result, axControlEntry, bool) {
	if h.fastpath == nil {
		return fastpath.Result{}, axControlEntry{}, false
	}
	hit, matched := h.fastpath.Match(text)
	if !matched {
		return fastpath.Result{}, axControlEntry{}, false
	}
	if hit.Kind == fastpath.KindPointControl {
		ctrl, found := h.LookupAXControlByLabel(hit.Target)
		if !found {
			return fastpath.Result{}, axControlEntry{}, false
		}
		return hit, ctrl, true
	}
	return hit, axControlEntry{}, true
}

func (h *Hub) handleComposerFocus() {
	h.prewarmPlannerLanes()
	if h.UseDirectVoiceMode("") {
		return
	}
	h.mu.RLock()
	alreadyActive := h.session != nil || h.sessionStartDone != nil
	h.mu.RUnlock()
	if alreadyActive || !h.desiredMuted.Load() {
		// a voice start is already pending or active
		return
	}
	startStopEpoch := h.stopEpoch.Load()
	go func() {
		if h.stopEpoch.Load() != startStopEpoch {
			return
		}
		startCtx, cancel := context.WithTimeout(context.Background(), defaultSessionConnectTimeout)
		defer cancel()
		if err := h.StartSession(startCtx, true); err != nil {
			log.Printf("[adk-computer-use] composer_focus pre-connect skipped: %v", err)
			return
		}
		if h.stopEpoch.Load() != startStopEpoch {
			return
		}
		activeMsg := map[string]any{"type": "session_state", "active": true}
		h.sendHostJSON(activeMsg)
		h.broadcastAll(activeMsg)
	}()
}

func routingSourceFor(source string, filterAmbient bool) string {
	switch strings.ToLower(strings.TrimSpace(source)) {
	case routing.SourceVoiceLive:
		return routing.SourceVoiceLive
	case routing.SourceVoiceSTT, "voice":
		return routing.SourceVoiceSTT
	case routing.SourceVoiceSpeculative:
		return routing.SourceVoiceSpeculative
	case routing.SourceTextTyped, "text", "typed":
		return routing.SourceTextTyped
	default:
		if filterAmbient {
			return routing.SourceVoiceSTT
		}
		return routing.SourceTextTyped
	}
}

func (h *Hub) evaluateUtterance(text, source string, filterAmbient bool) routing.GateDecision {
	return h.evaluateGate(text, source, filterAmbient)
}

func (h *Hub) resolveGateFastpath(hit fastpath.Result) (fastpath.Result, bool) {
	return h.TurnIngress.resolveGateFastpath(hit)
}

func (h *Hub) handleGateSuppressed(
	source, rawText string,
	dec routing.GateDecision,
	started time.Time,
	sess *live.Session,
	turnSeq uint64,
) {
	h.TurnIngress.handleGateSuppressed(source, rawText, dec, started, sess, turnSeq)
}

func (h *Hub) handleSpeculativeVoiceText(ctx context.Context, hc *hostConn, text string) {
	clean := strings.TrimSpace(text)
	if clean == "" || h.fastpath == nil {
		return
	}
	var ok bool
	if clean, ok = h.stripWakeWordForPartial(clean); !ok {
		return
	}
	started := time.Now()
	dec := h.evaluateUtterance(clean, routing.SourceVoiceSpeculative, false)
	if dec.Kind == routing.GateDuplicate {
		log.Printf("[adk-computer-use] speculative stt skipped server-executed duplicate: %q", truncateLog(clean, 100))
		return
	}
	if dec.Kind != routing.GateFastpath {
		return
	}
	hit, ok := h.resolveGateFastpath(dec.FastpathResult)
	if !ok {
		return
	}
	h.recordSpeculativeMatch(clean)
	if h.directAudioActive.Load() {
		h.suppressCurrentDirectAudioUtterance()
	}
	h.mu.RLock()
	sess := h.session
	h.mu.RUnlock()
	if sess != nil {
		sess.SuppressTurn(sess.TurnSeq(), "speculative_local_stt")
	}
	if h.isWakeWordMode() && hit.Kind != fastpath.KindStop {
		h.activateWakeWindow()
	}
	h.handleFastpathMatchWithSource(ctx, hc, hit, clean, started, "speculative_local_stt")
}

func (h *Hub) recordSpeculativeMatch(text string) { h.utteranceGate.RecordSpeculativeExecuted(text) }
func (h *Hub) recordServerVoiceMatch(text string) { h.utteranceGate.RecordServerVoiceExecuted(text) }

func isAssistantRole(role string) bool {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case "computer_use", "assistant", "model":
		return true
	default:
		return false
	}
}

func (h *Hub) recordComputerUseTranscript() {
	h.utteranceGate.NoteAssistantReply("computer_use")
	h.specMu.Lock()
	h.lastComputerUseTranscriptAt = h.clock()
	h.specMu.Unlock()
}

func (h *Hub) recordUserTurnCompleted() {
	h.utteranceGate.NoteAssistantReply("turn_done")
	now := h.clock()
	h.specMu.Lock()
	h.lastComputerUseTranscriptAt = now
	h.lastUserTurnDoneAt = now
	h.specMu.Unlock()
}

func (h *Hub) recordUserTurnReplyOnly() {
	h.utteranceGate.NoteAssistantReply("turn_reply")
	now := h.clock()
	h.specMu.Lock()
	h.lastComputerUseTranscriptAt = now
	h.specMu.Unlock()
}

func (h *Hub) withinProactiveCooldown() (bool, time.Duration) {
	h.specMu.Lock()
	last := h.lastUserTurnDoneAt
	h.specMu.Unlock()
	if last.IsZero() {
		return false, 0
	}
	elapsed := h.clock().Sub(last)
	return elapsed >= 0 && elapsed < proactivePostTurnCooldown, elapsed
}

func (h *Hub) withinAssistantReplyWindow() bool {
	return h.utteranceGate.WithinAssistantReplyWindow()
}

func (h *Hub) shouldPreserveAsAssistantReply(text string) bool {
	if h.hasPendingConfirm() && routing.IsBareNegativeReply(text) {
		return true
	}
	return h.utteranceGate.ShouldPreserveAsAssistantReply(text, h.fastHandsActive.Load() > 0)
}

func addressesOtherPerson(words []string) bool {
	if len(words) < 2 {
		return false
	}
	first := strings.Trim(strings.ToLower(words[0]), ",.!?:;")
	if first != "hey" && first != "hi" && first != "hello" && first != "yo" {
		return false
	}
	switch strings.Trim(strings.ToLower(words[1]), ",.!?:;") {
	case "",
		"computer_use",
		"computeruse",
		"gemini",
		"assistant",
		"computer",
		"there",
		"dad",
		"dan",
		"dave",
		"buddy",
		"dude":
		return false
	default:
		return true
	}
}

func isAddressedToOtherPerson(raw string) bool {
	dec := routing.NewUtteranceGate(nil, nil).Evaluate(routing.UtteranceInput{
		Text: raw, Source: routing.SourceTextTyped, FilterAmbient: true,
	})
	return dec.Kind == routing.GateIgnore && dec.IgnoreReason == routing.IgnoreAddressedToOtherPerson
}

func (h *Hub) isSpeculativeDuplicate(text string) bool { return h.consumeSpeculativeDuplicate(text) }

func (h *Hub) consumeSpeculativeDuplicate(text string) bool {
	return h.utteranceGate.Evaluate(
		routing.UtteranceInput{Text: text, Source: routing.SourceVoiceSTT},
	).Kind == routing.GateDuplicate
}

func (h *Hub) consumeServerVoiceDuplicate(text string) bool {
	return h.utteranceGate.Evaluate(
		routing.UtteranceInput{Text: text, Source: routing.SourceVoiceSpeculative},
	).Kind == routing.GateDuplicate
}

func normalizeSpeculativeText(s string) string {
	s = strings.TrimRightFunc(strings.TrimSpace(s), func(r rune) bool {
		return unicode.IsSpace(r) || strings.ContainsRune(".!?,;:。！？，；", r)
	})
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))
	prevSpace := false
	for _, r := range strings.ToLower(s) {
		if unicode.IsSpace(r) {
			if !prevSpace {
				b.WriteByte(' ')
				prevSpace = true
			}
			continue
		}
		if r == '’' || r == '‘' {
			r = '\''
		}
		b.WriteRune(r)
		prevSpace = false
	}
	return strings.TrimSpace(b.String())
}
