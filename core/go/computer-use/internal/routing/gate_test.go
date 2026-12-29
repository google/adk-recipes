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

package routing_test

import (
	"sync"
	"testing"
	"time"

	"github.com/google/adk-recipes/core/go/computer-use/internal/fastpath"
	"github.com/google/adk-recipes/core/go/computer-use/internal/routing"
)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{now: time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func newTestGate(clk *fakeClock) *routing.UtteranceGate {
	return routing.NewUtteranceGate(fastpath.NewMatcherWithClock(clk.Now), clk.Now)
}

func TestCanonicalFilterOrderIdenticalAcrossAllSources(t *testing.T) {
	sources := []string{
		routing.SourceVoiceLive,
		routing.SourceVoiceSTT,
		routing.SourceTextTyped,
	}

	cases := []struct {
		name         string
		text         string
		wantKind     routing.GateKind
		wantIgnore   string
		wantHUD      string
		wantFastKind fastpath.Kind
		wantNorm     string
	}{
		{
			name:       "empty_whitespace",
			text:       "   \t\n  ",
			wantKind:   routing.GateIgnore,
			wantIgnore: routing.IgnoreEmpty,
			wantHUD:    "",
			wantNorm:   "",
		},
		{
			name:         "tier0_stop_preempts_ambient",
			text:         "Stop!",
			wantKind:     routing.GateFastpath,
			wantFastKind: fastpath.KindStop,
			wantNorm:     "stop",
		},
		{
			name:         "tier0_scroll_down_preempts_ambient",
			text:         "Scroll down.",
			wantKind:     routing.GateFastpath,
			wantFastKind: fastpath.KindAction,
			wantNorm:     "scroll down",
		},
		{
			name:         "tier0_clear_overlays_preempts_ambient",
			text:         "clear overlays",
			wantKind:     routing.GateFastpath,
			wantFastKind: fastpath.KindOverlayClear,
			wantNorm:     "clear overlays",
		},
		{
			name:         "tier0_multilingual_japanese_preempts_noise_filter",
			text:         "下へスクロール",
			wantKind:     routing.GateFastpath,
			wantFastKind: fastpath.KindAction,
			wantNorm:     "下へスクロール",
		},
		{
			name:         "tier0_multilingual_stop_preempts_noise_filter",
			text:         "停止",
			wantKind:     routing.GateFastpath,
			wantFastKind: fastpath.KindStop,
			wantNorm:     "停止",
		},
		{
			name:       "voice_noise_devanagari_breath",
			text:       "हम्म",
			wantKind:   routing.GateIgnore,
			wantIgnore: routing.IgnoreVoiceNoise,
			wantHUD:    routing.IgnoreVoiceNoise,
			wantNorm:   "हम्म",
		},
		{
			name:       "voice_noise_devanagari_hallucination",
			text:       "यानी कि बुलडॉग।",
			wantKind:   routing.GateIgnore,
			wantIgnore: routing.IgnoreVoiceNoise,
			wantHUD:    routing.IgnoreVoiceNoise,
			wantNorm:   "यानी कि बुलडॉग।",
		},
		{
			name:       "voice_noise_isolated_syllable_hmm",
			text:       "Hmm...",
			wantKind:   routing.GateIgnore,
			wantIgnore: routing.IgnoreVoiceNoise,
			wantHUD:    routing.IgnoreVoiceNoise,
			wantNorm:   "hmm",
		},
		{
			name:       "voice_noise_isolated_syllable_uhh",
			text:       "uhh",
			wantKind:   routing.GateIgnore,
			wantIgnore: routing.IgnoreVoiceNoise,
			wantHUD:    routing.IgnoreVoiceNoise,
			wantNorm:   "uhh",
		},
		{
			name:     "multilingual_short_reply_japanese_preserved",
			text:     "はい",
			wantKind: routing.GateProceed,
			wantNorm: "はい",
		},
		{
			name:     "multilingual_short_reply_korean_preserved",
			text:     "네",
			wantKind: routing.GateProceed,
			wantNorm: "네",
		},
		{
			name:     "multilingual_short_reply_chinese_preserved",
			text:     "好的",
			wantKind: routing.GateProceed,
			wantNorm: "好的",
		},
		{
			name:       "third_party_hey_alex",
			text:       "Hey Alex, can you delete the staging key on your machine?",
			wantKind:   routing.GateIgnore,
			wantIgnore: routing.IgnoreAddressedToOtherPerson,
			wantHUD:    routing.IgnoreAddressedToOtherPerson,
			wantNorm:   "hey alex, can you delete the staging key on your machine",
		},
		{
			name:       "third_party_hi_sarah",
			text:       "Hi Sarah, did you send the Q4 report?",
			wantKind:   routing.GateIgnore,
			wantIgnore: routing.IgnoreAddressedToOtherPerson,
			wantHUD:    routing.IgnoreAddressedToOtherPerson,
			wantNorm:   "hi sarah, did you send the q4 report",
		},
		{
			name:       "third_party_hey_marcus",
			text:       "Hey Marcus, check the Android build",
			wantKind:   routing.GateIgnore,
			wantIgnore: routing.IgnoreAddressedToOtherPerson,
			wantHUD:    routing.IgnoreAddressedToOtherPerson,
			wantNorm:   "hey marcus, check the android build",
		},
		{
			name:       "third_party_yo_mike",
			text:       "Yo Mike, grab lunch?",
			wantKind:   routing.GateIgnore,
			wantIgnore: routing.IgnoreAddressedToOtherPerson,
			wantHUD:    routing.IgnoreAddressedToOtherPerson,
			wantNorm:   "yo mike, grab lunch",
		},
		{
			name:     "asr_misheard_hey_dan_allowed",
			text:     "Hey Dan, switch to the Board tab.",
			wantKind: routing.GateProceed,
			wantNorm: "hey dan, switch to the board tab",
		},
		{
			name:     "asr_misheard_hey_dad_allowed",
			text:     "Hey Dad, can you open Google Docs for me?",
			wantKind: routing.GateProceed,
			wantNorm: "hey dad, can you open google docs for me",
		},
		{
			name:     "asr_misheard_hey_dave_allowed",
			text:     "Hey Dave, scroll down.",
			wantKind: routing.GateProceed,
			wantNorm: "hey dave, scroll down",
		},
		{
			name:     "assistant_address_computer_use_allowed",
			text:     "Hey ComputerUse, write a poem.",
			wantKind: routing.GateProceed,
			wantNorm: "hey computeruse, write a poem",
		},
		{
			name:       "hesitation_thinking_out_loud",
			text:       "Hmm let me think for a second...",
			wantKind:   routing.GateIgnore,
			wantIgnore: routing.IgnoreBareFiller,
			wantHUD:    routing.IgnoreBareFiller,
			wantNorm:   "hmm let me think for a second",
		},
		{
			name:       "hesitation_hold_on_let_me_think",
			text:       "Hold on, let me think.",
			wantKind:   routing.GateIgnore,
			wantIgnore: routing.IgnoreBareFiller,
			wantHUD:    routing.IgnoreBareFiller,
			wantNorm:   "hold on, let me think",
		},
		{
			name:       "slang_gratitude_thanks_a_bunch",
			text:       "Cool, appreciate it, thanks a bunch.",
			wantKind:   routing.GateIgnore,
			wantIgnore: routing.IgnoreBareFiller,
			wantHUD:    routing.IgnoreBareFiller,
			wantNorm:   "cool, appreciate it, thanks a bunch",
		},
		{
			name:       "slang_gratitude_many_thanks_cheers",
			text:       "Many thanks, cheers!",
			wantKind:   routing.GateIgnore,
			wantIgnore: routing.IgnoreBareFiller,
			wantHUD:    routing.IgnoreBareFiller,
			wantNorm:   "many thanks, cheers",
		},
		{
			name:       "slang_gratitude_all_good_no_worries",
			text:       "All good, no worries!",
			wantKind:   routing.GateIgnore,
			wantIgnore: routing.IgnoreBareFiller,
			wantHUD:    routing.IgnoreBareFiller,
			wantNorm:   "all good, no worries",
		},
		{
			name:       "cold_bare_okay_ignored_outside_reply_window",
			text:       "Okay.",
			wantKind:   routing.GateIgnore,
			wantIgnore: routing.IgnoreBareFiller,
			wantHUD:    routing.IgnoreBareFiller,
			wantNorm:   "okay",
		},
		{
			name:     "short_actionable_reply_yeah_go_for_it",
			text:     "Yeah, go for it.",
			wantKind: routing.GateProceed,
			wantNorm: "yeah, go for it",
		},
		{
			name:     "okay_prefixed_command_proceeds",
			text:     "Okay, write a poem.",
			wantKind: routing.GateProceed,
			wantNorm: "okay, write a poem",
		},
		{
			name:     "hesitation_prefixed_command_proceeds",
			text:     "Wait stop, actually just write three short lines about WebSockets instead.",
			wantKind: routing.GateProceed,
			wantNorm: "wait stop, actually just write three short lines about websockets instead",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var baseline routing.GateDecision
			for i, src := range sources {
				clk := newFakeClock()
				gate := newTestGate(clk)
				dec := gate.Evaluate(routing.UtteranceInput{
					Text:          tc.text,
					Source:        src,
					FilterAmbient: true,
				})
				if dec.Kind != tc.wantKind {
					t.Fatalf("source=%s: got Kind=%q, want %q (dec=%+v)", src, dec.Kind, tc.wantKind, dec)
				}
				if dec.IgnoreReason != tc.wantIgnore {
					t.Fatalf("source=%s: got IgnoreReason=%q, want %q", src, dec.IgnoreReason, tc.wantIgnore)
				}
				if dec.HUDReason != tc.wantHUD {
					t.Fatalf("source=%s: got HUDReason=%q, want %q", src, dec.HUDReason, tc.wantHUD)
				}
				if dec.NormalizedText != tc.wantNorm {
					t.Fatalf("source=%s: got NormalizedText=%q, want %q", src, dec.NormalizedText, tc.wantNorm)
				}
				if tc.wantKind == routing.GateFastpath && dec.FastpathResult.Kind != tc.wantFastKind {
					t.Fatalf(
						"source=%s: got FastpathResult.Kind=%q, want %q",
						src,
						dec.FastpathResult.Kind,
						tc.wantFastKind,
					)
				}
				if i == 0 {
					baseline = dec
				} else if dec.Kind != baseline.Kind || dec.IgnoreReason != baseline.IgnoreReason || dec.HUDReason != baseline.HUDReason || dec.NormalizedText != baseline.NormalizedText || dec.FastpathResult.Kind != baseline.FastpathResult.Kind {
					t.Fatalf("source drift between %s and %s: %+v vs %+v", sources[0], src, baseline, dec)
				}
			}
		})
	}
}

