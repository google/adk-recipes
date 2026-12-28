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

package clickdriver

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"math"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/adk-recipes/contrib/go/computer-use/internal/decisions"
)

func makeTestBitmapJPEG(t *testing.T, w, h int, bg color.RGBA) []byte {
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

type bitmapCapturedDecisionsReq struct {
	Input     []decisions.InputBlock     `json:"input"`
	Questions map[string]json.RawMessage `json:"questions"`
}

func TestBitmapDecisionEnabledEnv(t *testing.T) {
	t.Setenv("ADK_COMPUTER_USE_BITMAP_DECISION", "")
	if !BitmapDecisionEnabled() {
		t.Fatal("expected BitmapDecisionEnabled() == true by default")
	}
	for _, off := range []string{"0", "false", "FALSE", "off", "no", " Off "} {
		t.Setenv("ADK_COMPUTER_USE_BITMAP_DECISION", off)
		if BitmapDecisionEnabled() {
			t.Fatalf("expected BitmapDecisionEnabled() == false for %q", off)
		}
	}
	for _, on := range []string{"1", "true", "on", "yes"} {
		t.Setenv("ADK_COMPUTER_USE_BITMAP_DECISION", on)
		if !BitmapDecisionEnabled() {
			t.Fatalf("expected BitmapDecisionEnabled() == true for %q", on)
		}
	}
}

func TestPredictBitmapSinglePass32x20WeightedAndGeometry(t *testing.T) {
	var captured bitmapCapturedDecisionsReq
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&captured); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"answers": map[string]any{
				"kind": map[string]any{
					"choice":        "click_target",
					"probabilities": map[string]float64{"click_target": 0.90, "need_planner": 0.10},
				},
				"is_risky": map[string]any{"noul": 0.03},
				"col": map[string]any{
					"choice": "15",
					// Distant decoy "00" must NOT pull the top-2 adjacent weighted expectation.
					"probabilities": map[string]float64{"15": 0.60, "16": 0.30, "00": 0.10},
				},
				"row": map[string]any{
					"choice":        "09",
					"probabilities": map[string]float64{"09": 0.80, "10": 0.20},
				},
			},
			"usage": map[string]any{"input_tokens": 420},
		})
	}))
	defer srv.Close()

	client := decisions.NewClient(decisions.Config{
		APIKey:     "test-key",
		Endpoint:   srv.URL,
		Timeout:    time.Second,
		HTTPClient: srv.Client(),
	})

	rawJPEG := makeTestBitmapJPEG(t, 1280, 800, color.RGBA{R: 30, G: 40, B: 50, A: 255})
	pred := PredictBitmapSinglePass32x20(context.Background(), client, rawJPEG, "red play circle")
	if pred.Err != nil {
		t.Fatalf("PredictBitmapSinglePass32x20 err: %v", pred.Err)
	}
	if pred.Strategy != BitmapStrategy32x20 || pred.Action != "click_target" || pred.Calls != 1 {
		t.Fatalf("unexpected pred header: %+v", pred)
	}
	if len(captured.Questions) != 4 {
		t.Fatalf(
			"expected 4 parallel questions (kind, is_risky, col, row), got %d: %v",
			len(captured.Questions),
			captured.Questions,
		)
	}
	for _, key := range []string{"kind", "is_risky", "col", "row"} {
		if _, ok := captured.Questions[key]; !ok {
			t.Fatalf("missing question %q", key)
		}
	}
	if len(captured.Input) < 2 || captured.Input[0].Type != "image" || captured.Input[0].Resolution != "medium" {
		t.Fatalf("expected medium-res image input block, got %+v", captured.Input)
	}
	imgBytes, err := base64.StdEncoding.DecodeString(captured.Input[0].Data)
	if err != nil {
		t.Fatalf("base64 decode: %v", err)
	}
	decoded, err := jpeg.Decode(bytes.NewReader(imgBytes))
	if err != nil {
		t.Fatalf("jpeg decode: %v", err)
	}
	wantW := bitmapGrid32x20OutW + 2*bitmapGrid32x20Margin
	wantH := bitmapGrid32x20OutH + 2*bitmapGrid32x20Margin
	if decoded.Bounds().Dx() != wantW || decoded.Bounds().Dy() != wantH {
		t.Fatalf("gridded image size = %dx%d, want %dx%d", decoded.Bounds().Dx(), decoded.Bounds().Dy(), wantW, wantH)
	}

	// Expected X: col 15 center = 15.5/32*1000 = 484.375, col 16 center = 16.5/32*1000 = 515.625.
	// Top-2 adjacent weighted = (0.6*484.375 + 0.3*515.625)/0.9 = 494.79 -> 495.
	// Expected Y: row 09 center = 9.5/20*1000 = 475, row 10 center = 10.5/20*1000 = 525.
	// Top-2 adjacent weighted = (0.8*475 + 0.2*525)/1.0 = 485.
	if pred.X != 495 || pred.Y != 485 {
		t.Fatalf("got (X,Y)=(%d,%d), want (495,485)", pred.X, pred.Y)
	}
	if pred.CoarseX != 495 || pred.CoarseY != 485 {
		t.Fatalf("expected CoarseX/Y to match Pass-1 (495,485), got (%d,%d)", pred.CoarseX, pred.CoarseY)
	}
	// Combined adjacent mass: col 15 (0.60) + col 16 (0.30) = 0.90; row 09 (0.80) + row 10 (0.20) = 1.00.
	wantConf := math.Sqrt(0.90*1.00) * 0.90
	if math.Abs(pred.Confidence-wantConf) > 1e-6 {
		t.Fatalf("Confidence = %.6f, want %.6f", pred.Confidence, wantConf)
	}
	if math.Abs(pred.RiskyProb-0.03) > 1e-6 {
		t.Fatalf("RiskyProb = %.4f, want 0.03", pred.RiskyProb)
	}
}

