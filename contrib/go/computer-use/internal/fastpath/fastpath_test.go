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

package fastpath

import (
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/google/adk-recipes/contrib/go/computer-use/internal/protocol"
)

func TestScrollCommandsAmountsAndMultilingual(t *testing.T) {
	m := NewMatcher()

	cases := []struct {
		input string
		dx    int
		dy    int
	}{
		{"scroll down", 0, scrollDefaultDelta},
		{"  Scroll   Down!! ", 0, scrollDefaultDelta},
		{"scroll down a lot.", 0, scrollLargeDelta},
		{"scroll up a bit?", 0, -scrollSmallDelta},
		{"scroll up", 0, -scrollDefaultDelta},
		{"scroll left", -scrollDefaultDelta, 0},
		{"scroll right a little", scrollSmallDelta, 0},
		{"desplázate hacia abajo", 0, scrollDefaultDelta},
		{"向下滚动。", 0, scrollDefaultDelta},
		{"scrolla giù", 0, scrollDefaultDelta},
		{"fais défiler vers le bas", 0, scrollDefaultDelta},
		{"向上滚动", 0, -scrollDefaultDelta},
		{"desplázate hacia arriba", 0, -scrollDefaultDelta},
	}

	for _, tc := range cases {
		res, ok := m.Match(tc.input)
		if !ok {
			t.Fatalf("expected match for %q", tc.input)
		}
		if res.Kind != KindAction || res.Action.Kind != protocol.ActionScroll {
			t.Fatalf("input %q: unexpected result %+v", tc.input, res)
		}
		if res.Action.Args["delta_x"] != tc.dx || res.Action.Args["delta_y"] != tc.dy {
			t.Fatalf(
				"input %q: got (%v,%v), want (%d,%d)",
				tc.input,
				res.Action.Args["delta_x"],
				res.Action.Args["delta_y"],
				tc.dx,
				tc.dy,
			)
		}
	}
}

func TestScrollFollowUpWindow(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	m := NewMatcherWithClock(func() time.Time { return now })

	// No prior scroll -> follow-ups must NOT match.
	for _, phrase := range []string{"a little more", "more", "keep scrolling", "again"} {
		if _, ok := m.Match(phrase); ok {
			t.Fatalf("expected %q not to match without prior local scroll", phrase)
		}
	}

	// Trigger scroll left a lot -> records (-800, 0).
	res, ok := m.Match("scroll left a lot")
	if !ok || res.Action.Args["delta_x"] != -scrollLargeDelta {
		t.Fatalf("unexpected initial scroll: ok=%v res=%+v", ok, res)
	}

	// Follow-ups within 15s repeat (-800, 0).
	now = now.Add(10 * time.Second)
	for _, phrase := range []string{"a little more", "more!", "keep scrolling.", "again"} {
		rep, ok := m.Match(phrase)
		if !ok {
			t.Fatalf("expected follow-up %q to match within 15s", phrase)
		}
		if rep.Action.Kind != protocol.ActionScroll ||
			rep.Action.Args["delta_x"] != -scrollLargeDelta ||
			rep.Action.Args["delta_y"] != 0 {
			t.Fatalf("follow-up %q: got %+v, want (-%d, 0)", phrase, rep.Action, scrollLargeDelta)
		}
	}

	// Past 15s window -> follow-up expires and falls through to Gemini Live.
	now = now.Add(16 * time.Second)
	if _, ok := m.Match("more"); ok {
		t.Fatal("expected follow-up after 15s TTL to return matched=false")
	}
}

func TestNavOverlaysStopAndPlatformPrimary(t *testing.T) {
	m := NewMatcher()

	navCases := []struct {
		input    string
		kind     protocol.ActionKind
		macKeys  []string
		linKeys  []string
		pressKey string
	}{
		{"next tab", protocol.ActionHotkey, []string{"ctrl", "tab"}, []string{"ctrl", "tab"}, ""},
		{"previous tab", protocol.ActionHotkey, []string{"ctrl", "shift", "tab"}, []string{"ctrl", "shift", "tab"}, ""},
		{"prev tab", protocol.ActionHotkey, []string{"ctrl", "shift", "tab"}, []string{"ctrl", "shift", "tab"}, ""},
		{"zoom in", protocol.ActionHotkey, []string{"cmd", "="}, []string{"ctrl", "="}, ""},
		{"zoom out", protocol.ActionHotkey, []string{"cmd", "-"}, []string{"ctrl", "-"}, ""},
		{"reset zoom", protocol.ActionHotkey, []string{"cmd", "0"}, []string{"ctrl", "0"}, ""},
		{"undo", protocol.ActionHotkey, []string{"cmd", "z"}, []string{"ctrl", "z"}, ""},
		{"redo", protocol.ActionHotkey, []string{"cmd", "shift", "z"}, []string{"ctrl", "shift", "z"}, ""},
		{"page down", protocol.ActionPressKey, nil, nil, "PageDown"},
		{"page up", protocol.ActionPressKey, nil, nil, "PageUp"},
	}

	for _, tc := range navCases {
		res, ok := m.Match(tc.input)
		if !ok || res.Kind != KindAction || res.Action.Kind != tc.kind {
			t.Fatalf("input %q: got ok=%v res=%+v", tc.input, ok, res)
		}
		if tc.kind == protocol.ActionHotkey {
			macCmd := res.CommandForPlatform("macos")
			linCmd := res.CommandForPlatform("linux")
			if !reflect.DeepEqual(macCmd.Args["keys"], tc.macKeys) {
				t.Fatalf("input %q mac keys: got %v, want %v", tc.input, macCmd.Args["keys"], tc.macKeys)
			}
			if !reflect.DeepEqual(linCmd.Args["keys"], tc.linKeys) {
				t.Fatalf("input %q linux keys: got %v, want %v", tc.input, linCmd.Args["keys"], tc.linKeys)
			}
		} else if res.Action.Args["key"] != tc.pressKey {
			t.Fatalf("input %q key: got %v, want %q", tc.input, res.Action.Args["key"], tc.pressKey)
		}
	}

	// Overlay text preserves case.
	lbl, ok := m.Match("label Check Section 4B")
	if !ok || lbl.Kind != KindOverlayText || lbl.Text != "Check Section 4B" {
		t.Fatalf("unexpected label match: ok=%v res=%+v", ok, lbl)
	}

	// Clear overlays.
	for _, phrase := range []string{"clear overlays", "clear drawings", "clear screen!"} {
		clr, ok := m.Match(phrase)
		if !ok || clr.Kind != KindOverlayClear {
			t.Fatalf("expected KindOverlayClear for %q, got ok=%v res=%+v", phrase, ok, clr)
		}
	}

	// Stop / cancel.
	for _, phrase := range []string{"stop", "CANCEL!", "停止"} {
		st, ok := m.Match(phrase)
		if !ok || st.Kind != KindStop {
			t.Fatalf("expected KindStop for %q, got ok=%v res=%+v", phrase, ok, st)
		}
	}
}

