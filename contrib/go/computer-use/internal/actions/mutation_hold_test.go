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

package actions

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/adk-recipes/contrib/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/safety"
)

func TestExecutorMutationHoldRefCountZeroAllocAndCancel(t *testing.T) {
	var sent atomic.Int32
	br := &fakeBridge{
		connected: true,
		sendActionFn: func(_ context.Context, _ protocol.ActionCommand) (ActionAck, error) {
			sent.Add(1)
			return ActionAck{OK: true}, nil
		},
	}
	exec := NewExecutor(Config{
		Bridge:       br,
		Safety:       safety.NewEngine(safety.EngineConfig{ProbeEnabled: false, ChecksDisabled: true}),
		DedupeWindow: time.Nanosecond,
	})

	// 1. 0-alloc fast path when holdCount == 0.
	ctx := context.Background()
	allocs := testing.AllocsPerRun(50, func() {
		if err := exec.WaitMutationHold(ctx); err != nil {
			t.Fatalf("WaitMutationHold fast path error: %v", err)
		}
	})
	if allocs != 0 {
		t.Fatalf("WaitMutationHold fast path allocs = %v, want 0", allocs)
	}

	// 2. Reference counting + idempotent release: two holds require both releases.
	rel1 := exec.HoldMutations()
	rel2 := exec.HoldMutations()

	// Non-mutating wait action must NOT block on mutation hold.
	waitRes := exec.Execute(ctx, protocol.ActionCommand{
		Kind: protocol.ActionWait,
		Args: map[string]any{"duration_ms": 1},
	})
	if !waitRes.OK {
		t.Fatalf("non-mutating wait failed under hold: %+v", waitRes)
	}

	// Mutating click blocks until BOTH holds release.
	clickDone := make(chan Result, 1)
	go func() {
		clickDone <- exec.Execute(ctx, protocol.ActionCommand{
			Kind: protocol.ActionClick,
			Args: map[string]any{"x": 100, "y": 100},
		})
	}()

	// Releasing rel1 twice (idempotent sync.Once) must still keep rel2 active.
	rel1()
	rel1()
	select {
	case res := <-clickDone:
		t.Fatalf("click committed while second hold still active: %+v", res)
	case <-time.After(40 * time.Millisecond):
	}

	rel2()
	select {
	case res := <-clickDone:
		if !res.OK {
			t.Fatalf("click failed after all holds released: %+v", res)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("timed out waiting for click after holds released")
	}

	// 3. Context cancellation while held aborts without ever committing.
	beforeSent := sent.Load()
	rel3 := exec.HoldMutations()
	cctx, cancel := context.WithCancel(context.Background())
	cancelDone := make(chan Result, 1)
	go func() {
		cancelDone <- exec.Execute(cctx, protocol.ActionCommand{
			Kind: protocol.ActionClick,
			Args: map[string]any{"x": 200, "y": 200},
		})
	}()
	time.Sleep(20 * time.Millisecond)
	cancel()
	rel3()

	select {
	case res := <-cancelDone:
		if res.OK || res.Status != "cancelled" {
			t.Fatalf("expected cancelled result on ctx cancel while held, got %+v", res)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("timed out waiting for cancelled click")
	}
	if got := sent.Load(); got != beforeSent {
		t.Fatalf("cancelled click committed to bridge: sent %d -> %d", beforeSent, got)
	}
}
