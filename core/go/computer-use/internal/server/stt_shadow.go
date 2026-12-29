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
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"strings"
	"sync"
	"time"
	"unicode"

	"google.golang.org/genai"

	"github.com/google/adk-recipes/core/go/computer-use/internal/decisions"
	"github.com/google/adk-recipes/core/go/computer-use/internal/live"
	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
)

const (
	sttShadowSampleRate          = 16000
	sttShadowBytesPerSec         = sttShadowSampleRate * 2 // 16-bit mono PCM
	sttShadowRingMaxBytes        = sttShadowBytesPerSec * 10
	sttShadowClipMaxSec          = 8.5
	sttShadowMinAudioB           = sttShadowBytesPerSec / 3 // ~333ms minimum captured mic PCM
	sttShadowTimeout             = 4000 * time.Millisecond
	sttShadowAppendTimeout       = 2200 * time.Millisecond
	sttShadowDefaultModel        = live.DefaultSTTModel
	sttShadowMaxCustomVocabTerms = 500
	sttShadowRMSWindowBytes      = sttShadowBytesPerSec / 20 // 50ms RMS frame
	sttShadowSpeechRMSFloor      = 240.0
	sttShadowSilenceGapWindows   = 14 // 700ms silence separates distinct utterances
	sttShadowPreRollWindows      = 4  // 200ms leading pre-roll
	sttShadowDecisionsTimeout    = 600 * time.Millisecond
	sttPunctTrimChars            = ".,!?;:\"'`()[]"
)

type pcmRingBuffer struct {
	mu               sync.Mutex
	buf              []byte
	maxSize          int
	lastAt           time.Time
	totalWritten     int64
	turnBoundaryByte int64
}

func newPCMRingBuffer(maxBytes int) *pcmRingBuffer {
	if maxBytes <= 0 {
		maxBytes = sttShadowRingMaxBytes
	}
	return &pcmRingBuffer{maxSize: maxBytes}
}

func (r *pcmRingBuffer) Append(pcm []byte, now time.Time) {
	if r == nil || len(pcm) == 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.lastAt.IsZero() && now.Sub(r.lastAt) > 12*time.Second {
		r.buf, r.turnBoundaryByte = r.buf[:0], r.totalWritten
	}
	r.lastAt = now
	r.buf = append(r.buf, pcm...)
	r.totalWritten += int64(len(pcm))
	if len(r.buf) > r.maxSize {
		drop := (len(r.buf) - r.maxSize + 1) &^ 1
		if drop < len(r.buf) {
			copy(r.buf, r.buf[drop:])
			r.buf = r.buf[:len(r.buf)-drop]
		} else {
			r.buf = r.buf[:0]
		}
	}
}

func (r *pcmRingBuffer) MarkTurnBoundary() {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.turnBoundaryByte = r.totalWritten
	r.mu.Unlock()
}

func (r *pcmRingBuffer) Reset() {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.buf, r.lastAt, r.turnBoundaryByte = r.buf[:0], time.Time{}, r.totalWritten
	r.mu.Unlock()
}

func (r *pcmRingBuffer) SnapshotWAV(maxSec float64, now time.Time) ([]byte, int) {
	if r == nil {
		return nil, 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.buf) < sttShadowMinAudioB || (!r.lastAt.IsZero() && now.Sub(r.lastAt) > 4*time.Second) {
		return nil, 0
	}
	maxBytes := int(maxSec * float64(sttShadowBytesPerSec))
	if maxBytes <= 0 || maxBytes > len(r.buf) {
		maxBytes = len(r.buf)
	}
	maxBytes &^= 1
	bufStart := r.totalWritten - int64(len(r.buf))
	sliceStart := max(bufStart, r.totalWritten-int64(maxBytes))
	if r.turnBoundaryByte > 0 {
		if r.totalWritten-r.turnBoundaryByte < int64(sttShadowMinAudioB) {
			return nil, 0
		}
		sliceStart = max(
			sliceStart,
			max(bufStart, r.turnBoundaryByte-int64(sttShadowPreRollWindows*sttShadowRMSWindowBytes)),
		)
	}
	startIdx := max(0, int(sliceStart-bufStart))
	if startIdx%2 != 0 && startIdx+1 < len(r.buf) {
		startIdx++
	}
	if len(r.buf)-startIdx < sttShadowMinAudioB {
		return nil, 0
	}
	slice := trimLeadingPriorUtterancePCM(r.buf[startIdx:])
	return wrapPCM16kWAV(slice), len(slice)
}

func trimLeadingPriorUtterancePCM(pcm []byte) []byte {
	nWin := len(pcm) / sttShadowRMSWindowBytes
	if nWin <= sttShadowSilenceGapWindows+sttShadowPreRollWindows {
		return pcm
	}
	lastSpeech := -1
	for i := nWin - 1; i >= 0; i-- {
		off := i * sttShadowRMSWindowBytes
		if pcmChunkRMS(pcm[off:off+sttShadowRMSWindowBytes]) >= sttShadowSpeechRMSFloor {
			lastSpeech = i
			break
		}
	}
	if lastSpeech < 0 {
		if tail := (sttShadowBytesPerSec * 5) / 2; len(pcm) > tail {
			return pcm[len(pcm)-tail:]
		}
		return pcm
	}
	silentRun, startWin := 0, 0
	for i := lastSpeech; i >= 0; i-- {
		off := i * sttShadowRMSWindowBytes
		if pcmChunkRMS(pcm[off:off+sttShadowRMSWindowBytes]) < sttShadowSpeechRMSFloor {
			silentRun++
			if silentRun >= sttShadowSilenceGapWindows {
				startWin = max(0, i+silentRun-sttShadowPreRollWindows)
				break
			}
		} else {
			silentRun = 0
		}
	}
	if startByte := startWin * sttShadowRMSWindowBytes; startByte > 0 && len(pcm)-startByte >= sttShadowMinAudioB {
		return pcm[startByte:]
	}
	return pcm
}

func wrapPCM16kWAV(pcm []byte) []byte {
	dataLen := uint32(len(pcm))
	out := make([]byte, 44+len(pcm))
	copy(out[0:4], "RIFF")
	binary.LittleEndian.PutUint32(out[4:8], 36+dataLen)
	copy(out[8:16], "WAVEfmt ")
	binary.LittleEndian.PutUint32(out[16:20], 16)
	binary.LittleEndian.PutUint16(out[20:22], 1)
	binary.LittleEndian.PutUint16(out[22:24], 1)
	binary.LittleEndian.PutUint32(out[24:28], sttShadowSampleRate)
	binary.LittleEndian.PutUint32(out[28:32], sttShadowBytesPerSec)
	binary.LittleEndian.PutUint16(out[32:34], 2)
	binary.LittleEndian.PutUint16(out[34:36], 16)
	copy(out[36:40], "data")
	binary.LittleEndian.PutUint32(out[40:44], dataLen)
	copy(out[44:], pcm)
	return out
}

