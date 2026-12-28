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

// Package store provides a pure-Go SQLite WAL persistence layer for ADK Computer Use.
//
// It stores user settings, memory facts, paired host HMAC credentials, and
// structured audit logs. It never persists raw audio or video frame bytes, and
// ResetMemory wipes both memory and audit atomically.
package store

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	_ "github.com/glebarez/go-sqlite"

	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
)

// ErrRawMediaNotAllowed is returned when an audit detail attempts to store
// raw audio/video bytes or disallowed media keys.
var ErrRawMediaNotAllowed = errors.New("audit detail must not contain raw video or audio bytes")

const schemaSQL = `
CREATE TABLE IF NOT EXISTS settings (
	k TEXT PRIMARY KEY,
	v TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS memory (
	id TEXT PRIMARY KEY,
	fact TEXT NOT NULL,
	approved INTEGER NOT NULL DEFAULT 0,
	created_at REAL NOT NULL
);
CREATE INDEX IF NOT EXISTS memory_created ON memory (created_at DESC);
CREATE TABLE IF NOT EXISTS paired_hosts (
	host_id TEXT PRIMARY KEY,
	name TEXT NOT NULL,
	platform TEXT NOT NULL,
	secret TEXT NOT NULL,
	created_at REAL NOT NULL,
	last_seen REAL NOT NULL
);
CREATE TABLE IF NOT EXISTS audit (
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	ts REAL NOT NULL,
	kind TEXT NOT NULL,
	summary TEXT NOT NULL,
	detail_json TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS audit_ts ON audit (ts DESC);
`

var disallowedMediaKeys = map[string]struct{}{
	"audio_bytes": {},
	"audio_pcm":   {},
	"frame_bytes": {},
	"frame_jpeg":  {},
	"jpeg_bytes":  {},
	"pcm_bytes":   {},
	"raw_audio":   {},
	"raw_frame":   {},
	"raw_video":   {},
	"video_bytes": {},
}

// MemoryEntry represents one persisted user memory fact.
type MemoryEntry struct {
	ID        string  `json:"id"`
	Fact      string  `json:"fact"`
	Approved  bool    `json:"approved"`
	CreatedAt float64 `json:"created_at"`
}

// PairedHost represents an explicitly paired local host machine.
type PairedHost struct {
	HostID    string  `json:"host_id"`
	Name      string  `json:"name"`
	Platform  string  `json:"platform"`
	Secret    string  `json:"secret,omitempty"`
	CreatedAt float64 `json:"created_at"`
	LastSeen  float64 `json:"last_seen"`
}

// AuditEntry represents a structured, media-free audit log row.
type AuditEntry struct {
	Seq     int64          `json:"seq"`
	TS      float64        `json:"ts"`
	Kind    string         `json:"kind"`
	Summary string         `json:"summary"`
	Detail  map[string]any `json:"detail"`
}

// ResetResult reports row counts removed by ResetMemory.
type ResetResult struct {
	MemoryDeleted int64 `json:"memory_deleted"`
	AuditDeleted  int64 `json:"audit_deleted"`
}

const (
	// DefaultMaxAuditRows is the default startup audit retention cap.
	DefaultMaxAuditRows = 10_000

	auditQueueCap      = 1024
	auditBatchMaxSize  = 64
	auditFlushInterval = 50 * time.Millisecond
)

type auditWriteItem struct {
	ts         float64
	kind       string
	summary    string
	detailJSON string
}

// Store wraps one pure-Go SQLite database in WAL mode.
type Store struct {
	db             *sql.DB
	path           string
	settingsMu     sync.Mutex
	cachedSettings atomic.Pointer[protocol.Settings]

	auditMu      sync.RWMutex
	auditCh      chan auditWriteItem
	auditFlushCh chan chan struct{}
	auditDoneCh  chan struct{}
	auditClosed  bool
	auditWG      sync.WaitGroup
	auditDropped atomic.Uint64
}

func sqliteFSPath(path string) (string, bool) {
	if path == "" || path == ":memory:" || strings.Contains(strings.ToLower(path), "mode=memory") {
		return "", false
	}
	fsPath := strings.TrimPrefix(path, "file:")
	if idx := strings.IndexByte(fsPath, '?'); idx >= 0 {
		fsPath = fsPath[:idx]
	}
	if fsPath == "" || fsPath == ":memory:" {
		return "", false
	}
	return fsPath, true
}

