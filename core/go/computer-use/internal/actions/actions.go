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

// Package actions implements ADK Computer Use's safety-gated desktop action executor.
//
// Pointer actions run non-committing pre_move concurrently with Tier-1 safety
// evaluation via errgroup, extract in-memory 128x128 target crops for vision
// safety checks, verify perceptual dHash stability before commit, and enforce
// physical confirmation and cancellable review-pause gates.
package actions

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"math"
	"math/bits"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"golang.org/x/sync/errgroup"

	"github.com/google/adk-recipes/core/go/computer-use/internal/desktop"
	"github.com/google/adk-recipes/core/go/computer-use/internal/overlays"
	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/core/go/computer-use/internal/safety"
	"github.com/google/adk-recipes/core/go/computer-use/internal/store"
	"github.com/google/adk-recipes/core/go/computer-use/internal/vision"
)

const (
	defaultDedupeWindow          = time.Second
	defaultActionDeadline        = 5 * time.Second
	defaultConfirmExpiry         = 25 * time.Second
	defaultPostActionRetryDelay  = 140 * time.Millisecond
	postActionVerifyMaxPolls     = 2
	postActionPollInterval       = 15 * time.Millisecond
	defaultElementInspectTimeout = 100 * time.Millisecond
	defaultMaxDHashDistance      = 8
	defaultCropSize              = 128
	defaultCropQuality           = 55
	roiPixelHashSize             = 120
	roiGlobalFallbackMinHamming  = 1
	targetPreviewWidth           = 240
	targetPreviewHeight          = 108
	targetPreviewQuality         = 75
	patchL1PixelThreshold        = 84
	patchMaxChangedCap           = 320
	patchChangedRatioLimit       = 0.003
	dialogRefreshTimeout         = 500 * time.Millisecond
	dialogTruncateMaxRawRunes    = 190
	dialogTruncateMinRawRunes    = 160
	dialogTruncateMinNormRunes   = 100
	noVisualChangeHint           = "screen did not visually change; verify state or stop — do NOT click unrelated or decoy controls"
	repeatedNoEffectHint         = "repeated no-effect action blocked; re-check coordinates or try a different approach"
	userManualEditHint           = "user manually took control and edited the screen; re-observe the updated screen before continuing"
)

// ErrUserManualEdit is returned by WaitMutationHold when a soft-yield user
// takeover hold resumes after the user manually edited the screen, so stale
// in-flight action batches unwind with status="screen_changed" instead of
// clicking pre-edit coordinates.
var ErrUserManualEdit = errors.New("screen_changed: user manually edited screen during pause")

// ActionAck represents the execution acknowledgement returned by a paired host.
type ActionAck struct {
	OK             bool    `json:"ok"`
	Error          string  `json:"error,omitempty"`
	LatencyMs      float64 `json:"latency_ms,omitempty"`
	PrePHash       string  `json:"pre_phash,omitempty"`
	PostPHash      string  `json:"post_phash,omitempty"`
	PostDiffHash   uint64  `json:"post_diff_hash,omitempty"`
	PostBytes      int     `json:"post_bytes,omitempty"`
	ClipB64        string  `json:"clip_b64,omitempty"`
	ClipPath       string  `json:"clip_path,omitempty"`
	AXStateChanged bool    `json:"ax_state_changed,omitempty"`
	AXPressStatus  string  `json:"ax_press_status,omitempty"`
	Stdout         string  `json:"stdout,omitempty"`
	Stderr         string  `json:"stderr,omitempty"`
	ExitCode       int     `json:"exit_code,omitempty"`
	TimedOut       bool    `json:"timed_out,omitempty"`
	ImageB64       string  `json:"image_b64,omitempty"`
	ImageMime      string  `json:"image_mime,omitempty"`
}

// HostBridge abstracts communication with the currently paired local desktop host.
type HostBridge interface {
	IsConnected() bool
	SendPreMove(ctx context.Context, x, y int, speed protocol.ActionSpeed) error
	SendAction(ctx context.Context, cmd protocol.ActionCommand) (ActionAck, error)
	CancelAction(ctx context.Context, actionID string) error
	CaptureFreshCropDHash(ctx context.Context, x, y int) (string, error)
	RequestFrame(ctx context.Context) error
}

// CommitCropVerifier is an optional HostBridge capability indicating the
// connected host enforces cmd.VerifyCropPHash atomically during SendAction,
// allowing TierSafe actions to skip a redundant second Go-side
// CaptureFreshCropDHash round-trip.
type CommitCropVerifier interface {
	SupportsCommitCropVerify() bool
}

// DragPointsCapable is an optional HostBridge capability indicating the
// connected host executes multi-waypoint (>2) ActionDrag paths natively.
type DragPointsCapable interface {
	SupportsDragPoints() bool
}

// ElementInspector is an optional HostBridge capability that inspects the live
// UI element at normalized (x, y) coordinates before safety evaluation.
type ElementInspector interface {
	InspectElementAt(ctx context.Context, x, y int) (role, label string, ok bool)
}

// ControlLocator is an optional HostBridge capability that resolves a cached
// AX control at normalized (x, y) coordinates (e.g. via desktop.State.ControlAt).
type ControlLocator interface {
	ControlAt(x, y int) (desktop.Control, bool)
}

// FrameInfo carries the latest screen frame and desktop accessibility metadata.
type FrameInfo struct {
	FrameID       int64
	Width         int
	Height        int
	JPEG          []byte
	Decoded       *vision.DecodedFrame
	FocusedApp    string
	FocusedWindow string
	AXRole        string
	SecureInput   bool
	TargetLabel   string
	DialogText    string
	Layer         string
	DisplayTimeMs int64
	ChangedRect   []float64
	CaptureRegion []float64
}

// Result is the structured outcome returned from Executor.Execute or RespondConfirm.
type Result struct {
	Status         string                  `json:"status"` // ok|deduped|stale_frame|blocked|awaiting_user|cancelled|denied|screen_changed|error
	OK             bool                    `json:"ok"`
	ActionID       string                  `json:"action_id,omitempty"`
	Error          string                  `json:"error,omitempty"`
	VisualChange   *bool                   `json:"visual_change,omitempty"`
	AXStateChanged bool                    `json:"ax_state_changed,omitempty"`
	Hint           string                  `json:"hint,omitempty"`
	Verdict        *protocol.SafetyVerdict `json:"verdict,omitempty"`
	Ack            *ActionAck              `json:"ack,omitempty"`
}

// Config configures an Executor.
type Config struct {
	Bridge               HostBridge
	Desktop              *desktop.State
	Safety               *safety.Engine
	Controller           *safety.ReviewPauseController
	Overlays             *overlays.Store
	Store                *store.Store
	FrameSnapshot        func() FrameInfo
	UserIntent           func() string
	Settings             func() protocol.Settings
	OnSafetyEvent        func(verdict protocol.SafetyVerdict, cmd *protocol.ActionCommand)
	OnSafetyResolved     func(actionID string, decision safety.GateOutcome)
	OnCommitted          func()
	OnVisualCommitted    func()
	OnVisualAction       func(starting bool)
	OnOverlayChanged     func()
	Clock                func() time.Time
	DedupeWindow         time.Duration
	ActionDeadline       time.Duration
	ConfirmExpiry        time.Duration
	PostActionRetryDelay time.Duration
	MaxDHashDistance     int
}

type rgbPatch struct {
	frameID int64
	width   int
	height  int
	pix     []byte // tightly packed RGB: width * height * 3 bytes
}

type focusIdentity struct {
	focusedApp    string
	focusedWindow string
	layer         string
	dialogText    string
}

type pendingConfirm struct {
	cmd           protocol.ActionCommand
	verdict       protocol.SafetyVerdict
	initialDHash  string
	proposalPatch *rgbPatch
	proposalFocus focusIdentity
	hostVerified  bool
	isPointer     bool
	hasCoords     bool
	x             int
	y             int
	expiresAt     time.Time
	timer         *time.Timer
}

// Executor coordinates validation, deduplication, frame freshness, parallel
// pre_move + safety evaluation, review-pause/confirmation gates, and audited
// host execution.
type Executor struct {
	bridge               HostBridge
	desktop              *desktop.State
	safety               *safety.Engine
	controller           *safety.ReviewPauseController
	overlays             *overlays.Store
	store                *store.Store
	frameSnapshot        func() FrameInfo
	userIntent           func() string
	settings             func() protocol.Settings
	onSafetyEvent        func(verdict protocol.SafetyVerdict, cmd *protocol.ActionCommand)
	onSafetyResolved     func(actionID string, decision safety.GateOutcome)
	onCommitted          func()
	onVisualCommitted    func()
	onVisualAction       func(starting bool)
	onOverlayChanged     func()
	clock                func() time.Time
	dedupeWindow         time.Duration
	actionDeadline       time.Duration
	confirmExpiry        time.Duration
	postActionRetryDelay time.Duration
	maxDHashDistance     int

	mu                   sync.Mutex
	lastCommittedFrameID int64
	lastNoEffectSig      string
	dedupeCache          map[string]time.Time
	pendingConfirms      map[string]*pendingConfirm
	activeCancels        map[string]context.CancelFunc
	activeCallouts       map[string]struct{}

	seq               atomic.Uint64
	dryRun            atomic.Bool
	hasDryRunOverride atomic.Bool

	holdCount             atomic.Int32
	userTakeoverHoldCount atomic.Int32
	userEditEpoch         atomic.Uint64
	holdMu                sync.Mutex
	holdCh                chan struct{}
}

// NewExecutor creates a configured Executor with safe defaults.
func NewExecutor(cfg Config) *Executor {
	eng := cfg.Safety
	if eng == nil {
		eng = safety.NewEngine(safety.EngineConfig{ProbeEnabled: false})
	}
	ctrl := cfg.Controller
	if ctrl == nil {
		ctrl = safety.NewReviewPauseController(3 * time.Second)
	}
	clock := cfg.Clock
	if clock == nil {
		clock = time.Now
	}
	dedupeWindow := cfg.DedupeWindow
	if dedupeWindow <= 0 {
		dedupeWindow = defaultDedupeWindow
	}
	deadline := cfg.ActionDeadline
	if deadline <= 0 {
		deadline = defaultActionDeadline
		if raw := strings.TrimSpace(os.Getenv("ADK_COMPUTER_USE_ACTION_TIMEOUT_MS")); raw != "" {
			if ms, err := strconv.Atoi(raw); err == nil && ms >= 1000 && ms <= 30000 {
				deadline = time.Duration(ms) * time.Millisecond
			}
		}
	}
	confirmExpiry := cfg.ConfirmExpiry
	if confirmExpiry <= 0 {
		confirmExpiry = defaultConfirmExpiry
	}
	postActionRetryDelay := cfg.PostActionRetryDelay
	if postActionRetryDelay <= 0 {
		postActionRetryDelay = defaultPostActionRetryDelay
	}
	maxDist := cfg.MaxDHashDistance
	if maxDist <= 0 {
		maxDist = defaultMaxDHashDistance
	}
	settingsFn := cfg.Settings
	if settingsFn == nil {
		settingsFn = protocol.DefaultSettings
	}
	intentFn := cfg.UserIntent
	if intentFn == nil {
		intentFn = func() string { return "" }
	}
	frameFn := cfg.FrameSnapshot
	if frameFn == nil {
		frameFn = func() FrameInfo { return FrameInfo{} }
	}

	return &Executor{
		bridge:               cfg.Bridge,
		desktop:              cfg.Desktop,
		safety:               eng,
		controller:           ctrl,
		overlays:             cfg.Overlays,
		store:                cfg.Store,
		frameSnapshot:        frameFn,
		userIntent:           intentFn,
		settings:             settingsFn,
		onSafetyEvent:        cfg.OnSafetyEvent,
		onSafetyResolved:     cfg.OnSafetyResolved,
		onCommitted:          cfg.OnCommitted,
		onVisualCommitted:    cfg.OnVisualCommitted,
		onVisualAction:       cfg.OnVisualAction,
		onOverlayChanged:     cfg.OnOverlayChanged,
		clock:                clock,
		dedupeWindow:         dedupeWindow,
		actionDeadline:       deadline,
		confirmExpiry:        confirmExpiry,
		postActionRetryDelay: postActionRetryDelay,
		maxDHashDistance:     maxDist,
		dedupeCache:          make(map[string]time.Time),
		pendingConfirms:      make(map[string]*pendingConfirm),
		activeCancels:        make(map[string]context.CancelFunc),
		activeCallouts:       make(map[string]struct{}),
	}
}

func (e *Executor) newActionID() string {
	n := e.seq.Add(1)
	var b [4]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("act-%d-%s", n, hex.EncodeToString(b[:]))
}

// LastCommittedFrameID returns the highest frame ID on which an action committed.
func (e *Executor) LastCommittedFrameID() int64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.lastCommittedFrameID
}

// CurrentFrameInfo returns the latest FrameInfo snapshot from the host.
func (e *Executor) CurrentFrameInfo() FrameInfo {
	if e == nil || e.frameSnapshot == nil {
		return FrameInfo{}
	}
	return e.frameSnapshot()
}

// ResetNoEffect clears the consecutive no-effect action circuit breaker
// (e.g., when a new user turn begins).
func (e *Executor) ResetNoEffect() {
	e.mu.Lock()
	e.lastNoEffectSig = ""
	e.mu.Unlock()
}

type dryRunContextKey struct{}

// WithDryRun returns a derived context that enforces Dry-Run Preview mode for
// actions executed under ctx without mutating global Executor settings.
func WithDryRun(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, dryRunContextKey{}, true)
}

// DryRunFromContext reports whether ctx carries a per-turn dry-run override.
func DryRunFromContext(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(dryRunContextKey{}).(bool)
	return v
}

// SetDryRun atomically enables or disables Practice / Dry-Run Preview mode.
func (e *Executor) SetDryRun(enabled bool) {
	e.dryRun.Store(enabled)
	e.hasDryRunOverride.Store(true)
}

// IsDryRun reports whether Practice / Dry-Run Preview mode is currently active.
func (e *Executor) IsDryRun() bool {
	if e.hasDryRunOverride.Load() {
		return e.dryRun.Load()
	}
	return e.settings().DryRun
}

// IsDryRunContext reports whether Dry-Run Preview mode is active globally or
// via a per-turn context override.
func (e *Executor) IsDryRunContext(ctx context.Context) bool {
	if DryRunFromContext(ctx) {
		return true
	}
	if e == nil {
		return false
	}
	return e.IsDryRun()
}

// Safety returns the safety engine attached to the executor (may be nil).
func (e *Executor) Safety() *safety.Engine {
	if e == nil {
		return nil
	}
	return e.safety
}

// PendingConfirmCount returns the number of active actions awaiting physical user confirmation.
func (e *Executor) PendingConfirmCount() int {
	e.mu.Lock()
	expired := e.pruneExpiredConfirmsLocked(e.clock())
	n := len(e.pendingConfirms)
	e.mu.Unlock()
	for _, id := range expired {
		e.emitSafetyResolved(id, safety.OutcomeTimeout)
	}
	return n
}

// PendingConfirmIDs returns sorted IDs of actions awaiting physical user confirmation.
func (e *Executor) PendingConfirmIDs() []string {
	e.mu.Lock()
	expired := e.pruneExpiredConfirmsLocked(e.clock())
	ids := make([]string, 0, len(e.pendingConfirms))
	for id := range e.pendingConfirms {
		ids = append(ids, id)
	}
	e.mu.Unlock()
	for _, id := range expired {
		e.emitSafetyResolved(id, safety.OutcomeTimeout)
	}
	sort.Strings(ids)
	return ids
}

func (e *Executor) pruneExpiredConfirmsLocked(now time.Time) []string {
	var expired []string
	for id, pc := range e.pendingConfirms {
		if !pc.expiresAt.IsZero() && !now.Before(pc.expiresAt) {
			if pc.timer != nil {
				pc.timer.Stop()
			}
			delete(e.pendingConfirms, id)
			expired = append(expired, id)
		}
	}
	return expired
}

