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

package hostcore

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/google/adk-recipes/contrib/go/computer-use/internal/protocol"
)

func TestBezierPathAndScaleNorm(t *testing.T) {
	// 4K and QHD normalized coordinate scaling.
	scaleTests := []struct {
		nx, ny, w, h int
		wantX, wantY int
	}{
		{0, 0, 3840, 2160, 0, 0},
		{1000, 1000, 3840, 2160, 3839, 2159},
		{500, 500, 3840, 2160, 1920, 1080},
		{1000, 1000, 2560, 1440, 2559, 1439},
		{500, 500, 2560, 1440, 1280, 720},
		{-25, 1500, 1920, 1080, 0, 1079},
		{500, 500, 0, 0, 640, 360}, // defaults to 1280x720
	}
	for _, tc := range scaleTests {
		gotX, gotY := ScaleNorm(tc.nx, tc.ny, tc.w, tc.h)
		if gotX != tc.wantX || gotY != tc.wantY {
			t.Errorf("ScaleNorm(%d,%d,%d,%d) = (%d,%d), want (%d,%d)",
				tc.nx, tc.ny, tc.w, tc.h, gotX, gotY, tc.wantX, tc.wantY)
		}
	}

	// Cubic Bezier paths across all speeds.
	speeds := []struct {
		speed     protocol.ActionSpeed
		wantSteps int
	}{
		{protocol.ActionSpeedDeliberate, 20},
		{protocol.ActionSpeedBalanced, 12},
		{protocol.ActionSpeedFast, 6},
	}
	for _, tc := range speeds {
		pts, delay := BezierPath(Point{X: 100, Y: 100}, Point{X: 700, Y: 400}, tc.speed)
		if len(pts) != tc.wantSteps {
			t.Fatalf("speed %q: got %d points, want %d", tc.speed, len(pts), tc.wantSteps)
		}
		if delay <= 0 {
			t.Fatalf("speed %q: expected positive step delay, got %v", tc.speed, delay)
		}
		last := pts[len(pts)-1]
		if last != (Point{X: 700, Y: 400}) {
			t.Fatalf("speed %q: final point = %+v, want (700,400)", tc.speed, last)
		}
		mid := pts[len(pts)/2]
		chordY := 100 + (400-100)*float64(mid.X-100)/float64(700-100)
		if float64(mid.Y) == chordY {
			t.Fatalf("speed %q: expected bowed Bezier midpoint, got collinear %+v", tc.speed, mid)
		}
	}

	// Sub-2px travel collapses to single immediate step.
	shortPts, shortDelay := BezierPath(Point{X: 50, Y: 50}, Point{X: 50, Y: 51}, protocol.ActionSpeedBalanced)
	if len(shortPts) != 1 || shortPts[0] != (Point{X: 50, Y: 51}) || shortDelay != 0 {
		t.Fatalf("short move = (%+v, %v), want ([(50,51)], 0)", shortPts, shortDelay)
	}
}

