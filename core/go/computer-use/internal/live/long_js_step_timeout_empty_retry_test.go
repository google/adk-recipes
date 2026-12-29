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
	"errors"
	"iter"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/genai"

	"github.com/google/adk-recipes/core/go/computer-use/internal/actions"
	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/core/go/computer-use/internal/safety"
)

func TestFallbackStepTimeoutUsesTargetModelBudget(t *testing.T) {
	t.Parallel()

	farDeadline := time.Now().Add(10 * time.Minute)
	lowCfg := &genai.GenerateContentConfig{
		ThinkingConfig: &genai.ThinkingConfig{ThinkingLevel: genai.ThinkingLevelLow},
	}
	highCfg := &genai.GenerateContentConfig{
		ThinkingConfig: &genai.ThinkingConfig{ThinkingLevel: genai.ThinkingLevelHigh},
	}

	// 1. Flash-Lite -> Helium on long-horizon turns gets Helium's 30s/45s timeout (not 15s).
	if got := fallbackStepTimeout(DefaultComplexModel, plannerShellLongStepTimeout, lowCfg, farDeadline); got != plannerShellLongStepTimeout {
		t.Fatalf("helium shell fallback timeout = %s, want %s", got, plannerShellLongStepTimeout)
	}
	if got := fallbackStepTimeout(DefaultComplexModel, plannerLongStepTimeout, lowCfg, farDeadline); got != plannerLongStepTimeout {
		t.Fatalf("helium long fallback timeout = %s, want %s", got, plannerLongStepTimeout)
	}
	if got := fallbackStepTimeout(DefaultComplexModel, plannerStepTimeout, lowCfg, farDeadline); got != plannerStepTimeout {
		t.Fatalf("helium normal fallback timeout = %s, want %s", got, plannerStepTimeout)
	}

	// 2. Neon -> Helium failover gets Helium's timeout (15s/30s/45s), never Neon's 120s-150s.
	if got := fallbackStepTimeout(DefaultComplexModel, plannerStepTimeout, lowCfg, farDeadline); got >= plannerNeonLowStepTimeout {
		t.Fatalf("neon->helium low fallback timeout = %s, must stay below neon budget %s", got, plannerNeonLowStepTimeout)
	}
	if got := fallbackStepTimeout(DefaultComplexModel, plannerLongStepTimeout, highCfg, farDeadline); got != plannerDeepThinkingStepTimeout {
		t.Fatalf("neon->helium deep fallback timeout = %s, want %s (not neon 150s)", got, plannerDeepThinkingStepTimeout)
	}

	// 3. Flash-Lite stays capped at 8s regardless of baseStepTimeout.
	if got := fallbackStepTimeout(FlashLiteMiddleModel, plannerShellLongStepTimeout, lowCfg, farDeadline); got != plannerFlashLiteStepTimeout {
		t.Fatalf("flash-lite fallback timeout = %s, want %s", got, plannerFlashLiteStepTimeout)
	}

	// 4. Turn deadline clamping.
	tightDeadline := time.Now().Add(5 * time.Second)
	if got := fallbackStepTimeout(DefaultComplexModel, plannerShellLongStepTimeout, lowCfg, tightDeadline); got <= 0 || got > 5*time.Second {
		t.Fatalf("tight deadline fallback timeout = %s, want in (0, 5s]", got)
	}
	if got := fallbackStepTimeout(DefaultComplexModel, plannerShellLongStepTimeout, lowCfg, time.Now().Add(-time.Second)); got != 0 {
		t.Fatalf("expired deadline fallback timeout = %s, want 0", got)
	}
}

func TestStreamModelWithFallbackHedgeAndFailoverUseBaseStepTimeout(t *testing.T) {
	t.Parallel()

	t.Run("helium_shell_hedge_and_failover_keep_45s", func(t *testing.T) {
		t.Parallel()
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 320, 200, makeTestJPEG(t, 320, 200, 1))
		r := NewPlanner(Config{Mailbox: mb})
		r.ttftTimeout = 30 * time.Millisecond

		var (
			mu       sync.Mutex
			budgets  []time.Duration
			attempts atomic.Int32
		)
		r.generateStreamLaneFn = func(ctx context.Context, _ int, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
			dl, ok := ctx.Deadline()
			if !ok {
				t.Errorf("expected stream attempt ctx to have deadline")
			} else {
				mu.Lock()
				budgets = append(budgets, time.Until(dl))
				mu.Unlock()
			}
			attempt := attempts.Add(1)
			return func(yield func(*genai.GenerateContentResponse, error) bool) {
				switch attempt {
				case 1:
					time.Sleep(60 * time.Millisecond)
					yield(nil, errors.New("Error 503: temporary backend hiccup"))
				case 2:
					yield(nil, errors.New("Error 503: temporary backend hiccup"))
				default:
					yield(&genai.GenerateContentResponse{
						Candidates: []*genai.Candidate{{
							Content: &genai.Content{
								Role:  genai.RoleModel,
								Parts: []*genai.Part{genai.NewPartFromText("Recovered")},
							},
						}},
					}, nil)
				}
			}
		}

		turnDeadline := time.Now().Add(10 * time.Minute)
		contents := []*genai.Content{{Role: genai.RoleUser, Parts: []*genai.Part{genai.NewPartFromText("test")}}}
		res, err := r.streamModelWithFallback(
			context.Background(),
			DefaultComplexModel,
			contents,
			buildPlannerStep1StaticConfig(DefaultComplexModel, true, false, true, true, false, false),
			plannerShellLongStepTimeout,
			turnDeadline,
			true,
			true,
			false,
			false,
			false,
			0,
			plannerDualFireOpts{BaseStepTimeout: plannerShellLongStepTimeout},
			nil,
			nil,
			nil,
		)
		if err != nil {
			t.Fatalf("streamModelWithFallback: %v", err)
		}
		if len(res.Parts) == 0 || res.Parts[0].Text != "Recovered" {
			t.Fatalf("unexpected result parts: %+v", res.Parts)
		}
		mu.Lock()
		got := append([]time.Duration(nil), budgets...)
		mu.Unlock()
		if len(got) < 3 {
			t.Fatalf("expected primary + hedge + failover attempts (>=3), got %d (%v)", len(got), got)
		}
		for i, b := range got {
			if b < plannerShellLongStepTimeout-3*time.Second {
				t.Fatalf("attempt %d deadline budget = %s, want >= %s", i, b, plannerShellLongStepTimeout-3*time.Second)
			}
		}
	})

	t.Run("flash_lite_to_helium_failover_on_long_horizon_gets_45s_and_neon_to_helium_gets_30s", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name            string
			primaryModel    string
			primaryTimeout  time.Duration
			baseStepTimeout time.Duration
			wantMin         time.Duration
			wantMax         time.Duration
		}{
			{
				name:            "flash_lite_to_helium_shell_45s",
				primaryModel:    FlashLiteMiddleModel,
				primaryTimeout:  plannerFlashLiteStepTimeout,
				baseStepTimeout: plannerShellLongStepTimeout,
				wantMin:         plannerShellLongStepTimeout - 3*time.Second,
				wantMax:         plannerShellLongStepTimeout + time.Second,
			},
			{
				name:            "neon_to_helium_30s_not_120s",
				primaryModel:    "gemini-4-neon",
				primaryTimeout:  plannerNeonLowStepTimeout,
				baseStepTimeout: plannerLongStepTimeout,
				wantMin:         plannerLongStepTimeout - 3*time.Second,
				wantMax:         plannerLongStepTimeout + time.Second,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				r := NewPlanner(Config{})
				r.ttftTimeout = 5 * time.Second
				var heliumBudget time.Duration
				r.generateStreamLaneFn = func(ctx context.Context, _ int, model string, _ []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
					if model == DefaultComplexModel {
						if dl, ok := ctx.Deadline(); ok {
							heliumBudget = time.Until(dl)
						}
						return func(yield func(*genai.GenerateContentResponse, error) bool) {
							yield(&genai.GenerateContentResponse{
								Candidates: []*genai.Candidate{{
									Content: &genai.Content{
										Role:  genai.RoleModel,
										Parts: []*genai.Part{genai.NewPartFromText("Helium ok")},
									},
								}},
							}, nil)
						}
					}
					return func(yield func(*genai.GenerateContentResponse, error) bool) {
						yield(nil, errors.New("Error 503: unavailable"))
					}
				}
				cfg := &genai.GenerateContentConfig{
					ThinkingConfig: &genai.ThinkingConfig{ThinkingLevel: genai.ThinkingLevelLow},
				}
				res, err := r.streamModelWithFallback(
					context.Background(),
					tc.primaryModel,
					[]*genai.Content{{Role: genai.RoleUser, Parts: []*genai.Part{genai.NewPartFromText("hi")}}},
					cfg,
					tc.primaryTimeout,
					time.Now().Add(10*time.Minute),
					false,
					false,
					false,
					false,
					false,
					1,
					plannerDualFireOpts{BaseStepTimeout: tc.baseStepTimeout},
					nil,
					nil,
					nil,
				)
				if err != nil {
					t.Fatalf("streamModelWithFallback: %v", err)
				}
				if res.Model != DefaultComplexModel {
					t.Fatalf("res.Model = %q, want %q", res.Model, DefaultComplexModel)
				}
				if heliumBudget < tc.wantMin || heliumBudget > tc.wantMax {
					t.Fatalf("helium failover budget = %s, want in [%s, %s]", heliumBudget, tc.wantMin, tc.wantMax)
				}
			})
		}
	})
}

