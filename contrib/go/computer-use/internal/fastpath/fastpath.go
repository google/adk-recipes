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

// Package fastpath implements a zero-latency (<10us) local command matcher for
// unambiguous, low-risk desktop navigation, overlay, and stop commands.
package fastpath

import (
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/google/adk-recipes/contrib/go/computer-use/internal/protocol"
)

const (
	DefaultScrollFollowUpTTL = 15 * time.Second
	scrollSmallDelta         = 160
	scrollDefaultDelta       = 400
	scrollLargeDelta         = 800
	maxNormalizedBytes       = 128
	maxLabelRunes            = 160
)

type Kind string

const (
	KindAction       Kind = "action"
	KindOverlayText  Kind = "overlay_text"
	KindOverlayClear Kind = "overlay_clear"
	KindStop         Kind = "stop"
	KindPointControl Kind = "point_control"
	KindShowNumbers  Kind = "show_numbers"
	KindClickNumber  Kind = "click_number"
	KindOpenURL      Kind = "open_url"
)

type Result struct {
	Kind    Kind                   `json:"kind"`
	Label   string                 `json:"label"`
	Action  protocol.ActionCommand `json:"action,omitempty"`
	MacKeys []string               `json:"mac_keys,omitempty"`
	Text    string                 `json:"text,omitempty"`
	Target  string                 `json:"target,omitempty"`
	URL     string                 `json:"url,omitempty"`
	Ref     int                    `json:"ref,omitempty"`
}

func hotkeyRes(label string, keys []string, macKeys ...string) Result {
	return Result{
		Kind:    KindAction,
		Label:   label,
		MacKeys: macKeys,
		Action:  protocol.ActionCommand{Kind: protocol.ActionHotkey, Args: map[string]any{"keys": keys}},
	}
}

func keyRes(label, key string, macKeys ...string) Result {
	return Result{
		Kind:    KindAction,
		Label:   label,
		MacKeys: macKeys,
		Action:  protocol.ActionCommand{Kind: protocol.ActionPressKey, Args: map[string]any{"key": key}},
	}
}

func urlRes(label, u string) Result {
	return Result{
		Kind:   KindOpenURL,
		Label:  label,
		URL:    u,
		Action: protocol.ActionCommand{Kind: protocol.ActionOpenURL, Args: map[string]any{"url": u}},
	}
}

func appRes(app string) Result {
	return Result{
		Kind:   KindAction,
		Label:  "open " + app,
		Action: protocol.ActionCommand{Kind: protocol.ActionOpenApp, Args: map[string]any{"app": app}},
	}
}

func scrollResult(label string, dx, dy int) Result {
	return Result{
		Kind:   KindAction,
		Label:  label,
		Action: protocol.ActionCommand{Kind: protocol.ActionScroll, Args: map[string]any{"delta_x": dx, "delta_y": dy}},
	}
}

// CommandForPlatform clones r.Action, applying r.MacKeys on macOS/Darwin and
// resolving "primary" to "cmd" on macOS/Darwin or "ctrl" elsewhere.
func (r Result) CommandForPlatform(platform string) protocol.ActionCommand {
	cmd := r.Action
	if cmd.Args == nil && len(r.MacKeys) == 0 {
		return cmd
	}
	argsCopy := make(map[string]any, len(cmd.Args)+1)
	for k, v := range cmd.Args {
		argsCopy[k] = v
	}
	mod := PrimaryModifier(platform)
	resolveKeys := func(src []string) []string {
		out := make([]string, len(src))
		for i, k := range src {
			if k == "primary" {
				out[i] = mod
			} else {
				out[i] = k
			}
		}
		return out
	}
	if mod == "cmd" && len(r.MacKeys) > 0 {
		resolved := resolveKeys(r.MacKeys)
		if cmd.Kind == protocol.ActionPressKey && len(resolved) == 1 {
			argsCopy["key"] = resolved[0]
		} else {
			cmd.Kind = protocol.ActionHotkey
			delete(argsCopy, "key")
			argsCopy["keys"] = resolved
		}
	} else if keys, ok := argsCopy["keys"].([]string); ok {
		argsCopy["keys"] = resolveKeys(keys)
	}
	cmd.Args = argsCopy
	return cmd
}

func PrimaryModifier(platform string) string {
	low := strings.ToLower(strings.TrimSpace(platform))
	if strings.Contains(low, "mac") || strings.Contains(low, "darwin") {
		return "cmd"
	}
	return "ctrl"
}

func (r Result) SafeForSpeculativeSTT() bool {
	switch r.Kind {
	case KindStop, KindOverlayClear, KindPointControl, KindShowNumbers:
		return true
	case KindAction:
		if r.Action.Kind == protocol.ActionScroll {
			return true
		}
		_, ok := speculativeSafeActionLabels[strings.TrimSuffix(strings.ToLower(strings.TrimSpace(r.Label)), " again")]
		return ok
	default:
		return false
	}
}

type scrollVec struct{ dx, dy int }

type Matcher struct {
	mu            sync.Mutex
	clock         func() time.Time
	followUpTTL   time.Duration
	lastAction    Result
	lastActionAt  time.Time
	hasLastAction bool
}

func NewMatcher() *Matcher { return NewMatcherWithClock(time.Now) }

func NewMatcherWithClock(clock func() time.Time) *Matcher {
	if clock == nil {
		clock = time.Now
	}
	return &Matcher{clock: clock, followUpTTL: DefaultScrollFollowUpTTL}
}

func (m *Matcher) now() time.Time {
	if m.clock != nil {
		return m.clock()
	}
	return time.Now()
}

