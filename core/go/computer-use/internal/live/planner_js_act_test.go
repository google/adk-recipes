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
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"iter"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"google.golang.org/genai"

	"github.com/google/adk-recipes/core/go/computer-use/internal/actions"
	"github.com/google/adk-recipes/core/go/computer-use/internal/decisions"
	"github.com/google/adk-recipes/core/go/computer-use/internal/decisions/clickdriver"
	"github.com/google/adk-recipes/core/go/computer-use/internal/desktop"
	"github.com/google/adk-recipes/core/go/computer-use/internal/host/cdp"
	"github.com/google/adk-recipes/core/go/computer-use/internal/jscanvas"
	"github.com/google/adk-recipes/core/go/computer-use/internal/overlays"
	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/core/go/computer-use/internal/safety"
	"github.com/google/adk-recipes/core/go/computer-use/internal/store"
)

func toolNamesFromGenAI(tools []*genai.Tool) map[string]bool {
	out := make(map[string]bool)
	for _, tl := range tools {
		if tl == nil {
			continue
		}
		for _, fd := range tl.FunctionDeclarations {
			if fd != nil {
				out[fd.Name] = true
			}
		}
	}
	return out
}

func TestJSOnlyToolsDTSLockstepAndPromptVariants(t *testing.T) {
	// 1. JS-only mode is unconditional regardless of env var.
	t.Setenv("ADK_COMPUTER_USE_JS_ACTIONS", "off")
	if got := jsActionsMode(); got != "only" {
		t.Fatalf("jsActionsMode() = %q, want %q", got, "only")
	}
	if !jsActionsOnly() || !jsActionsEnabled() {
		t.Fatal("expected jsActionsOnly() and jsActionsEnabled() to be unconditionally true")
	}

	// 2. applyJSActionsToToolsAndPrompt strips ALL non-Canvas FunctionDeclarations,
	//    leaving strictly {run_js, uncomment_stage} even when shell & browser host
	//    capabilities are enabled (which instead append Screen-JS .d.ts globals).
	fullInput := buildPlannerToolsWithFullOptions(false, true, true)
	jsFull, sysNormal := applyJSActionsToToolsAndPrompt(fullInput, plannerJSOnlySystemInstruction, false, false)
	gotFull := toolNamesFromGenAI(jsFull)
	wantFull := map[string]bool{
		"run_js":          true,
		"uncomment_stage": true,
	}
	if len(gotFull) != len(wantFull) {
		t.Fatalf("jsFull tools = %v, want exact %v", gotFull, wantFull)
	}
	for name := range wantFull {
		if !gotFull[name] {
			t.Fatalf("jsFull missing %q (got %v)", name, gotFull)
		}
	}
	if !strings.Contains(sysNormal, plannerJSShellDTSMarker) ||
		!strings.Contains(sysNormal, plannerJSBrowserDTSMarker) {
		t.Fatalf("expected shell and browser Screen-JS .d.ts declarations appended when enabled")
	}

	stdInput := buildPlannerToolsWithFullOptions(false, false, false)
	jsStd, sysStd := applyJSActionsToToolsAndPrompt(stdInput, plannerJSOnlySystemInstruction, false, false)
	gotStd := toolNamesFromGenAI(jsStd)
	if len(gotStd) != 2 || !gotStd["run_js"] || !gotStd["uncomment_stage"] {
		t.Fatalf("jsStd tools = %v, want exact {run_js, uncomment_stage}", gotStd)
	}
	if strings.Contains(sysStd, plannerJSShellDTSMarker) || strings.Contains(sysStd, plannerJSBrowserDTSMarker) {
		t.Fatalf("expected shell and browser Screen-JS .d.ts declarations omitted when disabled")
	}

	// Point-only MUST NOT early-return: still JS-only tools + point-only JS prompt teaching draw + say.
	ptInput := buildPlannerToolsWithFullOptions(true, false, false)
	jsPt, sysPoint := applyJSActionsToToolsAndPrompt(ptInput, plannerJSOnlySystemInstruction, true, false)
	gotPt := toolNamesFromGenAI(jsPt)
	if len(gotPt) != 2 || !gotPt["run_js"] || !gotPt["uncomment_stage"] {
		t.Fatalf("pointOnly tools = %v, want exact {run_js, uncomment_stage}", gotPt)
	}
	if !strings.Contains(sysPoint, "draw(") || !strings.Contains(sysPoint, "say(") {
		t.Fatalf("pointOnly prompt must teach draw(...) and say(...), got:\n%s", sysPoint)
	}

	_, sysDynamic := applyJSActionsToToolsAndPrompt(nil, plannerJSOnlyDynamicSystemInstruction, false, false)
	jsQuestion, sysQuestion := applyJSActionsToToolsAndPrompt(stdInput, plannerJSOnlySystemInstruction, false, true)
	if len(jsQuestion) != 0 {
		t.Fatalf("questionOnly tools = %+v, want nil/empty for 1-step tool-free verbal reply", jsQuestion)
	}
	_, sysOSWorld := applyJSActionsToToolsAndPrompt(fullInput, plannerJSOnlyOSWorldSystemInstruction, false, false)

	// 3. .d.ts lockstep check against internal/jscanvas/worker.js.
	workerBytes, err := os.ReadFile(filepath.Join("..", "jscanvas", "worker.js"))
	if err != nil {
		t.Fatalf("read worker.js: %v", err)
	}
	workerSrc := string(workerBytes)
	reDeclFn := regexp.MustCompile(`declare function ([A-Za-z_][A-Za-z0-9_]*)\(`)
	for label, prompt := range map[string]string{
		"normal":  sysNormal,
		"osworld": sysOSWorld,
	} {
		matches := reDeclFn.FindAllStringSubmatch(prompt, -1)
		if len(matches) < 25 {
			t.Fatalf("%s prompt expected >=25 .d.ts declare function entries, got %d", label, len(matches))
		}
		for _, m := range matches {
			fn := m[1]
			if !strings.Contains(workerSrc, "'"+fn+"'") && !strings.Contains(workerSrc, `"`+fn+`"`) {
				t.Fatalf("%s .d.ts declares %q which is missing from worker.js RESERVED_DSL_GLOBALS", label, fn)
			}
		}
	}

	// 4. Section 4 canvas grammar requirements in normal prompt.
	for _, want := range []string{
		"// PLAN:",
		"// [ ]",
		"// [x] #a2",
		"// @ignore:",
		"// @plan: done",
		"// @stage:<name> [risk=low]",
		"// // [x] #a3",
		"[risk=commit]",
		"say(",
		"ask(",
		"draw(",
		"infeasible(",
		"classify(",
		"store(",
		"load(",
		"clearCanvas(",
		"click empty canvas whitespace to deselect the previous shape",
		"call await controls() or await state() before the next action inside it",
		"screen_changed",
		"if a site asks to verify a human is present",
	} {
		if !strings.Contains(sysNormal, want) {
			t.Fatalf("plannerJSOnlySystemInstruction missing %q", want)
		}
	}
	if !strings.Contains(sysOSWorld, "If a site asks to verify a human is present") {
		t.Fatal("plannerJSOnlyOSWorldSystemInstruction missing human-verification handoff rule")
	}
	stdToolsJSON, err := json.Marshal(jsStd)
	if err != nil {
		t.Fatalf("marshal jsStd tools: %v", err)
	}
	staticPrefixBytes := len(sysNormal) + len(stdToolsJSON)
	t.Logf("staticPrefixBytes=%d (sys=%d tools=%d)", staticPrefixBytes, len(sysNormal), len(stdToolsJSON))
	if staticPrefixBytes < 16500 {
		t.Fatalf(
			"plannerJSOnlySystemInstruction + toolsJSON = %d bytes (sys=%d tools=%d), want >= 16500 bytes to clear 4,096-token implicit KV cache floor",
			staticPrefixBytes,
			len(sysNormal),
			len(stdToolsJSON),
		)
	}
	if staticPrefixBytes > 24500 {
		t.Fatalf(
			"plannerJSOnlySystemInstruction + toolsJSON = %d bytes (sys=%d tools=%d), want <= 24500 bytes (keep prompt crisp)",
			staticPrefixBytes,
			len(sysNormal),
			len(stdToolsJSON),
		)
	}

	// 5. None of the 5 JS-only prompt variants may mention undeclared legacy tools.
	forbidden := []string{
		"act_batch",
		"draw_annotation",
		"show_text",
		"ask_user",
		"report_infeasible",
		"save_note",
		"update_plan",
	}
	for label, prompt := range map[string]string{
		"normal":        sysNormal,
		"dynamic":       sysDynamic,
		"point_only":    sysPoint,
		"question_only": sysQuestion,
		"osworld":       sysOSWorld,
	} {
		for _, bad := range forbidden {
			if strings.Contains(prompt, bad) {
				t.Fatalf("JS-only prompt variant %q mentions undeclared legacy tool %q", label, bad)
			}
		}
	}

	// 5b. Turn-0 and mid-turn injected directives must not name undeclared legacy tools.
	for label, dir := range map[string]string{
		"js_shell_lifecycle":    plannerJSShellAndLifecycleDirective,
		"js_question_only":      plannerJSQuestionOnlyDirective,
		"advice_only_veto":      plannerAdviceOnlyVetoDirective,
		"repeat_return_warning": plannerRepeatReturnWarning,
		"direct_audio_normal":   buildDirectAudioTurn0Text("open settings", false),
		"direct_audio_point":    buildDirectAudioTurn0Text("point here", true),
		"stable_turn0_point":    buildStableTurn0Text("point here", true),
	} {
		for _, bad := range forbidden {
			if strings.Contains(dir, bad) {
				t.Fatalf("injected directive %q mentions undeclared legacy tool %q: %s", label, bad, dir)
			}
		}
	}

	// 6. Supervisor prompts must not name removed legacy tools.
	for _, mode := range []string{"audit", "monitor"} {
		supPrompt := buildSupervisorPrompt(mode, "Finish the task", "Host mode: EnableRunShell")
		for _, bad := range forbidden {
			if strings.Contains(supPrompt, bad) {
				t.Fatalf("supervisor %q prompt mentions removed legacy tool %q", mode, bad)
			}
		}
	}

	// 7. Quick-check endsStreamWait and browser-diff mutating detection include JS tools.
	for _, tool := range []string{"run_js", "uncomment_stage"} {
		if !endsStreamWait(tool) {
			t.Fatalf("endsStreamWait(%q) = false, want true", tool)
		}
	}
	for _, tool := range []string{"run_js", "uncomment_stage"} {
		if !isBrowserDiffMutatingTool(tool, nil) {
			t.Fatalf("isBrowserDiffMutatingTool(%q) = false, want true", tool)
		}
	}

	// 8. Cache key includes |js=only.
	if k := explicitCacheKeyFull("gemini-helium", false, false, false); !strings.Contains(k, "|js=only") {
		t.Fatalf("explicitCacheKeyFull = %q, want |js=only suffix", k)
	}

	// 9. ProactiveIdleEnabled defaults to false and ReactiveFunnel exposes ProactiveIdle().
	t.Setenv("ADK_COMPUTER_USE_PROACTIVE_IDLE", "")
	if ProactiveIdleEnabled() {
		t.Fatal("expected ProactiveIdleEnabled() default false")
	}
	fnl := NewReactiveFunnel(nil, nil, nil)
	if fnl.ProactiveIdle() {
		t.Fatal("expected default ReactiveFunnel.ProactiveIdle() == false")
	}
	fnl.Close()
	on := true
	fnlOn := NewReactiveFunnel(nil, &FunnelConfig{ProactiveIdle: &on}, nil)
	if !fnlOn.ProactiveIdle() {
		t.Fatal("expected overridden ReactiveFunnel.ProactiveIdle() == true")
	}
	fnlOn.Close()
}

func TestRunJSResponseOmitsOwnCode(t *testing.T) {
	t.Parallel()
	res := jscanvas.BlockResult{
		OK:              true,
		Status:          jscanvas.StatusDone,
		ActionsExecuted: 2,
		VisualChanged:   true,
		ElapsedMs:       42,
		ActionTraces: []jscanvas.ActionTrace{
			{Seq: 1, Op: "click", Target: "(100,200)", OK: true, Status: "ok"},
		},
	}

	out, mutated, gated := formatJSBlockToolResponse(res, "")
	if !mutated || gated {
		t.Fatalf("got mutated=%v gated=%v, want true/false", mutated, gated)
	}
	if _, has := out["canvas_doc"]; has {
		t.Fatalf("response must NOT contain canvas_doc: %+v", out)
	}
	if _, has := out["canvas"]; has {
		t.Fatalf("response must omit canvas when nothing changed externally: %+v", out)
	}
	if _, has := out["calls"]; has {
		t.Fatalf("response must omit calls on clean OK block: %+v", out)
	}

	// External canvas delta is included and capped at <=160 bytes on a valid UTF-8 boundary.
	longDelta := "[x] #a2 (auto); " + strings.Repeat("é", 120)
	outDelta, _, _ := formatJSBlockToolResponse(res, longDelta)
	gotDelta, ok := outDelta["canvas"].(string)
	if !ok || gotDelta == "" {
		t.Fatalf("expected compact canvas delta, got %+v", outDelta)
	}
	if len(gotDelta) > 160 || !utf8.ValidString(gotDelta) {
		t.Fatalf("canvas delta len=%d validUTF8=%v, want <=160 valid UTF-8", len(gotDelta), utf8.ValidString(gotDelta))
	}

	// Repeated no-effect blocked status is NOT a safety gate, and failed/blocked emits calls.
	noEff := jscanvas.BlockResult{
		OK:      false,
		Blocked: true,
		Status:  jscanvas.StatusBlocked,
		Error:   "repeated no-effect click on same target",
		ActionTraces: []jscanvas.ActionTrace{
			{Seq: 1, Op: "click", Target: "(100,200)", OK: false, Status: "blocked", Error: "repeated no-effect"},
		},
	}
	outNoEff, _, gatedNoEff := formatJSBlockToolResponse(noEff, "")
	if gatedNoEff {
		t.Fatal("repeated no-effect must not be classified as safety gate")
	}
	if _, hasCalls := outNoEff["calls"]; !hasCalls {
		t.Fatalf("failed/blocked response must include calls: %+v", outNoEff)
	}

	// AskUser and Infeasible must NEVER set gated=true.
	askRes := jscanvas.BlockResult{OK: true, Status: jscanvas.StatusDone, AskUser: true, AskQuestion: "Confirm?"}
	if _, _, g := formatJSBlockToolResponse(askRes, ""); g {
		t.Fatal("AskUser must not set gated=true")
	}
	infRes := jscanvas.BlockResult{
		OK:               true,
		Status:           jscanvas.StatusDone,
		Infeasible:       true,
		InfeasibleReason: "Missing file",
	}
	if _, _, g := formatJSBlockToolResponse(infRes, ""); g {
		t.Fatal("Infeasible must not set gated=true")
	}

	// Genuine awaiting_user sets gated=true.
	gateRes := jscanvas.BlockResult{
		OK:               false,
		Blocked:          true,
		Status:           jscanvas.StatusAwaitingUser,
		AwaitingActionID: "act-1",
	}
	if _, _, g := formatJSBlockToolResponse(gateRes, ""); !g {
		t.Fatal("StatusAwaitingUser must set gated=true")
	}
}

type jsTestBridge struct {
	mu      sync.Mutex
	cmds    []protocol.ActionCommand
	desktop *desktop.State
	mb      *FrameMailbox
	nextFID int64
	t       *testing.T
}

func (b *jsTestBridge) SendAction(_ context.Context, cmd protocol.ActionCommand) (actions.ActionAck, error) {
	b.mu.Lock()
	b.cmds = append(b.cmds, cmd)
	b.nextFID++
	fid := b.nextFID
	b.mu.Unlock()
	if b.mb != nil && b.t != nil {
		_, _ = b.mb.Update(fid, 320, 200, makeTestJPEG(b.t, 320, 200, int(fid)))
	}
	return actions.ActionAck{OK: true}, nil
}

func (b *jsTestBridge) SendPreMove(_ context.Context, _, _ int, _ protocol.ActionSpeed) error {
	return nil
}
func (b *jsTestBridge) CancelAction(_ context.Context, _ string) error { return nil }
func (b *jsTestBridge) CaptureFreshCropDHash(_ context.Context, _, _ int) (string, error) {
	return "", nil
}
func (b *jsTestBridge) RequestFrame(_ context.Context) error { return nil }
func (b *jsTestBridge) IsConnected() bool                    { return true }
func (b *jsTestBridge) Commands() []protocol.ActionCommand {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]protocol.ActionCommand, len(b.cmds))
	copy(out, b.cmds)
	return out
}

