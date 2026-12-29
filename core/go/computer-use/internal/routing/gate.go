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

// Package routing implements the canonical in-process utterance gate for
// filtering, Tier-0 fast-path preemption, conversational reply-window
// preservation, and directional speculative STT deduplication across all
// voice and text input sources.
package routing

import (
	"os"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/google/adk-recipes/core/go/computer-use/internal/fastpath"
)

const (
	// Input sources accepted by UtteranceInput.Source.
	SourceVoiceLive        = "voice_live"
	SourceVoiceSTT         = "voice_stt"
	SourceVoiceSpeculative = "voice_speculative"
	SourceTextTyped        = "text_typed"

	// SpeculativeDedupeWindow is the directional deduplication TTL between
	// on-device speculative STT and server voice transcripts.
	SpeculativeDedupeWindow = 2500 * time.Millisecond

	// ServerVoiceEchoDedupeWindow suppresses identical back-to-back server
	// voice replays emitted by Gemini Live within 3.5s (except repeatable commands).
	ServerVoiceEchoDedupeWindow = 3500 * time.Millisecond

	// SingleWordEchoWindow suppresses stray 1-word streaming ASR momentum
	// hallucinations echoing a token from the immediately preceding multi-word
	// voice turn while idle and not answering an assistant question.
	SingleWordEchoWindow = 15 * time.Second

	// AssistantReplyWindow is the conversational follow-up window after an
	// assistant reply during which short replies like "okay" or "yes" are
	// preserved instead of dropped as bare ambient fillers.
	AssistantReplyWindow = 12 * time.Second

	assistantComplaintWindow = 45 * time.Second
	maxDedupeEntriesPerKey   = 8
)

// GateKind identifies the routing decision produced by UtteranceGate.Evaluate.
type GateKind string

const (
	GateProceed   GateKind = "proceed"
	GateFastpath  GateKind = "fastpath"
	GateIgnore    GateKind = "ignore"
	GateDuplicate GateKind = "duplicate"
)

// Canonical ignore and duplicate reasons returned in GateDecision.IgnoreReason
// and GateDecision.HUDReason.
const (
	IgnoreEmpty                  = "empty"
	IgnoreVoiceNoise             = "voice_noise"
	IgnoreAddressedToOtherPerson = "addressed_to_other_person"
	IgnoreBareFiller             = "bare_filler"
	IgnoreSpeculativeDedupe      = "speculative_dedupe"
)

// UtteranceInput carries a single user utterance and its ambient/safety context
// for canonical evaluation by UtteranceGate.
type UtteranceInput struct {
	Text              string
	Source            string // "voice_live" | "voice_stt" | "voice_speculative" | "text_typed"
	FilterAmbient     bool
	HasActiveGoal     bool
	HasPendingConfirm bool
	Denylisted        bool
}

// GateDecision is the deterministic result of evaluating one UtteranceInput.
type GateDecision struct {
	Kind           GateKind
	IgnoreReason   string // "empty" | "voice_noise" | "addressed_to_other_person" | "bare_filler" | "speculative_dedupe"
	FastpathResult fastpath.Result
	NormalizedText string
	HUDReason      string
}

// UtteranceGate enforces one canonical filtering, Tier-0 matching, reply-window,
// and directional speculative deduplication pipeline across all input sources.
type UtteranceGate struct {
	matcher *fastpath.Matcher
	clock   func() time.Time

	mu                         sync.Mutex
	specMatches                map[string][]time.Time
	serverVoiceMatches         map[string][]time.Time
	lastServerVoiceNorm        string
	lastServerVoiceAt          time.Time
	lastSpokenTurnNorm         string
	lastSpokenTurnAt           time.Time
	lastAssistantReplyAt       time.Time
	lastAssistantAskedQuestion bool
}

// NewUtteranceGate creates an in-process UtteranceGate. If matcher is nil,
// Tier-0 fast-path matching is skipped. If clock is nil, time.Now is used.
func NewUtteranceGate(matcher *fastpath.Matcher, clock func() time.Time) *UtteranceGate {
	if clock == nil {
		clock = time.Now
	}
	return &UtteranceGate{
		matcher: matcher,
		clock:   clock,
	}
}

func (g *UtteranceGate) now() time.Time {
	if g.clock != nil {
		return g.clock()
	}
	return time.Now()
}