func TestYieldTrackerWithFakeClock(t *testing.T) {
	if tol, err := ParsePointerTolerance(
		"sensitive",
	); err != nil || tol != ToleranceSensitive ||
		tol.ThresholdPx() != 5 {
		t.Fatalf("sensitive parse = (%q, %v)", tol, err)
	}
	if tol, err := ParsePointerTolerance(
		"standard",
	); err != nil || tol != ToleranceStandard ||
		tol.ThresholdPx() != 28 {
		t.Fatalf("standard parse = (%q, %v)", tol, err)
	}
	if tol, err := ParsePointerTolerance(
		"controller",
	); err != nil || tol != ToleranceController ||
		tol.ThresholdPx() != 36 {
		t.Fatalf("controller parse = (%q, %v)", tol, err)
	}
	if tol, err := ParsePointerTolerance("bogus"); err == nil || tol != ToleranceStandard {
		t.Fatalf("bogus parse = (%q, %v), want (standard, err)", tol, err)
	}

	t.Run("sensitive 5px and standard 28px thresholds", func(t *testing.T) {
		now := time.Unix(1_700_000_000, 0)
		tr := NewYieldTracker(ToleranceSensitive, WithClock(func() time.Time { return now }))

		if ev := tr.Update(Point{100, 100}, false); ev != YieldNone {
			t.Fatalf("anchor sample = %v", ev)
		}
		now = now.Add(50 * time.Millisecond)
		if ev := tr.Update(Point{105, 100}, false); ev != YieldNone {
			t.Fatalf("5px move should not yield in sensitive mode, got %v", ev)
		}
		now = now.Add(50 * time.Millisecond)
		if ev := tr.Update(Point{106, 100}, false); ev != YieldYielded {
			t.Fatalf("6px move should yield in sensitive mode, got %v", ev)
		}

		tr.Reset()
		tr.SetTolerance(ToleranceStandard)
		tr.Update(Point{200, 200}, false)
		now = now.Add(50 * time.Millisecond)
		if ev := tr.Update(Point{228, 200}, false); ev != YieldNone {
			t.Fatalf("28px move should not yield in standard mode, got %v", ev)
		}
		now = now.Add(50 * time.Millisecond)
		if ev := tr.Update(Point{229, 200}, false); ev != YieldYielded {
			t.Fatalf("29px move should yield in standard mode, got %v", ev)
		}
	})

	t.Run("controller 36px + 25px/s drift anchor capped at 64px + gamepad ignore", func(t *testing.T) {
		now := time.Unix(1_700_000_000, 0)
		tr := NewYieldTracker(ToleranceController, WithClock(func() time.Time { return now }))
		tr.Update(Point{500, 500}, true)

		// 32 steps of +2px per 100ms (20 px/s <= 25 px/s) = 64px total -> absorbed.
		for step := 1; step <= 32; step++ {
			now = now.Add(100 * time.Millisecond)
			if ev := tr.Update(Point{500 + step*2, 500}, true); ev != YieldNone {
				t.Fatalf("step %d (%dpx at 20px/s) unexpectedly yielded: %v", step, step*2, ev)
			}
		}
		// 66px > 64px cap -> yields!
		now = now.Add(100 * time.Millisecond)
		if ev := tr.Update(Point{566, 500}, true); ev != YieldYielded {
			t.Fatalf("66px cumulative drift must yield, got %v", ev)
		}

		// Idle auto-resume after 1.5s.
		now = now.Add(1400 * time.Millisecond)
		if ev := tr.Update(Point{566, 500}, false); ev != YieldNone {
			t.Fatalf("should remain yielded at 1.4s, got %v", ev)
		}
		now = now.Add(100 * time.Millisecond)
		if ev := tr.Update(Point{566, 500}, false); ev != YieldResumed {
			t.Fatalf("expected YieldResumed at 1.5s, got %v", ev)
		}

		// Fast human flick (>36px, >25px/s) yields immediately.
		now = now.Add(50 * time.Millisecond)
		if ev := tr.Update(Point{606, 500}, false); ev != YieldYielded {
			t.Fatalf("fast 40px flick must yield immediately, got %v", ev)
		}
	})

	t.Run("synthetic grace suppression and concurrent safety", func(t *testing.T) {
		var mu sync.Mutex
		now := time.Unix(1_700_000_000, 0)
		clock := func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return now
		}
		advance := func(d time.Duration) {
			mu.Lock()
			now = now.Add(d)
			mu.Unlock()
		}

		tr := NewYieldTracker(ToleranceStandard, WithClock(clock))
		tr.Update(Point{100, 100}, false)

		advance(100 * time.Millisecond)
		tr.NoteSyntheticMove()

		advance(100 * time.Millisecond)
		if ev := tr.Update(Point{700, 400}, false); ev != YieldNone {
			t.Fatalf("sample inside 250ms grace yielded: %v", ev)
		}
		advance(140 * time.Millisecond)
		if ev := tr.Update(Point{750, 420}, false); ev != YieldNone {
			t.Fatalf("sample at 240ms after synthetic move yielded: %v", ev)
		}
		// Post-grace sample re-anchors cleanly without yielding.
		advance(20 * time.Millisecond)
		if ev := tr.Update(Point{750, 420}, false); ev != YieldNone {
			t.Fatalf("post-grace re-anchor yielded: %v", ev)
		}
		// Real physical move after grace yields.
		advance(50 * time.Millisecond)
		if ev := tr.Update(Point{780, 420}, false); ev != YieldYielded {
			t.Fatalf("30px physical move after grace did not yield: %v", ev)
		}

		// Exercise concurrent readers/writers under -race.
		var wg sync.WaitGroup
		for i := 0; i < 4; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for j := 0; j < 20; j++ {
					tr.Update(Point{780, 420}, false)
					_ = tr.IsYielded()
					_ = tr.Tolerance()
				}
			}()
		}
		wg.Wait()
	})
}

func TestCredsPersistence0600(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "host_cred.json")
	want := Creds{
		HostID:    "host-123",
		Secret:    "super-secret-token",
		ServerURL: "http://127.0.0.1:4848/",
		HostName:  "devbox",
	}
	if err := SaveCreds(path, want); err != nil {
		t.Fatalf("SaveCreds: %v", err)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat creds: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("credential perm = %04o, want 0600", perm)
	}

	got, err := LoadCreds(path)
	if err != nil {
		t.Fatalf("LoadCreds: %v", err)
	}
	if got.HostID != want.HostID || got.Secret != want.Secret || got.ServerURL != "http://127.0.0.1:4848" ||
		got.HostName != want.HostName {
		t.Fatalf("LoadCreds = %+v, want %+v", got, want)
	}

	// Incomplete credential rejected.
	badPath := filepath.Join(t.TempDir(), "bad.json")
	_ = os.WriteFile(badPath, []byte(`{"host_id":"only-id"}`), 0o600)
	if _, err := LoadCreds(badPath); err == nil {
		t.Fatal("expected error for incomplete credential file")
	}
}

