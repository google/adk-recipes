# Copyright 2026 Google LLC
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.


"""Python reference helpers for tests of `ambient_quality_agent.tools.ingestion.sampling`.

Re-exports the production Python weight calculation from `sampling` and adds
`draw_priority_sample` taking an explicit `random.Random` for Monte Carlo tests.
"""

from __future__ import annotations

import random
from collections.abc import Sequence

from ambient_quality_agent.tools.ingestion.sampling import (
    TrajectoryMeasures,
    compute_percentiles,
    compute_tail_score,
    compute_weights,
)

__all__ = [
    "TrajectoryMeasures",
    "compute_percentiles",
    "compute_tail_score",
    "compute_weights",
    "draw_priority_sample",
]


def draw_priority_sample(
    weights: Sequence[float], limit: int, rng: random.Random
) -> list[tuple[int, float]]:
    """Draws a priority sample, as the SQL does with random keys from `rng`.

    Args:
        weights: Every candidate's weight, each at least 1.
        limit: The budget.
        rng: Source of the random keys.

    Returns:
        ``(index, inclusion_probability)`` for each picked candidate, highest
        priority first.
    """
    # 1 - random() lies in (0, 1], the range of the SQL key.
    priorities = sorted(
        (
            (weight / (1 - rng.random()), index)
            for index, weight in enumerate(weights)
        ),
        reverse=True,
    )
    kept = priorities[:limit]
    if len(priorities) <= limit:
        return [(index, 1.0) for _, index in kept]
    threshold = priorities[limit][0]
    return [(index, min(1.0, weights[index] / threshold)) for _, index in kept]
