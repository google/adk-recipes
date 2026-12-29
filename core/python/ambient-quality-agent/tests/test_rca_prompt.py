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

"""Tests for reading the insight ID from a diagnosis prompt."""

from __future__ import annotations

import pytest
from ambient_quality_shared.rca_prompt import parse_insight_id_from_prompt


@pytest.mark.parametrize(
    ("text", "expected"),
    [
        ('Diagnose insight ins-42 ("Tool timeouts") and find…', "ins-42"),
        ('  Diagnose insight ins-42 ("Tool timeouts")', "ins-42"),
        ("Diagnose insight ins-42 without a label", None),
        ("What is insight ins-42 about?", None),
        ("", None),
        (None, None),
    ],
)
def test_the_insight_id_is_read_only_from_a_diagnosis_prompt(
    text: str | None, expected: str | None
) -> None:
    assert parse_insight_id_from_prompt(text) == expected
