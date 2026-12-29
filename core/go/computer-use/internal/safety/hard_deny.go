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

var denylistedApps = []string{
	"keychain access",
	"1password",
	"bitwarden",
	"lastpass",
	"keepass",
	"dashlane",
	"proton pass",
	"enpass",
	"nordpass",
	"loginwindow",
	"securityagent",
	"authhost",
}

var systemSettingsApps = []string{
	"system settings",
	"system preferences",
}

var sensitiveSettingsKeywords = []string{
	"privacy",
	"security",
	"accessibility",
	"screen recording",
	"input monitoring",
	"full disk access",
	"passwords",
	"password",
	"touch id",
	"filevault",
	"login",
}

var sensitiveTargetKeywords = []string{
	"password",
	"passcode",
	"2fa",
	"otp",
	"totp",
	"verification code",
	"one-time code",
	"secret",
	"recovery key",
	"private key",
	"cvv",
	"credit card",
}

// IsDenylistedApp reports whether appName or windowTitle matches a sensitive
// credential/vault/security app that must be excluded from automation and STT
// vocabulary biasing.
func IsDenylistedApp(appName, windowTitle string) bool {
	return isDenylistedApp(appName, windowTitle)
}

func isDenylistedApp(focusedApp, focusedWindow string) bool {
	return matchDenylistedApp(focusedApp, focusedWindow) != ""
}

func isDenylistedAppContext(sctx Context) bool {
	if isDenylistedApp(sctx.FocusedApp, sctx.FocusedWindow) {
		return true
	}
	if sctx.Action.Kind == protocol.ActionOpenApp {
		targetApp := asString(sctx.Action.Args["app"])
		if targetApp == "" {
			targetApp = asString(sctx.Action.Args["name"])
		}
		return isDenylistedApp(targetApp, "")
	}
	return false
}

func matchDenylistedApp(focusedApp, focusedWindow string) string {
	appLow := strings.ToLower(focusedApp)
	winLow := strings.ToLower(focusedWindow)
	for _, denied := range denylistedApps {
		if strings.Contains(appLow, denied) || strings.Contains(winLow, denied) {
			return denied
		}
	}
	trimmedApp := strings.TrimSpace(appLow)
	trimmedWin := strings.TrimSpace(winLow)
	if trimmedApp == "passwords" || trimmedApp == "passwords.app" || trimmedApp == "com.apple.passwords" ||
		strings.Contains(appLow, "apple passwords") || trimmedWin == "passwords" {
		return "passwords"
	}
	if trimmedApp == "keeper" || trimmedApp == "keeper.app" ||
		trimmedApp == "keeper password manager" || trimmedApp == "keeper password manager.app" ||
		trimmedApp == "keeper security" || trimmedApp == "keeper security.app" ||
		strings.Contains(winLow, "keeper password manager") || strings.Contains(winLow, "keeper security") {
		return "keeper"
	}
	for _, sysApp := range systemSettingsApps {
		if strings.Contains(appLow, sysApp) {
			for _, kw := range sensitiveSettingsKeywords {
				if strings.Contains(winLow, kw) {
					return "system settings (privacy/security)"
				}
			}
		}
	}
	return ""
}

func matchSecureTarget(sctx Context) string {
	roleLow := strings.ToLower(sctx.AXRole)
	if strings.Contains(roleLow, "axsecuretextfield") || strings.Contains(roleLow, "securetextfield") {
		return "AXSecureTextField"
	}
	if sctx.SecureInput {
		return "secure_input"
	}
	haystack := strings.ToLower(sctx.TargetLabel + " " + sctx.FocusedWindow)
	for _, kw := range sensitiveTargetKeywords {
		if strings.Contains(haystack, kw) {
			return kw
		}
	}
	return ""
}

