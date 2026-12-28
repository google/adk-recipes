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
	"errors"
	"iter"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/genai"

	"github.com/google/adk-recipes/contrib/go/computer-use/internal/actions"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/decisions"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/overlays"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/safety"
)

func TestTurnCommitGateBasics(t *testing.T) {
	t.Parallel()

	t.Run("nil_gate_is_approved", func(t *testing.T) {
		var g *TurnCommitGate
		if !g.Approved() || g.Rejected() || g.PromoteDeep() || g.Reason() != "" {
			t.Fatalf(
				"nil gate state = (approved=%v rejected=%v promoteDeep=%v reason=%q)",
				g.Approved(),
				g.Rejected(),
				g.PromoteDeep(),
				g.Reason(),
			)
		}
		if err := g.Wait(context.Background()); err != nil {
			t.Fatalf("nil gate Wait() = %v, want nil", err)
		}
		g.Approve()
		g.ApproveWithDeepReasoning()
		g.Reject("ignored")
	})

	t.Run("approve_unblocks_all_waiters_and_is_idempotent", func(t *testing.T) {
		g := NewTurnCommitGate()
		if g.Approved() || g.Rejected() {
			t.Fatal("new gate must be undecided")
		}
		const n = 4
		errs := make(chan error, n)
		for i := 0; i < n; i++ {
			go func() { errs <- g.Wait(context.Background()) }()
		}
		g.Approve()
		g.Approve()
		g.Reject("too late")
		if !g.Approved() || g.Rejected() || g.Reason() != "" {
			t.Fatalf(
				"unexpected state after Approve: approved=%v rejected=%v reason=%q",
				g.Approved(),
				g.Rejected(),
				g.Reason(),
			)
		}
		for i := 0; i < n; i++ {
			if err := <-errs; err != nil {
				t.Fatalf("waiter %d got err=%v, want nil", i, err)
			}
		}
	})

	t.Run("reject_unblocks_all_waiters_with_sentinel_and_reason", func(t *testing.T) {
		g := NewTurnCommitGate()
		const n = 4
		errs := make(chan error, n)
		for i := 0; i < n; i++ {
			go func() { errs <- g.Wait(context.Background()) }()
		}
		g.Reject("ambient_chatter")
		g.Reject("second_reason")
		g.Approve()
		if g.Approved() || !g.Rejected() || g.Reason() != "ambient_chatter" {
			t.Fatalf(
				"unexpected state after Reject: approved=%v rejected=%v reason=%q",
				g.Approved(),
				g.Rejected(),
				g.Reason(),
			)
		}
		for i := 0; i < n; i++ {
			err := <-errs
			if !errors.Is(err, ErrTurnCommitRejected) {
				t.Fatalf("waiter %d err=%v, want ErrTurnCommitRejected", i, err)
			}
		}
	})

	t.Run("approve_with_deep_reasoning_sets_promote_deep_atomically", func(t *testing.T) {
		g := NewTurnCommitGate()
		if g.PromoteDeep() {
			t.Fatal("new gate must have PromoteDeep()==false")
		}
		const n = 4
		errs := make(chan error, n)
		promoted := make(chan bool, n)
		for i := 0; i < n; i++ {
			go func() {
				err := g.Wait(context.Background())
				promoted <- g.PromoteDeep()
				errs <- err
			}()
		}
		g.ApproveWithDeepReasoning()
		g.Approve()
		g.Reject("too late")
		if !g.Approved() || g.Rejected() || !g.PromoteDeep() || g.Reason() != "" {
			t.Fatalf(
				"unexpected state after ApproveWithDeepReasoning: approved=%v rejected=%v promoteDeep=%v reason=%q",
				g.Approved(),
				g.Rejected(),
				g.PromoteDeep(),
				g.Reason(),
			)
		}
		for i := 0; i < n; i++ {
			if err := <-errs; err != nil {
				t.Fatalf("waiter %d got err=%v, want nil", i, err)
			}
			if !<-promoted {
				t.Fatalf("waiter %d observed PromoteDeep()==false after Wait() returned nil", i)
			}
		}

		// Plain Approve() must leave PromoteDeep()==false even if ApproveWithDeepReasoning() follows.
		g2 := NewTurnCommitGate()
		g2.Approve()
		g2.ApproveWithDeepReasoning()
		if !g2.Approved() || g2.PromoteDeep() {
			t.Fatalf(
				"Approve then ApproveWithDeepReasoning: approved=%v promoteDeep=%v, want true/false",
				g2.Approved(),
				g2.PromoteDeep(),
			)
		}

		// Reject() must keep PromoteDeep()==false even if ApproveWithDeepReasoning() follows.
		g3 := NewTurnCommitGate()
		g3.Reject("risky")
		g3.ApproveWithDeepReasoning()
		if g3.Approved() || !g3.Rejected() || g3.PromoteDeep() {
			t.Fatalf(
				"Reject then ApproveWithDeepReasoning: approved=%v rejected=%v promoteDeep=%v",
				g3.Approved(),
				g3.Rejected(),
				g3.PromoteDeep(),
			)
		}
	})

	t.Run("wait_respects_context_cancellation", func(t *testing.T) {
		g := NewTurnCommitGate()
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		err := g.Wait(ctx)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Wait(timeout ctx) = %v, want DeadlineExceeded", err)
		}
	})
}

