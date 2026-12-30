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
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/adk-recipes/core/go/computer-use/internal/live"
	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
)

const defaultWakeWindowDuration = 25 * time.Second

type wordToken struct {
	raw   string
	lower string
	start int
	end   int
}

type wakeToken struct {
	lower     string
	isAcronym bool
}

func isWordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r)
}

func isInnerApostrophe(r rune) bool {
	return r == '\'' || r == '’'
}

// scanWordTokens splits s into alphanumeric word tokens with exact byte spans,
// keeping inner apostrophes (e.g. "don't", "ADK's") attached to their token.
func scanWordTokens(s string) []wordToken {
	var out []wordToken
	i := 0
	for i < len(s) {
		r, size := utf8.DecodeRuneInString(s[i:])
		if !isWordRune(r) {
			i += size
			continue
		}
		start := i
		i += size
		for i < len(s) {
			nr, nsize := utf8.DecodeRuneInString(s[i:])
			if isWordRune(nr) {
				i += nsize
				continue
			}
			if isInnerApostrophe(nr) && i+nsize < len(s) {
				after, _ := utf8.DecodeRuneInString(s[i+nsize:])
				if isWordRune(after) {
					i += nsize
					continue
				}
			}
			break
		}
		raw := s[start:i]
		out = append(out, wordToken{
			raw:   raw,
			lower: strings.ToLower(raw),
			start: start,
			end:   i,
		})
	}
	return out
}

func isSingleUpperLetter(s string) bool {
	r, size := utf8.DecodeRuneInString(s)
	return size == len(s) && unicode.IsUpper(r)
}

func isUpperAcronym(s string) bool {
	count := 0
	for _, r := range s {
		if !unicode.IsUpper(r) {
			return false
		}
		count++
	}
	return count >= 2
}

func tokenizeWakePhrase(wakeWord string) []wakeToken {
	rawToks := scanWordTokens(wakeWord)
	if len(rawToks) == 0 {
		rawToks = scanWordTokens(protocol.DefaultWakeWord)
	}
	out := make([]wakeToken, 0, len(rawToks))
	for i := 0; i < len(rawToks); {
		if isSingleUpperLetter(rawToks[i].raw) {
			j := i + 1
			for j < len(rawToks) && isSingleUpperLetter(rawToks[j].raw) {
				j++
			}
			if j-i >= 2 {
				var b strings.Builder
				for k := i; k < j; k++ {
					b.WriteString(rawToks[k].lower)
				}
				out = append(out, wakeToken{
					lower:     b.String(),
					isAcronym: true,
				})
				i = j
				continue
			}
		}
		out = append(out, wakeToken{
			lower:     rawToks[i].lower,
			isAcronym: isUpperAcronym(rawToks[i].raw),
		})
		i++
	}
	return out
}

func isWakeTrailingPunct(r rune) bool {
	switch r {
	case ',', '.', ':', ';', '!', '?', '-', '–', '—', '…',
		'，', '。', '！', '？', '：', '；', '"', '\'', '“', '”':
		return true
	default:
		return false
	}
}

// MatchWakeWord performs a case-insensitive, punctuation-tolerant leading
// prefix match of utterance against wakeWord (defaulting to "Hey ADK").
// Uppercase acronym tokens in wakeWord (e.g. "ADK") structurally match live-STT
// variations like "adk", "a.d.k.", "a d k", and "a-d-k" without any hardcoded
// phrase table. When matched, leading separator punctuation after the wake
// phrase is stripped from remainder.
func MatchWakeWord(utterance, wakeWord string) (matched bool, remainder string) {
	trimmed := strings.TrimSpace(utterance)
	if trimmed == "" {
		return false, ""
	}
	if strings.TrimSpace(wakeWord) == "" {
		wakeWord = protocol.DefaultWakeWord
	}
	wToks := tokenizeWakePhrase(wakeWord)
	uToks := scanWordTokens(utterance)
	if len(wToks) == 0 || len(uToks) == 0 {
		return false, trimmed
	}

	uIdx := 0
	lastEnd := 0
	for _, wt := range wToks {
		if uIdx >= len(uToks) {
			return false, trimmed
		}
		if uToks[uIdx].lower == wt.lower {
			lastEnd = uToks[uIdx].end
			uIdx++
			continue
		}
		if wt.isAcronym {
			var combined strings.Builder
			matchedAcronym := false
			for k := uIdx; k < len(uToks) && combined.Len() < len(wt.lower); k++ {
				combined.WriteString(uToks[k].lower)
				cur := combined.String()
				if !strings.HasPrefix(wt.lower, cur) {
					break
				}
				if cur == wt.lower {
					lastEnd = uToks[k].end
					uIdx = k + 1
					matchedAcronym = true
					break
				}
			}
			if matchedAcronym {
				continue
			}
		}
		return false, trimmed
	}

	rem := utterance[lastEnd:]
	rem = strings.TrimLeftFunc(rem, func(r rune) bool {
		return unicode.IsSpace(r) || isWakeTrailingPunct(r)
	})
	return true, strings.TrimSpace(rem)
}