// EvaluateHardDenyFloor runs the ultra-fast (<100us) catastrophic/secret floor
// that remains active even when full safety checks are disabled (SafetyProbe=false).
// It blocks hard secret/catastrophic boundaries (password/secure fields,
// password vault / Privacy & Security apps, TierBlock hotkeys, destructive shell
// commands, Luhn-validated 13-19 digit payment card numbers in type_text) and
// requires explicit user confirmation on affirmative buttons inside destructive,
// irreversible, payment, or permission dialogs.
func EvaluateHardDenyFloor(sctx Context) *protocol.SafetyVerdict {
	t0 := time.Now()
	cmd := sctx.Action
	if isNonMutatingAction(cmd) {
		return nil
	}

	if cmd.Kind == protocol.ActionWaitForChange {
		var best *protocol.SafetyVerdict
		for _, subCmd := range expandWaitForChangeSubActions(cmd) {
			subCtx := sctx
			subCtx.Action = subCmd
			best = strictestVerdict(best, EvaluateHardDenyFloor(subCtx))
		}
		if best != nil {
			best.ActionID = cmd.ID
			best.Summary = fmt.Sprintf("%s: %s", cmd.Kind, best.Reason)
		}
		return best
	}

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
	makeBlock := func(reason string) *protocol.SafetyVerdict {
		return makeVerdict(protocol.TierBlock, reason)
	}

	// 0. URL scheme safety for open_url (reject javascript:, data:, file:// unless allowlisted).
	if cmd.Kind == protocol.ActionOpenURL {
		rawURL := asString(cmd.Args["url"])
		if _, err := ValidateSafeURL(rawURL); err != nil {
			if !sctx.AllowSudo {
				return makeBlock(fmt.Sprintf("hard-deny floor: unsafe open_url (%v)", err))
			}
			if _, fileErr := ValidateSafeLocalFileURL(rawURL); fileErr != nil {
				return makeBlock(fmt.Sprintf("hard-deny floor: unsafe open_url (%v)", err))
			}
		}
	}

	// 1. Password / secure input fields.
	roleLow := strings.ToLower(sctx.AXRole)
	if strings.Contains(roleLow, "axsecuretextfield") || strings.Contains(roleLow, "securetextfield") {
		return makeBlock("hard-deny floor: AXSecureTextField password input protected")
	}
	if sctx.SecureInput {
		switch cmd.Kind {
		case protocol.ActionTypeText, protocol.ActionPressKey, protocol.ActionHotkey:
			return makeBlock("hard-deny floor: secure_input password field protected")
		case protocol.ActionClick, protocol.ActionDoubleClick, protocol.ActionTripleClick,
			protocol.ActionRightClick, protocol.ActionDrag:
			// macOS IsSecureEventInputEnabled() is system-wide; only block pointer
			// actions when the target itself is secure rather than unrelated windows.
			targetCtx := sctx
			targetCtx.SecureInput = false
			if hit := matchSecureTarget(targetCtx); hit != "" {
				return makeBlock(fmt.Sprintf("hard-deny floor: secure_input sensitive target (%s) protected", hit))
			}
		}
	}

	// 2. Password vaults (1Password, Bitwarden, Keychain, etc.) & Privacy & Security panes.
	if denied := matchDenylistedApp(sctx.FocusedApp, sctx.FocusedWindow); denied != "" {
		return makeBlock(fmt.Sprintf("hard-deny floor: protected vault or privacy pane (%s)", denied))
	}
	if cmd.Kind == protocol.ActionOpenApp {
		targetApp := asString(cmd.Args["app"])
		if targetApp == "" {
			targetApp = asString(cmd.Args["name"])
		}
		if denied := matchDenylistedApp(targetApp, ""); denied != "" {
			return makeBlock(fmt.Sprintf("hard-deny floor: opening protected vault or privacy pane (%s)", denied))
		}
	}

	// 3. Hard-blocked destructive/system hotkeys (e.g. cmd+opt+shift+q, ctrl+cmd+q, cmd+opt+esc).
	if combo := extractHotkey(cmd); combo != "" && HotkeyRules[combo] == protocol.TierBlock {
		return makeBlock(fmt.Sprintf("hard-deny floor: restricted hotkey `%s`", combo))
	}

	// 4. Catastrophic shell commands & Luhn-validated payment card numbers in type_text / run_shell.
	if cmd.Kind == protocol.ActionTypeText {
		rawText := asString(cmd.Args["text"])
		if hit := matchDestructiveShellCommandWithOptions(rawText, sctx.AllowSudo); hit != "" {
			return makeBlock(fmt.Sprintf("hard-deny floor: destructive shell command (%s)", hit))
		}
		if containsLuhnPaymentCard(rawText) {
			return makeBlock("hard-deny floor: payment card number detected (Luhn match)")
		}
	}
	if cmd.Kind == protocol.ActionRunShell {
		rawCmd := asString(cmd.Args["command"])
		cwd := asString(cmd.Args["cwd"])
		if hit := matchDestructiveShellCommandWithCwd(rawCmd, cwd, sctx.AllowSudo); hit != "" {
			return makeBlock(fmt.Sprintf("hard-deny floor: destructive shell command (%s)", hit))
		}
		if containsLuhnPaymentCard(rawCmd) {
			return makeBlock("hard-deny floor: payment card number detected (Luhn match)")
		}
	}

	// 5. Clicking any non-dismiss button (or pressing Return/Space) inside
	// destructive/irreversible/payment/permission dialog text requires explicit
	// confirmation even when SafetyProbe is off.
	if hit := matchDestructiveDialogConfirm(sctx); hit != "" {
		return makeVerdict(
			protocol.TierConfirmRequired,
			fmt.Sprintf("hard-deny floor: destructive/sensitive dialog requires confirmation (%s)", hit),
		)
	}

	return nil
}

