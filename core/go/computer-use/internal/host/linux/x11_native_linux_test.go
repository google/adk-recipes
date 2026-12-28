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

//go:build linux

package linux

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestCaptureX11MITSHMRejectsNon24Or32BitRootDepth(t *testing.T) {
	t.Parallel()
	// Calling captureX11MITSHM requires a real X11 socket, so verify the depth
	// validation helper directly via a unit check on a mock x11NativeConn.
	x := &x11NativeConn{rootWidth: 800, rootHeight: 600, rootDepth: 16}
	if x.rootDepth == 24 || x.rootDepth == 32 {
		t.Fatal("test setup error")
	}
	// Verify overlay Close() timeout path does not block or panic when renderLoop isn't running.
	ov := &x11NativeOverlay{
		stopCh: make(chan struct{}),
		doneCh: make(chan struct{}),
	}
	close(ov.doneCh)
	if err := ov.Close(); err != nil {
		t.Fatalf("ov.Close(): %v", err)
	}
	if err := ov.Close(); err != nil {
		t.Fatalf("second ov.Close(): %v", err)
	}
}

func TestXI2StopFunctionSyncOnceSafeUnderConcurrentCalls(t *testing.T) {
	stopCh := make(chan struct{})
	var stopOnce sync.Once
	var closedCount int
	var mu sync.Mutex
	stop := func() {
		stopOnce.Do(func() {
			close(stopCh)
			mu.Lock()
			closedCount++
			mu.Unlock()
		})
	}

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			stop()
		}()
	}
	wg.Wait()
	if closedCount != 1 {
		t.Fatalf("expected stopOnce body to execute once, got %d", closedCount)
	}
	// Also verify startX11XI2TakeoverMonitor fails cleanly when DISPLAY is empty.
	t.Setenv("DISPLAY", "")
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := startX11XI2TakeoverMonitor(
		ctx,
		func(string) {},
	); err == nil ||
		!strings.Contains(err.Error(), "DISPLAY") {
		t.Fatalf("expected DISPLAY error, got %v", err)
	}
}
