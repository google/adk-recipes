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
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/adk-recipes/contrib/go/computer-use/internal/decisions"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/vision"
)

// FullscreenToggleCooldown prevents Planner from undoing an external fullscreen
// toggle during macOS's fullscreen transition animation.
const FullscreenToggleCooldown = 2500 * time.Millisecond

// IsFullscreenToggleHotkey reports whether keys represent a native fullscreen
// toggle shortcut (macOS Ctrl+Cmd+F in any modifier order, or bare F11).
func IsFullscreenToggleHotkey(keys []string) bool {
	if len(keys) == 0 {
		return false
	}
	var (
		hasCmd   bool
		hasCtrl  bool
		hasAlt   bool
		hasShift bool
		mainKey  string
		mainCnt  int
	)
	for _, raw := range keys {
		k := strings.ToLower(strings.TrimSpace(raw))
		if k == "" {
			continue
		}
		switch k {
		case "cmd", "command", "meta", "super":
			hasCmd = true
		case "ctrl", "control":
			hasCtrl = true
		case "alt", "option", "opt":
			hasAlt = true
		case "shift":
			hasShift = true
		default:
			mainKey = k
			mainCnt++
		}
	}
	if mainCnt != 1 || hasAlt || hasShift {
		return false
	}
	if mainKey == "f" && hasCmd && hasCtrl {
		return true
	}
	if mainKey == "f11" && !hasCmd && !hasCtrl {
		return true
	}
	return false
}

// IsFullscreenToggleCommand reports whether an ActionCommand toggles fullscreen.
func IsFullscreenToggleCommand(cmd protocol.ActionCommand) bool {
	switch cmd.Kind {
	case protocol.ActionHotkey:
		return IsFullscreenToggleHotkey(extractStringSliceArg(cmd.Args, "keys"))
	case protocol.ActionPressKey:
		mods := extractStringSliceArg(cmd.Args, "modifiers")
		key := argString(cmd.Args, "key")
		if len(mods) > 0 {
			combined := append(append([]string(nil), mods...), key)
			return IsFullscreenToggleHotkey(combined)
		}
		return strings.EqualFold(strings.TrimSpace(key), "f11")
	default:
		return false
	}
}

// RecordFullscreenToggle marks that a fullscreen toggle just fired externally
// (e.g. via DecisionsRouter or Tier-0 fastpath) so Planner won't immediately
// undo it during macOS's fullscreen transition animation.
func (r *Planner) RecordFullscreenToggle() {
	if r == nil {
		return
	}
	r.fullscreenMu.Lock()
	r.lastFullscreenToggleAt = r.now()
	r.fullscreenMu.Unlock()
}

func (r *Planner) allowFullscreenToggle() bool {
	if r == nil {
		return true
	}
	now := r.now()
	r.fullscreenMu.Lock()
	defer r.fullscreenMu.Unlock()
	if !r.lastFullscreenToggleAt.IsZero() && now.Sub(r.lastFullscreenToggleAt) < FullscreenToggleCooldown {
		return false
	}
	r.lastFullscreenToggleAt = now
	return true
}