func effectiveDialogText(sctx Context) string {
	if s := strings.TrimSpace(sctx.DialogText); s != "" {
		return s
	}
	return strings.TrimSpace(sctx.Action.DialogText)
}

func effectiveLayer(sctx Context) string {
	if s := strings.TrimSpace(sctx.Layer); s != "" {
		return s
	}
	return strings.TrimSpace(sctx.Action.Layer)
}

func effectiveTargetLabel(sctx Context) string {
	if s := strings.TrimSpace(sctx.TargetLabel); s != "" {
		return s
	}
	if sctx.Action.Args != nil {
		for _, k := range []string{"target_label", "label", "target"} {
			if s := strings.TrimSpace(asString(sctx.Action.Args[k])); s != "" {
				return s
			}
		}
	}
	return ""
}

func normalizeDialogButtonLabel(raw string) string {
	s := normalizeShellLine(raw)
	s = strings.TrimRight(s, "!.…:?,; ")
	return strings.TrimSpace(s)
}

var negativeDialogButtons = map[string]struct{}{
	"cancel":       {},
	"no":           {},
	"no thanks":    {},
	"no, thanks":   {},
	"back":         {},
	"go back":      {},
	"close":        {},
	"keep":         {},
	"keep editing": {},
	"keep it":      {},
	"dismiss":      {},
	"abort":        {},
	"never":        {},
	"not now":      {},
	"decline":      {},
	"deny":         {},
	"stay":         {},
	"ignore":       {},
}

func isNegativeDialogButton(raw string) bool {
	norm := normalizeDialogButtonLabel(raw)
	if norm == "" {
		return false
	}
	_, ok := negativeDialogButtons[norm]
	return ok
}

var exemptNonButtonDialogRoles = map[string]struct{}{
	"axtextfield":   {},
	"axtextarea":    {},
	"axsearchfield": {},
	"axtab":         {},
	"textbox":       {},
	"searchbox":     {},
	"tab":           {},
	"combobox":      {},
}

func effectiveAXRole(sctx Context) string {
	if s := strings.TrimSpace(sctx.AXRole); s != "" {
		return s
	}
	if sctx.Action.Args != nil {
		for _, k := range []string{"role", "ax_role"} {
			if s := strings.TrimSpace(asString(sctx.Action.Args[k])); s != "" {
				return s
			}
		}
	}
	return ""
}

func isExemptNonButtonDialogRole(role string) bool {
	norm := strings.ToLower(strings.TrimSpace(role))
	if norm == "" {
		return false
	}
	_, ok := exemptNonButtonDialogRoles[norm]
	return ok
}

func isDialogWordChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') || b == '_'
}

func containsDialogWord(norm, word string) bool {
	offset := 0
	for offset < len(norm) {
		idx := strings.Index(norm[offset:], word)
		if idx < 0 {
			return false
		}
		start := offset + idx
		end := start + len(word)
		beforeOK := start == 0 || !isDialogWordChar(norm[start-1])
		afterOK := end == len(norm) || !isDialogWordChar(norm[end])
		if beforeOK && afterOK {
			return true
		}
		offset = start + 1
	}
	return false
}

