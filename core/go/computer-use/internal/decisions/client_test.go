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

package decisions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/oauth2"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestClientDefaultsHTTP2TuningAndEndpointValidation(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "AIzaSyDEFAULTKEY")
	t.Setenv("GOOGLE_API_KEY", "")
	t.Setenv("ADK_COMPUTER_USE_DECISIONS_MODEL", "")

	c := NewClient(Config{})
	if !c.Enabled() {
		t.Fatal("expected Client.Enabled() = true when GEMINI_API_KEY is set")
	}
	if got := c.Endpoint(); got != DefaultEndpoint {
		t.Fatalf("Endpoint() = %q, want %q", got, DefaultEndpoint)
	}
	if got := c.Model(); got != DefaultModel {
		t.Fatalf("Model() = %q, want %q", got, DefaultModel)
	}

	// Verify HTTP/2 keep-alive transport pool & buffer tuning.
	tr, ok := c.HTTPClient().Transport.(*http.Transport)
	if !ok {
		t.Fatalf("expected *http.Transport, got %T", c.HTTPClient().Transport)
	}
	if !tr.ForceAttemptHTTP2 ||
		tr.MaxIdleConns != 16 ||
		tr.MaxIdleConnsPerHost != 8 ||
		tr.MaxConnsPerHost != 16 ||
		tr.IdleConnTimeout != 210*time.Second ||
		tr.DisableKeepAlives ||
		tr.ReadBufferSize != 32<<10 ||
		tr.WriteBufferSize != 32<<10 ||
		tr.HTTP2 == nil ||
		tr.HTTP2.SendPingTimeout != 25*time.Second ||
		tr.HTTP2.PingTimeout != 3*time.Second {
		t.Fatalf("unexpected HTTP/2 transport tuning: %+v (HTTP2=%+v)", tr, tr.HTTP2)
	}
	// Shared client leaves http.Client.Timeout at 0 so per-call context timeouts govern.
	if c.HTTPClient().Timeout != 0 {
		t.Fatalf("shared HTTPClient.Timeout = %v, want 0", c.HTTPClient().Timeout)
	}

	// Endpoint query string is stripped at construction time.
	withQuery := NewClient(Config{
		Endpoint: "https://example.invalid/v1beta/decisions?key=LEAKED",
	})
	if strings.Contains(withQuery.Endpoint(), "?") || strings.Contains(withQuery.Endpoint(), "LEAKED") {
		t.Fatalf("expected query string stripped from endpoint, got %q", withQuery.Endpoint())
	}

	// Invalid endpoint disables client and returns sanitized error on Evaluate.
	bad := NewClient(Config{Endpoint: "ftp://example.invalid/decisions?key=SECRET"})
	if bad.Enabled() {
		t.Fatal("expected invalid endpoint client Enabled() = false")
	}
	if _, err := bad.Evaluate(
		context.Background(),
		nil,
		nil,
		time.Second,
	); err == nil ||
		strings.Contains(err.Error(), "SECRET") {
		t.Fatalf("expected sanitized error for invalid endpoint, got %v", err)
	}

	// Unconfigured client (no API key, no custom endpoint).
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_API_KEY", "")
	unconf := NewClient(Config{})
	if unconf.Enabled() {
		t.Fatal("expected unconfigured client Enabled() = false")
	}
}

