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
	"log"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/adk-recipes/core/go/computer-use/internal/fastpath"
	"github.com/google/adk-recipes/core/go/computer-use/internal/live"
	"github.com/google/adk-recipes/core/go/computer-use/internal/routing"
)

const (
	defaultDecisionStreamSentenceDelay  = 25 * time.Millisecond
	defaultDecisionStreamClauseDelay    = 380 * time.Millisecond
	defaultDecisionStreamProbeInterval  = 250 * time.Millisecond
	defaultDecisionStreamWaitMoreSettle = 1200 * time.Millisecond
	decisionStreamFinalWaitCap          = 500 * time.Millisecond
)

func (ti *TurnIngress) clearDecStreamInFlightLocked() context.CancelFunc {
	cancelFn := ti.partialSpec.decStreamInFlightCancel
	ti.partialSpec.decStreamInFlight = ""
	ti.partialSpec.decStreamInFlightCancel = nil
	ti.partialSpec.decStreamInFlightDone = nil
	ti.partialSpec.decStreamProbeInFlight = false
	return cancelFn
}

func (ti *TurnIngress) clearDecStreamFieldsLocked(clearAll bool) {
	if ti.partialSpec.decStreamTimer != nil {
		ti.partialSpec.decStreamTimer.Stop()
		ti.partialSpec.decStreamTimer = nil
	}
	ti.partialSpec.decStreamGen++
	ti.partialSpec.decStreamConsumed = ""
	ti.partialSpec.decStreamPending = ""
	ti.partialSpec.decStreamPendingProbe = false
	ti.partialSpec.decStreamLastWaitMoreRaw = ""
	ti.partialSpec.decStreamChunks = nil
	ti.partialSpec.decStreamIgnoredIdx = nil
	ti.partialSpec.decStreamProbedNorm = ""
	ti.partialSpec.decStreamProbeInFlight = false
	if clearAll {
		ti.partialSpec.decStreamActive = false
		ti.partialSpec.decStreamTurnSeq = 0
		ti.partialSpec.decStreamLatest = ""
		ti.partialSpec.decStreamLastProbeAt = time.Time{}
		ti.partialSpec.decStreamPrevTurnTail = ""
		ti.partialSpec.decStreamPrevPrevTurnTail = ""
		ti.partialSpec.decStreamLastGrowthAt = time.Time{}
	}
}

func (ti *TurnIngress) stripPriorTurnTailsLocked(raw string) string {
	out := strings.TrimSpace(raw)
	for _, tail := range []string{ti.partialSpec.decStreamPrevTurnTail, ti.partialSpec.decStreamPrevPrevTurnTail} {
		if tail == "" {
			continue
		}
		if stripped := stripPriorTurnTailOverlap(tail, out); stripped != out {
			return stripped
		}
	}
	return out
}

func (ti *TurnIngress) decisionStreamDelays() (time.Duration, time.Duration, time.Duration, time.Duration) {
	sent, clause, probe, settle := defaultDecisionStreamSentenceDelay, defaultDecisionStreamClauseDelay, defaultDecisionStreamProbeInterval, defaultDecisionStreamWaitMoreSettle
	if d := ti.partialCommitDelay; d > 0 {
		sent = min(sent, d)
		clause = min(clause, d)
		probe = min(probe, d)
		settle = min(settle, d*3)
	}
	return sent, clause, probe, settle
}

// stripPriorTurnTailOverlap removes up to 6 leading words carried over from the
// tail of the previous finalized utterance so probes never replay prior words.
func stripPriorTurnTailOverlap(prevTail, raw string) string {
	prevToks := tokenizeStreamWords(prevTail)
	rawTrim := strings.TrimSpace(raw)
	rawToks := tokenizeStreamWords(rawTrim)
	if len(prevToks) == 0 || len(rawToks) == 0 {
		return rawTrim
	}
	// Leaked ASR tails start mid-sentence (lowercase); a capitalized start is a fresh utterance.
	if r, _ := utf8.DecodeRuneInString(rawTrim[rawToks[0].start:]); unicode.IsUpper(r) {
		return rawTrim
	}
	for k := min(6, min(len(prevToks), len(rawToks))); k >= 1; k-- {
		if !streamTokenSliceEqual(prevToks[len(prevToks)-k:], rawToks[:k]) {
			continue
		}
		if k == len(rawToks) {
			if k >= 3 {
				return ""
			}
			return rawTrim
		}
		// Require sentence punctuation (.?!), or clause punctuation (,;) after
		// >=2 space-separated words, so contractions ("don't") and single-word
		// replies ("No, ...") never invert.
		endIdx := rawToks[k-1].end
		if endIdx >= len(rawTrim) {
			continue
		}
		if endIdx+1 < len(rawTrim) {
			if nextR, _ := utf8.DecodeRuneInString(rawTrim[endIdx+1:]); !unicode.IsSpace(nextR) {
				continue // Preserve domains ("docs.google.com", "Puter.com") and decimals ("1.5 times").
			}
		}
		ch := rune(rawTrim[endIdx])
		isTerminal := strings.ContainsRune(".?!", ch)
		isClause := strings.ContainsRune(",;", ch) && k >= 2 &&
			strings.ContainsAny(rawTrim[rawToks[0].start:endIdx], " \t")
		if !isTerminal && !isClause {
			continue
		}
		if rem, _, _ := sliceAfterToken(rawTrim, rawToks, k-1); rem != "" {
			return rem
		}
	}
	return rawTrim
}

