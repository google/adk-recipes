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
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/genai"

	"github.com/google/adk-recipes/contrib/go/computer-use/internal/decisions"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/protocol"
)

func TestCoreModelRosterResolutionAndPlannerOverride(t *testing.T) {
	t.Setenv("ADK_COMPUTER_USE_LIVE_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_DECISIONS_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_COMPLEX_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_FLASH_LITE_MIDDLE", "")
	t.Setenv("ADK_COMPUTER_USE_BACKEND", "")

	rDefault := ResolveCoreModelRoster(protocol.Settings{})
	if rDefault.Ears != DefaultLiveModel ||
		rDefault.RouterGate != decisions.DefaultModel ||
		rDefault.MiddleActor != FlashLiteMiddleModel ||
		rDefault.Planner != DefaultComplexModel {
		t.Fatalf("unexpected CoreModelRoster: %+v", rDefault)
	}

	t.Setenv("ADK_COMPUTER_USE_FLASH_LITE_MIDDLE", "0")
	rOptOut := ResolveCoreModelRoster(protocol.Settings{})
	if rOptOut.MiddleActor != "" {
		t.Fatalf("MiddleActor with ADK_COMPUTER_USE_FLASH_LITE_MIDDLE=0 = %q, want empty", rOptOut.MiddleActor)
	}
	t.Setenv("ADK_COMPUTER_USE_FLASH_LITE_MIDDLE", "")

	// Explicit settings.PlannerModel override is honored in CoreModelRoster.
	rCustom := ResolveCoreModelRoster(protocol.Settings{PlannerModel: "gemini-4-neon"})
	if rCustom.Planner != "gemini-4-neon" {
		t.Fatalf("custom Planner = %q, want gemini-4-neon", rCustom.Planner)
	}
}

func TestPlannerFallbackChainUnconditionallyOmitsLegacySecondaryModel(t *testing.T) {
	const legacySecondary = "gemini-3.8-flash"
	for _, modelName := range []string{DefaultComplexModel, DefaultFastModel, "custom-model"} {
		chain := plannerFallbackChain(modelName)
		if slices.Contains(chain, legacySecondary) {
			t.Fatalf("fallback chain for %q must omit %q, got %v", modelName, legacySecondary, chain)
		}
		for _, fb := range chain {
			if strings.Contains(strings.ToLower(fb), "flash-lite") {
				t.Fatalf("fallback chain for %q must never include flash-lite, got %v", modelName, chain)
			}
		}
	}
	if got := plannerFallbackChain(DefaultComplexModel); !slices.Equal(got, []string{DefaultComplexModel}) {
		t.Fatalf("fallback chain for %q = %v, want [%s]", DefaultComplexModel, got, DefaultComplexModel)
	}
}

func TestCoreModelRosterZeroFlashLiteDefaults(t *testing.T) {
	for _, k := range []string{
		"ADK_COMPUTER_USE_MODEL",
		"ADK_COMPUTER_USE_PLANNER_MODEL",
		"ADK_COMPUTER_USE_COMPLEX_MODEL",
		"ADK_COMPUTER_USE_SUPERVISOR_MODEL",
		"ADK_COMPUTER_USE_ADVISOR_MODEL",
		"ADK_COMPUTER_USE_ADVISOR_FAST_MODEL",
		"ADK_COMPUTER_USE_ADVISOR_MODELS",
		"ADK_COMPUTER_USE_ADVISOR_MULTI_LANE",
	} {
		t.Setenv(k, "")
	}

	assertHelium := func(name, got string) {
		t.Helper()
		if got != DefaultComplexModel {
			t.Fatalf("%s = %q, want %q", name, got, DefaultComplexModel)
		}
		if strings.Contains(strings.ToLower(got), "flash-lite") {
			t.Fatalf("%s must never default to flash-lite, got %q", name, got)
		}
	}

	assertHelium("DefaultFastModel", DefaultFastModel)
	assertHelium("ComplexFallbackModel", ComplexFallbackModel)
	assertHelium("FastestPlannerModel", FastestPlannerModel)
	assertHelium("FastestPlannerFallbackModel", FastestPlannerFallbackModel)
	assertHelium("ResolveFastModel(default)", ResolveFastModel(protocol.DefaultSettings()))
	assertHelium(
		"ResolvePlannerModel(fastest)",
		ResolvePlannerModel(protocol.Settings{ModelSpeed: protocol.ModelSpeedFastest}),
	)
	assertHelium("ResolveSupervisorModel()", ResolveSupervisorModel())

	supModel, supThinking := selectSupervisorAuditModel(4, true, 1)
	assertHelium("selectSupervisorAuditModel", supModel)
	if supThinking != genai.ThinkingLevelMinimal {
		t.Fatalf("selectSupervisorAuditModel thinking = %q, want MINIMAL", supThinking)
	}

	// Explicit env-var overrides remain honored.
	t.Setenv("ADK_COMPUTER_USE_MODEL", "custom-override-model")
	if got := ResolveFastModel(protocol.DefaultSettings()); got != "custom-override-model" {
		t.Fatalf("explicit ADK_COMPUTER_USE_MODEL override = %q, want custom-override-model", got)
	}
}

