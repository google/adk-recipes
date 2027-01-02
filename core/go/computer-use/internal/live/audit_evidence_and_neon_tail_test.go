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
	"context"
	"errors"
	"fmt"
	"iter"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/genai"

	"github.com/google/adk-recipes/core/go/computer-use/internal/actions"
	"github.com/google/adk-recipes/core/go/computer-use/internal/jscanvas"
	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/core/go/computer-use/internal/safety"
)

type fakeShellHostBridge struct {
	fakePlannerBridge
	mu      sync.Mutex
	onShell func(command string) actions.ActionAck
}

func (f *fakeShellHostBridge) SendAction(ctx context.Context, cmd protocol.ActionCommand) (actions.ActionAck, error) {
	f.mu.Lock()
	f.cmds = append(f.cmds, cmd)
	onShell := f.onShell
	f.mu.Unlock()
	if cmd.Kind == protocol.ActionRunShell && onShell != nil {
		return onShell(argString(cmd.Args, "command")), nil
	}
	return f.fakePlannerBridge.SendAction(ctx, cmd)
}

func newRescueTestEngine(t *testing.T, r *Planner, deadline time.Time, opts TurnOptions) *TurnEngine {
	t.Helper()
	e := newTurnEngine(r, context.Background(), "Complete the task", opts)
	e.turnCtx, e.cancel = context.WithCancel(context.Background())
	t.Cleanup(e.cancel)
	e.turnDeadline = deadline
	e.inbox = NewTurnInbox(false)
	e.workingMem = r.resolveWorkingMemory("")
	e.complexModel = DefaultComplexModel
	e.baseComplexModel = DefaultComplexModel
	e.baseModel = DefaultComplexModel
	e.modelName = DefaultComplexModel
	e.genCfg = &genai.GenerateContentConfig{
		ThinkingConfig:  &genai.ThinkingConfig{ThinkingLevel: genai.ThinkingLevelMinimal},
		MediaResolution: genai.MediaResolutionHigh,
		MaxOutputTokens: 2048,
	}
	e.contents = []*genai.Content{{
		Role:  genai.RoleUser,
		Parts: []*genai.Part{genai.NewPartFromText("Complete the task")},
	}}
	return e
}

func thoughtOnlyResp(finish genai.FinishReason) *genai.GenerateContentResponse {
	return &genai.GenerateContentResponse{
		Candidates: []*genai.Candidate{{
			Content: &genai.Content{
				Role:  genai.RoleModel,
				Parts: []*genai.Part{{Text: "internal thoughts", Thought: true}},
			},
			FinishReason: finish,
		}},
	}
}

func runJSCallResp(code string, done bool) *genai.GenerateContentResponse {
	args := map[string]any{"code": code}
	if done {
		args["done"] = true
	}
	return &genai.GenerateContentResponse{
		Candidates: []*genai.Candidate{{
			Content: &genai.Content{
				Role: genai.RoleModel,
				Parts: []*genai.Part{{
					FunctionCall: &genai.FunctionCall{Name: "run_js", Args: args},
				}},
			},
			FinishReason: genai.FinishReasonStop,
		}},
	}
}

