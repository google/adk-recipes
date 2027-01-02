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
	"fmt"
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

func newTestBackendClient(t *testing.T, backend genai.Backend) *genai.Client {
	t.Helper()
	cc := &genai.ClientConfig{
		Backend: backend,
		APIKey:  "test-only-dummy-key",
	}
	c, err := genai.NewClient(context.Background(), cc)
	if err != nil {
		t.Fatalf("genai.NewClient(%v): %v", backend, err)
	}
	return c
}

func TestPlannerAIStudioHedgeScheduleCap(t *testing.T) {
	for _, tc := range []struct {
		name    string
		backend genai.Backend
	}{
		{name: "aistudio", backend: genai.BackendGeminiAPI},
		{name: "vertex", backend: genai.BackendVertexAI},
	} {
		t.Run(tc.name+"_caps_helium_to_1_primary_and_4_5s_hedge", func(t *testing.T) {
			r := NewPlanner(Config{
				GenAIClient: newTestBackendClient(t, tc.backend),
			})

			sched := r.resolveParallelRaceSchedule(
				DefaultComplexModel,
				plannerDualFireOpts{},
				plannerComplexHedgeDelay,
				true,
			)
			if sched.nPrimary != 1 {
				t.Fatalf("%s nPrimary = %d, want 1", tc.name, sched.nPrimary)
			}
			if sched.hedgeDelay != 4500*time.Millisecond {
				t.Fatalf("%s hedgeDelay = %s, want 4.5s", tc.name, sched.hedgeDelay)
			}

			// Veto-escalated MINIMAL/LOW steps keep the 4.5s capped hedge delay so backup
			// lane 1 rescues stalls 5s earlier; MEDIUM/HIGH thinking keep 9.5s (4e3aa79).
			for _, thinking := range []genai.ThinkingLevel{
				"",
				genai.ThinkingLevelMinimal,
				genai.ThinkingLevelLow,
			} {
				schedFastVeto := r.resolveParallelRaceSchedule(
					DefaultComplexModel,
					plannerDualFireOpts{VetoEscalated: true, ThinkingLevel: thinking},
					plannerComplexHedgeDelay,
					true,
				)
				if schedFastVeto.hedgeDelay != plannerCappedHedgeDelay {
					t.Fatalf("%s veto-escalated thinking=%q hedgeDelay = %s, want %s",
						tc.name, thinking, schedFastVeto.hedgeDelay, plannerCappedHedgeDelay)
				}
			}

			for _, thinking := range []genai.ThinkingLevel{
				genai.ThinkingLevelMedium,
				genai.ThinkingLevelHigh,
			} {
				schedDeepVeto := r.resolveParallelRaceSchedule(
					DefaultComplexModel,
					plannerDualFireOpts{VetoEscalated: true, ThinkingLevel: thinking},
					plannerComplexHedgeDelay,
					true,
				)
				if schedDeepVeto.hedgeDelay != plannerVetoEscalatedComplexHedgeDelay {
					t.Fatalf("%s veto-escalated thinking=%q hedgeDelay = %s, want %s",
						tc.name, thinking, schedDeepVeto.hedgeDelay, plannerVetoEscalatedComplexHedgeDelay)
				}
			}
		})
	}
}

func TestPlannerAIStudioVsVertexLiveRaceLanes(t *testing.T) {
	for _, tc := range []struct {
		name    string
		backend genai.Backend
	}{
		{name: "aistudio", backend: genai.BackendGeminiAPI},
		{name: "vertex", backend: genai.BackendVertexAI},
	} {
		t.Run(tc.name+"_live_race_strictly_caps_at_2_lanes", func(t *testing.T) {
			mb := NewFrameMailbox()
			_, _ = mb.Update(1, 160, 100, makeTestPatternJPEG(t, 160, 100, 1))

			var (
				mu          sync.Mutex
				telemetryRL int
				launched    atomic.Int32
			)
			r := NewPlanner(Config{
				Mailbox:     mb,
				GenAIClient: newTestBackendClient(t, tc.backend),
				OnDebugEvent: func(kind string, detail map[string]any, _ []byte, _ int64) {
					if kind == "planner_step" {
						if v, ok := detail["race_lanes"].(int); ok {
							mu.Lock()
							telemetryRL = v
							mu.Unlock()
						}
					}
				},
			})
			r.ttftTimeout = 25 * time.Millisecond

			r.generateStreamLaneFn = func(ctx context.Context, _ int, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
				n := launched.Add(1)
				return func(yield func(*genai.GenerateContentResponse, error) bool) {
					if n == 1 {
						<-ctx.Done()
						yield(nil, ctx.Err())
						return
					}
					select {
					case <-time.After(90 * time.Millisecond):
					case <-ctx.Done():
						yield(nil, ctx.Err())
						return
					}
					yield(&genai.GenerateContentResponse{
						Candidates: []*genai.Candidate{{
							Content: &genai.Content{
								Role:  genai.RoleModel,
								Parts: []*genai.Part{genai.NewPartFromText("Rescued by single hedge.")},
							},
						}},
					}, nil)
				}
			}

			res, err := checksPass(r).RunTurnWithOptions(context.Background(), "Summarize screen", TurnOptions{StartComplex: true})
			if err != nil {
				t.Fatalf("RunTurnWithOptions: %v", err)
			}
			if res.Text != "Rescued by single hedge." {
				t.Fatalf("unexpected res.Text = %q", res.Text)
			}
			if got := launched.Load(); got != 2 {
				t.Fatalf("%s launched %d lanes, want strictly 2 (1 primary + 1 hedge)", tc.name, got)
			}
			mu.Lock()
			gotRL := telemetryRL
			mu.Unlock()
			if gotRL > 2 {
				t.Fatalf("%s telemetry race_lanes = %d, want <= 2", tc.name, gotRL)
			}
		})
	}
}

