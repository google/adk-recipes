# Copyright 2027 Google LLC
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

"""Unit tests for deterministic DLQ gate logic."""

import pytest

from conftest import load_agent_module


@pytest.mark.parametrize(
    ("status_code", "retry_count", "schema_valid", "is_duplicate", "expected"),
    [
        (200, 0, True, True, "DROP_DUPLICATE"),
        (500, 1, False, False, "QUARANTINE_SCHEMA_MISMATCH"),
        (401, 0, True, False, "ROTATE_AUTH_OR_ESCALATE"),
        (403, 2, True, False, "ROTATE_AUTH_OR_ESCALATE"),
        (429, 2, True, False, "RETRY_BACKOFF"),
        (503, 4, True, False, "RETRY_BACKOFF"),
        (503, 5, True, False, "ROTATE_AUTH_OR_ESCALATE"),
    ],
)
def test_classify_dlq_gate(
    status_code, retry_count, schema_valid, is_duplicate, expected
):
    module = load_agent_module()
    result = module.classify_dlq_gate(
        status_code=status_code,
        retry_count=retry_count,
        schema_valid=schema_valid,
        is_duplicate=is_duplicate,
    )
    assert result == expected
