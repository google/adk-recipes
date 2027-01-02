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
	"fmt"
	"strings"
	"testing"

	"google.golang.org/genai"

	"github.com/google/adk-recipes/core/go/computer-use/internal/decisions/clickdriver"
	"github.com/google/adk-recipes/core/go/computer-use/internal/desktop"
	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
)

func numbered(controls ...desktop.Control) []desktop.Control {
	for i := range controls {
		controls[i].ID, controls[i].W, controls[i].H = i+1, 40, 20
	}
	return controls
}

// The host sends a new list while the planner thinks. Its "#2" still means the control that its own prompt called #2.
func TestPlannerRefMeansTheControlInItsPrompt(t *testing.T) {
	ide := desktop.Control{Label: "IDE tab", Role: "tab", X: 106, Y: 50}
	board := desktop.Control{Label: "Board tab", Role: "tab", X: 223, Y: 50}
	cancel := desktop.Control{Label: "Cancel", Role: "button", X: 597, Y: 690}
	agree := desktop.Control{Label: "I Agree", Role: "button", X: 659, Y: 690}
	many := make([]desktop.Control, 0, 40) // more than the prompt has room for
	for i := range 40 {
		many = append(many, desktop.Control{Label: fmt.Sprintf("Invoice number %02d", i+1), Role: "button", X: 500, Y: 20 * i})
	}
	for name, tc := range map[string]struct {
		prompt, atClick []desktop.Control
		ref             string
		want            string
		event           string
		refused         string
	}{
		"list_reordered":      {prompt: numbered(cancel, agree, ide, board), atClick: numbered(ide, board, cancel, agree), ref: "#2", want: "659,690", event: `#2 "I Agree" -> #4`},
		"control_gone":        {prompt: numbered(cancel, agree, ide, board), atClick: numbered(ide, board), ref: "#2", event: `#2 "I Agree" -> #0`, refused: `it was "I Agree" when you read the list`},
		"list_unchanged":      {prompt: numbered(ide, board), atClick: numbered(ide, board), ref: "#2", want: "223,50"},
		"beyond_the_cut_list": {prompt: numbered(many...), atClick: numbered(append([]desktop.Control{cancel}, many...)...), ref: "#38", want: "500,740", event: `#38 "Invoice number 38" -> #39`},
	} {
		t.Run(name, func(t *testing.T) {
			rig := newTurnTestRig(t, func(int, map[string]any, string) map[string]any {
				return ogPlan()
			})
			desk := rig.planner.cfg.Desktop
			rig.planner.cfg.AXControlsProvider = desk.ControlsSummary
			desk.ApplyControlsSnapshot("App", tc.prompt, nil, "", "")
			rig.sc.UpdateAXControls(desk.ControlsSummary(), "")
			var clicks, prompts []string
			var event any
			rig.bridge.onSend = func(cmd protocol.ActionCommand) {
				clicks = append(clicks, fmt.Sprintf("%v,%v", cmd.Args["x"], cmd.Args["y"]))
			}
			rig.planner.cfg.OnDebugEvent = func(kind string, d map[string]any, _ []byte, _ int64) {
				if kind == "planner_tool" && d["ref_shifts"] != nil {
					event = d["ref_shifts"]
				}
			}
			rig.planner.generateFn = func(_ context.Context, _ string, contents []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
				var b strings.Builder
				for _, p := range contents[len(contents)-1].Parts {
					b.WriteString(p.Text)
					if p.FunctionResponse != nil {
						fmt.Fprint(&b, p.FunctionResponse.Response)
					}
				}
				prompts = append(prompts, b.String())
				part := genai.NewPartFromText("All set.")
				if len(prompts) == 1 {
					desk.ApplyControlsSnapshot("App", tc.atClick, nil, "", "")
					part = &genai.Part{FunctionCall: &genai.FunctionCall{Name: "run_js", Args: map[string]any{"code": fmt.Sprintf("await click(%q);", tc.ref), "title": "Click"}}}
				}
				return &genai.GenerateContentResponse{Candidates: []*genai.Candidate{{Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{part}}}}}, nil
			}
			if _, err := rig.planner.RunTurnWithOptions(context.Background(), "Accept the updated terms", TurnOptions{
				PrecomputedDecision: &clickdriver.ClickPrediction{Action: "need_planner"}, StartComplex: true,
			}); err != nil {
				t.Fatal(err)
			}
			if got := strings.Join(clicks, " "); got != tc.want {
				t.Fatalf("clicks = %q, want %q", got, tc.want)
			}
			if got := fmt.Sprint(event); (event == nil) != (tc.event == "") || (event != nil && got != "["+tc.event+"]") {
				t.Fatalf("event = %v, want %q", event, tc.event)
			}
			if tc.refused != "" && (len(prompts) < 2 || !strings.Contains(prompts[1], tc.refused) || !strings.Contains(prompts[1], `[#2 tab "Board tab" (223,50)]`)) {
				t.Fatalf("the planner must get the reason and the new list, got %q", prompts[1:])
			}
		})
	}
}
