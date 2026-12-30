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
	"os"
	"strings"

	"github.com/google/adk-recipes/core/go/computer-use/internal/decisions"
	"github.com/google/adk-recipes/core/go/computer-use/internal/protocol"
)

// DefaultLiveModel is the default streaming voice ears model (gemini-transcribe-live-1).
const DefaultLiveModel = DefaultTranscribeLiveModel

// CoreModelRoster describes the Decision-first 4-model core runtime roster:
//   - Ears:        gemini-transcribe-live-1 (real-time voice / VAD / barge-in)
//   - RouterGate:  gemini-decision-2        (sub-200ms routing, click chokepoint, safety, step_done)
//   - MiddleActor: gemini-3.5-flash-lite    (0-thought fast middle actor before sticky Helium escalation)
//   - Planner:     gemini-helium            (Planner HTTP streaming, supervisor, deep reasoning)
//
// In addition, gemini-4-neon (DefaultRescueModel) is enabled by default as the
// once-per-turn rescue actor (ResolveEscalationModel), failing over to gemini-helium.
type CoreModelRoster struct {
	Ears        string `json:"ears"`
	RouterGate  string `json:"router_gate"`
	MiddleActor string `json:"middle_actor,omitempty"`
	Planner     string `json:"planner"`
}

// ResolveCoreModelRoster resolves the active core roster for settings.
func ResolveCoreModelRoster(settings protocol.Settings) CoreModelRoster {
	ears := firstNonEmpty(
		strings.TrimSpace(settings.LiveModel),
		strings.TrimSpace(os.Getenv("ADK_COMPUTER_USE_LIVE_MODEL")),
		DefaultLiveModel,
	)
	routerGate := firstNonEmpty(
		strings.TrimSpace(os.Getenv("ADK_COMPUTER_USE_DECISIONS_MODEL")),
		decisions.DefaultModel,
	)
	middleActor := ""
	if flashLiteMiddleEnabled() {
		middleActor = FlashLiteMiddleModel
	}
	planner := firstNonEmpty(
		strings.TrimSpace(settings.PlannerModel),
		ResolveComplexModel(),
	)
	return CoreModelRoster{
		Ears:        ears,
		RouterGate:  routerGate,
		MiddleActor: middleActor,
		Planner:     planner,
	}
}
