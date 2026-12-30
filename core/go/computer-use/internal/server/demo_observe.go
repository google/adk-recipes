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
	"fmt"
	"math/bits"
	"os"
	"strings"
	"time"

	"github.com/google/adk-recipes/core/go/computer-use/internal/decisions/clickdriver"
	"github.com/google/adk-recipes/core/go/computer-use/internal/live"
	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/core/go/computer-use/internal/safety"
)

const idleDemoMinDHashBits = 4

type idleDemoSnapshot struct {
	captured  softYieldCaptured
	startedAt time.Time
}

func parseBoolEnvOverride(key string) (val bool, set bool) {
	raw := strings.ToLower(strings.TrimSpace(os.Getenv(key)))
	switch raw {
	case "1", "true", "yes", "on":
		return true, true
	case "0", "false", "no", "off":
		return false, true
	default:
		return false, false
	}
}

func applySettingsEnvOverrides(st protocol.Settings) protocol.Settings {
	if v, ok := parseBoolEnvOverride("ADK_COMPUTER_USE_PROACTIVE_WATCH_ACT"); ok {
		st.ProactiveWatchAct = v
	}
	if v, ok := parseBoolEnvOverride("ADK_COMPUTER_USE_DEMO_OBSERVE"); ok {
		st.DemoObserve = v
	}
	return st
}

func (h *Hub) isProactiveWatchActEnabled() bool {
	if v, ok := parseBoolEnvOverride("ADK_COMPUTER_USE_PROACTIVE_WATCH_ACT"); ok {
		return v
	}
	if h == nil {
		return false
	}
	return h.currentSettings().ProactiveWatchAct
}

func (h *Hub) isDemoObserveEnabled() bool {
	if v, ok := parseBoolEnvOverride("ADK_COMPUTER_USE_DEMO_OBSERVE"); ok {
		return v
	}
	if h == nil {
		return false
	}
	return h.currentSettings().DemoObserve
}

func (h *Hub) clearIdleDemoBaseline() {
	if h == nil {
		return
	}
	h.demoObserveMu.Lock()
	h.idleDemoActive = false
	h.idleDemoBaseline = nil
	h.demoObserveMu.Unlock()
}

func (h *Hub) recordDemoStep(step live.DemoStep) bool {
	if h == nil || h.sessionCtx == nil || h.isPrivacyPaused() {
		return false
	}
	if h.desktop != nil {
		snap := h.desktop.Snapshot()
		if snap.SecureInput || snap.ScreenLocked {
			return false
		}
		if safety.IsDenylistedApp(snap.FocusedApp, snap.FocusedWindow) {
			return false
		}
	}
	return h.sessionCtx.RecordDemoStep(step)
}

func (h *Hub) recordSoftYieldDemoStep(edit UserManualEdit) {
	if h == nil || !h.isDemoObserveEnabled() || edit.PrivacyRedacted {
		return
	}
	meaningful := edit.DHashHamming > 0 ||
		edit.PreApp != edit.PostApp ||
		edit.PreWindow != edit.PostWindow ||
		len(edit.AddedControls) > 0 ||
		len(edit.RemovedControls) > 0
	if !meaningful {
		return
	}
	app := edit.PostApp
	if app == "" {
		app = edit.PreApp
	}
	window := edit.PostWindow
	if window == "" {
		window = edit.PreWindow
	}
	var parts []string
	if edit.PreApp != edit.PostApp && (edit.PreApp != "" || edit.PostApp != "") {
		parts = append(parts, fmt.Sprintf("app %q -> %q", edit.PreApp, edit.PostApp))
	} else if edit.PreWindow != edit.PostWindow && (edit.PreWindow != "" || edit.PostWindow != "") {
		parts = append(parts, fmt.Sprintf("window %q -> %q", edit.PreWindow, edit.PostWindow))
	}
	if edit.DHashHamming > 0 {
		parts = append(parts, fmt.Sprintf("%d/64 dHash bits changed", edit.DHashHamming))
	}
	summary := "User manual edit during soft yield"
	if len(parts) > 0 {
		summary += ": " + strings.Join(parts, "; ")
	}
	h.recordDemoStep(live.DemoStep{
		Timestamp:       edit.ResumedAt,
		App:             app,
		Window:          window,
		Source:          "soft_yield",
		Summary:         summary,
		AddedControls:   edit.AddedControls,
		RemovedControls: edit.RemovedControls,
		DHashDelta:      edit.DHashHamming,
	})
}