// Execute validates, safety-gates, and executes a single desktop ActionCommand.
// If cmd is type_text containing newlines, it is split via
// safety.SplitActionForSafety so every Return is checked as its own press_key.
func (e *Executor) Execute(ctx context.Context, cmd protocol.ActionCommand) Result {
	return e.executeWithOptions(ctx, cmd, false)
}

// ExecuteContinuation validates, safety-gates, and executes a continuation
// action inside a multi-action JS block, skipping the local DedupeWindow
// without mutating wire cmd.SkipDedupe so OSWorld action packing stays intact.
func (e *Executor) ExecuteContinuation(ctx context.Context, cmd protocol.ActionCommand) Result {
	return e.executeWithOptions(ctx, cmd, true)
}

// HoldCount returns the number of active mutation holds (0 when unheld).
func (e *Executor) HoldCount() int32 {
	if e == nil {
		return 0
	}
	return e.holdCount.Load()
}

// UserEditEpoch returns the monotonic counter incremented whenever a soft-yield
// user takeover hold resumes after a manual edit.
func (e *Executor) UserEditEpoch() uint64 {
	if e == nil {
		return 0
	}
	return e.userEditEpoch.Load()
}

// IsUserTakeoverHoldActive reports whether a soft-yield user takeover hold is
// currently pausing mutating OS actions.
func (e *Executor) IsUserTakeoverHoldActive() bool {
	if e == nil {
		return false
	}
	return e.userTakeoverHoldCount.Load() > 0
}

// HoldMutations pauses new mutating OS actions until the returned release
// callback is invoked (idempotent via sync.Once). Multiple concurrent callers
// are reference-counted so mutations resume only when all holds release.
func (e *Executor) HoldMutations() (release func()) {
	if e == nil {
		return func() {}
	}
	e.holdMu.Lock()
	if e.holdCount.Add(1) == 1 {
		e.holdCh = make(chan struct{})
	}
	e.holdMu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			e.holdMu.Lock()
			if e.holdCount.Add(-1) == 0 && e.holdCh != nil {
				close(e.holdCh)
				e.holdCh = nil
			}
			e.holdMu.Unlock()
		})
	}
}

// HoldMutationsForUserTakeover pauses mutating OS actions while the user has
// manual control during a soft yield. Passing markUserEdit=true to release
// increments UserEditEpoch before waking blocked waiters so stale pre-edit
// action batches unwind cleanly with ErrUserManualEdit.
func (e *Executor) HoldMutationsForUserTakeover() (release func(markUserEdit bool)) {
	if e == nil {
		return func(bool) {}
	}
	e.holdMu.Lock()
	e.userTakeoverHoldCount.Add(1)
	if e.holdCount.Add(1) == 1 {
		e.holdCh = make(chan struct{})
	}
	e.holdMu.Unlock()
	var once sync.Once
	return func(markUserEdit bool) {
		once.Do(func() {
			e.holdMu.Lock()
			if markUserEdit {
				e.userEditEpoch.Add(1)
			}
			e.userTakeoverHoldCount.Add(-1)
			if e.holdCount.Add(-1) == 0 && e.holdCh != nil {
				close(e.holdCh)
				e.holdCh = nil
			}
			e.holdMu.Unlock()
		})
	}
}

