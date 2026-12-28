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
	"bytes"
	"context"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"iter"
	"math/bits"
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
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/safety"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/vision"
)

func makeAsyncTestPatternJPEG(t *testing.T, variant int) []byte {
	t.Helper()
	const w, h = 160, 100
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			var lum uint8
			switch variant % 4 {
			case 0:
				// Strong left-to-right gradient.
				lum = uint8((x * 255) / w)
			case 1:
				// Strong right-to-left gradient (inverted dHash bits).
				lum = uint8(((w - 1 - x) * 255) / w)
			case 2:
				// High-contrast vertical stripes.
				if (x/16)%2 == 0 {
					lum = 240
				} else {
					lum = 15
				}
			default:
				// Checkerboard blocks.
				if ((x/20)+(y/20))%2 == 0 {
					lum = 235
				} else {
					lum = 20
				}
			}
			img.SetRGBA(x, y, color.RGBA{R: lum, G: lum, B: lum, A: 0xff})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85}); err != nil {
		t.Fatalf("jpeg.Encode: %v", err)
	}
	return buf.Bytes()
}

func makeStreamYieldFunc(resp *genai.GenerateContentResponse) iter.Seq2[*genai.GenerateContentResponse, error] {
	return func(yield func(*genai.GenerateContentResponse, error) bool) {
		yield(resp, nil)
	}
}

func flattenContentsText(contents []*genai.Content) string {
	var b strings.Builder
	for _, c := range contents {
		if c == nil {
			continue
		}
		for _, p := range c.Parts {
			if p == nil {
				continue
			}
			if p.Text != "" {
				b.WriteString(p.Text)
				b.WriteByte('\n')
			}
			if p.FunctionResponse != nil {
				fmt.Fprintf(&b, "%v\n", p.FunctionResponse.Response)
			}
		}
	}
	return b.String()
}

func TestPlannerPatchActiveDirectiveCancelsAuditAndInjectsCorrection(t *testing.T) {
	t.Parallel()

	mb := NewFrameMailbox()
	frame1 := makeAsyncTestPatternJPEG(t, 0)
	frame2 := makeAsyncTestPatternJPEG(t, 1)
	if _, err := mb.Update(1, 160, 100, frame1); err != nil {
		t.Fatalf("mb.Update(1): %v", err)
	}

	bridge := &fakePlannerBridge{}
	bridge.onSend = func(cmd protocol.ActionCommand) {
		_, _ = mb.Update(2, 160, 100, frame2)
	}
	exec := actions.NewExecutor(actions.Config{
		Bridge: bridge,
		Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
	})
	runner := NewPlanner(Config{
		Mailbox:    mb,
		HostBridge: bridge,
		Executor:   exec,
	})

	auditStarted := make(chan struct{}, 1)
	auditCanceled := make(chan struct{}, 1)
	var auditCalls atomic.Int32
	runner.supervisorFn = func(ctx context.Context, mode, goal string, frameBytes []byte, contextBlock string) (string, error) {
		if mode != "audit" {
			return "OK", nil
		}
		if auditCalls.Add(1) == 1 {
			select {
			case auditStarted <- struct{}{}:
			default:
			}
			<-ctx.Done()
			select {
			case auditCanceled <- struct{}{}:
			default:
			}
			return "", ctx.Err()
		}
		return "COMPLETE", nil
	}

	var (
		mu            sync.Mutex
		step3Contents []*genai.Content
		callNum       atomic.Int32
	)
	runner.generateStreamFn = func(ctx context.Context, model string, contents []*genai.Content, cfg *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
		c := callNum.Add(1)
		switch c {
		case 1:
			return makeStreamYieldFunc(&genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{
							FunctionCall: &genai.FunctionCall{
								ID:   "c1",
								Name: "click",
								Args: map[string]any{"x": 200, "y": 200},
							},
						}},
					},
				}},
			})
		case 2:
			// Trigger pre-exit audit on DeepReasoning turn.
			return makeStreamYieldFunc(&genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role:  genai.RoleModel,
						Parts: []*genai.Part{genai.NewPartFromText("Opened bills.")},
					},
				}},
			})
		default:
			mu.Lock()
			step3Contents = cloneContentsForLane(contents)
			mu.Unlock()
			return makeStreamYieldFunc(&genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role:  genai.RoleModel,
						Parts: []*genai.Part{genai.NewPartFromText("Opened build instead.")},
					},
				}},
			})
		}
	}

	doneCh := make(chan struct{})
	var (
		res TurnResult
		err error
	)
	go func() {
		defer close(doneCh)
		res, err = runner.RunTurnWithOptions(context.Background(), "open bills", TurnOptions{
			DeepReasoning: true,
		})
	}()

	select {
	case <-auditStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for pre-exit audit to start")
	}

	patchAt := time.Now()
	if ok := runner.PatchActiveDirective("open bills", "open build"); !ok {
		t.Fatal("expected PatchActiveDirective to return true while audit is active")
	}

	select {
	case <-auditCanceled:
		if elapsed := time.Since(patchAt); elapsed > 200*time.Millisecond {
			t.Fatalf("expected audit canceled immediately by PatchActiveDirective, took %v", elapsed)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for PatchActiveDirective to cancel active audit")
	}

	select {
	case <-doneCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for turn completion after PatchActiveDirective")
	}
	if err != nil {
		t.Fatalf("RunTurnWithOptions: %v", err)
	}
	if res.Text != "Opened build instead." {
		t.Fatalf("expected final response after correction, got res=%+v", res)
	}

	mu.Lock()
	step3Text := flattenContentsText(step3Contents)
	mu.Unlock()
	wantCorrection := `[LIVE ASR CORRECTION] The user actually said "open build" (earlier transcript "open bills" was misheard). Adjust your next step immediately to follow the corrected instruction.`
	if !strings.Contains(step3Text, wantCorrection) {
		t.Fatalf("expected Step 3 prompt to contain %q, got:\n%s", wantCorrection, step3Text)
	}
}

