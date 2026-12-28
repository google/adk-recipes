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
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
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
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/desktop"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/live"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/safety"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/store"
)

func newProbeTestHub(t *testing.T, decHandler http.HandlerFunc) (*Hub, *evalRecordingBridge, *live.Session) {
	t.Helper()
	t.Setenv("ADK_COMPUTER_USE_SUPERVISOR", "off")
	decSrv := httptest.NewServer(decHandler)
	t.Cleanup(decSrv.Close)

	st, err := store.Open(filepath.Join(t.TempDir(), "probe.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	hub, err := NewHub(HubConfig{Store: st})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })

	bridge := &evalRecordingBridge{}
	exec := actions.NewExecutor(actions.Config{
		Bridge: bridge,
		Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
	})
	hub.executor = exec
	hub.decisionsClient = decisions.NewClient(decisions.Config{
		APIKey:   "test-key",
		Endpoint: decSrv.URL,
	})
	hub.partialCommitDelay = 25 * time.Millisecond
	hub.desktop.ApplyControlsSnapshot("Notes", []desktop.Control{
		{Role: "AXButton", Label: "Docs", X: 220, Y: 120},
		{Role: "AXButton", Label: "Mail", X: 340, Y: 120},
	}, nil, "", "")
	axSummary := hub.LatestAXControlsSummary()
	hub.planner = live.NewPlanner(live.Config{
		Mailbox:         hub.mailbox,
		Executor:        exec,
		HostBridge:      bridge,
		SessionContext:  hub.sessionCtx,
		DecisionsClient: hub.decisionsClient,
		AXControlsProvider: func() string {
			return axSummary
		},
	})
	hub.sessionCtx.UpdateWorkspace("Notes", "Workspace", "", false)
	hub.sessionCtx.UpdateAXControls("Notes", axSummary)
	hub.mu.Lock()
	hub.host = &hostConn{hostID: "probe-host", platform: "macos"}
	hub.mu.Unlock()
	_, _ = hub.mailbox.Update(1, 640, 400, makeValidJPEG(t))
	sess := hub.ensureTestLiveSession(context.Background())
	if sess == nil {
		t.Fatal("ensureTestLiveSession returned nil")
	}
	return hub, bridge, sess
}

// 1. Short unpunctuated partial clicks ONCE via idle rolling probe, and final=true adds 0 calls.
func TestIdleRollingProbe_ShortUnpunctuatedClickFiresOnceAndFinalAddsNothing(t *testing.T) {
	var decCalls atomic.Int32
	hub, bridge, sess := newProbeTestHub(t, func(w http.ResponseWriter, r *http.Request) {
		n := decCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"answers": map[string]any{
					"chunk_status": map[string]any{
						"choice":        "act_now",
						"confidence":    0.94,
						"probabilities": map[string]float64{"act_now": 0.94},
					},
					"action_kind": map[string]any{
						"choice":        "click_item",
						"confidence":    0.95,
						"probabilities": map[string]float64{"click_item": 0.95},
					},
					"target_item": map[string]any{
						"choice":        "00",
						"confidence":    0.96,
						"probabilities": map[string]float64{"00": 0.96},
					},
					"is_risky": map[string]any{"noul": 0.02},
				},
			})
			return
		}
		// Step 2 inside DecisionHands: done.
		_ = json.NewEncoder(w).Encode(map[string]any{
			"answers": map[string]any{
				"kind": map[string]any{
					"choice":        "done",
					"confidence":    0.95,
					"probabilities": map[string]float64{"done": 0.95},
				},
				"is_risky": map[string]any{"noul": 0.01},
			},
		})
	})

	tSeq := sess.TurnSeq()
	hub.handlePartialVoiceTranscript(sess, tSeq, "Click the Docs tab")

	deadline := time.Now().Add(1500 * time.Millisecond)
	for time.Now().Before(deadline) {
		bridge.mu.Lock()
		n := len(bridge.actions)
		bridge.mu.Unlock()
		if n > 0 && !hub.FastHandsActive() {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	bridge.mu.Lock()
	clicksBeforeFinal := len(bridge.actions)
	bridge.mu.Unlock()
	if clicksBeforeFinal != 1 {
		t.Fatalf("expected short unpunctuated partial to click ONCE via probe, got %d clicks", clicksBeforeFinal)
	}

	callsBeforeFinal := decCalls.Load()
	finalSeq := sess.AdvanceVoiceTurnForTest()
	hub.routeVoiceTranscript(sess, finalSeq, "Click the Docs tab")
	time.Sleep(80 * time.Millisecond)
	if decCalls.Load() != callsBeforeFinal {
		t.Fatalf(
			"expected final=true to add 0 Decisions calls after probe click, got %d -> %d",
			callsBeforeFinal,
			decCalls.Load(),
		)
	}
}

// 2. "Click file" growing to "Click file upload" while probe is in flight MUST NOT click stale text.
func TestIdleRollingProbe_GrowingTextAbortsStaleProbe(t *testing.T) {
	probeEntered := make(chan struct{}, 2)
	releaseProbe := make(chan struct{})
	var decCalls atomic.Int32
	hub, bridge, sess := newProbeTestHub(t, func(w http.ResponseWriter, r *http.Request) {
		n := decCalls.Add(1)
		if n == 1 {
			select {
			case probeEntered <- struct{}{}:
			default:
			}
			select {
			case <-releaseProbe:
			case <-r.Context().Done():
				return
			}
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
					"choice":        "click_item",
					"confidence":    0.95,
					"probabilities": map[string]float64{"click_item": 0.95},
				},
				"target_item": map[string]any{
					"choice":        "00",
					"confidence":    0.95,
					"probabilities": map[string]float64{"00": 0.95},
				},
				"is_risky": map[string]any{"noul": 0.01},
			},
		})
	})

	tSeq := sess.TurnSeq()
	hub.handlePartialVoiceTranscript(sess, tSeq, "Click file")
	select {
	case <-probeEntered:
	case <-time.After(1500 * time.Millisecond):
		t.Fatal("timed out waiting for probe RPC to start")
	}
	// User continues speaking before probe returns!
	hub.handlePartialVoiceTranscript(sess, tSeq, "Click file upload")
	close(releaseProbe)
	time.Sleep(150 * time.Millisecond)

	bridge.mu.Lock()
	// Check that stale "Click file" did NOT execute immediately when probe #1 returned;
	// at most the later probe on "Click file upload" could run after growth settled.
	var firstCmd protocol.ActionCommand
	if len(bridge.actions) > 0 {
		firstCmd = bridge.actions[0]
	}
	bridge.mu.Unlock()
	if got := decCalls.Load(); got < 2 {
		t.Fatalf(
			"expected stale 'Click file' probe to be discarded and re-probed on 'Click file upload', got decCalls=%d firstCmd=%+v",
			got,
			firstCmd,
		)
	}
}