func extractTailWords(s string, maxWords int) string {
	fields := strings.Fields(strings.TrimSpace(s))
	if len(fields) > maxWords {
		fields = fields[len(fields)-maxWords:]
	}
	return strings.Join(fields, " ")
}

type streamToken struct {
	norm       string
	start, end int
}

var spokenNumeralNorm = map[string]string{
	"zero": "0", "one": "1", "two": "2", "three": "3", "four": "4",
	"five": "5", "six": "6", "seven": "7", "eight": "8", "nine": "9",
	"ten": "10", "eleven": "11", "twelve": "12", "thirteen": "13",
	"fourteen": "14", "fifteen": "15", "sixteen": "16", "seventeen": "17",
	"eighteen": "18", "nineteen": "19", "twenty": "20",
}

func streamTokensEqual(a, b string) bool {
	return streamTokenSliceEqual(tokenizeStreamWords(a), tokenizeStreamWords(b))
}

func streamTokenSliceEqual(a, b []streamToken) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].norm != b[i].norm {
			return false
		}
	}
	return true
}

func tokenizeStreamWords(s string) []streamToken {
	var out []streamToken
	for i := 0; i < len(s); {
		r, sz := utf8.DecodeRuneInString(s[i:])
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			i += sz
			continue
		}
		start := i
		var b strings.Builder
		for i < len(s) {
			r, sz = utf8.DecodeRuneInString(s[i:])
			if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
				break
			}
			b.WriteRune(unicode.ToLower(r))
			i += sz
		}
		tok := b.String()
		if d, ok := spokenNumeralNorm[tok]; ok {
			tok = d
		}
		out = append(out, streamToken{norm: tok, start: start, end: i})
	}
	return out
}

func isDecimalDot(s string, i int) bool {
	return s[i] == '.' && i > 0 && i+1 < len(s) && s[i-1] >= '0' && s[i-1] <= '9' && s[i+1] >= '0' && s[i+1] <= '9'
}

func streamSentenceEnds(s string) []int {
	var ends []int
	for i := 0; i < len(s); i++ {
		if !strings.ContainsRune(".!?", rune(s[i])) || isDecimalDot(s, i) {
			continue
		}
		j := i + 1
		for j < len(s) && strings.ContainsRune(".!?", rune(s[j])) {
			j++
		}
		if j == len(s) || strings.ContainsRune(" \t\n", rune(s[j])) {
			ends = append(ends, j)
			i = j - 1
		}
	}
	return ends
}

func firstClauseBoundary(s string) int {
	for i := 0; i < len(s); i++ {
		if !strings.ContainsRune(".!?,;", rune(s[i])) || isDecimalDot(s, i) {
			continue
		}
		j := i + 1
		for j < len(s) && strings.ContainsRune(".!?,;", rune(s[j])) {
			j++
		}
		if j < len(s) && strings.ContainsRune(" \t\n", rune(s[j])) {
			return j
		}
	}
	return 0
}

func streamTokenEditDistance(a, b []streamToken) int {
	if len(a) == 0 {
		return len(b)
	}
	if len(b) == 0 {
		return len(a)
	}
	prev, curr := make([]int, len(b)+1), make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		curr[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1].norm == b[j-1].norm {
				cost = 0
			}
			curr[j] = min(prev[j]+1, min(curr[j-1]+1, prev[j-1]+cost))
		}
		prev, curr = curr, prev
	}
	return prev[len(b)]
}

func streamSentenceTokensMatch(cToks, candToks []streamToken, hasSentenceEnd bool) bool {
	nC, nF := len(cToks), len(candToks)
	if nC == 0 || nF == 0 {
		return false
	}
	dist := streamTokenEditDistance(cToks, candToks)
	if dist == 0 {
		return true
	}
	if nF > nC && streamTokenSliceEqual(cToks, candToks[:nC]) {
		return hasSentenceEnd && nF-nC == 1
	}
	lenDiff := max(nF-nC, nC-nF)
	if nC < 3 {
		return dist == 1 && lenDiff <= 1
	}
	limit := max(2, nC/5)
	return dist <= limit && dist < nC && lenDiff <= limit
}

