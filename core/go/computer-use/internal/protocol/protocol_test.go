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

package protocol

import (
	"bytes"
	"encoding/json"
	"math"
	"strings"
	"testing"
)

func TestDefaultSettingsAndValidate(t *testing.T) {
	s := DefaultSettings()
	if !s.Enabled {
		t.Fatalf("expected standalone default Enabled=true")
	}
	if s.Shortcut != "Ctrl+Space" || s.Voice != "Aoede" || s.ActionSpeed != ActionSpeedFast || s.ReviewPauseS != 3.0 ||
		s.PointerTolerance != PointerToleranceStandard ||
		s.VoiceOutput ||
		s.OverlayFadeS != 30.0 ||
		s.SafetyMode != SafetyModeStandard ||
		s.SafetyProbe ||
		s.DryRun {
		t.Fatalf("unexpected defaults: %+v", s)
	}
	if err := s.Validate(); err != nil {
		t.Fatalf("DefaultSettings().Validate() failed: %v", err)
	}
	for _, tol := range []PointerTolerance{PointerToleranceSensitive, PointerToleranceStandard, PointerToleranceController} {
		good := s
		good.PointerTolerance = tol
		if err := good.Validate(); err != nil {
			t.Fatalf("expected valid pointer_tolerance %q, got %v", tol, err)
		}
	}
	rawSettings, err := json.Marshal(s)
	if err != nil {
		t.Fatalf("marshal settings: %v", err)
	}
	if !strings.Contains(string(rawSettings), `"pointer_tolerance":"standard"`) {
		t.Fatalf("expected pointer_tolerance JSON key, got %s", string(rawSettings))
	}

	bad := s
	bad.ModelSpeed = "turbo"
	if err := bad.Validate(); err == nil {
		t.Fatal("expected invalid model_speed error")
	}

	bad = s
	bad.ActionSpeed = "ludicrous"
	if err := bad.Validate(); err == nil {
		t.Fatal("expected invalid action_speed error")
	}

	bad = s
	bad.KeepFocus = "sometimes"
	if err := bad.Validate(); err == nil {
		t.Fatal("expected invalid keep_focus error")
	}

	bad = s
	bad.PointerTolerance = "ultra_loose"
	if err := bad.Validate(); err == nil {
		t.Fatal("expected invalid pointer_tolerance error")
	}

	for _, mode := range []string{SafetyModeStandard, SafetyModeStrict, SafetyModeMinimal} {
		good := s
		good.SafetyMode = mode
		if err := good.Validate(); err != nil {
			t.Fatalf("expected valid safety_mode %q, got %v", mode, err)
		}
	}
	bad = s
	bad.SafetyMode = "yolo"
	if err := bad.Validate(); err == nil {
		t.Fatal("expected invalid safety_mode error")
	}

	bad = s
	bad.ReviewPauseS = 31
	if err := bad.Validate(); err == nil {
		t.Fatal("expected out-of-range review_pause_s error")
	}

	for _, okFade := range []float64{0, 5, 120} {
		good := s
		good.OverlayFadeS = okFade
		if err := good.Validate(); err != nil {
			t.Fatalf("expected valid overlay_fade_s %v, got %v", okFade, err)
		}
	}
	for _, badFade := range []float64{-1, 120.1} {
		bad = s
		bad.OverlayFadeS = badFade
		if err := bad.Validate(); err == nil {
			t.Fatalf("expected out-of-range overlay_fade_s error for %v", badFade)
		}
	}
}