func TestBuildRequestPooledJSONEscapingTextAndImageBlocks(t *testing.T) {
	c := NewClient(Config{
		APIKey: "test-key",
		Model:  `test-"model"\v1`,
	})
	tricky := "Click \"Send\"\nline2\t\\path\x00\x01\x08\x0c\r unicode: ✓"
	questions := []byte(`{"q1":{"type":"noul","instructions":"Safe?"}}`)

	raw := c.BuildRequest([]InputBlock{
		{Type: "text", Text: tricky},
		{Type: "image", MIMEType: "image/jpeg", Data: "AAAA/+/="},
	}, questions)

	var decoded struct {
		Model     string         `json:"model"`
		Input     []InputBlock   `json:"input"`
		Questions map[string]any `json:"questions"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("BuildRequest produced invalid JSON: %v\nraw=%s", err, string(raw))
	}
	if decoded.Model != `test-"model"\v1` {
		t.Fatalf("decoded.Model = %q, want %q", decoded.Model, `test-"model"\v1`)
	}
	if len(decoded.Input) != 2 {
		t.Fatalf("len(decoded.Input) = %d, want 2", len(decoded.Input))
	}
	if decoded.Input[0].Type != "text" || decoded.Input[0].Text != tricky {
		t.Fatalf("decoded text block = %+v, want text %q", decoded.Input[0], tricky)
	}
	if decoded.Input[1].Type != "image" || decoded.Input[1].MIMEType != "image/jpeg" ||
		decoded.Input[1].Data != "AAAA/+/=" {
		t.Fatalf("decoded image block = %+v", decoded.Input[1])
	}
	if _, ok := decoded.Questions["q1"]; !ok {
		t.Fatalf("missing q1 in decoded.Questions: %+v", decoded.Questions)
	}
}

func TestEvaluateAuthHeaderTokensHTTPErrorAndErrorSanitization(t *testing.T) {
	const secretKey = "AIzaSySUPERSECRETDECISIONSKEY99"

	// 1. Successful Evaluate verifies x-goog-api-key header, image block, answers, and input tokens.
	var sawHeader, sawAuth, sawQueryKey, sawImage atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-goog-api-key") == secretKey {
			sawHeader.Store(true)
		}
		if r.Header.Get("Authorization") != "" {
			sawAuth.Store(true)
		}
		if strings.Contains(r.URL.RawQuery, "key=") || strings.Contains(r.URL.String(), secretKey) {
			sawQueryKey.Store(true)
		}
		var req struct {
			Model string       `json:"model"`
			Input []InputBlock `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		for _, blk := range req.Input {
			if blk.Type == "image" && blk.MIMEType == "image/jpeg" && blk.Data == "IMGDATA" {
				sawImage.Store(true)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"answers": {
				"is_risky": {"probabilities": {"true": 0.12}},
				"action": {"choice": "scroll_down", "probabilities": {"scroll_down": 0.94, "page_down": 0.04}}
			},
			"usage": {"total_input_tokens": 248}
		}`))
	}))
	defer srv.Close()

	c := NewClient(Config{
		APIKey:     secretKey,
		Endpoint:   srv.URL,
		HTTPClient: srv.Client(),
	})
	resp, err := c.Evaluate(context.Background(), []InputBlock{
		{Type: "text", Text: "scroll down"},
		{Type: "image", MIMEType: "image/jpeg", Data: "IMGDATA"},
	}, []byte(`{"is_risky":{"type":"noul"}}`), time.Second)
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if !sawHeader.Load() || sawAuth.Load() || sawQueryKey.Load() || !sawImage.Load() {
		t.Fatalf("request checks failed: header=%v auth=%v queryKey=%v img=%v",
			sawHeader.Load(), sawAuth.Load(), sawQueryKey.Load(), sawImage.Load())
	}
	if resp.InputTokens != 248 {
		t.Fatalf("InputTokens = %d, want 248", resp.InputTokens)
	}
	if resp.LatencyMs < 0 {
		t.Fatalf("LatencyMs = %v, want >= 0", resp.LatencyMs)
	}
	if resp.Answers["is_risky"].Noul == nil || math.Abs(*resp.Answers["is_risky"].Noul-0.12) > 1e-6 {
		t.Fatalf("unexpected is_risky answer: %+v", resp.Answers["is_risky"])
	}
	if resp.Answers["action"].Choice != "scroll_down" || math.Abs(resp.Answers["action"].ChoiceProb-0.94) > 1e-6 {
		t.Fatalf("unexpected action answer: %+v", resp.Answers["action"])
	}

	// 2. Non-200 returns structured *HTTPError with sanitized Body.
	for _, status := range []int{http.StatusNotFound, http.StatusForbidden, http.StatusServiceUnavailable} {
		errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(
				w,
				fmt.Sprintf("rejected url=https://host/p?key=%s api_key=%s raw=%s", secretKey, secretKey, secretKey),
				status,
			)
		}))
		ec := NewClient(Config{APIKey: secretKey, Endpoint: errSrv.URL, HTTPClient: errSrv.Client()})
		_, evalErr := ec.Evaluate(
			context.Background(),
			[]InputBlock{{Type: "text", Text: "hi"}},
			[]byte(`{}`),
			time.Second,
		)
		errSrv.Close()

		var httpErr *HTTPError
		if !errors.As(evalErr, &httpErr) {
			t.Fatalf("status %d: expected *HTTPError, got %T (%v)", status, evalErr, evalErr)
		}
		if httpErr.StatusCode != status {
			t.Fatalf("HTTPError.StatusCode = %d, want %d", httpErr.StatusCode, status)
		}
		if strings.Contains(httpErr.Body, secretKey) || strings.Contains(httpErr.Body, "?") {
			t.Fatalf("HTTPError.Body leaked secret or query string: %q", httpErr.Body)
		}
	}

	// 3. Transport errors strip query strings & redact API key while preserving DeadlineExceeded.
	leakClient := NewClient(Config{
		APIKey: secretKey,
		HTTPClient: &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return nil, fmt.Errorf(
					"Post %q: dial failed x-goog-api-key=%s raw=%s",
					r.URL.String()+"?key="+secretKey,
					secretKey,
					secretKey,
				)
			}),
		},
	})
	_, leakErr := leakClient.Evaluate(
		context.Background(),
		[]InputBlock{{Type: "text", Text: "hi"}},
		[]byte(`{}`),
		time.Second,
	)
	if leakErr == nil {
		t.Fatal("expected transport error")
	}
	if strings.Contains(leakErr.Error(), secretKey) || strings.Contains(leakErr.Error(), "?") {
		t.Fatalf("transport error leaked API key or query string: %q", leakErr.Error())
	}

	slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(200 * time.Millisecond)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer slowSrv.Close()
	slowClient := NewClient(Config{APIKey: secretKey, Endpoint: slowSrv.URL, HTTPClient: slowSrv.Client()})
	_, timeoutErr := slowClient.Evaluate(
		context.Background(),
		[]InputBlock{{Type: "text", Text: "hi"}},
		[]byte(`{}`),
		35*time.Millisecond,
	)
	if !errors.Is(timeoutErr, context.DeadlineExceeded) {
		t.Fatalf("expected errors.Is(err, context.DeadlineExceeded), got %v", timeoutErr)
	}
}

func TestParseAnswersAcrossShapes(t *testing.T) {
	t.Run("object-map answers with probabilities and usage", func(t *testing.T) {
		raw := []byte(`{
			"answers": {
				"q_true": {"probabilities": {"true": 0.85}},
				"q_false": {"probabilities": {"false": 0.20}},
				"q_float": {"noul": 0.42},
				"q_choice": {"choice": "review_pause", "probabilities": {"safe": 0.1, "review_pause": 0.9}, "confidence": 0.9}
			},
			"usage": {"total_input_tokens": 512}
		}`)
		answers, tokens, err := ParseAnswers(raw)
		if err != nil {
			t.Fatalf("ParseAnswers: %v", err)
		}
		if tokens != 512 {
			t.Fatalf("tokens = %d, want 512", tokens)
		}
		assertNoul := func(id string, want float64) {
			t.Helper()
			a, ok := answers[id]
			if !ok || a.Noul == nil || math.Abs(*a.Noul-want) > 1e-6 {
				t.Fatalf("%s: got %+v, want noul=%.2f", id, a, want)
			}
		}
		assertNoul("q_true", 0.85)
		assertNoul("q_false", 0.80)
		assertNoul("q_float", 0.42)
		qc := answers["q_choice"]
		if qc.Choice != "review_pause" || math.Abs(qc.ChoiceProb-0.9) > 1e-6 || math.Abs(qc.Confidence-0.9) > 1e-6 {
			t.Fatalf("q_choice = %+v", qc)
		}
		if qc.Noul != nil {
			t.Fatalf("expected choice-only answer to have nil Noul, got %v", *qc.Noul)
		}
	})

	t.Run("array answers with id and question_id and bool+confidence", func(t *testing.T) {
		raw := []byte(`{
			"answers": [
				{"id": "q1", "noul": true, "confidence": 0.92},
				{"question_id": "q2", "noul": false, "confidence": 0.95},
				{"question_id": "q3", "choice": "prev_tab", "confidence": 0.93},
				{"id": "q4", "noul": "no", "confidence": 0.80},
				{"id": "q5", "probabilities": {"zoom_in": 0.88, "zoom_out": 0.12}}
			]
		}`)
		answers, _, err := ParseAnswers(raw)
		if err != nil {
			t.Fatalf("ParseAnswers array: %v", err)
		}
		if answers["q1"].Noul == nil || math.Abs(*answers["q1"].Noul-0.92) > 1e-6 {
			t.Fatalf("q1 = %+v, want 0.92", answers["q1"])
		}
		if answers["q2"].Noul == nil || math.Abs(*answers["q2"].Noul-0.05) > 1e-6 {
			t.Fatalf("q2 = %+v, want 0.05", answers["q2"])
		}
		if answers["q3"].Choice != "prev_tab" || math.Abs(answers["q3"].ChoiceProb-0.93) > 1e-6 {
			t.Fatalf("q3 = %+v", answers["q3"])
		}
		if answers["q4"].Noul == nil || math.Abs(*answers["q4"].Noul-0.20) > 1e-6 {
			t.Fatalf("q4 = %+v, want 0.20", answers["q4"])
		}
		if answers["q5"].Choice != "zoom_in" || math.Abs(answers["q5"].ChoiceProb-0.88) > 1e-6 {
			t.Fatalf("q5 = %+v", answers["q5"])
		}
	})

	t.Run("flat JSON fallback shape", func(t *testing.T) {
		raw := []byte(`{"is_irreversible":0.88,"is_destructive_bulk":0.01,"risk_tier":"review_pause"}`)
		answers, _, err := ParseAnswers(raw)
		if err != nil {
			t.Fatalf("ParseAnswers flat: %v", err)
		}
		if answers["is_irreversible"].Noul == nil || math.Abs(*answers["is_irreversible"].Noul-0.88) > 1e-6 {
			t.Fatalf("is_irreversible = %+v", answers["is_irreversible"])
		}
		if answers["risk_tier"].Choice != "review_pause" || answers["risk_tier"].ChoiceProb != 1.0 {
			t.Fatalf("risk_tier = %+v", answers["risk_tier"])
		}
	})

	t.Run("empty and invalid payloads error", func(t *testing.T) {
		for _, bad := range []string{
			`{"answers":{}}`,
			`{"answers":[]}`,
			`{"answers":null}`,
			`{}`,
			`null`,
			`not-json`,
			`{"answers":{"x":{}}}`,
		} {
			if _, _, err := ParseAnswers([]byte(bad)); err == nil {
				t.Fatalf("expected error for payload %s", bad)
			}
		}
	})
}

func TestSharedWarmupDeduplicationAndRetryAfterFailure(t *testing.T) {
	var hits atomic.Int32
	var failFirst atomic.Bool
	failFirst.Store(true)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		time.Sleep(25 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"answers":{"ok":{"noul":true}}}`))
	}))
	defer srv.Close()

	// 1. Concurrent Warmup calls on one shared Client send exactly ONE HTTP POST.
	shared := NewClient(Config{
		APIKey:     "shared-key",
		Endpoint:   srv.URL,
		HTTPClient: srv.Client(),
	})

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			shared.Warmup(context.Background())
		}()
	}
	wg.Wait()
	if got := hits.Load(); got != 1 {
		t.Fatalf("concurrent shared Warmup hit server %d times, want 1", got)
	}

	// 2. Subsequent Warmup within cooldown is also deduplicated.
	shared.Warmup(context.Background())
	if got := hits.Load(); got != 1 {
		t.Fatalf("second Warmup within cooldown hit server %d times, want 1", got)
	}

	// 3. Transient network failure does not latch cooldown, so a retry succeeds.
	var attempts atomic.Int32
	flaky := NewClient(Config{
		APIKey: "flaky-key",
		HTTPClient: &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if attempts.Add(1) == 1 {
					return nil, errors.New("transient dial error")
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"answers":{"ok":{"noul":true}}}`)),
				}, nil
			}),
		},
	})
	flaky.Warmup(context.Background())
	flaky.Warmup(context.Background())
	flaky.Warmup(context.Background())
	if got := attempts.Load(); got != 2 {
		t.Fatalf("flaky Warmup attempts = %d, want 2 (1 failed + 1 succeeded, 3rd deduplicated)", got)
	}
}

func TestConcurrentEvaluateRace(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"answers": {
				"q": {"choice": "zoom_in", "probabilities": {"zoom_in": 0.95}},
				"risk": {"probabilities": {"true": 0.05}}
			},
			"usage": {"total_input_tokens": 64}
		}`))
	}))
	defer srv.Close()

	c := NewClient(Config{
		APIKey:     "race-key",
		Endpoint:   srv.URL,
		HTTPClient: srv.Client(),
	})

	questions := []byte(`{"q":{"type":"choice"},"risk":{"type":"noul"}}`)
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 25; i++ {
				blocks := []InputBlock{{Type: "text", Text: fmt.Sprintf("worker-%d call-%d \"quoted\"", id, i)}}
				if i%2 == 0 {
					blocks = append(blocks, InputBlock{Type: "image", MIMEType: "image/jpeg", Data: "AAAA"})
				}
				resp, err := c.Evaluate(context.Background(), blocks, questions, time.Second)
				if err != nil {
					t.Errorf("worker %d iter %d Evaluate error: %v", id, i, err)
					return
				}
				if resp.Answers["q"].Choice != "zoom_in" || resp.InputTokens != 64 {
					t.Errorf("worker %d iter %d unexpected resp: %+v", id, i, resp)
					return
				}
			}
		}(g)
	}
	wg.Wait()
}