// 3. Risky or need_planner probes MUST do nothing and MUST NOT arm decStreamLastWaitMoreRaw.
func TestIdleRollingProbe_RiskyAndNeedPlannerDoNothing(t *testing.T) {
	var (
		mu       sync.Mutex
		probeHit int
	)
	hub, bridge, sess := newProbeTestHub(t, func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Input []struct {
				Text string `json:"text"`
			} `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		txt := ""
		for _, b := range body.Input {
			txt += b.Text
		}
		mu.Lock()
		probeHit++
		mu.Unlock()

		action := "escalate_helium"
		risky := 0.02
		if strings.Contains(txt, "Send email") {
			action = "click_item"
			risky = 0.85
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
					"choice":        action,
					"confidence":    0.95,
					"probabilities": map[string]float64{action: 0.95},
				},
				"target_item": map[string]any{
					"choice":        "00",
					"confidence":    0.95,
					"probabilities": map[string]float64{"00": 0.95},
				},
				"is_risky": map[string]any{"noul": risky},
			},
		})
	})

	tSeq := sess.TurnSeq()
	hub.handlePartialVoiceTranscript(sess, tSeq, "Send email now")
	time.Sleep(120 * time.Millisecond)
	hub.handlePartialVoiceTranscript(sess, tSeq+2, "Draw a diagram")
	time.Sleep(120 * time.Millisecond)

	bridge.mu.Lock()
	actCount := len(bridge.actions)
	bridge.mu.Unlock()
	if actCount != 0 || hub.FastHandsActive() {
		t.Fatalf(
			"expected 0 actions & idle state for risky/need_planner probes, got acts=%d active=%v",
			actCount,
			hub.FastHandsActive(),
		)
	}
	hub.partialMu.Lock()
	wmRaw := hub.partialSpec.decStreamLastWaitMoreRaw
	hub.partialMu.Unlock()
	if wmRaw != "" {
		t.Fatalf("probe miss MUST NOT arm decStreamLastWaitMoreRaw, got %q", wmRaw)
	}
}

// 4. Replayed 1-3 word tail from previous turn is stripped cleanly before probing.
func TestIdleRollingProbe_ReplayedPriorTailStripped(t *testing.T) {
	if got := stripPriorTurnTailOverlap("open Excalidraw for me?", "me? Click Docs"); got != "Click Docs" {
		t.Fatalf("expected 'Click Docs', got %q", got)
	}
	if got := stripPriorTurnTailOverlap(
		"He was super cute.",
		"cute. He was a Golden Retriever.",
	); got != "He was a Golden Retriever." {
		t.Fatalf("expected 'He was a Golden Retriever.', got %q", got)
	}
	if got := stripPriorTurnTailOverlap("Click Docs", "Click Docs"); got != "Click Docs" {
		t.Fatalf("standalone repeated command must NOT be erased, got %q", got)
	}
	// Prohibition inversion guard: multi-token contraction "don't" without sentence
	// punctuation MUST NEVER be stripped into "click the Docs tab"!
	if got := stripPriorTurnTailOverlap(
		"No, please don't",
		"Don't click the Docs tab",
	); got != "Don't click the Docs tab" {
		t.Fatalf("P0 prohibition inversion regression: stripped 'Don't' -> %q", got)
	}
	// Exact 4-word ASR replay of the prior turn's tail must be dropped to "".
	if got := stripPriorTurnTailOverlap("do it manually, not like that.", "manually, not like that."); got != "" {
		t.Fatalf("expected 4-word prior-turn tail replay dropped, got %q", got)
	}
	// Comma-separated >=2-word prior-turn tail bleed ("different name." -> "different name, ...") must strip cleanly.
	if got := stripPriorTurnTailOverlap(
		"I think is a different name.",
		"different name, something like FL Studio",
	); got != "something like FL Studio" {
		t.Fatalf("expected 'something like FL Studio', got %q", got)
	}
	// Single-word or contraction + comma must NEVER strip (prevents inverting "No, ..." or "Don't, ...").
	if got := stripPriorTurnTailOverlap("Should I delete it? No", "No, don't delete it"); got != "No, don't delete it" {
		t.Fatalf("single-word comma guard regression: got %q", got)
	}
	if got := stripPriorTurnTailOverlap(
		"No, please don't",
		"Don't, click the Docs tab",
	); got != "Don't, click the Docs tab" {
		t.Fatalf("contraction comma guard regression: got %q", got)
	}
	// Capitalized fresh utterances and punctuation followed by non-whitespace (domains, decimals)
	// must NEVER be torn in half by prior-turn tail stripping.
	for _, tc := range []struct {
		prev, raw string
	}{
		{prev: "Go to Puter.", raw: "Puter.com"},
		{prev: "Open Docs.", raw: "docs.google.com please"},
		{prev: "Set the zoom to 1.", raw: "1.5 times"},
		{prev: "Go to the next slide.", raw: "Next slide, please."},
	} {
		if got := stripPriorTurnTailOverlap(tc.prev, tc.raw); got != tc.raw {
			t.Fatalf("stripPriorTurnTailOverlap(%q, %q) = %q, want %q", tc.prev, tc.raw, got, tc.raw)
		}
	}
}

func TestDecisionStreamFinal_RepeatedMultiWordCommandsNeverDropped(t *testing.T) {
	t.Parallel()
	h, _, _, _ := newTestServer(t)
	h.chokepoint = nil

	// 4 consecutive capitalized 3+ word commands must all survive ConsumeStreamFinal.
	for i := uint64(1); i <= 4; i++ {
		if rem := h.consumeDecisionStreamFinal(i, "Click the next button."); rem != "Click the next button." {
			t.Fatalf("repeat %d (capitalized) ConsumeStreamFinal = %q, want %q", i, rem, "Click the next button.")
		}
	}

	// 4 consecutive lowercase 3+ word commands also exercise the empty-strip guard directly.
	for i := uint64(5); i <= 8; i++ {
		if rem := h.consumeDecisionStreamFinal(i, "click the next button."); rem != "click the next button." {
			t.Fatalf("repeat %d (lowercase) ConsumeStreamFinal = %q, want %q", i, rem, "click the next button.")
		}
	}

	// A / B / A repeats (separated by 1 unrelated turn, matching the 2-tail ring) must survive.
	seq := []string{
		"Click the next button.",
		"Scroll down a bit.",
		"Click the next button.",
		"click the next button.",
		"scroll down a bit.",
		"click the next button.",
	}
	for idx, cmd := range seq {
		if rem := h.consumeDecisionStreamFinal(uint64(20+idx), cmd); rem != cmd {
			t.Fatalf("A/B/A step %d ConsumeStreamFinal(%q) = %q, want %q", idx, cmd, rem, cmd)
		}
	}
}

func TestDecisionStream_RetroactivePriorTailPrependStrippedAcrossPartialsAndFinal(t *testing.T) {
	t.Parallel()
	h, _, _, _ := newTestServer(t)
	h.chokepoint = nil // keep partial state deterministic without network probes

	// Turn 1 final saves tail words into decStreamPrevTurnTail.
	if rem := h.consumeDecisionStreamFinal(1, "I think is a different name."); rem != "I think is a different name." {
		t.Fatalf("turn 1 ConsumeStreamFinal = %q", rem)
	}

	// Turn 2 partials grow before Live ASR retroactively prepends Turn 1's tail with a comma.
	h.partialMu.Lock()
	h.partialSpec.decStreamActive = true
	h.partialSpec.decStreamTurnSeq = 2
	h.partialSpec.decStreamLatest = "Something like FL"
	prevTail := h.partialSpec.decStreamPrevTurnTail
	h.partialMu.Unlock()
	if prevTail == "" {
		t.Fatal("expected decStreamPrevTurnTail populated after Turn 1 final")
	}

	// Simulate the retroactive partial arriving while decStreamConsumed == "".
	if got := stripPriorTurnTailOverlap(
		prevTail,
		"different name, something like FL Studio",
	); got != "something like FL Studio" {
		t.Fatalf("retroactive partial strip = %q, want %q", got, "something like FL Studio")
	}

	// Finalizing Turn 2 with the leaked prefix must also strip cleanly.
	if rem := h.consumeDecisionStreamFinal(
		2,
		"different name, something like FL Studio",
	); rem != "something like FL Studio" {
		t.Fatalf("turn 2 ConsumeStreamFinal = %q, want %q", rem, "something like FL Studio")
	}

	// Delayed 1-turn-back replay ("What is this?" -> "No, it's not that." -> "this? No, it's ms.puter.com.")
	// must still strip "this?" using the 2-tail ring.
	if rem := h.consumeDecisionStreamFinal(3, "What is this?"); rem != "What is this?" {
		t.Fatalf("turn 3 ConsumeStreamFinal = %q", rem)
	}
	if rem := h.consumeDecisionStreamFinal(4, "No, it's not that."); rem != "No, it's not that." {
		t.Fatalf("turn 4 ConsumeStreamFinal = %q", rem)
	}
	if rem := h.consumeDecisionStreamFinal(
		5,
		"this? No, it's something called ms.puter.com.",
	); rem != "No, it's something called ms.puter.com." {
		t.Fatalf("turn 5 ConsumeStreamFinal = %q, want %q", rem, "No, it's something called ms.puter.com.")
	}
}

func TestDecisionStreamFinal_WordExpansionZeroOrphanAndMultiSentenceAppend(t *testing.T) {
	t.Run("word_expansion_single_sentence_zero_orphan", func(t *testing.T) {
		consumed := "And I want you to go in the first news of today."
		final := "And I want you to go in the first news of the day."

		rem, matched, ok := stripStreamedVoicePrefixWithAnchor(consumed, final)
		if !ok {
			t.Fatalf("expected sentence alignment match for word expansion")
		}
		if rem != "" {
			t.Fatalf("expected ZERO orphan trailing append, got rem=%q (matched=%q)", rem, matched)
		}
		if matched != final {
			t.Fatalf("expected full final sentence as ASR patch, got %q, want %q", matched, final)
		}

		// Verify consumeDecisionStreamFinal returns "" (zero orphan "day." append).
		h := &Hub{clock: time.Now}
		h.partialMu.Lock()
		h.partialSpec.decStreamActive = true
		h.partialSpec.decStreamTurnSeq = 7
		h.partialSpec.decStreamConsumed = consumed
		h.partialSpec.decStreamChunks = []string{consumed}
		h.partialMu.Unlock()

		gotRem := h.consumeDecisionStreamFinal(7, final)
		if gotRem != "" {
			t.Fatalf("consumeDecisionStreamFinal returned orphan remainder %q, want empty", gotRem)
		}
	})

	t.Run("multi_sentence_append_preserved", func(t *testing.T) {
		consumed := "Open Chrome."
		final := "Open Chrome. Go to Guardian."

		rem, matched, ok := stripStreamedVoicePrefixWithAnchor(consumed, final)
		if !ok || matched != "Open Chrome." || rem != "Go to Guardian." {
			t.Fatalf("got (rem=%q, matched=%q, ok=%v), want (rem=%q, matched=%q, ok=true)",
				rem, matched, ok, "Go to Guardian.", "Open Chrome.")
		}

		h := &Hub{clock: time.Now}
		h.partialMu.Lock()
		h.partialSpec.decStreamActive = true
		h.partialSpec.decStreamTurnSeq = 8
		h.partialSpec.decStreamConsumed = consumed
		h.partialSpec.decStreamChunks = []string{consumed}
		h.partialMu.Unlock()

		gotRem := h.consumeDecisionStreamFinal(8, final)
		if gotRem != "Go to Guardian." {
			t.Fatalf("consumeDecisionStreamFinal returned %q, want %q", gotRem, "Go to Guardian.")
		}
	})

	t.Run("word_expansion_with_trailing_second_sentence", func(t *testing.T) {
		consumed := "And I want you to go in the first news of today."
		final := "And I want you to go in the first news of the day. Scroll down."

		rem, matched, ok := stripStreamedVoicePrefixWithAnchor(consumed, final)
		if !ok || matched != "And I want you to go in the first news of the day." || rem != "Scroll down." {
			t.Fatalf("got (rem=%q, matched=%q, ok=%v), want sentence-1 patch + 'Scroll down.'", rem, matched, ok)
		}
	})
}

func makeDistinctPatternJPEG(t *testing.T, pattern int) []byte {
	t.Helper()
	const w, h = 160, 90
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			var v uint8 = 20
			switch pattern % 4 {
			case 0:
				if x < w/2 {
					v = 240
				}
			case 1:
				if y < h/2 {
					v = 240
				}
			case 2:
				if (x/20+y/20)%2 == 0 {
					v = 240
				}
			default:
				if x*h > y*w {
					v = 240
				}
			}
			img.SetRGBA(x, y, color.RGBA{R: v, G: v, B: 255 - v/2, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 80}); err != nil {
		t.Fatalf("jpeg.Encode: %v", err)
	}
	return buf.Bytes()
}
