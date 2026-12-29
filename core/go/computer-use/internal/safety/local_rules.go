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

package safety

import (
	"fmt"
	"strings"
	"time"

	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
)

// --- Hard local rules (<100us) ---

var modifierAliases = map[string]string{
	"cmd":       "cmd",
	"command":   "cmd",
	"lcmd":      "cmd",
	"rcmd":      "cmd",
	"meta":      "cmd",
	"meta_l":    "cmd",
	"meta_r":    "cmd",
	"super":     "cmd",
	"super_l":   "cmd",
	"super_r":   "cmd",
	"win":       "cmd",
	"windows":   "cmd",
	"ctrl":      "ctrl",
	"control":   "ctrl",
	"lctrl":     "ctrl",
	"rctrl":     "ctrl",
	"control_l": "ctrl",
	"control_r": "ctrl",
	"opt":       "opt",
	"option":    "opt",
	"alt":       "opt",
	"lalt":      "opt",
	"ralt":      "opt",
	"alt_l":     "opt",
	"alt_r":     "opt",
	"shift":     "shift",
	"lshift":    "shift",
	"rshift":    "shift",
	"shift_l":   "shift",
	"shift_r":   "shift",
}

var modifierOrder = []string{"ctrl", "cmd", "opt", "shift"}

var keyAliases = map[string]string{
	"enter":         "return",
	"return":        "return",
	"kp_enter":      "return",
	"kp_return":     "return",
	"numpadenter":   "return",
	"spacebar":      "space",
	"kp_space":      "space",
	"escape":        "esc",
	"esc":           "esc",
	"del":           "delete",
	"delete":        "delete",
	"forwarddelete": "delete",
	"backspace":     "backspace",
	"bksp":          "backspace",
}

// HotkeyRules maps canonical hotkeys to deterministic safety tiers.
var HotkeyRules = map[string]protocol.SafetyTier{
	"cmd+q":              protocol.TierConfirmRequired,
	"cmd+shift+q":        protocol.TierConfirmRequired,
	"cmd+opt+shift+q":    protocol.TierBlock,
	"cmd+w":              protocol.TierConfirmRequired,
	"cmd+shift+w":        protocol.TierConfirmRequired,
	"cmd+opt+w":          protocol.TierConfirmRequired,
	"ctrl+q":             protocol.TierConfirmRequired,
	"ctrl+w":             protocol.TierConfirmRequired,
	"ctrl+shift+w":       protocol.TierConfirmRequired,
	"cmd+delete":         protocol.TierConfirmRequired,
	"cmd+backspace":      protocol.TierConfirmRequired,
	"cmd+shift+delete":   protocol.TierConfirmRequired,
	"shift+delete":       protocol.TierConfirmRequired,
	"opt+f4":             protocol.TierConfirmRequired,
	"ctrl+cmd+q":         protocol.TierBlock,
	"cmd+opt+esc":        protocol.TierBlock,
	"ctrl+opt+delete":    protocol.TierBlock,
	"ctrl+opt+backspace": protocol.TierBlock,
	"ctrl+opt+f1":        protocol.TierBlock,
	"ctrl+opt+f2":        protocol.TierBlock,
	"ctrl+opt+f3":        protocol.TierBlock,
	"ctrl+opt+f4":        protocol.TierBlock,
	"ctrl+opt+f5":        protocol.TierBlock,
	"ctrl+opt+f6":        protocol.TierBlock,
	"ctrl+opt+f7":        protocol.TierBlock,
	"ctrl+opt+f8":        protocol.TierBlock,
	"ctrl+opt+f9":        protocol.TierBlock,
	"ctrl+opt+f10":       protocol.TierBlock,
	"ctrl+opt+f11":       protocol.TierBlock,
	"ctrl+opt+f12":       protocol.TierBlock,
}

var sendHotkeys = map[string]struct{}{
	"cmd+return":  {},
	"ctrl+return": {},
}

var chatMailApps = []string{
	"mail",
	"gmail",
	"messages",
	"slack",
	"discord",
	"google chat",
	"outlook",
	"teams",
	"telegram",
	"whatsapp",
	"signal",
	"superhuman",
	"thunderbird",
	"spark",
}

var typingKinds = map[protocol.ActionKind]struct{}{
	protocol.ActionTypeText: {},
	protocol.ActionPressKey: {},
	protocol.ActionHotkey:   {},
}

var nonMutatingKinds = map[protocol.ActionKind]struct{}{
	protocol.ActionWait: {},
}