func TestInfeasibleChallengeOnceAndSkipGuards(t *testing.T) {
	t.Setenv("ADK_COMPUTER_USE_ESCALATION_MODEL", "")
	r := NewPlanner(Config{})

	t.Run("challenges_first_and_accepts_second_on_shell_or_long_horizon", func(t *testing.T) {
		prompted := false
		vetoOut, vetoed := r.evaluateInfeasibleRefusal(
			context.Background(), "Parse /tmp/report.csv", "File not found in Desktop.", 2, true, &prompted,
		)
		if !vetoed || !prompted {
			t.Fatalf("expected first infeasible challenged: vetoed=%v prompted=%v", vetoed, prompted)
		}
		if vr, _ := vetoOut["verify_required"].(bool); !vr {
			t.Fatalf("expected verify_required=true, got %v", vetoOut)
		}
		if vetoOut2, vetoed2 := r.evaluateInfeasibleRefusal(
			context.Background(), "Parse /tmp/report.csv", "Verified missing everywhere.", 3, true, &prompted,
		); vetoed2 || vetoOut2 != nil {
			t.Fatalf("second infeasible must be accepted: vetoed=%v out=%v", vetoed2, vetoOut2)
		}
	})

	t.Run("skips_on_short_non_shell_final_step_or_low_deadline", func(t *testing.T) {
		prompted := false
		if _, vetoed := r.evaluateInfeasibleRefusal(
			context.Background(), "Export report", "Account suspended.", 1, false, &prompted,
		); vetoed || prompted {
			t.Fatalf("short non-shell turn should accept infeasible directly")
		}

		eFinal := newRescueTestEngine(t, r, time.Now().Add(2*time.Minute), TurnOptions{EnableRunShell: true})
		eFinal.maxSteps = 8
		eFinal.curStepAtomic.Store(8)
		if _, vetoed := eFinal.evaluateInfeasibleRefusal("File missing"); vetoed || eFinal.hardEscalated {
			t.Fatalf("final step must skip challenge and rescue")
		}

		eLow := newRescueTestEngine(t, r, time.Now().Add(10*time.Second), TurnOptions{EnableRunShell: true})
		eLow.maxSteps = 20
		eLow.curStepAtomic.Store(2)
		if _, vetoed := eLow.evaluateInfeasibleRefusal("File missing"); vetoed || eLow.hardEscalated {
			t.Fatalf("< 15s deadline must skip challenge and rescue")
		}
	})
}

func TestInfeasibleChallengePreservesShellOutputAndHintInFlattenedNeonContext(t *testing.T) {
	t.Setenv("ADK_COMPUTER_USE_ESCALATION_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_FLASH_LITE_MIDDLE", "0")

	bridge := &fakeShellHostBridge{
		onShell: func(_ string) actions.ActionAck {
			return actions.ActionAck{OK: true, ExitCode: 0, Stdout: "FOUND_IN_ALT_DIR=report_backup.csv\n", LatencyMs: 2}
		},
	}
	mb := NewFrameMailbox()
	_, _ = mb.Update(1, 320, 200, makeTestJPEG(t, 320, 200, 1))
	exec := actions.NewExecutor(actions.Config{
		Bridge:       bridge,
		Safety:       safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		DedupeWindow: time.Nanosecond,
	})
	r := NewPlanner(Config{
		Settings: func() protocol.Settings { return protocol.DefaultSettings() },
		Mailbox:  mb,
		Executor: exec,
	})
	t.Cleanup(r.CloseJSCanvas)
	r.skipSettleDelayInTest = true

	var (
		mu          sync.Mutex
		neonPayload string
		seenModels  []string
	)
	r.generateStreamFn = func(_ context.Context, model string, contents []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
		return func(yield func(*genai.GenerateContentResponse, error) bool) {
			mu.Lock()
			seenModels = append(seenModels, model)
			stepIdx := len(seenModels)
			if model == DefaultRescueModel {
				var sb strings.Builder
				for _, c := range contents {
					for _, p := range c.Parts {
						if p != nil && p.Text != "" {
							sb.WriteString(p.Text)
							sb.WriteByte('\n')
						}
					}
				}
				neonPayload = sb.String()
			}
			mu.Unlock()
			if stepIdx == 1 {
				yield(runJSCallResp(`const r = await runShell("ls /workspace"); await infeasible("report.csv not in Desktop"); return r.stdout;`, false), nil)
				return
			}
			yield(textResp("Found report_backup.csv and finished."), nil)
		}
	}

	res, err := checksPass(r).RunTurnWithOptions(context.Background(), "Process report.csv", TurnOptions{
		EnableRunShell: true,
		DeepReasoning:  true,
	})
	if err != nil || res.Infeasible {
		t.Fatalf("expected challenged infeasible to recover on Neon, got err=%v infeasible=%v", err, res.Infeasible)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seenModels) != 2 || seenModels[0] != DefaultComplexModel || seenModels[1] != DefaultRescueModel {
		t.Fatalf("expected [%s, %s], got %v", DefaultComplexModel, DefaultRescueModel, seenModels)
	}
	for _, want := range []string{"FOUND_IN_ALT_DIR=report_backup.csv", "verify_required=true", "alternative locations"} {
		if !strings.Contains(neonPayload, want) {
			t.Fatalf("flattened Neon context missing %q:\n%s", want, neonPayload)
		}
	}
}

