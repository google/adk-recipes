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

"""Agent Runtime resource validation and URL construction.

Standard library only so `agent_client`, the CLI, and extension scripts without
third-party dependencies can share one resource pattern and URL layout.
"""

from __future__ import annotations

import re
import urllib.parse

ENGINE_HOST_SUFFIX = "-aiplatform.googleapis.com"
"""Regional Vertex AI API host suffix."""

_LOCATION_RE = re.compile(r"[a-z0-9](?:[a-z0-9-]*[a-z0-9])?")
"""Pattern matching a valid GCP region identifier."""

# Each segment is constrained so a location cannot smuggle another host into
# the endpoint URL. A project id starts with a letter or digit (refusing `..`)
# and allows `-`, `.`, and `:` for domain-scoped projects; a location starts
# and ends with a lowercase ASCII letter or digit and allows `-` internally;
# an engine id is an opaque identifier.
ENGINE_RESOURCE_RE = re.compile(
    r"projects/[A-Za-z0-9][A-Za-z0-9.:-]*"
    rf"/locations/(?P<location>{_LOCATION_RE.pattern})"
    r"/reasoningEngines/[A-Za-z0-9_-]+"
)
"""Strict pattern matching an Agent Runtime reasoning engine resource name."""

_EMBEDDED_ENGINE_RESOURCE_RE = re.compile(
    rf"(?:^|/)({ENGINE_RESOURCE_RE.pattern})(?=$|/|:)"
)
"""Segment-anchored pattern for extracting an engine resource from a URL path."""


def parse_engine_resource(resource: str) -> tuple[str, str]:
    """Validates an Agent Runtime resource name and extracts its location.

    Args:
        resource: Full engine resource name, optionally with a trailing slash.

    Returns:
        Tuple of `(normalized_resource, location)`.

    Raises:
        ValueError: If `resource` does not match `ENGINE_RESOURCE_RE`.
    """
    normalized = resource.rstrip("/")
    match = ENGINE_RESOURCE_RE.fullmatch(normalized)
    if match is None:
        raise ValueError(
            "Expected an engine resource like "
            f"projects/P/locations/L/reasoningEngines/ID, got {normalized!r}."
        )
    return normalized, match["location"]


def extract_engine_resource_from_path(path: str) -> str | None:
    """Extracts the first engine resource name embedded in a URL path.

    Args:
        path: URL path such as `/v1/projects/P/locations/L/reasoningEngines/1:query`.

    Returns:
        Matched resource name, or None if the path contains no engine resource.
    """
    match = _EMBEDDED_ENGINE_RESOURCE_RE.search(path)
    return match.group(1) if match is not None else None


def build_engine_origin(location: str) -> str:
    """Builds and verifies the regional Vertex AI origin URL for a location.

    Args:
        location: GCP region identifier (for example `us-central1`).

    Returns:
        Origin URL (`https://<location>-aiplatform.googleapis.com`).

    Raises:
        ValueError: If `location` is not a valid region identifier or yields a
            URL whose netloc does not match `<location>-aiplatform.googleapis.com`.
    """
    if _LOCATION_RE.fullmatch(location) is None:
        raise ValueError(
            f"Refusing an engine host built from location {location!r}."
        )
    host = f"{location}{ENGINE_HOST_SUFFIX}"
    origin = f"https://{host}"
    parsed = urllib.parse.urlsplit(origin)
    if parsed.netloc != host or parsed.hostname != host:
        raise ValueError(
            f"Refusing an engine host built from location {location!r}."
        )
    return origin


def build_container_base(origin: str, resource_id: str) -> str:
    """Builds the base URL for custom container routes on Agent Runtime.

    Args:
        origin: Scheme and host (for example `https://us-central1-aiplatform.googleapis.com`).
        resource_id: Normalized engine resource name.

    Returns:
        Container base URL `<origin>/reasoningEngines/v1/<resource_id>`.
    """
    return f"{origin.rstrip('/')}/reasoningEngines/v1/{resource_id.strip('/')}"


def build_command_route_base(resource: str) -> tuple[str, str]:
    """Parses a resource name and builds its AQuA command route base URL.

    Args:
        resource: Full engine resource name.

    Returns:
        Tuple of `(normalized_resource, route_base)` where `route_base` is
        `https://<location>-aiplatform.googleapis.com/reasoningEngines/v1/<resource>/api`.

    Raises:
        ValueError: If `resource` is malformed or yields an unexpected host.
    """
    normalized, location = parse_engine_resource(resource)
    origin = build_engine_origin(location)
    return normalized, f"{build_container_base(origin, normalized)}/api"
