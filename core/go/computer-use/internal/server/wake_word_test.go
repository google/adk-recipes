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
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/google/adk-recipes/core/go/computer-use/internal/decisions"
	"github.com/google/adk-recipes/core/go/computer-use/internal/fastpath"
	"github.com/google/adk-recipes/core/go/computer-use/internal/live"
	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/core/go/computer-use/internal/safety"
	"github.com/google/adk-recipes/core/go/computer-use/internal/store"
)

func TestMatchWakeWord(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		utterance string
		wakeWord  string
		wantMatch bool
		wantRem   string
	}{
		{
			name:      "default phrase with comma and command",
			utterance: "Hey ADK, open Chrome",
			wakeWord:  "Hey ADK",
			wantMatch: true,
			wantRem:   "open Chrome",
		},
		{
			name:      "dotted acronym wake only",
			utterance: "Hey, A.D.K.!",
			wakeWord:  "Hey ADK",
			wantMatch: true,
			wantRem:   "",
		},
		{
			name:      "spaced lowercase acronym with colon",
			utterance: "hey a d k: scroll down",
			wakeWord:  "Hey ADK",
			wantMatch: true,
			wantRem:   "scroll down",
		},
		{
			name:      "hyphenated acronym with dash",
			utterance: "HEY A-D-K - open Finder",
			wakeWord:  "Hey ADK",
			wantMatch: true,
			wantRem:   "open Finder",
		},
		{
			name:      "partially split acronym",
			utterance: "Hey A DK, click submit",
			wakeWord:  "Hey ADK",
			wantMatch: true,
			wantRem:   "click submit",
		},
		{
			name:      "lowercase dotted acronym with command",
			utterance: "hey a.d.k. open Chrome",
			wakeWord:  "Hey ADK",
			wantMatch: true,
			wantRem:   "open Chrome",
		},
		{
			name:      "no wake word",
			utterance: "open Chrome",
			wakeWord:  "Hey ADK",
			wantMatch: false,
			wantRem:   "open Chrome",
		},
		{
			name:      "partial prefix only",
			utterance: "Hey, open Chrome",
			wakeWord:  "Hey ADK",
			wantMatch: false,
			wantRem:   "Hey, open Chrome",
		},
		{
			name:      "mid-sentence wake phrase does not match",
			utterance: "I told him Hey ADK works great",
			wakeWord:  "Hey ADK",
			wantMatch: false,
			wantRem:   "I told him Hey ADK works great",
		},
		{
			name:      "possessive apostrophe does not falsely split acronym",
			utterance: "Hey ADK's settings",
			wakeWord:  "Hey ADK",
			wantMatch: false,
			wantRem:   "Hey ADK's settings",
		},
		{
			name:      "empty wakeWord defaults to Hey ADK",
			utterance: "Hey ADK...",
			wakeWord:  "",
			wantMatch: true,
			wantRem:   "",
		},
		{
			name:      "custom non-acronym wake phrase matches",
			utterance: "Hey Jarvis, open Terminal",
			wakeWord:  "Hey Jarvis",
			wantMatch: true,
			wantRem:   "open Terminal",
		},
		{
			name:      "custom non-acronym does not match spelled letters",
			utterance: "Hey J A R V I S, open Terminal",
			wakeWord:  "Hey Jarvis",
			wantMatch: false,
			wantRem:   "Hey J A R V I S, open Terminal",
		},
		{
			name:      "dotted acronym in wakeWord config matches solid token",
			utterance: "Hey ADK, scroll down",
			wakeWord:  "Hey A.D.K.",
			wantMatch: true,
			wantRem:   "scroll down",
		},
		{
			name:      "spaced acronym in wakeWord config matches dotted token",
			utterance: "Hey A.D.K., scroll down",
			wakeWord:  "Hey A D K",
			wantMatch: true,
			wantRem:   "scroll down",
		},
		{
			name:      "custom acronym wake phrase OK Computer",
			utterance: "O.K. Computer, open notes",
			wakeWord:  "OK Computer",
			wantMatch: true,
			wantRem:   "open notes",
		},
		{
			name:      "preserves path slash after colon",
			utterance: "Hey ADK: /tmp/demo",
			wakeWord:  "Hey ADK",
			wantMatch: true,
			wantRem:   "/tmp/demo",
		},
		{
			name:      "blank utterance",
			utterance: "   ",
			wakeWord:  "Hey ADK",
			wantMatch: false,
			wantRem:   "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotMatch, gotRem := MatchWakeWord(tc.utterance, tc.wakeWord)
			if gotMatch != tc.wantMatch || gotRem != tc.wantRem {
				t.Fatalf("MatchWakeWord(%q, %q) = (%v, %q), want (%v, %q)",
					tc.utterance, tc.wakeWord, gotMatch, gotRem, tc.wantMatch, tc.wantRem)
			}
		})
	}
}

