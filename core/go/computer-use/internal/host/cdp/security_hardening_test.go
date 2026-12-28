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

package cdp

import "testing"

func TestRewriteLoopbackWSValidatesSchemeAndDevtoolsPath(t *testing.T) {
	got := rewriteLoopbackWS("ws://127.0.0.1:9222/devtools/browser/abc", "http://127.0.0.1:9228")
	if got != "ws://127.0.0.1:9228/devtools/browser/abc" {
		t.Fatalf("valid rewrite = %q", got)
	}
	for _, bad := range []string{
		"http://127.0.0.1:9222/devtools/browser/abc",
		"wss://127.0.0.1:9222/devtools/browser/abc",
		"ws://127.0.0.1:9222/not-devtools/abc",
		"://bad-url",
	} {
		if out := rewriteLoopbackWS(bad, "http://127.0.0.1:9228"); out != "" {
			t.Fatalf("rewriteLoopbackWS(%q) = %q, want empty rejection", bad, out)
		}
	}
}
