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
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/adk-recipes/contrib/go/computer-use/internal/actions"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/safety"
)

// TestCodeModeSingleExecutionSeam is a shift-left architectural guard:
// every production OS action, optional host tool, and OS-mutating fastpath
// shortcut under internal/ MUST execute through internal/jscanvas.Canvas,
// and internal/live must never reintroduce top-level non-Canvas host tools.
func TestCodeModeSingleExecutionSeam(t *testing.T) {
	internalRoot, err := filepath.Abs("..")
	if err != nil {
		t.Fatalf("resolve internal root: %v", err)
	}
	fset := token.NewFileSet()

	forbiddenTopLevelTools := map[string]bool{
		"run_shell":       true,
		"view_file":       true,
		"recall_doc":      true,
		"wait_seconds":    true,
		"browser_inspect": true,
		"browser_act":     true,
	}

	var violations []string
	err = filepath.WalkDir(internalRoot, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			if d.Name() == "dist" || d.Name() == "node_modules" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		rel, err := filepath.Rel(internalRoot, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		pkgDir := filepath.ToSlash(filepath.Dir(rel))

		file, parseErr := parser.ParseFile(fset, path, nil, 0)
		if parseErr != nil {
			return parseErr
		}

		ast.Inspect(file, func(n ast.Node) bool {
			switch node := n.(type) {
			case *ast.Ident:
				if node.Name == "jsAllowedHostTools" {
					pos := fset.Position(node.Pos())
					violations = append(
						violations,
						rel+":"+strconv.Itoa(
							pos.Line,
						)+": forbidden top-level tool allowlist jsAllowedHostTools; expose host tools as Screen-JS globals inside jscanvas",
					)
				}
			case *ast.SelectorExpr:
				if node.Sel == nil {
					return true
				}
				name := node.Sel.Name
				switch name {
				case "Execute", "ExecuteBatch", "ExecuteContinuation":
					// Ban method values and calls alike outside jscanvas/actions.
					if pkgDir != "jscanvas" && pkgDir != "actions" {
						pos := fset.Position(node.Sel.Pos())
						violations = append(
							violations,
							rel+":"+strconv.Itoa(
								pos.Line,
							)+": direct ."+name+" reference outside internal/jscanvas (route through jscanvas.Canvas)",
						)
					}
				case "SendAction":
					if pkgDir != "actions" && rel != "server/host_bridge.go" {
						pos := fset.Position(node.Sel.Pos())
						violations = append(
							violations,
							rel+":"+strconv.Itoa(pos.Line)+": direct .SendAction reference outside actions/host_bridge",
						)
					}
				case "ExecuteDOMBatch":
					if rel != "live/planner_browser_act.go" && !strings.HasPrefix(rel, "host/cdp/") {
						pos := fset.Position(node.Sel.Pos())
						violations = append(
							violations,
							rel+":"+strconv.Itoa(
								pos.Line,
							)+": direct .ExecuteDOMBatch reference outside safety-gated handleBrowserActTool",
						)
					}
				}
			case *ast.KeyValueExpr:
				// Catch a hand-built {"type": "action"} host frame anywhere outside
				// host_bridge.go, whatever function later sends it.
				kLit, okK := node.Key.(*ast.BasicLit)
				vLit, okV := node.Value.(*ast.BasicLit)
				if okK && okV && kLit.Value == `"type"` && vLit.Value == `"action"` && rel != "server/host_bridge.go" {
					pos := fset.Position(node.Pos())
					violations = append(
						violations,
						rel+":"+strconv.Itoa(
							pos.Line,
						)+`: hand-built {"type":"action"} host frame outside server/host_bridge.go`,
					)
				}
			case *ast.FuncDecl:
				// Verify TurnEngine.executeToolCall never re-adds top-level host tool cases.
				if rel == "live/turn_engine_step.go" && node.Name != nil && node.Name.Name == "executeToolCall" &&
					node.Body != nil {
					ast.Inspect(node.Body, func(inner ast.Node) bool {
						cc, ok := inner.(*ast.CaseClause)
						if !ok {
							return true
						}
						for _, expr := range cc.List {
							lit, ok := expr.(*ast.BasicLit)
							if !ok || lit.Kind != token.STRING {
								continue
							}
							unq, err := strconv.Unquote(lit.Value)
							if err == nil && forbiddenTopLevelTools[unq] {
								pos := fset.Position(lit.Pos())
								violations = append(
									violations,
									rel+":"+strconv.Itoa(
										pos.Line,
									)+": forbidden top-level case "+lit.Value+" in TurnEngine.executeToolCall",
								)
							}
						}
						return true
					})
				}
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatalf("walk internal/: %v", err)
	}
	if len(violations) > 0 {
		t.Fatalf("code-mode single-execution-seam violations:\n  %s", strings.Join(violations, "\n  "))
	}
}

func TestHostToolsFailClosedSafetyAndBudget(t *testing.T) {
	bridge := &fakeBridge{}
	exec := actions.NewExecutor(actions.Config{
		Bridge: bridge,
		Safety: safety.NewEngine(safety.EngineConfig{SafetyMode: protocol.SafetyModeMinimal, ProbeEnabled: false}),
	})
	var privacy atomic.Bool
	c := New(Config{
		Executor:      exec,
		PrivacyPaused: func() bool { return privacy.Load() },
	})
	t.Cleanup(func() { _ = c.Close() })

	// 1. Disabled by default (nil HostTools -> fail-closed) + captureClip restricted to RunAction.
	for _, tc := range []struct {
		name string
		code string
	}{
		{"runShell", `await runShell("echo hi");`},
		{"viewFile", `await viewFile("/tmp/a.pdf");`},
		{"recallDoc", `await recallDoc("doc#1");`},
		{"browserInspect", `await browserInspect("tabs");`},
		{"browserAct", `await browserAct([{ op: "click", text: "Save" }]);`},
		{"captureClip", `await captureClip("recording");`},
		{"waitSeconds", `await waitSeconds(1);`},
	} {
		t.Run("disabled_"+tc.name, func(t *testing.T) {
			res, _ := c.RunOneShot(context.Background(), BlockSpec{
				Producer: ProducerPlanner,
				Code:     tc.code,
				Timeout:  5 * time.Second,
			})
			if res.OK {
				t.Fatalf("%s unexpectedly succeeded when disabled: %+v", tc.name, res)
			}
		})
	}

	// 2. PrivacyPaused blocks shell and browser tools even when HostTools are enabled.
	privacy.Store(true)
	resPriv, _ := c.RunOneShot(context.Background(), BlockSpec{
		Producer: ProducerPlanner,
		Code:     `await runShell("echo secret");`,
		Timeout:  5 * time.Second,
		HostTools: &HostTools{
			AllowShell:   true,
			AllowBrowser: true,
			BrowserInspect: func(_ context.Context, _ map[string]any) map[string]any {
				return map[string]any{"ok": true}
			},
		},
	})
	if resPriv.OK || !strings.Contains(resPriv.Error, "privacy_paused") {
		t.Fatalf("expected privacy_paused error, got %+v", resPriv)
	}
	resPrivBI, _ := c.RunOneShot(context.Background(), BlockSpec{
		Producer: ProducerPlanner,
		Code:     `await browserInspect("tabs");`,
		Timeout:  5 * time.Second,
		HostTools: &HostTools{
			AllowBrowser: true,
			BrowserInspect: func(_ context.Context, _ map[string]any) map[string]any {
				return map[string]any{"ok": true}
			},
		},
	})
	if resPrivBI.OK || !strings.Contains(resPrivBI.Error, "privacy_paused") {
		t.Fatalf("expected privacy_paused for browserInspect, got %+v", resPrivBI)
	}
	privacy.Store(false)

	// 3. PointOnly blocks runShell and browserAct.
	resPt, _ := c.RunOneShot(context.Background(), BlockSpec{
		Producer:  ProducerPlanner,
		Code:      `await runShell("echo nope");`,
		Timeout:   5 * time.Second,
		PointOnly: true,
		HostTools: &HostTools{AllowShell: true},
	})
	if resPt.OK || !strings.Contains(resPt.Error, "point_only") {
		t.Fatalf("expected point_only error for runShell, got %+v", resPt)
	}

	// 4. Hard-deny floor on runShell trips Canvas terminal safety halt even inside try/catch.
	beforeCalls := len(bridge.cmds)
	resDeny, _ := c.RunOneShot(context.Background(), BlockSpec{
		Producer:  ProducerPlanner,
		Code:      `try { await runShell("rm -rf /"); } catch (e) {} await click(500, 500);`,
		Timeout:   5 * time.Second,
		HostTools: &HostTools{AllowShell: true},
	})
	if resDeny.OK || !resDeny.Blocked || resDeny.Status != StatusBlocked {
		t.Fatalf("expected safety-blocked result on destructive runShell, got %+v", resDeny)
	}
	if len(bridge.cmds) != beforeCalls {
		t.Fatalf(
			"expected 0 host actions after safety halt (subsequent click inside try/catch must be rejected), got +%d",
			len(bridge.cmds)-beforeCalls,
		)
	}

	// 5. browserAct safety block trips Canvas terminal safety halt even inside try/catch.
	resBActDeny, _ := c.RunOneShot(context.Background(), BlockSpec{
		Producer: ProducerPlanner,
		Code:     `try { await browserAct([{ op: "fill", selector: "#cc", value: "4111" }]); } catch (e) {} await click(500, 500);`,
		Timeout:  5 * time.Second,
		HostTools: &HostTools{
			AllowBrowser: true,
			BrowserAct: func(_ context.Context, _ map[string]any) (map[string]any, bool) {
				return map[string]any{"ok": false, "blocked": true, "error": "blocked card"}, false
			},
		},
	})
	if resBActDeny.OK || !resBActDeny.Blocked || resBActDeny.Status != StatusBlocked {
		t.Fatalf("expected safety-blocked result on browserAct block, got %+v", resBActDeny)
	}
	if len(bridge.cmds) != beforeCalls {
		t.Fatalf("expected 0 host actions after browserAct safety halt, got +%d", len(bridge.cmds)-beforeCalls)
	}

	// 6. Decisions producer cannot inject HostTools into uncommented stages.
	stageCode := `
// @stage:shell_attempt [risk=low] when: always
// await runShell("echo from-decision");
`
	if _, err := c.RunOneShot(context.Background(), BlockSpec{
		Producer: ProducerPlanner,
		Code:     stageCode,
		Timeout:  5 * time.Second,
	}); err != nil {
		t.Fatalf("author stage: %v", err)
	}
	id, err := c.UncommentStage(StageRef{Name: "shell_attempt"}, UncommentOpts{
		Producer:  ProducerDecisions,
		HostTools: &HostTools{AllowShell: true}, // must be ignored for ProducerDecisions
	})
	if err != nil {
		t.Fatalf("UncommentStage: %v", err)
	}
	stageRes, _ := c.WaitBlock(context.Background(), id)
	if stageRes.OK {
		t.Fatalf("expected ProducerDecisions stage to fail closed on runShell, got %+v", stageRes)
	}
}

type customAckBridge struct {
	fakeBridge
	onSend func(ctx context.Context, cmd protocol.ActionCommand) (actions.ActionAck, error)
}

func (b *customAckBridge) SendAction(ctx context.Context, cmd protocol.ActionCommand) (actions.ActionAck, error) {
	b.mu.Lock()
	b.cmds = append(b.cmds, cmd)
	b.mu.Unlock()
	if b.onSend != nil {
		return b.onSend(ctx, cmd)
	}
	return actions.ActionAck{OK: true}, nil
}

// TestHostToolsSecurityReviewRegressions locks in host-tool security review fixes.
func TestHostToolsSecurityReviewRegressions(t *testing.T) {
	bridge := &customAckBridge{}
	exec := actions.NewExecutor(actions.Config{
		Bridge: bridge,
		Safety: safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
	})
	c := New(Config{Executor: exec})
	t.Cleanup(func() { _ = c.Close() })

	// C1 + H2 + M4 + M6: unscrubbed ModelResult preserves emails/dates, auto-returns
	// when JS omits `return`, retains nil LastActionResult, and logs exit=N in trace.
	bridge.onSend = func(_ context.Context, _ protocol.ActionCommand) (actions.ActionAck, error) {
		return actions.ActionAck{
			OK:       true,
			ExitCode: 0,
			Stdout:   "alice@example.com 4096 2024-01-15 10:30\n",
		}, nil
	}
	resC1, err := c.RunOneShot(context.Background(), BlockSpec{
		Producer:  ProducerPlanner,
		Code:      `await runShell("ls -la");`, // intentionally no `return` (H2)
		Timeout:   5 * time.Second,
		HostTools: &HostTools{AllowShell: true},
	})
	if err != nil || !resC1.OK {
		t.Fatalf("C1/H2 runShell failed: err=%v res=%+v", err, resC1)
	}
	if resC1.LastActionResult != nil {
		t.Fatalf("M4: LastActionResult must stay nil on non-CmdOverrides blocks")
	}
	modelMap, _ := resC1.ModelResult.(map[string]any)
	if modelMap == nil || !strings.Contains(strArg(modelMap, "stdout"), "alice@example.com 4096 2024-01-15 10:30") {
		t.Fatalf("C1/H2: expected unscrubbed stdout in ModelResult, got %#v", resC1.ModelResult)
	}
	scrubMap, _ := resC1.Result.(map[string]any)
	if scrubMap == nil || strings.Contains(strArg(scrubMap, "stdout"), "alice@example.com") {
		t.Fatalf("C1: expected scrubbed Result for persisted traces, got %#v", resC1.Result)
	}
	if len(resC1.ActionTraces) != 1 || !strings.Contains(resC1.ActionTraces[0].Target, "exit=0") {
		t.Fatalf("M6: expected exit=0 in run_shell ActionTrace.Target, got %+v", resC1.ActionTraces)
	}

	// C1: recallDoc with 8000 chars is NOT truncated; >16KB clamps near limit/2, not 4KB.
	bigDoc := strings.Repeat("A", 8000)
	resRecall, err := c.RunOneShot(context.Background(), BlockSpec{
		Producer: ProducerPlanner,
		Code:     `await recallDoc("doc#1");`,
		Timeout:  5 * time.Second,
		HostTools: &HostTools{
			AllowShell: true,
			RecallDoc: func(id string) map[string]any {
				return map[string]any{"ok": true, "id": id, "content": bigDoc}
			},
		},
	})
	if err != nil || !resRecall.OK || resRecall.ResultTruncated {
		t.Fatalf("C1 recallDoc should not truncate 8000 chars: err=%v trunc=%v", err, resRecall.ResultTruncated)
	}
	rmap, _ := resRecall.ModelResult.(map[string]any)
	if len(strArg(rmap, "content")) != 8000 {
		t.Fatalf("C1 recallDoc content len = %d, want 8000", len(strArg(rmap, "content")))
	}
	clampedHuge, wasTrunc := clampResultValueWithLimit(strings.Repeat("Z", 25000), 16384)
	if !wasTrunc || len(clampedHuge.(string)) < 14000 {
		t.Fatalf(
			"C1 clampResultValueWithLimit collapsed too aggressively: trunc=%v len=%d",
			wasTrunc,
			len(clampedHuge.(string)),
		)
	}

	// C2: long runShell pauses eval timer so worker is NOT killed and vars persist.
	bridge.onSend = func(_ context.Context, _ protocol.ActionCommand) (actions.ActionAck, error) {
		time.Sleep(550 * time.Millisecond)
		return actions.ActionAck{OK: true, ExitCode: 0, Stdout: "built-ok\n"}, nil
	}
	resC2, err := c.RunOneShot(context.Background(), BlockSpec{
		Producer:        ProducerPlanner,
		Code:            `const keepMe = 42; const r = await runShell("sleep 1"); return { keepMe, out: r.stdout };`,
		Timeout:         250 * time.Millisecond,
		PersistBindings: true,
		HostTools:       &HostTools{AllowShell: true},
	})
	if err != nil || !resC2.OK || resC2.Status != StatusDone {
		t.Fatalf("C2: long runShell must pause eval timer instead of killing worker: err=%v res=%+v", err, resC2)
	}
	// Verify worker survived and preserved bindings.
	resC2Check, err := c.RunOneShot(context.Background(), BlockSpec{
		Producer:        ProducerPlanner,
		Code:            `return keepMe;`,
		Timeout:         2 * time.Second,
		PersistBindings: true,
	})
	if err != nil || !resC2Check.OK || resC2Check.Result != float64(42) {
		t.Fatalf("C2: expected persisted var keepMe=42 after long runShell, got err=%v res=%#v", err, resC2Check.Result)
	}

	// H1: non-zero exit code sets HostToolFailed.
	bridge.onSend = func(_ context.Context, _ protocol.ActionCommand) (actions.ActionAck, error) {
		return actions.ActionAck{OK: true, ExitCode: 1, Stderr: "fail"}, nil
	}
	resH1, _ := c.RunOneShot(context.Background(), BlockSpec{
		Producer:  ProducerPlanner,
		Code:      `await runShell("false"); done("finished");`,
		Timeout:   5 * time.Second,
		HostTools: &HostTools{AllowShell: true},
	})
	if !resH1.HostToolFailed {
		t.Fatalf("H1: expected HostToolFailed=true on exit_code=1, got %+v", resH1)
	}

	// H3: broad pkill refusal & browserAct unverified_tab do NOT set Blocked/StatusBlocked.
	resPkill, _ := c.RunOneShot(context.Background(), BlockSpec{
		Producer:  ProducerPlanner,
		Code:      `return await runShell("pkill -f et");`,
		Timeout:   5 * time.Second,
		HostTools: &HostTools{AllowShell: true},
	})
	if resPkill.Blocked || resPkill.Status == StatusBlocked || !resPkill.HostToolFailed {
		t.Fatalf("H3: broad pkill must be recoverable (not Blocked), got %+v", resPkill)
	}
	resTab, _ := c.RunOneShot(context.Background(), BlockSpec{
		Producer: ProducerPlanner,
		Code:     `await browserAct([{ op: "click", text: "Go" }]);`,
		Timeout:  5 * time.Second,
		HostTools: &HostTools{
			AllowBrowser: true,
			BrowserAct: func(_ context.Context, _ map[string]any) (map[string]any, bool) {
				return map[string]any{
					"ok":      false,
					"blocked": true,
					"status":  "unverified_tab",
					"error":   "tab timeout",
				}, false
			},
		},
	})
	if resTab.Blocked || resTab.Status == StatusBlocked || resTab.OK {
		t.Fatalf("H3: unverified_tab must fail recoverably without Blocked safety halt, got %+v", resTab)
	}

	// H4: yielded to user input propagates as StatusCancelled with yield message even inside try/catch.
	resYield, _ := c.RunOneShot(context.Background(), BlockSpec{
		Producer: ProducerPlanner,
		Code:     `try { await browserAct([{ op: "click", text: "Go" }]); } catch (e) {}`,
		Timeout:  5 * time.Second,
		HostTools: &HostTools{
			AllowBrowser: true,
			BrowserAct: func(_ context.Context, _ map[string]any) (map[string]any, bool) {
				return map[string]any{
					"ok":     false,
					"status": "aborted",
					"error":  "yielded to user input: host safety state is paused",
				}, false
			},
		},
	})
	if resYield.OK || resYield.Status != StatusCancelled || !strings.Contains(resYield.Error, "yielded to user input") {
		t.Fatalf("H4: expected StatusCancelled + yield error, got %+v", resYield)
	}

	// H5 + LOW: waitSeconds sets HadWaitSeconds & WaitOnlyBlock; combining with state() clears WaitOnlyBlock.
	resWaitOnly, _ := c.RunOneShot(context.Background(), BlockSpec{
		Producer: ProducerPlanner,
		Code:     `await waitSeconds(1);`,
		Timeout:  5 * time.Second,
		HostTools: &HostTools{
			WaitSeconds: func(_ context.Context, _ time.Duration) error { return nil },
		},
	})
	if !resWaitOnly.HadWaitSeconds || !resWaitOnly.WaitOnlyBlock {
		t.Fatalf("H5: expected HadWaitSeconds=true WaitOnlyBlock=true, got %+v", resWaitOnly)
	}
	resWaitSense, _ := c.RunOneShot(context.Background(), BlockSpec{
		Producer: ProducerPlanner,
		Code:     `await waitSeconds(1); await state(); done();`,
		Timeout:  5 * time.Second,
		HostTools: &HostTools{
			WaitSeconds: func(_ context.Context, _ time.Duration) error { return nil },
		},
	})
	if !resWaitSense.HadWaitSeconds || resWaitSense.WaitOnlyBlock {
		t.Fatalf("H5/LOW: waitSeconds+state() must not be WaitOnlyBlock, got %+v", resWaitSense)
	}

	// M2 + M3: browserAct accepts object 2nd arg {tab_index: 2} and does NOT blindly force VisualChanged.
	var gotTabIdx int
	resM2, _ := c.RunOneShot(context.Background(), BlockSpec{
		Producer: ProducerPlanner,
		Code:     `await browserAct([{ op: "click", text: "Save" }], { tab_index: 2 });`,
		Timeout:  5 * time.Second,
		HostTools: &HostTools{
			AllowBrowser: true,
			BrowserAct: func(_ context.Context, args map[string]any) (map[string]any, bool) {
				gotTabIdx, _ = intFromAny(args["tab_index"])
				return map[string]any{"ok": true, "completed": 1, "total": 1}, true
			},
		},
	})
	if !resM2.OK || gotTabIdx != 2 {
		t.Fatalf("M2: expected tab_index=2 from object arg, got ok=%v tabIdx=%d", resM2.OK, gotTabIdx)
	}
	if resM2.VisualChanged {
		t.Fatalf("M3: browserAct must not force VisualChanged=true without frame hash change")
	}
}

func TestRunActionCompilesAndExecutesThroughCanvas(t *testing.T) {
	bridge := &fakeBridge{}
	exec := actions.NewExecutor(actions.Config{
		Bridge: bridge,
		Safety: safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
	})
	c := New(Config{Executor: exec})
	t.Cleanup(func() { _ = c.Close() })

	// Valid commands compile safely via JSON encoding and execute through Node VM.
	cases := []protocol.ActionCommand{
		{
			Kind:             protocol.ActionOpenURL,
			Args:             map[string]any{"url": "https://example.com/q?a=1&b=2"},
			SkipVisualVerify: true,
			SkipDedupe:       true,
		},
		{
			Kind:             protocol.ActionTypeText,
			Args:             map[string]any{"text": `hello "world" 'ok'`},
			SkipVisualVerify: true,
			SkipDedupe:       true,
		},
		{
			Kind:             protocol.ActionScroll,
			Args:             map[string]any{"delta_x": 0, "delta_y": 400},
			SkipVisualVerify: true,
			SkipDedupe:       true,
		},
		{
			Kind:             protocol.ActionClick,
			Args:             map[string]any{"x": 250, "y": 350, "label": "Save"},
			DialogText:       "Confirm save",
			Layer:            "dialog",
			SkipVisualVerify: true,
			SkipDedupe:       true,
		},
		{
			Kind:             protocol.ActionCaptureClip,
			Args:             map[string]any{"kind": "screenshot"},
			SkipVisualVerify: true,
			SkipDedupe:       true,
		},
	}
	for _, cmd := range cases {
		actRes, blockRes, err := c.RunAction(context.Background(), cmd, ActionExecOpts{
			Producer:      ProducerFastpath,
			SkipPreAction: true,
		})
		if err != nil || !actRes.OK || !blockRes.OK {
			t.Fatalf("RunAction(%s) failed: actRes=%+v blockRes=%+v err=%v", cmd.Kind, actRes, blockRes, err)
		}
	}
	if len(bridge.cmds) != len(cases) {
		t.Fatalf("expected %d bridged actions, got %d", len(cases), len(bridge.cmds))
	}
	if got := bridge.cmds[1].Args["text"]; got != `hello "world" 'ok'` {
		t.Fatalf("type_text round-trip mismatch: got %q", got)
	}
	if bridge.cmds[3].DialogText != "Confirm save" || bridge.cmds[3].Layer != "dialog" ||
		!bridge.cmds[3].SkipVisualVerify ||
		!bridge.cmds[3].SkipDedupe {
		t.Fatalf("CmdOverrides not preserved on click: %+v", bridge.cmds[3])
	}
	if bridge.cmds[4].Kind != protocol.ActionCaptureClip {
		t.Fatalf("expected ActionCaptureClip, got %+v", bridge.cmds[4])
	}

	// Always-on hard-deny floor still blocks unsafe open_url through RunAction.
	badRes, badBlock, _ := c.RunAction(context.Background(), protocol.ActionCommand{
		Kind: protocol.ActionOpenURL,
		Args: map[string]any{"url": `https://example.com/q?a="1"`},
	}, ActionExecOpts{Producer: ProducerFastpath, SkipPreAction: true})
	if badRes.OK || !badBlock.Blocked {
		t.Fatalf(
			"expected hard-deny floor to block unsafe open_url via RunAction, got act=%+v block=%+v",
			badRes,
			badBlock,
		)
	}
}

// TestHostToolsSecurityReviewRound2Regressions locks in follow-up host-tool security review fixes.
func TestHostToolsSecurityReviewRound2Regressions(t *testing.T) {
	bridge := &customAckBridge{}
	exec := actions.NewExecutor(actions.Config{
		Bridge: bridge,
		Safety: safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
	})
	c := New(Config{Executor: exec})
	t.Cleanup(func() { _ = c.Close() })

	// R2-1: a try/catch waitSeconds polling loop cannot outlive the block. The
	// paused-time cap is hit, later calls fail fast, and the eval timer kills it.
	wp := c.worker.(*workerProc)
	wp.maxWaitPause = 300 * time.Millisecond
	t0 := time.Now()
	resLoop, _ := c.RunOneShot(context.Background(), BlockSpec{
		Producer: ProducerPlanner,
		Code:     `while (true) { try { await waitSeconds(1); } catch (e) {} }`,
		Timeout:  500 * time.Millisecond,
		HostTools: &HostTools{
			WaitSeconds: func(ctx context.Context, _ time.Duration) error {
				select {
				case <-time.After(100 * time.Millisecond):
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			},
		},
	})
	if resLoop.Status != StatusTimeout {
		t.Fatalf("R2-1: polling loop must end in StatusTimeout, got %+v", resLoop)
	}
	if el := time.Since(t0); el > 5*time.Second {
		t.Fatalf("R2-1: polling loop ran %s, want well under 5s", el)
	}
	// Without try/catch the script sees a clear budget error.
	resBudget, _ := c.RunOneShot(context.Background(), BlockSpec{
		Producer: ProducerPlanner,
		Code:     `for (let i = 0; i < 20; i++) { await waitSeconds(1); }`,
		Timeout:  2 * time.Second,
		HostTools: &HostTools{
			WaitSeconds: func(_ context.Context, _ time.Duration) error {
				time.Sleep(100 * time.Millisecond)
				return nil
			},
		},
	})
	if resBudget.OK || !strings.Contains(resBudget.Error, "time budget for this run_js block") {
		t.Fatalf("R2-1: expected budget error, got %+v", resBudget)
	}
	// Round 3: a refused call that the script catches still counts as the last
	// host-tool failure, so done() is not accepted.
	resCaught, _ := c.RunOneShot(context.Background(), BlockSpec{
		Producer: ProducerPlanner,
		Code:     `for (let i = 0; i < 8; i++) { try { await waitSeconds(1); } catch (e) { break; } } done("waited");`,
		Timeout:  3 * time.Second,
		HostTools: &HostTools{
			WaitSeconds: func(_ context.Context, _ time.Duration) error {
				time.Sleep(100 * time.Millisecond)
				return nil
			},
		},
	})
	if !resCaught.HostToolFailed || resCaught.HostToolFailure == nil {
		t.Fatalf("R3: caught budget refusal must mark HostToolFailed, got %+v", resCaught)
	}
	// Round 4: a host tool that works after a caught refusal clears the failure.
	resCleared, _ := c.RunOneShot(context.Background(), BlockSpec{
		Producer: ProducerPlanner,
		Code:     `for (let i = 0; i < 8; i++) { try { await waitSeconds(1); } catch (e) { break; } } await recallDoc("doc#1"); done("read");`,
		Timeout:  3 * time.Second,
		HostTools: &HostTools{
			AllowShell: true,
			WaitSeconds: func(_ context.Context, _ time.Duration) error {
				time.Sleep(100 * time.Millisecond)
				return nil
			},
			RecallDoc: func(string) map[string]any { return map[string]any{"ok": true, "content": "x"} },
		},
	})
	if resCleared.HostToolFailed || !resCleared.Done {
		t.Fatalf("R4: successful recallDoc after a refusal must clear HostToolFailed, got %+v", resCleared)
	}
	wp.maxWaitPause = 0

	// Round 3: one log line can carry a full shell stdout.
	resLong, _ := c.RunOneShot(context.Background(), BlockSpec{
		Producer: ProducerPlanner,
		Code:     `log("y".repeat(6000));`,
		Timeout:  3 * time.Second,
	})
	if len(resLong.Logs) != 1 || len(resLong.Logs[0]) != 6000 || resLong.LogsTruncated {
		t.Fatalf(
			"R3: 6000-char log line must be kept whole, got len=%d truncated=%v",
			len(strings.Join(resLong.Logs, "")),
			resLong.LogsTruncated,
		)
	}

	// R2-2: log() and step() keep host-tool output unscrubbed for the model.
	bridge.onSend = func(_ context.Context, _ protocol.ActionCommand) (actions.ActionAck, error) {
		return actions.ActionAck{OK: true, Stdout: "alice@example.com 4096 2024-01-15 10:30\n"}, nil
	}
	resLog, err := c.RunOneShot(context.Background(), BlockSpec{
		Producer:  ProducerPlanner,
		Code:      `const a = await runShell("ls -la"); log(a.stdout); await step("list", async () => a.stdout);`,
		Timeout:   5 * time.Second,
		HostTools: &HostTools{AllowShell: true},
	})
	if err != nil || !resLog.OK {
		t.Fatalf("R2-2: block failed: err=%v res=%+v", err, resLog)
	}
	if len(resLog.ModelLogs) == 0 || !strings.Contains(resLog.ModelLogs[0], "alice@example.com 4096 2024-01-15 10:30") {
		t.Fatalf("R2-2: ModelLogs must be unscrubbed, got %#v", resLog.ModelLogs)
	}
	if len(resLog.ModelSteps) == 0 || !strings.Contains(fmt.Sprint(resLog.ModelSteps[0].Result), "alice@example.com") {
		t.Fatalf("R2-2: ModelSteps must be unscrubbed, got %#v", resLog.ModelSteps)
	}
	if len(resLog.Logs) == 0 || strings.Contains(resLog.Logs[0], "alice@example.com") {
		t.Fatalf("R2-2: persisted Logs must stay scrubbed, got %#v", resLog.Logs)
	}

	// R2-4 + R2-5: a failure followed by a successful call clears HostToolFailed,
	// while the failed call's details stay available.
	var calls atomic.Int32
	bridge.onSend = func(_ context.Context, _ protocol.ActionCommand) (actions.ActionAck, error) {
		if calls.Add(1) == 1 {
			return actions.ActionAck{OK: true, ExitCode: 1, Stderr: "no such line"}, nil
		}
		return actions.ActionAck{OK: true, ExitCode: 0, Stdout: "ok"}, nil
	}
	resRecover, _ := c.RunOneShot(context.Background(), BlockSpec{
		Producer:  ProducerPlanner,
		Code:      `await runShell("grep -q x f"); await runShell("grep -q x f"); done("fixed");`,
		Timeout:   5 * time.Second,
		HostTools: &HostTools{AllowShell: true},
	})
	if resRecover.HostToolFailed || !resRecover.HadHostToolFailure || !resRecover.Done {
		t.Fatalf(
			"R2-4: recovered block must end with HostToolFailed=false HadHostToolFailure=true Done=true, got %+v",
			resRecover,
		)
	}
	if f := resRecover.HostToolFailure; f == nil || f.Op != "run_shell" || f.ExitCode != 1 ||
		f.Stderr != "no such line" {
		t.Fatalf("R2-5: expected failed-call detail (run_shell exit=1 stderr), got %#v", resRecover.HostToolFailure)
	}

	// R2-6: a done() after a failed host tool must not close the Canvas plan.
	resPlan, _ := c.RunOneShot(context.Background(), BlockSpec{
		Producer: ProducerPlanner,
		Code:     "// PLAN: submit the form\nawait browserAct([{ op: \"click\", text: \"Submit\" }]);\ndone();",
		Timeout:  5 * time.Second,
		HostTools: &HostTools{
			AllowBrowser: true,
			BrowserAct: func(_ context.Context, _ map[string]any) (map[string]any, bool) {
				return map[string]any{"ok": false, "error": "element not found"}, false
			},
		},
	})
	if !resPlan.HostToolFailed {
		t.Fatalf("R2-6: expected HostToolFailed, got %+v", resPlan)
	}
	if got := c.ActivePlanHeader(); !strings.Contains(got, "submit the form") {
		t.Fatalf("R2-6: plan must stay open after a rejected done(), got %q", got)
	}

	// Model-only payloads are handed out once and not retained on the Canvas.
	for _, b := range c.Snapshot().Blocks {
		if b.ModelResult != nil || b.ModelLogs != nil || b.ModelSteps != nil || b.HostToolFailure != nil {
			t.Fatalf("model-only payloads must not be retained on block %s", b.ID)
		}
	}
}