func TestPlannerStepDoneCancelledImmediatelyOnToolDispatch(t *testing.T) {
	t.Parallel()

	stepDoneEntered := make(chan struct{}, 1)
	stepDoneCanceledCh := make(chan time.Time, 1)
	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Drain POST body so net/http starts backgroundRead and surfaces client cancellation via r.Context().Done().
		body, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(body), `"step_done"`) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"answers":{"on_track":{"noul":0.95},"wrong_window_or_stuck":{"noul":0.05}}}`))
			return
		}
		select {
		case stepDoneEntered <- struct{}{}:
		default:
		}
		select {
		case <-r.Context().Done():
			select {
			case stepDoneCanceledCh <- time.Now():
			default:
			}
			return
		case <-time.After(3 * time.Second):
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"answers":{"step_done":{"choice":"no","probabilities":{"yes":0.1,"no":0.9}}}}`))
	}))
	defer decSrv.Close()

	mb := NewFrameMailbox()
	frame1 := makeAsyncTestPatternJPEG(t, 0)
	frame2 := makeAsyncTestPatternJPEG(t, 1)
	frame3 := makeAsyncTestPatternJPEG(t, 2)
	if _, err := mb.Update(1, 160, 100, frame1); err != nil {
		t.Fatalf("mb.Update(1): %v", err)
	}

	var (
		clickNum       atomic.Int32
		toolFinishedCh = make(chan time.Time, 1)
	)
	bridge := &fakePlannerBridge{}
	bridge.onSend = func(cmd protocol.ActionCommand) {
		if cmd.Kind != protocol.ActionClick {
			return
		}
		n := clickNum.Add(1)
		if n == 1 {
			_, _ = mb.Update(2, 160, 100, frame2)
			return
		}
		// Slow Step 2 tool: step_done MUST be canceled before this finishes.
		time.Sleep(260 * time.Millisecond)
		select {
		case toolFinishedCh <- time.Now():
		default:
		}
		_, _ = mb.Update(3, 160, 100, frame3)
	}

	exec := actions.NewExecutor(actions.Config{
		Bridge: bridge,
		Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
	})
	runner := NewPlanner(Config{
		Mailbox:    mb,
		HostBridge: bridge,
		Executor:   exec,
		DecisionsClient: decisions.NewClient(decisions.Config{
			APIKey:   "test-key",
			Endpoint: decSrv.URL,
		}),
	})
	runner.skipFastCleanAuditInTest = true

	var stepCall atomic.Int32
	runner.generateStreamFn = func(ctx context.Context, model string, contents []*genai.Content, cfg *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
		c := stepCall.Add(1)
		switch c {
		case 1:
			return makeStreamYieldFunc(&genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{
							FunctionCall: &genai.FunctionCall{
								ID:   "s1",
								Name: "run_js",
								Args: map[string]any{"code": "await click(150, 150);"},
							},
						}},
					},
				}},
			})
		case 2:
			// Ensure parallel step_done HTTP request is in-flight before emitting tool call.
			select {
			case <-stepDoneEntered:
			case <-time.After(2 * time.Second):
				t.Errorf("timed out waiting for parallel step_done request to start")
			}
			return makeStreamYieldFunc(&genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{
							FunctionCall: &genai.FunctionCall{
								ID:   "s2",
								Name: "run_js",
								Args: map[string]any{"code": "await click(350, 350);"},
							},
						}},
					},
				}},
			})
		default:
			return makeStreamYieldFunc(&genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role:  genai.RoleModel,
						Parts: []*genai.Part{genai.NewPartFromText("Done.")},
					},
				}},
			})
		}
	}

	res, err := runner.RunTurnWithOptions(context.Background(), "Click first then second target", TurnOptions{})
	if err != nil {
		t.Fatalf("RunTurnWithOptions: %v", err)
	}
	if !res.CompletedNormally {
		t.Fatalf("expected CompletedNormally=true, got %+v", res)
	}

	var canceledAt, finishedAt time.Time
	select {
	case canceledAt = <-stepDoneCanceledCh:
	case <-time.After(2 * time.Second):
		t.Fatal("expected parallel step_done HTTP request to be canceled")
	}
	select {
	case finishedAt = <-toolFinishedCh:
	case <-time.After(2 * time.Second):
		t.Fatal("expected Step 2 tool execution timestamp")
	}

	lead := finishedAt.Sub(canceledAt)
	if lead < 120*time.Millisecond {
		t.Fatalf(
			"expected step_done canceled immediately on tool dispatch (well before 260ms tool finished), lead=%v",
			lead,
		)
	}
}

