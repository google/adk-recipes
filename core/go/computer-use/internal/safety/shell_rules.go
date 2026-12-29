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

	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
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

func lowerASCIIByte(c byte) byte {
	if c >= 'A' && c <= 'Z' {
		return c + ('a' - 'A')
	}
	return c
}

func isCommentWordStartBefore(s string, idx int) bool {
	if idx <= 0 {
		return true
	}
	switch s[idx-1] {
	case ' ', '\t', '\r', '\n', ';', '&', '|', '(', ')':
		return true
	default:
		return false
	}
}

// normalizeShellCommand lowercases ASCII letters, strips unquoted word-start
// `#` comments (preserving line-ending newlines), joins unquoted/double-quoted
// shell line continuations (`\` + `\n` / `\r\n`), collapses horizontal
// whitespace outside quotes, and preserves unquoted newlines as command-list
// separators.
func normalizeShellCommand(raw string) string {
	var b strings.Builder
	b.Grow(len(raw))
	var quote byte
	ansiQuote := false
	prevSpace := false
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if quote == '\'' {
			if ansiQuote && c == '\\' && i+1 < len(raw) {
				b.WriteByte('\\')
				i++
				b.WriteByte(lowerASCIIByte(raw[i]))
				continue
			}
			if c == '\'' {
				quote = 0
				ansiQuote = false
			}
			b.WriteByte(lowerASCIIByte(c))
			continue
		}
		if quote == '"' {
			if c == '\\' && i+1 < len(raw) {
				if raw[i+1] == '\n' {
					i++
					continue
				}
				if raw[i+1] == '\r' && i+2 < len(raw) && raw[i+2] == '\n' {
					i += 2
					continue
				}
				b.WriteByte('\\')
				i++
				b.WriteByte(lowerASCIIByte(raw[i]))
				continue
			}
			if c == '"' {
				quote = 0
			}
			b.WriteByte(lowerASCIIByte(c))
			continue
		}
		// Unquoted context.
		if c == '#' && isCommentWordStartBefore(raw, i) {
			for i < len(raw) && raw[i] != '\n' && raw[i] != '\r' {
				i++
			}
			if i < len(raw) {
				if raw[i] == '\r' && i+1 < len(raw) && raw[i+1] == '\n' {
					i++
				}
				b.WriteByte('\n')
				prevSpace = false
			}
			continue
		}
		if c == '\\' && i+1 < len(raw) {
			if raw[i+1] == '\n' {
				i++
				continue
			}
			if raw[i+1] == '\r' && i+2 < len(raw) && raw[i+2] == '\n' {
				i += 2
				continue
			}
			prevSpace = false
			b.WriteByte('\\')
			i++
			b.WriteByte(lowerASCIIByte(raw[i]))
			continue
		}
		if c == '$' && i+1 < len(raw) && raw[i+1] == '\'' {
			prevSpace = false
			quote = '\''
			ansiQuote = true
			b.WriteString("$'")
			i++
			continue
		}
		if c == '\'' || c == '"' {
			prevSpace = false
			quote = c
			ansiQuote = false
			b.WriteByte(c)
			continue
		}
		if c == '\r' || c == '\n' {
			if c == '\r' && i+1 < len(raw) && raw[i+1] == '\n' {
				i++
			}
			b.WriteByte('\n')
			prevSpace = false
			continue
		}
		if c == ' ' || c == '\t' {
			if !prevSpace && b.Len() > 0 {
				b.WriteByte(' ')
				prevSpace = true
			}
			continue
		}
		prevSpace = false
		b.WriteByte(lowerASCIIByte(c))
	}
	return strings.TrimSpace(b.String())
}

// normalizeShellCommandBlind performs quote-blind normalization (lowercasing,
// joining `\`+newline continuations, collapsing horizontal whitespace, and
// preserving newlines without stripping `#` comments) for the fail-closed
// fallback pass that inspects quoted payloads, heredocs, and nested shells.
func normalizeShellCommandBlind(raw string) string {
	var b strings.Builder
	b.Grow(len(raw))
	prevSpace := false
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if c == '\\' && i+1 < len(raw) {
			if raw[i+1] == '\n' {
				i++
				continue
			}
			if raw[i+1] == '\r' && i+2 < len(raw) && raw[i+2] == '\n' {
				i += 2
				continue
			}
		}
		if c == '\r' || c == '\n' {
			if c == '\r' && i+1 < len(raw) && raw[i+1] == '\n' {
				i++
			}
			b.WriteByte('\n')
			prevSpace = false
			continue
		}
		if c == ' ' || c == '\t' {
			if !prevSpace && b.Len() > 0 {
				b.WriteByte(' ')
				prevSpace = true
			}
			continue
		}
		prevSpace = false
		b.WriteByte(lowerASCIIByte(c))
	}
	return strings.TrimSpace(b.String())
}

var criticalRootSystemDirs = []string{
	"etc", "usr", "bin", "sbin", "lib", "var", "boot", "sys", "proc", "dev",
	"users", "system", "library", "home",
	"applications", "opt", "root",
}

func hexVal(b byte) (byte, bool) {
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

// decodeShellWord decodes POSIX/Bash single quotes, double quotes, ANSI-C
// $'...' escapes (\xHH, \0NNN, \uHHHH, \', \\, etc.), and unquoted backslash
// escapes so obfuscated paths and binaries normalize to their effective text.
func decodeShellWord(raw string) string {
	var b strings.Builder
	b.Grow(len(raw))
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if c == '$' && i+1 < len(raw) && raw[i+1] == '\'' {
			i += 2
			for i < len(raw) && raw[i] != '\'' {
				if raw[i] == '\\' && i+1 < len(raw) {
					i++
					esc := raw[i]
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
						for digits < 2 && i+1 < len(raw) {
							hv, ok := hexVal(raw[i+1])
							if !ok {
								break
							}
							val = val*16 + hv
							i++
							digits++
						}
						if digits > 0 {
							b.WriteByte(lowerASCIIByte(val))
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
						for digits < maxDigits && i+1 < len(raw) {
							hv, ok := hexVal(raw[i+1])
							if !ok {
								break
							}
							val = val*16 + rune(hv)
							i++
							digits++
						}
						if digits > 0 {
							if val >= 'A' && val <= 'Z' {
								val += 'a' - 'A'
							}
							b.WriteRune(val)
						} else {
							b.WriteByte(esc)
						}
					default:
						if esc >= '0' && esc <= '7' {
							val := int(esc - '0')
							digits := 1
							// Leading '0' in \0NNN allows up to 3 octal digits after it.
							maxDigits := 3
							if esc == '0' {
								maxDigits = 4
							}
							for digits < maxDigits && i+1 < len(raw) && raw[i+1] >= '0' && raw[i+1] <= '7' {
								val = val*8 + int(raw[i+1]-'0')
								i++
								digits++
							}
							b.WriteByte(lowerASCIIByte(byte(val)))
						} else {
							b.WriteByte(esc)
						}
					}
					i++
					continue
				}
				b.WriteByte(raw[i])
				i++
			}
			continue
		}
		if c == '\'' {
			i++
			for i < len(raw) && raw[i] != '\'' {
				b.WriteByte(raw[i])
				i++
			}
			continue
		}
		if c == '"' {
			i++
			for i < len(raw) && raw[i] != '"' {
				if raw[i] == '\\' && i+1 < len(raw) {
					nxt := raw[i+1]
					if nxt == '"' || nxt == '\\' || nxt == '$' || nxt == '`' {
						b.WriteByte(nxt)
						i += 2
						continue
					}
				}
				if raw[i] == '`' {
					i++
					continue
				}
				b.WriteByte(raw[i])
				i++
			}
			continue
		}
		if c == '`' {
			continue
		}
		if c == '\\' && i+1 < len(raw) {
			i++
			b.WriteByte(raw[i])
			continue
		}
		b.WriteByte(c)
	}
	return b.String()
}