func TestPairWithServerAndDialAuthenticatedWS(t *testing.T) {
	const (
		pairID = "pair-core-1"
		code   = "918273"
		hostID = "host-core-1"
		secret = "0123456789abcdef0123456789abcdef" //gitleaks:allow
		nonce  = "fedcba9876543210"
	)

	var (
		mu         sync.Mutex
		approved   bool
		gotHello   map[string]any
		rejectNext bool
	)

	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/pair/start", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"pair_id": pairID, "code": code})
	})
	mux.HandleFunc("POST /api/pair/approve", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		approved = true
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "approved"})
	})
	mux.HandleFunc("GET /api/pair/poll/"+pairID, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		ok := approved
		mu.Unlock()
		if !ok {
			_ = json.NewEncoder(w).Encode(map[string]string{"status": "pending"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{
			"status":  "paired",
			"host_id": hostID,
			"secret":  secret,
		})
	})
	mux.HandleFunc("GET /host", func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = c.CloseNow() }()
		ctx := r.Context()

		_, helloRaw, err := c.Read(ctx)
		if err != nil {
			return
		}
		var hello map[string]any
		_ = json.Unmarshal(helloRaw, &hello)
		mu.Lock()
		gotHello = hello
		reject := rejectNext
		mu.Unlock()

		_ = c.Write(ctx, websocket.MessageText, []byte(`{"type":"challenge","challenge":"`+nonce+`"}`))
		_, authRaw, err := c.Read(ctx)
		if err != nil {
			return
		}
		var auth struct {
			HostID    string `json:"host_id"`
			Signature string `json:"signature"`
		}
		_ = json.Unmarshal(authRaw, &auth)
		if reject || !protocol.VerifyChallenge(auth.HostID, secret, nonce, auth.Signature) {
			_ = c.Write(ctx, websocket.MessageText, []byte(`{"type":"auth_error"}`))
			return
		}
		_ = c.Write(ctx, websocket.MessageText, []byte(`{"type":"auth_ok"}`))
		<-ctx.Done()
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	var printedCode string
	creds, err := PairWithServer(
		ctx,
		srv.Client(),
		srv.URL,
		"core-host",
		"linux",
		func(c string) { printedCode = c },
		WithAutoApproveLocal(true),
		WithPollInterval(5*time.Millisecond),
	)
	if err != nil {
		t.Fatalf("PairWithServer: %v", err)
	}
	if printedCode != code {
		t.Fatalf("onCode got %q, want %q", printedCode, code)
	}
	if creds.HostID != hostID || creds.Secret != secret || creds.ServerURL != srv.URL {
		t.Fatalf("unexpected creds: %+v", creds)
	}

	wsURL, err := HTTPToWSURL(srv.URL, "/host")
	if err != nil || !strings.HasPrefix(wsURL, "ws://") || !strings.HasSuffix(wsURL, "/host") {
		t.Fatalf("HTTPToWSURL = (%q, %v)", wsURL, err)
	}
	if wssURL, err := HTTPToWSURL(
		"https://computer_use.example/base/",
		"/frames",
	); err != nil ||
		wssURL != "wss://computer_use.example/base/frames" {
		t.Fatalf("HTTPToWSURL https = (%q, %v)", wssURL, err)
	}

	conn, err := DialAuthenticatedWS(ctx, wsURL, creds, map[string]any{
		"platform":     "linux",
		"capabilities": []string{"request_frame"},
	})
	if err != nil {
		t.Fatalf("DialAuthenticatedWS: %v", err)
	}
	_ = conn.CloseNow()

	mu.Lock()
	platform := gotHello["platform"]
	rejectNext = true
	mu.Unlock()
	if platform != "linux" {
		t.Fatalf("hello platform = %v, want linux", platform)
	}

	if _, err := DialAuthenticatedWS(
		ctx,
		wsURL,
		creds,
		map[string]any{"platform": "linux"},
	); !errors.Is(
		err,
		ErrAuthRejected,
	) {
		t.Fatalf("expected ErrAuthRejected, got %v", err)
	}
}