// stripStreamedVoicePrefixWithAnchor strips consumed words from full while
// tolerating minor streaming ASR word revisions so dispatched chunks never replay.
func stripStreamedVoicePrefixWithAnchor(consumed, full string) (string, string, bool) {
	fullTrim, consumedTrim := strings.TrimSpace(full), strings.TrimSpace(consumed)
	if consumedTrim == "" || fullTrim == "" {
		return fullTrim, "", false
	}
	cToks, fToks := tokenizeStreamWords(consumedTrim), tokenizeStreamWords(fullTrim)
	if len(cToks) == 0 || len(fToks) == 0 {
		return fullTrim, "", false
	}

	if cEnds := streamSentenceEnds(consumedTrim); len(cEnds) > 0 && cEnds[len(cEnds)-1] == len(consumedTrim) {
		fEnds := streamSentenceEnds(fullTrim)
		if len(fEnds) >= len(cEnds) {
			cut := fEnds[len(cEnds)-1]
			cand := strings.TrimSpace(fullTrim[:cut])
			if streamSentenceTokensMatch(cToks, tokenizeStreamWords(cand), true) {
				return strings.TrimSpace(fullTrim[cut:]), cand, true
			}
		} else if len(cEnds) == 1 && len(fEnds) == 0 && streamSentenceTokensMatch(cToks, fToks, false) {
			return "", fullTrim, true
		}
	}

	if len(fToks) >= len(cToks) {
		mismatches := 0
		for i := range cToks {
			if cToks[i].norm != fToks[i].norm {
				mismatches++
			}
		}
		if mismatches <= len(cToks)/5 {
			if mismatches > 0 && len(fToks) > len(cToks) {
				for _, endIdx := range streamSentenceEnds(fullTrim) {
					if endIdx <= fToks[len(cToks)-1].end {
						continue
					}
					cand := strings.TrimSpace(fullTrim[:endIdx])
					candToks := tokenizeStreamWords(cand)
					if len(candToks) > len(cToks) && len(candToks)-len(cToks) <= 2 &&
						streamSentenceTokensMatch(cToks, candToks, true) {
						return strings.TrimSpace(fullTrim[endIdx:]), cand, true
					}
					break
				}
			}
			return sliceAfterToken(fullTrim, fToks, len(cToks)-1)
		}
	}

	anchorLen := min(3, len(cToks))
	if anchorLen >= 2 && len(fToks) >= anchorLen {
		want, best := len(cToks)-anchorLen, -1
		for pos := 0; pos+anchorLen <= len(fToks); pos++ {
			if streamTokenSliceEqual(fToks[pos:pos+anchorLen], cToks[len(cToks)-anchorLen:]) {
				if best < 0 || max(pos-want, want-pos) < max(best-want, want-best) {
					best = pos
				}
			}
		}
		if best >= 0 {
			return sliceAfterToken(fullTrim, fToks, best+anchorLen-1)
		}
	}
	return fullTrim, "", false
}

func advanceConsumedToEndOfChunk(latest, prevConsumed, chunk string) string {
	rem, prev, hadPrev := stripStreamedVoicePrefixWithAnchor(prevConsumed, latest)
	if strings.TrimSpace(prevConsumed) != "" && !hadPrev {
		return prevConsumed
	}
	if _, m, ok := stripStreamedVoicePrefixWithAnchor(chunk, rem); ok && m != "" {
		return strings.TrimSpace(prev + " " + m)
	}
	toks := tokenizeStreamWords(rem)
	n := min(len(tokenizeStreamWords(chunk)), len(toks))
	if n == 0 {
		return prevConsumed
	}
	_, m, _ := sliceAfterToken(rem, toks, n-1)
	return strings.TrimSpace(prev + " " + m)
}

func sliceAfterToken(full string, toks []streamToken, lastIdx int) (string, string, bool) {
	cut := toks[lastIdx].end
	for cut < len(full) && strings.ContainsRune(".!?,;", rune(full[cut])) {
		cut++
	}
	return strings.TrimSpace(full[cut:]), strings.TrimSpace(full[:cut]), true
}

func stripStreamedVoicePrefix(consumed, full string) string {
	rem, _, _ := stripStreamedVoicePrefixWithAnchor(consumed, full)
	return rem
}

func extractReadyStreamChunk(
	delta string,
	minChars int,
	sentenceDelay, clauseDelay time.Duration,
) (string, time.Duration, bool) {
	clean := strings.TrimSpace(delta)
	if clean == "" {
		return "", 0, false
	}
	for _, end := range streamSentenceEnds(clean) {
		cand := strings.TrimSpace(clean[:end])
		if len(strings.Fields(cand)) >= 3 && len(cand) >= minChars {
			return cand, sentenceDelay, true
		}
	}
	words := strings.Fields(clean)
	if len(words) >= 5 {
		for i := 0; i < len(clean); i++ {
			if (clean[i] == ',' || clean[i] == ';') && (i+1 == len(clean) || clean[i+1] == ' ') {
				cand := strings.TrimSpace(clean[:i+1])
				if len(strings.Fields(cand)) >= 4 && len(cand) >= minChars {
					return cand, sentenceDelay, true
				}
			}
		}
	}
	if len(words) >= 9 {
		take := max(8, ((len(words)-1)/8)*8)
		if cand := strings.TrimSpace(strings.Join(words[:take], " ")); len(cand) >= minChars {
			return cand, clauseDelay, true
		}
	}
	return "", 0, false
}

