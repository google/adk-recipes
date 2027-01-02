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

// Package jscanvas implements an OS-agnostic Executable JS Fast Canvas:
// every lane of the engine writes or uncomments executable JavaScript blocks
// onto one persistent blackboard that compiles directly into safety-gated
// macOS, Linux, and Chrome desktop actions via actions.Executor.
package jscanvas

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/google/adk-recipes/core/go/computer-use/internal/actions"
	"github.com/google/adk-recipes/core/go/computer-use/internal/desktop"
	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/core/go/computer-use/internal/recorder"
)

const (
	defaultMaxActionsPerBlock = 64
	defaultMaxClassifyCalls   = 4
	defaultBlockTimeout       = 25 * time.Second
	maxBlockTimeout           = 90 * time.Second
	maxResultJSONBytes        = 4096
	hostToolResultJSONBytes   = 32768 // host-tool blocks return shell/DOM output to the planner
	resultHeadTailBytes       = 2000
	maxStoreValueBytes        = 256 * 1024
	maxStoreTotalBytes        = 1024 * 1024
	maxCanvasBlocks           = 48
	frameRefreshTimeout       = 150 * time.Millisecond
)

// Producer identifies which part of the engine authored a canvas JS block.
type Producer string

const (
	ProducerFastpath    Producer = "fastpath"
	ProducerVoiceReflex Producer = "voice_reflex"
	ProducerLiveActor   Producer = "live_actor"
	ProducerPlanner     Producer = "planner"
	ProducerAdvisor     Producer = "advisor"
	ProducerUserAppend  Producer = "user_append"
	ProducerStream      Producer = "stream"
)

// BlockStatus tracks the lifecycle of one JS block on the Fast Canvas.
type BlockStatus string

const (
	StatusQueued       BlockStatus = "queued"
	StatusRunning      BlockStatus = "running"
	StatusDone         BlockStatus = "done"
	StatusBlocked      BlockStatus = "blocked"
	StatusAwaitingUser BlockStatus = "awaiting_user"
	StatusDryRun       BlockStatus = "dry_run"
	StatusFailed       BlockStatus = "failed"
	StatusTimeout      BlockStatus = "timeout"
	StatusCancelled    BlockStatus = "cancelled"
)

var errCanvasDirectiveInterrupt = errors.New("canvas interrupted by directive")

// CommitWaiter decouples speculative execution from internal/live.TurnCommitGate.
type CommitWaiter interface {
	Wait(ctx context.Context) error
	Approved() bool
	Rejected() bool
}

// FrameSnapshot carries the latest screen frame metadata for JS sensing.
type FrameSnapshot struct {
	FrameID   int64
	Hash      uint64
	Width     int
	Height    int
	Timestamp time.Time
}

// ScreenState is the compact OS state returned by state() and attached to results.
type ScreenState struct {
	App         string `json:"app"`
	Window      string `json:"window"`
	AXRole      string `json:"ax_role,omitempty"`
	TargetLabel string `json:"target_label,omitempty"`
	DialogText  string `json:"dialog_text,omitempty"`
	Layer       string `json:"layer,omitempty"`
	SecureInput bool   `json:"secure_input,omitempty"`
	Platform    string `json:"platform,omitempty"`
	ModKey      string `json:"mod_key,omitempty"`
	FrameID     int64  `json:"frame_id"`
	Hash        string `json:"hash,omitempty"`
	Width       int    `json:"width,omitempty"`
	Height      int    `json:"height,omitempty"`
}

// ControlView is the JSON view of one live AX control exposed to JS scripts.
type ControlView struct {
	ID    int    `json:"id"`
	Ref   string `json:"ref"`
	Label string `json:"label"`
	Role  string `json:"role"`
	X     int    `json:"x"`
	Y     int    `json:"y"`
	W     int    `json:"w"`
	H     int    `json:"h"`
	Layer string `json:"layer,omitempty"`
}

// ClassifyQuestion defines one structured classification prompt passed to classify().
type ClassifyQuestion struct {
	Type         string   `json:"type"` // "noul" | "choice"
	Instructions string   `json:"instructions"`
	Options      []string `json:"options,omitempty"`
}

// ClassifyRequest bundles questions and screenshot options for Config.Classify.
type ClassifyRequest struct {
	Questions         map[string]ClassifyQuestion
	IncludeScreenshot bool
	Resolution        string  // "low" | "medium"
	ROI               *[4]int // Optional [x1, y1, x2, y2] in 0..1000 coords for native-res crop.
}

// ClassifyAnswer is one structured answer returned by Config.Classify.
type ClassifyAnswer struct {
	Choice     string  `json:"choice"`
	Confidence float64 `json:"confidence"`
	YesProb    float64 `json:"yes_prob,omitempty"`
}

// ActionTrace records one executed (or replayed/failed) mutating action call.
type ActionTrace struct {
	Seq       int     `json:"seq"`
	Op        string  `json:"op"`
	Target    string  `json:"target,omitempty"`
	OK        bool    `json:"ok"`
	Status    string  `json:"status"`
	ElapsedMs float64 `json:"elapsed_ms"`
	Error     string  `json:"error,omitempty"`
}

// StepTrace records one checkpoint emitted by JS step(name, fn).
type StepTrace struct {
	Name      string  `json:"name"`
	OK        bool    `json:"ok"`
	ElapsedMs float64 `json:"elapsed_ms"`
	Result    any     `json:"result,omitempty"`
	Error     string  `json:"error,omitempty"`
}

// BlockSpec describes a JS block submitted to the Fast Canvas.
type BlockSpec struct {
	ID                    string
	Producer              Producer
	Title                 string
	Code                  string
	Timeout               time.Duration
	MaxActions            int
	PersistBindings       bool
	DryRun                bool
	CommitGate            CommitWaiter
	PointOnly             bool
	Goal                  string
	EpisodeID             string
	NonExecutable         bool
	HostTools             *HostTools
	CmdOverrides          *ActionCmdOverrides
	ExpectedUserEditEpoch *uint64
	Context               context.Context
	Seen                  []SeenControl                                 // the numbered controls its author was shown; nil means the list at the start of the block
	StopFor               func(ctx context.Context, done []string) bool // asked before an action; done is what the block did so far
	SeenScreen            *ScreenMark                                   // the screen its author was shown: a first waitForChange returns at once when it is already gone
}

// BlockResult is the immutable outcome of one executed JS block.
type BlockResult struct {
	ID                     string        `json:"id"`
	Producer               Producer      `json:"producer"`
	Title                  string        `json:"title,omitempty"`
	Code                   string        `json:"code"`
	Revision               int           `json:"revision"`
	Status                 BlockStatus   `json:"status"`
	OK                     bool          `json:"ok"`
	Done                   bool          `json:"done,omitempty"`
	InterruptedByDirective bool          `json:"interrupted_by_directive,omitempty"`
	Summary                string        `json:"summary,omitempty"`
	Blocked                bool          `json:"blocked,omitempty"`
	Result                 any           `json:"result,omitempty"`
	Error                  string        `json:"error,omitempty"`
	ErrorKind              string        `json:"error_kind,omitempty"` // "" | "script" | "timeout" | "safety" | "cancelled" | "sandbox"
	AwaitingActionID       string        `json:"awaiting_action_id,omitempty"`
	ActionsExecuted        int           `json:"actions_executed"`
	ActionTraces           []ActionTrace `json:"action_traces,omitempty"`
	RefShifts              []RefShift    `json:"-"`
	PendingCommentLines    int           `json:"pending_comment_lines,omitempty"`
	Steps                  []StepTrace   `json:"steps,omitempty"`
	Logs                   []string      `json:"logs,omitempty"`
	Spoken                 []string      `json:"spoken,omitempty"`
	AskUser                bool          `json:"ask_user,omitempty"`
	AskQuestion            string        `json:"ask_question,omitempty"`
	Infeasible             bool          `json:"infeasible,omitempty"`
	InfeasibleReason       string        `json:"infeasible_reason,omitempty"`
	ElapsedMs              float64       `json:"elapsed_ms"`
	VMOverheadMs           float64       `json:"vm_overhead_ms"`
	FinalState             ScreenState   `json:"final_state"`

	LastPointerX            int      `json:"last_pointer_x,omitempty"`
	LastPointerY            int      `json:"last_pointer_y,omitempty"`
	HasPointer              bool     `json:"has_pointer,omitempty"`
	Clicks                  []Click  `json:"-"` // every left click of the block, in order
	VisualChanged           bool     `json:"visual_changed,omitempty"`
	HasVisualNoChange       bool     `json:"has_visual_no_change,omitempty"`
	AXChanged               bool     `json:"ax_changed,omitempty"`
	Drags                   int      `json:"drags,omitempty"`
	TripleClicks            int      `json:"triple_clicks,omitempty"`
	HadReturn               bool     `json:"had_return,omitempty"`
	HadTypeOrPaste          bool     `json:"had_type_or_paste,omitempty"`
	HadSaveHotkey           bool     `json:"had_save_hotkey,omitempty"`
	HadOpenApp              bool     `json:"had_open_app,omitempty"`
	HadOpenURL              bool     `json:"had_open_url,omitempty"`
	TypedURL                bool     `json:"typed_url,omitempty"`
	HadSensing              bool     `json:"had_sensing,omitempty"`
	UnresolvedWaitForChange bool     `json:"unresolved_wait_for_change,omitempty"`
	ResultTruncated         bool     `json:"result_truncated,omitempty"`
	LogsTruncated           bool     `json:"logs_truncated,omitempty"`
	Annotations             []string `json:"annotations,omitempty"`
	StoreKeys               []string `json:"store_keys,omitempty"`
	UsedRunShell            bool     `json:"used_run_shell,omitempty"`
	UsedViewFile            bool     `json:"used_view_file,omitempty"`
	UsedRecallDoc           bool     `json:"used_recall_doc,omitempty"`
	UsedBrowserTools        bool     `json:"used_browser_tools,omitempty"`
	HadRichOutput           bool     `json:"had_rich_output,omitempty"`
	HadWaitSeconds          bool     `json:"had_wait_seconds,omitempty"`
	WaitOnlyBlock           bool     `json:"wait_only_block,omitempty"`
	HostToolFailed          bool     `json:"host_tool_failed,omitempty"`
	HadHostToolFailure      bool     `json:"had_host_tool_failure,omitempty"`
	// Model-only payloads keep host-tool output unscrubbed for the planner. They
	// are handed to the first WaitBlock caller and never persisted or retained.
	ModelResult      any              `json:"-"`
	ModelLogs        []string         `json:"-"`
	ModelSteps       []StepTrace      `json:"-"`
	HostToolFailure  *HostToolFailure `json:"-"`
	LastActionResult *actions.Result  `json:"-"`
	Outline          ActionOutline    `json:"-"`

	MenuOpen *MenuOpen `json:"menu_open,omitempty"` // set when the block stopped at a popup it had opened
}

const maxOutlineSteps = 12

// findWait is how long the first find() after an action waits for a control. It asks the host for a new list, which takes up to 125 ms.
const findWait = 150 * time.Millisecond

// ActionOutline is what a block did to the screen.
type ActionOutline struct {
	First    string // op of the first OS action that is not a wait
	X, Y     int
	HasPoint bool
	Clicks   int
	Others   int
	Recorded bool     // the block kept a fact with store() or a NOTE line
	Steps    []string // each action with the control's label instead of its #N ref
	Missed   []string // what find() did not find; scripts go on with a guess
	Deeds    []Deed   // what the user can be told about it
	Typed    []Typed
}

// Deed is one action with the name of what it was done to: a control or an app. Label is empty when that has no name.
type Deed struct {
	Kind  protocol.ActionKind
	Label string
}

func (o *ActionOutline) add(op, target, label string, cmd protocol.ActionCommand) {
	if cmd.Kind == protocol.ActionWait {
		return
	}
	if o.First == "" {
		o.First = op
		x, okX := intArgOK(cmd.Args, "x")
		y, okY := intArgOK(cmd.Args, "y")
		o.X, o.Y, o.HasPoint = x, y, okX && okY
	}
	if cmd.Kind == protocol.ActionClick {
		o.Clicks++
	} else {
		o.Others++
	}
	deed := Deed{cmd.Kind, label}
	switch cmd.Kind {
	case protocol.ActionOpenApp:
		deed.Label = strArg(cmd.Args, "app")
	case protocol.ActionOpenURL:
		if u, err := url.Parse(strArg(cmd.Args, "url")); err == nil {
			deed.Label = u.Hostname() // the rest may hold a key
		}
	}
	o.Deeds = append(o.Deeds, deed)
	if len(o.Steps) < maxOutlineSteps {
		if label != "" {
			target = strconv.Quote(truncateRunes(recorder.ScrubSecrets(label), 60))
		}
		o.Steps = append(o.Steps, strings.TrimSpace(op+" "+target))
	}
}

// HostToolFailure describes the most recent failed host-tool call in a block.
type HostToolFailure struct {
	Op       string
	ExitCode int
	Stderr   string
	Error    string
}

// Event is emitted via Config.OnUpdate whenever the live Fast Canvas changes.
type Event struct {
	Kind       string      `json:"kind"` // queued|preempted|patched|started|checkpoint|completed|cancelled
	BlockID    string      `json:"block_id"`
	Producer   Producer    `json:"producer"`
	Status     BlockStatus `json:"status"`
	Checkpoint *StepTrace  `json:"checkpoint,omitempty"`
	Timestamp  time.Time   `json:"timestamp"`
}

// Snapshot is an observable point-in-time view of the entire Fast Canvas.
type Snapshot struct {
	SessionID    string        `json:"session_id"`
	TotalActions int           `json:"total_actions"`
	Queued       int           `json:"queued"`
	RunningID    string        `json:"running_id,omitempty"`
	Blocks       []BlockResult `json:"blocks"`
	State        ScreenState   `json:"state"`
}

// Config configures a live Executable JS Fast Canvas.
type Config struct {
	Executor      *actions.Executor
	Desktop       *desktop.State
	FrameSnapshot func() FrameSnapshot
	RequestFrame  func(ctx context.Context) error
	OpenPopups    PopupProbe // optional; without it the controls in Desktop tell which popups are open
	Classify      func(ctx context.Context, req ClassifyRequest) (map[string]ClassifyAnswer, error)
	OnSay         func(ctx context.Context, text string) error
	OnAsk         func(ctx context.Context, question string) error
	OnAnnotate    func(ctx context.Context, args map[string]any) (map[string]any, error)
	PrivacyPaused func() bool
	PreAction     func(cmd protocol.ActionCommand) error
	Interrupted   func() bool
	// WakeOnWaitSeq returns a monotonic user-append sequence ID; long idle
	// wait() / waitForChange() calls (>= 1000 ms) wake at most once per new ID
	// without cancelling the JS block or breaking short UI settle waits.
	WakeOnWaitSeq    func() uint64
	MaxClassifyCalls int
	MaxActions       int
	DefaultTimeout   time.Duration
	NodePath         string
	OnUpdate         func(Event)
}

type blockEntry struct {
	spec         BlockSpec
	revision     int
	status       BlockStatus
	result       BlockResult
	doneCh       chan struct{}
	cancelFunc   context.CancelFunc
	cancelReason string
}

// Canvas is a live, multi-producer Executable JS Fast Canvas backed by a warm
// sandboxed V8/Node worker and safety-gated OS action execution.
type Canvas struct {
	cfg    Config
	worker vmBackend

	mu                   sync.Mutex
	closed               bool
	epoch                int64
	headEpoch            int64
	episodeID            string
	lastCommittedFrameID int64
	head                 canvasHead
	planned              int // PLAN lines and checklist items so far, never reset
	sessionSeq           int64
	sessionID            string
	openedWorkerGen      uint64
	blockSeq             int64
	totalActions         int
	blocks               []*blockEntry
	byID                 map[string]*blockEntry
	queue                []*blockEntry
	running              *blockEntry
	activeExec           *blockEntry
	store                map[string]any
	guard                menuGuard // each block starts from the last one's memory

	wakeCh chan struct{}
	stopCh chan struct{}
	wg     sync.WaitGroup
}

// New creates a Canvas and starts its background block execution loop.
func New(cfg Config) *Canvas {
	if cfg.MaxActions <= 0 {
		cfg.MaxActions = defaultMaxActionsPerBlock
	}
	if cfg.MaxClassifyCalls <= 0 {
		cfg.MaxClassifyCalls = defaultMaxClassifyCalls
	}
	if cfg.DefaultTimeout <= 0 {
		cfg.DefaultTimeout = defaultBlockTimeout
	}
	c := &Canvas{
		cfg:        cfg,
		worker:     newWorkerProc(cfg.NodePath),
		epoch:      1,
		head:       newCanvasHead(),
		sessionID:  nextSessionID(1),
		sessionSeq: 1,
		byID:       make(map[string]*blockEntry),
		store:      make(map[string]any),
		wakeCh:     make(chan struct{}, 1),
		stopCh:     make(chan struct{}),
	}
	c.wg.Add(1)
	go c.runLoop()
	return c
}

// isPrivacyPaused checks Config.PrivacyPaused without holding c.mu so
// callbacks querying SessionContext can never create a lock-order cycle.
func (c *Canvas) isPrivacyPaused() bool {
	return c.cfg.PrivacyPaused != nil && c.cfg.PrivacyPaused()
}

// Warmup pre-starts the persistent Node VM subprocess so the first script runs
// with sub-millisecond VM overhead.
func (c *Canvas) Warmup(ctx context.Context) error {
	if err := c.worker.Warmup(ctx); err != nil {
		return err
	}
	curGen := c.worker.WorkerGen()
	c.mu.Lock()
	sid := c.sessionID
	opened := c.openedWorkerGen != 0 && curGen != 0 && c.openedWorkerGen == curGen
	c.mu.Unlock()
	if !opened {
		if err := c.worker.OpenSession(ctx, sid); err != nil {
			return err
		}
		newGen := c.worker.WorkerGen()
		c.mu.Lock()
		if c.sessionID == sid && newGen != 0 {
			c.openedWorkerGen = newGen
		}
		c.mu.Unlock()
	}
	return nil
}

