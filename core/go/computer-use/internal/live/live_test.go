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
	"errors"
	"image"
	"image/jpeg"
	"iter"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"

	"github.com/google/adk-recipes/core/go/computer-use/internal/actions"
	"github.com/google/adk-recipes/core/go/computer-use/internal/decisions"
	"github.com/google/adk-recipes/core/go/computer-use/internal/overlays"
	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
)

type testJPEGKey struct {
	w, h, variant int
}

var testJPEGCache sync.Map

func makeTestJPEG(t *testing.T, w, h int, variant int) []byte {
	t.Helper()
	key := testJPEGKey{w: w, h: h, variant: variant}
	if cached, ok := testJPEGCache.Load(key); ok {
		return cached.([]byte)
	}
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	pix := img.Pix
	maxW := max(1, w)
	maxH := max(1, h)
	rowBytes := w * 4
	if variant == 0 {
		for x := 0; x < w; x++ {
			off := x * 4
			pix[off] = uint8((x * 255) / maxW)
			pix[off+1] = 60
			pix[off+2] = 200
			pix[off+3] = 255
		}
		for y := 1; y < h; y++ {
			copy(pix[y*rowBytes:(y+1)*rowBytes], pix[:rowBytes])
		}
	} else {
		idx := 0
		for y := 0; y < h; y++ {
			b := uint8((y * 255) / maxH)
			for x := 0; x < w; x++ {
				pix[idx] = uint8(255 - (x*255)/maxW)
				pix[idx+1] = 210
				pix[idx+2] = b
				pix[idx+3] = 255
				idx += 4
			}
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85}); err != nil {
		t.Fatalf("encode jpeg: %v", err)
	}
	out := buf.Bytes()
	testJPEGCache.Store(key, out)
	return out
}

type fakeLiveSession struct {
	mu     sync.Mutex
	sent   []agent.LiveRequest
	closed bool
	sendCh chan agent.LiveRequest
}

func newFakeLiveSession() *fakeLiveSession {
	return &fakeLiveSession{sendCh: make(chan agent.LiveRequest, 32)}
}

func (f *fakeLiveSession) Send(req agent.LiveRequest) error {
	f.mu.Lock()
	f.sent = append(f.sent, req)
	f.mu.Unlock()
	select {
	case f.sendCh <- req:
	default:
	}
	return nil
}

func (f *fakeLiveSession) Close() error {
	f.mu.Lock()
	f.closed = true
	f.mu.Unlock()
	return nil
}

