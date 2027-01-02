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
	"slices"
	"testing"

	"github.com/google/adk-recipes/core/go/computer-use/internal/desktop"
	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
	"github.com/google/adk-recipes/core/go/computer-use/internal/safety"
)

func TestBlockReportsEveryClickWithItsLabel(t *testing.T) {
	bridge := &fakeBridge{}
	c, st, _ := newTestCanvas(t, safety.EngineConfig{ChecksDisabled: true}, bridge)
	button := func(id int, label string, y int) desktop.Control {
		return desktop.Control{ID: id, Label: label, Role: "button", X: 100, Y: y, W: 40, H: 20}
	}
	st.ApplyControlsSnapshot("Tasks", []desktop.Control{button(1, "Save", 100), button(2, "Follow", 200), button(3, "Follow", 300)}, nil, "", "")
	bridge.onSend = func(protocol.ActionCommand) { // every action renames the first button
		st.ApplyControlsSnapshot("Tasks", []desktop.Control{button(1, "Saved", 100), button(2, "Follow", 200), button(3, "Follow", 300)}, nil, "", "")
	}
	code := `await click("#1"); await hover(10, 10); await scroll({x: 500, y: 500, dx: 0, dy: 300}); await doubleClick(110, 95);
await drag({x: 1, y: 1}, {x: 9, y: 9}); await rightClick(5, 5); await click(100, 200); await tripleClick(700, 710);`
	res, err := c.RunOneShot(context.Background(), BlockSpec{Code: code})
	want := []Click{{100, 100, "Save"}, {110, 95, "Saved"}, {100, 200, ""}, {700, 710, ""}} // two buttons say "Follow", none is at 700,710
	if err != nil || !res.OK || !slices.Equal(res.Clicks, want) {
		t.Fatalf("err=%v ok=%v clicks=%+v, want %+v", err, res.OK, res.Clicks, want)
	}
}