func makeFastRGBA(w, h int, c1, c2 color.RGBA) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	halfW := w / 2
	halfH := h / 2
	topRow := make([]byte, w*4)
	botRow := make([]byte, w*4)
	for x := 0; x < w; x++ {
		ct, cb := c1, c2
		if x >= halfW {
			ct, cb = c2, c1
		}
		off := x * 4
		topRow[off+0], topRow[off+1], topRow[off+2], topRow[off+3] = ct.R, ct.G, ct.B, 255
		botRow[off+0], botRow[off+1], botRow[off+2], botRow[off+3] = cb.R, cb.G, cb.B, 255
	}
	for y := 0; y < h; y++ {
		row := topRow
		if y >= halfH {
			row = botRow
		}
		copy(img.Pix[y*img.Stride:], row)
	}
	return img
}

func TestNormalizeFrameAndVerifyCropDHash(t *testing.T) {
	// 1. Hi-res JPEG (320x180) downscaled to maxWidth=160 preserves nativeW=320, nativeH=180.
	srcImg := makeFastRGBA(320, 180, color.RGBA{20, 80, 220, 255}, color.RGBA{220, 60, 30, 255})
	var jpegBuf bytes.Buffer
	if err := jpeg.Encode(&jpegBuf, srcImg, &jpeg.Options{Quality: 85}); err != nil {
		t.Fatalf("encode jpeg: %v", err)
	}

	out, nativeW, nativeH, outW, outH, decoded, err := NormalizeFrame(jpegBuf.Bytes(), 160, 80*1024)
	if err != nil {
		t.Fatalf("NormalizeFrame JPEG: %v", err)
	}
	if nativeW != 320 || nativeH != 180 {
		t.Fatalf("native = %dx%d, want 320x180", nativeW, nativeH)
	}
	if outW != 160 || outH != 90 {
		t.Fatalf("out = %dx%d, want 160x90", outW, outH)
	}
	if !protocol.IsValidJPEG(out) || decoded == nil {
		t.Fatalf("expected valid JPEG and non-nil DecodedFrame")
	}

	// 2. PNG input decodes and normalizes to valid JPEG while preserving native dimensions.
	var pngBuf bytes.Buffer
	if err := png.Encode(
		&pngBuf,
		makeFastRGBA(200, 100, color.RGBA{10, 200, 50, 255}, color.RGBA{240, 200, 10, 255}),
	); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	pngOut, pnW, pnH, poW, poH, pngDec, err := NormalizeFrame(pngBuf.Bytes(), 100, 80*1024)
	if err != nil {
		t.Fatalf("NormalizeFrame PNG: %v", err)
	}
	if pnW != 200 || pnH != 100 || poW != 100 || poH != 50 || !protocol.IsValidJPEG(pngOut) || pngDec == nil {
		t.Fatalf("PNG normalize = native %dx%d out %dx%d valid=%v", pnW, pnH, poW, poH, protocol.IsValidJPEG(pngOut))
	}

	// 3. VerifyCropDHash allows <= DefaultDHashMaxDist and rejects larger Hamming distance.
	h1, err := decoded.CropDHash(500, 500, 128)
	if err != nil {
		t.Fatalf("decoded.CropDHash: %v", err)
	}
	if err := VerifyCropDHash("", h1); err != nil {
		t.Fatalf("empty expected hash should pass: %v", err)
	}
	if err := VerifyCropDHash(h1, h1); err != nil {
		t.Fatalf("identical hash should pass: %v", err)
	}
	// Flip all 64 bits -> distance 64 > 8.
	if err := VerifyCropDHash(
		"0000000000000000",
		"ffffffffffffffff",
	); err == nil ||
		!strings.Contains(err.Error(), "target changed before commit") {
		t.Fatalf("expected commit-time dHash abort error, got %v", err)
	}
}

func TestTypingChunkDelayAndChunkTextRunes(t *testing.T) {
	if got := TypingChunkDelay(protocol.ActionSpeedDeliberate); got != 35*time.Millisecond {
		t.Fatalf("deliberate TypingChunkDelay = %v, want 35ms", got)
	}
	if got := TypingChunkDelay(protocol.ActionSpeedBalanced); got != 10*time.Millisecond {
		t.Fatalf("balanced TypingChunkDelay = %v, want 10ms", got)
	}
	if got := TypingChunkDelay(protocol.ActionSpeedFast); got != 0 {
		t.Fatalf("fast TypingChunkDelay = %v, want 0", got)
	}
	if got := TypingChunkDelay(""); got != 10*time.Millisecond {
		t.Fatalf("empty default TypingChunkDelay = %v, want 10ms", got)
	}

	chunks := ChunkTextRunes("hello 世界😀🚀!", 4)
	if strings.Join(chunks, "") != "hello 世界😀🚀!" {
		t.Fatalf("ChunkTextRunes round-trip mismatch: %q", chunks)
	}
	if len(chunks) != 3 {
		t.Fatalf("got %d chunks, want 3 (%v)", len(chunks), chunks)
	}
}

