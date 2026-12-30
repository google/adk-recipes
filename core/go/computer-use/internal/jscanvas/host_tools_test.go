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

package jscanvas

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/adk-recipes/core/go/computer-use/internal/actions"
	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/core/go/computer-use/internal/safety"
)

func TestCheckBroadPkillCommand(t *testing.T) {
	t.Parallel()

	blocked := []struct {
		name string
		cmd  string
		pat  string
	}{
		{"simple short -f", "pkill -f et", "et"},
		{"quoted short -f", `pkill -f "et"`, "et"},
		{"full path pkill", "/usr/bin/pkill -f sh", "sh"},
		{"value flag -u before -f", "pkill -u alice -f et", "et"},
		{"value flag -u after -f", "pkill -f -u alice et", "et"},
		{"bundled -fu with value", "pkill -fu alice et", "et"},
		{"attached value -ualice before -f", "pkill -ualice -f et", "et"},
		{"value flag -O older before -f", "pkill -O 3600 -f et", "et"},
		{"long --older before -f", "pkill --older 3600 -f et", "et"},
		{"value flag -r runstates before -f", "pkill -r D,S,Z -f et", "et"},
		{"long --runstates before -f", "pkill --runstates D,S,Z -f et", "et"},
		{"value flag -q queue before -f", "pkill -q 1000 -f et", "et"},
		{"long --queue before -f", "pkill --queue 1000 -f et", "et"},
		{"freebsd -j jail before -f", "pkill -j jail1 -f et", "et"},
		{"freebsd -M core before -f", "pkill -M core.123 -f et", "et"},
		{"freebsd -N kernel before -f", "pkill -N /boot/kernel -f et", "et"},
		{"openbsd -T rtable before -f", "pkill -T 1 -f et", "et"},
		{"bundled uppercase -LF pidfile before -f", "pkill -LF /tmp/a.pid -f et", "et"},
		{"bundled uppercase -AU uid before -f", "pkill -AU root -f et", "et"},
		{"bundled uppercase -HU uid before -f", "pkill -HU root -f et", "et"},
		{"bundled uppercase -AG group before -f", "pkill -AG wheel -f et", "et"},
		{"bundled uppercase -AP parent before -f", "pkill -AP 1234 -f et", "et"},
		{"bundled uppercase -AO older before -f", "pkill -AO 3600 -f et", "et"},
		{"long --full option", "pkill --full et", "et"},
		{"abbreviated long --f option", "pkill --f et", "et"},
		{"abbreviated long --fu option", "pkill --fu et", "et"},
		{"abbreviated long --ful option", "pkill --ful et", "et"},
		{"abbreviated long --eu before -f", "pkill --eu alice -f et", "et"},
		{"abbreviated long --sig before -f", "pkill --sig TERM -f et", "et"},
		{"abbreviated long --cg before -f", "pkill --cg /user.slice -f et", "et"},
		{"abbreviated long --pi before -f", "pkill --pi /tmp/a.pid -f et", "et"},
		{"abbreviated long --nsl before -f", "pkill --nsl mnt,pid -f et", "et"},
		{"long --euid before --full", "pkill --euid alice --full et", "et"},
		{"long --cgroup before --full", "pkill --cgroup /user.slice --full et", "et"},
		{"numeric signal with -u and -f", "pkill -9 -u alice -f et", "et"},
		{"uppercase signal -TERM with -f", "pkill -TERM -f py", "py"},
		{"lowercase signal -int with -f", "pkill -int -f et", "et"},
		{"lowercase signal -cont with -f", "pkill -cont -f et", "et"},
		{"lowercase signal -quit with -f", "pkill -quit -f et", "et"},
		{"lowercase signal -abrt with -f", "pkill -abrt -f et", "et"},
		{"lowercase signal -bus with -f", "pkill -bus -f et", "et"},
		{"lowercase signal -sys with -f", "pkill -sys -f et", "et"},
		{"lowercase signal -urg with -f", "pkill -urg -f et", "et"},
		{"lowercase signal -xcpu with -f", "pkill -xcpu -f et", "et"},
		{"realtime signal -RTMIN+1 with -f", "pkill -RTMIN+1 -f et", "et"},
		{"non-first bundled -int consumes tty", "pkill -f -int pts/0 et", "et"},
		{"gnu permuted -f after pattern", "pkill et -f", "et"},
		{"double dash pattern", "pkill -f -- -x", "-x"},
		{"macos multi-pattern second short", "pkill -f soffice.bin et", "et"},
		{"macos multi-pattern after double dash", "pkill -f -- soffice.bin et", "et"},
		{"macos multi-pattern across double dash", "pkill -f long_worker -- et", "et"},
		{"quoted option value with spaces", `pkill -F "/tmp/my app.pid" -f et`, "et"},
		{"quoted long option value with spaces", `pkill --cgroup "/my slice" -f et`, "et"},
		{"quoted flag -f", `pkill "-f" et`, "et"},
		{"quoted long flag --full", `pkill "--full" et`, "et"},
		{"quoted command name", `"pkill" -f et`, "et"},
		{"escaped command name", `\pkill -f et`, "et"},
		{"embedded double quotes in pattern", `pkill -f "e""t"`, "et"},
		{"embedded single quotes in pattern", `pkill -f e''t`, "et"},
		{"backslash escaped pattern", `pkill -f \e\t`, "et"},
		{"ansi-c quoted pattern", `pkill -f $'et'`, "et"},
		{"unicode 2-rune 4-byte pattern", "pkill -f éé", "éé"},
		{"empty double-quoted pattern", `pkill -f ""`, "empty"},
		{"empty single-quoted pattern", `pkill -f ''`, "empty"},
		{"whitespace-only quoted pattern", `pkill -f " "`, "empty"},
		{"subshell wrapper", "(pkill -f et || true)", "et"},
		{"subshell attached closing paren", "( pkill -f app)", "app"},
		{"command substitution", "$(pkill -f et)", "et"},
		{"shell -c wrapper single quoted", `sh -c 'pkill -f et'`, "et"},
		{"bash -lc wrapper double quoted", `bash -lc "pkill -u alice -f et"`, "et"},
		{"sudo wrapper", "sudo -u root pkill -f et", "et"},
		{"timeout wrapper", "timeout 5 pkill -f et", "et"},
		{"redirection before pattern", "pkill -f 2>/dev/null et", "et"},
		{"redirection with spaces before pattern", `pkill -f 2>"/tmp/my err.log" et`, "et"},
		{"redirection attached after pattern", "pkill -f et>/dev/null", "et"},
		{"chained after semicolon", "echo hi; pkill -t pts/0 -f app", "app"},
	}

	for _, tc := range blocked {
		t.Run("block_"+tc.name, func(t *testing.T) {
			got := CheckBroadPkillCommand(tc.cmd)
			if got == "" {
				t.Fatalf("CheckBroadPkillCommand(%q) = \"\", want refusal for pattern %q", tc.cmd, tc.pat)
			}
			if !strings.Contains(got, tc.pat) {
				t.Fatalf("CheckBroadPkillCommand(%q) = %q, want pattern %q in reason", tc.cmd, got, tc.pat)
			}
		})
	}

	allowed := []struct {
		name string
		cmd  string
	}{
		{"exact match -x short name", "pkill -x et"},
		{"exact match combined -fx short name", "pkill -fx et"},
		{"exact match combined -f -x short name", "pkill -f -x et"},
		{"exact match combined --full --exact", "pkill --full --exact et"},
		{"long pattern with -f", "pkill -f my_long_worker"},
		{"quoted multi-word command pattern go run", `pkill -f "go run ./cmd/server"`},
		{"quoted multi-word command pattern uv run", `pkill -f "uv run server.py"`},
		{"quoted multi-word command pattern npx", `pkill -f "npx vite --port 5173"`},
		{"quoted regex with pipe", `pkill -f "foo|bar"`},
		{"value flag with long pattern", "pkill -u alice -f my_long_worker"},
		{"long --full with long pattern", "pkill --full my_long_worker"},
		{"pidfile short -F not confused with -f", "pkill -F /tmp/app.pid et"},
		{"pidfile attached -F/tmp/foo not confused with -f", "pkill -F/tmp/foo.pid et"},
		{"attached user -ufoo not confused with -f", "pkill -ufoo et"},
		{"long --pidfile not confused with -f", "pkill --pidfile /tmp/app.pid et"},
		{"long --pidfile= not confused with -f", "pkill --pidfile=/tmp/app.pid et"},
		{"lowercase signal -prof not confused with -f", "pkill -prof et"},
		{"lowercase signal -fpe not confused with -f", "pkill -fpe et"},
		{"lowercase signal -sigprof not confused with -f", "pkill -sigprof et"},
		{"lowercase signal -sigfpe not confused with -f", "pkill -sigfpe et"},
		{"lowercase signal -xfsz not confused with -f", "pkill -xfsz et"},
		{"lowercase signal -sigxfsz not confused with -f", "pkill -sigxfsz et"},
		{"echo mentioning pkill is not executed", "echo pkill -f et"},
		{"grep searching for pkill in log", "grep pkill -f et log.txt"},
		{"shell comment mentioning pkill", "echo ok # pkill -f et"},
		{"normal non-pkill command", "ps aux | grep et"},
		{"killall short name", "killall et"},
	}

	for _, tc := range allowed {
		t.Run("allow_"+tc.name, func(t *testing.T) {
			if got := CheckBroadPkillCommand(tc.cmd); got != "" {
				t.Fatalf("CheckBroadPkillCommand(%q) unexpectedly refused: %q", tc.cmd, got)
			}
		})
	}
}