func TestPredictBitmapSinglePass32x20FailClosed(t *testing.T) {
	cases := []struct {
		name      string
		answers   map[string]any
		wantAct   string
		wantRisky float64
		wantConf0 bool
	}{
		{
			name: "missing is_risky defaults fail-closed 1.0",
			answers: map[string]any{
				"kind": map[string]any{
					"choice":        "click_target",
					"probabilities": map[string]float64{"click_target": 0.95},
				},
				"col": map[string]any{"choice": "10", "probabilities": map[string]float64{"10": 0.90}},
				"row": map[string]any{"choice": "05", "probabilities": map[string]float64{"05": 0.90}},
			},
			wantAct:   "click_target",
			wantRisky: 1.0,
		},
		{
			name: "missing probabilities on col fails closed",
			answers: map[string]any{
				"kind": map[string]any{
					"choice":        "click_target",
					"probabilities": map[string]float64{"click_target": 0.95},
				},
				"is_risky": map[string]any{"noul": 0.01},
				"col":      map[string]any{"choice": "10"},
				"row":      map[string]any{"choice": "05", "probabilities": map[string]float64{"05": 0.90}},
			},
			wantAct:   "need_planner",
			wantRisky: 0.01,
			wantConf0: true,
		},
		{
			name: "need_planner verdict",
			answers: map[string]any{
				"kind": map[string]any{
					"choice":        "need_planner",
					"probabilities": map[string]float64{"need_planner": 0.88},
				},
				"is_risky": map[string]any{"noul": 0.02},
				"col":      map[string]any{"choice": "10", "probabilities": map[string]float64{"10": 0.90}},
				"row":      map[string]any{"choice": "05", "probabilities": map[string]float64{"05": 0.90}},
			},
			wantAct:   "need_planner",
			wantRisky: 0.02,
			wantConf0: true,
		},
	}

	rawJPEG := makeTestBitmapJPEG(t, 640, 400, color.RGBA{R: 12, G: 12, B: 12, A: 255})
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"answers": tc.answers})
			}))
			defer srv.Close()

			client := decisions.NewClient(decisions.Config{
				APIKey: "test-key", Endpoint: srv.URL, Timeout: time.Second, HTTPClient: srv.Client(),
			})
			pred := PredictBitmapSinglePass32x20(context.Background(), client, rawJPEG, "target")
			if pred.Err != nil {
				t.Fatalf("unexpected err: %v", pred.Err)
			}
			if pred.Action != tc.wantAct {
				t.Fatalf("Action = %q, want %q", pred.Action, tc.wantAct)
			}
			if math.Abs(pred.RiskyProb-tc.wantRisky) > 1e-6 {
				t.Fatalf("RiskyProb = %.4f, want %.4f", pred.RiskyProb, tc.wantRisky)
			}
			if tc.wantConf0 && pred.Confidence != 0 {
				t.Fatalf("expected Confidence == 0, got %.4f", pred.Confidence)
			}
		})
	}
}