type wakeTestRig struct {
	hub          *Hub
	store        *store.Store
	ts           *httptest.Server
	obsConn      *websocket.Conn
	hostConn     *websocket.Conn
	decCalls     atomic.Int32
	lastDecBody  sync.Mutex
	decBodies    []string
	actionKinds  []string
	actionsMu    sync.Mutex
	actionCh     chan string
	obsFrames    []map[string]any
	obsMu        sync.Mutex
	obsCh        chan map[string]any
	cancelReader context.CancelFunc
}

func newWakeTestRig(t *testing.T, clock func() time.Time) *wakeTestRig {
	t.Helper()

	rig := &wakeTestRig{
		actionCh: make(chan string, 16),
		obsCh:    make(chan map[string]any, 64),
	}

	st, err := store.Open(filepath.Join(t.TempDir(), "wake-test.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	rig.store = st

	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body := string(raw)
		rig.decCalls.Add(1)
		rig.lastDecBody.Lock()
		rig.decBodies = append(rig.decBodies, body)
		rig.lastDecBody.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(body, `"wait_more"`) {
			_, _ = w.Write([]byte(`{"answers":{` +
				`"chunk_status":{"choice":"wait_more","probabilities":{"wait_more":0.95}},` +
				`"action_kind":{"choice":"done","probabilities":{"done":0.95}},` +
				`"is_risky":{"probabilities":{"true":0.01}}` +
				`}}`))
			return
		}
		_, _ = w.Write([]byte(`{"answers":{` +
			`"chunk_status":{"choice":"act_now","probabilities":{"act_now":0.97}},` +
			`"action_kind":{"choice":"scroll_down","probabilities":{"scroll_down":0.97}},` +
			`"is_risky":{"probabilities":{"true":0.01}},` +
			`"needs_deep_reasoning":{"probabilities":{"true":0.01}}` +
			`}}`))
	}))
	t.Cleanup(decSrv.Close)

	decClient := decisions.NewClient(decisions.Config{
		APIKey:     "test-key",
		Endpoint:   decSrv.URL,
		Timeout:    time.Second,
		HTTPClient: decSrv.Client(),
	})
	router := fastpath.NewDecisionsRouter(fastpath.DecisionsRouterConfig{
		Client:  decClient,
		Timeout: time.Second,
	})
	eng := safety.NewEngine(safety.EngineConfig{ProbeEnabled: false})

	hub, err := NewHub(HubConfig{
		Store:                   st,
		Safety:                  eng,
		DecisionsRouter:         router,
		Clock:                   clock,
		LocalHostID:             "wake-host",
		LocalHostSecret:         "wake-secret",
		FastHandsOverride:       optStr("1"),
		STTShadowOverride:       optStr("0"),
		SpeculativeTurnOverride: optStr("0"),
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	rig.hub = hub
	_, _ = hub.mailbox.Update(1, 160, 100, makeValidJPEG(t))

	ts := httptest.NewServer(hub.Handler())
	rig.ts = ts

	ctx, cancel := context.WithCancel(context.Background())
	rig.cancelReader = cancel

	// Connect observer /ws.
	obsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws"
	obsConn, _, err := websocket.Dial(ctx, obsURL, nil)
	if err != nil {
		t.Fatalf("dial /ws: %v", err)
	}
	rig.obsConn = obsConn

	// Connect authenticated /host.
	hostURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/host"
	hc, _, err := websocket.Dial(ctx, hostURL, nil)
	if err != nil {
		t.Fatalf("dial /host: %v", err)
	}
	rig.hostConn = hc
	var chMsg struct {
		Type  string `json:"type"`
		Nonce string `json:"nonce"`
	}
	_, rawCh, err := hc.Read(ctx)
	if err != nil {
		t.Fatalf("read challenge: %v", err)
	}
	if err := json.Unmarshal(rawCh, &chMsg); err != nil || chMsg.Type != "challenge" {
		t.Fatalf("unexpected challenge: %s err=%v", string(rawCh), err)
	}
	sig := protocol.SignChallenge("wake-host", "wake-secret", chMsg.Nonce)
	authRaw, _ := json.Marshal(map[string]any{
		"type":      "auth",
		"host_id":   "wake-host",
		"signature": sig,
		"name":      "WakeTestMac",
		"platform":  "darwin",
	})
	if err := hc.Write(ctx, websocket.MessageText, authRaw); err != nil {
		t.Fatalf("write auth: %v", err)
	}
	_, rawOK, err := hc.Read(ctx)
	if err != nil {
		t.Fatalf("read auth_ok: %v", err)
	}
	if !strings.Contains(string(rawOK), `"auth_ok"`) {
		t.Fatalf("expected auth_ok, got %s", string(rawOK))
	}

	// Background host loop: auto-ack actions and record action kinds.
	go func() {
		for {
			mt, data, err := hc.Read(ctx)
			if err != nil {
				return
			}
			if mt != websocket.MessageText {
				continue
			}
			var msg map[string]any
			if json.Unmarshal(data, &msg) != nil {
				continue
			}
			if msg["type"] == "action" {
				id, _ := msg["id"].(string)
				kind, _ := msg["kind"].(string)
				if cmdMap, ok := msg["command"].(map[string]any); ok {
					if cid, ok := cmdMap["id"].(string); ok && cid != "" {
						id = cid
					}
					if ck, ok := cmdMap["kind"].(string); ok && ck != "" {
						kind = ck
					}
				}
				rig.actionsMu.Lock()
				rig.actionKinds = append(rig.actionKinds, kind)
				rig.actionsMu.Unlock()
				select {
				case rig.actionCh <- kind:
				default:
				}
				ack, _ := json.Marshal(map[string]any{
					"type":      "action_ack",
					"action_id": id,
					"id":        id,
					"ok":        true,
				})
				_ = hc.Write(ctx, websocket.MessageText, ack)
			}
		}
	}()

	// Background observer loop: collect all broadcast frames.
	go func() {
		for {
			mt, data, err := obsConn.Read(ctx)
			if err != nil {
				return
			}
			if mt != websocket.MessageText {
				continue
			}
			var frame map[string]any
			if json.Unmarshal(data, &frame) != nil {
				continue
			}
			rig.obsMu.Lock()
			rig.obsFrames = append(rig.obsFrames, frame)
			rig.obsMu.Unlock()
			select {
			case rig.obsCh <- frame:
			default:
			}
		}
	}()

	// Wait until observer receives initial ready frame.
	rig.waitObsFrame(t, 2*time.Second, func(f map[string]any) bool {
		return f["type"] == "ready"
	})

	t.Cleanup(func() {
		cancel()
		_ = obsConn.Close(websocket.StatusNormalClosure, "")
		_ = hc.Close(websocket.StatusNormalClosure, "")
		_ = hub.Close()
		ts.Close()
		_ = st.Close()
	})
	return rig
}

func (r *wakeTestRig) drainObs() {
	for {
		select {
		case <-r.obsCh:
		default:
			return
		}
	}
}

func (r *wakeTestRig) waitObsFrame(
	t *testing.T,
	timeout time.Duration,
	match func(map[string]any) bool,
) map[string]any {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case f := <-r.obsCh:
			if match(f) {
				return f
			}
		case <-deadline:
			t.Fatalf("timed out waiting for observer frame")
			return nil
		}
	}
}

