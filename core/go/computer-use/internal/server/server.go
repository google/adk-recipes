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

// Package server implements ADK Computer Use's standalone HTTP + WebSocket hub.
//
// It serves the embedded web UI with strict CSP headers, REST endpoints under
// /api/*, an observer-only HUD/overlay WebSocket at /ws, and HMAC-SHA256
// authenticated paired host WebSockets at /host (control + 0x01 audio) and
// /frames (0x02 binary JPEG stream into the lock-free FrameMailbox).
package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"iter"
	"log"
	"math"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"

	"github.com/google/adk-recipes/core/go/computer-use/internal/actions"
	"github.com/google/adk-recipes/core/go/computer-use/internal/decisions"
	"github.com/google/adk-recipes/core/go/computer-use/internal/desktop"
	"github.com/google/adk-recipes/core/go/computer-use/internal/fastpath"
	"github.com/google/adk-recipes/core/go/computer-use/internal/jscanvas"
	"github.com/google/adk-recipes/core/go/computer-use/internal/live"
	"github.com/google/adk-recipes/core/go/computer-use/internal/overlays"
	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/core/go/computer-use/internal/recorder"
	"github.com/google/adk-recipes/core/go/computer-use/internal/routing"
	"github.com/google/adk-recipes/core/go/computer-use/internal/safety"
	"github.com/google/adk-recipes/core/go/computer-use/internal/store"
	"github.com/google/adk-recipes/core/go/computer-use/internal/webui"
)

// HubConfig configures a standalone ADK Computer Use server Hub.
type HubConfig struct {
	Store           *store.Store
	Overlays        *overlays.Store
	Mailbox         *live.FrameMailbox
	Safety          *safety.Engine
	Controller      *safety.ReviewPauseController
	DecisionsRouter *fastpath.DecisionsRouter
	SessionFactory  func(ctx context.Context, cfg live.Config) (*live.Session, error)
	PairTTL         time.Duration
	Clock           func() time.Time
	// LocalHostID and LocalHostSecret hold an optional ephemeral in-memory
	// auto-pair credential for single-process local desktop mode. Never
	// persisted to SQLite and never logged.
	LocalHostID     string
	LocalHostSecret string
	// AdminToken optionally protects sensitive and mutating admin REST
	// endpoints via X-ADK-CU-Admin-Token header or the HttpOnly SameSite=Strict
	// adk_cu_admin_<port> cookie issued when serving the Control Center UI
	// (POST /api/run strictly requires the header and rejects cookie auth).
	AdminToken string
	// DisableUICookie prevents handleUI from issuing Set-Cookie for the
	// adk_cu_admin_<port> cookie (set when bound non-loopback or in container
	// bind mode so admin cookies are never minted outside direct loopback).
	DisableUICookie bool
	// RecordingsDir enables the low-quality Session Flight Recorder when non-empty
	// (dev mode only; empty leaves recording strictly disabled).
	RecordingsDir string
	// AppNotesPath optionally overrides the persistent per-app notes JSON path
	// (defaults to ~/.adk-computer-use/app_notes.json).
	AppNotesPath string
	// APIKeyFilePath optionally sets the 0600 file path used by Settings to
	// persist and clear a Google AI Studio API key (~/.config/adk-computer-use/api_key).
	APIKeyFilePath string
	// Optional per-Hub overrides for server feature-flag env vars. Nil falls
	// back to os.Getenv(...) with unchanged production defaults.
	FastHandsOverride         *string
	AgentModeOverride         *string
	DirectAudioOverride       *string
	SpeculativeTurnOverride   *string
	ParallelSpecFlashOverride *string
	BitmapDecisionOverride    *string
	STTShadowOverride         *string
	PreOpenHintOverride       *string
}

