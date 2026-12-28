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

package safety

import (
	"path"
	"strings"

	"github.com/google/adk-recipes/contrib/go/computer-use/internal/protocol"
)

func isShellWordChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') || b == '_' || b == '.'
}

func hasShellBoundaryBefore(s string, idx int) bool {
	if idx <= 0 {
		return true
	}
	return !isShellWordChar(s[idx-1])
}

func findShellToken(s, tok string) int {
	offset := 0
	for offset < len(s) {
		i := strings.Index(s[offset:], tok)
		if i < 0 {
			return -1
		}
		pos := offset + i
		if hasShellBoundaryBefore(s, pos) {
			return pos
		}
		offset = pos + 1
	}
	return -1
}

func normalizeShellLine(raw string) string {
	var b strings.Builder
	b.Grow(len(raw))
	prevSpace := false
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' {
			if !prevSpace {
				b.WriteByte(' ')
				prevSpace = true
			}
			continue
		}
		prevSpace = false
		b.WriteByte(c)
	}
	return strings.TrimSpace(b.String())
}

var criticalRootSystemDirs = []string{
	"etc", "usr", "bin", "sbin", "lib", "var", "boot", "sys", "proc", "dev",
	"users", "system", "library", "home",
	"applications", "opt", "root",
}

func stripShellQuotes(raw string) string {
	var b strings.Builder
	b.Grow(len(raw))
	for i := 0; i < len(raw); i++ {
		switch raw[i] {
		case '\'', '"', '`':
			continue
		default:
			b.WriteByte(raw[i])
		}
	}
	return b.String()
}

func isCwdWipeTarget(tok string) bool {
	if tok == "" {
		return false
	}
	if tok == "." || tok == "./" || tok == ".." || tok == "../" {
		return true
	}
	if strings.HasPrefix(tok, "*") {
		return true
	}
	if strings.HasPrefix(tok, "./") {
		rest := strings.TrimLeft(tok[2:], "/")
		if rest == "" || rest == "." || strings.HasPrefix(rest, "*") {
			return true
		}
	}
	return false
}

func isDestructiveRmRootPath(p string) bool {
	for _, homePrefix := range []string{"~", "$home", "${home}"} {
		if p == homePrefix {
			return true
		}
		if strings.HasPrefix(p, homePrefix+"/") {
			rest := strings.TrimLeft(p[len(homePrefix)+1:], "/")
			if rest == "" || rest == "." || rest[0] == '*' {
				return true
			}
			cleanedRel := path.Clean(rest)
			if cleanedRel == "." || cleanedRel == ".." || strings.HasPrefix(cleanedRel, "../") || cleanedRel[0] == '*' {
				return true
			}
		}
	}
	if !strings.HasPrefix(p, "/") {
		return false
	}
	cleaned := path.Clean(p)
	trimmed := strings.TrimLeft(cleaned, "/")
	if trimmed == "" || trimmed[0] == '*' {
		return true
	}
	for _, dir := range criticalRootSystemDirs {
		if !strings.HasPrefix(trimmed, dir) {
			continue
		}
		rest := trimmed[len(dir):]
		if rest == "" || rest[0] == '*' {
			return true
		}
		if rest[0] == '/' {
			afterDir := strings.TrimLeft(rest, "/")
			if afterDir == "" || afterDir[0] == '*' {
				return true
			}
			// Deleting an entire user home (/Users/<name>, /home/<name>) is destructive;
			// nested subpaths like /home/user/tmp remain allowed.
			if dir == "users" || dir == "home" {
				slashIdx := strings.IndexByte(afterDir, '/')
				if slashIdx < 0 {
					return true
				}
				sub := strings.TrimLeft(afterDir[slashIdx+1:], "/")
				if sub == "" || sub[0] == '*' {
					return true
				}
			}
		}
	}
	return false
}

