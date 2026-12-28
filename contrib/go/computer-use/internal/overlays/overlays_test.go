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

package overlays

import (
	"errors"
	"math"
	"strings"
	"sync"
	"testing"

	"github.com/google/adk-recipes/contrib/go/computer-use/internal/protocol"
)

func TestSanitizeSVGStripsUnsafeAndRejectsDTD(t *testing.T) {
	dirty := `<svg viewBox="0 0 100 100" onload="alert(1)">
		<script>alert("xss")</script>
		<foreignObject><div>html</div></foreignObject>
		<iframe src="https://evil.example"></iframe>
		<defs><rect id="box" width="10" height="10"/></defs>
		<rect x="1" y="2" width="20" height="20" onclick="evil()" fill="url(https://evil.example/p)" stroke="#38bdf8"/>
		<a href="javascript:alert(1)"><text>nope</text></a>
		<image href="https://evil.example/tracker.png"/>
		<image xlink:href="data:image/png;base64,iVBORw0KGgo=" width="10" height="10" xmlns:xlink="http://www.w3.org/1999/xlink"/>
		<use xlink:href="https://evil.example/defs.svg#x" xmlns:xlink="http://www.w3.org/1999/xlink"/>
		<use xlink:href="#box" xmlns:xlink="http://www.w3.org/1999/xlink"/>
		<text x="5" y="15">Safe Label</text>
	</svg>`

	clean, err := SanitizeSVG(dirty)
	if err != nil {
		t.Fatalf("SanitizeSVG failed on valid-XML dirty SVG: %v", err)
	}
	for _, forbidden := range []string{
		"<script", "alert(", "<foreignobject", "<iframe", "onload=", "onclick=",
		"javascript:", "evil.example", "tracker.png",
	} {
		if strings.Contains(strings.ToLower(clean), forbidden) {
			t.Fatalf("sanitized SVG still contains %q:\n%s", forbidden, clean)
		}
	}
	for _, expected := range []string{
		`xmlns="http://www.w3.org/2000/svg"`,
		`href="data:image/png;base64,iVBORw0KGgo="`,
		`href="#box"`,
		`Safe Label`,
		`stroke="#38bdf8"`,
	} {
		if !strings.Contains(clean, expected) {
			t.Fatalf("sanitized SVG missing expected %q:\n%s", expected, clean)
		}
	}

	// Reject DTD/ENTITY, non-SVG root, malformed XML, empty, and oversized.
	for _, bad := range []string{
		"",
		`<!DOCTYPE svg [<!ENTITY xxe SYSTEM "file:///etc/passwd">]><svg>&xxe;</svg>`,
		`<html><body>not svg</body></html>`,
		`<svg><rect></svg>`,
		`<svg>` + strings.Repeat("a", MaxSVGBytes) + `</svg>`,
	} {
		if _, err := SanitizeSVG(bad); !errors.Is(err, ErrUnsafeSVG) {
			t.Fatalf("expected ErrUnsafeSVG for %q..., got %v", bad[:min(40, len(bad))], err)
		}
	}

	uri, err := SVGToDataURI(`<svg><circle cx="5" cy="5" r="4"/></svg>`)
	if err != nil || !strings.HasPrefix(uri, "data:image/svg+xml;base64,") {
		t.Fatalf("unexpected SVGToDataURI result: %q %v", uri, err)
	}
}