func TestPlannerLoopRunJSSayAskInfeasibleRefusalGuardAndPreAction(t *testing.T) {
	t.Parallel()

	newEnv := func(t *testing.T) (*Planner, *jsTestBridge, *overlays.Store, *atomic.Int32) {
		t.Helper()
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 320, 200, makeTestJPEG(t, 320, 200, 1))
		st := desktop.NewState(nil)
		bridge := &jsTestBridge{desktop: st, mb: mb, nextFID: 1, t: t}
		exec := actions.NewExecutor(actions.Config{
			Bridge:       bridge,
			Desktop:      st,
			Safety:       safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
			DedupeWindow: time.Nanosecond,
		})
		ov := overlays.NewStore()
		var ovChanges atomic.Int32
		r := NewPlanner(Config{
			Mailbox:          mb,
			Executor:         exec,
			Desktop:          st,
			HostBridge:       bridge,
			Overlays:         ov,
			SessionContext:   NewSessionContext(),
			OnOverlayChanged: func() { ovChanges.Add(1) },
		})
		r.skipSettleDelayInTest = true
		r.disableStartComplex = true
		t.Cleanup(func() { r.CloseJSCanvas() })
		return r, bridge, ov, &ovChanges
	}

	t.Run("say_and_done_no_duplicate_banner", func(t *testing.T) {
		t.Parallel()
		r, _, ov, ovChanges := newEnv(t)
		r.generateFn = func(_ context.Context, _ string, _ []*genai.Content, cfg *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			names := toolNamesFromGenAI(cfg.Tools)
			if !names["run_js"] || names["act_batch"] {
				t.Fatalf("expected JS-only tools, got %v", names)
			}
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{
					{FunctionCall: &genai.FunctionCall{
						Name: "run_js",
						Args: map[string]any{
							"code": `await say("Done"); done();`,
						},
					}},
				}}}},
			}, nil
		}

		res, err := r.RunTurnWithOptions(context.Background(), "Finish up", TurnOptions{})
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if res.Text != "Done" || !res.CompletedNormally || res.StoppedForGate {
			t.Fatalf("unexpected TurnResult: %+v", res)
		}
		if got := ovChanges.Load(); got != 1 {
			t.Fatalf("expected OnOverlayChanged called once by OnSay (no duplicate banner), got %d", got)
		}
		if snap := ov.Snapshot(); snap.Banner == nil || snap.Banner.Text != "Done" {
			t.Fatalf("expected banner 'Done', got %+v", snap.Banner)
		}
	})

	t.Run("ask_commits_store_and_preserves_completed_normally", func(t *testing.T) {
		t.Parallel()
		r, _, _, _ := newEnv(t)
		r.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{
					{FunctionCall: &genai.FunctionCall{
						Name: "run_js",
						Args: map[string]any{
							"code": `store("k", "v"); await ask("Confirm?");`,
						},
					}},
				}}}},
			}, nil
		}

		res, err := r.RunTurnWithOptions(context.Background(), "Submit order", TurnOptions{EpisodeID: "ep-ask"})
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if !res.AskUser || res.StoppedForGate || !res.CompletedNormally || res.Text != "Confirm?" {
			t.Fatalf("unexpected AskUser TurnResult: %+v", res)
		}
		if snap := r.JSCanvas().StoreSnapshot(); snap["k"] != "v" {
			t.Fatalf("expected store('k','v') committed on ask(), got %+v", snap)
		}

		// Same EpisodeID injects [LIVING FAST CANVAS (UNTRUSTED PRIOR STATE)] as last text part on Turn 0.
		var sawCanvasLast bool
		r.generateFn = func(_ context.Context, _ string, contents []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			parts := contents[0].Parts
			last := parts[len(parts)-1]
			if last != nil && strings.HasPrefix(last.Text, "[LIVING FAST CANVAS (UNTRUSTED PRIOR STATE)]:\n") {
				sawCanvasLast = true
			}
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{
					genai.NewPartFromText("Continued."),
				}}}},
			}, nil
		}
		if _, err := r.RunTurnWithOptions(
			context.Background(),
			"Yes go ahead",
			TurnOptions{EpisodeID: "ep-ask"},
		); err != nil {
			t.Fatalf("turn 2: %v", err)
		}
		if !sawCanvasLast {
			t.Fatal("expected [LIVING FAST CANVAS (UNTRUSTED PRIOR STATE)] as last Turn 0 part")
		}

		// New EpisodeID resets Canvas store cleanly.
		r.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{
					genai.NewPartFromText("New ep."),
				}}}},
			}, nil
		}
		if _, err := r.RunTurnWithOptions(
			context.Background(),
			"Fresh task",
			TurnOptions{EpisodeID: "ep-new"},
		); err != nil {
			t.Fatalf("turn 3: %v", err)
		}
		if snap := r.JSCanvas().StoreSnapshot(); len(snap) != 0 {
			t.Fatalf("expected Canvas store wiped on new EpisodeID, got %+v", snap)
		}
	})

	t.Run("infeasible_blank_screen_vetoed_then_legitimate_accepted", func(t *testing.T) {
		t.Parallel()
		r, _, _, _ := newEnv(t)
		step := 0
		var sawVerifyRequired bool
		r.generateFn = func(_ context.Context, _ string, contents []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			step++
			if step == 1 {
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{
						{FunctionCall: &genai.FunctionCall{
							Name: "run_js",
							Args: map[string]any{"code": `await infeasible("Screen is blank");`},
						}},
					}}}},
				}, nil
			}
			for _, c := range contents {
				for _, p := range c.Parts {
					if p != nil && p.FunctionResponse != nil {
						if vr, _ := p.FunctionResponse.Response["verify_required"].(bool); vr {
							sawVerifyRequired = true
						}
					}
				}
			}
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{
					{FunctionCall: &genai.FunctionCall{
						Name: "run_js",
						Args: map[string]any{"code": `await infeasible("Password-protected file");`},
					}},
				}}}},
			}, nil
		}

		res, err := r.RunTurnWithOptions(context.Background(), "Open report.pdf", TurnOptions{})
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if !sawVerifyRequired {
			t.Fatal("expected blank-screen infeasible() to be vetoed with verify_required=true")
		}
		if !res.Infeasible || res.StoppedForGate || !res.CompletedNormally || res.Text != "Password-protected file" {
			t.Fatalf("unexpected legitimate Infeasible TurnResult: %+v", res)
		}
	})

	t.Run("pre_action_blocks_cmd_q_and_returns_calls_in_response", func(t *testing.T) {
		t.Parallel()
		r, bridge, _, _ := newEnv(t)
		step := 0
		var sawCalls bool
		var sawBlockedErr bool
		r.generateFn = func(_ context.Context, _ string, contents []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			step++
			if step == 1 {
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{
						{FunctionCall: &genai.FunctionCall{
							Name: "run_js",
							Args: map[string]any{"code": `await hotkey("cmd", "q");`},
						}},
					}}}},
				}, nil
			}
			for _, c := range contents {
				for _, p := range c.Parts {
					if p != nil && p.FunctionResponse != nil && p.FunctionResponse.Name == "run_js" {
						if _, ok := p.FunctionResponse.Response["calls"]; ok {
							sawCalls = true
						}
						if errStr, _ := p.FunctionResponse.Response["error"].(string); strings.Contains(
							strings.ToLower(errStr),
							"cmd+q",
						) {
							sawBlockedErr = true
						}
					}
				}
			}
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{
					genai.NewPartFromText("Stopped safely."),
				}}}},
			}, nil
		}

		if _, err := r.RunTurnWithOptions(context.Background(), "Close the modal", TurnOptions{}); err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if len(bridge.Commands()) != 0 {
			t.Fatalf("expected PreAction to block Cmd+Q with 0 bridge commands, got %+v", bridge.Commands())
		}
		if !sawCalls || !sawBlockedErr {
			t.Fatalf(
				"expected failing run_js FunctionResponse to carry calls and Cmd+Q block error (sawCalls=%v sawBlockedErr=%v)",
				sawCalls,
				sawBlockedErr,
			)
		}
	})

	t.Run("point_only_allows_draw_say_and_blocks_click", func(t *testing.T) {
		t.Parallel()
		r, bridge, ov, _ := newEnv(t)
		step := 0
		var sawPointOnlyErr bool
		r.generateFn = func(_ context.Context, _ string, contents []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			step++
			if step == 1 {
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{
						{FunctionCall: &genai.FunctionCall{
							Name: "run_js",
							Args: map[string]any{
								"code": `await draw({ kind: "circle", x: 500, y: 500, w: 60, h: 60 }); await click(500, 500);`,
							},
						}},
					}}}},
				}, nil
			}
			for _, c := range contents {
				for _, p := range c.Parts {
					if p != nil && p.FunctionResponse != nil {
						if errStr, _ := p.FunctionResponse.Response["error"].(string); strings.Contains(
							errStr,
							"point_only_turn",
						) {
							sawPointOnlyErr = true
						}
					}
				}
			}
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{
					{FunctionCall: &genai.FunctionCall{
						Name: "run_js",
						Args: map[string]any{"code": `await say("It is right here."); done();`},
					}},
				}}}},
			}, nil
		}

		res, err := r.RunTurnWithOptions(context.Background(), "Point to the button", TurnOptions{PointOnly: true})
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if !sawPointOnlyErr {
			t.Fatal("expected click() inside pointOnly run_js to return point_only_turn")
		}
		if len(bridge.Commands()) != 0 {
			t.Fatalf("pointOnly must execute 0 OS commands, got %+v", bridge.Commands())
		}
		if len(ov.Snapshot().Annotations) != 1 || res.Text != "It is right here." {
			t.Fatalf(
				"expected draw() annotation + say() reply, got anns=%d text=%q",
				len(ov.Snapshot().Annotations),
				res.Text,
			)
		}
	})

	t.Run("coord_click_versioned_control_mismatch_blocked_in_pre_action", func(t *testing.T) {
		t.Parallel()
		r, bridge, _, _ := newEnv(t)
		r.cfg.SessionContext.UpdateAXControls(`[#1 button "TLS 1.2" (420,310)] | [#2 button "TLS 1.3" (420,380)]`, "")
		step := 0
		var sawMismatchErr bool
		r.generateFn = func(_ context.Context, _ string, contents []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			step++
			if step == 1 {
				// Click coordinates near "TLS 1.2" (within 22u) while goal asks for TLS 1.3.
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{
						{FunctionCall: &genai.FunctionCall{
							Name: "run_js",
							Args: map[string]any{"code": `await click(425, 315);`},
						}},
					}}}},
				}, nil
			}
			for _, c := range contents {
				for _, p := range c.Parts {
					if p != nil && p.FunctionResponse != nil && p.FunctionResponse.Name == "run_js" {
						if errStr, _ := p.FunctionResponse.Response["error"].(string); strings.Contains(
							errStr,
							"TLS 1.2",
						) &&
							strings.Contains(errStr, "TLS 1.3") {
							sawMismatchErr = true
						}
					}
				}
			}
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{
					genai.NewPartFromText("Corrected target."),
				}}}},
			}, nil
		}

		if _, err := r.RunTurnWithOptions(
			context.Background(),
			"Switch protocol to TLS 1.3",
			TurnOptions{},
		); err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if len(bridge.Commands()) != 0 {
			t.Fatalf(
				"expected PreAction coordinate lookup to block versioned mismatch with 0 commands, got %+v",
				bridge.Commands(),
			)
		}
		if !sawMismatchErr {
			t.Fatal("expected versioned control mismatch error in run_js FunctionResponse")
		}
	})

	t.Run("turn0_does_not_eagerly_allocate_jscanvas", func(t *testing.T) {
		t.Parallel()
		r, _, _, _ := newEnv(t)
		var canvasNilOnTurn0 bool
		r.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			r.jsCanvasMu.Lock()
			canvasNilOnTurn0 = r.jsCanvas == nil
			r.jsCanvasMu.Unlock()
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{
					genai.NewPartFromText("Done."),
				}}}},
			}, nil
		}
		if _, err := r.RunTurnWithOptions(
			context.Background(),
			"What time is it?",
			TurnOptions{QuestionOnly: true},
		); err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if !canvasNilOnTurn0 {
			t.Fatal("expected Turn 0 not to eagerly allocate r.jsCanvas when none exists")
		}
	})
}

func TestTryDecisionsUncommentStageHexCriteriaNoulAndPrivacy(t *testing.T) {
	t.Parallel()

	type capturedReq struct {
		Questions map[string]map[string]any `json:"questions"`
	}
	var (
		mu             sync.Mutex
		reqCount       int
		lastReq        capturedReq
		nextAnswers    map[string]any
		serverStatusOK = true
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Questions map[string]map[string]any `json:"questions"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		reqCount++
		lastReq = capturedReq{Questions: body.Questions}
		ans := nextAnswers
		ok := serverStatusOK
		mu.Unlock()
		if !ok {
			http.Error(w, "err", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"answers": ans})
	}))
	defer srv.Close()

	decClient := decisions.NewClient(decisions.Config{
		Endpoint:   srv.URL,
		APIKey:     "test-key",
		HTTPClient: srv.Client(),
	})
	mb := NewFrameMailbox()
	_, _ = mb.Update(10, 320, 200, makeTestJPEG(t, 320, 200, 1))
	st := desktop.NewState(nil)
	bridge := &jsTestBridge{desktop: st, mb: mb, nextFID: 10, t: t}
	exec := actions.NewExecutor(actions.Config{
		Bridge:       bridge,
		Desktop:      st,
		Safety:       safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
		DedupeWindow: time.Nanosecond,
	})
	sc := NewSessionContext()
	r := NewPlanner(Config{
		Mailbox:         mb,
		Executor:        exec,
		Desktop:         st,
		HostBridge:      bridge,
		DecisionsClient: decClient,
		SessionContext:  sc,
	})
	t.Cleanup(func() { r.CloseJSCanvas() })

	// Author a Canvas plan with 2 open checklist items, 2 [risk=low] stages, and 1 [risk=commit] stage.
	ctx := context.Background()
	seedRes, err := r.JSCanvas().RunOneShot(ctx, jscanvas.BlockSpec{
		Producer: jscanvas.ProducerPlanner,
		Goal:     "Export Q3 totals",
		Code: `
// PLAN: Export Q3 totals
// [ ] paste totals
// [ ] save draft
// @stage:dismiss_modal [risk=low] when: continue modal open | NOT when: modal closed
// await click(120, 240);
// @stage:retry_503 [risk=low] when: 503 banner shown | NOT when: saved shown
// await click(300, 400);
// @stage:send_email [risk=commit] when: ready to send
// await click(900, 900);
log("seeded");
`,
	})
	if err != nil || !seedRes.OK {
		t.Fatalf("seed block failed: err=%v res=%+v", err, seedRes)
	}

	manifest := r.JSCanvas().DecisionManifest()
	if len(manifest.Runs) != 2 || manifest.Item.ID == "" {
		t.Fatalf("expected 2 low-risk runs (commit excluded) + 1 tickable item, got %+v", manifest)
	}
	firstSlot := manifest.Runs[0].ID
	secondSlot := manifest.Runs[1].ID

	// 1. Fail closed when target_slot omits probability map (missing probs -> no op).
	mu.Lock()
	nextAnswers = map[string]any{
		"is_risky":     map[string]any{"noul": 0.05},
		"slot_applies": map[string]any{"noul": 0.95},
		"target_slot":  map[string]any{"choice": firstSlot},
		"item_done":    map[string]any{"noul": 0.20},
	}
	mu.Unlock()
	if _, fired := r.TryDecisionsUncommentStage(ctx, "Export Q3 totals", makeTestJPEG(t, 320, 200, 1)); fired {
		t.Fatal("expected missing probability map on target_slot to fail closed")
	}

	// Verify request schema: criteria (NOT options), 2-char hex keys with "", no "none", no commit stage.
	mu.Lock()
	gotQ := lastReq.Questions
	mu.Unlock()
	tsQ, ok := gotQ["target_slot"]
	if !ok {
		t.Fatalf("expected target_slot question for 2 stages, got %+v", gotQ)
	}
	if _, hasOpts := tsQ["options"]; hasOpts {
		t.Fatalf("target_slot must use criteria, NOT options: %+v", tsQ)
	}
	crit, _ := tsQ["criteria"].(map[string]any)
	if len(crit) != 2 || crit[firstSlot] != "" || crit[secondSlot] != "" {
		t.Fatalf("expected 2 hex slot criteria with empty descriptions, got %+v", crit)
	}
	if _, hasNone := crit["none"]; hasNone {
		t.Fatalf("target_slot criteria must NOT include 'none': %+v", crit)
	}

	// 2. Unchanged screen (same FrameID=10 and same manifest after no-op tick) -> ZERO Decisions calls!
	mu.Lock()
	beforeUnchanged := reqCount
	mu.Unlock()
	if _, fired := r.TryDecisionsUncommentStage(ctx, "Export Q3 totals", makeTestJPEG(t, 320, 200, 1)); fired {
		t.Fatal("expected unchanged screen to skip")
	}
	mu.Lock()
	afterUnchanged := reqCount
	mu.Unlock()
	if afterUnchanged != beforeUnchanged {
		t.Fatalf("expected 0 Decisions calls on unchanged FrameID, got +%d", afterUnchanged-beforeUnchanged)
	}

	// 3. Advance frame to 11; fail closed when slot_applies < 0.80.
	_, _ = mb.Update(11, 320, 200, makeTestJPEG(t, 320, 200, 2))
	mu.Lock()
	nextAnswers = map[string]any{
		"is_risky":     map[string]any{"noul": 0.05},
		"slot_applies": map[string]any{"noul": 0.65},
		"target_slot": map[string]any{
			"choice":        firstSlot,
			"probabilities": map[string]float64{firstSlot: 0.95, secondSlot: 0.05},
		},
		"item_done": map[string]any{"noul": 0.10},
	}
	mu.Unlock()
	if _, fired := r.TryDecisionsUncommentStage(ctx, "Export Q3 totals", makeTestJPEG(t, 320, 200, 2)); fired {
		t.Fatal("expected slot_applies < 0.80 to fail closed")
	}

	// 4. Advance frame to 12; PrivacyPaused skips with ZERO Decisions calls.
	_, _ = mb.Update(12, 320, 200, makeTestJPEG(t, 320, 200, 3))
	sc.UpdateUserActivity(false, false, true, false) // SecureInput = true
	mu.Lock()
	beforePriv := reqCount
	mu.Unlock()
	if _, fired := r.TryDecisionsUncommentStage(ctx, "Export Q3 totals", makeTestJPEG(t, 320, 200, 3)); fired {
		t.Fatal("expected PrivacyPaused to skip TryDecisionsUncommentStage")
	}
	mu.Lock()
	afterPriv := reqCount
	mu.Unlock()
	if afterPriv != beforePriv {
		t.Fatalf("expected 0 Decisions calls while PrivacyPaused, got +%d", afterPriv-beforePriv)
	}
	sc.UpdateUserActivity(false, false, false, false)

	// SecureInput cancels/pauses without wiping standing Canvas plan, items, or stages.
	manifest = r.JSCanvas().DecisionManifest()
	if len(manifest.Runs) != 2 || manifest.Item.ID == "" {
		t.Fatalf("expected standing Canvas manifest preserved across SecureInput, got %+v", manifest)
	}
	firstSlot = manifest.Runs[0].ID
	secondSlot = manifest.Runs[1].ID
	_, _ = mb.Update(13, 320, 200, makeTestJPEG(t, 320, 200, 4))

	// 5. Compound tick: executes chosen [risk=low] stage AND ticks checklist item in 1 call!
	mu.Lock()
	nextAnswers = map[string]any{
		"is_risky":     map[string]any{"noul": 0.05},
		"slot_applies": map[string]any{"noul": 0.94},
		"target_slot": map[string]any{
			"choice":        firstSlot,
			"probabilities": map[string]float64{firstSlot: 0.92, secondSlot: 0.08},
		},
		"item_done": map[string]any{"noul": 0.95},
	}
	mu.Unlock()
	pick, fired := r.TryDecisionsUncommentStage(ctx, "Export Q3 totals", makeTestJPEG(t, 320, 200, 4))
	if !fired || !pick.Executed || !pick.Result.OK {
		t.Fatalf("expected compound stage run + tick to fire cleanly, got fired=%v pick=%+v", fired, pick)
	}
	if pick.SlotID != firstSlot || pick.CheckedItem != manifest.Item.ID {
		t.Fatalf("expected SlotID=%q CheckedItem=%q, got %+v", firstSlot, manifest.Item.ID, pick)
	}
	if len(bridge.Commands()) != 1 || bridge.Commands()[0].Kind != protocol.ActionClick {
		t.Fatalf("expected 1 click command from stage execution, got %+v", bridge.Commands())
	}
	afterManifest := r.JSCanvas().DecisionManifest()
	if afterManifest.Item.ID != "" {
		t.Fatalf("expected only 1 open item remaining (non-tickable last item), got %+v", afterManifest)
	}
	if len(afterManifest.Runs) != 1 || afterManifest.Runs[0].ID != secondSlot {
		t.Fatalf("expected only second slot remaining, got %+v", afterManifest.Runs)
	}

	// 6. Single remaining stage omits target_slot (no invalid 1-option choice) and fires directly.
	_, _ = mb.Update(15, 320, 200, makeTestJPEG(t, 320, 200, 5))
	mu.Lock()
	nextAnswers = map[string]any{
		"is_risky":     map[string]any{"noul": 0.05},
		"slot_applies": map[string]any{"noul": 0.91},
	}
	mu.Unlock()
	pick2, fired2 := r.TryDecisionsUncommentStage(ctx, "Export Q3 totals", makeTestJPEG(t, 320, 200, 5))
	if !fired2 || !pick2.Executed || pick2.SlotID != secondSlot {
		t.Fatalf(
			"expected single remaining stage %q to fire without target_slot, got fired=%v pick=%+v",
			secondSlot,
			fired2,
			pick2,
		)
	}
	mu.Lock()
	singleQ := lastReq.Questions
	mu.Unlock()
	if _, hasTargetSlot := singleQ["target_slot"]; hasTargetSlot {
		t.Fatalf("single-stage tick must NOT send 1-option target_slot question: %+v", singleQ)
	}
}

func TestDecisionHandsPrecomputedCanvasOpClickValidatesDOMHashAndConfidence(t *testing.T) {
	t.Parallel()
	var decCalls atomic.Int32
	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		decCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"answers": map[string]any{
				"action_kind": map[string]any{
					"choice":        "escalate_helium",
					"confidence":    0.90,
					"probabilities": map[string]float64{"escalate_helium": 0.90},
				},
				"is_risky": map[string]any{"noul": 0.01},
			},
		})
	}))
	defer decSrv.Close()

	mb := NewFrameMailbox()
	_, _ = mb.Update(1, 320, 200, makeTestJPEG(t, 320, 200, 1))
	st := desktop.NewState(nil)
	bridge := &jsTestBridge{desktop: st, mb: mb, nextFID: 1, t: t}
	exec := actions.NewExecutor(actions.Config{
		Bridge:       bridge,
		Desktop:      st,
		Safety:       safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
		DedupeWindow: time.Nanosecond,
	})
	rawAX := `[#1 button "FreshBtn" (600,400)]`
	r := NewPlanner(Config{
		Mailbox:                    mb,
		Executor:                   exec,
		Desktop:                    st,
		HostBridge:                 bridge,
		SessionContext:             NewSessionContext(),
		DecisionsClient:            decisions.NewClient(decisions.Config{APIKey: "k", Endpoint: decSrv.URL}),
		DecisionAXControlsProvider: func() string { return rawAX },
	})
	r.skipSettleDelayInTest = true
	t.Cleanup(func() { r.CloseJSCanvas() })

	epoch := r.JSCanvas().DecisionManifest().Epoch
	ctx := context.Background()

	// 1. Stale PrecomputedDOMHash MUST NOT fire precomputed click coords (111, 222).
	_, _ = r.runDecisionHandsTurn(StepRunRequest{
		Ctx:   ctx,
		Clean: "click FreshBtn",
		Options: TurnOptions{
			PrecomputedDOMHash: "ax:stale-old-hash",
			PrecomputedDecision: &clickdriver.ClickPrediction{
				Action:      "click",
				X:           111,
				Y:           222,
				PickedLabel: "StaleBtn",
				Confidence:  0.95,
			},
			CanvasOp: &jscanvas.DecisionCanvasOp{
				Epoch:   epoch,
				FrameID: 1,
				Do:      jscanvas.OpClick,
				X:       111,
				Y:       222,
				Label:   "StaleBtn",
			},
		},
	})
	if got := len(bridge.Commands()); got != 0 {
		t.Fatalf("expected 0 clicks on stale PrecomputedDOMHash, got %+v", bridge.Commands())
	}
	if decCalls.Load() == 0 {
		t.Fatal("expected re-prediction after stale PrecomputedDOMHash")
	}

	// 2. Low confidence (< decisionHandsMinConf) MUST NOT fire precomputed click coords
	//    even with matching DOMHash, and MUST hand off directly without a duplicate Decisions call.
	matchingHash := axSnapshotHash("", rawAX)
	beforeCalls := decCalls.Load()
	_, lowConfErr := r.runDecisionHandsTurn(StepRunRequest{
		Ctx:   ctx,
		Clean: "click FreshBtn",
		Options: TurnOptions{
			PrecomputedDOMHash: matchingHash,
			PrecomputedDecision: &clickdriver.ClickPrediction{
				Action:      "click",
				X:           600,
				Y:           400,
				PickedLabel: "FreshBtn",
				Confidence:  0.30,
			},
			CanvasOp: &jscanvas.DecisionCanvasOp{
				Epoch:   epoch,
				FrameID: 1,
				Do:      jscanvas.OpClick,
				X:       600,
				Y:       400,
				Label:   "FreshBtn",
			},
		},
	})
	if got := len(bridge.Commands()); got != 0 {
		t.Fatalf("expected 0 clicks on low-confidence CanvasOp, got %+v", bridge.Commands())
	}
	if decCalls.Load() != beforeCalls {
		t.Fatalf(
			"expected 0 duplicate Decisions calls on low-confidence CanvasOp with matching DOMHash, got %d -> %d",
			beforeCalls,
			decCalls.Load(),
		)
	}
	var lowConfHO *liveActorHandoffError
	if !errors.As(lowConfErr, &lowConfHO) || lowConfHO.Reason != "low_confidence" {
		t.Fatalf("low-confidence same-DOMHash err = %v, want liveActorHandoffError(reason=low_confidence)", lowConfErr)
	}

	// 3. Low-confidence run_slot (< 0.80 §5 gate) MUST be rejected on BOTH CanvasOp and PrecomputedDecision paths.
	if seedRes, err := r.JSCanvas().RunOneShot(ctx, jscanvas.BlockSpec{
		Producer: jscanvas.ProducerPlanner,
		Code: `
// PLAN: Run gated stages
// @stage:low_conf_stage [risk=low] when: banner visible
// await click(333, 444);
return true;
`,
	}); err != nil || !seedRes.OK {
		t.Fatalf("seed stage failed: err=%v res=%+v", err, seedRes)
	}
	stageMan := r.JSCanvas().DecisionManifest()
	if len(stageMan.Runs) != 1 {
		t.Fatalf("expected 1 runnable stage, got %+v", stageMan)
	}
	slotRef := stageMan.Runs[0]

	_, _ = r.runDecisionHandsTurn(StepRunRequest{
		Ctx:   ctx,
		Clean: "run stage",
		Options: TurnOptions{
			PrecomputedDecision: &clickdriver.ClickPrediction{
				Action:     "run_slot",
				PickedSlot: slotRef.ID,
				Confidence: 0.75,
				RiskyProb:  0.02,
			},
			CanvasOp: &jscanvas.DecisionCanvasOp{
				Epoch:   stageMan.Epoch,
				FrameID: 1,
				Do:      jscanvas.OpRun,
				Slot:    slotRef,
				Label:   slotRef.ID,
			},
		},
	})
	if got := len(bridge.Commands()); got != 0 {
		t.Fatalf("expected 0 actions on CanvasOp OpRun below 0.80 gate, got %+v", bridge.Commands())
	}
	// PrecomputedDecision-only path (CanvasOp == nil) must also reject run_slot < 0.80.
	_, _ = r.runDecisionHandsTurn(StepRunRequest{
		Ctx:   ctx,
		Clean: "run stage",
		Options: TurnOptions{
			PrecomputedDecision: &clickdriver.ClickPrediction{
				Action:     "run_slot",
				PickedSlot: slotRef.ID,
				Confidence: 0.79,
				RiskyProb:  0.02,
			},
		},
	})
	if got := len(bridge.Commands()); got != 0 {
		t.Fatalf("expected 0 actions on PrecomputedDecision run_slot below 0.80 gate, got %+v", bridge.Commands())
	}
	// Precomputed scroll below 0.72 must also be skipped.
	_, _ = r.runDecisionHandsTurn(StepRunRequest{
		Ctx:   ctx,
		Clean: "scroll down",
		Options: TurnOptions{
			PrecomputedDecision: &clickdriver.ClickPrediction{
				Action:     "scroll_down",
				Confidence: 0.65,
				RiskyProb:  0.01,
			},
			CanvasOp: &jscanvas.DecisionCanvasOp{
				Epoch:   stageMan.Epoch,
				FrameID: 1,
				Do:      jscanvas.OpScroll,
				DY:      420,
				Label:   "scroll_down",
			},
		},
	})
	if got := len(bridge.Commands()); got != 0 {
		t.Fatalf("expected 0 actions on CanvasOp OpScroll below 0.72 gate, got %+v", bridge.Commands())
	}
}

func TestTryProactiveCanvasTickFiltersIgnoresAndAutoIgnoresDeadClick(t *testing.T) {
	t.Parallel()
	var (
		mu       sync.Mutex
		seenBody string
	)
	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		seenBody = string(body)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"answers": map[string]any{
				"is_risky":      map[string]any{"noul": 0.02},
				"click_applies": map[string]any{"noul": 0.92},
			},
		})
	}))
	defer decSrv.Close()

	mb := NewFrameMailbox()
	staticJPEG := makeTestJPEG(t, 320, 200, 1)
	_, _ = mb.Update(1, 320, 200, staticJPEG)
	st := desktop.NewState(nil)
	// Bridge returns identical pre/post pHash -> VisualChange = false (dead click!).
	bridge := &deadClickBridge{mb: mb, staticJPEG: staticJPEG, nextFID: 1}
	exec := actions.NewExecutor(actions.Config{
		Bridge:       bridge,
		Desktop:      st,
		Safety:       safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
		DedupeWindow: time.Nanosecond,
		FrameSnapshot: func() actions.FrameInfo {
			f := mb.Latest()
			return actions.FrameInfo{FrameID: f.FrameID, Width: f.Width, Height: f.Height, JPEG: f.JPEG}
		},
		PostActionRetryDelay: time.Millisecond,
	})
	r := NewPlanner(Config{
		Mailbox:         mb,
		Executor:        exec,
		Desktop:         st,
		HostBridge:      bridge,
		SessionContext:  NewSessionContext(),
		DecisionsClient: decisions.NewClient(decisions.Config{APIKey: "k", Endpoint: decSrv.URL}),
	})
	r.skipSettleDelayInTest = true
	t.Cleanup(func() { r.CloseJSCanvas() })

	ctx := context.Background()
	if res, err := r.JSCanvas().RunOneShot(ctx, jscanvas.BlockSpec{
		Producer: jscanvas.ProducerPlanner,
		Code:     "// PLAN: Keep playing turns\n// @ignore: \"Upgrade now\"\nreturn true;",
	}); err != nil || !res.OK {
		t.Fatalf("seed plan failed: err=%v res=%+v", err, res)
	}

	boxes := []clickdriver.Box{
		{ID: "b0", Label: "Upgrade now", Role: "button", X1: 880, Y1: 100, X2: 980, Y2: 140},
		{ID: "b1", Label: "Sidebar Promo", Role: "button", X1: 880, Y1: 200, X2: 980, Y2: 240},
	}
	pick, handled := r.TryProactiveCanvasTick(ctx, "Keep playing turns", staticJPEG, boxes)
	if !handled || !pick.Executed {
		t.Fatalf("expected proactive canvas tick click to execute, got handled=%v pick=%+v", handled, pick)
	}
	mu.Lock()
	body := seenBody
	mu.Unlock()
	if strings.Contains(body, "Upgrade now") {
		t.Fatalf("expected ignored obstacle 'Upgrade now' filtered out before EvaluateCanvasTick, got:\n%s", body)
	}
	if !strings.Contains(body, "Sidebar Promo") {
		t.Fatalf("expected non-ignored control 'Sidebar Promo' sent to EvaluateCanvasTick, got:\n%s", body)
	}

	// Dead click (VisualChanged=false, AXChanged=false) MUST auto-record OpIgnore for "Sidebar Promo"!
	ignores := r.JSCanvas().IgnoredObstacles()
	foundPromo := false
	for _, ig := range ignores {
		if ig == "Sidebar Promo" {
			foundPromo = true
		}
	}
	if !foundPromo {
		t.Fatalf("expected dead proactive click to auto-record OpIgnore('Sidebar Promo'), got ignores=%+v", ignores)
	}
}