func TestEvaluateOwnedBufferNoRaceOnEarlyReturn(t *testing.T) {
	var bodyWg sync.WaitGroup
	var badJSON atomic.Int32

	c := NewClient(Config{
		APIKey: "race-owned-key",
		HTTPClient: &http.Client{
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				// Simulate Go's HTTP/2 writer goroutine continuing to read req.Body
				// AFTER RoundTrip returns early (e.g. early headers or timeout).
				body := r.Body
				bodyWg.Add(1)
				go func() {
					defer bodyWg.Done()
					time.Sleep(2 * time.Millisecond)
					raw, err := io.ReadAll(body)
					if err != nil || !json.Valid(raw) {
						badJSON.Add(1)
					}
				}()
				return nil, context.DeadlineExceeded
			}),
		},
	})

	questions := []byte(`{"q":{"type":"noul"}}`)
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				_, _ = c.Evaluate(context.Background(), []InputBlock{
					{Type: "text", Text: fmt.Sprintf("worker-%d-iter-%d", id, i)},
				}, questions, time.Second)
			}
		}(g)
	}
	wg.Wait()
	bodyWg.Wait()

	if badJSON.Load() != 0 {
		t.Fatalf("saw %d corrupted request bodies after early return", badJSON.Load())
	}
}

func TestSanitizeTextSecretsAndAppendJSONStringInvalidUTF8(t *testing.T) {
	// 1. Secret redaction for JSON-quoted keys, Bearer tokens, and URL userinfo.
	dirty := `err {"api_key": "SECRET_JSON_1", "x-goog-api-key":"SECRET_JSON_2"} Authorization: Bearer SECRET_BEARER_3 https://alice:SECRET_PASS_4@example.com/v1?key=SECRET_Q_5`
	clean := SanitizeText(dirty)
	for _, secret := range []string{"SECRET_JSON_1", "SECRET_JSON_2", "SECRET_BEARER_3", "SECRET_PASS_4", "SECRET_Q_5"} {
		if strings.Contains(clean, secret) {
			t.Fatalf("SanitizeText leaked %q: %q", secret, clean)
		}
	}

	// 2. parseEndpoint rejects userinfo credentials without leaking password.
	epClient := NewClient(Config{Endpoint: "https://bob:SUPER_SECRET_PW@example.com/v1beta/decisions"})
	if epClient.Enabled() {
		t.Fatal("expected endpoint with userinfo credentials to be disabled")
	}
	if _, err := epClient.Evaluate(
		context.Background(),
		nil,
		nil,
		time.Second,
	); err == nil ||
		strings.Contains(err.Error(), "SUPER_SECRET_PW") {
		t.Fatalf("expected sanitized userinfo error, got %v", err)
	}

	// 3. Invalid UTF-8 bytes in BuildRequest are replaced with \ufffd producing valid JSON.
	c := NewClient(Config{APIKey: "k"})
	raw := c.BuildRequest([]InputBlock{
		{Type: "text", Text: "ok-\xff-\xfe-end"},
	}, []byte(`{"q":{"type":"noul"}}`))
	if !json.Valid(raw) {
		t.Fatalf("BuildRequest produced invalid JSON for invalid UTF-8: %q", string(raw))
	}
	var decoded struct {
		Input []InputBlock `json:"input"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if decoded.Input[0].Text != "ok-\ufffd-\ufffd-end" {
		t.Fatalf("got %q, want %q", decoded.Input[0].Text, "ok-\ufffd-\ufffd-end")
	}
}

func TestDecisions2DefaultsResolutionAudioVideoAndScoreParsing(t *testing.T) {
	if DefaultModel != "gemini-decision-2" {
		t.Fatalf("DefaultModel = %q, want %q", DefaultModel, "gemini-decision-2")
	}

	c := NewClient(Config{APIKey: "test-key"})
	raw := c.BuildRequest([]InputBlock{
		{Type: "image", MIMEType: "image/jpeg", Data: "FULLFRAME", Resolution: "low"},
		{Type: "image", MIMEType: "image/jpeg", Data: "CROP240"},
		{Type: "audio", Data: "UENNRw=="},
		{Type: "video", URI: "https://example.com/clip.mp4", Resolution: "low"},
	}, []byte(`{"goal_progress":{"type":"score","criteria":["No progress","Partial","Complete"]}}`))

	if !json.Valid(raw) {
		t.Fatalf("BuildRequest produced invalid JSON: %s", string(raw))
	}
	var decoded struct {
		Model string           `json:"model"`
		Input []map[string]any `json:"input"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if decoded.Model != "gemini-decision-2" {
		t.Fatalf("decoded.Model = %q, want gemini-decision-2", decoded.Model)
	}
	if len(decoded.Input) != 4 {
		t.Fatalf("len(decoded.Input) = %d, want 4", len(decoded.Input))
	}

	// Full-screen image carries resolution="low".
	if decoded.Input[0]["type"] != "image" || decoded.Input[0]["resolution"] != "low" ||
		decoded.Input[0]["data"] != "FULLFRAME" {
		t.Fatalf("unexpected low-res image block: %+v", decoded.Input[0])
	}
	// Targeted crop omits resolution when unset.
	if _, hasRes := decoded.Input[1]["resolution"]; hasRes {
		t.Fatalf("expected resolution omitted for crop block, got %+v", decoded.Input[1])
	}
	// Audio block defaults mime_type to audio/pcm.
	if decoded.Input[2]["type"] != "audio" || decoded.Input[2]["mime_type"] != "audio/pcm" ||
		decoded.Input[2]["data"] != "UENNRw==" {
		t.Fatalf("unexpected audio block: %+v", decoded.Input[2])
	}
	// Video block defaults mime_type to video/mp4, encodes uri and resolution="low".
	if decoded.Input[3]["type"] != "video" || decoded.Input[3]["mime_type"] != "video/mp4" ||
		decoded.Input[3]["uri"] != "https://example.com/clip.mp4" || decoded.Input[3]["resolution"] != "low" {
		t.Fatalf("unexpected video block: %+v", decoded.Input[3])
	}
	if _, hasData := decoded.Input[3]["data"]; hasData {
		t.Fatalf("expected uri video block to omit data field: %+v", decoded.Input[3])
	}

	// Score *float64 answer parsing (preserving unclamped rubric scores like 0.0, 1.5, 2.0).
	answers, tokens, err := ParseAnswers([]byte(`{
		"answers": {
			"goal_progress": {"score": 1.75, "probabilities": {"0": 0.05, "1": 0.15, "2": 0.80}},
			"zero_score": {"score": 0.0},
			"full_score": {"score": 2.0},
			"obstacle_visible": {"choice": "modal_or_cookie", "probabilities": {"none": 0.05, "modal_or_cookie": 0.95}}
		},
		"usage": {"total_input_tokens": 310}
	}`))
	if err != nil {
		t.Fatalf("ParseAnswers: %v", err)
	}
	if tokens != 310 {
		t.Fatalf("tokens = %d, want 310", tokens)
	}
	gp := answers["goal_progress"]
	if gp.Score == nil || math.Abs(*gp.Score-1.75) > 1e-6 {
		t.Fatalf("goal_progress.Score = %+v, want 1.75", gp)
	}
	zs := answers["zero_score"]
	if zs.Score == nil || math.Abs(*zs.Score-0.0) > 1e-6 {
		t.Fatalf("zero_score.Score = %+v, want 0.0", zs)
	}
	fs := answers["full_score"]
	if fs.Score == nil || math.Abs(*fs.Score-2.0) > 1e-6 {
		t.Fatalf("full_score.Score = %+v, want 2.0", fs)
	}
	obs := answers["obstacle_visible"]
	if obs.Score != nil {
		t.Fatalf("expected nil Score on choice-only answer, got %v", *obs.Score)
	}
	if obs.Choice != "modal_or_cookie" || math.Abs(obs.ChoiceProb-0.95) > 1e-6 {
		t.Fatalf("unexpected obstacle_visible answer: %+v", obs)
	}
}

func TestClientSetModelConcurrentAndBuildRequest(t *testing.T) {
	t.Setenv("ADK_COMPUTER_USE_DECISIONS_MODEL", "")
	c := NewClient(Config{
		APIKey: "test-key",
		Model:  "gemini-decision-2",
	})
	if got := c.Model(); got != "gemini-decision-2" {
		t.Fatalf("initial Model() = %q, want gemini-decision-2", got)
	}

	c.SetModel("gemini-decision-custom-test")
	if got := c.Model(); got != "gemini-decision-custom-test" {
		t.Fatalf("updated Model() = %q, want gemini-decision-custom-test", got)
	}
	raw := c.BuildRequest(
		[]InputBlock{{Type: "text", Text: "hi"}},
		[]byte(`{"q":{"type":"noul","instructions":"ok?"}}`),
	)
	if !strings.Contains(string(raw), `"model":"gemini-decision-custom-test"`) {
		t.Fatalf("BuildRequest did not reflect updated model: %s", string(raw))
	}

	// Empty SetModel resets to DefaultModel when env is empty.
	c.SetModel("   ")
	if got := c.Model(); got != DefaultModel {
		t.Fatalf("reset Model() = %q, want %q", got, DefaultModel)
	}

	// Concurrent SetModel + Model + BuildRequest must be race-free.
	var wg sync.WaitGroup
	models := []string{"gemini-decision-2", "test-decision-model-a", "test-decision-model-b"}
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				if id%2 == 0 {
					c.SetModel(models[(id+j)%len(models)])
				} else {
					_ = c.Model()
					_ = c.BuildRequest(warmupInputBlocks, warmupQuestionsCompact)
				}
			}
		}(i)
	}
	wg.Wait()
}