func TestRefineBitmapCropZoom8x8ClampAndFailClosed(t *testing.T) {
	var captured bitmapCapturedDecisionsReq
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&captured)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"answers": map[string]any{
				"target_visible": map[string]any{"noul": 0.92},
				"is_risky":       map[string]any{"noul": 0.04},
				"col": map[string]any{
					"choice":        "A",
					"probabilities": map[string]float64{"A": 0.75, "B": 0.25},
				},
				"row": map[string]any{
					"choice":        "0",
					"probabilities": map[string]float64{"0": 0.80, "1": 0.20},
				},
			},
		})
	}))
	defer srv.Close()

	client := decisions.NewClient(decisions.Config{
		APIKey: "test-key", Endpoint: srv.URL, Timeout: time.Second, HTTPClient: srv.Client(),
	})

	// 1280x800 image with top-left corner coarse hint (10, 10) -> crop clamps to [0..160, 0..160].
	rawJPEG := makeTestBitmapJPEG(t, 1280, 800, color.RGBA{R: 40, G: 60, B: 80, A: 255})
	pred := RefineBitmapCropZoom8x8(context.Background(), client, rawJPEG, 10, 10, "corner icon")
	if pred.Err != nil {
		t.Fatalf("RefineBitmapCropZoom8x8 err: %v", pred.Err)
	}
	if pred.Strategy != BitmapStrategy8x8 || pred.Action != "click_target" || !pred.Refined {
		t.Fatalf("unexpected pred: %+v", pred)
	}
	if len(captured.Questions) != 4 {
		t.Fatalf("expected 4 questions (target_visible, is_risky, col, row), got %d", len(captured.Questions))
	}
	if _, hasRisk := captured.Questions["is_risky"]; !hasRisk {
		t.Fatalf("expected is_risky question in 8x8 refinement")
	}
	if math.Abs(pred.RiskyProb-0.04) > 1e-6 {
		t.Fatalf("RiskyProb = %.4f, want 0.04", pred.RiskyProb)
	}
	if captured.Input[0].Resolution != "medium" {
		t.Fatalf("expected medium resolution, got %q", captured.Input[0].Resolution)
	}
	imgBytes, _ := base64.StdEncoding.DecodeString(captured.Input[0].Data)
	decoded, err := jpeg.Decode(bytes.NewReader(imgBytes))
	if err != nil {
		t.Fatalf("jpeg decode: %v", err)
	}
	wantDim := bitmapGrid8x8OutW + 2*bitmapGrid8x8Margin
	if decoded.Bounds().Dx() != wantDim || decoded.Bounds().Dy() != wantDim {
		t.Fatalf("8x8 crop size = %dx%d, want %dx%d", decoded.Bounds().Dx(), decoded.Bounds().Dy(), wantDim, wantDim)
	}
	// Local X on 160px crop: A=10px (0.75), B=30px (0.25) -> 15.0px -> 15.0/1280*1000 = 11.72 -> 12.
	// Local Y on 160px crop: 0=10px (0.80), 1=30px (0.20) -> 14.0px -> 14.0/800*1000 = 17.50 -> 18.
	if pred.X != 12 || pred.Y != 18 {
		t.Fatalf("remapped corner (X,Y)=(%d,%d), want (12,18)", pred.X, pred.Y)
	}

	// Missing target_visible and is_risky must fail closed to VisibleProb=0, RiskyProb=1.0, need_planner.
	srvMiss := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"answers": map[string]any{
				"col": map[string]any{"choice": "D", "probabilities": map[string]float64{"D": 0.90}},
				"row": map[string]any{"choice": "4", "probabilities": map[string]float64{"4": 0.90}},
			},
		})
	}))
	defer srvMiss.Close()
	clientMiss := decisions.NewClient(decisions.Config{
		APIKey: "test-key", Endpoint: srvMiss.URL, Timeout: time.Second, HTTPClient: srvMiss.Client(),
	})
	predMiss := RefineBitmapCropZoom8x8(context.Background(), clientMiss, rawJPEG, 500, 500, "missing icon")
	if predMiss.VisibleProb != 0 || predMiss.Confidence != 0 || predMiss.RiskyProb != 1.0 ||
		predMiss.Action != "need_planner" {
		t.Fatalf("expected fail-closed missing target_visible/is_risky, got %+v", predMiss)
	}
}

