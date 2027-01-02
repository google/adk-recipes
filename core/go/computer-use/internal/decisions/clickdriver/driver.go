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

package clickdriver

import (
	"fmt"
	"sort"
	"strings"
)

// ClickPrediction is the output of a Decisions-driven UI action selection pass.
type ClickPrediction struct {
	Strategy       string
	Action         string // "click", "scroll_down", "scroll_up", "run_slot", "ignore_item", "done", "need_planner"
	X              int
	Y              int
	Confidence     float64
	KindProb       float64
	ItemProb       float64
	ItemMargin     float64
	ClearP         float64 // exactly one control makes sense next; asked for the loop
	FactsP         float64 // this screen shows facts that a later step needs; only asked on the words that start a turn
	RiskyProb      float64
	NeedsReplyP    float64
	MultiStepProb  float64
	PickedSlot     string
	PickedBoxID    string
	PickedLabel    string
	PickedValue    string
	PickedRole     string
	PickedSecret   bool
	PickedIsSearch bool
	PickedSubmit   bool
	LatencyMs      float64
	RenderMs       float64
	InputTokens    int
	Calls          int
	RawDetail      string
	Err            error
}

// formatBoxCriteria builds row-disambiguated criteria strings with region + row context on duplicate labels.
func formatBoxCriteria(boxes []Box) map[string]string {
	labelCount := make(map[string]int, len(boxes))
	for _, b := range boxes {
		labelCount[strings.ToLower(strings.TrimSpace(b.Label))]++
	}
	crit := make(map[string]string, len(boxes)+1)
	for i, b := range boxes {
		key := fmt.Sprintf("e%03d", i)
		cx, cy := b.Center()
		region := regionName(cx, cy)
		lbl := strings.TrimSpace(b.Label)
		if lbl == "" {
			lbl = b.ID
		}
		roleLabel := b.Role
		if b.IsSubmit {
			roleLabel = "submit_btn"
		}
		desc := fmt.Sprintf("%s %q (%s)", roleLabel, lbl, region)
		if b.IsSubmit && strings.TrimSpace(b.SubmitsField) != "" {
			desc = fmt.Sprintf("submit_btn %q (%s; submits %q)", lbl, region, strings.TrimSpace(b.SubmitsField))
		} else if labelCount[strings.ToLower(lbl)] > 1 {
			// Collect up to 3 same-row neighbors left-to-right (typesafe-computer-use row_mates).
			type mate struct {
				x   int
				lbl string
			}
			var mates []mate
			for j, ob := range boxes {
				if i == j {
					continue
				}
				ocx, ocy := ob.Center()
				olbl := strings.TrimSpace(ob.Label)
				if absInt(ocy-cy) <= 30 && olbl != "" && !strings.EqualFold(olbl, lbl) {
					mates = append(mates, mate{x: ocx, lbl: olbl})
				}
			}
			sort.Slice(mates, func(a, b int) bool { return mates[a].x < mates[b].x })
			if len(mates) > 3 {
				mates = mates[:3]
			}
			if len(mates) > 0 {
				parts := make([]string, 0, len(mates))
				for _, m := range mates {
					parts = append(parts, fmt.Sprintf("%q", m.lbl))
				}
				desc = fmt.Sprintf("%s %q (%s; in row of %s)", roleLabel, lbl, region, strings.Join(parts, ", "))
			}
		}
		if b.Selected {
			desc += " [ACTIVE - already open]"
		}
		if b.Focused {
			desc += " [FOCUSED]"
		}
		if b.Checked != nil {
			if *b.Checked {
				desc += " [checked]"
			} else {
				desc += " [unchecked]"
			}
		}
		if isEditableBoxRole(b.Role) {
			if val := strings.TrimSpace(b.Value); val != "" && !strings.EqualFold(val, lbl) {
				val = truncateRunesEllipsis(val, 48)
				desc += fmt.Sprintf(" [FILLED=%q]", val)
			} else {
				desc += " [EMPTY]"
			}
		} else if val := strings.TrimSpace(b.Value); val != "" && !strings.EqualFold(val, lbl) {
			val = truncateRunesEllipsis(val, 48)
			desc += fmt.Sprintf(" [value=%q]", val)
		}
		crit[key] = desc
	}
	crit["none"] = "None of the listed DOM/AX elements is the target (e.g. canvas/unlabeled/off-screen)"
	return crit
}

