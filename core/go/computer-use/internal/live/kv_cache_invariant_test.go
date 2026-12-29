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
	"fmt"
	"iter"
	"net/http"
	"net/http/httptest"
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

func canonicalStep1ConfigJSON(t *testing.T, cfg *genai.GenerateContentConfig) []byte {
	t.Helper()
	if cfg == nil {
		t.Fatal("nil GenerateContentConfig")
	}
	var thinkLevel genai.ThinkingLevel
	if cfg.ThinkingConfig != nil {
		thinkLevel = cfg.ThinkingConfig.ThinkingLevel
	}
	var temp float32
	if cfg.Temperature != nil {
		temp = *cfg.Temperature
	}
	payload := struct {
		SystemInstruction *genai.Content        `json:"system_instruction"`
		Tools             []*genai.Tool         `json:"tools"`
		ThinkingLevel     genai.ThinkingLevel   `json:"thinking_level"`
		MediaResolution   genai.MediaResolution `json:"media_resolution"`
		ServiceTier       genai.ServiceTier     `json:"service_tier"`
		Temperature       float32               `json:"temperature"`
		MaxOutputTokens   int32                 `json:"max_output_tokens"`
	}{
		SystemInstruction: cfg.SystemInstruction,
		Tools:             cfg.Tools,
		ThinkingLevel:     thinkLevel,
		MediaResolution:   cfg.MediaResolution,
		ServiceTier:       cfg.ServiceTier,
		Temperature:       temp,
		MaxOutputTokens:   cfg.MaxOutputTokens,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("json.Marshal(canonicalStep1Config): %v", err)
	}
	return raw
}

