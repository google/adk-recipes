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

package actions

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"math"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/adk-recipes/core/go/computer-use/internal/desktop"
	"github.com/google/adk-recipes/core/go/computer-use/internal/overlays"
	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/core/go/computer-use/internal/safety"
	"github.com/google/adk-recipes/core/go/computer-use/internal/store"
	"github.com/google/adk-recipes/core/go/computer-use/internal/vision"
)

type fakeBridge struct {
	mu                   sync.Mutex
	connected            bool
	supportsCommitVerify bool
	preMoves             [][2]int
	actions              []protocol.ActionCommand
	cancelled            []string
	frameReqs            int
	preMoveFn            func(ctx context.Context, x, y int, speed protocol.ActionSpeed) error
	sendActionFn         func(ctx context.Context, cmd protocol.ActionCommand) (ActionAck, error)
	freshDHashFn         func(ctx context.Context, x, y int) (string, error)
	requestFrameFn       func(ctx context.Context) error
}

func (b *fakeBridge) SupportsCommitCropVerify() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.supportsCommitVerify
}

func newFakeBridge() *fakeBridge {
	return &fakeBridge{connected: true}
}

func (b *fakeBridge) IsConnected() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.connected
}

func (b *fakeBridge) SendPreMove(ctx context.Context, x, y int, speed protocol.ActionSpeed) error {
	b.mu.Lock()
	b.preMoves = append(b.preMoves, [2]int{x, y})
	fn := b.preMoveFn
	b.mu.Unlock()
	if fn != nil {
		return fn(ctx, x, y, speed)
	}
	return nil
}

func (b *fakeBridge) SendAction(ctx context.Context, cmd protocol.ActionCommand) (ActionAck, error) {
	b.mu.Lock()
	b.actions = append(b.actions, cmd)
	fn := b.sendActionFn
	b.mu.Unlock()
	if fn != nil {
		return fn(ctx, cmd)
	}
	return ActionAck{OK: true, LatencyMs: 4.2}, nil
}

func (b *fakeBridge) CancelAction(ctx context.Context, actionID string) error {
	b.mu.Lock()
	b.cancelled = append(b.cancelled, actionID)
	b.mu.Unlock()
	return nil
}

func (b *fakeBridge) CaptureFreshCropDHash(ctx context.Context, x, y int) (string, error) {
	b.mu.Lock()
	fn := b.freshDHashFn
	b.mu.Unlock()
	if fn != nil {
		return fn(ctx, x, y)
	}
	return "", nil
}

func (b *fakeBridge) RequestFrame(ctx context.Context) error {
	b.mu.Lock()
	b.frameReqs++
	fn := b.requestFrameFn
	b.mu.Unlock()
	if fn != nil {
		return fn(ctx)
	}
	return nil
}

type fakeProbe struct {
	fn func(ctx context.Context, sctx safety.Context) protocol.SafetyVerdict
}

func (p fakeProbe) Evaluate(ctx context.Context, sctx safety.Context) protocol.SafetyVerdict {
	return p.fn(ctx, sctx)
}

func makePatternJPEG(t *testing.T, invert bool) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 256, 256))
	for y := 0; y < 256; y++ {
		for x := 0; x < 256; x++ {
			v := uint8((x * 255) / 256)
			r, g, b := v, uint8(40), uint8(255-v)
			if invert {
				r, g, b = 255-r, uint8(220), 255-b
			}
			img.SetRGBA(x, y, color.RGBA{R: r, G: g, B: b, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85}); err != nil {
		t.Fatalf("encode jpeg: %v", err)
	}
	return buf.Bytes()
}

func TestCoordValidationAndClamping(t *testing.T) {
	bridge := newFakeBridge()
	exec := NewExecutor(Config{
		Bridge: bridge,
		Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
	})

	// Missing required coords should fail.
	res := exec.Execute(context.Background(), protocol.ActionCommand{
		Kind: protocol.ActionClick,
		Args: map[string]any{"x": 100},
	})
	if res.OK || res.Status != "error" {
		t.Fatalf("expected error on missing y, got %+v", res)
	}

	// Out-of-bounds coords should clamp to 0..1000.
	res = exec.Execute(context.Background(), protocol.ActionCommand{
		Kind:    protocol.ActionClick,
		FrameID: 10,
		Args:    map[string]any{"x": -50, "y": 1400},
	})
	if !res.OK {
		t.Fatalf("expected ok, got %+v", res)
	}
	if len(bridge.actions) != 1 {
		t.Fatalf("expected 1 committed action, got %d", len(bridge.actions))
	}
	if got := bridge.actions[0].Args["x"]; got != 0 {
		t.Fatalf("expected clamped x=0, got %v", got)
	}
	if got := bridge.actions[0].Args["y"]; got != 1000 {
		t.Fatalf("expected clamped y=1000, got %v", got)
	}
}

func TestDedupeAndStaleFrameGuard(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	var mu sync.Mutex
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	bridge := newFakeBridge()
	exec := NewExecutor(Config{
		Bridge: bridge,
		Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
		Clock:  clock,
	})

	cmd := protocol.ActionCommand{
		Kind:    protocol.ActionClick,
		FrameID: 5,
		Args:    map[string]any{"x": 200, "y": 300},
	}
	r1 := exec.Execute(context.Background(), cmd)
	if !r1.OK || r1.Status != "ok" {
		t.Fatalf("expected first click ok, got %+v", r1)
	}

	// Same action within 1s window should dedupe and return OK=false.
	advance(500 * time.Millisecond)
	r2 := exec.Execute(context.Background(), cmd)
	if r2.OK || r2.Status != "deduped" {
		t.Fatalf("expected deduped with OK=false within 1s, got %+v", r2)
	}
	if len(bridge.actions) != 1 {
		t.Fatalf("expected 1 host action after dedupe, got %d", len(bridge.actions))
	}

	// Stale frame_id < lastCommittedFrameID (5) must be rejected.
	rStale := exec.Execute(context.Background(), protocol.ActionCommand{
		Kind:    protocol.ActionClick,
		FrameID: 4,
		Args:    map[string]any{"x": 10, "y": 10},
	})
	if rStale.OK || rStale.Status != "stale_frame" {
		t.Fatalf("expected stale_frame rejection, got %+v", rStale)
	}

	// After 1s dedupe window passes, same action commits again.
	advance(600 * time.Millisecond)
	r3 := exec.Execute(context.Background(), cmd)
	if !r3.OK || r3.Status != "ok" {
		t.Fatalf("expected ok after dedupe window, got %+v", r3)
	}
	if len(bridge.actions) != 2 {
		t.Fatalf("expected 2 host actions, got %d", len(bridge.actions))
	}
}

func TestParallelPreMoveAndSafetyEvaluate(t *testing.T) {
	frameJPEG := makePatternJPEG(t, false)
	preMoveStarted := make(chan struct{})
	probeStarted := make(chan struct{})
	releaseBoth := make(chan struct{})

	var sawCrop atomic.Bool

	bridge := newFakeBridge()
	bridge.preMoveFn = func(ctx context.Context, x, y int, speed protocol.ActionSpeed) error {
		close(preMoveStarted)
		<-releaseBoth
		return nil
	}

	eng := safety.NewEngine(safety.EngineConfig{
		ProbeEnabled: true,
		Probe: fakeProbe{fn: func(ctx context.Context, sctx safety.Context) protocol.SafetyVerdict {
			if sctx.CropJPEGB64 != "" && sctx.CropPHash != "" {
				sawCrop.Store(true)
			}
			close(probeStarted)
			<-releaseBoth
			return protocol.SafetyVerdict{
				Tier:   protocol.TierSafe,
				Reason: "safe click",
				Source: protocol.SourceDecisionsAPI,
			}
		}},
	})

	var committed atomic.Int32
	exec := NewExecutor(Config{
		Bridge: bridge,
		Safety: eng,
		FrameSnapshot: func() FrameInfo {
			return FrameInfo{FrameID: 1, JPEG: frameJPEG}
		},
		OnCommitted: func() { committed.Add(1) },
	})

	done := make(chan Result, 1)
	go func() {
		done <- exec.Execute(context.Background(), protocol.ActionCommand{
			Kind:    protocol.ActionClick,
			FrameID: 1,
			Args:    map[string]any{"x": 500, "y": 500},
		})
	}()

	// Both pre_move and Tier-1 probe must start concurrently before either finishes.
	select {
	case <-preMoveStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("pre_move did not start concurrently")
	}
	select {
	case <-probeStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("safety probe did not start concurrently")
	}
	close(releaseBoth)

	res := <-done
	if !res.OK || res.Status != "ok" {
		t.Fatalf("expected ok click, got %+v", res)
	}
	if !sawCrop.Load() {
		t.Fatal("expected 128x128 crop JPEG + dHash to be passed to safety probe")
	}
	if committed.Load() != 1 {
		t.Fatalf("expected onCommitted callback to fire once, got %d", committed.Load())
	}

	// If pre_move fails, click must NEVER be committed.
	bridge2 := newFakeBridge()
	bridge2.preMoveFn = func(ctx context.Context, x, y int, speed protocol.ActionSpeed) error {
		return errors.New("pointer move failed")
	}
	exec2 := NewExecutor(Config{
		Bridge: bridge2,
		Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
	})
	res2 := exec2.Execute(context.Background(), protocol.ActionCommand{
		Kind:    protocol.ActionClick,
		FrameID: 2,
		Args:    map[string]any{"x": 100, "y": 100},
	})
	if res2.OK || len(bridge2.actions) != 0 {
		t.Fatalf("expected click NOT committed when pre_move fails; res=%+v actions=%d", res2, len(bridge2.actions))
	}
}

func TestCropDHashFreshnessCheckAbortsOnScreenChange(t *testing.T) {
	frameA := makePatternJPEG(t, false)
	frameB := makePatternJPEG(t, true)
	hashB, err := vision.CropDHash(frameB, 500, 500, 128)
	if err != nil {
		t.Fatalf("CropDHash(B): %v", err)
	}
	hashA, err := vision.CropDHash(frameA, 500, 500, 128)
	if err != nil {
		t.Fatalf("CropDHash(A): %v", err)
	}
	if vision.HammingDistance(hashA, hashB) <= 8 {
		t.Fatalf("test fixture hashes too close: %d", vision.HammingDistance(hashA, hashB))
	}

	bridge := newFakeBridge()
	var dhashCalls atomic.Int32
	bridge.freshDHashFn = func(ctx context.Context, x, y int) (string, error) {
		if dhashCalls.Add(1) == 1 {
			return hashA, nil
		}
		return hashB, nil
	}

	exec := NewExecutor(Config{
		Bridge: bridge,
		Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
		FrameSnapshot: func() FrameInfo {
			return FrameInfo{FrameID: 7, JPEG: frameA, Decoded: vision.NewDecodedFrame(frameA)}
		},
	})

	res := exec.Execute(context.Background(), protocol.ActionCommand{
		Kind:    protocol.ActionClick,
		FrameID: 7,
		Args:    map[string]any{"x": 500, "y": 500},
	})
	if res.OK || res.Status != "screen_changed" {
		t.Fatalf("expected screen_changed abort, got %+v", res)
	}
	if len(bridge.actions) != 0 {
		t.Fatalf("expected 0 committed actions on screen_changed, got %d", len(bridge.actions))
	}
}

func TestReviewPauseCalloutAndCancel(t *testing.T) {
	bridge := newFakeBridge()
	ov := overlays.NewStore()
	ctrl := safety.NewReviewPauseController(2 * time.Second)
	eng := safety.NewEngine(safety.EngineConfig{
		ProbeEnabled: true,
		ReviewPauseS: 2.0,
		Probe: fakeProbe{fn: func(ctx context.Context, sctx safety.Context) protocol.SafetyVerdict {
			return protocol.SafetyVerdict{
				Tier:       protocol.TierReviewPause,
				Reason:     "clicking Send button",
				Source:     protocol.SourceDecisionsAPI,
				CountdownS: 2.0,
			}
		}},
	})

	exec := NewExecutor(Config{
		Bridge:     bridge,
		Safety:     eng,
		Controller: ctrl,
		Overlays:   ov,
	})

	resCh := make(chan Result, 1)
	go func() {
		resCh <- exec.Execute(context.Background(), protocol.ActionCommand{
			ID:      "act-send",
			Kind:    protocol.ActionClick,
			FrameID: 1,
			Args:    map[string]any{"x": 800, "y": 700},
		})
	}()

	// Wait until the callout annotation appears in overlays.Store.
	deadline := time.Now().Add(time.Second)
	foundCallout := false
	for time.Now().Before(deadline) {
		snap := ov.Snapshot()
		for _, a := range snap.Annotations {
			if a.ID == "review-act-send" && a.Kind == protocol.AnnotationCallout {
				foundCallout = true
				break
			}
		}
		if foundCallout {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !foundCallout {
		t.Fatal("expected near-target callout annotation during review_pause")
	}

	// Cancel via CancelAll (e.g. Stop / voice stop / yield).
	exec.CancelAll("voice_stop")
	res := <-resCh
	if res.OK || res.Status != "cancelled" {
		t.Fatalf("expected cancelled review_pause, got %+v", res)
	}

	// Callout must be auto-cleared after cancel.
	for _, a := range ov.Snapshot().Annotations {
		if a.ID == "review-act-send" {
			t.Fatal("expected review callout to be auto-cleared on cancel")
		}
	}
	if len(bridge.actions) != 0 {
		t.Fatalf("expected 0 committed actions after cancel, got %d", len(bridge.actions))
	}
}

func TestConfirmRequiredNonBlockingAndPhysicalOnly(t *testing.T) {
	bridge := newFakeBridge()
	eng := safety.NewEngine(safety.EngineConfig{
		ProbeEnabled: true,
		Probe: fakeProbe{fn: func(ctx context.Context, sctx safety.Context) protocol.SafetyVerdict {
			return protocol.SafetyVerdict{
				Tier:   protocol.TierConfirmRequired,
				Reason: "checkout payment button",
				Source: protocol.SourceDecisionsAPI,
			}
		}},
	})

	var committed atomic.Int32
	exec := NewExecutor(Config{
		Bridge:      bridge,
		Safety:      eng,
		OnCommitted: func() { committed.Add(1) },
	})

	res := exec.Execute(context.Background(), protocol.ActionCommand{
		ID:      "act-pay",
		Kind:    protocol.ActionClick,
		FrameID: 10,
		Args:    map[string]any{"x": 400, "y": 400},
	})
	if res.OK || res.Status != "awaiting_user" || res.ActionID != "act-pay" {
		t.Fatalf("expected non-blocking awaiting_user, got %+v", res)
	}

	// Spoken interruption must NOT clear pending confirm_required.
	exec.CancelAll("interrupted")
	if len(exec.PendingConfirmIDs()) != 1 {
		t.Fatalf("expected pending confirm to survive spoken interruption, got %v", exec.PendingConfirmIDs())
	}

	// Non-physical confirmation must be rejected.
	_, err := exec.RespondConfirm(context.Background(), "act-pay", true, false)
	if !errors.Is(err, safety.ErrNonPhysicalConfirmation) {
		t.Fatalf("expected ErrNonPhysicalConfirmation, got %v", err)
	}

	// Physical confirmation commits the action.
	res2, err := exec.RespondConfirm(context.Background(), "act-pay", true, true)
	if err != nil || !res2.OK || res2.Status != "ok" {
		t.Fatalf("expected physical confirm to commit, got res=%+v err=%v", res2, err)
	}
	if len(bridge.actions) != 1 || committed.Load() != 1 {
		t.Fatalf(
			"expected 1 committed action after physical confirm, actions=%d committed=%d",
			len(bridge.actions),
			committed.Load(),
		)
	}
}

func TestTypeTextNewlineSplittingAndRedactedAudit(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "test.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = st.Close() }()

	bridge := newFakeBridge()
	ctrl := safety.NewReviewPauseController(20 * time.Millisecond)
	eng := safety.NewEngine(safety.EngineConfig{
		ProbeEnabled: false,
		ReviewPauseS: 0.02,
	})

	exec := NewExecutor(Config{
		Bridge:     bridge,
		Safety:     eng,
		Controller: ctrl,
		Store:      st,
		FrameSnapshot: func() FrameInfo {
			return FrameInfo{FrameID: 1, FocusedApp: "Slack"}
		},
	})

	// Typing with newline in Slack splits into type_text + press_key(return) where Return triggers review_pause!
	var sawReviewPause atomic.Bool
	exec.onSafetyEvent = func(v protocol.SafetyVerdict, cmd *protocol.ActionCommand) {
		if v.Tier == protocol.TierReviewPause && cmd.Kind == protocol.ActionPressKey {
			sawReviewPause.Store(true)
		}
	}

	res := exec.Execute(context.Background(), protocol.ActionCommand{
		Kind:    protocol.ActionTypeText,
		FrameID: 1,
		Args:    map[string]any{"text": "secret-passphrase\n"},
	})
	if !res.OK {
		t.Fatalf("expected split type_text to complete after review pause, got %+v", res)
	}
	if !sawReviewPause.Load() {
		t.Fatal("expected split Return in Slack to trigger review_pause")
	}
	if len(bridge.actions) != 2 || bridge.actions[0].Kind != protocol.ActionTypeText ||
		bridge.actions[1].Kind != protocol.ActionPressKey {
		t.Fatalf("expected [type_text, press_key], got %+v", bridge.actions)
	}

	// Verify SQLite audit redacted the typed secret text.
	entries, err := st.ListAudit(20, 0)
	if err != nil {
		t.Fatalf("ListAudit: %v", err)
	}
	foundRedacted := false
	for _, entry := range entries {
		args, ok := entry.Detail["args"].(map[string]any)
		if !ok {
			continue
		}
		if txt, ok := args["text"].(string); ok {
			if strings.Contains(txt, "secret-passphrase") {
				t.Fatalf("unredacted secret found in audit log: %q", txt)
			}
			if txt == "<redacted 17 chars>" {
				foundRedacted = true
			}
		}
	}
	if !foundRedacted {
		t.Fatalf("expected <redacted 17 chars> in audit log, got %+v", entries)
	}
}

func TestDenyWorksWithoutPhysicalAndConfirmExpiry(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	var mu sync.Mutex
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}

	bridge := newFakeBridge()
	eng := safety.NewEngine(safety.EngineConfig{ProbeEnabled: false})
	exec := NewExecutor(Config{
		Bridge: bridge,
		Safety: eng,
		Clock:  clock,
	})

	// Trigger confirm_required via cmd+q.
	res := exec.Execute(context.Background(), protocol.ActionCommand{
		ID:      "act-deny-me",
		Kind:    protocol.ActionHotkey,
		FrameID: 1,
		Args:    map[string]any{"keys": []string{"cmd", "q"}},
	})
	if res.Status != "awaiting_user" {
		t.Fatalf("expected awaiting_user, got %+v", res)
	}

	// Allow with physical=false MUST still fail.
	if _, err := exec.RespondConfirm(
		context.Background(),
		"act-deny-me",
		true,
		false,
	); !errors.Is(
		err,
		safety.ErrNonPhysicalConfirmation,
	) {
		t.Fatalf("expected ErrNonPhysicalConfirmation on allow=true physical=false, got %v", err)
	}

	// Deny with physical=false MUST succeed immediately!
	denyRes, err := exec.RespondConfirm(context.Background(), "act-deny-me", false, false)
	if err != nil || denyRes.OK || denyRes.Status != "denied" {
		t.Fatalf("expected Deny with physical=false to succeed, got res=%+v err=%v", denyRes, err)
	}
	if len(exec.PendingConfirmIDs()) != 0 {
		t.Fatalf("expected pending confirms empty after Deny, got %v", exec.PendingConfirmIDs())
	}

	// Test 120s expiry cleanup on pending confirms.
	res2 := exec.Execute(context.Background(), protocol.ActionCommand{
		ID:      "act-expire",
		Kind:    protocol.ActionHotkey,
		FrameID: 2,
		Args:    map[string]any{"keys": []string{"cmd", "q"}},
	})
	if res2.Status != "awaiting_user" {
		t.Fatalf("expected awaiting_user, got %+v", res2)
	}
	mu.Lock()
	now = now.Add(121 * time.Second)
	mu.Unlock()

	if ids := exec.PendingConfirmIDs(); len(ids) != 0 {
		t.Fatalf("expected expired pending confirm pruned after 120s, got %v", ids)
	}
	expRes, err := exec.RespondConfirm(context.Background(), "act-expire", true, true)
	if err != nil || expRes.OK || expRes.Status != "error" {
		t.Fatalf("expected expired confirm to return error result, got res=%+v err=%v", expRes, err)
	}
}

func TestCropDHashFailClosedOnErrorOrEmpty(t *testing.T) {
	frameA := makePatternJPEG(t, false)
	hashA, err := vision.CropDHash(frameA, 500, 500, 128)
	if err != nil {
		t.Fatalf("CropDHash: %v", err)
	}

	// 1. Error from CaptureFreshCropDHash must fail closed with screen_unverified.
	bridgeErr := newFakeBridge()
	bridgeErr.freshDHashFn = func(ctx context.Context, x, y int) (string, error) {
		return "", errors.New("host capture failed")
	}
	execErr := NewExecutor(Config{
		Bridge: bridgeErr,
		Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
		FrameSnapshot: func() FrameInfo {
			return FrameInfo{FrameID: 1, JPEG: frameA, Decoded: vision.NewDecodedFrame(frameA)}
		},
	})
	resErr := execErr.Execute(context.Background(), protocol.ActionCommand{
		Kind:    protocol.ActionClick,
		FrameID: 1,
		Args:    map[string]any{"x": 500, "y": 500},
	})
	if resErr.OK || resErr.Status != "screen_unverified" {
		t.Fatalf("expected screen_unverified on bridge error, got %+v", resErr)
	}
	if len(bridgeErr.actions) != 0 {
		t.Fatalf("expected 0 committed actions on screen_unverified, got %d", len(bridgeErr.actions))
	}

	// 2. Host returns hash initially, then empty at commit -> must fail closed (NEVER fall back to stale JPEG!).
	bridgeEmpty := newFakeBridge()
	var calls atomic.Int32
	bridgeEmpty.freshDHashFn = func(ctx context.Context, x, y int) (string, error) {
		if calls.Add(1) == 1 {
			return hashA, nil
		}
		return "", nil
	}
	execEmpty := NewExecutor(Config{
		Bridge: bridgeEmpty,
		Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
		FrameSnapshot: func() FrameInfo {
			return FrameInfo{FrameID: 2, JPEG: frameA, Decoded: vision.NewDecodedFrame(frameA)}
		},
	})
	resEmpty := execEmpty.Execute(context.Background(), protocol.ActionCommand{
		Kind:    protocol.ActionClick,
		FrameID: 2,
		Args:    map[string]any{"x": 500, "y": 500},
	})
	if resEmpty.OK || resEmpty.Status != "screen_unverified" {
		t.Fatalf("expected screen_unverified when commit dHash empty, got %+v", resEmpty)
	}
	if len(bridgeEmpty.actions) != 0 {
		t.Fatalf("expected 0 committed actions when commit dHash empty, got %d", len(bridgeEmpty.actions))
	}
}

func TestVisualChangeFeedbackAndHint(t *testing.T) {
	frameA := makePatternJPEG(t, false)
	frameB := makePatternJPEG(t, true)
	decA := vision.NewDecodedFrame(frameA)
	decB := vision.NewDecodedFrame(frameB)

	hashA, err := decA.FrameDiffHash()
	if err != nil {
		t.Fatalf("FrameDiffHash(A): %v", err)
	}
	hashB, err := decB.FrameDiffHash()
	if err != nil {
		t.Fatalf("FrameDiffHash(B): %v", err)
	}
	if hashA == hashB {
		t.Fatalf("expected distinct hashes for test fixtures, both=%016x", hashA)
	}

	// 1. Same PostDiffHash and unchanged JPEG byte length -> VisualChange=false + Hint.
	t.Run("NoChangeSetsVisualChangeFalseAndHint", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			cmd  protocol.ActionCommand
		}{
			{"press_key", protocol.ActionCommand{Kind: protocol.ActionPressKey, FrameID: 1, Args: map[string]any{"key": "ArrowLeft"}}},
			{"click", protocol.ActionCommand{Kind: protocol.ActionClick, FrameID: 2, Args: map[string]any{"x": 200, "y": 200}}},
			{"scroll", protocol.ActionCommand{Kind: protocol.ActionScroll, FrameID: 3, Args: map[string]any{"delta_y": 120}}},
			{"hotkey", protocol.ActionCommand{Kind: protocol.ActionHotkey, FrameID: 4, Args: map[string]any{"keys": []string{"ctrl", "r"}}}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				bridge := newFakeBridge()
				bridge.sendActionFn = func(_ context.Context, _ protocol.ActionCommand) (ActionAck, error) {
					return ActionAck{
						OK:           true,
						LatencyMs:    2.0,
						PostDiffHash: hashA,
						PostBytes:    len(frameA),
					}, nil
				}
				exec := NewExecutor(Config{
					Bridge: bridge,
					Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
					FrameSnapshot: func() FrameInfo {
						return FrameInfo{FrameID: tc.cmd.FrameID, JPEG: frameA, Decoded: decA}
					},
				})
				res := exec.Execute(context.Background(), tc.cmd)
				if !res.OK || res.Status != "ok" {
					t.Fatalf("expected ok result, got %+v", res)
				}
				if res.VisualChange == nil || *res.VisualChange {
					t.Fatalf("expected VisualChange=false, got %v", res.VisualChange)
				}
				if res.Hint != noVisualChangeHint {
					t.Fatalf("expected hint %q, got %q", noVisualChangeHint, res.Hint)
				}
			})
		}
	})

	// 2. Changed PostDiffHash -> VisualChange=true, empty Hint.
	t.Run("ChangedDiffHashSetsVisualChangeTrue", func(t *testing.T) {
		bridge := newFakeBridge()
		bridge.sendActionFn = func(_ context.Context, _ protocol.ActionCommand) (ActionAck, error) {
			return ActionAck{
				OK:           true,
				LatencyMs:    2.5,
				PostDiffHash: hashB,
				PostBytes:    len(frameB),
			}, nil
		}
		exec := NewExecutor(Config{
			Bridge: bridge,
			Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
			FrameSnapshot: func() FrameInfo {
				return FrameInfo{FrameID: 10, JPEG: frameA, Decoded: decA}
			},
		})
		res := exec.Execute(context.Background(), protocol.ActionCommand{
			Kind:    protocol.ActionPressKey,
			FrameID: 10,
			Args:    map[string]any{"key": "ArrowUp"},
		})
		if !res.OK || res.VisualChange == nil || !*res.VisualChange {
			t.Fatalf("expected VisualChange=true, got %+v", res)
		}
		if res.Hint != "" {
			t.Fatalf("expected empty Hint on visual change, got %q", res.Hint)
		}
	})

	// 3. Same coarse PostDiffHash but changed JPEG byte length (e.g. 1-tile spawn in 2048) -> VisualChange=true!
	t.Run("ByteDeltaDetectsSubtleSingleTileChange", func(t *testing.T) {
		bridge := newFakeBridge()
		bridge.sendActionFn = func(_ context.Context, _ protocol.ActionCommand) (ActionAck, error) {
			return ActionAck{
				OK:           true,
				PostDiffHash: hashA,
				PostBytes:    len(frameA) + 64,
			}, nil
		}
		exec := NewExecutor(Config{
			Bridge: bridge,
			Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
			FrameSnapshot: func() FrameInfo {
				return FrameInfo{FrameID: 11, JPEG: frameA, Decoded: decA}
			},
		})
		res := exec.Execute(context.Background(), protocol.ActionCommand{
			Kind:    protocol.ActionPressKey,
			FrameID: 11,
			Args:    map[string]any{"key": "ArrowRight"},
		})
		if !res.OK || res.VisualChange == nil || !*res.VisualChange || res.Hint != "" {
			t.Fatalf("expected VisualChange=true from JPEG byte delta, got %+v", res)
		}
	})

	// 4. Fallback to PostPHash on non-pointer actions when ack omits PostDiffHash/PostBytes.
	t.Run("PostPHashFallbackOnPressKey", func(t *testing.T) {
		bridge := newFakeBridge()
		bridge.sendActionFn = func(_ context.Context, _ protocol.ActionCommand) (ActionAck, error) {
			return ActionAck{
				OK:        true,
				PostPHash: fmt.Sprintf("%016x", hashA),
			}, nil
		}
		exec := NewExecutor(Config{
			Bridge: bridge,
			Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
			FrameSnapshot: func() FrameInfo {
				return FrameInfo{FrameID: 12, JPEG: frameA, Decoded: decA}
			},
		})
		res := exec.Execute(context.Background(), protocol.ActionCommand{
			Kind:    protocol.ActionPressKey,
			FrameID: 12,
			Args:    map[string]any{"key": "ArrowLeft"},
		})
		if !res.OK || res.VisualChange == nil || *res.VisualChange || res.Hint != noVisualChangeHint {
			t.Fatalf("expected VisualChange=false + Hint from PostPHash fallback, got %+v", res)
		}
	})

	// 5. Fallback to fresher FrameSnapshot pushed during SendAction.
	t.Run("PostActionFrameSnapshotFallback", func(t *testing.T) {
		var curFrame atomic.Pointer[FrameInfo]
		curFrame.Store(&FrameInfo{FrameID: 20, JPEG: frameA, Decoded: decA})

		bridge := newFakeBridge()
		bridge.sendActionFn = func(_ context.Context, _ protocol.ActionCommand) (ActionAck, error) {
			curFrame.Store(&FrameInfo{FrameID: 21, JPEG: frameB, Decoded: decB})
			return ActionAck{OK: true}, nil
		}
		exec := NewExecutor(Config{
			Bridge: bridge,
			Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
			FrameSnapshot: func() FrameInfo {
				return *curFrame.Load()
			},
		})
		res := exec.Execute(context.Background(), protocol.ActionCommand{
			Kind:    protocol.ActionClick,
			FrameID: 20,
			Args:    map[string]any{"x": 400, "y": 400},
		})
		if !res.OK || res.VisualChange == nil || !*res.VisualChange || res.Hint != "" {
			t.Fatalf("expected VisualChange=true from post-action FrameSnapshot, got %+v", res)
		}
	})

	// 6. Non-mutating move action does not set VisualChange or Hint.
	t.Run("MoveDoesNotEmitVisualChange", func(t *testing.T) {
		bridge := newFakeBridge()
		bridge.sendActionFn = func(_ context.Context, _ protocol.ActionCommand) (ActionAck, error) {
			return ActionAck{OK: true, PostDiffHash: hashA, PostBytes: len(frameA)}, nil
		}
		exec := NewExecutor(Config{
			Bridge: bridge,
			Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
			FrameSnapshot: func() FrameInfo {
				return FrameInfo{FrameID: 30, JPEG: frameA, Decoded: decA}
			},
		})
		res := exec.Execute(context.Background(), protocol.ActionCommand{
			Kind:    protocol.ActionMove,
			FrameID: 30,
			Args:    map[string]any{"x": 100, "y": 100},
		})
		if !res.OK || res.VisualChange != nil || res.Hint != "" {
			t.Fatalf("expected VisualChange=nil and empty Hint on move, got %+v", res)
		}
	})
}

