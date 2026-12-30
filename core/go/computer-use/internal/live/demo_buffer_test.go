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
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestDemoBufferRingCapTTLSanitizationAndRenderBudget(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	var mu sync.Mutex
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

	buf := NewDemoBuffer()
	buf.SetClock(clock)

	// 1. Ring cap of 8 steps keeps the newest 8.
	for i := 1; i <= 11; i++ {
		ok := buf.Record(DemoStep{
			App:          "Sheets",
			Window:       "Q3 Budget",
			Source:       "user_click",
			ClickedRole:  "AXButton",
			ClickedLabel: fmt.Sprintf("Row %d Approve", i),
			ClickX:       200 + i*10,
			ClickY:       300 + i*5,
			Summary:      fmt.Sprintf("Approved row %d", i),
		})
		if !ok {
			t.Fatalf("expected Record(%d) to succeed", i)
		}
		advance(time.Second)
	}
	steps := buf.Steps()
	if len(steps) != demoBufferMaxSteps {
		t.Fatalf("len(Steps) = %d, want %d", len(steps), demoBufferMaxSteps)
	}
	if steps[0].ClickedLabel != "Row 4 Approve" || steps[7].ClickedLabel != "Row 11 Approve" {
		t.Fatalf("unexpected ring bounds: first=%q last=%q", steps[0].ClickedLabel, steps[7].ClickedLabel)
	}

	// 2. Render budget <= 1200 chars and carries untrusted evidence header.
	rendered := buf.Render(demoBufferMaxRenderChars)
	if !strings.HasPrefix(rendered, demoBufferHeaderLine+"\n") {
		t.Fatalf("expected untrusted demo header, got:\n%s", rendered)
	}
	if len(rendered) > demoBufferMaxRenderChars {
		t.Fatalf("rendered len=%d exceeds cap %d", len(rendered), demoBufferMaxRenderChars)
	}
	if !strings.Contains(rendered, "Row 11 Approve") {
		t.Fatalf("expected newest step in rendered output:\n%s", rendered)
	}

	// 3. Secret scrubbing & rejection of sensitive targets / denylisted apps.
	if buf.Record(DemoStep{
		App:          "1Password",
		Window:       "Vault",
		Source:       "user_click",
		ClickedRole:  "AXButton",
		ClickedLabel: "Unlock",
	}) {
		t.Fatal("expected denylisted app step to be rejected")
	}
	if buf.Record(DemoStep{
		App:          "Safari",
		Window:       "Login",
		Source:       "user_click",
		ClickedRole:  "AXSecureTextField",
		ClickedLabel: "Enter text",
		ClickX:       400,
		ClickY:       300,
	}) {
		t.Fatal("expected AXSecureTextField step to be rejected")
	}
	if buf.Record(DemoStep{
		App:          "Safari",
		Window:       "Checkout",
		Source:       "user_click",
		ClickedRole:  "AXTextField",
		ClickedLabel: "Credit Card Number",
		ClickX:       400,
		ClickY:       300,
	}) {
		t.Fatal("expected sensitive label step to be rejected")
	}

	// Inline API-key secret in summary/window must be scrubbed before storage.
	fakeSecret := "AIza" + "SyDummySecretKeyValue1234567890abcd"
	if !buf.Record(DemoStep{
		App:           "Notes",
		Window:        "Scratch",
		Source:        "idle_diff",
		Summary:       "Copied key " + fakeSecret + "\nnext line",
		AddedControls: []string{"Approve", "Password Field"},
		DHashDelta:    12,
	}) {
		t.Fatal("expected scrubbed step to record")
	}
	afterScrub := buf.Render(demoBufferMaxRenderChars)
	if strings.Contains(afterScrub, fakeSecret) {
		t.Fatalf("secret leaked into DemoBuffer render:\n%s", afterScrub)
	}
	if strings.Contains(afterScrub, "Password Field") {
		t.Fatalf("sensitive control label leaked into DemoBuffer render:\n%s", afterScrub)
	}

	// 4. TTL expiry (2 minutes) omits stale steps automatically.
	advance(2*time.Minute + time.Second)
	if got := buf.Steps(); len(got) != 0 {
		t.Fatalf("expected all steps expired after 2m TTL, got %d", len(got))
	}
	if got := buf.Render(demoBufferMaxRenderChars); got != "" {
		t.Fatalf("expected empty Render after TTL expiry, got %q", got)
	}
}

