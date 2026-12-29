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
	"errors"
	"fmt"
	"image/jpeg"
	"iter"
	"log"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"

	"github.com/google/adk-recipes/core/go/computer-use/internal/vision"
)

const (
	defaultLiveLanguageCode          = "en-US"
	defaultSilenceMs                 = int32(550)
	minVADSilenceMs                  = int32(200)
	maxVADSilenceMs                  = int32(2000)
	transcribeLivePrefixPaddingMs    = int32(200)
	transcribeLiveDefaultSilenceMs   = int32(500)
	defaultReconnectBackoff          = 250 * time.Millisecond
	maxReconnectBackoff              = 3 * time.Second
	defaultMaxReconnects             = 5
	defaultHealthyFastReconnectAge   = 3 * time.Second
	defaultLiveConnectTimeout        = 5 * time.Second
	defaultReconnectAudioBufferBytes = 80 * 1024 // ~2.5s of 16 kHz mono 16-bit PCM (32 KB/s)
	defaultReconnectAudioMaxAge      = 2500 * time.Millisecond
	defaultMaxAudioBacklogBytes      = 64 * 1024 // ~2s of 16 kHz mono 16-bit PCM (32 KB/s)
	defaultMaxAudioBacklogChunks     = 32
	defaultMaxAudioChunkAge          = 1500 * time.Millisecond
	defaultGoAwayFallbackDelay       = 2 * time.Second
	defaultHealthyConnResetWindow    = 30 * time.Second
	// transcribeLiveRefreshInterval proactively rotates gemini-transcribe-live-1
	// sessions on idle before the 10-minute continuous streaming limit and refreshes
	// dynamic screen customVocabulary.
	transcribeLiveRefreshInterval    = 8*time.Minute + 30*time.Second
	transcribeLiveRenewRetryInterval = 2 * time.Second

	inlineToolFrameMaxW     = 768
	inlineToolFrameMaxH     = 480
	inlineToolFrameQuality  = 60
	inlineToolFrameMaxBytes = 35 * 1024
)

// IsTranscribeLiveModel reports whether modelName is a dedicated Gemini
// streaming speech-to-text model (e.g. gemini-transcribe-live-1).
func IsTranscribeLiveModel(modelName string) bool {
	low := strings.ToLower(strings.TrimSpace(modelName))
	if idx := strings.LastIndex(low, "/"); idx >= 0 {
		low = low[idx+1:]
	}
	return strings.Contains(low, "transcribe-live")
}

// IsMalformedInterimTranscript reports whether a raw InterimInputTranscription
// hypothesis contains structural non-speech markdown/LaTeX/multi-line artifacts
// (e.g. model CoT leakage during quiet pauses) that genuine human ASR never emits.
func IsMalformedInterimTranscript(txt string) bool {
	if txt == "" {
		return false
	}
	if strings.ContainsAny(txt, "\n\r") {
		return true
	}
	trimmed := strings.TrimSpace(txt)
	if strings.HasPrefix(trimmed, "* ") || strings.HasPrefix(trimmed, "*\t") ||
		strings.HasPrefix(trimmed, "**") || strings.HasPrefix(trimmed, "#") ||
		strings.HasPrefix(trimmed, "- ") ||
		(strings.HasPrefix(trimmed, "*") && strings.HasSuffix(trimmed, "*") && len(trimmed) > 2) {
		return true
	}
	if strings.Contains(trimmed, "**") || strings.Contains(trimmed, "*   ") ||
		strings.Contains(trimmed, "* *") || strings.Contains(trimmed, " -> ") {
		return true
	}
	// Count only '$' NOT immediately followed by an ASCII digit so spoken
	// currency ("Change the price from $10 to $20.") passes while LaTeX math
	// ("$N^2 = 1,000,000$", "$DP$") is rejected.
	mathDollars := 0
	for i := 0; i < len(trimmed); i++ {
		if trimmed[i] == '$' {
			if i+1 < len(trimmed) && trimmed[i+1] >= '0' && trimmed[i+1] <= '9' {
				continue
			}
			mathDollars++
		}
	}
	if mathDollars >= 2 {
		return true
	}
	// Structural TeX macro rule: backslash followed by 2+ lowercase ASCII letters
	// (e.g. \frac, \text, \pmod, \max, \approx) — zero hardcoded macro table.
	for i := 0; i+2 < len(trimmed); i++ {
		if trimmed[i] == '\\' &&
			trimmed[i+1] >= 'a' && trimmed[i+1] <= 'z' &&
			trimmed[i+2] >= 'a' && trimmed[i+2] <= 'z' {
			return true
		}
	}
	return false
}

// audioStreamEndSignal is a package-internal RealtimeInput marker forwarded
// through ADK Runner's unexported runnerLiveSession wrapper so mute and idle
// auto-mute send AudioStreamEnd=true rather than illegal ActivityEnd frames.
type audioStreamEndSignal struct{}

func goAwaySafetyDelay(timeLeft time.Duration) time.Duration {
	if timeLeft <= 0 {
		return defaultGoAwayFallbackDelay
	}
	margin := min(time.Second, timeLeft/4)
	d := timeLeft - margin
	if d <= 0 {
		return timeLeft / 2
	}
	return d
}

