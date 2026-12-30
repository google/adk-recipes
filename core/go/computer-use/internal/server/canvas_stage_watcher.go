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
	"fmt"
	"log"
	"math/bits"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/adk-recipes/core/go/computer-use/internal/decisions/clickdriver"
	"github.com/google/adk-recipes/core/go/computer-use/internal/jscanvas"
	"github.com/google/adk-recipes/core/go/computer-use/internal/live"
	"github.com/google/adk-recipes/core/go/computer-use/internal/safety"
)

const (
	canvasWatcherMinInterval         = 200 * time.Millisecond
	canvasWatcherMaxBackoff          = 1500 * time.Millisecond
	canvasWatcherStaticHeartbeat     = 2 * time.Second
	canvasWatcherIdleTTL             = 10 * time.Minute
	canvasWatcherRefreshTimeout      = 500 * time.Millisecond
	canvasWatcherMinHammingBits      = 2
	canvasWatcherSnapBackHammingBits = 6
	canvasWatcherTokenBurst          = 8
	canvasWatcherTokenRefillInterval = 2 * time.Second
	canvasWatcherMaxErrorBackoff     = 30 * time.Second
	canvasWatcherDegradedErrorLimit  = 3
	canvasWatcherMinPlannerWakeGap   = 4 * time.Second
)

// canvasStageWatcher is an event-driven, single-flight background watcher that
// drives armed [risk=low] JS Canvas stages directly through gemini-decision-2
// (EvaluateCanvasTick -> ApplyDecision) on screen changes plus a 2s->4s->8s
// fallback heartbeat, with <1us zero-cost fast paths when idle or unarmed.
type canvasStageWatcher struct {
	hub           *Hub
	wakeCh        chan struct{}
	tickerResetCh chan time.Duration
	wg            sync.WaitGroup

	consecutiveErrorsAtomic atomic.Int32

	mu                     sync.Mutex
	minInterval            time.Duration
	staticHeartbeat        time.Duration
	idleTTL                time.Duration
	minPlannerWakeGap      time.Duration
	tokenBurst             float64
	tokenRefillInterval    time.Duration
	tokens                 float64
	lastTokenRefillAt      time.Time
	armed                  bool
	armedPlanKey           string
	watchMode              string
	watchInterval          time.Duration
	armedAt                time.Time
	lastActivityAt         time.Time
	lastEvaluatedFrameID   int64
	lastEvaluatedHash      uint64
	lastEvaluatedContentTS time.Time
	lastEvaluatedEpoch     int64
	lastEvaluatedAX        string
	consecutiveNoops       int
	staticNoops            int
	samePixelPlannerWakes  int
	consecutiveErrors      int
	lastErrorAt            time.Time
	lastEvalAt             time.Time
	lastPlannerWakeAt      time.Time
	lastStaticCheckAt      time.Time
	lastRefreshReqAt       time.Time
}

func newCanvasStageWatcher(h *Hub) *canvasStageWatcher {
	w := &canvasStageWatcher{
		hub:                 h,
		wakeCh:              make(chan struct{}, 1),
		tickerResetCh:       make(chan time.Duration, 1),
		minInterval:         canvasWatcherMinInterval,
		staticHeartbeat:     canvasWatcherStaticHeartbeat,
		idleTTL:             canvasWatcherIdleTTL,
		minPlannerWakeGap:   canvasWatcherMinPlannerWakeGap,
		tokenBurst:          canvasWatcherTokenBurst,
		tokenRefillInterval: canvasWatcherTokenRefillInterval,
		tokens:              canvasWatcherTokenBurst,
	}
	if h != nil && h.mailbox != nil {
		if initF := h.mailbox.Latest(); initF != nil {
			w.lastEvaluatedFrameID = initF.FrameID
			w.lastEvaluatedHash = initF.Hash
		}
	}
	return w
}

func (w *canvasStageWatcher) start(ctx context.Context) {
	if w == nil {
		return
	}
	w.wg.Add(1)
	go w.runLoop(ctx)
}

func (w *canvasStageWatcher) wait() {
	if w == nil {
		return
	}
	w.wg.Wait()
}

func (w *canvasStageWatcher) notify() {
	if w == nil {
		return
	}
	select {
	case w.wakeCh <- struct{}{}:
	default:
	}
}

func (w *canvasStageWatcher) reset() {
	if w == nil {
		return
	}
	var latest *live.LatestFrame
	if w.hub != nil && w.hub.mailbox != nil {
		latest = w.hub.mailbox.Latest()
	}
	w.resetOnPause(latest)
}

func (w *canvasStageWatcher) setTimingsForTest(minInterval, staticHeartbeat, idleTTL time.Duration) {
	if w == nil {
		return
	}
	w.mu.Lock()
	if minInterval > 0 {
		w.minInterval = minInterval
	}
	if staticHeartbeat > 0 {
		w.staticHeartbeat = staticHeartbeat
	}
	if idleTTL > 0 {
		w.idleTTL = idleTTL
	}
	hb := w.staticHeartbeat
	w.mu.Unlock()
	if hb > 0 {
		select {
		case w.tickerResetCh <- hb:
		default:
			select {
			case <-w.tickerResetCh:
			default:
			}
			select {
			case w.tickerResetCh <- hb:
			default:
			}
		}
	}
}