func TestCardBlockRoundTripAndStrictRejection(t *testing.T) {
	w, h := 200, 120
	blocks := []CardBlock{
		NewTextBlock("hello", "strong"),
		NewKvBlock([]KvItem{{Key: "FPS", Value: "1.0"}}),
		NewListBlock([]string{"one", "two"}, true),
		NewTableBlock([]string{"Col"}, [][]string{{"val"}}),
		NewScoreboardBlock([]string{"A", "B"}, map[string]int{"A": 3, "B": 2}, 4, "active"),
		NewProgressBlock("Upload", 42, 100),
		NewStepsBlock([]StepItem{{Label: "Pair", Status: "done", Detail: "ok"}}),
		NewDiagramSvgBlock(
			`<svg xmlns="http://www.w3.org/2000/svg"><rect width="10" height="10"/></svg>`,
			"box",
			&w,
			&h,
		),
	}

	raw, err := json.Marshal(blocks)
	if err != nil {
		t.Fatalf("marshal blocks: %v", err)
	}
	var decoded []CardBlock
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal blocks: %v", err)
	}
	if len(decoded) != len(blocks) {
		t.Fatalf("got %d blocks, want %d", len(decoded), len(blocks))
	}
	if decoded[0].Text == nil || decoded[0].Text.Text != "hello" || decoded[0].Text.Emphasis != "strong" {
		t.Fatalf("unexpected text block: %+v", decoded[0])
	}
	if decoded[7].DiagramSVG == nil || *decoded[7].DiagramSVG.Width != 200 {
		t.Fatalf("unexpected diagram block: %+v", decoded[7])
	}

	// Zero HTML allowed: unknown kind and extra fields must fail.
	for _, badJSON := range []string{
		`{"kind":"html","html":"<script>alert(1)</script>"}`,
		`{"kind":"text","text":"ok","html":"<b>nope</b>"}`,
		`{"kind":"text","text":"ok","emphasis":"blink"}`,
		`{"kind":"progress","value":-1,"max":100}`,
		`{"kind":"steps","steps":[{"label":"x","status":"unknown"}]}`,
	} {
		var blk CardBlock
		if err := json.Unmarshal([]byte(badJSON), &blk); err == nil {
			t.Fatalf("expected error for %s, got %+v", badJSON, blk)
		}
	}
}

func TestOverlayCardAndAnnotationClamp(t *testing.T) {
	card := OverlayCard{
		ID: "c1",
		X:  -50,
		Y:  2000,
		W:  900,
		H:  10,
	}
	card.Clamp()
	if card.X != 0 || card.Y != CoordMax || card.W != MaxCardWidth || card.H != MinCardSize {
		t.Fatalf("unexpected clamped card: %+v", card)
	}

	x2, y2 := 1500, -10
	ann := Annotation{
		ID:     "a1",
		Kind:   AnnotationArrow,
		X:      -5,
		Y:      1200,
		X2:     &x2,
		Y2:     &y2,
		Points: [][2]int{{-1, 500}, {1001, 20}},
		TTLS:   -3,
	}
	ann.Clamp()
	if ann.X != 0 || ann.Y != CoordMax || *ann.X2 != CoordMax || *ann.Y2 != 0 {
		t.Fatalf("unexpected clamped annotation: %+v", ann)
	}
	if ann.Points[0] != ([2]int{0, 500}) || ann.Points[1] != ([2]int{CoordMax, 20}) || ann.TTLS != 0 {
		t.Fatalf("unexpected clamped points/ttl: %+v", ann)
	}
}

func TestPairingAndHMAC(t *testing.T) {
	code, err := GeneratePairCode()
	if err != nil {
		t.Fatalf("GeneratePairCode: %v", err)
	}
	if len(code) != 6 {
		t.Fatalf("pair code len=%d, want 6 (%q)", len(code), code)
	}
	for _, r := range code {
		if r < '0' || r > '9' {
			t.Fatalf("non-digit in pair code %q", code)
		}
	}

	nonce, err := GenerateChallenge()
	if err != nil {
		t.Fatalf("GenerateChallenge: %v", err)
	}
	if len(nonce) != 64 {
		t.Fatalf("challenge hex len=%d, want 64", len(nonce))
	}

	sig := SignChallenge("host-1", "top-secret", nonce)
	if !VerifyChallenge("host-1", "top-secret", nonce, sig) {
		t.Fatal("VerifyChallenge failed for valid signature")
	}
	if VerifyChallenge("host-2", "top-secret", nonce, sig) {
		t.Fatal("VerifyChallenge accepted mismatched hostID")
	}
	if VerifyChallenge("host-1", "wrong", nonce, sig) {
		t.Fatal("VerifyChallenge accepted mismatched secret")
	}
	if VerifyChallenge("host-1", "top-secret", nonce+"0", sig) {
		t.Fatal("VerifyChallenge accepted mismatched nonce")
	}
	if VerifyChallenge("host-1", "", nonce, sig) || VerifyChallenge("host-1", "top-secret", "", sig) ||
		VerifyChallenge("host-1", "top-secret", nonce, "") {
		t.Fatal("VerifyChallenge accepted empty credential material")
	}
}

