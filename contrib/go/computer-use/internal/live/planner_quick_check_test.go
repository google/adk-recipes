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
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/genai"

	"github.com/google/adk-recipes/contrib/go/computer-use/internal/actions"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/decisions"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/safety"
)

func TestQuickCheckVerdicts(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		q            quickCheckResult
		failed, done bool
	}{
		{quickCheckResult{MovesOKProb: 0.01}, true, false},
		{quickCheckResult{MovesOKProb: 0.96}, false, false},
		{quickCheckResult{MovesOKProb: 0.97, FinishedProb: 0.97}, false, true},
		{quickCheckResult{MovesOKProb: 0.5, FinishedProb: 0.97}, false, false},
	} {
		if tc.q.movesFailed() != tc.failed || tc.q.looksFinished() != tc.done {
			t.Errorf("%+v: failed=%v done=%v", tc.q, tc.q.movesFailed(), tc.q.looksFinished())
		}
	}
}

func TestQuickApprovalHolds(t *testing.T) {
	t.Parallel()
	ok := quickApprovalState{ApprovedSeq: 3, MutateSeq: 3}
	if !quickApprovalHolds(ok) {
		t.Fatal("matching approval rejected")
	}
	for name, change := range map[string]func(*quickApprovalState){
		"later action":        func(s *quickApprovalState) { s.MutateSeq = 4 },
		"cleared":             func(s *quickApprovalState) { s.ApprovedSeq = 0 },
		"nothing done":        func(s *quickApprovalState) { s.ApprovedSeq, s.MutateSeq = 0, 0 },
		"pending plan":        func(s *quickApprovalState) { s.PendingPlan = 1 },
		"veto":                func(s *quickApprovalState) { s.Vetoes = 1 },
		"unresolved guidance": func(s *quickApprovalState) { s.UnresolvedGuidance = true },
		"always audit":        func(s *quickApprovalState) { s.AlwaysAudit = true },
		"dynamic screen":      func(s *quickApprovalState) { s.DynamicScreen = true },
	} {
		s := ok
		change(&s)
		if quickApprovalHolds(s) {
			t.Errorf("%s: approval must not skip the audit", name)
		}
	}
}

// quickTurn runs one deep turn with a scripted planner and decision model, and
// returns the result, how many exit audits ran and which actions reached the host.
func quickTurn(
	t *testing.T,
	answers string,
	script func(call int32, r *Planner) []*genai.Part,
) (TurnResult, int32, []protocol.ActionCommand) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(string(body), `"moves_ok"`) {
			if strings.Contains(string(body), "fifth box") { // the added request is not done yet
				answers = `{"answers":{"moves_ok":{"noul":0.97},"finished":{"noul":0.05},"kind":{"choice":"missing"}}}`
			}
			_, _ = w.Write([]byte(answers))
			return
		}
		_, _ = w.Write([]byte(`{"answers":{"on_track":{"noul":0.95},"wrong_window_or_stuck":{"noul":0.05}}}`))
	}))
	t.Cleanup(srv.Close)
	mb := NewFrameMailbox()
	_, _ = mb.Update(1, 160, 100, makeTestPatternJPEG(t, 160, 100, 1))
	var seq atomic.Int64
	seq.Store(1)
	bridge := &fakePlannerBridge{onSend: func(protocol.ActionCommand) {
		n := seq.Add(1)
		mb.TriggerPushAfter(n - 1)
		_, _ = mb.Update(n, 160, 100, makeTestPatternJPEG(t, 160, 100, int(n)))
	}}
	r := NewPlanner(Config{
		Mailbox:    mb,
		HostBridge: bridge,
		Executor: actions.NewExecutor(actions.Config{
			Bridge:       bridge,
			Safety:       safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
			DedupeWindow: time.Nanosecond,
		}),
		DecisionsClient: decisions.NewClient(decisions.Config{APIKey: "test-key", Endpoint: srv.URL}),
	})
	var audits, calls atomic.Int32
	r.supervisorFn = func(_ context.Context, mode, _ string, _ []byte, _ string) (string, error) {
		if mode == "audit" {
			audits.Add(1)
		}
		return "COMPLETE", nil
	}
	r.generateFn = func(context.Context, string, []*genai.Content, *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
		parts := script(calls.Add(1), r)
		return &genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{{Content: &genai.Content{Role: genai.RoleModel, Parts: parts}}},
		}, nil
	}
	res, err := r.RunTurnWithOptions(
		context.Background(),
		"Draw four boxes and label them",
		TurnOptions{DeepReasoning: true},
	)
	if err != nil {
		t.Fatal(err)
	}
	return res, audits.Load(), bridge.cmds
}