func TestOpenURLSafetyAndCaptureClipAckPath(t *testing.T) {
	bridge := newFakeBridge()
	bridge.sendActionFn = func(_ context.Context, cmd protocol.ActionCommand) (ActionAck, error) {
		if cmd.Kind == protocol.ActionCaptureClip {
			return ActionAck{
				OK:       true,
				ClipB64:  "iVBORw0KGgo=",
				ClipPath: "/tmp/adk-computer-use-clip-test.png",
			}, nil
		}
		return ActionAck{OK: true}, nil
	}
	exec := NewExecutor(Config{
		Bridge: bridge,
		Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
	})

	// Unsafe URL must be blocked locally and never reach bridge.
	blocked := exec.Execute(context.Background(), protocol.ActionCommand{
		Kind: protocol.ActionOpenURL,
		Args: map[string]any{"url": "file:///etc/passwd"},
	})
	if blocked.OK || blocked.Status != "blocked" || blocked.Verdict == nil ||
		blocked.Verdict.Tier != protocol.TierBlock {
		t.Fatalf("expected blocked verdict for file:// URL, got %+v", blocked)
	}
	if len(bridge.actions) != 0 {
		t.Fatalf("expected 0 bridge actions for blocked URL, got %d", len(bridge.actions))
	}

	// Safe HTTPS URL commits cleanly.
	okRes := exec.Execute(context.Background(), protocol.ActionCommand{
		Kind: protocol.ActionOpenURL,
		Args: map[string]any{"url": "https://example.com/docs"},
	})
	if !okRes.OK || okRes.Status != "ok" {
		t.Fatalf("expected ok for https:// URL, got %+v", okRes)
	}

	// capture_clip preserves ClipB64 and ClipPath on ActionAck.
	clipRes := exec.Execute(context.Background(), protocol.ActionCommand{
		Kind: protocol.ActionCaptureClip,
		Args: map[string]any{"kind": "screenshot"},
	})
	if !clipRes.OK || clipRes.Ack == nil || clipRes.Ack.ClipPath != "/tmp/adk-computer-use-clip-test.png" ||
		clipRes.Ack.ClipB64 != "iVBORw0KGgo=" {
		t.Fatalf("expected ClipPath and ClipB64 in ack, got %+v", clipRes)
	}
}

func TestMultilineTypeTextRepeatedLinesAndReturnsNotDeduped(t *testing.T) {
	t.Parallel()
	bridge := &fakeBridge{connected: true}
	exec := NewExecutor(Config{
		Bridge: bridge,
		Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
		FrameSnapshot: func() FrameInfo {
			return FrameInfo{FrameID: 12, FocusedApp: "Notes"}
		},
	})

	cmd := protocol.ActionCommand{
		Kind:    protocol.ActionTypeText,
		FrameID: 12,
		Args:    map[string]any{"text": "hello\n\nhello"},
	}
	res := exec.Execute(context.Background(), cmd)
	if !res.OK || res.Status != "ok" {
		t.Fatalf("expected multi-line type_text with repeated line & consecutive returns to succeed, got %+v", res)
	}
	if len(bridge.actions) != 4 {
		t.Fatalf("expected 4 split segments executed, got %d: %+v", len(bridge.actions), bridge.actions)
	}
	if bridge.actions[0].Kind != protocol.ActionTypeText ||
		bridge.actions[1].Kind != protocol.ActionPressKey ||
		bridge.actions[2].Kind != protocol.ActionPressKey ||
		bridge.actions[3].Kind != protocol.ActionTypeText {
		t.Fatalf("unexpected segment sequence: %+v", bridge.actions)
	}

	// Exact duplicate unsplit multi-line type_text within dedupe window MUST still dedupe.
	dup := exec.Execute(context.Background(), cmd)
	if dup.OK || dup.Status != "deduped" {
		t.Fatalf("expected second identical multi-line type_text to be deduped, got %+v", dup)
	}
}

func TestCancelAllUserYieldedPreservesPendingConfirmAndResetsRunaway(t *testing.T) {
	t.Parallel()
	bridge := &fakeBridge{connected: true}
	eng := safety.NewEngine(safety.EngineConfig{ProbeEnabled: false})
	exec := NewExecutor(Config{
		Bridge: bridge,
		Safety: eng,
		FrameSnapshot: func() FrameInfo {
			return FrameInfo{FrameID: 20, FocusedApp: "Mail", TargetLabel: "Delete Account"}
		},
	})

	// Trigger a confirm_required gate via cmd+q.
	res := exec.Execute(context.Background(), protocol.ActionCommand{
		ID:      "act-confirm-yield",
		Kind:    protocol.ActionHotkey,
		FrameID: 20,
		Args:    map[string]any{"keys": []string{"cmd", "q"}},
	})
	if res.Status != "awaiting_user" {
		t.Fatalf("expected awaiting_user, got %+v", res)
	}

	// Moving the mouse toward "Allow once" emits user_yielded -> must NOT cancel pending confirmation!
	exec.CancelAll("user_yielded")
	ids := exec.PendingConfirmIDs()
	if len(ids) != 1 || ids[0] != "act-confirm-yield" {
		t.Fatalf("expected pending confirm preserved across user_yielded, got %v", ids)
	}

	// Physical confirmation must succeed and reset runaway streak.
	confirmed, err := exec.RespondConfirm(context.Background(), "act-confirm-yield", true, true)
	if err != nil || !confirmed.OK {
		t.Fatalf("expected RespondConfirm success, got res=%+v err=%v", confirmed, err)
	}
}

func TestCancelAllAmbientIgnoredPreservesPendingConfirm(t *testing.T) {
	t.Parallel()
	bridge := &fakeBridge{connected: true}
	eng := safety.NewEngine(safety.EngineConfig{ProbeEnabled: false})
	exec := NewExecutor(Config{
		Bridge: bridge,
		Safety: eng,
		FrameSnapshot: func() FrameInfo {
			return FrameInfo{FrameID: 21, FocusedApp: "Mail", TargetLabel: "Quit Mail"}
		},
	})

	res := exec.Execute(context.Background(), protocol.ActionCommand{
		ID:      "act-confirm-ambient",
		Kind:    protocol.ActionHotkey,
		FrameID: 21,
		Args:    map[string]any{"keys": []string{"cmd", "q"}},
	})
	if res.Status != "awaiting_user" {
		t.Fatalf("expected awaiting_user, got %+v", res)
	}

	exec.CancelAll("ambient_ignored")
	ids := exec.PendingConfirmIDs()
	if len(ids) != 1 || ids[0] != "act-confirm-ambient" {
		t.Fatalf("expected pending confirm preserved across ambient_ignored, got %v", ids)
	}

	confirmed, err := exec.RespondConfirm(context.Background(), "act-confirm-ambient", true, true)
	if err != nil || !confirmed.OK {
		t.Fatalf("expected RespondConfirm success after ambient_ignored, got res=%+v err=%v", confirmed, err)
	}
}

