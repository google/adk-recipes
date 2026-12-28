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
	"iter"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/genai"

	"github.com/google/adk-recipes/contrib/go/computer-use/internal/actions"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/decisions"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/desktop"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/safety"
)

func TestAskedUserSuppressedWhenLiveVoiceContinuationPending(t *testing.T) {
	t.Parallel()

	mb := NewFrameMailbox()
	_, _ = mb.Update(1, 320, 200, makeTestPatternJPEG(t, 160, 100, 1))
	var fseq atomic.Int64
	fseq.Store(1)
	var r *Planner
	bridge := &fakePlannerBridge{
		onSend: func(_ protocol.ActionCommand) {
			n := fseq.Add(1)
			_, _ = mb.Update(n, 320, 200, makeTestPatternJPEG(t, 160, 100, int(1+n*13)))
			// Enqueue live voice continuation mid-run_js (after TTFT, right before ask() returns).
			if n == 2 && r != nil {
				_ = r.AppendDirective("just open the first headline")
			}
		},
	}
	st := desktop.NewState(nil)
	execInst := actions.NewExecutor(actions.Config{
		Bridge:  bridge,
		Desktop: st,
		Safety:  safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
	})
	r = NewPlanner(Config{
		Mailbox:    mb,
		Executor:   execInst,
		HostBridge: bridge,
		Desktop:    st,
	})
	r.skipFastCleanAuditInTest = true
	r.skipSettleDelayInTest = true
	t.Cleanup(r.CloseJSCanvas)

	var stepCount atomic.Int32
	var sawContinuation atomic.Bool
	var sawFunctionResponse atomic.Bool

	r.generateFn = func(_ context.Context, _ string, contents []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
		s := stepCount.Add(1)
		if s == 1 {
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{
					Role: genai.RoleModel,
					Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
						Name: "run_js",
						Args: map[string]any{"code": `await click(120, 120); ask("Which topic should I open?");`},
					}}},
				}}},
			}, nil
		}
		// Verify FunctionCall/FunctionResponse pairing AND continuation injection.
		last := contents[len(contents)-1]
		if last != nil && last.Role == genai.RoleUser {
			for _, p := range last.Parts {
				if p.FunctionResponse != nil && p.FunctionResponse.Name == "run_js" {
					sawFunctionResponse.Store(true)
				}
				if strings.Contains(p.Text, "just open the first headline") {
					sawContinuation.Store(true)
				}
			}
		}
		return &genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{{Content: &genai.Content{
				Role:  genai.RoleModel,
				Parts: []*genai.Part{genai.NewPartFromText("Opened the first headline.")},
			}}},
		}, nil
	}

	res, err := r.RunTurnWithOptions(context.Background(), "Open the news page", TurnOptions{StartComplex: true})
	if err != nil {
		t.Fatalf("RunTurnWithOptions: %v", err)
	}
	if !sawFunctionResponse.Load() {
		t.Fatal("expected FunctionResponse paired with run_js FunctionCall after suppressing stale ask_user")
	}
	if !sawContinuation.Load() {
		t.Fatal("expected pending live voice continuation to be injected instead of exiting on stale ask_user")
	}
	if res.Text != "Opened the first headline." {
		t.Fatalf("res.Text = %q, want %q", res.Text, "Opened the first headline.")
	}
}