func clickBatch(code string) *genai.Part {
	return &genai.Part{FunctionCall: &genai.FunctionCall{Name: "run_js", Args: map[string]any{"code": code}}}
}

func TestQuickCheckTurns(t *testing.T) {
	t.Parallel()
	const sure = `{"answers":{"moves_ok":{"noul":0.99},"finished":{"noul":0.99},"kind":{"choice":"other"}}}`
	const unsure = `{"answers":{"moves_ok":{"noul":0.97},"finished":{"noul":0.60},"kind":{"choice":"other"}}}`
	drawThenReply := func(call int32, _ *Planner) []*genai.Part {
		if call == 1 {
			return []*genai.Part{clickBatch("await click(100, 100); await click(300, 300);")}
		}
		time.Sleep(300 * time.Millisecond) // let the parallel check land first
		return []*genai.Part{genai.NewPartFromText("All four boxes are labelled.")}
	}

	t.Run("sure check skips the audit but keeps the reply", func(t *testing.T) {
		t.Parallel()
		res, audits, _ := quickTurn(t, sure, drawThenReply)
		if audits != 0 || res.Text != "All four boxes are labelled." || !res.CompletedNormally {
			t.Fatalf("audits=%d text=%q normal=%v", audits, res.Text, res.CompletedNormally)
		}
	})
	t.Run("unsure check still audits", func(t *testing.T) {
		t.Parallel()
		if _, audits, _ := quickTurn(t, unsure, drawThenReply); audits == 0 {
			t.Fatal("exit audit was skipped")
		}
	})
	t.Run("request added after approval is audited", func(t *testing.T) {
		t.Parallel()
		_, audits, _ := quickTurn(t, sure, func(call int32, r *Planner) []*genai.Part {
			parts := drawThenReply(call, r)
			if call == 2 && !r.AppendDirective("and add a fifth box") {
				t.Error("directive not accepted")
			}
			return parts
		})
		if audits == 0 {
			t.Fatal("new request finished on the old approval")
		}
	})
	t.Run("failed batch stops later batches in the same reply", func(t *testing.T) {
		t.Parallel()
		_, _, cmds := quickTurn(t, unsure, func(call int32, _ *Planner) []*genai.Part {
			if call == 1 {
				return []*genai.Part{clickBatch(`throw new Error("boom");`), clickBatch("await click(777, 333);")}
			}
			return []*genai.Part{genai.NewPartFromText("Stopped.")}
		})
		for _, c := range cmds {
			if c.Kind == protocol.ActionClick {
				t.Fatalf("call after the failed one ran: %+v", c)
			}
		}
	})
}

func TestComplexOverloadCooldown(t *testing.T) {
	t.Parallel()

	r := NewPlanner(Config{})
	// Complex overload cooldown: 503 triggers cooldown, fast healthy win clears it.
	if r.isComplexOverloaded() {
		t.Fatal("fresh planner should not be overloaded")
	}
	if !isBackendOverload503Error(
		errors.New("Error 503 UNAVAILABLE: This model is currently experiencing high demand"),
	) {
		t.Fatal("expected 503 high demand error to be detected")
	}
	r.noteComplexOverload("planner_503")
	if !r.isComplexOverloaded() {
		t.Fatal("expected complex overload cooldown to be active after 503")
	}
	r.clearComplexOverloadIfHealthy(DefaultComplexModel, 1400)
	if r.isComplexOverloaded() {
		t.Fatal("expected fast healthy complex win to clear overload cooldown")
	}
}