func TestNeverMatchesMultiClauseOrVisionDependent(t *testing.T) {
	m := NewMatcher()
	// Prime a scroll so follow-up state is active too.
	_, _ = m.Match("scroll down")

	nonMatches := []string{
		"",
		"   ",
		"scroll down and click buy",
		"scroll down then click submit",
		"scroll down, then zoom in",
		"point to the mute button and click it",
		"circle the submit button then press enter",
		"click undo",
		"scroll down to the pricing section",
		"open next tab and search for docs",
		"label hi and click send",
		"undo the last email",
		"stop the video player",
		"zoom in on the chart",
	}
	for _, phrase := range nonMatches {
		if res, ok := m.Match(phrase); ok {
			t.Fatalf("expected %q NOT to match fastpath, got %+v", phrase, res)
		}
	}
}

func TestMatcherThreadSafetyAndLatency(t *testing.T) {
	m := NewMatcher()
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				_, _ = m.Match("scroll down")
				_, _ = m.Match("more")
				_, _ = m.Match("scroll down and click buy")
				_, _ = m.Match("zoom in")
			}
		}()
	}
	wg.Wait()

	const iters = 1000
	t0 := time.Now()
	for i := 0; i < iters; i++ {
		_, _ = m.Match("scroll down a lot")
	}
	avg := time.Since(t0) / iters
	if avg > 50*time.Microsecond {
		t.Fatalf("expected fastpath match well under 50us, got avg %v", avg)
	}
}

func TestNewTier0CommandsMacKeysAndGeneralFollowUp(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	m := NewMatcherWithClock(func() time.Time { return now })

	hotkeyCases := []struct {
		phrase  string
		macKeys []string
		linKeys []string
	}{
		{"go back", []string{"cmd", "["}, []string{"alt", "left"}},
		{"reload", []string{"cmd", "r"}, []string{"ctrl", "r"}},
		{"refresh", []string{"cmd", "r"}, []string{"ctrl", "r"}},
		{"new tab", []string{"cmd", "t"}, []string{"ctrl", "t"}},
		{"select all", []string{"cmd", "a"}, []string{"ctrl", "a"}},
	}
	for _, tc := range hotkeyCases {
		res, ok := m.Match(tc.phrase)
		if !ok || res.Kind != KindAction || res.Action.Kind != protocol.ActionHotkey {
			t.Fatalf("%q: unexpected match ok=%v res=%+v", tc.phrase, ok, res)
		}
		if got := res.CommandForPlatform("darwin").Args["keys"]; !reflect.DeepEqual(got, tc.macKeys) {
			t.Fatalf("%q mac keys = %v, want %v", tc.phrase, got, tc.macKeys)
		}
		if got := res.CommandForPlatform("linux").Args["keys"]; !reflect.DeepEqual(got, tc.linKeys) {
			t.Fatalf("%q linux keys = %v, want %v", tc.phrase, got, tc.linKeys)
		}
	}

	if res, ok := m.Match(
		"scroll to top",
	); !ok || res.Action.Kind != protocol.ActionPressKey ||
		res.Action.Args["key"] != "home" {
		t.Fatalf("scroll to top: got ok=%v res=%+v", ok, res)
	}
	if res, ok := m.Match(
		"scroll to bottom",
	); !ok || res.Action.Kind != protocol.ActionPressKey ||
		res.Action.Args["key"] != "end" {
		t.Fatalf("scroll to bottom: got ok=%v res=%+v", ok, res)
	}
	if res, ok := m.Match(
		"take a screenshot",
	); !ok || res.Action.Kind != protocol.ActionCaptureClip ||
		res.Action.Args["kind"] != "screenshot" {
		t.Fatalf("take a screenshot: got ok=%v res=%+v", ok, res)
	}

	// Follow-ups repeat non-scroll repeatable actions ("zoom in" -> "more" / "again").
	if _, ok := m.Match("zoom in"); !ok {
		t.Fatal("expected zoom in to match")
	}
	now = now.Add(3 * time.Second)
	rep, ok := m.Match("more")
	if !ok || rep.Action.Kind != protocol.ActionHotkey {
		t.Fatalf("expected 'more' to repeat zoom in, got ok=%v res=%+v", ok, rep)
	}
	if got := rep.CommandForPlatform("macos").Args["keys"]; !reflect.DeepEqual(got, []string{"cmd", "="}) {
		t.Fatalf("repeated zoom in mac keys = %v, want [cmd =]", got)
	}
	// Scroll-specific follow-up must not repeat a non-scroll action.
	if _, ok := m.Match("keep scrolling"); ok {
		t.Fatal("expected 'keep scrolling' not to repeat zoom in")
	}
	// "go back" followed by "again" preserves MacKeys mapping.
	if _, ok := m.Match("go back"); !ok {
		t.Fatal("expected go back to match")
	}
	repBack, ok := m.Match("again")
	if !ok || repBack.Action.Kind != protocol.ActionHotkey {
		t.Fatalf("expected 'again' to repeat go back, got ok=%v res=%+v", ok, repBack)
	}
	if got := repBack.CommandForPlatform("macos").Args["keys"]; !reflect.DeepEqual(got, []string{"cmd", "["}) {
		t.Fatalf("repeated go back mac keys = %v, want [cmd []", got)
	}
	if got := repBack.CommandForPlatform("linux").Args["keys"]; !reflect.DeepEqual(got, []string{"alt", "left"}) {
		t.Fatalf("repeated go back linux keys = %v, want [alt left]", got)
	}
}

