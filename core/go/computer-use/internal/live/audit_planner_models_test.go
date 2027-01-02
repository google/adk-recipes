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
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/genai"
)

func TestAuditPlannerModelsS25HedgeGraceAndKeepPrimary(t *testing.T) {
	t.Parallel()

	makeTextResp := func(txt string) *genai.GenerateContentResponse {
		return &genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{{
				Content: &genai.Content{
					Role:  genai.RoleModel,
					Parts: []*genai.Part{genai.NewPartFromText(txt)},
				},
			}},
		}
	}

	t.Run("same_tier_hedge_does_not_cancel_primary_after_grace", func(t *testing.T) {
		t.Parallel()
		r := NewPlanner(Config{})
		r.ttftTimeout = 80 * time.Millisecond
		// Keep wave3 out of the way so we specifically test hedgeC + graceTimer.
		// hedgeGraceForDelay(80ms) = 80ms; primary finishes at 260ms (> 80+80=160ms).
		var (
			primaryCalls    atomic.Int32
			primaryCanceled atomic.Bool
			hedgeCalls      atomic.Int32
		)
		r.generateStreamLaneFn = func(ctx context.Context, lane int, model string, _ []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
			callNum := primaryCalls.Add(1)
			isPrimaryCall := callNum == 1
			if !isPrimaryCall {
				hedgeCalls.Add(1)
			}
			return func(yield func(*genai.GenerateContentResponse, error) bool) {
				delay := 240 * time.Millisecond
				if !isPrimaryCall {
					delay = 2 * time.Second
				}
				timer := time.NewTimer(delay)
				defer timer.Stop()
				select {
				case <-timer.C:
					yield(makeTextResp("primary-ok"), nil)
				case <-ctx.Done():
					if isPrimaryCall {
						primaryCanceled.Store(true)
					}
					yield(nil, ctx.Err())
				}
			}
		}

		contents := []*genai.Content{{Role: genai.RoleUser, Parts: []*genai.Part{genai.NewPartFromText("test")}}}
		res, err := r.streamModelWithFallback(
			context.Background(),
			DefaultComplexModel,
			contents,
			&genai.GenerateContentConfig{},
			3*time.Second,
			time.Now().Add(5*time.Second),
			true,
			false,
			false,
			false,
			false,
			1,
			plannerDualFireOpts{PreferSameTierHedge: true},
			nil,
			func() bool { return true },
			nil,
		)
		if err != nil {
			t.Fatalf("streamModelWithFallback failed: %v", err)
		}
		if hedgeCalls.Load() == 0 {
			t.Fatal("expected same-tier hedge lane to be launched")
		}
		if primaryCanceled.Load() {
			t.Fatal("expected primary lane NOT to be canceled by graceTimer on same-tier hedge")
		}
		if res.Model != DefaultComplexModel || len(res.Parts) == 0 || res.Parts[0].Text != "primary-ok" {
			t.Fatalf("expected primary complex lane to win, got model=%q parts=%+v", res.Model, res.Parts)
		}
	})

	t.Run("same_model_latency_hedge_on_non_deep_complex_sets_keep_primary", func(t *testing.T) {
		t.Parallel()
		r := NewPlanner(Config{})
		r.ttftTimeout = 60 * time.Millisecond
		var calls atomic.Int32
		r.generateStreamLaneFn = func(ctx context.Context, _ int, model string, _ []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
			return func(yield func(*genai.GenerateContentResponse, error) bool) {
				if calls.Add(1) == 1 {
					<-ctx.Done()
					yield(nil, ctx.Err())
					return
				}
				// Alternate-lane same-model Helium hedge responds quickly on latency.
				timer := time.NewTimer(20 * time.Millisecond)
				defer timer.Stop()
				select {
				case <-timer.C:
					yield(makeTextResp("hedge-ok"), nil)
				case <-ctx.Done():
					yield(nil, ctx.Err())
				}
			}
		}

		contents := []*genai.Content{{Role: genai.RoleUser, Parts: []*genai.Part{genai.NewPartFromText("test")}}}
		res, err := r.streamModelWithFallback(
			context.Background(),
			DefaultComplexModel,
			contents,
			&genai.GenerateContentConfig{},
			3*time.Second,
			time.Now().Add(5*time.Second),
			false, // non-deep turn!
			false,
			false,
			false,
			false,
			1,
			plannerDualFireOpts{},
			nil,
			func() bool { return true },
			nil,
		)
		if err != nil {
			t.Fatalf("streamModelWithFallback failed: %v", err)
		}
		if res.Model != DefaultComplexModel || !res.FailedOver {
			t.Fatalf("expected same-model Helium hedge win, got model=%q failedOver=%v", res.Model, res.FailedOver)
		}
		if !res.KeepPrimaryModel {
			t.Fatal("expected KeepPrimaryModel=true when same-model Helium hedge won on a non-deep turn")
		}
	})

	t.Run("primary_hard_error_same_model_failover_sets_keep_primary", func(t *testing.T) {
		t.Parallel()
		r := NewPlanner(Config{})
		r.ttftTimeout = 60 * time.Millisecond
		var calls atomic.Int32
		r.generateStreamLaneFn = func(ctx context.Context, _ int, model string, _ []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
			return func(yield func(*genai.GenerateContentResponse, error) bool) {
				if calls.Add(1) == 1 {
					yield(nil, errors.New("503 service unavailable"))
					return
				}
				yield(makeTextResp("fallback-ok"), nil)
			}
		}

		contents := []*genai.Content{{Role: genai.RoleUser, Parts: []*genai.Part{genai.NewPartFromText("test")}}}
		res, err := r.streamModelWithFallback(
			context.Background(),
			DefaultComplexModel,
			contents,
			&genai.GenerateContentConfig{},
			3*time.Second,
			time.Now().Add(5*time.Second),
			false,
			false,
			false,
			false,
			false,
			1,
			plannerDualFireOpts{},
			nil,
			func() bool { return true },
			nil,
		)
		if err != nil {
			t.Fatalf("streamModelWithFallback failed: %v", err)
		}
		if res.Model != DefaultComplexModel || !res.FailedOver || !res.KeepPrimaryModel {
			t.Fatalf("expected same-model alternate-lane failover with KeepPrimaryModel=true, got %+v", res)
		}
	})

	t.Run("deep_thinking_complex_without_hedge_does_not_cancel_primary", func(t *testing.T) {
		t.Parallel()
		r := NewPlanner(Config{})
		r.ttftTimeout = 60 * time.Millisecond
		var primaryCanceled atomic.Bool
		r.generateStreamLaneFn = func(ctx context.Context, _ int, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
			return func(yield func(*genai.GenerateContentResponse, error) bool) {
				timer := time.NewTimer(200 * time.Millisecond)
				defer timer.Stop()
				select {
				case <-timer.C:
					yield(makeTextResp("deep-ok"), nil)
				case <-ctx.Done():
					primaryCanceled.Store(true)
					yield(nil, ctx.Err())
				}
			}
		}

		contents := []*genai.Content{{Role: genai.RoleUser, Parts: []*genai.Part{genai.NewPartFromText("test")}}}
		cfg := &genai.GenerateContentConfig{
			ThinkingConfig: &genai.ThinkingConfig{ThinkingLevel: genai.ThinkingLevelHigh},
		}
		res, err := r.streamModelWithFallback(
			context.Background(),
			DefaultComplexModel,
			contents,
			cfg,
			3*time.Second,
			time.Now().Add(5*time.Second),
			true,
			false,
			false,
			false,
			false,
			0,
			plannerDualFireOpts{},
			nil,
			func() bool { return true },
			nil,
		)
		if err != nil {
			t.Fatalf("streamModelWithFallback failed: %v", err)
		}
		if primaryCanceled.Load() {
			t.Fatal("expected deep-thinking complex primary NOT to be canceled when no cross-model hedge launched")
		}
		if len(res.Parts) == 0 || res.Parts[0].Text != "deep-ok" {
			t.Fatalf("expected primary deep response, got %+v", res.Parts)
		}
	})
}

