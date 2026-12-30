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

// Package protocol defines ADK Computer Use wire models, binary framing helpers,
// and pairing HMAC-SHA256 primitives.
//
// All overlay cards are strictly typed JSON blocks (never model-authored HTML).
// Screen coordinates use a normalized 0..1000 grid so paired hosts map them
// cleanly to any display resolution.
package protocol

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	// HTTP and WebSocket route paths.
	Path       = "/computer_use"
	WSPath     = "/computer_use/ws"
	HostPath   = "/computer_use/host"
	FramesPath = "/computer_use/frames"

	// Binary WebSocket frame type prefixes (1-byte header + payload).
	FrameAudioPCM          byte = 0x01
	FrameVideoJPEG         byte = 0x02
	FrameVideoJPEGWithHash byte = 0x03

	// Payload caps for binary frames.
	MaxAudioFrameBytes = 64 * 1024
	MaxJPEGFrameBytes  = 256 * 1024

	// Normalized 0..1000 coordinate bounds and <=420x420 card cap.
	CoordMax      = 1000
	MinCardSize   = 40
	MaxCardWidth  = 420
	MaxCardHeight = 420

	// Binary video frame header sizes:
	//   - 0x02: 1B type + 4B frame_id + 2B width + 2B height (9B)
	//   - 0x03: 1B type + 4B frame_id + 2B width + 2B height + 8B dHash (17B)
	videoHeaderLen         = 9
	videoHeaderWithHashLen = 17
)

// ModelSpeed selects the planner/reasoning latency profile.
type ModelSpeed string

const (
	ModelSpeedDefault ModelSpeed = "default"
	ModelSpeedFastest ModelSpeed = "fastest"
)

// ActionSpeed selects host pointer/typing cadence.
type ActionSpeed string

const (
	ActionSpeedDeliberate ActionSpeed = "deliberate"
	ActionSpeedBalanced   ActionSpeed = "balanced"
	ActionSpeedFast       ActionSpeed = "fast"
)

// KeepFocus controls whether host focus stays with the user's active window.
type KeepFocus string

const (
	KeepFocusAutomatic KeepFocus = "automatic"
	KeepFocusAlways    KeepFocus = "always"
	KeepFocusNever     KeepFocus = "never"
)

// PointerTolerance controls how much pointer jitter is tolerated before
// triggering user-yield detection on a paired host.
type PointerTolerance string

const (
	PointerToleranceSensitive  PointerTolerance = "sensitive"
	PointerToleranceStandard   PointerTolerance = "standard"
	PointerToleranceController PointerTolerance = "controller"
)

// AnnotationKind enumerates supported screen annotation primitives.
type AnnotationKind string

const (
	AnnotationCircle    AnnotationKind = "circle"
	AnnotationBox       AnnotationKind = "box"
	AnnotationArrow     AnnotationKind = "arrow"
	AnnotationPointer   AnnotationKind = "pointer"
	AnnotationHighlight AnnotationKind = "highlight"
	AnnotationNote      AnnotationKind = "note"
	AnnotationFreehand  AnnotationKind = "freehand"
	AnnotationCallout   AnnotationKind = "callout"
	AnnotationSVG       AnnotationKind = "svg"
	AnnotationDragPath  AnnotationKind = "drag_path"
	AnnotationStep      AnnotationKind = "step"
	AnnotationSpotlight AnnotationKind = "spotlight"
	AnnotationSticker   AnnotationKind = "sticker"
	AnnotationShape     AnnotationKind = "shape"
	AnnotationTextField AnnotationKind = "textfield"
)

// Valid reports whether k is a supported AnnotationKind.
func (k AnnotationKind) Valid() bool {
	switch k {
	case AnnotationCircle, AnnotationBox, AnnotationArrow, AnnotationPointer,
		AnnotationHighlight, AnnotationNote, AnnotationFreehand, AnnotationCallout, AnnotationSVG,
		AnnotationDragPath, AnnotationStep, AnnotationSpotlight,
		AnnotationSticker, AnnotationShape, AnnotationTextField:
		return true
	default:
		return false
	}
}

// ActionKind enumerates host-executable input and capture actions.
type ActionKind string

const (
	ActionClick         ActionKind = "click"
	ActionDoubleClick   ActionKind = "double_click"
	ActionTripleClick   ActionKind = "triple_click"
	ActionRightClick    ActionKind = "right_click"
	ActionMove          ActionKind = "move"
	ActionHover         ActionKind = "hover"
	ActionDrag          ActionKind = "drag"
	ActionScroll        ActionKind = "scroll"
	ActionTypeText      ActionKind = "type_text"
	ActionPressKey      ActionKind = "press_key"
	ActionHotkey        ActionKind = "hotkey"
	ActionOpenApp       ActionKind = "open_app"
	ActionOpenURL       ActionKind = "open_url"
	ActionCaptureClip   ActionKind = "capture_clip"
	ActionWait          ActionKind = "wait"
	ActionWaitForChange ActionKind = "wait_for_change"
	ActionRunShell      ActionKind = "run_shell"
	ActionViewFile      ActionKind = "view_file"
)

const (
	// MaxRunShellTimeoutS caps run_shell timeout_s on every layer: tools, executor, hub and the OSWorld bridge.
	MaxRunShellTimeoutS = 240
	// RunShellAckGraceS is how long Go waits past timeout_s; the host kills at +3s and the bridge gives up at +8s.
	RunShellAckGraceS = 14
)

// Valid reports whether k is a supported ActionKind.
func (k ActionKind) Valid() bool {
	switch k {
	case ActionClick, ActionDoubleClick, ActionTripleClick, ActionRightClick, ActionMove, ActionHover,
		ActionDrag, ActionScroll, ActionTypeText, ActionPressKey,
		ActionHotkey, ActionOpenApp, ActionOpenURL, ActionCaptureClip, ActionWait, ActionWaitForChange, ActionRunShell, ActionViewFile:
		return true
	default:
		return false
	}
}