func TestStatefulFollowUpReversibleAndMultilingualPhrases(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	m := NewMatcherWithClock(func() time.Time { return now })

	// Reversible quick actions repeat within 15s across English & multilingual follow-ups.
	followUps := []string{
		"a little more",
		"more",
		"again",
		"keep going",
		"same again",
		"one more time",
		"do that again",
		"ancora",
		"un altro po'",
		"un altro po’",
		"más",
		"un poco más",
		"encore",
		"nochmal",
	}

	if res, ok := m.Match("volume up"); !ok || res.Label != "volume up" {
		t.Fatalf("expected volume up match, got ok=%v res=%+v", ok, res)
	}
	for _, phrase := range followUps {
		now = now.Add(5 * time.Second) // stays within 15s of previous action
		rep, ok := m.Match(phrase)
		if !ok {
			t.Fatalf("expected follow-up %q to repeat volume up", phrase)
		}
		if rep.Kind != KindAction || rep.Action.Kind != protocol.ActionPressKey ||
			rep.Action.Args["key"] != "AudioVolumeUp" {
			t.Fatalf("follow-up %q: got %+v, want AudioVolumeUp", phrase, rep)
		}
		if got := rep.CommandForPlatform("darwin").Args["key"]; got != "volume_up" {
			t.Fatalf("follow-up %q mac key = %v, want volume_up", phrase, got)
		}
	}

	// Exact 15s boundary succeeds; >15s expires.
	now = now.Add(15 * time.Second)
	if rep, ok := m.Match("keep going"); !ok || rep.Action.Args["key"] != "AudioVolumeUp" {
		t.Fatalf("expected exact 15s boundary follow-up to match, got ok=%v res=%+v", ok, rep)
	}
	now = now.Add(15*time.Second + time.Millisecond)
	if res, ok := m.Match("keep going"); ok {
		t.Fatalf("expected follow-up past 15s to expire, got %+v", res)
	}

	// Verify next/prev track, next/prev tab, page up/down, volume down all repeat.
	repeatCases := []struct {
		cmd     string
		wantKey string
		keys    []string
	}{
		{"volume down", "AudioVolumeDown", nil},
		{"next track", "MediaNextTrack", nil},
		{"previous track", "MediaPrevTrack", nil},
		{"next tab", "", []string{"ctrl", "tab"}},
		{"previous tab", "", []string{"ctrl", "shift", "tab"}},
		{"page down", "PageDown", nil},
		{"page up", "PageUp", nil},
	}
	for _, tc := range repeatCases {
		if _, ok := m.Match(tc.cmd); !ok {
			t.Fatalf("expected %q to match", tc.cmd)
		}
		now = now.Add(2 * time.Second)
		rep, ok := m.Match("one more time")
		if !ok {
			t.Fatalf("expected 'one more time' to repeat %q", tc.cmd)
		}
		if tc.wantKey != "" && rep.Action.Args["key"] != tc.wantKey {
			t.Fatalf("%q repeat key = %v, want %q", tc.cmd, rep.Action.Args["key"], tc.wantKey)
		}
		if tc.keys != nil && !reflect.DeepEqual(rep.Action.Args["keys"], tc.keys) {
			t.Fatalf("%q repeat keys = %v, want %v", tc.cmd, rep.Action.Args["keys"], tc.keys)
		}
	}
}

func TestNonReversibleActionsNeverRepeat(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	m := NewMatcherWithClock(func() time.Time { return now })

	nonReversibleCommands := []string{
		"stop",
		"mute audio",
		"muto",
		"clear overlays",
		"label Important",
		"pause",
		"take a screenshot",
		"select all",
		"reset zoom",
		"scroll to top",
		"scroll to bottom",
	}

	for _, cmd := range nonReversibleCommands {
		// Prime with a reversible scroll first to confirm non-reversible action clears memory.
		if _, ok := m.Match("scroll down"); !ok {
			t.Fatalf("expected scroll down to match before %q", cmd)
		}
		if _, ok := m.Match(cmd); !ok {
			t.Fatalf("expected %q to match", cmd)
		}
		now = now.Add(1 * time.Second)
		for _, fu := range []string{"again", "more", "keep going", "other way", "reverse"} {
			if res, ok := m.Match(fu); ok {
				t.Fatalf("after non-reversible %q, %q must NOT match, got %+v", cmd, fu, res)
			}
		}
	}

	// Explicitly verify helper rejects non-reversible labels.
	for _, lbl := range []string{"close tab", "quit", "stop", "mute audio", "mute", "copy", "paste", "cut", "play/pause"} {
		if isRepeatableAction(Result{Kind: KindAction, Label: lbl}) {
			t.Fatalf("expected label %q not to be repeatable", lbl)
		}
	}
}

