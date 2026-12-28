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

package hostcore

import (
	"context"
	"encoding/json"
	"errors"
	"image"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/google/adk-recipes/contrib/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/vision"
)

// WaitForChangeSpec describes parsed wait_for_change polling and optional
// stepping / follow-up action arguments shared across desktop hosts.
type WaitForChangeSpec struct {
	WatchX       int
	WatchY       int
	Radius       int
	Threshold    float64
	TimeoutMs    int
	ThenClick    bool
	ClickX       int
	ClickY       int
	ThenKey      string
	HasStepClick bool
	StepClickX   int
	StepClickY   int
	StepKey      string
	MaxSteps     int
}

// HasActionOptions reports whether any then_* or step_* option is configured.
func (s WaitForChangeSpec) HasActionOptions() bool {
	return s.ThenClick || s.ThenKey != "" || s.HasStepClick || s.StepKey != ""
}

// ParseWaitForChangeSpec parses wait_for_change arguments with CDP-compatible
// defaults and clamping.
func ParseWaitForChangeSpec(args map[string]any, x, y int, hasX, hasY bool) WaitForChangeSpec {
	watchX := 500
	if hasX {
		watchX = clampInt(x, 0, protocol.CoordMax)
	}
	watchY := 500
	if hasY {
		watchY = clampInt(y, 0, protocol.CoordMax)
	}
	radius := 64
	if v, ok := waitArgInt(args, "radius"); ok {
		radius = clampInt(v, 16, 200)
	}
	threshold := 22.0
	if v, ok := waitArgFloat(args, "threshold"); ok && v > 0 {
		threshold = v
	}
	timeoutMs := 6000
	if v, ok := waitArgInt(args, "timeout_ms"); ok {
		timeoutMs = clampInt(v, 200, 10000)
	} else if v, ok := waitArgInt(args, "duration_ms"); ok {
		timeoutMs = clampInt(v, 200, 10000)
	}
	thenClick, _ := waitArgBool(args, "then_click")
	clickX := watchX
	if v, ok := waitArgInt(args, "click_x"); ok {
		clickX = clampInt(v, 0, protocol.CoordMax)
	}
	clickY := watchY
	if v, ok := waitArgInt(args, "click_y"); ok {
		clickY = clampInt(v, 0, protocol.CoordMax)
	}
	thenKey := waitArgString(args, "then_key")
	if thenKey != " " {
		thenKey = strings.TrimSpace(thenKey)
	}
	stepX, hasStepX := waitArgInt(args, "step_click_x")
	stepY, hasStepY := waitArgInt(args, "step_click_y")
	hasStepClick := hasStepX && hasStepY
	if hasStepClick {
		stepX = clampInt(stepX, 0, protocol.CoordMax)
		stepY = clampInt(stepY, 0, protocol.CoordMax)
	}
	stepKey := waitArgString(args, "step_key")
	if stepKey != " " {
		stepKey = strings.TrimSpace(stepKey)
	}
	maxSteps := 20
	if v, ok := waitArgInt(args, "max_steps"); ok {
		maxSteps = clampInt(v, 1, 60)
	}
	return WaitForChangeSpec{
		WatchX:       watchX,
		WatchY:       watchY,
		Radius:       radius,
		Threshold:    threshold,
		TimeoutMs:    timeoutMs,
		ThenClick:    thenClick,
		ClickX:       clickX,
		ClickY:       clickY,
		ThenKey:      thenKey,
		HasStepClick: hasStepClick,
		StepClickX:   stepX,
		StepClickY:   stepY,
		StepKey:      stepKey,
		MaxSteps:     maxSteps,
	}
}

// RegionStats holds mean RGB and 64-bit perceptual dHash for a watched region.
type RegionStats = vision.RegionStats

// RegionChanged reports whether two region samples differ by at least the RGB
// threshold or 6 dHash bits via vision.PolicyRegionWatch.
func RegionChanged(prev, cur RegionStats, threshold float64) bool {
	if threshold <= 0 {
		return true
	}
	policy := vision.PolicyRegionWatch
	policy.MinRegionRGBDelta = threshold
	return vision.Changed(prev.Fingerprint(), cur.Fingerprint(), policy)
}

// WaitForChangeHooks supplies host-specific region sampling, guard checks, and
// input actions for RunWaitForChange.
type WaitForChangeHooks struct {
	// Baseline optionally supplies an already-sampled initial RegionStats.
	// When nil, Sample is invoked once before polling or stepping begins.
	Baseline *RegionStats
	// Sample measures RegionStats for the sizePx x sizePx region centered at
	// normalized (watchX, watchY).
	Sample func(ctx context.Context, watchX, watchY, sizePx int) (RegionStats, error)
	// Guard optionally validates execution safety before each step or post-change
	// input action (defaults to ctx.Err()).
	Guard func(ctx context.Context) error
	// Click executes a left click at normalized (normX, normY).
	Click func(ctx context.Context, normX, normY int) error
	// Key dispatches a key or key-combo specification.
	Key func(ctx context.Context, rawKey string) error
	// PollInterval overrides the default 15ms passive polling interval.
	PollInterval time.Duration
}

