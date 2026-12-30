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

package recorder

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeTestSession(t *testing.T, baseDir, id string, meta *Meta, lines []string) {
	t.Helper()
	dir := filepath.Join(baseDir, id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	if meta != nil {
		raw, err := json.Marshal(meta)
		if err != nil {
			t.Fatalf("marshal meta: %v", err)
		}
		if err := os.WriteFile(filepath.Join(dir, "meta.json"), raw, 0o644); err != nil {
			t.Fatalf("write meta.json: %v", err)
		}
	}
	if lines != nil {
		content := strings.Join(lines, "\n") + "\n"
		if err := os.WriteFile(filepath.Join(dir, "events.jsonl"), []byte(content), 0o644); err != nil {
			t.Fatalf("write events.jsonl: %v", err)
		}
	}
}

func TestListSessionsOrderAndSummary(t *testing.T) {
	base := t.TempDir()

	tOld := time.Date(2026, 4, 1, 10, 0, 0, 0, time.UTC)
	tNew := time.Date(2026, 4, 2, 12, 30, 0, 0, time.UTC)

	writeTestSession(t, base, "20260401-100000-old1", &Meta{
		SessionID:  "20260401-100000-old1",
		StartedAt:  tOld,
		EndedAt:    tOld.Add(8 * time.Second),
		DurationS:  8.0,
		EventCount: 3,
	}, []string{
		`{"t_ms":100,"t_s":0.1,"ts":"2026-04-01T10:00:00Z","kind":"planner_start","detail":{"prompt":"Open calculator and add 2 + 2"}}`,
		`{"t_ms":1200,"t_s":1.2,"ts":"2026-04-01T10:00:01Z","kind":"planner_step","detail":{"tool":"click","ok":true,"summary":"Click 2"}}`,
		`{"t_ms":8000,"t_s":8.0,"ts":"2026-04-01T10:00:08Z","kind":"planner_end","detail":{"summary":"Done"}}`,
	})

	writeTestSession(t, base, "20260402-123000-new2", &Meta{
		SessionID:  "20260402-123000-new2",
		StartedAt:  tNew,
		EndedAt:    tNew.Add(14 * time.Second),
		DurationS:  14.2,
		EventCount: 4,
	}, []string{
		`{"t_ms":200,"t_s":0.2,"ts":"2026-04-02T12:30:00Z","kind":"transcript","detail":{"role":"user","text":"Send invoice using Bearer supersecret123456"}}`,
		`{"t_ms":1500,"t_s":1.5,"ts":"2026-04-02T12:30:01Z","kind":"planner_step","detail":{"tool":"click","ok":true,"summary":"Click Send"}}`,
		`{"t_ms":2100,"t_s":2.1,"ts":"2026-04-02T12:30:02Z","kind":"safety","detail":{"tier":"block","reason":"Vault blocked"}}`,
		`{"t_ms":4000,"t_s":4.0,"ts":"2026-04-02T12:30:04Z","kind":"planner_end","detail":{"summary":"Finished"}}`,
	})

	list, err := ListSessions(base, 30)
	if err != nil {
		t.Fatalf("ListSessions error: %v", err)
	}
	if len(list) != 2 {
		t.Fatalf("got %d sessions, want 2", len(list))
	}
	if list[0].ID != "20260402-123000-new2" || list[1].ID != "20260401-100000-old1" {
		t.Fatalf("unexpected order: %+v", list)
	}
	if list[0].SafetyBlocks != 1 || list[0].StepCount != 1 {
		t.Fatalf("unexpected counts for newest: %+v", list[0])
	}
	if strings.Contains(list[0].Prompt, "supersecret123456") || !strings.Contains(list[0].Prompt, "[REDACTED]") {
		t.Fatalf("prompt not scrubbed: %q", list[0].Prompt)
	}

	limited, err := ListSessions(base, 1)
	if err != nil || len(limited) != 1 || limited[0].ID != "20260402-123000-new2" {
		t.Fatalf("limit=1 failed: %+v err=%v", limited, err)
	}
}

func TestLoadSessionDetailTraversalRejection(t *testing.T) {
	base := t.TempDir()
	badIDs := []string{
		"",
		".",
		"..",
		"../etc/passwd",
		"..\\windows\\win.ini",
		"foo/bar",
		"foo\\bar",
		"abc..def",
		"id with spaces",
		"id;rm -rf /",
	}
	for _, id := range badIDs {
		if ValidSessionID(id) {
			t.Errorf("ValidSessionID(%q) = true, want false", id)
		}
		_, err := LoadSessionDetail(base, id)
		if !errors.Is(err, ErrInvalidSessionID) {
			t.Errorf("LoadSessionDetail(%q) err = %v, want ErrInvalidSessionID", id, err)
		}
	}

	_, err := LoadSessionDetail(base, "nonexistent-session-1")
	if !errors.Is(err, ErrSessionNotFound) {
		t.Errorf("missing session err = %v, want ErrSessionNotFound", err)
	}
}

func TestLoadSessionDetailScrubsSecretsAndToleratesCorruptFiles(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "20260403-090000-corrupt")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Intentionally corrupt meta.json + mix of malformed & sensitive JSONL lines.
	if err := os.WriteFile(filepath.Join(dir, "meta.json"), []byte(`{corrupt json`), 0o644); err != nil {
		t.Fatal(err)
	}
	events := strings.Join([]string{
		`not valid json at all`,
		`{"t_ms":500,"t_s":0.5,"ts":"2026-04-03T09:00:00Z","kind":"planner_start","detail":{"prompt":"Use key AIzaSyD1234567890abcdefghijk and email alice@example.com","api_key":"top-secret-key","password":"my-password-123"}}`,
		`{"t_ms":1400,"t_s":1.4,"ts":"2026-04-03T09:00:01Z","kind":"safety","detail":{"tier":"block","reason":"Blocked card 4532-1111-2222-3333 and sk-1234567890abcdef1234","ok":false}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(dir, "events.jsonl"), []byte(events), 0o644); err != nil {
		t.Fatal(err)
	}

	detail, err := LoadSessionDetail(base, "20260403-090000-corrupt")
	if err != nil {
		t.Fatalf("LoadSessionDetail failed on corrupt meta/line: %v", err)
	}
	if len(detail.Events) != 2 {
		t.Fatalf("got %d valid events, want 2", len(detail.Events))
	}
	if detail.Summary.SafetyBlocks != 1 {
		t.Fatalf("got %d safety blocks, want 1", detail.Summary.SafetyBlocks)
	}

	// Verify secrets scrubbed everywhere including detail map and Markdown digest.
	md := detail.ScrubbedMarkdown
	for _, secret := range []string{
		"AIzaSyD1234567890abcdefghijk",
		"alice@example.com",
		"top-secret-key",
		"my-password-123",
		"4532-1111-2222-3333",
		"sk-1234567890abcdef1234",
	} {
		if strings.Contains(md, secret) {
			t.Errorf("secret %q leaked into ScrubbedMarkdown: %s", secret, md)
		}
		if strings.Contains(detail.Summary.Prompt, secret) {
			t.Errorf("secret %q leaked into Summary.Prompt: %s", secret, detail.Summary.Prompt)
		}
	}
	if got := detail.Events[0].Detail["api_key"]; got != "[REDACTED]" {
		t.Errorf("api_key detail = %v, want [REDACTED]", got)
	}
	if got := detail.Events[0].Detail["password"]; got != "[REDACTED]" {
		t.Errorf("password detail = %v, want [REDACTED]", got)
	}
	if detail.Events[1].OK == nil || *detail.Events[1].OK {
		t.Errorf("expected second event OK=false, got %v", detail.Events[1].OK)
	}
}

func TestHardeningScrubDetailValueAndScrubValueContainersAndKeys(t *testing.T) {
	t.Parallel()
	in := map[string]any{
		"msg":         "Auth Bearer supersecretbearertok123 for alice@example.com card 4532 0151 1283 0366",
		"args":        []string{"--key=AIzaSyD1234567890abcdefghijk", "bob@example.com"}, //gitleaks:allow
		"headers":     map[string]string{"Cookie": "sid=abc", "X-Note": "sk-1234567890abcdef1234"},
		"passwd":      "p1",
		"credential":  "c1",
		"private_key": "pk1",
	}

	for name, out := range map[string]map[string]any{
		"scrubDetailValue": scrubDetailValue(in).(map[string]any),
		"scrubValue":       scrubValue(in).(map[string]any),
	} {
		raw, _ := json.Marshal(out)
		s := string(raw)
		for _, leaked := range []string{
			"supersecretbearertok123",
			"alice@example.com",
			"4532 0151 1283 0366",
			"AIzaSyD1234567890abcdefghijk",
			"bob@example.com",
			"sid=abc",
			"sk-1234567890abcdef1234",
			"p1",
			"c1",
			"pk1",
		} {
			if strings.Contains(s, leaked) {
				t.Errorf("%s leaked %q in %s", name, leaked, s)
			}
		}
		if out["passwd"] != "[REDACTED]" || out["credential"] != "[REDACTED]" || out["private_key"] != "[REDACTED]" {
			t.Errorf("%s failed to redact sensitive keys: %+v", name, out)
		}
		hdrs, ok := out["headers"].(map[string]string)
		if !ok || hdrs["Cookie"] != "[REDACTED]" {
			t.Errorf("%s failed to redact map[string]string Cookie: %+v", name, out["headers"])
		}
	}
}

func TestHardeningPruneRetentionPreservesNonSessionDirs(t *testing.T) {
	t.Parallel()
	baseDir := t.TempDir()

	// Non-session directory like recordings/evals/ with oldest timestamp must NEVER be deleted.
	evalsDir := filepath.Join(baseDir, "evals")
	if err := os.MkdirAll(filepath.Join(evalsDir, "20260401-eval"), 0o700); err != nil {
		t.Fatalf("mkdir evals: %v", err)
	}
	evalMarker := filepath.Join(evalsDir, "20260401-eval", "timeline.txt")
	if err := os.WriteFile(evalMarker, []byte("keep me"), 0o600); err != nil {
		t.Fatalf("write eval marker: %v", err)
	}
	oldTS := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	_ = os.Chtimes(evalsDir, oldTS, oldTS)

	// Create 3 real sessions with MaxSessions=1 so 2 old sessions are pruned while evals/ survives.
	baseTime := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	for i := 0; i < 3; i++ {
		ts := baseTime.Add(time.Duration(i) * time.Minute)
		rec, err := Start(Config{
			BaseDir:     baseDir,
			SessionID:   fmt.Sprintf("p%d", i),
			MaxSessions: 1,
			Clock:       func() time.Time { return ts },
		})
		if err != nil {
			t.Fatalf("Start(%d): %v", i, err)
		}
		dir := rec.Dir()
		if err := rec.Close(); err != nil {
			t.Fatalf("Close(%d): %v", i, err)
		}
		_ = os.Chtimes(dir, ts, ts)
	}

	if _, err := os.Stat(evalMarker); err != nil {
		t.Fatalf("expected recordings/evals/ to be preserved by pruneRetention, got %v", err)
	}
}

func TestHardeningResolveSessionDirRejectsSymlinks(t *testing.T) {
	t.Parallel()
	baseDir := t.TempDir()
	outsideDir := t.TempDir()
	if err := os.WriteFile(
		filepath.Join(outsideDir, "events.jsonl"),
		[]byte(`{"t_ms":1,"kind":"test"}`+"\n"),
		0o600,
	); err != nil {
		t.Fatalf("write outside events: %v", err)
	}
	linkPath := filepath.Join(baseDir, "20260501-symlink")
	if err := os.Symlink(outsideDir, linkPath); err != nil {
		t.Skipf("symlink creation unsupported: %v", err)
	}

	if _, err := LoadSessionDetail(baseDir, "20260501-symlink"); !errors.Is(err, ErrInvalidSessionID) {
		t.Fatalf("expected ErrInvalidSessionID for symlinked session dir, got %v", err)
	}
}

func TestScrubSecretsEnvVarsAndIdentifiers(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		in        string
		forbidden []string
		wantKeep  []string
		wantExact string
		validJSON bool
	}{
		{
			name:      "prefixed env password",
			in:        "DB_PASSWORD=hunter2222",
			forbidden: []string{"hunter2222"},
			wantExact: "[REDACTED]",
		},
		{
			name:      "prefixed env api key",
			in:        "GEMINI_API_KEY=abcd1234efgh",
			forbidden: []string{"abcd1234efgh"},
			wantExact: "[REDACTED]",
		},
		{
			name:      "aws secret access key",
			in:        "AWS_SECRET_ACCESS_KEY=wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY", //gitleaks:allow
			forbidden: []string{"wJalrXUtnFEMI", "bPxRfiCYEXAMPLEKEY"},
			wantExact: "[REDACTED]",
		},
		{
			name:      "prefixed auth token",
			in:        "MY_AUTH_TOKEN=tok_secret_987654",
			forbidden: []string{"tok_secret_987654"},
			wantExact: "[REDACTED]",
		},
		{
			name:      "client secret",
			in:        "CLIENT_SECRET=my_client_secret_val",
			forbidden: []string{"my_client_secret_val"},
			wantExact: "[REDACTED]",
		},
		{
			name:      "app token",
			in:        "APP_TOKEN=app_tok_12345",
			forbidden: []string{"app_tok_12345"},
			wantExact: "[REDACTED]",
		},
		{
			name:      "private key env",
			in:        "SSH_PRIVATE_KEY=privkey_abcd1234",
			forbidden: []string{"privkey_abcd1234"},
			wantExact: "[REDACTED]",
		},
		{
			name:      "double quoted with spaces",
			in:        `export DB_PASSWORD="my secret pass 123"`,
			forbidden: []string{"my secret pass 123"},
			wantExact: "export [REDACTED]",
		},
		{
			name:      "single quoted with spaces",
			in:        `MY_AUTH_TOKEN='tok with spaces' APP_ENV=prod`,
			forbidden: []string{"tok with spaces"},
			wantKeep:  []string{"APP_ENV=prod"},
			wantExact: "[REDACTED] APP_ENV=prod",
		},
		{
			name:      "double quoted with escaped quote",
			in:        `DB_PASSWORD="pa\"ss\\word123"`,
			forbidden: []string{"word123"},
			wantExact: "[REDACTED]",
		},
		{
			name:      "colon separated headers and camelCase",
			in:        "X-API-Key: abcd1234efgh\nclientSecret: superSecret99\npassword: hunter22",
			forbidden: []string{"abcd1234efgh", "superSecret99", "hunter22"},
			wantExact: "[REDACTED]\n[REDACTED]\n[REDACTED]",
		},
		{
			name:      "cli flag with equals",
			in:        "tool --api-key=abcd1234efgh --mode=fast",
			forbidden: []string{"abcd1234efgh"},
			wantKeep:  []string{"--mode=fast"},
			wantExact: "tool --[REDACTED] --mode=fast",
		},
		{
			name:      "semicolon and comma separated",
			in:        "DB_PASSWORD=hunter2222;GEMINI_API_KEY=abcd1234efgh,PORT=8080",
			forbidden: []string{"hunter2222", "abcd1234efgh"},
			wantExact: "[REDACTED];[REDACTED],PORT=8080",
		},
		{
			name:      "empty env var does not swallow next line",
			in:        "DB_PASSWORD=\nPORT=8080",
			wantExact: "DB_PASSWORD=\nPORT=8080",
		},
		{
			name:      "colon separator allows newline before value",
			in:        "password:\nhunter2222",
			forbidden: []string{"hunter2222"},
			wantExact: "[REDACTED]",
		},
		{
			name:      "1-char quoted values still redacted",
			in:        `DB_PASSWORD="x" MY_AUTH_TOKEN='y'`,
			forbidden: []string{`"x"`, `'y'`},
			wantExact: "[REDACTED] [REDACTED]",
		},
		{
			name:      "unterminated double-quoted value",
			in:        `password="hunter2222`,
			forbidden: []string{"hunter2222"},
			wantExact: "[REDACTED]",
		},
		{
			name:      "unterminated single-quoted value",
			in:        `password='hunter2222`,
			forbidden: []string{"hunter2222"},
			wantExact: "[REDACTED]",
		},
		{
			name:      "truncated quoted api_key value",
			in:        `api_key: "abcd1234efgh...`,
			forbidden: []string{"abcd1234efgh"},
			wantExact: "[REDACTED]",
		},
		{
			name:      "multi-line quoted value",
			in:        "password=\"hunter2222\nsecond line\"",
			forbidden: []string{"hunter2222"},
			wantExact: "[REDACTED]\nsecond line\"",
		},
		{
			name:      "env var with escaped quotes inside JSON string",
			in:        `{"cmd": "DB_PASSWORD=\"hunter2222\" ./run.sh"}`,
			forbidden: []string{"hunter2222"},
			wantExact: `{"cmd": "[REDACTED] ./run.sh"}`,
			validJSON: true,
		},
		{
			name:      "env var with escaped quotes and unicode escape inside JSON string",
			in:        `{"cmd": "DB_PASSWORD=\"p\u0026ssw0rd99\" ./run.sh"}`,
			forbidden: []string{"ssw0rd99"},
			wantExact: `{"cmd": "[REDACTED] ./run.sh"}`,
			validJSON: true,
		},
		{
			name:      "unquoted env var inside escaped quotes preserves valid JSON",
			in:        `{"cmd":"docker run -e \"DB_PASSWORD=hunter2222\" img"}`,
			forbidden: []string{"hunter2222"},
			wantExact: `{"cmd":"docker run -e \"[REDACTED]\" img"}`,
			validJSON: true,
		},
		{
			name:      "json escaped newline before env var preserves valid JSON",
			in:        `{"stdout":"PORT=8080\nDB_PASSWORD=hunter2222"}`,
			forbidden: []string{"hunter2222"},
			wantExact: `{"stdout":"PORT=8080\n[REDACTED]"}`,
			validJSON: true,
		},
		{
			name:      "json escaped tab before password preserves valid JSON",
			in:        `{"stdout":"a\tpassword: hunter2222"}`,
			forbidden: []string{"hunter2222"},
			wantExact: `{"stdout":"a\t[REDACTED]"}`,
			validJSON: true,
		},
		{
			name:      "json unicode escape before api_key preserves valid JSON",
			in:        `{"url":"https://x.io/?q=1\u0026api_key=abcd1234efgh"}`,
			forbidden: []string{"abcd1234efgh"},
			wantExact: `{"url":"https://x.io/?q=1\u0026[REDACTED]"}`,
			validJSON: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := ScrubSecrets(tc.in)
			for _, f := range tc.forbidden {
				if strings.Contains(got, f) {
					t.Errorf("ScrubSecrets(%q) leaked %q -> %q", tc.in, f, got)
				}
			}
			for _, keep := range tc.wantKeep {
				if !strings.Contains(got, keep) {
					t.Errorf("ScrubSecrets(%q) lost %q -> %q", tc.in, keep, got)
				}
			}
			if tc.wantExact != "" && got != tc.wantExact {
				t.Errorf("ScrubSecrets(%q) = %q, want %q", tc.in, got, tc.wantExact)
			}
			if tc.validJSON && !json.Valid([]byte(got)) {
				t.Errorf("ScrubSecrets(%q) broke JSON validity: %q", tc.in, got)
			}
			if twice := ScrubSecrets(got); twice != got {
				t.Errorf("ScrubSecrets not idempotent: first=%q second=%q", got, twice)
			}
		})
	}
}