func TestPendingConfirmActiveTimerExpiryAndExpiredDenyResolvesHUD(t *testing.T) {
	t.Parallel()
	bridge := newFakeBridge()
	ov := overlays.NewStore()
	eng := safety.NewEngine(safety.EngineConfig{
		ProbeEnabled: true,
		Probe: fakeProbe{fn: func(ctx context.Context, sctx safety.Context) protocol.SafetyVerdict {
			return protocol.SafetyVerdict{
				Tier:   protocol.TierConfirmRequired,
				Reason: "needs physical approval",
				Source: protocol.SourceDecisionsAPI,
			}
		}},
	})

	type resolvedEv struct {
		id      string
		outcome safety.GateOutcome
	}
	resolvedCh := make(chan resolvedEv, 8)
	exec := NewExecutor(Config{
		Bridge:        bridge,
		Safety:        eng,
		Overlays:      ov,
		ConfirmExpiry: 60 * time.Millisecond,
		OnSafetyResolved: func(actionID string, decision safety.GateOutcome) {
			resolvedCh <- resolvedEv{id: actionID, outcome: decision}
		},
	})

	res := exec.Execute(context.Background(), protocol.ActionCommand{
		ID:      "act-auto-expire",
		Kind:    protocol.ActionClick,
		FrameID: 1,
		Args:    map[string]any{"x": 300, "y": 300},
	})
	if res.Status != "awaiting_user" {
		t.Fatalf("expected awaiting_user, got %+v", res)
	}

	// Active timer must auto-expire without any polling call and emit OutcomeTimeout.
	select {
	case ev := <-resolvedCh:
		if ev.id != "act-auto-expire" || ev.outcome != safety.OutcomeTimeout {
			t.Fatalf("unexpected resolved event: %+v", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for active pendingConfirm expiry timer")
	}
	if ids := exec.PendingConfirmIDs(); len(ids) != 0 {
		t.Fatalf("expected pendingConfirms empty after timer expiry, got %v", ids)
	}
	snap := ov.Snapshot()
	if snap.Cursor != nil && snap.Cursor.Visible {
		t.Fatal("expected ghost cursor hidden after confirm timeout")
	}

	// Clicking Deny on an already-expired/missing confirm must still emit safety_resolved so HUD clears.
	denyRes, err := exec.RespondConfirm(context.Background(), "act-auto-expire", false, false)
	if err != nil || denyRes.OK || denyRes.Status != "error" {
		t.Fatalf("expected error result on expired deny, got res=%+v err=%v", denyRes, err)
	}
	select {
	case ev := <-resolvedCh:
		if ev.id != "act-auto-expire" || ev.outcome != safety.OutcomeCancelled {
			t.Fatalf("expected OutcomeCancelled on expired deny, got %+v", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("expected safety_resolved emitted when denying expired confirm")
	}
}

func TestOverlapCropDHashWithSafetyAndSkipSecondCaptureOnTierSafe(t *testing.T) {
	t.Parallel()
	frameA := makePatternJPEG(t, false)
	hashA, err := vision.CropDHash(frameA, 500, 500, 128)
	if err != nil {
		t.Fatalf("CropDHash: %v", err)
	}

	// 1a. When bridge supports commit-time verify_crop_phash AND frame.Decoded != nil,
	// TierSafe computes initialDHash locally (~2us) with 0 CaptureFreshCropDHash round-trips
	// and forwards initialDHash in cmd.VerifyCropPHash.
	var localDHashCalls atomic.Int32
	var sawProbePHash atomic.Value
	bridgeLocal := newFakeBridge()
	bridgeLocal.supportsCommitVerify = true
	bridgeLocal.freshDHashFn = func(ctx context.Context, x, y int) (string, error) {
		localDHashCalls.Add(1)
		return hashA, nil
	}
	engLocal := safety.NewEngine(safety.EngineConfig{
		ProbeEnabled: true,
		Probe: fakeProbe{fn: func(ctx context.Context, sctx safety.Context) protocol.SafetyVerdict {
			sawProbePHash.Store(sctx.CropPHash)
			return protocol.SafetyVerdict{
				Tier:   protocol.TierSafe,
				Reason: "safe click",
				Source: protocol.SourceDecisionsAPI,
			}
		}},
	})
	execLocal := NewExecutor(Config{
		Bridge: bridgeLocal,
		Safety: engLocal,
		FrameSnapshot: func() FrameInfo {
			return FrameInfo{FrameID: 1, JPEG: frameA, Decoded: vision.NewDecodedFrame(frameA)}
		},
	})
	resLocal := execLocal.Execute(context.Background(), protocol.ActionCommand{
		Kind:    protocol.ActionClick,
		FrameID: 1,
		Args:    map[string]any{"x": 500, "y": 500},
	})
	if !resLocal.OK || resLocal.Status != "ok" {
		t.Fatalf("expected ok click with local decoded frame, got %+v", resLocal)
	}
	if got, _ := sawProbePHash.Load().(string); got != hashA {
		t.Fatalf("expected safety probe CropPHash=%q from decoded frame, got %q", hashA, got)
	}
	if got := localDHashCalls.Load(); got != 0 {
		t.Fatalf(
			"expected 0 CaptureFreshCropDHash calls when SupportsCommitCropVerify && frame.Decoded != nil, got %d",
			got,
		)
	}
	if len(bridgeLocal.actions) != 1 || bridgeLocal.actions[0].VerifyCropPHash != hashA {
		t.Fatalf("expected SendAction to carry VerifyCropPHash=%q, got %+v", hashA, bridgeLocal.actions)
	}

	// 1b. When frame.Decoded == nil, fall back to CaptureFreshCropDHash running
	// concurrently with safety.Evaluate and strictly before SendPreMove.
	dhashStarted := make(chan struct{})
	probeStarted := make(chan struct{})
	releaseDHash := make(chan struct{})
	var dhashFinished atomic.Bool
	var preMoveSawDHashDone atomic.Bool
	var dhashCalls atomic.Int32

	bridge := newFakeBridge()
	bridge.supportsCommitVerify = true
	bridge.freshDHashFn = func(ctx context.Context, x, y int) (string, error) {
		if dhashCalls.Add(1) == 1 {
			close(dhashStarted)
			<-releaseDHash
			dhashFinished.Store(true)
		}
		return hashA, nil
	}
	bridge.preMoveFn = func(ctx context.Context, x, y int, speed protocol.ActionSpeed) error {
		preMoveSawDHashDone.Store(dhashFinished.Load())
		return nil
	}

	eng := safety.NewEngine(safety.EngineConfig{
		ProbeEnabled: true,
		Probe: fakeProbe{fn: func(ctx context.Context, sctx safety.Context) protocol.SafetyVerdict {
			close(probeStarted)
			<-releaseDHash
			return protocol.SafetyVerdict{
				Tier:   protocol.TierSafe,
				Reason: "safe click",
				Source: protocol.SourceDecisionsAPI,
			}
		}},
	})

	exec := NewExecutor(Config{
		Bridge: bridge,
		Safety: eng,
		FrameSnapshot: func() FrameInfo {
			return FrameInfo{FrameID: 1, JPEG: frameA}
		},
	})

	done := make(chan Result, 1)
	go func() {
		done <- exec.Execute(context.Background(), protocol.ActionCommand{
			Kind:    protocol.ActionClick,
			FrameID: 1,
			Args:    map[string]any{"x": 500, "y": 500},
		})
	}()

	select {
	case <-dhashStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("CaptureFreshCropDHash did not start concurrently")
	}
	select {
	case <-probeStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("safety.Evaluate did not start concurrently with CaptureFreshCropDHash")
	}
	close(releaseDHash)

	res := <-done
	if !res.OK || res.Status != "ok" {
		t.Fatalf("expected ok click, got %+v", res)
	}
	if !preMoveSawDHashDone.Load() {
		t.Fatal("expected SendPreMove to run strictly after CaptureFreshCropDHash completes")
	}
	if got := dhashCalls.Load(); got != 1 {
		t.Fatalf("expected exactly 1 CaptureFreshCropDHash call on TierSafe when frame.Decoded == nil, got %d", got)
	}
	if len(bridge.actions) != 1 || bridge.actions[0].VerifyCropPHash != hashA {
		t.Fatalf("expected SendAction to carry VerifyCropPHash=%q, got %+v", hashA, bridge.actions)
	}

	// 2. TierReviewPause computes initialDHash locally when Decoded != nil and MUST
	// perform the fresh CaptureFreshCropDHash after countdown (1 host call).
	bridgeRP := newFakeBridge()
	bridgeRP.supportsCommitVerify = true
	var rpCalls atomic.Int32
	bridgeRP.freshDHashFn = func(ctx context.Context, x, y int) (string, error) {
		rpCalls.Add(1)
		return hashA, nil
	}
	engRP := safety.NewEngine(safety.EngineConfig{
		ProbeEnabled: true,
		ReviewPauseS: 0.02,
		Probe: fakeProbe{fn: func(ctx context.Context, sctx safety.Context) protocol.SafetyVerdict {
			return protocol.SafetyVerdict{
				Tier:       protocol.TierReviewPause,
				Reason:     "review pause click",
				Source:     protocol.SourceDecisionsAPI,
				CountdownS: 0.02,
			}
		}},
	})
	execRP := NewExecutor(Config{
		Bridge: bridgeRP,
		Safety: engRP,
		FrameSnapshot: func() FrameInfo {
			return FrameInfo{FrameID: 2, JPEG: frameA, Decoded: vision.NewDecodedFrame(frameA)}
		},
	})
	resRP := execRP.Execute(context.Background(), protocol.ActionCommand{
		Kind:    protocol.ActionClick,
		FrameID: 2,
		Args:    map[string]any{"x": 500, "y": 500},
	})
	if !resRP.OK || resRP.Status != "ok" {
		t.Fatalf("expected ok review_pause click, got %+v", resRP)
	}
	if got := rpCalls.Load(); got != 1 {
		t.Fatalf(
			"expected 1 post-countdown CaptureFreshCropDHash call on TierReviewPause with local decoded frame, got %d",
			got,
		)
	}

	// 3. TierConfirmRequired MUST perform fresh CaptureFreshCropDHash on confirm commit.
	bridgeCF := newFakeBridge()
	bridgeCF.supportsCommitVerify = true
	var cfCalls atomic.Int32
	bridgeCF.freshDHashFn = func(ctx context.Context, x, y int) (string, error) {
		cfCalls.Add(1)
		return hashA, nil
	}
	engCF := safety.NewEngine(safety.EngineConfig{
		ProbeEnabled: true,
		Probe: fakeProbe{fn: func(ctx context.Context, sctx safety.Context) protocol.SafetyVerdict {
			return protocol.SafetyVerdict{
				Tier:   protocol.TierConfirmRequired,
				Reason: "confirm click",
				Source: protocol.SourceDecisionsAPI,
			}
		}},
	})
	var cfFrameID atomic.Int64
	cfFrameID.Store(3)
	execCF := NewExecutor(Config{
		Bridge: bridgeCF,
		Safety: engCF,
		FrameSnapshot: func() FrameInfo {
			return FrameInfo{FrameID: cfFrameID.Load(), JPEG: frameA, Decoded: vision.NewDecodedFrame(frameA)}
		},
	})
	resCF := execCF.Execute(context.Background(), protocol.ActionCommand{
		ID:      "act-cf-dhash",
		Kind:    protocol.ActionClick,
		FrameID: 3,
		Args:    map[string]any{"x": 500, "y": 500},
	})
	if resCF.Status != "awaiting_user" {
		t.Fatalf("expected awaiting_user, got %+v", resCF)
	}
	if got := cfCalls.Load(); got != 0 {
		t.Fatalf("expected 0 CaptureFreshCropDHash before confirm with local decoded frame, got %d", got)
	}
	cfFrameID.Store(4)
	confRes, err := execCF.RespondConfirm(context.Background(), "act-cf-dhash", true, true)
	if err != nil || !confRes.OK {
		t.Fatalf("RespondConfirm: res=%+v err=%v", confRes, err)
	}
	if got := cfCalls.Load(); got != 1 {
		t.Fatalf("expected 1 CaptureFreshCropDHash call after TierConfirmRequired commit, got %d", got)
	}
}

func makeSolidButtonJPEG(t *testing.T, w, h int, patchRect image.Rectangle, patchColor color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	bg := color.RGBA{R: 32, G: 64, B: 180, A: 255}
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, bg)
		}
	}
	if !patchRect.Empty() {
		for y := patchRect.Min.Y; y < patchRect.Max.Y && y < h; y++ {
			for x := patchRect.Min.X; x < patchRect.Max.X && x < w; x++ {
				if x >= 0 && y >= 0 {
					img.SetRGBA(x, y, patchColor)
				}
			}
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 92}); err != nil {
		t.Fatalf("encode solid button jpeg: %v", err)
	}
	return buf.Bytes()
}

func TestLazyPostActionDoubleSample(t *testing.T) {
	frameA := makePatternJPEG(t, false)
	frameB := makePatternJPEG(t, true)
	decA := vision.NewDecodedFrame(frameA)
	decB := vision.NewDecodedFrame(frameB)
	hashA, err := decA.FrameDiffHash()
	if err != nil {
		t.Fatalf("FrameDiffHash(A): %v", err)
	}
	hashB, err := decB.FrameDiffHash()
	if err != nil {
		t.Fatalf("FrameDiffHash(B): %v", err)
	}

	// 1. Fast UI update (changed on first sample): adds 0ms wait.
	t.Run("FastUpdateZeroExtraDelay", func(t *testing.T) {
		bridge := newFakeBridge()
		bridge.sendActionFn = func(_ context.Context, _ protocol.ActionCommand) (ActionAck, error) {
			return ActionAck{OK: true, PostDiffHash: hashB, PostBytes: len(frameB)}, nil
		}
		exec := NewExecutor(Config{
			Bridge: bridge,
			Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
			FrameSnapshot: func() FrameInfo {
				return FrameInfo{FrameID: 1, JPEG: frameA, Decoded: decA}
			},
		})
		start := time.Now()
		res := exec.Execute(context.Background(), protocol.ActionCommand{
			Kind:    protocol.ActionClick,
			FrameID: 1,
			Args:    map[string]any{"x": 200, "y": 200},
		})
		elapsed := time.Since(start)
		if !res.OK || res.VisualChange == nil || !*res.VisualChange {
			t.Fatalf("expected VisualChange=true, got %+v", res)
		}
		if elapsed >= 80*time.Millisecond {
			t.Fatalf("expected 0ms retry wait on immediate change, took %v", elapsed)
		}
	})

	// 2. Slow/animated UI: first sample unchanged, frame updates 35ms later -> active poll detects change and exits promptly!
	t.Run("SlowAnimationDetectedOnSecondSample", func(t *testing.T) {
		var cur atomic.Pointer[FrameInfo]
		cur.Store(&FrameInfo{FrameID: 10, JPEG: frameA, Decoded: decA})

		bridge := newFakeBridge()
		bridge.sendActionFn = func(_ context.Context, _ protocol.ActionCommand) (ActionAck, error) {
			go func() {
				time.Sleep(35 * time.Millisecond)
				cur.Store(&FrameInfo{FrameID: 11, JPEG: frameB, Decoded: decB})
			}()
			// First post-action sample in ack is still unchanged.
			return ActionAck{OK: true, PostDiffHash: hashA, PostBytes: len(frameA)}, nil
		}
		exec := NewExecutor(Config{
			Bridge: bridge,
			Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
			FrameSnapshot: func() FrameInfo {
				return *cur.Load()
			},
		})
		start := time.Now()
		res := exec.Execute(context.Background(), protocol.ActionCommand{
			Kind:    protocol.ActionClick,
			FrameID: 10,
			Args:    map[string]any{"x": 300, "y": 300},
		})
		elapsed := time.Since(start)
		if !res.OK || res.VisualChange == nil || !*res.VisualChange {
			t.Fatalf("expected active poll to detect visual change, got %+v", res)
		}
		if res.Hint != "" {
			t.Fatalf("expected empty hint when active poll detects change, got %q", res.Hint)
		}
		if elapsed < 30*time.Millisecond || elapsed >= 200*time.Millisecond {
			t.Fatalf("expected active poll to exit immediately once 35ms frame arrived, took %v", elapsed)
		}
	})

	// 3. Context cancellation interrupts the 120ms retry wait immediately.
	t.Run("RespectsContextCancellationDuringRetryWait", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		bridge := newFakeBridge()
		bridge.sendActionFn = func(_ context.Context, _ protocol.ActionCommand) (ActionAck, error) {
			go func() {
				time.Sleep(25 * time.Millisecond)
				cancel()
			}()
			return ActionAck{OK: true, PostDiffHash: hashA, PostBytes: len(frameA)}, nil
		}
		exec := NewExecutor(Config{
			Bridge:               bridge,
			Safety:               safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
			PostActionRetryDelay: 2 * time.Second,
			FrameSnapshot: func() FrameInfo {
				return FrameInfo{FrameID: 20, JPEG: frameA, Decoded: decA}
			},
		})
		start := time.Now()
		res := exec.Execute(ctx, protocol.ActionCommand{
			Kind:    protocol.ActionClick,
			FrameID: 20,
			Args:    map[string]any{"x": 400, "y": 400},
		})
		elapsed := time.Since(start)
		if !res.OK || res.VisualChange == nil || *res.VisualChange {
			t.Fatalf("expected committed ok with VisualChange=false on cancelled retry wait, got %+v", res)
		}
		if elapsed > 300*time.Millisecond {
			t.Fatalf("expected retry wait to abort promptly on ctx.Done(), took %v", elapsed)
		}
	})
}

func TestNoEffectRepeatCircuitBreaker(t *testing.T) {
	frameA := makePatternJPEG(t, false)
	frameB := makePatternJPEG(t, true)
	decA := vision.NewDecodedFrame(frameA)
	decB := vision.NewDecodedFrame(frameB)
	hashA, err := decA.FrameDiffHash()
	if err != nil {
		t.Fatalf("FrameDiffHash(A): %v", err)
	}
	hashB, err := decB.FrameDiffHash()
	if err != nil {
		t.Fatalf("FrameDiffHash(B): %v", err)
	}

	var nextHash atomic.Uint64
	var nextBytes atomic.Int64
	nextHash.Store(hashA)
	nextBytes.Store(int64(len(frameA)))

	bridge := newFakeBridge()
	bridge.sendActionFn = func(_ context.Context, _ protocol.ActionCommand) (ActionAck, error) {
		return ActionAck{
			OK:           true,
			PostDiffHash: nextHash.Load(),
			PostBytes:    int(nextBytes.Load()),
		}, nil
	}
	exec := NewExecutor(Config{
		Bridge:               bridge,
		Safety:               safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
		PostActionRetryDelay: 5 * time.Millisecond,
		FrameSnapshot: func() FrameInfo {
			return FrameInfo{FrameID: 1, JPEG: frameA, Decoded: decA}
		},
	})

	// 1. First click at (200, 200) has no visual effect.
	r1 := exec.Execute(context.Background(), protocol.ActionCommand{
		Kind:    protocol.ActionClick,
		FrameID: 1,
		Args:    map[string]any{"x": 200, "y": 200},
	})
	if !r1.OK || r1.VisualChange == nil || *r1.VisualChange {
		t.Fatalf("expected first click ok with visual_change=false, got %+v", r1)
	}

	// 2. Consecutive click at (201, 199) (same 5-unit bucket 40,40) on a new FrameID is blocked!
	r2 := exec.Execute(context.Background(), protocol.ActionCommand{
		Kind:    protocol.ActionClick,
		FrameID: 2,
		Args:    map[string]any{"x": 201, "y": 199},
	})
	if r2.OK || r2.Status != "blocked" {
		t.Fatalf("expected repeated no-effect click to be blocked, got %+v", r2)
	}
	if r2.Hint != repeatedNoEffectHint {
		t.Fatalf("expected hint %q, got %q", repeatedNoEffectHint, r2.Hint)
	}
	if len(bridge.actions) != 1 {
		t.Fatalf("expected blocked repeat never to hit bridge, got %d bridge actions", len(bridge.actions))
	}

	// 3. ResetNoEffect clears the circuit breaker so the same click is permitted again.
	exec.ResetNoEffect()
	r3 := exec.Execute(context.Background(), protocol.ActionCommand{
		Kind:    protocol.ActionClick,
		FrameID: 3,
		Args:    map[string]any{"x": 200, "y": 200},
	})
	if !r3.OK || r3.Status != "ok" {
		t.Fatalf("expected click after ResetNoEffect to succeed, got %+v", r3)
	}

	// 4. Intervening visual change clears the circuit breaker.
	nextHash.Store(hashB)
	nextBytes.Store(int64(len(frameB)))
	rOther := exec.Execute(context.Background(), protocol.ActionCommand{
		Kind:    protocol.ActionClick,
		FrameID: 4,
		Args:    map[string]any{"x": 500, "y": 500},
	})
	if !rOther.OK || rOther.VisualChange == nil || !*rOther.VisualChange {
		t.Fatalf("expected intervening click to succeed with visual change, got %+v", rOther)
	}
	rRetry := exec.Execute(context.Background(), protocol.ActionCommand{
		Kind:    protocol.ActionClick,
		FrameID: 5,
		Args:    map[string]any{"x": 200, "y": 200},
	})
	if !rRetry.OK {
		t.Fatalf("expected original click allowed after intervening visual change, got %+v", rRetry)
	}

	// 5. Key action no-effect repeat blocked, then cleared by CancelAll.
	nextHash.Store(hashA)
	nextBytes.Store(int64(len(frameA)))
	rk1 := exec.Execute(context.Background(), protocol.ActionCommand{
		Kind:    protocol.ActionPressKey,
		FrameID: 6,
		Args:    map[string]any{"key": "ArrowDown"},
	})
	if !rk1.OK || rk1.VisualChange == nil || *rk1.VisualChange {
		t.Fatalf("expected press_key ok with visual_change=false, got %+v", rk1)
	}
	rk2 := exec.Execute(context.Background(), protocol.ActionCommand{
		Kind:    protocol.ActionPressKey,
		FrameID: 7,
		Args:    map[string]any{"key": "arrowdown"},
	})
	if rk2.OK || rk2.Status != "blocked" {
		t.Fatalf("expected repeated no-effect press_key to be blocked, got %+v", rk2)
	}
	exec.CancelAll("user_turn")
	rk3 := exec.Execute(context.Background(), protocol.ActionCommand{
		Kind:    protocol.ActionPressKey,
		FrameID: 8,
		Args:    map[string]any{"key": "ArrowDown"},
	})
	if !rk3.OK {
		t.Fatalf("expected press_key allowed after CancelAll, got %+v", rk3)
	}
}

func TestConfirmRequiredPixelDiffAntiStaleCheck(t *testing.T) {
	// 400x300 uniform blue button with subtle edits near center (200, 150).
	frameBase := makeSolidButtonJPEG(t, 400, 300, image.Rectangle{}, color.RGBA{})
	// Tiny blinking caret (2x12 = 24 pixels <= 78 limit for 240x108 crop) -> must be tolerated!
	frameCaret := makeSolidButtonJPEG(
		t,
		400,
		300,
		image.Rect(199, 144, 201, 156),
		color.RGBA{R: 255, G: 255, B: 255, A: 255},
	)
	// Price/word edit inside button (30x12 = 360 pixels > 78 limit) -> must abort as screen_changed!
	framePriceEdit := makeSolidButtonJPEG(
		t,
		400,
		300,
		image.Rect(185, 144, 215, 156),
		color.RGBA{R: 255, G: 255, B: 255, A: 255},
	)

	hashBase, err := vision.CropDHash(frameBase, 500, 500, 128)
	if err != nil {
		t.Fatalf("CropDHash: %v", err)
	}

	makeConfirmExecutor := func(curFrame *atomic.Pointer[FrameInfo], bridge *fakeBridge) *Executor {
		eng := safety.NewEngine(safety.EngineConfig{
			ProbeEnabled: true,
			Probe: fakeProbe{fn: func(_ context.Context, _ safety.Context) protocol.SafetyVerdict {
				return protocol.SafetyVerdict{
					Tier:   protocol.TierConfirmRequired,
					Reason: "confirm payment click",
					Source: protocol.SourceDecisionsAPI,
				}
			}},
		})
		return NewExecutor(Config{
			Bridge: bridge,
			Safety: eng,
			FrameSnapshot: func() FrameInfo {
				return *curFrame.Load()
			},
		})
	}

	// 1. Blinking caret within 0.3% pixel budget is tolerated.
	t.Run("ToleratesTinyBlinkingCaret", func(t *testing.T) {
		var cur atomic.Pointer[FrameInfo]
		cur.Store(&FrameInfo{FrameID: 1, JPEG: frameBase, Decoded: vision.NewDecodedFrame(frameBase)})
		bridge := newFakeBridge()
		bridge.freshDHashFn = func(_ context.Context, _, _ int) (string, error) {
			return hashBase, nil
		}
		exec := makeConfirmExecutor(&cur, bridge)

		res := exec.Execute(context.Background(), protocol.ActionCommand{
			ID:      "act-caret",
			Kind:    protocol.ActionClick,
			FrameID: 1,
			Args:    map[string]any{"x": 500, "y": 500},
		})
		if res.Status != "awaiting_user" {
			t.Fatalf("expected awaiting_user, got %+v", res)
		}
		cur.Store(&FrameInfo{FrameID: 2, JPEG: frameCaret, Decoded: vision.NewDecodedFrame(frameCaret)})

		commitRes, err := exec.RespondConfirm(context.Background(), "act-caret", true, true)
		if err != nil || !commitRes.OK || commitRes.Status != "ok" {
			t.Fatalf("expected tiny caret change to be tolerated, got res=%+v err=%v", commitRes, err)
		}
		if len(bridge.actions) != 1 {
			t.Fatalf("expected 1 committed action, got %d", len(bridge.actions))
		}
	})

	// 2. Subtle single-word/price edit inside uniform button aborts even when coarse dHash matches!
	t.Run("CatchesSubtleButtonEditEvenWhenDHashMatches", func(t *testing.T) {
		var cur atomic.Pointer[FrameInfo]
		cur.Store(&FrameInfo{FrameID: 1, JPEG: frameBase, Decoded: vision.NewDecodedFrame(frameBase)})
		bridge := newFakeBridge()
		// Host returns identical coarse dHash so only the RGB pixel-diff check can catch it.
		bridge.freshDHashFn = func(_ context.Context, _, _ int) (string, error) {
			return hashBase, nil
		}
		exec := makeConfirmExecutor(&cur, bridge)

		res := exec.Execute(context.Background(), protocol.ActionCommand{
			ID:      "act-price",
			Kind:    protocol.ActionClick,
			FrameID: 1,
			Args:    map[string]any{"x": 500, "y": 500},
		})
		if res.Status != "awaiting_user" {
			t.Fatalf("expected awaiting_user, got %+v", res)
		}
		cur.Store(&FrameInfo{FrameID: 2, JPEG: framePriceEdit, Decoded: vision.NewDecodedFrame(framePriceEdit)})

		commitRes, err := exec.RespondConfirm(context.Background(), "act-price", true, true)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if commitRes.OK || commitRes.Status != "screen_changed" {
			t.Fatalf("expected screen_changed on subtle button edit, got %+v", commitRes)
		}
		if len(bridge.actions) != 0 {
			t.Fatalf("expected 0 committed actions on pixel-diff mismatch, got %d", len(bridge.actions))
		}
	})
}

func TestConfirmRequiredTargetCropPreviewAndCrosshair(t *testing.T) {
	frame := makeSolidButtonJPEG(t, 640, 480, image.Rect(300, 220, 340, 260), color.RGBA{R: 255, G: 200, B: 0, A: 255})

	var gotVerdict atomic.Pointer[protocol.SafetyVerdict]
	bridge := newFakeBridge()
	eng := safety.NewEngine(safety.EngineConfig{
		ProbeEnabled: true,
		Probe: fakeProbe{fn: func(_ context.Context, _ safety.Context) protocol.SafetyVerdict {
			return protocol.SafetyVerdict{
				Tier:   protocol.TierConfirmRequired,
				Reason: "confirm sensitive click",
				Source: protocol.SourceDecisionsAPI,
			}
		}},
	})
	exec := NewExecutor(Config{
		Bridge: bridge,
		Safety: eng,
		FrameSnapshot: func() FrameInfo {
			return FrameInfo{FrameID: 1, JPEG: frame, Decoded: vision.NewDecodedFrame(frame)}
		},
		OnSafetyEvent: func(v protocol.SafetyVerdict, _ *protocol.ActionCommand) {
			cp := v
			gotVerdict.Store(&cp)
		},
	})

	// 1. Center click (500, 500) -> 240x108 JPEG crop centered with crosshair at (50%, 50%).
	res := exec.Execute(context.Background(), protocol.ActionCommand{
		ID:      "act-center-crop",
		Kind:    protocol.ActionClick,
		FrameID: 1,
		Args:    map[string]any{"x": 500, "y": 500},
	})
	if res.Status != "awaiting_user" || res.Verdict == nil {
		t.Fatalf("expected awaiting_user with verdict, got %+v", res)
	}
	v := gotVerdict.Load()
	if v == nil || v.TargetCropB64 == "" {
		t.Fatalf("expected TargetCropB64 on emitted confirm verdict, got %+v", v)
	}
	if res.Verdict.TargetCropB64 != v.TargetCropB64 {
		t.Fatalf("expected Result.Verdict.TargetCropB64 to match emitted verdict")
	}
	rawJPEG, err := base64.StdEncoding.DecodeString(v.TargetCropB64)
	if err != nil {
		t.Fatalf("decode TargetCropB64: %v", err)
	}
	cropImg, err := jpeg.Decode(bytes.NewReader(rawJPEG))
	if err != nil {
		t.Fatalf("decode preview JPEG: %v", err)
	}
	if cropImg.Bounds().Dx() != 240 || cropImg.Bounds().Dy() != 108 {
		t.Fatalf("expected 240x108 preview crop, got %dx%d", cropImg.Bounds().Dx(), cropImg.Bounds().Dy())
	}
	if v.TargetCropX != 50 || v.TargetCropY != 50 {
		t.Fatalf("expected center crosshair (50, 50), got (%d, %d)", v.TargetCropX, v.TargetCropY)
	}

	// 2. Top-left edge click (20, 20) -> crop clamped to frame bounds, crosshair near top-left.
	resCorner := exec.Execute(context.Background(), protocol.ActionCommand{
		ID:      "act-corner-crop",
		Kind:    protocol.ActionClick,
		FrameID: 1,
		Args:    map[string]any{"x": 20, "y": 20},
	})
	if resCorner.Status != "awaiting_user" || resCorner.Verdict == nil {
		t.Fatalf("expected awaiting_user for corner click, got %+v", resCorner)
	}
	if resCorner.Verdict.TargetCropB64 == "" {
		t.Fatal("expected TargetCropB64 on corner click")
	}
	// On 640x480: x=20/1000*640=13px inside 240px crop -> ~5%; y=20/1000*480=10px inside 108px crop -> ~9%.
	if resCorner.Verdict.TargetCropX < 3 || resCorner.Verdict.TargetCropX > 8 || resCorner.Verdict.TargetCropY < 7 ||
		resCorner.Verdict.TargetCropY > 12 {
		t.Fatalf(
			"unexpected corner crosshair coords: (%d, %d)",
			resCorner.Verdict.TargetCropX,
			resCorner.Verdict.TargetCropY,
		)
	}

	// 3. Non-pointer confirm_required (hotkey cmd+q) must omit TargetCropB64.
	resHotkey := exec.Execute(context.Background(), protocol.ActionCommand{
		ID:      "act-hotkey-nocrop",
		Kind:    protocol.ActionHotkey,
		FrameID: 1,
		Args:    map[string]any{"keys": []string{"cmd", "q"}},
	})
	if resHotkey.Status != "awaiting_user" || resHotkey.Verdict == nil {
		t.Fatalf("expected awaiting_user for cmd+q, got %+v", resHotkey)
	}
	if resHotkey.Verdict.TargetCropB64 != "" {
		t.Fatalf(
			"expected empty TargetCropB64 for non-pointer hotkey, got %d bytes",
			len(resHotkey.Verdict.TargetCropB64),
		)
	}
}

