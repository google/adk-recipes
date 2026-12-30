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
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"iter"
	"log"
	"math/rand/v2"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/genai"

	"github.com/google/adk-recipes/core/go/computer-use/internal/decisions"
	"github.com/google/adk-recipes/core/go/computer-use/internal/jscanvas"
	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/core/go/computer-use/internal/recorder"
)

const (
	// DefaultComplexModel is the flagship synchronous Hands, Supervisor,
	// Planner, and Background Advisor model (gemini-helium).
	DefaultComplexModel = "gemini-helium"
	// DefaultRescueModel is the default once-per-turn rescue actor model (gemini-4-neon).
	DefaultRescueModel = "gemini-4-neon"
	// FlashLiteMiddleModel is the Tier-1 0-thought fast generative middle
	// actor used on simple non-deep turns before sticky escalation to DefaultComplexModel.
	FlashLiteMiddleModel = "gemini-3.5-flash-lite"
	// DefaultFastModel aliases DefaultComplexModel (4-model core runtime:
	// gemini-transcribe-live-1, gemini-decision-2, gemini-3.5-flash-lite, gemini-helium).
	DefaultFastModel = DefaultComplexModel
	// ComplexFallbackModel aliases DefaultComplexModel for same-model retry
	// on an alternate warmed HTTP/2 lane (zero cross-model KV cache flush).
	ComplexFallbackModel = DefaultComplexModel
	// DefaultSTTModel is the dedicated fast Gemini speech transcription model
	// (Gemini Transcribe 1: ~600ms, smart cleanup, en-US & custom vocabulary).
	DefaultSTTModel = "gemini-transcribe-1"

	plannerHedgeDelay                     = 2200 * time.Millisecond
	plannerComplexHedgeDelay              = 4500 * time.Millisecond
	plannerCappedHedgeDelay               = 4500 * time.Millisecond
	plannerVetoEscalatedComplexHedgeDelay = 9500 * time.Millisecond
	plannerHedgeGrace                     = 800 * time.Millisecond
	plannerMaxParallelLanes               = 5
	plannerPrewarmCooldown                = 30 * time.Second
	plannerPrewarmTimeout                 = 2 * time.Second
	plannerFallbackStepTimeout            = 15 * time.Second
	plannerComplexOverloadCooldown        = 60 * time.Second
	plannerRecoveryBackoff                = 150 * time.Millisecond
	plannerMaxStepRecoveries              = 2
	plannerSTTTimeout                     = 6 * time.Second
	plannerShadowDisagreementRadius       = 10
	plannerShadowMajorMismatchRadius      = 40
	plannerShadowSevereMismatchRadius     = 120
	plannerShadowVerifyTimeout            = 5 * time.Second
)

// EncodePCM16ToWAV wraps 16 kHz signed 16-bit little-endian mono PCM bytes into
// a valid 44-byte RIFF/WAVE payload ready for audio/wav multimodal input.
func EncodePCM16ToWAV(pcm16k []byte) []byte {
	const (
		sampleRate    = uint32(16000)
		numChannels   = uint16(1)
		bitsPerSample = uint16(16)
		byteRate      = sampleRate * uint32(numChannels) * uint32(bitsPerSample/8)
		blockAlign    = numChannels * (bitsPerSample / 8)
	)
	dataLen := uint32(len(pcm16k))
	out := make([]byte, 44+len(pcm16k))
	copy(out[0:4], "RIFF")
	binary.LittleEndian.PutUint32(out[4:8], 36+dataLen)
	copy(out[8:12], "WAVE")
	copy(out[12:16], "fmt ")
	binary.LittleEndian.PutUint32(out[16:20], 16)
	binary.LittleEndian.PutUint16(out[20:22], 1) // PCM
	binary.LittleEndian.PutUint16(out[22:24], numChannels)
	binary.LittleEndian.PutUint32(out[24:28], sampleRate)
	binary.LittleEndian.PutUint32(out[28:32], byteRate)
	binary.LittleEndian.PutUint16(out[32:34], blockAlign)
	binary.LittleEndian.PutUint16(out[34:36], bitsPerSample)
	copy(out[36:40], "data")
	binary.LittleEndian.PutUint32(out[40:44], dataLen)
	copy(out[44:], pcm16k)
	return out
}

func (r *Planner) emitUsage(model string, u *genai.GenerateContentResponseUsageMetadata) {
	if r == nil || u == nil || r.cfg.OnUsage == nil {
		return
	}
	r.cfg.OnUsage(model, u)
}

// ResolveFastModel selects the fast Tier-2 agent model (default: gemini-helium).
func ResolveFastModel(settings protocol.Settings) string {
	if m := strings.TrimSpace(os.Getenv("ADK_COMPUTER_USE_MODEL")); m != "" {
		return m
	}
	if m := strings.TrimSpace(settings.PlannerModel); m != "" {
		return m
	}
	if m := strings.TrimSpace(os.Getenv("ADK_COMPUTER_USE_PLANNER_MODEL")); m != "" {
		return m
	}
	return ResolveComplexModel()
}

// ResolveComplexModel selects the escalated synchronous Hands model
// for complex/iterative multi-step tasks and mid-turn recovery (default: gemini-helium).
func ResolveComplexModel() string {
	if m := strings.TrimSpace(os.Getenv("ADK_COMPUTER_USE_COMPLEX_MODEL")); m != "" {
		return m
	}
	return DefaultComplexModel
}

// ResolveServiceTier selects the Gemini API service tier for AI Studio calls
// (default: priority, overridable via ADK_COMPUTER_USE_SERVICE_TIER).
func ResolveServiceTier() genai.ServiceTier {
	return genai.ServiceTier(decisions.ResolveServiceTierName())
}

func isVertexBackendEnv() bool {
	backend, _, _, err := resolveBackend(protocol.Settings{})
	return err == nil && backend == genai.BackendVertexAI
}

// FlashLiteMiddleEnabled reports whether the gemini-3.5-flash-lite 0-thought
// middle actor is enabled (default ON; disable via ADK_COMPUTER_USE_FLASH_LITE_MIDDLE=0).
func FlashLiteMiddleEnabled() bool {
	return flashLiteMiddleEnabled()
}

// flashLiteMiddleEnabled reports whether the gemini-3.5-flash-lite 0-thought
// middle actor is enabled (default ON; disable via ADK_COMPUTER_USE_FLASH_LITE_MIDDLE=0).
func flashLiteMiddleEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("ADK_COMPUTER_USE_FLASH_LITE_MIDDLE"))) {
	case "0", "false", "off", "no":
		return false
	default:
		return true
	}
}

type parallelRaceSchedule struct {
	nPrimary   int
	hedgeDelay time.Duration
}

// resolveParallelRaceSchedule enforces the universal <= 2 race-lane cap
// (1 primary lane + at most 1 late rescue hedge >= 4.5s for Helium or 2.2s for
// Flash-Lite; no tail_hedge, no wave3, no buffered backup).
func (r *Planner) resolveParallelRaceSchedule(
	primaryModel string,
	dualFire plannerDualFireOpts,
	baseHedgeDelay time.Duration,
	canHedge bool,
) parallelRaceSchedule {
	sched := parallelRaceSchedule{
		nPrimary:   1,
		hedgeDelay: baseHedgeDelay,
	}
	if !canHedge {
		return sched
	}
	if !isFastTierModel(primaryModel) && r.ttftTimeout <= 0 && sched.hedgeDelay > 0 &&
		sched.hedgeDelay < plannerCappedHedgeDelay {
		sched.hedgeDelay = plannerCappedHedgeDelay
	}
	sched.hedgeDelay = r.vetoEscalatedHedgeDelay(
		primaryModel,
		sched.hedgeDelay,
		dualFire.VetoEscalated,
		dualFire.ThinkingLevel,
	)
	return sched
}

// serviceTierForBackend resolves the safe ServiceTier for backend. Vertex AI
// rejects service_tier with HTTP 400 and uses Priority PayGo headers instead,
// so Vertex always returns "" even if ADK_COMPUTER_USE_SERVICE_TIER is set.
func serviceTierForBackend(backend genai.Backend) genai.ServiceTier {
	if backend == genai.BackendVertexAI {
		return ""
	}
	return ResolveServiceTier()
}

// serviceTierForSettings resolves the safe ServiceTier for settings.
func serviceTierForSettings(settings protocol.Settings) genai.ServiceTier {
	backend, _, _, err := resolveBackend(settings)
	if err == nil && backend == genai.BackendVertexAI {
		return ""
	}
	return ResolveServiceTier()
}

// serviceTierForModel resolves the safe, lowest-latency ServiceTier from env.
// Vertex AI endpoints always omit service_tier; AI Studio calls use
// ResolveServiceTier().
func serviceTierForModel(_ string) genai.ServiceTier {
	return serviceTierForSettings(protocol.Settings{})
}

func (r *Planner) serviceTierForModel(_ string) genai.ServiceTier {
	if r != nil && r.cfg.GenAIClient != nil {
		return serviceTierForBackend(r.cfg.GenAIClient.ClientConfig().Backend)
	}
	if r != nil && r.cfg.Settings != nil {
		return serviceTierForSettings(r.cfg.Settings())
	}
	return serviceTierForSettings(protocol.Settings{})
}

func (s *Session) serviceTierForModel(_ string) genai.ServiceTier {
	if s != nil && s.cfg.GenAIClient != nil {
		return serviceTierForBackend(s.cfg.GenAIClient.ClientConfig().Backend)
	}
	if s != nil && s.cfg.Settings != nil {
		return serviceTierForSettings(s.cfg.Settings())
	}
	return serviceTierForSettings(protocol.Settings{})
}

// ResolveSupervisorModel selects the asynchronous Parallel Supervisor model
// for background quality & completion auditing (default: gemini-helium).
func ResolveSupervisorModel() string {
	if m := strings.TrimSpace(os.Getenv("ADK_COMPUTER_USE_SUPERVISOR_MODEL")); m != "" {
		return m
	}
	return DefaultComplexModel
}

// ResolveEscalationModel selects the rescue actor model (default: gemini-4-neon;
// set ADK_COMPUTER_USE_ESCALATION_MODEL to "off", "none", "0", or "false" to disable).
func ResolveEscalationModel() string {
	m := strings.TrimSpace(os.Getenv("ADK_COMPUTER_USE_ESCALATION_MODEL"))
	if m == "" {
		return DefaultRescueModel
	}
	switch strings.ToLower(m) {
	case "off", "none", "0", "false":
		return ""
	default:
		return m
	}
}

func hasExplicitPlannerModelOverride(settings protocol.Settings) bool {
	if strings.TrimSpace(os.Getenv("ADK_COMPUTER_USE_MODEL")) != "" {
		return true
	}
	if m := strings.TrimSpace(settings.PlannerModel); m != "" && !strings.EqualFold(m, DefaultPlannerModel) {
		return true
	}
	return false
}

func hasExplicitPlannerModelEnvOverride() bool {
	m := strings.TrimSpace(os.Getenv("ADK_COMPUTER_USE_PLANNER_MODEL"))
	return m != "" && !strings.EqualFold(m, DefaultPlannerModel)
}

func supportsMinimalThinkingModel(modelName string) bool {
	low := strings.ToLower(strings.TrimSpace(modelName))
	return strings.Contains(low, "flash-lite") || strings.Contains(low, "helium")
}

func thinkingLevelForPlannerModel(modelName string) genai.ThinkingLevel {
	if supportsMinimalThinkingModel(modelName) {
		return genai.ThinkingLevelMinimal
	}
	return genai.ThinkingLevelLow
}

func thinkingLevelForPlannerTurn(modelName string, deepReasoning bool) genai.ThinkingLevel {
	// Always use ThinkingLevelMinimal on gemini-3.5-flash-lite and gemini-helium
	// (paired with MediaResolutionHigh on deepReasoning for crisp icon grounding).
	_ = deepReasoning
	return thinkingLevelForPlannerModel(modelName)
}

// isFastTierModel reports whether modelName is an explicit flash-lite override
// (distinct from complex-tier gemini-helium / gemini-4-neon models).
func isFastTierModel(modelName string) bool {
	m := strings.TrimSpace(modelName)
	if m == "" || isComplexTierModel(m) {
		return false
	}
	return strings.Contains(strings.ToLower(m), "flash-lite")
}

// isNeonModel reports whether modelName belongs to the gemini-4-neon reasoning family.
func isNeonModel(modelName string) bool {
	return strings.Contains(strings.ToLower(strings.TrimSpace(modelName)), "neon")
}

var planner429RetryBaseDelays = []time.Duration{
	1500 * time.Millisecond,
	3500 * time.Millisecond,
	7000 * time.Millisecond,
}

func jittered429BackoffDelay(base time.Duration) time.Duration {
	if base <= 0 {
		return 0
	}
	spread := base / 5
	if spread <= 0 {
		return base
	}
	offset := rand.Int64N(int64(spread)*2+1) - int64(spread)
	return base + time.Duration(offset)
}

func (r *Planner) sleep429Backoff(ctx context.Context, delay time.Duration) error {
	if r != nil && r.rateLimit429SleepFn != nil {
		return r.rateLimit429SleepFn(ctx, delay)
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// isComplexTierModel reports whether modelName is the configured complex-tier
// planner/actor model (respecting ADK_COMPUTER_USE_COMPLEX_MODEL / ResolveComplexModel).
func isComplexTierModel(modelName string) bool {
	m := strings.TrimSpace(modelName)
	if m == "" {
		return false
	}
	if strings.EqualFold(m, DefaultComplexModel) || strings.EqualFold(m, ResolveComplexModel()) {
		return true
	}
	low := strings.ToLower(m)
	return strings.Contains(low, "helium") || strings.Contains(low, "neon")
}

// resolveDeepThinkingLevel selects the ThinkingLevel for deep>=0.90 complex-tier
// turns (default LOW; override via ADK_COMPUTER_USE_DEEP_THINKING=low|medium|high).
func resolveDeepThinkingLevel() genai.ThinkingLevel {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("ADK_COMPUTER_USE_DEEP_THINKING"))) {
	case "medium":
		return genai.ThinkingLevelMedium
	case "high":
		return genai.ThinkingLevelHigh
	default:
		return genai.ThinkingLevelLow
	}
}