func buildSQLiteDSN(path string) string {
	const pragmaParams = "_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)"
	if path == ":memory:" {
		return path
	}
	if strings.Contains(path, "?") {
		return path + "&" + pragmaParams
	}
	return path + "?" + pragmaParams
}

func enforceDBFilePerms(fsPath string) error {
	if fsPath == "" {
		return nil
	}
	if err := os.Chmod(fsPath, 0o600); err != nil {
		return err
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		if err := os.Chmod(fsPath+suffix, 0o600); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

// Open opens (or creates) the SQLite database at path in WAL mode, runs schema
// migrations, prunes audit rows beyond DefaultMaxAuditRows (10,000), and starts
// the bounded async audit writer.
func Open(path string) (*Store, error) {
	return OpenWithMaxAuditRows(path, DefaultMaxAuditRows)
}

// OpenWithMaxAuditRows opens the SQLite database with a custom startup audit row
// retention cap (<= 0 disables startup pruning).
func OpenWithMaxAuditRows(path string, maxAuditRows int) (*Store, error) {
	if path == "" {
		return nil, errors.New("store path must not be empty")
	}
	fsPath, isFS := sqliteFSPath(path)
	if isFS {
		// Pre-create with 0600 before sql.Open so the file is never briefly world-readable.
		f, err := os.OpenFile(fsPath, os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			return nil, fmt.Errorf("prepare sqlite file %q: %w", fsPath, err)
		}
		_ = f.Close()
		if err := os.Chmod(fsPath, 0o600); err != nil {
			return nil, fmt.Errorf("chmod sqlite file %q: %w", fsPath, err)
		}
	}

	db, err := sql.Open("sqlite", buildSQLiteDSN(path))
	if err != nil {
		return nil, fmt.Errorf("open sqlite %q: %w", path, err)
	}
	// Single connection serializes WAL writes cleanly without SQLITE_BUSY races.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	// Set busy_timeout BEFORE WAL so concurrent openers never fail immediately with SQLITE_BUSY.
	pragmas := []string{
		"PRAGMA busy_timeout=5000",
		"PRAGMA journal_mode=WAL",
		"PRAGMA synchronous=NORMAL",
	}
	for _, p := range pragmas {
		if _, err := db.Exec(p); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("exec %q: %w", p, err)
		}
	}
	if _, err := db.Exec(schemaSQL); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("init schema: %w", err)
	}
	st := &Store{
		db:           db,
		path:         path,
		auditCh:      make(chan auditWriteItem, auditQueueCap),
		auditFlushCh: make(chan chan struct{}),
		auditDoneCh:  make(chan struct{}),
	}
	if err := st.migrate(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate schema: %w", err)
	}
	if maxAuditRows > 0 {
		for attempt := 0; attempt < 3; attempt++ {
			_, pruneErr := st.pruneAuditDirect(maxAuditRows)
			if pruneErr == nil {
				break
			}
			low := strings.ToLower(pruneErr.Error())
			if strings.Contains(low, "locked") || strings.Contains(low, "busy") {
				if attempt < 2 {
					time.Sleep(50 * time.Millisecond)
					continue
				}
				// Non-fatal under transient cross-process lock contention at startup.
				break
			}
			_ = db.Close()
			return nil, fmt.Errorf("prune audit rows: %w", pruneErr)
		}
	}
	if isFS {
		if err := enforceDBFilePerms(fsPath); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("chmod sqlite files %q: %w", fsPath, err)
		}
	}
	st.auditWG.Add(1)
	go st.auditWriterLoop()
	return st, nil
}