func TestPlannerSettleDelayWakesEarlyOnVisualChangeOrDirective(t *testing.T) {
	t.Parallel()

	frameA := makeAsyncTestPatternJPEG(t, 0)
	frameB := makeAsyncTestPatternJPEG(t, 1)
	hA, err := vision.FrameDiffHash(frameA)
	if err != nil {
		t.Fatalf("FrameDiffHash(A): %v", err)
	}
	hB, err := vision.FrameDiffHash(frameB)
	if err != nil {
		t.Fatalf("FrameDiffHash(B): %v", err)
	}
	if d := bits.OnesCount64(hA ^ hB); d < settleEarlyWakeMinHamming {
		t.Fatalf("test frames must differ by >= %d bits, got %d", settleEarlyWakeMinHamming, d)
	}

	t.Run("short_settle_wakes_early_on_visual_change_after_min_settle", func(t *testing.T) {
		t.Parallel()
		mb := NewFrameMailbox()
		if _, err := mb.Update(1, 160, 100, frameA); err != nil {
			t.Fatalf("mb.Update(1): %v", err)
		}
		runner := NewPlanner(Config{
			Mailbox:    mb,
			HostBridge: &fakePlannerBridge{},
		})

		go func() {
			time.Sleep(100 * time.Millisecond)
			_, _ = mb.Update(2, 160, 100, frameB)
		}()

		start := time.Now()
		img, _ := runner.waitAndCapturePostActionFrame(context.Background(), 1, 0, false, 260*time.Millisecond)
		elapsed := time.Since(start)
		if len(img) == 0 {
			t.Fatal("expected non-empty post-action frame")
		}
		if elapsed < 75*time.Millisecond || elapsed > 210*time.Millisecond {
			t.Fatalf("expected 260ms settle to wake early around ~100ms on visual change, elapsed=%v", elapsed)
		}
	})

	t.Run("short_settle_ignores_identical_frame_until_distinct_frame_arrives", func(t *testing.T) {
		t.Parallel()
		mb := NewFrameMailbox()
		if _, err := mb.Update(1, 160, 100, frameA); err != nil {
			t.Fatalf("mb.Update(1): %v", err)
		}
		runner := NewPlanner(Config{
			Mailbox:    mb,
			HostBridge: &fakePlannerBridge{},
		})

		go func() {
			time.Sleep(90 * time.Millisecond)
			_, _ = mb.Update(2, 160, 100, frameA) // Hamming == 0: must not wake early
			time.Sleep(80 * time.Millisecond)
			_, _ = mb.Update(3, 160, 100, frameB) // Hamming >= 4: wakes immediately
		}()

		start := time.Now()
		img, _ := runner.waitAndCapturePostActionFrame(context.Background(), 1, 0, false, 360*time.Millisecond)
		elapsed := time.Since(start)
		if len(img) == 0 {
			t.Fatal("expected non-empty post-action frame")
		}
		if elapsed < 150*time.Millisecond || elapsed > 300*time.Millisecond {
			t.Fatalf("expected identical frame ignored and wakeup on distinct frame (~170ms), elapsed=%v", elapsed)
		}
	})

	t.Run("async_submit_700ms_settle_does_not_wake_early_on_transient_spinner_flash", func(t *testing.T) {
		t.Parallel()
		mb := NewFrameMailbox()
		if _, err := mb.Update(1, 160, 100, frameA); err != nil {
			t.Fatalf("mb.Update(1): %v", err)
		}
		bridge := &fakePlannerBridge{
			onRequestFrame: func() {
				_, _ = mb.Update(3, 160, 100, frameB)
			},
		}
		runner := NewPlanner(Config{
			Mailbox:    mb,
			HostBridge: bridge,
		})

		go func() {
			time.Sleep(100 * time.Millisecond)
			_, _ = mb.Update(2, 160, 100, frameB) // 100ms loading spinner flash must NOT abort 700ms settle
		}()

		start := time.Now()
		img, _ := runner.waitAndCapturePostActionFrame(context.Background(), 1, 0, false, 700*time.Millisecond)
		elapsed := time.Since(start)
		if len(img) == 0 {
			t.Fatal("expected non-empty post-action frame")
		}
		if elapsed < 650*time.Millisecond {
			t.Fatalf("expected 700ms async-submit settle NOT to wake early on 100ms spinner flash, elapsed=%v", elapsed)
		}
	})

	t.Run("async_submit_700ms_settle_wakes_immediately_on_live_directive", func(t *testing.T) {
		t.Parallel()
		mb := NewFrameMailbox()
		if _, err := mb.Update(1, 160, 100, frameA); err != nil {
			t.Fatalf("mb.Update(1): %v", err)
		}
		runner := NewPlanner(Config{
			Mailbox:    mb,
			HostBridge: &fakePlannerBridge{},
		})
		// Simulate active append-eligible turn state.
		_, cancel := context.WithCancel(context.Background())
		defer cancel()
		runner.turnMu.Lock()
		runner.turnGen = 1
		runner.turnCancel = cancel
		runner.activeInbox = NewTurnInbox(true)
		runner.turnMu.Unlock()

		var directiveSentAt time.Time
		var sentMu sync.Mutex
		go func() {
			time.Sleep(15 * time.Millisecond)
			sentMu.Lock()
			directiveSentAt = time.Now()
			sentMu.Unlock()
			if !runner.AppendDirective("actually open settings instead") {
				t.Errorf("AppendDirective returned false")
			}
		}()

		start := time.Now()
		img, _ := runner.waitAndCapturePostActionFrame(context.Background(), 1, 0, false, 700*time.Millisecond)
		totalElapsed := time.Since(start)
		sentMu.Lock()
		wakeLat := time.Since(directiveSentAt)
		sentMu.Unlock()
		if len(img) == 0 {
			t.Fatal("expected non-empty post-action frame")
		}
		if totalElapsed > 100*time.Millisecond {
			t.Fatalf("expected 700ms settle to wake immediately on directive, total=%v", totalElapsed)
		}
		if wakeLat > 30*time.Millisecond {
			t.Fatalf("expected <30ms wakeup latency after AppendDirective, got %v", wakeLat)
		}
	})
}

