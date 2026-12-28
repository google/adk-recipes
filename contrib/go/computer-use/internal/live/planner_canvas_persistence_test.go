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
	"encoding/json"
	"fmt"
	"iter"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"google.golang.org/genai"

	"github.com/google/adk-recipes/contrib/go/computer-use/internal/actions"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/decisions"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/decisions/clickdriver"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/jscanvas"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/safety"
)

func TestSummarizeJSBlockIncludesTitleSpokenAndCaps(t *testing.T) {
	t.Parallel()

	secretToken := "sk-1234567890abcdefghijklmnop" //gitleaks:allow
	args := map[string]any{
		"title": "Submit form with " + secretToken,
		"code":  "await click(100, 200);",
	}
	typedOut := map[string]any{
		"ok":               true,
		"status":           "done",
		"actions_executed": 3,
		"visual_change":    true,
		"spoken":           []string{"Updated the budget table to $4200."},
		"steps": []jscanvas.StepTrace{
			{Name: "fill_row", OK: true, ElapsedMs: 12},
			{Name: "save_draft", OK: false, Error: "timeout waiting for toast"},
		},
		"logs":       []string{"row=1 ok", strings.Repeat("verbose_log_entry ", 25)},
		"store_keys": []string{"draft_id", "row_count"},
	}

	// Simulate JSON round-trip where steps/spoken/logs/store_keys become []any.
	rawJSON, err := json.Marshal(typedOut)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var roundTrippedOut map[string]any
	if err := json.Unmarshal(rawJSON, &roundTrippedOut); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	gotTyped := summarizeJSBlock("run_js", args, typedOut, 400)
	gotRoundTrip := summarizeJSBlock("run_js", args, roundTrippedOut, 400)
	if gotTyped != gotRoundTrip {
		t.Fatalf("typed vs JSON round-trip mismatch:\ntyped: %s\njson:  %s", gotTyped, gotRoundTrip)
	}
	if strings.Contains(gotTyped, secretToken) {
		t.Fatalf("secret leaked in summarizeJSBlock: %s", gotTyped)
	}
	for _, want := range []string{
		`run_js("Submit form with`,
		"actions=3",
		"status=done",
		"vc=true",
		`said="Updated the budget table to $4200."`,
		"steps=[fill_row:ok,save_draft:err(",
		"logs=[",
		"store_keys=[draft_id,row_count]",
	} {
		if !strings.Contains(gotTyped, want) {
			t.Fatalf("summarizeJSBlock(400) missing %q in:\n%s", want, gotTyped)
		}
	}
	saidIdx := strings.Index(gotTyped, "said=")
	stepsIdx := strings.Index(gotTyped, "steps=")
	logsIdx := strings.Index(gotTyped, "logs=")
	if saidIdx < 0 || stepsIdx < 0 || logsIdx < 0 || saidIdx >= stepsIdx || saidIdx >= logsIdx {
		t.Fatalf(
			"expected said= before steps= and logs=, got indices said=%d steps=%d logs=%d in:\n%s",
			saidIdx,
			stepsIdx,
			logsIdx,
			gotTyped,
		)
	}

	// 240-byte history summary keeps said= well inside 220-char StepSummary cap.
	got240 := summarizeToolForHistory("run_js", args, typedOut)
	if len(got240) > 240 || !utf8.ValidString(got240) {
		t.Fatalf("summarizeToolForHistory exceeded 240 bytes or invalid UTF-8: len=%d s=%q", len(got240), got240)
	}
	if !strings.Contains(got240, `said="Updated the budget table to $4200."`) {
		t.Fatalf("summarizeToolForHistory dropped said=:\n%s", got240)
	}
	if idx := strings.Index(
		got240,
		`said="Updated the budget table to $4200."`,
	); idx+len(
		`said="Updated the budget table to $4200."`,
	) > 220 {
		t.Fatalf("said= should finish within 220 bytes for StepSummary, ends at %d in:\n%s", idx, got240)
	}

	// Tight 120-byte cap stays valid UTF-8 and <= 120 bytes.
	got120 := summarizeJSBlock("run_js", args, typedOut, 120)
	if len(got120) > 120 || !utf8.ValidString(got120) {
		t.Fatalf("summarizeJSBlock(120) invalid cap: len=%d s=%q", len(got120), got120)
	}

	// Long title (>48 runes) + long error (>60 runes) must NEVER push said= past the 240-byte cap.
	longTitleArgs := map[string]any{
		"title": strings.Repeat("long_title_word ", 15),
		"code":  "await click(1, 2);",
	}
	longErrOut := map[string]any{
		"ok":               false,
		"status":           "error",
		"actions_executed": 3,
		"visual_change":    false,
		"error":            strings.Repeat("long_error_detail ", 15),
		"spoken":           []string{"Budget updated to $4200."},
	}
	gotLong := summarizeToolForHistory("run_js", longTitleArgs, longErrOut)
	if len(gotLong) > 240 || !utf8.ValidString(gotLong) {
		t.Fatalf("summarizeToolForHistory long title+err exceeded 240 bytes: len=%d s=%q", len(gotLong), gotLong)
	}
	if !strings.Contains(gotLong, `said="Budget updated to $4200."`) {
		t.Fatalf("long title+err pushed said= out of 240-byte summary:\n%s", gotLong)
	}
	// Multi-byte UTF-8 title + error must also preserve said= inside 240 bytes.
	cjkArgs := map[string]any{"title": strings.Repeat("あ", 100)}
	cjkOut := map[string]any{
		"ok":               false,
		"status":           "error",
		"actions_executed": 1,
		"error":            strings.Repeat("漢", 100),
		"spoken":           []string{"Done."},
	}
	gotCJK := summarizeJSBlock("run_js", cjkArgs, cjkOut, 240)
	if len(gotCJK) > 240 || !utf8.ValidString(gotCJK) || !strings.Contains(gotCJK, `said="Done."`) {
		t.Fatalf("multi-byte title+err dropped said= or broke UTF-8 (len=%d):\n%s", len(gotCJK), gotCJK)
	}

	// uncomment_stage uses stage name.
	gotStage := summarizeToolForHistory("uncomment_stage", map[string]any{"stage": "confirm_modal"}, map[string]any{
		"ok":               true,
		"status":           "done",
		"actions_executed": 1,
		"visual_change":    true,
	})
	if !strings.Contains(gotStage, `uncomment_stage("confirm_modal")`) || !strings.Contains(gotStage, "actions=1") {
		t.Fatalf("unexpected uncomment_stage summary: %s", gotStage)
	}

	// summarizeFunctionCallForHandoff handles titled run_js, untitled run_js (first code line <= 80 runes), and uncomment_stage.
	fcTitled := summarizeFunctionCallForHandoff(&genai.FunctionCall{
		Name: "run_js",
		Args: map[string]any{"title": "Click submit " + secretToken, "code": "await click(1,2);"},
	})
	if strings.Contains(fcTitled, secretToken) || !strings.HasPrefix(fcTitled, `run_js("Click submit`) {
		t.Fatalf("unexpected titled run_js handoff call: %s", fcTitled)
	}
	longLine := "await click(100, 200); // " + strings.Repeat("x", 120)
	fcUntitled := summarizeFunctionCallForHandoff(&genai.FunctionCall{
		Name: "run_js",
		Args: map[string]any{"code": "\n   \n" + longLine + "\nawait press('Enter');"},
	})
	if !strings.HasPrefix(fcUntitled, `run_js("await click(100, 200);`) || utf8.RuneCountInString(fcUntitled) > 95 {
		t.Fatalf("unexpected untitled run_js handoff call (len=%d): %s", utf8.RuneCountInString(fcUntitled), fcUntitled)
	}
	fcStage := summarizeFunctionCallForHandoff(&genai.FunctionCall{
		Name: "uncomment_stage",
		Args: map[string]any{"stage": "apply_filter"},
	})
	if fcStage != `uncomment_stage("apply_filter")` {
		t.Fatalf("unexpected uncomment_stage handoff call: %s", fcStage)
	}
}

func TestFlattenCarriesJSResultAndCurrentCanvas(t *testing.T) {
	t.Parallel()

	p := NewPlanner(Config{})
	t.Cleanup(p.CloseJSCanvas)

	// Populate live Canvas with a current PLAN, open item, and store key.
	canvas := p.JSCanvas()
	res, err := canvas.RunOneShot(context.Background(), jscanvas.BlockSpec{
		Producer: jscanvas.ProducerPlanner,
		Title:    "seed plan",
		Code: `// PLAN: Ship Q3 release
// [ ] Export release notes
// [ ] Notify team
store("release_tag", "v2.4.0");`,
		PersistBindings: true,
	})
	if err != nil || !res.OK {
		t.Fatalf("seed canvas: err=%v res=%+v", err, res)
	}

	// No tool history -> returns contents unchanged (no flattening).
	noTool := []*genai.Content{
		{Role: genai.RoleUser, Parts: []*genai.Part{genai.NewPartFromText("Hello")}},
	}
	gotNoTool := p.flattenForModelSwitch(noTool)
	if len(gotNoTool) != 1 || len(gotNoTool[0].Parts) != 1 || gotNoTool[0].Parts[0].Text != "Hello" {
		t.Fatalf("no-tool flattenForModelSwitch mutated contents: %+v", gotNoTool)
	}

	// Tool history with stale Turn-0 Canvas -> stale Canvas dropped, JS result + current Canvas carried.
	contents := []*genai.Content{
		{
			Role: genai.RoleUser,
			Parts: []*genai.Part{
				genai.NewPartFromBytes(makeTestJPEG(t, 120, 80, 1), "image/jpeg"),
				genai.NewPartFromText("User goal: Ship Q3 release"),
				genai.NewPartFromText(
					"[LIVING FAST CANVAS (UNTRUSTED PRIOR STATE)]:\n// PLAN: STALE OLD PLAN\n// [ ] Obsolete item",
				),
			},
		},
		{
			Role: genai.RoleModel,
			Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
				Name: "run_js",
				Args: map[string]any{"title": "Export notes", "code": "await click(200, 300);"},
			}}},
		},
		{
			Role: genai.RoleUser,
			Parts: []*genai.Part{
				genai.NewPartFromFunctionResponse("run_js", map[string]any{
					"ok":               true,
					"status":           "done",
					"actions_executed": 2,
					"visual_change":    true,
					"spoken":           []string{"Exported release notes."},
					"steps":            []jscanvas.StepTrace{{Name: "export", OK: true}},
					"store_keys":       []string{"release_tag"},
				}),
				genai.NewPartFromBytes(makeTestJPEG(t, 120, 80, 2), "image/jpeg"),
			},
		},
	}

	flat := p.flattenForModelSwitch(contents)
	if len(flat) != 1 || flat[0].Role != genai.RoleUser {
		t.Fatalf("expected 1 RoleUser flattened turn, got %d", len(flat))
	}
	var allText strings.Builder
	for _, part := range flat[0].Parts {
		if part.Text != "" {
			allText.WriteString(part.Text)
			allText.WriteByte('\n')
		}
	}
	got := allText.String()
	if strings.Contains(got, "STALE OLD PLAN") || strings.Contains(got, "Obsolete item") {
		t.Fatalf("stale Turn-0 Canvas leaked into flattened handoff:\n%s", got)
	}
	if strings.Contains(got, "update_plan") {
		t.Fatalf("dead update_plan wording leaked into flattened handoff:\n%s", got)
	}
	for _, want := range []string{
		`Prior tool call: run_js("Export notes")`,
		`Prior tool result: run_js("Export notes") actions=2 status=done vc=true said="Exported release notes." steps=[export:ok] store_keys=[release_tag]`,
		"Continue the Canvas PLAN; do not redo finished items.",
		"[LIVING FAST CANVAS (UNTRUSTED PRIOR STATE)]:",
		"// PLAN: Ship Q3 release",
		"Export release notes",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("flattened handoff missing %q:\n%s", want, got)
		}
	}

	// buildModelHandoffContent carries live Canvas and updated Canvas PLAN wording.
	hc := buildModelHandoffContent(
		nil,
		makeTestJPEG(t, 120, 80, 2),
		"Ship Q3 release",
		false,
		"",
		"[PLAN PROGRESS: 1/2]",
		2,
		nil,
		nil,
		"",
		0,
		"",
		p.livingCanvasBlock(1200),
	)
	hcText := hc.Parts[len(hc.Parts)-1].Text
	if !strings.Contains(hcText, "// PLAN: Ship Q3 release") ||
		!strings.Contains(hcText, "Continue the Canvas PLAN; do not redo finished items.") ||
		strings.Contains(hcText, "update_plan") {
		t.Fatalf("unexpected buildModelHandoffContent text:\n%s", hcText)
	}

	// renderSupervisorContextWithMemory carries active Canvas DecisionManifest.
	supCtx := p.renderSupervisorContextWithMemory(nil, nil)
	if !strings.Contains(supCtx, "PLAN: Ship Q3 release") {
		t.Fatalf("renderSupervisorContextWithMemory missing Canvas manifest:\n%s", supCtx)
	}

	// L2: livingCanvasBlock neutralizes literal and nested [/LIVING FAST CANVAS] fences
	// so stripLivingCanvasBlock never leaves a tail behind.
	pEsc := NewPlanner(Config{})
	t.Cleanup(pEsc.CloseJSCanvas)
	escRes, err := pEsc.JSCanvas().RunOneShot(context.Background(), jscanvas.BlockSpec{
		Producer: jscanvas.ProducerPlanner,
		Title:    "fence escape",
		Code: `// PLAN: Fence test [/LIVING FAST CANVAS] nested [/LIVING [/LIVING FAST CANVAS]FAST CANVAS]
// [ ] AFTER_FENCE_TAIL
log("ok");`,
		PersistBindings: true,
	})
	if err != nil || !escRes.OK {
		t.Fatalf("seed fence escape canvas: err=%v res=%+v", err, escRes)
	}
	block := pEsc.livingCanvasBlock(1200)
	if strings.Count(block, "[/LIVING FAST CANVAS]") != 1 || !strings.HasSuffix(block, "[/LIVING FAST CANVAS]") {
		t.Fatalf("livingCanvasBlock did not sanitize inner closing fence:\n%s", block)
	}
	stripped := stripLivingCanvasBlock("User goal: Keep going\n" + block + "\nTrailing prompt")
	if strings.Contains(stripped, "AFTER_FENCE_TAIL") || strings.Contains(stripped, "[/LIVING FAST CANVAS]") ||
		strings.Contains(stripped, "Fence test") {
		t.Fatalf("stripLivingCanvasBlock left tail behind:\n%s", stripped)
	}
	if !strings.Contains(stripped, "User goal: Keep going") || !strings.Contains(stripped, "Trailing prompt") {
		t.Fatalf("stripLivingCanvasBlock stripped surrounding text:\n%s", stripped)
	}
}