// RunWaitForChange executes passive polling or active stepping until the
// watched region changes or spec.TimeoutMs elapses, then optionally performs
// then_click (guarded against double-clicking the stepper) or then_key.
func RunWaitForChange(ctx context.Context, spec WaitForChangeSpec, hooks WaitForChangeHooks) error {
	if hooks.Sample == nil {
		return errors.New("wait_for_change requires a Sample hook")
	}
	checkGuard := hooks.Guard
	if checkGuard == nil {
		checkGuard = func(c context.Context) error { return c.Err() }
	}

	sizePx := spec.Radius * 2
	deadline := time.Now().Add(time.Duration(spec.TimeoutMs) * time.Millisecond)

	var baseStats RegionStats
	if hooks.Baseline != nil {
		baseStats = *hooks.Baseline
	} else {
		var err error
		baseStats, err = hooks.Sample(ctx, spec.WatchX, spec.WatchY, sizePx)
		if err != nil {
			return err
		}
	}

	pollInterval := hooks.PollInterval
	if pollInterval <= 0 {
		pollInterval = 15 * time.Millisecond
	}
	stepDelay := 35 * time.Millisecond
	if pollInterval < 15*time.Millisecond && pollInterval < stepDelay {
		stepDelay = pollInterval
	}

	changed := false
	if spec.HasStepClick || spec.StepKey != "" {
		// Compare against previous frame so stepping into a distinct scene triggers immediately.
		prevStats := baseStats
		for i := 0; i < spec.MaxSteps && time.Now().Before(deadline); i++ {
			if err := checkGuard(ctx); err != nil {
				return err
			}
			if spec.HasStepClick {
				if hooks.Click == nil {
					return errors.New("wait_for_change step_click requires a Click hook")
				}
				if err := hooks.Click(ctx, spec.StepClickX, spec.StepClickY); err != nil {
					return err
				}
			} else if spec.StepKey != "" {
				if hooks.Key == nil {
					return errors.New("wait_for_change step_key requires a Key hook")
				}
				if err := hooks.Key(ctx, spec.StepKey); err != nil {
					return err
				}
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(stepDelay):
			}
			curStats, err := hooks.Sample(ctx, spec.WatchX, spec.WatchY, sizePx)
			if err != nil {
				return err
			}
			if RegionChanged(prevStats, curStats, spec.Threshold) {
				changed = true
				break
			}
			prevStats = curStats
		}
	} else {
		ticker := time.NewTicker(pollInterval)
		defer ticker.Stop()
		for time.Now().Before(deadline) {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-ticker.C:
			}
			if !time.Now().Before(deadline) {
				break
			}
			curStats, err := hooks.Sample(ctx, spec.WatchX, spec.WatchY, sizePx)
			if err != nil {
				return err
			}
			if RegionChanged(baseStats, curStats, spec.Threshold) {
				changed = true
				break
			}
		}
	}

	if !changed {
		return nil
	}
	if err := checkGuard(ctx); err != nil {
		return err
	}
	// In active-stepping mode, never fire a duplicate click onto the stepper
	// button itself (that would advance past the scene-change frame just found).
	sameAsStepper := spec.HasStepClick &&
		math.Abs(float64(spec.ClickX-spec.StepClickX)) <= 25 &&
		math.Abs(float64(spec.ClickY-spec.StepClickY)) <= 25
	if spec.ThenClick && !sameAsStepper {
		if hooks.Click == nil {
			return errors.New("wait_for_change then_click requires a Click hook")
		}
		return hooks.Click(ctx, spec.ClickX, spec.ClickY)
	}
	if spec.ThenKey != "" {
		if hooks.Key == nil {
			return errors.New("wait_for_change then_key requires a Key hook")
		}
		return hooks.Key(ctx, spec.ThenKey)
	}
	return nil
}

// ComputeEncodedStats decodes a JPEG/PNG image crop and computes its mean RGB
// and 64-bit perceptual dHash.
func ComputeEncodedStats(raw []byte) (RegionStats, error) {
	return vision.ComputeRegionStatsEncoded(raw)
}

// ComputeImageStats computes mean RGB and perceptual dHash over the entire
// bounds of img.
func ComputeImageStats(img image.Image) (RegionStats, error) {
	return vision.ComputeRegionStats(img, vision.ROI{})
}

// ComputeRegionStats computes mean RGB and perceptual dHash for a sizePx x sizePx
// region centered on normalized (normX, normY) inside img.
func ComputeRegionStats(img image.Image, normX, normY, sizePx int) (RegionStats, error) {
	if sizePx <= 0 {
		sizePx = 128
	}
	return vision.ComputeRegionStats(img, vision.CenteredROI(normX, normY, sizePx))
}

func waitArgInt(args map[string]any, key string) (int, bool) {
	v, ok := args[key]
	if !ok || v == nil {
		return 0, false
	}
	switch n := v.(type) {
	case float64:
		return int(math.Round(n)), true
	case int:
		return n, true
	case int64:
		return int(n), true
	case json.Number:
		if f, err := n.Float64(); err == nil {
			return int(math.Round(f)), true
		}
	case string:
		if i, err := strconv.Atoi(strings.TrimSpace(n)); err == nil {
			return i, true
		}
	}
	return 0, false
}

func waitArgFloat(args map[string]any, key string) (float64, bool) {
	v, ok := args[key]
	if !ok || v == nil {
		return 0, false
	}
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case json.Number:
		if f, err := n.Float64(); err == nil {
			return f, true
		}
	case string:
		if f, err := strconv.ParseFloat(strings.TrimSpace(n), 64); err == nil {
			return f, true
		}
	}
	return 0, false
}

func waitArgBool(args map[string]any, key string) (bool, bool) {
	v, ok := args[key]
	if !ok || v == nil {
		return false, false
	}
	switch b := v.(type) {
	case bool:
		return b, true
	case string:
		switch strings.ToLower(strings.TrimSpace(b)) {
		case "1", "true", "yes":
			return true, true
		case "0", "false", "no":
			return false, true
		}
	}
	return false, false
}

func waitArgString(args map[string]any, key string) string {
	v, ok := args[key]
	if !ok || v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}
