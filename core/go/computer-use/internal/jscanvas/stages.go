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

package jscanvas

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/adk-recipes/core/go/computer-use/internal/recorder"
)

// ProducerDecisions identifies a fast decision model (e.g. gemini-decision-2)
// that uncomments a pre-authored @stage:<name> block when screen state matches.
const ProducerDecisions Producer = "decisions"

const (
	defaultStageMaxRuns = 1
	maxStageMaxRuns     = 25
	defaultStageRisk    = "commit" // fail-closed: only explicit [risk=low] is low
	slotIDStart         = 0xa0
	slotIDEnd           = 0xff
	maxIgnoreRunes      = 80
	maxPlanRunes        = 160
	maxUserNotes        = 6
	maxCanvasNotes      = 24
	maxNoteRunes        = 160
)

var (
	reStageRepeatable = regexp.MustCompile(`(?i)\[repeatable\s*=\s*(-?\d+)\]`)
	reStageRiskAny    = regexp.MustCompile(`(?i)\[risk\s*[:=][^\]]*\]`)
	reStageRiskLow    = regexp.MustCompile(`(?i)^\[risk\s*=\s*low\]$`)
	reStageNotWhen    = regexp.MustCompile(`(?i)\bNOT\s+when\s*:`)
	reSlotRefToken    = regexp.MustCompile(`^#([a-fA-F][0-9a-fA-F])(?:\s|$)`)
	reAtStageEscape   = regexp.MustCompile(`(?i)@stage:`)
)

// CommentedStage describes one pre-planned commented JS stage written on the
// Fast Canvas with a `// @stage:<name>` header so a fast decision model (or
// later turn) can uncomment and execute it without regenerating the plan.
type CommentedStage struct {
	Name              string   `json:"name"`
	SlotID            string   `json:"slot_id,omitempty"`
	CodeHash          string   `json:"code_hash,omitempty"`
	SlotHash          string   `json:"slot_hash,omitempty"`
	Condition         string   `json:"condition,omitempty"`
	NegativeCondition string   `json:"negative_condition,omitempty"`
	Risk              string   `json:"risk,omitempty"`
	MaxRuns           int      `json:"max_runs,omitempty"`
	RunsExecuted      int      `json:"runs_executed,omitempty"`
	FailureCount      int      `json:"failure_count,omitempty"`
	Withheld          bool     `json:"withheld,omitempty"`
	PointOnly         bool     `json:"point_only,omitempty"`
	Goal              string   `json:"goal,omitempty"`
	EpisodeID         string   `json:"episode_id,omitempty"`
	SourceBlockID     string   `json:"source_block_id"`
	RawCommented      string   `json:"raw_commented"`
	Code              string   `json:"code"`
	Uncommented       bool     `json:"uncommented"`
	UncommentedBy     Producer `json:"uncommented_by,omitempty"`
	ExecBlockID       string   `json:"exec_block_id,omitempty"`

	Seen []SeenControl `json:"-"` // the numbered controls its author was shown
}

// StageRef identifies a specific commented stage on the Canvas head,
// optionally pinning its source block ID and CodeHash.
type StageRef struct {
	Name          string
	SourceBlockID string
	CodeHash      string
}

// UncommentOpts configures stage uncommenting and Decision canvas operations.
type UncommentOpts struct {
	StopFor               func(ctx context.Context, done []string) bool
	Producer              Producer
	CommitGate            CommitWaiter
	PointOnly             bool
	DryRun                bool
	Partial               bool
	Preempt               bool
	Goal                  string
	EpisodeID             string
	HostTools             *HostTools
	ExpectedUserEditEpoch *uint64
	Context               context.Context
}

type checklistItem struct {
	ID         string
	Hash       string
	Text       string
	Done       bool
	AutoTicked bool
	key        int // unlike ID, never used again
}

// canvasHead holds the persistent standing plan, checklist, ignores, user
// steering notes, and pre-authored stages. Updated ONLY in finishBlock on
// successful Helium or stage blocks, so >32 block eviction never loses it.
type canvasHead struct {
	plan      string
	planDone  bool
	planGoal  string
	goal      string
	items     []checklistItem
	closed    []checklistItem // of the last plan that ended, until a new one starts
	lastPlan  string          // the last PLAN line, also after that plan has ended
	planKey   int
	ignores   []string
	userNotes []string
	notes     []string
	stages    []CommentedStage
	nextSlot  int
}

func newCanvasHead() canvasHead {
	return canvasHead{nextSlot: slotIDStart}
}

// clearPlan clears plan/checklist/ignores/stages/userNotes (e.g. `// @plan: done`)
// without resetting nextSlot so slot IDs are never reused within an epoch.
func (h *canvasHead) clearPlan() {
	h.plan = ""
	h.planDone = false
	h.planGoal = ""
	h.goal = ""
	h.items = nil
	h.ignores = nil
	h.userNotes = nil
	h.stages = nil
}