// Evaluate applies the single canonical utterance gate order across all sources:
//  1. Trim/empty check.
//  2. Directional speculative dedupe check (2.5s TTL, 1:1 consumption).
//  3. Tier-0 fastpath.Matcher.Match before ambient/filler filters.
//  4. If FilterAmbient: noise hallucination -> third-party speech ->
//     bare hesitation / slang-gratitude filler (preserving pending confirms,
//     the 12s assistant reply window, and fastpath.IsShortAssistantReply).
//  5. Otherwise GateProceed.
func (g *UtteranceGate) Evaluate(in UtteranceInput) GateDecision {
	clean := strings.TrimSpace(in.Text)
	if clean == "" {
		return GateDecision{
			Kind:         GateIgnore,
			IgnoreReason: IgnoreEmpty,
		}
	}

	norm := normalizeSpeculativeText(clean)
	src := normalizeSource(in.Source)

	// Step 2: Directional speculative dedupe (2.5s TTL, 1:1 pop) and identical
	// back-to-back server voice echo dedupe (3.5s TTL, skipping repeatable commands).
	if g.consumeDirectionalDuplicate(src, norm) || g.checkAndRecordServerEcho(src, norm) {
		return g.ignoredDecision(GateDuplicate, IgnoreSpeculativeDedupe, norm, in.Denylisted)
	}

	// Step 3: Tier-0 local matcher (<10us) runs BEFORE ambient/noise filters so
	// crisp commands ("stop", "scroll down", "clear overlays", multilingual
	// fastpaths) always win immediately.
	if g.matcher != nil {
		if hit, matched := g.matcher.Match(clean); matched {
			if src != SourceVoiceSpeculative || hit.SafeForSpeculativeSTT() {
				return GateDecision{
					Kind:           GateFastpath,
					FastpathResult: hit,
					NormalizedText: norm,
				}
			}
		}
	}

	// Step 4: Canonical ambient filtering when enabled for the utterance source.
	if in.FilterAmbient {
		if isVoiceNoiseHallucination(clean) {
			return g.ignoredDecision(GateIgnore, IgnoreVoiceNoise, norm, in.Denylisted)
		}
		if isAddressedToOtherPerson(clean) {
			return g.ignoredDecision(GateIgnore, IgnoreAddressedToOtherPerson, norm, in.Denylisted)
		}
		if g.shouldIgnoreBareFiller(clean, in.HasPendingConfirm) {
			return g.ignoredDecision(GateIgnore, IgnoreBareFiller, norm, in.Denylisted)
		}
		// Guard against streaming Live ASR momentum hallucinations that echo a
		// single non-command noun/word from the immediately preceding voice turn
		// (within 15s) while no goal is running and no question is awaiting reply.
		if !in.HasActiveGoal && !in.HasPendingConfirm && g.isRecentSingleWordEcho(src, norm) {
			return g.ignoredDecision(GateDuplicate, IgnoreSpeculativeDedupe, norm, in.Denylisted)
		}
	}

	// Step 5: Proceed to DecisionsRouter / Planner.
	g.recordSpokenTurn(src, norm)
	return GateDecision{
		Kind:           GateProceed,
		NormalizedText: norm,
	}
}

func (g *UtteranceGate) ignoredDecision(kind GateKind, reason, norm string, denylisted bool) GateDecision {
	outNorm := norm
	if denylisted {
		// Never leak utterances captured inside denylisted apps to HUD/telemetry.
		outNorm = ""
	}
	return GateDecision{
		Kind:           kind,
		IgnoreReason:   reason,
		NormalizedText: outNorm,
		HUDReason:      reason,
	}
}

// NoteAssistantReply refreshes the 12-second conversational reply window when
// the assistant speaks or replies so short follow-ups like "okay" or "yes" are
// preserved instead of dropped as ambient fillers.
func (g *UtteranceGate) NoteAssistantReply(text string) {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return
	}
	askedQuestion := strings.ContainsAny(trimmed, "?？")
	now := g.now()
	g.mu.Lock()
	g.lastAssistantReplyAt = now
	g.lastAssistantAskedQuestion = askedQuestion
	g.mu.Unlock()
}

// WithinAssistantReplyWindow reports whether the clock is within the 12-second
// conversational reply window since the last assistant reply.
func (g *UtteranceGate) WithinAssistantReplyWindow() bool {
	g.mu.Lock()
	last := g.lastAssistantReplyAt
	g.mu.Unlock()
	if last.IsZero() {
		return false
	}
	elapsed := g.now().Sub(last)
	return elapsed >= 0 && elapsed <= AssistantReplyWindow
}

// WithinQuestionReplyWindow reports whether the assistant asked a question
// within the last 12 seconds (vs a declarative completion like "Done.").
func (g *UtteranceGate) WithinQuestionReplyWindow() bool {
	g.mu.Lock()
	last := g.lastAssistantReplyAt
	askedQ := g.lastAssistantAskedQuestion
	g.mu.Unlock()
	if !askedQ || last.IsZero() {
		return false
	}
	elapsed := g.now().Sub(last)
	return elapsed >= 0 && elapsed <= AssistantReplyWindow
}

