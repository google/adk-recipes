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

import "strings"

// IsSensitiveFieldLabel reports whether a field label/name looks like a credential or PII secret.
func IsSensitiveFieldLabel(s string) bool {
	low := strings.ToLower(s)
	// Substring checks for unambiguous multi-char credential terms.
	for _, k := range []string{"password", "passwd", "passcode", "passphrase", "one-time", "verification code", "recovery key", "credit card", "card number", "cardnumber", "api key", "apikey", "private key"} {
		if strings.Contains(low, k) {
			return true
		}
	}
	// Whole-token checks so "businessName", "className", "Secretary", "Footprint", "shipping" never false-positive.
	for _, w := range strings.FieldsFunc(low, func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < '0' || r > '9')
	}) {
		switch w {
		case "secret", "secrets", "cvv", "cvc", "ssn", "2fa", "otp", "totp", "pin", "mfa":
			return true
		}
	}
	return false
}

// IsSensitiveControl reports whether a UI control represents a credential or PII secret.
func IsSensitiveControl(b Box) bool {
	return b.Secret || IsSensitiveFieldLabel(b.Label) || IsSensitiveFieldLabel(b.ID) || IsSensitiveFieldLabel(b.Role)
}

func sanitizeSingleLine(s string, maxRunes int) string {
	cleaned := strings.Join(strings.Fields(s), " ")
	if maxRunes <= 0 {
		return cleaned
	}
	r := []rune(cleaned)
	if len(r) <= maxRunes {
		return cleaned
	}
	return strings.TrimSpace(string(r[:maxRunes]))
}