// ResetSession starts a clean JS scope (cancelling running/queued blocks and
// clearing vars/canvas.results, persistent head, transactional store, and
// parked blocks) while keeping the Node VM warm.
func (c *Canvas) ResetSession() {
	c.resetAndCancel("session reset", false, "")
}

// ResetForEpisode cancels running/queued blocks, resets the Canvas head,
// blocks, store, and JS VM session for a new episode ID, and advances epoch.
func (c *Canvas) ResetForEpisode(episodeID string) {
	c.resetAndCancel("episode reset", true, episodeID)
}

// StoreSnapshot returns a defensive deep copy of the committed Go-side KV store.
func (c *Canvas) StoreSnapshot() map[string]any {
	c.mu.Lock()
	defer c.mu.Unlock()
	return cloneStoreLocked(c.store)
}

// Wipe atomically cancels all running and queued blocks and resets the canvas
// head, store, and JS VM scope non-blockingly (never waiting on doneCh from
// the caller goroutine).
func (c *Canvas) Wipe(reason string) {
	c.resetAndCancel(reason, false, "")
}

func (c *Canvas) resetAndCancel(reason string, setEpisode bool, episodeID string) {
	scrubbedReason := recorder.ScrubSecrets(reason)
	c.mu.Lock()
	queued := c.queue
	c.queue = nil
	for _, entry := range queued {
		entry.status = StatusCancelled
		entry.result.Status = StatusCancelled
		entry.result.Error = scrubbedReason
		entry.result.ErrorKind = "cancelled"
		close(entry.doneCh)
	}
	var (
		runningEntry  *blockEntry
		runningCancel context.CancelFunc
	)
	if c.running != nil {
		runningEntry = c.running
		if scrubbedReason != "" {
			runningEntry.cancelReason = scrubbedReason
		}
		runningCancel = c.running.cancelFunc
		c.running = nil
	} else if c.activeExec != nil {
		runningEntry = c.activeExec
		if scrubbedReason != "" {
			runningEntry.cancelReason = scrubbedReason
		}
	}
	oldID := c.sessionID
	wasOpen := c.openedWorkerGen != 0
	if setEpisode {
		c.episodeID = strings.TrimSpace(episodeID)
	}
	c.epoch++
	c.headEpoch++
	c.lastCommittedFrameID = 0
	c.head = newCanvasHead()
	c.sessionSeq++
	c.sessionID = nextSessionID(c.sessionSeq)
	c.openedWorkerGen = 0
	c.blocks = nil
	c.byID = make(map[string]*blockEntry)
	c.store = make(map[string]any)
	c.guard = menuGuard{}
	c.totalActions = 0
	asyncClose := wasOpen && !c.closed
	if asyncClose {
		c.wg.Add(1)
	}
	c.mu.Unlock()

	for _, entry := range queued {
		c.emit(
			Event{
				Kind:      "cancelled",
				BlockID:   entry.spec.ID,
				Producer:  entry.spec.Producer,
				Status:    StatusCancelled,
				Timestamp: time.Now(),
			},
		)
	}
	if runningCancel != nil {
		runningCancel()
	}
	if asyncClose {
		go func() {
			defer c.wg.Done()
			if runningEntry != nil {
				<-runningEntry.doneCh
			}
			c.worker.CloseSession(oldID)
		}()
	}
}

// AppendNote records a non-executable commented finding onto the living Fast
// Canvas (e.g., facts or target tab discovered during a Q&A or research turn)
// so follow-up turns inherit full cross-turn context without a separate scratchpad.
// Notes are strictly non-executable and never modify Canvas head grammar.
func (c *Canvas) AppendNote(producer Producer, title, note string) string {
	if c.isPrivacyPaused() {
		return ""
	}
	clean := strings.TrimSpace(escapeStageDirective(recorder.ScrubSecrets(note)))
	if clean == "" {
		return ""
	}
	if producer == "" {
		producer = ProducerPlanner
	}
	cleanTitle := strings.TrimSpace(recorder.ScrubSecrets(title))
	lines := strings.Split(clean, "\n")
	var b strings.Builder
	for i, ln := range lines {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString("// ")
		b.WriteString(strings.TrimSpace(ln))
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return ""
	}
	c.blockSeq++
	id := fmt.Sprintf("note-%d", c.blockSeq)
	entry := &blockEntry{
		spec: BlockSpec{
			ID:            id,
			Producer:      producer,
			Title:         cleanTitle,
			Code:          b.String(),
			NonExecutable: true,
		},
		revision: 1,
		status:   StatusDone,
		result: BlockResult{
			ID:                  id,
			Producer:            producer,
			Title:               cleanTitle,
			Code:                b.String(),
			Revision:            1,
			Status:              StatusDone,
			OK:                  true,
			PendingCommentLines: len(lines),
		},
		doneCh: make(chan struct{}),
	}
	close(entry.doneCh)
	c.appendBlockLocked(entry)
	if producer == ProducerUserAppend {
		if steering := scrubSingleLine(clean, maxPlanRunes); steering != "" {
			c.head.userNotes = append(c.head.userNotes, steering)
			if len(c.head.userNotes) > maxUserNotes {
				c.head.userNotes = append([]string(nil), c.head.userNotes[len(c.head.userNotes)-maxUserNotes:]...)
			}
		}
	}
	c.mu.Unlock()
	return id
}

// AnnotateBlock appends a non-executable visual critic note to a completed block
// without mutating its executed code.
func (c *Canvas) AnnotateBlock(blockID, note string) bool {
	clean := strings.TrimSpace(strings.ReplaceAll(recorder.ScrubSecrets(note), "\n", " "))
	if clean == "" {
		return false
	}
	c.mu.Lock()
	entry, ok := c.byID[blockID]
	if !ok || entry.status == StatusQueued || entry.status == StatusRunning {
		c.mu.Unlock()
		return false
	}
	entry.result.Annotations = append(entry.result.Annotations, clean)
	c.mu.Unlock()
	return true
}

// Submit appends a JS block to the back of the Fast Canvas queue.
func (c *Canvas) Submit(spec BlockSpec) string {
	return c.enqueue(spec, false)
}

// Preempt inserts a high-priority JS block at the front of the queue so it runs
// immediately after the current block finishes (e.g., Advisor dismissing a modal).
func (c *Canvas) Preempt(spec BlockSpec) string {
	return c.enqueue(spec, true)
}

func (c *Canvas) isEvictableBlockLocked(b *blockEntry) bool {
	if b == nil || b == c.running || b == c.activeExec {
		return false
	}
	return b.status != StatusQueued && b.status != StatusRunning
}

// appendBlockLocked appends entry to c.blocks/c.byID and bounds c.blocks at
// maxCanvasBlocks by evicting oldest completed non-running entries while
// keeping c.head intact.
func (c *Canvas) appendBlockLocked(entry *blockEntry) {
	c.blocks = append(c.blocks, entry)
	c.byID[entry.spec.ID] = entry
	for len(c.blocks) > maxCanvasBlocks {
		evictIdx := -1
		for i, b := range c.blocks {
			if b != entry && c.isEvictableBlockLocked(b) {
				evictIdx = i
				break
			}
		}
		if evictIdx < 0 {
			break
		}
		evicted := c.blocks[evictIdx]
		copy(c.blocks[evictIdx:], c.blocks[evictIdx+1:])
		c.blocks[len(c.blocks)-1] = nil
		c.blocks = c.blocks[:len(c.blocks)-1]
		delete(c.byID, evicted.spec.ID)
	}
}

func (c *Canvas) enqueueLocked(spec BlockSpec, front bool) string {
	c.blockSeq++
	if strings.TrimSpace(spec.ID) == "" {
		prefix := string(spec.Producer)
		if prefix == "" {
			prefix = "blk"
		}
		spec.ID = fmt.Sprintf("%s-%d", prefix, c.blockSeq)
	}
	if spec.Producer == "" {
		spec.Producer = ProducerPlanner
	}
	entry := &blockEntry{
		spec:     spec,
		revision: 1,
		status:   StatusQueued,
		result: BlockResult{
			ID:       spec.ID,
			Producer: spec.Producer,
			Title:    recorder.ScrubSecrets(spec.Title),
			Code:     recorder.ScrubSecrets(spec.Code),
			Revision: 1,
			Status:   StatusQueued,
		},
		doneCh: make(chan struct{}),
	}
	c.appendBlockLocked(entry)
	if front {
		c.queue = append([]*blockEntry{entry}, c.queue...)
	} else {
		c.queue = append(c.queue, entry)
	}
	return spec.ID
}

func (c *Canvas) enqueue(spec BlockSpec, front bool) string {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return ""
	}
	if spec.Producer == "" {
		spec.Producer = ProducerPlanner
	}
	id := c.enqueueLocked(spec, front)
	c.mu.Unlock()

	kind := "queued"
	if front {
		kind = "preempted"
	}
	c.emit(Event{Kind: kind, BlockID: id, Producer: spec.Producer, Status: StatusQueued, Timestamp: time.Now()})
	c.signalWake()
	return id
}

// Patch replaces the JS code of a still-queued block in-place (e.g., mid-turn
// user correction "use eu-west-1 instead"). Returns false if already running/done.
func (c *Canvas) Patch(blockID, newCode string) bool {
	c.mu.Lock()
	entry, ok := c.byID[blockID]
	if !ok || entry.status != StatusQueued {
		c.mu.Unlock()
		return false
	}
	entry.spec.Code = newCode
	entry.revision++
	entry.result.Code = recorder.ScrubSecrets(newCode)
	entry.result.Revision = entry.revision
	prod := entry.spec.Producer
	c.mu.Unlock()

	c.emit(Event{Kind: "patched", BlockID: blockID, Producer: prod, Status: StatusQueued, Timestamp: time.Now()})
	return true
}

// Cancel cancels a queued or currently running block.
func (c *Canvas) Cancel(blockID, reason string) bool {
	scrubbedReason := recorder.ScrubSecrets(reason)
	c.mu.Lock()
	entry, ok := c.byID[blockID]
	if !ok {
		c.mu.Unlock()
		return false
	}
	if entry.status == StatusQueued {
		entry.status = StatusCancelled
		entry.result.Status = StatusCancelled
		entry.result.Error = scrubbedReason
		entry.result.ErrorKind = "cancelled"
		for i, q := range c.queue {
			if q == entry {
				c.queue = append(c.queue[:i], c.queue[i+1:]...)
				break
			}
		}
		prod := entry.spec.Producer
		close(entry.doneCh)
		c.mu.Unlock()
		c.emit(
			Event{Kind: "cancelled", BlockID: blockID, Producer: prod, Status: StatusCancelled, Timestamp: time.Now()},
		)
		return true
	}
	if entry.status == StatusRunning && entry.cancelFunc != nil {
		if scrubbedReason != "" {
			entry.cancelReason = scrubbedReason
		}
		cancel := entry.cancelFunc
		c.mu.Unlock()
		cancel()
		return true
	}
	c.mu.Unlock()
	return false
}

// CancelAll aborts the running block and drops all queued blocks (barge-in / stop).
func (c *Canvas) CancelAll(reason string) {
	scrubbedReason := recorder.ScrubSecrets(reason)
	c.mu.Lock()
	queued := c.queue
	c.queue = nil
	for _, entry := range queued {
		entry.status = StatusCancelled
		entry.result.Status = StatusCancelled
		entry.result.Error = scrubbedReason
		entry.result.ErrorKind = "cancelled"
		close(entry.doneCh)
	}
	var runningCancel context.CancelFunc
	if c.running != nil && c.running.cancelFunc != nil {
		if scrubbedReason != "" {
			c.running.cancelReason = scrubbedReason
		}
		runningCancel = c.running.cancelFunc
	}
	c.mu.Unlock()

	for _, entry := range queued {
		c.emit(
			Event{
				Kind:      "cancelled",
				BlockID:   entry.spec.ID,
				Producer:  entry.spec.Producer,
				Status:    StatusCancelled,
				Timestamp: time.Now(),
			},
		)
	}
	if runningCancel != nil {
		runningCancel()
	}
}

// WaitBlock waits for blockID to finish and returns its BlockResult.
func (c *Canvas) WaitBlock(ctx context.Context, blockID string) (BlockResult, error) {
	c.mu.Lock()
	entry, ok := c.byID[blockID]
	c.mu.Unlock()
	if !ok {
		return BlockResult{}, fmt.Errorf("unknown block %q", blockID)
	}
	select {
	case <-entry.doneCh:
		c.mu.Lock()
		res := cloneBlockResult(entry.result)
		entry.result.ModelResult = nil
		entry.result.ModelLogs = nil
		entry.result.ModelSteps = nil
		entry.result.HostToolFailure = nil
		entry.result.LastActionResult = nil
		c.mu.Unlock()
		return res, nil
	case <-ctx.Done():
		c.Cancel(blockID, ctx.Err().Error())
		return BlockResult{
			ID:        blockID,
			Status:    StatusCancelled,
			Error:     ctx.Err().Error(),
			ErrorKind: "cancelled",
		}, ctx.Err()
	}
}

// WaitIdle blocks until all currently queued and running blocks finish.
func (c *Canvas) WaitIdle(ctx context.Context) (Snapshot, error) {
	for {
		c.mu.Lock()
		var waitCh chan struct{}
		if len(c.queue) > 0 {
			waitCh = c.queue[len(c.queue)-1].doneCh
		} else if c.running != nil {
			waitCh = c.running.doneCh
		} else if c.activeExec != nil {
			waitCh = c.activeExec.doneCh
		}
		c.mu.Unlock()
		if waitCh == nil {
			return c.Snapshot(), nil
		}
		select {
		case <-waitCh:
		case <-ctx.Done():
			return c.Snapshot(), ctx.Err()
		}
	}
}

// RunOneShot submits a single JS block and waits for its result.
func (c *Canvas) RunOneShot(ctx context.Context, spec BlockSpec) (BlockResult, error) {
	if spec.Context == nil && ctx != nil {
		spec.Context = ctx
	}
	id := c.Submit(spec)
	if id == "" {
		return BlockResult{}, errors.New("jscanvas is closed")
	}
	return c.WaitBlock(ctx, id)
}

// Snapshot returns a defensive copy of the live Fast Canvas state.
func (c *Canvas) Snapshot() Snapshot {
	c.mu.Lock()
	out := Snapshot{
		SessionID:    c.sessionID,
		TotalActions: c.totalActions,
		Queued:       len(c.queue),
		Blocks:       make([]BlockResult, len(c.blocks)),
	}
	if c.running != nil {
		out.RunningID = c.running.spec.ID
	}
	for i, b := range c.blocks {
		out.Blocks[i] = cloneBlockResult(b.result)
	}
	c.mu.Unlock()
	out.State = c.currentScreenState()
	return out
}

// Close stops the canvas loop and terminates the persistent JS worker.
func (c *Canvas) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	queued := c.queue
	c.queue = nil
	for _, entry := range queued {
		entry.status = StatusCancelled
		entry.result.Status = StatusCancelled
		entry.result.Error = "canvas closed"
		entry.result.ErrorKind = "cancelled"
		close(entry.doneCh)
	}
	var runningCancel context.CancelFunc
	if c.running != nil && c.running.cancelFunc != nil {
		runningCancel = c.running.cancelFunc
	}
	close(c.stopCh)
	c.mu.Unlock()

	if runningCancel != nil {
		runningCancel()
	}
	c.wg.Wait()
	return c.worker.Close()
}

func (c *Canvas) signalWake() {
	select {
	case c.wakeCh <- struct{}{}:
	default:
	}
}

func (c *Canvas) emit(ev Event) {
	if c.cfg.OnUpdate != nil {
		c.cfg.OnUpdate(ev)
	}
}

func (c *Canvas) runLoop() {
	defer c.wg.Done()
	for {
		c.mu.Lock()
		var (
			next     *blockEntry
			blockCtx context.Context
			cancel   context.CancelFunc
		)
		if len(c.queue) > 0 {
			next = c.queue[0]
			c.queue = c.queue[1:]
			baseCtx := context.Background()
			if next.spec.Context != nil {
				baseCtx = context.WithoutCancel(next.spec.Context)
			}
			if next.spec.DryRun {
				baseCtx = actions.WithDryRun(baseCtx)
			}
			blockCtx, cancel = context.WithCancel(baseCtx)
			// Set c.running and cancelFunc atomically under one lock so CancelAll/Wipe
			// can never observe a running block without a live cancelFunc.
			next.status = StatusRunning
			next.result.Status = StatusRunning
			next.cancelFunc = cancel
			c.running = next
			c.activeExec = next
		}
		c.mu.Unlock()

		if next != nil {
			c.executeBlock(next, blockCtx, cancel)
			continue
		}

		select {
		case <-c.wakeCh:
		case <-c.stopCh:
			return
		}
	}
}

