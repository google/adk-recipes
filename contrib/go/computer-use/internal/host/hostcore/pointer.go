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

// Package hostcore provides the shared, OS-agnostic host core used across
// ADK Computer Use's Linux and Chrome CDP desktop hosts: cubic Bezier cursor
// planning, normalized coordinate scaling, thread-safe pointer auto-yield with
// controller stick-drift absorption, 0600 credential persistence, 6-digit
// pairing, HMAC-SHA256 WebSocket authentication, and frame normalization.
package hostcore

import (
	"fmt"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/google/adk-recipes/contrib/go/computer-use/internal/protocol"
)

const (
	// DefaultIdleResumeAfter is the default idle duration after which a yielded
	// YieldTracker automatically resumes agent control.
	DefaultIdleResumeAfter = 1500 * time.Millisecond
	// DefaultSyntheticGrace is the default grace window after NoteSyntheticMove
	// during which cursor samples are ignored.
	DefaultSyntheticGrace = 250 * time.Millisecond

	defaultNativeWidth  = 1280
	defaultNativeHeight = 720

	thresholdSensitivePx      = 5.0
	thresholdStandardPx       = 28.0
	thresholdControllerPx     = 36.0
	controllerMaxDriftPxSec   = 25.0
	controllerMaxTotalDriftPx = 64.0
)

// Point is an integer pixel coordinate on a host display.
type Point struct {
	X int
	Y int
}

// PointerTolerance selects how much physical pointer movement triggers auto-yield.
type PointerTolerance string

const (
	ToleranceSensitive  PointerTolerance = "sensitive"
	ToleranceStandard   PointerTolerance = "standard"
	ToleranceController PointerTolerance = "controller"
)

// ParsePointerTolerance validates and normalizes a pointer tolerance preset.
// Empty input defaults to ToleranceStandard. On an unknown preset it returns
// ToleranceStandard along with a descriptive error.
func ParsePointerTolerance(raw string) (PointerTolerance, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", string(ToleranceStandard):
		return ToleranceStandard, nil
	case string(ToleranceSensitive):
		return ToleranceSensitive, nil
	case string(ToleranceController):
		return ToleranceController, nil
	default:
		return ToleranceStandard, fmt.Errorf(
			"invalid pointer tolerance %q (want sensitive, standard, or controller)",
			raw,
		)
	}
}

// ThresholdPx returns the immediate cursor displacement threshold in pixels.
func (p PointerTolerance) ThresholdPx() float64 {
	switch p {
	case ToleranceSensitive:
		return thresholdSensitivePx
	case ToleranceController:
		return thresholdControllerPx
	default:
		return thresholdStandardPx
	}
}

// ScaleNorm converts normalized 0..1000 coordinates to native physical pixel
// coordinates on a nativeW x nativeH display.
func ScaleNorm(normX, normY, nativeW, nativeH int) (int, int) {
	if nativeW <= 0 {
		nativeW = defaultNativeWidth
	}
	if nativeH <= 0 {
		nativeH = defaultNativeHeight
	}
	nx := clampInt(normX, 0, protocol.CoordMax)
	ny := clampInt(normY, 0, protocol.CoordMax)
	px := int(math.Round(float64(nx) / float64(protocol.CoordMax) * float64(nativeW-1)))
	py := int(math.Round(float64(ny) / float64(protocol.CoordMax) * float64(nativeH-1)))
	return clampInt(px, 0, nativeW-1), clampInt(py, 0, nativeH-1)
}

