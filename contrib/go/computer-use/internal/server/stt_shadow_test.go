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
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"google.golang.org/genai"

	"github.com/google/adk-recipes/contrib/go/computer-use/internal/decisions"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/live"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/safety"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/store"
)

func makeTonePCM16k(dur time.Duration, amp int16) []byte {
	nSamples := int(float64(sttShadowSampleRate) * dur.Seconds())
	buf := make([]byte, nSamples*2)
	for i := 0; i < nSamples; i++ {
		v := amp
		if i%2 == 1 {
			v = -amp
		}
		binary.LittleEndian.PutUint16(buf[i*2:], uint16(v))
	}
	return buf
}

func TestPCMRingBufferAndSilenceGapUtteranceClipping(t *testing.T) {
	t.Parallel()
	ring := newPCMRingBuffer(sttShadowRingMaxBytes)
	now := time.Date(2026, 12, 17, 21, 0, 0, 0, time.UTC)

	// Earlier utterance (2s loud), followed by 2.2s silence, followed by a 0.6s trailing sound burst.
	ring.Append(makeTonePCM16k(2*time.Second, 1800), now)
	ring.Append(makeTonePCM16k(2200*time.Millisecond, 10), now.Add(2200*time.Millisecond))
	ring.Append(makeTonePCM16k(600*time.Millisecond, 1200), now.Add(2800*time.Millisecond))

	wavBytes, pcmBytes := ring.SnapshotWAV(sttShadowClipMaxSec, now.Add(2900*time.Millisecond))
	if len(wavBytes) != 44+pcmBytes {
		t.Fatalf("expected valid WAV header + PCM (%d), got %d", 44+pcmBytes, len(wavBytes))
	}
	if string(wavBytes[0:4]) != "RIFF" || string(wavBytes[8:12]) != "WAVE" {
		t.Fatalf("invalid WAV header: %q / %q", string(wavBytes[0:4]), string(wavBytes[8:12]))
	}
	// Should clip ONLY the trailing burst + 300ms pre-roll (~0.9s = 28.8KB), NOT the earlier 2s utterance (~153KB).
	if pcmBytes > sttShadowBytesPerSec*2 {
		t.Fatalf(
			"expected silence-gap trimmer to drop prior utterance, got %d bytes (%.2fs)",
			pcmBytes,
			float64(pcmBytes)/float64(sttShadowBytesPerSec),
		)
	}
	if pcmBytes < sttShadowMinAudioB {
		t.Fatalf("expected trimmed clip >= min audio (%d), got %d", sttShadowMinAudioB, pcmBytes)
	}
}

func TestExtractDynamicScreenVocabulary(t *testing.T) {
	t.Parallel()
	vocab := extractDynamicScreenVocabulary(live.SessionContextSnapshot{
		ActiveApp:         "Google Chrome",
		URLHost:           "code.example.org",
		ActiveWindow:      "AcmeTool / Issues — New Issue",
		AXControlsSummary: "[1] button: Create Issue; [2] textbox: Title; [3] link: Pull Requests",
	})
	joined := strings.ToLower(strings.Join(vocab, " "))
	for _, want := range []string{"chrome", "example", "acmetool", "issues", "create", "title"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("expected dynamic screen vocab to contain %q, got %v", want, vocab)
		}
	}
}

func TestClassifySTTShadowTranscript(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name        string
		liveText    string
		transcribed string
		wantVerdict string
	}{
		{
			name:        "phantom_single_letter_noise_cancels_hallucinated_word",
			liveText:    "AcmoTool",
			transcribed: "A.",
			wantVerdict: "NOISE",
		},
		{
			name:        "empty_audio_cancels_hallucinated_turn",
			liveText:    "AcmoTool",
			transcribed: "",
			wantVerdict: "NOISE",
		},
		{
			name:        "smart_mode_stutter_cleanup_stays_match",
			liveText:    "I would like to open a new issue on uh AcmeTool, the AcmeTool repo.",
			transcribed: "I would like to open a new issue on the AcmeTool repo.",
			wantVerdict: "MATCH",
		},
		{
			name:        "misheard_proper_noun_triggers_correct",
			liveText:    "I would like to open a new issue on AcmoTool, the AcmoTool repo.",
			transcribed: "I would like to open a new issue on the AcmeTool repo.",
			wantVerdict: "CORRECT",
		},
		{
			name:        "chopped_tail_upgraded_to_full_sentence",
			liveText:    "And I would like to explore",
			transcribed: "And I would like to explore WidgetDocs.",
			wantVerdict: "CORRECT",
		},
		{
			name:        "ring_buffer_truncation_guard_prevents_shortening_long_command",
			liveText:    "Open the browser and navigate to the project documentation portal now",
			transcribed: "portal now",
			wantVerdict: "MATCH",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := classifySTTShadowTranscript(tc.liveText, tc.transcribed)
			if got.Verdict != tc.wantVerdict {
				t.Fatalf(
					"classifySTTShadowTranscript(%q, %q) = %+v, want verdict %q",
					tc.liveText,
					tc.transcribed,
					got,
					tc.wantVerdict,
				)
			}
		})
	}
}

func TestLaunchConcurrentSTTShadowNoiseAndCorrectFlow(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	now := time.Date(2026, 12, 17, 21, 10, 0, 0, time.UTC)
	hub, err := NewHub(HubConfig{
		Store:  st,
		Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
		Clock:  func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })
	hub.appendSTTShadowPCM(makeTonePCM16k(1200*time.Millisecond, 1500))
	hub.sessionCtx.UpdateWorkspace("Google Chrome", "com.google.Chrome", "code.example.org", false)
	hub.sessionCtx.UpdateWindowTitle("AcmeTool Issues")

	ts := httptest.NewServer(hub.Handler())
	t.Cleanup(ts.Close)

	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws"
	wsConn, _, err := websocket.Dial(context.Background(), wsURL, nil)
	if err != nil {
		t.Fatalf("observer websocket.Dial: %v", err)
	}
	t.Cleanup(func() { _ = wsConn.CloseNow() })

	var (
		broadcastMu sync.Mutex
		broadcasts  []map[string]any
	)
	go func() {
		for {
			_, raw, err := wsConn.Read(context.Background())
			if err != nil {
				return
			}
			var m map[string]any
			if json.Unmarshal(raw, &m) == nil {
				broadcastMu.Lock()
				broadcasts = append(broadcasts, m)
				broadcastMu.Unlock()
			}
		}
	}()

	// 1. NOISE verdict broadcasts ambient_ignored (source=stt_shadow, model=gemini-transcribe-1).
	var sawVocab atomic.Int32
	hub.sttShadowMu.Lock()
	hub.sttShadowVerifyFn = func(_ context.Context, wavBytes []byte, liveTranscript string, customVocab []string) (sttShadowVerdict, error) {
		if len(wavBytes) <= 44 {
			t.Errorf("expected non-empty WAV clip")
		}
		sawVocab.Store(int32(len(customVocab)))
		return classifySTTShadowTranscript(liveTranscript, "A."), nil
	}
	hub.sttShadowMu.Unlock()

	hub.launchConcurrentSTTShadow(1, "AcmoTool", false, false, false)

	waitForType := func(wantType string) map[string]any {
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			broadcastMu.Lock()
			for _, m := range broadcasts {
				if m["type"] == wantType {
					broadcastMu.Unlock()
					return m
				}
			}
			broadcastMu.Unlock()
			time.Sleep(10 * time.Millisecond)
		}
		return nil
	}

	evNoise := waitForType("ambient_ignored")
	if evNoise == nil {
		t.Fatal("expected ambient_ignored broadcast from stt_shadow NOISE verdict")
	}
	if evNoise["source"] != "stt_shadow" {
		t.Fatalf("expected source=stt_shadow, got %+v", evNoise)
	}
	if sawVocab.Load() == 0 {
		t.Fatal("expected dynamic screen customVocabulary to be passed to stt_shadow")
	}

	// 2. CORRECT verdict broadcasts stt_corrected with original & corrected transcript.
	hub.sttShadowMu.Lock()
	hub.sttShadowVerifyFn = func(_ context.Context, _ []byte, liveTranscript string, _ []string) (sttShadowVerdict, error) {
		return classifySTTShadowTranscript(
			liveTranscript,
			"I would like to open a new issue on the AcmeTool repo.",
		), nil
	}
	hub.sttShadowMu.Unlock()

	hub.launchConcurrentSTTShadow(
		2,
		"I would like to open a new issue on AcmoTool, the AcmoTool repo.",
		false,
		false,
		false,
	)
	evCorr := waitForType("stt_corrected")
	if evCorr == nil {
		t.Fatal("expected stt_corrected broadcast from stt_shadow CORRECT verdict")
	}
	if got, _ := evCorr["text"].(string); !strings.Contains(got, "AcmeTool") {
		t.Fatalf("expected corrected text to contain AcmeTool, got %+v", evCorr)
	}
	if gotModel, _ := evCorr["model"].(string); gotModel != live.DefaultSTTModel {
		t.Fatalf("expected model=%q, got %q", live.DefaultSTTModel, gotModel)
	}

	// 3. Stale generation guard: advancing sttShadowGen suppresses an in-flight older shadow verdict.
	release := make(chan struct{})
	hub.sttShadowMu.Lock()
	hub.sttShadowVerifyFn = func(_ context.Context, _ []byte, liveTranscript string, _ []string) (sttShadowVerdict, error) {
		<-release
		return sttShadowVerdict{Verdict: "CORRECT", Text: "Should never apply"}, nil
	}
	hub.sttShadowMu.Unlock()

	hub.launchConcurrentSTTShadow(3, "Old voice turn", false, false, false)
	// Simulate a newer typed turn advancing sttShadowGen before the shadow responds.
	time.Sleep(15 * time.Millisecond)
	hub.sttShadowGen.Add(1)
	close(release)
	time.Sleep(40 * time.Millisecond)

	broadcastMu.Lock()
	for _, m := range broadcasts {
		if m["type"] == "stt_corrected" && m["text"] == "Should never apply" {
			broadcastMu.Unlock()
			t.Fatal("expected stale stt_shadow verdict after generation advance to be ignored")
		}
	}
	broadcastMu.Unlock()
}