type (
	sttShadowVerdict          struct{ Verdict, Text string }
	sttShadowVerifyFunc       func(ctx context.Context, wavBytes []byte, liveTranscript string, customVocab []string) (sttShadowVerdict, error)
	sttShadowCorrectionAction string
	sttShadowCompareFunc      func(ctx context.Context, liveText, shadowText string, customVocab []string, turnRunning bool) (sttShadowCorrectionAction, bool)
)

const (
	sttShadowActionKeepLive     sttShadowCorrectionAction = "keep_live"
	sttShadowActionPatchInPlace sttShadowCorrectionAction = "patch_in_place"
	sttShadowActionRestartTurn  sttShadowCorrectionAction = "restart_turn"
)

var sttShadowCompareQuestionsJSON = mustMarshalSTTShadowQuestions()

func mustMarshalSTTShadowQuestions() []byte {
	raw, err := json.Marshal(map[string]any{
		"stt_shadow_action": map[string]any{
			"type":         "choice",
			"instructions": "Compare the Live streaming speech transcript against the Shadow offline speech transcript (plus the active goal and visible screen vocabulary) for a desktop assistant turn. Decide whether to keep the Live transcript untouched, patch the active turn in place, or hard-cancel and restart the turn from scratch.",
			"criteria": map[string]string{
				"keep_live":      "Semantically equivalent phrasing, punctuation, or contraction/expansion; OR Live is already grounded in the active goal or visible screen vocabulary while Shadow drops those grounded terms; OR Shadow introduces an ungrounded proper-noun spelling variant not supported by visible screen vocabulary; OR Shadow downgrades a multi-word user directive into a brief acknowledgement, filler, or truncated fragment; OR when a turn is already running, Shadow only swaps a single trivial function word (pronoun/article/preposition) or introduces a stutter duplicate without changing the actionable target, app, or literal content.",
				"patch_in_place": "Shadow provides a minor wording refinement, clarification, or small detail edit where the core target, app, and user goal remain compatible with the running turn so an in-place directive patch suffices without tearing down in-flight work.",
				"restart_turn":   "Shadow reveals a genuine substantive mishear of the primary target, entity, filename, app name, parameter, or user intent that invalidates the running turn and requires canceling and restarting from scratch.",
			},
		},
	})
	if err != nil {
		panic(err)
	}
	return raw
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return string(runes[:maxRunes])
}

// sttSubstantiveTokens extracts normalized tokens (>= 3 letters/digits,
// lowercased, punctuation trimmed) from s.
func sttSubstantiveTokens(s string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	fields := strings.FieldsFunc(s, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '\''
	})
	seen := make(map[string]struct{}, len(fields))
	out := make([]string, 0, len(fields))
	for _, raw := range fields {
		tok := strings.ToLower(strings.Trim(raw, sttPunctTrimChars))
		if tok == "" {
			continue
		}
		alnum := 0
		for _, r := range tok {
			if unicode.IsLetter(r) || unicode.IsDigit(r) {
				alnum++
			}
		}
		if alnum < 3 {
			continue
		}
		if _, dup := seen[tok]; dup {
			continue
		}
		seen[tok] = struct{}{}
		out = append(out, tok)
	}
	return out
}

// sttLiveGroundedInGoalOrScreen returns true when every substantive token in
// liveText is exact-matched in priorIntent or screenTerms, shadowText drops at
// least one grounded token of >=5 letters, AND shadowText introduces an
// ungrounded token.
func sttLiveGroundedInGoalOrScreen(liveText, shadowText, priorIntent string, screenTerms []string) bool {
	liveToks := sttSubstantiveTokens(liveText)
	if len(liveToks) == 0 {
		return false
	}
	groundSet := make(map[string]struct{}, 32)
	addGround := func(src string) {
		for _, tok := range sttSubstantiveTokens(src) {
			groundSet[tok] = struct{}{}
		}
	}
	addGround(priorIntent)
	for _, term := range screenTerms {
		addGround(term)
	}
	if len(groundSet) == 0 {
		return false
	}
	liveSet := make(map[string]struct{}, len(liveToks))
	for _, tok := range liveToks {
		if _, ok := groundSet[tok]; !ok {
			return false
		}
		liveSet[tok] = struct{}{}
	}
	shadowSet := make(map[string]struct{}, 16)
	shadowUngrounded := false
	for _, tok := range sttSubstantiveTokens(shadowText) {
		shadowSet[tok] = struct{}{}
		_, inLive := liveSet[tok]
		_, grounded := groundSet[tok]
		if !inLive && !grounded {
			shadowUngrounded = true
		}
	}
	if !shadowUngrounded {
		return false
	}
	for _, tok := range liveToks {
		if _, ok := shadowSet[tok]; !ok {
			letters := 0
			for _, r := range tok {
				if unicode.IsLetter(r) {
					letters++
				}
			}
			if letters >= 5 {
				return true
			}
		}
	}
	return false
}

func (h *Hub) activeDecisionsClient() *decisions.Client {
	if h == nil {
		return nil
	}
	if h.decisionsClient != nil && h.decisionsClient.Enabled() {
		return h.decisionsClient
	}
	if h.decisionsRouter != nil {
		if c := h.decisionsRouter.Client(); c != nil && c.Enabled() {
			return c
		}
	}
	return nil
}

func evaluateSTTShadowCorrectionWithDecisions(
	ctx context.Context,
	client *decisions.Client,
	liveText, shadowText, priorIntent string,
	customVocab []string,
	turnRunning bool,
) (sttShadowCorrectionAction, bool) {
	if client == nil || !client.Enabled() {
		return "", false
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "Live transcript: %q\nShadow transcript: %q\nTurn already running: %v\n",
		strings.TrimSpace(liveText), strings.TrimSpace(shadowText), turnRunning)
	if goal := truncateRunes(strings.TrimSpace(priorIntent), 200); goal != "" {
		fmt.Fprintf(&sb, "Active goal: %q\n", goal)
	}
	if len(customVocab) > 0 {
		fmt.Fprintf(&sb, "Visible screen vocabulary: %s\n", strings.Join(customVocab[:min(len(customVocab), 60)], ", "))
	}
	resp, err := client.Evaluate(
		ctx,
		[]decisions.InputBlock{{Type: "text", Text: sb.String()}},
		sttShadowCompareQuestionsJSON,
		sttShadowDecisionsTimeout,
	)
	if err != nil {
		return "", false
	}
	if ans, ok := resp.Answers["stt_shadow_action"]; ok {
		switch act := sttShadowCorrectionAction(strings.TrimSpace(ans.Choice)); act {
		case sttShadowActionKeepLive, sttShadowActionPatchInPlace, sttShadowActionRestartTurn:
			return act, true
		}
	}
	return "", false
}