func (c *Canvas) clearPlanLocked() {
	if len(c.head.items) > 0 {
		c.head.closed = c.head.items
	}
	c.head.clearPlan()
	if slotIDEnd-c.head.nextSlot+1 < 32 {
		c.epoch++
		c.head.nextSlot = slotIDStart
	}
}

func (h *canvasHead) allocSlotID() string {
	if h.nextSlot < slotIDStart {
		h.nextSlot = slotIDStart
	}
	if h.nextSlot > slotIDEnd {
		return ""
	}
	id := fmt.Sprintf("%02x", h.nextSlot)
	h.nextSlot++
	return id
}

func shortSHA256(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:8])
}

func stageCodeHash(code string) string {
	return shortSHA256(code)
}

func stageSlotHash(st CommentedStage) string {
	return shortSHA256(st.Name + "\n" + st.Condition + "\n" + st.NegativeCondition + "\n" + st.Risk + "\n" + st.Code)
}

func itemSlotHash(text string) string {
	return shortSHA256(text)
}

func scrubSingleLine(s string, maxRunes int) string {
	clean := recorder.ScrubSecrets(s)
	clean = strings.Join(strings.Fields(strings.TrimSpace(clean)), " ")
	if maxRunes > 0 {
		clean = truncateRunes(clean, maxRunes)
	}
	return clean
}

func sanitizeIgnoreLabel(raw string) string {
	s := strings.TrimSpace(raw)
	if len(s) >= 2 {
		if (s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'') {
			s = strings.TrimSpace(s[1 : len(s)-1])
		}
	}
	return scrubSingleLine(s, maxIgnoreRunes)
}

// hasNoteLine reports whether code has a whole-line NOTE grammar comment.
func hasNoteLine(code string) bool {
	for line := range strings.Lines(code) {
		if note, ok := strings.CutPrefix(strings.TrimSpace(line), "//"); ok &&
			strings.HasPrefix(strings.ToUpper(strings.TrimSpace(note)), "NOTE:") {
			return true
		}
	}
	return false
}

func escapeStageDirective(s string) string {
	return reAtStageEscape.ReplaceAllString(s, "stage:")
}

func isCanvasGrammarHeader(afterSlash string) bool {
	if afterSlash == "" {
		return false
	}
	if strings.HasPrefix(afterSlash, "[ ]") ||
		strings.HasPrefix(afterSlash, "[x]") ||
		strings.HasPrefix(afterSlash, "[X]") {
		return true
	}
	upper := strings.ToUpper(afterSlash)
	return strings.HasPrefix(upper, "PLAN:") ||
		strings.HasPrefix(upper, "NOTE:") ||
		strings.HasPrefix(upper, "@IGNORE:") ||
		strings.HasPrefix(upper, "@PLAN:") ||
		strings.HasPrefix(upper, "@STAGE:")
}

func parseStageHeaderMeta(raw string) (cond, negCond, risk string, maxRuns int) {
	maxRuns = defaultStageMaxRuns
	risk = defaultStageRisk
	rest := strings.TrimSpace(raw)

	if m := reStageRepeatable.FindStringSubmatch(rest); len(m) == 2 {
		if n, err := strconv.Atoi(m[1]); err == nil {
			if n < 1 {
				n = 1
			} else if n > maxStageMaxRuns {
				n = maxStageMaxRuns
			}
			maxRuns = n
		}
		rest = reStageRepeatable.ReplaceAllString(rest, " ")
	}

	// Fail-closed risk parsing: ONLY explicit [risk=low] (with no conflicting or
	// malformed risk tags) resolves to "low"; everything else resolves to "commit".
	riskMatches := reStageRiskAny.FindAllString(rest, -1)
	if len(riskMatches) > 0 {
		allLow := true
		for _, tok := range riskMatches {
			if !reStageRiskLow.MatchString(strings.TrimSpace(tok)) {
				allLow = false
				break
			}
		}
		if allLow {
			risk = "low"
		}
		rest = reStageRiskAny.ReplaceAllString(rest, " ")
	}
	// If any unclosed/malformed "[risk" token remains, fail closed to "commit".
	if strings.Contains(strings.ToLower(rest), "[risk") {
		risk = "commit"
	}

	if loc := reStageNotWhen.FindStringIndex(rest); loc != nil {
		left := strings.TrimSpace(rest[:loc[0]])
		left = strings.TrimSpace(strings.TrimRight(left, ";,|"))
		right := strings.TrimSpace(rest[loc[1]:])
		cond = strings.Join(strings.Fields(left), " ")
		negCond = strings.Join(strings.Fields(right), " ")
	} else {
		cond = strings.Join(strings.Fields(rest), " ")
	}
	return cond, negCond, risk, maxRuns
}

type commentLine struct {
	lineNum int    // 0-indexed line number in source code
	raw     string // original line text without trailing \r/\n
	body    string // text immediately after `//`
}

func isJSIdentStart(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || b == '_' || b == '$'
}

func isJSIdentPart(b byte) bool {
	return isJSIdentStart(b) || (b >= '0' && b <= '9')
}

func keywordAllowsRegex(kw string) bool {
	switch kw {
	case "return", "throw", "case", "in", "of", "typeof", "void", "delete", "await", "yield", "else", "do", "new":
		return true
	default:
		return false
	}
}

