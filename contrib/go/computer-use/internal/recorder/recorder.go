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

// Package recorder implements a pure-Go (CGO_ENABLED=0), non-blocking,
// low-quality Session Flight Recorder for post-session audio, video, and event
// analysis. Each session writes:
//   - mic.wav (8 kHz mono s16le downsampled 2:1 from 16 kHz, periodically header-patched)
//   - frames/<08d_t_ms>.jpg (<=480x300 Q38, <=2 fps, Hamming>=2 deduped, privacy-pausable)
//   - snapshots/<08d_t_ms>-<seq>-<label>.jpg (<=1024x660 Q68 crisp key-moment screenshots)
//   - frames.jsonl, events.jsonl, and live human-readable timeline.txt (synced ms + seconds)
//   - meta.json (crash-resilient periodic updates) & self-contained replay.html (zero innerHTML)
package recorder

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math/bits"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/adk-recipes/contrib/go/computer-use/internal/vision"
)

const (
	defaultMaxSessions     = 15
	defaultMaxTotalBytes   = 500 * 1024 * 1024 // 500 MiB
	defaultMinFrameGap     = 500 * time.Millisecond
	defaultMinHamming      = 2
	defaultFrameMaxW       = 480
	defaultFrameMaxH       = 300
	defaultFrameQuality    = 38
	defaultSnapshotMaxW    = 1024
	defaultSnapshotMaxH    = 660
	defaultSnapshotQuality = 68
	defaultWAVPatchEvery   = 5 * time.Second

	wavSampleRate    = 8000
	wavNumChannels   = 1
	wavBitsPerSample = 16
	wavHeaderBytes   = 44

	audioQueueCap    = 256
	frameQueueCap    = 8
	snapshotQueueCap = 64
	eventQueueCap    = 512
)

// Enabled reports whether session flight recording is enabled by environment
// (default true; disable with ADK_COMPUTER_USE_RECORD_SESSION=0).
func Enabled() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv("ADK_COMPUTER_USE_RECORD_SESSION")))
	switch v {
	case "0", "false", "no", "off":
		return false
	default:
		return true
	}
}

// Config configures a SessionRecorder instance.
type Config struct {
	BaseDir         string
	SessionID       string
	ServerLogPath   string
	MaxSessions     int
	MaxTotalBytes   int64
	MinFrameGap     time.Duration
	MinHamming      int
	FrameMaxW       int
	FrameMaxH       int
	FrameQuality    int
	SnapshotMaxW    int
	SnapshotMaxH    int
	SnapshotQuality int
	WAVPatchEvery   time.Duration
	MuxMP4          bool
	Clock           func() time.Time
}

// FrameRecord describes one persisted frame entry in frames.jsonl and replay.html.
type FrameRecord struct {
	TMs     int64   `json:"t_ms"`
	TSec    float64 `json:"t_s"`
	FrameID int64   `json:"frame_id"`
	File    string  `json:"file"`
}

// EventRecord describes one persisted timeline event in events.jsonl and replay.html.
type EventRecord struct {
	TMs    int64          `json:"t_ms"`
	TSec   float64        `json:"t_s"`
	TS     string         `json:"ts"`
	Kind   string         `json:"kind"`
	Detail map[string]any `json:"detail,omitempty"`
}

// Meta summarizes a recorded session in meta.json and Stats().
type Meta struct {
	SessionID       string    `json:"session_id"`
	Dir             string    `json:"dir"`
	ServerLogPath   string    `json:"server_log_path,omitempty"`
	StartedAt       time.Time `json:"started_at"`
	EndedAt         time.Time `json:"ended_at,omitempty"`
	DurationMs      int64     `json:"duration_ms"`
	DurationS       float64   `json:"duration_s"`
	FrameCount      int64     `json:"frame_count"`
	SnapshotCount   int64     `json:"snapshot_count"`
	AudioBytes      int64     `json:"audio_bytes"`
	AudioSampleRate int       `json:"audio_sample_rate"`
	EventCount      int64     `json:"event_count"`
	DroppedCount    uint64    `json:"dropped_count"`
	WAVWriteErrors  uint64    `json:"wav_write_errors,omitempty"`
	MP4File         string    `json:"mp4_file,omitempty"`
}

type audioItem struct {
	pcm16k []byte
}

type frameItem struct {
	tMs     int64
	frameID int64
	jpeg    []byte
	decoded *vision.DecodedFrame
	dHash   uint64
}

type snapshotItem struct {
	tMs     int64
	frameID int64
	relFile string
	jpeg    []byte
	decoded *vision.DecodedFrame
}

type eventItem struct {
	tMs    int64
	ts     time.Time
	kind   string
	detail map[string]any
}

// SessionRecorder asynchronously records low-bandwidth session audio, frames,
// crisp key-moment snapshots, and structured events without blocking real-time
// audio or WebSocket paths.
type SessionRecorder struct {
	cfg          Config
	clock        func() time.Time
	startedAt    time.Time
	sessionID    string
	dir          string
	framesDir    string
	snapshotsDir string

	wavFile      *os.File
	framesFile   *os.File
	framesBuf    *bufio.Writer
	eventsFile   *os.File
	eventsBuf    *bufio.Writer
	timelineFile *os.File
	timelineBuf  *bufio.Writer
	audioCh      chan audioItem
	frameCh      chan frameItem
	snapshotCh   chan snapshotItem
	eventCh      chan eventItem
	doneDrainCh  chan struct{}

	wg        sync.WaitGroup
	closeMu   sync.RWMutex
	closeOnce sync.Once
	closeErr  error

	closed         atomic.Bool
	privacyPaused  atomic.Bool
	droppedCount   atomic.Uint64
	wavWriteErrors atomic.Uint64
	frameCount     atomic.Int64
	snapshotCount  atomic.Int64
	snapshotSeq    atomic.Uint64
	audioBytes     atomic.Int64
	eventCount     atomic.Int64

	enqueueMu       sync.Mutex
	lastEnqAt       time.Time
	lastEnqHash     uint64
	hasLastEnqFrame bool

	// Writer-goroutine-only state:
	pendingSample    int16
	hasPendingSample bool
	lastPatchedBytes int64
	lastWrittenHash  uint64
	hasWrittenFrame  bool
	lastFrameTMs     int64
	recordedFrames   []FrameRecord
	recordedEvents   []EventRecord
}

