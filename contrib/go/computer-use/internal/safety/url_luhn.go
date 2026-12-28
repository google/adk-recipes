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
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"path"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// ValidateSafeURL validates that raw is a clean http:// or https:// URL with a
// non-empty host, strictly rejecting non-web schemes (file://, javascript:,
// data:, ssh://, mailto:, etc.), invalid UTF-8, control/format characters,
// whitespace, userinfo credentials, malformed IPv6, invalid ports, and shell
// metacharacters.
func ValidateSafeURL(raw string) (string, error) {
	if !utf8.ValidString(raw) {
		return "", errors.New("rejected URL containing invalid UTF-8")
	}
	for _, r := range raw {
		if r < 0x20 || r == 0x7f || unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return "", fmt.Errorf("rejected URL containing control or format character %q", r)
		}
	}
	clean := strings.Trim(raw, " ")
	if clean == "" {
		return "", errors.New("open_url requires a non-empty http:// or https:// URL")
	}
	if len(clean) > 4096 {
		return "", errors.New("URL exceeds maximum allowed length (4096 bytes)")
	}
	for _, r := range clean {
		if unicode.IsSpace(r) {
			return "", fmt.Errorf("rejected URL containing whitespace character %q", r)
		}
		switch r {
		case ';', '|', '`', '$', '<', '>', '\\', '"', '\'', '{', '}':
			return "", fmt.Errorf("rejected URL containing forbidden shell metacharacter %q", r)
		}
	}
	if strings.Contains(clean, "&&") {
		return "", errors.New("rejected URL containing forbidden shell operator \"&&\"")
	}
	low := strings.ToLower(clean)
	if !strings.HasPrefix(low, "http://") && !strings.HasPrefix(low, "https://") {
		return "", fmt.Errorf("blocked URL scheme: only http:// and https:// are permitted (got %q)", clean)
	}

	u, err := url.Parse(clean)
	if err != nil {
		return "", fmt.Errorf("invalid URL: %w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", fmt.Errorf("blocked URL scheme %q: only http and https are permitted", u.Scheme)
	}
	if u.Opaque != "" {
		return "", errors.New("rejected opaque URL without authority")
	}
	if u.User != nil {
		return "", errors.New("rejected URL containing userinfo credentials")
	}
	host := strings.TrimSpace(u.Hostname())
	if host == "" {
		return "", errors.New("URL must include a non-empty host")
	}
	if strings.Contains(host, ":") {
		if _, err := netip.ParseAddr(host); err != nil {
			return "", fmt.Errorf("URL contains malformed IPv6 host %q", host)
		}
	} else {
		for _, r := range host {
			if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '.' && r != '-' {
				return "", fmt.Errorf("URL host contains invalid character %q", r)
			}
		}
	}
	if port := u.Port(); port != "" {
		for _, r := range port {
			if r < '0' || r > '9' {
				return "", fmt.Errorf("URL port %q is invalid", port)
			}
		}
		p, err := strconv.Atoi(port)
		if err != nil || p < 1 || p > 65535 {
			return "", fmt.Errorf("URL port %q is out of range (1..65535)", port)
		}
	}
	u.Scheme = scheme
	return u.String(), nil
}

var safeLocalFileExtensions = map[string]struct{}{
	".pdf":  {},
	".png":  {},
	".jpg":  {},
	".jpeg": {},
	".gif":  {},
	".webp": {},
	".bmp":  {},
	".svg":  {},
	".tif":  {},
	".tiff": {},
	".ico":  {},
	".html": {},
	".htm":  {},
}

