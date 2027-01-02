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

package live

import (
	"fmt"
	"strings"

	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
)

func (r *Planner) hasVisibleModalDialog() bool {
	if r == nil || r.cfg.Executor == nil {
		return false
	}
	return strings.TrimSpace(r.cfg.Executor.CurrentFrameInfo().DialogText) != ""
}

func formatActiveOverlays(snap protocol.OverlaySnapshot) string {
	var sections []string
	if len(snap.Cards) > 0 {
		items := make([]string, 0, len(snap.Cards))
		for _, c := range snap.Cards {
			var bodyParts []string
			for _, b := range c.Blocks {
				switch {
				case b.Text != nil && strings.TrimSpace(b.Text.Text) != "":
					bodyParts = append(bodyParts, strings.TrimSpace(b.Text.Text))
				case b.List != nil && len(b.List.Items) > 0:
					bodyParts = append(bodyParts, strings.Join(b.List.Items, "; "))
				case b.KV != nil && len(b.KV.Items) > 0:
					for _, kv := range b.KV.Items {
						bodyParts = append(bodyParts, kv.Key+": "+kv.Value)
					}
				}
			}
			body := strings.Join(bodyParts, " | ")
			if len(body) > 180 {
				body = body[:180] + "..."
			}
			items = append(items, fmt.Sprintf("id=%s title=%q body=%q accent=%s", c.ID, c.Title, body, c.AccentColor))
		}
		sections = append(sections, "cards=["+strings.Join(items, ", ")+"]")
	}
	if len(snap.Annotations) > 0 {
		items := make([]string, 0, len(snap.Annotations))
		for _, a := range snap.Annotations {
			lbl := strings.TrimSpace(a.Label)
			if lbl == "" {
				lbl = string(a.Kind)
			}
			items = append(items, fmt.Sprintf("label=%q (%d,%d)", lbl, a.X, a.Y))
		}
		sections = append(sections, "annotations=["+strings.Join(items, ", ")+"]")
	}
	if snap.Banner != nil && strings.TrimSpace(snap.Banner.Text) != "" {
		sections = append(sections, fmt.Sprintf("texts=[%q]", strings.TrimSpace(snap.Banner.Text)))
	}
	if len(sections) == 0 {
		return ""
	}
	return "Active overlays: " + strings.Join(sections, " ")
}
