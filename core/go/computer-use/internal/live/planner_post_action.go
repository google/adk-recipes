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
	"context"
	"hash/fnv"
	"strings"
	"time"

	"github.com/google/adk-recipes/core/go/computer-use/internal/vision"
)

const preAuditStaleFrameThreshold = 15 * time.Second

func (r *Planner) latestFrameAge() time.Duration {
	if r == nil || r.cfg.Mailbox == nil {
		return 0
	}
	f := r.cfg.Mailbox.Latest()
	if f == nil || f.TS.IsZero() {
		return 0
	}
	if age := r.now().Sub(f.TS); age > 0 {
		return age
	}
	return 0
}

func (r *Planner) currentFrameAgeMs() float64 {
	if r.cfg.Mailbox == nil {
		return 0
	}
	f := r.cfg.Mailbox.Latest()
	if f == nil || f.TS.IsZero() {
		return 0
	}
	age := time.Since(f.TS)
	if age < 0 {
		return 0
	}
	return float64(age.Microseconds()) / 1000.0
}

func (r *Planner) captureFreshFrameBytes() []byte {
	if r.cfg.Mailbox == nil || isSessionPrivacyPaused(r.cfg.SessionContext) {
		return nil
	}
	f := r.cfg.Mailbox.Latest()
	if f == nil || len(f.JPEG) == 0 {
		return nil
	}
	if f.Width <= plannerFrameMaxW && f.Height <= plannerFrameMaxH {
		return f.JPEG
	}
	var (
		out []byte
		err error
	)
	if f.Decoded != nil {
		out, err = f.Decoded.Downscale(plannerFrameMaxW, plannerFrameMaxH, plannerFrameQuality)
	} else {
		out, err = vision.DownscaleJPEG(f.JPEG, plannerFrameMaxW, plannerFrameMaxH, plannerFrameQuality)
	}
	if err == nil && len(out) > 0 {
		return out
	}
	return f.JPEG
}

func (r *Planner) captureCompactPostActionFrameBytes() []byte {
	if r.cfg.Mailbox == nil || isSessionPrivacyPaused(r.cfg.SessionContext) {
		return nil
	}
	f := r.cfg.Mailbox.Latest()
	if f == nil || len(f.JPEG) == 0 {
		return nil
	}
	return compactInlineToolJPEG(f.JPEG, f.Decoded)
}

func (r *Planner) captureCrispDeepFrameBytes() []byte {
	if r.cfg.Mailbox == nil || isSessionPrivacyPaused(r.cfg.SessionContext) {
		return nil
	}
	f := r.cfg.Mailbox.Latest()
	if f == nil || len(f.JPEG) == 0 {
		return nil
	}
	if f.Width > 0 && f.Height > 0 && f.Width <= plannerDeepFrameMaxW && f.Height <= plannerDeepFrameMaxH {
		return f.JPEG
	}
	var (
		out []byte
		err error
	)
	if f.Decoded != nil {
		out, err = f.Decoded.Downscale(plannerDeepFrameMaxW, plannerDeepFrameMaxH, plannerDeepFrameQuality)
	} else {
		out, err = vision.DownscaleJPEG(f.JPEG, plannerDeepFrameMaxW, plannerDeepFrameMaxH, plannerDeepFrameQuality)
	}
	if err == nil && len(out) > 0 {
		return out
	}
	return f.JPEG
}

func (r *Planner) capturePostActionFrameBytes(deepReasoning bool) []byte {
	if deepReasoning {
		return r.captureCrispDeepFrameBytes()
	}
	return r.captureCompactPostActionFrameBytes()
}

func (r *Planner) captureSupervisorFrameBytes() []byte {
	return r.captureCrispDeepFrameBytes()
}