// BezierPath generates smooth cubic Bezier cursor steps from from to to along
// with the per-step sleep duration for the requested ActionSpeed.
func BezierPath(from, to Point, speed protocol.ActionSpeed) ([]Point, time.Duration) {
	var steps int
	var total time.Duration
	switch speed {
	case protocol.ActionSpeedDeliberate:
		steps = 20
		total = 320 * time.Millisecond
	case protocol.ActionSpeedFast:
		steps = 6
		total = 65 * time.Millisecond
	default:
		steps = 12
		total = 160 * time.Millisecond
	}

	dx := float64(to.X - from.X)
	dy := float64(to.Y - from.Y)
	dist := math.Hypot(dx, dy)
	if dist < 2 {
		return []Point{to}, 0
	}

	// Deterministic subtle perpendicular bow proportional to travel distance.
	arc := math.Min(dist*0.14, 48.0)
	nx := -dy / dist
	ny := dx / dist

	c1x := float64(from.X) + dx*0.28 + nx*arc
	c1y := float64(from.Y) + dy*0.28 + ny*arc
	c2x := float64(from.X) + dx*0.72 + nx*arc*0.4
	c2y := float64(from.Y) + dy*0.72 + ny*arc*0.4

	pts := make([]Point, 0, steps)
	for i := 1; i <= steps; i++ {
		t := float64(i) / float64(steps)
		// Smoothstep easing so pointer accelerates and settles naturally.
		u := t * t * (3 - 2*t)
		inv := 1 - u
		px := inv*inv*inv*float64(from.X) +
			3*inv*inv*u*c1x +
			3*inv*u*u*c2x +
			u*u*u*float64(to.X)
		py := inv*inv*inv*float64(from.Y) +
			3*inv*inv*u*c1y +
			3*inv*u*u*c2y +
			u*u*u*float64(to.Y)
		pts = append(pts, Point{X: int(math.Round(px)), Y: int(math.Round(py))})
	}
	pts[len(pts)-1] = to
	return pts, total / time.Duration(steps)
}

// TypingChunkDelay returns the inter-chunk delay for text typing matching the
// requested ActionSpeed (deliberate: 35ms, balanced: 10ms, fast: 0ms).
func TypingChunkDelay(speed protocol.ActionSpeed) time.Duration {
	switch speed {
	case protocol.ActionSpeedDeliberate:
		return 35 * time.Millisecond
	case protocol.ActionSpeedFast:
		return 0
	default:
		return 10 * time.Millisecond
	}
}

// ChunkTextRunes splits text into chunks of at most maxRunes Unicode code
// points without splitting multi-byte UTF-8 sequences.
func ChunkTextRunes(text string, maxRunes int) []string {
	if text == "" {
		return nil
	}
	if maxRunes <= 0 {
		maxRunes = 16
	}
	runes := []rune(text)
	if len(runes) <= maxRunes {
		return []string{text}
	}
	chunks := make([]string, 0, (len(runes)+maxRunes-1)/maxRunes)
	for i := 0; i < len(runes); i += maxRunes {
		end := i + maxRunes
		if end > len(runes) {
			end = len(runes)
		}
		chunks = append(chunks, string(runes[i:end]))
	}
	return chunks
}

// YieldEvent reports a pointer auto-yield transition from YieldTracker.Update.
type YieldEvent int

const (
	YieldNone YieldEvent = iota
	YieldYielded
	YieldResumed
)

// YieldOption configures optional YieldTracker parameters.
type YieldOption func(*YieldTracker)

// WithClock overrides the clock used by YieldTracker (defaults to time.Now).
func WithClock(fn func() time.Time) YieldOption {
	return func(t *YieldTracker) {
		if fn != nil {
			t.clock = fn
		}
	}
}

// WithIdleResume sets how long the cursor must stay stationary after yielding
// before YieldTracker emits YieldResumed (defaults to DefaultIdleResumeAfter).
func WithIdleResume(d time.Duration) YieldOption {
	return func(t *YieldTracker) {
		if d > 0 {
			t.idleResumeAfter = d
		}
	}
}

// WithSyntheticGrace sets the suppression window after NoteSyntheticMove
// (defaults to DefaultSyntheticGrace; 0 disables blind grace suppression).
func WithSyntheticGrace(d time.Duration) YieldOption {
	return func(t *YieldTracker) {
		if d >= 0 {
			t.syntheticGrace = d
		}
	}
}

