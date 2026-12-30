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
	"iter"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/genai"

	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
)

func TestNeonRescueDeadlineGateAnd15sReserve(t *testing.T) {
	t.Setenv("ADK_COMPUTER_USE_ESCALATION_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_PLANNER_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_COMPLEX_MODEL", "")

	t.Run("30s_gate_in_escalate_and_pre_step", func(t *testing.T) {
		r := NewPlanner(Config{})
		t.Cleanup(r.CloseJSCanvas)

		eShort := newRescueTestEngine(t, r, time.Now().Add(25*time.Second), TurnOptions{})
		if eShort.escalateHard("audit_veto_2") || eShort.hardEscalated {
			t.Fatal("escalateHard must refuse under 30s remaining")
		}

		eEnough := newRescueTestEngine(t, r, time.Now().Add(35*time.Second), TurnOptions{})
		if !eEnough.escalateHard("audit_veto_2") {
			t.Fatal("escalateHard must succeed at >= 30s remaining")
		}
		eEnough.turnDeadline = time.Now().Add(25 * time.Second)
		eEnough.applyPreStepEscalations(1)
		if eEnough.hardEscalated || eEnough.modelName != DefaultComplexModel {
			t.Fatalf("applyPreStepEscalations must revert under 30s: hard=%v model=%q", eEnough.hardEscalated, eEnough.modelName)
		}
	})

	t.Run("caps_neon_step_timeout_leaving_15s_reserve_and_falls_back_to_helium", func(t *testing.T) {
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, 160, 100, makeTestJPEG(t, 160, 100, 1))
		r := NewPlanner(Config{Mailbox: mb})
		t.Cleanup(r.CloseJSCanvas)
		r.skipFastCleanAuditInTest = true
		r.skipSettleDelayInTest = true
		r.recoveryBackoff = time.Millisecond

		// A 429 backoff longer than the 1s assertion slack must not eat into the reserve.
		r.rateLimit429SleepFn = func(context.Context, time.Duration) error {
			time.Sleep(1200 * time.Millisecond)
			return nil
		}

		deadline := time.Now().Add(35 * time.Second)
		e := newRescueTestEngine(t, r, deadline, TurnOptions{DeepReasoning: true, DisablePointOnlyAutoDetect: true})
		if !e.escalateHard("audit_veto_2") {
			t.Fatal("expected escalateHard to succeed with 35s remaining")
		}

		var (
			mu          sync.Mutex
			models      []string
			neonReserve time.Duration
		)
		r.generateStreamFn = func(ctx context.Context, model string, _ []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
			mu.Lock()
			models = append(models, model)
			firstCall := len(models) == 1
			if model == DefaultRescueModel {
				if dl, ok := ctx.Deadline(); ok {
					neonReserve = deadline.Sub(dl)
				}
			}
			mu.Unlock()
			return func(yield func(*genai.GenerateContentResponse, error) bool) {
				if firstCall {
					yield(nil, genai.APIError{Code: 429, Message: "rate limited"})
					return
				}
				if model == DefaultRescueModel {
					yield(nil, context.DeadlineExceeded)
					return
				}
				yield(textResp("Completed on Helium."), nil)
			}
		}

		out := e.runStep(1)
		mu.Lock()
		gotModels := append([]string(nil), models...)
		gotReserve := neonReserve
		mu.Unlock()
		if gotReserve < plannerHardEscalationFallbackReserve-time.Second {
			t.Fatalf("Neon step deadline must leave >= 15s Helium reserve, got %v", gotReserve)
		}
		if !slices.Equal(gotModels, []string{DefaultRescueModel, DefaultRescueModel, DefaultComplexModel}) || out.err != nil {
			t.Fatalf("expected [neon, neon, helium] clean fallback, got models=%v action=%v err=%v", gotModels, out.action, out.err)
		}
		if e.hardEscalated || !e.hardEscalationDisabled || e.modelName != DefaultComplexModel {
			t.Fatalf("expected permanent revert to Helium, got hard=%v disabled=%v model=%q",
				e.hardEscalated, e.hardEscalationDisabled, e.modelName)
		}
	})
}