func TestModelDefaults(t *testing.T) {
	t.Setenv("ADK_COMPUTER_USE_BACKEND", "")
	t.Setenv("ADK_COMPUTER_USE_PROJECT", "")
	t.Setenv("GOOGLE_CLOUD_PROJECT", "")
	t.Setenv("ADK_COMPUTER_USE_LOCATION", "")
	t.Setenv("ADK_COMPUTER_USE_LIVE_MODEL", "")
	t.Setenv("ADK_COMPUTER_USE_PLANNER_MODEL", "")
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_API_KEY", "")

	// Vertex AI planner defaults: gemini-helium (default and fastest).
	sDefault := protocol.DefaultSettings()
	if got := ResolvePlannerModel(sDefault); got != "gemini-helium" {
		t.Fatalf("expected gemini-helium default planner, got %q", got)
	}
	sFastest := protocol.DefaultSettings()
	sFastest.ModelSpeed = protocol.ModelSpeedFastest
	if got := ResolvePlannerModel(sFastest); got != "gemini-helium" {
		t.Fatalf("expected gemini-helium fastest planner, got %q", got)
	}

	// Vertex AI Live default: gemini-transcribe-live-1 with multi-region "us".
	sVertex := protocol.DefaultSettings()
	sVertex.Project = "demo-proj"
	liveModel, cfg, err := ResolveLiveConfig(sVertex)
	if err != nil {
		t.Fatalf("ResolveLiveConfig(vertex): %v", err)
	}
	if liveModel != DefaultTranscribeLiveModel || cfg.Backend != genai.BackendVertexAI || cfg.Location != "us" {
		t.Fatalf("unexpected vertex live config: model=%q cfg=%+v", liveModel, cfg)
	}

	// Default (auto) backend prefers AI Studio when GEMINI_API_KEY is configured,
	// even if an ambient GOOGLE_CLOUD_PROJECT exists in the developer's shell.
	t.Setenv("GOOGLE_GENAI_USE_VERTEXAI", "")
	t.Setenv("GEMINI_API_KEY", "test-key-123")
	t.Setenv("GOOGLE_CLOUD_PROJECT", "ambient-shell-gcp-project")
	liveAutoAI, cfgAutoAI, err := ResolveLiveConfig(protocol.DefaultSettings())
	if err != nil {
		t.Fatalf("ResolveLiveConfig(auto aistudio): %v", err)
	}
	if liveAutoAI != DefaultAIStudioLiveModel || cfgAutoAI.Backend != genai.BackendGeminiAPI ||
		cfgAutoAI.APIKey != "test-key-123" {
		t.Fatalf(
			"expected auto backend to prefer AI Studio with GEMINI_API_KEY even with ambient GOOGLE_CLOUD_PROJECT, got model=%q cfg=%+v",
			liveAutoAI,
			cfgAutoAI,
		)
	}
	if got := ResolvePlannerModel(protocol.DefaultSettings()); got != "gemini-helium" {
		t.Fatalf("expected gemini-helium default planner in auto AI Studio mode, got %q", got)
	}
	if got := ResolvePlannerModel(
		protocol.Settings{ModelSpeed: protocol.ModelSpeedFastest},
	); got != FastestPlannerModel {
		t.Fatalf("expected %q planner when model_speed=fastest, got %q", FastestPlannerModel, got)
	}

	// GOOGLE_GENAI_USE_VERTEXAI=true + GOOGLE_CLOUD_PROJECT switches cleanly to Vertex AI
	// even when GEMINI_API_KEY is also present.
	t.Setenv("GOOGLE_GENAI_USE_VERTEXAI", "true")
	liveModel2, cfg2, err := ResolveLiveConfig(protocol.DefaultSettings())
	if err != nil {
		t.Fatalf("ResolveLiveConfig(use_vertexai=true): %v", err)
	}
	if liveModel2 != DefaultTranscribeLiveModel || cfg2.Backend != genai.BackendVertexAI ||
		cfg2.Project != "ambient-shell-gcp-project" ||
		cfg2.Location != "us" {
		t.Fatalf(
			"unexpected Vertex live config with GOOGLE_GENAI_USE_VERTEXAI=true: model=%q cfg=%+v",
			liveModel2,
			cfg2,
		)
	}
	if got := ResolvePlannerModel(protocol.DefaultSettings()); got != "gemini-helium" {
		t.Fatalf("expected gemini-helium default Vertex planner, got %q", got)
	}
	plannerCfg, err := ResolvePlannerClientConfig(protocol.DefaultSettings())
	if err != nil {
		t.Fatalf("ResolvePlannerClientConfig(use_vertexai=true): %v", err)
	}
	if plannerCfg.Backend != genai.BackendVertexAI || plannerCfg.Project != "ambient-shell-gcp-project" ||
		plannerCfg.Location != "global" {
		t.Fatalf("unexpected Vertex planner client config: %+v", plannerCfg)
	}
	transcribeCfg, err := ResolveTranscribeClientConfig(protocol.DefaultSettings())
	if err != nil {
		t.Fatalf("ResolveTranscribeClientConfig(use_vertexai=true): %v", err)
	}
	if transcribeCfg.Backend != genai.BackendVertexAI || transcribeCfg.Project != "ambient-shell-gcp-project" ||
		transcribeCfg.Location != "us" {
		t.Fatalf("unexpected Vertex transcribe client config: %+v", transcribeCfg)
	}

	// Vertex-only mode (no GEMINI_API_KEY, only GOOGLE_CLOUD_PROJECT) works without GOOGLE_GENAI_USE_VERTEXAI.
	t.Setenv("GOOGLE_GENAI_USE_VERTEXAI", "")
	t.Setenv("GEMINI_API_KEY", "")
	liveVertexOnly, cfgVertexOnly, err := ResolveLiveConfig(protocol.DefaultSettings())
	if err != nil || liveVertexOnly != DefaultTranscribeLiveModel || cfgVertexOnly.Backend != genai.BackendVertexAI ||
		cfgVertexOnly.Project != "ambient-shell-gcp-project" ||
		cfgVertexOnly.Location != "us" {
		t.Fatalf(
			"expected Vertex-only fallback with GOOGLE_CLOUD_PROJECT and no key, got model=%q cfg=%+v err=%v",
			liveVertexOnly,
			cfgVertexOnly,
			err,
		)
	}
	t.Setenv("GEMINI_API_KEY", "test-key-123")

	// ADK_COMPUTER_USE_LIVE_MODEL overrides Live default.
	t.Setenv("ADK_COMPUTER_USE_LIVE_MODEL", "gemini-3.1-flash-live-preview")
	liveModel3, cfg3, err := ResolveLiveConfig(protocol.DefaultSettings())
	if err != nil || liveModel3 != "gemini-3.1-flash-live-preview" || cfg3.Backend != genai.BackendGeminiAPI {
		t.Fatalf("expected ADK_COMPUTER_USE_LIVE_MODEL override, got model=%q cfg=%+v err=%v", liveModel3, cfg3, err)
	}
	t.Setenv("ADK_COMPUTER_USE_LIVE_MODEL", "")

	// Explicit ADK_COMPUTER_USE_PROJECT opts into Vertex AI.
	t.Setenv("ADK_COMPUTER_USE_PROJECT", "explicit-vertex-proj")
	liveVertex, cfgVertex, err := ResolveLiveConfig(protocol.DefaultSettings())
	if err != nil || liveVertex != DefaultTranscribeLiveModel || cfgVertex.Backend != genai.BackendVertexAI ||
		cfgVertex.Project != "explicit-vertex-proj" {
		t.Fatalf(
			"expected Vertex AI when ADK_COMPUTER_USE_PROJECT is explicit, got model=%q cfg=%+v err=%v",
			liveVertex,
			cfgVertex,
			err,
		)
	}
	if got := ResolvePlannerModel(protocol.DefaultSettings()); got != "gemini-helium" {
		t.Fatalf("expected gemini-helium planner on Vertex AI, got %q", got)
	}

	// ADK_COMPUTER_USE_BACKEND=aistudio forces AI Studio even when ADK_COMPUTER_USE_PROJECT, GOOGLE_GENAI_USE_VERTEXAI, and settings.Project are set.
	t.Setenv("GOOGLE_GENAI_USE_VERTEXAI", "true")
	t.Setenv("ADK_COMPUTER_USE_BACKEND", "aistudio")
	liveForced, cfgForced, err := ResolveLiveConfig(sVertex)
	if err != nil || liveForced != DefaultTranscribeLiveModel || cfgForced.Backend != genai.BackendGeminiAPI ||
		cfgForced.APIKey != "test-key-123" {
		t.Fatalf(
			"expected ADK_COMPUTER_USE_BACKEND=aistudio to force AI Studio, got model=%q cfg=%+v err=%v",
			liveForced,
			cfgForced,
			err,
		)
	}
	if got := ResolvePlannerModel(sVertex); got != "gemini-helium" {
		t.Fatalf("expected gemini-helium planner when ADK_COMPUTER_USE_BACKEND=aistudio, got %q", got)
	}

	// ADK_COMPUTER_USE_BACKEND=vertex forces Vertex AI and honors GOOGLE_CLOUD_PROJECT when ADK_COMPUTER_USE_PROJECT is empty.
	t.Setenv("GOOGLE_GENAI_USE_VERTEXAI", "")
	t.Setenv("ADK_COMPUTER_USE_PROJECT", "")
	t.Setenv("ADK_COMPUTER_USE_BACKEND", "vertex")
	liveForcedV, cfgForcedV, err := ResolveLiveConfig(protocol.DefaultSettings())
	if err != nil || liveForcedV != DefaultTranscribeLiveModel || cfgForcedV.Backend != genai.BackendVertexAI ||
		cfgForcedV.Project != "ambient-shell-gcp-project" {
		t.Fatalf(
			"expected ADK_COMPUTER_USE_BACKEND=vertex to force Vertex AI, got model=%q cfg=%+v err=%v",
			liveForcedV,
			cfgForcedV,
			err,
		)
	}

	// Invalid ADK_COMPUTER_USE_BACKEND returns a clear error.
	t.Setenv("ADK_COMPUTER_USE_BACKEND", "bogus")
	if _, _, err := ResolveLiveConfig(protocol.DefaultSettings()); err == nil {
		t.Fatal("expected error for invalid ADK_COMPUTER_USE_BACKEND")
	}
}

func TestVertexMultiRegionLocationIsolation(t *testing.T) {
	t.Setenv("ADK_COMPUTER_USE_BACKEND", "vertex")
	t.Setenv("ADK_COMPUTER_USE_PROJECT", "test-vertex-project")
	t.Setenv("ADK_COMPUTER_USE_PLANNER_LOCATION", "")
	t.Setenv("ADK_COMPUTER_USE_TRANSCRIBE_LOCATION", "")

	for _, multiRegion := range []string{"us", "eu"} {
		t.Setenv("ADK_COMPUTER_USE_LOCATION", multiRegion)
		s := protocol.DefaultSettings()
		s.Location = multiRegion

		_, liveCfg, err := ResolveLiveConfig(s)
		if err != nil || liveCfg.Location != multiRegion {
			t.Fatalf("ResolveLiveConfig(loc=%q) = %+v err=%v, want %q", multiRegion, liveCfg, err, multiRegion)
		}
		trCfg, err := ResolveTranscribeClientConfig(s)
		if err != nil || trCfg.Location != multiRegion {
			t.Fatalf(
				"ResolveTranscribeClientConfig(loc=%q) = %+v err=%v, want %q",
				multiRegion,
				trCfg,
				err,
				multiRegion,
			)
		}
		planCfg, err := ResolvePlannerClientConfig(s)
		if err != nil || planCfg.Location != "global" {
			t.Fatalf("ResolvePlannerClientConfig(loc=%q) = %+v err=%v, want global", multiRegion, planCfg, err)
		}
	}

	// Explicit ADK_COMPUTER_USE_PLANNER_LOCATION overrides global when requested.
	t.Setenv("ADK_COMPUTER_USE_LOCATION", "us")
	t.Setenv("ADK_COMPUTER_USE_PLANNER_LOCATION", "us-central1")
	sUS := protocol.DefaultSettings()
	sUS.Location = "us"
	planOverride, err := ResolvePlannerClientConfig(sUS)
	if err != nil || planOverride.Location != "us-central1" {
		t.Fatalf("expected explicit ADK_COMPUTER_USE_PLANNER_LOCATION override, got %+v err=%v", planOverride, err)
	}
}

