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
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/adk-recipes/core/go/computer-use/internal/decisions"
	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
)

func makeBitmapLocateTestJPEG(t *testing.T, w, h int, bg color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, bg)
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 80}); err != nil {
		t.Fatalf("jpeg.Encode: %v", err)
	}
	return buf.Bytes()
}

func TestSessionPrecisionLocateWithROIBitmapAdaptive(t *testing.T) {
	t.Setenv("ADK_COMPUTER_USE_BITMAP_DECISION", "1")

	t.Run("native high-res ROI preserves resolution and runs 2-pass adaptive", func(t *testing.T) {
		// 1920x1200 frame -> 50% ROI is 960x600 native (NOT downscaled to 640x360),
		// so Pass 2 (160/8 = 20px cells) is strictly finer than Pass 1 (960/32 = 30px) and runs!
		hiResJPEG := makeBitmapLocateTestJPEG(t, 1920, 1200, color.RGBA{R: 15, G: 25, B: 35, A: 255})
		var decCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			n := decCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			if n == 1 {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"answers": map[string]any{
						"kind": map[string]any{
							"choice":        "click_target",
							"probabilities": map[string]float64{"click_target": 0.96},
						},
						"is_risky": map[string]any{"noul": 0.01},
						"col":      map[string]any{"choice": "16", "probabilities": map[string]float64{"16": 0.90}},
						"row":      map[string]any{"choice": "10", "probabilities": map[string]float64{"10": 0.90}},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"answers": map[string]any{
					"target_visible": map[string]any{"noul": 0.96},
					"is_risky":       map[string]any{"noul": 0.01},
					"col":            map[string]any{"choice": "D", "probabilities": map[string]float64{"D": 0.92}},
					"row":            map[string]any{"choice": "4", "probabilities": map[string]float64{"4": 0.92}},
				},
			})
		}))
		defer srv.Close()

		mb := NewFrameMailbox()
		_, _ = mb.Update(5, 1920, 1200, hiResJPEG)
		sess := &Session{
			cfg: Config{
				Mailbox: mb,
				DecisionsClient: decisions.NewClient(decisions.Config{
					APIKey: "test-key", Endpoint: srv.URL, Timeout: time.Second, HTTPClient: srv.Client(),
				}),
				Settings: func() protocol.Settings { return protocol.DefaultSettings() },
			},
		}

		// Bottom-right quadrant ROI [500..1000, 500..1000]: center of ROI maps near (750, 750).
		res, err := sess.PrecisionLocateWithROI(
			context.Background(),
			"tiny gear",
			&PrecisionLocateROI{X: 500, Y: 500, W: 500, H: 500},
		)
		if err != nil {
			t.Fatalf("PrecisionLocateWithROI: %v", err)
		}
		if !res.Found || res.Model != "gemini-decision-2:bitmap_adaptive" {
			t.Fatalf("expected bitmap_adaptive ROI hit, got %+v", res)
		}
		if res.X < 700 || res.X > 800 || res.Y < 700 || res.Y > 800 {
			t.Fatalf("expected ROI-remapped coords near (750,750), got (%d,%d)", res.X, res.Y)
		}
		if decCalls.Load() != 2 {
			t.Fatalf("expected 2 decisions calls on 960x600 native ROI crop, got %d", decCalls.Load())
		}
	})

	t.Run("640x400 native ROI skips redundant pass2", func(t *testing.T) {
		rawJPEG := makeBitmapLocateTestJPEG(t, 1280, 800, color.RGBA{R: 15, G: 25, B: 35, A: 255})
		var decCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			decCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"answers": map[string]any{
					"kind": map[string]any{
						"choice":        "click_target",
						"probabilities": map[string]float64{"click_target": 0.96},
					},
					"is_risky": map[string]any{"noul": 0.01},
					"col":      map[string]any{"choice": "16", "probabilities": map[string]float64{"16": 0.90}},
					"row":      map[string]any{"choice": "10", "probabilities": map[string]float64{"10": 0.90}},
				},
			})
		}))
		defer srv.Close()

		mb := NewFrameMailbox()
		_, _ = mb.Update(6, 1280, 800, rawJPEG)
		sess := &Session{
			cfg: Config{
				Mailbox: mb,
				DecisionsClient: decisions.NewClient(decisions.Config{
					APIKey: "test-key", Endpoint: srv.URL, Timeout: time.Second, HTTPClient: srv.Client(),
				}),
				Settings: func() protocol.Settings { return protocol.DefaultSettings() },
			},
		}
		res, err := sess.PrecisionLocateWithROI(
			context.Background(),
			"tiny gear",
			&PrecisionLocateROI{X: 500, Y: 500, W: 500, H: 500},
		)
		if err != nil {
			t.Fatalf("PrecisionLocateWithROI: %v", err)
		}
		if !res.Found || res.Model != "gemini-decision-2:bitmap_adaptive" {
			t.Fatalf("expected bitmap_adaptive ROI hit, got %+v", res)
		}
		if res.X < 700 || res.X > 800 || res.Y < 700 || res.Y > 800 {
			t.Fatalf("expected ROI-remapped coords near (750,750), got (%d,%d)", res.X, res.Y)
		}
		if decCalls.Load() != 1 {
			t.Fatalf(
				"expected 1 decisions call on 640x400 native ROI crop (Pass 1 already 20x20px), got %d",
				decCalls.Load(),
			)
		}
	})
}