func (h *Hub) currentSettings() protocol.Settings {
	if h == nil || h.store == nil {
		return applySettingsEnvOverrides(protocol.DefaultSettings())
	}
	st, err := h.store.GetSettings()
	if err != nil {
		return applySettingsEnvOverrides(protocol.DefaultSettings())
	}
	return applySettingsEnvOverrides(st)
}

func (h *Hub) wakeWindowLocked() time.Duration {
	if h.wakeWindowDuration > 0 {
		return h.wakeWindowDuration
	}
	return defaultWakeWindowDuration
}

// isWakeWordMode reports whether wake-word activation mode is active
// (voice_activation == "wake_word" and push_to_talk is disabled).
func (h *Hub) isWakeWordMode() bool {
	if h == nil {
		return false
	}
	st := h.currentSettings()
	return st.VoiceActivation == protocol.VoiceActivationWakeWord && !st.PushToTalk
}

func (h *Hub) isWakeWindowActiveForSettings(st protocol.Settings) bool {
	if h == nil {
		return true
	}
	if st.VoiceActivation != protocol.VoiceActivationWakeWord || st.PushToTalk {
		return true
	}
	if h.Active() {
		return true
	}
	now := h.clock()
	h.wakeMu.Lock()
	until := h.wakeActiveUntil
	h.wakeMu.Unlock()
	return !until.IsZero() && now.Before(until)
}

// isWakeWindowActive reports whether voice commands may act immediately:
// true when not in wake-word mode, while a turn is actively running, or
// while the active conversation window has not expired.
func (h *Hub) isWakeWindowActive() bool {
	if h == nil {
		return true
	}
	return h.isWakeWindowActiveForSettings(h.currentSettings())
}

// wakeHUDState returns the wake-word HUD state fields for state frames and /api/status.
func (h *Hub) wakeHUDState() (mode string, wakeWord string, awake bool) {
	st := h.currentSettings()
	mode = string(st.VoiceActivation)
	if mode == "" {
		mode = string(protocol.VoiceActivationSmart)
	}
	wakeWord = strings.TrimSpace(st.WakeWord)
	if wakeWord == "" {
		wakeWord = protocol.DefaultWakeWord
	}
	awake = h.isWakeWindowActiveForSettings(st)
	return mode, wakeWord, awake
}

func (h *Hub) armWakeSleepTimerLocked(d time.Duration) {
	h.wakeSleepGen++
	gen := h.wakeSleepGen
	if h.wakeSleepTimer != nil {
		h.wakeSleepTimer.Stop()
		h.wakeSleepTimer = nil
	}
	if h.hubCtx != nil && h.hubCtx.Err() != nil {
		return
	}
	h.wakeSleepTimer = time.AfterFunc(d, func() {
		h.onWakeSleepTimer(gen)
	})
}

func (h *Hub) onWakeSleepTimer(gen uint64) {
	if h == nil || (h.hubCtx != nil && h.hubCtx.Err() != nil) {
		return
	}
	turnActive := h.Active()
	now := h.clock()

	h.wakeMu.Lock()
	if h.wakeSleepGen != gen || h.wakeActiveUntil.IsZero() {
		h.wakeMu.Unlock()
		return
	}
	if turnActive {
		// Task is still running; turnRun.finish refreshes the window on completion.
		h.wakeSleepTimer = nil
		h.wakeMu.Unlock()
		return
	}
	if rem := h.wakeActiveUntil.Sub(now); rem > 0 {
		if rem < 20*time.Millisecond {
			h.wakeSleepTimer = time.AfterFunc(rem, func() {
				h.onWakeSleepTimer(gen)
			})
		} else {
			// Manual test clock has not advanced past wakeActiveUntil; do not spin.
			h.wakeSleepTimer = nil
		}
		h.wakeMu.Unlock()
		return
	}
	h.wakeActiveUntil = time.Time{}
	h.wakeSleepTimer = nil
	h.wakeMu.Unlock()

	h.broadcastState()
}