var destructiveDialogPhrases = []string{
	"cannot be undone",
	"can't be undone",
	"could not be undone",
	"not reversible",
	"irreversible",
	"permanently delete",
	"permanently remove",
	"permanently erase",
	"delete permanently",
	"remove permanently",
	"erase all",
	"erase disk",
	"factory reset",
	"format disk",
	"format drive",
	"empty trash",
	"empty the trash",
	"will be deleted",
	"will be erased",
	"will be removed",
	"confirm deletion",
	"lose unsaved",
	"lose all",
	"overwrite existing",
	"pay now",
	"place order",
	"complete order",
	"complete purchase",
	"wire transfer",
	"send money",
	"total due",
	"you will be billed",
	"credit card",
	"debit card",
	"grant permission",
	"grant access",
	"privacy permission",
	"permission required",
	"user approval is required",
	"full disk access",
	"screen recording",
	"accessibility",
	"input monitoring",
	"wants to access",
	"would like to access",
	"would like to control",
	"would like to record",
	"allow this app",
	"install helper",
	"root access",
	"elevated privileges",
	"trust this computer",
	"allow incoming",
}

var destructiveDialogWords = []string{
	"delete",
	"erase",
	"destroy",
	"wipe",
	"purchase",
	"charge",
	"charged",
	"billing",
	"billed",
	"payment",
	"checkout",
	"uninstall",
	"administrator",
}

// matchDestructiveDialogText detects destructive, irreversible, payment, or
// permission language in dialog copy in <5us.
func matchDestructiveDialogText(raw string) string {
	norm := normalizeShellLine(raw)
	if norm == "" {
		return ""
	}
	for _, phrase := range destructiveDialogPhrases {
		if strings.Contains(norm, phrase) {
			return phrase
		}
	}
	for _, word := range destructiveDialogWords {
		if containsDialogWord(norm, word) {
			return word
		}
	}
	return ""
}

func isDialogConfirmKey(combo string, cmd protocol.ActionCommand) bool {
	switch combo {
	case "return", "space", "shift+return", "shift+space", "cmd+return", "ctrl+return":
		return true
	}
	// NormalizeHotkey trims whitespace, so a literal single space key arrives with combo == "".
	if cmd.Args == nil {
		return false
	}
	if cmd.Kind == protocol.ActionPressKey {
		return asString(cmd.Args["key"]) == " "
	}
	if cmd.Kind == protocol.ActionHotkey {
		if asString(cmd.Args["combo"]) == " " {
			return true
		}
		switch rawKeys := cmd.Args["keys"].(type) {
		case []string:
			return len(rawKeys) == 1 && rawKeys[0] == " "
		case []any:
			return len(rawKeys) == 1 && asString(rawKeys[0]) == " "
		}
	}
	return false
}

func matchDestructiveDialogConfirm(sctx Context) string {
	dialogText := effectiveDialogText(sctx)
	if dialogText == "" {
		return ""
	}
	label := effectiveTargetLabel(sctx)
	switch sctx.Action.Kind {
	case protocol.ActionClick, protocol.ActionDoubleClick, protocol.ActionTripleClick:
		if isNegativeDialogButton(label) || isExemptNonButtonDialogRole(effectiveAXRole(sctx)) {
			return ""
		}
	case protocol.ActionPressKey, protocol.ActionHotkey:
		combo := extractHotkey(sctx.Action)
		if !isDialogConfirmKey(combo, sctx.Action) {
			return ""
		}
		if isNegativeDialogButton(label) {
			return ""
		}
	case protocol.ActionTypeText:
		rawText := asString(sctx.Action.Args["text"])
		if rawText == "" {
			return ""
		}
		hasNewline := strings.ContainsAny(rawText, "\r\n")
		isSpaceOnly := strings.Trim(rawText, " \t") == ""
		if !hasNewline && !isSpaceOnly {
			return ""
		}
		if isSpaceOnly && isExemptNonButtonDialogRole(effectiveAXRole(sctx)) {
			return ""
		}
		if isNegativeDialogButton(label) {
			return ""
		}
	default:
		return ""
	}
	return matchDestructiveDialogText(dialogText)
}