func TestOverlayStoreLifecycleClampingAndTTL(t *testing.T) {
	now := 1000.0
	st := NewStore(WithClock(func() float64 { return now }))

	// ShowCard clamps W/H to <= 420 and sanitizes DiagramSvgBlock.
	card, err := st.ShowCard(protocol.OverlayCard{
		ID:     "c1",
		Title:  "Status",
		W:      900,
		H:      800,
		Pinned: true,
		Blocks: []protocol.CardBlock{
			protocol.NewDiagramSvgBlock(
				`<svg onload="evil()"><rect width="10" height="10"/><script>x()</script></svg>`,
				"diagram",
				nil,
				nil,
			),
		},
	})
	if err != nil {
		t.Fatalf("ShowCard: %v", err)
	}
	if card.W != protocol.MaxCardWidth || card.H != protocol.MaxCardHeight {
		t.Fatalf("card not clamped: w=%d h=%d", card.W, card.H)
	}
	if strings.Contains(card.Blocks[0].DiagramSVG.SVG, "script") ||
		strings.Contains(card.Blocks[0].DiagramSVG.SVG, "onload") {
		t.Fatalf("card SVG not sanitized: %s", card.Blocks[0].DiagramSVG.SVG)
	}

	// Unpinned card + UpdateCard.
	_, err = st.ShowCard(protocol.OverlayCard{ID: "c2", Title: "Temp", W: 200, H: 150})
	if err != nil {
		t.Fatalf("ShowCard c2: %v", err)
	}
	newTitle := "Updated"
	bigW := 999
	patched, err := st.UpdateCard("c2", protocol.CardPatch{Title: &newTitle, W: &bigW})
	if err != nil || patched == nil || patched.Title != "Updated" || patched.W != protocol.MaxCardWidth {
		t.Fatalf("UpdateCard failed: %+v %v", patched, err)
	}

	// Annotation with TTL=5s.
	_, err = st.AddAnnotation(protocol.Annotation{
		ID:   "a1",
		Kind: protocol.AnnotationBox,
		X:    100, Y: 100, W: 50, H: 50,
		TTLS: 5.0,
	})
	if err != nil {
		t.Fatalf("AddAnnotation: %v", err)
	}

	// Banner + SetTextStyle + Cursor.
	st.ShowText("Hello", "", "", 10.0)
	fg := "#00ff00"
	st.SetTextStyle(&fg, nil)
	st.SetCursor(500, 600, true, "Clicking")

	snap := st.Snapshot()
	if len(snap.Annotations) != 1 || len(snap.Cards) != 2 || snap.Banner == nil || snap.Banner.FgColor != "#00ff00" ||
		snap.Cursor == nil ||
		!snap.Cursor.Visible {
		t.Fatalf("unexpected initial snapshot: %+v", snap)
	}

	// Advance clock by 6s: annotation expires, banner remains.
	now += 6.0
	snap = st.Snapshot()
	if len(snap.Annotations) != 0 || snap.Banner == nil {
		t.Fatalf("expected annotation expired and banner still active: %+v", snap)
	}

	// Clear without includePinned preserves pinned card c1.
	removed := st.Clear(nil, false)
	if removed == 0 {
		t.Fatal("expected Clear to remove transient overlays")
	}
	snap = st.Snapshot()
	if len(snap.Cards) != 1 || snap.Cards[0].ID != "c1" || snap.Banner != nil || snap.Cursor != nil {
		t.Fatalf("expected only pinned card c1 to survive Clear(false): %+v", snap)
	}

	// Clear with includePinned removes c1 too.
	st.Clear(nil, true)
	snap = st.Snapshot()
	if len(snap.Cards) != 0 {
		t.Fatalf("expected all cards cleared with includePinned=true: %+v", snap)
	}
}