func TestReviewPauseRecordsAuditBeforeAwait(t *testing.T) {
	t.Parallel()
	dbPath := filepath.Join(t.TempDir(), "review_pause_audit.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = st.Close() }()

	bridge := newFakeBridge()
	ctrl := safety.NewReviewPauseController(3 * time.Second)
	eng := safety.NewEngine(safety.EngineConfig{
		ProbeEnabled: true,
		ReviewPauseS: 3.0,
		Probe: fakeProbe{fn: func(_ context.Context, _ safety.Context) protocol.SafetyVerdict {
			return protocol.SafetyVerdict{
				Tier:       protocol.TierReviewPause,
				Reason:     "external send button",
				Source:     protocol.SourceDecisionsAPI,
				CountdownS: 3.0,
				Summary:    "Click Send Email",
			}
		}},
	})

	exec := NewExecutor(Config{
		Bridge:     bridge,
		Safety:     eng,
		Controller: ctrl,
		Store:      st,
	})

	resCh := make(chan Result, 1)
	go func() {
		resCh <- exec.Execute(context.Background(), protocol.ActionCommand{
			ID:      "act-rp-audit",
			Kind:    protocol.ActionClick,
			FrameID: 1,
			Args:    map[string]any{"x": 750, "y": 820},
		})
	}()

	// Poll audit log BEFORE the 3s countdown elapses: action_review_pause must be recorded immediately.
	deadline := time.Now().Add(time.Second)
	var found *store.AuditEntry
	for time.Now().Before(deadline) {
		entries, listErr := st.ListAudit(20, 0)
		if listErr != nil {
			t.Fatalf("ListAudit: %v", listErr)
		}
		for i := range entries {
			if entries[i].Kind == "action_review_pause" {
				found = &entries[i]
				break
			}
		}
		if found != nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if found == nil {
		t.Fatal("expected action_review_pause audit entry recorded before AwaitReviewPause completes")
	}
	if found.Summary != "Click Send Email" {
		t.Fatalf("expected summary %q, got %q", "Click Send Email", found.Summary)
	}
	if got := found.Detail["action_id"]; got != "act-rp-audit" {
		t.Fatalf("expected action_id act-rp-audit, got %v", got)
	}
	if got := found.Detail["tier"]; got != string(protocol.TierReviewPause) {
		t.Fatalf("expected tier review_pause, got %v", got)
	}
	if got := found.Detail["source"]; got != string(protocol.SourceDecisionsAPI) {
		t.Fatalf("expected source decisions_api, got %v", got)
	}
	if got := found.Detail["reason"]; got != "external send button" {
		t.Fatalf("expected reason %q, got %v", "external send button", got)
	}
	if got, ok := found.Detail["countdown_s"].(float64); !ok || got != 3.0 {
		t.Fatalf("expected countdown_s=3.0, got %#v", found.Detail["countdown_s"])
	}

	// Cancel during the countdown so the action never commits.
	exec.CancelAll("test_stop")
	res := <-resCh
	if res.OK || res.Status != "cancelled" {
		t.Fatalf("expected cancelled review_pause, got %+v", res)
	}
	if len(bridge.actions) != 0 {
		t.Fatalf("expected 0 committed actions after cancel, got %d", len(bridge.actions))
	}
}

func TestExecutorSafetyChecksDisabledByDefaultToggleAndReenable(t *testing.T) {
	t.Parallel()
	bridge := newFakeBridge()
	eng := safety.NewEngine(safety.EngineConfig{
		ProbeEnabled:   false,
		ChecksDisabled: true,
	})
	exec := NewExecutor(Config{
		Bridge: bridge,
		Safety: eng,
		FrameSnapshot: func() FrameInfo {
			return FrameInfo{FrameID: 1, FocusedApp: "Slack"}
		},
	})

	// With safety checks off, cmd+q executes immediately with zero confirmation popup.
	resOff := exec.Execute(context.Background(), protocol.ActionCommand{
		ID:      "act-quit-off",
		Kind:    protocol.ActionHotkey,
		FrameID: 1,
		Args:    map[string]any{"keys": []string{"cmd", "q"}},
	})
	if !resOff.OK || resOff.Status != "ok" {
		t.Fatalf("expected immediate ok when safety checks disabled, got %+v", resOff)
	}
	if len(bridge.actions) != 1 {
		t.Fatalf("expected 1 committed action while safety off, got %d", len(bridge.actions))
	}

	// Re-enabling safety checks immediately restores confirm_required gating.
	eng.SetChecksEnabled(true)
	resOn := exec.Execute(context.Background(), protocol.ActionCommand{
		ID:      "act-quit-on",
		Kind:    protocol.ActionHotkey,
		FrameID: 2,
		Args:    map[string]any{"keys": []string{"cmd", "q"}},
	})
	if resOn.OK || resOn.Status != "awaiting_user" {
		t.Fatalf("expected awaiting_user once safety checks re-enabled, got %+v", resOn)
	}
	if len(bridge.actions) != 1 {
		t.Fatalf("expected cmd+q gated when safety on, got %d committed actions", len(bridge.actions))
	}
}

func TestExecutorSkipsPreMoveAndCropDHashWhenSafetyDisabled(t *testing.T) {
	t.Parallel()
	jpegBytes := makePatternJPEG(t, false)
	bridge := newFakeBridge()
	var dhashCalls atomic.Int32
	bridge.freshDHashFn = func(_ context.Context, _, _ int) (string, error) {
		dhashCalls.Add(1)
		return "0123456789abcdef", nil
	}

	eng := safety.NewEngine(safety.EngineConfig{
		ProbeEnabled:   false,
		ChecksDisabled: true,
	})
	exec := NewExecutor(Config{
		Bridge: bridge,
		Safety: eng,
		FrameSnapshot: func() FrameInfo {
			return FrameInfo{
				FrameID:    10,
				JPEG:       jpegBytes,
				FocusedApp: "Chrome",
			}
		},
	})

	pointerCmds := []protocol.ActionCommand{
		{ID: "fast-click", Kind: protocol.ActionClick, FrameID: 10, Args: map[string]any{"x": 400, "y": 300}},
		{ID: "fast-dbl", Kind: protocol.ActionDoubleClick, FrameID: 11, Args: map[string]any{"x": 420, "y": 310}},
		{ID: "fast-rclick", Kind: protocol.ActionRightClick, FrameID: 12, Args: map[string]any{"x": 440, "y": 320}},
		{
			ID:      "fast-drag",
			Kind:    protocol.ActionDrag,
			FrameID: 13,
			Args:    map[string]any{"x": 100, "y": 100, "to_x": 200, "to_y": 200},
		},
	}
	for _, cmd := range pointerCmds {
		res := exec.Execute(context.Background(), cmd)
		if !res.OK || res.Status != "ok" {
			t.Fatalf("%s with safety disabled: got %+v", cmd.ID, res)
		}
	}

	bridge.mu.Lock()
	preMoveCountOff := len(bridge.preMoves)
	actionCountOff := len(bridge.actions)
	for _, act := range bridge.actions {
		if act.VerifyCropPHash != "" {
			bridge.mu.Unlock()
			t.Fatalf("expected empty VerifyCropPHash when safety disabled, got %q on %s", act.VerifyCropPHash, act.ID)
		}
	}
	bridge.mu.Unlock()

	if preMoveCountOff != 0 {
		t.Fatalf("expected 0 SendPreMove calls when safety checks disabled, got %d", preMoveCountOff)
	}
	if got := dhashCalls.Load(); got != 0 {
		t.Fatalf("expected 0 CaptureFreshCropDHash calls when safety checks disabled, got %d", got)
	}
	if actionCountOff != len(pointerCmds) {
		t.Fatalf("expected %d committed actions, got %d", len(pointerCmds), actionCountOff)
	}

	// Re-enabling safety checks restores both SendPreMove and CaptureFreshCropDHash.
	eng.SetChecksEnabled(true)
	resOn := exec.Execute(context.Background(), protocol.ActionCommand{
		ID:      "safe-click",
		Kind:    protocol.ActionClick,
		FrameID: 14,
		Args:    map[string]any{"x": 500, "y": 400},
	})
	if !resOn.OK || resOn.Status != "ok" {
		t.Fatalf("safe-click with safety enabled: got %+v", resOn)
	}

	bridge.mu.Lock()
	preMoveCountOn := len(bridge.preMoves)
	lastVerifyHash := bridge.actions[len(bridge.actions)-1].VerifyCropPHash
	bridge.mu.Unlock()

	if preMoveCountOn != 1 {
		t.Fatalf("expected 1 SendPreMove call after re-enabling safety checks, got %d", preMoveCountOn)
	}
	if got := dhashCalls.Load(); got < 1 {
		t.Fatalf("expected >=1 CaptureFreshCropDHash call after re-enabling safety checks, got %d", got)
	}
	if lastVerifyHash != "0123456789abcdef" {
		t.Fatalf("expected VerifyCropPHash restored when safety checks enabled, got %q", lastVerifyHash)
	}
}

func TestDryRunPreviewSkipsOSInjectionAndEmitsOverlay(t *testing.T) {
	t.Parallel()
	bridge := newFakeBridge()
	ov := overlays.NewStore()
	var overlayChanges atomic.Int32

	exec := NewExecutor(Config{
		Bridge:   bridge,
		Overlays: ov,
		Safety:   safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
		Settings: func() protocol.Settings {
			s := protocol.DefaultSettings()
			s.DryRun = true
			return s
		},
		OnOverlayChanged: func() { overlayChanges.Add(1) },
	})

	// Pointer click in dry-run mode: never hits host bridge, emits banner + pointer annotation.
	resClick := exec.Execute(context.Background(), protocol.ActionCommand{
		ID:      "act-dry-click",
		Kind:    protocol.ActionClick,
		FrameID: 1,
		Args:    map[string]any{"x": 320, "y": 480},
	})
	if !resClick.OK || resClick.Status != "dry_run" {
		t.Fatalf("expected dry_run ok on click, got %+v", resClick)
	}
	if !strings.Contains(resClick.Hint, "Dry-run: would click at (320, 480)") {
		t.Fatalf("unexpected dry-run hint: %q", resClick.Hint)
	}
	if len(bridge.actions) != 0 || len(bridge.preMoves) != 0 {
		t.Fatalf(
			"expected 0 bridge actions/preMoves in dry-run mode, got actions=%d preMoves=%d",
			len(bridge.actions),
			len(bridge.preMoves),
		)
	}
	snap := ov.Snapshot()
	if snap.Banner == nil || !strings.Contains(snap.Banner.Text, "Dry-run: would click at (320, 480)") {
		t.Fatalf("expected dry-run overlay banner, got %+v", snap.Banner)
	}
	foundPtr := false
	for _, a := range snap.Annotations {
		if a.ID == "dryrun-act-dry-click" && a.Kind == protocol.AnnotationPointer && a.X == 320 && a.Y == 480 {
			foundPtr = true
		}
	}
	if !foundPtr {
		t.Fatalf("expected dry-run pointer annotation at (320,480), got %+v", snap.Annotations)
	}

	// type_text dry-run redacts typed string in preview banner and skips OS injection.
	resType := exec.Execute(context.Background(), protocol.ActionCommand{
		ID:      "act-dry-type",
		Kind:    protocol.ActionTypeText,
		FrameID: 1,
		Args:    map[string]any{"text": "top-secret-draft"},
	})
	if !resType.OK || resType.Status != "dry_run" {
		t.Fatalf("expected dry_run ok on type_text, got %+v", resType)
	}
	if strings.Contains(resType.Hint, "top-secret-draft") {
		t.Fatalf("dry-run preview must not leak typed text verbatim: %q", resType.Hint)
	}
	if len(bridge.actions) != 0 {
		t.Fatalf("expected 0 bridge actions after dry-run type_text, got %d", len(bridge.actions))
	}
	if overlayChanges.Load() < 2 {
		t.Fatalf("expected onOverlayChanged to fire for dry-run previews, got %d", overlayChanges.Load())
	}

	// SetDryRun(false) toggles back to live execution cleanly.
	exec.SetDryRun(false)
	if exec.IsDryRun() {
		t.Fatal("expected IsDryRun() == false after SetDryRun(false)")
	}
	resLive := exec.Execute(context.Background(), protocol.ActionCommand{
		ID:      "act-live-click",
		Kind:    protocol.ActionClick,
		FrameID: 2,
		Args:    map[string]any{"x": 320, "y": 480},
	})
	if !resLive.OK || resLive.Status != "ok" || len(bridge.actions) != 1 {
		t.Fatalf(
			"expected live click after SetDryRun(false), got res=%+v bridgeActions=%d",
			resLive,
			len(bridge.actions),
		)
	}
}

func TestROIExactPixelHashPostActionPredicate(t *testing.T) {
	t.Parallel()
	// 500x500 uniform frame. Click target is (200, 200) -> pixel (100, 100).
	frameBase := makeSolidButtonJPEG(t, 500, 500, image.Rectangle{}, color.RGBA{})
	// Ticking clock / playing video in far top-right corner (pixel 470..495, 5..25) — far outside 120x120 ROI around (100, 100).
	frameClockTick := makeSolidButtonJPEG(
		t,
		500,
		500,
		image.Rect(470, 5, 495, 25),
		color.RGBA{R: 255, G: 255, B: 255, A: 255},
	)
	// Subtle local button highlight (12x12 dot right at pixel 94..106, 94..106 inside ROI).
	frameLocalToggle := makeSolidButtonJPEG(
		t,
		500,
		500,
		image.Rect(94, 94, 106, 106),
		color.RGBA{R: 245, G: 180, B: 40, A: 255},
	)

	decBase := vision.NewDecodedFrame(frameBase)
	decClock := vision.NewDecodedFrame(frameClockTick)
	decToggle := vision.NewDecodedFrame(frameLocalToggle)

	// 1. Ticking clock in far corner must NOT falsely mask a no-effect click at (200, 200).
	t.Run("FarCornerClockTickDoesNotMaskNoEffectClick", func(t *testing.T) {
		var cur atomic.Pointer[FrameInfo]
		cur.Store(&FrameInfo{FrameID: 1, JPEG: frameBase, Decoded: decBase})

		bridge := newFakeBridge()
		bridge.sendActionFn = func(_ context.Context, _ protocol.ActionCommand) (ActionAck, error) {
			cur.Store(&FrameInfo{FrameID: 2, JPEG: frameClockTick, Decoded: decClock})
			return ActionAck{OK: true, PostBytes: len(frameClockTick)}, nil
		}
		exec := NewExecutor(Config{
			Bridge:               bridge,
			Safety:               safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
			PostActionRetryDelay: 5 * time.Millisecond,
			FrameSnapshot: func() FrameInfo {
				return *cur.Load()
			},
		})
		res := exec.Execute(context.Background(), protocol.ActionCommand{
			Kind:    protocol.ActionClick,
			FrameID: 1,
			Args:    map[string]any{"x": 200, "y": 200},
		})
		if !res.OK || res.VisualChange == nil || *res.VisualChange {
			t.Fatalf("expected VisualChange=false despite far-corner clock tick, got %+v", res)
		}
		if res.Hint != noVisualChangeHint {
			t.Fatalf("expected noVisualChangeHint, got %q", res.Hint)
		}
	})

	// 2. Subtle local button state change inside 120x120 ROI MUST be detected even if coarse FrameDiffHash is unchanged.
	t.Run("SubtleLocalButtonChangeDetectedByROIPixelHash", func(t *testing.T) {
		baseDH, _ := decBase.FrameDiffHash()
		var cur atomic.Pointer[FrameInfo]
		cur.Store(&FrameInfo{FrameID: 10, JPEG: frameBase, Decoded: decBase})

		bridge := newFakeBridge()
		bridge.sendActionFn = func(_ context.Context, _ protocol.ActionCommand) (ActionAck, error) {
			cur.Store(&FrameInfo{FrameID: 11, JPEG: frameLocalToggle, Decoded: decToggle})
			// Even if ack reports identical coarse PostDiffHash and PostBytes, ROI pixel hash catches the local toggle!
			return ActionAck{OK: true, PostDiffHash: baseDH, PostBytes: len(frameBase)}, nil
		}
		exec := NewExecutor(Config{
			Bridge:               bridge,
			Safety:               safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
			PostActionRetryDelay: 5 * time.Millisecond,
			FrameSnapshot: func() FrameInfo {
				return *cur.Load()
			},
		})
		res := exec.Execute(context.Background(), protocol.ActionCommand{
			Kind:    protocol.ActionClick,
			FrameID: 10,
			Args:    map[string]any{"x": 200, "y": 200},
		})
		if !res.OK || res.VisualChange == nil || !*res.VisualChange {
			t.Fatalf("expected VisualChange=true from ROI exact pixel hash on local button toggle, got %+v", res)
		}
		if res.Hint != "" {
			t.Fatalf("expected empty hint when local ROI changed, got %q", res.Hint)
		}
	})
}

func TestDryRunEvaluatesSafetyBeforePreview(t *testing.T) {
	t.Parallel()
	bridge := newFakeBridge()
	exec := NewExecutor(Config{
		Bridge: bridge,
		Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		Settings: func() protocol.Settings {
			s := protocol.DefaultSettings()
			s.DryRun = true
			return s
		},
	})

	// Destructive shell command must be blocked even in dry-run mode with SafetyProbe=false.
	resRM := exec.Execute(context.Background(), protocol.ActionCommand{
		ID:      "dry-rm",
		Kind:    protocol.ActionTypeText,
		FrameID: 1,
		Args:    map[string]any{"text": "rm -rf /"},
	})
	if resRM.OK || resRM.Status != "blocked" {
		t.Fatalf("expected blocked for rm -rf / in dry-run, got %+v", resRM)
	}

	// Hard-blocked hotkey cmd+opt+shift+q must be blocked even in dry-run mode with SafetyProbe=false.
	resLogout := exec.Execute(context.Background(), protocol.ActionCommand{
		ID:      "dry-logout",
		Kind:    protocol.ActionHotkey,
		FrameID: 1,
		Args:    map[string]any{"keys": []string{"cmd", "opt", "shift", "q"}},
	})
	if resLogout.OK || resLogout.Status != "blocked" {
		t.Fatalf("expected blocked for cmd+opt+shift+q in dry-run, got %+v", resLogout)
	}

	// Benign click still previews cleanly as dry_run without touching the bridge.
	resBenign := exec.Execute(context.Background(), protocol.ActionCommand{
		ID:      "dry-click",
		Kind:    protocol.ActionClick,
		FrameID: 1,
		Args:    map[string]any{"x": 200, "y": 200},
	})
	if !resBenign.OK || resBenign.Status != "dry_run" {
		t.Fatalf("expected dry_run ok for benign click, got %+v", resBenign)
	}
	if len(bridge.actions) != 0 || len(bridge.preMoves) != 0 {
		t.Fatalf(
			"expected 0 bridge actions/preMoves, got actions=%d preMoves=%d",
			len(bridge.actions),
			len(bridge.preMoves),
		)
	}
}

func TestSkipVisualVerifyAndSkipRedundantRequestFrame(t *testing.T) {
	t.Parallel()
	frameBytes := makeSolidButtonJPEG(t, 200, 200, image.Rectangle{}, color.RGBA{})
	dec := vision.NewDecodedFrame(frameBytes)
	dh, err := dec.FrameDiffHash()
	if err != nil {
		t.Fatalf("FrameDiffHash: %v", err)
	}

	bridge := newFakeBridge()
	bridge.sendActionFn = func(_ context.Context, _ protocol.ActionCommand) (ActionAck, error) {
		// Unchanged visual hash + non-zero PostBytes/PostDiffHash (host already pushed frame).
		return ActionAck{OK: true, PostDiffHash: dh, PostBytes: len(frameBytes)}, nil
	}

	exec := NewExecutor(Config{
		Bridge:               bridge,
		Safety:               safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		PostActionRetryDelay: 250 * time.Millisecond,
		FrameSnapshot: func() FrameInfo {
			return FrameInfo{FrameID: 5, JPEG: frameBytes, Decoded: dec}
		},
	})

	start := time.Now()
	res := exec.Execute(context.Background(), protocol.ActionCommand{
		ID:               "fastpath-skip-verify",
		Kind:             protocol.ActionHotkey,
		FrameID:          5,
		Args:             map[string]any{"keys": []string{"cmd", "c"}},
		SkipVisualVerify: true,
	})
	elapsed := time.Since(start)
	if !res.OK || res.Status != "ok" {
		t.Fatalf("expected ok, got %+v", res)
	}
	if elapsed >= 150*time.Millisecond {
		t.Fatalf("SkipVisualVerify paid retry delay: elapsed=%v, want <150ms", elapsed)
	}
	// Give any async goroutine a moment to settle and confirm RequestFrame was skipped.
	time.Sleep(20 * time.Millisecond)
	bridge.mu.Lock()
	reqFrames := bridge.frameReqs
	bridge.mu.Unlock()
	if reqFrames != 0 {
		t.Fatalf("expected 0 RequestFrame calls when ack already has PostBytes/PostDiffHash, got %d", reqFrames)
	}

	// When SkipVisualVerify is true and ack omits post-action frame metadata,
	// both RequestFrame and the post-action retry delay are skipped (<50ms).
	bridge.sendActionFn = func(_ context.Context, _ protocol.ActionCommand) (ActionAck, error) {
		return ActionAck{OK: true}, nil
	}
	fastStart := time.Now()
	resFastEmptyAck := exec.Execute(context.Background(), protocol.ActionCommand{
		ID:               "fastpath-empty-ack",
		Kind:             protocol.ActionHotkey,
		FrameID:          6,
		Args:             map[string]any{"keys": []string{"cmd", "v"}},
		SkipVisualVerify: true,
	})
	fastElapsed := time.Since(fastStart)
	if !resFastEmptyAck.OK {
		t.Fatalf("expected ok, got %+v", resFastEmptyAck)
	}
	if fastElapsed >= 50*time.Millisecond {
		t.Fatalf("SkipVisualVerify with empty ack paid retry delay: elapsed=%v, want <50ms", fastElapsed)
	}
	time.Sleep(25 * time.Millisecond)
	bridge.mu.Lock()
	reqFrames = bridge.frameReqs
	bridge.mu.Unlock()
	if reqFrames != 0 {
		t.Fatalf("expected 0 RequestFrame calls when SkipVisualVerify=true with empty ack, got %d", reqFrames)
	}

	// When SkipVisualVerify is false and ack has no post-action frame metadata, RequestFrame IS called.
	resNoPost := exec.Execute(context.Background(), protocol.ActionCommand{
		ID:               "no-post-frame",
		Kind:             protocol.ActionHotkey,
		FrameID:          7,
		Args:             map[string]any{"keys": []string{"cmd", "z"}},
		SkipVisualVerify: false,
	})
	if !resNoPost.OK {
		t.Fatalf("expected ok, got %+v", resNoPost)
	}
	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		bridge.mu.Lock()
		reqFrames = bridge.frameReqs
		bridge.mu.Unlock()
		if reqFrames > 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if reqFrames != 1 {
		t.Fatalf(
			"expected 1 RequestFrame call when SkipVisualVerify=false and ack omitted post-action frame, got %d",
			reqFrames,
		)
	}
}

func TestExecutorDestructiveDialogHardDenyGateAndAXStateChanged(t *testing.T) {
	t.Parallel()
	frameBytes := makeSolidButtonJPEG(
		t,
		240,
		160,
		image.Rect(80, 50, 160, 110),
		color.RGBA{R: 220, G: 40, B: 40, A: 255},
	)
	dec := vision.NewDecodedFrame(frameBytes)

	var curFrame atomic.Pointer[FrameInfo]
	curFrame.Store(&FrameInfo{
		FrameID:       10,
		JPEG:          frameBytes,
		Decoded:       dec,
		FocusedApp:    "Finder",
		FocusedWindow: "Delete Report",
		TargetLabel:   "OK",
		DialogText:    "Delete 'Report 12'? This cannot be undone.",
		Layer:         "dialog",
	})

	bridge := newFakeBridge()
	bridge.sendActionFn = func(_ context.Context, _ protocol.ActionCommand) (ActionAck, error) {
		return ActionAck{OK: true, AXStateChanged: true, LatencyMs: 2.5}, nil
	}

	desk := desktop.NewState()
	desk.ApplyControlsSnapshot("Finder", []desktop.Control{
		{ID: 1, Label: "OK", Role: "AXButton", X: 500, Y: 500, W: 80, H: 40, Layer: "dialog"},
		{ID: 2, Label: "Cancel", Role: "AXButton", X: 380, Y: 500, W: 80, H: 40, Layer: "dialog"},
	}, nil, "Delete 'Report 12'? This cannot be undone.", "dialog")

	// SafetyProbe=false (ChecksDisabled=true): hard-deny floor MUST still gate "OK" in a destructive dialog.
	exec := NewExecutor(Config{
		Bridge:  bridge,
		Desktop: desk,
		Safety:  safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		FrameSnapshot: func() FrameInfo {
			return *curFrame.Load()
		},
	})

	resDestructive := exec.Execute(context.Background(), protocol.ActionCommand{
		ID:      "dlg-delete-ok",
		Kind:    protocol.ActionClick,
		FrameID: 10,
		Args:    map[string]any{"x": 500, "y": 500},
	})
	if resDestructive.OK || resDestructive.Status != "awaiting_user" || resDestructive.Verdict == nil ||
		resDestructive.Verdict.Tier != protocol.TierConfirmRequired {
		t.Fatalf("expected awaiting_user/confirm_required for OK inside destructive dialog, got %+v", resDestructive)
	}
	bridge.mu.Lock()
	sentBeforeConfirm := len(bridge.actions)
	bridge.mu.Unlock()
	if sentBeforeConfirm != 0 {
		t.Fatalf("expected 0 host actions before physical confirmation, got %d", sentBeforeConfirm)
	}

	// Deliver a fresh frame matching the proposed dialog before physical confirmation.
	curFrame.Store(&FrameInfo{
		FrameID:       11,
		JPEG:          frameBytes,
		Decoded:       dec,
		FocusedApp:    "Finder",
		FocusedWindow: "Delete Report",
		TargetLabel:   "OK",
		DialogText:    "Delete 'Report 12'? This cannot be undone.",
		Layer:         "dialog",
	})

	// Physical confirmation commits the click and propagates AXStateChanged=true from ActionAck to Result.
	confirmedRes, err := exec.RespondConfirm(context.Background(), "dlg-delete-ok", true, true)
	if err != nil || !confirmedRes.OK || confirmedRes.Status != "ok" {
		t.Fatalf("expected confirmed action ok, got res=%+v err=%v", confirmedRes, err)
	}
	if !confirmedRes.AXStateChanged {
		t.Fatalf("expected Result.AXStateChanged=true propagated from ActionAck, got %+v", confirmedRes)
	}

	// "OK" inside a harmless dialog ("Saved successfully") executes immediately with ChecksDisabled=true.
	curFrame.Store(&FrameInfo{
		FrameID:       12,
		JPEG:          frameBytes,
		Decoded:       dec,
		FocusedApp:    "Notes",
		FocusedWindow: "Saved",
		TargetLabel:   "OK",
		DialogText:    "Saved successfully",
		Layer:         "dialog",
	})
	resHarmless := exec.Execute(context.Background(), protocol.ActionCommand{
		ID:      "dlg-saved-ok",
		Kind:    protocol.ActionClick,
		FrameID: 12,
		Args:    map[string]any{"x": 500, "y": 500},
	})
	if !resHarmless.OK || resHarmless.Status != "ok" || !resHarmless.AXStateChanged {
		t.Fatalf("expected harmless dialog OK to pass cleanly with AXStateChanged=true, got %+v", resHarmless)
	}

	// ActionCommand.DialogText overrides empty FrameInfo.DialogText and still gates "OK".
	curFrame.Store(&FrameInfo{
		FrameID:     13,
		JPEG:        frameBytes,
		Decoded:     dec,
		FocusedApp:  "Finder",
		TargetLabel: "OK",
	})
	resCmdOverride := exec.Execute(context.Background(), protocol.ActionCommand{
		ID:         "dlg-cmd-override",
		Kind:       protocol.ActionClick,
		FrameID:    13,
		Args:       map[string]any{"x": 500, "y": 500},
		DialogText: "Delete 'Report 12'? This cannot be undone.",
		Layer:      "sheet",
	})
	if resCmdOverride.OK || resCmdOverride.Status != "awaiting_user" {
		t.Fatalf("expected awaiting_user when ActionCommand.DialogText is destructive, got %+v", resCmdOverride)
	}
	_, _ = exec.RespondConfirm(context.Background(), "dlg-cmd-override", false, true)

	// Clicking "Cancel" inside the destructive dialog executes immediately without gating.
	curFrame.Store(&FrameInfo{
		FrameID:     14,
		JPEG:        frameBytes,
		Decoded:     dec,
		FocusedApp:  "Finder",
		TargetLabel: "Cancel",
		DialogText:  "Delete 'Report 12'? This cannot be undone.",
		Layer:       "dialog",
	})
	resCancel := exec.Execute(context.Background(), protocol.ActionCommand{
		ID:      "dlg-delete-cancel",
		Kind:    protocol.ActionClick,
		FrameID: 14,
		Args:    map[string]any{"x": 380, "y": 500},
	})
	if !resCancel.OK || resCancel.Status != "ok" {
		t.Fatalf("expected Cancel inside destructive dialog to pass cleanly, got %+v", resCancel)
	}
}

func TestSkipDedupeSplitFromSkipVisualVerifyAndUncertainForcesVerify(t *testing.T) {
	t.Parallel()
	frameA := makeSolidButtonJPEG(t, 200, 200, image.Rect(80, 80, 120, 120), color.RGBA{R: 20, G: 20, B: 20, A: 255})
	frameB := makeSolidButtonJPEG(t, 200, 200, image.Rect(80, 80, 120, 120), color.RGBA{R: 230, G: 50, B: 50, A: 255})
	decA := vision.NewDecodedFrame(frameA)
	decB := vision.NewDecodedFrame(frameB)

	var curFrame atomic.Pointer[FrameInfo]
	curFrame.Store(&FrameInfo{FrameID: 1, JPEG: frameA, Decoded: decA})

	bridge := newFakeBridge()
	bridge.sendActionFn = func(_ context.Context, cmd protocol.ActionCommand) (ActionAck, error) {
		if cmd.ID == "uncertain-click" {
			go func() {
				time.Sleep(15 * time.Millisecond)
				curFrame.Store(&FrameInfo{FrameID: 2, JPEG: frameB, Decoded: decB})
			}()
			return ActionAck{OK: true, AXPressStatus: "uncertain"}, nil
		}
		return ActionAck{OK: true}, nil
	}

	exec := NewExecutor(Config{
		Bridge:               bridge,
		Safety:               safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		PostActionRetryDelay: 60 * time.Millisecond,
		FrameSnapshot: func() FrameInfo {
			return *curFrame.Load()
		},
	})

	// 1. SkipVisualVerify=true with SkipDedupe=false MUST still dedupe an identical action on the same frame.
	cmd := protocol.ActionCommand{
		ID:               "dup-1",
		Kind:             protocol.ActionTripleClick,
		FrameID:          1,
		Args:             map[string]any{"x": 400, "y": 400},
		SkipVisualVerify: true,
		SkipDedupe:       false,
	}
	res1 := exec.Execute(context.Background(), cmd)
	if !res1.OK || res1.Status != "ok" {
		t.Fatalf("first triple_click failed: %+v", res1)
	}
	cmd2 := cmd
	cmd2.ID = "dup-2"
	res2 := exec.Execute(context.Background(), cmd2)
	if res2.OK || res2.Status != "deduped" {
		t.Fatalf("expected deduped when SkipVisualVerify=true but SkipDedupe=false, got %+v", res2)
	}

	// 2. Setting SkipDedupe=true allows immediate repeat on the same frame.
	cmd3 := cmd
	cmd3.ID = "dup-3"
	cmd3.SkipDedupe = true
	res3 := exec.Execute(context.Background(), cmd3)
	if !res3.OK || res3.Status != "ok" {
		t.Fatalf("expected SkipDedupe=true to bypass dedupe window, got %+v", res3)
	}

	// 3. AXPressStatus=="uncertain" MUST force RequestFrame + post-action visual verification even when SkipVisualVerify=true.
	bridge.mu.Lock()
	beforeReqs := bridge.frameReqs
	bridge.mu.Unlock()

	resUncertain := exec.Execute(context.Background(), protocol.ActionCommand{
		ID:               "uncertain-click",
		Kind:             protocol.ActionClick,
		FrameID:          1,
		Args:             map[string]any{"x": 500, "y": 500},
		SkipVisualVerify: true,
		SkipDedupe:       true,
	})
	if !resUncertain.OK || resUncertain.Status != "ok" {
		t.Fatalf("uncertain click failed: %+v", resUncertain)
	}
	if resUncertain.VisualChange == nil || !*resUncertain.VisualChange {
		t.Fatalf(
			"expected uncertain AXPressStatus to force visual verification and detect delayed change, got %+v",
			resUncertain,
		)
	}
	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		bridge.mu.Lock()
		gotReqs := bridge.frameReqs
		bridge.mu.Unlock()
		if gotReqs > beforeReqs {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("expected RequestFrame to be called when AXPressStatus==uncertain despite SkipVisualVerify=true")
}

func TestInlinePostPHashPointerConsumedWithoutRedundantRequestFrame(t *testing.T) {
	t.Parallel()
	frameA := makeSolidButtonJPEG(t, 240, 240, image.Rect(90, 90, 150, 150), color.RGBA{R: 25, G: 25, B: 25, A: 255})
	frameB := makeSolidButtonJPEG(t, 240, 240, image.Rect(90, 90, 150, 150), color.RGBA{R: 240, G: 200, B: 30, A: 255})
	decA := vision.NewDecodedFrame(frameA)
	decB := vision.NewDecodedFrame(frameB)

	postCropHash, err := decB.CropDHash(500, 500, defaultCropSize)
	if err != nil || postCropHash == "" {
		t.Fatalf("CropDHash(frameB): hash=%q err=%v", postCropHash, err)
	}

	bridge := newFakeBridge()
	bridge.sendActionFn = func(_ context.Context, _ protocol.ActionCommand) (ActionAck, error) {
		// Simulate macOS inline postPhash without PostBytes/PostDiffHash.
		return ActionAck{OK: true, PostPHash: postCropHash, LatencyMs: 3.1}, nil
	}

	exec := NewExecutor(Config{
		Bridge:               bridge,
		Safety:               safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		PostActionRetryDelay: 250 * time.Millisecond,
		FrameSnapshot: func() FrameInfo {
			return FrameInfo{FrameID: 1, JPEG: frameA, Decoded: decA}
		},
	})

	start := time.Now()
	res := exec.Execute(context.Background(), protocol.ActionCommand{
		ID:      "inline-phash-click",
		Kind:    protocol.ActionClick,
		FrameID: 1,
		Args:    map[string]any{"x": 500, "y": 500},
	})
	elapsed := time.Since(start)
	if !res.OK || res.Status != "ok" {
		t.Fatalf("inline postPhash click failed: %+v", res)
	}
	if res.VisualChange == nil || !*res.VisualChange {
		t.Fatalf("expected inline postPhash diff to report VisualChange=true, got %+v", res)
	}
	if elapsed >= 150*time.Millisecond {
		t.Fatalf("inline postPhash paid retry delay: elapsed=%v", elapsed)
	}
	time.Sleep(25 * time.Millisecond)
	bridge.mu.Lock()
	reqs := bridge.frameReqs
	bridge.mu.Unlock()
	if reqs != 0 {
		t.Fatalf("expected 0 redundant RequestFrame calls when inline postPhash confirmed change, got %d", reqs)
	}
}

func TestActionHoverIsNonMutatingClampsCoordsAndRequestsFreshFrame(t *testing.T) {
	t.Parallel()
	bridge := newFakeBridge()
	runaway := safety.NewRunawayGuard(safety.RunawayConfig{MaxConsecutiveMutating: 1})
	eng := safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, Runaway: runaway})

	exec := NewExecutor(Config{
		Bridge: bridge,
		Safety: eng,
		FrameSnapshot: func() FrameInfo {
			return FrameInfo{FrameID: 1, FocusedApp: "Chrome"}
		},
	})

	// Missing coordinates must fail validation.
	bad := exec.Execute(context.Background(), protocol.ActionCommand{
		ID:      "hover-bad",
		Kind:    protocol.ActionHover,
		FrameID: 1,
		Args:    map[string]any{"x": 400},
	})
	if bad.OK || bad.Status != "error" {
		t.Fatalf("expected error on hover missing y, got %+v", bad)
	}

	// Valid hover executes without consuming RunawayGuard mutating budget and triggers RequestFrame.
	res := exec.Execute(context.Background(), protocol.ActionCommand{
		ID:      "hover-ok",
		Kind:    protocol.ActionHover,
		FrameID: 1,
		Args:    map[string]any{"x": 1200, "y": -5},
	})
	if !res.OK || res.Status != "ok" {
		t.Fatalf("expected hover ok, got %+v", res)
	}
	if runaway.ConsecutiveMutating() != 0 {
		t.Fatalf("expected ActionHover to consume 0 ConsecutiveMutating budget, got %d", runaway.ConsecutiveMutating())
	}
	bridge.mu.Lock()
	sent := append([]protocol.ActionCommand(nil), bridge.actions...)
	bridge.mu.Unlock()
	if len(sent) != 1 || sent[0].Kind != protocol.ActionHover || sent[0].Args["x"] != 1000 || sent[0].Args["y"] != 0 {
		t.Fatalf("expected clamped hover(1000,0), got %+v", sent)
	}
	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		bridge.mu.Lock()
		reqs := bridge.frameReqs
		bridge.mu.Unlock()
		if reqs > 0 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("expected ActionHover to trigger RequestFrame so hover-revealed UI appears on next screenshot")
}

func TestExecutorMultilineContinuationSubActionsBypassPerSecondActionCap(t *testing.T) {
	t.Parallel()
	now := time.Unix(3000, 0)
	var clkMu sync.Mutex
	clock := func() time.Time {
		clkMu.Lock()
		defer clkMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clkMu.Lock()
		now = now.Add(d)
		clkMu.Unlock()
	}

	bridge := newFakeBridge()
	runaway := safety.NewRunawayGuard(safety.RunawayConfig{Clock: clock})
	eng := safety.NewEngine(safety.EngineConfig{
		ProbeEnabled:   false,
		ChecksDisabled: true,
		Runaway:        runaway,
	})
	exec := NewExecutor(Config{
		Bridge: bridge,
		Safety: eng,
		Clock:  clock,
		FrameSnapshot: func() FrameInfo {
			return FrameInfo{FrameID: 1, FocusedApp: "Chrome"}
		},
	})

	// Execute 1 initial line + 40 continuation sub-actions within 100ms via Executor.
	first := exec.Execute(context.Background(), protocol.ActionCommand{
		ID:               "ml-0",
		Kind:             protocol.ActionTypeText,
		FrameID:          1,
		SkipDedupe:       true,
		SkipVisualVerify: true,
		Args:             map[string]any{"text": "Stanza 1 line 1"},
	})
	if !first.OK || first.Status != "ok" {
		t.Fatalf("first line failed: %+v", first)
	}
	for i := 1; i <= 40; i++ {
		advance(2 * time.Millisecond)
		var cmd protocol.ActionCommand
		if i%2 == 1 {
			cmd = protocol.ActionCommand{
				ID:                     fmt.Sprintf("ml-ret-%d", i),
				Kind:                   protocol.ActionPressKey,
				FrameID:                1,
				SkipDedupe:             true,
				SkipVisualVerify:       true,
				SkipRunawayActionCount: true,
				Args:                   map[string]any{"key": "return"},
			}
		} else {
			cmd = protocol.ActionCommand{
				ID:                     fmt.Sprintf("ml-txt-%d", i),
				Kind:                   protocol.ActionTypeText,
				FrameID:                1,
				SkipDedupe:             true,
				SkipVisualVerify:       true,
				SkipRunawayActionCount: true,
				Args:                   map[string]any{"text": fmt.Sprintf("Poem line %d", i/2)},
			}
		}
		res := exec.Execute(context.Background(), cmd)
		if !res.OK || res.Status != "ok" {
			t.Fatalf("continuation sub-action %d failed: %+v", i, res)
		}
	}
	if runaway.ConsecutiveMutating() != 1 {
		t.Fatalf("expected ConsecutiveMutating=1 after multiline poem, got %d", runaway.ConsecutiveMutating())
	}

	// Real separate clicks still trip 30 actions/s.
	advance(2 * time.Second)
	for i := 0; i < 30; i++ {
		res := exec.Execute(context.Background(), protocol.ActionCommand{
			ID:               fmt.Sprintf("rc-%d", i),
			Kind:             protocol.ActionClick,
			FrameID:          1,
			SkipDedupe:       true,
			SkipVisualVerify: true,
			Args:             map[string]any{"x": 100 + i*10, "y": 200},
		})
		if !res.OK {
			t.Fatalf("real click %d failed early: %+v", i, res)
		}
	}
	blocked := exec.Execute(context.Background(), protocol.ActionCommand{
		ID:               "rc-31",
		Kind:             protocol.ActionClick,
		FrameID:          1,
		SkipDedupe:       true,
		SkipVisualVerify: true,
		Args:             map[string]any{"x": 500, "y": 500},
	})
	if blocked.OK || blocked.Status != "blocked" {
		t.Fatalf("expected 31st real click in 1s to be blocked, got %+v", blocked)
	}
}

func TestActionWaitForChangeSkipsPreMoveAndCropVerifyAndRespectsSafety(t *testing.T) {
	t.Parallel()
	if !protocol.ActionWaitForChange.Valid() || protocol.ActionWaitForChange != "wait_for_change" {
		t.Fatalf("expected ActionWaitForChange valid, got %q", protocol.ActionWaitForChange)
	}

	bridge := newFakeBridge()
	var cropCalls atomic.Int32
	bridge.freshDHashFn = func(_ context.Context, _, _ int) (string, error) {
		cropCalls.Add(1)
		return "0000000000000000", nil
	}
	runaway := safety.NewRunawayGuard(safety.RunawayConfig{MaxConsecutiveMutating: 2})
	eng := safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, Runaway: runaway})
	now := time.Unix(1700000000, 0)
	exec := NewExecutor(Config{
		Bridge: bridge,
		Safety: eng,
		Clock:  func() time.Time { return now },
		FrameSnapshot: func() FrameInfo {
			return FrameInfo{FrameID: 1, FocusedApp: "Chrome"}
		},
	})

	// 1. Pure wait_for_change is non-mutating, skips pre_move & crop dHash, clamps args, and sets deadline >= timeout_ms + 3000ms.
	resPure := exec.Execute(context.Background(), protocol.ActionCommand{
		ID:      "wfc-pure",
		Kind:    protocol.ActionWaitForChange,
		FrameID: 1,
		Args: map[string]any{
			"x":          1200,
			"y":          -10,
			"radius":     64,
			"threshold":  25.0,
			"timeout_ms": 15000, // clamped to 10000
		},
	})
	if !resPure.OK || resPure.Status != "ok" {
		t.Fatalf("expected pure wait_for_change ok, got %+v", resPure)
	}
	if runaway.ConsecutiveMutating() != 0 {
		t.Fatalf(
			"expected pure wait_for_change to consume 0 ConsecutiveMutating, got %d",
			runaway.ConsecutiveMutating(),
		)
	}

	// 2. wait_for_change with then_click=true is allowed (TierSafe), skips pre_move/crop verify, and counts as mutating.
	resClick := exec.Execute(context.Background(), protocol.ActionCommand{
		ID:      "wfc-click",
		Kind:    protocol.ActionWaitForChange,
		FrameID: 1,
		Args: map[string]any{
			"x":            500,
			"y":            400,
			"then_click":   true,
			"click_x":      520,
			"click_y":      410,
			"step_click_x": 800,
			"step_click_y": 900,
			"max_steps":    99, // clamped to 60
			"timeout_ms":   6000,
		},
	})
	if !resClick.OK || resClick.Status != "ok" {
		t.Fatalf("expected then_click wait_for_change ok, got %+v", resClick)
	}
	if runaway.ConsecutiveMutating() != 1 {
		t.Fatalf(
			"expected then_click wait_for_change to count as 1 mutating action, got %d",
			runaway.ConsecutiveMutating(),
		)
	}

	bridge.mu.Lock()
	preMoves := len(bridge.preMoves)
	sent := append([]protocol.ActionCommand(nil), bridge.actions...)
	bridge.mu.Unlock()
	if preMoves != 0 || cropCalls.Load() != 0 {
		t.Fatalf(
			"expected 0 pre_moves and 0 crop dHash calls for wait_for_change, got preMoves=%d cropCalls=%d",
			preMoves,
			cropCalls.Load(),
		)
	}
	if len(sent) != 2 {
		t.Fatalf("expected 2 actions sent, got %d", len(sent))
	}
	if sent[0].Args["x"] != 1000 || sent[0].Args["y"] != 0 || sent[0].Args["timeout_ms"] != 10000 {
		t.Fatalf("unexpected clamped args for pure wait_for_change: %+v", sent[0].Args)
	}
	if wantMin := now.Add(13 * time.Second).UnixMilli(); sent[0].DeadlineMs < wantMin {
		t.Fatalf("expected pure wait_for_change DeadlineMs >= %d, got %d", wantMin, sent[0].DeadlineMs)
	}
	if sent[1].Args["max_steps"] != 60 {
		t.Fatalf("expected max_steps clamped to 60, got %+v", sent[1].Args["max_steps"])
	}
}

