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
	"fmt"
	"log"
	"os"
	"runtime"
	"strings"
	"sync"
	"time"

	"google.golang.org/genai"
)

const (
	plannerDefaultMaxOutputTokens     = int32(8192)
	plannerExplicitCacheTTL           = 30 * time.Minute
	plannerExplicitCacheRefreshMargin = 4 * time.Minute
	plannerExplicitCacheCreateTimeout = 5 * time.Second
	plannerExplicitCacheRetryBackoff  = 2 * time.Minute
	plannerImplicitCacheWarmCooldown  = 3 * time.Minute
	plannerImplicitCacheWarmTimeout   = 12 * time.Second
)

var explicitCachingUnsupportedPhrases = []string{
	"does not support explicit context caching",
	"explicit caching is not supported for ",
	"is not supported for context caching",
}

type explicitCacheEntry struct {
	name        string
	expiresAt   time.Time
	creating    bool
	disabledTil time.Time
	unsupported bool
}

// explicitPrefixCache manages per-model Vertex AI explicit CachedContent
// resources for the ~8.6k-token static (SystemInstruction + Tools) prefix so
// Step 1 of every turn hits warm KV cache immediately across replicas.
//
// Capability is discovered dynamically per model (no hardcoded model-name
// allowlists): if a model returns 400 "does not support explicit context
// caching" (e.g. preview models), it is marked unsupported and transparently
// uses inline SystemInstruction + Tools with implicit prefix caching.
type explicitPrefixCache struct {
	mu                    sync.Mutex
	entries               map[string]*explicitCacheEntry
	scopeModelUnsupported map[string]bool
}

func explicitCacheScopeModelKey(client *genai.Client, modelName string) string {
	var (
		backend  genai.Backend
		location string
	)
	if client != nil {
		cc := client.ClientConfig()
		backend = cc.Backend
		location = strings.ToLower(strings.TrimSpace(cc.Location))
	}
	return fmt.Sprintf("%d|%s|%s", backend, location, strings.ToLower(strings.TrimSpace(modelName)))
}

func (c *explicitPrefixCache) isScopeModelUnsupportedLocked(scopeModelKey string) bool {
	if c == nil || scopeModelKey == "" || len(c.scopeModelUnsupported) == 0 {
		return false
	}
	return c.scopeModelUnsupported[scopeModelKey]
}

func (c *explicitPrefixCache) markScopeModelUnsupportedLocked(scopeModelKey string) {
	if c == nil || scopeModelKey == "" {
		return
	}
	if c.scopeModelUnsupported == nil {
		c.scopeModelUnsupported = make(map[string]bool)
	}
	c.scopeModelUnsupported[scopeModelKey] = true
}

func extractGenAIAPIError(err error) (int, string, bool) {
	if err == nil {
		return 0, "", false
	}
	var apiErr genai.APIError
	if errors.As(err, &apiErr) {
		return apiErr.Code, apiErr.Message, true
	}
	var apiErrPtr *genai.APIError
	if errors.As(err, &apiErrPtr) && apiErrPtr != nil {
		return apiErrPtr.Code, apiErrPtr.Message, true
	}
	return 0, "", false
}

// isExplicitCachingUnsupportedAPIError checks ONLY genai.APIError.Message
// (never transport errors) against ADK Go v2.11.0's three provider refusal phrases.
func isExplicitCachingUnsupportedAPIError(err error) bool {
	_, msg, isAPI := extractGenAIAPIError(err)
	if !isAPI {
		return false
	}
	low := strings.ToLower(msg)
	for _, phrase := range explicitCachingUnsupportedPhrases {
		if strings.Contains(low, phrase) {
			return true
		}
	}
	return false
}

// isMissingExplicitCacheAPIError matches Vertex AI missing/expired/forbidden
// CachedContent errors (400/404 with "cache", or 403 with "cachedcontent").
func isMissingExplicitCacheAPIError(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	code, msg, isAPI := extractGenAIAPIError(err)
	if !isAPI {
		return false
	}
	low := strings.ToLower(msg)
	switch code {
	case 400, 404:
		return strings.Contains(low, "cache")
	case 403:
		return strings.Contains(low, "cachedcontent")
	default:
		return false
	}
}