// Hub coordinates REST APIs, observer /ws broadcasts, HMAC-authenticated /host
// and /frames WebSockets, safety-gated action execution, and ADK Live sessions.
type Hub struct {
	TurnController
	TurnIngress
	store                     *store.Store
	overlays                  *overlays.Store
	mailbox                   *live.FrameMailbox
	safety                    *safety.Engine
	controller                *safety.ReviewPauseController
	executor                  *actions.Executor
	fastpath                  *fastpath.Matcher
	decisionsClient           *decisions.Client
	decisionsRouter           *fastpath.DecisionsRouter
	sessionCtx                *live.SessionContext
	planner                   *live.Planner
	shortcutCanvasMu          sync.Mutex
	shortcutCanvas            *jscanvas.Canvas
	shortcutCanvasClosed      bool
	fastpathMu                sync.Mutex
	fastpathQueue             []fastpathJob
	fastpathWake              chan struct{}
	fastpathDone              chan struct{}
	fastpathClosed            bool
	fastpathActiveCancel      context.CancelFunc
	desktop                   *desktop.State
	utteranceGate             *routing.UtteranceGate
	sessionFactory            func(ctx context.Context, cfg live.Config) (*live.Session, error)
	customSessionFactory      bool
	pairTTL                   time.Duration
	clock                     func() time.Time
	uiFS                      fs.FS
	localHostID               string
	localHostSecret           string
	adminToken                string
	disableUICookie           bool
	frameMetaSyncMu           sync.Mutex
	recordingsDir             string
	appNotesPath              string
	appNotesMu                sync.Mutex
	apiKeyFilePath            string
	customSafety              bool
	fastHandsOverride         *string
	agentModeOverride         *string
	directAudioOverride       *string
	speculativeTurnOverride   *string
	parallelSpecFlashOverride *string
	bitmapDecisionOverride    *string
	sttShadowOverride         *string
	preOpenHintOverride       *string
	audioPacketsIn            atomic.Uint64
	lastAXRoutedFrameID       atomic.Int64
	lastAXSnapshotCount       atomic.Int32
	stopEpoch                 atomic.Uint64
	sessionStartSeq           atomic.Uint64
	desiredMuted              atomic.Bool
	desiredMutedGen           atomic.Uint64
	directAudioActive         atomic.Bool

	idleReconnectMu     sync.Mutex
	lastIdleReconnectAt time.Time

	preOpenMu     sync.Mutex
	lastPreOpenAt time.Time

	preAudioMu     sync.Mutex
	preAudioChunks [][]byte
	preAudioBytes  int

	audioUplinkMu     sync.Mutex
	audioUplinkCh     chan audioUplinkItem
	audioUplinkClosed bool
	audioUplinkDone   chan struct{}

	decisionsWarmupMu     sync.Mutex
	lastDecisionsWarmupAt time.Time

	preRouteFrameMu     sync.Mutex
	preRouteFrameSentAt time.Time
	preRouteFrameBaseID int64

	memMu          sync.Mutex
	memClosed      bool
	memWG          sync.WaitGroup
	memRunMu       sync.Mutex // one MEMORY.md update at a time; guards memDistilledAt
	memDistilledAt time.Time
	// sessionHadOSWorldHost stays set until SessionContext is wiped, because its
	// turns outlive the bridge connection.
	sessionHadOSWorldHost atomic.Bool

	recMu         sync.RWMutex
	recorder      *recorder.SessionRecorder
	recDenylisted bool
	recScreenLock bool
	recSecureIn   bool

	vadMu           sync.Mutex
	vadActive       bool
	vadPreRoll      [][]byte
	vadPreRollBytes int
	vadBuf          []byte
	vadSilenceBytes int
	vadListening    bool
	vadSTTCtx       context.Context
	vadSTTCancel    context.CancelFunc

	directVADMu           sync.Mutex
	directVADActive       bool
	directVADSuppressed   bool
	directVADLoudStreak   int
	directVADActiveBytes  int
	directVADSilenceBytes int
	directVADPeakRMS      float64
	directVADPreRoll      [][]byte
	directVADPreRollBytes int
	directVADBuf          []byte
	onDirectAudioWAV      func(wav []byte, durationMs, peakRMS float64) bool

	wakeMu             sync.Mutex
	wakeActiveUntil    time.Time
	wakeWindowDuration time.Duration
	wakeSleepTimer     *time.Timer
	wakeSleepGen       uint64

	sttShadowMu   sync.Mutex
	sttShadowRing *pcmRingBuffer

	fullscreenToggleMu     sync.Mutex
	lastFullscreenToggleAt time.Time
	sttShadowVerifyFn      sttShadowVerifyFunc
	sttShadowCompareFn     sttShadowCompareFunc
	sttShadowGen           atomic.Uint64
	voiceRoutingPending    atomic.Int32

	mu                sync.RWMutex
	observers         map[*observerClient]struct{}
	host              *hostConn
	hostEpoch         uint64
	lastHostID        string
	framesHostID      string
	framesConn        *websocket.Conn
	session           *live.Session
	sessionCancel     context.CancelFunc
	sessionStartDone  chan struct{}
	sessionStartErr   error
	lastUserIntent    string
	mode              string // idle|observing|acting|paused
	hostSafetyState   string // active|yielded|stopped
	pairs             map[string]*pendingPair
	actionWaiters     map[string]chan actions.ActionAck
	cropHashWaiters   map[string]chan string
	locateTextWaiters map[string]chan locateTextResp

	overlayPruneCancel context.CancelFunc
	overlayPruneDone   chan struct{}
	canvasWatcher      *canvasStageWatcher
	hubCtx             context.Context

	specMu                      sync.Mutex
	lastComputerUseTranscriptAt time.Time
	lastUserTurnDoneAt          time.Time

	hiccupMu      sync.Mutex
	lastHiccupMsg string
	lastHiccupAt  time.Time

	nodeReadyMu   sync.RWMutex
	nodeBinPath   string
	resolveNodeFn func(string) (string, error)

	turnWorkflowOnce sync.Once
	turnWorkflow     agent.Agent

	axSnapMu            sync.RWMutex
	axControlsUpdatedAt time.Time
	onAXControlsChanged func(summary string)
	onOSReactiveEvent   func(ev live.OSReactiveEvent)

	osEventMu      sync.Mutex
	osEventQueue   []func()
	osEventWake    chan struct{}
	osEventDone    chan struct{}
	osEventClosed  bool
	osWorkspaceSeq atomic.Uint64
	osUserIdleSeq  atomic.Uint64
	axSnapSeq      atomic.Uint64

	softYieldMu       sync.Mutex
	softYieldSeq      uint64
	softYield         *softYieldSnapshot
	softYieldMaxWait  time.Duration
	recentManualEdits []UserManualEdit
	onUserManualEdit  func(UserManualEdit)

	demoObserveMu    sync.Mutex
	idleDemoActive   bool
	idleDemoBaseline *idleDemoSnapshot

	reqSeq atomic.Uint64
}

