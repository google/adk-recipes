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

package recorder

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/adk-recipes/contrib/go/computer-use/internal/vision"
)

func makeTestFrameJPEG(t *testing.T, w, h, pattern int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			var v uint8
			switch pattern % 4 {
			case 0:
				if x < w/2 {
					v = 240
				} else {
					v = 20
				}
			case 1:
				if y < h/2 {
					v = 240
				} else {
					v = 20
				}
			case 2:
				if (x/32+y/32)%2 == 0 {
					v = 235
				} else {
					v = 25
				}
			default:
				if x*h > y*w {
					v = 240
				} else {
					v = 20
				}
			}
			img.SetRGBA(x, y, color.RGBA{R: v, G: v, B: 255 - v/2, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 80}); err != nil {
		t.Fatalf("encode test jpeg: %v", err)
	}
	return buf.Bytes()
}

func TestRecorderEnabledEnv(t *testing.T) {
	t.Setenv("ADK_COMPUTER_USE_RECORD_SESSION", "")
	if !Enabled() {
		t.Fatal("expected Enabled() default true")
	}
	for _, off := range []string{"0", "false", "FALSE", "no", "off"} {
		t.Setenv("ADK_COMPUTER_USE_RECORD_SESSION", off)
		if Enabled() {
			t.Fatalf("expected Enabled()=false for %q", off)
		}
	}
	t.Setenv("ADK_COMPUTER_USE_RECORD_SESSION", "1")
	if !Enabled() {
		t.Fatal("expected Enabled()=true for 1")
	}
}