func TestPlannerInternalWaitFinishesBeforeNextStep(t *testing.T) {
	t.Parallel()
	frameA := makeAsyncTestPatternJPEG(t, 0)

	t.Run("remaining_click_runs_first", func(t *testing.T) {
		t.Parallel()
		mb := NewFrameMailbox()
		if _, err := mb.Update(1, 160, 100, frameA); err != nil {
			t.Fatalf("mb.Update(1): %v", err)
		}

		var (
			mu                sync.Mutex
			secondClickAt     time.Time
			step2StartedAt    time.Time
			clickNum          int
			callCount         atomic.Int32
			sawSpeculativeTag atomic.Bool
		)
		bridge := &fakePlannerBridge{}
		bridge.onSend = func(cmd protocol.ActionCommand) {
			if cmd.Kind == protocol.ActionWait {
				if ms := argInt(cmd.Args, "ms"); ms > 0 {
					time.Sleep(time.Duration(ms) * time.Millisecond)
				}
				return
			}
			if cmd.Kind == protocol.ActionClick {
				mu.Lock()
				clickNum++
				if clickNum == 2 {
					secondClickAt = time.Now()
				}
				mu.Unlock()
			}
		}
		exec := actions.NewExecutor(actions.Config{
			Bridge: bridge,
			Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
		})
		runner := NewPlanner(Config{
			Mailbox:    mb,
			HostBridge: bridge,
			Executor:   exec,
		})
		runner.skipFastCleanAuditInTest = true

		runner.generateStreamFn = func(ctx context.Context, model string, contents []*genai.Content, cfg *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
			if strings.Contains(flattenContentsText(contents), "speculative_prefetch:true") {
				sawSpeculativeTag.Store(true)
			}
			if callCount.Add(1) == 1 {
				// Internal wait followed by a second click: MUST NOT trigger static prefetch!
				return makeStreamYieldFunc(&genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{{
						Content: &genai.Content{
							Role: genai.RoleModel,
							Parts: []*genai.Part{{
								FunctionCall: &genai.FunctionCall{
									ID:   "internal-wait-js",
									Name: "run_js",
									Args: map[string]any{
										"code": "await click(150, 200); await wait(220); await click(350, 200);",
									},
								},
							}},
						},
					}},
				})
			}
			mu.Lock()
			step2StartedAt = time.Now()
			mu.Unlock()
			return makeStreamYieldFunc(&genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role:  genai.RoleModel,
						Parts: []*genai.Part{genai.NewPartFromText("Completed both clicks.")},
					},
				}},
			})
		}

		res, err := runner.RunTurnWithOptions(
			context.Background(),
			"Click first, wait, then click second",
			TurnOptions{},
		)
		if err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		if !res.CompletedNormally || callCount.Load() != 2 {
			t.Fatalf("expected 2 LLM calls and normal completion, got calls=%d res=%+v", callCount.Load(), res)
		}
		if sawSpeculativeTag.Load() {
			t.Fatal("expected internal wait with remaining clicks NOT to launch speculative static prefetch")
		}
		mu.Lock()
		c2 := secondClickAt
		s2 := step2StartedAt
		mu.Unlock()
		if c2.IsZero() || s2.Before(c2) {
			t.Fatalf("expected Step 2 LLM call to start only AFTER second click completed (c2=%v s2=%v)", c2, s2)
		}
	})
}