type deadClickBridge struct {
	mu         sync.Mutex
	mb         *FrameMailbox
	staticJPEG []byte
	nextFID    int64
}

func (b *deadClickBridge) IsConnected() bool { return true }
func (b *deadClickBridge) SendPreMove(context.Context, int, int, protocol.ActionSpeed) error {
	return nil
}

func (b *deadClickBridge) SendAction(_ context.Context, _ protocol.ActionCommand) (actions.ActionAck, error) {
	b.mu.Lock()
	b.nextFID++
	fid := b.nextFID
	b.mu.Unlock()
	if b.mb != nil {
		_, _ = b.mb.Update(fid, 320, 200, b.staticJPEG)
	}
	return actions.ActionAck{OK: true, PrePHash: "0123456789abcdef", PostPHash: "0123456789abcdef"}, nil
}
func (b *deadClickBridge) CancelAction(context.Context, string) error { return nil }
func (b *deadClickBridge) CaptureFreshCropDHash(context.Context, int, int) (string, error) {
	return "", nil
}
func (b *deadClickBridge) RequestFrame(context.Context) error { return nil }

func TestTryProactiveCanvasTickAwaitingUserDoesNotAutoIgnore(t *testing.T) {
	t.Parallel()
	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"answers": map[string]any{
				"is_risky":      map[string]any{"noul": 0.02},
				"click_applies": map[string]any{"noul": 0.94},
			},
		})
	}))
	defer decSrv.Close()

	mb := NewFrameMailbox()
	staticJPEG := makeTestJPEG(t, 320, 200, 1)
	_, _ = mb.Update(1, 320, 200, staticJPEG)
	st := desktop.NewState(nil)
	bridge := &deadClickBridge{mb: mb, staticJPEG: staticJPEG, nextFID: 1}
	// Destructive dialog forces TierConfirmRequired -> StatusAwaitingUser (!res.OK).
	exec := actions.NewExecutor(actions.Config{
		Bridge:       bridge,
		Desktop:      st,
		Safety:       safety.NewEngine(safety.EngineConfig{ProbeEnabled: true}),
		DedupeWindow: time.Nanosecond,
		FrameSnapshot: func() actions.FrameInfo {
			f := mb.Latest()
			return actions.FrameInfo{
				FrameID:    f.FrameID,
				Width:      f.Width,
				Height:     f.Height,
				JPEG:       f.JPEG,
				DialogText: "Delete workspace? This cannot be undone.",
			}
		},
	})
	r := NewPlanner(Config{
		Mailbox:         mb,
		Executor:        exec,
		Desktop:         st,
		HostBridge:      bridge,
		SessionContext:  NewSessionContext(),
		DecisionsClient: decisions.NewClient(decisions.Config{APIKey: "k", Endpoint: decSrv.URL}),
	})
	r.skipSettleDelayInTest = true
	t.Cleanup(func() { r.CloseJSCanvas() })

	ctx := context.Background()
	if res, err := r.JSCanvas().RunOneShot(ctx, jscanvas.BlockSpec{
		Producer: jscanvas.ProducerPlanner,
		Code:     "// PLAN: Keep playing turns\nreturn true;",
	}); err != nil || !res.OK {
		t.Fatalf("seed plan failed: err=%v res=%+v", err, res)
	}

	boxes := []clickdriver.Box{
		{ID: "b0", Label: "Approve Action", Role: "button", X1: 400, Y1: 400, X2: 520, Y2: 440},
	}
	pick, handled := r.TryProactiveCanvasTick(ctx, "Keep playing turns", staticJPEG, boxes)
	if !handled || pick.Result.Status != jscanvas.StatusAwaitingUser {
		t.Fatalf("expected StatusAwaitingUser proactive click, got handled=%v status=%s", handled, pick.Result.Status)
	}
	if ignores := r.JSCanvas().IgnoredObstacles(); len(ignores) != 0 {
		t.Fatalf("safety-gated (StatusAwaitingUser) click must NEVER auto-ignore control, got ignores=%+v", ignores)
	}
}

// TestRunJSLiveVoiceAppendCancelDoesNotTriggerUserYield verifies that when a
// live_voice_append directive interrupts an in-flight run_js block (producing
// jscanvas.StatusCancelled), Planner marks status="interrupted_for_directive",
// does NOT trigger stoppedForYield ("Paused — you took control of the mouse."),
// and continues the turn with the original goal + appended directive.
func TestRunJSLiveVoiceAppendCancelDoesNotTriggerUserYield(t *testing.T) {
	t.Parallel()
	// Additive live_voice_append arriving mid-run_js must NOT tear an in-flight
	// multi-action drawing shape (press/drag/type) or trigger false user_yield:
	// all actions in step 1 complete, and step 2 absorbs the appended clause.
	mb := NewFrameMailbox()
	_, _ = mb.Update(1, 1280, 720, makeTestPatternJPEG(t, 160, 100, 1))
	var fseq atomic.Int64
	fseq.Store(1)

	var (
		plannerRef atomic.Pointer[Planner]
		appended   atomic.Bool
		clicks     atomic.Int32
	)
	bridge := &fakePlannerBridge{
		onSend: func(cmd protocol.ActionCommand) {
			if cmd.Kind == protocol.ActionClick {
				clicks.Add(1)
			}
			n := fseq.Add(1)
			_, _ = mb.Update(n, 1280, 720, makeTestPatternJPEG(t, 160, 100, 10+int(n%20)))
			if appended.CompareAndSwap(false, true) {
				if p := plannerRef.Load(); p != nil {
					p.AppendDirectiveWithGen("and make the second box green", false)
				}
			}
		},
	}
	exec := actions.NewExecutor(actions.Config{
		Bridge:       bridge,
		Safety:       safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		DedupeWindow: time.Nanosecond,
	})
	sc := NewSessionContext()
	r := NewPlanner(Config{
		Mailbox:        mb,
		Executor:       exec,
		HostBridge:     bridge,
		SessionContext: sc,
	})
	plannerRef.Store(r)
	r.disableStartComplex = true
	r.skipFastCleanAuditInTest = true
	r.skipSettleDelayInTest = true
	t.Cleanup(func() { r.CloseJSCanvas() })

	var (
		stepCalls             atomic.Int32
		sawOriginalPlusAppend atomic.Bool
	)
	r.generateFn = func(_ context.Context, _ string, contents []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
		s := stepCalls.Add(1)
		if s == 1 {
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
							Name: "run_js",
							Args: map[string]any{
								"code": `await click(200, 200); await click(400, 200);`,
							},
						}}},
					},
				}},
			}, nil
		}
		var allText strings.Builder
		for _, c := range contents {
			for _, p := range c.Parts {
				if p == nil {
					continue
				}
				if p.Text != "" {
					allText.WriteString(p.Text)
					allText.WriteByte('\n')
				}
			}
		}
		joined := allText.String()
		if strings.Contains(joined, "Draw two boxes") && strings.Contains(joined, "and make the second box green") {
			sawOriginalPlusAppend.Store(true)
		}
		return &genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{{
				Content: &genai.Content{
					Role: genai.RoleModel,
					Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
						Name: "run_js",
						Args: map[string]any{
							"code": `await click(450, 250); await say("Drew both boxes and made the second one green.");`,
							"done": true,
						},
					}}},
				},
			}},
		}, nil
	}

	res, err := r.RunTurnWithOptions(context.Background(), "Draw two boxes", TurnOptions{})
	if err != nil {
		t.Fatalf("RunTurnWithOptions: %v", err)
	}
	if strings.Contains(res.Text, "Paused") || strings.Contains(res.Text, "took control") {
		t.Fatalf("live_voice_append triggered false user_yield banner: %q", res.Text)
	}
	if got := clicks.Load(); got != 3 {
		t.Fatalf("expected step 1 to finish both actions (no mid-shape tear) + step 2 action = 3 clicks, got %d", got)
	}
	if stepCalls.Load() < 2 {
		t.Fatalf("expected turn to continue to step 2 after live_voice_append, got %d step calls", stepCalls.Load())
	}
	if !sawOriginalPlusAppend.Load() {
		t.Fatal("expected step 2 contents to preserve original goal + appended directive")
	}
	if !strings.Contains(res.Text, "second one green") {
		t.Fatalf("expected final spoken reply from step 2, got %q", res.Text)
	}
}

func TestRunJSRetractionInterruptReportsOKTrueAndNeverTriggersUserYield(t *testing.T) {
	t.Parallel()
	// When Shadow STT retracts a phantom directive mid-run_js, run_js yields
	// deterministically via BlockResult.InterruptedByDirective=true, reports
	// ok:true + status="interrupted_for_directive", never triggers false
	// user_yield, and never escalates mid-turn as a tool error.
	mb := NewFrameMailbox()
	_, _ = mb.Update(1, 1280, 720, makeTestPatternJPEG(t, 160, 100, 1))
	var fseq atomic.Int64
	fseq.Store(1)

	inbox := NewTurnInbox(true)
	var retractedOnce atomic.Bool
	var clicks atomic.Int32
	bridge := &fakePlannerBridge{
		onSend: func(cmd protocol.ActionCommand) {
			if cmd.Kind == protocol.ActionClick {
				clicks.Add(1)
			}
			n := fseq.Add(1)
			_, _ = mb.Update(n, 1280, 720, makeTestPatternJPEG(t, 160, 100, 10+int(n%20)))
			if retractedOnce.CompareAndSwap(false, true) {
				_, _ = inbox.RetractText("phantom background clause")
			}
		},
	}
	exec := actions.NewExecutor(actions.Config{
		Bridge:       bridge,
		Safety:       safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		DedupeWindow: time.Nanosecond,
	})
	r := NewPlanner(Config{
		Mailbox:        mb,
		Executor:       exec,
		HostBridge:     bridge,
		SessionContext: NewSessionContext(),
	})
	r.disableStartComplex = true
	r.skipFastCleanAuditInTest = true
	r.skipSettleDelayInTest = true
	t.Cleanup(func() { r.CloseJSCanvas() })

	var (
		stepCalls            atomic.Int32
		sawInterruptedStatus atomic.Bool
		sawOKTrue            atomic.Bool
		sawErrorField        atomic.Bool
	)
	r.generateFn = func(_ context.Context, _ string, contents []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
		s := stepCalls.Add(1)
		if s == 1 {
			// Include a JS try/catch around action 2 to prove sticky gateCancelled
			// prevents action 3 from running after a retraction interrupt.
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
							Name: "run_js",
							Args: map[string]any{
								"code": `await click(200, 200); try { await click(400, 200); } catch (_) {} await click(600, 200);`,
							},
						}}},
					},
				}},
			}, nil
		}
		for _, c := range contents {
			for _, p := range c.Parts {
				if p != nil && p.FunctionResponse != nil && p.FunctionResponse.Name == "run_js" {
					if st, _ := p.FunctionResponse.Response["status"].(string); st == "interrupted_for_directive" {
						sawInterruptedStatus.Store(true)
					}
					if okVal, _ := p.FunctionResponse.Response["ok"].(bool); okVal {
						sawOKTrue.Store(true)
					}
					if _, hasErr := p.FunctionResponse.Response["error"]; hasErr {
						sawErrorField.Store(true)
					}
				}
			}
		}
		return &genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{{
				Content: &genai.Content{
					Role: genai.RoleModel,
					Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
						Name: "run_js",
						Args: map[string]any{
							"code": `await say("Continued cleanly after retraction.");`,
							"done": true,
						},
					}}},
				},
			}},
		}, nil
	}

	res, err := r.RunTurnWithOptions(context.Background(), "Open settings", TurnOptions{Inbox: inbox})
	if err != nil {
		t.Fatalf("RunTurnWithOptions: %v", err)
	}
	if strings.Contains(res.Text, "Paused") || strings.Contains(res.Text, "took control") {
		t.Fatalf("retraction interrupt triggered false user_yield banner: %q", res.Text)
	}
	if got := clicks.Load(); got != 1 {
		t.Fatalf("expected exactly 1 click (sticky gateCancelled must block post-catch click), got %d", got)
	}
	if !sawInterruptedStatus.Load() || !sawOKTrue.Load() || sawErrorField.Load() {
		t.Fatalf("expected status=interrupted_for_directive, ok=true, no error field (status=%v ok=%v err=%v)",
			sawInterruptedStatus.Load(), sawOKTrue.Load(), sawErrorField.Load())
	}
}

// TestRunJSPureSayBlockDeclaresDoneAndSkipsStep2 verifies that a pure verbal-reply
// run_js block (ActionsExecuted == 0, len(Spoken) > 0) declares done automatically
// and exits in 1 step even on a "?" question prompt.
func TestRunJSPureSayBlockDeclaresDoneAndSkipsStep2(t *testing.T) {
	t.Parallel()
	mb := NewFrameMailbox()
	_, _ = mb.Update(1, 1280, 720, makeTestPatternJPEG(t, 160, 100, 3))
	exec := actions.NewExecutor(actions.Config{
		Bridge: &fakePlannerBridge{},
		Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
	})
	r := NewPlanner(Config{
		Mailbox:        mb,
		Executor:       exec,
		SessionContext: NewSessionContext(),
	})
	r.disableStartComplex = true
	r.skipFastCleanAuditInTest = true
	r.skipSettleDelayInTest = true
	t.Cleanup(func() { r.CloseJSCanvas() })

	var stepCalls atomic.Int32
	r.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
		stepCalls.Add(1)
		return &genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{{
				Content: &genai.Content{
					Role: genai.RoleModel,
					Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
						Name: "run_js",
						Args: map[string]any{
							"code": `await say("This is a disambiguation page.");`,
						},
					}}},
				},
			}},
		}, nil
	}

	res, err := r.RunTurnWithOptions(
		context.Background(),
		"Wait, is this the main planet article or a disambiguation page?",
		TurnOptions{},
	)
	if err != nil {
		t.Fatalf("RunTurnWithOptions: %v", err)
	}
	if got := stepCalls.Load(); got != 1 {
		t.Fatalf("expected pure say() run_js block to finish in 1 step without burning step 2, got %d calls", got)
	}
	if res.Steps != 1 {
		t.Fatalf("res.Steps = %d, want 1", res.Steps)
	}
	if res.Text != "This is a disambiguation page." {
		t.Fatalf("res.Text = %q, want %q", res.Text, "This is a disambiguation page.")
	}
}

