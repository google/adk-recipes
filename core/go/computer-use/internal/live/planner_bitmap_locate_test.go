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
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/adk-recipes/core/go/computer-use/internal/actions"
	"github.com/google/adk-recipes/core/go/computer-use/internal/decisions"
	"github.com/google/adk-recipes/core/go/computer-use/internal/decisions/clickdriver"
	"github.com/google/adk-recipes/core/go/computer-use/internal/jscanvas"
	"github.com/google/adk-recipes/core/go/computer-use/internal/overlays"
	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/core/go/computer-use/internal/safety"
	"github.com/google/adk-recipes/core/go/computer-use/internal/vision"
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

type bitmapTestBridge struct {
	mu             sync.Mutex
	mailbox        *FrameMailbox
	clicks         [][2]int
	nextFrameID    int64
	frameW         int
	frameH         int
	changeOnStep   map[int]bool // 1-based click index -> whether screen changes visually
	onClick        func(idx int)
	onRequestFrame func()
	t              *testing.T
}

func (b *bitmapTestBridge) dims() (int, int) {
	w, h := b.frameW, b.frameH
	if w <= 0 {
		w = 1280
	}
	if h <= 0 {
		h = 800
	}
	return w, h
}

func (b *bitmapTestBridge) IsConnected() bool { return true }
func (b *bitmapTestBridge) SendPreMove(context.Context, int, int, protocol.ActionSpeed) error {
	return nil
}
func (b *bitmapTestBridge) CancelAction(context.Context, string) error { return nil }
func (b *bitmapTestBridge) CaptureFreshCropDHash(context.Context, int, int) (string, error) {
	return "", nil
}

func (b *bitmapTestBridge) RequestFrame(context.Context) error {
	if b.mailbox == nil {
		return nil
	}
	b.mu.Lock()
	b.nextFrameID++
	fid := b.nextFrameID
	onReq := b.onRequestFrame
	b.mu.Unlock()
	if onReq != nil {
		onReq()
	}
	w, h := b.dims()
	_, _ = b.mailbox.Update(fid, w, h, makeBitmapLocateTestJPEG(b.t, w, h, color.RGBA{R: 25, G: 35, B: 45, A: 255}))
	return nil
}