// splitShellLists splits a normalized shell line into command lists separated
// by ';', '&&', '||', '&', '(', or ')' while preserving single '|' and '|&'
// pipes inside each returned list.
func splitShellLists(norm string) []string {
	var lists []string
	start := 0
	for i := 0; i < len(norm); i++ {
		c := norm[i]
		if c == '|' && i+1 < len(norm) && norm[i+1] == '&' {
			i++
			continue
		}
		if c == ';' || c == '&' || c == '(' || c == ')' {
			if seg := strings.TrimSpace(norm[start:i]); seg != "" {
				lists = append(lists, seg)
			}
			start = i + 1
			continue
		}
		if c == '|' && i+1 < len(norm) && norm[i+1] == '|' {
			if seg := strings.TrimSpace(norm[start:i]); seg != "" {
				lists = append(lists, seg)
			}
			i++
			start = i + 1
		}
	}
	if seg := strings.TrimSpace(norm[start:]); seg != "" {
		lists = append(lists, seg)
	}
	return lists
}

// splitShellPipelineStages splits a command list into pipeline stages separated
// by '|' or '|&'.
func splitShellPipelineStages(list string) []string {
	var stages []string
	start := 0
	for i := 0; i < len(list); i++ {
		if list[i] == '|' {
			stages = append(stages, strings.TrimSpace(list[start:i]))
			if i+1 < len(list) && list[i+1] == '&' {
				i++
			}
			start = i + 1
		}
	}
	stages = append(stages, strings.TrimSpace(list[start:]))
	return stages
}

// splitShellSegments splits a normalized shell line into individual pipeline
// stages / simple commands separated by ';', '|', '&', '(', or ')'.
func splitShellSegments(norm string) []string {
	var segs []string
	start := 0
	for i := 0; i < len(norm); i++ {
		c := norm[i]
		if c == ';' || c == '|' || c == '&' || c == '(' || c == ')' {
			if seg := strings.TrimSpace(norm[start:i]); seg != "" {
				segs = append(segs, seg)
			}
			start = i + 1
		}
	}
	if seg := strings.TrimSpace(norm[start:]); seg != "" {
		segs = append(segs, seg)
	}
	return segs
}

func shellTokenBase(rawTok string) string {
	var b strings.Builder
	b.Grow(len(rawTok))
	for i := 0; i < len(rawTok); i++ {
		switch rawTok[i] {
		case '\'', '"', '`', '\\':
			continue
		default:
			b.WriteByte(rawTok[i])
		}
	}
	tok := b.String()
	if tok == "" || strings.HasPrefix(tok, "-") || strings.HasSuffix(tok, "/") {
		return ""
	}
	return path.Base(tok)
}

func hasDestructiveRmRootTarget(norm string) bool {
	// Track chained `cd <home/root> && rm -rf *` across sequential lists.
	cwdIsDestructive := false
	for _, seg := range splitShellSegments(norm) {
		tokens := strings.Fields(seg)
		if len(tokens) == 0 {
			continue
		}
		if shellTokenBase(tokens[0]) == "cd" {
			target := ""
			for j := 1; j < len(tokens); j++ {
				t := stripShellQuotes(tokens[j])
				if t == "" || t == "--" {
					continue
				}
				if strings.HasPrefix(t, "-") && len(t) > 1 {
					continue
				}
				target = t
				break
			}
			// Bare `cd` jumps to $HOME; `cd <home/root>` targets a critical root/home dir.
			cwdIsDestructive = target == "" || isDestructiveRmRootPath(target)
			continue
		}
		for i := 0; i < len(tokens); i++ {
			if shellTokenBase(tokens[i]) != "rm" {
				continue
			}
			hasRecursive := false
			endOfFlags := false
			hasDestructiveTarget := false
			for j := i + 1; j < len(tokens); j++ {
				tok := stripShellQuotes(tokens[j])
				if tok == "" {
					continue
				}
				if !endOfFlags && tok == "--" {
					endOfFlags = true
					continue
				}
				if !endOfFlags && strings.HasPrefix(tok, "--") {
					if tok == "--recursive" {
						hasRecursive = true
					}
					continue
				}
				if !endOfFlags && strings.HasPrefix(tok, "-") && len(tok) > 1 {
					for k := 1; k < len(tok); k++ {
						if tok[k] == 'r' || tok[k] == 'R' {
							hasRecursive = true
						}
					}
					continue
				}
				if isDestructiveRmRootPath(tok) || (cwdIsDestructive && isCwdWipeTarget(tok)) {
					hasDestructiveTarget = true
				}
			}
			if hasRecursive && hasDestructiveTarget {
				return true
			}
		}
	}
	return false
}