func explicitContextCacheEnabled() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv("ADK_COMPUTER_USE_EXPLICIT_CACHE")))
	return v != "0" && v != "false" && v != "off"
}

func (c *explicitPrefixCache) entryLocked(modelName string) *explicitCacheEntry {
	if c.entries == nil {
		c.entries = make(map[string]*explicitCacheEntry)
	}
	e := c.entries[modelName]
	if e == nil {
		e = &explicitCacheEntry{}
		c.entries[modelName] = e
	}
	return e
}

func configHasRunShell(cfg *genai.GenerateContentConfig) bool {
	if cfg == nil {
		return false
	}
	if strings.Contains(configSystemInstructionText(cfg), plannerJSShellDTSMarker) {
		return true
	}
	for _, t := range cfg.Tools {
		if t == nil {
			continue
		}
		for _, fd := range t.FunctionDeclarations {
			if fd != nil && fd.Name == "run_shell" {
				return true
			}
		}
	}
	return false
}

func configHasBrowserInspect(cfg *genai.GenerateContentConfig) bool {
	if cfg == nil {
		return false
	}
	if strings.Contains(configSystemInstructionText(cfg), plannerJSBrowserDTSMarker) {
		return true
	}
	return configHasToolName(cfg, "browser_inspect")
}

func configSystemInstructionText(cfg *genai.GenerateContentConfig) string {
	if cfg == nil || cfg.SystemInstruction == nil {
		return ""
	}
	for _, p := range cfg.SystemInstruction.Parts {
		if p != nil && strings.TrimSpace(p.Text) != "" {
			return p.Text
		}
	}
	return ""
}

func configHasToolName(cfg *genai.GenerateContentConfig, want string) bool {
	if cfg == nil {
		return false
	}
	for _, t := range cfg.Tools {
		if t == nil {
			continue
		}
		for _, fd := range t.FunctionDeclarations {
			if fd != nil && fd.Name == want {
				return true
			}
		}
	}
	return false
}

func explicitCacheKeyFull(modelName string, enableRunShell, enableBrowserInspect, osworldLongHorizon bool) string {
	var b strings.Builder
	b.WriteString(modelName)
	if enableRunShell {
		b.WriteString("|run_shell")
	}
	if enableBrowserInspect {
		b.WriteString("|cdp")
	}
	if osworldLongHorizon {
		b.WriteString("|osworld_long_horizon")
	}
	b.WriteString("|js=")
	b.WriteString(jsActionsMode())
	return b.String()
}

func isGemini4ImplicitCacheOnlyModel(modelName string) bool {
	low := strings.ToLower(strings.TrimSpace(modelName))
	return strings.Contains(low, "gemini-4-") || strings.Contains(low, "helium")
}

// warmImplicitPrefixCacheAsync populates the ~10k-token implicit KV cache
// (SystemInstruction + Tools) for implicit-cache models like gemini-helium
// using a single 1-output-token request off the critical path (3m cooldown).
func isLoopbackTestBaseURL(raw string) bool {
	low := strings.ToLower(strings.TrimSpace(raw))
	if low == "" {
		return false
	}
	return strings.Contains(low, "127.0.0.1") || strings.Contains(low, "localhost") || strings.Contains(low, "[::1]")
}

type implicitWarmSpec struct {
	label          string
	browserInspect bool
	highRes        bool
	thinking       genai.ThinkingLevel
}