// ShouldPreserveAsAssistantReply reports whether an utterance classified as
// ambient by a downstream router should still be preserved because it is a
// short assistant reply, active-goal steering, a post-turn complaint, or a
// brief conversational reply within the 12-second reply window.
func (g *UtteranceGate) ShouldPreserveAsAssistantReply(text string, hasActiveGoal bool) bool {
	clean := strings.TrimSpace(text)
	if clean == "" || isVoiceNoiseHallucination(clean) || isAddressedToOtherPerson(clean) ||
		isThinkingOutLoudHesitation(clean) {
		return false
	}
	if IsBareNegativeReply(clean) {
		g.mu.Lock()
		askedQ := g.lastAssistantAskedQuestion
		g.mu.Unlock()
		return askedQ && g.WithinAssistantReplyWindow()
	}
	if isBareAcknowledgementFiller(clean) {
		return g.WithinAssistantReplyWindow() && fastpath.IsShortAssistantReply(clean)
	}
	if fastpath.IsShortAssistantReply(clean) {
		return true
	}
	if hasActiveGoal {
		if isInFlightSteeringUtterance(clean) {
			return true
		}
	}
	if isAlwaysDirectAttentionCall(clean) {
		return true
	}
	if g.withinComplaintWindow() && isDirectAssistantFeedbackComplaint(clean) {
		return true
	}
	if hasActiveGoal || !g.WithinAssistantReplyWindow() {
		return false
	}
	return isBriefConversationalReply(clean)
}

func (g *UtteranceGate) withinComplaintWindow() bool {
	g.mu.Lock()
	last := g.lastAssistantReplyAt
	g.mu.Unlock()
	if last.IsZero() {
		return false
	}
	elapsed := g.now().Sub(last)
	return elapsed >= 0 && elapsed <= assistantComplaintWindow
}

// RecordSpeculativeExecuted records a phrase executed by on-device speculative
// STT so a matching server voice transcript within 2.5s is deduplicated 1:1.
func (g *UtteranceGate) RecordSpeculativeExecuted(text string) {
	norm := normalizeSpeculativeText(text)
	if norm == "" {
		return
	}
	now := g.now()
	g.mu.Lock()
	g.specMatches = appendDedupeTimestamp(g.specMatches, norm, now)
	g.mu.Unlock()
}

// HasSpeculativeDuplicate reports whether text matches a recent on-device
// speculative STT execution within SpeculativeDedupeWindow without consuming
// the entry. Used by unpunctuated rolling partial probes so an extending
// utterance is not truncated while an exact-match final is still deduplicated
// 1:1 by Evaluate.
func (g *UtteranceGate) HasSpeculativeDuplicate(text string) bool {
	norm := normalizeSpeculativeText(text)
	if norm == "" {
		return false
	}
	now := g.now()
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.specMatches) == 0 {
		return false
	}
	ts := pruneDedupeTimestamps(g.specMatches[norm], now)
	if len(ts) == 0 {
		delete(g.specMatches, norm)
		return false
	}
	g.specMatches[norm] = ts
	return true
}

// ConsumeSpeculativeDuplicate reports whether text matches a recent on-device
// speculative STT execution within SpeculativeDedupeWindow, consuming one
// matching entry 1:1 when true.
func (g *UtteranceGate) ConsumeSpeculativeDuplicate(text string) bool {
	norm := normalizeSpeculativeText(text)
	if norm == "" {
		return false
	}
	return g.consumeDirectionalDuplicate(SourceVoiceLive, norm)
}

// RecordServerVoiceExecuted records a phrase executed by server voice STT/Live
// so a late speculative STT transcript within 2.5s is deduplicated 1:1 without
// blocking consecutive spoken repeats.
func (g *UtteranceGate) RecordServerVoiceExecuted(text string) {
	norm := normalizeSpeculativeText(text)
	if norm == "" {
		return
	}
	now := g.now()
	g.mu.Lock()
	g.serverVoiceMatches = appendDedupeTimestamp(g.serverVoiceMatches, norm, now)
	if len(strings.Fields(norm)) >= 2 {
		g.lastSpokenTurnNorm = norm
		g.lastSpokenTurnAt = now
	}
	g.mu.Unlock()
}

// Reset clears all deduplication history and resets the assistant reply window.
func (g *UtteranceGate) Reset() {
	g.mu.Lock()
	g.specMatches = nil
	g.serverVoiceMatches = nil
	g.lastServerVoiceNorm = ""
	g.lastServerVoiceAt = time.Time{}
	g.lastSpokenTurnNorm = ""
	g.lastSpokenTurnAt = time.Time{}
	g.lastAssistantReplyAt = time.Time{}
	g.lastAssistantAskedQuestion = false
	g.mu.Unlock()
}

func (g *UtteranceGate) recordSpokenTurn(src, norm string) {
	if (src != SourceVoiceLive && src != SourceVoiceSTT) || len(strings.Fields(norm)) < 2 {
		return
	}
	now := g.now()
	g.mu.Lock()
	g.lastSpokenTurnNorm = norm
	g.lastSpokenTurnAt = now
	g.mu.Unlock()
}