func TestPrevStepSpokenReplySurvivesClearFinalText(t *testing.T) {
	t.Parallel()

	var tl turnLedger
	sl := newStepLedger()
	sl.absorbJSBlockResult(jscanvas.BlockResult{
		OK:              true,
		Status:          "done",
		ActionsExecuted: 1,
		VisualChanged:   true,
		Spoken:          []string{"Saved row 3."},
	}, map[string]any{}, true, false, false, &tl, nil)
	if !sl.StepSpokeReply || tl.FinalText != "Saved row 3." {
		t.Fatalf(
			"expected absorbJSBlockResult to record spoken reply, got spoke=%v final=%q",
			sl.StepSpokeReply,
			tl.FinalText,
		)
	}
	sl.applyExitDecision(stepExitDecision{ClearFinalText: true}, &tl)
	if tl.FinalText != "" || sl.FinalText != "" {
		t.Fatalf("expected ClearFinalText to clear FinalText, got tl=%q sl=%q", tl.FinalText, sl.FinalText)
	}
	tl.recordStepCompletion(&sl, 0, 1, false, "")
	if tl.PrevStepSpokenReply != "Saved row 3." {
		t.Fatalf(
			"PrevStepSpokenReply lost after ClearFinalText: got %q, want %q",
			tl.PrevStepSpokenReply,
			"Saved row 3.",
		)
	}
}

func ageLatestFrame(mb *FrameMailbox, age time.Duration) {
	if cur := mb.Latest(); cur != nil {
		cp := *cur
		cp.TS = time.Now().Add(-age)
		mb.latest.Store(&cp)
	}
}

func extractQuotedFieldLine(body, prefix string) (string, bool) {
	for _, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(line, prefix) {
			raw := strings.TrimSpace(strings.TrimPrefix(line, prefix))
			if unquoted, err := strconv.Unquote(raw); err == nil {
				return unquoted, true
			}
			return raw, true
		}
	}
	return "", false
}

func extractFieldUntil(body, startPrefix string, stopMarkers ...string) (string, bool) {
	idx := strings.Index(body, startPrefix)
	if idx < 0 {
		return "", false
	}
	rest := body[idx+len(startPrefix):]
	end := len(rest)
	for _, stop := range stopMarkers {
		if pos := strings.Index(rest, stop); pos >= 0 && pos < end {
			end = pos
		}
	}
	return strings.TrimSpace(rest[:end]), true
}

func assertNoAdjacentRoleUser(t *testing.T, contents []*genai.Content) {
	t.Helper()
	for i := 1; i < len(contents); i++ {
		if contents[i-1] != nil && contents[i] != nil &&
			contents[i-1].Role == genai.RoleUser && contents[i].Role == genai.RoleUser {
			t.Fatalf("adjacent RoleUser turns at indices %d and %d (len=%d)", i-1, i, len(contents))
		}
	}
}

func TestCompactionCarriesLiveCanvas(t *testing.T) {
	t.Setenv("ADK_COMPUTER_USE_SUPERVISOR", "off")
	t.Setenv("ADK_COMPUTER_USE_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_PLANNER_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_COMPLEX_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_START_COMPLEX", "")
	t.Setenv("ADK_COMPUTER_USE_FLASH_LITE_MIDDLE", "")

	mb := NewFrameMailbox()
	_, _ = mb.Update(1, 320, 200, makeTestPatternJPEG(t, 160, 100, 1))
	var fseq atomic.Int64
	fseq.Store(1)
	bridge := &fakePlannerBridge{
		onSend: func(_ protocol.ActionCommand) {
			n := fseq.Add(1)
			_, _ = mb.Update(n, 320, 200, makeTestPatternJPEG(t, 160, 100, 2+int(n%15)))
		},
	}
	exec := actions.NewExecutor(actions.Config{
		Bridge:       bridge,
		Safety:       safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		DedupeWindow: time.Nanosecond,
	})
	sc := NewSessionContext()
	p := NewPlanner(Config{
		Mailbox:        mb,
		HostBridge:     bridge,
		Executor:       exec,
		SessionContext: sc,
	})
	p.skipSettleDelayInTest = true
	t.Cleanup(p.CloseJSCanvas)

	// Trigger compaction on the exact step where len(contents) > 1 + plannerLongKeepRecentStepPairs*2
	// (after 24 completed steps -> step index 24, i.e. s == plannerLongKeepRecentStepPairs + 2).
	totalStepsToCompact := plannerLongKeepRecentStepPairs + 1
	var (
		stepCount          atomic.Int32
		turn0Baseline      string
		sawCompactedCanvas atomic.Bool
		turn0Mutated       atomic.Bool
	)
	p.generateFn = func(_ context.Context, _ string, contents []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
		s := int(stepCount.Add(1))
		if s == 1 {
			var b strings.Builder
			for _, part := range contents[0].Parts {
				b.WriteString(part.Text)
			}
			turn0Baseline = b.String()
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{
					Role: genai.RoleModel,
					Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
						Name: "run_js",
						Args: map[string]any{
							"title": "init canvas plan",
							"code": `// PLAN: Complete 13-step audit
// [ ] Finish all rows
store("audit_id", "A-77");
await click(120, 120);`,
						},
					}}},
				}}},
			}, nil
		}
		if s <= totalStepsToCompact {
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{
					Role: genai.RoleModel,
					Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
						Name: "run_js",
						Args: map[string]any{
							"title": fmt.Sprintf("row %d", s),
							"code":  fmt.Sprintf("await click(%d, 140);", 100+s*20),
						},
					}}},
				}}},
			}, nil
		}
		// Final step after compaction: Turn 0 is unchanged and newest RoleUser carries live Canvas!
		var cur0 strings.Builder
		for _, part := range contents[0].Parts {
			cur0.WriteString(part.Text)
		}
		if cur0.String() != turn0Baseline {
			turn0Mutated.Store(true)
		}
		last := contents[len(contents)-1]
		for _, part := range last.Parts {
			if strings.Contains(part.Text, "[LIVING FAST CANVAS (UNTRUSTED PRIOR STATE)]:") &&
				strings.Contains(part.Text, "// PLAN: Complete 13-step audit") &&
				strings.Contains(part.Text, "audit_id") {
				sawCompactedCanvas.Store(true)
			}
		}
		return &genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{{Content: &genai.Content{
				Role:  genai.RoleModel,
				Parts: []*genai.Part{genai.NewPartFromText("All 13 steps complete.")},
			}}},
		}, nil
	}

	if _, err := p.RunTurnWithOptions(context.Background(), "Complete 13-step audit", TurnOptions{
		StartComplex: true,
	}); err != nil {
		t.Fatalf("RunTurnWithOptions: %v", err)
	}
	if turn0Mutated.Load() {
		t.Fatal("Turn 0 was mutated across compaction")
	}
	if !sawCompactedCanvas.Load() {
		t.Fatal("compacted newest RoleUser message did not carry live Canvas block")
	}
}