func TestPlannerDirectiveGenMutationPatchRetractAndPerTurnWake(t *testing.T) {
	t.Parallel()

	runner := NewPlanner(Config{})
	_, cancel1 := context.WithCancel(context.Background())
	defer cancel1()

	// Simulate active Turn 1.
	runner.turnMu.Lock()
	runner.turnGen = 1
	runner.turnCancel = cancel1
	runner.activeInbox = NewTurnInbox(true)
	runner.turnMu.Unlock()

	// PatchActiveDirectiveIfMutated returns false before any mutation.
	if runner.PatchActiveDirectiveIfMutated("open bills", "open build") {
		t.Fatal("expected PatchActiveDirectiveIfMutated=false when activeMutatedSteps==0")
	}

	// recordActiveMutation ignores stale/wrong gen and increments only matching gen.
	runner.recordActiveMutation(99)
	if runner.HasActiveMutations() {
		t.Fatal("expected recordActiveMutation(wrongGen) to be ignored")
	}
	runner.recordActiveMutation(1)
	if !runner.HasActiveMutations() {
		t.Fatal("expected recordActiveMutation(1) to set HasActiveMutations()=true")
	}

	// PatchActiveDirectiveIfMutated succeeds atomically once mutated.
	if !runner.PatchActiveDirectiveIfMutated("open bills", "open build") {
		t.Fatal("expected PatchActiveDirectiveIfMutated=true when mutated")
	}
	dirs := runner.drainPendingDirectives(1)
	if len(dirs) != 1 || dirs[0].Kind != DirectiveCorrection || dirs[0].CleanGoalText != "open build" ||
		!strings.Contains(dirs[0].PromptText, `[LIVE ASR CORRECTION]`) ||
		!strings.Contains(dirs[0].PromptText, `"open build"`) {
		t.Fatalf("unexpected patched directives: %+v", dirs)
	}

	// AppendDirectiveWithGen returns exact gen; RetractDirectiveForGen removes queued noise.
	gen, ok := runner.AppendDirectiveWithGen("background tv chatter", false)
	if !ok || gen != 1 {
		t.Fatalf("expected AppendDirectiveWithGen=(1, true), got (%d, %v)", gen, ok)
	}
	if rm, ret := runner.RetractDirectiveForGen(2, "background tv chatter"); rm || ret {
		t.Fatalf("expected RetractDirectiveForGen(wrongGen) to return (false, false), got (%v, %v)", rm, ret)
	}
	if rm, ret := runner.RetractDirectiveForGen(1, "background tv chatter"); !rm || ret {
		t.Fatalf("expected RetractDirectiveForGen to remove queued noise (true, false), got (%v, %v)", rm, ret)
	}
	if runner.hasPendingDirectives(1) {
		t.Fatal("expected queued directive removed and pending=false")
	}

	// If directive was already drained, RetractDirectiveForGen injects structured retraction & cancels audit.
	auditCanceled := make(chan struct{}, 1)
	runner.currentInbox().SetAuditCancel(func() {
		select {
		case auditCanceled <- struct{}{}:
		default:
		}
	})
	if rm, ret := runner.RetractDirectiveForGen(1, "already consumed noise"); rm || !ret {
		t.Fatalf(
			"expected RetractDirectiveForGen on already-drained fragment to return (false, true), got (%v, %v)",
			rm,
			ret,
		)
	}
	select {
	case <-auditCanceled:
	default:
		t.Fatal("expected RetractDirectiveForGen to cancel active audit")
	}
	retractedDirs := runner.drainPendingDirectives(1)
	if len(retractedDirs) != 1 || retractedDirs[0].Kind != DirectiveRetraction ||
		retractedDirs[0].CleanGoalText != "" ||
		!strings.Contains(retractedDirs[0].PromptText, `[LIVE ASR RETRACTION]`) ||
		!strings.Contains(retractedDirs[0].PromptText, `"already consumed noise"`) {
		t.Fatalf("unexpected retraction directive: %+v", retractedDirs)
	}

	// PatchActiveDirectiveForGen guards gen and supports deep promotion.
	if runner.PatchActiveDirectiveForGen(2, "foo", "bar", true) {
		t.Fatal("expected PatchActiveDirectiveForGen(wrongGen) to return false")
	}
	if !runner.PatchActiveDirectiveForGen(1, "foo", "bar", true) {
		t.Fatal("expected PatchActiveDirectiveForGen(1, promoteDeep=true) to succeed")
	}
	if !runner.takePendingDeepPromotion(1) {
		t.Fatal("expected takePendingDeepPromotion(1)=true after PatchActiveDirectiveForGen(..., true)")
	}
	_ = runner.drainPendingDirectives(1)

	// Per-turn directiveWakeCh isolation: Turn 1's handle cannot steal Turn 2's wake token.
	wakeTurn1 := runner.directiveWakeSignalForGen(1)
	if wakeTurn1 == nil {
		t.Fatal("expected non-nil wake channel for active Turn 1")
	}
	runner.Cancel()
	if runner.HasActiveMutations() {
		t.Fatal("expected Cancel() to reset activeMutatedSteps to 0")
	}

	_, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	runner.turnMu.Lock()
	runner.turnGen = 2
	runner.turnCancel = cancel2
	runner.activeInbox = NewTurnInbox(true)
	runner.turnMu.Unlock()

	if staleCh := runner.directiveWakeSignalForGen(1); staleCh != nil {
		t.Fatal("expected directiveWakeSignalForGen(staleGen=1) to return nil after Turn 2 started")
	}
	wakeTurn2 := runner.directiveWakeSignalForGen(2)
	if _, ok := runner.AppendDirectiveWithGen("turn 2 follow-up", false); !ok {
		t.Fatal("expected AppendDirectiveWithGen on Turn 2 to succeed")
	}
	select {
	case <-wakeTurn1:
		t.Fatal("stale Turn 1 wake channel must NEVER receive Turn 2's wake signal")
	default:
	}
	select {
	case <-wakeTurn2:
	default:
		t.Fatal("expected Turn 2 wake channel to receive Turn 2's wake signal")
	}

	// cloneContentsForLane must deep-clone Parts slice so appending on one lane cannot mutate original.
	orig := []*genai.Content{{
		Role:  genai.RoleUser,
		Parts: make([]*genai.Part, 1, 4),
	}}
	orig[0].Parts[0] = genai.NewPartFromText("part-0")
	cloned := cloneContentsForLane(orig)
	cloned[0].Parts = append(cloned[0].Parts, genai.NewPartFromText("lane-extra"))
	if len(orig[0].Parts) != 1 || cap(orig[0].Parts) == len(orig[0].Parts) {
		t.Fatalf("unexpected orig slice mutation: len=%d", len(orig[0].Parts))
	}
	orig[0].Parts = append(orig[0].Parts, genai.NewPartFromText("orig-extra"))
	if cloned[0].Parts[1].Text != "lane-extra" {
		t.Fatalf("Parts backing array was aliased between orig and clone: got %q", cloned[0].Parts[1].Text)
	}
}