// NewHub builds and wires a standalone ADK Computer Use server Hub.
func NewHub(cfg HubConfig) (*Hub, error) {
	if cfg.Store == nil {
		return nil, errors.New("server.NewHub requires a non-nil Store")
	}
	ov := cfg.Overlays
	if ov == nil {
		ov = overlays.NewStore()
	}
	mb := cfg.Mailbox
	if mb == nil {
		mb = live.NewFrameMailbox()
	}
	settings, err := cfg.Store.GetSettings()
	if err != nil {
		settings = protocol.DefaultSettings()
	}
	settings = applySettingsEnvOverrides(settings)
	ov.SetTextStyle(&settings.TextFg, &settings.TextBg)

	ctrl := cfg.Controller
	if ctrl == nil {
		ctrl = safety.NewReviewPauseController(time.Duration(settings.ReviewPauseS * float64(time.Second)))
	}
	var sharedDecisions *decisions.Client
	if cfg.DecisionsRouter != nil && cfg.DecisionsRouter.Client() != nil {
		sharedDecisions = cfg.DecisionsRouter.Client()
	}
	var plannerCfg *genai.ClientConfig
	if cfg.Safety == nil {
		if resolved, err := live.ResolvePlannerClientConfig(settings); err == nil {
			plannerCfg = resolved
		}
		if sharedDecisions == nil {
			decCfg := decisionsConfigForSettings(settings, plannerCfg)
			sharedDecisions = decisions.NewClient(decCfg)
			if plannerCfg == nil || (plannerCfg.Backend == genai.BackendVertexAI && strings.TrimSpace(plannerCfg.Project) == "") {
				sharedDecisions.Reconfigure(decisions.Config{Model: settings.DecisionsModel})
			}
		}
	}

	eng := cfg.Safety
	if eng == nil {
		probe := safety.NewDecisionsProbe(safety.DecisionsProbeConfig{
			Client: sharedDecisions,
		})
		verifier := buildSafetyVerifier(settings, plannerCfg)
		eng = safety.NewEngine(safety.EngineConfig{
			Probe:        probe,
			Verifier:     verifier,
			ReviewPauseS: settings.ReviewPauseS,
		})
		eng.ApplyPolicy(safety.Policy{
			Mode:          settings.SafetyMode,
			ChecksEnabled: settings.SafetyProbe,
			ProbeEnabled:  settings.SafetyProbe,
			ReviewPause:   time.Duration(settings.ReviewPauseS * float64(time.Second)),
		})
		if settings.ReviewPauseS == 0 {
			eng.SetReviewPauseS(0)
		}
	}
	factory := cfg.SessionFactory
	if factory == nil {
		factory = live.Start
	}
	pairTTL := cfg.PairTTL
	if pairTTL <= 0 {
		pairTTL = defaultPairTTL
	}
	clock := cfg.Clock
	if clock == nil {
		clock = time.Now
	}

	fp := fastpath.NewMatcherWithClock(clock)
	router := cfg.DecisionsRouter
	if router == nil && cfg.Safety == nil {
		router = fastpath.NewDecisionsRouter(fastpath.DecisionsRouterConfig{
			Client:  sharedDecisions,
			Matcher: fp,
		})
	}
	if router != nil && router.Matcher() == nil {
		router.SetMatcher(fp)
	}
	if sharedDecisions == nil && router != nil {
		sharedDecisions = router.Client()
	}

	localHostSecret := strings.TrimSpace(cfg.LocalHostSecret)
	localHostID := strings.TrimSpace(cfg.LocalHostID)
	if localHostSecret != "" && localHostID == "" {
		localHostID = "local-desktop"
	}

	h := &Hub{
		store:                     cfg.Store,
		overlays:                  ov,
		mailbox:                   mb,
		safety:                    eng,
		controller:                ctrl,
		fastpath:                  fp,
		decisionsClient:           sharedDecisions,
		decisionsRouter:           router,
		sessionCtx:                live.NewSessionContext(),
		sessionFactory:            factory,
		customSessionFactory:      cfg.SessionFactory != nil,
		pairTTL:                   pairTTL,
		clock:                     clock,
		uiFS:                      webui.FS(),
		localHostID:               localHostID,
		localHostSecret:           localHostSecret,
		adminToken:                strings.TrimSpace(cfg.AdminToken),
		disableUICookie:           cfg.DisableUICookie,
		recordingsDir:             strings.TrimSpace(cfg.RecordingsDir),
		appNotesPath:              resolveHubAppNotesPath(cfg.AppNotesPath),
		apiKeyFilePath:            strings.TrimSpace(cfg.APIKeyFilePath),
		customSafety:              cfg.Safety != nil,
		fastHandsOverride:         cloneOptString(cfg.FastHandsOverride),
		agentModeOverride:         cloneOptString(cfg.AgentModeOverride),
		directAudioOverride:       cloneOptString(cfg.DirectAudioOverride),
		speculativeTurnOverride:   cloneOptString(cfg.SpeculativeTurnOverride),
		parallelSpecFlashOverride: cloneOptString(cfg.ParallelSpecFlashOverride),
		bitmapDecisionOverride:    cloneOptString(cfg.BitmapDecisionOverride),
		sttShadowOverride:         cloneOptString(cfg.STTShadowOverride),
		preOpenHintOverride:       cloneOptString(cfg.PreOpenHintOverride),
		observers:                 make(map[*observerClient]struct{}),
		mode:                      "idle",
		hostSafetyState:           "active",
		pairs:                     make(map[string]*pendingPair),
		actionWaiters:             make(map[string]chan actions.ActionAck),
		cropHashWaiters:           make(map[string]chan string),
		locateTextWaiters:         make(map[string]chan locateTextResp),
		wakeWindowDuration:        defaultWakeWindowDuration,
	}
	h.stopEpoch.Store(1)
	h.desiredMuted.Store(true)
	h.desktop = desktop.NewState(desktop.WithClock(func() time.Time { return h.clock() }))
	h.utteranceGate = routing.NewUtteranceGate(h.fastpath, func() time.Time { return h.clock() })
	ingressAdapter := hubIngressAdapter{h: h}
	h.init(TurnIngressConfig{
		Chokepoint: ingressAdapter,
		Canvas:     ingressAdapter,
		Runner:     ingressAdapter,
		Gate:       h.utteranceGate,
		Fastpath:   h.fastpath,
		Clock:      func() time.Time { return h.clock() },
		Hub:        h,
	})

	h.executor = actions.NewExecutor(actions.Config{
		Bridge:     h,
		Safety:     eng,
		Controller: ctrl,
		Overlays:   ov,
		Store:      cfg.Store,
		Desktop:    h.desktop,
		FrameSnapshot: func() actions.FrameInfo {
			return h.currentFrameInfo()
		},
		UserIntent: func() string {
			return h.currentUserIntent()
		},
		Settings: func() protocol.Settings {
			return h.currentSettings()
		},
		OnSafetyEvent: func(verdict protocol.SafetyVerdict, cmd *protocol.ActionCommand) {
			h.broadcastAll(map[string]any{
				"type":    "safety",
				"verdict": verdict,
				"action":  cmd,
			})
		},
		OnSafetyResolved: func(actionID string, decision safety.GateOutcome) {
			h.broadcastAll(map[string]any{
				"type":      "safety_resolved",
				"action_id": actionID,
				"decision":  string(decision),
			})
		},
		OnVisualAction: func(starting bool) {
			if starting {
				h.mailbox.BeginAction()
			} else {
				h.mailbox.EndAction()
			}
		},
		OnVisualCommitted: func() {
			fid := h.executor.LastCommittedFrameID()
			h.mailbox.TriggerPushAfter(fid)
		},
		OnCommitted: func() {
			fid := h.executor.LastCommittedFrameID()
			h.recordEvent("action_committed", map[string]any{
				"frame_id": fid,
			})
		},
		OnOverlayChanged: func() {
			h.broadcastOverlays()
		},
	})

	pruneCtx, pruneCancel := context.WithCancel(context.Background())
	h.hubCtx = pruneCtx
	h.overlayPruneCancel = pruneCancel
	h.overlayPruneDone = make(chan struct{})
	h.audioUplinkCh = make(chan audioUplinkItem, audioUplinkQueueCap)
	h.audioUplinkDone = make(chan struct{})
	h.osEventWake = make(chan struct{}, 1)
	h.osEventDone = make(chan struct{})
	go h.runOSEventWorker(pruneCtx)
	h.fastpathWake = make(chan struct{}, 1)
	h.fastpathDone = make(chan struct{})
	go h.runFastpathWorker(pruneCtx)
	go func() {
		defer close(h.audioUplinkDone)
		for {
			if pruneCtx.Err() != nil {
				return
			}
			select {
			case <-pruneCtx.Done():
				return
			case item := <-h.audioUplinkCh:
				if pruneCtx.Err() != nil {
					if item.flushDone != nil {
						close(item.flushDone)
					}
					return
				}
				if item.flushDone != nil {
					close(item.flushDone)
					continue
				}
				if item.sess != nil && len(item.pcm) > 0 {
					_ = item.sess.SendAudioPCM(item.pcm)
				}
			}
		}
	}()
	go func() {
		defer close(h.overlayPruneDone)
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-pruneCtx.Done():
				return
			case <-ticker.C:
				if h.overlays.PruneExpired() > 0 {
					h.broadcastOverlays()
				}
			}
		}
	}()

	h.executor.SetDryRun(settings.DryRun)

	plannerDecisions := h.decisionsClient
	if plannerDecisions == nil && router != nil {
		plannerDecisions = router.Client()
	}
	h.planner = live.NewPlanner(live.Config{
		IsHostSafetyPaused: h.isHostSafetyPaused,
		Settings: func() protocol.Settings {
			return h.currentSettings()
		},
		Mailbox:                    mb,
		Executor:                   h.executor,
		HostBridge:                 h,
		Desktop:                    h.desktop,
		DecisionsClient:            plannerDecisions,
		SessionContext:             h.sessionCtx,
		AXControlsProvider:         h.LatestAXControlsSummary,
		DecisionAXControlsProvider: h.LatestDecisionAXControlsSummary,
		AXRefLookup:                h.LookupAXControlByRef,
		CursorContextProvider:      h.LatestCursorSummary,
		Overlays:                   ov,
		Safety:                     eng,
		Controller:                 ctrl,
		Store:                      cfg.Store,
		OnTranscript: func(role, text string, final bool) {
			if strings.TrimSpace(text) != "" && isAssistantRole(role) {
				h.recordComputerUseTranscript()
			}
			if final && strings.TrimSpace(text) != "" {
				log.Printf("[adk-computer-use] transcript (%s): %q", role, truncateLog(text, 100))
			}
			h.broadcastAll(map[string]any{
				"type":  "transcript",
				"role":  role,
				"text":  text,
				"final": final,
			})
		},
		OnProgress: func(step int, status string) {
			h.broadcastAll(map[string]any{
				"type":   "status_pulse",
				"step":   step,
				"status": status,
				"text":   status,
			})
		},
		OnOverlayChanged: func() {
			h.broadcastOverlays()
		},
		OnDebugEvent: h.recordDebugEvent,
	})

	if notes, err := store.LoadAppNotes(h.appNotesPath); err == nil {
		h.syncAppNotesToSessionContext(notes)
	}

	h.canvasWatcher = newCanvasStageWatcher(h)
	h.canvasWatcher.start(pruneCtx)

	log.Printf("[adk-computer-use] active_stack: %s", formatStartupStackSummary(settings))

	return h, nil
}