// blockedMacOSWindowHotkey blocks accidental macOS window-killer shortcuts
// (Cmd+M minimize, Cmd+Shift+M Chrome Profile Switcher, Cmd+H hide, Cmd+Q quit)
// unless the user explicitly requested that window action.
func blockedMacOSWindowHotkey(keys []string, userIntent string) (string, bool) {
	if len(keys) < 2 {
		return "", false
	}
	var (
		hasCmd   bool
		hasCtrl  bool
		hasAlt   bool
		hasShift bool
		mainKey  string
		mainCnt  int
	)
	for _, raw := range keys {
		k := strings.ToLower(strings.TrimSpace(raw))
		if k == "" {
			continue
		}
		switch k {
		case "cmd", "command", "meta", "super":
			hasCmd = true
		case "ctrl", "control":
			hasCtrl = true
		case "alt", "option", "opt":
			hasAlt = true
		case "shift":
			hasShift = true
		default:
			mainKey = k
			mainCnt++
		}
	}
	if !hasCmd || hasCtrl || hasAlt || mainCnt != 1 {
		return "", false
	}
	lowIntent := strings.ToLower(strings.TrimSpace(userIntent))
	switch {
	case mainKey == "m" && !hasShift:
		if !strings.Contains(lowIntent, "minimize") {
			return "Cmd+M minimizes the active window on macOS — click the visible toolbar/menu button or use Ctrl+M instead.", true
		}
	case mainKey == "m" && hasShift:
		if !strings.Contains(lowIntent, "profile") {
			return "Cmd+Shift+M opens the browser Profile Switcher on macOS — click the visible toolbar/menu button or use Ctrl+M instead.", true
		}
	case mainKey == "h" && !hasShift:
		if !strings.Contains(lowIntent, "hide") {
			return "Cmd+H hides the active application on macOS — click the visible UI control instead.", true
		}
	case mainKey == "q" && !hasShift:
		if !isExplicitQuitOrCloseAppIntent(lowIntent) {
			return "Cmd+Q quits the active application on macOS — only use it if the user explicitly asked to quit or close the app.", true
		}
	}
	return "", false
}

func isExplicitQuitOrCloseAppIntent(lowIntent string) bool {
	if strings.Contains(lowIntent, "quit") || strings.Contains(lowIntent, "exit ") ||
		strings.Contains(lowIntent, "close app") {
		return true
	}
	if !strings.Contains(lowIntent, "close ") {
		return false
	}
	// Block Cmd+Q when "close ..." clearly targets an in-page UI element or tab rather than an app.
	for _, uiObj := range []string{
		"tab", "modal", "popup", "pop-up", "dialog", "banner", "window",
		"menu", "sidebar", "panel", "alert", "drawer", "tooltip",
		"notification", "popover", "dropdown", "overlay", "toast", "box", "card",
	} {
		if strings.Contains(lowIntent, uiObj) {
			return false
		}
	}
	return true
}

func isSubmitRefLabel(label string) bool {
	low := strings.ToLower(strings.TrimSpace(label))
	if low == "" {
		return false
	}
	for _, kw := range []string{"save", "deploy", "submit", "retry", "confirm", "mark", "publish", "send", "run"} {
		if strings.Contains(low, kw) {
			return true
		}
	}
	return false
}

func signInt(v int) int {
	if v > 0 {
		return 1
	}
	if v < 0 {
		return -1
	}
	return 0
}

func absInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

func normalizedHotkeySignature(keys []string) string {
	if len(keys) == 0 {
		return ""
	}
	norm := make([]string, 0, len(keys))
	for _, k := range keys {
		kl := strings.ToLower(strings.TrimSpace(k))
		switch kl {
		case "command", "meta", "super":
			kl = "cmd"
		case "control":
			kl = "ctrl"
		case "option":
			kl = "alt"
		}
		if kl != "" {
			norm = append(norm, kl)
		}
	}
	sort.Strings(norm)
	return strings.Join(norm, "+")
}

var reAXControlEntry = regexp.MustCompile(
	`\[(?:#(\d+)\s+)?([^\s"\]]+)\s+"((?:\\.|[^"\\])*)"\s*\(\s*(\d{1,4})\s*,\s*(\d{1,4})\s*\)(?:\s+layer=[a-z]+)?\]`,
)

type parsedAXControl struct {
	Ref   int
	Role  string
	Label string
	X     int
	Y     int
}

