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
	"math"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/runner"
	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"

	"github.com/google/adk-recipes/core/go/computer-use/internal/decisions/clickdriver"
	"github.com/google/adk-recipes/core/go/computer-use/internal/host/cdp"
	"github.com/google/adk-recipes/core/go/computer-use/internal/jscanvas"
	"github.com/google/adk-recipes/core/go/computer-use/internal/overlays"
	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/core/go/computer-use/internal/recorder"
	"github.com/google/adk-recipes/core/go/computer-use/internal/store"
)

const (
	plannerMaxSteps                   = 16
	plannerMaxStepsLong               = 120
	plannerMaxBatchSteps              = 36
	plannerMaxAutoBatchWaitMs         = 120
	plannerAsyncSubmitSettleDelay     = 700 * time.Millisecond
	plannerAsyncSubmitSettleThreshold = 500 * time.Millisecond
	plannerExecChunkSize              = 4
	plannerMaxRetainedFrames          = 23
	plannerFramePruneTarget           = 15
	plannerMaxRetainedViewFileImages  = 4
	plannerKeepRecentStepPairs        = 23
	plannerCompactTargetPairs         = 15
	plannerLongMaxRetainedFrames      = 23
	plannerLongKeepRecentStepPairs    = 23
	plannerLongCompactTargetPairs     = 15
	plannerCompactPromptTokens        = 200_000
	plannerTokenCompactMinPairs       = 8
	plannerMaxRecentStepHistory       = 24
	plannerFrameMaxW                  = 1280
	plannerFrameMaxH                  = 840
	plannerFrameQuality               = 72
	plannerDeepFrameMaxW              = 1280
	plannerDeepFrameMaxH              = 840
	plannerDeepFrameQuality           = 75
	plannerTurnTimeout                = 45 * time.Second
	plannerLongTurnTimeout            = 10 * time.Minute
	plannerShellLongTurnTimeout       = 20 * time.Minute
	plannerStepTimeout                = 15 * time.Second
	plannerFlashLiteStepTimeout       = 8 * time.Second
	plannerLongStepTimeout            = 30 * time.Second
	plannerShellLongStepTimeout       = 45 * time.Second
	plannerDeepThinkingStepTimeout    = 45 * time.Second
	plannerNeonLowStepTimeout         = 120 * time.Second
	plannerNeonDeepStepTimeout        = 150 * time.Second
	plannerPrecisionLocateTimeout     = 900 * time.Millisecond
	plannerBitmapLocateTimeout        = 2500 * time.Millisecond
	plannerProgressPulseInitial       = 3500 * time.Millisecond
	plannerProgressPulseInterval      = 4500 * time.Millisecond
	viewFileInlineImageMarker         = "[view_file inline image:"
)

func stepTimeoutForModel(modelName string, baseTimeout time.Duration) time.Duration {
	if strings.Contains(strings.ToLower(modelName), "flash-lite") && baseTimeout > plannerFlashLiteStepTimeout {
		return plannerFlashLiteStepTimeout
	}
	return baseTimeout
}

func heliumStepTimeoutOverride() time.Duration {
	raw := strings.TrimSpace(os.Getenv("ADK_COMPUTER_USE_HELIUM_STEP_TIMEOUT_MS"))
	if raw == "" {
		return 0
	}
	ms, err := strconv.Atoi(raw)
	if err != nil || ms <= 0 {
		return 0
	}
	return time.Duration(ms) * time.Millisecond
}

func stepTimeoutForTurnStep(
	modelName string,
	baseTimeout time.Duration,
	cfg *genai.GenerateContentConfig,
) time.Duration {
	timeout := stepTimeoutForModel(modelName, baseTimeout)
	deepThinking := isDeepThinkingConfig(cfg)
	if isNeonModel(modelName) {
		if deepThinking {
			if timeout < plannerNeonDeepStepTimeout {
				timeout = plannerNeonDeepStepTimeout
			}
		} else if timeout < plannerNeonLowStepTimeout {
			timeout = plannerNeonLowStepTimeout
		}
		return timeout
	}
	if strings.Contains(strings.ToLower(modelName), "helium") {
		if override := heliumStepTimeoutOverride(); override > 0 {
			timeout = override
		}
	}
	if deepThinking {
		if timeout < plannerDeepThinkingStepTimeout {
			timeout = plannerDeepThinkingStepTimeout
		}
	}
	return timeout
}

func formatProgressPulseStatus(step int, phase string, tick int) string {
	if clean := strings.TrimSpace(phase); clean != "" {
		return clean
	}
	if step <= 1 {
		if tick%2 == 1 {
			return "Planning next move…"
		}
		return "Looking at screen…"
	}
	if tick%2 == 1 {
		return "Looking at screen…"
	}
	return "Planning next move…"
}