func decisionsConfigForSettings(settings protocol.Settings, plannerCfg *genai.ClientConfig) decisions.Config {
	decCfg := decisions.Config{
		Model: settings.DecisionsModel,
	}
	if plannerCfg == nil {
		return decCfg
	}
	switch plannerCfg.Backend {
	case genai.BackendVertexAI:
		decCfg.VertexProject = strings.TrimSpace(plannerCfg.Project)
		decCfg.VertexLocation = strings.TrimSpace(plannerCfg.Location)
	case genai.BackendGeminiAPI:
		decCfg.APIKey = strings.TrimSpace(plannerCfg.APIKey)
	}
	return decCfg
}

func buildSafetyVerifier(settings protocol.Settings, plannerCfg *genai.ClientConfig) *safety.ReasoningVerifier {
	// Use the Core-4 planner model so a legacy model_speed="fastest" value
	// persisted in SQLite cannot silently downgrade the Tier-2 safety verifier.
	plannerModel := live.ResolveCoreModelRoster(settings).Planner
	verifierModel := strings.TrimSpace(os.Getenv("ADK_COMPUTER_USE_VERIFIER_MODEL"))
	if verifierModel == "" {
		verifierModel = plannerModel
	}
	verifierCfg := safety.ReasoningVerifierConfig{
		Project:  settings.Project,
		Location: settings.Location,
		Model:    verifierModel,
	}
	if plannerCfg != nil {
		switch plannerCfg.Backend {
		case genai.BackendVertexAI:
			verifierCfg.Backend = "vertex"
			verifierCfg.Project = plannerCfg.Project
			verifierCfg.Location = plannerCfg.Location
		case genai.BackendGeminiAPI:
			verifierCfg.Backend = "aistudio"
			verifierCfg.APIKey = plannerCfg.APIKey
		}
	}
	return safety.NewReasoningVerifier(verifierCfg)
}

func (h *Hub) reconfigureBackend(prev, updated protocol.Settings, credentialsChanged bool) {
	if h == nil {
		return
	}
	var plannerCfg *genai.ClientConfig
	if resolved, err := live.ResolvePlannerClientConfig(updated); err == nil {
		plannerCfg = resolved
	}
	if h.decisionsClient != nil {
		h.decisionsClient.Reconfigure(decisionsConfigForSettings(updated, plannerCfg))
	}
	if h.planner != nil {
		h.planner.ResetClients()
	}
	if h.safety != nil && !h.customSafety {
		h.safety.SetVerifier(buildSafetyVerifier(updated, plannerCfg))
	}
	log.Printf("[adk-computer-use] active_stack: %s", formatStartupStackSummary(updated))

	// Restart an active Live session when backend/project/location or credentials
	// changed so Gemini Live ears immediately connects on the new backend.
	if h.Session() != nil {
		prevInfo := live.ResolveBackendInfo(prev)
		nextInfo := live.ResolveBackendInfo(updated)
		changed := credentialsChanged ||
			prevInfo.Backend != nextInfo.Backend ||
			prevInfo.Project != nextInfo.Project ||
			prevInfo.LiveLocation != nextInfo.LiveLocation
		if changed {
			go func() {
				wasMuted := h.desiredMuted.Load()
				h.StopSession("backend_reconfigured")
				if !nextInfo.Configured {
					return
				}
				restartCtx, cancel := context.WithTimeout(context.Background(), defaultSessionConnectTimeout)
				defer cancel()
				if startErr := h.StartSession(restartCtx, wasMuted); startErr != nil {
					log.Printf("[adk-computer-use] backend switch session restart skipped: %v", startErr)
				}
			}()
		}
	}
}

// formatStartupStackSummary returns a single-line, secret-free summary of the
// resolved active backend, planner, live ears, and decision chokepoint configuration.
func formatStartupStackSummary(settings protocol.Settings) string {
	formatBackend := func(cc *genai.ClientConfig, err error) (string, string) {
		if err != nil || cc == nil {
			return "unconfigured", "none"
		}
		if cc.Backend == genai.BackendVertexAI {
			proj := strings.TrimSpace(cc.Project)
			if proj == "" {
				proj = "unset"
			}
			loc := strings.TrimSpace(cc.Location)
			if loc == "" {
				loc = "global"
			}
			return fmt.Sprintf("vertex(%s)", proj), loc
		}
		return "aistudio", "aistudio"
	}

	plannerCfg, plannerErr := live.ResolvePlannerClientConfig(settings)
	backendLabel, plannerLoc := formatBackend(plannerCfg, plannerErr)
	roster := live.ResolveCoreModelRoster(settings)
	plannerModel := roster.Planner
	decisionsModel := strings.TrimSpace(settings.DecisionsModel)
	if decisionsModel == "" {
		decisionsModel = roster.RouterGate
	}

	liveModel, liveCfg, liveErr := live.ResolveLiveConfig(settings)
	_, liveLoc := formatBackend(liveCfg, liveErr)
	if liveModel == "" {
		liveModel = "unset"
	}

	return fmt.Sprintf("backend=%s planner=%s(loc=%s) live_ears=%s(loc=%s) decision_chokepoint=%s",
		backendLabel, plannerModel, plannerLoc, liveModel, liveLoc, decisionsModel)
}

