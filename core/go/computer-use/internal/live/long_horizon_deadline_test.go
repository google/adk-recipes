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
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/genai"

	"github.com/google/adk-recipes/core/go/computer-use/internal/actions"
	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/core/go/computer-use/internal/safety"
)

func TestClampTurnDeadline(t *testing.T) {
	t.Parallel()

	now := time.Now()
	candidate10m := now.Add(10 * time.Minute)
	candidate45s := now.Add(45 * time.Second)

	t.Run("no_parent_deadline_keeps_candidate", func(t *testing.T) {
		t.Parallel()
		got := clampTurnDeadline(context.Background(), candidate10m)
		if !got.Equal(candidate10m) {
			t.Fatalf("clampTurnDeadline(Background) = %v, want %v", got, candidate10m)
		}
	})

	t.Run("tighter_parent_deadline_reserves_wind_down_buffer", func(t *testing.T) {
		t.Parallel()
		parentDL := now.Add(3 * time.Minute)
		ctx, cancel := context.WithDeadline(context.Background(), parentDL)
		defer cancel()

		got := clampTurnDeadline(ctx, candidate10m)
		want := parentDL.Add(-parentDeadlineWindDown)
		if !got.Equal(want) {
			t.Fatalf("clampTurnDeadline(3m parent, 10m cand) = %v, want %v", got, want)
		}
	})

	t.Run("shorter_candidate_unchanged", func(t *testing.T) {
		t.Parallel()
		parentDL := now.Add(3 * time.Minute)
		ctx, cancel := context.WithDeadline(context.Background(), parentDL)
		defer cancel()

		got := clampTurnDeadline(ctx, candidate45s)
		if !got.Equal(candidate45s) {
			t.Fatalf("clampTurnDeadline(3m parent, 45s cand) = %v, want %v", got, candidate45s)
		}
	})

	t.Run("short_parent_deadline_caps_at_parent_without_subtracting_buffer", func(t *testing.T) {
		t.Parallel()
		parentDL := now.Add(5 * time.Second)
		ctx, cancel := context.WithDeadline(context.Background(), parentDL)
		defer cancel()

		got := clampTurnDeadline(ctx, candidate45s)
		if !got.Equal(parentDL) {
			t.Fatalf("clampTurnDeadline(5s parent, 45s cand) = %v, want %v", got, parentDL)
		}
	})
}