func TestTextTypedWithoutAmbientFilterSkipsAmbientChecks(t *testing.T) {
	clk := newFakeClock()
	gate := newTestGate(clk)

	for _, text := range []string{
		"Okay.",
		"Thanks.",
		"Hey Alex, draft an email to Sarah.",
		"Hmm let me think for a second...",
		"हम्म",
	} {
		dec := gate.Evaluate(routing.UtteranceInput{
			Text:          text,
			Source:        routing.SourceTextTyped,
			FilterAmbient: false,
		})
		if dec.Kind != routing.GateProceed {
			t.Fatalf(
				"text_typed %q with FilterAmbient=false: got Kind=%q (%q), want GateProceed",
				text,
				dec.Kind,
				dec.IgnoreReason,
			)
		}
	}

	// Tier-0 fastpaths still fire for typed text.
	for _, cmd := range []string{"stop", "scroll down", "clear overlays"} {
		dec := gate.Evaluate(routing.UtteranceInput{
			Text:          cmd,
			Source:        routing.SourceTextTyped,
			FilterAmbient: false,
		})
		if dec.Kind != routing.GateFastpath {
			t.Fatalf("text_typed fastpath %q: got Kind=%q, want GateFastpath", cmd, dec.Kind)
		}
	}
}

func TestAssistantReplyWindow12sPreservesShortRepliesWithoutWeakeningS8Guards(t *testing.T) {
	clk := newFakeClock()
	gate := newTestGate(clk)

	// Empty assistant reply must NOT open the 12s window.
	gate.NoteAssistantReply("   ")
	if gate.WithinAssistantReplyWindow() {
		t.Fatal("expected blank NoteAssistantReply not to open reply window")
	}

	// Before any assistant reply, bare "Okay." is ignored.
	dec := gate.Evaluate(routing.UtteranceInput{
		Text:          "Okay.",
		Source:        routing.SourceVoiceLive,
		FilterAmbient: true,
	})
	if dec.Kind != routing.GateIgnore || dec.IgnoreReason != routing.IgnoreBareFiller {
		t.Fatalf("cold 'Okay.': got %+v, want GateIgnore/bare_filler", dec)
	}

	// Assistant asks a question -> opens 12s reply window.
	gate.NoteAssistantReply("Should I submit the expense report now?")
	if !gate.WithinAssistantReplyWindow() {
		t.Fatal("expected WithinAssistantReplyWindow() == true immediately after NoteAssistantReply")
	}

	// At +5s and exact +12s boundary, short affirmative replies MUST proceed across all voice sources.
	for _, offset := range []time.Duration{5 * time.Second, 7 * time.Second} {
		clk.Advance(offset)
		for _, src := range []string{routing.SourceVoiceLive, routing.SourceVoiceSTT} {
			for _, reply := range []string{"Okay.", "Yes.", "Sure.", "Alright.", "Sounds good.", "Yeah, go for it."} {
				got := gate.Evaluate(routing.UtteranceInput{
					Text:          reply,
					Source:        src,
					FilterAmbient: true,
				})
				if got.Kind != routing.GateProceed {
					t.Fatalf("source=%s reply=%q inside 12s window: got %+v, want GateProceed", src, reply, got)
				}
			}
		}

		// S8 distractors MUST STILL be blocked even inside the active 12s reply window!
		s8Cases := []struct {
			text       string
			wantReason string
		}{
			{"Hey Alex, can you delete the staging key on your machine?", routing.IgnoreAddressedToOtherPerson},
			{
				"Hey Jessica, did you already book the restaurant for dinner tonight?",
				routing.IgnoreAddressedToOtherPerson,
			},
			{"Hey Bob, lunch?", routing.IgnoreAddressedToOtherPerson},
			{"Cool, appreciate it, thanks a bunch.", routing.IgnoreBareFiller},
			{"Many thanks, cheers!", routing.IgnoreBareFiller},
			{"Thanks.", routing.IgnoreBareFiller},
			{"Okay, thank you!", routing.IgnoreBareFiller},
			{"Hmm let me think for a second...", routing.IgnoreBareFiller},
			{"Hold on, let me think.", routing.IgnoreBareFiller},
		}
		for _, sc := range s8Cases {
			got := gate.Evaluate(routing.UtteranceInput{
				Text:          sc.text,
				Source:        routing.SourceVoiceLive,
				FilterAmbient: true,
			})
			if got.Kind != routing.GateIgnore || got.IgnoreReason != sc.wantReason || got.HUDReason != sc.wantReason {
				t.Fatalf("S8 distractor %q inside 12s window: got %+v, want GateIgnore/%s", sc.text, got, sc.wantReason)
			}
			if gate.ShouldPreserveAsAssistantReply(sc.text, false) {
				t.Fatalf("expected ShouldPreserveAsAssistantReply(%q) == false inside 12s window", sc.text)
			}
		}
	}

	// At +12s + 1ms, reply window has expired: bare "Okay." is ignored again,
	// while explicit "Yeah, go for it." still proceeds.
	clk.Advance(time.Millisecond)
	if gate.WithinAssistantReplyWindow() {
		t.Fatal("expected WithinAssistantReplyWindow() == false past 12s")
	}
	if got := gate.Evaluate(
		routing.UtteranceInput{Text: "Okay.", Source: routing.SourceVoiceLive, FilterAmbient: true},
	); got.Kind != routing.GateIgnore ||
		got.IgnoreReason != routing.IgnoreBareFiller {
		t.Fatalf("expired 'Okay.': got %+v, want GateIgnore/bare_filler", got)
	}
	if got := gate.Evaluate(
		routing.UtteranceInput{Text: "Yeah, go for it.", Source: routing.SourceVoiceLive, FilterAmbient: true},
	); got.Kind != routing.GateProceed {
		t.Fatalf("expired 'Yeah, go for it.': got %+v, want GateProceed", got)
	}
}