// TestImplicitPrefixWarmMatchesStep1Config ensures warmImplicitPrefixCacheAsync
// warms the exact 6 unique Step-1 (desktop, desktop_medium, cdp, cdp_high,
// desktop_deep, cdp_deep) configs built by the unified buildPlannerStep1StaticConfig
// helper (zero drift, including exact MaxOutputTokens parity).
func TestImplicitPrefixWarmMatchesStep1Config(t *testing.T) {
	t.Parallel()
	const model = DefaultComplexModel
	specs := buildImplicitWarmSpecs(model)
	if len(specs) != 6 {
		t.Fatalf(
			"buildImplicitWarmSpecs(%q) len = %d (%+v), want exact 6 (desktop, desktop_medium, cdp, cdp_high, desktop_deep, cdp_deep)",
			model,
			len(specs),
			specs,
		)
	}
	byLabel := make(map[string]implicitWarmSpec, len(specs))
	for _, sp := range specs {
		byLabel[sp.label] = sp
	}
	for _, want := range []string{"desktop", "desktop_medium", "cdp", "cdp_high", "desktop_deep", "cdp_deep"} {
		if _, ok := byLabel[want]; !ok {
			t.Fatalf("buildImplicitWarmSpecs(%q) missing %q (got %+v)", model, want, specs)
		}
	}
	wantDeep := resolveDeepThinkingLevel()
	if byLabel["desktop_deep"].thinking != wantDeep {
		t.Fatalf("desktop_deep thinking = %v, want %v", byLabel["desktop_deep"].thinking, wantDeep)
	}
	if !byLabel["desktop_deep"].highRes {
		t.Fatal("desktop_deep highRes = false, want true (MEDIA_RESOLUTION_HIGH)")
	}
	if byLabel["cdp_deep"].thinking != wantDeep || !byLabel["cdp_deep"].highRes || !byLabel["cdp_deep"].browserInspect {
		t.Fatalf("cdp_deep = %+v, want browserInspect=true highRes=true thinking=%v", byLabel["cdp_deep"], wantDeep)
	}
	if byLabel["cdp_high"].thinking != thinkingLevelForPlannerTurn(model, false) || !byLabel["cdp_high"].highRes ||
		!byLabel["cdp_high"].browserInspect {
		t.Fatalf("cdp_high = %+v, want browserInspect=true highRes=true baseThinking", byLabel["cdp_high"])
	}

	cases := []struct {
		label          string
		browserInspect bool
		highRes        bool
		deepThinking   bool
		wantThinking   genai.ThinkingLevel
	}{
		{
			label:          "desktop",
			browserInspect: false,
			highRes:        true,
			deepThinking:   false,
			wantThinking:   thinkingLevelForPlannerTurn(model, false),
		},
		{
			label:          "desktop_medium",
			browserInspect: false,
			highRes:        false,
			deepThinking:   false,
			wantThinking:   thinkingLevelForPlannerTurn(model, false),
		},
		{
			label:          "cdp",
			browserInspect: true,
			highRes:        false,
			deepThinking:   false,
			wantThinking:   thinkingLevelForPlannerTurn(model, false),
		},
		{
			label:          "cdp_high",
			browserInspect: true,
			highRes:        true,
			deepThinking:   false,
			wantThinking:   thinkingLevelForPlannerTurn(model, false),
		},
		{
			label:          "desktop_deep",
			browserInspect: false,
			highRes:        true,
			deepThinking:   true,
			wantThinking:   thinkingLevelForPlannerStep(model, true, true, false, false, 0),
		},
		{
			label:          "cdp_deep",
			browserInspect: true,
			highRes:        true,
			deepThinking:   true,
			wantThinking:   thinkingLevelForPlannerStep(model, true, true, false, false, 0),
		},
	}
	for _, tc := range cases {
		warmCfg := buildImplicitWarmConfig(model, byLabel[tc.label])
		stepCfg := buildPlannerStep1StaticConfig(
			model,
			false,
			tc.browserInspect,
			tc.highRes,
			tc.deepThinking,
			false,
			false,
		)

		if configSystemInstructionText(warmCfg) != configSystemInstructionText(stepCfg) {
			t.Fatalf("[%s] SystemInstruction mismatch between warm and Step 1", tc.label)
		}
		warmJSON, _ := json.Marshal(warmCfg.Tools)
		stepJSON, _ := json.Marshal(stepCfg.Tools)
		if string(warmJSON) != string(stepJSON) {
			t.Fatalf("[%s] Tools mismatch between warm and Step 1:\nwarm=%s\nstep=%s", tc.label, warmJSON, stepJSON)
		}
		if warmCfg.MediaResolution != stepCfg.MediaResolution {
			t.Fatalf("[%s] MediaResolution = %v, want %v", tc.label, warmCfg.MediaResolution, stepCfg.MediaResolution)
		}
		if warmCfg.ThinkingConfig == nil || warmCfg.ThinkingConfig.ThinkingLevel != tc.wantThinking {
			t.Fatalf("[%s] ThinkingConfig = %+v, want %v", tc.label, warmCfg.ThinkingConfig, tc.wantThinking)
		}
		if warmCfg.ServiceTier != stepCfg.ServiceTier {
			t.Fatalf("[%s] ServiceTier = %v, want %v", tc.label, warmCfg.ServiceTier, stepCfg.ServiceTier)
		}
		if warmCfg.Temperature == nil || stepCfg.Temperature == nil || *warmCfg.Temperature != *stepCfg.Temperature {
			t.Fatalf("[%s] Temperature = %v, want %v", tc.label, warmCfg.Temperature, stepCfg.Temperature)
		}
		if warmCfg.MaxOutputTokens != stepCfg.MaxOutputTokens {
			t.Fatalf(
				"[%s] warmCfg.MaxOutputTokens = %d, want %d",
				tc.label,
				warmCfg.MaxOutputTokens,
				stepCfg.MaxOutputTokens,
			)
		}
	}
}

// TestStaleAsyncSupervisorContinueVetoDiscardedAfterLaterMutation verifies that
// an async supervisor CONTINUE verdict captured before a later successful mutating
// step is discarded and never forces a wasted retry veto on Pre-Exit Audit.
func TestStaleAsyncSupervisorContinueVetoDiscardedAfterLaterMutation(t *testing.T) {
	t.Parallel()
	if !isStaleAsyncSupervisorContinue(1, 2, 1, 2) {
		t.Fatal("expected CONTINUE from mutateSeq=1 after mutateSeq=2 to be stale")
	}
	if isStaleAsyncSupervisorContinue(2, 2, 2, 2) {
		t.Fatal("expected CONTINUE at matching mutateSeq=2 to remain fresh")
	}

	mb := NewFrameMailbox()
	_, _ = mb.Update(1, 1280, 720, makeTestPatternJPEG(t, 160, 100, 5))
	var fseq atomic.Int64
	fseq.Store(1)
	step4Mutated := make(chan struct{})
	bridge := &fakePlannerBridge{
		onSend: func(_ protocol.ActionCommand) {
			n := fseq.Add(1)
			_, _ = mb.Update(n, 1280, 720, makeTestPatternJPEG(t, 160, 100, 10+int(n%20)))
		},
	}
	exec := actions.NewExecutor(actions.Config{
		Bridge:       bridge,
		Safety:       safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		DedupeWindow: time.Nanosecond,
	})
	var (
		evMu            sync.Mutex
		sawStaleDiscard bool
		sawPromotedVeto bool
	)
	r := NewPlanner(Config{
		Mailbox:        mb,
		Executor:       exec,
		SessionContext: NewSessionContext(),
		OnDebugEvent: func(kind string, detail map[string]any, _ []byte, _ int64) {
			if kind != "supervisor_audit" {
				return
			}
			evMu.Lock()
			if stale, _ := detail["stale_discarded"].(bool); stale {
				sawStaleDiscard = true
			}
			if src, _ := detail["source"].(string); src == "pending_monitor_guidance" {
				sawPromotedVeto = true
			}
			evMu.Unlock()
		},
	})
	r.disableStartComplex = true
	r.skipFastCleanAuditInTest = true
	r.skipSettleDelayInTest = true
	t.Cleanup(func() { r.CloseJSCanvas() })

	monitorDone := make(chan struct{})
	var monOnce sync.Once
	r.supervisorFn = func(_ context.Context, mode, _ string, _ []byte, _ string) (string, error) {
		if mode == "monitor" {
			var out string
			monOnce.Do(func() {
				// Wait until Step 4 mutates (mutateSeq advances 3 -> 4), then return
				// a stale CONTINUE without any commit keywords ("Row 2 is not green yet").
				<-step4Mutated
				out = "CONTINUE: Row 2 is not green yet."
				defer close(monitorDone)
			})
			if out != "" {
				return out, nil
			}
			return "OK", nil
		}
		return "COMPLETE", nil
	}

	var stepCalls atomic.Int32
	r.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
		s := stepCalls.Add(1)
		if s <= 4 {
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
							Name: "run_js",
							Args: map[string]any{"code": `await click(` + string(rune('1'+s)) + `00, 200);`},
						}}},
					},
				}},
			}, nil
		}
		if s == 5 {
			// Step 4 has already finished mutating (mutateSeqAtomic == 4); release
			// Step 3's delayed monitor CONTINUE now.
			close(step4Mutated)
			<-monitorDone
			deadline := time.Now().Add(2 * time.Second)
			for time.Now().Before(deadline) {
				evMu.Lock()
				done := sawStaleDiscard
				evMu.Unlock()
				if done {
					break
				}
				time.Sleep(2 * time.Millisecond)
			}
		}
		return &genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{{
				Content: &genai.Content{
					Role:  genai.RoleModel,
					Parts: []*genai.Part{genai.NewPartFromText("All rows styled cleanly.")},
				},
			}},
		}, nil
	}

	res, err := r.RunTurnWithOptions(context.Background(), "Style all rows cleanly", TurnOptions{DeepReasoning: true})
	if err != nil {
		t.Fatalf("RunTurnWithOptions: %v", err)
	}
	evMu.Lock()
	gotStale := sawStaleDiscard
	gotPromoted := sawPromotedVeto
	evMu.Unlock()
	if !gotStale {
		t.Fatal("expected stale async supervisor CONTINUE to emit stale_discarded=true")
	}
	if gotPromoted {
		t.Fatal("stale async supervisor CONTINUE was wrongly promoted into a Pre-Exit CONTINUE veto")
	}
	if stepCalls.Load() != 5 {
		t.Fatalf(
			"expected clean exit at step 5 with zero wasted retry steps, got %d LLM calls (res=%+v)",
			stepCalls.Load(),
			res,
		)
	}
}

func TestNarrationWithSensingDoesNotEndTurnPrematurely(t *testing.T) {
	t.Parallel()

	// Unit checks on jsSayImpliesTurnDone predicate.
	if jsSayImpliesTurnDone(jscanvas.BlockResult{
		OK:         true,
		Spoken:     []string{"Let me find the invoice first."},
		HadSensing: true,
		Result:     []any{map[string]any{"label": "Invoice"}},
	}, false) {
		t.Fatal("expected say() + sensing/return NOT to imply turn done")
	}
	if !jsSayImpliesTurnDone(jscanvas.BlockResult{
		OK:     true,
		Spoken: []string{"The invoice total is $42."},
	}, false) {
		t.Fatal("expected pure say() with no sensing/result/steps to imply turn done")
	}
	if !jsSayImpliesTurnDone(jscanvas.BlockResult{
		OK:         true,
		Done:       true,
		HadSensing: true,
		Spoken:     []string{"The invoice total is $42."},
		Result:     map[string]any{"done": true},
	}, false) {
		t.Fatal("expected say() + explicit done() to imply turn done")
	}

	// End-to-end RunTurnWithOptions check:
	// Step 1 executes `await say("Let me find the invoice first."); return await controls();`
	// -> MUST NOT exit after Step 1; MUST continue to Step 2 and click the invoice!
	mb := NewFrameMailbox()
	_, _ = mb.Update(1, 320, 200, makeTestJPEG(t, 320, 200, 1))
	st := desktop.NewState(nil)
	st.ApplyControlsSnapshot("Billing", []desktop.Control{
		{ID: 1, Label: "Invoice #104", Role: "button", X: 300, Y: 250, W: 100, H: 30},
	}, nil, "", "")
	bridge := &jsTestBridge{desktop: st, mb: mb, nextFID: 1, t: t}
	exec := actions.NewExecutor(actions.Config{
		Bridge:       bridge,
		Desktop:      st,
		Safety:       safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
		DedupeWindow: time.Nanosecond,
	})
	r := NewPlanner(Config{
		Mailbox:        mb,
		Executor:       exec,
		Desktop:        st,
		HostBridge:     bridge,
		SessionContext: NewSessionContext(),
	})
	r.disableStartComplex = true
	r.skipFastCleanAuditInTest = true
	r.skipSettleDelayInTest = true
	t.Cleanup(func() { r.CloseJSCanvas() })

	var stepCalls atomic.Int32
	r.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
		s := stepCalls.Add(1)
		switch s {
		case 1:
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
							Name: "run_js",
							Args: map[string]any{
								"code": `await say("Let me find the invoice first."); return await controls();`,
							},
						}}},
					},
				}},
			}, nil
		case 2:
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
							Name: "run_js",
							Args: map[string]any{"code": `await click("Invoice #104"); return done("Opened invoice");`},
						}}},
					},
				}},
			}, nil
		default:
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role:  genai.RoleModel,
						Parts: []*genai.Part{genai.NewPartFromText("Opened Invoice #104.")},
					},
				}},
			}, nil
		}
	}

	res, err := r.RunTurnWithOptions(context.Background(), "Open Invoice #104", TurnOptions{DeepReasoning: true})
	if err != nil {
		t.Fatalf("RunTurnWithOptions: %v", err)
	}
	if stepCalls.Load() < 2 {
		t.Fatalf("narration + controls() ended turn prematurely at step %d (res=%+v)", stepCalls.Load(), res)
	}
	cmds := bridge.Commands()
	if len(cmds) != 1 || cmds[0].Kind != protocol.ActionClick {
		t.Fatalf("expected Step 2 click on Invoice #104 after Step 1 narration+sensing, got cmds=%+v", cmds)
	}
}

type fakeLegacyDOMInspector struct {
	items []cdp.InspectedDOMItem
}

func (f *fakeLegacyDOMInspector) InspectTabs(_ context.Context) ([]cdp.InspectedTab, error) {
	return []cdp.InspectedTab{{Title: "LegacyTab", URL: "https://example.test"}}, nil
}

func (f *fakeLegacyDOMInspector) InspectDOM(
	_ context.Context,
	_ int,
	_ string,
	_ int,
) (cdp.InspectedTab, []cdp.InspectedDOMItem, error) {
	return cdp.InspectedTab{Title: "LegacyTab", URL: "https://example.test"}, f.items, nil
}

func (f *fakeLegacyDOMInspector) InspectText(_ context.Context, _ int, _ int) (cdp.InspectedTab, string, error) {
	return cdp.InspectedTab{Title: "LegacyTab", URL: "https://example.test"}, "Hello page", nil
}

func TestDecisionHandsPrecomputedClickSkipsEmptyCDPDOMHash(t *testing.T) {
	t.Parallel()
	var decCalls atomic.Int32
	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		decCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"answers": map[string]any{
				"action_kind": map[string]any{
					"choice":        "escalate_helium",
					"confidence":    0.90,
					"probabilities": map[string]float64{"escalate_helium": 0.90},
				},
				"is_risky": map[string]any{"noul": 0.01},
			},
		})
	}))
	defer decSrv.Close()

	mb := NewFrameMailbox()
	_, _ = mb.Update(1, 320, 200, makeTestJPEG(t, 320, 200, 1))
	st := desktop.NewState(nil)
	bridge := &jsTestBridge{desktop: st, mb: mb, nextFID: 1, t: t}
	exec := actions.NewExecutor(actions.Config{
		Bridge:       bridge,
		Desktop:      st,
		Safety:       safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
		DedupeWindow: time.Nanosecond,
	})
	sc := NewSessionContext()
	sc.UpdateWorkspace("Google Chrome", "Example", "", false)
	r := NewPlanner(Config{
		Mailbox:         mb,
		Executor:        exec,
		Desktop:         st,
		HostBridge:      bridge,
		SessionContext:  sc,
		DecisionsClient: decisions.NewClient(decisions.Config{APIKey: "k", Endpoint: decSrv.URL}),
	})
	r.skipSettleDelayInTest = true
	t.Cleanup(func() { r.CloseJSCanvas() })

	epoch := r.JSCanvas().DecisionManifest().Epoch
	// fakeLegacyDOMInspector produces perc.Source="cdp_dom" with empty perc.DOMHash=="".
	bi := &fakeLegacyDOMInspector{
		items: []cdp.InspectedDOMItem{
			{Tag: "button", Role: "button", Text: "Submit", X: 500, Y: 300, W: 80, H: 30},
		},
	}

	_, err := r.runDecisionHandsTurn(StepRunRequest{
		Ctx:   context.Background(),
		Clean: "click Submit",
		Options: TurnOptions{
			BrowserInspector:   bi,
			PrecomputedDOMHash: "h-from-chokepoint",
			PrecomputedDecision: &clickdriver.ClickPrediction{
				Action:      "click",
				X:           111,
				Y:           222,
				PickedLabel: "StaleSubmit",
				Confidence:  0.96,
			},
			CanvasOp: &jscanvas.DecisionCanvasOp{
				Epoch:   epoch,
				FrameID: 1,
				Do:      jscanvas.OpClick,
				X:       111,
				Y:       222,
				Label:   "StaleSubmit",
			},
		},
	})
	if err == nil {
		t.Fatal("expected fallthrough to fresh Step-1 prediction -> handoff error, got nil")
	}
	if cmds := bridge.Commands(); len(cmds) != 0 {
		t.Fatalf("empty CDP DOMHash MUST skip precomputed OpClick instead of clicking stale coords, got %+v", cmds)
	}
	if decCalls.Load() == 0 {
		t.Fatal("expected fresh Step-1 Decisions call after skipping precomputed OpClick on empty CDP DOMHash")
	}
}

func TestHasActiveCanvasPlanGuardsMonitorAndShellTimeout(t *testing.T) {
	if plannerShellLongTurnTimeout < 20*time.Minute {
		t.Fatalf("plannerShellLongTurnTimeout = %s, want >= 20m", plannerShellLongTurnTimeout)
	}
	bridge := &fakePlannerBridge{}
	execInst := actions.NewExecutor(actions.Config{
		Bridge: bridge,
		Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
	})
	ta := NewPlanner(Config{Executor: execInst})
	defer ta.CloseJSCanvas()

	if ta.hasActiveCanvasPlan() {
		t.Fatal("expected hasActiveCanvasPlan() == false before Canvas allocation")
	}
	canvas := ta.JSCanvas()
	res, err := canvas.RunOneShot(context.Background(), jscanvas.BlockSpec{
		Producer: jscanvas.ProducerPlanner,
		Code:     "// PLAN: Submit all 4 claims\n// [ ] claim 1\n// [ ] claim 2\nreturn 1;",
	})
	if err != nil || !res.OK {
		t.Fatalf("RunOneShot failed: res=%+v err=%v", res, err)
	}
	if !ta.hasActiveCanvasPlan() {
		t.Fatal("expected hasActiveCanvasPlan() == true while // PLAN: and open checklist exist")
	}
	res2, err := canvas.RunOneShot(context.Background(), jscanvas.BlockSpec{
		Producer: jscanvas.ProducerPlanner,
		Code:     "// @plan: done\nreturn 2;",
	})
	if err != nil || !res2.OK {
		t.Fatalf("RunOneShot done failed: res=%+v err=%v", res2, err)
	}
	if ta.hasActiveCanvasPlan() {
		t.Fatal("expected hasActiveCanvasPlan() == false after // @plan: done")
	}
}

