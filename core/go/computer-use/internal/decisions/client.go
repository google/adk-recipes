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

// Package decisions provides a shared, pooled HTTP/2 client for the Google AI
// Studio Decisions API (https://generativelanguage.googleapis.com/v1beta/decisions).
//
// A single Client can be shared concurrently across subsystems (such as safety
// probing and quick-action routing) so they reuse one HTTP/2 keep-alive
// connection pool, one deduplicated TLS warmup, one pooled JSON buffer/escaper,
// and one response parser.
package decisions

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
)

const (
	// DefaultEndpoint is the public Google AI Studio Decisions API endpoint.
	DefaultEndpoint = "https://generativelanguage.googleapis.com/v1beta/decisions"

	// DefaultVertexLocation is the default Vertex AI location for Decisions API calls.
	DefaultVertexLocation = "global"

	vertexCloudPlatformScope = "https://www.googleapis.com/auth/cloud-platform"

	// DefaultModel is the default Google AI Studio Decisions API classification model.
	DefaultModel = "gemini-decision-2"

	// DefaultTimeout is used when no timeout is configured on Client or Evaluate.
	DefaultTimeout = 1800 * time.Millisecond

	warmupTimeout    = 3 * time.Second
	warmupCooldown   = 30 * time.Second
	maxResponseBody  = 1 << 20
	maxErrorBodySize = 512
	maxBufPoolCap    = 256 * 1024
	jsonHexDigits    = "0123456789abcdef"
)

var (
	warmupInputBlocks      = []InputBlock{{Type: "text", Text: "ok"}}
	warmupQuestionsCompact = []byte(`{"ok":{"type":"noul","instructions":"Is this ok?"}}`)

	reQueryString   = regexp.MustCompile(`\?[^\s"'<>]*`)
	reUserInfo      = regexp.MustCompile(`://[^\s/@"'<>]+@`)
	reBearer        = regexp.MustCompile(`(?i)\b(bearer)\s+[^\s"',;}\]]+`)
	reJSONQuotedKey = regexp.MustCompile(
		`(?i)(["'](?:x-goog-api-key|api[_-]?key|authorization|key)["']\s*[:=]\s*)(?:"[^"]*"|'[^']*'|[^\s&"',;}\]]+)`,
	)
	reKeyParam = regexp.MustCompile(`(?i)\b(x-goog-api-key|api[_-]?key|authorization|key)\s*[:=]\s*[^\s&"',;}\]]+`)
)

// InputBlock is a single text or multimodal (image/audio/video) block in a Decisions API request.
type InputBlock struct {
	Type       string `json:"type"`
	Text       string `json:"text,omitempty"`
	MIMEType   string `json:"mime_type,omitempty"`
	Data       string `json:"data,omitempty"`
	URI        string `json:"uri,omitempty"`
	Resolution string `json:"resolution,omitempty"`
}

// Answer is a normalized answer for one question ID in a Decisions API response.
type Answer struct {
	Noul       *float64
	Score      *float64
	Choice     string
	ChoiceProb float64
	Probs      map[string]float64
	Confidence float64
}

// Response captures the parsed outcome and metadata of a Decisions API Evaluate call.
type Response struct {
	Answers     map[string]Answer
	LatencyMs   float64
	InputTokens int
}

// HTTPError is returned by Evaluate when the Decisions API responds with a
// non-200 HTTP status code. Body is always sanitized and length-capped.
type HTTPError struct {
	StatusCode int
	Body       string
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("Decisions API HTTP %d", e.StatusCode)
}

type sanitizedError struct {
	msg      string
	sentinel error
}

func (e *sanitizedError) Error() string { return e.msg }
func (e *sanitizedError) Unwrap() error { return e.sentinel }

// VertexEndpoint returns the Vertex AI Decisions API endpoint for project and
// location (defaulting location to "global"). Multi-region us/eu endpoints use
// the regionalized rep host per Vertex AI Decisions API docs.
func VertexEndpoint(project, location string) string {
	loc := strings.TrimSpace(location)
	if loc == "" {
		loc = DefaultVertexLocation
	}
	host := "aiplatform.googleapis.com"
	switch strings.ToLower(loc) {
	case "us", "eu":
		host = fmt.Sprintf("aiplatform.%s.rep.googleapis.com", strings.ToLower(loc))
	}
	return fmt.Sprintf("https://%s/v1/projects/%s/locations/%s/decisions",
		host, url.PathEscape(strings.TrimSpace(project)), url.PathEscape(loc))
}

// Config configures a Decisions API Client (Vertex AI or Google AI Studio).
type Config struct {
	APIKey         string
	VertexProject  string
	VertexLocation string
	TokenSource    oauth2.TokenSource
	Model          string
	Endpoint       string
	Timeout        time.Duration
	HTTPClient     *http.Client
}

// Client manages HTTP/2 keep-alive transport, pooled zero-alloc JSON request
// encoding, deduplicated warmup, and response parsing for the Decisions API
// (Vertex AI global or Google AI Studio). Safe for concurrent use.
type Client struct {
	apiKey               string
	vertexProject        string
	tokenMu              sync.Mutex
	tokenSource          oauth2.TokenSource
	cachedToken          *oauth2.Token
	tokenDiscovery       *tokenDiscoveryCall
	tokenFetch           *tokenFetchCall
	defaultTokenSourceFn func(ctx context.Context, scopes ...string) (oauth2.TokenSource, error)
	modelMu              sync.RWMutex
	model                string
	endpoint             string
	hasCustomEndpoint    bool
	urlErr               error
	timeout              time.Duration
	httpClient           *http.Client
	hedgeHTTPClient      *http.Client
	bufPool              sync.Pool

	warmupMu   sync.Mutex
	warming    chan struct{}
	lastWarmed time.Time

	cacheMu  sync.Mutex
	inflight map[[32]byte]*inflightDecision
}

type tokenDiscoveryCall struct {
	done chan struct{}
	ts   oauth2.TokenSource
}

