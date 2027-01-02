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
	"strings"
	"testing"

	"google.golang.org/genai"

	"github.com/google/adk-recipes/core/go/computer-use/internal/decisions/clickdriver"
)

func TestSyntheticSessionReplay_OpenURLTailCutoffAndHeliumPrefixStability(t *testing.T) {
	// 1. Regression for JS tool SSE tail-cutoff hang.
	for _, tool := range []string{"run_js", "uncomment_stage"} {
		if !endsStreamWait(tool) {
			t.Fatalf("expected endsStreamWait(%q) = true so post_tool_tail_cutoff fires cleanly", tool)
		}
	}

	// 2. Helium ThinkingLevel stays pinned per turn (no mid-turn MINIMAL->LOW cache flush).
	for _, tc := range []struct {
		name      string
		deep      bool
		analyt    bool
		superB    bool
		trouble   bool
		missTok   bool
		step      int
		wantLevel genai.ThinkingLevel
	}{
		{"step0_missing_token_stays_minimal", false, false, false, false, true, 0, genai.ThinkingLevelMinimal},
		{"post_super_batch_stays_minimal", true, false, true, false, false, 3, genai.ThinkingLevelMinimal},
		{"trouble_step2_stays_minimal", true, false, false, true, false, 2, genai.ThinkingLevelMinimal},
		{"deep_analytical_pinned_low_step0", true, true, false, false, false, 0, genai.ThinkingLevelLow},
		{"deep_analytical_pinned_low_step3", true, true, false, false, false, 3, genai.ThinkingLevelLow},
	} {
		got := thinkingLevelForPlannerStepWithMissingToken(
			DefaultComplexModel,
			tc.deep,
			tc.analyt,
			tc.superB,
			tc.trouble,
			tc.missTok,
			tc.step,
		)
		if got != tc.wantLevel {
			t.Fatalf("%s: got %v, want %v", tc.name, got, tc.wantLevel)
		}
	}

	// 3. Checklist plan block formatting & strict editable text role allowlist (P0 #7 / P1 #8).
	pb := clickdriver.FormatPlanBlock([]string{"Open Mail", "Fill fields", "Save Draft"}, 1)
	if !strings.Contains(pb, "[x] 1. Open Mail") || !strings.Contains(pb, "[>] 2. Fill fields  <-- CURRENT STEP") ||
		!strings.Contains(pb, "[ ] 3. Save Draft") {
		t.Fatalf("unexpected FormatPlanBlock output:\n%s", pb)
	}
	for _, blocked := range []string{"input_password", "input_file", "input_reset", "input_range", "input_image", "checkbox", "button"} {
		if isTextInputRole(blocked) {
			t.Fatalf("P0 #7/P1 #8 regression: isTextInputRole(%q) = true, want false", blocked)
		}
	}
}

func TestSyntheticSessionReplay_CrossTurnGoalMemoryAndSupervisorAntiHallucination(t *testing.T) {
	sc := NewSessionContext()

	// Replay a cross-turn Slides -> Whiteboard pivot sequence.
	sc.RecordTurn(
		"user",
		"voice_live",
		"Hi there, can you open Google Slides for me and create a new slide about Google and like five slides only, okay?",
		1,
	)
	sc.SetGoal(1, "open Google Slides and create five slides about Google", false, nil)
	sc.RecordTurn("computer_use", "fast_hands", "Done.", 1)
	sc.ClearGoal("turn_done")

	sc.RecordTurn("user", "voice_live", "You didn't do anything. You didn't open Google Slides.", 2)
	sc.RecordTurn("user", "voice_live", "It looks like Google Slides doesn't work. Let's do it in Excalidraw.", 3)

	shared := RenderSharedDecisionContext(sc)
	if !strings.Contains(shared, "five slides") || !strings.Contains(shared, "Google") {
		t.Fatalf("expected shared SessionContext memory to retain original goal after ClearGoal, got:\n%s", shared)
	}
	if !strings.Contains(shared, "Excalidraw") {
		t.Fatalf("expected shared SessionContext memory to include latest pivot turn, got:\n%s", shared)
	}
}
