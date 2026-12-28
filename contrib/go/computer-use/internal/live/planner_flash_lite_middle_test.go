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
	"iter"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/genai"

	"github.com/google/adk-recipes/contrib/go/computer-use/internal/actions"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/decisions"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/decisions/clickdriver"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/desktop"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/safety"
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
	r.skipFastCleanAuditInTest = true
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
		name    string
		opts    TurnOptions
		handoff *liveActorHandoffError
	}{
		{name: "deep_reasoning", opts: TurnOptions{DeepReasoning: true}},
		{name: "autonomous", opts: TurnOptions{Autonomous: true}},
		{name: "enable_run_shell", opts: TurnOptions{EnableRunShell: true}},
		{name: "question_only", opts: TurnOptions{QuestionOnly: true}},
		{
			name:    "handoff_deep_reasoning_escalate",
			opts:    TurnOptions{},
			handoff: &liveActorHandoffError{Reason: "deep_reasoning_escalate"},
		},
		{
			name:    "handoff_mutated_need_planner",
			opts:    TurnOptions{},
			handoff: &liveActorHandoffError{Reason: "need_planner", Mutated: true, Steps: 2},
		},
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

			if tc.handoff != nil {
				pt := r.PrepareTurn(context.Background(), "Complete complex workflow", tc.opts)
				defer pt.Cleanup()
				req := pt.Req
				req.Handoff = tc.handoff
				if _, err := pt.HeliumFn(req); err != nil {
					t.Fatalf("HeliumFn: %v", err)
				}
			} else {
				if _, err := r.RunTurnWithOptions(
					context.Background(),
					"Complete complex workflow",
					tc.opts,
				); err != nil {
					t.Fatalf("RunTurnWithOptions: %v", err)
				}
			}
			if gotModel != DefaultComplexModel {
				t.Fatalf("%s started on %q, want %q", tc.name, gotModel, DefaultComplexModel)
			}
		})
	}

	t.Run("handoff_unmutated_need_planner_uses_flash_lite", func(t *testing.T) {
		r, _ := newFlashLiteMiddleTestPlanner(t, true)
		var gotModel string
		r.generateFn = func(_ context.Context, model string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			gotModel = model
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{
					Role:  genai.RoleModel,
					Parts: []*genai.Part{genai.NewPartFromText("Handled on Flash-Lite.")},
				}}},
			}, nil
		}
		pt := r.PrepareTurn(context.Background(), "Click the open button", TurnOptions{})
		defer pt.Cleanup()
		req := pt.Req
		req.Handoff = &liveActorHandoffError{Reason: "need_planner", Mutated: false, Steps: 0}
		if _, err := pt.HeliumFn(req); err != nil {
			t.Fatalf("HeliumFn: %v", err)
		}
		if gotModel != FlashLiteMiddleModel {
			t.Fatalf("unmutated handoff started on %q, want %q", gotModel, FlashLiteMiddleModel)
		}
	})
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

	t.Run("escalates_stickily_on_supervisor_continue_veto", func(t *testing.T) {
		r, _ := newFlashLiteMiddleTestPlanner(t, true)
		r.skipFastCleanAuditInTest = false
		var (
			supCalls        atomic.Int32
			sawSupVetoEvent atomic.Bool
		)
		r.cfg.OnDebugEvent = func(kind string, detail map[string]any, _ []byte, _ int64) {
			if kind == "model_failover" && detail["event"] == "escalate_supervisor_veto" {
				sawSupVetoEvent.Store(true)
			}
		}
		r.supervisorFn = func(_ context.Context, mode, _ string, _ []byte, _ string) (string, error) {
			if mode == "audit" && supCalls.Add(1) == 1 {
				return "CONTINUE: The email subject field is still empty.", nil
			}
			return "COMPLETE", nil
		}
		if ResolveSupervisorModel() != DefaultComplexModel {
			t.Fatalf("ResolveSupervisorModel() = %q, want %q", ResolveSupervisorModel(), DefaultComplexModel)
		}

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
							Args: map[string]any{"code": `await click(120, 100);`},
						}}},
					}}},
				}, nil
			case 2:
				// Premature text exit on flash-lite -> triggers supervisor audit CONTINUE veto!
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role:  genai.RoleModel,
						Parts: []*genai.Part{genai.NewPartFromText("Done.")},
					}}},
				}, nil
			default:
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role:  genai.RoleModel,
						Parts: []*genai.Part{genai.NewPartFromText("Filled subject and finished.")},
					}}},
				}, nil
			}
		}

		res, err := r.RunTurnWithOptions(
			context.Background(),
			"Fill email subject and send",
			TurnOptions{DisablePointOnlyAutoDetect: true},
		)
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		want := []string{FlashLiteMiddleModel, FlashLiteMiddleModel, DefaultComplexModel}
		if !slices.Equal(models, want) {
			t.Fatalf("models = %v, want %v", models, want)
		}
		if res.SupervisorVetoes != 1 {
			t.Fatalf("SupervisorVetoes = %d, want 1", res.SupervisorVetoes)
		}
		if !sawSupVetoEvent.Load() {
			t.Fatal("expected model_failover event escalate_supervisor_veto")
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

func TestFlashLiteMiddleDoneHonestyGate(t *testing.T) {
	t.Setenv("ADK_COMPUTER_USE_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_PLANNER_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_COMPLEX_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_START_COMPLEX", "")
	t.Setenv("ADK_COMPUTER_USE_FLASH_LITE_MIDDLE", "")

	t.Run("blocks_premature_exit_and_escalates_step_2_to_helium", func(t *testing.T) {
		var totalDecCalls atomic.Int32
		decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			totalDecCalls.Add(1)
			var req struct {
				Questions map[string]any `json:"questions"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			w.Header().Set("Content-Type", "application/json")
			if _, ok := req.Questions["kind"]; ok {
				_, _ = w.Write(
					[]byte(
						`{"answers":{"kind":{"choice":"stop_need_writer","probabilities":{"stop_need_writer":0.91}},"is_risky":{"noul":0.02},"needs_verbal_answer":{"noul":0.05}}}`,
					),
				)
				return
			}
			_, _ = w.Write([]byte(`{"answers":{}}`))
		}))
		defer decSrv.Close()

		r, _ := newFlashLiteMiddleTestPlanner(t, true)
		r.cfg.DecisionsClient = decisions.NewClient(decisions.Config{
			APIKey:   "test-key",
			Endpoint: decSrv.URL,
		})

		var (
			models          []string
			sawVerifyPrompt bool
		)
		r.generateFn = func(_ context.Context, model string, contents []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			models = append(models, model)
			if len(models) == 1 {
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
							Name: "run_js",
							Args: map[string]any{
								"code": `await click(120, 100); await click(220, 140); done("All set");`,
								"done": true,
							},
						}}},
					}}},
				}, nil
			}
			for _, c := range contents {
				for _, p := range c.Parts {
					if strings.Contains(p.Text, plannerFlashLiteVerifyIncompleteNote) {
						sawVerifyPrompt = true
					}
				}
			}
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{
					Role:  genai.RoleModel,
					Parts: []*genai.Part{genai.NewPartFromText("Finished remaining items on Helium.")},
				}}},
			}, nil
		}

		res, err := r.RunTurnWithOptions(context.Background(), "Open settings and toggle dark mode", TurnOptions{
			PrecomputedDecision: &clickdriver.ClickPrediction{Action: "need_planner"},
		})
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if got := totalDecCalls.Load(); got != 1 {
			t.Fatalf("total gemini-decision-2 calls = %d, want 1 (single post-JS chokepoint pass)", got)
		}
		want := []string{FlashLiteMiddleModel, DefaultComplexModel}
		if !slices.Equal(models, want) {
			t.Fatalf("models = %v, want %v", models, want)
		}
		if !sawVerifyPrompt {
			t.Fatalf("Step 2 contents missing verification note %q", plannerFlashLiteVerifyIncompleteNote)
		}
		if res.Model != DefaultComplexModel {
			t.Fatalf("res.Model = %q, want %q", res.Model, DefaultComplexModel)
		}
	})

	t.Run("accepts_fast_early_exit_when_chokepoint_confirms_done", func(t *testing.T) {
		var totalDecCalls atomic.Int32
		decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			totalDecCalls.Add(1)
			var req struct {
				Questions map[string]any `json:"questions"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			w.Header().Set("Content-Type", "application/json")
			if _, ok := req.Questions["kind"]; ok {
				_, _ = w.Write(
					[]byte(
						`{"answers":{"kind":{"choice":"done","probabilities":{"done":0.93}},"is_risky":{"noul":0.02},"needs_verbal_answer":{"noul":0.04}}}`,
					),
				)
				return
			}
			_, _ = w.Write([]byte(`{"answers":{}}`))
		}))
		defer decSrv.Close()

		r, _ := newFlashLiteMiddleTestPlanner(t, true)
		r.cfg.DecisionsClient = decisions.NewClient(decisions.Config{
			APIKey:   "test-key",
			Endpoint: decSrv.URL,
		})

		var models []string
		r.generateFn = func(_ context.Context, model string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			models = append(models, model)
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{
					Role: genai.RoleModel,
					Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
						Name: "run_js",
						Args: map[string]any{
							"code": `await click(120, 100); await click(220, 140); done("Done");`,
							"done": true,
						},
					}}},
				}}},
			}, nil
		}

		res, err := r.RunTurnWithOptions(context.Background(), "Click both buttons", TurnOptions{
			PrecomputedDecision: &clickdriver.ClickPrediction{Action: "need_planner"},
		})
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if got := totalDecCalls.Load(); got != 1 {
			t.Fatalf("total gemini-decision-2 calls = %d, want 1 (single post-JS chokepoint pass)", got)
		}
		if !slices.Equal(models, []string{FlashLiteMiddleModel}) {
			t.Fatalf("models = %v, want single Step-1 early exit on %q", models, FlashLiteMiddleModel)
		}
		if res.Steps != 1 || res.Model != FlashLiteMiddleModel {
			t.Fatalf("res = steps:%d model:%q, want steps:1 model:%q", res.Steps, res.Model, FlashLiteMiddleModel)
		}
	})
}