type tokenFetchCall struct {
	done chan struct{}
	tok  *oauth2.Token
	err  error
}

type inflightDecision struct {
	done    chan struct{}
	cancel  context.CancelFunc
	waiters int
	resp    Response
	err     error
}

func cloneAnswers(src map[string]Answer) map[string]Answer {
	if len(src) == 0 {
		return nil
	}
	dst := make(map[string]Answer, len(src))
	for k, v := range src {
		if len(v.Probs) > 0 {
			cp := make(map[string]float64, len(v.Probs))
			for pk, pv := range v.Probs {
				cp[pk] = pv
			}
			v.Probs = cp
		}
		dst[k] = v
	}
	return dst
}

// NewHTTP2Client creates a tuned HTTP/2 keep-alive net/http.Client suitable
// for low-latency Google AI Studio API calls.
func NewHTTP2Client(timeout time.Duration) *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			ForceAttemptHTTP2:   true,
			MaxIdleConns:        16,
			MaxIdleConnsPerHost: 8,
			MaxConnsPerHost:     16,
			// Keep idle connections warm past the 180s auto-mute window.
			IdleConnTimeout:   210 * time.Second,
			DisableKeepAlives: false,
			ReadBufferSize:    32 << 10,
			WriteBufferSize:   32 << 10,
			// Detect and prune half-open HTTP/2 streams without triggering upstream HTTP/2 proxy
			// GOAWAY ENHANCE_YOUR_CALM from aggressive 2s idle PINGs.
			HTTP2: &http.HTTP2Config{
				SendPingTimeout: 25 * time.Second,
				PingTimeout:     3 * time.Second,
			},
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("stopped after 10 redirects")
			}
			if len(via) > 0 && req.URL != nil {
				prev := via[len(via)-1]
				orig := via[0]
				if (prev.URL != nil && !strings.EqualFold(req.URL.Host, prev.URL.Host)) ||
					(orig.URL != nil && !strings.EqualFold(req.URL.Host, orig.URL.Host)) {
					req.Header.Del("x-goog-api-key")
					req.Header.Del("Authorization")
				}
			}
			return nil
		},
		Timeout: timeout,
	}
}

func envUseVertexAI() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("GOOGLE_GENAI_USE_VERTEXAI"))) {
	case "1", "true", "yes":
		return true
	default:
		return false
	}
}

// defaultVertexBackend can be set to "1" at link time via -ldflags
// ("-X .../internal/decisions.defaultVertexBackend=1") to prefer Vertex AI over
// an ambient GEMINI_API_KEY whenever GOOGLE_CLOUD_PROJECT is configured.
var defaultVertexBackend string

func defaultVertexBackendEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(defaultVertexBackend)) {
	case "1", "true", "on", "yes":
		return true
	default:
		return false
	}
}

// NewClient constructs a Decisions API Client. When VertexProject is set (or
// Vertex AI is selected via ADK_COMPUTER_USE_BACKEND=vertex,
// GOOGLE_GENAI_USE_VERTEXAI=true, ADK_COMPUTER_USE_PROJECT, or GOOGLE_CLOUD_PROJECT
// with no API key) and no custom Endpoint is provided, requests target Vertex AI
// (https://aiplatform.googleapis.com/v1/projects/{project}/locations/{loc}/decisions)
// authenticated with Google Application Default Credentials (or cfg.TokenSource).
// Otherwise it defaults to Google AI Studio with GEMINI_API_KEY / GOOGLE_API_KEY.
func NewClient(cfg Config) *Client {
	vertexProject := strings.TrimSpace(cfg.VertexProject)
	explicitAPIKey := strings.TrimSpace(cfg.APIKey)
	apiKey := firstNonEmpty(explicitAPIKey, os.Getenv("GEMINI_API_KEY"), os.Getenv("GOOGLE_API_KEY"))
	model := firstNonEmpty(cfg.Model, os.Getenv("ADK_COMPUTER_USE_DECISIONS_MODEL"), DefaultModel)
	rawEndpoint := strings.TrimSpace(cfg.Endpoint)

	if rawEndpoint == "" && vertexProject == "" && explicitAPIKey == "" {
		backend := strings.ToLower(strings.TrimSpace(os.Getenv("ADK_COMPUTER_USE_BACKEND")))
		explicitProj := strings.TrimSpace(os.Getenv("ADK_COMPUTER_USE_PROJECT"))
		cloudProj := strings.TrimSpace(os.Getenv("GOOGLE_CLOUD_PROJECT"))
		switch backend {
		case "aistudio":
			// Stay on Google AI Studio.
		case "vertex":
			vertexProject = firstNonEmpty(explicitProj, cloudProj)
		default:
			if envUseVertexAI() || explicitProj != "" || (defaultVertexBackendEnabled() && cloudProj != "") {
				vertexProject = firstNonEmpty(explicitProj, cloudProj)
			} else if apiKey == "" && cloudProj != "" {
				vertexProject = cloudProj
			}
		}
	}
	if rawEndpoint == "" && vertexProject != "" {
		decLoc := strings.TrimSpace(os.Getenv("ADK_COMPUTER_USE_DECISIONS_LOCATION"))
		if decLoc == "" {
			vLoc := strings.TrimSpace(cfg.VertexLocation)
			// Multi-region Live/Transcribe locations ("us"/"eu") do NOT serve
			// gemini-decision-2; stay on "global" unless explicitly overridden.
			if vLoc != "" && !strings.EqualFold(vLoc, "us") && !strings.EqualFold(vLoc, "eu") {
				decLoc = vLoc
			} else {
				decLoc = DefaultVertexLocation
			}
		}
		rawEndpoint = VertexEndpoint(vertexProject, decLoc)
	}
	endpoint, hasCustom, urlErr := parseEndpoint(rawEndpoint)

	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	httpClient := cfg.HTTPClient
	var hedgeHTTPClient *http.Client
	if httpClient == nil {
		// Leave Client.Timeout unset so per-call context deadlines (e.g. 800ms
		// routing, 1800ms safety probing, 3s warmup) govern shared streams.
		httpClient = NewHTTP2Client(0)
		// Independent 2nd HTTP/2 transport for EvaluateWithHedge's hedge leg so
		// TCP/TLS HOL blocking on socket 1 never stalls both legs simultaneously.
		hedgeHTTPClient = NewHTTP2Client(0)
	} else {
		hedgeHTTPClient = httpClient
	}

	return &Client{
		apiKey:            apiKey,
		vertexProject:     vertexProject,
		tokenSource:       cfg.TokenSource,
		model:             model,
		endpoint:          endpoint,
		hasCustomEndpoint: hasCustom,
		urlErr:            urlErr,
		timeout:           timeout,
		httpClient:        httpClient,
		hedgeHTTPClient:   hedgeHTTPClient,
		bufPool: sync.Pool{
			New: func() any {
				return bytes.NewBuffer(make([]byte, 0, 4096))
			},
		},
	}
}