func (m *Matcher) ttl() time.Duration {
	if m.followUpTTL > 0 {
		return m.followUpTTL
	}
	return DefaultScrollFollowUpTTL
}

// Match parses raw into a local fast-path command when unambiguous and low-risk.
func (m *Matcher) Match(raw string) (Result, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.ContainsAny(trimmed, "\r\n") {
		return Result{}, false
	}
	if text, ok := matchLabelCommand(trimmed); ok {
		m.clearLastAction()
		return Result{Kind: KindOverlayText, Label: "label", Text: text}, true
	}
	if len(trimmed) > maxNormalizedBytes {
		return Result{}, false
	}
	norm := normalizePhoneticOpenPrefix(stripWakeAndPoliteness(normalize(trimmed)))
	if norm == "" || hasMultiClauseMarker(norm) {
		return Result{}, false
	}
	if _, ok := stopCommands[norm]; ok {
		m.clearLastAction()
		return Result{Kind: KindStop, Label: "stop"}, true
	}
	if _, ok := clearOverlayCommands[norm]; ok {
		m.clearLastAction()
		return Result{Kind: KindOverlayClear, Label: "clear overlays"}, true
	}
	if _, ok := showNumbersCommands[norm]; ok {
		m.clearLastAction()
		return Result{Kind: KindShowNumbers, Label: "show numbers"}, true
	}
	if ref, ok := matchClickNumber(norm); ok {
		m.clearLastAction()
		return Result{Kind: KindClickNumber, Label: fmt.Sprintf("click #%d", ref), Ref: ref}, true
	}
	if vec, label, ok := matchScroll(norm); ok {
		res := scrollResult(label, vec.dx, vec.dy)
		m.recordAction(res)
		return res, true
	}
	if _, ok := scrollOnlyFollowUpCommands[norm]; ok {
		return m.repeatLastAction(true)
	}
	if _, ok := actionFollowUpCommands[norm]; ok {
		return m.repeatLastAction(false)
	}
	if _, ok := reverseFollowUpCommands[norm]; ok {
		return m.reverseLastAction(false)
	}
	if norm == "go back" {
		if rev, ok := m.reverseLastAction(true); ok {
			return rev, true
		}
	}
	if nav, ok := staticNavCommands[norm]; ok {
		res := cloneNavResult(nav)
		if isRepeatableAction(res) {
			m.recordAction(res)
		} else {
			m.clearLastAction()
		}
		return res, true
	}
	if target, ok := matchPointControl(norm); ok {
		return Result{Kind: KindPointControl, Label: "point to " + target, Target: target}, true
	}
	return Result{}, false
}

func (m *Matcher) recordAction(res Result) {
	m.mu.Lock()
	m.lastAction, m.lastActionAt, m.hasLastAction = cloneNavResult(res), m.now(), true
	m.mu.Unlock()
}

// RecordExternalAction updates the repeat-action ("again") memory when a
// quick action fires outside Matcher.Match; non-repeatable actions clear it
// so "again" does not replay an older scroll or step.
func (m *Matcher) RecordExternalAction(res Result) {
	if m == nil {
		return
	}
	if isRepeatableAction(res) {
		m.recordAction(res)
		return
	}
	m.mu.Lock()
	m.lastAction, m.lastActionAt, m.hasLastAction = Result{}, time.Time{}, false
	m.mu.Unlock()
}

func (m *Matcher) clearLastAction() {
	m.mu.Lock()
	m.hasLastAction, m.lastAction, m.lastActionAt = false, Result{}, time.Time{}
	m.mu.Unlock()
}

func (m *Matcher) activeLastActionLocked() (time.Time, bool) {
	if !m.hasLastAction {
		return time.Time{}, false
	}
	now := m.now()
	if now.Sub(m.lastActionAt) > m.ttl() {
		m.hasLastAction = false
		return time.Time{}, false
	}
	return now, true
}

func (m *Matcher) repeatLastAction(scrollOnly bool) (Result, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now, ok := m.activeLastActionLocked()
	if !ok || (scrollOnly && m.lastAction.Action.Kind != protocol.ActionScroll) {
		return Result{}, false
	}
	m.lastActionAt = now
	rep := cloneNavResult(m.lastAction)
	if rep.Action.Kind == protocol.ActionScroll {
		rep.Label = "scroll again"
	} else if !strings.HasSuffix(rep.Label, " again") {
		rep.Label += " again"
	}
	return rep, true
}

func (m *Matcher) reverseLastAction(scrollOnly bool) (Result, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now, ok := m.activeLastActionLocked()
	if !ok {
		return Result{}, false
	}
	if m.lastAction.Action.Kind == protocol.ActionScroll {
		dx, _ := m.lastAction.Action.Args["delta_x"].(int)
		dy, _ := m.lastAction.Action.Args["delta_y"].(int)
		if dx == 0 && dy == 0 {
			return Result{}, false
		}
		vec := scrollVec{dx: -dx, dy: -dy}
		rev := scrollResult(scrollLabel(vec), vec.dx, vec.dy)
		m.lastAction, m.lastActionAt = cloneNavResult(rev), now
		return rev, true
	}
	if scrollOnly {
		return Result{}, false
	}
	opp, ok := oppositeActionTargets[m.lastAction.Label]
	if !ok {
		return Result{}, false
	}
	rev := cloneNavResult(opp)
	m.lastAction, m.lastActionAt = cloneNavResult(rev), now
	return rev, true
}