func TestScrubSecretsJSONPayloads(t *testing.T) {
	t.Parallel()

	jsonCases := []struct {
		name      string
		in        string
		forbidden []string
		wantExact string
		validJSON bool
	}{
		{
			name:      "compact password",
			in:        `{"password":"hunter2222"}`,
			forbidden: []string{"hunter2222"},
			wantExact: `{"password":"[REDACTED]"}`,
			validJSON: true,
		},
		{
			name:      "spaced api_key",
			in:        `{"api_key": "abcd1234efgh"}`,
			forbidden: []string{"abcd1234efgh"},
			wantExact: `{"api_key": "[REDACTED]"}`,
			validJSON: true,
		},
		{
			name:      "access_token with sibling fields",
			in:        `{"access_token":"tok_12345678","token_type":"Bearer","expires_in":3600}`,
			forbidden: []string{"tok_12345678"},
			wantExact: `{"access_token":"[REDACTED]","token_type":"Bearer","expires_in":3600}`,
			validJSON: true,
		},
		{
			name:      "camelCase clientSecret and nested db_password",
			in:        `{"clientId":"cid-42","clientSecret": "my-secret-val","nested":{"db.password":"hunter2222","AWS_SECRET_ACCESS_KEY":"wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"}}`, //gitleaks:allow
			forbidden: []string{"my-secret-val", "hunter2222", "wJalrXUtnFEMI"},
			wantExact: `{"clientId":"cid-42","clientSecret": "[REDACTED]","nested":{"db.password":"[REDACTED]","AWS_SECRET_ACCESS_KEY":"[REDACTED]"}}`,
			validJSON: true,
		},
		{
			name:      "escaped quotes inside json value",
			in:        `{"password": "p\"ss\\xyz99"}`,
			forbidden: []string{"xyz99"},
			wantExact: `{"password": "[REDACTED]"}`,
			validJSON: true,
		},
		{
			name:      "single quoted object literal",
			in:        `{'password': 'hunter2222', 'user': 'alice'}`,
			forbidden: []string{"hunter2222"},
			wantExact: `{'password': '[REDACTED]', 'user': 'alice'}`,
		},
		{
			name:      "escaped json inside outer json string",
			in:        `{"raw": "{\"password\":\"hunter2222\",\"api_key\":\"abcd1234efgh\"}"}`,
			forbidden: []string{"hunter2222", "abcd1234efgh"},
			wantExact: `{"raw": "{\"password\":\"[REDACTED]\",\"api_key\":\"[REDACTED]\"}"}`,
			validJSON: true,
		},
		{
			name:      "escaped json with escaped inner quote",
			in:        `{"raw": "{\"password\":\"a\\\"b1234\"}"}`,
			forbidden: []string{"b1234"},
			wantExact: `{"raw": "{\"password\":\"[REDACTED]\"}"}`,
			validJSON: true,
		},
		{
			name:      "escaped json with unicode escape",
			in:        `{"raw":"{\"password\":\"p\u0026ssw0rd99\"}"}`,
			forbidden: []string{"ssw0rd99"},
			wantExact: `{"raw":"{\"password\":\"[REDACTED]\"}"}`,
			validJSON: true,
		},
		{
			name:      "escaped json with 1-char value",
			in:        `{"raw":"{\"password\":\"x\"}"}`,
			forbidden: []string{`\"x\"`},
			wantExact: `{"raw":"{\"password\":\"[REDACTED]\"}"}`,
			validJSON: true,
		},
		{
			name:      "empty and non-string json values untouched",
			in:        `{"password":"","has_password":true,"require_password":false,"api_key":null}`,
			wantExact: `{"password":"","has_password":true,"require_password":false,"api_key":null}`,
			validJSON: true,
		},
	}

	for _, tc := range jsonCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := ScrubSecrets(tc.in)
			for _, f := range tc.forbidden {
				if strings.Contains(got, f) {
					t.Errorf("ScrubSecrets(%q) leaked %q -> %q", tc.in, f, got)
				}
			}
			if got != tc.wantExact {
				t.Errorf("ScrubSecrets(%q) = %q, want %q", tc.in, got, tc.wantExact)
			}
			if tc.validJSON && !json.Valid([]byte(got)) {
				t.Errorf("ScrubSecrets(%q) broke JSON validity: %q", tc.in, got)
			}
			if twice := ScrubSecrets(got); twice != got {
				t.Errorf("ScrubSecrets not idempotent: first=%q second=%q", got, twice)
			}
		})
	}
}