func sttTokenOverlapRatio(liveText, shadowText string) float64 {
	tokA, tokB := strings.Fields(
		normalizeSpeculativeText(liveText),
	), strings.Fields(
		normalizeSpeculativeText(shadowText),
	)
	maxLen := max(len(tokA), len(tokB))
	if maxLen == 0 {
		return 1.0
	}
	counts := make(map[string]int, len(tokA))
	for _, t := range tokA {
		counts[t]++
	}
	shared := 0
	for _, t := range tokB {
		if counts[t] > 0 {
			counts[t]--
			shared++
		}
	}
	return float64(shared) / float64(maxLen)
}

func sttDiffHasSubstantiveEntityShift(liveText, shadowText string) bool {
	if extractDigitSpan(liveText) != extractDigitSpan(shadowText) {
		return true
	}
	collect := func(raw string) (map[string]struct{}, map[string]struct{}) {
		ids, all := make(map[string]struct{}), make(map[string]struct{})
		for idx, tok := range strings.Fields(raw) {
			clean := strings.Trim(tok, sttPunctTrimChars)
			if clean == "" {
				continue
			}
			norm := strings.ToLower(clean)
			all[norm] = struct{}{}
			isID := strings.ContainsAny(clean, `/\_:@.`)
			for pos, r := range clean {
				if !isID && unicode.IsUpper(r) && (idx > 0 || pos > 0) {
					isID = true
					break
				}
			}
			if isID {
				ids[norm] = struct{}{}
			}
		}
		return ids, all
	}
	idsA, allA := collect(liveText)
	idsB, allB := collect(shadowText)
	for k := range idsA {
		if _, ok := allB[k]; !ok {
			return true
		}
	}
	for k := range idsB {
		if _, ok := allA[k]; !ok {
			return true
		}
	}
	return false
}

func sttShadowFallbackAction(liveText, shadowText string, turnRunning bool) sttShadowCorrectionAction {
	if !turnRunning || sttDiffHasSubstantiveEntityShift(liveText, shadowText) {
		return sttShadowActionRestartTurn
	}
	if sttTokenOverlapRatio(liveText, shadowText) >= 0.80 {
		return sttShadowActionPatchInPlace
	}
	return sttShadowActionRestartTurn
}

func (h *Hub) decideSTTShadowCorrectionAction(
	ctx context.Context,
	liveText, shadowText, priorIntent string,
	customVocab []string,
	turnRunning, isAppend bool,
) sttShadowCorrectionAction {
	if !isAppend && sttLiveGroundedInGoalOrScreen(liveText, shadowText, priorIntent, h.sttGroundingTerms()) {
		return sttShadowActionKeepLive
	}
	h.sttShadowMu.Lock()
	compareFn := h.sttShadowCompareFn
	h.sttShadowMu.Unlock()
	if compareFn != nil {
		if act, ok := compareFn(ctx, liveText, shadowText, customVocab, turnRunning); ok {
			return act
		}
		if isAppend {
			return sttShadowActionKeepLive
		}
	}
	if client := h.activeDecisionsClient(); client != nil {
		if act, ok := evaluateSTTShadowCorrectionWithDecisions(
			ctx,
			client,
			liveText,
			shadowText,
			priorIntent,
			customVocab,
			turnRunning,
		); ok {
			return act
		}
		if isAppend {
			return sttShadowActionKeepLive
		}
	}
	if isAppend {
		return sttShadowActionKeepLive
	}
	return sttShadowFallbackAction(liveText, shadowText, turnRunning)
}

var (
	sttShadowClientMu  sync.Mutex
	sttShadowClientKey string
	sttShadowClient    *genai.Client
)

func getSTTShadowGenAIClient(_ context.Context, cfg *genai.ClientConfig) (*genai.Client, error) {
	if cfg == nil {
		return nil, fmt.Errorf("nil transcribe client config")
	}
	keySum := sha256.Sum256([]byte(cfg.APIKey))
	key := fmt.Sprintf("%d|%s|%s|%s|%x", cfg.Backend, cfg.Project, cfg.Location, cfg.HTTPOptions.BaseURL, keySum[:8])
	sttShadowClientMu.Lock()
	if sttShadowClient != nil && sttShadowClientKey == key {
		c := sttShadowClient
		sttShadowClientMu.Unlock()
		return c, nil
	}
	sttShadowClientMu.Unlock()
	// Bind OAuth2 TokenSource to context.Background() instead of a short per-call timeout.
	c, err := live.NewGenAIClient(context.Background(), cfg)
	if err != nil {
		return nil, err
	}
	sttShadowClientMu.Lock()
	sttShadowClient, sttShadowClientKey = c, key
	sttShadowClientMu.Unlock()
	return c, nil
}

func sttShadowEnabledFromValue(raw string) bool {
	v := strings.ToLower(strings.TrimSpace(raw))
	return v != "0" && v != "false" && v != "off" && v != "no"
}

func (h *Hub) sttShadowEnabled() bool {
	var ov *string
	if h != nil {
		ov = h.sttShadowOverride
	}
	return sttShadowEnabledFromValue(hubEnvOrOverride(ov, "ADK_COMPUTER_USE_STT_SHADOW"))
}

func sttShadowShouldVerifyUtterance(liveText string) bool {
	return sttShadowShouldVerifyUtteranceWithMode(liveText, os.Getenv("ADK_COMPUTER_USE_STT_SHADOW"))
}

func (h *Hub) sttShadowShouldVerifyUtterance(liveText string) bool {
	var ov *string
	if h != nil {
		ov = h.sttShadowOverride
	}
	return sttShadowShouldVerifyUtteranceWithMode(liveText, hubEnvOrOverride(ov, "ADK_COMPUTER_USE_STT_SHADOW"))
}

func sttShadowShouldVerifyUtteranceWithMode(liveText, mode string) bool {
	clean := strings.TrimSpace(liveText)
	if clean == "" {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "0", "false", "off", "no":
		return false
	case "auto":
		words := strings.Fields(clean)
		if len([]rune(clean)) > 14 || len(words) == 0 || len(words) > 2 {
			return true
		}
		for _, w := range words {
			for i, r := range w {
				if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z' || i != 0) {
					return true
				}
			}
		}
		return false
	default:
		return true
	}
}

