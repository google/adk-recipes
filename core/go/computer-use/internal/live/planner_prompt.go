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
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"google.golang.org/genai"

	"github.com/google/adk-recipes/core/go/computer-use/internal/jscanvas"
	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/core/go/computer-use/internal/recorder"
)

var (
	reCopyOrCutIntent = regexp.MustCompile(`(?i)\b(?:copy|cut)\b`)
	reDeicticWord     = regexp.MustCompile(`(?i)\b(?:this|that|here)\b`)
)

const plannerDirectAudioTurn0Prompt = "Listen to the attached user voice command while inspecting the current screenshot. If the audio is background noise, coughing, third-party chatter, or a bare acknowledgement filler (Okay, Nice, thanks, Cool, Hmm) with no action requested, respond ONLY with NOOP and call ZERO tools. Otherwise, execute the user's request immediately via run_js(...) (click, type, openUrl, hotkey, etc.) — set done=true on the final action when the entire request is satisfied."

const plannerTopicReplacedDirective = "[TOPIC REPLACED: Dismiss any modal, then your VERY FIRST editing step MUST click the document/editor, modHotkey(\"a\"), press(\"BackSpace\"), and type(...) the brand-new lines (explicitly including the requested topic keyword) BEFORE applying any formatting!]"

const plannerDecisionsVerifyMissedDirective = "[DECISIONS VERIFY: The last action did not visibly achieve the user's goal on screen — inspect the fresh screenshot carefully, aim directly at the clickable link/button text itself (not plain surrounding text or empty margins), or try a different approach. Act on the target directly in run_js or use openUrl(...); do NOT just wait.]"

const plannerDecisionsDriftAlertDirective = "[DECISIONS DRIFT ALERT: The screen appears stuck, obscured, or on the wrong window/tab — switch back to the target window/tab or recover before clicking further]"

const plannerRepeatReturnWarning = "[REPEAT RETURN WARNING: Pressing Return alone had no effect — the input/terminal likely only shows faint placeholder text or is empty. Click the input, call type(\"...\") inside run_js with the exact command/value, AND THEN press(\"Return\")!]"

const plannerAdviceOnlyVetoDirective = "[ACTION REQUIRED: Do NOT just give instructions or advice — execute the requested change directly on the desktop right now via run_js(...), or call infeasible(reason) inside run_js if the task is genuinely impossible.]"

func buildChecklistBounceDirective(openItems []string) string {
	var b strings.Builder
	fmt.Fprintf(
		&b,
		"[CHECKLIST STILL OPEN — DO NOT STOP: Your Canvas still has %d unchecked // [ ] item(s):",
		len(openItems),
	)
	for _, it := range openItems {
		b.WriteString("\n- // [ ] ")
		b.WriteString(it)
	}
	b.WriteString(
		"\nDo NOT stop mid-task to write a progress update or ask the user to finish manually. Keep acting via run_js right now until every remaining item is visually verified and ticked // [x] #id. If a shortcut or click did not work, try an alternate UI gesture (context menu, toolbar, drag or Alt/Ctrl-drag, handle resize, or scroll/zoom).]",
	)
	return b.String()
}

const plannerRepeatPivotNote = "[STUCK LOOP: Repeated identical action had no effect. Switch strategy immediately — use keyboard navigation, menu bar, different control, or terminal/CLI equivalent.]"

const plannerVisualStallPivotNote = "[VISUAL STALL PIVOT: Last 4 GUI clicks produced no visual change. STOP clicking the same region — switch immediately to await browserInspect(...) inside run_js, keyboard navigation, or inspect app/file state via read-only tools!]"

const plannerVisualLoopNote = "[VISUAL LOOP DETECTED: The screen returned to a previously visited visual state — stop oscillating, inspect the current layout carefully, and plan a fresh multi-step sequence toward the goal!]"

// plannerVisualStallPivotNoteNoBrowserInspect is used when browser_inspect is not declared for the turn.
const plannerVisualStallPivotNoteNoBrowserInspect = "[VISUAL STALL PIVOT: Last 4 GUI clicks produced no visual change. STOP clicking the same region — switch immediately to keyboard navigation, a different control, or inspect app/file state via read-only tools!]"

func isDirectAudioNOOP(text string) bool {
	trimmed := strings.TrimSpace(strings.Trim(strings.TrimSpace(text), ".,!?;:\"'`()[]"))
	return strings.EqualFold(trimmed, "NOOP") || strings.EqualFold(trimmed, "NO-OP")
}

func buildDirectAudioTurn0Text(hint string, pointOnly bool) string {
	var b strings.Builder
	if pointOnly {
		b.WriteString(
			"[POINT-ONLY MODE: call draw(...) and say(...) inside run_js only; do NOT click or mutate desktop state]\n",
		)
	}
	b.WriteString(plannerDirectAudioTurn0Prompt)
	if h := strings.TrimSpace(hint); h != "" {
		b.WriteString("\n[Local STT hint — verify against the attached audio]: ")
		b.WriteString(h)
	}
	return b.String()
}

const (
	turnWorkingMemoryMaxNotes          = 40
	turnWorkingMemoryMaxNoteKeyChars   = 120
	turnWorkingMemoryMaxNoteValueChars = 400
	turnWorkingMemoryArchiveMinChars   = 500
	turnWorkingMemoryRecallMaxChars    = 8000
	turnWorkingMemoryRichShellMinChars = 1500
)

type archivedDoc struct {
	ID         string
	CmdPreview string
	Content    string
	Bytes      int
}

type inlineImageAttachment struct {
	Path     string
	Page     int
	MIMEType string
	Data     []byte
}

type viewedFilePageKey struct {
	Path string
	Page int
}

func cleanViewFileKeyPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	return filepath.Clean(p)
}

// turnWorkingMemory stores durable per-turn key-value notes (saved via save_note)
// and archived run_shell stdout blobs > 500 chars (recalled via recall_doc) so
// extracted constraints and document reads survive long-horizon compaction.
type turnWorkingMemory struct {
	mu               sync.Mutex
	osworld          bool
	browserInspector BrowserInspector
	notes            map[string]string
	noteOrder        []string
	docArchive       map[string]archivedDoc
	docOrder         []string
	nextDocID        int
	pendingImages    []inlineImageAttachment
	viewedFilePages  map[viewedFilePageKey]bool
}

func isLikelyReadOnlyShellForCache(cmd string) bool {
	return isSafeCompoundReadOnlyShell(cmd)
}

var shellCompoundSepRe = regexp.MustCompile(`(\|\||&&|[;|])`)