func (ti *TurnIngress) handleDecisionStreamingPartial(
	sess *live.Session,
	turnSeq uint64,
	clean string,
	staleFn func() bool,
) {
	rt := ti.runtimeState(nil)
	if clean == "" || !rt.FastHandsMode || rt.DirectVoiceMode || !ti.chokepointEnabled() {
		return
	}
	if ti.hub != nil && sess == nil {
		return
	}
	if live.IsPointOnlyIntent(clean) || isVoiceNoiseHallucination(clean) || live.IsMalformedInterimTranscript(clean) {
		return
	}
	sentDelay, clauseDelay, probeInterval, settleDelay := ti.decisionStreamDelays()

	var cancelOldInFlight context.CancelFunc
	ti.partialMu.Lock()
	if staleFn != nil && staleFn() {
		ti.partialMu.Unlock()
		return
	}
	if ti.partialSpec.stopTimer != nil {
		ti.stopPendingPartialStopLocked()
	}
	if ti.partialSpec.decStreamActive && turnSeq == ti.partialSpec.decStreamTurnSeq+1 &&
		ti.partialSpec.decStreamInFlightDone != nil {
		ti.partialMu.Unlock()
		return
	}
	if ti.partialSpec.decStreamActive && !partialTurnSeqMatches(ti.partialSpec.decStreamTurnSeq, turnSeq) {
		cancelOldInFlight = ti.clearDecStreamInFlightLocked()
		ti.clearDecStreamFieldsLocked(false)
	}
	if (ti.partialSpec.decStreamPrevTurnTail != "" || ti.partialSpec.decStreamPrevPrevTurnTail != "") &&
		(ti.partialSpec.decStreamConsumed == "" || ti.stripPriorTurnTailsLocked(ti.partialSpec.decStreamConsumed) == strings.TrimSpace(ti.partialSpec.decStreamConsumed)) {
		clean = ti.stripPriorTurnTailsLocked(clean)
		if clean == "" {
			ti.partialMu.Unlock()
			return
		}
	}
	if clean != ti.partialSpec.decStreamLatest {
		ti.partialSpec.decStreamLastGrowthAt = ti.now()
	}
	ti.partialSpec.decStreamActive = true
	ti.partialSpec.decStreamTurnSeq = turnSeq
	ti.partialSpec.decStreamLatest = clean

	if ti.partialSpec.decStreamInFlight == "" {
		ti.scheduleNextDecisionStreamChunkLocked(sess, turnSeq, sentDelay, clauseDelay, probeInterval, settleDelay)
	}
	ti.partialMu.Unlock()
	if cancelOldInFlight != nil {
		cancelOldInFlight()
	}
}