func thinkingLevelForPlannerStep(
	modelName string,
	deepReasoning bool,
	highDeep bool,
	didSuperBatch bool,
	hadTrouble bool,
	step int,
) genai.ThinkingLevel {
	// Pin ThinkingLevel strictly per turn so Position #1 of Gemini 4's implicit
	// KV cache never invalidates mid-turn (eliminates 4k-10k uncached re-prefills).
	_ = didSuperBatch
	_ = step
	if supportsMinimalThinkingModel(modelName) {
		if isFastTierModel(modelName) {
			return genai.ThinkingLevelMinimal
		}
		if isComplexTierModel(modelName) && deepReasoning && highDeep {
			return resolveDeepThinkingLevel()
		}
		if isComplexTierModel(modelName) && !deepReasoning {
			return genai.ThinkingLevelMinimal
		}
		return genai.ThinkingLevelMinimal
	}
	return thinkingLevelForPlannerTurn(modelName, deepReasoning)
}

func thinkingLevelForPlannerStepWithMissingToken(
	modelName string,
	deepReasoning, analytical, didSuperBatch, hadTrouble, _ bool,
	step int,
) genai.ThinkingLevel {
	return thinkingLevelForPlannerStep(modelName, deepReasoning, analytical, didSuperBatch, hadTrouble, step)
}

// thinkingLevelForShellDeepReasoningStep applies tiered deliberation for
// complex-tier models (gemini-helium) on EnableRunShell + DeepReasoning turns:
//   - Step 0: ThinkingLevelHigh (initial multi-deliverable planning & constraint decomposition),
//   - Post-rich-run_shell (caller-gated >=3 steps apart) or post-supervisor-veto: ThinkingLevelMedium,
//   - All other steps: ThinkingLevelLow (never Minimal on multi-constraint OSWorld 2.1 steps).
//
// Non-shell desktop/game turns retain their fast ThinkingLevelMinimal / ThinkingLevelLow defaults unchanged.
func thinkingLevelForShellDeepReasoningStep(
	modelName string,
	enableRunShell bool,
	deepReasoning bool,
	analytical bool,
	didSuperBatch bool,
	hadTrouble bool,
	missingVersionedToken bool,
	prevStepRichShellOutput bool,
	postSupervisorVeto bool,
	step int,
) genai.ThinkingLevel {
	if enableRunShell && deepReasoning && isComplexTierModel(modelName) {
		if step == 0 {
			return genai.ThinkingLevelHigh
		}
		if prevStepRichShellOutput || postSupervisorVeto {
			return genai.ThinkingLevelMedium
		}
		return genai.ThinkingLevelLow
	}
	return thinkingLevelForPlannerStepWithMissingToken(
		modelName,
		deepReasoning,
		analytical,
		didSuperBatch,
		hadTrouble,
		missingVersionedToken,
		step,
	)
}

func thinkingLevelFromConfig(cfg *genai.GenerateContentConfig) genai.ThinkingLevel {
	if cfg == nil || cfg.ThinkingConfig == nil {
		return ""
	}
	return cfg.ThinkingConfig.ThinkingLevel
}

func isHighThinkingConfig(cfg *genai.GenerateContentConfig) bool {
	return thinkingLevelFromConfig(cfg) == genai.ThinkingLevelHigh
}

func isDeepThinkingConfig(cfg *genai.GenerateContentConfig) bool {
	tl := thinkingLevelFromConfig(cfg)
	return tl == genai.ThinkingLevelMedium || tl == genai.ThinkingLevelHigh
}

func mediaResolutionForPlannerTurn(modelName string, deepReasoning bool) genai.MediaResolution {
	// Pair MediaResolutionHigh with flash-lite and gemini-helium on DeepReasoning turns.
	if deepReasoning && (supportsMinimalThinkingModel(modelName) || isComplexTierModel(modelName)) {
		return genai.MediaResolutionHigh
	}
	return genai.MediaResolutionMedium
}

var errSpeculativeTTFTHedge = errors.New("speculative ttft hedge")

func cloneDefaultHTTPTransport() *http.Transport {
	if dt, ok := http.DefaultTransport.(*http.Transport); ok && dt != nil {
		return dt.Clone()
	}
	return &http.Transport{
		ForceAttemptHTTP2: true,
	}
}

var errEmptyModelStream = errors.New("empty model stream (0 parts)")

type emptyModelStreamError struct {
	FinishReason genai.FinishReason
}

func (e emptyModelStreamError) Error() string {
	if e.FinishReason != "" {
		return fmt.Sprintf("%s (finish_reason=%s)", errEmptyModelStream.Error(), e.FinishReason)
	}
	return errEmptyModelStream.Error()
}

func (e emptyModelStreamError) Unwrap() error {
	return errEmptyModelStream
}

func wrapEmptyModelStreamError(fr genai.FinishReason) error {
	if fr == "" {
		return errEmptyModelStream
	}
	return emptyModelStreamError{FinishReason: fr}
}

func finishReasonFromEmptyStreamErr(err error) genai.FinishReason {
	var e emptyModelStreamError
	if errors.As(err, &e) {
		return e.FinishReason
	}
	return ""
}

func isDeterministicEmptyStreamReason(err error) bool {
	if !errors.Is(err, errEmptyModelStream) {
		return false
	}
	switch finishReasonFromEmptyStreamErr(err) {
	case genai.FinishReasonMaxTokens,
		genai.FinishReasonSafety,
		genai.FinishReasonRecitation,
		genai.FinishReasonProhibitedContent,
		genai.FinishReasonBlocklist,
		genai.FinishReasonSPII:
		return true
	default:
		return false
	}
}

func fallbackStepTimeout(
	model string,
	baseStepTimeout time.Duration,
	cfg *genai.GenerateContentConfig,
	turnDeadline time.Time,
) time.Duration {
	if baseStepTimeout <= 0 {
		baseStepTimeout = plannerFallbackStepTimeout
	}
	timeout := stepTimeoutForTurnStep(model, baseStepTimeout, cfg)
	if !turnDeadline.IsZero() {
		rem := time.Until(turnDeadline)
		if rem <= 0 {
			return 0
		}
		if rem < timeout {
			timeout = rem
		}
	}
	return timeout
}

func isRateLimit429Error(err error) bool {
	if err == nil {
		return false
	}
	low := strings.ToLower(err.Error())
	return strings.Contains(low, "429") || strings.Contains(low, "resource_exhausted")
}

func cloneGenCfgForLane(cfg *genai.GenerateContentConfig) *genai.GenerateContentConfig {
	if cfg == nil {
		return nil
	}
	cp := *cfg
	if cfg.SystemInstruction != nil {
		si := *cfg.SystemInstruction
		if si.Role == "" {
			si.Role = genai.RoleUser
		}
		cp.SystemInstruction = &si
	}
	if cfg.ThinkingConfig != nil {
		tc := *cfg.ThinkingConfig
		cp.ThinkingConfig = &tc
	}
	return &cp
}

func cloneContentsForLane(contents []*genai.Content) []*genai.Content {
	if len(contents) == 0 {
		return nil
	}
	out := make([]*genai.Content, len(contents))
	for i, c := range contents {
		if c == nil {
			continue
		}
		cp := *c
		if len(c.Parts) > 0 {
			cp.Parts = append([]*genai.Part(nil), c.Parts...)
		} else {
			cp.Parts = nil
		}
		if cp.Role == "" {
			cp.Role = genai.RoleUser
		}
		out[i] = &cp
	}
	return out
}

func configHasComputerUse(cfg *genai.GenerateContentConfig) bool {
	if cfg == nil {
		return false
	}
	for _, t := range cfg.Tools {
		if t != nil && t.ComputerUse != nil {
			return true
		}
	}
	return false
}

// normalizeContentsForHeliumWithCU adapts multi-turn tool-call contents for
// Vertex AI gemini-helium's strict Turn-2 validator and, when seedVertexCU is
// true (Vertex AI native ComputerUse), additionally converts any
// non-FunctionResponse RoleUser turn that carries inline image bytes (such as Turn 0)
// into a synthetic take_screenshot FunctionCall/FunctionResponse triplet so Vertex
// accepts the initial screenshot on the very first call with zero extra round-trip.
func normalizeContentsForHeliumWithCU(contents []*genai.Content, seedVertexCU bool) []*genai.Content {
	if len(contents) == 0 {
		return nil
	}
	out := make([]*genai.Content, 0, len(contents)+2)
	for _, c := range contents {
		if c == nil {
			continue
		}
		cp := &genai.Content{Role: c.Role}
		if c.Role == genai.RoleModel {
			parts := make([]*genai.Part, 0, len(c.Parts))
			for _, p := range c.Parts {
				if p == nil {
					continue
				}
				pc := *p
				if pc.FunctionCall != nil && len(pc.ThoughtSignature) == 0 {
					pc.ThoughtSignature = []byte("skip_thought_signature_validator")
				}
				parts = append(parts, &pc)
			}
			cp.Parts = parts
			out = append(out, cp)
			continue
		}
		if c.Role == genai.RoleUser && contentHasFunctionResponse(c) {
			var (
				fnParts     []*genai.Part
				extraImages []*genai.FunctionResponsePart
				extraTexts  []string
			)
			for _, p := range c.Parts {
				if p == nil {
					continue
				}
				if p.FunctionResponse != nil {
					frCopy := *p.FunctionResponse
					if p.FunctionResponse.Response != nil {
						respCopy := make(map[string]any, len(p.FunctionResponse.Response)+1)
						for k, v := range p.FunctionResponse.Response {
							respCopy[k] = v
						}
						frCopy.Response = respCopy
					} else {
						frCopy.Response = map[string]any{}
					}
					if len(p.FunctionResponse.Parts) > 0 {
						frCopy.Parts = append([]*genai.FunctionResponsePart(nil), p.FunctionResponse.Parts...)
					}
					fnParts = append(fnParts, &genai.Part{FunctionResponse: &frCopy})
				} else if p.InlineData != nil && len(p.InlineData.Data) > 0 {
					extraImages = append(
						extraImages,
						genai.NewFunctionResponsePartFromBytes(p.InlineData.Data, p.InlineData.MIMEType),
					)
				} else if t := strings.TrimSpace(p.Text); t != "" && t != olderFrameOmitted {
					extraTexts = append(extraTexts, t)
				}
			}
			if len(fnParts) > 0 {
				lastFR := fnParts[len(fnParts)-1].FunctionResponse
				if len(extraImages) > 0 {
					lastFR.Parts = append(lastFR.Parts, extraImages...)
				}
				if len(extraTexts) > 0 {
					lastFR.Response["screen_context"] = strings.Join(extraTexts, "\n")
				}
				cp.Parts = fnParts
				out = append(out, cp)
				continue
			}
		}
		if seedVertexCU && c.Role == genai.RoleUser {
			var (
				nonImageParts []*genai.Part
				cuImages      []*genai.FunctionResponsePart
			)
			for _, p := range c.Parts {
				if p == nil {
					continue
				}
				if p.InlineData != nil && len(p.InlineData.Data) > 0 &&
					strings.HasPrefix(strings.ToLower(p.InlineData.MIMEType), "image/") {
					cuImages = append(
						cuImages,
						genai.NewFunctionResponsePartFromBytes(p.InlineData.Data, p.InlineData.MIMEType),
					)
				} else {
					nonImageParts = append(nonImageParts, p)
				}
			}
			if len(cuImages) > 0 {
				if len(nonImageParts) == 0 {
					nonImageParts = []*genai.Part{genai.NewPartFromText("Inspect the current screen and continue.")}
				}
				out = append(out,
					&genai.Content{Role: genai.RoleUser, Parts: nonImageParts},
					&genai.Content{
						Role: genai.RoleModel,
						Parts: []*genai.Part{{
							FunctionCall:     &genai.FunctionCall{Name: "take_screenshot", Args: map[string]any{}},
							ThoughtSignature: []byte("skip_thought_signature_validator"),
						}},
					},
					&genai.Content{
						Role: genai.RoleUser,
						Parts: []*genai.Part{{
							FunctionResponse: &genai.FunctionResponse{
								Name:     "take_screenshot",
								Response: map[string]any{"status": "ok"},
								Parts:    cuImages,
							},
						}},
					},
				)
				continue
			}
		}
		cp.Parts = c.Parts
		out = append(out, cp)
	}
	return out
}

// ResetClients drops cached GenAI clients and prefix cache entries so
// subsequent turns pick up updated backend, project, location, or API key
// settings without restarting the server.
func (r *Planner) ResetClients() {
	if r == nil {
		return
	}
	r.clientMu.Lock()
	r.client = nil
	r.transcribeClient = nil
	for i := range r.lanePool {
		r.lanePool[i] = nil
		r.laneHTTP[i] = nil
	}
	r.clientMu.Unlock()

	r.prefixCache.mu.Lock()
	r.prefixCache.entries = nil
	r.prefixCache.mu.Unlock()
}

func (r *Planner) getClient(ctx context.Context) (*genai.Client, error) {
	return r.getLaneClient(ctx, 0)
}