func TestClientEvaluateSingleflightCoalescesConcurrentRequests(t *testing.T) {
	var hits atomic.Int32
	gate := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		<-gate
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"answers":{"ping":{"noul":0.94}}}`))
	}))
	defer srv.Close()

	c := NewClient(Config{APIKey: "k", Endpoint: srv.URL, Timeout: 2 * time.Second})
	var (
		wg sync.WaitGroup
		r1 Response
		r2 Response
		e1 error
		e2 error
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		r1, e1 = c.Evaluate(context.Background(), warmupInputBlocks, warmupQuestionsCompact, 2*time.Second)
	}()
	go func() {
		defer wg.Done()
		r2, e2 = c.Evaluate(context.Background(), warmupInputBlocks, warmupQuestionsCompact, 2*time.Second)
	}()
	// Wait briefly so both goroutines join the same singleflight key.
	time.Sleep(40 * time.Millisecond)
	close(gate)
	wg.Wait()

	if e1 != nil || e2 != nil {
		t.Fatalf("expected both callers to succeed, got e1=%v e2=%v", e1, e2)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("expected concurrent identical Evaluate calls to coalesce into 1 HTTP request, got %d", got)
	}
	if r1.Answers["ping"].Noul == nil || *r1.Answers["ping"].Noul < 0.9 || r2.Answers["ping"].Noul == nil ||
		*r2.Answers["ping"].Noul < 0.9 {
		t.Fatalf("expected both callers to receive valid cloned answers, got r1=%+v r2=%+v", r1.Answers, r2.Answers)
	}
}

func TestVertexDecisionsEndpointAndBearerAuth(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_API_KEY", "")

	c := NewClient(Config{
		VertexProject:  "test-vertex-project",
		VertexLocation: "global",
		TokenSource:    oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "test-vertex-bearer-tok"}),
	})
	if !c.Enabled() {
		t.Fatal("expected Vertex Decisions client to be Enabled() with zero GEMINI_API_KEY")
	}
	wantEndpoint := "https://aiplatform.googleapis.com/v1/projects/test-vertex-project/locations/global/decisions"
	if c.Endpoint() != wantEndpoint {
		t.Fatalf("Endpoint() = %q, want %q", c.Endpoint(), wantEndpoint)
	}

	var gotAuth, gotAPIKey string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotAPIKey = r.Header.Get("x-goog-api-key")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"answers":{"ok":{"noul":0.92}}}`))
	}))
	defer srv.Close()

	cTest := NewClient(Config{
		VertexProject: "test-vertex-project",
		Endpoint:      srv.URL,
		TokenSource:   oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "test-vertex-bearer-tok"}),
		HTTPClient:    srv.Client(),
	})
	res, err := cTest.Evaluate(context.Background(), warmupInputBlocks, warmupQuestionsCompact, 2*time.Second)
	if err != nil {
		t.Fatalf("Evaluate(vertex): %v", err)
	}
	if gotAuth != "Bearer test-vertex-bearer-tok" || gotAPIKey != "" {
		t.Fatalf("expected Authorization Bearer and empty x-goog-api-key, got auth=%q key=%q", gotAuth, gotAPIKey)
	}
	if res.Answers["ok"].Noul == nil || *res.Answers["ok"].Noul < 0.9 {
		t.Fatalf("unexpected answers: %+v", res.Answers)
	}
}