// isRecentSingleWordEcho detects a lone non-command token echoed by streaming
// Live ASR from the immediately preceding multi-word voice turn within
// SingleWordEchoWindow (15s), when no assistant question is awaiting a reply.
func (g *UtteranceGate) isRecentSingleWordEcho(src, norm string) bool {
	if src != SourceVoiceLive && src != SourceVoiceSTT {
		return false
	}
	words := strings.Fields(norm)
	if len(words) != 1 {
		return false
	}
	tok := strings.Trim(words[0], ".,!?;:\"'()[]")
	if len(tok) < 3 || fastpath.IsShortAssistantReply(tok) {
		return false
	}
	now := g.now()
	g.mu.Lock()
	lastNorm := g.lastSpokenTurnNorm
	lastAt := g.lastSpokenTurnAt
	askedQ := g.lastAssistantAskedQuestion
	replyAt := g.lastAssistantReplyAt
	g.mu.Unlock()

	if askedQ && !replyAt.IsZero() {
		if el := now.Sub(replyAt); el >= 0 && el <= AssistantReplyWindow {
			return false
		}
	}
	if lastNorm == "" || lastAt.IsZero() {
		return false
	}
	elapsed := now.Sub(lastAt)
	if elapsed < 0 || elapsed > SingleWordEchoWindow {
		return false
	}
	prevWords := strings.Fields(lastNorm)
	if len(prevWords) < 2 {
		return false
	}
	for _, w := range prevWords {
		if strings.Trim(w, ".,!?;:\"'()[]") == tok {
			return true
		}
	}
	return false
}

func (g *UtteranceGate) checkAndRecordServerEcho(src, norm string) bool {
	if (src != SourceVoiceLive && src != SourceVoiceSTT) || !isIdempotentLaunchEchoCandidate(norm) {
		return false
	}
	now := g.now()
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.lastServerVoiceNorm == norm && !g.lastServerVoiceAt.IsZero() {
		elapsed := now.Sub(g.lastServerVoiceAt)
		if elapsed >= 0 && elapsed <= ServerVoiceEchoDedupeWindow {
			return true
		}
	}
	g.lastServerVoiceNorm = norm
	g.lastServerVoiceAt = now
	return false
}

// isIdempotentLaunchEchoCandidate identifies idempotent app/URL launch phrases
// where a back-to-back identical server STT replay within 3.5s is a Live STT
// echo rather than an intentional repeat (unlike "next tab" or "scroll down").
func isIdempotentLaunchEchoCandidate(norm string) bool {
	for _, prefix := range []string{"open ", "launch ", "switch to ", "go to ", "auf in ", "aufen ", "op in ", "apri "} {
		if strings.HasPrefix(norm, prefix) {
			return true
		}
	}
	return false
}

func normalizeSource(source string) string {
	return strings.ToLower(strings.TrimSpace(source))
}

func (g *UtteranceGate) consumeDirectionalDuplicate(src, norm string) bool {
	if norm == "" {
		return false
	}
	now := g.now()
	switch src {
	case SourceVoiceLive, SourceVoiceSTT, "voice":
		g.mu.Lock()
		defer g.mu.Unlock()
		return consumeDedupeTimestamp(g.specMatches, norm, now)
	case SourceVoiceSpeculative:
		g.mu.Lock()
		defer g.mu.Unlock()
		return consumeDedupeTimestamp(g.serverVoiceMatches, norm, now)
	default:
		return false
	}
}

func (g *UtteranceGate) shouldIgnoreBareFiller(clean string, hasPendingConfirm bool) bool {
	if isThinkingOutLoudHesitation(clean) {
		return true
	}
	if !isBareAcknowledgementFiller(clean) {
		return false
	}
	if hasPendingConfirm {
		return false
	}
	if g.WithinAssistantReplyWindow() && fastpath.IsShortAssistantReply(clean) {
		return false
	}
	return true
}

func appendDedupeTimestamp(m map[string][]time.Time, norm string, now time.Time) map[string][]time.Time {
	if m == nil {
		m = make(map[string][]time.Time, 4)
	}
	// Prune expired entries across all keys so map size stays bounded.
	for k, ts := range m {
		kept := pruneDedupeTimestamps(ts, now)
		if len(kept) == 0 {
			delete(m, k)
		} else {
			m[k] = kept
		}
	}
	ts := append(m[norm], now)
	if len(ts) > maxDedupeEntriesPerKey {
		ts = ts[len(ts)-maxDedupeEntriesPerKey:]
	}
	m[norm] = ts
	return m
}

func pruneDedupeTimestamps(ts []time.Time, now time.Time) []time.Time {
	if len(ts) == 0 {
		return nil
	}
	kept := ts[:0]
	for _, t := range ts {
		elapsed := now.Sub(t)
		if elapsed >= 0 && elapsed <= SpeculativeDedupeWindow {
			kept = append(kept, t)
		}
	}
	return kept
}

func consumeDedupeTimestamp(m map[string][]time.Time, norm string, now time.Time) bool {
	if len(m) == 0 {
		return false
	}
	ts := pruneDedupeTimestamps(m[norm], now)
	if len(ts) == 0 {
		delete(m, norm)
		return false
	}
	// Pop one oldest non-expired entry so queued fast repeats still match 1:1.
	if len(ts) == 1 {
		delete(m, norm)
	} else {
		m[norm] = ts[1:]
	}
	return true
}