func (r *Planner) getTranscribeClient(ctx context.Context) (*genai.Client, error) {
	if r.cfg.GenAIClient != nil {
		return r.cfg.GenAIClient, nil
	}
	r.clientMu.Lock()
	if c := r.transcribeClient; c != nil {
		r.clientMu.Unlock()
		return c, nil
	}
	r.clientMu.Unlock()

	cc, err := ResolveTranscribeClientConfig(r.cfg.Settings())
	if err != nil {
		return nil, err
	}
	c, err := NewGenAIClient(ctx, cc)
	if err != nil {
		return nil, err
	}
	r.clientMu.Lock()
	if r.transcribeClient == nil {
		r.transcribeClient = c
	} else {
		c = r.transcribeClient
	}
	r.clientMu.Unlock()
	return c, nil
}

func (r *Planner) getLaneClient(ctx context.Context, lane int) (*genai.Client, error) {
	idx := lane % plannerMaxParallelLanes
	if idx < 0 {
		idx += plannerMaxParallelLanes
	}
	if r.cfg.GenAIClient != nil {
		return r.cfg.GenAIClient, nil
	}
	r.clientMu.Lock()
	if c := r.lanePool[idx]; c != nil {
		r.clientMu.Unlock()
		return c, nil
	}
	if idx == 0 && r.client != nil {
		c := r.client
		r.lanePool[0] = c
		r.clientMu.Unlock()
		return c, nil
	}
	r.clientMu.Unlock()

	cc, err := ResolvePlannerClientConfig(r.cfg.Settings())
	if err != nil {
		return nil, err
	}
	cc = ApplyVertexPriorityClientConfig(cc)
	// Give every lane its own cloned http.Transport so Lanes 0..4 maintain
	// completely independent TCP/TLS/HTTP2 connections (eliminating head-of-line
	// blocking on a single multiplexed socket).
	cc.HTTPClient = &http.Client{Transport: cloneDefaultHTTPTransport()}
	if cc.Backend == genai.BackendVertexAI && cc.APIKey == "" {
		if err := cc.UseDefaultCredentials(); err != nil {
			return nil, fmt.Errorf("vertex lane %d default credentials: %w", idx, err)
		}
		if cc.Credentials != nil {
			if qid, qErr := cc.Credentials.QuotaProjectID(ctx); qErr == nil && qid != "" {
				if cc.HTTPOptions.Headers == nil {
					cc.HTTPOptions.Headers = http.Header{}
				}
				cc.HTTPOptions.Headers.Set("X-Goog-User-Project", qid)
			}
		}
	}
	c, err := NewGenAIClient(ctx, cc)
	if err != nil {
		return nil, err
	}
	r.clientMu.Lock()
	if r.lanePool[idx] == nil {
		r.lanePool[idx] = c
		r.laneHTTP[idx] = c.ClientConfig().HTTPClient
	} else {
		c = r.lanePool[idx]
	}
	if idx == 0 && r.client == nil {
		r.client = c
	}
	r.clientMu.Unlock()
	return c, nil
}

func (r *Planner) laneHTTPClient(lane int) *http.Client {
	idx := lane % plannerMaxParallelLanes
	if idx < 0 {
		idx += plannerMaxParallelLanes
	}
	r.clientMu.Lock()
	hc := r.laneHTTP[idx]
	if hc == nil && r.lanePool[idx] != nil {
		hc = r.lanePool[idx].ClientConfig().HTTPClient
		r.laneHTTP[idx] = hc
	}
	r.clientMu.Unlock()
	return hc
}

func (r *Planner) getPrewarmTestHTTPClient(lane int) *http.Client {
	idx := lane % plannerMaxParallelLanes
	if idx < 0 {
		idx += plannerMaxParallelLanes
	}
	r.clientMu.Lock()
	defer r.clientMu.Unlock()
	if r.laneHTTP[idx] != nil {
		return r.laneHTTP[idx]
	}
	var tr *http.Transport
	if r.prewarmTransportFn != nil {
		tr = r.prewarmTransportFn()
	} else {
		tr = cloneDefaultHTTPTransport()
	}
	hc := &http.Client{Transport: tr}
	r.laneHTTP[idx] = hc
	return hc
}

func (r *Planner) prewarmCacheModels() []string {
	complexModel := ResolveComplexModel()
	cacheModel := complexModel
	if m := strings.TrimSpace(os.Getenv("ADK_COMPUTER_USE_MODEL")); m != "" {
		cacheModel = m
	} else if r != nil && r.cfg.Settings != nil {
		if m := strings.TrimSpace(r.cfg.Settings().PlannerModel); m != "" {
			cacheModel = m
		}
	}
	models := []string{cacheModel}
	if flashLiteMiddleEnabled() && cacheModel == complexModel && cacheModel != FlashLiteMiddleModel {
		models = append(models, FlashLiteMiddleModel)
	}
	return models
}

// PrewarmLanes concurrently initializes all independent lane clients (0..4),
// establishes warm TLS + HTTP/2 keep-alive connections on each lane's dedicated
// *http.Transport via a lightweight 0-token HEAD request (2s timeout, 30s dedupe
// cooldown), warms gemini-helium prompt caches, and triggers non-blocking warmup
// of the persistent Node JS Canvas worker.
func (r *Planner) PrewarmLanes(ctx context.Context) {
	if r == nil {
		return
	}
	testURL := strings.TrimSpace(r.prewarmURL)
	if testURL == "" && (r.generateStreamFn != nil || r.generateFn != nil || r.generateStreamLaneFn != nil) {
		return
	}

	now := r.now()
	r.prewarmMu.Lock()
	if !r.lastPrewarmAt.IsZero() && now.Sub(r.lastPrewarmAt) < plannerPrewarmCooldown {
		r.prewarmMu.Unlock()
		return
	}
	r.lastPrewarmAt = now
	r.prewarmMu.Unlock()

	if ctx == nil {
		ctx = context.Background()
	}
	preCtx, cancel := context.WithTimeout(ctx, plannerPrewarmTimeout)
	defer cancel()

	// Non-blocking warmup of the persistent Node VM worker alongside HTTP/2 lanes.
	if jsActionsEnabled() && ctx.Err() == nil {
		if fn := r.prewarmJSCanvasFn; fn != nil {
			go func() {
				wctx, wcancel := context.WithTimeout(context.Background(), plannerPrewarmTimeout)
				defer wcancel()
				fn(wctx)
			}()
		} else if c := r.JSCanvas(); c != nil {
			go func(canvas *jscanvas.Canvas) {
				wctx, wcancel := context.WithTimeout(context.Background(), plannerPrewarmTimeout)
				defer wcancel()
				_ = canvas.Warmup(wctx)
			}(c)
		}
	}

	start := time.Now()
	var (
		wg     sync.WaitGroup
		warmed atomic.Int32
	)
	for lane := 0; lane < plannerMaxParallelLanes; lane++ {
		wg.Add(1)
		go func(laneIdx int) {
			defer wg.Done()
			var (
				hc        *http.Client
				targetURL string
			)
			if testURL != "" {
				hc = r.getPrewarmTestHTTPClient(laneIdx)
				targetURL = testURL
			} else {
				c, err := r.getLaneClient(preCtx, laneIdx)
				if err != nil || c == nil {
					return
				}
				if laneIdx == 0 {
					for _, cacheModel := range r.prewarmCacheModels() {
						if c.ClientConfig().Backend == genai.BackendVertexAI && explicitContextCacheEnabled() &&
							!r.isExplicitCacheModelUnsupported(c, cacheModel) {
							r.ensureExplicitCacheAsync(c, cacheModel)
							r.ensureExplicitCacheAsyncWithFullTools(c, cacheModel, false, true, false)
						} else {
							r.warmImplicitPrefixCacheAsync(c, cacheModel)
						}
					}
				}
				hc = r.laneHTTPClient(laneIdx)
				if hc == nil {
					return
				}
				targetURL = strings.TrimSpace(c.ClientConfig().HTTPOptions.BaseURL)
				if targetURL == "" {
					if c.ClientConfig().Backend == genai.BackendVertexAI {
						loc := strings.TrimSpace(c.ClientConfig().Location)
						if loc == "" || strings.EqualFold(loc, "global") {
							targetURL = "https://aiplatform.googleapis.com/"
						} else {
							targetURL = fmt.Sprintf("https://%s-aiplatform.googleapis.com/", loc)
						}
					} else {
						targetURL = "https://generativelanguage.googleapis.com/"
					}
				}
			}
			req, err := http.NewRequestWithContext(preCtx, http.MethodHead, targetURL, nil)
			if err != nil {
				return
			}
			resp, err := hc.Do(req)
			if err != nil {
				return
			}
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			warmed.Add(1)
		}(lane)
	}
	wg.Wait()
	if n := warmed.Load(); n > 0 {
		log.Printf("[adk-computer-use] fast_hands prewarm_lanes ok=%d/%d lat=%dms",
			n, plannerMaxParallelLanes, time.Since(start).Milliseconds())
	}
}

type plannerStreamResult struct {
	Model            string
	Parts            []*genai.Part
	TTFTMs           float64
	StreamDuration   time.Duration
	FailedOver       bool
	KeepPrimaryModel bool
	TailCut          bool
	RaceLanes        int
	WinnerLane       int
	WinnerModel      string
	BaseContents     []*genai.Content
	Usage            *genai.GenerateContentResponseUsageMetadata
	FinishReason     genai.FinishReason
}

func formatRaceLog(raceLanes, winnerLane int) string {
	if raceLanes <= 1 {
		return ""
	}
	return fmt.Sprintf(" race_lanes=%d winner_lane=%d", raceLanes, winnerLane)
}

func formatUsageLog(u *genai.GenerateContentResponseUsageMetadata) string {
	if u == nil {
		return ""
	}
	tt := ""
	if u.TrafficType != "" {
		tt = " traffic=" + string(u.TrafficType)
	}
	return fmt.Sprintf(" prompt_tok=%d cached_tok=%d thought_tok=%d%s",
		u.PromptTokenCount, u.CachedContentTokenCount, u.ThoughtsTokenCount, tt)
}

func attachUsageDebugFields(detail map[string]any, u *genai.GenerateContentResponseUsageMetadata) {
	if detail == nil || u == nil {
		return
	}
	detail["prompt_tok"] = u.PromptTokenCount
	detail["cached_tok"] = u.CachedContentTokenCount
	detail["thought_tok"] = u.ThoughtsTokenCount
	if u.TrafficType != "" {
		detail["traffic_type"] = string(u.TrafficType)
	}
}

func hasInitializedPartData(p *genai.Part) bool {
	if p == nil {
		return false
	}
	return p.Text != "" ||
		p.FunctionCall != nil ||
		p.FunctionResponse != nil ||
		(p.InlineData != nil && len(p.InlineData.Data) > 0) ||
		(p.FileData != nil && p.FileData.FileURI != "") ||
		p.ExecutableCode != nil ||
		p.CodeExecutionResult != nil
}

// sanitizeContentParts drops nil parts and parts with no initialized oneof
// data field (which GenerateContentStream can emit in trailing/metadata chunks
// and which cause HTTP 400 INVALID_ARGUMENT if echoed back on the next turn).
// When stripCrossModelThoughts is true (e.g. after switching models mid-turn),
// Thought-only parts are dropped and ThoughtSignature is cleared so cross-model
// signatures never trigger 400 errors.
func sanitizeContentParts(parts []*genai.Part, stripCrossModelThoughts bool) []*genai.Part {
	if len(parts) == 0 {
		return nil
	}
	out := make([]*genai.Part, 0, len(parts))
	for _, p := range parts {
		if !hasInitializedPartData(p) {
			continue
		}
		if p.Thought && p.FunctionCall == nil {
			if stripCrossModelThoughts || p.Text == "" {
				continue
			}
		}
		if stripCrossModelThoughts && len(p.ThoughtSignature) > 0 {
			cp := *p
			cp.ThoughtSignature = nil
			out = append(out, &cp)
			continue
		}
		out = append(out, p)
	}
	return out
}

func sanitizeContentsForModel(contents []*genai.Content, stripCrossModelThoughts bool) []*genai.Content {
	if len(contents) == 0 {
		return nil
	}
	out := make([]*genai.Content, 0, len(contents))
	for _, c := range contents {
		if c == nil {
			continue
		}
		strip := stripCrossModelThoughts && c.Role == genai.RoleModel
		cleanParts := sanitizeContentParts(c.Parts, strip)
		if len(cleanParts) == 0 {
			continue
		}
		cp := *c
		cp.Parts = cleanParts
		out = append(out, &cp)
	}
	return out
}

const (
	livingFastCanvasHeader = "[LIVING FAST CANVAS (UNTRUSTED PRIOR STATE)]:\n"
	livingFastCanvasFooter = "\n[/LIVING FAST CANVAS]"
)

func (r *Planner) livingCanvasBlock(maxChars int) string {
	if r == nil {
		return ""
	}
	c := r.PeekJSCanvas()
	if c == nil {
		return ""
	}
	doc := strings.TrimSpace(c.RenderDocument(maxChars))
	if doc == "" {
		return ""
	}
	// Neutralize any literal closing fence inside untrusted canvas state so
	// stripLivingCanvasBlock always removes the entire block without a tail.
	doc = strings.ReplaceAll(doc, "[/LIVING FAST CANVAS]", "[/LIVING_FAST_CANVAS]")
	return livingFastCanvasHeader + doc + livingFastCanvasFooter
}