func TestConcurrentMonitorCompleteJoinShortCircuitsRoutineFastAudit(t *testing.T) {
	t.Parallel()

	mb := NewFrameMailbox()
	_, _ = mb.Update(1, 320, 200, makeTestPatternJPEG(t, 160, 100, 1))
	var fseq atomic.Int64
	fseq.Store(1)
	bridge := &fakePlannerBridge{
		onSend: func(_ protocol.ActionCommand) {
			n := fseq.Add(1)
			// Keep step 2 visually unchanged so troubleTrigger launches concurrent monitor.
			seed := int(1 + n*13)
			if n == 3 {
				seed = int(1 + 2*13)
			}
			_, _ = mb.Update(n, 320, 200, makeTestPatternJPEG(t, 160, 100, seed))
		},
	}
	st := desktop.NewState(nil)
	execInst := actions.NewExecutor(actions.Config{
		Bridge:       bridge,
		Desktop:      st,
		Safety:       safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		DedupeWindow: time.Nanosecond,
		FrameSnapshot: func() actions.FrameInfo {
			f := mb.Latest()
			return actions.FrameInfo{FrameID: f.FrameID, Width: f.Width, Height: f.Height, JPEG: f.JPEG}
		},
	})
	r := NewPlanner(Config{
		Mailbox:    mb,
		Executor:   execInst,
		HostBridge: bridge,
		Desktop:    st,
	})
	r.skipFastCleanAuditInTest = false
	r.skipSettleDelayInTest = true
	t.Cleanup(r.CloseJSCanvas)
	var monitorCalls atomic.Int32
	var auditCalls atomic.Int32
	r.supervisorFn = func(_ context.Context, mode, _ string, _ []byte, _ string) (string, error) {
		if mode == "monitor" {
			monitorCalls.Add(1)
			time.Sleep(80 * time.Millisecond)
			return "COMPLETE", nil
		}
		auditCalls.Add(1)
		return "COMPLETE", nil
	}

	var step atomic.Int32
	r.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
		switch s := step.Add(1); {
		case s <= 2:
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{
					Role: genai.RoleModel,
					Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
						Name: "run_js",
						Args: map[string]any{"code": `await click(` + string(rune('1'+s)) + `00, 120);`},
					}}},
				}}},
			}, nil
		default:
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{
					Role:  genai.RoleModel,
					Parts: []*genai.Part{genai.NewPartFromText("Done.")},
				}}},
			}, nil
		}
	}

	res, err := r.RunTurnWithOptions(
		context.Background(),
		"Click the button and verify",
		TurnOptions{StartComplex: true},
	)
	if err != nil {
		t.Fatalf("RunTurnWithOptions: %v", err)
	}
	if monitorCalls.Load() < 1 {
		t.Fatalf("expected concurrent monitor to run, got %d calls", monitorCalls.Load())
	}
	if auditCalls.Load() != 0 {
		t.Fatalf(
			"expected concurrent monitor COMPLETE join to short-circuit routine fast audit (want 0 audit calls, got %d)",
			auditCalls.Load(),
		)
	}
	if !res.CompletedNormally {
		t.Fatalf("expected CompletedNormally=true, got %+v", res)
	}
}

func TestConcurrentMonitorJoinHonorsTurnCancel(t *testing.T) {
	t.Parallel()

	mb := NewFrameMailbox()
	_, _ = mb.Update(1, 320, 200, makeTestPatternJPEG(t, 160, 100, 1))
	var fseq atomic.Int64
	fseq.Store(1)
	bridge := &fakePlannerBridge{
		onSend: func(_ protocol.ActionCommand) {
			n := fseq.Add(1)
			seed := int(1 + n*13)
			if n == 3 {
				seed = int(1 + 2*13)
			}
			_, _ = mb.Update(n, 320, 200, makeTestPatternJPEG(t, 160, 100, seed))
		},
	}
	st := desktop.NewState(nil)
	execInst := actions.NewExecutor(actions.Config{
		Bridge:       bridge,
		Desktop:      st,
		Safety:       safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		DedupeWindow: time.Nanosecond,
		FrameSnapshot: func() actions.FrameInfo {
			f := mb.Latest()
			return actions.FrameInfo{FrameID: f.FrameID, Width: f.Width, Height: f.Height, JPEG: f.JPEG}
		},
	})
	r := NewPlanner(Config{
		Mailbox:    mb,
		Executor:   execInst,
		HostBridge: bridge,
		Desktop:    st,
	})
	r.skipFastCleanAuditInTest = false
	r.skipSettleDelayInTest = true
	t.Cleanup(r.CloseJSCanvas)

	turnCtx, turnCancel := context.WithCancel(context.Background())
	defer turnCancel()
	monitorStarted := make(chan struct{})
	r.supervisorFn = func(ctx context.Context, mode, _ string, _ []byte, _ string) (string, error) {
		if mode == "monitor" {
			select {
			case <-monitorStarted:
			default:
				close(monitorStarted)
			}
			<-ctx.Done()
			return "", ctx.Err()
		}
		return "COMPLETE", nil
	}

	var step atomic.Int32
	r.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
		switch s := step.Add(1); {
		case s <= 2:
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{
					Role: genai.RoleModel,
					Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
						Name: "run_js",
						Args: map[string]any{"code": `await click(` + string(rune('1'+s)) + `00, 120);`},
					}}},
				}}},
			}, nil
		default:
			go func() {
				<-monitorStarted
				time.Sleep(40 * time.Millisecond)
				turnCancel()
			}()
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{
					Role:  genai.RoleModel,
					Parts: []*genai.Part{genai.NewPartFromText("Done.")},
				}}},
			}, nil
		}
	}

	_, err := r.RunTurnWithOptions(turnCtx, "Click and finish", TurnOptions{StartComplex: true})
	if err == nil {
		t.Fatal("expected context.Canceled when turnCtx cancels during concurrent monitor join")
	}
}