// Executor returns the Hub's safety-gated action executor.
func (h *Hub) Executor() *actions.Executor { return h.executor }

// Mailbox returns the Hub's lock-free FrameMailbox.
func (h *Hub) Mailbox() *live.FrameMailbox { return h.mailbox }

// Overlays returns the Hub's overlay Store.
func (h *Hub) Overlays() *overlays.Store { return h.overlays }

// Safety returns the Hub's layered safety engine.
func (h *Hub) Safety() *safety.Engine { return h.safety }

// Controller returns the Hub's review-pause and physical confirmation controller.
func (h *Hub) Controller() *safety.ReviewPauseController { return h.controller }

// DecisionsRouter returns the Hub's Tier-1 Decisions quick-action router, or nil
// when no Google AI Studio API key or custom Decisions endpoint is configured.
func (h *Hub) DecisionsRouter() *fastpath.DecisionsRouter { return h.decisionsRouter }

// Planner returns the Hub's Tier-2 Planner runner (STT -> Decisions -> Planner).
func (h *Hub) Planner() *live.Planner { return h.planner }

// FastHandsActive reports whether any Fast-Hands / Planner turn is currently active.
func (h *Hub) FastHandsActive() bool { return h.Active() }

// SessionContext returns the centralized shared SessionContext unifying Server,
// Fast-Hands, Live, Advisor, Funnel, and Vision Ring across reconnects.
func (h *Hub) SessionContext() *live.SessionContext { return h.sessionCtx }

func cloneOptString(p *string) *string {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func hubEnvOrOverride(override *string, envKey string) string {
	if override != nil {
		return *override
	}
	return os.Getenv(envKey)
}

func (h *Hub) parallelSpecFlashEnabled() bool {
	if !h.speculativeTurnEnabled() {
		return false
	}
	var ov *string
	if h != nil {
		ov = h.parallelSpecFlashOverride
	}
	switch strings.ToLower(strings.TrimSpace(hubEnvOrOverride(ov, "ADK_COMPUTER_USE_PARALLEL_SPEC_FLASH"))) {
	case "0", "false", "off", "no":
		return false
	default:
		return true
	}
}

func (h *Hub) bitmapDecisionEnabled() bool {
	var ov *string
	if h != nil {
		ov = h.bitmapDecisionOverride
	}
	switch strings.ToLower(strings.TrimSpace(hubEnvOrOverride(ov, "ADK_COMPUTER_USE_BITMAP_DECISION"))) {
	case "0", "false", "off", "no":
		return false
	default:
		return true
	}
}

// UseDirectVoiceMode reports whether the Hub should route utterances through
// STT -> Decisions API -> Planner instead of opening a Gemini Live WebSocket.
// Gemini Live is the default for real-time voice (neural semantic turn
// detection + continuous audio-visual stream); Planner mode is opt-in via
// ADK_COMPUTER_USE_AGENT_MODE=direct.
func (h *Hub) UseDirectVoiceMode(source string) bool {
	var ov *string
	if h != nil {
		ov = h.agentModeOverride
	}
	mode := strings.ToLower(strings.TrimSpace(hubEnvOrOverride(ov, "ADK_COMPUTER_USE_AGENT_MODE")))
	if mode == "direct" {
		return true
	}
	return mode != "live" && source == "voice_stt"
}

// UseFastHandsMode reports whether directed voice turns heard by Gemini
// Transcribe Live 1 ("Neural Ears & Barge-In") should be handed off to the
// machine-speed Planner ("Fast Hands"). Spoken voice output is not used.
func (h *Hub) UseFastHandsMode() bool {
	if h.planner == nil || h.customSessionFactory {
		return false
	}
	if strings.TrimSpace(hubEnvOrOverride(h.fastHandsOverride, "ADK_COMPUTER_USE_FAST_HANDS")) == "0" {
		return false
	}
	if strings.ToLower(
		strings.TrimSpace(hubEnvOrOverride(h.agentModeOverride, "ADK_COMPUTER_USE_AGENT_MODE")),
	) == "live" {
		return false
	}
	return true
}

// UseDirectAudioMode reports whether voice sessions should bypass the Gemini
// Live WebSocket completely and route local-VAD audio clips directly to 4-lane
// Planner (AudioWAV). Defaults to false (Gemini Live STT is faster and
// more accurate in A/B benchmarks); opt in via ADK_COMPUTER_USE_DIRECT_AUDIO=1
// (or "true") when FastHandsMode is active and voice_output is false.
func (h *Hub) UseDirectAudioMode() bool {
	if !h.UseFastHandsMode() {
		return false
	}
	raw := strings.ToLower(strings.TrimSpace(hubEnvOrOverride(h.directAudioOverride, "ADK_COMPUTER_USE_DIRECT_AUDIO")))
	return raw == "1" || raw == "true" || raw == "on" || raw == "yes"
}

// DirectAudioActive reports whether the currently active session is running in
// Direct-Audio Fast-Hands mode (zero Gemini Live WebSocket).
func (h *Hub) DirectAudioActive() bool {
	return h.directAudioActive.Load()
}

// SubmitVoiceText routes a voice STT transcript directly through Tier-0 regex,
// Tier-1 Decisions API (ambient filtering + 40 quick actions + point_only),
// Tier-1.5 OCR+Decisions click fastpath, and Tier-2 Planner.
func (h *Hub) SubmitVoiceText(ctx context.Context, text string) {
	h.mu.RLock()
	hc := h.host
	h.mu.RUnlock()
	if hc == nil {
		return
	}
	h.dispatchUserText(ctx, hc, strings.TrimSpace(text), "voice_stt", true)
}

// Warmup pre-warms the safety engine and Decisions quick-action router HTTP/2
// connection pools and credentials concurrently off the critical path.
func (h *Hub) Warmup(ctx context.Context) {
	var wg sync.WaitGroup
	if h.safety != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			h.safety.Warmup(ctx)
		}()
	}
	if h.decisionsRouter != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			h.decisionsRouter.Warmup(ctx)
		}()
	}
	if planner := h.planner; planner != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			planner.PrewarmLanes(ctx)
		}()
	}
	wg.Wait()
}

