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

"""Decoders for column values that BigQuery returns in different encodings.

The same column reaches the row types in different encodings, depending on the
client that ran the query: the BigQuery Python client returns JSON columns as
decoded objects and INT64 columns as ints, while `bq --format=json` returns
JSON columns as text and INT64 columns as decimal strings. These decoders
accept both, and the row types share them. Log entries from the Cloud Logging
API carry RFC 3339 timestamps with nanosecond precision, which
`parse_rfc3339_nanos` decodes.
"""

from __future__ import annotations

import datetime
import json
import re
from collections.abc import Mapping
from typing import Any

_DECIMAL_PATTERN = re.compile(r"-?[0-9]+")
_RFC3339_PATTERN = re.compile(
    r"(?P<date>[0-9]{4}-[0-9]{2}-[0-9]{2})[Tt]"
    r"(?P<time>[0-9]{2}:[0-9]{2}:[0-9]{2})"
    r"(?:\.(?P<fraction>[0-9]{1,9}))?"
    r"(?:[Zz]|(?P<offset_sign>[+-])(?P<offset>[0-9]{2}:[0-9]{2}))"
)
_EPOCH = datetime.datetime(1970, 1, 1, tzinfo=datetime.UTC)
_NANOS_PER_SECOND = 1_000_000_000
_FRACTION_DIGITS = 9


def parse_required_str(value: Any, column: str, row_label: str) -> str:
    """Validates a required, non-empty string column.

    Args:
        value: The column value.
        column: The column name, for the error message.
        row_label: The row that holds the value, such as "span 'ID'", for the
            error message.

    Returns:
        The string value.

    Raises:
        ValueError: The value is missing, empty or not a string.
    """
    if not isinstance(value, str) or not value:
        raise ValueError(
            f"{row_label}: column {column!r} must be a non-empty string,"
            f" got {value!r}"
        )
    return value


def parse_optional_str(value: Any, column: str, row_label: str) -> str:
    """Validates an optional string column.

    Args:
        value: The column value.
        column: The column name, for the error message.
        row_label: The row that holds the value, such as "span 'ID'", for the
            error message.

    Returns:
        The string value; empty when the value is None.

    Raises:
        ValueError: The value is neither None nor a string.
    """
    if value is None:
        return ""
    if not isinstance(value, str):
        raise ValueError(
            f"{row_label}: column {column!r} must be a string, got {value!r}"
        )
    return value


def parse_int(
    value: Any, column: str, row_label: str, default: int | None = None
) -> int:
    """Decodes an INT64 column given as an int or a decimal string.

    The BigQuery REST API, and so `bq --format=json`, returns INT64 values as
    strings. This keeps nanosecond timestamps exact, because JSON numbers lose
    precision above 2**53.

    Args:
        value: The column value.
        column: The column name, for the error message.
        row_label: The row that holds the value, such as "span 'ID'", for the
            error message.
        default: The value for a missing column; None makes it required.

    Returns:
        The integer value.

    Raises:
        ValueError: The value is malformed, or missing and required.
    """
    if value is None and default is not None:
        return default
    if isinstance(value, int) and not isinstance(value, bool):
        return value
    if isinstance(value, str) and _DECIMAL_PATTERN.fullmatch(value):
        return int(value)
    raise ValueError(
        f"{row_label}: column {column!r} must be an integer or a decimal string,"
        f" got {value!r}"
    )


def parse_rfc3339_nanos(value: Any, column: str, row_label: str) -> int:
    """Decodes an RFC 3339 timestamp with full nanosecond precision.

    `datetime` keeps only microseconds, so the fraction is parsed separately.

    Args:
        value: The timestamp text, such as `2026-01-01T00:00:00.123456789Z`
            or `2026-01-01T02:00:00.5+02:00`, with up to nine fractional
            digits.
        column: The column name, for the error message.
        row_label: The row that holds the value, such as "span 'ID'", for the
            error message.

    Returns:
        The time in nanoseconds since the epoch.

    Raises:
        ValueError: The value is missing, not a string, or not a valid
            RFC 3339 timestamp.
    """
    match = (
        _RFC3339_PATTERN.fullmatch(value) if isinstance(value, str) else None
    )
    if match is None:
        raise ValueError(
            f"{row_label}: column {column!r} must be an RFC 3339 timestamp,"
            f" got {value!r}"
        )
    offset = match.group("offset") or "00:00"
    try:
        moment = datetime.datetime.fromisoformat(
            f"{match.group('date')}T{match.group('time')}"
            f"{match.group('offset_sign') or '+'}{offset}"
        )
    except ValueError as exc:
        raise ValueError(
            f"{row_label}: column {column!r} holds an invalid date or time:"
            f" {value!r}"
        ) from exc
    seconds = (moment - _EPOCH) // datetime.timedelta(seconds=1)
    fraction = (match.group("fraction") or "").ljust(_FRACTION_DIGITS, "0")
    return seconds * _NANOS_PER_SECOND + int(fraction)


def parse_json_object(
    value: Any, column: str, row_label: str
) -> dict[str, Any]:
    """Decodes a JSON column given as an object or as JSON text.

    Args:
        value: The column value.
        column: The column name, for the error message.
        row_label: The row that holds the value, such as "span 'ID'", for the
            error message.

    Returns:
        The decoded object; empty when the value is None.

    Raises:
        ValueError: The text is not valid JSON, or the value is not an object.
    """
    if value is None:
        return {}
    if isinstance(value, str):
        try:
            value = json.loads(value)
        except json.JSONDecodeError as exc:
            raise ValueError(
                f"{row_label}: column {column!r} is not valid JSON: {exc}"
            ) from exc
    if not isinstance(value, Mapping):
        raise ValueError(
            f"{row_label}: column {column!r} must be a JSON object, got {value!r}"
        )
    return dict(value)


def parse_record(value: Any, column: str, row_label: str) -> Mapping[str, Any]:
    """Validates a RECORD column.

    Args:
        value: The column value.
        column: The column name, for the error message.
        row_label: The row that holds the value, such as "span 'ID'", for the
            error message.

    Returns:
        The record; empty when the value is None.

    Raises:
        ValueError: The value is neither None nor an object.
    """
    if value is None:
        return {}
    if not isinstance(value, Mapping):
        raise ValueError(
            f"{row_label}: column {column!r} must be a record, got {value!r}"
        )
    return value