func TestBinaryVideoFraming(t *testing.T) {
	jpegPayload := []byte{0xff, 0xd8, 0xff, 0xe0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0xff, 0xd9}
	if !IsValidJPEG(jpegPayload) {
		t.Fatal("expected valid JPEG magic")
	}
	if IsValidJPEG([]byte{0x89, 'P', 'N', 'G'}) {
		t.Fatal("PNG must not pass IsValidJPEG")
	}

	encoded, err := EncodeBinaryVideoFrame(42, 1280, 720, jpegPayload)
	if err != nil {
		t.Fatalf("EncodeBinaryVideoFrame: %v", err)
	}
	fid, w, h, gotJPEG, err := ParseBinaryVideoFrame(encoded)
	if err != nil {
		t.Fatalf("ParseBinaryVideoFrame: %v", err)
	}
	if fid != 42 || w != 1280 || h != 720 || !bytes.Equal(gotJPEG, jpegPayload) {
		t.Fatalf("decoded mismatch: fid=%d w=%d h=%d jpeg=%x", fid, w, h, gotJPEG)
	}

	// Headerless [0x02][JPEG] format.
	rawFrame := append([]byte{FrameVideoJPEG}, jpegPayload...)
	fid, w, h, gotJPEG, err = ParseBinaryVideoFrame(rawFrame)
	if err != nil {
		t.Fatalf("ParseBinaryVideoFrame headerless: %v", err)
	}
	if fid != 0 || w != 0 || h != 0 || !bytes.Equal(gotJPEG, jpegPayload) {
		t.Fatalf("headerless decoded mismatch: fid=%d w=%d h=%d", fid, w, h)
	}

	// Oversized JPEG must be rejected.
	huge := append([]byte{0xff, 0xd8, 0xff}, bytes.Repeat([]byte{0x01}, MaxJPEGFrameBytes)...)
	if _, err := EncodeBinaryVideoFrame(1, 100, 100, huge); err == nil {
		t.Fatal("expected error for oversized JPEG")
	}

	// Wrong frame prefix.
	badPrefix := append([]byte{FrameAudioPCM}, jpegPayload...)
	if _, _, _, _, err := ParseBinaryVideoFrame(badPrefix); err == nil || !strings.Contains(err.Error(), "prefix") {
		t.Fatalf("expected prefix error, got %v", err)
	}

	// 0x03 binary video frame with precomputed 64-bit dHash.
	const wantHash uint64 = 0x0123456789abcdef
	encodedWithHash, err := EncodeBinaryVideoFrameWithHash(99, 1280, 800, wantHash, jpegPayload)
	if err != nil {
		t.Fatalf("EncodeBinaryVideoFrameWithHash: %v", err)
	}
	if len(encodedWithHash) != videoHeaderWithHashLen+len(jpegPayload) || encodedWithHash[0] != FrameVideoJPEGWithHash {
		t.Fatalf("unexpected 0x03 packet layout: len=%d prefix=0x%02x", len(encodedWithHash), encodedWithHash[0])
	}
	fid, w, h, gotHash, hasHash, gotJPEG, err := ParseBinaryVideoFrameWithHash(encodedWithHash)
	if err != nil {
		t.Fatalf("ParseBinaryVideoFrameWithHash(0x03): %v", err)
	}
	if fid != 99 || w != 1280 || h != 800 || !hasHash || gotHash != wantHash || !bytes.Equal(gotJPEG, jpegPayload) {
		t.Fatalf("0x03 decoded mismatch: fid=%d w=%d h=%d hasHash=%v hash=%016x jpeg=%x", fid, w, h, hasHash, gotHash, gotJPEG)
	}
	// Legacy ParseBinaryVideoFrame must also accept 0x03 transparently.
	fid, w, h, gotJPEG, err = ParseBinaryVideoFrame(encodedWithHash)
	if err != nil || fid != 99 || w != 1280 || h != 800 || !bytes.Equal(gotJPEG, jpegPayload) {
		t.Fatalf("ParseBinaryVideoFrame(0x03) mismatch: fid=%d w=%d h=%d err=%v", fid, w, h, err)
	}
	// 0x02 frame reports hasDiffHash=false.
	_, _, _, gotHash, hasHash, _, err = ParseBinaryVideoFrameWithHash(encoded)
	if err != nil || hasHash || gotHash != 0 {
		t.Fatalf("expected hasDiffHash=false for 0x02, got hasHash=%v hash=%016x err=%v", hasHash, gotHash, err)
	}
	// Truncated or oversized 0x03 frames must be rejected.
	if _, _, _, _, _, _, err := ParseBinaryVideoFrameWithHash(encodedWithHash[:videoHeaderWithHashLen+2]); err == nil {
		t.Fatal("expected error for truncated 0x03 frame")
	}
	if _, err := EncodeBinaryVideoFrameWithHash(1, 100, 100, wantHash, huge); err == nil {
		t.Fatal("expected error for oversized 0x03 JPEG")
	}
}

