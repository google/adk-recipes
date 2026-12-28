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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/genai"
)

func TestHasPendingUserDirectivesExcludesASRCorrection(t *testing.T) {
	t.Parallel()

	r := NewPlanner(Config{})
	turnCtx, turnCancel := context.WithCancel(context.Background())
	defer turnCancel()
	_ = turnCtx

	r.turnMu.Lock()
	r.turnGen = 7
	r.turnCancel = turnCancel
	r.activeInbox = NewTurnInbox(true)
	r.turnMu.Unlock()

	if r.hasPendingDirectives(7) || r.hasPendingUserDirectives(7) {
		t.Fatal("expected no pending directives initially")
	}

	// Enqueue an asr_correction: step boundaries still see it (hasPendingDirectives == true),
	// while mid-batch aborts ignore it (hasPendingUserDirectives == false).
	if !r.PatchActiveDirectiveForGen(7, "draw a circle", "draw a triangle", false) {
		t.Fatal("PatchActiveDirectiveForGen failed")
	}
	if !r.hasPendingDirectives(7) {
		t.Fatal("expected hasPendingDirectives(7) == true after asr_correction")
	}
	if r.hasPendingUserDirectives(7) {
		t.Fatal("expected hasPendingUserDirectives(7) == false for asr_correction only")
	}

	// Wrong generation must always return false.
	if r.hasPendingUserDirectives(6) || r.hasPendingDirectives(6) {
		t.Fatal("expected wrong generation to return false")
	}

	// Enqueue a directiveAppend alongside the correction -> hasPendingUserDirectives == true.
	if _, ok := r.AppendDirectiveWithGen("also add a label", false); !ok {
		t.Fatal("AppendDirectiveWithGen failed")
	}
	if !r.hasPendingUserDirectives(7) {
		t.Fatal("expected hasPendingUserDirectives(7) == true when directiveAppend is queued")
	}

	// Drain and test directiveRetraction alone -> hasPendingUserDirectives == true.
	_ = r.drainPendingDirectives(7)
	if r.hasPendingDirectives(7) || r.hasPendingUserDirectives(7) {
		t.Fatal("expected no pending directives after drain")
	}
	removedQueued, retractedActive := r.RetractDirectiveForGen(7, "background noise")
	if removedQueued || !retractedActive {
		t.Fatalf("expected active retraction, got removedQueued=%v retractedActive=%v", removedQueued, retractedActive)
	}
	if !r.hasPendingDirectives(7) || !r.hasPendingUserDirectives(7) {
		t.Fatal("expected both hasPendingDirectives and hasPendingUserDirectives == true for directiveRetraction")
	}
}

func TestPreferSameTierHedgeNeverDowngradesComplexToFlashLite(t *testing.T) {
	t.Parallel()

	if plannerComplexHedgeDelay != 4500*time.Millisecond {
		t.Fatalf("plannerComplexHedgeDelay = %s, want 4.5s", plannerComplexHedgeDelay)
	}

	r := NewPlanner(Config{})
	r.ttftTimeout = 200 * time.Millisecond

	var (
		mu          sync.Mutex
		calledModel []string
		calledLanes []int
		complexSeq  atomic.Int32
	)
	r.generateStreamLaneFn = func(ctx context.Context, lane int, model string, _ []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
		mu.Lock()
		calledModel = append(calledModel, model)
		calledLanes = append(calledLanes, lane)
		mu.Unlock()
		var attempt int32
		if model == DefaultComplexModel {
			attempt = complexSeq.Add(1)
		}
		return func(yield func(*genai.GenerateContentResponse, error) bool) {
			if model == DefaultComplexModel && attempt == 1 {
				// Primary lane stalls past the 50ms hedge delay.
				select {
				case <-time.After(2 * time.Second):
				case <-ctx.Done():
					yield(nil, ctx.Err())
				}
				return
			}
			// Fresh same-tier hedge lane responds immediately.
			yield(&genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role:  genai.RoleModel,
						Parts: []*genai.Part{genai.NewPartFromText("same-tier-helium-ok")},
					},
				}},
			}, nil)
		}
	}

	res, err := r.streamModelWithFallback(
		context.Background(),
		DefaultComplexModel,
		[]*genai.Content{{Role: genai.RoleUser, Parts: []*genai.Part{genai.NewPartFromText("draw diagram")}}},
		&genai.GenerateContentConfig{
			ThinkingConfig: &genai.ThinkingConfig{ThinkingLevel: genai.ThinkingLevelMinimal},
		},
		2*time.Second,
		time.Now().Add(5*time.Second),
		true, true, false, false, false, 1,
		plannerDualFireOpts{PreferSameTierHedge: true},
		nil, nil, nil,
	)
	if err != nil {
		t.Fatalf("streamModelWithFallback(PreferSameTierHedge=true): %v", err)
	}
	if res.Model != DefaultComplexModel {
		t.Fatalf("expected %s to win same-tier hedge, got %s", DefaultComplexModel, res.Model)
	}
	mu.Lock()
	defer mu.Unlock()
	if complexSeq.Load() < 2 {
		t.Fatalf(
			"expected fresh same-tier %s lane to launch on hedge, got models=%v lanes=%v",
			DefaultComplexModel,
			calledModel,
			calledLanes,
		)
	}
	for _, m := range calledModel {
		if m != DefaultComplexModel {
			t.Fatalf(
				"PreferSameTierHedge on %s must NEVER call non-Helium model; called=%v",
				DefaultComplexModel,
				calledModel,
			)
		}
	}
}