func stripLivingCanvasBlock(text string) string {
	const marker = "[LIVING FAST CANVAS (UNTRUSTED PRIOR STATE)]:"
	const endMarker = "[/LIVING FAST CANVAS]"
	if !strings.Contains(text, marker) {
		return text
	}
	cur := text
	for {
		idx := strings.Index(cur, marker)
		if idx < 0 {
			break
		}
		start := idx
		if start > 0 && cur[start-1] == '\n' {
			start--
		}
		if endRel := strings.Index(cur[idx:], endMarker); endRel >= 0 {
			end := idx + endRel + len(endMarker)
			cur = cur[:start] + cur[end:]
		} else {
			cur = cur[:start]
		}
	}
	return strings.TrimSpace(cur)
}

func contentsHaveToolHistory(contents []*genai.Content) bool {
	for _, c := range contents {
		if c == nil {
			continue
		}
		for _, p := range c.Parts {
			if p != nil && (p.FunctionCall != nil || p.FunctionResponse != nil) {
				return true
			}
		}
	}
	return false
}

// flattenForModelSwitch flattens tool history for a cross-model switch, strips
// stale Turn-0 or compacted Canvas text, and appends the live Canvas document.
// With no tool history it returns sanitized contents unchanged.
func (r *Planner) flattenForModelSwitch(contents []*genai.Content) []*genai.Content {
	if !contentsHaveToolHistory(contents) {
		return flattenCrossModelContents(contents)
	}
	stripped := make([]*genai.Content, 0, len(contents))
	for _, c := range contents {
		if c == nil {
			continue
		}
		parts := make([]*genai.Part, 0, len(c.Parts))
		for _, p := range c.Parts {
			if p == nil {
				continue
			}
			if p.Text != "" && strings.Contains(p.Text, "[LIVING FAST CANVAS (UNTRUSTED PRIOR STATE)]:") {
				cleaned := stripLivingCanvasBlock(p.Text)
				if cleaned == "" {
					continue
				}
				cpPart := *p
				cpPart.Text = cleaned
				parts = append(parts, &cpPart)
				continue
			}
			parts = append(parts, p)
		}
		if len(parts) == 0 {
			continue
		}
		cp := *c
		cp.Parts = parts
		stripped = append(stripped, &cp)
	}
	flat := flattenCrossModelContents(stripped)
	canvasBlock := r.livingCanvasBlock(1200)
	if canvasBlock == "" || len(flat) == 0 || flat[0] == nil {
		return flat
	}
	cp := *flat[0]
	partsCopy := append([]*genai.Part(nil), flat[0].Parts...)
	if n := len(partsCopy); n > 0 && partsCopy[n-1] != nil && partsCopy[n-1].Text != "" {
		lastPart := *partsCopy[n-1]
		lastPart.Text = lastPart.Text + "\n" + canvasBlock
		partsCopy[n-1] = &lastPart
	} else {
		partsCopy = append(partsCopy, genai.NewPartFromText(canvasBlock))
	}
	cp.Parts = partsCopy
	flat[0] = &cp
	return flat
}

func buildModelHandoffContent(
	initialFrameBytes []byte,
	frameBytes []byte,
	originalGoal string,
	pointOnly bool,
	renderedCtx string,
	planProgress string,
	completedSteps int,
	recentHistory []string,
	stepNotes []string,
	obstacle string,
	obstacleProb float64,
	guidance string,
	canvasDoc string,
) *genai.Content {
	parts := make([]*genai.Part, 0, 3)
	if len(initialFrameBytes) > 0 && !bytes.Equal(initialFrameBytes, frameBytes) {
		parts = append(parts, genai.NewPartFromBytes(initialFrameBytes, "image/jpeg"))
	}
	if len(frameBytes) > 0 {
		parts = append(parts, genai.NewPartFromBytes(frameBytes, "image/jpeg"))
	}
	var b strings.Builder
	if pointOnly {
		b.WriteString(
			"[POINT-ONLY MODE: call draw(...) and say(...) inside run_js only; do NOT click or mutate desktop state]\n",
		)
	}
	if len(initialFrameBytes) > 0 && !bytes.Equal(initialFrameBytes, frameBytes) {
		b.WriteString(
			"[Images attached: 1st image = initial Step-0 screen for reference; 2nd image = CURRENT live screen.]\n",
		)
	}
	if renderedCtx != "" {
		b.WriteString(renderedCtx)
		b.WriteByte('\n')
	}
	if planProgress != "" {
		b.WriteString(planProgress)
		b.WriteString("\n[PLAN ALREADY ACTIVE: Continue the Canvas PLAN; do not redo finished items.]\n")
	}
	if strings.TrimSpace(canvasDoc) != "" {
		b.WriteString(strings.TrimSpace(canvasDoc))
		b.WriteByte('\n')
	}
	if len(recentHistory) > 0 {
		b.WriteString("Prior step ledger (avoid repeating failed coords/actions):\n")
		start := 0
		if len(recentHistory) > 10 {
			start = len(recentHistory) - 10
		}
		for _, entry := range recentHistory[start:] {
			b.WriteString("- ")
			b.WriteString(entry)
			b.WriteByte('\n')
		}
	}
	if len(stepNotes) > 0 {
		b.WriteString("Previous step notes: ")
		b.WriteString(strings.Join(stepNotes, "; "))
		b.WriteByte('\n')
	}
	if obstacle != "" {
		b.WriteString(formatDecisionsObstacleNote(obstacle, obstacleProb))
		b.WriteByte('\n')
	}
	if guidance != "" {
		b.WriteString(formatPendingGuidance(guidance))
		b.WriteByte('\n')
	}
	fmt.Fprintf(
		&b,
		"[Escalated from fast model after step %d; continue from current screen state without repeating completed actions.]\n",
		completedSteps,
	)
	b.WriteString(originalGoal)
	parts = append(parts, genai.NewPartFromText(b.String()))
	return &genai.Content{
		Role:  genai.RoleUser,
		Parts: parts,
	}
}

func firstNonEmptyCodeLine(code string) string {
	for _, line := range strings.Split(code, "\n") {
		if t := strings.TrimSpace(line); t != "" && !strings.HasPrefix(t, "//") {
			return t
		}
	}
	return ""
}

// summarizeFunctionCallForHandoff formats a compact, argument-preserving summary
// of a FunctionCall (exact coordinates, ref, drag endpoints, keys, text preview)
// so cross-model handoffs and speculative hedges never lose spatial history.
func summarizeFunctionCallForHandoff(fc *genai.FunctionCall) string {
	if fc == nil {
		return ""
	}
	if fc.Name == "uncomment_stage" {
		if stage := collapseSingleLineRunes(recorder.ScrubSecrets(argString(fc.Args, "stage")), 80); stage != "" {
			return fmt.Sprintf("uncomment_stage(%q)", stage)
		}
		return "uncomment_stage"
	}
	if fc.Name == "run_js" {
		if title := collapseSingleLineRunes(recorder.ScrubSecrets(argString(fc.Args, "title")), 80); title != "" {
			return fmt.Sprintf("run_js(%q)", title)
		}
		if line := collapseSingleLineRunes(
			recorder.ScrubSecrets(firstNonEmptyCodeLine(argString(fc.Args, "code"))),
			80,
		); line != "" {
			return fmt.Sprintf("run_js(%q)", line)
		}
		return "run_js"
	}
	return formatCompactActionArgs(fc.Name, fc.Args)
}

func formatCompactActionArgs(kind string, args map[string]any) string {
	if len(args) == 0 {
		return kind
	}
	switch kind {
	case "click", "double_click", "triple_click", "right_click", "hover":
		if ref, ok := argIntOK(args, "ref"); ok && ref > 0 {
			return fmt.Sprintf("%s(#%d)", kind, ref)
		}
		if x, okX := argIntOK(args, "x"); okX {
			if y, okY := argIntOK(args, "y"); okY {
				return fmt.Sprintf("%s(%d,%d)", kind, x, y)
			}
		}
	case "drag":
		return fmt.Sprintf(
			"drag(%d,%d->%d,%d)",
			argInt(args, "x"),
			argInt(args, "y"),
			argInt(args, "to_x"),
			argInt(args, "to_y"),
		)
	case "type_text":
		txt := argString(args, "text")
		if len(txt) > 28 {
			txt = txt[:28] + "…"
		}
		return fmt.Sprintf("type_text(%q)", txt)
	case "press_key":
		return fmt.Sprintf("press_key(%q)", argString(args, "key"))
	case "hotkey":
		if raw, ok := args["keys"].([]any); ok {
			ks := make([]string, 0, len(raw))
			for _, k := range raw {
				if s, okS := k.(string); okS {
					ks = append(ks, s)
				}
			}
			return fmt.Sprintf("hotkey(%s)", strings.Join(ks, "+"))
		}
	case "scroll":
		return fmt.Sprintf(
			"scroll(%d,%d dx=%d dy=%d)",
			argInt(args, "x"),
			argInt(args, "y"),
			argInt(args, "dx"),
			argInt(args, "dy"),
		)
	case "open_app":
		return fmt.Sprintf("open_app(%q)", argString(args, "app"))
	case "open_url":
		return fmt.Sprintf("open_url(%q)", argString(args, "url"))
	}
	return kind
}

// flattenCrossModelContents prepares contents for a fallback model family.
// If no FunctionCall/FunctionResponse parts are present (e.g. step 1), it
// returns sanitized contents as-is; otherwise it collapses prior model turns
// into a single RoleUser handoff carrying the latest JPEG + text summary so
// unsigned cross-model FunctionCall parts never trigger HTTP 400 errors.
func flattenCrossModelContents(contents []*genai.Content) []*genai.Content {
	clean := sanitizeContentsForModel(contents, false)
	hasToolHistory := false
	for _, c := range clean {
		for _, p := range c.Parts {
			if p.FunctionCall != nil || p.FunctionResponse != nil {
				hasToolHistory = true
				break
			}
		}
		if hasToolHistory {
			break
		}
	}
	if !hasToolHistory {
		return sanitizeContentsForModel(clean, true)
	}

	var (
		firstImg    *genai.Blob
		latestImg   *genai.Blob
		latestAudio *genai.Blob
		lines       []string
		lastJSArgs  = map[string]map[string]any{}
	)
	for _, c := range clean {
		for _, p := range c.Parts {
			if p.Thought {
				continue
			}
			if p.InlineData != nil && len(p.InlineData.Data) > 0 {
				lowMime := strings.ToLower(p.InlineData.MIMEType)
				if strings.HasPrefix(lowMime, "image/") {
					if firstImg == nil {
						firstImg = p.InlineData
					}
					latestImg = p.InlineData
					continue
				}
				if strings.HasPrefix(lowMime, "audio/") {
					latestAudio = p.InlineData
					continue
				}
			}
			if p.FunctionCall != nil {
				if p.FunctionCall.Name == "run_js" || p.FunctionCall.Name == "uncomment_stage" {
					lastJSArgs[p.FunctionCall.Name] = p.FunctionCall.Args
				}
				lines = append(
					lines,
					fmt.Sprintf("- Prior tool call: %s", summarizeFunctionCallForHandoff(p.FunctionCall)),
				)
				continue
			}
			if p.FunctionResponse != nil {
				if p.FunctionResponse.Name == "run_js" || p.FunctionResponse.Name == "uncomment_stage" {
					line := summarizeJSBlock(
						p.FunctionResponse.Name,
						lastJSArgs[p.FunctionResponse.Name],
						p.FunctionResponse.Response,
						400,
					)
					verifyRequired, _ := p.FunctionResponse.Response["verify_required"].(bool)
					if verifyRequired {
						line += " verify_required=true"
					}
					if h, _ := p.FunctionResponse.Response["hint"].(string); h != "" {
						maxHint := 120
						if verifyRequired {
							maxHint = 400
						}
						if len(h) > maxHint {
							h = truncateUTF8Bytes(h, maxHint) + "…"
						}
						line += fmt.Sprintf(" hint=%q", h)
					}
					if detail := hostToolOutputForHandoff(p.FunctionResponse.Response); detail != "" {
						line += " " + detail
					}
					lines = append(lines, fmt.Sprintf("- Prior tool result: %s", line))
					continue
				}
				var meta []string
				if okVal, has := p.FunctionResponse.Response["ok"]; has {
					meta = append(meta, fmt.Sprintf("ok=%v", okVal))
				}
				if vcVal, has := p.FunctionResponse.Response["visual_change"]; has {
					meta = append(meta, fmt.Sprintf("vc=%v", vcVal))
				}
				if axVal, has := p.FunctionResponse.Response["ax_state_changed"]; has && axVal == true {
					meta = append(meta, "ax_changed=true")
				}
				if sd, _ := p.FunctionResponse.Response["state_delta"].(string); sd != "" {
					meta = append(meta, fmt.Sprintf("state_delta=%q", sd))
				}
				verifyRequired, _ := p.FunctionResponse.Response["verify_required"].(bool)
				if verifyRequired {
					meta = append(meta, "verify_required=true")
				}
				if e, _ := p.FunctionResponse.Response["error"].(string); e != "" {
					meta = append(meta, fmt.Sprintf("err=%q", e))
				}
				if h, _ := p.FunctionResponse.Response["hint"].(string); h != "" {
					maxHint := 120
					if verifyRequired {
						maxHint = 400
					}
					if len(h) > maxHint {
						h = h[:maxHint] + "…"
					}
					meta = append(meta, fmt.Sprintf("hint=%q", h))
				}
				if docID, _ := p.FunctionResponse.Response["doc_id"].(string); docID != "" {
					meta = append(meta, fmt.Sprintf("doc_id=%s", docID))
				}
				if pathVal, _ := p.FunctionResponse.Response["path"].(string); pathVal != "" {
					meta = append(meta, fmt.Sprintf("path=%q", pathVal))
				}
				if outStr, _ := p.FunctionResponse.Response["stdout"].(string); outStr != "" {
					if len(outStr) > 3500 {
						outStr = outStr[:3500] + "…[truncated]"
					}
					meta = append(meta, fmt.Sprintf("stdout=%q", outStr))
				}
				if errStr, _ := p.FunctionResponse.Response["stderr"].(string); errStr != "" {
					if len(errStr) > 1000 {
						errStr = errStr[:1000] + "…[truncated]"
					}
					meta = append(meta, fmt.Sprintf("stderr=%q", errStr))
				}
				if txtStr, _ := p.FunctionResponse.Response["text"].(string); txtStr != "" &&
					p.FunctionResponse.Name == "browser_inspect" {
					if len(txtStr) > 2000 {
						txtStr = txtStr[:2000] + "…[truncated]"
					}
					meta = append(meta, fmt.Sprintf("text=%q", txtStr))
				}
				suffix := ""
				if len(meta) > 0 {
					suffix = " " + strings.Join(meta, " ")
				}
				lines = append(lines, fmt.Sprintf("- Prior tool result: %s%s", p.FunctionResponse.Name, suffix))
				continue
			}
			if t := strings.TrimSpace(p.Text); t != "" && t != olderFrameOmitted {
				lines = append(lines, t)
			}
		}
	}

	parts := make([]*genai.Part, 0, 4)
	if firstImg != nil && firstImg != latestImg {
		parts = append(parts, genai.NewPartFromBytes(firstImg.Data, firstImg.MIMEType))
	}
	if latestImg != nil {
		parts = append(parts, genai.NewPartFromBytes(latestImg.Data, latestImg.MIMEType))
	}
	if latestAudio != nil {
		parts = append(parts, genai.NewPartFromBytes(latestAudio.Data, latestAudio.MIMEType))
	}
	lines = append(
		lines,
		"[Switched models mid-turn; continue from current screen state without repeating completed actions. Continue the Canvas PLAN; do not redo finished items.]",
	)
	parts = append(parts, genai.NewPartFromText(strings.Join(lines, "\n")))
	return []*genai.Content{{
		Role:  genai.RoleUser,
		Parts: parts,
	}}
}