// scanJSCommentsAndClear lexes JavaScript source code to extract only genuine
// top-level whole-line `//` comments (skipping strings, template literals
// including `${...}` expressions, block comments, and regex literals) and the
// 0-indexed line of the last `clearCanvas` identifier in code.
func scanJSCommentsAndClear(code string) ([]commentLine, int) {
	const (
		stCode = iota
		stSingle
		stDouble
		stTemplate
		stBlockComment
		stRegex
	)
	state := stCode
	var templateBraces []int
	regexInClass := false
	prevAllowsRegex := true
	lineNum := 0
	lineStart := 0
	lineHasCode := false
	lastClearLine := -1
	var comments []commentLine

	for i := 0; i < len(code); {
		ch := code[i]
		switch state {
		case stSingle:
			if ch == '\\' {
				if i+1 < len(code) {
					if code[i+1] == '\n' {
						lineNum++
						lineStart = i + 2
						lineHasCode = true
						i += 2
						continue
					}
					if code[i+1] == '\r' && i+2 < len(code) && code[i+2] == '\n' {
						lineNum++
						lineStart = i + 3
						lineHasCode = true
						i += 3
						continue
					}
					i += 2
					continue
				}
				i++
				continue
			}
			if ch == '\'' {
				state = stCode
				prevAllowsRegex = false
				i++
				continue
			}
			if ch == '\n' {
				state = stCode
				lineNum++
				lineStart = i + 1
				lineHasCode = false
				i++
				continue
			}
			i++

		case stDouble:
			if ch == '\\' {
				if i+1 < len(code) {
					if code[i+1] == '\n' {
						lineNum++
						lineStart = i + 2
						lineHasCode = true
						i += 2
						continue
					}
					if code[i+1] == '\r' && i+2 < len(code) && code[i+2] == '\n' {
						lineNum++
						lineStart = i + 3
						lineHasCode = true
						i += 3
						continue
					}
					i += 2
					continue
				}
				i++
				continue
			}
			if ch == '"' {
				state = stCode
				prevAllowsRegex = false
				i++
				continue
			}
			if ch == '\n' {
				state = stCode
				lineNum++
				lineStart = i + 1
				lineHasCode = false
				i++
				continue
			}
			i++

		case stTemplate:
			if ch == '\\' {
				if i+1 < len(code) {
					if code[i+1] == '\n' {
						lineNum++
						lineStart = i + 2
						lineHasCode = true
						i += 2
						continue
					}
					if code[i+1] == '\r' && i+2 < len(code) && code[i+2] == '\n' {
						lineNum++
						lineStart = i + 3
						lineHasCode = true
						i += 3
						continue
					}
					i += 2
					continue
				}
				i++
				continue
			}
			if ch == '`' {
				state = stCode
				prevAllowsRegex = false
				i++
				continue
			}
			if ch == '$' && i+1 < len(code) && code[i+1] == '{' {
				templateBraces = append(templateBraces, 0)
				state = stCode
				prevAllowsRegex = true
				lineHasCode = true
				i += 2
				continue
			}
			if ch == '\n' {
				lineNum++
				lineStart = i + 1
				lineHasCode = true
				i++
				continue
			}
			i++

		case stBlockComment:
			if ch == '*' && i+1 < len(code) && code[i+1] == '/' {
				state = stCode
				lineHasCode = true
				i += 2
				continue
			}
			if ch == '\n' {
				lineNum++
				lineStart = i + 1
				lineHasCode = true
				i++
				continue
			}
			i++

		case stRegex:
			if ch == '\\' {
				if i+1 < len(code) && code[i+1] != '\n' {
					i += 2
					continue
				}
				i++
				continue
			}
			if ch == '[' {
				regexInClass = true
				i++
				continue
			}
			if ch == ']' {
				regexInClass = false
				i++
				continue
			}
			if ch == '/' && !regexInClass {
				state = stCode
				prevAllowsRegex = false
				i++
				continue
			}
			if ch == '\n' {
				state = stCode
				regexInClass = false
				lineNum++
				lineStart = i + 1
				lineHasCode = false
				i++
				continue
			}
			i++

		case stCode:
			if ch == '\n' {
				lineNum++
				lineStart = i + 1
				lineHasCode = false
				i++
				continue
			}
			if ch == ' ' || ch == '\t' || ch == '\r' {
				i++
				continue
			}
			if ch == '/' && i+1 < len(code) && code[i+1] == '/' {
				end := i + 2
				for end < len(code) && code[end] != '\n' {
					end++
				}
				if !lineHasCode && len(templateBraces) == 0 {
					raw := strings.TrimSuffix(code[lineStart:end], "\r")
					body := strings.TrimSuffix(code[i+2:end], "\r")
					comments = append(comments, commentLine{
						lineNum: lineNum,
						raw:     raw,
						body:    body,
					})
				}
				i = end
				continue
			}
			if ch == '/' && i+1 < len(code) && code[i+1] == '*' {
				state = stBlockComment
				lineHasCode = true
				i += 2
				continue
			}
			if ch == '/' && prevAllowsRegex {
				state = stRegex
				regexInClass = false
				lineHasCode = true
				i++
				continue
			}
			if ch == '\'' {
				state = stSingle
				lineHasCode = true
				i++
				continue
			}
			if ch == '"' {
				state = stDouble
				lineHasCode = true
				i++
				continue
			}
			if ch == '`' {
				state = stTemplate
				lineHasCode = true
				i++
				continue
			}
			if ch == '{' {
				lineHasCode = true
				prevAllowsRegex = true
				if len(templateBraces) > 0 {
					templateBraces[len(templateBraces)-1]++
				}
				i++
				continue
			}
			if ch == '}' {
				lineHasCode = true
				if len(templateBraces) > 0 {
					top := len(templateBraces) - 1
					if templateBraces[top] == 0 {
						templateBraces = templateBraces[:top]
						state = stTemplate
					} else {
						templateBraces[top]--
						prevAllowsRegex = false
					}
				} else {
					prevAllowsRegex = true
				}
				i++
				continue
			}
			if isJSIdentStart(ch) {
				start := i
				i++
				for i < len(code) && isJSIdentPart(code[i]) {
					i++
				}
				ident := code[start:i]
				if ident == "clearCanvas" && len(templateBraces) == 0 {
					lastClearLine = lineNum
				}
				lineHasCode = true
				prevAllowsRegex = keywordAllowsRegex(ident)
				continue
			}
			if ch >= '0' && ch <= '9' {
				for i < len(code) && (isJSIdentPart(code[i]) || code[i] == '.') {
					i++
				}
				lineHasCode = true
				prevAllowsRegex = false
				continue
			}
			lineHasCode = true
			if ch == ')' || ch == ']' {
				prevAllowsRegex = false
			} else {
				prevAllowsRegex = true
			}
			i++
		}
	}
	return comments, lastClearLine
}