func TestTranscribeWithGeminiTranscribe1HTTPContract(t *testing.T) {
	t.Parallel()
	// Verify default model is gemini-transcribe-1 and Vertex AI multi-region "us"
	// payload sends generationConfig.audioTranscriptionConfig with SMART mode,
	// en-US, and customVocabulary via the GenAI SDK.
	if live.DefaultSTTModel != "gemini-transcribe-1" {
		t.Fatalf("expected DefaultSTTModel=gemini-transcribe-1, got %q", live.DefaultSTTModel)
	}
	var gotPath string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"Open a new issue on AcmeTool."}]}}]}`))
	}))
	defer srv.Close()

	clientCfg := &genai.ClientConfig{
		Backend:     genai.BackendVertexAI,
		Project:     "test-proj",
		Location:    "us",
		HTTPClient:  srv.Client(),
		HTTPOptions: genai.HTTPOptions{BaseURL: srv.URL},
	}

	txt, err := transcribeWithGeminiTranscribe1(
		context.Background(),
		clientCfg,
		"",
		wrapPCM16kWAV(makeTonePCM16k(400*time.Millisecond, 500)),
		[]string{"AcmeTool", "Issues"},
	)
	if err != nil {
		t.Fatalf("transcribeWithGeminiTranscribe1: %v", err)
	}
	if !strings.Contains(
		gotPath,
		"/projects/test-proj/locations/us/publishers/google/models/gemini-transcribe-1:generateContent",
	) {
		t.Fatalf("unexpected Vertex transcribe path: %s", gotPath)
	}
	if txt != "Open a new issue on AcmeTool." {
		t.Fatalf("got transcript %q, want %q", txt, "Open a new issue on AcmeTool.")
	}
	genCfg, _ := gotBody["generationConfig"].(map[string]any)
	atc, _ := genCfg["audioTranscriptionConfig"].(map[string]any)
	if atc["mode"] != "SMART" {
		t.Fatalf("expected audioTranscriptionConfig.mode=SMART, got %+v", atc)
	}
	langs, _ := atc["languageCodes"].([]any)
	if len(langs) != 2 || langs[0] != "en-US" || langs[1] != "en-GB" {
		t.Fatalf("expected languageCodes=[en-US en-GB], got %+v", langs)
	}
	vocab, _ := atc["customVocabulary"].([]any)
	if len(vocab) != 2 || vocab[0] != "AcmeTool" {
		t.Fatalf("expected customVocabulary=[AcmeTool Issues], got %+v", vocab)
	}
}

func TestPCMRingBufferTrims0800msSilenceGapAndSuffixMatch(t *testing.T) {
	t.Parallel()
	ring := newPCMRingBuffer(sttShadowRingMaxBytes)
	now := time.Date(2026, 12, 17, 21, 20, 0, 0, time.UTC)

	// Earlier command (2.0s speech), 0.8s silence gap (<1.4s old threshold, >=0.45s new threshold),
	// followed by a new 0.6s command.
	ring.Append(makeTonePCM16k(2*time.Second, 1800), now)
	ring.Append(makeTonePCM16k(800*time.Millisecond, 10), now.Add(2800*time.Millisecond))
	ring.Append(makeTonePCM16k(600*time.Millisecond, 1500), now.Add(3400*time.Millisecond))

	_, pcmBytes := ring.SnapshotWAV(sttShadowClipMaxSec, now.Add(3500*time.Millisecond))
	// Expect ~0.6s + 0.2s pre-roll (~0.8s = ~25.6KB), strictly < 1.5s (48KB) so the 2s earlier command is excluded.
	if pcmBytes >= (sttShadowBytesPerSec*3)/2 {
		t.Fatalf(
			"expected 0.8s silence gap to clip prior 2s utterance, got %d bytes (%.2fs)",
			pcmBytes,
			float64(pcmBytes)/float64(sttShadowBytesPerSec),
		)
	}
	if pcmBytes < sttShadowMinAudioB {
		t.Fatalf("expected trimmed clip >= min audio (%d), got %d", sttShadowMinAudioB, pcmBytes)
	}

	// Suffix MATCH guard: if shadow still includes prior utterance followed by live utterance, return MATCH.
	for _, tc := range []struct {
		live  string
		trans string
	}{
		{"scroll down", "Open Chrome. Scroll down."},
		{"open the settings", "Close that tab, open settings."},
		{"click submit", "Fill out the title, click submit."},
	} {
		v := classifySTTShadowTranscript(tc.live, tc.trans)
		if v.Verdict != "MATCH" {
			t.Fatalf("classifySTTShadowTranscript(%q, %q) = %+v, want MATCH", tc.live, tc.trans, v)
		}
	}
}

func TestSTTShadowInvalidatedByStopAndYieldAndNoAutoResume(t *testing.T) {
	t.Parallel()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	now := time.Date(2026, 12, 17, 21, 30, 0, 0, time.UTC)
	hub, err := NewHub(HubConfig{
		Store:  st,
		Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
		Clock:  func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })
	hub.appendSTTShadowPCM(makeTonePCM16k(1200*time.Millisecond, 1500))

	ts := httptest.NewServer(hub.Handler())
	t.Cleanup(ts.Close)

	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws"
	wsConn, _, err := websocket.Dial(context.Background(), wsURL, nil)
	if err != nil {
		t.Fatalf("observer websocket.Dial: %v", err)
	}
	t.Cleanup(func() { _ = wsConn.CloseNow() })

	var (
		broadcastMu sync.Mutex
		broadcasts  []map[string]any
	)
	go func() {
		for {
			_, raw, err := wsConn.Read(context.Background())
			if err != nil {
				return
			}
			var m map[string]any
			if json.Unmarshal(raw, &m) == nil {
				broadcastMu.Lock()
				broadcasts = append(broadcasts, m)
				broadcastMu.Unlock()
			}
		}
	}()

	runInvalidationCase := func(name string, invalidate func()) {
		t.Run(name, func(t *testing.T) {
			started := make(chan struct{}, 1)
			release := make(chan struct{})
			hub.sttShadowMu.Lock()
			hub.sttShadowVerifyFn = func(_ context.Context, _ []byte, _ string, _ []string) (sttShadowVerdict, error) {
				started <- struct{}{}
				<-release
				return sttShadowVerdict{Verdict: "CORRECT", Text: "stale-" + name}, nil
			}
			hub.sttShadowMu.Unlock()

			hub.launchConcurrentSTTShadow(10, "original command", false, false, false)
			select {
			case <-started:
			case <-time.After(time.Second):
				t.Fatal("timed out waiting for shadow verifyFn")
			}
			invalidate()
			close(release)
			time.Sleep(50 * time.Millisecond)

			broadcastMu.Lock()
			defer broadcastMu.Unlock()
			for _, m := range broadcasts {
				if m["type"] == "stt_corrected" && m["text"] == "stale-"+name {
					t.Fatalf("%s: expected invalidated shadow verdict to be ignored, got broadcast %+v", name, m)
				}
			}
		})
	}

	runInvalidationCase("StopSession", func() { hub.StopSession("test_stop") })
	runInvalidationCase("StopAll", func() { hub.StopAll("test_stop_all") })
	runInvalidationCase("handleUserYield", func() { hub.handleUserYield("user_moved_mouse") })

	// After handleUserYield, hostSafetyState must remain "yielded" and shadow CORRECT must never auto-resume it.
	hub.mu.RLock()
	state := hub.hostSafetyState
	hub.mu.RUnlock()
	if state != "yielded" {
		t.Fatalf("expected hostSafetyState=yielded after handleUserYield, got %q", state)
	}
	hub.startTurn(context.Background(), turnSpec{Origin: originShadowRelaunch, TurnSeq: 11, Text: "corrected text"})
	hub.mu.RLock()
	stateAfter := hub.hostSafetyState
	hub.mu.RUnlock()
	if hub.planner != nil {
		hub.planner.Cancel()
	}
	if stateAfter != "yielded" {
		t.Fatalf("expected shadow relaunch NOT to auto-resume yielded host, got state=%q", stateAfter)
	}
}

func TestRouteVoiceTranscriptIgnoresStaleSession(t *testing.T) {
	t.Parallel()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	hub, err := NewHub(HubConfig{
		Store:  st,
		Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() {
		hub.mu.Lock()
		hub.host = nil
		hub.mu.Unlock()
		_ = hub.Close()
	})

	oldSess := hub.ensureTestLiveSession(context.Background())
	if oldSess == nil {
		t.Fatal("ensureTestLiveSession returned nil")
	}
	oldSeq := oldSess.AdvanceVoiceTurnForTest()

	// Replace active session (simulating StopSession + restart) before old goroutine commits.
	hub.StopSession("restart")
	newSess := hub.ensureTestLiveSession(context.Background())
	if newSess == nil || newSess == oldSess {
		t.Fatal("expected distinct new session after StopSession")
	}

	hub.mu.Lock()
	hub.host = &hostConn{hostID: "h1", platform: "darwin"}
	hub.mu.Unlock()

	beforeGen := hub.fastHandsTurnGen.Load()
	hub.routeVoiceTranscript(oldSess, oldSeq, "Open the settings window")

	if hub.fastHandsTurnGen.Load() != beforeGen {
		t.Fatalf("expected stale session routeVoiceTranscript NOT to launch a Planner turn")
	}
	if got := hub.lastCommittedReplaceTurnSeq.Load(); got != 0 {
		t.Fatalf("expected stale session NOT to poison lastCommittedReplaceTurnSeq, got %d", got)
	}
}

func TestSTTShadowHardeningRepros(t *testing.T) {
	t.Parallel()

	// 1. Trailing suffix truncation from mid-sentence pause must NEVER truncate the user's goal.
	vTrunc := classifySTTShadowTranscriptWithVocab(
		", yeah, find out when I need to pay and what I need to pay.",
		"And what I need to pay?",
		nil,
	)
	if vTrunc.Verdict != "MATCH" {
		t.Fatalf("expected trailing-suffix truncation to return MATCH, got %+v", vTrunc)
	}

	// 2. Trivial determiner/preposition edits must NEVER cancel an in-flight turn.
	for _, tc := range [][2]string{
		{"Yeah, if you click on the link", "Yeah, if you click on that link."},
		{"go back in email just to understand better what why and where we need to go.", "Go back in the email just to understand better why and where we need to go."},
	} {
		v := classifySTTShadowTranscriptWithVocab(tc[0], tc[1], nil)
		if v.Verdict != "MATCH" {
			t.Fatalf("expected minor wording diff %q -> %q to return MATCH, got %+v", tc[0], tc[1], v)
		}
	}

	// 3. Never replace a screen-grounded vocabulary token with a non-vocab phonetic edit.
	vBrand := classifySTTShadowTranscriptWithVocab(
		"Let's use AcmePay.",
		"Let's use AcmePlay.",
		[]string{"AcmePay", "Checkout"},
	)
	if vBrand.Verdict != "MATCH" {
		t.Fatalf("expected screen-grounded token AcmePay not to be overwritten by AcmePlay, got %+v", vBrand)
	}

	// 4. Multi-word directed command must NOT be canceled as NOISE on empty shadow response,
	// whereas a short 1-2 word phantom hallucination ("Oh, yeah.") STILL cancels as NOISE.
	vMulti := classifySTTShadowTranscriptWithVocab("Let's find which one we can use.", "", nil)
	if vMulti.Verdict != "MATCH" {
		t.Fatalf("expected 7-word command with empty shadow to return MATCH (not NOISE), got %+v", vMulti)
	}
	vShort := classifySTTShadowTranscriptWithVocab("Oh, yeah.", "", nil)
	if vShort.Verdict != "NOISE" {
		t.Fatalf("expected short 2-word phantom with empty shadow to return NOISE, got %+v", vShort)
	}

	// 5. A 550ms mid-sentence breath pause must NOT clip the first half of the utterance.
	loud := make([]byte, sttShadowRMSWindowBytes)
	for i := 0; i < len(loud); i += 2 {
		loud[i] = 0x00
		loud[i+1] = 0x10 // sample = 4096 >> RMS floor
	}
	quiet := make([]byte, sttShadowRMSWindowBytes)
	var pcm []byte
	for i := 0; i < 12; i++ { // 600ms first clause
		pcm = append(pcm, loud...)
	}
	for i := 0; i < 11; i++ { // 550ms natural breath pause
		pcm = append(pcm, quiet...)
	}
	for i := 0; i < 12; i++ { // 600ms second clause
		pcm = append(pcm, loud...)
	}
	trimmed := trimLeadingPriorUtterancePCM(pcm)
	if len(trimmed) < len(pcm)-sttShadowPreRollWindows*sttShadowRMSWindowBytes {
		t.Fatalf(
			"expected 550ms mid-sentence pause NOT to clip first clause: orig=%d trimmed=%d",
			len(pcm),
			len(trimmed),
		)
	}
}

func TestPCMRingBufferTurnBoundaryPreventsCrossTurnBleed(t *testing.T) {
	t.Parallel()
	ring := newPCMRingBuffer(sttShadowRingMaxBytes)
	now := time.Date(2026, 12, 18, 13, 25, 0, 0, time.UTC)

	// Turn 1: 2.5s of loud speech followed by steady ambient room noise ABOVE
	// sttShadowSpeechRMSFloor (240) so silence-gap trimming alone cannot cut it.
	ring.Append(makeTonePCM16k(2500*time.Millisecond, 1800), now)
	ring.Append(makeTonePCM16k(400*time.Millisecond, 320), now.Add(2900*time.Millisecond))
	ring.MarkTurnBoundary()

	// Immediately after Turn 1's boundary with <333ms of new audio, SnapshotWAV
	// must NOT re-slice Turn 1's audio.
	ring.Append(makeTonePCM16k(150*time.Millisecond, 320), now.Add(3050*time.Millisecond))
	if wav, pcmBytes := ring.SnapshotWAV(
		sttShadowClipMaxSec,
		now.Add(3100*time.Millisecond),
	); len(wav) != 0 ||
		pcmBytes != 0 {
		t.Fatalf(
			"expected empty snapshot when <333ms arrived after turn boundary, got wav=%d pcm=%d",
			len(wav),
			pcmBytes,
		)
	}

	// Turn 2: 0.9s short utterance ("No, small.") over continuous room noise.
	ring.Append(makeTonePCM16k(900*time.Millisecond, 1600), now.Add(3950*time.Millisecond))
	wav, pcmBytes := ring.SnapshotWAV(sttShadowClipMaxSec, now.Add(4000*time.Millisecond))
	if len(wav) <= 44 {
		t.Fatalf("expected valid Turn 2 WAV clip, got %d bytes", len(wav))
	}
	// Expected length: ~1.05s post-boundary + 0.20s pre-roll (~1.25s = ~40KB),
	// strictly excluding Turn 1's 2.5s speech (which would have made it ~3.95s = ~126KB).
	maxExpected := int(1.6 * float64(sttShadowBytesPerSec))
	if pcmBytes > maxExpected {
		t.Fatalf("expected Turn 1 audio before MarkTurnBoundary to be excluded: got %d bytes (%.2fs), want <= %d bytes",
			pcmBytes, float64(pcmBytes)/float64(sttShadowBytesPerSec), maxExpected)
	}
}

func TestSTTShadowDecisionsRubricKeepLivePatchInPlaceAndRestart(t *testing.T) {
	t.Parallel()
	var (
		mu         sync.Mutex
		gotPrompt  string
		nextChoice = "keep_live"
	)
	decSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input []struct {
				Text string `json:"text"`
			} `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		if len(req.Input) > 0 {
			gotPrompt = req.Input[0].Text
		}
		choice := nextChoice
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"answers": map[string]any{
				"stt_shadow_action": map[string]any{
					"choice":     choice,
					"confidence": 0.96,
				},
			},
		})
	}))
	defer decSrv.Close()

	client := decisions.NewClient(decisions.Config{
		APIKey:     "test-decisions-key",
		Endpoint:   decSrv.URL,
		HTTPClient: decSrv.Client(),
		Timeout:    time.Second,
	})

	cases := []struct {
		name       string
		choice     string
		liveText   string
		shadowText string
		vocab      []string
		want       sttShadowCorrectionAction
	}{
		{
			name:       "ungrounded_proper_noun_variant_keep_live",
			choice:     "keep_live",
			liveText:   "Look up Oakridge on the map",
			shadowText: "Look up Oakriddge on the map",
			vocab:      []string{"Maps", "Search"},
			want:       sttShadowActionKeepLive,
		},
		{
			name:       "filler_downgrade_keep_live",
			choice:     "keep_live",
			liveText:   "Look at their website",
			shadowText: "Okay.",
			want:       sttShadowActionKeepLive,
		},
		{
			name:       "contraction_equivalence_keep_live",
			choice:     "keep_live",
			liveText:   "Who's the mayor?",
			shadowText: "Who is the mayor?",
			want:       sttShadowActionKeepLive,
		},
		{
			name:       "minor_edit_patch_in_place",
			choice:     "patch_in_place",
			liveText:   "No, the web server is already running",
			shadowText: "Not the web server is already running",
			want:       sttShadowActionPatchInPlace,
		},
		{
			name:       "substantive_target_mishear_restart_turn",
			choice:     "restart_turn",
			liveText:   "Open AcmoTool billing",
			shadowText: "Open AcmeTool billing",
			vocab:      []string{"AcmeTool", "Billing"},
			want:       sttShadowActionRestartTurn,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mu.Lock()
			nextChoice = tc.choice
			mu.Unlock()
			got, ok := evaluateSTTShadowCorrectionWithDecisions(
				context.Background(),
				client,
				tc.liveText,
				tc.shadowText,
				"",
				tc.vocab,
				true,
			)
			if !ok || got != tc.want {
				t.Fatalf("evaluateSTTShadowCorrectionWithDecisions = (%q, %v), want (%q, true)", got, ok, tc.want)
			}
			mu.Lock()
			prompt := gotPrompt
			mu.Unlock()
			if !strings.Contains(prompt, tc.liveText) || !strings.Contains(prompt, tc.shadowText) {
				t.Fatalf("expected Decisions prompt to contain live & shadow text, got %q", prompt)
			}
			if len(tc.vocab) > 0 && !strings.Contains(prompt, tc.vocab[0]) {
				t.Fatalf("expected Decisions prompt to include visible screen vocab %q, got %q", tc.vocab[0], prompt)
			}
		})
	}

	// Verify active goal (priorIntent) is passed and truncated <= 200 runes.
	mu.Lock()
	nextChoice = "keep_live"
	mu.Unlock()
	longGoal := "Can you open Musescore and " + strings.Repeat("x", 260)
	got, ok := evaluateSTTShadowCorrectionWithDecisions(
		context.Background(),
		client,
		"Musescore",
		"Mute her.",
		longGoal,
		[]string{"musescore.com"},
		true,
	)
	if !ok || got != sttShadowActionKeepLive {
		t.Fatalf("evaluateSTTShadowCorrectionWithDecisions(longGoal) = (%q, %v), want (keep_live, true)", got, ok)
	}
	mu.Lock()
	goalPrompt := gotPrompt
	mu.Unlock()
	if !strings.Contains(goalPrompt, "Active goal:") || !strings.Contains(goalPrompt, "Can you open Musescore") {
		t.Fatalf("expected Decisions prompt to include Active goal, got %q", goalPrompt)
	}
	if strings.Contains(goalPrompt, strings.Repeat("x", 210)) {
		t.Fatalf("expected Active goal in Decisions prompt to be truncated <= 200 chars, got %q", goalPrompt)
	}
}