// isSafeCompoundReadOnlyShell reports whether cmd is a read-only inspection
// command (including safe compound chains with ';', '&&', '|', '2>&1').
func isSafeCompoundReadOnlyShell(cmd string) bool {
	trimmed := strings.TrimSpace(cmd)
	if trimmed == "" || strings.ContainsAny(trimmed, "`\n") || strings.Contains(trimmed, "$(") {
		return false
	}
	// Reject any output redirection except benign `2>&1` or `2>/dev/null`.
	sanitized := strings.ReplaceAll(trimmed, "2>&1", " ")
	sanitized = strings.ReplaceAll(sanitized, "2>/dev/null", " ")
	if strings.ContainsAny(sanitized, "><") {
		return false
	}
	// Split on `;`, `&&`, `||`, `|` and validate every sub-command.
	parts := shellCompoundSepRe.Split(sanitized, -1)
	if len(parts) == 0 || len(parts) > 8 {
		return false
	}
	validCount := 0
	for _, seg := range parts {
		fields := strings.Fields(seg)
		if len(fields) == 0 {
			continue
		}
		validCount++
		base := filepath.Base(fields[0])
		switch base {
		case "find":
			for _, tok := range fields[1:] {
				if tok == "-delete" || tok == "-exec" || tok == "-execdir" || tok == "-ok" || tok == "-okdir" {
					return false
				}
			}
		case "sed":
			for _, tok := range fields[1:] {
				if tok == "-i" || strings.HasPrefix(tok, "-i") {
					return false
				}
			}
		case "sort":
			for _, tok := range fields[1:] {
				if tok == "-o" || strings.HasPrefix(tok, "-o") || tok == "--output" ||
					strings.HasPrefix(tok, "--output=") {
					return false
				}
			}
		case "ls",
			"cat",
			"head",
			"tail",
			"wc",
			"stat",
			"file",
			"pdfinfo",
			"pdftotext",
			"grep",
			"egrep",
			"fgrep",
			"pwd",
			"which",
			"echo",
			"printf",
			"cut",
			"tr",
			"true",
			"dirname",
			"basename",
			"realpath",
			"readlink",
			"df",
			"du",
			"uname",
			"printenv":
			// safe read-only command
		default:
			return false
		}
	}
	return validCount > 0
}

func (m *turnWorkingMemory) HasViewedFilePage(filePath string, page int) bool {
	if m == nil {
		return false
	}
	key := viewedFilePageKey{Path: cleanViewFileKeyPath(filePath), Page: page}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.viewedFilePages[key]
}

func (m *turnWorkingMemory) MarkViewedFilePage(filePath string, page int) {
	if m == nil {
		return
	}
	key := viewedFilePageKey{Path: cleanViewFileKeyPath(filePath), Page: page}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.viewedFilePages == nil {
		m.viewedFilePages = make(map[viewedFilePageKey]bool)
	}
	m.viewedFilePages[key] = true
}

func (m *turnWorkingMemory) ClearViewedFilePages() {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	clear(m.viewedFilePages)
}

func (m *turnWorkingMemory) AddPendingInlineImage(img inlineImageAttachment) {
	if m == nil || len(img.Data) == 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pendingImages = append(m.pendingImages, img)
}

func (m *turnWorkingMemory) DrainPendingInlineImages() []inlineImageAttachment {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.pendingImages) == 0 {
		return nil
	}
	out := m.pendingImages
	m.pendingImages = nil
	return out
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 || len(s) <= maxRunes {
		return s
	}
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes])
}

func (m *turnWorkingMemory) SaveNote(key, value string) (int, error) {
	key = strings.TrimSpace(key)
	if key == "" {
		return 0, errors.New("save_note requires non-empty key")
	}
	key = truncateRunes(key, turnWorkingMemoryMaxNoteKeyChars)
	value = truncateRunes(strings.TrimSpace(value), turnWorkingMemoryMaxNoteValueChars)

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.notes == nil {
		m.notes = make(map[string]string)
	}
	if _, exists := m.notes[key]; !exists {
		if len(m.noteOrder) >= turnWorkingMemoryMaxNotes {
			oldest := m.noteOrder[0]
			delete(m.notes, oldest)
			m.noteOrder = m.noteOrder[1:]
		}
		m.noteOrder = append(m.noteOrder, key)
	}
	m.notes[key] = value
	return len(m.noteOrder), nil
}

func (m *turnWorkingMemory) ArchiveDoc(command, stdout string) string {
	if len(stdout) <= turnWorkingMemoryArchiveMinChars {
		return ""
	}
	preview := strings.Join(strings.Fields(strings.TrimSpace(command)), " ")
	if len([]rune(preview)) > 60 {
		preview = truncateRunes(preview, 57) + "..."
	}
	if preview == "" {
		preview = "run_shell"
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.docArchive == nil {
		m.docArchive = make(map[string]archivedDoc)
	}
	m.nextDocID++
	id := fmt.Sprintf("doc#%d", m.nextDocID)
	m.docArchive[id] = archivedDoc{
		ID:         id,
		CmdPreview: preview,
		Content:    stdout,
		Bytes:      len(stdout),
	}
	m.docOrder = append(m.docOrder, id)
	return id
}

func (m *turnWorkingMemory) RecallDoc(id string) (archivedDoc, bool) {
	cleanID := strings.ToLower(strings.TrimSpace(id))
	if cleanID == "" {
		return archivedDoc{}, false
	}
	if !strings.HasPrefix(cleanID, "doc#") {
		if _, err := strconv.Atoi(cleanID); err == nil {
			cleanID = "doc#" + cleanID
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	doc, ok := m.docArchive[cleanID]
	return doc, ok
}

func (m *turnWorkingMemory) DocIDs() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]string, len(m.docOrder))
	copy(out, m.docOrder)
	return out
}

func (m *turnWorkingMemory) RenderNotesBlock() string {
	if m == nil {
		return ""
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.noteOrder) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("[WORKING MEMORY NOTES]")
	for _, k := range m.noteOrder {
		b.WriteString("\n- ")
		b.WriteString(k)
		b.WriteString(": ")
		b.WriteString(m.notes[k])
	}
	return b.String()
}