func (s *Store) migrate() error {
	rows, err := s.db.Query(`PRAGMA table_info(memory)`)
	if err != nil {
		return err
	}
	hasApproved := false
	for rows.Next() {
		var (
			cid     int
			name    string
			ctype   string
			notNull int
			dflt    sql.NullString
			pk      int
		)
		if err := rows.Scan(&cid, &name, &ctype, &notNull, &dflt, &pk); err != nil {
			_ = rows.Close()
			return err
		}
		if name == "approved" {
			hasApproved = true
		}
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if !hasApproved {
		if _, err := s.db.Exec(`ALTER TABLE memory ADD COLUMN approved INTEGER NOT NULL DEFAULT 0`); err != nil {
			if !strings.Contains(strings.ToLower(err.Error()), "duplicate column name") {
				return err
			}
		}
	}
	return nil
}

// Close flushes pending async audit rows and closes the underlying SQLite connection.
func (s *Store) Close() error {
	if s == nil {
		return nil
	}
	s.auditMu.Lock()
	if !s.auditClosed && s.auditDoneCh != nil {
		s.auditClosed = true
		close(s.auditDoneCh)
	}
	s.auditMu.Unlock()
	s.auditWG.Wait()
	if s.db == nil {
		return nil
	}
	return s.db.Close()
}

// Path returns the filesystem path or DSN used to open the store.
func (s *Store) Path() string {
	return s.path
}

// --- Settings ---

// PutSetting writes a single JSON-encoded key/value pair into settings.
func (s *Store) PutSetting(key string, val any) error {
	raw, err := json.Marshal(val)
	if err != nil {
		return fmt.Errorf("marshal setting %q: %w", key, err)
	}
	s.settingsMu.Lock()
	defer s.settingsMu.Unlock()
	_, err = s.db.Exec(
		`INSERT INTO settings (k, v) VALUES (?, ?) ON CONFLICT(k) DO UPDATE SET v=excluded.v`,
		key, string(raw),
	)
	if err == nil {
		s.cachedSettings.Store(nil)
	}
	return err
}

// GetSetting loads a single JSON-encoded setting into dst. Returns found=false if missing.
func (s *Store) GetSetting(key string, dst any) (bool, error) {
	var raw string
	err := s.db.QueryRow(`SELECT v FROM settings WHERE k=?`, key).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := json.Unmarshal([]byte(raw), dst); err != nil {
		return true, fmt.Errorf("unmarshal setting %q: %w", key, err)
	}
	return true, nil
}

// GetSettings merges stored setting keys over protocol.DefaultSettings().
// ReadSettings opens an existing SQLite database strictly read-only (`mode=ro`)
// without creating files, changing file permissions, enabling WAL, migrating
// schema, pruning audit rows, or following symlinks.
func ReadSettings(path string) (protocol.Settings, error) {
	defaults := protocol.DefaultSettings()
	if strings.TrimSpace(path) == "" {
		return defaults, errors.New("store path must not be empty")
	}
	info, err := os.Lstat(path)
	if err != nil {
		return defaults, err
	}
	if !info.Mode().IsRegular() {
		return defaults, errors.New("sqlite database path must be a regular file")
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		return defaults, err
	}
	slashPath := filepath.ToSlash(absPath)
	if !strings.HasPrefix(slashPath, "/") {
		slashPath = "/" + slashPath
	}
	uri := (&url.URL{
		Scheme:   "file",
		Path:     slashPath,
		RawQuery: "mode=ro&_pragma=busy_timeout(2000)&_pragma=query_only(ON)",
	}).String()

	db, err := sql.Open("sqlite", uri)
	if err != nil {
		return defaults, err
	}
	defer func() { _ = db.Close() }()
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	return readSettingsFromDB(db)
}

func readSettingsFromDB(db *sql.DB) (protocol.Settings, error) {
	defaults := protocol.DefaultSettings()
	baseMap, err := settingsToMap(defaults)
	if err != nil {
		return defaults, err
	}
	rows, err := db.Query(`SELECT k, v FROM settings`)
	if err != nil {
		return defaults, err
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return defaults, err
		}
		if _, ok := baseMap[k]; !ok {
			continue
		}
		var decoded any
		if err := json.Unmarshal([]byte(v), &decoded); err != nil {
			return defaults, fmt.Errorf("unmarshal setting %q: %w", k, err)
		}
		if decoded == nil {
			continue
		}
		baseMap[k] = decoded
	}
	if err := rows.Err(); err != nil {
		return defaults, err
	}
	out, err := mapToSettings(baseMap)
	if err != nil {
		return defaults, err
	}
	if out.SafetyMode == "" {
		out.SafetyMode = protocol.SafetyModeStandard
	}
	if err := out.Validate(); err != nil {
		return defaults, err
	}
	return out, nil
}