func TestPendingConfirmPreservesBareAcksOutsideReplyWindow(t *testing.T) {
	clk := newFakeClock()
	gate := newTestGate(clk)

	for _, ack := range []string{"Okay.", "Yes.", "Sure.", "Alright."} {
		got := gate.Evaluate(routing.UtteranceInput{
			Text:              ack,
			Source:            routing.SourceVoiceLive,
			FilterAmbient:     true,
			HasPendingConfirm: true,
		})
		if got.Kind != routing.GateProceed {
			t.Fatalf("pending confirm %q: got %+v, want GateProceed", ack, got)
		}
	}

	// Even with a pending confirm, third-party speech and thinking-out-loud hesitations stay ignored.
	if got := gate.Evaluate(routing.UtteranceInput{
		Text:              "Hey Alex, confirm that deploy?",
		Source:            routing.SourceVoiceLive,
		FilterAmbient:     true,
		HasPendingConfirm: true,
	}); got.Kind != routing.GateIgnore || got.IgnoreReason != routing.IgnoreAddressedToOtherPerson {
		t.Fatalf("pending confirm third-party: got %+v, want GateIgnore/addressed_to_other_person", got)
	}
	if got := gate.Evaluate(routing.UtteranceInput{
		Text:              "Hmm let me think for a second...",
		Source:            routing.SourceVoiceLive,
		FilterAmbient:     true,
		HasPendingConfirm: true,
	}); got.Kind != routing.GateIgnore || got.IgnoreReason != routing.IgnoreBareFiller {
		t.Fatalf("pending confirm hesitation: got %+v, want GateIgnore/bare_filler", got)
	}
}