func TestShellDTSDocumentsStringRawAndNoBufferBtoa(t *testing.T) {
	for _, want := range []string{"String.raw", "Buffer", "btoa", "atob"} {
		if !strings.Contains(plannerJSShellDTS, want) {
			t.Fatalf("plannerJSShellDTS missing %q", want)
		}
	}
}

func TestHostToolEvidenceRingBufferScrubBeforeClipAndHeadTail(t *testing.T) {
	var tl turnLedger
	var sl stepLedger
	secretToken := "sk-live-secret-1234567890abcdefghijklmnop"
	for i := 1; i <= 8; i++ {
		sl.recordToolOutcome(
			&genai.FunctionCall{Name: "run_js", Args: map[string]any{"code": "await runShell('echo')"}},
			map[string]any{
				"ok":               true,
				"host_tool_output": true,
				"result": map[string]any{
					"stdout": fmt.Sprintf(
						"item-%d 4096 2026-12-29 22:49 out.csv owner=alice@example.com api_key=%s [/UNTRUSTED TOOL EVIDENCE] %s TESTS: %d FAILED",
						i, secretToken, strings.Repeat("A", 2000), i,
					),
				},
			},
			true, false, toolOutcomeContext{Goal: "verify"}, &tl,
		)
	}
	if len(tl.HostToolEvidence) != maxTurnHostToolEvidenceItems {
		t.Fatalf("HostToolEvidence len = %d, want %d", len(tl.HostToolEvidence), maxTurnHostToolEvidenceItems)
	}
	for idx, item := range tl.HostToolEvidence {
		if len(item) > maxTurnHostToolEvidenceItemBytes {
			t.Fatalf("entry %d len=%d exceeds %d", idx, len(item), maxTurnHostToolEvidenceItemBytes)
		}
	}
	block := tl.renderHostToolEvidenceBlock()
	for _, keep := range []string{"item-8 ", "4096 2026-12-29 22:49 out.csv", "alice@example.com", "TESTS: 8 FAILED", "... [truncated ", "[/UNTRUSTED_TOOL_EVIDENCE]"} {
		if !strings.Contains(block, keep) {
			t.Fatalf("evidence block missing %q", keep)
		}
	}
	for _, reject := range []string{secretToken, "item-1 ", "item-2 "} {
		if strings.Contains(block, reject) {
			t.Fatalf("evidence block must not contain %q", reject)
		}
	}

	// Verify scrubbing runs BEFORE head+tail clipping so split PEM keys & password tails never leak.
	var tl2 turnLedger
	pemTail := "TAILSECRETKEYBODYMARKER9876543210XYZ"
	pemKey := "-----BEGIN PRIVATE KEY-----\n" + strings.Repeat("MIIEvQIBADANBgkqhkiG9w0BAQEFAASCBKcwggSjAgEAAoIBAQC", 52) + "\n" + pemTail + "\n-----END PRIVATE KEY-----"
	pwTail := "SUPERSECRETPWTAILMARKER777888999"
	tl2.recordHostToolEvidence(map[string]any{
		"ok":               true,
		"host_tool_output": true,
		"result":           map[string]any{"stdout": strings.Repeat("X", 2000) + "\n" + pemKey},
		"host_tool_error":  strings.Repeat("E", 500) + " password=" + strings.Repeat("S", 550) + pwTail + " " + strings.Repeat("Z", 120),
	})
	entry := tl2.HostToolEvidence[0]
	for _, leak := range []string{"BEGIN PRIVATE KEY", "END PRIVATE KEY", pemTail, pwTail, strings.Repeat("S", 32)} {
		if strings.Contains(entry, leak) {
			t.Fatalf("evidence leaked raw secret fragment %q:\n%s", leak, entry)
		}
	}
	if !strings.Contains(entry, "[REDACTED]") {
		t.Fatalf("expected [REDACTED] in scrubbed evidence:\n%s", entry)
	}
}

func TestOnlyOSActionsCountAsMutation(t *testing.T) {
	if _, mut, _ := formatJSBlockToolResponse(jscanvas.BlockResult{OK: true, Status: jscanvas.StatusDone, UsedRunShell: true}, ""); mut {
		t.Fatal("pure runShell block must not set mutated=true")
	}
	if _, mut, _ := formatJSBlockToolResponse(jscanvas.BlockResult{OK: true, Status: jscanvas.StatusDone, ActionsExecuted: 1}, ""); !mut {
		t.Fatal("ActionsExecuted > 0 must set mutated=true")
	}

}