func TestPrewarmLanesWarmsHeliumFlashLiteAndJSCanvas(t *testing.T) {
	t.Setenv("ADK_COMPUTER_USE_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_COMPLEX_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_FLASH_LITE_MIDDLE", "")

	ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	ts.EnableHTTP2 = true
	ts.StartTLS()
	defer ts.Close()

	baseTr := ts.Client().Transport.(*http.Transport)
	runner := NewPlanner(Config{Settings: protocol.DefaultSettings})
	t.Cleanup(runner.CloseJSCanvas)
	runner.prewarmURL = ts.URL
	runner.prewarmTransportFn = func() *http.Transport { return baseTr.Clone() }

	want := []string{DefaultComplexModel, FlashLiteMiddleModel}
	if got := runner.prewarmCacheModels(); !slices.Equal(got, want) {
		t.Fatalf("prewarmCacheModels() = %v, want %v", got, want)
	}

	jsWarmed := make(chan struct{}, 1)
	runner.prewarmJSCanvasFn = func(_ context.Context) {
		select {
		case jsWarmed <- struct{}{}:
		default:
		}
	}

	runner.PrewarmLanes(context.Background())

	select {
	case <-jsWarmed:
	case <-time.After(2 * time.Second):
		t.Fatal("expected PrewarmLanes to trigger non-blocking JSCanvas warmup")
	}
}

func TestHeliumSameModelLaneFailoverAndBackupPreservesPrimaryModel(t *testing.T) {
	t.Parallel()

	t.Run("503_retries_same_model_on_alternate_lane", func(t *testing.T) {
		t.Parallel()
		p := NewPlanner(Config{})
		var (
			mu    sync.Mutex
			lanes []int
			mods  []string
		)
		p.generateStreamLaneFn = func(_ context.Context, lane int, model string, _ []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
			return func(yield func(*genai.GenerateContentResponse, error) bool) {
				mu.Lock()
				lanes = append(lanes, lane)
				mods = append(mods, model)
				attempt := len(lanes)
				mu.Unlock()
				if attempt == 1 {
					yield(nil, errors.New("Error 503, Message: service unavailable"))
					return
				}
				yield(&genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{
						{
							Content: &genai.Content{
								Role:  genai.RoleModel,
								Parts: []*genai.Part{genai.NewPartFromText("alt-lane-ok")},
							},
							FinishReason: genai.FinishReasonStop,
						},
					},
				}, nil)
			}
		}

		res, err := p.streamModelWithFallback(
			context.Background(),
			DefaultComplexModel,
			[]*genai.Content{{Role: genai.RoleUser, Parts: []*genai.Part{genai.NewPartFromText("click ok")}}},
			&genai.GenerateContentConfig{
				ThinkingConfig: &genai.ThinkingConfig{ThinkingLevel: genai.ThinkingLevelMinimal},
			},
			2*time.Second,
			time.Now().Add(5*time.Second),
			false,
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
			t.Fatalf("streamModelWithFallback error: %v", err)
		}
		if res.Model != DefaultComplexModel || !res.FailedOver || !res.KeepPrimaryModel {
			t.Fatalf("expected same-model failover with KeepPrimaryModel=true, got %+v", res)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(lanes) != 2 || lanes[0] == lanes[1] {
			t.Fatalf("expected failover onto distinct alternate HTTP/2 lane, got lanes=%v", lanes)
		}
		for _, m := range mods {
			if m != DefaultComplexModel {
				t.Fatalf("expected only %s across failover, got models=%v", DefaultComplexModel, mods)
			}
		}
	})

	t.Run("ttft_stall_hedges_same_model_on_alternate_lane_zero_flash_lite", func(t *testing.T) {
		t.Parallel()
		p := NewPlanner(Config{})
		p.ttftTimeout = 40 * time.Millisecond
		var (
			mu    sync.Mutex
			lanes []int
			mods  []string
		)
		p.generateStreamLaneFn = func(ctx context.Context, lane int, model string, _ []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
			return func(yield func(*genai.GenerateContentResponse, error) bool) {
				mu.Lock()
				lanes = append(lanes, lane)
				mods = append(mods, model)
				attempt := len(lanes)
				mu.Unlock()
				if attempt == 1 {
					<-ctx.Done()
					yield(nil, ctx.Err())
					return
				}
				yield(&genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{
						{
							Content: &genai.Content{
								Role:  genai.RoleModel,
								Parts: []*genai.Part{genai.NewPartFromText("hedge-helium-ok")},
							},
							FinishReason: genai.FinishReasonStop,
						},
					},
				}, nil)
			}
		}

		res, err := p.streamModelWithFallback(
			context.Background(),
			DefaultComplexModel,
			[]*genai.Content{{Role: genai.RoleUser, Parts: []*genai.Part{genai.NewPartFromText("click ok")}}},
			&genai.GenerateContentConfig{
				ThinkingConfig: &genai.ThinkingConfig{ThinkingLevel: genai.ThinkingLevelMinimal},
			},
			2*time.Second,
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
			t.Fatalf("streamModelWithFallback error: %v", err)
		}
		if res.Model != DefaultComplexModel || !res.KeepPrimaryModel {
			t.Fatalf("expected same-model hedge on %s with KeepPrimaryModel=true, got %+v", DefaultComplexModel, res)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(lanes) < 2 || lanes[0] == lanes[1] {
			t.Fatalf("expected hedge on distinct alternate lane, got lanes=%v", lanes)
		}
		for _, m := range mods {
			if m != DefaultComplexModel {
				t.Fatalf("expected zero flash-lite calls during hedge, got models=%v", mods)
			}
		}
	})
}

