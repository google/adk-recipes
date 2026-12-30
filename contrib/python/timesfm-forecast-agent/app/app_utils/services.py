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

"""Process-wide ADK session/artifact services shared by every serving surface.

Registered under ``shared://`` so the ADK web routes, the A2A path, and the
reasoning_engine adapter share one instance: a session created on any surface
is visible to the others.
"""

from __future__ import annotations

import functools
import os

from google.adk.artifacts import GcsArtifactService, InMemoryArtifactService
from google.adk.cli.service_registry import get_service_registry
from google.adk.cli.utils.service_factory import (
    create_session_service_from_options,
)

SESSION_SERVICE_URI = "shared://session"
ARTIFACT_SERVICE_URI = "shared://artifact"

_AGENT_DIR = os.path.dirname(
    os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
)


def _agent_engine_id() -> str:
    """GOOGLE_CLOUD_AGENT_ENGINE_ID, or "" when it is unset or blank
    (.env.example declares it empty)."""
    return (os.environ.get("GOOGLE_CLOUD_AGENT_ENGINE_ID") or "").strip()


def _agent_engine_location() -> str | None:
    """The region the Agent Engine runtime sets for itself, falling back to
    GOOGLE_CLOUD_LOCATION (.env.example sets it to "global") when missing."""
    return os.environ.get("GOOGLE_CLOUD_AGENT_ENGINE_LOCATION") or (
        os.environ.get("GOOGLE_CLOUD_LOCATION")
    )


@functools.cache
def get_session_service():
    """Process-wide session service shared across every serving surface."""
    uri = os.environ.get("SESSION_SERVICE_URI")
    # shared:// is this module's own registration (see the end of the file):
    # resolving it here would call this function again, without end.
    if uri and not uri.startswith("shared://"):
        return create_session_service_from_options(
            base_dir=_AGENT_DIR, session_service_uri=uri
        )
    if agent_engine_id := _agent_engine_id():
        from google.adk.sessions.vertex_ai_session_service import (
            VertexAiSessionService,
        )

        return VertexAiSessionService(
            project=os.environ.get("GOOGLE_CLOUD_PROJECT"),
            location=_agent_engine_location(),
            agent_engine_id=agent_engine_id,
        )
    from google.adk.sessions.in_memory_session_service import (
        InMemorySessionService,
    )

    return InMemorySessionService()


@functools.cache
def get_artifact_service():
    """Process-wide artifact service: GCS when a bucket is set, else in-memory."""
    if bucket := os.environ.get("LOGS_BUCKET_NAME"):
        return GcsArtifactService(bucket_name=bucket)
    return InMemoryArtifactService()


@functools.cache
def get_memory_service():
    """Memory Bank inside Agent Engine, otherwise in-memory.

    The Agent Engine template picks Memory Bank whenever
    GOOGLE_CLOUD_AGENT_ENGINE_ID is *present*; .env.example declares it empty,
    so decide on a value that is not blank here instead.
    """
    if agent_engine_id := _agent_engine_id():
        from google.adk.memory.vertex_ai_memory_bank_service import (
            VertexAiMemoryBankService,
        )

        return VertexAiMemoryBankService(
            project=os.environ.get("GOOGLE_CLOUD_PROJECT"),
            location=_agent_engine_location(),
            agent_engine_id=agent_engine_id,
        )
    from google.adk.memory.in_memory_memory_service import InMemoryMemoryService

    return InMemoryMemoryService()


_registry = get_service_registry()
_registry.register_session_service(
    "shared", lambda uri, **kw: get_session_service()
)
_registry.register_artifact_service(
    "shared", lambda uri, **kw: get_artifact_service()
)
