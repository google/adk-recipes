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

// Command adk-computer-use runs the standalone ADK Computer Use server and local desktop host subcommands.
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/google/adk-recipes/core/go/computer-use/internal/decisions"
	"github.com/google/adk-recipes/core/go/computer-use/internal/jscanvas"
	"github.com/google/adk-recipes/core/go/computer-use/internal/live"
	"github.com/google/adk-recipes/core/go/computer-use/internal/server"
	"github.com/google/adk-recipes/core/go/computer-use/internal/store"
)

const (
	defaultLocalHostID   = "local-desktop"
	serverNotRunningHint = "Is the server running? Start it with: adk-computer-use serve"
)

// Version is overridden at release build time via -ldflags "-X main.Version=...".
var Version = "0.1.0-dev"

func init() {
	decisions.SetAppVersion(Version)
}

// HostRunner executes a platform host subcommand (`adk-computer-use host <target> [args...]`).
type HostRunner func(ctx context.Context, args []string) error

var (
	hostMu      sync.RWMutex
	hostRunners           = map[string]HostRunner{}
	serveStdin  io.Reader = os.Stdin
)

// RegisterHost registers a pluggable host target (e.g. "linux", "sandbox")
// invocable via `adk-computer-use host <name> [args...]`.
func RegisterHost(name string, fn HostRunner) {
	if strings.TrimSpace(name) == "" || fn == nil {
		return
	}
	hostMu.Lock()
	hostRunners[strings.ToLower(strings.TrimSpace(name))] = fn
	hostMu.Unlock()
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "adk-computer-use: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		printUsage()
		return nil
	}
	var err error
	switch args[0] {
	case "serve":
		err = runServe(args[1:])
	case "host":
		err = runHost(args[1:])
	case "run":
		err = runCommand(args[1:])
	case "stop":
		err = runStop(args[1:])
	case "doctor":
		err = runDoctor(args[1:])
	case "bench", "bench-v2":
		return fmt.Errorf(
			"%q subcommand was removed; run evaluations with `make eval` or `make eval-contracts`",
			args[0],
		)
	case "version", "--version", "-v":
		fmt.Printf("adk-computer-use %s\n", Version)
		return nil
	case "help", "--help", "-h":
		printUsage()
		return nil
	default:
		printUsage()
		return fmt.Errorf("unknown subcommand %q", args[0])
	}
	if errors.Is(err, flag.ErrHelp) {
		return nil
	}
	return err
}

func printUsage() {
	fmt.Print(`adk-computer-use - standalone real-time desktop assistant on ADK Go

Usage:
  adk-computer-use serve [flags]          Start the local adk-computer-use HTTP/WebSocket server
  adk-computer-use host <target> [flags]  Run a local desktop or sandbox host client
  adk-computer-use run [flags] "<task>"   Execute a desktop instruction against the local server
  adk-computer-use stop [flags]           Emergency-stop the active adk-computer-use session
  adk-computer-use doctor [flags]         Check runtime, credentials, LLM auth, and permissions (dry-run; --apply to fix)
  adk-computer-use doctor permissions     Inspect or open OS desktop permission setup (--apply to open)
  adk-computer-use version                Print version information

Serve flags:
  --addr              Listen address (loopback-only; default ADK_COMPUTER_USE_ADDR or "127.0.0.1:4848")
  --db                SQLite state database path (default "$ADK_COMPUTER_USE_DATA_DIR/adk-computer-use.db", "$XDG_DATA_HOME/adk-computer-use/adk-computer-use.db", or "$HOME/.local/share/adk-computer-use/adk-computer-use.db")
  --backend           AI backend: auto|aistudio|vertex (env: ADK_COMPUTER_USE_BACKEND; auto prefers GEMINI_API_KEY when no explicit project is set)
  --project           Optional GCP project ID for Vertex AI Live & Planner
  --location          Optional GCP location (defaults: "us" for Live/Transcribe, "global" for Planner/Decisions)
  --live-model        Override Gemini Live model name
  --planner-model     Override precision_locate / Tier-2 planner model name
  --decisions-model   Override Google AI Studio Decisions API model (default gemini-decision-2)
  --local-token-file  Path to a 0600 file containing host_id:secret or raw secret for ephemeral local auto-pair (deleted after read)
  --admin-token-file  Path to a 0600 file containing the admin API token (deleted after read; default: env ADK_COMPUTER_USE_ADMIN_TOKEN or random token written to dataDir/admin_token)
  --api-key-file      Path to a 0600 file containing GEMINI_API_KEY (deleted after read)
  --exit-on-stdin-eof Shut down gracefully when stdin reaches EOF (prevents orphaned child servers)

Run flags:
  --addr              adk-computer-use server listen address (default 127.0.0.1:4848 or ADK_COMPUTER_USE_ADDR)
  --server            adk-computer-use server base URL (env: ADK_COMPUTER_USE_SERVER)
  --timeout           Command timeout duration, clamped to [5s..300s] (default 90s)
  --point-only        Show/annotate on screen without clicking or typing
  --dry-run           Preview actions for this command without sending OS input
  --json              Print full JSON response ({ok, reply, steps, actions, cancelled, error})

Stop flags:
  --server            adk-computer-use server base URL (default ADK_COMPUTER_USE_SERVER, local-server.url, or "http://127.0.0.1:4848")
  --addr              adk-computer-use server listen address (overrides local-server.url discovery)
`)
}