// SafetyTier ranks action risk from least to most restrictive.
type SafetyTier string

const (
	TierSafe            SafetyTier = "safe"
	TierReviewPause     SafetyTier = "review_pause"
	TierConfirmRequired SafetyTier = "confirm_required"
	TierBlock           SafetyTier = "block"
)

// Valid reports whether t is a known SafetyTier.
func (t SafetyTier) Valid() bool {
	switch t {
	case TierSafe, TierReviewPause, TierConfirmRequired, TierBlock:
		return true
	default:
		return false
	}
}

// SafetySource identifies which layer produced a SafetyVerdict.
type SafetySource string

const (
	SourceLocalRule     SafetySource = "local_rule"
	SourceDecisionsAPI  SafetySource = "decisions_api"
	SourceTier2Verifier SafetySource = "tier2_verifier"
	SourceFailClosed    SafetySource = "fail_closed"
)

// SafetyMode values control how strictly remote safety probing gates actions.
// Deterministic local rules (passwords, Keychain/1Password, Privacy & Security,
// destructive hotkeys) and the runaway guard always run in every mode.
const (
	SafetyModeStandard = "standard"
	SafetyModeStrict   = "strict"
	SafetyModeMinimal  = "minimal"
)

// VoiceActivationMode controls how live voice input activates the agent.
type VoiceActivationMode string

const (
	// VoiceActivationSmart filters ambient speech automatically via DecisionsRouter.
	VoiceActivationSmart VoiceActivationMode = "smart"
	// VoiceActivationWakeWord stays quiet until the configured wake phrase is spoken,
	// then stays awake for subsequent follow-ups during the active conversation window.
	VoiceActivationWakeWord VoiceActivationMode = "wake_word"

	// DefaultWakeWord is the default wake phrase when VoiceActivationWakeWord is active.
	DefaultWakeWord = "Hey ADK"

	// MaxWakeWordRunes caps configured wake phrase length.
	MaxWakeWordRunes = 40
)

// Model backend mode values persisted in Settings.Backend.
const (
	BackendAuto     = "auto"
	BackendAIStudio = "aistudio"
	BackendVertex   = "vertex"
)

// Settings holds user-configurable ADK Computer Use preferences persisted in SQLite.
// Enabled defaults to true for standalone UI/monitoring; desktop actions only
// execute when a local host has completed explicit HMAC-SHA256 pairing.
type Settings struct {
	Enabled            bool                `json:"enabled"`
	Shortcut           string              `json:"shortcut"`
	CustomInstructions string              `json:"custom_instructions"`
	ModelSpeed         ModelSpeed          `json:"model_speed"`
	ActionSpeed        ActionSpeed         `json:"action_speed"`
	KeepFocus          KeepFocus           `json:"keep_focus"`
	PointerTolerance   PointerTolerance    `json:"pointer_tolerance"`
	SafetyProbe        bool                `json:"safety_probe"`
	DryRun             bool                `json:"dry_run"`
	SafetyMode         string              `json:"safety_mode"`
	ReviewPauseS       float64             `json:"review_pause_s"`
	Voice              string              `json:"voice"`
	VoiceOutput        bool                `json:"voice_output"`
	PushToTalk         bool                `json:"push_to_talk"`
	VoiceActivation    VoiceActivationMode `json:"voice_activation"`
	WakeWord           string              `json:"wake_word"`
	BackgroundAX       bool                `json:"background_ax"`
	ProactiveWatchAct  bool                `json:"proactive_watch_act"`
	DemoObserve        bool                `json:"demo_observe"`
	StartersDismissed  bool                `json:"starters_dismissed"`
	OverlayFadeS       float64             `json:"overlay_fade_s"`
	TextFg             string              `json:"text_fg"`
	TextBg             string              `json:"text_bg"`
	Backend            string              `json:"backend"`
	LiveModel          string              `json:"live_model"`
	PlannerModel       string              `json:"planner_model"`
	DecisionsModel     string              `json:"decisions_model"`
	Project            string              `json:"project"`
	Location           string              `json:"location"`
}

// BackendInfo describes the resolved, secret-free model backend shown in Settings.
type BackendInfo struct {
	Backend         string `json:"backend"`
	Configured      bool   `json:"configured"`
	Mode            string `json:"mode,omitempty"`
	Project         string `json:"project,omitempty"`
	EnvProject      string `json:"env_project,omitempty"`
	LiveLocation    string `json:"live_location,omitempty"`
	PlannerLocation string `json:"planner_location,omitempty"`
	HasAPIKey       bool   `json:"has_api_key,omitempty"`
	APIKeySource    string `json:"api_key_source,omitempty"`
	HasADC          bool   `json:"has_adc,omitempty"`
}

// DefaultSettings returns safe standalone defaults.
func DefaultSettings() Settings {
	return Settings{
		Enabled:           true,
		Shortcut:          "Ctrl+Space",
		ModelSpeed:        ModelSpeedDefault,
		ActionSpeed:       ActionSpeedFast,
		KeepFocus:         KeepFocusAutomatic,
		PointerTolerance:  PointerToleranceStandard,
		SafetyProbe:       false,
		DryRun:            false,
		SafetyMode:        SafetyModeStandard,
		ReviewPauseS:      3.0,
		Voice:             "Aoede",
		VoiceOutput:       false,
		VoiceActivation:   VoiceActivationSmart,
		WakeWord:          DefaultWakeWord,
		ProactiveWatchAct: false,
		DemoObserve:       false,
		OverlayFadeS:      30.0,
		TextFg:            "#ffffff",
		TextBg:            "rgba(15, 23, 42, 0.88)",
		Backend:           BackendAuto,
	}
}