func (c *Canvas) executeBlock(entry *blockEntry, blockCtx context.Context, cancel context.CancelFunc) {
	t0 := time.Now()

	curGen := c.worker.WorkerGen()
	c.mu.Lock()
	sid := c.sessionID
	startHeadEpoch := c.headEpoch
	opened := c.openedWorkerGen != 0 && curGen != 0 && c.openedWorkerGen == curGen
	spec := entry.spec
	rev := entry.revision
	storeSnap := cloneStoreLocked(c.store)
	guard := c.guard.next(spec.Seen != nil && !spec.DryRun, spec.Producer == ProducerPlanner)
	c.mu.Unlock()

	c.emit(Event{Kind: "started", BlockID: spec.ID, Producer: spec.Producer, Status: StatusRunning, Timestamp: t0})

	timeout := spec.Timeout
	if timeout <= 0 {
		timeout = c.cfg.DefaultTimeout
	}
	if timeout > maxBlockTimeout {
		timeout = maxBlockTimeout
	}
	maxActions := spec.MaxActions
	if maxActions <= 0 {
		maxActions = c.cfg.MaxActions
	}

	var (
		actionsCount           atomic.Int32
		safetyStopMu           sync.Mutex
		terminalKind           string // "" | "safety" | "ask" | "infeasible" | "menu"
		safetyStatus           BlockStatus
		safetyErr              string
		awaitingActionID       string
		askQuestion            string
		infeasibleReason       string
		dryRunSeen             atomic.Bool
		gateCancelled          atomic.Bool
		interruptedByDirective atomic.Bool
		lastWokeAppendSeq      atomic.Uint64
	)
	if c.cfg.WakeOnWaitSeq != nil {
		lastWokeAppendSeq.Store(c.cfg.WakeOnWaitSeq())
	}
	shouldWakeLongWait := func() bool {
		if c.cfg.WakeOnWaitSeq == nil {
			return false
		}
		cur := c.cfg.WakeOnWaitSeq()
		prev := lastWokeAppendSeq.Load()
		if cur <= prev {
			return false
		}
		return lastWokeAppendSeq.CompareAndSwap(prev, cur)
	}
	var (

		// Sequential inside onCall (single-threaded worker eval) and read after Eval returns.
		classifyCount      int
		callSeq            int
		spoken             []string
		clearedCanvas      bool
		actionTraces       []ActionTrace
		outline            ActionOutline
		acted              bool     // since the last find()
		found              []string // what find() was asked for and found
		mutatedSinceFrame  bool
		prevOpKind         protocol.ActionKind
		startState         = c.currentScreenState()
		refs               = c.newBlockRefs(spec)
		seenScreen         *ScreenMark
		startDialog        string
		startLayer         string
		observedDialog     string
		observedLayer      string
		startControlLabels map[string]bool

		lastPointerX            int
		lastPointerY            int
		hasPointer              bool
		clicks                  []Click
		visualChanged           bool
		hasVisualNoChange       bool
		axChanged               bool
		drags                   int
		tripleClicks            int
		hadReturn               bool
		hadTypeOrPaste          bool
		hadSaveHotkey           bool
		hadOpenApp              bool
		hadOpenURL              bool
		typedURL                bool
		hadSensing              bool
		unresolvedWaitForChange bool
		usedRunShell            bool
		usedViewFile            bool
		usedRecallDoc           bool
		usedBrowserTools        bool
		hadRichOutput           bool
		hadWaitSeconds          bool
		hadNonWaitOp            bool
		hostToolFailed          bool // outcome of the LAST host-tool call
		anyHostToolFailed       bool
		hostFailure             *HostToolFailure
		yieldErr                string
		lastHostToolOut         map[string]any
		lastActionResult        *actions.Result
	)
	if spec.SeenScreen != nil {
		m := *spec.SeenScreen
		seenScreen = &m
	}

	noteHostTool := func(op string, ok bool, out map[string]any, errMsg string) {
		hostToolFailed = !ok
		if ok {
			return
		}
		anyHostToolFailed = true
		f := &HostToolFailure{Op: op, Error: errMsg}
		if out != nil {
			f.ExitCode, _ = intFromAny(out["exit_code"])
			f.Stderr = tailRuneSafe(recorder.ScrubCredentialsOnly(strArg(out, "stderr")), 600)
			if f.Error == "" {
				f.Error = strArg(out, "error")
			}
		}
		hostFailure = f
	}
	if c.cfg.Desktop != nil {
		snap := c.cfg.Desktop.Snapshot()
		startDialog = strings.TrimSpace(snap.DialogText)
		startLayer = strings.TrimSpace(snap.Layer)
		observedDialog = startDialog
		observedLayer = startLayer
		ctrls := c.listControls("")
		if len(ctrls) > 0 {
			startControlLabels = make(map[string]bool, len(ctrls))
			for _, ctrl := range ctrls {
				if lbl := strings.ToLower(strings.TrimSpace(ctrl.Label)); lbl != "" {
					startControlLabels[lbl] = true
				}
			}
		}
	}

	lastFrameRefreshAt := time.Now()
	var lastClassifyRefreshAt time.Time
	waitedSinceControlRefresh := false
	requestFreshFrame := func(parent context.Context) {
		if c.cfg.RequestFrame == nil {
			return
		}
		fctx, fcancel := context.WithTimeout(parent, frameRefreshTimeout)
		defer fcancel()
		_ = c.cfg.RequestFrame(fctx)
		now := time.Now()
		lastFrameRefreshAt = now
		lastClassifyRefreshAt = now
		waitedSinceControlRefresh = false
	}
	refreshFrameForSensing := func(parent context.Context) {
		if mutatedSinceFrame || waitedSinceControlRefresh || time.Since(lastFrameRefreshAt) >= 150*time.Millisecond {
			requestFreshFrame(parent)
			mutatedSinceFrame = false
		}
	}
	refreshFrameForClassify := func(parent context.Context) {
		if mutatedSinceFrame {
			requestFreshFrame(parent)
			mutatedSinceFrame = false
			return
		}
		if c.cfg.FrameSnapshot != nil {
			if ts := c.cfg.FrameSnapshot().Timestamp; !ts.IsZero() {
				if time.Since(ts) < 100*time.Millisecond {
					return
				}
				if lastClassifyRefreshAt.IsZero() || time.Since(lastClassifyRefreshAt) >= 100*time.Millisecond {
					requestFreshFrame(parent)
				}
				return
			}
		}
		if time.Since(lastFrameRefreshAt) >= 150*time.Millisecond {
			requestFreshFrame(parent)
		}
	}

	noteObservedModal := func() {
		if c.cfg.Desktop == nil {
			return
		}
		snap := c.cfg.Desktop.Snapshot()
		observedDialog = strings.TrimSpace(snap.DialogText)
		observedLayer = strings.TrimSpace(snap.Layer)
	}

	if !opened {
		if err := c.worker.OpenSession(blockCtx, sid); err != nil {
			wasCancelled := errors.Is(blockCtx.Err(), context.Canceled)
			cancel()
			st := StatusFailed
			errKind := "sandbox"
			errMsg := err.Error()
			if wasCancelled {
				st = StatusCancelled
				errKind = "cancelled"
				c.mu.Lock()
				if entry.cancelReason != "" {
					errMsg = entry.cancelReason
				}
				c.mu.Unlock()
			}
			c.finishBlock(entry, sid, startHeadEpoch, false, false, BlockResult{
				ID:         spec.ID,
				Producer:   spec.Producer,
				Title:      recorder.ScrubSecrets(spec.Title),
				Code:       recorder.ScrubSecrets(spec.Code),
				Revision:   rev,
				Status:     st,
				OK:         false,
				Error:      recorder.ScrubSecrets(errMsg),
				ErrorKind:  errKind,
				ElapsedMs:  float64(time.Since(t0).Microseconds()) / 1000.0,
				FinalState: c.currentScreenState(),
			})
			return
		}
		newGen := c.worker.WorkerGen()
		c.mu.Lock()
		if c.sessionID == sid && newGen != 0 {
			c.openedWorkerGen = newGen
		}
		c.mu.Unlock()
	}

	var startUserEditEpoch uint64
	if c.cfg.Executor != nil {
		if spec.ExpectedUserEditEpoch != nil {
			startUserEditEpoch = *spec.ExpectedUserEditEpoch
		} else {
			startUserEditEpoch = c.cfg.Executor.UserEditEpoch()
		}
	}

	onCall := func(callCtx context.Context, op string, args map[string]any) (any, error) {
		if err := callCtx.Err(); err != nil {
			return nil, err
		}
		// Enforce terminal halts: ask()/infeasible() reject ALL subsequent RPCs;
		// safety gates reject all mutating and user-output RPCs even inside try/catch.
		safetyStopMu.Lock()
		tKind := terminalKind
		stoppedMsg := safetyErr
		safetyStopMu.Unlock()
		if tKind == "menu" {
			return nil, &rpcError{msg: "block already stopped: a menu opened", status: "menu_open", retryable: false}
		}
		if tKind == "ask" || tKind == "infeasible" {
			return nil, &rpcError{msg: "block halted by " + tKind + "()", status: tKind, retryable: false}
		}
		if tKind == "safety" && (isMutatingOp(op) || isUserOutputOp(op)) {
			return nil, errors.New("safety gate halted block: " + stoppedMsg)
		}

		// Read-only sensing & checkpoints run without waiting on CommitGate.
		switch op {
		case "state":
			hadSensing = true
			refreshFrameForSensing(callCtx)
			noteObservedModal()
			return c.currentScreenState(), nil
		case "controls":
			hadSensing = true
			refreshFrameForSensing(callCtx)
			noteObservedModal()
			ctrls := refs.returned(c.listControls(strArg(args, "filter"))...)
			guard.sense(strArg(args, "filter") != "", ctrls...)
			return ctrls, nil
		case "find":
			hadSensing = true
			var until time.Time
			if acted {
				acted, until = false, time.Now().Add(findWait)
			}
			refreshFrameForSensing(callCtx)
			noteObservedModal()
			query := strArg(args, "query")
			ctrl, err := refs.find(query)
			for err != nil && time.Now().Before(until) && callCtx.Err() == nil {
				time.Sleep(20 * time.Millisecond)
				ctrl, err = refs.find(query)
			}
			if err != nil {
				if len(c.listControls("")) > 0 && !slices.Contains(found, query) && !slices.Contains(outline.Missed, query) {
					outline.Missed = append(outline.Missed, query)
				}
				return nil, nil
			}
			found = append(found, query)
			outline.Missed = slices.DeleteFunc(outline.Missed, func(q string) bool { return q == query })
			guard.sense(true, ctrl)
			return refs.returned(ctrl)[0], nil
		case "classify":
			hadSensing = true
			if c.isPrivacyPaused() {
				return nil, &rpcError{
					msg:       "privacy_paused: classify disabled while privacy is paused",
					status:    "privacy_paused",
					retryable: false,
				}
			}
			if c.cfg.Classify == nil {
				return nil, errors.New("classify callback not configured")
			}
			classifyCount++
			if classifyCount > c.cfg.MaxClassifyCalls {
				return nil, fmt.Errorf(
					"classify call budget exceeded (%d/%d calls in one JS block)",
					classifyCount-1,
					c.cfg.MaxClassifyCalls,
				)
			}
			refreshFrameForClassify(callCtx)
			noteObservedModal()
			req, err := parseClassifyRequest(args)
			if err != nil {
				return nil, err
			}
			if req.ROI != nil {
				guard.rebase() // the script is looking for a spot itself
			}
			return c.cfg.Classify(callCtx, req)
		case "sleep_local":
			ms := intArg(args, "duration_ms")
			if ms < 0 {
				ms = 0
			}
			if ms > 2000 {
				ms = 2000
			}
			timer := time.NewTimer(time.Duration(ms) * time.Millisecond)
			defer timer.Stop()
			select {
			case <-timer.C:
				return true, nil
			case <-callCtx.Done():
				return nil, callCtx.Err()
			}
		case "step_checkpoint":
			cp := StepTrace{
				Name:      recorder.ScrubSecrets(strArg(args, "name")),
				OK:        boolArg(args, "ok"),
				ElapsedMs: floatArg(args, "elapsed_ms"),
				Error:     recorder.ScrubSecrets(strArg(args, "error")),
			}
			c.emit(Event{
				Kind:       "checkpoint",
				BlockID:    spec.ID,
				Producer:   spec.Producer,
				Status:     StatusRunning,
				Checkpoint: &cp,
				Timestamp:  time.Now(),
			})
			return true, nil
		case "wait_for_change", "wait_stable", "wait_until":
			hadSensing = true
			if mutatedSinceFrame || waitedSinceControlRefresh {
				requestFreshFrame(callCtx)
				mutatedSinceFrame = false
			}
			base := c.MarkScreen()
			if op == "wait_for_change" && outline.First == "" && seenScreen != nil {
				if base.controls == "" { // the list expired, which is no change
					seenScreen.controls = ""
				}
				base = *seenScreen
			}
			wres, werr := c.waitForScreenChange(callCtx, base, intArg(args, "timeout_ms"), shouldWakeLongWait)
			if op == "wait_for_change" {
				seenScreen = nil
			}
			if errors.Is(werr, errCanvasDirectiveInterrupt) {
				gateCancelled.Store(true)
				interruptedByDirective.Store(true)
				return nil, context.Canceled
			}
			if werr == nil && op == "wait_for_change" {
				ch, _ := wres["changed"].(bool)
				unresolvedWaitForChange = !ch
			}
			return wres, werr
		case "recall_doc":
			if spec.HostTools == nil || !spec.HostTools.AllowShell || spec.HostTools.RecallDoc == nil {
				return nil, &rpcError{
					msg:       "recall_doc is not enabled on this host",
					status:    "disabled",
					retryable: false,
				}
			}
			hadSensing = true
			hadNonWaitOp = true
			usedRecallDoc = true
			out := spec.HostTools.RecallDoc(strings.TrimSpace(strArg(args, "id")))
			lastHostToolOut = out
			okOut, _ := out["ok"].(bool)
			noteHostTool(op, okOut, out, "")
			return out, nil
		case "wait_seconds":
			if spec.HostTools == nil || (!spec.HostTools.AllowShell && spec.HostTools.WaitSeconds == nil) {
				return nil, &rpcError{
					msg:       "wait_seconds is not enabled on this host; use wait(ms) or waitForChange(ms)",
					status:    "disabled",
					retryable: false,
				}
			}
			tWait := time.Now()
			waitedS := func() int { return int(time.Since(tWait).Round(time.Second) / time.Second) }
			sec := 1
			if s, ok := intArgOK(args, "seconds"); ok {
				sec = s
			}
			if sec < 1 {
				sec = 1
			} else if sec > 60 {
				sec = 60
			}
			hadWaitSeconds = true
			waitDur := time.Duration(sec) * time.Second
			if spec.HostTools != nil && spec.HostTools.WaitSeconds != nil {
				if err := spec.HostTools.WaitSeconds(callCtx, waitDur); err != nil {
					return map[string]any{"ok": false, "waited_s": 0, "error": err.Error()}, nil
				}
				return map[string]any{"ok": true, "waited_s": sec}, nil
			}
			timer := time.NewTimer(waitDur)
			defer timer.Stop()
			var pollTk *time.Ticker
			var pollC <-chan time.Time
			if c.cfg.Interrupted != nil || c.cfg.WakeOnWaitSeq != nil {
				pollTk = time.NewTicker(25 * time.Millisecond)
				defer pollTk.Stop()
				pollC = pollTk.C
			}
			for {
				select {
				case <-callCtx.Done():
					return nil, callCtx.Err()
				case <-timer.C:
					return map[string]any{"ok": true, "waited_s": sec}, nil
				case <-pollC:
					if c.cfg.Interrupted != nil && c.cfg.Interrupted() {
						gateCancelled.Store(true)
						interruptedByDirective.Store(true)
						return nil, context.Canceled
					}
					if shouldWakeLongWait() {
						return map[string]any{"ok": true, "waited_s": waitedS(), "woke_for_directive": true}, nil
					}
				}
			}
		case "browser_inspect":
			if spec.HostTools == nil || !spec.HostTools.AllowBrowser || spec.HostTools.BrowserInspect == nil {
				return nil, &rpcError{
					msg:       "browser_inspect is disabled on this task",
					status:    "disabled",
					retryable: false,
				}
			}
			if c.isPrivacyPaused() {
				return nil, &rpcError{
					msg:       "privacy_paused: browser_inspect disabled while privacy is paused",
					status:    "privacy_paused",
					retryable: false,
				}
			}
			hadSensing = true
			hadNonWaitOp = true
			usedBrowserTools = true
			out := spec.HostTools.BrowserInspect(callCtx, args)
			guard.rebase()
			lastHostToolOut = out
			okB, _ := out["ok"].(bool)
			if okB {
				hadRichOutput = true
			}
			noteHostTool(op, okB, out, "")
			return out, nil
		}

		// User-output, terminal, and canvas-clear primitives run BEFORE action
		// counters, PointOnly, and Surprise Modal Guard, while still honoring CommitGate.
		switch op {
		case "say":
			if spec.CommitGate != nil {
				if err := spec.CommitGate.Wait(callCtx); err != nil {
					gateCancelled.Store(true)
					return nil, err
				}
			}
			text := strings.TrimSpace(strArg(args, "text"))
			if text == "" {
				return nil, errors.New("say requires non-empty text")
			}
			if c.cfg.OnSay != nil {
				if err := c.cfg.OnSay(callCtx, text); err != nil {
					return nil, err
				}
			}
			spoken = append(spoken, recorder.ScrubSecrets(text))
			return map[string]any{"ok": true, "status": "ok"}, nil
		case "ask":
			if spec.CommitGate != nil {
				if err := spec.CommitGate.Wait(callCtx); err != nil {
					gateCancelled.Store(true)
					return nil, err
				}
			}
			q := strings.TrimSpace(strArg(args, "question"))
			if q == "" {
				return nil, errors.New("ask requires non-empty question")
			}
			if c.cfg.OnAsk != nil {
				if err := c.cfg.OnAsk(callCtx, q); err != nil {
					return nil, err
				}
			}
			scrubQ := recorder.ScrubSecrets(q)
			safetyStopMu.Lock()
			terminalKind = "ask"
			askQuestion = scrubQ
			safetyStopMu.Unlock()
			return map[string]any{"ok": true, "status": "ask", "question": scrubQ}, nil
		case "infeasible":
			if spec.CommitGate != nil {
				if err := spec.CommitGate.Wait(callCtx); err != nil {
					gateCancelled.Store(true)
					return nil, err
				}
			}
			reason := strings.TrimSpace(strArg(args, "reason"))
			if reason == "" {
				return nil, errors.New("infeasible requires non-empty reason")
			}
			scrubReason := recorder.ScrubSecrets(reason)
			safetyStopMu.Lock()
			terminalKind = "infeasible"
			infeasibleReason = scrubReason
			safetyStopMu.Unlock()
			return map[string]any{"ok": true, "status": "infeasible", "reason": scrubReason}, nil
		case "draw":
			if spec.CommitGate != nil {
				if err := spec.CommitGate.Wait(callCtx); err != nil {
					gateCancelled.Store(true)
					return nil, err
				}
			}
			if c.cfg.OnAnnotate != nil {
				return c.cfg.OnAnnotate(callCtx, cloneMapAny(args))
			}
			return map[string]any{"ok": true, "status": "ok"}, nil
		case "clear_canvas":
			if spec.CommitGate != nil {
				if err := spec.CommitGate.Wait(callCtx); err != nil {
					gateCancelled.Store(true)
					return nil, err
				}
			}
			var clearedQueued []*blockEntry
			c.mu.Lock()
			if c.sessionID == sid && !c.closed {
				clearedQueued = c.queue
				c.queue = nil
				for _, q := range clearedQueued {
					q.status = StatusCancelled
					q.result.Status = StatusCancelled
					q.result.Error = "canvas cleared"
					q.result.ErrorKind = "cancelled"
					close(q.doneCh)
				}
				c.epoch++
				c.lastCommittedFrameID = 0
				c.head = newCanvasHead()
				c.store = make(map[string]any)
				c.blocks = nil
				c.byID = map[string]*blockEntry{entry.spec.ID: entry}
				c.totalActions = 0
			}
			c.mu.Unlock()
			for _, q := range clearedQueued {
				c.emit(
					Event{
						Kind:      "cancelled",
						BlockID:   q.spec.ID,
						Producer:  q.spec.Producer,
						Status:    StatusCancelled,
						Timestamp: time.Now(),
					},
				)
			}
			clearedCanvas = true
			return map[string]any{"ok": true, "status": "ok"}, nil
		}

		callSeq++

		// Once a block has been gate-cancelled (CommitGate reject, Interrupted,
		// or mutation hold cancel), reject all subsequent mutating ops even if
		// user JS caught the previous error in try/catch.
		if gateCancelled.Load() {
			return nil, context.Canceled
		}

		// Speculative CommitGate: wait before any mutating OS action commits.
		// A host RPC whose paused-time budget ran out while it waited on a gate
		// is a budget error, not a user cancel.
		budgetExpired := func(err error) bool {
			return isSelfBoundedHostRPC(op) && errors.Is(err, context.DeadlineExceeded) && blockCtx.Err() == nil
		}
		if spec.CommitGate != nil {
			if err := spec.CommitGate.Wait(callCtx); err != nil {
				if budgetExpired(err) {
					return nil, &rpcError{
						msg:    op + " exceeded the time budget for this run_js block",
						status: "budget_exceeded",
					}
				}
				gateCancelled.Store(true)
				return nil, err
			}
		}
		if c.cfg.Executor != nil && isMutatingOp(op) && op != "wait" {
			waitCtx := callCtx
			waitedForTakeover := c.cfg.Executor.IsUserTakeoverHoldActive()
			if waitedForTakeover {
				// Soft-yield user takeover pauses are bounded by blockCtx / softYieldMaxWait,
				// never by the short per-block JS timeout.
				waitCtx = blockCtx
			}
			err := c.cfg.Executor.WaitMutationHold(waitCtx)
			if err != nil && !waitedForTakeover && errors.Is(err, context.DeadlineExceeded) &&
				blockCtx.Err() == nil && c.cfg.Executor.IsUserTakeoverHoldActive() {
				waitedForTakeover = true
				err = c.cfg.Executor.WaitMutationHold(blockCtx)
			}
			if err != nil {
				if errors.Is(err, actions.ErrUserManualEdit) {
					msg := err.Error()
					actionTraces = append(actionTraces, ActionTrace{
						Seq:    callSeq,
						Op:     op,
						Target: summarizeActionTarget(op, args, protocol.ActionCommand{}),
						OK:     false,
						Status: "screen_changed",
						Error:  msg,
					})
					return nil, &rpcError{
						msg:          msg,
						status:       "screen_changed",
						retryable:    true,
						userTakeover: true,
					}
				}
				if budgetExpired(err) {
					return nil, &rpcError{
						msg:    op + " exceeded the time budget for this run_js block",
						status: "budget_exceeded",
					}
				}
				gateCancelled.Store(true)
				return nil, err
			}
			if !spec.DryRun && c.cfg.Executor.UserEditEpoch() != startUserEditEpoch {
				msg := actions.ErrUserManualEdit.Error()
				if len(actionTraces) <= maxActions {
					actionTraces = append(actionTraces, ActionTrace{
						Seq:    callSeq,
						Op:     op,
						Target: summarizeActionTarget(op, args, protocol.ActionCommand{}),
						OK:     false,
						Status: "screen_changed",
						Error:  msg,
					})
				}
				return nil, &rpcError{
					msg:          msg,
					status:       "screen_changed",
					retryable:    true,
					userTakeover: waitedForTakeover,
				}
			}
		}

		// Mid-block directive retraction guard (additive continuations never
		// tear an in-flight drawing block; semantic stops cancel turnCtx).
		if c.cfg.Interrupted != nil && c.cfg.Interrupted() {
			gateCancelled.Store(true)
			interruptedByDirective.Store(true)
			return nil, context.Canceled
		}

		// Words that came while the block runs may hold back a step that it still has ahead.
		if spec.StopFor != nil && isMutatingOp(op) && op != "wait" && spec.StopFor(callCtx, outline.Steps) {
			gateCancelled.Store(true)
			interruptedByDirective.Store(true)
			return nil, context.Canceled
		}

		// PointOnly turns permit draw() and say() above, while blocking all mutating OS actions.
		if spec.PointOnly {
			target := summarizeActionTarget(op, args, protocol.ActionCommand{})
			msg := "point_only_turn: mutating action blocked in point-only turn"
			actionTraces = append(actionTraces, ActionTrace{
				Seq:    callSeq,
				Op:     op,
				Target: target,
				OK:     false,
				Status: "point_only_turn",
				Error:  msg,
			})
			return nil, &rpcError{msg: msg, status: "point_only_turn", retryable: false}
		}

		// Opt-in host tool RPCs (run_shell, view_file, browser_act) run inside the
		// Canvas CommitGate, HoldMutations, Interrupted, PointOnly, PrivacyPaused,
		// DryRun, action-budget, and safety-halt fences.
		if op == "run_shell" || op == "view_file" || op == "browser_act" {
			if callSeq > maxActions {
				err := fmt.Errorf("action budget exceeded (%d/%d actions in one JS block)", callSeq-1, maxActions)
				actionTraces = append(actionTraces, ActionTrace{
					Seq:    callSeq,
					Op:     op,
					Target: summarizeActionTarget(op, args, protocol.ActionCommand{}),
					OK:     false,
					Status: "budget_exceeded",
					Error:  err.Error(),
				})
				return nil, err
			}
		}
		switch op {
		case "capture_clip":
			if spec.CmdOverrides == nil {
				return nil, &rpcError{
					msg:       "capture_clip is restricted to typed fastpath commands",
					status:    "disabled",
					retryable: false,
				}
			}
		case "run_shell":
			if spec.HostTools == nil || !spec.HostTools.AllowShell {
				return nil, &rpcError{
					msg:       "run_shell is not enabled on this host",
					status:    "disabled",
					retryable: false,
				}
			}
			if c.isPrivacyPaused() {
				return nil, &rpcError{
					msg:       "privacy_paused: run_shell disabled while privacy is paused",
					status:    "privacy_paused",
					retryable: false,
				}
			}
			if c.cfg.PreAction != nil && (spec.CmdOverrides == nil || !spec.CmdOverrides.SkipPreAction) {
				if err := c.cfg.PreAction(protocol.ActionCommand{
					Kind: protocol.ActionRunShell,
					Args: args,
				}); err != nil {
					return nil, &rpcError{
						msg:       err.Error(),
						status:    "aborted",
						retryable: false,
					}
				}
			}
			tCall := time.Now()
			target := summarizeActionTarget(op, args, protocol.ActionCommand{})
			out, res, rich, err := c.execRunShellRPC(callCtx, args, spec.HostTools)
			callElapsedMs := float64(time.Since(tCall).Microseconds()) / 1000.0
			if err != nil {
				noteHostTool(op, false, nil, err.Error())
				actionTraces = append(
					actionTraces,
					ActionTrace{
						Seq:       callSeq,
						Op:        op,
						Target:    target,
						OK:        false,
						Status:    "error",
						ElapsedMs: callElapsedMs,
						Error:     err.Error(),
					},
				)
				return nil, err
			}
			usedRunShell = true
			hadNonWaitOp = true
			lastHostToolOut = out
			if rich {
				hadRichOutput = true
			}
			if res.Status == "blocked" || res.Status == "denied" || res.Status == "awaiting_user" {
				st := StatusBlocked
				if res.Status == "awaiting_user" {
					st = StatusAwaitingUser
				}
				errMsg := firstNonEmpty(res.Error, "blocked by safety engine")
				safetyStopMu.Lock()
				terminalKind = "safety"
				safetyStatus = st
				safetyErr = errMsg
				if res.Status == "awaiting_user" {
					awaitingActionID = res.ActionID
				}
				safetyStopMu.Unlock()
				actionTraces = append(
					actionTraces,
					ActionTrace{
						Seq:       callSeq,
						Op:        op,
						Target:    target,
						OK:        false,
						Status:    res.Status,
						ElapsedMs: callElapsedMs,
						Error:     errMsg,
					},
				)
				return nil, &rpcError{msg: errMsg, status: res.Status, retryable: false}
			}
			if isYieldOrAbortStatus(res.Status, res.Error) {
				errMsg := firstNonEmpty(res.Error, "yielded to user input")
				yieldErr = errMsg
				gateCancelled.Store(true)
				actionTraces = append(
					actionTraces,
					ActionTrace{
						Seq:       callSeq,
						Op:        op,
						Target:    target,
						OK:        false,
						Status:    firstNonEmpty(res.Status, "aborted"),
						ElapsedMs: callElapsedMs,
						Error:     errMsg,
					},
				)
				return nil, &rpcError{msg: errMsg, status: firstNonEmpty(res.Status, "aborted"), retryable: false}
			}
			isDryRun := res.Status == "previewed" || res.Status == "dry_run"
			if isDryRun {
				dryRunSeen.Store(true)
			}
			okOut, _ := out["ok"].(bool)
			exitCode, _ := intFromAny(out["exit_code"])
			noteHostTool(op, isDryRun || (okOut && exitCode == 0), out, "")
			var traceTarget string
			if docID := strArg(out, "doc_id"); docID != "" {
				traceTarget = truncateRunes(fmt.Sprintf("%s exit=%d doc=%s", target, exitCode, docID), 80)
			} else {
				traceTarget = truncateRunes(fmt.Sprintf("%s exit=%d", target, exitCode), 80)
			}
			actionTraces = append(
				actionTraces,
				ActionTrace{
					Seq:       callSeq,
					Op:        op,
					Target:    traceTarget,
					OK:        okOut && exitCode == 0,
					Status:    firstNonEmpty(res.Status, strArg(out, "status"), "ok"),
					ElapsedMs: callElapsedMs,
					Error:     strArg(out, "error"),
				},
			)
			return out, nil

		case "view_file":
			if spec.HostTools == nil || !spec.HostTools.AllowShell {
				return nil, &rpcError{
					msg:       "view_file is not enabled on this host",
					status:    "disabled",
					retryable: false,
				}
			}
			if c.isPrivacyPaused() {
				return nil, &rpcError{
					msg:       "privacy_paused: view_file disabled while privacy is paused",
					status:    "privacy_paused",
					retryable: false,
				}
			}
			tCall := time.Now()
			target := summarizeActionTarget(op, args, protocol.ActionCommand{})
			out, res, err := c.execViewFileRPC(callCtx, args, spec.HostTools)
			callElapsedMs := float64(time.Since(tCall).Microseconds()) / 1000.0
			if err != nil {
				noteHostTool(op, false, nil, err.Error())
				actionTraces = append(
					actionTraces,
					ActionTrace{
						Seq:       callSeq,
						Op:        op,
						Target:    target,
						OK:        false,
						Status:    "error",
						ElapsedMs: callElapsedMs,
						Error:     err.Error(),
					},
				)
				return nil, err
			}
			usedViewFile = true
			hadNonWaitOp = true
			lastHostToolOut = out
			if res.Status == "blocked" || res.Status == "denied" || res.Status == "awaiting_user" {
				st := StatusBlocked
				if res.Status == "awaiting_user" {
					st = StatusAwaitingUser
				}
				errMsg := firstNonEmpty(res.Error, "blocked by safety engine")
				safetyStopMu.Lock()
				terminalKind = "safety"
				safetyStatus = st
				safetyErr = errMsg
				if res.Status == "awaiting_user" {
					awaitingActionID = res.ActionID
				}
				safetyStopMu.Unlock()
				actionTraces = append(
					actionTraces,
					ActionTrace{
						Seq:       callSeq,
						Op:        op,
						Target:    target,
						OK:        false,
						Status:    res.Status,
						ElapsedMs: callElapsedMs,
						Error:     errMsg,
					},
				)
				return nil, &rpcError{msg: errMsg, status: res.Status, retryable: false}
			}
			if isYieldOrAbortStatus(res.Status, res.Error) {
				errMsg := firstNonEmpty(res.Error, "yielded to user input")
				yieldErr = errMsg
				gateCancelled.Store(true)
				actionTraces = append(
					actionTraces,
					ActionTrace{
						Seq:       callSeq,
						Op:        op,
						Target:    target,
						OK:        false,
						Status:    firstNonEmpty(res.Status, "aborted"),
						ElapsedMs: callElapsedMs,
						Error:     errMsg,
					},
				)
				return nil, &rpcError{msg: errMsg, status: firstNonEmpty(res.Status, "aborted"), retryable: false}
			}
			isDryRun := res.Status == "previewed" || res.Status == "dry_run"
			if isDryRun {
				dryRunSeen.Store(true)
			}
			okOut, _ := out["ok"].(bool)
			noteHostTool(op, isDryRun || okOut, out, "")
			actionTraces = append(
				actionTraces,
				ActionTrace{
					Seq:       callSeq,
					Op:        op,
					Target:    target,
					OK:        okOut,
					Status:    firstNonEmpty(res.Status, "ok"),
					ElapsedMs: callElapsedMs,
					Error:     strArg(out, "error"),
				},
			)
			return out, nil

		case "browser_act":
			if spec.HostTools == nil || !spec.HostTools.AllowBrowser || spec.HostTools.BrowserAct == nil {
				return nil, &rpcError{msg: "browser_act is disabled on this task", status: "disabled", retryable: false}
			}
			if c.isPrivacyPaused() {
				return nil, &rpcError{
					msg:       "privacy_paused: browser_act disabled while privacy is paused",
					status:    "privacy_paused",
					retryable: false,
				}
			}
			tCall := time.Now()
			target := summarizeActionTarget(op, args, protocol.ActionCommand{})
			ops, _ := args["ops"].([]any)
			for _, o := range ops {
				if m, ok := o.(map[string]any); ok {
					outline.typedInPage(m)
				}
			}
			out, mutated := spec.HostTools.BrowserAct(callCtx, args)
			guard.rebase()
			callElapsedMs := float64(time.Since(tCall).Microseconds()) / 1000.0
			usedBrowserTools = true
			hadNonWaitOp = true
			lastHostToolOut = out
			blockedOut, _ := out["blocked"].(bool)
			statusStr := strArg(out, "status")
			errStr := strArg(out, "error")
			if statusStr == "unverified_tab" {
				errMsg := firstNonEmpty(errStr, "unable to verify target tab URL")
				noteHostTool(op, false, out, errMsg)
				actionTraces = append(
					actionTraces,
					ActionTrace{
						Seq:       callSeq,
						Op:        op,
						Target:    target,
						OK:        false,
						Status:    statusStr,
						ElapsedMs: callElapsedMs,
						Error:     errMsg,
					},
				)
				return nil, &rpcError{msg: errMsg, status: statusStr, retryable: true}
			}
			if blockedOut || statusStr == "blocked" || statusStr == "denied" || statusStr == "awaiting_user" {
				st := StatusBlocked
				if statusStr == "awaiting_user" {
					st = StatusAwaitingUser
				}
				errMsg := firstNonEmpty(errStr, "browser_act blocked by safety policy")
				safetyStopMu.Lock()
				terminalKind = "safety"
				safetyStatus = st
				safetyErr = errMsg
				safetyStopMu.Unlock()
				actionTraces = append(
					actionTraces,
					ActionTrace{
						Seq:       callSeq,
						Op:        op,
						Target:    target,
						OK:        false,
						Status:    firstNonEmpty(statusStr, "blocked"),
						ElapsedMs: callElapsedMs,
						Error:     errMsg,
					},
				)
				return nil, &rpcError{msg: errMsg, status: firstNonEmpty(statusStr, "blocked"), retryable: false}
			}
			if isYieldOrAbortStatus(statusStr, errStr) {
				errMsg := firstNonEmpty(errStr, "yielded to user input")
				yieldErr = errMsg
				gateCancelled.Store(true)
				actionTraces = append(
					actionTraces,
					ActionTrace{
						Seq:       callSeq,
						Op:        op,
						Target:    target,
						OK:        false,
						Status:    firstNonEmpty(statusStr, "aborted"),
						ElapsedMs: callElapsedMs,
						Error:     errMsg,
					},
				)
				return nil, &rpcError{msg: errMsg, status: firstNonEmpty(statusStr, "aborted"), retryable: false}
			}
			isDryRun := statusStr == "previewed" || statusStr == "dry_run"
			if isDryRun {
				dryRunSeen.Store(true)
			}
			if mutated {
				actionsCount.Add(1)
				mutatedSinceFrame = true
			}
			okOut, _ := out["ok"].(bool)
			noteHostTool(op, isDryRun || okOut, out, "")
			actionTraces = append(
				actionTraces,
				ActionTrace{
					Seq:       callSeq,
					Op:        op,
					Target:    target,
					OK:        okOut,
					Status:    firstNonEmpty(statusStr, "ok"),
					ElapsedMs: callElapsedMs,
					Error:     errStr,
				},
			)
			return out, nil
		}
		hadNonWaitOp = true

		// These coordinates were written before the popup under them was open.
		if op != "wait" {
			if guard.check(callCtx, c, op, args, spec.Goal) {
				safetyStopMu.Lock()
				terminalKind = "menu"
				safetyStopMu.Unlock()
				outline.Steps = append(outline.Steps, "stopped before "+guard.stopped+" because a "+guard.open.Kind+" is now open there")
				return nil, &rpcError{msg: "a " + guard.open.Kind + " opened at that point", status: "menu_open", retryable: false}
			}
		}

		// Surprise Modal Guard: if an unexpected modal appeared after action 1
		// and the script hasn't sensed it yet, stop blind loops before typing into it.
		// Ignore empty-text generic "dialog" layers (e.g. toolbar color pickers/popovers).
		if actionsCount.Load() >= 1 && c.cfg.Desktop != nil {
			snap := c.cfg.Desktop.Snapshot()
			curDialog := strings.TrimSpace(snap.DialogText)
			curLayer := strings.TrimSpace(snap.Layer)
			newDialog := curDialog != "" && curDialog != startDialog && curDialog != observedDialog
			newModalLayer := curDialog == "" && curLayer != "" &&
				!strings.EqualFold(curLayer, startLayer) &&
				!strings.EqualFold(curLayer, observedLayer) &&
				isModalLayer(curLayer)
			if newDialog || newModalLayer {
				// Auto-acknowledge when the script explicitly targets a newly
				// appeared named control inside the panel/dialog it just opened
				// (e.g. click("Song panel"); click("Master Key")). Blind type(),
				// numeric click(x, y), and clicks on pre-existing controls still abort.
				intentionalPanelTarget := false
				if (op == "click" || op == "double_click") && !isModalLayer(curLayer) {
					if target := strings.TrimSpace(
						strArg(args, "target"),
					); target != "" &&
						!strings.HasPrefix(target, "#") {
						if ctrl, ok := c.findControl(target); ok {
							if lbl := strings.ToLower(
								strings.TrimSpace(ctrl.Label),
							); lbl != "" &&
								!startControlLabels[lbl] {
								intentionalPanelTarget = true
							}
						}
					}
				}
				if intentionalPanelTarget {
					noteObservedModal()
				} else {
					desc := curDialog
					if desc == "" {
						desc = curLayer
					}
					msg := fmt.Sprintf("screen_changed: unexpected modal appeared (%s)", desc)
					actionTraces = append(actionTraces, ActionTrace{
						Seq:    callSeq,
						Op:     op,
						Target: summarizeActionTarget(op, args, protocol.ActionCommand{}),
						OK:     false,
						Status: "screen_changed",
						Error:  msg,
					})
					return nil, &rpcError{
						msg:       msg,
						status:    "screen_changed",
						retryable: true,
					}
				}
			}
		}

		n := int(actionsCount.Add(1))
		if callSeq > maxActions {
			err := fmt.Errorf("action budget exceeded (%d/%d actions in one JS block)", callSeq-1, maxActions)
			if len(actionTraces) <= maxActions {
				actionTraces = append(actionTraces, ActionTrace{
					Seq:    callSeq,
					Op:     op,
					Target: summarizeActionTarget(op, args, protocol.ActionCommand{}),
					OK:     false,
					Status: "budget_exceeded",
					Error:  err.Error(),
				})
			}
			return nil, err
		}

		tCall := time.Now()
		cmd, err := c.buildActionCommand(op, args, refs)
		if err != nil {
			target := summarizeActionTarget(op, args, protocol.ActionCommand{})
			actionTraces = append(actionTraces, ActionTrace{
				Seq:       callSeq,
				Op:        op,
				Target:    target,
				OK:        false,
				Status:    "error",
				ElapsedMs: float64(time.Since(tCall).Microseconds()) / 1000.0,
				Error:     err.Error(),
			})
			return nil, err
		}
		if ov := spec.CmdOverrides; ov != nil {
			if ov.FrameID > 0 {
				cmd.FrameID = ov.FrameID
			}
			if ov.SkipVisualVerify {
				cmd.SkipVisualVerify = true
			}
			if ov.SkipDedupe {
				cmd.SkipDedupe = true
			}
			if ov.DialogText != "" {
				cmd.DialogText = ov.DialogText
			}
			if ov.Layer != "" {
				cmd.Layer = ov.Layer
			}
			if ov.TargetLabel != "" {
				if cmd.Args == nil {
					cmd.Args = map[string]any{}
				}
				if _, exists := cmd.Args["label"]; !exists {
					cmd.Args["label"] = ov.TargetLabel
				}
			}
		}
		target := summarizeActionTarget(op, args, cmd)
		if c.cfg.PreAction != nil && (spec.CmdOverrides == nil || !spec.CmdOverrides.SkipPreAction) {
			if err := c.cfg.PreAction(cmd); err != nil {
				actionTraces = append(actionTraces, ActionTrace{
					Seq:       callSeq,
					Op:        op,
					Target:    target,
					OK:        false,
					Status:    "pre_action_blocked",
					ElapsedMs: float64(time.Since(tCall).Microseconds()) / 1000.0,
					Error:     err.Error(),
				})
				return nil, &rpcError{msg: err.Error(), status: "pre_action_blocked", retryable: false}
			}
		}
		clickLabel, ctrl := c.labelBeforeClick(cmd), c.controlAt(cmd) // the control may be gone or renamed once the click has run
		label := ctrl.Label
		outline.typed(cmd, guard.field, c.secureFocus()) // also when it fails halfway
		guard.field = fieldAfter(guard.field, cmd, label, ctrl.Role)
		cmd.SkipRunawayActionCount = n > 1
		if !boolArg(args, "verify") {
			cmd.SkipVisualVerify = true
			cmd.SkipPostActionRetry = true
		}

		if c.cfg.Executor == nil {
			err := errors.New("action executor not configured")
			actionTraces = append(actionTraces, ActionTrace{
				Seq:       callSeq,
				Op:        op,
				Target:    target,
				OK:        false,
				Status:    "error",
				ElapsedMs: float64(time.Since(tCall).Microseconds()) / 1000.0,
				Error:     err.Error(),
			})
			return nil, err
		}

		// Real canvas/app focus settle: Excalidraw/Figma need ~45ms between drag->Return/doubleClick
		// and ~50ms between Return/doubleClick->type_text so the text input mounts before keystrokes fire.
		if !spec.DryRun {
			var settle time.Duration
			if prevOpKind == protocol.ActionDrag &&
				(cmd.Kind == protocol.ActionPressKey || cmd.Kind == protocol.ActionDoubleClick) {
				settle = 45 * time.Millisecond
			} else if cmd.Kind == protocol.ActionTypeText {
				switch prevOpKind {
				case protocol.ActionPressKey, protocol.ActionDoubleClick:
					settle = 50 * time.Millisecond
				case protocol.ActionClick, protocol.ActionTripleClick:
					settle = 20 * time.Millisecond
				}
			}
			if settle > 0 {
				timer := time.NewTimer(settle)
				select {
				case <-timer.C:
				case <-callCtx.Done():
					timer.Stop()
					return nil, callCtx.Err()
				}
			}
		}

		execCtx := callCtx
		var (
			execCancel       context.CancelFunc
			stopWaitPoll     chan struct{}
			wokeForDirective atomic.Bool
		)
		waitMs, _ := cmd.Args["duration_ms"].(int)
		if cmd.Kind == protocol.ActionWait &&
			((waitMs >= 1000 && c.cfg.WakeOnWaitSeq != nil) || c.cfg.Interrupted != nil) {
			execCtx, execCancel = context.WithCancel(callCtx)
			stopWaitPoll = make(chan struct{})
			canWake := waitMs >= 1000 && c.cfg.WakeOnWaitSeq != nil
			go func() {
				tk := time.NewTicker(25 * time.Millisecond)
				defer tk.Stop()
				for {
					select {
					case <-stopWaitPoll:
						return
					case <-execCtx.Done():
						return
					case <-tk.C:
						if c.cfg.Interrupted != nil && c.cfg.Interrupted() {
							gateCancelled.Store(true)
							interruptedByDirective.Store(true)
							execCancel()
							return
						}
						if canWake && shouldWakeLongWait() {
							wokeForDirective.Store(true)
							execCancel()
							return
						}
					}
				}
			}()
		}

		var callEditEpoch uint64
		if c.cfg.Executor != nil {
			callEditEpoch = c.cfg.Executor.UserEditEpoch()
		}
		var res actions.Result
		if n > 1 {
			res = c.cfg.Executor.ExecuteContinuation(execCtx, cmd)
		} else {
			res = c.cfg.Executor.Execute(execCtx, cmd)
		}
		if spec.CmdOverrides != nil {
			resCopy := res
			lastActionResult = &resCopy
		}
		if stopWaitPoll != nil {
			close(stopWaitPoll)
			execCancel()
			if interruptedByDirective.Load() {
				return nil, context.Canceled
			}
			if wokeForDirective.Load() && callCtx.Err() == nil {
				return map[string]any{
					"ok":                 true,
					"status":             "ok",
					"woke_for_directive": true,
					"elapsed_ms":         float64(time.Since(tCall).Microseconds()) / 1000.0,
				}, nil
			}
		}
		callElapsedMs := float64(time.Since(tCall).Microseconds()) / 1000.0
		switch res.Status {
		case "blocked", "denied":
			// Repeated no-effect circuit breaker from Executor carries Verdict == nil:
			// treat it as a recoverable retryable error instead of a safety policy halt.
			if res.Status == "blocked" && res.Verdict == nil &&
				strings.Contains(strings.ToLower(res.Error), "no-effect") {
				errMsg := firstNonEmpty(res.Error, "repeated no-effect action")
				actionTraces = append(actionTraces, ActionTrace{
					Seq:       callSeq,
					Op:        op,
					Target:    target,
					OK:        false,
					Status:    "no_effect",
					ElapsedMs: callElapsedMs,
					Error:     errMsg,
				})
				return nil, &rpcError{msg: errMsg, status: "no_effect", retryable: true}
			}
			safetyStopMu.Lock()
			terminalKind = "safety"
			safetyStatus = StatusBlocked
			safetyErr = firstNonEmpty(res.Error, "blocked by safety engine")
			safetyStopMu.Unlock()
			actionTraces = append(actionTraces, ActionTrace{
				Seq:       callSeq,
				Op:        op,
				Target:    target,
				OK:        false,
				Status:    res.Status,
				ElapsedMs: callElapsedMs,
				Error:     safetyErr,
			})
			return nil, &rpcError{msg: safetyErr, status: res.Status, retryable: false}
		case "awaiting_user":
			safetyStopMu.Lock()
			terminalKind = "safety"
			safetyStatus = StatusAwaitingUser
			safetyErr = firstNonEmpty(res.Error, "awaiting physical user confirmation")
			awaitingActionID = res.ActionID
			safetyStopMu.Unlock()
			actionTraces = append(actionTraces, ActionTrace{
				Seq:       callSeq,
				Op:        op,
				Target:    target,
				OK:        false,
				Status:    res.Status,
				ElapsedMs: callElapsedMs,
				Error:     safetyErr,
			})
			return nil, &rpcError{msg: safetyErr, status: res.Status, retryable: false}
		case "previewed", "dry_run":
			dryRunSeen.Store(true)
		}
		if !res.OK && res.Status != "previewed" && res.Status != "dry_run" {
			// If the per-block JS deadline expired while an in-flight action or
			// multi-segment type_text was paused on a user takeover hold, finish
			// waiting on blockCtx so the block unwinds cleanly as screen_changed
			// instead of killing the worker on a JS timeout.
			if callCtx.Err() != nil && blockCtx.Err() == nil && c.cfg.Executor != nil {
				if c.cfg.Executor.IsUserTakeoverHoldActive() {
					holdErr := c.cfg.Executor.WaitMutationHold(blockCtx)
					callElapsedMs = float64(time.Since(tCall).Microseconds()) / 1000.0
					if errors.Is(holdErr, actions.ErrUserManualEdit) ||
						(holdErr == nil && !spec.DryRun && c.cfg.Executor.UserEditEpoch() != startUserEditEpoch) {
						msg := actions.ErrUserManualEdit.Error()
						actionTraces = append(actionTraces, ActionTrace{
							Seq:       callSeq,
							Op:        op,
							Target:    target,
							OK:        false,
							Status:    "screen_changed",
							ElapsedMs: callElapsedMs,
							Error:     msg,
						})
						return nil, &rpcError{
							msg:          msg,
							status:       "screen_changed",
							retryable:    true,
							userTakeover: true,
						}
					}
					if holdErr != nil {
						gateCancelled.Store(true)
						return nil, holdErr
					}
				} else if !spec.DryRun && c.cfg.Executor.UserEditEpoch() != callEditEpoch {
					msg := actions.ErrUserManualEdit.Error()
					actionTraces = append(actionTraces, ActionTrace{
						Seq:       callSeq,
						Op:        op,
						Target:    target,
						OK:        false,
						Status:    "screen_changed",
						ElapsedMs: callElapsedMs,
						Error:     msg,
					})
					return nil, &rpcError{
						msg:          msg,
						status:       "screen_changed",
						retryable:    true,
						userTakeover: true,
					}
				}
			}
			msg := firstNonEmpty(res.Error, "action failed: "+res.Status)
			retryable := isRetryableActionError(res.Status, msg)
			actionTraces = append(actionTraces, ActionTrace{
				Seq:       callSeq,
				Op:        op,
				Target:    target,
				OK:        false,
				Status:    firstNonEmpty(res.Status, "error"),
				ElapsedMs: callElapsedMs,
				Error:     msg,
			})
			return nil, &rpcError{
				msg:          msg,
				status:       res.Status,
				retryable:    retryable,
				userTakeover: res.Status == "screen_changed" && strings.Contains(msg, actions.ErrUserManualEdit.Error()),
			}
		}

		prevOpKind = cmd.Kind
		if cmd.Kind != protocol.ActionWait {
			unresolvedWaitForChange = false
		}
		if !spec.DryRun && res.Status != "previewed" && res.Status != "dry_run" {
			if cmd.Kind == protocol.ActionWait {
				waitedSinceControlRefresh = true
			} else {
				mutatedSinceFrame = true
			}
			commitFrame := cmd.FrameID
			if c.cfg.FrameSnapshot != nil {
				if curF := c.cfg.FrameSnapshot().FrameID; curF > commitFrame {
					commitFrame = curF
				}
			}
			if commitFrame > 0 {
				c.mu.Lock()
				if c.sessionID == sid && commitFrame > c.lastCommittedFrameID {
					c.lastCommittedFrameID = commitFrame
				}
				c.mu.Unlock()
			}
		}

		outline.add(op, target, label, cmd)
		acted = acted || cmd.Kind != protocol.ActionWait
		if n := len(outline.Steps); guard.on && n > 0 {
			guard.lastOp = outline.Steps[n-1]
		}

		// Record structured per-block telemetry.
		switch cmd.Kind {
		case protocol.ActionClick, protocol.ActionDoubleClick, protocol.ActionTripleClick,
			protocol.ActionRightClick, protocol.ActionHover, protocol.ActionMove:
			if x, okX := intArgOK(cmd.Args, "x"); okX {
				if y, okY := intArgOK(cmd.Args, "y"); okY {
					lastPointerX, lastPointerY, hasPointer = x, y, true
					guard.x, guard.y, guard.pointed = x, y, true
				}
			}
			if cmd.Kind == protocol.ActionTripleClick {
				tripleClicks++
			}
			switch cmd.Kind {
			case protocol.ActionClick, protocol.ActionDoubleClick, protocol.ActionTripleClick:
				clicks = append(clicks, Click{X: lastPointerX, Y: lastPointerY, Label: clickLabel})
			}
		case protocol.ActionDrag:
			drags++
			if x, okX := intArgOK(cmd.Args, "to_x"); okX {
				if y, okY := intArgOK(cmd.Args, "to_y"); okY {
					lastPointerX, lastPointerY, hasPointer = x, y, true
				}
			}
		case protocol.ActionScroll:
			if x, okX := intArgOK(cmd.Args, "x"); okX {
				if y, okY := intArgOK(cmd.Args, "y"); okY {
					lastPointerX, lastPointerY, hasPointer = x, y, true
				}
			}
		case protocol.ActionTypeText:
			txt := strArg(cmd.Args, "text")
			if c.secureFocus() { // the host may have noticed the new focus only now
				outline.Typed[len(outline.Typed)-1].Secure = true
			}
			if strings.TrimSpace(txt) != "" {
				hadTypeOrPaste = true
			}
			if strings.ContainsAny(txt, "\n\r") {
				hadReturn = true
			}
			if isURLText(txt) {
				typedURL = true
			}
		case protocol.ActionPressKey:
			if isReturnKey(strArg(cmd.Args, "key")) {
				hadReturn = true
			}
		case protocol.ActionHotkey:
			keys := stringSliceArg(cmd.Args, "keys")
			for _, k := range keys {
				if isReturnKey(k) {
					hadReturn = true
				}
			}
			if isSaveHotkey(keys) {
				hadSaveHotkey = true
			}
			if isPasteHotkey(keys) {
				hadTypeOrPaste = true
			}
		case protocol.ActionOpenApp:
			hadOpenApp = true
		case protocol.ActionOpenURL:
			hadOpenURL = true
		}
		if res.VisualChange != nil {
			if *res.VisualChange {
				visualChanged = true
			} else {
				hasVisualNoChange = true
			}
		}
		if res.AXStateChanged {
			axChanged = true
		}

		retData := map[string]any{
			"ok":            res.OK,
			"status":        res.Status,
			"visual_change": res.VisualChange,
			"ax_changed":    res.AXStateChanged,
			"hint":          res.Hint,
		}
		actionTraces = append(actionTraces, ActionTrace{
			Seq:       callSeq,
			Op:        op,
			Target:    target,
			OK:        true,
			Status:    firstNonEmpty(res.Status, "ok"),
			ElapsedMs: callElapsedMs,
		})
		return retData, nil
	}

	resp, err := c.worker.Eval(blockCtx, sid, spec.ID, spec.Code, timeout, spec.PersistBindings, storeSnap, onCall)
	// If the worker died in the microsecond window between WorkerGen() and Eval(),
	// ensureStartedLocked respawned a fresh Node subprocess without our session.
	// Reopen and retry once before any side effects occurred.
	if err == nil && !resp.OK && resp.Error == "unknown session" && actionsCount.Load() == 0 && blockCtx.Err() == nil {
		if openErr := c.worker.OpenSession(blockCtx, sid); openErr == nil {
			newGen := c.worker.WorkerGen()
			c.mu.Lock()
			if c.sessionID == sid && newGen != 0 {
				c.openedWorkerGen = newGen
			}
			c.mu.Unlock()
			resp, err = c.worker.Eval(
				blockCtx,
				sid,
				spec.ID,
				spec.Code,
				timeout,
				spec.PersistBindings,
				storeSnap,
				onCall,
			)
		}
	}
	wasCancelled := errors.Is(blockCtx.Err(), context.Canceled)
	cancel()
	if resp.HostBudgetExceeded && !hostToolFailed {
		// The refused call never reached noteHostTool; count it as the last failure.
		hostToolFailed = true
		anyHostToolFailed = true
		hostFailure = &HostToolFailure{
			Op:    "host_tool",
			Error: "time budget for this run_js block was used up before the last host call ran",
		}
	}

	if resp.Killed {
		c.mu.Lock()
		if c.sessionID == sid {
			c.openedWorkerGen = 0
		}
		c.mu.Unlock()
	}

	if !spec.DryRun && !wasCancelled && !resp.TimedOut {
		if mutatedSinceFrame {
			requestFreshFrame(context.Background())
		} else if waitedSinceControlRefresh {
			refreshFrameForClassify(context.Background())
		}
	}

	elapsed := time.Since(t0)
	vmOverhead := elapsed - resp.HostCallTime
	if vmOverhead < 0 {
		vmOverhead = 0
	}

	status := StatusDone
	ok := resp.OK && err == nil
	errMsg := resp.Error
	if errMsg == "" && err != nil {
		errMsg = err.Error()
	}
	errorKind := ""
	blocked := false

	safetyStopMu.Lock()
	tKind := terminalKind
	sStatus := safetyStatus
	sErr := safetyErr
	sActionID := awaitingActionID
	tAskQ := askQuestion
	tInfReason := infeasibleReason
	safetyStopMu.Unlock()

	c.mu.Lock()
	cancelReason := entry.cancelReason
	c.mu.Unlock()

	var (
		resAskUser    bool
		resInfeasible bool
	)
	switch {
	case tKind == "safety" && sStatus != "":
		status = sStatus
		ok = false
		blocked = true
		errorKind = "safety"
		errMsg = sErr
	case gateCancelled.Load() || (wasCancelled && !resp.TimedOut):
		status = StatusCancelled
		ok = false
		errorKind = "cancelled"
		if cancelReason != "" {
			errMsg = cancelReason
		} else if yieldErr != "" {
			errMsg = yieldErr
		}
	case tKind == "ask":
		status = StatusDone
		ok = true
		blocked = false
		errorKind = ""
		errMsg = ""
		resAskUser = true
	case tKind == "infeasible":
		status = StatusDone
		ok = true
		blocked = false
		errorKind = ""
		errMsg = ""
		resInfeasible = true
	case tKind == "menu" && spec.Producer == ProducerPlanner:
		// Not a failure: the actions so far worked and the planner continues from the open menu.
		ok = true
		errMsg = ""
	case resp.TimedOut:
		status = StatusTimeout
		ok = false
		errorKind = "timeout"
		errMsg = fmt.Sprintf("js block timed out after %s", timeout)
	case !ok:
		status = StatusFailed
		errorKind = classifyFailureErrorKind(err, errMsg)
	case dryRunSeen.Load():
		status = StatusDryRun
	}

	// Commit staged store writes transactionally ONLY on StatusDone with ok==true
	// and when privacy is not paused (checked BEFORE c.mu).
	privacyPaused := c.isPrivacyPaused()
	if ok && status == StatusDone && resp.StoreWrites != nil && !privacyPaused {
		c.mu.Lock()
		var commitErr error
		if c.sessionID == sid && !c.closed {
			commitErr = c.commitStoreWritesLocked(resp.StoreWrites)
		}
		c.mu.Unlock()
		if commitErr != nil {
			status = StatusFailed
			ok = false
			errorKind = "script"
			errMsg = commitErr.Error()
		}
	}

	acts := int(actionsCount.Load())
	if acts > maxActions {
		acts = maxActions
	}
	c.mu.Lock()
	var storeKeys []string
	if c.sessionID == sid {
		c.totalActions += acts
		storeKeys = c.scrubStoreKeysLocked()
	}
	c.mu.Unlock()

	finalState := c.currentScreenState()
	if startState.Hash != "" && finalState.Hash != "" && startState.Hash != finalState.Hash {
		visualChanged = true
	}
	rawResult := resp.Result
	usedAnyHostTool := usedRunShell || usedViewFile || usedRecallDoc || usedBrowserTools
	if rawResult == nil && lastHostToolOut != nil {
		// Round-trip through JSON so typed slices (DOM items, tabs) become plain
		// values that scrubAny can walk.
		if raw, mErr := json.Marshal(lastHostToolOut); mErr == nil {
			var plain any
			if json.Unmarshal(raw, &plain) == nil {
				rawResult = plain
			}
		}
		if rawResult == nil {
			rawResult = lastHostToolOut
		}
	}
	resultLimit := maxResultJSONBytes
	if usedAnyHostTool {
		resultLimit = hostToolResultJSONBytes
	}
	scrubbedResult := scrubAny(rawResult)
	clampedResult, resultTruncated := clampResultValueWithLimit(scrubbedResult, resultLimit)
	if resultTruncated {
		clampedResult = scrubAny(clampedResult)
	}
	var modelResult any
	if usedAnyHostTool && rawResult != nil {
		var modelTrunc bool
		modelResult, modelTrunc = clampResultValueWithLimit(rawResult, resultLimit)
		if modelTrunc {
			resultTruncated = true
		}
	}

	var (
		modelLogs  []string
		modelSteps []StepTrace
	)
	if usedAnyHostTool {
		modelLogs = append([]string(nil), resp.Logs...)
		modelSteps = append([]StepTrace(nil), resp.Steps...)
	}

	menuOpen := guard.menuOpen(c)
	c.mu.Lock()
	if c.sessionID == sid {
		c.guard = guard
	}
	c.mu.Unlock()
	outline.Recorded = hasNoteLine(spec.Code) || (resp.StoreWrites != nil && len(resp.StoreWrites.Set) > 0)
	br := BlockResult{
		ID:                     spec.ID,
		Producer:               spec.Producer,
		Title:                  recorder.ScrubSecrets(spec.Title),
		Code:                   recorder.ScrubSecrets(spec.Code),
		Revision:               rev,
		Status:                 status,
		OK:                     ok,
		Done:                   resp.Done && menuOpen == nil,
		InterruptedByDirective: interruptedByDirective.Load(),
		Summary:                recorder.ScrubSecrets(resp.Summary),
		Blocked:                blocked,
		Result:                 clampedResult,
		Error:                  recorder.ScrubSecrets(errMsg),
		ErrorKind:              errorKind,
		AwaitingActionID:       sActionID,
		ActionsExecuted:        acts,
		ActionTraces:           scrubActionTraces(actionTraces),
		PendingCommentLines:    countCommentLines(spec.Code),
		RefShifts:              refs.shifts,
		Steps:                  scrubSteps(resp.Steps),
		Logs:                   scrubLogs(resp.Logs),
		Spoken:                 scrubLogs(spoken),
		AskUser:                resAskUser,
		AskQuestion:            tAskQ,
		Infeasible:             resInfeasible,
		InfeasibleReason:       tInfReason,
		ElapsedMs:              float64(elapsed.Microseconds()) / 1000.0,
		VMOverheadMs:           float64(vmOverhead.Microseconds()) / 1000.0,
		FinalState:             finalState,

		LastPointerX:            lastPointerX,
		LastPointerY:            lastPointerY,
		HasPointer:              hasPointer,
		Clicks:                  clicks,
		VisualChanged:           visualChanged,
		HasVisualNoChange:       hasVisualNoChange,
		AXChanged:               axChanged,
		Drags:                   drags,
		TripleClicks:            tripleClicks,
		HadReturn:               hadReturn,
		HadTypeOrPaste:          hadTypeOrPaste,
		HadSaveHotkey:           hadSaveHotkey,
		HadOpenApp:              hadOpenApp,
		HadOpenURL:              hadOpenURL,
		TypedURL:                typedURL,
		HadSensing:              hadSensing,
		UnresolvedWaitForChange: ok && unresolvedWaitForChange,
		ResultTruncated:         resultTruncated,
		LogsTruncated:           resp.LogsTruncated,
		StoreKeys:               storeKeys,
		UsedRunShell:            usedRunShell,
		UsedViewFile:            usedViewFile,
		UsedRecallDoc:           usedRecallDoc,
		UsedBrowserTools:        usedBrowserTools,
		HadRichOutput:           hadRichOutput,
		HadWaitSeconds:          hadWaitSeconds,
		WaitOnlyBlock: hadWaitSeconds && !hadNonWaitOp && !hadSensing && acts == 0 && len(spoken) == 0 && !resAskUser &&
			!resInfeasible,
		HostToolFailed:     hostToolFailed,
		HadHostToolFailure: anyHostToolFailed,
		HostToolFailure:    hostFailure,
		ModelResult:        modelResult,
		ModelLogs:          modelLogs,
		ModelSteps:         modelSteps,
		LastActionResult:   lastActionResult,
		Outline:            outline,
		MenuOpen:           menuOpen,
	}
	c.finishBlock(entry, sid, startHeadEpoch, clearedCanvas, privacyPaused, br)
}

