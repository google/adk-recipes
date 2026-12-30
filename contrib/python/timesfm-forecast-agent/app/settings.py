# Copyright 2026 Google LLC
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     https://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

"""Deployment settings, read from environment variables.

The documented values live only in .env.example (house rule H26: no defaults
in code). app/__init__.py loads .env, the container image ships .env.example
as .env, and tests load .env.example from tests/conftest.py, so a deployment
normally has every value.

Settings are read on first use, never at import, and reading them never
raises. A missing, placeholder or invalid value is recorded in
`Settings.problems` for check_setup to report, and its field is None (or
False for a switch). Callers refuse to go on when a value they need is None.
CI boots the recipe container with only the .env.example values, so nothing
here may fail there.
"""

from __future__ import annotations

import dataclasses
import functools
import logging
import math
import os
import re

logger = logging.getLogger(__name__)

PLACEHOLDER_PREFIX = "<TODO"
BYTES_PER_GB = 1e9
TIMESFM_VERSIONS = ("2.5", "3.0")
_TIMESFM_VERSIONS_AND_OR = " and/or ".join(f'"{v}"' for v in TIMESFM_VERSIONS)
_TIMESFM_VERSIONS_OR = " or ".join(f'"{v}"' for v in TIMESFM_VERSIONS)
TRUE_WORDS = ("1", "true", "yes", "on")
FALSE_WORDS = ("0", "false", "no", "off")


@dataclasses.dataclass(frozen=True)
class Settings:
    """Typed view of the recipe's environment variables."""

    project: str | None
    bucket: str | None
    model_name: str | None
    parse_retry_limit: int | None
    reading_retry_limit: int | None
    timesfm_versions: tuple[str, ...]
    arima_workers: int | None
    timesfm_default_version: str | None
    fake_backends: bool
    bq_auto_approve_bytes: int | None
    bq_max_bytes: int | None
    problems: tuple[str, ...]

    @property
    def ok(self) -> bool:
        return not self.problems

    def spec_defaults(self) -> dict:
        """Deployment defaults for spec.with_defaults() (only the set ones)."""
        out: dict = {}
        if self.timesfm_default_version:
            out["timesfm_version"] = self.timesfm_default_version
        if self.bq_max_bytes:
            out["max_gb"] = self.bq_max_bytes / BYTES_PER_GB
        return out

    def scan_cap_bytes(self, spec: dict) -> int | None:
        """BigQuery scan cap for a spec: BQ_MAX_BYTES, lowered by the spec.

        A spec's data_source.max_gb can lower the deployment cap, never raise
        it. None when BQ_MAX_BYTES is not configured, and 0 when max_gb is
        not a positive, finite number: no scan may run in either case.
        """
        if self.bq_max_bytes is None:
            return None
        max_gb = (spec.get("data_source") or {}).get("max_gb")
        if max_gb is None:
            return self.bq_max_bytes
        if isinstance(max_gb, bool):
            return 0
        try:
            gb = float(max_gb)
        except (TypeError, ValueError):
            return 0
        if not math.isfinite(gb) or gb <= 0:
            return 0
        return min(self.bq_max_bytes, int(gb * BYTES_PER_GB))

    def timesfm_settings(self) -> dict:
        """Deployment settings for core.timesfm_model.load_forecaster()."""
        return {"versions": self.timesfm_versions}


def _clean(value: str | None) -> str | None:
    """None for unset, empty or placeholder values; else the stripped value."""
    if value is None:
        return None
    value = value.strip()
    if not value or value.startswith(PLACEHOLDER_PREFIX):
        return None
    return value


def _unset(name: str, problems: list[str]) -> None:
    problems.append(f"{name} is not set; copy its value from .env.example.")


def _text(name: str, raw: str | None, problems: list[str]) -> str | None:
    value = _clean(raw)
    if value is None:
        _unset(name, problems)
    return value


def _int(
    name: str, raw: str | None, problems: list[str], minimum: int = 0
) -> int | None:
    value = _clean(raw)
    if value is None:
        _unset(name, problems)
        return None
    # Digits only: no "1.5", "5e10" or "inf", which int(float()) would take.
    if not re.fullmatch(r"-?\d+", value):
        problems.append(f"{name} must be a whole number (got {value!r}).")
        return None
    number = int(value)
    if number < minimum:
        problems.append(f"{name} must be at least {minimum} (got {number}).")
        return None
    return number


def _switch(name: str, raw: str | None, problems: list[str]) -> bool:
    """A true/false setting. Unset or unreadable counts as off, reported."""
    value = _clean(raw)
    if value is None:
        _unset(name, problems)
        return False
    if value.lower() in TRUE_WORDS:
        return True
    if value.lower() not in FALSE_WORDS:
        problems.append(f"{name} must be true or false (got {value!r}).")
    return False


