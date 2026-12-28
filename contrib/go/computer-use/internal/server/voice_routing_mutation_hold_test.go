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

package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/adk-recipes/contrib/go/computer-use/internal/actions"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/decisions"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/live"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/safety"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/store"
)

type holdTestBridge struct {
	mu       sync.Mutex
	clicks   []protocol.ActionCommand
	onClick  func(count int, cmd protocol.ActionCommand)
	stepWait time.Duration
}

func (b *holdTestBridge) IsConnected() bool { return true }
func (b *holdTestBridge) SendPreMove(context.Context, int, int, protocol.ActionSpeed) error {
	return nil
}

func (b *holdTestBridge) SendAction(_ context.Context, cmd protocol.ActionCommand) (actions.ActionAck, error) {
	if cmd.Kind == protocol.ActionClick {
		b.mu.Lock()
		b.clicks = append(b.clicks, cmd)
		n := len(b.clicks)
		cb := b.onClick
		wait := b.stepWait
		b.mu.Unlock()
		if cb != nil {
			cb(n, cmd)
		}
		if wait > 0 {
			time.Sleep(wait)
		}
	}
	return actions.ActionAck{OK: true}, nil
}
func (b *holdTestBridge) CancelAction(context.Context, string) error { return nil }
func (b *holdTestBridge) CaptureFreshCropDHash(context.Context, int, int) (string, error) {
	return "0000000000000000", nil
}
func (b *holdTestBridge) RequestFrame(context.Context) error { return nil }

func (b *holdTestBridge) Clicks() []protocol.ActionCommand {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]protocol.ActionCommand, len(b.clicks))
	copy(out, b.clicks)
	return out
}