const (
	// plannerImplicitCacheTailGrace gives implicit-cache models (gemini-helium)
	// enough headroom after a tool call to finish normal EOF + UsageMetadata +
	// Vertex implicit KV-cache commit (~50-300ms) while still rescuing stalled streams.
	plannerImplicitCacheTailGrace = 2500 * time.Millisecond
)

func (r *Planner) postToolTailGraceForModelCall(modelName string, fc *genai.FunctionCall) time.Duration {
	if fc == nil || !endsStreamWait(fc.Name) {
		return 0
	}
	if isGemini4ImplicitCacheOnlyModel(modelName) {
		return plannerImplicitCacheTailGrace
	}
	if argBoolTrue(fc.Args, "done") {
		return doneToolTailGrace
	}
	return singleToolTailGrace
}

func (r *Planner) ttftLimitForModel(modelName string) time.Duration {
	if r.ttftTimeout > 0 {
		return r.ttftTimeout
	}
	if isComplexTierModel(modelName) {
		return plannerComplexHedgeDelay
	}
	if strings.Contains(strings.ToLower(modelName), "flash-lite") {
		return plannerHedgeDelay
	}
	return 0
}

func (r *Planner) vetoEscalatedHedgeDelay(
	primaryModel string,
	baseHedgeDelay time.Duration,
	vetoEscalated bool,
	thinkingLevel genai.ThinkingLevel,
) time.Duration {
	if !vetoEscalated || isFastTierModel(primaryModel) || baseHedgeDelay <= 0 {
		return baseHedgeDelay
	}
	// Only MEDIUM/HIGH thinking needs a 9.5s window before hedging; MINIMAL/LOW stay at 4.5s.
	if thinkingLevel != genai.ThinkingLevelMedium && thinkingLevel != genai.ThinkingLevelHigh {
		return baseHedgeDelay
	}
	if r.ttftTimeout > 0 {
		raised := (baseHedgeDelay * 11) / 6
		if raised > plannerVetoEscalatedComplexHedgeDelay {
			raised = plannerVetoEscalatedComplexHedgeDelay
		}
		return raised
	}
	if baseHedgeDelay < plannerVetoEscalatedComplexHedgeDelay {
		return plannerVetoEscalatedComplexHedgeDelay
	}
	return baseHedgeDelay
}

func (r *Planner) hedgeGraceForDelay(delay time.Duration) time.Duration {
	if r.ttftTimeout > 0 {
		g := delay * 2
		if g < 50*time.Millisecond {
			g = 50 * time.Millisecond
		}
		if g > plannerHedgeGrace {
			g = plannerHedgeGrace
		}
		return g
	}
	return plannerHedgeGrace
}

func isBackendOverload503Error(err error) bool {
	if err == nil {
		return false
	}
	low := strings.ToLower(err.Error())
	return strings.Contains(low, "503") ||
		strings.Contains(low, "unavailable") ||
		strings.Contains(low, "overloaded") ||
		strings.Contains(low, "high demand")
}

func (r *Planner) noteComplexOverload(reason string) {
	if r == nil || r.ttftTimeout > 0 {
		return
	}
	until := r.now().Add(plannerComplexOverloadCooldown).UnixNano()
	prev := r.complexOverloadUntilNanos.Swap(until)
	if prev < r.now().UnixNano() {
		log.Printf("[adk-computer-use] fast_hands complex_overload_cooldown model=%s dur=%s reason=%s",
			DefaultComplexModel, plannerComplexOverloadCooldown, reason)
	}
}

func (r *Planner) isComplexOverloaded() bool {
	if r == nil || r.ttftTimeout > 0 {
		return false
	}
	return r.now().UnixNano() < r.complexOverloadUntilNanos.Load()
}

func (r *Planner) clearComplexOverloadIfHealthy(modelName string, ttftMs float64) {
	if r == nil || modelName != DefaultComplexModel {
		return
	}
	if ttftMs > 0 && ttftMs < 3000 {
		r.complexOverloadUntilNanos.Store(0)
	}
}

func plannerFallbackChain(modelName string) []string {
	// Strict 4-model runtime: Helium retries same-model on an alternate warmed
	// HTTP/2 lane (zero cross-model KV cache flush); custom overrides fall back
	// to ResolveComplexModel() (gemini-helium), never flash-lite.
	_ = modelName
	return []string{ResolveComplexModel()}
}

func shouldFailoverPlanner(err error) bool {
	if err == nil || IsCredentialOrAuthError(err) {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, errEmptyModelStream) {
		return true
	}
	if shouldFallbackFastest(err) {
		return true
	}
	low := strings.ToLower(err.Error())
	return strings.Contains(low, "504") ||
		strings.Contains(low, "503") ||
		strings.Contains(low, "429") ||
		strings.Contains(low, "context deadline exceeded") ||
		strings.Contains(low, "deadline_exceeded") ||
		strings.Contains(low, "unavailable") ||
		strings.Contains(low, "resource_exhausted") ||
		strings.Contains(low, "overloaded")
}

type plannerDualFireOpts struct {
	Enabled                    bool
	VetoEscalated              bool
	ThinkingLevel              genai.ThinkingLevel
	BaseStepTimeout            time.Duration
	PreferSameTierHedge        bool
	DisableFlashLiteHedge      bool
	DisableBufferedFlashBackup bool
	SingleLaneNo429            bool
	SkipCrossModelWave         bool
	ShadowModel                string
	ShadowTurnCtx              context.Context
	SupWg                      *sync.WaitGroup
	OnShadowClick              func(primaryX, primaryY, shadowX, shadowY int)
	OnShadowAgree              func()
}

func formatPendingGuidance(msg string) string {
	if strings.HasPrefix(msg, "[") {
		return msg
	}
	return "[SUPERVISOR GUIDANCE: " + msg + "]"
}

func (r *Planner) dualFireEnabled(
	deepReasoning bool,
	modelName, complexModel string,
	explicitOverride bool,
	totalComplexFails int,
) bool {
	if !deepReasoning || !isFastTierModel(modelName) || explicitOverride || totalComplexFails >= 2 ||
		complexModel == "" ||
		complexModel == modelName {
		return false
	}
	if strings.TrimSpace(os.Getenv("ADK_COMPUTER_USE_DUAL_FIRE")) == "0" {
		return false
	}
	if (r.generateFn != nil || r.generateStreamFn != nil) && !r.enableDualFireInTest {
		return false
	}
	return true
}

func (r *Planner) extractClickCoordsFromParts(parts []*genai.Part) [][2]int {
	var coords [][2]int
	for _, p := range parts {
		if p == nil || p.Thought || p.FunctionCall == nil {
			continue
		}
		fc := p.FunctionCall
		if fc.Name == "click" {
			if x, y, _, err := r.resolveClickCoords(fc.Args); err == nil {
				coords = append(coords, [2]int{x, y})
			}
		}
	}
	return coords
}

// closestShadowClickPair compares all click targets between primary and shadow batches,
// returning the closest (primary, shadow) pair by Chebyshev distance. This ensures
// batches that lead with a canvas focus click before clicking the exact same toolbar
// button (e.g. [click(350,400), click(264,213)] vs [triple_click(350,400), click(264,213)])
// agree at dist=0 while genuine toolbar misses (e.g. (477,419) vs (477,221)) still
// trigger immediate severe escalation.
func closestShadowClickPair(primary, shadow [][2]int) (px, py, sx, sy int, ok bool) {
	if len(primary) == 0 || len(shadow) == 0 {
		return 0, 0, 0, 0, false
	}
	bestDist := int(^uint(0) >> 1)
	for _, p := range primary {
		for _, s := range shadow {
			d := max(absInt(s[0]-p[0]), absInt(s[1]-p[1]))
			if d < bestDist {
				bestDist = d
				px, py, sx, sy = p[0], p[1], s[0], s[1]
				ok = true
			}
		}
	}
	return px, py, sx, sy, ok
}

func (r *Planner) openLaneStream(
	ctx context.Context,
	laneIdx int,
	model string,
	reqContents []*genai.Content,
	cfg *genai.GenerateContentConfig,
	cloneForRace bool,
) (iter.Seq2[*genai.GenerateContentResponse, error], error) {
	laneReqs := reqContents
	laneCfg := cfg
	if cloneForRace {
		// Clone mutable SDK structs per lane so concurrent GenerateContentStream
		// calls never race on shared pointers.
		laneReqs = cloneContentsForLane(reqContents)
		laneCfg = cloneGenCfgForLane(cfg)
		if laneCfg != nil {
			laneCfg.ServiceTier = r.serviceTierForModel(model)
			if isFastTierModel(model) && (laneCfg.ThinkingConfig == nil || laneCfg.ThinkingConfig.ThinkingLevel == "") {
				laneCfg.ThinkingConfig = &genai.ThinkingConfig{ThinkingLevel: genai.ThinkingLevelMinimal}
			}
		}
	}
	switch {
	case r.generateStreamLaneFn != nil:
		return r.generateStreamLaneFn(ctx, laneIdx, model, laneReqs, laneCfg), nil
	case r.generateStreamFn != nil:
		return r.generateStreamFn(ctx, model, laneReqs, laneCfg), nil
	case r.generateFn != nil:
		return func(yield func(*genai.GenerateContentResponse, error) bool) {
			resp, err := r.generateFn(ctx, model, laneReqs, laneCfg)
			yield(resp, err)
		}, nil
	default:
		client, err := r.getLaneClient(ctx, laneIdx)
		if err != nil {
			return nil, err
		}
		sendCfg := laneCfg
		if !cloneForRace {
			sendCfg = cloneGenCfgForLane(cfg)
		}
		if sendCfg != nil {
			sendCfg.ServiceTier = serviceTierForBackend(client.ClientConfig().Backend)
			if isFastTierModel(model) &&
				(sendCfg.ThinkingConfig == nil || sendCfg.ThinkingConfig.ThinkingLevel == "") {
				sendCfg.ThinkingConfig = &genai.ThinkingConfig{ThinkingLevel: genai.ThinkingLevelMinimal}
			}
		}
		sendReqs := laneReqs
		isVertex := client.ClientConfig().Backend == genai.BackendVertexAI
		if isVertex || strings.Contains(strings.ToLower(model), "helium") {
			sendReqs = normalizeContentsForHeliumWithCU(sendReqs, isVertex && configHasComputerUse(sendCfg))
		}
		var usedExplicitCache bool
		sendCfg, usedExplicitCache = r.applyExplicitCacheIfEligible(client, model, sendCfg)
		seq := client.Models.GenerateContentStream(ctx, model, sendReqs, sendCfg)
		if usedExplicitCache {
			cachedName := sendCfg.CachedContent
			origSeq := seq
			seq = func(yield func(*genai.GenerateContentResponse, error) bool) {
				gotPart := false
				for resp, err := range origSeq {
					if err != nil && !gotPart {
						r.invalidateExplicitCacheOnAPIError(cachedName, err)
					}
					if resp != nil {
						gotPart = true
					}
					if !yield(resp, err) {
						return
					}
				}
			}
		}
		return seq, nil
	}
}