func discoverLocalServerURL() string {
	var candidates []string
	if dir := strings.TrimSpace(os.Getenv("ADK_COMPUTER_USE_DATA_DIR")); dir != "" {
		candidates = append(candidates, filepath.Join(dir, "local-server.url"))
	} else {
		if xdg := strings.TrimSpace(os.Getenv("XDG_DATA_HOME")); xdg != "" {
			candidates = append(candidates, filepath.Join(xdg, "adk-computer-use", "local-server.url"))
		}
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			candidates = append(
				candidates,
				filepath.Join(home, ".local", "share", "adk-computer-use", "local-server.url"),
			)
		}
	}
	for _, path := range candidates {
		raw, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		u := strings.TrimRight(strings.TrimSpace(string(raw)), "/")
		if u == "" {
			continue
		}
		if !strings.Contains(u, "://") {
			u = "http://" + u
		}
		if strings.HasPrefix(u, "http://") || strings.HasPrefix(u, "https://") {
			return u
		}
	}
	return ""
}

func defaultServerURL() string {
	if s := strings.TrimSpace(os.Getenv("ADK_COMPUTER_USE_SERVER")); s != "" {
		return strings.TrimRight(s, "/")
	}
	if addr := strings.TrimSpace(os.Getenv("ADK_COMPUTER_USE_ADDR")); addr != "" {
		if strings.HasPrefix(addr, "http://") || strings.HasPrefix(addr, "https://") {
			return strings.TrimRight(addr, "/")
		}
		return "http://" + strings.TrimRight(addr, "/")
	}
	if discovered := discoverLocalServerURL(); discovered != "" {
		return discovered
	}
	return "http://127.0.0.1:4848"
}

func resolveServerBaseURL(serverFlag, addrFlag string) string {
	var base string
	if s := strings.TrimRight(strings.TrimSpace(serverFlag), "/"); s != "" {
		base = s
	} else if a := strings.TrimRight(strings.TrimSpace(addrFlag), "/"); a != "" {
		if strings.HasPrefix(a, "http://") || strings.HasPrefix(a, "https://") {
			base = a
		} else {
			base = "http://" + a
		}
	} else {
		base = defaultServerURL()
	}
	if base == "" {
		base = "http://127.0.0.1:4848"
	}
	return base
}

func isLoopbackServerURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return false
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host == "localhost" {
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

func discoverAdminToken() string {
	if tok := strings.TrimSpace(os.Getenv("ADK_COMPUTER_USE_ADMIN_TOKEN")); tok != "" {
		return tok
	}
	var candidates []string
	if dir := strings.TrimSpace(os.Getenv("ADK_COMPUTER_USE_DATA_DIR")); dir != "" {
		candidates = append(candidates, filepath.Join(dir, "admin_token"))
	} else {
		if xdg := strings.TrimSpace(os.Getenv("XDG_DATA_HOME")); xdg != "" {
			candidates = append(candidates, filepath.Join(xdg, "adk-computer-use", "admin_token"))
		}
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			candidates = append(candidates, filepath.Join(home, ".local", "share", "adk-computer-use", "admin_token"))
		}
	}
	for _, p := range candidates {
		raw, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		if tok := strings.TrimSpace(string(raw)); tok != "" {
			return tok
		}
	}
	return ""
}