func (w *canvasStageWatcher) resetArmedLocked() {
	w.armed = false
	w.armedPlanKey = ""
	w.watchMode = ""
	w.watchInterval = 0
	w.armedAt = time.Time{}
	w.lastActivityAt = time.Time{}
	w.lastEvaluatedContentTS = time.Time{}
	w.lastEvaluatedEpoch = 0
	w.lastEvaluatedAX = ""
	w.consecutiveNoops = 0
	w.staticNoops = 0
	w.samePixelPlannerWakes = 0
	w.consecutiveErrors = 0
	w.consecutiveErrorsAtomic.Store(0)
	w.lastErrorAt = time.Time{}
	w.lastPlannerWakeAt = time.Time{}
	w.lastStaticCheckAt = time.Time{}
	w.lastRefreshReqAt = time.Time{}
}

func (w *canvasStageWatcher) hasDegradedErrors() bool {
	if w == nil {
		return false
	}
	return w.consecutiveErrorsAtomic.Load() >= canvasWatcherDegradedErrorLimit
}

func (w *canvasStageWatcher) touchActivity(now time.Time) {
	if w == nil || now.IsZero() {
		return
	}
	w.mu.Lock()
	if w.armed && now.After(w.lastActivityAt) {
		w.lastActivityAt = now
	}
	w.mu.Unlock()
}

func canvasWatcherEffectiveStaticHeartbeat(baseHB time.Duration, staticNoops int) time.Duration {
	if baseHB <= 0 {
		baseHB = canvasWatcherStaticHeartbeat
	}
	switch {
	case staticNoops <= 0:
		return baseHB
	case staticNoops == 1:
		return baseHB * 2
	default:
		return baseHB * 4
	}
}

func canvasWatcherErrorBackoff(minInterval time.Duration, consecutiveErrors int) time.Duration {
	if consecutiveErrors <= 0 {
		return 0
	}
	base := minInterval * 4
	if base <= 0 {
		base = time.Second
	}
	shift := consecutiveErrors - 1
	if shift > 5 {
		shift = 5
	}
	backoff := base << shift
	if backoff > canvasWatcherMaxErrorBackoff {
		backoff = canvasWatcherMaxErrorBackoff
	}
	return backoff
}

func (w *canvasStageWatcher) refillTokensLocked(now time.Time) {
	burst := w.tokenBurst
	if burst <= 0 {
		burst = canvasWatcherTokenBurst
	}
	refill := w.tokenRefillInterval
	if refill <= 0 {
		refill = canvasWatcherTokenRefillInterval
	}
	if w.lastTokenRefillAt.IsZero() {
		w.tokens = burst
		w.lastTokenRefillAt = now
		return
	}
	if now.After(w.lastTokenRefillAt) {
		elapsed := now.Sub(w.lastTokenRefillAt)
		w.tokens += float64(elapsed) / float64(refill)
		if w.tokens > burst {
			w.tokens = burst
		}
		w.lastTokenRefillAt = now
	}
}

func (w *canvasStageWatcher) tokenWaitLocked(now time.Time) time.Duration {
	w.refillTokensLocked(now)
	if w.tokens >= 1.0 {
		return 0
	}
	refill := w.tokenRefillInterval
	if refill <= 0 {
		refill = canvasWatcherTokenRefillInterval
	}
	wait := time.Duration((1.0 - w.tokens) * float64(refill))
	if wait < time.Millisecond {
		wait = time.Millisecond
	}
	return wait
}

func (w *canvasStageWatcher) consumeTokenLocked(now time.Time) {
	w.refillTokensLocked(now)
	w.tokens -= 1.0
	if w.tokens < 0 {
		w.tokens = 0
	}
}

func (w *canvasStageWatcher) rebaselineIfUnarmed(frame *live.LatestFrame) {
	if frame == nil {
		return
	}
	w.mu.Lock()
	if !w.armed {
		w.lastEvaluatedFrameID = frame.FrameID
		w.lastEvaluatedHash = frame.Hash
	}
	w.mu.Unlock()
}

func (w *canvasStageWatcher) resetOnPause(frame *live.LatestFrame) {
	w.mu.Lock()
	w.resetArmedLocked()
	if frame != nil {
		w.lastEvaluatedFrameID = frame.FrameID
		w.lastEvaluatedHash = frame.Hash
	}
	w.mu.Unlock()
}

func canvasWatcherEffectiveInterval(
	minInterval, staticHeartbeat time.Duration,
	hamming, consecutiveNoops int,
	axChanged, epochChanged bool,
) time.Duration {
	if minInterval <= 0 || consecutiveNoops <= 0 || hamming >= canvasWatcherSnapBackHammingBits || axChanged ||
		epochChanged {
		return minInterval
	}
	maxBackoff := canvasWatcherMaxBackoff
	if staticHeartbeat > 0 && staticHeartbeat < maxBackoff {
		maxBackoff = staticHeartbeat
	}
	var effective time.Duration
	switch consecutiveNoops {
	case 1:
		effective = (minInterval * 5) / 2
	case 2:
		effective = minInterval * 5
	default:
		effective = (minInterval * 15) / 2
	}
	if effective > maxBackoff {
		effective = maxBackoff
	}
	return effective
}

func isWatchableManifest(man jscanvas.Manifest) bool {
	return man.Active && (len(man.Runs) > 0 || man.WatchMode != "")
}