func normalizeSpeculativeText(s string) string {
	s = strings.TrimRightFunc(strings.TrimSpace(s), func(r rune) bool {
		switch r {
		case '.', '!', '?', ',', ';', ':', '。', '！', '？', '，', '；':
			return true
		default:
			return unicode.IsSpace(r)
		}
	})
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))
	prevSpace := false
	for _, r := range strings.ToLower(s) {
		if unicode.IsSpace(r) {
			if !prevSpace {
				b.WriteByte(' ')
				prevSpace = true
			}
			continue
		}
		if r == '’' || r == '‘' {
			r = '\''
		}
		b.WriteRune(r)
		prevSpace = false
	}
	return strings.TrimSpace(b.String())
}

// latinOnlyLanguageSubtags lists ISO 639 primary language subtags whose
// standard written form uses the Latin script. Any language outside this set
// (or carrying a non-Latin ISO 15924 script subtag) disables the stray
// non-Latin hallucination filter so short non-Latin commands proceed.
var latinOnlyLanguageSubtags = map[string]struct{}{
	"af": {}, "br": {}, "ca": {}, "co": {}, "cs": {}, "cy": {}, "da": {},
	"de": {}, "en": {}, "eo": {}, "es": {}, "et": {}, "eu": {}, "fi": {},
	"fil": {}, "fo": {}, "fr": {}, "fy": {}, "ga": {}, "gd": {}, "gl": {},
	"gn": {}, "haw": {}, "hr": {}, "ht": {}, "hu": {}, "id": {}, "ig": {},
	"is": {}, "it": {}, "la": {}, "lb": {}, "lt": {}, "lv": {}, "mg": {},
	"mi": {}, "ms": {}, "mt": {}, "nb": {}, "nl": {}, "nn": {}, "no": {},
	"ny": {}, "oc": {}, "om": {}, "pl": {}, "pt": {}, "qu": {}, "rm": {},
	"ro": {}, "rw": {}, "sk": {}, "sl": {}, "sm": {}, "sn": {}, "so": {},
	"sq": {}, "st": {}, "sv": {}, "sw": {}, "tl": {}, "tr": {}, "vi": {},
	"xh": {}, "yo": {}, "zu": {},
}

func isASCIIAlpha(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 'a' || s[i] > 'z' {
			return false
		}
	}
	return len(s) > 0
}

func isLatinOnlyLanguageTag(raw string) bool {
	tag := strings.ToLower(strings.TrimSpace(raw))
	if tag == "" || tag == "auto" {
		return false
	}
	parts := strings.FieldsFunc(tag, func(r rune) bool { return r == '-' || r == '_' })
	if len(parts) == 0 {
		return false
	}
	if len(parts) >= 2 && len(parts[1]) == 4 && isASCIIAlpha(parts[1]) {
		return parts[1] == "latn"
	}
	_, ok := latinOnlyLanguageSubtags[parts[0]]
	return ok
}

func allowsNonLatinFromEnv() bool {
	raw := strings.TrimSpace(os.Getenv("ADK_COMPUTER_USE_STT_LANGUAGES"))
	if raw == "" {
		return false
	}
	if strings.EqualFold(raw, "auto") {
		return true
	}
	for _, p := range strings.Split(raw, ",") {
		code := strings.TrimSpace(p)
		if code == "" {
			continue
		}
		if !isLatinOnlyLanguageTag(code) {
			return true
		}
	}
	return false
}

func isVoiceNoiseHallucination(raw string) bool {
	clean := strings.TrimSpace(raw)
	if clean == "" || fastpath.IsShortAssistantReply(clean) {
		return false
	}
	norm := normalizeSpeculativeText(clean)
	switch norm {
	case "uh", "uhh", "uhhh", "um", "umm", "ummm", "hmm", "hmmm", "hm", "mm", "mmm", "mhm", "ah", "ahh", "eh", "er":
		return true
	}
	if allowsNonLatinFromEnv() {
		return false
	}
	runeCount := 0
	hasASCIILetter := false
	hasLatinLetter := false
	hasNonLatinLetter := false
	for _, r := range clean {
		runeCount++
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') {
			hasASCIILetter = true
			hasLatinLetter = true
			continue
		}
		if unicode.Is(unicode.Latin, r) {
			hasLatinLetter = true
		} else if unicode.IsLetter(r) {
			hasNonLatinLetter = true
		}
	}
	return !hasASCIILetter && !hasLatinLetter && runeCount < 20 && hasNonLatinLetter
}

func addressesOtherPerson(words []string) bool {
	if len(words) < 2 {
		return false
	}
	first := strings.Trim(strings.ToLower(words[0]), ",.!?:;")
	if first != "hey" && first != "hi" && first != "hello" && first != "yo" {
		return false
	}
	second := strings.Trim(strings.ToLower(words[1]), ",.!?:;")
	switch second {
	case "",
		"computer_use",
		"computeruse",
		"gemini",
		"assistant",
		"computer",
		"there",
		"dad",
		"dan",
		"dave",
		"buddy",
		"dude":
		return false
	default:
		return true
	}
}