func sttShadowModelName() string {
	for _, key := range []string{"ADK_COMPUTER_USE_STT_SHADOW_MODEL", "ADK_COMPUTER_USE_STT_MODEL"} {
		if m := strings.TrimSpace(os.Getenv(key)); m != "" {
			return m
		}
	}
	return sttShadowDefaultModel
}

func extractDynamicScreenVocabulary(snap live.SessionContextSnapshot) []string {
	return live.ExtractScreenVocabulary(snap)
}

func (h *Hub) sttInstalledAppVocabulary() []string {
	if h == nil || h.isPrivacyPaused() {
		return nil
	}
	if v := strings.ToLower(strings.TrimSpace(os.Getenv("ADK_COMPUTER_USE_STT_APP_VOCAB"))); v == "0" || v == "false" {
		return nil
	}
	h.mu.RLock()
	var apps []string
	if h.host != nil && len(h.host.installedApps) > 0 {
		apps = append([]string(nil), h.host.installedApps...)
	}
	h.mu.RUnlock()
	return apps
}

// sttGroundingTerms extracts screen vocabulary strictly from ActiveApp,
// URLHost, and ActiveWindow (excluding AX control/link labels so incidental
// links like "User Guide" never hard-veto genuine ASR corrections).
func (h *Hub) sttGroundingTerms() []string {
	if h == nil || h.isPrivacyPaused() || h.sessionCtx == nil {
		return nil
	}
	snap := h.sessionCtx.Snapshot()
	snap.AXControlsSummary = ""
	return extractDynamicScreenVocabulary(snap)
}

func (h *Hub) sttCombinedCustomVocabulary() []string {
	if h == nil || h.isPrivacyPaused() {
		return nil
	}
	var screen []string
	if h.sessionCtx != nil {
		snap := h.sessionCtx.Snapshot()
		if !snap.Denylisted && !snap.SecureInput && !snap.ScreenLocked {
			if expanded := h.LatestDecisionAXControlsSummary(); len(expanded) > len(snap.AXControlsSummary) {
				snap.AXControlsSummary = expanded
			}
		}
		screen = extractDynamicScreenVocabulary(snap)
	}
	return live.MergeCustomVocabulary(screen, h.sttInstalledAppVocabulary(), sttShadowMaxCustomVocabTerms)
}

func transcribeWithGeminiTranscribe1(
	ctx context.Context,
	clientCfg *genai.ClientConfig,
	model string,
	wavBytes []byte,
	customVocab []string,
) (string, error) {
	if clientCfg == nil || len(wavBytes) == 0 {
		return "", nil
	}
	if strings.TrimSpace(model) == "" {
		model = sttShadowDefaultModel
	}
	client, err := getSTTShadowGenAIClient(ctx, clientCfg)
	if err != nil {
		return "", err
	}
	resp, err := client.Models.GenerateContent(ctx, model, []*genai.Content{{
		Role:  genai.RoleUser,
		Parts: []*genai.Part{genai.NewPartFromBytes(wavBytes, "audio/wav")},
	}}, &genai.GenerateContentConfig{
		AudioTranscriptionConfig: &genai.AudioTranscriptionConfig{
			Mode:             genai.AudioTranscriptionConfigModeSmart,
			LanguageCodes:    live.ResolveSTTLanguageCodes(),
			CustomVocabulary: customVocab[:min(len(customVocab), sttShadowMaxCustomVocabTerms)],
		},
	})
	if err != nil || resp == nil || len(resp.Candidates) == 0 || resp.Candidates[0] == nil ||
		resp.Candidates[0].Content == nil {
		return "", err
	}
	var parts []string
	for _, p := range resp.Candidates[0].Content.Parts {
		if p != nil {
			if t := strings.TrimSpace(p.Text); t != "" {
				parts = append(parts, t)
			}
		}
	}
	return strings.Join(parts, " "), nil
}

func classifySTTShadowTranscript(liveText, transcribed string) sttShadowVerdict {
	return classifySTTShadowTranscriptWithVocab(liveText, transcribed, nil)
}

func classifySTTShadowTranscriptWithVocab(liveText, transcribed string, customVocab []string) sttShadowVerdict {
	liveNorm := normalizeSpeculativeText(liveText)
	if liveNorm == "" {
		return sttShadowVerdict{Verdict: "MATCH"}
	}
	cleanTrans := strings.TrimSpace(transcribed)
	transNorm := normalizeSpeculativeText(cleanTrans)
	liveWords, transWords := len(strings.Fields(liveNorm)), len(strings.Fields(transNorm))
	if isVoiceNoiseHallucination(cleanTrans) {
		return sttShadowVerdict{Verdict: "NOISE"}
	}
	if transNorm == "" || (countLetters(transNorm) <= 2 && countLetters(liveNorm) >= 3) {
		if liveWords <= 3 {
			return sttShadowVerdict{Verdict: "NOISE"}
		}
		return sttShadowVerdict{Verdict: "MATCH", Text: liveText}
	}
	if !sttTextsMateriallyDiffer(liveText, cleanTrans) || sttTranscriptEndsWithLive(liveNorm, transNorm) {
		return sttShadowVerdict{Verdict: "MATCH", Text: cleanTrans}
	}
	if sttTranscriptEndsWithLive(transNorm, liveNorm) || sttWouldCorruptScreenVocab(liveNorm, transNorm, customVocab) {
		return sttShadowVerdict{Verdict: "MATCH", Text: liveText}
	}
	if liveWords >= 4 && transWords*5 < liveWords*2 {
		return sttShadowVerdict{Verdict: "MATCH", Text: cleanTrans}
	}
	return sttShadowVerdict{Verdict: "CORRECT", Text: cleanTrans}
}

func sttWouldCorruptScreenVocab(liveNorm, transNorm string, customVocab []string) bool {
	if len(customVocab) == 0 || liveNorm == "" || transNorm == "" {
		return false
	}
	vocabSet := make(map[string]struct{}, len(customVocab))
	for _, term := range customVocab {
		for _, tok := range strings.Fields(strings.ToLower(term)) {
			if tok = strings.Trim(tok, sttPunctTrimChars); len(tok) >= 4 {
				vocabSet[tok] = struct{}{}
			}
		}
	}
	if len(vocabSet) == 0 {
		return false
	}
	transSet := make(map[string]struct{}, 16)
	for _, tok := range strings.Fields(transNorm) {
		if tok = strings.Trim(tok, sttPunctTrimChars); tok != "" {
			transSet[tok] = struct{}{}
		}
	}
	liveHits, dropped := 0, 0
	for _, tok := range strings.Fields(liveNorm) {
		tok = strings.Trim(tok, sttPunctTrimChars)
		if _, ok := vocabSet[tok]; ok {
			liveHits++
			if _, ok := transSet[tok]; !ok {
				dropped++
			}
		}
	}
	if dropped == 0 {
		return false
	}
	transHits := 0
	for tok := range transSet {
		if _, ok := vocabSet[tok]; ok {
			transHits++
		}
	}
	return transHits < liveHits
}