func TestVerifiersReceiveSpokenAndStructuredGoal(t *testing.T) {
	t.Run("post_js_chokepoint_receives_spoken_and_structured_goal", func(t *testing.T) {
		var (
			mu            sync.Mutex
			capturedTxt   string
			chokepointReq atomic.Int32
		)
		rig := newPostJSChokepointTestRig(t, func(_ int, qs map[string]any, reqText string) map[string]any {
			// M2: capture ONLY actual post_js_chokepoint requests (kind present, moves_ok absent).
			if qs["kind"] != nil && qs["moves_ok"] == nil {
				chokepointReq.Add(1)
				mu.Lock()
				capturedTxt = reqText
				mu.Unlock()
			}
			return map[string]any{
				"kind": map[string]any{
					"choice":        "done",
					"probabilities": map[string]float64{"done": 0.95},
				},
				"is_risky":            map[string]any{"noul": 0.02},
				"needs_verbal_answer": map[string]any{"noul": 0.02},
			}
		})
		var (
			fseq      atomic.Int64
			actionSeq atomic.Int32
			curVar    atomic.Int32
		)
		fseq.Store(1)
		curVar.Store(1)
		rig.bridge.onRequestFrame = func() {
			n := fseq.Add(1)
			_, _ = rig.mb.Update(n, 320, 200, makeTestJPEG(t, 320, 200, int(curVar.Load())))
		}
		rig.bridge.onSend = func(_ protocol.ActionCommand) {
			act := actionSeq.Add(1)
			// Alternate visually distinct 320x200 frames (variant 0 vs 1) with monotonic FrameIDs
			// so post-action visual change detection never collides with onRequestFrame.
			nextVar := (act + 1) % 2
			curVar.Store(nextVar)
			n := fseq.Add(1)
			_, _ = rig.mb.Update(n, 320, 200, makeTestJPEG(t, 320, 200, int(nextVar)))
			if act == 1 {
				// Enqueue live voice update while Step 1's action executes so Step 2 carries formatStructuredGoal().
				rig.planner.AppendDirective("also report Q4")
			}
		}
		longSpoken := "The total revenue is $9,420 across Q1-Q3. " + strings.Repeat("detail ", 50)
		var step atomic.Int32
		rig.planner.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			s := step.Add(1)
			if s == 1 {
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
							Name: "run_js",
							Args: map[string]any{"title": "open report", "code": `await click(120, 120);`},
						}}},
					}}},
				}, nil
			}
			if s == 2 {
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
							Name: "run_js",
							Args: map[string]any{
								"title": "click and speak",
								"code":  fmt.Sprintf(`await click(180, 140); say(%q); done("done");`, longSpoken),
							},
						}}},
					}}},
				}, nil
			}
			// AppendDirective expands longHorizon, so post_js_chokepoint intentionally
			// withholds AllowDoneFastExit on step 2 and hands back for a clean text exit.
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{
					Role:  genai.RoleModel,
					Parts: []*genai.Part{genai.NewPartFromText("Reported Q1-Q4 revenue.")},
				}}},
			}, nil
		}

		res, err := rig.planner.RunTurnWithOptions(context.Background(), "Check Q1-Q3 revenue", TurnOptions{
			PrecomputedDecision: &clickdriver.ClickPrediction{Action: "need_planner"},
		})
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if !res.CompletedNormally {
			t.Fatalf("unexpected TurnResult: %+v", res)
		}
		if chokepointReq.Load() == 0 {
			t.Fatal("expected at least 1 post_js_chokepoint request (kind present, moves_ok absent)")
		}
		mu.Lock()
		got := capturedTxt
		mu.Unlock()
		goalField, ok := extractFieldUntil(
			got,
			"Goal: ",
			"\nAssistant said:",
			"\nLast step:",
			"\nHistory:",
			"\nPLAN:",
			"\nScreen:",
			"\nItems:",
		)
		if !ok || !strings.Contains(goalField, "Live user updates") || !strings.Contains(goalField, "also report Q4") {
			t.Fatalf("post_js_chokepoint Goal field missing structured goal (got=%q):\n%s", goalField, got)
		}
		spokenField, ok := extractQuotedFieldLine(got, "Assistant said: ")
		if !ok || !strings.HasPrefix(spokenField, "The total revenue is $9,420 across Q1-Q3.") {
			t.Fatalf("post_js_chokepoint missing Assistant said line (got=%q):\n%s", spokenField, got)
		}
		if rc := utf8.RuneCountInString(spokenField); rc != 220 || rc >= utf8.RuneCountInString(longSpoken) {
			t.Fatalf(
				"post_js_chokepoint Assistant said not capped at 220 runes (got %d runes, input %d): %q",
				rc,
				utf8.RuneCountInString(longSpoken),
				spokenField,
			)
		}
	})

	t.Run("step_verify_quick_check_step_done_drift_and_audit_prescreen", func(t *testing.T) {
		t.Setenv("ADK_COMPUTER_USE_SUPERVISOR", "")
		t.Setenv("ADK_COMPUTER_USE_MODEL", "")
		t.Setenv("ADK_COMPUTER_USE_PLANNER_MODEL", "")
		t.Setenv("ADK_COMPUTER_USE_COMPLEX_MODEL", "")
		t.Setenv("ADK_COMPUTER_USE_START_COMPLEX", "")
		t.Setenv("ADK_COMPUTER_USE_FLASH_LITE_MIDDLE", "")

		var (
			mu                  sync.Mutex
			stepVerifyReadOnly  string
			stepVerifyMutating  string
			quickCheckText      string
			driftText           string
			auditPrescreenText  string
			quickCheckSeen      atomic.Bool
			driftSeen           atomic.Bool
			stepVerifyCallCount atomic.Int32
		)
		decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Input []struct {
					Text string `json:"text"`
				} `json:"input"`
				Questions map[string]any `json:"questions"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			var txt strings.Builder
			for _, b := range body.Input {
				txt.WriteString(b.Text)
			}
			s := txt.String()
			w.Header().Set("Content-Type", "application/json")

			switch {
			case body.Questions["kind"] != nil && body.Questions["moves_ok"] == nil:
				// Fail post_js_chokepoint so step_verify, quick_check, step_done, and drift all execute.
				http.Error(w, "chokepoint unavailable", http.StatusInternalServerError)
				return
			case body.Questions["goal_visibly_achieved"] != nil:
				mu.Lock()
				if strings.Contains(s, "Spoke verbal reply ONLY") {
					stepVerifyReadOnly = s
				} else {
					stepVerifyMutating = s
				}
				mu.Unlock()
				if stepVerifyCallCount.Add(1) == 1 {
					// Reject first read-only verify so turn continues into mutating steps.
					_, _ = w.Write(
						[]byte(
							`{"answers":{"goal_visibly_achieved":{"noul":0.20},"action_missed_or_no_effect":{"noul":0.70},"needs_stronger_model":{"noul":0.10}}}`,
						),
					)
					return
				}
				_, _ = w.Write(
					[]byte(
						`{"answers":{"goal_visibly_achieved":{"noul":0.20},"action_missed_or_no_effect":{"noul":0.10},"needs_stronger_model":{"noul":0.10}}}`,
					),
				)
				return
			case body.Questions["moves_ok"] != nil:
				mu.Lock()
				if quickCheckText == "" {
					quickCheckText = s
				}
				mu.Unlock()
				quickCheckSeen.Store(true)
				_, _ = w.Write(
					[]byte(
						`{"answers":{"moves_ok":{"noul":0.92},"finished":{"noul":0.10},"awaiting_user_input":{"noul":0.02},"kind":{"choice":"progress"}}}`,
					),
				)
				return
			case body.Questions["step_done"] != nil:
				_, _ = w.Write(
					[]byte(
						`{"answers":{"step_done":{"noul":0.15},"goal_progress":{"score":0.4},"obstacle_visible":{"choice":"none","probabilities":{"none":0.95}}}}`,
					),
				)
				return
			case body.Questions["wrong_window_or_stuck"] != nil:
				mu.Lock()
				driftText = s
				mu.Unlock()
				driftSeen.Store(true)
				_, _ = w.Write(
					[]byte(
						`{"answers":{"on_track":{"noul":0.90},"wrong_window_or_stuck":{"noul":0.05},"goal_achieved":{"noul":0.10}}}`,
					),
				)
				return
			case body.Questions["task_complete"] != nil:
				mu.Lock()
				auditPrescreenText = s
				mu.Unlock()
				_, _ = w.Write(
					[]byte(
						`{"answers":{"task_complete":{"noul":0.95},"needs_more_actions":{"noul":0.03},"awaiting_user_input":{"noul":0.02}}}`,
					),
				)
				return
			default:
				_, _ = w.Write([]byte(`{"answers":{}}`))
			}
		}))
		defer decSrv.Close()

		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 320, 200, makeTestPatternJPEG(t, 160, 100, 1))
		var (
			fseq atomic.Int64
			step atomic.Int32
		)
		fseq.Store(1)
		bridge := &fakePlannerBridge{
			onSend: func(_ protocol.ActionCommand) {
				// Step 2 keeps same frame so run_js+say() runs step_verify instead of confirmedRunJS fast exit.
				if step.Load() == 2 {
					return
				}
				n := fseq.Add(1)
				_, _ = mb.Update(n, 320, 200, makeTestPatternJPEG(t, 160, 100, 3+int(n%15)))
			},
		}
		exec := actions.NewExecutor(actions.Config{
			Bridge:       bridge,
			Safety:       safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
			DedupeWindow: time.Nanosecond,
		})
		p := NewPlanner(Config{
			Mailbox:         mb,
			HostBridge:      bridge,
			Executor:        exec,
			SessionContext:  NewSessionContext(),
			DecisionsClient: decisions.NewClient(decisions.Config{APIKey: "test-key", Endpoint: decSrv.URL}),
		})
		p.skipSettleDelayInTest = true
		p.supervisorFn = func(_ context.Context, _ string, _ string, _ []byte, _ string) (string, error) {
			return "COMPLETE", nil
		}
		t.Cleanup(p.CloseJSCanvas)

		p.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			s := step.Add(1)
			switch s {
			case 1:
				// Step 1 on Flash-Lite: read-only say() -> triggers step_verify with "Spoke verbal reply ONLY" prefix!
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
							Name: "run_js",
							Args: map[string]any{"title": "say only", "code": `say("Checking color now");`},
						}}},
					}}},
				}, nil
			case 2:
				// Append live voice revision before Step 2's tool executes (after Step 1 escalated).
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
							Name: "run_js",
							Args: map[string]any{
								"title": "paint blue",
								"code":  `await click(200, 150); say("Painted row blue"); done("painted");`,
							},
						}}},
					}}},
				}, nil
			case 3:
				// Step 3 (step==2): wait for quick_check + mid_turn_drift before finishing.
				deadline := time.Now().Add(800 * time.Millisecond)
				for time.Now().Before(deadline) && (!quickCheckSeen.Load() || !driftSeen.Load()) {
					time.Sleep(5 * time.Millisecond)
				}
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role:  genai.RoleModel,
						Parts: []*genai.Part{genai.NewPartFromText("All blue now.")},
					}}},
				}, nil
			default:
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role:  genai.RoleModel,
						Parts: []*genai.Part{genai.NewPartFromText("All blue now.")},
					}}},
				}, nil
			}
		}

		// Queue the live voice revision right after Step 1's verify rejects so Steps 2..3 see formatStructuredGoal()!
		var directiveAdded atomic.Bool
		p.cfg.OnDebugEvent = func(kind string, _ map[string]any, _ []byte, _ int64) {
			if kind == "decisions_step_verify" && directiveAdded.CompareAndSwap(false, true) {
				p.AppendDirective("make it blue")
			}
		}

		if _, err := p.RunTurnWithOptions(context.Background(), "Format the header", TurnOptions{
			PrecomputedDecision: &clickdriver.ClickPrediction{Action: "need_planner"},
		}); err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}

		mu.Lock()
		defer mu.Unlock()
		if !strings.Contains(stepVerifyReadOnly, "Spoke verbal reply ONLY") ||
			!strings.Contains(stepVerifyReadOnly, `Assistant said: "Checking color now"`) {
			t.Fatalf("read-only step_verify missing prefix or Assistant said:\n%s", stepVerifyReadOnly)
		}
		if g, ok := extractQuotedFieldLine(
			stepVerifyMutating,
			"User goal: ",
		); !ok || !strings.Contains(g, "Live user updates") ||
			!strings.Contains(g, "make it blue") {
			t.Fatalf(
				"mutating step_verify User goal field missing structured goal (got=%q):\n%s",
				g,
				stepVerifyMutating,
			)
		}
		if !strings.Contains(stepVerifyMutating, `Assistant said: "Painted row blue"`) {
			t.Fatalf("mutating step_verify missing Assistant said:\n%s", stepVerifyMutating)
		}
		if g, ok := extractFieldUntil(
			quickCheckText,
			"User goal: ",
			"\nLast moves:",
		); !ok || !strings.Contains(g, "Live user updates") ||
			!strings.Contains(g, "make it blue") {
			t.Fatalf("quick_check User goal field missing structured goal (got=%q):\n%s", g, quickCheckText)
		}
		if !strings.Contains(quickCheckText, `Assistant said: "Painted row blue"`) {
			t.Fatalf("quick_check missing Assistant said:\n%s", quickCheckText)
		}
		if g, ok := extractQuotedFieldLine(
			driftText,
			"User goal: ",
		); !ok || !strings.Contains(g, "Live user updates") ||
			!strings.Contains(g, "make it blue") {
			t.Fatalf("mid_turn_drift User goal field missing structured goal (got=%q):\n%s", g, driftText)
		}
		if !strings.Contains(driftText, `run_js("paint blue")`) {
			t.Fatalf("mid_turn_drift missing RecentStepHistory:\n%s", driftText)
		}
		if g, ok := extractQuotedFieldLine(
			auditPrescreenText,
			"Original user goal: ",
		); !ok || !strings.Contains(g, "Live user updates") ||
			!strings.Contains(g, "make it blue") {
			t.Fatalf(
				"audit prescreen Original user goal field missing structured goal (got=%q):\n%s",
				g,
				auditPrescreenText,
			)
		}
	})

	t.Run("check_step_done_receives_recent_step_history_with_js_summary", func(t *testing.T) {
		var (
			mu           sync.Mutex
			stepDoneText string
			stepDoneSeen atomic.Bool
		)
		decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Input []struct {
					Text string `json:"text"`
				} `json:"input"`
				Questions map[string]any `json:"questions"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			var txt strings.Builder
			for _, b := range body.Input {
				txt.WriteString(b.Text)
			}
			w.Header().Set("Content-Type", "application/json")
			if body.Questions["step_done"] != nil {
				mu.Lock()
				stepDoneText = txt.String()
				mu.Unlock()
				stepDoneSeen.Store(true)
				_, _ = w.Write(
					[]byte(
						`{"answers":{"step_done":{"noul":0.20},"goal_progress":{"score":0.5},"obstacle_visible":{"choice":"none","probabilities":{"none":0.95}}}}`,
					),
				)
				return
			}
			_, _ = w.Write([]byte(`{"answers":{}}`))
		}))
		defer decSrv.Close()

		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 320, 200, makeTestPatternJPEG(t, 160, 100, 1))
		var fseq atomic.Int64
		fseq.Store(1)
		bridge := &fakePlannerBridge{}
		exec := actions.NewExecutor(actions.Config{
			Bridge:       bridge,
			Safety:       safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
			DedupeWindow: time.Nanosecond,
		})
		var (
			directiveQueued atomic.Bool
			p               *Planner
		)
		p = NewPlanner(Config{
			Mailbox:         mb,
			Executor:        exec,
			SessionContext:  NewSessionContext(),
			DecisionsClient: decisions.NewClient(decisions.Config{APIKey: "test-key", Endpoint: decSrv.URL}),
			DecisionAXControlsProvider: func() string {
				if directiveQueued.CompareAndSwap(false, true) {
					// Enqueue live directive during entry decision_hands handoff (Mutated=false,
					// longHorizon=false) so formatStructuredGoal() carries Live user updates into checkStepDone.
					p.AppendDirective("and underline it")
				}
				return ""
			},
		})
		p.skipSettleDelayInTest = true
		t.Cleanup(p.CloseJSCanvas)
		bridge.onSend = func(_ protocol.ActionCommand) {
			n := fseq.Add(1)
			_, _ = mb.Update(n, 320, 200, makeTestPatternJPEG(t, 160, 100, 4+int(n%15)))
		}

		var step atomic.Int32
		p.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			if step.Add(1) == 1 {
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
							Name: "run_js",
							Args: map[string]any{
								"title": "apply blue style",
								"code":  `await click(150, 120); say("Applied blue style");`,
							},
						}}},
					}}},
				}, nil
			}
			deadline := time.Now().Add(800 * time.Millisecond)
			for time.Now().Before(deadline) && !stepDoneSeen.Load() {
				time.Sleep(5 * time.Millisecond)
			}
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{
					Role:  genai.RoleModel,
					Parts: []*genai.Part{genai.NewPartFromText("Done.")},
				}}},
			}, nil
		}

		if _, err := p.RunTurnWithOptions(context.Background(), "Style the title", TurnOptions{
			StartComplex: true,
		}); err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		mu.Lock()
		got := stepDoneText
		mu.Unlock()
		if !stepDoneSeen.Load() {
			t.Fatal("checkStepDone did not execute")
		}
		if g, ok := extractQuotedFieldLine(
			got,
			"User goal: ",
		); !ok || !strings.Contains(g, "Live user updates") ||
			!strings.Contains(g, "and underline it") {
			t.Fatalf("checkStepDone User goal field missing structured goal (got=%q):\n%s", g, got)
		}
		if !strings.Contains(got, `run_js("apply blue style")`) || !strings.Contains(got, `said="Applied blue style"`) {
			t.Fatalf("checkStepDone did not receive RecentStepHistory JS summary:\n%s", got)
		}
	})

	t.Run("flash_lite_text_exit_step_verify_receives_goal_and_spoken", func(t *testing.T) {
		t.Setenv("ADK_COMPUTER_USE_SUPERVISOR", "off")
		t.Setenv("ADK_COMPUTER_USE_MODEL", "")
		t.Setenv("ADK_COMPUTER_USE_PLANNER_MODEL", "")
		t.Setenv("ADK_COMPUTER_USE_COMPLEX_MODEL", "")
		t.Setenv("ADK_COMPUTER_USE_START_COMPLEX", "")
		t.Setenv("ADK_COMPUTER_USE_FLASH_LITE_MIDDLE", "")

		var (
			mu             sync.Mutex
			textExitVerify string
			verifyCalls    atomic.Int32
		)
		decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Input []struct {
					Text string `json:"text"`
				} `json:"input"`
				Questions map[string]any `json:"questions"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			var txt strings.Builder
			for _, b := range body.Input {
				txt.WriteString(b.Text)
			}
			w.Header().Set("Content-Type", "application/json")
			if body.Questions["goal_visibly_achieved"] != nil {
				verifyCalls.Add(1)
				mu.Lock()
				textExitVerify = txt.String()
				mu.Unlock()
				_, _ = w.Write(
					[]byte(
						`{"answers":{"goal_visibly_achieved":{"noul":0.95},"action_missed_or_no_effect":{"noul":0.02},"needs_stronger_model":{"noul":0.01}}}`,
					),
				)
				return
			}
			_, _ = w.Write([]byte(`{"answers":{}}`))
		}))
		defer decSrv.Close()

		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 320, 200, makeTestPatternJPEG(t, 160, 100, 1))
		var fseq atomic.Int64
		fseq.Store(1)
		bridge := &fakePlannerBridge{}
		exec := actions.NewExecutor(actions.Config{
			Bridge:       bridge,
			Safety:       safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
			DedupeWindow: time.Nanosecond,
		})
		p := NewPlanner(Config{
			Mailbox:         mb,
			Executor:        exec,
			SessionContext:  NewSessionContext(),
			DecisionsClient: decisions.NewClient(decisions.Config{APIKey: "test-key", Endpoint: decSrv.URL}),
		})
		p.skipSettleDelayInTest = true
		t.Cleanup(p.CloseJSCanvas)

		bridge.onSend = func(_ protocol.ActionCommand) {
			n := fseq.Add(1)
			_, _ = mb.Update(n, 320, 200, makeTestPatternJPEG(t, 160, 100, 5+int(n)))
			if n == 2 {
				// Enqueue live directive during Step 1 so post_js_chokepoint is skipped on Step 1
				// and Step 2's Flash-Lite text-only exit runs the honesty-gate step_verify.
				p.AppendDirective("include Q4 summary")
			}
		}

		var (
			step       atomic.Int32
			step2Model string
		)
		p.generateFn = func(_ context.Context, model string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			if step.Add(1) == 1 {
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
							Name: "run_js",
							Args: map[string]any{"title": "open draft", "code": `await click(150, 150);`},
						}}},
					}}},
				}, nil
			}
			step2Model = model
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{
					Role:  genai.RoleModel,
					Parts: []*genai.Part{genai.NewPartFromText("Included Q4 summary in the draft.")},
				}}},
			}, nil
		}

		if _, err := p.RunTurnWithOptions(context.Background(), "Update quarterly draft", TurnOptions{
			PrecomputedDecision: &clickdriver.ClickPrediction{Action: "need_planner"},
		}); err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if step2Model != FlashLiteMiddleModel {
			t.Fatalf("expected Step 2 on %s, got %q", FlashLiteMiddleModel, step2Model)
		}
		if verifyCalls.Load() == 0 {
			t.Fatal("expected Flash-Lite text-exit step_verify to run")
		}
		mu.Lock()
		got := textExitVerify
		mu.Unlock()
		if g, ok := extractQuotedFieldLine(
			got,
			"User goal: ",
		); !ok || !strings.Contains(g, "Live user updates") ||
			!strings.Contains(g, "include Q4 summary") {
			t.Fatalf("Flash-Lite text-exit step_verify User goal field missing structured goal (got=%q):\n%s", g, got)
		}
		if !strings.Contains(got, `Assistant said: "Included Q4 summary in the draft."`) {
			t.Fatalf("Flash-Lite text-exit step_verify missing Assistant said:\n%s", got)
		}
	})

	t.Run("post_settle_chokepoint_receives_goal_spoken_and_no_adjacent_user_turns", func(t *testing.T) {
		t.Setenv("ADK_COMPUTER_USE_SUPERVISOR", "off")
		t.Setenv("ADK_COMPUTER_USE_MODEL", "")
		t.Setenv("ADK_COMPUTER_USE_PLANNER_MODEL", "")
		t.Setenv("ADK_COMPUTER_USE_COMPLEX_MODEL", "")
		t.Setenv("ADK_COMPUTER_USE_START_COMPLEX", "")
		t.Setenv("ADK_COMPUTER_USE_FLASH_LITE_MIDDLE", "")

		var (
			mu                  sync.Mutex
			postSettleReqText   string
			chokepointCalls     atomic.Int32
			sawPostSettleTurn   atomic.Bool
			sentPartsPreserved  atomic.Bool
			step2TrailingPartsN atomic.Int32
		)
		decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Input []struct {
					Text string `json:"text"`
				} `json:"input"`
				Questions map[string]any `json:"questions"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			var txt strings.Builder
			for _, b := range body.Input {
				txt.WriteString(b.Text)
			}
			w.Header().Set("Content-Type", "application/json")
			switch {
			case body.Questions["kind"] != nil && body.Questions["moves_ok"] == nil:
				chokepointCalls.Add(1)
				// Post-settle decision tick chokepoint (planner_loop.go:2859).
				mu.Lock()
				postSettleReqText = txt.String()
				mu.Unlock()
				_, _ = w.Write(
					[]byte(
						`{"answers":{"kind":{"choice":"stop_need_writer","probabilities":{"stop_need_writer":0.95}},"is_risky":{"noul":0.01},"needs_verbal_answer":{"noul":0.02}}}`,
					),
				)
				return
			case body.Questions["step_done"] != nil:
				// Cancel Step 3 via step_done so the post-settle tick runs at planner_loop.go:2938 -> :2950.
				_, _ = w.Write(
					[]byte(
						`{"answers":{"step_done":{"noul":0.96},"goal_progress":{"score":0.9},"obstacle_visible":{"choice":"none","probabilities":{"none":0.98}}}}`,
					),
				)
				return
			default:
				_, _ = w.Write([]byte(`{"answers":{}}`))
			}
		}))
		defer decSrv.Close()

		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 320, 200, makeTestPatternJPEG(t, 160, 100, 1))
		var fseq atomic.Int64
		fseq.Store(1)
		bridge := &fakePlannerBridge{}
		exec := actions.NewExecutor(actions.Config{
			Bridge:       bridge,
			Safety:       safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
			DedupeWindow: time.Nanosecond,
		})
		var (
			directiveQueued atomic.Bool
			p               *Planner
		)
		p = NewPlanner(Config{
			Mailbox:         mb,
			HostBridge:      bridge,
			Executor:        exec,
			SessionContext:  NewSessionContext(),
			DecisionsClient: decisions.NewClient(decisions.Config{APIKey: "test-key", Endpoint: decSrv.URL}),
			DecisionAXControlsProvider: func() string {
				if directiveQueued.CompareAndSwap(false, true) {
					p.AppendDirective("keep alignment crisp")
				}
				return ""
			},
		})
		p.skipSettleDelayInTest = true
		t.Cleanup(p.CloseJSCanvas)

		bridge.onSend = func(_ protocol.ActionCommand) {
			n := fseq.Add(1)
			_, _ = mb.Update(n, 320, 200, makeTestPatternJPEG(t, 160, 100, 4+int(n)))
		}
		bridge.onRequestFrame = func() {
			n := fseq.Add(1)
			_, _ = mb.Update(n, 320, 200, makeTestPatternJPEG(t, 160, 100, 20+int(n)))
		}

		var step atomic.Int32
		p.generateFn = func(ctx context.Context, _ string, contents []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			assertNoAdjacentRoleUser(t, contents)
			s := step.Add(1)
			switch s {
			case 1:
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
							Name: "run_js",
							Args: map[string]any{"title": "drag card", "code": `await drag(100, 100, 220, 140);`},
						}}},
					}}},
				}, nil
			case 2:
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
							Name: "run_js",
							Args: map[string]any{
								"title": "nudge and speak",
								"code":  `await click(220, 140); say("Dragged card into column B");`,
							},
						}}},
					}}},
				}, nil
			case 3:
				// Record trailing RoleUser part count before step_done cancels this LLM call.
				step2TrailingPartsN.Store(int32(len(contents[len(contents)-1].Parts)))
				<-ctx.Done()
				return nil, ctx.Err()
			default:
				last := contents[len(contents)-1]
				if last.Role == genai.RoleUser && len(last.Parts) > int(step2TrailingPartsN.Load()) {
					sentPartsPreserved.Store(true)
				}
				for _, part := range last.Parts {
					if strings.Contains(part.Text, "[POST-SETTLE CHECK]") {
						sawPostSettleTurn.Store(true)
					}
				}
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role:  genai.RoleModel,
						Parts: []*genai.Part{genai.NewPartFromText("Alignment verified.")},
					}}},
				}, nil
			}
		}

		if _, err := p.RunTurnWithOptions(context.Background(), "Move card to column B", TurnOptions{
			StartComplex: true,
		}); err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if !sawPostSettleTurn.Load() || !sentPartsPreserved.Load() {
			t.Fatalf(
				"expected post-settle refresh to append [POST-SETTLE CHECK] onto sent trailing RoleUser (sawNote=%v preserved=%v)",
				sawPostSettleTurn.Load(),
				sentPartsPreserved.Load(),
			)
		}
		mu.Lock()
		got := postSettleReqText
		mu.Unlock()
		if got == "" {
			t.Fatal("post-settle post_js_chokepoint request was not captured")
		}
		goalField, ok := extractFieldUntil(
			got,
			"Goal: ",
			"\nAssistant said:",
			"\nLast step:",
			"\nHistory:",
			"\nPLAN:",
			"\nScreen:",
			"\nItems:",
		)
		if !ok || !strings.Contains(goalField, "Live user updates") ||
			!strings.Contains(goalField, "keep alignment crisp") {
			t.Fatalf("post-settle post_js_chokepoint Goal field missing structured goal (got=%q):\n%s", goalField, got)
		}
		spokenField, ok := extractQuotedFieldLine(got, "Assistant said: ")
		if !ok || spokenField != "Dragged card into column B" {
			t.Fatalf("post-settle post_js_chokepoint Assistant said mismatch: got=%q ok=%v\n%s", spokenField, ok, got)
		}
	})
}