func TestAuditPlannerModelsS26DisplayTimeSettle(t *testing.T) {
	t.Parallel()

	fOld := makeTestPatternJPEG(t, 160, 100, 11)
	fNew := makeTestPatternJPEG(t, 160, 100, 99)

	t.Run("display_time_honors_260ms_settle_and_wakes_on_real_paint", func(t *testing.T) {
		t.Parallel()
		mb := NewFrameMailbox()
		if _, err := mb.UpdateWithMeta(1, 160, 100, fOld, FrameUpdateMeta{DisplayTimeMs: 10_000}); err != nil {
			t.Fatalf("UpdateWithMeta(1): %v", err)
		}
		runner := NewPlanner(Config{
			Mailbox:    mb,
			HostBridge: &fakePlannerBridge{},
		})

		go func() {
			// Early pre-paint frame at +35ms showing the OLD app (identical pixels).
			time.Sleep(35 * time.Millisecond)
			_, _ = mb.UpdateWithMeta(2, 160, 100, fOld, FrameUpdateMeta{DisplayTimeMs: 10_035})
			// Actual app paint lands at +170ms (visually distinct).
			time.Sleep(135 * time.Millisecond)
			_, _ = mb.UpdateWithMeta(3, 160, 100, fNew, FrameUpdateMeta{DisplayTimeMs: 10_170})
		}()

		start := time.Now()
		img, _ := runner.waitAndCapturePostActionFrame(context.Background(), 1, 10_000, false, 260*time.Millisecond)
		elapsed := time.Since(start)

		if len(img) == 0 {
			t.Fatal("expected post-action JPEG bytes")
		}
		if latest := mb.Latest(); latest.FrameID != 3 {
			t.Fatalf(
				"expected settle to wait for new app frame 3 instead of early pre-paint frame 2, got frameID=%d elapsed=%v",
				latest.FrameID,
				elapsed,
			)
		}
		if elapsed < 145*time.Millisecond || elapsed > 250*time.Millisecond {
			t.Fatalf("expected event-driven settle wakeup on real paint (~170ms), elapsed=%v", elapsed)
		}
	})

	t.Run("display_time_settle_timeout_requests_fresh_post_settle_frame", func(t *testing.T) {
		t.Parallel()
		mb := NewFrameMailbox()
		if _, err := mb.UpdateWithMeta(1, 160, 100, fOld, FrameUpdateMeta{DisplayTimeMs: 20_000}); err != nil {
			t.Fatalf("UpdateWithMeta(1): %v", err)
		}
		var reqCalls atomic.Int32
		bridge := &fakePlannerBridge{
			onRequestFrame: func() {
				reqCalls.Add(1)
				_, _ = mb.UpdateWithMeta(3, 160, 100, fNew, FrameUpdateMeta{DisplayTimeMs: 20_220})
			},
		}
		runner := NewPlanner(Config{
			Mailbox:    mb,
			HostBridge: bridge,
		})

		go func() {
			// Pre-paint frame arrives at +30ms with unchanged pixels.
			time.Sleep(30 * time.Millisecond)
			_, _ = mb.UpdateWithMeta(2, 160, 100, fOld, FrameUpdateMeta{DisplayTimeMs: 20_030})
		}()

		start := time.Now()
		img, _ := runner.waitAndCapturePostActionFrame(context.Background(), 1, 20_000, false, 180*time.Millisecond)
		elapsed := time.Since(start)

		if len(img) == 0 {
			t.Fatal("expected post-action JPEG bytes")
		}
		if reqCalls.Load() == 0 {
			t.Fatal("expected RequestFrame after settle timeout instead of accepting pre-paint frame 2")
		}
		if latest := mb.Latest(); latest.FrameID != 3 {
			t.Fatalf("expected post-settle frame 3, got frameID=%d", latest.FrameID)
		}
		if elapsed < 160*time.Millisecond {
			t.Fatalf("expected settle delay to be honored before post-settle capture, elapsed=%v", elapsed)
		}
	})

	t.Run("display_time_zero_settle_stays_immediate", func(t *testing.T) {
		t.Parallel()
		mb := NewFrameMailbox()
		if _, err := mb.UpdateWithMeta(1, 160, 100, fOld, FrameUpdateMeta{DisplayTimeMs: 30_000}); err != nil {
			t.Fatalf("UpdateWithMeta(1): %v", err)
		}
		runner := NewPlanner(Config{
			Mailbox:    mb,
			HostBridge: &fakePlannerBridge{},
		})

		go func() {
			time.Sleep(15 * time.Millisecond)
			_, _ = mb.UpdateWithMeta(2, 160, 100, fNew, FrameUpdateMeta{DisplayTimeMs: 30_015})
		}()

		start := time.Now()
		img, _ := runner.waitAndCapturePostActionFrame(context.Background(), 1, 30_000, false, 0)
		elapsed := time.Since(start)

		if len(img) == 0 {
			t.Fatal("expected post-action JPEG bytes")
		}
		if elapsed >= 100*time.Millisecond {
			t.Fatalf("expected 0ms settle on dynamic/OSWorld path to remain immediate, elapsed=%v", elapsed)
		}
	})
}