// TestPreTTFTStep1CancelledOnLiveVoiceAppend verifies P2a: an in-flight pre-TTFT
// Step-1 LLM stream is cancelled immediately on AppendDirectiveWithGen and restarts
// cleanly with the appended directive already folded into contents (zero dead stall).
func TestPreTTFTStep1CancelledOnLiveVoiceAppend(t *testing.T) {
	t.Parallel()
	mb := NewFrameMailbox()
	_, _ = mb.Update(1, 640, 400, makeTestPatternJPEG(t, 160, 100, 1))
	bridge := &fakePlannerBridge{}
	execInst := actions.NewExecutor(actions.Config{
		Bridge: bridge,
		Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
	})
	r := NewPlanner(Config{
		Mailbox:  mb,
		Executor: execInst,
	})
	defer r.CloseJSCanvas()

	stream1Started := make(chan struct{})
	var (
		callCount         atomic.Int32
		stream1Cancelled  atomic.Bool
		stream2SawAppend  atomic.Bool
		stream1CanceledAt atomic.Int64
	)
	r.generateStreamFn = func(ctx context.Context, _ string, contents []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
		n := callCount.Add(1)
		return func(yield func(*genai.GenerateContentResponse, error) bool) {
			if n == 1 {
				close(stream1Started)
				// Block pre-TTFT until cancelled by AppendDirectiveWithGen.
				select {
				case <-ctx.Done():
					stream1Cancelled.Store(true)
					stream1CanceledAt.Store(time.Now().UnixNano())
					yield(nil, ctx.Err())
					return
				case <-time.After(3 * time.Second):
					yield(&genai.GenerateContentResponse{
						Candidates: []*genai.Candidate{{Content: &genai.Content{
							Role:  genai.RoleModel,
							Parts: []*genai.Part{genai.NewPartFromText("stale")},
						}}},
					}, nil)
					return
				}
			}
			// Restarted Step 1 MUST contain the appended directive in contents.
			var sb strings.Builder
			for _, c := range contents {
				for _, p := range c.Parts {
					if p != nil && p.Text != "" {
						sb.WriteString(p.Text)
						sb.WriteByte('\n')
					}
				}
			}
			if strings.Contains(sb.String(), "and make the header blue") {
				stream2SawAppend.Store(true)
			}
			yield(&genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{
					Role:  genai.RoleModel,
					Parts: []*genai.Part{genai.NewPartFromText("Applied with blue header.")},
				}}},
			}, nil)
		}
	}

	type out struct {
		res TurnResult
		err error
	}
	doneCh := make(chan out, 1)
	go func() {
		res, err := r.RunTurnWithOptions(context.Background(), "Format the report", TurnOptions{})
		doneCh <- out{res: res, err: err}
	}()

	select {
	case <-stream1Started:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Step-1 stream to start")
	}

	tAppend := time.Now()
	if _, ok := r.AppendDirectiveWithGen("and make the header blue", false); !ok {
		t.Fatal("expected AppendDirectiveWithGen to succeed on active turn")
	}

	select {
	case got := <-doneCh:
		if got.err != nil {
			t.Fatalf("RunTurnWithOptions returned error: %v", got.err)
		}
		if !stream1Cancelled.Load() {
			t.Fatal("expected pre-TTFT Step-1 stream to be cancelled immediately on AppendDirectiveWithGen")
		}
		cancelLatency := time.Duration(stream1CanceledAt.Load() - tAppend.UnixNano())
		if cancelLatency > 300*time.Millisecond {
			t.Fatalf("pre-TTFT cancel latency = %v, want < 300ms", cancelLatency)
		}
		if !stream2SawAppend.Load() {
			t.Fatal("expected restarted Step-1 stream to receive appended directive in contents")
		}
		if got.res.Steps != 1 {
			t.Fatalf("res.Steps = %d, want 1 (restarted Step 1 must not burn step budget)", got.res.Steps)
		}
		if got.res.Text != "Applied with blue header." {
			t.Fatalf("res.Text = %q, want %q", got.res.Text, "Applied with blue header.")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for RunTurnWithOptions after pre-TTFT directive restart")
	}
}

// TestConfirmedRunJSSkipsSyncDecisionsStepVerify verifies P2b: when a run_js
// block declares done=true with allOK, !hasVisualNoChange, and visual/AX change
// (or >=2 actions), Planner skips the redundant 600ms synchronous decisions step_verify.
func TestConfirmedRunJSSkipsSyncDecisionsStepVerify(t *testing.T) {
	t.Parallel()
	var verifyCalls atomic.Int32
	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Questions map[string]any `json:"questions"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		if _, ok := req.Questions["action_missed_or_no_effect"]; ok {
			verifyCalls.Add(1)
			_, _ = w.Write(
				[]byte(
					`{"answers":{"goal_visibly_achieved":{"noul":0.95},"action_missed_or_no_effect":{"noul":0.02},"needs_stronger_model":{"noul":0.05}}}`,
				),
			)
			return
		}
		_, _ = w.Write([]byte(`{"answers":{}}`))
	}))
	defer decSrv.Close()

	mb := NewFrameMailbox()
	_, _ = mb.Update(1, 640, 400, makeTestPatternJPEG(t, 160, 100, 1))
	var fseq atomic.Int64
	fseq.Store(1)
	bridge := &fakePlannerBridge{
		onSend: func(_ protocol.ActionCommand) {
			n := fseq.Add(1)
			_, _ = mb.Update(n, 640, 400, makeTestPatternJPEG(t, 160, 100, 1+int(n*7)))
		},
	}
	execInst := actions.NewExecutor(actions.Config{
		Bridge:       bridge,
		Safety:       safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		DedupeWindow: time.Nanosecond,
		FrameSnapshot: func() actions.FrameInfo {
			f := mb.Latest()
			return actions.FrameInfo{FrameID: f.FrameID, Width: f.Width, Height: f.Height, JPEG: f.JPEG}
		},
	})
	r := NewPlanner(Config{
		Mailbox:  mb,
		Executor: execInst,
		DecisionsClient: decisions.NewClient(decisions.Config{
			APIKey:   "test-key",
			Endpoint: decSrv.URL,
		}),
	})
	r.skipSettleDelayInTest = true
	defer r.CloseJSCanvas()

	r.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
		return &genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{{Content: &genai.Content{
				Role: genai.RoleModel,
				Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
					Name: "run_js",
					Args: map[string]any{
						"code": `await click(200, 200); await click(300, 200); done("done");`,
						"done": true,
					},
				}}},
			}}},
		}, nil
	}

	res, err := r.RunTurnWithOptions(context.Background(), "Click both buttons", TurnOptions{StartComplex: true})
	if err != nil {
		t.Fatalf("RunTurnWithOptions: %v", err)
	}
	if res.Steps != 1 {
		t.Fatalf("res.Steps = %d, want 1", res.Steps)
	}
	if got := verifyCalls.Load(); got != 0 {
		t.Fatalf("expected 0 sync decisions step_verify calls on confirmed multi-action run_js, got %d", got)
	}
}

// TestNeedsVerbalReplyHandoffUsesToolFreeQuestionOnly verifies P2c: when
// decision_hands hands off with reason="needs_verbal_reply", Planner switches
// to QuestionOnly=true with zero tools and answers in 1 direct text step.
func TestNeedsVerbalReplyHandoffUsesToolFreeQuestionOnly(t *testing.T) {
	t.Parallel()
	mb := NewFrameMailbox()
	_, _ = mb.Update(1, 640, 400, makeTestPatternJPEG(t, 160, 100, 3))
	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(
			[]byte(
				`{"answers":{"kind":{"choice":"done","confidence":0.95,"probabilities":{"done":0.95}},"action_kind":{"choice":"done","confidence":0.95,"probabilities":{"done":0.95}},"is_risky":{"noul":0.01},"needs_verbal_answer":{"noul":0.92}}}`,
			),
		)
	}))
	defer decSrv.Close()
	bridge := &fakePlannerBridge{}
	execInst := actions.NewExecutor(actions.Config{
		Bridge: bridge,
		Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
	})
	sctx := NewSessionContext()
	sctx.UpdateAXControls(`[#1 button "Refresh" (100,100)] [#2 button "Total: $42" (200,200)]`, "")
	r := NewPlanner(Config{
		Mailbox:        mb,
		Executor:       execInst,
		SessionContext: sctx,
		DecisionsClient: decisions.NewClient(decisions.Config{
			APIKey:   "test-key",
			Endpoint: decSrv.URL,
		}),
	})
	defer r.CloseJSCanvas()

	var (
		gotToolCount   int
		gotSysInstr    string
		plannerInvoked atomic.Int32
	)
	r.generateFn = func(_ context.Context, _ string, _ []*genai.Content, cfg *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
		plannerInvoked.Add(1)
		gotToolCount = len(cfg.Tools)
		gotSysInstr = configSystemInstructionText(cfg)
		return &genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{{Content: &genai.Content{
				Role:  genai.RoleModel,
				Parts: []*genai.Part{genai.NewPartFromText("The total is $42.")},
			}}},
		}, nil
	}

	res, err := r.RunTurnWithOptions(context.Background(), "What is the total?", TurnOptions{
		PrecomputedDecision: &clickdriver.ClickPrediction{
			Action:      "done",
			Confidence:  0.95,
			NeedsReplyP: 0.90,
		},
	})
	if err != nil {
		t.Fatalf("RunTurnWithOptions: %v", err)
	}
	if plannerInvoked.Load() != 1 {
		t.Fatalf("plannerInvoked = %d, want 1", plannerInvoked.Load())
	}
	if gotToolCount != 0 {
		t.Fatalf("expected 0 tools on needs_verbal_reply QuestionOnly handoff, got %d", gotToolCount)
	}
	if gotSysInstr != plannerJSOnlyQuestionOnlySystemInstruction {
		t.Fatalf("expected plannerJSOnlyQuestionOnlySystemInstruction on needs_verbal_reply handoff")
	}
	if res.Text != "The total is $42." {
		t.Fatalf("res.Text = %q, want %q", res.Text, "The total is $42.")
	}
}

func TestPlannerTurn0StandingUserMemoryAndPrivacyPause(t *testing.T) {
	t.Parallel()
	st, err := store.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	const secretKey = "AIzaSyD1234567890abcdefghijKLMN" //gitleaks:allow
	if _, err := st.AddMemory("Prefers concise bullet replies and metric units.", true); err != nil {
		t.Fatalf("AddMemory approved 1: %v", err)
	}
	if _, err := st.AddMemory("Token "+secretKey+" must be scrubbed.", true); err != nil {
		t.Fatalf("AddMemory approved 2: %v", err)
	}
	if _, err := st.AddMemory("UNAPPROVED_SECRET_FACT should never appear.", false); err != nil {
		t.Fatalf("AddMemory unapproved: %v", err)
	}

	mb := NewFrameMailbox()
	_, _ = mb.Update(1, 320, 200, makeTestPatternJPEG(t, 160, 100, 1))
	sctx := NewSessionContext()
	sctx.UpdateWorkspace("Chrome", "com.google.Chrome", "docs.example.com", false)
	sctx.UpdateAXControls(`[#1 button "Save" (120,240)]`, "")

	r := NewPlanner(Config{
		Mailbox:        mb,
		SessionContext: sctx,
		Store:          st,
		Settings: func() protocol.Settings {
			return protocol.Settings{
				CustomInstructions: "Always double-check dates; never leak " + secretKey,
			}
		},
	})
	t.Cleanup(r.CloseJSCanvas)

	// Seed Canvas so livingCanvasBlock is non-empty and verify ordering relative to Turn 0 parts.
	if res, err := r.JSCanvas().RunOneShot(context.Background(), jscanvas.BlockSpec{
		Producer: jscanvas.ProducerPlanner,
		Code:     "// NOTE: Prior finding\nlog('ok');",
	}); err != nil || !res.OK {
		t.Fatalf("seed canvas: err=%v res=%+v", err, res)
	}

	var captured []*genai.Part
	r.generateFn = func(_ context.Context, _ string, contents []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
		captured = append([]*genai.Part(nil), contents[0].Parts...)
		return &genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{{Content: &genai.Content{
				Role:  genai.RoleModel,
				Parts: []*genai.Part{genai.NewPartFromText("Done.")},
			}}},
		}, nil
	}

	if _, err := r.RunTurnWithOptions(
		context.Background(),
		"Summarize the page",
		TurnOptions{QuestionOnly: true},
	); err != nil {
		t.Fatalf("RunTurnWithOptions: %v", err)
	}

	memIdx, imgIdx, ctxIdx, canvasIdx := -1, -1, -1, -1
	lastTextIdx := -1
	for i, p := range captured {
		if p == nil {
			continue
		}
		if p.InlineData != nil && p.InlineData.MIMEType == "image/jpeg" {
			imgIdx = i
			continue
		}
		if p.Text != "" {
			lastTextIdx = i
			if strings.Contains(p.Text, "Custom instructions:") && strings.Contains(p.Text, "Approved memory:") {
				memIdx = i
				if strings.Contains(p.Text, secretKey) || strings.Contains(p.Text, "UNAPPROVED_SECRET_FACT") {
					t.Fatalf("standing user memory leaked secret or unapproved fact:\n%s", p.Text)
				}
				if !strings.Contains(p.Text, "Prefers concise bullet replies") ||
					!strings.Contains(p.Text, "[REDACTED]") {
					t.Fatalf("standing user memory missing approved fact or redaction:\n%s", p.Text)
				}
			}
			if strings.Contains(p.Text, "Workspace: app=Chrome") {
				ctxIdx = i
			}
			if strings.Contains(p.Text, "// NOTE: Prior finding") {
				canvasIdx = i
			}
		}
	}
	if memIdx != 1 {
		t.Fatalf(
			"expected standing user memory right after initial goal text (index 1), got memIdx=%d (parts=%d)",
			memIdx,
			len(captured),
		)
	}
	if imgIdx <= memIdx || ctxIdx <= imgIdx {
		t.Fatalf("expected order goal < standingMem(%d) < screenshot(%d) < renderedCtx(%d)", memIdx, imgIdx, ctxIdx)
	}
	if canvasIdx != lastTextIdx || canvasIdx < 0 {
		t.Fatalf(
			"expected Canvas to remain LAST Turn-0 text part (canvasIdx=%d, lastTextIdx=%d)",
			canvasIdx,
			lastTextIdx,
		)
	}

	// While PrivacyPaused, standing user memory MUST be omitted from Turn 0.
	sctx.UpdateUserActivity(false, false, true, false)
	captured = nil
	if _, err := r.RunTurnWithOptions(
		context.Background(),
		"Summarize the page",
		TurnOptions{QuestionOnly: true},
	); err != nil {
		t.Fatalf("RunTurnWithOptions (paused): %v", err)
	}
	for _, p := range captured {
		if p != nil &&
			(strings.Contains(p.Text, "Custom instructions:") || strings.Contains(p.Text, "Approved memory:")) {
			t.Fatalf("expected standing user memory omitted while PrivacyPaused, got:\n%s", p.Text)
		}
	}
}

func TestSecureInputCancelsWithoutWipingCanvasWhileDenylistWipes(t *testing.T) {
	t.Parallel()
	mb := NewFrameMailbox()
	_, _ = mb.Update(1, 320, 200, makeTestPatternJPEG(t, 160, 100, 1))
	sctx := NewSessionContext()

	blockStarted := make(chan struct{}, 1)
	var signalBridge atomic.Bool
	bridge := &fakePlannerBridge{
		onSend: func(_ protocol.ActionCommand) {
			if signalBridge.Load() {
				select {
				case blockStarted <- struct{}{}:
				default:
				}
			}
		},
	}
	execInst := actions.NewExecutor(actions.Config{
		Bridge: bridge,
		Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
	})

	r := NewPlanner(Config{
		Mailbox:        mb,
		HostBridge:     bridge,
		Executor:       execInst,
		SessionContext: sctx,
	})
	t.Cleanup(r.CloseJSCanvas)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Seed standing Canvas plan, note, and store value.
	res, err := r.JSCanvas().RunOneShot(ctx, jscanvas.BlockSpec{
		Producer: jscanvas.ProducerPlanner,
		Goal:     "Submit expenses",
		Code: `
// PLAN: Submit expenses
// [ ] attach receipt
// NOTE: Receipt total is $84.50
await store("receipt_total", 84.5);
log("seeded");
`,
	})
	if err != nil || !res.OK {
		t.Fatalf("seed canvas failed: err=%v res=%+v", err, res)
	}

	// Start a slow block, then enter SecureInput (focusing a password field).
	signalBridge.Store(true)
	slowID := r.JSCanvas().Submit(jscanvas.BlockSpec{
		Producer: jscanvas.ProducerPlanner,
		Code:     "await click(50, 50); await sleep(5000); return 'done';",
	})
	select {
	case <-blockStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("slow block did not start")
	}

	sctx.UpdateUserActivity(false, false, true, false) // SecureInput = true
	signalBridge.Store(false)
	slowRes, err := r.JSCanvas().WaitBlock(ctx, slowID)
	if err != nil {
		t.Fatalf("WaitBlock(slowID): %v", err)
	}
	if slowRes.Status != jscanvas.StatusCancelled {
		t.Fatalf("expected SecureInput to cancel running block, got status=%q res=%+v", slowRes.Status, slowRes)
	}
	if docPaused := r.JSCanvas().RenderDocument(4096); docPaused != "" {
		t.Fatalf("expected RenderDocument empty while SecureInput=true, got:\n%s", docPaused)
	}

	// Exit SecureInput -> standing PLAN, NOTE, and store() must still be intact!
	sctx.UpdateUserActivity(false, false, false, false)
	docAfterSec := r.JSCanvas().RenderDocument(4096)
	for _, want := range []string{"// PLAN: Submit expenses", "// NOTE: Receipt total is $84.50", "receipt_total=84.5"} {
		if !strings.Contains(docAfterSec, want) {
			t.Fatalf("expected %q preserved across SecureInput, got:\n%s", want, docAfterSec)
		}
	}

	// Entering a denylisted app MUST still wipe the Canvas completely.
	sctx.UpdateWorkspace("1Password", "com.1password.1password", "", true)
	sctx.UpdateWorkspace("Chrome", "com.google.Chrome", "example.com", false)
	docAfterDeny := r.JSCanvas().RenderDocument(4096)
	for _, forbidden := range []string{"Submit expenses", "Receipt total", "receipt_total"} {
		if strings.Contains(docAfterDeny, forbidden) {
			t.Fatalf("expected denylist wipe to erase %q, got:\n%s", forbidden, docAfterDeny)
		}
	}
}

func TestPlannerStandingUserMemorySurvivesModelEscalationHandoff(t *testing.T) {
	t.Parallel()
	st, err := store.Open(filepath.Join(t.TempDir(), "handoff-mem.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if _, err := st.AddMemory("Workspace currency is EUR.", true); err != nil {
		t.Fatalf("AddMemory: %v", err)
	}

	mb := NewFrameMailbox()
	_, _ = mb.Update(1, 320, 200, makeTestPatternJPEG(t, 160, 100, 1))
	bridge := &fakePlannerBridge{}
	execInst := actions.NewExecutor(actions.Config{
		Bridge: bridge,
		Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
	})
	r := NewPlanner(Config{
		Mailbox:        mb,
		HostBridge:     bridge,
		Executor:       execInst,
		SessionContext: NewSessionContext(),
		Store:          st,
		Settings: func() protocol.Settings {
			return protocol.Settings{CustomInstructions: "Always reply in Italian."}
		},
	})
	r.skipFastCleanAuditInTest = true
	r.skipSettleDelayInTest = true
	t.Cleanup(r.CloseJSCanvas)

	var step atomic.Int32
	var handoffModels []string
	var step2Text string
	r.generateFn = func(_ context.Context, model string, contents []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
		n := step.Add(1)
		handoffModels = append(handoffModels, model)
		if n == 1 {
			// Return a failing run_js step so flash-lite escalates to gemini-helium via buildModelHandoffContent.
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{
					Role: genai.RoleModel,
					Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
						Name: "run_js",
						Args: map[string]any{"title": "click button", "code": `throw new Error("target not found");`},
					}}},
				}}},
			}, nil
		}
		var all strings.Builder
		for _, c := range contents {
			if c == nil {
				continue
			}
			for _, p := range c.Parts {
				if p != nil && p.Text != "" {
					all.WriteString(p.Text)
					all.WriteByte('\n')
				}
			}
		}
		step2Text = all.String()
		return &genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{{Content: &genai.Content{
				Role:  genai.RoleModel,
				Parts: []*genai.Part{genai.NewPartFromText("Fatto.")},
			}}},
		}, nil
	}

	if _, err := r.RunTurnWithOptions(context.Background(), "Click the button", TurnOptions{}); err != nil {
		t.Fatalf("RunTurnWithOptions: %v", err)
	}
	if len(handoffModels) < 2 || handoffModels[0] == handoffModels[1] {
		t.Fatalf("expected flash-lite -> helium model escalation, got models=%v", handoffModels)
	}
	for _, want := range []string{"Always reply in Italian.", "Workspace currency is EUR."} {
		if !strings.Contains(step2Text, want) {
			t.Fatalf("expected standing user memory %q preserved after model escalation handoff:\n%s", want, step2Text)
		}
	}
}