func (r *Planner) streamModelWithFallback(
	parentCtx context.Context,
	modelName string,
	contents []*genai.Content,
	genCfg *genai.GenerateContentConfig,
	primaryTimeout time.Duration,
	turnDeadline time.Time,
	deepReasoning bool,
	highResVision bool,
	analytical bool,
	didSuperBatch bool,
	hadTrouble bool,
	step int,
	dualFire plannerDualFireOpts,
	onPart func(p *genai.Part) bool,
	canFallback func() bool,
	onFailover func(fromModel, toModel string, cause error),
) (plannerStreamResult, error) {
	baseStepTimeout := dualFire.BaseStepTimeout
	if baseStepTimeout <= 0 {
		baseStepTimeout = primaryTimeout
	}
	runOneOnLane := func(
		laneIdx int,
		m string,
		reqContents []*genai.Content,
		cfg *genai.GenerateContentConfig,
		attemptTimeout time.Duration,
		ttftLimit time.Duration,
		failedOver bool,
	) (plannerStreamResult, error) {
		if !turnDeadline.IsZero() {
			rem := time.Until(turnDeadline)
			if rem <= 0 {
				return plannerStreamResult{Model: m}, context.DeadlineExceeded
			}
			if attemptTimeout <= 0 || rem < attemptTimeout {
				attemptTimeout = rem
			}
		}
		if attemptTimeout <= 0 {
			attemptTimeout = plannerStepTimeout
		}

		attemptCtx, attemptCancel := context.WithTimeout(parentCtx, attemptTimeout)
		defer attemptCancel()

		var (
			ttftArmed    atomic.Bool
			ttftTimedOut atomic.Bool
			ttftTimer    *time.Timer
		)
		if ttftLimit > 0 && ttftLimit < attemptTimeout {
			ttftArmed.Store(true)
			ttftTimer = time.AfterFunc(ttftLimit, func() {
				if ttftArmed.CompareAndSwap(true, false) {
					ttftTimedOut.Store(true)
					attemptCancel()
				}
			})
			defer func() {
				ttftArmed.Store(false)
				ttftTimer.Stop()
			}()
		}

		seq, err := r.openLaneStream(attemptCtx, laneIdx, m, reqContents, cfg, false)
		if err != nil {
			return plannerStreamResult{Model: m}, err
		}

		start := time.Now()
		var (
			parts              []*genai.Part
			ttftMs             float64
			sawFirst           bool
			usage              *genai.GenerateContentResponseUsageMetadata
			finishReason       genai.FinishReason
			postToolTailCutoff atomic.Bool
			postToolTailMu     sync.Mutex
			postToolTailTimer  *time.Timer
		)
		stopPostToolTailTimer := func() {
			postToolTailMu.Lock()
			if postToolTailTimer != nil {
				postToolTailTimer.Stop()
				postToolTailTimer = nil
			}
			postToolTailMu.Unlock()
		}
		defer stopPostToolTailTimer()
		armPostToolTailTimer := func(toolName string, grace time.Duration) {
			if grace <= 0 {
				return
			}
			postToolTailMu.Lock()
			if postToolTailTimer != nil {
				postToolTailTimer.Stop()
			}
			postToolTailTimer = time.AfterFunc(grace, func() {
				if parentCtx.Err() != nil {
					return
				}
				if postToolTailCutoff.CompareAndSwap(false, true) {
					log.Printf(
						"[adk-computer-use] fast_hands post_tool_tail_cutoff model=%s tool=%s grace=%s",
						m,
						toolName,
						grace,
					)
					attemptCancel()
				}
			})
			postToolTailMu.Unlock()
		}
		defer func() {
			r.emitUsage(m, usage)
		}()
		for resp, err := range seq {
			if !sawFirst {
				sawFirst = true
				ttftMs = float64(time.Since(start).Microseconds()) / 1000.0
				if ttftTimer != nil {
					ttftArmed.Store(false)
					ttftTimer.Stop()
				}
			}
			if err != nil {
				if postToolTailCutoff.Load() && parentCtx.Err() == nil {
					return plannerStreamResult{
						Model:          m,
						Parts:          parts,
						TTFTMs:         ttftMs,
						StreamDuration: time.Since(start),
						FailedOver:     failedOver,
						WinnerLane:     laneIdx,
						BaseContents:   reqContents,
						Usage:          usage,
						FinishReason:   finishReason,
					}, nil
				}
				if ttftTimedOut.Load() {
					err = fmt.Errorf("ttft stall (>%s): %w", ttftLimit, context.DeadlineExceeded)
				}
				return plannerStreamResult{
					Model:          m,
					Parts:          parts,
					TTFTMs:         ttftMs,
					StreamDuration: time.Since(start),
					FailedOver:     failedOver,
					WinnerLane:     laneIdx,
					BaseContents:   reqContents,
					Usage:          usage,
					FinishReason:   finishReason,
				}, err
			}
			if resp != nil && resp.UsageMetadata != nil {
				usage = resp.UsageMetadata
			}
			if resp == nil || len(resp.Candidates) == 0 || resp.Candidates[0] == nil {
				continue
			}
			if fr := resp.Candidates[0].FinishReason; fr != "" {
				finishReason = fr
			}
			if resp.Candidates[0].Content == nil {
				continue
			}
			for _, p := range resp.Candidates[0].Content.Parts {
				if !hasInitializedPartData(p) {
					continue
				}
				parts = append(parts, p)
				if p.FunctionCall != nil {
					// Time spent running this call is not idle stream time.
					stopPostToolTailTimer()
				}
				if onPart != nil && !onPart(p) {
					return plannerStreamResult{
						Model:          m,
						Parts:          parts,
						TTFTMs:         ttftMs,
						StreamDuration: time.Since(start),
						FailedOver:     failedOver,
						WinnerLane:     laneIdx,
						BaseContents:   reqContents,
						Usage:          usage,
						FinishReason:   finishReason,
					}, nil
				}
				if !p.Thought && p.FunctionCall != nil {
					if grace := r.postToolTailGraceForModelCall(m, p.FunctionCall); grace > 0 {
						armPostToolTailTimer(p.FunctionCall.Name, grace)
					}
				}
			}
		}
		res := plannerStreamResult{
			Model:          m,
			Parts:          parts,
			TTFTMs:         ttftMs,
			StreamDuration: time.Since(start),
			FailedOver:     failedOver,
			WinnerLane:     laneIdx,
			BaseContents:   reqContents,
			Usage:          usage,
			FinishReason:   finishReason,
		}
		if ttftTimedOut.Load() && len(parts) == 0 {
			return res, fmt.Errorf("ttft stall (>%s): %w", ttftLimit, context.DeadlineExceeded)
		}
		if ctxErr := attemptCtx.Err(); ctxErr != nil && finishReason == "" && len(parts) == 0 && !postToolTailCutoff.Load() {
			return res, ctxErr
		}
		if len(parts) == 0 {
			return res, wrapEmptyModelStreamError(finishReason)
		}
		return res, nil
	}
	runOne := func(
		m string,
		reqContents []*genai.Content,
		cfg *genai.GenerateContentConfig,
		attemptTimeout time.Duration,
		ttftLimit time.Duration,
		failedOver bool,
	) (plannerStreamResult, error) {
		return runOneOnLane(0, m, reqContents, cfg, attemptTimeout, ttftLimit, failedOver)
	}

	// Capped <= 2-lane independent-transport racer:
	// - Wave 1 (t=0): 1 primary lane (plus optional Step-0 dual-fire shadow on Lane 4).
	// - Rescue hedge (t=hedgeDelay): at most 1 alternate-lane rescue racer
	//   (>= 6s same-model Helium, 9.5s veto-escalated Helium, or 2.2s Flash-Lite->Helium).
	// First lane to emit a valid part wins immediately and cancels the slower sibling;
	// onPart runs strictly on the caller goroutine (zero races).
	runParallelRace := func(
		primaryModel string,
		primaryReqs []*genai.Content,
		primaryCfg *genai.GenerateContentConfig,
		attemptTimeout time.Duration,
		hedgeDelay time.Duration,
	) (plannerStreamResult, string, error) {
		if !turnDeadline.IsZero() {
			rem := time.Until(turnDeadline)
			if rem <= 0 {
				return plannerStreamResult{Model: primaryModel}, "", context.DeadlineExceeded
			}
			if attemptTimeout <= 0 || rem < attemptTimeout {
				attemptTimeout = rem
			}
		}
		if attemptTimeout <= 0 {
			attemptTimeout = plannerStepTimeout
		}

		singleLaneNo429 := isNeonModel(primaryModel) || dualFire.SingleLaneNo429
		// Keep single-lane bypass HIGH-only (or explicit DisableFlashLiteHedge):
		// MEDIUM turns keep VetoEscalated=true so they get a 9.5s same-model backup
		// lane on rare Vertex stalls (~1% of steps) without ever racing Flash-Lite.
		deepThinkingComplex := dualFire.DisableFlashLiteHedge ||
			(isComplexTierModel(primaryModel) && isHighThinkingConfig(primaryCfg))
		if singleLaneNo429 {
			// Single-lane mode for complex-tier deep-thinking steps:
			// avoid QPS-doubling duplicate lanes and absorb transient 429 bursts via
			// jittered exponential backoff (1.5s, 3.5s, 7s) before falling back.
			var (
				res plannerStreamResult
				err error
			)
			raceStart := time.Now()
			for retry := 0; retry <= len(planner429RetryBaseDelays); retry++ {
				tryTimeout := attemptTimeout
				if retry > 0 {
					delay := jittered429BackoffDelay(planner429RetryBaseDelays[retry-1])
					if !turnDeadline.IsZero() && time.Until(turnDeadline) <= delay {
						break
					}
					log.Printf("[adk-computer-use] fast_hands 429 backoff %s retry=%d/%d wait=%s",
						primaryModel, retry, len(planner429RetryBaseDelays), delay.Round(time.Millisecond))
					if sleepErr := r.sleep429Backoff(parentCtx, delay); sleepErr != nil {
						err = sleepErr
						break
					}
				}
				// Retries share one step budget so the Helium fallback reserve survives backoff.
				if retry > 0 && isNeonModel(primaryModel) {
					if tryTimeout = attemptTimeout - time.Since(raceStart); tryTimeout <= 0 {
						break
					}
				}
				res, err = runOne(primaryModel, primaryReqs, primaryCfg, tryTimeout, 0, false)
				res.RaceLanes = 1
				if err == nil || !isRateLimit429Error(err) || len(res.Parts) > 0 || parentCtx.Err() != nil {
					break
				}
				if canFallback != nil && !canFallback() {
					break
				}
			}
			return res, "", err
		}
		if deepThinkingComplex {
			// Never race flash-lite or cancel a Medium/High complex reasoning stream
			// on a short TTFT hedge timer; let the primary complex stream complete
			// within attemptTimeout (only falling back on actual network error/timeout).
			res, err := runOne(primaryModel, primaryReqs, primaryCfg, attemptTimeout, 0, false)
			res.RaceLanes = 1
			return res, "", err
		}

		skipModalDowngradeHedge := !isFastTierModel(primaryModel) && r.hasVisibleModalDialog()
		canHedge := !dualFire.Enabled && !skipModalDowngradeHedge && hedgeDelay > 0 &&
			(canFallback == nil || canFallback())
		complexOverloaded := primaryModel == DefaultComplexModel && r.isComplexOverloaded()
		if dualFire.ThinkingLevel == "" {
			dualFire.ThinkingLevel = thinkingLevelFromConfig(primaryCfg)
		}
		sched := r.resolveParallelRaceSchedule(primaryModel, dualFire, hedgeDelay, canHedge)
		hedgeDelay = sched.hedgeDelay
		if !dualFire.Enabled && !canHedge {
			ttftLimit := hedgeDelay
			if skipModalDowngradeHedge && ttftLimit < 6*time.Second {
				ttftLimit = 6 * time.Second
			}
			res, err := runOne(primaryModel, primaryReqs, primaryCfg, attemptTimeout, ttftLimit, false)
			res.RaceLanes = 1
			return res, "", err
		}

		type laneRacer struct {
			lane               int
			model              string
			reqs               []*genai.Content
			isPrimary          bool
			isShadow           bool
			failedOver         bool
			partCh             chan *genai.Part
			cancel             context.CancelFunc
			err                error
			usage              atomic.Pointer[genai.GenerateContentResponseUsageMetadata]
			finishReason       atomic.Pointer[genai.FinishReason]
			done               bool
			cancelledBySibling bool
		}

		overallStart := time.Now()
		racers := make([]*laneRacer, 0, 2)
		firstReadyCh := make(chan int, 4)
		doneCh := make(chan int, 4)
		var (
			wg              sync.WaitGroup
			shadowWg        sync.WaitGroup
			shadowIdx       = -1
			shadowHandedOff bool
			hedgedModel     string
		)

		shadowParent := dualFire.ShadowTurnCtx
		if shadowParent == nil {
			shadowParent = parentCtx
		}

		defer func() {
			for i, lr := range racers {
				if i == shadowIdx && shadowHandedOff {
					continue
				}
				lr.cancel()
			}
			wg.Wait()
			if !shadowHandedOff {
				shadowWg.Wait()
			}
		}()

		buildModelCfg := func(m string) *genai.GenerateContentConfig {
			if primaryCfg == nil || m == primaryModel {
				return primaryCfg
			}
			cp := *primaryCfg
			cp.MediaResolution = mediaResolutionForPlannerTurn(m, highResVision)
			if primaryCfg.ThinkingConfig != nil {
				tl := thinkingLevelForPlannerStep(m, deepReasoning, analytical, didSuperBatch, hadTrouble, step)
				if step == 0 && isFastTierModel(primaryModel) &&
					primaryCfg.ThinkingConfig.ThinkingLevel == genai.ThinkingLevelLow &&
					tl == genai.ThinkingLevelMinimal {
					tl = genai.ThinkingLevelLow
				}
				cp.ThinkingConfig = &genai.ThinkingConfig{
					ThinkingLevel: tl,
				}
			}
			return &cp
		}

		launchRacer := func(lane int, m string, reqs []*genai.Content, cfg *genai.GenerateContentConfig, rCtx context.Context, rCancel context.CancelFunc, isPrimary, isShadow, failedOver bool) int {
			lr := &laneRacer{
				lane:       lane,
				model:      m,
				reqs:       reqs,
				isPrimary:  isPrimary,
				isShadow:   isShadow,
				failedOver: failedOver,
				partCh:     make(chan *genai.Part, 32),
				cancel:     rCancel,
			}
			idx := len(racers)
			racers = append(racers, lr)
			targetWg := &wg
			if isShadow {
				targetWg = &shadowWg
			}
			targetWg.Add(1)
			go func() {
				defer targetWg.Done()
				defer func() {
					r.emitUsage(m, lr.usage.Load())
				}()
				defer close(lr.partCh)
				seq, err := r.openLaneStream(rCtx, lane, m, reqs, cfg, true)
				if err != nil {
					lr.err = err
					doneCh <- idx
					return
				}

				sentFirst := false
				var lastFinishReason genai.FinishReason
				for resp, err := range seq {
					if err != nil {
						if m == DefaultComplexModel && isBackendOverload503Error(err) {
							r.noteComplexOverload("planner_503")
						}
						lr.err = err
						if !sentFirst {
							doneCh <- idx
						}
						return
					}
					if resp != nil && resp.UsageMetadata != nil {
						lr.usage.Store(resp.UsageMetadata)
					}
					if resp == nil || len(resp.Candidates) == 0 || resp.Candidates[0] == nil {
						continue
					}
					if fr := resp.Candidates[0].FinishReason; fr != "" {
						lastFinishReason = fr
						frCopy := fr
						lr.finishReason.Store(&frCopy)
					}
					if resp.Candidates[0].Content == nil {
						continue
					}
					for _, p := range resp.Candidates[0].Content.Parts {
						if !hasInitializedPartData(p) {
							continue
						}
						select {
						case lr.partCh <- p:
							if !sentFirst {
								sentFirst = true
								select {
								case firstReadyCh <- idx:
								default:
								}
							}
						case <-rCtx.Done():
							lr.err = rCtx.Err()
							if !sentFirst {
								doneCh <- idx
							}
							return
						}
					}
				}
				if !sentFirst {
					if lr.err == nil {
						if ctxErr := rCtx.Err(); ctxErr != nil && lastFinishReason == "" {
							lr.err = ctxErr
						} else {
							lr.err = wrapEmptyModelStreamError(lastFinishReason)
						}
					}
					doneCh <- idx
				}
			}()
			return idx
		}

		nextAltLane := func(preferred int) int {
			used := make([]bool, plannerMaxParallelLanes)
			for _, lr := range racers {
				if lr.lane >= 0 && lr.lane < plannerMaxParallelLanes {
					used[lr.lane] = true
				}
			}
			if preferred >= 0 && preferred < plannerMaxParallelLanes && !used[preferred] {
				return preferred
			}
			for i := 0; i < plannerMaxParallelLanes; i++ {
				if !used[i] {
					return i
				}
			}
			if preferred >= 0 && preferred < plannerMaxParallelLanes {
				return preferred
			}
			return 0
		}

		// Wave 1 (t=0): launch single primary lane + optional Step-0 dual-fire shadow on Lane 4.
		pCtx, pCancel := context.WithTimeout(parentCtx, attemptTimeout)
		launchRacer(0, primaryModel, primaryReqs, primaryCfg, pCtx, pCancel, true, false, false)
		if dualFire.Enabled && dualFire.ShadowModel != "" {
			shadowModel := dualFire.ShadowModel
			shadowReqs := r.flattenForModelSwitch(contents)
			shadowCfg := buildModelCfg(shadowModel)
			sCtx, sCancel := context.WithTimeout(shadowParent, attemptTimeout)
			shadowIdx = launchRacer(
				plannerMaxParallelLanes-1,
				shadowModel,
				shadowReqs,
				shadowCfg,
				sCtx,
				sCancel,
				false,
				true,
				true,
			)
			hedgedModel = shadowModel
		}

		var (
			hedgeTimer *time.Timer
			hedgeC     <-chan time.Time
			graceTimer *time.Timer
			graceC     <-chan time.Time
		)
		if canHedge {
			hedgeTimer = time.NewTimer(hedgeDelay)
			hedgeC = hedgeTimer.C
		}
		stopAllTimers := func() {
			if hedgeTimer != nil {
				hedgeTimer.Stop()
				hedgeC = nil
			}
			if graceTimer != nil {
				graceTimer.Stop()
				graceC = nil
			}
		}
		defer stopAllTimers()

		allPrimaryDoneAndFailed := func() (bool, error) {
			var firstErr error
			for _, lr := range racers {
				if !lr.isPrimary {
					continue
				}
				if lr.cancelledBySibling {
					if firstErr == nil {
						firstErr = context.Canceled
					}
					continue
				}
				if !lr.done || lr.err == nil {
					return false, nil
				}
				if firstErr == nil {
					firstErr = lr.err
				}
			}
			return firstErr != nil, firstErr
		}

		allLaunchedDone := func() bool {
			for _, lr := range racers {
				if !lr.done {
					return false
				}
			}
			return true
		}

		bestError := func() (error, genai.FinishReason, int) {
			errRank := func(err error) int {
				if errors.Is(err, context.Canceled) {
					return 5
				}
				if IsCredentialOrAuthError(err) || !shouldFailoverPlanner(err) {
					return 1
				}
				if isDeterministicEmptyStreamReason(err) {
					return 2
				}
				if fr := finishReasonFromEmptyStreamErr(err); fr != "" && fr != genai.FinishReasonStop {
					return 3
				}
				return 4
			}
			var (
				bestErr  error
				bestFR   genai.FinishReason
				bestRank int
				bestIdx  = -1
			)
			for i := len(racers) - 1; i >= 0; i-- {
				if racers[i].cancelledBySibling {
					continue
				}
				err := racers[i].err
				if err == nil {
					continue
				}
				// Ignore internal grace-timer cancellation of primary lanes when
				// parentCtx is still live so the outer fallback chain can recover
				// instead of aborting the turn with a bogus context.Canceled.
				if parentCtx.Err() == nil && errors.Is(err, context.Canceled) {
					continue
				}
				var fr genai.FinishReason
				if p := racers[i].finishReason.Load(); p != nil {
					fr = *p
				}
				rank := errRank(err)
				if bestErr == nil || rank < bestRank {
					bestErr = err
					bestFR = fr
					bestRank = rank
					bestIdx = i
				}
			}
			if bestErr != nil {
				return bestErr, bestFR, bestIdx
			}
			if parentCtx.Err() != nil {
				return parentCtx.Err(), "", -1
			}
			return fmt.Errorf("ttft stall (>%s): %w", hedgeDelay, context.DeadlineExceeded), "", -1
		}

		handleWinner := func(winIdx int) (plannerStreamResult, string, error) {
			stopAllTimers()
			w := racers[winIdx]
			ttftMs := float64(time.Since(overallStart).Microseconds()) / 1000.0
			r.clearComplexOverloadIfHealthy(w.model, ttftMs)
			keepShadowForVerify := w.isPrimary && shadowIdx >= 0 && !racers[shadowIdx].done &&
				shadowParent.Err() == nil && dualFire.SupWg != nil && dualFire.OnShadowClick != nil

			for i, lr := range racers {
				if i == winIdx || (i == shadowIdx && keepShadowForVerify) {
					continue
				}
				lr.cancel()
			}

			primaryFailed, primaryErr := allPrimaryDoneAndFailed()
			if w.isShadow {
				log.Printf(
					"[adk-computer-use] fast_hands dual_fire winner=%s (beat %s at %.0fms)",
					w.model,
					primaryModel,
					ttftMs,
				)
				if onFailover != nil && primaryFailed {
					onFailover(primaryModel, w.model, primaryErr)
				}
			}

			var (
				parts             []*genai.Part
				stoppedEarly      bool
				stoppedByCallback bool
				tailToolName      string
				tailGraceUsed     time.Duration
				tailGraceTimer    *time.Timer
				tailGraceC        <-chan time.Time
				sawEndsStreamCall bool
			)
			defer func() {
				if tailGraceTimer != nil {
					tailGraceTimer.Stop()
				}
			}()
			wakeCh := r.directiveWakeSignal()
		partDrainLoop:
			for {
				select {
				case p, ok := <-w.partCh:
					if !ok {
						break partDrainLoop
					}
					parts = append(parts, p)
					if p.FunctionCall != nil && tailGraceTimer != nil {
						tailGraceTimer.Stop() // running this call is not idle stream time
						tailGraceC = nil
					}
					if onPart != nil && !onPart(p) {
						stoppedEarly = true
						stoppedByCallback = true
						break partDrainLoop
					}
					if !p.Thought && p.FunctionCall != nil {
						if endsStreamWait(p.FunctionCall.Name) {
							sawEndsStreamCall = true
							if r.hasPendingUserDirectives(r.currentTurnGen()) {
								log.Printf("[adk-computer-use] fast_hands post_tool_tail_cutoff model=%s tool=%s reason=live_user_directive", w.model, p.FunctionCall.Name)
								stoppedEarly = true
								break partDrainLoop
							}
						}
						grace := r.postToolTailGraceForModelCall(w.model, p.FunctionCall)
						if grace == 0 && tailGraceTimer != nil {
							if isGemini4ImplicitCacheOnlyModel(w.model) {
								grace = plannerImplicitCacheTailGrace
							} else {
								grace = singleToolTailGrace
							}
						}
						if grace > 0 {
							tailToolName = p.FunctionCall.Name
							tailGraceUsed = grace
							if tailGraceTimer == nil {
								tailGraceTimer = time.NewTimer(grace)
								tailGraceC = tailGraceTimer.C
							} else {
								if !tailGraceTimer.Stop() {
									select {
									case <-tailGraceTimer.C:
									default:
									}
								}
								tailGraceTimer.Reset(grace)
								tailGraceC = tailGraceTimer.C
							}
						}
					}
				case <-wakeCh:
					if (tailGraceC != nil || sawEndsStreamCall) && r.hasPendingUserDirectives(r.currentTurnGen()) {
						stoppedEarly = true
						break partDrainLoop
					}
				case <-tailGraceC:
					select {
					case p, ok := <-w.partCh:
						if !ok {
							break partDrainLoop
						}
						parts = append(parts, p)
						if onPart != nil && !onPart(p) {
							stoppedEarly = true
							stoppedByCallback = true
							break partDrainLoop
						}
					default:
					}
					log.Printf("[adk-computer-use] fast_hands post_tool_tail_cutoff model=%s tool=%s grace=%s", w.model, tailToolName, tailGraceUsed)
					stoppedEarly = true
					break partDrainLoop
				}
			}
			if tailGraceTimer != nil {
				tailGraceTimer.Stop()
			}
			if stoppedEarly {
				w.cancel()
			}

			if keepShadowForVerify {
				shadow := racers[shadowIdx]
				if !stoppedByCallback && w.err == nil {
					if primCoords := r.extractClickCoordsFromParts(parts); len(primCoords) > 0 {
						shadowHandedOff = true
						dualFire.SupWg.Add(1)
						go func(pCoords [][2]int, sr *laneRacer) {
							defer func() {
								sr.cancel()
								shadowWg.Wait()
								dualFire.SupWg.Done()
							}()
							verifyTimer := time.NewTimer(plannerShadowVerifyTimeout)
							defer verifyTimer.Stop()
							var shadowParts []*genai.Part
							reportShadow := func() {
								sCoords := r.extractClickCoordsFromParts(shadowParts)
								px, py, sx, sy, found := closestShadowClickPair(pCoords, sCoords)
								if !found {
									return
								}
								if absInt(sx-px) > plannerShadowDisagreementRadius ||
									absInt(sy-py) > plannerShadowDisagreementRadius {
									dualFire.OnShadowClick(px, py, sx, sy)
								} else if dualFire.OnShadowAgree != nil {
									dualFire.OnShadowAgree()
								}
							}
							for {
								select {
								case sp, ok := <-sr.partCh:
									if !ok {
										reportShadow()
										return
									}
									shadowParts = append(shadowParts, sp)
									if sCoords := r.extractClickCoordsFromParts(shadowParts); len(sCoords) > 0 {
										if px, py, sx, sy, found := closestShadowClickPair(
											pCoords,
											sCoords,
										); found &&
											absInt(sx-px) <= plannerShadowDisagreementRadius &&
											absInt(sy-py) <= plannerShadowDisagreementRadius {
											if dualFire.OnShadowAgree != nil {
												dualFire.OnShadowAgree()
											}
											return
										}
									}
								case <-verifyTimer.C:
									reportShadow()
									return
								case <-shadowParent.Done():
									return
								}
							}
						}(primCoords, shadow)
					} else {
						shadow.cancel()
					}
				} else {
					shadow.cancel()
				}
			}

			// Keep active modelName for subsequent steps whenever a non-primary
			// hedge/shadow lane won purely on latency or via same-model Helium failover
			// on an alternate HTTP/2 lane (zero cross-model KV cache flush).
			primaryHardFailed := primaryFailed &&
				(parentCtx.Err() != nil || !errors.Is(primaryErr, context.Canceled))
			keepPrimary := (!w.isPrimary && !primaryHardFailed) || (w.failedOver && w.model == primaryModel)
			var drainErr error
			if !stoppedEarly {
				drainErr = w.err
			}
			var winFinishReason genai.FinishReason
			if p := w.finishReason.Load(); p != nil {
				winFinishReason = *p
			}
			return plannerStreamResult{
				Model:            w.model,
				Parts:            parts,
				TTFTMs:           ttftMs,
				StreamDuration:   time.Since(overallStart),
				FailedOver:       w.failedOver,
				KeepPrimaryModel: keepPrimary,
				RaceLanes:        len(racers),
				WinnerLane:       w.lane,
				BaseContents:     w.reqs,
				Usage:            w.usage.Load(),
				FinishReason:     winFinishReason,
			}, hedgedModel, drainErr
		}

		for {
			select {
			case winIdx := <-firstReadyCh:
				return handleWinner(winIdx)

			case doneIdx := <-doneCh:
				racers[doneIdx].done = true
				// Prefer any simultaneously ready winner before cancelling siblings or returning errors.
				select {
				case winIdx := <-firstReadyCh:
					return handleWinner(winIdx)
				default:
				}
				doneRacer := racers[doneIdx]
				if !doneRacer.isShadow && isDeterministicEmptyStreamReason(doneRacer.err) {
					// Cancel active same-model siblings immediately on deterministic empty finishes
					// so we do not wait out a hedge timeout; keep cross-model siblings racing.
					for i, lr := range racers {
						if i == doneIdx || lr.done {
							continue
						}
						if lr.model == doneRacer.model {
							lr.cancel()
							lr.cancelledBySibling = true
							lr.done = true
						}
					}
				}
				if allLaunchedDone() {
					stopAllTimers()
					winLane := 0
					var winUsage *genai.GenerateContentResponseUsageMetadata
					if len(racers) > 0 {
						winLane = racers[0].lane
						winUsage = racers[0].usage.Load()
					}
					bErr, bFR, bIdx := bestError()
					if bIdx >= 0 && bIdx < len(racers) {
						winLane = racers[bIdx].lane
						winUsage = racers[bIdx].usage.Load()
					}
					return plannerStreamResult{
						Model:          primaryModel,
						StreamDuration: time.Since(overallStart),
						RaceLanes:      len(racers),
						WinnerLane:     winLane,
						BaseContents:   primaryReqs,
						Usage:          winUsage,
						FinishReason:   bFR,
					}, hedgedModel, bErr
				}

			case <-hedgeC:
				hedgeC = nil
				if parentCtx.Err() != nil || (canFallback != nil && !canFallback()) {
					continue
				}
				hedgeErrReason := fmt.Errorf(
					"%w (>%s): %w",
					errSpeculativeTTFTHedge,
					hedgeDelay,
					context.DeadlineExceeded,
				)
				launchedCrossModelHedge := false
				if isFastTierModel(primaryModel) {
					hm := ResolveComplexModel()
					hedgeCfg := buildModelCfg(hm)
					fbTimeout := fallbackStepTimeout(hm, baseStepTimeout, hedgeCfg, turnDeadline)
					if fbTimeout <= 0 {
						continue
					}
					hedgedModel = hm
					launchedCrossModelHedge = hm != primaryModel
					hedgeReqs := r.flattenForModelSwitch(contents)
					log.Printf(
						"[adk-computer-use] fast_hands hedge %s + %s (primary ttft > %s)",
						primaryModel,
						hm,
						hedgeDelay,
					)
					if onFailover != nil {
						onFailover(primaryModel, hm, hedgeErrReason)
					}
					hCtx, hCancel := context.WithTimeout(parentCtx, fbTimeout)
					launchRacer(
						plannerMaxParallelLanes-1,
						hm,
						hedgeReqs,
						hedgeCfg,
						hCtx,
						hCancel,
						false,
						false,
						true,
					)
				} else if !deepThinkingComplex {
					fbTimeout := fallbackStepTimeout(primaryModel, baseStepTimeout, primaryCfg, turnDeadline)
					if fbTimeout <= 0 {
						continue
					}
					// Same-model Helium hedge on an alternate warmed HTTP/2 lane
					// (KeepPrimaryModel=true, zero cross-model KV cache flush).
					sameLane := nextAltLane(1)
					sameTierOnly := (dualFire.VetoEscalated || dualFire.PreferSameTierHedge) &&
						primaryModel == DefaultComplexModel &&
						(!complexOverloaded || dualFire.DisableBufferedFlashBackup)
					hedgedModel = primaryModel
					log.Printf(
						"[adk-computer-use] fast_hands hedge %s (same-model fresh lane=%d, primary ttft > %s)",
						primaryModel,
						sameLane,
						hedgeDelay,
					)
					if onFailover != nil {
						onFailover(primaryModel, primaryModel, hedgeErrReason)
					}
					stCtx, stCancel := context.WithTimeout(parentCtx, fbTimeout)
					launchRacer(
						sameLane,
						primaryModel,
						primaryReqs,
						primaryCfg,
						stCtx,
						stCancel,
						false,
						false,
						!sameTierOnly,
					)
				}
				// Arm graceTimer ONLY when a cross-model hedge was launched; never
				// cancel primary lanes when racing a same-model alternate HTTP/2 lane.
				if launchedCrossModelHedge && hedgedModel != "" && hedgedModel != primaryModel {
					graceTimer = time.NewTimer(r.hedgeGraceForDelay(hedgeDelay))
					graceC = graceTimer.C
				}

			case <-graceC:
				graceC = nil
				for _, lr := range racers {
					if lr.isPrimary && !lr.done {
						lr.cancel()
					}
				}
			}
		}
	}

	primaryContents := sanitizeContentsForModel(contents, false)
	res, hedgedModel, err := runParallelRace(
		modelName,
		primaryContents,
		genCfg,
		primaryTimeout,
		r.ttftLimitForModel(modelName),
	)
	hedgedAlready := hedgedModel != ""
	if err == nil {
		return res, nil
	}
	if canFallback != nil && !canFallback() {
		return res, err
	}
	if parentCtx.Err() != nil {
		return res, err
	}
	if shouldFailoverPlanner(err) {
		fallbacks := plannerFallbackChain(modelName)
		var flattenedContents []*genai.Content
		lastErr := err
		for fbIdx, fb := range fallbacks {
			sameModelRetry := fb == modelName
			if sameModelRetry && isDeterministicEmptyStreamReason(lastErr) {
				// Deterministic truncation/policy blocks won't resolve on an identical same-model
				// retry; let the step loop nudge the model to emit a shorter or safer response.
				continue
			}
			if !sameModelRetry && hedgedAlready && (fb == hedgedModel || fb == dualFire.ShadowModel) {
				continue
			}
			if canFallback != nil && !canFallback() {
				break
			}
			if parentCtx.Err() != nil || (!turnDeadline.IsZero() && time.Until(turnDeadline) <= 0) {
				break
			}
			altLane := (fbIdx + 1) % plannerMaxParallelLanes
			if altLane == res.WinnerLane {
				altLane = (altLane + 1) % plannerMaxParallelLanes
			}
			log.Printf(
				"[adk-computer-use] fast_hands failover %s -> %s (lane=%d same_model=%v reason=%v)",
				modelName,
				fb,
				altLane,
				sameModelRetry,
				lastErr,
			)
			if onFailover != nil {
				onFailover(modelName, fb, lastErr)
			}
			fbContents := primaryContents
			fbCfg := genCfg
			if !sameModelRetry {
				if flattenedContents == nil {
					flattenedContents = r.flattenForModelSwitch(contents)
				}
				fbContents = flattenedContents
				if genCfg != nil {
					cp := *genCfg
					cp.MediaResolution = mediaResolutionForPlannerTurn(fb, highResVision)
					if genCfg.ThinkingConfig != nil {
						tl := thinkingLevelForPlannerStep(
							fb,
							deepReasoning,
							analytical,
							didSuperBatch,
							hadTrouble,
							step,
						)
						if step == 0 && isFastTierModel(modelName) &&
							genCfg.ThinkingConfig.ThinkingLevel == genai.ThinkingLevelLow &&
							tl == genai.ThinkingLevelMinimal {
							tl = genai.ThinkingLevelLow
						}
						cp.ThinkingConfig = &genai.ThinkingConfig{
							ThinkingLevel: tl,
						}
					}
					fbCfg = &cp
				}
			}
			fbTimeout := fallbackStepTimeout(fb, baseStepTimeout, fbCfg, turnDeadline)
			if fbTimeout <= 0 {
				break
			}
			fbRes, fbErr := runOneOnLane(altLane, fb, fbContents, fbCfg, fbTimeout, 0, true)
			if sameModelRetry {
				fbRes.KeepPrimaryModel = true
			}
			if fbErr == nil {
				return fbRes, nil
			}
			if canFallback != nil && !canFallback() {
				return fbRes, fbErr // calls already ran: the caller needs them for the history
			}
			if res.FinishReason == "" && fbRes.FinishReason != "" {
				res.FinishReason = fbRes.FinishReason
			}
			lastErr = fbErr
			if isDeterministicEmptyStreamReason(fbErr) {
				return fbRes, fbErr
			}
			if !shouldFailoverPlanner(fbErr) {
				break
			}
		}
	}
	return res, err
}