func TestKVCache_WarmAndExplicitConfigParityWithRealStep1(t *testing.T) {
	t.Setenv("ADK_COMPUTER_USE_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_PLANNER_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_COMPLEX_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_START_COMPLEX", "")
	t.Setenv("ADK_COMPUTER_USE_FLASH_LITE_MIDDLE", "")
	t.Setenv("ADK_COMPUTER_USE_DEEP_THINKING", "")

	t.Run("matrix_explicit_prefix_parity", func(t *testing.T) {
		models := []string{DefaultComplexModel, FlashLiteMiddleModel}
		bools := []bool{false, true}
		for _, model := range models {
			for _, enableRunShell := range bools {
				for _, enableBrowserInspect := range bools {
					for _, osworldLongHorizon := range bools {
						stepCfg := buildPlannerStep1StaticConfig(
							model, enableRunShell, enableBrowserInspect, true, osworldLongHorizon, false, false,
						)
						cacheSys, cacheTools := buildExplicitCachePrefix(
							enableRunShell,
							enableBrowserInspect,
							osworldLongHorizon,
						)

						wantSys := configSystemInstructionText(stepCfg)
						if cacheSys != wantSys {
							t.Fatalf(
								"model=%s shell=%v cdp=%v osworld=%v: explicit cache SystemInstruction drifted from Step 1",
								model,
								enableRunShell,
								enableBrowserInspect,
								osworldLongHorizon,
							)
						}
						cacheToolsJSON, err := json.Marshal(cacheTools)
						if err != nil {
							t.Fatalf("marshal cacheTools: %v", err)
						}
						stepToolsJSON, err := json.Marshal(stepCfg.Tools)
						if err != nil {
							t.Fatalf("marshal stepTools: %v", err)
						}
						if !bytes.Equal(cacheToolsJSON, stepToolsJSON) {
							t.Fatalf("model=%s shell=%v cdp=%v osworld=%v: explicit cache Tools drifted from Step 1",
								model, enableRunShell, enableBrowserInspect, osworldLongHorizon)
						}
					}
				}
			}
		}
	})

	t.Run("implicit_warm_6_specs_parity", func(t *testing.T) {
		const model = DefaultComplexModel
		specs := buildImplicitWarmSpecs(model)
		if len(specs) != 6 {
			t.Fatalf("buildImplicitWarmSpecs(%q) len = %d, want 6", model, len(specs))
		}
		byLabel := make(map[string]implicitWarmSpec, len(specs))
		for _, sp := range specs {
			byLabel[sp.label] = sp
		}
		for _, label := range []string{"desktop", "desktop_medium", "cdp", "cdp_high", "desktop_deep", "cdp_deep"} {
			sp, ok := byLabel[label]
			if !ok {
				t.Fatalf("missing implicit warm spec %q", label)
			}
			warmCfg := buildImplicitWarmConfig(model, sp)
			stepCfg := buildPlannerStep1StaticConfig(model, false, sp.browserInspect, sp.highRes, false, false, false)
			stepCfg.ThinkingConfig = &genai.ThinkingConfig{ThinkingLevel: sp.thinking}

			warmBytes := canonicalStep1ConfigJSON(t, warmCfg)
			stepBytes := canonicalStep1ConfigJSON(t, stepCfg)
			if !bytes.Equal(warmBytes, stepBytes) {
				t.Fatalf(
					"[%s] warm config drifted from Step-1 static config:\nwarm=%s\nstep=%s",
					label,
					warmBytes,
					stepBytes,
				)
			}
			if warmCfg.MaxOutputTokens != plannerDefaultMaxOutputTokens {
				t.Fatalf("[%s] warm MaxOutputTokens = %d, want %d", label, warmCfg.MaxOutputTokens, plannerDefaultMaxOutputTokens)
			}
		}
	})

	t.Run("live_run_turn_step1_parity", func(t *testing.T) {
		const model = DefaultComplexModel
		specs := buildImplicitWarmSpecs(model)
		byLabel := make(map[string]implicitWarmSpec, len(specs))
		for _, sp := range specs {
			byLabel[sp.label] = sp
		}

		paths := []struct {
			specLabel string
			prompt    string
			opts      TurnOptions
		}{
			{
				specLabel: "desktop_medium",
				prompt:    "Click the save button",
				opts: TurnOptions{
					StartComplex:     true,
					SkipDecisionGate: true,
				},
			},
			{
				specLabel: "desktop",
				prompt:    "Organize the icons cleanly",
				opts: TurnOptions{
					DeepReasoning:    true,
					DeepScore:        0.70,
					SkipDecisionGate: true,
				},
			},
			{
				specLabel: "desktop_deep",
				prompt:    "Design a three-stage architecture diagram",
				opts: TurnOptions{
					DeepReasoning:    true,
					DeepScore:        0.95,
					SkipDecisionGate: true,
				},
			},
			{
				specLabel: "cdp",
				prompt:    "Click the submit button",
				opts: TurnOptions{
					StartComplex:     true,
					BrowserInspector: &fakeBrowserInspector{},
					SkipDecisionGate: true,
				},
			},
			{
				specLabel: "cdp_high",
				prompt:    "Fill out the table cleanly",
				opts: TurnOptions{
					DeepReasoning:    true,
					DeepScore:        0.70,
					BrowserInspector: &fakeBrowserInspector{},
					SkipDecisionGate: true,
				},
			},
			{
				specLabel: "cdp_deep",
				prompt:    "Compare all invoice totals and reconcile them",
				opts: TurnOptions{
					DeepReasoning:    true,
					DeepScore:        0.95,
					BrowserInspector: &fakeBrowserInspector{},
					SkipDecisionGate: true,
				},
			},
		}

		for _, tc := range paths {
			t.Run(tc.specLabel, func(t *testing.T) {
				r, _ := newFlashLiteMiddleTestPlanner(t, true)
				var capturedCfg *genai.GenerateContentConfig
				var capturedModel string
				r.generateStreamFn = func(_ context.Context, m string, _ []*genai.Content, cfg *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
					if capturedCfg == nil {
						capturedModel = m
						cp := *cfg
						capturedCfg = &cp
					}
					return func(yield func(*genai.GenerateContentResponse, error) bool) {
						yield(&genai.GenerateContentResponse{
							Candidates: []*genai.Candidate{{
								Content: &genai.Content{
									Role:  genai.RoleModel,
									Parts: []*genai.Part{genai.NewPartFromText("Done.")},
								},
							}},
						}, nil)
					}
				}
				if _, err := r.RunTurnWithOptions(context.Background(), tc.prompt, tc.opts); err != nil {
					t.Fatalf("RunTurnWithOptions: %v", err)
				}
				if capturedModel != model {
					t.Fatalf("step 1 model = %q, want %q", capturedModel, model)
				}
				wantCfg := buildImplicitWarmConfig(model, byLabel[tc.specLabel])
				gotBytes := canonicalStep1ConfigJSON(t, capturedCfg)
				wantBytes := canonicalStep1ConfigJSON(t, wantCfg)
				if !bytes.Equal(gotBytes, wantBytes) {
					t.Fatalf(
						"[%s] real Step-1 genCfg != warm config:\ngot =%s\nwant=%s",
						tc.specLabel,
						gotBytes,
						wantBytes,
					)
				}
			})
		}
	})
}