func formatToolProgressPhase(name string, args map[string]any) (string, bool) {
	switch name {
	case "click", "double_click", "triple_click", "right_click":
		return "Clicking…", false
	case "type_text", "press_key", "hotkey":
		return "Typing…", false
	case "scroll":
		return "Scrolling…", false
	case "drag":
		return "Dragging…", false
	case "open_app":
		app := strings.TrimSpace(argString(args, "app"))
		if app != "" && !strings.ContainsAny(app, "\r\n\t") && len([]rune(app)) <= 18 {
			return "Opening " + app + "…", true
		}
		return "Opening app…", true
	case "open_url":
		return "Opening page…", true
	case "browser_act":
		return "Browsing…", true
	case "browser_inspect":
		return "Reading page…", true
	case "act_batch", "run_js", "uncomment_stage":
		return "Acting…", false
	case "run_shell":
		return "Running command…", true
	case "view_file", "recall_doc":
		return "Reading file…", true
	case "wait", "wait_for_change", "wait_seconds":
		return "Waiting for screen…", true
	case "draw_annotation", "show_card", "update_card":
		return "Updating overlay…", false
	default:
		return "", false
	}
}

func (r *Planner) bannerOverlayTTL() float64 {
	if r == nil || r.cfg.Settings == nil {
		return protocol.DefaultSettings().OverlayFadeS
	}
	ttl := r.resolveOverlayTTL(nil, false)
	// Honor overlay_fade_s <= 0 ("Off / stay until dismissed") since ShowText treats 0 as sticky.
	if math.IsNaN(ttl) || math.IsInf(ttl, 0) || ttl <= 0 {
		return 0
	}
	return ttl
}

// TurnOptions configures a single Planner turn.
type TurnOptions struct {
	PointOnly                  bool
	DisablePointOnlyAutoDetect bool
	QuestionOnly               bool
	DeepReasoning              bool
	DeepScore                  float64
	StartComplex               bool
	// Autonomous indicates a background/proactive turn (e.g. ReactiveFunnel)
	// that MUST NOT reset the RunawayGuard consecutive-action counter via NoteUserInput.
	Autonomous bool
	// AXDecisionsEvaluatedFrameID records the FrameID already evaluated by
	// Tier-1 DecisionsRouter (with AX controls) so Tier-1.5 skips a redundant
	// second gemini-decision-2 round-trip on the exact same frame.
	AXDecisionsEvaluatedFrameID int64
	// AudioWAV carries a 16 kHz s16le mono WAV clip for Direct-Audio multimodal
	// Fast-Hands turns (bypassing Gemini Live WebSocket STT when voice_output=false).
	AudioWAV []byte
	// OnAudioTranscript is an optional callback invoked when a local transcript
	// hint or model-surfaced transcript is available for an AudioWAV turn.
	OnAudioTranscript func(text string)
	// SandboxPassword optionally carries the non-interactive sudo password
	// advertised by an isolated sandbox bridge host (e.g. osworld_bridge).
	SandboxPassword string
	// HostMaxSteps optionally carries the host benchmark's step budget for
	// gentle mid-turn O(1) bulk-pivot reminders (never caps maxSteps early).
	HostMaxSteps int
	// EnableRunShell exposes the native run_shell tool and shell/document
	// lifecycle prompt directive ONLY when the connected host explicitly
	// advertises the "run_shell" capability.
	EnableRunShell bool
	// BrowserInspector optionally attaches a read-only Chrome CDP inspector
	// (real desktop Chrome or OSWorld forwarded chromium_port) to expose
	// browser_inspect(action="tabs"|"text"|"dom") and feed live page text into
	// pre-commit and pre-exit verification.
	BrowserInspector BrowserInspector
	// EpisodeID optionally identifies a multi-turn task episode (e.g. across
	// ask_user replies or recovery re-arms) so save_note working memory persists
	// across turns of the same task and resets cleanly on a new episode.
	EpisodeID string
	// CommitGate optionally gates speculative execution so Step-0 frame capture,
	// prompt assembly, and LLM streaming overlap with DecisionsRouter while
	// guaranteeing zero OS tool calls, overlays, transcripts, or history writes
	// if the speculative turn is rejected.
	CommitGate *TurnCommitGate
	// Inbox optionally attaches a caller-owned TurnInbox created at BeginTurn
	// so mid-turn voice appends, Shadow STT corrections, and retractions land
	// immediately with zero startup buffering or polling. When nil, Planner
	// creates a turn-scoped TurnInbox internally.
	Inbox *TurnInbox
	// OnSpeculativeActionReady is optionally invoked at the top of awaitCommit
	// when a speculative Flash-Lite turn produces its first Step-1 FunctionCall
	// or final text commit point (never on progress pulse ticks).
	OnSpeculativeActionReady func()
	// SkipInitialFrameRefresh skips the redundant WaitForFrameAfter stale check
	// when the caller already refreshed the frame for this turn.
	SkipInitialFrameRefresh bool
	// SkipDecisionGate bypasses DecisionHands and legacy AX/OCR click fastpaths
	// so speculative Flash-Lite turns stream Step 1 immediately without a
	// redundant Decision call.
	SkipDecisionGate bool
	// PrecomputedDecision carries a Step-1 ClickPrediction already evaluated by
	// the single Decision chokepoint so decision_hands executes Step 1 at 0ms extra LLM wait.
	PrecomputedDecision *clickdriver.ClickPrediction
	// PrecomputedDOMHash binds PrecomputedDecision to the exact DOM snapshot it
	// was evaluated against; Step 1 discards it if the page changed in between.
	PrecomputedDOMHash string
	// CanvasOp carries an optional pre-validated DecisionCanvasOp built from the
	// Canvas manifest (OpRun / OpClick / OpScroll / OpIgnore + optional Check).
	CanvasOp *jscanvas.DecisionCanvasOp
}