func isServerDialError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, syscall.ECONNREFUSED) {
		return true
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Op == "dial" {
		return true
	}
	low := strings.ToLower(err.Error())
	return strings.Contains(low, "connection refused") || strings.Contains(low, "actively refused")
}

func wrapServerConnectError(action string, err error) error {
	if isServerDialError(err) {
		return fmt.Errorf("%s: %w (%s)", action, err, serverNotRunningHint)
	}
	return fmt.Errorf("%s: %w", action, err)
}

func runCommand(args []string) error {
	return runCommandWithIO(args, os.Stdout)
}

func runCommandWithIO(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	serverURL := fs.String("server", "", "adk-computer-use server base URL (env: ADK_COMPUTER_USE_SERVER)")
	addrFlag := fs.String("addr", "", "adk-computer-use server listen address (default 127.0.0.1:4848)")
	timeoutFlag := fs.Duration("timeout", 90*time.Second, "command timeout duration (clamped to 5s..300s)")
	pointOnly := fs.Bool("point-only", false, "annotate/point on screen without clicking or typing")
	dryRun := fs.Bool("dry-run", false, "preview actions for this command without sending OS input")
	jsonOut := fs.Bool("json", false, "print full JSON response")
	if err := fs.Parse(args); err != nil {
		return err
	}

	instruction := strings.TrimSpace(strings.Join(fs.Args(), " "))
	if instruction == "" {
		return errors.New(`instruction is required (usage: adk-computer-use run [flags] "<instruction>")`)
	}
	if len(instruction) > 4096 {
		return errors.New("instruction exceeds maximum length of 4096 bytes")
	}

	base := resolveServerBaseURL(*serverURL, *addrFlag)
	if !isLoopbackServerURL(base) {
		return fmt.Errorf("refusing non-loopback server URL %q: admin token is only sent to loopback servers", base)
	}

	timeoutS := int(timeoutFlag.Round(time.Second) / time.Second)
	if timeoutS < 5 {
		timeoutS = 5
	} else if timeoutS > 300 {
		timeoutS = 300
	}

	payload, err := json.Marshal(map[string]any{
		"text":       instruction,
		"point_only": *pointOnly,
		"dry_run":    *dryRun,
		"timeout_s":  timeoutS,
	})
	if err != nil {
		return fmt.Errorf("encode run request: %w", err)
	}

	endpoint := base + "/api/run"
	httpTimeout := time.Duration(timeoutS)*time.Second + 15*time.Second
	ctx, cancel := context.WithTimeout(context.Background(), httpTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("create run request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if tok := discoverAdminToken(); tok != "" {
		req.Header.Set("X-ADK-CU-Admin-Token", tok)
	}

	client := &http.Client{
		Timeout: httpTimeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			req.Header.Del("X-ADK-CU-Admin-Token")
			if len(via) > 0 && !strings.EqualFold(req.URL.Host, via[0].URL.Host) {
				return fmt.Errorf("refusing cross-host redirect to %q", req.URL.Host)
			}
			if !isLoopbackServerURL(req.URL.String()) {
				return fmt.Errorf("refusing redirect to non-loopback URL %q", req.URL.String())
			}
			if len(via) >= 10 {
				return errors.New("stopped after 10 redirects")
			}
			return nil
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return wrapServerConnectError("POST "+endpoint, err)
	}
	defer func() { _ = resp.Body.Close() }()

	rawBody, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("read response from %s: %w", endpoint, err)
	}

	var parsed struct {
		OK        bool     `json:"ok"`
		Reply     string   `json:"reply"`
		Steps     int      `json:"steps"`
		Actions   []string `json:"actions"`
		Cancelled bool     `json:"cancelled"`
		Error     string   `json:"error"`
	}
	_ = json.Unmarshal(rawBody, &parsed)

	if *jsonOut {
		if trimmed := strings.TrimSpace(string(rawBody)); trimmed != "" {
			_, _ = fmt.Fprintln(stdout, trimmed)
		}
	} else if reply := strings.TrimSpace(parsed.Reply); reply != "" {
		_, _ = fmt.Fprintln(stdout, reply)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if msg := strings.TrimSpace(parsed.Error); msg != "" {
			return fmt.Errorf("POST %s returned HTTP %d: %s", endpoint, resp.StatusCode, msg)
		}
		return fmt.Errorf("POST %s returned HTTP %d", endpoint, resp.StatusCode)
	}
	if !parsed.OK {
		if msg := strings.TrimSpace(parsed.Error); msg != "" {
			return errors.New(msg)
		}
		if parsed.Cancelled {
			return errors.New("command cancelled")
		}
		return errors.New("command did not succeed")
	}
	return nil
}