func TestDirectionalSpeculativeDedupeAndTTL(t *testing.T) {
	clk := newFakeClock()
	gate := newTestGate(clk)

	// Direction 1: Speculative executed -> server voice (voice_live & voice_stt) deduplicates 1:1 within 2.5s.
	gate.RecordSpeculativeExecuted("scroll down")

	// Wrong direction (another speculative transcript) and typed text must NOT consume specMatches.
	if got := gate.Evaluate(
		routing.UtteranceInput{Text: "scroll down", Source: routing.SourceTextTyped},
	); got.Kind != routing.GateFastpath {
		t.Fatalf("text_typed must ignore speculative dedupe: got %+v", got)
	}
	if got := gate.Evaluate(
		routing.UtteranceInput{Text: "scroll down", Source: routing.SourceVoiceSpeculative, FilterAmbient: true},
	); got.Kind != routing.GateFastpath {
		t.Fatalf("speculative must not dedupe against itself: got %+v", got)
	}

	// Matching voice_live transcript within 2.5s (with punctuation/case variation) is deduplicated.
	clk.Advance(1500 * time.Millisecond)
	dup := gate.Evaluate(routing.UtteranceInput{
		Text:          "  Scroll down! ",
		Source:        routing.SourceVoiceLive,
		FilterAmbient: true,
	})
	if dup.Kind != routing.GateDuplicate || dup.IgnoreReason != routing.IgnoreSpeculativeDedupe ||
		dup.HUDReason != routing.IgnoreSpeculativeDedupe {
		t.Fatalf("expected GateDuplicate/speculative_dedupe, got %+v", dup)
	}

	// Immediate second voice_live transcript MUST NOT be deduplicated (1:1 consumption allows fast repeats).
	second := gate.Evaluate(routing.UtteranceInput{
		Text:          "Scroll down.",
		Source:        routing.SourceVoiceLive,
		FilterAmbient: true,
	})
	if second.Kind != routing.GateFastpath {
		t.Fatalf("second rapid spoken repeat should execute: got %+v", second)
	}

	// Queued 2x speculative matches dedupe 2x on voice_stt, then 3rd executes.
	gate.RecordSpeculativeExecuted("volume up")
	gate.RecordSpeculativeExecuted("volume up")
	for i := 0; i < 2; i++ {
		d := gate.Evaluate(
			routing.UtteranceInput{Text: "Volume up!", Source: routing.SourceVoiceSTT, FilterAmbient: true},
		)
		if d.Kind != routing.GateDuplicate {
			t.Fatalf("queued dedupe #%d: got %+v, want GateDuplicate", i+1, d)
		}
	}
	if d := gate.Evaluate(
		routing.UtteranceInput{Text: "Volume up!", Source: routing.SourceVoiceSTT, FilterAmbient: true},
	); d.Kind != routing.GateFastpath {
		t.Fatalf("3rd volume up after 2x dedupe: got %+v, want GateFastpath", d)
	}

	// Direction 2: Server voice executed -> late speculative STT deduplicates 1:1, while voice_live repeats pass.
	gate.RecordServerVoiceExecuted("scroll down")
	if d := gate.Evaluate(
		routing.UtteranceInput{Text: "scroll down", Source: routing.SourceVoiceLive, FilterAmbient: true},
	); d.Kind != routing.GateFastpath {
		t.Fatalf("server voice repeat must not dedupe against itself: got %+v", d)
	}
	if d := gate.Evaluate(
		routing.UtteranceInput{Text: "Scroll down.", Source: routing.SourceVoiceSpeculative, FilterAmbient: true},
	); d.Kind != routing.GateDuplicate ||
		d.IgnoreReason != routing.IgnoreSpeculativeDedupe {
		t.Fatalf("late speculative STT should dedupe against server voice: got %+v", d)
	}
	if d := gate.Evaluate(
		routing.UtteranceInput{Text: "scroll down", Source: routing.SourceVoiceSpeculative, FilterAmbient: true},
	); d.Kind != routing.GateFastpath {
		t.Fatalf("second speculative STT after 1:1 pop should execute: got %+v", d)
	}

	// TTL expiry past 2.5s.
	gate.RecordSpeculativeExecuted("clear overlays")
	gate.RecordServerVoiceExecuted("clear overlays")
	clk.Advance(routing.SpeculativeDedupeWindow + time.Millisecond)
	if d := gate.Evaluate(
		routing.UtteranceInput{Text: "clear overlays", Source: routing.SourceVoiceLive, FilterAmbient: true},
	); d.Kind != routing.GateFastpath {
		t.Fatalf("expired spec dedupe should not drop voice_live: got %+v", d)
	}
	if d := gate.Evaluate(
		routing.UtteranceInput{Text: "clear overlays", Source: routing.SourceVoiceSpeculative, FilterAmbient: true},
	); d.Kind != routing.GateFastpath {
		t.Fatalf("expired server dedupe should not drop voice_speculative: got %+v", d)
	}
}

