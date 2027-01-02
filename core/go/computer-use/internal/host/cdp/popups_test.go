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
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestOpenPopupsAgainstChrome(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping headless Chrome CDP integration test in -short mode")
	}
	const page = `<!doctype html><body style="margin:0">
<button style="position:absolute;left:100px;top:100px;width:100px;height:40px">Priority</button>
<button style="position:absolute;left:400px;top:100px;width:100px;height:40px">Add</button>
<div style="position:absolute;z-index:1;inset:0 0 auto 0;height:599px;pointer-events:none"><a href="#a" style="pointer-events:auto;position:absolute;left:600px;top:500px">Page panel link</a></div>
%s</body>`
	menu := func(attrs, item string) string {
		return `<div ` + attrs + ` style="position:absolute;z-index:9;left:100px;top:142px;width:160px">` +
			strings.ReplaceAll(`<X style="display:block;height:30px">Low</X><X style="display:block;height:30px">High</X>`, "X", item) + `</div>`
	}
	for name, tc := range map[string]struct {
		body string
		want string // kind:option,option;...
	}{
		"nothing_open":        {"", ""},
		"aria_menu":           {strings.ReplaceAll(menu(`role="menu"`, "button"), "<button", `<button role="menuitem"`), "menu:Low,High"},
		"listbox_of_items":    {strings.ReplaceAll(menu(`role="listbox" tabindex="0"`, "li"), "<li", `<li role="option"`), "listbox:Low,High"},
		"menu_without_roles":  {menu("", "button"), "popup:Low,High"},
		"hidden_menu":         {strings.Replace(menu(`role="menu"`, "button"), "style=\"", "style=\"display:none;", 1), ""},
		"dialog_and_backdrop": {`<div style="position:fixed;inset:0;z-index:5"></div><div role="dialog" aria-modal="true" style="position:fixed;z-index:9;left:200px;top:200px"><button>Cancel</button><button>Delete</button></div>`, "dialog:Cancel,Delete"},
		"native_dialog":       {`<dialog><button>OK</button></dialog><script>document.querySelector('dialog').showModal()</script>`, "dialog:OK"},
		"popover":             {`<div popover id="p"><button>Share</button></div><script>document.getElementById('p').showPopover()</script>`, "popup:Share"},
		"closed_popover":      {`<div popover><button>Share</button></div>`, ""},
		"toast":               {`<div role="status" style="position:fixed;z-index:99;right:10px;bottom:10px"><button>Undo</button></div>`, ""},
		"cell_editor":         {`<div style="position:absolute;z-index:9;left:100px;top:100px"><textarea style="width:190px;height:30px">old</textarea></div>`, "popup:text field"},
		"added_row_in_page":   {`<div style="margin-top:300px"><button>New row</button></div>`, ""},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/html")
				_, _ = io.WriteString(w, fmt.Sprintf(page, tc.body))
			}))
			defer srv.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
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
			defer func() { _ = ai.Close() }()
			if err := h.Navigate(ctx, srv.URL); err != nil {
				t.Fatal(err)
			}
			time.Sleep(150 * time.Millisecond)

			popups, err := ai.OpenPopups(ctx)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, p := range popups {
				var labels []string
				for _, c := range p.Controls {
					labels = append(labels, c.Label)
				}
				got = append(got, p.Kind+":"+strings.Join(labels, ","))
			}
			if s := strings.Join(got, ";"); s != tc.want {
				t.Fatalf("popups = %q, want %q", s, tc.want)
			}
			if name == "menu_without_roles" {
				if p := popups[0]; p.X != 225 || p.Y != 287 || p.W != 200 || p.H != 100 {
					t.Fatalf("popup box = %d,%d %dx%d, want 225,287 200x100", p.X, p.Y, p.W, p.H)
				}
			}
		})
	}
}