func TestDeepReasoningBypassesDecisionHandsZeroCallsUnlessPrecomputedNavClick(t *testing.T) {
	t.Setenv("ADK_COMPUTER_USE_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_COMPLEX_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_FLASH_LITE_MIDDLE", "")

	var decCalls atomic.Int32
	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		decCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"answers":{}}`))
	}))
	defer decSrv.Close()

	r, _ := newFlashLiteMiddleTestPlanner(t, true)
	r.cfg.DecisionsClient = decisions.NewClient(decisions.Config{
		APIKey:   "test-key",
		Endpoint: decSrv.URL,
	})
	r.cfg.SessionContext.UpdateAXControls(`[#1 button "Submit" (100,100)] [#2 tab "Settings" (200,50)]`, "")

	// 1. DeepReasoning without PrecomputedDecision -> allowDecisionGate=false & 0 Decisions calls.
	if r.allowDecisionGate(TurnOptions{DeepReasoning: true}, false, false) {
		t.Fatal("allowDecisionGate(DeepReasoning=true, prePred=nil) = true, want false")
	}
	// 2. DeepReasoning with non-nav button click -> allowDecisionGate=false.
	if r.allowDecisionGate(TurnOptions{
		DeepReasoning:       true,
		PrecomputedDecision: &clickdriver.ClickPrediction{Action: "click", PickedRole: "button", Confidence: 0.95},
	}, false, false) {
		t.Fatal("allowDecisionGate(DeepReasoning=true, button click) = true, want false")
	}
	// 3. DeepReasoning with precomputed nav tab click -> allowDecisionGate=true (1 head-start click allowed).
	if !r.allowDecisionGate(TurnOptions{
		DeepReasoning:       true,
		PrecomputedDecision: &clickdriver.ClickPrediction{Action: "click", PickedRole: "tab", Confidence: 0.95},
	}, false, false) {
		t.Fatal("allowDecisionGate(DeepReasoning=true, tab click) = false, want true")
	}

	// 4. End-to-end RunTurnWithOptions(DeepReasoning=true) with no precomputed nav click makes 0 Decisions calls and starts directly on Helium.
	var gotModel string
	r.generateFn = func(_ context.Context, model string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
		gotModel = model
		return &genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{{Content: &genai.Content{
				Role:  genai.RoleModel,
				Parts: []*genai.Part{genai.NewPartFromText("Solved on Helium.")},
			}}},
		}, nil
	}
	res, err := r.RunTurnWithOptions(
		context.Background(),
		"Format every row with distinct colors",
		TurnOptions{DeepReasoning: true},
	)
	if err != nil {
		t.Fatalf("RunTurnWithOptions: %v", err)
	}
	if got := decCalls.Load(); got != 0 {
		t.Fatalf("DeepReasoning bypass made %d gemini-decision-2 calls, want 0", got)
	}
	if gotModel != DefaultComplexModel || res.Model != DefaultComplexModel {
		t.Fatalf("gotModel=%q res.Model=%q, want %q", gotModel, res.Model, DefaultComplexModel)
	}

	// 5. Direct runDecisionHandsTurn(DeepReasoning=true) with non-nav PrecomputedDecision hands off in 0ms with 0 Decisions calls.
	_, hoErr := r.runDecisionHandsTurn(StepRunRequest{
		Ctx:           context.Background(),
		Clean:         "Complex multi-row edit",
		DeepReasoning: true,
		Options: TurnOptions{
			DeepReasoning:       true,
			PrecomputedDecision: &clickdriver.ClickPrediction{Action: "scroll_down", Confidence: 0.90},
		},
	})
	var ho *liveActorHandoffError
	if hoErr == nil || !strings.Contains(hoErr.Error(), "deep_reasoning_escalate") {
		t.Fatalf("runDecisionHandsTurn DeepReasoning bypass err = %v, want deep_reasoning_escalate handoff", hoErr)
	}
	_ = ho
	if got := decCalls.Load(); got != 0 {
		t.Fatalf("runDecisionHandsTurn DeepReasoning bypass made %d gemini-decision-2 calls, want 0", got)
	}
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

