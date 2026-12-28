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
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/adk-recipes/contrib/go/computer-use/internal/decisions"
)

func TestPrescreenSupervisorAwaitingUserInputAwareness(t *testing.T) {
	t.Parallel()

	// Verify the compact prescreen schema is valid JSON and includes awaiting_user_input.
	var qMap map[string]any
	if err := json.Unmarshal(plannerSupervisorPrescreenQuestionsCompact, &qMap); err != nil {
		t.Fatalf("invalid plannerSupervisorPrescreenQuestionsCompact JSON: %v", err)
	}
	if _, ok := qMap["awaiting_user_input"]; !ok {
		t.Fatalf("expected awaiting_user_input question in prescreen schema, got keys: %v", qMap)
	}

	makePlanner := func(taskComplete, needsDeep, awaitingUser float64) (*Planner, func()) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{
				"answers": {
					"on_track": {"type": "noul", "noul": 0.90, "confidence": 0.90},
					"task_complete": {"type": "noul", "noul": %.2f, "confidence": 0.90},
					"needs_deep_supervisor": {"type": "noul", "noul": %.2f, "confidence": 0.90},
					"awaiting_user_input": {"type": "noul", "noul": %.2f, "confidence": 0.90}
				}
			}`, taskComplete, needsDeep, awaitingUser)
		}))
		dc := decisions.NewClient(decisions.Config{APIKey: "test-key", Endpoint: srv.URL})
		return NewPlanner(Config{DecisionsClient: dc}), srv.Close
	}

	t.Run("high_awaiting_user_input_returns_DONE_AWAITING_USER_even_when_task_complete_low", func(t *testing.T) {
		p, closeSrv := makePlanner(0.10, 0.05, 0.85)
		defer closeSrv()

		verdict, handled := p.prescreenSupervisorWithDecisions(
			context.Background(),
			"audit",
			"Open the workspace and diagram items as I describe them",
			nil,
			"Agent paused and invited the user to start speaking.",
		)
		if !handled {
			t.Fatal("expected handled=true when awaiting_user_input >= 0.70")
		}
		if verdict != plannerSupervisorVerdictDoneAwaitingUser {
			t.Fatalf("expected verdict=%q, got %q", plannerSupervisorVerdictDoneAwaitingUser, verdict)
		}
		parsedVerdict, parsedDetail := parseSupervisorReply(verdict)
		if parsedVerdict != "COMPLETE" || parsedDetail != "" {
			t.Fatalf(
				"expected parseSupervisorReply(%q) = (COMPLETE, \"\"), got (%q, %q)",
				verdict,
				parsedVerdict,
				parsedDetail,
			)
		}
	})

	t.Run("moderate_awaiting_user_input_falls_through_instead_of_fast_rejecting", func(t *testing.T) {
		p, closeSrv := makePlanner(0.15, 0.05, 0.50)
		defer closeSrv()

		verdict, handled := p.prescreenSupervisorWithDecisions(
			context.Background(),
			"audit",
			"Prepare the document and take notes as I talk",
			nil,
			"Agent opened the document.",
		)
		if handled || verdict != "" {
			t.Fatalf(
				"expected fallthrough (\"\", false) when awaiting_user_input=0.50 and task_complete=0.15, got (%q, %v)",
				verdict,
				handled,
			)
		}
	})

	t.Run("low_awaiting_user_input_and_low_task_complete_still_fast_rejects", func(t *testing.T) {
		p, closeSrv := makePlanner(0.10, 0.05, 0.05)
		defer closeSrv()

		verdict, handled := p.prescreenSupervisorWithDecisions(
			context.Background(),
			"audit",
			"Click Submit and verify confirmation banner",
			nil,
			"Agent has not clicked Submit yet.",
		)
		if !handled {
			t.Fatal("expected handled=true fast-reject when awaiting_user_input=0.05 and task_complete=0.10")
		}
		if !strings.HasPrefix(verdict, "CONTINUE:") {
			t.Fatalf("expected CONTINUE fast-reject verdict, got %q", verdict)
		}
	})
}