func TestScrubSecretsPreservesBenignText(t *testing.T) {
	t.Parallel()

	benign := []string{
		"max_tokens=4096 prompt_tokens: 2048 token_count=42",
		`{"maxOutputTokens":600,"token_type":"Bearer","temperature":0.1}`,
		`{"maxOutputTokens":"600","secretary":"Jane Doe"}`,
		"secretary: Jane Doe",
		`<input type="password" name="api_key" placeholder="Enter password">`,
		`Click "Forgot password?" then enter your username`,
		"Error: invalid token",
		"APP_ENV=production DB_HOST=localhost PORT=8080",
		"Usage: --api-key <KEY>",
		"tokenizer=tiktoken token_budget=2000",
		`[#7 textfield "Password:" (500,300)], [#8 button "Delete account" (500,400)]`,
		`{"label":"Password:","role":"textbox"}`,
		`{"raw":"{\"label\":\"Password:\",\"role\":\"textbox\"}"}`,
		`{'label':'Password:','role':'textbox'}`,
	}

	for _, s := range benign {
		if got := ScrubSecrets(s); got != s {
			t.Errorf("ScrubSecrets over-redacted benign input:\n in: %q\ngot: %q", s, got)
		}
		if strings.HasPrefix(s, "{") && !strings.HasPrefix(s, "{'") && !json.Valid([]byte(ScrubSecrets(s))) {
			t.Errorf("ScrubSecrets broke JSON validity for benign input: %q", s)
		}
	}
}

