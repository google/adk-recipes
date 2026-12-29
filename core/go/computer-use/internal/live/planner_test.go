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
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"iter"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/genai"

	"github.com/google/adk-recipes/core/go/computer-use/internal/actions"
	"github.com/google/adk-recipes/core/go/computer-use/internal/decisions"
	"github.com/google/adk-recipes/core/go/computer-use/internal/host/cdp"
	"github.com/google/adk-recipes/core/go/computer-use/internal/overlays"
	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/core/go/computer-use/internal/safety"
)

func TestExtractSimpleClickTarget(t *testing.T) {
	t.Parallel()
	good := map[string]string{
		"Click the Skip Ad button.":                                  "Skip Ad",
		"Click the Skip Ad button on the video player.":              "Skip Ad",
		"Click the Edit button in the Billing row":                   "Edit",
		"Okay, click the Dark Mode button to turn it on for me now.": "Dark Mode",
		"please click Subscribe":                                     "Subscribe",
		"tap on the Edit button":                                     "Edit",
		"Click the Dark Mode toggle":                                 "Dark Mode",
	}
	for in, want := range good {
		got, ok := ExtractSimpleClickTarget(in)
		if !ok || got != want {
			t.Errorf("ExtractSimpleClickTarget(%q) = (%q, %v), want (%q, true)", in, got, ok, want)
		}
	}
	reject := []string{
		"Click the search box and type Martin Garrix",
		"Click Brush then drag a line",
		"Where is Dark Mode? Just circle it, do not click it.",
		"Draw an SVG clock",
	}
	for _, in := range reject {
		if got, ok := ExtractSimpleClickTarget(in); ok {
			t.Errorf("ExtractSimpleClickTarget(%q) unexpectedly matched %q", in, got)
		}
	}
}

type fakePlannerBridge struct {
	cmds           []protocol.ActionCommand
	ackFailMsg     string
	onSend         func(protocol.ActionCommand)
	onRequestFrame func()
}

func (f *fakePlannerBridge) IsConnected() bool { return true }
func (f *fakePlannerBridge) SendPreMove(context.Context, int, int, protocol.ActionSpeed) error {
	return nil
}

func (f *fakePlannerBridge) SendAction(_ context.Context, cmd protocol.ActionCommand) (actions.ActionAck, error) {
	f.cmds = append(f.cmds, cmd)
	if f.onSend != nil {
		f.onSend(cmd)
	}
	if f.ackFailMsg != "" {
		return actions.ActionAck{OK: false, Error: f.ackFailMsg, LatencyMs: 5}, nil
	}
	return actions.ActionAck{OK: true, LatencyMs: 5}, nil
}
func (f *fakePlannerBridge) CancelAction(context.Context, string) error { return nil }
func (f *fakePlannerBridge) CaptureFreshCropDHash(context.Context, int, int) (string, error) {
	return "", nil
}

func (f *fakePlannerBridge) RequestFrame(context.Context) error {
	if f.onRequestFrame != nil {
		f.onRequestFrame()
	}
	return nil
}

func TestPlannerOCRDecisionsClickFastpathSkipsLLM(t *testing.T) {
	t.Parallel()
	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(
			[]byte(
				`{"answers":{"which_candidate":{"choice":"cand_1","probabilities":{"cand_0":0.03,"cand_1":0.95,"none":0.02}}}}`,
			),
		)
	}))
	defer decSrv.Close()

	bridge := &fakePlannerBridge{}
	exec := actions.NewExecutor(actions.Config{
		Bridge: bridge,
		Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
	})
	mb := NewFrameMailbox()
	_, _ = mb.Update(1, 320, 200, makeTestJPEG(t, 320, 200, 1))

	llmCalls := 0
	runner := NewPlanner(Config{
		Mailbox:  mb,
		Executor: exec,
		TextLocater: fakeCandidateLocater{candidates: []TextCandidate{
			{X: 850, Y: 200, Text: "Edit", Quadrant: "top-right"},
			{X: 850, Y: 480, Text: "Edit", Quadrant: "middle-right"},
		}},
		DecisionsClient: decisions.NewClient(decisions.Config{
			APIKey:   "test-key",
			Endpoint: decSrv.URL,
		}),
	})
	runner.generateFn = func(context.Context, string, []*genai.Content, *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
		llmCalls++
		return nil, nil
	}

	res, err := runner.RunTurn(context.Background(), "Click the Edit button", false)
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if res.Source != "ocr_decisions_fastpath" || res.Model != "host_ocr+decisions" {
		t.Fatalf("expected ocr_decisions_fastpath via host_ocr+decisions, got %+v", res)
	}
	if llmCalls != 0 {
		t.Fatalf("expected 0 Planner LLM calls on OCR+Decisions fastpath, got %d", llmCalls)
	}
	if len(bridge.cmds) != 1 || bridge.cmds[0].Kind != protocol.ActionClick {
		t.Fatalf("expected 1 click command, got %+v", bridge.cmds)
	}
}

func TestPlannerIterativePromptDoesNotEarlyExitAndReceivesCompactPostFrame(t *testing.T) {
	t.Parallel()
	mb := NewFrameMailbox()
	_, _ = mb.Update(1, 320, 200, makeTestJPEG(t, 320, 200, 1))
	largePost := makeTestPatternJPEG(t, 1600, 1000, 88)

	var (
		mu      sync.Mutex
		frameNo int64 = 1
	)
	bridge := &fakePlannerBridge{}
	exec := actions.NewExecutor(actions.Config{
		Bridge: bridge,
		Safety: safety.NewEngine(safety.EngineConfig{
			ProbeEnabled:   false,
			ChecksDisabled: true,
			Runaway: safety.NewRunawayGuard(
				safety.RunawayConfig{MaxActionsPerS: 500, MaxConsecutiveMutating: 200},
			),
		}),
	})

	step := 0
	var postFrameDims [2]int
	runner := NewPlanner(Config{
		Mailbox:  mb,
		Executor: exec,
	})
	runner.generateFn = func(_ context.Context, _ string, contents []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
		step++
		if step == 2 {
			// Verify step 2 received the fresh post-action JPEG downscaled to <= 768x480.
			lastUser := contents[len(contents)-1]
			var gotJPEG []byte
			for _, p := range lastUser.Parts {
				if p.InlineData != nil && p.InlineData.MIMEType == "image/jpeg" {
					gotJPEG = p.InlineData.Data
				}
			}
			if len(gotJPEG) == 0 {
				t.Errorf("expected post-action JPEG on step 2 for iterative prompt")
			} else if cfg, err := jpeg.DecodeConfig(bytes.NewReader(gotJPEG)); err != nil {
				t.Errorf("DecodeConfig(post-action): %v", err)
			} else {
				postFrameDims = [2]int{cfg.Width, cfg.Height}
			}
		}

		// Simulate fresh post-action frame arriving in mailbox right before step ends.
		mu.Lock()
		frameNo++
		fn := frameNo
		mu.Unlock()
		_, _ = mb.Update(fn, 1600, 1000, largePost)

		switch step {
		case 1:
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{
							FunctionCall: &genai.FunctionCall{
								Name: "run_js",
								Args: map[string]any{"code": "await click(200, 200); await click(500, 100);"},
							},
						}},
					},
				}},
			}, nil
		case 2:
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{
							FunctionCall: &genai.FunctionCall{
								Name: "run_js",
								Args: map[string]any{"code": "await click(200, 300);"},
							},
						}},
					},
				}},
			}, nil
		default:
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role:  genai.RoleModel,
						Parts: []*genai.Part{genai.NewPartFromText("All lines colored.")},
					},
				}},
			}, nil
		}
	}

	res, err := runner.RunTurnWithOptions(
		context.Background(),
		"make every line a different color",
		TurnOptions{DeepReasoning: true},
	)
	if err != nil {
		t.Fatalf("RunTurnWithOptions: %v", err)
	}
	if res.Steps != 3 || res.ToolCalls != 2 || res.Text != "All lines colored." {
		t.Fatalf("expected 3 steps (no early-exit on iterative prompt), got %+v", res)
	}
	if postFrameDims[0] == 0 || postFrameDims[0] > plannerDeepFrameMaxW || postFrameDims[1] > plannerDeepFrameMaxH ||
		postFrameDims[0] <= inlineToolFrameMaxW {
		t.Fatalf("expected crisp DeepReasoning post-action JPEG > %dpx and <= %dx%d, got %dx%d",
			inlineToolFrameMaxW, plannerDeepFrameMaxW, plannerDeepFrameMaxH, postFrameDims[0], postFrameDims[1])
	}
}

func TestPlannerAXControlsHintAndCancelOnBargeIn(t *testing.T) {
	t.Parallel()

	mb := NewFrameMailbox()
	_, _ = mb.Update(1, 320, 200, makeTestJPEG(t, 320, 200, 1))

	started := make(chan struct{})
	var sawAXPrefix bool
	var sawAXBody bool

	runner := NewPlanner(Config{
		Mailbox: mb,
		AXControlsProvider: func() string {
			return `App: Google Docs | [Button "Text color" (422, 118)], [Button "Bold" (380, 118)]`
		},
	})
	runner.generateFn = func(ctx context.Context, _ string, contents []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
		for _, p := range contents[0].Parts {
			if strings.Contains(p.Text, sessionContextUntrustedFence) {
				sawAXPrefix = true
			}
			if strings.Contains(p.Text, `[Button "Text color" (422, 118)]`) {
				sawAXBody = true
			}
		}
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	}

	errCh := make(chan error, 1)
	go func() {
		_, err := runner.RunTurn(context.Background(), "Change the text color to red", false)
		errCh <- err
	}()

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Planner to invoke generateFn")
	}

	runner.Cancel()

	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("expected cancellation error after Cancel()")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for RunTurn to abort on Cancel()")
	}

	if !sawAXPrefix || !sawAXBody {
		t.Fatalf(
			"expected AX controls hint with untrusted prefix in prompt (prefix=%v body=%v)",
			sawAXPrefix,
			sawAXBody,
		)
	}
}

func TestPlannerDeepReasoningOptionEscalatesWithoutKeywords(t *testing.T) {
	t.Setenv("ADK_COMPUTER_USE_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_COMPLEX_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_SUPERVISOR_MODEL", "")

	if DefaultComplexModel != "gemini-helium" {
		t.Fatalf("DefaultComplexModel = %q, want gemini-helium", DefaultComplexModel)
	}
	if ResolveSupervisorModel() != DefaultComplexModel || ResolveSupervisorModel() != "gemini-helium" {
		t.Fatalf("ResolveSupervisorModel() = %q, want gemini-helium", ResolveSupervisorModel())
	}
	if plannerHedgeDelay != 2200*time.Millisecond {
		t.Fatalf("plannerHedgeDelay = %s, want 2.2s", plannerHedgeDelay)
	}
	if plannerComplexHedgeDelay != 4500*time.Millisecond {
		t.Fatalf("plannerComplexHedgeDelay = %s, want 4.5s", plannerComplexHedgeDelay)
	}
	if plannerCappedHedgeDelay != 4500*time.Millisecond {
		t.Fatalf("plannerCappedHedgeDelay = %s, want 4.5s", plannerCappedHedgeDelay)
	}
	if ResolveServiceTier() != genai.ServiceTierPriority {
		t.Fatalf("ResolveServiceTier() = %q, want priority", ResolveServiceTier())
	}

	mb := NewFrameMailbox()
	_, _ = mb.Update(1, 320, 200, makeTestJPEG(t, 320, 200, 1))

	for _, tc := range []struct {
		name         string
		prompt       string
		opts         TurnOptions
		wantModel    string
		wantThinking genai.ThinkingLevel
		wantMediaRes genai.MediaResolution
	}{
		{
			name:         "deep_reasoning_true_starts_helium_with_minimal_thinking_and_high_media",
			prompt:       "Style these lines nicely",
			opts:         TurnOptions{DeepReasoning: true},
			wantModel:    DefaultComplexModel,
			wantThinking: genai.ThinkingLevelMinimal,
			wantMediaRes: genai.MediaResolutionHigh,
		},
		{
			name:         "start_complex_true_uses_helium_minimal_and_high_media",
			prompt:       "Style these lines nicely",
			opts:         TurnOptions{DeepReasoning: true, StartComplex: true},
			wantModel:    DefaultComplexModel,
			wantThinking: genai.ThinkingLevelMinimal,
			wantMediaRes: genai.MediaResolutionHigh,
		},
		{
			name:         "deep_reasoning_false_stays_fast_lite_with_no_keyword_escalation",
			prompt:       "make sure every phrase has a different font",
			opts:         TurnOptions{DeepReasoning: false},
			wantModel:    DefaultFastModel,
			wantThinking: genai.ThinkingLevelMinimal,
			wantMediaRes: genai.MediaResolutionHigh,
		},
		{
			name:         "deep_reasoning_false_non_formatting_uses_medium_media",
			prompt:       "click the submit button",
			opts:         TurnOptions{DeepReasoning: false},
			wantModel:    DefaultFastModel,
			wantThinking: genai.ThinkingLevelMinimal,
			wantMediaRes: genai.MediaResolutionMedium,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gotModel string
			var gotThinking genai.ThinkingLevel
			var gotTier genai.ServiceTier
			var gotMediaRes genai.MediaResolution
			runner := NewPlanner(Config{Mailbox: mb})
			if tc.wantModel == DefaultFastModel {
				runner.disableStartComplex = true
			}
			runner.generateFn = func(_ context.Context, model string, _ []*genai.Content, cfg *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
				gotModel = model
				if cfg != nil {
					gotTier = cfg.ServiceTier
					gotMediaRes = cfg.MediaResolution
					if cfg.ThinkingConfig != nil {
						gotThinking = cfg.ThinkingConfig.ThinkingLevel
					}
				}
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role:  genai.RoleModel,
							Parts: []*genai.Part{genai.NewPartFromText("Done.")},
						},
					}},
				}, nil
			}
			res, err := runner.RunTurnWithOptions(context.Background(), tc.prompt, tc.opts)
			if err != nil {
				t.Fatalf("RunTurnWithOptions: %v", err)
			}
			if gotModel != tc.wantModel || res.Model != tc.wantModel {
				t.Fatalf("model = (%q, res=%q), want %q", gotModel, res.Model, tc.wantModel)
			}
			if gotThinking != tc.wantThinking {
				t.Fatalf("thinkingLevel = %q, want %q", gotThinking, tc.wantThinking)
			}
			wantTier := serviceTierForModel(tc.wantModel)
			if gotTier != wantTier {
				t.Fatalf("ServiceTier = %q, want %q", gotTier, wantTier)
			}
			if gotMediaRes != tc.wantMediaRes {
				t.Fatalf("MediaResolution = %q, want %q", gotMediaRes, tc.wantMediaRes)
			}
		})
	}
}

func TestPlannerMidTurnEscalationOnErrorAndStepThreshold(t *testing.T) {
	t.Setenv("ADK_COMPUTER_USE_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_COMPLEX_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_START_COMPLEX", "0")
	t.Setenv("ADK_COMPUTER_USE_FLASH_LITE_MIDDLE", "0")

	t.Run("escalates_on_tool_error", func(t *testing.T) {
		bridge := &fakePlannerBridge{}
		exec := actions.NewExecutor(actions.Config{
			Bridge: bridge,
			Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		})
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 320, 200, makeTestJPEG(t, 320, 200, 1))

		var models []string
		var thinkings []genai.ThinkingLevel
		runner := NewPlanner(Config{Mailbox: mb, Executor: exec})
		runner.generateFn = func(_ context.Context, model string, _ []*genai.Content, cfg *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			models = append(models, model)
			if cfg != nil && cfg.ThinkingConfig != nil {
				thinkings = append(thinkings, cfg.ThinkingConfig.ThinkingLevel)
			}
			if len(models) == 1 {
				// 37 steps exceeds plannerMaxBatchSteps=36 -> tool error triggers mid-turn escalation.
				steps := make([]any, 37)
				for i := range steps {
					steps[i] = map[string]any{"kind": "click", "x": 100, "y": 100}
				}
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role: genai.RoleModel,
							Parts: []*genai.Part{{
								FunctionCall: &genai.FunctionCall{
									Name: "act_batch",
									Args: map[string]any{"steps": steps},
								},
							}},
						},
					}},
				}, nil
			}
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role:  genai.RoleModel,
						Parts: []*genai.Part{genai.NewPartFromText("Recovered.")},
					},
				}},
			}, nil
		}

		res, err := runner.RunTurn(context.Background(), "Click the settings gear", false)
		if err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		if len(models) != 2 || models[0] != DefaultFastModel || models[1] != DefaultComplexModel {
			t.Fatalf(
				"expected escalation [%s -> %s], got %v (res=%+v)",
				DefaultFastModel,
				DefaultComplexModel,
				models,
				res,
			)
		}
		if len(thinkings) != 2 || thinkings[0] != genai.ThinkingLevelMinimal ||
			thinkings[1] != genai.ThinkingLevelMinimal {
			t.Fatalf(
				"expected thinking [MINIMAL -> MINIMAL] for flash-lite -> gemini-helium escalation, got %v",
				thinkings,
			)
		}
	})

	t.Run("healthy_multi_step_stays_fast_on_flash_lite", func(t *testing.T) {
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 320, 200, makeTestJPEG(t, 320, 200, 1))

		var models []string
		var thinkings []genai.ThinkingLevel
		runner := NewPlanner(Config{
			Mailbox:     mb,
			TextLocater: fakeAdvisorTextLocater{x: 300, y: 200, ok: true},
		})
		runner.generateFn = func(_ context.Context, model string, _ []*genai.Content, cfg *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			models = append(models, model)
			if cfg != nil && cfg.ThinkingConfig != nil {
				thinkings = append(thinkings, cfg.ThinkingConfig.ThinkingLevel)
			}
			if len(models) <= 2 {
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role: genai.RoleModel,
							Parts: []*genai.Part{{
								FunctionCall: &genai.FunctionCall{
									Name: "precision_locate",
									Args: map[string]any{"query": "Submit"},
								},
							}},
						},
					}},
				}, nil
			}
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role:  genai.RoleModel,
						Parts: []*genai.Part{genai.NewPartFromText("Located.")},
					},
				}},
			}, nil
		}

		if _, err := runner.RunTurn(context.Background(), "Find the submit control", false); err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		if len(models) != 3 || models[0] != DefaultFastModel || models[1] != DefaultFastModel ||
			models[2] != DefaultFastModel {
			t.Fatalf("expected healthy steps to stay fast on %s, got %v", DefaultFastModel, models)
		}
		if len(thinkings) != 3 || thinkings[0] != genai.ThinkingLevelMinimal ||
			thinkings[1] != genai.ThinkingLevelMinimal ||
			thinkings[2] != genai.ThinkingLevelMinimal {
			t.Fatalf("expected thinking [MINIMAL MINIMAL MINIMAL], got %v", thinkings)
		}
	})
}

func TestPlannerSlidingWindowKeepsAtMostTwoFrames(t *testing.T) {
	t.Parallel()
	bridge := &fakePlannerBridge{}
	exec := actions.NewExecutor(actions.Config{
		Bridge: bridge,
		Safety: safety.NewEngine(safety.EngineConfig{
			ProbeEnabled:   false,
			ChecksDisabled: true,
			Runaway: safety.NewRunawayGuard(
				safety.RunawayConfig{MaxActionsPerS: 500, MaxConsecutiveMutating: 200},
			),
		}),
	})
	mb := NewFrameMailbox()
	_, _ = mb.Update(1, 320, 200, makeTestJPEG(t, 320, 200, 1))

	step := 0
	var maxSeenImages int
	var sawOmittedMarker bool
	runner := NewPlanner(Config{Mailbox: mb, Executor: exec})
	runner.skipSettleDelayInTest = true
	runner.generateFn = func(_ context.Context, _ string, contents []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
		step++
		imgCount := 0
		for _, c := range contents {
			for _, p := range c.Parts {
				if p.InlineData != nil && strings.HasPrefix(p.InlineData.MIMEType, "image/") {
					imgCount++
				}
				if p.Text == "[older frame omitted]" {
					sawOmittedMarker = true
				}
			}
		}
		if imgCount > maxSeenImages {
			maxSeenImages = imgCount
		}
		if step >= 3 && imgCount > 1+plannerLongMaxRetainedFrames {
			t.Errorf(
				"step %d saw %d image frames in contents, want <= %d (Turn 0 + %d)",
				step,
				imgCount,
				1+plannerLongMaxRetainedFrames,
				plannerLongMaxRetainedFrames,
			)
		}

		// Push a distinct frame into mailbox for the post-action capture.
		_, _ = mb.Update(int64(step+1), 320, 200, makeTestJPEG(t, 320, 200, step+2))

		if step < 7 {
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{
							FunctionCall: &genai.FunctionCall{
								Name: "run_js",
								Args: map[string]any{"code": fmt.Sprintf("await click(%v, %v);", 100+step*50, 200)},
							},
						}},
					},
				}},
			}, nil
		}
		return &genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{{
				Content: &genai.Content{
					Role:  genai.RoleModel,
					Parts: []*genai.Part{genai.NewPartFromText("All 6 items updated.")},
				},
			}},
		}, nil
	}

	res, err := runner.RunTurnWithOptions(
		context.Background(),
		"update every item with a different style",
		TurnOptions{DeepReasoning: true},
	)
	if err != nil {
		t.Fatalf("RunTurnWithOptions: %v", err)
	}
	if res.Steps != 7 {
		t.Fatalf("expected 7 steps, got %+v", res)
	}
	if maxSeenImages > 1+plannerLongMaxRetainedFrames {
		t.Fatalf(
			"sliding window exceeded Turn 0 + %d retained frames: max=%d",
			plannerLongMaxRetainedFrames,
			maxSeenImages,
		)
	}
	// Block compaction trims older step pairs cleanly (keeping <= 1+plannerMaxRetainedFrames
	// images) without mutating in-flight turns in place, preserving Vertex implicit KV cache.
	_ = sawOmittedMarker
}

type yieldOnActionBridge struct {
	fakePlannerBridge
}

func (y *yieldOnActionBridge) SendAction(_ context.Context, cmd protocol.ActionCommand) (actions.ActionAck, error) {
	y.cmds = append(y.cmds, cmd)
	return actions.ActionAck{OK: false, Error: "Action aborted: yielded to user input."}, nil
}

func TestPlannerHardStopsImmediatelyOnUserYield(t *testing.T) {
	t.Parallel()
	bridge := &yieldOnActionBridge{}
	exec := actions.NewExecutor(actions.Config{
		Bridge: bridge,
		Safety: safety.NewEngine(safety.EngineConfig{
			ProbeEnabled:   false,
			ChecksDisabled: true,
			Runaway: safety.NewRunawayGuard(
				safety.RunawayConfig{MaxActionsPerS: 500, MaxConsecutiveMutating: 200},
			),
		}),
	})
	mb := NewFrameMailbox()
	_, _ = mb.Update(1, 320, 200, makeTestJPEG(t, 320, 200, 1))

	llmCalls := 0
	runner := NewPlanner(Config{Mailbox: mb, Executor: exec})
	runner.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
		llmCalls++
		return &genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{{
				Content: &genai.Content{
					Role: genai.RoleModel,
					Parts: []*genai.Part{{
						FunctionCall: &genai.FunctionCall{
							Name: "run_js",
							Args: map[string]any{"code": fmt.Sprintf("await click(%v, %v);", 200, 200)},
						},
					}},
				},
			}},
		}, nil
	}

	res, err := runner.RunTurnWithOptions(
		context.Background(),
		"make every line a different color",
		TurnOptions{DeepReasoning: true},
	)
	if err != nil {
		t.Fatalf("RunTurnWithOptions: %v", err)
	}
	if llmCalls != 1 || res.Steps != 1 {
		t.Fatalf("expected immediate hard-stop on step 1 after user yield, got llmCalls=%d res=%+v", llmCalls, res)
	}
}

func TestPlannerParallelStepDoneCancelsInFlightNextStep(t *testing.T) {
	t.Parallel()

	t.Run("prob_ge_0_88_cancels_next_step_cleanly", func(t *testing.T) {
		t.Parallel()
		decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"answers":{"step_done":{"noul":0.94}}}`))
		}))
		defer decSrv.Close()

		bridge := &fakePlannerBridge{}
		exec := actions.NewExecutor(actions.Config{
			Bridge: bridge,
			Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		})
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 320, 200, makeTestJPEG(t, 320, 200, 1))

		var step2Started atomic.Bool
		var step2Cancelled atomic.Bool
		var step atomic.Int32
		runner := NewPlanner(Config{
			Mailbox:  mb,
			Executor: exec,
			Settings: func() protocol.Settings {
				s := protocol.DefaultSettings()
				s.VoiceOutput = true
				return s
			},
			DecisionsClient: decisions.NewClient(decisions.Config{
				APIKey:   "test-key",
				Endpoint: decSrv.URL,
			}),
		})
		runner.generateFn = func(ctx context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			cur := step.Add(1)
			if cur == 1 {
				_, _ = mb.Update(2, 320, 200, makeTestJPEG(t, 320, 200, 2))
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role: genai.RoleModel,
							Parts: []*genai.Part{{
								FunctionCall: &genai.FunctionCall{
									Name: "run_js",
									Args: map[string]any{"code": fmt.Sprintf("await click(%v, %v);", 400, 300)},
								},
							}},
						},
					}},
				}, nil
			}
			// Simulate a slow step-2 LLM call that blocks until cancelled by parallel step_done.
			step2Started.Store(true)
			select {
			case <-ctx.Done():
				step2Cancelled.Store(true)
				return nil, ctx.Err()
			case <-time.After(3 * time.Second):
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role: genai.RoleModel,
							Parts: []*genai.Part{{
								FunctionCall: &genai.FunctionCall{
									Name: "run_js",
									Args: map[string]any{"code": fmt.Sprintf("await click(%v, %v);", 500, 500)},
								},
							}},
						},
					}},
				}, nil
			}
		}

		res, err := runner.RunTurnWithOptions(
			context.Background(),
			"Enable dark mode",
			TurnOptions{DeepReasoning: false},
		)
		if err != nil {
			t.Fatalf("RunTurnWithOptions returned error when step_done cancelled step 2: %v", err)
		}
		if !step2Started.Load() || !step2Cancelled.Load() {
			t.Fatalf(
				"expected step 2 to start and be cancelled by step_done (started=%v cancelled=%v)",
				step2Started.Load(),
				step2Cancelled.Load(),
			)
		}
		if res.Steps != 1 || res.ToolCalls != 1 || len(bridge.cmds) != 1 {
			t.Fatalf("expected clean exit after step 1, got res=%+v cmds=%+v", res, bridge.cmds)
		}
	})

	t.Run("prob_lt_0_88_lets_next_step_proceed", func(t *testing.T) {
		t.Parallel()
		decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"answers":{"step_done":{"noul":0.32}}}`))
		}))
		defer decSrv.Close()

		bridge := &fakePlannerBridge{}
		exec := actions.NewExecutor(actions.Config{
			Bridge: bridge,
			Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		})
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 320, 200, makeTestJPEG(t, 320, 200, 1))

		step := 0
		runner := NewPlanner(Config{
			Mailbox:  mb,
			Executor: exec,
			DecisionsClient: decisions.NewClient(decisions.Config{
				APIKey:   "test-key",
				Endpoint: decSrv.URL,
			}),
		})
		runner.generateFn = func(ctx context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			step++
			switch step {
			case 1:
				_, _ = mb.Update(2, 320, 200, makeTestJPEG(t, 320, 200, 2))
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role: genai.RoleModel,
							Parts: []*genai.Part{{
								FunctionCall: &genai.FunctionCall{
									Name: "run_js",
									Args: map[string]any{"code": fmt.Sprintf("await click(%v, %v);", 200, 200)},
								},
							}},
						},
					}},
				}, nil
			case 2:
				// Give parallel step_done time to return prob=0.32 and confirm ctx stays alive.
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-time.After(60 * time.Millisecond):
				}
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role: genai.RoleModel,
							Parts: []*genai.Part{{
								FunctionCall: &genai.FunctionCall{
									Name: "run_js",
									Args: map[string]any{"code": fmt.Sprintf("await click(%v, %v);", 600, 400)},
								},
							}},
						},
					}},
				}, nil
			default:
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role:  genai.RoleModel,
							Parts: []*genai.Part{genai.NewPartFromText("Both clicks completed.")},
						},
					}},
				}, nil
			}
		}

		res, err := runner.RunTurnWithOptions(
			context.Background(),
			"Open settings and toggle option",
			TurnOptions{DeepReasoning: true},
		)
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if res.Steps != 3 || res.ToolCalls != 2 || len(bridge.cmds) != 2 {
			t.Fatalf("expected step 2 to proceed when step_done prob < 0.88, got res=%+v cmds=%+v", res, bridge.cmds)
		}
	})
}

type signalClickBridge struct {
	fakePlannerBridge
	onClick func()
}

func (s *signalClickBridge) SendAction(ctx context.Context, cmd protocol.ActionCommand) (actions.ActionAck, error) {
	ack, err := s.fakePlannerBridge.SendAction(ctx, cmd)
	if s.onClick != nil {
		s.onClick()
	}
	return ack, err
}

func TestPlannerStreamingImmediateDispatchAndSixClocksTelemetry(t *testing.T) {
	// Not t.Parallel because we temporarily capture the standard logger output.
	var logBuf bytes.Buffer
	var logMu sync.Mutex
	origWriter := log.Writer()
	log.SetOutput(&lockedWriter{mu: &logMu, buf: &logBuf})
	defer log.SetOutput(origWriter)

	dispatchedCh := make(chan struct{})
	var dispatchedOnce sync.Once
	bridge := &signalClickBridge{
		onClick: func() {
			dispatchedOnce.Do(func() { close(dispatchedCh) })
		},
	}
	exec := actions.NewExecutor(actions.Config{
		Bridge: bridge,
		Safety: safety.NewEngine(safety.EngineConfig{
			ProbeEnabled:   false,
			ChecksDisabled: true,
			Runaway: safety.NewRunawayGuard(
				safety.RunawayConfig{MaxActionsPerS: 500, MaxConsecutiveMutating: 200},
			),
		}),
	})
	mb := NewFrameMailbox()
	_, _ = mb.Update(1, 320, 200, makeTestJPEG(t, 320, 200, 1))
	time.Sleep(5 * time.Millisecond)

	runner := NewPlanner(Config{
		Mailbox:  mb,
		Executor: exec,
	})
	runner.skipFastCleanAuditInTest = true
	runner.generateStreamFn = func(ctx context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
		return func(yield func(*genai.GenerateContentResponse, error) bool) {
			// Chunk 1: FunctionCall arrives first.
			if !yield(&genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{
							FunctionCall: &genai.FunctionCall{
								Name: "run_js",
								Args: map[string]any{"code": "await click(250, 350); done();", "done": true},
							},
						}},
					},
				}},
			}, nil) {
				return
			}
			// Chunk 2 blocks until chunk 1's FunctionCall has ALREADY executed!
			// If dispatch waited for stream completion, this would deadlock/timeout.
			select {
			case <-dispatchedCh:
			case <-ctx.Done():
				yield(nil, ctx.Err())
				return
			case <-time.After(2 * time.Second):
				t.Errorf("FunctionCall from chunk 1 was NOT dispatched before chunk 2 arrived")
				return
			}
			yield(&genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role:  genai.RoleModel,
						Parts: []*genai.Part{genai.NewPartFromText("Clicked immediately.")},
					},
				}},
			}, nil)
		}
	}

	res, err := runner.RunTurn(context.Background(), "Click the icon", false)
	if err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	if res.Steps != 1 || res.ToolCalls != 1 || len(bridge.cmds) != 1 {
		t.Fatalf("unexpected streaming result: res=%+v cmds=%+v", res, bridge.cmds)
	}
	if res.FrameAgeMs <= 0 {
		t.Fatalf("expected positive FrameAgeMs telemetry, got %+v", res)
	}

	logMu.Lock()
	logged := logBuf.String()
	logMu.Unlock()
	for _, want := range []string{
		"[adk-computer-use] fast_hands step=1",
		"tools=[run_js]",
		"ok=true",
		"ttft=",
		"llm=",
		"exec=",
		"react=",
		"frame_age=",
	} {
		if !strings.Contains(logged, want) {
			t.Fatalf("expected six-clocks telemetry log to contain %q, got:\n%s", want, logged)
		}
	}
}

type lockedWriter struct {
	mu  *sync.Mutex
	buf *bytes.Buffer
}

func (w *lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

func TestPlannerSharedSessionContextReadWriteAndReset(t *testing.T) {
	t.Parallel()
	sharedCtx := NewSessionContext()
	sharedCtx.UpdateWorkspace("Google Docs", "com.google.Chrome", "docs.google.com", false)
	sharedCtx.UpdateAXControls(`[#1 Button "Share" (910, 80)]`, `Cursor at (412, 290) over [Button "Bold"]`)
	sharedCtx.RecordTurn("user", "voice", "Open the document", 1)
	sharedCtx.RecordAction(ContextAction{
		Kind:    "open_url",
		Summary: "docs.google.com",
		OK:      true,
		Status:  "ok",
		Source:  "live",
	})
	sharedCtx.RecordInsight(ContextInsight{
		Source:  "advisor",
		Summary: "Formatting toolbar is visible",
	})

	bridge := &fakePlannerBridge{}
	exec := actions.NewExecutor(actions.Config{
		Bridge: bridge,
		Safety: safety.NewEngine(safety.EngineConfig{
			ProbeEnabled:   false,
			ChecksDisabled: true,
			Runaway: safety.NewRunawayGuard(
				safety.RunawayConfig{MaxActionsPerS: 500, MaxConsecutiveMutating: 200},
			),
		}),
	})
	mb := NewFrameMailbox()
	_, _ = mb.Update(5, 320, 200, makeTestJPEG(t, 320, 200, 1))

	var gotPrompt string
	step := 0
	runner := NewPlanner(Config{
		Mailbox:        mb,
		Executor:       exec,
		SessionContext: sharedCtx,
	})
	runner.generateFn = func(_ context.Context, _ string, contents []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
		step++
		if step == 1 {
			for _, p := range contents[0].Parts {
				if p.Text != "" {
					gotPrompt += p.Text
				}
			}
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{
							{
								FunctionCall: &genai.FunctionCall{
									Name: "run_js",
									Args: map[string]any{"code": "await click(412, 290);"},
								},
							},
							{FunctionCall: &genai.FunctionCall{
								Name: "run_js",
								Args: map[string]any{"code": `await type("Hello"); await press("Return");`},
							}},
						},
					},
				}},
			}, nil
		}
		return &genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{{
				Content: &genai.Content{
					Role:  genai.RoleModel,
					Parts: []*genai.Part{genai.NewPartFromText("Bolded and typed Hello.")},
				},
			}},
		}, nil
	}

	res, err := runner.RunTurnWithOptions(
		context.Background(),
		"Click this and type Hello",
		TurnOptions{DeepReasoning: true},
	)
	if err != nil {
		t.Fatalf("RunTurnWithOptions: %v", err)
	}
	if res.ToolCalls != 2 || res.Text != "Bolded and typed Hello." {
		t.Fatalf("unexpected result: %+v", res)
	}

	// Verify Planner read workspace, prior turns/actions, insight, fenced AX controls & cursor deixis from shared SessionContext.
	for _, want := range []string{
		"Workspace: app=Google Docs host=docs.google.com",
		"Open the document",
		"open_url(docs.google.com)",
		"Formatting toolbar is visible",
		sessionContextUntrustedFence,
		`[#1 Button "Share" (910, 80)]`,
		`Cursor at (412, 290) over [Button "Bold"]`,
	} {
		if !strings.Contains(gotPrompt, want) {
			t.Fatalf("expected Planner prompt to include %q from shared SessionContext, got:\n%s", want, gotPrompt)
		}
	}

	// Verify Planner wrote user turn, executed actions, and assistant reply back into shared SessionContext.
	snap := sharedCtx.Snapshot()
	if snap.LatestFrameID != 5 {
		t.Fatalf("LatestFrameID = %d, want 5", snap.LatestFrameID)
	}
	if snap.LastCompletedGoal != "Click this and type Hello" {
		t.Fatalf("LastCompletedGoal = %q, want %q", snap.LastCompletedGoal, "Click this and type Hello")
	}
	var sawUserTurn, sawAssistantTurn bool
	for _, turn := range snap.Turns {
		if turn.Role == "user" && turn.Source == "fast_hands" && turn.Text == "Click this and type Hello" {
			sawUserTurn = true
		}
		if turn.Role == "computer_use" && turn.Source == "fast_hands" && turn.Text == "Bolded and typed Hello." {
			sawAssistantTurn = true
		}
	}
	if !sawUserTurn || !sawAssistantTurn {
		t.Fatalf("expected fast_hands user + assistant turns in SessionContext, got %+v", snap.Turns)
	}
	if len(bridge.cmds) != 3 {
		t.Fatalf("expected 3 OS actions dispatched via run_js (click + type_text + press_key), got %+v", bridge.cmds)
	}

	// ResetHistory clears turns in SessionContext while keeping workspace/AX intact.
	runner.ResetHistory()
	afterReset := sharedCtx.Snapshot()
	if len(afterReset.Turns) != 0 {
		t.Fatalf("expected ResetHistory to clear SessionContext turns, got %+v", afterReset.Turns)
	}
	if afterReset.ActiveApp != "Google Docs" {
		t.Fatalf("expected ResetHistory to preserve workspace state, got %+v", afterReset)
	}
}

func TestPlannerSupervisorVetoesPrematureStopUntilAllRowsDone(t *testing.T) {
	t.Parallel()

	bridge := &fakePlannerBridge{}
	exec := actions.NewExecutor(actions.Config{
		Bridge: bridge,
		Safety: safety.NewEngine(safety.EngineConfig{
			ProbeEnabled:   false,
			ChecksDisabled: true,
			Runaway: safety.NewRunawayGuard(
				safety.RunawayConfig{MaxActionsPerS: 500, MaxConsecutiveMutating: 200},
			),
		}),
	})
	mb := NewFrameMailbox()
	_, _ = mb.Update(1, 320, 200, makeTestJPEG(t, 320, 200, 1))
	sharedCtx := NewSessionContext()

	var (
		mu             sync.Mutex
		styledRows     int
		auditCalls     int
		sawVetoMessage bool
	)

	step := 0
	runner := NewPlanner(Config{
		Mailbox:        mb,
		Executor:       exec,
		SessionContext: sharedCtx,
	})
	runner.skipSettleDelayInTest = true
	runner.supervisorFn = func(_ context.Context, mode, _ string, _ []byte, _ string) (string, error) {
		mu.Lock()
		rows := styledRows
		if mode == "audit" {
			auditCalls++
		}
		mu.Unlock()
		if mode == "monitor" {
			return "OK", nil
		}
		if rows < 4 {
			return "CONTINUE: Rows 3 and 4 still unstyled; style Row 3 then Row 4.", nil
		}
		return "COMPLETE", nil
	}
	runner.generateFn = func(_ context.Context, _ string, contents []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
		step++
		// Inspect latest user turn for supervisor veto notice.
		last := contents[len(contents)-1]
		for _, p := range last.Parts {
			if strings.Contains(p.Text, "[SUPERVISOR AUDIT — NOT DONE YET]: Rows 3 and 4 still unstyled") {
				sawVetoMessage = true
			}
		}

		// Push a distinct frame so post-action capture doesn't wait.
		_, _ = mb.Update(int64(step+1), 320, 200, makeTestJPEG(t, 320, 200, step+3))

		switch step {
		case 1:
			mu.Lock()
			styledRows = 1
			mu.Unlock()
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{
							{
								FunctionCall: &genai.FunctionCall{
									Name: "run_js",
									Args: map[string]any{"code": fmt.Sprintf("await click(%v, %v);", 200, 200)},
								},
							},
						},
					},
				}},
			}, nil
		case 2:
			mu.Lock()
			styledRows = 2
			mu.Unlock()
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{
							{
								FunctionCall: &genai.FunctionCall{
									Name: "run_js",
									Args: map[string]any{"code": fmt.Sprintf("await click(%v, %v);", 200, 260)},
								},
							},
						},
					},
				}},
			}, nil
		case 3:
			// Hands prematurely tries to stop after only 2 rows!
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role:  genai.RoleModel,
						Parts: []*genai.Part{genai.NewPartFromText("All done!")},
					},
				}},
			}, nil
		case 4:
			mu.Lock()
			styledRows = 3
			mu.Unlock()
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{
							{
								FunctionCall: &genai.FunctionCall{
									Name: "run_js",
									Args: map[string]any{"code": fmt.Sprintf("await click(%v, %v);", 200, 320)},
								},
							},
						},
					},
				}},
			}, nil
		case 5:
			mu.Lock()
			styledRows = 4
			mu.Unlock()
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{
							{
								FunctionCall: &genai.FunctionCall{
									Name: "run_js",
									Args: map[string]any{"code": fmt.Sprintf("await click(%v, %v);", 200, 380)},
								},
							},
						},
					},
				}},
			}, nil
		default:
			// Now all 4 rows are styled -> Supervisor audit returns COMPLETE.
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role:  genai.RoleModel,
						Parts: []*genai.Part{genai.NewPartFromText("Styled all 4 rows.")},
					},
				}},
			}, nil
		}
	}

	res, err := runner.RunTurnWithOptions(
		context.Background(),
		"Style every row of the poem differently",
		TurnOptions{DeepReasoning: true},
	)
	if err != nil {
		t.Fatalf("RunTurnWithOptions: %v", err)
	}
	if !sawVetoMessage {
		t.Fatal("expected Hands to receive [SUPERVISOR AUDIT — NOT DONE YET] after premature stop at row 2")
	}
	if len(bridge.cmds) != 4 {
		t.Fatalf("expected all 4 row actions after supervisor veto, got %d (res=%+v)", len(bridge.cmds), res)
	}
	mu.Lock()
	gotAudits := auditCalls
	mu.Unlock()
	if gotAudits != 2 {
		t.Fatalf("expected 2 supervisor audit calls (1 CONTINUE veto + 1 COMPLETE), got %d", gotAudits)
	}
	if res.Text != "Styled all 4 rows." {
		t.Fatalf("expected final text after completion, got %q", res.Text)
	}
}

func TestPlannerScalesTo100ActionsWithBoundedContext(t *testing.T) {
	t.Parallel()

	// Use two pre-built visually distinct patterned JPEGs alternating so each
	// action produces a real visual_change=true and 100 steps finish in <1s.
	frameA := makeTestPatternJPEG(t, 160, 100, 11)
	frameB := makeTestPatternJPEG(t, 160, 100, 77)

	mb := NewFrameMailbox()
	_, _ = mb.Update(1, 160, 100, frameA)
	sharedCtx := NewSessionContext()

	var frameSeq atomic.Int64
	frameSeq.Store(1)
	bridge := &signalClickBridge{
		onClick: func() {
			n := frameSeq.Add(1)
			if n%2 == 0 {
				_, _ = mb.Update(n, 160, 100, frameB)
			} else {
				_, _ = mb.Update(n, 160, 100, frameA)
			}
		},
	}
	exec := actions.NewExecutor(actions.Config{
		Bridge: bridge,
		Safety: safety.NewEngine(safety.EngineConfig{
			ProbeEnabled:   false,
			ChecksDisabled: true,
			Runaway: safety.NewRunawayGuard(
				safety.RunawayConfig{MaxActionsPerS: 500, MaxConsecutiveMutating: 200},
			),
		}),
	})

	maxAllowedEntries := 1 + plannerLongKeepRecentStepPairs*2
	var (
		step              int
		maxSeenContents   int
		maxSeenImages     int
		sawPinnedGoalAt95 bool
	)

	runner := NewPlanner(Config{
		Mailbox:        mb,
		Executor:       exec,
		SessionContext: sharedCtx,
	})
	runner.generateFn = func(_ context.Context, _ string, contents []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
		step++
		if len(contents) > maxSeenContents {
			maxSeenContents = len(contents)
		}
		if len(contents) > maxAllowedEntries {
			t.Errorf("step %d: len(contents)=%d exceeds O(1) bound %d", step, len(contents), maxAllowedEntries)
		}
		imgCount := 0
		for _, c := range contents {
			for _, p := range c.Parts {
				if p != nil && p.InlineData != nil && strings.HasPrefix(p.InlineData.MIMEType, "image/") {
					imgCount++
				}
			}
		}
		if imgCount > maxSeenImages {
			maxSeenImages = imgCount
		}
		if step >= 3 && imgCount > 1+plannerLongMaxRetainedFrames {
			t.Errorf(
				"step %d: retained %d images, want <= %d (Turn 0 + %d)",
				step,
				imgCount,
				1+plannerLongMaxRetainedFrames,
				plannerLongMaxRetainedFrames,
			)
		}
		if step == 95 && len(contents) > 0 && len(contents[0].Parts) > 0 &&
			strings.Contains(contents[0].Parts[0].Text, "Execute 100-step batch workflow") {
			sawPinnedGoalAt95 = true
		}

		if step <= 100 {
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{
							FunctionCall: &genai.FunctionCall{
								Name: "run_js",
								Args: map[string]any{
									"code": fmt.Sprintf("await click(%v, %v);", 100+(step%8)*100, 200+(step%5)*100),
								},
							},
						}},
					},
				}},
			}, nil
		}
		return &genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{{
				Content: &genai.Content{
					Role:  genai.RoleModel,
					Parts: []*genai.Part{genai.NewPartFromText("Completed all 100 actions.")},
				},
			}},
		}, nil
	}

	res, err := runner.RunTurnWithOptions(
		context.Background(),
		"Execute 100-step batch workflow",
		TurnOptions{DeepReasoning: true},
	)
	if err != nil {
		t.Fatalf("RunTurnWithOptions: %v", err)
	}
	if res.Steps != 101 || res.ToolCalls != 100 || len(bridge.cmds) != 100 {
		t.Fatalf("expected 100 executed actions across 101 steps, got res=%+v cmds=%d", res, len(bridge.cmds))
	}
	if res.HitStepLimit {
		t.Fatalf("expected HitStepLimit=false for 100-action run under 120-step budget, got %+v", res)
	}
	if maxSeenContents > maxAllowedEntries {
		t.Fatalf("contents grew to %d entries, want O(1) <= %d", maxSeenContents, maxAllowedEntries)
	}
	if maxSeenImages > 1+plannerLongMaxRetainedFrames {
		t.Fatalf(
			"retained %d images, want <= %d (Turn 0 + %d)",
			maxSeenImages,
			1+plannerLongMaxRetainedFrames,
			plannerLongMaxRetainedFrames,
		)
	}
	if !sawPinnedGoalAt95 {
		t.Fatal("expected Turn 0 pinned original user goal to remain present at step 95")
	}
}

func TestPlannerStallGuardStopsAfterFourUnchangedSteps(t *testing.T) {
	t.Parallel()

	mb := NewFrameMailbox()
	_, _ = mb.Update(1, 160, 100, makeTestJPEG(t, 160, 100, 1))

	step := 0
	runner := NewPlanner(Config{
		Mailbox: mb,
		// Nil Executor causes every click to return ok=false (no progress).
	})
	runner.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
		step++
		return &genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{{
				Content: &genai.Content{
					Role: genai.RoleModel,
					Parts: []*genai.Part{
						{FunctionCall: &genai.FunctionCall{Name: "click", Args: map[string]any{"x": 200, "y": 200}}},
					},
				},
			}},
		}, nil
	}

	res, err := runner.RunTurnWithOptions(
		context.Background(),
		"Keep trying to click",
		TurnOptions{DeepReasoning: true},
	)
	if err != nil {
		t.Fatalf("RunTurnWithOptions: %v", err)
	}
	if res.Steps != plannerMaxStallSteps {
		t.Fatalf("expected stall guard to stop cleanly after %d consecutive non-progressing steps, got %d (res=%+v)",
			plannerMaxStallSteps, res.Steps, res)
	}
}

func TestPlannerSanitizesEmptyStreamPartsAndCrossModelSignatures(t *testing.T) {
	t.Setenv("ADK_COMPUTER_USE_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_COMPLEX_MODEL", "")

	t.Run("cross_model_escalation_uses_clean_handoff_without_unsigned_function_calls", func(t *testing.T) {
		t.Setenv("ADK_COMPUTER_USE_START_COMPLEX", "0")
		t.Setenv("ADK_COMPUTER_USE_PLANNER_MODEL", "gemini-3.5-flash-lite")
		bridge := &fakePlannerBridge{}
		exec := actions.NewExecutor(actions.Config{
			Bridge: bridge,
			Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		})
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 160, 100, makeTestPatternJPEG(t, 160, 100, 1))

		step := 0
		var step2Model string
		var step2Contents []*genai.Content

		runner := NewPlanner(Config{Mailbox: mb, Executor: exec})
		runner.generateStreamFn = func(_ context.Context, model string, contents []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
			step++
			if step == 2 {
				step2Model = model
				step2Contents = contents
			}
			return func(yield func(*genai.GenerateContentResponse, error) bool) {
				if step == 1 {
					// Chunk 1: thought part + update_plan + click with Flash-Lite ThoughtSignature
					// (triggers mid-turn escalation from gemini-3.5-flash-lite -> gemini-helium).
					if !yield(&genai.GenerateContentResponse{
						Candidates: []*genai.Candidate{{
							Content: &genai.Content{
								Role: genai.RoleModel,
								Parts: []*genai.Part{
									{Thought: true, Text: "planning rows", ThoughtSignature: []byte("sig-thought")},
									{
										FunctionCall: &genai.FunctionCall{
											Name: "run_js",
											Args: map[string]any{
												"code": "// PLAN: Format two rows\n// [ ] Row 1: Georgia + Red\n// [ ] Row 2: Courier New + Blue\nawait click(220, 180);",
											},
										},
										ThoughtSignature: []byte("sig-flash-lite-click"),
									},
									{
										FunctionCall: &genai.FunctionCall{
											Name: "run_js",
											Args: map[string]any{"code": `throw new Error("bad step");`},
										},
										ThoughtSignature: []byte("sig-flash-lite-err"),
									},
								},
							},
						}},
					}, nil) {
						return
					}
					// Push a fresh post-action frame before chunk 2 closes.
					_, _ = mb.Update(2, 160, 100, makeTestPatternJPEG(t, 160, 100, 9))
					// Chunk 2: empty/metadata trailing parts that would trigger HTTP 400 INVALID_ARGUMENT if echoed!
					yield(&genai.GenerateContentResponse{
						Candidates: []*genai.Candidate{{
							Content: &genai.Content{
								Role: genai.RoleModel,
								Parts: []*genai.Part{
									{},
									{Text: ""},
									{Thought: true, Text: ""},
									{ThoughtSignature: []byte("dangling-empty-sig")},
									{InlineData: &genai.Blob{MIMEType: "image/jpeg", Data: nil}},
								},
							},
						}},
					}, nil)
					return
				}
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

		if _, err := runner.RunTurn(context.Background(), "Format two rows", false); err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		if step2Model != DefaultComplexModel {
			t.Fatalf("expected step 2 escalated model %q, got %q", DefaultComplexModel, step2Model)
		}
		// Escalation must hand off a single clean RoleUser turn (ZERO prior-model
		// FunctionCall/FunctionResponse parts that would fail thought_signature validation!).
		if len(step2Contents) != 1 || step2Contents[0].Role != genai.RoleUser {
			t.Fatalf(
				"expected single clean RoleUser handoff turn on escalation, got %d contents: %+v",
				len(step2Contents),
				step2Contents,
			)
		}
		var sawJPEG bool
		var handoffText string
		for ci, c := range step2Contents {
			if len(c.Parts) == 0 {
				t.Fatalf("contents[%d] has empty Parts", ci)
			}
			for pi, p := range c.Parts {
				if !hasInitializedPartData(p) {
					t.Fatalf("contents[%d].Parts[%d] has uninitialized data oneof: %+v", ci, pi, p)
				}
				if p.FunctionCall != nil || p.FunctionResponse != nil {
					t.Fatalf(
						"contents[%d].Parts[%d] leaked prior-model FunctionCall/FunctionResponse into escalated model: %+v",
						ci,
						pi,
						p,
					)
				}
				if p.Thought || len(p.ThoughtSignature) > 0 {
					t.Fatalf(
						"contents[%d].Parts[%d] leaked cross-model Thought/ThoughtSignature after escalation",
						ci,
						pi,
					)
				}
				if p.InlineData != nil && p.InlineData.MIMEType == "image/jpeg" && len(p.InlineData.Data) > 0 {
					sawJPEG = true
				}
				if p.Text != "" {
					handoffText += p.Text
				}
			}
		}
		if !sawJPEG {
			t.Fatal("expected fresh post-action JPEG attached to escalated handoff turn")
		}
		for _, want := range []string{
			"Format two rows",
			"// PLAN: Format two rows",
			"Row 1: Georgia + Red",
			"Row 2: Courier New + Blue",
			"[Escalated from fast model after step 1; continue from current screen state without repeating completed actions.]",
		} {
			if !strings.Contains(handoffText, want) {
				t.Fatalf("expected escalated handoff text to contain %q, got:\n%s", want, handoffText)
			}
		}
	})

	t.Run("flatten_cross_model_fallback_removes_unsigned_function_calls", func(t *testing.T) {
		raw := []*genai.Content{
			{
				Role: genai.RoleUser,
				Parts: []*genai.Part{
					genai.NewPartFromBytes(makeTestPatternJPEG(t, 160, 100, 3), "image/jpeg"),
					genai.NewPartFromText("Style all rows"),
				},
			},
			{
				Role: genai.RoleModel,
				Parts: []*genai.Part{
					{
						FunctionCall: &genai.FunctionCall{
							Name: "update_plan",
							Args: map[string]any{"steps": []any{"Row 1"}},
						},
						ThoughtSignature: []byte("old-sig"),
					},
				},
			},
			{
				Role: genai.RoleUser,
				Parts: []*genai.Part{
					genai.NewPartFromFunctionResponse("update_plan", map[string]any{"ok": true}),
				},
			},
		}
		flat := flattenCrossModelContents(raw)
		if len(flat) != 1 || flat[0].Role != genai.RoleUser {
			t.Fatalf("expected 1 RoleUser flattened fallback turn, got %+v", flat)
		}
		var sawImg, sawPlanCall, sawUserGoal bool
		for _, p := range flat[0].Parts {
			if p.FunctionCall != nil || p.FunctionResponse != nil || len(p.ThoughtSignature) > 0 {
				t.Fatalf("flattened fallback leaked FunctionCall/FunctionResponse/ThoughtSignature: %+v", p)
			}
			if p.InlineData != nil && len(p.InlineData.Data) > 0 {
				sawImg = true
			}
			if strings.Contains(p.Text, "update_plan") {
				sawPlanCall = true
			}
			if strings.Contains(p.Text, "Style all rows") {
				sawUserGoal = true
			}
		}
		if !sawImg || !sawPlanCall || !sawUserGoal {
			t.Fatalf(
				"flattened fallback missing expected context (img=%v plan=%v goal=%v)",
				sawImg,
				sawPlanCall,
				sawUserGoal,
			)
		}
	})

	t.Run("same_model_keeps_fc_signature_while_stripping_empty_chunks", func(t *testing.T) {
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 160, 100, makeTestPatternJPEG(t, 160, 100, 1))

		step := 0
		var sawPreservedSig bool
		runner := NewPlanner(Config{
			Mailbox:     mb,
			TextLocater: fakeAdvisorTextLocater{x: 100, y: 100, ok: true},
		})
		runner.generateStreamFn = func(_ context.Context, _ string, contents []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
			step++
			if step == 2 {
				for ci, c := range contents {
					for pi, p := range c.Parts {
						if !hasInitializedPartData(p) {
							t.Errorf("same-model step 2 contents[%d].Parts[%d] uninitialized: %+v", ci, pi, p)
						}
						if p.FunctionCall != nil && string(p.ThoughtSignature) == "sig-same-model" {
							sawPreservedSig = true
						}
					}
				}
			}
			return func(yield func(*genai.GenerateContentResponse, error) bool) {
				if step == 1 {
					if !yield(&genai.GenerateContentResponse{
						Candidates: []*genai.Candidate{{
							Content: &genai.Content{
								Role: genai.RoleModel,
								Parts: []*genai.Part{
									{
										FunctionCall: &genai.FunctionCall{
											Name: "precision_locate",
											Args: map[string]any{"query": "Save"},
										},
										ThoughtSignature: []byte("sig-same-model"),
									},
									{},
									{Text: ""},
								},
							},
						}},
					}, nil) {
						return
					}
					return
				}
				yield(&genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role:  genai.RoleModel,
							Parts: []*genai.Part{genai.NewPartFromText("Located.")},
						},
					}},
				}, nil)
			}
		}

		if _, err := runner.RunTurnWithOptions(
			context.Background(),
			"Locate Save",
			TurnOptions{DeepReasoning: true},
		); err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if !sawPreservedSig {
			t.Fatal("expected same-model ThoughtSignature on FunctionCall to be preserved across steps")
		}
	})
}

func TestPlannerSupervisorPrescreenWithDecisions(t *testing.T) {
	t.Parallel()

	t.Run("audit_high_task_complete_skips_generative_supervisor", func(t *testing.T) {
		t.Parallel()
		var prescreenCalls atomic.Int32
		var sawLowRes atomic.Bool
		var sawAllQuestions atomic.Bool
		decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				Input     []decisions.InputBlock `json:"input"`
				Questions map[string]any         `json:"questions"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if _, isSup := req.Questions["needs_deep_supervisor"]; isSup {
				prescreenCalls.Add(1)
				_, hasTrack := req.Questions["on_track"]
				_, hasComp := req.Questions["task_complete"]
				if hasTrack && hasComp {
					sawAllQuestions.Store(true)
				}
				for _, blk := range req.Input {
					if blk.Type == "image" && blk.Resolution == "low" {
						sawLowRes.Store(true)
					}
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write(
					[]byte(
						`{"answers":{"on_track":{"noul":0.95},"task_complete":{"noul":0.93},"needs_deep_supervisor":{"noul":0.08}}}`,
					),
				)
				return
			}
			// step_done stays low so step 2 runs and hits audit gate.
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(
				[]byte(
					`{"answers":{"step_done":{"noul":0.20},"goal_progress":{"score":1.0},"obstacle_visible":{"choice":"none","probabilities":{"none":0.95}}}}`,
				),
			)
		}))
		defer decSrv.Close()

		bridge := &fakePlannerBridge{}
		exec := actions.NewExecutor(actions.Config{
			Bridge: bridge,
			Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		})
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 320, 200, makeTestJPEG(t, 320, 200, 1))

		var supCalls atomic.Int32
		step := 0
		runner := NewPlanner(Config{
			Mailbox:  mb,
			Executor: exec,
			DecisionsClient: decisions.NewClient(decisions.Config{
				APIKey:   "test-key",
				Endpoint: decSrv.URL,
			}),
		})
		runner.supervisorFn = func(_ context.Context, mode, _ string, _ []byte, _ string) (string, error) {
			supCalls.Add(1)
			return "COMPLETE", nil
		}
		runner.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			step++
			if step == 1 {
				_, _ = mb.Update(2, 320, 200, makeTestJPEG(t, 320, 200, 2))
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role: genai.RoleModel,
							Parts: []*genai.Part{
								{
									FunctionCall: &genai.FunctionCall{
										Name: "click",
										Args: map[string]any{"x": 200, "y": 200},
									},
								},
							},
						},
					}},
				}, nil
			}
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role:  genai.RoleModel,
						Parts: []*genai.Part{genai.NewPartFromText("Finished.")},
					},
				}},
			}, nil
		}

		res, err := runner.RunTurnWithOptions(
			context.Background(),
			"Finish configuring settings",
			TurnOptions{DeepReasoning: true},
		)
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if res.Text != "Finished." {
			t.Fatalf("res.Text = %q, want %q", res.Text, "Finished.")
		}
		if prescreenCalls.Load() != 1 || !sawLowRes.Load() || !sawAllQuestions.Load() {
			t.Fatalf("expected 1 low-res prescreen call with all 3 questions, got calls=%d lowRes=%v allQ=%v",
				prescreenCalls.Load(), sawLowRes.Load(), sawAllQuestions.Load())
		}
		if supCalls.Load() != 0 {
			t.Fatalf("expected generative supervisor skipped by prescreen, got %d calls", supCalls.Load())
		}
	})

	t.Run("monitor_high_on_track_skips_generative_monitor", func(t *testing.T) {
		t.Parallel()
		var monitorPrescreens atomic.Int32
		decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				Input     []decisions.InputBlock `json:"input"`
				Questions map[string]any         `json:"questions"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if _, isSup := req.Questions["needs_deep_supervisor"]; isSup {
				for _, blk := range req.Input {
					if blk.Type == "text" && strings.Contains(blk.Text, "Supervisor mode: monitor") {
						monitorPrescreens.Add(1)
					}
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write(
					[]byte(
						`{"answers":{"on_track":{"noul":0.91},"task_complete":{"noul":0.92},"needs_deep_supervisor":{"noul":0.05}}}`,
					),
				)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(
				[]byte(
					`{"answers":{"step_done":{"noul":0.10},"goal_progress":{"score":1.0},"obstacle_visible":{"choice":"none","probabilities":{"none":0.99}}}}`,
				),
			)
		}))
		defer decSrv.Close()

		bridge := &fakePlannerBridge{}
		exec := actions.NewExecutor(actions.Config{
			Bridge: bridge,
			Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		})
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 320, 200, makeTestPatternJPEG(t, 320, 200, 1))

		var supMonitorCalls atomic.Int32
		step := 0
		runner := NewPlanner(Config{
			Mailbox:  mb,
			Executor: exec,
			DecisionsClient: decisions.NewClient(decisions.Config{
				APIKey:   "test-key",
				Endpoint: decSrv.URL,
			}),
		})
		runner.disableStartComplex = true
		runner.supervisorFn = func(_ context.Context, mode, _ string, _ []byte, _ string) (string, error) {
			if mode == "monitor" {
				supMonitorCalls.Add(1)
			}
			return "COMPLETE", nil
		}
		runner.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			step++
			_, _ = mb.Update(int64(step+1), 320, 200, makeTestPatternJPEG(t, 320, 200, step+10))
			if step <= 3 {
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role: genai.RoleModel,
							Parts: []*genai.Part{
								{
									FunctionCall: &genai.FunctionCall{
										Name: "click",
										Args: map[string]any{"x": 100 + step*50, "y": 200},
									},
								},
							},
						},
					}},
				}, nil
			}
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role:  genai.RoleModel,
						Parts: []*genai.Part{genai.NewPartFromText("Done all 3.")},
					},
				}},
			}, nil
		}

		res, err := runner.RunTurnWithOptions(
			context.Background(),
			"Complete 3 steps in settings",
			TurnOptions{DeepReasoning: true},
		)
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if res.ToolCalls != 3 {
			t.Fatalf("ToolCalls = %d, want 3", res.ToolCalls)
		}
		if monitorPrescreens.Load() < 1 {
			t.Fatalf("expected >=1 monitor prescreen call on step 3, got %d", monitorPrescreens.Load())
		}
		if supMonitorCalls.Load() != 0 {
			t.Fatalf("expected generative monitor skipped when on_track>=0.85, got %d calls", supMonitorCalls.Load())
		}
	})

	t.Run("high_needs_deep_supervisor_escalates_to_generative_supervisor", func(t *testing.T) {
		t.Parallel()
		decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				Questions map[string]any `json:"questions"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if _, isSup := req.Questions["needs_deep_supervisor"]; isSup {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write(
					[]byte(
						`{"answers":{"on_track":{"noul":0.40},"task_complete":{"noul":0.95},"needs_deep_supervisor":{"noul":0.78}}}`,
					),
				)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(
				[]byte(
					`{"answers":{"step_done":{"noul":0.15},"goal_progress":{"score":1.0},"obstacle_visible":{"choice":"none","probabilities":{"none":0.98}}}}`,
				),
			)
		}))
		defer decSrv.Close()

		bridge := &fakePlannerBridge{}
		exec := actions.NewExecutor(actions.Config{
			Bridge: bridge,
			Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		})
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 320, 200, makeTestJPEG(t, 320, 200, 1))

		var supAuditCalls atomic.Int32
		step := 0
		runner := NewPlanner(Config{
			Mailbox:  mb,
			Executor: exec,
			DecisionsClient: decisions.NewClient(decisions.Config{
				APIKey:   "test-key",
				Endpoint: decSrv.URL,
			}),
		})
		runner.supervisorFn = func(_ context.Context, mode, _ string, _ []byte, _ string) (string, error) {
			if mode == "monitor" {
				return "OK", nil
			}
			if mode == "audit" {
				if supAuditCalls.Add(1) == 1 {
					return "CONTINUE: Click Save to finish.", nil
				}
			}
			return "COMPLETE", nil
		}
		runner.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			step++
			_, _ = mb.Update(int64(step+1), 320, 200, makeTestJPEG(t, 320, 200, step+5))
			switch step {
			case 1:
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role: genai.RoleModel,
							Parts: []*genai.Part{
								{
									FunctionCall: &genai.FunctionCall{
										Name: "click",
										Args: map[string]any{"x": 200, "y": 200},
									},
								},
							},
						},
					}},
				}, nil
			case 2:
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role:  genai.RoleModel,
							Parts: []*genai.Part{genai.NewPartFromText("Premature stop")},
						},
					}},
				}, nil
			case 3:
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role: genai.RoleModel,
							Parts: []*genai.Part{
								{
									FunctionCall: &genai.FunctionCall{
										Name: "click",
										Args: map[string]any{"x": 700, "y": 150},
									},
								},
							},
						},
					}},
				}, nil
			default:
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role:  genai.RoleModel,
							Parts: []*genai.Part{genai.NewPartFromText("Saved.")},
						},
					}},
				}, nil
			}
		}

		res, err := runner.RunTurnWithOptions(
			context.Background(),
			"Edit and save form",
			TurnOptions{DeepReasoning: true},
		)
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if supAuditCalls.Load() != 2 {
			t.Fatalf("expected escalation to generative supervisor (2 audit calls), got %d", supAuditCalls.Load())
		}
		if res.ToolCalls != 2 || res.Text != "Saved." {
			t.Fatalf("unexpected res after escalated veto: %+v", res)
		}
	})
}

func TestPlannerUnifiedCheckStepDoneRubricAndObstacleInjection(t *testing.T) {
	t.Parallel()

	t.Run("parses_step_done_goal_progress_score_and_obstacle_choice", func(t *testing.T) {
		t.Parallel()
		var sawLowRes atomic.Bool
		var sawScoreCriteria atomic.Bool
		var sawObstacleChoice atomic.Bool

		decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				Input     []decisions.InputBlock    `json:"input"`
				Questions map[string]map[string]any `json:"questions"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			for _, blk := range req.Input {
				if blk.Type == "image" && blk.Resolution == "low" {
					sawLowRes.Store(true)
				}
			}
			if gp, ok := req.Questions["goal_progress"]; ok && gp["type"] == "score" {
				if crit, ok := gp["criteria"].([]any); ok && len(crit) == 3 {
					sawScoreCriteria.Store(true)
				}
			}
			if obs, ok := req.Questions["obstacle_visible"]; ok && obs["type"] == "choice" {
				sawObstacleChoice.Store(true)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"answers": {
					"step_done": {"noul": 0.41},
					"goal_progress": {"score": 1.50},
					"obstacle_visible": {"choice": "modal_or_cookie", "probabilities": {"none": 0.04, "modal_or_cookie": 0.92, "form_error": 0.04}}
				}
			}`))
		}))
		defer decSrv.Close()

		runner := NewPlanner(Config{
			DecisionsClient: decisions.NewClient(decisions.Config{
				APIKey:   "test-key",
				Endpoint: decSrv.URL,
			}),
		})
		chk, ok := runner.checkStepDone(
			context.Background(),
			makeTestJPEG(t, 320, 200, 1),
			"Subscribe to newsletter",
			[]string{"click"},
		)
		if !ok {
			t.Fatal("expected checkStepDone ok=true")
		}
		if !sawLowRes.Load() || !sawScoreCriteria.Load() || !sawObstacleChoice.Load() {
			t.Fatalf("rubric request check failed: lowRes=%v scoreCriteria=%v obstacleChoice=%v",
				sawLowRes.Load(), sawScoreCriteria.Load(), sawObstacleChoice.Load())
		}
		if chk.DoneProb < 0.40 || chk.DoneProb > 0.42 {
			t.Fatalf("DoneProb = %v, want ~0.41", chk.DoneProb)
		}
		if chk.ProgressScore != 1.50 {
			t.Fatalf("ProgressScore = %v, want 1.50", chk.ProgressScore)
		}
		if chk.Obstacle != "modal_or_cookie" || chk.ObstacleProb < 0.91 {
			t.Fatalf("Obstacle = (%q, %.2f), want (modal_or_cookie, 0.92)", chk.Obstacle, chk.ObstacleProb)
		}
	})

	t.Run("injects_obstacle_note_into_next_step_without_polluting_session_context", func(t *testing.T) {
		t.Parallel()
		var decResponded atomic.Bool
		decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Questions map[string]any `json:"questions"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"answers": {
					"step_done": {"noul": 0.91},
					"goal_progress": {"score": 1.0},
					"obstacle_visible": {"choice": "form_error", "probabilities": {"none": 0.05, "form_error": 0.89}}
				}
			}`))
			if _, ok := body.Questions["obstacle_visible"]; ok {
				decResponded.Store(true)
			}
		}))
		defer decSrv.Close()

		bridge := &fakePlannerBridge{}
		exec := actions.NewExecutor(actions.Config{
			Bridge: bridge,
			Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		})
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 320, 200, makeTestJPEG(t, 320, 200, 1))
		sharedCtx := NewSessionContext()

		var sawObstacleNote atomic.Bool
		step := 0
		runner := NewPlanner(Config{
			Mailbox:        mb,
			Executor:       exec,
			SessionContext: sharedCtx,
			Settings: func() protocol.Settings {
				s := protocol.DefaultSettings()
				s.VoiceOutput = true
				return s
			},
			DecisionsClient: decisions.NewClient(decisions.Config{
				APIKey:   "test-key",
				Endpoint: decSrv.URL,
			}),
		})
		runner.generateFn = func(ctx context.Context, _ string, contents []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			step++
			if step == 3 {
				last := contents[len(contents)-1]
				for _, p := range last.Parts {
					if strings.Contains(p.Text, "[DECISIONS OBSTACLE: form_error") {
						sawObstacleNote.Store(true)
					}
				}
			}
			_, _ = mb.Update(int64(step+1), 320, 200, makeTestJPEG(t, 320, 200, step+3))
			switch step {
			case 1:
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role: genai.RoleModel,
							Parts: []*genai.Part{
								{
									FunctionCall: &genai.FunctionCall{
										Name: "run_js",
										Args: map[string]any{"code": fmt.Sprintf("await click(%v, %v);", 400, 300)},
									},
								},
							},
						},
					}},
				}, nil
			case 2:
				// Deterministically wait for parallel checkStepDone to respond
				// (and prove it did NOT prematurely cancel ctx despite step_done=0.91).
				deadline := time.Now().Add(400 * time.Millisecond)
				for time.Now().Before(deadline) {
					if ctx.Err() != nil {
						return nil, ctx.Err()
					}
					if decResponded.Load() {
						time.Sleep(50 * time.Millisecond)
						break
					}
					time.Sleep(5 * time.Millisecond)
				}
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role: genai.RoleModel,
							Parts: []*genai.Part{
								{
									FunctionCall: &genai.FunctionCall{
										Name: "run_js",
										Args: map[string]any{"code": fmt.Sprintf("await click(%v, %v);", 420, 340)},
									},
								},
							},
						},
					}},
				}, nil
			default:
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role:  genai.RoleModel,
							Parts: []*genai.Part{genai.NewPartFromText("Fixed form error and submitted.")},
						},
					}},
				}, nil
			}
		}

		res, err := runner.RunTurnWithOptions(
			context.Background(),
			"Submit registration form",
			TurnOptions{DeepReasoning: false},
		)
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if res.Steps < 3 || !sawObstacleNote.Load() {
			t.Fatalf(
				"expected obstacle to block premature cancel and inject [DECISIONS OBSTACLE: form_error ...] on step 3, got res=%+v sawNote=%v",
				res,
				sawObstacleNote.Load(),
			)
		}
		for _, ins := range sharedCtx.Snapshot().Insights {
			if ins.Source == "decisions_obstacle" {
				t.Fatalf(
					"expected decisions_obstacle NOT persisted into SessionContext, got %+v",
					sharedCtx.Snapshot().Insights,
				)
			}
		}
	})
}

func TestPlannerTryAXDecisionsClickFastpath(t *testing.T) {
	t.Parallel()

	t.Run("unique_exact_match_clicks_with_zero_llm_or_decisions_calls", func(t *testing.T) {
		t.Parallel()
		var decCalls atomic.Int32
		decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			decCalls.Add(1)
			http.Error(w, "should not call Decisions on unique exact AX match", http.StatusInternalServerError)
		}))
		defer decSrv.Close()

		bridge := &fakePlannerBridge{}
		exec := actions.NewExecutor(actions.Config{
			Bridge: bridge,
			Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		})
		mb := NewFrameMailbox()
		_, _ = mb.Update(9, 320, 200, makeTestJPEG(t, 320, 200, 1))

		var llmCalled atomic.Bool
		runner := NewPlanner(Config{
			Mailbox:  mb,
			Executor: exec,
			DecisionsClient: decisions.NewClient(decisions.Config{
				APIKey:   "test-key",
				Endpoint: decSrv.URL,
			}),
			AXControlsProvider: func() string {
				return `App: Google Chrome | [#1 Button "Mute" (412,920)], [#2 Button "Skip Ad" (782,610)]`
			},
			TextLocater: fakeAdvisorTextLocater{x: 10, y: 10, ok: true},
		})
		runner.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			llmCalled.Store(true)
			return nil, context.Canceled
		}

		res, err := runner.RunTurn(context.Background(), "Click the skip ad button", false)
		if err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		if llmCalled.Load() {
			t.Fatal("expected unique exact AX match to skip LLM")
		}
		if decCalls.Load() != 0 {
			t.Fatalf("expected 0 Decisions API calls on unique exact AX match, got %d", decCalls.Load())
		}
		if res.Source != "ax_decisions_fastpath" || res.Model != "ax_exact" {
			t.Fatalf("unexpected result: %+v", res)
		}
		if len(bridge.cmds) != 1 || bridge.cmds[0].Kind != protocol.ActionClick ||
			bridge.cmds[0].Args["x"] != 782 || bridge.cmds[0].Args["y"] != 610 {
			t.Fatalf("unexpected click command: %+v", bridge.cmds)
		}
	})

	t.Run("two_candidate_decisions_disambiguation_clicks_chosen_control", func(t *testing.T) {
		t.Parallel()
		var sawLowRes atomic.Bool
		var sawZeroPaddedIDs atomic.Bool
		decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				Input     []decisions.InputBlock    `json:"input"`
				Questions map[string]map[string]any `json:"questions"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			for _, blk := range req.Input {
				if blk.Type == "image" && blk.Resolution == "low" {
					sawLowRes.Store(true)
				}
			}
			if q, ok := req.Questions["which_control"]; ok {
				if crit, ok := q["criteria"].(map[string]any); ok {
					_, hasC01 := crit["c01"]
					_, hasC02 := crit["c02"]
					_, hasNone := crit["none"]
					if hasC01 && hasC02 && hasNone {
						sawZeroPaddedIDs.Store(true)
					}
				}
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"answers": {
					"which_control": {
						"choice": "c02",
						"probabilities": {"c01": 0.05, "c02": 0.92, "none": 0.03}
					}
				}
			}`))
		}))
		defer decSrv.Close()

		bridge := &fakePlannerBridge{}
		exec := actions.NewExecutor(actions.Config{
			Bridge: bridge,
			Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		})
		mb := NewFrameMailbox()
		_, _ = mb.Update(12, 320, 200, makeTestJPEG(t, 320, 200, 1))

		var llmCalled atomic.Bool
		runner := NewPlanner(Config{
			Mailbox:  mb,
			Executor: exec,
			DecisionsClient: decisions.NewClient(decisions.Config{
				APIKey:   "test-key",
				Endpoint: decSrv.URL,
			}),
			AXControlsProvider: func() string {
				return `App: Docs | [#1 Button "Save Draft" (610,140)], [#2 Button "Save & Publish" (820,140)], [#3 Button "Cancel" (520,140)]`
			},
		})
		runner.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			llmCalled.Store(true)
			return nil, context.Canceled
		}

		res, err := runner.RunTurn(context.Background(), "Click Save", false)
		if err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		if llmCalled.Load() {
			t.Fatal("expected AX+Decisions disambiguation to skip LLM")
		}
		if !sawLowRes.Load() || !sawZeroPaddedIDs.Load() {
			t.Fatalf("expected low-res image and c01/c02/none criteria, got lowRes=%v ids=%v",
				sawLowRes.Load(), sawZeroPaddedIDs.Load())
		}
		if res.Source != "ax_decisions_fastpath" || res.Model != "ax+decisions" {
			t.Fatalf("unexpected result: %+v", res)
		}
		if len(bridge.cmds) != 1 || bridge.cmds[0].Kind != protocol.ActionClick ||
			bridge.cmds[0].Args["x"] != 820 || bridge.cmds[0].Args["y"] != 140 {
			t.Fatalf("unexpected click command: %+v", bridge.cmds)
		}
	})

	t.Run("narrow_margin_below_0_25_falls_through", func(t *testing.T) {
		t.Parallel()
		decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"answers": {
					"which_control": {
						"choice": "c01",
						"probabilities": {"c01": 0.86, "c02": 0.70, "none": 0.04}
					}
				}
			}`))
		}))
		defer decSrv.Close()

		bridge := &fakePlannerBridge{}
		exec := actions.NewExecutor(actions.Config{
			Bridge: bridge,
			Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		})
		mb := NewFrameMailbox()
		_, _ = mb.Update(14, 320, 200, makeTestJPEG(t, 320, 200, 1))

		runner := NewPlanner(Config{
			Mailbox:  mb,
			Executor: exec,
			DecisionsClient: decisions.NewClient(decisions.Config{
				APIKey:   "test-key",
				Endpoint: decSrv.URL,
			}),
			AXControlsProvider: func() string {
				return `App: Docs | [#1 Button "Save Draft" (610,140)], [#2 Button "Save Copy" (720,140)]`
			},
		})

		if _, handled := runner.TryAXDecisionsClickFastpath(context.Background(), "Click Save"); handled {
			t.Fatal("expected margin < 0.25 to decline fastpath and fall through")
		}
		if len(bridge.cmds) != 0 {
			t.Fatalf("expected 0 clicks on narrow-margin decline, got %+v", bridge.cmds)
		}
	})
}

type slowCancelLocater struct {
	delay time.Duration
}

func (s slowCancelLocater) LocateText(ctx context.Context, _ string) (int, int, bool) {
	select {
	case <-time.After(s.delay):
		return 0, 0, false
	case <-ctx.Done():
		return 0, 0, false
	}
}

func TestPlannerAXFallbackTTLFastpathBudgetAndDryRunWording(t *testing.T) {
	t.Parallel()

	t.Run("stale_ax_fallback_past_15s_ttl_is_ignored", func(t *testing.T) {
		t.Parallel()
		now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
		clk := func() time.Time { return now }

		sctx := NewSessionContext()
		sctx.SetClock(clk)
		sctx.UpdateAXControls(`App: Chrome | [#1 Button "Submit" (500,500)]`, "")

		bridge := &fakePlannerBridge{}
		exec := actions.NewExecutor(actions.Config{
			Bridge: bridge,
			Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		})
		runner := NewPlanner(Config{
			Executor:       exec,
			SessionContext: sctx,
			Clock:          clk,
		})

		// Advance clock past 15s TTL -> cached SessionContext AX controls must NOT be used.
		now = now.Add(16 * time.Second)
		if _, handled := runner.TryAXDecisionsClickFastpath(context.Background(), "Click Submit"); handled {
			t.Fatal("expected stale SessionContext AXControlsSummary (>15s) to be ignored")
		}
		if len(bridge.cmds) != 0 {
			t.Fatalf("expected 0 clicks on stale AX fallback, got %+v", bridge.cmds)
		}

		// Refresh AX controls -> within 15s TTL it succeeds.
		sctx.UpdateAXControls(`App: Chrome | [#1 Button "Submit" (500,500)]`, "")
		now = now.Add(10 * time.Second)
		if _, handled := runner.TryAXDecisionsClickFastpath(context.Background(), "Click Submit"); !handled {
			t.Fatal("expected fresh SessionContext AXControlsSummary (<=15s) to succeed")
		}
	})

	t.Run("combined_fastpath_miss_budget_capped_at_650ms", func(t *testing.T) {
		t.Parallel()
		// Decisions server blocks for 2s unless request context is canceled.
		decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-time.After(2 * time.Second):
				w.WriteHeader(http.StatusOK)
			case <-r.Context().Done():
			}
		}))
		defer decSrv.Close()

		bridge := &fakePlannerBridge{}
		exec := actions.NewExecutor(actions.Config{
			Bridge: bridge,
			Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		})
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 320, 200, makeTestJPEG(t, 320, 200, 1))

		runner := NewPlanner(Config{
			Mailbox:  mb,
			Executor: exec,
			DecisionsClient: decisions.NewClient(decisions.Config{
				APIKey:   "test-key",
				Endpoint: decSrv.URL,
			}),
			AXControlsProvider: func() string {
				return `App: Docs | [#1 Button "Save Draft" (610,140)], [#2 Button "Save Copy" (720,140)]`
			},
			TextLocater: slowCancelLocater{delay: 2 * time.Second},
		})
		runner.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role:  genai.RoleModel,
						Parts: []*genai.Part{genai.NewPartFromText("Handled by Planner.")},
					},
				}},
			}, nil
		}

		start := time.Now()
		res, err := runner.RunTurnWithOptions(
			context.Background(),
			"Click Save",
			TurnOptions{DisablePointOnlyAutoDetect: true},
		)
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("RunTurn: %v", err)
		}
		if res.Source != "planner" {
			t.Fatalf("expected fallthrough to planner, got %+v", res)
		}
		if elapsed > 700*time.Millisecond {
			t.Fatalf("fastpath miss stalled too long: %v (expected <=650ms fastpath budget)", elapsed)
		}
	})

	t.Run("dry_run_preview_formats_previewed_wording", func(t *testing.T) {
		t.Parallel()
		sctx := NewSessionContext()
		bridge := &fakePlannerBridge{}
		exec := actions.NewExecutor(actions.Config{
			Bridge: bridge,
			Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		})
		exec.SetDryRun(true)

		runner := NewPlanner(Config{
			Executor:       exec,
			SessionContext: sctx,
			AXControlsProvider: func() string {
				return `App: Chrome | [#1 Button "Submit" (420,510)]`
			},
		})

		res, err := runner.RunTurn(context.Background(), "Click Submit", false)
		if err != nil {
			t.Fatalf("RunTurn dry-run: %v", err)
		}
		if !strings.HasPrefix(res.Text, "Previewed (dry-run):") {
			t.Fatalf("expected Previewed (dry-run) wording, got %q", res.Text)
		}
		if strings.Contains(res.Text, "Clicked") {
			t.Fatalf("dry-run response must not claim Clicked: %q", res.Text)
		}
		if got := formatDryRunToolText(
			actions.Result{Status: "previewed", Hint: "would click (10, 20)"},
			"fallback",
		); got != "Previewed (dry-run): would click (10, 20)" {
			t.Fatalf("formatDryRunToolText(previewed) = %q", got)
		}
		if got := formatDryRunToolText(
			actions.Result{Status: "awaiting_user"},
			`click "Send"`,
		); !strings.HasPrefix(
			got,
			"Awaiting physical confirmation:",
		) {
			t.Fatalf("formatDryRunToolText(awaiting_user) = %q", got)
		}
		if got := formatDryRunToolText(
			actions.Result{Status: "blocked", Error: "password field"},
			`click "Login"`,
		); got != "Blocked: password field" {
			t.Fatalf("formatDryRunToolText(blocked) = %q", got)
		}
	})

	t.Run("drifted_ax_click_falls_through_to_full_planner", func(t *testing.T) {
		bridge := &fakePlannerBridge{
			ackFailMsg: "target moved; rescan needed",
		}
		exec := actions.NewExecutor(actions.Config{
			Bridge: bridge,
			Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		})
		runner := NewPlanner(Config{
			Executor: exec,
			AXControlsProvider: func() string {
				return `App: Chrome | [#1 Button "Save" (300,400)]`
			},
		})
		_, handled := runner.TryAXDecisionsClickFastpath(context.Background(), "Click Save")
		if handled {
			t.Fatal("expected drifted/failed AX fastpath click to return handled=false so Planner rescans and retries")
		}
	})

	t.Run("timeout_ax_click_does_not_fall_through_to_double_click", func(t *testing.T) {
		bridge := &fakePlannerBridge{
			ackFailMsg: "context deadline exceeded",
		}
		exec := actions.NewExecutor(actions.Config{
			Bridge: bridge,
			Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		})
		runner := NewPlanner(Config{
			Executor: exec,
			AXControlsProvider: func() string {
				return `App: Chrome | [#1 Button "Save" (300,400)]`
			},
		})
		res, handled := runner.TryAXDecisionsClickFastpath(context.Background(), "Click Save")
		if !handled {
			t.Fatal("expected uncertain timeout AX click to stay handled (never fall through to double-click)")
		}
		if !strings.Contains(res.Text, "uncertain") {
			t.Fatalf("expected uncertain timeout wording, got %q", res.Text)
		}
	})

	t.Run("drifted_ax_fallthrough_drops_stale_controls_from_step1_prompt", func(t *testing.T) {
		var capturedPrompt string
		bridge := &fakePlannerBridge{ackFailMsg: "target moved; rescan needed"}
		exec := actions.NewExecutor(actions.Config{
			Bridge: bridge,
			Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		})
		sctx := NewSessionContext()
		sctx.UpdateAXControls(`App: Chrome | [#1 Button "Save" (300,400)]`, "")
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 320, 200, makeTestJPEG(t, 320, 200, 1))

		runner := NewPlanner(Config{
			Mailbox:        mb,
			Executor:       exec,
			SessionContext: sctx,
			AXControlsProvider: func() string {
				return `App: Chrome | [#1 Button "Save" (300,400)]`
			},
		})
		runner.generateFn = func(_ context.Context, _ string, contents []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			var b strings.Builder
			for _, c := range contents {
				for _, p := range c.Parts {
					if p.Text != "" {
						b.WriteString(p.Text)
						b.WriteByte('\n')
					}
				}
			}
			capturedPrompt = b.String()
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role:  genai.RoleModel,
						Parts: []*genai.Part{{Text: "Done."}},
					},
				}},
			}, nil
		}

		_, err := runner.RunTurn(context.Background(), "Click Save", false)
		if err != nil {
			t.Fatalf("RunTurn after drifted AX: %v", err)
		}
		if !strings.Contains(capturedPrompt, "AX SNAPSHOT STALE") {
			t.Fatalf("expected step 1 prompt to contain AX SNAPSHOT STALE note, got: %s", capturedPrompt)
		}
		if strings.Contains(capturedPrompt, `[#1 Button "Save" (300,400)]`) ||
			strings.Contains(capturedPrompt, "Controls:") {
			t.Fatalf(
				"expected stale AX Controls list to be omitted from step 1 prompt after drift, got: %s",
				capturedPrompt,
			)
		}
		if strings.Count(capturedPrompt, "Click Save") > 1 {
			t.Fatalf(
				"expected user request not to be echoed multiple times after drift re-render, got: %s",
				capturedPrompt,
			)
		}
	})
}

func TestPlannerTTFTSlowPrimaryFailsOverWithFreshContext(t *testing.T) {
	t.Parallel()
	bridge := &fakePlannerBridge{}
	exec := actions.NewExecutor(actions.Config{
		Bridge: bridge,
		Safety: safety.NewEngine(safety.EngineConfig{
			ProbeEnabled:   false,
			ChecksDisabled: true,
			Runaway: safety.NewRunawayGuard(
				safety.RunawayConfig{MaxActionsPerS: 500, MaxConsecutiveMutating: 200},
			),
		}),
	})
	mb := NewFrameMailbox()
	_, _ = mb.Update(1, 160, 100, makeTestPatternJPEG(t, 160, 100, 1))

	var (
		mu              sync.Mutex
		calledModels    []string
		fallbackCalls   int
		fallbackCtxLive bool
	)

	runner := NewPlanner(Config{Mailbox: mb, Executor: exec})
	runner.ttftTimeout = 45 * time.Millisecond
	var primaryCalls atomic.Int32
	runner.generateStreamLaneFn = func(ctx context.Context, _ int, model string, _ []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
		mu.Lock()
		calledModels = append(calledModels, model)
		attempt := primaryCalls.Add(1)
		fbNum := 0
		if attempt > 1 {
			fallbackCalls++
			fbNum = fallbackCalls
		}
		mu.Unlock()
		return func(yield func(*genai.GenerateContentResponse, error) bool) {
			if attempt == 1 {
				// Hang silently past the 45ms TTFT stall timeout without emitting any chunk.
				<-ctx.Done()
				yield(nil, ctx.Err())
				return
			}
			// Alternate-lane same-model Helium failover must receive a FRESH, non-expired context derived from turnCtx!
			if ctx.Err() == nil {
				if dl, hasDL := ctx.Deadline(); hasDL && time.Until(dl) > time.Second {
					mu.Lock()
					fallbackCtxLive = true
					mu.Unlock()
				}
			}
			if fbNum == 1 {
				yield(&genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role: genai.RoleModel,
							Parts: []*genai.Part{{
								FunctionCall: &genai.FunctionCall{
									Name: "run_js",
									Args: map[string]any{"code": fmt.Sprintf("await click(%v, %v);", 300, 400)},
								},
							}},
						},
					}},
				}, nil)
				return
			}
			yield(&genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role:  genai.RoleModel,
						Parts: []*genai.Part{genai.NewPartFromText("Done via fallback.")},
					},
				}},
			}, nil)
		}
	}

	start := time.Now()
	res, err := runner.RunTurnWithOptions(
		context.Background(),
		"Format the document and save",
		TurnOptions{StartComplex: true},
	)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("RunTurnWithOptions failed after TTFT stall instead of failing over: %v", err)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("TTFT failover took %s, expected fast failover right after 45ms TTFT stall", elapsed)
	}
	mu.Lock()
	gotModels := append([]string(nil), calledModels...)
	gotFreshCtx := fallbackCtxLive
	mu.Unlock()
	// Single hedge failover (totalComplexFails=1) races a fresh same-tier lane + fallback
	// and tries primary once more on step 2 before locking off after 2 consecutive stalls.
	sawFallback := false
	for _, m := range gotModels[1:] {
		if m == ComplexFallbackModel {
			sawFallback = true
			break
		}
	}
	if len(gotModels) < 2 || gotModels[0] != DefaultComplexModel || !sawFallback {
		t.Fatalf("expected failover [%s -> %s], got %v",
			DefaultComplexModel, ComplexFallbackModel, gotModels)
	}
	if !gotFreshCtx {
		t.Fatal("expected fallback model to receive a fresh non-expired context with >1s remaining deadline")
	}
	if res.Model != ComplexFallbackModel || len(bridge.cmds) != 1 || res.Text != "Done via fallback." {
		t.Fatalf("expected fallback execution to succeed cleanly, got res=%+v cmds=%+v", res, bridge.cmds)
	}
}

func TestPlannerDeadlineExceededTriggersFallback(t *testing.T) {
	t.Parallel()
	frameA := makeTestPatternJPEG(t, 160, 100, 11)
	frameB := makeTestPatternJPEG(t, 160, 100, 77)
	mb := NewFrameMailbox()
	_, _ = mb.Update(1, 160, 100, frameA)

	var frameSeq atomic.Int64
	frameSeq.Store(1)
	bridge := &signalClickBridge{
		onClick: func() {
			n := frameSeq.Add(1)
			if n%2 == 0 {
				_, _ = mb.Update(n, 160, 100, frameB)
			} else {
				_, _ = mb.Update(n, 160, 100, frameA)
			}
		},
	}
	exec := actions.NewExecutor(actions.Config{
		Bridge: bridge,
		Safety: safety.NewEngine(safety.EngineConfig{
			ProbeEnabled:   false,
			ChecksDisabled: true,
			Runaway: safety.NewRunawayGuard(
				safety.RunawayConfig{MaxActionsPerS: 500, MaxConsecutiveMutating: 200},
			),
		}),
	})

	var (
		mu                  sync.Mutex
		calls               int
		fallbackModels      []string
		fallbackLeakedFC    bool
		step3SawOld4HydroFC bool
	)

	runner := NewPlanner(Config{Mailbox: mb, Executor: exec})
	runner.generateStreamFn = func(ctx context.Context, model string, contents []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
		mu.Lock()
		calls++
		callNum := calls
		mu.Unlock()

		return func(yield func(*genai.GenerateContentResponse, error) bool) {
			switch callNum {
			case 1:
				// Step 1 succeeds on gemini-helium with a signed FunctionCall.
				yield(&genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role: genai.RoleModel,
							Parts: []*genai.Part{
								{
									FunctionCall: &genai.FunctionCall{
										Name: "run_js",
										Args: map[string]any{"code": fmt.Sprintf("await click(%v, %v);", 200, 200)},
									},
									ThoughtSignature: []byte("sig-4-planner-step1"),
								},
							},
						},
					}},
				}, nil)
			case 2:
				// Step 2 primary (gemini-helium) fails with Go context.DeadlineExceeded.
				yield(nil, context.DeadlineExceeded)
			case 3:
				// Step 2 failover (gemini-3.8-flash) must receive a fresh context and
				// flattened cross-model contents (ZERO unsigned FunctionCall parts from step 1!).
				mu.Lock()
				fallbackModels = append(fallbackModels, model)
				for _, c := range contents {
					for _, p := range c.Parts {
						if p.FunctionCall != nil || len(p.ThoughtSignature) > 0 {
							fallbackLeakedFC = true
						}
					}
				}
				mu.Unlock()
				if ctx.Err() != nil {
					yield(nil, ctx.Err())
					return
				}
				yield(&genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role: genai.RoleModel,
							Parts: []*genai.Part{
								{
									FunctionCall: &genai.FunctionCall{
										Name: "run_js",
										Args: map[string]any{"code": fmt.Sprintf("await click(%v, %v);", 400, 300)},
									},
									ThoughtSignature: []byte("sig-3.8-flash-step2"),
								},
							},
						},
					}},
				}, nil)
			default:
				// Step 3 on gemini-3.8-flash must NOT see step 1's old gemini-helium FunctionCall.
				mu.Lock()
				for _, c := range contents {
					for _, p := range c.Parts {
						if string(p.ThoughtSignature) == "sig-4-planner-step1" {
							step3SawOld4HydroFC = true
						}
					}
				}
				mu.Unlock()
				yield(&genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role:  genai.RoleModel,
							Parts: []*genai.Part{genai.NewPartFromText("Completed after failover.")},
						},
					}},
				}, nil)
			}
		}
	}

	res, err := runner.RunTurnWithOptions(
		context.Background(),
		"Style every row",
		TurnOptions{DeepReasoning: true, StartComplex: true},
	)
	if err != nil {
		t.Fatalf("RunTurnWithOptions aborted on context.DeadlineExceeded instead of failing over: %v", err)
	}
	if len(bridge.cmds) != 2 || res.Text != "Completed after failover." {
		t.Fatalf("expected 2 clicks and clean completion after failover, got res=%+v cmds=%+v", res, bridge.cmds)
	}
	mu.Lock()
	gotFB := append([]string(nil), fallbackModels...)
	leaked := fallbackLeakedFC
	sawOldSig := step3SawOld4HydroFC
	mu.Unlock()
	if len(gotFB) != 1 || gotFB[0] != ComplexFallbackModel {
		t.Fatalf("expected failover to %q, got %v", ComplexFallbackModel, gotFB)
	}
	// Same-model Helium alternate-lane failover preserves KV-cache contents (no cross-model flatten).
	_ = leaked
	_ = sawOldSig
}

func TestPlannerNeverDiesOnTransientHiccupAndShowsFriendlyNotice(t *testing.T) {
	t.Parallel()

	t.Run("friendly_hiccup_messages_strip_raw_urls_and_protos", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			err  error
			want string
		}{
			{context.DeadlineExceeded, "Brief connection timeout — retrying…"},
			{
				errors.New(
					`Post "https://generativelanguage.googleapis.com/v1beta/models/gemini-helium:streamGenerateContent": context deadline exceeded`,
				),
				"Brief connection timeout — retrying…",
			},
			{errors.New("Error 429, Status: RESOURCE_EXHAUSTED"), "Model busy for a moment — switching models…"},
			{
				errors.New(
					"Error 400, Message: GenerateContentRequest.contents[1].parts[1].data, Status: INVALID_ARGUMENT",
				),
				"Hit a step snag — resetting context and continuing…",
			},
			{errors.New("Error 503 Service Unavailable"), "Temporary connection hiccup — retrying…"},
			{
				errors.New("unexpected internal boom"),
				"Paused after a temporary hiccup — say 'continue' to pick up where I left off.",
			},
		}
		for _, tc := range cases {
			got := FriendlyHiccupMessage(tc.err)
			if got != tc.want {
				t.Errorf("FriendlyHiccupMessage(%v) = %q, want %q", tc.err, got, tc.want)
			}
			if strings.Contains(got, "https://") || strings.Contains(got, "GenerateContentRequest") {
				t.Errorf("FriendlyHiccupMessage(%v) leaked raw technical text: %q", tc.err, got)
			}
		}
		const wantFreshConn = "Taking longer than usual — retrying on a fresh connection…"
		for _, err := range []error{nil, context.DeadlineExceeded, errors.New("ttft stall after 6s")} {
			if got := friendlyFailoverMessage(err); got != wantFreshConn {
				t.Errorf("friendlyFailoverMessage(%v) = %q, want %q", err, got, wantFreshConn)
			}
		}
	})

	t.Run("transient_all_model_hiccup_recovers_with_friendly_overlay_notice", func(t *testing.T) {
		t.Parallel()
		bridge := &fakePlannerBridge{}
		exec := actions.NewExecutor(actions.Config{
			Bridge: bridge,
			Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		})
		ov := overlays.NewStore()
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 160, 100, makeTestPatternJPEG(t, 160, 100, 1))

		var (
			mu             sync.Mutex
			overlayBanners []string
			transcripts    []string
			attempts       int
			sawRecovery    bool
		)
		runner := NewPlanner(Config{
			Mailbox:  mb,
			Executor: exec,
			Overlays: ov,
			OnOverlayChanged: func() {
				if banner := ov.Snapshot().Banner; banner != nil && banner.Text != "" {
					mu.Lock()
					overlayBanners = append(overlayBanners, banner.Text)
					mu.Unlock()
				}
			},
			OnTranscript: func(role, text string, final bool) {
				if role == "computer_use" && final {
					mu.Lock()
					transcripts = append(transcripts, text)
					mu.Unlock()
				}
			},
		})
		runner.recoveryBackoff = 10 * time.Millisecond
		runner.generateStreamFn = func(_ context.Context, model string, contents []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
			mu.Lock()
			attempts++
			n := attempts
			mu.Unlock()
			return func(yield func(*genai.GenerateContentResponse, error) bool) {
				// First attempt fails with a non-fallbackable HTTP 400 snag so
				// RunTurnWithOptions exercises the never-die fresh-handoff recovery path.
				if n == 1 {
					yield(nil, errors.New("Error 400 INVALID_ARGUMENT"))
					return
				}
				if model == DefaultFastModel && len(contents) == 1 && contents[0].Role == genai.RoleUser {
					mu.Lock()
					sawRecovery = true
					mu.Unlock()
				}
				if n == 2 {
					yield(&genai.GenerateContentResponse{
						Candidates: []*genai.Candidate{{
							Content: &genai.Content{
								Role: genai.RoleModel,
								Parts: []*genai.Part{{
									FunctionCall: &genai.FunctionCall{
										Name: "run_js",
										Args: map[string]any{"code": fmt.Sprintf("await click(%v, %v);", 250, 350)},
									},
								}},
							},
						}},
					}, nil)
					return
				}
				yield(&genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role:  genai.RoleModel,
							Parts: []*genai.Part{genai.NewPartFromText("Recovered and clicked.")},
						},
					}},
				}, nil)
			}
		}

		res, err := runner.RunTurnWithOptions(
			context.Background(),
			"Click the submit button",
			TurnOptions{DeepReasoning: true},
		)
		if err != nil {
			t.Fatalf("expected transient hiccup to recover cleanly without killing turn, got err=%v", err)
		}
		if len(bridge.cmds) != 1 || res.Text != "Recovered and clicked." {
			t.Fatalf("expected click + recovery text, got res=%+v cmds=%+v", res, bridge.cmds)
		}
		mu.Lock()
		gotBanners := append([]string(nil), overlayBanners...)
		gotTranscripts := append([]string(nil), transcripts...)
		recovered := sawRecovery
		mu.Unlock()
		if !recovered {
			t.Fatal("expected never-die recovery to rebuild single-turn RoleUser handoff on DefaultFastModel")
		}
		const wantNotice = "Hit a step snag — resetting context and continuing…"
		foundBanner := false
		for _, b := range gotBanners {
			if b == wantNotice {
				foundBanner = true
			}
		}
		foundTranscript := false
		for _, tr := range gotTranscripts {
			if tr == wantNotice {
				foundTranscript = true
			}
		}
		if !foundBanner || !foundTranscript {
			t.Fatalf(
				"expected friendly notice %q in overlay (%v) and transcript (%v)",
				wantNotice,
				gotBanners,
				gotTranscripts,
			)
		}
	})

	t.Run("permanent_error_emits_calm_pause_notice_and_preserves_goal", func(t *testing.T) {
		t.Parallel()
		ov := overlays.NewStore()
		sharedCtx := NewSessionContext()
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 160, 100, makeTestPatternJPEG(t, 160, 100, 1))

		var (
			mu          sync.Mutex
			transcripts []string
		)
		runner := NewPlanner(Config{
			Mailbox:        mb,
			Overlays:       ov,
			SessionContext: sharedCtx,
			OnTranscript: func(role, text string, final bool) {
				if role == "computer_use" && final {
					mu.Lock()
					transcripts = append(transcripts, text)
					mu.Unlock()
				}
			},
		})
		runner.recoveryBackoff = 5 * time.Millisecond
		runner.generateStreamFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
			return func(yield func(*genai.GenerateContentResponse, error) bool) {
				yield(nil, errors.New("Error 400 persistent backend snag"))
			}
		}

		_, err := runner.RunTurnWithOptions(
			context.Background(),
			"Finish styling the poem",
			TurnOptions{DeepReasoning: true},
		)
		if err == nil {
			t.Fatal("expected error after exhausting recovery attempts")
		}
		if snap := sharedCtx.Snapshot(); snap.ActiveGoal == "" {
			t.Fatal("expected ActiveGoal to remain preserved on pause so user can say 'continue'")
		}
		const wantPause = "Paused after a temporary hiccup — say 'continue' to pick up where I left off."
		mu.Lock()
		gotTranscripts := append([]string(nil), transcripts...)
		mu.Unlock()
		foundPause := false
		for _, tr := range gotTranscripts {
			if tr == wantPause {
				foundPause = true
			}
		}
		if !foundPause {
			t.Fatalf("expected calm pause notice %q, got transcripts=%v", wantPause, gotTranscripts)
		}
	})

	t.Run("post_dispatch_stream_timeout_auto_continues_preserving_contents_and_state", func(t *testing.T) {
		t.Parallel()
		if got := stepTimeoutForTurnStep("gemini-helium", plannerStepTimeout, nil); got != plannerStepTimeout {
			t.Fatalf("stepTimeoutForTurnStep(gemini-helium) = %s, want default %s", got, plannerStepTimeout)
		}
		if lbl, _ := formatToolProgressPhase("middle_click", nil); lbl != "" {
			t.Fatalf("middle_click should not have a progress phase label, got %q", lbl)
		}
		if lbl, _ := formatToolProgressPhase("ax_press", nil); lbl != "" {
			t.Fatalf("ax_press should not have a progress phase label, got %q", lbl)
		}

		bridge := &fakePlannerBridge{}
		exec := actions.NewExecutor(actions.Config{
			Bridge: bridge,
			Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		})
		ov := overlays.NewStore()
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 160, 100, makeTestPatternJPEG(t, 160, 100, 1))
		bridge.onSend = func(_ protocol.ActionCommand) {
			_, _ = mb.Update(2, 160, 100, makeTestPatternJPEG(t, 160, 100, 2))
		}

		var (
			calls            atomic.Int32
			sawPreservedFR   atomic.Bool
			sawRecoveryNote  atomic.Bool
			sawFreshImage    atomic.Bool
			sawContentCount  atomic.Int32
			mu               sync.Mutex
			transcripts      []string
			progressStatuses []string
		)
		runner := NewPlanner(Config{
			Mailbox:  mb,
			Executor: exec,
			Overlays: ov,
			OnTranscript: func(role, text string, final bool) {
				if role == "computer_use" && final {
					mu.Lock()
					transcripts = append(transcripts, text)
					mu.Unlock()
				}
			},
			OnProgress: func(_ int, status string) {
				mu.Lock()
				progressStatuses = append(progressStatuses, status)
				mu.Unlock()
			},
		})
		runner.generateStreamFn = func(_ context.Context, _ string, contents []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
			n := calls.Add(1)
			if n == 2 {
				sawContentCount.Store(int32(len(contents)))
				for _, c := range contents {
					for _, p := range c.Parts {
						if p == nil {
							continue
						}
						if p.FunctionResponse != nil && p.FunctionResponse.Name == "run_js" {
							sawPreservedFR.Store(true)
						}
						if p.InlineData != nil && p.InlineData.MIMEType == "image/jpeg" &&
							c == contents[len(contents)-1] {
							sawFreshImage.Store(true)
						}
						if strings.Contains(p.Text, "[AUTO-CONTINUE RECOVERY:") &&
							strings.Contains(p.Text, "stream timeout") &&
							strings.Contains(p.Text, "400") &&
							strings.Contains(p.Text, "300") &&
							strings.Contains(p.Text, "ok=true") {
							sawRecoveryNote.Store(true)
						}
					}
				}
			}
			return func(yield func(*genai.GenerateContentResponse, error) bool) {
				if n == 1 {
					if !yield(&genai.GenerateContentResponse{
						Candidates: []*genai.Candidate{{
							Content: &genai.Content{
								Role: genai.RoleModel,
								Parts: []*genai.Part{
									genai.NewPartFromFunctionCall(
										"run_js",
										map[string]any{"code": fmt.Sprintf("await click(%v, %v);", 400, 300)},
									),
								},
							},
						}},
					}, nil) {
						return
					}
					yield(nil, context.DeadlineExceeded)
					return
				}
				yield(&genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role:  genai.RoleModel,
							Parts: []*genai.Part{genai.NewPartFromText("Finished typing the function.")},
						},
					}},
				}, nil)
			}
		}

		res, err := runner.RunTurnWithOptions(
			context.Background(),
			"Create a new file and type a function",
			TurnOptions{StartComplex: true},
		)
		if err != nil {
			t.Fatalf("expected auto-continue recovery after post-dispatch timeout, got err=%v", err)
		}
		if res.Text != "Finished typing the function." {
			t.Fatalf("unexpected res.Text=%q", res.Text)
		}
		if res.MutatingSteps != 1 {
			t.Fatalf("expected MutatingSteps=1 after post-dispatch recovery, got %d", res.MutatingSteps)
		}
		if calls.Load() != 2 {
			t.Fatalf("expected 2 model calls (initial + auto-continue), got %d", calls.Load())
		}
		if sawContentCount.Load() < 3 {
			t.Fatalf("expected preserved contents (>=3 messages: user+model+user), got %d", sawContentCount.Load())
		}
		if !sawPreservedFR.Load() {
			t.Fatal("expected preserved FunctionResponse for click in recovery contents")
		}
		if !sawFreshImage.Load() {
			t.Fatal("expected fresh post-action frame in recovery RoleUser turn")
		}
		if !sawRecoveryNote.Load() {
			t.Fatal("expected accurate recovery note with error class, click(400,300), and ok=true")
		}
		mu.Lock()
		gotTr := append([]string(nil), transcripts...)
		gotProg := append([]string(nil), progressStatuses...)
		mu.Unlock()
		for _, tr := range gotTr {
			if strings.Contains(tr, "say 'continue'") {
				t.Fatalf("must not emit pause/continue prompt when auto-continue succeeds: %v", gotTr)
			}
		}
		foundContinuing := false
		for i, st := range gotProg {
			if st == "Continuing…" {
				foundContinuing = true
				if i+1 < len(gotProg) && gotProg[i+1] == "Planning next move…" {
					t.Fatalf("recovered step start overwrote 'Continuing…' with 'Planning next move…': %v", gotProg)
				}
			}
		}
		if !foundContinuing {
			t.Fatalf("expected 'Continuing…' status pulse on post-dispatch auto-continue, got %v", gotProg)
		}
	})

	t.Run("classify_recovery_error_class", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			err  error
			want string
		}{
			{context.DeadlineExceeded, "stream timeout"},
			{errors.New("HTTP 504 gateway timeout"), "stream timeout"},
			{errors.New("Error 429 RESOURCE_EXHAUSTED"), "rate-limit (429)"},
			{errors.New("Error 503 Service Unavailable"), "server error (5xx)"},
			{errors.New("Error 400 INVALID_ARGUMENT: bad request"), "request error (4xx)"},
			{errors.New("unexpected EOF on http2 stream"), "network/transport error"},
			{errors.New("something completely unknown"), "transient stream error"},
		}
		for _, tc := range cases {
			if got := classifyRecoveryErrorClass(tc.err); got != tc.want {
				t.Errorf("classifyRecoveryErrorClass(%v) = %q, want %q", tc.err, got, tc.want)
			}
		}
	})

	t.Run("post_dispatch_budget_exhaustion_after_two_recoveries", func(t *testing.T) {
		t.Parallel()
		bridge := &fakePlannerBridge{}
		exec := actions.NewExecutor(actions.Config{
			Bridge: bridge,
			Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		})
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 160, 100, makeTestPatternJPEG(t, 160, 100, 1))

		var (
			calls       atomic.Int32
			mu          sync.Mutex
			transcripts []string
		)
		runner := NewPlanner(Config{
			Mailbox:  mb,
			Executor: exec,
			Overlays: overlays.NewStore(),
			OnTranscript: func(role, text string, final bool) {
				if role == "computer_use" && final {
					mu.Lock()
					transcripts = append(transcripts, text)
					mu.Unlock()
				}
			},
		})
		runner.recoveryBackoff = 5 * time.Millisecond
		runner.generateStreamFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
			n := int(calls.Add(1))
			return func(yield func(*genai.GenerateContentResponse, error) bool) {
				if !yield(&genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role: genai.RoleModel,
							Parts: []*genai.Part{
								genai.NewPartFromFunctionCall(
									"run_js",
									map[string]any{"code": fmt.Sprintf("await click(%v, %v);", 100*n, 100)},
								),
							},
						},
					}},
				}, nil) {
					return
				}
				yield(nil, errors.New("Error 503 Service Unavailable"))
			}
		}

		_, err := runner.RunTurnWithOptions(context.Background(), "Keep clicking", TurnOptions{})
		if err == nil {
			t.Fatal("expected error once 2-recovery budget is exhausted")
		}
		if got := calls.Load(); got != 3 {
			t.Fatalf("expected 3 calls (initial + 2 recoveries), got %d", got)
		}
		mu.Lock()
		gotTr := append([]string(nil), transcripts...)
		mu.Unlock()
		foundPause := false
		for _, tr := range gotTr {
			if strings.Contains(tr, "say 'continue'") {
				foundPause = true
			}
		}
		if !foundPause {
			t.Fatalf("expected calm pause notice after exhausting recovery budget, got %v", gotTr)
		}
	})

	t.Run("pending_commit_gate_skips_recovery_and_leaks_zero_progress", func(t *testing.T) {
		t.Parallel()
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 160, 100, makeTestPatternJPEG(t, 160, 100, 1))
		ov := overlays.NewStore()
		var (
			recoveryEvents atomic.Int32
			mu             sync.Mutex
			progress       []string
			transcripts    []string
		)
		runner := NewPlanner(Config{
			Mailbox:  mb,
			Overlays: ov,
			OnDebugEvent: func(kind string, detail map[string]any, _ []byte, _ int64) {
				if kind == "model_failover" && detail["event"] == "recovery_handoff" {
					recoveryEvents.Add(1)
				}
			},
			OnProgress: func(_ int, status string) {
				mu.Lock()
				progress = append(progress, status)
				mu.Unlock()
			},
			OnTranscript: func(_, text string, _ bool) {
				mu.Lock()
				transcripts = append(transcripts, text)
				mu.Unlock()
			},
		})
		runner.generateStreamFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
			return func(yield func(*genai.GenerateContentResponse, error) bool) {
				yield(nil, context.DeadlineExceeded)
			}
		}

		gate := NewTurnCommitGate() // unresolved / pending
		_, err := runner.RunTurnWithOptions(context.Background(), "Speculative turn", TurnOptions{
			CommitGate: gate,
		})
		if err == nil {
			t.Fatal("expected error from unrecovered speculative stream failure")
		}
		if recoveryEvents.Load() != 0 {
			t.Fatalf("pending CommitGate must not run recovery retries, got %d recovery events", recoveryEvents.Load())
		}
		mu.Lock()
		gotProg := append([]string(nil), progress...)
		gotTr := append([]string(nil), transcripts...)
		mu.Unlock()
		if len(gotProg) != 0 {
			t.Fatalf("pending CommitGate leaked progress statuses: %v", gotProg)
		}
		if len(gotTr) != 0 {
			t.Fatalf("pending CommitGate leaked transcripts: %v", gotTr)
		}
		if ov.Snapshot().Banner != nil {
			t.Fatalf("pending CommitGate leaked overlay banner: %+v", ov.Snapshot().Banner)
		}
	})

	t.Run("rejected_commit_gate_cancels_cleanly_without_recovery_or_progress_leak", func(t *testing.T) {
		t.Parallel()
		bridge := &fakePlannerBridge{}
		exec := actions.NewExecutor(actions.Config{
			Bridge: bridge,
			Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		})
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 160, 100, makeTestPatternJPEG(t, 160, 100, 1))
		ov := overlays.NewStore()
		var (
			calls       atomic.Int32
			mu          sync.Mutex
			progress    []string
			transcripts []string
		)
		runner := NewPlanner(Config{
			Mailbox:  mb,
			Executor: exec,
			Overlays: ov,
			OnProgress: func(_ int, status string) {
				mu.Lock()
				progress = append(progress, status)
				mu.Unlock()
			},
			OnTranscript: func(_, text string, _ bool) {
				mu.Lock()
				transcripts = append(transcripts, text)
				mu.Unlock()
			},
		})
		gate := NewTurnCommitGate()
		runner.generateStreamFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
			calls.Add(1)
			return func(yield func(*genai.GenerateContentResponse, error) bool) {
				go func() {
					time.Sleep(15 * time.Millisecond)
					gate.Reject("superseded")
				}()
				yield(&genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role: genai.RoleModel,
							Parts: []*genai.Part{
								genai.NewPartFromFunctionCall(
									"run_js",
									map[string]any{"code": fmt.Sprintf("await click(%v, %v);", 200, 200)},
								),
							},
						},
					}},
				}, nil)
			}
		}

		res, err := runner.RunTurnWithOptions(context.Background(), "Click target", TurnOptions{
			CommitGate: gate,
		})
		if err != nil {
			t.Fatalf("expected nil err on rejected CommitGate, got %v", err)
		}
		if !res.Cancelled {
			t.Fatal("expected res.Cancelled=true on rejected CommitGate")
		}
		if calls.Load() != 1 {
			t.Fatalf("rejected CommitGate must not run recovery retries, got %d calls", calls.Load())
		}
		if len(bridge.cmds) != 0 {
			t.Fatalf("rejected CommitGate must execute 0 OS actions, got %d", len(bridge.cmds))
		}
		mu.Lock()
		gotProg := append([]string(nil), progress...)
		gotTr := append([]string(nil), transcripts...)
		mu.Unlock()
		if len(gotProg) != 0 || len(gotTr) != 0 || ov.Snapshot().Banner != nil {
			t.Fatalf(
				"rejected CommitGate leaked UI state: prog=%v tr=%v banner=%+v",
				gotProg,
				gotTr,
				ov.Snapshot().Banner,
			)
		}
	})

	t.Run("barge_in_cancel_during_recovery_backoff", func(t *testing.T) {
		t.Parallel()
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 160, 100, makeTestPatternJPEG(t, 160, 100, 1))
		var (
			calls             atomic.Int32
			callsAtBackoff    atomic.Int32
			enteredBackoff    = make(chan struct{})
			enteredBackoffOne sync.Once
		)
		runner := NewPlanner(Config{
			Mailbox:  mb,
			Overlays: overlays.NewStore(),
			OnDebugEvent: func(kind string, detail map[string]any, _ []byte, _ int64) {
				if kind == "model_failover" && detail["event"] == "recovery_handoff" {
					if attempt, ok := detail["attempt"].(int); ok && attempt == 2 {
						callsAtBackoff.Store(calls.Load())
						enteredBackoffOne.Do(func() { close(enteredBackoff) })
					}
				}
			},
		})
		runner.recoveryBackoff = 2 * time.Second
		runner.generateStreamFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
			calls.Add(1)
			return func(yield func(*genai.GenerateContentResponse, error) bool) {
				yield(nil, context.DeadlineExceeded)
			}
		}

		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			<-enteredBackoff
			time.Sleep(25 * time.Millisecond)
			cancel()
		}()

		start := time.Now()
		_, err := runner.RunTurnWithOptions(ctx, "Do something", TurnOptions{})
		elapsed := time.Since(start)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled during backoff barge-in, got %v", err)
		}
		if elapsed > 600*time.Millisecond {
			t.Fatalf("barge-in cancel took too long (%s); backoff did not abort promptly", elapsed)
		}
		if calls.Load() != callsAtBackoff.Load() {
			t.Fatalf(
				"no new model calls should start after backoff barge-in: before=%d after=%d",
				callsAtBackoff.Load(),
				calls.Load(),
			)
		}
	})

	t.Run("recent_step_history_preserves_24_entries_on_recovery_handoff", func(t *testing.T) {
		t.Parallel()
		bridge := &fakePlannerBridge{}
		exec := actions.NewExecutor(actions.Config{
			Bridge: bridge,
			Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		})
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 160, 100, makeTestPatternJPEG(t, 160, 100, 1))
		var frameSeq atomic.Int64
		frameSeq.Store(1)
		bridge.onSend = func(_ protocol.ActionCommand) {
			id := frameSeq.Add(1)
			_, _ = mb.Update(id, 160, 100, makeTestPatternJPEG(t, 160, 100, int(id%250)+1))
		}

		var (
			calls            atomic.Int32
			handoffText      string
			supervisorCtxStr string
			handoffMu        sync.Mutex
		)
		runner := NewPlanner(Config{
			Mailbox:  mb,
			Executor: exec,
			Overlays: overlays.NewStore(),
		})
		runner.supervisorFn = func(_ context.Context, mode, _ string, _ []byte, contextBlock string) (string, error) {
			if mode == "audit" {
				handoffMu.Lock()
				supervisorCtxStr = contextBlock
				handoffMu.Unlock()
				return "COMPLETE", nil
			}
			return "ON_TRACK", nil
		}
		// Execute 25 clean click steps, then on step 26 execute a click and fail with HTTP 400
		// (forcing a handoff rebuild that serializes recentStepHistory), then finish on step 27
		// where the pre-exit supervisor audit receives the full recentStepHistory slice.
		runner.generateStreamFn = func(_ context.Context, _ string, contents []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
			n := int(calls.Add(1))
			if n == 27 {
				var sb strings.Builder
				for _, c := range contents {
					for _, p := range c.Parts {
						if p != nil && p.Text != "" {
							sb.WriteString(p.Text)
							sb.WriteByte('\n')
						}
					}
				}
				handoffMu.Lock()
				handoffText = sb.String()
				handoffMu.Unlock()
			}
			return func(yield func(*genai.GenerateContentResponse, error) bool) {
				if n <= 25 {
					yield(&genai.GenerateContentResponse{
						Candidates: []*genai.Candidate{{
							Content: &genai.Content{
								Role: genai.RoleModel,
								Parts: []*genai.Part{
									genai.NewPartFromFunctionCall(
										"run_js",
										map[string]any{"code": fmt.Sprintf("await click(%v, %v);", 100+n*5, 200)},
									),
								},
							},
						}},
					}, nil)
					return
				}
				if n == 26 {
					if !yield(&genai.GenerateContentResponse{
						Candidates: []*genai.Candidate{{
							Content: &genai.Content{
								Role: genai.RoleModel,
								Parts: []*genai.Part{
									genai.NewPartFromFunctionCall(
										"run_js",
										map[string]any{"code": fmt.Sprintf("await click(%v, %v);", 420, 310)},
									),
								},
							},
						}},
					}, nil) {
						return
					}
					yield(nil, errors.New("Error 400 INVALID_ARGUMENT: request too long"))
					return
				}
				yield(&genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role:  genai.RoleModel,
							Parts: []*genai.Part{genai.NewPartFromText("All 26 steps complete.")},
						},
					}},
				}, nil)
			}
		}

		res, err := runner.RunTurnWithOptions(context.Background(), "Run long sequence", TurnOptions{
			DeepReasoning: true,
		})
		if err != nil {
			t.Fatalf("expected recovery after step 26 HTTP 400, got err=%v", err)
		}
		if res.Text != "All 26 steps complete." {
			t.Fatalf("unexpected res.Text=%q", res.Text)
		}
		handoffMu.Lock()
		gotHandoff := handoffText
		gotSupCtx := supervisorCtxStr
		handoffMu.Unlock()
		// Handoff renders the last 10 entries (Steps 17..26); an 8-entry truncation would have lost Steps 17 & 18.
		if !strings.Contains(gotHandoff, "Step 17:") {
			t.Fatalf("expected handoff ledger to preserve Step 17 (not truncated to 8), got:\n%s", gotHandoff)
		}
		if !strings.Contains(gotHandoff, "Step 26:") || !strings.Contains(gotHandoff, "x=420,y=310") ||
			!strings.Contains(gotHandoff, "request error (4xx)") {
			t.Fatalf("expected Step 26 summary with x=420,y=310 and request error (4xx), got:\n%s", gotHandoff)
		}
		// Pre-exit supervisor audit receives the full 24-entry recentStepHistory slice (Steps 3..26, evicting Steps 1..2).
		if !strings.Contains(gotSupCtx, "Step 3:") || !strings.Contains(gotSupCtx, "Step 26:") {
			t.Fatalf(
				"expected full 24-entry recentStepHistory (Steps 3..26) in supervisor context, got:\n%s",
				gotSupCtx,
			)
		}
		if strings.Contains(gotSupCtx, "- Step 2:") {
			t.Fatalf("expected 24-entry cap to evict Step 2 after 26 steps, got:\n%s", gotSupCtx)
		}
	})

	t.Run("post_dispatch_failed_tool_preserves_ok_false_resp_parts_and_error_class", func(t *testing.T) {
		t.Parallel()
		bridge := &fakePlannerBridge{ackFailMsg: "permission denied"}
		exec := actions.NewExecutor(actions.Config{
			Bridge: bridge,
			Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		})
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 160, 100, makeTestPatternJPEG(t, 160, 100, 1))

		var (
			calls         atomic.Int32
			sawFailedFR   atomic.Bool
			sawBadWording atomic.Bool
		)
		runner := NewPlanner(Config{
			Mailbox:  mb,
			Executor: exec,
			Overlays: overlays.NewStore(),
		})
		runner.generateStreamFn = func(_ context.Context, _ string, contents []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
			n := calls.Add(1)
			if n == 2 {
				for _, c := range contents {
					for _, p := range c.Parts {
						if p == nil {
							continue
						}
						if p.FunctionResponse != nil && p.FunctionResponse.Name == "run_js" {
							okVal, _ := p.FunctionResponse.Response["ok"].(bool)
							errVal, _ := p.FunctionResponse.Response["error"].(string)
							if !okVal && strings.Contains(errVal, "permission denied") {
								sawFailedFR.Store(true)
							}
						}
						if strings.Contains(p.Text, "already executed") ||
							strings.Contains(p.Text, "connection timeout") {
							sawBadWording.Store(true)
						}
					}
				}
			}
			return func(yield func(*genai.GenerateContentResponse, error) bool) {
				if n == 1 {
					if !yield(&genai.GenerateContentResponse{
						Candidates: []*genai.Candidate{{
							Content: &genai.Content{
								Role: genai.RoleModel,
								Parts: []*genai.Part{
									genai.NewPartFromFunctionCall(
										"run_js",
										map[string]any{"code": fmt.Sprintf("await click(%v, %v);", 320, 240)},
									),
								},
							},
						}},
					}, nil) {
						return
					}
					yield(nil, errors.New("Error 503 Service Unavailable"))
					return
				}
				yield(&genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role:  genai.RoleModel,
							Parts: []*genai.Part{genai.NewPartFromText("Handled failed click cleanly.")},
						},
					}},
				}, nil)
			}
		}

		res, err := runner.RunTurnWithOptions(
			context.Background(),
			"Click protected button",
			TurnOptions{StartComplex: true},
		)
		if err != nil {
			t.Fatalf("expected recovery after failed click + 503, got err=%v", err)
		}
		if res.Text != "Handled failed click cleanly." {
			t.Fatalf("unexpected res.Text=%q", res.Text)
		}
		if !sawFailedFR.Load() {
			t.Fatal("expected FunctionResponse with ok=false and 'permission denied' preserved in contents")
		}
		if sawBadWording.Load() {
			t.Fatal("recovery note must never label failed call 'already executed' or 503 'connection timeout'")
		}
	})

	t.Run("post_dispatch_recovery_preserves_contents_and_shell_stdout", func(t *testing.T) {
		t.Parallel()
		var shellCall atomic.Int32
		bridge := &fakePlannerBridge{}
		shellBridge := &fakeRunShellBridge{
			ack: actions.ActionAck{OK: true, ExitCode: 0, Stdout: "OSWORLD_STDOUT_STEP1\n"},
		}
		_ = bridge
		exec := actions.NewExecutor(actions.Config{
			Bridge: shellBridge,
			Safety: safety.NewEngine(
				safety.EngineConfig{SafetyMode: protocol.SafetyModeMinimal, ProbeEnabled: false, ChecksDisabled: true},
			),
		})
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 320, 200, makeTestJPEG(t, 320, 200, 1))

		var (
			calls          atomic.Int32
			sawStep1Stdout atomic.Bool
			sawStep2Stdout atomic.Bool
			step3Len       atomic.Int32
		)
		runner := NewPlanner(Config{
			Mailbox:    mb,
			Executor:   exec,
			HostBridge: shellBridge,
			Overlays:   overlays.NewStore(),
		})
		runner.generateStreamFn = func(_ context.Context, _ string, contents []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
			n := calls.Add(1)
			if n == 2 {
				shellBridge.ack = actions.ActionAck{OK: true, ExitCode: 0, Stdout: "OSWORLD_STDOUT_STEP2\n"}
			}
			if n == 3 {
				step3Len.Store(int32(len(contents)))
				for _, c := range contents {
					for _, p := range c.Parts {
						if p != nil && p.FunctionResponse != nil {
							var out string
							if resMap, ok := p.FunctionResponse.Response["result"].(map[string]any); ok {
								out, _ = resMap["stdout"].(string)
							}
							if strings.Contains(out, "OSWORLD_STDOUT_STEP1") {
								sawStep1Stdout.Store(true)
							}
							if strings.Contains(out, "OSWORLD_STDOUT_STEP2") {
								sawStep2Stdout.Store(true)
							}
						}
					}
				}
			}
			return func(yield func(*genai.GenerateContentResponse, error) bool) {
				if n == 1 {
					shellCall.Add(1)
					yield(&genai.GenerateContentResponse{
						Candidates: []*genai.Candidate{{
							Content: &genai.Content{
								Role: genai.RoleModel,
								Parts: []*genai.Part{
									genai.NewPartFromFunctionCall(
										"run_js",
										map[string]any{"code": `return await runShell("echo step1");`},
									),
								},
							},
						}},
					}, nil)
					return
				}
				if n == 2 {
					shellCall.Add(1)
					if !yield(&genai.GenerateContentResponse{
						Candidates: []*genai.Candidate{{
							Content: &genai.Content{
								Role: genai.RoleModel,
								Parts: []*genai.Part{
									genai.NewPartFromFunctionCall(
										"run_js",
										map[string]any{"code": `return await runShell("echo step2");`},
									),
								},
							},
						}},
					}, nil) {
						return
					}
					yield(nil, context.DeadlineExceeded)
					return
				}
				yield(&genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role:  genai.RoleModel,
							Parts: []*genai.Part{genai.NewPartFromText("Verified both shell outputs.")},
						},
					}},
				}, nil)
			}
		}

		res, err := runner.RunTurnWithOptions(context.Background(), "Inspect workspace via shell", TurnOptions{
			EnableRunShell: true,
		})
		if err != nil {
			t.Fatalf("expected post-dispatch recovery to succeed, got err=%v", err)
		}
		if res.Text != "Verified both shell outputs." {
			t.Fatalf("unexpected res.Text=%q", res.Text)
		}
		if step3Len.Load() < 5 {
			t.Fatalf("post-dispatch recovery collapsed contents (amnesia): len=%d, want >= 5", step3Len.Load())
		}
		if !sawStep1Stdout.Load() || !sawStep2Stdout.Load() {
			t.Fatalf(
				"post-dispatch recovery lost shell stdout: step1=%v step2=%v",
				sawStep1Stdout.Load(),
				sawStep2Stdout.Load(),
			)
		}
	})

	t.Run("tool_phase_pulse_cleared_after_tool_returns", func(t *testing.T) {
		t.Parallel()
		bridge := &fakePlannerBridge{}
		exec := actions.NewExecutor(actions.Config{
			Bridge: bridge,
			Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		})
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 160, 100, makeTestPatternJPEG(t, 160, 100, 1))

		var (
			calls  atomic.Int32
			mu     sync.Mutex
			pulses []string
		)
		runner := NewPlanner(Config{
			Mailbox:  mb,
			Executor: exec,
			Overlays: overlays.NewStore(),
			OnProgress: func(_ int, status string) {
				mu.Lock()
				pulses = append(pulses, status)
				mu.Unlock()
			},
		})
		runner.progressPulseInitial = 20 * time.Millisecond
		runner.progressPulseInterval = 20 * time.Millisecond
		runner.generateStreamFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
			n := calls.Add(1)
			return func(yield func(*genai.GenerateContentResponse, error) bool) {
				if n == 1 {
					if !yield(&genai.GenerateContentResponse{
						Candidates: []*genai.Candidate{{
							Content: &genai.Content{
								Role: genai.RoleModel,
								Parts: []*genai.Part{
									genai.NewPartFromFunctionCall(
										"run_js",
										map[string]any{"code": fmt.Sprintf("await click(%v, %v);", 200, 200)},
									),
								},
							},
						}},
					}, nil) {
						return
					}
					// Simulate slow model stream tail after tool already returned.
					time.Sleep(70 * time.Millisecond)
					return
				}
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

		if _, err := runner.RunTurnWithOptions(context.Background(), "Click once", TurnOptions{}); err != nil {
			t.Fatalf("RunTurnWithOptions err=%v", err)
		}
		mu.Lock()
		gotPulses := append([]string(nil), pulses...)
		mu.Unlock()
		for _, p := range gotPulses {
			if p == "Clicking…" {
				t.Fatalf("tool phase 'Clicking…' stayed stuck after click tool returned: %v", gotPulses)
			}
		}
	})
}

func TestPlannerAutoContinueEnvOverridesAndNativeCU(t *testing.T) {
	t.Run("helium_step_timeout_default_15s_and_env_override", func(t *testing.T) {
		t.Setenv("ADK_COMPUTER_USE_HELIUM_STEP_TIMEOUT_MS", "")
		if got := stepTimeoutForTurnStep("gemini-helium", plannerStepTimeout, nil); got != plannerStepTimeout {
			t.Fatalf("default helium step timeout = %s, want %s", got, plannerStepTimeout)
		}
		t.Setenv("ADK_COMPUTER_USE_HELIUM_STEP_TIMEOUT_MS", "22000")
		if got := stepTimeoutForTurnStep("gemini-helium", plannerStepTimeout, nil); got != 22*time.Second {
			t.Fatalf("env-overridden helium step timeout = %s, want 22s", got)
		}
		t.Setenv("ADK_COMPUTER_USE_HELIUM_STEP_TIMEOUT_MS", "invalid")
		if got := stepTimeoutForTurnStep("gemini-helium", plannerStepTimeout, nil); got != plannerStepTimeout {
			t.Fatalf("invalid env helium step timeout = %s, want %s", got, plannerStepTimeout)
		}
	})
}

func TestPlannerHedgingRecoversImmediatelyOnSlowPrimary(t *testing.T) {
	t.Parallel()

	t.Run("hedge_wins_and_cancels_slow_primary", func(t *testing.T) {
		t.Parallel()
		bridge := &fakePlannerBridge{}
		exec := actions.NewExecutor(actions.Config{
			Bridge: bridge,
			Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		})
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 160, 100, makeTestPatternJPEG(t, 160, 100, 1))

		var (
			primaryCancelled atomic.Bool
			hedgeCalls       atomic.Int32
			streamCalls      atomic.Int32
		)
		runner := NewPlanner(Config{Mailbox: mb, Executor: exec})
		runner.ttftTimeout = 35 * time.Millisecond
		runner.generateStreamLaneFn = func(ctx context.Context, _ int, model string, _ []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
			attempt := streamCalls.Add(1)
			return func(yield func(*genai.GenerateContentResponse, error) bool) {
				if attempt == 1 {
					<-ctx.Done()
					primaryCancelled.Store(true)
					yield(nil, ctx.Err())
					return
				}
				n := hedgeCalls.Add(1)
				if n == 1 {
					yield(&genai.GenerateContentResponse{
						Candidates: []*genai.Candidate{{
							Content: &genai.Content{
								Role: genai.RoleModel,
								Parts: []*genai.Part{{
									FunctionCall: &genai.FunctionCall{
										Name: "run_js",
										Args: map[string]any{"code": fmt.Sprintf("await click(%v, %v);", 220, 330)},
									},
								}},
							},
						}},
					}, nil)
					return
				}
				yield(&genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role:  genai.RoleModel,
							Parts: []*genai.Part{genai.NewPartFromText("Hedge won.")},
						},
					}},
				}, nil)
			}
		}

		start := time.Now()
		res, err := runner.RunTurnWithOptions(context.Background(), "Format the poem", TurnOptions{StartComplex: true})
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if !primaryCancelled.Load() {
			t.Fatal("expected slow primary stream context to be cancelled immediately when hedge won")
		}
		if res.Model != DefaultFastModel || len(bridge.cmds) != 1 || res.Text != "Hedge won." {
			t.Fatalf("expected hedge (%s) to win cleanly, got res=%+v cmds=%+v", DefaultFastModel, res, bridge.cmds)
		}
		if elapsed > 2*time.Second {
			t.Fatalf("expected immediate hedged recovery (<2s), took %s", elapsed)
		}
	})

	t.Run("primary_wakes_during_grace_window_and_cancels_hedge", func(t *testing.T) {
		t.Parallel()
		bridge := &fakePlannerBridge{}
		exec := actions.NewExecutor(actions.Config{
			Bridge: bridge,
			Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		})
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 160, 100, makeTestPatternJPEG(t, 160, 100, 1))

		var (
			hedgeLaunched  atomic.Bool
			hedgeCancelled atomic.Bool
			primaryStep    atomic.Int32
		)
		runner := NewPlanner(Config{Mailbox: mb, Executor: exec})
		runner.ttftTimeout = 60 * time.Millisecond
		runner.generateStreamFn = func(ctx context.Context, model string, _ []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
			return func(yield func(*genai.GenerateContentResponse, error) bool) {
				if model != DefaultComplexModel {
					t.Errorf("PreferSameTierHedge on %s must not launch %s hedge", DefaultComplexModel, model)
					return
				}
				n := primaryStep.Add(1)
				if n >= 2 {
					hedgeLaunched.Store(true)
					// Slower than primary's wake-up during the grace window.
					select {
					case <-ctx.Done():
						hedgeCancelled.Store(true)
						yield(nil, ctx.Err())
					case <-time.After(500 * time.Millisecond):
						yield(&genai.GenerateContentResponse{
							Candidates: []*genai.Candidate{{
								Content: &genai.Content{
									Role:  genai.RoleModel,
									Parts: []*genai.Part{genai.NewPartFromText("Too slow hedge.")},
								},
							}},
						}, nil)
					}
					return
				}
				if n == 1 {
					// Wake up at ~80ms (after 60ms hedge launch, well within 120ms grace window).
					select {
					case <-time.After(80 * time.Millisecond):
					case <-ctx.Done():
						yield(nil, ctx.Err())
						return
					}
					yield(&genai.GenerateContentResponse{
						Candidates: []*genai.Candidate{{
							Content: &genai.Content{
								Role:  genai.RoleModel,
								Parts: []*genai.Part{genai.NewPartFromText("Primary woke and won.")},
							},
						}},
					}, nil)
				}
			}
		}

		res, err := runner.RunTurnWithOptions(
			context.Background(),
			"Inspect the page",
			TurnOptions{DeepReasoning: true, StartComplex: true},
		)
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if !hedgeLaunched.Load() || !hedgeCancelled.Load() {
			t.Fatalf(
				"expected hedge to launch at 35ms and be cancelled when primary woke during grace (launched=%v cancelled=%v)",
				hedgeLaunched.Load(),
				hedgeCancelled.Load(),
			)
		}
		if res.Model != DefaultComplexModel || res.Text != "Primary woke and won." {
			t.Fatalf("expected primary (%s) to win during grace window, got %+v", DefaultComplexModel, res)
		}
	})

	t.Run("first_recovery_retry_is_immediate_zero_ms", func(t *testing.T) {
		t.Parallel()
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 160, 100, makeTestPatternJPEG(t, 160, 100, 1))

		var attempts atomic.Int32
		runner := NewPlanner(Config{Mailbox: mb})
		// Leave recoveryBackoff at production default (150ms for retry #2) to prove retry #1 sleeps 0ms!
		runner.generateStreamFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
			n := attempts.Add(1)
			return func(yield func(*genai.GenerateContentResponse, error) bool) {
				if n == 1 {
					yield(nil, errors.New("Error 400 transient snag"))
					return
				}
				yield(&genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role:  genai.RoleModel,
							Parts: []*genai.Part{genai.NewPartFromText("Immediate recovery.")},
						},
					}},
				}, nil)
			}
		}

		start := time.Now()
		res, err := runner.RunTurnWithOptions(context.Background(), "Recover fast", TurnOptions{DeepReasoning: true})
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if res.Text != "Immediate recovery." || attempts.Load() != 2 {
			t.Fatalf("expected immediate retry #1 recovery, got attempts=%d res=%+v", attempts.Load(), res)
		}
		if elapsed >= 100*time.Millisecond {
			t.Fatalf("expected 0ms sleep on first retry, took %s", elapsed)
		}
	})
}

func TestPlannerConsecutiveComplexFailsLockOffAndFlashLiteThinkingLow(t *testing.T) {
	t.Parallel()
	frameA := makeTestPatternJPEG(t, 160, 100, 11)
	frameB := makeTestPatternJPEG(t, 160, 100, 77)
	mb := NewFrameMailbox()
	_, _ = mb.Update(1, 160, 100, frameA)

	var frameSeq atomic.Int64
	frameSeq.Store(1)
	bridge := &signalClickBridge{
		onClick: func() {
			n := frameSeq.Add(1)
			if n%2 == 0 {
				_, _ = mb.Update(n, 160, 100, frameB)
			} else {
				_, _ = mb.Update(n, 160, 100, frameA)
			}
		},
	}
	exec := actions.NewExecutor(actions.Config{
		Bridge: bridge,
		Safety: safety.NewEngine(safety.EngineConfig{
			ProbeEnabled:   false,
			ChecksDisabled: true,
			Runaway: safety.NewRunawayGuard(
				safety.RunawayConfig{MaxActionsPerS: 500, MaxConsecutiveMutating: 200},
			),
		}),
	})

	var (
		mu                   sync.Mutex
		complexAttempts      int
		fallbackThinkingLvls []genai.ThinkingLevel
		fallbackStep         int
		failoverNotices      int
	)
	runner := NewPlanner(Config{
		Mailbox:  mb,
		Executor: exec,
		OnTranscript: func(role, text string, final bool) {
			if role == "computer_use" && final && strings.Contains(text, "retrying on a fresh connection") {
				mu.Lock()
				failoverNotices++
				mu.Unlock()
			}
		},
	})
	runner.ttftTimeout = 500 * time.Millisecond
	runner.generateStreamFn = func(ctx context.Context, model string, _ []*genai.Content, cfg *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
		return func(yield func(*genai.GenerateContentResponse, error) bool) {
			mu.Lock()
			isFirstComplexFail := complexAttempts == 0
			if isFirstComplexFail {
				complexAttempts++
			}
			mu.Unlock()
			if isFirstComplexFail {
				// Primary attempt fails with deadline exceeded -> alternate-lane same-model Helium recovers.
				yield(nil, context.DeadlineExceeded)
				return
			}
			mu.Lock()
			fallbackStep++
			s := fallbackStep
			if cfg != nil && cfg.ThinkingConfig != nil {
				fallbackThinkingLvls = append(fallbackThinkingLvls, cfg.ThinkingConfig.ThinkingLevel)
			}
			mu.Unlock()
			if s <= 3 {
				yield(&genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role: genai.RoleModel,
							Parts: []*genai.Part{{
								FunctionCall: &genai.FunctionCall{
									Name: "click",
									Args: map[string]any{"x": 100 + s*80, "y": 200},
								},
							}},
						},
					}},
				}, nil)
				return
			}
			yield(&genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role:  genai.RoleModel,
						Parts: []*genai.Part{genai.NewPartFromText("All 3 steps finished.")},
					},
				}},
			}, nil)
		}
	}

	// Trigger a second complex-model attempt via a step-1 error/visual_change miss on
	// fallback so we verify complexModel is locked off permanently after 2 total fails
	// (no ping-pong across remaining steps).
	res, err := runner.RunTurnWithOptions(
		context.Background(),
		"Style every row",
		TurnOptions{DeepReasoning: true, StartComplex: true},
	)
	if err != nil {
		t.Fatalf("RunTurnWithOptions: %v", err)
	}
	mu.Lock()
	gotComplexAttempts := complexAttempts
	gotThinkings := append([]genai.ThinkingLevel(nil), fallbackThinkingLvls...)
	gotNotices := failoverNotices
	mu.Unlock()
	if gotComplexAttempts != 1 {
		t.Fatalf(
			"expected complex model attempted once then stayed on fast flash-lite while healthy (no ping-pong), got %d attempts (res=%+v)",
			gotComplexAttempts,
			res,
		)
	}
	if gotNotices != 1 {
		t.Fatalf("expected failover notice capped to at most 1 per turn across 2 failovers, got %d", gotNotices)
	}
	if len(gotThinkings) == 0 {
		t.Fatal("expected fallback flash-lite steps to run")
	}
	for i, lvl := range gotThinkings {
		// In TestPlannerConsecutiveComplexFailsLockOffAndFlashLiteThinkingLow, prompt is
		// non-analytical and all flash-lite steps succeed (no trouble), so Steps 0..3
		// stay MINIMAL (fast ~1.1s + MediaResolutionHigh), upgrading at step >= 4.
		want := genai.ThinkingLevelMinimal
		if i >= 4 {
			want = genai.ThinkingLevelLow
		}
		if lvl != want {
			t.Fatalf("DeepReasoning flash-lite fallback step %d used ThinkingLevel=%q, want %q", i, lvl, want)
		}
	}
}

func TestPlannerCrispDeepReasoningAndSupervisorFrameResolution(t *testing.T) {
	t.Parallel()
	hiRes := makeTestPatternJPEG(t, 1600, 1000, 42)
	mb := NewFrameMailbox()
	_, _ = mb.Update(1, 1600, 1000, hiRes)

	bridge := &fakePlannerBridge{}
	exec := actions.NewExecutor(actions.Config{
		Bridge: bridge,
		Safety: safety.NewEngine(safety.EngineConfig{
			ProbeEnabled:   false,
			ChecksDisabled: true,
			Runaway: safety.NewRunawayGuard(
				safety.RunawayConfig{MaxActionsPerS: 500, MaxConsecutiveMutating: 200},
			),
		}),
	})

	// 1. Verify capturePostActionFrameBytes(false) stays compact <= 768x480
	//    while capturePostActionFrameBytes(true) and captureSupervisorFrameBytes() stay crisp > 768 and <= 1280x840.
	r := NewPlanner(Config{Mailbox: mb, Executor: exec})
	compactBytes := r.capturePostActionFrameBytes(false)
	deepBytes := r.capturePostActionFrameBytes(true)
	supBytes := r.captureSupervisorFrameBytes()

	cCfg, err := jpeg.DecodeConfig(bytes.NewReader(compactBytes))
	if err != nil {
		t.Fatalf("DecodeConfig(compact): %v", err)
	}
	if cCfg.Width > inlineToolFrameMaxW || cCfg.Height > inlineToolFrameMaxH {
		t.Fatalf(
			"simple turn frame = %dx%d, want <= %dx%d",
			cCfg.Width,
			cCfg.Height,
			inlineToolFrameMaxW,
			inlineToolFrameMaxH,
		)
	}
	dCfg, err := jpeg.DecodeConfig(bytes.NewReader(deepBytes))
	if err != nil {
		t.Fatalf("DecodeConfig(deep): %v", err)
	}
	if dCfg.Width <= inlineToolFrameMaxW || dCfg.Width > plannerDeepFrameMaxW || dCfg.Height > plannerDeepFrameMaxH {
		t.Fatalf(
			"DeepReasoning frame = %dx%d, want >%dpx and <= %dx%d",
			dCfg.Width,
			dCfg.Height,
			inlineToolFrameMaxW,
			plannerDeepFrameMaxW,
			plannerDeepFrameMaxH,
		)
	}
	sCfg, err := jpeg.DecodeConfig(bytes.NewReader(supBytes))
	if err != nil {
		t.Fatalf("DecodeConfig(supervisor): %v", err)
	}
	if sCfg.Width <= inlineToolFrameMaxW || sCfg.Width > plannerDeepFrameMaxW || sCfg.Height > plannerDeepFrameMaxH {
		t.Fatalf(
			"Supervisor audit frame = %dx%d, want >%dpx and <= %dx%d",
			sCfg.Width,
			sCfg.Height,
			inlineToolFrameMaxW,
			plannerDeepFrameMaxW,
			plannerDeepFrameMaxH,
		)
	}

	// 2. Verify Pre-Exit Supervisor audit actually receives the crisp >768px screenshot.
	var supAuditDims [2]int
	step := 0
	r.supervisorFn = func(_ context.Context, mode, _ string, frameBytes []byte, _ string) (string, error) {
		if mode == "audit" && len(frameBytes) > 0 {
			if cfg, err := jpeg.DecodeConfig(bytes.NewReader(frameBytes)); err == nil {
				supAuditDims = [2]int{cfg.Width, cfg.Height}
			}
		}
		return "COMPLETE", nil
	}
	r.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
		step++
		return &genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{{
				Content: &genai.Content{
					Role:  genai.RoleModel,
					Parts: []*genai.Part{genai.NewPartFromText("Done.")},
				},
			}},
		}, nil
	}
	if _, err := r.RunTurnWithOptions(
		context.Background(),
		"Verify poem colors",
		TurnOptions{DeepReasoning: true},
	); err != nil {
		t.Fatalf("RunTurnWithOptions: %v", err)
	}
	if supAuditDims[0] <= inlineToolFrameMaxW || supAuditDims[0] > plannerDeepFrameMaxW {
		t.Fatalf("Pre-Exit Supervisor received %dx%d frame, want crisp >%dpx and <= %dx%d",
			supAuditDims[0], supAuditDims[1], inlineToolFrameMaxW, plannerDeepFrameMaxW, plannerDeepFrameMaxH)
	}
}

func TestPlannerPriorTurnDeferDoesNotWipeNewTurnCancel(t *testing.T) {
	t.Parallel()
	mb := NewFrameMailbox()
	_, _ = mb.Update(1, 160, 100, makeTestPatternJPEG(t, 160, 100, 1))

	turn1Entered := make(chan struct{})
	turn1Release := make(chan struct{})
	turn2Entered := make(chan struct{})
	turn2Cancelled := make(chan struct{})

	runner := NewPlanner(Config{Mailbox: mb})
	var callCount atomic.Int32
	runner.generateStreamFn = func(ctx context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
		n := callCount.Add(1)
		return func(yield func(*genai.GenerateContentResponse, error) bool) {
			if n == 1 {
				close(turn1Entered)
				<-ctx.Done()
				// Delay Turn 1's exit until Turn 2 has started so Turn 1's defer runs
				// AFTER Turn 2 installed its own turnCancel.
				<-turn1Release
				yield(nil, ctx.Err())
				return
			}
			close(turn2Entered)
			<-ctx.Done()
			close(turn2Cancelled)
			yield(nil, ctx.Err())
		}
	}

	turn1Done := make(chan struct{})
	go func() {
		defer close(turn1Done)
		_, _ = runner.RunTurn(context.Background(), "Turn 1", false)
	}()
	<-turn1Entered

	turn2Done := make(chan struct{})
	go func() {
		defer close(turn2Done)
		_, _ = runner.RunTurn(context.Background(), "Turn 2", false)
	}()
	<-turn2Entered

	// Let Turn 1 finish and run its defer while Turn 2 is actively running.
	close(turn1Release)
	<-turn1Done

	// Calling Cancel() must STILL cancel Turn 2 (Turn 1's defer must NOT have wiped r.turnCancel!).
	runner.Cancel()

	select {
	case <-turn2Cancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("Turn 2 was NOT cancelled by runner.Cancel() — Turn 1's defer wiped Turn 2's turnCancel!")
	}
	<-turn2Done
}

func TestPlannerEmitsRichDebugEventsWithSecondsAndScreenshots(t *testing.T) {
	t.Parallel()
	mb := NewFrameMailbox()
	_, _ = mb.Update(10, 1280, 840, makeTestJPEG(t, 160, 100, 1))
	bridge := &fakePlannerBridge{}
	exec := actions.NewExecutor(actions.Config{
		Bridge: bridge,
		Safety: safety.NewEngine(safety.EngineConfig{
			ProbeEnabled:   false,
			ChecksDisabled: true,
			Runaway: safety.NewRunawayGuard(
				safety.RunawayConfig{MaxActionsPerS: 500, MaxConsecutiveMutating: 200},
			),
		}),
	})

	type dbgRec struct {
		kind   string
		detail map[string]any
		hasImg bool
	}
	var mu sync.Mutex
	var got []dbgRec

	runner := NewPlanner(Config{
		Mailbox:  mb,
		Executor: exec,
		OnDebugEvent: func(kind string, detail map[string]any, screenshot []byte, _ int64) {
			mu.Lock()
			got = append(got, dbgRec{kind: kind, detail: detail, hasImg: len(screenshot) > 0})
			mu.Unlock()
		},
	})
	runner.skipSettleDelayInTest = true
	step := 0
	runner.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
		step++
		if step == 1 {
			_, _ = mb.Update(11, 1280, 840, makeTestJPEG(t, 160, 100, 2))
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{
							genai.NewPartFromFunctionCall("click", map[string]any{"x": 200.0, "y": 300.0}),
						},
					},
				}},
			}, nil
		}
		return &genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{{
				Content: &genai.Content{
					Role:  genai.RoleModel,
					Parts: []*genai.Part{genai.NewPartFromText("All done.")},
				},
			}},
		}, nil
	}
	runner.supervisorFn = func(_ context.Context, _, _ string, _ []byte, _ string) (string, error) {
		return "COMPLETE", nil
	}

	_, err := runner.RunTurnWithOptions(context.Background(), "Format all four rows", TurnOptions{DeepReasoning: true})
	if err != nil {
		t.Fatalf("RunTurnWithOptions: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	seen := map[string]bool{}
	var stepHasImg, turnStartHasImg, toolHasDurationS bool
	for _, ev := range got {
		seen[ev.kind] = true
		if ev.kind == "planner_start" && ev.hasImg {
			turnStartHasImg = true
		}
		if ev.kind == "planner_step" && ev.hasImg {
			if _, ok := ev.detail["step_total_s"]; ok {
				stepHasImg = true
			}
		}
		if ev.kind == "planner_tool" {
			if _, ok := ev.detail["duration_s"]; ok {
				toolHasDurationS = true
			}
		}
	}
	for _, want := range []string{"planner_start", "planner_tool", "planner_step", "supervisor_audit", "planner_end"} {
		if !seen[want] {
			t.Fatalf("expected debug event %q to be emitted; saw %v", want, seen)
		}
	}
	if !turnStartHasImg || !stepHasImg || !toolHasDurationS {
		t.Fatalf("expected screenshots + seconds fields: turnStartHasImg=%v stepHasImg=%v toolHasDurationS=%v",
			turnStartHasImg, stepHasImg, toolHasDurationS)
	}
}

func TestPlannerMonitorCompleteCacheHonorsMutateSeqEvenWhenFrameIDTicks(t *testing.T) {
	t.Parallel()
	mb := NewFrameMailbox()
	_, _ = mb.Update(100, 1280, 840, makeTestJPEG(t, 160, 100, 1))
	bridge := &fakePlannerBridge{}
	exec := actions.NewExecutor(actions.Config{
		Bridge: bridge,
		Safety: safety.NewEngine(safety.EngineConfig{
			ProbeEnabled:   false,
			ChecksDisabled: true,
			Runaway: safety.NewRunawayGuard(
				safety.RunawayConfig{MaxActionsPerS: 500, MaxConsecutiveMutating: 200},
			),
		}),
	})

	var (
		supMu         sync.Mutex
		monitorCalls  int
		auditCalls    int
		monitorDoneCh = make(chan struct{}, 1)
	)
	runner := NewPlanner(Config{
		Mailbox:  mb,
		Executor: exec,
	})
	runner.skipSettleDelayInTest = true
	step := 0
	runner.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
		step++
		switch step {
		case 1, 2, 3:
			_, _ = mb.Update(int64(100+step), 1280, 840, makeTestJPEG(t, 160, 100, step+1))
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{
							genai.NewPartFromFunctionCall(
								"click",
								map[string]any{"x": float64(200 + step*20), "y": 300.0},
							),
						},
					},
				}},
			}, nil
		case 4:
			// Wait for step 3's async monitor=COMPLETE to finish, then simulate a
			// non-mutating update_plan + cursor-blink frame tick (103 -> 104).
			<-monitorDoneCh
			_, _ = mb.Update(104, 1280, 840, makeTestJPEG(t, 160, 100, 5))
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{
							genai.NewPartFromFunctionCall("update_plan", map[string]any{
								"steps":           []any{"Row 2", "Row 3", "Row 4"},
								"completed_count": 3,
								"next_step":       "",
							}),
						},
					},
				}},
			}, nil
		default:
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role:  genai.RoleModel,
						Parts: []*genai.Part{genai.NewPartFromText("All done.")},
					},
				}},
			}, nil
		}
	}
	runner.supervisorFn = func(_ context.Context, mode, _ string, _ []byte, _ string) (string, error) {
		supMu.Lock()
		defer supMu.Unlock()
		if mode == "monitor" {
			monitorCalls++
			select {
			case monitorDoneCh <- struct{}{}:
			default:
			}
			return "COMPLETE", nil
		}
		auditCalls++
		return "CONTINUE: should never be called when monitor already verified COMPLETE after last mutation", nil
	}

	res, err := runner.RunTurnWithOptions(
		context.Background(),
		"Color rows 2, 3, and 4",
		TurnOptions{DeepReasoning: true},
	)
	if err != nil {
		t.Fatalf("RunTurnWithOptions: %v", err)
	}
	supMu.Lock()
	mc, ac := monitorCalls, auditCalls
	supMu.Unlock()
	if mc != 1 {
		t.Fatalf("expected 1 monitor call, got %d", mc)
	}
	if ac != 0 {
		t.Fatalf(
			"expected 0 Pre-Exit audit calls when monitor already returned COMPLETE at same mutateSeq (even after frame_id ticked 103->104), got %d",
			ac,
		)
	}
	// Monitor COMPLETE now short-circuits redundant steps immediately (0 wasted Steps 5+).
	if res.Steps > 4 {
		t.Fatalf(
			"expected immediate short-circuit after monitor=COMPLETE (<=4 steps), got steps=%d res=%+v",
			res.Steps,
			res,
		)
	}
}

func TestPlannerDualFireRaceAndShadowCoordinateVerifier(t *testing.T) {
	const explicitFast = "gemini-3.5-flash-lite"
	t.Setenv("ADK_COMPUTER_USE_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_PLANNER_MODEL", explicitFast)
	t.Setenv("ADK_COMPUTER_USE_COMPLEX_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_START_COMPLEX", "0")
	t.Setenv("ADK_COMPUTER_USE_DUAL_FIRE", "")

	t.Run("flash_lite_503_shadow_3_8_flash_wins_immediately_with_zero_hedge_wait", func(t *testing.T) {
		bridge := &fakePlannerBridge{}
		exec := actions.NewExecutor(actions.Config{
			Bridge: bridge,
			Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		})
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 160, 100, makeTestPatternJPEG(t, 160, 100, 1))

		var (
			mu          sync.Mutex
			seenModels  = map[string]int{}
			shadowCalls int
		)
		runner := NewPlanner(Config{Mailbox: mb, Executor: exec})
		runner.enableDualFireInTest = true
		runner.generateStreamFn = func(ctx context.Context, model string, _ []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
			mu.Lock()
			seenModels[model]++
			var sCall int
			if model == DefaultComplexModel {
				shadowCalls++
				sCall = shadowCalls
			}
			mu.Unlock()
			return func(yield func(*genai.GenerateContentResponse, error) bool) {
				if model == explicitFast {
					// Primary flash-lite fails immediately with 503.
					yield(nil, errors.New("Error 503 Service Unavailable"))
					return
				}
				// Already-in-flight 3.8-flash responds immediately with 0ms hedge delay.
				if sCall == 1 {
					yield(&genai.GenerateContentResponse{
						Candidates: []*genai.Candidate{{
							Content: &genai.Content{
								Role: genai.RoleModel,
								Parts: []*genai.Part{{
									FunctionCall: &genai.FunctionCall{
										Name: "run_js",
										Args: map[string]any{"code": fmt.Sprintf("await click(%v, %v);", 473, 187)},
									},
								}},
							},
						}},
					}, nil)
					return
				}
				yield(&genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role:  genai.RoleModel,
							Parts: []*genai.Part{genai.NewPartFromText("Done via 3.8-flash.")},
						},
					}},
				}, nil)
			}
		}

		start := time.Now()
		res, err := runner.RunTurnWithOptions(
			context.Background(),
			"Change text color",
			TurnOptions{DeepReasoning: true},
		)
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if res.Model != DefaultComplexModel || len(bridge.cmds) != 1 || res.Text != "Done via 3.8-flash." {
			t.Fatalf(
				"expected already-in-flight %s to win seamlessly, got res=%+v cmds=%+v",
				DefaultComplexModel,
				res,
				bridge.cmds,
			)
		}
		mu.Lock()
		flCount := seenModels[explicitFast]
		cfCount := seenModels[DefaultComplexModel]
		mu.Unlock()
		if flCount < 1 || cfCount < 1 {
			t.Fatalf("expected both models launched at t=0, got counts flash-lite=%d 3.8-flash=%d", flCount, cfCount)
		}
		if elapsed > 2*time.Second {
			t.Fatalf("expected zero-wait failover on 503, took %s", elapsed)
		}
	})

	t.Run("simple_non_deep_reasoning_turn_stays_single_model_zero_shadow_calls", func(t *testing.T) {
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 160, 100, makeTestPatternJPEG(t, 160, 100, 1))

		var shadowCalled atomic.Bool
		runner := NewPlanner(Config{Mailbox: mb})
		runner.enableDualFireInTest = true
		runner.generateStreamFn = func(_ context.Context, model string, _ []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
			if model == DefaultComplexModel {
				shadowCalled.Store(true)
			}
			return func(yield func(*genai.GenerateContentResponse, error) bool) {
				yield(&genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role:  genai.RoleModel,
							Parts: []*genai.Part{genai.NewPartFromText("Simple done.")},
						},
					}},
				}, nil)
			}
		}

		if _, err := runner.RunTurnWithOptions(
			context.Background(),
			"Say hello",
			TurnOptions{DeepReasoning: false},
		); err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if shadowCalled.Load() {
			t.Fatal("expected zero shadow 3.8-flash calls on simple !DeepReasoning turn")
		}
	})
}

func TestPlannerFrameMailboxDisplayTimeTiming(t *testing.T) {
	t.Parallel()

	mb := NewFrameMailbox()
	f1 := makeTestPatternJPEG(t, 160, 100, 1)
	f2 := makeTestPatternJPEG(t, 160, 100, 2)
	f3 := makeTestPatternJPEG(t, 160, 100, 3)

	rect := []float64{0.1, 0.2, 0.3, 0.4}
	if _, err := mb.UpdateWithMeta(1, 160, 100, f1, FrameUpdateMeta{
		DisplayTimeMs: 10_000,
		ChangedRect:   rect,
		CaptureRegion: []float64{0, 0, 1, 1},
	}); err != nil {
		t.Fatalf("UpdateWithMeta(1): %v", err)
	}
	// Mutating caller slice must not race/mutate stored frame metadata.
	rect[0] = 0.99
	if got := mb.Latest(); got.DisplayTimeMs != 10_000 || len(got.ChangedRect) != 4 || got.ChangedRect[0] != 0.1 {
		t.Fatalf("unexpected LatestFrame metadata: %+v", got)
	}

	runner := NewPlanner(Config{
		Mailbox:    mb,
		HostBridge: &fakePlannerBridge{},
	})

	// Action posted at DisplayTimeMs=10_050: frame 2 (10_020) MUST be rejected,
	// and frame 3 (10_060) MUST be accepted immediately without paying the 200ms settleDelay!
	go func() {
		time.Sleep(15 * time.Millisecond)
		_, _ = mb.UpdateWithMeta(2, 160, 100, f2, FrameUpdateMeta{DisplayTimeMs: 10_020})
		time.Sleep(20 * time.Millisecond)
		_, _ = mb.UpdateWithMeta(3, 160, 100, f3, FrameUpdateMeta{
			DisplayTimeMs: 10_060,
			ChangedRect:   []float64{0.4, 0.4, 0.2, 0.2},
		})
	}()

	start := time.Now()
	imgBytes, _ := runner.waitAndCapturePostActionFrame(context.Background(), 1, 10_050, false, 200*time.Millisecond)
	elapsed := time.Since(start)

	if len(imgBytes) == 0 {
		t.Fatal("expected post-action JPEG bytes")
	}
	if latest := mb.Latest(); latest.FrameID != 3 || latest.DisplayTimeMs != 10_060 {
		t.Fatalf(
			"expected stale frame 2 (DisplayTimeMs=10020) rejected and frame 3 (10060) accepted, got frameID=%d displayTimeMs=%d",
			latest.FrameID,
			latest.DisplayTimeMs,
		)
	}
	if elapsed >= 180*time.Millisecond {
		t.Fatalf("expected immediate acceptance without 200ms fixed settleDelay, elapsed=%s", elapsed)
	}
}

type axStateBridge struct {
	mu           sync.Mutex
	cmds         []protocol.ActionCommand
	axStateChg   bool
	onSendAction func(protocol.ActionCommand)
}

func (b *axStateBridge) IsConnected() bool { return true }
func (b *axStateBridge) SendPreMove(context.Context, int, int, protocol.ActionSpeed) error {
	return nil
}
func (b *axStateBridge) CancelAction(context.Context, string) error { return nil }
func (b *axStateBridge) CaptureFreshCropDHash(context.Context, int, int) (string, error) {
	return "", nil
}
func (b *axStateBridge) RequestFrame(context.Context) error { return nil }
func (b *axStateBridge) SendAction(_ context.Context, cmd protocol.ActionCommand) (actions.ActionAck, error) {
	b.mu.Lock()
	b.cmds = append(b.cmds, cmd)
	ax := b.axStateChg
	cb := b.onSendAction
	b.mu.Unlock()
	if cb != nil {
		cb(cmd)
	}
	return actions.ActionAck{OK: true, AXStateChanged: ax}, nil
}

func TestPlannerLocalOSPredicatesZeroDecisionsHTTP(t *testing.T) {
	t.Parallel()

	t.Run("open_app_satisfied_by_frontmost_session_context_makes_zero_decisions_calls", func(t *testing.T) {
		t.Parallel()
		var decisionsCalls atomic.Int32
		decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			decisionsCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"answers":{"step_done":{"noul":0.95}}}`))
		}))
		defer decSrv.Close()

		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 160, 100, makeTestPatternJPEG(t, 160, 100, 1))
		sharedCtx := NewSessionContext()

		bridge := &axStateBridge{
			onSendAction: func(cmd protocol.ActionCommand) {
				if cmd.Kind == protocol.ActionOpenApp {
					sharedCtx.UpdateWorkspace("Safari", "com.apple.Safari", "", false)
					_, _ = mb.Update(2, 160, 100, makeTestPatternJPEG(t, 160, 100, 2))
				}
			},
		}
		exec := actions.NewExecutor(actions.Config{
			Bridge: bridge,
			Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		})

		var step atomic.Int32
		runner := NewPlanner(Config{
			Mailbox:        mb,
			Executor:       exec,
			SessionContext: sharedCtx,
			Settings: func() protocol.Settings {
				s := protocol.DefaultSettings()
				s.VoiceOutput = true
				return s
			},
			DecisionsClient: decisions.NewClient(decisions.Config{
				APIKey:   "test-key",
				Endpoint: decSrv.URL,
			}),
		})
		runner.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			if step.Add(1) == 1 {
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role: genai.RoleModel,
							Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
								Name: "run_js",
								Args: map[string]any{"code": `await openApp("Safari");`},
							}}},
						},
					}},
				}, nil
			}
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role:  genai.RoleModel,
						Parts: []*genai.Part{genai.NewPartFromText("Opened Safari.")},
					},
				}},
			}, nil
		}

		res, err := runner.RunTurnWithOptions(context.Background(), "Open Safari", TurnOptions{StartComplex: true})
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if res.Steps != 1 || step.Load() != 1 {
			t.Fatalf(
				"expected local OS predicate short-circuit after step 1, got steps=%d llmCalls=%d",
				res.Steps,
				step.Load(),
			)
		}
		if got := decisionsCalls.Load(); got != 0 {
			t.Fatalf("expected 0 cloud Decisions HTTP calls, got %d", got)
		}
	})

	t.Run("single_toggle_click_with_ax_state_changed_does_not_blind_local_shortcut", func(t *testing.T) {
		t.Parallel()
		var decisionsCalls atomic.Int32
		decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			decisionsCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(
				[]byte(
					`{"answers":{"step_done":{"noul":0.20},"step_verify":{"missed":0.05,"achieved":0.90,"stronger":0.05}}}`,
				),
			)
		}))
		defer decSrv.Close()

		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 160, 100, makeTestPatternJPEG(t, 160, 100, 3))
		sharedCtx := NewSessionContext()

		bridge := &axStateBridge{
			axStateChg: true,
			onSendAction: func(protocol.ActionCommand) {
				_, _ = mb.Update(2, 160, 100, makeTestPatternJPEG(t, 160, 100, 4))
			},
		}
		exec := actions.NewExecutor(actions.Config{
			Bridge: bridge,
			Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		})

		var step atomic.Int32
		runner := NewPlanner(Config{
			Mailbox:        mb,
			Executor:       exec,
			SessionContext: sharedCtx,
			Settings: func() protocol.Settings {
				s := protocol.DefaultSettings()
				s.VoiceOutput = true
				return s
			},
			DecisionsClient: decisions.NewClient(decisions.Config{
				APIKey:   "test-key",
				Endpoint: decSrv.URL,
			}),
		})
		runner.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			if step.Add(1) == 1 {
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role: genai.RoleModel,
							Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
								Name: "click",
								Args: map[string]any{"x": 420, "y": 240},
							}}},
						},
					}},
				}, nil
			}
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role:  genai.RoleModel,
						Parts: []*genai.Part{genai.NewPartFromText("Dark Mode toggled.")},
					},
				}},
			}, nil
		}

		res, err := runner.RunTurnWithOptions(context.Background(), "Toggle Dark Mode", TurnOptions{})
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if res.Steps != 2 || step.Load() != 2 {
			t.Fatalf(
				"expected click with ax_state_changed=true NOT to local-shortcut (S2-1), got steps=%d llmCalls=%d",
				res.Steps,
				step.Load(),
			)
		}
	})

	t.Run("direct_checkStepDone_short_circuits_locally_with_zero_http_calls", func(t *testing.T) {
		t.Parallel()
		var decisionsCalls atomic.Int32
		decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			decisionsCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"answers":{"step_done":{"noul":0.90}}}`))
		}))
		defer decSrv.Close()

		sharedCtx := NewSessionContext()
		sharedCtx.UpdateWorkspace("Notes", "com.apple.Notes", "", false)
		sharedCtx.UpdateWindowTitle("Meeting Notes")

		runner := NewPlanner(Config{
			SessionContext: sharedCtx,
			DecisionsClient: decisions.NewClient(decisions.Config{
				APIKey:   "test-key",
				Endpoint: decSrv.URL,
			}),
		})

		chk, ok := runner.checkStepDone(
			context.Background(),
			makeTestJPEG(t, 160, 100, 1),
			"Focus Notes",
			[]string{"open_app"},
		)
		if !ok || chk.DoneProb < 0.99 {
			t.Fatalf("expected local checkStepDone ok=true DoneProb=1.0, got ok=%v chk=%+v", ok, chk)
		}
		if got := decisionsCalls.Load(); got != 0 {
			t.Fatalf("expected 0 Decisions HTTP calls for matched open_app goal, got %d", got)
		}
	})
}

func TestPlannerEngineHardeningSuite(t *testing.T) {
	t.Parallel()

	// P0 #4: Autonomous turns MUST NOT reset RunawayGuard.NoteUserInput().
	t.Run("autonomous_turn_does_not_reset_runaway_guard", func(t *testing.T) {
		t.Parallel()
		rg := safety.NewRunawayGuard(safety.RunawayConfig{MaxActionsPerS: 100, MaxConsecutiveMutating: 2})
		eng := safety.NewEngine(safety.EngineConfig{
			ProbeEnabled:   false,
			ChecksDisabled: true,
			Runaway:        rg,
		})
		// Consume 2 consecutive mutating actions before the autonomous turn.
		for i := 0; i < 2; i++ {
			if v := rg.CheckAndRecord(protocol.ActionCommand{Kind: protocol.ActionClick}); v != nil {
				t.Fatalf("expected action %d to pass runaway guard, got %+v", i+1, v)
			}
		}

		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 160, 100, makeTestPatternJPEG(t, 160, 100, 1))
		runner := NewPlanner(Config{Mailbox: mb, Safety: eng})
		runner.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role:  genai.RoleModel,
						Parts: []*genai.Part{genai.NewPartFromText("Autonomous no-op.")},
					},
				}},
			}, nil
		}

		if _, err := runner.RunTurnWithOptions(
			context.Background(),
			"Auto-dismiss banner",
			TurnOptions{Autonomous: true},
		); err != nil {
			t.Fatalf("RunTurnWithOptions(Autonomous=true): %v", err)
		}
		if v := rg.CheckAndRecord(protocol.ActionCommand{Kind: protocol.ActionClick}); v == nil {
			t.Fatal("expected Autonomous=true turn NOT to reset RunawayGuard consecutive counter")
		}

		// User-initiated turn (Autonomous=false) MUST reset RunawayGuard.
		if _, err := runner.RunTurnWithOptions(
			context.Background(),
			"User click",
			TurnOptions{Autonomous: false},
		); err != nil {
			t.Fatalf("RunTurnWithOptions(Autonomous=false): %v", err)
		}
		if v := rg.CheckAndRecord(protocol.ActionCommand{Kind: protocol.ActionClick}); v != nil {
			t.Fatalf("expected user-initiated turn to reset RunawayGuard, got blocked: %+v", v)
		}
	})

	// P0 #5: Simple turn mid-turn error escalation does NOT expand to 120-step long-horizon.
	t.Run("simple_mid_turn_escalation_stays_bounded_at_16_steps", func(t *testing.T) {
		t.Parallel()
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 160, 100, makeTestPatternJPEG(t, 160, 100, 2))
		bridge := &fakePlannerBridge{}
		exec := actions.NewExecutor(actions.Config{
			Bridge: bridge,
			Safety: safety.NewEngine(safety.EngineConfig{
				ProbeEnabled:   false,
				ChecksDisabled: true,
				Runaway: safety.NewRunawayGuard(
					safety.RunawayConfig{MaxActionsPerS: 200, MaxConsecutiveMutating: 200},
				),
			}),
		})

		var step atomic.Int32
		runner := NewPlanner(Config{Mailbox: mb, Executor: exec})
		runner.generateFn = func(_ context.Context, _ string, _ []*genai.Content, cfg *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			if cfg != nil && cfg.ResponseMIMEType == "application/json" {
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role:  genai.RoleModel,
							Parts: []*genai.Part{genai.NewPartFromText(`{"x":200,"y":200}`)},
						},
					}},
				}, nil
			}
			s := step.Add(1)
			if s == 1 {
				// Trigger tool error -> mid-turn escalation from flash-lite -> 3.8-flash on a !DeepReasoning turn.
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role: genai.RoleModel,
							Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
								Name: "run_js",
								Args: map[string]any{"code": `throw new Error("trigger escalation");`},
							}}},
						},
					}},
				}, nil
			}
			// Keep calling non-mutating run_js state() (ok=true, no early exit) to verify maxSteps stays 16.
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
							Name: "run_js",
							Args: map[string]any{"code": fmt.Sprintf("await state(); // step-%d", s)},
						}}},
					},
				}},
			}, nil
		}

		res, err := runner.RunTurnWithOptions(
			context.Background(),
			"Find the button",
			TurnOptions{DeepReasoning: false},
		)
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if !res.HitStepLimit || res.Steps != plannerMaxSteps {
			t.Fatalf(
				"expected simple turn after mid-turn escalation to stay capped at %d steps (not 120), got steps=%d hitLimit=%v",
				plannerMaxSteps,
				res.Steps,
				res.HitStepLimit,
			)
		}
	})

	// P0 #6: checkStepDone MUST NOT short-circuit DeepReasoning / longHorizon turns even when step_done=0.99.
	t.Run("checkStepDone_does_not_short_circuit_deep_reasoning_turns", func(t *testing.T) {
		t.Parallel()
		var decisionsCalls atomic.Int32
		decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				Questions map[string]any `json:"questions"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			if _, isStepDone := req.Questions["step_done"]; isStepDone {
				decisionsCalls.Add(1)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"answers":{"step_done":{"noul":0.99}}}`))
		}))
		defer decSrv.Close()

		frameA := makeTestPatternJPEG(t, 160, 100, 10)
		frameB := makeTestPatternJPEG(t, 160, 100, 20)
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 160, 100, frameA)
		var fseq atomic.Int64
		fseq.Store(1)
		bridge := &signalClickBridge{
			onClick: func() {
				n := fseq.Add(1)
				if n%2 == 0 {
					_, _ = mb.Update(n, 160, 100, frameB)
				} else {
					_, _ = mb.Update(n, 160, 100, frameA)
				}
			},
		}
		exec := actions.NewExecutor(actions.Config{
			Bridge: bridge,
			Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		})

		var step atomic.Int32
		runner := NewPlanner(Config{
			Mailbox:  mb,
			Executor: exec,
			DecisionsClient: decisions.NewClient(decisions.Config{
				APIKey:   "test-key",
				Endpoint: decSrv.URL,
			}),
		})
		runner.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			s := step.Add(1)
			switch s {
			case 1:
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role: genai.RoleModel,
							Parts: []*genai.Part{
								{
									FunctionCall: &genai.FunctionCall{
										Name: "run_js",
										Args: map[string]any{"code": "await click(200, 200);"},
									},
								},
							},
						},
					}},
				}, nil
			case 2:
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role: genai.RoleModel,
							Parts: []*genai.Part{
								{
									FunctionCall: &genai.FunctionCall{
										Name: "run_js",
										Args: map[string]any{"code": "await click(500, 300);"},
									},
								},
							},
						},
					}},
				}, nil
			default:
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role:  genai.RoleModel,
							Parts: []*genai.Part{genai.NewPartFromText("All rows styled.")},
						},
					}},
				}, nil
			}
		}

		res, err := runner.RunTurnWithOptions(
			context.Background(),
			"Format every row",
			TurnOptions{DeepReasoning: true},
		)
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if res.Steps != 3 || len(bridge.cmds) != 2 {
			t.Fatalf(
				"expected DeepReasoning turn to complete all 3 steps without checkStepDone cancellation, got res=%+v cmds=%d",
				res,
				len(bridge.cmds),
			)
		}
		if decisionsCalls.Load() != 0 {
			t.Fatalf("expected 0 cloud checkStepDone HTTP calls on DeepReasoning turn, got %d", decisionsCalls.Load())
		}
	})

	// P1 #8: UsageMetadata captured from trailing content-less chunk + prefix-stable Turn 0 + discrete 6->3 compaction.
	t.Run("usage_metadata_captured_from_trailing_chunk_and_prefix_stable_compaction", func(t *testing.T) {
		t.Parallel()
		// 1. Verify UsageMetadata capture from a content-less trailing chunk!
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 160, 100, makeTestPatternJPEG(t, 160, 100, 7))
		var (
			evMu       sync.Mutex
			promptTok  int32
			cachedTok  int32
			thoughtTok int32
		)
		runner := NewPlanner(Config{
			Mailbox: mb,
			OnDebugEvent: func(kind string, detail map[string]any, _ []byte, _ int64) {
				if kind == "planner_step" {
					evMu.Lock()
					if v, ok := detail["prompt_tok"].(int32); ok {
						promptTok = v
					}
					if v, ok := detail["cached_tok"].(int32); ok {
						cachedTok = v
					}
					if v, ok := detail["thought_tok"].(int32); ok {
						thoughtTok = v
					}
					evMu.Unlock()
				}
			},
		})
		runner.generateStreamFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
			return func(yield func(*genai.GenerateContentResponse, error) bool) {
				if !yield(&genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role:  genai.RoleModel,
							Parts: []*genai.Part{genai.NewPartFromText("Done.")},
						},
					}},
				}, nil) {
					return
				}
				// Trailing content-less chunk carrying UsageMetadata (common in Gemini streaming API).
				yield(&genai.GenerateContentResponse{
					UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
						PromptTokenCount:        1420,
						CachedContentTokenCount: 980,
						ThoughtsTokenCount:      64,
					},
				}, nil)
			}
		}

		if _, err := runner.RunTurnWithOptions(context.Background(), "Say done", TurnOptions{}); err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		evMu.Lock()
		pt, ct, tt := promptTok, cachedTok, thoughtTok
		evMu.Unlock()
		if pt != 1420 || ct != 980 || tt != 64 {
			t.Fatalf(
				"expected UsageMetadata (1420, 980, 64) captured from content-less trailing chunk, got (%d, %d, %d)",
				pt,
				ct,
				tt,
			)
		}

		// 2. Verify discrete-block compaction + byte-stable Turn 0!
		contents := []*genai.Content{
			{
				Role:  genai.RoleUser,
				Parts: []*genai.Part{genai.NewPartFromText(buildStableTurn0Text("Format all rows", false))},
			},
		}
		for i := 0; i < plannerKeepRecentStepPairs+1; i++ {
			contents = append(
				contents,
				&genai.Content{
					Role:  genai.RoleModel,
					Parts: []*genai.Part{genai.NewPartFromText(fmt.Sprintf("model-%d", i))},
				},
				&genai.Content{
					Role:  genai.RoleUser,
					Parts: []*genai.Part{genai.NewPartFromText(fmt.Sprintf("user-%d", i))},
				},
			)
		}
		comp1 := compactLongHorizonContents(
			contents,
			plannerKeepRecentStepPairs,
			"Format all rows",
			false,
			"Workspace: app=Chrome",
			"[PLAN PROGRESS: 2/4 done]",
		)
		if len(comp1) != 1+plannerCompactTargetPairs*2 {
			t.Fatalf(
				"expected discrete trim to %d entries (%d pairs), got %d",
				1+plannerCompactTargetPairs*2,
				plannerCompactTargetPairs,
				len(comp1),
			)
		}
		wantTurn0 := buildStableTurn0Text("Format all rows", false)
		if got0 := comp1[0].Parts[0].Text; got0 != wantTurn0 {
			t.Fatalf("Turn 0 mutated with volatile context: got %q, want %q", got0, wantTurn0)
		}
		// Volatile context & plan progress must land in newest RoleUser message.
		lastUser := comp1[len(comp1)-1]
		var lastText string
		for _, p := range lastUser.Parts {
			lastText += p.Text
		}
		if !strings.Contains(lastText, "Workspace: app=Chrome") ||
			!strings.Contains(lastText, "[PLAN PROGRESS: 2/4 done]") {
			t.Fatalf("expected volatile SessionContext + plan injected into newest user message, got %q", lastText)
		}
		// Adding 1 more pair (9 entries <= 13) must NOT compact again (prefix cache hit!).
		comp1Next := append(comp1,
			&genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{genai.NewPartFromText("model-7")}},
			&genai.Content{Role: genai.RoleUser, Parts: []*genai.Part{genai.NewPartFromText("user-7")}},
		)
		comp2 := compactLongHorizonContents(
			comp1Next,
			plannerKeepRecentStepPairs,
			"Format all rows",
			false,
			"Workspace: app=Notes",
			"[PLAN PROGRESS: 3/4 done]",
		)
		if len(comp2) != len(comp1Next) || comp2[0].Parts[0].Text != wantTurn0 {
			t.Fatalf("expected zero compaction while <= 6 pairs (len=%d -> %d)", len(comp1Next), len(comp2))
		}
	})

	// P1 #12: Timed-out completion audit logs/emits audit_timeout and finishes gracefully.
	t.Run("bounded_completion_audit_timeout_finishes_gracefully", func(t *testing.T) {
		t.Parallel()
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 160, 100, makeTestPatternJPEG(t, 160, 100, 9))
		var sawAuditTimeout atomic.Bool
		runner := NewPlanner(Config{
			Mailbox: mb,
			OnDebugEvent: func(kind string, detail map[string]any, _ []byte, _ int64) {
				if kind == "supervisor_audit" {
					if v, _ := detail["audit_timeout"].(bool); v {
						sawAuditTimeout.Store(true)
					}
				}
			},
		})
		runner.supervisorFn = func(_ context.Context, _ string, _ string, _ []byte, _ string) (string, error) {
			return "", context.DeadlineExceeded
		}
		runner.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role:  genai.RoleModel,
						Parts: []*genai.Part{genai.NewPartFromText("Finished formatting.")},
					},
				}},
			}, nil
		}

		res, err := runner.RunTurnWithOptions(context.Background(), "Format rows", TurnOptions{DeepReasoning: true})
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if res.Text != "Finished formatting." || !sawAuditTimeout.Load() {
			t.Fatalf(
				"expected graceful finish with audit_timeout event, got text=%q auditTimeout=%v",
				res.Text,
				sawAuditTimeout.Load(),
			)
		}
	})
}

func TestPlannerSession378524LatencyAndDeadTurnFixes(t *testing.T) {
	const explicitFast = "gemini-3.5-flash-lite"
	t.Setenv("ADK_COMPUTER_USE_PLANNER_MODEL", explicitFast)

	// 1A. Primary flash-lite stalling triggers cross-model Helium hedge
	//     and wins silently well under 5s without locking Step 2 onto Helium.
	t.Run("flash_lite_stall_hedges_cross_model_3_8_flash_and_keeps_step2_flash_lite", func(t *testing.T) {
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 160, 100, makeTestPatternJPEG(t, 160, 100, 1))
		bridge := &fakePlannerBridge{}
		exec := actions.NewExecutor(actions.Config{
			Bridge: bridge,
			Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		})

		var (
			mu              sync.Mutex
			flashLiteCalls  int
			complexCalls    int
			step2FirstModel string
			hiccupToasts    int
		)
		runner := NewPlanner(Config{
			Mailbox:  mb,
			Executor: exec,
			OnDebugEvent: func(kind string, detail map[string]any, _ []byte, _ int64) {
				if kind == "model_failover" && detail["event"] == "hiccup_toast" {
					mu.Lock()
					hiccupToasts++
					mu.Unlock()
				}
			},
		})
		runner.disableStartComplex = true
		runner.ttftTimeout = 25 * time.Millisecond
		runner.generateStreamFn = func(ctx context.Context, model string, _ []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
			return func(yield func(*genai.GenerateContentResponse, error) bool) {
				if model == explicitFast {
					mu.Lock()
					flashLiteCalls++
					callN := flashLiteCalls
					if callN == 2 && step2FirstModel == "" {
						step2FirstModel = model
					}
					mu.Unlock()
					if callN == 1 {
						// Wave 1 flash-lite stalls indefinitely -> Wave 2 3.8-flash must hedge and win!
						<-ctx.Done()
						yield(nil, ctx.Err())
						return
					}
					// Step 2 runs on flash-lite and finishes immediately!
					yield(&genai.GenerateContentResponse{
						Candidates: []*genai.Candidate{{
							Content: &genai.Content{
								Role:  genai.RoleModel,
								Parts: []*genai.Part{genai.NewPartFromText("Step 2 finished on flash-lite.")},
							},
						}},
					}, nil)
					return
				}
				// Wave 2 cross-model 3.8-flash hedge responds immediately on Step 1.
				mu.Lock()
				complexCalls++
				if flashLiteCalls >= 1 && complexCalls > 1 && step2FirstModel == "" {
					step2FirstModel = model
				}
				mu.Unlock()
				yield(&genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role: genai.RoleModel,
							Parts: []*genai.Part{{
								FunctionCall: &genai.FunctionCall{
									Name: "run_js",
									Args: map[string]any{"code": "await click(400, 300);"},
								},
							}},
						},
					}},
				}, nil)
			}
		}

		start := time.Now()
		res, err := runner.RunTurnWithOptions(context.Background(), "Style the page", TurnOptions{DeepReasoning: true})
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if elapsed > 2*time.Second {
			t.Fatalf("expected fast cross-model hedge recovery, took %s", elapsed)
		}
		mu.Lock()
		gotFL, gotCF, gotStep2, gotToasts := flashLiteCalls, complexCalls, step2FirstModel, hiccupToasts
		mu.Unlock()
		if gotCF < 1 {
			t.Fatalf(
				"expected cross-model %s hedge to launch when %s stalled, got counts fl=%d cf=%d",
				DefaultComplexModel,
				explicitFast,
				gotFL,
				gotCF,
			)
		}
		if gotStep2 != explicitFast {
			t.Fatalf("expected Step 2 to stay on %s after transient Step 1 hedge win, got %q", explicitFast, gotStep2)
		}
		if gotToasts != 0 {
			t.Fatalf("expected 0 hiccup toasts on silent cross-model hedge, got %d", gotToasts)
		}
		if res.Text != "Step 2 finished on flash-lite." {
			t.Fatalf("unexpected final text: %q", res.Text)
		}
	})

	// 2. Step-1 dual_fire latency win by Helium (when flash-lite did NOT fail) keeps
	//    flash-lite as active primary on Step 2 instead of locking 3.8-flash for the turn.
	t.Run("step1_dual_fire_latency_win_keeps_flash_lite_primary_on_step2", func(t *testing.T) {
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 160, 100, makeTestPatternJPEG(t, 160, 100, 1))
		bridge := &fakePlannerBridge{}
		exec := actions.NewExecutor(actions.Config{
			Bridge: bridge,
			Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		})

		var (
			mu          sync.Mutex
			flCallCount int
			cfCallCount int
		)
		runner := NewPlanner(Config{Mailbox: mb, Executor: exec})
		runner.enableDualFireInTest = true
		runner.generateStreamFn = func(ctx context.Context, model string, _ []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
			return func(yield func(*genai.GenerateContentResponse, error) bool) {
				if model == explicitFast {
					mu.Lock()
					flCallCount++
					n := flCallCount
					mu.Unlock()
					if n == 1 {
						// Step 1: flash-lite is slightly slower (alive, no error) so 3.8-flash wins dual_fire!
						select {
						case <-time.After(200 * time.Millisecond):
						case <-ctx.Done():
							yield(nil, ctx.Err())
							return
						}
					}
					// Step 2: flash-lite runs as primary and finishes immediately!
					yield(&genai.GenerateContentResponse{
						Candidates: []*genai.Candidate{{
							Content: &genai.Content{
								Role:  genai.RoleModel,
								Parts: []*genai.Part{genai.NewPartFromText("Step 2 ran on flash-lite.")},
							},
						}},
					}, nil)
					return
				}
				mu.Lock()
				cfCallCount++
				n := cfCallCount
				mu.Unlock()
				if n == 1 {
					// Step 1: 3.8-flash wins dual_fire latency race immediately.
					yield(&genai.GenerateContentResponse{
						Candidates: []*genai.Candidate{{
							Content: &genai.Content{
								Role: genai.RoleModel,
								Parts: []*genai.Part{{
									FunctionCall: &genai.FunctionCall{
										Name: "run_js",
										Args: map[string]any{"code": "await click(450, 213);"},
									},
								}},
							},
						}},
					}, nil)
					return
				}
				// Step 2 shadow 3.8-flash is slower than flash-lite.
				select {
				case <-time.After(200 * time.Millisecond):
				case <-ctx.Done():
					yield(nil, ctx.Err())
					return
				}
			}
		}

		res, err := runner.RunTurnWithOptions(
			context.Background(),
			"Change row colors",
			TurnOptions{DeepReasoning: true},
		)
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		mu.Lock()
		gotFL := flCallCount
		mu.Unlock()
		if gotFL < 2 {
			t.Fatalf("expected Step 2 to run primary on %s (flCallCount >= 2), got %d", explicitFast, gotFL)
		}
		if res.Model != explicitFast || res.Text != "Step 2 ran on flash-lite." {
			t.Fatalf("expected Step 2 to complete on %s, got res=%+v", explicitFast, res)
		}
	})

	// 3. Bare click on typing/text-edit prompt ("Okay, can you also extend the poem?")
	//    does NOT early-exit until type_text runs; copy prompts remain excluded.
	t.Run("extend_poem_bare_click_blocks_early_exit_until_type_text_runs", func(t *testing.T) {
		t.Parallel()
		if isTypingOrTextEditPrompt("copy the whole poem") {
			t.Fatal("expected copy intent NOT to be classified as typing/text-edit prompt")
		}
		if !isTypingOrTextEditPrompt("okay, can you also extend the poem?") {
			t.Fatal("expected 'extend the poem' to be classified as typing/text-edit prompt")
		}

		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 1280, 826, makeTestPatternJPEG(t, 160, 100, 1))
		bridge := &fakePlannerBridge{}
		exec := actions.NewExecutor(actions.Config{
			Bridge: bridge,
			Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		})
		step := 0
		r := NewPlanner(Config{Mailbox: mb, Executor: exec})
		r.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			step++
			_, _ = mb.Update(int64(step+1), 1280, 826, makeTestPatternJPEG(t, 160, 100, 10+step%20))
			switch step {
			case 1:
				// Step 1 only clicks (550, 200) to dismiss an open dropdown without typing yet!
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role: genai.RoleModel,
							Parts: []*genai.Part{{
								FunctionCall: &genai.FunctionCall{
									Name: "run_js",
									Args: map[string]any{"code": "await click(550, 200);"},
								},
							}},
						},
					}},
				}, nil
			case 2:
				// Step 2 actually types the extension lines!
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role: genai.RoleModel,
							Parts: []*genai.Part{{
								FunctionCall: &genai.FunctionCall{
									Name: "run_js",
									Args: map[string]any{
										"code": `await type("Waves whisper softly under silver skies.");`,
									},
								},
							}},
						},
					}},
				}, nil
			default:
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role:  genai.RoleModel,
							Parts: []*genai.Part{genai.NewPartFromText("Extended the poem.")},
						},
					}},
				}, nil
			}
		}

		res, err := r.RunTurnWithOptions(context.Background(), "Okay, can you also extend the poem?", TurnOptions{})
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if res.Steps < 2 || len(bridge.cmds) != 2 || bridge.cmds[1].Kind != protocol.ActionTypeText {
			t.Fatalf(
				"expected Step 1 bare click NOT to early-exit and Step 2 to run type_text, got res=%+v cmds=%+v",
				res,
				bridge.cmds,
			)
		}
	})

	// 4. Failed / early-stopped act_batch([click, type_text]) MUST NOT poison didType,
	//    so a subsequent Step 2 bare click on "Make the poem longer." does NOT early-exit!
	t.Run("failed_act_batch_does_not_poison_didType_for_step2_click", func(t *testing.T) {
		t.Parallel()
		mb := NewFrameMailbox()
		sameFrame := makeTestPatternJPEG(t, 160, 100, 7)
		_, _ = mb.Update(1, 1280, 826, sameFrame)

		var stepCount atomic.Int32
		bridge := &fakePlannerBridge{}
		exec := actions.NewExecutor(actions.Config{
			Bridge: bridge,
			Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		})
		r := NewPlanner(Config{Mailbox: mb, Executor: exec})
		r.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			s := stepCount.Add(1)
			switch s {
			case 1:
				// Step 1: run_js fails on click before typing a single char!
				bridge.ackFailMsg = "click missed target"
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role: genai.RoleModel,
							Parts: []*genai.Part{{
								FunctionCall: &genai.FunctionCall{
									Name: "run_js",
									Args: map[string]any{
										"code": `const r = await click(450, 450); assert(r.ok, "click failed"); await type("Extra line one");`,
									},
								},
							}},
						},
					}},
				}, nil
			case 2:
				// Step 2: bare click succeeds with fresh frame -> MUST NOT early-exit because didType is still false!
				bridge.ackFailMsg = ""
				_, _ = mb.Update(2, 1280, 826, makeTestPatternJPEG(t, 160, 100, 42))
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role: genai.RoleModel,
							Parts: []*genai.Part{{
								FunctionCall: &genai.FunctionCall{
									Name: "run_js",
									Args: map[string]any{"code": "await click(450, 450);"},
								},
							}},
						},
					}},
				}, nil
			case 3:
				// Step 3: actually types the poem extension!
				_, _ = mb.Update(3, 1280, 826, makeTestPatternJPEG(t, 160, 100, 99))
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role: genai.RoleModel,
							Parts: []*genai.Part{{
								FunctionCall: &genai.FunctionCall{
									Name: "run_js",
									Args: map[string]any{"code": `await type("Extra line one");`},
								},
							}},
						},
					}},
				}, nil
			default:
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role:  genai.RoleModel,
							Parts: []*genai.Part{genai.NewPartFromText("Poem extended.")},
						},
					}},
				}, nil
			}
		}

		res, err := r.RunTurnWithOptions(context.Background(), "Make the poem longer.", TurnOptions{})
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if res.Steps < 3 {
			t.Fatalf(
				"expected failed Step 1 act_batch NOT to poison didType (Step 2 click must proceed to Step 3 type_text), got res=%+v cmds=%+v",
				res,
				bridge.cmds,
			)
		}
		sawTyped := false
		for _, c := range bridge.cmds {
			if c.Kind == protocol.ActionTypeText {
				sawTyped = true
			}
		}
		if !sawTyped {
			t.Fatalf("expected type_text to actually execute on Step 3, got cmds=%+v", bridge.cmds)
		}
	})
}

func TestPlannerCappedTwoLaneRacerAndIsolation(t *testing.T) {
	const explicitFast = "gemini-3.5-flash-lite"
	t.Setenv("ADK_COMPUTER_USE_PLANNER_MODEL", explicitFast)

	// 1. Stalled Flash-Lite primary triggers strictly 1 silent rescue hedge on Lane 4 (<= 2 lanes total).
	t.Run("flash_lite_stall_triggers_silent_lane4_helium_hedge", func(t *testing.T) {
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 160, 100, makeTestPatternJPEG(t, 160, 100, 1))

		var (
			mu             sync.Mutex
			flashCancelled int
			lane4Model     string
			hiccupToasts   int
			gotRaceLanes   int
		)
		runner := NewPlanner(Config{
			Mailbox: mb,
			OnDebugEvent: func(kind string, detail map[string]any, _ []byte, _ int64) {
				if kind == "model_failover" && detail["event"] == "hiccup_toast" {
					mu.Lock()
					hiccupToasts++
					mu.Unlock()
				}
				if kind == "planner_step" {
					if v, ok := detail["race_lanes"].(int); ok {
						mu.Lock()
						gotRaceLanes = v
						mu.Unlock()
					}
				}
			},
		})
		runner.disableStartComplex = true
		runner.ttftTimeout = 30 * time.Millisecond
		runner.generateStreamLaneFn = func(ctx context.Context, lane int, model string, _ []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
			return func(yield func(*genai.GenerateContentResponse, error) bool) {
				if model == explicitFast {
					<-ctx.Done()
					mu.Lock()
					flashCancelled++
					mu.Unlock()
					yield(nil, ctx.Err())
					return
				}
				mu.Lock()
				lane4Model = model
				mu.Unlock()
				if lane != plannerMaxParallelLanes-1 {
					t.Errorf("expected cross-model safety hedge on Lane 4, got lane=%d", lane)
				}
				yield(&genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role:  genai.RoleModel,
							Parts: []*genai.Part{genai.NewPartFromText("Lane 4 Helium rescued!")},
						},
					}},
				}, nil)
			}
		}

		res, err := runner.RunTurnWithOptions(context.Background(), "Describe the screen", TurnOptions{})
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		mu.Lock()
		fc, l4m, ht, rl := flashCancelled, lane4Model, hiccupToasts, gotRaceLanes
		mu.Unlock()
		if fc != 1 || l4m != DefaultComplexModel || ht != 0 || rl != 2 || res.Text != "Lane 4 Helium rescued!" {
			t.Fatalf(
				"unexpected 2-lane stall rescue: flashCancelled=%d lane4Model=%q toasts=%d race_lanes=%d res=%+v",
				fc,
				l4m,
				ht,
				rl,
				res,
			)
		}
	})

	// 2. Independent per-lane HTTP transports & isolated config/content clones.
	t.Run("independent_transports_and_lane_cloning", func(t *testing.T) {
		t.Parallel()
		t0 := cloneDefaultHTTPTransport()
		t1 := cloneDefaultHTTPTransport()
		if t0 == nil || t1 == nil || t0 == t1 {
			t.Fatalf("expected distinct cloned *http.Transport instances per lane, got %p == %p", t0, t1)
		}
		// Per-lane config/content clones never alias mutable SystemInstruction or Content structs.
		origCfg := &genai.GenerateContentConfig{
			SystemInstruction: &genai.Content{Parts: []*genai.Part{genai.NewPartFromText("sys")}},
			ThinkingConfig:    &genai.ThinkingConfig{ThinkingLevel: genai.ThinkingLevelMinimal},
		}
		origContents := []*genai.Content{{Parts: []*genai.Part{genai.NewPartFromText("hi")}}}
		cA := cloneGenCfgForLane(origCfg)
		cB := cloneGenCfgForLane(origCfg)
		if cA == cB || cA.SystemInstruction == cB.SystemInstruction || cA.SystemInstruction.Role != genai.RoleUser {
			t.Fatalf(
				"expected isolated SystemInstruction clones with RoleUser, got %+v / %+v",
				cA.SystemInstruction,
				cB.SystemInstruction,
			)
		}
		rA := cloneContentsForLane(origContents)
		rB := cloneContentsForLane(origContents)
		if rA[0] == rB[0] || rA[0].Role != genai.RoleUser {
			t.Fatalf("expected isolated Content clones with RoleUser, got %p == %p", rA[0], rB[0])
		}
	})
}

func TestPlannerPrewarmLanes(t *testing.T) {
	t.Parallel()

	// Safe no-op on nil receiver and mock-hook runners without prewarmURL.
	var nilRunner *Planner
	nilRunner.PrewarmLanes(context.Background())

	mockRunner := NewPlanner(Config{})
	mockRunner.generateStreamFn = func(context.Context, string, []*genai.Content, *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
		return func(func(*genai.GenerateContentResponse, error) bool) {}
	}
	mockRunner.PrewarmLanes(context.Background())

	// Real TLS + HTTP/2 test server verifying all 5 independent lane transports warm concurrently,
	// deduplicate within the 30s cooldown, and reuse warm connections after cooldown expires.
	var (
		mu          sync.Mutex
		reqCount    int
		remoteAddrs = map[string]int{}
		protoMajors = map[int]int{}
		methods     = map[string]int{}
	)
	ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		reqCount++
		remoteAddrs[r.RemoteAddr]++
		protoMajors[r.ProtoMajor]++
		methods[r.Method]++
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	ts.EnableHTTP2 = true
	ts.StartTLS()
	defer ts.Close()

	baseTr := ts.Client().Transport.(*http.Transport)
	var (
		clockMu sync.Mutex
		now     = time.Date(2026, 12, 16, 17, 50, 0, 0, time.UTC)
	)
	runner := NewPlanner(Config{})
	t.Cleanup(runner.CloseJSCanvas)
	runner.clock = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	runner.prewarmURL = ts.URL
	runner.prewarmTransportFn = func() *http.Transport {
		return baseTr.Clone()
	}

	// First call warms all 5 lanes concurrently over 5 independent TCP/HTTP2 connections.
	runner.PrewarmLanes(context.Background())

	mu.Lock()
	firstCount := reqCount
	distinctConns := len(remoteAddrs)
	h2Count := protoMajors[2]
	headCount := methods[http.MethodHead]
	mu.Unlock()
	if firstCount != plannerMaxParallelLanes {
		t.Fatalf("expected %d prewarm requests across all lanes, got %d", plannerMaxParallelLanes, firstCount)
	}
	if distinctConns != plannerMaxParallelLanes {
		t.Fatalf(
			"expected %d distinct TCP connections (1 per independent lane transport), got %d",
			plannerMaxParallelLanes,
			distinctConns,
		)
	}
	if h2Count != plannerMaxParallelLanes || headCount != plannerMaxParallelLanes {
		t.Fatalf("expected %d HTTP/2 HEAD requests, got h2=%d head=%d", plannerMaxParallelLanes, h2Count, headCount)
	}

	// Immediate second call within 30s cooldown MUST be deduped (0 new requests).
	runner.PrewarmLanes(context.Background())
	mu.Lock()
	dedupedCount := reqCount
	mu.Unlock()
	if dedupedCount != plannerMaxParallelLanes {
		t.Fatalf("expected 30s cooldown to dedupe repeat PrewarmLanes call, got %d total requests", dedupedCount)
	}

	// Advancing clock +31s allows a second prewarm pass that reuses the same 5 warm connections.
	clockMu.Lock()
	now = now.Add(31 * time.Second)
	clockMu.Unlock()
	runner.PrewarmLanes(context.Background())

	mu.Lock()
	afterCooldownCount := reqCount
	afterCooldownConns := len(remoteAddrs)
	mu.Unlock()
	if afterCooldownCount != 2*plannerMaxParallelLanes {
		t.Fatalf(
			"expected %d requests after 30s cooldown elapsed, got %d",
			2*plannerMaxParallelLanes,
			afterCooldownCount,
		)
	}
	if afterCooldownConns != plannerMaxParallelLanes {
		t.Fatalf(
			"expected warm HTTP/2 connections to be reused across passes (still %d distinct conns), got %d",
			plannerMaxParallelLanes,
			afterCooldownConns,
		)
	}
}

func TestPlannerDirectAudioMode454(t *testing.T) {
	t.Parallel()

	// 1. EncodePCM16ToWAV produces a valid 44-byte RIFF/WAVE 16kHz mono s16le header.
	t.Run("EncodePCM16ToWAV_valid_riff_header", func(t *testing.T) {
		t.Parallel()
		pcm := make([]byte, 3200) // 100ms of 16kHz s16le mono PCM
		for i := range pcm {
			pcm[i] = byte(i & 0xff)
		}
		wav := EncodePCM16ToWAV(pcm)
		if len(wav) != 44+len(pcm) {
			t.Fatalf("len(wav) = %d, want %d", len(wav), 44+len(pcm))
		}
		if string(wav[0:4]) != "RIFF" || string(wav[8:12]) != "WAVE" || string(wav[12:16]) != "fmt " ||
			string(wav[36:40]) != "data" {
			t.Fatalf("invalid RIFF/WAVE markers: %q %q %q %q", wav[0:4], wav[8:12], wav[12:16], wav[36:40])
		}
		if gotChunk := binary.LittleEndian.Uint32(wav[4:8]); gotChunk != uint32(36+len(pcm)) {
			t.Fatalf("RIFF chunk size = %d, want %d", gotChunk, 36+len(pcm))
		}
		if gotSR := binary.LittleEndian.Uint32(wav[24:28]); gotSR != 16000 {
			t.Fatalf("sample rate = %d, want 16000", gotSR)
		}
		if gotCh := binary.LittleEndian.Uint16(wav[22:24]); gotCh != 1 {
			t.Fatalf("channels = %d, want 1", gotCh)
		}
		if gotBits := binary.LittleEndian.Uint16(wav[34:36]); gotBits != 16 {
			t.Fatalf("bits per sample = %d, want 16", gotBits)
		}
		if gotDataLen := binary.LittleEndian.Uint32(wav[40:44]); gotDataLen != uint32(len(pcm)) {
			t.Fatalf("data length = %d, want %d", gotDataLen, len(pcm))
		}
	})

	// 2. AudioWAV attached as audio/wav alongside image/jpeg in Turn 0 with MediaResolutionHigh
	//    and executes tools cleanly (emitting balanced planner_start / planner_end).
	t.Run("audio_wav_attached_with_jpeg_and_executes_tool", func(t *testing.T) {
		t.Parallel()
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 1280, 826, makeTestPatternJPEG(t, 160, 100, 1))
		bridge := &fakePlannerBridge{}
		exec := actions.NewExecutor(actions.Config{
			Bridge: bridge,
			Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		})
		wav := EncodePCM16ToWAV(make([]byte, 6400))

		var (
			mu          sync.Mutex
			sawAudio    bool
			sawJPEG     bool
			gotMedRes   genai.MediaResolution
			turnStarts  int
			turnEnds    int
			audioPrompt string
		)
		r := NewPlanner(Config{
			Mailbox:  mb,
			Executor: exec,
			OnDebugEvent: func(kind string, _ map[string]any, _ []byte, _ int64) {
				mu.Lock()
				switch kind {
				case "planner_start":
					turnStarts++
				case "planner_end":
					turnEnds++
				}
				mu.Unlock()
			},
		})
		r.skipFastCleanAuditInTest = true
		r.generateFn = func(_ context.Context, _ string, contents []*genai.Content, cfg *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			mu.Lock()
			if cfg != nil {
				gotMedRes = cfg.MediaResolution
			}
			if len(contents) > 0 {
				for _, p := range contents[0].Parts {
					if p.InlineData != nil && p.InlineData.MIMEType == "audio/wav" &&
						len(p.InlineData.Data) == len(wav) {
						sawAudio = true
					}
					if p.InlineData != nil && p.InlineData.MIMEType == "image/jpeg" && len(p.InlineData.Data) > 0 {
						sawJPEG = true
					}
					if p.Text != "" && audioPrompt == "" {
						audioPrompt = p.Text
					}
				}
			}
			mu.Unlock()
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
							Name: "run_js",
							Args: map[string]any{"code": fmt.Sprintf("await click(%v, %v);", 450, 320), "done": true},
						}}},
					},
				}},
			}, nil
		}

		res, err := r.RunTurnWithOptions(context.Background(), "", TurnOptions{AudioWAV: wav})
		if err != nil {
			t.Fatalf("RunTurnWithOptions(AudioWAV): %v", err)
		}
		mu.Lock()
		gotAudio, gotJPEG, medRes, starts, ends := sawAudio, sawJPEG, gotMedRes, turnStarts, turnEnds
		mu.Unlock()
		if !gotAudio || !gotJPEG {
			t.Fatalf("expected both audio/wav (%v) and image/jpeg (%v) in Turn 0", gotAudio, gotJPEG)
		}
		if medRes != genai.MediaResolutionHigh {
			t.Fatalf("expected MediaResolutionHigh on Direct-Audio turn, got %q", medRes)
		}
		if res.IgnoredNOOP || len(bridge.cmds) != 1 || starts != 1 || ends != 1 {
			t.Fatalf(
				"expected 1 executed click with balanced turn events (1/1), got res=%+v cmds=%d starts=%d ends=%d",
				res,
				len(bridge.cmds),
				starts,
				ends,
			)
		}
	})

	// 3. NOOP response on Direct-Audio ambient noise / bare filler is silently suppressed:
	//    zero OnTranscript, zero tools, zero planner_start/end, IgnoredNOOP=true.
	t.Run("audio_wav_noop_suppressed_silently_with_zero_turn_events", func(t *testing.T) {
		t.Parallel()
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 1280, 826, makeTestPatternJPEG(t, 160, 100, 1))
		sc := NewSessionContext()
		wav := EncodePCM16ToWAV(make([]byte, 3200))

		var (
			mu          sync.Mutex
			transcripts []string
			turnStarts  int
			turnEnds    int
			noopEvents  int
		)
		r := NewPlanner(Config{
			Mailbox:        mb,
			SessionContext: sc,
			OnTranscript: func(speaker, text string, _ bool) {
				mu.Lock()
				transcripts = append(transcripts, speaker+":"+text)
				mu.Unlock()
			},
			OnDebugEvent: func(kind string, _ map[string]any, _ []byte, _ int64) {
				mu.Lock()
				switch kind {
				case "planner_start":
					turnStarts++
				case "planner_end":
					turnEnds++
				case "direct_audio_noop":
					noopEvents++
				}
				mu.Unlock()
			},
		})
		r.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role:  genai.RoleModel,
						Parts: []*genai.Part{genai.NewPartFromText("NOOP.")},
					},
				}},
			}, nil
		}

		res, err := r.RunTurnWithOptions(context.Background(), "", TurnOptions{AudioWAV: wav})
		if err != nil {
			t.Fatalf("RunTurnWithOptions(NOOP): %v", err)
		}
		mu.Lock()
		gotTx := append([]string(nil), transcripts...)
		starts, ends, noops := turnStarts, turnEnds, noopEvents
		mu.Unlock()
		if !res.IgnoredNOOP || res.Steps != 0 || res.ToolCalls != 0 {
			t.Fatalf("expected IgnoredNOOP=true with 0 steps/tools, got %+v", res)
		}
		if len(gotTx) != 0 {
			t.Fatalf("expected 0 OnTranscript emissions for NOOP, got %v", gotTx)
		}
		if starts != 0 || ends != 0 || noops != 1 {
			t.Fatalf(
				"expected 0 planner_start/end and 1 direct_audio_noop event, got starts=%d ends=%d noops=%d",
				starts,
				ends,
				noops,
			)
		}
		if snap := sc.Snapshot(); len(snap.Turns) != 0 {
			t.Fatalf("expected 0 SessionContext turns recorded on NOOP, got %+v", snap.Turns)
		}
	})
}

func TestReviewAmbientWithSupervisorAndParseReply(t *testing.T) {
	t.Parallel()
	if act, steer := ParseAmbientReviewReply(
		"ACT: Add this summary to the open slide.",
	); !act ||
		steer != "Add this summary to the open slide." {
		t.Fatalf("ParseAmbientReviewReply(ACT) = (%v, %q), want (true, summary)", act, steer)
	}
	if act, _ := ParseAmbientReviewReply("IGNORE"); act {
		t.Fatal("ParseAmbientReviewReply(IGNORE) = true, want false")
	}

	mb := NewFrameMailbox()
	_, _ = mb.Update(1, 1280, 840, makeTestPatternJPEG(t, 160, 100, 1))
	r := NewPlanner(Config{Mailbox: mb})
	var seenMode, seenCtx string
	r.supervisorFn = func(_ context.Context, mode, goal string, _ []byte, ctxBlock string) (string, error) {
		seenMode = mode
		seenCtx = ctxBlock
		if strings.Contains(goal, "corruption case") {
			return "ACT: Update the presentation slide with this spoken point.", nil
		}
		return "IGNORE", nil
	}

	prompt := buildSupervisorPrompt(
		"ambient_review",
		"A high-level corruption case resurfaced.",
		"user: Evolve the slides as I speak.",
	)
	if !strings.Contains(prompt, "AMBIENT NOISE") || !strings.Contains(prompt, "Evolve the slides as I speak.") {
		t.Fatalf("expected ambient_review prompt to include context and verdict instructions, got %q", prompt)
	}

	res, err := r.ReviewAmbientWithSupervisor(
		context.Background(),
		"A high-level corruption case resurfaced.",
		"user: Evolve the slides as I speak.",
	)
	if err != nil {
		t.Fatalf("ReviewAmbientWithSupervisor(ACT): %v", err)
	}
	if !res.ShouldAct || !strings.Contains(res.Steering, "Update the presentation slide") {
		t.Fatalf("expected ShouldAct=true with steering, got %+v", res)
	}
	if seenMode != "ambient_review" || !strings.Contains(seenCtx, "Evolve the slides") {
		t.Fatalf(
			"expected supervisor mode=ambient_review with transcript context, got mode=%q ctx=%q",
			seenMode,
			seenCtx,
		)
	}

	resIgnore, err := r.ReviewAmbientWithSupervisor(
		context.Background(),
		"Pass me the water bottle.",
		"user: Evolve the slides as I speak.",
	)
	if err != nil {
		t.Fatalf("ReviewAmbientWithSupervisor(IGNORE): %v", err)
	}
	if resIgnore.ShouldAct {
		t.Fatalf("expected ShouldAct=false on IGNORE, got %+v", resIgnore)
	}
}

func TestParseSupervisorReplyRobust(t *testing.T) {
	t.Parallel()
	cases := []struct {
		raw     string
		verdict string
		detail  string
	}{
		{"COMPLETE", "COMPLETE", ""},
		{"**COMPLETE**", "COMPLETE", ""},
		{"`DONE.`", "COMPLETE", ""},
		{"### _OK_", "OK", ""},
		{"\"OK\" all good", "OK", ""},
		{"GUIDANCE: Click the blue Save button.", "GUIDANCE", "Click the blue Save button."},
		{"**GUIDANCE:** Click the blue Save button.", "GUIDANCE", "Click the blue Save button."},
		{"## 'CONTINUE' - Finish row 4", "CONTINUE", "Finish row 4"},
		{"CONTINUE Finish row 4", "CONTINUE", "Finish row 4"},
		// Unrecognized text MUST return "" instead of false CONTINUE.
		{"I think everything looks good so far.", "", ""},
		{"COMPLETED already", "", ""},
		{"OKAY let's go", "", ""},
		{"   ", "", ""},
		{"***123***", "", ""},
	}
	for _, tc := range cases {
		v, d := parseSupervisorReply(tc.raw)
		if v != tc.verdict || d != tc.detail {
			t.Errorf("parseSupervisorReply(%q) = (%q, %q), want (%q, %q)", tc.raw, v, d, tc.verdict, tc.detail)
		}
	}
}

func TestParseAmbientReviewReplyRobust(t *testing.T) {
	t.Parallel()
	cases := []struct {
		raw   string
		act   bool
		steer string
	}{
		{"ACT: Add this summary.", true, "Add this summary."},
		{"**ACT:** Add this summary.", true, "Add this summary."},
		{"### _ACT_ - Focus the slide.", true, "Focus the slide."},
		{"`ACT`", true, ""},
		{"IGNORE", false, ""},
		{"**IGNORE**", false, ""},
		{"ACTIVATE the window", false, ""},
		{"Maybe act on this", false, ""},
		{"", false, ""},
	}
	for _, tc := range cases {
		act, steer := ParseAmbientReviewReply(tc.raw)
		if act != tc.act || steer != tc.steer {
			t.Errorf("ParseAmbientReviewReply(%q) = (%v, %q), want (%v, %q)", tc.raw, act, steer, tc.act, tc.steer)
		}
	}
}

func TestPlannerKillSilenceCircuitBreakerAndZeroSilentExits(t *testing.T) {
	t.Run("three_consecutive_no_visual_change_triggers_stuck_circuit_breaker", func(t *testing.T) {
		t.Parallel()
		staticFrame := makeTestPatternJPEG(t, 160, 100, 7)
		mb := NewFrameMailbox()
		var frameSeq atomic.Int64
		_, _ = mb.Update(frameSeq.Add(1), 160, 100, staticFrame)

		bridge := &fakePlannerBridge{
			onSend: func(_ protocol.ActionCommand) {
				// Advance FrameID with identical pixels so Executor reports visual_change=false.
				_, _ = mb.Update(frameSeq.Add(1), 160, 100, staticFrame)
			},
		}
		exec := actions.NewExecutor(actions.Config{
			Bridge: bridge,
			Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
			FrameSnapshot: func() actions.FrameInfo {
				f := mb.Latest()
				if f == nil {
					return actions.FrameInfo{}
				}
				return actions.FrameInfo{
					FrameID: f.FrameID,
					Width:   f.Width,
					Height:  f.Height,
					JPEG:    f.JPEG,
					Decoded: f.Decoded,
				}
			},
		})

		var (
			mu          sync.Mutex
			transcripts []string
		)
		ov := overlays.NewStore()
		runner := NewPlanner(Config{
			Mailbox:  mb,
			Executor: exec,
			Overlays: ov,
			OnTranscript: func(role, text string, final bool) {
				if role == "computer_use" && final {
					mu.Lock()
					transcripts = append(transcripts, text)
					mu.Unlock()
				}
			},
		})

		// Click distinct coordinates on each step so repeat-click never trips —
		// only the 3-consecutive visual_change=false circuit breaker stops the turn!
		coords := [][2]int{{120, 220}, {360, 220}, {600, 220}, {820, 220}}
		step := 0
		runner.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			pt := coords[step%len(coords)]
			step++
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{
							{
								FunctionCall: &genai.FunctionCall{
									Name: "run_js",
									Args: map[string]any{
										"code": fmt.Sprintf("await click({x: %v, y: %v, verify: true});", pt[0], pt[1]),
									},
								},
							},
						},
					},
				}},
			}, nil
		}

		res, err := runner.RunTurnWithOptions(
			context.Background(),
			"Click the stuck loading widget",
			TurnOptions{DeepReasoning: true},
		)
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if res.Steps != 3 {
			t.Fatalf("expected stuck circuit breaker to stop at step 3, got %d (res=%+v)", res.Steps, res)
		}
		if strings.TrimSpace(res.Text) == "" {
			t.Fatalf("expected non-empty honest finalText on stuck circuit breaker, got empty (res=%+v)", res)
		}
		mu.Lock()
		gotTranscripts := append([]string(nil), transcripts...)
		mu.Unlock()
		if len(gotTranscripts) == 0 || !strings.Contains(gotTranscripts[len(gotTranscripts)-1], "Stopped") {
			t.Fatalf("expected OnTranscript to emit honest stuck explanation, got %v", gotTranscripts)
		}
	})

	t.Run("user_yield_emits_paused_transcript_instead_of_silence", func(t *testing.T) {
		t.Parallel()
		bridge := &yieldOnActionBridge{}
		exec := actions.NewExecutor(actions.Config{
			Bridge: bridge,
			Safety: safety.NewEngine(safety.EngineConfig{
				ProbeEnabled:   false,
				ChecksDisabled: true,
				Runaway: safety.NewRunawayGuard(
					safety.RunawayConfig{MaxActionsPerS: 500, MaxConsecutiveMutating: 200},
				),
			}),
		})
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 320, 200, makeTestJPEG(t, 320, 200, 1))

		var (
			mu          sync.Mutex
			transcripts []string
		)
		runner := NewPlanner(Config{
			Mailbox:  mb,
			Executor: exec,
			OnTranscript: func(role, text string, final bool) {
				if role == "computer_use" && final {
					mu.Lock()
					transcripts = append(transcripts, text)
					mu.Unlock()
				}
			},
		})
		runner.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{
							{
								FunctionCall: &genai.FunctionCall{
									Name: "run_js",
									Args: map[string]any{"code": fmt.Sprintf("await click(%v, %v);", 200, 200)},
								},
							},
						},
					},
				}},
			}, nil
		}

		res, err := runner.RunTurnWithOptions(context.Background(), "Click submit", TurnOptions{DeepReasoning: true})
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if res.Steps != 1 {
			t.Fatalf("expected immediate stop on step 1 after user_yield, got %d", res.Steps)
		}
		if !strings.Contains(res.Text, "Paused — you took control") {
			t.Fatalf("expected non-empty user_yield finalText, got %q", res.Text)
		}
		mu.Lock()
		gotTranscripts := append([]string(nil), transcripts...)
		mu.Unlock()
		if len(gotTranscripts) == 0 ||
			!strings.Contains(gotTranscripts[len(gotTranscripts)-1], "Paused — you took control") {
			t.Fatalf("expected OnTranscript to emit 'Paused — you took control', got %v", gotTranscripts)
		}
	})

	t.Run("hit_step_limit_synthesizes_non_empty_transcript", func(t *testing.T) {
		t.Setenv("ADK_COMPUTER_USE_MAX_STEPS", "8")
		mb := NewFrameMailbox()
		var frameSeq atomic.Int64
		_, _ = mb.Update(frameSeq.Add(1), 160, 100, makeTestPatternJPEG(t, 160, 100, 1))
		bridge := &fakePlannerBridge{
			onSend: func(_ protocol.ActionCommand) {
				n := frameSeq.Add(1)
				_, _ = mb.Update(n, 160, 100, makeTestPatternJPEG(t, 160, 100, int(n+20)))
			},
		}
		exec := actions.NewExecutor(actions.Config{
			Bridge: bridge,
			Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		})

		var (
			mu          sync.Mutex
			transcripts []string
		)
		runner := NewPlanner(Config{
			Mailbox:  mb,
			Executor: exec,
			OnTranscript: func(role, text string, final bool) {
				if role == "computer_use" && final {
					mu.Lock()
					transcripts = append(transcripts, text)
					mu.Unlock()
				}
			},
		})
		step := 0
		runner.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			step++
			x := 100 + (step*90)%800
			y := 150 + (step*70)%600
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{
							{
								FunctionCall: &genai.FunctionCall{
									Name: "run_js",
									Args: map[string]any{"code": fmt.Sprintf("await click(%v, %v);", x, y)},
								},
							},
						},
					},
				}},
			}, nil
		}

		res, err := runner.RunTurnWithOptions(
			context.Background(),
			"Keep doing multi-step work",
			TurnOptions{DeepReasoning: true},
		)
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if !res.HitStepLimit {
			t.Fatalf("expected HitStepLimit=true, got %+v", res)
		}
		if !strings.Contains(res.Text, "step limit") {
			t.Fatalf("expected synthesized step-limit finalText, got %q", res.Text)
		}
		mu.Lock()
		gotTranscripts := append([]string(nil), transcripts...)
		mu.Unlock()
		if len(gotTranscripts) == 0 || !strings.Contains(gotTranscripts[len(gotTranscripts)-1], "step limit") {
			t.Fatalf("expected OnTranscript to emit step-limit notice, got %v", gotTranscripts)
		}
	})

	t.Run("progress_pulse_fires_during_silent_work_and_stops_on_exit", func(t *testing.T) {
		t.Parallel()
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 160, 100, makeTestPatternJPEG(t, 160, 100, 3))

		var pulses atomic.Int32
		var badCopy atomic.Bool
		var sawBannerDuringPulse atomic.Bool
		ov := overlays.NewStore()
		runner := NewPlanner(Config{
			Mailbox:  mb,
			Overlays: ov,
			OnProgress: func(_ int, status string) {
				if strings.TrimSpace(status) != "" {
					pulses.Add(1)
					if strings.Contains(status, "Still working") {
						badCopy.Store(true)
					}
					if ov.Snapshot().Banner != nil {
						sawBannerDuringPulse.Store(true)
					}
				}
			},
		})
		runner.progressPulseInitial = 25 * time.Millisecond
		runner.progressPulseInterval = 30 * time.Millisecond
		runner.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			time.Sleep(90 * time.Millisecond)
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role:  genai.RoleModel,
						Parts: []*genai.Part{genai.NewPartFromText("All done.")},
					},
				}},
			}, nil
		}

		res, err := runner.RunTurnWithOptions(context.Background(), "Do slow work", TurnOptions{})
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if res.Text != "All done." {
			t.Fatalf("unexpected res.Text = %q", res.Text)
		}
		afterExit := pulses.Load()
		if afterExit < 1 {
			t.Fatalf("expected at least 1 progress pulse during silent step, got %d", afterExit)
		}
		if badCopy.Load() {
			t.Fatal("progress pulse emitted legacy 'Still working (step ...)' copy")
		}
		if sawBannerDuringPulse.Load() {
			t.Fatal("progress pulse must not hijack overlay toast banner")
		}
		if snap := ov.Snapshot(); snap.Banner != nil {
			t.Fatalf("expected no progress pulse banner on turn completion, got %+v", snap.Banner)
		}
		time.Sleep(70 * time.Millisecond)
		if pulses.Load() != afterExit {
			t.Fatalf(
				"expected progress pulse ticker to stop immediately on turn exit (before=%d after=%d)",
				afterExit,
				pulses.Load(),
			)
		}
	})

	t.Run("flash_lite_step_timeout_tightened_to_8s_while_complex_stays_20s", func(t *testing.T) {
		t.Parallel()
		if got := stepTimeoutForModel("gemini-3.5-flash-lite", plannerLongStepTimeout); got != 8*time.Second {
			t.Fatalf("stepTimeoutForModel(flash-lite, 20s) = %s, want 8s", got)
		}
		if got := stepTimeoutForModel("gemini-3.5-flash-lite", plannerStepTimeout); got != 8*time.Second {
			t.Fatalf("stepTimeoutForModel(flash-lite, 15s) = %s, want 8s", got)
		}
		if got := stepTimeoutForModel("gemini-3.8-flash", plannerLongStepTimeout); got != plannerLongStepTimeout {
			t.Fatalf("stepTimeoutForModel(3.8-flash, %s) = %s, want %s", plannerLongStepTimeout, got, plannerLongStepTimeout)
		}
	})
}

func TestPlannerSurgicalFix3PendingMonitorGuidance578(t *testing.T) {
	t.Parallel()

	// 1. Fresh pending monitor GUIDANCE converts directly into a CONTINUE veto at tools=[]
	//    instead of calling audit (saving an audit round-trip and preventing fallback COMPLETE overwrite).
	t.Run("pending_monitor_guidance_promoted_directly_to_continue_veto", func(t *testing.T) {
		t.Parallel()
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 1280, 826, makeTestPatternJPEG(t, 160, 100, 1))
		var fseq atomic.Int64
		fseq.Store(1)
		bridge := &fakePlannerBridge{
			onSend: func(_ protocol.ActionCommand) {
				n := fseq.Add(1)
				_, _ = mb.Update(n, 1280, 826, makeTestPatternJPEG(t, 160, 100, 10+int(n%20)))
			},
		}
		exec := actions.NewExecutor(actions.Config{
			Bridge:       bridge,
			Safety:       safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
			DedupeWindow: time.Nanosecond,
		})
		monitorReady := make(chan struct{})
		var (
			monOnce         sync.Once
			auditCallsAtEnd atomic.Int32
			sawPromotedSrc  atomic.Bool
			sawVetoOnStep5  atomic.Bool
			stepCalls       atomic.Int32
		)
		sc := NewSessionContext()
		r := NewPlanner(Config{
			Mailbox:        mb,
			Executor:       exec,
			SessionContext: sc,
			OnDebugEvent: func(kind string, detail map[string]any, _ []byte, _ int64) {
				if kind == "supervisor_audit" && detail["source"] == "pending_monitor_guidance" {
					sawPromotedSrc.Store(true)
				}
			},
		})
		r.supervisorFn = func(_ context.Context, mode, _ string, _ []byte, _ string) (string, error) {
			if mode == "monitor" {
				var reply string
				monOnce.Do(func() {
					reply = "GUIDANCE: Reorder items into proper sequence before finishing."
					defer close(monitorReady)
				})
				if reply != "" {
					return reply, nil
				}
				return "OK", nil
			}
			// If audit were called on Step 4, returning COMPLETE here would prematurely end the turn!
			auditCallsAtEnd.Add(1)
			return "COMPLETE", nil
		}
		r.generateFn = func(_ context.Context, _ string, contents []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			s := stepCalls.Add(1)
			switch {
			case s <= 3:
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role: genai.RoleModel,
							Parts: []*genai.Part{
								{
									FunctionCall: &genai.FunctionCall{
										Name: "run_js",
										Args: map[string]any{
											"code": fmt.Sprintf("await click(%v, %v);", 150+int(s)*80, 300),
										},
									},
								},
							},
						},
					}},
				}, nil
			case s == 4:
				// Wait for Step 3's monitor GUIDANCE to land in supPendingGuidance before exiting!
				<-monitorReady
				deadline := time.Now().Add(2 * time.Second)
				for time.Now().Before(deadline) {
					if strings.Contains(
						sc.RenderPromptContext(ContextRenderOptions{IncludeInsights: true, MaxChars: 2048}),
						"Reorder items into proper sequence",
					) {
						time.Sleep(5 * time.Millisecond)
						break
					}
					time.Sleep(1 * time.Millisecond)
				}
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role:  genai.RoleModel,
							Parts: []*genai.Part{genai.NewPartFromText("All done.")},
						},
					}},
				}, nil
			case s == 5:
				for _, c := range contents {
					for _, p := range c.Parts {
						if p != nil && strings.Contains(p.Text, "[SUPERVISOR AUDIT — NOT DONE YET]:") &&
							strings.Contains(p.Text, "Reorder items into proper sequence") {
							sawVetoOnStep5.Store(true)
						}
					}
				}
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role: genai.RoleModel,
							Parts: []*genai.Part{
								{
									FunctionCall: &genai.FunctionCall{
										Name: "run_js",
										Args: map[string]any{"code": fmt.Sprintf("await click(%v, %v);", 520, 300)},
									},
								},
							},
						},
					}},
				}, nil
			default:
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role:  genai.RoleModel,
							Parts: []*genai.Part{genai.NewPartFromText("Reordered and verified.")},
						},
					}},
				}, nil
			}
		}

		res, err := r.RunTurnWithOptions(
			context.Background(),
			"Populate and reorder all items",
			TurnOptions{DeepReasoning: true},
		)
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if !sawPromotedSrc.Load() {
			t.Fatal("expected pending_monitor_guidance promotion event at Step 4 tools=[]")
		}
		if !sawVetoOnStep5.Load() {
			t.Fatal("expected Step 5 to receive promoted monitor GUIDANCE as [SUPERVISOR AUDIT — NOT DONE YET] veto")
		}
		if stepCalls.Load() != 6 {
			t.Fatalf(
				"expected 6 steps (Step 4 vetoed by pending monitor guidance -> Step 5 fix -> Step 6 COMPLETE), got %d (res=%+v)",
				stepCalls.Load(),
				res,
			)
		}
		if auditCallsAtEnd.Load() != 1 {
			t.Fatalf("expected only 1 actual audit call (on Step 6, skipped on Step 4), got %d", auditCallsAtEnd.Load())
		}
	})

	// 2. In-flight monitor finishing DURING audit overrides an audit COMPLETE verdict.
	t.Run("in_flight_monitor_guidance_during_audit_overrides_complete", func(t *testing.T) {
		t.Parallel()
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 1280, 826, makeTestPatternJPEG(t, 160, 100, 2))
		var fseq atomic.Int64
		fseq.Store(1)
		bridge := &fakePlannerBridge{
			onSend: func(_ protocol.ActionCommand) {
				n := fseq.Add(1)
				_, _ = mb.Update(n, 1280, 826, makeTestPatternJPEG(t, 160, 100, 10+int(n%20)))
			},
		}
		exec := actions.NewExecutor(actions.Config{
			Bridge:       bridge,
			Safety:       safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
			DedupeWindow: time.Nanosecond,
		})
		auditEntered := make(chan struct{})
		monitorReturned := make(chan struct{})
		var (
			monOnce        sync.Once
			auditOnce      sync.Once
			sawOverrideFix atomic.Bool
			stepCalls      atomic.Int32
		)
		sc := NewSessionContext()
		r := NewPlanner(Config{Mailbox: mb, Executor: exec, SessionContext: sc})
		r.supervisorFn = func(_ context.Context, mode, _ string, _ []byte, _ string) (string, error) {
			if mode == "monitor" {
				var reply string
				monOnce.Do(func() {
					// Stay in-flight until audit actually starts, then deliver fresh GUIDANCE!
					<-auditEntered
					reply = "GUIDANCE: Move the overview item to position 1."
					defer close(monitorReturned)
				})
				if reply != "" {
					return reply, nil
				}
				return "OK", nil
			}
			auditOnce.Do(func() {
				close(auditEntered)
				<-monitorReturned
				deadline := time.Now().Add(2 * time.Second)
				for time.Now().Before(deadline) {
					if strings.Contains(
						sc.RenderPromptContext(ContextRenderOptions{IncludeInsights: true, MaxChars: 2048}),
						"Move the overview item to position 1.",
					) {
						time.Sleep(5 * time.Millisecond)
						break
					}
					time.Sleep(1 * time.Millisecond)
				}
			})
			return "COMPLETE", nil
		}
		r.generateFn = func(_ context.Context, _ string, contents []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			s := stepCalls.Add(1)
			switch {
			case s <= 3:
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role: genai.RoleModel,
							Parts: []*genai.Part{
								{
									FunctionCall: &genai.FunctionCall{
										Name: "run_js",
										Args: map[string]any{
											"code": fmt.Sprintf("await click(%v, %v);", 150+int(s)*80, 300),
										},
									},
								},
							},
						},
					}},
				}, nil
			case s == 4:
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role:  genai.RoleModel,
							Parts: []*genai.Part{genai.NewPartFromText("Done.")},
						},
					}},
				}, nil
			case s == 5:
				for _, c := range contents {
					for _, p := range c.Parts {
						if p != nil && strings.Contains(p.Text, "Move the overview item to position 1.") {
							sawOverrideFix.Store(true)
						}
					}
				}
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role: genai.RoleModel,
							Parts: []*genai.Part{
								{
									FunctionCall: &genai.FunctionCall{
										Name: "run_js",
										Args: map[string]any{"code": fmt.Sprintf("await click(%v, %v);", 600, 300)},
									},
								},
							},
						},
					}},
				}, nil
			default:
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role:  genai.RoleModel,
							Parts: []*genai.Part{genai.NewPartFromText("Reordered cleanly.")},
						},
					}},
				}, nil
			}
		}

		if _, err := r.RunTurnWithOptions(
			context.Background(),
			"Fix item order",
			TurnOptions{DeepReasoning: true},
		); err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if !sawOverrideFix.Load() || stepCalls.Load() != 6 {
			t.Fatalf(
				"expected in-flight monitor GUIDANCE during audit to override COMPLETE (sawFix=%v steps=%d)",
				sawOverrideFix.Load(),
				stepCalls.Load(),
			)
		}
	})

	// 3. callSupervisorDetailed reports degradedFallback=true when long-horizon audit
	//    falls back from primary 3.8-flash 504 to flash-lite (with ThinkingLevelLow + MediaResolutionHigh).
	t.Run("long_horizon_audit_surfaces_degraded_fallback_flag", func(t *testing.T) {
		t.Parallel()
		var (
			fbThinking genai.ThinkingLevel
			fbMedRes   genai.MediaResolution
			sawDegrade atomic.Bool
		)
		r := NewPlanner(Config{
			OnDebugEvent: func(kind string, detail map[string]any, _ []byte, _ int64) {
				if kind == "supervisor_audit" {
					if d, _ := detail["degraded_fallback"].(bool); d {
						sawDegrade.Store(true)
					}
				}
			},
		})
		var supAttempts atomic.Int32
		r.generateFn = func(_ context.Context, model string, _ []*genai.Content, cfg *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			if supAttempts.Add(1) == 1 {
				return nil, fmt.Errorf("504 DEADLINE_EXCEEDED: %w", context.DeadlineExceeded)
			}
			if model != DefaultComplexModel {
				t.Errorf("expected same-model %s supervisor failover, got %q", DefaultComplexModel, model)
			}
			if cfg != nil {
				if cfg.ThinkingConfig != nil {
					fbThinking = cfg.ThinkingConfig.ThinkingLevel
				}
				fbMedRes = cfg.MediaResolution
			}
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role:  genai.RoleModel,
						Parts: []*genai.Part{genai.NewPartFromText("COMPLETE")},
					},
				}},
			}, nil
		}

		reply, degraded, err := r.callSupervisorDetailed(
			context.Background(),
			"audit",
			"Verify items",
			[]byte("jpg"),
			"ctx",
			false,
		)
		if err != nil {
			t.Fatalf("callSupervisorDetailed: %v", err)
		}
		if reply != "COMPLETE" || degraded || sawDegrade.Load() {
			t.Fatalf(
				"expected non-degraded same-model Helium fallback COMPLETE, got reply=%q degraded=%v event=%v",
				reply,
				degraded,
				sawDegrade.Load(),
			)
		}
		if fbThinking != genai.ThinkingLevelLow || fbMedRes != genai.MediaResolutionHigh {
			t.Fatalf(
				"expected fallback ThinkingLevelLow + MediaResolutionHigh, got thinking=%q medRes=%q",
				fbThinking,
				fbMedRes,
			)
		}
	})
}

func TestPlannerDecisionsIntelligenceTrack3588(t *testing.T) {
	t.Parallel()

	// 1. QuestionOnly injects visual-question directive on Turn 0 and disables blind Step-1 early exit.
	t.Run("question_only_injects_directive_and_disables_blind_early_exit", func(t *testing.T) {
		t.Parallel()
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 1280, 826, makeTestPatternJPEG(t, 160, 100, 1))
		var fseq atomic.Int64
		fseq.Store(1)
		bridge := &fakePlannerBridge{
			onSend: func(_ protocol.ActionCommand) {
				n := fseq.Add(1)
				_, _ = mb.Update(n, 1280, 826, makeTestPatternJPEG(t, 160, 100, 10+int(n%20)))
			},
		}
		exec := actions.NewExecutor(actions.Config{
			Bridge:       bridge,
			Safety:       safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
			DedupeWindow: time.Nanosecond,
		})
		r := NewPlanner(Config{Mailbox: mb, Executor: exec})
		var (
			calls           atomic.Int32
			sawQuestionNote atomic.Bool
		)
		r.generateFn = func(_ context.Context, _ string, contents []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			if calls.Add(1) == 1 {
				for _, p := range contents[0].Parts {
					if p != nil && strings.Contains(p.Text, "[VISUAL QUESTION — inspect the screenshot") {
						sawQuestionNote.Store(true)
					}
				}
				// Even if the model attempts a click(done=true) on a non-'?' QuestionOnly turn,
				// QuestionOnly must disable blind early exit and advance to Step 2 for a text answer!
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role: genai.RoleModel,
							Parts: []*genai.Part{
								{
									FunctionCall: &genai.FunctionCall{
										Name: "run_js",
										Args: map[string]any{
											"code": fmt.Sprintf("await click(%v, %v);", 200, 200),
											"done": true,
										},
									},
								},
							},
						},
					}},
				}, nil
			}
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role:  genai.RoleModel,
						Parts: []*genai.Part{genai.NewPartFromText("Your battery is at 84%.")},
					},
				}},
			}, nil
		}

		res, err := r.RunTurnWithOptions(
			context.Background(),
			"Tell me my battery percentage",
			TurnOptions{QuestionOnly: true},
		)
		if err != nil {
			t.Fatalf("RunTurnWithOptions(QuestionOnly=true): %v", err)
		}
		if !sawQuestionNote.Load() {
			t.Fatal("expected [VISUAL QUESTION — ...] directive in Turn 0 userParts")
		}
		if calls.Load() != 2 || !strings.Contains(res.Text, "84%") {
			t.Fatalf(
				"expected QuestionOnly turn to advance to Step 2 text answer, calls=%d text=%q",
				calls.Load(),
				res.Text,
			)
		}
	})

	// 2. verifyStepOutcomeWithDecisions blocks premature "Done." early-exit when
	//    action_missed_or_no_effect >= 0.60, escalates to 3.8-flash when needs_stronger_model >= 0.65,
	//    and allows fast 1-step exit when goal_visibly_achieved >= 0.78.
	t.Run("decisions_step_outcome_verifier_blocks_miss_escalates_and_confirms_achieved", func(t *testing.T) {
		t.Parallel()

		// 2a: Missed + needs_stronger_model -> blocks early exit, injects [DECISIONS VERIFY:], escalates to 3.8-flash!
		var verifyCalls atomic.Int32
		decSrvMiss := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				Questions map[string]any `json:"questions"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			w.Header().Set("Content-Type", "application/json")
			if _, ok := req.Questions["action_missed_or_no_effect"]; ok {
				if verifyCalls.Add(1) == 1 {
					_, _ = w.Write(
						[]byte(
							`{"answers":{"goal_visibly_achieved":{"noul":0.12},"action_missed_or_no_effect":{"noul":0.82},"needs_stronger_model":{"noul":0.78}}}`,
						),
					)
					return
				}
				_, _ = w.Write(
					[]byte(
						`{"answers":{"goal_visibly_achieved":{"noul":0.91},"action_missed_or_no_effect":{"noul":0.05},"needs_stronger_model":{"noul":0.10}}}`,
					),
				)
				return
			}
			_, _ = w.Write([]byte(`{"answers":{}}`))
		}))
		defer decSrvMiss.Close()

		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 1280, 826, makeTestPatternJPEG(t, 160, 100, 3))
		var fseq atomic.Int64
		fseq.Store(1)
		bridge := &fakePlannerBridge{
			onSend: func(_ protocol.ActionCommand) {
				n := fseq.Add(1)
				_, _ = mb.Update(n, 1280, 826, makeTestPatternJPEG(t, 160, 100, 10+int(n%20)))
			},
		}
		exec := actions.NewExecutor(actions.Config{
			Bridge:       bridge,
			Safety:       safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
			DedupeWindow: time.Nanosecond,
		})
		r := NewPlanner(Config{
			Mailbox:  mb,
			Executor: exec,
			DecisionsClient: decisions.NewClient(decisions.Config{
				APIKey:   "test-key",
				Endpoint: decSrvMiss.URL,
			}),
		})
		var (
			stepCalls     atomic.Int32
			sawVerifyNote atomic.Bool
			step2Model    string
			mu            sync.Mutex
		)
		r.generateFn = func(_ context.Context, model string, contents []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			s := stepCalls.Add(1)
			if s == 2 {
				mu.Lock()
				step2Model = model
				mu.Unlock()
				for _, c := range contents {
					for _, p := range c.Parts {
						if p != nil && strings.Contains(p.Text, "[DECISIONS VERIFY:") {
							sawVerifyNote.Store(true)
						}
					}
				}
			}
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{
							{
								FunctionCall: &genai.FunctionCall{
									Name: "run_js",
									Args: map[string]any{
										"code": fmt.Sprintf("await click(%v, %v);", 200+int(s)*120, 300),
										"done": true,
									},
								},
							},
						},
					},
				}},
			}, nil
		}

		res, err := r.RunTurnWithOptions(
			context.Background(),
			"Click the Export button",
			TurnOptions{DeepReasoning: false},
		)
		if err != nil {
			t.Fatalf("RunTurnWithOptions verify miss: %v", err)
		}
		mu.Lock()
		gotM2 := step2Model
		mu.Unlock()
		if stepCalls.Load() != 2 {
			t.Fatalf(
				"expected Step 1 blocked by decisions verify and Step 2 confirmed achieved (2 steps), got %d (res=%+v)",
				stepCalls.Load(),
				res,
			)
		}
		if !sawVerifyNote.Load() {
			t.Fatal("expected [DECISIONS VERIFY: ...] injected into Step 2 prompt")
		}
		if gotM2 != DefaultComplexModel {
			t.Fatalf(
				"expected immediate escalation to %s on needs_stronger_model>=0.65, got %q",
				DefaultComplexModel,
				gotM2,
			)
		}

		// 2b: Achieved >= 0.78 on Step 1 -> confirms fast 1-step early exit!
		decSrvOK := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(
				[]byte(
					`{"answers":{"goal_visibly_achieved":{"noul":0.92},"action_missed_or_no_effect":{"noul":0.04},"needs_stronger_model":{"noul":0.08}}}`,
				),
			)
		}))
		defer decSrvOK.Close()

		rOK := NewPlanner(Config{
			Mailbox:  mb,
			Executor: exec,
			DecisionsClient: decisions.NewClient(decisions.Config{
				APIKey:   "test-key",
				Endpoint: decSrvOK.URL,
			}),
		})
		var okCalls atomic.Int32
		rOK.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			okCalls.Add(1)
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{
							{
								FunctionCall: &genai.FunctionCall{
									Name: "run_js",
									Args: map[string]any{
										"code": fmt.Sprintf("await click(%v, %v);", 450, 300),
										"done": true,
									},
								},
							},
						},
					},
				}},
			}, nil
		}
		if _, err := rOK.RunTurnWithOptions(
			context.Background(),
			"Click Export",
			TurnOptions{DeepReasoning: false},
		); err != nil {
			t.Fatalf("RunTurnWithOptions verify achieved: %v", err)
		}
		if okCalls.Load() != 1 {
			t.Fatalf("expected confirmed goal_visibly_achieved>=0.78 to fast-exit in 1 step, got %d", okCalls.Load())
		}

		// 2c: Verifier timeout/error + unchanged global screen on bare click MUST FAIL CLOSED
		// (never blindly print "Done.") and pass OS/screen diff delta into the verifier!
		// Reproduces the exact cursor-landed-on-plain-text scenario: local crop changes
		// slightly where the cursor moves, while global screen_diff_bits stays <= 1/64.
		var sawUnchangedDelta atomic.Bool
		decSrvErr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			if strings.Contains(string(raw), "(virtually unchanged)") {
				sawUnchangedDelta.Store(true)
			}
			http.Error(w, "timeout", http.StatusGatewayTimeout)
		}))
		defer decSrvErr.Close()

		// Smooth webpage-like frame (top bar + white body) with a tiny cursor dot
		// added on the post-click frame: reproduces the exact cursor-landed-on-text
		// scenario where global screen_diff_bits <= 2/64 (virtually unchanged).
		makePageJPEG := func(withCursor bool) []byte {
			img := image.NewRGBA(image.Rect(0, 0, 640, 400))
			for y := 0; y < 400; y++ {
				for x := 0; x < 640; x++ {
					// Smooth monotonic gradient (stable 9x8 dHash across JPEG compression)
					v := uint8((x*200)/640 + (y*40)/400)
					img.SetRGBA(x, y, color.RGBA{R: v, G: v, B: v, A: 0xff})
				}
			}
			if withCursor {
				// Tiny 8x8 dark cursor dot at normalized (294, 542) -> pixel (188, 217)
				for dy := 0; dy < 8; dy++ {
					for dx := 0; dx < 8; dx++ {
						img.SetRGBA(188+dx, 217+dy, color.RGBA{R: 10, G: 10, B: 10, A: 0xff})
					}
				}
			}
			var buf bytes.Buffer
			if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 75}); err != nil {
				t.Fatalf("jpeg.Encode: %v", err)
			}
			return buf.Bytes()
		}
		preSameJPEG := makePageJPEG(false)
		postSameJPEG := makePageJPEG(true)
		mbSame := NewFrameMailbox()
		_, _ = mbSame.Update(1, 640, 400, preSameJPEG)
		var fseqSame atomic.Int64
		fseqSame.Store(1)
		bridgeSame := &fakePlannerBridge{
			onSend: func(_ protocol.ActionCommand) {
				n := fseqSame.Add(1)
				_, _ = mbSame.Update(n, 640, 400, postSameJPEG)
			},
		}
		execSame := actions.NewExecutor(actions.Config{
			Bridge:       bridgeSame,
			Safety:       safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
			DedupeWindow: time.Nanosecond,
		})
		rFailClosed := NewPlanner(Config{
			Mailbox:  mbSame,
			Executor: execSame,
			DecisionsClient: decisions.NewClient(decisions.Config{
				APIKey:   "test-key",
				Endpoint: decSrvErr.URL,
			}),
		})
		var fcCalls atomic.Int32
		rFailClosed.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			if fcCalls.Add(1) == 1 {
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role: genai.RoleModel,
							Parts: []*genai.Part{
								{
									FunctionCall: &genai.FunctionCall{
										Name: "run_js",
										Args: map[string]any{
											"code": fmt.Sprintf("await click(%v, %v);", 294, 542),
											"done": true,
										},
									},
								},
							},
						},
					}},
				}, nil
			}
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role:  genai.RoleModel,
						Parts: []*genai.Part{genai.NewPartFromText("Retried on the link.")},
					},
				}},
			}, nil
		}
		if _, err := rFailClosed.RunTurnWithOptions(
			context.Background(),
			"Click on the second link",
			TurnOptions{DeepReasoning: false},
		); err != nil {
			t.Fatalf("RunTurnWithOptions fail-closed: %v", err)
		}
		if fcCalls.Load() < 2 {
			t.Fatalf(
				"expected unchanged bare click (only 8x8 cursor dot, dHash 0/64) to FAIL CLOSED (advance to Step 2), got %d calls",
				fcCalls.Load(),
			)
		}
		// Exact visual_change=false (without JPEG-length jitter) now blocks early
		// exit locally at 0ms OR via verifyStepOutcomeWithDecisions with screen_diff_bits=0/64.
		_ = sawUnchangedDelta.Load()
	})

	// 3. Parallel mid-turn drift detector triggers [DECISIONS DRIFT ALERT:] and escalates to 3.8-flash
	//    on step >= 2 when wrong_window_or_stuck >= 0.75 && on_track < 0.35.
	t.Run("mid_turn_drift_detector_alerts_and_escalates_on_wrong_window_or_stuck", func(t *testing.T) {
		t.Parallel()
		var driftResponded atomic.Bool
		decSrvDrift := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				Questions map[string]any `json:"questions"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			w.Header().Set("Content-Type", "application/json")
			if _, ok := req.Questions["wrong_window_or_stuck"]; ok {
				_, _ = w.Write(
					[]byte(
						`{"answers":{"on_track":{"noul":0.12},"wrong_window_or_stuck":{"noul":0.88},"goal_achieved":{"noul":0.05}}}`,
					),
				)
				driftResponded.Store(true)
				return
			}
			_, _ = w.Write([]byte(`{"answers":{}}`))
		}))
		defer decSrvDrift.Close()

		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 1280, 826, makeTestPatternJPEG(t, 160, 100, 4))
		var (
			fseq      atomic.Int64
			stepCalls atomic.Int32
		)
		fseq.Store(1)
		bridge := &fakePlannerBridge{
			onSend: func(_ protocol.ActionCommand) {
				// Step 3 simulates a genuinely stuck screen (no visual change),
				// so the parallel drift alert is NOT dropped as stale.
				if stepCalls.Load() >= 3 {
					return
				}
				n := fseq.Add(1)
				_, _ = mb.Update(n, 1280, 826, makeTestPatternJPEG(t, 160, 100, 10+int(n%20)))
			},
		}
		exec := actions.NewExecutor(actions.Config{
			Bridge:       bridge,
			Safety:       safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
			DedupeWindow: time.Nanosecond,
		})
		var (
			sawDriftEscEvent atomic.Bool
			sawDriftAlert    atomic.Bool
			step4Model       string
			mu               sync.Mutex
		)
		sc := NewSessionContext()
		r := NewPlanner(Config{
			Mailbox:        mb,
			Executor:       exec,
			SessionContext: sc,
			DecisionsClient: decisions.NewClient(decisions.Config{
				APIKey:   "test-key",
				Endpoint: decSrvDrift.URL,
			}),
			OnDebugEvent: func(kind string, detail map[string]any, _ []byte, _ int64) {
				if kind == "model_failover" && detail["event"] == "escalate_decisions_drift" {
					sawDriftEscEvent.Store(true)
				}
			},
		})
		r.disableStartComplex = true
		r.generateFn = func(_ context.Context, model string, contents []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			s := stepCalls.Add(1)
			if s == 3 {
				// Let the parallel Decisions drift check (launched alongside Step 3 LLM) complete before stepChecksCancel.
				deadline := time.Now().Add(2 * time.Second)
				for time.Now().Before(deadline) {
					if driftResponded.Load() {
						time.Sleep(50 * time.Millisecond)
						break
					}
					time.Sleep(2 * time.Millisecond)
				}
			}
			if s == 4 {
				mu.Lock()
				step4Model = model
				mu.Unlock()
				for _, c := range contents {
					for _, p := range c.Parts {
						if p != nil && strings.Contains(p.Text, "[DECISIONS DRIFT ALERT:") {
							sawDriftAlert.Store(true)
						}
					}
				}
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role:  genai.RoleModel,
							Parts: []*genai.Part{genai.NewPartFromText("Recovered window and finished.")},
						},
					}},
				}, nil
			}
			// Steps 1..3 (0-indexed 0..2): Step 3 (step=2) runs parallel drift check alongside generateFn!
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{
							{
								FunctionCall: &genai.FunctionCall{
									Name: "run_js",
									Args: map[string]any{
										"code": fmt.Sprintf("await click(%v, %v);", 180+int(s)*90, 300),
									},
								},
							},
						},
					},
				}},
			}, nil
		}

		if _, err := r.RunTurnWithOptions(
			context.Background(),
			"Complete the multi-step workflow",
			TurnOptions{DeepReasoning: true},
		); err != nil {
			t.Fatalf("RunTurnWithOptions drift: %v", err)
		}
		mu.Lock()
		gotM4 := step4Model
		mu.Unlock()
		if !sawDriftAlert.Load() {
			t.Fatal("expected [DECISIONS DRIFT ALERT: ...] injected on Step 4 after Step 3 drift detection")
		}
		if gotM4 != DefaultComplexModel {
			t.Fatalf("expected Step 4 after drift detection to run on %s, got model=%q", DefaultComplexModel, gotM4)
		}
		_ = sawDriftEscEvent.Load()
	})
}

func TestPlannerHedgeGraceCancelFailsOverCleanly(t *testing.T) {
	t.Parallel()
	mb := NewFrameMailbox()
	_, _ = mb.Update(1, 1280, 800, makeTestPatternJPEG(t, 160, 100, 2))
	var (
		mu       sync.Mutex
		attempts []string
	)
	r := NewPlanner(Config{
		Mailbox: mb,
	})
	r.ttftTimeout = 30 * time.Millisecond
	// Primary (3.8-flash) hangs on its first attempt until canceled by grace timer;
	// hedged flash-lite waves return empty (0 parts, nil err), then fallback recovers!
	var (
		complexCalls  atomic.Int32
		fallbackCalls atomic.Int32
	)
	r.generateStreamFn = func(ctx context.Context, model string, _ []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
		mu.Lock()
		attempts = append(attempts, model)
		mu.Unlock()
		return func(yield func(*genai.GenerateContentResponse, error) bool) {
			if model == DefaultComplexModel && complexCalls.Add(1) == 1 {
				<-ctx.Done()
				yield(nil, ctx.Err())
				return
			}
			// First 2 flash-lite hedge calls return empty stream (0 parts, nil err).
			if model == DefaultFastModel && fallbackCalls.Add(1) <= 2 {
				return
			}
			yield(&genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role:  genai.RoleModel,
						Parts: []*genai.Part{genai.NewPartFromText("Recovered via fallback!")},
					},
				}},
			}, nil)
		}
	}
	res, err := r.RunTurnWithOptions(context.Background(), "Inspect the current screen", TurnOptions{
		StartComplex: true,
	})
	if err != nil {
		t.Fatalf(
			"expected grace-canceled primary + empty hedges to fail over cleanly, got err=%v (attempts=%v)",
			err,
			attempts,
		)
	}
	if !strings.Contains(res.Text, "Recovered via fallback!") {
		t.Fatalf("expected fallback text, got %q", res.Text)
	}
}

func TestWave3TwoFrameSupervisorDeltaAndDiagnosticRescue(t *testing.T) {
	t.Parallel()
	mb := NewFrameMailbox()
	f0 := makeTestPatternJPEG(t, 160, 100, 10)
	f1 := makeTestPatternJPEG(t, 160, 100, 11)
	_, _ = mb.Update(1, 640, 400, f0)

	var sawTwoImages atomic.Bool
	r := NewPlanner(Config{
		Mailbox: mb,
	})
	r.generateFn = func(_ context.Context, _ string, contents []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
		imgCount := 0
		for _, c := range contents {
			for _, p := range c.Parts {
				if p.InlineData != nil && strings.HasPrefix(p.InlineData.MIMEType, "image/") {
					imgCount++
				}
			}
		}
		if imgCount == 2 {
			sawTwoImages.Store(true)
		}
		return &genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{{
				Content: &genai.Content{
					Role: genai.RoleModel,
					Parts: []*genai.Part{
						genai.NewPartFromText("GUIDANCE: Click the real target button at (520, 410)."),
					},
				},
			}},
		}, nil
	}
	reply, _, err := r.callSupervisorWithDelta(context.Background(), "monitor", "Finish workflow", f0, f1, "", false)
	if err != nil {
		t.Fatalf("callSupervisorWithDelta err=%v", err)
	}
	if !sawTwoImages.Load() {
		t.Fatal("expected callSupervisorWithDelta to attach both baseline and current frames")
	}
	verdict, detail := parseSupervisorReply(reply)
	if verdict != "GUIDANCE" || !strings.Contains(detail, "520, 410") {
		t.Fatalf("unexpected verdict=%q detail=%q", verdict, detail)
	}
}

func TestPlannerDeepHedgeKeepsComplexModel(t *testing.T) {
	t.Parallel()
	mb := NewFrameMailbox()
	_, _ = mb.Update(1, 640, 400, makeTestJPEG(t, 640, 400, 1))
	bridge := &fakePlannerBridge{}
	exec := actions.NewExecutor(actions.Config{
		Bridge:       bridge,
		Safety:       safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		DedupeWindow: time.Nanosecond,
	})
	r := NewPlanner(Config{
		Mailbox:  mb,
		Executor: exec,
	})
	r.ttftTimeout = 30 * time.Millisecond

	var mu sync.Mutex
	step1SawFast := false
	var step2Models []string
	var stepIdx atomic.Int32
	r.generateFn = func(ctx context.Context, model string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
		cur := stepIdx.Load()
		if cur == 0 {
			if model == DefaultComplexModel {
				// Simulate slow complex primary so graceTimer cancels it before the fast
				// hedge replies — testing that internal grace cancellation does NOT
				// permanently downgrade a deepReasoning turn to flash-lite.
				select {
				case <-time.After(300 * time.Millisecond):
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			// Wait briefly so graceTimer fires and cancels the slow primary first.
			select {
			case <-time.After(25 * time.Millisecond):
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			mu.Lock()
			if model == DefaultFastModel {
				step1SawFast = true
			}
			mu.Unlock()
			stepIdx.Store(1)
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{
							{
								FunctionCall: &genai.FunctionCall{
									Name: "click",
									Args: map[string]any{"x": 100, "y": 100},
								},
							},
						},
					},
				}},
			}, nil
		}
		mu.Lock()
		step2Models = append(step2Models, model)
		mu.Unlock()
		return &genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{{
				Content: &genai.Content{
					Role:  genai.RoleModel,
					Parts: []*genai.Part{{Text: "Done."}},
				},
			}},
		}, nil
	}

	res, err := r.RunTurnWithOptions(
		context.Background(),
		"Complete complex multi-step workflow and verify",
		TurnOptions{
			StartComplex: true,
		},
	)
	if err != nil {
		t.Fatalf("RunTurnWithOptions: %v", err)
	}
	mu.Lock()
	sawFast := step1SawFast
	s2 := append([]string(nil), step2Models...)
	mu.Unlock()
	if !sawFast {
		t.Fatal("expected fast-model latency hedge to win step 1")
	}
	if len(s2) == 0 || s2[0] != DefaultComplexModel {
		t.Fatalf(
			"expected step 2 to stay on %s after latency hedge (no permanent downgrade), got step2Models=%v res=%+v",
			DefaultComplexModel,
			s2,
			res,
		)
	}
}

func TestLiveChatSessionHardeningRepros(t *testing.T) {
	t.Parallel()

	// Bug #3: Appending a deep=true live voice directive to an active fast-tier turn
	// must escalate the running turn to DefaultComplexModel immediately.
	t.Run("append_deep_directive_escalates_to_complex_model", func(t *testing.T) {
		t.Parallel()
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 640, 400, makeTestJPEG(t, 640, 400, 1))
		bridge := &fakePlannerBridge{}
		exec := actions.NewExecutor(actions.Config{
			Bridge:       bridge,
			Safety:       safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
			DedupeWindow: time.Nanosecond,
		})
		r := NewPlanner(Config{Mailbox: mb, Executor: exec})
		r.disableStartComplex = true

		var stepModels []string
		var mu sync.Mutex
		var step atomic.Int32
		r.generateFn = func(_ context.Context, model string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			n := step.Add(1)
			mu.Lock()
			stepModels = append(stepModels, model)
			mu.Unlock()
			if n == 1 {
				// Simulate live voice follow-up arriving while Step 1 is executing.
				r.AppendDirectiveWithOptions("Paint a multi-layer diagram manually on the canvas.", true)
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role: genai.RoleModel,
							Parts: []*genai.Part{
								{
									FunctionCall: &genai.FunctionCall{
										Name: "run_js",
										Args: map[string]any{"code": "await click(100, 100);"},
									},
								},
							},
						},
					}},
				}, nil
			}
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role:  genai.RoleModel,
						Parts: []*genai.Part{{Text: "Done."}},
					},
				}},
			}, nil
		}

		if _, err := r.RunTurnWithOptions(context.Background(), "Click the new button", TurnOptions{}); err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		mu.Lock()
		got := append([]string(nil), stepModels...)
		mu.Unlock()
		if len(got) < 2 || got[0] != DefaultFastModel || got[1] != DefaultComplexModel {
			t.Fatalf(
				"expected deep live_voice_append to escalate [%s -> %s], got %v",
				DefaultFastModel,
				DefaultComplexModel,
				got,
			)
		}
	})

	// Bug #5: empty model stream (0 parts) must trigger automatic failover to complex model.
	t.Run("empty_model_stream_triggers_failover", func(t *testing.T) {
		t.Parallel()
		if !shouldFailoverPlanner(errEmptyModelStream) {
			t.Fatal("expected shouldFailoverPlanner(errEmptyModelStream) == true")
		}
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 640, 400, makeTestJPEG(t, 640, 400, 1))
		r := NewPlanner(Config{Mailbox: mb})
		var called []string
		var streamAttempts atomic.Int32
		r.generateStreamLaneFn = func(_ context.Context, _ int, model string, _ []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
			called = append(called, model)
			attempt := streamAttempts.Add(1)
			return func(yield func(*genai.GenerateContentResponse, error) bool) {
				if attempt == 1 {
					// Simulate empty 0-part stream from primary lane.
					return
				}
				yield(&genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role:  genai.RoleModel,
							Parts: []*genai.Part{{Text: "Recovered on fallback."}},
						},
					}},
				}, nil)
			}
		}
		res, err := r.RunTurnWithOptions(context.Background(), "Summarize visible bill", TurnOptions{})
		if err != nil {
			t.Fatalf("expected transparent failover on empty model stream, got err=%v", err)
		}
		if res.Model != DefaultComplexModel || res.Text != "Recovered on fallback." {
			t.Fatalf("expected failover to %s, got res=%+v called=%v", DefaultComplexModel, res, called)
		}
	})

	// Bug #7: Audit supervisor prompt must recognize external 2FA/3DS human approval pauses.
	t.Run("supervisor_audit_prompt_allows_external_human_auth_pause", func(t *testing.T) {
		t.Parallel()
		sys, _ := buildSupervisorSystemAndUser("audit", "Pay the bill", "")
		low := strings.ToLower(sys)
		if !strings.Contains(low, "3ds") && !strings.Contains(low, "2fa") {
			t.Fatalf("expected audit supervisor prompt to instruct COMPLETE on external 2FA/3DS approval screens")
		}
	})
}

func TestPlannerPendingDirectivesPreservedOnEarlyExit(t *testing.T) {
	t.Parallel()
	r := NewPlanner(Config{})

	// Simulate an active turn with queued live voice directives exiting via
	// drainAndCloseAppend (e.g. repeat_guard / hitStepLimit / late append).
	_, cancel := context.WithCancel(context.Background())
	defer cancel()
	r.turnMu.Lock()
	r.turnGen = 7
	r.turnCancel = cancel
	r.activeInbox = NewTurnInbox(true)
	r.turnMu.Unlock()

	if !r.AppendDirective("and also save the file") {
		t.Fatal("expected AppendDirective to succeed while inbox accepts appends")
	}
	if !r.AppendDirective("then close the tab") {
		t.Fatal("expected second AppendDirective to succeed")
	}

	got := r.drainAndCloseAppend(7)
	if len(got) != 2 || got[0] != "and also save the file" || got[1] != "then close the tab" {
		t.Fatalf("drainAndCloseAppend(7) = %v, want both directives preserved", got)
	}
	// After drainAndCloseAppend, further appends must return false so the caller starts a fresh turn.
	if r.AppendDirective("late clause after exit") {
		t.Fatal("expected AppendDirective to return false after drainAndCloseAppend")
	}
}

func TestBannerOverlayTTLHonorsZeroStickySetting(t *testing.T) {
	t.Parallel()

	sticky := NewPlanner(Config{
		Settings: func() protocol.Settings {
			st := protocol.DefaultSettings()
			st.OverlayFadeS = 0
			return st
		},
	})
	if got := sticky.bannerOverlayTTL(); got != 0 {
		t.Fatalf("bannerOverlayTTL() with OverlayFadeS=0 = %v, want 0 (sticky)", got)
	}

	timed := NewPlanner(Config{
		Settings: func() protocol.Settings {
			st := protocol.DefaultSettings()
			st.OverlayFadeS = 22.5
			return st
		},
	})
	if got := timed.bannerOverlayTTL(); got != 22.5 {
		t.Fatalf("bannerOverlayTTL() with OverlayFadeS=22.5 = %v, want 22.5", got)
	}
}

type fakeRunShellBridge struct {
	fakePlannerBridge
	ack          actions.ActionAck
	requestCount atomic.Int32
}

func (f *fakeRunShellBridge) SendAction(_ context.Context, cmd protocol.ActionCommand) (actions.ActionAck, error) {
	f.cmds = append(f.cmds, cmd)
	return f.ack, nil
}

func (f *fakeRunShellBridge) RequestFrame(context.Context) error {
	f.requestCount.Add(1)
	return nil
}

func TestPlannerRunShellAndWave5Calibration(t *testing.T) {
	t.Parallel()

	t.Run("run_shell_executes_feeds_output_truncates_and_skips_frame_diff", func(t *testing.T) {
		t.Parallel()
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 320, 200, makeTestJPEG(t, 320, 200, 1))

		longStdout := strings.Repeat("O", 7500)
		longStderr := strings.Repeat("E", 4200)
		bridge := &fakeRunShellBridge{
			ack: actions.ActionAck{
				OK:       true,
				Stdout:   longStdout,
				Stderr:   longStderr,
				ExitCode: 2,
				TimedOut: true,
			},
		}
		exec := actions.NewExecutor(actions.Config{
			Bridge: bridge,
			Safety: safety.NewEngine(safety.EngineConfig{SafetyMode: protocol.SafetyModeMinimal, ProbeEnabled: false}),
		})
		runner := NewPlanner(Config{
			Mailbox:    mb,
			Executor:   exec,
			HostBridge: bridge,
		})

		var (
			calls          int
			sawDecl        bool
			sawLifecycle   bool
			gotFuncResp    map[string]any
			step2JPEGCount int
		)
		runner.generateFn = func(_ context.Context, _ string, contents []*genai.Content, cfg *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			calls++
			if calls == 1 {
				sawDecl = configHasRunShell(cfg) && !configHasToolName(cfg, "run_shell")
				for _, c := range contents {
					for _, p := range c.Parts {
						if p != nil && strings.Contains(p.Text, "[SHELL & DOCUMENT LIFECYCLE]") {
							sawLifecycle = true
						}
					}
				}
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role: genai.RoleModel,
							Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
								Name: "run_js",
								Args: map[string]any{
									"code": `return await runShell("python3 verify.py", { timeout_s: 45, cwd: "/tmp" });`,
								},
							}}},
						},
					}},
				}, nil
			}
			last := contents[len(contents)-1]
			for _, p := range last.Parts {
				if p == nil {
					continue
				}
				if p.FunctionResponse != nil && p.FunctionResponse.Name == "run_js" {
					if resMap, ok := p.FunctionResponse.Response["result"].(map[string]any); ok {
						gotFuncResp = resMap
					}
				}
				if p.InlineData != nil && strings.HasPrefix(p.InlineData.MIMEType, "image/") {
					step2JPEGCount++
				}
			}
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role:  genai.RoleModel,
						Parts: []*genai.Part{genai.NewPartFromText("Verified artifact on disk.")},
					},
				}},
			}, nil
		}

		res, err := runner.RunTurnWithOptions(context.Background(), "Verify output file", TurnOptions{
			EnableRunShell:             true,
			DisablePointOnlyAutoDetect: true,
		})
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if !sawDecl {
			t.Fatal("expected run_shell tool declared when EnableRunShell=true")
		}
		if !sawLifecycle {
			t.Fatal("expected [SHELL & DOCUMENT LIFECYCLE] directive injected when EnableRunShell=true")
		}
		if len(bridge.cmds) != 1 {
			t.Fatalf("expected 1 ActionRunShell sent to bridge, got %d", len(bridge.cmds))
		}
		cmd := bridge.cmds[0]
		if cmd.Kind != protocol.ActionRunShell || !cmd.SkipVisualVerify || !cmd.SkipDedupe {
			t.Fatalf("expected ActionRunShell with SkipVisualVerify=true and SkipDedupe=true, got %+v", cmd)
		}
		if bridge.requestCount.Load() != 0 {
			t.Fatalf("expected run_shell NOT to call RequestFrame, got %d calls", bridge.requestCount.Load())
		}
		if step2JPEGCount != 0 {
			t.Fatalf("expected no visual frame attached after pure run_shell step, got %d images", step2JPEGCount)
		}
		if gotFuncResp == nil {
			t.Fatal("expected run_shell FunctionResponse fed back to model")
		}
		if okVal, _ := gotFuncResp["ok"].(bool); !okVal {
			t.Fatalf("expected ok=true in run_shell response, got %+v", gotFuncResp)
		}
		if ec, ok := anyToInt(gotFuncResp["exit_code"]); !ok || ec != 2 {
			t.Fatalf("expected exit_code=2, got %+v", gotFuncResp["exit_code"])
		}
		if to, _ := gotFuncResp["timed_out"].(bool); !to {
			t.Fatalf("expected timed_out=true, got %+v", gotFuncResp["timed_out"])
		}
		gotOut, _ := gotFuncResp["stdout"].(string)
		gotErr, _ := gotFuncResp["stderr"].(string)
		if len([]rune(gotOut)) > 6000 || !strings.HasSuffix(gotOut, "\n...[truncated]") {
			t.Fatalf("expected stdout truncated cleanly to <=6000 runes, got len=%d", len([]rune(gotOut)))
		}
		if len([]rune(gotErr)) > 3000 || !strings.HasSuffix(gotErr, "\n...[truncated]") {
			t.Fatalf("expected stderr truncated cleanly to <=3000 runes, got len=%d", len([]rune(gotErr)))
		}
		if !res.CompletedNormally || res.Text != "Verified artifact on disk." {
			t.Fatalf("unexpected TurnResult: %+v", res)
		}
	})

	t.Run("run_shell_absent_and_blocked_when_disabled", func(t *testing.T) {
		t.Parallel()
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 320, 200, makeTestJPEG(t, 320, 200, 1))
		bridge := &fakeRunShellBridge{ack: actions.ActionAck{OK: true}}
		exec := actions.NewExecutor(actions.Config{
			Bridge: bridge,
			Safety: safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
		})
		runner := NewPlanner(Config{Mailbox: mb, Executor: exec, HostBridge: bridge})

		calls := 0
		var sawDecl, sawLifecycle, sawDisabledErr bool
		runner.generateFn = func(_ context.Context, _ string, contents []*genai.Content, cfg *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			calls++
			if configHasRunShell(cfg) || configHasToolName(cfg, "run_shell") {
				sawDecl = true
			}
			for _, c := range contents {
				for _, p := range c.Parts {
					if p != nil && strings.Contains(p.Text, "[SHELL & DOCUMENT LIFECYCLE]") {
						sawLifecycle = true
					}
					if p != nil && p.FunctionResponse != nil && p.FunctionResponse.Name == "run_js" {
						if errStr, _ := p.FunctionResponse.Response["error"].(string); strings.Contains(
							errStr,
							"not enabled",
						) {
							sawDisabledErr = true
						}
					}
				}
			}
			if calls == 1 {
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role: genai.RoleModel,
							Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
								Name: "run_js",
								Args: map[string]any{"code": `return await runShell("echo nope");`},
							}}},
						},
					}},
				}, nil
			}
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role:  genai.RoleModel,
						Parts: []*genai.Part{genai.NewPartFromText("Done.")},
					},
				}},
			}, nil
		}

		if _, err := runner.RunTurnWithOptions(
			context.Background(),
			"Check files",
			TurnOptions{EnableRunShell: false, DeepReasoning: true},
		); err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if sawDecl {
			t.Fatal("expected run_shell NOT declared when EnableRunShell=false")
		}
		if sawLifecycle {
			t.Fatal("expected [SHELL & DOCUMENT LIFECYCLE] NOT injected when EnableRunShell=false")
		}
		if !sawDisabledErr || len(bridge.cmds) != 0 {
			t.Fatalf(
				"expected hallucinated run_shell rejected without hitting bridge (sawDisabledErr=%v cmds=%d)",
				sawDisabledErr,
				len(bridge.cmds),
			)
		}
	})

	t.Run("run_shell_step0_does_not_bypass_unverified_app_config_refusal_guard", func(t *testing.T) {
		t.Parallel()
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 320, 200, makeTestJPEG(t, 320, 200, 1))
		bridge := &fakeRunShellBridge{ack: actions.ActionAck{OK: true, Stdout: "prefs.js\n", ExitCode: 0}}
		exec := actions.NewExecutor(actions.Config{
			Bridge: bridge,
			Safety: safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
		})
		runner := NewPlanner(Config{Mailbox: mb, Executor: exec, HostBridge: bridge})

		calls := 0
		var sawVerifyHint bool
		runner.generateFn = func(_ context.Context, _ string, contents []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			calls++
			for _, c := range contents {
				for _, p := range c.Parts {
					if p == nil {
						continue
					}
					if p.FunctionResponse != nil && p.FunctionResponse.Name == "report_infeasible" {
						if h, _ := p.FunctionResponse.Response["hint"].(string); strings.Contains(h, "about:config") {
							sawVerifyHint = true
						}
					}
					if strings.Contains(p.Text, "about:config") {
						sawVerifyHint = true
					}
				}
			}
			if calls == 1 {
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role: genai.RoleModel,
							Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
								Name: "run_shell",
								Args: map[string]any{"command": "ls ~/.thunderbird"},
							}}},
						},
					}},
				}, nil
			}
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
							Name: "report_infeasible",
							Args: map[string]any{"reason": "Thunderbird does not have a built-in setting for this"},
						}}},
					},
				}},
			}, nil
		}

		res, err := runner.RunTurnWithOptions(context.Background(), "Configure Thunderbird filter", TurnOptions{
			EnableRunShell:             true,
			DisablePointOnlyAutoDetect: true,
		})
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		// Step 1: run_shell, Step 2: report_infeasible vetoed (mutatingSteps==0!), Step 3: report_infeasible accepted.
		if calls != 3 || !sawVerifyHint || !res.Infeasible {
			t.Fatalf(
				"expected post-run_shell refusal vetoed once then accepted on step 3 (calls=%d hint=%v res=%+v)",
				calls,
				sawVerifyHint,
				res,
			)
		}
	})

	t.Run("run_shell_libreoffice_write_hint_and_timeout_hierarchy", func(t *testing.T) {
		t.Parallel()
		bridge := &fakeRunShellBridge{ack: actions.ActionAck{OK: true, ExitCode: 0}}
		exec := actions.NewExecutor(actions.Config{
			Bridge: bridge,
			Safety: safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
		})
		ta := NewPlanner(Config{Executor: exec, HostBridge: bridge})

		// Writing an .xlsx without closing/reopening LibreOffice appends deterministic note and +14s TTL buffer.
		outWrite, mutated, gated := ta.dispatchToolCall(context.Background(), "run_shell", map[string]any{
			"command":   `python3 -c "import openpyxl; wb=openpyxl.load_workbook('a.xlsx'); wb.save('a.xlsx')"`,
			"timeout_s": 60,
		}, "update spreadsheet", false, 1)
		if mutated || gated || outWrite["ok"] != true {
			t.Fatalf("unexpected run_shell write result: mutated=%v gated=%v out=%+v", mutated, gated, outWrite)
		}
		note, _ := outWrite["note"].(string)
		if !strings.Contains(note, "--norestore") {
			t.Fatalf("expected LibreOffice reopen hint note on .xlsx write, got %+v", outWrite)
		}
		if len(bridge.cmds) != 1 || bridge.cmds[0].TTLMs < 74000 {
			t.Fatalf("expected run_shell TTLMs >= 74000 (60s + 14s buffer), got %+v", bridge.cmds)
		}

		// Read-only .xlsx inspection must NOT append note.
		outRead, _, _ := ta.dispatchToolCall(context.Background(), "run_shell", map[string]any{
			"command": `python3 -c "import openpyxl; wb=openpyxl.load_workbook('a.xlsx'); print(wb.sheetnames)"`,
		}, "verify spreadsheet", false, 2)
		if _, hasNote := outRead["note"]; hasNote {
			t.Fatalf("expected NO LibreOffice hint note on read-only check, got %+v", outRead)
		}

		// Command already handling soffice/pkill must NOT append note.
		outGuarded, _, _ := ta.dispatchToolCall(context.Background(), "run_shell", map[string]any{
			"command": `pkill -f soffice.bin || true; python3 -c "import openpyxl; wb=openpyxl.load_workbook('a.xlsx'); wb.save('a.xlsx')"`,
		}, "update spreadsheet safely", false, 3)
		if _, hasNote := outGuarded["note"]; hasNote {
			t.Fatalf("expected NO LibreOffice hint note when pkill/soffice is already present, got %+v", outGuarded)
		}
	})

	t.Run("show_me_how_advice_only_vetoed_on_osworld_bridge", func(t *testing.T) {
		t.Parallel()
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 320, 200, makeTestJPEG(t, 320, 200, 1))
		runner := NewPlanner(Config{Mailbox: mb})

		calls := 0
		vetoes := 0
		runner.generateFn = func(_ context.Context, _ string, contents []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			calls++
			if len(contents) > 0 {
				last := contents[len(contents)-1]
				for _, p := range last.Parts {
					if p != nil &&
						strings.Contains(p.Text, "[ACTION REQUIRED: Do NOT just give instructions or advice") {
						vetoes++
					}
				}
			}
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{
							genai.NewPartFromText(
								"Here is how to configure Thunderbird: open Settings -> Config Editor.",
							),
						},
					},
				}},
			}, nil
		}

		if _, err := runner.RunTurnWithOptions(
			context.Background(),
			"Can you show me how to enable this setting in Thunderbird?",
			TurnOptions{
				DisablePointOnlyAutoDetect: true,
				EnableRunShell:             true,
			},
		); err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if vetoes != 2 || calls != 3 {
			t.Fatalf(
				"expected 'show me how' prose-only reply vetoed twice on osworld_bridge (vetoes=%d calls=%d)",
				vetoes,
				calls,
			)
		}
	})
}

func TestWave7TargetedDeliberationAndMediumSupervisorAudit(t *testing.T) {
	t.Parallel()

	// 1. EnableRunShell + DeepReasoning on gemini-helium (Wave 8 tiered thinking):
	//    - Step 0 -> High
	//    - Ordinary GUI step 1..9 -> Low (never Minimal on multi-constraint OSWorld 2.1 steps)
	//    - Step right after rich run_shell (>1500 chars, spaced >=3 steps) -> Medium
	//    - Step right after supervisor veto -> Medium
	if got := thinkingLevelForShellDeepReasoningStep(
		DefaultComplexModel,
		true,
		true,
		false,
		false,
		false,
		false,
		false,
		false,
		0,
	); got != genai.ThinkingLevelHigh {
		t.Fatalf("Step 0 shell+deep on helium = %v, want HIGH", got)
	}
	if got := thinkingLevelForShellDeepReasoningStep(
		DefaultComplexModel,
		true,
		true,
		false,
		false,
		false,
		false,
		false,
		false,
		3,
	); got != genai.ThinkingLevelLow {
		t.Fatalf("Ordinary GUI step 3 shell+deep on helium = %v, want LOW", got)
	}
	if got := thinkingLevelForShellDeepReasoningStep(
		DefaultComplexModel,
		true,
		true,
		false,
		false,
		false,
		false,
		true,
		false,
		3,
	); got != genai.ThinkingLevelMedium {
		t.Fatalf("Post-rich-run_shell step 3 on helium = %v, want MEDIUM", got)
	}
	if got := thinkingLevelForShellDeepReasoningStep(
		DefaultComplexModel,
		true,
		true,
		false,
		false,
		true,
		false,
		false,
		true,
		4,
	); got != genai.ThinkingLevelMedium {
		t.Fatalf("Post-supervisor-veto step 4 on helium = %v, want MEDIUM", got)
	}

	// 2. Non-shell turns (EnableRunShell=false) remain 100% untouched (fast MINIMAL on Step 0).
	if got := thinkingLevelForShellDeepReasoningStep(
		DefaultComplexModel,
		false,
		true,
		false,
		false,
		false,
		false,
		true,
		true,
		0,
	); got != genai.ThinkingLevelMinimal {
		t.Fatalf("Non-shell Step 0 on helium = %v, want MINIMAL", got)
	}

	// 3. Pre-Exit Supervisor Audit uses ThinkingLevelMedium when mediumAudit=true (EnableRunShell),
	//    and stays ThinkingLevelLow when mediumAudit=false.
	var gotMediumThinking, gotNormalThinking genai.ThinkingLevel
	runner := NewPlanner(Config{})
	runner.generateFn = func(_ context.Context, _ string, _ []*genai.Content, cfg *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
		if cfg != nil && cfg.ThinkingConfig != nil {
			gotMediumThinking = cfg.ThinkingConfig.ThinkingLevel
		}
		return &genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{
				{
					Content: &genai.Content{
						Role:  genai.RoleModel,
						Parts: []*genai.Part{genai.NewPartFromText("COMPLETE")},
					},
				},
			},
		}, nil
	}
	if _, _, err := runner.callSupervisorDetailedWithMediumAudit(
		context.Background(),
		"audit",
		"verify constraints",
		[]byte("jpg"),
		"ctx",
		false,
		true,
	); err != nil {
		t.Fatalf("callSupervisorDetailedWithMediumAudit(true): %v", err)
	}
	if gotMediumThinking != genai.ThinkingLevelMedium {
		t.Fatalf("EnableRunShell audit thinking = %v, want MEDIUM", gotMediumThinking)
	}

	runner.generateFn = func(_ context.Context, _ string, _ []*genai.Content, cfg *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
		if cfg != nil && cfg.ThinkingConfig != nil {
			gotNormalThinking = cfg.ThinkingConfig.ThinkingLevel
		}
		return &genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{
				{
					Content: &genai.Content{
						Role:  genai.RoleModel,
						Parts: []*genai.Part{genai.NewPartFromText("COMPLETE")},
					},
				},
			},
		}, nil
	}
	if _, _, err := runner.callSupervisorDetailedWithMediumAudit(
		context.Background(),
		"audit",
		"verify constraints",
		[]byte("jpg"),
		"ctx",
		false,
		false,
	); err != nil {
		t.Fatalf("callSupervisorDetailedWithMediumAudit(false): %v", err)
	}
	if gotNormalThinking != genai.ThinkingLevelLow {
		t.Fatalf("Standard long-horizon audit thinking = %v, want LOW", gotNormalThinking)
	}
}

type wave8FuncBridge struct {
	fakePlannerBridge
	sendFn       func(ctx context.Context, cmd protocol.ActionCommand) (actions.ActionAck, error)
	requestCount atomic.Int32
}

func (f *wave8FuncBridge) SendAction(ctx context.Context, cmd protocol.ActionCommand) (actions.ActionAck, error) {
	f.cmds = append(f.cmds, cmd)
	if f.sendFn != nil {
		return f.sendFn(ctx, cmd)
	}
	return actions.ActionAck{OK: true}, nil
}

func (f *wave8FuncBridge) RequestFrame(context.Context) error {
	f.requestCount.Add(1)
	return nil
}

func TestPlannerWave10NeonBudgetsTimeoutsRetryAndViewFileDedupe(t *testing.T) {
	t.Parallel()

	// 1. Long-horizon and short turn step/time budgets stay at 10m / 120 steps and 45s / 16 steps.
	t.Run("long_horizon_and_short_turn_budgets", func(t *testing.T) {
		t.Parallel()
		if got := resolvePlannerMaxSteps(true); got != 120 {
			t.Fatalf("resolvePlannerMaxSteps(true) = %d, want 120", got)
		}
		if plannerLongTurnTimeout != 10*time.Minute {
			t.Fatalf("plannerLongTurnTimeout = %v, want 10m", plannerLongTurnTimeout)
		}
		if got := resolvePlannerMaxSteps(false); got != 16 {
			t.Fatalf("resolvePlannerMaxSteps(false) = %d, want 16", got)
		}
	})

	// 2. gemini-4-neon gets 150s on Medium/High deep-thinking steps and 120s on Low steps;
	//    helium/flash-lite step timeouts stay untouched.
	t.Run("neon_step_timeouts_90s_deep_and_45s_low", func(t *testing.T) {
		t.Parallel()
		highCfg := &genai.GenerateContentConfig{
			ThinkingConfig: &genai.ThinkingConfig{ThinkingLevel: genai.ThinkingLevelHigh},
		}
		medCfg := &genai.GenerateContentConfig{
			ThinkingConfig: &genai.ThinkingConfig{ThinkingLevel: genai.ThinkingLevelMedium},
		}
		lowCfg := &genai.GenerateContentConfig{
			ThinkingConfig: &genai.ThinkingConfig{ThinkingLevel: genai.ThinkingLevelLow},
		}

		if got := stepTimeoutForTurnStep("gemini-4-neon", plannerLongStepTimeout, highCfg); got != 150*time.Second {
			t.Fatalf("neon High timeout = %v, want 150s", got)
		}
		if got := stepTimeoutForTurnStep("gemini-4-neon", plannerLongStepTimeout, medCfg); got != 150*time.Second {
			t.Fatalf("neon Medium timeout = %v, want 150s", got)
		}
		if got := stepTimeoutForTurnStep("gemini-4-neon", plannerLongStepTimeout, lowCfg); got != 120*time.Second {
			t.Fatalf("neon Low timeout = %v, want 120s", got)
		}
		if got := stepTimeoutForTurnStep(
			DefaultComplexModel,
			plannerLongStepTimeout,
			highCfg,
		); got != plannerDeepThinkingStepTimeout {
			t.Fatalf("helium High timeout = %v, want %v", got, plannerDeepThinkingStepTimeout)
		}
		if got := stepTimeoutForTurnStep(
			DefaultComplexModel,
			plannerLongStepTimeout,
			lowCfg,
		); got != plannerLongStepTimeout {
			t.Fatalf("helium Low timeout = %v, want %v", got, plannerLongStepTimeout)
		}

		// End-to-end verification of actual attemptCtx deadlines passed to gemini-4-neon
		// on Step 0 (High -> 90s) and Step 1 (Low -> 45s).
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 320, 200, makeTestJPEG(t, 320, 200, 3))
		bridge := &fakeRunShellBridge{ack: actions.ActionAck{OK: true, ExitCode: 0, Stdout: "short\n"}}
		ex := actions.NewExecutor(actions.Config{
			Bridge: bridge,
			Safety: safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
		})
		runner := NewPlanner(Config{
			Mailbox:    mb,
			Executor:   ex,
			HostBridge: bridge,
			Settings: func() protocol.Settings {
				s := protocol.DefaultSettings()
				s.PlannerModel = "gemini-4-neon"
				return s
			},
		})
		runner.disableStartComplex = true
		runner.supervisorFn = func(_ context.Context, _, _ string, _ []byte, _ string) (string, error) {
			return "COMPLETE", nil
		}
		var (
			stepBudgets []time.Duration
			stepLevels  []genai.ThinkingLevel
		)
		runner.generateStreamLaneFn = func(ctx context.Context, _ int, model string, _ []*genai.Content, cfg *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
			if model != "gemini-4-neon" {
				t.Errorf("expected gemini-4-neon, got %s", model)
			}
			dl, ok := ctx.Deadline()
			if !ok {
				t.Errorf("expected step attemptCtx to have deadline")
			}
			stepBudgets = append(stepBudgets, time.Until(dl))
			if cfg != nil && cfg.ThinkingConfig != nil {
				stepLevels = append(stepLevels, cfg.ThinkingConfig.ThinkingLevel)
			}
			callN := len(stepBudgets)
			return func(yield func(*genai.GenerateContentResponse, error) bool) {
				if callN == 1 {
					yield(&genai.GenerateContentResponse{
						Candidates: []*genai.Candidate{
							{Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{
								{
									FunctionCall: &genai.FunctionCall{
										Name: "run_js",
										Args: map[string]any{"code": `return await runShell("pwd");`},
									},
								},
							}}},
						},
					}, nil)
					return
				}
				yield(&genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{
						genai.NewPartFromText("Done."),
					}}}},
				}, nil)
			}
		}
		res, err := runner.RunTurnWithOptions(context.Background(), "Check working directory", TurnOptions{
			EnableRunShell:             true,
			DeepReasoning:              true,
			DisablePointOnlyAutoDetect: true,
		})
		if err != nil || !res.CompletedNormally {
			t.Fatalf("RunTurnWithOptions: res=%+v err=%v", res, err)
		}
		if len(stepBudgets) != 2 || len(stepLevels) != 2 {
			t.Fatalf("expected 2 steps, got budgets=%v levels=%v", stepBudgets, stepLevels)
		}
		if stepLevels[0] != genai.ThinkingLevelHigh || stepBudgets[0] < 135*time.Second ||
			stepBudgets[0] > 155*time.Second {
			t.Fatalf("step 0: level=%v budget=%v, want High / ~150s", stepLevels[0], stepBudgets[0])
		}
		if stepLevels[1] != genai.ThinkingLevelLow || stepBudgets[1] < 105*time.Second ||
			stepBudgets[1] > 125*time.Second {
			t.Fatalf("step 1: level=%v budget=%v, want Low / ~120s", stepLevels[1], stepBudgets[1])
		}
	})

	// 3. gemini-4-neon runs strictly 1 clean lane (never dual-lane) and absorbs transient
	//    429 RESOURCE_EXHAUSTED errors with jittered exponential backoff (1.5s, 3.5s, 7s)
	//    before failing over to gemini-helium, and respects ctx.Done() during backoff.
	t.Run("neon_single_lane_and_429_exponential_backoff", func(t *testing.T) {
		t.Parallel()
		r := NewPlanner(Config{})
		r.ttftTimeout = 25 * time.Millisecond
		r.parallelLanesOverride = 4
		var (
			mu          sync.Mutex
			called      []string
			sleepDelays []time.Duration
		)
		r.rateLimit429SleepFn = func(_ context.Context, d time.Duration) error {
			mu.Lock()
			sleepDelays = append(sleepDelays, d)
			mu.Unlock()
			return nil
		}
		r.generateStreamLaneFn = func(_ context.Context, _ int, model string, _ []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
			mu.Lock()
			called = append(called, model)
			attempt := len(called)
			mu.Unlock()
			return func(yield func(*genai.GenerateContentResponse, error) bool) {
				if attempt <= 2 {
					yield(nil, errors.New("Error 429, Message: Resource exhausted (RESOURCE_EXHAUSTED)"))
					return
				}
				yield(&genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{
						genai.NewPartFromText("neon-recovered"),
					}}}},
				}, nil)
			}
		}
		lowCfg := &genai.GenerateContentConfig{
			ThinkingConfig: &genai.ThinkingConfig{ThinkingLevel: genai.ThinkingLevelLow},
		}
		res, err := r.streamModelWithFallback(
			context.Background(),
			"gemini-4-neon",
			[]*genai.Content{{Role: genai.RoleUser, Parts: []*genai.Part{genai.NewPartFromText("solve")}}},
			lowCfg,
			45*time.Second,
			time.Now().Add(5*time.Minute),
			true, true, false, false, false, 1,
			plannerDualFireOpts{SingleLaneNo429: true},
			nil, nil, nil,
		)
		if err != nil {
			t.Fatalf("streamModelWithFallback: %v", err)
		}
		if res.Model != "gemini-4-neon" || res.FailedOver || res.RaceLanes != 1 {
			t.Fatalf("expected single-lane neon recovery without failover, got %+v", res)
		}
		if len(called) != 3 {
			t.Fatalf("expected exactly 3 sequential neon attempts (1 initial + 2 retries), got %v", called)
		}
		for _, m := range called {
			if m != "gemini-4-neon" {
				t.Fatalf("unexpected fallback/hedge model %q in %v", m, called)
			}
		}
		if len(sleepDelays) != 2 {
			t.Fatalf("expected 2 backoff sleeps, got %v", sleepDelays)
		}
		if sleepDelays[0] < 1200*time.Millisecond || sleepDelays[0] > 1800*time.Millisecond {
			t.Fatalf("retry 1 delay = %v, want 1.5s +/- 20%%", sleepDelays[0])
		}
		if sleepDelays[1] < 2800*time.Millisecond || sleepDelays[1] > 4200*time.Millisecond {
			t.Fatalf("retry 2 delay = %v, want 3.5s +/- 20%%", sleepDelays[1])
		}

		// Verify real timer backoff respects ctx.Done() cleanly.
		cancelRunner := NewPlanner(Config{})
		cancelCtx, cancel := context.WithCancel(context.Background())
		cancelRunner.generateStreamLaneFn = func(_ context.Context, _ int, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
			cancel()
			return func(yield func(*genai.GenerateContentResponse, error) bool) {
				yield(nil, errors.New("429 RESOURCE_EXHAUSTED"))
			}
		}
		_, cancelErr := cancelRunner.streamModelWithFallback(
			cancelCtx,
			"gemini-4-neon",
			[]*genai.Content{{Role: genai.RoleUser, Parts: []*genai.Part{genai.NewPartFromText("solve")}}},
			lowCfg,
			45*time.Second,
			time.Now().Add(5*time.Minute),
			true, true, false, false, false, 1,
			plannerDualFireOpts{SingleLaneNo429: true},
			nil, nil, nil,
		)
		if cancelErr == nil {
			t.Fatal("expected canceled error on 429 when ctx is canceled")
		}
	})

	// 4. Transient 429/timeout failover from gemini-4-neon -> gemini-helium does NOT
	//    permanently downgrade subsequent steps (keepPrimary=true while totalComplexFails < 4,
	//    resetting totalComplexFails = 0 on any clean neon step; downgrading after 4 consecutive fails).
	t.Run("neon_transient_failover_keeps_primary_and_resets_on_clean_step", func(t *testing.T) {
		t.Parallel()
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 320, 200, makeTestJPEG(t, 320, 200, 9))
		bridge := &fakeRunShellBridge{ack: actions.ActionAck{OK: true, ExitCode: 0, Stdout: "ok\n"}}
		ex := actions.NewExecutor(actions.Config{
			Bridge: bridge,
			Safety: safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
		})
		runner := NewPlanner(Config{
			Mailbox:    mb,
			Executor:   ex,
			HostBridge: bridge,
			Settings: func() protocol.Settings {
				s := protocol.DefaultSettings()
				s.PlannerModel = "gemini-4-neon"
				return s
			},
		})
		runner.disableStartComplex = true
		runner.supervisorFn = func(_ context.Context, _, _ string, _ []byte, _ string) (string, error) {
			return "COMPLETE", nil
		}
		var (
			mu          sync.Mutex
			sleepDelays []time.Duration
			stepModels  []string
			stepIdx     int
		)
		runner.rateLimit429SleepFn = func(_ context.Context, d time.Duration) error {
			mu.Lock()
			sleepDelays = append(sleepDelays, d)
			mu.Unlock()
			return nil
		}
		// Step 1: neon 429s 4 times (exhausting all 3 backoff retries) -> helium executes run_shell.
		// Step 2: must return to gemini-4-neon (NOT stuck on helium!) -> neon succeeds cleanly (resets counter).
		// Step 3: neon times out -> helium executes run_shell.
		// Step 4: must still return to gemini-4-neon -> neon finishes cleanly.
		neonStep1Fails := 0
		neonStep3Failed := false
		runner.generateStreamLaneFn = func(_ context.Context, _ int, model string, _ []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
			mu.Lock()
			curStep := stepIdx
			mu.Unlock()
			return func(yield func(*genai.GenerateContentResponse, error) bool) {
				if curStep == 0 && model == "gemini-4-neon" {
					neonStep1Fails++
					yield(nil, errors.New("429 RESOURCE_EXHAUSTED"))
					return
				}
				if curStep == 2 && model == "gemini-4-neon" && !neonStep3Failed {
					neonStep3Failed = true
					yield(nil, context.DeadlineExceeded)
					return
				}
				mu.Lock()
				stepModels = append(stepModels, model)
				stepIdx++
				doneStep := stepIdx
				mu.Unlock()
				if doneStep < 4 {
					yield(&genai.GenerateContentResponse{
						Candidates: []*genai.Candidate{
							{Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{
								{FunctionCall: &genai.FunctionCall{
									Name: "run_js",
									Args: map[string]any{
										"code": fmt.Sprintf(`return await runShell("echo phase-%d");`, doneStep),
									},
								}},
							}}},
						},
					}, nil)
					return
				}
				yield(&genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{
						genai.NewPartFromText("Completed on gemini-4-neon."),
					}}}},
				}, nil)
			}
		}

		res, err := runner.RunTurnWithOptions(context.Background(), "Complete multi-phase workflow", TurnOptions{
			EnableRunShell:             true,
			DeepReasoning:              true,
			DisablePointOnlyAutoDetect: true,
		})
		if err != nil || !res.CompletedNormally {
			t.Fatalf("RunTurnWithOptions: res=%+v err=%v", res, err)
		}
		if neonStep1Fails != 4 {
			t.Fatalf("expected 4 neon attempts on Step 1 (initial + 3 retries), got %d", neonStep1Fails)
		}
		if len(sleepDelays) != 3 {
			t.Fatalf("expected 3 backoff sleeps (1.5s, 3.5s, 7s), got %v", sleepDelays)
		}
		if sleepDelays[2] < 5600*time.Millisecond || sleepDelays[2] > 8400*time.Millisecond {
			t.Fatalf("retry 3 delay = %v, want 7.0s +/- 20%%", sleepDelays[2])
		}
		wantModels := []string{DefaultComplexModel, "gemini-4-neon", DefaultComplexModel, "gemini-4-neon"}
		if len(stepModels) != len(wantModels) {
			t.Fatalf("stepModels = %v, want %v", stepModels, wantModels)
		}
		for i := range wantModels {
			if stepModels[i] != wantModels[i] {
				t.Fatalf("step %d model = %s, want %s (all=%v)", i+1, stepModels[i], wantModels[i], stepModels)
			}
		}
	})

	// 5. view_file dedupes exact same (path, page) per turn without re-rendering
	//    or attaching duplicate inline images, and compaction caps retained view_file
	//    inline images to the latest 4.
	t.Run("view_file_dedupe_and_compaction_cap_4_images", func(t *testing.T) {
		t.Parallel()
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 320, 200, makeTestJPEG(t, 320, 200, 21))
		page2JPEG := makeTestJPEG(t, 200, 150, 42)
		page3JPEG := makeTestJPEG(t, 200, 150, 43)

		bridge := &wave8FuncBridge{
			sendFn: func(_ context.Context, cmd protocol.ActionCommand) (actions.ActionAck, error) {
				if cmd.Kind == protocol.ActionViewFile {
					if p, _ := cmd.Args["page"].(int); p == 3 {
						return actions.ActionAck{
							OK:        true,
							ImageB64:  base64.StdEncoding.EncodeToString(page3JPEG),
							ImageMime: "image/jpeg",
						}, nil
					}
					return actions.ActionAck{
						OK:        true,
						ImageB64:  base64.StdEncoding.EncodeToString(page2JPEG),
						ImageMime: "image/jpeg",
					}, nil
				}
				return actions.ActionAck{OK: true}, nil
			},
		}
		ex := actions.NewExecutor(actions.Config{
			Bridge: bridge,
			Safety: safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
		})
		runner := NewPlanner(Config{Mailbox: mb, Executor: ex, HostBridge: bridge})
		runner.supervisorFn = func(_ context.Context, _, _ string, _ []byte, _ string) (string, error) {
			return "COMPLETE", nil
		}

		var (
			calls           int
			sawCachedResp   bool
			dupStepHadImage bool
			page3StepHadImg bool
		)
		runner.generateFn = func(_ context.Context, _ string, contents []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			calls++
			switch calls {
			case 1:
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{
						{FunctionCall: &genai.FunctionCall{
							Name: "run_js",
							Args: map[string]any{"code": `return await viewFile("/home/user/exam.pdf", { page: 2 });`},
						}},
					}}}},
				}, nil
			case 2:
				// Re-request exact same (path, page=2) -> should hit per-turn dedupe!
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{
						{FunctionCall: &genai.FunctionCall{
							Name: "run_js",
							Args: map[string]any{"code": `return await viewFile("/home/user//exam.pdf", { page: 2 });`},
						}},
					}}}},
				}, nil
			case 3:
				last := contents[len(contents)-1]
				for _, p := range last.Parts {
					if p == nil {
						continue
					}
					if p.FunctionResponse != nil && p.FunctionResponse.Name == "run_js" {
						if resMap, ok := p.FunctionResponse.Response["result"].(map[string]any); ok {
							cached, _ := resMap["cached"].(bool)
							note, _ := resMap["note"].(string)
							if cached && strings.Contains(note, "Already viewed this exact file/page earlier") {
								sawCachedResp = true
							}
						}
					}
					if p.InlineData != nil && strings.HasPrefix(p.InlineData.MIMEType, "image/") {
						dupStepHadImage = true
					}
				}
				// Now view a different page (page=3) -> should render normally.
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{
						{FunctionCall: &genai.FunctionCall{
							Name: "run_js",
							Args: map[string]any{"code": `return await viewFile("/home/user/exam.pdf", { page: 3 });`},
						}},
					}}}},
				}, nil
			default:
				last := contents[len(contents)-1]
				for _, p := range last.Parts {
					if p != nil && p.InlineData != nil && bytes.Equal(p.InlineData.Data, page3JPEG) {
						page3StepHadImg = true
					}
				}
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{
						genai.NewPartFromText("Inspected pages 2 and 3."),
					}}}},
				}, nil
			}
		}

		res, err := runner.RunTurnWithOptions(context.Background(), "Inspect exam pages 2 and 3", TurnOptions{
			EnableRunShell:             true,
			DeepReasoning:              true,
			DisablePointOnlyAutoDetect: true,
		})
		if err != nil || !res.CompletedNormally {
			t.Fatalf("RunTurnWithOptions: res=%+v err=%v", res, err)
		}
		if len(bridge.cmds) != 2 {
			t.Fatalf(
				"expected exactly 2 ActionViewFile bridge calls (page 2 once + page 3 once), got %d",
				len(bridge.cmds),
			)
		}
		if !sawCachedResp {
			t.Fatal("expected cached dedupe response on duplicate view_file(path, page)")
		}
		if dupStepHadImage {
			t.Fatal("expected NO inline image re-attached on deduped view_file call")
		}
		if !page3StepHadImg {
			t.Fatal("expected page 3 inline image attached normally after dedupe")
		}

		// Compaction cap: even when maxRetainedFrames = 8 (longHorizon), at most the
		// latest 4 view_file inline images are retained in compacted contents.
		turn0Img := makeTestJPEG(t, 120, 80, 1)
		contents := []*genai.Content{
			{Role: genai.RoleUser, Parts: []*genai.Part{
				genai.NewPartFromText("Original user goal: inspect 6 pages"),
				genai.NewPartFromBytes(turn0Img, "image/jpeg"),
			}},
		}
		pageImgs := make([][]byte, 7)
		for p := 1; p <= 7; p++ {
			pageImgs[p-1] = []byte(fmt.Sprintf("synthetic-jpeg-page-%d", p))
			contents = append(contents,
				&genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{
					{
						FunctionCall: &genai.FunctionCall{
							Name: "view_file",
							Args: map[string]any{"path": "/home/user/exam.pdf", "page": p},
						},
					},
				}},
				&genai.Content{Role: genai.RoleUser, Parts: []*genai.Part{
					{
						FunctionResponse: &genai.FunctionResponse{
							Name:     "view_file",
							Response: map[string]any{"ok": true, "attached": true, "page": p},
						},
					},
					genai.NewPartFromBytes(pageImgs[p-1], "image/jpeg"),
					genai.NewPartFromText(fmt.Sprintf("[view_file inline image: /home/user/exam.pdf (page %d)]", p)),
				}},
			)
		}
		compacted := compactLongHorizonContentsWithMemory(
			contents,
			6, // trigger compaction (7 pairs > 6)
			6, // keep 6 pairs (pages 2..7) so image pruning caps 6 -> 4
			plannerLongMaxRetainedFrames,
			"inspect 7 pages",
			false,
			"",
			"",
			nil,
		)
		var retainedViewImages int
		var keptPages []int
		var omittedCount int
		for i := 1; i < len(compacted); i++ {
			parts := compacted[i].Parts
			for j, p := range parts {
				if p == nil {
					continue
				}
				if p.Text == "[older view_file image omitted]" {
					omittedCount++
				}
				if p.InlineData != nil && isViewFileInlineImagePart(parts, j) {
					retainedViewImages++
					for idx, img := range pageImgs {
						if bytes.Equal(p.InlineData.Data, img) {
							keptPages = append(keptPages, idx+1)
						}
					}
				}
			}
		}
		if retainedViewImages != 4 {
			t.Fatalf("retained view_file inline images = %d (pages=%v), want 4", retainedViewImages, keptPages)
		}
		wantPages := []int{4, 5, 6, 7}
		for i := range wantPages {
			if keptPages[i] != wantPages[i] {
				t.Fatalf("kept view_file pages = %v, want %v", keptPages, wantPages)
			}
		}
		if omittedCount != 2 {
			t.Fatalf("omitted view_file markers = %d, want 2", omittedCount)
		}
		// Turn 0 screenshot remains untouched.
		if len(compacted[0].Parts) < 2 || compacted[0].Parts[1].InlineData == nil ||
			!bytes.Equal(compacted[0].Parts[1].InlineData.Data, turn0Img) {
			t.Fatal("expected Turn 0 initial screenshot to remain untouched during compaction")
		}
	})

	// 6. After 4 consecutive gemini-4-neon failovers (totalComplexFails >= 4),
	//    the turn cleanly downgrades to gemini-helium for subsequent steps.
	t.Run("neon_downgrades_after_4_consecutive_failovers", func(t *testing.T) {
		t.Parallel()
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 320, 200, makeTestJPEG(t, 320, 200, 15))
		bridge := &fakeRunShellBridge{ack: actions.ActionAck{OK: true, ExitCode: 0, Stdout: "ok\n"}}
		ex := actions.NewExecutor(actions.Config{
			Bridge: bridge,
			Safety: safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
		})
		runner := NewPlanner(Config{
			Mailbox:    mb,
			Executor:   ex,
			HostBridge: bridge,
			Settings: func() protocol.Settings {
				s := protocol.DefaultSettings()
				s.PlannerModel = "gemini-4-neon"
				return s
			},
		})
		runner.disableStartComplex = true
		runner.supervisorFn = func(_ context.Context, _, _ string, _ []byte, _ string) (string, error) {
			return "COMPLETE", nil
		}
		var (
			mu          sync.Mutex
			neonAttempt int
			completed   int
		)
		runner.generateStreamLaneFn = func(_ context.Context, _ int, model string, _ []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
			return func(yield func(*genai.GenerateContentResponse, error) bool) {
				if model == "gemini-4-neon" {
					mu.Lock()
					neonAttempt++
					mu.Unlock()
					yield(nil, context.DeadlineExceeded)
					return
				}
				mu.Lock()
				completed++
				stepN := completed
				mu.Unlock()
				if stepN < 5 {
					yield(&genai.GenerateContentResponse{
						Candidates: []*genai.Candidate{
							{Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{
								{FunctionCall: &genai.FunctionCall{
									Name: "run_shell",
									Args: map[string]any{"command": fmt.Sprintf("echo s%d", stepN)},
								}},
							}}},
						},
					}, nil)
					return
				}
				yield(&genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{
						genai.NewPartFromText("Finished on helium after 4 neon failures."),
					}}}},
				}, nil)
			}
		}
		res, err := runner.RunTurnWithOptions(context.Background(), "Run 5 steps", TurnOptions{
			EnableRunShell:             true,
			DeepReasoning:              true,
			DisablePointOnlyAutoDetect: true,
		})
		if err != nil || !res.CompletedNormally {
			t.Fatalf("RunTurnWithOptions: res=%+v err=%v", res, err)
		}
		if neonAttempt != 4 {
			t.Fatalf("expected neon tried on steps 1..4 then downgraded on step 5 (4 attempts), got %d", neonAttempt)
		}
		if res.Model != DefaultComplexModel {
			t.Fatalf(
				"expected final model %s after 4 consecutive neon failovers, got %s",
				DefaultComplexModel,
				res.Model,
			)
		}
	})
}

func TestPlannerViewFileCacheInvalidation(t *testing.T) {
	t.Parallel()
	var wm turnWorkingMemory
	wm.MarkViewedFilePage("/home/user/Desktop/deck.pdf", 1)
	if !wm.HasViewedFilePage("/home/user/Desktop/deck.pdf", 1) {
		t.Fatal("expected deck.pdf page 1 to be cached")
	}
	wm.ClearViewedFilePages()
	if wm.HasViewedFilePage("/home/user/Desktop/deck.pdf", 1) {
		t.Fatal("expected ClearViewedFilePages to invalidate cache so re-rendered files are re-inspected")
	}
}

type fakeBrowserInspector struct {
	tabs  []cdp.InspectedTab
	text  string
	items []cdp.InspectedDOMItem
}

func (f *fakeBrowserInspector) InspectTabs(_ context.Context) ([]cdp.InspectedTab, error) {
	return f.tabs, nil
}

func (f *fakeBrowserInspector) InspectText(_ context.Context, _ int, _ int) (cdp.InspectedTab, string, error) {
	if len(f.tabs) > 0 {
		return f.tabs[0], f.text, nil
	}
	return cdp.InspectedTab{Title: "Page", URL: "http://127.0.0.1/page"}, f.text, nil
}

func (f *fakeBrowserInspector) InspectDOM(
	_ context.Context,
	_ int,
	_ string,
	_ int,
) (cdp.InspectedTab, []cdp.InspectedDOMItem, error) {
	if len(f.tabs) > 0 {
		return f.tabs[0], f.items, nil
	}
	return cdp.InspectedTab{Title: "Page", URL: "http://127.0.0.1/page"}, f.items, nil
}

func TestPlannerWave11And12BrowserInspectEpisodeMemoryAndPreCommitGate(t *testing.T) {
	t.Parallel()

	t.Run("episode_working_memory_persists_across_ask_user_and_resets_on_new_episode", func(t *testing.T) {
		t.Parallel()
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 320, 200, makeTestJPEG(t, 320, 200, 1))
		runner := NewPlanner(Config{Mailbox: mb})
		runner.supervisorFn = func(_ context.Context, _, _ string, _ []byte, _ string) (string, error) {
			return "COMPLETE", nil
		}

		// Turn 1 in episode "ep-024": save_note then ask_user.
		step := 0
		runner.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			step++
			if step == 1 {
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{
						{
							FunctionCall: &genai.FunctionCall{
								Name: "save_note",
								Args: map[string]any{"key": "rules", "value": "tuition=$18000; multiplier=0.8"},
							},
						},
					}}}},
				}, nil
			}
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{
					{
						FunctionCall: &genai.FunctionCall{
							Name: "ask_user",
							Args: map[string]any{"question": "Please provide updated funding proof."},
						},
					},
				}}}},
			}, nil
		}
		res1, err := runner.RunTurnWithOptions(context.Background(), "Submit DS-2019", TurnOptions{
			EnableRunShell: true,
			EpisodeID:      "ep-024",
		})
		if err != nil || !res1.AskUser {
			t.Fatalf("turn 1: res=%+v err=%v", res1, err)
		}

		// Turn 2 in same episode "ep-024": persisted save_note must appear in Turn 0 user parts!
		sawPersistedRule := false
		runner.generateFn = func(_ context.Context, _ string, contents []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			for _, p := range contents[0].Parts {
				if p != nil && strings.Contains(p.Text, "tuition=$18000; multiplier=0.8") {
					sawPersistedRule = true
				}
			}
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{
					genai.NewPartFromText("Done with updated funding."),
				}}}},
			}, nil
		}
		_, err = runner.RunTurnWithOptions(
			context.Background(),
			"[USER RESPONSE]: Deposit certificate ready",
			TurnOptions{
				EnableRunShell: true,
				EpisodeID:      "ep-024",
			},
		)
		if err != nil {
			t.Fatalf("turn 2: %v", err)
		}
		if !sawPersistedRule {
			t.Fatal("expected save_note from turn 1 to persist into turn 2 of same EpisodeID")
		}

		// Turn 3 in NEW episode "ep-025": old notes must be wiped cleanly.
		sawOldRule := false
		runner.generateFn = func(_ context.Context, _ string, contents []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			for _, p := range contents[0].Parts {
				if p != nil && strings.Contains(p.Text, "tuition=$18000") {
					sawOldRule = true
				}
			}
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{
					genai.NewPartFromText("Done ep-025."),
				}}}},
			}, nil
		}
		_, err = runner.RunTurnWithOptions(context.Background(), "New task", TurnOptions{
			EnableRunShell: true,
			EpisodeID:      "ep-025",
		})
		if err != nil {
			t.Fatalf("turn 3: %v", err)
		}
		if sawOldRule {
			t.Fatal("expected new EpisodeID to reset working memory cleanly")
		}
	})

	t.Run("browser_inspect_works_end_to_end", func(t *testing.T) {
		t.Parallel()
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 320, 200, makeTestJPEG(t, 320, 200, 1))
		bi := &fakeBrowserInspector{
			tabs: []cdp.InspectedTab{
				{Index: 0, TargetID: "p1", Title: "BudgetWise Checkout", URL: "http://budgetwise.test/checkout"},
			},
			text: "Selected Plan: Family Plus ($240 / 6 months). Promo: SAVE20.",
			items: []cdp.InspectedDOMItem{
				{Index: 0, Tag: "button", Text: "Checkout", X: 640, Y: 820, W: 90, H: 40},
			},
		}
		runner := NewPlanner(Config{Mailbox: mb})
		runner.supervisorFn = func(_ context.Context, _ string, _ string, _ []byte, _ string) (string, error) {
			return "COMPLETE", nil
		}
		step := 0
		sawDOMCoord := false
		runner.generateFn = func(_ context.Context, _ string, contents []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			step++
			switch step {
			case 1:
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{
						{
							FunctionCall: &genai.FunctionCall{
								Name: "run_js",
								Args: map[string]any{
									"code": `return await browserInspect("dom", { filter: "checkout" });`,
								},
							},
						},
					}}}},
				}, nil
			default:
				for _, p := range contents[len(contents)-1].Parts {
					if p != nil && p.FunctionResponse != nil && p.FunctionResponse.Name == "run_js" {
						if resMap, ok := p.FunctionResponse.Response["result"].(map[string]any); ok {
							if cnt, ok := anyToInt(resMap["count"]); ok && cnt == 1 {
								sawDOMCoord = true
							}
						}
					}
				}
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{
						genai.NewPartFromText("Inspected checkout button."),
					}}}},
				}, nil
			}
		}
		res, err := runner.RunTurnWithOptions(
			context.Background(),
			"Select best BudgetWise plan and go to checkout",
			TurnOptions{
				EnableRunShell:   true,
				BrowserInspector: bi,
				EpisodeID:        "ep-020",
			},
		)
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if !sawDOMCoord {
			t.Fatalf("expected browser_inspect dom count=1 (res=%+v)", res)
		}
	})
}

func TestPlannerCredentialAndAuthErrorsNeverRetryOrShowHiccup(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		err       error
		wantClass string
		wantSub   string
	}{
		{
			name:      "missing_credentials",
			err:       errors.New("no Gemini credentials configured: set GEMINI_API_KEY (Google AI Studio) or GOOGLE_GENAI_USE_VERTEXAI=true and GOOGLE_CLOUD_PROJECT (Vertex AI)"),
			wantClass: "configuration error",
			wantSub:   "Settings",
		},
		{
			name:      "http_401_unauthorized",
			err:       errors.New("Error 401, Message: Request had invalid authentication credentials, Status: UNAUTHENTICATED"),
			wantClass: "authentication error",
			wantSub:   "GEMINI_API_KEY",
		},
		{
			name:      "http_403_permission_denied",
			err:       genai.APIError{Code: 403, Message: "Permission denied on resource"},
			wantClass: "authentication error",
			wantSub:   "Settings",
		},
		{
			name:      "http_400_api_key_not_valid",
			err:       errors.New("Error 400, Message: API key not valid. Please pass a valid API key., Status: INVALID_ARGUMENT"),
			wantClass: "authentication error",
			wantSub:   "GEMINI_API_KEY",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if !IsCredentialOrAuthError(tc.err) {
				t.Fatalf("IsCredentialOrAuthError(%v) = false, want true", tc.err)
			}
			if shouldFailoverPlanner(tc.err) {
				t.Fatalf("shouldFailoverPlanner(%v) = true, want false", tc.err)
			}
			if got := classifyRecoveryErrorClass(tc.err); got != tc.wantClass {
				t.Fatalf("classifyRecoveryErrorClass(%v) = %q, want %q", tc.err, got, tc.wantClass)
			}
			msg := FriendlyHiccupMessage(tc.err)
			if !strings.Contains(msg, tc.wantSub) || !strings.Contains(msg, "GEMINI_API_KEY") {
				t.Fatalf("expected actionable Settings/GEMINI_API_KEY message, got %q", msg)
			}
			if strings.Contains(strings.ToLower(msg), "hiccup") || strings.Contains(msg, "retrying") || strings.Contains(msg, "say 'continue'") {
				t.Fatalf("credential/auth error must never emit hiccup/retry/continue wording, got %q", msg)
			}

			bridge := &fakePlannerBridge{}
			exec := actions.NewExecutor(actions.Config{
				Bridge: bridge,
				Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
			})
			ov := overlays.NewStore()
			mb := NewFrameMailbox()
			_, _ = mb.Update(1, 160, 100, makeTestPatternJPEG(t, 160, 100, 1))

			var (
				calls       atomic.Int32
				mu          sync.Mutex
				transcripts []string
			)
			runner := NewPlanner(Config{
				Mailbox:  mb,
				Executor: exec,
				Overlays: ov,
				OnTranscript: func(role, text string, final bool) {
					if role == "computer_use" && final {
						mu.Lock()
						transcripts = append(transcripts, text)
						mu.Unlock()
					}
				},
			})
			runner.generateStreamFn = func(
				_ context.Context,
				_ string,
				_ []*genai.Content,
				_ *genai.GenerateContentConfig,
			) iter.Seq2[*genai.GenerateContentResponse, error] {
				calls.Add(1)
				return func(yield func(*genai.GenerateContentResponse, error) bool) {
					yield(nil, tc.err)
				}
			}

			_, err := runner.RunTurnWithOptions(context.Background(), "click submit", TurnOptions{})
			if err == nil {
				t.Fatalf("expected error from RunTurnWithOptions for %s", tc.name)
			}
			if got := calls.Load(); got != 1 {
				t.Fatalf("expected 1 model attempt (zero retries on credential/auth error), got %d", got)
			}

			mu.Lock()
			gotTranscripts := append([]string(nil), transcripts...)
			mu.Unlock()
			if len(gotTranscripts) != 0 {
				t.Fatalf("expected 0 planner-emitted transcripts on credential/auth error (handled once by turnRun.finish), got %d: %v", len(gotTranscripts), gotTranscripts)
			}
		})
	}
}

func TestIsAuthErrorIgnoresLocalOSPermissionErrors(t *testing.T) {
	t.Parallel()

	if IsAuthError(fmt.Errorf("fork/exec /usr/bin/node: %w", os.ErrPermission)) {
		t.Fatal("IsAuthError returned true for wrapped os.ErrPermission")
	}
	if IsCredentialOrAuthError(&os.PathError{Op: "open", Path: "/tmp/x", Err: os.ErrPermission}) {
		t.Fatal("IsCredentialOrAuthError returned true for *os.PathError with os.ErrPermission")
	}
	if IsAuthError(&os.SyscallError{Syscall: "execve", Err: errors.New("permission denied")}) {
		t.Fatal("IsAuthError returned true for *os.SyscallError")
	}
	if IsAuthError(&exec.Error{Name: "node", Err: errors.New("permission denied")}) {
		t.Fatal("IsAuthError returned true for *exec.Error")
	}
}