var findNarrowingPredicates = map[string]struct{}{
	"-name":   {},
	"-iname":  {},
	"-path":   {},
	"-ipath":  {},
	"-regex":  {},
	"-iregex": {},
	"-mtime":  {},
	"-mmin":   {},
	"-atime":  {},
	"-ctime":  {},
	"-size":   {},
	"-newer":  {},
	"-empty":  {},
}

func isFindPatternPredicate(tok string) bool {
	switch tok {
	case "-name", "-iname", "-path", "-ipath", "-regex", "-iregex":
		return true
	default:
		return false
	}
}

func isAllWildcardFindPattern(pred, pat string) bool {
	if pat == "" || strings.Trim(pat, "*") == "" {
		return true
	}
	if (pred == "-regex" || pred == "-iregex") && (pat == ".*" || pat == "^.*$") {
		return true
	}
	return false
}

func hasDestructiveFindDelete(norm string) bool {
	for _, seg := range splitShellSegments(norm) {
		tokens := strings.Fields(seg)
		for i := 0; i < len(tokens); i++ {
			if shellTokenBase(tokens[i]) != "find" {
				continue
			}
			hasDestructivePath := false
			hasDeleteAction := false
			hasNarrowingPred := false
			inExec := false
			negated := false
			for j := i + 1; j < len(tokens); j++ {
				tok := stripShellQuotes(tokens[j])
				if tok == "" {
					continue
				}
				if inExec {
					if tok == ";" || tok == "\\;" || tok == "+" {
						inExec = false
					}
					continue
				}
				if tok == "!" || tok == "\\!" || tok == "-not" {
					negated = true
					continue
				}
				wasNegated := negated
				negated = false
				if tok == "-delete" {
					hasDeleteAction = true
					continue
				}
				if tok == "-exec" || tok == "-execdir" {
					inExec = true
					if j+1 < len(tokens) && shellTokenBase(tokens[j+1]) == "rm" {
						hasDeleteAction = true
					}
					continue
				}
				if _, ok := findNarrowingPredicates[tok]; ok {
					if isFindPatternPredicate(tok) {
						pat := ""
						if j+1 < len(tokens) {
							pat = stripShellQuotes(tokens[j+1])
							j++
						}
						if !wasNegated && !isAllWildcardFindPattern(tok, pat) {
							hasNarrowingPred = true
						}
						continue
					}
					if !wasNegated {
						hasNarrowingPred = true
					}
					continue
				}
				if !strings.HasPrefix(tok, "-") && isDestructiveRmRootPath(tok) {
					hasDestructivePath = true
				}
			}
			if hasDestructivePath && hasDeleteAction && !hasNarrowingPred {
				return true
			}
		}
	}
	return false
}

func splitShellCommandsKeepSubshells(norm string) []string {
	var cmds []string
	start := 0
	for i := 0; i < len(norm); i++ {
		c := norm[i]
		if c == ';' {
			if seg := strings.TrimSpace(norm[start:i]); seg != "" {
				cmds = append(cmds, seg)
			}
			start = i + 1
		} else if (c == '&' && i+1 < len(norm) && norm[i+1] == '&') ||
			(c == '|' && i+1 < len(norm) && norm[i+1] == '|') {
			if seg := strings.TrimSpace(norm[start:i]); seg != "" {
				cmds = append(cmds, seg)
			}
			i++
			start = i + 1
		}
	}
	if seg := strings.TrimSpace(norm[start:]); seg != "" {
		cmds = append(cmds, seg)
	}
	return cmds
}