func TestOppositeDirectionFollowUps(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	m := NewMatcherWithClock(func() time.Time { return now })

	// No prior action -> opposite-direction phrases do not match.
	for _, phrase := range []string{"other way", "reverse", "the other way", "al contrario"} {
		if res, ok := m.Match(phrase); ok {
			t.Fatalf("expected %q not to match without prior action, got %+v", phrase, res)
		}
	}

	// Scroll down -> "other way" flips to scroll up; "more" repeats scroll up; "reverse" flips back to scroll down.
	if _, ok := m.Match("scroll down a lot"); !ok {
		t.Fatal("expected scroll down a lot to match")
	}
	now = now.Add(4 * time.Second)
	rev, ok := m.Match("other way")
	if !ok || rev.Action.Kind != protocol.ActionScroll || rev.Action.Args["delta_y"] != -scrollLargeDelta ||
		rev.Action.Args["delta_x"] != 0 {
		t.Fatalf("other way after scroll down a lot: got ok=%v res=%+v", ok, rev)
	}
	now = now.Add(3 * time.Second)
	rep, ok := m.Match("more")
	if !ok || rep.Action.Args["delta_y"] != -scrollLargeDelta {
		t.Fatalf("more after reversed scroll: got ok=%v res=%+v", ok, rep)
	}
	now = now.Add(3 * time.Second)
	rev2, ok := m.Match("reverse")
	if !ok || rev2.Action.Args["delta_y"] != scrollLargeDelta {
		t.Fatalf("reverse back to scroll down: got ok=%v res=%+v", ok, rev2)
	}

	// Horizontal scroll reversal + "go back" reverses recent scroll within 15s.
	if _, ok := m.Match("scroll right"); !ok {
		t.Fatal("expected scroll right to match")
	}
	now = now.Add(2 * time.Second)
	revHoriz, ok := m.Match("go back")
	if !ok || revHoriz.Action.Kind != protocol.ActionScroll || revHoriz.Action.Args["delta_x"] != -scrollDefaultDelta {
		t.Fatalf("go back within 15s of scroll right: got ok=%v res=%+v", ok, revHoriz)
	}
	// Past 15s, "go back" falls back to browser back navigation.
	now = now.Add(16 * time.Second)
	browserBack, ok := m.Match("go back")
	if !ok || browserBack.Label != "go back" || browserBack.Action.Kind != protocol.ActionHotkey {
		t.Fatalf("go back after 15s scroll expiry: got ok=%v res=%+v", ok, browserBack)
	}

	// Volume up <-> volume down via "other way" and "reverse".
	if _, ok := m.Match("volume up"); !ok {
		t.Fatal("expected volume up to match")
	}
	now = now.Add(5 * time.Second)
	volDown, ok := m.Match("other way")
	if !ok || volDown.Label != "volume down" || volDown.Action.Args["key"] != "AudioVolumeDown" {
		t.Fatalf("other way after volume up: got ok=%v res=%+v", ok, volDown)
	}
	if got := volDown.CommandForPlatform("macos").Args["key"]; got != "volume_down" {
		t.Fatalf("reversed volume down mac key = %v, want volume_down", got)
	}
	now = now.Add(5 * time.Second)
	volUp, ok := m.Match("reverse")
	if !ok || volUp.Label != "volume up" || volUp.Action.Args["key"] != "AudioVolumeUp" {
		t.Fatalf("reverse after volume down: got ok=%v res=%+v", ok, volUp)
	}

	// Zoom in <-> zoom out via "other way" and multilingual reverse.
	if _, ok := m.Match("zoom in"); !ok {
		t.Fatal("expected zoom in to match")
	}
	now = now.Add(4 * time.Second)
	zoomOut, ok := m.Match("other way")
	if !ok || zoomOut.Label != "zoom out" ||
		!reflect.DeepEqual(zoomOut.CommandForPlatform("macos").Args["keys"], []string{"cmd", "-"}) {
		t.Fatalf("other way after zoom in: got ok=%v res=%+v", ok, zoomOut)
	}
	now = now.Add(4 * time.Second)
	zoomIn, ok := m.Match("andersherum")
	if !ok || zoomIn.Label != "zoom in" ||
		!reflect.DeepEqual(zoomIn.CommandForPlatform("linux").Args["keys"], []string{"ctrl", "="}) {
		t.Fatalf("andersherum after zoom out: got ok=%v res=%+v", ok, zoomIn)
	}

	// Expired reversal returns false.
	now = now.Add(16 * time.Second)
	if res, ok := m.Match("other way"); ok {
		t.Fatalf("expected 'other way' past 15s to expire, got %+v", res)
	}

	// Repeatable action without an opposite (reload) does not falsely match "other way".
	if _, ok := m.Match("reload"); !ok {
		t.Fatal("expected reload to match")
	}
	if res, ok := m.Match("other way"); ok {
		t.Fatalf("expected 'other way' after reload not to match, got %+v", res)
	}
}

