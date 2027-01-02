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
	"time"

	"github.com/google/adk-recipes/core/go/computer-use/internal/desktop"
)

const (
	// freshScreenCap bounds the wait for the result of an action. A screen that does not change costs this much once.
	freshScreenCap = 400 * time.Millisecond
	// freshPageCap is for actions that open a page or an app, which take longer to show anything.
	freshPageCap = 1500 * time.Millisecond
	freshReqWait = 250 * time.Millisecond
	// staleFrameMs is the age above which a round asks for a new frame although nothing was done.
	staleFrameMs = 350
)

// awaitFreshScreen waits until the frame and the control list are both newer than the end of the last action. It wakes on
// their arrival. In a browser the controls are read straight from the page, so there only the frame is awaited. When nothing
// changes it returns the newest frame after the cap.
func (e *TurnEngine) awaitFreshScreen(sc *stepRunCtx) []byte {
	l, mb := &e.loop, e.r.cfg.Mailbox
	l.freshMs, l.fresh = 0, "not_needed"
	if mb == nil || !sc.sl.NeedFreshFrame || isSessionPrivacyPaused(e.r.cfg.SessionContext) {
		return e.r.capturePostActionFrameBytes(sc.stepHighRes)
	}
	start := time.Now()
	ended := sc.sl.ActionPostedTime
	if ended.IsZero() {
		ended = start
	}
	limit := freshScreenCap
	if sc.sl.HadOpenURL || sc.sl.HadOpenApp || (sc.sl.TypedURL && sc.sl.HadReturnKey) {
		limit = freshPageCap
	}
	if e.r.skipSettleDelayInTest {
		limit = 0
	}
	ctx, cancel := context.WithDeadline(e.turnCtx, ended.Add(limit))
	defer cancel()

	shownAt := computeActionPostedDisplayMs(sc.preFrameDisplayMs, sc.preFrameTS, ended, mb)
	needChange := sc.sl.MutateCalls > 0 && !sc.sl.VisualChanged && !sc.sl.AXStateChanged && !e.isDynamicScreen
	request := func() { // the arrival is awaited below
		if e.r.cfg.HostBridge == nil || !e.r.cfg.HostBridge.IsConnected() || limit <= 0 {
			return
		}
		go func() {
			reqCtx, reqCancel := context.WithTimeout(e.turnCtx, freshReqWait)
			defer reqCancel()
			_ = e.r.cfg.HostBridge.RequestFrame(reqCtx)
		}()
	}
	request()
	l.listAfter = ended
	shown := false
	for {
		frameCh := mb.SubscribeFrameArrived()
		listAt, listCh := e.controlsArrival()
		f := mb.Latest()
		newFrame := frameSatisfiesPostAction(f, sc.sl.PostMutateFrameID, shownAt)
		changed := !needChange
		if newFrame && !changed {
			changed = exactFrameHash(f.JPEG) != sc.preFrameExact
		}
		if newFrame && changed && !shown {
			// A list from before the result showed may miss a dialog that the picture has. Hosts scan again when they are asked for
			// a frame, and send the list even when it is the same.
			shown, l.listAfter = true, time.Now()
			if listCh != nil && listAt.After(ended) {
				request()
			}
		}
		newList := listCh == nil || listAt.After(l.listAfter)
		if newFrame && changed && newList {
			l.fresh = "fresh"
			break
		}
		select {
		case <-frameCh:
			continue
		case <-listCh:
			continue
		case <-e.r.directiveWakeSignalForGen(e.myGen):
			if e.r.hasPendingDirectives(e.myGen) {
				l.fresh = "words"
				break
			}
			continue
		case <-ctx.Done():
			switch {
			case !newFrame:
				l.fresh = "no_new_frame"
			case !changed:
				l.fresh = "unchanged"
			default:
				l.fresh = "old_controls"
			}
		}
		break
	}
	l.freshMs = msSince(start)
	return e.r.capturePostActionFrameBytes(sc.stepHighRes)
}

// awaitPicture gets a picture from after the last action, because a claim is judged by it. Usually there is one already.
func (e *TurnEngine) awaitPicture(ctx context.Context) {
	mb, hb := e.r.cfg.Mailbox, e.r.cfg.HostBridge
	if mb == nil || hb == nil || !hb.IsConnected() || isSessionPrivacyPaused(e.r.cfg.SessionContext) {
		return
	}
	last := e.r.JSCanvas().LastCommittedFrameID()
	if f := mb.Latest(); f != nil && f.FrameID > last {
		return
	}
	_ = hb.RequestFrame(ctx)
	mb.WaitForFrameAfter(ctx, last, freshPageCap)
}

// oldControls reports whether the control list predates the result of the last action. A control may be gone or covered since.
func (e *TurnEngine) oldControls() bool {
	at, next := e.controlsArrival()
	return next != nil && !at.After(e.loop.listAfter)
}

// controlsArrival reports when the host last sent its control list and a channel that closes with the next one. The channel is
// nil when the browser can be read directly, or when the host sends no lists.
func (e *TurnEngine) controlsArrival() (time.Time, <-chan struct{}) {
	d, sc := e.r.cfg.Desktop, e.r.cfg.SessionContext
	if d == nil {
		return time.Time{}, nil
	}
	if e.opts.BrowserInspector != nil && sc != nil && isFrontmostBrowserApp(sc.Snapshot().ActiveApp) {
		return time.Time{}, nil
	}
	if at, next := d.ControlsArrival(); !at.IsZero() {
		return at, next
	}
	return time.Time{}, nil
}

// popupProbeTimeout keeps a busy page from holding up a click. Without an answer the click goes ahead.
const popupProbeTimeout = 400 * time.Millisecond

// popupInspector is implemented by *cdp.AttachedInspector.
type popupInspector interface {
	OpenPopups(ctx context.Context) ([]desktop.Popup, error)
}

func (r *Planner) setPopupInspector(bi BrowserInspector) {
	if pi, ok := bi.(popupInspector); ok {
		r.popupInspector.Store(&pi)
	} else {
		r.popupInspector.Store(nil)
	}
}

// openBrowserPopups answers only while a browser is in front. Elsewhere the canvas reads the controls the host already sent.
func (r *Planner) openBrowserPopups(ctx context.Context) ([]desktop.Popup, bool) {
	pi := r.popupInspector.Load()
	if pi == nil || (r.cfg.SessionContext != nil && !isFrontmostBrowserApp(r.cfg.SessionContext.Snapshot().ActiveApp)) {
		return nil, false
	}
	ctx, cancel := context.WithTimeout(ctx, popupProbeTimeout)
	defer cancel()
	popups, err := (*pi).OpenPopups(ctx)
	return popups, err == nil
}