// Enabled reports whether the client has a valid endpoint and either a Vertex AI
// project, a Google AI Studio API key, or a custom Decisions endpoint.
func (c *Client) Enabled() bool {
	if c == nil {
		return false
	}
	c.modelMu.RLock()
	ok := c.urlErr == nil && (c.hasCustomEndpoint || c.vertexProject != "" || c.apiKey != "")
	c.modelMu.RUnlock()
	return ok
}

// Endpoint returns the resolved Decisions API endpoint URL.
func (c *Client) Endpoint() string {
	if c == nil {
		return DefaultEndpoint
	}
	c.modelMu.RLock()
	ep := c.endpoint
	c.modelMu.RUnlock()
	return ep
}

// Model returns the resolved Decisions API model identifier.
func (c *Client) Model() string {
	if c == nil {
		return DefaultModel
	}
	c.modelMu.RLock()
	m := c.model
	c.modelMu.RUnlock()
	return m
}

// SetModel atomically updates the Decisions API model used for subsequent requests.
// Passing an empty string resets to ADK_COMPUTER_USE_DECISIONS_MODEL or DefaultModel.
func (c *Client) SetModel(model string) {
	if c == nil {
		return
	}
	resolved := firstNonEmpty(model, os.Getenv("ADK_COMPUTER_USE_DECISIONS_MODEL"), DefaultModel)
	c.modelMu.Lock()
	c.model = resolved
	c.modelMu.Unlock()
}

// Reconfigure atomically updates the Decisions API client's backend credentials,
// endpoint, and model so Settings changes take effect without restarting the
// server. Clients pinned to a custom Endpoint (e.g. test mocks) keep their
// custom Endpoint intact and only update the model name.
func (c *Client) Reconfigure(cfg Config) {
	if c == nil {
		return
	}
	resolvedModel := firstNonEmpty(cfg.Model, os.Getenv("ADK_COMPUTER_USE_DECISIONS_MODEL"), DefaultModel)

	c.modelMu.Lock()
	if c.hasCustomEndpoint {
		c.model = resolvedModel
		c.modelMu.Unlock()
		return
	}
	vertexProject := strings.TrimSpace(cfg.VertexProject)
	apiKey := strings.TrimSpace(cfg.APIKey)
	rawEndpoint := ""
	if vertexProject != "" {
		decLoc := strings.TrimSpace(os.Getenv("ADK_COMPUTER_USE_DECISIONS_LOCATION"))
		if decLoc == "" {
			vLoc := strings.TrimSpace(cfg.VertexLocation)
			if vLoc != "" && !strings.EqualFold(vLoc, "us") && !strings.EqualFold(vLoc, "eu") {
				decLoc = vLoc
			} else {
				decLoc = DefaultVertexLocation
			}
		}
		rawEndpoint = VertexEndpoint(vertexProject, decLoc)
	}
	endpoint, _, urlErr := parseEndpoint(rawEndpoint)
	changed := c.endpoint != endpoint || c.vertexProject != vertexProject || c.apiKey != apiKey
	c.model = resolvedModel
	c.vertexProject = vertexProject
	c.apiKey = apiKey
	c.endpoint = endpoint
	c.urlErr = urlErr
	c.modelMu.Unlock()

	if changed {
		c.tokenMu.Lock()
		c.cachedToken = nil
		c.tokenMu.Unlock()

		c.warmupMu.Lock()
		c.lastWarmed = time.Time{}
		c.warmupMu.Unlock()
	}
}

// HTTPClient returns the client's underlying HTTP/2 net/http.Client so
// companion Google AI Studio fallbacks can share the same connection pool.
func (c *Client) HTTPClient() *http.Client {
	if c == nil {
		return nil
	}
	return c.httpClient
}

func (c *Client) vertexTokenSource(ctx context.Context) oauth2.TokenSource {
	c.tokenMu.Lock()
	if c.tokenSource != nil {
		ts := c.tokenSource
		c.tokenMu.Unlock()
		return ts
	}
	if ctx.Err() != nil {
		c.tokenMu.Unlock()
		return nil
	}
	call := c.tokenDiscovery
	if call == nil {
		fn := c.defaultTokenSourceFn
		if fn == nil {
			fn = google.DefaultTokenSource
		}
		call = &tokenDiscoveryCall{done: make(chan struct{})}
		c.tokenDiscovery = call
		// Discover ADC single-flight outside tokenMu with context.Background() so
		// the cached TokenSource is never bound to a short-lived request context
		// and hanging metadata servers never pile up unbounded goroutines.
		go func() {
			found, err := fn(context.Background(), vertexCloudPlatformScope)
			var wrapped oauth2.TokenSource
			if err == nil && found != nil {
				wrapped = oauth2.ReuseTokenSource(nil, found)
			}
			c.tokenMu.Lock()
			if wrapped != nil && c.tokenSource == nil {
				c.tokenSource = wrapped
			}
			call.ts = c.tokenSource
			if c.tokenDiscovery == call {
				c.tokenDiscovery = nil
			}
			c.tokenMu.Unlock()
			close(call.done)
		}()
	}
	c.tokenMu.Unlock()

	select {
	case <-call.done:
		return call.ts
	case <-ctx.Done():
		return nil
	}
}