func (ti *TurnIngress) scheduleNextDecisionStreamChunkLocked(
	sess *live.Session,
	turnSeq uint64,
	sentDelay, clauseDelay, probeInterval, settleDelay time.Duration,
) {
	delta, matchedConsumed, hadMatch := stripStreamedVoicePrefixWithAnchor(
		ti.partialSpec.decStreamConsumed,
		ti.partialSpec.decStreamLatest,
	)
	if hadMatch && matchedConsumed != "" {
		ti.partialSpec.decStreamConsumed = matchedConsumed
	}
	if ti.partialSpec.decStreamConsumed != "" && delta != "" {
		if hit, isStop := ti.matchTier0Fastpath(delta); isStop && hit.Kind == fastpath.KindStop {
			ti.armPartialStopLocked(sess, turnSeq)
			return
		}
	}
	minChars := 0
	if ti.partialSpec.decStreamLastWaitMoreRaw != "" {
		minChars = len(ti.partialSpec.decStreamLastWaitMoreRaw) + 1
	}
	chunk, delay, ok := extractReadyStreamChunk(delta, minChars, sentDelay, clauseDelay)
	for ok && chunk != "" && !hadMatch {
		dup := false
		for _, prev := range ti.partialSpec.decStreamChunks {
			if streamTokensEqual(prev, chunk) {
				dup = true
				break
			}
		}
		if !dup {
			break
		}
		nextRem, matchedChunk, matchedOK := stripStreamedVoicePrefixWithAnchor(chunk, delta)
		if !matchedOK || matchedChunk == "" || strings.TrimSpace(nextRem) == strings.TrimSpace(delta) {
			break
		}
		ti.partialSpec.decStreamConsumed = strings.TrimSpace(
			strings.TrimSuffix(strings.TrimSpace(ti.partialSpec.decStreamLatest), nextRem),
		)
		delta = nextRem
		chunk, delay, ok = extractReadyStreamChunk(delta, minChars, sentDelay, clauseDelay)
	}
	forceFinal, isProbe := false, false
	if !ok && ti.partialSpec.decStreamLastWaitMoreRaw != "" && strings.TrimSpace(delta) != "" {
		cand := strings.TrimSpace(delta)
		if len(strings.Fields(cand)) >= 3 && strings.ContainsRune(".?!", rune(cand[len(cand)-1])) {
			chunk, delay, ok, forceFinal = cand, settleDelay, true, true
		}
	}
	rt := ti.runtimeState(nil)
	if !ok && !rt.FastHandsActive {
		cand := strings.TrimSpace(delta)
		candNorm := normalizeSpeculativeText(cand)
		// Resume idle probes once speech grows past a wait_more prefix so unpunctuated utterances do not stall until the next 8-word boundary.
		grewPastWaitMore := ti.partialSpec.decStreamLastWaitMoreRaw == "" ||
			(len(cand) >= minChars && !streamTokensEqual(cand, ti.partialSpec.decStreamLastWaitMoreRaw))
		if grewPastWaitMore && len(strings.Fields(cand)) >= 2 && candNorm != "" &&
			candNorm != ti.partialSpec.decStreamProbedNorm {
			wait := sentDelay
			if !ti.partialSpec.decStreamLastProbeAt.IsZero() {
				if elapsed := ti.now().Sub(ti.partialSpec.decStreamLastProbeAt); elapsed < probeInterval {
					wait = probeInterval - elapsed
				}
			}
			chunk, delay, ok, isProbe = cand, wait, true, true
		}
	}
	if !ok {
		if ti.partialSpec.decStreamTimer != nil {
			ti.partialSpec.decStreamTimer.Stop()
			ti.partialSpec.decStreamTimer = nil
		}
		ti.partialSpec.decStreamGen++
		ti.partialSpec.decStreamPending = ""
		ti.partialSpec.decStreamPendingProbe = false
		return
	}
	chunkNorm := normalizeSpeculativeText(chunk)
	if ti.partialSpec.decStreamTimer != nil {
		pendNorm := normalizeSpeculativeText(ti.partialSpec.decStreamPending)
		sameKind := isProbe == ti.partialSpec.decStreamPendingProbe
		if sameKind && !forceFinal && !isProbe && pendNorm != "" &&
			(chunkNorm == pendNorm || strings.HasPrefix(chunkNorm, pendNorm+" ")) {
			return
		}
		if sameKind && isProbe && pendNorm == chunkNorm {
			return
		}
		ti.partialSpec.decStreamTimer.Stop()
		ti.partialSpec.decStreamTimer = nil
	}
	ti.partialSpec.decStreamGen++
	myGen := ti.partialSpec.decStreamGen
	ti.partialSpec.decStreamPending = chunk
	ti.partialSpec.decStreamPendingProbe = isProbe
	startStopEpoch := rt.StopEpoch
	ti.partialSpec.decStreamTimer = time.AfterFunc(delay, func() {
		ti.fireDecisionStreamChunkWithProbe(sess, myGen, turnSeq, startStopEpoch, chunk, !forceFinal, isProbe)
	})
}

func (ti *TurnIngress) fireDecisionStreamChunk(
	sess *live.Session,
	gen, turnSeq, startStopEpoch uint64,
	chunk string,
	isPartial bool,
) {
	ti.fireDecisionStreamChunkWithProbe(sess, gen, turnSeq, startStopEpoch, chunk, isPartial, false)
}