type ctxBoundExpiringTokenSource struct {
	initCtx context.Context
	calls   atomic.Int32
}

func (s *ctxBoundExpiringTokenSource) Token() (*oauth2.Token, error) {
	if err := s.initCtx.Err(); err != nil {
		return nil, err
	}
	n := s.calls.Add(1)
	return &oauth2.Token{
		AccessToken: fmt.Sprintf("tok-%d", n),
		// Already expired so oauth2.ReuseTokenSource calls Token() again on the next request.
		Expiry: time.Now().Add(-time.Second),
	}, nil
}

func TestVertexTokenRefreshSurvivesCancelledFirstRequestContext(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_API_KEY", "")

	var gotTokens []string
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotTokens = append(gotTokens, r.Header.Get("Authorization"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"answers":{"ok":{"noul":0.95}}}`))
	}))
	defer srv.Close()

	var capturedInitCtx context.Context
	var ts *ctxBoundExpiringTokenSource
	c := NewClient(Config{
		VertexProject: "test-vertex-project",
		Endpoint:      srv.URL,
		HTTPClient:    srv.Client(),
	})
	c.defaultTokenSourceFn = func(ctx context.Context, scopes ...string) (oauth2.TokenSource, error) {
		capturedInitCtx = ctx
		ts = &ctxBoundExpiringTokenSource{initCtx: ctx}
		return ts, nil
	}

	// First request runs on a short-lived context that is cancelled immediately after return.
	req1Ctx, cancel1 := context.WithCancel(context.Background())
	if _, err := c.Evaluate(req1Ctx, warmupInputBlocks, warmupQuestionsCompact, time.Second); err != nil {
		cancel1()
		t.Fatalf("first Evaluate failed: %v", err)
	}
	cancel1()

	if capturedInitCtx == nil || capturedInitCtx.Err() != nil {
		t.Fatalf(
			"expected DefaultTokenSource to be initialized with uncancelled background ctx, got err=%v",
			capturedInitCtx.Err(),
		)
	}

	// Second request triggers token refresh (since tok-1 was expired); must succeed!
	if _, err := c.Evaluate(context.Background(), warmupInputBlocks, warmupQuestionsCompact, time.Second); err != nil {
		t.Fatalf("second Evaluate after token expiry failed: %v", err)
	}
	if ts == nil || ts.calls.Load() < 2 {
		t.Fatalf("expected token refresh to run on second request, calls=%v", ts)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(gotTokens) != 2 || gotTokens[0] != "Bearer tok-1" || gotTokens[1] != "Bearer tok-2" {
		t.Fatalf("unexpected Authorization headers across refresh: %v", gotTokens)
	}

	// ApplyAuth failure must return error in Evaluate and false in doWarmup without hitting server.
	var unauthHits atomic.Int32
	unauthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		unauthHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer unauthSrv.Close()

	badAuth := NewClient(Config{
		VertexProject: "test-vertex-project",
		Endpoint:      unauthSrv.URL,
		HTTPClient:    unauthSrv.Client(),
	})
	badAuth.defaultTokenSourceFn = func(context.Context, ...string) (oauth2.TokenSource, error) {
		return nil, errors.New("adc unavailable")
	}
	if badAuth.doWarmup(context.Background()) {
		t.Fatal("expected doWarmup to return false when ApplyAuth fails")
	}
	if _, err := badAuth.Evaluate(
		context.Background(),
		warmupInputBlocks,
		warmupQuestionsCompact,
		time.Second,
	); err == nil {
		t.Fatal("expected Evaluate to return error when ApplyAuth fails")
	}
	if unauthHits.Load() != 0 {
		t.Fatalf("expected 0 unauthenticated HTTP requests, got %d", unauthHits.Load())
	}
}

func TestSingleflightFollowerSurvivesLeaderCancellation(t *testing.T) {
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	var hits atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		select {
		case started <- struct{}{}:
		default:
		}
		select {
		case <-release:
		case <-r.Context().Done():
			http.Error(w, "cancelled", http.StatusRequestTimeout)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"answers":{"ping":{"noul":0.97}}}`))
	}))
	defer srv.Close()

	c := NewClient(Config{
		APIKey:     "sf-key",
		Endpoint:   srv.URL,
		HTTPClient: srv.Client(),
		Timeout:    2 * time.Second,
	})

	leaderCtx, cancelLeader := context.WithCancel(context.Background())
	leaderDone := make(chan error, 1)
	go func() {
		_, err := c.Evaluate(leaderCtx, warmupInputBlocks, warmupQuestionsCompact, 2*time.Second)
		leaderDone <- err
	}()

	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for leader HTTP request to start")
	}

	followerDone := make(chan struct {
		resp Response
		err  error
	}, 1)
	go func() {
		resp, err := c.Evaluate(context.Background(), warmupInputBlocks, warmupQuestionsCompact, 2*time.Second)
		followerDone <- struct {
			resp Response
			err  error
		}{resp, err}
	}()

	// Let follower join the in-flight singleflight entry, then cancel the leader.
	time.Sleep(35 * time.Millisecond)
	cancelLeader()

	select {
	case err := <-leaderDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected leader error context.Canceled, got %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for cancelled leader to return")
	}

	// Release server response: follower MUST still receive the healthy coalesced response!
	close(release)
	select {
	case out := <-followerDone:
		if out.err != nil {
			t.Fatalf("expected follower to survive leader cancellation, got err=%v", out.err)
		}
		if out.resp.Answers["ping"].Noul == nil || *out.resp.Answers["ping"].Noul < 0.9 {
			t.Fatalf("unexpected follower answers: %+v", out.resp.Answers)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for follower response")
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("expected 1 coalesced HTTP request, got %d", got)
	}
}

