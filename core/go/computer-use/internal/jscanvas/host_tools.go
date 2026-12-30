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
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/adk-recipes/core/go/computer-use/internal/actions"
	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
)

// InlineImage is a decoded image attachment returned by viewFile().
type InlineImage struct {
	Path     string
	Page     int
	MIMEType string
	Data     []byte
}

// HostTools configures opt-in per-block callbacks for non-GUI Screen-JS
// globals (runShell, viewFile, recallDoc, waitSeconds, browserInspect,
// browserAct). Unset flags and nil callbacks fail closed.
type HostTools struct {
	AllowShell     bool
	AllowBrowser   bool
	HasViewedPage  func(path string, page int) bool
	MarkViewedPage func(path string, page int)
	OnInlineImage  func(img InlineImage)
	OnArchiveDoc   func(command, stdout string) string
	OnShellResult  func(command string, out map[string]any, ok bool, exitCode int, latMs float64)
	OnViewFileDone func(path string, page int, res actions.Result, latMs float64)
	RecallDoc      func(docID string) map[string]any
	WaitSeconds    func(ctx context.Context, d time.Duration) error
	BrowserInspect func(ctx context.Context, args map[string]any) map[string]any
	BrowserAct     func(ctx context.Context, args map[string]any) (map[string]any, bool)
}

// ActionCmdOverrides carries single-action metadata for typed Canvas fastpath
// invocations (RunAction) without bypassing safety, dry-run, or mutation holds.
type ActionCmdOverrides struct {
	FrameID          int64
	SkipVisualVerify bool
	SkipDedupe       bool
	DialogText       string
	Layer            string
	TargetLabel      string
	SkipPreAction    bool
}

// TruncateShellOutput truncates s to at most maxChars runes, appending a marker.
func TruncateShellOutput(s string, maxChars int) string {
	if maxChars <= 0 || len(s) <= maxChars {
		return s
	}
	runes := []rune(s)
	if len(runes) <= maxChars {
		return s
	}
	const suffix = "\n...[truncated]"
	keep := maxChars - len([]rune(suffix))
	if keep < 0 {
		keep = 0
	}
	return string(runes[:keep]) + suffix
}

// ShouldAppendLibreOfficeHint reports whether a shell command writes an Office
// document directly on disk without managing a running LibreOffice process.
func ShouldAppendLibreOfficeHint(command string) bool {
	low := strings.ToLower(command)
	hasOfficeExt := false
	for _, ext := range []string{".docx", ".xlsx", ".pptx", ".ods"} {
		if strings.Contains(low, ext) {
			hasOfficeExt = true
			break
		}
	}
	if !hasOfficeExt {
		return false
	}
	for _, guard := range []string{"soffice", "libreoffice", "pkill", "wmctrl"} {
		if strings.Contains(low, guard) {
			return false
		}
	}
	for _, writeSig := range []string{
		".save(", "save_data(", "to_excel(", "xlsxwriter",
		"write_bytes(", "write_text(", ".write(",
		"shutil.copy", "shutil.move", "os.replace(", "os.rename(",
		">>", "> /", "> ~", "> .", "tee ", "cp ", "mv ", "zip ", "pandoc",
		"\"w\"", "'w'", "\"wb\"", "'wb'", "\"w+\"", "'w+'",
		"sed -i", "curl ", "wget ",
	} {
		if strings.Contains(low, writeSig) {
			return true
		}
	}
	return false
}

var pkillShortValueFlags = map[byte]bool{
	'F': true, // --pidfile
	'G': true, // --group
	'M': true, // core file (FreeBSD/NetBSD)
	'N': true, // system file (FreeBSD/NetBSD)
	'O': true, // --older (Linux procps-ng)
	'P': true, // --parent
	'T': true, // routing table (OpenBSD)
	'U': true, // --uid
	'g': true, // --pgroup
	'j': true, // jail ID (FreeBSD)
	'q': true, // --queue (Linux procps-ng)
	'r': true, // --runstates (Linux procps-ng)
	's': true, // --session
	't': true, // --terminal
	'u': true, // --euid
}