// extractTopLevelCommentLines returns only genuine whole-line `//` JS comments
// outside strings, template literals, block comments, and regex literals.
func extractTopLevelCommentLines(code string) []commentLine {
	comments, _ := scanJSCommentsAndClear(code)
	return comments
}

// parseStageAt parses one `// @stage:<name> ...` block starting at comments[i],
// returning the parsed stage, whether it had a non-empty body, and the last
// comment index consumed (j-1).
func parseStageAt(sourceBlockID string, comments []commentLine, i int) (CommentedStage, bool, int) {
	after := strings.TrimSpace(comments[i].body)
	rest := strings.TrimSpace(after[len("@stage:"):])
	j := i + 1
	for ; j < len(comments); j++ {
		if comments[j].lineNum != comments[j-1].lineNum+1 {
			break
		}
		if isCanvasGrammarHeader(strings.TrimSpace(comments[j].body)) {
			break
		}
	}
	endIdx := j - 1
	if rest == "" {
		return CommentedStage{}, false, endIdx
	}
	fields := strings.SplitN(rest, " ", 2)
	name := strings.TrimSpace(fields[0])
	rawMeta := ""
	if len(fields) == 2 {
		rawMeta = strings.TrimSpace(fields[1])
	}
	cond, negCond, risk, maxRuns := parseStageHeaderMeta(rawMeta)
	rawLines := make([]string, 0, j-i)
	codeLines := make([]string, 0, j-i-1)
	rawLines = append(rawLines, comments[i].raw)
	for k := i + 1; k < j; k++ {
		rawLines = append(rawLines, comments[k].raw)
		// Strip one optional leading space after `//` to preserve indentation.
		body := strings.TrimPrefix(comments[k].body, " ")
		codeLines = append(codeLines, body)
	}
	uncommented := strings.TrimSpace(strings.Join(codeLines, "\n"))
	if uncommented == "" {
		return CommentedStage{}, false, endIdx
	}
	st := CommentedStage{
		Name:              name,
		CodeHash:          stageCodeHash(uncommented),
		Condition:         recorder.ScrubSecrets(cond),
		NegativeCondition: recorder.ScrubSecrets(negCond),
		Risk:              risk,
		MaxRuns:           maxRuns,
		SourceBlockID:     sourceBlockID,
		RawCommented:      recorder.ScrubSecrets(strings.Join(rawLines, "\n")),
		Code:              uncommented,
	}
	st.SlotHash = stageSlotHash(st)
	return st, true, endIdx
}

// ParseCommentedStages extracts all `// @stage:<name> [condition]` blocks from
// code without modifying or stripping comments from code. Stage body collection
// terminates at any non-adjacent line or Canvas grammar header line.
func ParseCommentedStages(sourceBlockID, code string) []CommentedStage {
	comments := extractTopLevelCommentLines(code)
	var out []CommentedStage
	for i := 0; i < len(comments); i++ {
		after := strings.TrimSpace(comments[i].body)
		if !strings.HasPrefix(strings.ToLower(after), "@stage:") {
			continue
		}
		st, ok, endIdx := parseStageAt(sourceBlockID, comments, i)
		i = endIdx
		if ok {
			out = append(out, st)
		}
	}
	return out
}