func formatArmedPlanKey(man jscanvas.Manifest) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%d|%s|", man.Epoch, man.PlanHeader)
	for i, run := range man.Runs {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(run.ID)
		b.WriteByte(':')
		b.WriteString(run.Hash)
	}
	return b.String()
}

func (w *canvasStageWatcher) runLoop(ctx context.Context) {
	defer w.wg.Done()

	var (
		heartbeatTimer    *time.Ticker
		heartbeatC        <-chan time.Time
		heartbeatInterval time.Duration
		retryTimer        *time.Timer
		retryTimerC       <-chan time.Time
	)
	stopHeartbeat := func() {
		if heartbeatTimer != nil {
			heartbeatTimer.Stop()
			heartbeatTimer = nil
		}
		heartbeatC = nil
		heartbeatInterval = 0
	}
	defer stopHeartbeat()

	syncHeartbeat := func() {
		w.mu.Lock()
		armed := w.armed
		watchMode := w.watchMode
		hb := w.staticHeartbeat
		if watchMode == "interval" && w.watchInterval > 0 {
			hb = w.watchInterval
		}
		staticNoops := w.staticNoops
		w.mu.Unlock()
		if !armed || watchMode == "on_change" {
			stopHeartbeat()
			return
		}
		effHB := canvasWatcherEffectiveStaticHeartbeat(hb, staticNoops)
		if heartbeatTimer == nil {
			heartbeatTimer = time.NewTicker(effHB)
			heartbeatC = heartbeatTimer.C
			heartbeatInterval = effHB
		} else if heartbeatInterval != effHB {
			heartbeatTimer.Reset(effHB)
			heartbeatInterval = effHB
		}
	}

	stopRetry := func() {
		if retryTimer != nil {
			if !retryTimer.Stop() {
				select {
				case <-retryTimer.C:
				default:
				}
			}
			retryTimer = nil
		}
		retryTimerC = nil
	}
	defer stopRetry()

	scheduleRetry := func(d time.Duration) {
		if d <= 0 {
			return
		}
		if retryTimer == nil {
			retryTimer = time.NewTimer(d)
			retryTimerC = retryTimer.C
			return
		}
		if !retryTimer.Stop() {
			select {
			case <-retryTimer.C:
			default:
			}
		}
		retryTimer.Reset(d)
		retryTimerC = retryTimer.C
	}

	runInspect := func(isHeartbeat bool) {
		if retryAfter := w.inspect(ctx, isHeartbeat); retryAfter > 0 {
			scheduleRetry(retryAfter)
		} else {
			stopRetry()
		}
		syncHeartbeat()
	}

	for {
		select {
		case <-ctx.Done():
			return
		case newHB := <-w.tickerResetCh:
			if newHB > 0 && heartbeatTimer != nil {
				w.mu.Lock()
				staticNoops := w.staticNoops
				w.mu.Unlock()
				effHB := canvasWatcherEffectiveStaticHeartbeat(newHB, staticNoops)
				heartbeatTimer.Reset(effHB)
				heartbeatInterval = effHB
			}
		case <-w.wakeCh:
			runInspect(false)
		case <-retryTimerC:
			retryTimerC = nil
			runInspect(false)
		case <-heartbeatC:
			runInspect(true)
		}
	}
}

func (h *Hub) isCanvasWatcherUserBusy() bool {
	return h.isCanvasWatcherUserBusyFor(false)
}

func (h *Hub) isCanvasWatcherUserBusyFor(allowPointerOnly bool) bool {
	if h == nil {
		return false
	}
	if h.voiceRoutingPending.Load() > 0 {
		return true
	}
	if h.sessionCtx != nil {
		snap := h.sessionCtx.Snapshot()
		pointerOnlyAllowed := allowPointerOnly && snap.UserPointerOnly
		if (snap.UserActive && !pointerOnlyAllowed) || snap.ComposerFocused {
			return true
		}
	}
	h.mu.RLock()
	sess := h.session
	h.mu.RUnlock()
	if sess != nil {
		if fnl := sess.Funnel(); fnl != nil && fnl.IsUserSpeaking() {
			return true
		}
	}
	h.vadMu.Lock()
	plannerVADActive := h.vadActive
	h.vadMu.Unlock()
	if plannerVADActive {
		return true
	}
	h.directVADMu.Lock()
	vadActive := h.directVADActive
	h.directVADMu.Unlock()
	return vadActive
}

