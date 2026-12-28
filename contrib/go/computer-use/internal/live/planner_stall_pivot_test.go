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

	"google.golang.org/genai"

	"github.com/google/adk-recipes/contrib/go/computer-use/internal/actions"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/safety"
)

// The stall pivot note must only point the model at browser_inspect when that
// tool is actually declared for the turn.
func TestVisualStallPivotNoteMatchesDeclaredTools(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		inspector BrowserInspector
		goal      string
		wantBI    bool
	}{
		{name: "no_inspector", goal: "Book seat on web form", wantBI: false},
		{name: "inspector", inspector: &fakeBrowserInspector{}, goal: "Book seat on web form", wantBI: true},
		{name: "inspector_cdp_forbidden", inspector: &fakeBrowserInspector{}, goal: "Book seat on web form without CDP", wantBI: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			mb := NewFrameMailbox()
			staticJPEG := makeTestJPEG(t, 320, 200, 7)
			_, _ = mb.Update(1, 320, 200, staticJPEG)
			var frameSeq atomic.Int64
			frameSeq.Store(1)
			bridge := &wave8FuncBridge{
				sendFn: func(_ context.Context, cmd protocol.ActionCommand) (actions.ActionAck, error) {
					if cmd.Kind == protocol.ActionRunShell {
						return actions.ActionAck{OK: true, Stdout: "ok\n"}, nil
					}
					_, _ = mb.Update(frameSeq.Add(1), 320, 200, staticJPEG)
					return actions.ActionAck{OK: true}, nil
				},
			}
			exec := actions.NewExecutor(actions.Config{
				Bridge: bridge,
				FrameSnapshot: func() actions.FrameInfo {
					f := mb.Latest()
					if f == nil {
						return actions.FrameInfo{}
					}
					return actions.FrameInfo{FrameID: f.FrameID, Width: f.Width, Height: f.Height, JPEG: f.JPEG}
				},
				Safety: safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
			})
			runner := NewPlanner(Config{Mailbox: mb, Executor: exec, HostBridge: bridge})
			runner.supervisorFn = func(_ context.Context, mode, _ string, _ []byte, _ string) (string, error) {
				if mode == "monitor" {
					return "OK", nil
				}
				return "COMPLETE", nil
			}
			var stepNum int
			var pivot string
			var declaredBI bool
			runner.generateFn = func(_ context.Context, _ string, contents []*genai.Content, cfg *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
				stepNum++
				if stepNum <= 4 {
					return &genai.GenerateContentResponse{
						Candidates: []*genai.Candidate{
							{Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{
								{
									FunctionCall: &genai.FunctionCall{
										Name: "click",
										Args: map[string]any{"x": 200 + stepNum*40, "y": 300},
									},
								},
							}}},
						},
					}, nil
				}
				if stepNum == 5 {
					declaredBI = configHasBrowserInspect(cfg)
					if configHasToolName(cfg, "browser_inspect") {
						t.Errorf("browser_inspect must not be exposed as a top-level FunctionDeclaration")
					}
					for _, p := range contents[len(contents)-1].Parts {
						if p != nil && strings.Contains(p.Text, "[VISUAL STALL PIVOT:") {
							pivot = p.Text
						}
					}
				}
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{
						genai.NewPartFromText("Stopped."),
					}}}},
				}, nil
			}
			if _, err := runner.RunTurnWithOptions(context.Background(), tc.goal, TurnOptions{
				EnableRunShell:   true,
				DeepReasoning:    true,
				BrowserInspector: tc.inspector,
			}); err != nil {
				t.Fatalf("RunTurnWithOptions: %v", err)
			}
			if pivot == "" {
				t.Fatalf("expected [VISUAL STALL PIVOT:] note on step 5 (steps=%d)", stepNum)
			}
			if declaredBI != tc.wantBI {
				t.Fatalf("browserInspect declared=%v, want %v", declaredBI, tc.wantBI)
			}
			if got := strings.Contains(pivot, "browserInspect"); got != tc.wantBI {
				t.Fatalf(
					"pivot mentions browserInspect=%v, want %v (declared=%v): %q",
					got,
					tc.wantBI,
					declaredBI,
					pivot,
				)
			}
			if low := strings.ToLower(pivot); strings.Contains(low, "playwright") || strings.Contains(low, "cdp") {
				t.Fatalf("pivot must not suggest CDP/Playwright: %q", pivot)
			}
		})
	}
}