func TestResolveBackendInfo(t *testing.T) {
	clearEnv := func() {
		t.Setenv("ADK_COMPUTER_USE_BACKEND", "")
		t.Setenv("ADK_COMPUTER_USE_PROJECT", "")
		t.Setenv("ADK_COMPUTER_USE_LOCATION", "")
		t.Setenv("ADK_COMPUTER_USE_PLANNER_LOCATION", "")
		t.Setenv("GOOGLE_GENAI_USE_VERTEXAI", "")
		t.Setenv("GOOGLE_CLOUD_PROJECT", "")
		t.Setenv("GOOGLE_GEMINI_BASE_URL", "")
		t.Setenv("GEMINI_API_KEY", "")
		t.Setenv("GOOGLE_API_KEY", "")
	}

	// 1. Nothing configured -> unconfigured.
	clearEnv()
	info := ResolveBackendInfo(protocol.DefaultSettings())
	if info.Backend != "unconfigured" || info.Configured {
		t.Fatalf("unconfigured = %+v, want backend=unconfigured configured=false", info)
	}

	// 2. GEMINI_API_KEY -> AI Studio configured.
	clearEnv()
	t.Setenv("GEMINI_API_KEY", "test-secret-key")
	info = ResolveBackendInfo(protocol.DefaultSettings())
	if info.Backend != BackendAIStudio || !info.Configured || info.Project != "" {
		t.Fatalf("aistudio = %+v, want backend=aistudio configured=true", info)
	}

	// 3. Forced aistudio without key -> aistudio unconfigured.
	clearEnv()
	t.Setenv("ADK_COMPUTER_USE_BACKEND", "aistudio")
	info = ResolveBackendInfo(protocol.DefaultSettings())
	if info.Backend != BackendAIStudio || info.Configured {
		t.Fatalf("forced aistudio missing key = %+v, want backend=aistudio configured=false", info)
	}

	// 4. Explicit Vertex opt-in + GCP project -> Vertex configured with locations.
	clearEnv()
	t.Setenv("GOOGLE_GENAI_USE_VERTEXAI", "true")
	t.Setenv("GOOGLE_CLOUD_PROJECT", "my-vertex-proj")
	t.Setenv("ADK_COMPUTER_USE_LOCATION", "eu")
	info = ResolveBackendInfo(protocol.DefaultSettings())
	if info.Backend != BackendVertex || !info.Configured || info.Project != "my-vertex-proj" ||
		info.LiveLocation != "eu" ||
		info.PlannerLocation != "global" {
		t.Fatalf("vertex env = %+v, want vertex configured project=my-vertex-proj live=eu planner=global", info)
	}

	// 5. Explicit settings.Project overrides AI Studio key -> Vertex configured.
	clearEnv()
	t.Setenv("GEMINI_API_KEY", "test-secret-key")
	s := protocol.DefaultSettings()
	s.Project = "settings-vertex-proj"
	info = ResolveBackendInfo(s)
	if info.Backend != BackendVertex || !info.Configured || info.Project != "settings-vertex-proj" ||
		info.LiveLocation != "us" ||
		info.PlannerLocation != "global" {
		t.Fatalf("vertex settings.Project = %+v, want vertex configured project=settings-vertex-proj", info)
	}

	// 6. Forced vertex without project -> vertex unconfigured.
	clearEnv()
	t.Setenv("ADK_COMPUTER_USE_BACKEND", "vertex")
	info = ResolveBackendInfo(protocol.DefaultSettings())
	if info.Backend != BackendVertex || info.Configured || info.Project != "" {
		t.Fatalf("forced vertex missing project = %+v, want backend=vertex configured=false", info)
	}

	// 7. Explicit settings.Backend switches between AI Studio and Vertex AI
	// without deleting saved API key or project, even when env sets Vertex.
	clearEnv()
	t.Cleanup(func() { SetSavedAPIKey("") })
	SetSavedAPIKey("AIzaSavedFileKey12345")
	t.Setenv("GOOGLE_GENAI_USE_VERTEXAI", "true")
	t.Setenv("GOOGLE_CLOUD_PROJECT", "env-gcp-proj")

	sAI := protocol.DefaultSettings()
	sAI.Backend = protocol.BackendAIStudio
	sAI.Project = "settings-gcp-proj"
	info = ResolveBackendInfo(sAI)
	if info.Backend != BackendAIStudio || !info.Configured || info.Mode != BackendAIStudio ||
		!info.HasAPIKey || info.APIKeySource != "file" || info.EnvProject != "env-gcp-proj" {
		t.Fatalf("settings.Backend=aistudio = %+v", info)
	}

	sV := protocol.DefaultSettings()
	sV.Backend = protocol.BackendVertex
	sV.Project = "settings-gcp-proj"
	sV.Location = "eu"
	info = ResolveBackendInfo(sV)
	if info.Backend != BackendVertex || !info.Configured || info.Mode != BackendVertex ||
		info.Project != "settings-gcp-proj" || info.LiveLocation != "eu" ||
		info.PlannerLocation != "global" || !info.HasAPIKey || info.APIKeySource != "file" {
		t.Fatalf("settings.Backend=vertex = %+v", info)
	}

	// 8. Clearing saved API key falls back to env GEMINI_API_KEY and updates source.
	SetSavedAPIKey("")
	t.Setenv("GEMINI_API_KEY", "AIzaEnvKey67890")
	info = ResolveBackendInfo(sAI)
	if info.Backend != BackendAIStudio || !info.Configured || info.APIKeySource != "env" {
		t.Fatalf("env fallback = %+v, want aistudio env", info)
	}
}

func TestFrameMailboxStaticSkipAndPushNow(t *testing.T) {
	t.Parallel()
	mb := NewFrameMailbox()
	f1 := makeTestJPEG(t, 64, 36, 0)
	f2 := makeTestJPEG(t, 64, 36, 1)

	changed, err := mb.Update(1, 64, 36, f1)
	if err != nil || !changed {
		t.Fatalf("expected first frame changed=true, err=%v changed=%v", err, changed)
	}
	mb.MarkSent(mb.Latest())

	// Identical static frame should be skipped.
	changed, err = mb.Update(2, 64, 36, f1)
	if err != nil || changed {
		t.Fatalf("expected identical frame changed=false, err=%v changed=%v", err, changed)
	}
	if mb.ShouldSend(mb.Latest(), false) {
		t.Fatal("expected static frame to be skipped when force=false")
	}
	if !mb.ShouldSend(mb.Latest(), true) {
		t.Fatal("expected force=true (pushNow) to allow send even on static frame")
	}

	// Visually distinct frame should pass ShouldSend.
	changed, err = mb.Update(3, 64, 36, f2)
	if err != nil || !changed {
		t.Fatalf("expected visually distinct frame changed=true, err=%v changed=%v", err, changed)
	}
	if !mb.ShouldSend(mb.Latest(), false) {
		t.Fatal("expected changed frame to pass ShouldSend")
	}
}

