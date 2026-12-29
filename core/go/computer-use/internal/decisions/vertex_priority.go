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
	"net/http"
	"os"
	"strings"
)

const (
	// VertexPriorityEnv controls Vertex AI Priority PayGo HTTP headers (default ON;
	// set to "0", "false", "off", "no", or "none" to disable).
	VertexPriorityEnv = "ADK_COMPUTER_USE_VERTEX_PRIORITY"

	// ServiceTierEnv controls the Google AI Studio service_tier JSON field
	// (default "priority"; set to "standard", "flex", or "off"/"none"/"0"/"false"/"no").
	ServiceTierEnv = "ADK_COMPUTER_USE_SERVICE_TIER"

	// VertexPriorityRequestTypeHeader selects Vertex AI shared/priority routing.
	VertexPriorityRequestTypeHeader = "X-Vertex-AI-LLM-Request-Type"
	VertexPriorityRequestTypeValue  = "shared"

	// VertexPrioritySharedRequestTypeHeader selects Priority PayGo within shared routing.
	VertexPrioritySharedRequestTypeHeader = "X-Vertex-AI-LLM-Shared-Request-Type"
	VertexPrioritySharedRequestTypeValue  = "priority"
)

// defaultVertexPriority can be set via -ldflags (e.g. "0") to override the
// default when ADK_COMPUTER_USE_VERTEX_PRIORITY is unset. Empty defaults to on.
var defaultVertexPriority string

func isDisabledFlag(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "0", "false", "off", "no", "none":
		return true
	default:
		return false
	}
}

func defaultVertexPriorityEnabled() bool {
	return !isDisabledFlag(defaultVertexPriority)
}

// VertexPriorityEnabled reports whether Vertex AI Priority PayGo HTTP headers
// are enabled (default ON; disable via ADK_COMPUTER_USE_VERTEX_PRIORITY=0|false|off|no|none).
func VertexPriorityEnabled() bool {
	if raw := strings.TrimSpace(os.Getenv(VertexPriorityEnv)); raw != "" {
		return !isDisabledFlag(raw)
	}
	return defaultVertexPriorityEnabled()
}

// ResolveServiceTierName returns the normalized AI Studio service_tier string
// ("priority", "standard", "flex", or "" when disabled) from ADK_COMPUTER_USE_SERVICE_TIER.
func ResolveServiceTierName() string {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(ServiceTierEnv))) {
	case "", "priority":
		return "priority"
	case "standard":
		return "standard"
	case "flex":
		return "flex"
	case "off", "none", "unspecified", "0", "false", "no":
		return ""
	default:
		return "priority"
	}
}

// VertexPriorityHeaders returns the Vertex AI Priority PayGo HTTP headers when
// isVertex is true and VertexPriorityEnabled() is true, or nil otherwise.
func VertexPriorityHeaders(isVertex bool) http.Header {
	if !isVertex || !VertexPriorityEnabled() {
		return nil
	}
	h := make(http.Header, 2)
	h.Set(VertexPriorityRequestTypeHeader, VertexPriorityRequestTypeValue)
	h.Set(VertexPrioritySharedRequestTypeHeader, VertexPrioritySharedRequestTypeValue)
	return h
}

// MergeVertexPriorityHeaders merges Vertex AI Priority PayGo headers into dst
// (allocating a map only when needed) when isVertex is true and
// VertexPriorityEnabled() is true. Returns dst unchanged otherwise.
func MergeVertexPriorityHeaders(dst http.Header, isVertex bool) http.Header {
	hdrs := VertexPriorityHeaders(isVertex)
	if len(hdrs) == 0 {
		return dst
	}
	if dst == nil {
		return hdrs
	}
	for k, vals := range hdrs {
		for _, v := range vals {
			dst.Set(k, v)
		}
	}
	return dst
}