func TestKVCache_Turn0ByteImmutableAcrossStepsAndCompaction(t *testing.T) {
	t.Run("26_step_loop_turn0_and_shared_prefix_immutable", func(t *testing.T) {
		t.Setenv("ADK_COMPUTER_USE_MODEL", "")
		t.Setenv("ADK_COMPUTER_USE_PLANNER_MODEL", "")
		t.Setenv("ADK_COMPUTER_USE_COMPLEX_MODEL", "")
		t.Setenv("ADK_COMPUTER_USE_DEEP_THINKING", "")

		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 1280, 800, makeTestPatternJPEG(t, 160, 100, 1))
		var frameSeq atomic.Int64
		frameSeq.Store(1)
		bridge := &fakePlannerBridge{
			onSend: func(_ protocol.ActionCommand) {
				id := frameSeq.Add(1)
				_, _ = mb.Update(id, 1280, 800, makeTestPatternJPEG(t, 160, 100, int(id)))
			},
		}
		exec := actions.NewExecutor(actions.Config{
			Bridge:       bridge,
			Safety:       safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
			DedupeWindow: time.Nanosecond,
		})
		r := NewPlanner(Config{
			Settings: func() protocol.Settings { return protocol.DefaultSettings() },
			Mailbox:  mb,
			Executor: exec,
		})
		r.skipFastCleanAuditInTest = true
		r.skipSettleDelayInTest = true
		r.supervisorFn = func(_ context.Context, _, _ string, _ []byte, _ string) (string, error) {
			return "OK", nil
		}

		var (
			stepMu        sync.Mutex
			stepNum       int
			step1Turn0    []byte
			prevEntries   [][]byte
			sawCompaction bool
			invariantErr  string
		)
		recordErr := func(format string, args ...any) {
			if invariantErr == "" {
				invariantErr = fmt.Sprintf(format, args...)
			}
		}
		r.generateStreamFn = func(_ context.Context, _ string, contents []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
			stepMu.Lock()
			stepNum++
			curStep := stepNum
			if len(contents) == 0 {
				recordErr("step %d: empty contents", curStep)
			} else {
				turn0Bytes, err := json.Marshal(contents[0])
				if err != nil {
					recordErr("step %d: marshal contents[0]: %v", curStep, err)
				} else if curStep == 1 {
					step1Turn0 = turn0Bytes
				} else if !bytes.Equal(step1Turn0, turn0Bytes) {
					recordErr("step %d: Turn 0 mutated!\nstep1=%s\nstep%d=%s", curStep, step1Turn0, curStep, turn0Bytes)
				}

				curEntries := make([][]byte, len(contents))
				for i, c := range contents {
					b, mErr := json.Marshal(c)
					if mErr != nil {
						recordErr("step %d contents[%d]: marshal: %v", curStep, i, mErr)
						break
					}
					curEntries[i] = b
				}
				// Shift-left shared_prefix_len invariant: before the Step-24 compaction
				// boundary (steps 1..24, 1-indexed), 100% of serialized contents[0..len(prev)-1]
				// must be byte-identical across consecutive steps k -> k+1.
				if curStep >= 2 && curStep <= 24 {
					if len(curEntries) < len(prevEntries) {
						recordErr(
							"step %d: unexpected pre-boundary shrinkage %d -> %d (KV cache bust)",
							curStep,
							len(prevEntries),
							len(curEntries),
						)
					} else {
						for i := 0; i < len(prevEntries); i++ {
							if !bytes.Equal(prevEntries[i], curEntries[i]) {
								recordErr(
									"step %d -> %d: shared_prefix_len broke at contents[%d] (first differing index before compaction boundary)",
									curStep-1,
									curStep,
									i,
								)
								break
							}
						}
					}
				}
				if curStep >= 25 && len(curEntries) < len(prevEntries) {
					sawCompaction = true
				}
				prevEntries = curEntries
			}
			stepMu.Unlock()

			if curStep <= 25 {
				x := 100 + (curStep%9)*100
				y := 160 + (curStep%5)*90
				code := fmt.Sprintf("await click(%d, %d);", x, y)
				return func(yield func(*genai.GenerateContentResponse, error) bool) {
					yield(&genai.GenerateContentResponse{
						Candidates: []*genai.Candidate{{
							Content: &genai.Content{
								Role: genai.RoleModel,
								Parts: []*genai.Part{
									genai.NewPartFromFunctionCall("run_js", map[string]any{"code": code}),
								},
							},
						}},
					}, nil)
				}
			}
			return func(yield func(*genai.GenerateContentResponse, error) bool) {
				yield(&genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role:  genai.RoleModel,
							Parts: []*genai.Part{genai.NewPartFromText("Completed 26-step workflow.")},
						},
					}},
				}, nil)
			}
		}

		res, err := r.RunTurnWithOptions(context.Background(), "Complete the 26-step grid workflow", TurnOptions{
			DeepReasoning:    true,
			DeepScore:        0.70,
			SkipDecisionGate: true,
		})
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		stepMu.Lock()
		invErr := invariantErr
		compacted := sawCompaction
		stepMu.Unlock()
		if invErr != "" {
			t.Fatal(invErr)
		}
		if res.Steps != 26 {
			t.Fatalf("res.Steps = %d, want 26", res.Steps)
		}
		if !compacted {
			t.Fatal("expected Step-25 compaction to trigger during 26-step run")
		}
	})

	t.Run("direct_helpers_preserve_turn0_bytes", func(t *testing.T) {
		t.Parallel()
		contents := []*genai.Content{{
			Role: genai.RoleUser,
			Parts: []*genai.Part{
				genai.NewPartFromText("Goal: immutable Turn 0"),
				genai.NewPartFromBytes([]byte("initial-frame-0"), "image/jpeg"),
			},
		}}
		for i := 1; i <= 26; i++ {
			contents = append(contents,
				&genai.Content{
					Role: genai.RoleModel,
					Parts: []*genai.Part{
						genai.NewPartFromFunctionCall("run_js", map[string]any{"code": fmt.Sprintf("step(%d)", i)}),
					},
				},
				&genai.Content{
					Role: genai.RoleUser,
					Parts: []*genai.Part{
						{
							FunctionResponse: &genai.FunctionResponse{
								Name:     "run_js",
								Response: map[string]any{"ok": true},
							},
						},
						genai.NewPartFromBytes([]byte(fmt.Sprintf("frame-%d", i)), "image/jpeg"),
					},
				},
			)
		}
		turn0Before, err := json.Marshal(contents[0])
		if err != nil {
			t.Fatalf("marshal turn0Before: %v", err)
		}

		pruneOlderFrames(contents, plannerFramePruneTarget)
		if got, _ := json.Marshal(contents[0]); !bytes.Equal(turn0Before, got) {
			t.Fatal("pruneOlderFrames mutated Turn 0")
		}

		contents = refreshTrailingFrame(contents, len(contents)-1, []byte("fresh-frame"), "[LIVE FRAME REFRESH]")
		if got, _ := json.Marshal(contents[0]); !bytes.Equal(turn0Before, got) {
			t.Fatal("refreshTrailingFrame mutated Turn 0")
		}

		contents = compactLongHorizonContentsWithMemory(
			contents,
			plannerLongKeepRecentStepPairs,
			plannerLongCompactTargetPairs,
			plannerFramePruneTarget,
			"immutable Turn 0",
			false,
			"refreshed context",
			"progress",
			nil,
		)
		if got, _ := json.Marshal(contents[0]); !bytes.Equal(turn0Before, got) {
			t.Fatal("compactLongHorizonContentsWithMemory mutated Turn 0")
		}
	})
}