func TestMultilingualScrollVolumeAndTabCommands(t *testing.T) {
	m := NewMatcher()

	scrollCases := []struct {
		phrase string
		dy     int
	}{
		// Italian
		{"scorri giù", scrollDefaultDelta},
		{"scorri su", -scrollDefaultDelta},
		{"Scorri verso l’alto", -scrollDefaultDelta},
		// Spanish
		{"desplázate hacia abajo", scrollDefaultDelta},
		{"desplázate hacia arriba", -scrollDefaultDelta},
		// French
		{"défiler vers le bas", scrollDefaultDelta},
		{"défiler vers le haut", -scrollDefaultDelta},
		// German
		{"nach unten scrollen", scrollDefaultDelta},
		{"nach oben scrollen", -scrollDefaultDelta},
		// Portuguese
		{"rolar para baixo", scrollDefaultDelta},
		{"rolar para cima", -scrollDefaultDelta},
		// Chinese
		{"向下滚动", scrollDefaultDelta},
		{"向上滚动", -scrollDefaultDelta},
		// Japanese
		{"下にスクロール", scrollDefaultDelta},
		{"上にスクロール", -scrollDefaultDelta},
		// Korean
		{"아래로 스크롤", scrollDefaultDelta},
		{"위로 스크롤", -scrollDefaultDelta},
	}
	for _, tc := range scrollCases {
		res, ok := m.Match(tc.phrase)
		if !ok || res.Action.Kind != protocol.ActionScroll || res.Action.Args["delta_y"] != tc.dy {
			t.Fatalf("scroll phrase %q: got ok=%v res=%+v, want dy=%d", tc.phrase, ok, res, tc.dy)
		}
	}

	// Clear scroll memory before checking "go back" multilingual navigation.
	_, _ = m.Match("stop")

	navAndVolumeCases := []struct {
		phrase    string
		wantLabel string
		wantKey   string
		macKeys   []string
		linKeys   []string
	}{
		// Volume Up
		{"alza il volume", "volume up", "AudioVolumeUp", []string{"volume_up"}, nil},
		{"sube el volumen", "volume up", "AudioVolumeUp", []string{"volume_up"}, nil},
		{"monte le volume", "volume up", "AudioVolumeUp", []string{"volume_up"}, nil},
		{"lauter", "volume up", "AudioVolumeUp", []string{"volume_up"}, nil},
		{"aumentar o volume", "volume up", "AudioVolumeUp", []string{"volume_up"}, nil},
		{"调高音量", "volume up", "AudioVolumeUp", []string{"volume_up"}, nil},
		{"音量を上げて", "volume up", "AudioVolumeUp", []string{"volume_up"}, nil},
		{"볼륨 높여", "volume up", "AudioVolumeUp", []string{"volume_up"}, nil},
		// Volume Down
		{"abbassa il volume", "volume down", "AudioVolumeDown", []string{"volume_down"}, nil},
		{"baja el volumen", "volume down", "AudioVolumeDown", []string{"volume_down"}, nil},
		{"baisse le volume", "volume down", "AudioVolumeDown", []string{"volume_down"}, nil},
		{"leiser", "volume down", "AudioVolumeDown", []string{"volume_down"}, nil},
		{"diminuir o volume", "volume down", "AudioVolumeDown", []string{"volume_down"}, nil},
		{"调低音量", "volume down", "AudioVolumeDown", []string{"volume_down"}, nil},
		{"音量を下げて", "volume down", "AudioVolumeDown", []string{"volume_down"}, nil},
		{"볼륨 낮춰", "volume down", "AudioVolumeDown", []string{"volume_down"}, nil},
		// Mute
		{"muto", "mute audio", "AudioVolumeMute", []string{"volume_mute"}, nil},
		{"silenciar", "mute audio", "AudioVolumeMute", []string{"volume_mute"}, nil},
		{"coupe le son", "mute audio", "AudioVolumeMute", []string{"volume_mute"}, nil},
		{"stumm", "mute audio", "AudioVolumeMute", []string{"volume_mute"}, nil},
		{"mudo", "mute audio", "AudioVolumeMute", []string{"volume_mute"}, nil},
		{"静音", "mute audio", "AudioVolumeMute", []string{"volume_mute"}, nil},
		{"ミュート", "mute audio", "AudioVolumeMute", []string{"volume_mute"}, nil},
		{"음소거", "mute audio", "AudioVolumeMute", []string{"volume_mute"}, nil},
		// Tab navigation & go back
		{"scheda successiva", "next tab", "", []string{"ctrl", "tab"}, []string{"ctrl", "tab"}},
		{"nächster tab", "next tab", "", []string{"ctrl", "tab"}, []string{"ctrl", "tab"}},
		{"próxima aba", "next tab", "", []string{"ctrl", "tab"}, []string{"ctrl", "tab"}},
		{"次のタブ", "next tab", "", []string{"ctrl", "tab"}, []string{"ctrl", "tab"}},
		{"다음 탭", "next tab", "", []string{"ctrl", "tab"}, []string{"ctrl", "tab"}},
		{"scheda precedente", "previous tab", "", []string{"ctrl", "shift", "tab"}, []string{"ctrl", "shift", "tab"}},
		{"vorheriger tab", "previous tab", "", []string{"ctrl", "shift", "tab"}, []string{"ctrl", "shift", "tab"}},
		{"aba anterior", "previous tab", "", []string{"ctrl", "shift", "tab"}, []string{"ctrl", "shift", "tab"}},
		{"前のタブ", "previous tab", "", []string{"ctrl", "shift", "tab"}, []string{"ctrl", "shift", "tab"}},
		{"이전 탭", "previous tab", "", []string{"ctrl", "shift", "tab"}, []string{"ctrl", "shift", "tab"}},
		{"torna indietro", "go back", "", []string{"cmd", "["}, []string{"alt", "left"}},
		{"volver atrás", "go back", "", []string{"cmd", "["}, []string{"alt", "left"}},
		{"retour", "go back", "", []string{"cmd", "["}, []string{"alt", "left"}},
		{"zurück", "go back", "", []string{"cmd", "["}, []string{"alt", "left"}},
		{"voltar", "go back", "", []string{"cmd", "["}, []string{"alt", "left"}},
		{"后退", "go back", "", []string{"cmd", "["}, []string{"alt", "left"}},
		{"戻る", "go back", "", []string{"cmd", "["}, []string{"alt", "left"}},
		{"뒤로", "go back", "", []string{"cmd", "["}, []string{"alt", "left"}},
	}

	for _, tc := range navAndVolumeCases {
		res, ok := m.Match(tc.phrase)
		if !ok || res.Kind != KindAction || res.Label != tc.wantLabel {
			t.Fatalf("phrase %q: got ok=%v res=%+v, want label %q", tc.phrase, ok, res, tc.wantLabel)
		}
		if tc.wantKey != "" {
			if res.Action.Kind != protocol.ActionPressKey || res.Action.Args["key"] != tc.wantKey {
				t.Fatalf("phrase %q key = %v, want %q", tc.phrase, res.Action.Args["key"], tc.wantKey)
			}
			if got := res.CommandForPlatform("macos").Args["key"]; got != tc.macKeys[0] {
				t.Fatalf("phrase %q mac key = %v, want %q", tc.phrase, got, tc.macKeys[0])
			}
		} else {
			if got := res.CommandForPlatform("macos").Args["keys"]; !reflect.DeepEqual(got, tc.macKeys) {
				t.Fatalf("phrase %q mac keys = %v, want %v", tc.phrase, got, tc.macKeys)
			}
			if got := res.CommandForPlatform("linux").Args["keys"]; !reflect.DeepEqual(got, tc.linKeys) {
				t.Fatalf("phrase %q linux keys = %v, want %v", tc.phrase, got, tc.linKeys)
			}
		}
	}
}