func TestNewClientUnifiedBackendEnvSwitching(t *testing.T) {
	t.Setenv("ADK_COMPUTER_USE_BACKEND", "")
	t.Setenv("ADK_COMPUTER_USE_PROJECT", "")
	t.Setenv("GOOGLE_GENAI_USE_VERTEXAI", "")
	t.Setenv("GOOGLE_API_KEY", "")

	// 1. Default = AI Studio when GEMINI_API_KEY is set, even with ambient GOOGLE_CLOUD_PROJECT.
	t.Setenv("GEMINI_API_KEY", "aistudio-key")
	t.Setenv("GOOGLE_CLOUD_PROJECT", "ambient-proj")
	c1 := NewClient(Config{})
	if c1.Endpoint() != DefaultEndpoint {
		t.Fatalf("default with key + ambient GCP project = %q, want AI Studio %q", c1.Endpoint(), DefaultEndpoint)
	}

	// 2. GOOGLE_GENAI_USE_VERTEXAI=true switches to Vertex AI even when GEMINI_API_KEY is present.
	t.Setenv("GOOGLE_GENAI_USE_VERTEXAI", "true")
	c2 := NewClient(Config{})
	wantV := VertexEndpoint("ambient-proj", "global")
	if c2.Endpoint() != wantV {
		t.Fatalf("GOOGLE_GENAI_USE_VERTEXAI=true endpoint = %q, want %q", c2.Endpoint(), wantV)
	}

	// 3. Explicit ADK_COMPUTER_USE_BACKEND=aistudio overrides GOOGLE_GENAI_USE_VERTEXAI=true.
	t.Setenv("ADK_COMPUTER_USE_BACKEND", "aistudio")
	c3 := NewClient(Config{})
	if c3.Endpoint() != DefaultEndpoint {
		t.Fatalf("ADK_COMPUTER_USE_BACKEND=aistudio endpoint = %q, want %q", c3.Endpoint(), DefaultEndpoint)
	}

	// 4. Explicit ADK_COMPUTER_USE_BACKEND=vertex selects Vertex AI.
	t.Setenv("GOOGLE_GENAI_USE_VERTEXAI", "")
	t.Setenv("ADK_COMPUTER_USE_BACKEND", "vertex")
	c4 := NewClient(Config{})
	if c4.Endpoint() != wantV {
		t.Fatalf("ADK_COMPUTER_USE_BACKEND=vertex endpoint = %q, want %q", c4.Endpoint(), wantV)
	}

	// 5. Vertex-only (no GEMINI_API_KEY, only GOOGLE_CLOUD_PROJECT) selects Vertex AI cleanly.
	t.Setenv("ADK_COMPUTER_USE_BACKEND", "")
	t.Setenv("GEMINI_API_KEY", "")
	c5 := NewClient(Config{})
	if c5.Endpoint() != wantV {
		t.Fatalf("Vertex-only endpoint = %q, want %q", c5.Endpoint(), wantV)
	}
}

func TestClientReconfigureSwitchesBackendAndPreservesCustomEndpoint(t *testing.T) {
	t.Setenv("ADK_COMPUTER_USE_DECISIONS_LOCATION", "")
	c := NewClient(Config{APIKey: "AIzaInitKey"})
	if !c.Enabled() || c.Endpoint() != DefaultEndpoint {
		t.Fatalf("initial client = (enabled=%v endpoint=%q), want AI Studio", c.Enabled(), c.Endpoint())
	}

	// Switch live to Vertex AI.
	c.Reconfigure(Config{VertexProject: "live-vertex-proj", VertexLocation: "eu", Model: "gemini-decision-2"})
	wantV := VertexEndpoint("live-vertex-proj", "global")
	if !c.Enabled() || c.Endpoint() != wantV {
		t.Fatalf("after Vertex Reconfigure = (enabled=%v endpoint=%q), want %q", c.Enabled(), c.Endpoint(), wantV)
	}

	// Switch live back to AI Studio.
	c.Reconfigure(Config{APIKey: "AIzaNewKey"})
	if !c.Enabled() || c.Endpoint() != DefaultEndpoint {
		t.Fatalf("after AI Studio Reconfigure = (enabled=%v endpoint=%q), want AI Studio", c.Enabled(), c.Endpoint())
	}

	// Switch to unconfigured disables client cleanly.
	c.Reconfigure(Config{})
	if c.Enabled() {
		t.Fatal("expected Reconfigure({}) to disable client")
	}

	// Custom test endpoint stays pinned on Reconfigure.
	custom := NewClient(Config{Endpoint: "http://127.0.0.1:9999/decisions", APIKey: "k"})
	custom.Reconfigure(Config{VertexProject: "other-proj", Model: "gemini-decision-custom"})
	if custom.Endpoint() != "http://127.0.0.1:9999/decisions" || custom.Model() != "gemini-decision-custom" {
		t.Fatalf("custom endpoint mutated: endpoint=%q model=%q", custom.Endpoint(), custom.Model())
	}
}

func TestClientStartedOnVertexReconfiguresAcrossBackends(t *testing.T) {
	t.Setenv("ADK_COMPUTER_USE_DECISIONS_LOCATION", "")
	t.Setenv("ADK_COMPUTER_USE_BACKEND", "")
	t.Setenv("ADK_COMPUTER_USE_PROJECT", "")
	t.Setenv("GOOGLE_GENAI_USE_VERTEXAI", "")
	t.Setenv("GOOGLE_CLOUD_PROJECT", "")
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_API_KEY", "")

	ts := oauth2.StaticTokenSource(&oauth2.Token{
		AccessToken: "vertex-tok",
		Expiry:      time.Now().Add(time.Hour),
	})

	// Starting on Vertex with no custom Endpoint must not pin hasCustomEndpoint.
	c := NewClient(Config{
		VertexProject:  "initial-vertex-proj",
		VertexLocation: "us",
		TokenSource:    ts,
	})
	wantInitial := VertexEndpoint("initial-vertex-proj", "global")
	if !c.Enabled() || c.Endpoint() != wantInitial {
		t.Fatalf("initial Vertex client = (enabled=%v endpoint=%q), want %q", c.Enabled(), c.Endpoint(), wantInitial)
	}

	// (a) Reconfigure to a different Vertex project.
	c.Reconfigure(Config{VertexProject: "second-vertex-proj", VertexLocation: "eu", Model: "gemini-decision-2"})
	wantSecond := VertexEndpoint("second-vertex-proj", "global")
	if !c.Enabled() || c.Endpoint() != wantSecond {
		t.Fatalf("after second Vertex Reconfigure = (enabled=%v endpoint=%q), want %q", c.Enabled(), c.Endpoint(), wantSecond)
	}
	reqV, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, c.Endpoint(), nil)
	if !c.ApplyAuth(reqV) || reqV.Header.Get("Authorization") != "Bearer vertex-tok" || reqV.Header.Get("x-goog-api-key") != "" {
		t.Fatalf("expected Vertex Bearer auth after project switch, got auth=%q key=%q",
			reqV.Header.Get("Authorization"), reqV.Header.Get("x-goog-api-key"))
	}

	// (b) Reconfigure to AI Studio with an API key.
	c.Reconfigure(Config{APIKey: "AIzaSwitchedFromVertex"})
	if !c.Enabled() || c.Endpoint() != DefaultEndpoint {
		t.Fatalf("after AI Studio Reconfigure = (enabled=%v endpoint=%q), want %q", c.Enabled(), c.Endpoint(), DefaultEndpoint)
	}
	reqAI, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, c.Endpoint(), nil)
	if !c.ApplyAuth(reqAI) || reqAI.Header.Get("x-goog-api-key") != "AIzaSwitchedFromVertex" || reqAI.Header.Get("Authorization") != "" {
		t.Fatalf("expected AI Studio API key auth after switch, got auth=%q key=%q",
			reqAI.Header.Get("Authorization"), reqAI.Header.Get("x-goog-api-key"))
	}

	// (c) Reconfigure to empty Config{} disables the client.
	c.Reconfigure(Config{})
	if c.Enabled() {
		t.Fatal("expected Reconfigure(Config{}) to disable client started on Vertex")
	}
	reqEmpty, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, c.Endpoint(), nil)
	if c.ApplyAuth(reqEmpty) {
		t.Fatal("expected ApplyAuth == false after Reconfigure(Config{})")
	}

	// Same invariant when Vertex was selected via environment variables.
	t.Setenv("GOOGLE_GENAI_USE_VERTEXAI", "true")
	t.Setenv("GOOGLE_CLOUD_PROJECT", "env-vertex-proj")
	envClient := NewClient(Config{})
	if !envClient.Enabled() || envClient.Endpoint() != VertexEndpoint("env-vertex-proj", "global") {
		t.Fatalf("env Vertex client = (enabled=%v endpoint=%q)", envClient.Enabled(), envClient.Endpoint())
	}
	envClient.Reconfigure(Config{APIKey: "AIzaEnvSwitch"})
	if !envClient.Enabled() || envClient.Endpoint() != DefaultEndpoint {
		t.Fatalf("env Vertex -> AI Studio Reconfigure = (enabled=%v endpoint=%q)", envClient.Enabled(), envClient.Endpoint())
	}
	envClient.Reconfigure(Config{})
	if envClient.Enabled() {
		t.Fatal("expected Reconfigure(Config{}) to disable env-initialized Vertex client")
	}
}