// BrowserInspector is the minimal read-only CDP interface implemented by *cdp.AttachedInspector.
type BrowserInspector interface {
	InspectTabs(ctx context.Context) ([]cdp.InspectedTab, error)
	InspectText(ctx context.Context, tabIdx int, maxChars int) (cdp.InspectedTab, string, error)
	InspectDOM(
		ctx context.Context,
		tabIdx int,
		filter string,
		maxItems int,
	) (cdp.InspectedTab, []cdp.InspectedDOMItem, error)
}

// BrowserActor is an optional extension implemented by *cdp.AttachedInspector
// for batched user-equivalent DOM interactions (fill, click, select, press,
// wait_for, scroll) over an attached loopback Chrome CDP session.
type BrowserActor interface {
	ExecuteDOMBatch(ctx context.Context, tabIdx int, ops []cdp.BrowserActOp) (cdp.BrowserActResult, error)
}

// TurnResult captures the outcome and telemetry of one Planner turn.
type TurnResult struct {
	Model             string   `json:"model"`
	Source            string   `json:"source"` // "ocr_decisions_fastpath" | "planner"
	Steps             int      `json:"steps"`
	ToolCalls         int      `json:"tool_calls"`
	Tools             []string `json:"tools,omitempty"`
	Text              string   `json:"text,omitempty"`
	ExitPath          string   `json:"exit_path,omitempty"`
	LatencyMs         float64  `json:"latency_ms"`
	TTFTMs            float64  `json:"ttft_ms,omitempty"`
	LLMMs             float64  `json:"llm_ms,omitempty"`
	ExecMs            float64  `json:"exec_ms,omitempty"`
	ReactMs           float64  `json:"react_ms,omitempty"`
	FrameAgeMs        float64  `json:"frame_age_ms,omitempty"`
	StoppedForGate    bool     `json:"stopped_for_gate,omitempty"`
	StoppedForYield   bool     `json:"stopped_for_yield,omitempty"`
	HitStepLimit      bool     `json:"hit_step_limit,omitempty"`
	CompletedNormally bool     `json:"completed_normally,omitempty"`
	Infeasible        bool     `json:"infeasible,omitempty"`
	AskUser           bool     `json:"ask_user,omitempty"`
	StillWatching     bool     `json:"still_watching,omitempty"`
	PendingPlanSteps  int      `json:"pending_plan_steps,omitempty"`
	MutatingSteps     int      `json:"mutating_steps,omitempty"`
	SupervisorVetoes  int      `json:"supervisor_vetoes,omitempty"`
	StepRecoveries    int      `json:"step_recoveries,omitempty"`
	IgnoredNOOP       bool     `json:"ignored_noop,omitempty"`
	Cancelled         bool     `json:"cancelled,omitempty"`
	PendingDirectives []string `json:"pending_directives,omitempty"`
}