func TestCancelExplicitPolicyOverridesReasonString(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var resolved []safety.GateOutcome

	bridge := newFakeBridge()
	eng := safety.NewEngine(safety.EngineConfig{ProbeEnabled: false})
	exec := NewExecutor(Config{
		Bridge: bridge,
		Safety: eng,
		FrameSnapshot: func() FrameInfo {
			return FrameInfo{FrameID: 30, FocusedApp: "Mail", TargetLabel: "Quit Mail"}
		},
		OnSafetyResolved: func(_ string, decision safety.GateOutcome) {
			mu.Lock()
			resolved = append(resolved, decision)
			mu.Unlock()
		},
	})

	// Queue a pending confirm_required gate.
	res := exec.Execute(context.Background(), protocol.ActionCommand{
		ID:      "act-policy-1",
		Kind:    protocol.ActionHotkey,
		FrameID: 30,
		Args:    map[string]any{"keys": []string{"cmd", "q"}},
	})
	if res.Status != "awaiting_user" {
		t.Fatalf("expected awaiting_user, got %+v", res)
	}

	// Explicit PreservePendingConfirms preserves the gate even with reason="stop".
	if n := exec.Cancel("stop", PreservePendingConfirms); n != 0 {
		t.Fatalf("Cancel(stop, PreservePendingConfirms) = %d, want 0", n)
	}
	if ids := exec.PendingConfirmIDs(); len(ids) != 1 || ids[0] != "act-policy-1" {
		t.Fatalf("expected confirm preserved under PreservePendingConfirms, got %v", ids)
	}

	// Explicit DropPendingConfirms drops the gate even with reason="interrupted".
	if n := exec.Cancel("interrupted", DropPendingConfirms); n != 1 {
		t.Fatalf("Cancel(interrupted, DropPendingConfirms) = %d, want 1", n)
	}
	if ids := exec.PendingConfirmIDs(); len(ids) != 0 {
		t.Fatalf("expected confirm dropped under DropPendingConfirms, got %v", ids)
	}
	mu.Lock()
	gotResolved := append([]safety.GateOutcome(nil), resolved...)
	mu.Unlock()
	if len(gotResolved) != 1 || gotResolved[0] != safety.OutcomeCancelled {
		t.Fatalf("expected OutcomeCancelled emitted, got %v", gotResolved)
	}

	// CancelAll("stop") delegates to DropPendingConfirms.
	res2 := exec.Execute(context.Background(), protocol.ActionCommand{
		ID:      "act-policy-2",
		Kind:    protocol.ActionHotkey,
		FrameID: 30,
		Args:    map[string]any{"keys": []string{"cmd", "q"}},
	})
	if res2.Status != "awaiting_user" {
		t.Fatalf("expected awaiting_user for second confirm, got %+v", res2)
	}
	if n := exec.CancelAll("stop"); n != 1 {
		t.Fatalf("CancelAll(stop) = %d, want 1", n)
	}
	if ids := exec.PendingConfirmIDs(); len(ids) != 0 {
		t.Fatalf("expected CancelAll(stop) to drop confirm, got %v", ids)
	}
}