func TestLongHorizonDeadlineCleanPauseInsteadOf504(t *testing.T) {
	t.Parallel()

	const wantPauseSuffix = "Paused at the turn time limit — say 'continue' to keep going."

	t.Run("stream_error_parent_deadline_returns_clean_pause", func(t *testing.T) {
		t.Parallel()

		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 160, 100, makeTestPatternJPEG(t, 160, 100, 1))
		bridge := &fakePlannerBridge{
			onSend: func(_ protocol.ActionCommand) {
				_, _ = mb.Update(2, 160, 100, makeTestPatternJPEG(t, 160, 100, 2))
			},
		}
		exec := actions.NewExecutor(actions.Config{
			Bridge:       bridge,
			Safety:       safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
			DedupeWindow: time.Nanosecond,
		})
		var sawDeadlineStep atomic.Bool
		r := NewPlanner(Config{
			Mailbox:    mb,
			HostBridge: bridge,
			Executor:   exec,
			OnDebugEvent: func(kind string, detail map[string]any, _ []byte, _ int64) {
				if kind == "planner_step" {
					if reason, _ := detail["exit_reason"].(string); reason == "deadline" {
						sawDeadlineStep.Store(true)
					}
				}
			},
		})
		r.skipSettleDelayInTest = true
		t.Cleanup(r.CloseJSCanvas)

		var step atomic.Int32
		r.generateFn = func(ctx context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			if step.Add(1) == 1 {
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
							Name: "run_js",
							Args: map[string]any{
								"code": "// PLAN: Long build\n// [ ] Part 1\n// [ ] Part 2\nawait click(120, 120);\nreturn true;",
							},
						}}},
					}}},
				}, nil
			}
			// Simulate an in-flight LLM stream interrupted by parentCtx deadline.
			<-ctx.Done()
			return nil, ctx.Err()
		}

		parentCtx, cancel := context.WithTimeout(context.Background(), 220*time.Millisecond)
		defer cancel()

		res, err := checksPass(r).RunTurnWithOptions(parentCtx, "Long build", TurnOptions{DeepReasoning: true})
		if err != nil {
			t.Fatalf("RunTurnWithOptions returned error %v, want clean TurnResult (nil err)", err)
		}
		if res.CompletedNormally {
			t.Fatalf("expected CompletedNormally=false on deadline exit, got %+v", res)
		}
		if res.Steps < 2 {
			t.Fatalf("res.Steps = %d, want >= 2", res.Steps)
		}
		if !strings.HasSuffix(res.Text, wantPauseSuffix) {
			t.Fatalf("res.Text = %q, want suffix %q", res.Text, wantPauseSuffix)
		}
		if !sawDeadlineStep.Load() {
			t.Fatal("expected planner_step debug event with exit_reason=deadline")
		}
	})

	t.Run("stream_error_clamped_turn_deadline_pauses", func(t *testing.T) {
		t.Parallel()

		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 160, 100, makeTestPatternJPEG(t, 160, 100, 3))
		bridge := &fakePlannerBridge{
			onSend: func(_ protocol.ActionCommand) {
				_, _ = mb.Update(2, 160, 100, makeTestPatternJPEG(t, 160, 100, 4))
			},
		}
		exec := actions.NewExecutor(actions.Config{
			Bridge:       bridge,
			Safety:       safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
			DedupeWindow: time.Nanosecond,
		})
		r := NewPlanner(Config{
			Mailbox:    mb,
			HostBridge: bridge,
			Executor:   exec,
		})
		r.skipSettleDelayInTest = true
		r.turnTimeoutOverride = 160 * time.Millisecond
		t.Cleanup(r.CloseJSCanvas)

		var step atomic.Int32
		r.generateFn = func(ctx context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			if step.Add(1) == 1 {
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{
							genai.NewPartFromText("Completed part 1."),
							{FunctionCall: &genai.FunctionCall{
								Name: "run_js",
								Args: map[string]any{"code": "await click(120, 120);\nreturn true;"},
							}},
						},
					}}},
				}, nil
			}
			// Wait for the clamped turnDeadline to expire while parentCtx is still alive.
			<-ctx.Done()
			return nil, ctx.Err()
		}

		parentCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		res, err := checksPass(r).RunTurnWithOptions(parentCtx, "Build multi-part doc", TurnOptions{})
		if err != nil {
			t.Fatalf("RunTurnWithOptions returned error %v, want clean TurnResult (nil err)", err)
		}
		if parentCtx.Err() != nil {
			t.Fatalf("expected parentCtx still alive with wind-down headroom, got %v", parentCtx.Err())
		}
		if res.CompletedNormally {
			t.Fatalf("expected CompletedNormally=false, got %+v", res)
		}
		if !strings.HasSuffix(res.Text, wantPauseSuffix) {
			t.Fatalf("res.Text = %q, want the suffix %q", res.Text, wantPauseSuffix)
		}
	})

}