func (e *Executor) waitMutationHold(ctx context.Context) (bool, error) {
	if e == nil || e.holdCount.Load() == 0 {
		return false, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	startEditEpoch := e.userEditEpoch.Load()
	waited := false
	for {
		e.holdMu.Lock()
		ch := e.holdCh
		e.holdMu.Unlock()
		if ch == nil {
			if err := ctx.Err(); err != nil {
				return waited, err
			}
			if e.userEditEpoch.Load() != startEditEpoch {
				return waited, ErrUserManualEdit
			}
			return waited, nil
		}
		waited = true
		select {
		case <-ch:
			if err := ctx.Err(); err != nil {
				return waited, err
			}
			if e.holdCount.Load() == 0 {
				if e.userEditEpoch.Load() != startEditEpoch {
					return waited, ErrUserManualEdit
				}
				return waited, nil
			}
		case <-ctx.Done():
			return waited, ctx.Err()
		}
	}
}

func userManualEditResult(actionID string, verdict *protocol.SafetyVerdict, ack *ActionAck) Result {
	return Result{
		Status:   "screen_changed",
		OK:       false,
		ActionID: actionID,
		Verdict:  verdict,
		Ack:      ack,
		Error:    ErrUserManualEdit.Error(),
		Hint:     userManualEditHint,
	}
}

// WaitMutationHold blocks until all active HoldMutations calls have released
// or ctx is cancelled. Uses a 0-alloc fast path when no hold is active.
func (e *Executor) WaitMutationHold(ctx context.Context) error {
	_, err := e.waitMutationHold(ctx)
	return err
}

func isMutatingActionKind(kind protocol.ActionKind) bool {
	switch kind {
	case protocol.ActionWait, protocol.ActionWaitForChange, protocol.ActionViewFile, protocol.ActionCaptureClip:
		return false
	default:
		return true
	}
}

func (e *Executor) executeWithOptions(ctx context.Context, cmd protocol.ActionCommand, skipDedupe bool) Result {
	if !cmd.Kind.Valid() {
		return Result{
			Status: "error",
			OK:     false,
			Error:  fmt.Sprintf("unsupported action kind %q", cmd.Kind),
		}
	}
	if cmd.ID == "" {
		cmd.ID = e.newActionID()
	}
	if isMutatingActionKind(cmd.Kind) && !e.IsDryRunContext(ctx) {
		if err := e.WaitMutationHold(ctx); err != nil {
			if errors.Is(err, ErrUserManualEdit) {
				return userManualEditResult(cmd.ID, nil, nil)
			}
			return Result{
				Status:   "cancelled",
				OK:       false,
				ActionID: cmd.ID,
				Error:    err.Error(),
			}
		}
	}
	if cmd.Args == nil {
		cmd.Args = map[string]any{}
	}
	if cmd.Speed == "" {
		cmd.Speed = e.settings().ActionSpeed
		if cmd.Speed == "" {
			cmd.Speed = protocol.ActionSpeedBalanced
		}
	}

	// Split type_text with newlines so Return is always its own checked press_key.
	segments := safety.SplitActionForSafety(cmd)
	if len(segments) > 1 {
		dedupeFrameID := cmd.FrameID
		if dedupeFrameID == 0 {
			if frame := e.frameSnapshot(); frame.FrameID > 0 {
				dedupeFrameID = frame.FrameID
			}
		}
		dedupeKey := buildDedupeKey(cmd.Kind, cmd.Args, dedupeFrameID)
		var dedupeExpiry time.Time
		dedupeReserved := false
		if !skipDedupe && !cmd.SkipDedupe {
			var ok bool
			ok, dedupeExpiry = e.reserveDedupe(dedupeKey)
			if !ok {
				return Result{
					Status:   "deduped",
					OK:       false,
					ActionID: cmd.ID,
					Error:    "duplicate action within dedupe window",
				}
			}
			dedupeReserved = true
		}
		var last Result
		committedAny := false
		defer func() {
			if dedupeReserved && !committedAny {
				e.releaseDedupe(dedupeKey, dedupeExpiry)
			}
		}()
		for i, seg := range segments {
			if i > 0 && isMutatingActionKind(seg.Kind) && !e.IsDryRunContext(ctx) {
				if err := e.WaitMutationHold(ctx); err != nil {
					if errors.Is(err, ErrUserManualEdit) {
						return userManualEditResult(cmd.ID, nil, nil)
					}
					return Result{
						Status:   "cancelled",
						OK:       false,
						ActionID: cmd.ID,
						Error:    err.Error(),
					}
				}
			}
			if i+1 < len(segments) {
				seg.SkipVisualVerify = true
			}
			last = e.executeSingle(ctx, seg, true)
			if last.OK {
				committedAny = true
			}
			if !last.OK {
				if committedAny && !skipDedupe {
					e.recordDedupe(dedupeKey)
				}
				return last
			}
		}
		if !skipDedupe {
			e.recordDedupe(dedupeKey)
		}
		return last
	}
	return e.executeSingle(ctx, segments[0], skipDedupe)
}

func (e *Executor) recordDedupe(key string) {
	if key == "" {
		return
	}
	e.mu.Lock()
	e.dedupeCache[key] = e.clock().Add(e.dedupeWindow)
	e.mu.Unlock()
}

func (e *Executor) executeSingle(ctx context.Context, cmd protocol.ActionCommand, skipDedupe bool) Result {
	// Clone and validate/clamp 0..1000 coordinates.
	argsCopy, x, y, hasCoords, err := validateAndClampArgs(cmd.Kind, cmd.Args)
	if err != nil {
		return Result{
			Status:   "error",
			OK:       false,
			ActionID: cmd.ID,
			Error:    err.Error(),
		}
	}
	cmd.Args = argsCopy

	frame := e.frameSnapshot()
	if cmd.FrameID == 0 && frame.FrameID > 0 {
		cmd.FrameID = frame.FrameID
	}

	dialogText := strings.TrimSpace(cmd.DialogText)
	if dialogText == "" {
		dialogText = strings.TrimSpace(frame.DialogText)
	}
	layer := strings.TrimSpace(cmd.Layer)
	if layer == "" {
		layer = strings.TrimSpace(frame.Layer)
	}
	proposalFocus := focusIdentity{
		focusedApp:    strings.TrimSpace(frame.FocusedApp),
		focusedWindow: strings.TrimSpace(frame.FocusedWindow),
		layer:         strings.TrimSpace(frame.Layer),
		dialogText:    strings.TrimSpace(frame.DialogText),
	}

	// Practice / Dry-Run Preview mode: evaluate safety BEFORE short-circuiting so
	// blocked actions (e.g. rm -rf /, cmd+opt+shift+q, password fields) return
	// status="blocked" instead of previewing as OK.
	if e.IsDryRunContext(ctx) && cmd.Kind != protocol.ActionWait {
		if e.safety != nil {
			axRole, targetLabel := frame.AXRole, frame.TargetLabel
			if isPointerCommitAction(cmd.Kind) && hasCoords {
				axRole, targetLabel = e.resolvePointerTarget(ctx, x, y, frame)
			}
			sctx := safety.Context{
				Action:                 cmd,
				UserIntent:             e.userIntent(),
				FocusedApp:             frame.FocusedApp,
				FocusedWindow:          frame.FocusedWindow,
				AXRole:                 axRole,
				SecureInput:            frame.SecureInput,
				TargetLabel:            targetLabel,
				DialogText:             dialogText,
				Layer:                  layer,
				SkipRunawayActionCount: cmd.SkipRunawayActionCount,
			}
			verdict := e.safety.Evaluate(ctx, sctx)
			if verdict.Tier == protocol.TierBlock {
				e.hideGhostCursor()
				e.emitSafetyEvent(verdict, &cmd)
				e.recordAudit("action_blocked", verdict.Reason, map[string]any{
					"action_id": cmd.ID,
					"kind":      string(cmd.Kind),
					"args":      RedactArgs(cmd.Kind, cmd.Args),
					"tier":      string(verdict.Tier),
					"source":    string(verdict.Source),
					"reason":    verdict.Reason,
				})
				return Result{
					Status:   "blocked",
					OK:       false,
					ActionID: cmd.ID,
					Verdict:  &verdict,
					Error:    verdict.Reason,
				}
			}
		}
		return e.runDryRunPreview(cmd, x, y, hasCoords)
	}

	if e.bridge == nil || !e.bridge.IsConnected() {
		if cmd.Kind != protocol.ActionWait {
			return Result{
				Status:   "error",
				OK:       false,
				ActionID: cmd.ID,
				Error:    "no paired desktop host connected",
			}
		}
	}
	if cmd.Kind == protocol.ActionDrag {
		if pts, ok := cmd.Args["points"].([][2]int); ok && len(pts) > 2 {
			if capBridge, hasCap := e.bridge.(DragPointsCapable); hasCap && !capBridge.SupportsDragPoints() {
				return Result{
					Status:   "error",
					OK:       false,
					ActionID: cmd.ID,
					Error:    "connected host does not support multi-point dragPath (>2 waypoints); use sequential drag() calls",
				}
			}
		}
	}

	// Frame freshness guard: reject actions targeting frames older than last committed.
	e.mu.Lock()
	lastFrame := e.lastCommittedFrameID
	e.mu.Unlock()
	if cmd.FrameID > 0 && lastFrame > 0 && cmd.FrameID < lastFrame {
		e.recordAudit(
			"action_rejected_stale",
			fmt.Sprintf("stale frame %d < %d", cmd.FrameID, lastFrame),
			map[string]any{
				"action_id":               cmd.ID,
				"kind":                    string(cmd.Kind),
				"frame_id":                cmd.FrameID,
				"last_committed_frame_id": lastFrame,
			},
		)
		return Result{
			Status:   "stale_frame",
			OK:       false,
			ActionID: cmd.ID,
			Error:    fmt.Sprintf("stale frame_id %d < last_committed_frame_id %d", cmd.FrameID, lastFrame),
		}
	}

	// 1-second (kind, canonical_args, frame_id) LLM dedupe window; callers that
	// explicitly allow rapid identical repeats set SkipDedupe (distinct from
	// SkipVisualVerify, which only controls post-action visual verification).
	// Atomically reserve dedupeKey under e.mu to eliminate check-then-commit TOCTOU.
	dedupeKey := buildDedupeKey(cmd.Kind, cmd.Args, cmd.FrameID)
	var dedupeExpiry time.Time
	dedupeReserved := false
	if !skipDedupe && !cmd.SkipDedupe {
		var ok bool
		ok, dedupeExpiry = e.reserveDedupe(dedupeKey)
		if !ok {
			return Result{
				Status:   "deduped",
				OK:       false,
				ActionID: cmd.ID,
				Error:    "duplicate action within dedupe window",
			}
		}
		dedupeReserved = true
	}
	committed := false
	defer func() {
		if dedupeReserved && !committed {
			e.releaseDedupe(dedupeKey, dedupeExpiry)
		}
	}()

	// No-effect repeat circuit breaker: block consecutive identical mutating
	// actions when the previous attempt caused no visual change.
	actionSig := ""
	if isVisualMutatingAction(cmd.Kind) {
		actionSig = actionSignature(cmd.Kind, cmd.Args, x, y, hasCoords)
		if actionSig != "" && e.isRepeatedNoEffect(actionSig) {
			e.recordAudit("action_blocked_no_effect", repeatedNoEffectHint, map[string]any{
				"action_id": cmd.ID,
				"kind":      string(cmd.Kind),
				"args":      RedactArgs(cmd.Kind, cmd.Args),
				"signature": actionSig,
			})
			return Result{
				Status:   "blocked",
				OK:       false,
				ActionID: cmd.ID,
				Error:    repeatedNoEffectHint,
				Hint:     repeatedNoEffectHint,
			}
		}
	}

	// Local wait executes without needing host roundtrip if host disconnected.
	if cmd.Kind == protocol.ActionWait && (e.bridge == nil || !e.bridge.IsConnected()) {
		waitRes := e.runLocalWait(ctx, cmd)
		committed = waitRes.OK
		return waitRes
	}

	// Register per-action cancellable context so CancelAll aborts in-flight actions.
	actCtx, actCancel := context.WithCancel(ctx)
	e.registerActiveCancel(cmd.ID, actCancel)
	defer func() {
		actCancel()
		e.unregisterActiveCancel(cmd.ID)
	}()

	isPointer := isPointerCommitAction(cmd.Kind) && hasCoords

	// Reuse DecodedFrame to avoid redundant jpeg.Decode calls for crop extraction and dHash.
	decoded := frame.Decoded
	if decoded == nil && len(frame.JPEG) > 0 {
		decoded = vision.NewDecodedFrame(frame.JPEG)
	}

	safetyChecksEnabled := e.safety != nil && e.safety.ChecksEnabled()

	// Skip full-frame/crop base64 encoding when remote safety probing is disabled,
	// in minimal safety mode, or on the safe navigation fast-path.
	needProbeMedia := e.safety != nil && e.safety.NeedsMediaFor(cmd)
	var probePHash string
	var cropB64 string
	var frameB64 string
	if isPointer && safetyChecksEnabled && decoded != nil {
		if needProbeMedia {
			if crop, cropErr := decoded.ExtractTargetCrop(x, y, defaultCropSize, defaultCropQuality); cropErr == nil {
				cropB64 = base64.StdEncoding.EncodeToString(crop)
			}
		}
		if dh, dhErr := decoded.CropDHash(x, y, defaultCropSize); dhErr == nil {
			probePHash = dh
		}
	}
	if needProbeMedia && len(frame.JPEG) > 0 {
		frameB64 = base64.StdEncoding.EncodeToString(frame.JPEG)
	}

	axRole, targetLabel := frame.AXRole, frame.TargetLabel
	if isPointer {
		axRole, targetLabel = e.resolvePointerTarget(actCtx, x, y, frame)
	}

	sctx := safety.Context{
		Action:                 cmd,
		UserIntent:             e.userIntent(),
		FocusedApp:             frame.FocusedApp,
		FocusedWindow:          frame.FocusedWindow,
		AXRole:                 axRole,
		SecureInput:            frame.SecureInput,
		TargetLabel:            targetLabel,
		DialogText:             dialogText,
		Layer:                  layer,
		SkipRunawayActionCount: cmd.SkipRunawayActionCount,
		CropJPEGB64:            cropB64,
		FrameJPEGB64:           frameB64,
		CropPHash:              probePHash,
	}

	// Run CaptureFreshCropDHash -> SendPreMove concurrently with safety.Evaluate
	// via errgroup when safety checks are enabled. CaptureFreshCropDHash completes
	// before SendPreMove so the cursor never appears in the pre-move crop.
	// When safety checks are disabled, skip both roundtrips so clicks fire immediately.
	var (
		verdict      protocol.SafetyVerdict
		initialDHash string
		hostVerified bool
		dhashErr     error
		preMoveErr   error
	)
	if !safetyChecksEnabled {
		if e.safety != nil {
			verdict = e.safety.Evaluate(actCtx, sctx)
		} else if floor := safety.EvaluateHardDenyFloor(sctx); floor != nil {
			verdict = *floor
		} else {
			verdict = protocol.SafetyVerdict{
				Tier:   protocol.TierSafe,
				Source: protocol.SourceLocalRule,
				Reason: "safety checks disabled",
			}
		}
	} else {
		g, gctx := errgroup.WithContext(actCtx)
		if isPointer && e.bridge != nil && e.bridge.IsConnected() {
			g.Go(func() error {
				bridgeVerifiesAtCommit := false
				if cv, ok := e.bridge.(CommitCropVerifier); ok && cv.SupportsCommitCropVerify() {
					bridgeVerifiesAtCommit = true
				}
				if bridgeVerifiesAtCommit && frame.Decoded != nil {
					if dh, err := frame.Decoded.CropDHash(
						x,
						y,
						defaultCropSize,
					); err == nil &&
						strings.TrimSpace(dh) != "" {
						initialDHash = strings.TrimSpace(dh)
					}
				}
				if initialDHash == "" {
					dh, dhErr := e.bridge.CaptureFreshCropDHash(gctx, x, y)
					if dhErr != nil {
						dhashErr = dhErr
						return dhErr
					}
					if trimmed := strings.TrimSpace(dh); trimmed != "" {
						initialDHash = trimmed
						hostVerified = true
					} else {
						initialDHash = probePHash
					}
				}
				e.setGhostCursorWithAction(x, y, true, string(cmd.Kind), ghostCursorActionKind(cmd.Kind))
				if err := e.bridge.SendPreMove(gctx, x, y, cmd.Speed); err != nil {
					preMoveErr = err
					return err
				}
				return nil
			})
		} else if isPointer {
			initialDHash = probePHash
		}
		g.Go(func() error {
			verdict = e.safety.Evaluate(gctx, sctx)
			return nil
		})
		_ = g.Wait()
	}

	if dhashErr != nil {
		e.hideGhostCursor()
		if errors.Is(dhashErr, context.Canceled) || errors.Is(actCtx.Err(), context.Canceled) {
			e.recordAudit("action_cancelled", dhashErr.Error(), map[string]any{
				"action_id": cmd.ID,
				"kind":      string(cmd.Kind),
				"error":     dhashErr.Error(),
			})
			return Result{
				Status:   "cancelled",
				OK:       false,
				ActionID: cmd.ID,
				Error:    dhashErr.Error(),
			}
		}
		e.recordAudit("action_screen_unverified", dhashErr.Error(), map[string]any{
			"action_id": cmd.ID,
			"kind":      string(cmd.Kind),
			"error":     dhashErr.Error(),
		})
		return Result{
			Status:   "screen_unverified",
			OK:       false,
			ActionID: cmd.ID,
			Error:    fmt.Sprintf("screen_unverified: %v", dhashErr),
		}
	}

	if preMoveErr != nil {
		e.hideGhostCursor()
		if errors.Is(preMoveErr, context.Canceled) || errors.Is(actCtx.Err(), context.Canceled) {
			e.recordAudit("action_cancelled", preMoveErr.Error(), map[string]any{
				"action_id": cmd.ID,
				"kind":      string(cmd.Kind),
				"error":     preMoveErr.Error(),
			})
			return Result{
				Status:   "cancelled",
				OK:       false,
				ActionID: cmd.ID,
				Verdict:  &verdict,
				Error:    preMoveErr.Error(),
			}
		}
		e.recordAudit("action_pre_move_failed", fmt.Sprintf("%s pre_move failed", cmd.Kind), map[string]any{
			"action_id": cmd.ID,
			"kind":      string(cmd.Kind),
			"error":     preMoveErr.Error(),
		})
		return Result{
			Status:   "error",
			OK:       false,
			ActionID: cmd.ID,
			Verdict:  &verdict,
			Error:    fmt.Sprintf("pre_move failed: %v", preMoveErr),
		}
	}

	// Handle verdict tiers.
	switch verdict.Tier {
	case protocol.TierBlock:
		if isPointer {
			e.setGhostCursorWithAction(x, y, true, "Blocked", "safety_blocked")
		} else {
			e.hideGhostCursor()
		}
		e.emitSafetyEvent(verdict, &cmd)
		e.recordAudit("action_blocked", verdict.Reason, map[string]any{
			"action_id": cmd.ID,
			"kind":      string(cmd.Kind),
			"args":      RedactArgs(cmd.Kind, cmd.Args),
			"tier":      string(verdict.Tier),
			"source":    string(verdict.Source),
			"reason":    verdict.Reason,
		})
		return Result{
			Status:   "blocked",
			OK:       false,
			ActionID: cmd.ID,
			Verdict:  &verdict,
			Error:    verdict.Reason,
		}

	case protocol.TierConfirmRequired:
		// Non-blocking: register pending confirmation resolved by RespondConfirm or active expiry timer.
		var proposalPatch *rgbPatch
		if isPointer && decoded != nil {
			if initialDHash == "" {
				if dh, dhErr := decoded.CropDHash(x, y, defaultCropSize); dhErr == nil {
					initialDHash = strings.TrimSpace(dh)
				}
			}
			if img, imgErr := decoded.Image(); imgErr == nil && img != nil && !img.Bounds().Empty() {
				rect, markerX, markerY := targetPreviewRect(img.Bounds(), x, y, targetPreviewWidth, targetPreviewHeight)
				if !rect.Empty() {
					proposalPatch = extractRGBPatch(img, rect)
					if proposalPatch != nil {
						proposalPatch.frameID = frame.FrameID
					}
					if previewJPEG, encErr := encodeTargetPreviewJPEG(
						img,
						rect,
						targetPreviewQuality,
					); encErr == nil &&
						len(previewJPEG) > 0 {
						verdict.TargetCropB64 = base64.StdEncoding.EncodeToString(previewJPEG)
						verdict.TargetCropX = clampPercent(
							int(math.Round(float64(markerX) * 100.0 / float64(rect.Dx()))),
						)
						verdict.TargetCropY = clampPercent(
							int(math.Round(float64(markerY) * 100.0 / float64(rect.Dy()))),
						)
					}
				}
			}
		}
		return e.registerPendingConfirm(
			cmd,
			verdict,
			initialDHash,
			proposalPatch,
			proposalFocus,
			hostVerified,
			isPointer,
			hasCoords,
			x,
			y,
		)

	case protocol.TierReviewPause:
		countdownS := verdict.CountdownS
		if countdownS <= 0 {
			countdownS = e.settings().ReviewPauseS
		}
		if countdownS < 0 {
			countdownS = 3.0
		}
		countdown := time.Duration(countdownS * float64(time.Second))
		summary := verdict.Summary
		if summary == "" {
			summary = fmt.Sprintf("%s: %s", cmd.Kind, verdict.Reason)
		}

		// Show near-target callout annotation during review pause, always cleared on exit.
		calloutID := "review-" + cmd.ID
		e.addReviewCallout(calloutID, x, y, hasCoords, summary, countdownS+1.0)
		defer e.removeReviewCallout(calloutID)

		e.emitSafetyEvent(verdict, &cmd)
		e.recordAudit("action_review_pause", summary, map[string]any{
			"action_id":   cmd.ID,
			"kind":        string(cmd.Kind),
			"args":        RedactArgs(cmd.Kind, cmd.Args),
			"tier":        string(verdict.Tier),
			"source":      string(verdict.Source),
			"reason":      verdict.Reason,
			"countdown_s": countdownS,
		})
		outcome := e.controller.AwaitReviewPause(actCtx, cmd.ID, countdown, summary)
		e.emitSafetyResolved(cmd.ID, outcome)

		if outcome != safety.OutcomeProceed {
			e.hideGhostCursor()
			if e.bridge != nil && e.bridge.IsConnected() {
				_ = e.bridge.CancelAction(context.Background(), cmd.ID)
			}
			e.recordAudit("action_review_cancelled", summary, map[string]any{
				"action_id": cmd.ID,
				"kind":      string(cmd.Kind),
				"args":      RedactArgs(cmd.Kind, cmd.Args),
				"outcome":   string(outcome),
			})
			return Result{
				Status:   "cancelled",
				OK:       false,
				ActionID: cmd.ID,
				Verdict:  &verdict,
				Error:    "review pause cancelled",
			}
		}
	}

	res := e.commitAction(actCtx, cmd, verdict, initialDHash, nil, proposalFocus, hostVerified, isPointer, x, y, dedupeKey, actionSig)
	committed = res.OK
	return res
}

// RespondConfirm resolves a pending confirm_required action.
// Allowing execution (allow=true) strictly requires physical=true; denying
// (allow=false) is always permitted so HUD Deny works reliably.
func (e *Executor) RespondConfirm(ctx context.Context, actionID string, allow bool, physical bool) (Result, error) {
	if allow && !physical {
		return Result{
			Status:   "error",
			OK:       false,
			ActionID: actionID,
			Error:    safety.ErrNonPhysicalConfirmation.Error(),
		}, safety.ErrNonPhysicalConfirmation
	}

	e.mu.Lock()
	expired := e.pruneExpiredConfirmsLocked(e.clock())
	pending, ok := e.pendingConfirms[actionID]
	if ok {
		if pending.timer != nil {
			pending.timer.Stop()
		}
		delete(e.pendingConfirms, actionID)
	}
	e.mu.Unlock()

	for _, id := range expired {
		e.emitSafetyResolved(id, safety.OutcomeTimeout)
	}

	if !ok {
		if !allow {
			e.hideGhostCursor()
			e.emitSafetyResolved(actionID, safety.OutcomeCancelled)
		}
		return Result{
			Status:   "error",
			OK:       false,
			ActionID: actionID,
			Error:    fmt.Sprintf("no pending confirmation for action %q", actionID),
		}, nil
	}

	if !allow {
		e.hideGhostCursor()
		e.emitSafetyResolved(actionID, safety.OutcomeDenied)
		e.recordAudit("action_confirm_denied", pending.verdict.Reason, map[string]any{
			"action_id": actionID,
			"kind":      string(pending.cmd.Kind),
			"args":      RedactArgs(pending.cmd.Kind, pending.cmd.Args),
		})
		return Result{
			Status:   "denied",
			OK:       false,
			ActionID: actionID,
			Verdict:  &pending.verdict,
		}, nil
	}

	if e.safety != nil && e.safety.Runaway != nil {
		e.safety.Runaway.NoteUserInput()
	}
	e.ResetNoEffect()
	e.emitSafetyResolved(actionID, safety.OutcomeConfirmed)
	if e.IsDryRunContext(ctx) {
		return e.runDryRunPreview(pending.cmd, pending.x, pending.y, pending.hasCoords), nil
	}
	dedupeKey := buildDedupeKey(pending.cmd.Kind, pending.cmd.Args, pending.cmd.FrameID)
	actionSig := ""
	if isVisualMutatingAction(pending.cmd.Kind) {
		actionSig = actionSignature(pending.cmd.Kind, pending.cmd.Args, pending.x, pending.y, pending.isPointer)
	}
	actCtx, actCancel := context.WithCancel(ctx)
	e.registerActiveCancel(pending.cmd.ID, actCancel)
	defer func() {
		actCancel()
		e.unregisterActiveCancel(pending.cmd.ID)
	}()
	return e.commitAction(
		actCtx,
		pending.cmd,
		pending.verdict,
		pending.initialDHash,
		pending.proposalPatch,
		pending.proposalFocus,
		pending.hostVerified,
		pending.isPointer,
		pending.x,
		pending.y,
		dedupeKey,
		actionSig,
	), nil
}

func (e *Executor) registerPendingConfirm(
	cmd protocol.ActionCommand,
	verdict protocol.SafetyVerdict,
	initialDHash string,
	proposalPatch *rgbPatch,
	proposalFocus focusIdentity,
	hostVerified bool,
	isPointer bool,
	hasCoords bool,
	x, y int,
) Result {
	actionID := cmd.ID
	pc := &pendingConfirm{
		cmd:           cmd,
		verdict:       verdict,
		initialDHash:  initialDHash,
		proposalPatch: proposalPatch,
		proposalFocus: proposalFocus,
		hostVerified:  hostVerified,
		isPointer:     isPointer,
		hasCoords:     hasCoords,
		x:             x,
		y:             y,
		expiresAt:     e.clock().Add(e.confirmExpiry),
	}
	e.mu.Lock()
	expired := e.pruneExpiredConfirmsLocked(e.clock())
	if prev, exists := e.pendingConfirms[actionID]; exists && prev.timer != nil {
		prev.timer.Stop()
	}
	pc.timer = time.AfterFunc(e.confirmExpiry, func() {
		e.mu.Lock()
		if e.pendingConfirms[actionID] != pc {
			e.mu.Unlock()
			return
		}
		delete(e.pendingConfirms, actionID)
		e.mu.Unlock()
		e.hideGhostCursor()
		e.emitSafetyResolved(actionID, safety.OutcomeTimeout)
	})
	e.pendingConfirms[actionID] = pc
	e.mu.Unlock()
	for _, id := range expired {
		e.emitSafetyResolved(id, safety.OutcomeTimeout)
	}

	e.emitSafetyEvent(verdict, &cmd)
	e.recordAudit("action_confirm_required", verdict.Reason, map[string]any{
		"action_id": cmd.ID,
		"kind":      string(cmd.Kind),
		"args":      RedactArgs(cmd.Kind, cmd.Args),
		"tier":      string(verdict.Tier),
		"source":    string(verdict.Source),
		"reason":    verdict.Reason,
	})
	return Result{
		Status:   "awaiting_user",
		OK:       false,
		ActionID: cmd.ID,
		Verdict:  &verdict,
	}
}

func (e *Executor) waitMutationHoldBeforeCommit(
	ctx context.Context,
	cmd protocol.ActionCommand,
	verdict protocol.SafetyVerdict,
) (bool, *Result) {
	if !isMutatingActionKind(cmd.Kind) {
		return false, nil
	}
	waited, err := e.waitMutationHold(ctx)
	if errors.Is(err, ErrUserManualEdit) {
		e.recordAudit("action_screen_changed", err.Error(), map[string]any{
			"action_id": cmd.ID,
			"kind":      string(cmd.Kind),
			"args":      RedactArgs(cmd.Kind, cmd.Args),
			"error":     err.Error(),
		})
		res := userManualEditResult(cmd.ID, &verdict, nil)
		return waited, &res
	}
	if err == nil && ctx != nil {
		err = ctx.Err()
	}
	if err == nil {
		return waited, nil
	}
	e.recordAudit("action_cancelled", err.Error(), map[string]any{
		"action_id": cmd.ID,
		"kind":      string(cmd.Kind),
		"args":      RedactArgs(cmd.Kind, cmd.Args),
		"error":     err.Error(),
	})
	return waited, &Result{
		Status:   "cancelled",
		OK:       false,
		ActionID: cmd.ID,
		Verdict:  &verdict,
		Error:    err.Error(),
	}
}

func normalizeDialogTextForCompare(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	prevSpace := true
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
			prevSpace = false
		} else if !prevSpace {
			b.WriteByte(' ')
			prevSpace = true
		}
	}
	return strings.TrimSpace(b.String())
}