func TestSTTShadowActiveTurnPatchesInPlaceOnMinorEditWithoutCancel(t *testing.T) {
	t.Setenv("GOOGLE_API_KEY", "test-key")
	t.Setenv("GEMINI_API_KEY", "test-key")

	var (
		llmCalls    atomic.Int32
		llmCanceled atomic.Int32
		turnStarted = make(chan struct{}, 2)
		releaseStep = make(chan struct{})
	)
	fakeLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		call := llmCalls.Add(1)
		if call == 1 {
			select {
			case turnStarted <- struct{}{}:
			default:
			}
			select {
			case <-releaseStep:
			case <-r.Context().Done():
				llmCanceled.Add(1)
				return
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write(
			[]byte(
				"data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"Done.\"}]},\"finishReason\":\"STOP\"}]}\n\n",
			),
		)
	}))
	defer fakeLLM.Close()
	t.Setenv("GOOGLE_GEMINI_BASE_URL", fakeLLM.URL)
	t.Setenv("GOOGLE_GENAI_USE_VERTEXAI", "")
	t.Setenv("GOOGLE_CLOUD_PROJECT", "")

	st, err := store.Open(filepath.Join(t.TempDir(), "shadow-inplace.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()
	_, _ = st.UpdateSettings(map[string]any{
		"backend":       "aistudio",
		"api_key":       "test-key",
		"planner_model": "gemini-helium",
	})

	hub, err := NewHub(HubConfig{
		Store:  st,
		Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })
	_, _ = hub.mailbox.Update(1, 640, 400, makeValidJPEG(t))
	hub.appendSTTShadowPCM(makeTonePCM16k(1200*time.Millisecond, 1500))

	ts := httptest.NewServer(hub.Handler())
	t.Cleanup(ts.Close)
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws"
	wsConn, _, err := websocket.Dial(context.Background(), wsURL, nil)
	if err != nil {
		t.Fatalf("dial /ws: %v", err)
	}
	t.Cleanup(func() { _ = wsConn.CloseNow() })

	correctedCh := make(chan map[string]any, 4)
	go func() {
		for {
			_, raw, rerr := wsConn.Read(context.Background())
			if rerr != nil {
				return
			}
			var m map[string]any
			if json.Unmarshal(raw, &m) == nil && m["type"] == "stt_corrected" {
				correctedCh <- m
			}
		}
	}()

	// Start an active gemini-helium turn (0 mutations yet, blocked mid-LLM-call).
	hub.startTurn(
		context.Background(),
		turnSpec{Origin: originUserFastHands, TurnSeq: 1, Text: "No, the web server is already running"},
	)
	select {
	case <-turnStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for active Planner LLM call")
	}

	// Shadow returns a trivial single-token edit ("No," -> "Not", >=80% overlap).
	hub.sttShadowMu.Lock()
	hub.sttShadowVerifyFn = func(_ context.Context, _ []byte, _ string, _ []string) (sttShadowVerdict, error) {
		return sttShadowVerdict{Verdict: "CORRECT", Text: "Not the web server is already running"}, nil
	}
	hub.sttShadowMu.Unlock()
	hub.launchConcurrentSTTShadow(1, "No, the web server is already running", false, false, false)

	select {
	case ev := <-correctedCh:
		if patched, _ := ev["patched_in_place"].(bool); !patched {
			t.Fatalf("expected minor single-token edit to patch in place without restart, got %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for patched_in_place stt_corrected broadcast")
	}
	if llmCanceled.Load() != 0 {
		t.Fatalf("expected in-flight LLM call NOT to be canceled for minor edit, canceled=%d", llmCanceled.Load())
	}
	close(releaseStep)

	// Verify substantive entity mishear STILL falls back to restart_turn.
	if act := sttShadowFallbackAction(
		"Open AcmoTool settings",
		"Open AcmeTool settings",
		true,
	); act != sttShadowActionRestartTurn {
		t.Fatalf("expected substantive entity mishear to select restart_turn, got %q", act)
	}
	if act := sttShadowFallbackAction(
		"Open report_q3.pdf now",
		"Open report_q4.pdf now",
		true,
	); act != sttShadowActionRestartTurn {
		t.Fatalf("expected digit/filename mishear to select restart_turn, got %q", act)
	}
	if act := sttShadowFallbackAction(
		"No, the web server is already running",
		"Not the web server is already running",
		true,
	); act != sttShadowActionPatchInPlace {
		t.Fatalf("expected minor single-token edit on running turn to select patch_in_place, got %q", act)
	}
}

func TestSTTShadowDenylistedOmitsTextAndClientKeyDistinguishesKeyAndBaseURL(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "shadow-privacy.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	hub, err := NewHub(HubConfig{
		Store:  st,
		Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })
	hub.appendSTTShadowPCM(makeTonePCM16k(1200*time.Millisecond, 1500))
	hub.sessionCtx.UpdateWorkspace("1Password", "com.1password.1password", "", true)

	ts := httptest.NewServer(hub.Handler())
	t.Cleanup(ts.Close)
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws"
	wsConn, _, err := websocket.Dial(context.Background(), wsURL, nil)
	if err != nil {
		t.Fatalf("dial /ws: %v", err)
	}
	t.Cleanup(func() { _ = wsConn.CloseNow() })

	noiseCh := make(chan map[string]any, 4)
	go func() {
		for {
			_, raw, rerr := wsConn.Read(context.Background())
			if rerr != nil {
				return
			}
			var m map[string]any
			if json.Unmarshal(raw, &m) == nil && m["type"] == "ambient_ignored" {
				noiseCh <- m
			}
		}
	}()

	hub.sttShadowMu.Lock()
	hub.sttShadowVerifyFn = func(_ context.Context, _ []byte, _ string, _ []string) (sttShadowVerdict, error) {
		return sttShadowVerdict{Verdict: "NOISE"}, nil
	}
	hub.sttShadowMu.Unlock()
	hub.launchConcurrentSTTShadow(1, "secret vault master phrase", false, false, false)

	select {
	case ev := <-noiseCh:
		if _, hasText := ev["text"]; hasText {
			t.Fatalf("expected ambient_ignored on denylisted workspace to omit text, got %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for denylisted ambient_ignored")
	}

	// Verify getSTTShadowGenAIClient does NOT reuse client across different API keys or BaseURLs.
	c1, err := getSTTShadowGenAIClient(context.Background(), &genai.ClientConfig{
		Backend:     genai.BackendGeminiAPI,
		APIKey:      "key-alpha-111",
		HTTPOptions: genai.HTTPOptions{BaseURL: "http://127.0.0.1:11111"},
	})
	if err != nil {
		t.Fatalf("getSTTShadowGenAIClient c1: %v", err)
	}
	c2, err := getSTTShadowGenAIClient(context.Background(), &genai.ClientConfig{
		Backend:     genai.BackendGeminiAPI,
		APIKey:      "key-beta-222",
		HTTPOptions: genai.HTTPOptions{BaseURL: "http://127.0.0.1:11111"},
	})
	if err != nil {
		t.Fatalf("getSTTShadowGenAIClient c2: %v", err)
	}
	if c1 == c2 {
		t.Fatal("expected different API keys to produce distinct cached GenAI clients")
	}
	c3, err := getSTTShadowGenAIClient(context.Background(), &genai.ClientConfig{
		Backend:     genai.BackendGeminiAPI,
		APIKey:      "key-beta-222",
		HTTPOptions: genai.HTTPOptions{BaseURL: "http://127.0.0.1:22222"},
	})
	if err != nil {
		t.Fatalf("getSTTShadowGenAIClient c3: %v", err)
	}
	if c2 == c3 {
		t.Fatal("expected different BaseURLs to produce distinct cached GenAI clients")
	}
}

func TestSTTShadowDiffEntityShiftCaseInsensitiveFullTokenSet(t *testing.T) {
	t.Parallel()

	// Case-only capitalization differences must NOT falsely trigger restart_turn.
	noShiftCases := []struct {
		live   string
		shadow string
	}{
		{"open slack", "Open Slack"},
		{"check the github pr", "Check the GitHub PR"},
		{"No, the web server is already running", "Not the web server is already running"},
	}
	for _, tc := range noShiftCases {
		if sttDiffHasSubstantiveEntityShift(tc.live, tc.shadow) {
			t.Fatalf("expected no entity shift for (%q -> %q)", tc.live, tc.shadow)
		}
		if act := sttShadowFallbackAction(tc.live, tc.shadow, true); act != sttShadowActionPatchInPlace {
			t.Fatalf(
				"sttShadowFallbackAction(%q, %q, true) = %q, want %q",
				tc.live,
				tc.shadow,
				act,
				sttShadowActionPatchInPlace,
			)
		}
	}

	// Genuine entity/path/digit shifts MUST still trigger restart_turn.
	shiftCases := []struct {
		live   string
		shadow string
	}{
		{"Open AcmoTool settings", "Open AcmeTool settings"},
		{"open acmotool settings", "Open AcmeTool settings"},
		{"open /tmp/a.txt", "open /tmp/b.txt"},
		{"open report_q3.pdf now", "open report_q4.pdf now"},
	}
	for _, tc := range shiftCases {
		if !sttDiffHasSubstantiveEntityShift(tc.live, tc.shadow) {
			t.Fatalf("expected entity shift for (%q -> %q)", tc.live, tc.shadow)
		}
		if act := sttShadowFallbackAction(tc.live, tc.shadow, true); act != sttShadowActionRestartTurn {
			t.Fatalf(
				"sttShadowFallbackAction(%q, %q, true) = %q, want %q",
				tc.live,
				tc.shadow,
				act,
				sttShadowActionRestartTurn,
			)
		}
	}
}

func TestSTTShadowPatchInPlaceWhenTurnCompletedDoesNotReexecute(t *testing.T) {
	t.Setenv("GOOGLE_API_KEY", "test-key")
	t.Setenv("GEMINI_API_KEY", "test-key")

	var llmCalls atomic.Int32
	fakeLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		llmCalls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write(
			[]byte(
				"data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"Done.\"}]},\"finishReason\":\"STOP\"}]}\n\n",
			),
		)
	}))
	defer fakeLLM.Close()
	t.Setenv("GOOGLE_GEMINI_BASE_URL", fakeLLM.URL)
	t.Setenv("GOOGLE_GENAI_USE_VERTEXAI", "")
	t.Setenv("GOOGLE_CLOUD_PROJECT", "")

	st, err := store.Open(filepath.Join(t.TempDir(), "shadow-completed-patch.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()
	_, _ = st.UpdateSettings(map[string]any{
		"backend":       "aistudio",
		"api_key":       "test-key",
		"planner_model": "gemini-helium",
	})

	hub, err := NewHub(HubConfig{
		Store:  st,
		Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })
	hub.appendSTTShadowPCM(makeTonePCM16k(1200*time.Millisecond, 1500))

	compareDone := make(chan struct{}, 1)
	hub.sttShadowMu.Lock()
	hub.sttShadowVerifyFn = func(_ context.Context, _ []byte, _ string, _ []string) (sttShadowVerdict, error) {
		return sttShadowVerdict{Verdict: "CORRECT", Text: "Not the web server is already running"}, nil
	}
	hub.sttShadowCompareFn = func(_ context.Context, _, _ string, _ []string, turnRunning bool) (sttShadowCorrectionAction, bool) {
		if turnRunning {
			t.Errorf("expected turnRunning=false for completed turn")
		}
		defer func() { compareDone <- struct{}{} }()
		return sttShadowActionPatchInPlace, true
	}
	hub.sttShadowMu.Unlock()

	genBefore := hub.CurrentGen()
	hub.launchConcurrentSTTShadow(1, "No, the web server is already running", false, false, false)

	select {
	case <-compareDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for sttShadowCompareFn")
	}
	time.Sleep(80 * time.Millisecond)

	if got := hub.CurrentGen(); got != genBefore {
		t.Fatalf("expected patch_in_place on completed turn NOT to restart turn (gen %d -> %d)", genBefore, got)
	}
	if calls := llmCalls.Load(); calls != 0 {
		t.Fatalf("expected 0 LLM re-executions for patch_in_place on completed turn, got %d", calls)
	}
}

func TestSTTShadowStartupAppendNoiseAfterDrainRetractsWithoutPollutingContext(t *testing.T) {
	t.Setenv("GOOGLE_API_KEY", "test-key")
	t.Setenv("GEMINI_API_KEY", "test-key")

	turnStarted := make(chan struct{}, 2)
	releaseStep := make(chan struct{})
	fakeLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case turnStarted <- struct{}{}:
		default:
		}
		select {
		case <-releaseStep:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write(
			[]byte(
				"data: {\"candidates\":[{\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"Done.\"}]},\"finishReason\":\"STOP\"}]}\n\n",
			),
		)
	}))
	defer fakeLLM.Close()
	var closeReleaseOnce sync.Once
	release := func() { closeReleaseOnce.Do(func() { close(releaseStep) }) }
	defer release()
	t.Setenv("GOOGLE_GEMINI_BASE_URL", fakeLLM.URL)
	t.Setenv("GOOGLE_GENAI_USE_VERTEXAI", "")
	t.Setenv("GOOGLE_CLOUD_PROJECT", "")

	st, err := store.Open(filepath.Join(t.TempDir(), "shadow-noise-drain.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()
	_, _ = st.UpdateSettings(map[string]any{
		"backend":       "aistudio",
		"api_key":       "test-key",
		"planner_model": "gemini-helium",
	})

	hub, err := NewHub(HubConfig{
		Store:  st,
		Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() {
		release()
		_ = hub.Close()
	})
	_, _ = hub.mailbox.Update(1, 640, 400, makeValidJPEG(t))
	hub.appendSTTShadowPCM(makeTonePCM16k(1200*time.Millisecond, 1500))
	wavBytes, pcmBytes := hub.snapshotAppendSTTShadowAudio()

	ts := httptest.NewServer(hub.Handler())
	t.Cleanup(ts.Close)
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws"
	wsConn, _, err := websocket.Dial(context.Background(), wsURL, nil)
	if err != nil {
		t.Fatalf("dial /ws: %v", err)
	}
	t.Cleanup(func() { _ = wsConn.CloseNow() })

	ambientCh := make(chan map[string]any, 4)
	go func() {
		for {
			_, raw, rerr := wsConn.Read(context.Background())
			if rerr != nil {
				return
			}
			var m map[string]any
			if json.Unmarshal(raw, &m) == nil && m["type"] == "ambient_ignored" && m["source"] == "stt_shadow_append" {
				ambientCh <- m
			}
		}
	}()

	// Launch an active Planner turn, append a phantom fragment, and drain it so
	// Shadow STT NOISE exercises post-drain retraction on the TurnInbox.
	hub.startTurn(context.Background(), turnSpec{Origin: originUserFastHands, TurnSeq: 1, Text: "Open Notes"})
	select {
	case <-turnStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for active Planner turn")
	}
	inbox, entryID, appended := hub.tryAppendLiveVoiceDirectiveWithInbox("phantom background chatter", false, false)
	if !appended || inbox == nil || entryID == 0 {
		t.Fatal("expected mid-turn append into active TurnInbox to succeed")
	}
	_ = inbox.Drain() // simulate Planner having already drained the fragment before Shadow STT returns NOISE

	hub.sttShadowMu.Lock()
	hub.sttShadowVerifyFn = func(_ context.Context, _ []byte, _ string, _ []string) (sttShadowVerdict, error) {
		return sttShadowVerdict{Verdict: "NOISE"}, nil
	}
	hub.sttShadowMu.Unlock()

	hub.launchAsyncAppendSTTShadow(
		1,
		hub.CurrentGen(),
		inbox,
		entryID,
		"phantom background chatter",
		"",
		false,
		wavBytes,
		pcmBytes,
	)

	select {
	case ev := <-ambientCh:
		if retracted, _ := ev["retracted"].(bool); !retracted {
			t.Fatalf("expected ambient_ignored retracted=true after startup drain fallback, got %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for stt_shadow_append ambient_ignored")
	}

	// Verify canned fallback sentence never polluted ActiveGoal or RecentTurns.
	snap := hub.sessionCtx.Snapshot()
	if strings.Contains(strings.ToLower(snap.ActiveGoal), "disregard the background noise") {
		t.Fatalf("ActiveGoal polluted by canned fallback sentence: %q", snap.ActiveGoal)
	}
	for _, tr := range snap.Turns {
		if strings.Contains(strings.ToLower(tr.Text), "disregard the background noise") {
			t.Fatalf("Turns polluted by canned fallback sentence: %+v", tr)
		}
	}
	if strings.Contains(hub.currentUserIntent(), "phantom background chatter") {
		t.Fatalf("expected noise fragment removed from UserIntent, got %q", hub.currentUserIntent())
	}
}

func TestSTTTextsMateriallyDifferStructuralShortWordGuard(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name          string
		liveText      string
		correctedText string
		wantDiffer    bool
	}{
		{
			name:          "trivial_short_word_drift_and_stutter_duplicate_ignored",
			liveText:      "he started to do stuff and as a result of it",
			correctedText: "We started to to do stuff and as a result of it",
			wantDiffer:    false,
		},
		{
			name:          "filename_change_remains_material",
			liveText:      "open foo.go",
			correctedText: "open bar.go",
			wantDiffer:    true,
		},
		{
			name:          "button_label_change_remains_material",
			liveText:      "click Save",
			correctedText: "click Send",
			wantDiffer:    true,
		},
		{
			name:          "direction_change_remains_material",
			liveText:      "scroll up",
			correctedText: "scroll down",
			wantDiffer:    true,
		},
		{
			name:          "long_sentence_digit_entity_shift_remains_material",
			liveText:      "please update build number 12 on the release board",
			correctedText: "please update build number 13 on the release board",
			wantDiffer:    true,
		},
		{
			name:          "long_sentence_substantive_word_swap_remains_material",
			liveText:      "please click the Save button on the top right panel",
			correctedText: "please click the Send button on the top right panel",
			wantDiffer:    true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := sttTextsMateriallyDiffer(tc.liveText, tc.correctedText); got != tc.wantDiffer {
				t.Fatalf(
					"sttTextsMateriallyDiffer(%q, %q) = %v, want %v",
					tc.liveText,
					tc.correctedText,
					got,
					tc.wantDiffer,
				)
			}
		})
	}

	// Verify classifySTTShadowTranscript returns MATCH for trivial 2-rune drift + stutter duplicate.
	if v := classifySTTShadowTranscript(
		"he started to do stuff and as a result of it",
		"We started to to do stuff and as a result of it",
	); v.Verdict != "MATCH" {
		t.Fatalf("expected MATCH verdict for trivial short-word drift, got %+v", v)
	}

	// Verify sttShadowCompareQuestionsJSON includes keep_live criteria for trivial function word / stutter duplicate.
	if !strings.Contains(string(sttShadowCompareQuestionsJSON), "trivial function word") ||
		!strings.Contains(string(sttShadowCompareQuestionsJSON), "stutter duplicate") {
		t.Fatalf(
			"expected expanded keep_live criteria in sttShadowCompareQuestionsJSON: %s",
			string(sttShadowCompareQuestionsJSON),
		)
	}
}

func TestSTTShadowEarlySnapshotParallelCommitAndCancel(t *testing.T) {
	t.Parallel()
	st, err := store.Open(filepath.Join(t.TempDir(), "s1-7-early.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	var nowMu sync.Mutex
	now := time.Date(2026, 12, 17, 22, 0, 0, 0, time.UTC)
	hub, err := NewHub(HubConfig{
		Store:  st,
		Safety: safety.NewEngine(safety.EngineConfig{ProbeEnabled: false}),
		Clock: func() time.Time {
			nowMu.Lock()
			defer nowMu.Unlock()
			return now
		},
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })

	ts := httptest.NewServer(hub.Handler())
	t.Cleanup(ts.Close)

	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws"
	wsConn, _, err := websocket.Dial(context.Background(), wsURL, nil)
	if err != nil {
		t.Fatalf("websocket.Dial: %v", err)
	}
	t.Cleanup(func() { _ = wsConn.CloseNow() })

	var (
		broadcastMu sync.Mutex
		broadcasts  []map[string]any
	)
	go func() {
		for {
			_, raw, rerr := wsConn.Read(context.Background())
			if rerr != nil {
				return
			}
			var m map[string]any
			if json.Unmarshal(raw, &m) == nil {
				broadcastMu.Lock()
				broadcasts = append(broadcasts, m)
				broadcastMu.Unlock()
			}
		}
	}()

	// 1. Early snapshot captures WAV, immediately marks turn boundary, and isolates next utterance.
	hub.appendSTTShadowPCM(makeTonePCM16k(1000*time.Millisecond, 1600))
	wav1, pcm1, gen1 := hub.snapshotSTTShadowClipEarly()
	if len(wav1) <= 44 || pcm1 < sttShadowMinAudioB || gen1 == 0 {
		t.Fatalf("expected valid early snapshot, got wav=%d pcm=%d gen=%d", len(wav1), pcm1, gen1)
	}
	// Immediately calling snapshotSTTShadowClipEarly again without new audio must return empty
	// because the turn boundary was marked on the first snapshot.
	if wavEmpty, pcmEmpty, _ := hub.snapshotSTTShadowClipEarly(); len(wavEmpty) != 0 || pcmEmpty != 0 {
		t.Fatalf("expected empty snapshot immediately after turn boundary, got wav=%d pcm=%d", len(wavEmpty), pcmEmpty)
	}

	// 2. startSTTShadowEarly runs transcription immediately in parallel, holds verdict until Commit(),
	// and pins TurnController.CurrentGen() AFTER turn promotion.
	transcribedCh := make(chan struct{}, 1)
	hub.sttShadowMu.Lock()
	hub.sttShadowVerifyFn = func(_ context.Context, _ []byte, liveTranscript string, _ []string) (sttShadowVerdict, error) {
		defer func() {
			select {
			case transcribedCh <- struct{}{}:
			default:
			}
		}()
		return classifySTTShadowTranscript(liveTranscript, "Open the AcmeTool repository now."), nil
	}
	hub.sttShadowMu.Unlock()

	run1 := hub.startSTTShadowEarly(context.Background(), wav1, pcm1, gen1, "Open the AcmoTool repository now.", nil)
	if run1 == nil {
		t.Fatal("expected non-nil sttShadowEarlyRun")
	}
	select {
	case <-transcribedCh:
	case <-time.After(1 * time.Second):
		t.Fatal("expected early STT transcription to run in parallel before Commit()")
	}
	// Give a brief window to confirm ZERO verdicts are broadcast before Commit().
	time.Sleep(30 * time.Millisecond)
	broadcastMu.Lock()
	for _, m := range broadcasts {
		if m["type"] == "stt_corrected" || m["type"] == "ambient_ignored" {
			broadcastMu.Unlock()
			t.Fatalf("expected ZERO shadow broadcasts before Commit(), got %+v", m)
		}
	}
	broadcastMu.Unlock()

	// Simulate turn promotion advancing TurnController.CurrentGen() AFTER startSTTShadowEarly.
	lease, _ := hub.BeginTurn(
		1,
		"Open the AcmoTool repository now.",
		context.Background(),
		2*time.Second,
		true,
		nil,
	)
	defer lease.Release()
	run1.Commit(1, false, false, false)

	deadline := time.Now().Add(2 * time.Second)
	var gotCorrected map[string]any
	for time.Now().Before(deadline) {
		broadcastMu.Lock()
		for _, m := range broadcasts {
			if m["type"] == "stt_corrected" {
				gotCorrected = m
				break
			}
		}
		broadcastMu.Unlock()
		if gotCorrected != nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if gotCorrected == nil {
		t.Fatal("expected stt_corrected broadcast immediately after Commit() pinned post-promotion CurrentGen")
	}
	if txt, _ := gotCorrected["text"].(string); !strings.Contains(txt, "AcmeTool") {
		t.Fatalf("expected corrected text containing AcmeTool, got %+v", gotCorrected)
	}

	// 3. Cancel() aborts in-flight early transcription (ambient/quick-action outcome) and applies ZERO verdict.
	nowMu.Lock()
	now = now.Add(200 * time.Millisecond)
	nowMu.Unlock()
	hub.appendSTTShadowPCM(makeTonePCM16k(1000*time.Millisecond, 1600))
	wav2, pcm2, gen2 := hub.snapshotSTTShadowClipEarly()
	if len(wav2) <= 44 || gen2 == 0 {
		t.Fatalf("expected second early snapshot, got wav=%d gen=%d", len(wav2), gen2)
	}
	canceledCh := make(chan struct{}, 1)
	hub.sttShadowMu.Lock()
	hub.sttShadowVerifyFn = func(ctx context.Context, _ []byte, _ string, _ []string) (sttShadowVerdict, error) {
		<-ctx.Done()
		select {
		case canceledCh <- struct{}{}:
		default:
		}
		return sttShadowVerdict{Verdict: "NOISE"}, ctx.Err()
	}
	hub.sttShadowMu.Unlock()

	run2 := hub.startSTTShadowEarly(context.Background(), wav2, pcm2, gen2, "Ambient chatter", nil)
	if run2 == nil {
		t.Fatal("expected non-nil second sttShadowEarlyRun")
	}
	run2.Cancel()
	select {
	case <-canceledCh:
	case <-time.After(1 * time.Second):
		t.Fatal("expected Cancel() to abort in-flight early transcription context")
	}
	// Calling Commit() after Cancel() must be a no-op.
	run2.Commit(2, false, false, false)
	time.Sleep(30 * time.Millisecond)
	broadcastMu.Lock()
	for _, m := range broadcasts {
		if m["type"] == "ambient_ignored" {
			broadcastMu.Unlock()
			t.Fatalf("expected ZERO ambient_ignored after Cancel(), got %+v", m)
		}
	}
	broadcastMu.Unlock()
}

func TestSTTInstalledAppVocabularyPrivacyFiltering(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "stt-app-vocab.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	hub, err := NewHub(HubConfig{
		Store:  st,
		Safety: safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
	})
	if err != nil {
		t.Fatalf("NewHub: %v", err)
	}
	t.Cleanup(func() { _ = hub.Close() })

	hc := &hostConn{hostID: "macos-vocab-host", platform: "macos"}
	hub.mu.Lock()
	hub.host = hc
	hub.mu.Unlock()

	rawHello, err := json.Marshal(map[string]any{
		"type":           "hello",
		"installed_apps": []any{"Antigravity", "1Password", "Google Chrome", "Keychain Access", "Terminal"},
	})
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	hub.handleHostControlJSON(context.Background(), hc, rawHello)

	t.Setenv("ADK_COMPUTER_USE_STT_APP_VOCAB", "")
	got := hub.sttInstalledAppVocabulary()
	joined := strings.Join(got, "|")
	if !strings.Contains(joined, "Antigravity") || !strings.Contains(joined, "Google Chrome") ||
		!strings.Contains(joined, "Terminal") {
		t.Fatalf("expected non-sensitive installed apps in STT vocab, got %v", got)
	}
	if strings.Contains(joined, "1Password") || strings.Contains(joined, "Keychain") {
		t.Fatalf("denylisted credential/vault apps must NEVER enter STT vocab: %v", got)
	}

	// Opt-out env toggle suppresses installed app biasing cleanly.
	t.Setenv("ADK_COMPUTER_USE_STT_APP_VOCAB", "0")
	if optOut := hub.sttInstalledAppVocabulary(); len(optOut) != 0 {
		t.Fatalf("expected ADK_COMPUTER_USE_STT_APP_VOCAB=0 to return nil, got %v", optOut)
	}
}

func TestLaunchAsyncAppendSTTShadow_FreshCompareCtxAndFailClosedKeepLive(t *testing.T) {
	t.Parallel()

	if sttShadowAppendTimeout != 2200*time.Millisecond {
		t.Fatalf("sttShadowAppendTimeout = %s, want 2.2s", sttShadowAppendTimeout)
	}

	hub, _, _, _ := newTestServer(t)
	inbox := live.NewTurnInbox(true)
	lease, _ := hub.BeginTurn(1, "make a beat", context.Background(), 5*time.Second, true, nil)
	defer hub.releaseFastHandsLease(lease)

	liveAppend := "and then play."
	hub.setUserIntent("make a beat " + liveAppend)
	id, ok := inbox.Append(liveAppend, live.AppendDirectiveOptions{})
	if !ok {
		t.Fatal("append refused")
	}

	var verifyDeadline time.Time
	compareCh := make(chan time.Duration, 1)
	hub.sttShadowMu.Lock()
	hub.sttShadowVerifyFn = func(ctx context.Context, _ []byte, _ string, _ []string) (sttShadowVerdict, error) {
		dl, _ := ctx.Deadline()
		verifyDeadline = dl
		// Burn noticeable time inside verify so a reused ctx would have less budget than a fresh one.
		time.Sleep(80 * time.Millisecond)
		return sttShadowVerdict{Verdict: "CORRECT", Text: "Enter and play."}, nil
	}
	hub.sttShadowCompareFn = func(ctx context.Context, liveText, shadowText string, _ []string, turnRunning bool) (sttShadowCorrectionAction, bool) {
		if !turnRunning {
			t.Errorf("expected turnRunning=true on append compare")
		}
		if err := ctx.Err(); err != nil {
			t.Errorf("expected fresh active compare context, got err=%v", err)
		}
		dl, hasDL := ctx.Deadline()
		if !hasDL {
			t.Errorf("expected compare context to carry a fresh deadline")
		}
		if dl.Equal(verifyDeadline) {
			t.Errorf("compare context reused verify deadline %v instead of a fresh timeout", dl)
		}
		compareCh <- time.Until(dl)
		// Simulate compare error / timeout: append MUST fail closed to KEEP_LIVE.
		return "", false
	}
	hub.sttShadowMu.Unlock()

	hub.launchAsyncAppendSTTShadow(
		1,
		hub.CurrentGen(),
		inbox,
		id,
		liveAppend,
		"make a beat",
		false,
		make([]byte, 64),
		sttShadowMinAudioB,
	)

	select {
	case rem := <-compareCh:
		if rem < sttShadowDecisionsTimeout/2 || rem > sttShadowDecisionsTimeout+50*time.Millisecond {
			t.Fatalf("unexpected fresh compare deadline remaining=%s (want near %s)", rem, sttShadowDecisionsTimeout)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for append compare hook")
	}

	// Give the goroutine a moment to return after fail-closed KEEP_LIVE.
	time.Sleep(40 * time.Millisecond)

	dirs := inbox.Drain()
	if len(dirs) != 1 || dirs[0].CleanGoalText != liveAppend {
		t.Fatalf("expected clean live transcript %q preserved on compare error, got %+v", liveAppend, dirs)
	}
	if got := hub.currentUserIntent(); got != "make a beat "+liveAppend {
		t.Fatalf("expected UserIntent untouched on compare error, got %q", got)
	}
}

func TestAsyncAppendSTTShadowPostDrainCorrectionEnqueuesDirectiveCorrection(t *testing.T) {
	t.Parallel()

	t.Run("drained_entry_via_entry_id", func(t *testing.T) {
		t.Parallel()
		hub, ts, _, _ := newTestServer(t)

		wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws"
		wsConn, _, err := websocket.Dial(context.Background(), wsURL, nil)
		if err != nil {
			t.Fatalf("dial /ws: %v", err)
		}
		t.Cleanup(func() { _ = wsConn.CloseNow() })

		correctedCh := make(chan map[string]any, 4)
		go func() {
			for {
				_, raw, rerr := wsConn.Read(context.Background())
				if rerr != nil {
					return
				}
				var m map[string]any
				if json.Unmarshal(raw, &m) == nil && m["type"] == "stt_corrected" &&
					m["source"] == "stt_shadow_append" {
					correctedCh <- m
				}
			}
		}()

		const (
			wantOriginal   = "guide"
			wantCorrected  = "Go ahead."
			wantPrior      = "make a beat"
			wantMergedGoal = "make a beat Go ahead."
		)
		lease, _ := hub.BeginTurn(1, wantPrior, context.Background(), 5*time.Second, true, nil)
		defer hub.releaseFastHandsLease(lease)
		lease.Inbox().SetAcceptsAppend(true)
		hub.setUserIntent(wantPrior)

		inbox, entryID, appended := hub.tryAppendLiveVoiceDirectiveWithInbox(wantOriginal, false, false)
		if !appended || inbox == nil || entryID == 0 {
			t.Fatal("expected mid-turn append to succeed")
		}
		// Simulate Planner step=3 draining the misheard append BEFORE stt_shadow_append finishes.
		drained := inbox.Drain()
		if len(drained) != 1 || drained[0].CleanGoalText != wantOriginal {
			t.Fatalf("expected drained entry %q, got %+v", wantOriginal, drained)
		}

		hub.sttShadowMu.Lock()
		hub.sttShadowVerifyFn = func(_ context.Context, _ []byte, _ string, _ []string) (sttShadowVerdict, error) {
			return sttShadowVerdict{Verdict: "CORRECT", Text: wantCorrected}, nil
		}
		hub.sttShadowCompareFn = func(_ context.Context, _, _ string, _ []string, _ bool) (sttShadowCorrectionAction, bool) {
			return sttShadowActionPatchInPlace, true
		}
		hub.sttShadowMu.Unlock()

		hub.launchAsyncAppendSTTShadow(
			1,
			hub.CurrentGen(),
			inbox,
			entryID,
			wantOriginal,
			wantPrior,
			false,
			make([]byte, 64),
			sttShadowMinAudioB,
		)

		select {
		case ev := <-correctedCh:
			if got, _ := ev["text"].(string); got != wantCorrected {
				t.Fatalf("stt_corrected text = %q, want %q (ev=%+v)", got, wantCorrected, ev)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for stt_shadow_append stt_corrected event")
		}

		dirs := inbox.Drain()
		if len(dirs) != 1 {
			t.Fatalf("expected 1 DirectiveCorrection enqueued post-drain, got %+v", dirs)
		}
		if dirs[0].Kind != live.DirectiveCorrection {
			t.Fatalf("expected Kind=DirectiveCorrection, got %v", dirs[0].Kind)
		}
		if dirs[0].OriginalText != wantOriginal || dirs[0].CleanGoalText != wantCorrected {
			t.Fatalf("DirectiveCorrection = {orig:%q, clean:%q}, want {orig:%q, clean:%q}",
				dirs[0].OriginalText, dirs[0].CleanGoalText, wantOriginal, wantCorrected)
		}
		if !strings.Contains(dirs[0].PromptText, "[LIVE ASR CORRECTION]") {
			t.Fatalf("expected [LIVE ASR CORRECTION] marker in PromptText, got %q", dirs[0].PromptText)
		}
		if got := hub.currentUserIntent(); got != wantMergedGoal {
			t.Fatalf("UserIntent = %q, want %q", got, wantMergedGoal)
		}
	})

	t.Run("closed_inbox_skips_cleanly_without_patching_other_inbox", func(t *testing.T) {
		t.Parallel()
		hub, _, _, _ := newTestServer(t)

		lease, _ := hub.BeginTurn(1, "make a beat", context.Background(), 5*time.Second, true, nil)
		defer hub.releaseFastHandsLease(lease)
		lease.Inbox().SetAcceptsAppend(true)
		hub.setUserIntent("make a beat")

		oldInbox := live.NewTurnInbox(true)
		oldID, ok := oldInbox.Append("guide", live.AppendDirectiveOptions{})
		if !ok || oldID == 0 {
			t.Fatal("oldInbox.Append failed")
		}
		oldInbox.Close()

		verifyDone := make(chan struct{}, 1)
		hub.sttShadowMu.Lock()
		hub.sttShadowVerifyFn = func(_ context.Context, _ []byte, _ string, _ []string) (sttShadowVerdict, error) {
			defer func() { verifyDone <- struct{}{} }()
			return sttShadowVerdict{Verdict: "CORRECT", Text: "Go ahead."}, nil
		}
		hub.sttShadowCompareFn = func(_ context.Context, _, _ string, _ []string, _ bool) (sttShadowCorrectionAction, bool) {
			return sttShadowActionPatchInPlace, true
		}
		hub.sttShadowMu.Unlock()

		hub.launchAsyncAppendSTTShadow(
			1,
			hub.CurrentGen(),
			oldInbox,
			oldID,
			"guide",
			"make a beat",
			false,
			make([]byte, 64),
			sttShadowMinAudioB,
		)
		select {
		case <-verifyDone:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for shadow verifyFn")
		}
		time.Sleep(50 * time.Millisecond)

		if dirs := lease.Inbox().Drain(); len(dirs) != 0 {
			t.Fatalf("closed inbox correction must NOT leak into active inbox, got %+v", dirs)
		}
		if got := hub.currentUserIntent(); got != "make a beat" {
			t.Fatalf("expected UserIntent unchanged when inbox closed, got %q", got)
		}
	})
}

func TestSTTLiveGroundedInGoalOrScreenAndAppendGuard(t *testing.T) {
	t.Parallel()

	t.Run("unit_guard_matrix", func(t *testing.T) {
		screenFromURL := extractDynamicScreenVocabulary(live.SessionContextSnapshot{
			URLHost: "musescore.com",
		})
		screenFromWindow := extractDynamicScreenVocabulary(live.SessionContextSnapshot{
			ActiveWindow: "Puter — Music Studio",
		})

		if !sttLiveGroundedInGoalOrScreen("Musescore", "Mute her.", "Can you open Musescore", nil) {
			t.Fatal("expected Musescore -> Mute her. with goal 'Can you open Musescore' to guard KEEP_LIVE")
		}
		if !sttLiveGroundedInGoalOrScreen("Musescore", "Mute her.", "", screenFromURL) {
			t.Fatal("expected Musescore -> Mute her. with URLHost musescore.com to guard KEEP_LIVE")
		}
		if !sttLiveGroundedInGoalOrScreen("Puter", "Computer.", "", screenFromWindow) {
			t.Fatal("expected Puter -> Computer. with ActiveWindow 'Puter — Music Studio' to guard KEEP_LIVE")
		}
		if sttLiveGroundedInGoalOrScreen(
			"open acmo tool",
			"open AcmeTool",
			"Can you open AcmeTool",
			[]string{"AcmeTool", "acmetool.com"},
		) {
			t.Fatal("genuine mishear 'open acmo tool' -> 'open AcmeTool' must NOT be blocked by grounded guard")
		}
		if sttLiveGroundedInGoalOrScreen("Musescore", "Musescore studio", "Can you open Musescore", nil) {
			t.Fatal("shadow retaining grounded token 'musescore' should not trigger grounded drop guard")
		}
		// Exact token match + >=5-letter guard + shadow-ungrounded guard regressions:
		if sttLiveGroundedInGoalOrScreen("mute track two", "unmute track two", "unmute track two", nil) {
			t.Fatal("substring 'mute' inside 'unmute' must NOT hard-veto mute -> unmute")
		}
		if sttLiveGroundedInGoalOrScreen("mute track two", "unmute track two", "mute track two", nil) {
			t.Fatal("4-letter token 'mute' must NOT hard-veto mute -> unmute")
		}
		if sttLiveGroundedInGoalOrScreen("add for bars", "add four bars", "add for bars", nil) {
			t.Fatal("3-letter token 'for' must NOT hard-veto for -> four")
		}
		if sttLiveGroundedInGoalOrScreen("turn it off", "turn it up", "turn it off", nil) {
			t.Fatal("3-letter token 'off' must NOT hard-veto off -> up")
		}
		if sttLiveGroundedInGoalOrScreen("open notes", "open Notion", "open notes", []string{"Notes", "Notion"}) {
			t.Fatal("when both Notes and Notion are grounded, shadow 'open Notion' must pass through to Decisions")
		}
		cleanPrior := stripActiveGoalBoilerplate(
			"Make a beat | Live user updates (later updates supersede conflicting earlier details): add bass",
		)
		if strings.Contains(strings.ToLower(cleanPrior), "later") || !strings.Contains(cleanPrior, "add bass") {
			t.Fatalf("stripActiveGoalBoilerplate unexpected result: %q", cleanPrior)
		}
		if sttLiveGroundedInGoalOrScreen("add later", "add layer", cleanPrior, nil) {
			t.Fatal("stripped ActiveGoal boilerplate must NOT ground 'later' and block 'add later' -> 'add layer'")
		}
	})

	t.Run("ax_link_label_and_active_goal_boilerplate_do_not_hard_veto_append", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			liveText    string
			shadowText  string
			activeGoal  string
			axSummary   string
			wantPatched string
		}{
			{
				name:        "visible_user_guide_ax_link_does_not_block_guide_to_go_ahead",
				liveText:    "guide",
				shadowText:  "Go ahead.",
				activeGoal:  "make a beat",
				axSummary:   `[#1 link "User Guide" (220,310)]`,
				wantPatched: "Go ahead.",
			},
			{
				name:        "active_goal_boilerplate_does_not_block_add_later_to_add_layer",
				liveText:    "add later",
				shadowText:  "add layer",
				activeGoal:  "Make a beat | Live user updates (later updates supersede conflicting earlier details): add bass",
				wantPatched: "add layer",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				hub, _, _, _ := newTestServer(t)
				hub.sessionCtx.SetGoal(1, tc.activeGoal, false, nil)
				if tc.axSummary != "" {
					hub.sessionCtx.UpdateAXControls(tc.axSummary, "")
				}

				inbox := live.NewTurnInbox(true)
				lease, _ := hub.BeginTurn(
					1,
					tc.activeGoal,
					context.Background(),
					5*time.Second,
					true,
					nil,
				)
				defer hub.releaseFastHandsLease(lease)

				priorIntent := hub.activeTurnPriorIntent()
				entryID, ok := inbox.Append(tc.liveText, live.AppendDirectiveOptions{})
				if !ok {
					t.Fatal("inbox.Append failed")
				}

				doneCh := make(chan struct{}, 1)
				var compareCalled atomic.Int32
				hub.sttShadowMu.Lock()
				hub.sttShadowVerifyFn = func(_ context.Context, _ []byte, _ string, _ []string) (sttShadowVerdict, error) {
					return sttShadowVerdict{Verdict: "CORRECT", Text: tc.shadowText}, nil
				}
				hub.sttShadowCompareFn = func(_ context.Context, _, _ string, _ []string, _ bool) (sttShadowCorrectionAction, bool) {
					compareCalled.Add(1)
					defer func() { doneCh <- struct{}{} }()
					return sttShadowActionPatchInPlace, true
				}
				hub.sttShadowMu.Unlock()

				hub.launchAsyncAppendSTTShadow(
					1,
					hub.CurrentGen(),
					inbox,
					entryID,
					tc.liveText,
					priorIntent,
					false,
					make([]byte, 64),
					sttShadowMinAudioB,
				)

				select {
				case <-doneCh:
				case <-time.After(2 * time.Second):
					t.Fatal("timed out waiting for compareFn (hard-veto blocked genuine correction)")
				}
				time.Sleep(50 * time.Millisecond)

				if compareCalled.Load() != 1 {
					t.Fatalf("expected compareFn called once, got %d", compareCalled.Load())
				}
				dirs := inbox.Drain()
				if len(dirs) != 1 || dirs[0].CleanGoalText != tc.wantPatched {
					t.Fatalf("expected patched directive %q, got %+v", tc.wantPatched, dirs)
				}
			})
		}
	})

	t.Run("append_keeps_live_when_grounded_in_goal_or_url", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			priorIntent string
			urlHost     string
		}{
			{name: "grounded_in_prior_intent", priorIntent: "Can you open Musescore", urlHost: ""},
			{name: "grounded_in_url_host", priorIntent: "open the sheet music app", urlHost: "musescore.com"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				hub, ts, _, _ := newTestServer(t)
				if tc.urlHost != "" {
					hub.sessionCtx.UpdateWorkspace("Google Chrome", "com.google.Chrome", tc.urlHost, false)
				}

				wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/ws"
				wsConn, _, err := websocket.Dial(context.Background(), wsURL, nil)
				if err != nil {
					t.Fatalf("dial /ws: %v", err)
				}
				t.Cleanup(func() { _ = wsConn.CloseNow() })

				correctedCh := make(chan map[string]any, 4)
				go func() {
					for {
						_, raw, rerr := wsConn.Read(context.Background())
						if rerr != nil {
							return
						}
						var m map[string]any
						if json.Unmarshal(raw, &m) == nil && m["type"] == "stt_corrected" {
							correctedCh <- m
						}
					}
				}()

				inbox := live.NewTurnInbox(true)
				lease, _ := hub.BeginTurn(
					1,
					tc.priorIntent,
					context.Background(),
					5*time.Second,
					true,
					nil,
				)
				defer hub.releaseFastHandsLease(lease)

				liveText := "Musescore"
				hub.setUserIntent(tc.priorIntent + " " + liveText)
				entryID, ok := inbox.Append(liveText, live.AppendDirectiveOptions{})
				if !ok {
					t.Fatal("inbox.Append failed")
				}

				verifyDone := make(chan struct{}, 1)
				var compareCalled atomic.Int32
				hub.sttShadowMu.Lock()
				hub.sttShadowVerifyFn = func(_ context.Context, _ []byte, _ string, _ []string) (sttShadowVerdict, error) {
					defer func() { verifyDone <- struct{}{} }()
					return sttShadowVerdict{Verdict: "CORRECT", Text: "Mute her."}, nil
				}
				hub.sttShadowCompareFn = func(_ context.Context, _, _ string, _ []string, _ bool) (sttShadowCorrectionAction, bool) {
					compareCalled.Add(1)
					return sttShadowActionPatchInPlace, true
				}
				hub.sttShadowMu.Unlock()

				hub.launchAsyncAppendSTTShadow(
					1,
					hub.CurrentGen(),
					inbox,
					entryID,
					liveText,
					tc.priorIntent,
					false,
					make([]byte, 64),
					sttShadowMinAudioB,
				)

				select {
				case <-verifyDone:
				case <-time.After(2 * time.Second):
					t.Fatal("timed out waiting for shadow verifyFn")
				}
				time.Sleep(50 * time.Millisecond)

				select {
				case ev := <-correctedCh:
					t.Fatalf("expected KEEP_LIVE with zero stt_corrected broadcast, got %+v", ev)
				default:
				}
				if compareCalled.Load() != 0 {
					t.Fatalf(
						"expected grounded guard to short-circuit before compareFn, got %d calls",
						compareCalled.Load(),
					)
				}
				dirs := inbox.Drain()
				if len(dirs) != 1 || dirs[0].CleanGoalText != liveText {
					t.Fatalf("expected liveText %q untouched in inbox, got %+v", liveText, dirs)
				}
				if got := hub.currentUserIntent(); got != tc.priorIntent+" "+liveText {
					t.Fatalf("expected UserIntent untouched, got %q", got)
				}
			})
		}
	})

	t.Run("append_still_corrects_genuine_ungrounded_mishear", func(t *testing.T) {
		t.Parallel()
		hub, _, _, _ := newTestServer(t)
		hub.sessionCtx.UpdateWorkspace("Google Chrome", "com.google.Chrome", "acmetool.com", false)
		hub.sessionCtx.UpdateWindowTitle("AcmeTool Workspace")

		inbox := live.NewTurnInbox(true)
		lease, _ := hub.BeginTurn(1, "check my tools", context.Background(), 5*time.Second, true, nil)
		defer hub.releaseFastHandsLease(lease)

		liveText := "open acmo tool"
		hub.setUserIntent("check my tools " + liveText)
		entryID, ok := inbox.Append(liveText, live.AppendDirectiveOptions{})
		if !ok {
			t.Fatal("inbox.Append failed")
		}

		hub.sttShadowMu.Lock()
		hub.sttShadowVerifyFn = func(_ context.Context, _ []byte, _ string, _ []string) (sttShadowVerdict, error) {
			return sttShadowVerdict{Verdict: "CORRECT", Text: "open AcmeTool"}, nil
		}
		hub.sttShadowCompareFn = func(_ context.Context, _, _ string, _ []string, _ bool) (sttShadowCorrectionAction, bool) {
			return sttShadowActionPatchInPlace, true
		}
		hub.sttShadowMu.Unlock()

		hub.launchAsyncAppendSTTShadow(
			1,
			hub.CurrentGen(),
			inbox,
			entryID,
			liveText,
			"check my tools",
			false,
			make([]byte, 64),
			sttShadowMinAudioB,
		)

		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if strings.Contains(hub.currentUserIntent(), "open AcmeTool") {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if got := hub.currentUserIntent(); got != "check my tools open AcmeTool" {
			t.Fatalf("expected genuine mishear to CORRECT UserIntent, got %q", got)
		}
		dirs := inbox.Drain()
		if len(dirs) != 1 || dirs[0].CleanGoalText != "open AcmeTool" {
			t.Fatalf("expected inbox entry corrected to 'open AcmeTool', got %+v", dirs)
		}
	})
}

