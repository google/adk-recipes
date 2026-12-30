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
	"errors"
	"fmt"
	"iter"
	"log"
	"math"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"

	"github.com/google/adk-recipes/core/go/computer-use/internal/live"
	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/core/go/computer-use/internal/recorder"
	"github.com/google/adk-recipes/core/go/computer-use/internal/routing"
)

const (
	defaultSessionConnectTimeout = 15 * time.Second
	memoryDistillTimeout         = 4 * time.Second
)

const (
	directVoiceVADSpeechRMSThreshold = 240.0
	directVoiceVADPreRollBytes       = 9600       // 300ms leading context at 32,000 B/s
	directVoiceVADEndSilenceBytes    = 22400      // 700ms trailing silence at 32,000 B/s
	directVoiceVADMinSpeechBytes     = 6400       // >= 200ms audio
	directVoiceVADMaxUtteranceBytes  = 32000 * 15 // cap at 15s
	maxPreConnectAudioBytes          = 64000      // 2s bounded ring at 32,000 B/s
)

func (h *Hub) bufferPreConnectAudio(pcm []byte) {
	if len(pcm) == 0 {
		return
	}
	if len(pcm) > maxPreConnectAudioBytes {
		pcm = pcm[len(pcm)-maxPreConnectAudioBytes:]
		if len(pcm)%2 != 0 {
			pcm = pcm[1:]
		}
	}
	chunk := make([]byte, len(pcm))
	copy(chunk, pcm)

	h.preAudioMu.Lock()
	h.preAudioChunks = append(h.preAudioChunks, chunk)
	h.preAudioBytes += len(chunk)
	for h.preAudioBytes > maxPreConnectAudioBytes && len(h.preAudioChunks) > 0 {
		excess := h.preAudioBytes - maxPreConnectAudioBytes
		if len(h.preAudioChunks[0]) <= excess {
			h.preAudioBytes -= len(h.preAudioChunks[0])
			h.preAudioChunks = h.preAudioChunks[1:]
		} else {
			if excess%2 != 0 {
				excess++
			}
			if excess >= len(h.preAudioChunks[0]) {
				h.preAudioBytes -= len(h.preAudioChunks[0])
				h.preAudioChunks = h.preAudioChunks[1:]
			} else {
				h.preAudioChunks[0] = h.preAudioChunks[0][excess:]
				h.preAudioBytes -= excess
			}
			break
		}
	}
	h.preAudioMu.Unlock()
}

func (h *Hub) takePreConnectAudio() [][]byte {
	h.preAudioMu.Lock()
	if len(h.preAudioChunks) == 0 {
		h.preAudioMu.Unlock()
		return nil
	}
	chunks := h.preAudioChunks
	h.preAudioChunks = nil
	h.preAudioBytes = 0
	h.preAudioMu.Unlock()
	return chunks
}

func (h *Hub) hasPreConnectAudio() bool {
	h.preAudioMu.Lock()
	has := len(h.preAudioChunks) > 0
	h.preAudioMu.Unlock()
	return has
}

func (h *Hub) clearPreConnectAudio() {
	h.preAudioMu.Lock()
	h.preAudioChunks = nil
	h.preAudioBytes = 0
	h.preAudioMu.Unlock()
}

func (h *Hub) flushPreConnectAudio(sess *live.Session) {
	if sess == nil {
		return
	}
	chunks := h.takePreConnectAudio()
	for _, chunk := range chunks {
		_ = sess.SendAudioPCM(chunk)
	}
}

func pcmChunkRMS(pcm []byte) float64 {
	n := len(pcm) / 2
	if n == 0 {
		return 0
	}
	var sum float64
	for i := 0; i+1 < len(pcm); i += 2 {
		v := float64(int16(uint16(pcm[i]) | uint16(pcm[i+1])<<8))
		sum += v * v
	}
	return math.Sqrt(sum / float64(n))
}

// ingestDirectVoicePCM runs lightweight server-side energy VAD (with a 300ms
// pre-roll ring buffer so initial syllables are never clipped) on incoming 16 kHz
// s16le mono PCM when no Gemini Live session is open, then transcribes each
// utterance via gemini-3.5-transcribe and routes it through Decisions + Planner.
func (h *Hub) ingestDirectVoicePCM(pcm []byte) {
	rms := pcmChunkRMS(pcm)
	if n := h.audioPacketsIn.Add(1); n == 1 || n%200 == 0 {
		log.Printf(
			"[adk-computer-use] mic audio streaming to Planner VAD (packets=%d bytes=%d rms=%.0f)",
			n,
			len(pcm),
			rms,
		)
	}

	var utterance []byte
	var vadStarted bool
	h.vadMu.Lock()
	if !h.vadListening {
		h.vadMu.Unlock()
		return
	}
	if rms >= directVoiceVADSpeechRMSThreshold {
		if !h.vadActive {
			h.vadActive = true
			vadStarted = true
			for _, pre := range h.vadPreRoll {
				if len(h.vadBuf)+len(pre) <= directVoiceVADMaxUtteranceBytes {
					h.vadBuf = append(h.vadBuf, pre...)
				}
			}
			h.vadPreRoll = h.vadPreRoll[:0]
			h.vadPreRollBytes = 0
		}
		h.vadSilenceBytes = 0
		if len(h.vadBuf)+len(pcm) <= directVoiceVADMaxUtteranceBytes {
			h.vadBuf = append(h.vadBuf, pcm...)
		}
	} else if h.vadActive {
		h.vadSilenceBytes += len(pcm)
		if len(h.vadBuf)+len(pcm) <= directVoiceVADMaxUtteranceBytes {
			h.vadBuf = append(h.vadBuf, pcm...)
		}
		if h.vadSilenceBytes >= directVoiceVADEndSilenceBytes || len(h.vadBuf) >= directVoiceVADMaxUtteranceBytes {
			if len(h.vadBuf) >= directVoiceVADMinSpeechBytes {
				utterance = make([]byte, len(h.vadBuf))
				copy(utterance, h.vadBuf)
			}
			h.vadBuf = h.vadBuf[:0]
			h.vadActive = false
			h.vadSilenceBytes = 0
		}
	} else {
		chunkCopy := make([]byte, len(pcm))
		copy(chunkCopy, pcm)
		h.vadPreRoll = append(h.vadPreRoll, chunkCopy)
		h.vadPreRollBytes += len(chunkCopy)
		for len(h.vadPreRoll) > 1 && h.vadPreRollBytes > directVoiceVADPreRollBytes {
			h.vadPreRollBytes -= len(h.vadPreRoll[0])
			h.vadPreRoll = h.vadPreRoll[1:]
		}
	}
	h.vadMu.Unlock()

	if vadStarted {
		h.CancelBackgroundWatcher("user_speaking")
	}
	if len(utterance) > 0 && h.planner != nil {
		log.Printf(
			"[adk-computer-use] planner VAD utterance captured (bytes=%d dur=%.1fs)",
			len(utterance),
			float64(len(utterance))/32000.0,
		)
		startEpoch := h.stopEpoch.Load()
		h.mu.RLock()
		startHost := h.host
		h.mu.RUnlock()
		go h.transcribeAndRouteDirectVoiceAt(utterance, startEpoch, startHost)
	}
}