func TestPredictBitmapAdaptiveThresholdAndPreservesRisk(t *testing.T) {
	rawJPEG := makeTestBitmapJPEG(t, 1280, 800, color.RGBA{R: 20, G: 30, B: 40, A: 255})

	t.Run("skips pass2 when confident and not forced", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"answers": map[string]any{
					"kind": map[string]any{
						"choice":        "click_target",
						"probabilities": map[string]float64{"click_target": 0.94},
					},
					"is_risky": map[string]any{"noul": 0.04},
					"col":      map[string]any{"choice": "16", "probabilities": map[string]float64{"16": 0.85}},
					"row":      map[string]any{"choice": "10", "probabilities": map[string]float64{"10": 0.82}},
				},
			})
		}))
		defer srv.Close()
		client := decisions.NewClient(decisions.Config{
			APIKey: "test-key", Endpoint: srv.URL, Timeout: time.Second, HTTPClient: srv.Client(),
		})
		pred := PredictBitmapAdaptive(context.Background(), client, rawJPEG, "center icon", false)
		if pred.Err != nil || pred.Action != "click_target" || pred.Strategy != BitmapStrategyAdaptive {
			t.Fatalf("unexpected pred: %+v", pred)
		}
		if calls.Load() != 1 || pred.Calls != 1 || pred.Refined {
			t.Fatalf("expected 1 call without pass2 refinement, got calls=%d pred=%+v", calls.Load(), pred)
		}
	})

	t.Run("triggers pass2 below 0.65 and combines risk and confidence cleanly", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req bitmapCapturedDecisionsReq
			_ = json.NewDecoder(r.Body).Decode(&req)
			n := calls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			if n == 1 {
				// Non-adjacent decoy "02" keeps combined adjacent ColConf at 0.58 (< 0.65).
				_ = json.NewEncoder(w).Encode(map[string]any{
					"answers": map[string]any{
						"kind": map[string]any{
							"choice":        "click_target",
							"probabilities": map[string]float64{"click_target": 0.72},
						},
						"is_risky": map[string]any{"noul": 0.07},
						"col": map[string]any{
							"choice":        "15",
							"probabilities": map[string]float64{"15": 0.58, "02": 0.32},
						},
						"row": map[string]any{"choice": "09", "probabilities": map[string]float64{"09": 0.80}},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"answers": map[string]any{
					"target_visible": map[string]any{"noul": 0.95},
					"is_risky":       map[string]any{"noul": 0.41},
					"col":            map[string]any{"choice": "F", "probabilities": map[string]float64{"F": 0.90}},
					"row":            map[string]any{"choice": "2", "probabilities": map[string]float64{"2": 0.85}},
				},
			})
		}))
		defer srv.Close()
		client := decisions.NewClient(decisions.Config{
			APIKey: "test-key", Endpoint: srv.URL, Timeout: time.Second, HTTPClient: srv.Client(),
		})
		pred := PredictBitmapAdaptive(context.Background(), client, rawJPEG, "small glyph", false)
		if pred.Err != nil || pred.Action != "click_target" || !pred.Refined || pred.Calls != 2 || calls.Load() != 2 {
			t.Fatalf("expected 2-pass refined click_target, got calls=%d pred=%+v", calls.Load(), pred)
		}
		// RiskyProb = max(p1.RiskyProb=0.07, p2.RiskyProb=0.41) = 0.41.
		if math.Abs(pred.RiskyProb-0.41) > 1e-6 {
			t.Fatalf("expected combined RiskyProb=0.41, got %.4f", pred.RiskyProb)
		}
		// Confidence incorporates Pass-1 axis confidence: min(p1.KindProb=0.72, p1.ColConf=0.58, p1.RowConf=0.80, p2.Confidence=0.831) = 0.58.
		if math.Abs(pred.Confidence-0.58) > 1e-6 {
			t.Fatalf("expected combined Confidence=min(0.72, 0.58, 0.80, p2.Conf)=0.58, got %.6f", pred.Confidence)
		}
		if pred.CoarseX == 0 || pred.CoarseY == 0 || (pred.X == pred.CoarseX && pred.Y == pred.CoarseY) {
			t.Fatalf(
				"expected Pass-1 CoarseX/Y preserved and Pass-2 refined coords, got coarse=(%d,%d) final=(%d,%d)",
				pred.CoarseX,
				pred.CoarseY,
				pred.X,
				pred.Y,
			)
		}
	})

	t.Run("forceTwoPass runs pass2 even above 0.65", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			n := calls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			if n == 1 {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"answers": map[string]any{
						"kind": map[string]any{
							"choice":        "click_target",
							"probabilities": map[string]float64{"click_target": 0.96},
						},
						"is_risky": map[string]any{"noul": 0.02},
						"col":      map[string]any{"choice": "16", "probabilities": map[string]float64{"16": 0.92}},
						"row":      map[string]any{"choice": "10", "probabilities": map[string]float64{"10": 0.91}},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"answers": map[string]any{
					"target_visible": map[string]any{"noul": 0.98},
					"is_risky":       map[string]any{"noul": 0.01},
					"col":            map[string]any{"choice": "D", "probabilities": map[string]float64{"D": 0.94}},
					"row":            map[string]any{"choice": "4", "probabilities": map[string]float64{"4": 0.93}},
				},
			})
		}))
		defer srv.Close()
		client := decisions.NewClient(decisions.Config{
			APIKey: "test-key", Endpoint: srv.URL, Timeout: time.Second, HTTPClient: srv.Client(),
		})
		pred := PredictBitmapAdaptive(context.Background(), client, rawJPEG, "pinpoint icon", true)
		if pred.Err != nil || !pred.Refined || pred.Calls != 2 || calls.Load() != 2 {
			t.Fatalf("expected forced 2-pass refinement, got calls=%d pred=%+v", calls.Load(), pred)
		}
		if math.Abs(pred.RiskyProb-0.02) > 1e-6 {
			t.Fatalf("expected combined RiskyProb=max(0.02,0.01)=0.02, got %.4f", pred.RiskyProb)
		}
	})

	t.Run("gates out low quality pass1 without promoting to pass2", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			kind float64
			col  float64
			row  float64
		}{
			{"low_kind", 0.50, 0.90, 0.90},
			{"low_col", 0.90, 0.06, 0.85},
			{"low_row", 0.90, 0.85, 0.15},
			{"three_duplicate_rows_split", 0.95, 0.90, 0.36},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var calls atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					calls.Add(1)
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(map[string]any{
						"answers": map[string]any{
							"kind": map[string]any{
								"choice": "click_target",
								"probabilities": map[string]float64{
									"click_target": tc.kind,
									"need_planner": 1 - tc.kind,
								},
							},
							"is_risky": map[string]any{"noul": 0.01},
							"col": map[string]any{
								"choice":        "10",
								"probabilities": map[string]float64{"10": tc.col},
							},
							"row": map[string]any{
								"choice":        "08",
								"probabilities": map[string]float64{"08": tc.row},
							},
						},
					})
				}))
				defer srv.Close()
				client := decisions.NewClient(decisions.Config{
					APIKey: "test-key", Endpoint: srv.URL, Timeout: time.Second, HTTPClient: srv.Client(),
				})
				pred := PredictBitmapAdaptive(context.Background(), client, rawJPEG, "weak target", true)
				if pred.Action != "need_planner" || pred.Confidence != 0 || pred.Refined || calls.Load() != 1 {
					t.Fatalf(
						"expected low-quality Pass-1 rejected without Pass-2, got calls=%d pred=%+v",
						calls.Load(),
						pred,
					)
				}
			})
		}
	})

	t.Run("skips pass2 on <=640x400 frames even when forceTwoPass is true", func(t *testing.T) {
		smallJPEG := makeTestBitmapJPEG(t, 640, 400, color.RGBA{R: 20, G: 30, B: 40, A: 255})
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"answers": map[string]any{
					"kind": map[string]any{
						"choice":        "click_target",
						"probabilities": map[string]float64{"click_target": 0.92},
					},
					"is_risky": map[string]any{"noul": 0.01},
					"col":      map[string]any{"choice": "16", "probabilities": map[string]float64{"16": 0.85}},
					"row":      map[string]any{"choice": "10", "probabilities": map[string]float64{"10": 0.85}},
				},
			})
		}))
		defer srv.Close()
		client := decisions.NewClient(decisions.Config{
			APIKey: "test-key", Endpoint: srv.URL, Timeout: time.Second, HTTPClient: srv.Client(),
		})
		pred := PredictBitmapAdaptive(context.Background(), client, smallJPEG, "small frame icon", true)
		if pred.Err != nil || pred.Action != "click_target" || pred.Refined || calls.Load() != 1 {
			t.Fatalf("expected Pass 2 skipped on 640x400 frame, got calls=%d pred=%+v", calls.Load(), pred)
		}
	})
}

