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
	"encoding/base64"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/genai"

	"github.com/google/adk-recipes/core/go/computer-use/internal/actions"
	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/core/go/computer-use/internal/safety"
)

func TestPlannerKVCacheHysteresisPruningAndStickyHighRes(t *testing.T) {
	t.Parallel()
	t.Run("hysteresis_pruning_keeps_prefix_append_only_between_chunks", func(t *testing.T) {
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 160, 100, makeTestPatternJPEG(t, 160, 100, 1))
		var fseq atomic.Int64
		fseq.Store(1)
		bridge := &fakePlannerBridge{
			onSend: func(_ protocol.ActionCommand) {
				n := fseq.Add(1)
				_, _ = mb.Update(n, 160, 100, makeTestPatternJPEG(t, 160, 100, int(n+10)))
			},
		}
		exec := actions.NewExecutor(actions.Config{
			Bridge: bridge,
			Safety: safety.NewEngine(safety.EngineConfig{
				ProbeEnabled:   false,
				ChecksDisabled: true,
				Runaway: safety.NewRunawayGuard(
					safety.RunawayConfig{MaxActionsPerS: 500, MaxConsecutiveMutating: 50},
				),
			}),
			DedupeWindow: time.Nanosecond,
		})
		ta := NewPlanner(Config{Mailbox: mb, Executor: exec})

		var (
			step            int
			prevOmitted     int
			pruneEvents     int
			maxRetainedImgs int
		)
		ta.generateFn = func(_ context.Context, _ string, contents []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			step++
			omitted := 0
			imgs := 0
			for _, c := range contents {
				for _, p := range c.Parts {
					if p == nil {
						continue
					}
					if p.Text == "[older frame omitted]" {
						omitted++
					}
					if p.InlineData != nil && strings.HasPrefix(p.InlineData.MIMEType, "image/") {
						imgs++
					}
				}
			}
			if imgs > maxRetainedImgs {
				maxRetainedImgs = imgs
			}
			if omitted > prevOmitted {
				pruneEvents++
			}
			prevOmitted = omitted
			if step <= 23 {
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{
							genai.NewPartFromFunctionCall(
								"run_js",
								map[string]any{
									"code": fmt.Sprintf("await click(%d, %d);", 100+(step%6)*120, 200+(step%3)*120),
								},
							),
						},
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

		res, err := deepCheckPasses(ta).RunTurnWithOptions(
			context.Background(),
			"Run 23-step workflow",
			TurnOptions{DeepReasoning: true, EnableRunShell: true},
		)
		if err != nil {
			t.Fatalf("RunTurnWithOptions err: %v", err)
		}
		if res.Steps != 25 {
			t.Fatalf("expected all 24 steps and the deep check, got %d", res.Steps)
		}
		if maxRetainedImgs > 1+plannerLongMaxRetainedFrames {
			t.Fatalf("retained %d images, want <= %d", maxRetainedImgs, 1+plannerLongMaxRetainedFrames)
		}
		// Over steps 1..24 (before compaction at step 25), image retention (23->15)
		// is aligned with 23->15 step-pair compaction so 15-24 step turns suffer
		// zero mid-window image-eviction KV busts.
		if pruneEvents != 0 {
			t.Fatalf(
				"expected 0 mid-window image-eviction prune events (23->15 aligned with compaction) over 24 steps, got %d",
				pruneEvents,
			)
		}
	})

	t.Run("media_resolution_high_stays_sticky_after_view_file", func(t *testing.T) {
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 160, 100, makeTestJPEG(t, 160, 100, 1))
		tinyJPEG := makeTestJPEG(t, 64, 48, 5)
		tinyB64 := base64.StdEncoding.EncodeToString(tinyJPEG)
		bridge := &fakeRunShellBridge{
			ack: actions.ActionAck{OK: true, ImageB64: tinyB64, ImageMime: "image/jpeg"},
		}
		exec := actions.NewExecutor(actions.Config{
			Bridge:       bridge,
			Safety:       safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
			DedupeWindow: time.Nanosecond,
		})
		ta := NewPlanner(Config{Mailbox: mb, Executor: exec, HostBridge: bridge})
		var (
			step   int
			medRes []genai.MediaResolution
		)
		ta.generateFn = func(_ context.Context, _ string, _ []*genai.Content, cfg *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			step++
			if cfg != nil {
				medRes = append(medRes, cfg.MediaResolution)
			}
			switch step {
			case 1:
				return &genai.GenerateContentResponse{Candidates: []*genai.Candidate{{Content: &genai.Content{
					Role: genai.RoleModel,
					Parts: []*genai.Part{
						genai.NewPartFromFunctionCall(
							"run_js",
							map[string]any{"code": `return await viewFile("/tmp/a.pdf", { page: 1 });`},
						),
					},
				}}}}, nil
			case 2:
				return &genai.GenerateContentResponse{Candidates: []*genai.Candidate{{Content: &genai.Content{
					Role: genai.RoleModel,
					Parts: []*genai.Part{
						genai.NewPartFromFunctionCall(
							"run_js",
							map[string]any{"code": `return await runShell("echo hi");`},
						),
					},
				}}}}, nil
			default:
				return &genai.GenerateContentResponse{Candidates: []*genai.Candidate{{Content: &genai.Content{
					Role:  genai.RoleModel,
					Parts: []*genai.Part{genai.NewPartFromText("Done.")},
				}}}}, nil
			}
		}

		if _, err := deepCheckPasses(ta).RunTurnWithOptions(
			context.Background(),
			"Check file",
			TurnOptions{EnableRunShell: true},
		); err != nil {
			t.Fatalf("RunTurnWithOptions err: %v", err)
		}
		if len(medRes) < 3 {
			t.Fatalf("expected >=3 steps, got %v", medRes)
		}
		if medRes[1] != genai.MediaResolutionHigh || medRes[2] != genai.MediaResolutionHigh {
			t.Fatalf("expected MediaResolutionHigh to stay sticky on step 3 after view_file, got %v", medRes)
		}
	})
}
