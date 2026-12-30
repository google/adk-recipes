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

package recorder

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

type secretRule struct {
	re   *regexp.Regexp
	repl string
}

// secretKeyIdentPattern matches bare, prefixed, suffixed, and camelCase secret
// key names while avoiding benign words like max_tokens, token_type, or secretary.
func secretKeyIdentPattern(charClass string) string {
	return `(?:` +
		charClass + `*(?:` +
		`api[_-]?key|` +
		`secret[_-]?key|` +
		`private[_-]?key|` +
		`(?:access|auth|refresh|session|id|api|bot|bearer|oauth|admin|csrf)[_-]?token|` +
		`password|passwd` +
		`)` + charClass + `*|` +
		charClass + `*secret(?:s(?:[_-]` + charClass + `*)?|[_-]` + charClass + `*|` + `(?-i:[A-Z])` + charClass + `*)?|` +
		charClass + `*token` +
		`)`
}

const (
	escapedJSONStrUnit   = `(?:[^"\\\r\n]|\\[^"\\\r\n]|\\\\(?:\\"|\\\\|[bfnrt/u]))`
	escapedJSONStrBody   = escapedJSONStrUnit + `+`
	escapedJSONStrBodyKV = `(?:[^"\\\s,;:\)\]}]|\\[^"\\\r\n]|\\\\(?:\\"|\\\\|[bfnrt/u]))` + escapedJSONStrUnit + `*`
	doubleQuotedKV       = `"(?:[^"\\\s,;:\)\]}]|\\.)(?:[^"\\\r\n]|\\.)*"`
	singleQuotedKV       = `'(?:[^'\\\s,;:\)\]}]|\\.)(?:[^'\\\r\n]|\\.)*'`
	unquotedFallbackKV   = `(?:\\"|["'])?(?:[^\s"',;}{\\]|\\[^"\s]){4,}`
)

var (
	// ErrInvalidSessionID is returned when a session id fails strict validation
	// or attempts path traversal.
	ErrInvalidSessionID = errors.New("invalid session id")
	// ErrSessionNotFound is returned when no recording directory exists for id.
	ErrSessionNotFound = errors.New("session not found")

	validSessionIDRe = regexp.MustCompile(`^[a-zA-Z0-9._-]+$`)

	secretKeyIdent     = secretKeyIdentPattern(`[A-Za-z0-9_-]`)
	secretJSONKeyIdent = secretKeyIdentPattern(`[A-Za-z0-9_.-]`)

	secretTokenRules = []secretRule{
		{re: regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----.*?(?:-----END [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----|$)`), repl: "[REDACTED]"},
		{re: regexp.MustCompile(`(?i)\bBearer\s+[A-Za-z0-9._~+/=-]{8,}`), repl: "[REDACTED]"},
		{re: regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{20,}\b`), repl: "[REDACTED]"},
		{re: regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{16,}\b`), repl: "[REDACTED]"},
		{re: regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9]{20,}\b`), repl: "[REDACTED]"},
		{re: regexp.MustCompile(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`), repl: "[REDACTED]"},
		{re: regexp.MustCompile(`\bya29\.[0-9A-Za-z_-]{20,}\b`), repl: "[REDACTED]"},
	}

	secretKeyRules = []secretRule{
		{
			re:   regexp.MustCompile(`(?i)("(?:` + secretJSONKeyIdent + `)"\s*:\s*)"(?:[^"\\\r\n]|\\.)+"`),
			repl: `${1}"[REDACTED]"`,
		},
		{
			re:   regexp.MustCompile(`(?i)('(?:` + secretJSONKeyIdent + `)'\s*:\s*)'(?:[^'\\\r\n]|\\.)+'`),
			repl: `${1}'[REDACTED]'`,
		},
		{
			re:   regexp.MustCompile(`(?i)(\\"(?:` + secretJSONKeyIdent + `)\\"\s*:\s*)\\"` + escapedJSONStrBody + `\\"`),
			repl: `${1}\"[REDACTED]\"`,
		},
		{
			re: regexp.MustCompile(
				`(?i)(\\(?:u[0-9a-f]{4}|[bfnrt])|\b)` + secretKeyIdent + `(?:[ \t]*=[ \t]*|[ \t]*:\s*)(?:\\"` + escapedJSONStrBodyKV + `\\"|` + doubleQuotedKV + `|` + singleQuotedKV + `|` + unquotedFallbackKV + `)`,
			),
			repl: "${1}[REDACTED]",
		},
	}

	secretPIIRules = []secretRule{
		{re: regexp.MustCompile(`\b[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}\b`), repl: "[REDACTED]"},
		{re: regexp.MustCompile(`\b(?:\d[ -]*?){13,19}\b`), repl: "[REDACTED]"},
	}
)