func isHeadAuthor(spec BlockSpec) bool {
	if spec.NonExecutable {
		return false
	}
	if strings.HasPrefix(spec.Title, "uncomment:") {
		return true
	}
	switch spec.Producer {
	case ProducerPlanner, ProducerLiveActor, ProducerAdvisor:
		return true
	default:
		return false
	}
}

func (c *Canvas) isRunnableLowRiskStageLocked(st CommentedStage) bool {
	return st.SlotID != "" &&
		strings.EqualFold(st.Risk, "low") &&
		!st.Withheld &&
		!st.Uncommented &&
		st.RunsExecuted < st.MaxRuns &&
		c.stageEligibleLocked(st)
}

func (c *Canvas) hasEligiblePendingLowRiskStageLocked() bool {
	for _, st := range c.head.stages {
		if c.isRunnableLowRiskStageLocked(st) {
			return true
		}
	}
	return false
}

func hasMutatingNonWaitActionTrace(traces []ActionTrace) bool {
	for _, tr := range traces {
		if tr.Op != "wait" && isMutatingOp(tr.Op) {
			return true
		}
	}
	return false
}

func (c *Canvas) finishBlock(
	entry *blockEntry,
	sid string,
	startHeadEpoch int64,
	clearedCanvas, privacyPaused bool,
	res BlockResult,
) {
	c.mu.Lock()
	entry.status = res.Status
	entry.result = res
	entry.cancelFunc = nil
	if c.running == entry {
		c.running = nil
	}
	if c.activeExec == entry {
		c.activeExec = nil
	}
	if c.sessionID == sid && !c.closed && c.headEpoch == startHeadEpoch {
		if !clearedCanvas && strings.HasPrefix(entry.spec.Title, "uncomment:") {
			stageName := strings.TrimPrefix(entry.spec.Title, "uncomment:")
			codeHash := stageCodeHash(entry.spec.Code)
			for i := range c.head.stages {
				if c.head.stages[i].Name == stageName && c.head.stages[i].CodeHash == codeHash {
					st := &c.head.stages[i]
					if (res.OK && res.Status == StatusDone) ||
						(res.Status == StatusCancelled && hasMutatingNonWaitActionTrace(res.ActionTraces)) {
						// Always consume a run once the stage completed or mutated desktop
						// state, even if Cancel/CancelAll arrived during post-eval frame refresh.
						st.RunsExecuted++
						st.UncommentedBy = res.Producer
						st.ExecBlockID = res.ID
						maxRuns := st.MaxRuns
						if maxRuns <= 0 {
							maxRuns = defaultStageMaxRuns
						}
						st.Uncommented = st.RunsExecuted >= maxRuns
					} else if res.Status == StatusAwaitingUser {
						st.Withheld = true
					} else if res.Status == StatusFailed || res.Status == StatusBlocked || res.Status == StatusTimeout {
						st.FailureCount++
						if res.ActionsExecuted > 0 || len(res.ActionTraces) > 0 || st.FailureCount >= 2 {
							st.Withheld = true
						}
					}
					break
				}
			}
		}
		if entry.cancelReason == "" {
			priorPlan := c.head.plan
			priorPlanGoal := c.head.planGoal
			priorGoal := c.head.goal
			wrotePlan := false
			if res.OK && res.Status == StatusDone && !privacyPaused && isHeadAuthor(entry.spec) {
				headSpec := entry.spec
				if res.MenuOpen != nil {
					headSpec.Code = dropHeadProgress(headSpec.Code)
				}
				wrotePlan = c.applyHeadGrammarLocked(headSpec, clearedCanvas)
			}
			// Retire finished plans once all checklist items are checked off, or
			// when the block called done() with no unchecked checklist items, no
			// armed runnable [risk=low] stages, and no unresolved waitForChange.
			if !privacyPaused && c.head.plan != "" {
				hasPendingStage := c.hasEligiblePendingLowRiskStageLocked()
				watchMode, _, _ := ParsePlanWatchSpec(c.head.plan)
				standingWatch := watchMode != ""
				if res.OK && res.Status == StatusDone && !standingWatch {
					specGoal := strings.TrimSpace(entry.spec.Goal)
					_, _, priorCleanPlan := ParsePlanWatchSpec(priorPlan)
					sameGoal := goalsCompatible(priorPlan, specGoal) ||
						goalsCompatible(priorCleanPlan, specGoal) ||
						goalsCompatible(priorPlanGoal, specGoal) ||
						goalsCompatible(priorGoal, specGoal)
					differentGoal := !strings.HasPrefix(entry.spec.Title, "uncomment:") &&
						specGoal != "" && !wrotePlan && !sameGoal
					if differentGoal && !hasPendingStage {
						c.head.planDone = true
						c.head.items = nil
						c.clearPlanLocked()
					}
				}
				if c.head.plan != "" && res.OK && res.Status == StatusDone && !standingWatch {
					allItemsChecked := len(c.head.items) > 0
					hasUncheckedItems := false
					for _, it := range c.head.items {
						if !it.Done {
							allItemsChecked = false
							hasUncheckedItems = true
							break
						}
					}
					if allItemsChecked ||
						(res.Done && !res.HostToolFailed && !hasUncheckedItems && !res.UnresolvedWaitForChange) {
						c.head.planDone = true
					}
				}
				if c.head.plan != "" && c.head.planDone && !hasPendingStage && !res.UnresolvedWaitForChange {
					c.clearPlanLocked()
				}
			}
		}
	}
	close(entry.doneCh)
	c.mu.Unlock()

	c.emit(Event{
		Kind:      "completed",
		BlockID:   res.ID,
		Producer:  res.Producer,
		Status:    res.Status,
		Timestamp: time.Now(),
	})
}