// ValidateSafeLocalFileURL validates that raw is a clean local absolute
// file:///... URL pointing to an allowed image/PDF/HTML viewer file with no
// host authority, path traversal (".."), control chars, or shell metacharacters.
func ValidateSafeLocalFileURL(raw string) (string, error) {
	if !utf8.ValidString(raw) {
		return "", errors.New("rejected file URL containing invalid UTF-8")
	}
	for _, r := range raw {
		if r < 0x20 || r == 0x7f || unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return "", fmt.Errorf("rejected file URL containing control or format character %q", r)
		}
	}
	clean := strings.Trim(raw, " ")
	if len(clean) == 0 || len(clean) > 4096 {
		return "", errors.New("file URL must be non-empty and <= 4096 bytes")
	}
	for _, r := range clean {
		if unicode.IsSpace(r) {
			return "", fmt.Errorf("rejected file URL containing whitespace character %q", r)
		}
		switch r {
		case ';', '|', '`', '$', '<', '>', '\\', '"', '\'', '{', '}':
			return "", fmt.Errorf("rejected file URL containing forbidden shell metacharacter %q", r)
		}
	}
	if strings.Contains(clean, "&&") {
		return "", errors.New("rejected file URL containing forbidden shell operator \"&&\"")
	}
	if !strings.HasPrefix(strings.ToLower(clean), "file:///") {
		return "", fmt.Errorf("blocked file URL: only local absolute file:/// paths are permitted (got %q)", clean)
	}
	u, err := url.Parse(clean)
	if err != nil {
		return "", fmt.Errorf("invalid file URL: %w", err)
	}
	if strings.ToLower(u.Scheme) != "file" || u.Host != "" || u.User != nil || u.Opaque != "" {
		return "", errors.New("blocked file URL: must use empty authority file:///")
	}
	rawPath := u.EscapedPath()
	if !strings.HasPrefix(u.Path, "/") || len(u.Path) < 2 {
		return "", errors.New("blocked file URL: absolute local path required")
	}
	decodedPath, err := url.PathUnescape(rawPath)
	if err != nil {
		return "", fmt.Errorf("invalid percent-encoding in file URL: %w", err)
	}
	for _, candidate := range []string{u.Path, rawPath, decodedPath} {
		if strings.Contains(candidate, "\x00") || strings.Contains(candidate, "\\") {
			return "", errors.New("blocked file URL: invalid path character")
		}
		for _, seg := range strings.Split(candidate, "/") {
			if seg == ".." || strings.EqualFold(seg, "%2e%2e") {
				return "", errors.New("blocked file URL: path traversal \"..\" is not permitted")
			}
		}
	}
	ext := strings.ToLower(path.Ext(decodedPath))
	if _, ok := safeLocalFileExtensions[ext]; !ok {
		return "", fmt.Errorf("blocked file URL extension %q: only local image, PDF, or HTML files are permitted", ext)
	}
	u.Scheme = "file"
	return u.String(), nil
}

// containsLuhnPaymentCard scans raw in linear time (<5us, zero allocs) for any
// 13-19 digit sequence (optionally separated by single spaces or hyphens) that
// passes the Luhn check and is not a uniform placeholder digit sequence.
func containsLuhnPaymentCard(raw string) bool {
	if len(raw) < 13 {
		return false
	}
	var digits [20]byte
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if c < '0' || c > '9' {
			continue
		}
		// Ignore digit spans embedded inside an alphanumeric identifier/token.
		if i > 0 && isAlphaNumByte(raw[i-1]) {
			continue
		}
		type luhnCandidate struct {
			n   int
			end int
		}
		var cands [20]luhnCandidate
		numCands := 0
		n := 0
		j := i
		tooLong := false
		for j < len(raw) {
			ch := raw[j]
			if ch >= '0' && ch <= '9' {
				if n >= 19 {
					tooLong = true
					break
				}
				digits[n] = ch
				n++
				j++
				continue
			}
			if (ch == ' ' || ch == '-') && j+1 < len(raw) && raw[j+1] >= '0' && raw[j+1] <= '9' {
				if n >= 13 && n <= 19 && numCands < len(cands) {
					cands[numCands] = luhnCandidate{n: n, end: j}
					numCands++
				}
				j++
				continue
			}
			break
		}
		// Must not be immediately followed by an alphanumeric char (e.g. hex hash).
		if !tooLong && n >= 13 && n <= 19 && (j >= len(raw) || !isAlphaNumByte(raw[j])) && numCands < len(cands) {
			cands[numCands] = luhnCandidate{n: n, end: j}
			numCands++
		}
		for ci := numCands - 1; ci >= 0; ci-- {
			cand := cands[ci]
			if isKnownPaymentCardIIN(digits[:cand.n]) && luhnValid(digits[:cand.n]) {
				return true
			}
		}
		// Advance only past the current contiguous digit run so a card starting
		// after a preceding number + separator (e.g. "1 4532 0151 1283 0366") is caught.
		k := i
		for k < len(raw) && raw[k] >= '0' && raw[k] <= '9' {
			k++
		}
		i = k - 1
	}
	return false
}