var otherPersonNames = map[string]struct{}{
	"alex": {}, "sarah": {}, "john": {}, "mike": {}, "emma": {},
	"elena": {}, "marcus": {}, "lisa": {}, "chris": {}, "sam": {},
	"tom": {}, "ben": {}, "kate": {}, "anna": {}, "lucas": {}, "maria": {},
	"paul": {}, "mark": {}, "james": {}, "david": {}, "bob": {}, "jessica": {},
	"alice": {}, "ryan": {}, "daniel": {}, "kevin": {}, "rachel": {}, "emily": {},
	"jake": {}, "nick": {}, "laura": {}, "sophie": {}, "olivia": {}, "noah": {},
	"liam": {}, "ethan": {}, "chloe": {}, "hannah": {}, "eric": {}, "adam": {},
	"matt": {}, "jason": {}, "brian": {}, "steve": {}, "peter": {}, "andrew": {},
	"robert": {}, "michael": {}, "jennifer": {}, "michelle": {}, "amanda": {},
	"stephanie": {}, "nicole": {}, "ashley": {}, "megan": {}, "tyler": {},
	"josh": {}, "justin": {}, "brandon": {}, "devon": {}, "nina": {}, "omar": {},
	"carlos": {}, "diego": {}, "marco": {}, "mateo": {}, "leo": {},
}

// isAddressedToOtherPerson detects third-party utterances opening with
// "hey/hi/hello/yo <human-name>" while preserving ASR mishears of "hey there"
// ("dad", "dan", "dave") and assistant addresses ("computer_use", "gemini", etc.).
func isAddressedToOtherPerson(raw string) bool {
	words := strings.Fields(strings.TrimSpace(raw))
	if len(words) < 2 {
		return false
	}
	first := strings.Trim(strings.ToLower(words[0]), ",.!?:;\"'")
	if first != "hey" && first != "hi" && first != "hello" && first != "yo" {
		return false
	}
	second := strings.Trim(strings.ToLower(words[1]), ",.!?:;\"'")
	switch second {
	case "",
		"there",
		"dad",
		"dan",
		"dave",
		"computer_use",
		"computeruse",
		"gemini",
		"assistant",
		"computer",
		"buddy",
		"dude":
		return false
	}
	_, isHumanName := otherPersonNames[second]
	return isHumanName
}

var bareAcknowledgementFillers = map[string]struct{}{
	"okay":                {},
	"ok":                  {},
	"cool":                {},
	"nice":                {},
	"great":               {},
	"perfect":             {},
	"awesome":             {},
	"thanks":              {},
	"thank you":           {},
	"thanks a lot":        {},
	"thanks a bunch":      {},
	"thank you a bunch":   {},
	"many thanks":         {},
	"thanks so much":      {},
	"thanks very much":    {},
	"thank you so much":   {},
	"thank you very much": {},
	"appreciate it":       {},
	"much appreciated":    {},
	"cheers":              {},
	"no worries":          {},
	"no problem":          {},
	"all good":            {},
	"nice one":            {},
	"alright":             {},
	"all right":           {},
	"got it":              {},
	"good":                {},
	"sounds good":         {},
	"hmm":                 {},
	"uh":                  {},
	"um":                  {},
	"mm-hmm":              {},
	"mm hmm":              {},
	"mhm":                 {},
	"yeah":                {},
	"yep":                 {},
	"yes":                 {},
	"sure":                {},
}

func isBareAcknowledgementFiller(raw string) bool {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = strings.TrimFunc(s, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsPunct(r)
	})
	if s == "" {
		return false
	}
	var b strings.Builder
	b.Grow(len(s))
	prevSpace := false
	for _, r := range s {
		switch {
		case unicode.IsSpace(r):
			if !prevSpace {
				b.WriteByte(' ')
				prevSpace = true
			}
		case r == '’' || r == '‘':
			b.WriteByte('\'')
			prevSpace = false
		case r == '.' || r == '!' || r == '?' || r == ',' || r == ';' || r == ':':
			if !prevSpace {
				b.WriteByte(' ')
				prevSpace = true
			}
		default:
			b.WriteRune(r)
			prevSpace = false
		}
	}
	norm := strings.TrimSpace(b.String())
	if norm == "" {
		return false
	}
	if _, ok := bareAcknowledgementFillers[norm]; ok {
		return true
	}
	words := strings.Fields(norm)
	if len(words) == 0 || len(words) > 7 {
		return false
	}
	for i := 0; i < len(words); {
		matched := 0
		for span := min(4, len(words)-i); span >= 1; span-- {
			phrase := strings.Join(words[i:i+span], " ")
			if _, ok := bareAcknowledgementFillers[phrase]; ok {
				matched = span
				break
			}
		}
		if matched == 0 {
			return false
		}
		i += matched
	}
	return true
}