func TestNeonRescueBlockedByDynamicPointOnlyQuestionOnlyAndExplicitOverride(t *testing.T) {
	t.Setenv("ADK_COMPUTER_USE_ESCALATION_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_PLANNER_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_COMPLEX_MODEL", "")

	t.Run("blocks_dynamic_point_only_and_question_only", func(t *testing.T) {
		r := NewPlanner(Config{})
		t.Cleanup(r.CloseJSCanvas)

		for _, tc := range []struct {
			name string
			mut  func(*TurnEngine)
		}{
			{"dynamic_screen", func(e *TurnEngine) { e.isDynamicScreen = true }},
			{"point_only", func(e *TurnEngine) { e.pointOnly = true }},
			{"question_only", func(e *TurnEngine) { e.opts.QuestionOnly = true }},
		} {
			e := newRescueTestEngine(t, r, time.Now().Add(2*time.Minute), TurnOptions{})
			tc.mut(e)
			if e.escalateHard("audit_veto_2") || e.hardEscalated || e.modelName != DefaultComplexModel {
				t.Fatalf("%s must block rescue: hard=%v model=%q", tc.name, e.hardEscalated, e.modelName)
			}
		}
	})

	t.Run("reverts_on_next_step_after_both_dynamic_latches", func(t *testing.T) {
		newDynamicSetup := func(t *testing.T) *TurnEngine {
			mb := NewFrameMailbox()
			_, _ = mb.Update(1, 160, 100, makeTestPatternJPEG(t, 160, 100, 1))
			mb.lastAutoMotionNs.Store(time.Now().UnixNano())
			mb.autoMotionCount.Store(4)
			r := NewPlanner(Config{Mailbox: mb, HostBridge: &fakePlannerBridge{}})
			t.Cleanup(r.CloseJSCanvas)
			e := newRescueTestEngine(t, r, time.Now().Add(2*time.Minute), TurnOptions{DisablePointOnlyAutoDetect: true})
			if !e.escalateHard("audit_veto_2") {
				t.Fatal("expected initial rescue to succeed before dynamic latch")
			}
			return e
		}

		// Latch #1: tool-step latchDynamicScreenIfDetected -> next step reverts via applyPreStepEscalations.
		e1 := newDynamicSetup(t)
		e1.latchDynamicScreenIfDetected(&stepRunCtx{step: 1, stepNum: 2})
		if !e1.isDynamicScreen {
			t.Fatal("expected latchDynamicScreenIfDetected to set isDynamicScreen")
		}
		e1.applyPreStepEscalations(2)
		if e1.hardEscalated || e1.modelName != DefaultComplexModel || e1.complexModel != DefaultComplexModel {
			t.Fatalf("latch #1 must revert rescue on next step: hard=%v model=%q complex=%q", e1.hardEscalated, e1.modelName, e1.complexModel)
		}

		// Latch #2: text-only step dynamic latch (turn_engine_step.go:2588) -> next step reverts via applyPreStepEscalations.
		e2 := newDynamicSetup(t)
		e2.maxSteps = 10
		e2.tl.FinalText = "Try clicking the button yourself."
		out := e2.handleTextOnlyStep(&stepRunCtx{
			step: 1, stepNum: 2, stepStart: time.Now(), stepModel: DefaultRescueModel, sl: newStepLedger(),
		})
		if out.action != stepActionContinue || !e2.isDynamicScreen {
			t.Fatalf("expected text-only step to latch isDynamicScreen and continue: action=%v dynamic=%v", out.action, e2.isDynamicScreen)
		}
		e2.applyPreStepEscalations(2)
		if e2.hardEscalated || e2.modelName != DefaultComplexModel || e2.complexModel != DefaultComplexModel {
			t.Fatalf("latch #2 must revert rescue on next step: hard=%v model=%q complex=%q", e2.hardEscalated, e2.modelName, e2.complexModel)
		}
	})

	t.Run("explicit_planner_model_overrides_block_rescue", func(t *testing.T) {
		r := NewPlanner(Config{})
		t.Cleanup(r.CloseJSCanvas)

		if !hasExplicitPlannerModelOverride(protocol.Settings{PlannerModel: "gemini-2.5-pro"}) {
			t.Fatal("settings.PlannerModel must trigger hasExplicitPlannerModelOverride")
		}
		eSettings := newRescueTestEngine(t, r, time.Now().Add(2*time.Minute), TurnOptions{})
		eSettings.explicitOverride = true
		if eSettings.escalateHard("audit_veto_2") {
			t.Fatal("explicitOverride must block rescue")
		}

		t.Setenv("ADK_COMPUTER_USE_MODEL", "gemini-2.5-pro")
		if !hasExplicitPlannerModelOverride(protocol.DefaultSettings()) {
			t.Fatal("ADK_COMPUTER_USE_MODEL must trigger hasExplicitPlannerModelOverride")
		}
		t.Setenv("ADK_COMPUTER_USE_MODEL", "")

		t.Setenv("ADK_COMPUTER_USE_PLANNER_MODEL", "gemini-2.5-pro")
		eEnv := newRescueTestEngine(t, r, time.Now().Add(2*time.Minute), TurnOptions{})
		if eEnv.escalateHard("audit_veto_2") {
			t.Fatal("non-default ADK_COMPUTER_USE_PLANNER_MODEL must block rescue")
		}
		t.Setenv("ADK_COMPUTER_USE_PLANNER_MODEL", DefaultPlannerModel)
		if !eEnv.escalateHard("audit_veto_2") {
			t.Fatal("ADK_COMPUTER_USE_PLANNER_MODEL=DefaultPlannerModel must allow rescue")
		}
	})
}