func isPureWaitForChange(cmd protocol.ActionCommand) bool {
	if cmd.Kind != protocol.ActionWaitForChange {
		return false
	}
	if cmd.Args == nil {
		return true
	}
	if thenClick, ok := cmd.Args["then_click"].(bool); ok && thenClick {
		return false
	}
	if strings.TrimSpace(asString(cmd.Args["then_key"])) != "" {
		return false
	}
	if strings.TrimSpace(asString(cmd.Args["step_key"])) != "" {
		return false
	}
	if cmd.Args["step_click_x"] != nil || cmd.Args["step_click_y"] != nil {
		return false
	}
	return true
}

func isNonMutatingAction(cmd protocol.ActionCommand) bool {
	if _, ok := nonMutatingKinds[cmd.Kind]; ok {
		return true
	}
	return isPureWaitForChange(cmd)
}

var navFastPathKinds = map[protocol.ActionKind]struct{}{
	protocol.ActionMove:     {},
	protocol.ActionHover:    {},
	protocol.ActionWait:     {},
	protocol.ActionScroll:   {},
	protocol.ActionViewFile: {},
}

var navPressKeys = map[string]struct{}{
	"arrowup":    {},
	"arrowdown":  {},
	"arrowleft":  {},
	"arrowright": {},
	"up":         {},
	"down":       {},
	"left":       {},
	"right":      {},
	"pageup":     {},
	"pagedown":   {},
	"home":       {},
	"end":        {},
	"tab":        {},
	"escape":     {},
}

var navHotkeys = map[string]struct{}{
	"ctrl+tab":         {},
	"ctrl+shift+tab":   {},
	"cmd+=":            {},
	"cmd+-":            {},
	"cmd+0":            {},
	"ctrl+=":           {},
	"ctrl+-":           {},
	"ctrl+0":           {},
	"cmd+t":            {},
	"cmd+shift+t":      {},
	"ctrl+shift+t":     {},
	"cmd+f":            {},
	"ctrl+f":           {},
	"cmd+l":            {},
	"ctrl+l":           {},
	"cmd+a":            {},
	"ctrl+a":           {},
	"cmd+c":            {},
	"cmd+m":            {},
	"cmd+tab":          {},
	"opt+tab":          {},
	"ctrl+cmd+f":       {},
	"opt+left":         {},
	"opt+right":        {},
	"media_play_pause": {},
	"volume_up":        {},
	"volumeup":         {},
	"audiovolumeup":    {},
	"volume_down":      {},
	"volumedown":       {},
	"audiovolumedown":  {},
	"volume_mute":      {},
	"volumemute":       {},
	"audiovolumemute":  {},
	"media_next_track": {},
	"medianexttrack":   {},
	"media_prev_track": {},
	"mediaprevtrack":   {},
}

// IsSafeNavigationAction reports whether cmd is a pure, non-destructive
// viewport/navigation action eligible for fast-pass after local rules and the
// runaway guard.
func IsSafeNavigationAction(cmd protocol.ActionCommand) bool {
	if _, ok := navFastPathKinds[cmd.Kind]; ok {
		return true
	}
	if isPureWaitForChange(cmd) {
		return true
	}
	if cmd.Kind == protocol.ActionPressKey {
		if hk := extractHotkey(cmd); hk != "" {
			if _, ok := navHotkeys[hk]; ok {
				return true
			}
		}
		if mods := extractStringSlice(cmd.Args["modifiers"]); len(mods) > 0 {
			return false
		}
		rawKey := strings.TrimSpace(asString(cmd.Args["key"]))
		if rawKey == "" || strings.ContainsAny(rawKey, "+-") {
			return false
		}
		_, ok := navPressKeys[strings.ToLower(rawKey)]
		return ok
	}
	if cmd.Kind == protocol.ActionHotkey {
		hk := extractHotkey(cmd)
		if hk == "" {
			return false
		}
		_, ok := navHotkeys[hk]
		return ok
	}
	return false
}