func (ti *TurnIngress) fireDecisionStreamChunkWithProbe(
	sess *live.Session,
	gen, turnSeq, startStopEpoch uint64,
	chunk string,
	isPartial bool,
	isProbe bool,
) {
	if chunk == "" || (ti.hub != nil && sess == nil) {
		return
	}
	rt := ti.runtimeState(nil)
	hc := rt.Host
	if hc == nil {
		return
	}
	chunkNorm := normalizeSpeculativeText(chunk)
	chunkCtx, chunkCancel := context.WithCancel(context.Background())

	ti.partialMu.Lock()
	if ti.partialSpec.decStreamGen != gen || rt.StopEpoch != startStopEpoch || !ti.isSessionCurrent(sess, turnSeq) ||
		ti.partialSpec.decStreamInFlight != "" || (isProbe && rt.FastHandsActive) {
		if ti.partialSpec.decStreamGen == gen {
			ti.partialSpec.decStreamTimer = nil
			ti.partialSpec.decStreamPending = ""
			ti.partialSpec.decStreamPendingProbe = false
		}
		ti.partialMu.Unlock()
		chunkCancel()
		return
	}
	ti.partialSpec.decStreamTimer = nil
	ti.partialSpec.decStreamPending = ""
	ti.partialSpec.decStreamPendingProbe = false
	ti.partialSpec.decStreamInFlight = chunk
	ti.partialSpec.decStreamInFlightCancel = chunkCancel
	ti.partialSpec.decStreamProbeInFlight = isProbe
	if isProbe {
		ti.partialSpec.decStreamLastProbeAt = ti.now()
	}
	growthAt := ti.partialSpec.decStreamLastGrowthAt
	doneCh := make(chan struct{})
	ti.partialSpec.decStreamInFlightDone = doneCh
	ti.partialMu.Unlock()
	defer chunkCancel()

	var sinceGrowthMs int64
	if !growthAt.IsZero() {
		sinceGrowthMs = ti.now().Sub(growthAt).Milliseconds()
	}
	log.Printf(
		"[adk-computer-use] decision_stream_chunk -> %q (partial=%v probe=%v words=%d punct=%v since_growth=%dms)",
		truncateLog(
			chunk,
			100,
		),
		isPartial,
		isProbe,
		len(strings.Fields(chunk)),
		strings.ContainsAny(chunk, ".!?,;"),
		sinceGrowthMs,
	)

	var stillCurrentFn func() bool
	if isProbe {
		stillCurrentFn = func() bool {
			ti.partialMu.Lock()
			defer ti.partialMu.Unlock()
			if ti.partialSpec.decStreamInFlightDone != doneCh {
				return false
			}
			return normalizeSpeculativeText(
				stripStreamedVoicePrefix(ti.partialSpec.decStreamConsumed, ti.partialSpec.decStreamLatest),
			) == chunkNorm
		}
	} else if sess != nil {
		sess.SuppressTurn(turnSeq, "fast_hands")
	}

	phase := phaseFinal
	if isProbe {
		phase = phaseProbe
	} else if isPartial {
		phase = phasePartial
	}
	var out routeOutcome
	g := ti.gate()
	if isProbe && g != nil && g.HasSpeculativeDuplicate(chunk) {
		log.Printf("[adk-computer-use] decision_stream_chunk probe skipped speculative duplicate: %q", truncateLog(chunk, 100))
		out = routeOutcome{Status: routeUnhandled}
	} else if !isProbe && g != nil && g.ConsumeSpeculativeDuplicate(chunk) {
		log.Printf("[adk-computer-use] decision_stream_chunk skipped speculative duplicate: %q", truncateLog(chunk, 100))
		if sess != nil {
			sess.SuppressTurn(turnSeq, "speculative_local_stt")
		}
		if ti.hub != nil {
			ev := map[string]any{
				"reason": routing.IgnoreSpeculativeDedupe,
				"source": "voice_live_partial",
			}
			if !rt.PrivacyPaused && !rt.Denylisted {
				ev["text"] = chunkNorm
			}
			ti.hub.recordEvent("transcript_filtered", ev)
		}
		out = routeOutcome{Status: routeHandled}
	} else {
		out = ti.routeUtterance(chunkCtx, utterance{
			Host: hc, Session: sess, TurnSeq: turnSeq, StartStopEpoch: startStopEpoch,
			Text: chunk, Source: "voice_live", Started: ti.now(),
			Phase: phase, FromPartial: true, FilterAmbient: true, StillCurrentFn: stillCurrentFn,
		})
	}
	routed := out.Status == routeHandled
	staleOrStopped := out.Status == routeStale
	if isProbe && routed && sess != nil {
		sess.SuppressTurn(turnSeq, "fast_hands")
	}

	sentDelay, clauseDelay, probeInterval, settleDelay := ti.decisionStreamDelays()
	postRT := ti.runtimeState(hc)
	ti.partialMu.Lock()
	sameActiveTurn := ti.partialSpec.decStreamActive &&
		partialTurnSeqMatches(ti.partialSpec.decStreamTurnSeq, turnSeq) &&
		postRT.StopEpoch == startStopEpoch &&
		ti.isSessionCurrent(sess, turnSeq)
	stillValid := ti.partialSpec.decStreamGen == gen && sameActiveTurn

	probeTextGrew := false
	if isProbe && stillValid && staleOrStopped && ti.partialSpec.decStreamInFlightDone == doneCh &&
		!postRT.FastHandsActive {
		if normalizeSpeculativeText(
			stripStreamedVoicePrefix(ti.partialSpec.decStreamConsumed, ti.partialSpec.decStreamLatest),
		) != chunkNorm {
			probeTextGrew = postRT.HostSafetyState != "yielded" && postRT.HostSafetyState != "stopped"
		}
	}

	if sameActiveTurn && !staleOrStopped && routed {
		ti.partialSpec.decStreamLastWaitMoreRaw = ""
		ti.partialSpec.decStreamProbedNorm = ""
		idx := len(ti.partialSpec.decStreamChunks)
		ti.partialSpec.decStreamChunks = append(ti.partialSpec.decStreamChunks, chunk)
		if out.IgnoredAmbient {
			if ti.partialSpec.decStreamIgnoredIdx == nil {
				ti.partialSpec.decStreamIgnoredIdx = make(map[int]bool)
			}
			ti.partialSpec.decStreamIgnoredIdx[idx] = true
		}
		ti.partialSpec.decStreamConsumed = advanceConsumedToEndOfChunk(
			ti.partialSpec.decStreamLatest, ti.partialSpec.decStreamConsumed, chunk,
		)
	} else if stillValid && !staleOrStopped {
		if isProbe {
			ti.partialSpec.decStreamProbedNorm = chunkNorm
		} else {
			ti.partialSpec.decStreamLastWaitMoreRaw = chunk
		}
	}
	if ti.partialSpec.decStreamInFlightDone == doneCh {
		ti.clearDecStreamInFlightLocked()
	}
	close(doneCh)
	if stillValid && (!staleOrStopped || probeTextGrew) && (routed || isPartial) {
		ti.scheduleNextDecisionStreamChunkLocked(sess, turnSeq, sentDelay, clauseDelay, probeInterval, settleDelay)
	}
	ti.partialMu.Unlock()
}