// buildPlannerStep1StaticConfig constructs the canonical Turn-0 GenerateContentConfig
// shared by Planner's Step-1 loop and implicit KV-cache warmups so SystemInstruction,
// Tools, MediaResolution, ThinkingConfig, ServiceTier, and Temperature never drift.
func buildPlannerStep1StaticConfig(
	modelName string,
	enableRunShell, enableBrowserInspect, highRes, deepThinking, pointOnly, questionOnly bool,
) *genai.GenerateContentConfig {
	sysInstruction := plannerJSOnlySystemInstruction
	if !pointOnly && !questionOnly && enableRunShell && deepThinking {
		sysInstruction = plannerJSOnlyOSWorldSystemInstruction
	}
	turnTools := buildPlannerToolsWithFullOptions(pointOnly, enableRunShell, enableBrowserInspect)
	turnTools, sysInstruction = applyJSActionsToToolsAndPrompt(turnTools, sysInstruction, pointOnly, questionOnly)
	return &genai.GenerateContentConfig{
		SystemInstruction: &genai.Content{
			Role:  genai.RoleUser,
			Parts: []*genai.Part{genai.NewPartFromText(sysInstruction)},
		},
		Tools:           turnTools,
		MediaResolution: mediaResolutionForPlannerTurn(modelName, highRes),
		ThinkingConfig:  &genai.ThinkingConfig{ThinkingLevel: thinkingLevelForPlannerTurn(modelName, deepThinking)},
		ServiceTier:     serviceTierForModel(modelName),
		Temperature:     genai.Ptr[float32](0.1),
		MaxOutputTokens: plannerDefaultMaxOutputTokens,
	}
}

func buildExplicitCachePrefix(enableRunShell, enableBrowserInspect, osworldLongHorizon bool) (string, []*genai.Tool) {
	sysInstr := plannerJSOnlySystemInstruction
	if enableRunShell && osworldLongHorizon {
		sysInstr = plannerJSOnlyOSWorldSystemInstruction
	}
	cacheTools, cacheSys := applyJSActionsToToolsAndPrompt(
		buildPlannerToolsWithFullOptions(false, enableRunShell, enableBrowserInspect),
		sysInstr,
		false,
		false,
	)
	return cacheSys, cacheTools
}

func buildImplicitWarmSpecs(modelName string) []implicitWarmSpec {
	baseThinking := thinkingLevelForPlannerTurn(modelName, false)
	specs := []implicitWarmSpec{
		{label: "desktop", browserInspect: false, highRes: true, thinking: baseThinking},
		{label: "desktop_medium", browserInspect: false, highRes: false, thinking: baseThinking},
		{label: "cdp", browserInspect: true, highRes: false, thinking: baseThinking},
		{label: "cdp_high", browserInspect: true, highRes: true, thinking: baseThinking},
	}
	deepThinking := thinkingLevelForPlannerStep(modelName, true, true, false, false, 0)
	if deepThinking != baseThinking {
		specs = append(specs,
			implicitWarmSpec{
				label:          "desktop_deep",
				browserInspect: false,
				highRes:        true,
				thinking:       deepThinking,
			},
			implicitWarmSpec{
				label:          "cdp_deep",
				browserInspect: true,
				highRes:        true,
				thinking:       deepThinking,
			},
		)
	}
	return specs
}

func buildImplicitWarmConfig(modelName string, spec implicitWarmSpec) *genai.GenerateContentConfig {
	cfg := buildPlannerStep1StaticConfig(modelName, false, spec.browserInspect, spec.highRes, false, false, false)
	if spec.thinking != "" {
		cfg.ThinkingConfig = &genai.ThinkingConfig{ThinkingLevel: spec.thinking}
	}
	// Keep MaxOutputTokens identical to Step 1 (plannerDefaultMaxOutputTokens) so
	// thinking-enabled warmups never miss cache on max_tokens mismatch; rely on
	// "Reply with OK." for tiny output.
	return cfg
}

func (r *Planner) isExplicitCacheModelUnsupported(client *genai.Client, modelName string) bool {
	if r == nil || client == nil || strings.TrimSpace(modelName) == "" {
		return false
	}
	scopeKey := explicitCacheScopeModelKey(client, modelName)
	r.prefixCache.mu.Lock()
	defer r.prefixCache.mu.Unlock()
	return r.prefixCache.isScopeModelUnsupportedLocked(scopeKey)
}

