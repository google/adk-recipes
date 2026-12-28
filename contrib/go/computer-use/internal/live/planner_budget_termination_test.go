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
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"google.golang.org/genai"

	"github.com/google/adk-recipes/contrib/go/computer-use/internal/actions"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/jscanvas"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/safety"
)

func turnText(c *genai.Content) string {
	var b strings.Builder
	for _, p := range c.Parts {
		if p != nil {
			b.WriteString(p.Text + "\n")
		}
	}
	return b.String()
}

func callResp(name string, args map[string]any, promptTok int32) *genai.GenerateContentResponse {
	r := &genai.GenerateContentResponse{Candidates: []*genai.Candidate{{Content: &genai.Content{
		Role:  genai.RoleModel,
		Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{Name: name, Args: args}}},
	}}}}
	r.UsageMetadata = &genai.GenerateContentResponseUsageMetadata{PromptTokenCount: promptTok}
	return r
}

func textResp(s string) *genai.GenerateContentResponse {
	return &genai.GenerateContentResponse{Candidates: []*genai.Candidate{{Content: &genai.Content{
		Role: genai.RoleModel, Parts: []*genai.Part{genai.NewPartFromText(s)},
	}}}}
}

// The 3rd identical dead click raises both the repeat and the coord-loop
// warning; the next turn (or model handoff) must carry only the specific one.
func TestStepFeedbackCarriesOneRecoveryDirective(t *testing.T) {
	for _, startComplex := range []bool{true, false} {
		t.Run(fmt.Sprintf("startComplex=%v", startComplex), func(t *testing.T) {
			t.Setenv("ADK_COMPUTER_USE_SUPERVISOR", "off")
			img := makeTestPatternJPEG(t, 160, 100, 1)
			mb := NewFrameMailbox()
			_, _ = mb.Update(1, 160, 100, img)
			var fid atomic.Int64
			fid.Store(1)
			bridge := &fakePlannerBridge{
				onSend: func(_ protocol.ActionCommand) { _, _ = mb.Update(fid.Add(1), 160, 100, img) },
			}
			p := NewPlanner(Config{Mailbox: mb, HostBridge: bridge, Executor: actions.NewExecutor(actions.Config{
				Bridge:       bridge,
				Safety:       safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
				DedupeWindow: time.Nanosecond,
			})})
			p.skipSettleDelayInTest = true
			p.disableStartComplex = !startComplex
			step, sawRepeat := 0, false
			p.generateFn = func(_ context.Context, _ string, contents []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
				step++
				last := turnText(contents[len(contents)-1])
				if strings.Contains(last, "[REPEAT CLICK WARNING:") {
					sawRepeat = true
					if strings.Contains(last, plannerCoordLoopSteeringNote) {
						t.Errorf("step %d stacks two recovery directives:\n%s", step, last)
					}
				}
				if step <= 3 {
					return callResp("click", map[string]any{"x": 500, "y": 300}, 9000), nil
				}
				return textResp("Switched strategy."), nil
			}
			if _, err := p.RunTurnWithOptions(
				context.Background(),
				"Open menu",
				TurnOptions{DeepReasoning: true, EnableRunShell: true, StartComplex: startComplex},
			); err != nil {
				t.Fatal(err)
			}
			if !sawRepeat {
				t.Fatal("expected [REPEAT CLICK WARNING:] to survive as the single directive")
			}
		})
	}
}