func TestPlannerStep0UsesCorePlannerByDefaultAndHonorsPlannerModelOverride(t *testing.T) {
	t.Setenv("ADK_COMPUTER_USE_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_COMPLEX_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_START_COMPLEX", "")

	mb := NewFrameMailbox()
	_, _ = mb.Update(1, 320, 200, makeTestJPEG(t, 320, 200, 1))

	runAndCaptureModel := func(t *testing.T, settings protocol.Settings, disableStartComplex bool) string {
		t.Helper()
		var gotModel string
		ta := NewPlanner(Config{
			Mailbox:  mb,
			Settings: func() protocol.Settings { return settings },
		})
		ta.disableStartComplex = disableStartComplex
		ta.generateFn = func(_ context.Context, model string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
			gotModel = model
			return &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role:  genai.RoleModel,
						Parts: []*genai.Part{genai.NewPartFromText("Done.")},
					},
				}},
			}, nil
		}
		if _, err := ta.RunTurnWithOptions(
			context.Background(),
			"Click the submit button",
			TurnOptions{DeepReasoning: false},
		); err != nil {
			t.Fatalf("RunTurnWithOptions: %v", err)
		}
		return gotModel
	}

	// Default (4-model roster): non-deep Step-0 starts on gemini-3.5-flash-lite.
	t.Setenv("ADK_COMPUTER_USE_FLASH_LITE_MIDDLE", "")
	if got := runAndCaptureModel(t, protocol.DefaultSettings(), false); got != FlashLiteMiddleModel {
		t.Fatalf("default flash-lite middle Step-0 model = %q, want %q", got, FlashLiteMiddleModel)
	}

	// Paired A/B opt-out (ADK_COMPUTER_USE_FLASH_LITE_MIDDLE=0): starts directly on gemini-helium.
	t.Setenv("ADK_COMPUTER_USE_FLASH_LITE_MIDDLE", "0")
	if got := runAndCaptureModel(t, protocol.DefaultSettings(), false); got != DefaultComplexModel {
		t.Fatalf("ADK_COMPUTER_USE_FLASH_LITE_MIDDLE=0 Step-0 model = %q, want %q", got, DefaultComplexModel)
	}
	t.Setenv("ADK_COMPUTER_USE_FLASH_LITE_MIDDLE", "")

	// Explicit non-default settings.PlannerModel override is preserved (P2-11).
	customSettings := protocol.DefaultSettings()
	customSettings.PlannerModel = "gemini-4-neon"
	if got := runAndCaptureModel(t, customSettings, false); got != "gemini-4-neon" {
		t.Fatalf("explicit settings.PlannerModel Step-0 model = %q, want gemini-4-neon", got)
	}

	// Explicit disableStartComplex opt-out starts on DefaultFastModel.
	if got := runAndCaptureModel(t, protocol.DefaultSettings(), true); got != DefaultFastModel {
		t.Fatalf("disableStartComplex Step-0 model = %q, want %q", got, DefaultFastModel)
	}
}