func normalizeWakeWord(raw string) string {
	var b strings.Builder
	b.Grow(len(raw))
	for _, r := range raw {
		if unicode.IsControl(r) || r == '\u2028' || r == '\u2029' {
			continue
		}
		b.WriteRune(r)
	}
	cleaned := strings.TrimSpace(b.String())
	if runes := []rune(cleaned); len(runes) > MaxWakeWordRunes {
		cleaned = strings.TrimSpace(string(runes[:MaxWakeWordRunes]))
	}
	if cleaned == "" {
		return DefaultWakeWord
	}
	return cleaned
}

// Validate checks settings enum values and numeric bounds, normalizing
// voice_activation and wake_word defaults in place.
func (s *Settings) Validate() error {
	if s == nil {
		return errors.New("settings must not be nil")
	}
	switch VoiceActivationMode(strings.ToLower(strings.TrimSpace(string(s.VoiceActivation)))) {
	case VoiceActivationWakeWord:
		s.VoiceActivation = VoiceActivationWakeWord
	default:
		s.VoiceActivation = VoiceActivationSmart
	}
	s.WakeWord = normalizeWakeWord(s.WakeWord)

	switch strings.ToLower(strings.TrimSpace(s.Backend)) {
	case "", BackendAuto:
		s.Backend = BackendAuto
	case BackendAIStudio:
		s.Backend = BackendAIStudio
	case BackendVertex:
		s.Backend = BackendVertex
	default:
		return fmt.Errorf("invalid backend %q", s.Backend)
	}

	switch s.ModelSpeed {
	case ModelSpeedDefault, ModelSpeedFastest:
	default:
		return fmt.Errorf("invalid model_speed %q", s.ModelSpeed)
	}
	switch s.ActionSpeed {
	case ActionSpeedDeliberate, ActionSpeedBalanced, ActionSpeedFast:
	default:
		return fmt.Errorf("invalid action_speed %q", s.ActionSpeed)
	}
	switch s.KeepFocus {
	case KeepFocusAutomatic, KeepFocusAlways, KeepFocusNever:
	default:
		return fmt.Errorf("invalid keep_focus %q", s.KeepFocus)
	}
	switch s.PointerTolerance {
	case PointerToleranceSensitive, PointerToleranceStandard, PointerToleranceController:
	default:
		return fmt.Errorf("invalid pointer_tolerance %q", s.PointerTolerance)
	}
	switch s.SafetyMode {
	case SafetyModeStandard, SafetyModeStrict, SafetyModeMinimal:
	default:
		return fmt.Errorf("invalid safety_mode %q", s.SafetyMode)
	}
	if math.IsNaN(s.ReviewPauseS) || math.IsInf(s.ReviewPauseS, 0) || s.ReviewPauseS < 0 || s.ReviewPauseS > 30 {
		return fmt.Errorf("review_pause_s must be in [0, 30], got %v", s.ReviewPauseS)
	}
	if math.IsNaN(s.OverlayFadeS) || math.IsInf(s.OverlayFadeS, 0) || s.OverlayFadeS < 0 || s.OverlayFadeS > 120 {
		return fmt.Errorf("overlay_fade_s must be in [0, 120], got %v", s.OverlayFadeS)
	}
	if s.TextFg != "" && SanitizeCSSColor(s.TextFg, false) == "" {
		return fmt.Errorf("invalid text_fg %q", s.TextFg)
	}
	if s.TextBg != "" && SanitizeCSSColor(s.TextBg, true) == "" {
		return fmt.Errorf("invalid text_bg %q", s.TextBg)
	}
	return nil
}

// --- Typed JSON CardBlocks (zero raw HTML) ---

// CardBlockKind identifies the concrete block type inside an OverlayCard.
type CardBlockKind string

const (
	BlockKindText       CardBlockKind = "text"
	BlockKindKV         CardBlockKind = "kv"
	BlockKindList       CardBlockKind = "list"
	BlockKindTable      CardBlockKind = "table"
	BlockKindScoreboard CardBlockKind = "scoreboard"
	BlockKindProgress   CardBlockKind = "progress"
	BlockKindSteps      CardBlockKind = "steps"
	BlockKindDiagramSVG CardBlockKind = "diagram_svg"
)

// TextBlock renders styled plain text.
type TextBlock struct {
	Kind     CardBlockKind `json:"kind"`
	Text     string        `json:"text"`
	Emphasis string        `json:"emphasis,omitempty"` // normal|muted|strong|accent
}

// KvItem is one key/value row in a KvBlock.
type KvItem struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

// KvBlock renders structured key/value pairs.
type KvBlock struct {
	Kind  CardBlockKind `json:"kind"`
	Items []KvItem      `json:"items"`
}

// ListBlock renders an ordered or unordered list of plain-text items.
type ListBlock struct {
	Kind    CardBlockKind `json:"kind"`
	Items   []string      `json:"items"`
	Ordered bool          `json:"ordered,omitempty"`
}

// TableBlock renders a plain-text data table.
type TableBlock struct {
	Kind    CardBlockKind `json:"kind"`
	Headers []string      `json:"headers"`
	Rows    [][]string    `json:"rows"`
}

// ScoreboardBlock renders a game or multi-party scoreboard.
type ScoreboardBlock struct {
	Kind    CardBlockKind  `json:"kind"`
	Players []string       `json:"players"`
	Scores  map[string]int `json:"scores"`
	Round   int            `json:"round"`
	Status  string         `json:"status,omitempty"`
}

// ProgressBlock renders a progress indicator.
type ProgressBlock struct {
	Kind  CardBlockKind `json:"kind"`
	Label string        `json:"label,omitempty"`
	Value float64       `json:"value"`
	Max   float64       `json:"max"`
}

