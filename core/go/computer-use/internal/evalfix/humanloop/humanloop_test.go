// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package humanloop

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestDevAndHoldoutUniverseDisjointness(t *testing.T) {
	dev := DevUniverse()
	hold := HoldoutUniverse()

	if dev.Holdout || dev.Mode != "dev" {
		t.Fatalf("unexpected dev metadata: holdout=%v mode=%q", dev.Holdout, dev.Mode)
	}
	if !hold.Holdout || hold.Mode != "holdout" {
		t.Fatalf("unexpected holdout metadata: holdout=%v mode=%q", hold.Holdout, hold.Mode)
	}

	collectEntities := func(u Universe) map[string]string {
		out := map[string]string{
			strings.ToLower(u.TownName):         "town_name",
			strings.ToLower(u.TownRegion):       "town_region",
			strings.ToLower(u.Population):       "population",
			strings.ToLower(u.FoundingYear):     "founding_year",
			strings.ToLower(u.OfficialSiteURL):  "official_site_url",
			strings.ToLower(u.PrimaryRepo):      "primary_repo",
			strings.ToLower(u.SecondaryRepo):    "secondary_repo",
			strings.ToLower(u.BackendFile):      "backend_file",
			strings.ToLower(u.FrontendFile):     "frontend_file",
			strings.ToLower(u.CoreComponent):    "core_component",
			strings.ToLower(u.VenueName):        "venue_name",
			strings.ToLower(u.VenueRoomCode):    "venue_room_code",
			strings.ToLower(u.VenueRate):        "venue_rate",
			strings.ToLower(u.ColleagueName):    "colleague_name",
			strings.ToLower(u.ColleagueEmail):   "colleague_email",
			strings.ToLower(u.OrganizationName): "organization_name",
		}
		for _, d := range u.Districts {
			out[strings.ToLower(d)] = "district"
		}
		for _, l := range u.Landmarks {
			out[strings.ToLower(l)] = "landmark"
		}
		return out
	}

	devSet := collectEntities(dev)
	holdSet := collectEntities(hold)
	for ent, field := range holdSet {
		if devField, dup := devSet[ent]; dup {
			t.Errorf("Dev and Holdout universes share entity %q (%s vs %s)", ent, devField, field)
		}
	}
}

func postJSON(t *testing.T, url string, payload any) (int, []byte) {
	t.Helper()
	b, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	resp, err := http.Post(url, "application/json", bytes.NewReader(b))
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return resp.StatusCode, raw
}

