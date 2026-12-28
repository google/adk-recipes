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
	"testing"

	"github.com/google/adk-recipes/contrib/go/computer-use/internal/decisions/clickdriver"
)

func TestDecisionHandsMeetsConfidence(t *testing.T) {
	t.Parallel()

	denseClick := clickdriver.ClickPrediction{
		Action:     "click",
		Confidence: 0.31,
		KindProb:   0.87,
		ItemProb:   0.31,
		ItemMargin: 0.14,
		RiskyProb:  0.09,
	}

	cases := []struct {
		name     string
		pred     clickdriver.ClickPrediction
		boxCount int
		want     bool
	}{
		{
			name:     "dense_57_boxes_low_risk_click_accepted",
			pred:     denseClick,
			boxCount: 57,
			want:     true,
		},
		{
			name: "dense_risk_above_012_rejected",
			pred: func() clickdriver.ClickPrediction {
				p := denseClick
				p.RiskyProb = 0.14
				return p
			}(),
			boxCount: 57,
			want:     false,
		},
		{
			name: "dense_secret_control_rejected",
			pred: func() clickdriver.ClickPrediction {
				p := denseClick
				p.PickedSecret = true
				return p
			}(),
			boxCount: 57,
			want:     false,
		},
		{
			name: "dense_submit_control_rejected",
			pred: func() clickdriver.ClickPrediction {
				p := denseClick
				p.PickedSubmit = true
				return p
			}(),
			boxCount: 57,
			want:     false,
		},
		{
			name: "dense_narrow_item_margin_rejected",
			pred: func() clickdriver.ClickPrediction {
				p := denseClick
				p.ItemMargin = 0.05
				return p
			}(),
			boxCount: 57,
			want:     false,
		},
		{
			name:     "sparse_10_boxes_rejected",
			pred:     denseClick,
			boxCount: 10,
			want:     false,
		},
		{
			name: "dense_low_kind_prob_rejected",
			pred: func() clickdriver.ClickPrediction {
				p := denseClick
				p.KindProb = 0.60
				return p
			}(),
			boxCount: 57,
			want:     false,
		},
		{
			name: "dense_low_item_prob_rejected",
			pred: func() clickdriver.ClickPrediction {
				p := denseClick
				p.ItemProb = 0.27
				p.Confidence = 0.27
				return p
			}(),
			boxCount: 57,
			want:     false,
		},
		{
			name: "dense_done_action_rejected",
			pred: func() clickdriver.ClickPrediction {
				p := denseClick
				p.Action = "done"
				return p
			}(),
			boxCount: 57,
			want:     false,
		},
		{
			name: "dense_run_slot_action_rejected",
			pred: func() clickdriver.ClickPrediction {
				p := denseClick
				p.Action = "run_slot"
				return p
			}(),
			boxCount: 57,
			want:     false,
		},
		{
			name: "standard_confidence_floor_accepted",
			pred: clickdriver.ClickPrediction{
				Action:     "click",
				Confidence: decisionHandsMinConf,
			},
			boxCount: 3,
			want:     true,
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := decisionHandsMeetsConfidence(tc.pred, tc.boxCount); got != tc.want {
				t.Fatalf("decisionHandsMeetsConfidence(%+v, %d) = %v, want %v", tc.pred, tc.boxCount, got, tc.want)
			}
		})
	}
}