// YieldTracker is a thread-safe physical pointer auto-yield state machine
// supporting sensitive (5px), standard (28px), and controller (36px + 25 px/s
// stick-drift anchor capped at 64px) tolerance modes.
type YieldTracker struct {
	mu              sync.Mutex
	tolerance       PointerTolerance
	clock           func() time.Time
	idleResumeAfter time.Duration
	syntheticGrace  time.Duration

	hasAnchor       bool
	initialAnchorX  float64
	initialAnchorY  float64
	anchorX         float64
	anchorY         float64
	prevX           float64
	prevY           float64
	lastSampleAt    time.Time
	lastSyntheticAt time.Time
	lastActivityAt  time.Time
	yielded         bool
}

// NewYieldTracker constructs a YieldTracker with the requested tolerance preset.
func NewYieldTracker(tol PointerTolerance, opts ...YieldOption) *YieldTracker {
	parsed, _ := ParsePointerTolerance(string(tol))
	tr := &YieldTracker{
		tolerance:       parsed,
		clock:           time.Now,
		idleResumeAfter: DefaultIdleResumeAfter,
		syntheticGrace:  DefaultSyntheticGrace,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(tr)
		}
	}
	return tr
}

// SetTolerance updates the active tolerance preset and clears the current anchor.
func (t *YieldTracker) SetTolerance(tol PointerTolerance) {
	parsed, _ := ParsePointerTolerance(string(tol))
	t.mu.Lock()
	t.tolerance = parsed
	t.hasAnchor = false
	t.mu.Unlock()
}

// Tolerance returns the active PointerTolerance preset.
func (t *YieldTracker) Tolerance() PointerTolerance {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.tolerance
}

// IsYielded reports whether the tracker is currently in the yielded state.
func (t *YieldTracker) IsYielded() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.yielded
}

// HasAnchor reports whether an anchor point has been captured.
func (t *YieldTracker) HasAnchor() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.hasAnchor
}

// Reset clears the anchor, yield state, and activity timestamps.
func (t *YieldTracker) Reset() {
	t.mu.Lock()
	t.hasAnchor = false
	t.yielded = false
	t.lastActivityAt = time.Time{}
	t.lastSyntheticAt = time.Time{}
	t.mu.Unlock()
}

// NoteSyntheticMove records that the host just injected synthetic pointer
// motion, suppressing yield transitions for the synthetic grace window and
// re-anchoring on the first post-grace sample.
func (t *YieldTracker) NoteSyntheticMove() {
	t.mu.Lock()
	t.lastSyntheticAt = t.clock()
	t.hasAnchor = false
	t.mu.Unlock()
}

// AnchorSynthetic immediately sets the pointer anchor to pos after a
// synchronous synthetic cursor move without opening a blind grace window.
func (t *YieldTracker) AnchorSynthetic(pos Point) {
	t.mu.Lock()
	now := t.clock()
	fx, fy := float64(pos.X), float64(pos.Y)
	t.hasAnchor = true
	t.initialAnchorX, t.initialAnchorY = fx, fy
	t.anchorX, t.anchorY = fx, fy
	t.prevX, t.prevY = fx, fy
	t.lastSampleAt = now
	t.mu.Unlock()
}

// Update ingests a physical cursor sample and reports whether the host should
// yield control (YieldYielded) or auto-resume after idle (YieldResumed).
// Gamepad button state (gamepadActive) is intentionally ignored so controller
// button presses never cause spurious yield.
func (t *YieldTracker) Update(pos Point, gamepadActive bool) YieldEvent {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.updateLocked(pos, gamepadActive, t.clock())
}

// ForceYield transitions the tracker into the yielded state for an immediate
// physical non-motion takeover (such as a physical mouse click or key press)
// and refreshes lastActivityAt so idle auto-resume fires cleanly. Returns
// YieldYielded only on the non-yielded -> yielded transition.
func (t *YieldTracker) ForceYield() YieldEvent {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.clock()
	if t.syntheticGrace > 0 && !t.lastSyntheticAt.IsZero() && now.Sub(t.lastSyntheticAt) < t.syntheticGrace {
		return YieldNone
	}
	t.lastActivityAt = now
	if t.yielded {
		return YieldNone
	}
	t.yielded = true
	return YieldYielded
}