func isUserOutputOp(op string) bool {
	switch op {
	case "say", "ask", "draw", "infeasible", "clear_canvas":
		return true
	default:
		return false
	}
}

func isMutatingOp(op string) bool {
	switch op {
	case "state", "controls", "find", "classify", "sleep_local", "step_checkpoint",
		"wait_for_change", "wait_stable", "wait_until", "wait_seconds",
		"recall_doc", "browser_inspect",
		"say", "ask", "draw", "infeasible", "clear_canvas":
		return false
	default:
		return true
	}
}

func (c *Canvas) currentScreenState() ScreenState {
	st := ScreenState{
		Platform: runtime.GOOS,
		ModKey:   "ctrl",
	}
	if runtime.GOOS == "darwin" {
		st.ModKey = "cmd"
	}
	if c.cfg.Desktop != nil {
		snap := c.cfg.Desktop.Snapshot()
		st.App = snap.FocusedApp
		st.Window = snap.FocusedWindow
		st.AXRole = snap.AXRole
		st.TargetLabel = snap.TargetLabel
		st.DialogText = snap.DialogText
		st.Layer = snap.Layer
		st.SecureInput = snap.SecureInput
		st.FrameID = snap.FrameID
		st.Width = snap.Width
		st.Height = snap.Height
	}
	if c.cfg.FrameSnapshot != nil {
		f := c.cfg.FrameSnapshot()
		if f.FrameID > 0 {
			st.FrameID = f.FrameID
		}
		if f.Hash != 0 {
			st.Hash = fmt.Sprintf("%016x", f.Hash)
		}
		if f.Width > 0 {
			st.Width = f.Width
		}
		if f.Height > 0 {
			st.Height = f.Height
		}
	}
	return st
}