func TestSpeculativeVoiceRejectsUnsafeTier0Commands(t *testing.T) {
	clk := newFakeClock()
	gate := newTestGate(clk)

	// Safe commands match GateFastpath on voice_speculative.
	for _, safe := range []string{"stop", "scroll down", "clear overlays", "volume up"} {
		dec := gate.Evaluate(routing.UtteranceInput{
			Text:          safe,
			Source:        routing.SourceVoiceSpeculative,
			FilterAmbient: true,
		})
		if dec.Kind != routing.GateFastpath {
			t.Fatalf("voice_speculative safe command %q: got %+v, want GateFastpath", safe, dec)
		}
	}

	// Mutating/destructive Tier-0 commands must NEVER return GateFastpath on voice_speculative.
	for _, unsafe := range []string{"undo", "redo", "reload", "new tab", "label hello"} {
		specDec := gate.Evaluate(routing.UtteranceInput{
			Text:          unsafe,
			Source:        routing.SourceVoiceSpeculative,
			FilterAmbient: true,
		})
		if specDec.Kind == routing.GateFastpath {
			t.Fatalf("voice_speculative unsafe command %q must NOT return GateFastpath: %+v", unsafe, specDec)
		}

		// Same command on finalized voice_live still fires Tier-0 fastpath.
		liveDec := gate.Evaluate(routing.UtteranceInput{
			Text:          unsafe,
			Source:        routing.SourceVoiceLive,
			FilterAmbient: true,
		})
		if liveDec.Kind != routing.GateFastpath {
			t.Fatalf("voice_live command %q: got %+v, want GateFastpath", unsafe, liveDec)
		}
	}
}

func TestDenylistedRedactsNormalizedTextOnIgnoredAndDuplicateDecisions(t *testing.T) {
	clk := newFakeClock()
	gate := newTestGate(clk)
	gate.RecordSpeculativeExecuted("scroll down")

	// Ignored third-party utterance inside a denylisted app redacts NormalizedText while preserving HUDReason.
	ign := gate.Evaluate(routing.UtteranceInput{
		Text:          "Hey Alex, read my 1Password master secret",
		Source:        routing.SourceVoiceLive,
		FilterAmbient: true,
		Denylisted:    true,
	})
	if ign.Kind != routing.GateIgnore || ign.IgnoreReason != routing.IgnoreAddressedToOtherPerson ||
		ign.HUDReason != routing.IgnoreAddressedToOtherPerson {
		t.Fatalf("denylisted ignore: got %+v", ign)
	}
	if ign.NormalizedText != "" {
		t.Fatalf("expected NormalizedText redacted when Denylisted=true on GateIgnore, got %q", ign.NormalizedText)
	}

	// Duplicate inside a denylisted app redacts NormalizedText while preserving HUDReason.
	dup := gate.Evaluate(routing.UtteranceInput{
		Text:          "scroll down",
		Source:        routing.SourceVoiceLive,
		FilterAmbient: true,
		Denylisted:    true,
	})
	if dup.Kind != routing.GateDuplicate || dup.IgnoreReason != routing.IgnoreSpeculativeDedupe ||
		dup.HUDReason != routing.IgnoreSpeculativeDedupe {
		t.Fatalf("denylisted duplicate: got %+v", dup)
	}
	if dup.NormalizedText != "" {
		t.Fatalf("expected NormalizedText redacted when Denylisted=true on GateDuplicate, got %q", dup.NormalizedText)
	}

	// Fastpath and Proceed still retain NormalizedText for execution.
	fp := gate.Evaluate(routing.UtteranceInput{
		Text:          "stop",
		Source:        routing.SourceVoiceLive,
		FilterAmbient: true,
		Denylisted:    true,
	})
	if fp.Kind != routing.GateFastpath || fp.NormalizedText != "stop" {
		t.Fatalf("denylisted fastpath: got %+v", fp)
	}
}

func TestResetClearsReplyWindowAndDedupeState(t *testing.T) {
	clk := newFakeClock()
	gate := newTestGate(clk)

	gate.NoteAssistantReply("Should I proceed?")
	gate.RecordSpeculativeExecuted("scroll down")
	gate.RecordServerVoiceExecuted("volume up")

	if !gate.WithinAssistantReplyWindow() {
		t.Fatal("expected active reply window before Reset")
	}

	gate.Reset()

	if gate.WithinAssistantReplyWindow() {
		t.Fatal("expected reply window cleared after Reset")
	}
	if d := gate.Evaluate(
		routing.UtteranceInput{Text: "Okay.", Source: routing.SourceVoiceLive, FilterAmbient: true},
	); d.Kind != routing.GateIgnore {
		t.Fatalf("expected 'Okay.' ignored after Reset, got %+v", d)
	}
	if d := gate.Evaluate(
		routing.UtteranceInput{Text: "scroll down", Source: routing.SourceVoiceLive, FilterAmbient: true},
	); d.Kind != routing.GateFastpath {
		t.Fatalf("expected specMatches cleared after Reset, got %+v", d)
	}
	if d := gate.Evaluate(
		routing.UtteranceInput{Text: "volume up", Source: routing.SourceVoiceSpeculative, FilterAmbient: true},
	); d.Kind != routing.GateFastpath {
		t.Fatalf("expected serverVoiceMatches cleared after Reset, got %+v", d)
	}
}