func TestConversationalSentencesNeverFalseTrigger(t *testing.T) {
	m := NewMatcher()
	// Prime active state so follow-up / reverse matchers are also tested for false positives.
	_, _ = m.Match("scroll down")

	conversational := []string{
		"Could you lower the volume a little bit please?",
		"can you tell me more about this chart",
		"let's look at the other way to solve this",
		"I want to go back to the hotel tonight",
		"please keep going with your explanation",
		"do that again after we finish the call",
		"puoi alzare il volume della presentazione quando parte",
		"scorri giù e clicca sul pulsante invia",
		"sube el volumen de la música en Spotify",
		"baisse le volume quand la réunion commence",
		"nach unten scrollen und auf kaufen klicken",
		"rolar para baixo até encontrar o preço",
		"向下滚动然后点击购买按钮",
		"下にスクロールして購入ボタンを押して",
		"아래로 스크롤해서 결제 버튼 눌러줘",
		"mais je ne comprends pas",
	}

	for _, s := range conversational {
		if res, ok := m.Match(s); ok {
			t.Fatalf("conversational sentence %q must NOT trigger fastpath, got %+v", s, res)
		}
	}
}

func TestConcurrentFollowUpAndReverseRaceSafety(t *testing.T) {
	m := NewMatcher()
	inputs := []string{
		"scroll down",
		"scorri su",
		"volume up",
		"abbassa il volume",
		"zoom in",
		"more",
		"keep going",
		"ancora",
		"nochmal",
		"other way",
		"reverse",
		"go back",
		"muto",
		"stop",
		"next tab",
		"Could you lower the volume a little bit please?",
	}
	var wg sync.WaitGroup
	for g := 0; g < 12; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 300; i++ {
				_, _ = m.Match(inputs[(i+id)%len(inputs)])
			}
		}(g)
	}
	wg.Wait()
}

func TestSafeForSpeculativeSTTFilterAndExpandedFastpaths(t *testing.T) {
	m := NewMatcher()

	// Safe, reversible commands allowed on speculative local STT.
	safePhrases := []string{
		"scroll down",
		"volume up",
		"volume down",
		"mute",
		"unmute",
		"zoom in",
		"zoom out",
		"reset zoom",
		"page down",
		"page up",
		"next tab",
		"previous tab",
		"next track",
		"previous track",
		"pause",
		"clear overlays",
		"stop",
	}
	for _, phrase := range safePhrases {
		res, ok := m.Match(phrase)
		if !ok {
			t.Fatalf("expected %q to match fastpath", phrase)
		}
		if !res.SafeForSpeculativeSTT() {
			t.Fatalf("expected %q (%+v) to be SafeForSpeculativeSTT", phrase, res)
		}
	}

	// Non-speculative / state-mutating commands must NOT fire from speculative partial STT.
	unsafeForSpec := []string{
		"reload",
		"refresh page",
		"new tab",
		"undo",
		"redo",
		"select all",
		"take a screenshot",
		"scroll to top",
		"scroll to bottom",
		"label Do not fire early",
	}
	for _, phrase := range unsafeForSpec {
		res, ok := m.Match(phrase)
		if !ok {
			t.Fatalf("expected %q to match regular fastpath", phrase)
		}
		if res.SafeForSpeculativeSTT() {
			t.Fatalf("expected %q (%+v) NOT to be SafeForSpeculativeSTT", phrase, res)
		}
	}

	// Destructive labels like close_tab / quit are never safe for speculative STT.
	for _, lbl := range []string{"close tab", "close_tab", "quit", "delete", "cut", "paste"} {
		if (Result{Kind: KindAction, Label: lbl}).SafeForSpeculativeSTT() {
			t.Fatalf("expected destructive label %q NOT to be SafeForSpeculativeSTT", lbl)
		}
	}

	// Expanded high-frequency desktop phrases (EN + multilingual).
	expanded := []struct {
		phrase    string
		wantLabel string
	}{
		{"refresh page", "reload"},
		{"ricarica la pagina", "reload"},
		{"recargar página", "reload"},
		{"actualiser la page", "reload"},
		{"seite neu laden", "reload"},
		{"recarregar página", "reload"},
		{"刷新页面", "reload"},
		{"リロード", "reload"},
		{"새로고침", "reload"},
		{"open new tab", "new tab"},
		{"nuova scheda", "new tab"},
		{"nueva pestaña", "new tab"},
		{"nouvel onglet", "new tab"},
		{"neuer tab", "new tab"},
		{"nova aba", "new tab"},
		{"新建标签页", "new tab"},
		{"新しいタブ", "new tab"},
		{"새 탭", "new tab"},
		{"actual size", "reset zoom"},
		{"ripristina zoom", "reset zoom"},
		{"zoom zurücksetzen", "reset zoom"},
		{"ズームをリセット", "reset zoom"},
		{"scroll to the top", "scroll to top"},
		{"torna in cima", "scroll to top"},
		{"回到顶部", "scroll to top"},
		{"맨 위로", "scroll to top"},
		{"scroll to the bottom", "scroll to bottom"},
		{"vai in fondo", "scroll to bottom"},
		{"滚到底部", "scroll to bottom"},
		{"맨 아래로", "scroll to bottom"},
		{"unmute audio", "mute audio"},
		{"取消静音", "mute audio"},
		{"ミュート解除", "mute audio"},
		{"음소거 해제", "mute audio"},
		{"switch to next tab", "next tab"},
		{"go to previous tab", "previous tab"},
		{"skip song", "next track"},
		{"resume playback", "play/pause"},
	}
	for _, tc := range expanded {
		res, ok := m.Match(tc.phrase)
		if !ok || res.Label != tc.wantLabel {
			t.Fatalf("expanded phrase %q: got ok=%v label=%q, want %q", tc.phrase, ok, res.Label, tc.wantLabel)
		}
	}

	// Ensure conversational sentences around new phrases never false-trigger.
	for _, s := range []string{
		"please reload the dashboard after the deploy finishes",
		"open new tab and search for flights",
		"can you scroll to the top of the email thread",
		"unmute audio when the presenter starts",
		"close tab",
		"quit",
	} {
		if res, ok := m.Match(s); ok {
			t.Fatalf("expected %q NOT to match fastpath, got %+v", s, res)
		}
	}
}