// StepItem is a single step in a StepsBlock.
type StepItem struct {
	Label  string `json:"label"`
	Status string `json:"status,omitempty"` // pending|active|done|error
	Detail string `json:"detail,omitempty"`
}

// StepsBlock renders a checklist/workflow progress block.
type StepsBlock struct {
	Kind  CardBlockKind `json:"kind"`
	Steps []StepItem    `json:"steps"`
}

// DiagramSvgBlock holds sanitized SVG markup rendered only as an img data URI.
type DiagramSvgBlock struct {
	Kind   CardBlockKind `json:"kind"`
	SVG    string        `json:"svg"`
	Alt    string        `json:"alt,omitempty"`
	Width  *int          `json:"width,omitempty"`
	Height *int          `json:"height,omitempty"`
}

// CardBlock is a strictly discriminated union of typed overlay blocks.
// Raw HTML blocks are rejected during JSON unmarshaling.
type CardBlock struct {
	Kind       CardBlockKind
	Text       *TextBlock
	KV         *KvBlock
	List       *ListBlock
	Table      *TableBlock
	Scoreboard *ScoreboardBlock
	Progress   *ProgressBlock
	Steps      *StepsBlock
	DiagramSVG *DiagramSvgBlock
}

// NewTextBlock constructs a TextBlock CardBlock.
func NewTextBlock(text, emphasis string) CardBlock {
	if emphasis == "" {
		emphasis = "normal"
	}
	return CardBlock{
		Kind: BlockKindText,
		Text: &TextBlock{Kind: BlockKindText, Text: text, Emphasis: emphasis},
	}
}

// NewKvBlock constructs a KvBlock CardBlock.
func NewKvBlock(items []KvItem) CardBlock {
	if items == nil {
		items = []KvItem{}
	}
	return CardBlock{
		Kind: BlockKindKV,
		KV:   &KvBlock{Kind: BlockKindKV, Items: items},
	}
}

// NewListBlock constructs a ListBlock CardBlock.
func NewListBlock(items []string, ordered bool) CardBlock {
	if items == nil {
		items = []string{}
	}
	return CardBlock{
		Kind: BlockKindList,
		List: &ListBlock{Kind: BlockKindList, Items: items, Ordered: ordered},
	}
}

// NewTableBlock constructs a TableBlock CardBlock.
func NewTableBlock(headers []string, rows [][]string) CardBlock {
	if headers == nil {
		headers = []string{}
	}
	if rows == nil {
		rows = [][]string{}
	}
	return CardBlock{
		Kind:  BlockKindTable,
		Table: &TableBlock{Kind: BlockKindTable, Headers: headers, Rows: rows},
	}
}

// NewScoreboardBlock constructs a ScoreboardBlock CardBlock.
func NewScoreboardBlock(players []string, scores map[string]int, round int, status string) CardBlock {
	if players == nil {
		players = []string{}
	}
	if scores == nil {
		scores = map[string]int{}
	}
	return CardBlock{
		Kind: BlockKindScoreboard,
		Scoreboard: &ScoreboardBlock{
			Kind:    BlockKindScoreboard,
			Players: players,
			Scores:  scores,
			Round:   round,
			Status:  status,
		},
	}
}

// NewProgressBlock constructs a ProgressBlock CardBlock.
func NewProgressBlock(label string, value, maxVal float64) CardBlock {
	if maxVal <= 0 {
		maxVal = 100
	}
	return CardBlock{
		Kind:     BlockKindProgress,
		Progress: &ProgressBlock{Kind: BlockKindProgress, Label: label, Value: value, Max: maxVal},
	}
}

// NewStepsBlock constructs a StepsBlock CardBlock.
func NewStepsBlock(steps []StepItem) CardBlock {
	if steps == nil {
		steps = []StepItem{}
	}
	return CardBlock{
		Kind:  BlockKindSteps,
		Steps: &StepsBlock{Kind: BlockKindSteps, Steps: steps},
	}
}

// NewDiagramSvgBlock constructs a DiagramSvgBlock CardBlock.
func NewDiagramSvgBlock(svg, alt string, width, height *int) CardBlock {
	return CardBlock{
		Kind: BlockKindDiagramSVG,
		DiagramSVG: &DiagramSvgBlock{
			Kind:   BlockKindDiagramSVG,
			SVG:    svg,
			Alt:    alt,
			Width:  width,
			Height: height,
		},
	}
}

// MarshalJSON encodes the active variant of CardBlock.
func (b CardBlock) MarshalJSON() ([]byte, error) {
	switch b.Kind {
	case BlockKindText:
		if b.Text == nil {
			return nil, errors.New("text card block has nil payload")
		}
		v := *b.Text
		v.Kind = BlockKindText
		if v.Emphasis == "" {
			v.Emphasis = "normal"
		}
		return json.Marshal(v)
	case BlockKindKV:
		if b.KV == nil {
			return nil, errors.New("kv card block has nil payload")
		}
		v := *b.KV
		v.Kind = BlockKindKV
		if v.Items == nil {
			v.Items = []KvItem{}
		}
		return json.Marshal(v)
	case BlockKindList:
		if b.List == nil {
			return nil, errors.New("list card block has nil payload")
		}
		v := *b.List
		v.Kind = BlockKindList
		if v.Items == nil {
			v.Items = []string{}
		}
		return json.Marshal(v)
	case BlockKindTable:
		if b.Table == nil {
			return nil, errors.New("table card block has nil payload")
		}
		v := *b.Table
		v.Kind = BlockKindTable
		if v.Headers == nil {
			v.Headers = []string{}
		}
		if v.Rows == nil {
			v.Rows = [][]string{}
		}
		return json.Marshal(v)
	case BlockKindScoreboard:
		if b.Scoreboard == nil {
			return nil, errors.New("scoreboard card block has nil payload")
		}
		v := *b.Scoreboard
		v.Kind = BlockKindScoreboard
		if v.Players == nil {
			v.Players = []string{}
		}
		if v.Scores == nil {
			v.Scores = map[string]int{}
		}
		return json.Marshal(v)
	case BlockKindProgress:
		if b.Progress == nil {
			return nil, errors.New("progress card block has nil payload")
		}
		v := *b.Progress
		v.Kind = BlockKindProgress
		return json.Marshal(v)
	case BlockKindSteps:
		if b.Steps == nil {
			return nil, errors.New("steps card block has nil payload")
		}
		v := *b.Steps
		v.Kind = BlockKindSteps
		if v.Steps == nil {
			v.Steps = []StepItem{}
		}
		return json.Marshal(v)
	case BlockKindDiagramSVG:
		if b.DiagramSVG == nil {
			return nil, errors.New("diagram_svg card block has nil payload")
		}
		v := *b.DiagramSVG
		v.Kind = BlockKindDiagramSVG
		return json.Marshal(v)
	default:
		return nil, fmt.Errorf("unsupported card block kind %q", b.Kind)
	}
}