// activateWakeWindow opens (or extends) the active conversation window and
// broadcasts an updated HUD state frame if transitioning from asleep to awake.
func (h *Hub) activateWakeWindow() {
	if h == nil {
		return
	}
	now := h.clock()
	h.wakeMu.Lock()
	wasAwake := !h.wakeActiveUntil.IsZero() && now.Before(h.wakeActiveUntil)
	win := h.wakeWindowLocked()
	h.wakeActiveUntil = now.Add(win)
	h.armWakeSleepTimerLocked(win)
	h.wakeMu.Unlock()
	if !wasAwake {
		h.broadcastState()
	}
}

// refreshWakeWindowIfActive extends the active conversation window when in
// wake-word mode and currently awake (or while a turn is actively running).
func (h *Hub) refreshWakeWindowIfActive() {
	if h == nil || !h.isWakeWordMode() {
		return
	}
	now := h.clock()
	turnActive := h.Active()
	h.wakeMu.Lock()
	active := turnActive || (!h.wakeActiveUntil.IsZero() && now.Before(h.wakeActiveUntil))
	if !active {
		h.wakeMu.Unlock()
		return
	}
	win := h.wakeWindowLocked()
	h.wakeActiveUntil = now.Add(win)
	h.armWakeSleepTimerLocked(win)
	h.wakeMu.Unlock()
}

// resetWakeWindow clears the active conversation window and cancels any pending
// idle sleep timer.
func (h *Hub) resetWakeWindow() {
	_ = h.resetWakeWindowAndReport()
}

func (h *Hub) resetWakeWindowAndReport() bool {
	if h == nil {
		return false
	}
	now := h.clock()
	h.wakeMu.Lock()
	wasActive := !h.wakeActiveUntil.IsZero() && now.Before(h.wakeActiveUntil)
	h.wakeActiveUntil = time.Time{}
	h.wakeSleepGen++
	if h.wakeSleepTimer != nil {
		h.wakeSleepTimer.Stop()
		h.wakeSleepTimer = nil
	}
	h.wakeMu.Unlock()
	return wasActive
}

// gateWakeWordVoice enforces wake-word activation on voice ingress paths.
// When wake-word mode is off, all utterances pass through unchanged.
// When asleep, utterances without the wake phrase are suppressed cleanly with
// zero DecisionsRouter, Planner, or OS action calls.
func (h *Hub) gateWakeWordVoice(
	clean string,
	sess *live.Session,
	turnSeq uint64,
	source string,
) (allowed bool, stripped string, wakeOnly bool) {
	if h == nil {
		return true, clean, false
	}
	st := h.currentSettings()
	if st.VoiceActivation != protocol.VoiceActivationWakeWord || st.PushToTalk {
		return true, clean, false
	}
	wakeWord := strings.TrimSpace(st.WakeWord)
	if wakeWord == "" {
		wakeWord = protocol.DefaultWakeWord
	}
	if source == "" {
		source = "voice"
	}

	matched, rem := MatchWakeWord(clean, wakeWord)
	if h.isWakeWindowActiveForSettings(st) {
		h.refreshWakeWindowIfActive()
		if matched {
			if rem == "" {
				if sess != nil {
					sess.SuppressTurn(turnSeq, "wake_word_ack")
				}
				return false, "", true
			}
			return true, rem, false
		}
		return true, clean, false
	}

	// Currently asleep in wake-word mode.
	if !matched {
		if sess != nil {
			sess.SuppressTurn(turnSeq, "wake_word_required")
		}
		h.sessionCtx.ExcludeFromMemory(clean)
		_, _ = h.store.RecordAudit("ambient_ignored", "suppressed voice without wake word", map[string]any{
			"source": source,
			"reason": "wake_word_required",
			"len":    len(clean),
		})
		ambientPayload := map[string]any{
			"type":   "ambient_ignored",
			"source": source,
			"reason": "wake_word_required",
		}
		if h.sessionCtx == nil || !h.sessionCtx.Snapshot().Denylisted {
			ambientPayload["text"] = truncateLog(clean, 80)
		}
		h.broadcastAll(ambientPayload)
		return false, "", false
	}

	// Wake phrase matched while asleep: activate window!
	h.activateWakeWindow()
	if rem == "" {
		if sess != nil {
			sess.SuppressTurn(turnSeq, "wake_word_ack")
		}
		_, _ = h.store.RecordAudit(
			"wake_word_activated",
			fmt.Sprintf("wake word activated (%s)", wakeWord),
			map[string]any{
				"source":    source,
				"wake_word": wakeWord,
				"wake_only": true,
			},
		)
		return false, "", true
	}
	_, _ = h.store.RecordAudit("wake_word_activated", fmt.Sprintf("wake word activated (%s)", wakeWord), map[string]any{
		"source":    source,
		"wake_word": wakeWord,
		"wake_only": false,
	})
	return true, rem, false
}
