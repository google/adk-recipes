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
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/genai"

	"github.com/google/adk-recipes/contrib/go/computer-use/internal/actions"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/decisions"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/decisions/clickdriver"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/live"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/safety"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/store"
)

type evalRecordingBridge struct {
	mu      sync.Mutex
	actions []protocol.ActionCommand
}

func (b *evalRecordingBridge) IsConnected() bool { return true }

func (b *evalRecordingBridge) SendPreMove(context.Context, int, int, protocol.ActionSpeed) error {
	return nil
}

func (b *evalRecordingBridge) SendAction(_ context.Context, cmd protocol.ActionCommand) (actions.ActionAck, error) {
	b.mu.Lock()
	b.actions = append(b.actions, cmd)
	b.mu.Unlock()
	return actions.ActionAck{OK: true}, nil
}

func (b *evalRecordingBridge) CancelAction(context.Context, string) error { return nil }

func (b *evalRecordingBridge) CaptureFreshCropDHash(context.Context, int, int) (string, error) {
	return "", nil
}

func (b *evalRecordingBridge) RequestFrame(context.Context) error { return nil }

func makeDistinctColorJPEG(t *testing.T, r, g, b uint8) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 64, 48))
	c := color.RGBA{R: r, G: g, B: b, A: 255}
	for y := 0; y < 48; y++ {
		for x := 0; x < 64; x++ {
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 80}); err != nil {
		t.Fatalf("jpeg.Encode: %v", err)
	}
	return buf.Bytes()
}

