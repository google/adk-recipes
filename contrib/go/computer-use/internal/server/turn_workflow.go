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

package server

import (
	"context"
	"sync"

	"google.golang.org/adk/v2/agent"

	"github.com/google/adk-recipes/contrib/go/computer-use/internal/live"
)

// TurnWorkflowAgent returns the cached ADK workflowagent for executing turns
// through external ADK runners (e.g. A2A, agents-cli, Agent Command Center).
// It enforces full Hub lifecycle safety (host check, TurnController.BeginTurn,
// ensureFreshFrameForTurn, post-turn cleanup) without nested invoke_workflow
// recursion.
func (h *Hub) TurnWorkflowAgent() agent.Agent {
	if h == nil {
		return nil
	}
	h.turnWorkflowOnce.Do(func() {
		wf, err := live.NewTurnWorkflow(live.TurnWorkflowConfig{
			ExternalPrepare: h.prepareExternalWorkflowTurn,
		})
		if err == nil {
			h.turnWorkflow = wf
		}
	})
	return h.turnWorkflow
}

func (h *Hub) prepareExternalWorkflowTurn(ctx context.Context, userText string) (*live.PreparedTurn, error) {
	tr, err := h.beginTurn(ctx, turnSpec{
		Origin: originExternalWorkflow,
		Text:   userText,
	})
	if err != nil {
		return nil, err
	}

	ok := false
	var pt *live.PreparedTurn
	defer func() {
		if !ok {
			if pt != nil && pt.Cleanup != nil {
				pt.Cleanup()
			}
			if tr.funnel != nil && !isContinuousWatchGoal(tr.cleanText()) && h.activeCanvasPlanHeader() == "" {
				tr.funnel.ClearGoal("turn_done")
			}
			tr.release()
		}
	}()

	pt = h.planner.PrepareTurn(tr.ctx, tr.cleanText(), tr.opts)

	var cleanupOnce sync.Once
	origCleanup := pt.Cleanup
	pt.Cleanup = func() {
		cleanupOnce.Do(func() {
			if origCleanup != nil {
				origCleanup()
			}
			tr.release()
		})
	}

	origFinalize := pt.Finalize
	pt.Finalize = func(res live.TurnResult, winner string, err error) (live.TurnResult, error) {
		if origFinalize != nil {
			res, err = origFinalize(res, winner, err)
		}
		res = tr.finish(res, err)
		return res, err
	}
	ok = true
	return pt, nil
}