type pkillLongOpt struct {
	name     string
	hasValue bool
	isFull   bool
	isExact  bool
}

// pkillLongOpts lists the procps-ng pkill long option table so GNU getopt_long
// unambiguous abbreviations (e.g. --f, --fu, --eu, --sig) resolve identically.
var pkillLongOpts = []pkillLongOpt{
	{name: "--cgroup", hasValue: true},
	{name: "--count"},
	{name: "--echo"},
	{name: "--euid", hasValue: true},
	{name: "--exact", isExact: true},
	{name: "--full", isFull: true},
	{name: "--group", hasValue: true},
	{name: "--help"},
	{name: "--ignore-ancestors"},
	{name: "--ignore-case"},
	{name: "--logpidfile"},
	{name: "--newest"},
	{name: "--ns", hasValue: true},
	{name: "--nslist", hasValue: true},
	{name: "--older", hasValue: true},
	{name: "--oldest"},
	{name: "--parent", hasValue: true},
	{name: "--pgroup", hasValue: true},
	{name: "--pidfile", hasValue: true},
	{name: "--queue", hasValue: true},
	{name: "--require-handler"},
	{name: "--runstates", hasValue: true},
	{name: "--session", hasValue: true},
	{name: "--signal", hasValue: true},
	{name: "--terminal", hasValue: true},
	{name: "--uid", hasValue: true},
	{name: "--version"},
}

// pkillSignalNames enumerates POSIX, Linux, and BSD symbolic signal names
// (without the optional "SIG" prefix) accepted by `pkill -<signal>`.
var pkillSignalNames = map[string]bool{
	"HUP": true, "INT": true, "QUIT": true, "ILL": true, "TRAP": true,
	"ABRT": true, "IOT": true, "BUS": true, "FPE": true, "KILL": true,
	"USR1": true, "SEGV": true, "USR2": true, "PIPE": true, "ALRM": true,
	"TERM": true, "STKFLT": true, "CHLD": true, "CLD": true, "CONT": true,
	"STOP": true, "TSTP": true, "TTIN": true, "TTOU": true, "URG": true,
	"XCPU": true, "XFSZ": true, "VTALRM": true, "PROF": true, "WINCH": true,
	"IO": true, "POLL": true, "PWR": true, "SYS": true, "UNUSED": true,
	"LOST": true, "EMT": true, "INFO": true, "THR": true, "LWP": true,
	"LIBRT": true,
}

func isAllASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isPkillSignalFlag(body string) bool {
	if isAllASCIIDigits(body) {
		return true
	}
	up := strings.TrimPrefix(strings.ToUpper(body), "SIG")
	if pkillSignalNames[up] || up == "RTMIN" || up == "RTMAX" {
		return true
	}
	if rest, ok := strings.CutPrefix(up, "RTMIN+"); ok {
		return isAllASCIIDigits(rest)
	}
	if rest, ok := strings.CutPrefix(up, "RTMAX-"); ok {
		return isAllASCIIDigits(rest)
	}
	return false
}

func resolvePkillLongOpt(arg string) (pkillLongOpt, bool, bool) {
	name, _, hasInline := strings.Cut(arg, "=")
	if len(name) <= 2 {
		return pkillLongOpt{}, false, false
	}
	var matched pkillLongOpt
	matches := 0
	for _, opt := range pkillLongOpts {
		if opt.name == name {
			return opt, hasInline, true
		}
		if strings.HasPrefix(opt.name, name) {
			matched = opt
			matches++
		}
	}
	if matches == 1 {
		return matched, hasInline, true
	}
	return pkillLongOpt{}, false, false
}

func isShellWordDelim(c byte) bool {
	switch c {
	case ' ', '\t', '\r', '\n', ';', '&', '|', '(', ')', '`', '<', '>':
		return true
	default:
		return false
	}
}

func shellHexVal(b byte) (byte, bool) {
	switch {
	case b >= '0' && b <= '9':
		return b - '0', true
	case b >= 'a' && b <= 'f':
		return b - 'a' + 10, true
	case b >= 'A' && b <= 'F':
		return b - 'A' + 10, true
	default:
		return 0, false
	}
}