func stripShellQuotes(raw string) string {
	return decodeShellWord(raw)
}

// normalizeHomeParamExpansion rewrites ${home...} parameter expansion forms
// (such as ${home:?}, ${home:-/tmp}, ${home%/}, ${home%%/*}) to "$home", and
// ${home:+alt}/${home+alt} to "alt".
func normalizeHomeParamExpansion(s string) string {
	if !strings.Contains(s, "${home") {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	i := 0
	for i < len(s) {
		idx := strings.Index(s[i:], "${home")
		if idx < 0 {
			b.WriteString(s[i:])
			break
		}
		b.WriteString(s[i : i+idx])
		pos := i + idx
		afterName := pos + len("${home")
		if afterName >= len(s) {
			b.WriteString(s[pos:])
			break
		}
		op := s[afterName]
		// Ensure "home" is not a prefix of another variable name like ${home_dir}.
		if isShellWordChar(op) {
			b.WriteString("${home")
			i = afterName
			continue
		}
		// Find matching '}'.
		depth := 1
		end := afterName
		for end < len(s) && depth > 0 {
			if s[end] == '\\' && end+1 < len(s) {
				end += 2
				continue
			}
			if s[end] == '{' {
				depth++
			} else if s[end] == '}' {
				depth--
				if depth == 0 {
					break
				}
			}
			end++
		}
		if depth != 0 {
			b.WriteString(s[pos:])
			break
		}
		body := s[afterName:end]
		switch {
		case body == "":
			b.WriteString("$home")
		case strings.HasPrefix(body, ":+"):
			b.WriteString(body[2:])
		case strings.HasPrefix(body, "+"):
			b.WriteString(body[1:])
		case op == ':' || op == '-' || op == '?' || op == '=' || op == '%' || op == ',' || op == '^':
			b.WriteString("$home")
		default:
			b.WriteString(s[pos : end+1])
		}
		i = end + 1
	}
	return b.String()
}

const (
	maxBraceExpansions = 64
	maxBraceDepth      = 4
)

// expandShellBraces expands unquoted bash brace lists such as `/{usr,etc}` or
// `~/{*,.*}` while leaving `${...}` parameter expansions intact and capping
// output cardinality to preserve the <100us hard-deny budget.
func expandShellBraces(raw string) []string {
	if !strings.Contains(raw, "{") || !strings.Contains(raw, ",") {
		return []string{raw}
	}
	return expandShellBracesRec(raw, 0)
}

type shellQuoteState struct {
	quote     byte
	ansiQuote bool
}

// advance consumes quote transitions and backslash escapes at s[i].
// When handled is true, s[i..next] is quoted or escaped and must not be treated
// as an unquoted shell metacharacter; the caller should set i = next and continue.
func (q *shellQuoteState) advance(s string, i int) (next int, handled bool) {
	c := s[i]
	if q.quote == '\'' {
		if q.ansiQuote && c == '\\' && i+1 < len(s) {
			return i + 1, true
		}
		if c == '\'' {
			q.quote = 0
			q.ansiQuote = false
		}
		return i, true
	}
	if q.quote == '"' {
		if c == '\\' && i+1 < len(s) {
			return i + 1, true
		}
		if c == '"' {
			q.quote = 0
		}
		return i, true
	}
	if c == '\\' && i+1 < len(s) {
		return i + 1, true
	}
	if c == '$' && i+1 < len(s) && s[i+1] == '\'' {
		q.quote = '\''
		q.ansiQuote = true
		return i + 1, true
	}
	if c == '\'' || c == '"' {
		q.quote = c
		q.ansiQuote = false
		return i, true
	}
	return i, false
}

func expandShellBracesRec(raw string, depth int) []string {
	if depth >= maxBraceDepth || !strings.Contains(raw, "{") || !strings.Contains(raw, ",") {
		return []string{raw}
	}
	var qs shellQuoteState
	openIdx := -1
	closeIdx := -1
	var commas []int
	braceDepth := 0
	for i := 0; i < len(raw); i++ {
		if next, handled := qs.advance(raw, i); handled {
			i = next
			continue
		}
		c := raw[i]
		if c == '{' {
			if braceDepth == 0 {
				// Skip `${...}` parameter expansions.
				if i > 0 && raw[i-1] == '$' {
					pDepth := 1
					j := i + 1
					for j < len(raw) && pDepth > 0 {
						if raw[j] == '\\' && j+1 < len(raw) {
							j += 2
							continue
						}
						if raw[j] == '{' {
							pDepth++
						} else if raw[j] == '}' {
							pDepth--
						}
						j++
					}
					i = j - 1
					continue
				}
				openIdx = i
				commas = commas[:0]
			}
			braceDepth++
			continue
		}
		if c == ',' && braceDepth == 1 && openIdx >= 0 {
			commas = append(commas, i)
			continue
		}
		if c == '}' && braceDepth > 0 {
			braceDepth--
			if braceDepth == 0 && openIdx >= 0 {
				if len(commas) > 0 {
					closeIdx = i
					break
				}
				openIdx = -1
			}
		}
	}
	if openIdx < 0 || closeIdx < 0 || len(commas) == 0 {
		return []string{raw}
	}
	prefix := raw[:openIdx]
	suffix := raw[closeIdx+1:]
	out := make([]string, 0, len(commas)+1)
	altStart := openIdx + 1
	for idx := 0; idx <= len(commas); idx++ {
		altEnd := closeIdx
		if idx < len(commas) {
			altEnd = commas[idx]
		}
		candidate := prefix + raw[altStart:altEnd] + suffix
		altStart = altEnd + 1
		expanded := expandShellBracesRec(candidate, depth+1)
		for _, item := range expanded {
			out = append(out, item)
			if len(out) >= maxBraceExpansions {
				return out
			}
		}
	}
	return out
}

func decodeShellTargetPaths(raw string) []string {
	expanded := expandShellBraces(raw)
	out := make([]string, 0, len(expanded))
	for _, cand := range expanded {
		decoded := normalizeHomeParamExpansion(decodeShellWord(cand))
		if decoded != "" {
			out = append(out, decoded)
		}
	}
	return out
}

func isWildcardEntry(s string) bool {
	return s == "" || s[0] == '*' || strings.HasPrefix(s, ".*")
}

func isCwdWipeTarget(tok string) bool {
	if tok == "" {
		return false
	}
	if tok == "." || tok == "./" || tok == ".." || tok == "../" {
		return true
	}
	if strings.HasPrefix(tok, "*") || strings.HasPrefix(tok, ".*") {
		return true
	}
	if strings.HasPrefix(tok, "./") {
		rest := strings.TrimLeft(tok[2:], "/")
		if rest == "" || rest == "." || strings.HasPrefix(rest, "*") || strings.HasPrefix(rest, ".*") {
			return true
		}
	}
	return false
}

func isDestructiveRmRootPath(p string) bool {
	p = normalizeHomeParamExpansion(p)
	for _, homePrefix := range []string{"~", "$home", "${home}"} {
		if p == homePrefix {
			return true
		}
		if strings.HasPrefix(p, homePrefix+"/") {
			rest := strings.TrimLeft(p[len(homePrefix)+1:], "/")
			if rest == "" || rest == "." || isWildcardEntry(rest) {
				return true
			}
			cleanedRel := path.Clean(rest)
			if cleanedRel == "." || cleanedRel == ".." || strings.HasPrefix(cleanedRel, "../") || isWildcardEntry(cleanedRel) {
				return true
			}
		}
	}
	if !strings.HasPrefix(p, "/") {
		return false
	}
	cleaned := path.Clean(p)
	trimmed := strings.TrimLeft(cleaned, "/")
	if isWildcardEntry(trimmed) {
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
			if isWildcardEntry(afterDir) {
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
				if isWildcardEntry(sub) {
					return true
				}
			}
		}
	}
	return false
}