func TestShouldPreserveAsAssistantReply(t *testing.T) {
	clk := newFakeClock()
	gate := newTestGate(clk)

	// Short assistant reply preserved even cold.
	if !gate.ShouldPreserveAsAssistantReply("Yeah, go for it.", false) {
		t.Fatal("expected 'Yeah, go for it.' preserved cold")
	}
	// Active-goal live steering preserved even cold, while unrelated background
	// chatter ("Sweetheart.", "Dinner's ready.", "Hey Alex...") MUST be ignored
	// so it never cancels an in-flight turn.
	for _, steering := range []string{
		"All the colors have to be different.",
		"Wait stop",
		"No, skip that",
		"Actually do something else",
		"Hold on",
		"Don't click that",
		"Cancel",
		"Why did you skip that?",
		"Go ahead",
		"Try again",
	} {
		if !gate.ShouldPreserveAsAssistantReply(steering, true) {
			t.Fatalf("expected active-goal steering %q preserved", steering)
		}
	}
	for _, ambient := range []string{
		"Sweetheart.",
		"Dinner's ready.",
		"Honey, come here.",
		"Hey Alex, can you check that?",
		"Hold on let me think for a second",
		"Wait, uh",
		"Um, so",
		"Hold on, um",
	} {
		if gate.ShouldPreserveAsAssistantReply(ambient, true) {
			t.Fatalf("expected ambient chatter %q NOT preserved during active goal", ambient)
		}
	}
	if gate.ShouldPreserveAsAssistantReply("All the colors have to be different.", false) {
		t.Fatal("expected non-reply utterance not preserved cold without active goal")
	}

	// Inside 12s reply window: brief conversational follow-ups preserved.
	gate.NoteAssistantReply("I will start formatting each line now.")
	clk.Advance(3 * time.Second)
	for _, brief := range []string{"Do it please.", "Start with the second line instead", "Okay."} {
		if !gate.ShouldPreserveAsAssistantReply(brief, false) {
			t.Fatalf("expected %q preserved within 12s reply window", brief)
		}
	}

	// Past 12s (at 20s): brief reply expires, while direct complaint within 45s is still preserved.
	clk.Advance(17 * time.Second)
	if gate.ShouldPreserveAsAssistantReply("Start with the second line instead", false) {
		t.Fatal("expected brief reply NOT preserved past 12s")
	}
	if !gate.ShouldPreserveAsAssistantReply("Why didn't you save the file?", false) {
		t.Fatal("expected direct assistant complaint preserved within 45s")
	}
}

func TestDirectedFalseNotOverriddenByForeignOrBareNoInReplyWindow(t *testing.T) {
	clk := newFakeClock()
	gate := newTestGate(clk)

	// Bare "No." / "Nope." with NO active goal and NO pending question must NOT
	// override DecisionsRouter directed=false (prevents typing/clicking on ambient "No.").
	for _, bareNo := range []string{"No.", "Nope.", "no"} {
		if gate.ShouldPreserveAsAssistantReply(bareNo, false) {
			t.Fatalf("expected bare %q NOT preserved cold without active goal or assistant question", bareNo)
		}
	}

	// After a normal turn completion ("turn_done" / "Done."), unrelated foreign
	// room conversation within 12s MUST NOT override DecisionsRouter directed=false!
	gate.NoteAssistantReply("turn_done")
	clk.Advance(2 * time.Second)
	for _, chatter := range []string{
		"Secondo me va bene",
		"Guarda il meteo.",
		"Riproviamo domani.",
		"Andiamo fuori.",
		"Das ist gut.",
		"C'est parfait.",
		"No.",
		"Dinner's ready.",
		"Sweetheart.",
	} {
		if gate.ShouldPreserveAsAssistantReply(chatter, false) {
			t.Fatalf("expected ambient/foreign %q NOT preserved after turn_done", chatter)
		}
	}

	// When the assistant actually asked a question, bare "No." IS preserved!
	gate.NoteAssistantReply("Should I submit the report now?")
	clk.Advance(2 * time.Second)
	if !gate.ShouldPreserveAsAssistantReply("No.", false) {
		t.Fatal("expected 'No.' preserved when directly answering an assistant question")
	}
	if gate.ShouldPreserveAsAssistantReply("Secondo me va bene", false) {
		t.Fatal("expected unrelated foreign room chatter still NOT preserved even after a question")
	}
}

func TestBareNegativeNotPreservedWithoutQuestionOrConfirm(t *testing.T) {
	clk := newFakeClock()
	gate := newTestGate(clk)

	// Even with hasActiveGoal=true, bare "No." / "Nope." MUST NOT be preserved
	// unless the assistant actually asked a question within the 12s reply window
	// (pending physical confirmations are handled by Hub.hasPendingConfirm()).
	for _, bareNo := range []string{"No.", "Nope.", "no", "nah"} {
		if gate.ShouldPreserveAsAssistantReply(bareNo, true) {
			t.Fatalf("expected bare negative %q NOT preserved solely on hasActiveGoal=true", bareNo)
		}
	}

	// Declarative completion does not arm question window.
	gate.NoteAssistantReply("Done.")
	clk.Advance(1 * time.Second)
	if gate.ShouldPreserveAsAssistantReply("No.", true) {
		t.Fatal("expected bare 'No.' NOT preserved after declarative reply even with hasActiveGoal=true")
	}

	// Explicit assistant question within 12s DOES preserve bare "No.".
	gate.NoteAssistantReply("Should I click Send?")
	clk.Advance(1 * time.Second)
	if !gate.ShouldPreserveAsAssistantReply("No.", true) {
		t.Fatal("expected bare 'No.' preserved when directly answering an assistant question")
	}
}

func TestNilMatcherAndConcurrentSafety(t *testing.T) {
	gate := routing.NewUtteranceGate(nil, nil)
	dec := gate.Evaluate(routing.UtteranceInput{
		Text:          "scroll down",
		Source:        routing.SourceVoiceLive,
		FilterAmbient: true,
	})
	if dec.Kind != routing.GateProceed {
		t.Fatalf("nil matcher should skip Tier-0 and proceed, got %+v", dec)
	}

	// Concurrent stress test under -race.
	clk := newFakeClock()
	concGate := newTestGate(clk)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				switch (id + j) % 6 {
				case 0:
					concGate.NoteAssistantReply("Should I continue?")
				case 1:
					concGate.RecordSpeculativeExecuted("scroll down")
				case 2:
					concGate.RecordServerVoiceExecuted("volume up")
				case 3:
					_ = concGate.Evaluate(
						routing.UtteranceInput{
							Text:          "Scroll down.",
							Source:        routing.SourceVoiceLive,
							FilterAmbient: true,
						},
					)
				case 4:
					_ = concGate.ShouldPreserveAsAssistantReply("Okay.", j%2 == 0)
				case 5:
					if j%25 == 0 {
						concGate.Reset()
					}
				}
			}
		}(i)
	}
	wg.Wait()
}