func TestNeonRevertRecoveryAllowedWhenStepRecoveriesExhausted(t *testing.T) {
	t.Setenv("ADK_COMPUTER_USE_ESCALATION_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_PLANNER_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_COMPLEX_MODEL", "")

	for _, tc := range []struct {
		name string
		err  error
	}{
		{"neon_403", errors.New("Error 403, Message: PERMISSION_DENIED for model gemini-4-neon")},
		{"neon_404", errors.New("Error 404, Message: models/gemini-4-neon is not found")},
		{"neon_429", errors.New("Error 429, Message: RESOURCE_EXHAUSTED")},
		{"neon_500", errors.New("Error 500, Message: internal error")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var (
				mu      sync.Mutex
				notices []string
			)
			mb := NewFrameMailbox()
			_, _ = mb.Update(1, 160, 100, makeTestJPEG(t, 160, 100, 1))
			r := NewPlanner(Config{
				Mailbox: mb,
				OnTranscript: func(_, text string, _ bool) {
					mu.Lock()
					notices = append(notices, text)
					mu.Unlock()
				},
			})
			t.Cleanup(r.CloseJSCanvas)
			r.recoveryBackoff = time.Millisecond
			r.rateLimit429SleepFn = func(_ context.Context, _ time.Duration) error { return nil }

			e := newRescueTestEngine(t, r, time.Now().Add(2*time.Minute), TurnOptions{EnableRunShell: true, DeepReasoning: true})
			e.totalStepRecoveries = plannerMaxStepRecoveries
			if !e.escalateHard("audit_veto_2") {
				t.Fatal("expected escalateHard to succeed")
			}

			r.generateStreamFn = func(_ context.Context, _ string, _ []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
				return func(yield func(*genai.GenerateContentResponse, error) bool) {
					yield(nil, tc.err)
				}
			}

			out := e.runStep(1)
			if out.action != stepActionContinue || out.err != nil {
				t.Fatalf("expected Neon %s revert to recover even at exhausted recoveries: action=%v err=%v", tc.name, out.action, out.err)
			}
			if e.hardEscalated || !e.hardEscalationDisabled || e.modelName != DefaultComplexModel {
				t.Fatalf("expected permanent revert to Helium: hard=%v disabled=%v model=%q",
					e.hardEscalated, e.hardEscalationDisabled, e.modelName)
			}
			mu.Lock()
			gotNotices := append([]string(nil), notices...)
			mu.Unlock()
			if len(gotNotices) == 0 {
				t.Fatal("expected generic retry notice")
			}
			for _, n := range gotNotices {
				low := strings.ToLower(n)
				if strings.Contains(low, "authentication") || strings.Contains(low, "api key") {
					t.Fatalf("Neon %s revert emitted misleading auth notice: %q", tc.name, n)
				}
			}
			if last := gotNotices[len(gotNotices)-1]; last != "Hit a brief hiccup — retrying…" {
				t.Fatalf("expected generic retry notice, got %q (all=%v)", last, gotNotices)
			}

			// Subsequent Helium error must NOT loop once recoveries are exhausted.
			if out2 := e.runStep(2); out2.action != stepActionReturn || out2.err == nil {
				t.Fatalf("subsequent Helium error must not loop: action=%v err=%v", out2.action, out2.err)
			}
		})
	}
}
