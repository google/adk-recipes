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

package jscanvas

import (
	"bufio"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
)

const maxPendingRPCs = 32

var nodePermissionFlagCache sync.Map // map[string]bool

//go:embed worker.js
var workerScript string

type storeWrites struct {
	Set    map[string]any `json:"set,omitempty"`
	Delete []string       `json:"delete,omitempty"`
}

// vmBackend abstracts the JS execution runtime so an alternate pure-Go VM
// (e.g. QuickJS-WASM via wazero) can drop in without modifying Canvas.
type vmBackend interface {
	Warmup(ctx context.Context) error
	WorkerGen() uint64
	OpenSession(ctx context.Context, sessionID string) error
	CloseSession(sessionID string)
	Eval(
		ctx context.Context,
		sessionID string,
		blockID string,
		code string,
		timeout time.Duration,
		persistBindings bool,
		storeSnapshot map[string]any,
		onCall hostCallHandler,
	) (evalResp, error)
	Close() error
}

var _ vmBackend = (*workerProc)(nil)

type workerMsg struct {
	Type          string         `json:"type"`
	ReqID         int64          `json:"req_id,omitempty"`
	SessionID     string         `json:"session_id,omitempty"`
	CallID        int64          `json:"call_id,omitempty"`
	Op            string         `json:"op,omitempty"`
	Args          map[string]any `json:"args,omitempty"`
	OK            bool           `json:"ok,omitempty"`
	Result        any            `json:"result,omitempty"`
	Error         string         `json:"error,omitempty"`
	ErrorLine     int            `json:"error_line,omitempty"`
	Steps         []StepTrace    `json:"steps,omitempty"`
	Logs          []string       `json:"logs,omitempty"`
	LogsTruncated bool           `json:"logs_truncated,omitempty"`
	Done          bool           `json:"done,omitempty"`
	Summary       string         `json:"summary,omitempty"`
	StoreWrites   *storeWrites   `json:"store_writes,omitempty"`
}

type rpcError struct {
	msg          string
	status       string
	retryable    bool
	userTakeover bool
}

func (e *rpcError) Error() string { return e.msg }

type hostCallHandler func(ctx context.Context, op string, args map[string]any) (any, error)

// workerProc manages one warm persistent Node.js vm subprocess.
// Only one eval runs on a workerProc at a time; timeout or ctx cancellation
// kills the subprocess immediately (breaking even synchronous infinite loops)
// and the next call lazily respawns a clean worker.
type workerProc struct {
	nodePath string

	mu          sync.Mutex
	cmd         *exec.Cmd
	stdin       io.WriteCloser
	writeMu     sync.Mutex
	msgs        chan workerMsg
	done        chan struct{}
	killed      chan struct{}
	pendingRPCs *atomic.Int32
	closed      bool
	// Per-block caps on time spent with the eval timer paused (0 = defaults).
	maxHostPause time.Duration
	maxWaitPause time.Duration
	reqSeq       atomic.Int64
	gen          atomic.Uint64
	activeGen    atomic.Uint64
}

func (w *workerProc) WorkerGen() uint64 {
	return w.activeGen.Load()
}

func newWorkerProc(nodePath string) *workerProc {
	return &workerProc{nodePath: nodePath}
}