// After the first load, reads are served lock-free from cachedSettings.
func (s *Store) GetSettings() (protocol.Settings, error) {
	if cached := s.cachedSettings.Load(); cached != nil {
		return *cached, nil
	}
	s.settingsMu.Lock()
	defer s.settingsMu.Unlock()
	if cached := s.cachedSettings.Load(); cached != nil {
		return *cached, nil
	}
	return s.getSettingsLocked()
}

func (s *Store) getSettingsLocked() (protocol.Settings, error) {
	out, err := readSettingsFromDB(s.db)
	if err != nil {
		return out, err
	}
	cp := out
	s.cachedSettings.Store(&cp)
	return out, nil
}

// SaveSettings validates and persists all fields of settings atomically.
func (s *Store) SaveSettings(settings protocol.Settings) (protocol.Settings, error) {
	s.settingsMu.Lock()
	defer s.settingsMu.Unlock()
	return s.saveSettingsLocked(settings)
}

func (s *Store) saveSettingsLocked(settings protocol.Settings) (protocol.Settings, error) {
	if settings.SafetyMode == "" {
		settings.SafetyMode = protocol.SafetyModeStandard
	}
	if err := settings.Validate(); err != nil {
		return settings, err
	}
	m, err := settingsToMap(settings)
	if err != nil {
		return settings, err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return settings, err
	}
	defer func() { _ = tx.Rollback() }()

	stmt, err := tx.Prepare(`INSERT INTO settings (k, v) VALUES (?, ?) ON CONFLICT(k) DO UPDATE SET v=excluded.v`)
	if err != nil {
		return settings, err
	}
	defer func() { _ = stmt.Close() }()

	for k, v := range m {
		raw, err := json.Marshal(v)
		if err != nil {
			return settings, err
		}
		if _, err := stmt.Exec(k, string(raw)); err != nil {
			return settings, err
		}
	}
	if err := tx.Commit(); err != nil {
		return settings, err
	}
	cp := settings
	s.cachedSettings.Store(&cp)
	return settings, nil
}

// UpdateSettings applies a partial JSON patch to settings, validates, and saves.
func (s *Store) UpdateSettings(patch map[string]any) (protocol.Settings, error) {
	if patch == nil {
		return protocol.Settings{}, errors.New("settings patch must not be nil")
	}
	s.settingsMu.Lock()
	defer s.settingsMu.Unlock()

	var (
		current protocol.Settings
		err     error
	)
	if cached := s.cachedSettings.Load(); cached != nil {
		current = *cached
	} else {
		current, err = s.getSettingsLocked()
		if err != nil {
			return current, err
		}
	}
	m, err := settingsToMap(current)
	if err != nil {
		return current, err
	}
	for k, v := range patch {
		if _, ok := m[k]; !ok {
			return current, fmt.Errorf("unknown setting key %q", k)
		}
		if v == nil {
			return current, fmt.Errorf("setting %q must not be null", k)
		}
		m[k] = v
	}
	updated, err := mapToSettings(m)
	if err != nil {
		return current, err
	}
	return s.saveSettingsLocked(updated)
}