func (r *Planner) warmImplicitPrefixCacheAsync(client *genai.Client, modelName string) {
	modelName = strings.TrimSpace(modelName)
	if r == nil || client == nil || modelName == "" || !explicitContextCacheEnabled() ||
		!isGemini4ImplicitCacheOnlyModel(modelName) {
		return
	}
	if r.onImplicitWarmTriggered != nil {
		r.onImplicitWarmTriggered(modelName, "")
	}
	// Only skip local httptest servers; AI Studio clients populate HTTPOptions.BaseURL
	// with https://generativelanguage.googleapis.com/ and MUST warm the implicit cache!
	if r.cfg.GenAIClient != nil || r.generateFn != nil || r.generateStreamFn != nil || r.generateStreamLaneFn != nil ||
		strings.TrimSpace(r.prewarmURL) != "" ||
		isLoopbackTestBaseURL(client.ClientConfig().HTTPOptions.BaseURL) {
		return
	}
	cacheKey := "implicit|" + modelName + "|js=" + jsActionsMode()
	now := r.now()
	r.prefixCache.mu.Lock()
	e := r.prefixCache.entryLocked(cacheKey)
	if e.creating || now.Before(e.expiresAt) || now.Before(e.disabledTil) {
		r.prefixCache.mu.Unlock()
		return
	}
	e.creating = true
	r.prefixCache.mu.Unlock()

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), plannerImplicitCacheWarmTimeout)
		defer cancel()
		t0 := time.Now()
		// Pad warm-up user text past Gemini 4's 2,055-token trailing recompute window.
		warmText := strings.Repeat(
			"warmup context padding token block for prefix cache alignment. ",
			220,
		) + "\nReply with OK."
		cdpEnvActive := strings.TrimSpace(os.Getenv("ADK_COMPUTER_USE_CDP_URL")) != "" ||
			strings.EqualFold(strings.TrimSpace(os.Getenv("ADK_COMPUTER_USE_HOST")), "cdp")
		cdpActive := cdpEnvActive || r.seenBrowserInspector.Load()
		skipCDP := runtime.GOOS == "darwin" && !cdpActive
		allSpecs := buildImplicitWarmSpecs(modelName)
		specs := make([]implicitWarmSpec, 0, len(allSpecs))
		for _, sp := range allSpecs {
			if sp.browserInspect && skipCDP {
				continue
			}
			specs = append(specs, sp)
		}
		if cdpActive {
			// Order CDP specs first when a CDP host/BrowserInspector is active so
			// cdp / cdp_high / cdp_deep finish before Turn 1 starts.
			ordered := make([]implicitWarmSpec, 0, len(specs))
			for _, sp := range specs {
				if sp.browserInspect {
					ordered = append(ordered, sp)
				}
			}
			for _, sp := range specs {
				if !sp.browserInspect {
					ordered = append(ordered, sp)
				}
			}
			specs = ordered
		}
		sem := make(chan struct{}, 3)
		var wg sync.WaitGroup
		var anyOK bool
		var mu sync.Mutex
		for _, sp := range specs {
			wg.Add(1)
			go func(spec implicitWarmSpec) {
				defer wg.Done()
				select {
				case sem <- struct{}{}:
					defer func() { <-sem }()
				case <-ctx.Done():
					return
				}
				cfg := buildImplicitWarmConfig(modelName, spec)
				cfg.ServiceTier = serviceTierForBackend(client.ClientConfig().Backend)
				resp, err := client.Models.GenerateContent(ctx, modelName, []*genai.Content{{
					Role:  genai.RoleUser,
					Parts: []*genai.Part{genai.NewPartFromText(warmText)},
				}}, cfg)
				if err != nil {
					log.Printf(
						"[adk-computer-use] implicit_cache warm[%s] skipped (%s): %v",
						spec.label,
						modelName,
						err,
					)
					return
				}
				mu.Lock()
				anyOK = true
				mu.Unlock()
				var promptTok, cachedTok int32
				if resp != nil && resp.UsageMetadata != nil {
					promptTok = resp.UsageMetadata.PromptTokenCount
					cachedTok = resp.UsageMetadata.CachedContentTokenCount
				}
				log.Printf("[adk-computer-use] implicit_cache warmed[%s] (%s, prompt_tok=%d cached_tok=%d lat=%dms)",
					spec.label, modelName, promptTok, cachedTok, time.Since(t0).Milliseconds())
			}(sp)
		}
		wg.Wait()
		r.prefixCache.mu.Lock()
		e := r.prefixCache.entryLocked(cacheKey)
		e.creating = false
		if !anyOK {
			e.disabledTil = r.now().Add(plannerExplicitCacheRetryBackoff)
		} else {
			e.expiresAt = r.now().Add(plannerImplicitCacheWarmCooldown)
		}
		r.prefixCache.mu.Unlock()
	}()
}