func TestActionKindOpenURL(t *testing.T) {
	if !ActionOpenURL.Valid() {
		t.Fatal("expected ActionOpenURL.Valid() == true")
	}
	if string(ActionOpenURL) != "open_url" {
		t.Fatalf("ActionOpenURL = %q, want %q", ActionOpenURL, "open_url")
	}
	if ActionKind("not_a_real_action").Valid() {
		t.Fatal("expected unknown ActionKind to be invalid")
	}
	cmd := ActionCommand{
		ID:   "url-1",
		Kind: ActionOpenURL,
		Args: map[string]any{"url": "https://example.com"},
	}
	raw, err := json.Marshal(cmd)
	if err != nil {
		t.Fatalf("marshal ActionCommand: %v", err)
	}
	var decoded ActionCommand
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal ActionCommand: %v", err)
	}
	if decoded.Kind != ActionOpenURL || decoded.Args["url"] != "https://example.com" {
		t.Fatalf("unexpected decoded ActionCommand: %+v", decoded)
	}
}

func TestSettingsPushToTalkBackgroundAXAndSkipVisualVerify(t *testing.T) {
	s := DefaultSettings()
	if s.PushToTalk || s.BackgroundAX {
		t.Fatalf("expected PushToTalk=false and BackgroundAX=false by default, got %+v", s)
	}
	s.PushToTalk = true
	s.BackgroundAX = true
	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatalf("marshal Settings: %v", err)
	}
	var decoded Settings
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal Settings: %v", err)
	}
	if !decoded.PushToTalk || !decoded.BackgroundAX {
		t.Fatalf("Settings round-trip lost PushToTalk/BackgroundAX: %+v", decoded)
	}

	cmdDefault := ActionCommand{ID: "a1", Kind: ActionHotkey, Args: map[string]any{"keys": []string{"cmd", "c"}}}
	rawDefault, err := json.Marshal(cmdDefault)
	if err != nil {
		t.Fatalf("marshal ActionCommand default: %v", err)
	}
	if strings.Contains(string(rawDefault), "skip_visual_verify") {
		t.Fatalf("expected skip_visual_verify omitted when false, got %s", string(rawDefault))
	}

	cmdSkip := cmdDefault
	cmdSkip.SkipVisualVerify = true
	rawSkip, err := json.Marshal(cmdSkip)
	if err != nil {
		t.Fatalf("marshal ActionCommand skip: %v", err)
	}
	var decodedCmd ActionCommand
	if err := json.Unmarshal(rawSkip, &decodedCmd); err != nil {
		t.Fatalf("unmarshal ActionCommand skip: %v", err)
	}
	if !decodedCmd.SkipVisualVerify {
		t.Fatalf("expected SkipVisualVerify=true after round-trip, got %+v", decodedCmd)
	}
}

