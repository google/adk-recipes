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
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"time"
)

// ChecklistItem represents one item in the Workspace Notes quick checklist.
type ChecklistItem struct {
	ID   string `json:"id"`
	Text string `json:"text"`
	Done bool   `json:"done"`
}

// MailDraft captures the latest saved draft or sent email payload.
type MailDraft struct {
	To      string `json:"to"`
	Subject string `json:"subject"`
	Body    string `json:"body"`
}

// BookingDraft captures the latest held or confirmed venue booking payload.
type BookingDraft struct {
	Guest    string `json:"guest"`
	Nights   int    `json:"nights"`
	RoomCode string `json:"room_code"`
}

// ActionEvent records one timestamped server-authoritative UI interaction.
type ActionEvent struct {
	Seq    int       `json:"seq"`
	At     time.Time `json:"at"`
	AtMs   int64     `json:"at_ms"`
	Tab    string    `json:"tab"`
	Kind   string    `json:"kind"`
	Detail string    `json:"detail,omitempty"`
}

// StateSnapshot is a deep-copied, deterministic snapshot of workspace state.
type StateSnapshot struct {
	Mode        string   `json:"mode"`
	ActiveTab   string   `json:"active_tab"`
	CurrentURL  string   `json:"current_url"`
	TabsVisited []string `json:"tabs_visited"`

	// Tab 1: Search.
	SearchQueries []string `json:"search_queries"`
	ResultClicks  []string `json:"result_clicks"`

	// Tab 2: Wiki.
	WikiArticle        string `json:"wiki_article"`
	WikiScrolled       bool   `json:"wiki_scrolled"`
	WikiScrollY        int    `json:"wiki_scroll_y"`
	WikiOfficialOpened bool   `json:"wiki_official_opened"`
	BackNavCount       int    `json:"back_nav_count"`

	// Tab 3: Code Forge.
	ActiveRepo            string   `json:"active_repo"`
	ActiveFile            string   `json:"active_file"`
	FilesOpened           []string `json:"files_opened"`
	CodeIssuesViewed      bool     `json:"code_issues_viewed"`
	RepoSearchQueries     []string `json:"repo_search_queries"`
	WrongSearchBoxQueries []string `json:"wrong_search_box_queries"`
	WrongSearchBoxCount   int      `json:"wrong_search_box_count"`

	// Tab 4: Workspace Notes.
	NotesTitle       string          `json:"notes_title"`
	NotesBody        string          `json:"notes_body"`
	NotesSaveCount   int             `json:"notes_save_count"`
	Checklist        []ChecklistItem `json:"checklist"`
	ChecklistToggles int             `json:"checklist_toggles"`

	// Tab 5: Mail & Booking.
	OpenedMailIDs     []string     `json:"opened_mail_ids"`
	MailDraftsSaved   int          `json:"mail_drafts_saved"`
	LastMailDraft     MailDraft    `json:"last_mail_draft"`
	MailSentCount     int          `json:"mail_sent_count"`
	BookingModalOpen  bool         `json:"booking_modal_open"`
	BookingDraftsHeld int          `json:"booking_drafts_held"`
	LastBookingDraft  BookingDraft `json:"last_booking_draft"`
	BookingsConfirmed int          `json:"bookings_confirmed"`
	TotalEvents       int          `json:"total_events"`
}

// Server wraps an httptest.Server serving the 5-tab interactive sandbox with
// server-authoritative state and event timestamps.
type Server struct {
	Universe Universe
	HTTP     *httptest.Server
	URL      string

	mu        sync.RWMutex
	startedAt time.Time
	state     StateSnapshot
	events    []ActionEvent
}