func (c *Client) vertexAccessToken(ctx context.Context, ts oauth2.TokenSource) (string, bool) {
	if ctx.Err() != nil {
		return "", false
	}
	now := time.Now()
	c.tokenMu.Lock()
	// Zero-goroutine fast path when a valid cached OAuth2 token is warm.
	if c.cachedToken != nil && strings.TrimSpace(c.cachedToken.AccessToken) != "" {
		exp := c.cachedToken.Expiry
		if exp.IsZero() || exp.After(now.Add(2*time.Minute)) {
			tokStr := c.cachedToken.AccessToken
			// Kick off non-blocking background refresh when <5m remain.
			if !exp.IsZero() && exp.Before(now.Add(5*time.Minute)) && c.tokenFetch == nil {
				c.startTokenFetchLocked(ts)
			}
			c.tokenMu.Unlock()
			return tokStr, true
		}
	}
	call := c.tokenFetch
	if call == nil {
		call = c.startTokenFetchLocked(ts)
	}
	c.tokenMu.Unlock()

	select {
	case <-call.done:
		if call.err != nil || call.tok == nil || strings.TrimSpace(call.tok.AccessToken) == "" {
			return "", false
		}
		return call.tok.AccessToken, true
	case <-ctx.Done():
		return "", false
	}
}

func (c *Client) startTokenFetchLocked(ts oauth2.TokenSource) *tokenFetchCall {
	call := &tokenFetchCall{done: make(chan struct{})}
	c.tokenFetch = call
	// Single-flight ts.Token() refresh so a hanging metadata server cannot
	// pile up unbounded goroutines across timed-out Decisions calls.
	go func() {
		tok, err := ts.Token()
		call.tok = tok
		call.err = err
		c.tokenMu.Lock()
		if err == nil && tok != nil && strings.TrimSpace(tok.AccessToken) != "" {
			c.cachedToken = tok
		}
		if c.tokenFetch == call {
			c.tokenFetch = nil
		}
		c.tokenMu.Unlock()
		close(call.done)
	}()
	return call
}

// ApplyAuth attaches OAuth2 Bearer authentication for Vertex AI clients or the
// x-goog-api-key header for Google AI Studio clients, along with standard
// client metadata headers, reporting whether auth was attached.
func (c *Client) ApplyAuth(req *http.Request) bool {
	if c == nil || req == nil {
		return false
	}
	c.modelMu.RLock()
	vertexProject := c.vertexProject
	apiKey := c.apiKey
	c.modelMu.RUnlock()
	if vertexProject != "" {
		ctx := req.Context()
		ts := c.vertexTokenSource(ctx)
		if ts == nil {
			return false
		}
		accessTok, ok := c.vertexAccessToken(ctx, ts)
		if !ok {
			return false
		}
		req.Header.Set("Authorization", "Bearer "+accessTok)
		MergeVertexPriorityHeaders(req.Header, true)
		ApplyClientHeaders(req.Header, req.URL)
		return true
	}
	if apiKey == "" {
		return false
	}
	req.Header.Set("x-goog-api-key", apiKey)
	ApplyClientHeaders(req.Header, req.URL)
	return true
}

// Warmup opens the Google AI Studio Decisions API HTTP/2 TLS keep-alive stream
// off the critical path. Concurrent and recent calls on a shared Client are
// deduplicated so safety probing and quick-action routing warm one stream.
func (c *Client) Warmup(ctx context.Context) {
	if !c.Enabled() {
		return
	}

	c.warmupMu.Lock()
	if !c.lastWarmed.IsZero() && time.Since(c.lastWarmed) < warmupCooldown {
		c.warmupMu.Unlock()
		return
	}
	if ch := c.warming; ch != nil {
		c.warmupMu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
		}
		return
	}
	ch := make(chan struct{})
	c.warming = ch
	c.warmupMu.Unlock()

	warmed := c.doWarmup(ctx)

	c.warmupMu.Lock()
	if warmed {
		c.lastWarmed = time.Now()
	}
	c.warming = nil
	close(ch)
	c.warmupMu.Unlock()
}