func TestRunJSResponseCapsReplayedFields(t *testing.T) {
	t.Parallel()
	res := jscanvas.BlockResult{OK: false, Status: jscanvas.StatusFailed, Error: strings.Repeat("é", 5000)}
	for i := 0; i < 64; i++ {
		res.Logs = append(res.Logs, fmt.Sprintf("row %02d %s", i, strings.Repeat("x", 390)))
		res.Spoken = append(res.Spoken, fmt.Sprintf("say %02d %s", i, strings.Repeat("s", 120)))
		res.ActionTraces = append(
			res.ActionTraces,
			jscanvas.ActionTrace{Seq: i + 1, Op: "click", Target: "x=100,y=200", Status: "ok"},
		)
		res.Steps = append(
			res.Steps,
			jscanvas.StepTrace{
				Name:   fmt.Sprintf("s%d", i),
				OK:     true,
				Result: map[string]any{"rows": strings.Repeat("y", 20000)},
			},
		)
	}
	before, _ := json.Marshal(
		map[string]any{"l": res.Logs, "sp": res.Spoken, "c": res.ActionTraces, "s": res.Steps, "e": res.Error},
	)
	out, _, _ := formatJSBlockToolResponse(res, "")
	raw, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("worst-case response %d -> %d bytes", len(before), len(raw))
	if len(raw) > 32*1024 {
		t.Fatalf("response is %d bytes", len(raw))
	}
	if errStr, _ := out["error"].(string); len(errStr) > maxJSErrorBytes || !utf8.ValidString(errStr) {
		t.Fatalf("error cap violated: len=%d valid=%v", len(errStr), utf8.ValidString(errStr))
	}
	logs := out["logs"].([]string)
	if !strings.HasPrefix(logs[0], "row 00") || !strings.HasPrefix(logs[len(logs)-1], "row 63") ||
		out["logs_truncated"] != true {
		t.Fatalf("logs must keep both ends and flag the gap: %q ... %q", logs[0][:6], logs[len(logs)-1][:6])
	}
	spoken := out["spoken"].([]string)
	if !strings.HasPrefix(spoken[0], "say 00") || !strings.HasPrefix(spoken[len(spoken)-1], "say 63") {
		t.Fatalf("spoken must keep both ends: %q ... %q", spoken[0][:6], spoken[len(spoken)-1][:6])
	}
	if calls := out["calls"].([]jscanvas.ActionTrace); calls[len(calls)-1].Seq != 64 || out["calls_omitted"] != 40 ||
		out["steps_omitted"] != 32 {
		t.Fatalf(
			"must keep the newest calls/steps and count the rest: %v %v",
			out["calls_omitted"],
			out["steps_omitted"],
		)
	}
	if len(res.Steps) != 64 || len(res.Logs) != 64 || len(res.Spoken) != 64 ||
		res.Steps[63].Result.(map[string]any) == nil {
		t.Fatal("BlockResult must not be mutated")
	}

	// Ordinary responses are untouched.
	small := jscanvas.BlockResult{
		OK:     true,
		Status: jscanvas.StatusDone,
		Logs:   []string{"a", "b"},
		Steps:  []jscanvas.StepTrace{{Name: "s", OK: true, Result: 7}},
	}
	out, _, _ = formatJSBlockToolResponse(small, "")
	if got := fmt.Sprint(out["logs"], out["steps"]); got != "[a b] [{s true 0 7 }]" || out["logs_truncated"] != nil {
		t.Fatalf("small response changed: %s", got)
	}
}

func TestNormalizeDropsOlderFramePlaceholderOnly(t *testing.T) {
	t.Parallel()
	turn := func(texts ...string) []*genai.Content {
		parts := []*genai.Part{genai.NewPartFromFunctionResponse("run_js", map[string]any{"ok": true})}
		for _, s := range texts {
			parts = append(parts, genai.NewPartFromText(s))
		}
		return []*genai.Content{{Role: genai.RoleUser, Parts: parts}}
	}
	got := normalizeContentsForHeliumWithCU(turn(olderFrameOmitted), false)[0].Parts[0].FunctionResponse.Response
	if _, has := got["screen_context"]; has {
		t.Fatalf("placeholder-only turn must have no screen_context: %v", got)
	}
	// The view_file caption stays behind, so its placeholder must too.
	got = normalizeContentsForHeliumWithCU(turn(olderFrameOmitted, "[older view_file image omitted]", "[view_file inline image: a.pdf (page 1)]"), false)[0].Parts[0].FunctionResponse.Response
	if got["screen_context"] != "[older view_file image omitted]\n[view_file inline image: a.pdf (page 1)]" {
		t.Fatalf("screen_context = %q", got["screen_context"])
	}
}