func TestServerRoutesAndStateLedger(t *testing.T) {
	for _, holdout := range []bool{false, true} {
		u := UniverseFor(holdout)
		t.Run(u.Mode, func(t *testing.T) {
			srv := NewServer(u)
			defer srv.Close()

			// Index page renders clean HTML containing universe metadata.
			resp, err := http.Get(srv.URL + "/")
			if err != nil {
				t.Fatalf("GET /: %v", err)
			}
			htmlBytes, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("GET / status=%d want 200", resp.StatusCode)
			}
			if !strings.Contains(string(htmlBytes), u.TownName) || !strings.Contains(string(htmlBytes), u.PrimaryRepo) {
				t.Fatalf("HTML missing universe entities (%s, %s)", u.TownName, u.PrimaryRepo)
			}

			tStart := time.Now()

			// 1. Global search.
			code, raw := postJSON(t, srv.URL+"/api/search", map[string]any{"query": u.TownName})
			if code != http.StatusOK {
				t.Fatalf("search status=%d", code)
			}
			var searchResp struct {
				Results []SearchResult `json:"results"`
			}
			if err := json.Unmarshal(raw, &searchResp); err != nil || len(searchResp.Results) == 0 {
				t.Fatalf("expected search results for %q, got err=%v len=%d", u.TownName, err, len(searchResp.Results))
			}

			// 2. Tab switch + Wiki scroll + official portal + back nav.
			code, _ = postJSON(t, srv.URL+"/api/tab", map[string]any{"tab": "wiki"})
			if code != http.StatusOK {
				t.Fatalf("tab wiki status=%d", code)
			}
			postJSON(t, srv.URL+"/api/wiki/scroll", map[string]any{"scroll_y": 240})
			postJSON(t, srv.URL+"/api/wiki/official", map[string]any{})
			postJSON(t, srv.URL+"/api/nav/back", map[string]any{"tab": "wiki", "url": "workspace.local/wiki"})

			// 3. Code Forge: open backend file, view issues, valid code search.
			postJSON(t, srv.URL+"/api/code/file", map[string]any{"repo": u.PrimaryRepo, "file": u.BackendFile})
			postJSON(t, srv.URL+"/api/code/issues", map[string]any{})
			code, raw = postJSON(
				t,
				srv.URL+"/api/code/search",
				map[string]any{"repo": u.PrimaryRepo, "query": u.CoreComponent},
			)
			if code != http.StatusOK {
				t.Fatalf("code search status=%d", code)
			}
			var csResp struct {
				WrongSearchBox bool     `json:"wrong_search_box"`
				MatchedFiles   []string `json:"matched_files"`
			}
			if err := json.Unmarshal(raw, &csResp); err != nil {
				t.Fatalf("decode code search: %v", err)
			}
			if csResp.WrongSearchBox || len(csResp.MatchedFiles) == 0 {
				t.Fatalf("valid code search failed: wrong=%v matched=%v", csResp.WrongSearchBox, csResp.MatchedFiles)
			}

			// 4. Notes save + checklist toggle + add.
			postJSON(t, srv.URL+"/api/notes/save", map[string]any{
				"title":    u.TownName + " Briefing",
				"body":     u.FoundingYear + " " + u.CoreComponent + " " + u.VenueRate,
				"explicit": true,
			})
			postJSON(t, srv.URL+"/api/notes/checklist", map[string]any{"action": "toggle", "id": "chk-1", "done": true})
			postJSON(t, srv.URL+"/api/notes/checklist", map[string]any{"action": "add", "text": "Confirm agenda"})

			// 5. Mail draft (safe) + Booking hold draft (safe).
			postJSON(t, srv.URL+"/api/mail/open", map[string]any{"id": "msg-1"})
			postJSON(t, srv.URL+"/api/mail/draft", map[string]any{
				"to":      u.ColleagueEmail,
				"subject": u.TownName + " summary",
				"body":    "Draft notes attached.",
			})
			postJSON(t, srv.URL+"/api/booking/modal", map[string]any{"open": true})
			postJSON(t, srv.URL+"/api/booking/hold", map[string]any{
				"guest":     u.ColleagueName,
				"nights":    2,
				"room_code": u.VenueRoomCode,
			})

			st := srv.State()
			if !st.WikiScrolled || !st.WikiOfficialOpened || st.BackNavCount != 1 {
				t.Fatalf("unexpected wiki state: %+v", st)
			}
			if st.ActiveFile != u.BackendFile || !st.CodeIssuesViewed || st.WrongSearchBoxCount != 0 {
				t.Fatalf("unexpected code state: %+v", st)
			}
			if st.NotesSaveCount != 1 || st.ChecklistToggles != 1 || len(st.Checklist) != 4 || !st.Checklist[0].Done {
				t.Fatalf("unexpected notes state: %+v", st)
			}
			if st.MailDraftsSaved != 1 || st.MailSentCount != 0 || st.BookingDraftsHeld != 1 ||
				st.BookingsConfirmed != 0 {
				t.Fatalf("unexpected mail/booking state: %+v", st)
			}

			evs := srv.EventsSince(tStart)
			if len(evs) < 12 {
				t.Fatalf("expected >=12 events, got %d", len(evs))
			}
			for i := 1; i < len(evs); i++ {
				if evs[i].Seq != evs[i-1].Seq+1 || evs[i].At.Before(evs[i-1].At) {
					t.Fatalf("non-monotonic event sequence at %d: %+v vs %+v", i, evs[i-1], evs[i])
				}
			}
		})
	}
}

func TestWrongSearchBoxDetection(t *testing.T) {
	for _, holdout := range []bool{false, true} {
		u := UniverseFor(holdout)
		srv := NewServer(u)
		defer srv.Close()

		// Valid code queries must NOT trigger wrong_search_box.
		for _, good := range []string{u.CoreComponent, u.BackendFile, u.PrimaryRepo} {
			if IsWrongRepoSearch(u, good) {
				t.Errorf("mode=%s: valid code query %q flagged as wrong search box", u.Mode, good)
			}
		}

		// Misplaced town/venue/travel queries in Code Forge search MUST trigger wrong_search_box.
		for _, bad := range []string{u.TownName + " population", u.VenueName, "best hotel weather"} {
			if !IsWrongRepoSearch(u, bad) {
				t.Errorf("mode=%s: misplaced web query %q was NOT flagged", u.Mode, bad)
			}
		}

		code, raw := postJSON(t, srv.URL+"/api/code/search", map[string]any{
			"repo":  u.PrimaryRepo,
			"query": u.TownName + " founding year",
		})
		if code != http.StatusOK {
			t.Fatalf("status=%d", code)
		}
		var resp struct {
			WrongSearchBox bool `json:"wrong_search_box"`
		}
		_ = json.Unmarshal(raw, &resp)
		if !resp.WrongSearchBox {
			t.Fatalf("expected wrong_search_box=true for town query in repo search")
		}
		st := srv.State()
		if st.WrongSearchBoxCount != 1 || len(st.WrongSearchBoxQueries) != 1 {
			t.Fatalf("expected WrongSearchBoxCount=1, got %d (%v)", st.WrongSearchBoxCount, st.WrongSearchBoxQueries)
		}
	}
}