func (c *Client) doWarmup(ctx context.Context) bool {
	wctx, cancel := context.WithTimeout(ctx, warmupTimeout)
	defer cancel()

	// Copy out of the pooled buffer before http.Client.Do so HTTP/2's async
	// writer goroutine can never race with bufPool reuse on timeout/early headers.
	payload := c.BuildRequest(warmupInputBlocks, warmupQuestionsCompact)

	endpoint := c.Endpoint()
	req, err := http.NewRequestWithContext(wctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return false
	}
	req.Header.Set("Content-Type", "application/json")
	if !c.ApplyAuth(req) {
		return false
	}

	// Warm both primary and hedge HTTP/2 transports in parallel so the hedge leg
	// never pays a cold TCP/TLS handshake on the first tail spike.
	if c.hedgeHTTPClient != nil && c.hedgeHTTPClient != c.httpClient {
		go func() {
			hReq, hErr := http.NewRequestWithContext(wctx, http.MethodPost, endpoint, bytes.NewReader(payload))
			if hErr != nil {
				return
			}
			hReq.Header.Set("Content-Type", "application/json")
			if !c.ApplyAuth(hReq) {
				return
			}
			if hResp, hDoErr := c.hedgeHTTPClient.Do(hReq); hDoErr == nil {
				_, _ = io.Copy(io.Discard, hResp.Body)
				_ = hResp.Body.Close()
			}
		}()
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return false
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return true
}

// BuildRequest encodes a compact Decisions API request payload using the
// client's pooled buffer and zero-alloc RFC 8259 JSON string escaper.
func (c *Client) BuildRequest(blocks []InputBlock, compactQuestionsJSON []byte) []byte {
	buf := c.getBuf()
	defer c.putBuf(buf)
	c.writeRequest(buf, blocks, compactQuestionsJSON)
	out := make([]byte, buf.Len())
	copy(out, buf.Bytes())
	return out
}

// EvaluateWithHedge runs Evaluate and, if hedgeAfter > 0 and the primary
// request has not returned within hedgeAfter, fires a second identical
// stateless HTTP/2 request on a detached leg and returns whichever succeeds
// first (canceling the slower leg). Cuts p95/p99 tail latency in half.
func (c *Client) EvaluateWithHedge(
	ctx context.Context,
	blocks []InputBlock,
	compactQuestionsJSON []byte,
	timeout time.Duration,
	hedgeAfter time.Duration,
) (Response, error) {
	if hedgeAfter <= 0 || c == nil || !c.Enabled() {
		return c.Evaluate(ctx, blocks, compactQuestionsJSON, timeout)
	}
	t0 := time.Now()
	if timeout <= 0 {
		timeout = c.timeout
	}
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	raceCtx, raceCancel := context.WithTimeout(ctx, timeout)
	defer raceCancel()

	payload := c.BuildRequest(blocks, compactQuestionsJSON)
	type legRes struct {
		resp Response
		err  error
	}
	ch := make(chan legRes, 2)
	runLeg := func(hc *http.Client) {
		r, e := c.doEvaluateFlightWithClient(raceCtx, hc, payload, t0)
		ch <- legRes{resp: r, err: e}
	}
	go runLeg(c.httpClient)

	timer := time.NewTimer(hedgeAfter)
	defer timer.Stop()

	hedgeHC := c.hedgeHTTPClient
	if hedgeHC == nil {
		hedgeHC = c.httpClient
	}
	var firstErr error
	pending := 1
	select {
	case res := <-ch:
		if res.err == nil {
			res.resp.LatencyMs = float64(time.Since(t0).Microseconds()) / 1000.0
			return res.resp, nil
		}
		firstErr = res.err
		pending--
		// Only retry immediately on transport errors or 5xx (never amplify 400/429).
		var httpErr *HTTPError
		shouldRetry := !errors.As(res.err, &httpErr) || httpErr.StatusCode >= 500
		if shouldRetry && raceCtx.Err() == nil {
			pending++
			go runLeg(hedgeHC)
		}
	case <-timer.C:
		if raceCtx.Err() == nil {
			pending++
			go runLeg(hedgeHC)
		}
	case <-raceCtx.Done():
		return Response{}, raceCtx.Err()
	}

	for pending > 0 {
		select {
		case res := <-ch:
			pending--
			if res.err == nil {
				res.resp.LatencyMs = float64(time.Since(t0).Microseconds()) / 1000.0
				return res.resp, nil
			}
			firstErr = res.err
		case <-raceCtx.Done():
			if firstErr != nil {
				return Response{}, firstErr
			}
			return Response{}, raceCtx.Err()
		}
	}
	if firstErr != nil {
		return Response{}, firstErr
	}
	return Response{}, raceCtx.Err()
}

// Evaluate posts blocks and compactQuestionsJSON to the Google AI Studio
// Decisions API and returns the parsed answers, latency, and input token count.
//
// Non-200 responses return *HTTPError. All returned errors have query strings
// stripped and API keys redacted while preserving context deadline/cancel sentinels.
func (c *Client) Evaluate(
	ctx context.Context,
	blocks []InputBlock,
	compactQuestionsJSON []byte,
	timeout time.Duration,
) (Response, error) {
	t0 := time.Now()
	if c == nil {
		return Response{}, errors.New("decisions API client is nil")
	}
	c.modelMu.RLock()
	urlErr := c.urlErr
	c.modelMu.RUnlock()
	if urlErr != nil {
		return Response{}, c.sanitizeErr(urlErr)
	}
	if !c.Enabled() {
		return Response{}, errors.New("no Gemini API key configured")
	}

	if timeout <= 0 {
		timeout = c.timeout
	}
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	callerCtx, callerCancel := context.WithTimeout(ctx, timeout)
	defer callerCancel()
	if err := callerCtx.Err(); err != nil {
		return Response{}, err
	}

	// Use an owned slice copy so Go's HTTP/2 request writer goroutine never
	// reads from a pooled bytes.Buffer after Do returns early.
	payload := c.BuildRequest(blocks, compactQuestionsJSON)
	key := sha256.Sum256(payload)

	// In-flight singleflight coalescing: if an identical Decisions payload is
	// already in flight concurrently, share its HTTP/2 round-trip on a detached
	// timeout context so a cancelled leader never poisons live followers, while
	// still cancelling the HTTP flight immediately if the last active caller leaves.
	c.cacheMu.Lock()
	flight, joined := c.inflight[key]
	var flightCtx context.Context
	var flightCancel context.CancelFunc
	if joined {
		flight.waiters++
	} else {
		flightTimeout := max(timeout, DefaultTimeout)
		flightCtx, flightCancel = context.WithTimeout(context.Background(), flightTimeout)
		flight = &inflightDecision{
			done:    make(chan struct{}),
			cancel:  flightCancel,
			waiters: 1,
		}
		if c.inflight == nil {
			c.inflight = make(map[[32]byte]*inflightDecision, 8)
		}
		c.inflight[key] = flight
	}
	c.cacheMu.Unlock()

	if !joined {
		go func() {
			defer flightCancel()
			r, e := c.doEvaluateFlight(flightCtx, payload, t0)
			c.cacheMu.Lock()
			if c.inflight[key] == flight {
				delete(c.inflight, key)
			}
			flight.resp = r
			flight.err = e
			close(flight.done)
			c.cacheMu.Unlock()
		}()
	}

	select {
	case <-flight.done:
		if flight.err != nil {
			return Response{}, flight.err
		}
		return Response{
			Answers:     cloneAnswers(flight.resp.Answers),
			LatencyMs:   float64(time.Since(t0).Microseconds()) / 1000.0,
			InputTokens: flight.resp.InputTokens,
		}, nil
	case <-callerCtx.Done():
		c.cacheMu.Lock()
		flight.waiters--
		shouldCancel := flight.waiters == 0
		if shouldCancel && c.inflight[key] == flight {
			delete(c.inflight, key)
		}
		c.cacheMu.Unlock()
		if shouldCancel {
			flight.cancel()
		}
		return Response{}, callerCtx.Err()
	}
}

func (c *Client) doEvaluateFlight(flightCtx context.Context, payload []byte, t0 time.Time) (Response, error) {
	return c.doEvaluateFlightWithClient(flightCtx, c.httpClient, payload, t0)
}

func (c *Client) doEvaluateFlightWithClient(
	flightCtx context.Context,
	hc *http.Client,
	payload []byte,
	t0 time.Time,
) (Response, error) {
	req, err := http.NewRequestWithContext(flightCtx, http.MethodPost, c.Endpoint(), bytes.NewReader(payload))
	if err != nil {
		return Response{}, c.sanitizeErr(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if !c.ApplyAuth(req) {
		if err := flightCtx.Err(); err != nil {
			return Response{}, err
		}
		return Response{}, errors.New("decisions API authentication failed: unable to attach credentials")
	}

	if hc == nil {
		hc = c.httpClient
	}
	resp, err := hc.Do(req)
	if err != nil {
		if errors.Is(flightCtx.Err(), context.DeadlineExceeded) && !errors.Is(err, context.DeadlineExceeded) {
			return Response{}, &sanitizedError{
				msg:      c.sanitizeText(err.Error()),
				sentinel: context.DeadlineExceeded,
			}
		}
		return Response{}, c.sanitizeErr(err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBuf := c.getBuf()
	defer c.putBuf(respBuf)
	if _, err := io.Copy(respBuf, io.LimitReader(resp.Body, maxResponseBody)); err != nil {
		if errors.Is(flightCtx.Err(), context.DeadlineExceeded) && !errors.Is(err, context.DeadlineExceeded) {
			return Response{}, &sanitizedError{
				msg:      c.sanitizeText(err.Error()),
				sentinel: context.DeadlineExceeded,
			}
		}
		return Response{}, c.sanitizeErr(err)
	}

	if resp.StatusCode != http.StatusOK {
		return Response{}, &HTTPError{
			StatusCode: resp.StatusCode,
			Body:       c.sanitizeBody(respBuf.Bytes()),
		}
	}

	answers, inputTokens, err := ParseAnswers(respBuf.Bytes())
	if err != nil {
		return Response{}, c.sanitizeErr(err)
	}

	return Response{
		Answers:     answers,
		LatencyMs:   float64(time.Since(t0).Microseconds()) / 1000.0,
		InputTokens: inputTokens,
	}, nil
}

func (c *Client) getBuf() *bytes.Buffer {
	buf := c.bufPool.Get().(*bytes.Buffer)
	buf.Reset()
	return buf
}

func (c *Client) putBuf(buf *bytes.Buffer) {
	if buf.Cap() <= maxBufPoolCap {
		buf.Reset()
		c.bufPool.Put(buf)
	}
}

func (c *Client) writeRequest(buf *bytes.Buffer, blocks []InputBlock, compactQuestionsJSON []byte) {
	buf.Reset()
	buf.WriteByte('{')
	if model := c.Model(); model != "" {
		buf.WriteString(`"model":`)
		appendJSONString(buf, model)
		buf.WriteByte(',')
	}
	buf.WriteString(`"input":[`)
	for i, blk := range blocks {
		if i > 0 {
			buf.WriteByte(',')
		}
		switch blk.Type {
		case "image", "audio", "video":
			mime := blk.MIMEType
			if mime == "" {
				switch blk.Type {
				case "audio":
					mime = "audio/pcm"
				case "video":
					mime = "video/mp4"
				default:
					mime = "image/jpeg"
				}
			}
			buf.WriteString(`{"type":`)
			appendJSONString(buf, blk.Type)
			buf.WriteString(`,"mime_type":`)
			appendJSONString(buf, mime)
			if blk.URI != "" {
				buf.WriteString(`,"uri":`)
				appendJSONString(buf, blk.URI)
			} else {
				buf.WriteString(`,"data":`)
				appendJSONString(buf, blk.Data)
			}
			if blk.Resolution != "" {
				buf.WriteString(`,"resolution":`)
				appendJSONString(buf, blk.Resolution)
			}
			buf.WriteByte('}')
		default:
			typ := blk.Type
			if typ == "" {
				typ = "text"
			}
			buf.WriteString(`{"type":`)
			appendJSONString(buf, typ)
			buf.WriteString(`,"text":`)
			appendJSONString(buf, blk.Text)
			buf.WriteByte('}')
		}
	}
	buf.WriteString(`],"questions":`)
	if len(compactQuestionsJSON) > 0 {
		buf.Write(compactQuestionsJSON)
	} else {
		buf.WriteString(`{}`)
	}
	buf.WriteByte('}')
}

// appendJSONString writes s as an RFC 8259 JSON string into buf without extra
// allocations, replacing invalid UTF-8 bytes with \ufffd.
func appendJSONString(buf *bytes.Buffer, s string) {
	buf.WriteByte('"')
	start := 0
	for i := 0; i < len(s); {
		c := s[i]
		if c < utf8.RuneSelf {
			if c >= 0x20 && c != '"' && c != '\\' {
				i++
				continue
			}
			if start < i {
				buf.WriteString(s[start:i])
			}
			switch c {
			case '"':
				buf.WriteString(`\"`)
			case '\\':
				buf.WriteString(`\\`)
			case '\b':
				buf.WriteString(`\b`)
			case '\f':
				buf.WriteString(`\f`)
			case '\n':
				buf.WriteString(`\n`)
			case '\r':
				buf.WriteString(`\r`)
			case '\t':
				buf.WriteString(`\t`)
			default:
				buf.WriteString(`\u00`)
				buf.WriteByte(jsonHexDigits[c>>4])
				buf.WriteByte(jsonHexDigits[c&0x0f])
			}
			i++
			start = i
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			if start < i {
				buf.WriteString(s[start:i])
			}
			buf.WriteString(`\ufffd`)
			i++
			start = i
			continue
		}
		i += size
	}
	if start < len(s) {
		buf.WriteString(s[start:])
	}
	buf.WriteByte('"')
}

// SanitizeText strips URL query strings and redacts userinfo credentials,
// Bearer tokens, and API key parameters (including JSON-quoted keys) from s.
func SanitizeText(s string) string {
	s = reQueryString.ReplaceAllString(s, "")
	s = reUserInfo.ReplaceAllString(s, "://[redacted]@")
	s = reBearer.ReplaceAllString(s, "$1 [redacted]")
	s = reJSONQuotedKey.ReplaceAllString(s, `${1}"[redacted]"`)
	s = reKeyParam.ReplaceAllString(s, "$1=[redacted]")
	return s
}

// SanitizeError returns a sanitized error message with query strings and API
// keys removed.
func SanitizeError(err error) string {
	if err == nil {
		return ""
	}
	return SanitizeText(err.Error())
}

func (c *Client) sanitizeText(s string) string {
	out := SanitizeText(s)
	if c != nil {
		c.modelMu.RLock()
		key := c.apiKey
		c.modelMu.RUnlock()
		if key != "" {
			out = strings.ReplaceAll(out, key, "[redacted]")
		}
	}
	return out
}

func (c *Client) sanitizeBody(raw []byte) string {
	if len(raw) > maxErrorBodySize {
		raw = raw[:maxErrorBodySize]
	}
	return strings.TrimSpace(c.sanitizeText(string(raw)))
}

func (c *Client) sanitizeErr(err error) error {
	if err == nil {
		return nil
	}
	var sentinel error
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		sentinel = context.DeadlineExceeded
	case errors.Is(err, context.Canceled):
		sentinel = context.Canceled
	}
	return &sanitizedError{
		msg:      c.sanitizeText(err.Error()),
		sentinel: sentinel,
	}
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func parseEndpoint(raw string) (string, bool, error) {
	trimmed := strings.TrimSpace(raw)
	hasCustom := trimmed != ""
	if !hasCustom {
		trimmed = DefaultEndpoint
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return SanitizeText(
				trimmed,
			), hasCustom, fmt.Errorf(
				"invalid Decisions API endpoint: %s",
				SanitizeText(err.Error()),
			)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return SanitizeText(
				trimmed,
			), hasCustom, fmt.Errorf(
				"invalid Decisions API endpoint %q: must use http(s) with host",
				SanitizeText(trimmed),
			)
	}
	if u.User != nil {
		return SanitizeText(
				trimmed,
			), hasCustom, fmt.Errorf(
				"invalid Decisions API endpoint %q: userinfo credentials are not permitted",
				SanitizeText(trimmed),
			)
	}
	u.RawQuery = ""
	u.Fragment = ""
	return u.String(), hasCustom, nil
}

// --- Shared Decisions API response parser ---

// ParseAnswers decodes a Google AI Studio Decisions API JSON payload (handling
// object-map answers, array answers with id/question_id, flat JSON fallbacks,
// noul float/bool/confidence shapes, choice + probabilities + confidence, and
// usage.total_input_tokens).
func ParseAnswers(raw []byte) (map[string]Answer, int, error) {
	var data map[string]any
	if err := json.Unmarshal(raw, &data); err != nil {
		return nil, 0, fmt.Errorf("decode Decisions API response: %w", err)
	}
	if data == nil {
		return nil, 0, errors.New("decisions API response was null")
	}

	inputTokens := extractInputTokens(data)

	var rawItems any
	fromTopLevel := false
	if ans, hasAnswers := data["answers"]; hasAnswers {
		rawItems = ans
		if isEmptyAnswers(rawItems) {
			if pf, ok := data["prompt_feedback"].(map[string]any); ok {
				if reason, _ := pf["block_reason"].(string); strings.TrimSpace(reason) != "" {
					return nil, inputTokens, fmt.Errorf("decisions API prompt blocked: %s", strings.TrimSpace(reason))
				}
			}
			return nil, inputTokens, errors.New("decisions API response contained no answers")
		}
	} else if res, ok := data["results"]; ok {
		rawItems = res
	} else if dec, ok := data["decisions"]; ok {
		rawItems = dec
	} else {
		fromTopLevel = true
	}

	byID := make(map[string]any)
	if fromTopLevel {
		for k, v := range data {
			if k == "usage" {
				continue
			}
			byID[k] = v
		}
	} else {
		switch items := rawItems.(type) {
		case []any:
			for _, item := range items {
				m, ok := item.(map[string]any)
				if !ok {
					continue
				}
				qid, _ := m["id"].(string)
				if qid == "" {
					qid, _ = m["question_id"].(string)
				}
				if qid != "" {
					byID[qid] = m
				}
			}
		case map[string]any:
			for k, v := range items {
				byID[k] = v
			}
		default:
			for k, v := range data {
				if k == "usage" {
					continue
				}
				byID[k] = v
			}
		}
	}

	answers := make(map[string]Answer, len(byID))
	for qid, entry := range byID {
		if parsed, ok := parseAnswerEntry(entry); ok {
			answers[qid] = parsed
		}
	}
	if len(answers) == 0 {
		return nil, inputTokens, errors.New("decisions API response contained no recognizable answers")
	}
	return answers, inputTokens, nil
}

func extractInputTokens(data map[string]any) int {
	usage, ok := data["usage"].(map[string]any)
	if !ok {
		return 0
	}
	for _, k := range []string{"total_input_tokens", "input_tokens", "prompt_tokens"} {
		if f, ok := toFloat(usage[k]); ok && f >= 0 {
			return int(f)
		}
	}
	return 0
}

func isEmptyAnswers(v any) bool {
	if v == nil {
		return true
	}
	switch x := v.(type) {
	case []any:
		return len(x) == 0
	case map[string]any:
		return len(x) == 0
	default:
		return false
	}
}

func clampUnit(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

func toFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	default:
		return 0, false
	}
}

func boolWithConfidence(flag bool, entry map[string]any) float64 {
	if c, ok := toFloat(entry["confidence"]); ok {
		c = clampUnit(c)
		if flag {
			return c
		}
		return 1.0 - c
	}
	if flag {
		return 1.0
	}
	return 0.0
}

func parseAnswerEntry(entry any) (Answer, bool) {
	switch e := entry.(type) {
	case bool:
		v := 0.0
		if e {
			v = 1.0
		}
		return Answer{Noul: &v}, true
	case float64, float32, int, int64, json.Number:
		f, ok := toFloat(e)
		if !ok {
			return Answer{}, false
		}
		v := clampUnit(f)
		return Answer{Noul: &v}, true
	case string:
		s := strings.TrimSpace(e)
		if s == "" {
			return Answer{}, false
		}
		return Answer{Choice: s, ChoiceProb: 1.0, Confidence: 1.0}, true
	case map[string]any:
		return parseAnswerMap(e)
	default:
		return Answer{}, false
	}
}

func parseAnswerMap(m map[string]any) (Answer, bool) {
	var ans Answer

	conf, hasConf := toFloat(m["confidence"])
	if hasConf {
		ans.Confidence = clampUnit(conf)
	}

	probsRaw := m["probabilities"]
	if probsRaw == nil {
		probsRaw = m["scores"]
	}
	if probsMap, ok := probsRaw.(map[string]any); ok && len(probsMap) > 0 {
		ans.Probs = make(map[string]float64, len(probsMap))
		for k, rawVal := range probsMap {
			if pv, ok := toFloat(rawVal); ok {
				ans.Probs[k] = clampUnit(pv)
			}
		}
		if len(ans.Probs) == 0 {
			ans.Probs = nil
		}
	}

	// Extract choice (supporting nested map under choice/answer/value).
	choiceRaw := m["choice"]
	if choiceRaw == nil {
		choiceRaw = m["answer"]
	}
	if choiceRaw == nil {
		choiceRaw = m["value"]
	}
	if sub, ok := choiceRaw.(map[string]any); ok {
		subAns, subOK := parseAnswerMap(sub)
		if subOK {
			if ans.Confidence > 0 && subAns.Confidence == 0 {
				subAns.Confidence = ans.Confidence
			}
			if len(ans.Probs) > 0 && len(subAns.Probs) == 0 {
				subAns.Probs = ans.Probs
			}
			return subAns, true
		}
	}
	choiceStr, _ := choiceRaw.(string)
	choiceStr = strings.TrimSpace(choiceStr)

	if scoreVal, ok := toFloat(m["score"]); ok {
		v := scoreVal
		ans.Score = &v
	}

	// Extract noul probability from boolean probabilities, explicit noul field,
	// or direct probability keys when this entry is not a choice answer.
	if noulVal, ok := extractNoulFromMap(m, choiceStr != ""); ok {
		v := clampUnit(noulVal)
		ans.Noul = &v
	}

	if choiceStr != "" {
		ans.Choice = choiceStr
		if pv, ok := ans.Probs[choiceStr]; ok {
			ans.ChoiceProb = pv
		} else if hasConf {
			ans.ChoiceProb = ans.Confidence
		} else if prob, ok := toFloat(m["probability"]); ok {
			ans.ChoiceProb = clampUnit(prob)
		} else {
			ans.ChoiceProb = 1.0
		}
	} else if ans.Noul == nil && len(ans.Probs) > 0 {
		// Pick the highest-probability choice deterministically when no explicit choice label is given.
		keys := make([]string, 0, len(ans.Probs))
		for k := range ans.Probs {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		bestProb := -1.0
		for _, k := range keys {
			if pv := ans.Probs[k]; pv > bestProb {
				ans.Choice = k
				ans.ChoiceProb = pv
				bestProb = pv
			}
		}
	}

	ok := ans.Noul != nil || ans.Score != nil || ans.Choice != "" || len(ans.Probs) > 0
	return ans, ok
}

func extractNoulFromMap(m map[string]any, hasChoice bool) (float64, bool) {
	probsRaw := m["probabilities"]
	if probsRaw == nil {
		probsRaw = m["scores"]
	}
	if probs, ok := probsRaw.(map[string]any); ok {
		for _, k := range []string{"true", "True", "TRUE", "yes", "YES", "Yes"} {
			if val, ok := toFloat(probs[k]); ok {
				return val, true
			}
		}
		for _, k := range []string{"false", "False", "FALSE", "no", "NO", "No"} {
			if val, ok := toFloat(probs[k]); ok {
				return 1.0 - val, true
			}
		}
	}
	if !hasChoice {
		isScoreRubric := strings.EqualFold(fmt.Sprint(m["type"]), "score") || m["legend"] != nil
		for _, k := range []string{"yes_probability", "probability", "yes", "score"} {
			if k == "score" && isScoreRubric {
				continue
			}
			if val, ok := toFloat(m[k]); ok {
				return val, true
			}
		}
	}
	if noul, exists := m["noul"]; exists {
		switch nv := noul.(type) {
		case bool:
			return boolWithConfidence(nv, m), true
		case string:
			low := strings.ToLower(strings.TrimSpace(nv))
			if low == "true" || low == "yes" {
				return boolWithConfidence(true, m), true
			}
			if low == "false" || low == "no" {
				return boolWithConfidence(false, m), true
			}
		case map[string]any:
			return extractNoulFromMap(nv, false)
		default:
			if f, ok := toFloat(nv); ok {
				return f, true
			}
		}
	}
	return 0, false
}