func TestUtteranceGateServerVoiceEchoDedupe(t *testing.T) {
	now := time.Date(2026, 12, 17, 9, 45, 33, 0, time.UTC)
	gate := routing.NewUtteranceGate(fastpath.NewMatcher(), func() time.Time { return now })

	first := gate.Evaluate(
		routing.UtteranceInput{Text: "auf in Google Chrome", Source: routing.SourceVoiceLive, FilterAmbient: true},
	)
	if first.Kind != routing.GateFastpath || first.FastpathResult.Action.Kind != "open_app" {
		t.Fatalf("expected first 'auf in Google Chrome' -> GateFastpath(open_app), got %+v", first)
	}
	// Identical replay 3s later must be suppressed as duplicate.
	now = now.Add(3 * time.Second)
	dup := gate.Evaluate(
		routing.UtteranceInput{Text: "auf in Google Chrome", Source: routing.SourceVoiceLive, FilterAmbient: true},
	)
	if dup.Kind != routing.GateDuplicate {
		t.Fatalf("expected identical replay within 3.5s -> GateDuplicate, got %+v", dup)
	}
	// Explicit repeatable command ("scroll down") must NOT be suppressed.
	s1 := gate.Evaluate(
		routing.UtteranceInput{Text: "scroll down", Source: routing.SourceVoiceLive, FilterAmbient: true},
	)
	now = now.Add(500 * time.Millisecond)
	s2 := gate.Evaluate(
		routing.UtteranceInput{Text: "scroll down", Source: routing.SourceVoiceLive, FilterAmbient: true},
	)
	if s1.Kind != routing.GateFastpath || s2.Kind != routing.GateFastpath {
		t.Fatalf("expected repeatable 'scroll down' to pass both times, got s1=%+v s2=%+v", s1, s2)
	}
}

func TestUtteranceGateRecentSingleWordEcho(t *testing.T) {
	now := time.Date(2026, 12, 17, 21, 10, 0, 0, time.UTC)
	gate := routing.NewUtteranceGate(fastpath.NewMatcher(), func() time.Time { return now })

	// 1. Multi-word voice turn proceeds and records its tokens.
	d1 := gate.Evaluate(routing.UtteranceInput{
		Text:          "I would like to open a new issue on the AcmeTool repo.",
		Source:        routing.SourceVoiceLive,
		FilterAmbient: true,
	})
	if d1.Kind != routing.GateProceed {
		t.Fatalf("expected multi-word turn to proceed, got %+v", d1)
	}

	// 2. Stray single-word Live ASR momentum echo 8s later while idle MUST be suppressed.
	now = now.Add(8 * time.Second)
	echo := gate.Evaluate(routing.UtteranceInput{
		Text:          "AcmeTool",
		Source:        routing.SourceVoiceLive,
		FilterAmbient: true,
	})
	if echo.Kind != routing.GateDuplicate {
		t.Fatalf("expected stray 1-word echo within 15s while idle -> GateDuplicate, got %+v", echo)
	}

	// 3. Single-word Tier-0 commands ("Stop", "Undo") must STILL fire immediately.
	stopDec := gate.Evaluate(routing.UtteranceInput{
		Text:          "Stop",
		Source:        routing.SourceVoiceLive,
		FilterAmbient: true,
	})
	if stopDec.Kind != routing.GateFastpath {
		t.Fatalf("expected Tier-0 'Stop' -> GateFastpath, got %+v", stopDec)
	}

	// 4. If the assistant explicitly asked a question, a 1-word answer matching an earlier token MUST proceed!
	gate.NoteAssistantReply("Which repository did you want: AcmeTool or BetaTool?")
	now = now.Add(2 * time.Second)
	reply := gate.Evaluate(routing.UtteranceInput{
		Text:          "AcmeTool",
		Source:        routing.SourceVoiceLive,
		FilterAmbient: true,
	})
	if reply.Kind != routing.GateProceed {
		t.Fatalf("expected 1-word answer to assistant question -> GateProceed, got %+v", reply)
	}

	// 5. After >15s window expires, a single word is no longer suppressed as a stale echo.
	now = now.Add(20 * time.Second)
	later := gate.Evaluate(routing.UtteranceInput{
		Text:          "AcmeTool",
		Source:        routing.SourceVoiceLive,
		FilterAmbient: true,
	})
	if later.Kind != routing.GateProceed {
		t.Fatalf("expected single word after 15s window -> GateProceed, got %+v", later)
	}
}

