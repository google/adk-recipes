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
	"testing"

	"google.golang.org/genai"
)

func TestDeepScoreBracketsAndDeepThinkingEnvLever(t *testing.T) {
	t.Setenv("ADK_COMPUTER_USE_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_PLANNER_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_COMPLEX_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_START_COMPLEX", "")
	t.Setenv("ADK_COMPUTER_USE_FLASH_LITE_MIDDLE", "")

	cases := []struct {
		name         string
		prompt       string
		deepScore    float64
		deepFlag     bool
		deepThinkEnv string
		wantModel    string
		wantThinking genai.ThinkingLevel
	}{
		{
			name:         "below_050_flash_lite_minimal",
			prompt:       "Disegna un piccolo fiore verde",
			deepScore:    0.49,
			deepFlag:     false,
			deepThinkEnv: "",
			wantModel:    FlashLiteMiddleModel,
			wantThinking: genai.ThinkingLevelMinimal,
		},
		{
			name:         "050_to_089_helium_minimal_no_dead_zone",
			prompt:       "Disegna un piccolo fiore verde",
			deepScore:    0.55,
			deepFlag:     true,
			deepThinkEnv: "",
			wantModel:    DefaultComplexModel,
			wantThinking: genai.ThinkingLevelMinimal,
		},
		{
			name:         "050_to_089_english_analytical_keywords_stay_minimal",
			prompt:       "read the invoice and extract the invoice id",
			deepScore:    0.75,
			deepFlag:     true,
			deepThinkEnv: "",
			wantModel:    DefaultComplexModel,
			wantThinking: genai.ThinkingLevelMinimal,
		},
		{
			name:         "ge_090_non_english_creative_helium_low_default",
			prompt:       "Disegna un razzo rosso e blu sul foglio",
			deepScore:    0.90,
			deepFlag:     true,
			deepThinkEnv: "",
			wantModel:    DefaultComplexModel,
			wantThinking: genai.ThinkingLevelLow,
		},
		{
			name:         "ge_090_non_english_creative_helium_medium_env",
			prompt:       "Disegna un razzo rosso e blu sul foglio",
			deepScore:    0.94,
			deepFlag:     true,
			deepThinkEnv: "MEDIUM",
			wantModel:    DefaultComplexModel,
			wantThinking: genai.ThinkingLevelMedium,
		},
		{
			name:         "ge_090_score_alone_without_bool_flag_helium_low_env",
			prompt:       "Crea una composizione astratta colorata",
			deepScore:    0.92,
			deepFlag:     false,
			deepThinkEnv: "low",
			wantModel:    DefaultComplexModel,
			wantThinking: genai.ThinkingLevelLow,
		},
		{
			name:         "ge_090_non_english_creative_helium_high_env",
			prompt:       "Disegna un razzo rosso e blu sul foglio",
			deepScore:    0.95,
			deepFlag:     true,
			deepThinkEnv: "high",
			wantModel:    DefaultComplexModel,
			wantThinking: genai.ThinkingLevelHigh,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("ADK_COMPUTER_USE_DEEP_THINKING", tc.deepThinkEnv)
			r, _ := newFlashLiteMiddleTestPlanner(t, true)
			var (
				gotModel    string
				gotThinking genai.ThinkingLevel
			)
			r.generateStreamFn = func(_ context.Context, model string, _ []*genai.Content, cfg *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
				if gotModel == "" {
					gotModel = model
					if cfg != nil && cfg.ThinkingConfig != nil {
						gotThinking = cfg.ThinkingConfig.ThinkingLevel
					}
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

			if _, err := r.RunTurnWithOptions(context.Background(), tc.prompt, TurnOptions{
				DeepReasoning:    tc.deepFlag,
				DeepScore:        tc.deepScore,
				SkipDecisionGate: true,
			}); err != nil {
				t.Fatalf("RunTurnWithOptions: %v", err)
			}
			if gotModel != tc.wantModel {
				t.Fatalf("step 1 model = %q, want %q", gotModel, tc.wantModel)
			}
			if gotThinking != tc.wantThinking {
				t.Fatalf("step 1 thinking = %q, want %q", gotThinking, tc.wantThinking)
			}
		})
	}
}

func TestImplicitWarmDesktopDeepHonorsDeepThinkingEnv(t *testing.T) {
	t.Run("default_low", func(t *testing.T) {
		t.Setenv("ADK_COMPUTER_USE_DEEP_THINKING", "")
		specs := buildImplicitWarmSpecs(DefaultComplexModel)
		var foundDesktop, foundCDP bool
		for _, s := range specs {
			if s.label == "desktop_deep" {
				foundDesktop = true
				if s.thinking != genai.ThinkingLevelLow {
					t.Fatalf("desktop_deep thinking = %q, want %q", s.thinking, genai.ThinkingLevelLow)
				}
			}
			if s.label == "cdp_deep" {
				foundCDP = true
				if s.thinking != genai.ThinkingLevelLow {
					t.Fatalf("cdp_deep thinking = %q, want %q", s.thinking, genai.ThinkingLevelLow)
				}
			}
		}
		if !foundDesktop || !foundCDP {
			t.Fatalf("missing deep implicit warm specs: desktop_deep=%v cdp_deep=%v", foundDesktop, foundCDP)
		}
	})

	t.Run("env_medium", func(t *testing.T) {
		t.Setenv("ADK_COMPUTER_USE_DEEP_THINKING", "medium")
		specs := buildImplicitWarmSpecs(DefaultComplexModel)
		var foundDesktop, foundCDP bool
		for _, s := range specs {
			if s.label == "desktop_deep" {
				foundDesktop = true
				if s.thinking != genai.ThinkingLevelMedium {
					t.Fatalf("desktop_deep thinking = %q, want %q", s.thinking, genai.ThinkingLevelMedium)
				}
			}
			if s.label == "cdp_deep" {
				foundCDP = true
				if s.thinking != genai.ThinkingLevelMedium {
					t.Fatalf("cdp_deep thinking = %q, want %q", s.thinking, genai.ThinkingLevelMedium)
				}
			}
		}
		if !foundDesktop || !foundCDP {
			t.Fatalf("missing deep implicit warm specs: desktop_deep=%v cdp_deep=%v", foundDesktop, foundCDP)
		}
	})

	t.Run("env_low", func(t *testing.T) {
		t.Setenv("ADK_COMPUTER_USE_DEEP_THINKING", "low")
		specs := buildImplicitWarmSpecs(DefaultComplexModel)
		var foundDesktop, foundCDP bool
		for _, s := range specs {
			if s.label == "desktop_deep" {
				foundDesktop = true
				if s.thinking != genai.ThinkingLevelLow {
					t.Fatalf("desktop_deep thinking = %q, want %q", s.thinking, genai.ThinkingLevelLow)
				}
			}
			if s.label == "cdp_deep" {
				foundCDP = true
				if s.thinking != genai.ThinkingLevelLow {
					t.Fatalf("cdp_deep thinking = %q, want %q", s.thinking, genai.ThinkingLevelLow)
				}
			}
		}
		if !foundDesktop || !foundCDP {
			t.Fatalf("missing deep implicit warm specs: desktop_deep=%v cdp_deep=%v", foundDesktop, foundCDP)
		}
	})

	t.Run("env_high", func(t *testing.T) {
		t.Setenv("ADK_COMPUTER_USE_DEEP_THINKING", "high")
		specs := buildImplicitWarmSpecs(DefaultComplexModel)
		var foundDesktop, foundCDP bool
		for _, s := range specs {
			if s.label == "desktop_deep" {
				foundDesktop = true
				if s.thinking != genai.ThinkingLevelHigh {
					t.Fatalf("desktop_deep thinking = %q, want %q", s.thinking, genai.ThinkingLevelHigh)
				}
			}
			if s.label == "cdp_deep" {
				foundCDP = true
				if s.thinking != genai.ThinkingLevelHigh {
					t.Fatalf("cdp_deep thinking = %q, want %q", s.thinking, genai.ThinkingLevelHigh)
				}
			}
		}
		if !foundDesktop || !foundCDP {
			t.Fatalf("missing deep implicit warm specs: desktop_deep=%v cdp_deep=%v", foundDesktop, foundCDP)
		}
	})
}