// readShellWord reads and decodes one shell word (preserving case) starting at
// pos, handling single quotes, double quotes, ANSI-C $'...' quotes, and
// backslash escapes without splitting whitespace or operators inside quotes.
func readShellWord(s string, pos int) (string, bool, int) {
	var b strings.Builder
	quoted := false
	i := pos
	for i < len(s) && !isShellWordDelim(s[i]) {
		c := s[i]
		if c == '$' && i+1 < len(s) && s[i+1] == '\'' {
			quoted = true
			i += 2
			for i < len(s) && s[i] != '\'' {
				if s[i] == '\\' && i+1 < len(s) {
					i++
					esc := s[i]
					switch esc {
					case '\\', '\'', '"', '?':
						b.WriteByte(esc)
					case 'a':
						b.WriteByte('\a')
					case 'b':
						b.WriteByte('\b')
					case 'e', 'E':
						b.WriteByte(0x1b)
					case 'f':
						b.WriteByte('\f')
					case 'n':
						b.WriteByte('\n')
					case 'r':
						b.WriteByte('\r')
					case 't':
						b.WriteByte('\t')
					case 'v':
						b.WriteByte('\v')
					case 'x', 'X':
						var val byte
						digits := 0
						for digits < 2 && i+1 < len(s) {
							hv, ok := shellHexVal(s[i+1])
							if !ok {
								break
							}
							val = val*16 + hv
							i++
							digits++
						}
						if digits > 0 {
							b.WriteByte(val)
						} else {
							b.WriteByte(esc)
						}
					case 'u', 'U':
						maxDigits := 4
						if esc == 'U' {
							maxDigits = 8
						}
						var val rune
						digits := 0
						for digits < maxDigits && i+1 < len(s) {
							hv, ok := shellHexVal(s[i+1])
							if !ok {
								break
							}
							val = val*16 + rune(hv)
							i++
							digits++
						}
						if digits > 0 {
							b.WriteRune(val)
						} else {
							b.WriteByte(esc)
						}
					default:
						if esc >= '0' && esc <= '7' {
							val := esc - '0'
							for digits := 1; digits < 3 && i+1 < len(s); digits++ {
								nxt := s[i+1]
								if nxt < '0' || nxt > '7' {
									break
								}
								val = val*8 + (nxt - '0')
								i++
							}
							b.WriteByte(val)
						} else {
							b.WriteByte('\\')
							b.WriteByte(esc)
						}
					}
					i++
					continue
				}
				b.WriteByte(s[i])
				i++
			}
			if i < len(s) && s[i] == '\'' {
				i++
			}
			continue
		}
		if c == '\'' {
			quoted = true
			i++
			for i < len(s) && s[i] != '\'' {
				b.WriteByte(s[i])
				i++
			}
			if i < len(s) && s[i] == '\'' {
				i++
			}
			continue
		}
		if c == '"' {
			quoted = true
			i++
			for i < len(s) && s[i] != '"' {
				if s[i] == '\\' && i+1 < len(s) {
					nxt := s[i+1]
					if nxt == '"' || nxt == '\\' || nxt == '$' || nxt == '`' {
						b.WriteByte(nxt)
						i += 2
						continue
					}
				}
				b.WriteByte(s[i])
				i++
			}
			if i < len(s) && s[i] == '"' {
				i++
			}
			continue
		}
		if c == '\\' {
			quoted = true
			if i+1 < len(s) {
				if s[i+1] == '\n' {
					i += 2
					continue
				}
				b.WriteByte(s[i+1])
				i += 2
				continue
			}
			i++
			continue
		}
		b.WriteByte(c)
		i++
	}
	return b.String(), quoted, i
}