func sttContentTokens(norm string) []string {
	var keep []string
	for _, w := range strings.Fields(norm) {
		switch w = strings.Trim(w, sttPunctTrimChars); w {
		case "", "uh", "um", "er", "ah", "like", "the", "a", "an":
		default:
			keep = append(keep, w)
		}
	}
	return keep
}

func sttTranscriptEndsWithLive(liveNorm, transNorm string) bool {
	if liveNorm == "" || transNorm == "" {
		return false
	}
	if strings.HasSuffix(transNorm, " "+liveNorm) {
		return true
	}
	liveToks, transToks := sttContentTokens(liveNorm), sttContentTokens(transNorm)
	if len(liveToks) == 0 || len(transToks) <= len(liveToks) {
		return false
	}
	tail := transToks[len(transToks)-len(liveToks):]
	for i := range liveToks {
		if tail[i] != liveToks[i] {
			return false
		}
	}
	return true
}

func countLetters(s string) int {
	n := 0
	for _, r := range s {
		if unicode.IsLetter(r) {
			n++
		}
	}
	return n
}

func verifyTranscriptWithAudioShadow(
	ctx context.Context,
	clientCfg *genai.ClientConfig,
	wavBytes []byte,
	liveTranscript string,
	customVocab []string,
) (sttShadowVerdict, error) {
	if clientCfg == nil || len(wavBytes) == 0 || strings.TrimSpace(liveTranscript) == "" {
		return sttShadowVerdict{Verdict: "MATCH"}, nil
	}
	transcribed, err := transcribeWithGeminiTranscribe1(ctx, clientCfg, sttShadowModelName(), wavBytes, customVocab)
	if err != nil {
		return sttShadowVerdict{}, err
	}
	return classifySTTShadowTranscriptWithVocab(liveTranscript, transcribed, customVocab), nil
}

func (h *Hub) appendSTTShadowPCM(pcm []byte) {
	if h == nil || len(pcm) == 0 {
		return
	}
	h.sttShadowMu.Lock()
	if h.sttShadowRing == nil {
		h.sttShadowRing = newPCMRingBuffer(sttShadowRingMaxBytes)
	}
	ring := h.sttShadowRing
	h.sttShadowMu.Unlock()
	ring.Append(pcm, h.clock())
}

func sttTextsMateriallyDiffer(liveText, correctedText string) bool {
	a, b := normalizeSpeculativeText(liveText), normalizeSpeculativeText(correctedText)
	if b == "" || a == b {
		return false
	}
	sig := func(s string) []string {
		seen := make(map[string]struct{}, 16)
		var keep []string
		for _, w := range strings.Fields(s) {
			switch w = strings.Trim(w, sttPunctTrimChars); w {
			case "", "uh", "um", "er", "ah", "like", "the", "a", "an",
				"this", "that", "these", "those", "yeah", "yes", "well", "so", "just", "okay", "ok", "please":
				continue
			}
			if _, dup := seen[w]; !dup {
				seen[w] = struct{}{}
				keep = append(keep, w)
			}
		}
		return keep
	}
	tokA, tokB := sig(a), sig(b)
	if strings.Join(tokA, " ") == strings.Join(tokB, " ") {
		return false
	}
	if len(tokA) >= 6 && len(tokB) == len(tokA)-1 && isOrderedSubsequence(tokB, tokA) {
		return false
	}
	if len(tokA) >= 5 && len(tokB) == len(tokA) && !sttDiffHasSubstantiveEntityShift(liveText, correctedText) {
		diffIdx, diffCount := -1, 0
		for i := range tokA {
			if tokA[i] != tokB[i] {
				diffIdx, diffCount = i, diffCount+1
			}
		}
		if diffCount == 1 && len([]rune(tokA[diffIdx])) <= 2 && len([]rune(tokB[diffIdx])) <= 2 {
			return false
		}
	}
	return true
}

func isOrderedSubsequence(sub, full []string) bool {
	i := 0
	for _, tok := range full {
		if i < len(sub) && tok == sub[i] {
			i++
		}
	}
	return i == len(sub)
}

func (h *Hub) resolveSTTShadowBackend() (sttShadowVerifyFunc, *genai.ClientConfig, bool) {
	h.sttShadowMu.Lock()
	verifyFn := h.sttShadowVerifyFn
	h.sttShadowMu.Unlock()
	if verifyFn != nil {
		return verifyFn, nil, true
	}
	var settings protocol.Settings
	if h.store != nil {
		if st, err := h.store.GetSettings(); err == nil {
			settings = st
		}
	}
	clientCfg, err := live.ResolveTranscribeClientConfig(settings)
	return nil, clientCfg, err == nil && clientCfg != nil
}

func (h *Hub) runSTTShadowVerify(
	ctx context.Context,
	verifyFn sttShadowVerifyFunc,
	clientCfg *genai.ClientConfig,
	wavBytes []byte,
	liveText string,
	customVocab []string,
) (sttShadowVerdict, float64, error) {
	t0 := time.Now()
	var (
		verdict sttShadowVerdict
		err     error
	)
	if verifyFn != nil {
		verdict, err = verifyFn(ctx, wavBytes, liveText, customVocab)
	} else {
		verdict, err = verifyTranscriptWithAudioShadow(ctx, clientCfg, wavBytes, liveText, customVocab)
	}
	return verdict, float64(time.Since(t0).Microseconds()) / 1000.0, err
}

func (h *Hub) snapshotSTTShadowRing(markBoundary bool) ([]byte, int) {
	if h == nil || !h.sttShadowEnabled() {
		return nil, 0
	}
	h.sttShadowMu.Lock()
	ring := h.sttShadowRing
	h.sttShadowMu.Unlock()
	if ring == nil {
		return nil, 0
	}
	wav, n := ring.SnapshotWAV(sttShadowClipMaxSec, h.clock())
	if markBoundary {
		ring.MarkTurnBoundary()
	}
	if len(wav) == 0 || n < sttShadowMinAudioB {
		return nil, 0
	}
	return wav, n
}

func (h *Hub) snapshotSTTShadowClipEarly() ([]byte, int, uint64) {
	wav, n := h.snapshotSTTShadowRing(true)
	if len(wav) == 0 {
		return nil, 0, 0
	}
	return wav, n, h.sttShadowGen.Add(1)
}