func checkNodeExecutable(candidate string) (string, error) {
	p := strings.TrimSpace(candidate)
	if p == "" {
		return "", errors.New("empty node path")
	}
	if strings.ContainsAny(p, `/\`) {
		info, err := os.Stat(p)
		if err != nil {
			return "", err
		}
		if info.IsDir() {
			return "", fmt.Errorf("node path %q is a directory", p)
		}
		if runtime.GOOS != "windows" && info.Mode()&0o111 == 0 {
			return "", fmt.Errorf("node path %q is not executable", p)
		}
		return p, nil
	}
	return exec.LookPath(p)
}

// ResolveNodeBinary locates the Node.js binary in deterministic order:
// explicit Config.NodePath -> ADK_COMPUTER_USE_NODE_PATH -> PATH -> standard install
// and Node version-manager locations.
func ResolveNodeBinary(explicit string) (string, error) {
	return resolveNodeBinary(explicit)
}

var defaultSystemNodeFallbacks = []string{
	"/opt/homebrew/bin/node",
	"/usr/local/bin/node",
}

// resolveNodeBinary locates the Node.js binary in deterministic order:
// explicit Config.NodePath -> ADK_COMPUTER_USE_NODE_PATH -> PATH -> standard install
// and Node version-manager locations.
func resolveNodeBinary(explicit string) (string, error) {
	home, _ := os.UserHomeDir()
	return resolveNodeBinaryWith(
		explicit,
		os.Getenv("ADK_COMPUTER_USE_NODE_PATH"),
		exec.LookPath,
		defaultSystemNodeFallbacks,
		home,
	)
}

func resolveNodeBinaryWith(
	explicit string,
	envPath string,
	lookPath func(string) (string, error),
	systemFallbacks []string,
	home string,
) (string, error) {
	if p := strings.TrimSpace(explicit); p != "" {
		resolved, err := checkNodeExecutable(p)
		if err != nil {
			return "", fmt.Errorf("jscanvas configured node binary %q invalid: %w", p, err)
		}
		return resolved, nil
	}
	if envPath = strings.TrimSpace(envPath); envPath != "" {
		resolved, err := checkNodeExecutable(envPath)
		if err != nil {
			return "", fmt.Errorf("jscanvas ADK_COMPUTER_USE_NODE_PATH %q invalid: %w", envPath, err)
		}
		return resolved, nil
	}
	if lookPath != nil {
		if p, err := lookPath("node"); err == nil {
			return p, nil
		}
	}
	fallbacks := make([]string, 0, len(systemFallbacks)+8)
	fallbacks = append(fallbacks, systemFallbacks...)
	if strings.TrimSpace(home) != "" {
		fallbacks = append(fallbacks, homeNodeFallbacks(home)...)
	}
	for _, fb := range fallbacks {
		if resolved, err := checkNodeExecutable(fb); err == nil {
			return resolved, nil
		}
	}
	return "", errors.New("jscanvas requires node binary on PATH or in standard locations")
}

func homeNodeFallbacks(home string) []string {
	candidates := []string{
		filepath.Join(home, ".local", "bin", "node"),
		filepath.Join(home, ".volta", "bin", "node"),
		filepath.Join(home, ".fnm", "current", "bin", "node"),
		filepath.Join(home, ".local", "share", "mise", "shims", "node"),
		filepath.Join(home, ".asdf", "shims", "node"),
	}
	return append(candidates, nvmNodeCandidates(home)...)
}

type nvmVersionCandidate struct {
	ver  [3]int
	path string
}

// parseNodeSemver parses a strict "vMAJOR.MINOR.PATCH" directory name.
func parseNodeSemver(name string) ([3]int, bool) {
	if !strings.HasPrefix(name, "v") {
		return [3]int{}, false
	}
	parts := strings.Split(name[1:], ".")
	if len(parts) != 3 {
		return [3]int{}, false
	}
	var ver [3]int
	for i, part := range parts {
		if part == "" {
			return [3]int{}, false
		}
		for j := 0; j < len(part); j++ {
			if part[j] < '0' || part[j] > '9' {
				return [3]int{}, false
			}
		}
		n, err := strconv.Atoi(part)
		if err != nil || n < 0 {
			return [3]int{}, false
		}
		ver[i] = n
	}
	return ver, true
}

func nvmNodeCandidates(home string) []string {
	nvmRoot := filepath.Join(home, ".nvm", "versions", "node")
	entries, err := os.ReadDir(nvmRoot)
	if err != nil {
		return nil
	}
	var parsed []nvmVersionCandidate
	for _, entry := range entries {
		// Ignore symlinks and non-directories to avoid traversing outside ~/.nvm.
		if entry.Type()&os.ModeSymlink != 0 || !entry.IsDir() {
			continue
		}
		ver, ok := parseNodeSemver(entry.Name())
		if !ok {
			continue
		}
		parsed = append(parsed, nvmVersionCandidate{
			ver:  ver,
			path: filepath.Join(nvmRoot, entry.Name(), "bin", "node"),
		})
	}
	sort.Slice(parsed, func(i, j int) bool {
		for k := 0; k < 3; k++ {
			if parsed[i].ver[k] != parsed[j].ver[k] {
				return parsed[i].ver[k] > parsed[j].ver[k]
			}
		}
		return false
	})
	out := make([]string, 0, len(parsed))
	for _, c := range parsed {
		out = append(out, c.path)
	}
	return out
}

// minimalWorkerEnv returns a stripped environment containing only PATH/HOME/TMPDIR
// (plus Windows system essentials on Windows) so host API keys never reach the worker.
func minimalWorkerEnv() []string {
	keys := []string{"PATH", "HOME", "TMPDIR"}
	if runtime.GOOS == "windows" {
		keys = append(keys, "SystemRoot", "ComSpec", "TEMP", "TMP", "USERPROFILE", "PATHEXT")
	}
	// Non-nil slice ensures exec.Cmd never falls back to inheriting os.Environ().
	env := make([]string, 0, len(keys))
	for _, k := range keys {
		if v, ok := os.LookupEnv(k); ok {
			env = append(env, k+"="+v)
		}
	}
	return env
}

func supportsNodePermissionFlag(nodeBin string) bool {
	if cached, ok := nodePermissionFlagCache.Load(nodeBin); ok {
		return cached.(bool)
	}
	probeCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(probeCtx, nodeBin, "--permission", "-e", "")
	cmd.Env = minimalWorkerEnv()
	supported := cmd.Run() == nil
	if probeCtx.Err() == nil {
		nodePermissionFlagCache.Store(nodeBin, supported)
	}
	return supported
}

func (w *workerProc) ensureStartedLocked(ctx context.Context) error {
	if w.closed {
		return errors.New("jscanvas worker is closed")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if w.cmd != nil {
		select {
		case <-w.done:
			w.cleanupLocked()
		default:
			return nil
		}
	}
	nodeBin, err := resolveNodeBinary(w.nodePath)
	if err != nil {
		return err
	}
	// --permission (Node >= 22.13) strips filesystem and child_process privileges.
	// --disallow-code-generation-from-strings blocks eval() and new Function()
	// across both outer and inner V8 realms so vm escapes via constructor chains fail.
	// --max-old-space-size=128 bounds heap memory per warm worker subprocess.
	args := make([]string, 0, 5)
	if supportsNodePermissionFlag(nodeBin) {
		args = append(args, "--permission")
	}
	args = append(args, "--disallow-code-generation-from-strings", "--max-old-space-size=128", "-e", workerScript)
	cmd := exec.Command(nodeBin, args...)
	cmd.Env = minimalWorkerEnv()
	setWorkerSysProcAttr(cmd)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return err
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return err
	}
	spawnGen := w.gen.Add(1)
	w.activeGen.Store(spawnGen)
	msgs := make(chan workerMsg, 64)
	done := make(chan struct{})
	killed := make(chan struct{})
	pendingRPCs := &atomic.Int32{}
	go func() {
		defer func() {
			w.activeGen.CompareAndSwap(spawnGen, 0)
			close(done)
			close(msgs)
		}()
		sc := bufio.NewScanner(stdout)
		sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
		for sc.Scan() {
			var m workerMsg
			if err := json.Unmarshal(sc.Bytes(), &m); err == nil {
				if m.Type == "call" {
					pendingRPCs.Add(1)
				}
				select {
				case msgs <- m:
				case <-killed:
					_ = cmd.Wait()
					return
				}
			}
		}
		_ = cmd.Wait()
	}()

	readyTimer := time.NewTimer(5 * time.Second)
	defer readyTimer.Stop()
	select {
	case m, ok := <-msgs:
		if !ok || m.Type != "ready" {
			_ = stdin.Close()
			_ = cmd.Process.Kill()
			close(killed)
			<-done
			w.activeGen.CompareAndSwap(spawnGen, 0)
			return errors.New("jscanvas worker exited before ready")
		}
	case <-readyTimer.C:
		_ = stdin.Close()
		_ = cmd.Process.Kill()
		close(killed)
		<-done
		w.activeGen.CompareAndSwap(spawnGen, 0)
		return errors.New("jscanvas worker timed out waiting for ready")
	case <-ctx.Done():
		_ = stdin.Close()
		_ = cmd.Process.Kill()
		close(killed)
		<-done
		w.activeGen.CompareAndSwap(spawnGen, 0)
		return ctx.Err()
	}

	w.cmd = cmd
	w.stdin = stdin
	w.msgs = msgs
	w.done = done
	w.killed = killed
	w.pendingRPCs = pendingRPCs
	return nil
}

func (w *workerProc) sendLocked(payload any) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	w.writeMu.Lock()
	defer w.writeMu.Unlock()
	if w.stdin == nil {
		return errors.New("jscanvas worker stdin closed")
	}
	_, err = w.stdin.Write(raw)
	return err
}

func (w *workerProc) killLocked() {
	if w.stdin != nil {
		_ = w.stdin.Close()
		w.stdin = nil
	}
	if w.cmd != nil && w.cmd.Process != nil {
		_ = w.cmd.Process.Kill()
	}
	if w.killed != nil {
		close(w.killed)
		w.killed = nil
	}
	if w.msgs != nil {
		for {
			select {
			case _, ok := <-w.msgs:
				if !ok {
					goto drained
				}
			default:
				goto drained
			}
		}
	}
drained:
	if w.done != nil {
		<-w.done
	}
	w.cleanupLocked()
}

func (w *workerProc) cleanupLocked() {
	w.activeGen.Store(0)
	w.cmd = nil
	w.stdin = nil
	w.msgs = nil
	w.done = nil
	w.killed = nil
	w.pendingRPCs = nil
}

func (w *workerProc) Warmup(ctx context.Context) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.ensureStartedLocked(ctx)
}

func (w *workerProc) OpenSession(ctx context.Context, sessionID string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.ensureStartedLocked(ctx); err != nil {
		return err
	}
	reqID := w.reqSeq.Add(1)
	if err := w.sendLocked(map[string]any{
		"type":       "session_open",
		"req_id":     reqID,
		"session_id": sessionID,
	}); err != nil {
		w.killLocked()
		return err
	}
	for {
		select {
		case m, ok := <-w.msgs:
			if !ok {
				w.cleanupLocked()
				return errors.New("jscanvas worker exited during session_open")
			}
			if m.Type == "call" && w.pendingRPCs != nil {
				w.pendingRPCs.Add(-1)
				continue
			}
			if m.Type == "ack" && m.ReqID == reqID {
				if !m.OK {
					return errors.New(m.Error)
				}
				return nil
			}
		case <-ctx.Done():
			w.killLocked()
			return ctx.Err()
		}
	}
}

func (w *workerProc) CloseSession(sessionID string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.cmd == nil {
		return
	}
	reqID := w.reqSeq.Add(1)
	_ = w.sendLocked(map[string]any{
		"type":       "session_close",
		"req_id":     reqID,
		"session_id": sessionID,
	})
	timer := time.NewTimer(250 * time.Millisecond)
	defer timer.Stop()
	for {
		select {
		case m, ok := <-w.msgs:
			if !ok {
				w.cleanupLocked()
				return
			}
			if m.Type == "call" && w.pendingRPCs != nil {
				w.pendingRPCs.Add(-1)
				continue
			}
			if m.Type == "ack" && m.ReqID == reqID {
				return
			}
		case <-timer.C:
			return
		}
	}
}

type evalResp struct {
	OK            bool
	Result        any
	Error         string
	ErrorLine     int
	Steps         []StepTrace
	Logs          []string
	LogsTruncated bool
	Done          bool
	Summary       string
	StoreWrites   *storeWrites
	HostCallTime  time.Duration
	TimedOut      bool
	Killed        bool
	// HostBudgetExceeded is true when the last self-bounded host RPC was refused
	// or cut short because the block's paused-time budget ran out.
	HostBudgetExceeded bool
}

const (
	// maxHostRPCPausePerBlock caps the total time one JS block may spend with the
	// eval timer paused (one max-length run_shell plus its ack grace).
	maxHostRPCPausePerBlock = time.Duration(protocol.MaxRunShellTimeoutS+protocol.RunShellAckGraceS+5) * time.Second
	// maxWaitPausePerBlock caps cumulative waitSeconds() time per block so a
	// polling loop yields back to the planner for a fresh screenshot.
	maxWaitPausePerBlock = 75 * time.Second
)

// isSelfBoundedHostRPC reports whether op manages its own deadline in Go so
// the JS eval timer should pause during the RPC instead of killing the worker.
func isSelfBoundedHostRPC(op string) bool {
	switch op {
	case "run_shell", "view_file", "wait_seconds", "browser_act":
		return true
	default:
		return false
	}
}

func (w *workerProc) Eval(
	ctx context.Context,
	sessionID string,
	blockID string,
	code string,
	timeout time.Duration,
	persistBindings bool,
	storeSnapshot map[string]any,
	onCall hostCallHandler,
) (evalResp, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.ensureStartedLocked(ctx); err != nil {
		return evalResp{}, err
	}

	remaining := timeout
	if remaining <= 0 {
		remaining = 15 * time.Second
	}
	timer := time.NewTimer(remaining)
	defer timer.Stop()
	timerStarted := time.Now()

	if storeSnapshot == nil {
		storeSnapshot = map[string]any{}
	}
	reqID := w.reqSeq.Add(1)
	if err := w.sendLocked(map[string]any{
		"type":             "eval",
		"req_id":           reqID,
		"session_id":       sessionID,
		"block_id":         blockID,
		"code":             code,
		"timeout_ms":       timeout.Milliseconds(),
		"persist_bindings": persistBindings,
		"store_snapshot":   storeSnapshot,
	}); err != nil {
		w.killLocked()
		return evalResp{}, err
	}

	var (
		hostTime       time.Duration
		pausedTotal    time.Duration
		waitPaused     time.Duration
		budgetExceeded bool
	)
	for {
		select {
		case m, ok := <-w.msgs:
			if !ok {
				w.cleanupLocked()
				return evalResp{}, errors.New("jscanvas worker crashed during eval")
			}
			switch m.Type {
			case "call":
				var queued int32
				if w.pendingRPCs != nil {
					queued = w.pendingRPCs.Add(-1) + 1
				}
				if m.SessionID != sessionID {
					reply := map[string]any{
						"type":      "reply",
						"call_id":   m.CallID,
						"ok":        false,
						"error":     "stale session call ignored",
						"retryable": false,
					}
					if sendErr := w.sendLocked(reply); sendErr != nil {
						w.killLocked()
						return evalResp{HostCallTime: hostTime, Killed: true}, sendErr
					}
					continue
				}
				if m.ReqID != reqID {
					reply := map[string]any{
						"type":      "reply",
						"call_id":   m.CallID,
						"ok":        false,
						"error":     "stale block call ignored",
						"retryable": false,
					}
					if sendErr := w.sendLocked(reply); sendErr != nil {
						w.killLocked()
						return evalResp{HostCallTime: hostTime, Killed: true}, sendErr
					}
					continue
				}
				if queued > maxPendingRPCs {
					reply := map[string]any{
						"type":      "reply",
						"call_id":   m.CallID,
						"ok":        false,
						"error":     fmt.Sprintf("pending RPC limit exceeded (max %d)", maxPendingRPCs),
						"retryable": false,
					}
					if sendErr := w.sendLocked(reply); sendErr != nil {
						w.killLocked()
						return evalResp{HostCallTime: hostTime, Killed: true}, sendErr
					}
					continue
				}
				t0 := time.Now()
				var (
					data any
					err  error
				)
				hostCap, waitCap := w.maxHostPause, w.maxWaitPause
				if hostCap <= 0 {
					hostCap = maxHostRPCPausePerBlock
				}
				if waitCap <= 0 {
					waitCap = maxWaitPausePerBlock
				}
				pauseBudget := hostCap - pausedTotal
				if m.Op == "wait_seconds" && waitCap-waitPaused < pauseBudget {
					pauseBudget = waitCap - waitPaused
				}
				switch {
				case isSelfBoundedHostRPC(m.Op) && pauseBudget <= 0:
					// Budget spent: fail fast with the eval timer still running so a
					// try/catch polling loop cannot hold the block open.
					err = &rpcError{
						msg: fmt.Sprintf(
							"%s time budget for this run_js block is used up; end the block and continue in the next run_js call",
							m.Op,
						),
						status: "budget_exceeded",
					}
					budgetExceeded = true
				case isSelfBoundedHostRPC(m.Op):
					if !timer.Stop() {
						select {
						case <-timer.C:
						default:
						}
					}
					remaining -= time.Since(timerStarted)
					if remaining < time.Millisecond {
						remaining = time.Millisecond
					}
					rpcCtx, rpcCancel := context.WithTimeout(ctx, pauseBudget)
					tPause := time.Now()
					data, err = onCall(rpcCtx, m.Op, m.Args)
					overBudget := errors.Is(rpcCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil
					rpcCancel()
					paused := time.Since(tPause)
					pausedTotal += paused
					if m.Op == "wait_seconds" {
						waitPaused += paused
					}
					budgetExceeded = overBudget
					if overBudget {
						budgetMsg := fmt.Sprintf(
							"%s exceeded the time budget for this run_js block; end the block and continue in the next run_js call",
							m.Op,
						)
						if err != nil {
							err = &rpcError{msg: budgetMsg, status: "budget_exceeded"}
						} else if out, isMap := data.(map[string]any); isMap {
							// The tool returned its own failure map; say why it was cut.
							out["status"] = "budget_exceeded"
							if prev, _ := out["note"].(string); prev != "" {
								out["note"] = prev + " " + budgetMsg
							} else {
								out["note"] = budgetMsg
							}
						}
					}
					timerStarted = time.Now()
					timer.Reset(remaining)
				default:
					if !timer.Stop() {
						select {
						case <-timer.C:
						default:
						}
					}
					remaining -= time.Since(timerStarted)
					if remaining < time.Millisecond {
						remaining = time.Millisecond
					}
					rpcCtx, rpcCancel := context.WithTimeout(ctx, remaining)
					tCall := time.Now()
					data, err = onCall(rpcCtx, m.Op, m.Args)
					var re *rpcError
					pausedForTakeover := errors.As(err, &re) && re.userTakeover
					rpcTimedOut := errors.Is(rpcCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil && !pausedForTakeover
					rpcCancel()
					if rpcTimedOut {
						w.killLocked()
						return evalResp{
							OK:           false,
							Error:        context.DeadlineExceeded.Error(),
							HostCallTime: hostTime + time.Since(t0),
							TimedOut:     true,
							Killed:       true,
						}, context.DeadlineExceeded
					}
					if !pausedForTakeover {
						remaining -= time.Since(tCall)
					}
					if pausedForTakeover && remaining < 100*time.Millisecond {
						remaining = 100 * time.Millisecond
					} else if remaining < time.Millisecond {
						remaining = time.Millisecond
					}
					// A later host tool that worked supersedes an earlier budget refusal.
					if err == nil && (m.Op == "browser_inspect" || m.Op == "recall_doc") {
						budgetExceeded = false
					}
					timerStarted = time.Now()
					timer.Reset(remaining)
				}
				hostTime += time.Since(t0)
				reply := map[string]any{
					"type":    "reply",
					"call_id": m.CallID,
					"ok":      err == nil,
				}
				if err != nil {
					reply["error"] = err.Error()
					var re *rpcError
					if errors.As(err, &re) {
						reply["retryable"] = re.retryable
						if re.status != "" {
							reply["status"] = re.status
						}
					} else {
						reply["retryable"] = false
					}
				} else {
					reply["data"] = data
				}
				if sendErr := w.sendLocked(reply); sendErr != nil {
					w.killLocked()
					return evalResp{HostCallTime: hostTime, Killed: true}, sendErr
				}
			case "eval_result":
				if m.ReqID != reqID {
					continue
				}
				return evalResp{
					OK:            m.OK,
					Result:        m.Result,
					Error:         m.Error,
					ErrorLine:     m.ErrorLine,
					Steps:         m.Steps,
					Logs:          m.Logs,
					LogsTruncated: m.LogsTruncated,
					Done:          m.Done,
					Summary:       m.Summary,
					StoreWrites:   m.StoreWrites,
					HostCallTime:  hostTime,

					HostBudgetExceeded: budgetExceeded,
				}, nil
			}
		case <-ctx.Done():
			w.killLocked()
			return evalResp{
				OK:           false,
				Error:        ctx.Err().Error(),
				HostCallTime: hostTime,
				TimedOut:     false,
				Killed:       true,
			}, ctx.Err()
		case <-timer.C:
			// Kill the worker so synchronous CPU infinite loops (while(true){}) cannot
			// pin a core or hang subsequent turns.
			w.killLocked()
			return evalResp{
				OK:           false,
				Error:        context.DeadlineExceeded.Error(),
				HostCallTime: hostTime,
				TimedOut:     true,
				Killed:       true,
			}, context.DeadlineExceeded
		}
	}
}

func (w *workerProc) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.closed = true
	w.killLocked()
	return nil
}

func nextSessionID(n int64) string {
	return "s" + strconv.FormatInt(n, 10)
}