func TestRunJSOpenPlanItemsIncludedAndCleared(t *testing.T) {
	t.Parallel()
	bridge := &fakePlannerBridge{}
	exec := actions.NewExecutor(actions.Config{
		Bridge: bridge,
		Safety: safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
	})
	r := NewPlanner(Config{Executor: exec})
	t.Cleanup(r.CloseJSCanvas)

	if got := r.canvasOpenItemCount("", false); got != 0 {
		t.Fatalf("initial canvasOpenItemCount() = %d, want 0", got)
	}
	if r.PeekJSCanvas() != nil {
		t.Fatal("canvasOpenItemCount() must not eagerly allocate Canvas")
	}

	ctx := context.Background()
	out1, _, _, _ := r.handleRunJSToolWithOptions(ctx, map[string]any{
		"code": "// PLAN: Build slide deck\n// [ ] Add title\n// [ ] Draw diagram\nreturn true;",
	}, jsToolExecOpts{Goal: "Build slide deck"})
	items1, ok := out1["open_plan_items"].([]string)
	if !ok || len(items1) != 2 {
		t.Fatalf("step 1 open_plan_items = %#v, want 2 items", out1["open_plan_items"])
	}
	if !strings.HasPrefix(items1[0], "#") || !strings.Contains(items1[0], "Add title") {
		t.Fatalf("unexpected open_plan_items[0] = %q", items1[0])
	}
	rawJSON, _ := json.Marshal(items1)
	if len(rawJSON) > 400 {
		t.Fatalf("open_plan_items JSON len = %d, want <= 400", len(rawJSON))
	}
	if got := r.canvasOpenItemCount("Build slide deck", false); got != 2 {
		t.Fatalf("canvasOpenItemCount(matching goal) = %d, want 2", got)
	}
	if got := r.canvasOpenItemCount("Build slide deck", true); got != 0 {
		t.Fatalf("canvasOpenItemCount(questionOnly=true) = %d, want 0", got)
	}
	if got := r.canvasOpenItemCount("Unrelated task", false); got != 0 {
		t.Fatalf("canvasOpenItemCount(unrelated goal) = %d, want 0", got)
	}

	out2, _, _, _ := r.handleRunJSToolWithOptions(ctx, map[string]any{
		"code": "// [x] Add title\n// [x] Draw diagram\nreturn true;",
	}, jsToolExecOpts{Goal: "Build slide deck"})
	if _, exists := out2["open_plan_items"]; exists {
		t.Fatalf("expected open_plan_items omitted once all items checked, got %#v", out2["open_plan_items"])
	}
	if got := r.canvasOpenItemCount("Build slide deck", false); got != 0 {
		t.Fatalf("canvasOpenItemCount() after checking all = %d, want 0", got)
	}
}

func TestSupervisorAuditTimeoutAndCanvasOpenItems(t *testing.T) {
	t.Parallel()

	// 1. Short turn with no open Canvas items uses 5.5s (plannerSupervisorLongAuditTimeout) audit timeout, not 2.5s.
	t.Run("default_fast_audit_timeout_5500ms", func(t *testing.T) {
		t.Parallel()
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 160, 100, makeTestPatternJPEG(t, 160, 100, 1))
		bridge := &fakePlannerBridge{}
		exec := actions.NewExecutor(actions.Config{
			Bridge: bridge,
			Safety: safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
		})
		var (
			gotBudget    time.Duration
			gotFastAudit atomic.Bool
		)
		r := NewPlanner(Config{
			Executor: exec,
			Mailbox:  mb,
			OnDebugEvent: func(kind string, detail map[string]any, _ []byte, _ int64) {
				if kind == "supervisor_audit" {
					if fa, ok := detail["fast_audit"].(bool); ok {
						gotFastAudit.Store(fa)
					}
				}
			},
		})
		r.skipSettleDelayInTest = true
		t.Cleanup(r.CloseJSCanvas)

		r.supervisorFn = func(ctx context.Context, mode string, _ string, _ []byte, _ string) (string, error) {
			if mode != "audit" {
				return "OK", nil
			}
			if dl, ok := ctx.Deadline(); ok {
				gotBudget = time.Until(dl)
			}
			return "COMPLETE", nil
		}
		var step atomic.Int32
		r.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			n := step.Add(1)
			if n <= 3 {
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
							Name: "run_js",
							Args: map[string]any{
								"code": fmt.Sprintf("await click(%d, %d); return true;", 100+n*150, 100+n*100),
							},
						}}},
					}}},
				}, nil
			}
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{
					Role:  genai.RoleModel,
					Parts: []*genai.Part{genai.NewPartFromText("Done clicking.")},
				}}},
			}, nil
		}

		res, err := r.RunTurnWithOptions(context.Background(), "Click three times", TurnOptions{})
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if res.Text != "Done clicking." {
			t.Fatalf("res.Text = %q, want %q", res.Text, "Done clicking.")
		}
		if !gotFastAudit.Load() {
			t.Fatal("expected fast_audit=true on short 3-step turn with no Canvas plan")
		}
		if gotBudget < 4500*time.Millisecond {
			t.Fatalf("fastAudit supCtx budget = %s, want ~5.5s (not 2.5s)", gotBudget)
		}
	})

	// 2. Open Canvas checklist items upgrade completion audit to longHorizonAudit (~8.7s) and populate PendingPlanSteps.
	t.Run("open_canvas_items_trigger_long_horizon_audit", func(t *testing.T) {
		t.Parallel()
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 160, 100, makeTestPatternJPEG(t, 160, 100, 2))
		bridge := &fakePlannerBridge{}
		exec := actions.NewExecutor(actions.Config{
			Bridge: bridge,
			Safety: safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
		})
		var (
			gotBudget    time.Duration
			gotFastAudit = true
			sawAudit     atomic.Bool
		)
		r := NewPlanner(Config{
			Executor: exec,
			Mailbox:  mb,
			OnDebugEvent: func(kind string, detail map[string]any, _ []byte, _ int64) {
				if kind == "supervisor_audit" {
					sawAudit.Store(true)
					if fa, ok := detail["fast_audit"].(bool); ok {
						gotFastAudit = fa
					}
				}
			},
		})
		r.skipSettleDelayInTest = true
		t.Cleanup(r.CloseJSCanvas)

		var openItemsDuringAudit int
		r.supervisorFn = func(ctx context.Context, _ string, _ string, _ []byte, _ string) (string, error) {
			openItemsDuringAudit = r.canvasOpenItemCount("Do two parts", false)
			if dl, ok := ctx.Deadline(); ok {
				gotBudget = time.Until(dl)
			}
			return "COMPLETE", nil
		}
		var step atomic.Int32
		r.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			if step.Add(1) == 1 {
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
							Name: "run_js",
							Args: map[string]any{
								"code": "// PLAN: Two parts\n// [ ] Part A\n// [ ] Part B\nawait click(150, 150);\nreturn true;",
							},
						}}},
					}}},
				}, nil
			}
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{
					Role:  genai.RoleModel,
					Parts: []*genai.Part{genai.NewPartFromText("Wrapped up.")},
				}}},
			}, nil
		}

		res, err := r.RunTurnWithOptions(context.Background(), "Do two parts", TurnOptions{})
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if !sawAudit.Load() {
			t.Fatal("expected completion audit to run when Canvas has open checklist items")
		}
		if openItemsDuringAudit != 2 {
			t.Fatalf("openItemsDuringAudit = %d, want 2", openItemsDuringAudit)
		}
		if gotFastAudit {
			t.Fatal("expected fast_audit=false (longHorizonAudit=true) when Canvas has open checklist items")
		}
		if gotBudget < 7500*time.Millisecond {
			t.Fatalf("longHorizonAudit supCtx budget = %s, want ~8.7s", gotBudget)
		}
		if res.PendingPlanSteps != 0 {
			t.Fatalf(
				"res.PendingPlanSteps = %d, want 0 after verified turn completion retires non-watch plan",
				res.PendingPlanSteps,
			)
		}
		if got := r.PeekJSCanvas().ActivePlanHeader(); got != "" {
			t.Fatalf("ActivePlanHeader() = %q, want empty after verified turn completion", got)
		}
	})
}

func TestCompletedTurnRetiresNonWatchCanvasPlanAndQuestionOnlySkipsAudit(t *testing.T) {
	t.Parallel()

	mb := NewFrameMailbox()
	_, _ = mb.Update(1, 160, 100, makeTestPatternJPEG(t, 160, 100, 3))
	bridge := &fakePlannerBridge{}
	exec := actions.NewExecutor(actions.Config{
		Bridge: bridge,
		Safety: safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
	})
	sc := NewSessionContext()
	r := NewPlanner(Config{
		Executor:       exec,
		Mailbox:        mb,
		SessionContext: sc,
	})
	r.skipSettleDelayInTest = true
	t.Cleanup(r.CloseJSCanvas)

	var auditCalls atomic.Int32
	r.supervisorFn = func(_ context.Context, mode string, _ string, _ []byte, _ string) (string, error) {
		if mode == "audit" {
			auditCalls.Add(1)
			return "COMPLETE", nil
		}
		return "OK", nil
	}

	// (a) Completed turn with non-watch unticked items + // NOTE: + store() retires the
	// Canvas plan on verified completion while preserving // NOTE: and store().
	var step atomic.Int32
	r.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
		if step.Add(1) == 1 {
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{
					Role: genai.RoleModel,
					Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
						Name: "run_js",
						Args: map[string]any{
							"code": "// PLAN: Ship release\n// [ ] Tag build\n// NOTE: Release owner is Alice\nstore(\"ver\", \"2.1\");\nawait click(120, 120);\nreturn true;",
						},
					}}},
				}}},
			}, nil
		}
		return &genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{{Content: &genai.Content{
				Role:  genai.RoleModel,
				Parts: []*genai.Part{genai.NewPartFromText("Release shipped.")},
			}}},
		}, nil
	}

	res1, err := r.RunTurnWithOptions(context.Background(), "Ship release", TurnOptions{})
	if err != nil {
		t.Fatalf("turn 1 RunTurnWithOptions: %v", err)
	}
	if !res1.CompletedNormally || res1.PendingPlanSteps != 0 {
		t.Fatalf("turn 1 result = %+v, want CompletedNormally=true PendingPlanSteps=0", res1)
	}
	if got := r.PeekJSCanvas().ActivePlanHeader(); got != "" {
		t.Fatalf("expected non-watch plan retired on verified completion, got %q", got)
	}
	if got := sc.Snapshot().ActiveGoal; got != "" {
		t.Fatalf("expected SessionContext ActiveGoal cleared, got %q", got)
	}
	if snap := r.PeekJSCanvas().StoreSnapshot(); snap["ver"] != "2.1" {
		t.Fatalf("expected store() preserved after turn_complete plan retirement, got %+v", snap)
	}
	if promptCtx := r.PeekJSCanvas().RenderDocument(2000); !strings.Contains(promptCtx, "Release owner is Alice") {
		t.Fatalf("expected // NOTE: preserved after turn_complete plan retirement, got:\n%s", promptCtx)
	}

	// (b) Even if an older Canvas plan with open items exists, a QuestionOnly turn
	// ("What time is it?") runs 0 supervisor audits.
	if _, err := r.JSCanvas().RunOneShot(context.Background(), jscanvas.BlockSpec{
		Producer: jscanvas.ProducerPlanner,
		Goal:     "Old paused task",
		Code:     "// PLAN: Old paused task\n// [ ] Step 1\n// [ ] Step 2\nreturn true;",
	}); err != nil {
		t.Fatalf("seed older plan: %v", err)
	}
	auditCalls.Store(0)
	r.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
		return &genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{{Content: &genai.Content{
				Role:  genai.RoleModel,
				Parts: []*genai.Part{genai.NewPartFromText("It is 3:00 PM.")},
			}}},
		}, nil
	}
	res2, err := r.RunTurnWithOptions(context.Background(), "What time is it?", TurnOptions{QuestionOnly: true})
	if err != nil {
		t.Fatalf("turn 2 RunTurnWithOptions: %v", err)
	}
	if res2.Text != "It is 3:00 PM." {
		t.Fatalf("turn 2 text = %q, want %q", res2.Text, "It is 3:00 PM.")
	}
	if got := auditCalls.Load(); got != 0 {
		t.Fatalf("QuestionOnly turn ran %d supervisor audits, want 0", got)
	}
}

func TestOpenCanvasItemsSkipDecisionsPrescreenAndInvokeFullAudit(t *testing.T) {
	t.Parallel()

	var prescreenCalls atomic.Int32
	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var body struct {
			Questions map[string]any `json:"questions"`
		}
		_ = json.NewDecoder(req.Body).Decode(&body)
		if body.Questions["task_complete"] != nil {
			prescreenCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(
				[]byte(
					`{"answers":{"on_track":{"noul":0.99},"task_complete":{"noul":0.99},"needs_deep_supervisor":{"noul":0.01},"awaiting_user_input":{"noul":0.01}}}`,
				),
			)
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer decSrv.Close()

	mb := NewFrameMailbox()
	_, _ = mb.Update(1, 160, 100, makeTestPatternJPEG(t, 160, 100, 4))
	bridge := &fakePlannerBridge{}
	exec := actions.NewExecutor(actions.Config{
		Bridge: bridge,
		Safety: safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
	})
	r := NewPlanner(Config{
		Executor:        exec,
		Mailbox:         mb,
		DecisionsClient: decisions.NewClient(decisions.Config{APIKey: "k", Endpoint: decSrv.URL}),
	})
	r.skipSettleDelayInTest = true
	t.Cleanup(r.CloseJSCanvas)

	var fullAuditCalls atomic.Int32
	r.supervisorFn = func(_ context.Context, mode string, _ string, _ []byte, _ string) (string, error) {
		if mode == "audit" {
			fullAuditCalls.Add(1)
			return "COMPLETE", nil
		}
		return "OK", nil
	}
	var step atomic.Int32
	r.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
		if step.Add(1) == 1 {
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{
					Role: genai.RoleModel,
					Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
						Name: "run_js",
						Args: map[string]any{
							"code": "// PLAN: Update form\n// [ ] Fill name\n// [ ] Submit\nawait click(180, 180);\nreturn true;",
						},
					}}},
				}}},
			}, nil
		}
		return &genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{{Content: &genai.Content{
				Role:  genai.RoleModel,
				Parts: []*genai.Part{genai.NewPartFromText("Form updated.")},
			}}},
		}, nil
	}

	if _, err := r.RunTurnWithOptions(context.Background(), "Update form", TurnOptions{}); err != nil {
		t.Fatalf("RunTurnWithOptions: %v", err)
	}
	if got := prescreenCalls.Load(); got != 0 {
		t.Fatalf("Decisions prescreen called %d times with open Canvas items, want 0", got)
	}
	if got := fullAuditCalls.Load(); got != 1 {
		t.Fatalf("full generative supervisor audit called %d times, want 1", got)
	}
}

func TestSupervisorContinueVetoExpandsStepBudgetTo48(t *testing.T) {
	t.Setenv("ADK_COMPUTER_USE_MAX_STEPS", "")

	mb := NewFrameMailbox()
	_, _ = mb.Update(1, 160, 100, makeTestPatternJPEG(t, 160, 100, 6))
	bridge := &fakePlannerBridge{}
	exec := actions.NewExecutor(actions.Config{
		Bridge: bridge,
		Safety: safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
	})
	r := NewPlanner(Config{
		Executor: exec,
		Mailbox:  mb,
	})
	r.skipSettleDelayInTest = true
	t.Cleanup(r.CloseJSCanvas)

	var auditCalls atomic.Int32
	r.supervisorFn = func(_ context.Context, mode string, _ string, _ []byte, _ string) (string, error) {
		if mode != "audit" {
			return "OK", nil
		}
		if auditCalls.Add(1) == 1 {
			return "CONTINUE: Keep inspecting until all rows are verified.", nil
		}
		return "COMPLETE", nil
	}

	var step atomic.Int32
	r.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
		n := step.Add(1)
		switch {
		case n == 1:
			// Single mutation + open Canvas item -> forces audit on step 2 while keeping MutatingSteps == 1 (< 4).
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{
					Role: genai.RoleModel,
					Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
						Name: "run_js",
						Args: map[string]any{
							"code": "// PLAN: Verify rows\n// [ ] Check all\nawait click(140, 140);\nreturn true;",
						},
					}}},
				}}},
			}, nil
		case n == 2:
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{
					Role:  genai.RoleModel,
					Parts: []*genai.Part{genai.NewPartFromText("Prematurely done.")},
				}}},
			}, nil
		case n <= 17:
			// Non-mutating sensing steps past plannerMaxSteps (16) so healthy-active auto-extend
			// (MutatingSteps >= 4) cannot fire — only the supervisor CONTINUE expansion allows reaching step 18.
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{
					Role: genai.RoleModel,
					Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
						Name: "run_js",
						Args: map[string]any{"code": fmt.Sprintf("const s = await state(); return %d;", n)},
					}}},
				}}},
			}, nil
		default:
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{
					Role:  genai.RoleModel,
					Parts: []*genai.Part{genai.NewPartFromText("All rows verified.")},
				}}},
			}, nil
		}
	}

	res, err := r.RunTurnWithOptions(context.Background(), "Verify rows", TurnOptions{})
	if err != nil {
		t.Fatalf("RunTurnWithOptions: %v", err)
	}
	if res.HitStepLimit {
		t.Fatalf(
			"expected supervisor CONTINUE veto to expand maxSteps to 48, but HitStepLimit=true at steps=%d",
			res.Steps,
		)
	}
	if res.Steps <= plannerMaxSteps {
		t.Fatalf("res.Steps = %d, want > %d", res.Steps, plannerMaxSteps)
	}
	if auditCalls.Load() < 2 {
		t.Fatalf("auditCalls = %d, want >= 2 (initial veto + final audit after step 16)", auditCalls.Load())
	}
}

func TestSupervisorAuditPromptVetoesPrematureDelegation(t *testing.T) {
	t.Parallel()
	sys, _ := buildSupervisorSystemAndUser("audit", "Enable dark mode", "")
	if !strings.Contains(
		sys,
		"tells the user to perform requested UI actions themselves instead of executing them on screen",
	) {
		t.Fatalf("expected audit prompt to veto premature UI delegation, got:\n%s", sys)
	}
}

func TestStaleStep1SayNotReturnedAfterLaterMutatingStepAndStepDone(t *testing.T) {
	t.Parallel()

	var step atomic.Int32
	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var body struct {
			Questions map[string]any `json:"questions"`
		}
		_ = json.NewDecoder(req.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		if body.Questions["step_done"] != nil {
			if step.Load() >= 2 {
				_, _ = w.Write(
					[]byte(
						`{"answers":{"step_done":{"noul":0.97},"goal_progress":{"score":2},"obstacle_visible":{"choice":"none","choice_probability":0.99}}}`,
					),
				)
				return
			}
			_, _ = w.Write(
				[]byte(
					`{"answers":{"step_done":{"noul":0.10},"goal_progress":{"score":1},"obstacle_visible":{"choice":"none","choice_probability":0.99}}}`,
				),
			)
			return
		}
		// Keep post_js_chokepoint and other probes neutral so Steps 1 & 2 both run.
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer decSrv.Close()

	mb := NewFrameMailbox()
	_, _ = mb.Update(1, 160, 100, makeTestPatternJPEG(t, 160, 100, 1))
	bridge := &fakePlannerBridge{}
	exec := actions.NewExecutor(actions.Config{
		Bridge: bridge,
		Safety: safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
	})
	r := NewPlanner(Config{
		Executor:        exec,
		Mailbox:         mb,
		DecisionsClient: decisions.NewClient(decisions.Config{APIKey: "k", Endpoint: decSrv.URL}),
	})
	r.skipSettleDelayInTest = true
	t.Cleanup(r.CloseJSCanvas)

	r.generateFn = func(ctx context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
		n := step.Add(1)
		switch n {
		case 1:
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{
					Role: genai.RoleModel,
					Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
						Name: "run_js",
						Args: map[string]any{
							"code": `await click(120, 120); await say("Opened Chrome."); return true;`,
						},
					}}},
				}}},
			}, nil
		case 2:
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{
					Role: genai.RoleModel,
					Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
						Name: "run_js",
						Args: map[string]any{"code": `await click(240, 240); return true;`},
					}}},
				}}},
			}, nil
		default:
			// Block until parallel step_done cancels Step 3.
			<-ctx.Done()
			return nil, ctx.Err()
		}
	}

	res, err := r.RunTurnWithOptions(context.Background(), "Open Chrome and click the report button", TurnOptions{})
	if err != nil {
		t.Fatalf("RunTurnWithOptions: %v", err)
	}
	if res.Text == "Opened Chrome." {
		t.Fatalf("stale Step-1 say() text leaked as final reply: %q", res.Text)
	}
	if res.Text != "Done." {
		t.Fatalf("res.Text = %q, want %q", res.Text, "Done.")
	}
}