func (h *Hub) snapshotAppendSTTShadowAudio() ([]byte, int) {
	return h.snapshotSTTShadowRing(false)
}

type sttShadowEarlyRun struct {
	hub          *Hub
	cancel       context.CancelFunc
	done         chan struct{}
	gen          uint64
	stopEpoch    uint64
	liveText     string
	customVocab  []string
	pcmBytes     int
	modelName    string
	capturedSess *live.Session
	verdict      sttShadowVerdict
	err          error
	latMs        float64
	once         sync.Once
}

func (r *sttShadowEarlyRun) Cancel() {
	if r != nil {
		r.once.Do(func() {
			if r.cancel != nil {
				r.cancel()
			}
		})
	}
}

func (r *sttShadowEarlyRun) Commit(turnSeq uint64, pointOnly, deepReasoning, questionOnly bool) {
	if r != nil && r.hub != nil {
		r.CommitWithGen(turnSeq, r.hub.CurrentGen(), pointOnly, deepReasoning, questionOnly)
	}
}

func (r *sttShadowEarlyRun) CommitWithGen(
	turnSeq, capturedTurnGen uint64,
	pointOnly, deepReasoning, questionOnly bool,
) {
	if r == nil || r.hub == nil {
		return
	}
	capturedIngressSeq := r.hub.CommittedIngressSeq()
	r.once.Do(func() {
		go func() {
			defer func() {
				if r.cancel != nil {
					r.cancel()
				}
			}()
			<-r.done
			if r.err != nil {
				log.Printf("[adk-computer-use] stt_shadow (%s) err (lat=%.0fms): %v", r.modelName, r.latMs, r.err)
				return
			}
			parentCtx := r.hub.hubCtx
			if parentCtx == nil {
				parentCtx = context.Background()
			}
			decCtx, decCancel := context.WithTimeout(parentCtx, sttShadowDecisionsTimeout+200*time.Millisecond)
			defer decCancel()
			r.hub.applySTTShadowVerdict(
				decCtx,
				turnSeq,
				r.gen,
				capturedTurnGen,
				r.stopEpoch,
				capturedIngressSeq,
				r.capturedSess,
				r.modelName,
				r.liveText,
				r.customVocab,
				r.pcmBytes,
				r.latMs,
				r.verdict,
				pointOnly,
				deepReasoning,
				questionOnly,
			)
		}()
	})
}

func (h *Hub) startSTTShadowEarly(
	ctx context.Context,
	wavBytes []byte,
	pcmBytes int,
	gen uint64,
	liveText string,
	customVocab []string,
) *sttShadowEarlyRun {
	if h == nil || len(wavBytes) == 0 || pcmBytes < sttShadowMinAudioB || gen == 0 ||
		!h.sttShadowShouldVerifyUtterance(liveText) {
		return nil
	}
	verifyFn, clientCfg, ok := h.resolveSTTShadowBackend()
	if !ok {
		return nil
	}
	if customVocab == nil {
		customVocab = h.sttCombinedCustomVocabulary()
	}
	h.mu.RLock()
	capturedSess := h.session
	h.mu.RUnlock()
	if ctx == nil {
		ctx = h.hubCtx
	}
	if ctx == nil {
		ctx = context.Background()
	}
	runCtx, cancel := context.WithTimeout(ctx, sttShadowTimeout)
	run := &sttShadowEarlyRun{
		hub: h, cancel: cancel, done: make(chan struct{}), gen: gen, stopEpoch: h.stopEpoch.Load(), liveText: liveText,
		customVocab: customVocab, pcmBytes: pcmBytes, modelName: sttShadowModelName(), capturedSess: capturedSess,
	}
	go func() {
		defer close(run.done)
		run.verdict, run.latMs, run.err = h.runSTTShadowVerify(
			runCtx,
			verifyFn,
			clientCfg,
			wavBytes,
			liveText,
			customVocab,
		)
	}()
	return run
}

func (h *Hub) launchConcurrentSTTShadow(turnSeq uint64, liveText string, pointOnly, deepReasoning, questionOnly bool) {
	if h == nil || !h.sttShadowShouldVerifyUtterance(liveText) {
		return
	}
	wavBytes, pcmBytes := h.snapshotAppendSTTShadowAudio()
	if run := h.startSTTShadowEarly(h.hubCtx, wavBytes, pcmBytes, h.sttShadowGen.Add(1), liveText, nil); run != nil {
		run.Commit(turnSeq, pointOnly, deepReasoning, questionOnly)
	}
}

func (h *Hub) sttShadowSessionState(
	gen, turnGen, startStopEpoch uint64,
	capturedSess *live.Session,
) (*live.Session, string, bool) {
	if h.sttShadowGen.Load() != gen || h.CurrentGen() != turnGen ||
		(startStopEpoch > 0 && h.stopEpoch.Load() != startStopEpoch) {
		return nil, "", false
	}
	h.mu.RLock()
	curSess, safetyState := h.session, h.hostSafetyState
	h.mu.RUnlock()
	return curSess, safetyState, curSess == capturedSess
}

func (h *Hub) broadcastSTTShadowNoise(source, modelName, liveText string, latMs float64, extra map[string]any) {
	payload := map[string]any{
		"type":       "ambient_ignored",
		"source":     source,
		"model":      modelName,
		"reason":     "stt_shadow_noise",
		"latency_ms": latMs,
	}
	for k, v := range extra {
		payload[k] = v
	}
	if h.sessionCtx == nil || !h.sessionCtx.Snapshot().Denylisted {
		payload["text"] = truncateLog(liveText, 80)
	}
	h.broadcastAll(payload)
}

func (h *Hub) broadcastSTTShadowCorrected(
	source, modelName, original, corrected string,
	latMs float64,
	patchedInPlace bool,
) {
	payload := map[string]any{
		"type":       "stt_corrected",
		"model":      modelName,
		"original":   original,
		"text":       corrected,
		"latency_ms": latMs,
	}
	if source != "" {
		payload["source"] = source
	}
	if patchedInPlace {
		payload["patched_in_place"] = true
	}
	h.broadcastAll(payload)
}

