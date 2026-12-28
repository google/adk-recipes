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

// Command adk-computer-use-evals runs the ADK-compatible HTTP/SSE evaluation target
// server for ADK Computer Use. It supports both:
//
//   - Direct invocation: `go run ./evals --addr 127.0.0.1:18484`
//   - `agents-cli eval run` auto-boot: `go run . web --port 18080 ...`
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/google/adk-recipes/contrib/go/computer-use/evals/computer_use_eval_agent"
)

func main() {
	addr, liveDecisions := parseArgs(os.Args[1:])

	srv := evalagent.NewServer(evalagent.Config{
		AppName:       "computer_use",
		LiveDecisions: liveDecisions,
	})
	defer srv.Close()

	httpSrv := &http.Server{
		Addr:              addr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		WriteTimeout:      10 * time.Minute,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	go func() {
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutCtx)
	}()

	log.Printf(
		"adk-computer-use eval target listening on http://%s (app=computer_use, live_decisions=%v)",
		addr,
		liveDecisions,
	)
	if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatalf("adk-computer-use eval server failed: %v", err)
	}
}

func parseArgs(args []string) (addr string, liveDecisions bool) {
	liveDecisions = envBool("ADK_COMPUTER_USE_EVAL_LIVE_DECISIONS")
	port := 18484

	// Support `agents-cli` Go launcher: `go run . web --port <N> --write-timeout 10m api -path_prefix / a2a appinfo`.
	if len(args) > 0 && args[0] == "web" {
		for i := 1; i < len(args); i++ {
			a := args[i]
			switch {
			case a == "--port" || a == "-port":
				if i+1 < len(args) {
					_, _ = fmt.Sscanf(args[i+1], "%d", &port)
					i++
				}
			case strings.HasPrefix(a, "--port="):
				_, _ = fmt.Sscanf(strings.TrimPrefix(a, "--port="), "%d", &port)
			case a == "--live-decisions":
				liveDecisions = true
			}
		}
		return fmt.Sprintf("127.0.0.1:%d", port), liveDecisions
	}

	fs := flag.NewFlagSet("adk-computer-use-evals", flag.ExitOnError)
	addrFlag := fs.String("addr", "127.0.0.1:18484", "HTTP listen address")
	liveFlag := fs.Bool(
		"live-decisions",
		liveDecisions,
		"Use live Google AI Studio Decisions API (GEMINI_API_KEY) instead of local loopback classifier",
	)
	_ = fs.Parse(args)
	return *addrFlag, *liveFlag
}

func envBool(key string) bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv(key)))
	return v == "1" || v == "true" || v == "yes"
}