// SessionSummary describes a recorded flight-recorder session for list views.
type SessionSummary struct {
	ID           string  `json:"id"`
	StartedAt    string  `json:"started_at"`
	DurationS    float64 `json:"duration_s"`
	Prompt       string  `json:"prompt"`
	Outcome      string  `json:"outcome"`
	StepCount    int     `json:"step_count"`
	SafetyBlocks int     `json:"safety_blocks"`
	TotalEvents  int     `json:"total_events"`
}

// SessionTimelineEvent is one scrubbed event in a session replay timeline.
type SessionTimelineEvent struct {
	Timestamp  string         `json:"timestamp"`
	TMs        int64          `json:"t_ms"`
	Kind       string         `json:"kind"`
	Summary    string         `json:"summary"`
	ActionKind string         `json:"action_kind,omitempty"`
	SafetyTier string         `json:"safety_tier,omitempty"`
	OK         *bool          `json:"ok,omitempty"`
	Detail     map[string]any `json:"detail,omitempty"`
}

// SessionDetail holds the full scrubbed replay data for one recorded session.
type SessionDetail struct {
	Summary          SessionSummary         `json:"summary"`
	Events           []SessionTimelineEvent `json:"events"`
	ScrubbedMarkdown string                 `json:"scrubbed_markdown"`
}