func computeActionPostedDisplayMs(preDisplayMs int64, preTS, postedAt time.Time, mb *FrameMailbox) int64 {
	if postedAt.IsZero() {
		return 0
	}
	refDisplayMs := preDisplayMs
	refTS := preTS
	if refDisplayMs <= 0 && mb != nil {
		if latest := mb.Latest(); latest != nil && latest.DisplayTimeMs > 0 {
			refDisplayMs = latest.DisplayTimeMs
			refTS = latest.TS
		}
	}
	if refDisplayMs <= 0 {
		return 0
	}
	// Unix epoch ms (>= year 2001) vs host monotonic uptime ms (mach_absolute_time).
	if refDisplayMs >= 1_000_000_000_000 {
		return postedAt.UnixMilli()
	}
	deltaMs := postedAt.Sub(refTS).Milliseconds()
	if deltaMs < 0 {
		deltaMs = 0
	}
	return refDisplayMs + deltaMs
}

const (
	settleEventDrivenMinDelay = 120 * time.Millisecond
	settleEarlyWakeMinHamming = vision.SettleMinHamming
	epochClockMinMs           = 1_000_000_000_000 // below this a display time is uptime, not Unix time
)

type settleWakeReason int

const (
	settleWokeTimeout settleWakeReason = iota
	settleWokeCanceled
	settleWokeVisualChange
	settleWokeDirective
)

// waitSettleEventDriven waits up to settleDelay while waking early when ctx cancels,
// a live voice directive arrives (0ms), or (for short UI settles below
// plannerAsyncSubmitSettleThreshold) a visually distinct post-settle frame
// arrives on Mailbox after minSettle.
func (r *Planner) waitSettleEventDriven(
	ctx context.Context,
	settleDelay time.Duration,
	turnGen uint64,
) settleWakeReason {
	return r.waitSettleEventDrivenWithMinDisplay(ctx, settleDelay, turnGen, 0)
}

func (r *Planner) waitSettleEventDrivenWithMinDisplay(
	ctx context.Context,
	settleDelay time.Duration,
	turnGen uint64,
	minDisplayTimeMs int64,
) settleWakeReason {
	if settleDelay <= 0 {
		return settleWokeTimeout
	}
	if ctx.Err() != nil {
		return settleWokeCanceled
	}
	if r.hasPendingDirectives(turnGen) {
		return settleWokeDirective
	}
	if settleDelay < settleEventDrivenMinDelay || settleDelay >= plannerAsyncSubmitSettleThreshold ||
		r.cfg.Mailbox == nil {
		timer := time.NewTimer(settleDelay)
		defer timer.Stop()
		wakeCh := r.directiveWakeSignalForGen(turnGen)
		for {
			select {
			case <-timer.C:
				return settleWokeTimeout
			case <-ctx.Done():
				return settleWokeCanceled
			case <-wakeCh:
				if r.hasPendingDirectives(turnGen) {
					return settleWokeDirective
				}
			}
		}
	}

	var (
		preSettleFrameID int64
		preSettleHash    uint64
		hasPreHash       bool
	)
	if lf := r.cfg.Mailbox.Latest(); lf != nil {
		preSettleFrameID = lf.FrameID
		preSettleHash, hasPreHash = latestFrameDiffHash(lf)
	}

	minSettle := 100 * time.Millisecond
	if settleDelay < 300*time.Millisecond {
		minSettle = 80 * time.Millisecond
	}
	if minSettle > settleDelay {
		minSettle = settleDelay
	}

	start := time.Now()
	endTimer := time.NewTimer(settleDelay)
	defer endTimer.Stop()

	minTimer := time.NewTimer(minSettle)
	defer minTimer.Stop()
	minReached := false

	var (
		halfTimer     *time.Timer
		halfCh        <-chan time.Time
		halfReqCancel context.CancelFunc
	)
	if settleDelay >= 300*time.Millisecond && r.cfg.HostBridge != nil && r.cfg.HostBridge.IsConnected() {
		halfTimer = time.NewTimer(settleDelay / 2)
		defer halfTimer.Stop()
		halfCh = halfTimer.C
	}
	defer func() {
		if halfReqCancel != nil {
			halfReqCancel()
		}
	}()

	wakeCh := r.directiveWakeSignalForGen(turnGen)

	frameVisuallyChanged := func() bool {
		lf := r.cfg.Mailbox.Latest()
		if lf == nil || lf.FrameID <= preSettleFrameID {
			return false
		}
		if minDisplayTimeMs > 0 && lf.DisplayTimeMs > 0 && lf.DisplayTimeMs < minDisplayTimeMs {
			return false
		}
		if !hasPreHash {
			return true
		}
		curHash, ok := latestFrameDiffHash(lf)
		if !ok {
			return false
		}
		return vision.Changed(
			vision.FrameHashFingerprint(preSettleHash),
			vision.FrameHashFingerprint(curHash),
			vision.PolicySettle,
		)
	}

	for {
		if r.hasPendingDirectives(turnGen) {
			return settleWokeDirective
		}
		frameCh := r.cfg.Mailbox.SubscribeFrameArrived()
		if minReached && frameVisuallyChanged() {
			return settleWokeVisualChange
		}
		var minCh <-chan time.Time
		if !minReached {
			minCh = minTimer.C
		}
		select {
		case <-ctx.Done():
			return settleWokeCanceled
		case <-wakeCh:
			if r.hasPendingDirectives(turnGen) {
				return settleWokeDirective
			}
		case <-endTimer.C:
			return settleWokeTimeout
		case <-minCh:
			minReached = true
			if frameVisuallyChanged() {
				return settleWokeVisualChange
			}
		case <-halfCh:
			halfCh = nil
			if r.cfg.HostBridge != nil && r.cfg.HostBridge.IsConnected() {
				cur := r.cfg.Mailbox.Latest()
				if cur == nil || cur.FrameID <= preSettleFrameID {
					reqCtx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
					halfReqCancel = cancel
					go func() {
						_ = r.cfg.HostBridge.RequestFrame(reqCtx)
						cancel()
					}()
				}
			}
		case <-frameCh:
			if !minReached && time.Since(start) >= minSettle {
				minReached = true
			}
			if minReached && frameVisuallyChanged() {
				return settleWokeVisualChange
			}
		}
	}
}