func dialogTextMatches(proposal, current string) bool {
	normA := normalizeDialogTextForCompare(proposal)
	normB := normalizeDialogTextForCompare(current)
	if normA == normB {
		return true
	}
	if normA == "" || normB == "" {
		return false
	}
	rawA := len([]rune(strings.TrimSpace(proposal)))
	rawB := len([]rune(strings.TrimSpace(current)))
	minRaw, maxRaw := rawA, rawB
	if minRaw > maxRaw {
		minRaw, maxRaw = maxRaw, minRaw
	}
	if maxRaw < dialogTruncateMaxRawRunes || minRaw < dialogTruncateMinRawRunes {
		return false
	}
	shorter, longer := normA, normB
	if len(shorter) > len(longer) {
		shorter, longer = longer, shorter
	}
	if len([]rune(shorter)) < dialogTruncateMinNormRunes {
		return false
	}
	return strings.HasPrefix(longer, shorter)
}

func (e *Executor) verifyKeyboardCommit(
	ctx context.Context,
	cmd protocol.ActionCommand,
	verdict protocol.SafetyVerdict,
	proposalFocus focusIdentity,
) *Result {
	curFrame := e.frameSnapshot()
	curApp := strings.TrimSpace(curFrame.FocusedApp)
	curWindow := strings.TrimSpace(curFrame.FocusedWindow)
	curDialogText := strings.TrimSpace(curFrame.DialogText)

	// macOS ax_info and ax_controls_snapshot can transiently disagree on DialogText
	// (e.g., ax_info omits DialogText on deeply nested focus, or AXControlScanner
	// filters PII/long filenames differently). Request a bounded refresh before
	// failing closed if app and window focus are unchanged.
	if (verdict.Tier == protocol.TierConfirmRequired || verdict.Tier == protocol.TierReviewPause) &&
		proposalFocus.dialogText != "" && !dialogTextMatches(proposalFocus.dialogText, curDialogText) &&
		(proposalFocus.focusedApp == "" || strings.EqualFold(proposalFocus.focusedApp, curApp)) &&
		(proposalFocus.focusedWindow == "" || strings.EqualFold(proposalFocus.focusedWindow, curWindow)) &&
		e.bridge != nil && e.bridge.IsConnected() {
		reqCtx, reqCancel := context.WithTimeout(ctx, dialogRefreshTimeout)
		_ = e.bridge.RequestFrame(reqCtx)
		reqCancel()
		deadline := time.Now().Add(dialogRefreshTimeout)
	pollDialogRefresh:
		for {
			curFrame = e.frameSnapshot()
			curApp = strings.TrimSpace(curFrame.FocusedApp)
			curWindow = strings.TrimSpace(curFrame.FocusedWindow)
			curDialogText = strings.TrimSpace(curFrame.DialogText)
			if dialogTextMatches(proposalFocus.dialogText, curDialogText) ||
				(proposalFocus.focusedApp != "" && !strings.EqualFold(proposalFocus.focusedApp, curApp)) ||
				(proposalFocus.focusedWindow != "" && curWindow != "" && !strings.EqualFold(proposalFocus.focusedWindow, curWindow)) ||
				!time.Now().Before(deadline) {
				break
			}
			select {
			case <-ctx.Done():
				break pollDialogRefresh
			case <-time.After(postActionPollInterval):
			}
		}
		if err := ctx.Err(); err != nil {
			e.recordAudit("action_cancelled", err.Error(), map[string]any{
				"action_id": cmd.ID,
				"kind":      string(cmd.Kind),
				"args":      RedactArgs(cmd.Kind, cmd.Args),
				"error":     err.Error(),
			})
			return &Result{
				Status:   "cancelled",
				OK:       false,
				ActionID: cmd.ID,
				Verdict:  &verdict,
				Error:    err.Error(),
			}
		}
	}

	curLayer := strings.TrimSpace(curFrame.Layer)

	// Re-run the <100us hard-deny floor against live desktop state before sending keystrokes.
	allowSudo := e.safety != nil && e.safety.AllowSudo() && e.safety.SafetyMode() == protocol.SafetyModeMinimal
	curSctx := safety.Context{
		Action:        cmd,
		UserIntent:    e.userIntent(),
		FocusedApp:    curFrame.FocusedApp,
		FocusedWindow: curFrame.FocusedWindow,
		AXRole:        curFrame.AXRole,
		SecureInput:   curFrame.SecureInput,
		TargetLabel:   curFrame.TargetLabel,
		DialogText:    curDialogText,
		Layer:         curLayer,
		AllowSudo:     allowSudo,
	}
	floor := safety.EvaluateHardDenyFloor(curSctx)
	if floor != nil && floor.Tier == protocol.TierBlock {
		e.emitSafetyEvent(*floor, &cmd)
		e.recordAudit("action_blocked", floor.Reason, map[string]any{
			"action_id": cmd.ID,
			"kind":      string(cmd.Kind),
			"args":      RedactArgs(cmd.Kind, cmd.Args),
			"tier":      string(floor.Tier),
			"source":    string(floor.Source),
			"reason":    floor.Reason,
		})
		return &Result{
			Status:   "blocked",
			OK:       false,
			ActionID: cmd.ID,
			Verdict:  floor,
			Error:    floor.Reason,
		}
	}

	if proposalFocus.focusedApp != "" && !strings.EqualFold(proposalFocus.focusedApp, curApp) {
		reason := fmt.Sprintf("focus_changed: app %q -> %q", proposalFocus.focusedApp, curApp)
		e.recordAudit("action_focus_changed", reason, map[string]any{
			"action_id":    cmd.ID,
			"kind":         string(cmd.Kind),
			"proposal_app": proposalFocus.focusedApp,
			"current_app":  curApp,
		})
		return &Result{
			Status:   "screen_changed",
			OK:       false,
			ActionID: cmd.ID,
			Verdict:  &verdict,
			Error:    "screen_changed: " + reason,
		}
	}

	// Escalate newly appeared destructive dialogs into a real pending confirmation
	// so every emitted confirm_required event has a matching PendingConfirm entry.
	if floor != nil && floor.Tier == protocol.TierConfirmRequired && verdict.Tier != protocol.TierConfirmRequired {
		curFocus := focusIdentity{
			focusedApp:    curApp,
			focusedWindow: curWindow,
			layer:         curLayer,
			dialogText:    curDialogText,
		}
		res := e.registerPendingConfirm(cmd, *floor, "", nil, curFocus, false, false, false, 0, 0)
		return &res
	}

	if verdict.Tier == protocol.TierConfirmRequired || verdict.Tier == protocol.TierReviewPause {
		if (proposalFocus.dialogText != "" || curDialogText != "") &&
			!dialogTextMatches(proposalFocus.dialogText, curDialogText) {
			reason := fmt.Sprintf("focus_changed: dialog %q -> %q", proposalFocus.dialogText, curDialogText)
			e.recordAudit("action_focus_changed", reason, map[string]any{
				"action_id":       cmd.ID,
				"kind":            string(cmd.Kind),
				"proposal_dialog": proposalFocus.dialogText,
				"current_dialog":  curDialogText,
			})
			return &Result{
				Status:   "screen_changed",
				OK:       false,
				ActionID: cmd.ID,
				Verdict:  &verdict,
				Error:    "screen_changed: " + reason,
			}
		}
		if proposalFocus.focusedWindow != "" && !strings.EqualFold(proposalFocus.focusedWindow, curWindow) {
			isDialogProposal := proposalFocus.dialogText != "" ||
				strings.EqualFold(proposalFocus.layer, "dialog") ||
				strings.EqualFold(proposalFocus.layer, "sheet")
			if curWindow != "" || isDialogProposal {
				reason := fmt.Sprintf("focus_changed: window %q -> %q", proposalFocus.focusedWindow, curWindow)
				e.recordAudit("action_focus_changed", reason, map[string]any{
					"action_id":       cmd.ID,
					"kind":            string(cmd.Kind),
					"proposal_window": proposalFocus.focusedWindow,
					"current_window":  curWindow,
				})
				return &Result{
					Status:   "screen_changed",
					OK:       false,
					ActionID: cmd.ID,
					Verdict:  &verdict,
					Error:    "screen_changed: " + reason,
				}
			}
		}
	}
	return nil
}