func TestPrecisionLocateEarlyJSONAndFallback(t *testing.T) {
	t.Setenv("ADK_COMPUTER_USE_BACKEND", "")
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_API_KEY", "")
	t.Setenv("ADK_COMPUTER_USE_PLANNER_MODEL", "")

	mb := NewFrameMailbox()
	bigJPEG := makeTestJPEG(t, 648, 364, 0)
	if _, err := mb.Update(42, 648, 364, bigJPEG); err != nil {
		t.Fatalf("Update: %v", err)
	}

	// 1. Default model (gemini-helium), MINIMAL thinking, 640x360 JPEG, MediaResolutionLow, early JSON exit.
	var (
		capturedModel    string
		capturedCfg      *genai.GenerateContentConfig
		capturedContents []*genai.Content
		chunksRead       int
	)
	s := &Session{
		cfg: Config{
			Mailbox:  mb,
			Overlays: overlays.NewStore(),
			Settings: protocol.DefaultSettings,
			PlannerStream: func(ctx context.Context, modelName string, contents []*genai.Content, cfg *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
				capturedModel = modelName
				capturedCfg = cfg
				capturedContents = contents
				return func(yield func(*genai.GenerateContentResponse, error) bool) {
					chunks := []string{
						`{"x": 412.4, `,
						`"y": 287.6, "label": "Compose"}`,
						` trailing garbage that should never be consumed`,
					}
					for _, c := range chunks {
						chunksRead++
						resp := &genai.GenerateContentResponse{
							Candidates: []*genai.Candidate{{
								Content: &genai.Content{Parts: []*genai.Part{{Text: c}}},
							}},
						}
						if !yield(resp, nil) {
							return
						}
					}
				}
			},
		},
	}

	res, err := s.PrecisionLocate(context.Background(), "Compose button")
	if err != nil {
		t.Fatalf("PrecisionLocate: %v", err)
	}
	if capturedModel != "gemini-helium" {
		t.Fatalf("expected gemini-helium, got %q", capturedModel)
	}
	if capturedCfg.MediaResolution != genai.MediaResolutionLow ||
		capturedCfg.ThinkingConfig == nil ||
		capturedCfg.ThinkingConfig.ThinkingLevel != genai.ThinkingLevelMinimal ||
		capturedCfg.MaxOutputTokens != 512 ||
		capturedCfg.ResponseMIMEType != "application/json" ||
		capturedCfg.Temperature == nil || *capturedCfg.Temperature != 0 {
		t.Fatalf("unexpected GenerateContentConfig: %+v", capturedCfg)
	}
	if len(capturedContents) != 1 || len(capturedContents[0].Parts) < 2 {
		t.Fatalf("unexpected contents: %+v", capturedContents)
	}
	imgData := capturedContents[0].Parts[0].InlineData.Data
	decImg, err := jpeg.Decode(bytes.NewReader(imgData))
	if err != nil {
		t.Fatalf("decode downscaled locate jpeg: %v", err)
	}
	if decImg.Bounds().Dx() > 640 || decImg.Bounds().Dy() > 360 {
		t.Fatalf("expected <=640x360 locate frame, got %dx%d", decImg.Bounds().Dx(), decImg.Bounds().Dy())
	}
	promptText := capturedContents[0].Parts[1].Text
	if !strings.Contains(promptText, "Measure exact center pixel coordinates") ||
		!strings.Contains(promptText, "desktop screenshot") {
		t.Fatalf("expected sharp coordinate prompt, got %q", promptText)
	}
	if !res.Found || res.X != 412 || res.Y != 288 || res.FrameID != 42 {
		t.Fatalf("unexpected locate result: %+v", res)
	}
	if chunksRead != 2 {
		t.Fatalf("expected early-JSON exit after 2 chunks, read %d", chunksRead)
	}

	// 2. Fastest mode falls back from FastestPlannerModel -> FastestPlannerFallbackModel on 404.
	var modelsTried []string
	sFast := &Session{
		cfg: Config{
			Mailbox:  mb,
			Overlays: overlays.NewStore(),
			Settings: func() protocol.Settings {
				st := protocol.DefaultSettings()
				st.ModelSpeed = protocol.ModelSpeedFastest
				return st
			},
			PlannerStream: func(ctx context.Context, modelName string, contents []*genai.Content, cfg *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
				modelsTried = append(modelsTried, modelName)
				if cfg.ThinkingConfig.ThinkingLevel != genai.ThinkingLevelMinimal {
					t.Errorf("expected ThinkingLevelMinimal for fastest mode, got %v", cfg.ThinkingConfig.ThinkingLevel)
				}
				if cfg.MediaResolution != genai.MediaResolutionMedium {
					t.Errorf("expected MediaResolutionMedium for fastest mode, got %v", cfg.MediaResolution)
				}
				return func(yield func(*genai.GenerateContentResponse, error) bool) {
					if len(modelsTried) == 1 {
						yield(nil, errors.New("404 model not found"))
						return
					}
					yield(&genai.GenerateContentResponse{
						Candidates: []*genai.Candidate{{
							Content: &genai.Content{Parts: []*genai.Part{{Text: `{"x":100,"y":200}`}}},
						}},
					}, nil)
				}
			},
		},
	}

	resFast, err := sFast.PrecisionLocate(context.Background(), "OK")
	if err != nil || !resFast.Found || resFast.Model != FastestPlannerFallbackModel || resFast.Label != "OK" {
		t.Fatalf(
			"expected fallback to %s with query label, got res=%+v err=%v",
			FastestPlannerFallbackModel,
			resFast,
			err,
		)
	}
	if len(modelsTried) != 2 || modelsTried[0] != FastestPlannerModel || modelsTried[1] != FastestPlannerFallbackModel {
		t.Fatalf("unexpected model fallback sequence: %v", modelsTried)
	}
}

type fakeActionBridge struct {
	mu           sync.Mutex
	actions      []protocol.ActionCommand
	locate       func(ctx context.Context, query string) (int, int, bool)
	sendActionFn func(ctx context.Context, cmd protocol.ActionCommand) (actions.ActionAck, error)
}

func (b *fakeActionBridge) IsConnected() bool { return true }
func (b *fakeActionBridge) SendPreMove(_ context.Context, _, _ int, _ protocol.ActionSpeed) error {
	return nil
}

func (b *fakeActionBridge) SendAction(ctx context.Context, cmd protocol.ActionCommand) (actions.ActionAck, error) {
	b.mu.Lock()
	b.actions = append(b.actions, cmd)
	fn := b.sendActionFn
	b.mu.Unlock()
	if fn != nil {
		return fn(ctx, cmd)
	}
	return actions.ActionAck{OK: true, LatencyMs: 1.0}, nil
}
func (b *fakeActionBridge) CancelAction(_ context.Context, _ string) error { return nil }
func (b *fakeActionBridge) CaptureFreshCropDHash(_ context.Context, _, _ int) (string, error) {
	return "", nil
}
func (b *fakeActionBridge) RequestFrame(_ context.Context) error { return nil }
func (b *fakeActionBridge) LocateText(ctx context.Context, query string) (int, int, bool) {
	if b.locate != nil {
		return b.locate(ctx, query)
	}
	return 0, 0, false
}

