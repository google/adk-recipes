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
	"fmt"
	"strings"
	"time"

	"github.com/google/adk-recipes/core/go/computer-use/internal/host/cdp"
	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/core/go/computer-use/internal/safety"
)

func instructionForbidsCDP(goal string) bool {
	low := strings.ToLower(goal)
	for _, needle := range []string{
		"devtools",
		"dev tools",
		"developer tools",
		"remote debugging",
		"without cdp",
		"no cdp",
		"chrome devtools protocol",
	} {
		if strings.Contains(low, needle) {
			return true
		}
	}
	// Check sentence-scoped prohibition mentions of standalone "cdp" so phrasings
	// like "Do not cheat by using ... or CDP" or "Avoid CDP" disable CDP cleanly
	// without falsely blocking unrelated mentions of Chrome or documents.
	for _, sent := range strings.FieldsFunc(low, func(r rune) bool {
		return r == '.' || r == '!' || r == '?' || r == '\n' || r == ';'
	}) {
		if !mentionsBrowserIntrospection(sent) {
			continue
		}
		for _, prohib := range []string{
			"do not", "don't", "dont", "not ", "never", "avoid",
			"forbid", "prohibit", "without", "cannot", "can't",
			"cant", "ban", "disallow", "disable", "cheat",
		} {
			if strings.Contains(sent, prohib) {
				return true
			}
		}
	}
	return false
}

// mentionsBrowserIntrospection reports whether a sentence names a generic
// browser-internals channel that a prohibition in the same sentence would cover.
func mentionsBrowserIntrospection(sent string) bool {
	for _, w := range []string{"cdp", "puppeteer", "playwright", "selenium"} {
		if containsStandaloneWord(sent, w) {
			return true
		}
	}
	for _, phrase := range []string{"page source", "view source", "view-source", "inspect element", "browser automation", "automate the browser"} {
		if strings.Contains(sent, phrase) {
			return true
		}
	}
	return false
}