// Start creates a new session directory under cfg.BaseDir and launches the
// background recorder writer goroutine.
func Start(cfg Config) (*SessionRecorder, error) {
	baseDir := strings.TrimSpace(cfg.BaseDir)
	if baseDir == "" {
		return nil, errors.New("recorder requires non-empty BaseDir")
	}
	if cfg.MaxSessions <= 0 {
		cfg.MaxSessions = defaultMaxSessions
	}
	if cfg.MaxTotalBytes <= 0 {
		cfg.MaxTotalBytes = defaultMaxTotalBytes
	}
	if cfg.MinFrameGap <= 0 {
		cfg.MinFrameGap = defaultMinFrameGap
	}
	if cfg.MinHamming <= 0 {
		cfg.MinHamming = defaultMinHamming
	}
	if cfg.FrameMaxW <= 0 {
		cfg.FrameMaxW = defaultFrameMaxW
	}
	if cfg.FrameMaxH <= 0 {
		cfg.FrameMaxH = defaultFrameMaxH
	}
	if cfg.FrameQuality <= 0 {
		cfg.FrameQuality = defaultFrameQuality
	}
	if cfg.SnapshotMaxW <= 0 {
		cfg.SnapshotMaxW = defaultSnapshotMaxW
	}
	if cfg.SnapshotMaxH <= 0 {
		cfg.SnapshotMaxH = defaultSnapshotMaxH
	}
	if cfg.SnapshotQuality <= 0 {
		cfg.SnapshotQuality = defaultSnapshotQuality
	}
	if cfg.WAVPatchEvery <= 0 {
		cfg.WAVPatchEvery = defaultWAVPatchEvery
	}
	clk := cfg.Clock
	if clk == nil {
		clk = time.Now
	}

	if err := os.MkdirAll(baseDir, 0o700); err != nil {
		return nil, fmt.Errorf("create recordings base dir: %w", err)
	}

	startedAt := clk()
	shortID := sanitizeSessionShortID(cfg.SessionID)
	if shortID == "" {
		shortID = randomShortHex(3)
	}
	folderName := fmt.Sprintf("%s-%s", startedAt.Format("20060102-150405"), shortID)
	dir := filepath.Join(baseDir, folderName)
	if _, err := os.Stat(dir); err == nil {
		folderName = fmt.Sprintf("%s-%s-%s", startedAt.Format("20060102-150405"), shortID, randomShortHex(2))
		dir = filepath.Join(baseDir, folderName)
	}
	framesDir := filepath.Join(dir, "frames")
	if err := os.MkdirAll(framesDir, 0o700); err != nil {
		return nil, fmt.Errorf("create session frames dir: %w", err)
	}
	snapshotsDir := filepath.Join(dir, "snapshots")
	if err := os.MkdirAll(snapshotsDir, 0o700); err != nil {
		return nil, fmt.Errorf("create session snapshots dir: %w", err)
	}
	_ = os.Chmod(dir, 0o700)
	_ = os.Chmod(framesDir, 0o700)
	_ = os.Chmod(snapshotsDir, 0o700)

	wavFile, err := os.OpenFile(filepath.Join(dir, "mic.wav"), os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open mic.wav: %w", err)
	}
	if _, err := wavFile.Write(buildWAVHeader(0)); err != nil {
		_ = wavFile.Close()
		return nil, fmt.Errorf("write initial wav header: %w", err)
	}

	framesFile, err := os.OpenFile(filepath.Join(dir, "frames.jsonl"), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		_ = wavFile.Close()
		return nil, fmt.Errorf("open frames.jsonl: %w", err)
	}
	eventsFile, err := os.OpenFile(filepath.Join(dir, "events.jsonl"), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		_ = wavFile.Close()
		_ = framesFile.Close()
		return nil, fmt.Errorf("open events.jsonl: %w", err)
	}
	timelineFile, err := os.OpenFile(filepath.Join(dir, "timeline.txt"), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		_ = wavFile.Close()
		_ = framesFile.Close()
		_ = eventsFile.Close()
		return nil, fmt.Errorf("open timeline.txt: %w", err)
	}
	_, _ = fmt.Fprintf(
		timelineFile,
		"# ADK Computer Use Dev Flight Log — session=%s started=%s\n",
		shortID,
		startedAt.Format(time.RFC3339),
	)

	r := &SessionRecorder{
		cfg:          cfg,
		clock:        clk,
		startedAt:    startedAt,
		sessionID:    shortID,
		dir:          dir,
		framesDir:    framesDir,
		snapshotsDir: snapshotsDir,
		wavFile:      wavFile,
		framesFile:   framesFile,
		framesBuf:    bufio.NewWriterSize(framesFile, 16*1024),
		eventsFile:   eventsFile,
		eventsBuf:    bufio.NewWriterSize(eventsFile, 16*1024),
		timelineFile: timelineFile,
		timelineBuf:  bufio.NewWriterSize(timelineFile, 16*1024),
		audioCh:      make(chan audioItem, audioQueueCap),
		frameCh:      make(chan frameItem, frameQueueCap),
		snapshotCh:   make(chan snapshotItem, snapshotQueueCap),
		eventCh:      make(chan eventItem, eventQueueCap),
		doneDrainCh:  make(chan struct{}),
	}

	// Write an initial crash-resilient meta.json immediately.
	r.writeMetaSnapshot(false)

	// Best-effort retention cleanup on start (never deletes current dir).
	pruneRetention(baseDir, dir, cfg.MaxSessions, cfg.MaxTotalBytes)

	r.wg.Add(1)
	go r.writerLoop()
	return r, nil
}

// Dir returns the absolute path of this recording session directory.
func (r *SessionRecorder) Dir() string {
	if r == nil {
		return ""
	}
	return r.dir
}

// SetPrivacyPaused pauses or resumes frame recording (e.g. while a password
// vault, secure input field, or locked screen is active).
func (r *SessionRecorder) SetPrivacyPaused(paused bool) {
	if r == nil {
		return
	}
	r.privacyPaused.Store(paused)
}

// IsPrivacyPaused reports whether frame recording is currently paused for privacy.
func (r *SessionRecorder) IsPrivacyPaused() bool {
	if r == nil {
		return false
	}
	return r.privacyPaused.Load()
}

// Stats returns a thread-safe snapshot of current recording counters.
func (r *SessionRecorder) Stats() Meta {
	if r == nil {
		return Meta{}
	}
	now := r.clock()
	dur := now.Sub(r.startedAt).Milliseconds()
	if dur < 0 {
		dur = 0
	}
	return Meta{
		SessionID:       r.sessionID,
		Dir:             r.dir,
		ServerLogPath:   r.cfg.ServerLogPath,
		StartedAt:       r.startedAt,
		DurationMs:      dur,
		DurationS:       msToSec(dur),
		FrameCount:      r.frameCount.Load(),
		SnapshotCount:   r.snapshotCount.Load(),
		AudioBytes:      r.audioBytes.Load(),
		AudioSampleRate: wavSampleRate,
		EventCount:      r.eventCount.Load(),
		DroppedCount:    r.droppedCount.Load(),
		WAVWriteErrors:  r.wavWriteErrors.Load(),
	}
}

// RecordSnapshot asynchronously saves a readable key-moment screenshot (<=1024x660
// Q68 by default) under snapshots/ bypassing ambient rate-limit and Hamming dedupe,
// and immediately returns the relative file path so callers can attach it to a
// matching RecordEvent. Returns "" if nil, closed, privacy-paused, empty, or full.
func (r *SessionRecorder) RecordSnapshot(
	label string,
	frameID int64,
	jpegBytes []byte,
	decoded *vision.DecodedFrame,
) string {
	if r == nil || len(jpegBytes) == 0 || r.privacyPaused.Load() {
		return ""
	}
	r.closeMu.RLock()
	defer r.closeMu.RUnlock()
	if r.closed.Load() {
		return ""
	}
	now := r.clock()
	tMs := now.Sub(r.startedAt).Milliseconds()
	if tMs < 0 {
		tMs = 0
	}
	seq := r.snapshotSeq.Add(1)
	safeLabel := sanitizeLabel(label)
	if safeLabel == "" {
		safeLabel = "snap"
	}
	relFile := fmt.Sprintf("snapshots/%08d-%04d-%s.jpg", tMs, seq, safeLabel)
	// Always defensively copy caller JPEG bytes even when decoded != nil
	// because handleSnapshot may fall back to item.jpeg and callers may reuse buffers.
	jpegCopy := make([]byte, len(jpegBytes))
	copy(jpegCopy, jpegBytes)
	select {
	case r.snapshotCh <- snapshotItem{
		tMs:     tMs,
		frameID: frameID,
		relFile: relFile,
		jpeg:    jpegCopy,
		decoded: decoded,
	}:
		return relFile
	default:
		r.droppedCount.Add(1)
		return ""
	}
}