func (r *Planner) waitAndCapturePostActionFrame(
	ctx context.Context,
	preFrameID int64,
	actionPostedAtMs int64,
	deepReasoning bool,
	settleDelay time.Duration,
) ([]byte, float64) {
	if r.cfg.Mailbox == nil || isSessionPrivacyPaused(r.cfg.SessionContext) {
		return nil, 0
	}
	if r.skipSettleDelayInTest {
		return r.capturePostActionFrameBytes(deepReasoning), 0
	}
	reactStart := time.Now()
	turnGen := r.currentTurnGen()
	if settleDelay >= plannerAsyncSubmitSettleThreshold {
		// Async-submit / URL-navigation settle (700ms-900ms): hold through transient
		// loading spinners/flashes while waking immediately on ctx cancel or live
		// user directives, then request a fresh post-settle frame.
		woke := r.waitSettleEventDriven(ctx, settleDelay, turnGen)
		if woke != settleWokeTimeout {
			return r.capturePostActionFrameBytes(deepReasoning), float64(time.Since(reactStart).Microseconds()) / 1000.0
		}
		afterAnchorID := preFrameID
		if cur := r.cfg.Mailbox.Latest(); cur != nil && cur.FrameID > afterAnchorID {
			afterAnchorID = cur.FrameID
		}
		if isSessionPrivacyPaused(r.cfg.SessionContext) {
			return nil, float64(time.Since(reactStart).Microseconds()) / 1000.0
		}
		if r.cfg.HostBridge != nil && r.cfg.HostBridge.IsConnected() {
			reqCtx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
			_ = r.cfg.HostBridge.RequestFrame(reqCtx)
			cancel()
		}
		r.cfg.Mailbox.WaitForFrameAfter(ctx, afterAnchorID, 260*time.Millisecond)
		reactMs := float64(time.Since(reactStart).Microseconds()) / 1000.0
		return r.capturePostActionFrameBytes(deepReasoning), reactMs
	}
	if settleDelay > 0 && settleDelay < settleEventDrivenMinDelay && actionPostedAtMs > 0 &&
		actionPostedAtMs < epochClockMinMs {
		// A host uptime clock (macOS) cannot date the action, so settle and then
		// ask for a frame newer than anything already in flight.
		r.waitSettleEventDriven(ctx, settleDelay, turnGen)
		if cur := r.cfg.Mailbox.Latest(); cur != nil && cur.FrameID > preFrameID {
			preFrameID = cur.FrameID
		}
		actionPostedAtMs, settleDelay = 0, 0
	}
	if actionPostedAtMs > 0 {
		// When settleDelay >= settleEventDrivenMinDelay (120ms, e.g. 260ms open_app
		// or 450ms open_url), run event-driven settle first so slow app/page paints
		// are not cut off by an early pre-paint frame, while still waking early on
		// visual change. Keep 0ms / <120ms settles immediate (dynamic screens,
		// OSWorld, fast clicks).
		minFrameID := preFrameID
		minDisplayMs := actionPostedAtMs
		if settleDelay >= settleEventDrivenMinDelay {
			woke := r.waitSettleEventDrivenWithMinDisplay(ctx, settleDelay, turnGen, actionPostedAtMs)
			if woke != settleWokeTimeout {
				if woke != settleWokeVisualChange ||
					frameSatisfiesPostAction(r.cfg.Mailbox.Latest(), preFrameID, actionPostedAtMs) {
					return r.capturePostActionFrameBytes(
							deepReasoning,
						), float64(
							time.Since(reactStart).Microseconds(),
						) / 1000.0
				}
			} else {
				// Require a frame newer than settle completion so an unchanged pre-paint
				// frame delivered during the settle window is not accepted as final.
				if cur := r.cfg.Mailbox.Latest(); cur != nil && cur.FrameID > minFrameID {
					minFrameID = cur.FrameID
				}
				if settleElapsedMs := time.Since(reactStart).Milliseconds(); settleElapsedMs > 25 {
					minDisplayMs = actionPostedAtMs + settleElapsedMs - 25
				}
			}
		}
		if isSessionPrivacyPaused(r.cfg.SessionContext) {
			return nil, float64(time.Since(reactStart).Microseconds()) / 1000.0
		}
		// Host provides hardware DisplayTimeMs: accept the first frame whose
		// DisplayTimeMs >= minDisplayMs (rejecting earlier pre-action / pre-settle
		// frames with DisplayTimeMs > 0 && DisplayTimeMs < minDisplayMs).
		if !frameSatisfiesPostAction(r.cfg.Mailbox.Latest(), minFrameID, minDisplayMs) &&
			r.cfg.HostBridge != nil && r.cfg.HostBridge.IsConnected() {
			reqCtx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
			_ = r.cfg.HostBridge.RequestFrame(reqCtx)
			cancel()
		}
		r.cfg.Mailbox.WaitForFrameAfterTiming(ctx, minFrameID, minDisplayMs, 260*time.Millisecond)
		reactMs := float64(time.Since(reactStart).Microseconds()) / 1000.0
		return r.capturePostActionFrameBytes(deepReasoning), reactMs
	}
	if r.cfg.HostBridge != nil && r.cfg.HostBridge.IsConnected() {
		if settleDelay > 0 {
			woke := r.waitSettleEventDriven(ctx, settleDelay, turnGen)
			if woke != settleWokeTimeout {
				return r.capturePostActionFrameBytes(
						deepReasoning,
					), float64(
						time.Since(reactStart).Microseconds(),
					) / 1000.0
			}
		}
		if isSessionPrivacyPaused(r.cfg.SessionContext) {
			return nil, float64(time.Since(reactStart).Microseconds()) / 1000.0
		}
		reqCtx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
		_ = r.cfg.HostBridge.RequestFrame(reqCtx)
		cancel()
	}
	r.cfg.Mailbox.WaitForFrameAfter(ctx, preFrameID, 260*time.Millisecond)
	reactMs := float64(time.Since(reactStart).Microseconds()) / 1000.0
	return r.capturePostActionFrameBytes(deepReasoning), reactMs
}