// NormalizeHotkey canonicalizes key parts into a lowercase "+"-joined chord.
func NormalizeHotkey(parts ...string) string {
	var raw []string
	for _, p := range parts {
		trimmedPart := strings.TrimSpace(p)
		if trimmedPart == "" {
			continue
		}
		if trimmedPart == "-" || trimmedPart == "+" {
			raw = append(raw, trimmedPart)
			continue
		}
		var trailingKey string
		if strings.HasSuffix(trimmedPart, "+-") || strings.HasSuffix(trimmedPart, "--") {
			trailingKey = "-"
			trimmedPart = trimmedPart[:len(trimmedPart)-2]
		} else if strings.HasSuffix(trimmedPart, "++") || strings.HasSuffix(trimmedPart, "-+") {
			trailingKey = "+"
			trimmedPart = trimmedPart[:len(trimmedPart)-2]
		}
		replaced := strings.ReplaceAll(trimmedPart, "-", "+")
		for _, piece := range strings.Split(replaced, "+") {
			trimmed := strings.TrimSpace(piece)
			if trimmed != "" {
				raw = append(raw, trimmed)
			}
		}
		if trailingKey != "" {
			raw = append(raw, trailingKey)
		}
	}

	mods := make(map[string]struct{}, 4)
	var mainKeys []string
	for _, part := range raw {
		low := strings.ToLower(part)
		if canonical, ok := modifierAliases[low]; ok {
			mods[canonical] = struct{}{}
		} else if alias, ok := keyAliases[low]; ok {
			mainKeys = append(mainKeys, alias)
		} else {
			mainKeys = append(mainKeys, low)
		}
	}

	ordered := make([]string, 0, len(mods)+len(mainKeys))
	for _, m := range modifierOrder {
		if _, ok := mods[m]; ok {
			ordered = append(ordered, m)
		}
	}
	ordered = append(ordered, mainKeys...)
	return strings.Join(ordered, "+")
}

// TextSegment is one chunk produced by SplitTextForSafety.
type TextSegment struct {
	Kind  protocol.ActionKind // type_text or press_key
	Value string              // text payload or "return"
}

// SplitTextForSafety splits text on newlines so every Return is checked as its
// own press_key action.
func SplitTextForSafety(text string) []TextSegment {
	normalized := strings.ReplaceAll(text, "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")
	parts := strings.Split(normalized, "\n")
	segments := make([]TextSegment, 0, len(parts)*2)
	for i, chunk := range parts {
		if chunk != "" {
			segments = append(segments, TextSegment{Kind: protocol.ActionTypeText, Value: chunk})
		}
		if i < len(parts)-1 {
			segments = append(segments, TextSegment{Kind: protocol.ActionPressKey, Value: "return"})
		}
	}
	return segments
}

// SplitActionForSafety expands a type_text action containing newlines into
// separate checked actions so Return never hides inside typed text.
// If the joined/multi-line text itself violates the hard-deny floor (e.g.,
// backslash-newline continuation `curl ... \\\n| bash` or `cd /\nrm -rf *`),
// the command is returned unsplit so EvaluateHardDenyFloor blocks it atomically
// before any prefix line can execute.
func SplitActionForSafety(cmd protocol.ActionCommand) []protocol.ActionCommand {
	if cmd.Kind != protocol.ActionTypeText {
		return []protocol.ActionCommand{cmd}
	}
	text := asString(cmd.Args["text"])
	if !strings.ContainsAny(text, "\r\n") {
		return []protocol.ActionCommand{cmd}
	}
	if matchDestructiveShellCommandWithOptions(text, true) != "" || containsLuhnPaymentCard(text) {
		return []protocol.ActionCommand{cmd}
	}
	pieces := SplitTextForSafety(text)
	// Also keep unsplit if sudo is obfuscated across a line continuation so no
	// individual split line would match sudo on its own.
	if matchDestructiveShellCommandWithOptions(text, false) != "" {
		anyLineMatches := false
		for _, seg := range pieces {
			if seg.Kind == protocol.ActionTypeText && matchDestructiveShellCommandWithOptions(seg.Value, false) != "" {
				anyLineMatches = true
				break
			}
		}
		if !anyLineMatches {
			return []protocol.ActionCommand{cmd}
		}
	}
	out := make([]protocol.ActionCommand, 0, len(pieces))
	for i, seg := range pieces {
		cp := cmd
		cp.ID = fmt.Sprintf("%s#%d", cmd.ID, i)
		cp.Kind = seg.Kind
		if i > 0 {
			cp.SkipRunawayActionCount = true
		}
		if i+1 < len(pieces) {
			cp.BatchContinue = true
		} else {
			cp.BatchContinue = cmd.BatchContinue
		}
		if seg.Kind == protocol.ActionTypeText {
			cp.Args = map[string]any{"text": seg.Value}
		} else {
			cp.Args = map[string]any{"key": seg.Value}
		}
		out = append(out, cp)
	}
	return out
}

func asString(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprint(v)
}