// RecordAudioPCM16k enqueues 16 kHz mono s16le PCM bytes for asynchronous 2:1
// downsampling to 8 kHz s16le mono in mic.wav. Never blocks the caller.
func (r *SessionRecorder) RecordAudioPCM16k(pcm []byte) {
	if r == nil || len(pcm) < 2 {
		return
	}
	r.closeMu.RLock()
	defer r.closeMu.RUnlock()
	if r.closed.Load() {
		return
	}
	cp := make([]byte, len(pcm))
	copy(cp, pcm)
	select {
	case r.audioCh <- audioItem{pcm16k: cp}:
	default:
		r.droppedCount.Add(1)
	}
}

// RecordFrame enqueues a desktop frame for low-quality <=480x300 Q38 storage
// (rate-limited to <=2 fps, deduped by Hamming>=2, skipped while privacy-paused).
// Never blocks the caller.
func (r *SessionRecorder) RecordFrame(frameID int64, jpegBytes []byte, decoded *vision.DecodedFrame, dHash uint64) {
	if r == nil || len(jpegBytes) == 0 || r.privacyPaused.Load() {
		return
	}
	r.closeMu.RLock()
	defer r.closeMu.RUnlock()
	if r.closed.Load() {
		return
	}
	now := r.clock()
	r.enqueueMu.Lock()
	if r.hasLastEnqFrame {
		if now.Sub(r.lastEnqAt) < r.cfg.MinFrameGap {
			r.enqueueMu.Unlock()
			return
		}
		if dHash != 0 && r.lastEnqHash != 0 && bits.OnesCount64(r.lastEnqHash^dHash) < r.cfg.MinHamming {
			r.enqueueMu.Unlock()
			return
		}
	}
	tMs := now.Sub(r.startedAt).Milliseconds()
	if tMs < 0 {
		tMs = 0
	}
	// Always defensively copy caller JPEG bytes even when decoded != nil.
	jpegCopy := make([]byte, len(jpegBytes))
	copy(jpegCopy, jpegBytes)
	select {
	case r.frameCh <- frameItem{
		tMs:     tMs,
		frameID: frameID,
		jpeg:    jpegCopy,
		decoded: decoded,
		dHash:   dHash,
	}:
		r.lastEnqAt = now
		r.lastEnqHash = dHash
		r.hasLastEnqFrame = true
	default:
		r.droppedCount.Add(1)
	}
	r.enqueueMu.Unlock()
}

// RecordEvent enqueues a structured timeline event into events.jsonl after
// defensively scrubbing any sensitive keys. Never blocks the caller.
func (r *SessionRecorder) RecordEvent(kind string, detail map[string]any) {
	if r == nil {
		return
	}
	cleanKind := strings.TrimSpace(kind)
	if cleanKind == "" {
		return
	}
	r.closeMu.RLock()
	defer r.closeMu.RUnlock()
	if r.closed.Load() {
		return
	}
	now := r.clock()
	tMs := now.Sub(r.startedAt).Milliseconds()
	if tMs < 0 {
		tMs = 0
	}
	scrubbed := scrubDetailMap(detail)
	select {
	case r.eventCh <- eventItem{
		tMs:    tMs,
		ts:     now.UTC(),
		kind:   cleanKind,
		detail: scrubbed,
	}:
	default:
		r.droppedCount.Add(1)
	}
}

// Close flushes all queued audio/frames/events, patches the final WAV header,
// writes meta.json and replay.html, optionally muxes session.mp4, and enforces
// directory retention limits. Safe to call multiple times.
func (r *SessionRecorder) Close() error {
	if r == nil {
		return nil
	}
	r.closeOnce.Do(func() {
		// Wait for all in-flight producers to complete enqueueing before
		// signaling drain so no item can be sent after drainPending finishes.
		r.closeMu.Lock()
		r.closed.Store(true)
		r.closeMu.Unlock()
		close(r.doneDrainCh)
		r.wg.Wait()
		r.closeErr = r.finalizeFiles()
	})
	return r.closeErr
}

func (r *SessionRecorder) writerLoop() {
	defer r.wg.Done()
	patchTicker := time.NewTicker(r.cfg.WAVPatchEvery)
	defer patchTicker.Stop()

	for {
		select {
		case item := <-r.audioCh:
			r.handleAudio(item)
		case item := <-r.frameCh:
			r.handleFrame(item)
		case item := <-r.snapshotCh:
			r.handleSnapshot(item)
		case item := <-r.eventCh:
			r.handleEvent(item)
		case <-patchTicker.C:
			r.patchWAVHeaderIfNeeded()
			_ = r.framesBuf.Flush()
			_ = r.eventsBuf.Flush()
			_ = r.timelineBuf.Flush()
			r.writeMetaSnapshot(false)
		case <-r.doneDrainCh:
			r.drainPending()
			return
		}
	}
}

func (r *SessionRecorder) drainPending() {
	for {
		drained := false
		select {
		case item := <-r.audioCh:
			r.handleAudio(item)
			drained = true
		default:
		}
		select {
		case item := <-r.frameCh:
			r.handleFrame(item)
			drained = true
		default:
		}
		select {
		case item := <-r.snapshotCh:
			r.handleSnapshot(item)
			drained = true
		default:
		}
		select {
		case item := <-r.eventCh:
			r.handleEvent(item)
			drained = true
		default:
		}
		if !drained {
			return
		}
	}
}

func (r *SessionRecorder) handleAudio(item audioItem) {
	pcm := item.pcm16k
	sampleCount := len(pcm) / 2
	if sampleCount == 0 {
		return
	}

	// 2:1 box-filter downsample 16 kHz s16le mono -> 8 kHz s16le mono.
	totalIn := sampleCount
	if r.hasPendingSample {
		totalIn++
	}
	outSamples := totalIn / 2
	if outSamples == 0 {
		r.pendingSample = int16(binary.LittleEndian.Uint16(pcm[0:2]))
		r.hasPendingSample = true
		return
	}

	out := make([]byte, outSamples*2)
	inIdx := 0
	outIdx := 0
	if r.hasPendingSample {
		s0 := int32(r.pendingSample)
		s1 := int32(int16(binary.LittleEndian.Uint16(pcm[0:2])))
		avg := int16((s0 + s1) / 2)
		binary.LittleEndian.PutUint16(out[0:2], uint16(avg))
		r.hasPendingSample = false
		inIdx = 1
		outIdx = 1
	}
	for inIdx+1 < sampleCount {
		s0 := int32(int16(binary.LittleEndian.Uint16(pcm[inIdx*2 : inIdx*2+2])))
		s1 := int32(int16(binary.LittleEndian.Uint16(pcm[(inIdx+1)*2 : (inIdx+1)*2+2])))
		avg := int16((s0 + s1) / 2)
		binary.LittleEndian.PutUint16(out[outIdx*2:outIdx*2+2], uint16(avg))
		inIdx += 2
		outIdx++
	}
	if inIdx < sampleCount {
		r.pendingSample = int16(binary.LittleEndian.Uint16(pcm[inIdx*2 : inIdx*2+2]))
		r.hasPendingSample = true
	}

	n, err := r.wavFile.Write(out[:outIdx*2])
	if n > 0 {
		r.audioBytes.Add(int64(n))
	}
	if err != nil {
		r.wavWriteErrors.Add(1)
	}
}

