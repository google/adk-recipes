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
	"fmt"
	"regexp"
	"strings"
)

const (
	plannerMaxStallSteps           = 4
	plannerShellMaxStallSteps      = 10
	plannerRepeatCoordRadius       = 8
	plannerRepeatWarnThreshold     = 2
	plannerRepeatHardStopThreshold = 4
)

var (
	reSimpleClickTarget = regexp.MustCompile(
		`(?i)^(?:(?:okay|ok|alright|now|please|hey|go ahead and|can you|could you)\s*,?\s*)*(?:click|tap|press|hit|select)\s+(?:on\s+)?(?:the\s+)?(.+?)(?:\s+(?:button|link|tab|toggle|icon)(?:\s+(?:on|in|at|to|for)\b.*)?|\s+(?:for me|right now|now|please))?[.!?]*$`,
	)
)

func (r *Planner) textLocater() TextLocater {
	if r.cfg.TextLocater != nil {
		return r.cfg.TextLocater
	}
	if tl, ok := r.cfg.HostBridge.(TextLocater); ok {
		return tl
	}
	return nil
}

// ExtractSimpleClickTarget parses unambiguous single-target click utterances
// like "Click the Skip Ad button" -> "Skip Ad", rejecting multi-step or typing
// clauses so they fall through to Planner.
func ExtractSimpleClickTarget(raw string) (string, bool) {
	clean := strings.TrimSpace(raw)
	if clean == "" || len(clean) > 80 {
		return "", false
	}
	low := strings.ToLower(clean)
	for _, multi := range []string{" and ", " then ", " type ", " drag ", " draw ", " circle ", " where ", " do not ", " don't "} {
		if strings.Contains(low, multi) {
			return "", false
		}
	}
	m := reSimpleClickTarget.FindStringSubmatch(clean)
	if len(m) < 2 {
		return "", false
	}
	target := strings.TrimSpace(m[1])
	if target == "" || len(target) > 48 {
		return "", false
	}
	return target, true
}

type repeatActionSig struct {
	Kind      string
	Button    string
	ClickCnt  int
	HasCoord  bool
	X, Y      int
	HasTo     bool
	ToX, ToY  int
	KeyOrText string
}

func (a repeatActionSig) matches(b repeatActionSig) bool {
	if a.Kind == "" || a.Kind != b.Kind {
		return false
	}
	if a.Button != b.Button || a.ClickCnt != b.ClickCnt {
		return false
	}
	radius := plannerRepeatCoordRadius
	if a.Kind == "drag" {
		radius = 2
	}
	if a.HasCoord || b.HasCoord {
		if !a.HasCoord || !b.HasCoord {
			return false
		}
		if absInt(a.X-b.X) > radius || absInt(a.Y-b.Y) > radius {
			return false
		}
		if a.HasTo || b.HasTo {
			if !a.HasTo || !b.HasTo {
				return false
			}
			if a.Kind == "drag" {
				if signInt(a.ToX-a.X) != signInt(b.ToX-b.X) || signInt(a.ToY-a.Y) != signInt(b.ToY-b.Y) {
					return false
				}
			}
			if absInt(a.ToX-b.ToX) > radius || absInt(a.ToY-b.ToY) > radius {
				return false
			}
		}
	}
	return a.KeyOrText == b.KeyOrText
}

func (a repeatActionSig) Describe() string {
	switch a.Kind {
	case "click":
		if a.Button == "right" {
			return fmt.Sprintf("right_click(%d,%d)", a.X, a.Y)
		}
		switch a.ClickCnt {
		case 2:
			return fmt.Sprintf("double_click(%d,%d)", a.X, a.Y)
		case 3:
			return fmt.Sprintf("triple_click(%d,%d)", a.X, a.Y)
		default:
			return fmt.Sprintf("click(%d,%d)", a.X, a.Y)
		}
	case "drag":
		return fmt.Sprintf("drag(%d,%d->%d,%d)", a.X, a.Y, a.ToX, a.ToY)
	case "scroll":
		if a.HasCoord {
			return fmt.Sprintf("scroll(%d,%d,%s)", a.X, a.Y, a.KeyOrText)
		}
		return fmt.Sprintf("scroll(%s)", a.KeyOrText)
	default:
		if a.KeyOrText != "" {
			return fmt.Sprintf("%s(%q)", a.Kind, a.KeyOrText)
		}
		return a.Kind
	}
}

func (a repeatActionSig) FormatWarning(streak int) string {
	if a.Kind == "click" && a.HasCoord {
		return fmt.Sprintf(
			"[REPEAT CLICK WARNING: You clicked (~%d, %d) %d times in a row without the expected change — you may be clicking plain non-interactive text, a margin, or an adjacent control. Do NOT click that exact spot again; inspect the screenshot closely, aim directly at the clickable link/button text, or try a different approach. If it is a native dropdown/<select> whose popup does not appear in screenshots, use keyboard keys (ArrowDown/ArrowUp or type_text the option prefix + Return) instead of clicking!]",
			a.X,
			a.Y,
			streak,
		)
	}
	return fmt.Sprintf(
		"[REPEAT ACTION WARNING: You repeated %s %d times in a row — do NOT repeat the same action again; inspect the screen and try a different target or approach!]",
		a.Describe(),
		streak,
	)
}

