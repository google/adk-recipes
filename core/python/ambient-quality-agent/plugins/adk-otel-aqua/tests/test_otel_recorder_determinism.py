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

"""Tests for the removal of machine paths and memory addresses from recordings."""

from __future__ import annotations

import pytest
from adk_otel_recorder.determinism import (
    build_machine_path_replacements,
    replace_machine_paths_and_addresses,
)

_VENV = "/home/u/.cache/adk-otel-recorder/venvs/adk2.13-genai1.3-abc"
_SITE_PACKAGES = f"{_VENV}/lib/python3.12/site-packages"
_PYTHON = "/home/u/.local/share/uv/python/cpython-3.12.13-linux-x86_64-gnu"
_REPO = "/work/ambient-quality-agent"
_REPLACEMENTS = build_machine_path_replacements(
    {
        _SITE_PACKAGES: "<site-packages>",
        _VENV: "<venv>",
        _PYTHON: "<python>",
        _REPO: "<repo>",
    }
)


def test_a_nested_path_is_replaced_before_its_parent() -> None:
    text = f"{_SITE_PACKAGES}/m.py {_VENV}/bin/python {_VENV}"

    assert replace_machine_paths_and_addresses(text, _REPLACEMENTS) == (
        "<site-packages>/m.py <venv>/bin/python <venv>"
    )


def test_nested_prefixes_get_the_placeholder_of_the_longest_match() -> None:
    replacements = build_machine_path_replacements(
        {"/usr": "<python>", "/usr/lib": "<lib>", "/usr/lib/x": "<x>"}
    )
    text = "/usr/lib/x/a /usr/lib/b /usr/c /usr/lib/xy"

    assert replace_machine_paths_and_addresses(text, replacements) == (
        "<x>/a <lib>/b <python>/c <lib>/xy"
    )


def test_a_path_is_not_replaced_inside_a_longer_path_component() -> None:
    replacements = build_machine_path_replacements({"/usr": "<python>"})
    text = "/users/x /usr"

    assert replace_machine_paths_and_addresses(text, replacements) == (
        "/users/x <python>"
    )


@pytest.mark.parametrize(
    "boundary", ["/bin", '"', "'", " ", "\t", "\n", ":3", ""]
)
def test_a_path_is_replaced_before_every_boundary(boundary: str) -> None:
    replacements = build_machine_path_replacements({"/usr": "<python>"})

    assert (
        replace_machine_paths_and_addresses(f"/usr{boundary}", replacements)
        == f"<python>{boundary}"
    )


def test_every_machine_path_in_a_stacktrace_is_replaced() -> None:
    stacktrace = (
        "Traceback (most recent call last):\n"
        f'  File "{_SITE_PACKAGES}/google/adk/runners.py", line 10, in run\n'
        f'  File "{_PYTHON}/lib/python3.12/asyncio/tasks.py", line 5, in step\n'
        f'  File "{_VENV}/bin/python", line 1, in <module>\n'
        f'  File "{_REPO}/plugins/adk-otel-aqua/scenarios/a/script.py", line 2\n'
        "RuntimeError: failed\n"
    )

    assert replace_machine_paths_and_addresses(stacktrace, _REPLACEMENTS) == (
        "Traceback (most recent call last):\n"
        '  File "<site-packages>/google/adk/runners.py", line 10, in run\n'
        '  File "<python>/lib/python3.12/asyncio/tasks.py", line 5, in step\n'
        '  File "<venv>/bin/python", line 1, in <module>\n'
        '  File "<repo>/plugins/adk-otel-aqua/scenarios/a/script.py", line 2\n'
        "RuntimeError: failed\n"
    )


def test_memory_addresses_in_reprs_are_replaced() -> None:
    text = (
        "<Tool object at 0x7f3a2b1c4d50> Tool(id=0x55d0c0ffee00)"
        " (0x7fffdeadbeef)"
    )

    assert replace_machine_paths_and_addresses(text, _REPLACEMENTS) == (
        "<Tool object at 0x<address>> Tool(id=0x<address>) (0x<address>)"
    )


def test_hex_inside_base64_and_short_hex_values_are_kept() -> None:
    base64_data = "iVBORw0KGgo/0x7f3a2b1c4d50+0x7f3a2b1c4d50AAA=="
    short_hex = "status 0x1f and 0xabc"

    assert (
        replace_machine_paths_and_addresses(base64_data, _REPLACEMENTS)
        == base64_data
    )
    assert (
        replace_machine_paths_and_addresses(short_hex, _REPLACEMENTS)
        == short_hex
    )


def test_strings_are_normalized_at_any_depth_and_keys_are_kept() -> None:
    document = {
        "spans": [
            {
                "attributes": {
                    f"{_REPO}/key": f"{_REPO}/value",
                    "count": "3",
                    "ratio": 0.5,
                    "flag": True,
                    "missing": None,
                },
                "events": [{"attributes": {"repr": "<x at 0x7f3a2b1c4d50>"}}],
            }
        ],
        "payloads": {"memory://a": f'{{"path": "{_SITE_PACKAGES}/m.py"}}'},
    }

    assert replace_machine_paths_and_addresses(document, _REPLACEMENTS) == {
        "spans": [
            {
                "attributes": {
                    f"{_REPO}/key": "<repo>/value",
                    "count": "3",
                    "ratio": 0.5,
                    "flag": True,
                    "missing": None,
                },
                "events": [{"attributes": {"repr": "<x at 0x<address>>"}}],
            }
        ],
        "payloads": {"memory://a": '{"path": "<site-packages>/m.py"}'},
    }