func TestOverlayCardTTLExpiryAndPinnedImmunity(t *testing.T) {
	now := 2000.0
	st := NewStore(WithClock(func() float64 { return now }))

	if _, err := st.ShowCard(protocol.OverlayCard{
		ID:    "temp-card",
		Title: "Ephemeral",
		TTLS:  5.0,
	}); err != nil {
		t.Fatalf("ShowCard temp-card: %v", err)
	}
	if _, err := st.ShowCard(protocol.OverlayCard{
		ID:     "pinned-card",
		Title:  "Pinned",
		Pinned: true,
		TTLS:   5.0,
	}); err != nil {
		t.Fatalf("ShowCard pinned-card: %v", err)
	}
	if _, err := st.ShowCard(protocol.OverlayCard{
		ID:    "stay-card",
		Title: "Stay",
		TTLS:  0,
	}); err != nil {
		t.Fatalf("ShowCard stay-card: %v", err)
	}

	// At +4s all 3 cards remain; updating temp-card refreshes its UpdatedAt clock.
	now += 4.0
	snap := st.Snapshot()
	if len(snap.Cards) != 3 {
		t.Fatalf("expected 3 cards at +4s, got %d", len(snap.Cards))
	}
	newTitle := "Refreshed"
	if updated, err := st.UpdateCard("temp-card", protocol.CardPatch{Title: &newTitle}); err != nil || updated == nil {
		t.Fatalf("UpdateCard temp-card: %v %v", updated, err)
	}

	// At +7s (3s after refresh): temp-card still alive.
	now += 3.0
	snap = st.Snapshot()
	if len(snap.Cards) != 3 {
		t.Fatalf("expected temp-card to survive 3s after UpdateCard refresh, got %d", len(snap.Cards))
	}

	// At +9.5s (5.5s after refresh): temp-card expired; pinned-card and stay-card remain.
	now += 2.5
	snap = st.Snapshot()
	if len(snap.Cards) != 2 {
		t.Fatalf("expected 2 cards after temp-card expiry, got %+v", snap.Cards)
	}
	for _, c := range snap.Cards {
		if c.ID == "temp-card" {
			t.Fatalf("expected temp-card to be pruned, got %+v", snap.Cards)
		}
	}
}

func TestOverlayStoreConcurrency(t *testing.T) {
	st := NewStore()
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				_, _ = st.ShowCard(protocol.OverlayCard{ID: "c1", Title: "T", W: 300, H: 200})
				st.SetCursor(j*10, j*10, true, "")
				_ = st.Snapshot()
			}
		}()
	}
	wg.Wait()
}

func TestSanitizeSVGCamelCaseAllowlistNamespacesAndUseCap(t *testing.T) {
	// 1. Canonical SVG camelCase tags & attributes preserved; inline style & unsafe attrs stripped.
	in := `<svg viewBox="0 0 200 100" preserveAspectRatio="xMidYMid meet">
		<defs>
			<linearGradient id="g1" gradientUnits="userSpaceOnUse"><stop offset="0%" stop-color="#fff"/></linearGradient>
			<radialGradient id="g2"><stop offset="100%" stop-color="#000"/></radialGradient>
			<clipPath id="cp"><rect width="50" height="50"/></clipPath>
		</defs>
		<rect x="0" y="0" width="100" height="50" fill="url(#g1)" clip-path="url(#cp)" style="background:url(https://evil.example/x)" data-unknown="stripme"/>
		<image href="data:image/svg+xml;base64,PHN2Zz4=" width="10" height="10"/>
		<image href="file:///etc/passwd" width="10" height="10"/>
		<image href="blob:https://evil.example/123" width="10" height="10"/>
	</svg>`

	clean, err := SanitizeSVG(in)
	if err != nil {
		t.Fatalf("SanitizeSVG: %v", err)
	}
	for _, want := range []string{
		`viewBox="0 0 200 100"`,
		`preserveAspectRatio="xMidYMid meet"`,
		`<linearGradient`,
		`gradientUnits="userSpaceOnUse"`,
		`<radialGradient`,
		`<clipPath`,
		`fill="url(#g1)"`,
	} {
		if !strings.Contains(clean, want) {
			t.Fatalf("sanitized SVG missing canonical %q:\n%s", want, clean)
		}
	}
	for _, forbid := range []string{
		"style=", "data-unknown=", "data:image/svg", "file:", "blob:", "evil.example",
	} {
		if strings.Contains(strings.ToLower(clean), forbid) {
			t.Fatalf("sanitized SVG still contains %q:\n%s", forbid, clean)
		}
	}

	// 2. Non-SVG namespace rejected with ErrUnsafeSVG.
	for _, badNS := range []string{
		`<svg xmlns="http://www.w3.org/1999/xhtml"><rect/></svg>`,
		`<svg xmlns="http://www.w3.org/2000/svg"><html:script xmlns:html="http://www.w3.org/1999/xhtml">alert(1)</html:script></svg>`,
	} {
		if _, err := SanitizeSVG(badNS); !errors.Is(err, ErrUnsafeSVG) {
			t.Fatalf("expected ErrUnsafeSVG for non-SVG namespace %q, got %v", badNS, err)
		}
	}

	// 3. > 64 <use> elements rejected with ErrUnsafeSVG.
	var sb strings.Builder
	sb.WriteString(`<svg><defs><rect id="r" width="1" height="1"/></defs>`)
	for i := 0; i < MaxSVGUseElements+1; i++ {
		sb.WriteString(`<use href="#r"/>`)
	}
	sb.WriteString(`</svg>`)
	if _, err := SanitizeSVG(sb.String()); !errors.Is(err, ErrUnsafeSVG) {
		t.Fatalf("expected ErrUnsafeSVG when exceeding %d <use> elements, got %v", MaxSVGUseElements, err)
	}
}