func splitHomePrefix(p string) (rest string, isHome bool) {
	p = normalizeHomeParamExpansion(p)
	for _, homePrefix := range []string{"~", "$home", "${home}"} {
		if p == homePrefix {
			return "", true
		}
		if strings.HasPrefix(p, homePrefix+"/") {
			return strings.TrimLeft(p[len(homePrefix)+1:], "/"), true
		}
	}
	return "", false
}

// resolveCwdPath updates the tracked working directory across absolute,
// home-relative, and relative `cd` targets (e.g. `cd / && cd usr` -> `/usr`,
// `cd ~ && cd tmp/build` -> `~/tmp/build`).
func resolveCwdPath(curCwd, target string) string {
	if target == "" {
		return "~"
	}
	if target == "-" {
		return ""
	}
	if strings.HasPrefix(target, "/") {
		return path.Clean(target)
	}
	if rest, isHome := splitHomePrefix(target); isHome {
		if rest == "" {
			return "~"
		}
		cleaned := path.Clean(rest)
		if cleaned == "." {
			return "~"
		}
		return "~/" + cleaned
	}
	if curCwd == "" {
		return ""
	}
	if curCwd == "~" {
		cleaned := path.Clean(target)
		if cleaned == "." {
			return "~"
		}
		return "~/" + cleaned
	}
	if strings.HasPrefix(curCwd, "~/") {
		cleaned := path.Clean(curCwd[2:] + "/" + target)
		if cleaned == "." {
			return "~"
		}
		return "~/" + cleaned
	}
	if strings.HasPrefix(curCwd, "/") {
		return path.Clean(curCwd + "/" + target)
	}
	return ""
}

func resolveTargetAgainstCwd(curCwd, target string) string {
	if curCwd == "" || target == "" || strings.HasPrefix(target, "/") {
		return ""
	}
	if _, isHome := splitHomePrefix(target); isHome {
		return ""
	}
	return resolveCwdPath(curCwd, target)
}

func isRedirectAmpersand(s string, i int) bool {
	if i > 0 && s[i-1] == '>' {
		return true
	}
	if i+1 < len(s) && s[i+1] == '>' {
		return true
	}
	return false
}

func isStandaloneGroupBrace(s string, i int, atCmdStart bool) bool {
	if !atCmdStart {
		return false
	}
	if i+1 >= len(s) {
		return true
	}
	nxt := s[i+1]
	return nxt == ' ' || nxt == '\t' || nxt == '\n' || nxt == ';'
}

// splitShellLists splits a normalized shell command into top-level command
// lists separated by unquoted '\n', ';', '&&', '||', or standalone '&', while
// keeping single '|' / '|&' pipes, quoted delimiters, and compound '(...)' /
// '{...}' groups intact inside each returned list. If grouping depth is
// unbalanced at EOF, it rescans ignoring grouping depth so an unclosed '(' or
// '{' can never hide subsequent commands.
func splitShellLists(norm string) []string {
	lists, unbalanced := splitShellListsPass(norm, true)
	if unbalanced {
		lists, _ = splitShellListsPass(norm, false)
	}
	return lists
}

func splitShellListsPass(norm string, trackGroups bool) ([]string, bool) {
	var lists []string
	var qs shellQuoteState
	parenDepth := 0
	braceDepth := 0
	atCmdStart := true
	start := 0
	for i := 0; i < len(norm); i++ {
		if next, handled := qs.advance(norm, i); handled {
			i = next
			atCmdStart = false
			continue
		}
		c := norm[i]
		if trackGroups {
			switch c {
			case '(':
				parenDepth++
				atCmdStart = true
				continue
			case ')':
				if parenDepth > 0 {
					parenDepth--
				}
				atCmdStart = false
				continue
			case '{':
				if isStandaloneGroupBrace(norm, i, atCmdStart) {
					braceDepth++
					atCmdStart = true
					continue
				}
				atCmdStart = false
				continue
			case '}':
				if braceDepth > 0 {
					braceDepth--
				}
				atCmdStart = false
				continue
			}
		}
		if parenDepth > 0 || braceDepth > 0 {
			switch c {
			case '\n', ';', '&', '|':
				atCmdStart = true
			case ' ', '\t':
			default:
				atCmdStart = false
			}
			continue
		}
		if c == '|' && i+1 < len(norm) && norm[i+1] == '&' {
			i++
			atCmdStart = true
			continue
		}
		if c == '\n' {
			// In POSIX shell, a newline right after '|' or '|&' continues the pipeline.
			trimmed := strings.TrimSpace(norm[start:i])
			if (strings.HasSuffix(trimmed, "|") && !strings.HasSuffix(trimmed, "||")) ||
				strings.HasSuffix(trimmed, "|&") {
				atCmdStart = true
				continue
			}
			if trimmed != "" {
				lists = append(lists, trimmed)
			}
			start = i + 1
			atCmdStart = true
			continue
		}
		if c == ';' {
			if seg := strings.TrimSpace(norm[start:i]); seg != "" {
				lists = append(lists, seg)
			}
			start = i + 1
			atCmdStart = true
			continue
		}
		if c == '&' {
			if isRedirectAmpersand(norm, i) {
				continue
			}
			if seg := strings.TrimSpace(norm[start:i]); seg != "" {
				lists = append(lists, seg)
			}
			if i+1 < len(norm) && norm[i+1] == '&' {
				i++
			}
			start = i + 1
			atCmdStart = true
			continue
		}
		if c == '|' && i+1 < len(norm) && norm[i+1] == '|' {
			if seg := strings.TrimSpace(norm[start:i]); seg != "" {
				lists = append(lists, seg)
			}
			i++
			start = i + 1
			atCmdStart = true
			continue
		}
		if c == '|' {
			atCmdStart = true
			continue
		}
		if c != ' ' && c != '\t' {
			atCmdStart = false
		}
	}
	if seg := strings.TrimSpace(norm[start:]); seg != "" {
		lists = append(lists, seg)
	}
	return lists, parenDepth != 0 || braceDepth != 0
}

// splitShellPipelineStages splits a command list into top-level pipeline stages
// separated by unquoted '|' or '|&'. If grouping depth is unbalanced at EOF, it
// rescans ignoring grouping depth.
func splitShellPipelineStages(list string) []string {
	stages, unbalanced := splitShellPipelineStagesPass(list, true)
	if unbalanced {
		stages, _ = splitShellPipelineStagesPass(list, false)
	}
	return stages
}