// splitShellCommands tokenizes a shell command line into simple commands,
// splitting only on unquoted separators/subshells and discarding redirections.
func splitShellCommands(cmd string) [][]string {
	var cmds [][]string
	var cur []string
	flush := func() {
		if len(cur) > 0 {
			cmds = append(cmds, cur)
			cur = nil
		}
	}
	skipRedirTarget := func(pos int) int {
		for pos < len(cmd) && (cmd[pos] == ' ' || cmd[pos] == '\t') {
			pos++
		}
		if pos < len(cmd) && !isShellWordDelim(cmd[pos]) {
			_, _, pos = readShellWord(cmd, pos)
		}
		return pos
	}

	for i := 0; i < len(cmd); {
		c := cmd[i]
		if c == ' ' || c == '\t' || c == '\r' {
			i++
			continue
		}
		if c == '#' {
			for i < len(cmd) && cmd[i] != '\n' {
				i++
			}
			continue
		}
		if c == '&' && i+1 < len(cmd) && cmd[i+1] == '>' {
			i += 2
			if i < len(cmd) && cmd[i] == '>' {
				i++
			}
			i = skipRedirTarget(i)
			continue
		}
		switch c {
		case ';', '&', '|', '\n', '(', ')', '`':
			flush()
			i++
			continue
		case '<', '>':
			if i+1 < len(cmd) {
				nxt := cmd[i+1]
				switch {
				case c == '<' && nxt == '<':
					i += 2
					if i < len(cmd) && cmd[i] == '<' {
						i++
					}
				case c == '>' && (nxt == '>' || nxt == '&' || nxt == '|'):
					i += 2
				case c == '<' && (nxt == '&' || nxt == '>'):
					i += 2
				default:
					i++
				}
			} else {
				i++
			}
			i = skipRedirTarget(i)
			continue
		}

		word, quoted, next := readShellWord(cmd, i)
		if next == i {
			i++
			continue
		}
		if !quoted && isAllASCIIDigits(word) && next < len(cmd) && (cmd[next] == '<' || cmd[next] == '>') {
			i = next
			continue
		}
		cur = append(cur, word)
		i = next
	}
	flush()
	return cmds
}

func isShellEnvAssignment(tok string) bool {
	eq := strings.IndexByte(tok, '=')
	if eq <= 0 {
		return false
	}
	for i := 0; i < eq; i++ {
		c := tok[i]
		isLetter := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
		isDigit := c >= '0' && c <= '9'
		if (i == 0 && !isLetter) || (!isLetter && !isDigit) {
			return false
		}
	}
	return true
}

func shellBaseName(tok string) string {
	if idx := strings.LastIndexByte(tok, '/'); idx >= 0 {
		return tok[idx+1:]
	}
	return tok
}

// unwrapCommandIndex advances past leading environment assignments and common
// transparent command wrappers (env, sudo, timeout, nohup, nice, etc.).
func unwrapCommandIndex(fields []string) int {
	i := 0
	for i < len(fields) {
		if isShellEnvAssignment(fields[i]) {
			i++
			continue
		}
		base := shellBaseName(fields[i])
		switch base {
		case "nohup", "exec", "time", "builtin":
			i++
		case "command":
			i++
			for i < len(fields) && strings.HasPrefix(fields[i], "-") {
				if fields[i] == "--" {
					i++
					break
				}
				if strings.ContainsAny(fields[i][1:], "vV") {
					return -1
				}
				i++
			}
		case "env":
			i++
			for i < len(fields) {
				arg := fields[i]
				if arg == "--" {
					i++
					break
				}
				if isShellEnvAssignment(arg) {
					i++
					continue
				}
				if strings.HasPrefix(arg, "-") && len(arg) > 1 {
					if arg == "-u" || arg == "-C" || arg == "-S" || arg == "--unset" || arg == "--chdir" {
						i += 2
						continue
					}
					i++
					continue
				}
				break
			}
		case "sudo":
			i++
			for i < len(fields) && strings.HasPrefix(fields[i], "-") {
				arg := fields[i]
				if arg == "--" {
					i++
					break
				}
				switch arg {
				case "-u", "-g", "-C", "-h", "-p", "-r", "-t", "-T", "-U", "--user", "--group", "--chdir", "--host":
					i += 2
				default:
					i++
				}
			}
		case "nice":
			i++
			for i < len(fields) && strings.HasPrefix(fields[i], "-") {
				arg := fields[i]
				if arg == "--" {
					i++
					break
				}
				if arg == "-n" || arg == "--adjustment" {
					i += 2
					continue
				}
				i++
			}
		case "timeout":
			i++
			for i < len(fields) && strings.HasPrefix(fields[i], "-") {
				arg := fields[i]
				if arg == "--" {
					i++
					break
				}
				if arg == "-k" || arg == "-s" || arg == "--kill-after" || arg == "--signal" {
					i += 2
					continue
				}
				i++
			}
			// Skip the mandatory DURATION operand.
			if i < len(fields) {
				i++
			}
		default:
			return i
		}
	}
	return -1
}