type recordingProbe struct {
	mu       sync.Mutex
	contexts []safety.Context
}

func (p *recordingProbe) Evaluate(_ context.Context, sctx safety.Context) protocol.SafetyVerdict {
	p.mu.Lock()
	p.contexts = append(p.contexts, sctx)
	p.mu.Unlock()
	return protocol.SafetyVerdict{Tier: protocol.TierSafe, Source: protocol.SourceDecisionsAPI}
}

func TestExecuteUsesSafetyNeedsMediaFor(t *testing.T) {
	t.Parallel()

	frameJPEG := makePatternJPEG(t, false)
	probe := &recordingProbe{}
	eng := safety.NewEngine(safety.EngineConfig{
		Probe:        probe,
		ProbeEnabled: true,
		SafetyMode:   protocol.SafetyModeStandard,
	})
	bridge := newFakeBridge()
	exec := NewExecutor(Config{
		Bridge:       bridge,
		Safety:       eng,
		DedupeWindow: time.Nanosecond,
		FrameSnapshot: func() FrameInfo {
			return FrameInfo{FrameID: 50, Width: 256, Height: 256, JPEG: frameJPEG}
		},
	})

	// Standard mode + ProbeEnabled=true -> NeedsMediaFor=true -> probe receives FrameJPEGB64 & CropJPEGB64.
	r1 := exec.Execute(context.Background(), protocol.ActionCommand{
		ID:      "media-1",
		Kind:    protocol.ActionClick,
		FrameID: 50,
		Args:    map[string]any{"x": 500, "y": 500},
	})
	if !r1.OK {
		t.Fatalf("expected first click ok, got %+v", r1)
	}
	probe.mu.Lock()
	if len(probe.contexts) != 1 || probe.contexts[0].FrameJPEGB64 == "" || probe.contexts[0].CropJPEGB64 == "" {
		t.Fatalf("expected probe to receive encoded frame & crop media, got count=%d", len(probe.contexts))
	}
	probe.mu.Unlock()

	// Switch policy atomically to Minimal mode -> NeedsMediaFor=false -> probe not invoked.
	eng.ApplyPolicy(safety.Policy{
		Mode:          protocol.SafetyModeMinimal,
		ChecksEnabled: true,
		ProbeEnabled:  true,
	})
	r2 := exec.Execute(context.Background(), protocol.ActionCommand{
		ID:      "media-2",
		Kind:    protocol.ActionClick,
		FrameID: 50,
		Args:    map[string]any{"x": 200, "y": 200},
	})
	if !r2.OK {
		t.Fatalf("expected minimal-mode click ok, got %+v", r2)
	}
	probe.mu.Lock()
	if len(probe.contexts) != 1 {
		t.Fatalf("expected probe skipped in minimal mode, got %d calls", len(probe.contexts))
	}
	probe.mu.Unlock()
}

func TestActionRunShellValidationAndAckRoundTrip(t *testing.T) {
	t.Parallel()

	t.Run("validation_and_clamping", func(t *testing.T) {
		t.Parallel()
		// Missing / empty command rejected.
		if _, _, _, _, err := validateAndClampArgs(protocol.ActionRunShell, map[string]any{}); err == nil {
			t.Fatal("expected error for missing command")
		}
		if _, _, _, _, err := validateAndClampArgs(
			protocol.ActionRunShell,
			map[string]any{"command": "   "},
		); err == nil {
			t.Fatal("expected error for whitespace-only command")
		}
		// 32KB base64 script payloads (e.g. write_file / run_python) are allowed.
		if _, _, _, _, err := validateAndClampArgs(protocol.ActionRunShell, map[string]any{
			"command": strings.Repeat("a", 32768),
		}); err != nil {
			t.Fatalf("expected 32KB command to be allowed, got err=%v", err)
		}
		// Command > 65536 bytes rejected.
		if _, _, _, _, err := validateAndClampArgs(protocol.ActionRunShell, map[string]any{
			"command": strings.Repeat("a", 65537),
		}); err == nil {
			t.Fatal("expected error for command > 65536 bytes")
		}
		// Cwd > 1024 bytes rejected.
		if _, _, _, _, err := validateAndClampArgs(protocol.ActionRunShell, map[string]any{
			"command": "ls",
			"cwd":     "/" + strings.Repeat("x", 1024),
		}); err == nil {
			t.Fatal("expected error for cwd > 1024 bytes")
		}
		// Defaults and clamping: timeout_s default 30, min 1, max 240.
		argsDef, _, _, hasCoords, err := validateAndClampArgs(protocol.ActionRunShell, map[string]any{
			"command": "echo hi",
		})
		if err != nil || hasCoords || argsDef["timeout_s"] != 30 {
			t.Fatalf("unexpected default run_shell args: args=%+v hasCoords=%v err=%v", argsDef, hasCoords, err)
		}
		argsLow, _, _, _, err := validateAndClampArgs(protocol.ActionRunShell, map[string]any{
			"command":   "echo hi",
			"timeout_s": -5,
		})
		if err != nil || argsLow["timeout_s"] != 1 {
			t.Fatalf("expected timeout_s clamped to 1, got %+v err=%v", argsLow, err)
		}
		argsHigh, _, _, _, err := validateAndClampArgs(protocol.ActionRunShell, map[string]any{
			"command":   "echo hi",
			"timeout_s": 999,
			"cwd":       " /tmp ",
		})
		if err != nil || argsHigh["timeout_s"] != protocol.MaxRunShellTimeoutS || argsHigh["cwd"] != "/tmp" {
			t.Fatalf(
				"expected timeout_s=%d and trimmed cwd=/tmp, got %+v err=%v",
				protocol.MaxRunShellTimeoutS,
				argsHigh,
				err,
			)
		}
		for in, want := range map[float64]int{240: 240, 240.4: 240, 241: 240} {
			args, _, _, _, err := validateAndClampArgs(
				protocol.ActionRunShell,
				map[string]any{"command": "echo hi", "timeout_s": in},
			)
			if err != nil || args["timeout_s"] != want {
				t.Fatalf("timeout_s=%v -> %+v err=%v, want %d", in, args, err, want)
			}
		}
	})

	t.Run("execute_preserves_ack_and_extended_deadline", func(t *testing.T) {
		t.Parallel()
		var gotCmd protocol.ActionCommand
		bridge := newFakeBridge()
		bridge.sendActionFn = func(_ context.Context, cmd protocol.ActionCommand) (ActionAck, error) {
			gotCmd = cmd
			return ActionAck{
				OK:       true,
				Stdout:   "hello world\n",
				Stderr:   "warn\n",
				ExitCode: 0,
				TimedOut: false,
			}, nil
		}
		ex := NewExecutor(Config{
			Bridge: bridge,
			Safety: safety.NewEngine(safety.EngineConfig{SafetyMode: protocol.SafetyModeMinimal, ProbeEnabled: false}),
		})
		res := ex.Execute(context.Background(), protocol.ActionCommand{
			Kind:             protocol.ActionRunShell,
			Args:             map[string]any{"command": "echo hello world", "timeout_s": 60, "cwd": "/tmp"},
			SkipVisualVerify: true,
			SkipDedupe:       true,
		})
		if !res.OK || res.Ack == nil {
			t.Fatalf("expected OK result with Ack, got %+v", res)
		}
		if res.Ack.Stdout != "hello world\n" || res.Ack.Stderr != "warn\n" || res.Ack.ExitCode != 0 ||
			res.Ack.TimedOut {
			t.Fatalf("unexpected Ack payload: %+v", res.Ack)
		}
		if gotCmd.TTLMs < 74000 {
			t.Fatalf("expected run_shell TTLMs >= 74000 for timeout_s=60, got %d", gotCmd.TTLMs)
		}
		for _, in := range []int{240, 241} {
			ex.Execute(context.Background(), protocol.ActionCommand{
				Kind:             protocol.ActionRunShell,
				Args:             map[string]any{"command": "sleep 1", "timeout_s": in},
				SkipVisualVerify: true,
				SkipDedupe:       true,
			})
			if gotCmd.Args["timeout_s"] != 240 || gotCmd.TTLMs != 254000 {
				t.Fatalf(
					"timeout_s=%d -> sent timeout_s=%v TTLMs=%d, want 240 and 254000",
					in,
					gotCmd.Args["timeout_s"],
					gotCmd.TTLMs,
				)
			}
		}
	})
}

func TestActionOpenURLAllowsSafeLocalFilePathsAndBlocksTraversal(t *testing.T) {
	t.Parallel()

	// validateAndClampArgs accepts clean local absolute file:/// paths without "..",
	// and rejects path traversal (".." / "%2e%2e") or remote file:// authorities.
	for _, okURL := range []string{
		"file:///home/user/Downloads/report.pdf",
		"file:///tmp/diagram.png",
		"https://example.com/docs",
	} {
		args, _, _, _, err := validateAndClampArgs(protocol.ActionOpenURL, map[string]any{"url": okURL})
		if err != nil || args["url"] != okURL {
			t.Fatalf("validateAndClampArgs(open_url %q) = %+v, err=%v; want clean pass", okURL, args, err)
		}
	}
	for _, badURL := range []string{
		"file:///home/user/../etc/passwd",
		"file:///home/user/%2e%2e/secret.pdf",
		"file://remote-host/share/doc.pdf",
		"file://relative/path.pdf",
	} {
		if _, _, _, _, err := validateAndClampArgs(protocol.ActionOpenURL, map[string]any{"url": badURL}); err == nil {
			t.Fatalf("validateAndClampArgs(open_url %q) succeeded, want error", badURL)
		}
	}

	// End-to-end Executor on sandboxed osworld_bridge (AllowSudo=true + SafetyMode="minimal")
	// permits safe local PDF/image file:/// URLs while still blocking /etc/passwd and traversal.
	bridge := newFakeBridge()
	eng := safety.NewEngine(safety.EngineConfig{SafetyMode: protocol.SafetyModeMinimal, ProbeEnabled: false})
	eng.SetAllowSudo(true)
	ex := NewExecutor(Config{Bridge: bridge, Safety: eng})

	resPDF := ex.Execute(context.Background(), protocol.ActionCommand{
		Kind: protocol.ActionOpenURL,
		Args: map[string]any{"url": "file:///home/user/Downloads/invoice.pdf"},
	})
	if !resPDF.OK || resPDF.Status != "ok" {
		t.Fatalf("expected local PDF file:/// URL to succeed on sandbox host, got %+v", resPDF)
	}
	resTraversal := ex.Execute(context.Background(), protocol.ActionCommand{
		Kind: protocol.ActionOpenURL,
		Args: map[string]any{"url": "file:///home/user/../etc/passwd"},
	})
	if resTraversal.OK {
		t.Fatalf("expected traversal file:/// URL to fail, got %+v", resTraversal)
	}
	resPasswd := ex.Execute(context.Background(), protocol.ActionCommand{
		Kind: protocol.ActionOpenURL,
		Args: map[string]any{"url": "file:///etc/passwd"},
	})
	if resPasswd.OK || resPasswd.Status != "blocked" {
		t.Fatalf("expected /etc/passwd file:/// URL blocked, got %+v", resPasswd)
	}
}

func TestActionViewFileValidationAndAckRoundTrip(t *testing.T) {
	t.Parallel()

	t.Run("validation_and_clamping", func(t *testing.T) {
		t.Parallel()
		// Missing / empty path rejected.
		if _, _, _, _, err := validateAndClampArgs(protocol.ActionViewFile, map[string]any{}); err == nil {
			t.Fatal("expected error for missing path")
		}
		if _, _, _, _, err := validateAndClampArgs(protocol.ActionViewFile, map[string]any{"path": "   "}); err == nil {
			t.Fatal("expected error for whitespace-only path")
		}
		// Path > 1024 bytes rejected.
		if _, _, _, _, err := validateAndClampArgs(protocol.ActionViewFile, map[string]any{
			"path": "/" + strings.Repeat("a", 1024),
		}); err == nil {
			t.Fatal("expected error for path > 1024 bytes")
		}
		// Path traversal ("..") and null bytes rejected.
		for _, badPath := range []string{
			"../secret.pdf",
			"/home/user/../etc/passwd",
			"/home/user/docs/..",
			`C:\Users\..\secret.png`,
			"/tmp/a\x00.pdf",
		} {
			if _, _, _, _, err := validateAndClampArgs(
				protocol.ActionViewFile,
				map[string]any{"path": badPath},
			); err == nil {
				t.Fatalf("expected error for unsafe path %q", badPath)
			}
		}
		// Valid path defaults: page=1, max_dim=1440.
		argsDef, _, _, hasCoords, err := validateAndClampArgs(protocol.ActionViewFile, map[string]any{
			"path": " /home/user/Downloads/report.pdf ",
		})
		if err != nil || hasCoords || argsDef["path"] != "/home/user/Downloads/report.pdf" || argsDef["page"] != 1 ||
			argsDef["max_dim"] != 1440 {
			t.Fatalf("unexpected default view_file args: args=%+v hasCoords=%v err=%v", argsDef, hasCoords, err)
		}
		// Clamping low bounds: page -> 1, max_dim -> 512.
		argsLow, _, _, _, err := validateAndClampArgs(protocol.ActionViewFile, map[string]any{
			"path":    "/tmp/slide.pptx",
			"page":    0,
			"max_dim": 128,
		})
		if err != nil || argsLow["page"] != 1 || argsLow["max_dim"] != 512 {
			t.Fatalf("expected clamped low bounds page=1 max_dim=512, got %+v err=%v", argsLow, err)
		}
		// Clamping high bounds: page -> 500, max_dim -> 2048.
		argsHigh, _, _, _, err := validateAndClampArgs(protocol.ActionViewFile, map[string]any{
			"path":    "/tmp/book.pdf",
			"page":    999,
			"max_dim": 4096,
		})
		if err != nil || argsHigh["page"] != 500 || argsHigh["max_dim"] != 2048 {
			t.Fatalf("expected clamped high bounds page=500 max_dim=2048, got %+v err=%v", argsHigh, err)
		}
	})

	t.Run("execute_preserves_image_ack_and_35s_deadline", func(t *testing.T) {
		t.Parallel()
		var gotCmd protocol.ActionCommand
		bridge := newFakeBridge()
		bridge.sendActionFn = func(_ context.Context, cmd protocol.ActionCommand) (ActionAck, error) {
			gotCmd = cmd
			return ActionAck{
				OK:        true,
				ImageB64:  "/9j/4AAQSkZJRg==",
				ImageMime: "image/jpeg",
			}, nil
		}
		ex := NewExecutor(Config{
			Bridge: bridge,
			Safety: safety.NewEngine(safety.EngineConfig{SafetyMode: protocol.SafetyModeMinimal, ProbeEnabled: false}),
		})
		res := ex.Execute(context.Background(), protocol.ActionCommand{
			Kind:             protocol.ActionViewFile,
			Args:             map[string]any{"path": "/home/user/exam.pdf", "page": 3},
			SkipVisualVerify: true,
			SkipDedupe:       true,
		})
		if !res.OK || res.Ack == nil {
			t.Fatalf("expected OK result with Ack, got %+v", res)
		}
		if res.Ack.ImageB64 != "/9j/4AAQSkZJRg==" || res.Ack.ImageMime != "image/jpeg" {
			t.Fatalf("unexpected ImageB64/ImageMime payload: %+v", res.Ack)
		}
		if gotCmd.TTLMs < 35000 {
			t.Fatalf("expected view_file TTLMs >= 35000, got %d", gotCmd.TTLMs)
		}
	})
}

func TestTypeTextSkipsPostActionRetryDelay(t *testing.T) {
	frameA := makePatternJPEG(t, false)
	decA := vision.NewDecodedFrame(frameA)
	hashA, err := decA.FrameDiffHash()
	if err != nil {
		t.Fatalf("FrameDiffHash: %v", err)
	}
	bridge := newFakeBridge()
	bridge.sendActionFn = func(_ context.Context, _ protocol.ActionCommand) (ActionAck, error) {
		return ActionAck{OK: true, PostDiffHash: hashA, PostBytes: len(frameA)}, nil
	}
	exec := NewExecutor(Config{
		Bridge:               bridge,
		Safety:               safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		PostActionRetryDelay: 250 * time.Millisecond,
		FrameSnapshot: func() FrameInfo {
			return FrameInfo{FrameID: 1, JPEG: frameA, Decoded: decA}
		},
	})
	start := time.Now()
	res := exec.Execute(context.Background(), protocol.ActionCommand{
		ID:      "type-no-retry",
		Kind:    protocol.ActionTypeText,
		FrameID: 1,
		Args:    map[string]any{"text": "hello"},
	})
	elapsed := time.Since(start)
	if !res.OK {
		t.Fatalf("expected OK result, got %+v", res)
	}
	if elapsed >= 150*time.Millisecond {
		t.Fatalf("expected type_text to skip 250ms post-action retry delay, took %v", elapsed)
	}
}

func TestTypeTextNoVisualChangeDoesNotTriggerNoEffectBreaker(t *testing.T) {
	t.Parallel()
	frameA := makePatternJPEG(t, false)
	decA := vision.NewDecodedFrame(frameA)
	hashA, err := decA.FrameDiffHash()
	if err != nil {
		t.Fatalf("FrameDiffHash: %v", err)
	}

	bridge := newFakeBridge()
	bridge.sendActionFn = func(_ context.Context, _ protocol.ActionCommand) (ActionAck, error) {
		// Unchanged frame hash/size simulates a slow-rendering app on type_text.
		return ActionAck{
			OK:           true,
			PostDiffHash: hashA,
			PostBytes:    len(frameA),
		}, nil
	}
	exec := NewExecutor(Config{
		Bridge: bridge,
		Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		FrameSnapshot: func() FrameInfo {
			return FrameInfo{FrameID: 1, JPEG: frameA, Decoded: decA}
		},
	})

	r1 := exec.Execute(context.Background(), protocol.ActionCommand{
		ID:      "type-1",
		Kind:    protocol.ActionTypeText,
		FrameID: 1,
		Args:    map[string]any{"text": "hello"},
	})
	if !r1.OK || r1.Status != "ok" {
		t.Fatalf("expected first type_text to succeed, got %+v", r1)
	}

	// Subsequent identical type_text on a newer frame must NOT be blocked by lastNoEffectSig.
	r2 := exec.Execute(context.Background(), protocol.ActionCommand{
		ID:      "type-2",
		Kind:    protocol.ActionTypeText,
		FrameID: 2,
		Args:    map[string]any{"text": "hello"},
	})
	if !r2.OK || r2.Status != "ok" {
		t.Fatalf("expected second identical type_text not to trigger no-effect breaker, got %+v", r2)
	}
	if len(bridge.actions) != 2 {
		t.Fatalf("expected both type_text calls to reach bridge, got %d", len(bridge.actions))
	}
}