func TestVertexDecisionsLocationIsolation(t *testing.T) {
	t.Setenv("ADK_COMPUTER_USE_DECISIONS_LOCATION", "")
	wantGlobal := VertexEndpoint("test-vertex-project", "global")

	for _, multiRegion := range []string{"us", "eu", "US", "EU"} {
		c := NewClient(Config{
			VertexProject:  "test-vertex-project",
			VertexLocation: multiRegion,
		})
		if c.Endpoint() != wantGlobal {
			t.Fatalf("VertexLocation=%q endpoint = %q, want global %q", multiRegion, c.Endpoint(), wantGlobal)
		}
	}

	// Explicit ADK_COMPUTER_USE_DECISIONS_LOCATION overrides global when set.
	t.Setenv("ADK_COMPUTER_USE_DECISIONS_LOCATION", "us-central1")
	cOverride := NewClient(Config{
		VertexProject:  "test-vertex-project",
		VertexLocation: "us",
	})
	wantOverride := VertexEndpoint("test-vertex-project", "us-central1")
	if cOverride.Endpoint() != wantOverride {
		t.Fatalf(
			"explicit ADK_COMPUTER_USE_DECISIONS_LOCATION endpoint = %q, want %q",
			cOverride.Endpoint(),
			wantOverride,
		)
	}
}

func TestHardeningCheckRedirectStripsAPIKeyCrossHost(t *testing.T) {
	t.Parallel()
	var gotKey atomic.Value
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotKey.Store(r.Header.Get("x-goog-api-key"))
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()

	// Redirect from 127.0.0.1:<portA> to localhost:<portB> (different Host).
	targetURL := strings.Replace(target.URL, "127.0.0.1", "localhost", 1)
	redir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, targetURL, http.StatusFound)
	}))
	defer redir.Close()

	hc := NewHTTP2Client(2 * time.Second)
	req, err := http.NewRequest(http.MethodGet, redir.URL, nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("x-goog-api-key", "secret-api-key-123") //gitleaks:allow
	resp, err := hc.Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	_ = resp.Body.Close()

	if leaked, _ := gotKey.Load().(string); leaked != "" {
		t.Fatalf("expected x-goog-api-key stripped on cross-host redirect, got %q", leaked)
	}
}

type blockingTokenSource struct {
	unblock chan struct{}
}

func (b *blockingTokenSource) Token() (*oauth2.Token, error) {
	<-b.unblock
	return &oauth2.Token{AccessToken: "late-token"}, nil
}

func TestHardeningApplyAuthRespectsContextOnDiscoveryAndToken(t *testing.T) {
	t.Parallel()

	// 1. Slow discovery must not block past ctx deadline or hold tokenMu.
	unblockDisc := make(chan struct{})
	defer close(unblockDisc)
	cDisc := NewClient(Config{
		VertexProject: "test-proj",
		Endpoint:      "https://example.com",
	})
	cDisc.defaultTokenSourceFn = func(_ context.Context, _ ...string) (oauth2.TokenSource, error) {
		<-unblockDisc
		return oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "slow"}), nil
	}
	ctx1, cancel1 := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel1()
	req1, _ := http.NewRequestWithContext(ctx1, http.MethodPost, "https://example.com", nil)
	t0 := time.Now()
	if cDisc.ApplyAuth(req1) {
		t.Fatal("expected ApplyAuth to return false when discovery exceeds ctx deadline")
	}
	if time.Since(t0) > 500*time.Millisecond {
		t.Fatalf("ApplyAuth blocked too long on discovery: %v", time.Since(t0))
	}

	// Verify tokenMu is NOT held by the stalled discovery goroutine.
	muAcquired := make(chan struct{})
	go func() {
		cDisc.tokenMu.Lock()
		_ = cDisc.tokenSource
		cDisc.tokenMu.Unlock()
		close(muAcquired)
	}()
	select {
	case <-muAcquired:
	case <-time.After(100 * time.Millisecond):
		t.Fatal("tokenMu remained locked during stalled token discovery")
	}

	// 2. Slow ts.Token() must respect req.Context().Done().
	unblockTok := make(chan struct{})
	defer close(unblockTok)
	cTok := NewClient(Config{
		VertexProject: "test-proj",
		Endpoint:      "https://example.com",
		TokenSource:   &blockingTokenSource{unblock: unblockTok},
	})
	ctx2, cancel2 := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel2()
	req2, _ := http.NewRequestWithContext(ctx2, http.MethodPost, "https://example.com", nil)
	t1 := time.Now()
	if cTok.ApplyAuth(req2) {
		t.Fatal("expected ApplyAuth to return false when ts.Token() exceeds ctx deadline")
	}
	if time.Since(t1) > 500*time.Millisecond {
		t.Fatalf("ApplyAuth blocked too long on ts.Token(): %v", time.Since(t1))
	}
}