func TestPostJSChokepointSkippedOnHealthyIntermediateHeliumStep(t *testing.T) {
	t.Parallel()

	var chokepointCalls atomic.Int32
	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		chokepointCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"answers": map[string]any{
				"next_action": map[string]any{
					"choice":        "done",
					"confidence":    0.92,
					"probabilities": map[string]float64{"done": 0.92},
				},
				"is_risky":    map[string]any{"noul": 0.02},
				"needs_reply": map[string]any{"noul": 0.02},
			},
		})
	}))
	defer decSrv.Close()

	r, _ := newFlashLiteMiddleTestPlanner(t, true)
	r.cfg.DecisionsClient = decisions.NewClient(decisions.Config{APIKey: "k", Endpoint: decSrv.URL})

	var step atomic.Int32
	r.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
		switch step.Add(1) {
		case 1:
			// Healthy intermediate run_js step (no done(), no canvas slots).
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{
					Role: genai.RoleModel,
					Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
						Name: "run_js",
						Args: map[string]any{"code": `await click(150, 120);`},
					}}},
				}}},
			}, nil
		case 2:
			if got := chokepointCalls.Load(); got != 0 {
				t.Errorf("expected 0 post_js_chokepoint calls after healthy intermediate helium step, got %d", got)
			}
			// Final step declares done() -> must invoke post_js_chokepoint.
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{
					Role: genai.RoleModel,
					Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
						Name: "run_js",
						Args: map[string]any{"code": `await click(250, 120); done("Finished");`},
					}}},
				}}},
			}, nil
		default:
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{
					Role:  genai.RoleModel,
					Parts: []*genai.Part{genai.NewPartFromText("Finished")},
				}}},
			}, nil
		}
	}

	if _, err := r.RunTurnWithOptions(
		context.Background(),
		"Click first then second item",
		TurnOptions{StartComplex: true},
	); err != nil {
		t.Fatalf("RunTurnWithOptions: %v", err)
	}
	if chokepointCalls.Load() < 1 {
		t.Fatalf("expected post_js_chokepoint to run when run_js declared done(), got %d calls", chokepointCalls.Load())
	}
}

func TestStaleFrameRefreshedAtStepStart(t *testing.T) {
	t.Parallel()

	mb := NewFrameMailbox()
	_, _ = mb.Update(1, 320, 200, makeTestPatternJPEG(t, 160, 100, 1))
	var fseq atomic.Int64
	fseq.Store(1)
	var reqFrameCalls atomic.Int32
	bridge := &fakePlannerBridge{
		onRequestFrame: func() {
			reqFrameCalls.Add(1)
			n := fseq.Add(1)
			_, _ = mb.Update(n, 320, 200, makeTestPatternJPEG(t, 160, 100, int(1+n*17)))
		},
	}
	st := desktop.NewState(nil)
	execInst := actions.NewExecutor(actions.Config{
		Bridge:  bridge,
		Desktop: st,
		Safety:  safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
	})
	r := NewPlanner(Config{
		Mailbox:    mb,
		Executor:   execInst,
		HostBridge: bridge,
		Desktop:    st,
	})
	r.skipFastCleanAuditInTest = true
	r.skipSettleDelayInTest = true
	t.Cleanup(r.CloseJSCanvas)

	var step atomic.Int32
	var sawRefreshMarker atomic.Bool
	r.generateFn = func(_ context.Context, _ string, contents []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
		switch step.Add(1) {
		case 1:
			// Backdate mailbox frame TS to 3s ago to simulate idle SCStream staleness.
			if f := mb.Latest(); f != nil {
				aged := *f
				aged.TS = time.Now().Add(-3 * time.Second)
				mb.latest.Store(&aged)
			}
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{
					Role: genai.RoleModel,
					Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
						Name: "run_js",
						Args: map[string]any{"code": `return "peeked";`},
					}}},
				}}},
			}, nil
		default:
			for _, c := range contents {
				for _, p := range c.Parts {
					if strings.Contains(p.Text, "[LIVE FRAME REFRESH]") {
						sawRefreshMarker.Store(true)
					}
				}
			}
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{
					Role:  genai.RoleModel,
					Parts: []*genai.Part{genai.NewPartFromText("Refreshed and done.")},
				}}},
			}, nil
		}
	}

	if _, err := r.RunTurnWithOptions(
		context.Background(),
		"Inspect and report",
		TurnOptions{StartComplex: true},
	); err != nil {
		t.Fatalf("RunTurnWithOptions: %v", err)
	}
	if reqFrameCalls.Load() < 1 {
		t.Fatalf("expected RequestFrame to be called at step>=1 when frame_age>=1500ms, got %d", reqFrameCalls.Load())
	}
	if !sawRefreshMarker.Load() {
		t.Fatal("expected refreshed screenshot with [LIVE FRAME REFRESH] marker injected into step 2 contents")
	}
}

