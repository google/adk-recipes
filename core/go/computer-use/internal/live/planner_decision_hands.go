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
	"hash/fnv"
	"strings"
	"time"

	"github.com/google/adk-recipes/core/go/computer-use/internal/decisions/clickdriver"
	"github.com/google/adk-recipes/core/go/computer-use/internal/host/cdp"
	"github.com/google/adk-recipes/core/go/computer-use/internal/jscanvas"
)

// DecisionBrowserInspector is an optional fast-path extension implemented by
// *cdp.AttachedInspector that captures occluded-filtered controls, deduplicated
// page text, focus, active tab, scrollability, and DOMHash in ONE eval.
type DecisionBrowserInspector interface {
	InspectDecisionSnapshot(ctx context.Context, tabIdx, maxItems, maxTextChars int) (cdp.DecisionDOMSnapshot, error)
}

type decisionPerception struct {
	Boxes                 []clickdriver.Box
	PageText              string
	FocusedID             string
	FocusedField          string
	FocusedValue          string
	FocusedValueTruncated bool
	ActiveTab             string
	CanScrollDown         bool
	DOMHash               string
	Source                string
}

// CollectDecisionBoxes reads visible interactive DOM/AX controls, page text,
// scroll state, DOMHash, and source for the single Decision chokepoint.
func CollectDecisionBoxes(
	ctx context.Context,
	bi BrowserInspector,
	rawAX, activeApp string,
) ([]clickdriver.Box, string, bool, string, string) {
	p := collectDecisionPerceptionFull(ctx, bi, rawAX, activeApp)
	return p.Boxes, p.PageText, p.CanScrollDown, p.DOMHash, p.Source
}

func isTextInputRole(role string) bool {
	return clickdriver.IsEditableTextRole(role)
}

func isFrontmostBrowserApp(activeApp string) bool {
	a := strings.ToLower(strings.TrimSpace(activeApp))
	if a == "" {
		// Headless Chrome CDP host leaves ActiveApp empty.
		return true
	}
	// Exact/token match so "Archive Utility" never matches "arc".
	tokens := strings.FieldsFunc(a, func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < '0' || r > '9')
	})
	for _, tok := range tokens {
		switch tok {
		case "chrome", "chromium", "brave", "edge", "arc", "comet", "vivaldi", "opera":
			return true
		}
	}
	return false
}

func isSessionPrivacyPaused(sc *SessionContext) bool {
	return sc.PrivacyPaused()
}

func mapDOMItemsToBoxes(items []cdp.InspectedDOMItem) []clickdriver.Box {
	boxes := make([]clickdriver.Box, 0, len(items))
	for _, it := range items {
		if it.Disabled || it.Offscreen {
			continue
		}
		w := it.W
		if w < 8 {
			w = 8
		}
		h := it.H
		if h < 8 {
			h = 8
		}
		x1 := clampCoord(it.X - w/2)
		y1 := clampCoord(it.Y - h/2)
		x2 := clampCoord(it.X + w/2)
		y2 := clampCoord(it.Y + h/2)
		role := strings.TrimSpace(it.Role)
		if role == "" {
			role = strings.TrimSpace(it.Tag)
			if role == "input" && it.Type != "" {
				role = "input_" + it.Type
			}
		}
		label := strings.TrimSpace(it.Text)
		if label == "" {
			label = strings.TrimSpace(it.Selector)
		}
		id := strings.TrimSpace(it.Selector)
		if id == "" {
			id = fmt.Sprintf("dom_%d", it.Index)
		}
		b := clickdriver.Box{
			ID:             id,
			Label:          label,
			Role:           role,
			Value:          strings.TrimSpace(it.Value),
			Shown:          strings.TrimSpace(it.Shown),
			ValueTruncated: it.ValueTruncated,
			Checked:        it.Checked,
			Selected:       it.Selected,
			IsSubmit:       it.IsSubmit,
			IsSearch:       it.IsSearch,
			Secret:         it.Secret,
			Focused:        it.Focused,
			SubmitsField:   strings.TrimSpace(it.SubmitsField),
			X1:             x1,
			Y1:             y1,
			X2:             x2,
			Y2:             y2,
		}
		// Fail-closed secret masking before values reach Decisions.
		if clickdriver.IsSensitiveControl(b) {
			b.Secret = true
			b.Value, b.Shown = "", ""
		}
		boxes = append(boxes, b)
	}
	return clickdriver.SortBoxesReadingOrder(boxes)
}

func (r *Planner) collectDecisionPerception(ctx context.Context, bi BrowserInspector) decisionPerception {
	if isSessionPrivacyPaused(r.cfg.SessionContext) {
		return decisionPerception{CanScrollDown: false, Source: "privacy_paused"}
	}
	var rawAX, activeApp string
	if r.cfg.DecisionAXControlsProvider != nil {
		rawAX = strings.TrimSpace(r.cfg.DecisionAXControlsProvider())
	} else if r.cfg.AXControlsProvider != nil {
		rawAX = strings.TrimSpace(r.cfg.AXControlsProvider())
	}
	if r.cfg.SessionContext != nil {
		snap := r.cfg.SessionContext.Snapshot()
		activeApp = snap.ActiveApp
		if rawAX == "" {
			rawAX = strings.TrimSpace(snap.AXControlsSummary)
		}
	}
	return collectDecisionPerceptionFull(ctx, bi, rawAX, activeApp)
}