func isRepeatableAction(r Result) bool {
	if r.Kind != KindAction {
		return false
	}
	if r.Action.Kind == protocol.ActionScroll {
		return true
	}
	_, ok := repeatableActionLabels[r.Label]
	return ok
}

func cloneNavResult(r Result) Result {
	out := r
	if r.MacKeys != nil {
		out.MacKeys = append([]string(nil), r.MacKeys...)
	}
	if r.Action.Args != nil {
		args := make(map[string]any, len(r.Action.Args))
		for k, v := range r.Action.Args {
			if ks, ok := v.([]string); ok {
				args[k] = append([]string(nil), ks...)
			} else {
				args[k] = v
			}
		}
		out.Action.Args = args
	}
	return out
}

func matchLabelCommand(trimmed string) (string, bool) {
	low := strings.ToLower(trimmed)
	var rest string
	for _, p := range []string{"label ", "show label "} {
		if strings.HasPrefix(low, p) {
			rest = strings.TrimSpace(trimmed[len(p):])
			break
		}
	}
	if rest == "" || len([]rune(rest)) > maxLabelRunes {
		return "", false
	}
	restLow := " " + strings.ToLower(rest) + " "
	for _, bad := range []string{" and click ", " then click ", " and press ", " then press ", " and type ", " then type "} {
		if strings.Contains(restLow, bad) {
			return "", false
		}
	}
	return rest, true
}

func normalize(s string) string {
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

func stripWakeAndPoliteness(norm string) string {
	s := strings.TrimSpace(norm)
	for i := 0; i < 6 && s != ""; i++ {
		before := s
		for _, w := range wakePrefixes {
			if strings.HasPrefix(s, w) {
				s = strings.TrimLeft(strings.TrimSpace(s[len(w):]), ",: ")
				break
			}
		}
		for _, p := range politePrefixes {
			if strings.HasPrefix(s, p) {
				s = strings.TrimLeft(strings.TrimSpace(s[len(p):]), ", ")
				break
			}
		}
		for _, suf := range politeSuffixes {
			if strings.HasSuffix(s, suf) {
				s = strings.TrimRight(strings.TrimSpace(s[:len(s)-len(suf)]), ", ")
				break
			}
		}
		if s == before {
			break
		}
	}
	return s
}

func matchPointControl(norm string) (string, bool) {
	var rest string
	for _, p := range []string{"point to ", "point at ", "highlight ", "circle ", "where is ", "where's ", "show me "} {
		if strings.HasPrefix(norm, p) {
			rest = strings.TrimSpace(norm[len(p):])
			break
		}
	}
	if rest == "" {
		return "", false
	}
	for _, art := range []string{"the ", "a ", "an "} {
		if after, ok := strings.CutPrefix(rest, art); ok {
			rest = strings.TrimSpace(after)
			break
		}
	}
	for _, suf := range []string{" button", " tab", " link", " icon", " toggle", " menu", " field", " input", " box"} {
		if before, ok := strings.CutSuffix(rest, suf); ok {
			if cand := strings.TrimSpace(before); cand != "" {
				rest = cand
			}
			break
		}
	}
	if rest == "" || len([]rune(rest)) > 48 || len(strings.Fields(rest)) > 5 {
		return "", false
	}
	padded := " " + rest + " "
	for _, bad := range []string{" how ", " what ", " why ", " when ", " on the ", " in the "} {
		if strings.Contains(padded, bad) {
			return "", false
		}
	}
	return rest, true
}

func hasMultiClauseMarker(norm string) bool {
	if strings.ContainsAny(norm, ",;") {
		return true
	}
	padded := " " + norm + " "
	for _, marker := range []string{" and ", " then ", " after ", " before ", " while ", " until ", " then,", " puis ", " luego ", " y ", " et ", "然后", "并且"} {
		if strings.Contains(padded, marker) {
			return true
		}
	}
	return false
}

func matchScroll(norm string) (scrollVec, string, bool) {
	if vec, ok := exactScrollCommands[norm]; ok {
		return vec, scrollLabel(vec), true
	}
	for _, d := range [...]struct {
		p      string
		ux, uy int
	}{{"scroll down ", 0, 1}, {"scroll up ", 0, -1}, {"scroll left ", -1, 0}, {"scroll right ", 1, 0}} {
		if after, ok := strings.CutPrefix(norm, d.p); ok {
			if mag, ok := scrollAmountModifiers[strings.TrimSpace(after)]; ok {
				vec := scrollVec{dx: d.ux * mag, dy: d.uy * mag}
				return vec, scrollLabel(vec), true
			}
			return scrollVec{}, "", false
		}
	}
	return scrollVec{}, "", false
}

func scrollLabel(v scrollVec) string {
	switch {
	case v.dy > 0:
		return "scroll down"
	case v.dy < 0:
		return "scroll up"
	case v.dx < 0:
		return "scroll left"
	default:
		return "scroll right"
	}
}

func matchClickNumber(norm string) (int, bool) {
	for _, p := range clickNumberPrefixes {
		if after, ok := strings.CutPrefix(norm, p); ok {
			rest := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(after), "#"))
			if rest == "" || strings.ContainsAny(rest, " \t") {
				return 0, false
			}
			n, err := strconv.Atoi(rest)
			if err != nil || n < 1 || n > 99 {
				return 0, false
			}
			return n, true
		}
	}
	return 0, false
}

func normalizePhoneticOpenPrefix(norm string) string {
	for _, p := range []string{"auf in ", "aufen ", "auf den ", "op in ", "apri "} {
		if after, ok := strings.CutPrefix(norm, p); ok {
			return "open " + strings.TrimSpace(after)
		}
	}
	return norm
}