func TestStaleFrameRefreshSkippedWhenPrivacyPaused(t *testing.T) {
	t.Parallel()

	mb := NewFrameMailbox()
	_, _ = mb.Update(1, 320, 200, makeTestPatternJPEG(t, 160, 100, 1))
	var reqFrameCalls atomic.Int32
	bridge := &fakePlannerBridge{
		onRequestFrame: func() {
			reqFrameCalls.Add(1)
		},
	}
	st := desktop.NewState(nil)
	sctx := NewSessionContext()
	sctx.UpdateUserActivity(false, false, true, false) // SecureInput = true -> privacy paused
	execInst := actions.NewExecutor(actions.Config{
		Bridge:  bridge,
		Desktop: st,
		Safety:  safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
	})
	r := NewPlanner(Config{
		Mailbox:        mb,
		Executor:       execInst,
		HostBridge:     bridge,
		Desktop:        st,
		SessionContext: sctx,
	})
	r.skipFastCleanAuditInTest = true
	r.skipSettleDelayInTest = true
	t.Cleanup(r.CloseJSCanvas)

	var step atomic.Int32
	r.generateFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
		switch step.Add(1) {
		case 1:
			if f := mb.Latest(); f != nil {
				aged := *f
				aged.TS = time.Now().Add(-3 * time.Second)
				mb.latest.Store(&aged)
			}
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{
					Role: genai.RoleModel,
					Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{
						Name: "run_js",
						Args: map[string]any{"code": `return "peeked";`},
					}}},
				}}},
			}, nil
		default:
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{Content: &genai.Content{
					Role:  genai.RoleModel,
					Parts: []*genai.Part{genai.NewPartFromText("Done.")},
				}}},
			}, nil
		}
	}

	if _, err := r.RunTurnWithOptions(
		context.Background(),
		"Inspect and report",
		TurnOptions{StartComplex: true},
	); err != nil {
		t.Fatalf("RunTurnWithOptions: %v", err)
	}
	if got := reqFrameCalls.Load(); got != 0 {
		t.Fatalf("expected 0 RequestFrame calls while privacy-paused, got %d", got)
	}
}