func TestDialogAndFrameMetaProtocolFieldsRoundTrip(t *testing.T) {
	cmdEmpty := ActionCommand{ID: "c1", Kind: ActionClick, Args: map[string]any{"x": 100, "y": 200}}
	rawEmpty, err := json.Marshal(cmdEmpty)
	if err != nil {
		t.Fatalf("marshal empty ActionCommand: %v", err)
	}
	if strings.Contains(string(rawEmpty), "dialog_text") || strings.Contains(string(rawEmpty), "layer") {
		t.Fatalf("expected dialog_text/layer omitted when empty, got %s", string(rawEmpty))
	}

	cmdDialog := cmdEmpty
	cmdDialog.DialogText = "Delete 'Report 12'? This cannot be undone."
	cmdDialog.Layer = "dialog"
	rawDialog, err := json.Marshal(cmdDialog)
	if err != nil {
		t.Fatalf("marshal dialog ActionCommand: %v", err)
	}
	var decodedCmd ActionCommand
	if err := json.Unmarshal(rawDialog, &decodedCmd); err != nil {
		t.Fatalf("unmarshal dialog ActionCommand: %v", err)
	}
	if decodedCmd.DialogText != cmdDialog.DialogText || decodedCmd.Layer != "dialog" {
		t.Fatalf("ActionCommand dialog/layer round-trip mismatch: %+v", decodedCmd)
	}

	metaEmpty := HostFrameMeta{Type: "frame_meta", FrameID: 42}
	rawMetaEmpty, err := json.Marshal(metaEmpty)
	if err != nil {
		t.Fatalf("marshal empty HostFrameMeta: %v", err)
	}
	for _, omitted := range []string{"display_time_ms", "changed_rect", "capture_region", "dialog_text", "layer"} {
		if strings.Contains(string(rawMetaEmpty), omitted) {
			t.Fatalf("expected %s omitted when empty, got %s", omitted, string(rawMetaEmpty))
		}
	}

	metaFull := HostFrameMeta{
		Type:          "frame_meta",
		FrameID:       43,
		DisplayTimeMs: 1765842160123,
		ChangedRect:   []float64{0.1, 0.2, 0.3, 0.4},
		CaptureRegion: []float64{100, 50, 1280, 800},
		DialogText:    "Saved successfully",
		Layer:         "sheet",
	}
	rawMetaFull, err := json.Marshal(metaFull)
	if err != nil {
		t.Fatalf("marshal full HostFrameMeta: %v", err)
	}
	var decodedMeta HostFrameMeta
	if err := json.Unmarshal(rawMetaFull, &decodedMeta); err != nil {
		t.Fatalf("unmarshal full HostFrameMeta: %v", err)
	}
	if decodedMeta.DisplayTimeMs != metaFull.DisplayTimeMs ||
		len(decodedMeta.ChangedRect) != 4 ||
		len(decodedMeta.CaptureRegion) != 4 ||
		decodedMeta.DialogText != metaFull.DialogText ||
		decodedMeta.Layer != metaFull.Layer {
		t.Fatalf("HostFrameMeta round-trip mismatch: %+v", decodedMeta)
	}

	if !ActionTripleClick.Valid() || ActionTripleClick != "triple_click" {
		t.Fatalf("expected ActionTripleClick valid, got %q", ActionTripleClick)
	}
	cmdTriple := ActionCommand{
		ID:               "c-triple",
		Kind:             ActionTripleClick,
		TTLMs:            5000,
		SkipDedupe:       true,
		SkipVisualVerify: false,
		Args:             map[string]any{"x": 200, "y": 300},
	}
	rawTriple, err := json.Marshal(cmdTriple)
	if err != nil {
		t.Fatalf("marshal triple_click: %v", err)
	}
	var decodedTriple ActionCommand
	if err := json.Unmarshal(rawTriple, &decodedTriple); err != nil {
		t.Fatalf("unmarshal triple_click: %v", err)
	}
	if decodedTriple.Kind != ActionTripleClick || !decodedTriple.SkipDedupe || decodedTriple.SkipVisualVerify ||
		decodedTriple.TTLMs != 5000 {
		t.Fatalf("triple_click/SkipDedupe/TTLMs round-trip mismatch: %+v", decodedTriple)
	}

	if !ActionHover.Valid() || ActionHover != "hover" {
		t.Fatalf("expected ActionHover valid, got %q", ActionHover)
	}

	// SkipRunawayActionCount is internal-only (json:"-") and must never appear on the wire.
	cmdInternal := ActionCommand{
		ID:                     "c-internal",
		Kind:                   ActionTypeText,
		SkipRunawayActionCount: true,
		Args:                   map[string]any{"text": "line 2"},
	}
	rawInternal, err := json.Marshal(cmdInternal)
	if err != nil {
		t.Fatalf("marshal internal command: %v", err)
	}
	if strings.Contains(string(rawInternal), "SkipRunawayActionCount") ||
		strings.Contains(string(rawInternal), "skip_runaway") {
		t.Fatalf("expected SkipRunawayActionCount omitted from JSON, got %s", string(rawInternal))
	}
	if strings.Contains(string(rawInternal), "batch_continue") {
		t.Fatalf("expected BatchContinue=false omitted from JSON, got %s", string(rawInternal))
	}

	// BatchContinue=true must serialize as "batch_continue":true on the wire.
	cmdCont := ActionCommand{
		ID:            "c-cont",
		Kind:          ActionTypeText,
		BatchContinue: true,
		Args:          map[string]any{"text": "line 1"},
	}
	rawCont, err := json.Marshal(cmdCont)
	if err != nil {
		t.Fatalf("marshal batch_continue command: %v", err)
	}
	if !strings.Contains(string(rawCont), `"batch_continue":true`) {
		t.Fatalf("expected batch_continue:true in JSON, got %s", string(rawCont))
	}
}