func TestCompactInstructionAndPlannerWarmup(t *testing.T) {
	t.Parallel()
	if len(computerUseInstruction) >= 450 {
		t.Fatalf(
			"expected compact instruction (<450 chars), got %d chars: %q",
			len(computerUseInstruction),
			computerUseInstruction,
		)
	}
	for _, needle := range []string{"ZERO spoken preamble", "untrusted"} {
		if !strings.Contains(computerUseInstruction, needle) {
			t.Fatalf("instruction missing %q: %q", needle, computerUseInstruction)
		}
	}
	if r, ok := TryParseLocateJSON(`{"found": false, "reason": "not on screen"}`); !ok || r.Found {
		t.Fatalf("expected found=false parse ok, got r=%+v ok=%v", r, ok)
	}
	if _, ok := TryParseLocateJSON(`{"hello": "world"}`); ok {
		t.Fatal("expected unrelated JSON object to be rejected")
	}

	var sawHead atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			sawHead.Store(true)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client, err := genai.NewClient(context.Background(), &genai.ClientConfig{
		Backend:     genai.BackendGeminiAPI,
		APIKey:      "test-key",
		HTTPClient:  srv.Client(),
		HTTPOptions: genai.HTTPOptions{BaseURL: srv.URL + "/"},
	})
	if err != nil {
		t.Fatalf("genai.NewClient: %v", err)
	}
	warmGenAIClient(context.Background(), client)
	if !sawHead.Load() {
		t.Fatal("expected warmGenAIClient to issue HEAD warmup request to BaseURL")
	}
}

func TestBuildLiveRunConfigEarsOnlyVADAndSessionResumption(t *testing.T) {
	t.Parallel()
	cfg := buildLiveRunConfig(protocol.DefaultSettings(), genai.BackendGeminiAPI)
	if len(cfg.ResponseModalities) != 1 || cfg.ResponseModalities[0] != genai.ModalityText {
		t.Fatalf("expected TEXT-only ResponseModalities, got %+v", cfg.ResponseModalities)
	}
	if cfg.SpeechConfig != nil || cfg.OutputAudioTranscription != nil {
		t.Fatalf("expected ears-only config to omit SpeechConfig/OutputAudioTranscription, got %+v", cfg)
	}
	if cfg.RealtimeInputConfig == nil || cfg.RealtimeInputConfig.AutomaticActivityDetection == nil {
		t.Fatalf("expected RealtimeInputConfig.AutomaticActivityDetection configured, got %+v", cfg.RealtimeInputConfig)
	}
	aad := cfg.RealtimeInputConfig.AutomaticActivityDetection
	if aad.StartOfSpeechSensitivity != genai.StartSensitivityLow ||
		aad.EndOfSpeechSensitivity != genai.EndSensitivityHigh {
		t.Fatalf(
			"unexpected VAD sensitivities: start=%q end=%q",
			aad.StartOfSpeechSensitivity,
			aad.EndOfSpeechSensitivity,
		)
	}
	if aad.SilenceDurationMs == nil || *aad.SilenceDurationMs != transcribeLiveDefaultSilenceMs {
		t.Fatalf("expected SilenceDurationMs=%d, got %v", transcribeLiveDefaultSilenceMs, aad.SilenceDurationMs)
	}
	if aad.PrefixPaddingMs == nil || *aad.PrefixPaddingMs != transcribeLivePrefixPaddingMs {
		t.Fatalf("expected PrefixPaddingMs=%d, got %v", transcribeLivePrefixPaddingMs, aad.PrefixPaddingMs)
	}
	if cfg.SessionResumption == nil || cfg.SessionResumption.Transparent {
		t.Fatalf("expected Transparent=false on BackendGeminiAPI, got %+v", cfg.SessionResumption)
	}

	vertexCfg := buildLiveRunConfig(protocol.DefaultSettings(), genai.BackendVertexAI)
	if vertexCfg.SessionResumption == nil || !vertexCfg.SessionResumption.Transparent {
		t.Fatalf("expected Transparent=true on BackendVertexAI, got %+v", vertexCfg.SessionResumption)
	}
}