func TestRunJSDoneIsCheckedWithoutAnotherPlannerStep(t *testing.T) {
	t.Parallel()

	newPlanner := func(t *testing.T) *Planner {
		t.Helper()
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 160, 100, makeTestPatternJPEG(t, 160, 100, 11))
		bridge := &fakePlannerBridge{
			onSend: func(_ protocol.ActionCommand) {
				cur := mb.Latest()
				nextID := int64(2)
				if cur != nil {
					nextID = cur.FrameID + 1
				}
				_, _ = mb.Update(nextID, 160, 100, makeTestPatternJPEG(t, 160, 100, int(nextID)+10))
			},
		}
		exec := actions.NewExecutor(actions.Config{
			Bridge:       bridge,
			Safety:       safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
			DedupeWindow: time.Nanosecond,
		})
		r := NewPlanner(Config{
			Mailbox:    mb,
			HostBridge: bridge,
			Executor:   exec,
		})
		r.skipSettleDelayInTest = true
		t.Cleanup(r.CloseJSCanvas)
		return r
	}

	t.Run("deep_reasoning_mutating_done_complete", func(t *testing.T) {
		t.Parallel()
		r := newPlanner(t)

		var llmSteps atomic.Int32
		r.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			n := llmSteps.Add(1)
			if n == 1 {
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
							Name: "run_js",
							Args: map[string]any{
								"code": "// PLAN: Update form\n// [ ] Click button\n// [x] #a0\nawait click(120, 120);\nawait say('All done');\ndone();",
							},
						}}},
					}}},
				}, nil
			}
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{
					Role:  genai.RoleModel,
					Parts: []*genai.Part{genai.NewPartFromText("Unexpected extra tools=[] turn.")},
				}}},
			}, nil
		}

		res, err := checksPass(r).RunTurnWithOptions(context.Background(), "Update form", TurnOptions{DeepReasoning: true})
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if !res.CompletedNormally || res.Text != "All done" || res.ExitPath != "deep_check_ok" {
			t.Fatalf("res = %+v, want CompletedNormally=true Text=%q ExitPath=%q", res, "All done", "deep_check_ok")
		}
		if got := llmSteps.Load(); got != 1 {
			t.Fatalf("llmSteps = %d, want 1 (no wasted extra tools=[] roundtrip)", got)
		}
	})

	t.Run("deep_reasoning_zero_mutation_done_complete", func(t *testing.T) {
		t.Parallel()
		r := newPlanner(t)

		var llmSteps atomic.Int32
		r.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			switch llmSteps.Add(1) {
			case 1:
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
							Name: "run_js",
							Args: map[string]any{
								"code": "// PLAN: Finish task\n// [ ] Part 1\nawait click(120, 120);",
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
							Args: map[string]any{
								"code": "// [x] #a0\nawait say('All done');\ndone();",
							},
						}}},
					}}},
				}, nil
			default:
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role:  genai.RoleModel,
						Parts: []*genai.Part{genai.NewPartFromText("Unexpected extra tools=[] turn.")},
					}}},
				}, nil
			}
		}

		res, err := checksPass(r).RunTurnWithOptions(context.Background(), "Finish task", TurnOptions{DeepReasoning: true})
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if !res.CompletedNormally || res.Text != "All done" || res.ExitPath != "deep_check_ok" {
			t.Fatalf("res = %+v, want CompletedNormally=true Text=%q ExitPath=%q", res, "All done", "deep_check_ok")
		}
		if got := llmSteps.Load(); got != 2 {
			t.Fatalf("llmSteps = %d, want 2 (the done block goes straight to the deep check)", got)
		}
	})

}

func TestCoordLoopTrackerDoesNotStaleFireAfterPivot(t *testing.T) {
	t.Parallel()
	var tr coordLoopTracker
	if tr.Record(1, 500, 820) || tr.Record(2, 502, 818) {
		t.Fatal("first 2 clicks at (500,820) must not trigger coord loop")
	}
	if !tr.Record(3, 498, 822) {
		t.Fatal("3rd click at (500,820) must trigger coord loop")
	}
	// Pivoting to brand-new coordinates must NOT keep re-firing on stale (500,820) history.
	for step, pt := range [][2]int{{125, 850}, {978, 476}, {310, 700}} {
		if tr.Record(4+step, pt[0], pt[1]) {
			t.Fatalf("unexpected stale coord-loop fire after pivot to (%d,%d) at step %d", pt[0], pt[1], 4+step)
		}
	}
	// Returning to a 2-spot oscillation must still trigger once the current click hits a repeated cluster.
	var osc coordLoopTracker
	if osc.Record(1, 100, 100) || osc.Record(2, 400, 400) || osc.Record(3, 105, 102) {
		t.Fatal("partial oscillation must not fire early")
	}
	if !osc.Record(4, 398, 402) {
		t.Fatal("A->B->A->B oscillation must fire on 2nd B")
	}
	if osc.Record(5, 800, 800) {
		t.Fatal("pivot to fresh C (800,800) must not inherit oscillation warning")
	}
}