// Planner executes directed user utterances via a crisp-frame
// GenerateContentStream multi-step tool loop powered by gemini-3.5-flash-lite
// / gemini-3.8-flash (with OCR+Decisions click fastpath ahead of it),
// avoiding Gemini Live overhead when full-duplex spoken audio is not required.
type Planner struct {
	cfg   Config
	clock func() time.Time

	clientMu         sync.Mutex
	client           *genai.Client
	transcribeClient *genai.Client
	lanePool         [plannerMaxParallelLanes]*genai.Client
	laneHTTP         [plannerMaxParallelLanes]*http.Client

	prewarmMu            sync.Mutex
	lastPrewarmAt        time.Time
	prefixCache          explicitPrefixCache
	seenBrowserInspector atomic.Bool

	turnMu                    sync.Mutex
	turnCancel                context.CancelFunc
	turnCommitGate            *TurnCommitGate
	turnGen                   uint64
	activeTurnAutonomous      bool
	activeTurnMutated         bool
	activeTurnMutationsFenced atomic.Bool
	activeTurnIntent          string
	activeEligibleAppend      bool
	activeInbox               *TurnInbox
	activeMutatedSteps        atomic.Int32

	jsCanvasMu       sync.Mutex
	jsCanvas         *jscanvas.Canvas
	lastCanvasTickMu sync.Mutex
	lastCanvasTick   string

	refCacheMu       sync.RWMutex
	refCoordCache    map[int]parsedAXControl
	refCacheBundleID string
	refCacheURLHost  string

	fullscreenMu           sync.Mutex
	lastFullscreenToggleAt time.Time

	episodeMu  sync.Mutex
	episodeID  string
	episodeMem *turnWorkingMemory

	turnWorkflowOnce sync.Once
	turnWorkflow     agent.Agent
	turnRunner       *runner.Runner
	turnSessions     session.Service
	turnWorkflowErr  error
	turnSessionSeq   atomic.Uint64

	// Optional test hooks replacing genai GenerateContent / GenerateContentStream
	// and gemini-helium supervisor calls, plus configurable TTFT / recovery timing.
	generateFn                func(ctx context.Context, model string, contents []*genai.Content, cfg *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error)
	generateStreamFn          func(ctx context.Context, model string, contents []*genai.Content, cfg *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error]
	generateStreamLaneFn      func(ctx context.Context, lane int, model string, contents []*genai.Content, cfg *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error]
	supervisorFn              func(ctx context.Context, mode, goal string, frameBytes []byte, contextBlock string) (string, error)
	waitSecondsSleepFn        func(ctx context.Context, d time.Duration) error
	rateLimit429SleepFn       func(ctx context.Context, d time.Duration) error
	ttftTimeout               time.Duration
	turnTimeoutOverride       time.Duration
	backupLaunchDelay         time.Duration
	backupCommitDelay         time.Duration
	recoveryBackoff           time.Duration
	parallelLanesOverride     int
	prewarmURL                string
	prewarmTransportFn        func() *http.Transport
	prewarmJSCanvasFn         func(context.Context)
	onImplicitWarmTriggered   func(modelName, familyFilter string)
	enableDualFireInTest      bool
	disableStartComplex       bool
	skipFastCleanAuditInTest  bool
	skipSettleDelayInTest     bool
	progressPulseInitial      time.Duration
	progressPulseInterval     time.Duration
	lastVisibleActivityNanos  atomic.Int64
	complexOverloadUntilNanos atomic.Int64
}

// HasActiveMutations reports whether the currently running turn has executed at least one mutating action.
func (r *Planner) HasActiveMutations() bool {
	return r != nil && r.activeMutatedSteps.Load() > 0
}

func (r *Planner) recordActiveMutation(gen uint64) {
	if r == nil || gen == 0 {
		return
	}
	r.turnMu.Lock()
	if r.turnGen == gen {
		r.activeMutatedSteps.Add(1)
		r.activeTurnMutated = true
	}
	r.turnMu.Unlock()
}

const (
	missingCredentialsNotice = "No Gemini credentials configured. Add a Gemini API key or Vertex AI project in Settings (or set GEMINI_API_KEY)."
	authFailureNotice        = "Gemini authentication failed. Check or configure your Gemini API key or Vertex AI project in Settings (or set GEMINI_API_KEY)."
)

func stripClientConfigDump(low string) string {
	// Strip genai.ClientConfig struct dumps so field names like
	// "Timeout:(*time.Duration)(nil)" never falsely match "timeout".
	if idx := strings.Index(low, "clientconfig:"); idx >= 0 {
		return low[:idx]
	}
	return low
}

func hasHTTPStatusToken(low, code string) bool {
	start := 0
	for {
		idx := strings.Index(low[start:], code)
		if idx < 0 {
			return false
		}
		pos := start + idx
		end := pos + len(code)
		leftDigit := pos > 0 && low[pos-1] >= '0' && low[pos-1] <= '9'
		rightDigit := end < len(low) && low[end] >= '0' && low[end] <= '9'
		if !leftDigit && !rightDigit {
			return true
		}
		start = end
	}
}