func TestPlannerHTTPLoopCommitGateFailClosedAndOverlap(t *testing.T) {
	t.Run("rejected_tool_turn_starts_stream_immediately_with_zero_side_effects", func(t *testing.T) {
		var actionCount atomic.Int32
		bridge := &fakePlannerBridge{
			onSend: func(protocol.ActionCommand) { actionCount.Add(1) },
		}
		exec := actions.NewExecutor(actions.Config{
			Bridge: bridge,
			Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		})
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 320, 200, makeTestJPEG(t, 320, 200, 1))
		ov := overlays.NewStore()
		ov.ShowText("existing banner", "#fff", "#000", 10)
		sctx := NewSessionContext()

		var transcriptCalls atomic.Int32
		var progressCalls atomic.Int32
		ta := NewPlanner(Config{
			Mailbox:        mb,
			Executor:       exec,
			Overlays:       ov,
			SessionContext: sctx,
			OnTranscript: func(role, text string, final bool) {
				transcriptCalls.Add(1)
			},
			OnProgress: func(step int, status string) {
				progressCalls.Add(1)
			},
		})
		ta.progressPulseInitial = 10 * time.Millisecond
		ta.progressPulseInterval = 10 * time.Millisecond

		streamStarted := make(chan struct{})
		gate := NewTurnCommitGate()
		ta.generateStreamFn = func(ctx context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
			return func(yield func(*genai.GenerateContentResponse, error) bool) {
				close(streamStarted)
				yield(&genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role: genai.RoleModel,
							Parts: []*genai.Part{
								genai.NewPartFromFunctionCall("click", map[string]any{"x": 400, "y": 300}),
							},
						},
					}},
				}, nil)
			}
		}

		resCh := make(chan TurnResult, 1)
		errCh := make(chan error, 1)
		go func() {
			res, err := ta.RunTurnWithOptions(context.Background(), "Click the button", TurnOptions{
				CommitGate: gate,
			})
			resCh <- res
			errCh <- err
		}()

		// Verify LLM streaming starts IMMEDIATELY before CommitGate resolves!
		select {
		case <-streamStarted:
		case <-time.After(2 * time.Second):
			t.Fatal("expected GenerateContentStream to start before CommitGate resolved")
		}
		time.Sleep(25 * time.Millisecond)
		if actionCount.Load() != 0 {
			t.Fatalf("tool executed before CommitGate resolved: actions=%d", actionCount.Load())
		}
		if progressCalls.Load() != 0 {
			t.Fatalf("progress pulse fired before CommitGate resolved: calls=%d", progressCalls.Load())
		}

		// Reject gate -> must cancel cleanly with ZERO side effects.
		gate.Reject("ambient_chatter")

		res := <-resCh
		err := <-errCh
		if err != nil {
			t.Fatalf("RunTurnWithOptions err=%v, want nil", err)
		}
		if !res.Cancelled {
			t.Fatalf("res.Cancelled = false, want true (res=%+v)", res)
		}
		if actionCount.Load() != 0 {
			t.Fatalf("rejected turn executed %d OS actions, want 0", actionCount.Load())
		}
		if transcriptCalls.Load() != 0 {
			t.Fatalf("rejected turn emitted %d transcripts, want 0", transcriptCalls.Load())
		}
		if progressCalls.Load() != 0 {
			t.Fatalf("rejected turn emitted %d progress updates, want 0", progressCalls.Load())
		}
		if snap := sctx.Snapshot(); len(snap.Turns) != 0 || snap.ActiveGoal != "" {
			t.Fatalf("rejected turn polluted SessionContext: %+v", snap)
		}
		if snap := ov.Snapshot(); snap.Banner == nil || snap.Banner.Text != "existing banner" {
			t.Fatalf("rejected turn mutated overlays: %+v", snap.Banner)
		}
	})

	t.Run("rejected_text_only_turn_produces_zero_transcripts_or_history", func(t *testing.T) {
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 320, 200, makeTestJPEG(t, 320, 200, 1))
		sctx := NewSessionContext()
		var transcriptCalls atomic.Int32
		ta := NewPlanner(Config{
			Mailbox:        mb,
			SessionContext: sctx,
			OnTranscript: func(string, string, bool) {
				transcriptCalls.Add(1)
			},
		})
		streamStarted := make(chan struct{})
		gate := NewTurnCommitGate()
		ta.generateStreamFn = func(ctx context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
			return func(yield func(*genai.GenerateContentResponse, error) bool) {
				close(streamStarted)
				yield(&genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role:  genai.RoleModel,
							Parts: []*genai.Part{genai.NewPartFromText("I see a dashboard.")},
						},
					}},
				}, nil)
			}
		}

		resCh := make(chan TurnResult, 1)
		go func() {
			res, _ := ta.RunTurnWithOptions(context.Background(), "What is on screen?", TurnOptions{
				CommitGate: gate,
			})
			resCh <- res
		}()

		<-streamStarted
		gate.Reject("fastpath_handled")
		res := <-resCh
		if !res.Cancelled {
			t.Fatalf("res.Cancelled = false, want true")
		}
		if transcriptCalls.Load() != 0 {
			t.Fatalf("transcriptCalls = %d, want 0", transcriptCalls.Load())
		}
		if snap := sctx.Snapshot(); len(snap.Turns) != 0 {
			t.Fatalf("SessionContext turns = %d, want 0", len(snap.Turns))
		}
	})

	t.Run("approved_turn_executes_tool_after_overlap", func(t *testing.T) {
		var actionCount atomic.Int32
		bridge := &fakePlannerBridge{
			onSend: func(protocol.ActionCommand) { actionCount.Add(1) },
		}
		exec := actions.NewExecutor(actions.Config{
			Bridge: bridge,
			Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		})
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 320, 200, makeTestJPEG(t, 320, 200, 1))
		sctx := NewSessionContext()
		var transcriptCalls atomic.Int32
		ta := NewPlanner(Config{
			Mailbox:        mb,
			Executor:       exec,
			SessionContext: sctx,
			OnTranscript: func(string, string, bool) {
				transcriptCalls.Add(1)
			},
		})
		streamStarted := make(chan struct{})
		gate := NewTurnCommitGate()
		var step atomic.Int32
		ta.generateStreamFn = func(ctx context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
			n := step.Add(1)
			return func(yield func(*genai.GenerateContentResponse, error) bool) {
				if n == 1 {
					close(streamStarted)
					yield(&genai.GenerateContentResponse{
						Candidates: []*genai.Candidate{{
							Content: &genai.Content{
								Role: genai.RoleModel,
								Parts: []*genai.Part{
									genai.NewPartFromFunctionCall(
										"run_js",
										map[string]any{"code": "await click(400, 300);", "done": true},
									),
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

		resCh := make(chan TurnResult, 1)
		errCh := make(chan error, 1)
		go func() {
			res, err := ta.RunTurnWithOptions(context.Background(), "Click it", TurnOptions{
				CommitGate: gate,
			})
			resCh <- res
			errCh <- err
		}()

		<-streamStarted
		time.Sleep(15 * time.Millisecond)
		if actionCount.Load() != 0 {
			t.Fatalf("tool ran before Approve(): actions=%d", actionCount.Load())
		}
		gate.Approve()

		res := <-resCh
		if err := <-errCh; err != nil {
			t.Fatalf("RunTurnWithOptions err=%v", err)
		}
		if res.Cancelled {
			t.Fatal("approved turn should not be cancelled")
		}
		if actionCount.Load() == 0 {
			t.Fatal("expected click tool to execute after Approve()")
		}
		if transcriptCalls.Load() == 0 {
			t.Fatal("expected transcript to be emitted after Approve()")
		}
	})

	t.Run("approved_with_deep_reasoning_promotes_without_recalling_step0", func(t *testing.T) {
		var actionCount atomic.Int32
		bridge := &fakePlannerBridge{
			onSend: func(protocol.ActionCommand) { actionCount.Add(1) },
		}
		exec := actions.NewExecutor(actions.Config{
			Bridge: bridge,
			Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		})
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 320, 200, makeTestJPEG(t, 320, 200, 1))
		sctx := NewSessionContext()
		var (
			stepMu          sync.Mutex
			step0MediaRes   genai.MediaResolution
			step1MediaRes   genai.MediaResolution
			step0Calls      atomic.Int32
			totalCalls      atomic.Int32
			transcriptCalls atomic.Int32
		)
		ta := NewPlanner(Config{
			Mailbox:        mb,
			Executor:       exec,
			SessionContext: sctx,
			OnTranscript: func(string, string, bool) {
				transcriptCalls.Add(1)
			},
		})
		streamStarted := make(chan struct{})
		gate := NewTurnCommitGate()
		ta.generateStreamFn = func(ctx context.Context, _ string, _ []*genai.Content, cfg *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
			n := totalCalls.Add(1)
			stepMu.Lock()
			switch n {
			case 1:
				step0Calls.Add(1)
				if cfg != nil {
					step0MediaRes = cfg.MediaResolution
				}
			case 2:
				if cfg != nil {
					step1MediaRes = cfg.MediaResolution
				}
			}
			stepMu.Unlock()
			return func(yield func(*genai.GenerateContentResponse, error) bool) {
				if n == 1 {
					close(streamStarted)
					// Emit a run_js with done=true; if deepReasoning were NOT flipped on
					// commit, Planner would early-exit on Step 0 without running Step 1!
					yield(&genai.GenerateContentResponse{
						Candidates: []*genai.Candidate{{
							Content: &genai.Content{
								Role: genai.RoleModel,
								Parts: []*genai.Part{
									genai.NewPartFromFunctionCall(
										"run_js",
										map[string]any{"code": "await click(400, 300);", "done": true},
									),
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
							Parts: []*genai.Part{genai.NewPartFromText("Verified and completed.")},
						},
					}},
				}, nil)
			}
		}

		resCh := make(chan TurnResult, 1)
		errCh := make(chan error, 1)
		go func() {
			res, err := ta.RunTurnWithOptions(context.Background(), "Click and verify the multi-row state", TurnOptions{
				DeepReasoning: false,
				CommitGate:    gate,
			})
			resCh <- res
			errCh <- err
		}()

		<-streamStarted
		time.Sleep(15 * time.Millisecond)
		if actionCount.Load() != 0 {
			t.Fatalf("tool ran before ApproveWithDeepReasoning(): actions=%d", actionCount.Load())
		}
		gate.ApproveWithDeepReasoning()

		res := <-resCh
		if err := <-errCh; err != nil {
			t.Fatalf("RunTurnWithOptions err=%v", err)
		}
		if res.Cancelled {
			t.Fatal("promoted deep turn should not be cancelled")
		}
		if got := step0Calls.Load(); got != 1 {
			t.Fatalf("step0Calls = %d, want 1 (must not re-call Step 0)", got)
		}
		if got := totalCalls.Load(); got != 2 {
			t.Fatalf(
				"totalCalls = %d, want 2 (deepReasoning=true must prevent Step-0 done=true early-exit and proceed to Step 1 verification)",
				got,
			)
		}
		if actionCount.Load() != 1 {
			t.Fatalf("actionCount = %d, want 1", actionCount.Load())
		}
		if transcriptCalls.Load() == 0 {
			t.Fatal("expected transcript to be emitted after promoted deep turn")
		}
		stepMu.Lock()
		gotStep0Res, gotStep1Res := step0MediaRes, step1MediaRes
		stepMu.Unlock()
		if gotStep1Res != genai.MediaResolutionHigh {
			t.Fatalf(
				"Step 1 MediaResolution = %q, want %q (Step 0 was %q)",
				gotStep1Res,
				genai.MediaResolutionHigh,
				gotStep0Res,
			)
		}
	})
}

func TestPlannerSkipInitialFrameRefreshAndStaleThreshold(t *testing.T) {
	mb := NewFrameMailbox()
	_, _ = mb.Update(1, 160, 100, makeTestJPEG(t, 160, 100, 1))
	setFrameAge := func(age time.Duration) {
		cur := mb.Latest()
		cp := *cur
		cp.TS = time.Now().Add(-age)
		mb.latest.Store(&cp)
	}
	setFrameAge(400 * time.Millisecond)

	var reqCount atomic.Int32
	bridge := &fakePlannerBridge{
		onRequestFrame: func() {
			reqCount.Add(1)
			_, _ = mb.Update(2, 160, 100, makeTestJPEG(t, 160, 100, 2))
		},
	}
	ta := NewPlanner(Config{
		Mailbox:    mb,
		HostBridge: bridge,
	})
	ta.generateStreamFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
		return func(yield func(*genai.GenerateContentResponse, error) bool) {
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

	if _, err := ta.RunTurnWithOptions(context.Background(), "Look", TurnOptions{
		SkipInitialFrameRefresh: true,
	}); err != nil {
		t.Fatalf("RunTurnWithOptions(SkipInitialFrameRefresh=true): %v", err)
	}
	if reqCount.Load() != 0 {
		t.Fatalf("expected 0 RequestFrame calls with SkipInitialFrameRefresh=true, got %d", reqCount.Load())
	}

	// With SkipInitialFrameRefresh=false and age 250ms (<300ms threshold), still 0 refreshes.
	setFrameAge(250 * time.Millisecond)
	if _, err := ta.RunTurnWithOptions(context.Background(), "Look", TurnOptions{}); err != nil {
		t.Fatalf("RunTurnWithOptions(250ms): %v", err)
	}
	if reqCount.Load() != 0 {
		t.Fatalf("expected 0 RequestFrame calls at 250ms (<300ms threshold), got %d", reqCount.Load())
	}

	// At age 400ms (>300ms threshold) with SkipInitialFrameRefresh=false, triggers refresh.
	setFrameAge(400 * time.Millisecond)
	if _, err := ta.RunTurnWithOptions(context.Background(), "Look", TurnOptions{}); err != nil {
		t.Fatalf("RunTurnWithOptions(400ms): %v", err)
	}
	if reqCount.Load() != 1 {
		t.Fatalf("expected 1 RequestFrame call at 400ms (>300ms threshold), got %d", reqCount.Load())
	}
}

func TestPlannerMidTurnDriftCanceledOnFastStepCompletion(t *testing.T) {
	// Mock a slow Decisions API that blocks for 1200ms on mid_turn_drift unless ctx is canceled.
	var (
		driftSeen     atomic.Int32
		driftCanceled atomic.Int32
		mu            sync.Mutex
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		raw, _ := json.Marshal(body)
		low := strings.ToLower(string(raw))
		isDrift := strings.Contains(low, "wrong window") || strings.Contains(low, "on track") ||
			strings.Contains(low, "stuck")
		if isDrift {
			driftSeen.Add(1)
			select {
			case <-r.Context().Done():
				driftCanceled.Add(1)
				return
			case <-time.After(1200 * time.Millisecond):
			}
		}
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"answers":[{"probability":0.1},{"probability":0.9}]}`))
	}))
	defer srv.Close()

	dc := decisions.NewClient(decisions.Config{
		APIKey:   "test-key",
		Endpoint: srv.URL,
	})
	bridge := &fakePlannerBridge{}
	exec := actions.NewExecutor(actions.Config{
		Bridge:       bridge,
		Safety:       safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		DedupeWindow: time.Nanosecond,
	})
	mb := NewFrameMailbox()
	_, _ = mb.Update(1, 160, 100, makeTestPatternJPEG(t, 160, 100, 1))

	ta := NewPlanner(Config{
		Mailbox:         mb,
		Executor:        exec,
		DecisionsClient: dc,
	})

	var step atomic.Int32
	ta.generateStreamFn = func(ctx context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
		n := step.Add(1)
		return func(yield func(*genai.GenerateContentResponse, error) bool) {
			if n <= 2 {
				_, _ = mb.Update(int64(n+1), 160, 100, makeTestPatternJPEG(t, 160, 100, int(n+1)))
				yield(&genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role: genai.RoleModel,
							Parts: []*genai.Part{
								genai.NewPartFromFunctionCall("click", map[string]any{"x": int(100 + n*50), "y": 200}),
							},
						},
					}},
				}, nil)
				return
			}
			// Step index 2 (stepNum=3, even step==2) completes fast with text -> must cancel slow mid_turn_drift!
			yield(&genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role:  genai.RoleModel,
						Parts: []*genai.Part{genai.NewPartFromText("All done.")},
					},
				}},
			}, nil)
		}
	}

	start := time.Now()
	res, err := ta.RunTurnWithOptions(context.Background(), "Click twice and finish", TurnOptions{
		DeepReasoning: true, // disables step_done so only mid_turn_drift fires on step==2
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("RunTurnWithOptions err=%v", err)
	}
	if res.Steps != 3 {
		t.Fatalf("steps = %d, want 3", res.Steps)
	}
	if elapsed >= 900*time.Millisecond {
		t.Fatalf("fast even step stalled %s waiting on slow mid_turn_drift (want <900ms)", elapsed)
	}
	// Give the HTTP server handler a brief moment to observe context cancellation.
	deadline := time.Now().Add(200 * time.Millisecond)
	for driftSeen.Load() > 0 && driftCanceled.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if driftSeen.Load() > 0 && driftCanceled.Load() == 0 {
		t.Fatalf(
			"expected slow mid_turn_drift request to be canceled when step finished (seen=%d canceled=%d)",
			driftSeen.Load(),
			driftCanceled.Load(),
		)
	}
}

func TestPlannerCommitGateSuppressesHiccupOverlayAndTranscript(t *testing.T) {
	mb := NewFrameMailbox()
	_, _ = mb.Update(1, 320, 200, makeTestJPEG(t, 320, 200, 1))

	var overlayChanges atomic.Int32
	var transcripts atomic.Int32
	ov := overlays.NewStore()
	ta := NewPlanner(Config{
		Mailbox:  mb,
		Overlays: ov,
		OnOverlayChanged: func() {
			overlayChanges.Add(1)
		},
		OnTranscript: func(string, string, bool) {
			transcripts.Add(1)
		},
	})
	ta.recoveryBackoff = time.Millisecond
	ta.generateStreamFn = func(ctx context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
		return func(yield func(*genai.GenerateContentResponse, error) bool) {
			yield(nil, errors.New("Error 503: temporary backend hiccup"))
		}
	}

	gate := NewTurnCommitGate()
	_, _ = ta.RunTurnWithOptions(context.Background(), "Click the save button", TurnOptions{
		CommitGate: gate,
	})
	if overlayChanges.Load() != 0 {
		t.Fatalf("expected 0 overlay hiccup updates while CommitGate unapproved, got %d", overlayChanges.Load())
	}
	if transcripts.Load() != 0 {
		t.Fatalf("expected 0 transcript hiccup notices while CommitGate unapproved, got %d", transcripts.Load())
	}
	if snap := ov.Snapshot(); snap.Banner != nil {
		t.Fatalf("expected no Banner overlay while CommitGate unapproved, got %+v", snap.Banner)
	}
}

func TestPlannerSpeculativeCommitGateDoesNotCancelActiveRealTurn(t *testing.T) {
	mb := NewFrameMailbox()
	_, _ = mb.Update(1, 320, 200, makeTestJPEG(t, 320, 200, 1))

	realEntered := make(chan struct{})
	releaseReal := make(chan struct{})
	ta := NewPlanner(Config{Mailbox: mb})
	ta.generateStreamFn = func(ctx context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
		return func(yield func(*genai.GenerateContentResponse, error) bool) {
			select {
			case <-realEntered:
			default:
				close(realEntered)
			}
			select {
			case <-releaseReal:
				yield(&genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role:  genai.RoleModel,
							Parts: []*genai.Part{genai.NewPartFromText("Real turn completed.")},
						},
					}},
				}, nil)
			case <-ctx.Done():
				yield(nil, ctx.Err())
			}
		}
	}

	realResCh := make(chan TurnResult, 1)
	realErrCh := make(chan error, 1)
	go func() {
		res, err := ta.RunTurnWithOptions(context.Background(), "Real committed command", TurnOptions{})
		realResCh <- res
		realErrCh <- err
	}()
	<-realEntered

	// Speculative turn with pending CommitGate must NOT cancel the running real turn.
	specGate := NewTurnCommitGate()
	specRes, specErr := ta.RunTurnWithOptions(context.Background(), "Late speculative turn", TurnOptions{
		CommitGate: specGate,
	})
	if specErr != nil || !specRes.Cancelled {
		t.Fatalf("expected speculative turn to self-cancel cleanly, got res=%+v err=%v", specRes, specErr)
	}
	if !specGate.Rejected() || specGate.Reason() != "busy_active_turn" {
		t.Fatalf(
			"expected speculative gate rejected with busy_active_turn, got rejected=%v reason=%q",
			specGate.Rejected(),
			specGate.Reason(),
		)
	}

	close(releaseReal)
	realRes := <-realResCh
	realErr := <-realErrCh
	if realErr != nil || realRes.Cancelled || realRes.Text != "Real turn completed." {
		t.Fatalf("expected active real turn to finish unaffected, got res=%+v err=%v", realRes, realErr)
	}
}
