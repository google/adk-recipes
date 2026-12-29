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

import "testing"

func TestIsSafeCompoundReadOnlyShell(t *testing.T) {
	yes := []string{
		`ls -la ~/Desktop`,
		`which freecadcmd; ls -la ~/Desktop; cat ~/Desktop/amendment.txt 2>&1`,
		`find ~/Desktop -maxdepth 2 | sort | head -n 50`,
		`grep -rn "total" ~/Desktop/data 2>/dev/null | wc -l`,
	}
	for _, cmd := range yes {
		if !isSafeCompoundReadOnlyShell(cmd) {
			t.Errorf("expected read-only cacheable for %q", cmd)
		}
	}
	no := []string{
		`ls > /tmp/out.txt`,
		`sed -i 's/a/b/g' file.txt`,
		`sort -o /tmp/out.txt file.txt`,
		`find /tmp -delete`,
		`python3 script.py`,
		`rm -rf /tmp/x; ls`,
	}
	for _, cmd := range no {
		if isSafeCompoundReadOnlyShell(cmd) {
			t.Errorf("expected non-cacheable for %q", cmd)
		}
	}
}