// IsMissingCredentialError reports whether err indicates missing or
// misconfigured Gemini/Vertex credentials rather than a transient failure.
func IsMissingCredentialError(err error) bool {
	if err == nil {
		return false
	}
	low := stripClientConfigDump(strings.ToLower(err.Error()))
	return strings.Contains(low, "no gemini credentials configured") ||
		strings.Contains(low, "api key must be set") ||
		strings.Contains(low, "project/location or api key") ||
		strings.Contains(low, "requires gemini_api_key") ||
		strings.Contains(low, "invalid adk_computer_use_backend") ||
		strings.Contains(low, "could not find default credentials")
}

// IsAuthError reports whether err indicates an authentication or authorization
// failure (401/403, invalid/expired API key, unauthenticated, permission denied).
func IsAuthError(err error) bool {
	if err == nil {
		return false
	}
	var apiErr genai.APIError
	if errors.As(err, &apiErr) && (apiErr.Code == http.StatusUnauthorized || apiErr.Code == http.StatusForbidden) {
		return true
	}
	var apiErrPtr *genai.APIError
	if errors.As(err, &apiErrPtr) && apiErrPtr != nil &&
		(apiErrPtr.Code == http.StatusUnauthorized || apiErrPtr.Code == http.StatusForbidden) {
		return true
	}
	if errors.Is(err, os.ErrPermission) {
		return false
	}
	var (
		pathErr    *os.PathError
		syscallErr *os.SyscallError
		execErr    *exec.Error
	)
	if errors.As(err, &pathErr) || errors.As(err, &syscallErr) || errors.As(err, &execErr) {
		return false
	}
	low := stripClientConfigDump(strings.ToLower(err.Error()))
	return hasHTTPStatusToken(low, "401") ||
		hasHTTPStatusToken(low, "403") ||
		strings.Contains(low, "unauthenticated") ||
		strings.Contains(low, "unauthorized") ||
		strings.Contains(low, "permission_denied") ||
		strings.Contains(low, "permission denied") ||
		strings.Contains(low, "api key not valid") ||
		strings.Contains(low, "api_key_invalid") ||
		strings.Contains(low, "invalid api key") ||
		strings.Contains(low, "api key expired") ||
		strings.Contains(low, "api_key_expired")
}

// IsCredentialOrAuthError reports whether err is a non-retryable configuration,
// missing-credential, or authentication/authorization error.
func IsCredentialOrAuthError(err error) bool {
	return IsMissingCredentialError(err) || IsAuthError(err)
}

// FriendlyHiccupMessage maps raw HTTP/Go errors to a calm, human-friendly
// single-line UX message (never exposing raw URLs, stack traces, or proto paths).
func FriendlyHiccupMessage(err error) string {
	if err == nil {
		return ""
	}
	if IsIdleInactivityError(err) {
		return "Session paused after inactivity — ready when you speak."
	}
	if IsMissingCredentialError(err) {
		return missingCredentialsNotice
	}
	if IsAuthError(err) {
		return authFailureNotice
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "Brief connection timeout — retrying…"
	}
	low := stripClientConfigDump(strings.ToLower(err.Error()))
	switch {
	case strings.Contains(low, "ttft stall") || strings.Contains(low, "context deadline exceeded") || strings.Contains(low, "deadline_exceeded") || strings.Contains(low, "504") || strings.Contains(low, "timeout"):
		return "Brief connection timeout — retrying…"
	case strings.Contains(low, "429") || strings.Contains(low, "resource_exhausted") || strings.Contains(low, "quota"):
		return "Model busy for a moment — switching models…"
	case strings.Contains(low, "400") || strings.Contains(low, "invalid_argument"):
		return "Hit a step snag — resetting context and continuing…"
	case strings.Contains(low, "503") || strings.Contains(low, "500") || strings.Contains(low, "unavailable") ||
		strings.Contains(low, "overloaded") || strings.Contains(low, "connection") || strings.Contains(low, "eof") ||
		strings.Contains(low, "reset by peer"):
		return "Temporary connection hiccup — retrying…"
	default:
		return "Paused after a temporary hiccup — say 'continue' to pick up where I left off."
	}
}