func (h *Hub) prewarmPlannerLanes() {
	planner := h.planner
	if planner == nil {
		return
	}
	parent := h.hubCtx
	if parent == nil {
		parent = context.Background()
	}
	go func() {
		wctx, cancel := context.WithTimeout(parent, 3*time.Second)
		defer cancel()
		planner.PrewarmLanes(wctx)
		// Warm the shortcut Canvas too, so the first "scroll down" does not pay
		// for starting Node.
		if sc := h.getShortcutCanvas(); sc != nil {
			// Own budget: slow lane prewarm must not starve the Node start.
			sctx, scancel := context.WithTimeout(parent, 3*time.Second)
			defer scancel()
			_ = sc.Warmup(sctx)
		}
	}()
}

// Session returns the currently active Gemini Live session, or nil if idle.
func (h *Hub) Session() *live.Session {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.session
}

// Close gracefully stops any active Live session and closes WebSocket clients.
func (h *Hub) Close() error {
	h.audioUplinkMu.Lock()
	h.audioUplinkClosed = true
	h.audioUplinkMu.Unlock()
	h.osEventMu.Lock()
	h.osEventClosed = true
	h.osEventQueue = nil
	h.osEventMu.Unlock()
	h.fastpathMu.Lock()
	h.fastpathClosed = true
	droppedFP := h.fastpathQueue
	h.fastpathQueue = nil
	fpCancel := h.fastpathActiveCancel
	h.fastpathMu.Unlock()
	if fpCancel != nil {
		fpCancel()
	}
	notifyDroppedFastpathJobs(droppedFP, "server_shutdown")
	if h.overlayPruneCancel != nil {
		h.overlayPruneCancel()
	}
	h.StopAll("server_shutdown")
	if h.audioUplinkDone != nil {
		<-h.audioUplinkDone
	}
	if h.osEventDone != nil {
		<-h.osEventDone
	}
	if h.fastpathDone != nil {
		<-h.fastpathDone
	}
	if h.overlayPruneDone != nil {
		<-h.overlayPruneDone
	}
	if h.canvasWatcher != nil {
		h.canvasWatcher.wait()
	}
	h.mu.Lock()
	host := h.host
	h.host = nil
	h.syncHostSafetyLocked()
	h.desktop.Reset()
	h.failPendingHostWaitersLocked("server shutdown")
	framesConn := h.framesConn
	h.framesConn = nil
	obs := make([]*observerClient, 0, len(h.observers))
	for c := range h.observers {
		obs = append(obs, c)
	}
	clear(h.observers)
	h.mu.Unlock()

	if host != nil {
		host.closeWriter()
		if host.conn != nil {
			_ = host.conn.Close(websocket.StatusGoingAway, "server shutdown")
		}
	}
	if framesConn != nil {
		_ = framesConn.Close(websocket.StatusGoingAway, "server shutdown")
	}
	for _, c := range obs {
		c.closeWithStatus(websocket.StatusGoingAway, "server shutdown")
	}
	if h.planner != nil {
		h.planner.CloseJSCanvas()
	}
	h.shortcutCanvasMu.Lock()
	h.shortcutCanvasClosed = true
	scCanvas := h.shortcutCanvas
	h.shortcutCanvas = nil
	h.shortcutCanvasMu.Unlock()
	if scCanvas != nil {
		_ = scCanvas.Close()
	}
	h.waitMemoryDistill()
	return nil
}

// getShortcutCanvas returns the Hub's dedicated JS Canvas for OS-mutating
// fastpath shortcuts and pre-open hints so they never cancel on Planner.Cancel
// or queue behind a running watcher stage.
func (h *Hub) getShortcutCanvas() *jscanvas.Canvas {
	if h == nil {
		return nil
	}
	h.shortcutCanvasMu.Lock()
	defer h.shortcutCanvasMu.Unlock()
	if h.shortcutCanvasClosed {
		return nil
	}
	if h.shortcutCanvas == nil {
		h.shortcutCanvas = jscanvas.New(jscanvas.Config{
			Executor: h.executor,
			Desktop:  h.desktop,
			FrameSnapshot: func() jscanvas.FrameSnapshot {
				if h.mailbox == nil {
					return jscanvas.FrameSnapshot{}
				}
				f := h.mailbox.Latest()
				if f == nil {
					return jscanvas.FrameSnapshot{}
				}
				return jscanvas.FrameSnapshot{
					FrameID: f.FrameID,
					Hash:    f.Hash,
					Width:   f.Width,
					Height:  f.Height,
				}
			},
			PrivacyPaused: func() bool {
				return h.isPrivacyPaused()
			},
		})
	}
	return h.shortcutCanvas
}

func (h *Hub) cancelShortcutCanvas(reason string) {
	if h == nil {
		return
	}
	h.fastpathMu.Lock()
	dropped := h.fastpathQueue
	h.fastpathQueue = nil
	fpCancel := h.fastpathActiveCancel
	h.fastpathMu.Unlock()
	if fpCancel != nil {
		fpCancel()
	}
	notifyDroppedFastpathJobs(dropped, reason)
	h.shortcutCanvasMu.Lock()
	c := h.shortcutCanvas
	h.shortcutCanvasMu.Unlock()
	if c != nil {
		c.CancelAll(reason)
	}
}

func (h *Hub) runFastpathAction(ctx context.Context, cmd protocol.ActionCommand, label string) actions.Result {
	c := h.getShortcutCanvas()
	if c == nil {
		return actions.Result{OK: false, Status: "error", Error: "jscanvas closed or not configured"}
	}
	title := strings.TrimSpace(label)
	if title != "" {
		title = "fastpath:" + title
	}
	dryRun := h.executor != nil && h.executor.IsDryRunContext(ctx)
	res, _, _ := c.RunAction(ctx, cmd, jscanvas.ActionExecOpts{
		Producer:      jscanvas.ProducerFastpath,
		Title:         title,
		SkipPreAction: true,
		DryRun:        dryRun,
	})
	return res
}

func (h *Hub) voiceOutputEnabled() bool {
	var enabled bool
	found, err := h.store.GetSetting("voice_output", &enabled)
	if err != nil || !found {
		return protocol.DefaultSettings().VoiceOutput
	}
	return enabled
}

func (h *Hub) defaultOverlayFadeS() float64 {
	st, err := h.store.GetSettings()
	if err != nil {
		return protocol.DefaultSettings().OverlayFadeS
	}
	if st.OverlayFadeS <= 0 {
		return 0
	}
	return st.OverlayFadeS
}

// StopAll cancels all pending actions/gates, stops the active session, and
// clears transient overlays.
func (h *Hub) StopAll(reason string) {
	h.interrupt(reason, scopeStopAll)
}