func (h *Hub) applySTTShadowVerdict(
	ctx context.Context,
	turnSeq, gen, capturedTurnGen, startStopEpoch, capturedIngressSeq uint64,
	capturedSess *live.Session,
	modelName, liveText string,
	customVocab []string,
	pcmBytes int,
	latMs float64,
	verdict sttShadowVerdict,
	pointOnly, deepReasoning, questionOnly bool,
) {
	if startStopEpoch == 0 {
		startStopEpoch = h.stopEpoch.Load()
	}
	curSess, safetyState, ok := h.sttShadowSessionState(gen, capturedTurnGen, startStopEpoch, capturedSess)
	if !ok {
		return
	}
	stillShadowCurrent := func() bool {
		return h.sttShadowGen.Load() == gen &&
			h.CurrentGen() == capturedTurnGen &&
			h.stopEpoch.Load() == startStopEpoch &&
			(capturedIngressSeq == 0 || h.CommittedIngressSeq() <= capturedIngressSeq)
	}
	if !stillShadowCurrent() {
		return
	}
	h.recordEvent("stt_shadow_verdict", map[string]any{
		"model":     modelName,
		"verdict":   verdict.Verdict,
		"live_text": truncateLog(liveText, 100),
		"corrected": truncateLog(
			verdict.Text,
			100,
		),
		"vocab_cnt":  len(customVocab),
		"latency_ms": latMs,
		"pcm_bytes":  pcmBytes,
	})
	switch verdict.Verdict {
	case "NOISE":
		if !stillShadowCurrent() {
			return
		}
		canceled := h.CancelActiveForGen(capturedTurnGen, "stt_shadow_noise")
		if h.CurrentGen() != capturedTurnGen {
			return
		}
		log.Printf(
			"[adk-computer-use] stt_shadow (%s) -> NOISE (lat=%.0fms, canceled=%v): canceling hallucinated turn %q",
			modelName,
			latMs,
			canceled,
			truncateLog(liveText, 80),
		)
		h.sessionCtx.ExcludeFromMemory(liveText)
		if curSess != nil {
			if fnl := curSess.Funnel(); fnl != nil {
				fnl.ClearGoal("stt_shadow_noise")
			}
		}
		h.broadcastSTTShadowNoise("stt_shadow", modelName, liveText, latMs, nil)

	case "CORRECT":
		if !sttTextsMateriallyDiffer(liveText, verdict.Text) || safetyState == "yielded" || safetyState == "stopped" ||
			!stillShadowCurrent() {
			return
		}
		turnRunning := h.Active()
		action := h.decideSTTShadowCorrectionAction(ctx, liveText, verdict.Text, "", customVocab, turnRunning, false)
		if !stillShadowCurrent() {
			return
		}
		if action == sttShadowActionKeepLive ||
			(action == sttShadowActionPatchInPlace && (!turnRunning || !h.Active())) {
			log.Printf(
				"[adk-computer-use] stt_shadow (%s) -> KEEP_LIVE (action=%s, turnRunning=%v, lat=%.0fms): keeping %q over %q",
				modelName,
				action,
				turnRunning,
				latMs,
				truncateLog(liveText, 80),
				truncateLog(verdict.Text, 80),
			)
			return
		}
		if action == sttShadowActionPatchInPlace {
			if h.planner != nil && !pointOnly && !questionOnly &&
				h.planner.PatchActiveDirective(liveText, verdict.Text) {
				h.sessionCtx.ExcludeFromMemory(liveText)
				h.patchUserIntentDirective(liveText, verdict.Text, verdict.Text)
				log.Printf(
					"[adk-computer-use] stt_shadow (%s) -> CORRECT (patched in-place, action=%s, lat=%.0fms): %q -> %q",
					modelName,
					action,
					latMs,
					truncateLog(liveText, 80),
					truncateLog(verdict.Text, 80),
				)
				h.broadcastSTTShadowCorrected("", modelName, liveText, verdict.Text, latMs, true)
				return
			}
			log.Printf(
				"[adk-computer-use] stt_shadow (%s) -> KEEP_LIVE (patch_in_place not applied, lat=%.0fms): keeping %q over %q",
				modelName,
				latMs,
				truncateLog(liveText, 80),
				truncateLog(verdict.Text, 80),
			)
			return
		}
		// Only the corrected transcript may reach MEMORY.md.
		h.sessionCtx.ExcludeFromMemory(liveText)
		if h.planner != nil && !pointOnly && !questionOnly &&
			h.planner.PatchActiveDirectiveIfMutated(liveText, verdict.Text) {
			h.patchUserIntentDirective(liveText, verdict.Text, verdict.Text)
			log.Printf(
				"[adk-computer-use] stt_shadow (%s) -> CORRECT (patched in-place, action=%s, lat=%.0fms): %q -> %q",
				modelName,
				action,
				latMs,
				truncateLog(liveText, 80),
				truncateLog(verdict.Text, 80),
			)
			h.broadcastSTTShadowCorrected("", modelName, liveText, verdict.Text, latMs, true)
			return
		}
		if !stillShadowCurrent() {
			return
		}
		log.Printf(
			"[adk-computer-use] stt_shadow (%s) -> CORRECT (restart, action=%s, lat=%.0fms): %q -> %q",
			modelName,
			action,
			latMs,
			truncateLog(liveText, 80),
			truncateLog(verdict.Text, 80),
		)
		h.broadcastSTTShadowCorrected("", modelName, liveText, verdict.Text, latMs, false)
		if h.planner != nil {
			h.startTurn(context.Background(), turnSpec{
				Origin: originShadowRelaunch, TurnSeq: turnSeq, Text: verdict.Text,
				PointOnly: pointOnly, DeepReasoning: deepReasoning, QuestionOnly: questionOnly,
				StartStopEpoch: startStopEpoch, IngressSeq: capturedIngressSeq,
			})
		}
	}
}