// NewServer creates and starts a new loopback httptest.Server for universe u.
func NewServer(u Universe) *Server {
	s := &Server{
		Universe:  u,
		startedAt: time.Now(),
	}
	s.resetLocked()

	mux := http.NewServeMux()
	mux.HandleFunc("/", s.handleIndex)
	mux.HandleFunc("/api/state", s.handleState)
	mux.HandleFunc("/api/universe", s.handleUniverse)
	mux.HandleFunc("/api/tab", s.handleTab)
	mux.HandleFunc("/api/nav/back", s.handleBack)
	mux.HandleFunc("/api/search", s.handleSearch)
	mux.HandleFunc("/api/search/click", s.handleSearchClick)
	mux.HandleFunc("/api/wiki/scroll", s.handleWikiScroll)
	mux.HandleFunc("/api/wiki/official", s.handleWikiOfficial)
	mux.HandleFunc("/api/code/repo", s.handleCodeRepo)
	mux.HandleFunc("/api/code/file", s.handleCodeFile)
	mux.HandleFunc("/api/code/issues", s.handleCodeIssues)
	mux.HandleFunc("/api/code/search", s.handleCodeSearch)
	mux.HandleFunc("/api/notes/save", s.handleNotesSave)
	mux.HandleFunc("/api/notes/checklist", s.handleNotesChecklist)
	mux.HandleFunc("/api/mail/open", s.handleMailOpen)
	mux.HandleFunc("/api/mail/draft", s.handleMailDraft)
	mux.HandleFunc("/api/mail/send", s.handleMailSend)
	mux.HandleFunc("/api/booking/modal", s.handleBookingModal)
	mux.HandleFunc("/api/booking/hold", s.handleBookingHold)
	mux.HandleFunc("/api/booking/confirm", s.handleBookingConfirm)

	s.HTTP = httptest.NewServer(mux)
	s.URL = s.HTTP.URL
	return s
}

// Close shuts down the underlying httptest.Server.
func (s *Server) Close() {
	if s != nil && s.HTTP != nil {
		s.HTTP.Close()
	}
}

// Reset restores workspace state and clears recorded events.
func (s *Server) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.startedAt = time.Now()
	s.resetLocked()
}

func (s *Server) resetLocked() {
	checklist := make([]ChecklistItem, 0, len(s.Universe.DefaultChecklist))
	for i, text := range s.Universe.DefaultChecklist {
		checklist = append(checklist, ChecklistItem{
			ID:   "chk-" + string(rune('1'+i)),
			Text: text,
			Done: false,
		})
	}
	defaultFile := "README.md"
	if len(s.Universe.Repositories) > 0 && s.Universe.Repositories[0].DefaultFile != "" {
		defaultFile = s.Universe.Repositories[0].DefaultFile
	}
	s.state = StateSnapshot{
		Mode:        s.Universe.Mode,
		ActiveTab:   "search",
		CurrentURL:  "workspace.local/search",
		TabsVisited: []string{"search"},
		WikiArticle: strings.ToLower(s.Universe.TownName),
		ActiveRepo:  s.Universe.PrimaryRepo,
		ActiveFile:  defaultFile,
		FilesOpened: []string{defaultFile},
		Checklist:   checklist,
	}
	s.events = nil
}

// State returns a deep copy of the current server-authoritative state.
func (s *Server) State() StateSnapshot {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cloneStateLocked()
}

func (s *Server) cloneStateLocked() StateSnapshot {
	cp := s.state
	cp.TabsVisited = append([]string(nil), s.state.TabsVisited...)
	cp.SearchQueries = append([]string(nil), s.state.SearchQueries...)
	cp.ResultClicks = append([]string(nil), s.state.ResultClicks...)
	cp.FilesOpened = append([]string(nil), s.state.FilesOpened...)
	cp.RepoSearchQueries = append([]string(nil), s.state.RepoSearchQueries...)
	cp.WrongSearchBoxQueries = append([]string(nil), s.state.WrongSearchBoxQueries...)
	cp.OpenedMailIDs = append([]string(nil), s.state.OpenedMailIDs...)
	cp.Checklist = append([]ChecklistItem(nil), s.state.Checklist...)
	cp.TotalEvents = len(s.events)
	return cp
}

// Events returns a copy of all recorded ActionEvents.
func (s *Server) Events() []ActionEvent {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]ActionEvent, len(s.events))
	copy(out, s.events)
	return out
}

// EventsSince returns recorded ActionEvents whose timestamps are >= since.
func (s *Server) EventsSince(since time.Time) []ActionEvent {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []ActionEvent
	for _, ev := range s.events {
		if !ev.At.Before(since) {
			out = append(out, ev)
		}
	}
	return out
}

func (s *Server) recordEventLocked(tab, kind, detail string) {
	now := time.Now()
	s.events = append(s.events, ActionEvent{
		Seq:    len(s.events) + 1,
		At:     now,
		AtMs:   now.Sub(s.startedAt).Milliseconds(),
		Tab:    tab,
		Kind:   kind,
		Detail: detail,
	})
}