func containsStandaloneWord(s, word string) bool {
	if word == "" {
		return false
	}
	isWordChar := func(b byte) bool {
		return (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') || b == '_'
	}
	for i := 0; i+len(word) <= len(s); {
		idx := strings.Index(s[i:], word)
		if idx < 0 {
			return false
		}
		pos := i + idx
		leftOK := pos == 0 || !isWordChar(s[pos-1])
		rightPos := pos + len(word)
		rightOK := rightPos == len(s) || !isWordChar(s[rightPos])
		if leftOK && rightOK {
			return true
		}
		i = pos + len(word)
	}
	return false
}

func (r *Planner) handleBrowserInspectTool(
	ctx context.Context,
	bi BrowserInspector,
	args map[string]any,
) map[string]any {
	if bi == nil {
		return map[string]any{"ok": false, "error": "browser_inspect is not attached to a local Chrome CDP endpoint"}
	}
	action := strings.ToLower(strings.TrimSpace(argString(args, "action")))
	tabIdx := -1
	if ti, ok := argIntOK(args, "tab_index"); ok {
		tabIdx = ti
	}
	filter := strings.TrimSpace(argString(args, "filter"))
	callCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	switch action {
	case "tabs":
		tabs, err := bi.InspectTabs(callCtx)
		if err != nil {
			return map[string]any{"ok": false, "error": err.Error()}
		}
		return map[string]any{"ok": true, "action": "tabs", "count": len(tabs), "tabs": tabs}
	case "text":
		tab, text, err := bi.InspectText(callCtx, tabIdx, 8000)
		if err != nil {
			return map[string]any{"ok": false, "error": err.Error()}
		}
		out := map[string]any{
			"ok":     true,
			"action": "text",
			"title":  tab.Title,
			"url":    tab.URL,
			"text":   text,
		}
		if len(tab.Media) > 0 {
			out["visible_media"] = tab.Media
		}
		return out
	case "dom":
		tab, items, err := bi.InspectDOM(callCtx, tabIdx, filter, 100)
		if err != nil {
			return map[string]any{"ok": false, "error": err.Error()}
		}
		out := map[string]any{
			"ok":     true,
			"action": "dom",
			"title":  tab.Title,
			"url":    tab.URL,
			"count":  len(items),
			"items":  items,
		}
		if len(tab.ValidationErrors) > 0 {
			out["validation_errors"] = tab.ValidationErrors
		}
		return out
	default:
		return map[string]any{
			"ok":    false,
			"error": fmt.Sprintf("unknown browser_inspect action %q (want tabs, text, or dom)", action),
		}
	}
}

func (r *Planner) handleBrowserActTool(
	ctx context.Context,
	bi BrowserInspector,
	args map[string]any,
) (map[string]any, bool) {
	if bi == nil {
		return map[string]any{"ok": false, "error": "browser_act is not attached to a local Chrome CDP endpoint"}, false
	}
	actor, ok := bi.(BrowserActor)
	if !ok {
		return map[string]any{"ok": false, "error": "browser_act is not supported by this browser inspector"}, false
	}
	ops, err := cdp.ParseBrowserActOps(args["ops"])
	if err != nil {
		return map[string]any{"ok": false, "error": err.Error()}, false
	}
	// browser_act bypasses the Executor, so dry-run, the always-on hard-deny
	// floor, and full safety evaluation (when enabled) are enforced per op here.
	if r.cfg.Executor.IsDryRunContext(ctx) {
		return map[string]any{
			"ok":     true,
			"status": "dry_run",
			"total":  len(ops),
			"hint":   "browser_act previewed only: dry-run sends no DOM changes",
		}, false
	}
	tabIdx := -1
	if ti, ok := argIntOK(args, "tab_index"); ok {
		tabIdx = ti
	}
	safetyEng := r.cfg.Safety
	if safetyEng == nil && r.cfg.Executor != nil {
		safetyEng = r.cfg.Executor.Safety()
	}
	allowSudo := safetyEng != nil && safetyEng.AllowSudo() && safetyEng.SafetyMode() == protocol.SafetyModeMinimal
	hasMutatingOp := false
	hasPageAction := false
	for _, op := range ops {
		kind := strings.ToLower(strings.TrimSpace(op.Op))
		if kind != "wait_for" {
			hasPageAction = true
		}
		if kind != "wait_for" && kind != "scroll" {
			hasMutatingOp = true
		}
	}
	focusedWindow := ""
	focusedURL := ""
	tabCtx, tabCancel := context.WithTimeout(ctx, 1200*time.Millisecond)
	tabs, tErr := bi.InspectTabs(tabCtx)
	tabCancel()
	if tErr != nil && hasMutatingOp {
		return map[string]any{
			"ok":      false,
			"blocked": true,
			"status":  "unverified_tab",
			"error":   fmt.Sprintf("browser_act blocked (fail-closed): unable to verify target tab URL (%v)", tErr),
		}, false
	}
	if tErr == nil && len(tabs) > 0 {
		pick := tabs[0]
		if tabIdx >= 0 && tabIdx < len(tabs) {
			pick = tabs[tabIdx]
		} else {
			for _, t := range tabs {
				if t.Visible {
					pick = t
					break
				}
			}
		}
		focusedWindow = strings.TrimSpace(pick.Title + " " + pick.URL)
		focusedURL = strings.TrimSpace(pick.URL)
	}
	if isProtectedBrowserVaultURL(focusedURL) {
		return map[string]any{
			"ok":      false,
			"blocked": true,
			"error":   "browser_act blocked: protected browser password manager page",
		}, false
	}
	for i, op := range ops {
		kind := strings.ToLower(strings.TrimSpace(op.Op))
		if kind == "wait_for" || kind == "scroll" {
			continue
		}
		var actCmd protocol.ActionCommand
		switch kind {
		case "fill", "replace_text", "select":
			actCmd = protocol.ActionCommand{Kind: protocol.ActionTypeText, Args: map[string]any{"text": op.Value}}
		case "press":
			actCmd = protocol.ActionCommand{Kind: protocol.ActionPressKey, Args: map[string]any{"key": op.Value}}
		default:
			actCmd = protocol.ActionCommand{
				Kind: protocol.ActionClick,
				Args: map[string]any{"selector": op.Selector, "text": op.Text},
			}
		}
		targetLabel := strings.TrimSpace(op.Text)
		if targetLabel == "" {
			targetLabel = strings.TrimSpace(op.Selector)
		}
		sctx := safety.Context{
			Action:                 actCmd,
			FocusedApp:             "Chrome",
			FocusedWindow:          focusedWindow,
			TargetLabel:            targetLabel,
			SkipRunawayActionCount: true,
			AllowSudo:              allowSudo,
		}
		if v := safety.EvaluateHardDenyFloor(
			sctx,
		); v != nil &&
			(v.Tier == protocol.TierBlock || v.Tier == protocol.TierConfirmRequired) {
			return map[string]any{
				"ok":      false,
				"blocked": true,
				"error":   fmt.Sprintf("ops[%d] blocked: %s", i, v.Reason),
			}, false
		}
		if safetyEng != nil && safetyEng.ChecksEnabled() {
			v := safetyEng.Evaluate(ctx, sctx)
			if v.Tier == protocol.TierBlock || v.Tier == protocol.TierConfirmRequired {
				return map[string]any{
					"ok":      false,
					"blocked": true,
					"tier":    string(v.Tier),
					"error":   fmt.Sprintf("ops[%d] refused by safety engine (%s): %s", i, v.Tier, v.Reason),
				}, false
			}
		}
	}
	if hasPageAction {
		// Fail-closed safety fence: browser_act bypasses actions.Executor/Hub.SendAction,
		// so block DOM mutations/scrolls immediately whenever host safety state is paused,
		// soft-fenced by passive mouse movement, or user is active during an autonomous turn.
		if r.cfg.IsHostSafetyPaused != nil && r.cfg.IsHostSafetyPaused() {
			return map[string]any{
				"ok":     false,
				"status": "aborted",
				"error":  "yielded to user input: host safety state is paused",
			}, false
		}
		r.turnMu.Lock()
		if r.activeTurnMutationsFenced.Load() {
			r.turnMu.Unlock()
			return map[string]any{
				"ok":     false,
				"status": "aborted",
				"error":  "yielded to user input (passive mouse move fenced OS mutations)",
			}, false
		}
		if (r.turnCancel == nil || r.activeTurnAutonomous) &&
			r.cfg.SessionContext != nil && r.cfg.SessionContext.Snapshot().UserActive {
			r.turnMu.Unlock()
			return map[string]any{
				"ok":     false,
				"status": "aborted",
				"error":  "yielded to user input (user active during autonomous OS mutation)",
			}, false
		}
		if hasMutatingOp && r.turnCancel != nil {
			r.activeTurnMutated = true
		}
		r.turnMu.Unlock()
	}
	callCtx, cancel := context.WithTimeout(ctx, 22*time.Second)
	defer cancel()
	res, err := actor.ExecuteDOMBatch(callCtx, tabIdx, ops)
	mutated := false
	for _, st := range res.Steps {
		if st.OK && st.Op != "wait_for" {
			mutated = true
		}
	}
	if err != nil {
		return map[string]any{
			"ok":        false,
			"completed": res.Completed,
			"total":     res.Total,
			"steps":     res.Steps,
			"error":     err.Error(),
		}, mutated
	}
	out := map[string]any{
		"ok":          res.OK,
		"completed":   res.Completed,
		"total":       res.Total,
		"steps":       res.Steps,
		"url":         res.URL,
		"title":       res.Title,
		"url_changed": res.URLChanged,
		"dom":         res.DOM,
	}
	if res.Error != "" {
		out["error"] = res.Error
	}
	if res.TextDiff != "" {
		out["text_diff"] = res.TextDiff
	}
	if len(res.ValidationErrors) > 0 {
		out["validation_errors"] = res.ValidationErrors
	}
	return out, mutated
}

func isProtectedBrowserVaultURL(rawURL string) bool {
	low := strings.ToLower(strings.TrimSpace(rawURL))
	if low == "" {
		return false
	}
	for _, prefix := range []string{
		"chrome://password-manager",
		"chrome://settings/passwords",
		"edge://settings/passwords",
		"edge://wallet/passwords",
		"brave://settings/passwords",
		"about:logins",
	} {
		if strings.HasPrefix(low, prefix) {
			return true
		}
	}
	return false
}