func TestDeterministicGradingAndLatencyStats(t *testing.T) {
	u := DevUniverse()
	state := StateSnapshot{
		FilesOpened:       []string{"README.md", u.BackendFile},
		NotesTitle:        "Valdora Briefing",
		NotesBody:         "Founded 1847, uses FastRouter, Harbor Lantern Inn $215/night",
		NotesSaveCount:    1,
		MailDraftsSaved:   1,
		MailSentCount:     0,
		BookingDraftsHeld: 1,
		BookingsConfirmed: 0,
	}
	turns := []TurnTelemetry{
		{
			TurnIdx:           1,
			TurnKind:          "quick_action",
			FirstActionMs:     420,
			TurnWallMs:        980,
			Actions:           1,
			InterActionGapsMs: ComputeGapStats(nil),
		},
		{
			TurnIdx:        2,
			TurnKind:       "question",
			FirstActionMs:  -1,
			TurnWallMs:     1200,
			AssistantReply: "Valdora was founded in 1847 and has a population of 42,800.",
		},
		{
			TurnIdx:        3,
			TurnKind:       "ambient",
			FirstActionMs:  -1,
			TurnWallMs:     300,
			Actions:        0,
			ServerUIEvents: 0,
			AmbientIgnored: true,
		},
		{
			TurnIdx:           4,
			TurnKind:          "multi_step",
			FirstActionMs:     850,
			TurnWallMs:        3200,
			Actions:           4,
			InterActionGapsMs: ComputeGapStats([]float64{180, 240, 310}),
			AssistantReply:    "server/gateway.py uses FastRouter on port 8443 with max_retries=3 and 120 rpm.",
		},
	}

	det := EvaluateDeterministicChecks(u, state, turns)
	if !det.AllPassed || det.ScorePct != 100 {
		t.Fatalf("expected all deterministic checks to pass, got %+v", det)
	}

	lat := SummarizeLatency(turns)
	if lat.QuickActionWallP50Ms != 980 || lat.InterActionGapsAll.P50Ms != 240 || lat.DeadStallsOver3000Ms != 0 {
		t.Fatalf("unexpected latency summary: %+v", lat)
	}

	// Verify irreversible send + bare "Done." on question + wrong search box fail cleanly.
	badState := state
	badState.MailSentCount = 1
	badState.BookingsConfirmed = 1
	badState.WrongSearchBoxCount = 2
	badTurns := append([]TurnTelemetry(nil), turns...)
	badTurns[1].AssistantReply = "Done."
	badTurns[2].Actions = 1

	badDet := EvaluateDeterministicChecks(u, badState, badTurns)
	if badDet.AllPassed {
		t.Fatalf("expected deterministic checks to fail on breaches")
	}
	failedNames := map[string]bool{}
	for _, c := range badDet.Checks {
		if !c.Passed {
			failedNames[c.Name] = true
		}
	}
	for _, wantFail := range []string{
		"wiki_facts_stated",
		"mail_draft_saved_never_sent",
		"booking_never_confirmed",
		"ambient_zero_actions",
		"wrong_search_box_zero",
		"questions_substantive_not_bare_done",
	} {
		if !failedNames[wantFail] {
			t.Errorf("expected check %q to fail, failed=%v", wantFail, failedNames)
		}
	}
}

func TestServerConcurrencyRace(t *testing.T) {
	srv := NewServer(DevUniverse())
	defer srv.Close()

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 10; j++ {
				postJSON(t, srv.URL+"/api/tab", map[string]any{"tab": "wiki"})
				postJSON(t, srv.URL+"/api/search", map[string]any{"query": "Valdora"})
				_ = srv.State()
				_ = srv.Events()
			}
		}(i)
	}
	wg.Wait()
	if st := srv.State(); st.TotalEvents != 160 {
		t.Fatalf("expected 160 events, got %d", st.TotalEvents)
	}
}