func (b *bitmapTestBridge) SendAction(_ context.Context, cmd protocol.ActionCommand) (actions.ActionAck, error) {
	x := argInt(cmd.Args, "x")
	y := argInt(cmd.Args, "y")
	b.mu.Lock()
	b.clicks = append(b.clicks, [2]int{x, y})
	idx := len(b.clicks)
	shouldChange := b.changeOnStep[idx]
	onClick := b.onClick
	b.nextFrameID++
	fid := b.nextFrameID
	b.mu.Unlock()

	if b.mailbox != nil {
		col := color.RGBA{R: 25, G: 35, B: 45, A: 255}
		if shouldChange {
			col = color.RGBA{R: 210, G: 70, B: 40, A: 255}
		}
		w, h := b.dims()
		_, _ = b.mailbox.Update(fid, w, h, makeBitmapLocateTestJPEG(b.t, w, h, col))
	}
	if onClick != nil {
		onClick(idx)
	}
	return actions.ActionAck{OK: true, LatencyMs: 2.0}, nil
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

func TestDecisionHubBitmapClickDoneAndCropZoomRetry(t *testing.T) {
	t.Setenv("ADK_COMPUTER_USE_BITMAP_DECISION", "1")
	baseJPEG := makeBitmapLocateTestJPEG(t, 1280, 800, color.RGBA{R: 25, G: 35, B: 45, A: 255})

	newSizedHubHarness := func(t *testing.T, w, h int, changeOnStep map[int]bool, decSrv *httptest.Server) (*Planner, *bitmapTestBridge, *FrameMailbox) {
		t.Helper()
		img := baseJPEG
		if w != 1280 || h != 800 {
			img = makeBitmapLocateTestJPEG(t, w, h, color.RGBA{R: 25, G: 35, B: 45, A: 255})
		}
		mb := NewFrameMailbox()
		_, _ = mb.Update(1, w, h, img)
		bridge := &bitmapTestBridge{
			mailbox:      mb,
			nextFrameID:  1,
			frameW:       w,
			frameH:       h,
			changeOnStep: changeOnStep,
			t:            t,
		}
		ov := overlays.NewStore()
		exec := actions.NewExecutor(actions.Config{
			Bridge:   bridge,
			Safety:   safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
			Overlays: ov,
			FrameSnapshot: func() actions.FrameInfo {
				f := mb.Latest()
				if f == nil {
					return actions.FrameInfo{}
				}
				return actions.FrameInfo{
					FrameID: f.FrameID,
					Width:   f.Width,
					Height:  f.Height,
					JPEG:    f.JPEG,
					Decoded: f.Decoded,
				}
			},
		})
		var decClient *decisions.Client
		if decSrv != nil {
			decClient = decisions.NewClient(decisions.Config{
				APIKey: "test-key", Endpoint: decSrv.URL, Timeout: time.Second, HTTPClient: decSrv.Client(),
			})
		}
		p := NewPlanner(Config{
			DecisionsClient: decClient,
			Mailbox:         mb,
			Executor:        exec,
			Overlays:        ov,
			HostBridge:      bridge,
		})
		return p, bridge, mb
	}
	newHubHarness := func(t *testing.T, changeOnStep map[int]bool, decSrv *httptest.Server) (*Planner, *bitmapTestBridge, *FrameMailbox) {
		return newSizedHubHarness(t, 1280, 800, changeOnStep, decSrv)
	}

	t.Run("positive visual change returns bitmap_click_done immediately", func(t *testing.T) {
		var decCalls atomic.Int32
		decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			decCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"answers":{}}`))
		}))
		defer decSrv.Close()

		p, bridge, _ := newHubHarness(t, map[int]bool{1: true}, decSrv)
		man := p.JSCanvas().DecisionManifest()
		pred := clickdriver.ClickPrediction{
			Strategy:    clickdriver.BitmapStrategy32x20,
			Action:      "click",
			X:           420,
			Y:           310,
			Confidence:  0.82,
			RiskyProb:   0.02,
			PickedLabel: "Click the red circle",
		}
		op := jscanvas.DecisionCanvasOp{
			Epoch:   man.Epoch,
			FrameID: 1,
			Do:      jscanvas.OpClick,
			X:       420,
			Y:       310,
			Label:   "Click the red circle",
		}
		out := p.runDecisionHub(context.Background(), decisionHubConfig{
			Mode: decisionHubModeEntry,
			postJSChokepointInput: postJSChokepointInput{
				Goal: "Click the red circle",
				Options: TurnOptions{
					PrecomputedDecision: &pred,
					CanvasOp:            &op,
				},
			},
		})
		if !out.ConfirmedDone || out.DoneExitPath != "bitmap_click_done" || out.Handoff != nil {
			t.Fatalf("expected bitmap_click_done, got %+v", out)
		}
		if len(bridge.clicks) != 1 || bridge.clicks[0] != [2]int{420, 310} {
			t.Fatalf("unexpected clicks: %+v", bridge.clicks)
		}
		if decCalls.Load() != 0 {
			t.Fatalf("expected 0 extra decisions calls on clean bitmap_click_done, got %d", decCalls.Load())
		}
	})

	t.Run("noEffect triggers 8x8 cropzoom retry and returns bitmap_cropzoom_done on change", func(t *testing.T) {
		var decCalls atomic.Int32
		decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			decCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"answers": map[string]any{
					"target_visible": map[string]any{"noul": 0.95},
					"is_risky":       map[string]any{"noul": 0.02},
					// Pick G/6 (shifted right/down from coarse center so abs(dx)+abs(dy) >= 2).
					"col": map[string]any{"choice": "G", "probabilities": map[string]float64{"G": 0.90}},
					"row": map[string]any{"choice": "6", "probabilities": map[string]float64{"6": 0.90}},
				},
			})
		}))
		defer decSrv.Close()

		// Click #1: identical frame (noEffect); Click #2: visual change!
		p, bridge, _ := newHubHarness(t, map[int]bool{1: false, 2: true}, decSrv)
		man := p.JSCanvas().DecisionManifest()
		pred := clickdriver.ClickPrediction{
			Strategy:    clickdriver.BitmapStrategy32x20,
			Action:      "click",
			X:           500,
			Y:           500,
			Confidence:  0.76,
			RiskyProb:   0.02,
			PickedLabel: "Click tiny dot",
		}
		op := jscanvas.DecisionCanvasOp{
			Epoch:   man.Epoch,
			FrameID: 1,
			Do:      jscanvas.OpClick,
			X:       500,
			Y:       500,
			Label:   "Click tiny dot",
		}
		out := p.runDecisionHub(context.Background(), decisionHubConfig{
			Mode: decisionHubModeEntry,
			postJSChokepointInput: postJSChokepointInput{
				Goal: "Click tiny dot",
				Options: TurnOptions{
					PrecomputedDecision: &pred,
					CanvasOp:            &op,
				},
			},
		})
		if !out.ConfirmedDone || out.DoneExitPath != "bitmap_cropzoom_done" || out.Handoff != nil {
			t.Fatalf("expected bitmap_cropzoom_done, got %+v", out)
		}
		if decCalls.Load() != 1 || len(bridge.clicks) != 2 {
			t.Fatalf("expected 1 refine call and 2 clicks, got dec=%d clicks=%+v", decCalls.Load(), bridge.clicks)
		}
		if bridge.clicks[0] == bridge.clicks[1] {
			t.Fatalf("expected shifted Pass-2 coordinate, got %+v", bridge.clicks)
		}
	})

	t.Run("noEffect on both pass1 and pass2 hands off cleanly with both clicks in history", func(t *testing.T) {
		decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"answers": map[string]any{
					"target_visible": map[string]any{"noul": 0.90},
					"is_risky":       map[string]any{"noul": 0.01},
					"col":            map[string]any{"choice": "B", "probabilities": map[string]float64{"B": 0.88}},
					"row":            map[string]any{"choice": "1", "probabilities": map[string]float64{"1": 0.88}},
				},
			})
		}))
		defer decSrv.Close()

		p, bridge, _ := newHubHarness(t, map[int]bool{1: false, 2: false}, decSrv)
		man := p.JSCanvas().DecisionManifest()
		pred := clickdriver.ClickPrediction{
			Strategy:    clickdriver.BitmapStrategy32x20,
			Action:      "click",
			X:           500,
			Y:           500,
			Confidence:  0.75,
			RiskyProb:   0.01,
			PickedLabel: "Click dead spot",
		}
		op := jscanvas.DecisionCanvasOp{
			Epoch:   man.Epoch,
			FrameID: 1,
			Do:      jscanvas.OpClick,
			X:       500,
			Y:       500,
			Label:   "Click dead spot",
		}
		out := p.runDecisionHub(context.Background(), decisionHubConfig{
			Mode: decisionHubModeEntry,
			postJSChokepointInput: postJSChokepointInput{
				Goal: "Click dead spot",
				Options: TurnOptions{
					PrecomputedDecision: &pred,
					CanvasOp:            &op,
				},
			},
		})
		if out.Handoff == nil || out.Handoff.Reason != "bitmap_cropzoom_no_effect" {
			t.Fatalf("expected bitmap_cropzoom_no_effect handoff, got %+v", out)
		}
		if len(bridge.clicks) != 2 || out.Handoff.Steps != 2 {
			t.Fatalf(
				"expected 2 recorded clicks in handoff, got clicks=%d steps=%d summary=%q",
				len(bridge.clicks),
				out.Handoff.Steps,
				out.Handoff.Summary,
			)
		}
		if !strings.Contains(out.Handoff.Summary, "->") {
			t.Fatalf("expected both clicks recorded in handoff summary, got %q", out.Handoff.Summary)
		}
	})

	t.Run("pass2 aborts cleanly when HasAutonomousMotion starts before retry click", func(t *testing.T) {
		var mbRef atomic.Pointer[FrameMailbox]
		decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if mb := mbRef.Load(); mb != nil {
				_, _ = mb.UpdateWithMeta(10, 320, 200, makeTestPatternJPEG(t, 160, 100, 11), FrameUpdateMeta{})
				_, _ = mb.UpdateWithMeta(11, 320, 200, makeTestPatternJPEG(t, 160, 100, 61), FrameUpdateMeta{})
				time.Sleep(340 * time.Millisecond)
				_, _ = mb.UpdateWithMeta(12, 320, 200, makeTestPatternJPEG(t, 160, 100, 111), FrameUpdateMeta{})
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"answers": map[string]any{
					"target_visible": map[string]any{"noul": 0.95},
					"is_risky":       map[string]any{"noul": 0.02},
					"col":            map[string]any{"choice": "G", "probabilities": map[string]float64{"G": 0.90}},
					"row":            map[string]any{"choice": "6", "probabilities": map[string]float64{"6": 0.90}},
				},
			})
		}))
		defer decSrv.Close()

		p, bridge, mb := newHubHarness(t, map[int]bool{1: false, 2: true}, decSrv)
		mbRef.Store(mb)
		man := p.JSCanvas().DecisionManifest()
		pred := clickdriver.ClickPrediction{
			Strategy:    clickdriver.BitmapStrategy32x20,
			Action:      "click",
			X:           500,
			Y:           500,
			Confidence:  0.76,
			RiskyProb:   0.02,
			PickedLabel: "Click tiny dot",
		}
		op := jscanvas.DecisionCanvasOp{
			Epoch:   man.Epoch,
			FrameID: 1,
			Do:      jscanvas.OpClick,
			X:       500,
			Y:       500,
			Label:   "Click tiny dot",
		}
		out := p.runDecisionHub(context.Background(), decisionHubConfig{
			Mode: decisionHubModeEntry,
			postJSChokepointInput: postJSChokepointInput{
				Goal: "Click tiny dot",
				Options: TurnOptions{
					PrecomputedDecision: &pred,
					CanvasOp:            &op,
				},
			},
		})
		if out.Handoff == nil || out.Handoff.Reason != "bitmap_cropzoom_dynamic_screen" {
			t.Fatalf("expected bitmap_cropzoom_dynamic_screen handoff, got %+v", out)
		}
		if len(bridge.clicks) != 1 {
			t.Fatalf(
				"expected Pass-2 click aborted when animating, got %d clicks: %+v",
				len(bridge.clicks),
				bridge.clicks,
			)
		}
	})

	t.Run("pass2 positive change with live voice append returns bitmap_cropzoom_followup", func(t *testing.T) {
		decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"answers": map[string]any{
					"target_visible": map[string]any{"noul": 0.95},
					"is_risky":       map[string]any{"noul": 0.02},
					"col":            map[string]any{"choice": "G", "probabilities": map[string]float64{"G": 0.90}},
					"row":            map[string]any{"choice": "6", "probabilities": map[string]float64{"6": 0.90}},
				},
			})
		}))
		defer decSrv.Close()

		p, bridge, _ := newHubHarness(t, map[int]bool{1: false, 2: true}, decSrv)
		// User speaks a mid-turn follow-up right as Pass-2 click executes.
		bridge.onClick = func(idx int) {
			if idx == 2 {
				inbox := NewTurnInbox(true)
				inbox.Append("and then open preferences", AppendDirectiveOptions{})
				p.turnMu.Lock()
				p.turnGen = 42
				p.activeInbox = inbox
				p.turnMu.Unlock()
			}
		}

		man := p.JSCanvas().DecisionManifest()
		pred := clickdriver.ClickPrediction{
			Strategy:    clickdriver.BitmapStrategy32x20,
			Action:      "click",
			X:           500,
			Y:           500,
			Confidence:  0.76,
			RiskyProb:   0.02,
			PickedLabel: "Click tiny dot",
		}
		op := jscanvas.DecisionCanvasOp{
			Epoch:   man.Epoch,
			FrameID: 1,
			Do:      jscanvas.OpClick,
			X:       500,
			Y:       500,
			Label:   "Click tiny dot",
		}
		out := p.runDecisionHub(context.Background(), decisionHubConfig{
			Mode: decisionHubModeEntry,
			postJSChokepointInput: postJSChokepointInput{
				Goal:    "Click tiny dot",
				TurnGen: 42,
				Options: TurnOptions{
					PrecomputedDecision: &pred,
					CanvasOp:            &op,
				},
			},
		})
		if out.Handoff == nil || out.Handoff.Reason != "bitmap_cropzoom_followup" {
			t.Fatalf("expected bitmap_cropzoom_followup handoff, got %+v", out)
		}
		if len(bridge.clicks) != 2 {
			t.Fatalf("expected 2 clicks (pass1 + pass2), got %d", len(bridge.clicks))
		}
		if !strings.Contains(out.Handoff.Summary, "open preferences") {
			t.Fatalf("expected live voice append recorded in handoff summary, got %q", out.Handoff.Summary)
		}
	})

	t.Run("stale FrameHash rejects bitmap_32x20 click with bitmap_frame_stale", func(t *testing.T) {
		decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"answers":{}}`))
		}))
		defer decSrv.Close()

		p, bridge, mb := newHubHarness(t, map[int]bool{1: true}, decSrv)
		latest := mb.Latest()
		man := p.JSCanvas().DecisionManifest()
		pred := clickdriver.ClickPrediction{
			Strategy:    clickdriver.BitmapStrategy32x20,
			Action:      "click",
			X:           420,
			Y:           310,
			Confidence:  0.86,
			RiskyProb:   0.01,
			PickedLabel: "Click icon",
		}
		op := jscanvas.DecisionCanvasOp{
			Epoch:     man.Epoch,
			FrameID:   1,
			FrameHash: latest.Hash ^ 0xdeadbeef,
			Do:        jscanvas.OpClick,
			X:         420,
			Y:         310,
			Label:     "Click icon",
		}
		out := p.runDecisionHub(context.Background(), decisionHubConfig{
			Mode: decisionHubModeEntry,
			postJSChokepointInput: postJSChokepointInput{
				Goal: "Click icon",
				Options: TurnOptions{
					PrecomputedDecision: &pred,
					CanvasOp:            &op,
				},
			},
		})
		if out.Handoff == nil || out.Handoff.Reason != "bitmap_frame_stale" {
			t.Fatalf("expected bitmap_frame_stale handoff, got %+v", out)
		}
		if len(bridge.clicks) != 0 {
			t.Fatalf("expected 0 clicks on stale bitmap FrameHash, got %+v", bridge.clicks)
		}
	})

	t.Run("appearing AX controls bypass bitmap_32x20 and hand off to DOM path", func(t *testing.T) {
		var domCalls atomic.Int32
		decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			domCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"answers": map[string]any{
					"action_kind": map[string]any{
						"choice":        "escalate_helium",
						"probabilities": map[string]float64{"escalate_helium": 0.92},
					},
					"is_risky": map[string]any{"noul": 0.01},
				},
			})
		}))
		defer decSrv.Close()

		p, bridge, mb := newHubHarness(t, map[int]bool{1: true}, decSrv)
		p.cfg.DecisionAXControlsProvider = func() string { return `[#1 button "Open" (700,450)]` }
		man := p.JSCanvas().DecisionManifest()
		pred := clickdriver.ClickPrediction{
			Strategy:    clickdriver.BitmapStrategy32x20,
			Action:      "click",
			X:           111,
			Y:           222,
			Confidence:  0.88,
			RiskyProb:   0.01,
			PickedLabel: "Open",
		}
		op := jscanvas.DecisionCanvasOp{
			Epoch:     man.Epoch,
			FrameID:   1,
			FrameHash: mb.Latest().Hash,
			Do:        jscanvas.OpClick,
			X:         111,
			Y:         222,
			Label:     "Open",
		}
		out := p.runDecisionHub(context.Background(), decisionHubConfig{
			Mode: decisionHubModeEntry,
			postJSChokepointInput: postJSChokepointInput{
				Goal: "Open",
				Options: TurnOptions{
					PrecomputedDecision: &pred,
					CanvasOp:            &op,
				},
			},
		})
		if len(bridge.clicks) != 0 {
			t.Fatalf("expected bitmap click skipped when AX controls appeared, got clicks=%+v", bridge.clicks)
		}
		if domCalls.Load() != 1 || out.Handoff == nil || out.Handoff.Reason != "need_planner" {
			t.Fatalf(
				"expected DOM path evaluation + need_planner handoff, got domCalls=%d out=%+v",
				domCalls.Load(),
				out,
			)
		}
	})

	t.Run("pass2 high or missing is_risky fails closed with risky_boundary", func(t *testing.T) {
		decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"answers": map[string]any{
					"target_visible": map[string]any{"noul": 0.95},
					"is_risky":       map[string]any{"noul": 0.42},
					"col":            map[string]any{"choice": "G", "probabilities": map[string]float64{"G": 0.90}},
					"row":            map[string]any{"choice": "6", "probabilities": map[string]float64{"6": 0.90}},
				},
			})
		}))
		defer decSrv.Close()

		p, bridge, _ := newHubHarness(t, map[int]bool{1: false, 2: true}, decSrv)
		man := p.JSCanvas().DecisionManifest()
		pred := clickdriver.ClickPrediction{
			Strategy:    clickdriver.BitmapStrategy32x20,
			Action:      "click",
			X:           500,
			Y:           500,
			Confidence:  0.80,
			RiskyProb:   0.01,
			PickedLabel: "Click dot",
		}
		op := jscanvas.DecisionCanvasOp{
			Epoch:   man.Epoch,
			FrameID: 1,
			Do:      jscanvas.OpClick,
			X:       500,
			Y:       500,
			Label:   "Click dot",
		}
		out := p.runDecisionHub(context.Background(), decisionHubConfig{
			Mode: decisionHubModeEntry,
			postJSChokepointInput: postJSChokepointInput{
				Goal: "Click dot",
				Options: TurnOptions{
					PrecomputedDecision: &pred,
					CanvasOp:            &op,
				},
			},
		})
		if out.Handoff == nil || out.Handoff.Reason != "risky_boundary" {
			t.Fatalf("expected risky_boundary handoff on Pass-2 high is_risky, got %+v", out)
		}
		if len(bridge.clicks) != 1 {
			t.Fatalf("expected Pass-2 risky click blocked (only 1 pass-1 click), got %+v", bridge.clicks)
		}
	})

	t.Run("pass2 displacement above 120 norm units is rejected without clicking neighbor", func(t *testing.T) {
		decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"answers": map[string]any{
					"target_visible": map[string]any{"noul": 0.95},
					"is_risky":       map[string]any{"noul": 0.01},
					"col":            map[string]any{"choice": "H", "probabilities": map[string]float64{"H": 0.95}},
					"row":            map[string]any{"choice": "7", "probabilities": map[string]float64{"7": 0.95}},
				},
			})
		}))
		defer decSrv.Close()

		// Small 200x120 frame makes a 160x160 crop cover 800x1000 norm units
		// so H/7 jumps > 300 norm units (> 120 displacement cap).
		p, bridge, _ := newSizedHubHarness(t, 200, 120, map[int]bool{1: false, 2: true}, decSrv)

		man := p.JSCanvas().DecisionManifest()
		pred := clickdriver.ClickPrediction{
			Strategy:    clickdriver.BitmapStrategy32x20,
			Action:      "click",
			X:           500,
			Y:           500,
			Confidence:  0.80,
			RiskyProb:   0.01,
			PickedLabel: "Click dot",
		}
		op := jscanvas.DecisionCanvasOp{
			Epoch:   man.Epoch,
			FrameID: 1,
			Do:      jscanvas.OpClick,
			X:       500,
			Y:       500,
			Label:   "Click dot",
		}
		out := p.runDecisionHub(context.Background(), decisionHubConfig{
			Mode: decisionHubModeEntry,
			postJSChokepointInput: postJSChokepointInput{
				Goal: "Click dot",
				Options: TurnOptions{
					PrecomputedDecision: &pred,
					CanvasOp:            &op,
				},
			},
		})
		if out.Handoff == nil || out.Handoff.Reason != "bitmap_no_effect" {
			t.Fatalf("expected bitmap_no_effect handoff when Pass-2 jumps > 120 norm units, got %+v", out)
		}
		if len(bridge.clicks) != 1 {
			t.Fatalf("expected displaced Pass-2 click blocked, got %+v", bridge.clicks)
		}
	})

	t.Run("pass1 HasFrameSig catches zero-hash luma shift and local 96x96 crop swap", func(t *testing.T) {
		decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"answers":{}}`))
		}))
		defer decSrv.Close()

		// 1. Solid black (Hash==0) -> solid white (Hash==0) caught by FrameLumaSig even when refHash==0.
		p, bridge, mb := newHubHarness(t, map[int]bool{1: true}, decSrv)
		solidBlack := makeSolidColorJPEG(t, 320, 200, color.RGBA{R: 0, G: 0, B: 0, A: 255})
		solidWhite := makeSolidColorJPEG(t, 320, 200, color.RGBA{R: 255, G: 255, B: 255, A: 255})
		_, _ = mb.UpdateWithMeta(2, 320, 200, solidBlack, FrameUpdateMeta{})
		refHash, refLuma, refCrop, ok := ComputeBitmapFrameSig(mb.Latest(), 500, 500)
		if !ok || refHash != 0 {
			t.Fatalf("expected solid black refHash==0 ok=true, got hash=%x ok=%v", refHash, ok)
		}
		_, _ = mb.UpdateWithMeta(3, 320, 200, solidWhite, FrameUpdateMeta{})
		man := p.JSCanvas().DecisionManifest()
		pred := clickdriver.ClickPrediction{
			Strategy:    clickdriver.BitmapStrategy32x20,
			Action:      "click",
			X:           500,
			Y:           500,
			Confidence:  0.88,
			RiskyProb:   0.01,
			PickedLabel: "Click target",
		}
		op := jscanvas.DecisionCanvasOp{
			Epoch:        man.Epoch,
			FrameID:      2,
			FrameHash:    refHash,
			HasFrameSig:  true,
			FrameLumaSig: refLuma,
			CropHash:     refCrop,
			Do:           jscanvas.OpClick,
			X:            500,
			Y:            500,
			Label:        "Click target",
		}
		out := p.runDecisionHub(context.Background(), decisionHubConfig{
			Mode: decisionHubModeEntry,
			postJSChokepointInput: postJSChokepointInput{
				Goal:    "Click target",
				Options: TurnOptions{PrecomputedDecision: &pred, CanvasOp: &op},
			},
		})
		if out.Handoff == nil || out.Handoff.Reason != "bitmap_frame_stale" || len(bridge.clicks) != 0 {
			t.Fatalf(
				"expected zero-hash luma shift caught as bitmap_frame_stale, got clicks=%d out=%+v",
				len(bridge.clicks),
				out,
			)
		}

		// 2. Same global dHash & global luma, but local 96x96 crop around (500,500) swapped button pattern.
		imgA := makeLocalButtonSwapJPEG(t, 320, 200, false)
		imgB := makeLocalButtonSwapJPEG(t, 320, 200, true)
		fA := &LatestFrame{FrameID: 10, JPEG: imgA, Hash: 0x1234, Decoded: vision.NewDecodedFrame(imgA)}
		fB := &LatestFrame{FrameID: 11, JPEG: imgB, Hash: 0x1234, Decoded: vision.NewDecodedFrame(imgB)}
		hA, lA, cA, _ := ComputeBitmapFrameSig(fA, 500, 500)
		if !bitmapFrameChanged(nil, true, hA, lA, cA, 500, 500, fB) {
			t.Fatal("expected local 96x96 crop dHash swap around (500,500) to be detected as stale")
		}
	})

	t.Run(
		"pass2 aborts with bitmap_cropzoom_frame_stale when frame changes during RefineBitmapCropZoom8x8",
		func(t *testing.T) {
			var mbRef atomic.Pointer[FrameMailbox]
			decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if mb := mbRef.Load(); mb != nil {
					// Single frame swap (not autonomous motion) during Pass-2 RPC.
					_, _ = mb.UpdateWithMeta(20, 320, 200, makeTestPatternJPEG(t, 160, 100, 99), FrameUpdateMeta{})
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"answers": map[string]any{
						"target_visible": map[string]any{"noul": 0.95},
						"is_risky":       map[string]any{"noul": 0.02},
						"col":            map[string]any{"choice": "G", "probabilities": map[string]float64{"G": 0.90}},
						"row":            map[string]any{"choice": "6", "probabilities": map[string]float64{"6": 0.90}},
					},
				})
			}))
			defer decSrv.Close()

			p, bridge, mb := newHubHarness(t, map[int]bool{1: false, 2: true}, decSrv)
			mbRef.Store(mb)
			man := p.JSCanvas().DecisionManifest()
			pred := clickdriver.ClickPrediction{
				Strategy:    clickdriver.BitmapStrategy32x20,
				Action:      "click",
				X:           500,
				Y:           500,
				Confidence:  0.76,
				RiskyProb:   0.02,
				PickedLabel: "Click tiny dot",
			}
			op := jscanvas.DecisionCanvasOp{
				Epoch:   man.Epoch,
				FrameID: 1,
				Do:      jscanvas.OpClick,
				X:       500,
				Y:       500,
				Label:   "Click tiny dot",
			}
			out := p.runDecisionHub(context.Background(), decisionHubConfig{
				Mode: decisionHubModeEntry,
				postJSChokepointInput: postJSChokepointInput{
					Goal:    "Click tiny dot",
					Options: TurnOptions{PrecomputedDecision: &pred, CanvasOp: &op},
				},
			})
			if out.Handoff == nil || out.Handoff.Reason != "bitmap_cropzoom_frame_stale" {
				t.Fatalf("expected bitmap_cropzoom_frame_stale handoff, got %+v", out)
			}
			if len(bridge.clicks) != 1 {
				t.Fatalf("expected Pass-2 stale click aborted, got %d clicks: %+v", len(bridge.clicks), bridge.clicks)
			}
		},
	)

	t.Run(
		"pass2 aborts with privacy_paused and zero Decisions image requests when secure_input arrives during post-click wait",
		func(t *testing.T) {
			var decCalls atomic.Int32
			decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				decCalls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"answers": map[string]any{}})
			}))
			defer decSrv.Close()

			p, bridge, _ := newHubHarness(t, map[int]bool{1: false, 2: true}, decSrv)
			sctx := NewSessionContext()
			p.cfg.SessionContext = sctx
			bridge.onRequestFrame = func() {
				// Trigger SecureInput on the post-click frame wait right after the
				// click completes and before RefineBitmapCropZoom8x8 runs.
				if len(sctx.Snapshot().Actions) > 0 {
					sctx.UpdateUserActivity(false, false, true, false)
				}
			}

			man := p.JSCanvas().DecisionManifest()
			pred := clickdriver.ClickPrediction{
				Strategy:    clickdriver.BitmapStrategy32x20,
				Action:      "click",
				X:           500,
				Y:           500,
				Confidence:  0.76,
				RiskyProb:   0.02,
				PickedLabel: "Click password field",
			}
			op := jscanvas.DecisionCanvasOp{
				Epoch:   man.Epoch,
				FrameID: 1,
				Do:      jscanvas.OpClick,
				X:       500,
				Y:       500,
				Label:   "Click password field",
			}
			out := p.runDecisionHub(context.Background(), decisionHubConfig{
				Mode: decisionHubModeEntry,
				postJSChokepointInput: postJSChokepointInput{
					Goal:    "Click password field",
					Options: TurnOptions{PrecomputedDecision: &pred, CanvasOp: &op},
				},
			})
			if out.Handoff == nil || out.Handoff.Reason != "privacy_paused" {
				t.Fatalf("expected privacy_paused handoff before 8x8 crop-zoom, got %+v", out)
			}
			if decCalls.Load() != 0 {
				t.Fatalf("expected 0 Decisions image requests while PrivacyPaused, got %d", decCalls.Load())
			}
			if len(bridge.clicks) != 1 {
				t.Fatalf("expected no Pass-2 click while PrivacyPaused, got %d clicks", len(bridge.clicks))
			}
		},
	)
}

func makeSolidColorJPEG(t *testing.T, w, h int, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85}); err != nil {
		t.Fatalf("jpeg.Encode: %v", err)
	}
	return buf.Bytes()
}

func makeLocalButtonSwapJPEG(t *testing.T, w, h int, swapped bool) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, color.RGBA{R: 240, G: 240, B: 240, A: 255})
		}
	}
	// Draw a 48x24 two-tone button centered at (w/2, h/2) whose left/right halves swap.
	cx, cy := w/2, h/2
	leftCol := color.RGBA{R: 20, G: 180, B: 40, A: 255}
	rightCol := color.RGBA{R: 220, G: 30, B: 30, A: 255}
	if swapped {
		leftCol, rightCol = rightCol, leftCol
	}
	for y := cy - 12; y < cy+12; y++ {
		for x := cx - 24; x < cx; x++ {
			img.SetRGBA(x, y, leftCol)
		}
		for x := cx; x < cx+24; x++ {
			img.SetRGBA(x, y, rightCol)
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatalf("jpeg.Encode: %v", err)
	}
	return buf.Bytes()
}