func (e *Executor) commitAction(
	ctx context.Context,
	cmd protocol.ActionCommand,
	verdict protocol.SafetyVerdict,
	initialDHash string,
	proposalPatch *rgbPatch,
	proposalFocus focusIdentity,
	hostVerified bool,
	isPointer bool,
	x, y int,
	dedupeKey string,
	actionSig string,
) Result {
	defer e.hideGhostCursor()

	if e.bridge == nil || !e.bridge.IsConnected() {
		return Result{
			Status:   "error",
			OK:       false,
			ActionID: cmd.ID,
			Verdict:  &verdict,
			Error:    "host disconnected before commit",
		}
	}

	// Re-check barge-in HoldMutations after safety.Evaluate / AwaitReviewPause.
	if _, cancelled := e.waitMutationHoldBeforeCommit(ctx, cmd, verdict); cancelled != nil {
		return *cancelled
	}

	// Commit-time / post-review-pause crop dHash freshness check (fail-closed).
	// On TierSafe when the host enforces verify_crop_phash atomically during
	// SendAction, skip the redundant second Go-side CaptureFreshCropDHash round-trip.
	// Confirm-required pointer actions ALWAYS enforce dHash + proposalPatch RGB
	// anti-stale checks even when general SafetyProbe checks are disabled.
	safetyChecksEnabled := e.safety != nil && e.safety.ChecksEnabled()
	if isPointer && (safetyChecksEnabled || verdict.Tier == protocol.TierConfirmRequired || proposalPatch != nil) {
		bridgeVerifiesAtCommit := false
		if cv, ok := e.bridge.(CommitCropVerifier); ok && cv.SupportsCommitCropVerify() {
			bridgeVerifiesAtCommit = true
		}
		if verdict.Tier == protocol.TierSafe && bridgeVerifiesAtCommit && initialDHash != "" {
			cmd.VerifyCropPHash = initialDHash
		} else {
			freshDHash, err := e.bridge.CaptureFreshCropDHash(ctx, x, y)
			if err != nil {
				if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
					e.recordAudit("action_cancelled", err.Error(), map[string]any{
						"action_id": cmd.ID,
						"kind":      string(cmd.Kind),
						"error":     err.Error(),
					})
					return Result{
						Status:   "cancelled",
						OK:       false,
						ActionID: cmd.ID,
						Verdict:  &verdict,
						Error:    err.Error(),
					}
				}
				e.recordAudit("action_screen_unverified", err.Error(), map[string]any{
					"action_id": cmd.ID,
					"kind":      string(cmd.Kind),
					"error":     err.Error(),
				})
				return Result{
					Status:   "screen_unverified",
					OK:       false,
					ActionID: cmd.ID,
					Verdict:  &verdict,
					Error:    fmt.Sprintf("screen_unverified: %v", err),
				}
			}
			freshDHash = strings.TrimSpace(freshDHash)
			if freshDHash == "" {
				if hostVerified {
					// Host supported crop verification initially; empty result at commit fails closed.
					e.recordAudit("action_screen_unverified", "empty target crop dHash at commit", map[string]any{
						"action_id": cmd.ID,
						"kind":      string(cmd.Kind),
					})
					return Result{
						Status:   "screen_unverified",
						OK:       false,
						ActionID: cmd.ID,
						Verdict:  &verdict,
						Error:    "screen_unverified: empty target crop dHash at commit",
					}
				}
				if initialDHash != "" {
					// Fallback to freshest DecodedFrame when bridge returns ("", nil) (e.g. mock bridge).
					freshDHash, err = e.localFrameCropDHash(x, y)
					if err != nil || freshDHash == "" {
						errMsg := "unable to verify target crop before commit"
						if err != nil {
							errMsg = err.Error()
						}
						e.recordAudit("action_screen_unverified", errMsg, map[string]any{
							"action_id": cmd.ID,
							"kind":      string(cmd.Kind),
							"error":     errMsg,
						})
						return Result{
							Status:   "screen_unverified",
							OK:       false,
							ActionID: cmd.ID,
							Verdict:  &verdict,
							Error:    "screen_unverified: " + errMsg,
						}
					}
				}
			}
			if initialDHash != "" && freshDHash != "" {
				dist := vision.HammingDistance(initialDHash, freshDHash)
				if dist > e.maxDHashDistance {
					e.recordAudit(
						"action_screen_changed",
						fmt.Sprintf("crop dHash distance %d > %d", dist, e.maxDHashDistance),
						map[string]any{
							"action_id":     cmd.ID,
							"kind":          string(cmd.Kind),
							"initial_dhash": initialDHash,
							"fresh_dhash":   freshDHash,
							"distance":      dist,
						},
					)
					return Result{
						Status:   "screen_changed",
						OK:       false,
						ActionID: cmd.ID,
						Verdict:  &verdict,
						Error:    fmt.Sprintf("screen_changed: crop dHash distance %d > %d", dist, e.maxDHashDistance),
					}
				}
				cmd.VerifyCropPHash = initialDHash
			}
		}

		// Secondary per-pixel RGB anti-stale check for confirm_required pointer
		// commits: catches subtle single-word/price edits inside uniform buttons
		// that may not shift the coarse 64-bit dHash beyond maxDHashDistance.
		// Requires a fresh/newer frame and fails closed on missing/undecodable frames.
		if proposalPatch != nil {
			fresh := e.frameSnapshot()
			if proposalPatch.frameID > 0 && fresh.FrameID <= proposalPatch.frameID && e.bridge != nil &&
				e.bridge.IsConnected() {
				reqCtx, reqCancel := context.WithTimeout(ctx, 250*time.Millisecond)
				_ = e.bridge.RequestFrame(reqCtx)
				reqCancel()
				deadline := time.Now().Add(200 * time.Millisecond)
			pollFreshFrame:
				for time.Now().Before(deadline) {
					fresh = e.frameSnapshot()
					if fresh.FrameID > proposalPatch.frameID {
						break
					}
					select {
					case <-ctx.Done():
						break pollFreshFrame
					case <-time.After(15 * time.Millisecond):
					}
				}
			}
			if proposalPatch.frameID > 0 && fresh.FrameID <= proposalPatch.frameID {
				errMsg := fmt.Sprintf(
					"stale frame at confirm commit (frame_id=%d <= proposal_frame_id=%d)",
					fresh.FrameID,
					proposalPatch.frameID,
				)
				e.recordAudit("action_screen_unverified", errMsg, map[string]any{
					"action_id":         cmd.ID,
					"kind":              string(cmd.Kind),
					"frame_id":          fresh.FrameID,
					"proposal_frame_id": proposalPatch.frameID,
				})
				return Result{
					Status:   "screen_unverified",
					OK:       false,
					ActionID: cmd.ID,
					Verdict:  &verdict,
					Error:    "screen_unverified: " + errMsg,
				}
			}
			freshDecoded := fresh.Decoded
			if freshDecoded == nil && len(fresh.JPEG) > 0 {
				freshDecoded = vision.NewDecodedFrame(fresh.JPEG)
			}
			if freshDecoded == nil {
				errMsg := "missing fresh frame for confirm target crop verification"
				e.recordAudit("action_screen_unverified", errMsg, map[string]any{
					"action_id": cmd.ID,
					"kind":      string(cmd.Kind),
				})
				return Result{
					Status:   "screen_unverified",
					OK:       false,
					ActionID: cmd.ID,
					Verdict:  &verdict,
					Error:    "screen_unverified: " + errMsg,
				}
			}
			freshImg, imgErr := freshDecoded.Image()
			if imgErr != nil || freshImg == nil || freshImg.Bounds().Empty() {
				errMsg := "unable to decode fresh frame for confirm target crop verification"
				if imgErr != nil {
					errMsg = imgErr.Error()
				}
				e.recordAudit("action_screen_unverified", errMsg, map[string]any{
					"action_id": cmd.ID,
					"kind":      string(cmd.Kind),
					"error":     errMsg,
				})
				return Result{
					Status:   "screen_unverified",
					OK:       false,
					ActionID: cmd.ID,
					Verdict:  &verdict,
					Error:    "screen_unverified: " + errMsg,
				}
			}
			freshRect, _, _ := targetPreviewRect(freshImg.Bounds(), x, y, targetPreviewWidth, targetPreviewHeight)
			if freshRect.Empty() {
				errMsg := "empty target crop rect on fresh frame"
				e.recordAudit("action_screen_unverified", errMsg, map[string]any{
					"action_id": cmd.ID,
					"kind":      string(cmd.Kind),
				})
				return Result{
					Status:   "screen_unverified",
					OK:       false,
					ActionID: cmd.ID,
					Verdict:  &verdict,
					Error:    "screen_unverified: " + errMsg,
				}
			}
			freshPatch := extractRGBPatch(freshImg, freshRect)
			if matches, diffPx, limit := rgbPatchMatches(proposalPatch, freshPatch); !matches {
				e.recordAudit(
					"action_screen_changed",
					fmt.Sprintf("target crop pixel diff %d > %d", diffPx, limit),
					map[string]any{
						"action_id":      cmd.ID,
						"kind":           string(cmd.Kind),
						"changed_pixels": diffPx,
						"pixel_limit":    limit,
					},
				)
				return Result{
					Status:   "screen_changed",
					OK:       false,
					ActionID: cmd.ID,
					Verdict:  &verdict,
					Error:    fmt.Sprintf("screen_changed: target crop changed (%d > %d pixels)", diffPx, limit),
				}
			}
		}
	}
	if isKeyboardCommitAction(cmd.Kind) {
		if blocked := e.verifyKeyboardCommit(ctx, cmd, verdict, proposalFocus); blocked != nil {
			return *blocked
		}
	}

	// Capture pre-action visual fingerprint (146ns FrameDiffHash + JPEG byte length
	// + <50us 120x120 ROI exact pixel hash for click actions) before commit so
	// mutating actions return accurate visual_change feedback to the model.
	var (
		preFrameID     int64
		preDiffHash    uint64
		hasPreDiffHash bool
		preBytes       int
		preROIHash     uint64
		hasPreROIHash  bool
		preCropDHash   string
	)
	useROIExactHash := isPointerClickAction(cmd.Kind) && isPointer
	if isPointer && initialDHash != "" {
		preCropDHash = initialDHash
	}
	if isVisualMutatingAction(cmd.Kind) {
		preFrame := e.frameSnapshot()
		preFrameID = preFrame.FrameID
		preBytes = len(preFrame.JPEG)
		preDecoded := preFrame.Decoded
		if preDecoded == nil && preBytes > 0 {
			preDecoded = vision.NewDecodedFrame(preFrame.JPEG)
		}
		if preDecoded != nil {
			if dh, err := preDecoded.FrameDiffHash(); err == nil {
				preDiffHash = dh
				hasPreDiffHash = true
			}
			if isPointer && preCropDHash == "" {
				if cdh, err := preDecoded.CropDHash(x, y, defaultCropSize); err == nil {
					preCropDHash = strings.TrimSpace(cdh)
				}
			}
			if useROIExactHash {
				if img, err := preDecoded.Image(); err == nil && img != nil {
					preROIHash, hasPreROIHash = roiExactPixelHash(img, x, y, roiPixelHashSize)
				}
			}
		}
	}

	if isPointer && !safetyChecksEnabled {
		e.setGhostCursorWithAction(x, y, true, string(cmd.Kind), ghostCursorActionKind(cmd.Kind))
	}
	// Final barge-in hold check right before SendAction; re-verify keyboard state
	// if a hold blocked (bounded so a hold starting during a dialog refresh isn't missed).
	for i := 0; i < 4; i++ {
		waited, cancelled := e.waitMutationHoldBeforeCommit(ctx, cmd, verdict)
		if cancelled != nil {
			return *cancelled
		}
		if !waited || !isKeyboardCommitAction(cmd.Kind) {
			break
		}
		if blocked := e.verifyKeyboardCommit(ctx, cmd, verdict, proposalFocus); blocked != nil {
			return *blocked
		}
	}

	if cmd.DeadlineMs <= 0 {
		deadline := e.actionDeadline
		if cmd.Kind == protocol.ActionCaptureClip && deadline < 15*time.Second {
			deadline = 15 * time.Second
		}
		if cmd.Kind == protocol.ActionWaitForChange {
			waitMs := 6000.0
			if ms, ok := asFloat(cmd.Args["timeout_ms"]); ok && ms > 0 {
				if ms > 10000 {
					ms = 10000
				}
				waitMs = ms
			}
			want := time.Duration(waitMs)*time.Millisecond + 3*time.Second
			if deadline < want {
				deadline = want
			}
		}
		if cmd.Kind == protocol.ActionRunShell {
			timeoutS := 30.0
			if s, ok := asFloat(cmd.Args["timeout_s"]); ok && s > 0 {
				if s > protocol.MaxRunShellTimeoutS {
					s = protocol.MaxRunShellTimeoutS
				}
				timeoutS = s
			}
			want := time.Duration(timeoutS)*time.Second + protocol.RunShellAckGraceS*time.Second
			if deadline < want {
				deadline = want
			}
		}
		if cmd.Kind == protocol.ActionViewFile && deadline < 35*time.Second {
			deadline = 35 * time.Second
		}
		cmd.DeadlineMs = e.clock().Add(deadline).UnixMilli()
		if cmd.TTLMs <= 0 {
			cmd.TTLMs = deadline.Milliseconds()
		}
	}

	isVisualHostAction := isHostMotionAction(cmd.Kind)
	if isVisualHostAction && e.onVisualAction != nil {
		e.onVisualAction(true)
		defer e.onVisualAction(false)
	}
	ack, err := e.bridge.SendAction(ctx, cmd)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
			e.recordAudit("action_cancelled", err.Error(), map[string]any{
				"action_id": cmd.ID,
				"kind":      string(cmd.Kind),
				"args":      RedactArgs(cmd.Kind, cmd.Args),
				"error":     err.Error(),
			})
			return Result{
				Status:   "cancelled",
				OK:       false,
				ActionID: cmd.ID,
				Verdict:  &verdict,
				Error:    err.Error(),
			}
		}
		e.recordAudit("action_failed", err.Error(), map[string]any{
			"action_id": cmd.ID,
			"kind":      string(cmd.Kind),
			"args":      RedactArgs(cmd.Kind, cmd.Args),
			"error":     err.Error(),
		})
		return Result{
			Status:   "error",
			OK:       false,
			ActionID: cmd.ID,
			Verdict:  &verdict,
			Error:    err.Error(),
		}
	}
	if !ack.OK {
		errMsg := ack.Error
		if errMsg == "" {
			errMsg = "host rejected action"
		}
		if strings.Contains(strings.ToLower(errMsg), "yielded to user input") && e.IsUserTakeoverHoldActive() {
			if _, holdErr := e.waitMutationHold(ctx); holdErr != nil {
				if errors.Is(holdErr, ErrUserManualEdit) {
					e.recordAudit("action_screen_changed", holdErr.Error(), map[string]any{
						"action_id": cmd.ID,
						"kind":      string(cmd.Kind),
						"args":      RedactArgs(cmd.Kind, cmd.Args),
						"error":     holdErr.Error(),
					})
					return userManualEditResult(cmd.ID, &verdict, &ack)
				}
				return Result{
					Status:   "cancelled",
					OK:       false,
					ActionID: cmd.ID,
					Verdict:  &verdict,
					Ack:      &ack,
					Error:    holdErr.Error(),
				}
			}
		}
		status := "error"
		if errors.Is(ctx.Err(), context.Canceled) {
			status = "cancelled"
		} else if strings.Contains(strings.ToLower(errMsg), "screen_changed") || strings.Contains(strings.ToLower(errMsg), "dhash") {
			status = "screen_changed"
		}
		e.recordAudit("action_host_error", errMsg, map[string]any{
			"action_id": cmd.ID,
			"kind":      string(cmd.Kind),
			"args":      RedactArgs(cmd.Kind, cmd.Args),
			"error":     errMsg,
		})
		return Result{
			Status:   status,
			OK:       false,
			ActionID: cmd.ID,
			Verdict:  &verdict,
			Ack:      &ack,
			Error:    errMsg,
		}
	}

	// Mark committed: advance GUI frame watermark (never let non-visual shell/file
	// probes advance the GUI watermark and cause stale_frame rejects on clicks).
	e.mu.Lock()
	if cmd.Kind != protocol.ActionRunShell && cmd.Kind != protocol.ActionViewFile &&
		cmd.FrameID > e.lastCommittedFrameID {
		e.lastCommittedFrameID = cmd.FrameID
	}
	e.dedupeCache[dedupeKey] = e.clock().Add(e.dedupeWindow)
	e.mu.Unlock()

	e.recordAudit("action_committed", fmt.Sprintf("executed %s", cmd.Kind), map[string]any{
		"action_id":  cmd.ID,
		"kind":       string(cmd.Kind),
		"frame_id":   cmd.FrameID,
		"args":       RedactArgs(cmd.Kind, cmd.Args),
		"tier":       string(verdict.Tier),
		"source":     string(verdict.Source),
		"latency_ms": ack.LatencyMs,
	})

	// Force visual verification whenever the host reports an uncertain AXPress
	// outcome, even if the caller requested SkipVisualVerify.
	forceVisualVerify := strings.EqualFold(strings.TrimSpace(ack.AXPressStatus), "uncertain")
	skipVisualVerify := cmd.SkipVisualVerify && !forceVisualVerify

	// Consume host inline crop pre_phash / post_phash (e.g. macOS ScreenCaptureEngine
	// sampled after cursor move, before mouse-down) before firing any redundant
	// RequestFrame round-trip. Prefer a valid host-reported pre_phash over
	// preCropDHash so cursor arrival in the crop does not fake visual_change=true.
	baselineCropDHash := preCropDHash
	if hostPre := strings.TrimSpace(ack.PrePHash); isValidHexHash16(hostPre) {
		baselineCropDHash = hostPre
	}
	postCropDHash := strings.TrimSpace(ack.PostPHash)
	hasInlineCropSample := false
	inlineCropChanged := false
	if isPointer && baselineCropDHash != "" && postCropDHash != "" && len(postCropDHash) == len(baselineCropDHash) {
		if dist := vision.HammingDistance(baselineCropDHash, postCropDHash); dist >= 0 {
			hasInlineCropSample = true
			if dist > 0 {
				inlineCropChanged = true
			}
		}
	}

	// Wake immediate post-action frame push unless host already pushed one or
	// returned an inline crop post_phash that satisfies verification.
	// Always fire OnCommitted so session recorders keep accurate step counts;
	// fire OnVisualCommitted per-commit for visual/shell actions without shared state.
	if e.onCommitted != nil {
		e.onCommitted()
	}
	if isVisualHostAction && e.onVisualCommitted != nil {
		e.onVisualCommitted()
	}
	needRequestFrame := isVisualHostAction && !skipVisualVerify && !inlineCropChanged && e.bridge != nil && e.bridge.IsConnected() &&
		ack.PostBytes == 0 && ack.PostDiffHash == 0 && (!hasInlineCropSample || forceVisualVerify || cmd.Kind == protocol.ActionHover)
	if needRequestFrame {
		go func() {
			reqCtx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
			defer cancel()
			_ = e.bridge.RequestFrame(reqCtx)
		}()
	}

	var (
		visualChange *bool
		hint         string
	)
	if isVisualMutatingAction(cmd.Kind) && (hasPreDiffHash || hasInlineCropSample) {
		var (
			postDiffHash    uint64
			hasPostDiffHash bool
			postBytes       int
			postROIHash     uint64
			hasPostROIHash  bool
		)
		lastSeenFrameID := preFrameID
		if ack.PostDiffHash != 0 {
			postDiffHash = ack.PostDiffHash
			hasPostDiffHash = true
		}
		if ack.PostBytes > 0 {
			postBytes = ack.PostBytes
		}
		// Reuse a post-action frame already delivered to FrameSnapshot if ack omitted
		// post_diff_hash / post_bytes, or to compute the 120x120 ROI exact pixel hash
		// for pointer clicks (skip if inline crop hash already proved visual change).
		if !inlineCropChanged && (!hasPostDiffHash || postBytes == 0 || (useROIExactHash && hasPreROIHash)) {
			postFrame := e.frameSnapshot()
			if postFrame.FrameID > preFrameID && len(postFrame.JPEG) > 0 {
				lastSeenFrameID = postFrame.FrameID
				if postBytes == 0 {
					postBytes = len(postFrame.JPEG)
				}
				postDecoded := postFrame.Decoded
				if postDecoded == nil {
					postDecoded = vision.NewDecodedFrame(postFrame.JPEG)
				}
				if !hasPostDiffHash {
					if dh, err := postDecoded.FrameDiffHash(); err == nil {
						postDiffHash = dh
						hasPostDiffHash = true
					}
				}
				if useROIExactHash && hasPreROIHash {
					if img, err := postDecoded.Image(); err == nil && img != nil {
						postROIHash, hasPostROIHash = roiExactPixelHash(img, x, y, roiPixelHashSize)
					}
				}
			}
		}
		// Non-pointer actions without coordinates carry the 16-char hex full-frame
		// FrameDiffHash in ack.PostPHash.
		_, hasArgX := cmd.Args["x"]
		_, hasArgY := cmd.Args["y"]
		if !hasPostDiffHash && !isPointer && (!hasArgX || !hasArgY) {
			if len(postCropDHash) == 16 {
				if parsed, err := strconv.ParseUint(postCropDHash, 16, 64); err == nil {
					postDiffHash = parsed
					hasPostDiffHash = true
				}
			}
		}

		evalVisualChange := func(hasDH bool, dh uint64, bytesLen int, hasROI bool, roi uint64) bool {
			if inlineCropChanged {
				return true
			}
			if useROIExactHash && hasPreROIHash && hasROI {
				if roi != preROIHash {
					return true
				}
				// Target 120x120 ROI did not change: allow whole-frame change fallback
				// (Hamming >= roiGlobalFallbackMinHamming) so clicks whose visual effect
				// renders elsewhere on screen (e.g. a video canvas) count as changed.
				return hasDH && bits.OnesCount64(preDiffHash^dh) >= roiGlobalFallbackMinHamming
			}
			return (hasDH && bits.OnesCount64(preDiffHash^dh) > 0) ||
				(bytesLen > 0 && preBytes > 0 && bytesLen != preBytes)
		}

		evalFrameSnapshot := func(f FrameInfo) bool {
			if len(f.JPEG) == 0 {
				return false
			}
			retryBytes := len(f.JPEG)
			retryDecoded := f.Decoded
			if retryDecoded == nil {
				retryDecoded = vision.NewDecodedFrame(f.JPEG)
			}
			var retryDiffHash uint64
			var hasRetryDiffHash bool
			if dh, err := retryDecoded.FrameDiffHash(); err == nil {
				retryDiffHash = dh
				hasRetryDiffHash = true
			}
			var retryROIHash uint64
			var hasRetryROIHash bool
			if useROIExactHash && hasPreROIHash {
				if img, err := retryDecoded.Image(); err == nil && img != nil {
					retryROIHash, hasRetryROIHash = roiExactPixelHash(img, x, y, roiPixelHashSize)
				}
			}
			return evalVisualChange(hasRetryDiffHash, retryDiffHash, retryBytes, hasRetryROIHash, retryROIHash)
		}

		if hasInlineCropSample || hasPostDiffHash || (postBytes > 0 && preBytes > 0) ||
			(hasPreROIHash && hasPostROIHash) ||
			forceVisualVerify {
			changed := inlineCropChanged
			if !changed && (hasPostDiffHash || (postBytes > 0 && preBytes > 0) || (hasPreROIHash && hasPostROIHash)) {
				changed = evalVisualChange(hasPostDiffHash, postDiffHash, postBytes, hasPostROIHash, postROIHash)
			}
			// Active bounded post-action poll (~280ms max across 2 polls): when the
			// first post-action sample looks unchanged (or AXPress was uncertain),
			// request fresh frames, wait for a newer FrameID, compare ROI/dHash, and
			// exit immediately on visual change. Hosts that synchronously push the
			// final post-action frame before action_ack set
			// SkipPostActionRetry. Successful type_text suppresses noVisualChangeHint.
			if !changed && !skipVisualVerify && !cmd.SkipPostActionRetry &&
				(cmd.Kind != protocol.ActionTypeText || !ack.OK) &&
				e.postActionRetryDelay > 0 {
			postActionPollLoop:
				for attempt := 0; attempt < postActionVerifyMaxPolls && !changed; attempt++ {
					if ctx.Err() != nil {
						break
					}
					pollBudget := e.postActionRetryDelay
					pollStart := time.Now()
					pollDeadline := pollStart.Add(pollBudget)
					step := postActionPollInterval
					if half := pollBudget / 2; half > 0 && half < step {
						step = half
					}
					if step < time.Millisecond {
						step = time.Millisecond
					}
					// If needRequestFrame already issued an async RequestFrame on attempt 0,
					// wait for its result before sending another request on attempt 1.
					reqSent := attempt == 0 && needRequestFrame
					preReqWait := 50 * time.Millisecond
					if half := pollBudget / 2; half < preReqWait {
						preReqWait = half
					}
					reqAt := pollStart.Add(preReqWait)
					gotNewFrame := false

					for {
						retryFrame := e.frameSnapshot()
						if retryFrame.FrameID > lastSeenFrameID {
							lastSeenFrameID = retryFrame.FrameID
							gotNewFrame = true
							if evalFrameSnapshot(retryFrame) {
								changed = true
								break postActionPollLoop
							}
							if attempt == postActionVerifyMaxPolls-1 && reqSent {
								break postActionPollLoop
							}
						}
						if !reqSent && !time.Now().Before(reqAt) {
							reqSent = true
							if e.bridge != nil && e.bridge.IsConnected() {
								reqTimeout := time.Until(pollDeadline)
								if reqTimeout <= 0 {
									reqTimeout = 50 * time.Millisecond
								}
								if reqTimeout > 200*time.Millisecond {
									reqTimeout = 200 * time.Millisecond
								}
								reqCtx, cancel := context.WithTimeout(ctx, reqTimeout)
								_ = e.bridge.RequestFrame(reqCtx)
								cancel()
								continue
							}
						}
						rem := time.Until(pollDeadline)
						if rem <= 0 {
							if !gotNewFrame && evalFrameSnapshot(e.frameSnapshot()) {
								changed = true
							}
							break
						}
						wait := step
						if !reqSent {
							if untilReq := time.Until(reqAt); untilReq > 0 && untilReq < wait {
								wait = untilReq
							}
						}
						if rem < wait {
							wait = rem
						}
						timer := time.NewTimer(wait)
						select {
						case <-timer.C:
						case <-ctx.Done():
							timer.Stop()
							break postActionPollLoop
						}
					}
				}
			}
			visualChange = &changed
			if !changed && cmd.Kind != protocol.ActionTypeText {
				hint = noVisualChangeHint
			}
		}
	}

	if isVisualMutatingAction(cmd.Kind) {
		e.mu.Lock()
		if visualChange != nil && !*visualChange && actionSig != "" &&
			(cmd.Kind != protocol.ActionTypeText || !ack.OK) {
			e.lastNoEffectSig = actionSig
		} else {
			e.lastNoEffectSig = ""
		}
		e.mu.Unlock()
	}

	return Result{
		Status:         "ok",
		OK:             true,
		ActionID:       cmd.ID,
		VisualChange:   visualChange,
		AXStateChanged: ack.AXStateChanged,
		Hint:           hint,
		Verdict:        &verdict,
		Ack:            &ack,
	}
}

