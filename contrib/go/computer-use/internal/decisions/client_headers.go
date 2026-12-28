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

package decisions

import (
	"maps"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
)

const (
	// DefaultAppVersion is used in client headers until SetAppVersion is called.
	DefaultAppVersion = "0.1.0-dev"

	adkModulePath = "google.golang.org/adk/v2"
)

var (
	appVersionVal atomic.Value

	adkVersionOnce sync.Once
	cachedADKVer   string

	goLangTokens = languageTokens(runtime.Version())
)

func init() {
	appVersionVal.Store(DefaultAppVersion)
}

// SetAppVersion sets the version reported in the google-adk-computer-use/<ver>
// client token. Passing an empty or invalid string resets to DefaultAppVersion.
func SetAppVersion(v string) {
	appVersionVal.Store(sanitizeVersionToken(v, DefaultAppVersion))
}

// AppVersion returns the current version used in the google-adk-computer-use/<ver>
// client token.
func AppVersion() string {
	if v, ok := appVersionVal.Load().(string); ok && v != "" {
		return v
	}
	return DefaultAppVersion
}

func sanitizeVersionToken(raw, fallback string) string {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "v")
	if s == "" {
		return fallback
	}
	for i := range len(s) {
		c := s[i]
		if c <= 0x20 || c >= 0x7f {
			return fallback
		}
	}
	return s
}

func adkVersion() string {
	adkVersionOnce.Do(func() {
		cachedADKVer = "0.0.0"
		bi, ok := debug.ReadBuildInfo()
		if !ok {
			return
		}
		for _, dep := range bi.Deps {
			if dep == nil || dep.Path != adkModulePath {
				continue
			}
			v := dep.Version
			if dep.Replace != nil && dep.Replace.Version != "" {
				v = dep.Replace.Version
			}
			cachedADKVer = sanitizeVersionToken(v, "0.0.0")
			return
		}
	})
	return cachedADKVer
}

func languageTokens(v string) []string {
	return strings.Fields("gl-go/" + strings.TrimPrefix(v, "go"))
}

func runtimeTag() string {
	switch {
	case os.Getenv("GOOGLE_CLOUD_AGENT_ENGINE_ID") != "":
		return "remote_reasoning_engine"
	case os.Getenv("K_SERVICE") != "" || os.Getenv("CLOUD_RUN_JOB") != "":
		return "cloud_run"
	case os.Getenv("KUBERNETES_SERVICE_HOST") != "":
		return "k8s"
	}
	return ""
}

func isGoogleAPI(dest *url.URL) bool {
	if dest == nil || dest.Scheme != "https" || dest.User != nil {
		return false
	}
	const suffix = ".googleapis.com"
	host := dest.Hostname()
	for i := range len(host) {
		if c := host[i]; ('a' > c || c > 'z') && ('A' > c || c > 'Z') && ('0' > c || c > '9') && c != '-' && c != '.' {
			return false
		}
	}
	i := len(host) - len(suffix)
	return i >= 0 && strings.EqualFold(host[i:], suffix)
}

func clientHeaderTokens(dest *url.URL) []string {
	adk := "google-adk/" + adkVersion()
	if tag := runtimeTag(); tag != "" && isGoogleAPI(dest) {
		adk += "+" + tag
	}
	out := make([]string, 0, 2+len(goLangTokens))
	out = append(out, adk, "google-adk-computer-use/"+AppVersion())
	out = append(out, goLangTokens...)
	return out
}

// ClientHeader returns the ADK-style space-separated client metadata sent in
// User-Agent and X-Goog-Api-Client headers on outbound model calls:
// "google-adk/<adk_ver>[+<runtime>] google-adk-computer-use/<ver> gl-go/<go_ver>".
func ClientHeader(dest *url.URL) string {
	return strings.Join(clientHeaderTokens(dest), " ")
}

// ApplyClientHeaders merges ADK Computer Use client metadata tokens into h in
// place for both User-Agent and X-Goog-Api-Client, preserving existing tokens
// under any header casing without duplicates.
func ApplyClientHeaders(h http.Header, dest *url.URL) {
	if h == nil {
		return
	}
	base := clientHeaderTokens(dest)
	for _, name := range []string{"User-Agent", "X-Goog-Api-Client"} {
		tokens := slices.Clone(base)
		// Sort keys so differently cased duplicates merge deterministically.
		for _, key := range slices.Sorted(maps.Keys(h)) {
			if !strings.EqualFold(key, name) {
				continue
			}
			for _, v := range h[key] {
				for tok := range strings.FieldsSeq(v) {
					if !slices.Contains(tokens, tok) {
						tokens = append(tokens, tok)
					}
				}
			}
			delete(h, key)
		}
		h.Set(name, strings.Join(tokens, " "))
	}
}

// MergeClientHeaders returns a copy of h with ADK Computer Use client metadata
// merged into User-Agent and X-Goog-Api-Client. h is not modified.
func MergeClientHeaders(h http.Header, dest *url.URL) http.Header {
	merged := h.Clone()
	if merged == nil {
		merged = make(http.Header, 2)
	}
	ApplyClientHeaders(merged, dest)
	return merged
}

type clientHeaderTransport struct {
	base http.RoundTripper
}

// WrapClientHeaderTransport returns a RoundTripper that attaches and collapses
// User-Agent and X-Goog-Api-Client into single space-separated header values
// (including tokens added via Header.Add by google.golang.org/genai).
func WrapClientHeaderTransport(base http.RoundTripper) http.RoundTripper {
	if _, ok := base.(*clientHeaderTransport); ok {
		return base
	}
	return &clientHeaderTransport{base: base}
}

func (t *clientHeaderTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	reqCopy := req.Clone(req.Context())
	ApplyClientHeaders(reqCopy.Header, reqCopy.URL)
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(reqCopy)
}