func TestLongToolExecutionOutlivingAttemptCtxCompletesCleanly(t *testing.T) {
	t.Parallel()

	t.Run("runOneOnLane_step0_high_thinking_tool_outlives_attemptCtx", func(t *testing.T) {
		t.Parallel()
		r := NewPlanner(Config{})
		r.generateStreamLaneFn = func(_ context.Context, _ int, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
			return func(yield func(*genai.GenerateContentResponse, error) bool) {
				yield(&genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						FinishReason: genai.FinishReasonStop,
						Content: &genai.Content{
							Role: genai.RoleModel,
							Parts: []*genai.Part{genai.NewPartFromFunctionCall("run_js", map[string]any{
								"code": `await runShell("sleep 1");`,
							})},
						},
					}},
				}, nil)
			}
		}

		var toolRan atomic.Bool
		highCfg := &genai.GenerateContentConfig{
			ThinkingConfig: &genai.ThinkingConfig{ThinkingLevel: genai.ThinkingLevelHigh},
		}
		res, err := r.streamModelWithFallback(
			context.Background(),
			DefaultComplexModel,
			[]*genai.Content{{Role: genai.RoleUser, Parts: []*genai.Part{genai.NewPartFromText("long shell")}}},
			highCfg,
			40*time.Millisecond, // attemptCtx expires while onPart is executing
			time.Now().Add(5*time.Second),
			true,
			true,
			true,
			false,
			false,
			0,
			plannerDualFireOpts{DisableFlashLiteHedge: true},
			func(p *genai.Part) bool {
				if p != nil && p.FunctionCall != nil {
					time.Sleep(90 * time.Millisecond)
					toolRan.Store(true)
				}
				return true
			},
			func() bool { return !toolRan.Load() },
			nil,
		)
		if err != nil {
			t.Fatalf("runOneOnLane returned err=%v after clean STOP with long onPart, want nil", err)
		}
		if !toolRan.Load() {
			t.Fatal("expected onPart tool execution to run")
		}
		if len(res.Parts) != 1 || res.FinishReason != genai.FinishReasonStop {
			t.Fatalf("unexpected res: parts=%d finishReason=%q", len(res.Parts), res.FinishReason)
		}
	})

	t.Run("launchRacer_tool_outlives_rCtx_with_clean_finish", func(t *testing.T) {
		t.Parallel()
		r := NewPlanner(Config{})
		r.ttftTimeout = 5 * time.Second
		r.generateStreamLaneFn = func(_ context.Context, _ int, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
			return func(yield func(*genai.GenerateContentResponse, error) bool) {
				yield(&genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role: genai.RoleModel,
							Parts: []*genai.Part{genai.NewPartFromFunctionCall("run_js", map[string]any{
								"code": `await runShell("echo ok");`,
							})},
						},
					}},
				}, nil)
				// Trailing finish chunk arrives after rCtx has expired while onPart ran.
				time.Sleep(60 * time.Millisecond)
				yield(&genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						FinishReason: genai.FinishReasonStop,
					}},
				}, nil)
			}
		}

		lowCfg := &genai.GenerateContentConfig{
			ThinkingConfig: &genai.ThinkingConfig{ThinkingLevel: genai.ThinkingLevelLow},
		}
		res, err := r.streamModelWithFallback(
			context.Background(),
			DefaultComplexModel,
			[]*genai.Content{{Role: genai.RoleUser, Parts: []*genai.Part{genai.NewPartFromText("long shell")}}},
			lowCfg,
			40*time.Millisecond,
			time.Now().Add(5*time.Second),
			false,
			false,
			false,
			false,
			false,
			1,
			plannerDualFireOpts{},
			func(p *genai.Part) bool {
				if p != nil && p.FunctionCall != nil {
					time.Sleep(90 * time.Millisecond)
				}
				return true
			},
			nil,
			nil,
		)
		if err != nil {
			t.Fatalf("launchRacer returned err=%v after clean STOP with long onPart, want nil", err)
		}
		if len(res.Parts) != 1 {
			t.Fatalf("expected 1 part, got %d", len(res.Parts))
		}
	})
}

func TestStep0HighThinkingLongShellOutlivingAttemptCtxHasZeroRecoveries(t *testing.T) {
	t.Setenv("ADK_COMPUTER_USE_HELIUM_STEP_TIMEOUT_MS", "45")
	mb := NewFrameMailbox()
	_, _ = mb.Update(1, 320, 200, makeTestPatternJPEG(t, 160, 100, 1))
	bridge := &delayedRunShellBridge{
		fakeRunShellBridge: fakeRunShellBridge{
			ack: actions.ActionAck{OK: true, ExitCode: 0, Stdout: "done\n"},
		},
		delay: 90 * time.Millisecond,
	}
	exec := actions.NewExecutor(actions.Config{
		Bridge:       bridge,
		Safety:       safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
		DedupeWindow: time.Nanosecond,
	})
	r := NewPlanner(Config{
		Mailbox:        mb,
		HostBridge:     bridge,
		Executor:       exec,
		SessionContext: NewSessionContext(),
	})
	r.skipSettleDelayInTest = true
	r.supervisorFn = func(_ context.Context, _, _ string, _ []byte, _ string) (string, error) {
		return "COMPLETE", nil
	}
	var stepCall atomic.Int32
	r.generateStreamLaneFn = func(_ context.Context, _ int, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
		n := stepCall.Add(1)
		return func(yield func(*genai.GenerateContentResponse, error) bool) {
			if n == 1 {
				yield(&genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						FinishReason: genai.FinishReasonStop,
						Content: &genai.Content{
							Role: genai.RoleModel,
							Parts: []*genai.Part{genai.NewPartFromFunctionCall("run_js", map[string]any{
								"code": `await runShell("echo long"); return "ok";`,
							})},
						},
					}},
				}, nil)
				return
			}
			yield(&genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					FinishReason: genai.FinishReasonStop,
					Content: &genai.Content{
						Role:  genai.RoleModel,
						Parts: []*genai.Part{genai.NewPartFromText("All done.")},
					},
				}},
			}, nil)
		}
	}

	// DeepScore >= 0.90 forces HIGH thinking on Step 0 -> runOneOnLane.
	res, err := r.RunTurnWithOptions(context.Background(), "Run long shell build", TurnOptions{
		DeepReasoning:    true,
		DeepScore:        0.95,
		EnableRunShell:   true,
		StartComplex:     true,
		SkipDecisionGate: true,
	})
	if err != nil {
		t.Fatalf("RunTurnWithOptions: %v", err)
	}
	if res.StepRecoveries != 0 {
		t.Fatalf("StepRecoveries = %d, want 0 (long onPart must not trigger recovery)", res.StepRecoveries)
	}
	if !res.CompletedNormally {
		t.Fatalf("expected CompletedNormally=true, got %+v", res)
	}
}

type delayedRunShellBridge struct {
	fakeRunShellBridge
	delay time.Duration
}

func (b *delayedRunShellBridge) SendAction(ctx context.Context, cmd protocol.ActionCommand) (actions.ActionAck, error) {
	if cmd.Kind == "run_shell" && b.delay > 0 {
		time.Sleep(b.delay)
	}
	return b.fakeRunShellBridge.SendAction(ctx, cmd)
}