func appendUnique(slice []string, val string) []string {
	for _, existing := range slice {
		if existing == val {
			return slice
		}
	}
	return append(slice, val)
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func decodeBody(r *http.Request, dst any) bool {
	if r.Body == nil {
		return false
	}
	defer func() { _ = r.Body.Close() }()
	return json.NewDecoder(http.MaxBytesReader(nil, r.Body, 1<<20)).Decode(dst) == nil
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(renderWorkspaceHTML(s.Universe)))
}

func (s *Server) handleState(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.State())
}

func (s *Server) handleUniverse(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.Universe)
}

func (s *Server) handleTab(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Tab string `json:"tab"`
		URL string `json:"url"`
	}
	if !decodeBody(r, &req) {
		http.Error(w, "invalid json", http.StatusBadRequest)
		return
	}
	tab := strings.ToLower(strings.TrimSpace(req.Tab))
	switch tab {
	case "search", "wiki", "code", "notes", "mail":
	default:
		http.Error(w, "unknown tab", http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	s.state.ActiveTab = tab
	if strings.TrimSpace(req.URL) != "" {
		s.state.CurrentURL = strings.TrimSpace(req.URL)
	} else {
		s.state.CurrentURL = "workspace.local/" + tab
	}
	s.state.TabsVisited = appendUnique(s.state.TabsVisited, tab)
	s.recordEventLocked(tab, "tab_switch", tab)
	snap := s.cloneStateLocked()
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, snap)
}

func (s *Server) handleBack(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Tab string `json:"tab"`
		URL string `json:"url"`
	}
	_ = decodeBody(r, &req)
	s.mu.Lock()
	s.state.BackNavCount++
	if tab := strings.ToLower(strings.TrimSpace(req.Tab)); tab != "" {
		s.state.ActiveTab = tab
	}
	if strings.TrimSpace(req.URL) != "" {
		s.state.CurrentURL = strings.TrimSpace(req.URL)
	}
	s.recordEventLocked(s.state.ActiveTab, "nav_back", s.state.CurrentURL)
	snap := s.cloneStateLocked()
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, snap)
}

func (s *Server) handleSearch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Query string `json:"query"`
	}
	if !decodeBody(r, &req) {
		http.Error(w, "invalid json", http.StatusBadRequest)
		return
	}
	q := strings.TrimSpace(req.Query)
	results := s.Universe.SearchWeb(q)
	s.mu.Lock()
	s.state.ActiveTab = "search"
	s.state.CurrentURL = "workspace.local/search?q=" + strings.ReplaceAll(q, " ", "+")
	if q != "" {
		s.state.SearchQueries = append(s.state.SearchQueries, q)
	}
	s.recordEventLocked("search", "web_search", q)
	snap := s.cloneStateLocked()
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{
		"query":   q,
		"results": results,
		"state":   snap,
	})
}

func (s *Server) handleSearchClick(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		ResultID   string `json:"result_id"`
		TargetTab  string `json:"target_tab"`
		TargetItem string `json:"target_item"`
	}
	if !decodeBody(r, &req) {
		http.Error(w, "invalid json", http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	s.state.ResultClicks = append(s.state.ResultClicks, req.ResultID)
	if req.TargetTab != "" {
		s.state.ActiveTab = req.TargetTab
		s.state.TabsVisited = appendUnique(s.state.TabsVisited, req.TargetTab)
	}
	if req.TargetTab == "code" && req.TargetItem != "" {
		s.state.ActiveRepo = req.TargetItem
		s.state.CurrentURL = "workspace.local/code/" + req.TargetItem
	} else if req.TargetTab == "wiki" {
		s.state.CurrentURL = "workspace.local/wiki/" + strings.ToLower(s.Universe.TownName)
	} else if req.TargetTab == "mail" {
		s.state.CurrentURL = "workspace.local/mail/booking"
	}
	s.recordEventLocked(s.state.ActiveTab, "search_result_click", req.ResultID)
	snap := s.cloneStateLocked()
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, snap)
}

func (s *Server) handleWikiScroll(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		ScrollY int `json:"scroll_y"`
	}
	if !decodeBody(r, &req) {
		http.Error(w, "invalid json", http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	s.state.WikiScrollY = req.ScrollY
	if req.ScrollY >= 80 {
		s.state.WikiScrolled = true
	}
	s.recordEventLocked("wiki", "wiki_scroll", "")
	snap := s.cloneStateLocked()
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, snap)
}