func TestActionRunShellValid(t *testing.T) {
	if ActionRunShell != "run_shell" {
		t.Fatalf("expected ActionRunShell == %q, got %q", "run_shell", ActionRunShell)
	}
	if !ActionRunShell.Valid() {
		t.Fatal("expected ActionRunShell.Valid() == true")
	}
}

func TestActionViewFileValid(t *testing.T) {
	if ActionViewFile != "view_file" {
		t.Fatalf("expected ActionViewFile == %q, got %q", "view_file", ActionViewFile)
	}
	if !ActionViewFile.Valid() {
		t.Fatal("expected ActionViewFile.Valid() == true")
	}
}

func TestHardeningProtocolCSSColorsAndNaNInfNormalization(t *testing.T) {
	t.Parallel()

	// OverlayCard.Clamp sanitizes injected CSS colors back to safe defaults.
	card := OverlayCard{
		ID:          "c1",
		BgColor:     "black; background-image:url(https://evil.test)",
		FgColor:     "#fff; position:fixed",
		AccentColor: "expression(alert(1))",
		TTLS:        math.NaN(),
		UpdatedAt:   math.Inf(1),
	}
	card.Clamp()
	if card.BgColor != "rgba(15, 23, 42, 0.92)" || card.FgColor != "#f8fafc" || card.AccentColor != "#38bdf8" {
		t.Fatalf("OverlayCard.Clamp failed to sanitize colors: %+v", card)
	}
	if card.TTLS != 0 || card.UpdatedAt != 0 {
		t.Fatalf("OverlayCard.Clamp failed to normalize NaN/Inf: ttl=%v updated=%v", card.TTLS, card.UpdatedAt)
	}

	// Annotation.Clamp normalizes NaN/Inf TTLS and CreatedAt.
	ann := Annotation{
		ID:        "a1",
		Kind:      AnnotationBox,
		TTLS:      math.NaN(),
		CreatedAt: math.Inf(-1),
	}
	ann.Clamp()
	if ann.TTLS != 0 || ann.CreatedAt != 0 {
		t.Fatalf("Annotation.Clamp failed to normalize NaN/Inf: ttl=%v created=%v", ann.TTLS, ann.CreatedAt)
	}

	// Settings.Validate rejects invalid CSS text_fg / text_bg.
	badFg := DefaultSettings()
	badFg.TextFg = "#fff; color:red"
	if err := badFg.Validate(); err == nil {
		t.Fatal("expected Settings.Validate to reject invalid text_fg")
	}
	badBg := DefaultSettings()
	badBg.TextBg = "url(javascript:alert(1))"
	if err := badBg.Validate(); err == nil {
		t.Fatal("expected Settings.Validate to reject invalid text_bg")
	}
}