func splitShellPipelineStagesPass(list string, trackGroups bool) ([]string, bool) {
	var stages []string
	var qs shellQuoteState
	parenDepth := 0
	braceDepth := 0
	atCmdStart := true
	start := 0
	for i := 0; i < len(list); i++ {
		if next, handled := qs.advance(list, i); handled {
			i = next
			atCmdStart = false
			continue
		}
		c := list[i]
		if trackGroups {
			switch c {
			case '(':
				parenDepth++
				atCmdStart = true
				continue
			case ')':
				if parenDepth > 0 {
					parenDepth--
				}
				atCmdStart = false
				continue
			case '{':
				if isStandaloneGroupBrace(list, i, atCmdStart) {
					braceDepth++
					atCmdStart = true
					continue
				}
				atCmdStart = false
				continue
			case '}':
				if braceDepth > 0 {
					braceDepth--
				}
				atCmdStart = false
				continue
			}
		}
		if parenDepth > 0 || braceDepth > 0 {
			switch c {
			case '\n', ';', '&', '|':
				atCmdStart = true
			case ' ', '\t':
			default:
				atCmdStart = false
			}
			continue
		}
		if c == '|' {
			if i+1 < len(list) && list[i+1] == '|' {
				i++
				atCmdStart = true
				continue
			}
			stages = append(stages, strings.TrimSpace(list[start:i]))
			if i+1 < len(list) && list[i+1] == '&' {
				i++
			}
			start = i + 1
			atCmdStart = true
			continue
		}
		if c != ' ' && c != '\t' && c != '\n' {
			atCmdStart = false
		}
	}
	stages = append(stages, strings.TrimSpace(list[start:]))
	return stages, parenDepth != 0 || braceDepth != 0
}