func TestRecorderAudioDownsampleWAVHeaderAndPeriodicPatch(t *testing.T) {
	t.Parallel()
	baseDir := t.TempDir()

	rec, err := Start(Config{
		BaseDir:       baseDir,
		SessionID:     "wavtest",
		WAVPatchEvery: 20 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	// Build 16 kHz PCM samples: pairs (1000, 3000) -> avg 2000; (-4000, -2000) -> avg -3000;
	// split across an odd sample boundary (3 samples + 5 samples = 8 input -> 4 output samples).
	inSamples := []int16{1000, 3000, -4000, -2000, 600, 1400, 0, 100}
	pcm := make([]byte, len(inSamples)*2)
	for i, s := range inSamples {
		binary.LittleEndian.PutUint16(pcm[i*2:i*2+2], uint16(s))
	}
	rec.RecordAudioPCM16k(pcm[:6]) // 3 samples (odd!)
	rec.RecordAudioPCM16k(pcm[6:]) // 5 samples

	// Wait for periodic header patch BEFORE Close() to confirm mid-session playability.
	wavPath := filepath.Join(rec.Dir(), "mic.wav")
	deadline := time.Now().Add(time.Second)
	patched := false
	for time.Now().Before(deadline) {
		raw, readErr := os.ReadFile(wavPath)
		if readErr == nil && len(raw) >= wavHeaderBytes {
			dataLen := binary.LittleEndian.Uint32(raw[40:44])
			if dataLen == 8 {
				patched = true
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !patched {
		t.Fatal("expected periodic WAV header patch before Close()")
	}

	if err := rec.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	raw, err := os.ReadFile(wavPath)
	if err != nil {
		t.Fatalf("read mic.wav: %v", err)
	}
	if len(raw) != wavHeaderBytes+8 {
		t.Fatalf("expected mic.wav length %d (44 header + 8 data bytes), got %d", wavHeaderBytes+8, len(raw))
	}
	if string(raw[0:4]) != "RIFF" || string(raw[8:12]) != "WAVE" || string(raw[12:16]) != "fmt " ||
		string(raw[36:40]) != "data" {
		t.Fatalf("invalid WAV header tags: %q %q %q %q", raw[0:4], raw[8:12], raw[12:16], raw[36:40])
	}
	if riffSize := binary.LittleEndian.Uint32(raw[4:8]); riffSize != 36+8 {
		t.Fatalf("expected RIFF size 44, got %d", riffSize)
	}
	if audioFmt := binary.LittleEndian.Uint16(raw[20:22]); audioFmt != 1 {
		t.Fatalf("expected PCM format=1, got %d", audioFmt)
	}
	if channels := binary.LittleEndian.Uint16(raw[22:24]); channels != 1 {
		t.Fatalf("expected mono channels=1, got %d", channels)
	}
	if sampleRate := binary.LittleEndian.Uint32(raw[24:28]); sampleRate != 8000 {
		t.Fatalf("expected 8000 Hz sample rate, got %d", sampleRate)
	}
	if byteRate := binary.LittleEndian.Uint32(raw[28:32]); byteRate != 16000 {
		t.Fatalf("expected 16000 byte rate, got %d", byteRate)
	}
	if bitsPerSample := binary.LittleEndian.Uint16(raw[34:36]); bitsPerSample != 16 {
		t.Fatalf("expected 16 bits/sample, got %d", bitsPerSample)
	}
	if dataSize := binary.LittleEndian.Uint32(raw[40:44]); dataSize != 8 {
		t.Fatalf("expected data chunk size 8, got %d", dataSize)
	}

	wantSamples := []int16{2000, -3000, 1000, 50}
	for i, want := range wantSamples {
		got := int16(binary.LittleEndian.Uint16(raw[wavHeaderBytes+i*2 : wavHeaderBytes+i*2+2]))
		if got != want {
			t.Fatalf("sample[%d]: expected %d, got %d", i, want, got)
		}
	}
}

func TestRecorderFramesDownscaleDedupeRateLimitAndPrivacyPause(t *testing.T) {
	t.Parallel()
	baseDir := t.TempDir()

	var clkMu sync.Mutex
	now := time.Date(2026, 12, 16, 1, 30, 0, 0, time.UTC)
	clock := func() time.Time {
		clkMu.Lock()
		defer clkMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clkMu.Lock()
		now = now.Add(d)
		clkMu.Unlock()
	}

	rec, err := Start(Config{
		BaseDir:     baseDir,
		SessionID:   "frametest",
		MinFrameGap: 500 * time.Millisecond,
		MinHamming:  2,
		Clock:       clock,
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	f0Bytes := makeTestFrameJPEG(t, 1280, 720, 0)
	f1Bytes := makeTestFrameJPEG(t, 1280, 720, 1)
	f2Bytes := makeTestFrameJPEG(t, 1280, 720, 2)
	f0Dec := vision.NewDecodedFrame(f0Bytes)
	f1Dec := vision.NewDecodedFrame(f1Bytes)
	f2Dec := vision.NewDecodedFrame(f2Bytes)
	h0, _ := f0Dec.FrameDiffHash()
	h1, _ := f1Dec.FrameDiffHash()
	h2, _ := f2Dec.FrameDiffHash()

	// 1. First frame recorded at t=0ms.
	rec.RecordFrame(1, f0Bytes, f0Dec, h0)

	// 2. Frame at t=200ms (<500ms min gap) -> skipped by <=2 fps rate limit!
	advance(200 * time.Millisecond)
	rec.RecordFrame(2, f1Bytes, f1Dec, h1)

	// 3. Duplicate frame at t=800ms (Hamming=0 < 2) -> skipped!
	advance(600 * time.Millisecond)
	rec.RecordFrame(3, f0Bytes, f0Dec, h0)

	// 4. Distinct frame at t=1400ms while privacy-paused -> skipped!
	advance(600 * time.Millisecond)
	rec.SetPrivacyPaused(true)
	if !rec.IsPrivacyPaused() {
		t.Fatal("expected IsPrivacyPaused()=true")
	}
	rec.RecordFrame(4, f1Bytes, f1Dec, h1)

	// 5. Unpause and push distinct frame at t=2000ms -> recorded!
	rec.SetPrivacyPaused(false)
	advance(600 * time.Millisecond)
	rec.RecordFrame(5, f2Bytes, f2Dec, h2)

	if err := rec.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Verify frames.jsonl has exactly 2 frames (frame 1 and frame 5) and both are <=480x300.
	framesFile, err := os.Open(filepath.Join(rec.Dir(), "frames.jsonl"))
	if err != nil {
		t.Fatalf("open frames.jsonl: %v", err)
	}
	defer func() { _ = framesFile.Close() }()

	var records []FrameRecord
	sc := bufio.NewScanner(framesFile)
	for sc.Scan() {
		var fr FrameRecord
		if err := json.Unmarshal(sc.Bytes(), &fr); err != nil {
			t.Fatalf("parse frames.jsonl line: %v", err)
		}
		records = append(records, fr)
	}
	if len(records) != 2 {
		t.Fatalf(
			"expected exactly 2 recorded frames (rate-limit + dedupe + privacy pause skipped others), got %d: %+v",
			len(records),
			records,
		)
	}
	if records[0].FrameID != 1 || records[1].FrameID != 5 {
		t.Fatalf("expected FrameIDs [1, 5], got [%d, %d]", records[0].FrameID, records[1].FrameID)
	}
	for _, fr := range records {
		abs := filepath.Join(rec.Dir(), fr.File)
		data, err := os.ReadFile(abs)
		if err != nil {
			t.Fatalf("read saved frame %s: %v", abs, err)
		}
		cfg, err := jpeg.DecodeConfig(bytes.NewReader(data))
		if err != nil {
			t.Fatalf("decode saved frame %s: %v", abs, err)
		}
		if cfg.Width > 480 || cfg.Height > 300 {
			t.Fatalf("expected low-res frame <=480x300, got %dx%d", cfg.Width, cfg.Height)
		}
	}
}

func TestRecorderEventsSecretScrubbingMetaAndReplayHTML(t *testing.T) {
	t.Parallel()
	baseDir := t.TempDir()

	rec, err := Start(Config{
		BaseDir:   baseDir,
		SessionID: "evtest",
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	rec.RecordEvent("transcript", map[string]any{
		"role":         "user",
		"text":         "Open docs </script><img onerror=alert(1)>",
		"api_key":      "super-secret-key",
		"access_token": "tok-12345",
		"password":     "hunter2",
		"nested": map[string]any{
			"client_secret": "nested-secret",
			"inline_key":    "AIzaSyDummyKeyValue1234567890ABCD",
			"safe_note":     "hello",
		},
	})

	if err := rec.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// 1. Verify events.jsonl scrubbed all sensitive keys and inline keys.
	eventsRaw, err := os.ReadFile(filepath.Join(rec.Dir(), "events.jsonl"))
	if err != nil {
		t.Fatalf("read events.jsonl: %v", err)
	}
	eventsText := string(eventsRaw)
	for _, forbidden := range []string{"super-secret-key", "tok-12345", "hunter2", "nested-secret", "AIzaSyDummyKeyValue1234567890ABCD"} {
		if strings.Contains(eventsText, forbidden) {
			t.Fatalf("events.jsonl leaked secret %q: %s", forbidden, eventsText)
		}
	}
	if !strings.Contains(eventsText, "[REDACTED]") || !strings.Contains(eventsText, `"safe_note":"hello"`) {
		t.Fatalf("unexpected scrubbed events.jsonl: %s", eventsText)
	}

	// 2. Verify meta.json.
	metaRaw, err := os.ReadFile(filepath.Join(rec.Dir(), "meta.json"))
	if err != nil {
		t.Fatalf("read meta.json: %v", err)
	}
	var meta Meta
	if err := json.Unmarshal(metaRaw, &meta); err != nil {
		t.Fatalf("parse meta.json: %v", err)
	}
	if meta.EventCount != 1 || meta.AudioSampleRate != 8000 {
		t.Fatalf("unexpected meta.json: %+v", meta)
	}

	// 3. Verify replay.html uses safe DOM APIs ONLY (zero innerHTML / outerHTML / document.write)
	// and escapes embedded </script> sequences safely.
	htmlRaw, err := os.ReadFile(filepath.Join(rec.Dir(), "replay.html"))
	if err != nil {
		t.Fatalf("read replay.html: %v", err)
	}
	html := string(htmlRaw)
	for _, forbidden := range []string{"innerHTML", "outerHTML", "document.write", "super-secret-key", "</script><img"} {
		if strings.Contains(html, forbidden) {
			t.Fatalf("replay.html contains forbidden string %q", forbidden)
		}
	}
	for _, required := range []string{`src="mic.wav"`, `createElement`, `textContent`, `\u003c/script\u003e`} {
		if !strings.Contains(html, required) {
			t.Fatalf("replay.html missing required string %q", required)
		}
	}
}

func TestRecorderRetentionPruningMaxSessions(t *testing.T) {
	t.Parallel()
	baseDir := t.TempDir()

	baseTime := time.Date(2026, 12, 16, 1, 0, 0, 0, time.UTC)
	var dirs []string
	for i := 0; i < 4; i++ {
		ts := baseTime.Add(time.Duration(i) * time.Minute)
		rec, err := Start(Config{
			BaseDir:     baseDir,
			SessionID:   fmt.Sprintf("s%d", i),
			MaxSessions: 2,
			Clock:       func() time.Time { return ts },
		})
		if err != nil {
			t.Fatalf("Start(%d): %v", i, err)
		}
		dir := rec.Dir()
		dirs = append(dirs, dir)
		if err := rec.Close(); err != nil {
			t.Fatalf("Close(%d): %v", i, err)
		}
		// Ensure deterministic filesystem ModTime order across fast filesystems.
		_ = os.Chtimes(dir, ts, ts)
	}

	entries, err := os.ReadDir(baseDir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("expected MaxSessions=2 retention to keep exactly 2 newest dirs, got %d", len(entries))
	}
	for _, oldDir := range dirs[:2] {
		if _, err := os.Stat(oldDir); !os.IsNotExist(err) {
			t.Fatalf("expected old session dir %s to be pruned", oldDir)
		}
	}
	for _, newDir := range dirs[2:] {
		if _, err := os.Stat(newDir); err != nil {
			t.Fatalf("expected newest session dir %s to be retained: %v", newDir, err)
		}
	}
}

func TestRecorderConcurrentRaceSafetyAndCleanClose(t *testing.T) {
	t.Parallel()
	baseDir := t.TempDir()

	rec, err := Start(Config{
		BaseDir:       baseDir,
		SessionID:     "race",
		MinFrameGap:   5 * time.Millisecond,
		WAVPatchEvery: 15 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	frames := [][]byte{
		makeTestFrameJPEG(t, 640, 360, 0),
		makeTestFrameJPEG(t, 640, 360, 1),
		makeTestFrameJPEG(t, 640, 360, 2),
		makeTestFrameJPEG(t, 640, 360, 3),
	}
	pcm := make([]byte, 320)

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		id := g
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				switch id % 4 {
				case 0:
					rec.RecordAudioPCM16k(pcm)
				case 1:
					f := frames[(id+i)%len(frames)]
					rec.RecordFrame(int64(i+1), f, nil, uint64(i+1)*0x0f0f0f0f)
				case 2:
					rec.RecordEvent("action_committed", map[string]any{
						"worker": id,
						"iter":   i,
						"token":  "never-leak",
					})
				default:
					rec.SetPrivacyPaused(i%5 == 0)
					_ = rec.Stats()
				}
			}
		}()
	}

	time.Sleep(15 * time.Millisecond)
	if err := rec.Close(); err != nil {
		t.Fatalf("Close 1: %v", err)
	}
	// Idempotent second Close() while goroutines may still be finishing calls.
	if err := rec.Close(); err != nil {
		t.Fatalf("Close 2: %v", err)
	}
	wg.Wait()

	for _, name := range []string{"mic.wav", "frames.jsonl", "events.jsonl", "timeline.txt", "meta.json", "replay.html"} {
		if _, err := os.Stat(filepath.Join(rec.Dir(), name)); err != nil {
			t.Fatalf("expected artifact %s present after Close(): %v", name, err)
		}
	}
}

func TestRecorderSnapshotsTimelineAndLiveCrashResilience(t *testing.T) {
	t.Parallel()
	baseDir := t.TempDir()

	var clkMu sync.Mutex
	now := time.Date(2026, 12, 16, 10, 30, 0, 0, time.UTC)
	clock := func() time.Time {
		clkMu.Lock()
		defer clkMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clkMu.Lock()
		now = now.Add(d)
		clkMu.Unlock()
	}

	rec, err := Start(Config{
		BaseDir:       baseDir,
		SessionID:     "snapdev",
		ServerLogPath: "/tmp/server.log",
		Clock:         clock,
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	// Initial meta.json must already exist immediately after Start for crash resilience.
	if _, err := os.Stat(filepath.Join(rec.Dir(), "meta.json")); err != nil {
		t.Fatalf("expected crash-resilient initial meta.json before Close: %v", err)
	}

	f0 := makeTestFrameJPEG(t, 1600, 1000, 1)
	advance(1250 * time.Millisecond)
	snap1 := rec.RecordSnapshot("planner_step", 42, f0, nil)
	if !strings.HasPrefix(snap1, "snapshots/") || !strings.HasSuffix(snap1, ".jpg") {
		t.Fatalf("expected snapshots/*.jpg path, got %q", snap1)
	}
	// Rapid second snapshot (<50ms later) must NOT be dropped by ambient 500ms rate limit.
	advance(20 * time.Millisecond)
	snap2 := rec.RecordSnapshot("supervisor_audit", 43, f0, nil)
	if snap2 == "" || snap2 == snap1 {
		t.Fatalf("expected distinct second snapshot, got %q (first=%q)", snap2, snap1)
	}
	// Privacy pause must block snapshots.
	rec.SetPrivacyPaused(true)
	if blocked := rec.RecordSnapshot("vault_secret", 44, f0, nil); blocked != "" {
		t.Fatalf("expected empty snapshot path while privacy-paused, got %q", blocked)
	}
	rec.SetPrivacyPaused(false)

	rec.RecordEvent("planner_step", map[string]any{
		"step":         1,
		"model":        "gemini-3.8-flash",
		"ok":           true,
		"ttft_s":       1.23,
		"llm_s":        1.85,
		"exec_s":       0.21,
		"step_total_s": 2.06,
		"tools":        []string{"triple_click"},
		"screenshot":   snap1,
	})

	// Wait briefly for live flush BEFORE Close() so tailing timeline.txt / events.jsonl works live.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		raw, err := os.ReadFile(filepath.Join(rec.Dir(), "timeline.txt"))
		if err == nil && strings.Contains(string(raw), "planner_step") {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	liveTimeline, err := os.ReadFile(filepath.Join(rec.Dir(), "timeline.txt"))
	if err != nil {
		t.Fatalf("read live timeline.txt: %v", err)
	}
	if !strings.Contains(string(liveTimeline), "[+0001.27s]") ||
		!strings.Contains(string(liveTimeline), "gemini-3.8-flash") ||
		!strings.Contains(string(liveTimeline), snap1) {
		t.Fatalf("unexpected live timeline.txt:\n%s", string(liveTimeline))
	}

	if err := rec.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Verify snapshots are readable crisp resolution (<=1024x660 and larger than 480px wide).
	for _, rel := range []string{snap1, snap2} {
		data, err := os.ReadFile(filepath.Join(rec.Dir(), rel))
		if err != nil {
			t.Fatalf("read snapshot %s: %v", rel, err)
		}
		cfg, err := jpeg.DecodeConfig(bytes.NewReader(data))
		if err != nil {
			t.Fatalf("decode snapshot %s: %v", rel, err)
		}
		if cfg.Width <= 480 || cfg.Width > 1024 || cfg.Height > 660 {
			t.Fatalf("expected readable crisp snapshot (480 < W <= 1024, H <= 660), got %dx%d", cfg.Width, cfg.Height)
		}
	}

	metaRaw, err := os.ReadFile(filepath.Join(rec.Dir(), "meta.json"))
	if err != nil {
		t.Fatalf("read meta.json: %v", err)
	}
	var meta Meta
	if err := json.Unmarshal(metaRaw, &meta); err != nil {
		t.Fatalf("unmarshal meta.json: %v", err)
	}
	if meta.SnapshotCount != 2 || meta.ServerLogPath != "/tmp/server.log" || meta.DurationS <= 0 {
		t.Fatalf("unexpected meta.json: %+v", meta)
	}

	htmlRaw, err := os.ReadFile(filepath.Join(rec.Dir(), "replay.html"))
	if err != nil {
		t.Fatalf("read replay.html: %v", err)
	}
	html := string(htmlRaw)
	for _, forbidden := range []string{"innerHTML", "outerHTML", "document.write"} {
		if strings.Contains(html, forbidden) {
			t.Fatalf("replay.html contains forbidden %q", forbidden)
		}
	}
	if !strings.Contains(html, "filter-bar") || !strings.Contains(html, snap1) {
		t.Fatalf("expected upgraded replay.html with filter-bar and snapshot link %q", snap1)
	}
}

func TestRecorderDefensiveJPEGCopyWAVWriteErrorsAndConcurrentClose(t *testing.T) {
	t.Parallel()
	baseDir := t.TempDir()
	rec, err := Start(Config{
		BaseDir:   baseDir,
		SessionID: "harden",
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	// 1. Defensive JPEG copy even when decoded != nil: mutating caller buffer must not corrupt recorded snapshot.
	orig := makeTestFrameJPEG(t, 640, 400, 7)
	buf := append([]byte(nil), orig...)
	dec := vision.NewDecodedFrame(orig)
	snapRel := rec.RecordSnapshot("copy_check", 1, buf, dec)
	if snapRel == "" {
		t.Fatal("expected non-empty snapshot path")
	}
	// Mutate caller's slice immediately after enqueue.
	for i := range buf {
		buf[i] = 0xAA
	}
	rec.RecordFrame(1, buf, dec, 0x123456789abcdef0)

	// 2. Concurrent producers racing with Close() must never race or drop items uncounted.
	var enqueued atomic.Int64
	var wg sync.WaitGroup
	for g := 0; g < 6; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			pcm := make([]byte, 320)
			for i := 0; i < 40; i++ {
				rec.RecordEvent("race_ev", map[string]any{"g": id, "i": i})
				rec.RecordAudioPCM16k(pcm)
				enqueued.Add(1)
			}
		}(g)
	}
	time.Sleep(2 * time.Millisecond)
	if err := rec.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	wg.Wait()

	// Snapshot written cleanly as valid JPEG despite caller buffer mutation.
	snapBytes, err := os.ReadFile(filepath.Join(rec.Dir(), snapRel))
	if err != nil {
		t.Fatalf("read snapshot: %v", err)
	}
	if _, err := jpeg.DecodeConfig(bytes.NewReader(snapBytes)); err != nil {
		t.Fatalf("recorded snapshot corrupted by caller mutation: %v", err)
	}

	// 3. WAV write errors are counted instead of silently discarded.
	rec2, err := Start(Config{
		BaseDir:   t.TempDir(),
		SessionID: "waverr",
	})
	if err != nil {
		t.Fatalf("Start rec2: %v", err)
	}
	// Force wavFile write error by closing the underlying file descriptor before handleAudio.
	_ = rec2.wavFile.Close()
	rec2.RecordAudioPCM16k(make([]byte, 640))
	_ = rec2.Close()
	if rec2.Stats().WAVWriteErrors == 0 {
		t.Fatal("expected WAVWriteErrors > 0 when wavFile write fails")
	}
}