func (c *Canvas) addIgnoreLocked(raw string) string {
	lbl := sanitizeIgnoreLabel(raw)
	if lbl == "" {
		return ""
	}
	for _, existing := range c.head.ignores {
		if strings.EqualFold(existing, lbl) {
			return lbl
		}
	}
	c.head.ignores = append(c.head.ignores, lbl)
	return lbl
}

func (c *Canvas) addNoteLocked(raw string) {
	note := scrubSingleLine(raw, maxNoteRunes)
	if note == "" {
		return
	}
	for i, existing := range c.head.notes {
		if strings.EqualFold(existing, note) {
			c.head.notes = append(c.head.notes[:i], c.head.notes[i+1:]...)
			break
		}
	}
	c.head.notes = append(c.head.notes, note)
	if len(c.head.notes) > maxCanvasNotes {
		c.head.notes = append([]string(nil), c.head.notes[len(c.head.notes)-maxCanvasNotes:]...)
	}
}

// applyHeadGrammarLocked parses genuine whole-line Canvas grammar comments from
// a successful Helium or uncommented stage block and updates c.head in place.
// When clearedCanvas is true, only grammar comments after the last clearCanvas()
// call in spec.Code are applied. Returns true if the block wrote a new PLAN: line.
func (c *Canvas) applyHeadGrammarLocked(spec BlockSpec, clearedCanvas bool) bool {
	if spec.NonExecutable {
		return false
	}
	wrotePlan := false
	isUncomment := strings.HasPrefix(spec.Title, "uncomment:")
	if !isUncomment {
		if g := strings.TrimSpace(spec.Goal); g != "" {
			c.head.goal = g
		}
		if ep := strings.TrimSpace(spec.EpisodeID); ep != "" {
			c.episodeID = ep
		}
	}

	comments, lastClearLine := scanJSCommentsAndClear(spec.Code)
	minLine := 0
	if clearedCanvas && lastClearLine >= 0 {
		minLine = lastClearLine + 1
	}

	for i := 0; i < len(comments); i++ {
		if comments[i].lineNum < minLine {
			continue
		}
		after := strings.TrimSpace(comments[i].body)
		if after == "" {
			continue
		}
		upper := strings.ToUpper(after)

		switch {
		case strings.HasPrefix(upper, "@PLAN:"):
			val := strings.ToLower(strings.TrimSpace(after[len("@PLAN:"):]))
			if val == "done" {
				c.clearPlanLocked()
			}
		case strings.HasPrefix(upper, "PLAN:"):
			if plan := scrubSingleLine(after[len("PLAN:"):], maxPlanRunes); plan != "" {
				oldWatchMode, _, oldClean := ParsePlanWatchSpec(c.head.plan)
				newWatchMode, _, newClean := ParsePlanWatchSpec(plan)
				g := strings.TrimSpace(spec.Goal)
				if c.head.plan != "" && !strings.EqualFold(oldClean, newClean) {
					c.head.items = nil
					if oldWatchMode != "" && !goalsCompatible(c.head.planGoal, g) {
						kept := c.head.stages[:0]
						for _, st := range c.head.stages {
							if st.SourceBlockID == spec.ID || !c.stageBelongsToStandingWatchLocked(st) {
								kept = append(kept, st)
							}
						}
						c.head.stages = kept
					}
					c.head.planGoal = ""
				} else if oldWatchMode != "" && newWatchMode != "" && g != "" {
					// Restating or retuning the same standing watch plan under a new goal
					// re-anchors its stages before planGoal is updated.
					for k := range c.head.stages {
						if c.stageBelongsToStandingWatchLocked(c.head.stages[k]) {
							c.head.stages[k].Goal = g
						}
					}
				}
				c.head.plan, c.head.closed = plan, nil
				c.planned++
				c.head.lastPlan, c.head.planKey = plan, c.planned
				if g != "" {
					c.head.planGoal = g
				}
				c.head.planDone = false
				wrotePlan = true
			}
		case strings.HasPrefix(upper, "NOTE:"):
			c.addNoteLocked(after[len("NOTE:"):])
		case strings.HasPrefix(upper, "@IGNORE:"):
			c.addIgnoreLocked(after[len("@IGNORE:"):])
		case strings.HasPrefix(after, "[ ]"):
			rest := strings.TrimSpace(after[len("[ ]"):])
			if rest == "" {
				continue
			}
			if m := reSlotRefToken.FindStringSubmatch(rest); len(m) == 2 {
				id := strings.ToLower(m[1])
				for k := range c.head.items {
					if c.head.items[k].ID == id {
						c.head.items[k].Done = false
						c.head.items[k].AutoTicked = false
						c.head.planDone = false
						break
					}
				}
				continue
			}
			text := scrubSingleLine(rest, maxPlanRunes)
			if text == "" {
				continue
			}
			dup := false
			for _, it := range c.head.items {
				if !it.Done && strings.EqualFold(it.Text, text) {
					dup = true
					break
				}
			}
			if dup {
				continue
			}
			id := c.head.allocSlotID()
			c.planned++
			c.head.items = append(c.head.items, checklistItem{
				key:  c.planned,
				ID:   id,
				Hash: itemSlotHash(text),
				Text: text,
			})
			c.head.planDone = false
		case strings.HasPrefix(after, "[x]") || strings.HasPrefix(after, "[X]"):
			rest := strings.TrimSpace(after[len("[x]"):])
			if rest == "" {
				continue
			}
			if strings.HasPrefix(strings.ToLower(rest), "@stage:") {
				stageName := strings.TrimSpace(rest[len("@stage:"):])
				if fields := strings.Fields(stageName); len(fields) > 0 {
					stageName = fields[0]
				}
				if stageName != "" {
					kept := c.head.stages[:0]
					for _, st := range c.head.stages {
						if st.Name != stageName {
							kept = append(kept, st)
						}
					}
					c.head.stages = kept
				}
				continue
			}
			if m := reSlotRefToken.FindStringSubmatch(rest); len(m) == 2 {
				id := strings.ToLower(m[1])
				for k := range c.head.items {
					if c.head.items[k].ID == id {
						c.head.items[k].Done = true
						c.head.items[k].AutoTicked = false
						break
					}
				}
				continue
			}
			// Fallback: tick matching open item text if Helium wrote `// [x] <text>`.
			want := scrubSingleLine(rest, maxPlanRunes)
			for k := range c.head.items {
				if !c.head.items[k].Done && strings.EqualFold(c.head.items[k].Text, want) {
					c.head.items[k].Done = true
					c.head.items[k].AutoTicked = false
					break
				}
			}
		case strings.HasPrefix(upper, "@STAGE:"):
			st, ok, endIdx := parseStageAt(spec.ID, comments, i)
			i = endIdx
			if ok {
				st.PointOnly = spec.PointOnly
				st.Seen = spec.Seen
				st.Goal = firstNonEmpty(strings.TrimSpace(spec.Goal), c.head.goal)
				st.EpisodeID = firstNonEmpty(strings.TrimSpace(spec.EpisodeID), c.episodeID)
				st.SlotID = c.head.allocSlotID()
				st.SlotHash = stageSlotHash(st)
				replaced := false
				for k := range c.head.stages {
					if c.head.stages[k].Name == st.Name {
						c.head.stages[k] = st
						replaced = true
						break
					}
				}
				if !replaced {
					c.head.stages = append(c.head.stages, st)
				}
			}
		}
	}
	return wrotePlan
}