// ConsumeStreamFinal drains any in-flight streaming chunk/probe for turnSeq,
// strips already-dispatched sentences, patches active directives on ASR
// revisions, excludes ignored ambient chunks from memory, and returns only the
// trailing suffix.
func (ti *TurnIngress) ConsumeStreamFinal(turnSeq uint64, clean string) (rest string) {
	origClean := clean
	var ignoredIdx map[int]bool
	defer func() {
		// origClean still holds the ambient chunks, unless all of it is re-evaluated.
		if len(ignoredIdx) > 0 && rest != strings.TrimSpace(origClean) {
			if ti.runner != nil {
				ti.runner.ExcludeFromMemory(origClean)
			}
		}
	}()

	var cancelProbeNow context.CancelFunc
	ti.partialMu.Lock()
	if (ti.partialSpec.decStreamPrevTurnTail != "" || ti.partialSpec.decStreamPrevPrevTurnTail != "") &&
		(ti.partialSpec.decStreamConsumed == "" || ti.stripPriorTurnTailsLocked(ti.partialSpec.decStreamConsumed) == strings.TrimSpace(ti.partialSpec.decStreamConsumed)) {
		// A final that is entirely a repeat is an intentional repeat; never drop it.
		if stripped := ti.stripPriorTurnTailsLocked(clean); stripped != "" {
			clean = stripped
		}
	}
	cleanNorm := normalizeSpeculativeText(clean)
	if ti.partialSpec.decStreamTimer != nil {
		ti.partialSpec.decStreamTimer.Stop()
		ti.partialSpec.decStreamTimer = nil
	}
	ti.partialSpec.decStreamPending = ""
	ti.partialSpec.decStreamPendingProbe = false
	doneCh := ti.partialSpec.decStreamInFlightDone
	matches := ti.partialSpec.decStreamActive && partialTurnSeqMatches(ti.partialSpec.decStreamTurnSeq, turnSeq)
	if matches && doneCh != nil && ti.partialSpec.decStreamProbeInFlight &&
		normalizeSpeculativeText(ti.partialSpec.decStreamInFlight) != cleanNorm {
		ti.partialSpec.decStreamGen++
		cancelProbeNow = ti.clearDecStreamInFlightLocked()
		doneCh = nil
	} else if !matches || doneCh == nil {
		ti.partialSpec.decStreamGen++
	}
	ti.partialMu.Unlock()
	if cancelProbeNow != nil {
		cancelProbeNow()
	}

	if matches && doneCh != nil {
		timer := time.NewTimer(decisionStreamFinalWaitCap)
		select {
		case <-doneCh:
		case <-timer.C:
			ti.partialMu.Lock()
			ti.partialSpec.decStreamGen++
			cancelFn := ti.clearDecStreamInFlightLocked()
			ti.partialMu.Unlock()
			if cancelFn != nil {
				cancelFn()
			}
		}
		timer.Stop()
	}

	ti.partialMu.Lock()
	consumed := ""
	var dispatchedChunks []string
	if ti.partialSpec.decStreamActive && partialTurnSeqMatches(ti.partialSpec.decStreamTurnSeq, turnSeq) {
		consumed = ti.partialSpec.decStreamConsumed
		dispatchedChunks = append([]string(nil), ti.partialSpec.decStreamChunks...)
		if len(ti.partialSpec.decStreamIgnoredIdx) > 0 {
			ignoredIdx = make(map[int]bool, len(ti.partialSpec.decStreamIgnoredIdx))
			for k, v := range ti.partialSpec.decStreamIgnoredIdx {
				ignoredIdx[k] = v
			}
		}
	}
	prevTail := ti.partialSpec.decStreamPrevTurnTail
	prevPrevTail := ti.partialSpec.decStreamPrevPrevTurnTail
	if tail := extractTailWords(clean, 6); tail != "" {
		if prevTail != "" && prevTail != tail {
			prevPrevTail = prevTail
		}
		prevTail = tail
	}
	lastProbeAt := ti.partialSpec.decStreamLastProbeAt
	ti.clearDecStreamFieldsLocked(true)
	ti.partialSpec.decStreamPrevTurnTail = prevTail
	ti.partialSpec.decStreamPrevPrevTurnTail = prevPrevTail
	ti.partialSpec.decStreamLastProbeAt = lastProbeAt
	ti.partialMu.Unlock()

	if consumed == "" {
		return strings.TrimSpace(clean)
	}
	rem, matchedFinal, hadMatch := stripStreamedVoicePrefixWithAnchor(consumed, clean)
	var reevalChunks []string
	appendUnaligned := func(ch, cursor string) {
		if strings.TrimSpace(cursor) != "" && !streamTokensEqual(ch, cursor) {
			reevalChunks = append(reevalChunks, strings.TrimSpace(cursor))
			log.Printf(
				"[adk-computer-use] decision_stream_final re-evaluating unaligned ASR-corrected ambient tail (%q)",
				truncateLog(cursor, 60),
			)
		}
	}
	if hadMatch && matchedFinal != "" && len(dispatchedChunks) > 0 {
		cursor := matchedFinal
		for i, ch := range dispatchedChunks {
			nextRem, chFinal, ok := stripStreamedVoicePrefixWithAnchor(ch, cursor)
			if !ok {
				if ignoredIdx[i] {
					appendUnaligned(ch, cursor)
					break
				}
				hasLaterIgnored := false
				for j := i + 1; j < len(dispatchedChunks); j++ {
					if ignoredIdx[j] {
						hasLaterIgnored = true
						break
					}
				}
				if !hasLaterIgnored {
					break
				}
				cut := 0
				if ends, chEnds := streamSentenceEnds(
					cursor,
				), streamSentenceEnds(
					ch,
				); len(ends) > 0 &&
					len(chEnds) > 0 {
					nSent := len(chEnds)
					if nSent > len(ends) {
						nSent = 1
					}
					if ends[nSent-1] < len(cursor) {
						cut = ends[nSent-1]
					}
				}
				if cCut := firstClauseBoundary(cursor); cCut > 0 && (cut == 0 || cCut < cut) {
					cut = cCut
				}
				if cut > 0 && cut < len(cursor) {
					cursor = strings.TrimSpace(cursor[cut:])
					continue
				}
				appendUnaligned(ch, cursor)
				break
			}
			if chFinal != "" && !streamTokensEqual(ch, chFinal) {
				if ignoredIdx[i] {
					reevalChunks = append(reevalChunks, chFinal)
					log.Printf(
						"[adk-computer-use] decision_stream_final re-evaluating ASR-corrected ambient chunk (%q -> %q)",
						truncateLog(ch, 60),
						truncateLog(chFinal, 60),
					)
				} else if ti.runner != nil && ti.runner.PatchActiveDirective(ch, chFinal) {
					log.Printf(
						"[adk-computer-use] decision_stream_final patched active turn chunk ASR (%q -> %q)",
						truncateLog(ch, 60),
						truncateLog(chFinal, 60),
					)
				}
			}
			cursor = nextRem
		}
	}
	if len(reevalChunks) > 0 {
		return strings.TrimSpace(strings.Join(append(reevalChunks, rem), " "))
	}
	if !hadMatch && len(dispatchedChunks) == 1 && !ignoredIdx[0] && ti.runtimeState(nil).FastHandsActive {
		cWords := strings.Fields(strings.ToLower(consumed))
		fWords := strings.Fields(strings.ToLower(clean))
		if len(cWords) >= 3 && len(fWords) >= 3 && len(fWords) <= len(cWords)+2 {
			samePrefix := cWords[0] == fWords[0] && cWords[1] == fWords[1]
			sameSuffix := cWords[len(cWords)-1] == fWords[len(fWords)-1] &&
				cWords[len(cWords)-2] == fWords[len(fWords)-2]
			if samePrefix || sameSuffix {
				log.Printf(
					"[adk-computer-use] decision_stream_final suppressed single-sentence ASR rewrite (%q vs %q)",
					truncateLog(consumed, 50),
					truncateLog(clean, 50),
				)
				return ""
			}
		}
	}
	if rem == "" {
		log.Printf("[adk-computer-use] decision_stream_final: all sentences already dispatched concurrently")
	}
	return rem
}