// RenderBlock renders all saved notes plus 1-line stubs for archived docs that
// are not present in keptDocIDs (dropped from the recent sliding window).
func (m *turnWorkingMemory) RenderBlock(keptDocIDs map[string]bool) string {
	if m == nil {
		return ""
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var droppedDocs []archivedDoc
	for _, id := range m.docOrder {
		if keptDocIDs != nil && keptDocIDs[id] {
			continue
		}
		if doc, ok := m.docArchive[id]; ok {
			droppedDocs = append(droppedDocs, doc)
		}
	}
	if len(m.noteOrder) == 0 && len(droppedDocs) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("[WORKING MEMORY & ARCHIVED DOCS]")
	if len(m.noteOrder) > 0 {
		b.WriteString("\nSaved notes:")
		for _, k := range m.noteOrder {
			b.WriteString("\n- ")
			b.WriteString(k)
			b.WriteString(": ")
			b.WriteString(m.notes[k])
		}
	}
	if len(droppedDocs) > 0 {
		b.WriteString("\nArchived docs:")
		for _, doc := range droppedDocs {
			fmt.Fprintf(
				&b,
				"\n- [%s: %s (%d B) — call await recallDoc(%q) inside run_js]",
				doc.ID,
				doc.CmdPreview,
				doc.Bytes,
				doc.ID,
			)
		}
	}
	return b.String()
}

func collectDocIDsInContents(contents []*genai.Content) map[string]bool {
	var found map[string]bool
	for _, c := range contents {
		if c == nil {
			continue
		}
		for _, p := range c.Parts {
			if p == nil || p.FunctionResponse == nil || p.FunctionResponse.Response == nil {
				continue
			}
			if rawID, ok := p.FunctionResponse.Response["doc_id"].(string); ok {
				if id := strings.ToLower(strings.TrimSpace(rawID)); id != "" {
					if found == nil {
						found = make(map[string]bool)
					}
					found[id] = true
				}
			}
			// run_js blocks return runShell output nested under result, logs or steps.
			if hostOut, _ := p.FunctionResponse.Response["host_tool_output"].(bool); hostOut {
				if raw, err := json.Marshal(p.FunctionResponse.Response); err == nil {
					for _, m := range reNestedDocID.FindAllSubmatch(raw, -1) {
						if id := strings.ToLower(strings.TrimSpace(string(m[1]))); id != "" {
							if found == nil {
								found = make(map[string]bool)
							}
							found[id] = true
						}
					}
				}
			}
		}
	}
	return found
}

var reNestedDocID = regexp.MustCompile(`"doc_id":"([^"\\]+)"`)

// hostToolOutputForHandoff keeps a bounded copy of shell and page output from a
// run_js block when history is flattened for another model, since
// summarizeJSBlock drops result payloads.
func hostToolOutputForHandoff(resp map[string]any) string {
	return hostToolOutputForHandoffWithScrub(resp, nil)
}

// hostToolOutputForHandoffWithScrub applies scrub (when non-nil) to each raw
// host-tool field before head+tail clipping so split credentials or PEM blocks
// are redacted before truncation can remove their delimiters.
func hostToolOutputForHandoffWithScrub(resp map[string]any, scrub func(string) string) string {
	if hostOut, _ := resp["host_tool_output"].(bool); !hostOut {
		return ""
	}
	var parts []string
	clip := func(v any, maxBytes int) string {
		if v == nil {
			return ""
		}
		var text string
		if sv, ok := v.(string); ok {
			text = sv
		} else if raw, err := json.Marshal(v); err == nil {
			text = string(raw)
		}
		if scrub != nil && text != "" {
			text = scrub(text)
		}
		if len(text) > maxBytes {
			text = truncateHeadTailUTF8Bytes(text, maxBytes)
		}
		return text
	}
	if t := clip(resp["result"], 3500); t != "" && t != "null" {
		parts = append(parts, "result="+t)
	}
	// Newest first, so clipping drops the oldest steps.
	steps := resp["steps"]
	if st, ok := steps.([]jscanvas.StepTrace); ok {
		rev := slices.Clone(st)
		slices.Reverse(rev)
		steps = rev
	}
	if t := clip(steps, 3500); t != "" && t != "null" {
		parts = append(parts, "steps_newest_first="+t)
	}
	if t := clip(resp["logs"], 1500); t != "" && t != "null" {
		parts = append(parts, "logs="+t)
	}
	if t := clip(resp["host_tool_error"], 1000); t != "" && t != "null" {
		parts = append(parts, "host_tool_error="+t)
	}
	return strings.Join(parts, " ")
}

func isBlankScreenInfeasibleReason(reason string) bool {
	low := strings.ToLower(reason)
	for _, kw := range []string{
		"blank",
		"completely black",
		"host is disconnected",
		"host appears to be disconnected",
		"cannot see any application",
		"can't see any application",
	} {
		if strings.Contains(low, kw) {
			return true
		}
	}
	return false
}

func isAtomicShortcutOrSimpleAction(goal string) bool {
	low := strings.ToLower(strings.TrimSpace(goal))
	if low == "" || len(low) > 160 || strings.Contains(low, " and ") || strings.Contains(low, " then ") {
		return false
	}
	hasReopenVerb := strings.Contains(low, "reopen") || strings.Contains(low, "re-open") ||
		strings.Contains(low, "restore")
	if hasReopenVerb && (strings.Contains(low, "closed tab") ||
		(strings.Contains(low, "tab") && strings.Contains(low, "closed")) ||
		(strings.Contains(low, "page") && strings.Contains(low, "closed"))) {
		return true
	}
	for _, phrase := range []string{
		"undo the last",
		"close this tab",
		"close the current tab",
	} {
		if strings.Contains(low, phrase) {
			return true
		}
	}
	return false
}

func isUnverifiedAppConfigRefusal(goal, reason string) bool {
	lowGoal := strings.ToLower(goal)
	lowReason := strings.ToLower(reason)
	for _, prohib := range []string{
		"without using any extension",
		"without extensions",
		"without launching",
		"using only",
	} {
		if strings.Contains(lowGoal, prohib) {
			return false
		}
	}
	for _, claim := range []string{
		"does not natively support",
		"doesn't natively support",
		"does not support",
		"doesn't support",
		"does not have a built-in",
		"no built-in",
		"requires an extension",
		"requires a third-party",
		"no setting",
		"no native",
	} {
		if strings.Contains(lowReason, claim) {
			return true
		}
	}
	return false
}

func shouldIncludeSandboxSudoContext(opts TurnOptions, lowClean string) bool {
	if strings.TrimSpace(opts.SandboxPassword) == "" {
		return false
	}
	if opts.DisablePointOnlyAutoDetect {
		return true
	}
	for _, kw := range []string{
		"sudo", "admin", "root", "password", "install", "apt", "dpkg",
		"systemctl", "service", "chmod", "chown", "/etc", "/usr", "system",
		"firewall", "ufw", "package", "driver", "kernel", "mount", "cron",
		"useradd", "passwd",
	} {
		if strings.Contains(lowClean, kw) {
			return true
		}
	}
	return false
}

type versionedToken struct {
	Raw     string
	Prefix  string
	Version string
}

var (
	// Matches hyphen/slash coded tokens like FIPS-140-3, ML-KEM-1024, SHA-256, HTTP/3, TLS-1.3.
	reVersionedHyphenToken = regexp.MustCompile(`\b([A-Za-z]{2,}(?:-[A-Za-z]{2,})*)[-/](\d+(?:[.-]\d+)*)\b`)
	// Matches space-separated name + dotted/hyphenated version or v-version like TLS 1.3, OAuth 2.1, FIPS 140-3, API v2.
	reVersionedSpaceToken = regexp.MustCompile(
		`\b([A-Za-z]{2,}(?:-[A-Za-z]{2,})*)\s+(?:[vV](\d+(?:[.-]\d+)*)|(\d+(?:[.-]\d+)+))\b`,
	)
	// Matches ALL-CAPS acronym + integer version like SOC 2, HTTP 3, WPA 3.
	reVersionedAcronymIntToken = regexp.MustCompile(`\b([A-Z]{2,}(?:-[A-Z]{2,})*)\s+(\d+)\b`)
)

var nonVersionTokenPrefixes = map[string]struct{}{
	"row": {}, "rows": {}, "line": {}, "lines": {}, "step": {}, "steps": {},
	"item": {}, "items": {}, "page": {}, "pages": {}, "slide": {}, "slides": {},
	"tab": {}, "tabs": {}, "col": {}, "column": {}, "columns": {},
	"section": {}, "part": {}, "number": {}, "num": {}, "count": {},
	"by": {}, "to": {}, "from": {}, "at": {}, "in": {}, "on": {}, "of": {},
	"for": {}, "with": {}, "or": {}, "no": {}, "up": {}, "us": {}, "uk": {},
	"eu": {}, "am": {}, "pm": {}, "id": {}, "around": {}, "about": {},
	"between": {}, "over": {}, "under": {}, "below": {}, "above": {},
	"within": {}, "after": {}, "before": {}, "every": {}, "first": {},
	"last": {}, "top": {}, "bottom": {}, "next": {}, "prev": {}, "previous": {},
	"wait": {}, "sleep": {}, "delay": {}, "click": {}, "scroll": {}, "drag": {},
	"set": {}, "size": {}, "width": {}, "height": {}, "font": {}, "price": {},
	"cost": {}, "total": {}, "limit": {}, "max": {}, "min": {}, "date": {},
	"time": {}, "day": {}, "days": {}, "month": {}, "year": {}, "hour": {},
	"hours": {}, "minute": {}, "minutes": {}, "second": {}, "seconds": {},
	"version": {}, "ver": {}, "tier": {}, "level": {}, "grade": {}, "phase": {},
	"wave": {}, "batch": {}, "group": {}, "list": {}, "box": {}, "card": {},
	"note": {}, "btn": {}, "button": {}, "option": {}, "choice": {}, "field": {},
	"input": {}, "cell": {}, "bar": {}, "chart": {}, "graph": {}, "plot": {},
	"frame": {}, "frames": {}, "clip": {}, "track": {}, "layer": {},
	"channel": {}, "port": {}, "slot": {}, "index": {}, "idx": {}, "qty": {},
	"amount": {}, "balance": {}, "rate": {}, "ratio": {}, "score": {},
	"percent": {}, "pct": {}, "px": {}, "ms": {}, "kb": {}, "mb": {}, "gb": {},
	"plus": {}, "minus": {}, "least": {}, "most": {}, "only": {}, "than": {},
	"is": {}, "are": {}, "be": {}, "as": {}, "and": {}, "the": {},
}

func extractVersionedTokens(text string) []versionedToken {
	if strings.TrimSpace(text) == "" {
		return nil
	}
	seen := make(map[string]struct{})
	var out []versionedToken
	add := func(raw, prefix, version string) {
		pLow := strings.ToLower(strings.TrimSpace(prefix))
		vLow := strings.ToLower(strings.TrimSpace(version))
		if pLow == "" || vLow == "" {
			return
		}
		if _, skip := nonVersionTokenPrefixes[pLow]; skip {
			return
		}
		key := pLow + "|" + vLow
		if _, dup := seen[key]; dup {
			return
		}
		seen[key] = struct{}{}
		out = append(out, versionedToken{Raw: strings.TrimSpace(raw), Prefix: pLow, Version: vLow})
	}
	for _, m := range reVersionedHyphenToken.FindAllStringSubmatch(text, -1) {
		add(m[0], m[1], m[2])
	}
	for _, m := range reVersionedSpaceToken.FindAllStringSubmatch(text, -1) {
		ver := m[2]
		if ver == "" {
			ver = m[3]
		}
		add(m[0], m[1], ver)
	}
	for _, m := range reVersionedAcronymIntToken.FindAllStringSubmatch(text, -1) {
		add(m[0], m[1], m[2])
	}
	return out
}

func promptHasMissingVersionedToken(prompt, axSummary string) bool {
	tokens := extractVersionedTokens(prompt)
	if len(tokens) == 0 {
		return false
	}
	lowAX := strings.ToLower(axSummary)
	for _, tok := range tokens {
		if !strings.Contains(lowAX, strings.ToLower(tok.Raw)) {
			return true
		}
	}
	return false
}

func containsPrefixWord(lowText, lowPrefix string) bool {
	if lowPrefix == "" {
		return false
	}
	idx := 0
	for idx < len(lowText) {
		pos := strings.Index(lowText[idx:], lowPrefix)
		if pos < 0 {
			return false
		}
		start := idx + pos
		end := start + len(lowPrefix)
		beforeOK := start == 0 || !isASCIIAlphaNum(lowText[start-1])
		afterOK := end == len(lowText) || !isASCIIAlphaNum(lowText[end])
		if beforeOK && afterOK {
			return true
		}
		idx = start + 1
	}
	return false
}

func isASCIIAlphaNum(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

func isMultiAttributeOrMultiGroupFormattingPrompt(low string) bool {
	hasFont := strings.Contains(low, "font")
	hasColor := strings.Contains(low, "color") || strings.Contains(low, "colour")
	hasStyle := strings.Contains(low, "bold") || strings.Contains(low, "italic") || strings.Contains(low, "underline")
	if (hasFont && hasColor) || (hasStyle && (hasFont || hasColor)) {
		return true
	}
	if (strings.Contains(low, "rows") || strings.Contains(low, "lines")) &&
		strings.Contains(low, " and ") &&
		(hasFont || hasColor || hasStyle) {
		return true
	}
	return false
}

func isAsyncSubmitPrompt(low string) bool {
	if isCopyOrCutIntent(low) {
		return false
	}
	for _, kw := range []string{"save", "submit", "confirm"} {
		if strings.Contains(low, kw) {
			return true
		}
	}
	return false
}

func isLineFormattingPrompt(low string) bool {
	for _, kw := range []string{
		"font", "color", "colour", "highlight", "alignment", "margin", "spacing",
	} {
		if strings.Contains(low, kw) {
			return true
		}
	}
	hasLineTarget := strings.Contains(low, "line") ||
		strings.Contains(low, "row") ||
		strings.Contains(low, "textbox") ||
		strings.Contains(low, "text box") ||
		strings.Contains(low, "slide") ||
		strings.Contains(low, "paragraph")
	if !hasLineTarget {
		return false
	}
	for _, kw := range []string{"bigger", "larger", "smaller", "bold", "italic", "underline"} {
		if strings.Contains(low, kw) {
			return true
		}
	}
	return false
}

func isTypingOrTextEditPrompt(low string) bool {
	if isCopyOrCutIntent(low) {
		return false
	}
	for _, kw := range []string{
		"write", "type", "extend", "add", "continue", "insert", "append",
		"compose", "longer", "more lines", "more rows", "poem", "paragraph",
		"rename", "title", "update", "change", "replace", "edit", "tweak",
		"modify", "set",
	} {
		if strings.Contains(low, kw) {
			return true
		}
	}
	return false
}

func isFormOrMultiPhasePrompt(low string) bool {
	if isCopyOrCutIntent(low) {
		return false
	}
	for _, kw := range []string{
		"dropdown", "switch", "tab", "reply", "submit", "save",
		"send ", "add a ", "add an ", "create a ", "create an ",
		"execute", "run ", "terminal", "script",
	} {
		if strings.Contains(low, kw) {
			return true
		}
	}
	if strings.Contains(low, "from ") && strings.Contains(low, " to ") {
		return true
	}
	if strings.Contains(low, "new ") {
		for _, noun := range []string{"task", "issue", "event", "ticket", "note", "item", "card", "message", "email"} {
			if strings.Contains(low, noun) {
				return true
			}
		}
	}
	return false
}

func buildStableTurn0Text(originalGoal string, pointOnly bool) string {
	var b strings.Builder
	if pointOnly {
		b.WriteString(
			"[POINT-ONLY MODE: call draw(...) and say(...) inside run_js only; do NOT click or mutate desktop state]\n",
		)
	}
	b.WriteString("Original user goal: ")
	b.WriteString(originalGoal)
	return b.String()
}

// compactLongHorizonContents keeps contents strictly O(1) bounded for 100+ step
// runs while maximizing implicit prompt prefix caching:
//   - Compacts in discrete blocks: triggers when exceeding maxStepPairs (6) and
//     trims down to plannerCompactTargetPairs (3) pairs so the next 3 steps
//     reuse an unchanged prefix.
//   - Keeps Turn 0 strictly byte-stable (original goal + point-only flag ONLY);
//     injects volatile SessionContext and plan progress into the newest user message.
func compactLongHorizonContents(
	contents []*genai.Content,
	maxStepPairs int,
	originalGoal string,
	pointOnly bool,
	renderedCtx string,
	planProgress string,
) []*genai.Content {
	return compactLongHorizonContentsWithWindow(
		contents,
		maxStepPairs,
		plannerCompactTargetPairs,
		plannerMaxRetainedFrames,
		originalGoal,
		pointOnly,
		renderedCtx,
		planProgress,
	)
}

func compactLongHorizonContentsWithWindow(
	contents []*genai.Content,
	maxStepPairs int,
	targetPairs int,
	maxRetainedFrames int,
	originalGoal string,
	pointOnly bool,
	renderedCtx string,
	planProgress string,
) []*genai.Content {
	return compactLongHorizonContentsWithMemory(
		contents,
		maxStepPairs,
		targetPairs,
		maxRetainedFrames,
		originalGoal,
		pointOnly,
		renderedCtx,
		planProgress,
		nil,
	)
}

func compactLongHorizonContentsWithMemory(
	contents []*genai.Content,
	maxStepPairs int,
	targetPairs int,
	maxRetainedFrames int,
	originalGoal string,
	pointOnly bool,
	renderedCtx string,
	planProgress string,
	workingMem *turnWorkingMemory,
) []*genai.Content {
	if maxStepPairs < 1 {
		maxStepPairs = 1
	}
	maxEntries := 1 + maxStepPairs*2
	if len(contents) <= maxEntries {
		return contents
	}
	if targetPairs <= 0 {
		targetPairs = plannerCompactTargetPairs
	}
	if targetPairs > maxStepPairs {
		targetPairs = maxStepPairs
	}
	if targetPairs < 1 {
		targetPairs = 1
	}
	if maxRetainedFrames < 1 {
		maxRetainedFrames = plannerMaxRetainedFrames
	}
	tailStart := len(contents) - targetPairs*2
	// Ensure strict alternating RoleUser (byte-stable Turn 0) -> RoleModel -> RoleUser...
	for tailStart < len(contents) && (contents[tailStart] == nil || contents[tailStart].Role != genai.RoleModel) {
		tailStart++
	}

	var pinned *genai.Content
	if len(contents) > 0 && contents[0] != nil && contents[0].Role == genai.RoleUser {
		// Pin Turn 0 directly so Direct-Audio WAV parts, Step-0 screenshot, and prompt-cache prefix stay intact.
		pinned = contents[0]
	} else {
		pinned = &genai.Content{
			Role:  genai.RoleUser,
			Parts: []*genai.Part{genai.NewPartFromText(buildStableTurn0Text(originalGoal, pointOnly))},
		}
	}
	compacted := make([]*genai.Content, 0, 1+len(contents)-tailStart)
	compacted = append(compacted, pinned)
	compacted = append(compacted, contents[tailStart:]...)
	compacted = repairCompactedTurns(compacted)
	dropCompactedContext(compacted[1:])

	// Inject volatile SessionContext, plan state, and durable working memory into
	// the newest RoleUser message so Turn 0 stays 100% byte-stable for implicit
	// prompt prefix caching.
	var volatile strings.Builder
	if renderedCtx != "" {
		volatile.WriteString(renderedCtx)
	}
	if planProgress != "" {
		if volatile.Len() > 0 {
			volatile.WriteByte('\n')
		}
		volatile.WriteString(planProgress)
		volatile.WriteString(
			"\n[PLAN ALREADY ACTIVE: Continue the Canvas PLAN; do not redo finished items. Never stop mid-task to write a progress update or ask the user to finish manually while unchecked // [ ] items remain; if one UI gesture fails, try an alternate UI mechanism (context menu, toolbar, drag/Alt-drag, handle resize, or zoom/scroll).]",
		)
	}
	if workingMem != nil {
		var keptDocs map[string]bool
		if len(compacted) > 1 {
			keptDocs = collectDocIDsInContents(compacted[1:])
		}
		if wmBlock := workingMem.RenderBlock(keptDocs); wmBlock != "" {
			if volatile.Len() > 0 {
				volatile.WriteByte('\n')
			}
			volatile.WriteString(wmBlock)
		}
	}
	if volatile.Len() > 0 && len(compacted) > 1 {
		lastIdx := len(compacted) - 1
		if compacted[lastIdx] != nil && compacted[lastIdx].Role == genai.RoleUser {
			cp := *compacted[lastIdx]
			cp.Parts = append(
				append([]*genai.Part(nil), compacted[lastIdx].Parts...),
				genai.NewPartFromText(compactedContextHeader+volatile.String()),
			)
			compacted[lastIdx] = &cp
		}
	}

	pruneOlderFrames(compacted, maxRetainedFrames)
	return compacted
}

const (
	// compactedContextHeader tags the volatile block so the next compaction can replace it.
	compactedContextHeader = "[CONTEXT REFRESH]\n"
	olderFrameOmitted      = "[older frame omitted]"
)

// dropCompactedContext removes blocks injected by earlier compactions; a stale
// plan, Canvas or ledger would contradict the fresh one.
func dropCompactedContext(contents []*genai.Content) {
	stale := func(p *genai.Part) bool { return p != nil && strings.HasPrefix(p.Text, compactedContextHeader) }
	for i, c := range contents {
		if c != nil && slices.ContainsFunc(c.Parts, stale) {
			cp := *c
			cp.Parts = slices.DeleteFunc(slices.Clone(c.Parts), stale)
			contents[i] = &cp
		}
	}
}

// droppedStepLedger lists the steps a compaction is about to drop, oldest first.
func droppedStepLedger(history []string, keptPairs int) string {
	n := len(history) - keptPairs
	if n <= 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("Earlier steps no longer shown (do not repeat completed ones):")
	for _, e := range history[:n] {
		b.WriteString("\n- ")
		if strings.Contains(e, "(ok=false") {
			b.WriteString("FAILED: ")
		}
		b.WriteString(truncateUTF8Bytes(e, 220))
	}
	return b.String()
}

func hasControlsBlock(c *genai.Content) bool {
	return c != nil && slices.ContainsFunc(c.Parts, func(p *genai.Part) bool {
		return p != nil && strings.HasPrefix(p.Text, sessionContextUntrustedFence+"\nControls: ")
	})
}

func contentHasFunctionCall(c *genai.Content) bool {
	if c == nil {
		return false
	}
	for _, p := range c.Parts {
		if p != nil && p.FunctionCall != nil {
			return true
		}
	}
	return false
}

func contentHasFunctionResponse(c *genai.Content) bool {
	if c == nil {
		return false
	}
	for _, p := range c.Parts {
		if p != nil && p.FunctionResponse != nil {
			return true
		}
	}
	return false
}

func stripFunctionResponseParts(c *genai.Content) *genai.Content {
	if c == nil {
		return nil
	}
	kept := make([]*genai.Part, 0, len(c.Parts))
	for _, p := range c.Parts {
		if p != nil && p.FunctionResponse == nil {
			kept = append(kept, p)
		}
	}
	if len(kept) == 0 {
		return nil
	}
	cp := *c
	cp.Parts = kept
	return &cp
}

// repairCompactedTurns enforces strict Gemini Live/GenerateContent turn invariants
// after compaction while keeping Turn 0 untouched and byte-stable:
//   - Strict alternating RoleUser -> RoleModel -> RoleUser ... -> RoleUser.
//   - Every RoleModel with FunctionCall is immediately followed by RoleUser with FunctionResponse.
//   - Every RoleUser with FunctionResponse is immediately preceded by RoleModel with FunctionCall.
func repairCompactedTurns(compacted []*genai.Content) []*genai.Content {
	if len(compacted) <= 1 {
		return compacted
	}
	out := make([]*genai.Content, 0, len(compacted))
	out = append(out, compacted[0]) // Turn 0 stays 100% byte-stable.

	for i := 1; i < len(compacted); i++ {
		c := compacted[i]
		if c == nil || len(c.Parts) == 0 {
			continue
		}
		prev := out[len(out)-1]
		switch c.Role {
		case genai.RoleModel:
			if prev.Role == genai.RoleModel {
				// Avoid adjacent RoleModel turns (prefer the newer non-orphaned turn).
				if contentHasFunctionCall(prev) {
					out = out[:len(out)-1]
				} else {
					continue
				}
			}
			// If this model turn has FunctionCall, it MUST be immediately followed by a RoleUser FunctionResponse.
			if contentHasFunctionCall(c) {
				if i+1 >= len(compacted) || compacted[i+1] == nil || compacted[i+1].Role != genai.RoleUser ||
					!contentHasFunctionResponse(compacted[i+1]) {
					continue
				}
			}
			out = append(out, c)
		case genai.RoleUser:
			if contentHasFunctionResponse(c) {
				// FunctionResponse MUST immediately follow a RoleModel with FunctionCall.
				if prev.Role != genai.RoleModel || !contentHasFunctionCall(prev) {
					c = stripFunctionResponseParts(c)
					if c == nil {
						continue
					}
				}
			}
			if prev.Role == genai.RoleUser {
				// Never mutate Turn 0 (index 0); drop orphaned duplicate user message immediately after Turn 0.
				if len(out) == 1 {
					continue
				}
				cp := *prev
				cp.Parts = append(append([]*genai.Part(nil), prev.Parts...), c.Parts...)
				out[len(out)-1] = &cp
				continue
			}
			out = append(out, c)
		}
	}

	// Never leave a dangling trailing RoleModel turn (must end on RoleUser).
	for len(out) > 1 && out[len(out)-1].Role != genai.RoleUser {
		out = out[:len(out)-1]
	}
	return out
}

// pruneDynamicFramesKeepLatest strips ALL historical InlineData image parts
// (including Turn 0's stale frame) except the single newest screenshot so live
// ticking screens keep a flat ~1.8-2.4k prompt token budget without stale positions.
func pruneDynamicFramesKeepLatest(contents []*genai.Content) {
	lastImgContentIdx := -1
	for i := len(contents) - 1; i >= 0; i-- {
		if contents[i] == nil {
			continue
		}
		for _, p := range contents[i].Parts {
			if p != nil && p.InlineData != nil && strings.HasPrefix(p.InlineData.MIMEType, "image/") {
				lastImgContentIdx = i
				break
			}
		}
		if lastImgContentIdx >= 0 {
			break
		}
	}
	if lastImgContentIdx < 0 {
		return
	}
	for i := 0; i < lastImgContentIdx; i++ {
		c := contents[i]
		if c == nil {
			continue
		}
		hasImg := false
		for _, p := range c.Parts {
			if p != nil && p.InlineData != nil && strings.HasPrefix(p.InlineData.MIMEType, "image/") {
				hasImg = true
				break
			}
		}
		if !hasImg {
			continue
		}
		filtered := make([]*genai.Part, 0, len(c.Parts))
		for _, p := range c.Parts {
			if p != nil && p.InlineData != nil && strings.HasPrefix(p.InlineData.MIMEType, "image/") {
				continue
			}
			filtered = append(filtered, p)
		}
		if len(filtered) == 0 {
			filtered = append(filtered, genai.NewPartFromText("[earlier dynamic frame omitted]"))
		}
		cp := *c
		cp.Parts = filtered
		contents[i] = &cp
	}
}

func isViewFileInlineImagePart(parts []*genai.Part, idx int) bool {
	if idx < 0 || idx+1 >= len(parts) {
		return false
	}
	next := parts[idx+1]
	return next != nil && strings.HasPrefix(next.Text, viewFileInlineImageMarker)
}

// framePruneTarget returns the hysteresis low-water image count for
// maxRetainedFrames (23 -> 15 on standard/long turns aligned with 23 -> 15
// step-pair compaction so 15-23 step turns suffer zero mid-window image-eviction
// KV busts; 1 -> 1 on dynamic screens).
func framePruneTarget(maxRetainedFrames int) int {
	if maxRetainedFrames <= 1 {
		return maxRetainedFrames
	}
	target := plannerFramePruneTarget
	if maxRetainedFrames < plannerMaxRetainedFrames {
		target = maxRetainedFrames - 4
	}
	if target < 2 {
		target = 2
	}
	if target > maxRetainedFrames {
		target = maxRetainedFrames
	}
	return target
}

// countIntermediateImages counts InlineData image parts in contents[1..N-1]
// (excluding Turn 0) so chunked hysteresis pruning can skip mutation completely
// while the retained frame count is within budget.
func countIntermediateImages(contents []*genai.Content) int {
	n := 0
	for i := 1; i < len(contents); i++ {
		c := contents[i]
		if c == nil {
			continue
		}
		for _, p := range c.Parts {
			if p != nil && p.InlineData != nil && strings.HasPrefix(strings.ToLower(p.InlineData.MIMEType), "image/") {
				n++
			}
		}
	}
	return n
}

// pruneOlderFrames strips InlineData image parts from intermediate entries
// (indices 1..N-1), ALWAYS preserving Turn 0's initial screenshot (byte-stable
// for implicit prompt caching and cross-tab reference!) plus the newest keep
// screenshots while capping view_file inline images to the latest 4.
func pruneOlderFrames(contents []*genai.Content, keep int) {
	if keep < 0 {
		keep = 0
	}
	seen := 0
	seenViewFile := 0
	for i := len(contents) - 1; i >= 1; i-- {
		c := contents[i]
		if c == nil || len(c.Parts) == 0 {
			continue
		}
		var replaced []*genai.Part
		for j := len(c.Parts) - 1; j >= 0; j-- {
			p := c.Parts[j]
			if p != nil && p.InlineData != nil && strings.HasPrefix(strings.ToLower(p.InlineData.MIMEType), "image/") {
				if isViewFileInlineImagePart(c.Parts, j) {
					seenViewFile++
					if seenViewFile > plannerMaxRetainedViewFileImages || seen+1 > keep {
						if replaced == nil {
							replaced = make([]*genai.Part, len(c.Parts))
							copy(replaced, c.Parts)
						}
						replaced[j] = genai.NewPartFromText("[older view_file image omitted]")
						continue
					}
					seen++
					continue
				}
				seen++
				if seen > keep {
					if replaced == nil {
						replaced = make([]*genai.Part, len(c.Parts))
						copy(replaced, c.Parts)
					}
					replaced[j] = genai.NewPartFromText(olderFrameOmitted)
				}
			}
		}
		if replaced != nil {
			cp := *c
			cp.Parts = replaced
			contents[i] = &cp
		}
	}
}

func summarizePlannerAction(kind protocol.ActionKind, args map[string]any, refLabel string) string {
	switch kind {
	case protocol.ActionClick,
		protocol.ActionDoubleClick,
		protocol.ActionTripleClick,
		protocol.ActionRightClick,
		protocol.ActionHover:
		x, _ := anyToInt(args["x"])
		y, _ := anyToInt(args["y"])
		if refLabel != "" {
			return fmt.Sprintf("%q (%d,%d)", refLabel, x, y)
		}
		return fmt.Sprintf("(%d,%d)", x, y)
	case protocol.ActionDrag:
		x, _ := anyToInt(args["x"])
		y, _ := anyToInt(args["y"])
		tx, _ := anyToInt(args["to_x"])
		ty, _ := anyToInt(args["to_y"])
		return fmt.Sprintf("(%d,%d)->(%d,%d)", x, y, tx, ty)
	case protocol.ActionScroll:
		dx, _ := anyToInt(args["dx"])
		dy, _ := anyToInt(args["dy"])
		return fmt.Sprintf("dx=%d dy=%d", dx, dy)
	case protocol.ActionTypeText:
		txt, _ := args["text"].(string)
		return fmt.Sprintf("len=%d", len(txt))
	case protocol.ActionPressKey:
		k, _ := args["key"].(string)
		return k
	case protocol.ActionHotkey:
		if ks, ok := args["keys"].([]string); ok && len(ks) > 0 {
			return strings.Join(ks, "+")
		}
	case protocol.ActionOpenApp:
		app, _ := args["app"].(string)
		return app
	case protocol.ActionOpenURL:
		raw, _ := args["url"].(string)
		return sanitizeContextURLHost(raw)
	case protocol.ActionWaitForChange:
		x, _ := anyToInt(args["x"])
		y, _ := anyToInt(args["y"])
		return fmt.Sprintf("(%d,%d)", x, y)
	case protocol.ActionRunShell:
		cmd := strings.TrimSpace(argString(args, "command"))
		if len(cmd) > 48 {
			cmd = cmd[:48] + "..."
		}
		return cmd
	case protocol.ActionViewFile:
		p := strings.TrimSpace(argString(args, "path"))
		page := argInt(args, "page")
		if page <= 0 {
			page = 1
		}
		if len(p) > 48 {
			p = "..." + p[len(p)-45:]
		}
		return fmt.Sprintf("%s p.%d", p, page)
	}
	return ""
}

func hasDeicticReference(text string) bool {
	return reDeicticWord.MatchString(text)
}

func isTopicReplacementTurn(lowClean string, supersededGoal string) bool {
	trimmed := strings.TrimSpace(lowClean)
	if trimmed == "" {
		return false
	}
	if strings.TrimSpace(supersededGoal) != "" {
		return true
	}
	for _, cue := range []string{"actually", "wait, no", "wait no", "instead"} {
		if strings.HasPrefix(trimmed, cue) {
			return true
		}
	}
	return false
}

func summarizeToolForHistory(name string, args, out map[string]any) string {
	switch name {
	case "run_shell":
		cmd := strings.TrimSpace(argString(args, "command"))
		if len(cmd) > 48 {
			cmd = cmd[:48] + "..."
		}
		if ec, ok := anyToInt(out["exit_code"]); ok {
			return fmt.Sprintf("run_shell(%q -> exit=%d)", cmd, ec)
		}
		return fmt.Sprintf("run_shell(%q)", cmd)
	case "view_file":
		p := strings.TrimSpace(argString(args, "path"))
		page := argInt(args, "page")
		if page <= 0 {
			page = 1
		}
		if len(p) > 48 {
			p = "..." + p[len(p)-45:]
		}
		return fmt.Sprintf("view_file(%q, page=%d)", p, page)
	case "save_note":
		return fmt.Sprintf("save_note(%q)", strings.TrimSpace(argString(args, "key")))
	case "recall_doc":
		return fmt.Sprintf("recall_doc(%q)", strings.TrimSpace(argString(args, "id")))
	case "ask_user":
		q := strings.TrimSpace(argString(args, "question"))
		if len(q) > 48 {
			q = q[:48] + "..."
		}
		return fmt.Sprintf("ask_user(%q)", q)
	case "wait_seconds":
		sec, _ := anyToInt(out["waited_s"])
		return fmt.Sprintf("wait_seconds(%ds)", sec)
	case "run_js", "uncomment_stage":
		return summarizeJSBlock(name, args, out, 240)
	default:
		return name
	}
}

func collapseSingleLineRunes(s string, maxRunes int) string {
	clean := strings.Join(strings.Fields(s), " ")
	if maxRunes <= 0 {
		return clean
	}
	r := []rune(clean)
	if len(r) <= maxRunes {
		return clean
	}
	if maxRunes <= 1 {
		return string(r[:maxRunes])
	}
	return strings.TrimSpace(string(r[:maxRunes-1])) + "…"
}

func appendSpokenReplyNote(base, spoken string) string {
	clean := collapseSingleLineRunes(recorder.ScrubSecrets(spoken), 220)
	if clean == "" {
		return base
	}
	note := fmt.Sprintf("Assistant said: %q", clean)
	if strings.TrimSpace(base) == "" {
		return note
	}
	return base + "; " + note
}

func extractAnyStringSlice(v any) []string {
	switch s := v.(type) {
	case []string:
		out := make([]string, 0, len(s))
		for _, item := range s {
			if t := strings.TrimSpace(item); t != "" {
				out = append(out, t)
			}
		}
		return out
	case []any:
		out := make([]string, 0, len(s))
		for _, item := range s {
			if str, ok := item.(string); ok {
				if t := strings.TrimSpace(str); t != "" {
					out = append(out, t)
				}
			}
		}
		return out
	default:
		return nil
	}
}

// summarizeJSCalls lists executed OS calls so step history names what run_js did.
func summarizeJSCalls(traces []jscanvas.ActionTrace, maxBytes int) string {
	if len(traces) == 0 {
		return ""
	}
	if maxBytes <= 0 {
		maxBytes = 160
	}
	parts := make([]string, 0, len(traces))
	for _, tr := range traces {
		op := strings.TrimSpace(tr.Op)
		var target string
		switch tr.Status {
		case "blocked", "secure_input", "denied", "awaiting_user", "pre_action_blocked":
		default:
			target = strings.TrimSpace(recorder.ScrubSecrets(tr.Target))
		}
		p := strings.TrimSpace(op + " " + target)
		if !tr.OK {
			if p != "" {
				p += " FAILED"
			} else {
				p = "FAILED"
			}
		}
		if p != "" {
			parts = append(parts, p)
		}
	}
	s := strings.Join(parts, "; ")
	if len(s) <= maxBytes {
		return s
	}
	const sep = " ... "
	if maxBytes <= len(sep)+2 {
		return truncateUTF8Bytes(s, maxBytes)
	}
	headCap := (maxBytes - len(sep)) / 2
	tailCap := maxBytes - len(sep) - headCap
	head := truncateUTF8Bytes(s, headCap)
	tailStart := len(s) - tailCap
	for tailStart < len(s) && !utf8.RuneStart(s[tailStart]) {
		tailStart++
	}
	tail := strings.TrimSpace(s[tailStart:])
	if head == "" {
		return tail
	}
	if tail == "" {
		return head
	}
	return head + sep + tail
}

func extractJSStepTraces(v any) []jscanvas.StepTrace {
	switch s := v.(type) {
	case []jscanvas.StepTrace:
		return s
	case []any:
		out := make([]jscanvas.StepTrace, 0, len(s))
		for _, item := range s {
			switch t := item.(type) {
			case jscanvas.StepTrace:
				out = append(out, t)
			case map[string]any:
				st := jscanvas.StepTrace{
					Name:   strings.TrimSpace(argString(t, "name")),
					Error:  strings.TrimSpace(argString(t, "error")),
					Result: t["result"],
				}
				if okVal, ok := t["ok"].(bool); ok {
					st.OK = okVal
				}
				if ms, ok := t["elapsed_ms"].(float64); ok {
					st.ElapsedMs = ms
				}
				if st.Name != "" || st.Error != "" {
					out = append(out, st)
				}
			}
		}
		return out
	default:
		return nil
	}
}

// summarizeJSBlock renders a compact, scrubbed summary of a run_js or
// uncomment_stage execution (title/stage, actions, status, vc, said before
// steps/logs, store_keys), capped cleanly to maxBytes.
func summarizeJSBlock(name string, args, out map[string]any, maxBytes int) string {
	if maxBytes <= 0 {
		maxBytes = 240
	}
	stage := truncateUTF8Bytes(
		collapseSingleLineRunes(
			recorder.ScrubSecrets(firstNonEmpty(argString(args, "stage"), argString(out, "stage"))),
			48,
		),
		54,
	)
	title := truncateUTF8Bytes(
		collapseSingleLineRunes(
			recorder.ScrubSecrets(firstNonEmpty(argString(args, "title"), argString(out, "title"))),
			48,
		),
		54,
	)
	header := name
	if name == "uncomment_stage" && stage != "" {
		header = fmt.Sprintf("%s(%q)", name, stage)
	} else if title != "" {
		header = fmt.Sprintf("%s(%q)", name, title)
	} else if stage != "" {
		header = fmt.Sprintf("%s(%q)", name, stage)
	}

	tokens := []string{header}
	if out != nil {
		if n, ok := anyToInt(out["actions_executed"]); ok {
			tokens = append(tokens, fmt.Sprintf("actions=%d", n))
		}
		if st := collapseSingleLineRunes(argString(out, "status"), 24); st != "" {
			tokens = append(tokens, "status="+st)
		} else if okVal, has := out["ok"]; has {
			tokens = append(tokens, fmt.Sprintf("ok=%v", okVal))
		}
		if vcVal, has := out["visual_change"]; has {
			tokens = append(tokens, fmt.Sprintf("vc=%v", vcVal))
		}
		if errStr := truncateUTF8Bytes(
			collapseSingleLineRunes(recorder.ScrubSecrets(argString(out, "error")), 60),
			64,
		); errStr != "" {
			tokens = append(tokens, fmt.Sprintf("err=%q", errStr))
		}

		// Place said= before steps/logs so 220-char StepSummary caps never drop speech.
		if spoken := extractAnyStringSlice(out["spoken"]); len(spoken) > 0 {
			scrubbed := make([]string, 0, len(spoken))
			for _, s := range spoken {
				if clean := collapseSingleLineRunes(recorder.ScrubSecrets(s), 100); clean != "" {
					scrubbed = append(scrubbed, clean)
				}
			}
			if len(scrubbed) > 0 {
				saidMax := 100
				if maxBytes >= 360 {
					saidMax = 140
				}
				tokens = append(
					tokens,
					fmt.Sprintf("said=%q", collapseSingleLineRunes(strings.Join(scrubbed, " | "), saidMax)),
				)
			}
		}

		sectionCap := maxBytes / 4
		if sectionCap < 48 {
			sectionCap = 48
		}
		if traces := extractJSStepTraces(out["steps"]); len(traces) > 0 {
			items := make([]string, 0, len(traces))
			for _, tr := range traces {
				sn := collapseSingleLineRunes(recorder.ScrubSecrets(tr.Name), 32)
				if sn == "" {
					sn = "step"
				}
				if tr.OK {
					items = append(items, sn+":ok")
				} else if tr.Error != "" {
					items = append(
						items,
						fmt.Sprintf("%s:err(%s)", sn, collapseSingleLineRunes(recorder.ScrubSecrets(tr.Error), 24)),
					)
				} else {
					items = append(items, sn+":err")
				}
			}
			if len(items) > 0 {
				tokens = append(tokens, "steps=["+truncateUTF8Bytes(strings.Join(items, ","), sectionCap)+"]")
			}
		}
		if logs := extractAnyStringSlice(out["logs"]); len(logs) > 0 {
			scrubbed := make([]string, 0, len(logs))
			for _, l := range logs {
				if clean := collapseSingleLineRunes(recorder.ScrubSecrets(l), 48); clean != "" {
					scrubbed = append(scrubbed, clean)
				}
			}
			if len(scrubbed) > 0 {
				tokens = append(tokens, "logs=["+truncateUTF8Bytes(strings.Join(scrubbed, "; "), sectionCap)+"]")
			}
		}
		if keys := extractAnyStringSlice(out["store_keys"]); len(keys) > 0 {
			scrubbed := make([]string, 0, len(keys))
			for _, k := range keys {
				if clean := collapseSingleLineRunes(recorder.ScrubSecrets(k), 32); clean != "" {
					scrubbed = append(scrubbed, clean)
				}
			}
			if len(scrubbed) > 0 {
				tokens = append(tokens, "store_keys=["+truncateUTF8Bytes(strings.Join(scrubbed, ","), sectionCap)+"]")
			}
		}
	}
	return truncateUTF8Bytes(strings.Join(tokens, " "), maxBytes)
}

func isCopyOrCutIntent(prompt string) bool {
	return reCopyOrCutIntent.MatchString(prompt)
}

func isInlineImagePart(p *genai.Part) bool {
	return p != nil && p.InlineData != nil &&
		strings.HasPrefix(strings.ToLower(p.InlineData.MIMEType), "image/")
}

// replaceFramePart replaces the first non-view_file image part in a shallow
// copy of parts with jpeg, or appends a new JPEG part if none exists.
func replaceFramePart(parts []*genai.Part, jpeg []byte) []*genai.Part {
	out := make([]*genai.Part, len(parts), len(parts)+1)
	copy(out, parts)
	if len(jpeg) == 0 {
		return out
	}
	for i, p := range out {
		if isInlineImagePart(p) && !isViewFileInlineImagePart(out, i) {
			out[i] = genai.NewPartFromBytes(jpeg, "image/jpeg")
			return out
		}
	}
	return append(out, genai.NewPartFromBytes(jpeg, "image/jpeg"))
}

// refreshTrailingFrame attaches a fresh screenshot and optional note to
// contents without creating adjacent RoleUser turns or mutating turns already
// sent to the model (indices < sent).
func refreshTrailingFrame(contents []*genai.Content, sent int, jpeg []byte, note string) []*genai.Content {
	if len(jpeg) == 0 && strings.TrimSpace(note) == "" {
		return contents
	}
	n := len(contents)
	if n > 0 && contents[n-1] != nil && contents[n-1].Role == genai.RoleUser {
		out := make([]*genai.Content, n)
		copy(out, contents)
		cp := *contents[n-1]
		if n > sent {
			// Trailing RoleUser turn is unsent: replace its frame in place (on a copied slice).
			parts := make([]*genai.Part, len(contents[n-1].Parts), len(contents[n-1].Parts)+2)
			copy(parts, contents[n-1].Parts)
			if len(jpeg) > 0 {
				// Handoff/flattened turns lead with [initial_img, current_img, ...]:
				// replace the last non-view_file image in the leading run so the initial
				// Step-0 reference frame stays intact.
				leadImgCount := 0
				lastLeadImg := -1
				for i, p := range parts {
					if !isInlineImagePart(p) {
						break
					}
					if !isViewFileInlineImagePart(parts, i) {
						leadImgCount++
						lastLeadImg = i
					}
				}
				if leadImgCount >= 2 && lastLeadImg >= 0 {
					parts[lastLeadImg] = genai.NewPartFromBytes(jpeg, "image/jpeg")
				} else {
					parts = replaceFramePart(parts, jpeg)
				}
			}
			if note != "" {
				parts = append(parts, genai.NewPartFromText(note))
			}
			cp.Parts = parts
		} else {
			// Trailing RoleUser turn was already sent: append-only so sent parts stay byte-stable.
			parts := make([]*genai.Part, len(contents[n-1].Parts), len(contents[n-1].Parts)+2)
			copy(parts, contents[n-1].Parts)
			if len(jpeg) > 0 {
				parts = append(parts, genai.NewPartFromBytes(jpeg, "image/jpeg"))
			}
			if note != "" {
				parts = append(parts, genai.NewPartFromText(note))
			}
			cp.Parts = parts
		}
		out[n-1] = &cp
		return out
	}
	parts := make([]*genai.Part, 0, 2)
	if len(jpeg) > 0 {
		parts = append(parts, genai.NewPartFromBytes(jpeg, "image/jpeg"))
	}
	if note != "" {
		parts = append(parts, genai.NewPartFromText(note))
	}
	out := make([]*genai.Content, n, n+1)
	copy(out, contents)
	return append(out, &genai.Content{Role: genai.RoleUser, Parts: parts})
}