var thinkingOutLoudHesitations = map[string]struct{}{
	"let me think":                   {},
	"let me think for a second":      {},
	"let me think for a sec":         {},
	"let me think for a moment":      {},
	"let me think for a minute":      {},
	"let me think about it":          {},
	"let me think about that":        {},
	"let me see":                     {},
	"let me see for a second":        {},
	"hold on let me think":           {},
	"hold on let me think a second":  {},
	"hold on let me think for a sec": {},
	"wait let me think":              {},
	"wait let me think for a second": {},
	"wait a second let me think":     {},
	"wait a moment let me think":     {},
	"one second let me think":        {},
	"one sec let me think":           {},
	"one moment let me think":        {},
	"hang on let me think":           {},
	"give me a second to think":      {},
	"give me a moment to think":      {},
	"give me a sec to think":         {},
	"give me a second":               {},
	"give me a moment":               {},
	"give me a sec":                  {},
	"just a second":                  {},
	"just a moment":                  {},
	"just a sec":                     {},
}

// isThinkingOutLoudHesitation detects standalone self-talk thinking hesitations
// with no trailing desktop command.
func isThinkingOutLoudHesitation(raw string) bool {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = strings.TrimFunc(s, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsPunct(r)
	})
	if s == "" {
		return false
	}
	var b strings.Builder
	b.Grow(len(s))
	prevSpace := false
	for _, r := range s {
		switch {
		case unicode.IsSpace(r) || r == '.' || r == '!' || r == '?' || r == ',' || r == ';' || r == ':' || r == '—' || r == '-':
			if !prevSpace {
				b.WriteByte(' ')
				prevSpace = true
			}
		case r == '’' || r == '‘':
			b.WriteByte('\'')
			prevSpace = false
		default:
			b.WriteRune(r)
			prevSpace = false
		}
	}
	norm := strings.TrimSpace(b.String())
	if norm == "" {
		return false
	}
	// Peel leading hesitation syllables and pause phrases before matching core self-talk.
	peeled := false
	for i := 0; i < 4; i++ {
		trimmed := norm
		for _, p := range []string{
			"hmm ", "hmmm ", "hm ", "um ", "umm ", "uh ", "uhh ",
			"well ", "okay ", "ok ", "so ",
			"wait a second ", "wait a moment ", "wait a sec ", "wait ",
			"hold on ", "hang on ", "one second ", "one sec ", "one moment ",
		} {
			if strings.HasPrefix(trimmed, p) {
				trimmed = strings.TrimSpace(trimmed[len(p):])
				peeled = true
				break
			}
		}
		if trimmed == norm {
			break
		}
		norm = trimmed
	}
	if peeled {
		switch norm {
		case "uh", "uhh", "um", "umm", "hmm", "hmmm", "hm", "er", "erm", "so", "well":
			return true
		}
	}
	_, ok := thinkingOutLoudHesitations[norm]
	return ok
}

func isDirectAssistantFeedbackComplaint(raw string) bool {
	if isAddressedToOtherPerson(raw) || isThinkingOutLoudHesitation(raw) || isBareAcknowledgementFiller(raw) {
		return false
	}
	norm := strings.ToLower(strings.TrimSpace(raw))
	norm = strings.ReplaceAll(norm, "’", "'")
	norm = strings.ReplaceAll(norm, "‘", "'")
	words := strings.Fields(norm)
	if len(words) < 2 || len(words) > 24 || addressesOtherPerson(words) {
		return false
	}
	for _, phrase := range []string{
		"how do you say", "how can you say",
		"why did you", "why didn't you", "why did you not",
		"what did you",
		"you said", "you claimed", "you told me",
		"i told you", "are you listening", "did you hear me", "hello are you there",
		"did you check", "did you actually", "did you even",
		"you're not", "you are not", "you aren't",
		"you didn't", "you did not",
		"you also needed", "you needed to", "you only",
		"you missed", "you forgot", "you skipped",
		"that didn't", "it didn't",
		"nothing changed", "nothing happened",
	} {
		if strings.Contains(norm, phrase) {
			return true
		}
	}
	return false
}

var inFlightSteeringTokens = map[string]struct{}{
	"stop": {}, "wait": {}, "cancel": {}, "pause": {}, "abort": {}, "halt": {},
	"no": {}, "nope": {}, "actually": {}, "instead": {}, "skip": {},
	"undo": {}, "redo": {}, "back": {}, "different": {}, "wrong": {},
	"fix": {}, "change": {}, "don't": {}, "dont": {}, "nevermind": {},
	"continue": {}, "resume": {}, "proceed": {},
}

var inFlightSteeringPhrases = []string{
	"hold on", "hang on", "never mind", "do not",
	"try again", "go ahead", "keep going",
	"not that", "not there", "wrong one",
	"this one", "that one", "over there",
}