func TestBitmapStraddlingTargetAndChoiceArgmaxDisagreement(t *testing.T) {
	rawJPEG := makeTestBitmapJPEG(t, 1280, 800, color.RGBA{R: 10, G: 20, B: 30, A: 255})

	t.Run("straddling 0.50/0.49 boundary split preserves high combined adjacent confidence", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"answers": map[string]any{
					"kind": map[string]any{
						"choice":        "click_target",
						"probabilities": map[string]float64{"click_target": 0.95},
					},
					"is_risky": map[string]any{"noul": 0.01},
					"col": map[string]any{
						"choice":        "15",
						"probabilities": map[string]float64{"15": 0.50, "16": 0.49},
					},
					"row": map[string]any{
						"choice":        "09",
						"probabilities": map[string]float64{"09": 0.50, "10": 0.49},
					},
				},
			})
		}))
		defer srv.Close()
		client := decisions.NewClient(decisions.Config{
			APIKey: "test-key", Endpoint: srv.URL, Timeout: time.Second, HTTPClient: srv.Client(),
		})
		pred := PredictBitmapSinglePass32x20(context.Background(), client, rawJPEG, "boundary dot")
		if pred.Action != "click_target" || pred.ColConf < 0.98 || pred.RowConf < 0.98 || pred.Confidence < 0.93 {
			t.Fatalf("expected straddling target accepted with ~0.94 conf, got %+v", pred)
		}
	})

	t.Run("choice vs probs argmax disagreement hands off to planner", func(t *testing.T) {
		srv1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"answers": map[string]any{
					"kind": map[string]any{
						"choice":        "click_target",
						"probabilities": map[string]float64{"click_target": 0.95},
					},
					"is_risky": map[string]any{"noul": 0.01},
					// Choice "10" disagrees with argmax "15" in Probs!
					"col": map[string]any{"choice": "10", "probabilities": map[string]float64{"10": 0.25, "15": 0.70}},
					"row": map[string]any{"choice": "09", "probabilities": map[string]float64{"09": 0.90}},
				},
			})
		}))
		defer srv1.Close()
		cli1 := decisions.NewClient(decisions.Config{
			APIKey: "test-key", Endpoint: srv1.URL, Timeout: time.Second, HTTPClient: srv1.Client(),
		})
		p1 := PredictBitmapSinglePass32x20(context.Background(), cli1, rawJPEG, "disagree col")
		if p1.Action != "need_planner" || p1.Confidence != 0 {
			t.Fatalf("expected need_planner on Pass-1 Choice/Probs disagreement, got %+v", p1)
		}

		srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"answers": map[string]any{
					"target_visible": map[string]any{"noul": 0.95},
					"is_risky":       map[string]any{"noul": 0.01},
					"col":            map[string]any{"choice": "D", "probabilities": map[string]float64{"D": 0.90}},
					// Choice "1" disagrees with argmax "6"!
					"row": map[string]any{"choice": "1", "probabilities": map[string]float64{"1": 0.15, "6": 0.80}},
				},
			})
		}))
		defer srv2.Close()
		cli2 := decisions.NewClient(decisions.Config{
			APIKey: "test-key", Endpoint: srv2.URL, Timeout: time.Second, HTTPClient: srv2.Client(),
		})
		p2 := RefineBitmapCropZoom8x8(context.Background(), cli2, rawJPEG, 500, 500, "disagree row")
		if p2.Action != "need_planner" || p2.Confidence != 0 {
			t.Fatalf("expected need_planner on Pass-2 Choice/Probs disagreement, got %+v", p2)
		}
	})
}