func TestHardeningSingleflightShortLeaderDoesNotPoisonLongFollower(t *testing.T) {
	t.Parallel()
	var reqCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqCount.Add(1)
		time.Sleep(150 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"answers":{"ok":{"noul":0.91}}}`))
	}))
	defer srv.Close()

	c := NewClient(Config{
		APIKey:     "test-key",
		Endpoint:   srv.URL,
		HTTPClient: srv.Client(),
	})

	leaderDone := make(chan error, 1)
	go func() {
		_, err := c.Evaluate(context.Background(), warmupInputBlocks, warmupQuestionsCompact, 50*time.Millisecond)
		leaderDone <- err
	}()

	// Wait briefly so leader starts the shared flight before follower joins.
	time.Sleep(15 * time.Millisecond)
	followerResp, followerErr := c.Evaluate(
		context.Background(),
		warmupInputBlocks,
		warmupQuestionsCompact,
		time.Second,
	)
	leaderErr := <-leaderDone

	if !errors.Is(leaderErr, context.DeadlineExceeded) {
		t.Fatalf("expected leader DeadlineExceeded, got %v", leaderErr)
	}
	if followerErr != nil {
		t.Fatalf("expected follower to succeed without timeout poisoning, got %v", followerErr)
	}
	if followerResp.Answers["ok"].Noul == nil || *followerResp.Answers["ok"].Noul < 0.9 {
		t.Fatalf("unexpected follower response: %+v", followerResp)
	}
	if got := reqCount.Load(); got != 1 {
		t.Fatalf("expected 1 coalesced HTTP request, got %d", got)
	}
}

type countingBlockingTokenSource struct {
	unblock <-chan struct{}
	calls   atomic.Int32
}

func (s *countingBlockingTokenSource) Token() (*oauth2.Token, error) {
	s.calls.Add(1)
	<-s.unblock
	return &oauth2.Token{
		AccessToken: "sf-token-ok",
		Expiry:      time.Now().Add(time.Hour),
	}, nil
}

func TestVertexAuthSingleFlightPreventsGoroutinePileup(t *testing.T) {
	t.Parallel()

	// 1. Hanging ADC discovery: repeated timed-out callers must share 1 single-flight goroutine.
	unblockDisc := make(chan struct{})
	var discCalls atomic.Int32
	cDisc := NewClient(Config{
		VertexProject: "test-proj",
		Endpoint:      "https://example.com",
	})
	cDisc.defaultTokenSourceFn = func(context.Context, ...string) (oauth2.TokenSource, error) {
		discCalls.Add(1)
		<-unblockDisc
		return oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "disc-tok-1"}), nil
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
			defer cancel()
			req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "https://example.com", nil)
			if cDisc.ApplyAuth(req) {
				t.Errorf("expected ApplyAuth to return false while discovery is stalled")
			}
		}()
	}
	wg.Wait()
	// A subsequent timed-out caller while discovery is STILL hanging must also reuse the single flight.
	ctxExtra, cancelExtra := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancelExtra()
	reqExtra, _ := http.NewRequestWithContext(ctxExtra, http.MethodPost, "https://example.com", nil)
	if cDisc.ApplyAuth(reqExtra) {
		t.Fatal("expected extra ApplyAuth to return false while discovery is still stalled")
	}
	if got := discCalls.Load(); got != 1 {
		t.Fatalf("expected single-flight ADC discovery to invoke defaultTokenSourceFn once, got %d", got)
	}
	close(unblockDisc)
	reqOK, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, "https://example.com", nil)
	if !cDisc.ApplyAuth(reqOK) || reqOK.Header.Get("Authorization") != "Bearer disc-tok-1" {
		t.Fatalf("expected ApplyAuth to succeed after discovery unblocks, auth=%q", reqOK.Header.Get("Authorization"))
	}

	// 2. Hanging ts.Token() refresh: repeated timed-out callers must share 1 single-flight goroutine.
	unblockTok := make(chan struct{})
	ts := &countingBlockingTokenSource{unblock: unblockTok}
	cTok := NewClient(Config{
		VertexProject: "test-proj",
		Endpoint:      "https://example.com",
		TokenSource:   ts,
	})
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
			defer cancel()
			req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "https://example.com", nil)
			if cTok.ApplyAuth(req) {
				t.Errorf("expected ApplyAuth to return false while ts.Token() is stalled")
			}
		}()
	}
	wg.Wait()
	ctxExtra2, cancelExtra2 := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancelExtra2()
	reqExtra2, _ := http.NewRequestWithContext(ctxExtra2, http.MethodPost, "https://example.com", nil)
	if cTok.ApplyAuth(reqExtra2) {
		t.Fatal("expected extra ApplyAuth to return false while ts.Token() is still stalled")
	}
	if got := ts.calls.Load(); got != 1 {
		t.Fatalf("expected single-flight ts.Token() refresh to run once, got %d", got)
	}
	close(unblockTok)
	reqOK2, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, "https://example.com", nil)
	if !cTok.ApplyAuth(reqOK2) || reqOK2.Header.Get("Authorization") != "Bearer sf-token-ok" {
		t.Fatalf("expected ApplyAuth to succeed after ts.Token() unblocks, auth=%q", reqOK2.Header.Get("Authorization"))
	}
}

func TestNewHTTP2ClientHealthPingAndIdleKeepAlive(t *testing.T) {
	t.Parallel()

	hc := NewHTTP2Client(0)
	tr, ok := hc.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("expected *http.Transport, got %T", hc.Transport)
	}
	const autoMuteWindow = 180 * time.Second
	if tr.IdleConnTimeout <= autoMuteWindow {
		t.Fatalf("IdleConnTimeout = %v, want > %v auto-mute window", tr.IdleConnTimeout, autoMuteWindow)
	}
	if tr.HTTP2 == nil {
		t.Fatal("expected Transport.HTTP2 health check config to be non-nil")
	}
	if tr.HTTP2.SendPingTimeout <= 0 || tr.HTTP2.PingTimeout <= 0 {
		t.Fatalf("expected positive SendPingTimeout and PingTimeout, got %+v", tr.HTTP2)
	}
	if tr.HTTP2.PingTimeout >= tr.HTTP2.SendPingTimeout {
		t.Fatalf("expected PingTimeout (%v) < SendPingTimeout (%v)", tr.HTTP2.PingTimeout, tr.HTTP2.SendPingTimeout)
	}

	// Verify transport works end-to-end over TLS HTTP/2 and emits zero calls while idle.
	var calls atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.ProtoMajor != 2 {
			t.Errorf("expected HTTP/2 request, got %s", r.Proto)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"answers":{"ok":{"noul":true,"confidence":0.99}}}`))
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()

	srvTr, ok := srv.Client().Transport.(*http.Transport)
	if !ok {
		t.Fatalf("expected test server *http.Transport, got %T", srv.Client().Transport)
	}
	tr.TLSClientConfig = srvTr.TLSClientConfig.Clone()

	client := NewClient(Config{
		APIKey:     "test-key",
		Endpoint:   srv.URL,
		HTTPClient: hc,
	})
	if got := calls.Load(); got != 0 {
		t.Fatalf("expected zero Decisions API calls while idle, got %d", got)
	}
	resp, err := client.Evaluate(context.Background(), warmupInputBlocks, warmupQuestionsCompact, time.Second)
	if err != nil {
		t.Fatalf("HTTP/2 Evaluate failed: %v", err)
	}
	if ans, ok := resp.Answers["ok"]; !ok || ans.Noul == nil || *ans.Noul < 0.9 {
		t.Fatalf("unexpected Evaluate response over HTTP/2: %+v", resp)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("expected 1 Decisions API call, got %d", got)
	}

	// Vertex AI Decisions client must remain on global even if Live runs on us/eu.
	vc := NewClient(Config{
		VertexProject:  "demo-proj",
		VertexLocation: "us",
	})
	wantVertexURL := VertexEndpoint("demo-proj", "global")
	if got := vc.Endpoint(); got != wantVertexURL {
		t.Fatalf("Vertex Decisions Endpoint() = %q, want %q", got, wantVertexURL)
	}
}