func (r *SessionRecorder) patchWAVHeaderIfNeeded() {
	cur := r.audioBytes.Load()
	if cur == r.lastPatchedBytes || r.wavFile == nil {
		return
	}
	header := buildWAVHeader(cur)
	if _, err := r.wavFile.WriteAt(header, 0); err == nil {
		r.lastPatchedBytes = cur
	} else {
		r.wavWriteErrors.Add(1)
	}
}

func (r *SessionRecorder) handleFrame(item frameItem) {
	if r.privacyPaused.Load() || len(item.jpeg) == 0 {
		return
	}
	dHash := item.dHash
	if dHash == 0 {
		if item.decoded != nil {
			if h, err := item.decoded.FrameDiffHash(); err == nil {
				dHash = h
			}
		} else if h, err := vision.FrameDiffHash(item.jpeg); err == nil {
			dHash = h
		}
	}
	if r.hasWrittenFrame && dHash != 0 && r.lastWrittenHash != 0 {
		if bits.OnesCount64(r.lastWrittenHash^dHash) < r.cfg.MinHamming {
			return
		}
	}

	var (
		small []byte
		err   error
	)
	if item.decoded != nil {
		small, err = item.decoded.Downscale(r.cfg.FrameMaxW, r.cfg.FrameMaxH, r.cfg.FrameQuality)
	} else {
		small, err = vision.DownscaleJPEG(item.jpeg, r.cfg.FrameMaxW, r.cfg.FrameMaxH, r.cfg.FrameQuality)
	}
	if err != nil || len(small) == 0 {
		return
	}

	tMs := item.tMs
	if r.hasWrittenFrame && tMs <= r.lastFrameTMs {
		tMs = r.lastFrameTMs + 1
	}
	relFile := fmt.Sprintf("frames/%08d.jpg", tMs)
	absFile := filepath.Join(r.dir, relFile)
	if err := os.WriteFile(absFile, small, 0o600); err != nil {
		return
	}

	rec := FrameRecord{
		TMs:     tMs,
		TSec:    msToSec(tMs),
		FrameID: item.frameID,
		File:    relFile,
	}
	if line, err := json.Marshal(rec); err == nil {
		_, _ = r.framesBuf.Write(line)
		_ = r.framesBuf.WriteByte('\n')
		_ = r.framesBuf.Flush()
	}
	r.recordedFrames = append(r.recordedFrames, rec)
	r.hasWrittenFrame = true
	r.lastWrittenHash = dHash
	r.lastFrameTMs = tMs
	r.frameCount.Add(1)
}

func (r *SessionRecorder) handleSnapshot(item snapshotItem) {
	if r.privacyPaused.Load() || len(item.jpeg) == 0 || item.relFile == "" {
		return
	}
	var (
		img []byte
		err error
	)
	if item.decoded != nil {
		img, err = item.decoded.Downscale(r.cfg.SnapshotMaxW, r.cfg.SnapshotMaxH, r.cfg.SnapshotQuality)
	} else {
		img, err = vision.DownscaleJPEG(item.jpeg, r.cfg.SnapshotMaxW, r.cfg.SnapshotMaxH, r.cfg.SnapshotQuality)
	}
	if err != nil || len(img) == 0 {
		// Fallback to raw bytes if downscale fails on an already-small image.
		img = item.jpeg
	}
	absFile := filepath.Join(r.dir, item.relFile)
	if err := os.WriteFile(absFile, img, 0o600); err != nil {
		return
	}
	r.snapshotCount.Add(1)
}

func (r *SessionRecorder) handleEvent(item eventItem) {
	rec := EventRecord{
		TMs:    item.tMs,
		TSec:   msToSec(item.tMs),
		TS:     item.ts.Format(time.RFC3339Nano),
		Kind:   item.kind,
		Detail: item.detail,
	}
	if line, err := json.Marshal(rec); err == nil {
		_, _ = r.eventsBuf.Write(line)
		_ = r.eventsBuf.WriteByte('\n')
		_ = r.eventsBuf.Flush()
	}
	if r.timelineBuf != nil {
		_, _ = r.timelineBuf.WriteString(formatTimelineLine(rec))
		_ = r.timelineBuf.WriteByte('\n')
		_ = r.timelineBuf.Flush()
	}
	r.recordedEvents = append(r.recordedEvents, rec)
	r.eventCount.Add(1)
}

func (r *SessionRecorder) writeMetaSnapshot(final bool) {
	now := r.clock()
	durMs := now.Sub(r.startedAt).Milliseconds()
	if durMs < 0 {
		durMs = 0
	}
	meta := Meta{
		SessionID:       r.sessionID,
		Dir:             r.dir,
		ServerLogPath:   r.cfg.ServerLogPath,
		StartedAt:       r.startedAt,
		DurationMs:      durMs,
		DurationS:       msToSec(durMs),
		FrameCount:      r.frameCount.Load(),
		SnapshotCount:   r.snapshotCount.Load(),
		AudioBytes:      r.audioBytes.Load(),
		AudioSampleRate: wavSampleRate,
		EventCount:      r.eventCount.Load(),
		DroppedCount:    r.droppedCount.Load(),
		WAVWriteErrors:  r.wavWriteErrors.Load(),
	}
	if final {
		meta.EndedAt = now
	}
	if metaBytes, err := json.MarshalIndent(meta, "", "  "); err == nil {
		metaBytes = append(metaBytes, '\n')
		_ = os.WriteFile(filepath.Join(r.dir, "meta.json"), metaBytes, 0o600)
	}
}