func runStop(args []string) error {
	fs := flag.NewFlagSet("stop", flag.ContinueOnError)
	serverURL := fs.String("server", "", "adk-computer-use server base URL (env: ADK_COMPUTER_USE_SERVER)")
	addrFlag := fs.String("addr", "", "adk-computer-use server listen address (env: ADK_COMPUTER_USE_ADDR)")
	if err := fs.Parse(args); err != nil {
		return err
	}

	base := resolveServerBaseURL(*serverURL, *addrFlag)
	endpoint := base + "/api/stop"

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(`{"reason":"cli_stop"}`))
	if err != nil {
		return fmt.Errorf("create stop request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return wrapServerConnectError("POST "+endpoint, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("POST %s returned HTTP %d", endpoint, resp.StatusCode)
	}

	fmt.Printf("adk-computer-use stopped (%s)\n", endpoint)
	return nil
}

func defaultAddr() string {
	if addr := strings.TrimSpace(os.Getenv("ADK_COMPUTER_USE_ADDR")); addr != "" {
		return addr
	}
	return "127.0.0.1:4848"
}

func defaultDBPath() string {
	if dir := strings.TrimSpace(os.Getenv("ADK_COMPUTER_USE_DATA_DIR")); dir != "" {
		return filepath.Join(dir, "adk-computer-use.db")
	}
	if xdg := strings.TrimSpace(os.Getenv("XDG_DATA_HOME")); xdg != "" {
		return filepath.Join(xdg, "adk-computer-use", "adk-computer-use.db")
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return "adk-computer-use.db"
	}
	return filepath.Join(home, ".local", "share", "adk-computer-use", "adk-computer-use.db")
}

// resolveRecordingsDir returns the Session Flight Recorder directory ONLY when
// dev-mode recording is explicitly opted into via --record-session,
// ADK_COMPUTER_USE_RECORD_SESSION=1, or ADK_COMPUTER_USE_DEV=1. Normal production
// launches return "" so zero audio/video is written to disk.
func resolveRecordingsDir(dbPath string, recordFlag bool) string {
	recEnv := strings.ToLower(strings.TrimSpace(os.Getenv("ADK_COMPUTER_USE_RECORD_SESSION")))
	if !recordFlag {
		switch recEnv {
		case "0", "false", "no", "off":
			return ""
		}
	}
	isTruthy := func(v string) bool {
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "1", "true", "yes", "on":
			return true
		default:
			return false
		}
	}
	enabled := recordFlag || isTruthy(recEnv) || isTruthy(os.Getenv("ADK_COMPUTER_USE_DEV"))
	if !enabled {
		return ""
	}
	dataDir := filepath.Dir(dbPath)
	if dataDir == "" || dataDir == "." {
		return "recordings"
	}
	return filepath.Join(dataDir, "recordings")
}

// readAndDeleteSecretFile validates that path is a regular, non-symlink file
// with owner-only (0600) permissions, reads its secret from the opened file
// descriptor (using O_NOFOLLOW on Unix to eliminate the Lstat->ReadFile
// symlink-swap window), and immediately removes it so credentials never linger
// on disk, even on invalid-permission or empty-file error paths.
func readAndDeleteSecretFile(path string) (string, error) {
	f, err := openSecretFileNoFollow(path)
	if err != nil {
		return "", err
	}
	removeOnExit := false
	defer func() {
		_ = f.Close()
		if removeOnExit {
			_ = os.Remove(path)
		}
	}()

	info, err := f.Stat()
	if err != nil {
		return "", fmt.Errorf("stat secret file: %w", err)
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("secret file must be a regular file")
	}
	removeOnExit = true

	if runtime.GOOS != "windows" && info.Mode().Perm()&0o177 != 0 {
		return "", fmt.Errorf("secret file permissions %04o too open (require 0600)", info.Mode().Perm())
	}
	data, readErr := io.ReadAll(io.LimitReader(f, 1<<20))
	_ = f.Close()
	removeErr := os.Remove(path)
	removeOnExit = false
	if readErr != nil {
		return "", fmt.Errorf("read secret file: %w", readErr)
	}
	if removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
		return "", fmt.Errorf("delete secret file: %w", removeErr)
	}
	val := strings.TrimSpace(string(data))
	if val == "" {
		return "", errors.New("secret file is empty")
	}
	return val, nil
}