// ValidSessionID checks that id is strictly alphanumeric/dot/underscore/dash
// with no path traversal segments.
func ValidSessionID(id string) bool {
	if id == "" || len(id) > 128 || id == "." || id == ".." {
		return false
	}
	if strings.Contains(id, "..") || strings.ContainsAny(id, `/\`) {
		return false
	}
	return validSessionIDRe.MatchString(id)
}

func hasSecretKeyHint(s string) bool {
	low := strings.ToLower(s)
	return strings.Contains(low, "key") ||
		strings.Contains(low, "token") ||
		strings.Contains(low, "secret") ||
		strings.Contains(low, "passw")
}

// ScrubCredentialsOnly redacts bearer tokens, API keys, cloud tokens, private
// keys, and secret/password assignments while preserving benign structured text
// such as dates, timestamps, file sizes, and ordinary email addresses.
func ScrubCredentialsOnly(s string) string {
	if s == "" {
		return ""
	}
	out := s
	for _, rule := range secretTokenRules {
		out = rule.re.ReplaceAllString(out, rule.repl)
	}
	if hasSecretKeyHint(out) {
		for _, rule := range secretKeyRules {
			out = rule.re.ReplaceAllString(out, rule.repl)
		}
	}
	return out
}

// ScrubSecrets redacts bearer tokens, API keys, passwords, emails, and
// card-like digit sequences from free-form text.
func ScrubSecrets(s string) string {
	if s == "" {
		return ""
	}
	out := ScrubCredentialsOnly(s)
	for _, rule := range secretPIIRules {
		out = rule.re.ReplaceAllString(out, rule.repl)
	}
	return out
}

func scrubValue(v any) any {
	switch x := v.(type) {
	case string:
		return ScrubSecrets(x)
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			if isSensitiveKey(k) {
				out[k] = "[REDACTED]"
				continue
			}
			out[k] = scrubValue(val)
		}
		return out
	case map[string]string:
		out := make(map[string]string, len(x))
		for k, val := range x {
			if isSensitiveKey(k) {
				out[k] = "[REDACTED]"
				continue
			}
			out[k] = ScrubSecrets(val)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = scrubValue(item)
		}
		return out
	case []string:
		out := make([]string, len(x))
		for i, item := range x {
			out[i] = ScrubSecrets(item)
		}
		return out
	default:
		return v
	}
}

func resolveSessionDir(baseDir, id string) (string, error) {
	if !ValidSessionID(id) {
		return "", ErrInvalidSessionID
	}
	if strings.TrimSpace(baseDir) == "" {
		return "", ErrSessionNotFound
	}
	absBase, err := filepath.Abs(baseDir)
	if err != nil {
		return "", ErrSessionNotFound
	}
	candidate := filepath.Join(absBase, id)
	absCand, err := filepath.Abs(candidate)
	if err != nil {
		return "", ErrInvalidSessionID
	}
	rel, err := filepath.Rel(absBase, absCand)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) ||
		strings.ContainsAny(rel, `/\`) {
		return "", ErrInvalidSessionID
	}
	linfo, err := os.Lstat(absCand)
	if err != nil {
		return "", ErrSessionNotFound
	}
	if linfo.Mode()&os.ModeSymlink != 0 {
		return "", ErrInvalidSessionID
	}
	if !linfo.IsDir() {
		return "", ErrSessionNotFound
	}
	realBase, err := filepath.EvalSymlinks(absBase)
	if err != nil {
		return "", ErrSessionNotFound
	}
	realCand, err := filepath.EvalSymlinks(absCand)
	if err != nil {
		return "", ErrInvalidSessionID
	}
	realRel, err := filepath.Rel(realBase, realCand)
	if err != nil || realRel == "." || realRel == ".." || strings.HasPrefix(realRel, ".."+string(os.PathSeparator)) ||
		strings.ContainsAny(realRel, `/\`) {
		return "", ErrInvalidSessionID
	}
	return realCand, nil
}

// ListSessions scans baseDir for Flight Recorder session directories and
// returns scrubbed summaries sorted newest-first (capped at limit, default 30).
func ListSessions(baseDir string, limit int) ([]SessionSummary, error) {
	if limit <= 0 {
		limit = 30
	} else if limit > 200 {
		limit = 200
	}
	if strings.TrimSpace(baseDir) == "" {
		return []SessionSummary{}, nil
	}
	entries, err := os.ReadDir(baseDir)
	if err != nil {
		if os.IsNotExist(err) {
			return []SessionSummary{}, nil
		}
		return nil, err
	}

	type sortable struct {
		summary SessionSummary
		sortTS  time.Time
	}
	var found []sortable
	for _, ent := range entries {
		if !ent.IsDir() {
			continue
		}
		id := ent.Name()
		if !ValidSessionID(id) {
			continue
		}
		dir := filepath.Join(baseDir, id)
		metaPath := filepath.Join(dir, "meta.json")
		eventsPath := filepath.Join(dir, "events.jsonl")
		if _, errM := os.Stat(metaPath); errM != nil {
			if _, errE := os.Stat(eventsPath); errE != nil {
				continue
			}
		}
		summary, sortTS := buildSessionSummary(id, dir)
		found = append(found, sortable{summary: summary, sortTS: sortTS})
	}

	sort.Slice(found, func(i, j int) bool {
		if !found[i].sortTS.Equal(found[j].sortTS) {
			return found[i].sortTS.After(found[j].sortTS)
		}
		return found[i].summary.ID > found[j].summary.ID
	})

	if len(found) > limit {
		found = found[:limit]
	}
	out := make([]SessionSummary, len(found))
	for i, f := range found {
		out[i] = f.summary
	}
	return out, nil
}

// LoadSessionDetail loads and scrubs one recorded session directory by id.
func LoadSessionDetail(baseDir, id string) (*SessionDetail, error) {
	dir, err := resolveSessionDir(baseDir, id)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		return nil, ErrSessionNotFound
	}
	summary, _ := buildSessionSummary(id, dir)
	rawEvents := readSessionEvents(filepath.Join(dir, "events.jsonl"), 1000)
	events := make([]SessionTimelineEvent, 0, len(rawEvents))
	for _, ev := range rawEvents {
		events = append(events, toScrubbedTimelineEvent(ev))
	}
	detail := &SessionDetail{
		Summary: summary,
		Events:  events,
	}
	detail.ScrubbedMarkdown = detail.ScrubbedMarkdownSummary()
	return detail, nil
}

// ScrubbedMarkdownSummary renders a clean, secret-redacted Markdown digest
// suitable for copying to clipboards or bug reports.
func (d *SessionDetail) ScrubbedMarkdownSummary() string {
	if d == nil {
		return ""
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "# ADK Computer Use Session `%s`\n\n", d.Summary.ID)
	if d.Summary.StartedAt != "" {
		fmt.Fprintf(&sb, "- **Started:** %s\n", d.Summary.StartedAt)
	}
	fmt.Fprintf(&sb, "- **Duration:** %.1fs\n", d.Summary.DurationS)
	fmt.Fprintf(&sb, "- **Outcome:** %s\n", d.Summary.Outcome)
	fmt.Fprintf(&sb, "- **Steps:** %d | **Safety blocks:** %d | **Events:** %d\n",
		d.Summary.StepCount, d.Summary.SafetyBlocks, d.Summary.TotalEvents)
	if d.Summary.Prompt != "" {
		fmt.Fprintf(&sb, "- **Prompt:** %s\n", ScrubSecrets(d.Summary.Prompt))
	}
	if len(d.Events) > 0 {
		sb.WriteString("\n## Timeline\n\n")
		maxRows := len(d.Events)
		if maxRows > 60 {
			maxRows = 60
		}
		for i := 0; i < maxRows; i++ {
			ev := d.Events[i]
			status := ""
			if ev.OK != nil {
				if *ev.OK {
					status = " [ok]"
				} else {
					status = " [fail]"
				}
			}
			tier := ""
			if ev.SafetyTier != "" {
				tier = fmt.Sprintf(" (safety:%s)", ev.SafetyTier)
			}
			act := ""
			if ev.ActionKind != "" {
				act = fmt.Sprintf(" <%s>", ev.ActionKind)
			}
			fmt.Fprintf(&sb, "%d. `+%0.1fs` **%s**%s%s%s: %s\n",
				i+1, float64(ev.TMs)/1000.0, ev.Kind, act, tier, status, ScrubSecrets(ev.Summary))
		}
		if len(d.Events) > maxRows {
			fmt.Fprintf(&sb, "\n_(%d additional events omitted)_\n", len(d.Events)-maxRows)
		}
	}
	return ScrubSecrets(sb.String())
}

func readSessionMeta(path string) (Meta, bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Meta{}, false
	}
	var m Meta
	if err := json.Unmarshal(raw, &m); err != nil {
		return Meta{}, false
	}
	return m, true
}

func readSessionEvents(path string, maxEvents int) []EventRecord {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer func() { _ = f.Close() }()

	var out []EventRecord
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64*1024), 2*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var ev EventRecord
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			continue
		}
		out = append(out, ev)
		if maxEvents > 0 && len(out) >= maxEvents {
			break
		}
	}
	return out
}

func buildSessionSummary(id, dir string) (SessionSummary, time.Time) {
	meta, hasMeta := readSessionMeta(filepath.Join(dir, "meta.json"))
	events := readSessionEvents(filepath.Join(dir, "events.jsonl"), 1000)

	var sortTS time.Time
	startedAt := ""
	durationS := 0.0
	if hasMeta {
		if !meta.StartedAt.IsZero() {
			sortTS = meta.StartedAt.UTC()
			startedAt = sortTS.Format(time.RFC3339)
		}
		durationS = meta.DurationS
		if durationS <= 0 && meta.DurationMs > 0 {
			durationS = float64(meta.DurationMs) / 1000.0
		}
	}
	if sortTS.IsZero() {
		if st, err := os.Stat(dir); err == nil {
			sortTS = st.ModTime().UTC()
			startedAt = sortTS.Format(time.RFC3339)
		}
	}

	var (
		prompt       string
		stepCount    int
		safetyBlocks int
		maxTMs       int64
		sawError     bool
		sawStopped   bool
		sawCompleted bool
	)

	for _, ev := range events {
		if ev.TMs > maxTMs {
			maxTMs = ev.TMs
		}
		lk := strings.ToLower(strings.TrimSpace(ev.Kind))
		if prompt == "" {
			if p := extractEventPrompt(lk, ev.Detail); p != "" {
				prompt = p
			}
		}
		switch lk {
		case "planner_step", "planner_tool", "action_committed", "tool_call":
			stepCount++
		case "safety", "action_blocked", "safety_event":
			if lk == "action_blocked" || strings.EqualFold(detailString(ev.Detail, "tier"), "block") {
				safetyBlocks++
			}
		case "error", "planner_error":
			sawError = true
		case "emergency_stop", "stopped":
			sawStopped = true
		case "planner_end", "turn_end", "session_end":
			if detailString(ev.Detail, "error") != "" {
				sawError = true
			} else if strings.EqualFold(detailString(ev.Detail, "reason"), "stopped") {
				sawStopped = true
			} else {
				sawCompleted = true
			}
		}
	}

	if durationS <= 0 && maxTMs > 0 {
		durationS = float64(maxTMs) / 1000.0
	}
	totalEvents := len(events)
	if hasMeta && int(meta.EventCount) > totalEvents {
		totalEvents = int(meta.EventCount)
	}

	outcome := "completed"
	switch {
	case sawStopped:
		outcome = "stopped"
	case sawError:
		outcome = "error"
	case safetyBlocks > 0 && !sawCompleted && stepCount == 0:
		outcome = "blocked"
	case !sawCompleted && hasMeta && meta.EndedAt.IsZero():
		outcome = "in_progress"
	}

	prompt = ScrubSecrets(strings.TrimSpace(prompt))
	if len([]rune(prompt)) > 160 {
		prompt = string([]rune(prompt)[:157]) + "..."
	}

	return SessionSummary{
		ID:           id,
		StartedAt:    startedAt,
		DurationS:    durationS,
		Prompt:       prompt,
		Outcome:      outcome,
		StepCount:    stepCount,
		SafetyBlocks: safetyBlocks,
		TotalEvents:  totalEvents,
	}, sortTS
}

func extractEventPrompt(lowKind string, detail map[string]any) string {
	if detail == nil {
		return ""
	}
	if p := detailString(detail, "prompt"); p != "" {
		return p
	}
	if p := detailString(detail, "user_text"); p != "" {
		return p
	}
	if lowKind == "transcript" || lowKind == "user_turn" {
		role := strings.ToLower(detailString(detail, "role"))
		if role == "" || role == "user" {
			if t := detailString(detail, "text"); t != "" {
				return t
			}
		}
	}
	return ""
}

func detailString(m map[string]any, keys ...string) string {
	if m == nil {
		return ""
	}
	for _, k := range keys {
		if raw, ok := m[k]; ok {
			if s, ok := raw.(string); ok && strings.TrimSpace(s) != "" {
				return strings.TrimSpace(s)
			}
		}
	}
	return ""
}

func toScrubbedTimelineEvent(ev EventRecord) SessionTimelineEvent {
	var scrubbedDetail map[string]any
	if ev.Detail != nil {
		if m, ok := scrubValue(ev.Detail).(map[string]any); ok {
			scrubbedDetail = m
		}
	}

	actionKind := detailString(scrubbedDetail, "tool", "action_kind", "kind")
	safetyTier := detailString(scrubbedDetail, "tier", "safety_tier")
	var okPtr *bool
	if rawOK, exists := scrubbedDetail["ok"]; exists {
		if b, isBool := rawOK.(bool); isBool {
			okPtr = &b
		}
	}

	summary := buildEventSummary(ev.Kind, scrubbedDetail)
	return SessionTimelineEvent{
		Timestamp:  ev.TS,
		TMs:        ev.TMs,
		Kind:       ev.Kind,
		Summary:    ScrubSecrets(summary),
		ActionKind: actionKind,
		SafetyTier: safetyTier,
		OK:         okPtr,
		Detail:     scrubbedDetail,
	}
}

func buildEventSummary(kind string, detail map[string]any) string {
	if detail == nil {
		return kind
	}
	for _, k := range []string{"summary", "prompt", "text", "reason", "error", "message", "assistant_text"} {
		if v := detailString(detail, k); v != "" {
			if len([]rune(v)) > 200 {
				return string([]rune(v)[:197]) + "..."
			}
			return v
		}
	}
	if toolsRaw, ok := detail["tools"].([]any); ok && len(toolsRaw) > 0 {
		parts := make([]string, 0, len(toolsRaw))
		for _, item := range toolsRaw {
			if s, ok := item.(string); ok && s != "" {
				parts = append(parts, s)
			}
		}
		if len(parts) > 0 {
			return strings.Join(parts, ", ")
		}
	}
	if tool := detailString(detail, "tool", "action_kind"); tool != "" {
		return tool
	}
	return kind
}