func TestDecisionHubDoesNotConfirmDoneWithPendingDirective(t *testing.T) {
	t.Run("done_verdict_defers_when_directive_pending", func(t *testing.T) {
		var rig *postJSChokepointTestRig
		rig = newPostJSChokepointTestRig(t, func(_ int, _ map[string]any, _ string) map[string]any {
			// Enqueue a pending directive while PredictPostJSChoice is running.
			rig.planner.AppendDirective("wait also change the title")
			return map[string]any{
				"kind": map[string]any{
					"choice":        "done",
					"probabilities": map[string]float64{"done": 0.96},
				},
				"is_risky":            map[string]any{"noul": 0.01},
				"needs_verbal_answer": map[string]any{"noul": 0.02},
			}
		})

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		inbox := NewTurnInbox(true)
		rig.planner.turnMu.Lock()
		rig.planner.turnGen++
		gen := rig.planner.turnGen
		rig.planner.turnCancel = cancel
		rig.planner.activeInbox = inbox
		rig.planner.turnMu.Unlock()
		defer func() {
			rig.planner.turnMu.Lock()
			rig.planner.turnCancel = nil
			rig.planner.activeInbox = nil
			rig.planner.turnMu.Unlock()
		}()

		out := rig.planner.runPostJSChokepoint(ctx, postJSChokepointInput{
			Goal:              "Save document",
			TurnGen:           gen,
			StepModel:         DefaultComplexModel,
			StepDeclaredDone:  true,
			AllOK:             true,
			AllowDoneFastExit: true,
			InitialFrame:      makeTestJPEG(t, 320, 200, 1),
		})
		if out.ConfirmedDone {
			t.Fatalf("expected ConfirmedDone=false when directive is pending, got %+v", out)
		}
		if !out.LastVerdictDone {
			t.Fatalf("expected LastVerdictDone=true, got %+v", out)
		}
		if out.RejectedPrematureDone {
			t.Fatalf("expected RejectedPrematureDone=false on pending directive deferral, got %+v", out)
		}
	})

	t.Run("stage_blockRes_done_defers_when_directive_pending", func(t *testing.T) {
		rig := newPostJSChokepointTestRig(t, func(_ int, qs map[string]any, _ string) map[string]any {
			slot := ""
			if slotQ, ok := qs["slot"].(map[string]any); ok {
				if crit, ok := slotQ["criteria"].(map[string]any); ok {
					for k := range crit {
						slot = k
						break
					}
				}
			}
			return map[string]any{
				"kind": map[string]any{
					"choice":        "run_slot",
					"probabilities": map[string]float64{"run_slot": 0.95},
				},
				"slot":                map[string]any{"choice": slot, "probabilities": map[string]float64{slot: 0.95}},
				"is_risky":            map[string]any{"noul": 0.01},
				"needs_verbal_answer": map[string]any{"noul": 0.02},
			}
		})

		// Seed a runnable [risk=low] stage whose execution finishes with done().
		// Use bridge.onSend to enqueue a live directive while the stage executes!
		rig.bridge.onSend = func(_ protocol.ActionCommand) {
			rig.planner.AppendDirective("actually keep the sidebar open")
		}
		res, err := rig.planner.JSCanvas().RunOneShot(context.Background(), jscanvas.BlockSpec{
			Producer: jscanvas.ProducerPlanner,
			Title:    "arm stage",
			Code: strings.Join([]string{
				"// PLAN: Finish setup",
				"// [ ] Finish setup",
				"// @stage:finish_now [risk=low] when: always",
				"// await click(150, 150);",
				`// done("Finished setup");`,
			}, "\n"),
			PersistBindings: true,
		})
		if err != nil || !res.OK {
			t.Fatalf("seed stage: err=%v res=%+v", err, res)
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		inbox := NewTurnInbox(true)
		rig.planner.turnMu.Lock()
		rig.planner.turnGen++
		gen := rig.planner.turnGen
		rig.planner.turnCancel = cancel
		rig.planner.activeInbox = inbox
		rig.planner.turnMu.Unlock()
		defer func() {
			rig.planner.turnMu.Lock()
			rig.planner.turnCancel = nil
			rig.planner.activeInbox = nil
			rig.planner.turnMu.Unlock()
		}()

		out := rig.planner.runPostJSChokepoint(ctx, postJSChokepointInput{
			Goal:              "Finish setup",
			TurnGen:           gen,
			StepModel:         DefaultComplexModel,
			StepDeclaredDone:  false,
			AllOK:             true,
			AllowDoneFastExit: true,
			InitialFrame:      makeTestJPEG(t, 320, 200, 1),
		})
		if out.ConfirmedDone {
			t.Fatalf("expected ConfirmedDone=false when directive arrived during stage done(), got %+v", out)
		}
		if !out.LastVerdictDone {
			t.Fatalf("expected LastVerdictDone=true, got %+v", out)
		}
	})

	t.Run("watch_handoff_defers_when_directive_pending", func(t *testing.T) {
		runWatchCase := func(t *testing.T, enqueueDirective bool) postJSChokepointOutcome {
			t.Helper()
			var rig *postJSChokepointTestRig
			rig = newPostJSChokepointTestRig(t, func(_ int, _ map[string]any, _ string) map[string]any {
				if enqueueDirective {
					rig.planner.AppendDirective("also notify slack")
				}
				return map[string]any{
					"kind": map[string]any{
						"choice":        "waiting_on_stage",
						"probabilities": map[string]float64{"waiting_on_stage": 0.95},
					},
					"is_risky":            map[string]any{"noul": 0.01},
					"needs_verbal_answer": map[string]any{"noul": 0.02},
				}
			})
			res, err := rig.planner.JSCanvas().RunOneShot(context.Background(), jscanvas.BlockSpec{
				Producer: jscanvas.ProducerPlanner,
				Title:    "arm watch stage",
				Code: strings.Join([]string{
					"// PLAN: Watch build",
					"// [ ] Wait for green check",
					"// @stage:ack_green [risk=low] when: green check visible",
					"// await click(100, 100);",
				}, "\n"),
				PersistBindings: true,
			})
			if err != nil || !res.OK {
				t.Fatalf("seed watch stage: err=%v res=%+v", err, res)
			}

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			inbox := NewTurnInbox(true)
			rig.planner.turnMu.Lock()
			rig.planner.turnGen++
			gen := rig.planner.turnGen
			rig.planner.turnCancel = cancel
			rig.planner.activeInbox = inbox
			rig.planner.turnMu.Unlock()
			defer func() {
				rig.planner.turnMu.Lock()
				rig.planner.turnCancel = nil
				rig.planner.activeInbox = nil
				rig.planner.turnMu.Unlock()
			}()

			return rig.planner.runPostJSChokepoint(ctx, postJSChokepointInput{
				Goal:              "Watch build",
				TurnGen:           gen,
				StepModel:         DefaultComplexModel,
				StepDeclaredDone:  true,
				HasGroundedReply:  true,
				AllowWatchHandoff: true,
				AllOK:             true,
				InitialFrame:      makeTestJPEG(t, 320, 200, 1),
			})
		}

		// Control: without a pending directive, watch handoff confirms done + WatchedUnresolved.
		ctrl := runWatchCase(t, false)
		if !ctrl.ConfirmedDone || !ctrl.WatchedUnresolved {
			t.Fatalf("expected watch handoff control ConfirmedDone=true WatchedUnresolved=true, got %+v", ctrl)
		}

		// With pending directive: watch handoff defers (planner_decision_hands.go:1830).
		got := runWatchCase(t, true)
		if got.ConfirmedDone || got.WatchedUnresolved {
			t.Fatalf("expected watch handoff to defer when directive pending, got %+v", got)
		}
		if !got.LastVerdictDone || got.RejectedPrematureDone {
			t.Fatalf("expected LastVerdictDone=true RejectedPrematureDone=false, got %+v", got)
		}
	})
}

func TestStaleObstacleDroppedAfterMutation(t *testing.T) {
	t.Parallel()

	var (
		obstacleCalled atomic.Bool
		driftCalled    atomic.Bool
	)
	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Questions map[string]any `json:"questions"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case body.Questions["step_done"] != nil:
			obstacleCalled.Store(true)
			_, _ = w.Write(
				[]byte(
					`{"answers":{"step_done":{"noul":0.20},"goal_progress":{"score":0.5},"obstacle_visible":{"choice":"form_error","probabilities":{"none":0.05,"form_error":0.91}}}}`,
				),
			)
		case body.Questions["wrong_window_or_stuck"] != nil:
			driftCalled.Store(true)
			_, _ = w.Write(
				[]byte(
					`{"answers":{"on_track":{"noul":0.10},"wrong_window_or_stuck":{"noul":0.90},"goal_achieved":{"noul":0.05}}}`,
				),
			)
		default:
			_, _ = w.Write([]byte(`{"answers":{}}`))
		}
	}))
	defer decSrv.Close()

	mb := NewFrameMailbox()
	_, _ = mb.Update(1, 320, 200, makeTestPatternJPEG(t, 160, 100, 1))
	var fseq atomic.Int64
	fseq.Store(1)
	bridge := &fakePlannerBridge{
		onSend: func(_ protocol.ActionCommand) {
			n := fseq.Add(1)
			_, _ = mb.Update(n, 320, 200, makeTestPatternJPEG(t, 160, 100, 10+int(n%20)))
		},
	}
	exec := actions.NewExecutor(actions.Config{
		Bridge:       bridge,
		Safety:       safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		DedupeWindow: time.Nanosecond,
	})
	sc := NewSessionContext()
	p := NewPlanner(Config{
		Mailbox:         mb,
		Executor:        exec,
		SessionContext:  sc,
		DecisionsClient: decisions.NewClient(decisions.Config{APIKey: "test-key", Endpoint: decSrv.URL}),
	})
	p.skipSettleDelayInTest = true

	var (
		step             atomic.Int32
		sawStaleObstacle atomic.Bool
		sawStaleDrift    atomic.Bool
	)
	p.generateFn = func(_ context.Context, _ string, contents []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
		s := step.Add(1)
		if s == 3 {
			// Step 3 (step=2) launches both parallel step_done (obstacle) and drift; wait for both to finish.
			deadline := time.Now().Add(800 * time.Millisecond)
			for time.Now().Before(deadline) && (!obstacleCalled.Load() || !driftCalled.Load()) {
				time.Sleep(5 * time.Millisecond)
			}
			time.Sleep(20 * time.Millisecond)
		}
		if s == 4 {
			for _, c := range contents {
				for _, part := range c.Parts {
					if strings.Contains(part.Text, "[DECISIONS OBSTACLE:") {
						sawStaleObstacle.Store(true)
					}
					if strings.Contains(part.Text, "[DECISIONS DRIFT ALERT:") {
						sawStaleDrift.Store(true)
					}
				}
			}
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{
					Role:  genai.RoleModel,
					Parts: []*genai.Part{genai.NewPartFromText("Done.")},
				}}},
			}, nil
		}
		return &genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{{Content: &genai.Content{
				Role: genai.RoleModel,
				Parts: []*genai.Part{
					{
						FunctionCall: &genai.FunctionCall{
							Name: "run_js",
							Args: map[string]any{"code": fmt.Sprintf("await click(%d, 150);", 150+int(s)*60)},
						},
					},
				},
			}}},
		}, nil
	}

	if _, err := p.RunTurnWithOptions(context.Background(), "Submit form cleanly", TurnOptions{}); err != nil {
		t.Fatalf("RunTurnWithOptions: %v", err)
	}
	if !obstacleCalled.Load() || !driftCalled.Load() {
		t.Fatalf(
			"expected both obstacle (%v) and drift (%v) checks to execute",
			obstacleCalled.Load(),
			driftCalled.Load(),
		)
	}
	if sawStaleObstacle.Load() {
		t.Fatal("stale [DECISIONS OBSTACLE:] was injected after Step 3 visually mutated the screen")
	}
	if sawStaleDrift.Load() {
		t.Fatal("stale [DECISIONS DRIFT ALERT:] was injected after Step 3 visually mutated the screen")
	}
	for _, ins := range sc.Snapshot().Insights {
		if ins.Source == "decisions_obstacle" || ins.Source == "decisions_drift" {
			t.Fatalf("SessionContext must not record %s insight, got %+v", ins.Source, sc.Snapshot().Insights)
		}
	}
}

func TestNoMonitorOnFrameChokepointJudged(t *testing.T) {
	runCase := func(t *testing.T, chokepointSucceeds bool) int32 {
		t.Helper()
		t.Setenv("ADK_COMPUTER_USE_SUPERVISOR", "")
		t.Setenv("ADK_COMPUTER_USE_MODEL", "")
		t.Setenv("ADK_COMPUTER_USE_PLANNER_MODEL", "")
		t.Setenv("ADK_COMPUTER_USE_COMPLEX_MODEL", "")
		t.Setenv("ADK_COMPUTER_USE_START_COMPLEX", "")
		t.Setenv("ADK_COMPUTER_USE_FLASH_LITE_MIDDLE", "")

		decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Questions map[string]any `json:"questions"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			w.Header().Set("Content-Type", "application/json")
			if body.Questions["goal_visibly_achieved"] != nil {
				_, _ = w.Write(
					[]byte(
						`{"answers":{"goal_visibly_achieved":{"noul":0.10},"action_missed_or_no_effect":{"noul":0.80},"needs_stronger_model":{"noul":0.10}}}`,
					),
				)
				return
			}
			if body.Questions["kind"] != nil && body.Questions["moves_ok"] == nil {
				if !chokepointSucceeds {
					http.Error(w, "boom", http.StatusInternalServerError)
					return
				}
				_, _ = w.Write(
					[]byte(
						`{"answers":{"kind":{"choice":"stop_need_writer","probabilities":{"stop_need_writer":0.92}},"is_risky":{"noul":0.01},"needs_verbal_answer":{"noul":0.02}}}`,
					),
				)
				return
			}
			_, _ = w.Write([]byte(`{"answers":{}}`))
		}))
		defer decSrv.Close()

		mb := NewFrameMailbox()
		img1 := makeTestPatternJPEG(t, 160, 100, 1)
		img2 := makeTestPatternJPEG(t, 160, 100, 11)
		img3 := makeTestPatternJPEG(t, 160, 100, 22)
		_, _ = mb.Update(1, 320, 200, img1)
		var fseq atomic.Int64
		fseq.Store(1)
		var step atomic.Int32
		bridge := &fakePlannerBridge{
			onSend: func(_ protocol.ActionCommand) {
				n := fseq.Add(1)
				switch step.Load() {
				case 1:
					_, _ = mb.Update(n, 320, 200, img2)
				case 2:
					_, _ = mb.Update(n, 320, 200, img3)
				default:
					// Step 3: bumped FrameID with IDENTICAL JPEG bytes -> real HasVisualNoChange=true!
					_, _ = mb.Update(n, 320, 200, img3)
				}
			},
		}
		exec := actions.NewExecutor(actions.Config{
			Bridge:               bridge,
			Safety:               safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
			DedupeWindow:         time.Nanosecond,
			PostActionRetryDelay: time.Millisecond,
			FrameSnapshot: func() actions.FrameInfo {
				f := mb.Latest()
				if f == nil {
					return actions.FrameInfo{}
				}
				return actions.FrameInfo{
					FrameID: f.FrameID,
					Width:   f.Width,
					Height:  f.Height,
					JPEG:    f.JPEG,
					Decoded: f.Decoded,
				}
			},
		})
		var step3SawNoVisualChg atomic.Bool
		p := NewPlanner(Config{
			Mailbox:         mb,
			HostBridge:      bridge,
			Executor:        exec,
			SessionContext:  NewSessionContext(),
			DecisionsClient: decisions.NewClient(decisions.Config{APIKey: "test-key", Endpoint: decSrv.URL}),
			OnDebugEvent: func(kind string, data map[string]any, _ []byte, _ int64) {
				if kind == "planner_step" {
					if st, ok := data["step"].(int); ok && st == 3 {
						if noChg, ok := data["visual_no_chg"].(bool); ok && noChg {
							step3SawNoVisualChg.Store(true)
						}
					}
				}
			},
		})
		p.skipSettleDelayInTest = true
		t.Cleanup(p.CloseJSCanvas)

		var monitorCalls atomic.Int32
		p.supervisorFn = func(_ context.Context, mode string, _ string, _ []byte, _ string) (string, error) {
			if mode == "monitor" {
				monitorCalls.Add(1)
				return "OK", nil
			}
			return "COMPLETE", nil
		}

		p.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			s := step.Add(1)
			switch s {
			case 1, 2:
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
							Name: "run_js",
							Args: map[string]any{
								"title": fmt.Sprintf("step %d", s),
								"code":  fmt.Sprintf("await click(%d, 140);", 100+int(s)*50),
							},
						}}},
					}}},
				}, nil
			case 3:
				// Step 3 (step==2, stepNum==3; monitorInterval==6 with HostBridge on complexModel):
				// NO done() call so ONLY real HasVisualNoChange=true triggers troubleTrigger when !PostJSEvaluated!
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
							Name: "run_js",
							Args: map[string]any{"title": "dead click", "code": `await click(320, 140);`},
						}}},
					}}},
				}, nil
			default:
				// Give any async monitor goroutine a brief chance to launch.
				time.Sleep(40 * time.Millisecond)
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role:  genai.RoleModel,
						Parts: []*genai.Part{genai.NewPartFromText("Finished.")},
					}}},
				}, nil
			}
		}

		if _, err := p.RunTurnWithOptions(context.Background(), "Complete workflow", TurnOptions{
			StartComplex:        true,
			PrecomputedDecision: &clickdriver.ClickPrediction{Action: "need_planner"},
		}); err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if !step3SawNoVisualChg.Load() {
			t.Fatalf(
				"expected Step 3 to produce real HasVisualNoChange=true (chokepointSucceeds=%v)",
				chokepointSucceeds,
			)
		}
		return monitorCalls.Load()
	}

	if got := runCase(t, true); got != 0 {
		t.Fatalf("expected 0 monitor calls when post_js_chokepoint already judged HasVisualNoChange frame, got %d", got)
	}
	if got := runCase(t, false); got == 0 {
		t.Fatalf("expected monitor fallback on real HasVisualNoChange when post_js_chokepoint was not evaluated, got 0")
	}
}