func audioPayloadBytes(req agent.LiveRequest) int {
	if req.RealtimeInput == nil {
		return 0
	}
	b, ok := req.RealtimeInput.(*genai.Blob)
	if !ok || b == nil || len(b.Data) == 0 {
		return 0
	}
	mime := strings.ToLower(strings.TrimSpace(b.MIMEType))
	if !strings.HasPrefix(mime, "audio/") {
		return 0
	}
	return len(b.Data)
}

// sdkLiveConn abstracts *genai.Session so computerUseLiveAgent can be unit-tested
// without live network calls while production connects directly through genai.
type sdkLiveConn interface {
	SendRealtimeInput(input genai.LiveRealtimeInput) error
	Receive() (*genai.LiveServerMessage, error)
	Close() error
}

type liveConnectFunc func(ctx context.Context, modelName string, cfg *genai.LiveConnectConfig) (sdkLiveConn, error)

// ErrLiveIdleInactivity indicates Gemini Live closed an idle WebSocket due to
// client inactivity (e.g. websocket close 1008 policy violation after ~15 min idle).
var ErrLiveIdleInactivity = errors.New("live session closed due to client inactivity")

// IsIdleInactivityError reports whether err was caused by a benign server-side
// Gemini Live client-inactivity timeout.
func IsIdleInactivityError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrLiveIdleInactivity) {
		return true
	}
	low := strings.ToLower(err.Error())
	return strings.Contains(low, "client inactivity") ||
		(strings.Contains(low, "1008") && strings.Contains(low, "inactivity"))
}

// LiveAgentConfig configures the ears-only computerUseLiveAgent.
type LiveAgentConfig struct {
	ModelName                string
	ClientConfig             *genai.ClientConfig
	CustomVocabularyProvider func() []string
	IsMuted                  func() bool
	OnInterrupted            func()
	OnReconnecting           func()
	OnReconnect              func(resumed bool)

	// Optional test / tuning hooks.
	connectFn                 liveConnectFunc
	connectTimeout            time.Duration
	reconnectBackoff          time.Duration
	maxReconnects             int
	maxAudioBacklogBytes      int
	maxAudioBacklogChunks     int
	maxAudioChunkAge          time.Duration
	healthyConnResetWindow    time.Duration
	healthyFastReconnectAge   time.Duration
	reconnectAudioBufferBytes int
	reconnectAudioMaxAge      time.Duration
	clock                     func() time.Time
}

// computerUseLiveAgent is an ears-only Gemini Transcribe Live ADK agent
// implementing Runner.RunLive for gemini-transcribe-live-1 on top of public
// google.golang.org/adk/v2.
type computerUseLiveAgent struct {
	agent.Agent

	cfg        LiveAgentConfig
	activeSess atomic.Pointer[computerUseLiveSession]

	clientMu sync.Mutex
	client   *genai.Client
}

func newComputerUseLiveAgent(cfg LiveAgentConfig) (*computerUseLiveAgent, error) {
	base, err := agent.New(agent.Config{
		Name:        "computer_use",
		Description: "ADK Computer Use ears-only voice listener.",
	})
	if err != nil {
		return nil, fmt.Errorf("create base ADK agent: %w", err)
	}
	return &computerUseLiveAgent{
		Agent: base,
		cfg:   cfg,
	}, nil
}

// FindAgent ensures ADK Runner resolves "computer_use" back to *computerUseLiveAgent
// rather than the embedded base agent.
func (a *computerUseLiveAgent) FindAgent(name string) agent.Agent {
	if a.Name() == name {
		return a
	}
	return a.FindSubAgent(name)
}