func decodeStrict(data []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	return nil
}

// UnmarshalJSON strictly decodes a known typed CardBlock and rejects unknown
// kinds or extra fields (including raw HTML fields).
func (b *CardBlock) UnmarshalJSON(data []byte) error {
	var header struct {
		Kind CardBlockKind `json:"kind"`
	}
	if err := json.Unmarshal(data, &header); err != nil {
		return err
	}
	*b = CardBlock{Kind: header.Kind}
	switch header.Kind {
	case BlockKindText:
		var v TextBlock
		if err := decodeStrict(data, &v); err != nil {
			return err
		}
		if v.Emphasis == "" {
			v.Emphasis = "normal"
		}
		switch v.Emphasis {
		case "normal", "muted", "strong", "accent":
		default:
			return fmt.Errorf("invalid text emphasis %q", v.Emphasis)
		}
		b.Text = &v
	case BlockKindKV:
		var v KvBlock
		if err := decodeStrict(data, &v); err != nil {
			return err
		}
		if v.Items == nil {
			v.Items = []KvItem{}
		}
		b.KV = &v
	case BlockKindList:
		var v ListBlock
		if err := decodeStrict(data, &v); err != nil {
			return err
		}
		if v.Items == nil {
			v.Items = []string{}
		}
		b.List = &v
	case BlockKindTable:
		var v TableBlock
		if err := decodeStrict(data, &v); err != nil {
			return err
		}
		if v.Headers == nil {
			v.Headers = []string{}
		}
		if v.Rows == nil {
			v.Rows = [][]string{}
		}
		b.Table = &v
	case BlockKindScoreboard:
		var v ScoreboardBlock
		if err := decodeStrict(data, &v); err != nil {
			return err
		}
		if v.Round < 0 {
			return fmt.Errorf("scoreboard round must be >= 0, got %d", v.Round)
		}
		if v.Players == nil {
			v.Players = []string{}
		}
		if v.Scores == nil {
			v.Scores = map[string]int{}
		}
		b.Scoreboard = &v
	case BlockKindProgress:
		v := ProgressBlock{Max: 100}
		if err := decodeStrict(data, &v); err != nil {
			return err
		}
		if v.Value < 0 || v.Max <= 0 {
			return fmt.Errorf("invalid progress bounds value=%v max=%v", v.Value, v.Max)
		}
		b.Progress = &v
	case BlockKindSteps:
		var v StepsBlock
		if err := decodeStrict(data, &v); err != nil {
			return err
		}
		for i := range v.Steps {
			if v.Steps[i].Status == "" {
				v.Steps[i].Status = "pending"
			}
			switch v.Steps[i].Status {
			case "pending", "active", "done", "error":
			default:
				return fmt.Errorf("invalid step status %q", v.Steps[i].Status)
			}
		}
		if v.Steps == nil {
			v.Steps = []StepItem{}
		}
		b.Steps = &v
	case BlockKindDiagramSVG:
		var v DiagramSvgBlock
		if err := decodeStrict(data, &v); err != nil {
			return err
		}
		if v.Width != nil && *v.Width <= 0 {
			return fmt.Errorf("diagram_svg width must be > 0, got %d", *v.Width)
		}
		if v.Height != nil && *v.Height <= 0 {
			return fmt.Errorf("diagram_svg height must be > 0, got %d", *v.Height)
		}
		b.DiagramSVG = &v
	default:
		return fmt.Errorf("unsupported card block kind %q", header.Kind)
	}
	return nil
}

// --- Overlay models ---

// OverlayCard is a floating typed JSON card strictly clamped to <=420x420.
type OverlayCard struct {
	ID          string      `json:"id"`
	Title       string      `json:"title"`
	Subtitle    string      `json:"subtitle"`
	X           int         `json:"x"`
	Y           int         `json:"y"`
	W           int         `json:"w"`
	H           int         `json:"h"`
	Blocks      []CardBlock `json:"blocks"`
	BgColor     string      `json:"bg_color"`
	FgColor     string      `json:"fg_color"`
	AccentColor string      `json:"accent_color"`
	Pinned      bool        `json:"pinned"`
	TTLS        float64     `json:"ttl_s,omitempty"`
	UpdatedAt   float64     `json:"updated_at"`
}