// TestConcurrentVoiceAndActing verifies concurrent LISTEN + VIEW + ACT in
// ADK Computer Use Decision mode:
//   - LISTEN: continuous non-stop streaming partials (no final=true) chunk and
//     launch Step 1 immediately, then concurrently live_voice_append Sentences 2
//     and 3 while Step 1 is actively executing, tolerate ASR word revisions
//     ("Excalibur" -> "Excalidraw"), handle unpunctuated comma streams, and
//     dispatch ONLY the unspoken trailing suffix on final=true.
//   - VIEW: live distinct JPEG frames stream into FrameMailbox while acting and
//     Planner Step 2 receives the fresh Frame-3 JPEG bytes inline.
//   - ACT: real HostBridge action executes (ok=true) during Step 1 while voice
//     and frames stream concurrently.
//   - Routing hardening: shorthand repeats don't wipe richer goals, real
//     replacements ("Make Slides for the team.") DO replace, and ambient_ignore
//     (0.84/0.88/0.90) never leaks into turns.
func TestConcurrentVoiceAndActing(t *testing.T) {
	t.Setenv("ADK_COMPUTER_USE_SUPERVISOR", "off")

	var (
		mu             sync.Mutex
		chokepointSeen []string
		req2Body       string
	)
	holdStep1 := make(chan struct{})
	step1Entered := make(chan struct{}, 4)

	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Input []struct {
				Text string `json:"text"`
			} `json:"input"`
			Questions map[string]json.RawMessage `json:"questions"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		txt := ""
		for _, b := range body.Input {
			txt += b.Text
		}
		_, isChokepoint := body.Questions["chunk_status"]
		if isChokepoint {
			mu.Lock()
			chokepointSeen = append(chokepointSeen, txt)
			mu.Unlock()
		}

		trimmed := strings.TrimRight(txt, "\n")
		lastLine := trimmed
		if idx := strings.LastIndex(trimmed, "\n"); idx >= 0 {
			lastLine = trimmed[idx+1:]
		}
		status, stProb := "act_now", 0.88
		action, actProb := "escalate_helium", 0.85
		switch {
		case strings.Contains(txt, "Active turn: YES") && strings.Contains(lastLine, "main entry door for ADK"):
			status, stProb = "append_active", 0.82
		case strings.Contains(txt, "Active turn: YES") && strings.Contains(lastLine, "Agent Garden support"):
			status, stProb = "append_active", 0.84
		case strings.Contains(txt, "Active turn: YES") && strings.Contains(lastLine, "Let's go to Excalibur."):
			status, stProb = "replace_active", 0.67
		case strings.Contains(txt, "Active turn: YES") && strings.Contains(lastLine, "Make Slides for the team."):
			status, stProb = "replace_active", 0.86
		case strings.Contains(lastLine, "Let's go."):
			status, stProb = "ambient_ignore", 0.88
			action, actProb = "escalate_helium", 0.59
		case strings.Contains(lastLine, "Non so dove ho messo le chiavi"):
			status, stProb = "ambient_ignore", 0.84
			action, actProb = "escalate_helium", 0.82
		case strings.Contains(lastLine, "Done, stuff like that"):
			status, stProb = "ambient_ignore", 0.90
			action, actProb = "escalate_helium", 0.74
		}

		resp := map[string]any{
			"answers": map[string]any{
				"chunk_status": map[string]any{
					"choice":        status,
					"confidence":    stProb,
					"probabilities": map[string]float64{status: stProb},
				},
				"action_kind": map[string]any{
					"choice":        action,
					"confidence":    actProb,
					"probabilities": map[string]float64{action: actProb},
				},
				"is_risky":             map[string]any{"noul": 0.02},
				"needs_verbal_answer":  map[string]any{"noul": 0.05},
				"needs_deep_reasoning": map[string]any{"noul": 0.30},
				"is_multi_step":        map[string]any{"noul": 0.20},
			},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer decSrv.Close()

	// Fake streaming Gemini Planner server: Step 1 waits on holdStep1 (so voice
	// and frames stream concurrently while acting!), emits a real click action
	// against evalRecordingBridge, then Step 2 receives BOTH the fresh Frame-3
	// JPEG bytes AND Sentences 2 & 3!
	genaiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		bodyStr := string(raw)
		isStep2 := strings.Contains(bodyStr, "functionResponse")
		mu.Lock()
		if isStep2 && req2Body == "" {
			req2Body = bodyStr
		}
		mu.Unlock()

		var chunk map[string]any
		if !isStep2 {
			select {
			case step1Entered <- struct{}{}:
			default:
			}
			select {
			case <-holdStep1:
			case <-r.Context().Done():
				return
			}
			chunk = map[string]any{
				"candidates": []any{map[string]any{
					"content": map[string]any{
						"role": "model",
						"parts": []any{map[string]any{
							"functionCall": map[string]any{
								"name": "run_js",
								"args": map[string]any{"code": "await click(420, 310);"},
							},
						}},
					},
					"finishReason": "STOP",
				}},
			}
		} else {
			chunk = map[string]any{
				"candidates": []any{map[string]any{
					"content": map[string]any{
						"role":  "model",
						"parts": []any{map[string]any{"text": "Done."}},
					},
					"finishReason": "STOP",
				}},
			}
		}
		b, _ := json.Marshal(chunk)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
	}))
	defer genaiSrv.Close()

	gc, err := genai.NewClient(context.Background(), &genai.ClientConfig{
		APIKey:      "test-key",
		Backend:     genai.BackendGeminiAPI,
		HTTPOptions: genai.HTTPOptions{BaseURL: genaiSrv.URL},
	})
	if err != nil {
		t.Fatalf("genai.NewClient: %v", err)
	}

	st, err := store.Open(filepath.Join(t.TempDir(), "concurrent.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	hub, err := NewHub(HubConfig{Store: st})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	defer func() { _ = hub.Close() }()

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
	hub.partialCommitDelay = 40 * time.Millisecond
	hub.planner = live.NewPlanner(live.Config{
		Mailbox:         hub.mailbox,
		Executor:        exec,
		HostBridge:      bridge,
		SessionContext:  hub.sessionCtx,
		GenAIClient:     gc,
		DecisionsClient: hub.decisionsClient,
	})

	hc := &hostConn{hostID: "test-host", platform: "macos"}
	hub.mu.Lock()
	hub.host = hc
	hub.mu.Unlock()

	frame1JPEG := makeDistinctColorJPEG(t, 10, 20, 30)
	frame2JPEG := makeDistinctColorJPEG(t, 40, 120, 60)
	frame3JPEG := makeDistinctColorJPEG(t, 220, 30, 180)
	frame3B64 := base64.StdEncoding.EncodeToString(frame3JPEG)
	_, _ = hub.mailbox.Update(1, 640, 400, frame1JPEG)

	sess := hub.ensureTestLiveSession(context.Background())
	if sess == nil {
		t.Fatal("ensureTestLiveSession returned nil")
	}

	// --- Scenario 1: Concurrent LISTEN + VIEW + ACT (no final=true while talking!) ---
	turnSeq := sess.TurnSeq()
	s1 := "Reset Excalibur canvas and draw agent starter pack."
	s1Revised := "Reset Excalidraw canvas and draw agent-starter-pack." // ASR word + hyphen revision!
	s2 := "It evolved into the main entry door for ADK."
	s3 := "And then it added Agent Garden support for customers."
	s4 := "Save the final diagram."

	hub.handlePartialVoiceTranscript(sess, turnSeq, s1)
	time.Sleep(15 * time.Millisecond)
	hub.handlePartialVoiceTranscript(sess, turnSeq, s1+" It evolved into")

	// ACT starts concurrently WITHOUT waiting for final=true!
	select {
	case <-step1Entered:
	case <-time.After(1500 * time.Millisecond):
		t.Fatal("CONCURRENT FAIL: continuous streaming partial NEVER launched action while user kept speaking!")
	}

	// While Step 1 is actively running:
	//  - LISTEN: user keeps speaking Sentences 2 & 3 (and ASR revises "Excalibur" -> "Excalidraw"!).
	//  - VIEW: host streams distinct Frame 2 & Frame 3 JPEGs into FrameMailbox!
	_, _ = hub.mailbox.Update(2, 640, 400, frame2JPEG)
	hub.handlePartialVoiceTranscript(sess, turnSeq, s1Revised+" "+s2+" And then")
	time.Sleep(220 * time.Millisecond)
	_, _ = hub.mailbox.Update(3, 640, 400, frame3JPEG)
	hub.handlePartialVoiceTranscript(sess, turnSeq, s1Revised+" "+s2+" "+s3)
	time.Sleep(220 * time.Millisecond)

	// Release Step 1 so the real click action executes and Step 2 runs!
	close(holdStep1)
	deadline := time.Now().Add(3 * time.Second)
	for hub.fastHandsActive.Load() > 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}

	// Assert ACT: real click command executed with ok=true.
	bridge.mu.Lock()
	actCount := len(bridge.actions)
	bridge.mu.Unlock()
	if actCount == 0 {
		t.Fatal("CONCURRENT ACT FAIL: expected at least 1 real HostBridge action executed")
	}

	// Assert LISTEN + VIEW: Step 2 prompt received BOTH Sentence 2 AND Sentence 3 AND Frame-3 JPEG bytes!
	mu.Lock()
	gotReq2 := req2Body
	callsBeforeFinal := len(chokepointSeen)
	mu.Unlock()
	if !strings.Contains(gotReq2, "main entry door for ADK") || !strings.Contains(gotReq2, "Agent Garden support") {
		t.Fatalf("CONCURRENT LISTEN FAIL: Planner Step 2 missed Sentence 2 or 3:\n%s", gotReq2)
	}
	if !strings.Contains(gotReq2, frame3B64[:48]) {
		t.Fatalf("CONCURRENT VIEW FAIL: Planner Step 2 did not receive fresh Frame-3 JPEG bytes")
	}

	// Assert final=true with ASR revision + trailing suffix s4 dispatches ONLY s4 (NOT s1/s2/s3!).
	// Mirror live.Session advancing turnSeq (0 -> 1) on InputTranscription.Finished=true.
	finalTurnSeq := sess.AdvanceVoiceTurnForTest()
	hub.routeVoiceTranscript(sess, finalTurnSeq, s1Revised+" "+s2+" "+s3+" "+s4)
	time.Sleep(100 * time.Millisecond)
	mu.Lock()
	if len(chokepointSeen) != callsBeforeFinal+1 {
		t.Fatalf(
			"TRAILING SUFFIX FAIL: expected 1 chokepoint call for s4, got %d -> %d",
			callsBeforeFinal,
			len(chokepointSeen),
		)
	}
	lastSeen := chokepointSeen[len(chokepointSeen)-1]
	mu.Unlock()
	if !strings.Contains(lastSeen, "Save the final diagram") || strings.Contains(lastSeen, "Reset Excalidraw") {
		t.Fatalf("ASR REVISION DEDUPE FAIL: expected ONLY trailing s4, got:\n%s", lastSeen)
	}
	deadline = time.Now().Add(2 * time.Second)
	for hub.fastHandsActive.Load() > 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}

	// --- Scenario 2: Shorthand repeat ignored, real replacement NOT swallowed ---
	richGoal := "Okay, see no worries. Let's do something else. Let's go to Excalibur and while I'm telling you a story, you make a diagram for the team."
	hub.sessionCtx.SetGoal(turnSeq+1, richGoal, false, nil)
	hub.fastHandsActive.Store(2)
	turnsBeforeRepeat := len(hub.sessionCtx.Snapshot().Turns)
	_ = hub.routeViaSingleDecisionChokepoint(
		context.Background(),
		hc,
		sess,
		turnSeq+1,
		hub.stopEpoch.Load(),
		"Let's go to Excalibur.",
		true,
		"voice_live",
		time.Now(),
	)
	time.Sleep(40 * time.Millisecond)
	if got := hub.sessionCtx.Snapshot().ActiveGoal; got != richGoal ||
		len(hub.sessionCtx.Snapshot().Turns) != turnsBeforeRepeat {
		t.Fatalf("SHORTHAND REPLACE FAIL: shorthand repeat wiped richer active goal")
	}
	// Real replacement ("Make Slides for the team.") and rearranged subset ("Delete the red box.") MUST NOT be swallowed!
	if isShorthandRepeatOfActiveGoal("Make Slides for the team.", richGoal) {
		t.Fatal("SHORTHAND FALSE POSITIVE: real replacement 'Make Slides for the team.' was swallowed")
	}
	if isShorthandRepeatOfActiveGoal("No, open Chrome and save.", richGoal) {
		t.Fatal("SHORTHAND FALSE POSITIVE: negated command was swallowed")
	}
	rearrangedGoal := "Draw a red box and a blue box, connect them with an arrow, then delete the old label and go to the next slide."
	if isShorthandRepeatOfActiveGoal("Delete the red box.", rearrangedGoal) ||
		isShorthandRepeatOfActiveGoal("Delete the arrow.", rearrangedGoal) {
		t.Fatal("regression: rearranged subset command was swallowed as shorthand repeat")
	}
	hub.fastHandsActive.Store(0)

	// --- Scenario 3: ambient_ignore(0.88 / 0.84 / 0.90) after declarative "Done." ALL suppressed ---
	hub.utteranceGate.NoteAssistantReply("Done.")
	turnsBeforeAmb := len(hub.sessionCtx.Snapshot().Turns)
	_ = hub.routeViaSingleDecisionChokepoint(
		context.Background(),
		hc,
		sess,
		turnSeq+2,
		hub.stopEpoch.Load(),
		"Let's go.",
		true,
		"voice_live",
		time.Now(),
	)
	_ = hub.routeViaSingleDecisionChokepoint(
		context.Background(),
		hc,
		sess,
		turnSeq+3,
		hub.stopEpoch.Load(),
		"Non so dove ho messo le chiavi.",
		true,
		"voice_live",
		time.Now(),
	)
	_ = hub.routeViaSingleDecisionChokepoint(
		context.Background(),
		hc,
		sess,
		turnSeq+4,
		hub.stopEpoch.Load(),
		"Done, stuff like that.",
		true,
		"voice_live",
		time.Now(),
	)
	time.Sleep(50 * time.Millisecond)
	if len(hub.sessionCtx.Snapshot().Turns) != turnsBeforeAmb {
		t.Fatalf(
			"AMBIENT LEAK FAIL: ambient_ignore(0.88/0.84/0.90) launched a turn (turns %d -> %d)",
			turnsBeforeAmb,
			len(hub.sessionCtx.Snapshot().Turns),
		)
	}

	// --- Scenario 4: Unpunctuated comma stream extracts FIRST boundary (no timer starvation) ---
	chunk1, _, ok1 := extractReadyStreamChunk(
		"first draw the starter pack box on the left, then connect it to ADK, then add agent garden",
		0,
		40*time.Millisecond,
		60*time.Millisecond,
	)
	if !ok1 || !strings.HasSuffix(chunk1, "left,") {
		t.Fatalf("expected FIRST comma clause ending in 'left,', got ok=%v chunk=%q", ok1, chunk1)
	}

	// --- Scenario 5: Partial "Stop" -> "Stop the music" cancels stop debounce under DecisionHands ---
	var canceled atomic.Bool
	lease, stopTestCtx := hub.BeginTurn(
		turnSeq+5,
		"playing demo",
		context.Background(),
		time.Minute,
		true,
		nil,
	)
	defer lease.Release()
	go func() {
		<-stopTestCtx.Done()
		canceled.Store(true)
	}()
	hub.handlePartialVoiceTranscript(sess, turnSeq+5, "Stop")
	time.Sleep(15 * time.Millisecond)
	hub.handlePartialVoiceTranscript(sess, turnSeq+5, "Stop the music")
	time.Sleep(120 * time.Millisecond)
	if canceled.Load() {
		t.Fatal("regression: 'Stop the music' failed to cancel partial stop debounce under DecisionHands")
	}

	// --- Scenario 5b: Retracted provisional period MUST cancel decStreamTimer ---
	hub.resetSpeculativePartial(true)
	mu.Lock()
	callsBeforeRetract := len(chokepointSeen)
	mu.Unlock()
	hub.handlePartialVoiceTranscript(sess, turnSeq+6, "Delete the draft file.")
	time.Sleep(15 * time.Millisecond)
	hub.handlePartialVoiceTranscript(sess, turnSeq+6, "Delete the draft file names from")
	time.Sleep(120 * time.Millisecond)
	mu.Lock()
	callsAfterRetract := len(chokepointSeen)
	mu.Unlock()
	if callsAfterRetract != callsBeforeRetract {
		t.Fatalf(
			"regression: retracted provisional period still dispatched (%d -> %d)",
			callsBeforeRetract,
			callsAfterRetract,
		)
	}

	// --- Scenario 5c: NEVER split on hardcoded "and"
	// ("Search for flights to Rome and Paris"), and unpunctuated run-on grows cleanly (8 -> 16) ---
	if cBad, _, okBad := extractReadyStreamChunk(
		"Search for flights to Rome and Paris",
		0,
		40*time.Millisecond,
		60*time.Millisecond,
	); okBad {
		t.Fatalf("regression: chopped mid-object on 'and': %q", cBad)
	}
	runOn12 := strings.Repeat("word ", 12)
	cGrow8, _, okGrow8 := extractReadyStreamChunk(runOn12, 0, 40*time.Millisecond, 60*time.Millisecond)
	if !okGrow8 || len(strings.Fields(cGrow8)) != 8 {
		t.Fatalf(
			"regression: expected 8-word window on 12-word run-on, got ok=%v len=%d",
			okGrow8,
			len(strings.Fields(cGrow8)),
		)
	}
	runOn20 := strings.Repeat("word ", 20)
	cGrow16, _, okGrow16 := extractReadyStreamChunk(runOn20, len(cGrow8)+1, 40*time.Millisecond, 60*time.Millisecond)
	if !okGrow16 || len(strings.Fields(cGrow16)) != 16 {
		t.Fatalf(
			"regression: expected 16-word expanded window on 20-word run-on, got ok=%v len=%d",
			okGrow16,
			len(strings.Fields(cGrow16)),
		)
	}
	// --- Scenario 5e (wait_more deadlock regression): minChars skips past
	// a wait_more first sentence and bundles Sentence 1 + Sentence 2 instead of stalling! ---
	sWait := "I said Excalibur, not Excalibur."
	sBoth := sWait + " Open Excalidraw right now."
	cBundled, _, okBundled := extractReadyStreamChunk(sBoth, len(sWait)+1, 40*time.Millisecond, 60*time.Millisecond)
	if !okBundled || cBundled != sBoth {
		t.Fatalf("wait_more deadlock regression: expected bundled %q, got ok=%v chunk=%q", sBoth, okBundled, cBundled)
	}

	// --- Scenario 5d: 24x duplicate-dispatch storm regression ---
	// A skipped low-conf ambient sentence ("You're not able to do anything.")
	// followed by "Why are you not doing it?" streaming repeatedly MUST dispatch
	// "Why are you not doing it?" strictly ONCE, never 24x.
	t.Run("duplicate_dispatch_storm_skipped_ambient_sentence", func(t *testing.T) {
		var (
			stormMu        sync.Mutex
			whyDispatchCnt int
			ambientSkipCnt int
		)
		stormDecSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
			w.Header().Set("Content-Type", "application/json")
			switch {
			case strings.Contains(txt, "Why are you not doing it?"):
				stormMu.Lock()
				whyDispatchCnt++
				stormMu.Unlock()
				_ = json.NewEncoder(w).Encode(map[string]any{
					"answers": map[string]any{
						"chunk_status": map[string]any{
							"choice":        "act_now",
							"confidence":    0.91,
							"probabilities": map[string]float64{"act_now": 0.91},
						},
						"action_kind": map[string]any{
							"choice":        "escalate_helium",
							"confidence":    0.88,
							"probabilities": map[string]float64{"escalate_helium": 0.88},
						},
						"is_risky":             map[string]any{"noul": 0.02},
						"needs_deep_reasoning": map[string]any{"noul": 0.20},
					},
				})
			case strings.Contains(txt, "not able to do anything"):
				stormMu.Lock()
				ambientSkipCnt++
				stormMu.Unlock()
				_ = json.NewEncoder(w).Encode(map[string]any{
					"answers": map[string]any{
						"chunk_status": map[string]any{
							"choice":        "ambient_ignore",
							"confidence":    0.64,
							"probabilities": map[string]float64{"ambient_ignore": 0.64},
						},
						"action_kind": map[string]any{
							"choice":        "escalate_helium",
							"confidence":    0.60,
							"probabilities": map[string]float64{"escalate_helium": 0.60},
						},
						"is_risky":             map[string]any{"noul": 0.01},
						"needs_deep_reasoning": map[string]any{"noul": 0.10},
					},
				})
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{
					"answers": map[string]any{
						"chunk_status": map[string]any{
							"choice":        "wait_more",
							"confidence":    0.85,
							"probabilities": map[string]float64{"wait_more": 0.85},
						},
						"action_kind": map[string]any{
							"choice":        "escalate_helium",
							"confidence":    0.50,
							"probabilities": map[string]float64{"escalate_helium": 0.50},
						},
						"is_risky":             map[string]any{"noul": 0.01},
						"needs_deep_reasoning": map[string]any{"noul": 0.10},
					},
				})
			}
		}))
		defer stormDecSrv.Close()

		stormSt, err := store.Open(filepath.Join(t.TempDir(), "storm.db"))
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		defer func() { _ = stormSt.Close() }()

		stormDecCli := decisions.NewClient(decisions.Config{
			APIKey:   "test-key",
			Endpoint: stormDecSrv.URL,
		})
		stormHub, err := NewHub(HubConfig{
			Store:  stormSt,
			Safety: safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
		})
		if err != nil {
			t.Fatalf("NewHub: %v", err)
		}
		defer func() { _ = stormHub.Close() }()
		stormHub.decisionsClient = stormDecCli
		stormHub.partialCommitDelay = 15 * time.Millisecond
		stormHub.planner = live.NewPlanner(live.Config{
			GenAIClient:     gc,
			DecisionsClient: stormDecCli,
			Mailbox:         stormHub.mailbox,
			Executor:        stormHub.executor,
			Overlays:        stormHub.overlays,
			SessionContext:  stormHub.sessionCtx,
		})
		stormHC := &hostConn{hostID: "storm-host", platform: "darwin"}
		stormHub.mu.Lock()
		stormHub.host = stormHC
		stormHub.mu.Unlock()
		stormSess := stormHub.ensureTestLiveSession(context.Background())
		if stormSess == nil {
			t.Fatal("ensureTestLiveSession returned nil")
		}

		// Hold an active turn so mid-turn streaming partials exercise both
		// ambient suppression (conf=0.64) and live append on "Why are you not doing it?".
		stormLease, _ := stormHub.BeginTurn(
			1,
			"active demo task",
			context.Background(),
			time.Minute,
			true,
			nil,
		)
		defer stormLease.Release()

		tSeq := stormSess.AdvanceVoiceTurnForTest()
		// 1. Stream the skipped low-conf ambient sentence first.
		stormHub.handlePartialVoiceTranscript(stormSess, tSeq, "You're not able to do anything.")
		time.Sleep(50 * time.Millisecond)

		// 2. Now stream "Why are you not doing it?" repeatedly 24 times (including
		// minor ASR wording drift in the earlier skipped sentence and trailing words).
		partials := []string{
			"You're not able to do anything. Why are you not doing it?",
			"You are not able to do anything. Why are you not doing it?",
			"You're not able to do anything. Why are you not doing it? I",
			"You're not able to do anything. Why are you not doing it? I mean",
			"Uh you're not able to do anything. Why are you not doing it? I mean seriously",
		}
		for i := 0; i < 24; i++ {
			p := partials[i%len(partials)]
			stormHub.handlePartialVoiceTranscript(stormSess, tSeq, p)
			time.Sleep(12 * time.Millisecond)
		}
		// Finalize the turn too — already-dispatched sentence must be stripped cleanly.
		stormHub.routeVoiceTranscript(stormSess, tSeq, "You're not able to do anything. Why are you not doing it?")
		time.Sleep(40 * time.Millisecond)

		stormMu.Lock()
		gotWhy := whyDispatchCnt
		gotAmb := ambientSkipCnt
		stormMu.Unlock()
		if gotWhy != 1 {
			t.Fatalf(
				"24x duplicate-dispatch storm regression: expected 'Why are you not doing it?' dispatched strictly ONCE, got %d (ambient_seen=%d)",
				gotWhy,
				gotAmb,
			)
		}
	})

	// --- Scenario 5f (wait_more settle fallback): when Decisions returns
	// wait_more on a partial and Live VAD never emits final=true, the 1.2s settle
	// fallback MUST re-dispatch with isPartial=false and act instead of stalling! ---
	t.Run("wait_more_settle_fallback_never_stalls", func(t *testing.T) {
		var (
			wmMu        sync.Mutex
			seenPartial int
			seenFinal   int
		)
		wmDecSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
			trimmed := strings.TrimRight(txt, "\n")
			lastLine := trimmed
			if idx := strings.LastIndex(trimmed, "\n"); idx >= 0 {
				lastLine = trimmed[idx+1:]
			}
			st := "act_now"
			wmMu.Lock()
			if strings.HasPrefix(lastLine, "Chunk (LIVE PARTIAL):") {
				seenPartial++
				st = "wait_more"
			} else {
				seenFinal++
			}
			wmMu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"answers": map[string]any{
					"chunk_status": map[string]any{
						"choice":        st,
						"confidence":    0.80,
						"probabilities": map[string]float64{st: 0.80},
					},
					"action_kind": map[string]any{
						"choice":        "escalate_helium",
						"confidence":    0.80,
						"probabilities": map[string]float64{"escalate_helium": 0.80},
					},
					"is_risky": map[string]any{"noul": 0.02},
				},
			})
		}))
		defer wmDecSrv.Close()

		wmSt, err := store.Open(filepath.Join(t.TempDir(), "wm.db"))
		if err != nil {
			t.Fatalf("store.Open: %v", err)
		}
		defer func() { _ = wmSt.Close() }()
		wmHub, err := NewHub(HubConfig{Store: wmSt})
		if err != nil {
			t.Fatalf("NewHub: %v", err)
		}
		defer func() { _ = wmHub.Close() }()
		wmHub.decisionsClient = decisions.NewClient(decisions.Config{APIKey: "k", Endpoint: wmDecSrv.URL})
		wmHub.partialCommitDelay = 30 * time.Millisecond
		wmHub.mu.Lock()
		wmHub.host = &hostConn{hostID: "wm-host", platform: "macos"}
		wmHub.mu.Unlock()
		wmSess := wmHub.ensureTestLiveSession(context.Background())
		tSeq := wmSess.AdvanceVoiceTurnForTest()

		wmHub.handlePartialVoiceTranscript(wmSess, tSeq, "I said Excalidraw, not Excalibur.")
		deadline := time.Now().Add(1500 * time.Millisecond)
		for time.Now().Before(deadline) {
			wmMu.Lock()
			f := seenFinal
			wmMu.Unlock()
			if f > 0 {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		wmMu.Lock()
		gotP, gotF := seenPartial, seenFinal
		wmMu.Unlock()
		if gotP == 0 || gotF != 1 {
			t.Fatalf(
				"wait_more stall regression: expected partial wait_more then 1 settle promotion (isPartial=false), got partial=%d final=%d",
				gotP,
				gotF,
			)
		}
	})

	// --- Scenario 6: Chokepoint Memory preserves >=700 runes of storytelling context ---
	longCtx := "Active storytelling workflow: I want to tell the story of agent-starter-pack on Excalidraw. " + strings.Repeat(
		"click(box) -> ",
		35,
	) + "Done—drew flow."
	var capturedBody string
	probeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body json.RawMessage
		_ = json.NewDecoder(r.Body).Decode(&body)
		capturedBody = string(body)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"answers": map[string]any{
				"chunk_status": map[string]any{
					"choice":        "act_now",
					"confidence":    0.9,
					"probabilities": map[string]float64{"act_now": 0.9},
				},
				"action_kind": map[string]any{
					"choice":        "escalate_helium",
					"confidence":    0.9,
					"probabilities": map[string]float64{"escalate_helium": 0.9},
				},
				"is_risky": map[string]any{"noul": 0.01},
			},
		})
	}))
	defer probeSrv.Close()
	probeClient := decisions.NewClient(decisions.Config{APIKey: "k", Endpoint: probeSrv.URL})
	_ = clickdriver.EvaluateChunkChokepoint(context.Background(), probeClient, clickdriver.ChokepointRequest{
		Transcript:    ", it started to have agent garden support.",
		RecentContext: longCtx,
		FilterAmbient: true,
	})
	if !strings.Contains(capturedBody, "agent-starter-pack on Excalidraw") {
		t.Fatalf(
			"CONTEXT TRUNCATION FAIL: chokepoint dropped standing storytelling context from Memory:\n%s",
			capturedBody,
		)
	}
}