func TestQuickCheckCancelDoesNotSilence(t *testing.T) {
	t.Setenv("ADK_COMPUTER_USE_SUPERVISOR", "")
	t.Setenv("ADK_COMPUTER_USE_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_PLANNER_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_COMPLEX_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_START_COMPLEX", "")
	t.Setenv("ADK_COMPUTER_USE_FLASH_LITE_MIDDLE", "")

	var (
		qcCalls      atomic.Int32
		qc3Completed atomic.Bool
		qc2Entered   = make(chan struct{}, 1)
		qc2Cancelled = make(chan struct{})
		qc2Once      sync.Once
	)
	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Questions map[string]any `json:"questions"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		if body.Questions["moves_ok"] != nil {
			n := qcCalls.Add(1)
			if n == 2 {
				// M1: cancel the quick_check running DURING step 3 (stepNum==3, where periodicMonitor
				// and modelDeclaredDoneMonitor both fire at the end of step 3 if quickCheckSilent==true).
				select {
				case qc2Entered <- struct{}{}:
				default:
				}
				<-r.Context().Done()
				qc2Once.Do(func() { close(qc2Cancelled) })
				return
			}
			_, _ = w.Write(
				[]byte(
					`{"answers":{"moves_ok":{"noul":0.95},"finished":{"noul":0.10},"awaiting_user_input":{"noul":0.01},"kind":{"choice":"progress"}}}`,
				),
			)
			if n >= 3 {
				qc3Completed.Store(true)
			}
			return
		}
		if body.Questions["goal_visibly_achieved"] != nil {
			// Wait for Step 3's cancelled quick_check goroutine to finish before Step 3 reaches
			// quickCheckOwnsMonitor, making unconditional quickCheckSilent.Store(!ok) fail deterministically!
			select {
			case <-qc2Cancelled:
				time.Sleep(25 * time.Millisecond)
			case <-time.After(500 * time.Millisecond):
			}
			_, _ = w.Write(
				[]byte(
					`{"answers":{"goal_visibly_achieved":{"noul":0.10},"action_missed_or_no_effect":{"noul":0.10},"needs_stronger_model":{"noul":0.05}}}`,
				),
			)
			return
		}
		if body.Questions["task_complete"] != nil {
			_, _ = w.Write(
				[]byte(
					`{"answers":{"task_complete":{"noul":0.95},"needs_more_actions":{"noul":0.03},"awaiting_user_input":{"noul":0.02}}}`,
				),
			)
			return
		}
		_, _ = w.Write([]byte(`{"answers":{}}`))
	}))
	defer decSrv.Close()

	mb := NewFrameMailbox()
	_, _ = mb.Update(1, 320, 200, makeTestPatternJPEG(t, 160, 100, 1))
	var fseq atomic.Int64
	fseq.Store(1)
	bridge := &fakePlannerBridge{
		onSend: func(_ protocol.ActionCommand) {
			n := fseq.Add(1)
			_, _ = mb.Update(n, 320, 200, makeTestPatternJPEG(t, 160, 100, 5+int(n%15)))
		},
	}
	exec := actions.NewExecutor(actions.Config{
		Bridge:       bridge,
		Safety:       safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		DedupeWindow: time.Nanosecond,
	})
	p := NewPlanner(Config{
		Mailbox:         mb,
		Executor:        exec,
		SessionContext:  NewSessionContext(),
		DecisionsClient: decisions.NewClient(decisions.Config{APIKey: "test-key", Endpoint: decSrv.URL}),
	})
	p.skipSettleDelayInTest = true

	var monitorCalls atomic.Int32
	p.supervisorFn = func(_ context.Context, mode string, _ string, _ []byte, _ string) (string, error) {
		if mode == "monitor" {
			monitorCalls.Add(1)
			return "OK", nil
		}
		return "COMPLETE", nil
	}

	var step atomic.Int32
	p.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
		s := step.Add(1)
		switch s {
		case 1:
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{
					Role: genai.RoleModel,
					Parts: []*genai.Part{
						{
							FunctionCall: &genai.FunctionCall{
								Name: "run_js",
								Args: map[string]any{"code": "await click(120, 120);"},
							},
						},
					},
				}}},
			}, nil
		case 2:
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{
					Role: genai.RoleModel,
					Parts: []*genai.Part{
						{
							FunctionCall: &genai.FunctionCall{
								Name: "run_js",
								Args: map[string]any{"code": "await click(200, 120);"},
							},
						},
					},
				}}},
			}, nil
		case 3:
			// Wait for quick_check #2 (running during step 3) to enter HTTP handler, then return run_js
			// so stepChecksCancel cancels quick_check #2 and Step 4 runs quick_check #3!
			select {
			case <-qc2Entered:
			case <-time.After(500 * time.Millisecond):
			}
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{
					Role: genai.RoleModel,
					Parts: []*genai.Part{
						{
							FunctionCall: &genai.FunctionCall{
								Name: "run_js",
								Args: map[string]any{"code": "await click(280, 120);"},
							},
						},
					},
				}}},
			}, nil
		default:
			// Wait for quick_check #3 on step 4 and any potential async monitor from step 3.
			deadline := time.Now().Add(600 * time.Millisecond)
			for time.Now().Before(deadline) && !qc3Completed.Load() {
				time.Sleep(5 * time.Millisecond)
			}
			time.Sleep(30 * time.Millisecond)
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{
					Role:  genai.RoleModel,
					Parts: []*genai.Part{genai.NewPartFromText("Done.")},
				}}},
			}, nil
		}
	}

	if _, err := p.RunTurnWithOptions(context.Background(), "Click three controls", TurnOptions{
		StartComplex:        true,
		PrecomputedDecision: &clickdriver.ClickPrediction{Action: "need_planner"},
	}); err != nil {
		t.Fatalf("RunTurnWithOptions: %v", err)
	}
	if qcCalls.Load() < 3 || !qc3Completed.Load() {
		t.Fatalf(
			"expected quick_check #2 cancelled during step 3 and #3 succeeded on step 4 (calls=%d qc3Completed=%v)",
			qcCalls.Load(),
			qc3Completed.Load(),
		)
	}
	if monitorCalls.Load() != 0 {
		t.Fatalf(
			"cancelled quick_check during step 3 must not silence quickCheckOwnsMonitor and wake supervisor monitor, got monitorCalls=%d",
			monitorCalls.Load(),
		)
	}
}

func TestFrameRefreshLeavesOneFrameAndNoAdjacentUserTurns(t *testing.T) {
	t.Parallel()

	viewFileImg := []byte("view-file-page-1")
	screen1 := []byte("screen-frame-1")
	screen2 := []byte("screen-frame-2")
	screen3 := []byte("screen-frame-3")
	roiCrop := []byte("roi-zoom-crop")

	// 1. Unsent trailing RoleUser with a view_file inline image + main screenshot + ROI crop:
	//    refreshTrailingFrame replaces ONLY the first non-view_file image (screen1 -> screen2).
	contents := []*genai.Content{
		{Role: genai.RoleUser, Parts: []*genai.Part{genai.NewPartFromText("Turn 0")}},
		{Role: genai.RoleModel, Parts: []*genai.Part{genai.NewPartFromText("Step 1")}},
		{Role: genai.RoleUser, Parts: []*genai.Part{
			genai.NewPartFromBytes(viewFileImg, "image/jpeg"),
			genai.NewPartFromText("[view_file inline image: /tmp/doc.pdf (page 1)]"),
			genai.NewPartFromBytes(screen1, "image/jpeg"),
			genai.NewPartFromText("step note"),
		}},
	}

	refreshed := refreshTrailingFrame(contents, 1, screen2, "[LIVE FRAME REFRESH]")
	if len(refreshed) != 3 {
		t.Fatalf("expected 3 turns (no adjacent RoleUser), got %d", len(refreshed))
	}
	for i := 1; i < len(refreshed); i++ {
		if refreshed[i-1].Role == genai.RoleUser && refreshed[i].Role == genai.RoleUser {
			t.Fatalf("adjacent RoleUser turns at %d and %d", i-1, i)
		}
	}
	var nonViewImgs [][]byte
	var sawViewFile bool
	for idx, p := range refreshed[2].Parts {
		if p.InlineData != nil && strings.HasPrefix(p.InlineData.MIMEType, "image/") {
			if isViewFileInlineImagePart(refreshed[2].Parts, idx) {
				if bytes.Equal(p.InlineData.Data, viewFileImg) {
					sawViewFile = true
				}
			} else {
				nonViewImgs = append(nonViewImgs, p.InlineData.Data)
			}
		}
	}
	if !sawViewFile {
		t.Fatal("view_file inline image was unexpectedly overwritten")
	}
	if len(nonViewImgs) != 1 || !bytes.Equal(nonViewImgs[0], screen2) {
		t.Fatalf("expected exactly 1 non-view_file frame equal to screen2, got %d frames", len(nonViewImgs))
	}

	// 2. replaceFramePart on sl.RespParts with screenshot + ROI crop replaces screenshot in place.
	respParts := []*genai.Part{
		genai.NewPartFromBytes(screen1, "image/jpeg"),
		genai.NewPartFromBytes(roiCrop, "image/jpeg"),
		genai.NewPartFromText("[1:1 NATIVE ZOOM CROP]"),
	}
	replaced := replaceFramePart(respParts, screen3)
	if !bytes.Equal(replaced[0].InlineData.Data, screen3) || !bytes.Equal(replaced[1].InlineData.Data, roiCrop) {
		t.Fatalf("replaceFramePart did not replace main frame while preserving ROI crop")
	}
	if !bytes.Equal(respParts[0].InlineData.Data, screen1) {
		t.Fatal("replaceFramePart mutated original slice in place")
	}

	// 3. Trailing RoleModel appends one new RoleUser turn (no adjacent RoleUser).
	endingModel := []*genai.Content{
		{Role: genai.RoleUser, Parts: []*genai.Part{genai.NewPartFromText("Turn 0")}},
		{Role: genai.RoleModel, Parts: []*genai.Part{genai.NewPartFromText("Step 1")}},
	}
	withUser := refreshTrailingFrame(endingModel, 2, screen2, "note")
	if len(withUser) != 3 || withUser[2].Role != genai.RoleUser {
		t.Fatalf("expected new RoleUser appended after RoleModel, got len=%d", len(withUser))
	}
}

func TestRefreshTrailingFrameNeverEditsSentParts(t *testing.T) {
	t.Parallel()

	img1 := []byte("sent-turn-image-1")
	img2 := []byte("fresh-image-2")
	origImgPart := genai.NewPartFromBytes(img1, "image/jpeg")
	origTextPart := genai.NewPartFromText("original user prompt")
	origTurn := &genai.Content{
		Role:  genai.RoleUser,
		Parts: []*genai.Part{origImgPart, origTextPart},
	}
	contents := []*genai.Content{origTurn}

	// sent == len(contents): trailing RoleUser turn was ALREADY sent to the model.
	updated := refreshTrailingFrame(contents, len(contents), img2, "[POST-SETTLE CHECK]")
	if len(updated) != 1 {
		t.Fatalf("expected 1 turn (no adjacent RoleUser), got %d", len(updated))
	}
	// Original turn and parts slice must be completely untouched.
	if len(origTurn.Parts) != 2 || origTurn.Parts[0] != origImgPart || origTurn.Parts[1] != origTextPart {
		t.Fatalf("refreshTrailingFrame mutated original sent Content in place: %+v", origTurn.Parts)
	}
	if !bytes.Equal(origImgPart.InlineData.Data, img1) {
		t.Fatal("original sent image bytes were modified")
	}
	// Updated turn preserves sent parts [0..1] byte-identically and ONLY appends [2..3].
	if len(updated[0].Parts) != 4 {
		t.Fatalf("expected 4 parts (2 sent preserved + 2 appended), got %d", len(updated[0].Parts))
	}
	if updated[0].Parts[0] != origImgPart || !bytes.Equal(updated[0].Parts[0].InlineData.Data, img1) {
		t.Fatal("sent part[0] was replaced instead of preserved")
	}
	if updated[0].Parts[1] != origTextPart || updated[0].Parts[1].Text != "original user prompt" {
		t.Fatal("sent part[1] was modified")
	}
	if updated[0].Parts[2].InlineData == nil || !bytes.Equal(updated[0].Parts[2].InlineData.Data, img2) {
		t.Fatal("fresh image was not appended as part[2]")
	}
	if updated[0].Parts[3].Text != "[POST-SETTLE CHECK]" {
		t.Fatalf("note was not appended as part[3], got %q", updated[0].Parts[3].Text)
	}
}

func TestRefreshTrailingFramePreservesInitialHandoffImage(t *testing.T) {
	t.Parallel()

	initialImg := makeTestPatternJPEG(t, 160, 100, 1)
	currentImg := makeTestPatternJPEG(t, 160, 100, 2)
	freshImg1 := makeTestPatternJPEG(t, 160, 100, 3)
	freshImg2 := makeTestPatternJPEG(t, 160, 100, 4)

	t.Run("buildModelHandoffContent", func(t *testing.T) {
		hc := buildModelHandoffContent(initialImg, currentImg, "Ship report", false, "", "", 1, nil, nil, "", 0, "", "")
		if len(hc.Parts) != 3 {
			t.Fatalf("expected [initial, current, text], got %d parts", len(hc.Parts))
		}
		got := refreshTrailingFrame([]*genai.Content{hc}, 0, freshImg1, "[LIVE FRAME REFRESH]")
		assertNoAdjacentRoleUser(t, got)
		if len(got) != 1 || len(got[0].Parts) != 4 {
			t.Fatalf("expected 1 turn with 4 parts, got len=%d parts=%d", len(got), len(got[0].Parts))
		}
		if !bytes.Equal(got[0].Parts[0].InlineData.Data, initialImg) {
			t.Fatal("H1 regression: part[0] (initial Step-0 screen) was overwritten instead of preserved")
		}
		if !bytes.Equal(got[0].Parts[1].InlineData.Data, freshImg1) {
			t.Fatal("H1 regression: part[1] (CURRENT live screen) was not replaced with freshImg1")
		}
		if !strings.Contains(got[0].Parts[2].Text, "2nd image = CURRENT live screen") {
			t.Fatalf("handoff text part corrupted: %q", got[0].Parts[2].Text)
		}
		if got[0].Parts[3].Text != "[LIVE FRAME REFRESH]" {
			t.Fatalf("missing refresh note, got %q", got[0].Parts[3].Text)
		}
		// Original handoff content slice must remain untouched.
		if !bytes.Equal(hc.Parts[1].InlineData.Data, currentImg) {
			t.Fatal("refreshTrailingFrame mutated original handoff content in place")
		}
		// Calling refreshTrailingFrame a second time while still unsent replaces part[1] again.
		got2 := refreshTrailingFrame(got, 0, freshImg2, "[SECOND REFRESH]")
		if !bytes.Equal(got2[0].Parts[0].InlineData.Data, initialImg) ||
			!bytes.Equal(got2[0].Parts[1].InlineData.Data, freshImg2) {
			t.Fatal("second refreshTrailingFrame did not keep initialImg at part[0] and update part[1] to freshImg2")
		}
	})

	t.Run("flattenCrossModelContents", func(t *testing.T) {
		raw := []*genai.Content{
			{
				Role: genai.RoleUser,
				Parts: []*genai.Part{
					genai.NewPartFromBytes(initialImg, "image/jpeg"),
					genai.NewPartFromText("User goal: Update table"),
				},
			},
			{
				Role: genai.RoleModel,
				Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
					Name: "click",
					Args: map[string]any{"x": 100, "y": 100},
				}}},
			},
			{
				Role: genai.RoleUser,
				Parts: []*genai.Part{
					genai.NewPartFromFunctionResponse("click", map[string]any{"ok": true}),
					genai.NewPartFromBytes(currentImg, "image/jpeg"),
				},
			},
		}
		flat := flattenCrossModelContents(raw)
		if len(flat) != 1 || len(flat[0].Parts) != 3 {
			t.Fatalf(
				"expected 1 flattened turn with [initial, current, text], got len=%d parts=%d",
				len(flat),
				len(flat[0].Parts),
			)
		}
		got := refreshTrailingFrame(flat, 0, freshImg1, "[LIVE FRAME REFRESH]")
		assertNoAdjacentRoleUser(t, got)
		if !bytes.Equal(got[0].Parts[0].InlineData.Data, initialImg) {
			t.Fatal("H1 regression: flattenCrossModelContents part[0] (initial) was overwritten")
		}
		if !bytes.Equal(got[0].Parts[1].InlineData.Data, freshImg1) {
			t.Fatal("H1 regression: flattenCrossModelContents part[1] (CURRENT) was not replaced with freshImg1")
		}
	})
}

func TestLoopIdleRefreshAfterEscalationPreservesInitialFrame(t *testing.T) {
	t.Setenv("ADK_COMPUTER_USE_SUPERVISOR", "off")
	t.Setenv("ADK_COMPUTER_USE_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_PLANNER_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_COMPLEX_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_START_COMPLEX", "")
	t.Setenv("ADK_COMPUTER_USE_FLASH_LITE_MIDDLE", "")

	initialImg := makeTestPatternJPEG(t, 160, 100, 1)
	step1Img := makeTestPatternJPEG(t, 160, 100, 9)
	freshImg := makeTestPatternJPEG(t, 160, 100, 19)

	mb := NewFrameMailbox()
	_, _ = mb.Update(1, 160, 100, initialImg)
	var (
		fseq             atomic.Int64
		idleRefreshReady atomic.Bool
	)
	fseq.Store(1)
	bridge := &fakePlannerBridge{}
	bridge.onSend = func(_ protocol.ActionCommand) {
		n := fseq.Add(1)
		_, _ = mb.Update(n, 160, 100, step1Img)
	}
	bridge.onRequestFrame = func() {
		if idleRefreshReady.Load() {
			n := fseq.Add(1)
			_, _ = mb.Update(n, 160, 100, freshImg)
		}
	}
	exec := actions.NewExecutor(actions.Config{
		Bridge:       bridge,
		Safety:       safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		DedupeWindow: time.Nanosecond,
	})
	p := NewPlanner(Config{
		Mailbox:        mb,
		HostBridge:     bridge,
		Executor:       exec,
		SessionContext: NewSessionContext(),
		OnDebugEvent: func(kind string, data map[string]any, _ []byte, _ int64) {
			if kind == "planner_step" {
				if st, ok := data["step"].(int); ok && st == 1 {
					// Step 1 finished and built the handoff content; age the frame so Step 2 triggers idle refresh.
					idleRefreshReady.Store(true)
					ageLatestFrame(mb, 2*time.Second)
				}
			}
		},
	})
	p.skipSettleDelayInTest = true
	t.Cleanup(p.CloseJSCanvas)

	var (
		step             atomic.Int32
		step2Model       string
		step2Imgs        [][]byte
		step2SawRefresh  bool
		step2TurnCount   int
		step1InitialSent []byte
	)
	p.generateFn = func(_ context.Context, model string, contents []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
		assertNoAdjacentRoleUser(t, contents)
		if step.Add(1) == 1 {
			for _, part := range contents[0].Parts {
				if isInlineImagePart(part) {
					step1InitialSent = append([]byte(nil), part.InlineData.Data...)
					break
				}
			}
			// Flash-Lite mutates then throws inside run_js -> triggers sticky escalation + buildModelHandoffContent!
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{
					Role: genai.RoleModel,
					Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
						Name: "run_js",
						Args: map[string]any{
							"title": "escalate after click",
							"code":  `await click(120, 120); throw new Error("needs helium");`,
						},
					}}},
				}}},
			}, nil
		}
		step2Model = model
		step2TurnCount = len(contents)
		for _, part := range contents[0].Parts {
			if isInlineImagePart(part) {
				step2Imgs = append(step2Imgs, append([]byte(nil), part.InlineData.Data...))
			}
			if strings.Contains(part.Text, "[LIVE FRAME REFRESH]") {
				step2SawRefresh = true
			}
		}
		return &genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{{Content: &genai.Content{
				Role:  genai.RoleModel,
				Parts: []*genai.Part{genai.NewPartFromText("Recovered cleanly.")},
			}}},
		}, nil
	}

	if _, err := p.RunTurnWithOptions(context.Background(), "Recover after error", TurnOptions{
		PrecomputedDecision: &clickdriver.ClickPrediction{Action: "need_planner"},
	}); err != nil {
		t.Fatalf("RunTurnWithOptions: %v", err)
	}
	if step2Model != DefaultComplexModel {
		t.Fatalf("expected Step 2 escalated to %s, got %q", DefaultComplexModel, step2Model)
	}
	if step2TurnCount != 1 || !step2SawRefresh {
		t.Fatalf(
			"expected 1 handoff turn with [LIVE FRAME REFRESH], got turns=%d sawRefresh=%v",
			step2TurnCount,
			step2SawRefresh,
		)
	}
	if len(step2Imgs) != 2 {
		t.Fatalf("expected exactly 2 images [initial, fresh] on escalated handoff turn, got %d", len(step2Imgs))
	}
	if !bytes.Equal(step2Imgs[0], step1InitialSent) {
		t.Fatal("H1 loop regression: handoff part[0] did not preserve initial Step-0 screen after idle refresh")
	}
	if !bytes.Equal(step2Imgs[1], freshImg) || bytes.Equal(step2Imgs[1], step1Img) {
		t.Fatal("H1 loop regression: handoff part[1] was not refreshed to freshImg")
	}
}

func TestLoopSentTurnsIdleRefreshAndCompaction(t *testing.T) {
	t.Run("unsent_turn_replaces_frame", func(t *testing.T) {
		t.Setenv("ADK_COMPUTER_USE_SUPERVISOR", "off")
		initialImg := makeTestPatternJPEG(t, 160, 100, 1)
		step1Img := makeTestPatternJPEG(t, 160, 100, 5)
		freshImg := makeTestPatternJPEG(t, 160, 100, 14)

		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 160, 100, initialImg)
		var (
			fseq             atomic.Int64
			idleRefreshReady atomic.Bool
		)
		fseq.Store(1)
		bridge := &fakePlannerBridge{}
		bridge.onSend = func(_ protocol.ActionCommand) {
			n := fseq.Add(1)
			_, _ = mb.Update(n, 160, 100, step1Img)
		}
		bridge.onRequestFrame = func() {
			if idleRefreshReady.Load() {
				n := fseq.Add(1)
				_, _ = mb.Update(n, 160, 100, freshImg)
			}
		}
		exec := actions.NewExecutor(actions.Config{
			Bridge:       bridge,
			Safety:       safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
			DedupeWindow: time.Nanosecond,
		})
		p := NewPlanner(Config{
			Mailbox:        mb,
			HostBridge:     bridge,
			Executor:       exec,
			SessionContext: NewSessionContext(),
			OnDebugEvent: func(kind string, data map[string]any, _ []byte, _ int64) {
				if kind == "planner_step" {
					if st, ok := data["step"].(int); ok && st == 1 {
						idleRefreshReady.Store(true)
						ageLatestFrame(mb, 2*time.Second)
					}
				}
			},
		})
		p.skipSettleDelayInTest = true
		t.Cleanup(p.CloseJSCanvas)

		var (
			step       atomic.Int32
			step2Imgs  [][]byte
			sawRefresh bool
		)
		p.generateFn = func(_ context.Context, _ string, contents []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			assertNoAdjacentRoleUser(t, contents)
			if step.Add(1) == 1 {
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
							Name: "run_js",
							Args: map[string]any{"title": "step 1", "code": `await click(120, 120);`},
						}}},
					}}},
				}, nil
			}
			last := contents[len(contents)-1]
			for _, part := range last.Parts {
				if isInlineImagePart(part) {
					step2Imgs = append(step2Imgs, append([]byte(nil), part.InlineData.Data...))
				}
				if strings.Contains(part.Text, "[LIVE FRAME REFRESH]") {
					sawRefresh = true
				}
			}
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{
					Role:  genai.RoleModel,
					Parts: []*genai.Part{genai.NewPartFromText("Done.")},
				}}},
			}, nil
		}

		if _, err := p.RunTurnWithOptions(
			context.Background(),
			"Click once",
			TurnOptions{StartComplex: true},
		); err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if !sawRefresh {
			t.Fatal("expected idle refresh on step 2")
		}
		if len(step2Imgs) != 1 || !bytes.Equal(step2Imgs[0], freshImg) {
			t.Fatalf("expected unsent trailing turn to replace step1Img with 1 freshImg, got %d images", len(step2Imgs))
		}
	})

	t.Run("sent_turn_appends_frame_preserving_sent_parts", func(t *testing.T) {
		t.Setenv("ADK_COMPUTER_USE_SUPERVISOR", "off")
		initialImg := makeTestPatternJPEG(t, 160, 100, 2)
		freshImg := makeTestPatternJPEG(t, 160, 100, 16)

		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 160, 100, initialImg)
		var fseq atomic.Int64
		fseq.Store(1)
		bridge := &fakePlannerBridge{}
		bridge.onRequestFrame = func() {
			n := fseq.Add(1)
			_, _ = mb.Update(n, 160, 100, freshImg)
		}
		exec := actions.NewExecutor(actions.Config{
			Bridge:       bridge,
			Safety:       safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
			DedupeWindow: time.Nanosecond,
		})
		p := NewPlanner(Config{
			Mailbox:        mb,
			HostBridge:     bridge,
			Executor:       exec,
			SessionContext: NewSessionContext(),
		})
		p.skipSettleDelayInTest = true

		var (
			step           atomic.Int32
			step1ImgBytes  []byte
			step2Imgs      [][]byte
			sawRefreshNote bool
		)
		p.generateFn = func(_ context.Context, _ string, contents []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			assertNoAdjacentRoleUser(t, contents)
			if step.Add(1) == 1 {
				for _, part := range contents[0].Parts {
					if isInlineImagePart(part) {
						step1ImgBytes = append([]byte(nil), part.InlineData.Data...)
						break
					}
				}
				// Age frame and return thought-only parts -> loop retries step 2 with sentTurns == len(contents) == 1!
				ageLatestFrame(mb, 2*time.Second)
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role:  genai.RoleModel,
						Parts: []*genai.Part{{Text: "thinking...", Thought: true}},
					}}},
				}, nil
			}
			for _, part := range contents[0].Parts {
				if isInlineImagePart(part) {
					step2Imgs = append(step2Imgs, append([]byte(nil), part.InlineData.Data...))
				}
				if strings.Contains(part.Text, "[LIVE FRAME REFRESH]") {
					sawRefreshNote = true
				}
			}
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{
					Role:  genai.RoleModel,
					Parts: []*genai.Part{genai.NewPartFromText("Done.")},
				}}},
			}, nil
		}

		if _, err := p.RunTurnWithOptions(
			context.Background(),
			"Inspect screen",
			TurnOptions{StartComplex: true},
		); err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if !sawRefreshNote {
			t.Fatal("expected idle refresh on empty-retry step 2")
		}
		if len(step2Imgs) != 2 || !bytes.Equal(step2Imgs[0], step1ImgBytes) || !bytes.Equal(step2Imgs[1], freshImg) {
			t.Fatalf("sent Turn-0 must preserve original part[0] and append freshImg (got %d images)", len(step2Imgs))
		}
	})

	t.Run("compaction_clamp_treats_compacted_turn_as_unsent", func(t *testing.T) {
		t.Setenv("ADK_COMPUTER_USE_SUPERVISOR", "off")
		freshAfterCompact := makeTestPatternJPEG(t, 160, 100, 29)

		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 160, 100, makeTestPatternJPEG(t, 160, 100, 1))
		var (
			fseq             atomic.Int64
			idleRefreshReady atomic.Bool
		)
		fseq.Store(1)
		totalStepsToCompact := plannerLongKeepRecentStepPairs + 1
		var step atomic.Int32
		bridge := &fakePlannerBridge{}
		bridge.onSend = func(_ protocol.ActionCommand) {
			n := fseq.Add(1)
			_, _ = mb.Update(n, 160, 100, makeTestPatternJPEG(t, 160, 100, 2+int(n%15)))
		}
		bridge.onRequestFrame = func() {
			if idleRefreshReady.Load() {
				n := fseq.Add(1)
				_, _ = mb.Update(n, 160, 100, freshAfterCompact)
			}
		}
		exec := actions.NewExecutor(actions.Config{
			Bridge:       bridge,
			Safety:       safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
			DedupeWindow: time.Nanosecond,
		})
		p := NewPlanner(Config{
			Mailbox:        mb,
			HostBridge:     bridge,
			Executor:       exec,
			SessionContext: NewSessionContext(),
			OnDebugEvent: func(kind string, data map[string]any, _ []byte, _ int64) {
				if kind == "planner_step" {
					if st, ok := data["step"].(int); ok && st == totalStepsToCompact {
						// Age frame right before the compaction step so idle refresh runs immediately after compaction!
						idleRefreshReady.Store(true)
						ageLatestFrame(mb, 2*time.Second)
					}
				}
			},
		})
		p.skipSettleDelayInTest = true
		t.Cleanup(p.CloseJSCanvas)

		var (
			compactedImgs [][]byte
			sawRefresh    bool
		)
		p.generateFn = func(_ context.Context, _ string, contents []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			assertNoAdjacentRoleUser(t, contents)
			s := int(step.Add(1))
			if s <= totalStepsToCompact {
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
							Name: "run_js",
							Args: map[string]any{
								"title": fmt.Sprintf("step %d", s),
								"code":  fmt.Sprintf("await click(%d, 140);", 100+s*15),
							},
						}}},
					}}},
				}, nil
			}
			last := contents[len(contents)-1]
			for _, part := range last.Parts {
				if isInlineImagePart(part) {
					compactedImgs = append(compactedImgs, append([]byte(nil), part.InlineData.Data...))
				}
				if strings.Contains(part.Text, "[LIVE FRAME REFRESH]") {
					sawRefresh = true
				}
			}
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{
					Role:  genai.RoleModel,
					Parts: []*genai.Part{genai.NewPartFromText("Done.")},
				}}},
			}, nil
		}

		if _, err := p.RunTurnWithOptions(
			context.Background(),
			"Finish long task",
			TurnOptions{StartComplex: true},
		); err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if !sawRefresh {
			t.Fatal("expected idle refresh right after compaction")
		}
		if len(compactedImgs) != 1 || !bytes.Equal(compactedImgs[0], freshAfterCompact) {
			t.Fatalf(
				"compaction sentTurns clamp must treat compacted trailing turn as unsent (expected 1 freshAfterCompact image, got %d)",
				len(compactedImgs),
			)
		}
	})
}

func TestLoopChainedMutatedFrameReplacesInPlace(t *testing.T) {
	t.Setenv("ADK_COMPUTER_USE_SUPERVISOR", "off")

	initialImg := makeTestPatternJPEG(t, 160, 100, 1)
	step1Img := makeTestPatternJPEG(t, 160, 100, 6)
	chainedImg := makeTestPatternJPEG(t, 160, 100, 17)

	var tickCalls atomic.Int32
	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Questions map[string]any `json:"questions"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		if body.Questions["slot_applies"] != nil {
			if tickCalls.Add(1) == 1 {
				_, _ = w.Write(
					[]byte(
						`{"answers":{"is_risky":{"noul":0.02},"slot_applies":{"noul":0.95},"item_done":{"noul":0.10}}}`,
					),
				)
				return
			}
			_, _ = w.Write(
				[]byte(`{"answers":{"is_risky":{"noul":0.02},"slot_applies":{"noul":0.05},"item_done":{"noul":0.10}}}`),
			)
			return
		}
		_, _ = w.Write([]byte(`{"answers":{}}`))
	}))
	defer decSrv.Close()

	mb := NewFrameMailbox()
	_, _ = mb.Update(1, 160, 100, initialImg)
	var fseq atomic.Int64
	fseq.Store(1)
	var clickCount atomic.Int32
	bridge := &fakePlannerBridge{}
	bridge.onSend = func(_ protocol.ActionCommand) {
		n := fseq.Add(1)
		if clickCount.Add(1) == 1 {
			_, _ = mb.Update(n, 160, 100, step1Img)
		} else {
			_, _ = mb.Update(n, 160, 100, chainedImg)
		}
	}
	bridge.onRequestFrame = func() {
		n := fseq.Add(1)
		if clickCount.Load() <= 1 {
			// Advance FrameID past step 1's lastCommittedFrameID so TryDecisionsUncommentStage's
			// ApplyDecision sees a fresh post-action frame.
			_, _ = mb.Update(n, 160, 100, step1Img)
		} else {
			_, _ = mb.Update(n, 160, 100, chainedImg)
		}
	}
	exec := actions.NewExecutor(actions.Config{
		Bridge:       bridge,
		Safety:       safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		DedupeWindow: time.Nanosecond,
	})
	p := NewPlanner(Config{
		Mailbox:         mb,
		HostBridge:      bridge,
		Executor:        exec,
		SessionContext:  NewSessionContext(),
		DecisionsClient: decisions.NewClient(decisions.Config{APIKey: "test-key", Endpoint: decSrv.URL}),
	})
	p.skipSettleDelayInTest = true
	t.Cleanup(p.CloseJSCanvas)

	var (
		step             atomic.Int32
		step2Imgs        [][]byte
		sawFastCanvasTag bool
	)
	p.generateFn = func(_ context.Context, _ string, contents []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
		assertNoAdjacentRoleUser(t, contents)
		if step.Add(1) == 1 {
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{
					Role: genai.RoleModel,
					Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
						Name: "run_js",
						Args: map[string]any{
							"title": "click and arm modal stage",
							"code": strings.Join([]string{
								"// PLAN: Dismiss modal and continue",
								"// [ ] Dismiss modal",
								"// @stage:dismiss_modal [risk=low] when: always",
								"// await click(250, 250);",
								"await click(120, 120);",
							}, "\n"),
						},
					}}},
				}}},
			}, nil
		}
		last := contents[len(contents)-1]
		for _, part := range last.Parts {
			if isInlineImagePart(part) {
				step2Imgs = append(step2Imgs, append([]byte(nil), part.InlineData.Data...))
			}
			if strings.Contains(part.Text, "[FAST CANVAS]:") {
				sawFastCanvasTag = true
			}
		}
		return &genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{{Content: &genai.Content{
				Role:  genai.RoleModel,
				Parts: []*genai.Part{genai.NewPartFromText("All done.")},
			}}},
		}, nil
	}

	if _, err := p.RunTurnWithOptions(context.Background(), "Dismiss modal and continue", TurnOptions{
		Autonomous:          true,
		StartComplex:        true,
		PrecomputedDecision: &clickdriver.ClickPrediction{Action: "need_planner"},
	}); err != nil {
		t.Fatalf("RunTurnWithOptions: %v", err)
	}
	if !sawFastCanvasTag {
		t.Fatal("expected TryDecisionsUncommentStage to run and append [FAST CANVAS]: delta")
	}
	if len(step2Imgs) != 1 || !bytes.Equal(step2Imgs[0], chainedImg) {
		t.Fatalf(
			"expected chainedMutatedFrame to replace step1Img in sl.RespParts (want 1 image == chainedImg, got %d images)",
			len(step2Imgs),
		)
	}
}