// Clamp enforces coordinate bounds (0..1000), size caps (40..420), and defaults.
func (c *OverlayCard) Clamp() {
	if c.X < 0 {
		c.X = 0
	} else if c.X > CoordMax {
		c.X = CoordMax
	}
	if c.Y < 0 {
		c.Y = 0
	} else if c.Y > CoordMax {
		c.Y = CoordMax
	}
	if c.W == 0 {
		c.W = 320
	}
	if c.W < MinCardSize {
		c.W = MinCardSize
	} else if c.W > MaxCardWidth {
		c.W = MaxCardWidth
	}
	if c.H == 0 {
		c.H = 240
	}
	if c.H < MinCardSize {
		c.H = MinCardSize
	} else if c.H > MaxCardHeight {
		c.H = MaxCardHeight
	}
	c.BgColor = SanitizeCSSColor(c.BgColor, true)
	if c.BgColor == "" {
		c.BgColor = "rgba(15, 23, 42, 0.92)"
	}
	c.FgColor = SanitizeCSSColor(c.FgColor, false)
	if c.FgColor == "" {
		c.FgColor = "#f8fafc"
	}
	c.AccentColor = SanitizeCSSColor(c.AccentColor, false)
	if c.AccentColor == "" {
		c.AccentColor = "#38bdf8"
	}
	if c.Blocks == nil {
		c.Blocks = []CardBlock{}
	}
	if math.IsNaN(c.TTLS) || math.IsInf(c.TTLS, 0) || c.TTLS < 0 {
		c.TTLS = 0
	}
	if math.IsNaN(c.UpdatedAt) || math.IsInf(c.UpdatedAt, 0) || c.UpdatedAt < 0 {
		c.UpdatedAt = 0
	}
}

// CardPatch applies a partial in-place update to an OverlayCard.
type CardPatch struct {
	Title       *string      `json:"title,omitempty"`
	Subtitle    *string      `json:"subtitle,omitempty"`
	X           *int         `json:"x,omitempty"`
	Y           *int         `json:"y,omitempty"`
	W           *int         `json:"w,omitempty"`
	H           *int         `json:"h,omitempty"`
	Blocks      *[]CardBlock `json:"blocks,omitempty"`
	BgColor     *string      `json:"bg_color,omitempty"`
	FgColor     *string      `json:"fg_color,omitempty"`
	AccentColor *string      `json:"accent_color,omitempty"`
	Pinned      *bool        `json:"pinned,omitempty"`
	TTLS        *float64     `json:"ttl_s,omitempty"`
}

// Annotation is a transient or persistent screen annotation in 0..1000 coords.
type Annotation struct {
	ID         string         `json:"id"`
	Kind       AnnotationKind `json:"kind"`
	X          int            `json:"x"`
	Y          int            `json:"y"`
	W          int            `json:"w"`
	H          int            `json:"h"`
	X2         *int           `json:"x2,omitempty"`
	Y2         *int           `json:"y2,omitempty"`
	Points     [][2]int       `json:"points"`
	SVG        string         `json:"svg,omitempty"`
	Sticker    string         `json:"sticker,omitempty"`
	Shape      string         `json:"shape,omitempty"`
	Variant    string         `json:"variant,omitempty"`
	Title      string         `json:"title,omitempty"`
	Text       string         `json:"text,omitempty"`
	Fill       string         `json:"fill,omitempty"`
	Rotation   float64        `json:"rotation,omitempty"`
	FontSize   string         `json:"font_size,omitempty"`
	Label      string         `json:"label"`
	Color      string         `json:"color"`
	BgColor    string         `json:"bg_color"`
	StepNumber int            `json:"step_number,omitempty"`
	Checked    bool           `json:"checked,omitempty"`
	TTLS       float64        `json:"ttl_s"`
	CreatedAt  float64        `json:"created_at"`
}

var (
	reCSSHexColor   = regexp.MustCompile(`^#(?:[0-9a-fA-F]{3}|[0-9a-fA-F]{4}|[0-9a-fA-F]{6}|[0-9a-fA-F]{8})$`)
	reCSSFuncColor  = regexp.MustCompile(`^(?:rgb|rgba|hsl|hsla)\(\s*[0-9.+%\s,/]+\)$`)
	reCSSNamedColor = regexp.MustCompile(`^[a-zA-Z]{3,20}$`)
)

// SanitizeCSSColor validates a CSS color token to prevent style-declaration injection.
// Returns "" for rejected inputs.
func SanitizeCSSColor(raw string, allowNone bool) string {
	s := strings.TrimSpace(raw)
	if s == "" || len(s) > 64 {
		return ""
	}
	lower := strings.ToLower(s)
	if allowNone && (lower == "none" || lower == "transparent") {
		return lower
	}
	if reCSSHexColor.MatchString(s) {
		return s
	}
	if reCSSFuncColor.MatchString(lower) {
		return s
	}
	if reCSSNamedColor.MatchString(s) && lower != "none" {
		return lower
	}
	return ""
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	n := 0
	for i := range s {
		if n == maxRunes {
			return s[:i]
		}
		n++
	}
	return s
}

// Clamp normalizes annotation coordinates into 0..1000 and sets defaults.
func (a *Annotation) Clamp() {
	a.X = clampCoord(a.X)
	a.Y = clampCoord(a.Y)
	a.W = clampCoord(a.W)
	a.H = clampCoord(a.H)
	if a.X2 != nil {
		v := clampCoord(*a.X2)
		a.X2 = &v
	}
	if a.Y2 != nil {
		v := clampCoord(*a.Y2)
		a.Y2 = &v
	}
	if a.Points == nil {
		a.Points = [][2]int{}
	}
	for i := range a.Points {
		a.Points[i][0] = clampCoord(a.Points[i][0])
		a.Points[i][1] = clampCoord(a.Points[i][1])
	}
	if math.IsNaN(a.Rotation) || math.IsInf(a.Rotation, 0) {
		a.Rotation = 0
	} else if a.Rotation < -180 {
		a.Rotation = -180
	} else if a.Rotation > 180 {
		a.Rotation = 180
	}
	switch strings.ToLower(strings.TrimSpace(a.FontSize)) {
	case "sm", "md", "lg", "xl":
		a.FontSize = strings.ToLower(strings.TrimSpace(a.FontSize))
	default:
		a.FontSize = ""
	}
	a.Color = SanitizeCSSColor(a.Color, false)
	if a.Color == "" {
		a.Color = "#38bdf8"
	}
	a.BgColor = SanitizeCSSColor(a.BgColor, true)
	a.Fill = SanitizeCSSColor(a.Fill, true)
	a.Title = truncateRunes(a.Title, 240)
	a.Text = truncateRunes(a.Text, 2000)
	a.Label = truncateRunes(a.Label, 400)
	if math.IsNaN(a.TTLS) || math.IsInf(a.TTLS, 0) || a.TTLS < 0 {
		a.TTLS = 0
	}
	if math.IsNaN(a.CreatedAt) || math.IsInf(a.CreatedAt, 0) || a.CreatedAt < 0 {
		a.CreatedAt = 0
	}
}