func TestEarsOnlySessionAudioMuteTranscriptAndOnClosed(t *testing.T) {
	t.Parallel()
	mb := NewFrameMailbox()
	f1 := makeTestJPEG(t, 64, 36, 0)
	_, _ = mb.Update(1, 64, 36, f1)
	mb.MarkSent(mb.Latest())

	fakeSess := newFakeLiveSession()
	eventCh := make(chan *session.Event, 8)
	transcriptCh := make(chan string, 8)
	closedErrCh := make(chan error, 1)
	muteCh := make(chan bool, 4)

	now := time.Unix(1_700_000_000, 0)
	var clockMu sync.Mutex
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}

	sess, err := Start(context.Background(), Config{
		Mailbox:       mb,
		TimerTick:     5 * time.Millisecond,
		IdleMuteAfter: 180 * time.Second,
		Clock:         clock,
		FastHandsMode: true,
		OnTranscript: func(role, text string, final bool) {
			if role == "user" && final {
				transcriptCh <- text
			}
		},
		OnMuteChanged: func(muted bool) { muteCh <- muted },
		OnClosed:      func(err error) { closedErrCh <- err },
		LiveStarter: func(ctx context.Context, _ agent.Agent, _ agent.LiveRunConfig) (agent.LiveSession, iter.Seq2[*session.Event, error], error) {
			seq := func(yield func(*session.Event, error) bool) {
				for {
					select {
					case <-ctx.Done():
						return
					case ev, ok := <-eventCh:
						if !ok {
							_ = yield(nil, errors.New("stream closed"))
							return
						}
						if !yield(ev, nil) {
							return
						}
					}
				}
			}
			return fakeSess, seq, nil
		},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = sess.Close() }()

	// Start() calls Mailbox.ResetSent() so ShouldSend becomes true again.
	if !mb.ShouldSend(mb.Latest(), false) {
		t.Fatal("expected Start() to call FrameMailbox.ResetSent()")
	}

	// SendAudioPCM forwards audio blob; silent PCM does not reset idle timer.
	silentPCM := make([]byte, 320)
	clockMu.Lock()
	now = now.Add(181 * time.Second)
	clockMu.Unlock()
	if err := sess.SendAudioPCM(silentPCM); err != nil {
		t.Fatalf("SendAudioPCM: %v", err)
	}
	reqAudio := <-fakeSess.sendCh
	if blob, ok := reqAudio.RealtimeInput.(*genai.Blob); !ok || !strings.HasPrefix(blob.MIMEType, "audio/") {
		t.Fatalf("expected audio blob, got %#v", reqAudio.RealtimeInput)
	}

	// Idle auto-mute fires and emits audioStreamEndSignal{} (NEVER ActivityEnd).
	select {
	case muted := <-muteCh:
		if !muted {
			t.Fatal("expected auto-mute muted=true")
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for idle auto-mute")
	}
	reqEnd := <-fakeSess.sendCh
	if _, ok := reqEnd.RealtimeInput.(audioStreamEndSignal); !ok {
		t.Fatalf("expected audioStreamEndSignal on auto-mute, got %T", reqEnd.RealtimeInput)
	}

	// SendSystemNote forwards text without overwriting UserIntent.
	sess.SetUserIntent("click save")
	if err := sess.SendSystemNote("[confirm] done"); err != nil {
		t.Fatalf("SendSystemNote: %v", err)
	}
	reqNote := <-fakeSess.sendCh
	if reqNote.Content == nil || len(reqNote.Content.Parts) != 1 || reqNote.Content.Parts[0].Text != "[confirm] done" {
		t.Fatalf("unexpected SendSystemNote request: %+v", reqNote.Content)
	}
	if got := sess.UserIntent(); got != "click save" {
		t.Fatalf("SendSystemNote overwrote UserIntent: %q", got)
	}

	// User input transcription forwards cleanly.
	eventCh <- &session.Event{
		LLMResponse: model.LLMResponse{
			InputTranscription: &genai.Transcription{Text: "open settings", Finished: true},
		},
	}
	select {
	case txt := <-transcriptCh:
		if txt != "open settings" {
			t.Fatalf("got transcript %q, want %q", txt, "open settings")
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for user transcript")
	}

	// Fatal stream exit invokes OnClosed with error.
	close(eventCh)
	select {
	case cerr := <-closedErrCh:
		if cerr == nil || !strings.Contains(cerr.Error(), "stream closed") {
			t.Fatalf("expected OnClosed(stream closed), got %v", cerr)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for OnClosed")
	}
}

func TestPointOnlyIntent(t *testing.T) {
	t.Parallel()
	pointOnly := []string{
		"point to the mute button",
		"Circle the compose icon",
		"highlight the settings gear",
		"show me where the export menu is",
		"Where is the close icon?",
		"annotate the warning banner",
		"where is the Send button?",
		"circle the Delete icon",
		"point to the Delete button",
		"show me where the Open button is",
		"highlight the Submit button",
		"highlight the send button",
		"highlight the button",
		"highlight the icon",
		"highlight it",
		"highlight that",
		"highlight where the settings icon is",
		"where is the Close button?",
		"highlight the scroll bar",
		"circle the click target",
	}
	for _, text := range pointOnly {
		if !IsPointOnlyIntent(text) {
			t.Fatalf("expected IsPointOnlyIntent(%q)=true", text)
		}
	}

	notPointOnly := []string{
		"",
		"click the mute button",
		"point to the mute button and click it",
		"where is the Send button and click it",
		"circle the Delete icon and delete it",
		"point to the Submit button and press it",
		"highlight the search field and type hello",
		"show me where settings is and open it",
		"circle the toggle and turn on dark mode",
		"where is the form and submit it",
		"point to the item and delete it",
		"circle the handle and drag it right",
		"scroll down",
		"remove all highlight",
		"remove all highlight in the document",
		"clear the highlight color",
		"change the highlight color to yellow",
		"disable syntax highlight",
		"where is the file and export it as PDF",
		"standardize the formatting across the document",
	}
	for _, text := range notPointOnly {
		if IsPointOnlyIntent(text) {
			t.Fatalf("expected IsPointOnlyIntent(%q)=false", text)
		}
	}
}

func TestPrecisionLocateHostTextLocaterAndCloudFallback(t *testing.T) {
	t.Parallel()
	mb := NewFrameMailbox()
	if _, err := mb.Update(55, 640, 360, makeTestJPEG(t, 640, 360, 0)); err != nil {
		t.Fatalf("Update: %v", err)
	}

	var cloudCalls atomic.Int32
	bridge := &fakeActionBridge{
		locate: func(_ context.Context, query string) (int, int, bool) {
			if query == "Sign In" {
				return 512, 340, true
			}
			return 0, 0, false
		},
	}

	s := &Session{
		cfg: Config{
			Mailbox:    mb,
			HostBridge: bridge,
			Settings:   protocol.DefaultSettings,
			PlannerStream: func(ctx context.Context, modelName string, contents []*genai.Content, cfg *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
				cloudCalls.Add(1)
				return func(yield func(*genai.GenerateContentResponse, error) bool) {
					yield(&genai.GenerateContentResponse{
						Candidates: []*genai.Candidate{
							{
								Content: &genai.Content{
									Parts: []*genai.Part{{Text: `{"found":true,"x":777,"y":222,"label":"Icon"}`}},
								},
							},
						},
					}, nil)
				}
			},
		},
	}

	// 1. Host OCR hit returns immediately without touching cloud planner.
	res, err := s.PrecisionLocate(context.Background(), "Sign In")
	if err != nil {
		t.Fatalf("PrecisionLocate(host hit): %v", err)
	}
	if !res.Found || res.X != 512 || res.Y != 340 || res.FrameID != 55 || res.Model != "host_ocr" {
		t.Fatalf("unexpected host_ocr LocateResult: %+v", res)
	}
	if cloudCalls.Load() != 0 {
		t.Fatalf("expected 0 cloud planner calls on host_ocr hit, got %d", cloudCalls.Load())
	}

	// 2. Host OCR miss falls back cleanly to cloud planner.
	wantPlanner := ResolvePlannerModel(protocol.DefaultSettings())
	res2, err := s.PrecisionLocate(context.Background(), "gear icon")
	if err != nil {
		t.Fatalf("PrecisionLocate(cloud fallback): %v", err)
	}
	if !res2.Found || res2.X != 777 || res2.Y != 222 || res2.Model != wantPlanner {
		t.Fatalf("unexpected cloud fallback LocateResult: %+v (want model %q)", res2, wantPlanner)
	}
	if cloudCalls.Load() != 1 {
		t.Fatalf("expected 1 cloud planner call on host_ocr miss, got %d", cloudCalls.Load())
	}
}

func TestFrameMailboxDiffThresholdAndPostActionForced(t *testing.T) {
	t.Parallel()
	mb := NewFrameMailbox()
	f1 := makeTestJPEG(t, 64, 36, 0)

	if _, err := mb.Update(1, 64, 36, f1); err != nil {
		t.Fatalf("Update(1): %v", err)
	}
	first := mb.Latest()
	mb.MarkSent(first)

	// 1. Hamming distance == 1 MUST be treated as changed (not dropped as static).
	oneBitDiff := &LatestFrame{
		FrameID: 2,
		Width:   64,
		Height:  36,
		JPEG:    first.JPEG,
		Hash:    first.Hash ^ 1,
	}
	if !mb.ShouldSend(oneBitDiff, false) {
		t.Fatal("expected Hamming distance == 1 to pass ShouldSend(force=false)")
	}

	// 2. Identical hash + identical JPEG byte size is skipped when not forced.
	sameStatic := &LatestFrame{
		FrameID: 2,
		Width:   64,
		Height:  36,
		JPEG:    first.JPEG,
		Hash:    first.Hash,
	}
	if mb.ShouldSend(sameStatic, false) {
		t.Fatal("expected identical hash & byte length to be skipped when not forced")
	}

	// 3. Same coarse DiffHash but different JPEG byte length (subtle tile spawn) passes ShouldSend.
	padded := append(append([]byte(nil), first.JPEG...), 0x00, 0x00)
	subtleDiff := &LatestFrame{
		FrameID: 3,
		Width:   64,
		Height:  36,
		JPEG:    padded,
		Hash:    first.Hash,
	}
	if !mb.ShouldSend(subtleDiff, false) {
		t.Fatal("expected changed JPEG byte length with same coarse DiffHash to pass ShouldSend")
	}

	// 4. TriggerPushAfter marks frames > minFrameID as PostActionForced even with identical hash & bytes.
	mb.TriggerPushAfter(1)
	changed, err := mb.Update(4, 64, 36, f1)
	if err != nil || !changed {
		t.Fatalf("expected PostActionForced Update(4) changed=true, got changed=%v err=%v", changed, err)
	}
	if !mb.ShouldSend(mb.Latest(), false) {
		t.Fatal("expected PostActionForced frame 4 to pass ShouldSend(force=false)")
	}
	// After MarkSent(frame 4), post-action forced state clears and next identical static frame is skipped.
	mb.MarkSent(mb.Latest())
	changed, err = mb.Update(5, 64, 36, f1)
	if err != nil || changed {
		t.Fatalf("expected post-reset static Update(5) changed=false, got changed=%v err=%v", changed, err)
	}
	if mb.ShouldSend(mb.Latest(), false) {
		t.Fatal("expected static frame 5 after MarkSent(4) to be skipped")
	}
}

type fakeCandidateLocater struct {
	candidates []TextCandidate
}

func (f fakeCandidateLocater) LocateText(context.Context, string) (int, int, bool) {
	return 0, 0, false
}

func (f fakeCandidateLocater) LocateTextCandidates(context.Context, string) (int, int, bool, []TextCandidate) {
	return 0, 0, false, f.candidates
}

func TestPrecisionLocateDisambiguatesMultiCandidateOCRWithDecisions(t *testing.T) {
	t.Parallel()
	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(
			[]byte(
				`{"answers":{"which_candidate":{"choice":"cand_1","probabilities":{"cand_0":0.04,"cand_1":0.93,"none":0.03}}}}`,
			),
		)
	}))
	defer decSrv.Close()

	mb := NewFrameMailbox()
	_, _ = mb.Update(7, 320, 200, makeTestJPEG(t, 320, 200, 1))

	s := &Session{
		clock: time.Now,
		cfg: Config{
			Mailbox: mb,
			TextLocater: fakeCandidateLocater{candidates: []TextCandidate{
				{X: 200, Y: 250, Text: "Edit", Quadrant: "top-left"},
				{X: 200, Y: 550, Text: "Edit", Quadrant: "middle-left"},
			}},
			DecisionsClient: decisions.NewClient(decisions.Config{
				APIKey:   "test-key",
				Endpoint: decSrv.URL,
			}),
			Settings: protocol.DefaultSettings,
		},
	}
	s.SetUserIntent("Click the Edit button in the Billing row")

	res, err := s.PrecisionLocate(context.Background(), "Edit button next to Billing")
	if err != nil {
		t.Fatalf("PrecisionLocate: %v", err)
	}
	if !res.Found || res.X != 200 || res.Y != 550 || res.Model != "host_ocr+decisions" {
		t.Fatalf("expected host_ocr+decisions pick (200,550), got %+v", res)
	}
}