// CheckBroadPkillCommand rejects short/broad `pkill -f <pat>` patterns (e.g.
// `pkill -f et`) that match unrelated system/desktop/host processes by substring.
func CheckBroadPkillCommand(cmd string) string {
	return checkBroadPkillCommand(cmd, 0)
}

const maxShellUnwrapDepth = 4

func checkBroadPkillCommand(cmd string, depth int) string {
	if depth > maxShellUnwrapDepth {
		return ""
	}
	for _, fields := range splitShellCommands(cmd) {
		idx := unwrapCommandIndex(fields)
		if idx < 0 || idx >= len(fields) {
			continue
		}
		base := shellBaseName(fields[idx])
		switch base {
		case "sh", "bash", "zsh", "dash", "ksh":
			for k := idx + 1; k < len(fields); k++ {
				arg := fields[k]
				if arg == "--" {
					break
				}
				if arg == "-o" || arg == "+o" {
					k++
					continue
				}
				if !strings.HasPrefix(arg, "-") || len(arg) < 2 {
					break
				}
				if !strings.HasPrefix(arg, "--") && strings.ContainsRune(arg[1:], 'c') && k+1 < len(fields) {
					if reason := checkBroadPkillCommand(fields[k+1], depth+1); reason != "" {
						return reason
					}
					break
				}
			}
			continue
		case "pkill":
		default:
			continue
		}

		hasFullMatch := false
		hasExactMatch := false
		var patterns []string
		for j := idx + 1; j < len(fields); j++ {
			arg := fields[j]
			if arg == "--" {
				patterns = append(patterns, fields[j+1:]...)
				break
			}
			if strings.HasPrefix(arg, "--") {
				if opt, hasInline, ok := resolvePkillLongOpt(arg); ok {
					if opt.isFull {
						hasFullMatch = true
					}
					if opt.isExact {
						hasExactMatch = true
					}
					if opt.hasValue && !hasInline && j+1 < len(fields) {
						j++
					}
				}
				continue
			}
			if strings.HasPrefix(arg, "-") && len(arg) > 1 {
				body := arg[1:]
				if j == idx+1 && isPkillSignalFlag(body) {
					continue
				}
				for k := 0; k < len(body); k++ {
					ch := body[k]
					if ch == 'f' {
						hasFullMatch = true
					}
					if ch == 'x' {
						hasExactMatch = true
					}
					if pkillShortValueFlags[ch] {
						if k == len(body)-1 && j+1 < len(fields) {
							j++
						}
						break
					}
				}
				continue
			}
			patterns = append(patterns, arg)
		}
		if hasFullMatch && !hasExactMatch {
			for _, pat := range patterns {
				if strings.TrimSpace(pat) == "" {
					return `Refused broad 'pkill -f ""' (empty/whitespace pattern matches all processes); use exact process name 'pkill -x <name>' or 'killall <name>' instead.`
				}
				if utf8.RuneCountInString(pat) <= 3 {
					return fmt.Sprintf(
						"Refused broad 'pkill -f %s' (<=3 chars matches system/desktop processes by substring); use exact process name 'pkill -x %s' or 'killall %s' instead.",
						pat,
						pat,
						pat,
					)
				}
			}
		}
	}
	return ""
}