func TestAbnormalStopsPreserveCanvasPlanAndAuditFailoverDegrades(t *testing.T) {
	t.Parallel()

	// 1. User yield (StoppedForYieldTurn / StoppedAbnormally) must NOT clear Canvas plan.
	mb := NewFrameMailbox()
	_, _ = mb.Update(1, 320, 200, makeTestPatternJPEG(t, 160, 100, 1))
	yieldBridge := &fakePlannerBridge{}
	execYield := actions.NewExecutor(actions.Config{
		Bridge: yieldBridge,
		Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
	})
	var paused atomic.Bool
	r := NewPlanner(Config{
		Mailbox:            mb,
		HostBridge:         yieldBridge,
		Executor:           execYield,
		SessionContext:     NewSessionContext(),
		IsHostSafetyPaused: paused.Load,
	})
	r.skipFastCleanAuditInTest = true
	r.skipSettleDelayInTest = true
	t.Cleanup(r.CloseJSCanvas)

	if res, err := r.JSCanvas().RunOneShot(context.Background(), jscanvas.BlockSpec{
		Producer: jscanvas.ProducerPlanner,
		Goal:     "Build deck",
		Code:     "// PLAN: Build deck\n// [ ] Slide 1\n// [ ] Slide 2\nlog('seeded');",
	}); err != nil || !res.OK {
		t.Fatalf("seed plan: err=%v res=%+v", err, res)
	}
	r.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
		paused.Store(true)
		return &genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{{Content: &genai.Content{
				Role: genai.RoleModel,
				Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
					Name: "run_js",
					Args: map[string]any{"title": "click", "code": "await click(100, 100);"},
				}}},
			}}},
		}, nil
	}
	if _, err := r.RunTurnWithOptions(context.Background(), "Build deck", TurnOptions{}); err != nil {
		t.Fatalf("RunTurnWithOptions(yield): %v", err)
	}
	if got := r.PeekJSCanvas().ActivePlanHeader(); got != "Build deck" {
		t.Fatalf("expected Canvas plan preserved on user yield, got %q", got)
	}
	if got := r.PeekJSCanvas().OpenItemCountForGoal("Build deck"); got != 2 {
		t.Fatalf("expected 2 open items preserved on user yield, got %d", got)
	}

	// 2. Supervisor audit failover on 504 gives lane 1 full 5.5s budget with Low+High fidelity.
	var cfgs []*genai.GenerateContentConfig
	var lane1Remaining time.Duration
	rSup := NewPlanner(Config{Mailbox: mb})
	rSup.generateFn = func(ctx context.Context, _ string, _ []*genai.Content, cfg *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
		cfgs = append(cfgs, cfg)
		if len(cfgs) == 1 {
			return nil, errors.New("Error 504, Message: Deadline expired, Status: DEADLINE_EXCEEDED")
		}
		if dl, ok := ctx.Deadline(); ok {
			lane1Remaining = time.Until(dl)
		}
		return &genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{{Content: &genai.Content{
				Role:  genai.RoleModel,
				Parts: []*genai.Part{genai.NewPartFromText("COMPLETE")},
			}}},
		}, nil
	}
	reply, _, err := rSup.callSupervisorDetailedWithMediumAudit(
		context.Background(),
		"audit",
		"Verify song",
		makeTestPatternJPEG(t, 160, 100, 2),
		"",
		false,
		false,
	)
	if err != nil || reply != "COMPLETE" {
		t.Fatalf("expected audit failover COMPLETE, got reply=%q err=%v", reply, err)
	}
	if len(cfgs) != 2 {
		t.Fatalf("expected 2 attempts (primary + failover), got %d", len(cfgs))
	}
	if lane1Remaining < 4*time.Second {
		t.Fatalf("expected audit failover lane 1 budget >= 4s (5.5s configured), got %v", lane1Remaining)
	}
	if cfgs[1].ThinkingConfig == nil || cfgs[1].ThinkingConfig.ThinkingLevel != genai.ThinkingLevelLow ||
		cfgs[1].MediaResolution != genai.MediaResolutionHigh {
		t.Fatalf(
			"expected audit failover Low+High fidelity, got thinking=%+v medRes=%q",
			cfgs[1].ThinkingConfig,
			cfgs[1].MediaResolution,
		)
	}
}

func TestMultiStepRunJSSayEarlyExitRunsSupervisorAuditAndContinuesOnVeto(t *testing.T) {
	t.Setenv("ADK_COMPUTER_USE_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_PLANNER_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_COMPLEX_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_START_COMPLEX", "")
	t.Setenv("ADK_COMPUTER_USE_FLASH_LITE_MIDDLE", "")

	t.Run("helium_early_exit_vetoes_and_continues", func(t *testing.T) {
		r, _ := newFlashLiteMiddleTestPlanner(t, true)
		r.skipFastCleanAuditInTest = false

		var (
			auditCalls  atomic.Int32
			step        atomic.Int32
			sawVetoNote atomic.Bool
		)
		r.supervisorFn = func(_ context.Context, mode, _ string, _ []byte, ctxBlock string) (string, error) {
			if mode == "audit" {
				n := auditCalls.Add(1)
				if n == 1 {
					if !strings.Contains(ctxBlock, "Prematurely finished.") {
						t.Errorf("first audit missing proposed summary in ctxBlock:\n%s", ctxBlock)
					}
					return "CONTINUE: Model selector still shows the previous model — select the requested option before finishing.", nil
				}
				return "COMPLETE", nil
			}
			return "OK", nil
		}
		r.generateFn = func(_ context.Context, _ string, contents []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			n := step.Add(1)
			switch n {
			case 1, 2:
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
							Name: "run_js",
							Args: map[string]any{"code": fmt.Sprintf("await click(%d, 120);", n*120)},
						}}},
					}}},
				}, nil
			case 3:
				// 3rd mutating step attempts run_js say() + done() early_exit.
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
							Name: "run_js",
							Args: map[string]any{
								"code": `await click(360, 120); await say("Prematurely finished."); done("Done");`,
								"done": true,
							},
						}}},
					}}},
				}, nil
			default:
				for _, c := range contents {
					for _, p := range c.Parts {
						if strings.Contains(
							p.Text,
							"[SUPERVISOR AUDIT VETO]: Model selector still shows the previous model",
						) {
							sawVetoNote.Store(true)
						}
					}
				}
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
							Name: "run_js",
							Args: map[string]any{
								"code": `await click(480, 120); await say("Selected the requested model and finished."); done("Done");`,
								"done": true,
							},
						}}},
					}}},
				}, nil
			}
		}

		res, err := r.RunTurnWithOptions(
			context.Background(),
			"Switch tab and pick the requested model",
			TurnOptions{StartComplex: true},
		)
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if !res.CompletedNormally {
			t.Fatalf("expected CompletedNormally=true, got %+v", res)
		}
		if auditCalls.Load() < 2 {
			t.Fatalf("auditCalls = %d, want >= 2 (initial early_exit veto + final audit)", auditCalls.Load())
		}
		if !sawVetoNote.Load() {
			t.Fatal("expected Step 4 to receive [SUPERVISOR AUDIT VETO] note before finishing")
		}
		if res.Steps != 4 {
			t.Fatalf("res.Steps = %d, want 4 (veto on step 3 must continue to step 4)", res.Steps)
		}
		if res.SupervisorVetoes != 1 {
			t.Fatalf("res.SupervisorVetoes = %d, want 1", res.SupervisorVetoes)
		}
		if res.Text != "Selected the requested model and finished." {
			t.Fatalf("res.Text = %q, want Step 4 grounded reply", res.Text)
		}
	})

	t.Run("flash_lite_post_js_done_vetoes_and_escalates_to_helium", func(t *testing.T) {
		decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			var body struct {
				Questions map[string]any `json:"questions"`
			}
			_ = json.NewDecoder(req.Body).Decode(&body)
			w.Header().Set("Content-Type", "application/json")
			if body.Questions["kind"] != nil {
				_, _ = w.Write(
					[]byte(
						`{"answers":{"kind":{"choice":"stop_done","confidence":0.95,"probabilities":{"stop_done":0.95}},"is_risky":{"noul":0.01},"needs_verbal_answer":{"noul":0.01}}}`,
					),
				)
				return
			}
			if body.Questions["goal_visibly_achieved"] != nil {
				_, _ = w.Write(
					[]byte(
						`{"answers":{"goal_visibly_achieved":{"noul":0.95},"action_missed_or_no_effect":{"noul":0.02},"needs_stronger_model":{"noul":0.02}}}`,
					),
				)
				return
			}
			_, _ = w.Write([]byte(`{"answers":{}}`))
		}))
		defer decSrv.Close()

		r, _ := newFlashLiteMiddleTestPlanner(t, true)
		r.cfg.DecisionsClient = decisions.NewClient(decisions.Config{APIKey: "test-key", Endpoint: decSrv.URL})
		r.skipFastCleanAuditInTest = false

		var (
			auditCalls  atomic.Int32
			step        atomic.Int32
			sawVetoNote atomic.Bool
			models      []string
		)
		r.supervisorFn = func(_ context.Context, mode, _ string, _ []byte, _ string) (string, error) {
			if mode == "audit" {
				if auditCalls.Add(1) == 1 {
					return "CONTINUE: Second toggle is still off — enable it before finishing.", nil
				}
				return "COMPLETE", nil
			}
			return "OK", nil
		}
		r.generateFn = func(_ context.Context, model string, contents []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			models = append(models, model)
			n := step.Add(1)
			switch n {
			case 1, 2:
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
							Name: "run_js",
							Args: map[string]any{"code": fmt.Sprintf("await click(%d, 120);", n*120)},
						}}},
					}}},
				}, nil
			case 3:
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
							Name: "run_js",
							Args: map[string]any{
								"code": `await click(360, 120); await say("All toggles enabled."); done("Done");`,
								"done": true,
							},
						}}},
					}}},
				}, nil
			default:
				for _, c := range contents {
					for _, p := range c.Parts {
						if strings.Contains(p.Text, "[SUPERVISOR AUDIT VETO]: Second toggle is still off") {
							sawVetoNote.Store(true)
						}
					}
				}
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
							Name: "run_js",
							Args: map[string]any{
								"code": `await click(480, 120); await say("Both toggles are now enabled."); done("Done");`,
								"done": true,
							},
						}}},
					}}},
				}, nil
			}
		}

		res, err := r.RunTurnWithOptions(context.Background(), "Enable both toggles in settings", TurnOptions{})
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if !res.CompletedNormally || res.Steps != 4 || res.SupervisorVetoes != 1 {
			t.Fatalf("unexpected TurnResult: %+v", res)
		}
		if !sawVetoNote.Load() {
			t.Fatal("expected Step 4 to receive [SUPERVISOR AUDIT VETO] note")
		}
		if len(models) < 4 || models[0] != FlashLiteMiddleModel || models[3] != DefaultComplexModel {
			t.Fatalf(
				"expected escalation %s -> %s after early_exit supervisor veto, got models=%v",
				FlashLiteMiddleModel,
				DefaultComplexModel,
				models,
			)
		}
	})
}

func TestSupervisorContinueVetoExtendsNearExpiredTurnDeadline(t *testing.T) {
	t.Run("tools_empty_audit_veto_extends_deadline", func(t *testing.T) {
		r, _ := newFlashLiteMiddleTestPlanner(t, true)
		r.skipFastCleanAuditInTest = false
		r.turnTimeoutOverride = 140 * time.Millisecond

		var (
			step               atomic.Int32
			auditCalls         atomic.Int32
			recoveryRemaining  time.Duration
			recoveryRanAfterT0 time.Duration
		)
		turnStart := time.Now()
		r.supervisorFn = func(_ context.Context, mode, _ string, _ []byte, _ string) (string, error) {
			if mode == "audit" {
				if auditCalls.Add(1) == 1 {
					time.Sleep(60 * time.Millisecond)
					return "CONTINUE: Click the final Save button before finishing.", nil
				}
				return "COMPLETE", nil
			}
			return "OK", nil
		}
		r.generateFn = func(ctx context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			n := step.Add(1)
			switch n {
			case 1:
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
							Name: "run_js",
							Args: map[string]any{
								"code": "// PLAN: Save changes\n// [ ] Click Save\nawait click(140, 140);",
							},
						}}},
					}}},
				}, nil
			case 2:
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role:  genai.RoleModel,
						Parts: []*genai.Part{genai.NewPartFromText("Almost done.")},
					}}},
				}, nil
			case 3:
				// Sleep past original 140ms turnDeadline; only the supervisor_veto deadline extension lets step 3+4 succeed.
				time.Sleep(110 * time.Millisecond)
				recoveryRanAfterT0 = time.Since(turnStart)
				if dl, ok := ctx.Deadline(); ok {
					recoveryRemaining = time.Until(dl)
				}
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
							Name: "run_js",
							Args: map[string]any{"code": "// [x] #a1\nawait click(260, 140);"},
						}}},
					}}},
				}, nil
			default:
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role:  genai.RoleModel,
						Parts: []*genai.Part{genai.NewPartFromText("Saved.")},
					}}},
				}, nil
			}
		}

		res, err := r.RunTurnWithOptions(context.Background(), "Save changes", TurnOptions{StartComplex: true})
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if !res.CompletedNormally || res.HitStepLimit || res.Cancelled {
			t.Fatalf("expected extended deadline to complete cleanly, got res=%+v", res)
		}
		if recoveryRanAfterT0 <= 140*time.Millisecond {
			t.Fatalf("expected recovery step to run past initial 140ms deadline, ran at %v", recoveryRanAfterT0)
		}
		if recoveryRemaining < 5*time.Second {
			t.Fatalf("expected recovery step ctx deadline extended (>=5s), got %v", recoveryRemaining)
		}
		if res.SupervisorVetoes != 1 {
			t.Fatalf("res.SupervisorVetoes = %d, want 1", res.SupervisorVetoes)
		}
	})

	t.Run("early_exit_audit_veto_extends_deadline", func(t *testing.T) {
		r, _ := newFlashLiteMiddleTestPlanner(t, true)
		r.skipFastCleanAuditInTest = false
		r.turnTimeoutOverride = 160 * time.Millisecond

		var (
			step               atomic.Int32
			auditCalls         atomic.Int32
			recoveryRemaining  time.Duration
			recoveryRanAfterT0 time.Duration
		)
		turnStart := time.Now()
		r.supervisorFn = func(_ context.Context, mode, _ string, _ []byte, _ string) (string, error) {
			if mode == "audit" {
				if auditCalls.Add(1) == 1 {
					time.Sleep(60 * time.Millisecond)
					return "CONTINUE: Toggle the remaining switch before finishing.", nil
				}
				return "COMPLETE", nil
			}
			return "OK", nil
		}
		r.generateFn = func(ctx context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			n := step.Add(1)
			switch n {
			case 1, 2:
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
							Name: "run_js",
							Args: map[string]any{"code": fmt.Sprintf("await click(%d, 140);", 100+n*80)},
						}}},
					}}},
				}, nil
			case 3:
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
							Name: "run_js",
							Args: map[string]any{
								"code": `await click(340, 140); await say("All toggled."); done("Done");`,
								"done": true,
							},
						}}},
					}}},
				}, nil
			default:
				time.Sleep(130 * time.Millisecond)
				recoveryRanAfterT0 = time.Since(turnStart)
				if dl, ok := ctx.Deadline(); ok {
					recoveryRemaining = time.Until(dl)
				}
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
							Name: "run_js",
							Args: map[string]any{
								"code": `await click(420, 140); await say("Remaining switch toggled."); done("Done");`,
								"done": true,
							},
						}}},
					}}},
				}, nil
			}
		}

		res, err := r.RunTurnWithOptions(
			context.Background(),
			"Toggle all three switches",
			TurnOptions{StartComplex: true},
		)
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if !res.CompletedNormally || res.HitStepLimit || res.Cancelled {
			t.Fatalf("expected extended deadline on early_exit veto to complete cleanly, got res=%+v", res)
		}
		if recoveryRanAfterT0 <= 160*time.Millisecond {
			t.Fatalf("expected recovery step to run past initial 160ms deadline, ran at %v", recoveryRanAfterT0)
		}
		if recoveryRemaining < 5*time.Second {
			t.Fatalf("expected recovery step ctx deadline extended (>=5s), got %v", recoveryRemaining)
		}
		if res.SupervisorVetoes != 1 {
			t.Fatalf("res.SupervisorVetoes = %d, want 1", res.SupervisorVetoes)
		}
	})
}

func TestPostSettleDecisionTickSkippedWhenPrivacyPaused(t *testing.T) {
	var postSettleDecCalls atomic.Int32
	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "post-settle visual verification tick") {
			postSettleDecCalls.Add(1)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"answers": map[string]any{
				"kind": map[string]any{
					"choice":        "done",
					"confidence":    0.95,
					"probabilities": map[string]float64{"done": 0.95},
				},
				"is_risky":            map[string]any{"noul": 0.01},
				"needs_verbal_answer": map[string]any{"noul": 0.01},
			},
		})
	}))
	defer decSrv.Close()

	runCase := func(t *testing.T, pauseBeforeExit bool) (int32, int32) {
		t.Helper()
		postSettleDecCalls.Store(0)
		r, _ := newFlashLiteMiddleTestPlanner(t, true)
		r.skipFastCleanAuditInTest = false
		r.cfg.DecisionsClient = decisions.NewClient(decisions.Config{Endpoint: decSrv.URL, APIKey: "test-key"})

		var (
			step          atomic.Int32
			auditSupCalls atomic.Int32
		)
		r.supervisorFn = func(_ context.Context, mode, _ string, _ []byte, _ string) (string, error) {
			if mode == "audit" {
				auditSupCalls.Add(1)
				return "COMPLETE", nil
			}
			return "OK", nil
		}
		r.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			n := step.Add(1)
			switch n {
			case 1:
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
							Name: "run_js",
							Args: map[string]any{"code": `await drag(120, 120, 260, 220);`},
						}}},
					}}},
				}, nil
			case 2:
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
							Name: "run_js",
							Args: map[string]any{"code": `await click(300, 180);`},
						}}},
					}}},
				}, nil
			default:
				if pauseBeforeExit {
					r.cfg.SessionContext.UpdateWorkspace("1Password", "com.1password.1password", "", true)
				}
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
							Name: "run_js",
							Args: map[string]any{
								"code": `await click(360, 180); await say("Moved card."); done();`,
								"done": true,
							},
						}}},
					}}},
				}, nil
			}
		}

		res, err := r.RunTurnWithOptions(
			context.Background(),
			"Drag the card to the new column",
			TurnOptions{StartComplex: true},
		)
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if !res.CompletedNormally {
			t.Fatalf("expected CompletedNormally=true, got res=%+v", res)
		}
		return postSettleDecCalls.Load(), auditSupCalls.Load()
	}

	gotDecPaused, gotSupPaused := runCase(t, true)
	if gotDecPaused != 0 || gotSupPaused != 0 {
		t.Fatalf(
			"expected 0 post-settle Decisions and 0 Supervisor audit calls while PrivacyPaused, got decisions=%d supervisor=%d",
			gotDecPaused,
			gotSupPaused,
		)
	}

	gotDecNormal, gotSupNormal := runCase(t, false)
	if gotSupNormal == 0 {
		t.Fatalf(
			"control run (PrivacyPaused=false) expected post-settle Supervisor Vision audit call, got decisions=%d supervisor=%d",
			gotDecNormal,
			gotSupNormal,
		)
	}
	if gotDecNormal != 0 {
		t.Fatalf(
			"control run (PrivacyPaused=false) with Vision Supervisor audit enabled should skip blind post-settle Decisions call, got decisions=%d supervisor=%d",
			gotDecNormal,
			gotSupNormal,
		)
	}
}

