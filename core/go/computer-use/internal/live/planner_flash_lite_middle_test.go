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
	"iter"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/genai"

	"github.com/google/adk-recipes/core/go/computer-use/internal/actions"
	"github.com/google/adk-recipes/core/go/computer-use/internal/desktop"
	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/core/go/computer-use/internal/safety"
)

func newFlashLiteMiddleTestPlanner(t *testing.T, changeFrameOnAction bool) (*Planner, *FrameMailbox) {
	t.Helper()
	mb := NewFrameMailbox()
	_, _ = mb.Update(1, 320, 200, makeTestPatternJPEG(t, 160, 100, 1))
	var fseq atomic.Int64
	fseq.Store(1)
	bridge := &fakePlannerBridge{
		onSend: func(_ protocol.ActionCommand) {
			n := fseq.Add(1)
			seed := 1
			if changeFrameOnAction {
				seed = int(1 + n*13)
			}
			_, _ = mb.Update(n, 320, 200, makeTestPatternJPEG(t, 160, 100, seed))
		},
	}
	st := desktop.NewState(nil)
	execInst := actions.NewExecutor(actions.Config{
		Bridge:       bridge,
		Desktop:      st,
		Safety:       safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		DedupeWindow: time.Nanosecond,
		FrameSnapshot: func() actions.FrameInfo {
			f := mb.Latest()
			return actions.FrameInfo{FrameID: f.FrameID, Width: f.Width, Height: f.Height, JPEG: f.JPEG}
		},
	})
	r := NewPlanner(Config{
		Mailbox:        mb,
		Executor:       execInst,
		Desktop:        st,
		HostBridge:     bridge,
		SessionContext: NewSessionContext(),
	})
	r.skipSettleDelayInTest = true
	t.Cleanup(r.CloseJSCanvas)
	return r, mb
}

func TestFlashLiteMiddleStep1AndThinkingConfig(t *testing.T) {
	t.Setenv("ADK_COMPUTER_USE_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_PLANNER_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_COMPLEX_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_START_COMPLEX", "")
	t.Setenv("ADK_COMPUTER_USE_FLASH_LITE_MIDDLE", "")

	r, _ := newFlashLiteMiddleTestPlanner(t, true)

	var (
		models      []string
		thinkLevels []genai.ThinkingLevel
		hadNilTC    bool
		hadBudget   bool
	)
	r.generateFn = func(_ context.Context, model string, _ []*genai.Content, cfg *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
		models = append(models, model)
		if cfg == nil || cfg.ThinkingConfig == nil {
			hadNilTC = true
		} else {
			thinkLevels = append(thinkLevels, cfg.ThinkingConfig.ThinkingLevel)
			if cfg.ThinkingConfig.ThinkingBudget != nil {
				hadBudget = true
			}
		}
		if len(models) == 1 {
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{
					Role: genai.RoleModel,
					Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
						Name: "run_js",
						Args: map[string]any{
							"code": `await click(120, 100); done("Clicked");`,
							"done": true,
						},
					}}},
				}}},
			}, nil
		}
		return &genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{{Content: &genai.Content{
				Role:  genai.RoleModel,
				Parts: []*genai.Part{genai.NewPartFromText("Done.")},
			}}},
		}, nil
	}

	res, err := r.RunTurnWithOptions(context.Background(), "Click the open button", TurnOptions{})
	if err != nil {
		t.Fatalf("RunTurnWithOptions: %v", err)
	}
	if len(models) == 0 || models[0] != FlashLiteMiddleModel {
		t.Fatalf("Step 1 model = %v, want %q", models, FlashLiteMiddleModel)
	}
	if res.Model != FlashLiteMiddleModel {
		t.Fatalf("TurnResult.Model = %q, want %q", res.Model, FlashLiteMiddleModel)
	}
	if hadNilTC || len(thinkLevels) == 0 || thinkLevels[0] != genai.ThinkingLevelMinimal || hadBudget {
		t.Fatalf(
			"flash-lite ThinkingConfig = levels:%v nil:%v budget:%v, want non-nil ThinkingLevelMinimal with nil ThinkingBudget",
			thinkLevels,
			hadNilTC,
			hadBudget,
		)
	}
	if got := stepTimeoutForTurnStep(FlashLiteMiddleModel, plannerStepTimeout, &genai.GenerateContentConfig{
		ThinkingConfig: &genai.ThinkingConfig{ThinkingLevel: genai.ThinkingLevelMinimal},
	}); got != plannerFlashLiteStepTimeout {
		t.Fatalf("stepTimeoutForTurnStep(flash-lite) = %s, want %s", got, plannerFlashLiteStepTimeout)
	}
}