func TestScrubCredentialsOnlyPreservesDatesSizesEmailsAndRedactsCredentials(t *testing.T) {
	t.Parallel()

	in := strings.Join([]string{
		"-rw-r--r-- 1 user staff 4096 2026-12-29 22:49 out.csv",
		"owner=alice@example.com",
		"Authorization: Bearer sk-live-secret-1234567890abcdef",
		"key=AIzaSyD1234567890abcdefghijklmno",
		"aws=AKIA" + "1234567890ABCDEF",
		"gcp=ya29." + "a0AfH6SMBx1234567890abcdef",
		"password=supersecretpass",
		"-----BEGIN RSA PRIVATE KEY-----\nMIIEpAIBAAKCAQEAtestkey\n-----END RSA PRIVATE KEY-----",
	}, "\n")
	got := ScrubCredentialsOnly(in)
	for _, keep := range []string{
		"4096 2026-12-29 22:49 out.csv",
		"alice@example.com",
	} {
		if !strings.Contains(got, keep) {
			t.Errorf("ScrubCredentialsOnly lost %q:\n%s", keep, got)
		}
	}
	for _, leak := range []string{
		"sk-live-secret-1234567890abcdef",
		"AIzaSyD1234567890abcdefghijklmno",
		"AKIA" + "1234567890ABCDEF",
		"ya29." + "a0AfH6SMBx1234567890abcdef",
		"supersecretpass",
		"MIIEpAIBAAKCAQEAtestkey",
	} {
		if strings.Contains(got, leak) {
			t.Errorf("ScrubCredentialsOnly leaked %q:\n%s", leak, got)
		}
	}
}