// isInFlightSteeringUtterance reports whether an utterance classified as
// directed=false while an active turn is running is genuine steering, stop,
// barge-in, correction, or direct feedback rather than unrelated background
// chatter (e.g. "Sweetheart.", "Dinner's ready.", "Hey Alex...").
func isInFlightSteeringUtterance(raw string) bool {
	clean := strings.TrimSpace(raw)
	if clean == "" {
		return false
	}
	norm := strings.ToLower(clean)
	norm = strings.ReplaceAll(norm, "’", "'")
	norm = strings.ReplaceAll(norm, "‘", "'")
	words := strings.Fields(norm)
	if len(words) == 0 || len(words) > 18 || addressesOtherPerson(words) {
		return false
	}
	if isDirectAssistantFeedbackComplaint(clean) {
		return true
	}
	cleanWords := make([]string, 0, len(words))
	for _, w := range words {
		tok := strings.Trim(w, ",.!?;:\"()[]{}")
		if tok == "" {
			continue
		}
		if _, ok := inFlightSteeringTokens[tok]; ok {
			return true
		}
		cleanWords = append(cleanWords, tok)
	}
	if len(cleanWords) >= 2 {
		joined := " " + strings.Join(cleanWords, " ") + " "
		for _, phrase := range inFlightSteeringPhrases {
			if strings.Contains(joined, " "+phrase+" ") {
				return true
			}
		}
		if hasDesktopFollowUpIntent(clean) {
			return true
		}
	}
	return false
}

// IsBareNegativeReply reports whether raw is a standalone negative reply
// ("No.", "Nope.") that should only be preserved when answering an assistant
// question or rejecting a pending physical confirmation gate.
func IsBareNegativeReply(raw string) bool {
	norm := strings.ToLower(strings.TrimSpace(raw))
	norm = strings.Trim(norm, ".!?,;:'\"()[]{}")
	return norm == "no" || norm == "nope"
}

func isBriefConversationalReply(raw string) bool {
	clean := strings.TrimSpace(raw)
	if clean == "" || len([]rune(clean)) > 75 {
		return false
	}
	words := strings.Fields(clean)
	if len(words) == 0 || len(words) > 10 {
		return false
	}
	if addressesOtherPerson(words) {
		return false
	}
	// Never blindly override DecisionsRouter directed=false for arbitrary short
	// phrases (which lets unrelated or non-English room chatter trigger loops
	// right after any turn finishes). Only preserve when the utterance actually
	// carries desktop follow-up, steering, short-reply, or direct-feedback signal.
	return hasDesktopFollowUpIntent(clean) ||
		fastpath.IsShortAssistantReply(clean) ||
		isInFlightSteeringUtterance(clean) ||
		isDirectAssistantFeedbackComplaint(clean)
}

var desktopFollowUpTokens = map[string]struct{}{
	"doc": {}, "dock": {}, "docs": {}, "document": {}, "open": {}, "click": {},
	"tap": {}, "press": {}, "tab": {}, "tabs": {}, "new": {}, "scroll": {},
	"write": {}, "type": {}, "make": {}, "change": {}, "edit": {}, "copy": {},
	"paste": {}, "undo": {}, "redo": {}, "stop": {}, "close": {}, "page": {},
	"button": {}, "menu": {}, "link": {}, "icon": {}, "email": {}, "mail": {},
	"reply": {}, "send": {}, "task": {}, "sheet": {}, "row": {}, "rows": {},
	"line": {}, "lines": {}, "font": {}, "fonts": {}, "color": {}, "colors": {},
	"colour": {}, "colours": {}, "bold": {}, "italic": {}, "bigger": {}, "smaller": {},
	"first": {}, "second": {}, "third": {}, "last": {}, "next": {}, "previous": {},
	"back": {}, "start": {}, "instead": {}, "select": {}, "zoom": {}, "save": {},
	"run": {}, "execute": {}, "file": {}, "folder": {}, "window": {}, "screen": {},
	"popup": {}, "modal": {}, "search": {}, "find": {}, "invoice": {}, "project": {},
	"owner": {}, "status": {}, "priority": {}, "delete": {}, "add": {}, "create": {},
	"title": {}, "rename": {}, "poem": {}, "text": {}, "draft": {}, "switch": {},
}

func hasDesktopFollowUpIntent(raw string) bool {
	for _, w := range strings.Fields(strings.ToLower(raw)) {
		tok := strings.Trim(w, ",.!?;:'\"()[]{}")
		if _, ok := desktopFollowUpTokens[tok]; ok {
			return true
		}
	}
	return false
}

// isAlwaysDirectAttentionCall catches short direct attention/frustration calls
// addressed to the assistant ("I told you something", "are you listening",
// "did you hear me") even before an assistant reply opens the 45s complaint window.
func isAlwaysDirectAttentionCall(raw string) bool {
	if isAddressedToOtherPerson(raw) || isThinkingOutLoudHesitation(raw) || isBareAcknowledgementFiller(raw) {
		return false
	}
	norm := strings.ToLower(strings.TrimSpace(raw))
	norm = strings.ReplaceAll(norm, "’", "'")
	for _, phrase := range []string{
		"i told you something", "are you listening", "did you hear me",
		"hello are you there", "hey are you there", "can you hear me",
	} {
		if strings.Contains(norm, phrase) {
			return true
		}
	}
	return false
}