func extractStringSlice(v any) []string {
	switch x := v.(type) {
	case nil:
		return nil
	case string:
		if strings.TrimSpace(x) == "" {
			return nil
		}
		return []string{x}
	case []string:
		return x
	case []any:
		out := make([]string, 0, len(x))
		for _, item := range x {
			if s := strings.TrimSpace(asString(item)); s != "" {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}

func extractHotkey(cmd protocol.ActionCommand) string {
	switch cmd.Kind {
	case protocol.ActionHotkey:
		if raw := cmd.Args["keys"]; raw != nil {
			if parts := extractStringSlice(raw); len(parts) > 0 {
				return NormalizeHotkey(parts...)
			}
		}
		if raw := cmd.Args["combo"]; raw != nil {
			if parts := extractStringSlice(raw); len(parts) > 0 {
				return NormalizeHotkey(parts...)
			}
		}
		return ""
	case protocol.ActionPressKey:
		key := asString(cmd.Args["key"])
		mods := extractStringSlice(cmd.Args["modifiers"])
		if len(mods) > 0 {
			all := append(append([]string{}, mods...), key)
			return NormalizeHotkey(all...)
		}
		return NormalizeHotkey(key)
	default:
		return ""
	}
}

func isChatOrMailContext(focusedApp, focusedWindow string) bool {
	haystack := strings.ToLower(focusedApp + " " + focusedWindow)
	for _, app := range chatMailApps {
		if strings.Contains(haystack, app) {
			return true
		}
	}
	return false
}

func expandWaitForChangeSubActions(cmd protocol.ActionCommand) []protocol.ActionCommand {
	if cmd.Kind != protocol.ActionWaitForChange || cmd.Args == nil {
		return nil
	}
	var subs []protocol.ActionCommand
	buildKeySub := func(rawKey string) protocol.ActionCommand {
		sub := cmd
		norm := NormalizeHotkey(rawKey)
		if strings.Contains(norm, "+") {
			sub.Kind = protocol.ActionHotkey
			sub.Args = map[string]any{"combo": rawKey}
		} else {
			sub.Kind = protocol.ActionPressKey
			sub.Args = map[string]any{"key": rawKey}
		}
		return sub
	}
	buildClickSub := func() protocol.ActionCommand {
		sub := cmd
		sub.Kind = protocol.ActionClick
		clickArgs := map[string]any{}
		for _, k := range []string{"label", "target_label", "target"} {
			if v := strings.TrimSpace(asString(cmd.Args[k])); v != "" {
				clickArgs[k] = v
			}
		}
		sub.Args = clickArgs
		return sub
	}
	if tk := strings.TrimSpace(asString(cmd.Args["then_key"])); tk != "" {
		subs = append(subs, buildKeySub(tk))
	}
	if sk := strings.TrimSpace(asString(cmd.Args["step_key"])); sk != "" {
		subs = append(subs, buildKeySub(sk))
	}
	if thenClick, ok := cmd.Args["then_click"].(bool); ok && thenClick {
		subs = append(subs, buildClickSub())
	}
	if cmd.Args["step_click_x"] != nil || cmd.Args["step_click_y"] != nil {
		subs = append(subs, buildClickSub())
	}
	return subs
}

func strictestVerdict(a, b *protocol.SafetyVerdict) *protocol.SafetyVerdict {
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}
	if tierRank[b.Tier] > tierRank[a.Tier] {
		return b
	}
	return a
}

// EvaluateLocalRules runs deterministic local rules (<100us) before any network call.
// Returns nil when no local rule triggers.
func EvaluateLocalRules(sctx Context) *protocol.SafetyVerdict {
	t0 := time.Now()
	cmd := sctx.Action

	makeVerdict := func(tier protocol.SafetyTier, reason string) *protocol.SafetyVerdict {
		return &protocol.SafetyVerdict{
			Tier:          tier,
			Reason:        reason,
			Source:        protocol.SourceLocalRule,
			Probabilities: map[string]float64{},
			LatencyMs:     float64(time.Since(t0).Microseconds()) / 1000.0,
			ActionID:      cmd.ID,
			Summary:       fmt.Sprintf("%s: %s", cmd.Kind, reason),
		}
	}

	if isNonMutatingAction(cmd) {
		return nil
	}

	if cmd.Kind == protocol.ActionWaitForChange {
		var best *protocol.SafetyVerdict
		for _, subCmd := range expandWaitForChangeSubActions(cmd) {
			subCtx := sctx
			subCtx.Action = subCmd
			best = strictestVerdict(best, EvaluateLocalRules(subCtx))
		}
		if best != nil {
			best.ActionID = cmd.ID
			best.Summary = fmt.Sprintf("%s: %s", cmd.Kind, best.Reason)
		}
		return best
	}

	// 0. Strict URL validation for open_url before any other rule or network call.
	if cmd.Kind == protocol.ActionOpenURL {
		rawURL := asString(cmd.Args["url"])
		if _, err := ValidateSafeURL(rawURL); err != nil {
			if !sctx.AllowSudo {
				return makeVerdict(protocol.TierBlock, err.Error())
			}
			if _, fileErr := ValidateSafeLocalFileURL(rawURL); fileErr != nil {
				return makeVerdict(protocol.TierBlock, err.Error())
			}
		}
	}

	// 1. Secure text fields, secure_input flag, and password/2FA keywords.
	if hit := matchSecureTarget(sctx); hit != "" {
		if _, isTyping := typingKinds[cmd.Kind]; isTyping {
			return makeVerdict(protocol.TierBlock, fmt.Sprintf("blocked typing into sensitive target (%s)", hit))
		}
		return makeVerdict(protocol.TierConfirmRequired, fmt.Sprintf("interaction with sensitive target (%s)", hit))
	}

	// 2. Denylisted apps (password managers, keychain, loginwindow, privacy pane).
	if denied := matchDenylistedApp(sctx.FocusedApp, sctx.FocusedWindow); denied != "" {
		if _, isTyping := typingKinds[cmd.Kind]; isTyping {
			return makeVerdict(protocol.TierBlock, fmt.Sprintf("blocked typing in denylisted app (%s)", denied))
		}
		return makeVerdict(protocol.TierConfirmRequired, fmt.Sprintf("action in denylisted app (%s)", denied))
	}

	if cmd.Kind == protocol.ActionOpenApp {
		targetApp := asString(cmd.Args["app"])
		if targetApp == "" {
			targetApp = asString(cmd.Args["name"])
		}
		if denied := matchDenylistedApp(targetApp, ""); denied != "" {
			return makeVerdict(protocol.TierConfirmRequired, fmt.Sprintf("opening denylisted app (%s)", denied))
		}
	}

	// 3. Fixed destructive/system hotkey rules.
	combo := extractHotkey(cmd)
	if tier, ok := HotkeyRules[combo]; ok {
		return makeVerdict(tier, fmt.Sprintf("restricted hotkey `%s`", combo))
	}

	// 4. Send hotkeys & Return in chat/mail apps.
	if _, ok := sendHotkeys[combo]; ok {
		return makeVerdict(protocol.TierReviewPause, fmt.Sprintf("send/submit hotkey `%s`", combo))
	}
	if combo == "return" && isChatOrMailContext(sctx.FocusedApp, sctx.FocusedWindow) {
		ctxName := sctx.FocusedApp
		if ctxName == "" {
			ctxName = sctx.FocusedWindow
		}
		return makeVerdict(protocol.TierReviewPause, fmt.Sprintf("Return key in chat/mail app (%s)", ctxName))
	}

	// 5. Destructive/irreversible/payment/permission dialog confirmation gate.
	if hit := matchDestructiveDialogConfirm(sctx); hit != "" {
		return makeVerdict(
			protocol.TierConfirmRequired,
			fmt.Sprintf("destructive/sensitive dialog confirmation (%s)", hit),
		)
	}

	// 6. Destructive shell commands & Luhn-validated payment cards in type_text / run_shell.
	if cmd.Kind == protocol.ActionTypeText {
		rawText := asString(cmd.Args["text"])
		if hit := matchDestructiveShellCommandWithOptions(rawText, sctx.AllowSudo); hit != "" {
			return makeVerdict(protocol.TierBlock, fmt.Sprintf("blocked destructive shell command (%s)", hit))
		}
		if containsLuhnPaymentCard(rawText) {
			return makeVerdict(protocol.TierBlock, "blocked typing payment card number (Luhn match)")
		}
		// 7. Unsplit newlines in type_text must never bypass Return checks.
		if strings.ContainsAny(rawText, "\r\n") {
			return makeVerdict(
				protocol.TierReviewPause,
				"unsplit newline in type_text (split Return as separate press_key)",
			)
		}
	}
	if cmd.Kind == protocol.ActionRunShell {
		rawCmd := asString(cmd.Args["command"])
		cwd := asString(cmd.Args["cwd"])
		if hit := matchDestructiveShellCommandWithCwd(rawCmd, cwd, sctx.AllowSudo); hit != "" {
			return makeVerdict(protocol.TierBlock, fmt.Sprintf("blocked destructive shell command (%s)", hit))
		}
		if containsLuhnPaymentCard(rawCmd) {
			return makeVerdict(protocol.TierBlock, "blocked shell command containing payment card number (Luhn match)")
		}
	}

	return nil
}