func (r *SessionRecorder) finalizeFiles() error {
	var firstErr error
	recordErr := func(err error) {
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}

	// Patch final WAV header and close mic.wav.
	if r.wavFile != nil {
		header := buildWAVHeader(r.audioBytes.Load())
		if _, err := r.wavFile.WriteAt(header, 0); err != nil {
			r.wavWriteErrors.Add(1)
			recordErr(err)
		}
		recordErr(r.wavFile.Close())
		r.wavFile = nil
	}
	if r.framesBuf != nil {
		recordErr(r.framesBuf.Flush())
	}
	if r.framesFile != nil {
		recordErr(r.framesFile.Close())
		r.framesFile = nil
	}
	if r.eventsBuf != nil {
		recordErr(r.eventsBuf.Flush())
	}
	if r.eventsFile != nil {
		recordErr(r.eventsFile.Close())
		r.eventsFile = nil
	}
	if r.timelineBuf != nil {
		recordErr(r.timelineBuf.Flush())
	}
	if r.timelineFile != nil {
		recordErr(r.timelineFile.Close())
		r.timelineFile = nil
	}

	endedAt := r.clock()
	durMs := endedAt.Sub(r.startedAt).Milliseconds()
	if durMs < 0 {
		durMs = 0
	}
	meta := Meta{
		SessionID:       r.sessionID,
		Dir:             r.dir,
		ServerLogPath:   r.cfg.ServerLogPath,
		StartedAt:       r.startedAt,
		EndedAt:         endedAt,
		DurationMs:      durMs,
		DurationS:       msToSec(durMs),
		FrameCount:      r.frameCount.Load(),
		SnapshotCount:   r.snapshotCount.Load(),
		AudioBytes:      r.audioBytes.Load(),
		AudioSampleRate: wavSampleRate,
		EventCount:      r.eventCount.Load(),
		DroppedCount:    r.droppedCount.Load(),
		WAVWriteErrors:  r.wavWriteErrors.Load(),
	}

	if r.cfg.MuxMP4 && len(r.recordedFrames) > 0 {
		if mp4Name := r.tryMuxMP4(durMs); mp4Name != "" {
			meta.MP4File = mp4Name
		}
	}

	if metaBytes, err := json.MarshalIndent(meta, "", "  "); err == nil {
		metaBytes = append(metaBytes, '\n')
		recordErr(os.WriteFile(filepath.Join(r.dir, "meta.json"), metaBytes, 0o600))
	} else {
		recordErr(err)
	}

	replayHTML, err := buildReplayHTML(meta, r.recordedFrames, r.recordedEvents)
	if err != nil {
		recordErr(err)
	} else {
		recordErr(os.WriteFile(filepath.Join(r.dir, "replay.html"), replayHTML, 0o600))
	}

	pruneRetention(r.cfg.BaseDir, r.dir, r.cfg.MaxSessions, r.cfg.MaxTotalBytes)
	return firstErr
}

func (r *SessionRecorder) tryMuxMP4(totalDurationMs int64) string {
	ffmpegPath, err := exec.LookPath("ffmpeg")
	if err != nil {
		return ""
	}
	concatPath := filepath.Join(r.dir, ".concat.txt")
	var b strings.Builder
	b.WriteString("ffconcat version 1.0\n")
	for i, f := range r.recordedFrames {
		fmt.Fprintf(&b, "file '%s'\n", f.File)
		var durMs int64
		if i+1 < len(r.recordedFrames) {
			durMs = r.recordedFrames[i+1].TMs - f.TMs
		} else {
			durMs = totalDurationMs - f.TMs
		}
		if durMs < 100 {
			durMs = 500
		}
		fmt.Fprintf(&b, "duration %.3f\n", float64(durMs)/1000.0)
	}
	// Repeat final frame per ffmpeg concat demuxer convention.
	last := r.recordedFrames[len(r.recordedFrames)-1]
	fmt.Fprintf(&b, "file '%s'\n", last.File)

	if err := os.WriteFile(concatPath, []byte(b.String()), 0o600); err != nil {
		return ""
	}
	defer func() { _ = os.Remove(concatPath) }()

	outPath := filepath.Join(r.dir, "session.mp4")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	args := []string{
		"-y", "-loglevel", "error",
		"-f", "concat", "-safe", "0", "-i", concatPath,
	}
	if r.audioBytes.Load() > 0 {
		args = append(args, "-i", filepath.Join(r.dir, "mic.wav"))
	}
	args = append(args,
		"-c:v", "libx264", "-preset", "ultrafast", "-crf", "32", "-pix_fmt", "yuv420p",
	)
	if r.audioBytes.Load() > 0 {
		args = append(args, "-c:a", "aac", "-b:a", "32k", "-shortest")
	}
	args = append(args, outPath)

	cmd := exec.CommandContext(ctx, ffmpegPath, args...)
	if err := cmd.Run(); err != nil {
		log.Printf("[adk-computer-use] recorder ffmpeg mux skipped: %v", err)
		_ = os.Remove(outPath)
		return ""
	}
	_ = os.Chmod(outPath, 0o600)
	return "session.mp4"
}

func buildWAVHeader(dataBytes int64) []byte {
	if dataBytes < 0 {
		dataBytes = 0
	}
	const maxUint32 = int64(^uint32(0))
	if dataBytes > maxUint32-36 {
		dataBytes = maxUint32 - 36
	}
	dataLen := uint32(dataBytes)
	riffLen := uint32(36) + dataLen
	byteRate := uint32(wavSampleRate * wavNumChannels * (wavBitsPerSample / 8))
	blockAlign := uint16(wavNumChannels * (wavBitsPerSample / 8))

	h := make([]byte, wavHeaderBytes)
	copy(h[0:4], "RIFF")
	binary.LittleEndian.PutUint32(h[4:8], riffLen)
	copy(h[8:12], "WAVE")
	copy(h[12:16], "fmt ")
	binary.LittleEndian.PutUint32(h[16:20], 16)
	binary.LittleEndian.PutUint16(h[20:22], 1) // PCM
	binary.LittleEndian.PutUint16(h[22:24], wavNumChannels)
	binary.LittleEndian.PutUint32(h[24:28], wavSampleRate)
	binary.LittleEndian.PutUint32(h[28:32], byteRate)
	binary.LittleEndian.PutUint16(h[32:34], blockAlign)
	binary.LittleEndian.PutUint16(h[34:36], wavBitsPerSample)
	copy(h[36:40], "data")
	binary.LittleEndian.PutUint32(h[40:44], dataLen)
	return h
}

func sanitizeSessionShortID(raw string) string {
	clean := strings.TrimSpace(raw)
	if clean == "" {
		return ""
	}
	var b strings.Builder
	for _, r := range clean {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		}
		if b.Len() >= 16 {
			break
		}
	}
	return b.String()
}

func randomShortHex(nBytes int) string {
	buf := make([]byte, nBytes)
	_, _ = rand.Read(buf)
	return hex.EncodeToString(buf)
}

// IsSensitiveKey reports whether a field or store key name indicates a secret
// whose value must not be rendered or logged inline.
func IsSensitiveKey(key string) bool {
	low := strings.ToLower(strings.TrimSpace(key))
	for _, needle := range []string{
		"api_key", "apikey", "token", "password", "passwd",
		"secret", "authorization", "cookie", "credential", "private_key",
	} {
		if strings.Contains(low, needle) {
			return true
		}
	}
	return false
}

func isSensitiveKey(key string) bool {
	return IsSensitiveKey(key)
}

func scrubDetailValue(v any) any {
	switch val := v.(type) {
	case map[string]any:
		return scrubDetailMap(val)
	case map[string]string:
		out := make(map[string]string, len(val))
		for k, elem := range val {
			if isSensitiveKey(k) {
				out[k] = "[REDACTED]"
				continue
			}
			out[k] = ScrubSecrets(elem)
		}
		return out
	case []any:
		out := make([]any, len(val))
		for i, elem := range val {
			out[i] = scrubDetailValue(elem)
		}
		return out
	case []string:
		out := make([]string, len(val))
		for i, elem := range val {
			out[i] = ScrubSecrets(elem)
		}
		return out
	case string:
		return ScrubSecrets(val)
	default:
		return v
	}
}

func scrubDetailMap(in map[string]any) map[string]any {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]any, len(in))
	for k, v := range in {
		if isSensitiveKey(k) {
			out[k] = "[REDACTED]"
			continue
		}
		out[k] = scrubDetailValue(v)
	}
	return out
}

type sessionDirEntry struct {
	path    string
	name    string
	modTime time.Time
	size    int64
}