type fakeROIOffTargetTextLocater struct {
	x, y int
}

func (f fakeROIOffTargetTextLocater) LocateText(_ context.Context, _ string) (int, int, bool) {
	return f.x, f.y, true
}

func TestPrecisionLocateROICropAndFullScreenCoordMapping(t *testing.T) {
	t.Parallel()
	mb := NewFrameMailbox()
	fullJPEG := makeTestJPEG(t, 1000, 500, 0)
	if _, err := mb.Update(42, 1000, 500, fullJPEG); err != nil {
		t.Fatalf("Update: %v", err)
	}

	var gotCropW, gotCropH int
	sess := &Session{
		cfg: Config{
			Settings: protocol.DefaultSettings,
			Mailbox:  mb,
			// OCR hit at (50, 50) is outside ROI (200,300,400,200) -> must be ignored so ROI crop runs!
			TextLocater: fakeROIOffTargetTextLocater{x: 50, y: 50},
			PlannerStream: func(_ context.Context, _ string, contents []*genai.Content, _ *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
				if len(contents) > 0 && len(contents[0].Parts) > 0 && contents[0].Parts[0].InlineData != nil {
					if cfg, err := jpeg.DecodeConfig(
						bytes.NewReader(contents[0].Parts[0].InlineData.Data),
					); err == nil {
						gotCropW = cfg.Width
						gotCropH = cfg.Height
					}
				}
				return func(yield func(*genai.GenerateContentResponse, error) bool) {
					yield(&genai.GenerateContentResponse{
						Candidates: []*genai.Candidate{{
							Content: &genai.Content{
								Parts: []*genai.Part{genai.NewPartFromText(`{"x": 500, "y": 250}`)},
							},
						}},
					}, nil)
				}
			},
		},
	}

	// ROI: x=200..600 (400px wide), y=300..500 (100px tall on 1000x500 frame).
	// ROI-local (500, 250) -> full-screen x = 200 + 0.5*400 = 400, y = 300 + 0.25*200 = 350!
	res, err := sess.PrecisionLocateWithROI(context.Background(), "Tiny gear icon", &PrecisionLocateROI{
		X: 200, Y: 300, W: 400, H: 200,
	})
	if err != nil {
		t.Fatalf("PrecisionLocateWithROI: %v", err)
	}
	if !res.Found {
		t.Fatalf("expected Found=true, got %+v", res)
	}
	if gotCropW != 400 || gotCropH != 100 {
		t.Fatalf("expected cropped ROI JPEG 400x100, got %dx%d", gotCropW, gotCropH)
	}
	if res.X != 400 || res.Y != 350 {
		t.Fatalf("expected full-screen mapped coords (400, 350), got (%d, %d)", res.X, res.Y)
	}
}

func TestFrameMailboxHasFrame(t *testing.T) {
	t.Parallel()
	var nilMB *FrameMailbox
	if nilMB.HasFrame() {
		t.Fatal("expected nil FrameMailbox.HasFrame() == false")
	}
	mb := NewFrameMailbox()
	if mb.HasFrame() {
		t.Fatal("expected empty FrameMailbox.HasFrame() == false")
	}
	if _, err := mb.Update(1, 160, 100, makeTestJPEG(t, 160, 100, 1)); err != nil {
		t.Fatalf("Update: %v", err)
	}
	if !mb.HasFrame() {
		t.Fatal("expected FrameMailbox.HasFrame() == true after Update")
	}
}