func toSet(items ...string) map[string]struct{} {
	m := make(map[string]struct{}, len(items))
	for _, s := range items {
		m[s] = struct{}{}
	}
	return m
}

var (
	wakePrefixes   []string
	politePrefixes = []string{
		"can you please ",
		"could you please ",
		"would you please ",
		"will you please ",
		"can you ",
		"could you ",
		"would you ",
		"will you ",
		"please,",
		"please ",
	}
	politeSuffixes = []string{
		", thank you",
		" thank you",
		", thanks",
		" thanks",
		", please",
		" please",
		", for me",
		" for me",
		", right now",
		" right now",
	}

	speculativeSafeActionLabels = toSet(
		"volume up",
		"volume down",
		"mute audio",
		"zoom in",
		"zoom out",
		"reset zoom",
		"page up",
		"page down",
		"next tab",
		"previous tab",
		"next track",
		"previous track",
		"play/pause",
	)
	repeatableActionLabels = toSet(
		"page down",
		"page up",
		"next tab",
		"previous tab",
		"next track",
		"previous track",
		"volume up",
		"volume down",
		"zoom in",
		"zoom out",
		"undo",
		"redo",
		"go back",
		"go forward",
		"reload",
		"new tab",
		"reopen tab",
		"switch app",
	)
	scrollAmountModifiers = map[string]int{
		"a bit":        scrollSmallDelta,
		"bit":          scrollSmallDelta,
		"a little":     scrollSmallDelta,
		"a little bit": scrollSmallDelta,
		"little":       scrollSmallDelta,
		"little bit":   scrollSmallDelta,
		"slightly":     scrollSmallDelta,
		"a lot":        scrollLargeDelta,
		"lot":          scrollLargeDelta,
		"much":         scrollLargeDelta,
		"far":          scrollLargeDelta,
		"way":          scrollLargeDelta,
		"fast":         scrollLargeDelta,
		"more":         scrollDefaultDelta,
	}
	scrollOnlyFollowUpCommands = toSet(
		"keep scrolling",
		"scroll more",
		"scroll a little more",
		"scroll a bit more",
		"继续滚动",
		"再滚动一点",
		"再滾動一點",
		"再捲動一點",
	)
	actionFollowUpCommands = toSet(
		"a little more",
		"little more",
		"a bit more",
		"bit more",
		"more",
		"again",
		"keep going",
		"same again",
		"one more time",
		"do that again",
		"do it again",
		"once more",
		"a bit further",
		"a little further",
		"un poco más",
		"un poco mas",
		"un poquito más",
		"un poquito mas",
		"más",
		"mas",
		"otra vez",
		"de nuevo",
		"encore",
		"encore une fois",
		"un peu plus",
		"un petit peu plus",
		"ancora",
		"ancora un po'",
		"ancora un po",
		"un altro po'",
		"un altro po",
		"un po' di più",
		"un po' di piu",
		"un po di più",
		"un po di piu",
		"di nuovo",
		"nochmal",
		"noch mal",
		"noch einmal",
		"etwas mehr",
		"ein bisschen mehr",
		"mais um pouco",
		"de novo",
		"outra vez",
		"再多一点",
		"再多一點",
		"再来一次",
		"もう少し",
		"もう一回",
		"もう一度",
		"조금 더",
		"한 번 더",
		"다시",
	)
	reverseFollowUpCommands = toSet(
		"reverse",
		"other way",
		"the other way",
		"go the other way",
		"opposite way",
		"the opposite way",
		"opposite direction",
		"back the other way",
		"al contrario",
		"dall'altra parte",
		"senso opposto",
		"al revés",
		"al reves",
		"en sentido contrario",
		"dans l'autre sens",
		"l'autre sens",
		"andersherum",
		"andere richtung",
		"ao contrário",
		"ao contrario",
		"反方向",
		"往回",
		"往反方向",
		"逆に",
		"反対に",
		"반대로",
	)
	stopCommands = toSet(
		"stop",
		"cancel",
		"abort",
		"stop session",
		"stop computer use",
		"stop computeruse",
		"stop computer_use",
		"stop everything",
		"halt",
		"basta",
		"ferma",
		"fermati",
		"detener",
		"para",
		"arrête",
		"arrete",
		"停止",
		"取消",
		"止めて",
		"やめて",
		"중지",
	)
	clearOverlayCommands = toSet(
		"clear overlays",
		"clear overlay",
		"clear drawings",
		"clear drawing",
		"clear screen",
		"clear annotations",
		"clear annotation",
		"remove overlays",
		"hide overlays",
		"cancella disegni",
		"pulisci schermo",
		"borrar dibujos",
		"limpiar pantalla",
		"effacer les dessins",
		"efface les dessins",
		"清除屏幕",
		"清除标注",
	)
	showNumbersCommands = toSet(
		"show numbers",
		"show the numbers",
		"number controls",
		"number the controls",
		"show labels",
		"show the labels",
		"show control numbers",
		"show element numbers",
		"show grid numbers",
		"label controls",
		"label the controls",
		"mostra i numeri",
		"mostra numeri",
		"mostrar numeros",
		"mostrar números",
		"muestra los numeros",
		"muestra los números",
		"afficher les numeros",
		"afficher les numéros",
		"montre les numeros",
		"montre les numéros",
		"nummern anzeigen",
		"zeige nummern",
		"显示编号",
		"显示数字",
		"番号を表示",
		"번호 표시",
	)
	clickNumberPrefixes = []string{
		"click number ",
		"click #",
		"click on number ",
		"click on #",
		"click on ",
		"click ",
		"tap number ",
		"tap #",
		"tap on number ",
		"tap on #",
		"tap ",
		"press number ",
		"press #",
		"press ",
		"select number ",
		"select #",
		"select ",
		"clicca numero ",
		"clicca su ",
		"clicca ",
		"haz clic en el ",
		"haz clic en ",
		"clique sur le ",
		"clique sur ",
		"klicke auf ",
		"klicke ",
	}

	navNextTab      = hotkeyRes("next tab", []string{"ctrl", "tab"})
	navPrevTab      = hotkeyRes("previous tab", []string{"ctrl", "shift", "tab"})
	navZoomIn       = hotkeyRes("zoom in", []string{"primary", "="})
	navZoomOut      = hotkeyRes("zoom out", []string{"primary", "-"})
	navZoomReset    = hotkeyRes("reset zoom", []string{"primary", "0"})
	navUndo         = hotkeyRes("undo", []string{"primary", "z"})
	navRedo         = hotkeyRes("redo", []string{"primary", "shift", "z"})
	navPageDown     = keyRes("page down", "PageDown")
	navPageUp       = keyRes("page up", "PageUp")
	navGoBack       = hotkeyRes("go back", []string{"alt", "left"}, "cmd", "[")
	navGoForward    = hotkeyRes("go forward", []string{"alt", "right"}, "cmd", "]")
	navReload       = hotkeyRes("reload", []string{"primary", "r"})
	navNewTab       = hotkeyRes("new tab", []string{"primary", "t"})
	navScrollTop    = keyRes("scroll to top", "home")
	navScrollBottom = keyRes("scroll to bottom", "end")
	navSelectAll    = hotkeyRes("select all", []string{"primary", "a"})
	navScreenshot   = Result{
		Kind:   KindAction,
		Label:  "screenshot",
		Action: protocol.ActionCommand{Kind: protocol.ActionCaptureClip, Args: map[string]any{"kind": "screenshot"}},
	}
	navVolumeUp   = keyRes("volume up", "AudioVolumeUp", "volume_up")
	navVolumeDown = keyRes("volume down", "AudioVolumeDown", "volume_down")
	navVolumeMute = keyRes("mute audio", "AudioVolumeMute", "volume_mute")
	navNextTrack  = keyRes("next track", "MediaNextTrack", "media_next_track")
	navPrevTrack  = keyRes("previous track", "MediaPrevTrack", "media_prev_track")
	navPlayPause  = keyRes("play/pause", "Space", "media_play_pause")

	oppositeActionTargets = map[string]Result{
		"volume up": navVolumeDown, "volume down": navVolumeUp, "zoom in": navZoomOut, "zoom out": navZoomIn,
		"next tab": navPrevTab, "previous tab": navNextTab, "page down": navPageUp, "page up": navPageDown,
		"next track": navPrevTrack, "previous track": navNextTrack, "go back": navGoForward, "go forward": navGoBack,
		"undo": navRedo, "redo": navUndo,
	}

	exactScrollCommands = map[string]scrollVec{}
	staticNavCommands   = map[string]Result{}
)