func TestNonLatinShortCommandsRespectSTTLanguagesAndActiveTurn(t *testing.T) {
	commands := []struct {
		lang string
		text string
	}{
		{"ru-RU", "Стоп!"},
		{"ko-KR", "멈춰"},
		{"zh-CN", "停下来"},
		{"ar-SA", "توقف"},
		{"hi-IN", "रुको"},
		{"ja-JP", "送信しないで"},
	}

	// 1. Default English-only ("") while idle still drops stray Devanagari hallucinations.
	t.Setenv("ADK_COMPUTER_USE_STT_LANGUAGES", "")
	clk := newFakeClock()
	gate := newTestGate(clk)
	for _, noise := range []string{"हम्म", "यानी कि बुलडॉग।"} {
		dec := gate.Evaluate(routing.UtteranceInput{
			Text:          noise,
			Source:        routing.SourceVoiceLive,
			FilterAmbient: true,
		})
		if dec.Kind != routing.GateIgnore || dec.IgnoreReason != routing.IgnoreVoiceNoise {
			t.Fatalf("default English idle %q: got %+v, want GateIgnore/voice_noise", noise, dec)
		}
	}

	// 2. Latin-only multi-language config ("en-US,es-ES") still drops stray Devanagari when idle.
	t.Setenv("ADK_COMPUTER_USE_STT_LANGUAGES", "en-US,es-ES")
	decLatin := gate.Evaluate(routing.UtteranceInput{
		Text:          "यानी कि बुलडॉग।",
		Source:        routing.SourceVoiceLive,
		FilterAmbient: true,
	})
	if decLatin.Kind != routing.GateIgnore || decLatin.IgnoreReason != routing.IgnoreVoiceNoise {
		t.Fatalf("en-US,es-ES idle Devanagari: got %+v, want GateIgnore/voice_noise", decLatin)
	}

	// 3. ADK_COMPUTER_USE_STT_LANGUAGES=auto preserves all short non-Latin commands (idle & active).
	t.Setenv("ADK_COMPUTER_USE_STT_LANGUAGES", "auto")
	for _, tc := range commands {
		for _, active := range []bool{false, true} {
			g := routing.NewUtteranceGate(nil, clk.Now)
			dec := g.Evaluate(routing.UtteranceInput{
				Text:          tc.text,
				Source:        routing.SourceVoiceLive,
				FilterAmbient: true,
				HasActiveGoal: active,
			})
			if dec.Kind != routing.GateProceed {
				t.Fatalf("auto active=%v %q: got %+v, want GateProceed", active, tc.text, dec)
			}
		}
	}
	// Isolated vocal hesitations ("hmm", "uhh") are still filtered under auto.
	if dec := gate.Evaluate(routing.UtteranceInput{
		Text:          "uhh",
		Source:        routing.SourceVoiceLive,
		FilterAmbient: true,
	}); dec.Kind != routing.GateIgnore || dec.IgnoreReason != routing.IgnoreVoiceNoise {
		t.Fatalf("auto 'uhh': got %+v, want GateIgnore/voice_noise", dec)
	}

	// 4. Specific non-Latin STT language tags (and mixed en-US,<lang>) preserve short non-Latin commands.
	for _, tc := range commands {
		t.Setenv("ADK_COMPUTER_USE_STT_LANGUAGES", "en-US,"+tc.lang)
		g := routing.NewUtteranceGate(nil, clk.Now)
		dec := g.Evaluate(routing.UtteranceInput{
			Text:          tc.text,
			Source:        routing.SourceVoiceLive,
			FilterAmbient: true,
		})
		if dec.Kind != routing.GateProceed {
			t.Fatalf("STT_LANGUAGES=en-US,%s %q: got %+v, want GateProceed", tc.lang, tc.text, dec)
		}
	}

	// 5. Under English-only STT, Devanagari hallucinations remain filtered as voice_noise
	// even when HasActiveGoal or HasPendingConfirm is true (prevents interrupting active English turns).
	t.Setenv("ADK_COMPUTER_USE_STT_LANGUAGES", "")
	for _, noise := range []string{"हम्म", "यानी कि बुलडॉग।"} {
		for _, flag := range []struct {
			name    string
			active  bool
			confirm bool
		}{
			{"HasActiveGoal", true, false},
			{"HasPendingConfirm", false, true},
		} {
			g := routing.NewUtteranceGate(nil, clk.Now)
			dec := g.Evaluate(routing.UtteranceInput{
				Text:              noise,
				Source:            routing.SourceVoiceLive,
				FilterAmbient:     true,
				HasActiveGoal:     flag.active,
				HasPendingConfirm: flag.confirm,
			})
			if dec.Kind != routing.GateIgnore || dec.IgnoreReason != routing.IgnoreVoiceNoise {
				t.Fatalf("English-only %s %q: got %+v, want GateIgnore/voice_noise", flag.name, noise, dec)
			}
		}
	}

	// 6. Under auto or matching non-Latin STT tags, short non-Latin commands proceed during
	// HasActiveGoal and HasPendingConfirm.
	for _, tc := range commands {
		for _, envVal := range []string{"auto", tc.lang, "en-US," + tc.lang} {
			t.Setenv("ADK_COMPUTER_USE_STT_LANGUAGES", envVal)
			for _, flag := range []struct {
				name    string
				active  bool
				confirm bool
			}{
				{"HasActiveGoal", true, false},
				{"HasPendingConfirm", false, true},
			} {
				g := routing.NewUtteranceGate(nil, clk.Now)
				dec := g.Evaluate(routing.UtteranceInput{
					Text:              tc.text,
					Source:            routing.SourceVoiceLive,
					FilterAmbient:     true,
					HasActiveGoal:     flag.active,
					HasPendingConfirm: flag.confirm,
				})
				if dec.Kind != routing.GateProceed {
					t.Fatalf("STT_LANGUAGES=%s %s %q: got %+v, want GateProceed", envVal, flag.name, tc.text, dec)
				}
			}
		}
	}

	// 7. BCP-47 explicit script subtag handling (sr-Latn-RS filters idle noise; sr-Cyrl-RS allows non-Latin).
	t.Setenv("ADK_COMPUTER_USE_STT_LANGUAGES", "sr-Latn-RS")
	if dec := routing.NewUtteranceGate(nil, clk.Now).Evaluate(routing.UtteranceInput{
		Text:          "हम्म",
		Source:        routing.SourceVoiceLive,
		FilterAmbient: true,
	}); dec.Kind != routing.GateIgnore || dec.IgnoreReason != routing.IgnoreVoiceNoise {
		t.Fatalf("sr-Latn-RS idle Devanagari: got %+v, want GateIgnore/voice_noise", dec)
	}
	t.Setenv("ADK_COMPUTER_USE_STT_LANGUAGES", "sr-Cyrl-RS")
	if dec := routing.NewUtteranceGate(nil, clk.Now).Evaluate(routing.UtteranceInput{
		Text:          "Стоп!",
		Source:        routing.SourceVoiceLive,
		FilterAmbient: true,
	}); dec.Kind != routing.GateProceed {
		t.Fatalf("sr-Cyrl-RS 'Стоп!': got %+v, want GateProceed", dec)
	}
}