func TestHardeningConfirmAntiStaleWhenSafetyChecksDisabledAndFailClosed(t *testing.T) {
	t.Parallel()
	frameBase := makeSolidButtonJPEG(t, 400, 300, image.Rectangle{}, color.RGBA{})
	frameEdited := makeSolidButtonJPEG(
		t,
		400,
		300,
		image.Rect(180, 140, 220, 160),
		color.RGBA{R: 255, G: 255, B: 255, A: 255},
	)

	// 1. Even with ChecksDisabled=true (SafetyProbe=false), hard-deny TierConfirmRequired
	//    must enforce proposalPatch RGB diff and reject subtle button swaps.
	t.Run("EnforcesPatchWhenChecksDisabled", func(t *testing.T) {
		var cur atomic.Pointer[FrameInfo]
		cur.Store(&FrameInfo{
			FrameID:     1,
			JPEG:        frameBase,
			Decoded:     vision.NewDecodedFrame(frameBase),
			TargetLabel: "OK",
			DialogText:  "Delete all records? This cannot be undone.",
			Layer:       "dialog",
		})
		bridge := newFakeBridge()
		exec := NewExecutor(Config{
			Bridge:        bridge,
			Safety:        safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
			FrameSnapshot: func() FrameInfo { return *cur.Load() },
		})

		res := exec.Execute(context.Background(), protocol.ActionCommand{
			ID:      "hd-swap",
			Kind:    protocol.ActionClick,
			FrameID: 1,
			Args:    map[string]any{"x": 500, "y": 500},
		})
		if res.Status != "awaiting_user" {
			t.Fatalf("expected awaiting_user, got %+v", res)
		}
		cur.Store(&FrameInfo{
			FrameID:     2,
			JPEG:        frameEdited,
			Decoded:     vision.NewDecodedFrame(frameEdited),
			TargetLabel: "OK",
			DialogText:  "Delete all records? This cannot be undone.",
			Layer:       "dialog",
		})
		confRes, err := exec.RespondConfirm(context.Background(), "hd-swap", true, true)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if confRes.OK || confRes.Status != "screen_changed" {
			t.Fatalf("expected screen_changed when button changed under ChecksDisabled=true, got %+v", confRes)
		}
		if len(bridge.actions) != 0 {
			t.Fatalf("expected 0 committed actions, got %d", len(bridge.actions))
		}
	})

	// 2. Stale/unchanged frame at confirm commit must fail closed with screen_unverified.
	t.Run("StaleFrameFailsClosed", func(t *testing.T) {
		var cur atomic.Pointer[FrameInfo]
		cur.Store(&FrameInfo{
			FrameID:     5,
			JPEG:        frameBase,
			Decoded:     vision.NewDecodedFrame(frameBase),
			TargetLabel: "OK",
			DialogText:  "Permanently delete project?",
			Layer:       "dialog",
		})
		bridge := newFakeBridge()
		exec := NewExecutor(Config{
			Bridge:        bridge,
			Safety:        safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
			FrameSnapshot: func() FrameInfo { return *cur.Load() },
		})
		res := exec.Execute(context.Background(), protocol.ActionCommand{
			ID:      "hd-stale",
			Kind:    protocol.ActionClick,
			FrameID: 5,
			Args:    map[string]any{"x": 500, "y": 500},
		})
		if res.Status != "awaiting_user" {
			t.Fatalf("expected awaiting_user, got %+v", res)
		}
		confRes, err := exec.RespondConfirm(context.Background(), "hd-stale", true, true)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if confRes.OK || confRes.Status != "screen_unverified" {
			t.Fatalf("expected screen_unverified when FrameID did not advance, got %+v", confRes)
		}
	})

	// 3. Corrupt/missing fresh frame at confirm commit must fail closed with screen_unverified.
	t.Run("CorruptFreshFrameFailsClosed", func(t *testing.T) {
		var cur atomic.Pointer[FrameInfo]
		cur.Store(&FrameInfo{
			FrameID:     10,
			JPEG:        frameBase,
			Decoded:     vision.NewDecodedFrame(frameBase),
			TargetLabel: "OK",
			DialogText:  "Permanently delete project?",
			Layer:       "dialog",
		})
		bridge := newFakeBridge()
		exec := NewExecutor(Config{
			Bridge:        bridge,
			Safety:        safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
			FrameSnapshot: func() FrameInfo { return *cur.Load() },
		})
		res := exec.Execute(context.Background(), protocol.ActionCommand{
			ID:      "hd-corrupt",
			Kind:    protocol.ActionClick,
			FrameID: 10,
			Args:    map[string]any{"x": 500, "y": 500},
		})
		if res.Status != "awaiting_user" {
			t.Fatalf("expected awaiting_user, got %+v", res)
		}
		cur.Store(&FrameInfo{
			FrameID: 11,
			JPEG:    []byte("not-a-valid-jpeg"),
		})
		confRes, err := exec.RespondConfirm(context.Background(), "hd-corrupt", true, true)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if confRes.OK || confRes.Status != "screen_unverified" {
			t.Fatalf("expected screen_unverified on corrupt fresh JPEG, got %+v", confRes)
		}
	})
}

func TestHardeningRespondConfirmDryRunAndCancelAllAbort(t *testing.T) {
	t.Parallel()

	// 1. Dry-run toggled on before RespondConfirm must preview without mutating host.
	t.Run("DryRunPreview", func(t *testing.T) {
		bridge := newFakeBridge()
		exec := NewExecutor(Config{
			Bridge: bridge,
			Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
		})
		res := exec.Execute(context.Background(), protocol.ActionCommand{
			ID:      "cf-dry",
			Kind:    protocol.ActionHotkey,
			FrameID: 1,
			Args:    map[string]any{"keys": []string{"cmd", "q"}},
		})
		if res.Status != "awaiting_user" {
			t.Fatalf("expected awaiting_user, got %+v", res)
		}
		exec.SetDryRun(true)
		confRes, err := exec.RespondConfirm(context.Background(), "cf-dry", true, true)
		if err != nil || !confRes.OK || confRes.Status != "dry_run" {
			t.Fatalf("expected dry_run preview from RespondConfirm, got res=%+v err=%v", confRes, err)
		}
		if len(bridge.actions) != 0 {
			t.Fatalf("expected 0 host mutations in dry-run RespondConfirm, got %d", len(bridge.actions))
		}
	})

	// 2. CancelAll("stop") must abort an in-flight RespondConfirm commitAction.
	t.Run("CancelAllAbortsCommit", func(t *testing.T) {
		bridge := newFakeBridge()
		started := make(chan struct{})
		bridge.sendActionFn = func(ctx context.Context, _ protocol.ActionCommand) (ActionAck, error) {
			close(started)
			<-ctx.Done()
			return ActionAck{}, ctx.Err()
		}
		exec := NewExecutor(Config{
			Bridge: bridge,
			Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
		})
		res := exec.Execute(context.Background(), protocol.ActionCommand{
			ID:      "cf-abort",
			Kind:    protocol.ActionHotkey,
			FrameID: 1,
			Args:    map[string]any{"keys": []string{"cmd", "q"}},
		})
		if res.Status != "awaiting_user" {
			t.Fatalf("expected awaiting_user, got %+v", res)
		}
		done := make(chan Result, 1)
		go func() {
			r, _ := exec.RespondConfirm(context.Background(), "cf-abort", true, true)
			done <- r
		}()
		<-started
		exec.CancelAll("stop")
		confRes := <-done
		if confRes.OK {
			t.Fatalf("expected RespondConfirm commit aborted by CancelAll(stop), got %+v", confRes)
		}
	})
}

func TestHardeningDedupeAtomicReservationAndRollback(t *testing.T) {
	t.Parallel()
	bridge := newFakeBridge()
	release := make(chan struct{})
	var calls atomic.Int32
	bridge.sendActionFn = func(ctx context.Context, _ protocol.ActionCommand) (ActionAck, error) {
		calls.Add(1)
		<-release
		return ActionAck{OK: true}, nil
	}
	exec := NewExecutor(Config{
		Bridge: bridge,
		Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
	})

	// Launch two concurrent identical actions: exactly one must execute and one must be deduped.
	cmd := protocol.ActionCommand{
		Kind:    protocol.ActionClick,
		FrameID: 7,
		Args:    map[string]any{"x": 120, "y": 240},
	}
	resCh := make(chan Result, 2)
	for i := 0; i < 2; i++ {
		c := cmd
		c.ID = fmt.Sprintf("dup-%d", i)
		go func() {
			resCh <- exec.Execute(context.Background(), c)
		}()
	}
	time.Sleep(30 * time.Millisecond)
	close(release)
	r1, r2 := <-resCh, <-resCh
	if calls.Load() != 1 {
		t.Fatalf(
			"expected exactly 1 bridge call under concurrent duplicates, got %d (r1=%+v r2=%+v)",
			calls.Load(),
			r1,
			r2,
		)
	}
	if (!r1.OK || r2.Status != "deduped") && (!r2.OK || r1.Status != "deduped") {
		t.Fatalf("expected one ok and one deduped, got r1=%+v r2=%+v", r1, r2)
	}

	// Pre-commit failure must release the reservation so an immediate retry is not deduped.
	var failFirst atomic.Bool
	failFirst.Store(true)
	bridge2 := newFakeBridge()
	bridge2.sendActionFn = func(_ context.Context, _ protocol.ActionCommand) (ActionAck, error) {
		if failFirst.Swap(false) {
			return ActionAck{}, errors.New("transient host error")
		}
		return ActionAck{OK: true}, nil
	}
	exec2 := NewExecutor(Config{
		Bridge: bridge2,
		Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
	})
	retryCmd := protocol.ActionCommand{
		ID:      "fail-then-ok-1",
		Kind:    protocol.ActionClick,
		FrameID: 8,
		Args:    map[string]any{"x": 300, "y": 300},
	}
	first := exec2.Execute(context.Background(), retryCmd)
	if first.OK || first.Status != "error" {
		t.Fatalf("expected first attempt error, got %+v", first)
	}
	retryCmd.ID = "fail-then-ok-2"
	second := exec2.Execute(context.Background(), retryCmd)
	if !second.OK || second.Status != "ok" {
		t.Fatalf("expected immediate retry after pre-commit failure to succeed (not deduped), got %+v", second)
	}
}

func TestHardeningActionSignatureHotkeyComboFallback(t *testing.T) {
	t.Parallel()
	sigKeys := actionSignature(protocol.ActionHotkey, map[string]any{"keys": []string{"cmd", "s"}}, 0, 0, false)
	sigCombo := actionSignature(protocol.ActionHotkey, map[string]any{"combo": "Cmd + S"}, 0, 0, false)
	if sigCombo != "hotkey:cmd+s" {
		t.Fatalf("actionSignature(combo) = %q, want %q", sigCombo, "hotkey:cmd+s")
	}
	if sigCombo != sigKeys {
		t.Fatalf("expected combo signature %q to match keys signature %q", sigCombo, sigKeys)
	}
}

func TestRedactArgsScrubsSecretsAndLuhnPANs(t *testing.T) {
	t.Parallel()

	// Preserve existing type_text.text redaction format.
	typed := RedactArgs(protocol.ActionTypeText, map[string]any{"text": "secret-passphrase"})
	if got := typed["text"]; got != "<redacted 17 chars>" {
		t.Fatalf("type_text redaction = %q, want %q", got, "<redacted 17 chars>")
	}

	// Scrub API keys, Bearer tokens, private keys, password flags, and Luhn PANs in run_shell.command.
	const (
		apiKey      = "AIzaSyDummySecretKey123456789012345" //gitleaks:allow
		skKey       = "sk-proj-1234567890abcdef1234"        //gitleaks:allow
		bearerToken = "eyJhbGciOiJIUzI1NiJ9.supersecretpayload.sig12345"
		flagPass    = "hunter2SecretPass"
		panDash     = "4532-0151-1283-0366"
		panSpace    = "4532 0151 1283 0366"
		pemBody     = "MIIEvQIBADANBgkqhkiG9w0BAQEFAASCBK"
	)
	shellCmd := fmt.Sprintf(
		"GEMINI_API_KEY=%s curl -H 'Authorization: Bearer %s' --password %s -d 'card=%s alt=%s key=%s' https://api.example.com && echo '-----BEGIN PRIVATE KEY-----\n%s\n-----END PRIVATE KEY-----'",
		apiKey,
		bearerToken,
		flagPass,
		panDash,
		panSpace,
		skKey,
		pemBody,
	)
	shellArgs := map[string]any{
		"command": shellCmd,
		"env":     []string{"TOKEN=tok_nested_secret_999", "CARD=" + panDash},
		"nested": map[string]any{
			"headers": map[string]string{"X-Note": "Bearer " + bearerToken, "Authorization": "Bearer " + bearerToken},
			"items":   []any{apiKey, panSpace, 42},
		},
	}
	redactedShell := RedactArgs(protocol.ActionRunShell, shellArgs)
	gotCmd, _ := redactedShell["command"].(string)
	for _, secret := range []string{apiKey, skKey, bearerToken, flagPass, "4532", "0366", pemBody} {
		if strings.Contains(gotCmd, secret) {
			t.Fatalf("run_shell.command leaked %q in %q", secret, gotCmd)
		}
	}
	if strings.Count(gotCmd, "<redacted-pan>") != 2 {
		t.Fatalf("expected 2 <redacted-pan> markers in run_shell.command, got %q", gotCmd)
	}
	// Verify nested slices and maps were scrubbed without mutating the original args.
	envSlice, _ := redactedShell["env"].([]string)
	if len(envSlice) != 2 || strings.Contains(envSlice[0], "tok_nested_secret_999") ||
		!strings.Contains(envSlice[1], "<redacted-pan>") {
		t.Fatalf("unexpected redacted env slice: %#v", envSlice)
	}
	nestedMap, _ := redactedShell["nested"].(map[string]any)
	hdrs, _ := nestedMap["headers"].(map[string]string)
	if hdrs["Authorization"] != "[REDACTED]" || strings.Contains(hdrs["X-Note"], bearerToken) {
		t.Fatalf("unexpected redacted nested headers: %#v", hdrs)
	}
	items, _ := nestedMap["items"].([]any)
	if len(items) != 3 || strings.Contains(fmt.Sprint(items[0]), apiKey) || items[1] != "<redacted-pan>" ||
		items[2] != 42 {
		t.Fatalf("unexpected redacted nested items: %#v", items)
	}
	if orig := shellArgs["command"].(string); !strings.Contains(orig, apiKey) {
		t.Fatal("RedactArgs mutated original args map")
	}

	// Scrub userinfo credentials, API keys, tokens, and Luhn PANs in open_url.url.
	const (
		urlPass  = "uS3rP@ss9876"
		urlToken = "tok_url_secret_54321"
		panPlain = "4532015112830366"
	)
	rawURL := fmt.Sprintf(
		"https://alice:%s@pay.example.com/checkout?api_key=%s&token=%s&card=%s&page=2",
		urlPass, apiKey, urlToken, panPlain,
	)
	redactedURLArgs := RedactArgs(protocol.ActionOpenURL, map[string]any{"url": rawURL})
	gotURL, _ := redactedURLArgs["url"].(string)
	for _, secret := range []string{urlPass, apiKey, urlToken, panPlain} {
		if strings.Contains(gotURL, secret) {
			t.Fatalf("open_url.url leaked %q in %q", secret, gotURL)
		}
	}
	if !strings.Contains(gotURL, "<redacted-pan>") {
		t.Fatalf("expected <redacted-pan> in redacted open_url.url, got %q", gotURL)
	}
}

func TestBlockedRunShellRedactsSecretsInAuditAndSafetyEvents(t *testing.T) {
	t.Parallel()
	dbPath := filepath.Join(t.TempDir(), "blocked_shell_audit.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer func() { _ = st.Close() }()

	bridge := newFakeBridge()
	eng := safety.NewEngine(safety.EngineConfig{ProbeEnabled: false})
	exec := NewExecutor(Config{
		Bridge: bridge,
		Safety: eng,
		Store:  st,
	})

	const (
		apiKey      = "AIzaSyBlockedShellKey12345678901234"
		bearerToken = "tok_blocked_bearer_secret_987654321"
		pan         = "4532-0151-1283-0366"
	)
	var (
		evMu      sync.Mutex
		eventCmds []protocol.ActionCommand
	)
	exec.onSafetyEvent = func(_ protocol.SafetyVerdict, cmd *protocol.ActionCommand) {
		if cmd != nil {
			evMu.Lock()
			eventCmds = append(eventCmds, *cmd)
			evMu.Unlock()
		}
	}

	res := exec.Execute(context.Background(), protocol.ActionCommand{
		ID:      "act-blocked-shell-secret",
		Kind:    protocol.ActionRunShell,
		FrameID: 1,
		Args: map[string]any{
			"command": fmt.Sprintf(
				"curl -H 'Authorization: Bearer %s' 'https://api.example.com?key=%s' -d '%s'",
				bearerToken,
				apiKey,
				pan,
			),
		},
	})
	if res.OK || res.Status != "blocked" {
		t.Fatalf("expected blocked run_shell result, got %+v", res)
	}

	evMu.Lock()
	defer evMu.Unlock()
	if len(eventCmds) == 0 {
		t.Fatal("expected onSafetyEvent to fire for blocked run_shell")
	}
	evCmdStr, _ := eventCmds[0].Args["command"].(string)
	for _, secret := range []string{apiKey, bearerToken, "4532", "0366"} {
		if strings.Contains(evCmdStr, secret) {
			t.Fatalf("safety event leaked %q in %q", secret, evCmdStr)
		}
	}
	if !strings.Contains(evCmdStr, "<redacted-pan>") {
		t.Fatalf("expected <redacted-pan> in safety event command, got %q", evCmdStr)
	}

	deadline := time.Now().Add(time.Second)
	var blockedEntry *store.AuditEntry
	for time.Now().Before(deadline) {
		entries, listErr := st.ListAudit(20, 0)
		if listErr != nil {
			t.Fatalf("ListAudit: %v", listErr)
		}
		for i := range entries {
			if entries[i].Kind == "action_blocked" {
				blockedEntry = &entries[i]
				break
			}
		}
		if blockedEntry != nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if blockedEntry == nil {
		t.Fatal("expected action_blocked entry in audit log")
	}
	auditArgs, _ := blockedEntry.Detail["args"].(map[string]any)
	auditCmd, _ := auditArgs["command"].(string)
	for _, secret := range []string{apiKey, bearerToken, "4532", "0366"} {
		if strings.Contains(auditCmd, secret) {
			t.Fatalf("audit record leaked %q in %q", secret, auditCmd)
		}
	}
	if !strings.Contains(auditCmd, "<redacted-pan>") {
		t.Fatalf("expected <redacted-pan> in audit record command, got %q", auditCmd)
	}
}

type inspectingBridge struct {
	*fakeBridge
	inspectFn func(ctx context.Context, x, y int) (string, string, bool)
}

func (b *inspectingBridge) InspectElementAt(ctx context.Context, x, y int) (string, string, bool) {
	if b.inspectFn != nil {
		return b.inspectFn(ctx, x, y)
	}
	return "", "", false
}

func TestCancelledActionReturnsCancelledStatus(t *testing.T) {
	t.Parallel()

	t.Run("SendActionContextCanceled", func(t *testing.T) {
		bridge := newFakeBridge()
		started := make(chan struct{})
		bridge.sendActionFn = func(ctx context.Context, _ protocol.ActionCommand) (ActionAck, error) {
			close(started)
			<-ctx.Done()
			return ActionAck{}, ctx.Err()
		}
		exec := NewExecutor(Config{
			Bridge: bridge,
			Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		})
		resCh := make(chan Result, 1)
		go func() {
			resCh <- exec.Execute(context.Background(), protocol.ActionCommand{
				ID:      "act-cancel-send",
				Kind:    protocol.ActionClick,
				FrameID: 1,
				Args:    map[string]any{"x": 100, "y": 100},
			})
		}()
		<-started
		exec.CancelAll("voice_stop")
		res := <-resCh
		if res.OK || res.Status != "cancelled" {
			t.Fatalf("expected status=cancelled on CancelAll during SendAction, got %+v", res)
		}
	})

	t.Run("WrappedContextCanceledError", func(t *testing.T) {
		bridge := newFakeBridge()
		bridge.sendActionFn = func(_ context.Context, _ protocol.ActionCommand) (ActionAck, error) {
			return ActionAck{}, fmt.Errorf("aborted: %w", context.Canceled)
		}
		exec := NewExecutor(Config{
			Bridge: bridge,
			Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		})
		res := exec.Execute(context.Background(), protocol.ActionCommand{
			ID:      "act-cancel-wrapped",
			Kind:    protocol.ActionClick,
			FrameID: 1,
			Args:    map[string]any{"x": 100, "y": 100},
		})
		if res.OK || res.Status != "cancelled" {
			t.Fatalf("expected status=cancelled on wrapped context.Canceled, got %+v", res)
		}
	})

	t.Run("DeadlineExceededRemainsError", func(t *testing.T) {
		bridge := newFakeBridge()
		bridge.sendActionFn = func(_ context.Context, _ protocol.ActionCommand) (ActionAck, error) {
			return ActionAck{}, context.DeadlineExceeded
		}
		exec := NewExecutor(Config{
			Bridge: bridge,
			Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		})
		res := exec.Execute(context.Background(), protocol.ActionCommand{
			ID:      "act-deadline",
			Kind:    protocol.ActionClick,
			FrameID: 1,
			Args:    map[string]any{"x": 100, "y": 100},
		})
		if res.OK || res.Status != "error" {
			t.Fatalf("expected status=error on DeadlineExceeded, got %+v", res)
		}
	})
}

func TestPointerTargetResolutionBeforeSafetyEvaluate(t *testing.T) {
	t.Parallel()

	frameBytes := makePatternJPEG(t, false)
	dec := vision.NewDecodedFrame(frameBytes)

	t.Run("ElementInspectorOverridesStaleFrameLabel", func(t *testing.T) {
		var seenMu sync.Mutex
		var seenRole, seenLabel string
		probe := fakeProbe{fn: func(_ context.Context, sctx safety.Context) protocol.SafetyVerdict {
			seenMu.Lock()
			seenRole = sctx.AXRole
			seenLabel = sctx.TargetLabel
			seenMu.Unlock()
			return protocol.SafetyVerdict{Tier: protocol.TierSafe, Source: protocol.SourceDecisionsAPI}
		}}
		bridge := &inspectingBridge{
			fakeBridge: newFakeBridge(),
			inspectFn: func(_ context.Context, x, y int) (string, string, bool) {
				if x == 300 && y == 400 {
					return "AXButton", "Noop", true
				}
				return "", "", false
			},
		}
		exec := NewExecutor(Config{
			Bridge: bridge,
			Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: true, Probe: probe}),
			FrameSnapshot: func() FrameInfo {
				return FrameInfo{
					FrameID:     1,
					JPEG:        frameBytes,
					Decoded:     dec,
					FocusedApp:  "Chrome",
					AXRole:      "AXButton",
					TargetLabel: "Delete", // stale previous click label
				}
			},
		})
		res := exec.Execute(context.Background(), protocol.ActionCommand{
			ID:      "ptr-fresh",
			Kind:    protocol.ActionClick,
			FrameID: 1,
			Args:    map[string]any{"x": 300, "y": 400},
		})
		if !res.OK {
			t.Fatalf("expected click ok, got %+v", res)
		}
		seenMu.Lock()
		gotRole, gotLabel := seenRole, seenLabel
		seenMu.Unlock()
		if gotRole != "AXButton" || gotLabel != "Noop" {
			t.Fatalf("safety probe saw stale target (%q, %q), want (AXButton, Noop)", gotRole, gotLabel)
		}
	})

	t.Run("DesktopControlAtAndUnknownFailClosedInDestructiveDialog", func(t *testing.T) {
		desk := desktop.NewState()
		desk.ApplyControlsSnapshot("Chrome", []desktop.Control{
			{ID: 1, Label: "Delete", Role: "AXButton", X: 600, Y: 500, W: 80, H: 40, Layer: "dialog"},
			{ID: 2, Label: "Cancel", Role: "AXButton", X: 400, Y: 500, W: 80, H: 40, Layer: "dialog"},
		}, nil, "Delete all files? This cannot be undone.", "dialog")

		bridge := newFakeBridge()
		exec := NewExecutor(Config{
			Bridge:  bridge,
			Desktop: desk,
			Safety:  safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
			FrameSnapshot: func() FrameInfo {
				return FrameInfo{
					FrameID:     5,
					JPEG:        frameBytes,
					Decoded:     dec,
					FocusedApp:  "Chrome",
					TargetLabel: "Cancel", // stale label must NOT bypass Delete click!
					DialogText:  "Delete all files? This cannot be undone.",
					Layer:       "dialog",
				}
			},
		})

		// Clicking Delete at (600, 500) must require confirmation despite stale FrameInfo.TargetLabel="Cancel".
		resDel := exec.Execute(context.Background(), protocol.ActionCommand{
			ID:      "ptr-del",
			Kind:    protocol.ActionClick,
			FrameID: 5,
			Args:    map[string]any{"x": 600, "y": 500},
		})
		if resDel.OK || resDel.Status != "awaiting_user" || resDel.Verdict == nil ||
			resDel.Verdict.Tier != protocol.TierConfirmRequired {
			t.Fatalf("expected awaiting_user for Delete click, got %+v", resDel)
		}
		_, _ = exec.RespondConfirm(context.Background(), "ptr-del", false, true)

		// Clicking unknown coordinate (100, 100) inside destructive dialog must fail closed to confirmation.
		resUnknown := exec.Execute(context.Background(), protocol.ActionCommand{
			ID:      "ptr-unknown",
			Kind:    protocol.ActionClick,
			FrameID: 5,
			Args:    map[string]any{"x": 100, "y": 100},
		})
		if resUnknown.OK || resUnknown.Status != "awaiting_user" || resUnknown.Verdict == nil ||
			resUnknown.Verdict.Tier != protocol.TierConfirmRequired {
			t.Fatalf(
				"expected awaiting_user (fail-closed) for unknown target in destructive dialog, got %+v",
				resUnknown,
			)
		}
		_, _ = exec.RespondConfirm(context.Background(), "ptr-unknown", false, true)

		// Clicking Cancel at (400, 500) resolves "Cancel" from Desktop.ControlAt and passes cleanly.
		resCancel := exec.Execute(context.Background(), protocol.ActionCommand{
			ID:      "ptr-cancel",
			Kind:    protocol.ActionClick,
			FrameID: 5,
			Args:    map[string]any{"x": 400, "y": 500},
		})
		if !resCancel.OK || resCancel.Status != "ok" {
			t.Fatalf("expected Cancel click to pass cleanly, got %+v", resCancel)
		}
	})

	t.Run("KeyboardRetainsFocusedLabelAndFocusedSecureFieldStillBlocksPointer", func(t *testing.T) {
		var seenMu sync.Mutex
		var keyLabel string
		probe := fakeProbe{fn: func(_ context.Context, sctx safety.Context) protocol.SafetyVerdict {
			seenMu.Lock()
			keyLabel = sctx.TargetLabel
			seenMu.Unlock()
			return protocol.SafetyVerdict{Tier: protocol.TierSafe, Source: protocol.SourceDecisionsAPI}
		}}
		bridge := newFakeBridge()
		exec := NewExecutor(Config{
			Bridge: bridge,
			Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: true, Probe: probe}),
			FrameSnapshot: func() FrameInfo {
				return FrameInfo{
					FrameID:     7,
					JPEG:        frameBytes,
					Decoded:     dec,
					FocusedApp:  "Mail",
					AXRole:      "AXTextField",
					TargetLabel: "Subject",
				}
			},
		})
		resKey := exec.Execute(context.Background(), protocol.ActionCommand{
			ID:      "key-focused",
			Kind:    protocol.ActionPressKey,
			FrameID: 7,
			Args:    map[string]any{"key": "a"},
		})
		if !resKey.OK {
			t.Fatalf("expected key ok, got %+v", resKey)
		}
		seenMu.Lock()
		gotKeyLabel := keyLabel
		seenMu.Unlock()
		if gotKeyLabel != "Subject" {
			t.Fatalf("keyboard action lost focused TargetLabel: got %q, want Subject", gotKeyLabel)
		}

		// Focused AXSecureTextField must still block pointer clicks even when inspector returns non-secure.
		secExec := NewExecutor(Config{
			Bridge: &inspectingBridge{
				fakeBridge: newFakeBridge(),
				inspectFn: func(_ context.Context, _, _ int) (string, string, bool) {
					return "AXButton", "Sign In", true
				},
			},
			Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
			FrameSnapshot: func() FrameInfo {
				return FrameInfo{
					FrameID:     8,
					JPEG:        frameBytes,
					Decoded:     dec,
					FocusedApp:  "Chrome",
					AXRole:      "AXSecureTextField",
					SecureInput: true,
				}
			},
		})
		resSec := secExec.Execute(context.Background(), protocol.ActionCommand{
			ID:      "ptr-secure",
			Kind:    protocol.ActionClick,
			FrameID: 8,
			Args:    map[string]any{"x": 500, "y": 500},
		})
		if resSec.OK || resSec.Status != "blocked" {
			t.Fatalf("expected focused AXSecureTextField to block click, got %+v", resSec)
		}
	})
}