func TestEarlyExitAuditRunsOnEscalatedSingleMutationAndSkipsCleanFlashLite(t *testing.T) {
	t.Setenv("ADK_COMPUTER_USE_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_PLANNER_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_COMPLEX_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_START_COMPLEX", "")
	t.Setenv("ADK_COMPUTER_USE_FLASH_LITE_MIDDLE", "")

	t.Run("escalated_1_mutation_early_exit_audited_and_continues_on_veto", func(t *testing.T) {
		r, _ := newFlashLiteMiddleTestPlanner(t, true)
		r.skipFastCleanAuditInTest = false

		var (
			step       atomic.Int32
			auditCalls atomic.Int32
			mu         sync.Mutex
			seenModels []string
		)
		r.supervisorFn = func(_ context.Context, mode, _ string, _ []byte, _ string) (string, error) {
			if mode == "audit" {
				if auditCalls.Add(1) == 1 {
					return "CONTINUE: Page landed on a redirect — click the canonical article link.", nil
				}
				return "COMPLETE", nil
			}
			return "OK", nil
		}
		r.generateFn = func(_ context.Context, model string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			mu.Lock()
			seenModels = append(seenModels, model)
			mu.Unlock()
			switch step.Add(1) {
			case 1:
				// Non-mutating error on Flash-Lite triggers mid-turn escalation to Complex with 0 mutations.
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
							Name: "run_js",
							Args: map[string]any{"code": `throw new Error("target not visible yet");`},
						}}},
					}}},
				}, nil
			case 2:
				// Single-mutation escalated early_exit with say() must invoke supervisor (audit).
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
							Name: "run_js",
							Args: map[string]any{
								"code": `await click(240, 140); await say("Opened article."); done();`,
								"done": true,
							},
						}}},
					}}},
				}, nil
			default:
				// Recovery step after CONTINUE veto.
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
							Name: "run_js",
							Args: map[string]any{
								"code": `await click(360, 140); await say("Opened canonical article."); done();`,
								"done": true,
							},
						}}},
					}}},
				}, nil
			}
		}

		res, err := r.RunTurnWithOptions(context.Background(), "Open the canonical Wikipedia article", TurnOptions{})
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if !res.CompletedNormally || res.HitStepLimit || res.Cancelled {
			t.Fatalf("expected clean completion after veto recovery, got res=%+v", res)
		}
		if got := auditCalls.Load(); got != 2 {
			t.Fatalf("supervisor audit calls = %d, want 2 (initial veto + final complete)", got)
		}
		if res.SupervisorVetoes != 1 {
			t.Fatalf("res.SupervisorVetoes = %d, want 1", res.SupervisorVetoes)
		}
		if got := step.Load(); got != 3 {
			t.Fatalf("planner steps = %d, want 3", got)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(seenModels) < 2 || seenModels[0] != FlashLiteMiddleModel || seenModels[1] != DefaultComplexModel {
			t.Fatalf("expected escalation %s -> %s, got %v", FlashLiteMiddleModel, DefaultComplexModel, seenModels)
		}
	})

	t.Run("clean_1_mutation_flash_lite_early_exit_skips_audit", func(t *testing.T) {
		decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"answers": map[string]any{
					"kind": map[string]any{
						"choice":        "done",
						"confidence":    0.96,
						"probabilities": map[string]float64{"done": 0.96},
					},
					"is_risky":            map[string]any{"noul": 0.01},
					"needs_verbal_answer": map[string]any{"noul": 0.01},
					"achieved":            map[string]any{"noul": 0.96},
					"missed":              map[string]any{"noul": 0.02},
					"needs_stronger":      map[string]any{"noul": 0.01},
				},
			})
		}))
		defer decSrv.Close()

		r, _ := newFlashLiteMiddleTestPlanner(t, true)
		r.skipFastCleanAuditInTest = false
		r.cfg.DecisionsClient = decisions.NewClient(decisions.Config{Endpoint: decSrv.URL, APIKey: "test-key"})

		var (
			step       atomic.Int32
			auditCalls atomic.Int32
		)
		r.supervisorFn = func(_ context.Context, mode, _ string, _ []byte, _ string) (string, error) {
			if mode == "audit" {
				auditCalls.Add(1)
				return "COMPLETE", nil
			}
			return "OK", nil
		}
		r.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			step.Add(1)
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{
					Role: genai.RoleModel,
					Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
						Name: "run_js",
						Args: map[string]any{
							"code": `await click(240, 140); await say("Switched tab."); done();`,
							"done": true,
						},
					}}},
				}}},
			}, nil
		}

		res, err := r.RunTurnWithOptions(context.Background(), "Click the Settings tab", TurnOptions{})
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if !res.CompletedNormally {
			t.Fatalf("expected CompletedNormally=true, got res=%+v", res)
		}
		if got := step.Load(); got != 1 {
			t.Fatalf("clean 1-mutation Flash-Lite turn steps = %d, want 1 (early_exit)", got)
		}
		if got := auditCalls.Load(); got != 0 {
			t.Fatalf("clean 1-mutation Flash-Lite turn must skip supervisor audit, got %d calls", got)
		}
	})
}

type failingBrowserActorInspector struct {
	fakeBrowserActorInspector
}

func (f *failingBrowserActorInspector) ExecuteDOMBatch(
	_ context.Context,
	_ int,
	ops []cdp.BrowserActOp,
) (cdp.BrowserActResult, error) {
	return cdp.BrowserActResult{OK: false, Total: len(ops), Error: "element not found"}, errors.New("element not found")
}

func TestCodeModeHostToolTurnEngineRegressions(t *testing.T) {
	t.Run("H1_failed_browserAct_with_done_continues_turn", func(t *testing.T) {
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 320, 200, makeTestJPEG(t, 320, 200, 1))
		bridge := &fakePlannerBridge{}
		exec := actions.NewExecutor(actions.Config{
			Bridge: bridge,
			Safety: safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
		})
		bi := &failingBrowserActorInspector{}
		r := NewPlanner(Config{Mailbox: mb, Executor: exec, HostBridge: bridge})
		r.supervisorFn = func(_ context.Context, _, _ string, _ []byte, _ string) (string, error) {
			return "COMPLETE", nil
		}
		var steps atomic.Int32
		r.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			n := steps.Add(1)
			if n == 1 {
				return &genai.GenerateContentResponse{Candidates: []*genai.Candidate{{Content: &genai.Content{
					Role: genai.RoleModel,
					Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
						Name: "run_js",
						Args: map[string]any{
							"code": `await browserAct([{ op: "click", text: "Submit" }]); await say("Submitted."); done();`,
							"done": true,
						},
					}}},
				}}}}, nil
			}
			return &genai.GenerateContentResponse{Candidates: []*genai.Candidate{{Content: &genai.Content{
				Role:  genai.RoleModel,
				Parts: []*genai.Part{genai.NewPartFromText("Retried after failure.")},
			}}}}, nil
		}
		res, err := r.RunTurnWithOptions(context.Background(), "Submit the form", TurnOptions{
			BrowserInspector: bi,
		})
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if steps.Load() < 2 {
			t.Fatalf(
				"H1: failed browserAct + done() must not terminate turn on step 1 (steps=%d res=%+v)",
				steps.Load(),
				res,
			)
		}
	})

	t.Run("H1_say_plus_runShell_does_not_early_exit", func(t *testing.T) {
		if jsSayImpliesTurnDone(jscanvas.BlockResult{
			OK:           true,
			Spoken:       []string{"Running the script now."},
			UsedRunShell: true,
		}, false) {
			t.Fatal("H1: jsSayImpliesTurnDone must be false when block ran runShell")
		}
	})

	t.Run("R2_handoff_keeps_host_tool_output_and_doc_ids", func(t *testing.T) {
		res := jscanvas.BlockResult{
			OK:           true,
			Status:       jscanvas.StatusDone,
			UsedRunShell: true,
			ModelResult: map[string]any{
				"ok": true, "exit_code": 0, "stdout": "alice@example.com 4096 2024-01-15 10:30", "doc_id": "doc#1",
			},
			Result:    map[string]any{"ok": true, "stdout": "[REDACTED]"},
			ModelLogs: []string{"raw alice@example.com line"},
			Logs:      []string{"raw [REDACTED] line"},
		}
		out, _, _ := formatJSBlockToolResponse(res, "")
		if hostOut, _ := out["host_tool_output"].(bool); !hostOut {
			t.Fatalf("expected host_tool_output marker, got %v", out)
		}
		if logs, _ := out["logs"].([]string); len(logs) != 1 || !strings.Contains(logs[0], "alice@example.com") {
			t.Fatalf("R2-2: model must get unscrubbed logs, got %#v", out["logs"])
		}
		detail := hostToolOutputForHandoff(out)
		if !strings.Contains(detail, "alice@example.com 4096 2024-01-15 10:30") || !strings.Contains(detail, "doc#1") {
			t.Fatalf("R2-3: handoff dropped shell output or doc id: %q", detail)
		}
		// Round 3: step() output survives handoff and the steps total is bounded.
		big := strings.Repeat("x", 6000)
		stepRes := jscanvas.BlockResult{OK: true, Status: jscanvas.StatusDone, UsedRunShell: true, ModelResult: "ok"}
		for i := 0; i < 32; i++ {
			stepRes.ModelSteps = append(
				stepRes.ModelSteps,
				jscanvas.StepTrace{
					Name:   fmt.Sprintf("read%d", i),
					OK:     true,
					Result: map[string]any{"stdout": fmt.Sprintf("marker%d %s", i, big)},
				},
			)
		}
		stepOut, _, _ := formatJSBlockToolResponse(stepRes, "")
		rawSteps, _ := json.Marshal(stepOut["steps"])
		if len(rawSteps) > maxJSHostStepsTotalBytes+maxJSHostStepResultBytes {
			t.Fatalf("steps total must be bounded, got %d bytes", len(rawSteps))
		}
		if n, _ := stepOut["steps_omitted"].(int); n == 0 {
			t.Fatalf("expected steps_omitted when the total budget cuts steps, got %v", stepOut["steps_omitted"])
		}
		if d := hostToolOutputForHandoff(
			stepOut,
		); !strings.Contains(d, "steps_newest_first=") ||
			!strings.Contains(d, "marker31") {
			t.Fatalf("handoff must keep the newest step() output, got %.200q", d)
		}
		// Round 4: a long log line is clipped, never dropped whole.
		logs, cut := capLines([]string{"app=Files", strings.Repeat("c", 6000)}, maxJSLogBytes)
		if !cut || len(logs) != 2 || logs[0] != "app=Files" || len(logs[1]) < 400 {
			t.Fatalf("capLines must keep every line and clip the long one, got %d lines cut=%v", len(logs), cut)
		}
		contents := []*genai.Content{
			{Role: genai.RoleUser, Parts: []*genai.Part{genai.NewPartFromFunctionResponse("run_js", out)}},
		}
		if ids := collectDocIDsInContents(contents); !ids["doc#1"] {
			t.Fatalf("R2-3: collectDocIDsInContents must find nested doc id, got %v", ids)
		}
		if got := hostToolOutputForHandoff(map[string]any{"ok": true, "result": "x"}); got != "" {
			t.Fatalf("plain GUI blocks must not add handoff detail, got %q", got)
		}
	})

	t.Run("R2_failed_host_tool_reports_reason_and_calls", func(t *testing.T) {
		res := jscanvas.BlockResult{
			OK:                 true,
			Status:             jscanvas.StatusDone,
			Done:               true,
			UsedRunShell:       true,
			HostToolFailed:     true,
			HadHostToolFailure: true,
			HostToolFailure:    &jscanvas.HostToolFailure{Op: "run_shell", ExitCode: 2, Stderr: "cp: cannot stat 'a'"},
			ActionTraces: []jscanvas.ActionTrace{
				{Seq: 1, Op: "run_shell", Target: `shell="cp a b" exit=2`, OK: false, Status: "ok"},
			},
		}
		out, _, _ := formatJSBlockToolResponse(res, "")
		if okVal, _ := out["ok"].(bool); okVal {
			t.Fatalf("failed host tool with done() must report ok=false, got %v", out)
		}
		if _, has := out["done"]; has {
			t.Fatalf("failed host tool must drop done, got %v", out)
		}
		detail, _ := out["host_tool_error"].(map[string]any)
		if detail == nil || detail["exit_code"] != 2 || detail["stderr"] != "cp: cannot stat 'a'" {
			t.Fatalf("R2-5: expected host_tool_error with exit code and stderr, got %#v", out["host_tool_error"])
		}
		if _, has := out["calls"]; !has {
			t.Fatalf("R2-5: expected calls trace on host-tool failure, got %v", out)
		}
	})

	t.Run("H5_waitSeconds_attaches_fresh_frame_on_next_step", func(t *testing.T) {
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 320, 200, makeTestJPEG(t, 320, 200, 1))
		bridge := &fakeRunShellBridge{ack: actions.ActionAck{OK: true}}
		exec := actions.NewExecutor(actions.Config{
			Bridge: bridge,
			Safety: safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
		})
		r := NewPlanner(Config{Mailbox: mb, Executor: exec, HostBridge: bridge})
		r.waitSecondsSleepFn = func(_ context.Context, _ time.Duration) error {
			_, _ = mb.Update(2, 320, 200, makeTestJPEG(t, 320, 200, 2))
			return nil
		}
		r.supervisorFn = func(_ context.Context, _, _ string, _ []byte, _ string) (string, error) {
			return "COMPLETE", nil
		}
		var (
			steps          atomic.Int32
			step2JPEGCount int
		)
		r.generateFn = func(_ context.Context, _ string, contents []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			n := steps.Add(1)
			if n == 1 {
				return &genai.GenerateContentResponse{Candidates: []*genai.Candidate{{Content: &genai.Content{
					Role: genai.RoleModel,
					Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
						Name: "run_js",
						Args: map[string]any{"code": `await waitSeconds(1);`},
					}}},
				}}}}, nil
			}
			last := contents[len(contents)-1]
			for _, p := range last.Parts {
				if p != nil && p.InlineData != nil && strings.HasPrefix(p.InlineData.MIMEType, "image/") {
					step2JPEGCount++
				}
			}
			return &genai.GenerateContentResponse{Candidates: []*genai.Candidate{{Content: &genai.Content{
				Role:  genai.RoleModel,
				Parts: []*genai.Part{genai.NewPartFromText("Done waiting.")},
			}}}}, nil
		}
		if _, err := r.RunTurnWithOptions(context.Background(), "Wait for build to finish", TurnOptions{
			EnableRunShell: true,
		}); err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if step2JPEGCount == 0 {
			t.Fatal("H5: expected fresh screenshot attached on step after waitSeconds inside run_js")
		}
	})
}

type slowShellBridge struct {
	fakeRunShellBridge
	delay time.Duration
	done  atomic.Int32
}

func (b *slowShellBridge) SendAction(ctx context.Context, cmd protocol.ActionCommand) (actions.ActionAck, error) {
	if cmd.Kind == protocol.ActionRunShell {
		select {
		case <-time.After(b.delay):
			b.done.Add(1)
			return actions.ActionAck{OK: true, Stdout: "BUILD OK"}, nil
		case <-ctx.Done():
			return actions.ActionAck{}, ctx.Err()
		}
	}
	b.done.Add(1)
	return actions.ActionAck{OK: true}, nil
}

// TestCodeModeBlockOutlivesInitialTurnBudget locks in the round-3 review fix: a
// healthy run_js block that crosses the initial turn budget must finish and
// extend the budget, as top-level tools did, instead of being killed.
func TestCodeModeBlockOutlivesInitialTurnBudget(t *testing.T) {
	run := func(t *testing.T, code string, shell bool, budget, shellDelay time.Duration) (TurnResult, int32, int32) {
		t.Helper()
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 320, 200, makeTestJPEG(t, 320, 200, 1))
		bridge := &slowShellBridge{delay: shellDelay}
		exec := actions.NewExecutor(
			actions.Config{Bridge: bridge, Safety: safety.NewEngine(safety.EngineConfig{ChecksDisabled: true})},
		)
		r := NewPlanner(Config{Mailbox: mb, Executor: exec, HostBridge: bridge})
		t.Cleanup(r.CloseJSCanvas)
		r.turnTimeoutOverride = budget
		var steps atomic.Int32
		r.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			if steps.Add(1) == 1 {
				call := &genai.FunctionCall{Name: "run_js", Args: map[string]any{"code": code}}
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{
						{Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{{FunctionCall: call}}}},
					},
				}, nil
			}
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{
					{
						Content: &genai.Content{
							Role:  genai.RoleModel,
							Parts: []*genai.Part{genai.NewPartFromText("All finished.")},
						},
					},
				},
			}, nil
		}
		res, err := r.RunTurnWithOptions(
			context.Background(),
			"Run the build and tell me the result",
			TurnOptions{EnableRunShell: shell},
		)
		if err != nil {
			t.Fatalf("turn failed: %v", err)
		}
		return res, steps.Load(), bridge.done.Load()
	}

	t.Run("first_shell_call_longer_than_initial_budget", func(t *testing.T) {
		res, steps, hostDone := run(
			t,
			`const r = await runShell("make all", {timeout_s: 240}); return r.stdout;`,
			true,
			time.Second,
			2*time.Second,
		)
		if hostDone != 1 || steps < 2 || !res.CompletedNormally {
			t.Fatalf(
				"shell block must finish and the turn continue: hostDone=%d steps=%d completed=%v text=%q",
				hostDone,
				steps,
				res.CompletedNormally,
				res.Text,
			)
		}
	})

	t.Run("gui_sensing_loop_longer_than_initial_budget", func(t *testing.T) {
		// The budget only extends for sensing blocks of 5 s or more, so the loop runs about 6 s.
		code := `for (let i = 0; i < 12; i++) { await click(100 + i * 10, 100); await state(); await new Promise((r) => setTimeout(r, 500)); } return "played";`
		res, steps, hostDone := run(t, code, false, 3*time.Second, 0)
		if hostDone < 12 || steps < 2 || !res.CompletedNormally {
			t.Fatalf(
				"GUI block must finish all clicks and the turn continue: hostDone=%d steps=%d completed=%v text=%q",
				hostDone,
				steps,
				res.CompletedNormally,
				res.Text,
			)
		}
	})
}

func TestPlannerPromptProactiveWatchActAddendumGating(t *testing.T) {
	t.Setenv("ADK_COMPUTER_USE_PROACTIVE_WATCH_ACT", "")

	// Guard invariant: computerUseInstruction stays strictly < 450 chars.
	if len(computerUseInstruction) >= 450 {
		t.Fatalf("computerUseInstruction len=%d, want < 450", len(computerUseInstruction))
	}

	buildSys := func(proactiveAct, pointOnly, questionOnly bool) string {
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 160, 90, makeTestJPEG(t, 160, 90, 0))
		p := NewPlanner(Config{
			Mailbox: mb,
			Settings: func() protocol.Settings {
				st := protocol.DefaultSettings()
				st.ProactiveWatchAct = proactiveAct
				return st
			},
		})
		eng := newTurnEngine(p, context.Background(), "watch the queue", TurnOptions{
			PointOnly:    pointOnly,
			QuestionOnly: questionOnly,
		})
		eng.prepareContext(StepRunRequest{Ctx: context.Background()})
		return configSystemInstructionText(eng.genCfg)
	}

	// 1. Disabled by default: system instruction MUST omit mode=act.
	sysOff := buildSys(false, false, false)
	if strings.Contains(sysOff, "mode=act") {
		t.Fatalf("expected system instruction to omit mode=act when ProactiveWatchAct=false")
	}

	// 2. Enabled via Settings: system instruction MUST teach [watch=on_change, mode=act] and [watch=Ns, mode=act].
	sysOn := buildSys(true, false, false)
	for _, want := range []string{"[watch=on_change, mode=act]", "[watch=Ns, mode=act]"} {
		if !strings.Contains(sysOn, want) {
			t.Fatalf("expected system instruction to contain %q when ProactiveWatchAct=true", want)
		}
	}

	// 3. PointOnly and QuestionOnly turns MUST omit mode=act even when ProactiveWatchAct=true.
	if strings.Contains(buildSys(true, true, false), "mode=act") {
		t.Fatal("expected PointOnly prompt to omit mode=act")
	}
	if strings.Contains(buildSys(true, false, true), "mode=act") {
		t.Fatal("expected QuestionOnly prompt to omit mode=act")
	}

	// 4. Env override ADK_COMPUTER_USE_PROACTIVE_WATCH_ACT=1 enables the addendum even when setting is false.
	t.Setenv("ADK_COMPUTER_USE_PROACTIVE_WATCH_ACT", "1")
	if !strings.Contains(buildSys(false, false, false), "[watch=on_change, mode=act]") {
		t.Fatal("expected env override ADK_COMPUTER_USE_PROACTIVE_WATCH_ACT=1 to include mode=act addendum")
	}
}

func TestClassifyCanvasScreenROICrop(t *testing.T) {
	t.Parallel()
	// Build a 1000x500 test JPEG where x=200..400, y=100..300 is red and the rest is blue.
	img := image.NewRGBA(image.Rect(0, 0, 1000, 500))
	for y := 0; y < 500; y++ {
		for x := 0; x < 1000; x++ {
			if x >= 200 && x < 400 && y >= 100 && y < 300 {
				img.SetRGBA(x, y, color.RGBA{R: 220, G: 30, B: 30, A: 255})
			} else {
				img.SetRGBA(x, y, color.RGBA{R: 20, G: 30, B: 220, A: 255})
			}
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatalf("encode JPEG: %v", err)
	}

	var gotImgW, gotImgH int
	var gotText string
	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Input []struct {
				Type string `json:"type"`
				Data string `json:"data"`
				Text string `json:"text"`
			} `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		for _, b := range body.Input {
			if b.Type == "image" && b.Data != "" {
				raw, err := base64.StdEncoding.DecodeString(b.Data)
				if err == nil {
					if dec, err := jpeg.Decode(bytes.NewReader(raw)); err == nil {
						gotImgW = dec.Bounds().Dx()
						gotImgH = dec.Bounds().Dy()
					}
				}
			}
			if b.Type == "text" {
				gotText += b.Text
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"answers": map[string]any{
				"badge": map[string]any{"noul": 0.94},
			},
		})
	}))
	defer decSrv.Close()

	mb := NewFrameMailbox()
	if _, err := mb.Put(1, 1000, 500, buf.Bytes()); err != nil {
		t.Fatalf("put frame: %v", err)
	}
	p := NewPlanner(Config{
		Mailbox:         mb,
		DecisionsClient: decisions.NewClient(decisions.Config{APIKey: "test-key", Endpoint: decSrv.URL}),
	})

	roi := [4]int{200, 200, 400, 600}
	ans, err := p.classifyCanvasScreen(context.Background(), jscanvas.ClassifyRequest{
		Questions:         map[string]jscanvas.ClassifyQuestion{"badge": {Type: "noul", Instructions: "red?"}},
		IncludeScreenshot: true,
		Resolution:        "low",
		ROI:               &roi,
	})
	if err != nil {
		t.Fatalf("classifyCanvasScreen ROI: %v", err)
	}
	if ans["badge"].Choice != "yes" {
		t.Fatalf("expected badge='yes', got %+v", ans["badge"])
	}
	if gotImgW != 200 || gotImgH != 200 {
		t.Fatalf("expected 200x200 cropped ROI image sent to Decisions, got %dx%d", gotImgW, gotImgH)
	}
	if !strings.Contains(gotText, "Image cropped to ROI x=200..400, y=200..600") {
		t.Fatalf("expected ROI note in Decisions text block, got %q", gotText)
	}
}