func TestExtractDynamicScreenVocabularyAXProperNounsPrivacyAndCap(t *testing.T) {
	t.Parallel()

	// 1. Visible AX links/labels like "Puter — Music Studio" and "MuseScore" are extracted cleanly,
	// with generic AX roles excluded and secrets scrubbed.
	vocab := extractDynamicScreenVocabulary(live.SessionContextSnapshot{
		ActiveApp:    "Google Chrome",
		URLHost:      "puter.com",
		ActiveWindow: "Puter — Desktop",
		AXControlsSummary: `[#1 link "Puter — Music Studio" (220,310)] ` +
			`[#2 Button "MuseScore" (220,360) layer=window] ` +
			`[#3 TextField "sk-secretkey1234567890abcdef" (220,410)] ` +
			`[#4 TextField "Bearer eyJhbGciOiJIUzI1NiJ9.payload123" (220,450)] ` +
			`[#5 TextField "alice@private.example.com" (220,490)]`,
	})
	hasExact := func(want string) bool {
		for _, tok := range vocab {
			if tok == want {
				return true
			}
		}
		return false
	}
	for _, want := range []string{"Puter", "Music Studio", "MuseScore"} {
		if !hasExact(want) {
			t.Fatalf("expected %q in extractDynamicScreenVocabulary output, got %v", want, vocab)
		}
	}
	joinedLow := strings.ToLower(strings.Join(vocab, " "))
	for _, forbidden := range []string{"sk-secretkey", "eyjhbg", "alice@private", "redacted", "textfield", "layer=window"} {
		if strings.Contains(joinedLow, forbidden) {
			t.Fatalf("forbidden secret/noise %q leaked into screen vocab: %v", forbidden, vocab)
		}
	}

	// 2. PrivacyPaused states MUST return empty vocabulary.
	for _, tc := range []struct {
		name string
		snap live.SessionContextSnapshot
	}{
		{"denylisted", live.SessionContextSnapshot{ActiveApp: "1Password", AXControlsSummary: `[#1 link "Puter — Music Studio" (10,10)]`, Denylisted: true}},
		{"secure_input", live.SessionContextSnapshot{ActiveApp: "Chrome", AXControlsSummary: `[#1 link "Puter — Music Studio" (10,10)]`, SecureInput: true}},
		{"screen_locked", live.SessionContextSnapshot{ActiveApp: "Chrome", AXControlsSummary: `[#1 link "Puter — Music Studio" (10,10)]`, ScreenLocked: true}},
	} {
		if got := extractDynamicScreenVocabulary(tc.snap); len(got) != 0 {
			t.Fatalf("%s: expected empty screen vocab while privacy paused, got %v", tc.name, got)
		}
	}

	// 3. Total screen terms are capped cleanly at <= 60.
	var hugeAX strings.Builder
	for i := 1; i <= 100; i++ {
		fmt.Fprintf(&hugeAX, "[#%d link \"StudioApp%d Track%d\" (10,10)] ", i, i, i)
	}
	capped := extractDynamicScreenVocabulary(live.SessionContextSnapshot{
		ActiveApp:         "Google Chrome",
		AXControlsSummary: hugeAX.String(),
	})
	if len(capped) != 60 {
		t.Fatalf("expected dynamic screen vocab capped cleanly at 60 terms, got %d (%v)", len(capped), capped)
	}

	// 4. Hub sttCombinedCustomVocabulary prioritizes visible AX screen terms and returns nil when privacy paused.
	hub, _, _, _ := newTestServer(t)
	hub.sessionCtx.UpdateWorkspace("Google Chrome", "com.google.Chrome", "puter.com", false)
	hub.sessionCtx.UpdateAXControls(`[#1 link "Puter — Music Studio" (220,310)] [#2 link "MuseScore" (220,360)]`, "")
	combined := hub.sttCombinedCustomVocabulary()
	joinedCombined := strings.Join(combined, "|")
	for _, want := range []string{"Puter", "Music Studio", "MuseScore"} {
		if !strings.Contains(joinedCombined, want) {
			t.Fatalf("expected %q in sttCombinedCustomVocabulary(), got %v", want, combined)
		}
	}
	hub.sessionCtx.UpdateWorkspace("1Password", "com.1password.1password", "", true)
	if pausedVocab := hub.sttCombinedCustomVocabulary(); len(pausedVocab) != 0 {
		t.Fatalf("expected nil sttCombinedCustomVocabulary() while PrivacyPaused, got %v", pausedVocab)
	}
}