// goalsCompatible reports whether candidate is the same goal as base
// (case-insensitive) or a mid-turn continuation extending base (base + " " + revision).
func goalsCompatible(base, candidate string) bool {
	b := strings.TrimSpace(base)
	cand := strings.TrimSpace(candidate)
	if b == "" || cand == "" {
		return false
	}
	if strings.EqualFold(b, cand) {
		return true
	}
	return strings.HasPrefix(strings.ToLower(cand), strings.ToLower(b)+" ")
}

func (c *Canvas) stageBelongsToStandingWatchLocked(st CommentedStage) bool {
	if c.head.plan == "" {
		return false
	}
	watchMode, _, cleanPlan := ParsePlanWatchSpec(c.head.plan)
	if watchMode == "" {
		return false
	}
	if st.Goal == "" {
		return true
	}
	if c.head.planGoal != "" &&
		(goalsCompatible(c.head.planGoal, st.Goal) || goalsCompatible(st.Goal, c.head.planGoal)) {
		return true
	}
	if cleanPlan != "" &&
		(goalsCompatible(cleanPlan, st.Goal) || goalsCompatible(st.Goal, cleanPlan)) {
		return true
	}
	return false
}

func (c *Canvas) stageEligibleLocked(st CommentedStage) bool {
	if c.episodeID != "" && st.EpisodeID != "" && st.EpisodeID != c.episodeID {
		return false
	}
	if c.head.goal != "" && st.Goal != "" && !goalsCompatible(st.Goal, c.head.goal) {
		return c.stageBelongsToStandingWatchLocked(st)
	}
	return true
}

func (c *Canvas) commentedStagesLocked() []CommentedStage {
	if len(c.head.stages) == 0 {
		return nil
	}
	out := make([]CommentedStage, 0, len(c.head.stages))
	for _, st := range c.head.stages {
		if !c.stageEligibleLocked(st) {
			continue
		}
		out = append(out, st)
	}
	return out
}