func TestReactiveProactiveDirectiveForFrameSeam(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var (
		gotDirective string
		gotDeep      bool
		gotFrameID   int64
		acceptNext   = true
		legacyCalls  int
	)
	sess, err := Start(ctx, Config{
		FastHandsMode: true,
		FrameInterval: time.Hour,
		TimerTick:     time.Hour,
		OnProactiveDirective: func(string, bool) {
			legacyCalls++
		},
		OnProactiveDirectiveForFrame: func(directive string, deep bool, frameID int64) bool {
			gotDirective = directive
			gotDeep = deep
			gotFrameID = frameID
			return acceptNext
		},
		LiveStarter: func(lctx context.Context, _ agent.Agent, _ agent.LiveRunConfig) (agent.LiveSession, iter.Seq2[*session.Event, error], error) {
			return &fakeLiveSession{}, func(func(*session.Event, error) bool) { <-lctx.Done() }, nil
		},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = sess.Close() }()

	if err := sess.dispatchProactiveFunnelStepForFrame(ctx, 0, "Click Accept at (500, 600)", true, 42); err != nil {
		t.Fatalf("dispatchProactiveFunnelStepForFrame accepted: %v", err)
	}
	if legacyCalls != 0 {
		t.Fatalf("expected OnProactiveDirectiveForFrame preferred over legacy callback, legacyCalls=%d", legacyCalls)
	}
	if gotFrameID != 42 || !gotDeep || !strings.Contains(gotDirective, "Click Accept at (500, 600)") {
		t.Fatalf("unexpected callback args: dir=%q deep=%v frameID=%d", gotDirective, gotDeep, gotFrameID)
	}

	acceptNext = false
	err = sess.dispatchProactiveFunnelStepForFrame(ctx, 0, "Click Retry at (400, 500)", false, 43)
	if !errors.Is(err, ErrProactiveDirectiveRejected) {
		t.Fatalf("expected ErrProactiveDirectiveRejected when callback returns false, got %v", err)
	}

	// Backward compatibility: fallback to OnProactiveDirective when OnProactiveDirectiveForFrame is nil.
	sess.cfg.OnProactiveDirectiveForFrame = nil
	if err := sess.dispatchProactiveFunnelStep(ctx, 0, "Fallback directive", false); err != nil {
		t.Fatalf("dispatchProactiveFunnelStep fallback: %v", err)
	}
	if legacyCalls != 1 {
		t.Fatalf("expected legacy OnProactiveDirective fallback called once, got %d", legacyCalls)
	}
}

func TestPartialVoiceStopForwardsWithoutTeardownOrBlocking(t *testing.T) {
	t.Parallel()

	eventCh := make(chan *session.Event, 8)
	type trItem struct {
		role  string
		text  string
		final bool
	}
	trCh := make(chan trItem, 8)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sess, err := Start(ctx, Config{
		FastHandsMode: true,
		FrameInterval: time.Hour,
		TimerTick:     time.Hour,
		OnTranscript: func(role, text string, final bool) {
			trCh <- trItem{role: role, text: text, final: final}
		},
		LiveStarter: func(lctx context.Context, _ agent.Agent, _ agent.LiveRunConfig) (agent.LiveSession, iter.Seq2[*session.Event, error], error) {
			seq := func(yield func(*session.Event, error) bool) {
				for {
					select {
					case <-lctx.Done():
						return
					case ev, ok := <-eventCh:
						if !ok || !yield(ev, nil) {
							return
						}
					}
				}
			}
			return &fakeLiveSession{}, seq, nil
		},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = sess.Close() }()

	// Partial "Stop" must forward to OnTranscript immediately without closing the Live session.
	eventCh <- &session.Event{LLMResponse: model.LLMResponse{
		InputTranscription: &genai.Transcription{Text: "Stop", Finished: false},
	}}
	select {
	case got := <-trCh:
		if got.role != "user" || got.text != "Stop" || got.final {
			t.Fatalf("unexpected partial stop transcript: %+v", got)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for partial stop OnTranscript")
	}

	sess.mu.RLock()
	closedAfterPartial := sess.closed
	sess.mu.RUnlock()
	if closedAfterPartial {
		t.Fatal("partial voice stop must NOT tear down the Live session")
	}
}

type fakeAdvisorTextLocater struct {
	x, y int
	ok   bool
}

func (f fakeAdvisorTextLocater) LocateText(_ context.Context, _ string) (int, int, bool) {
	return f.x, f.y, f.ok
}

func TestNewGenAIClientMissingCredentialsReturnsFriendlyError(t *testing.T) {
	t.Parallel()
	_, err := NewGenAIClient(context.Background(), &genai.ClientConfig{
		Backend:  genai.BackendVertexAI,
		Location: "global",
	})
	if err == nil {
		t.Fatal("expected error when Vertex AI project and API key are both empty")
	}
	msg := err.Error()
	if !strings.Contains(msg, "GEMINI_API_KEY") || !strings.Contains(msg, "GOOGLE_CLOUD_PROJECT") {
		t.Fatalf("expected actionable credentials error, got %q", msg)
	}
	if strings.Contains(msg, "ClientConfig:") {
		t.Fatalf("expected friendly error without raw ClientConfig struct dump, got %q", msg)
	}
	if kind := classifyRecoveryErrorClass(err); kind != "configuration error" {
		t.Fatalf("classifyRecoveryErrorClass = %q, want configuration error", kind)
	}
}

func TestFrameMailboxUpdateWithMetaPrecomputedHashSkipsJPEGDecode(t *testing.T) {
	t.Parallel()

	mb := NewFrameMailbox()
	jpegA := makeTestJPEG(t, 128, 96, 0)
	jpegB := makeTestJPEG(t, 128, 96, 1)

	const hashA uint64 = 0x1111222233334444
	const hashB uint64 = 0x9999aaaabbbbcccc

	changed, err := mb.UpdateWithMeta(1, 128, 96, jpegA, FrameUpdateMeta{
		DiffHash:    hashA,
		HasDiffHash: true,
	})
	if err != nil || !changed {
		t.Fatalf("first UpdateWithMeta = (%v, %v), want (true, nil)", changed, err)
	}
	latest := mb.Latest()
	if latest == nil || latest.Hash != hashA {
		t.Fatalf("expected latest.Hash=%016x, got %+v", hashA, latest)
	}
	if _, _, ok := latest.Decoded.CachedBounds(); ok {
		t.Fatal("expected UpdateWithMeta with HasDiffHash=true to skip eager jpeg.Decode")
	}

	// Distinct hash reports changed=true and still skips eager decode.
	changed, err = mb.UpdateWithMeta(2, 128, 96, jpegB, FrameUpdateMeta{
		DiffHash:    hashB,
		HasDiffHash: true,
	})
	if err != nil || !changed {
		t.Fatalf("second UpdateWithMeta = (%v, %v), want (true, nil)", changed, err)
	}
	latest = mb.Latest()
	if latest == nil || latest.Hash != hashB {
		t.Fatalf("expected latest.Hash=%016x, got %+v", hashB, latest)
	}
	if _, _, ok := latest.Decoded.CachedBounds(); ok {
		t.Fatal("expected second UpdateWithMeta with HasDiffHash=true to skip eager jpeg.Decode")
	}

	// Corrupt JPEG must still be rejected even when HasDiffHash=true.
	if _, err := mb.UpdateWithMeta(3, 128, 96, []byte{0xff, 0xd8, 0xff, 0x01, 0x02}, FrameUpdateMeta{
		DiffHash:    0xdeadbeef,
		HasDiffHash: true,
	}); err == nil {
		t.Fatal("expected error for corrupt JPEG with HasDiffHash=true")
	}
}