func (c *Canvas) listControls(filter string) []ControlView {
	if c.cfg.Desktop == nil {
		return []ControlView{}
	}
	return controlViews(c.cfg.Desktop.Controls(), filter)
}

func controlViews(raw []desktop.Control, filter string) []ControlView {
	want := strings.ToLower(strings.TrimSpace(filter))
	out := make([]ControlView, 0, len(raw))
	for i, ctrl := range raw {
		id := ctrl.ID
		if id <= 0 {
			id = i + 1
		}
		if want != "" {
			if !strings.Contains(strings.ToLower(ctrl.Label), want) &&
				!strings.Contains(strings.ToLower(ctrl.Role), want) {
				continue
			}
		}
		out = append(out, ControlView{
			ID:    id,
			Ref:   "#" + strconv.Itoa(id),
			Label: ctrl.Label,
			Role:  ctrl.Role,
			X:     ctrl.X,
			Y:     ctrl.Y,
			W:     ctrl.W,
			H:     ctrl.H,
			Layer: ctrl.Layer,
		})
	}
	return out
}

func (c *Canvas) findControl(query string) (ControlView, bool) {
	if c.cfg.Desktop == nil {
		return ControlView{}, false
	}
	q := strings.TrimSpace(query)
	if q == "" {
		return ControlView{}, false
	}
	if strings.HasPrefix(q, "#") {
		if n, err := strconv.Atoi(strings.TrimPrefix(q, "#")); err == nil && n > 0 {
			if ctrl, ok := c.cfg.Desktop.LookupByRef(n); ok {
				return toControlView(ctrl), true
			}
		}
		return ControlView{}, false
	}
	if ctrl, ok := c.cfg.Desktop.LookupByLabel(q); ok {
		return toControlView(ctrl), true
	}
	// Fallback: first case-insensitive substring match when multiple controls share a prefix.
	list := c.listControls(q)
	if len(list) > 0 {
		return list[0], true
	}
	return ControlView{}, false
}