func TestEmptyModelStreamCapturesFinishReasonAndNeverMasksContextDeadline(t *testing.T) {
	t.Parallel()

	t.Run("shouldFailoverPlanner_allows_cross_model_while_deterministic_helper_classifies", func(t *testing.T) {
		t.Parallel()
		if !shouldFailoverPlanner(errEmptyModelStream) {
			t.Fatal("bare errEmptyModelStream should failover")
		}
		if !shouldFailoverPlanner(wrapEmptyModelStreamError(genai.FinishReasonMalformedFunctionCall)) {
			t.Fatal("MALFORMED_FUNCTION_CALL should allow failover")
		}
		if isDeterministicEmptyStreamReason(wrapEmptyModelStreamError(genai.FinishReasonMalformedFunctionCall)) {
			t.Fatal("MALFORMED_FUNCTION_CALL must not be treated as deterministic")
		}
		for _, fr := range []genai.FinishReason{
			genai.FinishReasonMaxTokens,
			genai.FinishReasonSafety,
			genai.FinishReasonRecitation,
			genai.FinishReasonProhibitedContent,
			genai.FinishReasonBlocklist,
			genai.FinishReasonSPII,
		} {
			err := wrapEmptyModelStreamError(fr)
			if !errors.Is(err, errEmptyModelStream) {
				t.Fatalf("wrapEmptyModelStreamError(%s) must wrap errEmptyModelStream", fr)
			}
			if !shouldFailoverPlanner(err) {
				t.Fatalf("shouldFailoverPlanner(%s) = false, want true (cross-model failover must stay enabled)", fr)
			}
			if !isDeterministicEmptyStreamReason(err) {
				t.Fatalf("isDeterministicEmptyStreamReason(%s) = false, want true", fr)
			}
		}
	})

	t.Run("launchRacer_captures_MAX_TOKENS_with_nil_content_and_skips_same_model_failover", func(t *testing.T) {
		t.Parallel()
		r := NewPlanner(Config{})
		var calls atomic.Int32
		r.generateStreamLaneFn = func(_ context.Context, _ int, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
			calls.Add(1)
			return func(yield func(*genai.GenerateContentResponse, error) bool) {
				yield(&genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content:      nil,
						FinishReason: genai.FinishReasonMaxTokens,
					}},
				}, nil)
			}
		}
		res, err := r.streamModelWithFallback(
			context.Background(),
			DefaultComplexModel,
			[]*genai.Content{{Role: genai.RoleUser, Parts: []*genai.Part{genai.NewPartFromText("hi")}}},
			buildPlannerStep1StaticConfig(DefaultComplexModel, true, false, true, false, false, false),
			5*time.Second,
			time.Now().Add(time.Minute),
			false,
			true,
			false,
			false,
			false,
			0,
			plannerDualFireOpts{},
			nil,
			nil,
			nil,
		)
		if !errors.Is(err, errEmptyModelStream) {
			t.Fatalf("err = %v, want errEmptyModelStream", err)
		}
		if !strings.Contains(err.Error(), "MAX_TOKENS") {
			t.Fatalf("err = %q, want finish_reason=MAX_TOKENS", err.Error())
		}
		if res.FinishReason != genai.FinishReasonMaxTokens {
			t.Fatalf("res.FinishReason = %q, want MAX_TOKENS", res.FinishReason)
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("stream calls = %d, want 1 (skip redundant same-model retry on MAX_TOKENS)", got)
		}
	})

	t.Run("flash_lite_MAX_TOKENS_fails_over_to_healthy_helium_and_succeeds", func(t *testing.T) {
		t.Parallel()
		r := NewPlanner(Config{})
		r.ttftTimeout = 5 * time.Second
		var (
			mu     sync.Mutex
			models []string
		)
		r.generateStreamLaneFn = func(_ context.Context, _ int, model string, _ []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
			mu.Lock()
			models = append(models, model)
			mu.Unlock()
			return func(yield func(*genai.GenerateContentResponse, error) bool) {
				if model == FlashLiteMiddleModel {
					yield(&genai.GenerateContentResponse{
						Candidates: []*genai.Candidate{{
							Content:      nil,
							FinishReason: genai.FinishReasonMaxTokens,
						}},
					}, nil)
					return
				}
				yield(&genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						FinishReason: genai.FinishReasonStop,
						Content: &genai.Content{
							Role:  genai.RoleModel,
							Parts: []*genai.Part{genai.NewPartFromText("Helium rescued.")},
						},
					}},
				}, nil)
			}
		}
		res, err := r.streamModelWithFallback(
			context.Background(),
			FlashLiteMiddleModel,
			[]*genai.Content{{Role: genai.RoleUser, Parts: []*genai.Part{genai.NewPartFromText("hi")}}},
			&genai.GenerateContentConfig{ThinkingConfig: &genai.ThinkingConfig{ThinkingLevel: genai.ThinkingLevelMinimal}},
			plannerFlashLiteStepTimeout,
			time.Now().Add(time.Minute),
			false,
			false,
			false,
			false,
			false,
			1,
			plannerDualFireOpts{BaseStepTimeout: plannerLongStepTimeout},
			nil,
			nil,
			nil,
		)
		if err != nil {
			t.Fatalf("expected cross-model failover Flash-Lite->Helium to succeed, got err=%v", err)
		}
		if res.Model != DefaultComplexModel || len(res.Parts) == 0 || res.Parts[0].Text != "Helium rescued." {
			t.Fatalf("unexpected failover result: %+v", res)
		}
		mu.Lock()
		gotModels := append([]string(nil), models...)
		mu.Unlock()
		if len(gotModels) != 2 || gotModels[0] != FlashLiteMiddleModel || gotModels[1] != DefaultComplexModel {
			t.Fatalf("models = %v, want [%s %s]", gotModels, FlashLiteMiddleModel, DefaultComplexModel)
		}
	})

	t.Run("primary_MAX_TOKENS_cancels_same_model_hedge_immediately_and_prefers_finish_reason", func(t *testing.T) {
		t.Parallel()
		r := NewPlanner(Config{})
		r.ttftTimeout = 30 * time.Millisecond

		var (
			attempts       atomic.Int32
			hedgeCancelled atomic.Bool
		)
		r.generateStreamLaneFn = func(ctx context.Context, _ int, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
			n := attempts.Add(1)
			return func(yield func(*genai.GenerateContentResponse, error) bool) {
				if n == 1 {
					// Wait long enough for same-model hedge to launch, then fail with MAX_TOKENS.
					time.Sleep(60 * time.Millisecond)
					yield(&genai.GenerateContentResponse{
						Candidates: []*genai.Candidate{{
							Content:      nil,
							FinishReason: genai.FinishReasonMaxTokens,
						}},
					}, nil)
					return
				}
				// Same-model hedge stalls until cancelled; must be cancelled promptly (not wait 5s).
				<-ctx.Done()
				if errors.Is(ctx.Err(), context.Canceled) {
					hedgeCancelled.Store(true)
				}
			}
		}

		start := time.Now()
		res, err := r.streamModelWithFallback(
			context.Background(),
			DefaultComplexModel,
			[]*genai.Content{{Role: genai.RoleUser, Parts: []*genai.Part{genai.NewPartFromText("hi")}}},
			&genai.GenerateContentConfig{ThinkingConfig: &genai.ThinkingConfig{ThinkingLevel: genai.ThinkingLevelLow}},
			5*time.Second,
			time.Now().Add(time.Minute),
			false,
			false,
			false,
			false,
			false,
			1,
			plannerDualFireOpts{},
			nil,
			nil,
			nil,
		)
		elapsed := time.Since(start)
		if elapsed > time.Second {
			t.Fatalf("primary MAX_TOKENS waited %s for same-model hedge instead of cancelling immediately", elapsed)
		}
		if !hedgeCancelled.Load() {
			t.Fatal("expected stalled same-model hedge to be cancelled immediately")
		}
		if !errors.Is(err, errEmptyModelStream) || res.FinishReason != genai.FinishReasonMaxTokens {
			t.Fatalf("got err=%v finishReason=%q, want errEmptyModelStream(MAX_TOKENS)", err, res.FinishReason)
		}
	})

	t.Run("same_model_hedge_MAX_TOKENS_cancels_stalled_primary_immediately", func(t *testing.T) {
		t.Parallel()
		r := NewPlanner(Config{})
		r.ttftTimeout = 25 * time.Millisecond

		var (
			attempts         atomic.Int32
			primaryCancelled atomic.Bool
		)
		r.generateStreamLaneFn = func(ctx context.Context, _ int, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
			n := attempts.Add(1)
			return func(yield func(*genai.GenerateContentResponse, error) bool) {
				if n == 1 {
					// Primary stalls until cancelled; hedge's deterministic MAX_TOKENS must cancel it promptly.
					<-ctx.Done()
					if errors.Is(ctx.Err(), context.Canceled) {
						primaryCancelled.Store(true)
					}
					return
				}
				// Same-model hedge fails immediately with MAX_TOKENS.
				yield(&genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content:      nil,
						FinishReason: genai.FinishReasonMaxTokens,
					}},
				}, nil)
			}
		}

		start := time.Now()
		res, err := r.streamModelWithFallback(
			context.Background(),
			DefaultComplexModel,
			[]*genai.Content{{Role: genai.RoleUser, Parts: []*genai.Part{genai.NewPartFromText("hi")}}},
			&genai.GenerateContentConfig{ThinkingConfig: &genai.ThinkingConfig{ThinkingLevel: genai.ThinkingLevelLow}},
			5*time.Second,
			time.Now().Add(time.Minute),
			false,
			false,
			false,
			false,
			false,
			1,
			plannerDualFireOpts{},
			nil,
			nil,
			nil,
		)
		elapsed := time.Since(start)
		if elapsed > time.Second {
			t.Fatalf("hedge MAX_TOKENS waited %s for stalled primary instead of cancelling immediately", elapsed)
		}
		if !primaryCancelled.Load() {
			t.Fatal("expected stalled primary to be cancelled immediately when same-model hedge returned MAX_TOKENS")
		}
		if !errors.Is(err, errEmptyModelStream) || res.FinishReason != genai.FinishReasonMaxTokens {
			t.Fatalf("got err=%v finishReason=%q, want errEmptyModelStream(MAX_TOKENS)", err, res.FinishReason)
		}
	})

	t.Run("bestError_ranks_auth_above_deterministic_empty_above_other_finish_above_deadline", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name       string
			primaryErr error
			primaryFR  genai.FinishReason
			hedgeErr   error
			hedgeFR    genai.FinishReason
			wantSubstr string
			wantFR     genai.FinishReason
		}{
			{
				name:       "auth_beats_MAX_TOKENS",
				primaryErr: errors.New("Error 403 PERMISSION_DENIED: invalid key"),
				hedgeFR:    genai.FinishReasonMaxTokens,
				wantSubstr: "403",
			},
			{
				name:       "deterministic_SAFETY_beats_MALFORMED_FUNCTION_CALL",
				primaryFR:  genai.FinishReasonSafety,
				hedgeFR:    genai.FinishReasonMalformedFunctionCall,
				wantSubstr: "SAFETY",
				wantFR:     genai.FinishReasonSafety,
			},
			{
				name:       "MALFORMED_FUNCTION_CALL_beats_DeadlineExceeded",
				primaryFR:  genai.FinishReasonMalformedFunctionCall,
				hedgeErr:   context.DeadlineExceeded,
				wantSubstr: "MALFORMED_FUNCTION_CALL",
				wantFR:     genai.FinishReasonMalformedFunctionCall,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				r := NewPlanner(Config{})
				r.ttftTimeout = 20 * time.Millisecond
				r.generateStreamLaneFn = func(_ context.Context, _ int, model string, _ []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
					return func(yield func(*genai.GenerateContentResponse, error) bool) {
						if model == FlashLiteMiddleModel {
							time.Sleep(45 * time.Millisecond)
							if tc.primaryErr != nil {
								yield(nil, tc.primaryErr)
								return
							}
							yield(&genai.GenerateContentResponse{
								Candidates: []*genai.Candidate{{Content: nil, FinishReason: tc.primaryFR}},
							}, nil)
							return
						}
						time.Sleep(60 * time.Millisecond)
						if tc.hedgeErr != nil {
							yield(nil, tc.hedgeErr)
							return
						}
						yield(&genai.GenerateContentResponse{
							Candidates: []*genai.Candidate{{Content: nil, FinishReason: tc.hedgeFR}},
						}, nil)
					}
				}
				res, err := r.streamModelWithFallback(
					context.Background(),
					FlashLiteMiddleModel,
					[]*genai.Content{{Role: genai.RoleUser, Parts: []*genai.Part{genai.NewPartFromText("hi")}}},
					&genai.GenerateContentConfig{ThinkingConfig: &genai.ThinkingConfig{ThinkingLevel: genai.ThinkingLevelMinimal}},
					2*time.Second,
					time.Now().Add(time.Minute),
					false,
					false,
					false,
					false,
					false,
					1,
					plannerDualFireOpts{BaseStepTimeout: 2 * time.Second},
					nil,
					nil,
					nil,
				)
				if err == nil || !strings.Contains(err.Error(), tc.wantSubstr) {
					t.Fatalf("got err=%v, want substring %q", err, tc.wantSubstr)
				}
				if tc.wantFR != "" && res.FinishReason != tc.wantFR {
					t.Fatalf("res.FinishReason = %q, want %q", res.FinishReason, tc.wantFR)
				}
			})
		}
	})

	t.Run("bestError_prefers_empty_stream_finish_reason_over_stalled_cross_model_hedge_deadline", func(t *testing.T) {
		t.Parallel()
		r := NewPlanner(Config{})
		r.ttftTimeout = 20 * time.Millisecond
		var attempts atomic.Int32
		r.generateStreamLaneFn = func(ctx context.Context, _ int, model string, _ []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
			attempts.Add(1)
			return func(yield func(*genai.GenerateContentResponse, error) bool) {
				if model == FlashLiteMiddleModel {
					time.Sleep(45 * time.Millisecond)
					yield(&genai.GenerateContentResponse{
						Candidates: []*genai.Candidate{{
							Content:      nil,
							FinishReason: genai.FinishReasonSafety,
						}},
					}, nil)
					return
				}
				// Cross-model Helium hedge fails with context.DeadlineExceeded.
				time.Sleep(65 * time.Millisecond)
				yield(nil, context.DeadlineExceeded)
			}
		}

		res, err := r.streamModelWithFallback(
			context.Background(),
			FlashLiteMiddleModel,
			[]*genai.Content{{Role: genai.RoleUser, Parts: []*genai.Part{genai.NewPartFromText("hi")}}},
			&genai.GenerateContentConfig{ThinkingConfig: &genai.ThinkingConfig{ThinkingLevel: genai.ThinkingLevelMinimal}},
			2*time.Second,
			time.Now().Add(time.Minute),
			false,
			false,
			false,
			false,
			false,
			1,
			plannerDualFireOpts{BaseStepTimeout: 2 * time.Second},
			nil,
			nil,
			nil,
		)
		if !errors.Is(err, errEmptyModelStream) || finishReasonFromEmptyStreamErr(err) != genai.FinishReasonSafety {
			t.Fatalf("bestError returned err=%v, want emptyModelStreamError(SAFETY) over sibling DeadlineExceeded", err)
		}
		if res.FinishReason != genai.FinishReasonSafety {
			t.Fatalf("res.FinishReason = %q, want SAFETY", res.FinishReason)
		}
	})

	t.Run("runOneOnLane_captures_MALFORMED_FUNCTION_CALL_with_nil_content", func(t *testing.T) {
		t.Parallel()
		r := NewPlanner(Config{})
		r.generateStreamLaneFn = func(_ context.Context, _ int, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
			return func(yield func(*genai.GenerateContentResponse, error) bool) {
				yield(&genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content:      nil,
						FinishReason: genai.FinishReasonMalformedFunctionCall,
					}},
				}, nil)
			}
		}
		res, err := r.streamModelWithFallback(
			context.Background(),
			DefaultComplexModel,
			[]*genai.Content{{Role: genai.RoleUser, Parts: []*genai.Part{genai.NewPartFromText("hi")}}},
			buildPlannerStep1StaticConfig(DefaultComplexModel, true, false, true, false, false, false),
			5*time.Second,
			time.Now().Add(time.Minute),
			false,
			true,
			false,
			false,
			false,
			0,
			plannerDualFireOpts{SingleLaneNo429: true},
			nil,
			nil,
			nil,
		)
		if !errors.Is(err, errEmptyModelStream) {
			t.Fatalf("err = %v, want errEmptyModelStream", err)
		}
		if !strings.Contains(err.Error(), "MALFORMED_FUNCTION_CALL") {
			t.Fatalf("err = %q, want finish_reason=MALFORMED_FUNCTION_CALL", err.Error())
		}
		if res.FinishReason != genai.FinishReasonMalformedFunctionCall {
			t.Fatalf("res.FinishReason = %q, want MALFORMED_FUNCTION_CALL", res.FinishReason)
		}
	})

	t.Run("deadline_exceeded_with_clean_seq_exit_is_not_masked_as_empty_stream", func(t *testing.T) {
		t.Parallel()
		for _, singleLane := range []bool{false, true} {
			name := "launchRacer"
			if singleLane {
				name = "runOneOnLane"
			}
			t.Run(name, func(t *testing.T) {
				r := NewPlanner(Config{})
				r.ttftTimeout = 5 * time.Second
				r.generateStreamLaneFn = func(ctx context.Context, _ int, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
					return func(_ func(*genai.GenerateContentResponse, error) bool) {
						<-ctx.Done()
					}
				}
				_, err := r.streamModelWithFallback(
					context.Background(),
					DefaultComplexModel,
					[]*genai.Content{{Role: genai.RoleUser, Parts: []*genai.Part{genai.NewPartFromText("hi")}}},
					buildPlannerStep1StaticConfig(DefaultComplexModel, false, false, true, false, false, false),
					40*time.Millisecond,
					time.Now().Add(120*time.Millisecond),
					false,
					true,
					false,
					false,
					false,
					0,
					plannerDualFireOpts{SingleLaneNo429: singleLane},
					nil,
					func() bool { return false },
					nil,
				)
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("err = %v, want context.DeadlineExceeded (must not be masked as errEmptyModelStream)", err)
				}
				if errors.Is(err, errEmptyModelStream) {
					t.Fatalf("err = %v must NOT wrap errEmptyModelStream on deadline timeout", err)
				}
			})
		}
	})
}

