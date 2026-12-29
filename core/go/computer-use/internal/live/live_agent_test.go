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

package live

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"io"
	"iter"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/runner"
	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"
)

type fakeSDKLiveConn struct {
	mu             sync.Mutex
	realtimeInputs []genai.LiveRealtimeInput
	recvCh         chan *genai.LiveServerMessage
	recvErr        error
	closeOnce      sync.Once
	closedCh       chan struct{}
	closed         atomic.Bool
}

func newFakeSDKLiveConn() *fakeSDKLiveConn {
	return &fakeSDKLiveConn{
		recvCh:   make(chan *genai.LiveServerMessage, 32),
		closedCh: make(chan struct{}),
	}
}

func (f *fakeSDKLiveConn) SendRealtimeInput(input genai.LiveRealtimeInput) error {
	f.mu.Lock()
	f.realtimeInputs = append(f.realtimeInputs, input)
	f.mu.Unlock()
	return nil
}

func (f *fakeSDKLiveConn) Receive() (*genai.LiveServerMessage, error) {
	select {
	case msg, ok := <-f.recvCh:
		if !ok {
			f.mu.Lock()
			err := f.recvErr
			f.mu.Unlock()
			if err != nil {
				return nil, err
			}
			return nil, io.EOF
		}
		return msg, nil
	case <-f.closedCh:
		return nil, errors.New("connection closed")
	}
}

func (f *fakeSDKLiveConn) Close() error {
	f.closed.Store(true)
	f.closeOnce.Do(func() { close(f.closedCh) })
	return nil
}

func (f *fakeSDKLiveConn) push(msg *genai.LiveServerMessage) {
	f.recvCh <- msg
}

func (f *fakeSDKLiveConn) pushErr(err error) {
	f.mu.Lock()
	f.recvErr = err
	f.mu.Unlock()
	close(f.recvCh)
}

func (f *fakeSDKLiveConn) snapshot() []genai.LiveRealtimeInput {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]genai.LiveRealtimeInput(nil), f.realtimeInputs...)
}

func TestComputerUseLiveSessionSendRouting(t *testing.T) {
	t.Parallel()
	conn := newFakeSDKLiveConn()
	ls := &computerUseLiveSession{conn: conn}

	imgBytes := []byte{0xff, 0xd8, 0x01, 0x02}
	pcmBytes := []byte{0x10, 0x20, 0x30, 0x40}

	// Non-audio video and text payloads are ignored cleanly in ears-only mode.
	if err := ls.Send(agent.LiveRequest{
		RealtimeInput: &genai.Blob{Data: imgBytes, MIMEType: "image/jpeg"},
	}); err != nil {
		t.Fatalf("Send(video): %v", err)
	}
	if err := ls.Send(agent.LiveRequest{
		Content: genai.NewContentFromText("ignored text", genai.RoleUser),
	}); err != nil {
		t.Fatalf("Send(text): %v", err)
	}

	// Audio PCM -> LiveRealtimeInput.Audio
	if err := ls.Send(agent.LiveRequest{
		RealtimeInput: &genai.Blob{Data: pcmBytes, MIMEType: "audio/pcm;rate=16000"},
	}); err != nil {
		t.Fatalf("Send(audio): %v", err)
	}

	// audioStreamEndSignal -> AudioStreamEnd=true (NEVER ActivityEnd)
	if err := ls.Send(agent.LiveRequest{
		RealtimeInput: audioStreamEndSignal{},
	}); err != nil {
		t.Fatalf("Send(audioStreamEndSignal): %v", err)
	}

	rt := conn.snapshot()
	if len(rt) != 2 {
		t.Fatalf("expected 2 realtime inputs (audio + audioStreamEnd), got %d: %+v", len(rt), rt)
	}
	if rt[0].Audio == nil || !bytes.Equal(rt[0].Audio.Data, pcmBytes) {
		t.Fatalf("expected rt[0].Audio with PCM bytes, got %+v", rt[0])
	}
	if !rt[1].AudioStreamEnd || rt[1].ActivityEnd != nil {
		t.Fatalf("expected rt[1].AudioStreamEnd=true without ActivityEnd, got %+v", rt[1])
	}
}