func TestPlannerASRCorrectionAndRetractionNeverLeakMarkersIntoGoalOrSessionContext(t *testing.T) {
	mb := NewFrameMailbox()
	_, _ = mb.Update(1, 320, 200, makeTestJPEG(t, 320, 200, 1))
	sctx := NewSessionContext()
	bridge := &fakePlannerBridge{}
	exec := actions.NewExecutor(actions.Config{
		Bridge: bridge,
		Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
	})

	var (
		debugMu           sync.Mutex
		debugEvents       []map[string]any
		step              atomic.Int32
		sawCorrLLM        atomic.Bool
		sawRetrLLM        atomic.Bool
		activeGoalAtStep3 atomic.Value
		runner            *Planner
	)
	runner = NewPlanner(Config{
		Mailbox:        mb,
		HostBridge:     bridge,
		Executor:       exec,
		SessionContext: sctx,
		OnDebugEvent: func(kind string, detail map[string]any, _ []byte, _ int64) {
			if kind == "live_voice_continuation" || kind == "live_voice_retraction" {
				debugMu.Lock()
				debugEvents = append(debugEvents, detail)
				debugMu.Unlock()
			}
		},
	})
	runner.generateFn = func(_ context.Context, _ string, contents []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
		n := step.Add(1)
		for _, c := range contents {
			for _, p := range c.Parts {
				if p == nil {
					continue
				}
				if strings.Contains(p.Text, "[LIVE ASR CORRECTION]") && strings.Contains(p.Text, `"open build logs"`) {
					sawCorrLLM.Store(true)
				}
				if strings.Contains(p.Text, "[LIVE ASR RETRACTION]") &&
					strings.Contains(p.Text, `"tv commercial noise"`) {
					sawRetrLLM.Store(true)
				}
			}
		}
		switch n {
		case 1:
			// Simulate mid-turn misheard append that gets absorbed on step 1, plus a correction on step 2.
			gen, ok := runner.AppendDirectiveWithGen("tv commercial noise", false)
			if !ok || gen == 0 {
				t.Errorf("AppendDirectiveWithGen failed")
			}
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{
							FunctionCall: &genai.FunctionCall{
								Name: "click",
								Args: map[string]any{"x": 100, "y": 100},
							},
						}},
					},
				}},
			}, nil
		case 2:
			gen := runner.currentTurnGen()
			if rm, ret := runner.RetractDirectiveForGen(gen, "tv commercial noise"); rm || !ret {
				t.Errorf(
					"expected RetractDirectiveForGen=(false, true) for already-absorbed noise, got (%v, %v)",
					rm,
					ret,
				)
			}
			if !runner.PatchActiveDirectiveForGen(gen, "open bill logs", "open build logs", false) {
				t.Errorf("expected PatchActiveDirectiveForGen to succeed")
			}
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{
							FunctionCall: &genai.FunctionCall{
								Name: "click",
								Args: map[string]any{"x": 200, "y": 200},
							},
						}},
					},
				}},
			}, nil
		default:
			activeGoalAtStep3.Store(sctx.Snapshot().ActiveGoal)
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role:  genai.RoleModel,
						Parts: []*genai.Part{genai.NewPartFromText("Done.")},
					},
				}},
			}, nil
		}
	}

	if _, err := runner.RunTurnWithOptions(context.Background(), "open bill logs", TurnOptions{}); err != nil {
		t.Fatalf("RunTurnWithOptions: %v", err)
	}
	if !sawCorrLLM.Load() {
		t.Fatal("expected LLM prompt to receive [LIVE ASR CORRECTION] marker")
	}
	if !sawRetrLLM.Load() {
		t.Fatal("expected LLM prompt to receive [LIVE ASR RETRACTION] marker")
	}

	snap := sctx.Snapshot()
	midGoal, _ := activeGoalAtStep3.Load().(string)
	if strings.Contains(midGoal, "[LIVE ASR CORRECTION]") || strings.Contains(midGoal, "[LIVE ASR RETRACTION]") {
		t.Fatalf("mid-turn ActiveGoal leaked internal ASR markers: %q", midGoal)
	}
	if strings.Contains(midGoal, "tv commercial noise") {
		t.Fatalf("mid-turn ActiveGoal retained retracted noise words: %q", midGoal)
	}
	if !strings.Contains(midGoal, "open build logs") {
		t.Fatalf("expected mid-turn ActiveGoal to contain clean corrected text, got %q", midGoal)
	}
	if strings.Contains(snap.ActiveGoal, "[LIVE ASR") || strings.Contains(snap.ActiveGoal, "tv commercial noise") {
		t.Fatalf("post-turn ActiveGoal leaked markers/noise: %q", snap.ActiveGoal)
	}
	var sawCleanCorrectionTurn bool
	for _, tr := range snap.Turns {
		if strings.Contains(tr.Text, "[LIVE ASR CORRECTION]") || strings.Contains(tr.Text, "[LIVE ASR RETRACTION]") {
			t.Fatalf("SessionContext turn leaked internal ASR marker: %+v", tr)
		}
		if tr.Role == "user" && tr.Text == "open build logs" {
			sawCleanCorrectionTurn = true
		}
	}
	if !sawCleanCorrectionTurn {
		t.Fatalf("expected clean corrected text in SessionContext turns, got %+v", snap.Turns)
	}
	debugMu.Lock()
	for _, ev := range debugEvents {
		if txt, _ := ev["text"].(string); strings.Contains(txt, "[LIVE ASR") {
			debugMu.Unlock()
			t.Fatalf("debug event leaked internal ASR marker in text: %+v", ev)
		}
		if cg, _ := ev["cumulative_goal"].(string); strings.Contains(cg, "[LIVE ASR") {
			debugMu.Unlock()
			t.Fatalf("debug event leaked internal ASR marker in cumulative_goal: %+v", ev)
		}
	}
	debugMu.Unlock()
}