func TestSaveRegionPNGAndSaveRecordingGIF(t *testing.T) {
	if dir := ClipOutputDir(); dir == "" {
		t.Fatal("ClipOutputDir returned empty path")
	}

	// ParseCaptureClipSpec normalization & clamping.
	specRec, err := ParseCaptureClipSpec(map[string]any{"kind": "recording", "duration_s": 12.0})
	if err != nil || specRec.Kind != "recording" || specRec.DurationS != 5.0 {
		t.Fatalf("ParseCaptureClipSpec high duration = (%+v, %v), want 5.0s", specRec, err)
	}
	specLow, err := ParseCaptureClipSpec(map[string]any{"kind": "recording", "duration_s": 0.2})
	if err != nil || specLow.DurationS != 1.0 {
		t.Fatalf("ParseCaptureClipSpec low duration = (%+v, %v), want 1.0s", specLow, err)
	}
	if _, err := ParseCaptureClipSpec(map[string]any{"kind": "bogus"}); err == nil {
		t.Fatal("expected error for bogus capture_clip kind")
	}

	outDir := t.TempDir()
	frame1Img := makeFastRGBA(800, 400, color.RGBA{20, 90, 220, 255}, color.RGBA{230, 80, 40, 255})
	frame2Img := makeFastRGBA(800, 400, color.RGBA{30, 200, 80, 255}, color.RGBA{240, 210, 30, 255})
	var j1, j2 bytes.Buffer
	if err := jpeg.Encode(&j1, frame1Img, &jpeg.Options{Quality: 85}); err != nil {
		t.Fatalf("encode j1: %v", err)
	}
	if err := jpeg.Encode(&j2, frame2Img, &jpeg.Options{Quality: 85}); err != nil {
		t.Fatalf("encode j2: %v", err)
	}

	// 1. Full screenshot PNG (w<=0 || h<=0).
	fullPath, fullB64, fw, fh, err := SaveRegionPNG(j1.Bytes(), 0, 0, 0, 0, outDir)
	if err != nil {
		t.Fatalf("SaveRegionPNG full: %v", err)
	}
	if fw != 800 || fh != 400 {
		t.Fatalf("full PNG dims = %dx%d, want 800x400", fw, fh)
	}
	if !strings.HasPrefix(filepath.Base(fullPath), "adk-computer-use-clip-") || !strings.HasSuffix(fullPath, ".png") {
		t.Fatalf("unexpected PNG filename %q", fullPath)
	}
	rawFull, err := os.ReadFile(fullPath)
	if err != nil || !bytes.HasPrefix(rawFull, []byte{0x89, 'P', 'N', 'G'}) {
		t.Fatalf("invalid saved full PNG (%d bytes, err=%v)", len(rawFull), err)
	}
	thumbBytes, err := base64.StdEncoding.DecodeString(fullB64)
	if err != nil || !bytes.HasPrefix(thumbBytes, []byte{0x89, 'P', 'N', 'G'}) {
		t.Fatalf("invalid base64 PNG thumbnail (err=%v)", err)
	}

	// 2. Normalized region crop (250, 250, 500, 500 -> 400x200).
	cropPath, cropB64, cw, ch, err := SaveRegionPNG(j1.Bytes(), 250, 250, 500, 500, outDir)
	if err != nil {
		t.Fatalf("SaveRegionPNG region: %v", err)
	}
	if cw != 400 || ch != 200 {
		t.Fatalf("region PNG dims = %dx%d, want 400x200", cw, ch)
	}
	if cropB64 == "" {
		t.Fatal("expected non-empty crop base64 PNG")
	}
	decCrop, err := png.Decode(bytes.NewReader(mustReadFile(t, cropPath)))
	if err != nil || decCrop.Bounds().Dx() != 400 || decCrop.Bounds().Dy() != 200 {
		t.Fatalf("decoded crop PNG = %v (err=%v), want 400x200", decCrop, err)
	}

	// 3. Animated GIF recording downscaled from 800x400 to 640x320.
	gifPath, count, err := SaveRecordingGIF([][]byte{j1.Bytes(), j2.Bytes()}, 20, outDir)
	if err != nil {
		t.Fatalf("SaveRecordingGIF: %v", err)
	}
	if count != 2 {
		t.Fatalf("GIF frame count = %d, want 2", count)
	}
	if !strings.HasPrefix(filepath.Base(gifPath), "adk-computer-use-recording-") ||
		!strings.HasSuffix(gifPath, ".gif") {
		t.Fatalf("unexpected GIF filename %q", gifPath)
	}
	anim, err := gif.DecodeAll(bytes.NewReader(mustReadFile(t, gifPath)))
	if err != nil {
		t.Fatalf("gif.DecodeAll: %v", err)
	}
	if len(anim.Image) != 2 || anim.Config.Width != 640 || anim.Config.Height != 320 {
		t.Fatalf(
			"decoded GIF frames=%d dims=%dx%d, want 2 frames 640x320",
			len(anim.Image),
			anim.Config.Width,
			anim.Config.Height,
		)
	}
}