func init() {
	for _, g := range []string{"hey ", "ok ", "okay ", ""} {
		for _, n := range []string{"computer use", "computeruse", "computer_use"} {
			for _, sep := range []string{",", ":", " "} {
				wakePrefixes = append(wakePrefixes, g+n+sep)
			}
		}
	}
	for _, g := range []string{"hi there", "hey there", "hello there", "hello", "hi", "hey"} {
		for _, sep := range []string{",", ":", " "} {
			wakePrefixes = append(wakePrefixes, g+sep)
		}
	}

	addScroll := func(v scrollVec, phrases ...string) {
		for _, p := range phrases {
			exactScrollCommands[p] = v
		}
	}
	addScroll(
		scrollVec{dy: scrollDefaultDelta},
		"scroll down",
		"desplázate hacia abajo",
		"desplazate hacia abajo",
		"desplázate abajo",
		"desplazate abajo",
		"desplaza hacia abajo",
		"desplazar hacia abajo",
		"baja la página",
		"baja la pagina",
		"bajar",
		"向下滚动",
		"往下滚动",
		"向下滚",
		"往下滚",
		"下滑",
		"向下滾動",
		"往下滾動",
		"向下捲動",
		"往下捲動",
		"scrolla giù",
		"scrolla giu",
		"scorri giù",
		"scorri giu",
		"scorri in basso",
		"scorri verso il basso",
		"fais défiler vers le bas",
		"fais defiler vers le bas",
		"faites défiler vers le bas",
		"faites defiler vers le bas",
		"défiler vers le bas",
		"defiler vers le bas",
		"défile vers le bas",
		"defile vers le bas",
		"nach unten scrollen",
		"scrolle nach unten",
		"scroll nach unten",
		"runterscrollen",
		"rolar para baixo",
		"role para baixo",
		"rola para baixo",
		"desloca para baixo",
		"下にスクロール",
		"下にスクロールして",
		"下へスクロール",
		"下へスクロールして",
		"아래로 스크롤",
		"아래로 스크롤해 줘",
		"아래로 스크롤해줘",
	)
	addScroll(
		scrollVec{dy: -scrollDefaultDelta},
		"scroll up",
		"desplázate hacia arriba",
		"desplazate hacia arriba",
		"desplázate arriba",
		"desplazate arriba",
		"desplaza hacia arriba",
		"desplazar hacia arriba",
		"sube la página",
		"sube la pagina",
		"subir",
		"向上滚动",
		"往上滚动",
		"向上滚",
		"往上滚",
		"上滑",
		"向上滾動",
		"往上滾動",
		"向上捲動",
		"往上捲動",
		"scrolla su",
		"scorri su",
		"scorri in alto",
		"scorri verso l'alto",
		"fais défiler vers le haut",
		"fais defiler vers le haut",
		"faites défiler vers le haut",
		"faites defiler vers le haut",
		"défiler vers le haut",
		"defiler vers le haut",
		"défile vers le haut",
		"defile vers le haut",
		"nach oben scrollen",
		"scrolle nach oben",
		"scroll nach oben",
		"hochscrollen",
		"rolar para cima",
		"role para cima",
		"rola para cima",
		"desloca para cima",
		"上にスクロール",
		"上にスクロールして",
		"上へスクロール",
		"上へスクロールして",
		"위로 스크롤",
		"위로 스크롤해 줘",
		"위로 스크롤해줘",
	)
	addScroll(
		scrollVec{dx: -scrollDefaultDelta},
		"scroll left",
		"desplázate hacia la izquierda",
		"desplazate hacia la izquierda",
		"向左滚动",
		"scrolla a sinistra",
		"scorri a sinistra",
		"fais défiler vers la gauche",
		"nach links scrollen",
		"rolar para a esquerda",
	)
	addScroll(
		scrollVec{dx: scrollDefaultDelta},
		"scroll right",
		"desplázate hacia la derecha",
		"desplazate hacia la derecha",
		"向右滚动",
		"scrolla a destra",
		"scorri a destra",
		"fais défiler vers la droite",
		"nach rechts scrollen",
		"rolar para a direita",
	)
	addScroll(scrollVec{dy: scrollSmallDelta}, "baja un poco")
	addScroll(scrollVec{dy: -scrollSmallDelta}, "sube un poco")
	addScroll(scrollVec{dy: scrollLargeDelta}, "scroll way down", "baja mucho")
	addScroll(scrollVec{dy: -scrollLargeDelta}, "scroll way up", "sube mucho")
	addScroll(scrollVec{dx: -scrollLargeDelta}, "scroll way left")
	addScroll(scrollVec{dx: scrollLargeDelta}, "scroll way right")

	addNav := func(res Result, phrases ...string) {
		for _, p := range phrases {
			staticNavCommands[p] = res
		}
	}
	addNav(
		navNextTab,
		"next tab",
		"go to next tab",
		"go to the next tab",
		"switch to next tab",
		"switch to the next tab",
		"siguiente pestaña",
		"pestaña siguiente",
		"onglet suivant",
		"prochain onglet",
		"scheda successiva",
		"prossima scheda",
		"nächster tab",
		"naechster tab",
		"nächste registerkarte",
		"próxima aba",
		"proxima aba",
		"próximo separador",
		"proximo separador",
		"下一个标签页",
		"下一個標籤頁",
		"下一個分頁",
		"次のタブ",
		"次のタブへ",
		"다음 탭",
		"다음 탭으로",
	)
	addNav(
		navPrevTab,
		"previous tab",
		"prev tab",
		"go to previous tab",
		"go to the previous tab",
		"switch to previous tab",
		"switch to the previous tab",
		"pestaña anterior",
		"anterior pestaña",
		"onglet précédent",
		"onglet precedent",
		"scheda precedente",
		"vorheriger tab",
		"voriger tab",
		"vorherige registerkarte",
		"aba anterior",
		"separador anterior",
		"上一个标签页",
		"上一個標籤頁",
		"上一個分頁",
		"前のタブ",
		"前のタブへ",
		"이전 탭",
		"이전 탭으로",
	)
	addNav(
		navZoomIn,
		"zoom in",
		"acercar",
		"zoomer",
		"ingrandisci",
		"vergrößern",
		"vergroessern",
		"ampliar",
		"放大",
		"拡大",
		"확대",
	)
	addNav(
		navZoomOut,
		"zoom out",
		"alejar",
		"dézoomer",
		"dezoomer",
		"rimpicciolisci",
		"verkleinern",
		"reduzir",
		"缩小",
		"縮小",
		"축소",
	)
	addNav(
		navZoomReset,
		"reset zoom",
		"reset the zoom",
		"zoom reset",
		"actual size",
		"zoom 100",
		"zoom to 100",
		"ripristina zoom",
		"reimposta zoom",
		"restablecer zoom",
		"restablecer el zoom",
		"réinitialiser le zoom",
		"reinitialiser le zoom",
		"taille réelle",
		"taille reelle",
		"zoom zurücksetzen",
		"zoom zuruecksetzen",
		"redefinir zoom",
		"resetar zoom",
		"重置缩放",
		"重置縮放",
		"实际大小",
		"ズームをリセット",
		"実際のサイズ",
		"확대 초기화",
		"배율 초기화",
	)
	addNav(navUndo, "undo", "deshacer", "撤销")
	addNav(navRedo, "redo", "rehacer", "重做")
	addNav(navPageDown, "page down", "pgdn", "avanzar página", "page suivante", "pagina giù", "pagina giu", "下一页")
	addNav(navPageUp, "page up", "pgup", "retroceder página", "page précédente", "pagina su", "上一页")
	addNav(
		navGoBack,
		"go back",
		"torna indietro",
		"indietro",
		"pagina precedente",
		"volver atrás",
		"volver atras",
		"ir atrás",
		"ir atras",
		"página anterior",
		"pagina anterior",
		"retour",
		"revenir en arrière",
		"revenir en arriere",
		"retour en arrière",
		"retour en arriere",
		"zurück",
		"zurueck",
		"gehe zurück",
		"gehe zurueck",
		"vorherige seite",
		"voltar",
		"voltar atrás",
		"voltar atras",
		"后退",
		"後退",
		"返回上一页",
		"返回上一頁",
		"戻る",
		"前のページ",
		"前のページに戻る",
		"뒤로",
		"뒤로 가기",
		"이전 페이지",
	)
	addNav(
		navGoForward,
		"go forward",
		"avanti",
		"ir adelante",
		"adelante",
		"avancer",
		"vorwärts",
		"vorwaerts",
		"avançar",
		"avancar",
		"前进",
		"前進",
		"進む",
		"앞으로",
		"앞으로 가기",
	)
	addNav(
		navReload,
		"reload",
		"reload page",
		"reload the page",
		"refresh",
		"refresh page",
		"refresh the page",
		"ricarica",
		"ricarica pagina",
		"ricarica la pagina",
		"aggiorna pagina",
		"aggiorna la pagina",
		"recargar",
		"recargar página",
		"recargar pagina",
		"recarga la página",
		"recarga la pagina",
		"actualizar página",
		"actualizar pagina",
		"recharger",
		"recharger la page",
		"actualiser",
		"actualiser la page",
		"rafraîchir",
		"rafraichir",
		"rafraîchir la page",
		"rafraichir la page",
		"neu laden",
		"seite neu laden",
		"aktualisieren",
		"seite aktualisieren",
		"recarregar",
		"recarregar página",
		"recarregar pagina",
		"recarregar a página",
		"recarregar a pagina",
		"atualizar página",
		"atualizar pagina",
		"刷新",
		"刷新页面",
		"刷新頁面",
		"重新加载",
		"重新載入",
		"ページを更新",
		"リロード",
		"再読み込み",
		"새로고침",
		"새로 고침",
		"페이지 새로고침",
	)
	addNav(
		navNewTab,
		"new tab",
		"open new tab",
		"open a new tab",
		"nuova scheda",
		"apri nuova scheda",
		"apri una nuova scheda",
		"nueva pestaña",
		"abrir nueva pestaña",
		"abre una nueva pestaña",
		"nouvel onglet",
		"ouvrir un nouvel onglet",
		"ouvre un nouvel onglet",
		"neuer tab",
		"neuen tab öffnen",
		"neuen tab oeffnen",
		"neue registerkarte",
		"nova aba",
		"abrir nova aba",
		"novo separador",
		"新建标签页",
		"新标签页",
		"新建標籤頁",
		"新分頁",
		"打开新标签页",
		"新しいタブ",
		"新しいタブを開く",
		"새 탭",
		"새 탭 열기",
	)
	addNav(
		navScrollTop,
		"scroll to top",
		"scroll to the top",
		"go to top",
		"go to the top",
		"back to top",
		"top of page",
		"top of the page",
		"torna in cima",
		"vai in cima",
		"scorri in cima",
		"ir arriba",
		"volver arriba",
		"ir al principio",
		"haut de page",
		"haut de la page",
		"aller en haut",
		"nach ganz oben",
		"ganz nach oben",
		"ir para o topo",
		"voltar ao topo",
		"回到顶部",
		"滚到顶部",
		"回到頂部",
		"一番上へ",
		"ページの上部へ",
		"トップに戻る",
		"맨 위로",
		"페이지 맨 위로",
	)
	addNav(
		navScrollBottom,
		"scroll to bottom",
		"scroll to the bottom",
		"go to bottom",
		"go to the bottom",
		"bottom of page",
		"bottom of the page",
		"vai in fondo",
		"scorri in fondo",
		"ir al final",
		"bajar al final",
		"bas de page",
		"bas de la page",
		"aller en bas",
		"nach ganz unten",
		"ganz nach unten",
		"ir para o final",
		"ir para o fundo",
		"到底部",
		"滚到底部",
		"滾到底部",
		"一番下へ",
		"ページの下部へ",
		"맨 아래로",
		"페이지 맨 아래로",
	)
	addNav(navSelectAll, "select all")
	addNav(navScreenshot, "take a screenshot")
	addNav(
		navVolumeUp,
		"volume up",
		"turn up the volume",
		"turn the volume up",
		"raise volume",
		"increase volume",
		"louder",
		"alza il volume",
		"aumenta il volume",
		"volume su",
		"sube el volumen",
		"subir el volumen",
		"aumenta el volumen",
		"aumentar el volumen",
		"más volumen",
		"mas volumen",
		"monte le volume",
		"monter le volume",
		"augmente le volume",
		"augmenter le volume",
		"plus fort",
		"lauter",
		"lautstärke erhöhen",
		"lautstaerke erhoehen",
		"ton lauter",
		"mach lauter",
		"aumentar o volume",
		"aumenta o volume",
		"aumente o volume",
		"subir o volume",
		"调高音量",
		"调大音量",
		"增大音量",
		"加大音量",
		"音量调大",
		"音量加",
		"音量を上げて",
		"音量を上げる",
		"音量アップ",
		"ボリュームを上げて",
		"볼륨 높여",
		"볼륨 높여줘",
		"볼륨 올려",
		"볼륨 올려줘",
		"소리 키워",
		"소리 키워줘",
		"음량 높여",
	)
	addNav(
		navVolumeDown,
		"volume down",
		"turn down the volume",
		"turn the volume down",
		"lower volume",
		"decrease volume",
		"quieter",
		"abbassa il volume",
		"riduci il volume",
		"diminuisci il volume",
		"volume giù",
		"volume giu",
		"baja el volumen",
		"bajar el volumen",
		"reduce el volumen",
		"disminuye el volumen",
		"menos volumen",
		"baisse le volume",
		"baisser le volume",
		"diminue le volume",
		"diminuer le volume",
		"moins fort",
		"leiser",
		"lautstärke verringern",
		"lautstärke senken",
		"ton leiser",
		"mach leiser",
		"diminuir o volume",
		"diminui o volume",
		"abaixar o volume",
		"abaixa o volume",
		"baixar o volume",
		"baixa o volume",
		"调低音量",
		"调小音量",
		"减小音量",
		"降低音量",
		"音量调小",
		"音量减",
		"音量を下げて",
		"音量を下げる",
		"音量ダウン",
		"ボリュームを下げて",
		"볼륨 낮춰",
		"볼륨 낮춰줘",
		"볼륨 내려",
		"볼륨 내려줘",
		"소리 줄여",
		"소리 줄여줘",
		"음량 낮춰",
	)
	addNav(
		navVolumeMute,
		"mute",
		"unmute",
		"mute audio",
		"unmute audio",
		"mute volume",
		"unmute volume",
		"muto",
		"silenzia",
		"togli l'audio",
		"disattiva audio",
		"disattiva l'audio",
		"riattiva audio",
		"riattiva l'audio",
		"metti muto",
		"silenciar",
		"silencia",
		"silenciar audio",
		"silenciar el volumen",
		"quitar el sonido",
		"activar sonido",
		"sin sonido",
		"coupe le son",
		"couper le son",
		"réactiver le son",
		"reactiver le son",
		"muet",
		"mode muet",
		"stumm",
		"stummschalten",
		"ton aus",
		"ton an",
		"lautlos",
		"mudo",
		"sem som",
		"tirar o som",
		"ativar som",
		"静音",
		"靜音",
		"取消静音",
		"取消靜音",
		"关闭声音",
		"关掉声音",
		"ミュート",
		"ミュート解除",
		"消音",
		"音量をミュート",
		"음소거",
		"음소거 해제",
		"음소거해 줘",
		"음소거해줘",
		"소리 꺼",
		"소리 꺼줘",
		"뮤트",
	)
	addNav(navNextTrack, "next song", "next track", "skip song", "skip track")
	addNav(navPrevTrack, "previous song", "previous track")
	addNav(
		navPlayPause,
		"stop the song",
		"stop the music",
		"pause the music",
		"pause the video",
		"resume the music",
		"resume the video",
		"resume playback",
		"play/pause",
		"play pause",
		"pause",
	)

	addWebApp := func(label, u string, verbs, nouns []string) {
		res := urlRes(label, u)
		for _, v := range verbs {
			for _, n := range nouns {
				staticNavCommands[strings.TrimSpace(v+n)] = res
			}
		}
	}
	navVerbs := []string{"open ", "go to ", "launch ", "navigate to "}
	addWebApp("open google docs", "https://docs.google.com", navVerbs, []string{"google docs", "google documents"})
	addWebApp(
		"new google doc",
		"https://docs.new",
		[]string{"", "open ", "open a ", "create ", "create a ", "start ", "start a "},
		[]string{"new google doc", "blank google doc", "new google document", "blank google document"},
	)
	addWebApp("open gmail", "https://mail.google.com", navVerbs, []string{"gmail", "google mail"})
	addWebApp("open google calendar", "https://calendar.google.com", navVerbs, []string{"google calendar"})
	addWebApp("open google drive", "https://drive.google.com", navVerbs, []string{"google drive"})
	addWebApp("open google sheets", "https://sheets.google.com", navVerbs, []string{"google sheets", "google sheet"})
	addWebApp(
		"new google sheet",
		"https://sheets.new",
		[]string{"", "open ", "open a ", "create ", "create a "},
		[]string{"new google sheet", "new google sheets"},
	)
	addWebApp("open google slides", "https://slides.google.com", navVerbs, []string{"google slides", "google slide"})
	addWebApp(
		"new google slides",
		"https://slides.new",
		[]string{"", "open ", "open a ", "create ", "create a ", "start ", "start a "},
		[]string{
			"new google slide",
			"new google slides",
			"blank google slide",
			"blank google slides",
			"new slide in google slide",
			"new slide in google slides",
		},
	)
	addNav(urlRes("new google slides", "https://slides.new"), "open a new presentation", "create a new presentation")

	for _, app := range []struct {
		name  string
		verbs []string
		nouns []string
	}{
		{"Google Chrome", []string{"open ", "launch ", "switch to "}, []string{"google chrome", "chrome"}},
		{"Safari", []string{"open ", "launch ", "switch to "}, []string{"safari"}},
		{"Terminal", []string{"open ", "launch ", "switch to "}, []string{"terminal"}},
		{"Slack", []string{"open ", "launch ", "switch to "}, []string{"slack"}},
		{"Finder", []string{"open ", "launch ", "switch to "}, []string{"finder"}},
		{"Notes", []string{"open ", "launch "}, []string{"notes"}},
		{"Messages", []string{"open "}, []string{"messages"}},
		{"Mail", []string{"open "}, []string{"mail"}},
		{"Visual Studio Code", []string{"open ", "launch "}, []string{"vs code", "visual studio code"}},
	} {
		res := appRes(app.name)
		for _, v := range app.verbs {
			for _, n := range app.nouns {
				staticNavCommands[v+n] = res
			}
		}
	}
}