func TestFlashLiteMiddleImmediateHeliumBypassConditions(t *testing.T) {
	t.Setenv("ADK_COMPUTER_USE_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_PLANNER_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_COMPLEX_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_START_COMPLEX", "")
	t.Setenv("ADK_COMPUTER_USE_FLASH_LITE_MIDDLE", "")

	cases := []struct {
		name string
		opts TurnOptions
	}{
		{name: "deep_reasoning", opts: TurnOptions{DeepReasoning: true}},
		{name: "autonomous", opts: TurnOptions{Autonomous: true}},
		{name: "enable_run_shell", opts: TurnOptions{EnableRunShell: true}},
		{name: "question_only", opts: TurnOptions{QuestionOnly: true}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r, _ := newFlashLiteMiddleTestPlanner(t, true)
			var gotModel string
			r.generateFn = func(_ context.Context, model string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
				gotModel = model
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role:  genai.RoleModel,
						Parts: []*genai.Part{genai.NewPartFromText("Handled on Helium.")},
					}}},
				}, nil
			}

			if _, err := r.RunTurnWithOptions(context.Background(), "Complete complex workflow", tc.opts); err != nil {
				t.Fatalf("RunTurnWithOptions: %v", err)
			}
			if gotModel != DefaultComplexModel {
				t.Fatalf("%s started on %q, want %q", tc.name, gotModel, DefaultComplexModel)
			}
		})
	}

}

func TestFlashLiteMiddleEnvDisableToggle(t *testing.T) {
	t.Setenv("ADK_COMPUTER_USE_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_PLANNER_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_COMPLEX_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_START_COMPLEX", "")
	t.Setenv("ADK_COMPUTER_USE_FLASH_LITE_MIDDLE", "0")

	r, _ := newFlashLiteMiddleTestPlanner(t, true)
	var gotModel string
	r.generateFn = func(_ context.Context, model string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
		gotModel = model
		return &genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{{Content: &genai.Content{
				Role:  genai.RoleModel,
				Parts: []*genai.Part{genai.NewPartFromText("Direct Helium.")},
			}}},
		}, nil
	}

	res, err := r.RunTurnWithOptions(context.Background(), "Click the open button", TurnOptions{})
	if err != nil {
		t.Fatalf("RunTurnWithOptions: %v", err)
	}
	if gotModel != DefaultComplexModel || res.Model != DefaultComplexModel {
		t.Fatalf(
			"ADK_COMPUTER_USE_FLASH_LITE_MIDDLE=0 ran on %q (res=%q), want %q",
			gotModel,
			res.Model,
			DefaultComplexModel,
		)
	}
}