def load() -> Settings:
    """Read the environment now. Never raises."""
    problems: list[str] = []

    project = _clean(os.getenv("GOOGLE_CLOUD_PROJECT"))
    bucket = _clean(os.getenv("TFA_BUCKET"))
    for name, value, what in (
        ("GOOGLE_CLOUD_PROJECT", project, "the Google Cloud project ID"),
        (
            "TFA_BUCKET",
            bucket,
            "the GCS bucket for snapshots, runs and saved setups",
        ),
    ):
        if value is None:
            problems.append(
                f"{name} is not set. Set it to {what}; "
                "deployment/deploy.sh prints the value."
            )

    model_name = _text("MODEL_NAME", os.getenv("MODEL_NAME"), problems)
    parse_retry_limit = _int(
        "PARSE_RETRY_LIMIT", os.getenv("PARSE_RETRY_LIMIT"), problems
    )
    reading_retry_limit = _int(
        "READING_RETRY_LIMIT", os.getenv("READING_RETRY_LIMIT"), problems
    )

    # The TimesFM versions the agent may load in its own process.
    listed = _text("TIMESFM_VERSIONS", os.getenv("TIMESFM_VERSIONS"), problems)
    versions = tuple(dict.fromkeys((listed or "").replace(",", " ").split()))
    unknown = [v for v in versions if v not in TIMESFM_VERSIONS]
    if unknown:
        problems.append(
            f"TIMESFM_VERSIONS must list {_TIMESFM_VERSIONS_AND_OR} (got "
            f"{', '.join(unknown)})."
        )
        versions = tuple(v for v in versions if v in TIMESFM_VERSIONS)
    elif listed is not None and not versions:
        problems.append(
            f"TIMESFM_VERSIONS must list {_TIMESFM_VERSIONS_AND_OR}."
        )

    version = _text(
        "TIMESFM_DEFAULT_VERSION",
        os.getenv("TIMESFM_DEFAULT_VERSION"),
        problems,
    )
    if version is not None and version not in TIMESFM_VERSIONS:
        problems.append(
            f"TIMESFM_DEFAULT_VERSION must be {_TIMESFM_VERSIONS_OR} "
            f"(got {version!r})."
        )
        version = None
    elif version is not None and versions and version not in versions:
        problems.append(
            f"TIMESFM_DEFAULT_VERSION is {version}, which TIMESFM_VERSIONS "
            f"({' '.join(versions)}) does not list."
        )
        version = None

    auto_approve = _int(
        "BQ_AUTO_APPROVE_BYTES", os.getenv("BQ_AUTO_APPROVE_BYTES"), problems
    )
    max_bytes = _int("BQ_MAX_BYTES", os.getenv("BQ_MAX_BYTES"), problems, 1)
    if auto_approve is not None and max_bytes is not None:
        if auto_approve > max_bytes:
            problems.append(
                "BQ_AUTO_APPROVE_BYTES is above BQ_MAX_BYTES; every scan up "
                "to the cap would run without asking."
            )

    # Read here for check_setup; core.arima reads it again when it fits.
    arima_workers = _int(
        "TFA_ARIMA_WORKERS", os.getenv("TFA_ARIMA_WORKERS"), problems
    )
    fake_backends = _switch(
        "TFA_FAKE_BACKENDS", os.getenv("TFA_FAKE_BACKENDS"), problems
    )

    return Settings(
        project=project,
        bucket=bucket,
        model_name=model_name,
        parse_retry_limit=parse_retry_limit,
        reading_retry_limit=reading_retry_limit,
        timesfm_versions=versions,
        arima_workers=arima_workers,
        timesfm_default_version=version,
        fake_backends=fake_backends,
        bq_auto_approve_bytes=auto_approve,
        bq_max_bytes=max_bytes,
        problems=tuple(problems),
    )


@functools.cache
def get() -> Settings:
    """Settings for this process, read once on first use."""
    return load()


def reset() -> None:
    """Forget the cached settings (tests, or after the environment changed)."""
    get.cache_clear()


def stand_in_for(what: str) -> bool:
    """True when TFA_FAKE_BACKENDS=true puts a test stand-in in place of
    `what`. Every caller asks here, so every use is logged as a warning."""
    if not get().fake_backends:
        return False
    logger.warning(
        "TFA_FAKE_BACKENDS=true: a test stand-in is used instead of %s. "
        "This setting is for tests and must never be on in a deployment.",
        what,
    )
    return True