func (c *Canvas) execRunShellRPC(
	ctx context.Context,
	args map[string]any,
	ht *HostTools,
) (map[string]any, actions.Result, bool, error) {
	if c.cfg.Executor == nil {
		return nil, actions.Result{}, false, errors.New("action executor not configured")
	}
	command := strArg(args, "command")
	if strings.TrimSpace(command) == "" {
		return map[string]any{"ok": false, "error": "runShell requires non-empty command"}, actions.Result{}, false, nil
	}
	if reason := CheckBroadPkillCommand(command); reason != "" {
		// Recoverable refusal: return structured error to JS without tripping the
		// Canvas terminal safety halt so the model can switch to pkill -x / killall.
		return map[string]any{"ok": false, "status": "refused", "error": reason}, actions.Result{}, false, nil
	}
	timeoutS := 30
	if ts, ok := intArgOK(args, "timeout_s"); ok {
		timeoutS = ts
	}
	if timeoutS < 1 {
		timeoutS = 1
	} else if timeoutS > protocol.MaxRunShellTimeoutS {
		timeoutS = protocol.MaxRunShellTimeoutS
	}
	cwd := strings.TrimSpace(strArg(args, "cwd"))
	actionArgs := map[string]any{
		"command":   command,
		"timeout_s": timeoutS,
	}
	if cwd != "" {
		actionArgs["cwd"] = cwd
	}
	var frameID int64
	if c.cfg.FrameSnapshot != nil {
		frameID = c.cfg.FrameSnapshot().FrameID
	}
	deadline := time.Duration(timeoutS+protocol.RunShellAckGraceS) * time.Second
	actStart := time.Now()
	cmd := protocol.ActionCommand{
		Kind:             protocol.ActionRunShell,
		FrameID:          frameID,
		Args:             actionArgs,
		SkipVisualVerify: true,
		SkipDedupe:       true,
		DeadlineMs:       time.Now().Add(deadline).UnixMilli(),
		TTLMs:            deadline.Milliseconds(),
	}
	res := c.cfg.Executor.Execute(ctx, cmd)
	actLatMs := float64(time.Since(actStart).Microseconds()) / 1000.0
	var (
		stdout   string
		stderr   string
		exitCode int
		timedOut bool
	)
	if res.Ack != nil {
		stdout = res.Ack.Stdout
		stderr = res.Ack.Stderr
		exitCode = res.Ack.ExitCode
		timedOut = res.Ack.TimedOut
	}
	const stdoutCap = 6000
	const stderrCap = 3000
	out := map[string]any{
		"ok":        res.OK,
		"exit_code": exitCode,
		"stdout":    TruncateShellOutput(stdout, stdoutCap),
		"stderr":    TruncateShellOutput(stderr, stderrCap),
		"timed_out": timedOut,
	}
	if ht != nil && ht.OnArchiveDoc != nil && len(stdout) > 500 {
		if docID := ht.OnArchiveDoc(command, stdout); docID != "" {
			out["doc_id"] = docID
		}
	}
	if !res.OK && res.Status != "" {
		out["status"] = res.Status
	}
	if res.Error != "" {
		out["error"] = res.Error
	}
	if ShouldAppendLibreOfficeHint(command) {
		out["note"] = "If LibreOffice currently has this file open, close it cleanly before disk edits (or reopen detached with --norestore >/dev/null 2>&1 </dev/null &) so Ctrl+S doesn't overwrite your changes."
	}
	if timedOut {
		out["note"] = fmt.Sprintf(
			"command exceeded its %ds limit (max %ds per call) and was killed; split the work or process in smaller chunks.",
			timeoutS,
			protocol.MaxRunShellTimeoutS,
		)
	}
	if res.Status == "previewed" || res.Status == "dry_run" {
		out["text"] = fmt.Sprintf(
			"Dry-run preview only: run_shell %q (not executed).",
			TruncateShellOutput(command, 80),
		)
	}
	if ht != nil && ht.OnShellResult != nil {
		ht.OnShellResult(command, out, res.OK, exitCode, actLatMs)
	}
	rich := len(stdout) > 1500
	return out, res, rich, nil
}