// CheckIdleResume checks whether a yielded tracker has remained idle for at
// least idleResumeAfter without requiring a fresh pointer position sample.
func (t *YieldTracker) CheckIdleResume() YieldEvent {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.yielded || t.lastActivityAt.IsZero() {
		return YieldNone
	}
	if t.clock().Sub(t.lastActivityAt) >= t.idleResumeAfter {
		t.yielded = false
		t.hasAnchor = false
		return YieldResumed
	}
	return YieldNone
}

func (t *YieldTracker) updateLocked(pos Point, gamepadActive bool, now time.Time) YieldEvent {
	_ = gamepadActive // Gamepad button presses never trigger yield.

	if t.syntheticGrace > 0 && !t.lastSyntheticAt.IsZero() && now.Sub(t.lastSyntheticAt) < t.syntheticGrace {
		t.hasAnchor = false
		return YieldNone
	}

	px, py := float64(pos.X), float64(pos.Y)
	if !t.hasAnchor {
		t.hasAnchor = true
		t.initialAnchorX, t.initialAnchorY = px, py
		t.anchorX, t.anchorY = px, py
		t.prevX, t.prevY = px, py
		t.lastSampleAt = now
		if t.yielded && !t.lastActivityAt.IsZero() && now.Sub(t.lastActivityAt) >= t.idleResumeAfter {
			t.yielded = false
			return YieldResumed
		}
		return YieldNone
	}

	dt := now.Sub(t.lastSampleAt).Seconds()
	stepDist := math.Hypot(px-t.prevX, py-t.prevY)
	distFromAnchor := math.Hypot(px-t.anchorX, py-t.anchorY)

	exceeded := false
	if t.tolerance == ToleranceController {
		distFromInitial := math.Hypot(px-t.initialAnchorX, py-t.initialAnchorY)
		if distFromAnchor > thresholdControllerPx || distFromInitial > controllerMaxTotalDriftPx {
			exceeded = true
		} else if !t.yielded && dt > 0 && stepDist > 0 && distFromAnchor > 0 {
			// Absorb slow stick drift (<= 25 px/s) by advancing the anchor toward pos,
			// clamped within 64px of the initial anchor.
			if stepDist/dt <= controllerMaxDriftPxSec {
				maxStep := controllerMaxDriftPxSec * dt
				advance := math.Min(distFromAnchor, maxStep)
				candX := t.anchorX + (px-t.anchorX)*(advance/distFromAnchor)
				candY := t.anchorY + (py-t.anchorY)*(advance/distFromAnchor)
				odx := candX - t.initialAnchorX
				ody := candY - t.initialAnchorY
				if odist := math.Hypot(odx, ody); odist > controllerMaxTotalDriftPx {
					scale := controllerMaxTotalDriftPx / odist
					candX = t.initialAnchorX + odx*scale
					candY = t.initialAnchorY + ody*scale
				}
				t.anchorX, t.anchorY = candX, candY
			}
		}
	} else if distFromAnchor > t.tolerance.ThresholdPx() {
		exceeded = true
	}

	t.prevX, t.prevY = px, py
	t.lastSampleAt = now

	if exceeded {
		t.initialAnchorX, t.initialAnchorY = px, py
		t.anchorX, t.anchorY = px, py
		t.lastActivityAt = now
		if !t.yielded {
			t.yielded = true
			return YieldYielded
		}
		return YieldNone
	}

	if t.yielded {
		if stepDist > 0.5 {
			t.lastActivityAt = now
		} else if !t.lastActivityAt.IsZero() && now.Sub(t.lastActivityAt) >= t.idleResumeAfter {
			t.yielded = false
			t.initialAnchorX, t.initialAnchorY = px, py
			t.anchorX, t.anchorY = px, py
			return YieldResumed
		}
	}
	return YieldNone
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}