func TestPlannerKVCacheLongRunHysteresisCadence(t *testing.T) {
	t.Parallel()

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
				safety.RunawayConfig{MaxActionsPerS: 500, MaxConsecutiveMutating: 100},
			),
		}),
		DedupeWindow: time.Nanosecond,
	})
	ta := NewPlanner(Config{Mailbox: mb, Executor: exec})
	ta.skipSettleDelayInTest = true

	var (
		step             int
		prevLen          int
		prevOmitted      int
		invalidationAt   []int
		imgCountAtStep   = make(map[int]int)
		maxRetainedImgs  int
		maxContentLength int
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
		imgCountAtStep[step] = imgs
		if imgs > maxRetainedImgs {
			maxRetainedImgs = imgs
		}
		if len(contents) > maxContentLength {
			maxContentLength = len(contents)
		}
		if step > 1 && (len(contents) < prevLen || omitted > prevOmitted) {
			invalidationAt = append(invalidationAt, step)
		}
		prevLen = len(contents)
		prevOmitted = omitted

		if step <= 32 {
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{
					Role: genai.RoleModel,
					Parts: []*genai.Part{
						genai.NewPartFromFunctionCall(
							"run_js",
							map[string]any{
								"code": fmt.Sprintf("await click(%d, %d);", 100+(step%7)*110, 180+(step%4)*110),
							},
						),
					},
				}}},
			}, nil
		}
		return &genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{{Content: &genai.Content{
				Role:  genai.RoleModel,
				Parts: []*genai.Part{genai.NewPartFromText("Completed 33-step game.")},
			}}},
		}, nil
	}

	res, err := deepCheckPasses(ta).RunTurnWithOptions(context.Background(), "Play 32-move board game", TurnOptions{DeepReasoning: true})
	if err != nil {
		t.Fatalf("RunTurnWithOptions: %v", err)
	}
	if res.Steps != 34 {
		t.Fatalf("expected 33 steps and the deep check, got %d", res.Steps)
	}
	// Strictly bounded image and content counts.
	if maxRetainedImgs > 1+plannerLongMaxRetainedFrames {
		t.Fatalf("maxRetainedImgs = %d, want <= %d", maxRetainedImgs, 1+plannerLongMaxRetainedFrames)
	}
	if maxContentLength > 1+plannerLongKeepRecentStepPairs*2 {
		t.Fatalf("maxContentLength = %d, want <= %d", maxContentLength, 1+plannerLongKeepRecentStepPairs*2)
	}
	// Prefix stays warm for steps 1..24 (24 consecutive steps with zero mid-window
	// image-eviction KV busts), compacts cleanly once at step 25 (24->15 pairs,
	// 15 intermediate images = 16 total), and stays warm for 8 more steps (26..33).
	wantInvalidations := []int{25}
	if len(invalidationAt) != len(wantInvalidations) || invalidationAt[0] != wantInvalidations[0] {
		t.Fatalf("prefix invalidation steps = %v, want %v", invalidationAt, wantInvalidations)
	}
	if imgCountAtStep[25] != 1+plannerFramePruneTarget {
		t.Fatalf(
			"step 25 retained %d images after compaction, want %d (Turn 0 + %d)",
			imgCountAtStep[25],
			1+plannerFramePruneTarget,
			plannerFramePruneTarget,
		)
	}
}