// stopAllIfSessionUnchanged performs a StopAll cleanup only when neither
// stopEpoch nor sessionStartSeq has advanced since the stop was scheduled.
// Detaching the dying session under h.mu prevents a concurrent session_start
// from observing the dying session as active and returning early.
func (h *Hub) stopAllIfSessionUnchanged(wantStopEpoch, wantStartSeq uint64, reason string) {
	h.mu.Lock()
	if h.stopEpoch.Load() != wantStopEpoch || h.sessionStartSeq.Load() != wantStartSeq {
		h.mu.Unlock()
		return
	}
	h.stopEpoch.Add(1)
	sess := h.session
	cancel := h.sessionCancel
	h.session = nil
	h.sessionCancel = nil
	h.directAudioActive.Store(false)
	h.mode = "idle"
	h.desiredMuted.Store(true)
	h.desiredMutedGen.Add(1)
	h.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if sess != nil {
		_ = sess.Close()
	}
	// If a new session_start arrived after we detached the old session, leave
	// the new session's state untouched.
	if h.sessionStartSeq.Load() != wantStartSeq {
		return
	}
	h.sttShadowGen.Add(1)
	h.resetWakeWindow()
	h.resetCanvasStageWatcher()
	h.resetSpeculativePartial(true)
	h.interrupt(reason, scopeDropConfirms)
	h.ResetSession()
	h.distillSessionMemory()
	if h.planner != nil {
		h.planner.ResetHistory()
	}
	h.resetSessionContext()
	h.desktop.Reset()
	h.setAXControlsUpdatedAt(time.Time{})
	h.utteranceGate.Reset()
	h.clearPreConnectAudio()
	h.resetDirectVoiceVAD()
	h.resetDirectAudioVAD()
	h.closeRecorder()
	h.specMu.Lock()
	h.lastComputerUseTranscriptAt = time.Time{}
	h.lastUserTurnDoneAt = time.Time{}
	h.specMu.Unlock()
	h.sendHostJSON(map[string]any{"type": "session_state", "active": false, "reason": reason})
	h.broadcastState()
	h.overlays.Clear(nil, false)
	h.broadcastOverlays()
}

func (h *Hub) isCurrentSession(sess *live.Session) bool {
	if h == nil || sess == nil {
		return false
	}
	h.mu.RLock()
	cur := h.session
	h.mu.RUnlock()
	return cur == sess
}

func (h *Hub) currentUserIntent() string {
	if h == nil {
		return ""
	}
	h.mu.RLock()
	sess := h.session
	fallback := h.lastUserIntent
	h.mu.RUnlock()
	if sess != nil {
		if intent := sess.UserIntent(); intent != "" {
			return intent
		}
	}
	return fallback
}

func (h *Hub) setUserIntent(text string) {
	clean := strings.TrimSpace(text)
	if clean == "" {
		return
	}
	h.mu.Lock()
	h.lastUserIntent = clean
	sess := h.session
	h.mu.Unlock()
	if sess != nil {
		sess.SetUserIntent(clean)
	}
}

func (h *Hub) hasPendingConfirm() bool {
	if h.executor != nil && h.executor.PendingConfirmCount() > 0 {
		return true
	}
	if h.controller != nil && len(h.controller.Pending()) > 0 {
		return true
	}
	return false
}

func (h *Hub) hasPendingSafetyGate() bool {
	return h != nil && h.controller != nil && len(h.controller.Pending()) > 0
}

func (h *Hub) isUserPlannerTurnActive() bool {
	return h != nil && h.HasActiveUserTurn()
}

func (h *Hub) isHostSafetyStopped() bool {
	if h == nil {
		return false
	}
	h.mu.RLock()
	stopped := h.hostSafetyState == "stopped"
	h.mu.RUnlock()
	return stopped
}

func (h *Hub) clearHostSafetyStopped() {
	if h == nil {
		return
	}
	h.mu.Lock()
	wasStopped := h.hostSafetyState == "stopped"
	if wasStopped {
		h.hostSafetyState = "active"
		if h.mode == "paused" {
			h.mode = "observing"
		}
	}
	h.mu.Unlock()
	if wasStopped {
		h.notifyCanvasStageWatcher()
	}
}

func (h *Hub) activeCanvasPlanHeader() string {
	if h == nil || h.planner == nil || h.isPrivacyPaused() {
		return ""
	}
	c := h.planner.PeekJSCanvas()
	if c == nil {
		return ""
	}
	return strings.TrimSpace(c.ActivePlanHeader())
}

func (h *Hub) hasArmedCanvasStages() bool {
	if h == nil || h.planner == nil || h.decisionsClient == nil || !h.decisionsClient.Enabled() || h.isPrivacyPaused() {
		return false
	}
	if h.canvasWatcher != nil && h.canvasWatcher.hasDegradedErrors() {
		return false
	}
	c := h.planner.PeekJSCanvas()
	if c == nil {
		return false
	}
	return c.HasRunnableStages()
}

// isPassiveCanvasWatch reports whether the Canvas holds an active standing plan
// with no runnable stage and no tickable checklist item.
func (h *Hub) isPassiveCanvasWatch() bool {
	if h == nil || h.planner == nil || h.isPrivacyPaused() {
		return false
	}
	c := h.planner.PeekJSCanvas()
	if c == nil {
		return false
	}
	man := c.DecisionManifest()
	return man.Active && len(man.Runs) == 0 && man.Item.ID == ""
}

// retireActivePlan retires any active standing plan across every state home in
// strict lock-free order: Canvas -> watcher -> StandingTask -> funnel goal ->
// ActiveGoal. Callers MUST NOT hold Hub, watcher, funnel, ring, or executor locks.
func (h *Hub) retireActivePlan(reason string) {
	if h == nil {
		return
	}
	if reason == "" {
		reason = "plan_retired"
	}
	if h.planner != nil {
		if c := h.planner.PeekJSCanvas(); c != nil {
			c.ClearPlan(reason)
		}
	}
	h.resetCanvasStageWatcher()
	if h.sessionCtx != nil {
		h.sessionCtx.ClearStandingTask()
	}
	h.mu.RLock()
	curSess := h.session
	h.mu.RUnlock()
	if curSess != nil {
		if fnl := curSess.Funnel(); fnl != nil {
			fnl.ClearGoal(reason)
		}
	}
	if h.sessionCtx != nil {
		h.sessionCtx.ClearGoal(reason)
	}
}

func (h *Hub) notifyCanvasStageWatcher() {
	if h != nil && h.canvasWatcher != nil {
		h.canvasWatcher.notify()
	}
}

func (h *Hub) touchCanvasStageWatcherActivity() {
	if h != nil && h.canvasWatcher != nil {
		h.canvasWatcher.touchActivity(h.clock())
	}
}