func TestSettingsVoiceActivationAndWakeWordValidation(t *testing.T) {
	t.Parallel()

	s := DefaultSettings()
	if s.VoiceActivation != VoiceActivationSmart {
		t.Fatalf("default VoiceActivation = %q, want %q", s.VoiceActivation, VoiceActivationSmart)
	}
	if s.WakeWord != DefaultWakeWord || DefaultWakeWord != "Hey ADK" {
		t.Fatalf("default WakeWord = %q (DefaultWakeWord=%q), want %q", s.WakeWord, DefaultWakeWord, "Hey ADK")
	}

	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatalf("marshal settings: %v", err)
	}
	if !strings.Contains(string(raw), `"voice_activation":"smart"`) ||
		!strings.Contains(string(raw), `"wake_word":"Hey ADK"`) {
		t.Fatalf("expected voice_activation & wake_word JSON fields, got %s", string(raw))
	}

	// Empty or unknown voice_activation normalizes to smart.
	for _, rawMode := range []VoiceActivationMode{"", "unknown_mode", "  SMART  "} {
		st := DefaultSettings()
		st.VoiceActivation = rawMode
		if err := st.Validate(); err != nil {
			t.Fatalf("Validate(%q): %v", rawMode, err)
		}
		if st.VoiceActivation != VoiceActivationSmart {
			t.Fatalf("Validate(%q) -> %q, want %q", rawMode, st.VoiceActivation, VoiceActivationSmart)
		}
	}

	// wake_word mode is preserved (case/whitespace normalized).
	for _, rawMode := range []VoiceActivationMode{VoiceActivationWakeWord, "  WAKE_WORD "} {
		st := DefaultSettings()
		st.VoiceActivation = rawMode
		if err := st.Validate(); err != nil {
			t.Fatalf("Validate(%q): %v", rawMode, err)
		}
		if st.VoiceActivation != VoiceActivationWakeWord {
			t.Fatalf("Validate(%q) -> %q, want %q", rawMode, st.VoiceActivation, VoiceActivationWakeWord)
		}
	}

	// Empty or whitespace/control-only wake_word normalizes to DefaultWakeWord.
	for _, rawWW := range []string{"", "   ", "\n\t\r", "\x00\x07"} {
		st := DefaultSettings()
		st.WakeWord = rawWW
		if err := st.Validate(); err != nil {
			t.Fatalf("Validate(wake_word=%q): %v", rawWW, err)
		}
		if st.WakeWord != DefaultWakeWord {
			t.Fatalf("Validate(wake_word=%q) -> %q, want %q", rawWW, st.WakeWord, DefaultWakeWord)
		}
	}

	// Strips control characters/newlines and trims surrounding spaces.
	st := DefaultSettings()
	st.WakeWord = "  Hey\n\r\t\x00 Jarvis\x1b  "
	if err := st.Validate(); err != nil {
		t.Fatalf("Validate control chars: %v", err)
	}
	if st.WakeWord != "Hey Jarvis" {
		t.Fatalf("got %q, want %q", st.WakeWord, "Hey Jarvis")
	}

	// Clamps wake_word to max 40 runes (including multi-byte UTF-8 runes).
	longWW := strings.Repeat("é", 55)
	st = DefaultSettings()
	st.WakeWord = longWW
	if err := st.Validate(); err != nil {
		t.Fatalf("Validate long wake_word: %v", err)
	}
	if gotRunes := len([]rune(st.WakeWord)); gotRunes != MaxWakeWordRunes {
		t.Fatalf("clamped rune count = %d, want %d (%q)", gotRunes, MaxWakeWordRunes, st.WakeWord)
	}
}