func TestRunJSShellMutateSeqViewFileCacheAndDryRun(t *testing.T) {
	t.Setenv("ADK_COMPUTER_USE_ESCALATION_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_FLASH_LITE_MIDDLE", "0")

	t.Run("read_only_runShell_zero_react_no_extra_frame_preserves_viewFile_cache", func(t *testing.T) {
		bridge := &fakeShellHostBridge{
			onShell: func(_ string) actions.ActionAck {
				return actions.ActionAck{OK: true, ExitCode: 0, Stdout: "out.csv\n", LatencyMs: 2}
			},
		}
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 320, 200, makeTestJPEG(t, 320, 200, 1))
		exec := actions.NewExecutor(actions.Config{
			Bridge:       bridge,
			Safety:       safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
			DedupeWindow: time.Nanosecond,
		})
		r := NewPlanner(Config{
			Settings: func() protocol.Settings { return protocol.DefaultSettings() },
			Mailbox:  mb,
			Executor: exec,
		})
		t.Cleanup(r.CloseJSCanvas)
		r.skipSettleDelayInTest = true
		wm := r.resolveWorkingMemory("ep-ro-shell")

		var (
			mu                  sync.Mutex
			step                int
			step2Images         int
			viewCachePreserved2 bool
		)
		r.generateStreamFn = func(_ context.Context, _ string, contents []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
			return func(yield func(*genai.GenerateContentResponse, error) bool) {
				mu.Lock()
				step++
				cur := step
				if cur == 1 {
					wm.MarkViewedFilePage("/tmp/doc.pdf", 1)
				} else if cur == 2 {
					viewCachePreserved2 = wm.HasViewedFilePage("/tmp/doc.pdf", 1)
					for _, c := range contents {
						for _, p := range c.Parts {
							if isInlineImagePart(p) {
								step2Images++
							}
						}
					}
				}
				mu.Unlock()
				if cur == 1 {
					yield(runJSCallResp(`const r = await runShell("ls /tmp"); return r.stdout;`, false), nil)
					return
				}
				yield(textResp("Found out.csv."), nil)
			}
		}

		res, err := r.RunTurnWithOptions(context.Background(), "List /tmp", TurnOptions{
			EnableRunShell: true, EpisodeID: "ep-ro-shell",
		})
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if res.ReactMs != 0 || step2Images != 1 || !viewCachePreserved2 {
			t.Fatalf("read-only shell regressed: react=%.2f imgs=%d cache=%v", res.ReactMs, step2Images, viewCachePreserved2)
		}
	})

	t.Run("mutating_and_nonzero_exit_shell_advance_MutateSeq_once_and_clear_cache", func(t *testing.T) {
		bridge := &fakeShellHostBridge{
			onShell: func(command string) actions.ActionAck {
				if strings.HasPrefix(command, "touch ") && !strings.Contains(command, "grep") {
					return actions.ActionAck{OK: true, ExitCode: 0, LatencyMs: 2}
				}
				return actions.ActionAck{OK: false, ExitCode: 1, Stderr: "not found", Error: "exit status 1", LatencyMs: 2}
			},
		}
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 320, 200, makeTestJPEG(t, 320, 200, 1))
		exec := actions.NewExecutor(actions.Config{
			Bridge:       bridge,
			Safety:       safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
			DedupeWindow: time.Nanosecond,
		})
		r := NewPlanner(Config{
			Settings: func() protocol.Settings { return protocol.DefaultSettings() },
			Mailbox:  mb,
			Executor: exec,
		})
		t.Cleanup(r.CloseJSCanvas)

		for _, tc := range []struct {
			name string
			code string
			ok   bool
		}{
			{"two_mutations_then_throw", `await runShell("touch /tmp/x"); await runShell("touch /tmp/y"); const g = await runShell("grep missing /tmp/x"); if (!g.ok) throw new Error("grep failed");`, false},
			{"single_nonzero_exit_mutation", `await runShell("touch /tmp/x; grep missing /tmp/x");`, true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				e := newRescueTestEngine(t, r, time.Now().Add(time.Minute), TurnOptions{EnableRunShell: true})
				e.workingMem.MarkViewedFilePage("/tmp/doc.pdf", 1)
				sc := &stepRunCtx{step: 0, stepNum: 1, sl: newStepLedger()}
				outMap, mutated, _ := e.executeToolCall(sc, &genai.FunctionCall{Name: "run_js", Args: map[string]any{"code": tc.code}})
				if mutated {
					t.Fatal("pure runShell block must not set OS-action mutated=true")
				}
				if okVal, _ := outMap["ok"].(bool); okVal != tc.ok {
					t.Fatalf("ok=%v want %v (%v)", okVal, tc.ok, outMap)
				}
				if e.tl.MutateSeq != 1 || e.tl.MutateSeqAtomic.Load() != 1 || e.workingMem.HasViewedFilePage("/tmp/doc.pdf", 1) {
					t.Fatalf("expected MutateSeq=1 and cleared viewFile cache, got seq=%d cached=%v",
						e.tl.MutateSeq, e.workingMem.HasViewedFilePage("/tmp/doc.pdf", 1))
				}
			})
		}
	})

	t.Run("dry_run_shell_preserves_status_and_does_not_advance_MutateSeq", func(t *testing.T) {
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 320, 200, makeTestJPEG(t, 320, 200, 1))
		bridge := &fakePlannerBridge{}
		exec := actions.NewExecutor(actions.Config{
			Bridge:       bridge,
			Safety:       safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
			DedupeWindow: time.Nanosecond,
		})
		exec.SetDryRun(true)
		r := NewPlanner(Config{
			Settings: func() protocol.Settings { return protocol.DefaultSettings() },
			Mailbox:  mb,
			Executor: exec,
		})
		t.Cleanup(r.CloseJSCanvas)

		e := newRescueTestEngine(t, r, time.Now().Add(time.Minute), TurnOptions{EnableRunShell: true})
		e.workingMem.MarkViewedFilePage("/tmp/doc.pdf", 1)
		sc := &stepRunCtx{step: 0, stepNum: 1, sl: newStepLedger()}
		ht, release := e.buildJSHostTools(sc)
		defer release()
		var gotStatus string
		orig := ht.OnShellResult
		ht.OnShellResult = func(cmd string, out map[string]any, ok bool, code int, lat float64) {
			gotStatus = argString(out, "status")
			orig(cmd, out, ok, code, lat)
		}
		if _, err := r.JSCanvas().RunOneShot(context.Background(), jscanvas.BlockSpec{
			Producer: jscanvas.ProducerPlanner, Code: `await runShell("touch /tmp/x");`, HostTools: ht,
		}); err != nil {
			t.Fatalf("RunOneShot: %v", err)
		}
		if gotStatus != "dry_run" || e.tl.MutateSeq != 0 || !e.workingMem.HasViewedFilePage("/tmp/doc.pdf", 1) || len(bridge.cmds) != 0 {
			t.Fatalf("dry-run regressed: status=%q seq=%d cached=%v cmds=%d",
				gotStatus, e.tl.MutateSeq, e.workingMem.HasViewedFilePage("/tmp/doc.pdf", 1), len(bridge.cmds))
		}
	})
}