func TestShowNumberedBadgesCollisionCapAndTTL(t *testing.T) {
	now := 100.0
	st := NewStore(WithClock(func() float64 { return now }))

	items := []NumberBadge{
		{Ref: 1, X: 100, Y: 100, W: 40, H: 20, Label: "Save"},
		{Ref: 2, X: 105, Y: 102, W: 40, H: 20, Label: "Overlapping"}, // collides with #1
		{Ref: 3, X: 300, Y: 200, W: 60, H: 30, Label: "Submit"},
	}
	badges := st.ShowNumberedBadges(items, 20)
	if len(badges) != 2 {
		t.Fatalf("expected 2 non-overlapping badges, got %d (%+v)", len(badges), badges)
	}
	if badges[0].Label != "#1" || badges[1].Label != "#3" || badges[0].TTLS != 20 {
		t.Fatalf("unexpected badges: %+v", badges)
	}

	// Re-calling ShowNumberedBadges replaces prior som-badge-* entries cleanly.
	badges2 := st.ShowNumberedBadges([]NumberBadge{{Ref: 7, X: 500, Y: 500}}, 0)
	if len(badges2) != 1 || badges2[0].Label != "#7" || badges2[0].TTLS != defaultBadgeTTLS {
		t.Fatalf("expected replacement badge #7 with default 20s TTL, got %+v", badges2)
	}
	snap := st.Snapshot()
	if len(snap.Annotations) != 1 || snap.Annotations[0].ID != "som-badge-7" {
		t.Fatalf("expected only som-badge-7 in snapshot, got %+v", snap.Annotations)
	}

	// Expires cleanly after 20s.
	now = 121.0
	if pruned := st.PruneExpired(); pruned != 1 {
		t.Fatalf("expected 1 expired badge pruned, got %d", pruned)
	}
}