// nextShellArg extracts the next shell argument from s while keeping quotes,
// $(...), <(...), and backtick command substitutions intact as a single arg.
func nextShellArg(s string) (arg, rest string) {
	s = strings.TrimLeft(s, " \t")
	if s == "" {
		return "", ""
	}
	var quote byte
	parenDepth := 0
	inBacktick := false
	i := 0
	for i < len(s) {
		c := s[i]
		if quote == '\'' {
			if c == '\'' {
				quote = 0
			}
			i++
			continue
		}
		if c == '\\' && i+1 < len(s) {
			i += 2
			continue
		}
		if inBacktick {
			if c == '`' {
				inBacktick = false
			}
			i++
			continue
		}
		if quote == '"' {
			if c == '"' && parenDepth == 0 {
				quote = 0
			} else if c == '$' && i+1 < len(s) && s[i+1] == '(' {
				parenDepth++
				i++
			} else if c == '(' && parenDepth > 0 {
				parenDepth++
			} else if c == ')' && parenDepth > 0 {
				parenDepth--
			} else if c == '`' {
				inBacktick = true
			}
			i++
			continue
		}
		if parenDepth > 0 {
			switch c {
			case '\'', '"':
				quote = c
			case '(':
				parenDepth++
			case ')':
				parenDepth--
			}
			i++
			continue
		}
		switch c {
		case ' ', '\t':
			return s[:i], strings.TrimLeft(s[i:], " \t")
		case '\'', '"':
			quote = c
		case '`':
			inBacktick = true
		case '$', '<':
			if i+1 < len(s) && s[i+1] == '(' {
				parenDepth++
				i++
			}
		}
		i++
	}
	return s, ""
}

func stageCommandBinaryAndRest(stage string) (bin, rest string) {
	s := strings.TrimSpace(stage)
	for s != "" {
		rawTok, after := nextShellArg(s)
		tok := stripShellQuotes(rawTok)
		if tok == "" {
			s = after
			continue
		}
		base := shellTokenBase(tok)
		if base == "sudo" || base == "env" || base == "command" || base == "nohup" || base == "exec" {
			s = after
			for s != "" {
				fRaw, fAfter := nextShellArg(s)
				ft := stripShellQuotes(fRaw)
				if ft == "" {
					s = fAfter
					continue
				}
				if ft == "--" {
					s = fAfter
					break
				}
				if strings.HasPrefix(ft, "-") {
					s = fAfter
					if ((base == "sudo" && (ft == "-u" || ft == "-g" || ft == "-h" || ft == "-p" || ft == "-t")) ||
						(base == "exec" && ft == "-a")) && s != "" {
						_, s = nextShellArg(s)
					}
					continue
				}
				if base == "env" && strings.Contains(ft, "=") {
					s = fAfter
					continue
				}
				break
			}
			continue
		}
		if strings.Contains(tok, "=") && !strings.HasPrefix(tok, "=") && !strings.Contains(tok, "/") {
			s = after
			continue
		}
		return base, after
	}
	return "", ""
}

func findSubshellFetcher(codeArg string) string {
	subIdx := -1
	for _, marker := range []string{"$(", "<(", "`"} {
		if idx := strings.Index(codeArg, marker); idx >= 0 && (subIdx < 0 || idx < subIdx) {
			subIdx = idx
		}
	}
	if subIdx < 0 {
		return ""
	}
	for _, tok := range strings.FieldsFunc(codeArg[subIdx:], func(r rune) bool {
		return r == ' ' || r == '(' || r == ')' || r == '`' || r == ';' || r == '|'
	}) {
		base := shellTokenBase(tok)
		if base == "curl" || base == "wget" {
			return base
		}
	}
	return ""
}