type repeatGuard struct {
	hasAnchor        bool
	anchor           repeatActionSig
	streak           int
	recent           []repeatActionSig
	returnOnlyStreak int
}

// RecordReturnOnly tracks consecutive steps that executed Return without
// any type/paste text, even when click coordinates jitter across steps.
func (g *repeatGuard) RecordReturnOnly(isReturnOnly bool) int {
	if !isReturnOnly {
		g.returnOnlyStreak = 0
		return 0
	}
	g.returnOnlyStreak++
	return g.returnOnlyStreak
}

func matchesOscillationCoord(a, b repeatActionSig) bool {
	if a.Kind != "click" || b.Kind != "click" {
		return false
	}
	if !a.HasCoord || !b.HasCoord {
		return false
	}
	return absInt(a.X-b.X) <= 32 && absInt(a.Y-b.Y) <= 32
}

func (g *repeatGuard) Record(sig repeatActionSig) int {
	streak, _, _, _ := g.RecordWithOscillation(sig)
	return streak
}

func (g *repeatGuard) RecordWithOscillation(
	sig repeatActionSig,
) (streak int, oscCycles int, oscA, oscB repeatActionSig) {
	if sig.Kind == "" {
		g.Reset()
		return 0, 0, repeatActionSig{}, repeatActionSig{}
	}
	if g.hasAnchor && g.anchor.matches(sig) {
		g.streak++
	} else {
		g.anchor = sig
		g.hasAnchor = true
		g.streak = 1
	}
	streak = g.streak

	if sig.Kind == "click" && sig.HasCoord {
		g.recent = append(g.recent, sig)
		if len(g.recent) > 12 {
			g.recent = g.recent[len(g.recent)-12:]
		}
		n := len(g.recent)
		for period := 2; period <= 4; period++ {
			if n < 2*period {
				continue
			}
			// Require at least two distinct coordinates inside the period so a
			// single-spot repeat (already handled by streak) is not misreported.
			tailLast := g.recent[n-1]
			var distinctTarget repeatActionSig
			hasDistinct := false
			for j := 0; j < period-1; j++ {
				cand := g.recent[n-period+j]
				if !matchesOscillationCoord(cand, tailLast) {
					distinctTarget = cand
					hasDistinct = true
					break
				}
			}
			if !hasDistinct {
				continue
			}
			cycles := 1
			for start := n - 2*period; start >= 0; start -= period {
				matched := true
				for off := 0; off < period; off++ {
					if !matchesOscillationCoord(g.recent[start+off], g.recent[n-period+off]) {
						matched = false
						break
					}
				}
				if !matched {
					break
				}
				cycles++
			}
			if cycles >= 2 && cycles > oscCycles {
				oscCycles = cycles
				oscA = distinctTarget
				oscB = tailLast
			}
		}
	} else {
		g.recent = nil
	}
	return streak, oscCycles, oscA, oscB
}

const (
	plannerCoordLoopRadius       = 30
	plannerCoordLoopWindowSteps  = 8
	plannerCoordLoopOscWinSteps  = 6
	plannerCoordLoopSteeringNote = "[LOOP DETECTED: try a different strategy/menu, do not re-click the same coordinates]"
)

type recentClickPoint struct {
	step int
	x    int
	y    int
}

// coordLoopTracker detects 1-spot jittered click loops (3+ clicks within 30
// norm units across recent steps) and 2-to-3-step coordinate oscillation loops
// (1-2 coordinate clusters repeatedly clicked in recent steps even when a popup
// toggles pixels or keyboard/non-click steps interleave).
type coordLoopTracker struct {
	window []recentClickPoint
}