// TestSpatialCanvasNeverCommitsFlashLiteBackup verifies that when
// DisableBufferedFlashBackup is set (pure_bitmap / drag / deepReasoning in
// DecisionHands mode), a slow gemini-helium step is never hijacked by a
// buffered gemini-3.5-flash-lite backup commit during spatial drags.
func TestSpatialCanvasNeverCommitsFlashLiteBackup(t *testing.T) {
	p := NewPlanner(Config{})
	p.backupLaunchDelay = 10 * time.Millisecond
	p.backupCommitDelay = 40 * time.Millisecond

	p.generateStreamFn = func(ctx context.Context, model string, _ []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
		return func(yield func(*genai.GenerateContentResponse, error) bool) {
			if model == DefaultComplexModel {
				select {
				case <-time.After(120 * time.Millisecond):
				case <-ctx.Done():
					yield(nil, ctx.Err())
					return
				}
			}
			yield(&genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{
					{
						Content: &genai.Content{
							Role:  "model",
							Parts: []*genai.Part{genai.NewPartFromText("ok-" + model)},
						},
						FinishReason: genai.FinishReasonStop,
					},
				},
			}, nil)
		}
	}

	res, err := p.streamModelWithFallback(
		context.Background(),
		DefaultComplexModel,
		[]*genai.Content{{Role: "user", Parts: []*genai.Part{genai.NewPartFromText("draw box on Excalidraw")}}},
		&genai.GenerateContentConfig{ThinkingConfig: &genai.ThinkingConfig{ThinkingLevel: genai.ThinkingLevelMinimal}},
		2*time.Second,
		time.Now().Add(5*time.Second),
		true, true, false, false, false, 0,
		plannerDualFireOpts{
			PreferSameTierHedge:        true,
			SkipCrossModelWave:         true,
			DisableBufferedFlashBackup: true,
		},
		nil, nil, nil,
	)
	if err != nil {
		t.Fatalf("streamModelWithFallback error: %v", err)
	}
	if res.Model != DefaultComplexModel {
		t.Fatalf(
			"expected %s to complete without flash-lite backup hijack, got model=%s failedOver=%v",
			DefaultComplexModel,
			res.Model,
			res.FailedOver,
		)
	}

	// Verify real error on primary gemini-helium lane still fails over cleanly
	// to same-model gemini-helium on an alternate warmed HTTP/2 lane.
	p2 := NewPlanner(Config{})
	var p2Attempt int
	p2.generateStreamLaneFn = func(ctx context.Context, _ int, model string, _ []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
		return func(yield func(*genai.GenerateContentResponse, error) bool) {
			p2Attempt++
			if p2Attempt == 1 {
				yield(nil, context.DeadlineExceeded)
				return
			}
			yield(&genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{
					{
						Content: &genai.Content{
							Role:  "model",
							Parts: []*genai.Part{genai.NewPartFromText("fallback-ok")},
						},
						FinishReason: genai.FinishReasonStop,
					},
				},
			}, nil)
		}
	}
	fbRes, fbErr := p2.streamModelWithFallback(
		context.Background(),
		DefaultComplexModel,
		[]*genai.Content{{Role: "user", Parts: []*genai.Part{genai.NewPartFromText("draw box on Excalidraw")}}},
		&genai.GenerateContentConfig{ThinkingConfig: &genai.ThinkingConfig{ThinkingLevel: genai.ThinkingLevelMinimal}},
		2*time.Second,
		time.Now().Add(5*time.Second),
		true, true, false, false, false, 0,
		plannerDualFireOpts{
			PreferSameTierHedge:        true,
			SkipCrossModelWave:         true,
			DisableBufferedFlashBackup: true,
		},
		nil, nil, nil,
	)
	if fbErr != nil || fbRes.Model != DefaultComplexModel || !fbRes.FailedOver || !fbRes.KeepPrimaryModel {
		t.Fatalf(
			"expected clean same-model fallback to %s on primary error, got res=%+v err=%v",
			DefaultComplexModel,
			fbRes,
			fbErr,
		)
	}
}