func (h *Hub) handleIdleDemoTransition(userActive, composerFocused, secureInput, screenLocked bool) {
	if h == nil {
		return
	}
	if secureInput || screenLocked || h.isPrivacyPaused() || !h.isDemoObserveEnabled() {
		h.clearIdleDemoBaseline()
		return
	}
	_, softYieldActive := h.activeTurnForSoftYield()
	if h.FastHandsActive() || softYieldActive {
		h.demoObserveMu.Lock()
		h.idleDemoActive = userActive
		h.idleDemoBaseline = nil
		h.demoObserveMu.Unlock()
		return
	}

	h.demoObserveMu.Lock()
	prevActive := h.idleDemoActive
	h.idleDemoActive = userActive
	var base *idleDemoSnapshot
	if prevActive && !userActive {
		base = h.idleDemoBaseline
		h.idleDemoBaseline = nil
	}
	h.demoObserveMu.Unlock()

	if !prevActive && userActive {
		pre := h.captureSoftYieldState()
		if pre.privacyRedacted || safety.IsDenylistedApp(pre.app, pre.window) {
			return
		}
		h.demoObserveMu.Lock()
		if h.idleDemoActive && !h.isPrivacyPaused() && h.isDemoObserveEnabled() {
			h.idleDemoBaseline = &idleDemoSnapshot{
				captured:  pre,
				startedAt: h.clock(),
			}
		}
		h.demoObserveMu.Unlock()
		return
	}

	if base == nil || composerFocused || h.isPrivacyPaused() || !h.isDemoObserveEnabled() || h.FastHandsActive() {
		return
	}
	post := h.captureSoftYieldState()
	if post.privacyRedacted || safety.IsDenylistedApp(post.app, post.window) {
		return
	}
	dHashDelta := 0
	if base.captured.hasDHash && post.hasDHash {
		dHashDelta = bits.OnesCount64(base.captured.dHash ^ post.dHash)
	}
	added, removed := diffSoftYieldControls(base.captured.controls, post.controls)
	if dHashDelta < idleDemoMinDHashBits && len(added) == 0 && len(removed) == 0 {
		return
	}

	app := post.app
	if app == "" {
		app = base.captured.app
	}
	window := post.window
	if window == "" {
		window = base.captured.window
	}
	var parts []string
	if base.captured.app != post.app && (base.captured.app != "" || post.app != "") {
		parts = append(parts, fmt.Sprintf("app %q -> %q", base.captured.app, post.app))
	} else if base.captured.window != post.window && (base.captured.window != "" || post.window != "") {
		parts = append(parts, fmt.Sprintf("window %q -> %q", base.captured.window, post.window))
	}
	if dHashDelta > 0 {
		parts = append(parts, fmt.Sprintf("%d/64 dHash bits changed", dHashDelta))
	}
	summary := "User manual edit while idle"
	if len(parts) > 0 {
		summary += ": " + strings.Join(parts, "; ")
	}
	h.recordDemoStep(live.DemoStep{
		Timestamp:       h.clock(),
		App:             app,
		Window:          window,
		Source:          "idle_diff",
		Summary:         summary,
		AddedControls:   added,
		RemovedControls: removed,
		DHashDelta:      dHashDelta,
	})
}

func (h *Hub) handleUserClickTargetEvent(ev live.OSReactiveEvent) bool {
	if h == nil || !h.isDemoObserveEnabled() || h.isPrivacyPaused() || len(ev.Payload) == 0 {
		return false
	}
	var fallbackApp, fallbackWin string
	if h.desktop != nil {
		snap := h.desktop.Snapshot()
		if snap.SecureInput || snap.ScreenLocked {
			return false
		}
		if safety.IsDenylistedApp(snap.FocusedApp, snap.FocusedWindow) {
			return false
		}
		fallbackApp = snap.FocusedApp
		fallbackWin = snap.FocusedWindow
	}

	app, _ := ev.Payload["app"].(string)
	if app == "" {
		app, _ = ev.Payload["app_name"].(string)
	}
	if app == "" {
		app = fallbackApp
	}
	window, _ := ev.Payload["window"].(string)
	if window == "" {
		window = fallbackWin
	}
	app = sanitizeSingleLineField(app, 48)
	window = sanitizeSingleLineField(window, 64)
	if safety.IsDenylistedApp(app, window) || clickdriver.IsSensitiveFieldLabel(window) {
		return false
	}

	axRole, _ := ev.Payload["ax_role"].(string)
	if axRole == "" {
		axRole, _ = ev.Payload["role"].(string)
	}
	targetLabel, _ := ev.Payload["target_label"].(string)
	if targetLabel == "" {
		targetLabel, _ = ev.Payload["label"].(string)
	}
	axRole = sanitizeSingleLineField(axRole, 40)
	targetLabel = sanitizeSingleLineField(targetLabel, 96)
	if live.IsSensitiveDemoTarget(axRole, targetLabel) {
		return false
	}

	x, okX := ev.Payload["x"].(int)
	y, okY := ev.Payload["y"].(int)
	hasClick := okX && okY
	if !hasClick && axRole == "" && targetLabel == "" {
		return false
	}

	return h.recordDemoStep(live.DemoStep{
		Timestamp:    h.clock(),
		App:          app,
		Window:       window,
		Source:       "user_click",
		ClickedRole:  axRole,
		ClickedLabel: targetLabel,
		ClickX:       x,
		ClickY:       y,
		HasClick:     hasClick,
	})
}