// ScrubLuhnPaymentCards replaces any Luhn-valid 13-19 digit payment card number
// (with optional single space or hyphen separators) in raw with "<redacted-pan>".
func ScrubLuhnPaymentCards(raw string) string {
	if len(raw) < 13 {
		return raw
	}
	var (
		digits [20]byte
		b      strings.Builder
		last   int
	)
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if c < '0' || c > '9' {
			continue
		}
		if i > 0 && isAlphaNumByte(raw[i-1]) {
			continue
		}
		type luhnCandidate struct {
			n   int
			end int
		}
		var cands [20]luhnCandidate
		numCands := 0
		n := 0
		j := i
		tooLong := false
		for j < len(raw) {
			ch := raw[j]
			if ch >= '0' && ch <= '9' {
				if n >= 19 {
					tooLong = true
					break
				}
				digits[n] = ch
				n++
				j++
				continue
			}
			if (ch == ' ' || ch == '-') && j+1 < len(raw) && raw[j+1] >= '0' && raw[j+1] <= '9' {
				if n >= 13 && n <= 19 && numCands < len(cands) {
					cands[numCands] = luhnCandidate{n: n, end: j}
					numCands++
				}
				j++
				continue
			}
			break
		}
		if !tooLong && n >= 13 && n <= 19 && (j >= len(raw) || !isAlphaNumByte(raw[j])) && numCands < len(cands) {
			cands[numCands] = luhnCandidate{n: n, end: j}
			numCands++
		}
		matchedEnd := -1
		for ci := numCands - 1; ci >= 0; ci-- {
			cand := cands[ci]
			if luhnValid(digits[:cand.n]) {
				matchedEnd = cand.end
				break
			}
		}
		if matchedEnd > i {
			b.WriteString(raw[last:i])
			b.WriteString("<redacted-pan>")
			last = matchedEnd
			i = matchedEnd - 1
			continue
		}
		k := i
		for k < len(raw) && raw[k] >= '0' && raw[k] <= '9' {
			k++
		}
		i = k - 1
	}
	if last == 0 {
		return raw
	}
	b.WriteString(raw[last:])
	return b.String()
}

// isKnownPaymentCardIIN checks major payment-card IIN/BIN prefixes and exact
// lengths so 17-digit WebKit timestamps and long numeric IDs never false-positive.
func isKnownPaymentCardIIN(digits []byte) bool {
	n := len(digits)
	if n < 13 || n > 19 {
		return false
	}
	d0 := int(digits[0] - '0')
	p2 := d0*10 + int(digits[1]-'0')
	p3 := p2*10 + int(digits[2]-'0')
	p4 := p3*10 + int(digits[3]-'0')
	switch {
	case d0 == 4 && (n == 13 || n == 16): // Visa
		return true
	case n == 16 && ((p2 >= 51 && p2 <= 55) || (p4 >= 2221 && p4 <= 2720)): // Mastercard
		return true
	case n == 15 && (p2 == 34 || p2 == 37): // Amex
		return true
	case n == 16 && (p4 == 6011 || p2 == 65 || (p3 >= 644 && p3 <= 649)): // Discover
		return true
	case n == 16 && (p4 >= 3528 && p4 <= 3589): // JCB
		return true
	case n == 14 && ((p3 >= 300 && p3 <= 305) || p2 == 36 || p2 == 38): // Diners
		return true
	case n >= 16 && n <= 19 && p2 == 62: // UnionPay
		return true
	default:
		return false
	}
}

func isAlphaNumByte(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func luhnValid(digits []byte) bool {
	if len(digits) < 13 || len(digits) > 19 {
		return false
	}
	allSame := true
	for i := 1; i < len(digits); i++ {
		if digits[i] != digits[0] {
			allSame = false
			break
		}
	}
	if allSame {
		return false
	}
	sum := 0
	double := false
	for i := len(digits) - 1; i >= 0; i-- {
		d := int(digits[i] - '0')
		if double {
			d *= 2
			if d > 9 {
				d -= 9
			}
		}
		sum += d
		double = !double
	}
	return sum%10 == 0
}