// ensureExplicitCacheAsync triggers non-blocking background creation of the
// explicit CachedContent resource for modelName on Vertex AI so it is ready
// before the first Planner step without adding startup latency.
func (r *Planner) ensureExplicitCacheAsync(client *genai.Client, modelName string) {
	r.ensureExplicitCacheAsyncWithFullTools(client, modelName, false, false, false)
}

func (r *Planner) ensureExplicitCacheAsyncWithFullTools(
	client *genai.Client,
	modelName string,
	enableRunShell, enableBrowserInspect, osworldLongHorizon bool,
) {
	modelName = strings.TrimSpace(modelName)
	if r == nil || client == nil || modelName == "" || !explicitContextCacheEnabled() {
		return
	}
	if client.ClientConfig().Backend != genai.BackendVertexAI {
		return
	}
	if r.generateFn != nil || r.generateStreamFn != nil || r.generateStreamLaneFn != nil {
		return
	}
	cacheKey := explicitCacheKeyFull(modelName, enableRunShell, enableBrowserInspect, osworldLongHorizon)
	scopeKey := explicitCacheScopeModelKey(client, modelName)
	cacheSys, cacheTools := buildExplicitCachePrefix(enableRunShell, enableBrowserInspect, osworldLongHorizon)
	now := r.now()
	r.prefixCache.mu.Lock()
	e := r.prefixCache.entryLocked(cacheKey)
	if e.unsupported || r.prefixCache.isScopeModelUnsupportedLocked(scopeKey) || e.creating ||
		now.Before(e.disabledTil) {
		r.prefixCache.mu.Unlock()
		return
	}
	if e.name != "" && now.Add(plannerExplicitCacheRefreshMargin).Before(e.expiresAt) {
		r.prefixCache.mu.Unlock()
		return
	}
	e.creating = true
	r.prefixCache.mu.Unlock()

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), plannerExplicitCacheCreateTimeout)
		defer cancel()
		t0 := time.Now()
		cc, err := client.Caches.Create(ctx, modelName, &genai.CreateCachedContentConfig{
			SystemInstruction: &genai.Content{
				Role:  genai.RoleUser,
				Parts: []*genai.Part{genai.NewPartFromText(cacheSys)},
			},
			Tools: cacheTools,
			TTL:   plannerExplicitCacheTTL,
		})
		r.prefixCache.mu.Lock()
		e := r.prefixCache.entryLocked(cacheKey)
		e.creating = false
		if err != nil || cc == nil || strings.TrimSpace(cc.Name) == "" {
			unsupported := isExplicitCachingUnsupportedAPIError(err)
			if unsupported {
				e.unsupported = true
				r.prefixCache.markScopeModelUnsupportedLocked(scopeKey)
			} else {
				e.disabledTil = r.now().Add(plannerExplicitCacheRetryBackoff)
			}
			r.prefixCache.mu.Unlock()
			if !unsupported && err != nil {
				log.Printf("[adk-computer-use] explicit_cache create skipped (%s): %v", cacheKey, err)
			}
			// Always fall back to implicit prefix warmup on any create failure
			// (403 IAM, 429, 503, timeout, or refusal) so Step 1 never stays cold.
			r.warmImplicitPrefixCacheAsync(client, modelName)
			return
		}
		e.name = cc.Name
		if !cc.ExpireTime.IsZero() {
			e.expiresAt = cc.ExpireTime
		} else {
			e.expiresAt = r.now().Add(plannerExplicitCacheTTL)
		}
		r.prefixCache.mu.Unlock()
		tok := int32(0)
		if cc.UsageMetadata != nil {
			tok = cc.UsageMetadata.TotalTokenCount
		}
		log.Printf("[adk-computer-use] explicit_cache ready model=%s tokens=%d lat=%.0fms",
			cacheKey, tok, float64(time.Since(t0).Microseconds())/1000.0)
	}()
}