func (h *Hub) launchAsyncAppendSTTShadow(
	turnSeq, capturedTurnGen uint64,
	inbox *live.TurnInbox,
	entryID live.InboxEntryID,
	liveText, priorIntent string,
	deepReasoning bool,
	wavBytes []byte,
	pcmBytes int,
) {
	if h == nil || len(wavBytes) == 0 || pcmBytes < sttShadowMinAudioB || !h.sttShadowShouldVerifyUtterance(liveText) {
		return
	}
	verifyFn, clientCfg, ok := h.resolveSTTShadowBackend()
	if !ok {
		return
	}
	capturedShadowGen := h.sttShadowGen.Load()
	capturedStopEpoch := h.stopEpoch.Load()
	h.mu.RLock()
	capturedSess := h.session
	h.mu.RUnlock()
	modelName, customVocab, groundTerms := sttShadowModelName(), h.sttCombinedCustomVocabulary(), h.sttGroundingTerms()

	go func() {
		parentCtx := h.hubCtx
		if parentCtx == nil {
			parentCtx = context.Background()
		}
		ctx, cancel := context.WithTimeout(parentCtx, sttShadowAppendTimeout)
		defer cancel()
		verdict, latMs, err := h.runSTTShadowVerify(ctx, verifyFn, clientCfg, wavBytes, liveText, customVocab)
		if err != nil {
			log.Printf("[adk-computer-use] stt_shadow_append (%s) async err (lat=%.0fms): %v", modelName, latMs, err)
			return
		}
		_, safetyState, ok := h.sttShadowSessionState(
			capturedShadowGen,
			capturedTurnGen,
			capturedStopEpoch,
			capturedSess,
		)
		if !ok {
			return
		}
		h.recordEvent("stt_shadow_append", map[string]any{
			"model":     modelName,
			"verdict":   verdict.Verdict,
			"live_text": truncateLog(liveText, 100),
			"corrected": truncateLog(
				verdict.Text,
				100,
			),
			"vocab_cnt":  len(customVocab),
			"latency_ms": latMs,
			"pcm_bytes":  pcmBytes,
			"turn_seq":   turnSeq,
		})
		samePinnedTurn := func() bool {
			return h.Active() && h.CurrentGen() == capturedTurnGen
		}
		switch verdict.Verdict {
		case "NOISE":
			retracted := inbox.Retract(entryID)
			if retracted && h.CurrentGen() == capturedTurnGen {
				h.removeUserIntentDirective(liveText, priorIntent)
			}
			log.Printf(
				"[adk-computer-use] stt_shadow_append (%s) -> NOISE (lat=%.0fms, retracted=%v): %q",
				modelName,
				latMs,
				retracted,
				truncateLog(liveText, 80),
			)
			h.sessionCtx.ExcludeFromMemory(liveText)
			h.broadcastSTTShadowNoise(
				"stt_shadow_append",
				modelName,
				liveText,
				latMs,
				map[string]any{"retracted": retracted},
			)
		case "CORRECT":
			if strings.TrimSpace(verdict.Text) == "" || !sttTextsMateriallyDiffer(liveText, verdict.Text) ||
				safetyState == "yielded" || safetyState == "stopped" ||
				h.sttShadowGen.Load() != capturedShadowGen ||
				h.stopEpoch.Load() != capturedStopEpoch || !samePinnedTurn() {
				return
			}
			if sttLiveGroundedInGoalOrScreen(liveText, verdict.Text, priorIntent, groundTerms) {
				log.Printf(
					"[adk-computer-use] stt_shadow_append (%s) -> KEEP_LIVE (grounded in goal/screen, lat=%.0fms): keeping %q over %q",
					modelName,
					latMs,
					truncateLog(liveText, 80),
					truncateLog(verdict.Text, 80),
				)
				return
			}
			if h.activeDecisionsClient() != nil || h.hasSTTShadowCompareHook() {
				// Use a fresh context so compare never inherits a spent verify deadline.
				cmpCtx, cmpCancel := context.WithTimeout(parentCtx, sttShadowDecisionsTimeout)
				act := h.decideSTTShadowCorrectionAction(
					cmpCtx,
					liveText,
					verdict.Text,
					priorIntent,
					customVocab,
					true,
					true,
				)
				cmpCancel()
				if act == sttShadowActionKeepLive {
					log.Printf(
						"[adk-computer-use] stt_shadow_append (%s) -> KEEP_LIVE (lat=%.0fms): keeping %q over %q",
						modelName,
						latMs,
						truncateLog(liveText, 80),
						truncateLog(verdict.Text, 80),
					)
					return
				}
				if h.sttShadowGen.Load() != capturedShadowGen ||
					h.stopEpoch.Load() != capturedStopEpoch || !samePinnedTurn() {
					return
				}
			}
			if !inbox.CorrectWithOptions(entryID, verdict.Text, deepReasoning) {
				log.Printf(
					"[adk-computer-use] stt_shadow_append (%s) -> CORRECT skipped (inbox closed/unavailable, lat=%.0fms): %q -> %q",
					modelName,
					latMs,
					truncateLog(liveText, 80),
					truncateLog(verdict.Text, 80),
				)
				return
			}
			h.sessionCtx.ExcludeFromMemory(liveText)
			h.patchUserIntentDirective(liveText, verdict.Text, strings.TrimSpace(priorIntent+" "+verdict.Text))
			log.Printf(
				"[adk-computer-use] stt_shadow_append (%s) -> CORRECT (patched in-place, lat=%.0fms): %q -> %q",
				modelName,
				latMs,
				truncateLog(liveText, 80),
				truncateLog(verdict.Text, 80),
			)
			h.broadcastSTTShadowCorrected("stt_shadow_append", modelName, liveText, verdict.Text, latMs, true)
		}
	}()
}

func (h *Hub) hasSTTShadowCompareHook() bool {
	if h == nil {
		return false
	}
	h.sttShadowMu.Lock()
	ok := h.sttShadowCompareFn != nil
	h.sttShadowMu.Unlock()
	return ok
}

func replaceLastDirectiveSubstring(current, target, replacement string) (string, bool) {
	cleanCur, cleanTgt := strings.TrimSpace(current), strings.TrimSpace(target)
	if cleanCur == "" || cleanTgt == "" {
		return cleanCur, false
	}
	idx, matchLen := strings.LastIndex(cleanCur, cleanTgt), len(cleanTgt)
	if idx < 0 {
		lowCur, lowTgt := strings.ToLower(cleanCur), strings.ToLower(cleanTgt)
		idx = strings.LastIndex(lowCur, lowTgt)
		if idx < 0 || len(lowCur) != len(cleanCur) {
			return cleanCur, false
		}
		matchLen = len(lowTgt)
	}
	var parts []string
	for _, p := range []string{strings.TrimSpace(cleanCur[:idx]), strings.TrimSpace(replacement), strings.TrimSpace(cleanCur[idx+matchLen:])} {
		if p != "" {
			parts = append(parts, p)
		}
	}
	return strings.Join(parts, " "), true
}

func (h *Hub) removeUserIntentDirective(liveText, fallbackIntent string) {
	h.applyUserIntentDirectivePatch(liveText, "", fallbackIntent)
}

func (h *Hub) patchUserIntentDirective(liveText, corrected, fallbackIntent string) {
	h.applyUserIntentDirectivePatch(liveText, corrected, fallbackIntent)
}

func (h *Hub) applyUserIntentDirectivePatch(liveText, replacement, fallbackIntent string) {
	if h == nil {
		return
	}
	if updated, ok := replaceLastDirectiveSubstring(h.currentUserIntent(), liveText, replacement); ok && updated != "" {
		h.setUserIntent(updated)
		return
	}
	if fb := strings.TrimSpace(fallbackIntent); fb != "" {
		h.setUserIntent(fb)
	}
}