func TestKVCache_NoMidTurnThinkingOrMediaResFlipOnNonShellTurns(t *testing.T) {
	t.Setenv("ADK_COMPUTER_USE_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_PLANNER_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_COMPLEX_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_START_COMPLEX", "")
	t.Setenv("ADK_COMPUTER_USE_FLASH_LITE_MIDDLE", "")
	t.Setenv("ADK_COMPUTER_USE_DEEP_THINKING", "")

	type stepSnap struct {
		model    string
		thinking genai.ThinkingLevel
		medRes   genai.MediaResolution
	}

	cases := []struct {
		name           string
		opts           func() (TurnOptions, *TurnCommitGate)
		injectTrouble  bool
		vetoOnce       bool
		wantFirstModel string
		wantFinalModel string
		wantFinalMed   genai.MediaResolution
	}{
		{
			name: "non_deep",
			opts: func() (TurnOptions, *TurnCommitGate) {
				return TurnOptions{StartComplex: true, DeepScore: 0.10, SkipDecisionGate: true}, nil
			},
			wantFirstModel: DefaultComplexModel,
			wantFinalModel: DefaultComplexModel,
			wantFinalMed:   genai.MediaResolutionMedium,
		},
		{
			name: "deep_low_bracket",
			opts: func() (TurnOptions, *TurnCommitGate) {
				return TurnOptions{DeepReasoning: true, DeepScore: 0.70, SkipDecisionGate: true}, nil
			},
			wantFirstModel: DefaultComplexModel,
			wantFinalModel: DefaultComplexModel,
			wantFinalMed:   genai.MediaResolutionHigh,
		},
		{
			name: "deep_high_bracket",
			opts: func() (TurnOptions, *TurnCommitGate) {
				return TurnOptions{DeepReasoning: true, DeepScore: 0.95, SkipDecisionGate: true}, nil
			},
			wantFirstModel: DefaultComplexModel,
			wantFinalModel: DefaultComplexModel,
			wantFinalMed:   genai.MediaResolutionHigh,
		},
		{
			name: "trouble_and_supervisor_veto",
			opts: func() (TurnOptions, *TurnCommitGate) {
				return TurnOptions{DeepReasoning: true, DeepScore: 0.70, SkipDecisionGate: true}, nil
			},
			injectTrouble:  true,
			vetoOnce:       true,
			wantFirstModel: DefaultComplexModel,
			wantFinalModel: DefaultComplexModel,
			wantFinalMed:   genai.MediaResolutionHigh,
		},
		{
			name: "speculative_commit_gate_promote_deep_same_model",
			opts: func() (TurnOptions, *TurnCommitGate) {
				gate := NewTurnCommitGate()
				return TurnOptions{
					StartComplex:     true,
					DeepScore:        0.10,
					CommitGate:       gate,
					SkipDecisionGate: true,
					OnSpeculativeActionReady: func() {
						gate.ApproveWithDeepReasoning()
					},
				}, gate
			},
			wantFirstModel: DefaultComplexModel,
			wantFinalModel: DefaultComplexModel,
			wantFinalMed:   genai.MediaResolutionMedium,
		},
		{
			name: "speculative_commit_gate_promote_deep_flash_lite_escalates_cleanly",
			opts: func() (TurnOptions, *TurnCommitGate) {
				gate := NewTurnCommitGate()
				return TurnOptions{
					DeepScore:        0.10,
					CommitGate:       gate,
					SkipDecisionGate: true,
					OnSpeculativeActionReady: func() {
						gate.ApproveWithDeepReasoning()
					},
				}, gate
			},
			wantFirstModel: FlashLiteMiddleModel,
			wantFinalModel: DefaultComplexModel,
			wantFinalMed:   genai.MediaResolutionHigh,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r, _ := newFlashLiteMiddleTestPlanner(t, true)
			r.skipFastCleanAuditInTest = !tc.vetoOnce
			var vetoed atomic.Bool
			r.supervisorFn = func(_ context.Context, mode, _ string, _ []byte, _ string) (string, error) {
				if tc.vetoOnce && mode == "audit" && vetoed.CompareAndSwap(false, true) {
					return "CONTINUE: Keep going to finish remaining clicks.", nil
				}
				return "COMPLETE", nil
			}

			var (
				mu    sync.Mutex
				snaps []stepSnap
				step  int
			)
			r.generateStreamFn = func(_ context.Context, model string, _ []*genai.Content, cfg *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
				mu.Lock()
				step++
				curStep := step
				var tl genai.ThinkingLevel
				if cfg != nil && cfg.ThinkingConfig != nil {
					tl = cfg.ThinkingConfig.ThinkingLevel
				}
				var mr genai.MediaResolution
				if cfg != nil {
					mr = cfg.MediaResolution
				}
				snaps = append(snaps, stepSnap{model: model, thinking: tl, medRes: mr})
				mu.Unlock()

				if tc.vetoOnce && curStep == 3 {
					// Trigger supervisor audit veto mid-turn.
					return func(yield func(*genai.GenerateContentResponse, error) bool) {
						yield(&genai.GenerateContentResponse{
							Candidates: []*genai.Candidate{{
								Content: &genai.Content{
									Role:  genai.RoleModel,
									Parts: []*genai.Part{genai.NewPartFromText("All done.")},
								},
							}},
						}, nil)
					}
				}
				if curStep < 6 {
					code := fmt.Sprintf("await click(%d, %d);", 120+curStep*80, 180+curStep*40)
					if tc.injectTrouble && curStep == 2 {
						code = "throw new Error('simulated trouble');"
					}
					return func(yield func(*genai.GenerateContentResponse, error) bool) {
						yield(&genai.GenerateContentResponse{
							Candidates: []*genai.Candidate{{
								Content: &genai.Content{
									Role: genai.RoleModel,
									Parts: []*genai.Part{
										genai.NewPartFromFunctionCall("run_js", map[string]any{"code": code}),
									},
								},
							}},
						}, nil)
					}
				}
				return func(yield func(*genai.GenerateContentResponse, error) bool) {
					yield(&genai.GenerateContentResponse{
						Candidates: []*genai.Candidate{{
							Content: &genai.Content{
								Role:  genai.RoleModel,
								Parts: []*genai.Part{genai.NewPartFromText("Finished 6 steps.")},
							},
						}},
					}, nil)
				}
			}

			opts, _ := tc.opts()
			if _, err := r.RunTurnWithOptions(
				context.Background(),
				"Complete the multi-step screen task",
				opts,
			); err != nil {
				t.Fatalf("RunTurnWithOptions: %v", err)
			}
			if len(snaps) < 6 {
				t.Fatalf("expected >= 6 steps, got %d (%+v)", len(snaps), snaps)
			}
			if snaps[0].model != tc.wantFirstModel {
				t.Fatalf("step 1 model = %q, want %q", snaps[0].model, tc.wantFirstModel)
			}
			if snaps[len(snaps)-1].model != tc.wantFinalModel {
				t.Fatalf("final step model = %q, want %q", snaps[len(snaps)-1].model, tc.wantFinalModel)
			}
			if snaps[len(snaps)-1].medRes != tc.wantFinalMed {
				t.Fatalf("final step MediaResolution = %q, want %q", snaps[len(snaps)-1].medRes, tc.wantFinalMed)
			}

			// Verify zero mid-turn ThinkingLevel or MediaResolution flips while staying on the same model.
			for i := 1; i < len(snaps); i++ {
				if snaps[i].model != snaps[i-1].model {
					continue
				}
				if snaps[i].thinking != snaps[i-1].thinking {
					t.Fatalf("step %d -> %d on same model %q flipped ThinkingLevel %q -> %q",
						i, i+1, snaps[i].model, snaps[i-1].thinking, snaps[i].thinking)
				}
				if snaps[i].medRes != snaps[i-1].medRes {
					t.Fatalf("step %d -> %d on same model %q flipped MediaResolution %q -> %q",
						i, i+1, snaps[i].model, snaps[i-1].medRes, snaps[i].medRes)
				}
			}
		})
	}
}

