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

package linux

import (
	"context"
	"sync"
	"testing"

	"github.com/google/adk-recipes/contrib/go/computer-use/internal/protocol"
)

type fakeLinuxOverlaySink struct {
	mu      sync.Mutex
	updates []protocol.OverlaySnapshot
	closed  bool
}

func (f *fakeLinuxOverlaySink) Update(snap protocol.OverlaySnapshot) {
	f.mu.Lock()
	f.updates = append(f.updates, snap)
	f.mu.Unlock()
}

func (f *fakeLinuxOverlaySink) Close() error {
	f.mu.Lock()
	f.closed = true
	f.mu.Unlock()
	return nil
}

func TestLinuxNativeOverlayOptInAndHeadlessSafe(t *testing.T) {
	// Strictly OFF by default (headless/Docker/OSWorld safety invariant).
	t.Setenv("ADK_COMPUTER_USE_NATIVE_OVERLAY", "")
	if linuxNativeOverlayEnabled(Config{}) {
		t.Fatal("expected Linux native overlay OFF by default")
	}
	t.Setenv("ADK_COMPUTER_USE_NATIVE_OVERLAY", "0")
	if linuxNativeOverlayEnabled(Config{}) {
		t.Fatal("expected ADK_COMPUTER_USE_NATIVE_OVERLAY=0 to stay OFF")
	}
	t.Setenv("ADK_COMPUTER_USE_NATIVE_OVERLAY", "1")
	if !linuxNativeOverlayEnabled(Config{}) {
		t.Fatal("expected ADK_COMPUTER_USE_NATIVE_OVERLAY=1 to opt in")
	}

	// Headless DISPLAY="" degrades gracefully without crashing.
	t.Setenv("DISPLAY", "")
	if ov, err := startNativeX11Overlay(); ov != nil || err == nil {
		t.Fatalf("expected graceful error on empty DISPLAY, got ov=%v err=%v", ov, err)
	}
}

func TestLinuxHostRoutesOverlayControlFramesToNativeSink(t *testing.T) {
	h := New(Config{ServerURL: "http://127.0.0.1:4848"})
	sink := &fakeLinuxOverlaySink{}
	h.mu.Lock()
	h.nativeOverlay = sink
	h.mu.Unlock()

	raw := []byte(
		`{"type":"overlay","payload":{"type":"snapshot","snapshot":{"version":3,"annotations":[{"id":"a1","kind":"circle","x":400,"y":500,"w":80,"h":80}]}}}`,
	)
	h.handleControlMessage(context.Background(), raw)
	h.handleControlMessage(context.Background(), []byte(`{"type":"emergency_stop"}`))

	sink.mu.Lock()
	defer sink.mu.Unlock()
	if len(sink.updates) != 2 {
		t.Fatalf("expected 2 overlay sink updates (snapshot + emergency_stop clear), got %d", len(sink.updates))
	}
	if sink.updates[0].Version != 3 || len(sink.updates[0].Annotations) != 1 {
		t.Fatalf("unexpected first overlay snapshot: %+v", sink.updates[0])
	}
	if len(sink.updates[1].Annotations) != 0 {
		t.Fatalf("expected empty snapshot on emergency_stop, got %+v", sink.updates[1])
	}
}