// applyExplicitCacheIfEligible returns a shallow clone of cfg referencing the
// live Vertex AI CachedContent resource (with SystemInstruction/Tools cleared
// per Vertex mutual-exclusion rules) when eligible, or cfg unchanged otherwise.
func (r *Planner) applyExplicitCacheIfEligible(
	client *genai.Client,
	modelName string,
	cfg *genai.GenerateContentConfig,
) (*genai.GenerateContentConfig, bool) {
	modelName = strings.TrimSpace(modelName)
	if r == nil || client == nil || cfg == nil || modelName == "" || !explicitContextCacheEnabled() {
		return cfg, false
	}
	if client.ClientConfig().Backend != genai.BackendVertexAI {
		return cfg, false
	}
	// Only apply to standard full-tool desktop turns (not pointOnly or lean dynamic profile).
	if cfg.CachedContent != "" || configHasComputerUse(cfg) || len(cfg.Tools) == 0 || cfg.SystemInstruction == nil {
		return cfg, false
	}
	sysText := configSystemInstructionText(cfg)
	if strings.Contains(sysText, plannerJSProactiveWatchActAddendum) {
		return cfg, false
	}
	osworldLongHorizon := strings.HasPrefix(sysText, plannerJSOnlyOSWorldSystemInstruction)
	isStandard := strings.HasPrefix(sysText, plannerJSOnlySystemInstruction)
	if !isStandard && !osworldLongHorizon {
		return cfg, false
	}
	enableRunShell := configHasRunShell(cfg)
	enableBrowserInspect := configHasBrowserInspect(cfg)
	cacheKey := explicitCacheKeyFull(modelName, enableRunShell, enableBrowserInspect, osworldLongHorizon)
	scopeKey := explicitCacheScopeModelKey(client, modelName)
	now := r.now()
	r.prefixCache.mu.Lock()
	e := r.prefixCache.entryLocked(cacheKey)
	unsupported := e.unsupported || r.prefixCache.isScopeModelUnsupportedLocked(scopeKey)
	name := ""
	if !unsupported && e.name != "" && now.Add(30*time.Second).Before(e.expiresAt) {
		name = e.name
	}
	r.prefixCache.mu.Unlock()
	if unsupported {
		return cfg, false
	}
	if name == "" {
		r.ensureExplicitCacheAsyncWithFullTools(
			client,
			modelName,
			enableRunShell,
			enableBrowserInspect,
			osworldLongHorizon,
		)
		return cfg, false
	}
	cp := *cfg
	cp.CachedContent = name
	cp.SystemInstruction = nil
	cp.Tools = nil
	cp.ToolConfig = nil
	return &cp, true
}

// invalidateExplicitCacheOnAPIError invalidates ONLY the matching cached
// resource when the server returns a missing-cache error (400/404 with "cache",
// or 403 with "cachedcontent"). Transient 429/503/500, generic 400s, and
// canceled contexts leave all cache entries intact.
func (r *Planner) invalidateExplicitCacheOnAPIError(cacheName string, err error) {
	if r == nil || err == nil {
		return
	}
	cacheName = strings.TrimSpace(cacheName)
	if cacheName == "" || !isMissingExplicitCacheAPIError(err) {
		return
	}
	r.prefixCache.mu.Lock()
	for _, e := range r.prefixCache.entries {
		if e != nil && e.name == cacheName {
			e.name = ""
			e.expiresAt = time.Time{}
			e.disabledTil = r.now().Add(plannerExplicitCacheRetryBackoff)
		}
	}
	r.prefixCache.mu.Unlock()
}