func TestComputerUseLiveAgentGoAwayResumptionReconnect(t *testing.T) {
	t.Parallel()
	conn1 := newFakeSDKLiveConn()
	conn2 := newFakeSDKLiveConn()

	var (
		mu          sync.Mutex
		dialHandles []string
		dialCount   int
	)

	liveAgent, err := newComputerUseLiveAgent(LiveAgentConfig{
		ModelName: DefaultTranscribeLiveModel,
		connectFn: func(_ context.Context, _ string, cfg *genai.LiveConnectConfig) (sdkLiveConn, error) {
			mu.Lock()
			defer mu.Unlock()
			dialCount++
			handle := ""
			if cfg.SessionResumption != nil {
				handle = cfg.SessionResumption.Handle
			}
			dialHandles = append(dialHandles, handle)
			if dialCount == 1 {
				return conn1, nil
			}
			return conn2, nil
		},
		reconnectBackoff: time.Millisecond,
	})
	if err != nil {
		t.Fatalf("newComputerUseLiveAgent: %v", err)
	}

	r, err := runner.New(runner.Config{
		AppName:           "computer_use",
		Agent:             liveAgent,
		SessionService:    session.InMemoryService(),
		AutoCreateSession: true,
	})
	if err != nil {
		t.Fatalf("runner.New: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	liveSess, events, err := r.RunLive(ctx, "user-1", "sess-goaway", agent.LiveRunConfig{})
	if err != nil {
		t.Fatalf("RunLive: %v", err)
	}

	gotEvents := make(chan *session.Event, 8)
	iterDone := make(chan struct{})
	go func() {
		defer close(iterDone)
		for ev, evErr := range events {
			if evErr == nil && ev != nil {
				gotEvents <- ev
			}
		}
	}()

	conn1.push(&genai.LiveServerMessage{
		SessionResumptionUpdate: &genai.LiveServerSessionResumptionUpdate{
			NewHandle: "resume-tok-42",
			Resumable: true,
		},
	})
	conn1.push(&genai.LiveServerMessage{
		GoAway: &genai.LiveServerGoAway{TimeLeft: 5 * time.Second},
	})
	conn2.push(&genai.LiveServerMessage{
		ServerContent: &genai.LiveServerContent{
			InputTranscription: &genai.Transcription{Text: "resumed utterance", Finished: false},
		},
	})

	select {
	case ev := <-gotEvents:
		if ev.InputTranscription == nil || ev.InputTranscription.Text != "resumed utterance" ||
			!ev.InputTranscription.Finished {
			t.Fatalf("unexpected resumed event: %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for event after GoAway reconnect")
	}

	mu.Lock()
	gotHandles := append([]string(nil), dialHandles...)
	mu.Unlock()
	if len(gotHandles) != 2 || gotHandles[0] != "" || gotHandles[1] != "resume-tok-42" {
		t.Fatalf("expected dial handles [\"\", \"resume-tok-42\"], got %v", gotHandles)
	}

	_ = liveSess.Close()
	<-iterDone
}

type blockingSendLiveConn struct {
	startedCh chan struct{}
	closedCh  chan struct{}
	closeOnce sync.Once
	rtInputs  []genai.LiveRealtimeInput
	mu        sync.Mutex
}

func (b *blockingSendLiveConn) SendRealtimeInput(input genai.LiveRealtimeInput) error {
	b.mu.Lock()
	b.rtInputs = append(b.rtInputs, input)
	b.mu.Unlock()
	if input.AudioStreamEnd {
		return nil
	}
	select {
	case b.startedCh <- struct{}{}:
	default:
	}
	<-b.closedCh
	return errors.New("socket closed during send")
}

func (b *blockingSendLiveConn) Receive() (*genai.LiveServerMessage, error) {
	<-b.closedCh
	return nil, io.EOF
}

func (b *blockingSendLiveConn) Close() error {
	b.closeOnce.Do(func() { close(b.closedCh) })
	return nil
}

func TestComputerUseLiveSessionCloseDoesNotDeadlockBlockedSend(t *testing.T) {
	t.Parallel()
	conn := &blockingSendLiveConn{
		startedCh: make(chan struct{}, 1),
		closedCh:  make(chan struct{}),
	}
	ls := &computerUseLiveSession{conn: conn}

	// Verify SendAudioStreamEnd emits AudioStreamEnd=true.
	if err := ls.SendAudioStreamEnd(); err != nil {
		t.Fatalf("SendAudioStreamEnd: %v", err)
	}
	conn.mu.Lock()
	if len(conn.rtInputs) != 1 || !conn.rtInputs[0].AudioStreamEnd {
		conn.mu.Unlock()
		t.Fatalf("expected AudioStreamEnd=true, got %+v", conn.rtInputs)
	}
	conn.mu.Unlock()

	sendDone := make(chan error, 1)
	go func() {
		sendDone <- ls.Send(agent.LiveRequest{
			RealtimeInput: &genai.Blob{Data: []byte{1, 2}, MIMEType: "audio/pcm;rate=16000"},
		})
	}()

	<-conn.startedCh

	// Close must return immediately without waiting on sendMu and must unblock Send.
	closeDone := make(chan error, 1)
	go func() {
		closeDone <- ls.Close()
	}()

	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("Close error: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Close deadlocked behind blocked Send")
	}

	select {
	case err := <-sendDone:
		if err == nil {
			t.Fatal("expected blocked Send to fail once socket closed")
		}
	case <-time.After(time.Second):
		t.Fatal("Send did not unblock after Close")
	}
}

func TestSendAudioStreamEndThroughRunnerRunLive(t *testing.T) {
	t.Parallel()
	conn := newFakeSDKLiveConn()

	liveAgent, err := newComputerUseLiveAgent(LiveAgentConfig{
		ModelName: DefaultTranscribeLiveModel,
		connectFn: func(_ context.Context, _ string, _ *genai.LiveConnectConfig) (sdkLiveConn, error) {
			return conn, nil
		},
		maxReconnects: -1,
	})
	if err != nil {
		t.Fatalf("newComputerUseLiveAgent: %v", err)
	}

	r, err := runner.New(runner.Config{
		AppName:           "computer_use",
		Agent:             liveAgent,
		SessionService:    session.InMemoryService(),
		AutoCreateSession: true,
	})
	if err != nil {
		t.Fatalf("runner.New: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Session uses runner.RunLive which wraps *computerUseLiveSession in unexported *runnerLiveSession.
	sess, err := Start(ctx, Config{
		TimerTick: time.Hour,
		LiveStarter: func(lctx context.Context, _ agent.Agent, runCfg agent.LiveRunConfig) (agent.LiveSession, iter.Seq2[*session.Event, error], error) {
			return r.RunLive(lctx, "user-1", "sess-audio-end", runCfg)
		},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = sess.Close() }()

	// Muting must send AudioStreamEnd=true through runnerLiveSession, NEVER ActivityEnd.
	sess.SetMuted(true)

	rt := conn.snapshot()
	if len(rt) != 1 {
		t.Fatalf("expected 1 SendRealtimeInput call on mute, got %d: %+v", len(rt), rt)
	}
	if !rt[0].AudioStreamEnd {
		t.Fatalf("expected AudioStreamEnd=true, got %+v", rt[0])
	}
	if rt[0].ActivityEnd != nil {
		t.Fatalf("must NEVER send ActivityEnd while automatic activity detection is enabled, got %+v", rt[0])
	}
}

func TestComputerUseLiveAgentReconnectSetupCompleteAndResumeClear(t *testing.T) {
	t.Parallel()

	var (
		mu          sync.Mutex
		dialHandles []string
		dialCount   int
		reconnCalls []bool
	)

	liveAgent, err := newComputerUseLiveAgent(LiveAgentConfig{
		ModelName: DefaultTranscribeLiveModel,
		OnReconnect: func(resumed bool) {
			mu.Lock()
			reconnCalls = append(reconnCalls, resumed)
			mu.Unlock()
		},
		connectFn: func(_ context.Context, _ string, cfg *genai.LiveConnectConfig) (sdkLiveConn, error) {
			mu.Lock()
			defer mu.Unlock()
			dialCount++
			handle := ""
			if cfg.SessionResumption != nil {
				handle = cfg.SessionResumption.Handle
			}
			dialHandles = append(dialHandles, handle)
			switch dialCount {
			case 1:
				c := newFakeSDKLiveConn()
				c.push(&genai.LiveServerMessage{
					SessionResumptionUpdate: &genai.LiveServerSessionResumptionUpdate{
						NewHandle: "bad-handle",
						Resumable: true,
					},
				})
				close(c.recvCh)
				return c, nil
			case 2:
				return nil, errors.New("stale resume handle")
			default:
				c := newFakeSDKLiveConn()
				c.push(&genai.LiveServerMessage{SetupComplete: &genai.LiveServerSetupComplete{}})
				close(c.recvCh)
				return c, nil
			}
		},
		reconnectBackoff: time.Millisecond,
		maxReconnects:    2,
	})
	if err != nil {
		t.Fatalf("newComputerUseLiveAgent: %v", err)
	}

	r, err := runner.New(runner.Config{
		AppName:           "computer_use",
		Agent:             liveAgent,
		SessionService:    session.InMemoryService(),
		AutoCreateSession: true,
	})
	if err != nil {
		t.Fatalf("runner.New: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	liveSess, events, err := r.RunLive(ctx, "user-1", "sess-reconn", agent.LiveRunConfig{})
	if err != nil {
		t.Fatalf("RunLive: %v", err)
	}
	defer func() { _ = liveSess.Close() }()

	var gotErr error
	for _, evErr := range events {
		if evErr != nil {
			gotErr = evErr
		}
	}
	if gotErr == nil {
		t.Fatal("expected reconnect loop to terminate with error after maxReconnects")
	}

	mu.Lock()
	handles := append([]string(nil), dialHandles...)
	reconn := append([]bool(nil), reconnCalls...)
	mu.Unlock()

	if len(handles) != 3 || handles[0] != "" || handles[1] != "bad-handle" || handles[2] != "" {
		t.Fatalf("expected dial handles [\"\", \"bad-handle\", \"\"], got %v", handles)
	}
	if len(reconn) != 1 || reconn[0] != false {
		t.Fatalf("expected OnReconnect(false) after cleared handle, got %v", reconn)
	}
}

func TestComputerUseLiveAgentGoAwayDeferredUntilIdleAndSafetyDeadline(t *testing.T) {
	t.Parallel()

	t.Run("defers_during_active_speech_and_renews_on_final_transcript", func(t *testing.T) {
		conn1 := newFakeSDKLiveConn()
		conn2 := newFakeSDKLiveConn()
		dial2Ch := make(chan string, 1)

		var dialCount atomic.Int32
		liveAgent, err := newComputerUseLiveAgent(LiveAgentConfig{
			ModelName: DefaultTranscribeLiveModel,
			connectFn: func(_ context.Context, _ string, cfg *genai.LiveConnectConfig) (sdkLiveConn, error) {
				if dialCount.Add(1) == 1 {
					return conn1, nil
				}
				handle := ""
				if cfg.SessionResumption != nil {
					handle = cfg.SessionResumption.Handle
				}
				dial2Ch <- handle
				return conn2, nil
			},
			reconnectBackoff: time.Millisecond,
		})
		if err != nil {
			t.Fatalf("newComputerUseLiveAgent: %v", err)
		}

		r, err := runner.New(runner.Config{
			AppName:           "computer_use",
			Agent:             liveAgent,
			SessionService:    session.InMemoryService(),
			AutoCreateSession: true,
		})
		if err != nil {
			t.Fatalf("runner.New: %v", err)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		liveSess, events, err := r.RunLive(ctx, "user-1", "sess-goaway-defer", agent.LiveRunConfig{})
		if err != nil {
			t.Fatalf("RunLive: %v", err)
		}
		gotEvents := make(chan *session.Event, 8)
		iterDone := make(chan struct{})
		go func() {
			defer close(iterDone)
			for ev, evErr := range events {
				if evErr == nil && ev != nil {
					gotEvents <- ev
				}
			}
		}()

		conn1.push(&genai.LiveServerMessage{
			SessionResumptionUpdate: &genai.LiveServerSessionResumptionUpdate{
				NewHandle: "tok-active-speech",
				Resumable: true,
			},
		})
		// Begin user speech -> IsInTurn() becomes true.
		conn1.push(&genai.LiveServerMessage{
			ServerContent: &genai.LiveServerContent{
				InterimInputTranscription: &genai.Transcription{Text: "Open the"},
			},
		})
		<-gotEvents
		if !liveAgent.IsInTurn() {
			t.Fatal("expected IsInTurn() == true during active speech")
		}

		// GoAway arrives mid-utterance -> must NOT reconnect yet.
		conn1.push(&genai.LiveServerMessage{
			GoAway: &genai.LiveServerGoAway{TimeLeft: 5 * time.Second},
		})
		select {
		case h := <-dial2Ch:
			t.Fatalf("GoAway reconnected prematurely mid-utterance (handle=%q)", h)
		case <-time.After(30 * time.Millisecond):
		}

		// Final InputTranscription ends speech -> must immediately reconnect with stored handle.
		conn1.push(&genai.LiveServerMessage{
			ServerContent: &genai.LiveServerContent{
				InputTranscription: &genai.Transcription{Text: "Open the settings"},
			},
		})
		<-gotEvents

		select {
		case handle := <-dial2Ch:
			if handle != "tok-active-speech" {
				t.Fatalf("expected resumed handle %q, got %q", "tok-active-speech", handle)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for deferred GoAway reconnect after final transcript")
		}

		_ = liveSess.Close()
		<-iterDone
	})

	t.Run("safety_deadline_reconnects_before_goaway_expires", func(t *testing.T) {
		conn1 := newFakeSDKLiveConn()
		conn2 := newFakeSDKLiveConn()
		dial2Ch := make(chan struct{}, 1)

		var dialCount atomic.Int32
		liveAgent, err := newComputerUseLiveAgent(LiveAgentConfig{
			ModelName: DefaultTranscribeLiveModel,
			connectFn: func(_ context.Context, _ string, _ *genai.LiveConnectConfig) (sdkLiveConn, error) {
				if dialCount.Add(1) == 1 {
					return conn1, nil
				}
				dial2Ch <- struct{}{}
				return conn2, nil
			},
			reconnectBackoff: time.Millisecond,
		})
		if err != nil {
			t.Fatalf("newComputerUseLiveAgent: %v", err)
		}

		r, err := runner.New(runner.Config{
			AppName:           "computer_use",
			Agent:             liveAgent,
			SessionService:    session.InMemoryService(),
			AutoCreateSession: true,
		})
		if err != nil {
			t.Fatalf("runner.New: %v", err)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		liveSess, events, err := r.RunLive(ctx, "user-1", "sess-goaway-deadline", agent.LiveRunConfig{})
		if err != nil {
			t.Fatalf("RunLive: %v", err)
		}
		gotEvents := make(chan *session.Event, 4)
		iterDone := make(chan struct{})
		go func() {
			defer close(iterDone)
			for ev, evErr := range events {
				if evErr == nil && ev != nil {
					gotEvents <- ev
				}
			}
		}()

		conn1.push(&genai.LiveServerMessage{
			ServerContent: &genai.LiveServerContent{
				InterimInputTranscription: &genai.Transcription{Text: "Long running utterance..."},
			},
		})
		<-gotEvents

		// Short TimeLeft forces safety deadline reconnect even though speech hasn't finished.
		conn1.push(&genai.LiveServerMessage{
			GoAway: &genai.LiveServerGoAway{TimeLeft: 80 * time.Millisecond},
		})

		select {
		case <-dial2Ch:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for GoAway safety deadline reconnect")
		}

		_ = liveSess.Close()
		<-iterDone
	})
}

func TestComputerUseLiveAgentSessionResumptionResumableFalseClearsHandle(t *testing.T) {
	t.Parallel()

	conn1 := newFakeSDKLiveConn()
	conn2 := newFakeSDKLiveConn()
	dial2HandleCh := make(chan string, 1)
	reconnResumedCh := make(chan bool, 1)

	var dialCount atomic.Int32
	liveAgent, err := newComputerUseLiveAgent(LiveAgentConfig{
		ModelName: DefaultTranscribeLiveModel,
		OnReconnect: func(resumed bool) {
			reconnResumedCh <- resumed
		},
		connectFn: func(_ context.Context, _ string, cfg *genai.LiveConnectConfig) (sdkLiveConn, error) {
			if dialCount.Add(1) == 1 {
				return conn1, nil
			}
			handle := ""
			if cfg.SessionResumption != nil {
				handle = cfg.SessionResumption.Handle
			}
			dial2HandleCh <- handle
			return conn2, nil
		},
		reconnectBackoff: time.Millisecond,
	})
	if err != nil {
		t.Fatalf("newComputerUseLiveAgent: %v", err)
	}

	r, err := runner.New(runner.Config{
		AppName:           "computer_use",
		Agent:             liveAgent,
		SessionService:    session.InMemoryService(),
		AutoCreateSession: true,
	})
	if err != nil {
		t.Fatalf("runner.New: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	liveSess, events, err := r.RunLive(ctx, "user-1", "sess-resumable-false", agent.LiveRunConfig{})
	if err != nil {
		t.Fatalf("RunLive: %v", err)
	}
	iterDone := make(chan struct{})
	go func() {
		defer close(iterDone)
		for range events {
		}
	}()

	conn1.push(&genai.LiveServerMessage{
		SessionResumptionUpdate: &genai.LiveServerSessionResumptionUpdate{
			NewHandle: "valid-then-invalid",
			Resumable: true,
		},
	})
	conn1.push(&genai.LiveServerMessage{
		SessionResumptionUpdate: &genai.LiveServerSessionResumptionUpdate{
			NewHandle: "",
			Resumable: false,
		},
	})
	close(conn1.recvCh)

	select {
	case handle := <-dial2HandleCh:
		if handle != "" {
			t.Fatalf("expected cleared empty resume handle after Resumable=false, got %q", handle)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for reconnect dial")
	}

	select {
	case resumed := <-reconnResumedCh:
		if resumed {
			t.Fatal("expected OnReconnect(false) after Resumable=false cleared handle")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for OnReconnect")
	}

	_ = liveSess.Close()
	<-iterDone
}

func TestComputerUseLiveSessionAudioBacklogGuard(t *testing.T) {
	t.Parallel()

	conn := &blockingSendLiveConn{
		startedCh: make(chan struct{}, 1),
		closedCh:  make(chan struct{}),
	}
	ls := &computerUseLiveSession{
		conn:                  conn,
		maxAudioBacklogBytes:  1280,
		maxAudioBacklogChunks: 2,
	}

	chunk := bytes.Repeat([]byte{0x11}, 640)

	firstDone := make(chan error, 1)
	go func() {
		firstDone <- ls.Send(agent.LiveRequest{
			RealtimeInput: &genai.Blob{Data: chunk, MIMEType: "audio/pcm;rate=16000"},
		})
	}()
	<-conn.startedCh

	secondDone := make(chan error, 1)
	go func() {
		secondDone <- ls.Send(agent.LiveRequest{
			RealtimeInput: &genai.Blob{Data: chunk, MIMEType: "audio/pcm;rate=16000"},
		})
	}()
	deadline := time.Now().Add(time.Second)
	for ls.pendingAudioChunks.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if ls.pendingAudioChunks.Load() != 2 {
		t.Fatalf("expected 2 pending audio chunks, got %d", ls.pendingAudioChunks.Load())
	}

	if err := ls.Send(agent.LiveRequest{
		RealtimeInput: &genai.Blob{Data: chunk, MIMEType: "audio/pcm;rate=16000"},
	}); err != nil {
		t.Fatalf("expected dropped audio chunk to return nil, got %v", err)
	}
	if got := ls.DroppedAudioChunks(); got != 1 {
		t.Fatalf("expected DroppedAudioChunks() == 1, got %d", got)
	}

	_ = ls.Close()
	<-firstDone
	<-secondDone
}

type testPatternJPEGKey struct {
	w, h, quality int
}

var testPatternJPEGCache sync.Map

func makeTestPatternJPEG(t *testing.T, w, h, quality int) []byte {
	t.Helper()
	key := testPatternJPEGKey{w: w, h: h, quality: quality}
	if cached, ok := testPatternJPEGCache.Load(key); ok {
		return bytes.Clone(cached.([]byte))
	}
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	pix := img.Pix
	stride := img.Stride
	for y := 0; y < h; y++ {
		row := pix[y*stride : y*stride+w*4]
		for x := 0; x < w; x++ {
			off := x * 4
			row[off+0] = uint8((x*7 + y*3) & 0xff)
			row[off+1] = uint8((x*11 ^ y*5) & 0xff)
			row[off+2] = uint8((x*13 + y*17) & 0xff)
			row[off+3] = 0xff
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: quality}); err != nil {
		t.Fatalf("jpeg.Encode(%dx%d): %v", w, h, err)
	}
	actual, _ := testPatternJPEGCache.LoadOrStore(key, buf.Bytes())
	return bytes.Clone(actual.([]byte))
}

func TestInlineToolResponseJPEGDownscalesTo768x480Q60(t *testing.T) {
	t.Parallel()

	largeJPEG := makeTestPatternJPEG(t, 1600, 1000, 90)
	if len(largeJPEG) <= inlineToolFrameMaxBytes {
		t.Fatalf("expected large test JPEG > %d bytes, got %d", inlineToolFrameMaxBytes, len(largeJPEG))
	}
	smallImg := image.NewRGBA(image.Rect(0, 0, 640, 400))
	for y := 0; y < 400; y++ {
		row := smallImg.Pix[y*smallImg.Stride : y*smallImg.Stride+640*4]
		g := uint8(y / 2)
		for x := 0; x < 640; x++ {
			off := x * 4
			row[off+0] = uint8(x / 3)
			row[off+1] = g
			row[off+2] = 180
			row[off+3] = 0xff
		}
	}
	var smallBuf bytes.Buffer
	if err := jpeg.Encode(&smallBuf, smallImg, &jpeg.Options{Quality: 60}); err != nil {
		t.Fatalf("jpeg.Encode(small): %v", err)
	}
	smallJPEG := smallBuf.Bytes()
	if len(smallJPEG) > inlineToolFrameMaxBytes {
		t.Fatalf("expected small test JPEG <= %d bytes, got %d", inlineToolFrameMaxBytes, len(smallJPEG))
	}
	corruptLarge := bytes.Repeat([]byte{0x42}, inlineToolFrameMaxBytes+1024)

	gotLarge := compactInlineToolJPEG(largeJPEG, nil)
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(gotLarge))
	if err != nil {
		t.Fatalf("DecodeConfig(downscaled): %v", err)
	}
	if cfg.Width > inlineToolFrameMaxW || cfg.Height > inlineToolFrameMaxH {
		t.Fatalf("expected downscaled dims <= %dx%d, got %dx%d",
			inlineToolFrameMaxW, inlineToolFrameMaxH, cfg.Width, cfg.Height)
	}
	if len(gotLarge) >= len(largeJPEG) {
		t.Fatalf("expected compact JPEG smaller than original (%d >= %d)", len(gotLarge), len(largeJPEG))
	}

	gotSmall := compactInlineToolJPEG(smallJPEG, nil)
	if !bytes.Equal(gotSmall, smallJPEG) {
		t.Fatalf("expected already-compact JPEG untouched (got %d bytes, want %d)", len(gotSmall), len(smallJPEG))
	}

	gotCorrupt := compactInlineToolJPEG(corruptLarge, nil)
	if !bytes.Equal(gotCorrupt, corruptLarge) {
		t.Fatalf("expected undecodable bytes to fall back to original slice")
	}
}

func TestLiveAgentStreamsPartialInputTranscriptionPromptly(t *testing.T) {
	t.Parallel()

	conn := newFakeSDKLiveConn()
	liveAgent, err := newComputerUseLiveAgent(LiveAgentConfig{
		ModelName: DefaultTranscribeLiveModel,
		connectFn: func(_ context.Context, _ string, _ *genai.LiveConnectConfig) (sdkLiveConn, error) {
			return conn, nil
		},
		maxReconnects: -1,
	})
	if err != nil {
		t.Fatalf("newComputerUseLiveAgent: %v", err)
	}

	r, err := runner.New(runner.Config{
		AppName:           "computer_use",
		Agent:             liveAgent,
		SessionService:    session.InMemoryService(),
		AutoCreateSession: true,
	})
	if err != nil {
		t.Fatalf("runner.New: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	type trRecord struct {
		role  string
		text  string
		final bool
	}
	transcriptCh := make(chan trRecord, 8)

	sess, err := Start(ctx, Config{
		TimerTick: time.Hour,
		LiveStarter: func(lctx context.Context, _ agent.Agent, runCfg agent.LiveRunConfig) (agent.LiveSession, iter.Seq2[*session.Event, error], error) {
			return r.RunLive(lctx, "user-1", "sess-partial-in", runCfg)
		},
		OnTranscript: func(role, text string, final bool) {
			transcriptCh <- trRecord{role: role, text: text, final: final}
		},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	sess.isTranscribeLive = true
	defer func() { _ = sess.Close() }()

	// Stream partial InterimInputTranscription 1 -> forwarded promptly.
	conn.push(&genai.LiveServerMessage{
		ServerContent: &genai.LiveServerContent{
			InterimInputTranscription: &genai.Transcription{Text: "click the"},
		},
	})
	select {
	case got := <-transcriptCh:
		if got.role != "user" || got.text != "click the" || got.final {
			t.Fatalf("chunk 1 unexpected transcript: %+v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for partial InterimInputTranscription 1")
	}
	if !liveAgent.IsInTurn() {
		t.Fatal("expected IsInTurn() == true while user is mid-utterance")
	}

	// Cumulative partial InterimInputTranscription 2 -> replaces hypothesis cleanly.
	conn.push(&genai.LiveServerMessage{
		ServerContent: &genai.LiveServerContent{
			InterimInputTranscription: &genai.Transcription{Text: "click the Export button"},
		},
	})
	select {
	case got := <-transcriptCh:
		if got.role != "user" || got.text != "click the Export button" || got.final {
			t.Fatalf("chunk 2 unexpected transcript: %+v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for partial InterimInputTranscription 2")
	}

	// Final InputTranscription -> emits final=true and clears userSpeaking.
	conn.push(&genai.LiveServerMessage{
		ServerContent: &genai.LiveServerContent{
			InputTranscription: &genai.Transcription{Text: "click the Export button", Finished: false},
		},
	})
	select {
	case got := <-transcriptCh:
		if got.role != "user" || got.text != "click the Export button" || !got.final {
			t.Fatalf("final chunk unexpected transcript: %+v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for final InputTranscription")
	}
	if liveAgent.IsInTurn() {
		t.Fatal("expected IsInTurn() == false after final InputTranscription cleared userSpeaking")
	}
}

func TestComputerUseLiveAgentHandles1008ClientInactivityReconnectFreshAndWrapsError(t *testing.T) {
	t.Parallel()

	t.Run("reconnects_fresh_repeatedly_without_exhausting_maxReconnects", func(t *testing.T) {
		t.Parallel()

		var (
			mu          sync.Mutex
			dialHandles []string
			dialCount   int
		)
		finalConn := newFakeSDKLiveConn()
		inactivityErr := errors.New("websocket: close 1008 (policy violation): Session closed due to client inactivity")

		liveAgent, err := newComputerUseLiveAgent(LiveAgentConfig{
			ModelName:        DefaultTranscribeLiveModel,
			maxReconnects:    2,
			reconnectBackoff: time.Millisecond,
			connectFn: func(_ context.Context, _ string, cfg *genai.LiveConnectConfig) (sdkLiveConn, error) {
				var resumeHandle string
				if cfg != nil && cfg.SessionResumption != nil {
					resumeHandle = cfg.SessionResumption.Handle
				}
				mu.Lock()
				dialCount++
				n := dialCount
				dialHandles = append(dialHandles, resumeHandle)
				mu.Unlock()
				if n <= 3 {
					c := newFakeSDKLiveConn()
					c.push(&genai.LiveServerMessage{
						SessionResumptionUpdate: &genai.LiveServerSessionResumptionUpdate{
							NewHandle: fmt.Sprintf("stale-handle-%d", n),
							Resumable: true,
						},
					})
					c.pushErr(inactivityErr)
					return c, nil
				}
				return finalConn, nil
			},
		})
		if err != nil {
			t.Fatalf("newComputerUseLiveAgent: %v", err)
		}

		r, err := runner.New(runner.Config{
			AppName:           "computer_use",
			Agent:             liveAgent,
			SessionService:    session.InMemoryService(),
			AutoCreateSession: true,
		})
		if err != nil {
			t.Fatalf("runner.New: %v", err)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		liveSess, events, err := r.RunLive(ctx, "user-1", "sess-inactivity", agent.LiveRunConfig{})
		if err != nil {
			t.Fatalf("RunLive: %v", err)
		}
		defer func() { _ = liveSess.Close() }()

		finalConn.push(&genai.LiveServerMessage{
			ServerContent: &genai.LiveServerContent{
				InputTranscription: &genai.Transcription{Text: "Back online."},
			},
		})

		gotReply := false
		for ev, evErr := range events {
			if evErr != nil {
				t.Fatalf("unexpected error during 1008 inactivity recovery: %v", evErr)
			}
			if ev != nil && ev.InputTranscription != nil && ev.InputTranscription.Text == "Back online." {
				gotReply = true
				break
			}
		}
		if !gotReply {
			t.Fatal("expected transcript after 3 consecutive 1008 inactivity reconnects")
		}

		mu.Lock()
		handles := append([]string(nil), dialHandles...)
		mu.Unlock()
		if len(handles) != 4 {
			t.Fatalf("expected 4 dials (initial + 3 fresh inactivity reconnects), got %d (%v)", len(handles), handles)
		}
		for i, h := range handles {
			if h != "" {
				t.Fatalf("dial %d reused stale handle %q after 1008 inactivity close, want empty handle", i+1, h)
			}
		}
	})

	t.Run("wraps_inactivity_close_as_ErrLiveIdleInactivity_when_reconnect_disabled", func(t *testing.T) {
		t.Parallel()
		conn := newFakeSDKLiveConn()
		conn.pushErr(errors.New("websocket: close 1008 (policy violation): Session closed due to client inactivity"))

		liveAgent, err := newComputerUseLiveAgent(LiveAgentConfig{
			ModelName:     DefaultTranscribeLiveModel,
			maxReconnects: -1,
			connectFn: func(_ context.Context, _ string, _ *genai.LiveConnectConfig) (sdkLiveConn, error) {
				return conn, nil
			},
		})
		if err != nil {
			t.Fatalf("newComputerUseLiveAgent: %v", err)
		}
		r, err := runner.New(runner.Config{
			AppName:           "computer_use",
			Agent:             liveAgent,
			SessionService:    session.InMemoryService(),
			AutoCreateSession: true,
		})
		if err != nil {
			t.Fatalf("runner.New: %v", err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		liveSess, events, err := r.RunLive(ctx, "user-1", "sess-inactivity-err", agent.LiveRunConfig{})
		if err != nil {
			t.Fatalf("RunLive: %v", err)
		}
		defer func() { _ = liveSess.Close() }()

		var gotErr error
		for _, evErr := range events {
			if evErr != nil {
				gotErr = evErr
				break
			}
		}
		if !errors.Is(gotErr, ErrLiveIdleInactivity) || !IsIdleInactivityError(gotErr) {
			t.Fatalf("expected ErrLiveIdleInactivity, got %v", gotErr)
		}
		if msg := FriendlyHiccupMessage(gotErr); !strings.Contains(msg, "inactivity") {
			t.Fatalf("expected calm inactivity message from FriendlyHiccupMessage, got %q", msg)
		}
	})
}

func TestTranscribeLiveConnectConfigAndInterimFinalHandling(t *testing.T) {
	t.Parallel()

	if !IsTranscribeLiveModel(DefaultTranscribeLiveModel) {
		t.Fatalf("expected %q to be recognized as transcribe-live model", DefaultTranscribeLiveModel)
	}
	if !IsMalformedInterimTranscript("**thinking**\nstep 1") ||
		!IsMalformedInterimTranscript(`$N^2 = 1$ and $\frac{a}{b}$`) {
		t.Fatal("expected markdown/LaTeX CoT artifacts flagged as malformed interim")
	}
	if IsMalformedInterimTranscript("Change the price from $10 to $20.") {
		t.Fatal("expected spoken currency not flagged as malformed interim")
	}

	conn := newFakeSDKLiveConn()
	var capturedCfg *genai.LiveConnectConfig
	ag, err := newComputerUseLiveAgent(LiveAgentConfig{
		ModelName: DefaultTranscribeLiveModel,
		CustomVocabularyProvider: func() []string {
			return []string{"AcmeTool", "WidgetDocs"}
		},
		connectFn: func(_ context.Context, _ string, cfg *genai.LiveConnectConfig) (sdkLiveConn, error) {
			capturedCfg = cfg
			return conn, nil
		},
	})
	if err != nil {
		t.Fatalf("newComputerUseLiveAgent: %v", err)
	}

	cfg := ag.buildConnectConfig("resume-123")
	if len(cfg.ResponseModalities) != 1 || cfg.ResponseModalities[0] != genai.ModalityText {
		t.Fatalf("expected ResponseModalities=[TEXT], got %+v", cfg.ResponseModalities)
	}
	if cfg.SpeechConfig != nil || cfg.OutputAudioTranscription != nil || cfg.SystemInstruction != nil ||
		len(cfg.Tools) != 0 {
		t.Fatalf("expected transcribe-live config to omit speech/output/tools/systemInstruction, got %+v", cfg)
	}
	if cfg.InputAudioTranscription == nil ||
		cfg.InputAudioTranscription.Mode != genai.AudioTranscriptionConfigModeVerbatim {
		t.Fatalf("expected VERBATIM InputAudioTranscription, got %+v", cfg.InputAudioTranscription)
	}
	if len(cfg.InputAudioTranscription.CustomVocabulary) != 2 ||
		cfg.InputAudioTranscription.CustomVocabulary[0] != "AcmeTool" {
		t.Fatalf(
			"expected CustomVocabulary=[AcmeTool WidgetDocs], got %+v",
			cfg.InputAudioTranscription.CustomVocabulary,
		)
	}

	r, err := runner.New(runner.Config{
		AppName:           "computer_use",
		Agent:             ag,
		SessionService:    session.InMemoryService(),
		AutoCreateSession: true,
	})
	if err != nil {
		t.Fatalf("runner.New: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	liveSess, events, err := r.RunLive(ctx, "user-1", "sess-transcribe-live", agent.LiveRunConfig{})
	if err != nil {
		t.Fatalf("RunLive: %v", err)
	}
	defer func() { _ = liveSess.Close() }()

	if capturedCfg == nil || len(capturedCfg.ResponseModalities) != 1 ||
		capturedCfg.ResponseModalities[0] != genai.ModalityText {
		t.Fatalf("expected connectFn to receive TEXT-only transcribe-live config, got %+v", capturedCfg)
	}

	if err := liveSess.Send(agent.LiveRequest{
		Content: genai.NewContentFromText("ignored text", genai.RoleUser),
	}); err != nil {
		t.Fatalf("Send(text): %v", err)
	}
	if err := liveSess.Send(agent.LiveRequest{
		RealtimeInput: &genai.Blob{Data: []byte{0xFF, 0xD8}, MIMEType: "image/jpeg"},
	}); err != nil {
		t.Fatalf("Send(video): %v", err)
	}
	if err := liveSess.Send(agent.LiveRequest{
		RealtimeInput: &genai.Blob{Data: []byte{1, 2, 3, 4}, MIMEType: "audio/pcm;rate=16000"},
	}); err != nil {
		t.Fatalf("Send(audio): %v", err)
	}

	conn.push(&genai.LiveServerMessage{
		ServerContent: &genai.LiveServerContent{
			InterimInputTranscription: &genai.Transcription{Text: "Open AcmeTool"},
		},
	})
	conn.push(&genai.LiveServerMessage{
		ServerContent: &genai.LiveServerContent{
			InterimInputTranscription: &genai.Transcription{Text: "Open AcmeTool"},
		},
	})
	conn.push(&genai.LiveServerMessage{
		ServerContent: &genai.LiveServerContent{
			InputTranscription: &genai.Transcription{Text: "Open AcmeTool issues", Finished: false},
		},
	})

	var got []*genai.Transcription
	for ev, err := range events {
		if err != nil {
			break
		}
		if ev != nil && ev.InputTranscription != nil {
			got = append(got, ev.InputTranscription)
			if ev.InputTranscription.Finished {
				break
			}
		}
	}
	if len(got) != 2 {
		t.Fatalf("expected 2 transcription events (1 deduped interim + 1 finalized), got %d: %+v", len(got), got)
	}
	if got[0].Text != "Open AcmeTool" || got[0].Finished {
		t.Fatalf("expected event 0 interim 'Open AcmeTool' (finished=false), got %+v", got[0])
	}
	if got[1].Text != "Open AcmeTool issues" || !got[1].Finished {
		t.Fatalf("expected event 1 finalized 'Open AcmeTool issues' (finished=true), got %+v", got[1])
	}
}

func TestResolveVADSilenceMsEnvOverrideAndClamp(t *testing.T) {
	t.Setenv("ADK_COMPUTER_USE_VAD_SILENCE_MS", "")
	if got := resolveVADSilenceMs(); got != 550 {
		t.Fatalf("default resolveVADSilenceMs() = %d, want 550", got)
	}
	t.Setenv("ADK_COMPUTER_USE_VAD_SILENCE_MS", "700")
	if got := resolveVADSilenceMs(); got != 700 {
		t.Fatalf("resolveVADSilenceMs(700) = %d, want 700", got)
	}
	t.Setenv("ADK_COMPUTER_USE_VAD_SILENCE_MS", "50")
	if got := resolveVADSilenceMs(); got != 200 {
		t.Fatalf("resolveVADSilenceMs(50) = %d, want 200 clamp", got)
	}
	t.Setenv("ADK_COMPUTER_USE_VAD_SILENCE_MS", "9999")
	if got := resolveVADSilenceMs(); got != 2000 {
		t.Fatalf("resolveVADSilenceMs(9999) = %d, want 2000 clamp", got)
	}
}

func TestLiveAgentS15HealthyReconnectTimeoutRingBufferAndState(t *testing.T) {
	t.Parallel()

	t.Run("healthy_conn_retries_immediately_and_emits_reconnecting", func(t *testing.T) {
		var (
			clockMu sync.Mutex
			now     = time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
			states  []string
			stateMu sync.Mutex
			dials   atomic.Int32
		)
		reconnected := make(chan struct{}, 1)
		conn1 := newFakeSDKLiveConn()
		conn2 := newFakeSDKLiveConn()

		liveAgent, err := newComputerUseLiveAgent(LiveAgentConfig{
			ModelName: DefaultTranscribeLiveModel,
			clock: func() time.Time {
				clockMu.Lock()
				defer clockMu.Unlock()
				return now
			},
			reconnectBackoff: 2 * time.Second,
			maxReconnects:    3,
			OnReconnecting: func() {
				stateMu.Lock()
				states = append(states, "reconnecting")
				stateMu.Unlock()
			},
			OnReconnect: func(_ bool) {
				stateMu.Lock()
				states = append(states, "connected")
				stateMu.Unlock()
				select {
				case reconnected <- struct{}{}:
				default:
				}
			},
			connectFn: func(_ context.Context, _ string, _ *genai.LiveConnectConfig) (sdkLiveConn, error) {
				if dials.Add(1) == 1 {
					return conn1, nil
				}
				return conn2, nil
			},
		})
		if err != nil {
			t.Fatalf("newComputerUseLiveAgent: %v", err)
		}
		r, err := runner.New(runner.Config{
			AppName:           "computer_use",
			Agent:             liveAgent,
			SessionService:    session.InMemoryService(),
			AutoCreateSession: true,
		})
		if err != nil {
			t.Fatalf("runner.New: %v", err)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		liveSess, events, err := r.RunLive(ctx, "u1", "s15-healthy", agent.LiveRunConfig{})
		if err != nil {
			t.Fatalf("RunLive: %v", err)
		}
		defer func() { _ = liveSess.Close() }()

		evStarted := make(chan struct{}, 1)
		evDone := make(chan struct{})
		go func() {
			defer close(evDone)
			for range events {
				select {
				case evStarted <- struct{}{}:
				default:
				}
			}
		}()

		conn1.push(&genai.LiveServerMessage{
			ServerContent: &genai.LiveServerContent{
				InputTranscription: &genai.Transcription{Text: "hello"},
			},
		})
		select {
		case <-evStarted:
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for initial event loop start")
		}

		clockMu.Lock()
		now = now.Add(4 * time.Second)
		clockMu.Unlock()

		dropAt := time.Now()
		close(conn1.recvCh)

		select {
		case <-reconnected:
		case <-time.After(800 * time.Millisecond):
			t.Fatal("timed out waiting for immediate healthy reconnect")
		}
		elapsed := time.Since(dropAt)
		if elapsed >= 500*time.Millisecond {
			t.Fatalf("expected 0ms first-attempt backoff after >=3s healthy conn (backoff=2s), took %s", elapsed)
		}

		if err := liveSess.Send(agent.LiveRequest{RealtimeInput: audioStreamEndSignal{}}); err != nil {
			t.Fatalf("Send(audioStreamEndSignal): %v", err)
		}
		rt := conn2.snapshot()
		if len(rt) != 1 || !rt[0].AudioStreamEnd || rt[0].ActivityEnd != nil {
			t.Fatalf("expected AudioStreamEnd=true without ActivityEnd, got %+v", rt)
		}

		stateMu.Lock()
		gotStates := append([]string(nil), states...)
		stateMu.Unlock()
		if len(gotStates) != 2 || gotStates[0] != "reconnecting" || gotStates[1] != "connected" {
			t.Fatalf("expected [reconnecting connected], got %v", gotStates)
		}

		cancel()
		<-evDone
	})

	t.Run("dial_timeout_closes_late_connection", func(t *testing.T) {
		conn1 := newFakeSDKLiveConn()
		lateConn := newFakeSDKLiveConn()
		conn3 := newFakeSDKLiveConn()
		var dials atomic.Int32
		reconnected := make(chan struct{}, 1)

		liveAgent, err := newComputerUseLiveAgent(LiveAgentConfig{
			ModelName:        DefaultTranscribeLiveModel,
			connectTimeout:   40 * time.Millisecond,
			reconnectBackoff: 5 * time.Millisecond,
			maxReconnects:    4,
			OnReconnect: func(_ bool) {
				select {
				case reconnected <- struct{}{}:
				default:
				}
			},
			connectFn: func(_ context.Context, _ string, _ *genai.LiveConnectConfig) (sdkLiveConn, error) {
				switch dials.Add(1) {
				case 1:
					return conn1, nil
				case 2:
					time.Sleep(110 * time.Millisecond)
					return lateConn, nil
				default:
					return conn3, nil
				}
			},
		})
		if err != nil {
			t.Fatalf("newComputerUseLiveAgent: %v", err)
		}
		r, err := runner.New(runner.Config{
			AppName:           "computer_use",
			Agent:             liveAgent,
			SessionService:    session.InMemoryService(),
			AutoCreateSession: true,
		})
		if err != nil {
			t.Fatalf("runner.New: %v", err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		liveSess, events, err := r.RunLive(ctx, "u1", "s15-timeout", agent.LiveRunConfig{})
		if err != nil {
			t.Fatalf("RunLive: %v", err)
		}
		defer func() { _ = liveSess.Close() }()

		evDone := make(chan struct{})
		go func() {
			defer close(evDone)
			for range events {
			}
		}()

		close(conn1.recvCh)
		select {
		case <-reconnected:
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for reconnect after dial timeout")
		}

		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) && !lateConn.closed.Load() {
			time.Sleep(5 * time.Millisecond)
		}
		if !lateConn.closed.Load() {
			t.Fatal("expected late-completing connection from timed-out dial to be closed")
		}

		cancel()
		<-evDone
	})

	t.Run("fifo_pcm_ring_buffer_replays_bounded_and_skips_when_muted", func(t *testing.T) {
		for _, mutedDuringReconnect := range []bool{false, true} {
			name := "unmuted_replays_fifo"
			if mutedDuringReconnect {
				name = "muted_never_replays"
			}
			t.Run(name, func(t *testing.T) {
				conn1 := newFakeSDKLiveConn()
				conn2 := newFakeSDKLiveConn()
				dialStarted := make(chan struct{}, 1)
				allowDial := make(chan struct{})
				reconnected := make(chan struct{}, 1)
				var dials atomic.Int32
				var muted atomic.Bool

				liveAgent, err := newComputerUseLiveAgent(LiveAgentConfig{
					ModelName:                 DefaultTranscribeLiveModel,
					reconnectBackoff:          5 * time.Millisecond,
					maxReconnects:             3,
					reconnectAudioBufferBytes: 16,
					IsMuted:                   muted.Load,
					OnReconnect: func(_ bool) {
						select {
						case reconnected <- struct{}{}:
						default:
						}
					},
					connectFn: func(_ context.Context, _ string, _ *genai.LiveConnectConfig) (sdkLiveConn, error) {
						if dials.Add(1) == 1 {
							return conn1, nil
						}
						select {
						case dialStarted <- struct{}{}:
						default:
						}
						<-allowDial
						return conn2, nil
					},
				})
				if err != nil {
					t.Fatalf("newComputerUseLiveAgent: %v", err)
				}
				r, err := runner.New(runner.Config{
					AppName:           "computer_use",
					Agent:             liveAgent,
					SessionService:    session.InMemoryService(),
					AutoCreateSession: true,
				})
				if err != nil {
					t.Fatalf("runner.New: %v", err)
				}
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				defer cancel()
				liveSess, events, err := r.RunLive(ctx, "u1", "s15-ring-"+name, agent.LiveRunConfig{})
				if err != nil {
					t.Fatalf("RunLive: %v", err)
				}
				defer func() { _ = liveSess.Close() }()

				evDone := make(chan struct{})
				go func() {
					defer close(evDone)
					for range events {
					}
				}()

				close(conn1.recvCh)
				select {
				case <-dialStarted:
				case <-time.After(time.Second):
					t.Fatal("timed out waiting for reconnect dial to start")
				}

				for _, chunk := range [][]byte{[]byte("chunk-1-"), []byte("chunk-2-"), []byte("chunk-3-")} {
					if err := liveSess.Send(agent.LiveRequest{
						RealtimeInput: &genai.Blob{Data: chunk, MIMEType: "audio/pcm;rate=16000"},
					}); err != nil {
						t.Fatalf("Send audio while reconnecting: %v", err)
					}
				}
				if mutedDuringReconnect {
					muted.Store(true)
					if err := liveSess.Send(agent.LiveRequest{RealtimeInput: audioStreamEndSignal{}}); err != nil {
						t.Fatalf("Send audioStreamEndSignal while reconnecting: %v", err)
					}
				}

				close(allowDial)
				select {
				case <-reconnected:
				case <-time.After(time.Second):
					t.Fatal("timed out waiting for reconnect completion")
				}

				rt := conn2.snapshot()
				if mutedDuringReconnect {
					if len(rt) != 0 {
						t.Fatalf(
							"expected 0 replayed audio chunks when muted during reconnect, got %d: %+v",
							len(rt),
							rt,
						)
					}
				} else {
					if len(rt) != 2 {
						t.Fatalf("expected 2 FIFO replayed audio chunks (bounded 16B ring), got %d: %+v", len(rt), rt)
					}
					if string(rt[0].Audio.Data) != "chunk-2-" || string(rt[1].Audio.Data) != "chunk-3-" {
						t.Fatalf("expected FIFO replay [chunk-2-, chunk-3-], got [%q, %q]",
							string(rt[0].Audio.Data), string(rt[1].Audio.Data))
					}
				}

				cancel()
				<-evDone
			})
		}
	})
}

func TestComputerUseLiveAgentBuildConnectConfigTransparentByBackend(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name            string
		clientCfg       *genai.ClientConfig
		wantTransparent bool
	}{
		{
			name:            "nil_client_config_defaults_non_transparent",
			clientCfg:       nil,
			wantTransparent: false,
		},
		{
			name:            "ai_studio_gemini_api_disables_transparent",
			clientCfg:       &genai.ClientConfig{Backend: genai.BackendGeminiAPI, APIKey: "test-key"},
			wantTransparent: false,
		},
		{
			name:            "vertex_ai_enables_transparent",
			clientCfg:       &genai.ClientConfig{Backend: genai.BackendVertexAI, Project: "p", Location: "us-central1"},
			wantTransparent: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ag, err := newComputerUseLiveAgent(LiveAgentConfig{
				ModelName:    DefaultTranscribeLiveModel,
				ClientConfig: tc.clientCfg,
			})
			if err != nil {
				t.Fatalf("newComputerUseLiveAgent: %v", err)
			}
			cfg := ag.buildConnectConfig("resume-tok")
			if cfg.SessionResumption == nil {
				t.Fatal("expected non-nil SessionResumption")
			}
			if cfg.SessionResumption.Handle != "resume-tok" {
				t.Fatalf("expected handle resume-tok, got %q", cfg.SessionResumption.Handle)
			}
			if cfg.SessionResumption.Transparent != tc.wantTransparent {
				t.Fatalf("Transparent=%v, want %v", cfg.SessionResumption.Transparent, tc.wantTransparent)
			}
		})
	}
}