func collectDecisionPerceptionFull(
	ctx context.Context,
	bi BrowserInspector,
	rawAX, activeApp string,
) decisionPerception {
	// Only read Chrome CDP DOM when Chrome/Chromium is actually frontmost (or headless CDP).
	if bi != nil && isFrontmostBrowserApp(activeApp) {
		if dbi, ok := bi.(DecisionBrowserInspector); ok && dbi != nil {
			domCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
			snap, err := dbi.InspectDecisionSnapshot(domCtx, -1, 160, 2400)
			cancel()
			if err == nil && len(snap.Items) > 0 {
				focID := strings.TrimSpace(snap.FocusedID)
				focField := strings.TrimSpace(snap.FocusedField)
				focVal := strings.TrimSpace(snap.FocusedValue)
				if clickdriver.IsSensitiveFieldLabel(focField) || clickdriver.IsSensitiveFieldLabel(focID) {
					focID = ""
					focField = ""
					focVal = ""
				}
				return decisionPerception{
					Boxes:                 mapDOMItemsToBoxes(snap.Items),
					PageText:              strings.TrimSpace(snap.PageText),
					FocusedID:             focID,
					FocusedField:          focField,
					FocusedValue:          focVal,
					FocusedValueTruncated: snap.FocusedValueTruncated && focID != "",
					ActiveTab:             strings.TrimSpace(snap.ActiveTab),
					CanScrollDown:         snap.CanScrollDown,
					DOMHash:               snap.DOMHash,
					Source:                "cdp_snap",
				}
			}
			// Skip the two legacy InspectDOM/InspectText RPCs when InspectDecisionSnapshot
			// already succeeded with 0 DOM items, while still allowing rawAX fallback below.
			if err == nil {
				goto axFallback
			}
		}

		domCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		_, items, err := bi.InspectDOM(domCtx, -1, "", 160)
		_, txt, txtErr := bi.InspectText(domCtx, -1, 2400)
		cancel()
		if err == nil && len(items) > 0 {
			pt := ""
			if txtErr == nil {
				pt = strings.TrimSpace(txt)
			}
			return decisionPerception{
				Boxes:         mapDOMItemsToBoxes(items),
				PageText:      pt,
				CanScrollDown: true,
				Source:        "cdp_dom",
			}
		}
	}

axFallback:
	rawAX = strings.TrimSpace(rawAX)
	if rawAX != "" {
		parsed := parseAXControlsSummary(rawAX)
		boxes := make([]clickdriver.Box, 0, len(parsed))
		for i, c := range parsed {
			b := clickdriver.Box{
				ID:     fmt.Sprintf("ax_%d", i),
				Label:  c.Label,
				Role:   c.Role,
				Secret: strings.Contains(strings.ToLower(c.Role), "secure"),
				X1:     clampCoord(c.X - 18),
				Y1:     clampCoord(c.Y - 14),
				X2:     clampCoord(c.X + 18),
				Y2:     clampCoord(c.Y + 14),
			}
			b.Secret = clickdriver.IsSensitiveControl(b)
			boxes = append(boxes, b)
		}
		return decisionPerception{
			Boxes:         clickdriver.SortBoxesReadingOrder(boxes),
			CanScrollDown: true,
			DOMHash:       axSnapshotHash(activeApp, rawAX),
			Source:        "ax_snapshot",
		}
	}
	return decisionPerception{CanScrollDown: true, Source: "pixels_only"}
}

// axSnapshotHash returns a binding hash of activeApp + rawAX prefixed with "ax:"
// so native macOS clicks reuse the chokepoint PrecomputedDecision in 0ms without
// triggering CDP DOM polling in observeUntilChanged.
func axSnapshotHash(activeApp, rawAX string) string {
	h := fnv.New64a()
	_, _ = h.Write([]byte(strings.ToLower(strings.TrimSpace(activeApp))))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(rawAX))
	return fmt.Sprintf("ax:%016x", h.Sum64())
}

// RenderSharedDecisionContext formats the single shared SessionContext
// (conversation turns, recent actions, and insights) for Decision Chokepoint
// and the loop.
func RenderSharedDecisionContext(sc *SessionContext) string {
	if sc == nil {
		return ""
	}
	return strings.TrimSpace(sc.RenderPromptContext(ContextRenderOptions{
		IncludeTurns:    true,
		IncludeActions:  true,
		IncludeInsights: true,
		IncludeAX:       false,
		IncludeCursor:   false,
		MaxChars:        800,
	}))
}

func (r *Planner) buildConversationMemorySnippet(goal string) string {
	sc := r.cfg.SessionContext
	if sc == nil {
		return ""
	}
	if g := strings.TrimSpace(goal); g != "" && strings.TrimSpace(sc.Snapshot().ActiveGoal) == g {
		return strings.TrimSpace(sc.renderPromptContext(ContextRenderOptions{
			IncludeTurns:    true,
			IncludeActions:  true,
			IncludeInsights: true,
			MaxChars:        800,
		}, true, false, ""))
	}
	return RenderSharedDecisionContext(sc)
}

func decisionOpKindName(kind jscanvas.OpKind) string {
	switch kind {
	case jscanvas.OpRun:
		return "run_slot"
	case jscanvas.OpClick:
		return "click"
	case jscanvas.OpScroll:
		return "scroll"
	case jscanvas.OpIgnore:
		return "ignore_item"
	default:
		return "tick"
	}
}
