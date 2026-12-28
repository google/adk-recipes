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

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"strings"

	"github.com/google/adk-recipes/contrib/go/computer-use/internal/host/cdp"
	"github.com/google/adk-recipes/contrib/go/computer-use/internal/host/linux"
)

func init() {
	RegisterHost("linux", runHostLinux)
	RegisterHost("sandbox", runHostSandbox)
}

func runHostLinux(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("host linux", flag.ContinueOnError)
	serverURL := fs.String(
		"server",
		defaultServerURL(),
		"ADK Computer Use server base URL (env: ADK_COMPUTER_USE_SERVER)",
	)
	name := fs.String("name", "", "Display name for this Linux host (defaults to hostname)")
	overlay := fs.Bool("overlay", false, "Launch optional frameless Chrome HUD overlay window")
	autoStart := fs.Bool("start", false, "Automatically start an ADK Computer Use Live session upon connecting")
	doctor := fs.Bool("doctor", false, "Run Linux host environment diagnostics and exit")

	if err := fs.Parse(args); err != nil {
		return err
	}

	nativeOverlay := false
	switch strings.ToLower(strings.TrimSpace(os.Getenv("ADK_COMPUTER_USE_NATIVE_OVERLAY"))) {
	case "1", "true", "on", "yes":
		nativeOverlay = true
	}

	h := linux.New(linux.Config{
		ServerURL:     *serverURL,
		Name:          *name,
		DataDir:       strings.TrimSpace(os.Getenv("ADK_COMPUTER_USE_DATA_DIR")),
		LaunchOverlay: *overlay,
		NativeOverlay: nativeOverlay,
		AutoStart:     *autoStart,
	})
	if *doctor {
		checks := h.Doctor()
		failed := 0
		for _, chk := range checks {
			status := "OK"
			if !chk.OK {
				status = "FAIL"
				failed++
			}
			fmt.Printf("[%s] %s: %s\n", status, chk.Name, chk.Detail)
			if !chk.OK && chk.FixHint != "" {
				fmt.Printf("       hint: %s\n", chk.FixHint)
			}
		}
		if failed > 0 {
			return fmt.Errorf("%d linux host doctor check(s) failed", failed)
		}
		return nil
	}

	ts := h.Tools()
	log.Printf("adk-computer-use host linux starting (server=%s display=%s capture=%s input=%s window=%s start=%v)",
		*serverURL, ts.DisplayServer, ts.CaptureTool, ts.InputTool, ts.WindowTool, *autoStart)

	err := h.Run(ctx)
	if errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

func runHostSandbox(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("host sandbox", flag.ContinueOnError)
	serverURL := fs.String(
		"server",
		defaultServerURL(),
		"ADK Computer Use server base URL (env: ADK_COMPUTER_USE_SERVER)",
	)
	fixture := fs.String(
		"fixture",
		"/2048",
		"Initial URL (http/https) or built-in fixture path (e.g. /2048, /studio, /mail, /photobooth, /adversarial)",
	)
	name := fs.String("name", "chrome-cdp-sandbox", "Display name for the Chrome CDP sandbox host")
	headless := fs.Bool("headless", true, "Run isolated Chrome in headless mode")

	if err := fs.Parse(args); err != nil {
		return err
	}

	fixtureSrv := cdp.NewFixtureServer(*serverURL)
	fixtureBase, err := fixtureSrv.Start()
	if err != nil {
		return fmt.Errorf("start fixture server: %w", err)
	}
	defer func() { _ = fixtureSrv.Close() }()

	h, err := cdp.Launch(ctx, cdp.Config{
		ServerURL:        *serverURL,
		Name:             *name,
		Headless:         headless,
		AutoApproveLocal: true,
	})
	if err != nil {
		return fmt.Errorf("launch isolated Chrome CDP host: %w", err)
	}
	defer func() { _ = h.Close() }()

	target := strings.TrimSpace(*fixture)
	if target == "" {
		target = "/2048"
	}
	var targetURL string
	if strings.HasPrefix(target, "http://") || strings.HasPrefix(target, "https://") {
		targetURL = target
	} else {
		if !strings.HasPrefix(target, "/") {
			target = "/" + target
		}
		targetURL = fixtureBase + target
	}

	if err := h.Navigate(ctx, targetURL); err != nil {
		return fmt.Errorf("navigate to fixture %q: %w", targetURL, err)
	}

	log.Printf(
		"adk-computer-use host sandbox running (server=%s fixture=%s profile=%s)",
		*serverURL,
		targetURL,
		h.UserDataDir(),
	)
	err = h.PairAndRun(ctx)
	if errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}