func isSecureTextFieldRole(role string) bool {
	low := strings.ToLower(role)
	return strings.Contains(low, "axsecuretextfield") || strings.Contains(low, "securetextfield")
}

func isValidHexHash16(s string) bool {
	if len(s) != 16 {
		return false
	}
	_, err := strconv.ParseUint(s, 16, 64)
	return err == nil
}

// resolvePointerTarget resolves the UI element role and label at (x, y) before
// safety evaluation so pointer checks never inherit the previous click's stale
// TargetLabel. Preserves focused AXSecureTextField blocking.
func (e *Executor) resolvePointerTarget(ctx context.Context, x, y int, frame FrameInfo) (string, string) {
	focusedSecure := isSecureTextFieldRole(frame.AXRole)

	var role, label string
	var resolved bool

	if e.bridge != nil && e.bridge.IsConnected() {
		if insp, ok := e.bridge.(ElementInspector); ok {
			inspCtx, cancel := context.WithTimeout(ctx, defaultElementInspectTimeout)
			r, l, found := insp.InspectElementAt(inspCtx, x, y)
			cancel()
			if found {
				role = strings.TrimSpace(r)
				label = strings.TrimSpace(l)
				resolved = true
			}
		}
	}

	if !resolved {
		if e.desktop != nil {
			if ctrl, ok := e.desktop.ControlAt(x, y); ok {
				role = strings.TrimSpace(ctrl.Role)
				label = strings.TrimSpace(ctrl.Label)
			}
		} else if loc, ok := e.bridge.(ControlLocator); ok {
			if ctrl, ok := loc.ControlAt(x, y); ok {
				role = strings.TrimSpace(ctrl.Role)
				label = strings.TrimSpace(ctrl.Label)
			}
		}
	}

	if focusedSecure && !isSecureTextFieldRole(role) {
		role = frame.AXRole
	}
	return role, label
}

func (e *Executor) localFrameCropDHash(x, y int) (string, error) {
	fresh := e.frameSnapshot()
	if fresh.Decoded != nil {
		return fresh.Decoded.CropDHash(x, y, defaultCropSize)
	}
	if len(fresh.JPEG) > 0 {
		return vision.CropDHash(fresh.JPEG, x, y, defaultCropSize)
	}
	return "", nil
}

// CancelPolicy controls whether Executor.Cancel drops or preserves pending
// physical user confirmations (confirm_required gates).
type CancelPolicy int

const (
	// DropPendingConfirms clears pending confirm_required gates and emits
	// OutcomeCancelled for each dropped gate.
	DropPendingConfirms CancelPolicy = iota
	// PreservePendingConfirms keeps pending confirm_required gates alive so
	// spoken interruptions or user yields cannot dismiss physical confirmations.
	PreservePendingConfirms
)

func policyForReason(reason string) CancelPolicy {
	switch reason {
	case "interrupted", "voice_stop", "user_yielded", "ambient_ignored":
		return PreservePendingConfirms
	default:
		return DropPendingConfirms
	}
}

// CancelAll cancels active review pauses and in-flight actions using the
// default policy for reason: spoken interruptions ("interrupted" / "voice_stop"
// / "ambient_ignored") and "user_yielded" preserve pending confirm_required
// gates; explicit stops drop everything.
func (e *Executor) CancelAll(reason string) int {
	return e.Cancel(reason, policyForReason(reason))
}

// Cancel cancels active review pauses and in-flight actions, honoring policy
// explicitly to either preserve or drop pending physical user confirmations.
func (e *Executor) Cancel(reason string, policy CancelPolicy) int {
	if reason == "" {
		reason = "stop"
	}
	cancelled := e.controller.CancelAll(reason)

	e.mu.Lock()
	e.lastNoEffectSig = ""
	cancels := make([]context.CancelFunc, 0, len(e.activeCancels))
	for _, fn := range e.activeCancels {
		cancels = append(cancels, fn)
	}
	callouts := make([]string, 0, len(e.activeCallouts))
	for id := range e.activeCallouts {
		callouts = append(callouts, id)
	}
	clear(e.activeCallouts)

	var droppedConfirms []string
	if policy != PreservePendingConfirms {
		for id, pc := range e.pendingConfirms {
			if pc.timer != nil {
				pc.timer.Stop()
			}
			droppedConfirms = append(droppedConfirms, id)
		}
		clear(e.pendingConfirms)
		cancelled += len(droppedConfirms)
	}
	e.mu.Unlock()

	for _, fn := range cancels {
		fn()
	}
	for _, cid := range callouts {
		e.removeReviewCallout(cid)
	}
	for _, id := range droppedConfirms {
		e.emitSafetyResolved(id, safety.OutcomeCancelled)
	}
	e.hideGhostCursor()

	if e.bridge != nil && e.bridge.IsConnected() {
		cancelCtx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel()
		_ = e.bridge.CancelAction(cancelCtx, "")
	}
	return cancelled
}

var (
	argPrivateKeyBlockRe = regexp.MustCompile(
		`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?-----END [A-Z0-9 ]*PRIVATE KEY-----`,
	)
	argPrivateKeyHeaderRe = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----[^\r\n]*`)
	argURLUserinfoRe      = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://)([^/\s@:]+):([^/\s]+)@`)
	argTokenPatterns      = []*regexp.Regexp{
		regexp.MustCompile(`(?i)\bBearer\s+[A-Za-z0-9._~+/=-]{8,}`),
		regexp.MustCompile(`(?i)\bBasic\s+[A-Za-z0-9+/=]{8,}`),
		regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{20,}\b`),
		regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{16,}\b`),
		regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9]{20,}\b`),
		regexp.MustCompile(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`),
		regexp.MustCompile(`\bxox[baprs]-[0-9A-Za-z-]{10,}\b`),
		regexp.MustCompile(`\bglpat-[0-9A-Za-z_-]{16,}\b`),
	}
	argKVSecretRe = regexp.MustCompile(
		`(?i)((?:^|[\s?&;,{"'])(?:[A-Za-z0-9_-]*?(?:api[_-]?key|apikey|access[_-]?token|auth[_-]?token|refresh[_-]?token|id[_-]?token|client[_-]?secret|private[_-]?key|secret[_-]?key|secret|password|passwd|token))\s*[:=]\s*["']?)[^\s"'&,;}{]+`,
	)
	argURLKeyParamRe = regexp.MustCompile(`(?i)([?&]key=)[^\s"'&,;}{]+`)
	argFlagSecretRe  = regexp.MustCompile(
		`(?i)((?:^|\s)--(?:api[_-]?key|apikey|access[_-]?token|auth[_-]?token|token|secret|password|passwd)\s+["']?)[^\s"']+`,
	)
	argCurlUserSecretRe = regexp.MustCompile(`(?i)((?:^|\s)(?:-u|--user)\s+["']?[^:\s"']+:)[^\s"']+`)
)

func isSensitiveArgKey(k string) bool {
	low := strings.ToLower(strings.TrimSpace(k))
	for _, needle := range []string{"password", "passwd", "secret", "api_key", "apikey", "access_token", "auth_token", "refresh_token", "private_key", "authorization", "token"} {
		if strings.Contains(low, needle) {
			return true
		}
	}
	return false
}

func scrubArgString(s string) string {
	if s == "" {
		return ""
	}
	out := argPrivateKeyBlockRe.ReplaceAllString(s, "[REDACTED]")
	out = argPrivateKeyHeaderRe.ReplaceAllString(out, "[REDACTED]")
	out = safety.ScrubLuhnPaymentCards(out)
	out = argURLUserinfoRe.ReplaceAllString(out, "${1}[REDACTED]@")
	for _, re := range argTokenPatterns {
		out = re.ReplaceAllString(out, "[REDACTED]")
	}
	out = argKVSecretRe.ReplaceAllString(out, "${1}[REDACTED]")
	out = argURLKeyParamRe.ReplaceAllString(out, "${1}[REDACTED]")
	out = argFlagSecretRe.ReplaceAllString(out, "${1}[REDACTED]")
	out = argCurlUserSecretRe.ReplaceAllString(out, "${1}[REDACTED]")
	return out
}

func redactArgValue(v any) any {
	switch x := v.(type) {
	case string:
		return scrubArgString(x)
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			if isSensitiveArgKey(k) {
				out[k] = "[REDACTED]"
				continue
			}
			out[k] = redactArgValue(val)
		}
		return out
	case map[string]string:
		out := make(map[string]string, len(x))
		for k, val := range x {
			if isSensitiveArgKey(k) {
				out[k] = "[REDACTED]"
				continue
			}
			out[k] = scrubArgString(val)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = redactArgValue(item)
		}
		return out
	case []string:
		out := make([]string, len(x))
		for i, item := range x {
			out[i] = scrubArgString(item)
		}
		return out
	default:
		return v
	}
}

// RedactArgs clones action args, replacing type_text.text with
// "<redacted N chars>" and scrubbing secrets and Luhn-valid payment card
// numbers from all other string values (including nested slices and maps).
func RedactArgs(kind protocol.ActionKind, args map[string]any) map[string]any {
	out := make(map[string]any, len(args))
	for k, v := range args {
		if kind == protocol.ActionTypeText && k == "text" {
			s := ""
			if str, ok := v.(string); ok {
				s = str
			} else if v != nil {
				s = fmt.Sprint(v)
			}
			out[k] = fmt.Sprintf("<redacted %d chars>", len([]rune(s)))
			continue
		}
		if isSensitiveArgKey(k) {
			out[k] = "[REDACTED]"
			continue
		}
		out[k] = redactArgValue(v)
	}
	return out
}

func (e *Executor) runLocalWait(ctx context.Context, cmd protocol.ActionCommand) Result {
	dur := 500 * time.Millisecond
	if ms, ok := asFloat(cmd.Args["duration_ms"]); ok && ms > 0 {
		dur = time.Duration(ms) * time.Millisecond
	} else if s, ok := asFloat(cmd.Args["seconds"]); ok && s > 0 {
		dur = time.Duration(s * float64(time.Second))
	}
	if dur > 10*time.Second {
		dur = 10 * time.Second
	}
	timer := time.NewTimer(dur)
	defer timer.Stop()
	select {
	case <-timer.C:
		return Result{Status: "ok", OK: true, ActionID: cmd.ID}
	case <-ctx.Done():
		return Result{Status: "cancelled", OK: false, ActionID: cmd.ID, Error: ctx.Err().Error()}
	}
}

func (e *Executor) reserveDedupe(key string) (bool, time.Time) {
	if key == "" {
		return true, time.Time{}
	}
	now := e.clock()
	e.mu.Lock()
	defer e.mu.Unlock()
	for k, exp := range e.dedupeCache {
		if !now.Before(exp) {
			delete(e.dedupeCache, k)
		}
	}
	if exp, ok := e.dedupeCache[key]; ok && now.Before(exp) {
		return false, time.Time{}
	}
	exp := now.Add(e.dedupeWindow)
	e.dedupeCache[key] = exp
	return true, exp
}

func (e *Executor) releaseDedupe(key string, expiry time.Time) {
	if key == "" {
		return
	}
	e.mu.Lock()
	if cur, ok := e.dedupeCache[key]; ok && cur.Equal(expiry) {
		delete(e.dedupeCache, key)
	}
	e.mu.Unlock()
}

func (e *Executor) registerActiveCancel(id string, cancel context.CancelFunc) {
	e.mu.Lock()
	e.activeCancels[id] = cancel
	e.mu.Unlock()
}

func (e *Executor) unregisterActiveCancel(id string) {
	e.mu.Lock()
	delete(e.activeCancels, id)
	e.mu.Unlock()
}

