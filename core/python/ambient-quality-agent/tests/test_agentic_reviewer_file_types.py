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

"""Tests for the MIME type helpers of the agentic reviewer."""

from __future__ import annotations

from collections.abc import Iterable

import pytest
from ambient_quality_agent.tools.review.agentic_reviewer import file_types


@pytest.mark.parametrize(
    ("mime_types", "expected"),
    [
        pytest.param([], False, id="empty"),
        pytest.param([None], False, id="none_only"),
        pytest.param([None, "image/png"], True, id="none_and_accepted"),
        pytest.param(["IMAGE/PNG; charset=x"], True, id="case_and_parameters"),
        pytest.param(["image/png/extra"], False, id="malformed"),
        pytest.param(["application/octet-stream", ""], False, id="refused"),
        pytest.param(["application/zip", "audio/ogg"], True, id="audio"),
        pytest.param(["video/mp4"], True, id="video"),
        pytest.param(["audio/"], False, id="prefix_without_subtype"),
    ],
)
def test_has_accepted_mime_type(
    mime_types: Iterable[str | None], expected: bool
) -> None:
    assert file_types.has_accepted_mime_type(mime_types) is expected


@pytest.mark.parametrize(
    ("mime_type", "expected"),
    [
        pytest.param(None, "", id="none"),
        pytest.param("", "", id="empty"),
        pytest.param(" Text/Plain ; charset=utf-8", "text/plain", id="full"),
    ],
)
def test_normalize_mime_type(mime_type: str | None, expected: str) -> None:
    assert file_types.normalize_mime_type(mime_type) == expected