func (h *Hub) resetCanvasStageWatcher() {
	if h != nil && h.canvasWatcher != nil {
		h.canvasWatcher.reset()
	}
}

func (h *Hub) isDenylistedWorkspace() bool {
	return h.sessionCtx != nil && h.sessionCtx.Snapshot().Denylisted
}

func (h *Hub) isPrivacyPaused() bool {
	h.recMu.RLock()
	paused := h.recDenylisted || h.recScreenLock || h.recSecureIn
	h.recMu.RUnlock()
	if paused {
		return true
	}
	return h.sessionCtx.PrivacyPaused()
}

func resolveHubAppNotesPath(override string) string {
	if p := strings.TrimSpace(override); p != "" {
		return p
	}
	return store.DefaultAppNotesPath()
}

func (h *Hub) syncAppNotesToSessionContext(notes map[string]string) {
	if h.sessionCtx != nil {
		h.sessionCtx.SetAppNotes(notes)
	}
}

func isLiveIdleTimeoutErr(err error) bool {
	if err == nil {
		return false
	}
	low := strings.ToLower(err.Error())
	if strings.Contains(low, "client inactivity") ||
		strings.Contains(low, "idle timeout") ||
		strings.Contains(low, "session closed due to") {
		return true
	}
	return strings.Contains(low, "1008") && strings.Contains(low, "inactiv")
}

func (h *Hub) tryClaimIdleReconnect() bool {
	now := h.clock()
	h.idleReconnectMu.Lock()
	defer h.idleReconnectMu.Unlock()
	if !h.lastIdleReconnectAt.IsZero() && now.Sub(h.lastIdleReconnectAt) < 10*time.Second {
		return false
	}
	h.lastIdleReconnectAt = now
	return true
}

func truncateLog(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "..."
}

func firstStr(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if s, ok := m[k].(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

func firstBool(m map[string]any, keys ...string) bool {
	for _, k := range keys {
		if b, ok := m[k].(bool); ok {
			return b
		}
	}
	return false
}

func jsonInt(v any) (int, bool) {
	switch n := v.(type) {
	case float64:
		return int(n), true
	case int:
		return n, true
	case int64:
		return int(n), true
	default:
		return 0, false
	}
}

func randomHex(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func jsonInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) {
			return 0, false
		}
		return int64(n), true
	case int:
		return int64(n), true
	case int64:
		return n, true
	default:
		return 0, false
	}
}

func jsonFloatRect(v any) ([]float64, bool) {
	switch arr := v.(type) {
	case []any:
		if len(arr) != 4 {
			return nil, false
		}
		out := make([]float64, 4)
		for i, item := range arr {
			f, ok := item.(float64)
			if !ok || math.IsNaN(f) || math.IsInf(f, 0) {
				return nil, false
			}
			out[i] = f
		}
		return out, true
	case []float64:
		if len(arr) != 4 {
			return nil, false
		}
		out := make([]float64, 4)
		copy(out, arr)
		return out, true
	default:
		return nil, false
	}
}

// HandleLiveInterruptedForTest exercises the Gemini Live OnInterrupted handler
// from external integration / synthetic smoke tests.
func (h *Hub) HandleLiveInterruptedForTest() {
	h.handleLiveInterrupted()
}

type testNoopLiveSession struct{}

func (testNoopLiveSession) Send(_ agent.LiveRequest) error { return nil }

func (testNoopLiveSession) Close() error { return nil }

func (h *Hub) ensureTestLiveSession(ctx context.Context) *live.Session {
	h.mu.Lock()
	sess := h.session
	h.mu.Unlock()
	if sess != nil {
		return sess
	}
	s, err := live.Start(ctx, live.Config{
		FastHandsMode:  true,
		SessionContext: h.sessionCtx,
		FrameInterval:  time.Hour,
		TimerTick:      time.Hour,
		OnInterrupted: func() {
			h.handleLiveInterrupted()
		},
		LiveStarter: func(lctx context.Context, _ agent.Agent, _ agent.LiveRunConfig) (agent.LiveSession, iter.Seq2[*session.Event, error], error) {
			seq := func(yield func(*session.Event, error) bool) { <-lctx.Done() }
			return testNoopLiveSession{}, seq, nil
		},
	})
	if err != nil {
		return nil
	}
	h.mu.Lock()
	if h.session == nil {
		h.session = s
		sess = s
	} else {
		sess = h.session
		go func() { _ = s.Close() }()
	}
	h.mu.Unlock()
	return sess
}

// SubmitVoicePartialForTest feeds a real final=false live partial transcript
// through handlePartialVoiceTranscript (exercising speculative partial routing).
func (h *Hub) SubmitVoicePartialForTest(ctx context.Context, text string) {
	sess := h.ensureTestLiveSession(ctx)
	if sess == nil {
		return
	}
	h.broadcastAll(map[string]any{
		"type":  "transcript",
		"role":  "user",
		"text":  text,
		"final": false,
	})
	h.handlePartialVoiceTranscript(sess, sess.TurnSeq(), text)
}

// SubmitVoiceFinalForTest feeds a real final=true live transcript through
// routeVoiceTranscript (exercising speculative dedupe, noise/ambient filters,
// DecisionsRouter, and live_voice_append continuation), mirroring live.Session's
// flushInputTranscript turn sequence bump and SessionContext recording.
func (h *Hub) SubmitVoiceFinalForTest(ctx context.Context, text string) {
	sess := h.ensureTestLiveSession(ctx)
	if sess == nil {
		return
	}
	turnSeq := sess.AdvanceVoiceTurnForTest()
	h.broadcastAll(map[string]any{
		"type":  "transcript",
		"role":  "user",
		"text":  text,
		"final": true,
	})
	h.routeVoiceTranscript(sess, turnSeq, text)
	if h.sessionCtx != nil {
		h.sessionCtx.RecordTurn("user", "voice", strings.TrimSpace(text), turnSeq)
	}
}

// checkNodeReady caches a resolved Node.js binary path once found so repeated
// /api/status polls avoid filesystem lookups, while re-checking whenever Node
// was previously missing so installing Node fixes readiness live.
func (h *Hub) checkNodeReady() (bool, string) {
	h.nodeReadyMu.RLock()
	cached := h.nodeBinPath
	resolve := h.resolveNodeFn
	h.nodeReadyMu.RUnlock()
	if cached != "" {
		return true, ""
	}
	if resolve == nil {
		resolve = jscanvas.ResolveNodeBinary
	}
	p, err := resolve("")
	if err == nil && strings.TrimSpace(p) != "" {
		h.nodeReadyMu.Lock()
		h.nodeBinPath = p
		h.nodeReadyMu.Unlock()
		return true, ""
	}
	if err == nil {
		err = errors.New("Node.js binary not found")
	}
	return false, err.Error()
}