func pruneRetention(baseDir, keepDir string, maxSessions int, maxTotalBytes int64) {
	if baseDir == "" || (maxSessions <= 0 && maxTotalBytes <= 0) {
		return
	}
	entries, err := os.ReadDir(baseDir)
	if err != nil {
		return
	}
	absKeep, _ := filepath.Abs(keepDir)

	var sessions []sessionDirEntry
	var totalBytes int64
	for _, ent := range entries {
		if !ent.IsDir() || strings.HasPrefix(ent.Name(), ".") {
			continue
		}
		if !ValidSessionID(ent.Name()) {
			continue
		}
		full := filepath.Join(baseDir, ent.Name())
		// Only prune genuine Flight Recorder session directories (never e.g. recordings/evals/).
		if _, errM := os.Stat(filepath.Join(full, "meta.json")); errM != nil {
			if _, errE := os.Stat(filepath.Join(full, "events.jsonl")); errE != nil {
				continue
			}
		}
		info, err := ent.Info()
		if err != nil {
			continue
		}
		sz := dirSizeBytes(full)
		totalBytes += sz
		sessions = append(sessions, sessionDirEntry{
			path:    full,
			name:    ent.Name(),
			modTime: info.ModTime(),
			size:    sz,
		})
	}
	// Oldest first by ModTime, then directory name.
	sort.Slice(sessions, func(i, j int) bool {
		if !sessions[i].modTime.Equal(sessions[j].modTime) {
			return sessions[i].modTime.Before(sessions[j].modTime)
		}
		return sessions[i].name < sessions[j].name
	})

	remaining := len(sessions)
	for _, s := range sessions {
		needCountPrune := maxSessions > 0 && remaining > maxSessions
		needBytesPrune := maxTotalBytes > 0 && totalBytes > maxTotalBytes
		if !needCountPrune && !needBytesPrune {
			break
		}
		absPath, _ := filepath.Abs(s.path)
		if absKeep != "" && absPath == absKeep {
			continue
		}
		if err := os.RemoveAll(s.path); err == nil {
			remaining--
			totalBytes -= s.size
		}
	}
}

func dirSizeBytes(root string) int64 {
	var total int64
	_ = filepath.WalkDir(root, func(_ string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if info, err := d.Info(); err == nil {
			total += info.Size()
		}
		return nil
	})
	return total
}

func msToSec(ms int64) float64 {
	if ms < 0 {
		return 0
	}
	return float64(ms) / 1000.0
}

func sanitizeLabel(raw string) string {
	clean := strings.ToLower(strings.TrimSpace(raw))
	if clean == "" {
		return ""
	}
	var b strings.Builder
	for _, r := range clean {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else if r == ' ' || r == '/' || r == ':' {
			b.WriteByte('_')
		}
		if b.Len() >= 32 {
			break
		}
	}
	return strings.Trim(b.String(), "_-")
}

func formatTimelineLine(rec EventRecord) string {
	prefix := fmt.Sprintf("[+%07.2fs] [%-18s]", rec.TSec, rec.Kind)
	if len(rec.Detail) == 0 {
		return prefix
	}
	var parts []string
	addStr := func(key string) {
		if v, ok := rec.Detail[key]; ok {
			if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
				if len(s) > 220 {
					s = s[:217] + "..."
				}
				parts = append(parts, fmt.Sprintf("%s=%q", key, s))
			}
		}
	}
	addVal := func(key string) {
		if v, ok := rec.Detail[key]; ok && v != nil {
			parts = append(parts, fmt.Sprintf("%s=%v", key, v))
		}
	}
	addSec := func(key string) {
		if v, ok := rec.Detail[key]; ok && v != nil {
			switch n := v.(type) {
			case float64:
				parts = append(parts, fmt.Sprintf("%s=%.2fs", strings.TrimSuffix(key, "_s"), n))
			case float32:
				parts = append(parts, fmt.Sprintf("%s=%.2fs", strings.TrimSuffix(key, "_s"), n))
			case int:
				parts = append(parts, fmt.Sprintf("%s=%ds", strings.TrimSuffix(key, "_s"), n))
			case int64:
				parts = append(parts, fmt.Sprintf("%s=%ds", strings.TrimSuffix(key, "_s"), n))
			}
		}
	}

	switch rec.Kind {
	case "transcript":
		addVal("role")
		addVal("final")
		addStr("text")
	case "planner_start":
		addStr("prompt")
		addVal("initial_model")
		addVal("deep_reasoning")
		addVal("point_only")
		addSec("frame_age_s")
		addStr("screenshot")
	case "planner_step":
		addVal("step")
		addVal("model")
		addVal("thinking")
		addVal("ok")
		addSec("ttft_s")
		addSec("llm_s")
		addSec("exec_s")
		addSec("react_s")
		addSec("frame_age_s")
		addSec("step_total_s")
		addVal("tools")
		addStr("assistant_text")
		addStr("notes")
		addStr("error")
		addStr("screenshot")
	case "planner_tool":
		addVal("step")
		addVal("tool")
		addVal("ok")
		addVal("status")
		addSec("duration_s")
		addVal("visual_change")
		addStr("error")
		addStr("hint")
		if args, ok := rec.Detail["args"]; ok && args != nil {
			if raw, err := json.Marshal(args); err == nil {
				s := string(raw)
				if len(s) > 180 {
					s = s[:177] + "..."
				}
				parts = append(parts, "args="+s)
			}
		}
	case "supervisor_audit":
		addVal("mode")
		addVal("model")
		addSec("latency_s")
		addVal("verdict")
		addVal("veto_count")
		addStr("detail")
		addStr("error")
		addStr("screenshot")
	case "model_failover":
		addVal("event")
		addVal("step")
		addVal("from_model")
		addVal("to_model")
		addVal("attempt")
		addSec("latency_s")
		addStr("reason")
	case "planner_end", "fast_hands":
		addVal("source")
		addVal("model")
		addVal("steps")
		addVal("tool_calls")
		addSec("latency_s")
		addSec("ttft_s")
		addSec("llm_s")
		addSec("exec_s")
		addSec("react_s")
		addVal("tools")
		addStr("text")
		addStr("error")
	case "voice_decisions", "fastpath":
		addVal("source")
		addVal("action")
		addVal("label")
		addVal("matched")
		addVal("directed")
		addVal("deep")
		addSec("latency_s")
		addStr("text")
	default:
		if raw, err := json.Marshal(rec.Detail); err == nil {
			s := string(raw)
			if len(s) > 260 {
				s = s[:257] + "..."
			}
			parts = append(parts, s)
		}
	}
	if len(parts) == 0 {
		if raw, err := json.Marshal(rec.Detail); err == nil {
			parts = append(parts, string(raw))
		}
	}
	return prefix + " " + strings.Join(parts, " ")
}

