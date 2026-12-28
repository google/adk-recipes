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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/genai"

	"github.com/google/adk-recipes/contrib/go/computer-use/internal/actions"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/safety"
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
		r.skipFastCleanAuditInTest = true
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

		res, err := r.RunTurnWithOptions(parentCtx, "Long build", TurnOptions{DeepReasoning: true})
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

	t.Run("stream_error_clamped_turn_deadline_preserves_progress_text", func(t *testing.T) {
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
		r.skipFastCleanAuditInTest = true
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

		res, err := r.RunTurnWithOptions(parentCtx, "Build multi-part doc", TurnOptions{})
		if err != nil {
			t.Fatalf("RunTurnWithOptions returned error %v, want clean TurnResult (nil err)", err)
		}
		if parentCtx.Err() != nil {
			t.Fatalf("expected parentCtx still alive with wind-down headroom, got %v", parentCtx.Err())
		}
		if res.CompletedNormally {
			t.Fatalf("expected CompletedNormally=false, got %+v", res)
		}
		if !strings.Contains(res.Text, "Completed part 1.") || !strings.HasSuffix(res.Text, wantPauseSuffix) {
			t.Fatalf("res.Text = %q, want preserved progress + suffix %q", res.Text, wantPauseSuffix)
		}
	})

	t.Run("supervisor_veto_extension_clamped_to_parent_deadline", func(t *testing.T) {
		t.Parallel()

		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 160, 100, makeTestPatternJPEG(t, 160, 100, 5))
		bridge := &fakePlannerBridge{
			onSend: func(_ protocol.ActionCommand) {
				_, _ = mb.Update(2, 160, 100, makeTestPatternJPEG(t, 160, 100, 6))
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
		r.skipFastCleanAuditInTest = false
		r.skipSettleDelayInTest = true
		r.turnTimeoutOverride = 160 * time.Millisecond
		t.Cleanup(r.CloseJSCanvas)

		var auditCalls atomic.Int32
		r.supervisorFn = func(_ context.Context, mode, _ string, _ []byte, _ string) (string, error) {
			if mode == "audit" {
				if auditCalls.Add(1) == 1 {
					return "CONTINUE: Finish the save button.", nil
				}
				return "COMPLETE", nil
			}
			return "OK", nil
		}

		parentDL := time.Now().Add(16 * time.Second)
		parentCtx, cancel := context.WithDeadline(context.Background(), parentDL)
		defer cancel()

		var (
			step          atomic.Int32
			step3Deadline time.Time
		)
		r.generateFn = func(ctx context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			switch step.Add(1) {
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
				if dl, ok := ctx.Deadline(); ok {
					step3Deadline = dl
				}
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
							Name: "run_js",
							Args: map[string]any{"code": "// [x] #a0\nawait click(200, 140);"},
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

		res, err := r.RunTurnWithOptions(parentCtx, "Save changes", TurnOptions{StartComplex: true})
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if !res.CompletedNormally {
			t.Fatalf("expected CompletedNormally=true, got %+v", res)
		}
		maxAllowed := parentDL.Add(-parentDeadlineWindDown + 250*time.Millisecond)
		if step3Deadline.IsZero() || step3Deadline.After(maxAllowed) {
			t.Fatalf(
				"step 3 deadline = %v, want <= %v (parentDL=%v minus wind-down)",
				step3Deadline,
				maxAllowed,
				parentDL,
			)
		}
	})
}

func TestChecklistBounceStopsPrematureProgressReportExits(t *testing.T) {
	t.Parallel()

	newPlanner := func(t *testing.T) *Planner {
		t.Helper()
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 160, 100, makeTestPatternJPEG(t, 160, 100, 7))
		bridge := &fakePlannerBridge{
			onSend: func(_ protocol.ActionCommand) {
				cur := mb.Latest()
				nextID := int64(2)
				if cur != nil {
					nextID = cur.FrameID + 1
				}
				_, _ = mb.Update(nextID, 160, 100, makeTestPatternJPEG(t, 160, 100, int(nextID)))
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

	t.Run("bounces_progress_report_while_open_items_remain", func(t *testing.T) {
		t.Parallel()
		r := newPlanner(t)

		var auditCalls atomic.Int32
		r.supervisorFn = func(_ context.Context, mode, _ string, _ []byte, _ string) (string, error) {
			if mode == "audit" {
				auditCalls.Add(1)
				return "COMPLETE", nil
			}
			return "OK", nil
		}

		var (
			step            atomic.Int32
			mu              sync.Mutex
			bouncePromptTxt string
		)
		r.generateFn = func(_ context.Context, _ string, contents []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			switch step.Add(1) {
			case 1:
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
							Name: "run_js",
							Args: map[string]any{
								"code": "// PLAN: Build diagram\n// [ ] Draw box\n// [ ] Connect arrow\nawait click(120, 120);\nreturn true;",
							},
						}}},
					}}},
				}, nil
			case 2:
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{
							genai.NewPartFromText("Progress update: started box; you can finish the rest manually."),
						},
					}}},
				}, nil
			case 3:
				last := contents[len(contents)-1]
				var sb strings.Builder
				for _, p := range last.Parts {
					sb.WriteString(p.Text)
				}
				mu.Lock()
				bouncePromptTxt = sb.String()
				mu.Unlock()
				if auditCalls.Load() != 0 {
					t.Errorf("expected 0 supervisor audit calls during checklist bounce, got %d", auditCalls.Load())
				}
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
							Name: "run_js",
							Args: map[string]any{
								"code": "// [x] #a0\n// [x] #a1\nawait click(240, 140);\nreturn true;",
							},
						}}},
					}}},
				}, nil
			default:
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role:  genai.RoleModel,
						Parts: []*genai.Part{genai.NewPartFromText("All done.")},
					}}},
				}, nil
			}
		}

		res, err := r.RunTurnWithOptions(context.Background(), "Build diagram", TurnOptions{DeepReasoning: true})
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if !res.CompletedNormally || res.Text != "All done." {
			t.Fatalf("res = %+v, want CompletedNormally=true Text=%q", res, "All done.")
		}
		mu.Lock()
		gotPrompt := bouncePromptTxt
		mu.Unlock()
		for _, want := range []string{"[CHECKLIST STILL OPEN", "#a0 Draw box", "#a1 Connect arrow", "context menu"} {
			if !strings.Contains(gotPrompt, want) {
				t.Fatalf("bounce prompt missing %q:\n%s", want, gotPrompt)
			}
		}
	})

	t.Run("caps_at_2_bounces_then_falls_through_to_supervisor", func(t *testing.T) {
		t.Parallel()
		r := newPlanner(t)

		var auditCalls atomic.Int32
		r.supervisorFn = func(_ context.Context, mode, _ string, _ []byte, _ string) (string, error) {
			if mode == "audit" {
				auditCalls.Add(1)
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
								"code": "// PLAN: Two parts\n// [ ] Part A\n// [ ] Part B\nawait click(120, 120);\nreturn true;",
							},
						}}},
					}}},
				}, nil
			}
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{
					Role:  genai.RoleModel,
					Parts: []*genai.Part{genai.NewPartFromText("Status update: partially complete.")},
				}}},
			}, nil
		}

		res, err := r.RunTurnWithOptions(context.Background(), "Two parts", TurnOptions{DeepReasoning: true})
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if !res.CompletedNormally {
			t.Fatalf("expected CompletedNormally=true after supervisor fallback, got %+v", res)
		}
		// Step 1: run_js, Step 2: bounce 1/2, Step 3: bounce 2/2, Step 4: falls through to supervisor -> COMPLETE.
		if gotSteps := step.Load(); gotSteps != 4 {
			t.Fatalf("generateFn calls = %d, want 4 (1 action + 2 bounces + 1 fallthrough)", gotSteps)
		}
		if gotAudits := auditCalls.Load(); gotAudits != 1 {
			t.Fatalf("supervisor audit calls = %d, want 1", gotAudits)
		}
	})

	t.Run("does_not_bounce_genuine_question", func(t *testing.T) {
		t.Parallel()
		r := newPlanner(t)

		var auditCalls atomic.Int32
		r.supervisorFn = func(_ context.Context, mode, _ string, _ []byte, _ string) (string, error) {
			if mode == "audit" {
				auditCalls.Add(1)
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
								"code": "// PLAN: Update draft\n// [ ] Edit section 1\n// [ ] Edit section 2\nawait click(120, 120);\nreturn true;",
							},
						}}},
					}}},
				}, nil
			}
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{
					Role:  genai.RoleModel,
					Parts: []*genai.Part{genai.NewPartFromText("Should I overwrite the existing draft?")},
				}}},
			}, nil
		}

		res, err := r.RunTurnWithOptions(context.Background(), "Update draft", TurnOptions{DeepReasoning: true})
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if gotSteps := step.Load(); gotSteps != 2 {
			t.Fatalf("generateFn calls = %d, want 2 (no checklist bounce on question ending with '?')", gotSteps)
		}
		if res.Text != "Should I overwrite the existing draft?" {
			t.Fatalf("res.Text = %q, want question preserved", res.Text)
		}
	})
}