func shouldApplyAsyncSubmitSettle(
	asyncSubmit bool,
	step int,
	userText string,
	stepHadSaveHotkey bool,
	stepHadReturnKey bool,
	blockedAsyncDone bool,
	stepBatchClickAfterType bool,
	stepSingleClickRefLabel string,
) bool {
	_, _, _ = step, userText, stepHadReturnKey
	if !asyncSubmit {
		return false
	}
	return stepHadSaveHotkey ||
		blockedAsyncDone ||
		stepBatchClickAfterType ||
		isSubmitRefLabel(stepSingleClickRefLabel)
}

// isRepeatableNavKey reports whether a press_key target is a standard repeated
// navigation/editing key (arrows, tab, page keys, backspace, space, WASD) that
// legitimately repeats across multiple consecutive steps while the UI updates.
func isRepeatableNavKey(key string) bool {
	switch strings.ToLower(strings.TrimSpace(key)) {
	case "arrowup", "arrowdown", "arrowleft", "arrowright",
		"up", "down", "left", "right",
		"tab", "pageup", "pagedown", "backspace", "space", " ",
		"w", "a", "s", "d", "e":
		return true
	}
	return false
}

// isRepeatableStepperLabel reports whether a clicked AX control label is a
// directional, stepper, zoom, or pagination control that legitimately takes
// multiple consecutive clicks while the screen updates.
func isRepeatableStepperLabel(label string) bool {
	low := strings.ToLower(strings.TrimSpace(label))
	if low == "" {
		return false
	}
	for _, kw := range []string{
		"up", "down", "left", "right", "next", "prev", "previous",
		"forward", "back", "zoom", "+", "-", "step", "scroll",
	} {
		if strings.Contains(low, kw) {
			return true
		}
	}
	return false
}