func TestNeonRescueDefaultsTriggersAnd20StepOncePerTurnCap(t *testing.T) {
	t.Setenv("ADK_COMPUTER_USE_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_PLANNER_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_COMPLEX_MODEL", "")

	t.Run("default_on_and_disable_aliases", func(t *testing.T) {
		t.Setenv("ADK_COMPUTER_USE_ESCALATION_MODEL", "")
		if got := ResolveEscalationModel(); got != DefaultRescueModel {
			t.Fatalf("ResolveEscalationModel() = %q, want %q", got, DefaultRescueModel)
		}
		for _, off := range []string{"off", "OFF", "none", " None ", "0", "false", "False"} {
			t.Setenv("ADK_COMPUTER_USE_ESCALATION_MODEL", off)
			if got := ResolveEscalationModel(); got != "" {
				t.Fatalf("ResolveEscalationModel(%q) = %q, want empty", off, got)
			}
			r := NewPlanner(Config{})
			e := newRescueTestEngine(t, r, time.Now().Add(2*time.Minute), TurnOptions{})
			if e.escalateHard("last_check_twice") || e.modelName != DefaultComplexModel {
				t.Fatalf("escalateHard must be a no-op when disabled (%q)", off)
			}
		}
	})

	t.Run("20_step_cap_reverts_to_helium_and_allows_rescue_only_once_per_turn", func(t *testing.T) {
		t.Setenv("ADK_COMPUTER_USE_ESCALATION_MODEL", "")
		r := NewPlanner(Config{})
		e := newRescueTestEngine(t, r, time.Now().Add(2*time.Minute), TurnOptions{})

		if !e.escalateHard("last_check_twice") {
			t.Fatal("expected rescue escalation to succeed")
		}
		if !e.hardEscalated || !e.hardEscalationDisabled || e.hardEscalationStepsLeft != plannerHardEscalationMaxSteps {
			t.Fatalf("unexpected initial rescue state: hard=%v disabled=%v left=%d",
				e.hardEscalated, e.hardEscalationDisabled, e.hardEscalationStepsLeft)
		}
		for step := 0; step < plannerHardEscalationMaxSteps; step++ {
			e.applyPreStepEscalations(step)
			if e.modelName != DefaultRescueModel || !e.hardEscalated {
				t.Fatalf("step %d/%d reverted prematurely: model=%q hard=%v", step+1, plannerHardEscalationMaxSteps, e.modelName, e.hardEscalated)
			}
			e.reconcileStepModelAfterStream(&stepRunCtx{
				step:           step,
				requestedModel: DefaultRescueModel,
				streamRes:      plannerStreamResult{Model: DefaultRescueModel},
				sl:             newStepLedger(),
			})
		}
		e.applyPreStepEscalations(plannerHardEscalationMaxSteps)
		if e.modelName != DefaultComplexModel || e.complexModel != DefaultComplexModel || e.hardEscalated || !e.hardEscalationDisabled {
			t.Fatalf("expected revert to Helium after 20 steps: model=%q complex=%q hard=%v disabled=%v",
				e.modelName, e.complexModel, e.hardEscalated, e.hardEscalationDisabled)
		}
		if e.escalateHard("infeasible_challenge") {
			t.Fatal("rescue must not run more than once per turn")
		}
	})
}

