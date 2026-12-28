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
	// VertexPriorityEnv opts into Vertex AI Priority PayGo HTTP headers when set
	// to "1" or "true" (case-insensitive).
	VertexPriorityEnv = "ADK_COMPUTER_USE_VERTEX_PRIORITY"

	// VertexPriorityRequestTypeHeader selects Vertex AI shared/priority routing.
	VertexPriorityRequestTypeHeader = "X-Vertex-AI-LLM-Request-Type"
	VertexPriorityRequestTypeValue  = "shared"

	// VertexPrioritySharedRequestTypeHeader selects Priority PayGo within shared routing.
	VertexPrioritySharedRequestTypeHeader = "X-Vertex-AI-LLM-Shared-Request-Type"
	VertexPrioritySharedRequestTypeValue  = "priority"
)

// defaultVertexPriority can be set via -ldflags for release builds.
var defaultVertexPriority string

func defaultVertexPriorityEnabled() bool {
	return strings.EqualFold(strings.TrimSpace(defaultVertexPriority), "1")
}

// MergeVertexPriorityHeadersForced attaches Vertex Priority PayGo headers
// whenever isVertex is true and either ADK_COMPUTER_USE_VERTEX_PRIORITY or
// link-time defaultVertexPriority is enabled.
func MergeVertexPriorityHeadersForced(dst http.Header, isVertex bool) http.Header {
	if !isVertex {
		return dst
	}
	if VertexPriorityEnabled() || defaultVertexPriorityEnabled() {
		if dst == nil {
			dst = make(http.Header, 2)
		}
		dst.Set(VertexPriorityRequestTypeHeader, VertexPriorityRequestTypeValue)
		dst.Set(VertexPrioritySharedRequestTypeHeader, VertexPrioritySharedRequestTypeValue)
	}
	return dst
}

// VertexPriorityEnabled reports whether ADK_COMPUTER_USE_VERTEX_PRIORITY is set to
// "1" or "true" (case-insensitive).
func VertexPriorityEnabled() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv(VertexPriorityEnv)))
	return v == "1" || v == "true"
}

// VertexPriorityHeaders returns the Vertex AI Priority PayGo HTTP headers when
// isVertex is true and ADK_COMPUTER_USE_VERTEX_PRIORITY is enabled, or nil otherwise.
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
// ADK_COMPUTER_USE_VERTEX_PRIORITY is enabled. Returns dst unchanged otherwise.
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