func settingsToMap(s protocol.Settings) (map[string]any, error) {
	raw, err := json.Marshal(s)
	if err != nil {
		return nil, err
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	return m, nil
}

func mapToSettings(m map[string]any) (protocol.Settings, error) {
	raw, err := json.Marshal(m)
	if err != nil {
		return protocol.Settings{}, err
	}
	var s protocol.Settings
	if err := json.Unmarshal(raw, &s); err != nil {
		return protocol.Settings{}, err
	}
	return s, nil
}

// --- Memory ---

func newMemoryID() (string, error) {
	buf := make([]byte, 6)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return "mem-" + hex.EncodeToString(buf), nil
}

// AddMemory inserts a new non-empty memory fact. Model tool calls pass
// approved=false so untrusted facts never enter the Live system prompt until
// explicitly approved by the user.
func (s *Store) AddMemory(fact string, approved bool) (MemoryEntry, error) {
	cleaned := strings.TrimSpace(fact)
	if cleaned == "" {
		return MemoryEntry{}, errors.New("memory fact must not be empty")
	}
	id, err := newMemoryID()
	if err != nil {
		return MemoryEntry{}, err
	}
	approvedInt := 0
	if approved {
		approvedInt = 1
	}
	entry := MemoryEntry{
		ID:        id,
		Fact:      cleaned,
		Approved:  approved,
		CreatedAt: nowUnix(),
	}
	_, err = s.db.Exec(
		`INSERT INTO memory (id, fact, approved, created_at) VALUES (?, ?, ?, ?)`,
		entry.ID, entry.Fact, approvedInt, entry.CreatedAt,
	)
	if err != nil {
		return MemoryEntry{}, err
	}
	return entry, nil
}

// ApproveMemory marks a pending memory entry as user-approved so it may be
// included in the Live system prompt.
func (s *Store) ApproveMemory(id string) (bool, error) {
	res, err := s.db.Exec(`UPDATE memory SET approved=1 WHERE id=?`, id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// ListMemory returns up to limit memory facts (both pending and approved) ordered newest first.
func (s *Store) ListMemory(limit int) ([]MemoryEntry, error) {
	if limit <= 0 {
		return []MemoryEntry{}, nil
	}
	rows, err := s.db.Query(
		`SELECT id, fact, approved, created_at FROM memory ORDER BY created_at DESC, rowid DESC LIMIT ?`,
		limit,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	out := []MemoryEntry{}
	for rows.Next() {
		var e MemoryEntry
		var approvedInt int
		if err := rows.Scan(&e.ID, &e.Fact, &approvedInt, &e.CreatedAt); err != nil {
			return nil, err
		}
		e.Approved = approvedInt != 0
		out = append(out, e)
	}
	return out, rows.Err()
}

// ListApprovedMemories returns only user-approved (approved=1) memory facts
// ordered newest first.
func (s *Store) ListApprovedMemories() ([]MemoryEntry, error) {
	rows, err := s.db.Query(
		`SELECT id, fact, approved, created_at FROM memory WHERE approved=1 ORDER BY created_at DESC, rowid DESC`,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	out := []MemoryEntry{}
	for rows.Next() {
		var e MemoryEntry
		var approvedInt int
		if err := rows.Scan(&e.ID, &e.Fact, &approvedInt, &e.CreatedAt); err != nil {
			return nil, err
		}
		e.Approved = approvedInt != 0
		out = append(out, e)
	}
	return out, rows.Err()
}

// DeleteMemoryByID deletes a single memory fact strictly by exact id.
func (s *Store) DeleteMemoryByID(id string) (bool, error) {
	if strings.TrimSpace(id) == "" {
		return false, nil
	}
	res, err := s.db.Exec(`DELETE FROM memory WHERE id=?`, id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// DeleteMemory deletes a single memory fact strictly by exact id.
func (s *Store) DeleteMemory(id string) (bool, error) {
	return s.DeleteMemoryByID(id)
}

// --- Paired hosts ---

// SavePairedHost inserts or updates a paired host credential record.
func (s *Store) SavePairedHost(hostID, name, platform, secret string) (PairedHost, error) {
	if hostID == "" || secret == "" {
		return PairedHost{}, errors.New("host_id and secret must not be empty")
	}
	now := nowUnix()
	_, err := s.db.Exec(
		`INSERT INTO paired_hosts (host_id, name, platform, secret, created_at, last_seen)
		 VALUES (?, ?, ?, ?, ?, ?)
		 ON CONFLICT(host_id) DO UPDATE SET
			name=excluded.name,
			platform=excluded.platform,
			secret=excluded.secret,
			last_seen=excluded.last_seen`,
		hostID, name, platform, secret, now, now,
	)
	if err != nil {
		return PairedHost{}, err
	}
	host, err := s.GetPairedHost(hostID)
	if err != nil {
		return PairedHost{}, err
	}
	if host == nil {
		return PairedHost{}, errors.New("paired host missing after upsert")
	}
	return *host, nil
}

// GetPairedHost loads one paired host (including its HMAC secret) or nil if not found.
func (s *Store) GetPairedHost(hostID string) (*PairedHost, error) {
	var h PairedHost
	err := s.db.QueryRow(
		`SELECT host_id, name, platform, secret, created_at, last_seen FROM paired_hosts WHERE host_id=?`,
		hostID,
	).Scan(&h.HostID, &h.Name, &h.Platform, &h.Secret, &h.CreatedAt, &h.LastSeen)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &h, nil
}

// ListPairedHosts lists paired hosts ordered by most recently seen.
func (s *Store) ListPairedHosts(includeSecret bool) ([]PairedHost, error) {
	rows, err := s.db.Query(
		`SELECT host_id, name, platform, secret, created_at, last_seen FROM paired_hosts ORDER BY last_seen DESC`,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	out := []PairedHost{}
	for rows.Next() {
		var h PairedHost
		if err := rows.Scan(&h.HostID, &h.Name, &h.Platform, &h.Secret, &h.CreatedAt, &h.LastSeen); err != nil {
			return nil, err
		}
		if !includeSecret {
			h.Secret = ""
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// TouchPairedHost updates last_seen for a paired host. If at <= 0, uses current time.
func (s *Store) TouchPairedHost(hostID string, at float64) (bool, error) {
	if at <= 0 {
		at = nowUnix()
	}
	res, err := s.db.Exec(`UPDATE paired_hosts SET last_seen=? WHERE host_id=?`, at, hostID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// RemovePairedHost removes a paired host by host_id.
func (s *Store) RemovePairedHost(hostID string) (bool, error) {
	res, err := s.db.Exec(`DELETE FROM paired_hosts WHERE host_id=?`, hostID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// --- Audit ---

func isDisallowedMediaKey(key string) bool {
	low := strings.ToLower(strings.TrimSpace(key))
	if _, banned := disallowedMediaKeys[low]; banned {
		return true
	}
	return strings.HasSuffix(low, "_b64") || strings.HasSuffix(low, "_base64")
}

func isMediaDataURI(s string) bool {
	low := strings.ToLower(strings.TrimSpace(s))
	return strings.HasPrefix(low, "data:image/") ||
		strings.HasPrefix(low, "data:audio/") ||
		strings.HasPrefix(low, "data:video/")
}

func assertNoRawMedia(v any) error {
	if v == nil {
		return nil
	}
	switch x := v.(type) {
	case []byte:
		return ErrRawMediaNotAllowed
	case string:
		if isMediaDataURI(x) {
			return fmt.Errorf("%w: inline media data URI", ErrRawMediaNotAllowed)
		}
		return nil
	case map[string]any:
		for k, val := range x {
			if isDisallowedMediaKey(k) {
				return fmt.Errorf("%w: key %q", ErrRawMediaNotAllowed, k)
			}
			if err := assertNoRawMedia(val); err != nil {
				return err
			}
		}
		return nil
	case []any:
		for _, item := range x {
			if err := assertNoRawMedia(item); err != nil {
				return err
			}
		}
		return nil
	}

	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Pointer, reflect.Interface:
		if rv.IsNil() {
			return nil
		}
		return assertNoRawMedia(rv.Elem().Interface())
	case reflect.String:
		if isMediaDataURI(rv.String()) {
			return fmt.Errorf("%w: inline media data URI", ErrRawMediaNotAllowed)
		}
	case reflect.Slice, reflect.Array:
		if rv.Type().Elem().Kind() == reflect.Uint8 {
			return ErrRawMediaNotAllowed
		}
		for i := 0; i < rv.Len(); i++ {
			if err := assertNoRawMedia(rv.Index(i).Interface()); err != nil {
				return err
			}
		}
	case reflect.Map:
		iter := rv.MapRange()
		for iter.Next() {
			keyStr := fmt.Sprint(iter.Key().Interface())
			if isDisallowedMediaKey(keyStr) {
				return fmt.Errorf("%w: key %q", ErrRawMediaNotAllowed, keyStr)
			}
			if err := assertNoRawMedia(iter.Value().Interface()); err != nil {
				return err
			}
		}
	case reflect.Struct:
		rt := rv.Type()
		for i := 0; i < rv.NumField(); i++ {
			field := rt.Field(i)
			if !field.IsExported() {
				continue
			}
			if isDisallowedMediaKey(field.Name) {
				return fmt.Errorf("%w: field %q", ErrRawMediaNotAllowed, field.Name)
			}
			if tag := field.Tag.Get("json"); tag != "" {
				tagName := strings.Split(tag, ",")[0]
				if tagName != "" && tagName != "-" && isDisallowedMediaKey(tagName) {
					return fmt.Errorf("%w: field %q", ErrRawMediaNotAllowed, tagName)
				}
			}
			if err := assertNoRawMedia(rv.Field(i).Interface()); err != nil {
				return err
			}
		}
	}
	return nil
}

// RecordAudit appends a structured audit log entry synchronously. It rejects
// raw video/audio byte slices or disallowed media keys.
func (s *Store) RecordAudit(kind, summary string, detail map[string]any) (AuditEntry, error) {
	if detail == nil {
		detail = map[string]any{}
	}
	if err := assertNoRawMedia(detail); err != nil {
		return AuditEntry{}, err
	}
	detailJSON, err := json.Marshal(detail)
	if err != nil {
		return AuditEntry{}, fmt.Errorf("marshal audit detail: %w", err)
	}
	// Preserve FIFO seq ordering with any prior RecordAuditAsync calls.
	s.FlushAudit()
	ts := nowUnix()
	res, err := s.db.Exec(
		`INSERT INTO audit (ts, kind, summary, detail_json) VALUES (?, ?, ?, ?)`,
		ts, kind, summary, string(detailJSON),
	)
	if err != nil {
		return AuditEntry{}, err
	}
	seq, err := res.LastInsertId()
	if err != nil {
		return AuditEntry{}, err
	}
	return AuditEntry{
		Seq:     seq,
		TS:      ts,
		Kind:    kind,
		Summary: summary,
		Detail:  detail,
	}, nil
}

// RecordAuditAsync validates and enqueues a structured audit log entry for
// batched asynchronous persistence off the synchronous action hot path.
func (s *Store) RecordAuditAsync(kind, summary string, detail map[string]any) error {
	if s == nil {
		return nil
	}
	if detail == nil {
		detail = map[string]any{}
	}
	if err := assertNoRawMedia(detail); err != nil {
		return err
	}
	detailJSON, err := json.Marshal(detail)
	if err != nil {
		return fmt.Errorf("marshal audit detail: %w", err)
	}
	item := auditWriteItem{
		ts:         nowUnix(),
		kind:       kind,
		summary:    summary,
		detailJSON: string(detailJSON),
	}

	s.auditMu.RLock()
	if s.auditClosed || s.auditCh == nil {
		s.auditMu.RUnlock()
		return errors.New("store closed")
	}
	select {
	case s.auditCh <- item:
	default:
		s.auditDropped.Add(1)
	}
	s.auditMu.RUnlock()
	return nil
}

// FlushAudit blocks until all previously enqueued async audit rows have been
// committed to SQLite.
func (s *Store) FlushAudit() {
	if s == nil {
		return
	}
	done := make(chan struct{})
	s.auditMu.RLock()
	if s.auditClosed || s.auditFlushCh == nil {
		s.auditMu.RUnlock()
		return
	}
	select {
	case s.auditFlushCh <- done:
		s.auditMu.RUnlock()
	case <-s.auditDoneCh:
		s.auditMu.RUnlock()
		return
	}
	select {
	case <-done:
	case <-s.auditDoneCh:
	}
}

// DroppedAuditCount returns the number of async audit records dropped due to
// a saturated queue.
func (s *Store) DroppedAuditCount() uint64 {
	if s == nil {
		return 0
	}
	return s.auditDropped.Load()
}

// PruneAudit deletes oldest audit rows so at most maxRows remain.
func (s *Store) PruneAudit(maxRows int) (int64, error) {
	if s == nil || maxRows <= 0 {
		return 0, nil
	}
	s.FlushAudit()
	return s.pruneAuditDirect(maxRows)
}

func (s *Store) pruneAuditDirect(maxRows int) (int64, error) {
	if maxRows <= 0 {
		return 0, nil
	}
	res, err := s.db.Exec(
		`DELETE FROM audit WHERE seq <= (SELECT seq FROM audit ORDER BY seq DESC LIMIT 1 OFFSET ?)`,
		maxRows,
	)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func (s *Store) auditWriterLoop() {
	defer s.auditWG.Done()
	ticker := time.NewTicker(auditFlushInterval)
	defer ticker.Stop()

	pending := make([]auditWriteItem, 0, auditBatchMaxSize)
	flush := func() {
		if len(pending) == 0 {
			return
		}
		s.writeAuditBatch(pending)
		pending = pending[:0]
	}
	drainChannel := func() {
		for {
			select {
			case item := <-s.auditCh:
				pending = append(pending, item)
				if len(pending) >= auditBatchMaxSize {
					flush()
				}
			default:
				return
			}
		}
	}

	for {
		select {
		case item := <-s.auditCh:
			pending = append(pending, item)
			if len(pending) >= auditBatchMaxSize {
				flush()
			}
		case <-ticker.C:
			drainChannel()
			flush()
		case done := <-s.auditFlushCh:
			drainChannel()
			flush()
			close(done)
		case <-s.auditDoneCh:
			drainChannel()
			flush()
			return
		}
	}
}

func (s *Store) writeAuditBatch(items []auditWriteItem) {
	if len(items) == 0 || s.db == nil {
		return
	}
	dropBatch := func(op string, err error) {
		s.auditDropped.Add(uint64(len(items)))
		log.Printf("store: audit batch write failed (%s, dropped=%d): %v", op, len(items), err)
	}
	tx, err := s.db.Begin()
	if err != nil {
		dropBatch("begin", err)
		return
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.Prepare(`INSERT INTO audit (ts, kind, summary, detail_json) VALUES (?, ?, ?, ?)`)
	if err != nil {
		dropBatch("prepare", err)
		return
	}
	defer func() { _ = stmt.Close() }()
	for _, it := range items {
		if _, err := stmt.Exec(it.ts, it.kind, it.summary, it.detailJSON); err != nil {
			dropBatch("exec", err)
			return
		}
	}
	if err := tx.Commit(); err != nil {
		dropBatch("commit", err)
	}
}

// ListAudit returns up to limit audit entries ordered newest first.
// When beforeSeq > 0, only rows with seq < beforeSeq are returned.
func (s *Store) ListAudit(limit int, beforeSeq int64) ([]AuditEntry, error) {
	if limit <= 0 {
		return []AuditEntry{}, nil
	}
	s.FlushAudit()
	if beforeSeq <= 0 {
		beforeSeq = math.MaxInt64
	}
	rows, err := s.db.Query(
		`SELECT seq, ts, kind, summary, detail_json FROM audit WHERE seq < ? ORDER BY seq DESC LIMIT ?`,
		beforeSeq, limit,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	out := []AuditEntry{}
	for rows.Next() {
		var e AuditEntry
		var detailJSON string
		if err := rows.Scan(&e.Seq, &e.TS, &e.Kind, &e.Summary, &detailJSON); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(detailJSON), &e.Detail); err != nil {
			return nil, fmt.Errorf("unmarshal audit detail seq=%d: %w", e.Seq, err)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// --- Privacy reset ---

// ResetMemory atomically clears every row from both memory and audit.
func (s *Store) ResetMemory() (ResetResult, error) {
	s.FlushAudit()
	tx, err := s.db.Begin()
	if err != nil {
		return ResetResult{}, err
	}
	defer func() { _ = tx.Rollback() }()

	memRes, err := tx.Exec(`DELETE FROM memory`)
	if err != nil {
		return ResetResult{}, err
	}
	memDeleted, err := memRes.RowsAffected()
	if err != nil {
		return ResetResult{}, err
	}

	auditRes, err := tx.Exec(`DELETE FROM audit`)
	if err != nil {
		return ResetResult{}, err
	}
	auditDeleted, err := auditRes.RowsAffected()
	if err != nil {
		return ResetResult{}, err
	}

	if err := tx.Commit(); err != nil {
		return ResetResult{}, err
	}
	return ResetResult{
		MemoryDeleted: memDeleted,
		AuditDeleted:  auditDeleted,
	}, nil
}

func nowUnix() float64 {
	return float64(time.Now().UnixNano()) / 1e9
}