func (r *Planner) callModelWithFallback(
	ctx context.Context,
	modelName string,
	contents []*genai.Content,
	genCfg *genai.GenerateContentConfig,
) (*genai.GenerateContentResponse, string, error) {
	if r.generateFn != nil {
		resp, err := r.generateFn(ctx, modelName, contents, genCfg)
		if resp != nil && resp.UsageMetadata != nil {
			r.emitUsage(modelName, resp.UsageMetadata)
		}
		return resp, modelName, err
	}
	client, err := r.getClient(ctx)
	if err != nil {
		return nil, modelName, err
	}
	resp, err := client.Models.GenerateContent(ctx, modelName, contents, genCfg)
	if err == nil {
		if resp != nil && resp.UsageMetadata != nil {
			r.emitUsage(modelName, resp.UsageMetadata)
		}
		return resp, modelName, nil
	}
	if shouldFailoverPlanner(err) {
		fallbacks := plannerFallbackChain(modelName)
		for fbIdx, fb := range fallbacks {
			sameModelRetry := fb == modelName
			fbClient := client
			if sameModelRetry {
				if altClient, altErr := r.getLaneClient(
					ctx,
					(fbIdx+1)%plannerMaxParallelLanes,
				); altErr == nil &&
					altClient != nil {
					fbClient = altClient
				}
			}
			fbCfg := genCfg
			if !sameModelRetry && genCfg != nil && genCfg.ThinkingConfig != nil {
				cp := *genCfg
				cp.ThinkingConfig = &genai.ThinkingConfig{ThinkingLevel: thinkingLevelForPlannerModel(fb)}
				fbCfg = &cp
			}
			if fbResp, fbErr := fbClient.Models.GenerateContent(ctx, fb, contents, fbCfg); fbErr == nil {
				if fbResp != nil && fbResp.UsageMetadata != nil {
					r.emitUsage(fb, fbResp.UsageMetadata)
				}
				return fbResp, fb, nil
			}
		}
	}
	return nil, modelName, err
}