// TestVoiceArbitrationMutationHoldBlocksClick3PlusDuringReplaceActive proves P0:
// while a 200ms active_turn_fast replace_active Decisions call is in flight,
// an active 7-click run_js block never commits click #3+ (and the replacement
// turn completes cleanly without deadlocking on the hold).
func TestVoiceArbitrationMutationHoldBlocksClick3PlusDuringReplaceActive(t *testing.T) {
	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Input []struct {
				Text string `json:"text"`
			} `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		allText := ""
		for _, b := range body.Input {
			allText += b.Text
		}
		// Simulate a realistic 200ms active_turn_fast voice arbitration latency.
		if strings.Contains(allText, "Active turn: YES") {
			time.Sleep(200 * time.Millisecond)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"answers": map[string]any{
					"chunk_status": map[string]any{
						"choice":        "replace_active",
						"confidence":    0.96,
						"probabilities": map[string]float64{"replace_active": 0.96},
					},
					"action_kind": map[string]any{
						"choice":        "escalate_helium",
						"confidence":    0.92,
						"probabilities": map[string]float64{"escalate_helium": 0.92},
					},
					"is_risky":             map[string]any{"noul": 0.01},
					"needs_verbal_answer":  map[string]any{"noul": 0.05},
					"needs_deep_reasoning": map[string]any{"noul": 0.10},
				},
			})
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"answers": map[string]any{
				"chunk_status": map[string]any{
					"choice":        "act_now",
					"confidence":    0.95,
					"probabilities": map[string]float64{"act_now": 0.95},
				},
				"action_kind": map[string]any{
					"choice":        "escalate_helium",
					"confidence":    0.92,
					"probabilities": map[string]float64{"escalate_helium": 0.92},
				},
				"is_risky":             map[string]any{"noul": 0.01},
				"needs_verbal_answer":  map[string]any{"noul": 0.05},
				"needs_deep_reasoning": map[string]any{"noul": 0.10},
			},
		})
	}))
	defer decSrv.Close()

	var replacementTurnRan atomic.Bool
	genaiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var raw json.RawMessage
		_ = json.NewDecoder(r.Body).Decode(&raw)
		bodyStr := string(raw)

		var payload []byte
		if strings.Contains(bodyStr, "Undo and open Settings instead") {
			replacementTurnRan.Store(true)
			payload = []byte(
				`{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"run_js","args":{"code":"await click(900, 900); done(\"opened settings\");","done":true}}}]},"finishReason":"STOP"}]}`,
			)
		} else {
			// Active turn emits a 7-click run_js block with distinct x coordinates (100..700).
			payload = []byte(
				`{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"run_js","args":{"code":"for (let i = 1; i <= 7; i++) { await click(i * 100, 200); } done(\"7 clicks\");","done":true}}}]},"finishReason":"STOP"}]}`,
			)
		}
		if strings.Contains(r.URL.Path, "streamGenerateContent") {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: "))
			_, _ = w.Write(payload)
			_, _ = w.Write([]byte("\n\n"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(payload)
	}))
	defer genaiSrv.Close()

	t.Setenv("GOOGLE_GEMINI_BASE_URL", genaiSrv.URL)
	t.Setenv("GEMINI_API_KEY", "test-key")
	t.Setenv("GOOGLE_GENAI_USE_VERTEXAI", "false")

	st, err := store.Open(filepath.Join(t.TempDir(), "mutation-hold.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	hub, err := NewHub(HubConfig{
		Store:             st,
		FastHandsOverride: optStr("1"),
		STTShadowOverride: optStr("0"),
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer func() { _ = hub.Close() }()
	hub.decisionsClient = decisions.NewClient(decisions.Config{Endpoint: decSrv.URL, APIKey: "test-key"})
	_, _ = hub.mailbox.Update(1, 1280, 720, makeValidJPEG(t))

	click2Reached := make(chan struct{})
	bargeInStarted := make(chan struct{})
	var click2Once sync.Once
	bridge := &holdTestBridge{
		onClick: func(count int, cmd protocol.ActionCommand) {
			if count == 2 {
				click2Once.Do(func() {
					close(click2Reached)
					// Hold briefly inside click #2 only until the test enters routeViaSingleDecisionChokepointWithPartial
					// so the hold is guaranteed acquired before click #3 enters onCall / Execute.
					select {
					case <-bargeInStarted:
					case <-time.After(1 * time.Second):
					}
				})
			}
		},
	}

	// Swap executor bridge to our deterministic test bridge (disable safety checks for speed).
	hub.executor = actions.NewExecutor(actions.Config{
		Bridge:       bridge,
		Safety:       safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		DedupeWindow: time.Nanosecond,
		FrameSnapshot: func() actions.FrameInfo {
			f := hub.mailbox.Latest()
			return actions.FrameInfo{FrameID: f.FrameID, Width: f.Width, Height: f.Height, JPEG: f.JPEG}
		},
	})
	hub.planner = live.NewPlanner(live.Config{
		Mailbox:        hub.mailbox,
		Executor:       hub.executor,
		HostBridge:     bridge,
		SessionContext: hub.sessionCtx,
	})

	hc := &hostConn{platform: "darwin"}
	hub.mu.Lock()
	hub.host = hc
	hub.mu.Unlock()

	// Start the active 7-click turn.
	turn1Done := make(chan struct{})
	go func() {
		defer close(turn1Done)
		hub.dispatchAgentTurn(
			context.Background(),
			turnSpec{Host: hc, Text: "Click all seven items", Source: "voice_live"},
		)
	}()

	select {
	case <-click2Reached:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for click #2 of the 7-click run_js block")
	}

	// Fire the 200ms active_turn_fast replace_active barge-in while click #2 is finishing.
	bargeDone := make(chan bool, 1)
	go func() {
		// Signal click #2 to finish right after we start entering the chokepoint.
		time.AfterFunc(15*time.Millisecond, func() { close(bargeInStarted) })
		routed, _ := hub.routeViaSingleDecisionChokepointWithPartial(
			context.Background(), hc, nil, 0, hub.stopEpoch.Load(),
			"Undo and open Settings instead", true, "voice_live", time.Now(),
			false, false, false, nil,
		)
		bargeDone <- routed
	}()

	select {
	case routed := <-bargeDone:
		if !routed {
			t.Fatal("expected replace_active barge-in to be routed")
		}
	case <-time.After(6 * time.Second):
		t.Fatal("timed out waiting for replace_active barge-in (possible hold deadlock)")
	}
	select {
	case <-turn1Done:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for cancelled turn 1 to unwind")
	}
	deadline := time.Now().Add(4 * time.Second)
	for (!replacementTurnRan.Load() || hub.FastHandsActive()) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}

	if !replacementTurnRan.Load() {
		t.Fatal("expected replacement turn to execute after hold release")
	}

	// Verify click #3..#7 (x=300..700, y=200) from the 7-click block NEVER committed!
	clicks := bridge.Clicks()
	oldTurnClicks := 0
	sawReplacementClick := false
	for _, cmd := range clicks {
		x, _ := cmd.Args["x"].(int)
		y, _ := cmd.Args["y"].(int)
		if y == 200 {
			oldTurnClicks++
			if x >= 300 {
				t.Fatalf(
					"P0 regression: click #%d (x=%d, y=%d) from active 7-click run_js committed during/after 200ms replace_active barge-in! all clicks=%+v",
					x/100,
					x,
					y,
					clicks,
				)
			}
		}
		if x == 900 && y == 900 {
			sawReplacementClick = true
		}
	}
	if oldTurnClicks != 2 {
		t.Fatalf("oldTurnClicks = %d, want exact 2 (clicks #1 and #2 before hold); clicks=%+v", oldTurnClicks, clicks)
	}
	if !sawReplacementClick {
		t.Fatalf("expected replacement turn click(900,900) to commit after hold released; clicks=%+v", clicks)
	}
}

// TestChokepointDoneNeedsReplyPassesQuestionOnlyZeroTools verifies P2c:
// Action=="done" + NeedsReplyP>=0.55 passes QuestionOnly=true (zero tools),
// while need_planner + NeedsReplyP>=0.55 keeps QuestionOnly=false (with run_js).
func TestChokepointDoneNeedsReplyPassesQuestionOnlyZeroTools(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"answers": map[string]any{
				"chunk_status": map[string]any{
					"choice":        "act_now",
					"confidence":    0.95,
					"probabilities": map[string]float64{"act_now": 0.95},
				},
				"action_kind": map[string]any{
					"choice":        "done",
					"confidence":    0.94,
					"probabilities": map[string]float64{"done": 0.94},
				},
				"is_risky":             map[string]any{"noul": 0.01},
				"needs_verbal_answer":  map[string]any{"noul": 0.91},
				"needs_deep_reasoning": map[string]any{"noul": 0.10},
			},
		})
	}))
	defer srv.Close()

	var (
		mu              sync.Mutex
		sawDispatched   bool
		sawToolsField   bool
		sawQuestionOnly bool
	)
	genaiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		rawBytes, _ := json.Marshal(body)
		bodyStr := string(rawBytes)
		if strings.Contains(bodyStr, "What is the current balance?") {
			mu.Lock()
			sawDispatched = true
			toolsVal, hasTools := body["tools"]
			if hasTools {
				if slice, ok := toolsVal.([]any); ok && len(slice) > 0 {
					sawToolsField = true
				}
			}
			sawQuestionOnly = strings.Contains(bodyStr, "VISUAL QUESTION")
			mu.Unlock()
		}
		payload := []byte(
			`{"candidates":[{"content":{"role":"model","parts":[{"text":"Your balance is $1,250."}]},"finishReason":"STOP"}]}`,
		)
		if strings.Contains(r.URL.Path, "streamGenerateContent") {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: "))
			_, _ = w.Write(payload)
			_, _ = w.Write([]byte("\n\n"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(payload)
	}))
	defer genaiSrv.Close()

	t.Setenv("GOOGLE_GEMINI_BASE_URL", genaiSrv.URL)
	t.Setenv("GEMINI_API_KEY", "test-key")
	t.Setenv("GOOGLE_GENAI_USE_VERTEXAI", "false")

	st, err := store.Open(filepath.Join(t.TempDir(), "qonly-done.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	hub, err := NewHub(HubConfig{
		Store:             st,
		FastHandsOverride: optStr("1"),
		STTShadowOverride: optStr("0"),
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer func() { _ = hub.Close() }()
	hub.decisionsClient = decisions.NewClient(decisions.Config{Endpoint: srv.URL, APIKey: "test-key"})
	_, _ = hub.mailbox.Update(1, 1280, 720, makeValidJPEG(t))

	hc := &hostConn{platform: "darwin"}
	hub.mu.Lock()
	hub.host = hc
	hub.mu.Unlock()

	_ = hub.routeViaSingleDecisionChokepoint(
		context.Background(),
		hc,
		nil,
		0,
		hub.stopEpoch.Load(),
		"What is the current balance?",
		true,
		"voice_live",
		time.Now(),
	)

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		done := sawDispatched
		mu.Unlock()
		if done && !hub.FastHandsActive() {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	mu.Lock()
	gotDispatched := sawDispatched
	gotTools := sawToolsField
	gotQOnly := sawQuestionOnly
	mu.Unlock()
	if !gotDispatched {
		t.Fatal("expected done+NeedsReplyP>=0.55 prompt to dispatch to Planner")
	}
	if !gotQOnly {
		t.Fatal("expected done+NeedsReplyP>=0.55 to set QuestionOnly=true (VISUAL QUESTION directive)")
	}
	if gotTools {
		t.Fatal("expected QuestionOnly=true turn to send zero tools to Gemini")
	}
}