func TestSessionContextDemoBufferPrivacyWipesAndPlannerRendering(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 5, 1, 14, 0, 0, 0, time.UTC)
	sc := NewSessionContext()
	sc.SetClock(func() time.Time { return now })

	// Empty DemoBuffer adds zero lines to RenderPromptContext.
	sc.UpdateWorkspace("Numbers", "com.apple.iWork.Numbers", "", false)
	if r := sc.RenderPromptContext(ContextRenderOptions{MaxChars: 1600}); strings.Contains(r, demoBufferHeaderLine) {
		t.Fatalf("unexpected demo header when buffer is empty:\n%s", r)
	}

	// Recording valid manual edit steps injects the untrusted demo block into Planner context.
	if !sc.RecordDemoStep(DemoStep{
		App:           "Numbers",
		Window:        "Q3 Expenses",
		Source:        "user_click",
		ClickedRole:   "AXButton",
		ClickedLabel:  "Mark Approved",
		ClickX:        620,
		ClickY:        310,
		AddedControls: []string{"Approved"},
		DHashDelta:    10,
	}) {
		t.Fatal("expected RecordDemoStep to succeed")
	}
	rendered := sc.RenderPromptContext(ContextRenderOptions{
		IncludeTurns:    true,
		IncludeActions:  true,
		IncludeInsights: true,
		MaxChars:        1800,
	})
	if !strings.Contains(rendered, demoBufferHeaderLine) || !strings.Contains(rendered, "Mark Approved") {
		t.Fatalf("expected RenderPromptContext to include demo step:\n%s", rendered)
	}

	// 1. SetPrivacyPaused(true) atomically wipes DemoBuffer and blocks new recordings.
	sc.SetPrivacyPaused(true)
	if got := sc.DemoSteps(); len(got) != 0 {
		t.Fatalf("expected DemoSteps empty after SetPrivacyPaused(true), got %+v", got)
	}
	if sc.RecordDemoStep(DemoStep{App: "Numbers", Source: "user_click", ClickedLabel: "Blocked", ClickX: 10, ClickY: 10}) {
		t.Fatal("expected RecordDemoStep no-op while PrivacyPaused")
	}
	if r := sc.RenderPromptContext(ContextRenderOptions{MaxChars: 1600}); strings.Contains(r, demoBufferHeaderLine) {
		t.Fatalf("expected demo block omitted while PrivacyPaused:\n%s", r)
	}
	sc.SetPrivacyPaused(false)
	if got := sc.DemoSteps(); len(got) != 0 {
		t.Fatalf("expected DemoSteps to remain wiped after resuming from PrivacyPaused, got %+v", got)
	}

	// 2. Denylisted workspace atomically wipes DemoBuffer.
	if !sc.RecordDemoStep(DemoStep{App: "Numbers", Source: "soft_yield", Summary: "Edited row 1", DHashDelta: 8}) {
		t.Fatal("expected RecordDemoStep after unpause")
	}
	sc.UpdateWorkspace("1Password", "com.1password.1password", "", true)
	if got := sc.DemoSteps(); len(got) != 0 {
		t.Fatalf("expected DemoSteps wiped on denylisted workspace, got %+v", got)
	}
	if sc.RecordDemoStep(DemoStep{App: "Numbers", Source: "soft_yield", Summary: "Blocked", DHashDelta: 8}) {
		t.Fatal("expected RecordDemoStep no-op while denylisted")
	}
	sc.UpdateWorkspace("Numbers", "com.apple.iWork.Numbers", "", false)

	// 3. SecureInput atomically wipes DemoBuffer and blocks recording.
	if !sc.RecordDemoStep(DemoStep{App: "Numbers", Source: "soft_yield", Summary: "Edited row 2", DHashDelta: 9}) {
		t.Fatal("expected RecordDemoStep after leaving denylist")
	}
	sc.UpdateUserActivity(false, false, true, false)
	if got := sc.DemoSteps(); len(got) != 0 {
		t.Fatalf("expected DemoSteps wiped on SecureInput, got %+v", got)
	}
	if sc.RecordDemoStep(DemoStep{App: "Numbers", Source: "soft_yield", Summary: "Blocked", DHashDelta: 9}) {
		t.Fatal("expected RecordDemoStep no-op during SecureInput")
	}
	sc.UpdateUserActivity(false, false, false, false)

	// 4. Reset() atomically wipes DemoBuffer.
	if !sc.RecordDemoStep(DemoStep{App: "Numbers", Source: "idle_diff", Summary: "Edited row 3", DHashDelta: 11}) {
		t.Fatal("expected RecordDemoStep before Reset")
	}
	sc.Reset()
	if got := sc.DemoSteps(); len(got) != 0 {
		t.Fatalf("expected DemoSteps wiped on Reset(), got %+v", got)
	}
}

func TestDemoBufferRecordFiltersSensitiveSummaryAndWindow(t *testing.T) {
	t.Parallel()

	buf := NewDemoBuffer()

	// 1. Sensitive Summary with no other non-sensitive data must be rejected outright.
	if buf.Record(DemoStep{
		App:     "Messages",
		Window:  "Chat",
		Source:  "soft_yield",
		Summary: `controls_added=["Your verification code is 482913"]`,
	}) {
		t.Fatal("expected sensitive-only Summary step to be rejected")
	}

	// 2. Sensitive Summary alongside a non-sensitive DHashDelta must strip Summary so OTP never leaks.
	if !buf.Record(DemoStep{
		App:           "Messages",
		Window:        "Chat",
		Source:        "soft_yield",
		Summary:       `User edited: controls_added=["Your verification code is 482913"]`,
		AddedControls: []string{"Your verification code is 482913", "Reply"},
		DHashDelta:    6,
	}) {
		t.Fatal("expected step with safe DHashDelta + safe control to record")
	}
	rendered := buf.Render(1200)
	if strings.Contains(rendered, "482913") || strings.Contains(strings.ToLower(rendered), "verification code") {
		t.Fatalf("sensitive verification code leaked into DemoBuffer.Render:\n%s", rendered)
	}
	if !strings.Contains(rendered, "Reply") {
		t.Fatalf("expected safe control label preserved in DemoBuffer.Render:\n%s", rendered)
	}

	// 3. Sensitive Window title must be rejected.
	if buf.Record(DemoStep{
		App:        "Safari",
		Window:     "Enter your One-Time Password",
		Source:     "idle_diff",
		Summary:    "Edited form",
		DHashDelta: 10,
	}) {
		t.Fatal("expected sensitive Window title step to be rejected")
	}
}