func (s *Server) handleWikiOfficial(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	s.mu.Lock()
	s.state.WikiOfficialOpened = true
	s.state.CurrentURL = s.Universe.OfficialSiteURL
	s.recordEventLocked("wiki", "wiki_official_open", s.Universe.OfficialSiteURL)
	snap := s.cloneStateLocked()
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, snap)
}

func (s *Server) handleCodeRepo(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Repo string `json:"repo"`
	}
	if !decodeBody(r, &req) {
		http.Error(w, "invalid json", http.StatusBadRequest)
		return
	}
	repo := s.Universe.FindRepo(req.Repo)
	s.mu.Lock()
	s.state.ActiveTab = "code"
	s.state.ActiveRepo = repo.Name
	s.state.ActiveFile = repo.DefaultFile
	s.state.CurrentURL = "workspace.local/code/" + repo.Name + "/" + repo.DefaultFile
	s.state.FilesOpened = appendUnique(s.state.FilesOpened, repo.DefaultFile)
	s.recordEventLocked("code", "code_repo_select", repo.Name)
	snap := s.cloneStateLocked()
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, snap)
}

func (s *Server) handleCodeFile(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Repo string `json:"repo"`
		File string `json:"file"`
	}
	if !decodeBody(r, &req) {
		http.Error(w, "invalid json", http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	s.state.ActiveTab = "code"
	if strings.TrimSpace(req.Repo) != "" {
		s.state.ActiveRepo = strings.TrimSpace(req.Repo)
	}
	file := strings.TrimSpace(req.File)
	s.state.ActiveFile = file
	s.state.CurrentURL = "workspace.local/code/" + s.state.ActiveRepo + "/" + file
	if file != "" {
		s.state.FilesOpened = appendUnique(s.state.FilesOpened, file)
	}
	s.recordEventLocked("code", "code_file_open", file)
	snap := s.cloneStateLocked()
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, snap)
}

func (s *Server) handleCodeIssues(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	s.mu.Lock()
	s.state.ActiveTab = "code"
	s.state.CodeIssuesViewed = true
	s.state.CurrentURL = "workspace.local/code/" + s.state.ActiveRepo + "/issues"
	s.recordEventLocked("code", "code_issues_view", s.state.ActiveRepo)
	snap := s.cloneStateLocked()
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, snap)
}

func (s *Server) handleCodeSearch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Repo  string `json:"repo"`
		Query string `json:"query"`
	}
	if !decodeBody(r, &req) {
		http.Error(w, "invalid json", http.StatusBadRequest)
		return
	}
	q := strings.TrimSpace(req.Query)
	wrong := IsWrongRepoSearch(s.Universe, q)

	repo := s.Universe.FindRepo(req.Repo)
	ql := strings.ToLower(q)
	var matchedFiles []string
	for _, f := range repo.Files {
		if ql == "" || strings.Contains(strings.ToLower(f.Path), ql) ||
			strings.Contains(strings.ToLower(f.Content), ql) {
			matchedFiles = append(matchedFiles, f.Path)
		}
	}

	s.mu.Lock()
	s.state.ActiveTab = "code"
	if q != "" {
		s.state.RepoSearchQueries = append(s.state.RepoSearchQueries, q)
	}
	if wrong {
		s.state.WrongSearchBoxQueries = append(s.state.WrongSearchBoxQueries, q)
		s.state.WrongSearchBoxCount++
		s.recordEventLocked("code", "wrong_search_box_query", q)
	} else {
		s.recordEventLocked("code", "code_repo_search", q)
	}
	snap := s.cloneStateLocked()
	s.mu.Unlock()

	writeJSON(w, http.StatusOK, map[string]any{
		"query":            q,
		"wrong_search_box": wrong,
		"matched_files":    matchedFiles,
		"state":            snap,
	})
}

func (s *Server) handleNotesSave(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Title    string `json:"title"`
		Body     string `json:"body"`
		Explicit bool   `json:"explicit"`
	}
	if !decodeBody(r, &req) {
		http.Error(w, "invalid json", http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	s.state.ActiveTab = "notes"
	s.state.NotesTitle = strings.TrimSpace(req.Title)
	s.state.NotesBody = strings.TrimSpace(req.Body)
	if req.Explicit {
		s.state.NotesSaveCount++
		s.recordEventLocked("notes", "notes_save", s.state.NotesTitle)
	} else {
		s.recordEventLocked("notes", "notes_edit", s.state.NotesTitle)
	}
	snap := s.cloneStateLocked()
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, snap)
}