func TestCanvasRunShellBroadPkillFlagBypassBlockedEndToEnd(t *testing.T) {
	bridge := &fakeBridge{}
	exec := actions.NewExecutor(actions.Config{
		Bridge: bridge,
		Safety: safety.NewEngine(safety.EngineConfig{
			SafetyMode:   protocol.SafetyModeMinimal,
			ProbeEnabled: false,
		}),
	})
	c := New(Config{Executor: exec})
	t.Cleanup(func() { _ = c.Close() })

	ht := &HostTools{AllowShell: true}

	// 1. Flag-bypass pkill must be refused recoverably before reaching the host bridge.
	res, err := c.RunOneShot(context.Background(), BlockSpec{
		Producer:  ProducerPlanner,
		Code:      `const r = await runShell("pkill -u alice -f et"); log(JSON.stringify(r));`,
		Timeout:   5 * time.Second,
		HostTools: ht,
	})
	if err != nil || !res.OK || res.Blocked || res.Status == StatusBlocked {
		t.Fatalf("RunOneShot refused pkill must be recoverable, got err=%v res=%+v", err, res)
	}
	bridge.mu.Lock()
	nSent := len(bridge.cmds)
	bridge.mu.Unlock()
	if nSent != 0 {
		t.Fatalf("refused pkill must never dispatch run_shell to bridge, got %d actions", nSent)
	}
	if len(res.Logs) == 0 || !strings.Contains(res.Logs[0], `"status":"refused"`) {
		t.Fatalf("expected structured refused result in logs, got %+v", res.Logs)
	}

	// 2. Legitimate exact-match pkill -x must still reach the host bridge normally.
	res2, err := c.RunOneShot(context.Background(), BlockSpec{
		Producer:  ProducerPlanner,
		Code:      `const r = await runShell("pkill -x et"); log(JSON.stringify(r));`,
		Timeout:   5 * time.Second,
		HostTools: ht,
	})
	if err != nil || !res2.OK {
		t.Fatalf("RunOneShot allowed pkill -x returned unexpected err=%v res=%+v", err, res2)
	}
	bridge.mu.Lock()
	cmds := append([]protocol.ActionCommand(nil), bridge.cmds...)
	bridge.mu.Unlock()
	if len(cmds) != 1 || cmds[0].Kind != protocol.ActionRunShell {
		t.Fatalf("expected legitimate pkill -x to dispatch 1 run_shell action, got %+v", cmds)
	}
}