func (h *Hub) directVoiceSTTContext() (context.Context, context.CancelFunc) {
	parent := h.hubCtx
	if parent == nil {
		parent = context.Background()
	}
	h.vadMu.Lock()
	if h.vadSTTCtx == nil || h.vadSTTCtx.Err() != nil {
		h.vadSTTCtx, h.vadSTTCancel = context.WithCancel(parent)
	}
	base := h.vadSTTCtx
	h.vadMu.Unlock()
	return context.WithTimeout(base, 30*time.Second)
}

func (h *Hub) cancelDirectVoiceSTT() {
	h.vadMu.Lock()
	cancel := h.vadSTTCancel
	h.vadSTTCtx = nil
	h.vadSTTCancel = nil
	h.vadMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (h *Hub) resetDirectVoiceVAD() {
	h.vadMu.Lock()
	h.vadListening = false
	h.vadActive = false
	h.vadBuf = h.vadBuf[:0]
	h.vadPreRoll = h.vadPreRoll[:0]
	h.vadPreRollBytes = 0
	h.vadSilenceBytes = 0
	cancel := h.vadSTTCancel
	h.vadSTTCtx = nil
	h.vadSTTCancel = nil
	h.vadMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (h *Hub) transcribeAndRouteDirectVoice(pcm16k []byte) {
	h.mu.RLock()
	startHost := h.host
	h.mu.RUnlock()
	h.transcribeAndRouteDirectVoiceAt(pcm16k, h.stopEpoch.Load(), startHost)
}

func (h *Hub) transcribeAndRouteDirectVoiceAt(pcm16k []byte, startEpoch uint64, startHost *hostConn) {
	if h == nil || h.planner == nil || len(pcm16k) == 0 {
		return
	}
	if h.stopEpoch.Load() != startEpoch {
		return
	}
	t0 := time.Now()
	ctx, cancel := h.directVoiceSTTContext()
	defer cancel()
	if h.stopEpoch.Load() != startEpoch {
		return
	}
	text, err := h.planner.TranscribePCM16k(ctx, pcm16k)
	if err != nil {
		if ctx.Err() != nil || h.stopEpoch.Load() != startEpoch {
			return
		}
		log.Printf("[adk-computer-use] stt error: %v", err)
		return
	}
	if ctx.Err() != nil || h.stopEpoch.Load() != startEpoch || h.isHostSafetyStopped() {
		return
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	log.Printf(
		"[adk-computer-use] stt transcript (%.0fms): %q",
		float64(time.Since(t0).Microseconds())/1000.0,
		truncateLog(text, 100),
	)
	h.mu.RLock()
	hc := h.host
	h.mu.RUnlock()
	if hc == nil {
		return
	}
	if startHost != nil && (hc.hostID != startHost.hostID || hc.epoch != startHost.epoch) {
		return
	}
	h.OnFinal(ctx, FinalInput{
		Host:           hc,
		Text:           text,
		Source:         routing.SourceVoiceSTT,
		FilterAmbient:  true,
		Started:        time.Now(),
		StartStopEpoch: startEpoch,
	})
}

const (
	directVADFrameBytes           = 640        // 20ms @ 16kHz s16le mono
	directVADSpeechRMSThreshold   = 280.0      // tuned for MacBook mic & macOS `say` above room noise floor
	directVADOnsetFrames          = 3          // >= 3 consecutive loud 20ms frames (60ms) to trigger onset
	directVADPreRollBytes         = 8960       // 280ms (14 x 640B) leading pre-roll so first syllable is never clipped
	directVADEndSilenceBytes      = 7040       // 220ms (11 x 640B) quiet frames -> 3x faster than Live's ~700ms VAD
	directVADMinSpeechBytes       = 7680       // >= 240ms active speech (ignores tiny clicks/pops/keystrokes)
	directVADMaxUtteranceBytes    = 32000 * 15 // 15s max utterance cap
	directVADTrimTailSilenceBytes = 3200       // preserve ~100ms tail silence on committed WAV
)

// directAudioLiveSession implements agent.LiveSession with zero network I/O so
// Direct-Audio Fast-Hands sessions reuse *live.Session lifecycle (SetMuted,
// SendAudioPCM, AudioStreamEnd, ReactiveFunnel, StaggeredVisionRing) without
// dialing a Gemini Live WebSocket.
type directAudioLiveSession struct {
	hub *Hub
}

func (d *directAudioLiveSession) Send(req agent.LiveRequest) error {
	if d == nil || d.hub == nil || req.RealtimeInput == nil {
		return nil
	}
	if blob, ok := req.RealtimeInput.(*genai.Blob); ok && blob != nil {
		if len(blob.Data) > 0 && strings.HasPrefix(strings.ToLower(blob.MIMEType), "audio/") {
			d.hub.ingestDirectAudioPCM(blob.Data)
		}
		return nil
	}
	// Non-blob RealtimeInput from live.Session is audioStreamEndSignal{}.
	d.hub.flushDirectAudioVAD("audio_stream_end")
	return nil
}

func (d *directAudioLiveSession) Close() error {
	if d != nil && d.hub != nil {
		d.hub.resetDirectAudioVAD()
	}
	return nil
}

func (h *Hub) resetDirectAudioVAD() {
	h.directVADMu.Lock()
	h.directVADActive = false
	h.directVADSuppressed = false
	h.directVADLoudStreak = 0
	h.directVADActiveBytes = 0
	h.directVADSilenceBytes = 0
	h.directVADPeakRMS = 0
	h.directVADPreRoll = h.directVADPreRoll[:0]
	h.directVADPreRollBytes = 0
	h.directVADBuf = h.directVADBuf[:0]
	h.directVADMu.Unlock()
}

// suppressCurrentDirectAudioUtterance clears any buffered audio for the current
// utterance when on-device speculative Tier-0 fastpath already executed it so
// Direct-Audio VAD never double-executes the same spoken command.
func (h *Hub) suppressCurrentDirectAudioUtterance() {
	h.directVADMu.Lock()
	wasActive := h.directVADActive || h.directVADLoudStreak > 0
	h.directVADActive = false
	h.directVADLoudStreak = 0
	h.directVADActiveBytes = 0
	h.directVADSilenceBytes = 0
	h.directVADPeakRMS = 0
	h.directVADPreRoll = h.directVADPreRoll[:0]
	h.directVADPreRollBytes = 0
	h.directVADBuf = h.directVADBuf[:0]
	if wasActive {
		h.directVADSuppressed = true
	}
	h.directVADMu.Unlock()
}

type directAudioCommit struct {
	pcm     []byte
	peakRMS float64
	reason  string
}

func (h *Hub) ingestDirectAudioPCM(pcm []byte) {
	if len(pcm) < 2 {
		return
	}
	// Ensure even byte length for s16le samples.
	if len(pcm)%2 != 0 {
		pcm = pcm[:len(pcm)-1]
	}

	var commits []directAudioCommit
	var vadStarted bool
	var vadEnded bool
	h.directVADMu.Lock()
	for off := 0; off < len(pcm); off += directVADFrameBytes {
		end := off + directVADFrameBytes
		if end > len(pcm) {
			end = len(pcm)
		}
		frame := pcm[off:end]
		if len(frame) < 2 {
			continue
		}
		rms := pcmChunkRMS(frame)

		if h.directVADSuppressed {
			if rms < directVADSpeechRMSThreshold {
				h.directVADSilenceBytes += len(frame)
				if h.directVADSilenceBytes >= directVADEndSilenceBytes {
					h.directVADSuppressed = false
					h.directVADSilenceBytes = 0
				}
			} else {
				h.directVADSilenceBytes = 0
			}
			continue
		}

		if !h.directVADActive {
			cp := make([]byte, len(frame))
			copy(cp, frame)
			h.directVADPreRoll = append(h.directVADPreRoll, cp)
			h.directVADPreRollBytes += len(cp)
			maxPre := directVADPreRollBytes + directVADOnsetFrames*directVADFrameBytes
			for len(h.directVADPreRoll) > 1 && h.directVADPreRollBytes > maxPre {
				h.directVADPreRollBytes -= len(h.directVADPreRoll[0])
				h.directVADPreRoll = h.directVADPreRoll[1:]
			}

			if rms >= directVADSpeechRMSThreshold {
				h.directVADLoudStreak++
				if rms > h.directVADPeakRMS {
					h.directVADPeakRMS = rms
				}
				if h.directVADLoudStreak >= directVADOnsetFrames {
					h.directVADActive = true
					vadStarted = true
					for _, pre := range h.directVADPreRoll {
						if len(h.directVADBuf)+len(pre) <= directVADMaxUtteranceBytes {
							h.directVADBuf = append(h.directVADBuf, pre...)
						}
					}
					h.directVADPreRoll = h.directVADPreRoll[:0]
					h.directVADPreRollBytes = 0
					h.directVADActiveBytes = h.directVADLoudStreak * len(frame)
					h.directVADSilenceBytes = 0
				}
			} else {
				h.directVADLoudStreak = 0
				h.directVADPeakRMS = 0
			}
			continue
		}

		if len(h.directVADBuf)+len(frame) <= directVADMaxUtteranceBytes {
			h.directVADBuf = append(h.directVADBuf, frame...)
		}
		if rms >= directVADSpeechRMSThreshold {
			h.directVADActiveBytes += h.directVADSilenceBytes + len(frame)
			h.directVADSilenceBytes = 0
			if rms > h.directVADPeakRMS {
				h.directVADPeakRMS = rms
			}
		} else {
			h.directVADSilenceBytes += len(frame)
		}

		hitSilence := h.directVADSilenceBytes >= directVADEndSilenceBytes
		hitMax := len(h.directVADBuf) >= directVADMaxUtteranceBytes
		if hitSilence || hitMax {
			if h.directVADActiveBytes >= directVADMinSpeechBytes {
				outBuf := h.directVADBuf
				if hitSilence && h.directVADSilenceBytes > directVADTrimTailSilenceBytes {
					trim := h.directVADSilenceBytes - directVADTrimTailSilenceBytes
					if trim%2 != 0 {
						trim--
					}
					if trim > 0 && trim < len(outBuf) {
						outBuf = outBuf[:len(outBuf)-trim]
					}
				}
				clip := make([]byte, len(outBuf))
				copy(clip, outBuf)
				reason := "silence_220ms"
				if hitMax && !hitSilence {
					reason = "max_duration_15s"
				}
				commits = append(commits, directAudioCommit{
					pcm:     clip,
					peakRMS: h.directVADPeakRMS,
					reason:  reason,
				})
			}
			h.directVADBuf = h.directVADBuf[:0]
			h.directVADActive = false
			vadEnded = true
			h.directVADLoudStreak = 0
			h.directVADActiveBytes = 0
			h.directVADSilenceBytes = 0
			h.directVADPeakRMS = 0
		}
	}
	h.directVADMu.Unlock()

	if vadStarted {
		h.CancelBackgroundWatcher("user_speaking")
	}
	if vadEnded && len(commits) == 0 {
		h.touchCanvasStageWatcherActivity()
		h.notifyCanvasStageWatcher()
	}
	for _, c := range commits {
		h.dispatchDirectAudioUtterance(c.pcm, c.peakRMS, c.reason)
	}
}

func (h *Hub) flushDirectAudioVAD(reason string) {
	var commit *directAudioCommit
	h.directVADMu.Lock()
	wasVADActive := h.directVADActive
	if h.directVADActive && !h.directVADSuppressed && h.directVADActiveBytes >= directVADMinSpeechBytes &&
		len(h.directVADBuf) > 0 {
		clip := make([]byte, len(h.directVADBuf))
		copy(clip, h.directVADBuf)
		commit = &directAudioCommit{
			pcm:     clip,
			peakRMS: h.directVADPeakRMS,
			reason:  reason,
		}
	}
	h.directVADBuf = h.directVADBuf[:0]
	h.directVADActive = false
	h.directVADSuppressed = false
	h.directVADLoudStreak = 0
	h.directVADActiveBytes = 0
	h.directVADSilenceBytes = 0
	h.directVADPeakRMS = 0
	h.directVADPreRoll = h.directVADPreRoll[:0]
	h.directVADPreRollBytes = 0
	h.directVADMu.Unlock()

	if wasVADActive && commit == nil {
		h.notifyCanvasStageWatcher()
	}
	if commit != nil {
		h.dispatchDirectAudioUtterance(commit.pcm, commit.peakRMS, commit.reason)
	}
}

func (h *Hub) dispatchDirectAudioUtterance(pcm16k []byte, peakRMS float64, reason string) {
	if len(pcm16k) == 0 {
		return
	}
	durationMs := float64(len(pcm16k)) / 32.0
	wav := live.EncodePCM16ToWAV(pcm16k)
	log.Printf("[adk-computer-use] direct_audio_vad_commit (bytes=%d dur=%.0fms rms=%.0f reason=%s)",
		len(pcm16k), durationMs, peakRMS, reason)
	h.recordEvent("direct_audio_vad_commit", map[string]any{
		"duration_ms": math.Round(durationMs),
		"bytes":       len(pcm16k),
		"wav_bytes":   len(wav),
		"rms":         math.Round(peakRMS),
		"reason":      reason,
	})
	if hook := h.onDirectAudioWAV; hook != nil {
		if hook(wav, durationMs, peakRMS) {
			return
		}
	}
	if h.planner == nil {
		return
	}
	h.runDirectAudioTurn(wav, durationMs, peakRMS)
}

func (h *Hub) runDirectAudioTurn(wav []byte, durationMs, peakRMS float64) {
	if h.planner == nil || len(wav) == 0 {
		return
	}
	h.startTurn(context.Background(), turnSpec{
		Origin:          originDirectAudio,
		AudioWAV:        wav,
		AudioDurationMs: durationMs,
		AudioPeakRMS:    peakRMS,
	})
}

// StartSession starts a new ADK Gemini Live session if one is not already active.
// Concurrent callers share the in-flight start and reuse the resulting session.
func (h *Hub) StartSession(ctx context.Context, textOnly bool) (retErr error) {
	if err := ctx.Err(); err != nil {
		return err
	}

	var (
		doneCh       chan struct{}
		startMuteGen uint64
	)
	for {
		h.mu.Lock()
		if h.session != nil {
			sess := h.session
			h.sessionStartSeq.Add(1)
			h.mu.Unlock()
			if !textOnly && !h.desiredMuted.Load() && sess.IsMuted() {
				sess.SetMuted(false)
			}
			return nil
		}
		if h.sessionStartDone != nil {
			waitCh := h.sessionStartDone
			waitEpoch := h.stopEpoch.Load()
			h.mu.Unlock()
			select {
			case <-waitCh:
				h.mu.RLock()
				sess := h.session
				startErr := h.sessionStartErr
				h.mu.RUnlock()
				if sess != nil {
					if !textOnly && !h.desiredMuted.Load() && sess.IsMuted() {
						sess.SetMuted(false)
					}
					return nil
				}
				// If the prior in-flight StartSession was aborted by a StopSession
				// that preceded our StartSession call (and hub is still open), retry
				// our own fresh start instead of inheriting the superseded error.
				if errors.Is(startErr, context.Canceled) && ctx.Err() == nil &&
					(h.hubCtx == nil || h.hubCtx.Err() == nil) &&
					h.stopEpoch.Load() == waitEpoch {
					continue
				}
				if startErr != nil {
					return startErr
				}
				continue
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		h.sessionStartSeq.Add(1)
		doneCh = make(chan struct{})
		h.sessionStartDone = doneCh
		h.sessionStartErr = nil
		startMuteGen = h.desiredMutedGen.Load()
		if !textOnly {
			h.desiredMuted.Store(false)
		}
		h.mu.Unlock()
		break
	}

	defer func() {
		h.mu.Lock()
		h.sessionStartErr = retErr
		if retErr != nil && h.session == nil && h.desiredMutedGen.Load() == startMuteGen {
			h.desiredMuted.Store(true)
		}
		if h.sessionStartDone == doneCh {
			h.sessionStartDone = nil
		}
		close(doneCh)
		h.mu.Unlock()
	}()

	parentBase := h.hubCtx
	if parentBase == nil {
		parentBase = context.Background()
	}
	if err := parentBase.Err(); err != nil {
		return err
	}
	startEpoch := h.stopEpoch.Load()

	connectCtx := ctx
	var connectCancel context.CancelFunc
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		connectCtx, connectCancel = context.WithTimeout(ctx, defaultSessionConnectTimeout)
		defer connectCancel()
	}

	var (
		selfSess     atomic.Pointer[live.Session]
		closedEarly  atomic.Bool
		partialEpoch atomic.Uint64
	)
	sessParentCtx, sessParentCancel := context.WithCancel(parentBase)

	// Session-scoped ordered workers keep OnTranscript non-blocking on
	// live.Session.readEvents while preserving partial->final transcript order.
	const (
		sessionPartialQueueSize   = 32
		sessionBroadcastQueueSize = 64
	)
	partialCh := make(chan func(), sessionPartialQueueSize)
	broadcastCh := make(chan map[string]any, sessionBroadcastQueueSize)
	go func() {
		for {
			select {
			case <-sessParentCtx.Done():
				return
			case fn := <-partialCh:
				if fn != nil {
					fn()
				}
			}
		}
	}()
	go func() {
		for {
			select {
			case <-sessParentCtx.Done():
				return
			case payload := <-broadcastCh:
				if payload != nil {
					h.broadcastAll(payload)
				}
			}
		}
	}()
	enqueuePartial := func(fn func()) {
		select {
		case <-sessParentCtx.Done():
			return
		case partialCh <- fn:
		default:
			// Drop stale intermediate partial rather than blocking readEvents.
			select {
			case <-partialCh:
			default:
			}
			select {
			case partialCh <- fn:
			default:
			}
		}
	}
	enqueueTranscriptBroadcast := func(payload map[string]any) {
		select {
		case <-sessParentCtx.Done():
			return
		case broadcastCh <- payload:
		default:
			// Drop oldest queued transcript broadcast rather than stalling readEvents.
			select {
			case <-broadcastCh:
			default:
			}
			select {
			case broadcastCh <- payload:
			default:
			}
		}
	}
	decisionsClient := h.decisionsClient
	if decisionsClient == nil && h.decisionsRouter != nil {
		decisionsClient = h.decisionsRouter.Client()
	}
	liveCfg := live.Config{
		Settings: func() protocol.Settings {
			return h.currentSettings()
		},
		Mailbox:               h.mailbox,
		Executor:              h.executor,
		HostBridge:            h,
		DecisionsClient:       decisionsClient,
		SessionContext:        h.sessionCtx,
		CustomVocabularyExtra: h.sttInstalledAppVocabulary,
		AXControlsProvider:    h.LatestAXControlsSummary,
		ActivePlanProvider: func() string {
			if h.planner == nil || h.isPrivacyPaused() {
				return ""
			}
			if c := h.planner.PeekJSCanvas(); c != nil {
				return c.ActivePlanHeader()
			}
			return ""
		},
		AXRefLookup:           h.LookupAXControlByRef,
		CursorContextProvider: h.LatestCursorSummary,
		Overlays:              h.overlays,
		Safety:                h.safety,
		Controller:            h.controller,
		Store:                 h.store,
		TextOnly:              textOnly,
		FastHandsMode:         h.UseFastHandsMode(),
		OnAudioOut: func(pcm24k []byte) {
			if !h.voiceOutputEnabled() {
				return
			}
			h.sendHostAudioOut(pcm24k)
		},
		OnAudioFlush: func() {
			h.sendHostJSON(map[string]any{"type": "audio_flush"})
		},
		OnTranscript: func(role, text string, final bool) {
			if strings.TrimSpace(text) != "" && isAssistantRole(role) {
				h.recordComputerUseTranscript()
			}
			if !final && role == "user" && strings.TrimSpace(text) != "" {
				h.CancelBackgroundWatcher("user_speaking")
				if cur := selfSess.Load(); cur != nil && h.UseFastHandsMode() {
					turnSeq := cur.TurnSeq()
					ep := partialEpoch.Load()
					enqueuePartial(func() {
						if partialEpoch.Load() != ep {
							return
						}
						h.handlePartialVoiceTranscriptChecked(cur, turnSeq, text, func() bool {
							return partialEpoch.Load() != ep
						})
					})
				}
			}
			if final && strings.TrimSpace(text) != "" {
				log.Printf("[adk-computer-use] transcript (%s): %q", role, truncateLog(text, 100))
				if role == "user" {
					h.partialMu.Lock()
					partialEpoch.Add(1)
					h.partialMu.Unlock()
					if cur := selfSess.Load(); cur != nil {
						turnSeq := cur.TurnSeq()
						h.voiceRoutingPending.Add(1)
						go func() {
							defer func() {
								if h.voiceRoutingPending.Add(-1) == 0 {
									h.notifyCanvasStageWatcher()
								}
							}()
							h.routeVoiceTranscript(cur, turnSeq, text)
						}()
					}
				}
			} else if final && role == "user" {
				// Only wake an armed watcher on empty final transcripts; non-empty
				// user commands launch a turn whose lease release wakes the watcher
				// without racing for fastHandsActive before voice routing runs.
				h.notifyCanvasStageWatcher()
			}
			enqueueTranscriptBroadcast(map[string]any{
				"type":  "transcript",
				"role":  role,
				"text":  text,
				"final": final,
			})
		},
		OnOverlayChanged: func() {
			h.broadcastOverlays()
		},
		OnDebugEvent: h.recordDebugEvent,
		OnSessionState: func(state string) {
			h.broadcastAll(map[string]any{
				"type":         "session_state",
				"active":       true,
				"reconnecting": state == "reconnecting",
			})
		},
		OnInterrupted: func() {
			h.CancelBackgroundWatcher("user_interrupted")
			h.handleLiveInterrupted()
		},
		OnSessionTimer: func(ev live.SessionTimerEvent) {
			h.broadcastAll(map[string]any{
				"type":       "session_timer",
				"elapsed_s":  ev.ElapsedS,
				"idle_s":     ev.IdleS,
				"auto_muted": ev.AutoMuted,
				"muted":      ev.Muted,
			})
		},
		OnMuteChanged: func(muted bool) {
			// Keep Hub.desiredMuted strictly in sync with Live auto-mute and
			// explicit mute/unmute transitions so idle reconnects & pre-audio
			// buffering never desync.
			h.desiredMuted.Store(muted)
			if muted && h.directAudioActive.Load() {
				h.flushDirectAudioVAD("mic_muted")
			}
			wakeReset := muted && h.resetWakeWindowAndReport()
			msg := map[string]any{
				"type":  "mic_state",
				"muted": muted,
			}
			h.sendHostJSON(msg)
			h.broadcastAll(msg)
			if wakeReset {
				h.broadcastState()
			}
			if muted {
				h.notifyCanvasStageWatcher()
			}
		},
		OnMemoryProposal: func(id, fact string) {
			h.broadcastAll(map[string]any{
				"type": "memory_proposal",
				"id":   id,
				"fact": fact,
			})
		},
		OnClosed: func(closeErr error) {
			if closeErr != nil {
				log.Printf("[adk-computer-use] live session closed with error: %v", closeErr)
			} else {
				log.Printf("[adk-computer-use] live session closed")
			}
			closedEarly.Store(true)
			h.mu.Lock()
			cur := selfSess.Load()
			cleared := false
			canAutoReconnect := false
			if cur != nil && h.session == cur {
				h.session = nil
				h.resetReplaceTurnSeq()
				h.directAudioActive.Store(false)
				h.mode = "idle"
				if h.sessionCancel != nil {
					h.sessionCancel()
					h.sessionCancel = nil
				}
				cleared = true
				if isLiveIdleTimeoutErr(closeErr) && !h.desiredMuted.Load() && h.host != nil {
					canAutoReconnect = true
				} else {
					h.desiredMuted.Store(true)
				}
			}
			h.mu.Unlock()
			if !cleared {
				return
			}
			h.notifyCanvasStageWatcher()
			// Handle Gemini Live 1008 inactivity close cleanly: auto-reconnect
			// transparently when unmuted with a paired host, or transition cleanly
			// to idle without alarming error banners when muted.
			if isLiveIdleTimeoutErr(closeErr) {
				if canAutoReconnect && h.tryClaimIdleReconnect() {
					log.Printf(
						"[adk-computer-use] live session hit inactivity timeout while unmuted — reconnecting transparently",
					)
					go func() {
						reconnCtx, reconnCancel := context.WithTimeout(
							context.Background(),
							defaultSessionConnectTimeout,
						)
						defer reconnCancel()
						if err := h.StartSession(reconnCtx, false); err != nil {
							log.Printf("[adk-computer-use] live inactivity auto-reconnect failed: %v", err)
							h.desiredMuted.Store(true)
							h.clearPreConnectAudio()
							h.sendHostJSON(map[string]any{
								"type":   "session_state",
								"active": false,
								"reason": "idle_timeout",
							})
							muteMsg := map[string]any{"type": "mic_state", "muted": true}
							h.sendHostJSON(muteMsg)
							h.broadcastAll(muteMsg)
							h.broadcastState()
							return
						}
						activeMsg := map[string]any{"type": "session_state", "active": true}
						h.sendHostJSON(activeMsg)
						h.broadcastAll(activeMsg)
						micMsg := map[string]any{"type": "mic_state", "muted": h.desiredMuted.Load()}
						h.sendHostJSON(micMsg)
						h.broadcastAll(micMsg)
					}()
					return
				}
				log.Printf(
					"[adk-computer-use] live session closed after inactivity — ready to resume on unmute or text",
				)
				h.desiredMuted.Store(true)
				h.clearPreConnectAudio()
				h.sendHostJSON(map[string]any{
					"type":   "session_state",
					"active": false,
					"reason": "idle_timeout",
				})
				h.broadcastState()
				return
			}
			h.desiredMuted.Store(true)
			h.clearPreConnectAudio()
			reason := "session_closed"
			if closeErr != nil {
				reason = closeErr.Error()
				if !errors.Is(closeErr, context.Canceled) {
					h.emitFriendlyHiccupNotice(closeErr, 4.0)
				}
			}
			h.sendHostJSON(map[string]any{
				"type":   "session_state",
				"active": false,
				"reason": reason,
			})
			h.broadcastState()
		},
		OnError: func(err error) {
			if err == nil {
				return
			}
			log.Printf("[adk-computer-use] live session error: %v", err)
			if errors.Is(err, context.Canceled) || isLiveIdleTimeoutErr(err) {
				return
			}
			if friendly, emitted := h.emitFriendlyHiccupNoticeDeduped(err, 4.0); emitted {
				h.broadcastAll(map[string]any{"type": "error", "message": friendly})
			}
		},
	}

	directAudio := h.UseDirectAudioMode()
	if directAudio {
		h.resetDirectAudioVAD()
		liveCfg.LiveStarter = func(lctx context.Context, _ agent.Agent, _ agent.LiveRunConfig) (agent.LiveSession, iter.Seq2[*session.Event, error], error) {
			seq := func(yield func(*session.Event, error) bool) {
				<-lctx.Done()
			}
			return &directAudioLiveSession{hub: h}, seq, nil
		}
		log.Printf("[adk-computer-use] starting Direct-Audio Fast-Hands session (0ms, no Gemini Live WS)")
	}

	type startRes struct {
		sess *live.Session
		err  error
	}
	resCh := make(chan startRes, 1)
	go func() {
		s, err := h.sessionFactory(sessParentCtx, liveCfg)
		resCh <- startRes{sess: s, err: err}
	}()

	var sess *live.Session
	select {
	case res := <-resCh:
		if res.err != nil {
			sessParentCancel()
			return res.err
		}
		sess = res.sess
	case <-connectCtx.Done():
		sessParentCancel()
		go func() {
			if res := <-resCh; res.sess != nil {
				_ = res.sess.Close()
			}
		}()
		return fmt.Errorf("live session connect timed out: %w", connectCtx.Err())
	}
	if fnl := sess.Funnel(); fnl != nil {
		fnl.SetOnUserSpeaking(func(speaking bool) {
			if speaking {
				h.CancelBackgroundWatcher("user_speaking")
			}
		})
	}

	// If a text-only pre-warm (e.g. composer_focus) raced with mic_toggle(muted=false)
	// while connecting, honor desiredMuted==false, unmute Live BEFORE replaying
	// buffered cold-start PCM, and never drop the user's pre-connect audio.
	wantVoice := !textOnly || !h.desiredMuted.Load() || h.hasPreConnectAudio()
	if wantVoice {
		if textOnly && sess.IsMuted() {
			sess.SetMuted(false)
		}
		// Replay buffered cold-start PCM in strict FIFO order BEFORE publishing
		// h.session so live /host audio packets cannot interleave ahead of it.
		const maxDrainAttempts = 8
		for attempt := 0; ; attempt++ {
			if h.hasPreConnectAudio() {
				if sess.IsMuted() {
					sess.SetMuted(false)
				}
				h.flushPreConnectAudio(sess)
			}

			h.mu.Lock()
			if h.stopEpoch.Load() != startEpoch || (h.hubCtx != nil && h.hubCtx.Err() != nil) {
				h.mu.Unlock()
				sessParentCancel()
				_ = sess.Close()
				return context.Canceled
			}
			if closedEarly.Load() {
				h.mu.Unlock()
				sessParentCancel()
				_ = sess.Close()
				h.sendHostJSON(map[string]any{"type": "session_state", "active": false, "reason": "session_closed"})
				h.broadcastState()
				return errors.New("live session closed immediately")
			}
			if h.session != nil {
				h.mu.Unlock()
				sessParentCancel()
				_ = sess.Close()
				return errors.New("session already active")
			}
			if attempt < maxDrainAttempts-1 && h.hasPreConnectAudio() {
				h.mu.Unlock()
				continue
			}
			wantMuted := h.desiredMuted.Load()
			if attempt < maxDrainAttempts-1 && wantMuted != sess.IsMuted() {
				h.mu.Unlock()
				sess.SetMuted(wantMuted)
				continue
			}
			selfSess.Store(sess)
			h.session = sess
			h.sessionCancel = sessParentCancel
			h.resetReplaceTurnSeq()
			h.directAudioActive.Store(directAudio)
			h.mode = "observing"
			h.mu.Unlock()
			if wantMuted != sess.IsMuted() {
				if wantMuted {
					h.flushAudioUplink(sess, 150*time.Millisecond)
				}
				sess.SetMuted(wantMuted)
			}
			break
		}
	} else {
		h.clearPreConnectAudio()
		h.mu.Lock()
		if h.stopEpoch.Load() != startEpoch || (h.hubCtx != nil && h.hubCtx.Err() != nil) {
			h.mu.Unlock()
			sessParentCancel()
			_ = sess.Close()
			return context.Canceled
		}
		if closedEarly.Load() {
			h.mu.Unlock()
			sessParentCancel()
			_ = sess.Close()
			h.sendHostJSON(map[string]any{"type": "session_state", "active": false, "reason": "session_closed"})
			h.broadcastState()
			return errors.New("live session closed immediately")
		}
		if h.session != nil {
			h.mu.Unlock()
			sessParentCancel()
			_ = sess.Close()
			return errors.New("session already active")
		}
		selfSess.Store(sess)
		h.session = sess
		h.sessionCancel = sessParentCancel
		h.resetReplaceTurnSeq()
		h.directAudioActive.Store(directAudio)
		h.mode = "observing"
		h.mu.Unlock()
		// Re-check if user unmuted right as we published h.session.
		if !h.desiredMuted.Load() && sess.IsMuted() {
			sess.SetMuted(false)
			h.flushPreConnectAudio(sess)
		}
	}
	h.ensureRecorder()
	if h.decisionsRouter != nil {
		go func() {
			wctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			h.decisionsRouter.Warmup(wctx)
		}()
	}
	h.prewarmPlannerLanes()
	h.broadcastState()
	return nil
}

// distillSessionMemory starts a bounded background update of MEMORY.md from
// what the user said this session. Call it before SessionContext is wiped: it
// copies the utterances synchronously and never delays a stop.
func (h *Hub) distillSessionMemory() {
	planner := h.planner
	if planner == nil || h.isPrivacyPaused() {
		return
	}
	// A sandbox bridge has no owner; memory would leak from one task to the next.
	if isOSWorld, _, _ := h.hostTurnContext(nil); isOSWorld || h.sessionHadOSWorldHost.Load() {
		return
	}
	turns, last := h.sessionCtx.UserUtterances()
	if len(turns) < 2 {
		return
	}
	h.memMu.Lock()
	if h.memClosed {
		h.memMu.Unlock()
		return
	}
	h.memWG.Add(1)
	h.memMu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), memoryDistillTimeout)
	go func() {
		defer h.memWG.Done()
		defer cancel()
		h.memRunMu.Lock()
		defer h.memRunMu.Unlock()
		if !last.After(h.memDistilledAt) {
			return
		}
		wrote, err := planner.DistillMemory(ctx, turns)
		if err != nil {
			// Leave memDistilledAt alone so the next stop or Close retries.
			log.Printf("[adk-computer-use] MEMORY.md update skipped: %s", recorder.ScrubSecrets(err.Error()))
			return
		}
		h.memDistilledAt = last
		if wrote {
			log.Printf("[adk-computer-use] MEMORY.md updated -> %s", h.store.MemoryFilePath())
		} else {
			log.Printf("[adk-computer-use] MEMORY.md unchanged (%d user turns)", len(turns))
		}
	}()
}

// resetSessionContext wipes SessionContext, then clears the OSWorld latch unless
// a bridge host is still connected.
func (h *Hub) resetSessionContext() {
	if h.sessionCtx != nil {
		h.sessionCtx.Reset()
	}
	h.mu.Lock()
	h.sessionHadOSWorldHost.Store(isOSWorldBridgeHostLocked(h.host))
	h.mu.Unlock()
}

// waitMemoryDistill refuses new MEMORY.md updates and waits for running ones. The
// grace on top of memoryDistillTimeout lets a last-moment answer reach the disk.
func (h *Hub) waitMemoryDistill() {
	h.memMu.Lock()
	h.memClosed = true
	h.memMu.Unlock()
	done := make(chan struct{})
	go func() {
		h.memWG.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(memoryDistillTimeout + 500*time.Millisecond):
	}
}

// StopSession closes any active Live session without clearing paired hosts.
func (h *Hub) StopSession(reason string) {
	h.clearSoftYieldHold()
	h.clearIdleDemoBaseline()
	if h.sessionCtx != nil {
		h.sessionCtx.ClearDemoSteps()
	}
	h.distillSessionMemory()
	h.stopEpoch.Add(1)
	h.sttShadowGen.Add(1)
	h.cancelDirectVoiceSTT()
	h.desiredMuted.Store(true)
	h.clearPreConnectAudio()
	h.resetWakeWindow()
	h.resetSpeculativePartial(true)
	h.ResetSession()
	if h.planner != nil {
		h.planner.Cancel()
	}
	h.utteranceGate.Reset()
	h.specMu.Lock()
	h.lastComputerUseTranscriptAt = time.Time{}
	h.lastUserTurnDoneAt = time.Time{}
	h.specMu.Unlock()
	h.mu.Lock()
	sess := h.session
	cancel := h.sessionCancel
	h.session = nil
	h.sessionCancel = nil
	h.directAudioActive.Store(false)
	h.mode = "idle"
	h.mu.Unlock()
	h.resetDirectAudioVAD()
	if cancel != nil {
		cancel()
	}
	if sess != nil {
		_ = sess.Close()
	}
	h.closeRecorder()
	h.sendHostJSON(map[string]any{"type": "session_state", "active": false, "reason": reason})
	h.broadcastState()
}

func (h *Hub) ensureRecorder() *recorder.SessionRecorder {
	if h.recordingsDir == "" {
		return nil
	}
	h.recMu.RLock()
	rec := h.recorder
	h.recMu.RUnlock()
	if rec != nil {
		return rec
	}

	h.recMu.Lock()
	defer h.recMu.Unlock()
	if h.recorder != nil {
		return h.recorder
	}
	serverLogPath := filepath.Join(filepath.Dir(h.recordingsDir), "server.log")
	rec, err := recorder.Start(recorder.Config{
		BaseDir:       h.recordingsDir,
		ServerLogPath: serverLogPath,
		Clock:         h.clock,
	})
	if err != nil {
		log.Printf("[adk-computer-use] session recorder start failed: %v", err)
		return nil
	}
	rec.SetPrivacyPaused(h.recDenylisted || h.recScreenLock || h.recSecureIn)
	h.recorder = rec
	log.Printf(
		"[adk-computer-use] session recorder active -> %s (mic.wav + frames/ + snapshots/ + events.jsonl + timeline.txt + replay.html)",
		rec.Dir(),
	)
	return rec
}

func (h *Hub) activeRecorder() *recorder.SessionRecorder {
	h.recMu.RLock()
	rec := h.recorder
	h.recMu.RUnlock()
	return rec
}

func (h *Hub) closeRecorder() {
	h.recMu.Lock()
	rec := h.recorder
	h.recorder = nil
	h.recMu.Unlock()
	if rec != nil {
		if err := rec.Close(); err != nil {
			log.Printf("[adk-computer-use] session recorder close error: %v", err)
		}
		st := rec.Stats()
		log.Printf("[adk-computer-use] session recorder saved -> %s (%.2fs, %d frames, %d snapshots, %d events)",
			rec.Dir(), st.DurationS, st.FrameCount, st.SnapshotCount, st.EventCount)
	}
}

func (h *Hub) recordDebugEvent(kind string, detail map[string]any, screenshot []byte, frameID int64) {
	rec := h.activeRecorder()
	if rec == nil {
		return
	}
	out := make(map[string]any, len(detail)+2)
	for k, v := range detail {
		out[k] = v
	}
	if frameID > 0 {
		if _, exists := out["frame_id"]; !exists {
			out["frame_id"] = frameID
		}
	}
	if len(screenshot) > 0 {
		if rel := rec.RecordSnapshot(kind, frameID, screenshot, nil); rel != "" {
			out["screenshot"] = rel
		}
	}
	rec.RecordEvent(kind, out)
}

func (h *Hub) setRecorderWorkspacePrivacy(denylisted bool) {
	h.recMu.Lock()
	h.recDenylisted = denylisted
	paused := h.recDenylisted || h.recScreenLock || h.recSecureIn
	rec := h.recorder
	h.recMu.Unlock()
	if rec != nil {
		rec.SetPrivacyPaused(paused)
	}
	if h.sessionCtx != nil {
		h.sessionCtx.SetPrivacyPaused(paused)
	}
}

func (h *Hub) setRecorderUserIdlePrivacy(screenLocked, secureInput bool) {
	h.recMu.Lock()
	h.recScreenLock = screenLocked
	h.recSecureIn = secureInput
	paused := h.recDenylisted || h.recScreenLock || h.recSecureIn
	rec := h.recorder
	h.recMu.Unlock()
	if rec != nil {
		rec.SetPrivacyPaused(paused)
	}
	if h.sessionCtx != nil {
		h.sessionCtx.SetPrivacyPaused(paused)
	}
}

func (h *Hub) recordEvent(kind string, detail map[string]any) {
	if rec := h.activeRecorder(); rec != nil {
		rec.RecordEvent(kind, detail)
	}
}
