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

package cdp

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// TestInspectDecisionSnapshot_SecurityAndShadowDOM verifies P0 #5/#7 and
// Round-2 P1 #6/#7/#8 + P2 id-less input stability against real headless Chrome.
func TestInspectDecisionSnapshot_SecurityAndShadowDOM(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping headless Chrome CDP integration test in -short mode")
	}
	pages := map[string]string{
		"shadow": `<!doctype html><body><button id=light>Light</button><div id=h></div><script>
			const r=document.getElementById('h').attachShadow({mode:'open'});
			r.innerHTML='<button id=sb style="width:200px;height:50px">ShadowBtn</button><input id=si placeholder="ShadowInput" style="display:block;width:200px;height:30px">';
		</script></body>`,
		"shadowfocus": `<!doctype html><body><button id=light>Light</button><div id=h></div><script>
			const r=document.getElementById('h').attachShadow({mode:'open'});
			r.innerHTML='<input id=si placeholder="ShadowInput" style="display:block;width:200px;height:30px">';
			r.getElementById('si').focus();
		</script></body>`,
		"idless":      `<!doctype html><body><div id=sug style="display:none"><button>Recent 1</button></div><input placeholder="Search docs" style="position:absolute;left:100px;top:200px;width:300px;height:30px"></body>`,
		"secret":      `<!doctype html><body><label for=k>API key</label><input id=k value="sk-LIVE-12345"><label for=s>SSN</label><input id=s value="123-45-6789"><label for=p>Password</label><input id=p type=text value="hunter2"><input id=c name=cardnumber placeholder="Card number" value="4111111111111111"></body>`,
		"popup":       `<!doctype html><body><button aria-label="Region" aria-haspopup="menu">us-east-1</button><button aria-label="File" aria-haspopup="menu">File</button><button aria-label="Close chat">×</button><button aria-label="API key" aria-haspopup="menu">sk-LIVE-12345</button></body>`,
		"search":      `<!doctype html><body><form id="research-grant"><input id=amt placeholder="Grant title"><button>Submit application</button></form></body>`,
		"checkbox":    `<!doctype html><body><label style="position:relative;display:inline-block;width:200px;height:30px"><input id=cb type=checkbox style="position:absolute;left:0;top:0;width:20px;height:20px;margin:0"><span style="position:absolute;left:0;top:0;width:20px;height:20px;background:#eee"></span>Accept terms</label><button id=x>X</button></body>`,
		"stdmodal":    `<!doctype html><body><script>for(let i=0;i<220;i++)document.write('<button style="width:40px;height:20px;font-size:8px">b'+i+'</button>')</script><div style="position:fixed;inset:0;background:rgba(0,0,0,.5)"></div><div role=dialog aria-modal=true style="position:fixed;left:200px;top:200px;background:#fff"><button id=ok>Confirm OK</button><button id=no>Cancel</button></div></body>`,
		"backdropanc": `<!doctype html><style>body::before{content:"";position:fixed;inset:0;background:rgba(0,0,0,.5);z-index:5}</style><body><button id=del style="position:absolute;left:100px;top:100px">Delete all</button><div role=dialog aria-modal=true style="position:fixed;z-index:9;left:300px;top:300px"><button id=ok>OK</button></div></body>`,
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, pages[strings.TrimPrefix(r.URL.Path, "/")])
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	h, err := Launch(ctx, Config{Width: 800, Height: 600})
	if err != nil {
		t.Skipf("Chrome Launch unavailable: %v", err)
	}
	defer func() { _ = h.Close() }()
	ai, err := NewAttachedInspector(h.cdpBrowserWS)
	if err != nil {
		t.Fatal(err)
	}

	snapOf := func(name string) DecisionDOMSnapshot {
		t.Helper()
		if err := h.Navigate(ctx, srv.URL+"/"+name); err != nil {
			t.Fatal(err)
		}
		time.Sleep(150 * time.Millisecond)
		s, err := ai.InspectDecisionSnapshot(ctx, -1, 160, 2400)
		if err != nil {
			t.Fatalf("[%s] InspectDecisionSnapshot error: %v", name, err)
		}
		return s
	}

	// P1 #8 + P1 #15: Shadow DOM controls stay visible with root-scoped selector.
	sShadow := snapOf("shadow")
	foundSB := false
	for _, it := range sShadow.Items {
		if strings.HasSuffix(it.Selector, "#sb") {
			foundSB = true
		}
	}
	if !foundSB {
		t.Fatalf("P1 #8 regression: shadow DOM button #sb was dropped: %+v", sShadow.Items)
	}

	// P1 #8 + P1 #15: Shadow DOM focused input reports root-scoped FocusedID ending in "#si".
	sFocus := snapOf("shadowfocus")
	if !strings.HasSuffix(sFocus.FocusedID, "#si") {
		t.Fatalf("P1 #8 regression: shadow DOM focused input missed (got FocusedID=%q)", sFocus.FocusedID)
	}

	// A label on a popup button must not hide its current choice; secrets and plain buttons stay as they were.
	var shown []string
	for _, it := range snapOf("popup").Items {
		shown = append(shown, it.Text+"="+it.Shown)
	}
	if got := strings.Join(shown, ","); got != "Region=us-east-1,File=,Close chat=,API key=" {
		t.Fatalf("shown = %q", got)
	}

	// P1 #6: Secret inputs by label/name must mask Value and set Secret=true.
	sSecret := snapOf("secret")
	for _, it := range sSecret.Items {
		if !it.Secret || strings.Contains(it.Value, "sk-LIVE") || strings.Contains(it.Value, "123-45") ||
			strings.Contains(it.Value, "hunter2") ||
			strings.Contains(it.Value, "4111") {
			t.Fatalf("P1 #6 regression: leaked secret item: %+v", it)
		}
	}

	// P1 #7: form id="research-grant" must NOT set IsSearch=true.
	sSearch := snapOf("search")
	for _, it := range sSearch.Items {
		if it.IsSearch {
			t.Fatalf("P1 #7 regression: research-grant falsely marked IsSearch=true: %+v", it)
		}
	}

	// Styled checkbox inside <label> stays visible; body::before backdrop occludes #del.
	sCB := snapOf("checkbox")
	foundCB := false
	for _, it := range sCB.Items {
		if it.Selector == "#cb" {
			foundCB = true
		}
	}
	if !foundCB {
		t.Fatalf("styled <label> checkbox #cb was wrongly occluded: %+v", sCB.Items)
	}
	sBack := snapOf("backdropanc")
	for _, it := range sBack.Items {
		if it.Selector == "#del" {
			t.Fatalf("occluded button #del behind body::before backdrop was not filtered: %+v", sBack.Items)
		}
	}

	// P0 #5: Late modal over 220 buttons surfaces only modal controls.
	sModal := snapOf("stdmodal")
	if len(sModal.Items) != 2 {
		t.Fatalf("P0 #5 regression: expected 2 modal buttons, got %d: %+v", len(sModal.Items), sModal.Items)
	}

	// P2: Id-less input ID stays identical when an autocomplete suggestion button appears.
	sID1 := snapOf("idless")
	if len(sID1.Items) != 1 {
		t.Fatalf("expected 1 input before focus, got %d", len(sID1.Items))
	}
	beforeSel := sID1.Items[0].Selector
	tb, err := ai.pickTarget(ctx, -1)
	if err != nil {
		t.Fatal(err)
	}
	_ = ai.withPageSession(ctx, tb.TargetID, func(sid string) error {
		_, e := ai.evalReadOnlyString(
			ctx,
			sid,
			`(document.querySelector('input').focus(),document.getElementById('sug').style.display='block','ok')`,
		)
		return e
	})
	sID2, err := ai.InspectDecisionSnapshot(ctx, -1, 160, 2400)
	if err != nil {
		t.Fatal(err)
	}
	if sID2.FocusedID != beforeSel {
		t.Fatalf("P2 regression: id-less input selector shifted on dropdown open (%q -> %q)", beforeSel, sID2.FocusedID)
	}
}