func TestFlashLiteMiddleStickyMidTurnEscalations(t *testing.T) {
	t.Setenv("ADK_COMPUTER_USE_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_PLANNER_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_COMPLEX_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_START_COMPLEX", "")
	t.Setenv("ADK_COMPUTER_USE_FLASH_LITE_MIDDLE", "")

	t.Run("escalates_stickily_at_step_5", func(t *testing.T) {
		r, _ := newFlashLiteMiddleTestPlanner(t, true)
		var models []string
		r.generateFn = func(_ context.Context, model string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			models = append(models, model)
			step := len(models)
			if step <= 5 {
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
							Name: "run_js",
							Args: map[string]any{"code": `await click(` + string(rune('1'+step)) + `00, 100);`},
						}}},
					}}},
				}, nil
			}
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{
					Role:  genai.RoleModel,
					Parts: []*genai.Part{genai.NewPartFromText("All 5 steps done.")},
				}}},
			}, nil
		}

		res, err := r.RunTurnWithOptions(context.Background(), "Fill out the multi-step form", TurnOptions{})
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		want := []string{
			FlashLiteMiddleModel, FlashLiteMiddleModel, FlashLiteMiddleModel, FlashLiteMiddleModel,
			DefaultComplexModel, DefaultComplexModel,
		}
		if !slices.Equal(models, want) {
			t.Fatalf("models = %v, want %v (sticky escalation at step >= 5)", models, want)
		}
		if res.Model != DefaultComplexModel {
			t.Fatalf("res.Model = %q, want %q", res.Model, DefaultComplexModel)
		}
	})

	t.Run("escalates_stickily_on_run_js_error", func(t *testing.T) {
		r, _ := newFlashLiteMiddleTestPlanner(t, true)
		var models []string
		r.generateFn = func(_ context.Context, model string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			models = append(models, model)
			switch len(models) {
			case 1:
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
							Name: "run_js",
							Args: map[string]any{"code": `throw new Error("button missing");`},
						}}},
					}}},
				}, nil
			case 2:
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
							Name: "run_js",
							Args: map[string]any{"code": `await click(200, 120);`},
						}}},
					}}},
				}, nil
			default:
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role:  genai.RoleModel,
						Parts: []*genai.Part{genai.NewPartFromText("Recovered on Helium.")},
					}}},
				}, nil
			}
		}

		if _, err := r.RunTurnWithOptions(context.Background(), "Click submit", TurnOptions{}); err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		want := []string{FlashLiteMiddleModel, DefaultComplexModel, DefaultComplexModel}
		if !slices.Equal(models, want) {
			t.Fatalf("models = %v, want %v", models, want)
		}
	})

	t.Run("escalates_stickily_on_no_effect", func(t *testing.T) {
		// changeFrameOnAction=false -> static screen -> visual_change=false (no_effect).
		r, _ := newFlashLiteMiddleTestPlanner(t, false)
		var models []string
		r.generateFn = func(_ context.Context, model string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			models = append(models, model)
			if len(models) == 1 {
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
							Name: "run_js",
							Args: map[string]any{"code": `await click(150, 100);`},
						}}},
					}}},
				}, nil
			}
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{
					Role:  genai.RoleModel,
					Parts: []*genai.Part{genai.NewPartFromText("Recovered after no_effect.")},
				}}},
			}, nil
		}

		if _, err := r.RunTurnWithOptions(context.Background(), "Click button", TurnOptions{}); err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		want := []string{FlashLiteMiddleModel, DefaultComplexModel}
		if !slices.Equal(models, want) {
			t.Fatalf("models = %v, want %v", models, want)
		}
	})

	t.Run("escalates_stickily_on_flash_lite_timeout", func(t *testing.T) {
		r, _ := newFlashLiteMiddleTestPlanner(t, true)
		var (
			mu     sync.Mutex
			models []string
		)
		r.generateStreamLaneFn = func(_ context.Context, _ int, model string, _ []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
			return func(yield func(*genai.GenerateContentResponse, error) bool) {
				mu.Lock()
				models = append(models, model)
				callN := len(models)
				mu.Unlock()
				if callN == 1 {
					yield(nil, context.DeadlineExceeded)
					return
				}
				if callN == 2 {
					yield(&genai.GenerateContentResponse{
						Candidates: []*genai.Candidate{{Content: &genai.Content{
							Role: genai.RoleModel,
							Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
								Name: "run_js",
								Args: map[string]any{"code": `await click(180, 120);`},
							}}},
						}}},
					}, nil)
					return
				}
				yield(&genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role:  genai.RoleModel,
						Parts: []*genai.Part{genai.NewPartFromText("Completed on Helium.")},
					}}},
				}, nil)
			}
		}

		res, err := r.RunTurnWithOptions(context.Background(), "Open settings", TurnOptions{})
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		want := []string{FlashLiteMiddleModel, DefaultComplexModel, DefaultComplexModel}
		if !slices.Equal(models, want) {
			t.Fatalf("models = %v, want %v", models, want)
		}
		if res.Model != DefaultComplexModel {
			t.Fatalf("res.Model = %q, want %q", res.Model, DefaultComplexModel)
		}
	})
}

func TestUniversalTwoLaneCapBothBackendsForFlashLiteAndHelium(t *testing.T) {
	for _, tc := range []struct {
		name    string
		backend genai.Backend
		model   string
		base    time.Duration
		wantH   time.Duration
	}{
		{"vertex_helium", genai.BackendVertexAI, DefaultComplexModel, plannerComplexHedgeDelay, plannerCappedHedgeDelay},
		{"vertex_flash_lite", genai.BackendVertexAI, FlashLiteMiddleModel, plannerHedgeDelay, plannerHedgeDelay},
		{"aistudio_helium", genai.BackendGeminiAPI, DefaultComplexModel, plannerComplexHedgeDelay, plannerCappedHedgeDelay},
		{"aistudio_flash_lite", genai.BackendGeminiAPI, FlashLiteMiddleModel, plannerHedgeDelay, plannerHedgeDelay},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := NewPlanner(Config{
				GenAIClient: newTestBackendClient(t, tc.backend),
			})
			sched := r.resolveParallelRaceSchedule(tc.model, plannerDualFireOpts{}, tc.base, true)
			if sched.nPrimary != 1 || sched.hedgeDelay != tc.wantH {
				t.Fatalf("%s sched = %+v, want nPrimary=1 hedge=%s", tc.name, sched, tc.wantH)
			}
		})
	}
}