func TestHandleEmptyPartsStepNudgesPreservesKVPrefixAndRecoversOrReturnsError(t *testing.T) {
	t.Parallel()

	newShellPlanner := func(t *testing.T, onTranscript func(role, text string, final bool)) *Planner {
		t.Helper()
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 320, 200, makeTestPatternJPEG(t, 160, 100, 1))
		bridge := &fakeRunShellBridge{ack: actions.ActionAck{OK: true, ExitCode: 0, Stdout: "ok\n"}}
		exec := actions.NewExecutor(actions.Config{
			Bridge:       bridge,
			Safety:       safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
			DedupeWindow: time.Nanosecond,
		})
		r := NewPlanner(Config{
			Mailbox:        mb,
			HostBridge:     bridge,
			Executor:       exec,
			SessionContext: NewSessionContext(),
			OnTranscript:   onTranscript,
		})
		r.skipSettleDelayInTest = true
		r.supervisorFn = func(_ context.Context, _, _ string, _ []byte, _ string) (string, error) {
			return "COMPLETE", nil
		}
		return r
	}

	t.Run("recovers_after_two_MAX_TOKENS_empty_steps_preserving_wire_kv_prefix_and_replacing_retry_note", func(t *testing.T) {
		t.Parallel()
		r := newShellPlanner(t, nil)
		var (
			stepCall          atomic.Int32
			step2RawPrefix    []byte
			step2NormAStudio  []byte
			step2NormVertexCU []byte
			sawNudge1         bool
			sawNudge2Replaced bool
			saw45sBudget      bool
		)
		r.generateStreamLaneFn = func(ctx context.Context, _ int, _ string, contents []*genai.Content, cfg *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
			assertNoAdjacentRoleUser(t, contents)
			if cfg.MaxOutputTokens != plannerDefaultMaxOutputTokens {
				t.Errorf("MaxOutputTokens = %d, want %d", cfg.MaxOutputTokens, plannerDefaultMaxOutputTokens)
			}
			if dl, ok := ctx.Deadline(); ok && time.Until(dl) >= plannerShellLongStepTimeout-5*time.Second {
				saw45sBudget = true
			}
			n := stepCall.Add(1)
			normAI := normalizeContentsForHeliumWithCU(cloneContentsForLane(contents), false)
			normVertex := normalizeContentsForHeliumWithCU(cloneContentsForLane(contents), true)
			if n == 2 {
				step2RawPrefix, _ = json.Marshal(contents[:len(contents)-1])
				step2NormAStudio, _ = json.Marshal(normAI[:len(normAI)-1])
				step2NormVertexCU, _ = json.Marshal(normVertex[:len(normVertex)-1])
			}
			if n >= 3 {
				rawPrefix, _ := json.Marshal(contents[:len(contents)-1])
				if !bytes.Equal(rawPrefix, step2RawPrefix) {
					t.Errorf("raw KV prefix mutated between step 2 and step %d", n)
				}
				gotNormAI, _ := json.Marshal(normAI[:len(normAI)-1])
				if !bytes.Equal(gotNormAI, step2NormAStudio) {
					t.Errorf("AI Studio normalized wire KV prefix mutated between step 2 and step %d", n)
				}
				gotNormVertex, _ := json.Marshal(normVertex[:len(normVertex)-1])
				if !bytes.Equal(gotNormVertex, step2NormVertexCU) {
					t.Errorf("Vertex normalized wire KV prefix mutated between step 2 and step %d", n)
				}
				// Retry note must land ONLY on the tail turn, never on earlier turns.
				if bytes.Contains(gotNormVertex, []byte("[RETRY:")) {
					t.Errorf("retry note leaked into earlier normalized turns on call %d", n)
				}
				last := contents[len(contents)-1]
				if last.Role != genai.RoleUser {
					t.Errorf("expected trailing RoleUser on retry, got %q", last.Role)
				}
				var tailTexts []string
				for _, p := range last.Parts {
					if p != nil && p.Text != "" {
						tailTexts = append(tailTexts, p.Text)
					}
				}
				joined := strings.Join(tailTexts, "\n")
				normTail, _ := json.Marshal(normVertex[len(normVertex)-1])
				if !bytes.Contains(normTail, []byte("[RETRY:")) {
					t.Errorf("expected retry note on normalized tail turn on call %d", n)
				}
				if n == 3 && strings.Count(joined, "[RETRY:") == 1 &&
					strings.Contains(joined, "output token limit") && strings.Contains(joined, "shorter run_js") {
					sawNudge1 = true
				}
				if n == 4 && strings.Count(joined, "[RETRY:") == 1 &&
					strings.Contains(joined, "output token limit") {
					sawNudge2Replaced = true
				}
			}
			return func(yield func(*genai.GenerateContentResponse, error) bool) {
				switch n {
				case 1:
					yield(&genai.GenerateContentResponse{
						Candidates: []*genai.Candidate{{
							Content: &genai.Content{
								Role: genai.RoleModel,
								Parts: []*genai.Part{genai.NewPartFromFunctionCall("run_js", map[string]any{
									"code": `await runShell("echo hello"); return "step1";`,
								})},
							},
						}},
					}, nil)
				case 2, 3:
					yield(&genai.GenerateContentResponse{
						Candidates: []*genai.Candidate{{
							Content:      nil,
							FinishReason: genai.FinishReasonMaxTokens,
						}},
					}, nil)
				default:
					yield(&genai.GenerateContentResponse{
						Candidates: []*genai.Candidate{{
							Content: &genai.Content{
								Role:  genai.RoleModel,
								Parts: []*genai.Part{genai.NewPartFromText("Finished in smaller steps.")},
							},
						}},
					}, nil)
				}
			}
		}

		res, err := r.RunTurnWithOptions(context.Background(), "Build the report", TurnOptions{
			DeepReasoning:    true,
			EnableRunShell:   true,
			StartComplex:     true,
			SkipDecisionGate: true,
		})
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if !res.CompletedNormally || res.Text != "Finished in smaller steps." {
			t.Fatalf("unexpected TurnResult: %+v", res)
		}
		if !sawNudge1 || !sawNudge2Replaced {
			t.Fatalf("expected replaced single retry nudges (sawNudge1=%v sawNudge2Replaced=%v)", sawNudge1, sawNudge2Replaced)
		}
		if !saw45sBudget {
			t.Fatal("expected shell long-horizon Helium turn to get >=45s step timeout")
		}
	})

	t.Run("exhausted_MAX_TOKENS_returns_error_exit_path_and_no_duplicate_hiccup_transcript", func(t *testing.T) {
		t.Parallel()
		var (
			mu          sync.Mutex
			transcripts []string
		)
		r := newShellPlanner(t, func(_, text string, _ bool) {
			mu.Lock()
			transcripts = append(transcripts, text)
			mu.Unlock()
		})
		var stepCall atomic.Int32
		r.generateStreamLaneFn = func(_ context.Context, _ int, _ string, contents []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
			assertNoAdjacentRoleUser(t, contents)
			n := stepCall.Add(1)
			return func(yield func(*genai.GenerateContentResponse, error) bool) {
				if n == 1 {
					yield(&genai.GenerateContentResponse{
						Candidates: []*genai.Candidate{{
							Content: &genai.Content{
								Role: genai.RoleModel,
								Parts: []*genai.Part{genai.NewPartFromFunctionCall("run_js", map[string]any{
									"code": `await runShell("echo hello"); return "step1";`,
								})},
							},
						}},
					}, nil)
					return
				}
				yield(&genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content:      nil,
						FinishReason: genai.FinishReasonMaxTokens,
					}},
				}, nil)
			}
		}

		res, err := r.RunTurnWithOptions(context.Background(), "Build the report", TurnOptions{
			DeepReasoning:    true,
			EnableRunShell:   true,
			StartComplex:     true,
			SkipDecisionGate: true,
		})
		if !errors.Is(err, errEmptyModelStream) {
			t.Fatalf("err = %v, want errEmptyModelStream after exhausted MAX_TOKENS retries", err)
		}
		if !strings.Contains(err.Error(), "MAX_TOKENS") {
			t.Fatalf("err = %q, want MAX_TOKENS in error", err.Error())
		}
		if res.CompletedNormally || res.ExitPath != "empty_retry_error" || res.Text == "Done." {
			t.Fatalf("want CompletedNormally=false ExitPath=empty_retry_error, got %+v", res)
		}
		if got := stepCall.Load(); got != 4 {
			t.Fatalf("step calls = %d, want 4 (1 tool step + 1 initial MAX_TOKENS + 2 retries)", got)
		}
		mu.Lock()
		gotTr := append([]string(nil), transcripts...)
		mu.Unlock()
		for _, tr := range gotTr {
			if strings.Contains(tr, "temporary hiccup") {
				t.Fatalf("Planner must not emit duplicate hiccup notice on empty_retry_error (turn_run handles it): %v", gotTr)
			}
		}
	})

	t.Run("non_stop_finish_reasons_are_hard_failures", func(t *testing.T) {
		t.Parallel()
		for _, fr := range []genai.FinishReason{
			genai.FinishReasonOther,
			genai.FinishReasonProhibitedContent,
			genai.FinishReasonUnexpectedToolCall,
		} {
			t.Run(string(fr), func(t *testing.T) {
				t.Parallel()
				r := newShellPlanner(t, nil)
				var stepCall atomic.Int32
				r.generateStreamLaneFn = func(_ context.Context, _ int, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
					n := stepCall.Add(1)
					return func(yield func(*genai.GenerateContentResponse, error) bool) {
						if n == 1 {
							yield(&genai.GenerateContentResponse{
								Candidates: []*genai.Candidate{{
									Content: &genai.Content{
										Role: genai.RoleModel,
										Parts: []*genai.Part{genai.NewPartFromFunctionCall("run_js", map[string]any{
											"code": `await runShell("echo hello"); return "step1";`,
										})},
									},
								}},
							}, nil)
							return
						}
						yield(&genai.GenerateContentResponse{
							Candidates: []*genai.Candidate{{
								FinishReason: fr,
								Content: &genai.Content{
									Role:  genai.RoleModel,
									Parts: []*genai.Part{{Text: "thinking...", Thought: true}},
								},
							}},
						}, nil)
					}
				}
				res, err := r.RunTurnWithOptions(context.Background(), "Build the report", TurnOptions{
					DeepReasoning:    true,
					EnableRunShell:   true,
					StartComplex:     true,
					SkipDecisionGate: true,
				})
				if !errors.Is(err, errEmptyModelStream) {
					t.Fatalf("fr=%s: err=%v, want errEmptyModelStream", fr, err)
				}
				if res.CompletedNormally || res.ExitPath != "empty_retry_error" {
					t.Fatalf("fr=%s: res=%+v, want CompletedNormally=false ExitPath=empty_retry_error", fr, res)
				}
			})
		}
	})

	t.Run("STOP_finish_reason_after_tool_calls_with_no_open_plan_soft_completes", func(t *testing.T) {
		t.Parallel()
		r := newShellPlanner(t, nil)
		var stepCall atomic.Int32
		r.generateStreamLaneFn = func(_ context.Context, _ int, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
			n := stepCall.Add(1)
			return func(yield func(*genai.GenerateContentResponse, error) bool) {
				if n == 1 {
					yield(&genai.GenerateContentResponse{
						Candidates: []*genai.Candidate{{
							Content: &genai.Content{
								Role: genai.RoleModel,
								Parts: []*genai.Part{genai.NewPartFromFunctionCall("run_js", map[string]any{
									"code": `await runShell("echo hello"); return "step1";`,
								})},
							},
						}},
					}, nil)
					return
				}
				yield(&genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content:      nil,
						FinishReason: genai.FinishReasonStop,
					}},
				}, nil)
			}
		}

		res, err := r.RunTurnWithOptions(context.Background(), "Build the report", TurnOptions{
			DeepReasoning:    true,
			EnableRunShell:   true,
			StartComplex:     true,
			SkipDecisionGate: true,
		})
		if err != nil {
			t.Fatalf("expected soft completion on STOP with completed tools and 0 open plan items, got err=%v", err)
		}
		if !res.CompletedNormally || res.ExitPath != "empty_retry_done" {
			t.Fatalf("res = %+v, want CompletedNormally=true ExitPath=empty_retry_done", res)
		}
	})

	t.Run("STOP_with_open_plan_returns_empty_retry_error_for_both_zero_part_and_thought_only", func(t *testing.T) {
		t.Parallel()
		for _, thoughtOnly := range []bool{false, true} {
			name := "zero_part_STOP"
			if thoughtOnly {
				name = "thought_only_STOP"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				r := newShellPlanner(t, nil)
				t.Cleanup(r.CloseJSCanvas)
				var stepCall atomic.Int32
				r.generateStreamLaneFn = func(_ context.Context, _ int, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
					n := stepCall.Add(1)
					return func(yield func(*genai.GenerateContentResponse, error) bool) {
						if n == 1 {
							yield(&genai.GenerateContentResponse{
								Candidates: []*genai.Candidate{{
									Content: &genai.Content{
										Role: genai.RoleModel,
										Parts: []*genai.Part{genai.NewPartFromFunctionCall("run_js", map[string]any{
											"code": "// PLAN: Build the report\n// [ ] Gather numbers\n// [ ] Export PDF\nawait runShell(\"echo hello\"); return \"step1\";",
										})},
									},
								}},
							}, nil)
							return
						}
						var content *genai.Content
						if thoughtOnly {
							content = &genai.Content{
								Role:  genai.RoleModel,
								Parts: []*genai.Part{{Text: "pondering next step...", Thought: true}},
							}
						}
						yield(&genai.GenerateContentResponse{
							Candidates: []*genai.Candidate{{
								Content:      content,
								FinishReason: genai.FinishReasonStop,
							}},
						}, nil)
					}
				}

				res, err := r.RunTurnWithOptions(context.Background(), "Build the report", TurnOptions{
					DeepReasoning:    true,
					EnableRunShell:   true,
					StartComplex:     true,
					SkipDecisionGate: true,
				})
				if !errors.Is(err, errEmptyModelStream) {
					t.Fatalf("%s: err = %v, want errEmptyModelStream", name, err)
				}
				if res.CompletedNormally || res.ExitPath != "empty_retry_error" || res.PendingPlanSteps != 2 {
					t.Fatalf("%s: res = %+v, want CompletedNormally=false ExitPath=empty_retry_error PendingPlanSteps=2", name, res)
				}
			})
		}
	})

	t.Run("expired_turnCtx_never_falls_through_to_empty_retry_done", func(t *testing.T) {
		t.Parallel()
		e, _, _ := newTestTurnEngine(t, "build report", TurnOptions{StartComplex: true})
		expiredCtx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancel()
		e.turnCtx = expiredCtx
		e.tl.TotalToolCalls = 2
		e.emptyPartsRetries = maxEmptyPartsRetries
		sc := &stepRunCtx{
			step:      2,
			stepNum:   3,
			stepModel: DefaultComplexModel,
			sl:        newStepLedger(),
			streamRes: plannerStreamResult{FinishReason: genai.FinishReasonMaxTokens},
		}
		out := e.handleEmptyPartsStep(sc, wrapEmptyModelStreamError(genai.FinishReasonMaxTokens))
		if out.action != stepActionBreak {
			t.Fatalf("out.action = %v, want stepActionBreak on expired deadline", out.action)
		}
		if !e.turnDeadlineReached {
			t.Fatal("expected turnDeadlineReached = true on expired turnCtx")
		}
		if e.tl.CompletedNormally || e.tl.ExitPath == "empty_retry_done" {
			t.Fatalf("expired turn must never mark CompletedNormally/empty_retry_done (completed=%v exit=%q)",
				e.tl.CompletedNormally, e.tl.ExitPath)
		}
	})

	t.Run("flash_lite_middle_empty_parts_escalates_to_helium", func(t *testing.T) {
		t.Parallel()
		e, _, _ := newTestTurnEngine(t, "open settings", TurnOptions{})
		e.modelName = FlashLiteMiddleModel
		e.complexModel = DefaultComplexModel
		e.tl.FlashLiteMiddleActive = true
		e.contents = []*genai.Content{
			{Role: genai.RoleUser, Parts: []*genai.Part{genai.NewPartFromText("Goal: open settings")}},
		}
		sc := &stepRunCtx{
			step:      0,
			stepNum:   1,
			stepModel: FlashLiteMiddleModel,
			sl:        newStepLedger(),
			streamRes: plannerStreamResult{FinishReason: genai.FinishReasonMaxTokens},
		}
		out := e.handleEmptyPartsStep(sc, wrapEmptyModelStreamError(genai.FinishReasonMaxTokens))
		if out.action != stepActionContinue {
			t.Fatalf("expected stepActionContinue, got %+v", out)
		}
		if e.modelName != DefaultComplexModel {
			t.Fatalf("e.modelName = %q, want %q", e.modelName, DefaultComplexModel)
		}
		if e.tl.FlashLiteMiddleActive || !e.tl.FlashLiteMiddleEscalated {
			t.Fatalf("FlashLiteMiddleActive=%v FlashLiteMiddleEscalated=%v, want false/true",
				e.tl.FlashLiteMiddleActive, e.tl.FlashLiteMiddleEscalated)
		}
	})

	t.Run("pre_dispatch_step_timeout_nudges_in_place_preserving_contents", func(t *testing.T) {
		t.Parallel()
		r := newShellPlanner(t, nil)
		var (
			stepCall        atomic.Int32
			step2Prefix     []byte
			sawTimeoutNudge bool
			sawPreservedLen bool
		)
		r.generateStreamLaneFn = func(_ context.Context, _ int, _ string, contents []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
			assertNoAdjacentRoleUser(t, contents)
			n := stepCall.Add(1)
			if n == 2 {
				// Step 2 primary (about to time out) has full [user0, model1, user1] history.
				step2Prefix, _ = json.Marshal(contents[:len(contents)-1])
			}
			// Calls 2 and 3 are Step 2 primary + same-model failover, both returning DeadlineExceeded.
			// Call 4 is the in-place retry step after handlePreDispatchTimeoutNudge!
			if n == 4 {
				if len(contents) >= 3 {
					sawPreservedLen = true
				}
				gotPrefix, _ := json.Marshal(contents[:len(contents)-1])
				if !bytes.Equal(gotPrefix, step2Prefix) {
					t.Errorf("KV prefix was rebuilt/mutated on pre-dispatch timeout nudge")
				}
				last := contents[len(contents)-1]
				for _, p := range last.Parts {
					if p != nil && strings.Contains(p.Text, "[RETRY:") && strings.Contains(p.Text, "timed out") &&
						strings.Contains(p.Text, "shorter run_js") {
						sawTimeoutNudge = true
					}
				}
			}
			return func(yield func(*genai.GenerateContentResponse, error) bool) {
				switch n {
				case 1:
					yield(&genai.GenerateContentResponse{
						Candidates: []*genai.Candidate{{
							Content: &genai.Content{
								Role: genai.RoleModel,
								Parts: []*genai.Part{genai.NewPartFromFunctionCall("run_js", map[string]any{
									"code": `await runShell("echo step1"); return "ok";`,
								})},
							},
						}},
					}, nil)
				case 2, 3:
					yield(nil, context.DeadlineExceeded)
				default:
					yield(&genai.GenerateContentResponse{
						Candidates: []*genai.Candidate{{
							Content: &genai.Content{
								Role:  genai.RoleModel,
								Parts: []*genai.Part{genai.NewPartFromText("Completed after shorter split.")},
							},
						}},
					}, nil)
				}
			}
		}

		res, err := r.RunTurnWithOptions(context.Background(), "Build the report", TurnOptions{
			DeepReasoning:    true,
			EnableRunShell:   true,
			StartComplex:     true,
			SkipDecisionGate: true,
		})
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if !res.CompletedNormally || res.Text != "Completed after shorter split." {
			t.Fatalf("unexpected TurnResult: %+v", res)
		}
		if res.StepRecoveries != 1 {
			t.Fatalf("StepRecoveries = %d, want 1 (pre-dispatch timeout nudge counts against recovery budget while preserving contents)", res.StepRecoveries)
		}
		if !sawPreservedLen || !sawTimeoutNudge {
			t.Fatalf("sawPreservedLen=%v sawTimeoutNudge=%v, want both true", sawPreservedLen, sawTimeoutNudge)
		}
	})

	t.Run("direct_audio_step0_timeout_and_empty_retry_followed_by_NOOP_return_IgnoredNOOP", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name        string
			failTimeout bool
		}{
			{name: "step0_timeout_then_NOOP", failTimeout: true},
			{name: "step0_empty_stream_then_NOOP", failTimeout: false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				r := newShellPlanner(t, nil)
				var call atomic.Int32
				r.generateStreamLaneFn = func(_ context.Context, _ int, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
					n := call.Add(1)
					return func(yield func(*genai.GenerateContentResponse, error) bool) {
						if tc.failTimeout && n <= 2 {
							yield(nil, context.DeadlineExceeded)
							return
						}
						if !tc.failTimeout && n == 1 {
							yield(&genai.GenerateContentResponse{
								Candidates: []*genai.Candidate{{
									Content:      nil,
									FinishReason: genai.FinishReasonMaxTokens,
								}},
							}, nil)
							return
						}
						yield(&genai.GenerateContentResponse{
							Candidates: []*genai.Candidate{{
								FinishReason: genai.FinishReasonStop,
								Content: &genai.Content{
									Role:  genai.RoleModel,
									Parts: []*genai.Part{genai.NewPartFromText("NOOP")},
								},
							}},
						}, nil)
					}
				}
				res, err := r.RunTurnWithOptions(context.Background(), "", TurnOptions{
					AudioWAV:         []byte("RIFFfakewavdata"),
					StartComplex:     true,
					SkipDecisionGate: true,
				})
				if err != nil {
					t.Fatalf("%s: err = %v, want nil", tc.name, err)
				}
				if !res.IgnoredNOOP || !res.CompletedNormally {
					t.Fatalf("%s: res = %+v, want IgnoredNOOP=true CompletedNormally=true", tc.name, res)
				}
			})
		}
	})

	t.Run("step0_shell_deep_timeout_nudge_rewinds_and_preserves_HIGH_thinking", func(t *testing.T) {
		t.Parallel()
		r := newShellPlanner(t, nil)
		var (
			call           atomic.Int32
			mu             sync.Mutex
			thinkingLevels []genai.ThinkingLevel
		)
		r.generateStreamLaneFn = func(_ context.Context, _ int, _ string, _ []*genai.Content, cfg *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
			n := call.Add(1)
			var lvl genai.ThinkingLevel
			if cfg != nil && cfg.ThinkingConfig != nil {
				lvl = cfg.ThinkingConfig.ThinkingLevel
			}
			mu.Lock()
			thinkingLevels = append(thinkingLevels, lvl)
			mu.Unlock()
			return func(yield func(*genai.GenerateContentResponse, error) bool) {
				switch n {
				case 1, 2:
					yield(nil, context.DeadlineExceeded)
				case 3:
					yield(&genai.GenerateContentResponse{
						Candidates: []*genai.Candidate{{
							FinishReason: genai.FinishReasonStop,
							Content: &genai.Content{
								Role: genai.RoleModel,
								Parts: []*genai.Part{genai.NewPartFromFunctionCall("run_js", map[string]any{
									"code": `await runShell("echo ok"); return "ok";`,
								})},
							},
						}},
					}, nil)
				default:
					yield(&genai.GenerateContentResponse{
						Candidates: []*genai.Candidate{{
							FinishReason: genai.FinishReasonStop,
							Content: &genai.Content{
								Role:  genai.RoleModel,
								Parts: []*genai.Part{genai.NewPartFromText("Done.")},
							},
						}},
					}, nil)
				}
			}
		}
		res, err := r.RunTurnWithOptions(context.Background(), "Deep shell task", TurnOptions{
			DeepReasoning:    true,
			DeepScore:        0.95,
			EnableRunShell:   true,
			StartComplex:     true,
			SkipDecisionGate: true,
		})
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if !res.CompletedNormally {
			t.Fatalf("expected CompletedNormally=true, got %+v", res)
		}
		mu.Lock()
		got := append([]genai.ThinkingLevel(nil), thinkingLevels...)
		mu.Unlock()
		if len(got) < 3 {
			t.Fatalf("expected >=3 calls (2 timed out + 1 retry), got %v", got)
		}
		if got[0] != genai.ThinkingLevelHigh || got[2] != genai.ThinkingLevelHigh {
			t.Fatalf("expected HIGH thinking preserved on step-0 timeout retry (call 3), got %v", got)
		}
	})

	t.Run("dead_backend_timeout_caps_nudge_plus_recovery_calls", func(t *testing.T) {
		t.Parallel()
		r := newShellPlanner(t, nil)
		r.recoveryBackoff = time.Millisecond
		var totalCalls atomic.Int32
		r.generateStreamLaneFn = func(_ context.Context, _ int, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
			totalCalls.Add(1)
			return func(yield func(*genai.GenerateContentResponse, error) bool) {
				yield(nil, context.DeadlineExceeded)
			}
		}

		res, err := r.RunTurnWithOptions(context.Background(), "Dead backend test", TurnOptions{
			DeepReasoning:    true,
			EnableRunShell:   true,
			StartComplex:     true,
			SkipDecisionGate: true,
		})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, want context.DeadlineExceeded", err)
		}
		if res.CompletedNormally {
			t.Fatalf("expected CompletedNormally=false, got %+v", res)
		}
		// 1 initial round + 1 timeout nudge + 1 recoverFromStepError round = 3 rounds (<=6 calls, never 10).
		if got := totalCalls.Load(); got > 6 {
			t.Fatalf("dead backend made %d stream calls, want <= 6 (1 initial + 1 nudge + 1 recovery)", got)
		}
	})

	t.Run("timeout_nudge_empty_parts_and_escalation_emit_debug_events_and_no_stale_exit_path_leak", func(t *testing.T) {
		t.Parallel()
		var (
			mu            sync.Mutex
			debugEvents   []string
			stepFailCount int
			sawFailover   bool
			sawFinishFR   bool
		)
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 320, 200, makeTestPatternJPEG(t, 160, 100, 1))
		r := NewPlanner(Config{
			Mailbox:        mb,
			SessionContext: NewSessionContext(),
			OnDebugEvent: func(kind string, detail map[string]any, _ []byte, _ int64) {
				mu.Lock()
				defer mu.Unlock()
				debugEvents = append(debugEvents, kind)
				if kind == "planner_step" {
					if ok, _ := detail["ok"].(bool); !ok {
						stepFailCount++
						if fr, _ := detail["finish_reason"].(string); fr == string(genai.FinishReasonMaxTokens) {
							sawFinishFR = true
						}
					}
				}
				if kind == "model_failover" && detail["event"] == "escalate_mid_turn" {
					sawFailover = true
				}
			},
		})
		e, _, _ := newTestTurnEngine(t, "open settings", TurnOptions{})
		e.r = r
		e.modelName = FlashLiteMiddleModel
		e.complexModel = DefaultComplexModel
		e.tl.FlashLiteMiddleActive = true
		e.tl.ExitPath = "post_js_chokepoint_done"
		e.contents = []*genai.Content{
			{Role: genai.RoleUser, Parts: []*genai.Part{genai.NewPartFromText("Goal: open settings")}},
		}
		sc := &stepRunCtx{
			step:      1,
			stepNum:   2,
			stepStart: time.Now(),
			stepModel: FlashLiteMiddleModel,
			sl:        newStepLedger(),
			streamRes: plannerStreamResult{FinishReason: genai.FinishReasonMaxTokens},
		}
		_ = e.handleEmptyPartsStep(sc, wrapEmptyModelStreamError(genai.FinishReasonMaxTokens))
		_ = e.handlePreDispatchTimeoutNudge(sc, context.DeadlineExceeded)
		// Stale ExitPath must never leak into buildCancelledResult for non-empty_retry_error exits.
		cancelled := e.buildCancelledResult(DefaultComplexModel)
		if cancelled.ExitPath != "" {
			t.Fatalf("buildCancelledResult leaked stale ExitPath = %q, want empty", cancelled.ExitPath)
		}

		mu.Lock()
		defer mu.Unlock()
		if stepFailCount != 2 {
			t.Fatalf("failed planner_step debug events = %d, want 2 (events=%v)", stepFailCount, debugEvents)
		}
		if !sawFinishFR {
			t.Fatal("expected finish_reason=MAX_TOKENS on failed planner_step debug event")
		}
		if !sawFailover {
			t.Fatal("expected model_failover debug event from escalateToComplexForRetry")
		}
	})

	t.Run("recovers_after_MALFORMED_FUNCTION_CALL_with_nudge", func(t *testing.T) {
		t.Parallel()
		r := newShellPlanner(t, nil)
		var (
			stepCall atomic.Int32
			sawNudge bool
		)
		r.generateStreamLaneFn = func(_ context.Context, _ int, _ string, contents []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
			assertNoAdjacentRoleUser(t, contents)
			n := stepCall.Add(1)
			if n >= 3 {
				last := contents[len(contents)-1]
				for _, p := range last.Parts {
					if p != nil && strings.Contains(p.Text, "malformed") && strings.Contains(p.Text, "run_js") {
						sawNudge = true
					}
				}
			}
			return func(yield func(*genai.GenerateContentResponse, error) bool) {
				switch n {
				case 1:
					yield(&genai.GenerateContentResponse{
						Candidates: []*genai.Candidate{{
							Content: &genai.Content{
								Role: genai.RoleModel,
								Parts: []*genai.Part{genai.NewPartFromFunctionCall("run_js", map[string]any{
									"code": `await runShell("echo hello"); return "step1";`,
								})},
							},
						}},
					}, nil)
				case 2, 3:
					yield(&genai.GenerateContentResponse{
						Candidates: []*genai.Candidate{{
							Content:      nil,
							FinishReason: genai.FinishReasonMalformedFunctionCall,
						}},
					}, nil)
				default:
					yield(&genai.GenerateContentResponse{
						Candidates: []*genai.Candidate{{
							Content: &genai.Content{
								Role:  genai.RoleModel,
								Parts: []*genai.Part{genai.NewPartFromText("Recovered cleanly.")},
							},
						}},
					}, nil)
				}
			}
		}

		res, err := r.RunTurnWithOptions(context.Background(), "Build the report", TurnOptions{
			DeepReasoning:    true,
			EnableRunShell:   true,
			StartComplex:     true,
			SkipDecisionGate: true,
		})
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if !res.CompletedNormally || res.Text != "Recovered cleanly." {
			t.Fatalf("unexpected TurnResult: %+v", res)
		}
		if !sawNudge {
			t.Fatal("expected malformed function call retry nudge in trailing RoleUser turn")
		}
	})

	t.Run("non_deep_shell_turn_keeps_15s_until_long_horizon", func(t *testing.T) {
		t.Parallel()
		e, _, _ := newTestTurnEngine(t, "quick shell check", TurnOptions{
			EnableRunShell: true,
			DeepReasoning:  false,
		})
		if e.stepTimeout != plannerStepTimeout {
			t.Fatalf("non-deep shell initial stepTimeout = %s, want %s", e.stepTimeout, plannerStepTimeout)
		}
		e.enableLongHorizon("test")
		if e.stepTimeout != plannerShellLongStepTimeout {
			t.Fatalf("long-horizon shell stepTimeout = %s, want %s", e.stepTimeout, plannerShellLongStepTimeout)
		}
	})
}