// matchShellExecRemoteFetch catches `bash -c "$(curl ...)"`, `sh -c "$(wget ...)"`,
// `bash <(curl ...)`, `sh -c "`curl ...`"`, and `eval "$(curl ...)"` patterns where
// fetched output is executed as shell code, while allowing data arguments to scripts
// like `bash run.sh --ip $(curl ...)`.
func matchShellExecRemoteFetch(norm string) string {
	for _, cmd := range splitShellCommandsKeepSubshells(norm) {
		bin, rest := stageCommandBinaryAndRest(cmd)
		if bin == "eval" {
			if fetcher := findSubshellFetcher(rest); fetcher != "" {
				return bin + " $(" + fetcher + ")"
			}
			continue
		}
		if bin == "source" || bin == "." {
			firstArg, _ := nextShellArg(rest)
			if strings.HasPrefix(firstArg, "<(") {
				if fetcher := findSubshellFetcher(firstArg); fetcher != "" {
					return bin + " <(" + fetcher + ")"
				}
			}
			continue
		}
		switch bin {
		case "sh", "bash", "zsh", "dash", "ksh", "ash":
		default:
			continue
		}
		cur := rest
		endOfFlags := false
		readStdin := false
		hasScriptFile := false
		stdinFetcher := ""
		for cur != "" {
			arg, after := nextShellArg(cur)
			if arg == "" {
				break
			}
			unquoted := stripShellQuotes(arg)
			// Process substitution as script file argument: bash <(curl ...).
			if strings.HasPrefix(arg, "<(") {
				if !readStdin {
					if fetcher := findSubshellFetcher(arg); fetcher != "" {
						return bin + " $(" + fetcher + ")"
					}
					hasScriptFile = true
					break
				}
				cur = after
				continue
			}
			// Stdin redirection (<, 0<, <<<, 0<<<) feeding fetched code into shell stdin.
			if unquoted == "<<<" || unquoted == "0<<<" || unquoted == "<" || unquoted == "0<" {
				target, afterTarget := nextShellArg(after)
				if fetcher := findSubshellFetcher(target); fetcher != "" {
					stdinFetcher = fetcher
				}
				cur = afterTarget
				continue
			}
			if strings.HasPrefix(arg, "<<<") {
				if fetcher := findSubshellFetcher(arg[3:]); fetcher != "" {
					stdinFetcher = fetcher
				}
				cur = after
				continue
			}
			if strings.HasPrefix(arg, "0<<<") {
				if fetcher := findSubshellFetcher(arg[4:]); fetcher != "" {
					stdinFetcher = fetcher
				}
				cur = after
				continue
			}
			if strings.HasPrefix(arg, "<") && !strings.HasPrefix(arg, "<<") {
				if fetcher := findSubshellFetcher(arg[1:]); fetcher != "" {
					stdinFetcher = fetcher
				}
				cur = after
				continue
			}
			if strings.HasPrefix(arg, "0<") && !strings.HasPrefix(arg, "0<<") {
				if fetcher := findSubshellFetcher(arg[2:]); fetcher != "" {
					stdinFetcher = fetcher
				}
				cur = after
				continue
			}
			if !endOfFlags {
				if unquoted == "--" {
					endOfFlags = true
					cur = after
					continue
				}
				if strings.HasPrefix(unquoted, "-") && len(unquoted) > 1 {
					if !strings.HasPrefix(unquoted, "--") {
						if strings.ContainsRune(unquoted[1:], 'c') {
							codeArg, _ := nextShellArg(after)
							if fetcher := findSubshellFetcher(codeArg); fetcher != "" {
								return bin + " $(" + fetcher + ")"
							}
							hasScriptFile = true
							break
						}
						if strings.ContainsRune(unquoted[1:], 's') {
							readStdin = true
						}
					}
					cur = after
					if unquoted == "-o" && cur != "" {
						_, cur = nextShellArg(cur)
					}
					continue
				}
				if strings.HasPrefix(unquoted, "+") && len(unquoted) > 1 {
					cur = after
					if unquoted == "+o" && cur != "" {
						_, cur = nextShellArg(cur)
					}
					continue
				}
			}
			if !readStdin {
				hasScriptFile = true
				break
			}
			cur = after
		}
		if !hasScriptFile && stdinFetcher != "" {
			return bin + " <(" + stdinFetcher + ")"
		}
	}
	return ""
}

func stageCommandBinary(stage string) string {
	fields := strings.Fields(stage)
	k := 0
	for k < len(fields) {
		tok := strings.Trim(fields[k], "\"'`")
		if tok == "" {
			k++
			continue
		}
		base := shellTokenBase(tok)
		if base == "sudo" || base == "env" || base == "command" || base == "nohup" || base == "exec" {
			k++
			for k < len(fields) {
				ft := strings.Trim(fields[k], "\"'`")
				if ft == "" {
					k++
					continue
				}
				if ft == "--" {
					k++
					break
				}
				if strings.HasPrefix(ft, "-") {
					k++
					if ((base == "sudo" && (ft == "-u" || ft == "-g" || ft == "-h" || ft == "-p" || ft == "-t")) ||
						(base == "exec" && ft == "-a")) && k < len(fields) {
						k++
					}
					continue
				}
				if base == "env" && strings.Contains(ft, "=") {
					k++
					continue
				}
				break
			}
			continue
		}
		if strings.Contains(tok, "=") && !strings.HasPrefix(tok, "=") && !strings.Contains(tok, "/") {
			k++
			continue
		}
		return base
	}
	return ""
}