func (r *wakeTestRig) waitAction(t *testing.T, timeout time.Duration) string {
	t.Helper()
	select {
	case kind := <-r.actionCh:
		return kind
	case <-time.After(timeout):
		t.Fatalf("timed out waiting for host action")
		return ""
	}
}

func (r *wakeTestRig) actionCount() int {
	r.actionsMu.Lock()
	defer r.actionsMu.Unlock()
	return len(r.actionKinds)
}

func (r *wakeTestRig) patchSettings(t *testing.T, patch map[string]any) {
	t.Helper()
	raw, _ := json.Marshal(patch)
	req, err := http.NewRequest(http.MethodPatch, r.ts.URL+"/api/settings", bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("PATCH /api/settings: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("PATCH /api/settings status %d: %s", resp.StatusCode, string(body))
	}
}

func (r *wakeTestRig) getStatus(t *testing.T) map[string]any {
	t.Helper()
	resp, err := http.Get(r.ts.URL + "/api/status")
	if err != nil {
		t.Fatalf("GET /api/status: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode /api/status: %v", err)
	}
	return out
}

func (r *wakeTestRig) sendHostMsg(t *testing.T, msg map[string]any) {
	t.Helper()
	raw, _ := json.Marshal(msg)
	if err := r.hostConn.Write(context.Background(), websocket.MessageText, raw); err != nil {
		t.Fatalf("sendHostMsg: %v", err)
	}
}

func TestWakeWordSmartModeDefaultAndPushToTalkBypass(t *testing.T) {
	t.Parallel()
	rig := newWakeTestRig(t, nil)

	// Default mode is "smart": not in wake-word mode, always awake.
	if rig.hub.isWakeWordMode() {
		t.Fatal("expected default mode not to be wake_word")
	}
	if !rig.hub.isWakeWindowActive() {
		t.Fatal("expected smart mode to report wake window active")
	}
	st := rig.getStatus(t)
	if st["wake_mode"] != "smart" || st["wake_word"] != protocol.DefaultWakeWord || st["wake_awake"] != true {
		t.Fatalf("unexpected smart /api/status wake fields: %+v", st)
	}

	// Voice command without wake word executes immediately in smart mode.
	rig.hub.SubmitVoiceFinalForTest(context.Background(), "scroll down")
	if kind := rig.waitAction(t, 2*time.Second); kind != string(protocol.ActionScroll) {
		t.Fatalf("expected scroll action in smart mode, got %q", kind)
	}

	// Push-to-Talk overrides wake_word mode so voice acts freely without wake phrase.
	rig.patchSettings(t, map[string]any{
		"voice_activation": "wake_word",
		"push_to_talk":     true,
	})
	if rig.hub.isWakeWordMode() {
		t.Fatal("expected push_to_talk=true to disable wake_word gating")
	}
	if !rig.hub.isWakeWindowActive() {
		t.Fatal("expected push_to_talk=true to keep wake window active")
	}
	rig.hub.SubmitVoiceFinalForTest(context.Background(), "scroll up")
	if kind := rig.waitAction(t, 2*time.Second); kind != string(protocol.ActionScroll) {
		t.Fatalf("expected scroll action with push_to_talk=true, got %q", kind)
	}
}

func TestWakeWordAsleepSuppressesZeroCallsThenWakesAndFollowUpsWork(t *testing.T) {
	t.Parallel()
	rig := newWakeTestRig(t, nil)
	rig.patchSettings(t, map[string]any{
		"voice_activation": "wake_word",
		"wake_word":        "Hey ADK",
	})

	// Starts asleep.
	if !rig.hub.isWakeWordMode() {
		t.Fatal("expected wake_word mode enabled")
	}
	if rig.hub.isWakeWindowActive() {
		t.Fatal("expected wake window asleep initially")
	}
	st := rig.getStatus(t)
	if st["wake_mode"] != "wake_word" || st["wake_word"] != "Hey ADK" || st["wake_awake"] != false {
		t.Fatalf("unexpected asleep /api/status: %+v", st)
	}

	// Utterance without wake word while asleep: 0 DecisionsRouter calls, 0 actions.
	rig.hub.SubmitVoiceFinalForTest(context.Background(), "open Chrome")
	amb := rig.waitObsFrame(t, 2*time.Second, func(f map[string]any) bool {
		return f["type"] == "ambient_ignored" && f["reason"] == "wake_word_required"
	})
	if amb["source"] != "voice_live" {
		t.Fatalf("expected source=voice_live, got %+v", amb)
	}
	if got := rig.decCalls.Load(); got != 0 {
		t.Fatalf("expected 0 DecisionsRouter calls while asleep, got %d", got)
	}
	if got := rig.actionCount(); got != 0 {
		t.Fatalf("expected 0 OS actions while asleep, got %d", got)
	}

	// Tier-0 command without wake word while asleep is also suppressed.
	rig.hub.SubmitVoiceFinalForTest(context.Background(), "scroll down")
	rig.waitObsFrame(t, 2*time.Second, func(f map[string]any) bool {
		return f["type"] == "ambient_ignored" && f["reason"] == "wake_word_required"
	})
	if got := rig.actionCount(); got != 0 {
		t.Fatalf("expected 0 OS actions for asleep Tier-0 command, got %d", got)
	}

	// Bare wake phrase with live-STT acronym formatting ("Hey, A.D.K.!") wakes cleanly.
	rig.hub.SubmitVoiceFinalForTest(context.Background(), "Hey, A.D.K.!")
	rig.waitObsFrame(t, 2*time.Second, func(f map[string]any) bool {
		return f["type"] == "state" && f["wake_awake"] == true
	})
	if !rig.hub.isWakeWindowActive() {
		t.Fatal("expected wake window active after bare wake word")
	}
	if got := rig.decCalls.Load(); got != 0 {
		t.Fatalf("expected 0 DecisionsRouter calls for bare wake word, got %d", got)
	}
	audits, err := rig.store.ListAudit(20, 0)
	if err != nil {
		t.Fatalf("ListAudit: %v", err)
	}
	foundWakeAudit := false
	for _, a := range audits {
		if a.Kind == "wake_word_activated" {
			foundWakeAudit = true
			break
		}
	}
	if !foundWakeAudit {
		t.Fatalf("expected wake_word_activated audit entry, got %+v", audits)
	}

	// Subsequent command WITHOUT repeating "Hey ADK" executes immediately!
	rig.hub.SubmitVoiceFinalForTest(context.Background(), "scroll down")
	if kind := rig.waitAction(t, 2*time.Second); kind != string(protocol.ActionScroll) {
		t.Fatalf("expected follow-up scroll action while awake, got %q", kind)
	}

	// Repeating bare wake word while awake refreshes window with 0 Decisions calls.
	beforeDec := rig.decCalls.Load()
	rig.hub.SubmitVoiceFinalForTest(context.Background(), "Hey ADK")
	if rig.decCalls.Load() != beforeDec {
		t.Fatalf("expected 0 new Decisions calls on bare wake word while awake")
	}
}

func TestWakeWordSingleUtteranceWakePlusCommandStripsPrefix(t *testing.T) {
	t.Parallel()
	rig := newWakeTestRig(t, nil)
	rig.patchSettings(t, map[string]any{
		"voice_activation": "wake_word",
		"wake_word":        "Hey ADK",
	})

	// Single utterance "Hey ADK, organize the roadmap table" wakes immediately
	// and sends stripped "organize the roadmap table" to DecisionsRouter (never including "Hey ADK").
	rig.drainObs()
	rig.hub.SubmitVoiceFinalForTest(context.Background(), "Hey ADK, organize the roadmap table")
	rig.waitObsFrame(t, 2*time.Second, func(f map[string]any) bool {
		return f["type"] == "state" && f["wake_awake"] == true
	})
	if kind := rig.waitAction(t, 2*time.Second); kind != string(protocol.ActionScroll) {
		t.Fatalf("expected Decisions quick action execution, got %q", kind)
	}
	if rig.decCalls.Load() < 1 {
		t.Fatal("expected DecisionsRouter to be invoked for wake+command")
	}
	rig.lastDecBody.Lock()
	body := ""
	if len(rig.decBodies) > 0 {
		body = rig.decBodies[0]
	}
	rig.lastDecBody.Unlock()
	if !strings.Contains(body, "organize the roadmap table") {
		t.Fatalf("expected stripped command in Decisions payload, got %s", body)
	}
	if strings.Contains(body, "Hey ADK") {
		t.Fatalf("expected wake phrase stripped from Decisions payload, got %s", body)
	}
}

func TestWakeWordWindowExpiryIdleTimerAndFinalizeRefresh(t *testing.T) {
	t.Parallel()
	rig := newWakeTestRig(t, nil)
	rig.patchSettings(t, map[string]any{
		"voice_activation": "wake_word",
		"wake_word":        "Hey ADK",
	})

	rig.hub.wakeMu.Lock()
	rig.hub.wakeWindowDuration = 90 * time.Millisecond
	rig.hub.wakeMu.Unlock()

	// Drain initial patchSettings state frame before observing wake transitions.
	rig.waitObsFrame(t, 2*time.Second, func(f map[string]any) bool {
		return f["type"] == "state" && f["wake_mode"] == "wake_word"
	})
	rig.drainObs()

	// Wake up -> HUD state wake_awake: true.
	rig.hub.activateWakeWindow()
	rig.waitObsFrame(t, 2*time.Second, func(f map[string]any) bool {
		return f["type"] == "state" && f["wake_awake"] == true
	})

	// Idle timer expires -> HUD state transitions automatically back to wake_awake: false.
	rig.waitObsFrame(t, 2*time.Second, func(f map[string]any) bool {
		return f["type"] == "state" && f["wake_awake"] == false
	})
	if rig.hub.isWakeWindowActive() {
		t.Fatal("expected wake window asleep after idle timer expired")
	}

	// While a TurnController turn is active, wake window stays awake even past initial
	// expiry, and finalizeFastHandsTurn refreshes the follow-up window AFTER task finishes.
	rig.drainObs()
	rig.hub.activateWakeWindow()
	lease, runCtx := rig.hub.BeginTurn(1, "long task", context.Background(), time.Second, false, nil)
	time.Sleep(130 * time.Millisecond)
	if !rig.hub.isWakeWindowActive() {
		t.Fatal("expected wake window to stay active while TurnController turn is running")
	}
	rig.drainObs()
	(&turnRun{hub: rig.hub, spec: turnSpec{Origin: originUserFastHands}, turnSeq: 1, clean: "long task", lease: lease, ctx: runCtx}).finish(
		live.TurnResult{
			CompletedNormally: true,
			MutatingSteps:     1,
		},
		nil,
	)
	if !rig.hub.isWakeWindowActive() {
		t.Fatal("expected finalizeFastHandsTurn to refresh wake window for post-task follow-ups")
	}
	// After fresh 90ms post-task window expires, it goes back to sleep cleanly.
	rig.waitObsFrame(t, 2*time.Second, func(f map[string]any) bool {
		return f["type"] == "state" && f["wake_awake"] == false
	})
	if rig.hub.isWakeWindowActive() {
		t.Fatal("expected wake window asleep after post-task window expired")
	}
}

func TestWakeWordResetTriggers(t *testing.T) {
	t.Parallel()
	rig := newWakeTestRig(t, nil)
	rig.patchSettings(t, map[string]any{
		"voice_activation": "wake_word",
		"wake_word":        "Hey ADK",
	})

	// 1. StopSession resets wake window.
	rig.hub.activateWakeWindow()
	if !rig.hub.isWakeWindowActive() {
		t.Fatal("expected awake before StopSession")
	}
	rig.waitObsFrame(t, 2*time.Second, func(f map[string]any) bool {
		return f["type"] == "state" && f["wake_awake"] == true
	})
	rig.hub.StopSession("test_stop_session")
	if rig.hub.isWakeWindowActive() {
		t.Fatal("expected StopSession to reset wake window")
	}
	rig.waitObsFrame(t, 2*time.Second, func(f map[string]any) bool {
		return f["type"] == "state" && f["wake_awake"] == false
	})

	// 2. StopAll resets wake window.
	rig.hub.activateWakeWindow()
	rig.waitObsFrame(t, 2*time.Second, func(f map[string]any) bool {
		return f["type"] == "state" && f["wake_awake"] == true
	})
	rig.hub.StopAll("test_stop_all")
	if rig.hub.isWakeWindowActive() {
		t.Fatal("expected StopAll to reset wake window")
	}
	rig.waitObsFrame(t, 2*time.Second, func(f map[string]any) bool {
		return f["type"] == "state" && f["wake_awake"] == false
	})
	rig.waitObsFrame(t, 2*time.Second, func(f map[string]any) bool {
		return f["type"] == "overlay"
	})

	// 3. emergency_stop resets wake window.
	rig.drainObs()
	rig.hub.activateWakeWindow()
	rig.waitObsFrame(t, 2*time.Second, func(f map[string]any) bool {
		return f["type"] == "state" && f["wake_awake"] == true
	})
	rig.drainObs()
	rig.sendHostMsg(t, map[string]any{"type": "emergency_stop"})
	rig.waitObsFrame(t, 2*time.Second, func(f map[string]any) bool {
		return f["type"] == "state" && f["wake_awake"] == false
	})
	rig.waitObsFrame(t, 2*time.Second, func(f map[string]any) bool {
		return f["type"] == "overlay"
	})
	if rig.hub.isWakeWindowActive() {
		t.Fatal("expected emergency_stop to reset wake window")
	}

	// 4. mic_toggle(muted=true) resets wake window and broadcasts wake_awake: false.
	rig.hub.ensureTestLiveSession(context.Background())
	rig.drainObs()
	rig.hub.activateWakeWindow()
	rig.waitObsFrame(t, 2*time.Second, func(f map[string]any) bool {
		return f["type"] == "state" && f["wake_awake"] == true
	})
	rig.drainObs()
	rig.sendHostMsg(t, map[string]any{"type": "mic_toggle", "muted": true})
	rig.waitObsFrame(t, 2*time.Second, func(f map[string]any) bool {
		return f["type"] == "state" && f["wake_awake"] == false
	})
	if rig.hub.isWakeWindowActive() {
		t.Fatal("expected mic_toggle(muted=true) to reset wake window")
	}

	// 5. Explicit voice stop command while awake resets wake window.
	rig.hub.activateWakeWindow()
	rig.hub.SubmitVoiceFinalForTest(context.Background(), "stop")
	rig.waitObsFrame(t, 2*time.Second, func(f map[string]any) bool {
		return f["type"] == "fastpath" && f["kind"] == string(fastpath.KindStop)
	})
	if rig.hub.isWakeWindowActive() {
		t.Fatal("expected explicit voice stop command to reset wake window")
	}

	// 6. Switching VoiceActivation mode resets wake window.
	rig.hub.activateWakeWindow()
	if !rig.hub.isWakeWindowActive() {
		t.Fatal("expected awake before mode switch")
	}
	rig.patchSettings(t, map[string]any{"voice_activation": "smart"})
	rig.patchSettings(t, map[string]any{"voice_activation": "wake_word"})
	if rig.hub.isWakeWindowActive() {
		t.Fatal("expected switching voice_activation mode to start asleep")
	}
}

func TestWakeWordSpeculativePartialAndLocalSTTGating(t *testing.T) {
	t.Parallel()
	rig := newWakeTestRig(t, nil)
	rig.hub.partialCommitDelay = 15 * time.Millisecond
	rig.patchSettings(t, map[string]any{
		"voice_activation": "wake_word",
		"wake_word":        "Hey ADK",
	})

	// 1. Partial without wake word while asleep must NEVER call DecisionsRouter.
	rig.hub.SubmitVoicePartialForTest(context.Background(), "organize the quarterly budget table.")
	time.Sleep(60 * time.Millisecond)
	if got := rig.decCalls.Load(); got != 0 {
		t.Fatalf("expected 0 Decisions calls for asleep partial without wake word, got %d", got)
	}

	// 2. Partial WITH wake word + command while asleep strips wake prefix and pre-routes command.
	rig.hub.SubmitVoicePartialForTest(context.Background(), "Hey ADK, organize the quarterly budget table.")
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && rig.decCalls.Load() == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	if rig.decCalls.Load() == 0 {
		t.Fatal("expected Decisions pre-route for asleep partial with wake word + command")
	}
	rig.lastDecBody.Lock()
	body := rig.decBodies[len(rig.decBodies)-1]
	rig.lastDecBody.Unlock()
	if strings.Contains(body, "Hey ADK") || !strings.Contains(body, "organize the quarterly budget table") {
		t.Fatalf("expected partial Decisions body to strip wake prefix, got %s", body)
	}

	// Reset speculative state and wake window.
	rig.hub.resetSpeculativePartial(true)
	rig.hub.resetWakeWindow()

	// 3. On-device speculative_voice_text (SFSpeech Tier-0) requires wake word while asleep.
	beforeActions := rig.actionCount()
	rig.sendHostMsg(t, map[string]any{"type": "speculative_voice_text", "text": "scroll down"})
	time.Sleep(50 * time.Millisecond)
	if rig.actionCount() != beforeActions {
		t.Fatalf("expected asleep speculative_voice_text without wake word to execute 0 actions")
	}

	// 4. On-device speculative_voice_text WITH wake word executes Tier-0 and activates wake window!
	rig.sendHostMsg(t, map[string]any{"type": "speculative_voice_text", "text": "Hey ADK, scroll down"})
	if kind := rig.waitAction(t, 2*time.Second); kind != string(protocol.ActionScroll) {
		t.Fatalf("expected scroll action for wake+speculative Tier-0, got %q", kind)
	}
	if !rig.hub.isWakeWindowActive() {
		t.Fatal("expected wake+speculative Tier-0 to activate wake window")
	}

	// 5. While awake, on-device speculative_voice_text works freely without repeating wake word.
	rig.sendHostMsg(t, map[string]any{"type": "speculative_voice_text", "text": "scroll up"})
	if kind := rig.waitAction(t, 2*time.Second); kind != string(protocol.ActionScroll) {
		t.Fatalf("expected scroll up while awake without wake word, got %q", kind)
	}
}

func TestWakeWordRouteUserTextAndTypedInputAlwaysActsAndRefreshes(t *testing.T) {
	t.Parallel()
	rig := newWakeTestRig(t, nil)
	rig.patchSettings(t, map[string]any{
		"voice_activation": "wake_word",
		"wake_word":        "Hey Jarvis",
	})

	rig.hub.mu.RLock()
	hc := rig.hub.host
	rig.hub.mu.RUnlock()

	// Voice routeUserTextWithDecisions while asleep without wake word -> suppressed, 0 Decisions calls.
	rig.hub.routeUserTextWithDecisions(context.Background(), hc, "open Chrome", true, "voice_stt", time.Now())
	rig.waitObsFrame(t, 2*time.Second, func(f map[string]any) bool {
		return f["type"] == "ambient_ignored" && f["reason"] == "wake_word_required"
	})
	if got := rig.decCalls.Load(); got != 0 {
		t.Fatalf("expected 0 Decisions calls for asleep voice routeUserTextWithDecisions, got %d", got)
	}

	// Voice routeUserTextWithDecisions while asleep WITH custom wake word -> wakes and acts.
	rig.hub.routeUserTextWithDecisions(
		context.Background(),
		hc,
		"Hey Jarvis, open Chrome",
		true,
		"voice_stt",
		time.Now(),
	)
	if kind := rig.waitAction(t, 2*time.Second); kind != string(protocol.ActionScroll) {
		t.Fatalf("expected Decisions action after custom wake word, got %q", kind)
	}
	if !rig.hub.isWakeWindowActive() {
		t.Fatal("expected wake window active after custom wake word")
	}

	// Put back to sleep, then send typed user_text (filterAmbient=false):
	// must ALWAYS act AND wake/refresh the conversation window.
	rig.hub.resetWakeWindow()
	if rig.hub.isWakeWindowActive() {
		t.Fatal("expected asleep before typed user_text")
	}
	rig.sendHostMsg(t, map[string]any{
		"type":   "user_text",
		"text":   "scroll down",
		"source": "typed",
	})
	if kind := rig.waitAction(t, 2*time.Second); kind != string(protocol.ActionScroll) {
		t.Fatalf("expected typed user_text to act even while asleep, got %q", kind)
	}
	if !rig.hub.isWakeWindowActive() {
		t.Fatal("expected typed user_text to activate/refresh wake window")
	}
}

func TestWakeWordConcurrentRaceSafety(t *testing.T) {
	t.Parallel()
	rig := newWakeTestRig(t, nil)
	rig.patchSettings(t, map[string]any{
		"voice_activation": "wake_word",
		"wake_word":        "Hey ADK",
	})
	rig.hub.wakeMu.Lock()
	rig.hub.wakeWindowDuration = 25 * time.Millisecond
	rig.hub.wakeMu.Unlock()

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				switch (id + j) % 5 {
				case 0:
					rig.hub.activateWakeWindow()
				case 1:
					rig.hub.refreshWakeWindowIfActive()
				case 2:
					rig.hub.resetWakeWindow()
				case 3:
					_ = rig.hub.isWakeWindowActive()
					_, _, _ = rig.hub.wakeHUDState()
				case 4:
					_, _, _ = rig.hub.gateWakeWordVoice("Hey ADK, open Chrome", nil, 0, "voice_live")
				}
			}
		}(i)
	}
	wg.Wait()
}