func TestWakePolitenessWrappersAndPointControlFastpath(t *testing.T) {
	m := NewMatcher()

	// Wake prefixes and politeness wrappers match Tier-0 in <10us.
	wrapped := []struct {
		input     string
		wantLabel string
	}{
		{"Hey ComputerUse, scroll down", "scroll down"},
		{"OK ComputerUse, scroll up please", "scroll up"},
		{"ComputerUse, next tab please", "next tab"},
		{"hey, zoom in thanks", "zoom in"},
		{"can you scroll down", "scroll down"},
		{"could you go back", "go back"},
		{"would you volume up for me", "volume up"},
		{"will you please mute audio right now", "mute audio"},
		{"scroll down please", "scroll down"},
		{"next tab please", "next tab"},
		{"Hey ComputerUse, can you please clear overlays, thank you!", "clear overlays"},
	}
	for _, tc := range wrapped {
		res, ok := NewMatcher().Match(tc.input)
		if !ok || res.Label != tc.wantLabel {
			t.Fatalf("wrapped %q: got ok=%v res=%+v, want label %q", tc.input, ok, res, tc.wantLabel)
		}
	}

	// Zero-LLM point_control fastpath matches and is SafeForSpeculativeSTT.
	pointCases := []struct {
		input      string
		wantTarget string
	}{
		{"point to the mute button", "mute"},
		{"circle the submit button", "submit"},
		{"highlight Skip Ad", "skip ad"},
		{"where is Dark Mode?", "dark mode"},
		{"show me the Save button", "save"},
		{"Hey ComputerUse, can you point to Settings please?", "settings"},
	}
	for _, tc := range pointCases {
		res, ok := m.Match(tc.input)
		if !ok || res.Kind != KindPointControl || res.Target != tc.wantTarget {
			t.Fatalf("point %q: got ok=%v res=%+v, want KindPointControl target %q", tc.input, ok, res, tc.wantTarget)
		}
		if !res.SafeForSpeculativeSTT() {
			t.Fatalf("expected KindPointControl %q to be SafeForSpeculativeSTT", tc.input)
		}
	}

	// Non-matching multi-clause or conversational sentences still do NOT trigger.
	for _, bad := range []string{
		"Could you lower the volume a little bit please?",
		"Hey ComputerUse, scroll down and click submit",
		"point to the mute button and click it",
		"show me how to fix this bug in production",
		"where is the gear icon on the toolbar?",
	} {
		if res, ok := m.Match(bad); ok {
			t.Fatalf("expected %q NOT to match fastpath, got %+v", bad, res)
		}
	}
}

func TestShowNumbersAndClickNumberFastpath(t *testing.T) {
	m := NewMatcher()

	// "show numbers" + localized variants -> KindShowNumbers, SafeForSpeculativeSTT=true.
	for _, phrase := range []string{
		"show numbers",
		"number controls",
		"show labels",
		"Hey ComputerUse, show numbers please",
		"mostra i numeri",
		"mostrar números",
		"afficher les numéros",
		"nummern anzeigen",
		"显示编号",
		"番号を表示",
		"번호 표시",
	} {
		res, ok := m.Match(phrase)
		if !ok || res.Kind != KindShowNumbers {
			t.Fatalf("show numbers %q: got ok=%v res=%+v, want KindShowNumbers", phrase, ok, res)
		}
		if !res.SafeForSpeculativeSTT() {
			t.Fatalf("expected KindShowNumbers %q to be SafeForSpeculativeSTT", phrase)
		}
	}

	// "click N" / "tap N" / "press N" / "select N" -> KindClickNumber with exact Ref, SafeForSpeculativeSTT=false.
	clickCases := []struct {
		input   string
		wantRef int
	}{
		{"click 4", 4},
		{"tap 12", 12},
		{"press 3", 3},
		{"select 7", 7},
		{"click #4", 4},
		{"click number 15", 15},
		{"Hey ComputerUse, click 9 please", 9},
		{"clicca 6", 6},
		{"clicca numero 11", 11},
		{"haz clic en 5", 5},
		{"clique sur 8", 8},
		{"klicke 2", 2},
	}
	for _, tc := range clickCases {
		res, ok := m.Match(tc.input)
		if !ok || res.Kind != KindClickNumber || res.Ref != tc.wantRef {
			t.Fatalf("click number %q: got ok=%v res=%+v, want KindClickNumber ref=%d", tc.input, ok, res, tc.wantRef)
		}
		if res.SafeForSpeculativeSTT() {
			t.Fatalf("expected KindClickNumber %q NOT to be SafeForSpeculativeSTT", tc.input)
		}
	}

	// Out-of-bounds, multi-clause, or conversational sentences must NOT match.
	for _, bad := range []string{
		"click 0",
		"click 2026",
		"click 4 and then type hello",
		"I will click 4 times later",
		"select 7 items from the cart",
		"press 3 buttons at once",
	} {
		if res, ok := m.Match(bad); ok {
			t.Fatalf("expected %q NOT to match fastpath, got %+v", bad, res)
		}
	}
}