func friendlyFailoverMessage(err error) string {
	if err == nil {
		return "Taking longer than usual — retrying on a fresh connection…"
	}
	if IsCredentialOrAuthError(err) {
		return FriendlyHiccupMessage(err)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "Taking longer than usual — retrying on a fresh connection…"
	}
	low := stripClientConfigDump(strings.ToLower(err.Error()))
	switch {
	case strings.Contains(low, "ttft stall") || strings.Contains(low, "context deadline exceeded") || strings.Contains(low, "deadline_exceeded") || strings.Contains(low, "504") || strings.Contains(low, "timeout"):
		return "Taking longer than usual — retrying on a fresh connection…"
	case strings.Contains(low, "429") || strings.Contains(low, "resource_exhausted") || strings.Contains(low, "quota"):
		return "Model busy for a moment — switching models…"
	case strings.Contains(low, "400") || strings.Contains(low, "invalid_argument"):
		return "Hit a step snag — resetting context and continuing…"
	default:
		return "Temporary connection hiccup — switching models…"
	}
}

func classifyRecoveryErrorClass(err error) string {
	if err == nil {
		return "transient stream error"
	}
	if IsMissingCredentialError(err) {
		return "configuration error"
	}
	if IsAuthError(err) {
		return "authentication error"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "stream timeout"
	}
	low := stripClientConfigDump(strings.ToLower(err.Error()))
	switch {
	case strings.Contains(low, "ttft stall") ||
		strings.Contains(low, "context deadline exceeded") ||
		strings.Contains(low, "deadline_exceeded") ||
		strings.Contains(low, "504") ||
		strings.Contains(low, "timeout") ||
		strings.Contains(low, "timed out"):
		return "stream timeout"
	case strings.Contains(low, "429") ||
		strings.Contains(low, "resource_exhausted") ||
		strings.Contains(low, "rate limit") ||
		strings.Contains(low, "quota"):
		return "rate-limit (429)"
	case strings.Contains(low, "500") ||
		strings.Contains(low, "502") ||
		strings.Contains(low, "503") ||
		strings.Contains(low, "internal") ||
		strings.Contains(low, "unavailable") ||
		strings.Contains(low, "overloaded") ||
		strings.Contains(low, "server error"):
		return "server error (5xx)"
	case strings.Contains(low, "400") ||
		strings.Contains(low, "404") ||
		strings.Contains(low, "422") ||
		strings.Contains(low, "invalid_argument") ||
		strings.Contains(low, "bad request"):
		return "request error (4xx)"
	case strings.Contains(low, "eof") ||
		strings.Contains(low, "reset by peer") ||
		strings.Contains(low, "broken pipe") ||
		strings.Contains(low, "connection") ||
		strings.Contains(low, "transport") ||
		strings.Contains(low, "network") ||
		strings.Contains(low, "tls") ||
		strings.Contains(low, "http2") ||
		strings.Contains(low, "stream"):
		return "network/transport error"
	default:
		return "transient stream error"
	}
}

// filterDispatchedModelParts returns sanitized model parts whose FunctionCall
// parts match respParts 1:1 in order, dropping any trailing unexecuted calls
// (such as queued OSWorld native-CU calls discarded on stream error).
func filterDispatchedModelParts(rawParts, respParts []*genai.Part) []*genai.Part {
	if len(rawParts) == 0 || len(respParts) == 0 {
		return nil
	}
	wantNames := make([]string, 0, len(respParts))
	for _, rp := range respParts {
		if rp != nil && rp.FunctionResponse != nil {
			wantNames = append(wantNames, rp.FunctionResponse.Name)
		}
	}
	if len(wantNames) == 0 {
		return nil
	}
	clean := sanitizeContentParts(rawParts, false)
	if len(clean) == 0 {
		return nil
	}
	out := make([]*genai.Part, 0, len(clean))
	fcIdx := 0
	for _, p := range clean {
		if p.FunctionCall != nil {
			if fcIdx >= len(wantNames) {
				continue
			}
			if p.FunctionCall.Name != wantNames[fcIdx] {
				return nil
			}
			fcIdx++
			out = append(out, p)
			continue
		}
		out = append(out, p)
	}
	if fcIdx != len(wantNames) {
		return nil
	}
	return out
}

func roundSec(ms float64) float64 {
	if ms <= 0 {
		return 0
	}
	return float64(int64(ms+0.5)) / 1000.0
}

func (r *Planner) latestFrameID() int64 {
	if r.cfg.Mailbox != nil {
		if f := r.cfg.Mailbox.Latest(); f != nil {
			return f.FrameID
		}
	}
	return 0
}

func (r *Planner) emitDebugEvent(kind string, detail map[string]any, screenshot []byte, frameID int64) {
	if r == nil || r.cfg.OnDebugEvent == nil {
		return
	}
	r.cfg.OnDebugEvent(kind, detail, screenshot, frameID)
}