// nearestAXControlLabelAt resolves the label of the closest cached AX control
// within radius normalized units of (x, y) so coordinate-based clicks inherit
// versioned-identifier mismatch protection.
func (r *Planner) nearestAXControlLabelAt(x, y, radius int) string {
	if r == nil || r.cfg.SessionContext == nil || radius <= 0 {
		return ""
	}
	summary := strings.TrimSpace(r.cfg.SessionContext.Snapshot().AXControlsSummary)
	if summary == "" {
		return ""
	}
	bestDist := 1 << 30
	bestLabel := ""
	for _, ctrl := range parseAXControlsSummary(summary) {
		dx := absInt(ctrl.X - x)
		dy := absInt(ctrl.Y - y)
		maxDX := radius
		// Checkboxes/radios often have clickable text labels extending to the right.
		if strings.EqualFold(ctrl.Role, "checkbox") || strings.EqualFold(ctrl.Role, "radio") {
			if maxDX < 80 {
				maxDX = 80
			}
		}
		if dx <= maxDX && dy <= radius && ctrl.Label != "" {
			d := dx + dy*3
			if d < bestDist {
				bestDist = d
				bestLabel = ctrl.Label
			}
		}
	}
	return bestLabel
}

// checkVersionedControlMismatch rejects clicking a resolved AX control whose
// label shares the alphabetic prefix of a requested versioned/coded identifier
// (e.g. FIPS-140-3, TLS 1.3, ML-KEM-1024, OAuth 2.1) with a different version
// or an unrequested "legacy" qualifier (e.g. "FIPS-140-2 Legacy").
func checkVersionedControlMismatch(userIntent, refLabel string) (string, bool) {
	if strings.TrimSpace(userIntent) == "" || strings.TrimSpace(refLabel) == "" {
		return "", false
	}
	if strings.Contains(refLabel, "[") {
		return "", false
	}
	promptTokens := extractVersionedTokens(userIntent)
	if len(promptTokens) == 0 {
		return "", false
	}
	lowRef := strings.ToLower(refLabel)
	lowIntent := strings.ToLower(userIntent)
	refTokens := extractVersionedTokens(refLabel)
	refHasLegacy := strings.Contains(lowRef, "legacy") && !strings.Contains(lowIntent, "legacy")

	for _, pt := range promptTokens {
		if strings.Contains(lowRef, strings.ToLower(pt.Raw)) {
			continue
		}
		exactMatch := false
		diffVersionMatch := false
		for _, rt := range refTokens {
			if rt.Prefix == pt.Prefix {
				if rt.Version == pt.Version {
					exactMatch = true
					break
				}
				diffVersionMatch = true
			}
		}
		if exactMatch {
			continue
		}
		if diffVersionMatch || (refHasLegacy && containsPrefixWord(lowRef, pt.Prefix)) {
			return fmt.Sprintf(
				"Control %q does not match requested %q — do not substitute a lookalike/legacy control; state clearly that it is not found",
				refLabel,
				pt.Raw,
			), true
		}
	}
	return "", false
}

func (r *Planner) resolveOverlayTTL(explicit *float64, pinned bool) float64 {
	if pinned {
		return 0
	}
	if explicit != nil {
		if math.IsNaN(*explicit) || math.IsInf(*explicit, 0) || *explicit <= 0 {
			return 0
		}
		return *explicit
	}
	fade := r.cfg.Settings().OverlayFadeS
	if math.IsNaN(fade) || math.IsInf(fade, 0) || fade <= 0 {
		return 0
	}
	if fade > 120 {
		fade = 120
	}
	return fade
}

func isGoogleDocsShortcutURL(rawURL string) bool {
	u := strings.ToLower(strings.TrimSpace(rawURL))
	return strings.Contains(u, "docs.new") || strings.Contains(u, "docs.google.com")
}