func (e *Executor) addReviewCallout(id string, x, y int, hasCoords bool, label string, ttlS float64) {
	if e.overlays == nil {
		return
	}
	cx, cy := 500, 140
	if hasCoords {
		cx = clampCoord(x)
		cy = clampCoord(y - 55)
		if cy < 40 {
			cy = clampCoord(y + 55)
		}
	}
	_, _ = e.overlays.AddAnnotation(protocol.Annotation{
		ID:      id,
		Kind:    protocol.AnnotationCallout,
		X:       cx,
		Y:       cy,
		Label:   label,
		Color:   "#f59e0b",
		BgColor: "rgba(15, 23, 42, 0.94)",
		TTLS:    ttlS,
	})
	e.mu.Lock()
	e.activeCallouts[id] = struct{}{}
	e.mu.Unlock()
	if e.onOverlayChanged != nil {
		e.onOverlayChanged()
	}
}

func (e *Executor) removeReviewCallout(id string) {
	e.mu.Lock()
	delete(e.activeCallouts, id)
	e.mu.Unlock()
	if e.overlays == nil {
		return
	}
	if e.overlays.RemoveAnnotation(id) && e.onOverlayChanged != nil {
		e.onOverlayChanged()
	}
}

func ghostCursorActionKind(kind protocol.ActionKind) string {
	switch kind {
	case protocol.ActionClick:
		return "click"
	case protocol.ActionDoubleClick, protocol.ActionTripleClick:
		return "double_click"
	case protocol.ActionRightClick:
		return "right_click"
	case protocol.ActionDrag:
		return "drag"
	default:
		return ""
	}
}

func (e *Executor) setGhostCursorWithAction(x, y int, visible bool, label, actionKind string) {
	if e.overlays == nil {
		return
	}
	e.overlays.SetCursorWithAction(x, y, visible, label, actionKind)
	if e.onOverlayChanged != nil {
		e.onOverlayChanged()
	}
}

func (e *Executor) hideGhostCursor() {
	if e.overlays == nil {
		return
	}
	if e.overlays.HideCursor() && e.onOverlayChanged != nil {
		e.onOverlayChanged()
	}
}

func (e *Executor) emitSafetyEvent(verdict protocol.SafetyVerdict, cmd *protocol.ActionCommand) {
	if e.onSafetyEvent != nil {
		cp := *cmd
		cp.Args = RedactArgs(cmd.Kind, cmd.Args)
		e.onSafetyEvent(verdict, &cp)
	}
}

func (e *Executor) emitSafetyResolved(actionID string, outcome safety.GateOutcome) {
	if e.onSafetyResolved != nil {
		e.onSafetyResolved(actionID, outcome)
	}
}

func (e *Executor) recordAudit(kind, summary string, detail map[string]any) {
	if e.store == nil {
		return
	}
	_ = e.store.RecordAuditAsync(kind, summary, detail)
}

func isKeyboardCommitAction(kind protocol.ActionKind) bool {
	switch kind {
	case protocol.ActionTypeText, protocol.ActionPressKey, protocol.ActionHotkey:
		return true
	default:
		return false
	}
}

func isPointerCommitAction(kind protocol.ActionKind) bool {
	switch kind {
	case protocol.ActionClick,
		protocol.ActionDoubleClick,
		protocol.ActionTripleClick,
		protocol.ActionRightClick,
		protocol.ActionDrag:
		return true
	default:
		return false
	}
}

func isPointerClickAction(kind protocol.ActionKind) bool {
	switch kind {
	case protocol.ActionClick, protocol.ActionDoubleClick, protocol.ActionTripleClick, protocol.ActionRightClick:
		return true
	default:
		return false
	}
}

func (e *Executor) runDryRunPreview(cmd protocol.ActionCommand, x, y int, hasCoords bool) Result {
	preview := formatDryRunPreview(cmd, x, y, hasCoords)
	if e.overlays != nil {
		e.overlays.ShowText(preview, "", "", 4.0)
		if hasCoords {
			_, _ = e.overlays.AddAnnotation(protocol.Annotation{
				ID:      "dryrun-" + cmd.ID,
				Kind:    protocol.AnnotationPointer,
				X:       clampCoord(x),
				Y:       clampCoord(y),
				Label:   preview,
				Color:   "#38bdf8",
				BgColor: "rgba(15, 23, 42, 0.94)",
				TTLS:    4.0,
			})
		}
		if e.onOverlayChanged != nil {
			e.onOverlayChanged()
		}
	}
	e.recordAudit("action_dry_run", preview, map[string]any{
		"action_id": cmd.ID,
		"kind":      string(cmd.Kind),
		"args":      RedactArgs(cmd.Kind, cmd.Args),
	})
	return Result{
		Status:   "dry_run",
		OK:       true,
		ActionID: cmd.ID,
		Hint:     preview,
	}
}

func formatDryRunPreview(cmd protocol.ActionCommand, x, y int, hasCoords bool) string {
	switch cmd.Kind {
	case protocol.ActionDrag:
		tx, _ := asFloat(cmd.Args["to_x"])
		ty, _ := asFloat(cmd.Args["to_y"])
		return fmt.Sprintf("Dry-run: would drag (%d, %d) -> (%d, %d)", x, y, int(math.Round(tx)), int(math.Round(ty)))
	case protocol.ActionClick,
		protocol.ActionDoubleClick,
		protocol.ActionTripleClick,
		protocol.ActionRightClick,
		protocol.ActionMove,
		protocol.ActionHover:
		return fmt.Sprintf("Dry-run: would %s at (%d, %d)", cmd.Kind, x, y)
	case protocol.ActionTypeText:
		n := len([]rune(stringArg(cmd.Args["text"])))
		return fmt.Sprintf("Dry-run: would type_text (%d chars)", n)
	case protocol.ActionPressKey:
		return fmt.Sprintf("Dry-run: would press_key %s", strings.TrimSpace(stringArg(cmd.Args["key"])))
	case protocol.ActionHotkey:
		keys := normalizeStringList(cmd.Args["keys"])
		return fmt.Sprintf("Dry-run: would hotkey %s", strings.Join(keys, "+"))
	case protocol.ActionOpenApp:
		app := strings.TrimSpace(stringArg(cmd.Args["app"]))
		if app == "" {
			app = strings.TrimSpace(stringArg(cmd.Args["name"]))
		}
		return fmt.Sprintf("Dry-run: would open_app %s", app)
	case protocol.ActionOpenURL:
		return fmt.Sprintf("Dry-run: would open_url %s", scrubArgString(strings.TrimSpace(stringArg(cmd.Args["url"]))))
	case protocol.ActionRunShell:
		return fmt.Sprintf("Dry-run: would run_shell (%d bytes)", len(stringArg(cmd.Args["command"])))
	case protocol.ActionViewFile:
		page := 1
		if p, ok := asFloat(cmd.Args["page"]); ok && p >= 1 {
			page = int(math.Round(p))
		}
		return fmt.Sprintf(
			"Dry-run: would view_file %s (page %d)",
			strings.TrimSpace(stringArg(cmd.Args["path"])),
			page,
		)
	default:
		if hasCoords {
			return fmt.Sprintf("Dry-run: would %s at (%d, %d)", cmd.Kind, x, y)
		}
		return fmt.Sprintf("Dry-run: would %s", cmd.Kind)
	}
}

// roiExactPixelHash computes a zero-allocation <50us FNV-1a 64-bit exact pixel
// hash over the clamped size x size ROI centered on normalized (normX, normY).
func roiExactPixelHash(img image.Image, normX, normY, size int) (uint64, bool) {
	if img == nil || size <= 0 {
		return 0, false
	}
	rect, _, _ := targetPreviewRect(img.Bounds(), normX, normY, size, size)
	if rect.Empty() {
		return 0, false
	}
	const (
		fnvOffset64 = 14695981039346656037
		fnvPrime64  = 1099511628211
	)
	h := uint64(fnvOffset64)
	h ^= uint64(rect.Dx())
	h *= fnvPrime64
	h ^= uint64(rect.Dy())
	h *= fnvPrime64

	switch src := img.(type) {
	case *image.YCbCr:
		minX, minY := src.Rect.Min.X, src.Rect.Min.Y
		yStride := src.YStride
		yPlane, cbPlane, crPlane := src.Y, src.Cb, src.Cr
		for y := rect.Min.Y; y < rect.Max.Y; y++ {
			yRow := yPlane[(y-minY)*yStride:]
			for x := rect.Min.X; x < rect.Max.X; x++ {
				ci := src.COffset(x, y)
				h ^= uint64(yRow[x-minX])
				h *= fnvPrime64
				h ^= uint64(cbPlane[ci])
				h *= fnvPrime64
				h ^= uint64(crPlane[ci])
				h *= fnvPrime64
			}
		}
	case *image.RGBA:
		minX, minY := src.Rect.Min.X, src.Rect.Min.Y
		for y := rect.Min.Y; y < rect.Max.Y; y++ {
			rowOff := (y - minY) * src.Stride
			for x := rect.Min.X; x < rect.Max.X; x++ {
				off := rowOff + (x-minX)*4
				h ^= uint64(src.Pix[off])
				h *= fnvPrime64
				h ^= uint64(src.Pix[off+1])
				h *= fnvPrime64
				h ^= uint64(src.Pix[off+2])
				h *= fnvPrime64
			}
		}
	case *image.NRGBA:
		minX, minY := src.Rect.Min.X, src.Rect.Min.Y
		for y := rect.Min.Y; y < rect.Max.Y; y++ {
			rowOff := (y - minY) * src.Stride
			for x := rect.Min.X; x < rect.Max.X; x++ {
				off := rowOff + (x-minX)*4
				h ^= uint64(src.Pix[off])
				h *= fnvPrime64
				h ^= uint64(src.Pix[off+1])
				h *= fnvPrime64
				h ^= uint64(src.Pix[off+2])
				h *= fnvPrime64
			}
		}
	default:
		for y := rect.Min.Y; y < rect.Max.Y; y++ {
			for x := rect.Min.X; x < rect.Max.X; x++ {
				r, g, b, _ := img.At(x, y).RGBA()
				h ^= uint64(uint8(r >> 8))
				h *= fnvPrime64
				h ^= uint64(uint8(g >> 8))
				h *= fnvPrime64
				h ^= uint64(uint8(b >> 8))
				h *= fnvPrime64
			}
		}
	}
	return h, true
}

// isHostMotionAction returns true for GUI input, navigation, and shell actions
// whose resulting screen paint should not be mistaken for autonomous motion.
func isHostMotionAction(kind protocol.ActionKind) bool {
	switch kind {
	case protocol.ActionWait, protocol.ActionWaitForChange,
		protocol.ActionViewFile, protocol.ActionCaptureClip:
		return false
	default:
		return true
	}
}

func clampFloatCoord(f float64) int {
	if f <= 0 {
		return 0
	}
	if f >= 1000 {
		return 1000
	}
	return int(math.Round(f))
}

func clampDragPoints(raw any) ([][2]int, error) {
	clamp := func(v int) int {
		if v < 0 {
			return 0
		}
		if v > 1000 {
			return 1000
		}
		return v
	}
	switch pts := raw.(type) {
	case [][2]int:
		if len(pts) < 2 || len(pts) > 32 {
			return nil, errors.New("drag points must contain 2..32 waypoints")
		}
		out := make([][2]int, len(pts))
		for i, p := range pts {
			out[i] = [2]int{clamp(p[0]), clamp(p[1])}
		}
		return out, nil
	case []any:
		if len(pts) < 2 || len(pts) > 32 {
			return nil, errors.New("drag points must contain 2..32 waypoints")
		}
		out := make([][2]int, 0, len(pts))
		for i, item := range pts {
			var fx, fy float64
			switch pair := item.(type) {
			case []any:
				if len(pair) < 2 {
					return nil, fmt.Errorf("drag point %d must be [x, y]", i)
				}
				var ok1, ok2 bool
				fx, ok1 = asFloat(pair[0])
				fy, ok2 = asFloat(pair[1])
				if !ok1 || !ok2 {
					return nil, fmt.Errorf("drag point %d must have numeric coordinates", i)
				}
			case [2]int:
				fx, fy = float64(pair[0]), float64(pair[1])
			default:
				return nil, fmt.Errorf("drag point %d must be [x, y]", i)
			}
			if math.IsNaN(fx) || math.IsInf(fx, 0) || math.IsNaN(fy) || math.IsInf(fy, 0) {
				return nil, fmt.Errorf("drag point %d has non-finite coordinates", i)
			}
			out = append(out, [2]int{clampFloatCoord(fx), clampFloatCoord(fy)})
		}
		return out, nil
	default:
		return nil, errors.New("drag points must be an array of [x, y] waypoints")
	}
}

func isVisualMutatingAction(kind protocol.ActionKind) bool {
	switch kind {
	case protocol.ActionClick, protocol.ActionDoubleClick, protocol.ActionTripleClick, protocol.ActionRightClick,
		protocol.ActionDrag, protocol.ActionScroll, protocol.ActionTypeText,
		protocol.ActionPressKey, protocol.ActionHotkey, protocol.ActionWaitForChange:
		return true
	default:
		return false
	}
}