func TestOpenURLFastpath(t *testing.T) {
	m := NewMatcher()

	cases := []struct {
		input   string
		wantURL string
	}{
		{"open google docs", "https://docs.google.com"},
		{"Hi there, can you open Google Docs?", "https://docs.google.com"},
		{"Hi there, can you open Google Docs for me?", "https://docs.google.com"},
		{"Hey ComputerUse, please open Google Docs!", "https://docs.google.com"},
		{"Hello, go to Google Docs thanks", "https://docs.google.com"},
		{"open a new google doc", "https://docs.new"},
		{"new google doc", "https://docs.new"},
		{"blank google doc", "https://docs.new"},
		{"Hey there, can you open a blank Google Doc?", "https://docs.new"},
		{"open gmail", "https://mail.google.com"},
		{"Hi, please open Gmail for me", "https://mail.google.com"},
		{"open google calendar", "https://calendar.google.com"},
		{"open google drive", "https://drive.google.com"},
		{"open google sheets", "https://sheets.google.com"},
		{"open google slides", "https://slides.google.com"},
	}

	for _, tc := range cases {
		res, ok := m.Match(tc.input)
		if !ok {
			t.Fatalf("input %q: expected KindOpenURL match, got ok=false", tc.input)
		}
		if res.Kind != KindOpenURL {
			t.Fatalf("input %q: kind=%q, want %q", tc.input, res.Kind, KindOpenURL)
		}
		if res.URL != tc.wantURL {
			t.Fatalf("input %q: URL=%q, want %q", tc.input, res.URL, tc.wantURL)
		}
		if res.Action.Kind != protocol.ActionOpenURL || res.Action.Args["url"] != tc.wantURL {
			t.Fatalf("input %q: action=%+v, want open_url(%q)", tc.input, res.Action, tc.wantURL)
		}
		if res.SafeForSpeculativeSTT() {
			t.Fatalf("input %q: KindOpenURL must NOT be SafeForSpeculativeSTT", tc.input)
		}
	}

	// Multi-clause commands, native "open calendar", and chatter addressing another person
	// MUST NOT match KindOpenURL.
	for _, reject := range []string{
		"Open a new doc.",
		"new doc",
		"create a new doc",
		"open a blank doc",
		"open a new document",
		"Open a blank doc and rename the document title to Morning Poem",
		"Open a new Google Doc and rename the document title to Morning Poem",
		"Open Google Docs and write a six line poem",
		"Open Gmail, then reply to Alice",
		"Okay, going on new dock.",
		"open calendar",
		"Hi Sarah, open Google Docs",
		"Hey Bob, can you open Gmail?",
	} {
		if res, ok := m.Match(reject); ok {
			t.Fatalf("expected %q NOT to match fastpath, got %+v", reject, res)
		}
	}
}

func TestPhoneticOpenAndSlidesNewFastpaths(t *testing.T) {
	m := NewMatcher()
	hit, ok := m.Match("auf in Google Chrome")
	if !ok || hit.Kind != KindAction || hit.Action.Kind != protocol.ActionOpenApp ||
		hit.Action.Args["app"] != "Google Chrome" {
		t.Fatalf("expected 'auf in Google Chrome' -> open_app(Google Chrome), got ok=%v hit=%+v", ok, hit)
	}
	hit, ok = m.Match("Open a new slide in Google Slide.")
	if !ok || hit.Kind != KindOpenURL || hit.URL != "https://slides.new" {
		t.Fatalf("expected 'Open a new slide in Google Slide.' -> https://slides.new, got ok=%v hit=%+v", ok, hit)
	}
	hit, ok = m.Match("Open Chrome")
	if !ok || hit.Kind != KindAction || hit.Action.Kind != protocol.ActionOpenApp ||
		hit.Action.Args["app"] != "Google Chrome" {
		t.Fatalf("expected 'Open Chrome' -> open_app(Google Chrome), got ok=%v hit=%+v", ok, hit)
	}
}

func TestLookupQuickActionClonesAndRecordExternalAction(t *testing.T) {
	m := NewMatcher()
	if _, ok := m.Match("scroll down"); !ok {
		t.Fatal("expected scroll down match")
	}
	vol, ok := LookupQuickAction("volume_down")
	if !ok {
		t.Fatal("expected volume_down lookup")
	}
	// Mutating returned Args must not corrupt shared map.
	vol.Action.Args["mutated"] = true
	vol2, _ := LookupQuickAction("volume_down")
	if _, leaked := vol2.Action.Args["mutated"]; leaked {
		t.Fatal("LookupQuickAction leaked shared Args map")
	}
	m.RecordExternalAction(vol2)
	rep, ok := m.Match("a bit more")
	if !ok || rep.Label != "volume down again" {
		t.Fatalf("expected volume down again after external volume_down, got ok=%v hit=%+v", ok, rep)
	}
	// Non-repeatable external action clears repeat memory.
	shot, _ := LookupQuickAction("screenshot")
	m.RecordExternalAction(shot)
	if _, ok := m.Match("a bit more"); ok {
		t.Fatal("non-repeatable external action must clear repeat memory")
	}
}