func TestHardeningSVGUseBillionLaughsCyclesDepthAndExpansion(t *testing.T) {
	t.Parallel()

	// 1. Direct self-cycle.
	if _, err := SanitizeSVG(`<svg><g id="a"><use href="#a"/></g></svg>`); !errors.Is(err, ErrUnsafeSVG) {
		t.Fatalf("expected ErrUnsafeSVG for self-cycle, got %v", err)
	}

	// 2. Mutual cycle a -> b -> a.
	if _, err := SanitizeSVG(
		`<svg><defs><g id="a"><use href="#b"/></g><g id="b"><use href="#a"/></g></defs><use href="#a"/></svg>`,
	); !errors.Is(
		err,
		ErrUnsafeSVG,
	) {
		t.Fatalf("expected ErrUnsafeSVG for mutual cycle, got %v", err)
	}

	// 3. Nesting depth > 4 rejected.
	deep := `<svg><defs>` +
		`<rect id="g0" width="1" height="1"/>` +
		`<g id="g1"><use href="#g0"/></g>` +
		`<g id="g2"><use href="#g1"/></g>` +
		`<g id="g3"><use href="#g2"/></g>` +
		`<g id="g4"><use href="#g3"/></g>` +
		`</defs><use href="#g4"/></svg>`
	if _, err := SanitizeSVG(deep); !errors.Is(err, ErrUnsafeSVG) {
		t.Fatalf("expected ErrUnsafeSVG for depth 5 <use> chain, got %v", err)
	}

	// 4. Billion-laughs transitive expansion > 256 nodes rejected even within depth <= 4 and <= 64 <use>.
	bomb := `<svg><defs>` +
		`<g id="g0"><rect/><rect/><rect/><rect/></g>` +
		`<g id="g1"><use href="#g0"/><use href="#g0"/><use href="#g0"/><use href="#g0"/></g>` +
		`<g id="g2"><use href="#g1"/><use href="#g1"/><use href="#g1"/><use href="#g1"/></g>` +
		`<g id="g3"><use href="#g2"/><use href="#g2"/><use href="#g2"/><use href="#g2"/></g>` +
		`</defs><use href="#g3"/></svg>`
	if _, err := SanitizeSVG(bomb); !errors.Is(err, ErrUnsafeSVG) {
		t.Fatalf("expected ErrUnsafeSVG for billion-laughs <use> expansion, got %v", err)
	}

	// 5. Benign shallow <use> graph passes.
	okSVG := `<svg viewBox="0 0 100 100"><defs><g id="dot"><circle cx="5" cy="5" r="4"/></g></defs><use href="#dot" x="10"/><use href="#dot" x="30"/></svg>`
	if _, err := SanitizeSVG(okSVG); err != nil {
		t.Fatalf("expected benign <use> SVG to pass, got %v", err)
	}
}

func TestHardeningOverlayCSSColorsAndNaNInfTTL(t *testing.T) {
	t.Parallel()
	now := 50.0
	st := NewStore(
		WithClock(func() float64 { return now }),
		WithTextStyle("red; background:url(javascript:alert(1))", "bad;color:red"),
	)

	// Malicious WithTextStyle values must be ignored in favor of safe defaults.
	b := st.ShowText("hi", "white; position:fixed", "black; background:url(http://evil)", math.NaN())
	if b.FgColor != "#ffffff" || b.BgColor != "rgba(15, 23, 42, 0.88)" {
		t.Fatalf("expected sanitized banner colors, got fg=%q bg=%q", b.FgColor, b.BgColor)
	}
	if b.TTLS != 0 {
		t.Fatalf("expected NaN TTL normalized to 0, got %v", b.TTLS)
	}

	// SetTextStyle rejects malicious colors and keeps safe active style.
	badFg := "#fff; font-size:999px"
	badBg := "rgba(0,0,0,0.5); z-index:999"
	st.SetTextStyle(&badFg, &badBg)
	snap := st.Snapshot()
	if snap.Banner == nil || snap.Banner.FgColor != "#ffffff" || snap.Banner.BgColor != "rgba(15, 23, 42, 0.88)" {
		t.Fatalf("SetTextStyle accepted malicious color: %+v", snap.Banner)
	}

	// Annotation NaN/Inf TTLS & CreatedAt normalize cleanly.
	ann, err := st.AddAnnotation(protocol.Annotation{
		ID:        "a-nan",
		Kind:      protocol.AnnotationCircle,
		X:         100,
		Y:         100,
		TTLS:      math.Inf(1),
		CreatedAt: math.NaN(),
	})
	if err != nil {
		t.Fatalf("AddAnnotation: %v", err)
	}
	if ann.TTLS != 0 || ann.CreatedAt != now {
		t.Fatalf("expected normalized TTLS=0 and CreatedAt=%v, got TTLS=%v CreatedAt=%v", now, ann.TTLS, ann.CreatedAt)
	}
}