func (c *Canvas) execViewFileRPC(
	ctx context.Context,
	args map[string]any,
	ht *HostTools,
) (map[string]any, actions.Result, error) {
	if c.cfg.Executor == nil {
		return nil, actions.Result{}, errors.New("action executor not configured")
	}
	filePath := strings.TrimSpace(strArg(args, "path"))
	if filePath == "" {
		return map[string]any{"ok": false, "error": "viewFile requires non-empty path"}, actions.Result{}, nil
	}
	var reqPages []int
	if rawPages, ok := args["pages"].([]any); ok && len(rawPages) > 0 {
		seenP := map[int]bool{}
		for _, rp := range rawPages {
			if p, okP := intFromAny(rp); okP {
				if p < 1 {
					p = 1
				} else if p > 500 {
					p = 500
				}
				if !seenP[p] {
					seenP[p] = true
					reqPages = append(reqPages, p)
					if len(reqPages) >= 4 {
						break
					}
				}
			}
		}
	}
	var frameID int64
	if c.cfg.FrameSnapshot != nil {
		frameID = c.cfg.FrameSnapshot().FrameID
	}
	const maxViewFileImageBytes = 4 * 1024 * 1024
	const viewFileDeadline = 35 * time.Second

	if len(reqPages) > 1 {
		maxDim := 1280
		if md, ok := intArgOK(args, "max_dim"); ok {
			maxDim = md
		}
		if maxDim < 512 {
			maxDim = 512
		} else if maxDim > 1600 {
			maxDim = 1600
		}
		attachedPages := make([]int, 0, len(reqPages))
		cachedPages := make([]int, 0, len(reqPages))
		errPages := make([]string, 0)
		var lastRes actions.Result
		for _, pg := range reqPages {
			if c.isPrivacyPaused() {
				return nil, actions.Result{}, &rpcError{
					msg:       "privacy_paused: view_file disabled while privacy is paused",
					status:    "privacy_paused",
					retryable: false,
				}
			}
			if ht != nil && ht.HasViewedPage != nil && ht.HasViewedPage(filePath, pg) {
				cachedPages = append(cachedPages, pg)
				continue
			}
			tPage := time.Now()
			res := c.cfg.Executor.Execute(ctx, protocol.ActionCommand{
				Kind:             protocol.ActionViewFile,
				FrameID:          frameID,
				Args:             map[string]any{"path": filePath, "page": pg, "max_dim": maxDim},
				SkipVisualVerify: true,
				SkipDedupe:       true,
				DeadlineMs:       time.Now().Add(viewFileDeadline).UnixMilli(),
				TTLMs:            viewFileDeadline.Milliseconds(),
			})
			lastRes = res
			if ht != nil && ht.OnViewFileDone != nil {
				ht.OnViewFileDone(filePath, pg, res, float64(time.Since(tPage).Microseconds())/1000.0)
			}
			if res.Status == "blocked" || res.Status == "denied" || res.Status == "awaiting_user" {
				return map[string]any{
					"ok":     false,
					"status": res.Status,
					"error":  res.Error,
					"path":   filePath,
					"page":   pg,
				}, res, nil
			}
			if !res.OK || res.Ack == nil || strings.TrimSpace(res.Ack.ImageB64) == "" {
				errPages = append(errPages, fmt.Sprintf("p%d:%s", pg, res.Error))
				continue
			}
			imgBytes, mime, decErr := decodeViewFileImage(res.Ack.ImageB64, res.Ack.ImageMime, maxViewFileImageBytes)
			if decErr != nil {
				errPages = append(errPages, fmt.Sprintf("p%d:decode_err", pg))
				continue
			}
			if ht != nil && ht.OnInlineImage != nil {
				ht.OnInlineImage(InlineImage{Path: filePath, Page: pg, MIMEType: mime, Data: imgBytes})
			}
			if ht != nil && ht.MarkViewedPage != nil {
				ht.MarkViewedPage(filePath, pg)
			}
			attachedPages = append(attachedPages, pg)
		}
		out := map[string]any{
			"ok":             len(attachedPages) > 0 || len(cachedPages) > 0,
			"path":           filePath,
			"attached":       len(attachedPages) > 0,
			"attached_pages": attachedPages,
			"cached_pages":   cachedPages,
		}
		if len(errPages) > 0 {
			out["page_errors"] = errPages
		}
		return out, lastRes, nil
	}

	page := 1
	if len(reqPages) == 1 {
		page = reqPages[0]
	} else if p, ok := intArgOK(args, "page"); ok {
		page = p
	}
	if page < 1 {
		page = 1
	} else if page > 500 {
		page = 500
	}
	if ht != nil && ht.HasViewedPage != nil && ht.HasViewedPage(filePath, page) {
		return map[string]any{
			"ok":     true,
			"cached": true,
			"path":   filePath,
			"page":   page,
			"note":   "Already viewed this exact file/page earlier — inspect your notes or view a different page instead of re-rendering.",
		}, actions.Result{OK: true, Status: "ok"}, nil
	}
	maxDim := 1440
	if md, ok := intArgOK(args, "max_dim"); ok {
		maxDim = md
	}
	if maxDim < 512 {
		maxDim = 512
	} else if maxDim > 2048 {
		maxDim = 2048
	}
	actStart := time.Now()
	res := c.cfg.Executor.Execute(ctx, protocol.ActionCommand{
		Kind:             protocol.ActionViewFile,
		FrameID:          frameID,
		Args:             map[string]any{"path": filePath, "page": page, "max_dim": maxDim},
		SkipVisualVerify: true,
		SkipDedupe:       true,
		DeadlineMs:       time.Now().Add(viewFileDeadline).UnixMilli(),
		TTLMs:            viewFileDeadline.Milliseconds(),
	})
	actLatMs := float64(time.Since(actStart).Microseconds()) / 1000.0
	if ht != nil && ht.OnViewFileDone != nil {
		ht.OnViewFileDone(filePath, page, res, actLatMs)
	}
	out := map[string]any{
		"ok":   res.OK,
		"path": filePath,
		"page": page,
	}
	if res.OK && res.Ack != nil && strings.TrimSpace(res.Ack.ImageB64) != "" {
		imgBytes, mime, decErr := decodeViewFileImage(res.Ack.ImageB64, res.Ack.ImageMime, maxViewFileImageBytes)
		if decErr != nil {
			out["ok"] = false
			out["error"] = decErr.Error()
		} else {
			if ht != nil && ht.OnInlineImage != nil {
				ht.OnInlineImage(InlineImage{Path: filePath, Page: page, MIMEType: mime, Data: imgBytes})
			}
			if ht != nil && ht.MarkViewedPage != nil {
				ht.MarkViewedPage(filePath, page)
			}
			out["attached"] = true
			out["mime"] = mime
			out["bytes"] = len(imgBytes)
		}
	}
	if !res.OK && res.Status != "" {
		out["status"] = res.Status
	}
	if res.Error != "" {
		out["error"] = res.Error
	}
	if res.Status == "previewed" || res.Status == "dry_run" {
		out["text"] = fmt.Sprintf("Dry-run preview only: view_file %q page=%d (not executed).", filePath, page)
	}
	return out, res, nil
}

func decodeViewFileImage(rawB64, rawMime string, maxBytes int) ([]byte, string, error) {
	rawB64 = strings.TrimSpace(rawB64)
	if len(rawB64) > base64.StdEncoding.EncodedLen(maxBytes)+16 {
		return nil, "", errors.New("view_file image exceeds 4 MB limit")
	}
	imgBytes, err := base64.StdEncoding.DecodeString(rawB64)
	if err != nil {
		imgBytes, err = base64.RawStdEncoding.DecodeString(rawB64)
	}
	if err != nil {
		return nil, "", fmt.Errorf("view_file failed to decode image_b64: %v", err)
	}
	if len(imgBytes) == 0 {
		return nil, "", errors.New("view_file returned empty image payload")
	}
	if len(imgBytes) > maxBytes {
		return nil, "", fmt.Errorf("view_file image exceeds 4 MB limit (%d bytes)", len(imgBytes))
	}
	mime := strings.TrimSpace(rawMime)
	if !strings.HasPrefix(strings.ToLower(mime), "image/") {
		mime = "image/jpeg"
	}
	return imgBytes, mime, nil
}

func intFromAny(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return int(n), true
	case float64:
		return int(n), true
	default:
		return 0, false
	}
}