func mustReadFile(t *testing.T, p string) []byte {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("read %s: %v", p, err)
	}
	return b
}

func TestHostcoreClipPermsWSSchemeAndEmptyChallengeNonce(t *testing.T) {
	// 1. Clip files are written 0600 and writeExclusive0600 refuses overwrite (O_EXCL).
	outDir := filepath.Join(t.TempDir(), "clips")
	img := image.NewRGBA(image.Rect(0, 0, 32, 32))
	var jpg bytes.Buffer
	if err := jpeg.Encode(&jpg, img, &jpeg.Options{Quality: 80}); err != nil {
		t.Fatalf("encode jpeg: %v", err)
	}
	pngPath, _, _, _, err := SaveRegionPNG(jpg.Bytes(), 0, 0, 0, 0, outDir)
	if err != nil {
		t.Fatalf("SaveRegionPNG: %v", err)
	}
	gifPath, _, err := SaveRecordingGIF([][]byte{jpg.Bytes()}, 20, outDir)
	if err != nil {
		t.Fatalf("SaveRecordingGIF: %v", err)
	}
	for _, p := range []string{pngPath, gifPath} {
		info, err := os.Stat(p)
		if err != nil {
			t.Fatalf("Stat %s: %v", p, err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("clip %s perms = %04o, want 0600", p, perm)
		}
	}
	dirInfo, err := os.Stat(outDir)
	if err != nil {
		t.Fatalf("Stat outDir: %v", err)
	}
	if perm := dirInfo.Mode().Perm(); perm != 0o700 {
		t.Fatalf("outDir perms = %04o, want 0700", perm)
	}
	if err := writeExclusive0600(pngPath, []byte("overwrite")); !errors.Is(err, os.ErrExist) {
		t.Fatalf("expected os.ErrExist on O_EXCL overwrite, got %v", err)
	}

	// 2. HTTPToWSURL rejects non-http/ws schemes.
	for _, bad := range []string{"ftp://127.0.0.1:4848", "javascript://alert(1)", "file:///tmp/x", "://127.0.0.1"} {
		if got, err := HTTPToWSURL(bad, "/host"); err == nil {
			t.Fatalf("HTTPToWSURL(%q) = %q, want error", bad, got)
		}
	}

	// 3. DialAuthenticatedWS rejects empty challenge nonce.
	emptyNonceSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		_, _, _ = conn.Read(r.Context()) // read hello
		_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"type":"challenge","nonce":""}`))
		time.Sleep(100 * time.Millisecond)
	}))
	defer emptyNonceSrv.Close()

	wsAddr, err := HTTPToWSURL(emptyNonceSrv.URL, "/host")
	if err != nil {
		t.Fatalf("HTTPToWSURL: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if conn, err := DialAuthenticatedWS(ctx, wsAddr, Creds{HostID: "h1", Secret: "s1"}, nil); err == nil {
		_ = conn.CloseNow()
		t.Fatal("expected DialAuthenticatedWS to reject empty challenge nonce")
	}
}

func TestClipOutputDirPrefersXDGRuntimeAndUserCacheOverTmp(t *testing.T) {
	tmpHome := t.TempDir()
	xdgDir := filepath.Join(t.TempDir(), "xdg-run")
	if err := os.MkdirAll(xdgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", tmpHome)
	t.Setenv("XDG_RUNTIME_DIR", xdgDir)

	got := ClipOutputDir()
	wantXDG := filepath.Join(xdgDir, "adk-computer-use", "clips")
	if got != wantXDG {
		t.Fatalf("ClipOutputDir() with XDG_RUNTIME_DIR = %q, want %q", got, wantXDG)
	}
	if info, err := os.Stat(got); err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 {
		t.Fatalf("expected 0700 dir at %q, stat=(%v, %v)", got, info, err)
	}

	t.Setenv("XDG_RUNTIME_DIR", "")
	gotCache := ClipOutputDir()
	wantCache := filepath.Join(tmpHome, ".cache", "adk-computer-use", "clips")
	if gotCache != wantCache {
		t.Fatalf("ClipOutputDir() fallback to ~/.cache = %q, want %q", gotCache, wantCache)
	}
	if info, err := os.Stat(gotCache); err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 {
		t.Fatalf("expected 0700 dir at %q, stat=(%v, %v)", gotCache, info, err)
	}
}

// makeHighEntropyRGBA creates a deterministic high-frequency texture that
// produces large JPEG payloads at high quality so quality stepping is exercised.
func makeHighEntropyRGBA(w, h int) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	state := uint32(0x12345678)
	for i := 0; i < len(img.Pix); i += 4 {
		state ^= state << 13
		state ^= state >> 17
		state ^= state << 5
		img.Pix[i+0] = uint8(state)
		img.Pix[i+1] = uint8(state >> 8)
		img.Pix[i+2] = uint8(state >> 16)
		img.Pix[i+3] = 0xFF
	}
	return img
}

func TestNormalizeImageSingleResizeAndProportionalQuality(t *testing.T) {
	// 1. Unit-check proportional rung jump helper.
	if got := selectNextQualityIndex(100, 100); got != 0 {
		t.Fatalf("selectNextQualityIndex(100,100) = %d, want 0", got)
	}
	if got := selectNextQualityIndex(110, 100); got != 1 {
		t.Fatalf("selectNextQualityIndex(110,100) = %d, want 1 (q=60)", got)
	}
	if got := selectNextQualityIndex(150, 100); got != 2 {
		t.Fatalf("selectNextQualityIndex(150,100) = %d, want 2 (q=45)", got)
	}
	if got := selectNextQualityIndex(200, 100); got != 3 {
		t.Fatalf("selectNextQualityIndex(200,100) = %d, want 3 (q=35)", got)
	}
	if got := selectNextQualityIndex(300, 100); got != 4 {
		t.Fatalf("selectNextQualityIndex(300,100) = %d, want 4 (q=25)", got)
	}

	// 2. High-entropy 1600x900 image downscaled to maxWidth=1280 with a tight
	// byte budget must resize ONCE and jump straight to a lower quality rung
	// instead of stepping linearly through every rung.
	src := makeHighEntropyRGBA(1600, 900)
	var resizeCount int
	var quals []int
	onNormalizeResize = func() { resizeCount++ }
	onNormalizeJPEGEnc = func(q int) { quals = append(quals, q) }
	defer func() {
		onNormalizeResize = nil
		onNormalizeJPEGEnc = nil
	}()

	out, nativeW, nativeH, outW, outH, dec, err := NormalizeImage(src, 1280, protocol.MaxJPEGFrameBytes)
	if err != nil {
		t.Fatalf("NormalizeImage(256KB): %v", err)
	}
	if nativeW != 1600 || nativeH != 900 || outW != 1280 || outH != 720 {
		t.Fatalf("dims = native %dx%d out %dx%d, want 1600x900 -> 1280x720", nativeW, nativeH, outW, outH)
	}
	if len(out) > protocol.MaxJPEGFrameBytes {
		t.Fatalf("encoded frame %d bytes exceeds MaxJPEGFrameBytes (%d)", len(out), protocol.MaxJPEGFrameBytes)
	}
	if resizeCount != 1 {
		t.Fatalf("expected exactly 1 resize pass, got %d (quals=%v)", resizeCount, quals)
	}
	if len(quals) < 2 || quals[0] != 75 {
		t.Fatalf("expected first encode at q=75 followed by proportional jump, got quals=%v", quals)
	}
	// Proportional jump must skip q=60 when the first encode far exceeds budget.
	if quals[1] >= 60 {
		t.Fatalf("expected proportional quality jump below 60 on dense noise image, got quals=%v", quals)
	}
	if dec == nil || !protocol.IsValidJPEG(out) {
		t.Fatalf("expected valid JPEG and DecodedFrame")
	}

	// 3. Initial and commit-time crop dHashes computed through NormalizeImage match.
	h1, err := dec.CropDHash(500, 500, 128)
	if err != nil {
		t.Fatalf("first CropDHash: %v", err)
	}
	_, _, _, _, _, dec2, err := NormalizeImage(src, 1280, protocol.MaxJPEGFrameBytes)
	if err != nil {
		t.Fatalf("second NormalizeImage: %v", err)
	}
	h2, err := dec2.CropDHash(500, 500, 128)
	if err != nil {
		t.Fatalf("second CropDHash: %v", err)
	}
	if err := VerifyCropDHash(h1, h2); err != nil {
		t.Fatalf("identical source crop dHash diverged across NormalizeImage calls: %v", err)
	}

	// 4. maxBytes <= 0 or > MaxJPEGFrameBytes still enforces protocol.MaxJPEGFrameBytes.
	outCap, _, _, _, _, _, err := NormalizeImage(src, 1280, 0)
	if err != nil {
		t.Fatalf("NormalizeImage(maxBytes=0): %v", err)
	}
	if len(outCap) > protocol.MaxJPEGFrameBytes {
		t.Fatalf("maxBytes=0 produced %d bytes > MaxJPEGFrameBytes (%d)", len(outCap), protocol.MaxJPEGFrameBytes)
	}
}

func TestYieldTrackerForceYieldAndCheckIdleResume(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	tr := NewYieldTracker(
		ToleranceStandard,
		WithClock(func() time.Time { return now }),
		WithIdleResume(500*time.Millisecond),
	)

	// First physical click/key yields once.
	if ev := tr.ForceYield(); ev != YieldYielded {
		t.Fatalf("first ForceYield = %v, want YieldYielded", ev)
	}
	if !tr.IsYielded() {
		t.Fatal("expected IsYielded=true after ForceYield")
	}
	// Repeated physical clicks/keys while yielded must not re-emit YieldYielded,
	// and must refresh the idle timer.
	now = now.Add(400 * time.Millisecond)
	if ev := tr.ForceYield(); ev != YieldNone {
		t.Fatalf("repeat ForceYield = %v, want YieldNone", ev)
	}
	now = now.Add(400 * time.Millisecond)
	if ev := tr.CheckIdleResume(); ev != YieldNone {
		t.Fatalf("CheckIdleResume at 400ms after repeat = %v, want YieldNone", ev)
	}
	now = now.Add(150 * time.Millisecond)
	if ev := tr.CheckIdleResume(); ev != YieldResumed {
		t.Fatalf("CheckIdleResume at 550ms = %v, want YieldResumed", ev)
	}
	if tr.IsYielded() {
		t.Fatal("expected IsYielded=false after CheckIdleResume")
	}

	// Synthetic grace suppresses ForceYield.
	tr.NoteSyntheticMove()
	now = now.Add(100 * time.Millisecond)
	if ev := tr.ForceYield(); ev != YieldNone {
		t.Fatalf("ForceYield during synthetic grace = %v, want YieldNone", ev)
	}
}

func TestWaitForChangeSpecAndRegionStats(t *testing.T) {
	spec := ParseWaitForChangeSpec(map[string]any{
		"radius":       500, // clamped to 200
		"timeout_ms":   50,  // clamped to 200
		"threshold":    18.5,
		"then_click":   true,
		"click_x":      700,
		"click_y":      300,
		"then_key":     " ",
		"step_click_x": 120,
		"step_click_y": 880,
		"max_steps":    100, // clamped to 60
	}, 400, 600, true, true)
	if spec.WatchX != 400 || spec.WatchY != 600 || spec.Radius != 200 || spec.TimeoutMs != 200 ||
		spec.Threshold != 18.5 || !spec.ThenClick || spec.ClickX != 700 || spec.ClickY != 300 ||
		spec.ThenKey != " " || !spec.HasStepClick || spec.StepClickX != 120 || spec.StepClickY != 880 ||
		spec.MaxSteps != 60 || !spec.HasActionOptions() {
		t.Fatalf("unexpected parsed WaitForChangeSpec: %+v", spec)
	}

	pure := ParseWaitForChangeSpec(nil, 0, 0, false, false)
	if pure.HasActionOptions() || pure.WatchX != 500 || pure.WatchY != 500 || pure.Radius != 64 ||
		pure.TimeoutMs != 6000 {
		t.Fatalf("unexpected default WaitForChangeSpec: %+v", pure)
	}

	imgA := makeFastRGBA(400, 400, color.RGBA{20, 40, 60, 255}, color.RGBA{20, 40, 60, 255})
	imgOutside := makeFastRGBA(400, 400, color.RGBA{20, 40, 60, 255}, color.RGBA{20, 40, 60, 255})
	// Paint bottom-right corner far outside watched top-left region (100, 100).
	for y := 300; y < 400; y++ {
		for x := 300; x < 400; x++ {
			imgOutside.SetRGBA(x, y, color.RGBA{250, 250, 250, 255})
		}
	}
	imgInside := makeFastRGBA(400, 400, color.RGBA{20, 40, 60, 255}, color.RGBA{20, 40, 60, 255})
	for y := 10; y < 70; y++ {
		for x := 10; x < 70; x++ {
			imgInside.SetRGBA(x, y, color.RGBA{240, 220, 30, 255})
		}
	}

	sA, err := ComputeRegionStats(imgA, 100, 100, 64)
	if err != nil {
		t.Fatalf("ComputeRegionStats A: %v", err)
	}
	sOut, err := ComputeRegionStats(imgOutside, 100, 100, 64)
	if err != nil {
		t.Fatalf("ComputeRegionStats outside: %v", err)
	}
	sIn, err := ComputeRegionStats(imgInside, 100, 100, 64)
	if err != nil {
		t.Fatalf("ComputeRegionStats inside: %v", err)
	}
	if RegionChanged(sA, sOut, 22.0) {
		t.Fatalf("change outside watched region unexpectedly triggered RegionChanged")
	}
	if !RegionChanged(sA, sIn, 22.0) {
		t.Fatalf("change inside watched region did not trigger RegionChanged")
	}
}