func toControlView(ctrl desktop.Control) ControlView {
	return ControlView{
		ID:    ctrl.ID,
		Ref:   "#" + strconv.Itoa(ctrl.ID),
		Label: ctrl.Label,
		Role:  ctrl.Role,
		X:     ctrl.X,
		Y:     ctrl.Y,
		W:     ctrl.W,
		H:     ctrl.H,
		Layer: ctrl.Layer,
	}
}

// ScreenMark is what waitForChange compares.
type ScreenMark struct {
	frameID                             int64
	hash, window, app, dialog, controls string
}

// MarkScreen returns the screen as it is now.
func (c *Canvas) MarkScreen() ScreenMark {
	st := c.currentScreenState()
	m := ScreenMark{frameID: st.FrameID, hash: st.Hash, window: st.Window, app: st.App, dialog: st.DialogText}
	if c.cfg.Desktop != nil {
		m.controls = c.cfg.Desktop.DecisionControlsSummary()
	}
	return m
}

func (m ScreenMark) differs(base ScreenMark) bool {
	return (m.hash != "" && m.hash != base.hash) ||
		(m.frameID > base.frameID && m.hash == "") ||
		m.window != base.window || m.app != base.app || m.dialog != base.dialog || m.controls != base.controls
}

func (c *Canvas) waitForScreenChange(
	ctx context.Context,
	base ScreenMark,
	timeoutMs int,
	shouldWake func() bool,
) (map[string]any, error) {
	if timeoutMs <= 0 {
		timeoutMs = 2000
	}
	if timeoutMs > 10000 {
		timeoutMs = 10000
	}
	canWake := timeoutMs >= 1000 && shouldWake != nil
	t0 := time.Now()
	deadline := t0.Add(time.Duration(timeoutMs) * time.Millisecond)
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		cur := c.MarkScreen()
		if cur.differs(base) {
			return map[string]any{
				"changed":    true,
				"frame_id":   cur.frameID,
				"hash":       cur.hash,
				"elapsed_ms": float64(time.Since(t0).Microseconds()) / 1000.0,
			}, nil
		}
		if time.Now().After(deadline) {
			return map[string]any{
				"changed":    false,
				"frame_id":   cur.frameID,
				"hash":       cur.hash,
				"elapsed_ms": float64(time.Since(t0).Microseconds()) / 1000.0,
			}, nil
		}
		if c.cfg.Interrupted != nil && c.cfg.Interrupted() {
			return nil, errCanvasDirectiveInterrupt
		}
		if canWake && shouldWake() {
			return map[string]any{
				"changed":            false,
				"woke_for_directive": true,
				"frame_id":           cur.frameID,
				"hash":               cur.hash,
				"elapsed_ms":         float64(time.Since(t0).Microseconds()) / 1000.0,
			}, nil
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func (c *Canvas) buildActionCommand(op string, args map[string]any, refs *blockRefs) (protocol.ActionCommand, error) {
	var frameID int64
	if c.cfg.FrameSnapshot != nil {
		frameID = c.cfg.FrameSnapshot().FrameID
	}
	resolvePoint := func(m map[string]any) (int, int, string, error) {
		if target := strArg(m, "target"); target != "" {
			ctrl, err := refs.find(target)
			if err != nil {
				return 0, 0, "", err
			}
			return ctrl.X, ctrl.Y, ctrl.Label, nil
		}
		x, okX := intArgOK(m, "x")
		y, okY := intArgOK(m, "y")
		if !okX || !okY {
			return 0, 0, "", fmt.Errorf("%s requires (x, y) or target label/#ref", op)
		}
		return clampCoord(x), clampCoord(y), "", nil
	}

	switch op {
	case "click", "double_click", "triple_click", "right_click", "hover", "move":
		x, y, lbl, err := resolvePoint(args)
		if err != nil {
			return protocol.ActionCommand{}, err
		}
		cmdArgs := map[string]any{"x": x, "y": y}
		if lbl != "" {
			cmdArgs["target_label"] = lbl
		}
		return protocol.ActionCommand{Kind: protocol.ActionKind(op), FrameID: frameID, Args: cmdArgs}, nil
	case "drag":
		var x1, y1, x2, y2 int
		var err error
		if fromMap, ok := args["from"].(map[string]any); ok {
			x1, y1, _, err = resolvePoint(fromMap)
			if err != nil {
				return protocol.ActionCommand{}, fmt.Errorf("drag source: %w", err)
			}
		} else {
			var okX, okY bool
			x1, okX = intArgOK(args, "x")
			if !okX {
				x1, okX = intArgOK(args, "from_x")
			}
			y1, okY = intArgOK(args, "y")
			if !okY {
				y1, okY = intArgOK(args, "from_y")
			}
			if !okX || !okY {
				return protocol.ActionCommand{}, errors.New("drag requires source coordinates (x, y) or source control")
			}
			x1, y1 = clampCoord(x1), clampCoord(y1)
		}
		if toMap, ok := args["to"].(map[string]any); ok {
			x2, y2, _, err = resolvePoint(toMap)
			if err != nil {
				return protocol.ActionCommand{}, fmt.Errorf("drag destination: %w", err)
			}
		} else {
			var okX, okY bool
			x2, okX = intArgOK(args, "to_x")
			if !okX {
				x2, okX = intArgOK(args, "x2")
			}
			y2, okY = intArgOK(args, "to_y")
			if !okY {
				y2, okY = intArgOK(args, "y2")
			}
			if !okX || !okY {
				return protocol.ActionCommand{}, errors.New(
					"drag requires destination coordinates (to_x, to_y) or destination control",
				)
			}
			x2, y2 = clampCoord(x2), clampCoord(y2)
		}
		if rawPts, hasPts := args["points"]; hasPts && rawPts != nil {
			pts, err := parseDragPathPoints(rawPts)
			if err != nil {
				return protocol.ActionCommand{}, err
			}
			// Always derive start/end from validated waypoints so mismatched sandbox
			// payloads can never bypass safety/hard-deny checks at (x, y).
			last := pts[len(pts)-1]
			return protocol.ActionCommand{
				Kind:    protocol.ActionDrag,
				FrameID: frameID,
				Args: map[string]any{
					"x":      pts[0][0],
					"y":      pts[0][1],
					"to_x":   last[0],
					"to_y":   last[1],
					"points": pts,
				},
			}, nil
		}
		return protocol.ActionCommand{
			Kind:    protocol.ActionDrag,
			FrameID: frameID,
			Args: map[string]any{
				"x":    x1,
				"y":    y1,
				"to_x": x2,
				"to_y": y2,
			},
		}, nil
	case "scroll":
		dx, okDX := intArgOK(args, "dx")
		if !okDX {
			dx = intArg(args, "delta_x")
		}
		dy, okDY := intArgOK(args, "dy")
		if !okDY {
			dy = intArg(args, "delta_y")
		}
		cmdArgs := map[string]any{
			"dx":      dx,
			"dy":      dy,
			"delta_x": dx,
			"delta_y": dy,
		}
		if x, ok := intArgOK(args, "x"); ok {
			cmdArgs["x"] = clampCoord(x)
		}
		if y, ok := intArgOK(args, "y"); ok {
			cmdArgs["y"] = clampCoord(y)
		}
		return protocol.ActionCommand{Kind: protocol.ActionScroll, FrameID: frameID, Args: cmdArgs}, nil
	case "type_text":
		return protocol.ActionCommand{
			Kind:    protocol.ActionTypeText,
			FrameID: frameID,
			Args:    map[string]any{"text": strArg(args, "text")},
		}, nil
	case "press_key":
		key := strings.TrimSpace(strArg(args, "key"))
		if key == "" {
			return protocol.ActionCommand{}, errors.New("press requires non-empty key")
		}
		return protocol.ActionCommand{
			Kind:    protocol.ActionPressKey,
			FrameID: frameID,
			Args:    map[string]any{"key": key},
		}, nil
	case "hotkey":
		raw, _ := args["keys"].([]any)
		keys := make([]string, 0, len(raw))
		for _, v := range raw {
			if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
				keys = append(keys, strings.TrimSpace(s))
			}
		}
		if len(keys) == 0 {
			return protocol.ActionCommand{}, errors.New("hotkey requires at least one key")
		}
		return protocol.ActionCommand{
			Kind:    protocol.ActionHotkey,
			FrameID: frameID,
			Args:    map[string]any{"keys": keys},
		}, nil
	case "wait":
		ms := intArg(args, "duration_ms")
		if ms < 0 {
			ms = 0
		}
		if ms > 5000 {
			ms = 5000
		}
		return protocol.ActionCommand{
			Kind:    protocol.ActionWait,
			FrameID: frameID,
			Args:    map[string]any{"duration_ms": ms},
		}, nil
	case "open_app":
		app := strings.TrimSpace(strArg(args, "app"))
		if app == "" {
			return protocol.ActionCommand{}, errors.New("openApp requires non-empty app name")
		}
		return protocol.ActionCommand{
			Kind:    protocol.ActionOpenApp,
			FrameID: frameID,
			Args:    map[string]any{"app": app},
		}, nil
	case "open_url":
		u := strings.TrimSpace(strArg(args, "url"))
		if u == "" {
			return protocol.ActionCommand{}, errors.New("openUrl requires non-empty url")
		}
		return protocol.ActionCommand{
			Kind:    protocol.ActionOpenURL,
			FrameID: frameID,
			Args:    map[string]any{"url": u},
		}, nil
	case "capture_clip":
		kind := strings.TrimSpace(strArg(args, "kind"))
		if kind == "" {
			kind = "screenshot"
		}
		return protocol.ActionCommand{
			Kind:    protocol.ActionCaptureClip,
			FrameID: frameID,
			Args:    map[string]any{"kind": kind},
		}, nil
	default:
		return protocol.ActionCommand{}, fmt.Errorf("unsupported js screen op %q", op)
	}
}

// RenderDocument renders the persistent Canvas head first, then recent history
// across six priority tiers, dropping whole lines from Tier 6 up so `// PLAN:`
// and open `// [ ]` items are preserved under tight character budgets.
func (c *Canvas) RenderDocument(maxChars int) string {
	if c.isPrivacyPaused() {
		return ""
	}
	if maxChars <= 0 {
		maxChars = 4096
	}

	c.mu.Lock()
	var tiers [6][]string

	// Tier 1: Plan and open checklist items.
	if c.head.plan != "" {
		tiers[0] = append(tiers[0], "// PLAN: "+recorder.ScrubSecrets(c.head.plan))
	}
	for _, it := range c.head.items {
		if !it.Done {
			if it.ID != "" {
				tiers[0] = append(tiers[0], fmt.Sprintf("// [ ] #%s %s", it.ID, recorder.ScrubSecrets(it.Text)))
			} else {
				tiers[0] = append(tiers[0], "// [ ] "+recorder.ScrubSecrets(it.Text))
			}
		}
	}

	// Tier 2: Items Decision auto-ticked, with text so Helium can verify or reopen.
	for _, it := range c.head.items {
		if it.Done && it.AutoTicked {
			if it.ID != "" {
				tiers[1] = append(tiers[1], fmt.Sprintf("// [x] #%s %s (auto)", it.ID, recorder.ScrubSecrets(it.Text)))
			} else {
				tiers[1] = append(tiers[1], fmt.Sprintf("// [x] %s (auto)", recorder.ScrubSecrets(it.Text)))
			}
		}
	}

	// Tier 3: User steering notes, cross-turn verified notes (newest first so
	// tight-budget truncation drops oldest notes first, capped at 500B so notes
	// never crowd out Tiers 4-6), and ignored obstacle labels.
	for _, note := range c.head.userNotes {
		tiers[2] = append(tiers[2], "// [user]: "+recorder.ScrubSecrets(note))
	}
	const maxRenderedNoteBytes = 500
	noteBytes := 0
	for i := len(c.head.notes) - 1; i >= 0; i-- {
		line := "// NOTE: " + recorder.ScrubSecrets(c.head.notes[i])
		addLen := len(line)
		if noteBytes > 0 {
			addLen++
		}
		if noteBytes > 0 && noteBytes+addLen > maxRenderedNoteBytes {
			break
		}
		tiers[2] = append(tiers[2], line)
		noteBytes += addLen
	}
	for _, ign := range c.head.ignores {
		tiers[2] = append(tiers[2], fmt.Sprintf("// @ignore: %q", recorder.ScrubSecrets(ign)))
	}

	// Tier 4: Stage names with run counts.
	if len(c.head.stages) > 0 {
		parts := make([]string, 0, len(c.head.stages))
		for _, st := range c.head.stages {
			if !c.stageEligibleLocked(st) {
				continue
			}
			maxRuns := st.MaxRuns
			if maxRuns <= 0 {
				maxRuns = defaultStageMaxRuns
			}
			parts = append(parts, fmt.Sprintf("%s %d/%d", recorder.ScrubSecrets(st.Name), st.RunsExecuted, maxRuns))
		}
		if len(parts) > 0 {
			tiers[3] = append(tiers[3], "// stages: "+strings.Join(parts, ", "))
		}
	}

	// Tier 5: Store keys with byte sizes and items Helium ticked.
	if len(c.store) > 0 {
		keys := make([]string, 0, len(c.store))
		for k := range c.store {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, 0, len(keys))
		inlineBudget := 300
		for _, k := range keys {
			raw, _ := json.Marshal(c.store[k])
			if len(raw) <= min(60, inlineBudget) && !hasSensitiveStoreKey(k, c.store[k]) {
				inlineBudget -= len(raw)
				parts = append(
					parts,
					fmt.Sprintf("%s=%s", recorder.ScrubSecrets(k), recorder.ScrubSecrets(string(raw))),
				)
			} else {
				parts = append(parts, fmt.Sprintf("%s %dB", recorder.ScrubSecrets(k), len(raw)))
			}
		}
		tiers[4] = append(tiers[4], "// store: "+strings.Join(parts, ", "))
	}
	var manualTicked []string
	for _, it := range c.head.items {
		if it.Done && !it.AutoTicked {
			if it.ID != "" {
				manualTicked = append(manualTicked, "#"+it.ID)
			} else {
				manualTicked = append(manualTicked, recorder.ScrubSecrets(it.Text))
			}
		}
	}
	if len(manualTicked) > 0 {
		tiers[4] = append(tiers[4], "// [x] "+strings.Join(manualTicked, " "))
	}

	// Tier 6: Last three blocks (one line each; spoken lines, visual critic notes,
	// and code only for failed blocks).
	start := 0
	if len(c.blocks) > 3 {
		start = len(c.blocks) - 3
	}
	for _, entry := range c.blocks[start:] {
		blk := entry.result
		stLabel := string(blk.Status)
		if blk.OK && blk.Status == StatusDone {
			stLabel = "ok"
		}
		line := fmt.Sprintf("// last: %s %s %d actions", blk.ID, stLabel, blk.ActionsExecuted)
		if blk.Title != "" {
			line += " (" + recorder.ScrubSecrets(blk.Title) + ")"
		}
		tiers[5] = append(tiers[5], line)
		if entry.spec.NonExecutable && entry.spec.Producer != ProducerUserAppend {
			remaining := 240
			for _, cl := range strings.Split(recorder.ScrubSecrets(blk.Code), "\n") {
				trimmed := strings.TrimSpace(cl)
				if trimmed == "" {
					continue
				}
				if remaining <= 0 {
					break
				}
				if len(trimmed) > remaining {
					trimmed = headRuneSafe(trimmed, remaining)
				}
				if trimmed == "" {
					break
				}
				tiers[5] = append(tiers[5], trimmed)
				remaining -= len(trimmed)
				if remaining > 0 {
					remaining--
				}
			}
		}
		for _, s := range blk.Spoken {
			tiers[5] = append(tiers[5], "// [say]: "+recorder.ScrubSecrets(s))
		}
		for _, note := range blk.Annotations {
			tiers[5] = append(tiers[5], "// [VISUAL CRITIC]: "+recorder.ScrubSecrets(note))
		}
		if !blk.OK && blk.Status != StatusQueued && blk.Status != StatusRunning {
			if blk.Error != "" {
				tiers[5] = append(tiers[5], "// ERROR: "+recorder.ScrubSecrets(blk.Error))
			}
			// Never replay code from blocks canceled by SecureInput or blocked by
			// safety/hard-deny rules (may contain typed passwords or card numbers).
			if blk.Error != "secure_input" && blk.ErrorKind != "safety" {
				for _, cl := range strings.Split(recorder.ScrubSecrets(blk.Code), "\n") {
					if strings.TrimSpace(cl) != "" {
						tiers[5] = append(tiers[5], cl)
					}
				}
			}
		}
	}
	c.mu.Unlock()

	joinTiers := func() string {
		var all []string
		for t := 0; t < len(tiers); t++ {
			all = append(all, tiers[t]...)
		}
		return strings.Join(all, "\n")
	}

	var firstLine string
	for t := 0; t < len(tiers) && firstLine == ""; t++ {
		if len(tiers[t]) > 0 {
			firstLine = tiers[t][0]
		}
	}

	doc := recorder.ScrubSecrets(joinTiers())
	for len(doc) > maxChars {
		dropped := false
		for t := len(tiers) - 1; t >= 0; t-- {
			if len(tiers[t]) > 0 {
				tiers[t] = tiers[t][:len(tiers[t])-1]
				dropped = true
				break
			}
		}
		if !dropped {
			break
		}
		doc = recorder.ScrubSecrets(joinTiers())
	}
	if doc == "" && firstLine != "" {
		doc = headRuneSafe(recorder.ScrubSecrets(firstLine), maxChars)
	}
	if len(doc) > maxChars {
		doc = headRuneSafe(doc, maxChars)
	}
	return doc
}

func hasSensitiveStoreKey(key string, val any) bool {
	if recorder.IsSensitiveKey(key) {
		return true
	}
	return valueHasSensitiveKey(val, 0)
}

func valueHasSensitiveKey(val any, depth int) bool {
	if depth > 8 || val == nil {
		return false
	}
	switch v := val.(type) {
	case map[string]any:
		for k, elem := range v {
			if recorder.IsSensitiveKey(k) || valueHasSensitiveKey(elem, depth+1) {
				return true
			}
		}
	case []any:
		for _, elem := range v {
			if valueHasSensitiveKey(elem, depth+1) {
				return true
			}
		}
	}
	return false
}

func countCommentLines(code string) int {
	n := 0
	inBlock := false
	for _, line := range strings.Split(code, "\n") {
		t := strings.TrimSpace(line)
		if t == "" {
			continue
		}
		if inBlock {
			n++
			if strings.Contains(t, "*/") {
				inBlock = false
			}
			continue
		}
		if strings.HasPrefix(t, "//") {
			n++
		} else if strings.HasPrefix(t, "/*") {
			n++
			if !strings.Contains(t, "*/") {
				inBlock = true
			}
		}
	}
	return n
}

func clampCoord(v int) int {
	if v < 0 {
		return 0
	}
	if v > protocol.CoordMax {
		return protocol.CoordMax
	}
	return v
}

func clampResultValueWithLimit(v any, maxBytes int) (any, bool) {
	if v == nil {
		return nil, false
	}
	if maxBytes <= 0 {
		maxBytes = maxResultJSONBytes
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprint(v), false
	}
	if len(raw) <= maxBytes {
		return v, false
	}
	half := resultHeadTailBytes
	if maxBytes > maxResultJSONBytes {
		half = max(resultHeadTailBytes, (maxBytes-64)/2)
	}
	if half*2 >= len(raw) {
		half = len(raw) / 2
	}
	headEnd := half
	for headEnd > 0 && !utf8.RuneStart(raw[headEnd]) {
		headEnd--
	}
	tailStart := len(raw) - half
	for tailStart < len(raw) && !utf8.RuneStart(raw[tailStart]) {
		tailStart++
	}
	omitted := tailStart - headEnd
	if omitted < 0 {
		omitted = 0
	}
	return string(raw[:headEnd]) + fmt.Sprintf("\n...[%d bytes omitted]...\n", omitted) + string(raw[tailStart:]), true
}

func isYieldOrAbortStatus(status, errMsg string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "aborted", "cancelled", "canceled", "yielded":
		return true
	}
	low := strings.ToLower(errMsg)
	return strings.Contains(low, "yielded to user input") ||
		strings.Contains(low, "host safety state is paused")
}