func (r *Planner) shouldBlockWorkspaceDocsOpenURL(rawURL, userIntent string) (string, bool) {
	if !isGoogleDocsShortcutURL(rawURL) {
		return "", false
	}
	lowIntent := strings.ToLower(strings.TrimSpace(userIntent))
	if strings.Contains(lowIntent, "google doc") || strings.Contains(lowIntent, "new google") ||
		strings.Contains(lowIntent, "new doc") || strings.Contains(lowIntent, "blank doc") {
		return "", false
	}
	hasWorkspaceDocs := false
	if r.cfg.AXControlsProvider != nil {
		if strings.Contains(strings.ToLower(r.cfg.AXControlsProvider()), "docs") {
			hasWorkspaceDocs = true
		}
	}
	if !hasWorkspaceDocs && r.cfg.SessionContext != nil {
		snap := r.cfg.SessionContext.Snapshot()
		if strings.Contains(strings.ToLower(snap.AXControlsSummary), "docs") {
			hasWorkspaceDocs = true
		}
		if host := strings.ToLower(strings.TrimSpace(snap.URLHost)); host != "" &&
			!strings.Contains(host, "google.com") && !strings.Contains(host, "docs.new") {
			hasWorkspaceDocs = true
		}
		if !hasWorkspaceDocs {
			for _, vv := range snap.VisitedViews {
				lv := strings.ToLower(vv)
				if strings.Contains(lv, "docs") || strings.Contains(lv, "workspace") ||
					strings.Contains(lv, "127.0.0.1") || strings.Contains(lv, "localhost") {
					hasWorkspaceDocs = true
					break
				}
			}
		}
	}
	if !hasWorkspaceDocs {
		return "", false
	}
	return "A Docs tab is already open in the workspace — click the existing Docs tab instead of navigating away to docs.new.", true
}

func (r *Planner) resetAndSeedRefCoordCache() {
	cache := make(map[int]parsedAXControl)
	var bundleID, urlHost string
	if r.cfg.SessionContext != nil {
		snap := r.cfg.SessionContext.Snapshot()
		bundleID = strings.ToLower(strings.TrimSpace(snap.BundleID))
		urlHost = strings.ToLower(strings.TrimSpace(snap.URLHost))
		if snap.AXControlsSummary != "" {
			for _, ctrl := range parseAXControlsSummary(snap.AXControlsSummary) {
				if ctrl.Ref > 0 {
					cache[ctrl.Ref] = ctrl
				}
			}
		}
	}
	r.refCacheMu.Lock()
	r.refCoordCache = cache
	r.refCacheBundleID = bundleID
	r.refCacheURLHost = urlHost
	r.refCacheMu.Unlock()
}

func (r *Planner) invalidateRefCacheIfWorkspaceChanged() {
	if r.cfg.SessionContext == nil {
		return
	}
	snap := r.cfg.SessionContext.Snapshot()
	curBundle := strings.ToLower(strings.TrimSpace(snap.BundleID))
	curHost := strings.ToLower(strings.TrimSpace(snap.URLHost))

	r.refCacheMu.RLock()
	same := curBundle == r.refCacheBundleID && curHost == r.refCacheURLHost
	r.refCacheMu.RUnlock()
	if same {
		return
	}
	r.resetAndSeedRefCoordCache()
}

func (r *Planner) cacheResolvedRef(ref, x, y int, label string) {
	if ref <= 0 {
		return
	}
	var curBundle, curHost string
	if r.cfg.SessionContext != nil {
		snap := r.cfg.SessionContext.Snapshot()
		curBundle = strings.ToLower(strings.TrimSpace(snap.BundleID))
		curHost = strings.ToLower(strings.TrimSpace(snap.URLHost))
	}
	r.refCacheMu.Lock()
	if curBundle != r.refCacheBundleID || curHost != r.refCacheURLHost {
		r.refCoordCache = make(map[int]parsedAXControl)
		r.refCacheBundleID = curBundle
		r.refCacheURLHost = curHost
	}
	if r.refCoordCache == nil {
		r.refCoordCache = make(map[int]parsedAXControl)
	}
	r.refCoordCache[ref] = parsedAXControl{Ref: ref, X: x, Y: y, Label: label}
	r.refCacheMu.Unlock()
}

func (r *Planner) lookupCachedRef(ref int) (parsedAXControl, bool) {
	if ref <= 0 {
		return parsedAXControl{}, false
	}
	r.invalidateRefCacheIfWorkspaceChanged()
	r.refCacheMu.RLock()
	ctrl, ok := r.refCoordCache[ref]
	r.refCacheMu.RUnlock()
	return ctrl, ok
}

