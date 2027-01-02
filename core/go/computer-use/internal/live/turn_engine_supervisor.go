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
	"errors"
	"fmt"
	"strings"
	"sync"
)

// shadowState is what the strong model thinks of the fast model's first click. It is written beside the turn.
type shadowState struct {
	mu             sync.Mutex
	guidance       string
	mismatchStreak int
}

func (s *shadowState) takeGuidance() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	g := s.guidance
	s.guidance = ""
	return g
}

func (e *TurnEngine) isTurnCancelled() bool {
	return e.turnCtx.Err() != nil &&
		!errors.Is(e.turnCtx.Err(), context.DeadlineExceeded) &&
		!errors.Is(e.parentCtx.Err(), context.DeadlineExceeded)
}

func (e *TurnEngine) isDryRun() bool {
	return e.r != nil && e.r.cfg.Executor != nil && e.r.cfg.Executor.IsDryRunContext(e.turnCtx)
}

// shellEvidence is what a turn with shell access can show beyond the screenshot.
func (e *TurnEngine) shellEvidence() string {
	var parts []string
	add := func(s string) {
		if s = strings.TrimSpace(s); s != "" {
			parts = append(parts, s)
		}
	}
	if sc := e.r.cfg.SessionContext; sc != nil {
		if s := sc.Snapshot(); s.ActiveGoal != "" && s.LastCompletedGoal != "" && !strings.EqualFold(s.LastCompletedGoal, s.ActiveGoal) {
			add(fmt.Sprintf("Prior session goal: %q", s.LastCompletedGoal))
		}
		add(sc.RenderPromptContext(ContextRenderOptions{IncludeTurns: true, IncludeActions: true, IncludeInsights: true, MaxChars: 1800}))
	}
	if e.r.cfg.Overlays != nil {
		add(formatActiveOverlays(e.r.cfg.Overlays.Snapshot()))
	}
	if c := e.r.PeekJSCanvas(); c != nil {
		if m := c.DecisionManifest(); m.Active && strings.TrimSpace(m.Text) != "" {
			add("Active Canvas:\n" + strings.TrimSpace(m.Text))
		}
	}
	if e.workingMem != nil {
		add(e.workingMem.RenderNotesBlock())
	}
	add("Host mode: EnableRunShell (run_js with ask(question)/infeasible(reason) and runShell/viewFile/recallDoc are available)")
	add(e.tl.renderHostToolEvidenceBlock())
	add(e.r.livingCanvasBlock(1500))
	return strings.Join(parts, "\n")
}