// TestPlannerRunJSActsConcurrentlyUnderContinuousMonologue is the shift-left
// regression test for continuous speech starvation: when the user keeps adding
// clauses while the Planner is generating or executing run_js, additive
// continuations must NEVER cancel an already-maturing (>450ms) LLM call or
// abort run_js before it executes its actions. Every step must make concurrent
// OS progress and absorb the queued clauses on the next step, while explicit
// ASR retractions still interrupt run_js immediately.
func TestPlannerRunJSActsConcurrentlyUnderContinuousMonologue(t *testing.T) {
	mb := NewFrameMailbox()
	_, _ = mb.Update(1, 320, 200, makeTestJPEG(t, 320, 200, 1))
	sctx := NewSessionContext()
	var frameCounter atomic.Int64
	frameCounter.Store(1)
	var clickCount atomic.Int32
	bridge := &fakePlannerBridge{
		onSend: func(cmd protocol.ActionCommand) {
			if cmd.Kind == protocol.ActionClick {
				clickCount.Add(1)
				fid := frameCounter.Add(1)
				_, _ = mb.Update(fid, 320, 200, makeTestJPEG(t, 320, 200, int(fid*17)))
			}
		},
	}
	exec := actions.NewExecutor(actions.Config{
		Bridge: bridge,
		Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
	})

	var (
		step         atomic.Int32
		sawClause1   atomic.Bool
		sawClause2   atomic.Bool
		sawClause3   atomic.Bool
		lateCanceled atomic.Bool
		runner       *Planner
	)
	runner = NewPlanner(Config{
		Mailbox:        mb,
		HostBridge:     bridge,
		Executor:       exec,
		SessionContext: sctx,
	})
	t.Cleanup(func() {
		if c := runner.jsCanvas; c != nil {
			_ = c.Close()
		}
	})

	inbox := NewTurnInbox(true)
	runner.generateFn = func(ctx context.Context, _ string, contents []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
		n := step.Add(1)
		for _, c := range contents {
			for _, p := range c.Parts {
				if p == nil {
					continue
				}
				if strings.Contains(p.Text, "add branch for API Gateway") {
					sawClause1.Store(true)
				}
				if strings.Contains(p.Text, "add worker pool details") {
					sawClause2.Store(true)
				}
				if strings.Contains(p.Text, "like okay go") {
					sawClause3.Store(true)
				}
			}
		}
		switch n {
		case 1:
			// Simulate a maturing (>450ms) LLM call during which an additive
			// continuation arrives with SkipPreTTFTCancel=false: must NOT cancel
			// this maturing step, and run_js must execute immediately afterwards.
			time.Sleep(500 * time.Millisecond)
			if _, ok := inbox.Append(
				"add branch for API Gateway",
				AppendDirectiveOptions{SkipPreTTFTCancel: false},
			); !ok {
				t.Errorf("step 1 inbox.Append failed")
			}
			if ctx.Err() != nil {
				lateCanceled.Store(true)
				return nil, ctx.Err()
			}
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{
							FunctionCall: &genai.FunctionCall{
								Name: "run_js",
								Args: map[string]any{"code": `await click(80, 80);`},
							},
						}},
					},
				}},
			}, nil
		case 2:
			// Queue another additive continuation right before run_js starts.
			if _, ok := inbox.Append("add worker pool details", AppendDirectiveOptions{SkipPreTTFTCancel: true}); !ok {
				t.Errorf("step 2 inbox.Append failed")
			}
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{
							FunctionCall: &genai.FunctionCall{
								Name: "run_js",
								Args: map[string]any{"code": `await click(160, 100);`},
							},
						}},
					},
				}},
			}, nil
		case 3:
			if _, ok := inbox.Append("like okay go", AppendDirectiveOptions{SkipPreTTFTCancel: true}); !ok {
				t.Errorf("step 3 inbox.Append failed")
			}
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{
							FunctionCall: &genai.FunctionCall{
								Name: "run_js",
								Args: map[string]any{"code": `await click(240, 120);`},
							},
						}},
					},
				}},
			}, nil
		default:
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role:  genai.RoleModel,
						Parts: []*genai.Part{genai.NewPartFromText("Mind map drawn.")},
					},
				}},
			}, nil
		}
	}

	res, err := runner.RunTurnWithOptions(context.Background(), "draw a mind map of Cloud Platform", TurnOptions{
		Inbox: inbox,
	})
	if err != nil {
		t.Fatalf("RunTurnWithOptions: %v", err)
	}
	if lateCanceled.Load() {
		t.Fatal("maturing (>450ms) LLM call was canceled by additive continuation")
	}
	if got := clickCount.Load(); got != 3 {
		t.Fatalf(
			"expected all 3 run_js steps to execute concurrently despite continuous speech, got %d clicks (res=%+v)",
			got,
			res,
		)
	}
	if !sawClause1.Load() || !sawClause2.Load() || !sawClause3.Load() {
		t.Fatalf("expected all 3 spoken continuations absorbed across steps (c1=%v c2=%v c3=%v)",
			sawClause1.Load(), sawClause2.Load(), sawClause3.Load())
	}

	// Verify DirectiveRetraction STILL sets HasPendingRetraction()==true so
	// phantom noise can abort run_js immediately.
	retrInbox := NewTurnInbox(true)
	retrInbox.Append("phantom noise", AppendDirectiveOptions{})
	_ = retrInbox.Drain()
	if _, retracted := retrInbox.RetractText("phantom noise"); !retracted {
		t.Fatal("expected RetractText to queue DirectiveRetraction")
	}
	if !retrInbox.HasPendingRetraction() {
		t.Fatal("expected HasPendingRetraction()==true after RetractText")
	}
}

func TestIsMalformedInterimTranscript(t *testing.T) {
	t.Parallel()
	malformed := []string{
		`*   *Constraint 1: "I want to be able to see the user's face."* -> The user's face must be visible.`,
		"*   *Step 1: Identify the core concept.* The user wants a mind map.\n    *   *Step 2: ...",
		`*   **The "Big Three" (The Big Three):**`,
		`*   $N^2 = 1,000,000$.`,
		`Let $DP$ be the length of the longest divisible subsequence: $DP = 1 + \max(\{DP \mid j < i\})$.`,
		`## Plan for step 1`,
		`- Bullet point thought`,
		`*Wait a second*`,
		`Compute \frac{n}{2} here`,
	}
	for _, s := range malformed {
		if !IsMalformedInterimTranscript(s) {
			t.Fatalf("expected IsMalformedInterimTranscript(%q) == true", s)
		}
	}
	valid := []string{
		"Hi there, can you open Excalidraw for me?",
		"I want to do a mind map of our Cloud Platform.",
		"Add regions connected to the cluster, like Seattle and Austin.",
		"Hey buddy, good boy.",
		"Pay $50 for the ticket.",
		"Change the price from $10 to $20.",
	}
	for _, s := range valid {
		if IsMalformedInterimTranscript(s) {
			t.Fatalf("expected IsMalformedInterimTranscript(%q) == false", s)
		}
	}
}