func TestKVCache_ExplicitCacheInvalidationAndProbeSemantics(t *testing.T) {
	t.Run("invalidation_table", func(t *testing.T) {
		t.Parallel()
		const (
			keyA  = "gemini-3.5-flash-lite|desktop"
			keyB  = "gemini-3.5-flash-lite|cdp"
			nameA = "projects/p/locations/global/cachedContents/cache-a"
			nameB = "projects/p/locations/global/cachedContents/cache-b"
		)
		newSeeded := func() *Planner {
			p := &Planner{}
			p.prefixCache.entries = map[string]*explicitCacheEntry{
				keyA: {name: nameA, expiresAt: time.Now().Add(20 * time.Minute)},
				keyB: {name: nameB, expiresAt: time.Now().Add(20 * time.Minute)},
			}
			return p
		}

		keepCases := []struct {
			name      string
			cacheName string
			err       error
		}{
			{"429_rate_limit", nameA, genai.APIError{Code: 429, Message: "Resource exhausted"}},
			{"503_unavailable", nameA, genai.APIError{Code: 503, Message: "Service unavailable"}},
			{"500_internal", nameA, genai.APIError{Code: 500, Message: "Internal error"}},
			{"generic_400_no_cache", nameA, genai.APIError{Code: 400, Message: "Invalid JSON payload"}},
			{"generic_403_no_cachedcontent", nameA, genai.APIError{Code: 403, Message: "Permission denied on model"}},
			{"context_canceled", nameA, context.Canceled},
			{"context_deadline", nameA, context.DeadlineExceeded},
			{
				"404_different_cache_name",
				"projects/p/locations/global/cachedContents/other",
				genai.APIError{Code: 404, Message: "CachedContent not found"},
			},
		}
		for _, tc := range keepCases {
			t.Run("keep_"+tc.name, func(t *testing.T) {
				p := newSeeded()
				p.invalidateExplicitCacheOnAPIError(tc.cacheName, tc.err)
				if p.prefixCache.entries[keyA].name != nameA {
					t.Fatalf("cache A unexpectedly invalidated on %s", tc.name)
				}
				if p.prefixCache.entries[keyB].name != nameB {
					t.Fatalf("cache B unexpectedly invalidated on %s", tc.name)
				}
			})
		}

		clearCases := []struct {
			name string
			err  error
		}{
			{"404_cachedcontent_not_found", genai.APIError{Code: 404, Message: "CachedContent not found"}},
			{
				"400_cached_content_expired",
				fmt.Errorf("wrapped: %w", genai.APIError{Code: 400, Message: "cached content expired"}),
			},
			{
				"403_cachedcontent_denied",
				fmt.Errorf("wrapped: %w", &genai.APIError{Code: 403, Message: "CachedContent permission denied"}),
			},
		}
		for _, tc := range clearCases {
			t.Run("clear_"+tc.name, func(t *testing.T) {
				p := newSeeded()
				p.invalidateExplicitCacheOnAPIError(nameA, tc.err)
				if p.prefixCache.entries[keyA].name != "" {
					t.Fatalf("expected cache A invalidated on %s, got %q", tc.name, p.prefixCache.entries[keyA].name)
				}
				if p.prefixCache.entries[keyB].name != nameB {
					t.Fatalf("expected cache B untouched on %s, got %q", tc.name, p.prefixCache.entries[keyB].name)
				}
			})
		}
	})

	t.Run("unsupported_3_phrases_probe_and_fallback_once", func(t *testing.T) {
		for idx, phrase := range explicitCachingUnsupportedPhrases {
			t.Run(fmt.Sprintf("phrase_%d", idx), func(t *testing.T) {
				var createCalls atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					createCalls.Add(1)
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusBadRequest)
					_ = json.NewEncoder(w).Encode(map[string]any{
						"error": map[string]any{
							"code":    400,
							"status":  "INVALID_ARGUMENT",
							"message": "Model " + DefaultComplexModel + " " + phrase + " on this endpoint",
						},
					})
				}))
				defer srv.Close()

				client, err := genai.NewClient(context.Background(), &genai.ClientConfig{
					Backend:    genai.BackendVertexAI,
					Project:    "test-proj",
					Location:   "global",
					HTTPClient: srv.Client(),
					HTTPOptions: genai.HTTPOptions{
						BaseURL: srv.URL,
					},
				})
				if err != nil {
					t.Fatalf("genai.NewClient: %v", err)
				}

				var fallbackCalls atomic.Int32
				var fallbackModel atomic.Value
				p := &Planner{
					onImplicitWarmTriggered: func(m, _ string) {
						fallbackCalls.Add(1)
						fallbackModel.Store(m)
					},
				}

				p.ensureExplicitCacheAsyncWithFullTools(client, DefaultComplexModel, false, false, false)

				deadline := time.Now().Add(3 * time.Second)
				cacheKey := explicitCacheKeyFull(DefaultComplexModel, false, false, false)
				for time.Now().Before(deadline) {
					p.prefixCache.mu.Lock()
					e := p.prefixCache.entries[cacheKey]
					done := e != nil && !e.creating && e.unsupported
					p.prefixCache.mu.Unlock()
					if done && fallbackCalls.Load() >= 1 {
						break
					}
					time.Sleep(10 * time.Millisecond)
				}

				p.prefixCache.mu.Lock()
				e := p.prefixCache.entries[cacheKey]
				unsupported := e != nil && e.unsupported
				p.prefixCache.mu.Unlock()
				if !unsupported {
					t.Fatalf("phrase %q: expected e.unsupported=true", phrase)
				}
				if !p.isExplicitCacheModelUnsupported(client, DefaultComplexModel) {
					t.Fatalf("phrase %q: expected scope/model marked unsupported", phrase)
				}
				if got := fallbackCalls.Load(); got != 1 {
					t.Fatalf("phrase %q: fallback implicit warm calls = %d, want 1", phrase, got)
				}
				if got, _ := fallbackModel.Load().(string); got != DefaultComplexModel {
					t.Fatalf("phrase %q: fallback model = %q, want %q", phrase, got, DefaultComplexModel)
				}

				// Second call for a different tool scope (CDP) on the same (scope, model)
				// must NOT send another HTTP probe.
				p.ensureExplicitCacheAsyncWithFullTools(client, DefaultComplexModel, false, true, false)
				time.Sleep(40 * time.Millisecond)
				if got := createCalls.Load(); got != 1 {
					t.Fatalf("phrase %q: expected exactly 1 probe per (scope, model), got %d", phrase, got)
				}
			})
		}
	})

	t.Run("transient_429_503_transport_never_marks_unsupported", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			status int
		}{
			{"429", http.StatusTooManyRequests},
			{"503", http.StatusServiceUnavailable},
		} {
			t.Run(tc.name, func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(tc.status)
					_ = json.NewEncoder(w).Encode(map[string]any{
						"error": map[string]any{
							"code":    tc.status,
							"status":  "UNAVAILABLE",
							"message": "temporary backend error",
						},
					})
				}))
				defer srv.Close()

				client, err := genai.NewClient(context.Background(), &genai.ClientConfig{
					Backend:    genai.BackendVertexAI,
					Project:    "test-proj",
					Location:   "global",
					HTTPClient: srv.Client(),
					HTTPOptions: genai.HTTPOptions{
						BaseURL: srv.URL,
					},
				})
				if err != nil {
					t.Fatalf("genai.NewClient: %v", err)
				}

				var fallbackCalls atomic.Int32
				p := &Planner{
					onImplicitWarmTriggered: func(_, _ string) {
						fallbackCalls.Add(1)
					},
				}
				p.ensureExplicitCacheAsyncWithFullTools(client, DefaultComplexModel, false, false, false)

				deadline := time.Now().Add(3 * time.Second)
				cacheKey := explicitCacheKeyFull(DefaultComplexModel, false, false, false)
				for time.Now().Before(deadline) {
					p.prefixCache.mu.Lock()
					e := p.prefixCache.entries[cacheKey]
					done := e != nil && !e.creating && !e.disabledTil.IsZero()
					p.prefixCache.mu.Unlock()
					if done {
						break
					}
					time.Sleep(10 * time.Millisecond)
				}

				p.prefixCache.mu.Lock()
				e := p.prefixCache.entries[cacheKey]
				unsupported := e != nil && e.unsupported
				hasBackoff := e != nil && time.Now().Before(e.disabledTil)
				p.prefixCache.mu.Unlock()
				if unsupported {
					t.Fatalf("%s: transient error must NOT mark e.unsupported=true", tc.name)
				}
				if !hasBackoff {
					t.Fatalf("%s: expected e.disabledTil retry backoff to be set", tc.name)
				}
				if fallbackCalls.Load() != 1 {
					t.Fatalf(
						"%s: expected implicit warmup fallback on create failure (unsupported=false), got %d",
						tc.name,
						fallbackCalls.Load(),
					)
				}
			})
		}

		// Plain transport error containing an unsupported phrase must NOT match
		// because isExplicitCachingUnsupportedAPIError inspects ONLY genai.APIError.Message.
		if isExplicitCachingUnsupportedAPIError(errors.New("transport: does not support explicit context caching")) {
			t.Fatal("non-APIError transport error must NOT be treated as explicit caching unsupported")
		}
	})
}