func cloneBlockResult(br BlockResult) BlockResult {
	if len(br.Steps) > 0 {
		br.Steps = append([]StepTrace(nil), br.Steps...)
	}
	if len(br.ActionTraces) > 0 {
		br.ActionTraces = append([]ActionTrace(nil), br.ActionTraces...)
	}
	if len(br.Logs) > 0 {
		br.Logs = append([]string(nil), br.Logs...)
	}
	if len(br.Spoken) > 0 {
		br.Spoken = append([]string(nil), br.Spoken...)
	}
	if len(br.Annotations) > 0 {
		br.Annotations = append([]string(nil), br.Annotations...)
	}
	if len(br.StoreKeys) > 0 {
		br.StoreKeys = append([]string(nil), br.StoreKeys...)
	}
	return br
}

func tailRuneSafe(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	start := len(s) - maxBytes
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[start:]
}

func scrubAny(v any) any {
	switch x := v.(type) {
	case string:
		return recorder.ScrubSecrets(x)
	case []string:
		if len(x) == 0 {
			return x
		}
		out := make([]string, len(x))
		for i, s := range x {
			out[i] = recorder.ScrubSecrets(s)
		}
		return out
	case []any:
		if len(x) == 0 {
			return x
		}
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = scrubAny(item)
		}
		return out
	case map[string]any:
		if len(x) == 0 {
			return x
		}
		out := make(map[string]any, len(x))
		for k, val := range x {
			out[recorder.ScrubSecrets(k)] = scrubAny(val)
		}
		return out
	case map[string]string:
		if len(x) == 0 {
			return x
		}
		out := make(map[string]string, len(x))
		for k, val := range x {
			out[recorder.ScrubSecrets(k)] = recorder.ScrubSecrets(val)
		}
		return out
	default:
		return v
	}
}

func scrubLogs(logs []string) []string {
	if len(logs) == 0 {
		return nil
	}
	out := make([]string, len(logs))
	for i, ln := range logs {
		out[i] = recorder.ScrubSecrets(ln)
	}
	return out
}

func scrubSteps(steps []StepTrace) []StepTrace {
	if len(steps) == 0 {
		return nil
	}
	out := make([]StepTrace, len(steps))
	for i, st := range steps {
		st.Name = recorder.ScrubSecrets(st.Name)
		st.Error = recorder.ScrubSecrets(st.Error)
		st.Result = scrubAny(st.Result)
		out[i] = st
	}
	return out
}

func scrubActionTraces(traces []ActionTrace) []ActionTrace {
	if len(traces) == 0 {
		return nil
	}
	out := make([]ActionTrace, len(traces))
	for i, tr := range traces {
		tr.Target = recorder.ScrubSecrets(tr.Target)
		tr.Error = recorder.ScrubSecrets(tr.Error)
		out[i] = tr
	}
	return out
}

func (c *Canvas) scrubStoreKeysLocked() []string {
	if len(c.store) == 0 {
		return nil
	}
	keys := make([]string, 0, len(c.store))
	for k := range c.store {
		keys = append(keys, recorder.ScrubSecrets(k))
	}
	sort.Strings(keys)
	return keys
}

func parseClassifyRequest(args map[string]any) (ClassifyRequest, error) {
	rawQ, ok := args["questions"].(map[string]any)
	if !ok || len(rawQ) == 0 {
		return ClassifyRequest{}, errors.New("classify requires at least one question")
	}
	qs := make(map[string]ClassifyQuestion, len(rawQ))
	for k, v := range rawQ {
		key := strings.TrimSpace(k)
		if key == "" {
			return ClassifyRequest{}, errors.New("classify question key must be non-empty")
		}
		switch qv := v.(type) {
		case string:
			qs[key] = ClassifyQuestion{Type: "noul", Instructions: qv}
		case []any:
			opts := stringSliceArg(map[string]any{"o": qv}, "o")
			if len(opts) == 0 {
				return ClassifyRequest{}, fmt.Errorf("classify choice question %q requires non-empty options", key)
			}
			qs[key] = ClassifyQuestion{
				Type:         "choice",
				Instructions: "Select the matching option for " + key,
				Options:      opts,
			}
		case map[string]any:
			opts := stringSliceArg(qv, "options")
			qType := strings.ToLower(strings.TrimSpace(strArg(qv, "type")))
			if qType == "" {
				if len(opts) > 0 {
					qType = "choice"
				} else {
					qType = "noul"
				}
			}
			if qType != "noul" && qType != "choice" {
				return ClassifyRequest{}, fmt.Errorf("classify question %q has unsupported type %q", key, qType)
			}
			if qType == "choice" && len(opts) == 0 {
				return ClassifyRequest{}, fmt.Errorf("classify choice question %q requires non-empty options", key)
			}
			qs[key] = ClassifyQuestion{
				Type:         qType,
				Instructions: strArg(qv, "instructions"),
				Options:      opts,
			}
		default:
			return ClassifyRequest{}, fmt.Errorf("classify question %q has invalid format", key)
		}
	}
	includeScreenshot := true
	if rawInc, exists := args["include_screenshot"]; exists {
		if b, ok := rawInc.(bool); ok {
			includeScreenshot = b
		}
	}
	resolution := "low"
	if strings.EqualFold(strings.TrimSpace(strArg(args, "resolution")), "medium") {
		resolution = "medium"
	}
	var roi *[4]int
	if rawROI, hasROI := args["roi"]; hasROI && rawROI != nil {
		arr, ok := rawROI.([]any)
		if !ok || len(arr) != 4 {
			return ClassifyRequest{}, errors.New("classify roi must be [x1, y1, x2, y2]")
		}
		var box [4]int
		for i := 0; i < 4; i++ {
			v, okNum := intArgOK(map[string]any{"v": arr[i]}, "v")
			if !okNum {
				return ClassifyRequest{}, errors.New("classify roi coordinates must be numbers")
			}
			box[i] = clampCoord(v)
		}
		if box[2] <= box[0] || box[3] <= box[1] {
			return ClassifyRequest{}, errors.New("classify roi requires x2 > x1 and y2 > y1")
		}
		roi = &box
	}
	return ClassifyRequest{
		Questions:         qs,
		IncludeScreenshot: includeScreenshot,
		Resolution:        resolution,
		ROI:               roi,
	}, nil
}

func parseDragPathPoints(raw any) ([][2]int, error) {
	items, ok := raw.([]any)
	if !ok || len(items) < 2 {
		return nil, errors.New("drag points must be an array of at least 2 [x, y] waypoints")
	}
	if len(items) > 32 {
		return nil, errors.New("drag points supports at most 32 waypoints")
	}
	out := make([][2]int, 0, len(items))
	for i, item := range items {
		pair, ok := item.([]any)
		if !ok || len(pair) < 2 {
			return nil, fmt.Errorf("drag point %d must be [x, y]", i)
		}
		px, okX := intArgOK(map[string]any{"v": pair[0]}, "v")
		py, okY := intArgOK(map[string]any{"v": pair[1]}, "v")
		if !okX || !okY {
			return nil, fmt.Errorf("drag point %d coordinates must be numbers", i)
		}
		out = append(out, [2]int{clampCoord(px), clampCoord(py)})
	}
	return out, nil
}

func summarizeActionTarget(op string, args map[string]any, cmd protocol.ActionCommand) string {
	var out string
	switch op {
	case "click", "double_click", "triple_click", "right_click", "hover", "move":
		if t := strArg(args, "target"); t != "" {
			out = fmt.Sprintf("%q", t)
		} else if lbl := strArg(cmd.Args, "target_label"); lbl != "" {
			out = fmt.Sprintf("%q", lbl)
		} else if x, okX := intArgOK(cmd.Args, "x"); okX {
			if y, okY := intArgOK(cmd.Args, "y"); okY {
				out = fmt.Sprintf("x=%d,y=%d", x, y)
			}
		} else if x, okX := intArgOK(args, "x"); okX {
			if y, okY := intArgOK(args, "y"); okY {
				out = fmt.Sprintf("x=%d,y=%d", x, y)
			}
		}
	case "drag":
		if x1, ok1 := intArgOK(cmd.Args, "x"); ok1 {
			y1 := intArg(cmd.Args, "y")
			x2 := intArg(cmd.Args, "to_x")
			y2 := intArg(cmd.Args, "to_y")
			out = fmt.Sprintf("(%d,%d)->(%d,%d)", x1, y1, x2, y2)
		} else if fromMap, ok := args["from"].(map[string]any); ok {
			toMap, _ := args["to"].(map[string]any)
			out = fmt.Sprintf("%q->%q", strArg(fromMap, "target"), strArg(toMap, "target"))
		}
	case "scroll":
		dx := intArg(cmd.Args, "dx")
		dy := intArg(cmd.Args, "dy")
		if cmd.Args == nil {
			dx = intArg(args, "dx")
			dy = intArg(args, "dy")
		}
		out = fmt.Sprintf("dx=%d,dy=%d", dx, dy)
	case "type_text":
		out = fmt.Sprintf("text=%q", strArg(args, "text"))
	case "press_key":
		out = fmt.Sprintf("key=%q", strArg(args, "key"))
	case "hotkey":
		keys := stringSliceArg(cmd.Args, "keys")
		if len(keys) == 0 {
			keys = stringSliceArg(args, "keys")
		}
		out = fmt.Sprintf("hotkey=[%s]", strings.Join(keys, ","))
	case "wait":
		out = fmt.Sprintf("%dms", intArg(args, "duration_ms"))
	case "open_app":
		out = fmt.Sprintf("app=%q", strArg(args, "app"))
	case "open_url":
		out = fmt.Sprintf("url=%q", strArg(args, "url"))
	case "capture_clip":
		out = fmt.Sprintf("clip=%q", strArg(args, "kind"))
	case "run_shell":
		out = fmt.Sprintf("shell=%q", strArg(args, "command"))
	case "view_file":
		out = fmt.Sprintf("file=%q", strArg(args, "path"))
	case "browser_act":
		out = "browser_act"
	}
	return truncateRunes(recorder.ScrubSecrets(out), 80)
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	if maxRunes <= 3 {
		runes := []rune(s)
		return string(runes[:maxRunes])
	}
	runes := []rune(s)
	return string(runes[:maxRunes-3]) + "..."
}

func classifyFailureErrorKind(evalErr error, errMsg string) string {
	if evalErr != nil {
		return "sandbox"
	}
	lower := strings.ToLower(errMsg)
	if strings.Contains(lower, "code generation from strings disallowed") ||
		strings.Contains(lower, "unknown session") ||
		strings.Contains(lower, "jscanvas worker") {
		return "sandbox"
	}
	return "script"
}

func (c *Canvas) commitStoreWritesLocked(writes *storeWrites) error {
	if writes == nil || (len(writes.Set) == 0 && len(writes.Delete) == 0) {
		return nil
	}
	candidate := make(map[string][]byte, len(c.store)+len(writes.Set))
	for k, v := range c.store {
		raw, err := json.Marshal(v)
		if err != nil {
			return fmt.Errorf("store marshal existing key %q: %w", k, err)
		}
		candidate[k] = raw
	}
	for _, k := range writes.Delete {
		delete(candidate, k)
	}
	for k, v := range writes.Set {
		if k == "" || k == "__proto__" || k == "constructor" || k == "prototype" {
			return fmt.Errorf("invalid store key %q", k)
		}
		raw, err := json.Marshal(v)
		if err != nil {
			return fmt.Errorf("store value for %q is not JSON-serializable: %w", k, err)
		}
		if len(raw) > maxStoreValueBytes {
			return fmt.Errorf("store value for %q exceeds %d byte cap (%d bytes)", k, maxStoreValueBytes, len(raw))
		}
		candidate[k] = raw
	}
	total := 0
	for _, raw := range candidate {
		total += len(raw)
	}
	if total > maxStoreTotalBytes {
		return fmt.Errorf("store total size exceeds %d byte cap (%d bytes)", maxStoreTotalBytes, total)
	}
	next := make(map[string]any, len(candidate))
	for k, raw := range candidate {
		var val any
		if err := json.Unmarshal(raw, &val); err != nil {
			return fmt.Errorf("store unmarshal key %q: %w", k, err)
		}
		next[k] = val
	}
	c.store = next
	return nil
}

func cloneStoreLocked(src map[string]any) map[string]any {
	out := make(map[string]any, len(src))
	for k, v := range src {
		out[k] = cloneAny(v)
	}
	return out
}

func cloneAny(v any) any {
	if v == nil {
		return nil
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return v
	}
	var out any
	if err := json.Unmarshal(raw, &out); err != nil {
		return v
	}
	return out
}

func cloneMapAny(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	cloned, ok := cloneAny(m).(map[string]any)
	if !ok {
		out := make(map[string]any, len(m))
		for k, v := range m {
			out[k] = v
		}
		return out
	}
	return cloned
}

func isRetryableActionError(status, errMsg string) bool {
	switch status {
	case "stale_frame", "screen_changed", "screen_unverified":
		return true
	}
	lower := strings.ToLower(errMsg)
	return strings.Contains(lower, "drifted") || strings.Contains(lower, "target moved")
}

func isModalLayer(layer string) bool {
	switch strings.ToLower(strings.TrimSpace(layer)) {
	case "sheet", "alert":
		return true
	default:
		return false
	}
}

func isReturnKey(key string) bool {
	switch strings.ToLower(strings.TrimSpace(key)) {
	case "return", "enter", "kp_enter", "\n", "\r":
		return true
	default:
		return false
	}
}

func isSaveHotkey(keys []string) bool {
	hasMod := false
	hasS := false
	for _, k := range keys {
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "cmd", "command", "meta", "super", "ctrl", "control":
			hasMod = true
		case "s":
			hasS = true
		}
	}
	return hasMod && hasS
}

func isPasteHotkey(keys []string) bool {
	hasMod := false
	hasV := false
	for _, k := range keys {
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "cmd", "command", "meta", "super", "ctrl", "control":
			hasMod = true
		case "v":
			hasV = true
		}
	}
	return hasMod && hasV
}

func isURLText(txt string) bool {
	lower := strings.ToLower(strings.TrimSpace(txt))
	return strings.Contains(lower, "http://") ||
		strings.Contains(lower, "https://") ||
		strings.Contains(lower, "www.") ||
		strings.Contains(lower, "localhost:") ||
		strings.Contains(lower, "file://")
}

func stringSliceArg(m map[string]any, key string) []string {
	if m == nil {
		return nil
	}
	switch raw := m[key].(type) {
	case []string:
		return raw
	case []any:
		out := make([]string, 0, len(raw))
		for _, v := range raw {
			if s, ok := v.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

func strArg(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	s, _ := m[key].(string)
	return s
}

func boolArg(m map[string]any, key string) bool {
	if m == nil {
		return false
	}
	b, _ := m[key].(bool)
	return b
}

func floatArg(m map[string]any, key string) float64 {
	if m == nil {
		return 0
	}
	switch v := m[key].(type) {
	case float64:
		return v
	case int:
		return float64(v)
	}
	return 0
}

func intArg(m map[string]any, key string) int {
	v, _ := intArgOK(m, key)
	return v
}

func intArgOK(m map[string]any, key string) (int, bool) {
	if m == nil {
		return 0, false
	}
	switch v := m[key].(type) {
	case float64:
		return int(v), true
	case int:
		return v, true
	case int64:
		return int(v), true
	case string:
		n, err := strconv.Atoi(strings.TrimSpace(v))
		return n, err == nil
	}
	return 0, false
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