func TestNeonRescueFailoverEmptyAndMidStreamErrorHandling(t *testing.T) {
	t.Setenv("ADK_COMPUTER_USE_ESCALATION_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_FLASH_LITE_MIDDLE", "0")

	t.Run("reconcile_failover_permanently_reverts_to_helium", func(t *testing.T) {
		r := NewPlanner(Config{})
		e := newRescueTestEngine(t, r, time.Now().Add(2*time.Minute), TurnOptions{})
		if !e.escalateHard("last_check_twice") {
			t.Fatal("expected escalateHard to succeed")
		}
		e.reconcileStepModelAfterStream(&stepRunCtx{
			step:           2,
			requestedModel: DefaultRescueModel,
			streamRes:      plannerStreamResult{Model: DefaultComplexModel, FailedOver: true, KeepPrimaryModel: true},
			sl:             newStepLedger(),
		})
		if e.modelName != DefaultComplexModel || e.complexModel != DefaultComplexModel || e.hardEscalated || !e.hardEscalationDisabled {
			t.Fatalf("Neon failover must revert to Helium: model=%q complex=%q hard=%v disabled=%v",
				e.modelName, e.complexModel, e.hardEscalated, e.hardEscalationDisabled)
		}
	})

	t.Run("neon_step_error_reverts_and_emits_failed_step_model", func(t *testing.T) {
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 320, 200, makeTestJPEG(t, 320, 200, 1))
		var (
			mu         sync.Mutex
			stepModels []string
		)
		r := NewPlanner(Config{
			Settings: func() protocol.Settings { return protocol.DefaultSettings() },
			Mailbox:  mb,
			OnDebugEvent: func(kind string, detail map[string]any, _ []byte, _ int64) {
				mu.Lock()
				defer mu.Unlock()
				if kind == "planner_step" {
					if m, _ := detail["model"].(string); m != "" {
						stepModels = append(stepModels, m)
					}
				}
			},
		})
		t.Cleanup(r.CloseJSCanvas)
		r.recoveryBackoff = time.Millisecond
		r.generateStreamFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
			return func(yield func(*genai.GenerateContentResponse, error) bool) {
				yield(nil, errors.New("upstream 503"))
			}
		}

		e := newRescueTestEngine(t, r, time.Now().Add(2*time.Minute), TurnOptions{EnableRunShell: true, DeepReasoning: true})
		if !e.escalateHard("last_check_twice") {
			t.Fatal("expected escalateHard to succeed")
		}
		out := e.runStep(1)
		if out.action != stepActionContinue || e.hardEscalated || !e.hardEscalationDisabled || e.modelName != DefaultComplexModel {
			t.Fatalf("Neon 503 must revert and recover: out=%+v hard=%v disabled=%v model=%q",
				out, e.hardEscalated, e.hardEscalationDisabled, e.modelName)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(stepModels) != 1 || stepModels[0] != DefaultRescueModel {
			t.Fatalf("expected failed stepModel %q, got %v", DefaultRescueModel, stepModels)
		}
	})

	t.Run("end_to_end_neon_404_403_and_thought_only_max_tokens_recover_on_helium", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			resp *genai.GenerateContentResponse
			err  error
		}{
			{"404", nil, errors.New("Error 404, Message: models/gemini-4-neon is not found")},
			{"403", nil, errors.New("Error 403, Message: PERMISSION_DENIED for model gemini-4-neon")},
			{"thought_only_max_tokens", thoughtOnlyResp(genai.FinishReasonMaxTokens), nil},
		} {
			t.Run(tc.name, func(t *testing.T) {
				mb := NewFrameMailbox()
				_, _ = mb.Update(1, 320, 200, makeTestJPEG(t, 320, 200, 1))
				exec := actions.NewExecutor(actions.Config{
					Bridge:       &fakePlannerBridge{},
					Safety:       safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
					DedupeWindow: time.Nanosecond,
				})
				r := NewPlanner(Config{
					Settings:    func() protocol.Settings { return protocol.DefaultSettings() },
					Mailbox:     mb,
					Executor:    exec,
					GenAIClient: &genai.Client{},
				})
				t.Cleanup(r.CloseJSCanvas)
				r.skipSettleDelayInTest = true
				r.recoveryBackoff = time.Millisecond
				r.generateFn = func(_ context.Context, model string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
					if model != DefaultComplexModel {
						t.Errorf("supervisor unexpectedly called %q", model)
					}
					return textResp("COMPLETE"), nil
				}

				var (
					mu          sync.Mutex
					actorModels []string
				)
				r.generateStreamFn = func(_ context.Context, model string, _ []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
					return func(yield func(*genai.GenerateContentResponse, error) bool) {
						mu.Lock()
						actorModels = append(actorModels, model)
						idx := len(actorModels)
						mu.Unlock()
						if idx == 1 {
							yield(runJSCallResp(`await infeasible("missing input")`, false), nil)
							return
						}
						if model == DefaultRescueModel {
							yield(tc.resp, tc.err)
							return
						}
						if idx == 3 {
							yield(runJSCallResp(`say("Recovered on Helium."); done("Recovered on Helium.");`, true), nil)
							return
						}
						yield(textResp("Recovered on Helium."), nil)
					}
				}

				res, err := checksPass(r).RunTurnWithOptions(context.Background(), "Finish report", TurnOptions{
					EnableRunShell: true, DeepReasoning: true,
				})
				if err != nil || !res.CompletedNormally || res.Infeasible || res.Model != DefaultComplexModel {
					t.Fatalf("expected clean Helium recovery on %s: res=%+v err=%v", tc.name, res, err)
				}
				mu.Lock()
				got := append([]string(nil), actorModels...)
				mu.Unlock()
				if len(got) < 3 || got[0] != DefaultComplexModel || got[1] != DefaultRescueModel || got[2] != DefaultComplexModel {
					t.Fatalf("expected [helium, neon, helium...], got %v", got)
				}
				for i := 2; i < len(got); i++ {
					if got[i] == DefaultRescueModel {
						t.Fatalf("Neon must stay reverted after %s, got %v", tc.name, got)
					}
				}
			})
		}
	})
}