func latestFrameDiffHash(lf *LatestFrame) (uint64, bool) {
	if lf == nil {
		return 0, false
	}
	if lf.Hash != 0 {
		return lf.Hash, true
	}
	if lf.Decoded != nil {
		if h, err := lf.Decoded.FrameDiffHash(); err == nil {
			return h, true
		}
	}
	if len(lf.JPEG) > 0 {
		if h, err := vision.FrameDiffHash(lf.JPEG); err == nil {
			return h, true
		}
	}
	return 0, false
}

func exactFrameHash(jpegBytes []byte) uint64 {
	h := fnv.New64a()
	_, _ = h.Write(jpegBytes)
	return h.Sum64()
}

func staticPrefetchFrameChanged(
	pfFrameID int64,
	pfHash uint64,
	hasPFHash bool,
	pfExactHash uint64,
	live *LatestFrame,
) (int, bool) {
	if live == nil || len(live.JPEG) == 0 {
		return 0, true
	}
	if !hasPFHash || pfFrameID == 0 {
		return 0, true
	}
	if live.FrameID == pfFrameID {
		return 0, false
	}
	liveHash, ok := latestFrameDiffHash(live)
	if !ok {
		return 0, true
	}
	if drift := vision.HammingDistance64(pfHash, liveHash); drift > 0 {
		return drift, true
	}
	if exactFrameHash(live.JPEG) != pfExactHash {
		return 0, true
	}
	return 0, false
}

func isFreshStrategicGuidance(guidanceAt time.Time, guidanceStep, currentStep int, now time.Time) bool {
	if guidanceAt.IsZero() {
		return false
	}
	if now.Sub(guidanceAt) > 2500*time.Millisecond {
		return false
	}
	return currentStep-guidanceStep <= 2
}
