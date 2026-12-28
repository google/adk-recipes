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

	"github.com/google/adk-recipes/contrib/go/computer-use/internal/decisions"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/decisions/clickdriver"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/protocol"
)

// syntheticSessionReplayCase models one regression scenario captured from
// interactive Slides and whiteboard desktop sessions.
type syntheticSessionReplayCase struct {
	ID                string
	Utterance         string
	IsDynamicScreen   bool
	PointOnly         bool
	AudioWAV          []byte
	Precomputed       *clickdriver.ClickPrediction
	WantAllowDecision bool
}

func TestSyntheticSessionReplay_NoLiveActorAndCleanEscalation(t *testing.T) {
	decClient := decisions.NewClient(decisions.Config{
		Endpoint: "http://127.0.0.1:1/decisions",
		APIKey:   "test-key",
	})
	planner := NewPlanner(Config{
		DecisionsClient: decClient,
		Settings:        func() protocol.Settings { return protocol.DefaultSettings() },
	})

	// Replay the dynamic-screen Slides escalation case + normal Decision turns.
	cases := []syntheticSessionReplayCase{
		{
			ID:                "slides_turn1_dynamic_screen_need_planner",
			Utterance:         "Hi there, can you open Google Slides for me and create a new slide about Google and like five slides only, okay?",
			IsDynamicScreen:   true,
			Precomputed:       &clickdriver.ClickPrediction{Action: "need_planner", Confidence: 0.90},
			WantAllowDecision: false, // NEVER live_actor_bidi!
		},
		{
			ID:                "excalidraw_switch_need_planner",
			Utterance:         "It looks like Google Slides doesn't work. Let's do it in Excalidraw.",
			IsDynamicScreen:   false,
			Precomputed:       &clickdriver.ClickPrediction{Action: "need_planner", Confidence: 0.90},
			WantAllowDecision: false,
		},
		{
			ID:                "quick_dom_click",
			Utterance:         "Open the Wiki tab.",
			IsDynamicScreen:   false,
			Precomputed:       &clickdriver.ClickPrediction{Action: "click", Confidence: 0.99, X: 100, Y: 29},
			WantAllowDecision: true,
		},
		{
			ID:                "point_only_bypasses_decision_and_live",
			Utterance:         "Where is the Save button?",
			IsDynamicScreen:   false,
			PointOnly:         true,
			WantAllowDecision: false,
		},
		{
			ID:                "audio_wav_bypasses_decision_gate",
			Utterance:         "scroll down",
			AudioWAV:          []byte("wav"),
			WantAllowDecision: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.ID, func(t *testing.T) {
			got := planner.allowDecisionGate(
				TurnOptions{PrecomputedDecision: tc.Precomputed, AudioWAV: tc.AudioWAV},
				tc.IsDynamicScreen,
				tc.PointOnly,
			)
			if got != tc.WantAllowDecision {
				t.Fatalf("case %s allowDecisionGate=%v, want %v", tc.ID, got, tc.WantAllowDecision)
			}
		})
	}
}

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
	if isNavigationControlRole("table") {
		t.Fatal(`P2 regression: isNavigationControlRole("table") = true, want false`)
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