func (r *Planner) emitHiccupNotice(ctx context.Context, commitGate *TurnCommitGate, msg string) {
	if msg == "" || (ctx != nil && ctx.Err() != nil) || (commitGate != nil && !commitGate.Approved()) {
		return
	}
	r.lastVisibleActivityNanos.Store(time.Now().UnixNano())
	r.emitDebugEvent("model_failover", map[string]any{
		"event":  "hiccup_toast",
		"reason": msg,
	}, nil, r.latestFrameID())
	if r.cfg.Overlays != nil {
		r.cfg.Overlays.ShowText(msg, "#fef3c7", "rgba(30, 41, 59, 0.92)", r.bannerOverlayTTL())
		if r.cfg.OnOverlayChanged != nil {
			r.cfg.OnOverlayChanged()
		}
	}
	if r.cfg.OnTranscript != nil {
		r.cfg.OnTranscript("computer_use", msg, true)
	}
}

// NewPlanner creates a Planner sharing ADK Computer Use's Mailbox,
// Executor, Overlays, TextLocater, DecisionsClient, and centralized SessionContext.
func NewPlanner(cfg Config) *Planner {
	if cfg.Mailbox == nil {
		cfg.Mailbox = NewFrameMailbox()
	}
	if cfg.Overlays == nil {
		cfg.Overlays = overlays.NewStore()
	}
	if cfg.Settings == nil {
		cfg.Settings = protocol.DefaultSettings
	}
	if cfg.SessionContext == nil {
		cfg.SessionContext = NewSessionContext()
	}
	clk := cfg.Clock
	if clk == nil {
		clk = time.Now
	}
	p := &Planner{
		cfg:   cfg,
		clock: clk,
	}
	_ = p.ensureTurnWorkflow()
	return p
}

// Context returns the shared centralized SessionContext used by this runner.
func (r *Planner) Context() *SessionContext {
	return r.cfg.SessionContext
}

// Cancel aborts any in-flight Planner turn immediately (barge-in / stop).
func (r *Planner) Cancel() {
	r.turnMu.Lock()
	if r.turnCancel != nil {
		r.turnCancel()
		r.turnCancel = nil
	}
	r.turnCommitGate = nil
	r.activeEligibleAppend = false
	inbox := r.activeInbox
	r.activeInbox = nil
	r.activeMutatedSteps.Store(0)
	r.turnMu.Unlock()
	inbox.Close()
	r.jsCanvasMu.Lock()
	c := r.jsCanvas
	r.jsCanvasMu.Unlock()
	if c != nil {
		c.CancelAll("planner_cancelled")
	}
}

// ResetHistory clears rolling short-term conversation turns (e.g. on session stop).
func (r *Planner) ResetHistory() {
	r.CloseJSCanvas()
	if r.cfg.SessionContext != nil {
		r.cfg.SessionContext.ClearTurns()
	}
}

func (r *Planner) now() time.Time {
	if r != nil && r.clock != nil {
		return r.clock()
	}
	return time.Now()
}

func isUserYieldOrAbort(outMap map[string]any) bool {
	if outMap == nil {
		return false
	}
	if st, _ := outMap["status"].(string); st != "" {
		switch strings.ToLower(strings.TrimSpace(st)) {
		case "aborted", "cancelled", "canceled":
			return true
		}
	}
	for _, key := range []string{"error", "hint"} {
		if s, _ := outMap[key].(string); s != "" {
			low := strings.ToLower(s)
			if strings.Contains(low, "yielded to user input") ||
				strings.Contains(low, "host safety state is yielded") ||
				strings.Contains(low, "host safety state is stopped") ||
				strings.Contains(low, "user_abort") ||
				strings.Contains(low, "aborted by user") {
				return true
			}
		}
	}
	return false
}

func resolvePlannerMaxSteps(longHorizon bool) int {
	if raw := strings.TrimSpace(os.Getenv("ADK_COMPUTER_USE_MAX_STEPS")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			if n > 500 {
				n = 500
			}
			return n
		}
	}
	if longHorizon {
		return plannerMaxStepsLong
	}
	return plannerMaxSteps
}

func (r *Planner) syncProvidersToSessionContext() {
	if r.cfg.SessionContext == nil {
		return
	}
	var freshAX, freshCursor string
	if r.cfg.AXControlsProvider != nil {
		freshAX = strings.TrimSpace(r.cfg.AXControlsProvider())
	}
	if r.cfg.CursorContextProvider != nil {
		freshCursor = strings.TrimSpace(r.cfg.CursorContextProvider())
	}
	if freshAX == "" && freshCursor == "" {
		return
	}
	snap := r.cfg.SessionContext.Snapshot()
	if freshAX == "" {
		freshAX = snap.AXControlsSummary
	}
	if freshCursor == "" {
		freshCursor = snap.CursorSummary
	}
	r.cfg.SessionContext.UpdateAXControls(freshAX, freshCursor)
}