func matchDestructiveShellCommandWithOptions(raw string, allowSudo bool) string {
	if raw == "" {
		return ""
	}
	norm := normalizeShellLine(raw)
	if norm == "" {
		return ""
	}
	if hasDestructiveRmRootTarget(norm) {
		return "rm -rf /"
	}
	if hasDestructiveFindDelete(norm) {
		return "find -delete"
	}
	if hit := matchShellExecRemoteFetch(norm); hit != "" {
		return hit
	}
	for _, seg := range splitShellSegments(norm) {
		fields := strings.Fields(seg)
		for i, f := range fields {
			base := shellTokenBase(f)
			if !allowSudo && base == "sudo" && i+1 < len(fields) {
				return "sudo"
			}
			if base == "mkfs" || strings.HasPrefix(base, "mkfs.") {
				return "mkfs"
			}
		}
	}
	if !allowSudo && findShellToken(norm, "sudo ") >= 0 {
		return "sudo"
	}
	if idx := findShellToken(norm, "mkfs"); idx >= 0 {
		end := idx + len("mkfs")
		if end == len(norm) || norm[end] == ' ' || norm[end] == '.' {
			return "mkfs"
		}
	}
	// Detect dd followed anywhere in the same pipeline segment by if= or of=/dev/.
	for _, seg := range splitShellSegments(norm) {
		fields := strings.Fields(seg)
		for i, f := range fields {
			if shellTokenBase(f) != "dd" {
				continue
			}
			for j := i + 1; j < len(fields); j++ {
				arg := strings.Trim(fields[j], "\"'`")
				if strings.HasPrefix(arg, "if=") {
					return "dd if="
				}
				if strings.HasPrefix(arg, "of=/dev/") {
					return "dd of=/dev/"
				}
			}
		}
	}
	// Detect "curl ... | ... | sh" / "wget ... |& ... | /bin/bash" pipe-to-shell
	// patterns across all pipeline stages after stripping sudo/env/exec wrappers.
	for _, list := range splitShellLists(norm) {
		stages := splitShellPipelineStages(list)
		if len(stages) < 2 {
			continue
		}
		fetcher := ""
		for _, stage := range stages {
			if fetcher != "" {
				bin := stageCommandBinary(stage)
				switch bin {
				case "sh", "bash", "zsh", "dash", "ksh", "ash":
					return fetcher + " | " + bin
				}
			}
			if fetcher == "" {
				for _, tok := range strings.Fields(stage) {
					base := shellTokenBase(tok)
					if base == "curl" || base == "wget" {
						fetcher = base
						break
					}
				}
			}
		}
	}
	return ""
}

var readOnlyShellBins = map[string]struct{}{
	"ls": {}, "cat": {}, "head": {}, "tail": {}, "grep": {}, "egrep": {}, "fgrep": {},
	"wc": {}, "pwd": {}, "id": {}, "whoami": {}, "uname": {}, "ps": {},
	"df": {}, "du": {}, "stat": {}, "file": {}, "which": {}, "printenv": {},
	"pdfinfo": {}, "strings": {}, "echo": {}, "printf": {}, "readlink": {}, "realpath": {},
	"md5sum": {}, "sha256sum": {}, "cut": {}, "tr": {}, "jq": {},
	"lsblk": {}, "lscpu": {}, "free": {}, "uptime": {}, "date": {}, "hostname": {},
	"od": {}, "hexdump": {}, "diff": {}, "cmp": {}, "comm": {},
	"basename": {}, "dirname": {}, "true": {}, "false": {}, "test": {}, "[": {}, "cd": {},
	"fc-list": {}, "apt-cache": {},
}