// writeSecretFileAtomic writes data to path atomically via a 0600 temp file,
// Sync, Rename, and final Chmod(0o600).
func writeSecretFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".secret-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	if err := os.Chmod(path, 0o600); err != nil {
		return err
	}
	return nil
}

// parseLocalToken parses either "host_id:secret" or a raw secret string.
func parseLocalToken(raw string) (hostID, secret string, err error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", "", errors.New("local token is empty")
	}
	if id, sec, ok := strings.Cut(trimmed, ":"); ok {
		id = strings.TrimSpace(id)
		sec = strings.TrimSpace(sec)
		if sec == "" {
			return "", "", errors.New("local token secret is empty")
		}
		if id == "" {
			id = defaultLocalHostID
		}
		return id, sec, nil
	}
	return defaultLocalHostID, trimmed, nil
}

func runServe(args []string) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return runServeContext(ctx, args, nil)
}

func isLoopbackListenAddr(addr string) bool {
	trimmed := strings.TrimSpace(addr)
	if trimmed == "" {
		return false
	}
	host, _, err := net.SplitHostPort(trimmed)
	if err != nil {
		return false
	}
	host = strings.TrimSpace(strings.ToLower(host))
	if host == "" {
		return false
	}
	if host == "localhost" {
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

func isContainerWildcardListenAddr(addr string) bool {
	trimmed := strings.TrimSpace(addr)
	if trimmed == "" {
		return false
	}
	host, port, err := net.SplitHostPort(trimmed)
	if err != nil || strings.TrimSpace(port) == "" {
		return false
	}
	host = strings.TrimSpace(strings.ToLower(host))
	return host == "" || host == "0.0.0.0"
}

func generateRandomAdminToken() (string, error) {
	var buf [32]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf[:]), nil
}

func runServeContext(ctx context.Context, args []string, onReady func(addr string)) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	addr := fs.String("addr", defaultAddr(), "HTTP/WebSocket loopback listen address (env: ADK_COMPUTER_USE_ADDR)")
	dbPath := fs.String("db", defaultDBPath(), "SQLite database path (env: ADK_COMPUTER_USE_DATA_DIR)")
	backend := fs.String("backend", "", "AI backend: auto|aistudio|vertex (env: ADK_COMPUTER_USE_BACKEND)")
	project := fs.String("project", "", "Optional GCP project ID for Vertex AI Live & Planner")
	location := fs.String(
		"location",
		"",
		`Optional GCP location (defaults: "us" for Live/Transcribe, "global" for Planner/Decisions)`,
	)
	liveModel := fs.String("live-model", "", "Override Gemini Live model")
	plannerModel := fs.String("planner-model", "", "Override planner / Tier-2 model")
	decisionsModel := fs.String(
		"decisions-model",
		"",
		"Override Google AI Studio Decisions API model (default gemini-decision-2)",
	)
	localTokenFile := fs.String(
		"local-token-file",
		"",
		"Path to 0600 file with host_id:secret or raw secret (deleted after read)",
	)
	adminTokenFile := fs.String("admin-token-file", "", "Path to 0600 file with admin API token (deleted after read)")
	apiKeyFile := fs.String("api-key-file", "", "Path to 0600 file with GEMINI_API_KEY (deleted after read)")
	recordSession := fs.Bool(
		"record-session",
		false,
		"Record low-quality dev session flight log (mic.wav, frames/, events.jsonl, replay.html)",
	)
	exitOnStdinEOF := fs.Bool("exit-on-stdin-eof", false, "Shut down gracefully when stdin reaches EOF")

	if err := fs.Parse(args); err != nil {
		return err
	}

	// Consume secret files immediately so they never linger on disk even if later flags fail.
	var localHostID, localHostSecret string
	var tokenErr, apiKeyErr error
	if p := strings.TrimSpace(*localTokenFile); p != "" {
		raw, err := readAndDeleteSecretFile(p)
		if err != nil {
			tokenErr = fmt.Errorf("load --local-token-file: %w", err)
		} else {
			localHostID, localHostSecret, tokenErr = parseLocalToken(raw)
		}
	}
	if p := strings.TrimSpace(*apiKeyFile); p != "" {
		key, err := readAndDeleteSecretFile(p)
		if err != nil {
			apiKeyErr = fmt.Errorf("load --api-key-file: %w", err)
		} else if err := os.Setenv("GEMINI_API_KEY", key); err != nil {
			apiKeyErr = fmt.Errorf("set GEMINI_API_KEY: %w", err)
		}
	}
	var adminTokenFromFile string
	var adminTokenErr error
	if p := strings.TrimSpace(*adminTokenFile); p != "" {
		tok, err := readAndDeleteSecretFile(p)
		if err != nil {
			adminTokenErr = fmt.Errorf("load --admin-token-file: %w", err)
		} else {
			adminTokenFromFile = tok
		}
	}
	if tokenErr != nil {
		return tokenErr
	}
	if apiKeyErr != nil {
		return apiKeyErr
	}
	if adminTokenErr != nil {
		return adminTokenErr
	}

	listenAddr := strings.TrimSpace(*addr)
	containerBind := os.Getenv("ADK_COMPUTER_USE_CONTAINER_BIND") == "1"
	if !isLoopbackListenAddr(listenAddr) && (!containerBind || !isContainerWildcardListenAddr(listenAddr)) {
		return fmt.Errorf(
			"refusing to bind non-loopback address %q: ADK Computer Use only binds loopback interfaces",
			listenAddr,
		)
	}

	adminToken := adminTokenFromFile
	if adminToken == "" {
		adminToken = strings.TrimSpace(os.Getenv("ADK_COMPUTER_USE_ADMIN_TOKEN"))
	}
	if adminToken == "" {
		var err error
		adminToken, err = generateRandomAdminToken()
		if err != nil {
			return fmt.Errorf("generate session admin token: %w", err)
		}
	}
	adminTokenPath := filepath.Join(filepath.Dir(*dbPath), "admin_token")
	if err := writeSecretFileAtomic(adminTokenPath, []byte(adminToken+"\n")); err == nil {
		defer func() {
			if raw, rerr := os.ReadFile(adminTokenPath); rerr == nil && strings.TrimSpace(string(raw)) == adminToken {
				_ = os.Remove(adminTokenPath)
			}
		}()
	} else {
		log.Printf("adk-computer-use: warning: failed to write admin token file %q: %v", adminTokenPath, err)
	}

	var explicitBackend string
	if b := strings.ToLower(strings.TrimSpace(*backend)); b != "" {
		switch b {
		case "auto", "aistudio", "vertex":
			explicitBackend = b
			if err := os.Setenv("ADK_COMPUTER_USE_BACKEND", b); err != nil {
				return fmt.Errorf("set ADK_COMPUTER_USE_BACKEND: %w", err)
			}
		default:
			return fmt.Errorf("invalid --backend %q (expected auto, aistudio, or vertex)", *backend)
		}
	}

	apiKeyStorePath := strings.TrimSpace(os.Getenv("ADK_COMPUTER_USE_API_KEY_FILE"))
	if apiKeyStorePath == "" {
		apiKeyStorePath = store.DefaultAPIKeyFilePath()
	}
	if strings.TrimSpace(*apiKeyFile) == "" && apiKeyStorePath != "" {
		if savedKey, readErr := store.ReadAPIKeyFile(apiKeyStorePath); readErr == nil && savedKey != "" {
			live.SetSavedAPIKey(savedKey)
			defer live.SetSavedAPIKey("")
		} else if readErr != nil {
			log.Printf("adk-computer-use: warning: failed to read saved API key file %q: %v", apiKeyStorePath, readErr)
		}
	}

	if dir := filepath.Dir(*dbPath); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("create db directory %q: %w", dir, err)
		}
	}

	st, err := store.Open(*dbPath)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer func() { _ = st.Close() }()

	// Persist explicit CLI overrides into settings if provided.
	patch := map[string]any{}
	if explicitBackend != "" {
		patch["backend"] = explicitBackend
	}
	if *project != "" {
		patch["project"] = *project
	}
	if *location != "" {
		patch["location"] = *location
	}
	if *liveModel != "" {
		patch["live_model"] = *liveModel
	}
	if *plannerModel != "" {
		patch["planner_model"] = *plannerModel
	}
	if *decisionsModel != "" {
		patch["decisions_model"] = *decisionsModel
	}
	if len(patch) > 0 {
		if _, err := st.UpdateSettings(patch); err != nil {
			return fmt.Errorf("apply CLI settings overrides: %w", err)
		}
	}

	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", listenAddr, err)
	}
	defer func() { _ = ln.Close() }()
	tcpAddr, ok := ln.Addr().(*net.TCPAddr)
	boundLoopback := ok && tcpAddr.IP != nil && tcpAddr.IP.IsLoopback()
	boundWildcard := ok && tcpAddr.IP != nil && tcpAddr.IP.IsUnspecified()
	if !boundLoopback && (!containerBind || !boundWildcard) {
		return fmt.Errorf(
			"refusing non-loopback bound address %q: ADK Computer Use only binds loopback interfaces",
			ln.Addr().String(),
		)
	}

	if _, nodeErr := jscanvas.ResolveNodeBinary(""); nodeErr != nil {
		log.Printf(
			"adk-computer-use: warning: Node.js not found (%v); JS Canvas actions require Node.js 22.13+ (install Node.js or set ADK_COMPUTER_USE_NODE_PATH)",
			nodeErr,
		)
	}

	hub, err := server.NewHub(server.HubConfig{
		Store:           st,
		LocalHostID:     localHostID,
		LocalHostSecret: localHostSecret,
		AdminToken:      adminToken,
		DisableUICookie: containerBind || !boundLoopback,
		RecordingsDir:   resolveRecordingsDir(*dbPath, *recordSession),
		APIKeyFilePath:  apiKeyStorePath,
	})
	if err != nil {
		return fmt.Errorf("init server hub: %w", err)
	}
	defer func() { _ = hub.Close() }()

	serveCtx, cancelServe := context.WithCancel(ctx)
	defer cancelServe()
	if *exitOnStdinEOF {
		in := serveStdin
		if in == nil {
			in = os.Stdin
		}
		go func() {
			_, _ = io.Copy(io.Discard, in)
			log.Printf("adk-computer-use stdin reached EOF; shutting down...")
			cancelServe()
		}()
	}

	httpSrv := &http.Server{
		Addr:              ln.Addr().String(),
		Handler:           hub.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		log.Printf("adk-computer-use %s listening on http://%s (db=%s)", Version, ln.Addr().String(), *dbPath)
		if onReady != nil {
			onReady(ln.Addr().String())
		}
		if err := httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
			return
		}
		errCh <- nil
	}()

	select {
	case err := <-errCh:
		return err
	case <-serveCtx.Done():
		log.Printf("adk-computer-use shutting down...")
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = hub.Close()
		_ = httpSrv.Shutdown(shutCtx)
		return <-errCh
	}
}

func runHost(args []string) error {
	hostMu.RLock()
	available := make([]string, 0, len(hostRunners))
	for k := range hostRunners {
		available = append(available, k)
	}
	sort.Strings(available)
	hostMu.RUnlock()

	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		if len(available) == 0 {
			fmt.Println(
				"Usage: adk-computer-use host <target> [flags]\nNo host targets registered in this build yet (supported targets: linux, sandbox).",
			)
		} else {
			fmt.Printf("Usage: adk-computer-use host <%s> [flags]\n", strings.Join(available, "|"))
		}
		return nil
	}

	target := strings.ToLower(strings.TrimSpace(args[0]))
	hostMu.RLock()
	fn, ok := hostRunners[target]
	hostMu.RUnlock()
	if !ok {
		return fmt.Errorf("unknown host target %q (registered: %v)", target, available)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	err := fn(ctx, args[1:])
	if err != nil && isServerDialError(err) {
		return fmt.Errorf("%w (%s)", err, serverNotRunningHint)
	}
	return err
}