func (c *coordLoopTracker) Record(step, x, y int) bool {
	c.window = append(c.window, recentClickPoint{step: step, x: x, y: y})
	cut := 0
	for cut < len(c.window) && step-c.window[cut].step > plannerCoordLoopWindowSteps {
		cut++
	}
	if cut > 0 {
		c.window = c.window[cut:]
	}
	if len(c.window) > 10 {
		c.window = c.window[len(c.window)-10:]
	}
	// Check 1-spot loop: 3+ recent clicks clustered within 30 norm units around
	// an anchor that contains the CURRENT click (x, y). Requiring the anchor to
	// be within radius of (x, y) catches 30u jitter (e.g. 500->522->490) while
	// preventing stale warnings once the actor has pivoted to a new coordinate.
	for _, anchor := range c.window {
		if absInt(anchor.x-x) > plannerCoordLoopRadius || absInt(anchor.y-y) > plannerCoordLoopRadius {
			continue
		}
		nearAnchor := 0
		for _, pt := range c.window {
			if absInt(pt.x-anchor.x) <= plannerCoordLoopRadius && absInt(pt.y-anchor.y) <= plannerCoordLoopRadius {
				nearAnchor++
			}
		}
		if nearAnchor >= 3 {
			return true
		}
	}
	// Check 2-to-3-step coordinate oscillation: 2 distinct coordinate clusters
	// each hit >= 2 times within the last 6 steps, AND the current click (x, y)
	// belongs to one of those repeated clusters.
	type cluster struct {
		x, y  int
		count int
	}
	var clusters []cluster
	for _, pt := range c.window {
		if step-pt.step > plannerCoordLoopOscWinSteps {
			continue
		}
		matched := false
		for i := range clusters {
			if absInt(clusters[i].x-pt.x) <= plannerCoordLoopRadius &&
				absInt(clusters[i].y-pt.y) <= plannerCoordLoopRadius {
				clusters[i].count++
				matched = true
				break
			}
		}
		if !matched {
			clusters = append(clusters, cluster{x: pt.x, y: pt.y, count: 1})
		}
	}
	repeatedClusters := 0
	currentInRepeated := false
	for _, cl := range clusters {
		if cl.count >= 2 {
			repeatedClusters++
			if absInt(cl.x-x) <= plannerCoordLoopRadius && absInt(cl.y-y) <= plannerCoordLoopRadius {
				currentInRepeated = true
			}
		}
	}
	return repeatedClusters >= 2 && currentInRepeated
}

func (g *repeatGuard) Reset() {
	g.hasAnchor = false
	g.anchor = repeatActionSig{}
	g.streak = 0
	g.recent = nil
}

func (r *Planner) extractRepeatActionSig(name string, args map[string]any) (repeatActionSig, bool) {
	switch name {
	case "click":
		x, y, _, err := r.resolveClickCoords(args)
		if err != nil {
			return repeatActionSig{}, false
		}
		return repeatActionSig{Kind: "click", Button: "left", ClickCnt: 1, HasCoord: true, X: x, Y: y}, true
	case "double_click":
		x, y, _, err := r.resolveClickCoords(args)
		if err != nil {
			return repeatActionSig{}, false
		}
		return repeatActionSig{Kind: "click", Button: "left", ClickCnt: 2, HasCoord: true, X: x, Y: y}, true
	case "triple_click":
		x, y, _, err := r.resolveClickCoords(args)
		if err != nil {
			return repeatActionSig{}, false
		}
		return repeatActionSig{Kind: "click", Button: "left", ClickCnt: 3, HasCoord: true, X: x, Y: y}, true
	case "right_click":
		x, y, _, err := r.resolveClickCoords(args)
		if err != nil {
			return repeatActionSig{}, false
		}
		return repeatActionSig{Kind: "click", Button: "right", ClickCnt: 1, HasCoord: true, X: x, Y: y}, true
	case "drag":
		return repeatActionSig{
			Kind:     "drag",
			HasCoord: true,
			X:        argInt(args, "x"),
			Y:        argInt(args, "y"),
			HasTo:    true,
			ToX:      argInt(args, "to_x"),
			ToY:      argInt(args, "to_y"),
		}, true
	case "scroll":
		sig := repeatActionSig{
			Kind:      "scroll",
			KeyOrText: fmt.Sprintf("%d,%d", signInt(argInt(args, "dx")), signInt(argInt(args, "dy"))),
		}
		if vx, okX := argIntOK(args, "x"); okX {
			if vy, okY := argIntOK(args, "y"); okY {
				sig.HasCoord = true
				sig.X = vx
				sig.Y = vy
			}
		}
		return sig, true
	case "press_key":
		k := strings.ToLower(strings.TrimSpace(argString(args, "key")))
		if k == "" {
			return repeatActionSig{}, false
		}
		return repeatActionSig{Kind: "press_key", KeyOrText: k}, true
	case "hotkey":
		combo := normalizedHotkeySignature(extractStringSliceArg(args, "keys"))
		if combo == "" {
			return repeatActionSig{}, false
		}
		return repeatActionSig{Kind: "hotkey", KeyOrText: combo}, true
	case "type_text":
		txt := argString(args, "text")
		if txt == "" {
			return repeatActionSig{}, false
		}
		return repeatActionSig{Kind: "type_text", KeyOrText: txt}, true
	case "open_app":
		app := strings.ToLower(strings.TrimSpace(argString(args, "app")))
		if app == "" {
			return repeatActionSig{}, false
		}
		return repeatActionSig{Kind: "open_app", KeyOrText: app}, true
	case "open_url":
		u := strings.ToLower(strings.TrimSpace(argString(args, "url")))
		if u == "" {
			return repeatActionSig{}, false
		}
		return repeatActionSig{Kind: "open_url", KeyOrText: u}, true
	default:
		return repeatActionSig{}, false
	}
}