func TestHeliumPostToolTailGracePreservesEOFAndCutsOnLiveDirective(t *testing.T) {
	t.Parallel()

	// 1. gemini-helium waits past 200ms so Vertex finishes emitting UsageMetadata & KV-cache commit.
	r := NewPlanner(Config{})
	var sawUsage atomic.Bool
	r.generateStreamLaneFn = func(ctx context.Context, _ int, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
		return func(yield func(*genai.GenerateContentResponse, error) bool) {
			if !yield(&genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{
						{
							FunctionCall: &genai.FunctionCall{
								Name: "run_js",
								Args: map[string]any{"code": `await click(100,100);`},
							},
						},
					}},
				}},
			}, nil) {
				return
			}
			select {
			case <-time.After(180 * time.Millisecond):
				sawUsage.Store(true)
				yield(&genai.GenerateContentResponse{
					UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
						PromptTokenCount:        9000,
						CachedContentTokenCount: 7000,
					},
				}, nil)
			case <-ctx.Done():
				yield(nil, ctx.Err())
			}
		}
	}
	res, err := r.streamModelWithFallback(
		context.Background(), DefaultComplexModel,
		[]*genai.Content{{Role: genai.RoleUser, Parts: []*genai.Part{genai.NewPartFromText("go")}}},
		&genai.GenerateContentConfig{}, 10*time.Second, time.Now().Add(10*time.Second),
		false, false, false, false, false, 0, plannerDualFireOpts{},
		func(*genai.Part) bool { return true }, nil, nil,
	)
	if err != nil {
		t.Fatalf("streamModelWithFallback: %v", err)
	}
	if !sawUsage.Load() || res.Usage == nil || res.Usage.CachedContentTokenCount != 7000 {
		t.Fatalf(
			"expected gemini-helium stream to finish EOF & commit UsageMetadata, got sawUsage=%v usage=%+v",
			sawUsage.Load(),
			res.Usage,
		)
	}

	// 2. When a live user directive arrives mid-tail, gemini-helium STILL cuts off promptly (<250ms).
	r2 := NewPlanner(Config{})
	inbox := NewTurnInbox(true)
	r2.turnMu.Lock()
	r2.turnGen = 1
	r2.turnCancel = func() {}
	r2.activeInbox = inbox
	r2.activeEligibleAppend = true
	r2.turnMu.Unlock()
	r2.generateStreamLaneFn = func(ctx context.Context, _ int, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
		return func(yield func(*genai.GenerateContentResponse, error) bool) {
			if !yield(&genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{
						{
							FunctionCall: &genai.FunctionCall{
								Name: "run_js",
								Args: map[string]any{"code": `await click(100,100);`},
							},
						},
					}},
				}},
			}, nil) {
				return
			}
			go func() {
				time.Sleep(40 * time.Millisecond)
				_ = r2.AppendDirective("also scroll down")
			}()
			select {
			case <-time.After(5 * time.Second):
			case <-ctx.Done():
				yield(nil, ctx.Err())
			}
		}
	}
	t0 := time.Now()
	if _, err := r2.streamModelWithFallback(
		context.Background(), DefaultComplexModel,
		[]*genai.Content{{Role: genai.RoleUser, Parts: []*genai.Part{genai.NewPartFromText("go")}}},
		&genai.GenerateContentConfig{}, 10*time.Second, time.Now().Add(10*time.Second),
		false, false, false, false, false, 0, plannerDualFireOpts{},
		func(*genai.Part) bool { return true }, nil, nil,
	); err != nil {
		t.Fatalf("streamModelWithFallback(live directive): %v", err)
	}
	if elapsed := time.Since(t0); elapsed >= 350*time.Millisecond {
		t.Fatalf("expected live_user_directive to cut off gemini-helium tail promptly (<350ms), took %s", elapsed)
	}
}

func TestPureSayStepVerifyUsesVerbalReplySchema(t *testing.T) {
	t.Parallel()

	var capturedBody atomic.Value
	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		_ = json.NewDecoder(r.Body).Decode(&payload)
		raw, _ := json.Marshal(payload)
		capturedBody.Store(string(raw))
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"answers": map[string]any{
				"goal_visibly_achieved":      map[string]any{"noul": 0.94},
				"action_missed_or_no_effect": map[string]any{"noul": 0.03},
				"needs_stronger_model":       map[string]any{"noul": 0.05},
			},
		})
	}))
	defer decSrv.Close()

	r := NewPlanner(Config{
		DecisionsClient: decisions.NewClient(decisions.Config{APIKey: "k", Endpoint: decSrv.URL}),
	})
	vRes, ok := r.verifyStepOutcomeWithDecisions(
		context.Background(),
		makeTestPatternJPEG(t, 160, 100, 3),
		"Which option is right?",
		`Spoke verbal reply ONLY (0 OS actions executed): "Option B matches the spec."`,
		"",
	)
	if !ok || vRes.AchievedProb < 0.90 {
		t.Fatalf("verifyStepOutcomeWithDecisions = (%+v, %v), want AchievedProb>=0.90", vRes, ok)
	}
	gotBody, _ := capturedBody.Load().(string)
	if !strings.Contains(gotBody, "The agent spoke ONLY a verbal reply") {
		t.Fatalf("expected pure-say verification schema, got body=%s", gotBody)
	}
}