func TestFlashLitePureSayHonestyGate(t *testing.T) {
	t.Parallel()
	// Action prompt (even phrased as a "?" question!) where Flash-Lite emits
	// pure-say() run_js (0 OS actions) MUST require outcome verification and
	// escalate to gemini-helium when verify misses.
	actionIn := stepExitInput{
		Goal:                  "Can you draw an architecture diagram for me?",
		FlashLiteMiddleActive: true,
		StepModel:             FlashLiteMiddleModel,
		UsedRunJS:             true,
		AllOK:                 true,
		StepMutateCalls:       0,
		StepTools:             []string{"run_js"},
		StepDeclaredDone:      true,
		StepSpokeReply:        true,
		Verify: stepVerifyOutcome{
			Status:       stepVerifyEvaluated,
			AchievedProb: 0.15,
			MissedProb:   0.82,
		},
	}
	dec := decideStepExit(actionIn)
	if !dec.NeedsOutcomeVerify || dec.CanEarlyExit || !dec.EscalateComplex {
		t.Fatalf("expected Flash-Lite pure-say() on action '?' prompt to require verify & escalate, got %+v", dec)
	}

	// When no DecisionsClient is configured (stepVerifyNoClient), pure-say() exits cleanly.
	noClientIn := actionIn
	noClientIn.Goal = "Say hello"
	noClientIn.Verify = stepVerifyOutcome{Status: stepVerifyNoClient}
	ncDec := decideStepExit(noClientIn)
	if !ncDec.CanEarlyExit || ncDec.EscalateComplex {
		t.Fatalf("expected pure-say() with no DecisionsClient to exit cleanly, got %+v", ncDec)
	}
}

func TestExtractScreenVocabularyPrivacyAndDistinctTokens(t *testing.T) {
	t.Parallel()
	// Denylisted / SecureInput / ScreenLocked must suppress all screen-derived STT vocabulary.
	if got := ExtractScreenVocabulary(SessionContextSnapshot{
		ActiveApp:    "Google Chrome",
		ActiveWindow: "Secret Vault",
		Denylisted:   true,
	}); len(got) != 0 {
		t.Fatalf("expected nil vocab when Denylisted=true, got %v", got)
	}

	// Distinct proper nouns / URL hosts are retained; everyday lowercase AX roles are excluded.
	vocab := ExtractScreenVocabulary(SessionContextSnapshot{
		ActiveApp:         "Antigravity",
		URLHost:           "docs.example.org",
		ActiveWindow:      "CloudPlatform — Overview",
		AXControlsSummary: "[1] button: Submit; [2] textbox: open close click",
	})
	joined := strings.Join(vocab, " ")
	for _, want := range []string{"Antigravity", "docs", "example", "CloudPlatform", "Submit"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("expected %q in screen vocab, got %v", want, vocab)
		}
	}
	for _, unwanted := range []string{"button", "textbox", "open", "close", "click"} {
		for _, tok := range vocab {
			if strings.EqualFold(tok, unwanted) {
				t.Fatalf("everyday lowercase word %q should not pollute custom_vocabulary: %v", unwanted, vocab)
			}
		}
	}

	merged := MergeCustomVocabulary(
		[]string{"Antigravity", "Google Chrome"},
		[]string{"antigravity", "CloudPlatform"},
		10,
	)
	if len(merged) != 3 || merged[0] != "Antigravity" || merged[1] != "Google Chrome" || merged[2] != "CloudPlatform" {
		t.Fatalf("unexpected MergeCustomVocabulary output: %v", merged)
	}

	// URL query tokens containing ?, =, or & must never enter STT CustomVocabulary.
	queryVocab := ExtractScreenVocabulary(SessionContextSnapshot{
		ActiveApp:         "Chrome",
		URLHost:           "example.org/reset?token=Secret99.Payload&state=Xyz123",
		ActiveWindow:      "Need Help? — auth?code=AbcDef&k=v",
		AXControlsSummary: `[#1 link "reset?token=LeakVal" (10,10)] [#2 button "Q&A" (20,20)]`,
	})
	for _, tok := range queryVocab {
		if strings.ContainsAny(tok, "?=&") ||
			strings.Contains(tok, "Secret99") ||
			strings.Contains(tok, "Payload") ||
			strings.Contains(tok, "Xyz123") ||
			strings.Contains(tok, "AbcDef") ||
			strings.Contains(tok, "LeakVal") {
			t.Fatalf("URL query token leaked into ExtractScreenVocabulary: %q (all=%v)", tok, queryVocab)
		}
	}
	if !strings.Contains(strings.Join(queryVocab, " "), "Help") {
		t.Fatalf("expected trailing-question-mark word 'Help' preserved, got %v", queryVocab)
	}
}

func TestResolveSTTLanguageCodes(t *testing.T) {
	t.Setenv("ADK_COMPUTER_USE_STT_LANGUAGES", "")
	if got := ResolveSTTLanguageCodes(); len(got) != 2 || got[0] != "en-US" || got[1] != "en-GB" {
		t.Fatalf("default ResolveSTTLanguageCodes = %v, want [en-US en-GB]", got)
	}
	t.Setenv("ADK_COMPUTER_USE_STT_LANGUAGES", "auto")
	if got := ResolveSTTLanguageCodes(); got != nil {
		t.Fatalf("auto ResolveSTTLanguageCodes = %v, want nil", got)
	}
	t.Setenv("ADK_COMPUTER_USE_STT_LANGUAGES", "en-US, es-ES, en-us")
	got := ResolveSTTLanguageCodes()
	if len(got) != 2 || got[0] != "en-US" || got[1] != "es-ES" {
		t.Fatalf("multi ResolveSTTLanguageCodes = %v, want [en-US es-ES]", got)
	}
}
