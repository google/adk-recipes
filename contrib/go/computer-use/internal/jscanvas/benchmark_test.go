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

package jscanvas

import (
	"context"
	"os/exec"
	"testing"
	"time"

	"github.com/google/adk-recipes/contrib/go/computer-use/internal/actions"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/desktop"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/safety"
)

// TestSpikeLatencyMeasurements captures real wall-clock micro-benchmarks on
// this host comparing cold Node spawn, warm persistent JS Canvas VM overhead,
// and direct Go actions.Executor dispatch.
func TestSpikeLatencyMeasurements(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// 1. Cold `node -e` spawn (median of 5 runs).
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skipf("node not found: %v", err)
	}
	var coldTotal time.Duration
	const coldRuns = 5
	for i := 0; i < coldRuns; i++ {
		t0 := time.Now()
		if err := exec.CommandContext(ctx, nodeBin, "-e", "1+1").Run(); err != nil {
			t.Fatalf("cold node: %v", err)
		}
		coldTotal += time.Since(t0)
	}
	coldAvgMs := float64(coldTotal.Microseconds()) / float64(coldRuns) / 1000.0

	// 2. Warm persistent Canvas VM overhead (20 no-op evals).
	bridge := &fakeBridge{}
	c, st, _ := newTestCanvas(t, safety.EngineConfig{ChecksDisabled: true}, bridge)
	st.ApplyControlsSnapshot("App", []desktop.Control{
		{ID: 1, Label: "Name", Role: "textbox", X: 300, Y: 200, W: 200, H: 30},
		{ID: 2, Label: "Email", Role: "textbox", X: 300, Y: 260, W: 200, H: 30},
		{ID: 3, Label: "Save", Role: "button", X: 700, Y: 360, W: 90, H: 32},
	}, nil, "", "")
	if err := c.Warmup(ctx); err != nil {
		t.Fatalf("Warmup: %v", err)
	}

	const warmRuns = 20
	var warmNoopMs float64
	for i := 0; i < warmRuns; i++ {
		res, err := c.RunOneShot(ctx, BlockSpec{Code: `return 1 + 1;`})
		if err != nil || !res.OK {
			t.Fatalf("warm noop failed: err=%v res=%+v", err, res)
		}
		warmNoopMs += res.ElapsedMs
	}
	warmNoopMs /= warmRuns

	// 3. Warm Canvas 5-action concatenated script (with 5ms simulated OS host action time).
	bridge.delay = 5 * time.Millisecond
	const actRuns = 5
	var jsTotalMs, jsVMMs float64
	fiveStepCode := `
await click("Name");
await type("Ada");
await click("Email");
await type("ada@example.com");
await click("Save");
`
	for i := 0; i < actRuns; i++ {
		res, err := c.RunOneShot(ctx, BlockSpec{Code: fiveStepCode})
		if err != nil || !res.OK || res.ActionsExecuted != 5 {
			t.Fatalf("5-step js failed: err=%v res=%+v", err, res)
		}
		jsTotalMs += res.ElapsedMs
		jsVMMs += res.VMOverheadMs
	}
	jsTotalMs /= actRuns
	jsVMMs /= actRuns

	// 4. Direct Go actions.Executor 5-action loop (same 5ms host delay).
	directBridge := &fakeBridge{delay: 5 * time.Millisecond}
	directExec := actions.NewExecutor(actions.Config{
		Bridge:       directBridge,
		Desktop:      st,
		Safety:       safety.NewEngine(safety.EngineConfig{ChecksDisabled: true}),
		DedupeWindow: time.Nanosecond,
		FrameSnapshot: func() actions.FrameInfo {
			return actions.FrameInfo{FrameID: 1, Width: 1280, Height: 720}
		},
	})
	cmds := []protocol.ActionCommand{
		{Kind: protocol.ActionClick, FrameID: 1, Args: map[string]any{"x": 300, "y": 200}},
		{Kind: protocol.ActionTypeText, FrameID: 1, Args: map[string]any{"text": "Ada"}},
		{Kind: protocol.ActionClick, FrameID: 1, Args: map[string]any{"x": 300, "y": 260}},
		{Kind: protocol.ActionTypeText, FrameID: 1, Args: map[string]any{"text": "ada@example.com"}},
		{Kind: protocol.ActionClick, FrameID: 1, Args: map[string]any{"x": 700, "y": 360}},
	}
	var goDirectTotal time.Duration
	for i := 0; i < actRuns; i++ {
		t0 := time.Now()
		for _, cmd := range cmds {
			r := directExec.Execute(ctx, cmd)
			if !r.OK {
				t.Fatalf("direct execute failed: %+v", r)
			}
		}
		goDirectTotal += time.Since(t0)
	}
	goDirectMs := float64(goDirectTotal.Microseconds()) / float64(actRuns) / 1000.0

	t.Logf("\n=== JS FAST CANVAS LATENCY MEASUREMENTS ===\n"+
		"  Cold `node -e` spawn avg (%d runs):       %.2f ms\n"+
		"  Warm Canvas VM no-op eval (%d runs):      %.2f ms\n"+
		"  Direct Go Executor 5 OS actions (5ms ea): %.2f ms\n"+
		"  Warm Canvas JS 5 OS actions (5ms ea):     %.2f ms (JS VM+RPC overhead = %.2f ms, +%.2f ms/action)\n"+
		"  Speedup vs cold spawn per eval:           %.1fx",
		coldRuns, coldAvgMs,
		warmRuns, warmNoopMs,
		goDirectMs,
		jsTotalMs, jsVMMs, jsVMMs/5.0,
		coldAvgMs/maxFloat(warmNoopMs, 0.01),
	)
	if warmNoopMs > 15.0 {
		t.Fatalf("warm persistent VM overhead unexpectedly slow: %.2f ms", warmNoopMs)
	}
}

func maxFloat(a, b float64) float64 {
	if a > b {
		return a
	}
	return b
}