func (r *Planner) resolveClickCoords(args map[string]any) (x, y int, label string, err error) {
	if ref, hasRef := argIntOK(args, "ref"); hasRef && ref > 0 {
		if r.cfg.AXRefLookup != nil {
			if rx, ry, lbl, ok := r.cfg.AXRefLookup(ref); ok {
				cx, cy := clampCoord(rx), clampCoord(ry)
				r.cacheResolvedRef(ref, cx, cy, lbl)
				return cx, cy, lbl, nil
			}
		}
		if xVal, okX := argIntOK(args, "x"); okX {
			if yVal, okY := argIntOK(args, "y"); okY {
				return clampCoord(xVal), clampCoord(yVal), "", nil
			}
		}
		if cached, ok := r.lookupCachedRef(ref); ok {
			return clampCoord(cached.X), clampCoord(cached.Y), cached.Label, nil
		}
		return 0, 0, "", fmt.Errorf("unknown AX control ref #%d", ref)
	}
	x, okX := argIntOK(args, "x")
	y, okY := argIntOK(args, "y")
	if !okX {
		if cx, okCX := argIntOK(args, "click_x"); okCX {
			x, okX = cx, true
		}
	}
	if !okY {
		if cy, okCY := argIntOK(args, "click_y"); okCY {
			y, okY = cy, true
		}
	}
	_, _ = okX, okY
	return clampCoord(x), clampCoord(y), "", nil
}

func parseAXControlsSummary(summary string) []parsedAXControl {
	matches := reAXControlEntry.FindAllStringSubmatch(summary, -1)
	if len(matches) == 0 {
		return nil
	}
	out := make([]parsedAXControl, 0, len(matches))
	for _, m := range matches {
		if len(m) < 6 {
			continue
		}
		var ref int
		if m[1] != "" {
			ref, _ = strconv.Atoi(m[1])
		}
		role := strings.TrimSpace(m[2])
		label := m[3]
		if unq, err := strconv.Unquote(`"` + m[3] + `"`); err == nil {
			label = unq
		}
		label = strings.TrimSpace(label)
		if label == "" {
			continue
		}
		x, errX := strconv.Atoi(m[4])
		y, errY := strconv.Atoi(m[5])
		if errX != nil || errY != nil {
			continue
		}
		out = append(out, parsedAXControl{
			Ref:   ref,
			Role:  role,
			Label: label,
			X:     clampCoord(x),
			Y:     clampCoord(y),
		})
	}
	return out
}

func isPressableAXRole(role string) bool {
	r := strings.ToLower(strings.TrimSpace(role))
	r = strings.TrimPrefix(r, "ax")
	switch r {
	case "button", "link", "menuitem", "menubutton", "popupbutton",
		"checkbox", "radio", "radiobutton", "tab", "tabbutton",
		"switch", "toggle", "disclosuretriangle", "control",
		"icon", "option", "listitem", "menubaritem", "toolbarbutton",
		"segmentedcontrol":
		return true
	default:
		return false
	}
}

func axControlOverlapsTarget(label, target string) bool {
	lbl := strings.ToLower(strings.TrimSpace(label))
	tgt := strings.ToLower(strings.TrimSpace(target))
	if lbl == "" || tgt == "" {
		return false
	}
	if strings.Contains(lbl, tgt) || strings.Contains(tgt, lbl) {
		return true
	}
	stop := map[string]struct{}{
		"the": {}, "a": {}, "an": {}, "to": {}, "on": {}, "in": {}, "of": {}, "at": {}, "for": {},
	}
	tgtWords := strings.Fields(tgt)
	lblWords := strings.Fields(lbl)
	for _, tw := range tgtWords {
		tw = strings.Trim(tw, ".,:;!?\"'()[]{}")
		if len(tw) < 2 {
			continue
		}
		if _, isStop := stop[tw]; isStop {
			continue
		}
		for _, lw := range lblWords {
			lw = strings.Trim(lw, ".,:;!?\"'()[]{}")
			if lw == tw || (len(tw) >= 3 && strings.Contains(lw, tw)) {
				return true
			}
		}
	}
	return false
}