func resolveVADSilenceMs() int32 {
	raw := strings.TrimSpace(os.Getenv("ADK_COMPUTER_USE_VAD_SILENCE_MS"))
	if raw == "" {
		return defaultSilenceMs
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v <= 0 {
		return defaultSilenceMs
	}
	ms := int32(v)
	if ms < minVADSilenceMs {
		return minVADSilenceMs
	}
	if ms > maxVADSilenceMs {
		return maxVADSilenceMs
	}
	return ms
}

// ResolveSTTLanguageCodes returns the BCP-47 language hints for Gemini
// Transcribe 1 and Gemini Transcribe Live 1 from ADK_COMPUTER_USE_STT_LANGUAGES
// (default ["en-US", "en-GB"]; set "auto" for automatic 85+ language detection,
// or a comma-separated list like "en-US,es-ES" for multi-language code-switching).
func ResolveSTTLanguageCodes() []string {
	raw := strings.TrimSpace(os.Getenv("ADK_COMPUTER_USE_STT_LANGUAGES"))
	if raw == "" {
		return []string{"en-US", "en-GB"}
	}
	if strings.EqualFold(raw, "auto") {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	seen := make(map[string]struct{}, len(parts))
	for _, p := range parts {
		code := strings.TrimSpace(p)
		if code == "" {
			continue
		}
		key := strings.ToLower(code)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, code)
	}
	if len(out) == 0 {
		return []string{"en-US", "en-GB"}
	}
	return out
}

func (a *computerUseLiveAgent) buildConnectConfig(resumeHandle string) *genai.LiveConnectConfig {
	var customVocab []string
	if a.cfg.CustomVocabularyProvider != nil {
		customVocab = a.cfg.CustomVocabularyProvider()
	}
	silenceMs := transcribeLiveDefaultSilenceMs
	if strings.TrimSpace(os.Getenv("ADK_COMPUTER_USE_VAD_SILENCE_MS")) != "" {
		silenceMs = resolveVADSilenceMs()
	}
	return &genai.LiveConnectConfig{
		ResponseModalities: []genai.Modality{genai.ModalityText},
		InputAudioTranscription: &genai.AudioTranscriptionConfig{
			LanguageCodes:    ResolveSTTLanguageCodes(),
			CustomVocabulary: customVocab,
			Mode:             genai.AudioTranscriptionConfigModeVerbatim,
		},
		RealtimeInputConfig: &genai.RealtimeInputConfig{
			AutomaticActivityDetection: &genai.AutomaticActivityDetection{
				StartOfSpeechSensitivity: genai.StartSensitivityLow,
				EndOfSpeechSensitivity:   genai.EndSensitivityHigh,
				SilenceDurationMs:        genai.Ptr[int32](silenceMs),
				PrefixPaddingMs:          genai.Ptr[int32](transcribeLivePrefixPaddingMs),
			},
		},
		SessionResumption: &genai.SessionResumptionConfig{
			Handle:      resumeHandle,
			Transparent: a.cfg.ClientConfig != nil && a.cfg.ClientConfig.Backend == genai.BackendVertexAI,
		},
	}
}

func (a *computerUseLiveAgent) connect(ctx context.Context, resumeHandle string) (sdkLiveConn, error) {
	connectCfg := a.buildConnectConfig(resumeHandle)
	if a.cfg.connectFn != nil {
		return a.cfg.connectFn(ctx, a.cfg.ModelName, connectCfg)
	}
	client, err := a.getClient(ctx)
	if err != nil {
		return nil, err
	}
	return client.Live.Connect(ctx, a.cfg.ModelName, connectCfg)
}

func (a *computerUseLiveAgent) connectWithTimeout(ctx context.Context, resumeHandle string) (sdkLiveConn, error) {
	timeout := a.cfg.connectTimeout
	if timeout <= 0 {
		timeout = defaultLiveConnectTimeout
	}
	dialCtx, dialCancel := context.WithTimeout(ctx, timeout)
	defer dialCancel()

	type dialResult struct {
		conn sdkLiveConn
		err  error
	}
	ch := make(chan dialResult, 1)
	go func() {
		c, err := a.connect(dialCtx, resumeHandle)
		ch <- dialResult{conn: c, err: err}
	}()

	select {
	case res := <-ch:
		return res.conn, res.err
	case <-dialCtx.Done():
		// Close any late-completing connection cleanly if genai.Live.Connect ignores ctx.
		go func() {
			if res := <-ch; res.conn != nil {
				_ = res.conn.Close()
			}
		}()
		return nil, fmt.Errorf("live connect timed out after %s: %w", timeout, dialCtx.Err())
	}
}

func (a *computerUseLiveAgent) getClient(ctx context.Context) (*genai.Client, error) {
	a.clientMu.Lock()
	defer a.clientMu.Unlock()
	if a.client != nil {
		return a.client, nil
	}
	client, err := NewGenAIClient(ctx, a.cfg.ClientConfig)
	if err != nil {
		return nil, fmt.Errorf("create genai client: %w", err)
	}
	a.client = client
	return client, nil
}

// IsInTurn reports whether the active Gemini Transcribe Live session currently
// has user speech activity in flight.
func (a *computerUseLiveAgent) IsInTurn() bool {
	if a == nil {
		return false
	}
	ls := a.activeSess.Load()
	if ls == nil || ls.closed.Load() {
		return false
	}
	return ls.IsInTurn()
}

// IsIdle reports whether the active Gemini Transcribe Live session has no
// in-flight user speech activity.
func (a *computerUseLiveAgent) IsIdle() bool {
	return !a.IsInTurn()
}

// compactInlineToolJPEG ensures inline post-action JPEGs attached to
// FunctionResponse.Parts fit within 768x480 Q60 (~25 KB) for fast upload and
// low vision-token encode latency. Already-compact frames (<=768x480 and <=35 KB)
// are returned untouched; undecodable inputs safely fall back to jpegBytes.
func compactInlineToolJPEG(jpegBytes []byte, decoded *vision.DecodedFrame) []byte {
	if len(jpegBytes) == 0 {
		return nil
	}
	tooBigDims := false
	if w, h, ok := decoded.CachedBounds(); ok {
		tooBigDims = w > inlineToolFrameMaxW || h > inlineToolFrameMaxH
	} else if cfg, err := jpeg.DecodeConfig(bytes.NewReader(jpegBytes)); err == nil {
		tooBigDims = cfg.Width > inlineToolFrameMaxW || cfg.Height > inlineToolFrameMaxH
	}
	tooBigBytes := len(jpegBytes) > inlineToolFrameMaxBytes
	if !tooBigDims && !tooBigBytes {
		return jpegBytes
	}
	var (
		small []byte
		err   error
	)
	if decoded != nil {
		small, err = decoded.Downscale(inlineToolFrameMaxW, inlineToolFrameMaxH, inlineToolFrameQuality)
	} else {
		small, err = vision.DownscaleJPEG(jpegBytes, inlineToolFrameMaxW, inlineToolFrameMaxH, inlineToolFrameQuality)
	}
	if err != nil || len(small) == 0 {
		return jpegBytes
	}
	if !tooBigDims && len(small) >= len(jpegBytes) {
		return jpegBytes
	}
	return small
}

// RunLive implements the ADK Runner liveAgent interface for ears-only
// streaming transcription.
func (a *computerUseLiveAgent) RunLive(
	ictx agent.InvocationContext,
) (agent.LiveSession, iter.Seq2[*session.Event, error], error) {
	sessCtx, sessCancel := context.WithCancel(ictx)
	initialConn, err := a.connectWithTimeout(sessCtx, "")
	if err != nil {
		sessCancel()
		return nil, nil, fmt.Errorf("connect Gemini Live %q: %w", a.cfg.ModelName, err)
	}

	ls := &computerUseLiveSession{
		conn:                  initialConn,
		cancel:                sessCancel,
		maxAudioBacklogBytes:  a.cfg.maxAudioBacklogBytes,
		maxAudioBacklogChunks: a.cfg.maxAudioBacklogChunks,
		maxAudioChunkAge:      a.cfg.maxAudioChunkAge,
		isMutedFn:             a.cfg.IsMuted,
		maxReconnAudioBytes:   a.cfg.reconnectAudioBufferBytes,
		maxReconnAudioAge:     a.cfg.reconnectAudioMaxAge,
		clock:                 a.cfg.clock,
	}
	a.activeSess.Store(ls)
	initialConnectedAt := ls.now()

	backoffBase := a.cfg.reconnectBackoff
	if backoffBase <= 0 {
		backoffBase = defaultReconnectBackoff
	}
	maxRetries := a.cfg.maxReconnects
	if maxRetries == 0 {
		maxRetries = defaultMaxReconnects
	}

	events := func(yield func(*session.Event, error) bool) {
		watchDone := make(chan struct{})
		go func() {
			select {
			case <-sessCtx.Done():
				ls.closeActiveConn()
			case <-watchDone:
			}
		}()

		type connRecv struct {
			msg *genai.LiveServerMessage
			err error
		}
		startRecv := func(conn sdkLiveConn) (<-chan connRecv, context.CancelFunc) {
			cctx, ccancel := context.WithCancel(sessCtx)
			ch := make(chan connRecv)
			go func() {
				defer close(ch)
				for {
					msg, rerr := conn.Receive()
					select {
					case ch <- connRecv{msg: msg, err: rerr}:
					case <-cctx.Done():
						return
					}
					if rerr != nil {
						return
					}
				}
			}()
			return ch, ccancel
		}

		healthyResetWin := a.cfg.healthyConnResetWindow
		if healthyResetWin <= 0 {
			healthyResetWin = defaultHealthyConnResetWindow
		}
		healthyFastAge := a.cfg.healthyFastReconnectAge
		if healthyFastAge <= 0 {
			healthyFastAge = defaultHealthyFastReconnectAge
		}

		var (
			resumeHandle        string
			consecutiveFailures int
			connectedAt         = initialConnectedAt
			curConn             = initialConn
			recvCh, recvCancel  = startRecv(initialConn)

			renewPending    bool
			goAwayTimer     *time.Timer
			goAwayDeadlineC <-chan time.Time
			renewRetryTimer *time.Timer
			renewRetryC     <-chan time.Time
			lastInterimText string
		)

		stopGoAwayTimer := func() {
			if goAwayTimer != nil {
				if !goAwayTimer.Stop() {
					select {
					case <-goAwayTimer.C:
					default:
					}
				}
				goAwayTimer = nil
			}
			goAwayDeadlineC = nil
		}

		stopRenewRetryTimer := func() {
			if renewRetryTimer != nil {
				if !renewRetryTimer.Stop() {
					select {
					case <-renewRetryTimer.C:
					default:
					}
				}
				renewRetryTimer = nil
			}
			renewRetryC = nil
		}

		armRenewRetryTimer := func() {
			stopRenewRetryTimer()
			renewRetryTimer = time.NewTimer(transcribeLiveRenewRetryInterval)
			renewRetryC = renewRetryTimer.C
		}

		armGoAwayTimer := func(timeLeft time.Duration) {
			delay := goAwaySafetyDelay(timeLeft)
			stopGoAwayTimer()
			goAwayTimer = time.NewTimer(delay)
			goAwayDeadlineC = goAwayTimer.C
		}

		refreshTicker := time.NewTicker(transcribeLiveRefreshInterval)
		refreshC := refreshTicker.C

		defer func() {
			refreshTicker.Stop()
			stopGoAwayTimer()
			stopRenewRetryTimer()
			if recvCancel != nil {
				recvCancel()
			}
			a.activeSess.CompareAndSwap(ls, nil)
			_ = ls.Close()
			close(watchDone)
		}()

		reconnect := func(keepOldConn, zeroFirstBackoff, skipFirstFailureCount bool) (sdkLiveConn, error) {
			oldConn := curConn
			oldCancel := recvCancel
			if !keepOldConn {
				if oldCancel != nil {
					oldCancel()
					oldCancel = nil
				}
				willRetry := maxRetries >= 0 && (skipFirstFailureCount || consecutiveFailures < maxRetries)
				if willRetry {
					ls.reconnecting.Store(true)
				}
				ls.clearConn(oldConn)
				oldConn = nil
				curConn = nil
				if willRetry && a.cfg.OnReconnecting != nil {
					a.cfg.OnReconnecting()
				}
			}

			backoff := backoffBase
			for {
				if ls.closed.Load() || sessCtx.Err() != nil {
					ls.finishReconnectingDropAudio()
					if oldCancel != nil {
						oldCancel()
					}
					if oldConn != nil {
						ls.clearConn(oldConn)
					}
					return nil, sessCtx.Err()
				}
				if !skipFirstFailureCount {
					consecutiveFailures++
					if maxRetries < 0 || consecutiveFailures > maxRetries {
						ls.finishReconnectingDropAudio()
						if oldCancel != nil {
							oldCancel()
						}
						if oldConn != nil {
							ls.clearConn(oldConn)
						}
						return nil, errors.New("live session reconnect limit exceeded")
					}
				}
				if !zeroFirstBackoff {
					timer := time.NewTimer(backoff)
					select {
					case <-sessCtx.Done():
						timer.Stop()
						ls.finishReconnectingDropAudio()
						if oldCancel != nil {
							oldCancel()
						}
						if oldConn != nil {
							ls.clearConn(oldConn)
						}
						return nil, sessCtx.Err()
					case <-timer.C:
					}
					backoff *= 2
					if backoff > maxReconnectBackoff {
						backoff = maxReconnectBackoff
					}
				}
				zeroFirstBackoff = false
				skipFirstFailureCount = false

				usedHandle := resumeHandle
				nextConn, connErr := a.connectWithTimeout(sessCtx, usedHandle)
				if connErr != nil {
					resumeHandle = ""
					if maxRetries < 0 {
						ls.finishReconnectingDropAudio()
						if oldCancel != nil {
							oldCancel()
						}
						if oldConn != nil {
							ls.clearConn(oldConn)
						}
						return nil, connErr
					}
					continue
				}
				if !ls.setConnAndReplay(nextConn) {
					_ = nextConn.Close()
					if oldCancel != nil {
						oldCancel()
					}
					if oldConn != nil {
						_ = oldConn.Close()
					}
					return nil, context.Canceled
				}
				if oldCancel != nil {
					oldCancel()
				}
				if oldConn != nil && oldConn != nextConn {
					_ = oldConn.Close()
				}
				if a.cfg.OnReconnect != nil {
					a.cfg.OnReconnect(usedHandle != "")
				}
				connectedAt = ls.now()
				return nextConn, nil
			}
		}

		doGoAwayReconnect := func() bool {
			renewPending = false
			stopGoAwayTimer()
			stopRenewRetryTimer()
			nextConn, reconnErr := reconnect(true, true, true)
			if reconnErr != nil {
				if !ls.closed.Load() && sessCtx.Err() == nil {
					yield(nil, fmt.Errorf("live reconnect after GoAway: %w", reconnErr))
				}
				return false
			}
			ls.userSpeaking.Store(false)
			curConn = nextConn
			recvCh, recvCancel = startRecv(curConn)
			return true
		}

		for {
			if ls.closed.Load() || sessCtx.Err() != nil {
				return
			}

			var (
				msg     *genai.LiveServerMessage
				recvErr error
			)
			select {
			case <-sessCtx.Done():
				return
			case <-refreshC:
				// Proactively rotate gemini-transcribe-live-1 before its 10m
				// continuous session limit and refresh dynamic screen customVocabulary.
				resumeHandle = ""
				renewPending = true
				if ls.IsIdle() {
					if !doGoAwayReconnect() {
						return
					}
				} else {
					armRenewRetryTimer()
				}
				continue
			case <-renewRetryC:
				stopRenewRetryTimer()
				if renewPending {
					if ls.IsIdle() {
						if !doGoAwayReconnect() {
							return
						}
					} else {
						armRenewRetryTimer()
					}
				}
				continue
			case <-goAwayDeadlineC:
				if renewPending {
					if !doGoAwayReconnect() {
						return
					}
				}
				continue
			case r, ok := <-recvCh:
				if !ok {
					if ls.closed.Load() || sessCtx.Err() != nil {
						return
					}
					recvErr = errors.New("receive stream closed")
				} else {
					msg, recvErr = r.msg, r.err
				}
			}

			if recvErr != nil {
				if ls.closed.Load() || sessCtx.Err() != nil {
					return
				}
				renewPending = false
				stopGoAwayTimer()
				stopRenewRetryTimer()

				isInactivity := IsIdleInactivityError(recvErr)
				connAge := ls.now().Sub(connectedAt)
				if connAge >= healthyResetWin {
					consecutiveFailures = 0
				}
				zeroFirstBackoff := false
				skipFirstFailureCount := false
				if isInactivity {
					// Server-side 1008 inactivity close invalidates the old resume handle;
					// clear it and reconnect freshly without burning retry budget.
					resumeHandle = ""
					if maxRetries >= 0 {
						consecutiveFailures = 0
						zeroFirstBackoff = true
						skipFirstFailureCount = true
					}
					log.Printf(
						"[adk-computer-use] live session closed due to client inactivity (age=%s) — reconnecting fresh",
						connAge.Round(time.Second),
					)
				} else if connAge >= healthyFastAge && maxRetries >= 0 {
					zeroFirstBackoff = true
				}

				nextConn, reconnErr := reconnect(false, zeroFirstBackoff, skipFirstFailureCount)
				if reconnErr != nil {
					if !ls.closed.Load() && sessCtx.Err() == nil {
						if isInactivity {
							yield(nil, fmt.Errorf("%w: %v", ErrLiveIdleInactivity, recvErr))
						} else {
							yield(nil, fmt.Errorf("live receive: %w", recvErr))
						}
					}
					return
				}
				ls.userSpeaking.Store(false)
				curConn = nextConn
				recvCh, recvCancel = startRecv(curConn)
				continue
			}

			if msg == nil {
				continue
			}
			if msg.ServerContent != nil {
				consecutiveFailures = 0
			}

			if u := msg.SessionResumptionUpdate; u != nil {
				if !u.Resumable {
					resumeHandle = ""
				} else if u.NewHandle != "" {
					resumeHandle = u.NewHandle
				}
			}

			if msg.VoiceActivity != nil {
				switch msg.VoiceActivity.VoiceActivityType {
				case genai.VoiceActivityTypeActivityStart:
					ls.userSpeaking.Store(true)
				case genai.VoiceActivityTypeActivityEnd:
					ls.userSpeaking.Store(false)
				}
			}

			if sc := msg.ServerContent; sc != nil {
				if sc.Interrupted {
					ls.userSpeaking.Store(false)
					if a.cfg.OnInterrupted != nil {
						a.cfg.OnInterrupted()
					}
					ev := session.NewEvent(ictx, ictx.InvocationID())
					ev.Author = a.Name()
					ev.LLMResponse = model.LLMResponse{Interrupted: true}
					if !yield(ev, nil) {
						return
					}
				}
				// gemini-transcribe-live-1 streams full cumulative partial
				// hypotheses in InterimInputTranscription and complete finalized
				// utterances in InputTranscription (with Finished=false on the
				// wire, followed by GenerationComplete=true).
				if sc.InterimInputTranscription != nil {
					if txt := strings.TrimSpace(
						sc.InterimInputTranscription.Text,
					); txt != "" &&
						txt != lastInterimText {
						if IsMalformedInterimTranscript(txt) {
							log.Printf(
								"[adk-computer-use] transcribe_live dropped malformed interim (len=%d)",
								len(txt),
							)
						} else {
							lastInterimText = txt
							ls.userSpeaking.Store(true)
							ev := session.NewEvent(ictx, ictx.InvocationID())
							ev.Author = a.Name()
							ev.LLMResponse = model.LLMResponse{
								InputTranscription: &genai.Transcription{
									Text:     txt,
									Finished: false,
								},
								Partial: true,
							}
							if !yield(ev, nil) {
								return
							}
						}
					}
				}
				if sc.InputTranscription != nil {
					if txt := strings.TrimSpace(sc.InputTranscription.Text); txt != "" {
						lastInterimText = ""
						ls.userSpeaking.Store(false)
						ev := session.NewEvent(ictx, ictx.InvocationID())
						ev.Author = a.Name()
						ev.LLMResponse = model.LLMResponse{
							InputTranscription: &genai.Transcription{
								Text:         txt,
								Finished:     true,
								LanguageCode: sc.InputTranscription.LanguageCode,
							},
							Partial: false,
						}
						if msg.UsageMetadata != nil {
							ev.UsageMetadata = convertLiveUsageMetadata(msg.UsageMetadata)
						}
						if !yield(ev, nil) {
							return
						}
					}
				}
			}

			if msg.GoAway != nil {
				renewPending = true
				if ls.IsIdle() {
					if !doGoAwayReconnect() {
						return
					}
					continue
				}
				armGoAwayTimer(msg.GoAway.TimeLeft)
			} else if renewPending && ls.IsIdle() {
				if !doGoAwayReconnect() {
					return
				}
			}
		}
	}

	return ls, events, nil
}

func convertLiveUsageMetadata(u *genai.UsageMetadata) *genai.GenerateContentResponseUsageMetadata {
	if u == nil {
		return nil
	}
	return &genai.GenerateContentResponseUsageMetadata{
		PromptTokenCount:           u.PromptTokenCount,
		CachedContentTokenCount:    u.CachedContentTokenCount,
		CandidatesTokenCount:       u.ResponseTokenCount,
		TotalTokenCount:            u.TotalTokenCount,
		ThoughtsTokenCount:         u.ThoughtsTokenCount,
		ToolUsePromptTokenCount:    u.ToolUsePromptTokenCount,
		PromptTokensDetails:        u.PromptTokensDetails,
		CacheTokensDetails:         u.CacheTokensDetails,
		CandidatesTokensDetails:    u.ResponseTokensDetails,
		ToolUsePromptTokensDetails: u.ToolUsePromptTokensDetails,
		TrafficType:                u.TrafficType,
	}
}

type reconnectAudioChunk struct {
	data       []byte
	mimeType   string
	enqueuedAt time.Time
}

// computerUseLiveSession implements agent.LiveSession with mutex-serialized audio
// writes over the underlying genai live connection. connMu is decoupled from
// sendMu so Close / closeActiveConn / clearConn close the socket immediately
// without blocking behind a stalled Send.
type computerUseLiveSession struct {
	cancel context.CancelFunc
	closed atomic.Bool

	connMu       sync.RWMutex
	conn         sdkLiveConn
	reconnecting atomic.Bool

	sendMu sync.Mutex

	isMutedFn           func() bool
	reconnAudioMu       sync.Mutex
	reconnAudioBuf      []reconnectAudioChunk
	reconnAudioBytes    int
	maxReconnAudioBytes int
	maxReconnAudioAge   time.Duration

	userSpeaking atomic.Bool

	maxAudioBacklogBytes  int
	maxAudioBacklogChunks int
	maxAudioChunkAge      time.Duration
	pendingAudioBytes     atomic.Int64
	pendingAudioChunks    atomic.Int64
	droppedAudioChunks    atomic.Int64

	clock func() time.Time
}

func (s *computerUseLiveSession) now() time.Time {
	if s.clock != nil {
		return s.clock()
	}
	return time.Now()
}

func (s *computerUseLiveSession) activeConn() sdkLiveConn {
	s.connMu.RLock()
	c := s.conn
	s.connMu.RUnlock()
	return c
}

// IsInTurn reports whether user speech activity is currently in flight.
func (s *computerUseLiveSession) IsInTurn() bool {
	return s.userSpeaking.Load()
}

// IsIdle reports whether no user speech activity is currently active.
func (s *computerUseLiveSession) IsIdle() bool {
	return !s.IsInTurn()
}

// DroppedAudioChunks returns the number of stale uplink audio chunks dropped by
// the backlog guard.
func (s *computerUseLiveSession) DroppedAudioChunks() int64 {
	return s.droppedAudioChunks.Load()
}

// SendAudioStreamEnd signals end-of-microphone audio stream to Gemini Live
// when AutomaticActivityDetection is enabled.
func (s *computerUseLiveSession) SendAudioStreamEnd() error {
	s.sendMu.Lock()
	defer s.sendMu.Unlock()

	c := s.activeConn()
	if s.closed.Load() {
		return errors.New("live session is closed")
	}
	if c == nil {
		if s.reconnecting.Load() {
			s.clearReconnectAudioBuffer()
			return nil
		}
		return errors.New("live session is closed")
	}
	return c.SendRealtimeInput(genai.LiveRealtimeInput{AudioStreamEnd: true})
}

// Send forwards realtime PCM audio blobs and audioStreamEndSignal to the
// ears-only Gemini Transcribe Live connection. Non-audio payloads are ignored.
func (s *computerUseLiveSession) Send(req agent.LiveRequest) error {
	if req.RealtimeInput == nil {
		return nil
	}

	// Bound uplink audio backlog on a slow connection: dropping stale buffered
	// speech avoids acting on seconds-old audio.
	audioBytes := audioPayloadBytes(req)
	var enqueuedAt time.Time
	if audioBytes > 0 {
		maxBytes := s.maxAudioBacklogBytes
		if maxBytes <= 0 {
			maxBytes = defaultMaxAudioBacklogBytes
		}
		maxChunks := s.maxAudioBacklogChunks
		if maxChunks <= 0 {
			maxChunks = defaultMaxAudioBacklogChunks
		}
		queuedBytes := s.pendingAudioBytes.Add(int64(audioBytes))
		queuedChunks := s.pendingAudioChunks.Add(1)
		if queuedBytes > int64(maxBytes) || queuedChunks > int64(maxChunks) {
			s.pendingAudioBytes.Add(-int64(audioBytes))
			s.pendingAudioChunks.Add(-1)
			dropped := s.droppedAudioChunks.Add(1)
			if dropped == 1 || dropped%25 == 0 {
				log.Printf(
					"[adkcu-live] dropping stale uplink audio chunk (queued_bytes=%d queued_chunks=%d dropped=%d)",
					queuedBytes-int64(audioBytes),
					queuedChunks-1,
					dropped,
				)
			}
			return nil
		}
		enqueuedAt = time.Now()
		defer func() {
			s.pendingAudioBytes.Add(-int64(audioBytes))
			s.pendingAudioChunks.Add(-1)
		}()
	}

	s.sendMu.Lock()
	defer s.sendMu.Unlock()

	if audioBytes > 0 {
		maxAge := s.maxAudioChunkAge
		if maxAge <= 0 {
			maxAge = defaultMaxAudioChunkAge
		}
		if time.Since(enqueuedAt) > maxAge {
			dropped := s.droppedAudioChunks.Add(1)
			if dropped == 1 || dropped%25 == 0 {
				log.Printf("[adkcu-live] dropping aged uplink audio chunk (age=%s dropped=%d)",
					time.Since(enqueuedAt).Round(time.Millisecond), dropped)
			}
			return nil
		}
	}

	c := s.activeConn()
	if s.closed.Load() {
		return errors.New("live session is closed")
	}
	if c == nil {
		if s.reconnecting.Load() {
			switch v := req.RealtimeInput.(type) {
			case audioStreamEndSignal:
				s.clearReconnectAudioBuffer()
				return nil
			case *genai.Blob:
				if v != nil && len(v.Data) > 0 &&
					strings.HasPrefix(strings.ToLower(strings.TrimSpace(v.MIMEType)), "audio/") {
					if s.isMutedFn == nil || !s.isMutedFn() {
						s.bufferReconnectAudio(v.Data, v.MIMEType)
					}
					return nil
				}
			}
		}
		return errors.New("live session is closed")
	}

	// gemini-transcribe-live-1 accepts ONLY audio/pcm blobs and AudioStreamEnd.
	switch v := req.RealtimeInput.(type) {
	case audioStreamEndSignal:
		return c.SendRealtimeInput(genai.LiveRealtimeInput{AudioStreamEnd: true})
	case *genai.Blob:
		if v != nil && len(v.Data) > 0 && strings.HasPrefix(strings.ToLower(strings.TrimSpace(v.MIMEType)), "audio/") {
			return c.SendRealtimeInput(genai.LiveRealtimeInput{Audio: v})
		}
	}
	return nil
}

func (s *computerUseLiveSession) clearConn(old sdkLiveConn) {
	s.connMu.Lock()
	if s.conn == old {
		s.conn = nil
	}
	s.connMu.Unlock()
	if old != nil {
		_ = old.Close()
	}
}

func (s *computerUseLiveSession) bufferReconnectAudio(data []byte, mimeType string) {
	if len(data) == 0 || s.closed.Load() {
		return
	}
	maxBytes := s.maxReconnAudioBytes
	if maxBytes <= 0 {
		maxBytes = defaultReconnectAudioBufferBytes
	}
	if len(data) > maxBytes {
		trim := maxBytes &^ 1 // keep 16-bit PCM sample alignment
		if trim == 0 {
			return
		}
		data = data[len(data)-trim:]
	}
	cp := make([]byte, len(data))
	copy(cp, data)
	now := s.now()

	s.reconnAudioMu.Lock()
	defer s.reconnAudioMu.Unlock()
	if s.closed.Load() {
		return
	}
	s.reconnAudioBuf = append(s.reconnAudioBuf, reconnectAudioChunk{
		data:       cp,
		mimeType:   mimeType,
		enqueuedAt: now,
	})
	s.reconnAudioBytes += len(cp)
	dropCount := 0
	for s.reconnAudioBytes > maxBytes && dropCount < len(s.reconnAudioBuf) {
		s.reconnAudioBytes -= len(s.reconnAudioBuf[dropCount].data)
		s.reconnAudioBuf[dropCount] = reconnectAudioChunk{}
		dropCount++
	}
	if dropCount > 0 {
		rem := len(s.reconnAudioBuf) - dropCount
		copy(s.reconnAudioBuf, s.reconnAudioBuf[dropCount:])
		for i := rem; i < len(s.reconnAudioBuf); i++ {
			s.reconnAudioBuf[i] = reconnectAudioChunk{}
		}
		s.reconnAudioBuf = s.reconnAudioBuf[:rem]
	}
}

func (s *computerUseLiveSession) clearReconnectAudioBuffer() {
	s.reconnAudioMu.Lock()
	for i := range s.reconnAudioBuf {
		s.reconnAudioBuf[i] = reconnectAudioChunk{}
	}
	s.reconnAudioBuf = nil
	s.reconnAudioBytes = 0
	s.reconnAudioMu.Unlock()
}

func (s *computerUseLiveSession) finishReconnectingDropAudio() {
	s.reconnecting.Store(false)
	s.clearReconnectAudioBuffer()
}

func (s *computerUseLiveSession) setConnAndReplay(next sdkLiveConn) bool {
	s.sendMu.Lock()
	defer s.sendMu.Unlock()

	s.connMu.Lock()
	if s.closed.Load() {
		s.connMu.Unlock()
		s.finishReconnectingDropAudio()
		return false
	}
	s.conn = next
	s.reconnecting.Store(false)
	s.connMu.Unlock()

	s.reconnAudioMu.Lock()
	chunks := s.reconnAudioBuf
	s.reconnAudioBuf = nil
	s.reconnAudioBytes = 0
	s.reconnAudioMu.Unlock()

	if len(chunks) == 0 || s.closed.Load() || (s.isMutedFn != nil && s.isMutedFn()) {
		return true
	}

	maxAge := s.maxReconnAudioAge
	if maxAge <= 0 {
		maxAge = defaultReconnectAudioMaxAge
	}
	now := s.now()
	for _, ch := range chunks {
		if s.closed.Load() || (s.isMutedFn != nil && s.isMutedFn()) {
			break
		}
		if maxAge > 0 && now.Sub(ch.enqueuedAt) > maxAge {
			continue
		}
		if err := next.SendRealtimeInput(genai.LiveRealtimeInput{
			Audio: &genai.Blob{
				Data:     ch.data,
				MIMEType: ch.mimeType,
			},
		}); err != nil {
			break
		}
	}
	return true
}

func (s *computerUseLiveSession) closeActiveConn() {
	s.connMu.Lock()
	c := s.conn
	s.conn = nil
	s.connMu.Unlock()
	if c != nil {
		_ = c.Close()
	}
}

// Close shuts down the ears-only live session.
func (s *computerUseLiveSession) Close() error {
	alreadyClosed := s.closed.Swap(true)
	s.finishReconnectingDropAudio()
	if s.cancel != nil {
		s.cancel()
	}
	s.connMu.Lock()
	c := s.conn
	s.conn = nil
	s.connMu.Unlock()
	if alreadyClosed || c == nil {
		return nil
	}
	return c.Close()
}
