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

//go:build linux

package linux

import (
	"context"
	"errors"
	"regexp"
	"strings"
)

var atspiBusAddrRe = regexp.MustCompile(`'([^']+)'`)

// ScanATSPIControls queries the Linux AT-SPI2 accessibility bus (org.a11y.Bus)
// for interactive, non-password controls in the active application, returning
// up to 32 normalized 0..1000 controls. Degrades gracefully when AT-SPI2 is
// disabled or unavailable.
func ScanATSPIControls(ctx context.Context, runner CommandRunner, screenW, screenH int) ([]LinuxControl, error) {
	if runner == nil {
		return nil, errors.New("nil CommandRunner")
	}
	if screenW <= 0 || screenH <= 0 {
		return nil, nil
	}
	// Resolve the dedicated AT-SPI2 D-Bus address from org.a11y.Bus.
	busOut, err := runner.Run(ctx, "gdbus", "call", "--session",
		"--dest", "org.a11y.Bus",
		"--object-path", "/org/a11y/bus",
		"--method", "org.a11y.Bus.GetAddress")
	if err != nil {
		return nil, err
	}
	m := atspiBusAddrRe.FindStringSubmatch(string(busOut))
	if len(m) < 2 || strings.TrimSpace(m[1]) == "" {
		return nil, errors.New("org.a11y.Bus returned empty address")
	}
	a11yAddr := strings.TrimSpace(m[1])

	// Query top-level registry children on the AT-SPI2 bus via gdbus.
	// Never reads org.a11y.atspi.Text or password fields.
	out, err := runner.Run(ctx, "gdbus", "call", "--address", a11yAddr,
		"--dest", "org.a11y.atspi.Registry",
		"--object-path", "/org/a11y/atspi/accessible/root",
		"--method", "org.freedesktop.DBus.Properties.Get",
		"org.a11y.atspi.Accessible", "ChildCount")
	if err != nil || strings.TrimSpace(string(out)) == "" {
		return nil, err
	}
	return ParseATSPIControlsLines(string(out), screenW, screenH), nil
}