func TestSupervisorMaxOutputTokensPreventTruncation(t *testing.T) {
	t.Parallel()

	for _, mode := range []string{"audit", "monitor"} {
		if got := supervisorMaxOutputTokens(mode); got < 2048 {
			t.Fatalf("supervisorMaxOutputTokens(%q) = %d, want >= 2048", mode, got)
		}
	}
}

func TestRunJSDoneAuditsDirectlyWithoutExtraToolsEmptyTurn(t *testing.T) {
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

		var auditCalls atomic.Int32
		r.supervisorFn = func(_ context.Context, mode, _ string, _ []byte, _ string) (string, error) {
			if mode == "audit" {
				auditCalls.Add(1)
				return "COMPLETE", nil
			}
			return "OK", nil
		}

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

		res, err := r.RunTurnWithOptions(context.Background(), "Update form", TurnOptions{DeepReasoning: true})
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if !res.CompletedNormally || res.Text != "All done" || res.ExitPath != "js_done_audit" {
			t.Fatalf("res = %+v, want CompletedNormally=true Text=%q ExitPath=%q", res, "All done", "js_done_audit")
		}
		if got := llmSteps.Load(); got != 1 {
			t.Fatalf("llmSteps = %d, want 1 (no wasted extra tools=[] roundtrip)", got)
		}
		if got := auditCalls.Load(); got != 1 {
			t.Fatalf("supervisor audit calls = %d, want 1", got)
		}
	})

	t.Run("deep_reasoning_zero_mutation_done_complete", func(t *testing.T) {
		t.Parallel()
		r := newPlanner(t)

		var auditCalls atomic.Int32
		r.supervisorFn = func(_ context.Context, mode, _ string, _ []byte, _ string) (string, error) {
			if mode == "audit" {
				auditCalls.Add(1)
				return "COMPLETE", nil
			}
			return "OK", nil
		}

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

		res, err := r.RunTurnWithOptions(context.Background(), "Finish task", TurnOptions{DeepReasoning: true})
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if !res.CompletedNormally || res.Text != "All done" || res.ExitPath != "js_done_audit" {
			t.Fatalf("res = %+v, want CompletedNormally=true Text=%q ExitPath=%q", res, "All done", "js_done_audit")
		}
		if got := llmSteps.Load(); got != 2 {
			t.Fatalf("llmSteps = %d, want 2 (0-mutation done block audits directly without Step 3 tools=[] turn)", got)
		}
		if got := auditCalls.Load(); got != 1 {
			t.Fatalf("supervisor audit calls = %d, want 1", got)
		}
	})

	t.Run("deep_reasoning_done_supervisor_veto_injects_continue_same_step", func(t *testing.T) {
		t.Parallel()
		r := newPlanner(t)

		var auditCalls atomic.Int32
		r.supervisorFn = func(_ context.Context, mode, _ string, _ []byte, _ string) (string, error) {
			if mode == "audit" {
				if auditCalls.Add(1) == 1 {
					return "CONTINUE: Align the right boundary before finishing.", nil
				}
				return "COMPLETE", nil
			}
			return "OK", nil
		}

		var (
			llmSteps    atomic.Int32
			mu          sync.Mutex
			step2Prompt string
		)
		r.generateFn = func(_ context.Context, _ string, contents []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			switch llmSteps.Add(1) {
			case 1:
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
							Name: "run_js",
							Args: map[string]any{
								"code": "// PLAN: Align item\n// [ ] Place item\n// [x] #a0\nawait click(120, 120);\nawait say('All done');\ndone();",
							},
						}}},
					}}},
				}, nil
			case 2:
				var sb strings.Builder
				if len(contents) > 0 {
					for _, p := range contents[len(contents)-1].Parts {
						sb.WriteString(p.Text)
					}
				}
				mu.Lock()
				step2Prompt = sb.String()
				mu.Unlock()
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
							Name: "run_js",
							Args: map[string]any{
								"code": "await click(240, 140);\nawait say('Boundary aligned.');\ndone();",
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

		res, err := r.RunTurnWithOptions(context.Background(), "Align item", TurnOptions{DeepReasoning: true})
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if !res.CompletedNormally || res.Text != "Boundary aligned." || res.ExitPath != "js_done_audit" {
			t.Fatalf(
				"res = %+v, want CompletedNormally=true Text=%q ExitPath=%q",
				res,
				"Boundary aligned.",
				"js_done_audit",
			)
		}
		if got := llmSteps.Load(); got != 2 {
			t.Fatalf("llmSteps = %d, want 2 (veto on step 1, audit complete on step 2)", got)
		}
		if got := auditCalls.Load(); got != 2 {
			t.Fatalf("supervisor audit calls = %d, want 2", got)
		}
		mu.Lock()
		gotPrompt := step2Prompt
		mu.Unlock()
		const wantVeto = "[SUPERVISOR AUDIT VETO]: Align the right boundary before finishing."
		if !strings.Contains(gotPrompt, wantVeto) {
			t.Fatalf("step 2 prompt missing %q:\n%s", wantVeto, gotPrompt)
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