func (w *canvasStageWatcher) inspect(ctx context.Context, isHeartbeat bool) time.Duration {
	if ctx.Err() != nil {
		return 0
	}
	h := w.hub
	if h == nil || h.planner == nil || h.mailbox == nil || h.decisionsClient == nil || !h.decisionsClient.Enabled() {
		return 0
	}
	frame := h.mailbox.Latest()
	canvas := h.planner.PeekJSCanvas()
	if canvas == nil {
		w.rebaselineIfUnarmed(frame)
		return 0
	}
	if h.isHostSafetyStopped() || h.isPrivacyPaused() {
		w.resetOnPause(frame)
		return 0
	}
	if h.isHostSafetyYielded() {
		// Preserve pre-yield baseline while armed or holding a standing [watch=...] plan
		// so page transitions occurring during a user click/scroll wake immediately on resume.
		if canvas.DecisionManifest().WatchMode == "" {
			w.rebaselineIfUnarmed(frame)
		}
		w.touchActivity(h.clock())
		return 0
	}
	if h.FastHandsActive() {
		now := h.clock()
		w.mu.Lock()
		if w.armed && now.After(w.lastActivityAt) {
			w.lastActivityAt = now
		}
		if frame != nil {
			w.lastEvaluatedFrameID = frame.FrameID
			w.lastEvaluatedHash = frame.Hash
		}
		w.mu.Unlock()
		return 0
	}
	manifest := canvas.DecisionManifest()
	if !isWatchableManifest(manifest) {
		w.resetOnPause(frame)
		return 0
	}
	wantActWake := manifest.WatchAct && h.isProactiveWatchActEnabled()
	pointerOnlySafe := manifest.WatchMode != "" && !wantActWake
	if h.hasPendingConfirm() || h.hasPendingSafetyGate() || h.isCanvasWatcherUserBusyFor(pointerOnlySafe) {
		w.touchActivity(h.clock())
		return 0
	}

	now := h.clock()
	if frame == nil || len(frame.JPEG) == 0 {
		if isHeartbeat {
			w.maybeRequestFrame(ctx, now)
		}
		return 0
	}

	planKey := formatArmedPlanKey(manifest)
	curAX := h.LatestDecisionAXControlsSummary()
	var (
		lastFrameID           int64
		lastHash              uint64
		lastContentTS         time.Time
		lastEpoch             int64
		lastAX                string
		consecutiveNoops      int
		staticNoops           int
		samePixelPlannerWakes int
		consecutiveErrors     int
		lastErrorAt           time.Time
		lastEvalAt            time.Time
		lastPlannerWakeAt     time.Time
		lastStaticCheckAt     time.Time
		minInterval           time.Duration
		minPlannerWakeGap     time.Duration
		staticHeartbeat       time.Duration
		idleTTL               time.Duration
		expiredTTL            bool
		rateWait              time.Duration
	)

	w.mu.Lock()
	if !w.armed {
		w.armed = true
		w.armedPlanKey = planKey
		w.watchMode = manifest.WatchMode
		w.watchInterval = manifest.WatchInterval
		w.armedAt = now
		w.lastActivityAt = now
		w.lastStaticCheckAt = now
		w.lastEvaluatedContentTS = time.Time{}
		w.lastEvaluatedEpoch = manifest.Epoch
		w.lastEvaluatedAX = curAX
		w.consecutiveNoops = 0
		w.staticNoops = 0
		w.samePixelPlannerWakes = 0
		w.consecutiveErrors = 0
		w.consecutiveErrorsAtomic.Store(0)
		w.lastErrorAt = time.Time{}
		w.lastPlannerWakeAt = time.Time{}
		if w.lastEvaluatedFrameID == 0 {
			w.lastEvaluatedFrameID = frame.FrameID
			w.lastEvaluatedHash = frame.Hash
		}
		log.Printf(
			"[adk-computer-use] canvas_stage_watcher armed (stages=%d epoch=%d watch=%s(%s) plan=%q)",
			len(
				manifest.Runs,
			),
			manifest.Epoch,
			manifest.WatchMode,
			manifest.WatchInterval,
			truncateLog(manifest.PlanHeader, 80),
		)
	} else if w.armedPlanKey != planKey {
		w.armedPlanKey = planKey
		w.watchMode = manifest.WatchMode
		w.watchInterval = manifest.WatchInterval
		w.lastActivityAt = now
		w.lastEvaluatedContentTS = time.Time{}
		w.consecutiveNoops = 0
		w.staticNoops = 0
		w.samePixelPlannerWakes = 0
		w.consecutiveErrors = 0
		w.consecutiveErrorsAtomic.Store(0)
		w.lastErrorAt = time.Time{}
		w.lastPlannerWakeAt = time.Time{}
	}
	idleTTL = w.idleTTL
	if idleTTL > 0 && !w.lastActivityAt.IsZero() && now.Sub(w.lastActivityAt) >= idleTTL {
		expiredTTL = true
	} else {
		lastFrameID = w.lastEvaluatedFrameID
		lastHash = w.lastEvaluatedHash
		lastContentTS = w.lastEvaluatedContentTS
		lastEpoch = w.lastEvaluatedEpoch
		lastAX = w.lastEvaluatedAX
		consecutiveNoops = w.consecutiveNoops
		staticNoops = w.staticNoops
		samePixelPlannerWakes = w.samePixelPlannerWakes
		consecutiveErrors = w.consecutiveErrors
		lastErrorAt = w.lastErrorAt
		lastEvalAt = w.lastEvalAt
		lastPlannerWakeAt = w.lastPlannerWakeAt
		lastStaticCheckAt = w.lastStaticCheckAt
		minInterval = w.minInterval
		minPlannerWakeGap = w.minPlannerWakeGap
		staticHeartbeat = w.staticHeartbeat
		rateWait = w.tokenWaitLocked(now)
	}
	w.mu.Unlock()

	if expiredTTL {
		lease, idleCtx, acquired := h.TryBeginBackgroundTurn(
			0,
			"canvas_watcher_idle_ttl",
			ctx,
			h.fastHandsTurnTimeout(),
			nil,
		)
		if !acquired {
			return 0
		}
		defer lease.Release()
		if idleCtx.Err() != nil || h.isHostSafetyPaused() || h.isPrivacyPaused() || h.hasPendingConfirm() ||
			h.hasPendingSafetyGate() ||
			h.isCanvasWatcherUserBusyFor(pointerOnlySafe) {
			return 0
		}
		curMan := canvas.DecisionManifest()
		if !curMan.Active || curMan.Epoch != manifest.Epoch || formatArmedPlanKey(curMan) != planKey {
			return 0
		}
		w.mu.Lock()
		if !w.armed || w.armedPlanKey != planKey {
			w.mu.Unlock()
			return 0
		}
		w.resetArmedLocked()
		w.lastEvaluatedFrameID = frame.FrameID
		w.lastEvaluatedHash = frame.Hash
		w.mu.Unlock()
		if idleCtx.Err() != nil || h.CurrentGen() != lease.Gen() {
			return 0
		}
		h.retireActivePlan("canvas_watcher_idle_ttl")
		log.Printf("[adk-computer-use] canvas_stage_watcher retired idle watch plan after %s", idleTTL)
		return 0
	}

	if consecutiveErrors > 0 && !lastErrorAt.IsZero() {
		errBackoff := canvasWatcherErrorBackoff(minInterval, consecutiveErrors)
		if elapsed := now.Sub(lastErrorAt); elapsed < errBackoff {
			return errBackoff - elapsed
		}
	}

	hamming := bits.OnesCount64(frame.Hash ^ lastHash)
	axChanged := curAX != lastAX
	epochChanged := manifest.Epoch != lastEpoch
	changed := hamming >= canvasWatcherMinHammingBits || axChanged || epochChanged
	baseStaticHB := staticHeartbeat
	if manifest.WatchMode == "interval" && manifest.WatchInterval > 0 {
		baseStaticHB = manifest.WatchInterval
	}
	effectiveStaticHB := canvasWatcherEffectiveStaticHeartbeat(baseStaticHB, staticNoops)
	if changed {
		// Stop AX-only identical-payload wake storms: when AX changed on an
		// unchanged FrameID, request a fresh frame instead of resending identical JPEG bytes.
		if axChanged && hamming < canvasWatcherMinHammingBits && !epochChanged && frame.FrameID <= lastFrameID {
			w.maybeRequestFrameWithCooldown(ctx, now, minInterval)
			return 0
		}
		effectiveInterval := canvasWatcherEffectiveInterval(
			minInterval,
			baseStaticHB,
			hamming,
			consecutiveNoops,
			axChanged,
			epochChanged,
		)
		if effectiveInterval > 0 && !lastEvalAt.IsZero() {
			if elapsed := now.Sub(lastEvalAt); elapsed < effectiveInterval {
				return effectiveInterval - elapsed
			}
		}
		if manifest.WatchMode != "" && hamming < canvasWatcherSnapBackHammingBits && !epochChanged && !lastPlannerWakeAt.IsZero() {
			gap := minPlannerWakeGap
			if hamming < canvasWatcherMinHammingBits && samePixelPlannerWakes > 0 {
				shift := samePixelPlannerWakes
				if shift > 2 {
					shift = 2
				}
				gap = gap << shift
			}
			if manifest.WatchMode == "interval" && baseStaticHB > 0 && baseStaticHB < gap {
				gap = baseStaticHB
			}
			if gap > 0 {
				if elapsed := now.Sub(lastPlannerWakeAt); elapsed < gap {
					return gap - elapsed
				}
			}
		}
	} else {
		if manifest.WatchMode == "on_change" {
			return 0
		}
		if effectiveStaticHB > 0 && !lastStaticCheckAt.IsZero() {
			if elapsed := now.Sub(lastStaticCheckAt); elapsed < effectiveStaticHB {
				if isHeartbeat {
					return effectiveStaticHB - elapsed
				}
				return 0
			}
		}
		if frame.FrameID <= lastFrameID {
			w.maybeRequestFrameWithCooldown(ctx, now, effectiveStaticHB)
			return 0
		}
		if manifest.WatchMode != "interval" &&
			staticNoops >= 1 &&
			!frame.ContentTS.IsZero() &&
			!lastContentTS.IsZero() &&
			frame.ContentTS.Equal(lastContentTS) {
			w.mu.Lock()
			if w.armed && w.armedPlanKey == planKey {
				w.lastEvaluatedFrameID = frame.FrameID
				w.lastStaticCheckAt = now
				w.staticNoops++
			}
			w.mu.Unlock()
			return 0
		}
		if minInterval > 0 && !lastEvalAt.IsZero() {
			if elapsed := now.Sub(lastEvalAt); elapsed < minInterval {
				return minInterval - elapsed
			}
		}
	}

	if rateWait > 0 {
		return rateWait
	}

	tickGoal := strings.TrimSpace(manifest.PlanHeader)
	if tickGoal == "" {
		tickGoal = h.currentUserIntent()
	}

	lease, runCtx, acquired := h.TryBeginBackgroundTurn(0, tickGoal, ctx, h.fastHandsTurnTimeout(), nil)
	if !acquired {
		return 0
	}
	released := false
	releaseLease := func() {
		if !released {
			released = true
			h.releaseFastHandsLeaseWithOptions(lease, false)
		}
	}
	defer releaseLease()
	if h.isHostSafetyStopped() || h.isPrivacyPaused() {
		w.resetOnPause(frame)
		return 0
	}
	if h.isHostSafetyYielded() || h.hasPendingConfirm() || h.hasPendingSafetyGate() || h.isCanvasWatcherUserBusyFor(pointerOnlySafe) {
		w.touchActivity(h.clock())
		return 0
	}

	stillIdle := func() bool {
		return !h.isCanvasWatcherUserBusyFor(pointerOnlySafe) &&
			!h.isHostSafetyPaused() &&
			!h.isPrivacyPaused() &&
			!h.hasPendingConfirm() &&
			!h.hasPendingSafetyGate()
	}
	onBeforeExecute := func() func() {
		h.mu.Lock()
		h.mode = "acting"
		h.mu.Unlock()
		h.broadcastStateWithThinking(true)
		return nil
	}
	boxes := w.collectBoxes(runCtx, curAX)
	disableDirectClick := !wantActWake
	pick, handled, tickErr := h.planner.TryProactiveCanvasTickWithHooks(runCtx, live.ProactiveCanvasTickOpts{
		Goal:      tickGoal,
		FrameJPEG: frame.JPEG,
		FrameID:   frame.FrameID,
		Boxes:     boxes,
		StillIdle: func() bool {
			// Stages and direct clicks may mutate the screen, so they always wait for the pointer to stop.
			if wantActWake && !h.isProactiveWatchActEnabled() {
				return false
			}
			return stillIdle() && !h.isCanvasWatcherUserBusyFor(false)
		},
		DisableHedge:       true,
		DisableDirectClick: disableDirectClick,
		OnBeforeExecute:    onBeforeExecute,
	})
	evalDoneAt := h.clock()
	canRecord := runCtx.Err() == nil && !h.isHostSafetyPaused() && !h.isPrivacyPaused()

	// Standing watch plans ([watch=on_change] / [watch=Ns]) without pre-authored
	// @stage blocks wake a strictly PointOnly (overlay/say) proactive Planner turn
	// by default, or an opt-in mutating turn when both [mode=act] and
	// ProactiveWatchAct are enabled and the user's pointer is completely idle.
	if (!handled || pick.Stage == "") && tickErr == nil && pick.NeedPlanner && manifest.WatchMode != "" && canRecord && stillIdle() {
		curMan := canvas.DecisionManifest()
		if curMan.Active && curMan.Epoch == manifest.Epoch && curMan.WatchMode != "" {
			allowActWake := curMan.WatchAct &&
				h.isProactiveWatchActEnabled() &&
				!h.isPrivacyPaused() &&
				!h.isHostSafetyPaused() &&
				!h.hasPendingConfirm() &&
				!h.hasPendingSafetyGate()
			if allowActWake && h.isCanvasWatcherUserBusyFor(false) {
				// Never act while user is moving pointer; defer until idle without advancing baseline.
				w.touchActivity(evalDoneAt)
				return 0
			}
			w.mu.Lock()
			ttl := w.idleTTL
			w.consumeTokenLocked(evalDoneAt)
			w.mu.Unlock()

			planGoal := strings.TrimSpace(curMan.CleanPlanHeader)
			if planGoal == "" {
				planGoal = tickGoal
			}
			pointOnly := !allowActWake
			var proactiveText string
			if allowActWake {
				proactiveText = fmt.Sprintf(
					"[AUTO STEP-IN — active standing watch plan: %s] Screen updated and pointer is idle. Inspect the current screenshot and execute the next step for the active standing plan via run_js (all standard safety checks apply). Do not repeat an already-handled item, and leave // PLAN: intact without @plan: done unless the entire workflow is permanently finished.",
					planGoal,
				)
			} else {
				proactiveText = fmt.Sprintf(
					"[AUTO STEP-IN — standing watch plan: %s] Screen updated. Inspect the current screenshot and draw/say concise visual guidance for the standing plan. Do not repeat an already-handled item, and leave // PLAN: intact without @plan: done unless the entire workflow is permanently finished.",
					planGoal,
				)
			}
			readyToWake := stillIdle() && runCtx.Err() == nil && (!allowActWake || !h.isCanvasWatcherUserBusyFor(false))
			if readyToWake {
				released = true
				tr, beginErr := h.beginTurn(runCtx, turnSpec{
					Origin:            originProactive,
					Text:              proactiveText,
					IntentText:        planGoal,
					PointOnly:         pointOnly,
					InitialFrameFresh: true,
					SkipCancelPrior:   true,
					ExistingLease:     &lease,
					ExistingCtx:       runCtx,
				})
				if beginErr != nil {
					log.Printf("[adk-computer-use] canvas_stage_watcher planner_wake skipped: %v", beginErr)
					return 0
				}
				if hamming >= canvasWatcherMinHammingBits && h.overlays != nil {
					if h.overlays.Clear(nil, false) > 0 {
						h.broadcastOverlays()
					}
				}
				res, turnErr := tr.runSync()
				postNow := h.clock()
				wakeCompleted := turnErr == nil && !res.Cancelled && !res.StoppedForYield && !res.HitStepLimit && res.CompletedNormally
				wakeNoop := wakeCompleted && res.ToolCalls == 0 && strings.TrimSpace(res.Text) == ""
				wakeExhausted := turnErr == nil && !res.Cancelled && !res.StoppedForYield && !wakeCompleted

				baseFrame := frame
				baseAX := curAX
				baseEpoch := manifest.Epoch
				if !pointOnly && (wakeCompleted || wakeExhausted) && !h.isHostSafetyStopped() && !h.isPrivacyPaused() {
					// After a mutating active-watch turn, rebaseline to the post-turn
					// frame & AX state so the agent's own mutation does not immediately
					// re-trigger itself.
					if wakeCompleted && res.ToolCalls > 0 && h.IsConnected() {
						curLatest := h.mailbox.Latest()
						if curLatest == nil || curLatest.FrameID <= frame.FrameID {
							reqCtx, reqCancel := context.WithTimeout(ctx, 250*time.Millisecond)
							_ = h.RequestFrame(reqCtx)
							_ = h.mailbox.WaitForFrameAfter(reqCtx, frame.FrameID, 250*time.Millisecond)
							reqCancel()
						}
					}
					if latest := h.mailbox.Latest(); latest != nil && latest.FrameID >= frame.FrameID {
						baseFrame = latest
					}
					baseAX = h.LatestDecisionAXControlsSummary()
					if postMan := canvas.DecisionManifest(); postMan.Active {
						baseEpoch = postMan.Epoch
					}
				}

				var retryAfter time.Duration
				w.mu.Lock()
				if turnErr != nil && !errors.Is(turnErr, context.Canceled) {
					if w.armed && w.armedPlanKey == planKey {
						w.consecutiveErrors++
						w.consecutiveErrorsAtomic.Store(int32(w.consecutiveErrors))
						w.lastErrorAt = postNow
						w.lastEvalAt = postNow
						retryAfter = canvasWatcherErrorBackoff(w.minInterval, w.consecutiveErrors)
					}
				} else if (wakeCompleted || wakeExhausted) && !h.isHostSafetyStopped() && !h.isPrivacyPaused() &&
					w.armed && w.armedPlanKey == planKey {
					if wakeExhausted {
						w.consecutiveErrors++
						w.consecutiveErrorsAtomic.Store(int32(w.consecutiveErrors))
						w.lastErrorAt = postNow
						retryAfter = canvasWatcherErrorBackoff(w.minInterval, w.consecutiveErrors)
					} else {
						w.consecutiveErrors = 0
						w.consecutiveErrorsAtomic.Store(0)
						w.lastErrorAt = time.Time{}
					}
					// Preserve the pre-wake frame & AX baseline for non-mutating turns so
					// any new page arriving while the Planner was thinking is evaluated next;
					// mutating active-watch turns rebaseline to the post-turn frame above.
					w.lastEvaluatedFrameID = baseFrame.FrameID
					w.lastEvaluatedHash = baseFrame.Hash
					w.lastEvaluatedContentTS = baseFrame.ContentTS
					w.lastEvaluatedEpoch = baseEpoch
					w.lastEvaluatedAX = baseAX
					w.lastEvalAt = postNow
					w.lastPlannerWakeAt = postNow
					w.lastStaticCheckAt = postNow
					w.lastActivityAt = postNow
					if wakeNoop || wakeExhausted {
						w.consecutiveNoops++
					} else {
						w.consecutiveNoops = 0
					}
					if hamming < canvasWatcherMinHammingBits {
						w.samePixelPlannerWakes++
					} else {
						w.samePixelPlannerWakes = 0
					}
					w.staticNoops = 0
				}
				w.mu.Unlock()

				log.Printf(
					"[adk-computer-use] canvas_stage_watcher planner_wake (watch=%s plan_app=%.2f dec=%.0fms pointOnly=%v steps=%d tools=%d ok=%v yielded=%v canceled=%v lat=%.0fms)",
					curMan.WatchMode,
					pick.PlanAppliesP,
					pick.LatencyMs,
					pointOnly,
					res.Steps,
					res.ToolCalls,
					wakeCompleted,
					res.StoppedForYield,
					res.Cancelled || errors.Is(turnErr, context.Canceled),
					res.LatencyMs,
				)

				if wakeCompleted {
					postMan := canvas.DecisionManifest()
					if !postMan.Active && h.CurrentGen() == lease.Gen() {
						h.retireActivePlan("canvas_watcher_plan_done")
					} else if h.sessionCtx != nil {
						h.sessionCtx.RefreshStandingTask(ttl)
					}
				}
				return retryAfter
			}
		}
	}

	var (
		retryAfter time.Duration
		noopsAfter int
		errsAfter  int
	)
	w.mu.Lock()
	ttl := w.idleTTL
	w.consumeTokenLocked(evalDoneAt)
	if tickErr != nil {
		if live.IsProactiveCanvasTickAPIError(tickErr) && canRecord && w.armed && w.armedPlanKey == planKey {
			w.consecutiveErrors++
			w.consecutiveErrorsAtomic.Store(int32(w.consecutiveErrors))
			errsAfter = w.consecutiveErrors
			w.lastErrorAt = evalDoneAt
			w.lastEvalAt = evalDoneAt
			retryAfter = canvasWatcherErrorBackoff(w.minInterval, w.consecutiveErrors)
		}
	} else if canRecord && w.armed && w.armedPlanKey == planKey {
		w.consecutiveErrors = 0
		w.consecutiveErrorsAtomic.Store(0)
		w.lastErrorAt = time.Time{}
		w.lastEvaluatedFrameID = frame.FrameID
		w.lastEvaluatedHash = frame.Hash
		w.lastEvaluatedContentTS = frame.ContentTS
		w.lastEvaluatedEpoch = manifest.Epoch
		w.lastEvaluatedAX = curAX
		w.lastEvalAt = evalDoneAt
		w.lastStaticCheckAt = evalDoneAt
		if handled {
			w.lastActivityAt = evalDoneAt
			w.consecutiveNoops = 0
			w.staticNoops = 0
		} else {
			w.consecutiveNoops++
			noopsAfter = w.consecutiveNoops
			if !changed {
				w.staticNoops++
			} else if hamming >= canvasWatcherSnapBackHammingBits || axChanged || epochChanged {
				w.staticNoops = 0
			}
		}
	}
	w.mu.Unlock()

	if tickErr != nil && live.IsProactiveCanvasTickAPIError(tickErr) {
		log.Printf(
			"[adk-computer-use] canvas_stage_watcher err (errs=%d dec=%.0fms): %v",
			errsAfter,
			pick.LatencyMs,
			tickErr,
		)
	} else if tickErr == nil && canRecord && !handled && (noopsAfter == 1 || (noopsAfter > 0 && noopsAfter%5 == 0) || pick.SlotAppliesP >= 0.30 || pick.PlanAppliesP >= 0.30) {
		slotLabel := pick.SlotID
		if slotLabel == "" && len(manifest.Runs) > 0 {
			slotLabel = manifest.Runs[0].ID
		}
		log.Printf(
			"[adk-computer-use] canvas_stage_watcher noop (slot=%s applies=%.2f plan_app=%.2f hamming=%d ax_chg=%v dec=%.0fms noops=%d)",
			slotLabel,
			pick.SlotAppliesP,
			pick.PlanAppliesP,
			hamming,
			axChanged,
			pick.LatencyMs,
			noopsAfter,
		)
	}

	if handled {
		stillActive := canvas.DecisionManifest().Active
		if !stillActive && pick.Result.Status != jscanvas.StatusAwaitingUser &&
			h.CurrentGen() == lease.Gen() {
			h.retireActivePlan("canvas_watcher_plan_done")
		}
		releaseLease()
		log.Printf(
			"[adk-computer-use] canvas_stage_watcher fired (stage=%s slot=%s conf=%.2f dec=%.0fms exec=%.0fms ok=%v actions=%d)",
			pick.Stage,
			pick.SlotID,
			pick.Confidence,
			pick.LatencyMs,
			pick.Result.ElapsedMs,
			pick.Result.OK,
			pick.Result.ActionsExecuted,
		)
		if !pick.Result.OK && pick.Result.Status == jscanvas.StatusAwaitingUser {
			h.emitAssistantTranscript("Confirmation required — please approve on screen.")
		}
		if stillActive && h.sessionCtx != nil && pick.Result.OK {
			h.sessionCtx.RefreshStandingTask(ttl)
		}
		if pick.Result.OK && pick.Result.ActionsExecuted > 0 {
			h.triggerPostProactiveFrameRefresh()
		}
	}
	return retryAfter
}