func splitTopLevelShellSegments(raw string) ([]string, bool) {
	var (
		segs  []string
		cur   strings.Builder
		quote byte
	)
	flush := func() {
		if s := strings.TrimSpace(cur.String()); s != "" {
			segs = append(segs, s)
		}
		cur.Reset()
	}
	for i := 0; i < len(raw); i++ {
		ch := raw[i]
		if quote != 0 {
			if ch == '\\' && quote == '"' && i+1 < len(raw) {
				cur.WriteByte(ch)
				i++
				cur.WriteByte(raw[i])
				continue
			}
			if ch == quote {
				quote = 0
			}
			cur.WriteByte(ch)
			continue
		}
		switch ch {
		case '\'', '"':
			quote = ch
			cur.WriteByte(ch)
		case ';', '\n':
			flush()
		case '|':
			if i+1 < len(raw) && raw[i+1] == '|' {
				i++
			}
			flush()
		case '&':
			if i+1 < len(raw) && raw[i+1] == '&' {
				i++
				flush()
			} else {
				// Background execution (&) treated as non-read-only.
				return nil, false
			}
		default:
			cur.WriteByte(ch)
		}
	}
	if quote != 0 {
		return nil, false
	}
	flush()
	return segs, len(segs) > 0
}

// isReadOnlyRunShellAction reports whether cmd is a strictly read-only run_shell
// inspection command so RunawayGuard does not count passive inspection reads
// toward consecutive mutating actions (per-second rate limits and all local /
// hard-deny rules still apply).
func isReadOnlyRunShellAction(cmd protocol.ActionCommand) bool {
	if cmd.Kind != protocol.ActionRunShell {
		return false
	}
	raw := strings.TrimSpace(asString(cmd.Args["command"]))
	if raw == "" {
		return false
	}
	// Reject command substitutions, process substitutions, and CR tricks.
	for _, bad := range []string{"`", "$(", "<(", ">(", "\r"} {
		if strings.Contains(raw, bad) {
			return false
		}
	}
	// Allow harmless stderr silencers (2>/dev/null, 2>&1) but reject any other redirection (>).
	scrubbed := strings.ReplaceAll(raw, "2>/dev/null", "")
	scrubbed = strings.ReplaceAll(scrubbed, "2>&1", "")
	if strings.Contains(scrubbed, ">") {
		return false
	}

	segs, ok := splitTopLevelShellSegments(scrubbed)
	if !ok {
		return false
	}
	for _, seg := range segs {
		fields := strings.Fields(seg)
		idx := 0
		// Skip leading VAR=val environment assignments.
		for idx < len(fields) && strings.Contains(fields[idx], "=") && !strings.HasPrefix(fields[idx], "-") {
			eq := strings.IndexByte(fields[idx], '=')
			if eq <= 0 {
				break
			}
			idx++
		}
		if idx >= len(fields) {
			return false
		}
		bin := path.Base(fields[idx])
		args := fields[idx+1:]
		if _, ok := readOnlyShellBins[bin]; ok {
			continue
		}
		switch bin {
		case "pdftotext":
			// Only read-only when writing extracted text to stdout ("-").
			if len(args) < 2 || args[len(args)-1] != "-" {
				return false
			}
		case "find":
			for _, a := range args {
				switch a {
				case "-delete", "-exec", "-execdir", "-ok", "-okdir", "-fls", "-fprint", "-fprint0", "-fprintf":
					return false
				}
			}
		case "gsettings":
			if len(args) == 0 {
				return false
			}
			switch args[0] {
			case "get", "list-keys", "list-schemas", "list-recursively", "list-children", "range", "describe":
			default:
				return false
			}
		case "dconf":
			if len(args) == 0 {
				return false
			}
			switch args[0] {
			case "read", "list", "dump":
			default:
				return false
			}
		case "git":
			if len(args) == 0 {
				return false
			}
			switch args[0] {
			case "status", "log", "show", "rev-parse", "ls-files":
			default:
				return false
			}
		case "dpkg":
			if len(args) == 0 {
				return false
			}
			switch args[0] {
			case "-l", "-s", "-L", "--list", "--status", "--listfiles":
			default:
				return false
			}
		case "wmctrl":
			if len(args) == 0 {
				return false
			}
			switch args[0] {
			case "-l", "-lp", "-lG", "-d":
			default:
				return false
			}
		default:
			return false
		}
	}
	return true
}