func TestFlashLiteMiddleDynamicScreenBlocksPrematureDoneAndEscalatesToHelium(t *testing.T) {
	t.Setenv("ADK_COMPUTER_USE_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_PLANNER_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_COMPLEX_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_START_COMPLEX", "")
	t.Setenv("ADK_COMPUTER_USE_FLASH_LITE_MIDDLE", "")

	r, mb := newFlashLiteMiddleTestPlanner(t, true)
	// Feed 3 distinct autonomous frames (>=320ms apart) so isDynamicScreen latches
	// on Step 1 (mirroring G1_AimTrainer where post_js_chokepoint is skipped).
	_, _ = mb.UpdateWithMeta(1, 320, 200, makeTestPatternJPEG(t, 160, 100, 1), FrameUpdateMeta{})
	_, _ = mb.UpdateWithMeta(2, 320, 200, makeTestPatternJPEG(t, 160, 100, 50), FrameUpdateMeta{})
	time.Sleep(340 * time.Millisecond)
	_, _ = mb.UpdateWithMeta(3, 320, 200, makeTestPatternJPEG(t, 160, 100, 100), FrameUpdateMeta{})
	if !mb.HasAutonomousMotion() {
		t.Fatal("expected mb.HasAutonomousMotion() == true before RunTurnWithOptions")
	}

	var models []string
	r.generateFn = func(_ context.Context, model string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
		models = append(models, model)
		if len(models) == 1 {
			// Step 1 on Flash-Lite declares done=true right after clicking Start.
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{
					Role: genai.RoleModel,
					Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
						Name: "run_js",
						Args: map[string]any{
							"code": `await click(160, 100); done("Clicked Start");`,
							"done": true,
						},
					}}},
				}}},
			}, nil
		}
		return &genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{{Content: &genai.Content{
				Role:  genai.RoleModel,
				Parts: []*genai.Part{genai.NewPartFromText("Finished aiming all targets on Helium.")},
			}}},
		}, nil
	}

	res, err := r.RunTurnWithOptions(context.Background(), "Play the aim trainer and hit all targets", TurnOptions{
		PrecomputedDecision: &clickdriver.ClickPrediction{Action: "need_planner"},
	})
	if err != nil {
		t.Fatalf("RunTurnWithOptions: %v", err)
	}
	want := []string{FlashLiteMiddleModel, DefaultComplexModel}
	if !slices.Equal(models, want) {
		t.Fatalf(
			"models = %v, want %v (Flash-Lite done=true on isDynamicScreen must NOT early-exit and must escalate Step 2 to Helium)",
			models,
			want,
		)
	}
	if res.Model != DefaultComplexModel || res.Steps != 2 {
		t.Fatalf("res = steps:%d model:%q, want steps:2 model:%q", res.Steps, res.Model, DefaultComplexModel)
	}
}