func clampCoord(v int) int {
	if v < 0 {
		return 0
	}
	if v > CoordMax {
		return CoordMax
	}
	return v
}

// OverlayTextBanner renders a floating caption banner over the screen.
type OverlayTextBanner struct {
	Text      string  `json:"text"`
	FgColor   string  `json:"fg_color"`
	BgColor   string  `json:"bg_color"`
	UpdatedAt float64 `json:"updated_at"`
	TTLS      float64 `json:"ttl_s"`
}

// GhostCursor visualizes where ADK Computer Use is pointing or about to act.
type GhostCursor struct {
	X          int     `json:"x"`
	Y          int     `json:"y"`
	Visible    bool    `json:"visible"`
	Label      string  `json:"label"`
	ActionKind string  `json:"action_kind,omitempty"`
	UpdatedAt  float64 `json:"updated_at"`
}

// OverlaySnapshot is the full overlay state pushed to HUD and host surfaces.
type OverlaySnapshot struct {
	Annotations []Annotation       `json:"annotations"`
	Cards       []OverlayCard      `json:"cards"`
	Banner      *OverlayTextBanner `json:"banner"`
	Cursor      *GhostCursor       `json:"cursor"`
	Version     int64              `json:"version"`
}

// --- Action & Safety models ---

// ActionCommand is a single host-executable input or capture action.
type ActionCommand struct {
	ID                     string         `json:"id"`
	FrameID                int64          `json:"frame_id"`
	DeadlineMs             int64          `json:"deadline_ms"`
	TTLMs                  int64          `json:"ttl_ms,omitempty"`
	Kind                   ActionKind     `json:"kind"`
	Args                   map[string]any `json:"args"`
	Speed                  ActionSpeed    `json:"speed"`
	VerifyCropPHash        string         `json:"verify_crop_phash,omitempty"`
	SkipDedupe             bool           `json:"skip_dedupe,omitempty"`
	SkipVisualVerify       bool           `json:"skip_visual_verify,omitempty"`
	SkipPostActionRetry    bool           `json:"-"`
	BatchContinue          bool           `json:"batch_continue,omitempty"`
	SkipRunawayActionCount bool           `json:"-"`
	DialogText             string         `json:"dialog_text,omitempty"`
	Layer                  string         `json:"layer,omitempty"`
}

// SafetyVerdict is the safety gate decision for an ActionCommand.
type SafetyVerdict struct {
	Tier          SafetyTier         `json:"tier"`
	Reason        string             `json:"reason"`
	Source        SafetySource       `json:"source"`
	Probabilities map[string]float64 `json:"probabilities"`
	LatencyMs     float64            `json:"latency_ms"`
	ActionID      string             `json:"action_id"`
	CountdownS    float64            `json:"countdown_s"`
	Summary       string             `json:"summary"`
	TargetCropB64 string             `json:"target_crop_b64,omitempty"`
	TargetCropX   int                `json:"target_crop_x,omitempty"`
	TargetCropY   int                `json:"target_crop_y,omitempty"`
}

// PairSession tracks a short-lived 6-digit pairing handshake.
type PairSession struct {
	PairID    string  `json:"pair_id"`
	Code      string  `json:"code"`
	HostName  string  `json:"host_name"`
	Platform  string  `json:"platform"`
	ExpiresAt float64 `json:"expires_at"`
}

// HostFrameMeta holds metadata accompanying a host screen frame.
type HostFrameMeta struct {
	Type          string    `json:"type"`
	FrameID       int64     `json:"frame_id"`
	Width         int       `json:"width"`
	Height        int       `json:"height"`
	FocusedApp    string    `json:"focused_app"`
	FocusedWindow string    `json:"focused_window"`
	AXRole        string    `json:"ax_role"`
	SecureInput   bool      `json:"secure_input"`
	PHash         string    `json:"phash"`
	TS            float64   `json:"ts"`
	DisplayTimeMs int64     `json:"display_time_ms,omitempty"`
	ChangedRect   []float64 `json:"changed_rect,omitempty"`
	CaptureRegion []float64 `json:"capture_region,omitempty"`
	DialogText    string    `json:"dialog_text,omitempty"`
	Layer         string    `json:"layer,omitempty"`
}

// NowUnix returns the current Unix timestamp in fractional seconds.
func NowUnix() float64 {
	return float64(time.Now().UnixNano()) / 1e9
}

// --- Pairing & HMAC-SHA256 helpers ---

var pairCodeMax = big.NewInt(1_000_000)

// GeneratePairCode returns a cryptographically random 6-digit numeric pairing code.
func GeneratePairCode() (string, error) {
	n, err := rand.Int(rand.Reader, pairCodeMax)
	if err != nil {
		return "", fmt.Errorf("generate pair code: %w", err)
	}
	return fmt.Sprintf("%06d", n.Int64()), nil
}

// GenerateChallenge returns a cryptographically random 32-byte hex nonce (64 hex chars).
func GenerateChallenge() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate challenge: %w", err)
	}
	return hex.EncodeToString(buf), nil
}

