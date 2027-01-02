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
	"fmt"
	"strings"
	"time"

	"google.golang.org/genai"
)

// singleToolTailGrace caps the idle SSE tail wait after a tool call.
const singleToolTailGrace = 120 * time.Millisecond

// doneToolTailGrace caps the idle SSE tail wait after a tool with done=true.
const doneToolTailGrace = 40 * time.Millisecond

// callUsesRef reports whether a call targets a numbered control (#N).
func callUsesRef(fc *genai.FunctionCall) bool {
	if argInt(fc.Args, "ref") > 0 {
		return true
	}
	steps, _ := fc.Args["steps"].([]any)
	for _, s := range steps {
		if m, ok := s.(map[string]any); ok && argInt(m, "ref") > 0 {
			return true
		}
	}
	return false
}

// numberedControls fingerprints what every #N currently points at.
func (r *Planner) numberedControls() string {
	if r.cfg.AXRefLookup == nil {
		return ""
	}
	var b strings.Builder
	for ref := 1; ref <= 300; ref++ {
		x, y, label, ok := r.cfg.AXRefLookup(ref)
		if !ok {
			break
		}
		fmt.Fprintf(&b, "%v,%v,%s;", x, y, label)
	}
	return b.String()
}

func isRepeatedNoEffect(out map[string]any) bool {
	return strings.Contains(strings.ToLower(argString(out, "error")+" "+argString(out, "hint")), "repeated no-effect")
}

// endsStreamWait reports whether a finished call starts the short wait for
// further calls instead of waiting for the server to close the stream.
func endsStreamWait(tool string) bool {
	switch tool {
	case "run_js", "uncomment_stage":
		return true
	}
	return false
}