// splitShellSegments splits a normalized shell command into individual pipeline
// stages / simple commands separated by unquoted '\n', ';', '|', '&', '(', or ')'.
func splitShellSegments(norm string) []string {
	var segs []string
	var qs shellQuoteState
	start := 0
	for i := 0; i < len(norm); i++ {
		if next, handled := qs.advance(norm, i); handled {
			i = next
			continue
		}
		c := norm[i]
		if c == '&' && isRedirectAmpersand(norm, i) {
			continue
		}
		if c == '\n' || c == ';' || c == '|' || c == '&' || c == '(' || c == ')' {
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
	tok := decodeShellWord(rawTok)
	if tok == "" || strings.HasPrefix(tok, "-") || strings.HasSuffix(tok, "/") {
		return ""
	}
	return path.Base(tok)
}

func splitShellArgs(s string) []string {
	var args []string
	cur := strings.TrimSpace(s)
	for cur != "" {
		arg, rest := nextShellArg(cur)
		if arg == "" {
			break
		}
		args = append(args, arg)
		cur = rest
	}
	return args
}

func isShellInterpreterBinary(bin string) bool {
	switch bin {
	case "sh", "bash", "zsh", "dash", "ksh", "ash":
		return true
	default:
		return false
	}
}

func hasDestructiveRmRootTarget(norm string, initialCwd string) bool {
	return hasDestructiveRmRootTargetRec(norm, initialCwd, 0)
}

func hasDestructiveRmRootTargetRec(norm string, initialCwd string, depth int) bool {
	if depth > 4 {
		return false
	}
	// Track chained `cd <home/root> && rm -rf *` across sequential lists and relative `cd`.
	cwd := ""
	if trimmedCwd := strings.TrimSpace(initialCwd); trimmedCwd != "" {
		normCwd := normalizeShellCommand(trimmedCwd)
		if decoded := decodeShellTargetPaths(normCwd); len(decoded) > 0 {
			cwd = resolveCwdPath("", decoded[0])
		}
	}
	for _, seg := range splitShellSegments(norm) {
		tokens := splitShellArgs(seg)
		if len(tokens) == 0 {
			continue
		}
		bin, rest := stageCommandBinaryAndRest(seg)
		if bin == "cd" {
			target := ""
			restTokens := splitShellArgs(rest)
			for j := 0; j < len(restTokens); j++ {
				t := decodeShellWord(restTokens[j])
				if t == "" || t == "--" {
					continue
				}
				if strings.HasPrefix(t, "-") && len(t) > 1 {
					continue
				}
				if cands := decodeShellTargetPaths(restTokens[j]); len(cands) > 0 {
					target = cands[0]
				}
				break
			}
			cwd = resolveCwdPath(cwd, target)
			continue
		}
		// Recurse into `bash -c "..."` / `sh -c "..."`, `eval "..."`, and `$(...)`/backtick
		// command substitutions while propagating the tracked cwd.
		if isShellInterpreterBinary(bin) {
			if code := extractShellDashCCode(rest); code != "" {
				if hasDestructiveRmRootTargetRec(normalizeShellCommand(code), cwd, depth+1) {
					return true
				}
			}
		} else if bin == "eval" && rest != "" {
			if decodedCode := decodeShellWord(rest); decodedCode != "" {
				if hasDestructiveRmRootTargetRec(normalizeShellCommand(decodedCode), cwd, depth+1) {
					return true
				}
			}
		}
		for _, sub := range extractCommandSubstitutions(seg) {
			if hasDestructiveRmRootTargetRec(sub, cwd, depth+1) {
				return true
			}
		}
		cwdIsDestructive := cwd != "" && isDestructiveRmRootPath(cwd)
		for i := 0; i < len(tokens); i++ {
			if shellTokenBase(tokens[i]) != "rm" {
				continue
			}
			hasRecursive := false
			endOfFlags := false
			hasDestructiveTarget := false
			for j := i + 1; j < len(tokens); j++ {
				tok := decodeShellWord(tokens[j])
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
				for _, cand := range decodeShellTargetPaths(tokens[j]) {
					if isDestructiveRmRootPath(cand) || (cwdIsDestructive && isCwdWipeTarget(cand)) {
						hasDestructiveTarget = true
						break
					}
					if resolved := resolveTargetAgainstCwd(cwd, cand); resolved != "" && isDestructiveRmRootPath(resolved) {
						hasDestructiveTarget = true
						break
					}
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

func extractShellDashCCode(rest string) string {
	cur := rest
	for cur != "" {
		arg, after := nextShellArg(cur)
		if arg == "" {
			break
		}
		unq := decodeShellWord(arg)
		if unq == "--" {
			break
		}
		if strings.HasPrefix(unq, "-") && !strings.HasPrefix(unq, "--") && strings.ContainsRune(unq[1:], 'c') {
			codeArg, afterCode := nextShellArg(after)
			decoded := decodeShellWord(codeArg)
			if decoded == "--" && afterCode != "" {
				codeArg, _ = nextShellArg(afterCode)
				decoded = decodeShellWord(codeArg)
			}
			return decoded
		}
		if !strings.HasPrefix(unq, "-") && !strings.HasPrefix(unq, "+") {
			break
		}
		cur = after
		if (unq == "-o" || unq == "+o" || unq == "--rcfile" || unq == "--init-file") && cur != "" {
			_, cur = nextShellArg(cur)
		}
	}
	return ""
}

func isFindGlobalOption(tok string) bool {
	switch tok {
	case "--", "-h", "-l", "-p", "-e", "-x", "-d", "-s", "-f":
		return true
	}
	return strings.HasPrefix(tok, "-o") && len(tok) > 2 && tok[2] >= '0' && tok[2] <= '9'
}

func isFindDebugArg(tok string) bool {
	switch tok {
	case "exec", "opt", "rates", "search", "stat", "time", "tree", "all", "help":
		return true
	}
	return strings.Contains(tok, ",") && !strings.HasPrefix(tok, "/") && !strings.HasPrefix(tok, "~") && !strings.HasPrefix(tok, ".")
}

func hasDestructiveFindDelete(norm string, initialCwd string) bool {
	return hasDestructiveFindDeleteRec(norm, initialCwd, 0)
}

func hasDestructiveFindDeleteRec(norm string, initialCwd string, depth int) bool {
	if depth > 4 {
		return false
	}
	cwd := ""
	if trimmedCwd := strings.TrimSpace(initialCwd); trimmedCwd != "" {
		normCwd := normalizeShellCommand(trimmedCwd)
		if decoded := decodeShellTargetPaths(normCwd); len(decoded) > 0 {
			cwd = resolveCwdPath("", decoded[0])
		}
	}
	for _, seg := range splitShellSegments(norm) {
		tokens := splitShellArgs(seg)
		if len(tokens) == 0 {
			continue
		}
		bin, rest := stageCommandBinaryAndRest(seg)
		if bin == "cd" {
			target := ""
			for _, rt := range splitShellArgs(rest) {
				t := decodeShellWord(rt)
				if t == "" || t == "--" || (strings.HasPrefix(t, "-") && len(t) > 1) {
					continue
				}
				if cands := decodeShellTargetPaths(rt); len(cands) > 0 {
					target = cands[0]
				}
				break
			}
			cwd = resolveCwdPath(cwd, target)
			continue
		}
		if isShellInterpreterBinary(bin) {
			if code := extractShellDashCCode(rest); code != "" {
				if hasDestructiveFindDeleteRec(normalizeShellCommand(code), cwd, depth+1) {
					return true
				}
			}
		} else if bin == "eval" && rest != "" {
			if decodedCode := decodeShellWord(rest); decodedCode != "" {
				if hasDestructiveFindDeleteRec(normalizeShellCommand(decodedCode), cwd, depth+1) {
					return true
				}
			}
		}
		for _, sub := range extractCommandSubstitutions(seg) {
			if hasDestructiveFindDeleteRec(sub, cwd, depth+1) {
				return true
			}
		}
		cwdIsDestructive := cwd != "" && isDestructiveRmRootPath(cwd)
		for i := 0; i < len(tokens); i++ {
			if shellTokenBase(tokens[i]) != "find" {
				continue
			}
			hasAnyExplicitPath := false
			hasDestructivePath := false
			hasDeleteAction := false
			hasNarrowingPred := false
			inExec := false
			inExpr := false
			negated := false
			for j := i + 1; j < len(tokens); j++ {
				tok := decodeShellWord(tokens[j])
				if tok == "" {
					continue
				}
				if inExec {
					if tok == ";" || tok == "\\;" || tok == "+" {
						inExec = false
					}
					continue
				}
				if !inExpr {
					if isFindGlobalOption(tok) {
						if tok == "-d" && j+1 < len(tokens) && isFindDebugArg(decodeShellWord(tokens[j+1])) {
							j++
						}
						continue
					}
					if strings.HasPrefix(tok, "-") || tok == "!" || tok == "\\!" || tok == "(" {
						inExpr = true
					} else {
						hasAnyExplicitPath = true
						for _, cand := range decodeShellTargetPaths(tokens[j]) {
							if isDestructiveRmRootPath(cand) || (cwdIsDestructive && isCwdWipeTarget(cand)) {
								hasDestructivePath = true
								break
							}
							if resolved := resolveTargetAgainstCwd(cwd, cand); resolved != "" && isDestructiveRmRootPath(resolved) {
								hasDestructivePath = true
								break
							}
						}
						continue
					}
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
							pat = decodeShellWord(tokens[j+1])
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
			}
			if !hasAnyExplicitPath && cwdIsDestructive {
				hasDestructivePath = true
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
	var qs shellQuoteState
	parenDepth := 0
	start := 0
	for i := 0; i < len(norm); i++ {
		if next, handled := qs.advance(norm, i); handled {
			i = next
			continue
		}
		c := norm[i]
		if c == '(' {
			parenDepth++
			continue
		}
		if c == ')' {
			if parenDepth > 0 {
				parenDepth--
			}
			continue
		}
		if parenDepth > 0 {
			continue
		}
		if c == '\n' || c == ';' {
			if seg := strings.TrimSpace(norm[start:i]); seg != "" {
				cmds = append(cmds, seg)
			}
			start = i + 1
		} else if c == '&' {
			if isRedirectAmpersand(norm, i) || (i > 0 && norm[i-1] == '|') {
				continue
			}
			if seg := strings.TrimSpace(norm[start:i]); seg != "" {
				cmds = append(cmds, seg)
			}
			if i+1 < len(norm) && norm[i+1] == '&' {
				i++
			}
			start = i + 1
		} else if c == '|' && i+1 < len(norm) && norm[i+1] == '|' {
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
// ANSI-C $'...' strings, $(...), <(...), and backtick command substitutions
// intact as a single arg.
func nextShellArg(s string) (arg, rest string) {
	s = strings.TrimLeft(s, " \t")
	if s == "" {
		return "", ""
	}
	var quote byte
	ansiQuote := false
	parenDepth := 0
	inBacktick := false
	i := 0
	for i < len(s) {
		c := s[i]
		if quote == '\'' {
			if ansiQuote && c == '\\' && i+1 < len(s) {
				i += 2
				continue
			}
			if c == '\'' {
				quote = 0
				ansiQuote = false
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
			if c == '$' && i+1 < len(s) && s[i+1] == '\'' {
				quote = '\''
				ansiQuote = true
				i += 2
				continue
			}
			switch c {
			case '\'', '"':
				quote = c
				ansiQuote = false
			case '(':
				parenDepth++
			case ')':
				parenDepth--
			}
			i++
			continue
		}
		if c == '$' && i+1 < len(s) && s[i+1] == '\'' {
			quote = '\''
			ansiQuote = true
			i += 2
			continue
		}
		switch c {
		case ' ', '\t':
			return s[:i], strings.TrimLeft(s[i:], " \t")
		case '\'', '"':
			quote = c
			ansiQuote = false
		case '`':
			inBacktick = true
		case '$', '<', '>':
			if i+1 < len(s) && s[i+1] == '(' {
				parenDepth++
				i++
			}
		}
		i++
	}
	return s, ""
}

func isShellEnvAssignment(tok string) bool {
	eq := strings.IndexByte(tok, '=')
	if eq <= 0 {
		return false
	}
	for i := 0; i < eq; i++ {
		c := tok[i]
		isAlpha := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
		isDigit := c >= '0' && c <= '9'
		if i == 0 && !isAlpha {
			return false
		}
		if !isAlpha && !isDigit {
			return false
		}
	}
	return true
}

func wrapperFlagTakesArg(wrapper, flag string) bool {
	switch wrapper {
	case "sudo":
		switch flag {
		case "-u", "-g", "-h", "-p", "-t", "-c", "-r", "-d":
			return true
		}
	case "env":
		switch flag {
		case "-u", "-c", "-p", "--unset", "--chdir", "--block-signal", "--default-signal", "--ignore-signal":
			return true
		}
	case "exec":
		return flag == "-a"
	case "timeout":
		switch flag {
		case "-k", "-s", "--kill-after", "--signal":
			return true
		}
	case "nice":
		return flag == "-n" || flag == "--adjustment"
	case "ionice":
		switch flag {
		case "-c", "-n", "--class", "--classdata":
			return true
		}
	case "stdbuf":
		switch flag {
		case "-i", "-o", "-e", "--input", "--output", "--error":
			return true
		}
	case "time":
		switch flag {
		case "-f", "-o", "--format", "--output":
			return true
		}
	}
	return false
}

func isTransparentCommandWrapper(base string) bool {
	switch base {
	case "sudo", "env", "command", "builtin", "nohup", "exec", "timeout", "nice", "ionice", "stdbuf", "time", "setsid":
		return true
	default:
		return false
	}
}

// unwrapStageLeadingWrappers strips leading VAR=val assignments and transparent
// command wrappers (sudo, env, timeout, nice, ionice, stdbuf, nohup, time,
// command, builtin, exec, setsid), returning the remaining command string.
func unwrapStageLeadingWrappers(stage string) string {
	s := strings.TrimSpace(stage)
	for steps := 0; s != "" && steps < 16; steps++ {
		rawTok, after := nextShellArg(s)
		tok := decodeShellWord(rawTok)
		if tok == "" {
			s = after
			continue
		}
		if isShellEnvAssignment(tok) {
			s = after
			continue
		}
		base := shellTokenBase(tok)
		if !isTransparentCommandWrapper(base) {
			return s
		}
		s = after
		for s != "" {
			fRaw, fAfter := nextShellArg(s)
			ft := decodeShellWord(fRaw)
			if ft == "" {
				s = fAfter
				continue
			}
			if ft == "--" {
				s = fAfter
				break
			}
			if base == "env" && (ft == "-s" || ft == "--split-string") && fAfter != "" {
				splitRaw, afterSplit := nextShellArg(fAfter)
				decodedSplit := strings.TrimSpace(decodeShellWord(splitRaw))
				if decodedSplit != "" {
					if afterSplit != "" {
						s = decodedSplit + " " + afterSplit
					} else {
						s = decodedSplit
					}
				} else {
					s = afterSplit
				}
				continue
			}
			if strings.HasPrefix(ft, "-") {
				s = fAfter
				if wrapperFlagTakesArg(base, ft) && s != "" {
					// After lowercasing, `sudo -H` (--set-home) / `sudo -P` (--preserve-groups)
					// collide with `-h <host>` / `-p <prompt>`. Avoid swallowing a following
					// flag, env assignment, wrapper, or shell/destructive binary as an arg.
					if base == "sudo" && (ft == "-h" || ft == "-p") {
						nxtRaw, _ := nextShellArg(s)
						nxtTok := decodeShellWord(nxtRaw)
						nxtBase := shellTokenBase(nxtTok)
						if strings.HasPrefix(nxtTok, "-") || isShellEnvAssignment(nxtTok) ||
							isShellInterpreterBinary(nxtBase) || isTransparentCommandWrapper(nxtBase) ||
							nxtBase == "rm" || nxtBase == "find" || nxtBase == "eval" {
							continue
						}
					}
					_, s = nextShellArg(s)
				}
				continue
			}
			if (base == "env" || base == "sudo") && isShellEnvAssignment(ft) {
				s = fAfter
				continue
			}
			break
		}
		// `timeout` requires one positional <duration> argument before the command.
		if base == "timeout" && s != "" {
			_, s = nextShellArg(s)
		}
	}
	return s
}

func stageCommandBinaryAndRest(stage string) (bin, rest string) {
	s := unwrapStageLeadingWrappers(stage)
	if s == "" {
		return "", ""
	}
	rawTok, after := nextShellArg(s)
	tok := decodeShellWord(rawTok)
	if tok == "" {
		return "", ""
	}
	return shellTokenBase(tok), after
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
		return r == ' ' || r == '\t' || r == '\n' || r == '(' || r == ')' || r == '`' || r == ';' || r == '|'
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
	return matchShellExecRemoteFetchRec(norm, 0)
}

func matchShellExecRemoteFetchRec(norm string, depth int) string {
	if depth > 6 {
		return ""
	}
	for _, cmd := range splitShellCommandsKeepSubshells(norm) {
		if inner, ok := unwrapCompoundStage(unwrapStageLeadingWrappers(cmd)); ok {
			if hit := matchShellExecRemoteFetchRec(inner, depth+1); hit != "" {
				return hit
			}
			continue
		}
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
		if !isShellInterpreterBinary(bin) {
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
			unquoted := decodeShellWord(arg)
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
	bin, _ := stageCommandBinaryAndRest(stage)
	return bin
}

// unwrapCompoundStage strips a leading subshell `(...)` or brace group `{ ...; }`
// (ignoring any trailing redirections like `2>/dev/null`).
func unwrapCompoundStage(stage string) (string, bool) {
	s := strings.TrimSpace(stage)
	if s == "" {
		return "", false
	}
	var openCh, closeCh byte
	if s[0] == '(' {
		openCh, closeCh = '(', ')'
	} else if s[0] == '{' && (len(s) == 1 || s[1] == ' ' || s[1] == '\t' || s[1] == '\n') {
		openCh, closeCh = '{', '}'
	} else {
		return "", false
	}
	var qs shellQuoteState
	depth := 0
	for i := 0; i < len(s); i++ {
		if next, handled := qs.advance(s, i); handled {
			i = next
			continue
		}
		c := s[i]
		if c == openCh {
			depth++
		} else if c == closeCh {
			depth--
			if depth == 0 {
				return strings.TrimSpace(s[1:i]), true
			}
		}
	}
	return strings.TrimSpace(s[1:]), true
}

func extractCommandSubstitutions(s string) []string {
	var subs []string
	var quote byte
	ansiQuote := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if quote == '\'' {
			if ansiQuote && c == '\\' && i+1 < len(s) {
				i++
				continue
			}
			if c == '\'' {
				quote = 0
				ansiQuote = false
			}
			continue
		}
		if c == '\\' && i+1 < len(s) {
			i++
			continue
		}
		if quote == 0 && c == '$' && i+1 < len(s) && s[i+1] == '\'' {
			quote = '\''
			ansiQuote = true
			i++
			continue
		}
		if quote == 0 && c == '\'' {
			quote = '\''
			ansiQuote = false
			continue
		}
		if c == '"' {
			if quote == '"' {
				quote = 0
			} else if quote == 0 {
				quote = '"'
			}
			continue
		}
		if (c == '$' || c == '<' || c == '>') && i+1 < len(s) && s[i+1] == '(' {
			start := i + 2
			depth := 1
			var subQ shellQuoteState
			j := start
			for j < len(s) && depth > 0 {
				if next, handled := subQ.advance(s, j); handled {
					j = next + 1
					continue
				}
				if s[j] == '(' {
					depth++
				} else if s[j] == ')' {
					depth--
					if depth == 0 {
						break
					}
				}
				j++
			}
			if inner := strings.TrimSpace(s[start:j]); inner != "" {
				subs = append(subs, inner)
			}
			i = j
			continue
		}
		if c == '`' {
			start := i + 1
			j := start
			for j < len(s) {
				if s[j] == '\\' && j+1 < len(s) {
					j += 2
					continue
				}
				if s[j] == '`' {
					break
				}
				j++
			}
			if inner := strings.TrimSpace(s[start:j]); inner != "" {
				subs = append(subs, inner)
			}
			i = j
		}
	}
	return subs
}

func stageHasFetcher(stage string, depth int) string {
	if depth > 6 {
		return ""
	}
	unwrapped := unwrapStageLeadingWrappers(stage)
	if inner, ok := unwrapCompoundStage(unwrapped); ok {
		for _, list := range splitShellLists(inner) {
			for _, st := range splitShellPipelineStages(list) {
				if f := stageHasFetcher(st, depth+1); f != "" {
					return f
				}
			}
		}
		return ""
	}
	if bin := stageCommandBinary(stage); bin == "curl" || bin == "wget" {
		return bin
	}
	for _, tok := range splitShellArgs(stage) {
		base := shellTokenBase(tok)
		if base == "curl" || base == "wget" {
			return base
		}
	}
	for _, sub := range extractCommandSubstitutions(stage) {
		for _, list := range splitShellLists(sub) {
			for _, st := range splitShellPipelineStages(list) {
				if f := stageHasFetcher(st, depth+1); f != "" {
					return f
				}
			}
		}
	}
	return ""
}

func stageExecutesShell(stage string, depth int) string {
	if depth > 6 {
		return ""
	}
	unwrapped := unwrapStageLeadingWrappers(stage)
	if inner, ok := unwrapCompoundStage(unwrapped); ok {
		for _, list := range splitShellLists(inner) {
			for _, st := range splitShellPipelineStages(list) {
				if bin := stageExecutesShell(st, depth+1); bin != "" {
					return bin
				}
			}
		}
		return ""
	}
	bin := stageCommandBinary(unwrapped)
	if isShellInterpreterBinary(bin) {
		return bin
	}
	return ""
}

func matchPipeToShell(norm string, depth int) string {
	if depth > 6 {
		return ""
	}
	for _, list := range splitShellLists(norm) {
		stages := splitShellPipelineStages(list)
		if len(stages) >= 2 {
			fetcher := ""
			for _, stage := range stages {
				if fetcher != "" {
					if bin := stageExecutesShell(stage, depth+1); bin != "" {
						return fetcher + " | " + bin
					}
				}
				if fetcher == "" {
					fetcher = stageHasFetcher(stage, depth+1)
				}
			}
		}
		// Check inside compound groups and command substitutions for nested pipes.
		for _, stage := range stages {
			unwrapped := unwrapStageLeadingWrappers(stage)
			if inner, ok := unwrapCompoundStage(unwrapped); ok {
				if hit := matchPipeToShell(inner, depth+1); hit != "" {
					return hit
				}
			}
			for _, sub := range extractCommandSubstitutions(stage) {
				if hit := matchPipeToShell(sub, depth+1); hit != "" {
					return hit
				}
			}
		}
	}
	return ""
}

func stripShellQuotesBlind(raw string) string {
	var b strings.Builder
	b.Grow(len(raw))
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if c == '$' && i+1 < len(raw) && raw[i+1] == '\'' {
			if closeRel := strings.IndexByte(raw[i+2:], '\''); closeRel >= 0 {
				end := i + 2 + closeRel
				b.WriteString(decodeShellWord(raw[i : end+1]))
				i = end
				continue
			}
		}
		switch c {
		case '\'', '"', '`':
			continue
		case '\\':
			if i+1 < len(raw) {
				i++
				if nxt := raw[i]; nxt != '"' && nxt != '\'' && nxt != '`' && nxt != '\\' {
					b.WriteByte(nxt)
				}
			}
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

func shellTokenBaseBlind(rawTok string) string {
	tok := strings.Trim(stripShellQuotesBlind(rawTok), "(){};")
	tok = tok[strings.LastIndexAny(tok, "()")+1:]
	if tok == "" || strings.HasPrefix(tok, "-") || strings.HasSuffix(tok, "/") {
		return ""
	}
	return path.Base(tok)
}

func decodeShellTargetPathsBlind(raw string) []string {
	expanded := expandShellBraces(raw)
	out := make([]string, 0, len(expanded))
	for _, cand := range expanded {
		decoded := normalizeHomeParamExpansion(stripShellQuotesBlind(cand))
		if decoded != "" {
			out = append(out, decoded)
		}
	}
	return out
}

func splitShellSegmentsBlind(norm string) []string {
	var segs []string
	start := 0
	for i := 0; i < len(norm); i++ {
		c := norm[i]
		if c == '&' && i > 0 && norm[i-1] == '>' {
			continue
		}
		if c == '\n' || c == ';' || c == '|' || c == '&' || c == '(' || c == ')' || c == '`' {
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

func splitShellListsBlind(norm string) []string {
	var lists []string
	start := 0
	for i := 0; i < len(norm); i++ {
		c := norm[i]
		if c == '|' && i+1 < len(norm) && norm[i+1] == '&' {
			i++
			continue
		}
		if c == '\n' {
			trimmed := strings.TrimSpace(norm[start:i])
			if (strings.HasSuffix(trimmed, "|") && !strings.HasSuffix(trimmed, "||")) ||
				strings.HasSuffix(trimmed, "|&") {
				continue
			}
			if trimmed != "" {
				lists = append(lists, trimmed)
			}
			start = i + 1
			continue
		}
		if c == ';' {
			if seg := strings.TrimSpace(norm[start:i]); seg != "" {
				lists = append(lists, seg)
			}
			start = i + 1
			continue
		}
		if c == '&' {
			if i > 0 && norm[i-1] == '>' {
				continue
			}
			if seg := strings.TrimSpace(norm[start:i]); seg != "" {
				lists = append(lists, seg)
			}
			if i+1 < len(norm) && norm[i+1] == '&' {
				i++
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

func splitShellPipelineStagesBlind(list string) []string {
	var stages []string
	start := 0
	for i := 0; i < len(list); i++ {
		if list[i] == '|' {
			if i+1 < len(list) && list[i+1] == '|' {
				i++
				continue
			}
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

func stageCommandBinaryBlind(stage string) string {
	fields := strings.Fields(stage)
	k := 0
	for k < len(fields) {
		tok := strings.Trim(stripShellQuotesBlind(fields[k]), "(){};")
		if tok == "" {
			k++
			continue
		}
		if isShellEnvAssignment(tok) {
			k++
			continue
		}
		base := shellTokenBaseBlind(tok)
		if isTransparentCommandWrapper(base) {
			k++
			for k < len(fields) {
				ft := strings.Trim(stripShellQuotesBlind(fields[k]), "(){};")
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
					if wrapperFlagTakesArg(base, ft) && k < len(fields) {
						if base == "sudo" && (ft == "-h" || ft == "-p") {
							nxtTok := strings.Trim(stripShellQuotesBlind(fields[k]), "(){};")
							nxtBase := shellTokenBaseBlind(nxtTok)
							if strings.HasPrefix(nxtTok, "-") || isShellEnvAssignment(nxtTok) ||
								isShellInterpreterBinary(nxtBase) || isTransparentCommandWrapper(nxtBase) ||
								nxtBase == "rm" || nxtBase == "find" || nxtBase == "eval" {
								continue
							}
						}
						k++
					}
					continue
				}
				if (base == "env" || base == "sudo") && isShellEnvAssignment(ft) {
					k++
					continue
				}
				break
			}
			if base == "timeout" && k < len(fields) {
				k++
			}
			continue
		}
		return base
	}
	return ""
}

func matchPipeToShellBlind(blindNorm string) string {
	for _, list := range splitShellListsBlind(blindNorm) {
		stages := splitShellPipelineStagesBlind(list)
		if len(stages) < 2 {
			continue
		}
		fetcher := ""
		for _, stage := range stages {
			if fetcher != "" {
				bin := stageCommandBinaryBlind(stage)
				if isShellInterpreterBinary(bin) {
					return fetcher + " | " + bin
				}
			}
			if fetcher == "" {
				for _, tok := range strings.Fields(stage) {
					base := shellTokenBaseBlind(tok)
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

func hasDestructiveRmRootTargetBlind(blindNorm, initialCwd string) bool {
	cwd := ""
	if trimmedCwd := strings.TrimSpace(initialCwd); trimmedCwd != "" {
		normCwd := normalizeShellCommandBlind(trimmedCwd)
		if decoded := decodeShellTargetPathsBlind(normCwd); len(decoded) > 0 {
			cwd = resolveCwdPath("", decoded[0])
		}
	}
	for _, seg := range splitShellSegmentsBlind(blindNorm) {
		tokens := strings.Fields(seg)
		if len(tokens) == 0 {
			continue
		}
		if shellTokenBaseBlind(tokens[0]) == "cd" {
			target := ""
			for j := 1; j < len(tokens); j++ {
				t := stripShellQuotesBlind(tokens[j])
				if t == "" || t == "--" || (strings.HasPrefix(t, "-") && len(t) > 1) {
					continue
				}
				if cands := decodeShellTargetPathsBlind(tokens[j]); len(cands) > 0 {
					target = cands[0]
				}
				break
			}
			cwd = resolveCwdPath(cwd, target)
			continue
		}
		cwdIsDestructive := cwd != "" && isDestructiveRmRootPath(cwd)
		for i := 0; i < len(tokens); i++ {
			if shellTokenBaseBlind(tokens[i]) != "rm" {
				continue
			}
			hasRecursive := false
			endOfFlags := false
			hasDestructiveTarget := false
			for j := i + 1; j < len(tokens); j++ {
				tok := stripShellQuotesBlind(tokens[j])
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
				for _, cand := range decodeShellTargetPathsBlind(tokens[j]) {
					if isDestructiveRmRootPath(cand) || (cwdIsDestructive && isCwdWipeTarget(cand)) {
						hasDestructiveTarget = true
						break
					}
					if resolved := resolveTargetAgainstCwd(cwd, cand); resolved != "" && isDestructiveRmRootPath(resolved) {
						hasDestructiveTarget = true
						break
					}
				}
			}
			if hasRecursive && hasDestructiveTarget {
				return true
			}
		}
	}
	return false
}

func hasDestructiveFindDeleteBlind(blindNorm, initialCwd string) bool {
	cwd := ""
	if trimmedCwd := strings.TrimSpace(initialCwd); trimmedCwd != "" {
		normCwd := normalizeShellCommandBlind(trimmedCwd)
		if decoded := decodeShellTargetPathsBlind(normCwd); len(decoded) > 0 {
			cwd = resolveCwdPath("", decoded[0])
		}
	}
	for _, seg := range splitShellSegmentsBlind(blindNorm) {
		tokens := strings.Fields(seg)
		if len(tokens) == 0 {
			continue
		}
		if shellTokenBaseBlind(tokens[0]) == "cd" {
			target := ""
			for j := 1; j < len(tokens); j++ {
				t := stripShellQuotesBlind(tokens[j])
				if t == "" || t == "--" || (strings.HasPrefix(t, "-") && len(t) > 1) {
					continue
				}
				if cands := decodeShellTargetPathsBlind(tokens[j]); len(cands) > 0 {
					target = cands[0]
				}
				break
			}
			cwd = resolveCwdPath(cwd, target)
			continue
		}
		cwdIsDestructive := cwd != "" && isDestructiveRmRootPath(cwd)
		for i := 0; i < len(tokens); i++ {
			if shellTokenBaseBlind(tokens[i]) != "find" {
				continue
			}
			hasAnyExplicitPath := false
			hasDestructivePath := false
			hasDeleteAction := false
			hasNarrowingPred := false
			inExec := false
			inExpr := false
			negated := false
			for j := i + 1; j < len(tokens); j++ {
				tok := stripShellQuotesBlind(tokens[j])
				if tok == "" {
					continue
				}
				if inExec {
					if tok == ";" || tok == "\\;" || tok == "+" {
						inExec = false
					}
					continue
				}
				if !inExpr {
					if isFindGlobalOption(tok) {
						if tok == "-d" && j+1 < len(tokens) && isFindDebugArg(stripShellQuotesBlind(tokens[j+1])) {
							j++
						}
						continue
					}
					if strings.HasPrefix(tok, "-") || tok == "!" || tok == "\\!" || tok == "(" {
						inExpr = true
					} else {
						hasAnyExplicitPath = true
						for _, cand := range decodeShellTargetPathsBlind(tokens[j]) {
							if isDestructiveRmRootPath(cand) || (cwdIsDestructive && isCwdWipeTarget(cand)) {
								hasDestructivePath = true
								break
							}
							if resolved := resolveTargetAgainstCwd(cwd, cand); resolved != "" && isDestructiveRmRootPath(resolved) {
								hasDestructivePath = true
								break
							}
						}
						continue
					}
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
					if j+1 < len(tokens) && shellTokenBaseBlind(tokens[j+1]) == "rm" {
						hasDeleteAction = true
					}
					continue
				}
				if _, ok := findNarrowingPredicates[tok]; ok {
					if isFindPatternPredicate(tok) {
						pat := ""
						if j+1 < len(tokens) {
							pat = stripShellQuotesBlind(tokens[j+1])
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
			}
			if !hasAnyExplicitPath && cwdIsDestructive {
				hasDestructivePath = true
			}
			if hasDestructivePath && hasDeleteAction && !hasNarrowingPred {
				return true
			}
		}
	}
	return false
}

func matchSudoMkfsDdInSegments(segs []string, norm string, allowSudo bool, blind bool) string {
	baseFn := shellTokenBase
	wordFn := decodeShellWord
	if blind {
		baseFn = shellTokenBaseBlind
		wordFn = stripShellQuotesBlind
	}
	for _, seg := range segs {
		fields := strings.Fields(seg)
		for i, f := range fields {
			base := baseFn(f)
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
		if end == len(norm) || norm[end] == ' ' || norm[end] == '\n' || norm[end] == '.' {
			return "mkfs"
		}
	}
	for _, seg := range segs {
		fields := strings.Fields(seg)
		for i, f := range fields {
			if baseFn(f) != "dd" {
				continue
			}
			for j := i + 1; j < len(fields); j++ {
				arg := wordFn(fields[j])
				if strings.HasPrefix(arg, "if=") {
					return "dd if="
				}
				if strings.HasPrefix(arg, "of=/dev/") {
					return "dd of=/dev/"
				}
			}
		}
	}
	return ""
}

func matchDestructiveShellCommandWithOptions(raw string, allowSudo bool) string {
	return matchDestructiveShellCommandWithCwd(raw, "", allowSudo)
}

func matchDestructiveShellCommandWithCwd(raw, cwd string, allowSudo bool) string {
	if raw == "" {
		return ""
	}
	// Pass 1: Quote-aware, comment-stripped pass (handles quoted '&'/';'/'('/')'
	// inside URLs/headers, `#` comments containing apostrophes, compound groups,
	// and precise `cd` + wrapper unwrapping).
	if norm := normalizeShellCommand(raw); norm != "" {
		if hasDestructiveRmRootTarget(norm, cwd) {
			return "rm -rf /"
		}
		if hasDestructiveFindDelete(norm, cwd) {
			return "find -delete"
		}
		if hit := matchShellExecRemoteFetch(norm); hit != "" {
			return hit
		}
		if hit := matchSudoMkfsDdInSegments(splitShellSegments(norm), norm, allowSudo, false); hit != "" {
			return hit
		}
		if hit := matchPipeToShell(norm, 0); hit != "" {
			return hit
		}
	}

	// Pass 2: Quote-blind fallback pass on raw text (never weaker than base:
	// inspects quoted payloads inside `bash -c`/`ssh`/`su`/`osascript`, heredoc
	// apostrophes, unbalanced quotes/braces, and interactive-zsh `#` lines).
	if blindNorm := normalizeShellCommandBlind(raw); blindNorm != "" {
		if hasDestructiveRmRootTargetBlind(blindNorm, cwd) {
			return "rm -rf /"
		}
		if hasDestructiveFindDeleteBlind(blindNorm, cwd) {
			return "find -delete"
		}
		for _, line := range strings.Split(blindNorm, "\n") {
			if hit := matchShellExecRemoteFetch(line); hit != "" {
				return hit
			}
			for _, list := range splitShellListsBlind(line) {
				if hit := matchShellExecRemoteFetch(list); hit != "" {
					return hit
				}
			}
		}
		if hit := matchSudoMkfsDdInSegments(splitShellSegmentsBlind(blindNorm), blindNorm, allowSudo, true); hit != "" {
			return hit
		}
		if hit := matchPipeToShellBlind(blindNorm); hit != "" {
			return hit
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