func disambiguateAXControls(
	ctx context.Context,
	client *decisions.Client,
	query string,
	userIntent string,
	candidates []parsedAXControl,
	frame *LatestFrame,
) (parsedAXControl, bool) {
	if len(candidates) == 0 || client == nil || !client.Enabled() {
		return parsedAXControl{}, false
	}
	if len(candidates) > axDecisionsMaxCandidates {
		candidates = candidates[:axDecisionsMaxCandidates]
	}

	criteria := make(map[string]string, len(candidates)+1)
	var desc strings.Builder
	fmt.Fprintf(
		&desc,
		"Target query: %q\nUser intent: %q\n%s\nPressable AX controls (0..1000 grid):\n",
		query,
		userIntent,
		sessionContextUntrustedFence,
	)
	for i, c := range candidates {
		id := fmt.Sprintf("c%02d", i+1)
		summary := fmt.Sprintf("[%s] %q at (%d,%d)", c.Role, c.Label, c.X, c.Y)
		criteria[id] = summary
		fmt.Fprintf(&desc, "- %s: %s\n", id, summary)
	}
	criteria["none"] = "None of the listed AX controls matches the requested target"

	qPayload, err := json.Marshal(map[string]any{
		"which_control": map[string]any{
			"type":         "choice",
			"instructions": "Pick the single pressable Accessibility control that best matches the user's click request on this desktop screenshot, or none if uncertain.",
			"criteria":     criteria,
		},
	})
	if err != nil {
		return parsedAXControl{}, false
	}

	blocks := make([]decisions.InputBlock, 0, 2)
	if frame != nil && len(frame.JPEG) > 0 {
		var imgBytes []byte
		if frame.Decoded != nil {
			imgBytes, _ = frame.Decoded.Downscale(640, 400, 55)
		} else {
			imgBytes, _ = vision.DownscaleJPEG(frame.JPEG, 640, 400, 55)
		}
		if len(imgBytes) == 0 {
			imgBytes = frame.JPEG
		}
		blocks = append(blocks, decisions.InputBlock{
			Type:       "image",
			MIMEType:   "image/jpeg",
			Data:       base64.StdEncoding.EncodeToString(imgBytes),
			Resolution: "low",
		})
	}
	blocks = append(blocks, decisions.InputBlock{
		Type: "text",
		Text: desc.String(),
	})

	resp, err := client.Evaluate(ctx, blocks, qPayload, decisionsCandidateDisambigTTL)
	if err != nil {
		return parsedAXControl{}, false
	}
	ans, ok := resp.Answers["which_control"]
	if !ok || ans.Choice == "" || ans.Choice == "none" {
		return parsedAXControl{}, false
	}
	prob := ans.ChoiceProb
	if prob == 0 && ans.Confidence > 0 {
		prob = ans.Confidence
	}
	if prob < axDecisionsMinProb {
		return parsedAXControl{}, false
	}
	runnerUp := 0.0
	if len(ans.Probs) > 0 {
		hasOther := false
		for k, pv := range ans.Probs {
			if k == ans.Choice {
				continue
			}
			hasOther = true
			if pv > runnerUp {
				runnerUp = pv
			}
		}
		if !hasOther {
			runnerUp = 1.0 - prob
		}
	} else {
		runnerUp = 1.0 - prob
	}
	if runnerUp < 0 {
		runnerUp = 0
	}
	if prob-runnerUp < axDecisionsMinMargin {
		return parsedAXControl{}, false
	}
	for i, c := range candidates {
		if ans.Choice == fmt.Sprintf("c%02d", i+1) {
			return c, true
		}
	}
	return parsedAXControl{}, false
}