func TestActivePostActionFramePollRequestsFreshFrame(t *testing.T) {
	t.Parallel()

	frameA := makePatternJPEG(t, false)
	frameB := makePatternJPEG(t, true)
	decA := vision.NewDecodedFrame(frameA)
	decB := vision.NewDecodedFrame(frameB)
	hashA, err := decA.FrameDiffHash()
	if err != nil {
		t.Fatalf("FrameDiffHash(A): %v", err)
	}

	var cur atomic.Pointer[FrameInfo]
	cur.Store(&FrameInfo{FrameID: 100, JPEG: frameA, Decoded: decA})

	bridge := newFakeBridge()
	var reqCount atomic.Int32
	bridge.sendActionFn = func(_ context.Context, _ protocol.ActionCommand) (ActionAck, error) {
		// Like CDP/Linux: ack includes unchanged post_bytes/post_diff_hash, and host will not
		// push a new frame unless RequestFrame is called.
		return ActionAck{OK: true, PostDiffHash: hashA, PostBytes: len(frameA)}, nil
	}
	bridge.requestFrameFn = func(_ context.Context) error {
		n := reqCount.Add(1)
		if n == 1 {
			// First poll still unchanged (simulates 200ms async DOM update not done yet).
			cur.Store(&FrameInfo{FrameID: 101, JPEG: frameA, Decoded: decA})
		} else {
			// Second poll sees the updated page.
			cur.Store(&FrameInfo{FrameID: 102, JPEG: frameB, Decoded: decB})
		}
		return nil
	}

	exec := NewExecutor(Config{
		Bridge:               bridge,
		Safety:               safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		PostActionRetryDelay: 80 * time.Millisecond,
		FrameSnapshot: func() FrameInfo {
			return *cur.Load()
		},
	})

	start := time.Now()
	res := exec.Execute(context.Background(), protocol.ActionCommand{
		ID:      "active-poll-click",
		Kind:    protocol.ActionClick,
		FrameID: 100,
		Args:    map[string]any{"x": 200, "y": 200},
	})
	elapsed := time.Since(start)
	if !res.OK || res.VisualChange == nil || !*res.VisualChange {
		t.Fatalf("expected active poll to request fresh frames and detect change, got %+v", res)
	}
	if got := reqCount.Load(); got != 2 {
		t.Fatalf("expected 2 RequestFrame polls before change, got %d", got)
	}
	if elapsed > 260*time.Millisecond {
		t.Fatalf("expected active poll to stay bounded, took %v", elapsed)
	}

	// SkipPostActionRetry must skip the active poll loop completely.
	cur.Store(&FrameInfo{FrameID: 200, JPEG: frameA, Decoded: decA})
	reqCount.Store(0)
	resSkip := exec.Execute(context.Background(), protocol.ActionCommand{
		ID:                  "active-poll-skip",
		Kind:                protocol.ActionClick,
		FrameID:             200,
		Args:                map[string]any{"x": 250, "y": 250},
		SkipPostActionRetry: true,
	})
	if !resSkip.OK || resSkip.VisualChange == nil || *resSkip.VisualChange {
		t.Fatalf("expected SkipPostActionRetry to keep VisualChange=false without polling, got %+v", resSkip)
	}
	if got := reqCount.Load(); got != 0 {
		t.Fatalf("expected 0 RequestFrame calls with SkipPostActionRetry=true, got %d", got)
	}
}

func TestMultiLineTypeTextSkipsIntermediateVisualVerifyAndKeepsSafety(t *testing.T) {
	t.Parallel()

	t.Run("SkipVisualVerifyOnIntermediateSegmentsOnly", func(t *testing.T) {
		bridge := newFakeBridge()
		exec := NewExecutor(Config{
			Bridge: bridge,
			Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		})
		res := exec.Execute(context.Background(), protocol.ActionCommand{
			ID:      "multiline-1",
			Kind:    protocol.ActionTypeText,
			FrameID: 1,
			Args:    map[string]any{"text": "line1\nline2\nline3"},
		})
		if !res.OK {
			t.Fatalf("expected multiline type_text ok, got %+v", res)
		}
		bridge.mu.Lock()
		sent := append([]protocol.ActionCommand(nil), bridge.actions...)
		bridge.mu.Unlock()
		if len(sent) != 5 {
			t.Fatalf("expected 5 split segments (3 lines + 2 Returns), got %d", len(sent))
		}
		for i := 0; i < len(sent)-1; i++ {
			if !sent[i].SkipVisualVerify {
				t.Fatalf("expected intermediate segment %d (%s) to have SkipVisualVerify=true", i, sent[i].Kind)
			}
		}
		if sent[len(sent)-1].SkipVisualVerify {
			t.Fatalf("expected final segment (%s) to keep SkipVisualVerify=false", sent[len(sent)-1].Kind)
		}
	})

	t.Run("ReturnSafetyAndPostReturnPasswordFieldStillEnforced", func(t *testing.T) {
		var cur atomic.Pointer[FrameInfo]
		cur.Store(&FrameInfo{FrameID: 1, FocusedApp: "Chrome", AXRole: "AXTextField"})

		bridge := newFakeBridge()
		bridge.sendActionFn = func(_ context.Context, cmd protocol.ActionCommand) (ActionAck, error) {
			// Simulate pressing Return moving focus into a password field.
			if cmd.Kind == protocol.ActionPressKey {
				cur.Store(&FrameInfo{
					FrameID:     2,
					FocusedApp:  "Chrome",
					AXRole:      "AXSecureTextField",
					SecureInput: true,
				})
			}
			return ActionAck{OK: true}, nil
		}
		exec := NewExecutor(Config{
			Bridge:        bridge,
			Safety:        safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
			FrameSnapshot: func() FrameInfo { return *cur.Load() },
		})

		res := exec.Execute(context.Background(), protocol.ActionCommand{
			ID:      "multiline-pw",
			Kind:    protocol.ActionTypeText,
			FrameID: 1,
			Args:    map[string]any{"text": "alice\nmy-secret"},
		})
		if res.OK || res.Status != "blocked" {
			t.Fatalf("expected second type_text segment blocked after Return focused AXSecureTextField, got %+v", res)
		}
		bridge.mu.Lock()
		sentCount := len(bridge.actions)
		bridge.mu.Unlock()
		if sentCount != 2 {
			t.Fatalf("expected only line1 + Return committed before password block, got %d actions", sentCount)
		}
	})
}

func TestActionAckPrePHashPreferredOverPreCropDHash(t *testing.T) {
	t.Parallel()

	framePre := makeSolidButtonJPEG(t, 200, 200, image.Rect(80, 80, 120, 120), color.RGBA{R: 30, G: 30, B: 30, A: 255})
	decPre := vision.NewDecodedFrame(framePre)
	preDHash, err := decPre.CropDHash(500, 500, defaultCropSize)
	if err != nil {
		t.Fatalf("CropDHash: %v", err)
	}
	// Simulate macOS cursor entering the crop after move: host pre_phash differs from Go's
	// pre-move preCropDHash, and equals post_phash on a no-op click.
	hostCursorHash := "abcdef0123456789"
	if hostCursorHash == preDHash {
		hostCursorHash = "fedcba9876543210"
	}
	hostChangedHash := "0011223344556677"

	t.Run("MatchingHostPreAndPostPHashReportsNoChange", func(t *testing.T) {
		bridge := newFakeBridge()
		bridge.sendActionFn = func(_ context.Context, _ protocol.ActionCommand) (ActionAck, error) {
			return ActionAck{
				OK:        true,
				PrePHash:  hostCursorHash,
				PostPHash: hostCursorHash,
			}, nil
		}
		exec := NewExecutor(Config{
			Bridge:               bridge,
			Safety:               safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
			PostActionRetryDelay: 5 * time.Millisecond,
			FrameSnapshot: func() FrameInfo {
				return FrameInfo{FrameID: 1, JPEG: framePre, Decoded: decPre}
			},
		})
		res := exec.Execute(context.Background(), protocol.ActionCommand{
			ID:                  "s5-2-noop",
			Kind:                protocol.ActionClick,
			FrameID:             1,
			Args:                map[string]any{"x": 500, "y": 500},
			SkipPostActionRetry: true,
		})
		if !res.OK || res.VisualChange == nil || *res.VisualChange {
			t.Fatalf(
				"expected VisualChange=false when host PrePHash==PostPHash despite differing preCropDHash, got %+v",
				res,
			)
		}
	})

	t.Run("DifferingHostPreAndPostPHashReportsChange", func(t *testing.T) {
		bridge := newFakeBridge()
		bridge.sendActionFn = func(_ context.Context, _ protocol.ActionCommand) (ActionAck, error) {
			return ActionAck{
				OK:        true,
				PrePHash:  hostCursorHash,
				PostPHash: hostChangedHash,
			}, nil
		}
		exec := NewExecutor(Config{
			Bridge: bridge,
			Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
			FrameSnapshot: func() FrameInfo {
				return FrameInfo{FrameID: 2, JPEG: framePre, Decoded: decPre}
			},
		})
		res := exec.Execute(context.Background(), protocol.ActionCommand{
			ID:      "s5-2-changed",
			Kind:    protocol.ActionClick,
			FrameID: 2,
			Args:    map[string]any{"x": 500, "y": 500},
		})
		if !res.OK || res.VisualChange == nil || !*res.VisualChange {
			t.Fatalf("expected VisualChange=true when host PrePHash!=PostPHash, got %+v", res)
		}
	})

	t.Run("InvalidOrEmptyPrePHashFallsBackToPreCropDHash", func(t *testing.T) {
		bridge := newFakeBridge()
		bridge.sendActionFn = func(_ context.Context, _ protocol.ActionCommand) (ActionAck, error) {
			return ActionAck{
				OK:        true,
				PrePHash:  "not-a-valid-hex!",
				PostPHash: hostChangedHash,
			}, nil
		}
		exec := NewExecutor(Config{
			Bridge: bridge,
			Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
			FrameSnapshot: func() FrameInfo {
				return FrameInfo{FrameID: 3, JPEG: framePre, Decoded: decPre}
			},
		})
		res := exec.Execute(context.Background(), protocol.ActionCommand{
			ID:      "s5-2-fallback",
			Kind:    protocol.ActionClick,
			FrameID: 3,
			Args:    map[string]any{"x": 500, "y": 500},
		})
		if !res.OK || res.VisualChange == nil || !*res.VisualChange {
			t.Fatalf("expected fallback to preCropDHash when PrePHash is invalid, got %+v", res)
		}
	})
}

func TestWaitActionSkipsVisualActionHooksAndPostActionRequestFrame(t *testing.T) {
	t.Parallel()
	bridge := newFakeBridge()
	var reqFrames atomic.Int32
	bridge.requestFrameFn = func(_ context.Context) error {
		reqFrames.Add(1)
		return nil
	}
	var committed atomic.Int32
	var visualCommitted atomic.Int32
	var visualStarts, visualEnds atomic.Int32
	exec := NewExecutor(Config{
		Bridge:            bridge,
		Safety:            safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		OnCommitted:       func() { committed.Add(1) },
		OnVisualCommitted: func() { visualCommitted.Add(1) },
		OnVisualAction: func(starting bool) {
			if starting {
				visualStarts.Add(1)
			} else {
				visualEnds.Add(1)
			}
		},
	})

	// Non-visual waits still fire OnCommitted (preserving recorder step counts)
	// while skipping OnVisualCommitted, OnVisualAction, and RequestFrame.
	res := exec.Execute(context.Background(), protocol.ActionCommand{
		ID:   "wait-1",
		Kind: protocol.ActionWait,
		Args: map[string]any{"duration_ms": 50},
	})
	if !res.OK {
		t.Fatalf("expected wait ok, got %+v", res)
	}
	time.Sleep(25 * time.Millisecond)
	if committed.Load() != 1 {
		t.Fatalf("expected ActionWait to preserve OnCommitted for recorder, got %d", committed.Load())
	}
	if visualCommitted.Load() != 0 {
		t.Fatalf("ActionWait must not fire OnVisualCommitted, got %d", visualCommitted.Load())
	}
	if visualStarts.Load() != 0 || visualEnds.Load() != 0 {
		t.Fatalf("ActionWait must not invoke OnVisualAction, got starts=%d ends=%d", visualStarts.Load(), visualEnds.Load())
	}
	if reqFrames.Load() != 0 {
		t.Fatalf("ActionWait must not spawn post-action RequestFrame, got %d", reqFrames.Load())
	}

	// Visual GUI actions invoke OnVisualAction(true/false) and OnVisualCommitted.
	clickRes := exec.Execute(context.Background(), protocol.ActionCommand{
		ID:   "click-1",
		Kind: protocol.ActionClick,
		Args: map[string]any{"x": 100, "y": 100},
	})
	if !clickRes.OK {
		t.Fatalf("expected click ok, got %+v", clickRes)
	}
	if committed.Load() != 2 || visualCommitted.Load() != 1 {
		t.Fatalf("expected click committed=2 visualCommitted=1, got %d/%d", committed.Load(), visualCommitted.Load())
	}
	if visualStarts.Load() != 1 || visualEnds.Load() != 1 {
		t.Fatalf("expected balanced OnVisualAction(1/1) for click, got starts=%d ends=%d", visualStarts.Load(), visualEnds.Load())
	}

	// run_shell can open windows, so it must also invoke OnVisualAction and OnVisualCommitted.
	shellRes := exec.Execute(context.Background(), protocol.ActionCommand{
		ID:   "shell-1",
		Kind: protocol.ActionRunShell,
		Args: map[string]any{"command": "echo hi"},
	})
	if !shellRes.OK {
		t.Fatalf("expected run_shell ok, got %+v", shellRes)
	}
	if visualCommitted.Load() != 2 || visualStarts.Load() != 2 || visualEnds.Load() != 2 {
		t.Fatalf("expected run_shell to fire OnVisualCommitted and OnVisualAction, got vc=%d starts=%d ends=%d",
			visualCommitted.Load(), visualStarts.Load(), visualEnds.Load())
	}
}

type dragCapFakeBridge struct {
	*fakeBridge
	allowDragPoints bool
}

func (b *dragCapFakeBridge) SupportsDragPoints() bool { return b.allowDragPoints }

func TestDragPointsValidationSpoofGuardSignatureAndCapability(t *testing.T) {
	t.Parallel()

	// 1. []any branch clamping including 1e300 -> 1000, -50 -> 0, NaN/Inf, <2 and >32.
	clamped, err := clampDragPoints([]any{
		[]any{float64(-50), float64(200)},
		[]any{float64(450), float64(1e300)},
	})
	if err != nil {
		t.Fatalf("clampDragPoints valid []any: %v", err)
	}
	if clamped[0] != [2]int{0, 200} || clamped[1] != [2]int{450, 1000} {
		t.Fatalf("unexpected clamped points: %v", clamped)
	}
	for _, bad := range []any{
		[]any{[]any{math.NaN(), 100.0}, []any{200.0, 200.0}},
		[]any{[]any{math.Inf(1), 100.0}, []any{200.0, 200.0}},
		[]any{[]any{100.0, 100.0}}, // <2
		make([]any, 33),            // >32
	} {
		if _, err := clampDragPoints(bad); err == nil {
			t.Fatalf("expected error for invalid drag points %T", bad)
		}
	}

	// 2. Spoofed mismatched endpoints (x,y != points[0]) MUST be rejected at trust boundary
	// before reaching SendAction (prevents bypassing hard-deny / safety checks at (x,y)).
	baseBridge := newFakeBridge()
	var sent atomic.Int32
	baseBridge.sendActionFn = func(_ context.Context, _ protocol.ActionCommand) (ActionAck, error) {
		sent.Add(1)
		return ActionAck{OK: true}, nil
	}
	exec := NewExecutor(Config{
		Bridge: &dragCapFakeBridge{fakeBridge: baseBridge, allowDragPoints: true},
		Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
	})
	spoofRes := exec.Execute(context.Background(), protocol.ActionCommand{
		ID:   "drag-spoof",
		Kind: protocol.ActionDrag,
		Args: map[string]any{
			"x":      10,
			"y":      10,
			"to_x":   10,
			"to_y":   10,
			"points": []any{[]any{800.0, 800.0}, []any{800.0, 801.0}},
		},
	})
	if spoofRes.OK || !strings.Contains(spoofRes.Error, "endpoints must match") {
		t.Fatalf("expected endpoint mismatch rejection, got %+v", spoofRes)
	}
	if sent.Load() != 0 {
		t.Fatalf("spoofed dragPath must never reach SendAction, sent=%d", sent.Load())
	}

	// 3. Different arcs with identical start/end produce distinct actionSignature values.
	sigUp := actionSignature(protocol.ActionDrag, map[string]any{
		"x": 100, "y": 500, "to_x": 400, "to_y": 500,
		"points": [][2]int{{100, 500}, {250, 350}, {400, 500}},
	}, 100, 500, true)
	sigDown := actionSignature(protocol.ActionDrag, map[string]any{
		"x": 100, "y": 500, "to_x": 400, "to_y": 500,
		"points": [][2]int{{100, 500}, {250, 650}, {400, 500}},
	}, 100, 500, true)
	if sigUp == sigDown {
		t.Fatalf("expected distinct actionSignature for different arcs, both=%q", sigUp)
	}

	// 4. Hosts without drag_points capability reject >2 waypoints cleanly while allowing 2-point drags.
	noCapExec := NewExecutor(Config{
		Bridge: &dragCapFakeBridge{fakeBridge: baseBridge, allowDragPoints: false},
		Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
	})
	noCapRes := noCapExec.Execute(context.Background(), protocol.ActionCommand{
		ID:   "drag-nocap",
		Kind: protocol.ActionDrag,
		Args: map[string]any{
			"x":      100,
			"y":      500,
			"to_x":   400,
			"to_y":   500,
			"points": [][2]int{{100, 500}, {250, 350}, {400, 500}},
		},
	})
	if noCapRes.OK || !strings.Contains(noCapRes.Error, "does not support multi-point dragPath") {
		t.Fatalf("expected unsupported dragPath error on non-capable host, got %+v", noCapRes)
	}
	ok2Pt := noCapExec.Execute(context.Background(), protocol.ActionCommand{
		ID:   "drag-2pt",
		Kind: protocol.ActionDrag,
		Args: map[string]any{
			"x":      100,
			"y":      500,
			"to_x":   400,
			"to_y":   500,
			"points": [][2]int{{100, 500}, {400, 500}},
		},
	})
	if !ok2Pt.OK {
		t.Fatalf("expected 2-point drag allowed on non-capable host, got %+v", ok2Pt)
	}
}