func TestAuditPlannerModelsS29Step10ThinkingPinned(t *testing.T) {
	// Pinned per turn (no step >= 10 switch to LOW so KV prefix cache stays intact).
	if got := thinkingLevelForPlannerStep(
		DefaultFastModel,
		true,
		false,
		false,
		false,
		10,
	); got != genai.ThinkingLevelMinimal {
		t.Fatalf("default step 10 deep fast-tier = %v, want MINIMAL (pinned)", got)
	}
	if got := thinkingLevelForPlannerStep(
		DefaultComplexModel,
		true,
		false,
		false,
		false,
		12,
	); got != genai.ThinkingLevelMinimal {
		t.Fatalf("default step 12 deep complex-tier = %v, want MINIMAL (pinned)", got)
	}
}

func TestAuditPlannerModelsS211AndS48(t *testing.T) {
	t.Parallel()

	// S2-11 Part A: static-turn history window matches long-horizon window with 23->15 image hysteresis.
	if plannerKeepRecentStepPairs != 23 || plannerCompactTargetPairs != 15 || plannerMaxRetainedFrames != 23 ||
		plannerFramePruneTarget != 15 {
		t.Fatalf(
			"unexpected static-turn history constants: keep=%d target=%d frames=%d pruneTarget=%d, want 23/15/23/15",
			plannerKeepRecentStepPairs,
			plannerCompactTargetPairs,
			plannerMaxRetainedFrames,
			plannerFramePruneTarget,
		)
	}

	// S4-8 Seam: TurnResult.StillWatching serializes cleanly.
	raw, err := json.Marshal(TurnResult{StillWatching: true, CompletedNormally: true})
	if err != nil {
		t.Fatalf("json.Marshal(TurnResult): %v", err)
	}
	var decoded TurnResult
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("json.Unmarshal(TurnResult): %v", err)
	}
	if !decoded.StillWatching {
		t.Fatalf("expected StillWatching=true after JSON round-trip, raw=%s", string(raw))
	}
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