func TestResizeBilinearSubImageNonZeroMin(t *testing.T) {
	parent := image.NewRGBA(image.Rect(0, 0, 40, 40))
	for y := 0; y < 40; y++ {
		for x := 0; x < 40; x++ {
			col := color.RGBA{R: 10, G: 10, B: 10, A: 255}
			if x >= 10 && x < 30 && y >= 15 && y < 35 {
				col = color.RGBA{R: 200, G: 80, B: 40, A: 255}
			}
			parent.SetRGBA(x, y, col)
		}
	}
	sub := parent.SubImage(image.Rect(10, 15, 30, 35)).(*image.RGBA)
	out := resizeBilinear(sub, 20, 20)
	if out.Bounds() != image.Rect(0, 0, 20, 20) {
		t.Fatalf("unexpected bounds: %v", out.Bounds())
	}
	got := out.RGBAAt(10, 10)
	if got.R != 200 || got.G != 80 || got.B != 40 || got.A != 255 {
		t.Fatalf("expected sub-image color (200,80,40,255), got %+v", got)
	}
	scaled := resizeBilinear(sub, 10, 10)
	gotScaled := scaled.RGBAAt(5, 5)
	if gotScaled.R != 200 || gotScaled.G != 80 || gotScaled.B != 40 || gotScaled.A != 255 {
		t.Fatalf("expected scaled sub-image color (200,80,40,255), got %+v", gotScaled)
	}
}