func validateAndClampArgs(kind protocol.ActionKind, raw map[string]any) (map[string]any, int, int, bool, error) {
	out := make(map[string]any, len(raw))
	for k, v := range raw {
		out[k] = v
	}

	clampKey := func(k string, required bool) (int, bool, error) {
		val, exists := out[k]
		if !exists || val == nil {
			if required {
				return 0, false, fmt.Errorf("%s requires coordinate %q", kind, k)
			}
			return 0, false, nil
		}
		f, ok := asFloat(val)
		if !ok || math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, false, fmt.Errorf("%s coordinate %q must be a finite number", kind, k)
		}
		clamped := clampFloatCoord(f)
		out[k] = clamped
		return clamped, true, nil
	}

	switch kind {
	case protocol.ActionClick,
		protocol.ActionDoubleClick,
		protocol.ActionTripleClick,
		protocol.ActionRightClick,
		protocol.ActionMove,
		protocol.ActionHover:
		x, _, err := clampKey("x", true)
		if err != nil {
			return nil, 0, 0, false, err
		}
		y, _, err := clampKey("y", true)
		if err != nil {
			return nil, 0, 0, false, err
		}
		return out, x, y, true, nil

	case protocol.ActionDrag:
		x, _, err := clampKey("x", true)
		if err != nil {
			return nil, 0, 0, false, err
		}
		y, _, err := clampKey("y", true)
		if err != nil {
			return nil, 0, 0, false, err
		}
		if _, hasToX := out["to_x"]; hasToX {
			if _, _, err := clampKey("to_x", true); err != nil {
				return nil, 0, 0, false, err
			}
		} else if _, hasX2 := out["x2"]; hasX2 {
			v, _, err := clampKey("x2", true)
			if err != nil {
				return nil, 0, 0, false, err
			}
			out["to_x"] = v
		} else {
			return nil, 0, 0, false, errors.New("drag requires coordinate \"to_x\"")
		}
		if _, hasToY := out["to_y"]; hasToY {
			if _, _, err := clampKey("to_y", true); err != nil {
				return nil, 0, 0, false, err
			}
		} else if _, hasY2 := out["y2"]; hasY2 {
			v, _, err := clampKey("y2", true)
			if err != nil {
				return nil, 0, 0, false, err
			}
			out["to_y"] = v
		} else {
			return nil, 0, 0, false, errors.New("drag requires coordinate \"to_y\"")
		}
		if rawPts, hasPts := out["points"]; hasPts && rawPts != nil {
			clampedPts, err := clampDragPoints(rawPts)
			if err != nil {
				return nil, 0, 0, false, err
			}
			toX, _ := out["to_x"].(int)
			toY, _ := out["to_y"].(int)
			last := clampedPts[len(clampedPts)-1]
			// Enforce exact endpoint match so safety/hard-deny checks at (x, y)
			// always inspect the exact press coordinate used by the host.
			if clampedPts[0][0] != x || clampedPts[0][1] != y || last[0] != toX || last[1] != toY {
				return nil, 0, 0, false, errors.New("drag points endpoints must match (x, y) and (to_x, to_y)")
			}
			out["points"] = clampedPts
		}
		return out, x, y, true, nil

	case protocol.ActionScroll:
		x, hasX, err := clampKey("x", false)
		if err != nil {
			return nil, 0, 0, false, err
		}
		y, hasY, err := clampKey("y", false)
		if err != nil {
			return nil, 0, 0, false, err
		}
		return out, x, y, hasX && hasY, nil

	case protocol.ActionWaitForChange:
		x, _, err := clampKey("x", true)
		if err != nil {
			return nil, 0, 0, false, err
		}
		y, _, err := clampKey("y", true)
		if err != nil {
			return nil, 0, 0, false, err
		}
		for _, optKey := range []string{"click_x", "click_y", "step_click_x", "step_click_y"} {
			if _, _, err := clampKey(optKey, false); err != nil {
				return nil, 0, 0, false, err
			}
		}
		if rawMs, exists := out["timeout_ms"]; exists && rawMs != nil {
			if f, ok := asFloat(rawMs); ok && !math.IsNaN(f) && !math.IsInf(f, 0) {
				ms := int(math.Round(f))
				if ms <= 0 {
					ms = 6000
				} else if ms > 10000 {
					ms = 10000
				}
				out["timeout_ms"] = ms
			}
		}
		if rawSteps, exists := out["max_steps"]; exists && rawSteps != nil {
			if f, ok := asFloat(rawSteps); ok && !math.IsNaN(f) && !math.IsInf(f, 0) {
				ms := int(math.Round(f))
				if ms <= 0 {
					ms = 20
				} else if ms > 60 {
					ms = 60
				}
				out["max_steps"] = ms
			}
		}
		return out, x, y, true, nil

	case protocol.ActionOpenURL:
		rawURL := strings.TrimSpace(stringArg(out["url"]))
		if rawURL == "" {
			return nil, 0, 0, false, errors.New("open_url requires non-empty \"url\"")
		}
		out["url"] = rawURL
		lowURL := strings.ToLower(rawURL)
		if strings.HasPrefix(lowURL, "file://") {
			if !strings.HasPrefix(lowURL, "file:///") {
				return nil, 0, 0, false, errors.New("open_url file:// must use a local absolute path (file:///...)")
			}
			if strings.ContainsAny(rawURL, "\x00\\") || strings.Contains(lowURL, "/../") ||
				strings.HasSuffix(lowURL, "/..") ||
				strings.Contains(lowURL, "%2e%2e") {
				return nil, 0, 0, false, errors.New("open_url file:// path contains forbidden characters or traversal")
			}
		}
		return out, 0, 0, false, nil

	case protocol.ActionRunShell:
		rawCmd, exists := out["command"]
		if !exists || rawCmd == nil {
			return nil, 0, 0, false, errors.New("run_shell requires non-empty \"command\"")
		}
		cmdStr, ok := rawCmd.(string)
		if !ok || strings.TrimSpace(cmdStr) == "" {
			return nil, 0, 0, false, errors.New("run_shell requires non-empty \"command\" string")
		}
		const maxRunShellCommandBytes = 65536
		if len(cmdStr) > maxRunShellCommandBytes {
			return nil, 0, 0, false, fmt.Errorf(
				"run_shell \"command\" exceeds max length %d bytes (got %d)",
				maxRunShellCommandBytes,
				len(cmdStr),
			)
		}
		out["command"] = cmdStr

		timeoutS := 30
		if rawTimeout, exists := out["timeout_s"]; exists && rawTimeout != nil {
			f, ok := asFloat(rawTimeout)
			if !ok || math.IsNaN(f) || math.IsInf(f, 0) {
				return nil, 0, 0, false, errors.New("run_shell \"timeout_s\" must be a finite number")
			}
			timeoutS = int(math.Round(f))
			if timeoutS < 1 {
				timeoutS = 1
			} else if timeoutS > protocol.MaxRunShellTimeoutS {
				timeoutS = protocol.MaxRunShellTimeoutS
			}
		}
		out["timeout_s"] = timeoutS

		if rawCwd, exists := out["cwd"]; exists && rawCwd != nil {
			cwdStr, ok := rawCwd.(string)
			if !ok {
				return nil, 0, 0, false, errors.New("run_shell \"cwd\" must be a string")
			}
			cwdStr = strings.TrimSpace(cwdStr)
			if len(cwdStr) > 1024 {
				return nil, 0, 0, false, fmt.Errorf(
					"run_shell \"cwd\" exceeds max length 1024 bytes (got %d)",
					len(cwdStr),
				)
			}
			if cwdStr != "" {
				out["cwd"] = cwdStr
			} else {
				delete(out, "cwd")
			}
		}
		return out, 0, 0, false, nil

	case protocol.ActionViewFile:
		rawPath, exists := out["path"]
		if !exists || rawPath == nil {
			return nil, 0, 0, false, errors.New("view_file requires non-empty \"path\"")
		}
		pathStr, ok := rawPath.(string)
		if !ok {
			return nil, 0, 0, false, errors.New("view_file requires non-empty \"path\" string")
		}
		pathStr = strings.TrimSpace(pathStr)
		if pathStr == "" {
			return nil, 0, 0, false, errors.New("view_file requires non-empty \"path\" string")
		}
		if len(pathStr) > 1024 {
			return nil, 0, 0, false, fmt.Errorf(
				"view_file \"path\" exceeds max length 1024 bytes (got %d)",
				len(pathStr),
			)
		}
		if strings.Contains(pathStr, "\x00") {
			return nil, 0, 0, false, errors.New("view_file \"path\" contains forbidden null character")
		}
		for _, seg := range strings.Split(strings.ReplaceAll(pathStr, "\\", "/"), "/") {
			if seg == ".." {
				return nil, 0, 0, false, errors.New("view_file \"path\" traversal \"..\" is not permitted")
			}
		}
		out["path"] = pathStr

		page := 1
		if rawPage, exists := out["page"]; exists && rawPage != nil {
			f, ok := asFloat(rawPage)
			if !ok || math.IsNaN(f) || math.IsInf(f, 0) {
				return nil, 0, 0, false, errors.New("view_file \"page\" must be a finite number")
			}
			page = int(math.Round(f))
			if page < 1 {
				page = 1
			} else if page > 500 {
				page = 500
			}
		}
		out["page"] = page

		maxDim := 1440
		if rawMaxDim, exists := out["max_dim"]; exists && rawMaxDim != nil {
			f, ok := asFloat(rawMaxDim)
			if !ok || math.IsNaN(f) || math.IsInf(f, 0) {
				return nil, 0, 0, false, errors.New("view_file \"max_dim\" must be a finite number")
			}
			maxDim = int(math.Round(f))
			if maxDim < 512 {
				maxDim = 512
			} else if maxDim > 2048 {
				maxDim = 2048
			}
		}
		out["max_dim"] = maxDim
		return out, 0, 0, false, nil

	default:
		return out, 0, 0, false, nil
	}
}

func clampCoord(v int) int {
	if v < 0 {
		return 0
	}
	if v > protocol.CoordMax {
		return protocol.CoordMax
	}
	return v
}

func asFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case int32:
		return float64(n), true
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	default:
		return 0, false
	}
}

func buildDedupeKey(kind protocol.ActionKind, args map[string]any, frameID int64) string {
	// json.Marshal sorts map keys deterministically in Go's encoding/json.
	raw, err := json.Marshal(args)
	if err != nil {
		raw = []byte("{}")
	}
	return fmt.Sprintf("%s|%d|%s", kind, frameID, string(raw))
}

func (e *Executor) isRepeatedNoEffect(sig string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return sig != "" && e.lastNoEffectSig == sig
}

func quantizeCoord5(v int) int {
	return int(math.Round(float64(v) / 5.0))
}

func stringArg(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprint(v)
}

func normalizeStringList(v any) []string {
	var raw []string
	switch list := v.(type) {
	case []string:
		raw = list
	case []any:
		raw = make([]string, 0, len(list))
		for _, item := range list {
			raw = append(raw, stringArg(item))
		}
	case string:
		if trimmed := strings.TrimSpace(list); trimmed != "" {
			raw = strings.Split(trimmed, "+")
		}
	default:
		return nil
	}
	out := make([]string, 0, len(raw))
	for _, s := range raw {
		if norm := strings.ToLower(strings.TrimSpace(s)); norm != "" {
			out = append(out, norm)
		}
	}
	return out
}

func actionSignature(kind protocol.ActionKind, args map[string]any, x, y int, hasCoords bool) string {
	switch kind {
	case protocol.ActionClick, protocol.ActionDoubleClick, protocol.ActionTripleClick, protocol.ActionRightClick:
		return fmt.Sprintf("%s:%d,%d", kind, quantizeCoord5(x), quantizeCoord5(y))
	case protocol.ActionDrag:
		tx, _ := asFloat(args["to_x"])
		ty, _ := asFloat(args["to_y"])
		base := fmt.Sprintf("drag:%d,%d->%d,%d",
			quantizeCoord5(x), quantizeCoord5(y),
			quantizeCoord5(int(math.Round(tx))), quantizeCoord5(int(math.Round(ty))))
		if pts, ok := args["points"].([][2]int); ok && len(pts) > 2 {
			var sb strings.Builder
			sb.WriteString(base)
			sb.WriteString("|pts:")
			for i, p := range pts {
				if i > 0 {
					sb.WriteByte(';')
				}
				fmt.Fprintf(&sb, "%d,%d", quantizeCoord5(p[0]), quantizeCoord5(p[1]))
			}
			return sb.String()
		}
		return base
	case protocol.ActionScroll:
		dx, _ := asFloat(args["delta_x"])
		if dx == 0 {
			dx, _ = asFloat(args["dx"])
		}
		dy, _ := asFloat(args["delta_y"])
		if dy == 0 {
			dy, _ = asFloat(args["dy"])
		}
		dir := strings.ToLower(strings.TrimSpace(stringArg(args["direction"])))
		if hasCoords {
			return fmt.Sprintf("scroll:%d,%d:%s:%d,%d",
				quantizeCoord5(x), quantizeCoord5(y), dir, int(math.Round(dx)), int(math.Round(dy)))
		}
		return fmt.Sprintf("scroll:%s:%d,%d", dir, int(math.Round(dx)), int(math.Round(dy)))
	case protocol.ActionPressKey:
		key := strings.ToLower(strings.TrimSpace(stringArg(args["key"])))
		mods := normalizeStringList(args["modifiers"])
		if len(mods) > 0 {
			return fmt.Sprintf("press_key:%s+%s", strings.Join(mods, "+"), key)
		}
		return "press_key:" + key
	case protocol.ActionHotkey:
		keys := normalizeStringList(args["keys"])
		if len(keys) == 0 {
			if combo := strings.TrimSpace(stringArg(args["combo"])); combo != "" {
				if norm := safety.NormalizeHotkey(combo); norm != "" {
					return "hotkey:" + norm
				}
				return "hotkey:" + strings.ToLower(combo)
			}
		}
		return "hotkey:" + strings.Join(keys, "+")
	case protocol.ActionTypeText:
		return "type_text:" + strings.TrimSpace(stringArg(args["text"]))
	default:
		return ""
	}
}

func clampPercent(v int) int {
	if v < 0 {
		return 0
	}
	if v > 100 {
		return 100
	}
	return v
}

func targetPreviewRect(
	bounds image.Rectangle,
	normX, normY, maxW, maxH int,
) (rect image.Rectangle, markerX, markerY int) {
	imgW := bounds.Dx()
	imgH := bounds.Dy()
	if imgW <= 0 || imgH <= 0 || maxW <= 0 || maxH <= 0 {
		return image.Rectangle{}, 0, 0
	}
	w := min(maxW, imgW)
	h := min(maxH, imgH)
	nx := clampCoord(normX)
	ny := clampCoord(normY)

	fx := float64(nx) * float64(imgW) / float64(protocol.CoordMax)
	fy := float64(ny) * float64(imgH) / float64(protocol.CoordMax)

	left := min(imgW-w, max(0, int(math.Round(fx-float64(w)/2.0))))
	top := min(imgH-h, max(0, int(math.Round(fy-float64(h)/2.0))))

	px := min(imgW-1, max(0, int(math.Round(fx))))
	py := min(imgH-1, max(0, int(math.Round(fy))))
	markerX = min(w-1, max(0, px-left))
	markerY = min(h-1, max(0, py-top))

	rect = image.Rect(bounds.Min.X+left, bounds.Min.Y+top, bounds.Min.X+left+w, bounds.Min.Y+top+h)
	return rect, markerX, markerY
}

type subImager interface {
	SubImage(r image.Rectangle) image.Image
}

func encodeTargetPreviewJPEG(img image.Image, rect image.Rectangle, quality int) ([]byte, error) {
	if img == nil || rect.Empty() {
		return nil, errors.New("empty preview crop")
	}
	var cropped image.Image
	if si, ok := img.(subImager); ok {
		cropped = si.SubImage(rect)
	} else {
		dst := image.NewRGBA(image.Rect(0, 0, rect.Dx(), rect.Dy()))
		for y := rect.Min.Y; y < rect.Max.Y; y++ {
			for x := rect.Min.X; x < rect.Max.X; x++ {
				dst.Set(x-rect.Min.X, y-rect.Min.Y, img.At(x, y))
			}
		}
		cropped = dst
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, cropped, &jpeg.Options{Quality: quality}); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func extractRGBPatch(img image.Image, rect image.Rectangle) *rgbPatch {
	if img == nil || rect.Empty() {
		return nil
	}
	w, h := rect.Dx(), rect.Dy()
	pix := make([]byte, w*h*3)
	idx := 0
	switch src := img.(type) {
	case *image.RGBA:
		for y := rect.Min.Y; y < rect.Max.Y; y++ {
			rowOff := (y - src.Rect.Min.Y) * src.Stride
			for x := rect.Min.X; x < rect.Max.X; x++ {
				off := rowOff + (x-src.Rect.Min.X)*4
				pix[idx] = src.Pix[off]
				pix[idx+1] = src.Pix[off+1]
				pix[idx+2] = src.Pix[off+2]
				idx += 3
			}
		}
	case *image.NRGBA:
		for y := rect.Min.Y; y < rect.Max.Y; y++ {
			rowOff := (y - src.Rect.Min.Y) * src.Stride
			for x := rect.Min.X; x < rect.Max.X; x++ {
				off := rowOff + (x-src.Rect.Min.X)*4
				pix[idx] = src.Pix[off]
				pix[idx+1] = src.Pix[off+1]
				pix[idx+2] = src.Pix[off+2]
				idx += 3
			}
		}
	case *image.YCbCr:
		for y := rect.Min.Y; y < rect.Max.Y; y++ {
			for x := rect.Min.X; x < rect.Max.X; x++ {
				r, g, b := color.YCbCrToRGB(
					src.Y[src.YOffset(x, y)],
					src.Cb[src.COffset(x, y)],
					src.Cr[src.COffset(x, y)],
				)
				pix[idx] = r
				pix[idx+1] = g
				pix[idx+2] = b
				idx += 3
			}
		}
	default:
		for y := rect.Min.Y; y < rect.Max.Y; y++ {
			for x := rect.Min.X; x < rect.Max.X; x++ {
				r, g, b, _ := img.At(x, y).RGBA()
				pix[idx] = uint8(r >> 8)
				pix[idx+1] = uint8(g >> 8)
				pix[idx+2] = uint8(b >> 8)
				idx += 3
			}
		}
	}
	return &rgbPatch{width: w, height: h, pix: pix}
}

func absDiffU8(a, b uint8) int {
	if a >= b {
		return int(a - b)
	}
	return int(b - a)
}

func rgbPatchMatches(a, b *rgbPatch) (bool, int, int) {
	if a == nil || b == nil || a.width <= 0 || a.height <= 0 {
		return false, 0, 0
	}
	if a.width != b.width || a.height != b.height || len(a.pix) != len(b.pix) || len(a.pix) == 0 {
		return false, a.width * a.height, 0
	}
	totalPixels := a.width * a.height
	limit := int(math.Ceil(float64(totalPixels) * patchChangedRatioLimit))
	if limit > patchMaxChangedCap {
		limit = patchMaxChangedCap
	}
	different := 0
	for i := 0; i+2 < len(a.pix); i += 3 {
		dr := absDiffU8(a.pix[i], b.pix[i])
		dg := absDiffU8(a.pix[i+1], b.pix[i+1])
		db := absDiffU8(a.pix[i+2], b.pix[i+2])
		if dr+dg+db > patchL1PixelThreshold {
			different++
			if different > limit {
				return false, different, limit
			}
		}
	}
	return true, different, limit
}