// TranscribePCM16k wraps raw 16 kHz s16le mono PCM audio into a WAV container
// and transcribes it via gemini-transcribe-1 (falling back to gemini-helium).
func (r *Planner) TranscribePCM16k(ctx context.Context, pcm16k []byte) (string, error) {
	if len(pcm16k) == 0 {
		return "", nil
	}
	sttModel := firstNonEmpty(strings.TrimSpace(os.Getenv("ADK_COMPUTER_USE_STT_MODEL")), DefaultSTTModel)
	wavBytes := EncodePCM16ToWAV(pcm16k)
	sttCtx, cancel := context.WithTimeout(ctx, plannerSTTTimeout)
	defer cancel()

	contents := []*genai.Content{{
		Role: genai.RoleUser,
		Parts: []*genai.Part{
			genai.NewPartFromBytes(wavBytes, "audio/wav"),
			genai.NewPartFromText(
				"Transcribe the spoken audio verbatim. Return ONLY the transcript text with standard punctuation, or empty string if silence/noise.",
			),
		},
	}}
	genCfg := &genai.GenerateContentConfig{
		Temperature:     genai.Ptr[float32](0.0),
		MaxOutputTokens: 256,
	}
	isTranscribe := strings.Contains(strings.ToLower(sttModel), "transcribe")
	if r.generateFn == nil && isTranscribe {
		// Transcribe models serve on us/eu and do not support Priority PayGo headers.
		tc, err := r.getTranscribeClient(sttCtx)
		if err != nil {
			return "", err
		}
		resp, err := tc.Models.GenerateContent(sttCtx, sttModel, contents, genCfg)
		if err == nil {
			if resp != nil && resp.UsageMetadata != nil {
				r.emitUsage(sttModel, resp.UsageMetadata)
			}
			if resp == nil {
				return "", nil
			}
			return strings.TrimSpace(resp.Text()), nil
		}
		if shouldFailoverPlanner(err) {
			for _, fb := range plannerFallbackChain(sttModel) {
				if fb == sttModel || strings.Contains(strings.ToLower(fb), "transcribe") {
					continue
				}
				fbClient, fbClientErr := r.getClient(sttCtx)
				if fbClientErr != nil {
					continue
				}
				fbCfg := *genCfg
				fbCfg.ServiceTier = serviceTierForBackend(fbClient.ClientConfig().Backend)
				if fbResp, fbErr := fbClient.Models.GenerateContent(sttCtx, fb, contents, &fbCfg); fbErr == nil {
					if fbResp != nil && fbResp.UsageMetadata != nil {
						r.emitUsage(fb, fbResp.UsageMetadata)
					}
					if fbResp == nil {
						return "", nil
					}
					return strings.TrimSpace(fbResp.Text()), nil
				}
			}
		}
		return "", err
	}
	if !isTranscribe {
		genCfg.ServiceTier = r.serviceTierForModel(sttModel)
	}
	resp, _, err := r.callModelWithFallback(sttCtx, sttModel, contents, genCfg)
	if err != nil {
		return "", err
	}
	if resp == nil {
		return "", nil
	}
	return strings.TrimSpace(resp.Text()), nil
}