// CommentedStages returns all @stage blocks currently on the canvas head (both
// pending and already uncommented). Comments in source blocks are never removed.
func (c *Canvas) CommentedStages() []CommentedStage {
	if c.isPrivacyPaused() {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.commentedStagesLocked()
}

// PendingStages returns only commented @stage blocks that have remaining runs
// and are eligible for the current goal/episode.
func (c *Canvas) PendingStages() []CommentedStage {
	all := c.CommentedStages()
	out := make([]CommentedStage, 0, len(all))
	for _, st := range all {
		if !st.Uncommented {
			out = append(out, st)
		}
	}
	return out
}

// ActivePlanHeader returns the active `// PLAN:` header from the persistent head,
// or "" when none is active or privacy is paused.
func (c *Canvas) ActivePlanHeader() string {
	if c.isPrivacyPaused() {
		return ""
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.head.plan
}

var reStageTarget = regexp.MustCompile("[\"'`]([^\"'`\\n]{2,})[\"'`]|\\(\\s*(\\d{1,4})\\s*,\\s*(\\d{1,4})|x:\\s*(\\d{1,4})\\s*,\\s*y:\\s*(\\d{1,4})")

// WithholdStage keeps Decision from running a stage. The planner still can.
func (c *Canvas) WithholdStage(slotID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for i := range c.head.stages {
		if c.head.stages[i].SlotID == slotID {
			c.head.stages[i].Withheld = true
		}
	}
}

// ReservedForPlanner reports whether a pending stage that is not [risk=low] aims at the control label at (x, y).
// Its author kept that action back until a condition holds, so nobody else may take it.
func (c *Canvas) ReservedForPlanner(label string, x, y int) bool {
	c.mu.Lock()
	stages := c.commentedStagesLocked()
	c.mu.Unlock()
	near := func(px, py int) bool { return max(px-x, x-px) <= 16 && max(py-y, y-py) <= 16 }
	low := strings.ToLower(label)
	for _, st := range stages {
		if st.Risk == "low" || st.Uncommented {
			continue
		}
		refs := c.newBlockRefs(BlockSpec{Code: st.Code, Seen: st.Seen})
		for _, m := range reStageTarget.FindAllStringSubmatch(st.Code, -1) {
			if name := strings.ToLower(strings.TrimSpace(m[1])); name != "" {
				if len(name) > 2 && strings.Contains(low, name) {
					return true
				}
				if ctrl, err := refs.find(m[1]); err == nil && near(ctrl.X, ctrl.Y) {
					return true
				}
				continue
			}
			px, _ := strconv.Atoi(m[2] + m[4])
			py, _ := strconv.Atoi(m[3] + m[5])
			if near(px, py) {
				return true
			}
		}
	}
	return false
}

// Notes returns the newest maxNotes facts kept with NOTE lines, oldest first.
func (c *Canvas) Notes(maxNotes int) []string {
	if c == nil || c.isPrivacyPaused() {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	notes := c.head.notes[max(0, len(c.head.notes)-maxNotes):]
	out := make([]string, len(notes))
	for i, n := range notes {
		out[i] = scrubSingleLine(n, 160)
	}
	return out
}

// OpenItemCountForGoal returns the count of unchecked checklist items on the
// persistent head scoped to goal (or all open items when goal is empty),
// returning 0 when privacy is paused, no plan is active, or the active plan
// belongs to a different goal.
func (c *Canvas) OpenItemCountForGoal(goal string) int {
	if c == nil || c.isPrivacyPaused() {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.head.plan == "" {
		return 0
	}
	want := strings.TrimSpace(goal)
	if want != "" {
		headGoal := strings.TrimSpace(c.head.planGoal)
		_, _, headPlan := ParsePlanWatchSpec(c.head.plan)
		headPlan = strings.TrimSpace(headPlan)
		if headGoal != "" {
			if !goalsCompatible(headGoal, want) && !goalsCompatible(headPlan, want) {
				return 0
			}
		} else if !goalsCompatible(headPlan, want) && !goalsCompatible(c.head.plan, want) {
			return 0
		}
	}
	n := 0
	for _, it := range c.head.items {
		if !it.Done {
			n++
		}
	}
	return n
}

// LastPlan returns the last PLAN line, also when that plan has ended, and a key that is new for every one.
func (c *Canvas) LastPlan() (plan string, key int) {
	if c == nil || c.isPrivacyPaused() {
		return "", 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	_, _, plan = ParsePlanWatchSpec(c.head.lastPlan)
	return plan, c.head.planKey
}

// TickedItem is a ticked checklist item. Its key is never used again for another one.
type TickedItem struct {
	Key  int
	Text string
}

// TickedItems returns the ticked items of the plan, or of the last one when it has ended.
func (c *Canvas) TickedItems() []TickedItem {
	if c == nil || c.isPrivacyPaused() {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []TickedItem
	for _, it := range slices.Concat(c.head.closed, c.head.items) {
		if it.Done {
			out = append(out, TickedItem{it.key, it.Text})
		}
	}
	return out
}

// OpenChecklistItems returns up to maxItems unchecked `#id text` checklist
// entries from the persistent head within a maxBytes total budget, or nil
// when none exist or privacy is paused.
func (c *Canvas) OpenChecklistItems(maxItems, maxBytes int) []string {
	if c == nil || c.isPrivacyPaused() || maxItems <= 0 || maxBytes <= 0 {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []string
	total := 2 // JSON array brackets "[]"
	for _, it := range c.head.items {
		if it.Done {
			continue
		}
		if len(out) >= maxItems {
			break
		}
		text := scrubSingleLine(it.Text, 120)
		entry := text
		if it.ID != "" {
			entry = "#" + it.ID + " " + text
		}
		overhead := 2 // JSON quotes
		if len(out) > 0 {
			overhead++ // comma
		}
		rem := maxBytes - total - overhead
		if rem <= 0 {
			break
		}
		if len(entry) > rem {
			if len(out) > 0 {
				break
			}
			entry = headRuneSafe(entry, rem)
		}
		out = append(out, entry)
		total += len(entry) + overhead
	}
	return out
}

// ClearPlan cancels any running or queued blocks and clears the persistent head
// (plan, checklist, ignores, stages, user notes) while preserving store() and
// epoch slot-ID monotonicity. Used on explicit cancel_stop ("stop playing").
func (c *Canvas) ClearPlan(reason string) {
	c.CancelAll(reason)
	c.mu.Lock()
	c.headEpoch++
	c.clearPlanLocked()
	c.mu.Unlock()
}

// IgnoredObstacles returns a defensive copy of `// @ignore:` labels from the head.
func (c *Canvas) IgnoredObstacles() []string {
	if c.isPrivacyPaused() {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.head.ignores) == 0 {
		return nil
	}
	out := make([]string, len(c.head.ignores))
	copy(out, c.head.ignores)
	return out
}

// UncommentStage finds a pending commented `// @stage:<ref.Name>` block on the
// Canvas head, validates its risk policy and optional SourceBlockID/CodeHash,
// and submits its uncommented JS for execution while preserving the original
// commented plan verbatim.
func (c *Canvas) UncommentStage(ref StageRef, opts UncommentOpts) (string, error) {
	want := strings.TrimSpace(ref.Name)
	if want == "" {
		return "", errors.New("stage name is required")
	}
	if opts.Producer == "" {
		opts.Producer = ProducerDecisions
	}
	if opts.Producer == ProducerDecisions {
		if opts.Partial {
			return "", errors.New("partial transcripts cannot uncomment stages")
		}
		if c.isPrivacyPaused() {
			return "", errors.New("privacy paused")
		}
	}

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return "", errors.New("jscanvas is closed")
	}
	var found *CommentedStage
	for i := range c.head.stages {
		if c.head.stages[i].Name == want && c.stageEligibleLocked(c.head.stages[i]) {
			found = &c.head.stages[i]
			break
		}
	}
	if found == nil {
		c.mu.Unlock()
		return "", fmt.Errorf("commented stage %q not found on canvas", want)
	}
	if ref.SourceBlockID != "" && found.SourceBlockID != ref.SourceBlockID {
		c.mu.Unlock()
		return "", fmt.Errorf(
			"stage %q source block mismatch: got %q, want %q",
			want,
			ref.SourceBlockID,
			found.SourceBlockID,
		)
	}
	if ref.CodeHash != "" && found.CodeHash != ref.CodeHash {
		c.mu.Unlock()
		return "", fmt.Errorf("stage %q code hash mismatch", want)
	}
	if found.Uncommented || found.RunsExecuted >= found.MaxRuns {
		runs, maxRuns, by, execID := found.RunsExecuted, found.MaxRuns, found.UncommentedBy, found.ExecBlockID
		c.mu.Unlock()
		return "", fmt.Errorf("commented stage %q was already uncommented (%d/%d runs, last by %s %s)",
			want, runs, maxRuns, by, execID)
	}
	if opts.Producer == ProducerDecisions {
		if found.Risk != "low" {
			risk := found.Risk
			c.mu.Unlock()
			return "", fmt.Errorf(
				"decisions producer cannot execute stage %q with risk=%q (requires explicit [risk=low])",
				want,
				risk,
			)
		}
		if found.Withheld {
			c.mu.Unlock()
			return "", fmt.Errorf("stage %q is withheld from decisions after prior failure", want)
		}
	}

	var stageHostTools *HostTools
	if opts.Producer != ProducerDecisions {
		stageHostTools = opts.HostTools
	}
	spec := BlockSpec{
		Producer:              opts.Producer,
		Title:                 "uncomment:" + want,
		Code:                  found.Code,
		PersistBindings:       true,
		DryRun:                opts.DryRun,
		CommitGate:            opts.CommitGate,
		PointOnly:             opts.PointOnly || found.PointOnly,
		Goal:                  firstNonEmpty(found.Goal, opts.Goal),
		EpisodeID:             firstNonEmpty(found.EpisodeID, opts.EpisodeID),
		HostTools:             stageHostTools,
		ExpectedUserEditEpoch: opts.ExpectedUserEditEpoch,
		StopFor:               opts.StopFor,
		Context:               opts.Context,
		Seen:                  found.Seen,
	}
	id := c.enqueueLocked(spec, opts.Preempt)
	c.mu.Unlock()

	kind := "queued"
	if opts.Preempt {
		kind = "preempted"
	}
	c.emit(Event{Kind: kind, BlockID: id, Producer: spec.Producer, Status: StatusQueued, Timestamp: time.Now()})
	c.signalWake()
	return id, nil
}