func regionName(x, y int) string {
	v := "middle"
	if y < 250 {
		v = "top"
	} else if y > 750 {
		v = "bottom"
	}
	h := "center"
	if x < 300 {
		h = "left"
	} else if x > 700 {
		h = "right"
	}
	return v + "-" + h
}

func absInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

// IsEditableTextRole enforces a strict allowlist of non-sensitive editable
// text input roles (excluding password, file, reset, range, image).
func IsEditableTextRole(role string) bool {
	r := strings.ToLower(strings.TrimSpace(role))
	switch r {
	case "textarea", "textbox", "searchbox", "textfield", "searchfield", "contenteditable",
		"input", "input_text", "input_search", "input_email", "input_url", "input_tel", "input_number",
		"axtextfield", "axtextarea", "axsearchfield":
		return true
	default:
		return false
	}
}

func isEditableBoxRole(role string) bool {
	return IsEditableTextRole(role)
}

func headRunes(s string, maxR int) string {
	r := []rune(s)
	if len(r) <= maxR {
		return s
	}
	return string(r[:maxR])
}

func truncateRunesEllipsis(s string, maxR int) string {
	r := []rune(s)
	if len(r) <= maxR {
		return s
	}
	return string(r[:maxR]) + "..."
}

func tailRunes(s string, maxR int) string {
	r := []rune(s)
	if len(r) <= maxR {
		return s
	}
	return string(r[len(r)-maxR:])
}

// FormatPlanBlock renders the compact checklist injected right below Goal: so
// gemini-decision-2 always focuses on the single [>] CURRENT STEP.
// Every step is collapsed to a single line (<=80 runes) to block newline injection.
func FormatPlanBlock(steps []string, cursor int) string {
	if len(steps) == 0 {
		return ""
	}
	if cursor < 0 {
		cursor = 0
	}
	if cursor >= len(steps) {
		cursor = len(steps) - 1
	}
	var b strings.Builder
	b.WriteString("Plan:\n")
	for i, s := range steps {
		safe := sanitizeSingleLine(s, 80)
		switch {
		case i < cursor:
			fmt.Fprintf(&b, "  [x] %d. %s\n", i+1, safe)
		case i == cursor:
			fmt.Fprintf(&b, "  [>] %d. %s  <-- CURRENT STEP\n", i+1, safe)
		default:
			fmt.Fprintf(&b, "  [ ] %d. %s\n", i+1, safe)
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

const (
	maxFormProgressEmptyNames = 6
	maxHistoryEntries         = 8
)

func formatFormProgressHeader(boxes []Box) string {
	var total, filled int
	var emptyNames []string
	for _, b := range boxes {
		if !isEditableBoxRole(b.Role) {
			continue
		}
		total++
		lbl := strings.TrimSpace(b.Label)
		if lbl == "" {
			lbl = b.ID
		}
		if strings.TrimSpace(b.Value) != "" {
			filled++
		} else {
			emptyNames = append(emptyNames, lbl)
		}
	}
	if total == 0 {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Form fields: %d/%d filled", filled, total)
	if len(emptyNames) > 0 {
		if len(emptyNames) > maxFormProgressEmptyNames {
			fmt.Fprintf(&b, " | empty: %s (+%d more)",
				strings.Join(emptyNames[:maxFormProgressEmptyNames], ", "),
				len(emptyNames)-maxFormProgressEmptyNames)
		} else {
			b.WriteString(" | empty: " + strings.Join(emptyNames, ", "))
		}
	}
	return b.String()
}

// FormatControlsList renders compact hex-keyed control lines for input state and focus hints.
func FormatControlsList(boxes []Box) string {
	if len(boxes) > 255 {
		boxes = boxes[:255]
	}
	crit := formatBoxCriteria(boxes)
	var b strings.Builder
	for i := range boxes {
		fmt.Fprintf(&b, "%02x: %s\n", i, crit[fmt.Sprintf("e%03d", i)])
	}
	return b.String()
}

// SortBoxesReadingOrder sorts boxes top-to-bottom (in 25-unit row bands), then left-to-right.
func SortBoxesReadingOrder(boxes []Box) []Box {
	cp := make([]Box, len(boxes))
	copy(cp, boxes)
	sort.Slice(cp, func(i, j int) bool {
		_, yi := cp[i].Center()
		_, yj := cp[j].Center()
		bi, bj := yi/25, yj/25
		if bi != bj {
			return bi < bj
		}
		xi, _ := cp[i].Center()
		xj, _ := cp[j].Center()
		return xi < xj
	})
	return cp
}