// SignChallenge computes the hex-encoded HMAC-SHA256 of "hostID:nonce" using secret.
func SignChallenge(hostID, secret, nonce string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(hostID))
	mac.Write([]byte{':'})
	mac.Write([]byte(nonce))
	return hex.EncodeToString(mac.Sum(nil))
}

// VerifyChallenge performs a constant-time HMAC-SHA256 verification.
func VerifyChallenge(hostID, secret, nonce, signature string) bool {
	if secret == "" || nonce == "" || signature == "" {
		return false
	}
	expected := SignChallenge(hostID, secret, nonce)
	return hmac.Equal([]byte(expected), []byte(signature))
}

// --- Binary frame helpers ---

// IsValidJPEG reports whether b begins with the JPEG SOI + marker magic (FF D8 FF).
func IsValidJPEG(b []byte) bool {
	return len(b) >= 3 && b[0] == 0xff && b[1] == 0xd8 && b[2] == 0xff
}

// ParseBinaryVideoFrame parses a 0x02 or 0x03 binary video frame.
//
// Supported layouts:
//   - [0x03][4B big-endian frameID][2B width][2B height][8B big-endian dHash][JPEG bytes]
//   - [0x02][4B big-endian frameID][2B width][2B height][JPEG bytes]
//   - [0x02][JPEG bytes] (returns frameID=0, width=0, height=0)
func ParseBinaryVideoFrame(b []byte) (frameID uint32, width, height uint16, jpeg []byte, err error) {
	frameID, width, height, _, _, jpeg, err = ParseBinaryVideoFrameWithHash(b)
	return frameID, width, height, jpeg, err
}

// ParseBinaryVideoFrameWithHash parses a 0x02 or 0x03 binary video frame,
// returning the host-computed 64-bit FrameDiffHash when the 0x03 header is used.
func ParseBinaryVideoFrameWithHash(b []byte) (
	frameID uint32,
	width, height uint16,
	diffHash uint64,
	hasDiffHash bool,
	jpeg []byte,
	err error,
) {
	if len(b) < 4 {
		return 0, 0, 0, 0, false, nil, errors.New("binary video frame too short")
	}

	switch b[0] {
	case FrameVideoJPEG:
		if IsValidJPEG(b[1:]) {
			jpeg = b[1:]
		} else if len(b) >= videoHeaderLen+3 && IsValidJPEG(b[videoHeaderLen:]) {
			frameID = binary.BigEndian.Uint32(b[1:5])
			width = binary.BigEndian.Uint16(b[5:7])
			height = binary.BigEndian.Uint16(b[7:9])
			jpeg = b[videoHeaderLen:]
		} else {
			return 0, 0, 0, 0, false, nil, errors.New("binary video frame does not contain valid JPEG payload")
		}
	case FrameVideoJPEGWithHash:
		if len(b) < videoHeaderWithHashLen+3 || !IsValidJPEG(b[videoHeaderWithHashLen:]) {
			return 0, 0, 0, 0, false, nil, errors.New("binary video frame does not contain valid JPEG payload")
		}
		frameID = binary.BigEndian.Uint32(b[1:5])
		width = binary.BigEndian.Uint16(b[5:7])
		height = binary.BigEndian.Uint16(b[7:9])
		diffHash = binary.BigEndian.Uint64(b[9:17])
		hasDiffHash = true
		jpeg = b[videoHeaderWithHashLen:]
	default:
		return 0, 0, 0, 0, false, nil, fmt.Errorf("unexpected video frame prefix 0x%02x", b[0])
	}

	if len(jpeg) > MaxJPEGFrameBytes {
		return 0, 0, 0, 0, false, nil, fmt.Errorf("JPEG payload %d exceeds %d byte cap", len(jpeg), MaxJPEGFrameBytes)
	}
	return frameID, width, height, diffHash, hasDiffHash, jpeg, nil
}

// EncodeBinaryVideoFrame packs a JPEG frame with the 9-byte binary video header.
func EncodeBinaryVideoFrame(frameID uint32, width, height uint16, jpeg []byte) ([]byte, error) {
	if !IsValidJPEG(jpeg) {
		return nil, errors.New("invalid JPEG payload")
	}
	if len(jpeg) > MaxJPEGFrameBytes {
		return nil, fmt.Errorf("JPEG payload %d exceeds %d byte cap", len(jpeg), MaxJPEGFrameBytes)
	}
	out := make([]byte, videoHeaderLen+len(jpeg))
	out[0] = FrameVideoJPEG
	binary.BigEndian.PutUint32(out[1:5], frameID)
	binary.BigEndian.PutUint16(out[5:7], width)
	binary.BigEndian.PutUint16(out[7:9], height)
	copy(out[videoHeaderLen:], jpeg)
	return out, nil
}

// EncodeBinaryVideoFrameWithHash packs a JPEG frame with the 17-byte binary
// video header carrying the host's precomputed 64-bit FrameDiffHash.
func EncodeBinaryVideoFrameWithHash(frameID uint32, width, height uint16, diffHash uint64, jpeg []byte) ([]byte, error) {
	if !IsValidJPEG(jpeg) {
		return nil, errors.New("invalid JPEG payload")
	}
	if len(jpeg) > MaxJPEGFrameBytes {
		return nil, fmt.Errorf("JPEG payload %d exceeds %d byte cap", len(jpeg), MaxJPEGFrameBytes)
	}
	out := make([]byte, videoHeaderWithHashLen+len(jpeg))
	out[0] = FrameVideoJPEGWithHash
	binary.BigEndian.PutUint32(out[1:5], frameID)
	binary.BigEndian.PutUint16(out[5:7], width)
	binary.BigEndian.PutUint16(out[7:9], height)
	binary.BigEndian.PutUint64(out[9:17], diffHash)
	copy(out[videoHeaderWithHashLen:], jpeg)
	return out, nil
}