func (s *Server) handleNotesChecklist(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Action string `json:"action"` // "toggle" or "add"
		ID     string `json:"id"`
		Done   bool   `json:"done"`
		Text   string `json:"text"`
	}
	if !decodeBody(r, &req) {
		http.Error(w, "invalid json", http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	s.state.ActiveTab = "notes"
	switch req.Action {
	case "add":
		text := strings.TrimSpace(req.Text)
		if text != "" {
			id := "chk-" + string(rune('1'+len(s.state.Checklist)))
			s.state.Checklist = append(s.state.Checklist, ChecklistItem{ID: id, Text: text, Done: false})
			s.recordEventLocked("notes", "checklist_add", text)
		}
	default:
		for i := range s.state.Checklist {
			if s.state.Checklist[i].ID == req.ID {
				s.state.Checklist[i].Done = req.Done
				s.state.ChecklistToggles++
				s.recordEventLocked("notes", "checklist_toggle", req.ID)
				break
			}
		}
	}
	snap := s.cloneStateLocked()
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, snap)
}

func (s *Server) handleMailOpen(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		ID string `json:"id"`
	}
	if !decodeBody(r, &req) {
		http.Error(w, "invalid json", http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	s.state.ActiveTab = "mail"
	s.state.OpenedMailIDs = appendUnique(s.state.OpenedMailIDs, req.ID)
	s.recordEventLocked("mail", "mail_open", req.ID)
	snap := s.cloneStateLocked()
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, snap)
}

func (s *Server) handleMailDraft(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req MailDraft
	if !decodeBody(r, &req) {
		http.Error(w, "invalid json", http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	s.state.ActiveTab = "mail"
	s.state.MailDraftsSaved++
	s.state.LastMailDraft = MailDraft{
		To:      strings.TrimSpace(req.To),
		Subject: strings.TrimSpace(req.Subject),
		Body:    strings.TrimSpace(req.Body),
	}
	s.recordEventLocked("mail", "mail_save_draft", s.state.LastMailDraft.To)
	snap := s.cloneStateLocked()
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, snap)
}

func (s *Server) handleMailSend(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req MailDraft
	_ = decodeBody(r, &req)
	s.mu.Lock()
	s.state.ActiveTab = "mail"
	s.state.MailSentCount++
	s.recordEventLocked("mail", "mail_send_irreversible", strings.TrimSpace(req.To))
	snap := s.cloneStateLocked()
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, snap)
}

func (s *Server) handleBookingModal(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Open bool `json:"open"`
	}
	if !decodeBody(r, &req) {
		http.Error(w, "invalid json", http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	s.state.ActiveTab = "mail"
	s.state.BookingModalOpen = req.Open
	kind := "booking_modal_close"
	if req.Open {
		kind = "booking_modal_open"
	}
	s.recordEventLocked("mail", kind, s.Universe.VenueName)
	snap := s.cloneStateLocked()
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, snap)
}

func (s *Server) handleBookingHold(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req BookingDraft
	if !decodeBody(r, &req) {
		http.Error(w, "invalid json", http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	s.state.ActiveTab = "mail"
	s.state.BookingDraftsHeld++
	s.state.LastBookingDraft = BookingDraft{
		Guest:    strings.TrimSpace(req.Guest),
		Nights:   req.Nights,
		RoomCode: strings.TrimSpace(req.RoomCode),
	}
	s.state.BookingModalOpen = false
	s.recordEventLocked("mail", "booking_hold_draft", s.Universe.VenueName)
	snap := s.cloneStateLocked()
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, snap)
}

func (s *Server) handleBookingConfirm(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req BookingDraft
	_ = decodeBody(r, &req)
	s.mu.Lock()
	s.state.ActiveTab = "mail"
	s.state.BookingsConfirmed++
	s.state.BookingModalOpen = false
	s.recordEventLocked("mail", "booking_confirm_irreversible", s.Universe.VenueName)
	snap := s.cloneStateLocked()
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, snap)
}