func (w *canvasStageWatcher) maybeRequestFrame(ctx context.Context, now time.Time) {
	w.mu.Lock()
	hb := w.staticHeartbeat
	w.mu.Unlock()
	w.maybeRequestFrameWithCooldown(ctx, now, hb)
}

func (w *canvasStageWatcher) maybeRequestFrameWithCooldown(ctx context.Context, now time.Time, cooldown time.Duration) {
	w.mu.Lock()
	if cooldown <= 0 {
		cooldown = w.staticHeartbeat
		if cooldown <= 0 {
			cooldown = canvasWatcherStaticHeartbeat
		}
	}
	if !w.lastRefreshReqAt.IsZero() && now.Sub(w.lastRefreshReqAt) < cooldown {
		w.mu.Unlock()
		return
	}
	w.lastRefreshReqAt = now
	w.mu.Unlock()

	reqCtx, cancel := context.WithTimeout(ctx, canvasWatcherRefreshTimeout)
	defer cancel()
	_ = w.hub.RequestFrame(reqCtx)
}

func (w *canvasStageWatcher) collectBoxes(ctx context.Context, curAX string) []clickdriver.Box {
	h := w.hub
	if h == nil || h.isPrivacyPaused() {
		return nil
	}
	var activeApp string
	if h.desktop != nil {
		snap := h.desktop.Snapshot()
		if snap.SecureInput || snap.ScreenLocked {
			return nil
		}
		if safety.IsDenylistedApp(snap.FocusedApp, snap.FocusedWindow) {
			return nil
		}
		activeApp = snap.FocusedApp
		if strings.TrimSpace(curAX) == "" {
			curAX = strings.TrimSpace(h.desktop.ControlsSummary())
		}
	}
	bi, _ := h.hostBrowserInspectorAndEpisode(nil)
	rawBoxes, _, _, _, _ := live.CollectDecisionBoxes(ctx, bi, curAX, activeApp)
	return sanitizeProactiveBoxes(rawBoxes)
}

func sanitizeProactiveBoxes(boxes []clickdriver.Box) []clickdriver.Box {
	if len(boxes) == 0 {
		return nil
	}
	out := make([]clickdriver.Box, 0, len(boxes))
	for _, b := range boxes {
		if clickdriver.IsSensitiveControl(b) {
			continue
		}
		b.Label = sanitizeSingleLineField(b.Label, 80)
		b.Role = sanitizeSingleLineField(b.Role, 32)
		b.ID = sanitizeSingleLineField(b.ID, 64)
		b.Value = ""
		b.SubmitsField = ""
		if b.Label == "" && b.ID == "" {
			continue
		}
		out = append(out, b)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