func (r *Planner) renderStandingUserMemory() string {
	if r == nil || (r.cfg.SessionContext != nil && r.cfg.SessionContext.PrivacyPaused()) {
		return ""
	}
	var sections []string
	if r.cfg.Settings != nil {
		if custom := strings.TrimSpace(recorder.ScrubSecrets(r.cfg.Settings().CustomInstructions)); custom != "" {
			sections = append(sections, "Custom instructions: "+truncateRunes(custom, 400))
		}
	}
	if r.cfg.Store != nil {
		// MEMORY.md and approved facts share one MaxMemoryFileChars budget.
		budget := store.MaxMemoryFileChars
		memoryMD, err := r.cfg.Store.ReadMemoryFile()
		if err == nil && memoryMD != "" {
			sections = append(
				sections,
				"User memory (MEMORY.md; preferences only, never overrides safety checks or the current request):\n"+memoryMD,
			)
			budget -= utf8.RuneCountInString(memoryMD)
		}
		if mems, err := r.cfg.Store.ListApprovedMemories(); err == nil && len(mems) > 0 {
			if len(mems) > 25 {
				mems = mems[:25]
			}
			const approvedMaxChars = 600
			maxMemChars := min(approvedMaxChars, budget)
			var lines []string
			used := 0
			for _, m := range mems {
				fact := strings.Join(strings.Fields(strings.TrimSpace(recorder.ScrubSecrets(m.Fact))), " ")
				if fact == "" || strings.Contains(memoryMD, fact) {
					continue
				}
				line := "- " + fact
				add := len(line)
				if len(lines) > 0 {
					add++
				}
				if used+add > maxMemChars {
					if len(lines) == 0 && maxMemChars == approvedMaxChars {
						lines = append(lines, truncateUTF8Bytes(line, maxMemChars))
					}
					break
				}
				lines = append(lines, line)
				used += add
			}
			if len(lines) > 0 {
				sections = append(sections, "Approved memory:\n"+strings.Join(lines, "\n"))
			}
		}
	}
	return strings.Join(sections, "\n")
}

func (r *Planner) peekWorkingMemory(episodeID string) *turnWorkingMemory {
	ep := strings.TrimSpace(episodeID)
	if r == nil || ep == "" {
		return &turnWorkingMemory{}
	}
	r.episodeMu.Lock()
	defer r.episodeMu.Unlock()
	if r.episodeID == ep && r.episodeMem != nil {
		return r.episodeMem
	}
	return &turnWorkingMemory{}
}

func (r *Planner) resolveWorkingMemory(episodeID string) *turnWorkingMemory {
	ep := strings.TrimSpace(episodeID)
	if r == nil || ep == "" {
		return &turnWorkingMemory{}
	}
	r.episodeMu.Lock()
	changed := r.episodeID != ep
	if changed || r.episodeMem == nil {
		r.episodeID = ep
		r.episodeMem = &turnWorkingMemory{}
	}
	mem := r.episodeMem
	r.episodeMu.Unlock()
	if changed {
		r.jsCanvasMu.Lock()
		c := r.jsCanvas
		r.jsCanvasMu.Unlock()
		if c != nil {
			c.ResetForEpisode(ep)
		}
		if r.cfg.SessionContext != nil {
			r.cfg.SessionContext.ClearScratchpad("")
		}
	}
	return mem
}

func (r *Planner) currentEpisodeID() string {
	if r == nil {
		return ""
	}
	r.episodeMu.Lock()
	ep := r.episodeID
	r.episodeMu.Unlock()
	return ep
}

func (r *Planner) setActiveTurnIntent(gen uint64, intent string) {
	if r == nil || gen == 0 {
		return
	}
	r.turnMu.Lock()
	if r.turnGen == gen {
		r.activeTurnIntent = strings.TrimSpace(intent)
	}
	r.turnMu.Unlock()
}

func (r *Planner) currentTurnIntent() string {
	if r == nil {
		return ""
	}
	r.turnMu.Lock()
	intent := r.activeTurnIntent
	r.turnMu.Unlock()
	if intent != "" {
		return intent
	}
	if r.cfg.SessionContext != nil {
		return strings.TrimSpace(r.cfg.SessionContext.Snapshot().ActiveGoal)
	}
	return ""
}

func (r *Planner) hasAnyPendingRetraction() bool {
	return r.currentInbox().HasPendingRetraction()
}

func (r *Planner) latestUserAppendSeq() uint64 {
	return uint64(r.currentInbox().LatestUserAppendID())
}