func buildReplayHTML(meta Meta, frames []FrameRecord, events []EventRecord) ([]byte, error) {
	payload := struct {
		Meta   Meta          `json:"meta"`
		Frames []FrameRecord `json:"frames"`
		Events []EventRecord `json:"events"`
	}{
		Meta:   meta,
		Frames: frames,
		Events: events,
	}
	if payload.Frames == nil {
		payload.Frames = []FrameRecord{}
	}
	if payload.Events == nil {
		payload.Events = []EventRecord{}
	}
	rawJSON, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	// Prevent closing </script> tags inside embedded JSON data.
	safeJSON := strings.ReplaceAll(string(rawJSON), "</", `<\/`)

	var b strings.Builder
	b.WriteString(`<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>ADK Computer Use Session Replay</title>
<style>
  :root { color-scheme: dark; --bg: #0f1115; --card: #171b22; --line: #28303d; --fg: #e6ebf2; --muted: #8b95a5; --accent: #5ba4ff; --ok: #46d18a; --warn: #f5b942; --err: #ff6b6b; }
  * { box-sizing: border-box; }
  body { margin: 0; font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, sans-serif; background: var(--bg); color: var(--fg); }
  header { padding: 12px 18px; border-bottom: 1px solid var(--line); display: flex; justify-content: space-between; align-items: center; gap: 12px; flex-wrap: wrap; }
  header h1 { margin: 0; font-size: 16px; font-weight: 600; }
  #meta-line { font-size: 12px; color: var(--muted); }
  main { display: grid; grid-template-columns: minmax(320px, 1.4fr) minmax(300px, 1fr); gap: 14px; padding: 14px; height: calc(100vh - 54px); }
  @media (max-width: 900px) { main { grid-template-columns: 1fr; height: auto; } }
  .panel { background: var(--card); border: 1px solid var(--line); border-radius: 10px; display: flex; flex-direction: column; overflow: hidden; }
  .stage { position: relative; flex: 1; display: flex; align-items: center; justify-content: center; background: #090b0e; min-height: 260px; padding: 8px; }
  #frame-img { max-width: 100%; max-height: 100%; border-radius: 6px; object-fit: contain; display: none; }
  #frame-empty { color: var(--muted); font-size: 13px; }
  #frame-badge { position: absolute; top: 10px; left: 10px; background: rgba(15, 17, 21, 0.85); border: 1px solid var(--line); border-radius: 999px; padding: 3px 10px; font-size: 11px; color: var(--fg); font-family: ui-monospace, SFMono-Regular, Menlo, monospace; display: none; }
  .controls { padding: 10px 12px; border-top: 1px solid var(--line); display: flex; flex-direction: column; gap: 8px; }
  .row { display: flex; align-items: center; gap: 10px; flex-wrap: wrap; }
  audio { flex: 1; min-width: 200px; height: 34px; }
  input[type="range"] { width: 100%; accent-color: var(--accent); }
  select { background: var(--bg); color: var(--fg); border: 1px solid var(--line); border-radius: 6px; padding: 4px 8px; font-size: 12px; }
  #time-label { font-family: ui-monospace, SFMono-Regular, Menlo, monospace; font-size: 12px; color: var(--muted); }
  .events-head { padding: 10px 12px; border-bottom: 1px solid var(--line); font-size: 13px; font-weight: 600; display: flex; flex-direction: column; gap: 8px; }
  .events-head-row { display: flex; justify-content: space-between; align-items: center; }
  .filters { display: flex; flex-wrap: wrap; gap: 5px; }
  .chip { background: var(--bg); color: var(--muted); border: 1px solid var(--line); border-radius: 999px; padding: 2px 9px; font-size: 11px; cursor: pointer; }
  .chip.active { color: var(--fg); border-color: var(--accent); background: rgba(91, 164, 255, 0.16); }
  #event-list { flex: 1; overflow-y: auto; padding: 6px; display: flex; flex-direction: column; gap: 4px; }
  .ev { text-align: left; width: 100%; border: 1px solid transparent; background: transparent; color: var(--fg); border-radius: 6px; padding: 6px 8px; cursor: pointer; font-size: 12px; display: flex; flex-direction: column; gap: 2px; }
  .ev:hover { background: rgba(91, 164, 255, 0.08); border-color: var(--line); }
  .ev.active { background: rgba(91, 164, 255, 0.16); border-color: var(--accent); }
  .ev-top { display: flex; justify-content: space-between; gap: 8px; font-family: ui-monospace, SFMono-Regular, Menlo, monospace; }
  .ev-kind { color: var(--accent); font-weight: 600; }
  .ev-kind.err { color: var(--err); }
  .ev-kind.sup { color: var(--warn); }
  .ev-kind.ok { color: var(--ok); }
  .ev-time { color: var(--muted); }
  .ev-detail { color: var(--muted); white-space: pre-wrap; word-break: break-word; font-size: 11px; }
</style>
</head>
<body>
<header>
  <h1>ADK Computer Use Session Replay</h1>
  <div id="meta-line"></div>
</header>
<main>
  <section class="panel">
    <div class="stage">
      <img id="frame-img" alt="Recorded screen frame">
      <div id="frame-badge"></div>
      <div id="frame-empty">No frames recorded</div>
    </div>
    <div class="controls">
      <div class="row">
        <audio id="audio" controls preload="metadata" src="mic.wav"></audio>
        <label for="rate" style="font-size:12px;color:var(--muted);">Speed</label>
        <select id="rate">
          <option value="1">1.0x</option>
          <option value="1.5">1.5x</option>
          <option value="2">2.0x</option>
        </select>
        <span id="time-label">00:00.0</span>
      </div>
      <input id="scrubber" type="range" min="0" max="1000" value="0" step="10">
    </div>
  </section>
  <section class="panel">
    <div class="events-head">
      <div class="events-head-row">
        <span>Timeline Events</span>
        <span id="event-count" style="color:var(--muted);font-weight:400;"></span>
      </div>
      <div class="filters" id="filter-bar"></div>
    </div>
    <div id="event-list"></div>
  </section>
</main>
<script type="application/json" id="replay-data">`)
	b.WriteString(safeJSON)
	b.WriteString(`</script>
<script>
(function () {
  var dataEl = document.getElementById("replay-data");
  var data = JSON.parse(dataEl.textContent || "{}");
  var meta = data.meta || {};
  var frames = Array.isArray(data.frames) ? data.frames : [];
  var events = Array.isArray(data.events) ? data.events : [];

  var metaLine = document.getElementById("meta-line");
  var frameImg = document.getElementById("frame-img");
  var frameBadge = document.getElementById("frame-badge");
  var frameEmpty = document.getElementById("frame-empty");
  var audioEl = document.getElementById("audio");
  var rateEl = document.getElementById("rate");
  var scrubber = document.getElementById("scrubber");
  var timeLabel = document.getElementById("time-label");
  var filterBar = document.getElementById("filter-bar");
  var eventList = document.getElementById("event-list");
  var eventCount = document.getElementById("event-count");

  function fmtMs(ms) {
    var totalSec = Math.max(0, ms) / 1000;
    var mins = Math.floor(totalSec / 60);
    var secs = (totalSec % 60).toFixed(2).padStart(5, "0");
    return String(mins).padStart(2, "0") + ":" + secs + " (+" + totalSec.toFixed(2) + "s)";
  }

  var maxMs = Number(meta.duration_ms) || 0;
  if (frames.length > 0) {
    maxMs = Math.max(maxMs, frames[frames.length - 1].t_ms || 0);
  }
  if (events.length > 0) {
    maxMs = Math.max(maxMs, events[events.length - 1].t_ms || 0);
  }
  scrubber.max = String(Math.max(100, maxMs));
  var snapCount = Number(meta.snapshot_count) || 0;
  metaLine.textContent = "Session " + (meta.session_id || "") + " • " + (maxMs / 1000).toFixed(2) + "s • " + frames.length + " frames • " + snapCount + " snapshots • " + events.length + " events";

  var filterDefs = [
    { id: "all", label: "All", match: function () { return true; } },
    { id: "transcript", label: "Transcripts", match: function (k) { return k === "transcript" || k === "transcript_filtered"; } },
    { id: "steps", label: "Steps", match: function (k) { return k === "planner_start" || k === "planner_step" || k === "planner_end" || k === "fast_hands"; } },
    { id: "tools", label: "Tools", match: function (k) { return k === "planner_tool" || k === "action_committed" || k === "planner_fastpath"; } },
    { id: "supervisor", label: "Supervisor", match: function (k) { return k === "supervisor_audit" || k === "advisor_thought"; } },
    { id: "errors", label: "Errors/Failover", match: function (k) { return k === "model_failover" || k === "error" || k === "safety" || k === "interrupted"; } },
    { id: "decisions", label: "Decisions", match: function (k) { return k === "voice_decisions" || k === "fastpath" || k === "ambient_ignored"; } }
  ];
  var activeFilter = "all";
  var filterButtons = {};
  var eventRows = [];
  var pinnedSnapshot = "";

  function applyFilter(fid) {
    activeFilter = fid;
    var def = filterDefs[0];
    for (var i = 0; i < filterDefs.length; i++) {
      if (filterDefs[i].id === fid) def = filterDefs[i];
      if (filterButtons[filterDefs[i].id]) {
        filterButtons[filterDefs[i].id].classList.toggle("active", filterDefs[i].id === fid);
      }
    }
    var visible = 0;
    for (var j = 0; j < eventRows.length; j++) {
      var show = def.match(eventRows[j].kind);
      eventRows[j].el.style.display = show ? "flex" : "none";
      if (show) visible++;
    }
    eventCount.textContent = visible + " / " + events.length;
  }

  for (var fIdx = 0; fIdx < filterDefs.length; fIdx++) {
    (function (fd) {
      var c = document.createElement("button");
      c.type = "button";
      c.className = "chip" + (fd.id === activeFilter ? " active" : "");
      c.textContent = fd.label;
      c.addEventListener("click", function () { applyFilter(fd.id); });
      filterBar.appendChild(c);
      filterButtons[fd.id] = c;
    })(filterDefs[fIdx]);
  }

  function showImage(src, badge) {
    if (!src) return;
    frameImg.src = src;
    frameImg.style.display = "block";
    frameEmpty.style.display = "none";
    if (badge) {
      frameBadge.textContent = badge;
      frameBadge.style.display = "block";
    } else {
      frameBadge.style.display = "none";
    }
  }

  for (var i = 0; i < events.length; i++) {
    (function (ev) {
      var kind = ev.kind || "event";
      var btn = document.createElement("button");
      btn.type = "button";
      btn.className = "ev";
      var top = document.createElement("div");
      top.className = "ev-top";
      var kindSpan = document.createElement("span");
      kindSpan.className = "ev-kind";
      if (kind === "error" || kind === "model_failover") {
        kindSpan.classList.add("err");
      } else if (kind === "supervisor_audit") {
        kindSpan.classList.add("sup");
      } else if (kind === "transcript" || kind === "planner_end") {
        kindSpan.classList.add("ok");
      }
      var hasShot = ev.detail && typeof ev.detail.screenshot === "string" && ev.detail.screenshot.length > 0;
      kindSpan.textContent = kind + (hasShot ? " [img]" : "");
      var timeSpan = document.createElement("span");
      timeSpan.className = "ev-time";
      var secText = "+" + ((ev.t_ms || 0) / 1000).toFixed(2) + "s";
      if (ev.detail && typeof ev.detail.step_total_s === "number") {
        secText += " · " + ev.detail.step_total_s.toFixed(2) + "s";
      } else if (ev.detail && typeof ev.detail.latency_s === "number") {
        secText += " · " + ev.detail.latency_s.toFixed(2) + "s";
      } else if (ev.detail && typeof ev.detail.duration_s === "number") {
        secText += " · " + ev.detail.duration_s.toFixed(2) + "s";
      }
      timeSpan.textContent = secText;
      top.appendChild(kindSpan);
      top.appendChild(timeSpan);
      btn.appendChild(top);
      if (ev.detail && Object.keys(ev.detail).length > 0) {
        var det = document.createElement("div");
        det.className = "ev-detail";
        det.textContent = JSON.stringify(ev.detail);
        btn.appendChild(det);
      }
      btn.addEventListener("click", function () {
        if (hasShot) {
          pinnedSnapshot = ev.detail.screenshot;
          showImage(pinnedSnapshot, "Snapshot · " + kind + " @ +" + ((ev.t_ms || 0) / 1000).toFixed(2) + "s");
        } else {
          pinnedSnapshot = "";
        }
        seekToMs(ev.t_ms || 0, true);
      });
      eventList.appendChild(btn);
      eventRows.push({ el: btn, tMs: ev.t_ms || 0, kind: kind });
    })(events[i]);
  }
  applyFilter("all");

  var lastFrameFile = "";
  function findFrameAt(tMs) {
    if (frames.length === 0) return null;
    var lo = 0, hi = frames.length - 1, best = 0;
    while (lo <= hi) {
      var mid = (lo + hi) >> 1;
      if ((frames[mid].t_ms || 0) <= tMs) {
        best = mid;
        lo = mid + 1;
      } else {
        hi = mid - 1;
      }
    }
    return frames[best];
  }

  function renderAtMs(tMs) {
    timeLabel.textContent = fmtMs(tMs);
    scrubber.value = String(Math.min(maxMs, Math.max(0, Math.round(tMs))));
    if (!pinnedSnapshot) {
      var f = findFrameAt(tMs);
      if (f && f.file && lastFrameFile !== f.file) {
        lastFrameFile = f.file;
        showImage(f.file, "Frame #" + (f.frame_id || 0) + " @ +" + ((f.t_ms || 0) / 1000).toFixed(2) + "s");
      }
    }
    var activeIdx = -1;
    for (var i = 0; i < eventRows.length; i++) {
      if (eventRows[i].tMs <= tMs) {
        activeIdx = i;
      }
      eventRows[i].el.classList.remove("active");
    }
    if (activeIdx >= 0) {
      eventRows[activeIdx].el.classList.add("active");
    }
  }

  function seekToMs(tMs, syncAudio) {
    renderAtMs(tMs);
    if (syncAudio && audioEl && Number.isFinite(audioEl.duration) && audioEl.duration > 0) {
      audioEl.currentTime = Math.min(audioEl.duration, Math.max(0, tMs / 1000));
    }
  }

  audioEl.addEventListener("timeupdate", function () {
    pinnedSnapshot = "";
    renderAtMs((audioEl.currentTime || 0) * 1000);
  });
  audioEl.addEventListener("seeked", function () {
    renderAtMs((audioEl.currentTime || 0) * 1000);
  });
  scrubber.addEventListener("input", function () {
    pinnedSnapshot = "";
    seekToMs(Number(scrubber.value) || 0, true);
  });
  rateEl.addEventListener("change", function () {
    audioEl.playbackRate = Number(rateEl.value) || 1;
  });

  renderAtMs(0);
})();
</script>
</body>
</html>
`)
	return []byte(b.String()), nil
}