func TestCompactionReplacesPriorContextRefresh(t *testing.T) {
	t.Parallel()
	contents := []*genai.Content{{Role: genai.RoleUser, Parts: []*genai.Part{genai.NewPartFromText("goal")}}}
	add := func(n int) {
		for i := 0; i < n; i++ {
			contents = append(
				contents,
				&genai.Content{
					Role:  genai.RoleModel,
					Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{Name: "run_js"}}},
				},
				&genai.Content{
					Role:  genai.RoleUser,
					Parts: []*genai.Part{genai.NewPartFromFunctionResponse("run_js", map[string]any{"ok": true})},
				},
			)
		}
	}
	add(24)
	contents = compactLongHorizonContentsWithMemory(
		contents,
		23,
		15,
		6,
		"goal",
		false,
		"OLD CTX",
		"[PLAN PROGRESS: 2/4 done]",
		nil,
	)
	sent := contents[len(contents)-1]
	add(9)
	contents = compactLongHorizonContentsWithMemory(
		contents,
		23,
		15,
		6,
		"goal",
		false,
		"NEW CTX",
		"[PLAN PROGRESS: 3/4 done]",
		nil,
	)
	all := ""
	for _, c := range contents {
		all += turnText(c)
	}
	if strings.Count(all, compactedContextHeader) != 1 || strings.Contains(all, "OLD CTX") ||
		!strings.Contains(turnText(contents[len(contents)-1]), "NEW CTX") {
		t.Fatalf("want one fresh context block, got:\n%s", all)
	}
	if !strings.Contains(turnText(sent), "OLD CTX") {
		t.Fatal("previously sent turn was mutated in place")
	}
}

func TestMeasuredTokensTriggerCompactionOnce(t *testing.T) {
	t.Setenv("ADK_COMPUTER_USE_SUPERVISOR", "off")
	mb := NewFrameMailbox()
	_, _ = mb.Update(1, 160, 100, makeTestPatternJPEG(t, 160, 100, 1))
	var fid atomic.Int64
	fid.Store(1)
	bridge := &fakePlannerBridge{onSend: func(_ protocol.ActionCommand) {
		n := fid.Add(1)
		_, _ = mb.Update(n, 160, 100, makeTestPatternJPEG(t, 160, 100, 2+int(n%15)))
	}}
	p := NewPlanner(
		Config{
			Mailbox:        mb,
			HostBridge:     bridge,
			SessionContext: NewSessionContext(),
			Executor: actions.NewExecutor(actions.Config{
				Bridge:       bridge,
				Safety:       safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
				DedupeWindow: time.Nanosecond,
			}),
		},
	)
	p.skipSettleDelayInTest = true
	t.Cleanup(p.CloseJSCanvas)
	var pairs []int
	var afterCompact string
	p.generateFn = func(_ context.Context, _ string, contents []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
		s := len(pairs) + 1
		pairs = append(pairs, (len(contents)-1)/2)
		if s == 11 {
			afterCompact = turnText(contents[len(contents)-1])
		}
		if s > 13 {
			return textResp("Done."), nil
		}
		// 60k and 199,999 must NOT trigger early compaction (keep warm KV cache);
		// step 10 hits 200k emergency fuse once; later steps report 0 (tail-cut stream) and must not retrigger.
		tok := map[int]int32{8: 60_000, 9: 199_999, 10: 200_000}[s]
		return callResp(
			"run_js",
			map[string]any{"title": fmt.Sprintf("row %d", s), "code": fmt.Sprintf("await click(%d, 140);", 100+s*20)},
			tok,
		), nil
	}
	if _, err := p.RunTurnWithOptions(
		context.Background(),
		"Fill 13 rows",
		TurnOptions{StartComplex: true},
	); err != nil {
		t.Fatal(err)
	}
	if got, want := fmt.Sprint(pairs), "[0 1 2 3 4 5 6 7 8 9 5 6 7 8]"; got != want {
		t.Fatalf("pairs per call = %s, want %s", got, want)
	}
	for _, want := range []string{compactedContextHeader, "Earlier steps no longer shown", "row 1\"", "row 5\""} {
		if !strings.Contains(afterCompact, want) {
			t.Fatalf("compacted turn lacks %q:\n%s", want, afterCompact)
		}
	}
	if strings.Contains(afterCompact, "row 6\"") || strings.Contains(afterCompact, "Recent actions:") {
		t.Fatalf("compacted turn repeats steps that are still in the window:\n%s", afterCompact)
	}

	// Verify truncated failed entries retain an explicit FAILED: marker.
	longFailed := "run_js(\"attempt submit\") " + strings.Repeat("x", 240) + " (ok=false err=timeout)"
	ledger := droppedStepLedger([]string{longFailed, "kept step"}, 1)
	if !strings.Contains(ledger, "do not repeat completed ones") ||
		!strings.Contains(ledger, "\n- FAILED: run_js(\"attempt submit\")") {
		t.Fatalf("expected FAILED: prefix on truncated failed entry, got:\n%s", ledger)
	}
}