func TestKVCache_SupervisorStablePrefixAndUsageLogging(t *testing.T) {
	t.Parallel()

	var (
		capturedParts []*genai.Part
		debugMu       sync.Mutex
		debugEvents   []map[string]any
	)
	r := NewPlanner(Config{
		Settings: func() protocol.Settings { return protocol.DefaultSettings() },
		OnDebugEvent: func(kind string, detail map[string]any, _ []byte, _ int64) {
			if kind == "supervisor_audit" {
				debugMu.Lock()
				debugEvents = append(debugEvents, detail)
				debugMu.Unlock()
			}
		},
	})
	r.generateFn = func(_ context.Context, _ string, contents []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
		if len(contents) == 1 {
			capturedParts = contents[0].Parts
		}
		return &genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{{
				Content: &genai.Content{
					Role:  genai.RoleModel,
					Parts: []*genai.Part{genai.NewPartFromText("COMPLETE")},
				},
			}},
			UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
				PromptTokenCount:        4321,
				CachedContentTokenCount: 2048,
				ThoughtsTokenCount:      312,
			},
		}, nil
	}

	baseline := makeTestPatternJPEG(t, 160, 100, 1)
	live := makeTestPatternJPEG(t, 160, 100, 2)
	reply, _, err := r.callSupervisorWithDelta(
		context.Background(),
		"audit",
		"Format all 5 rows",
		baseline,
		live,
		"Recent steps: step 1",
		false,
	)
	if err != nil || reply != "COMPLETE" {
		t.Fatalf("callSupervisorWithDelta = (%q, %v), want (COMPLETE, nil)", reply, err)
	}
	if len(capturedParts) != 4 {
		t.Fatalf("expected 4 parts [goal, context+delta, baselineImg, liveImg], got %d", len(capturedParts))
	}
	if !strings.HasPrefix(capturedParts[0].Text, `Original user goal: "Format all 5 rows"`) {
		t.Fatalf("part[0] = %q, want stable Original user goal first", capturedParts[0].Text)
	}
	if !strings.Contains(capturedParts[1].Text, "Recent steps: step 1") ||
		!strings.Contains(capturedParts[1].Text, "[Visual delta images:") {
		t.Fatalf("part[1] = %q, want volatile context + delta note second", capturedParts[1].Text)
	}
	if capturedParts[2].InlineData == nil || !bytes.Equal(capturedParts[2].InlineData.Data, baseline) {
		t.Fatal("part[2] must be baselineFrame image")
	}
	if capturedParts[3].InlineData == nil || !bytes.Equal(capturedParts[3].InlineData.Data, live) {
		t.Fatal("part[3] must be current live frame image last")
	}

	debugMu.Lock()
	defer debugMu.Unlock()
	if len(debugEvents) != 1 {
		t.Fatalf("expected 1 supervisor_audit debug event, got %d", len(debugEvents))
	}
	ev := debugEvents[0]
	if ev["prompt_tok"] != int32(4321) || ev["cached_tok"] != int32(2048) || ev["thought_tok"] != int32(312) {
		t.Fatalf("supervisor_audit usage fields missing/wrong: %+v", ev)
	}
}
