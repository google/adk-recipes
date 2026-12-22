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

"""The dashboard's attachment route, end to end, and ids that are paths.

`GET /api/investigations/{investigation_id}/attachments/{sha256}?trajectory_id=`
runs here against the agent's real `trajectories/attachment` command route,
served in-process over an in-memory trajectory store, so the manifest check
under test is the engine's own. Two ways to the bytes:

* standalone (no jobs bucket): the engine reads the copy from its trajectory
  file store, a directory here, and returns it with the manifest entry;
* deployed: the engine returns the entry only, and the dashboard streams the
  object from a fake Cloud Storage client.

The trajectory routes also take ids with `/`, `%2F`, `..`, `?`, `#` and
non-ASCII characters.
"""

from __future__ import annotations

import asyncio
import datetime as dt
import hashlib
import io
import json
import logging
import pathlib
import threading
import time
import urllib.parse
from collections.abc import AsyncGenerator, Iterator
from typing import Any

import anyio
import attachment_reader
import httpx
import pytest
import task_reader
from ambient_quality_agent.core import command_routes
from ambient_quality_agent.core.investigation import preview
from ambient_quality_agent.standalone.files import FileObjectStore
from ambient_quality_agent.standalone.store import InMemoryStore
from ambient_quality_agent.standalone.trajectories import (
    InMemoryTrajectoryReader,
    InMemoryTrajectoryStore,
)
from ambient_quality_agent.tools.ingestion.atif_ingest import (
    ingest_atif_document,
)
from ambient_quality_agent.tools.ingestion.trajectory_files import (
    TRAJECTORY_FILES_PREFIX,
    TrajectoryFileStore,
    read_trajectory_file,
)
from ambient_quality_agent.tools.observed_agent_config import (
    effective_config,
    store,
)
from ambient_quality_agent.tools.orchestrator import trajectory_tools
from ambient_quality_agent.tools.trajectories.bundles import TrajectoryBundle
from ambient_quality_agent.tools.trajectories.models import (
    ATIF_TRAJECTORY_FORMAT,
    TrajectoryAttachment,
    TrajectoryManifest,
    TrajectoryStatus,
)
from ambient_quality_agent.tools.trajectories.recorder import (
    TrajectoryRecorder,
)
from fastapi import FastAPI
from google.api_core.exceptions import NotFound

import app as ui_app

from . import test_atif_ingestion as ingestion_tests

_DEFAULT = "acme-prod__agent"
_OTHER = "acme-staging__agent"
_TRAJECTORY = "trial-1/agent/trajectory.json"
_INVESTIGATION = "inv-1"
_NOW = dt.datetime(2026, 11, 1, tzinfo=dt.UTC)
_TODAY = _NOW.date()

_PNG = b"\x89PNG\r\n\x1a\n" + b"pixels" * 10


def _compute_sha256(data: bytes) -> str:
    """Computes the lowercase hex SHA-256 digest of bytes.

    Args:
        data: Raw bytes to hash.

    Returns:
        Lowercase hex SHA-256 digest.
    """
    return hashlib.sha256(data).hexdigest()


# --------------------------------------------------------------------------- #
# The engine                                                                   #
# --------------------------------------------------------------------------- #


class EngineClient:
    """The agent client, sending each command to the agent's route module
    in-process, as `AdkHttpClient` does to a local agent server."""

    def __init__(self) -> None:
        """Initializes an in-process FastAPI app mounting the command routes."""
        self.app = FastAPI()
        self.app.include_router(command_routes.router)
        self.calls: list[tuple[str, dict[str, Any]]] = []

    async def post_command(
        self, path: str, payload: dict[str, Any] | None = None
    ) -> dict[str, Any]:
        """Posts a command JSON body to the in-process command router.

        Args:
            path: Command route path without a leading slash.
            payload: Optional JSON request body.

        Returns:
            Parsed JSON response dictionary.
        """
        self.calls.append((path, dict(payload or {})))
        transport = httpx.ASGITransport(app=self.app)
        async with httpx.AsyncClient(
            transport=transport, base_url="http://engine"
        ) as http:
            response = await http.post(f"/{path}", json=payload or {})
            response.raise_for_status()
            return response.json()


class Engine:
    """The trajectory store and jobs object store the engine reads."""

    def __init__(self, objects: Any) -> None:
        """Initializes an in-memory store paired with an object store.

        Args:
            objects: Object store backing stored trajectory files.
        """
        self.memory = InMemoryStore()
        self.objects = objects

    def build_copy_name(
        self,
        sha256: str,
        *,
        agent_key: str = _DEFAULT,
        day: dt.date = _TODAY,
    ) -> str:
        """Builds the relative object name for a copied attachment.

        Args:
            sha256: Hex digest of the attachment bytes.
            agent_key: Agent key the copy is stored under.
            day: UTC ingestion date segment.

        Returns:
            Relative object path under `TRAJECTORY_FILES_PREFIX`.
        """
        safe_agent = agent_key.replace("/", "_")
        return (
            f"{TRAJECTORY_FILES_PREFIX}{safe_agent}/{day.isoformat()}/{sha256}"
        )

    def store_copy(
        self,
        data: bytes,
        media_type: str,
        *,
        agent_key: str = _DEFAULT,
        day: dt.date = _TODAY,
        write: bool = True,
    ) -> TrajectoryAttachment:
        """Writes a copy where `TrajectoryFileStore` names it.

        Args:
            data: The bytes.
            media_type: Their media type.
            agent_key: Agent the copy is named under.
            day: UTC ingestion date the copy is named under.
            write: False to list the copy without writing it (an expired
                object).

        Returns:
            The manifest entry for it.
        """
        sha256 = _compute_sha256(data)
        name = self.build_copy_name(sha256, agent_key=agent_key, day=day)
        if write:
            uri = TrajectoryFileStore(
                self.objects, agent_key, today=lambda: day
            ).store_file(data, sha256)
        else:
            uri = self.objects.uri(name)
        return TrajectoryAttachment(
            location="steps[0].message[1]",
            uri=uri,
            media_type=media_type,
            sha256=sha256,
            size_bytes=len(data),
        )

    def store_trajectory(
        self,
        trajectory_id: str,
        attachments: list[TrajectoryAttachment],
        *,
        agent_key: str = _DEFAULT,
        updated_at: dt.datetime = _NOW,
    ) -> None:
        """Stores one ATIF trajectory's manifest, as the recorder does.

        Args:
            trajectory_id: Its id.
            attachments: Its manifest's `attachments`.
            agent_key: The agent it belongs to.
            updated_at: Object time of the input file; the latest copy
                of a trajectory wins.
        """
        manifest = TrajectoryManifest(
            observed_agent_key=agent_key,
            trajectory_id=trajectory_id,
            created_at=_NOW,
            status=TrajectoryStatus.INGESTED,
            step_count=0,
            trajectory_format=ATIF_TRAJECTORY_FORMAT,
            header={"schema_version": "ATIF-v1.7"},
            source_updated_at=updated_at,
            attachments=attachments,
        )
        InMemoryTrajectoryStore(
            self.memory, observed_agent_key=agent_key
        ).record_trajectory_bundles(
            [TrajectoryBundle(manifest=manifest, steps=())]
        )


def _attach(jobs_store: Any, key: str, *, default: bool = False) -> None:
    """Writes an attached-agent config record into the jobs store.

    Args:
        jobs_store: Object store holding attached-agent records.
        key: Attached agent key formatted as `<project>__<agent>`.
        default: Whether to mark this agent as the default.
    """
    project, name = key.split("__")
    jobs_store.write_text(
        store.build_object_name(key),
        json.dumps(
            {
                "schema_version": 1,
                "agent": {
                    "observed_agent_name": name,
                    "observed_project_id": project,
                    "default": default,
                },
            }
        ),
    )


@pytest.fixture
def engine(
    jobs_store: Any,
    monkeypatch: pytest.MonkeyPatch,
) -> Engine:
    _attach(jobs_store, _DEFAULT, default=True)
    _attach(jobs_store, _OTHER)
    built = Engine(jobs_store)
    monkeypatch.setattr(
        trajectory_tools,
        "reader_factory",
        lambda state: InMemoryTrajectoryReader(
            built.memory,
            observed_agent_key=effective_config.load(state).resolve_agent_key(),
        ),
    )
    return built


@pytest.fixture
def client(monkeypatch: pytest.MonkeyPatch) -> EngineClient:
    engine_client = EngineClient()
    monkeypatch.setattr(ui_app, "_get_backend_client", lambda: engine_client)
    return engine_client


@pytest.fixture
def standalone(monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.setenv("AQA_JOBS_GCS_BUCKET", "")


# --------------------------------------------------------------------------- #
# Cloud Storage                                                                #
# --------------------------------------------------------------------------- #


class FakeBucket:
    """The jobs bucket, as `attachment_reader` reads it."""

    def __init__(self) -> None:
        """Initializes empty object storage and access logs."""
        self.objects: dict[str, bytes] = {}
        self.opened: list[str] = []
        self.reads: list[int] = []

    def bucket(self, name: str) -> Any:
        """Returns this fake bucket after checking the requested bucket name.

        Args:
            name: Cloud Storage bucket name.

        Returns:
            This `FakeBucket` instance.
        """
        assert name == "jobs"
        return self

    def blob(self, uri: str) -> Any:
        """Returns a blob handle for the requested relative object name.

        Args:
            uri: Object path within the bucket.

        Returns:
            A fake blob object supporting `open`.
        """
        fake = self

        class _Blob:
            def open(self, mode: str, chunk_size: int) -> Any:
                """Opens a fake byte reader over the blob.

                Args:
                    mode: File open mode (must be `"rb"`).
                    chunk_size: Requested read chunk size in bytes.

                Returns:
                    A `_Reader` over `uri`.
                """
                assert mode == "rb"
                fake.opened.append(uri)
                return _Reader(fake, uri)

        return _Blob()


class _Reader(io.RawIOBase):
    def __init__(self, bucket: FakeBucket, uri: str) -> None:
        """Initializes a lazy byte reader over one fake bucket object.

        Args:
            bucket: Backing `FakeBucket`.
            uri: Object path within `bucket`.
        """
        self._bucket = bucket
        self._uri = uri
        self._data: io.BytesIO | None = None

    def read(self, size: int = -1) -> bytes:
        """Reads up to `size` bytes, raising `NotFound` on first read if absent.

        Args:
            size: Maximum number of bytes to return, or `-1` for all remaining.

        Returns:
            The bytes read from the fake object.

        Raises:
            NotFound: If `uri` is missing from `bucket.objects`.
        """
        # A `BlobReader` downloads on the first read, which is where a
        # missing object is found.
        if self._data is None:
            if self._uri not in self._bucket.objects:
                raise NotFound("no such object")
            self._data = io.BytesIO(self._bucket.objects[self._uri])
        chunk = self._data.read(size)
        self._bucket.reads.append(len(chunk))
        return chunk


@pytest.fixture
def bucket(monkeypatch: pytest.MonkeyPatch) -> FakeBucket:
    fake = FakeBucket()
    monkeypatch.setenv("AQA_JOBS_GCS_BUCKET", "jobs")
    monkeypatch.setattr(task_reader, "_create_storage_client", lambda: fake)
    return fake


# --------------------------------------------------------------------------- #
# Requests                                                                     #
# --------------------------------------------------------------------------- #


async def _send(app: Any, path: str, params: dict[str, str]) -> httpx.Response:
    """Sends an HTTP GET request against an ASGI dashboard app in-process.

    Args:
        app: FastAPI or Starlette ASGI app.
        path: Request URL path.
        params: Query string parameters.

    Returns:
        The `httpx.Response` returned by the app.
    """
    transport = httpx.ASGITransport(app=app)
    async with httpx.AsyncClient(
        transport=transport, base_url="http://dashboard"
    ) as http:
        return await http.get(path, params=params)


def _get_attachment(
    sha256: str,
    trajectory_id: str | None = _TRAJECTORY,
    *,
    agent_key: str | None = None,
    location: str | None = None,
    app: Any = None,
) -> httpx.Response:
    """Requests an attachment from the dashboard attachment route.

    Args:
        sha256: Digest segment in the attachment route path.
        trajectory_id: Optional `trajectory_id` query parameter.
        agent_key: Optional `agent_key` query parameter.
        location: Optional `location` query parameter.
        app: Optional ASGI app override; defaults to `ui_app.app`.

    Returns:
        The HTTP response from the attachment route.
    """
    params = {}
    if trajectory_id is not None:
        params["trajectory_id"] = trajectory_id
    if agent_key:
        params["agent_key"] = agent_key
    if location:
        params["location"] = location
    return asyncio.run(
        _send(
            app or ui_app.app,
            f"/api/investigations/{_INVESTIGATION}/attachments/{sha256}",
            params,
        )
    )


# --------------------------------------------------------------------------- #
# Serving what the manifest lists                                              #
# --------------------------------------------------------------------------- #


@pytest.mark.usefixtures("standalone")
def test_a_standalone_run_gets_the_bytes_from_the_engine(
    engine: Engine, client: EngineClient
) -> None:
    png = engine.store_copy(_PNG, "image/png")
    engine.store_trajectory(_TRAJECTORY, [png])

    response = _get_attachment(png.sha256)

    assert response.status_code == 200
    assert response.content == _PNG
    assert client.calls == [
        (
            "trajectories/attachment",
            {
                "trajectory_id": _TRAJECTORY,
                "sha256": png.sha256,
                "investigation_id": _INVESTIGATION,
                "include_bytes": True,
            },
        )
    ]


def test_a_deployment_streams_the_object_from_the_jobs_bucket(
    engine: Engine,
    client: EngineClient,
    bucket: FakeBucket,
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    data = bytes(range(256)) * 40
    entry = engine.store_copy(data, "application/pdf", write=False)
    engine.store_trajectory(_TRAJECTORY, [entry])
    bucket.objects[engine.build_copy_name(entry.sha256)] = data
    monkeypatch.setattr(attachment_reader, "CHUNK_BYTES", 1000)

    response = _get_attachment(entry.sha256)

    assert response.status_code == 200
    assert response.content == data
    # Read in chunks, not whole; the engine sent no bytes.
    assert max(bucket.reads) == 1000
    assert len(bucket.reads) > len(data) // 1000
    assert "include_bytes" not in client.calls[0][1]


@pytest.mark.usefixtures("client")
def test_a_download_is_not_compressed_again(
    engine: Engine, bucket: FakeBucket
) -> None:
    # Every type but the four inline images is served as
    # `application/octet-stream`, whatever compression the file has.
    data = b"a" * 8192
    entry = engine.store_copy(data, "application/zip", write=False)
    engine.store_trajectory(_TRAJECTORY, [entry])
    bucket.objects[engine.build_copy_name(entry.sha256)] = data

    response = _get_attachment(entry.sha256)

    assert response.status_code == 200
    assert response.request.headers["accept-encoding"].startswith("gzip")
    assert response.headers["content-type"] == "application/octet-stream"
    assert "content-encoding" not in response.headers
    assert response.content == data


def test_a_viewer_asks_its_backend_for_the_bytes_even_with_a_bucket(
    engine: Engine, bucket: FakeBucket
) -> None:
    """A viewer's backend is the host's, whose copies need not be in the
    environment's bucket."""
    png = engine.store_copy(_PNG, "image/png")
    engine.store_trajectory(_TRAJECTORY, [png])
    backend = EngineClient()

    response = _get_attachment(
        png.sha256, app=ui_app.build_read_only_dashboard_app(backend)
    )

    assert response.status_code == 200
    assert response.content == _PNG
    assert backend.calls[0][1]["include_bytes"] is True
    assert bucket.opened == []


# --------------------------------------------------------------------------- #
# Refusing what it does not list                                               #
# --------------------------------------------------------------------------- #


@pytest.mark.usefixtures("standalone", "client")
def test_a_digest_the_manifest_does_not_list_is_refused(
    engine: Engine,
) -> None:
    listed = engine.store_copy(_PNG, "image/png")
    # In the store under the same agent and investigation, but not listed.
    unlisted = engine.store_copy(b"secret", "image/png")
    engine.store_trajectory(_TRAJECTORY, [listed])

    response = _get_attachment(unlisted.sha256)

    assert response.status_code == 404
    assert response.json() == {"error": "No such attachment."}


@pytest.mark.usefixtures("standalone", "client")
def test_a_digest_of_another_trajectory_is_refused(engine: Engine) -> None:
    mine = engine.store_copy(_PNG, "image/png")
    theirs = engine.store_copy(b"theirs", "image/png")
    engine.store_trajectory(_TRAJECTORY, [mine])
    engine.store_trajectory("trial-2/agent/trajectory.json", [theirs])

    assert _get_attachment(theirs.sha256).status_code == 404
    assert (
        _get_attachment(theirs.sha256, "trial-2/agent/trajectory.json").content
        == b"theirs"
    )


@pytest.mark.usefixtures("standalone", "client")
def test_a_digest_another_investigations_copy_lists_is_refused(
    engine: Engine,
) -> None:
    """The trajectory's stored copy decides, as on the trajectory page: a
    digest only an older copy, from another investigation, listed is not
    served."""
    old = engine.store_copy(
        b"old", "image/png", day=_NOW.date() - dt.timedelta(days=1)
    )
    new = engine.store_copy(_PNG, "image/png", day=_NOW.date())
    engine.store_trajectory(
        _TRAJECTORY, [old], updated_at=_NOW - dt.timedelta(days=1)
    )
    engine.store_trajectory(_TRAJECTORY, [new], updated_at=_NOW)

    assert _get_attachment(old.sha256).status_code == 404
    assert _get_attachment(new.sha256).status_code == 200


@pytest.mark.usefixtures("standalone", "client")
def test_a_digest_of_another_agents_trajectory_is_refused(
    engine: Engine,
) -> None:
    theirs = engine.store_copy(b"theirs", "image/png", agent_key=_OTHER)
    engine.store_trajectory(_TRAJECTORY, [theirs], agent_key=_OTHER)

    assert _get_attachment(theirs.sha256).status_code == 404
    assert _get_attachment(theirs.sha256, agent_key=_OTHER).status_code == 200


@pytest.mark.usefixtures("standalone")
@pytest.mark.parametrize(
    "sha256",
    ["A" * 64, "a" * 63, "a" * 65, "g" * 64, "a" * 62 + "..", "attachments"],
)
def test_a_malformed_digest_is_refused_without_asking_the_engine(
    engine: Engine, client: EngineClient, sha256: str
) -> None:
    assert _get_attachment(sha256).status_code == 404
    assert client.calls == []


@pytest.mark.usefixtures("standalone")
def test_a_request_without_a_trajectory_is_refused(
    engine: Engine, client: EngineClient
) -> None:
    response = _get_attachment("a" * 64, trajectory_id=None)

    assert response.status_code == 400
    assert client.calls == []


@pytest.mark.usefixtures("standalone", "client")
def test_an_unknown_trajectory_is_not_found(engine: Engine) -> None:
    assert (
        _get_attachment(_compute_sha256(_PNG), "nobody-stored-this").status_code
        == 404
    )


@pytest.mark.usefixtures("standalone", "client")
def test_an_unknown_agent_is_a_failure_not_a_missing_attachment(
    engine: Engine,
) -> None:
    response = _get_attachment(
        _compute_sha256(_PNG), agent_key="acme-prod__gone"
    )

    assert response.status_code == 502


# --------------------------------------------------------------------------- #
# A copy that is gone                                                          #
# --------------------------------------------------------------------------- #


@pytest.mark.usefixtures("standalone", "client")
def test_a_missing_copy_is_not_found_in_a_standalone_run(
    engine: Engine,
) -> None:
    gone = engine.store_copy(_PNG, "image/png", write=False)
    engine.store_trajectory(_TRAJECTORY, [gone])

    response = _get_attachment(gone.sha256)

    assert response.status_code == 404
    assert response.json() == {"error": "No such attachment."}


@pytest.mark.usefixtures("client")
def test_a_missing_object_is_not_found_in_a_deployment(
    engine: Engine, bucket: FakeBucket
) -> None:
    gone = engine.store_copy(_PNG, "image/png", write=False)
    engine.store_trajectory(_TRAJECTORY, [gone])

    response = _get_attachment(gone.sha256)

    assert response.status_code == 404
    assert response.json() == {"error": "The attachment's copy is gone."}


# --------------------------------------------------------------------------- #
# A manifest naming something other than a copy                               #
# --------------------------------------------------------------------------- #


def _forge(sha256: str, uri: str) -> TrajectoryAttachment:
    """Builds a manifest attachment entry with a caller-chosen URI.

    Args:
        sha256: Digest to record on the entry.
        uri: Arbitrary URI or object name to test against validation.

    Returns:
        A `TrajectoryAttachment` carrying `sha256` and `uri`.
    """
    return TrajectoryAttachment(
        location="steps[0].message[0]",
        uri=uri,
        media_type="image/png",
        sha256=sha256,
        size_bytes=1,
    )


_FORGED_URIS = [
    "https://example.com/cat.png",
    "http://169.254.169.254/computeMetadata/v1/",
    "tasks/t1.json",
    f"{TRAJECTORY_FILES_PREFIX}../tasks/t1.json",
    f"{TRAJECTORY_FILES_PREFIX}/x",
    f"gs://other-bucket/{TRAJECTORY_FILES_PREFIX}{_DEFAULT}/2026-11-01/{'b' * 64}",
    # Under `aqa-trajectory-files/`, but not this agent's copy of digest "b" * 64.
    f"{TRAJECTORY_FILES_PREFIX}{_OTHER}/2026-11-01/{'b' * 64}",
    f"{TRAJECTORY_FILES_PREFIX}{_DEFAULT}/2026-11-01/{'d' * 64}",
    f"{TRAJECTORY_FILES_PREFIX}{_DEFAULT}/not-a-date/{'b' * 64}",
    f"{TRAJECTORY_FILES_PREFIX}{_DEFAULT}/2026-11-01/x/{'b' * 64}",
    f"{TRAJECTORY_FILES_PREFIX}{_DEFAULT}/../{'b' * 64}",
    f"{TRAJECTORY_FILES_PREFIX}whatever",
]


@pytest.mark.usefixtures("client")
@pytest.mark.parametrize("uri", _FORGED_URIS)
def test_a_deployment_reads_nothing_outside_the_copies(
    engine: Engine,
    bucket: FakeBucket,
    uri: str,
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """Links are never fetched, and nothing else in the bucket is read."""
    sha256 = "b" * 64
    engine.store_trajectory(_TRAJECTORY, [_forge(sha256, uri)])

    async def _refuse_fetch(*args: Any, **kwargs: Any) -> Any:
        """Fails the test if the route attempts an outbound HTTP forward.

        Args:
            *args: Ignored positional arguments.
            **kwargs: Ignored keyword arguments.

        Raises:
            AssertionError: Always raised when invoked.
        """
        raise AssertionError("the route fetched a URL")

    monkeypatch.setattr(ui_app, "_forward", _refuse_fetch)

    response = _get_attachment(sha256)

    assert response.status_code == 404
    assert bucket.opened == []


@pytest.mark.usefixtures("standalone", "client")
@pytest.mark.parametrize("uri", _FORGED_URIS)
def test_the_engine_reads_nothing_outside_the_copies(
    engine: Engine, uri: str
) -> None:
    sha256 = "b" * 64
    engine.store_trajectory(_TRAJECTORY, [_forge(sha256, uri)])

    response = _get_attachment(sha256)

    assert response.status_code == 404
    assert response.json() == {"error": "No such attachment."}


def test_the_dashboard_and_the_engine_share_one_name_rule() -> None:
    """`attachment_reader` repeats the agent's rule; hold them together."""
    names = [
        *_FORGED_URIS,
        f"{TRAJECTORY_FILES_PREFIX}a/2026-11-01/{'c' * 64}",
        f"{TRAJECTORY_FILES_PREFIX}a/2026-11-01/x",
        TRAJECTORY_FILES_PREFIX,
        f"{TRAJECTORY_FILES_PREFIX}a/./x",
        "",
    ]
    for name in names:
        try:
            read_trajectory_file(
                FileObjectStore(pathlib.Path("/nonexistent")), name
            )
            agent_accepts = True
        except ValueError:
            agent_accepts = False
        assert attachment_reader.is_attachment_name(name) is agent_accepts, name


# --------------------------------------------------------------------------- #
# Headers                                                                      #
# --------------------------------------------------------------------------- #


@pytest.mark.usefixtures("standalone", "client")
@pytest.mark.parametrize(
    ("media_type", "served_type"),
    [
        ("image/png", "image/png"),
        ("image/jpeg", "image/jpeg"),
        ("image/gif", "image/gif"),
        ("image/webp", "image/webp"),
        ("IMAGE/PNG; x=1", "image/png"),
    ],
)
def test_the_four_image_types_render_inline(
    engine: Engine, media_type: str, served_type: str
) -> None:
    entry = engine.store_copy(_PNG, media_type)
    engine.store_trajectory(_TRAJECTORY, [entry])

    headers = _get_attachment(entry.sha256).headers

    assert headers["content-type"] == served_type
    assert headers["content-disposition"].startswith("inline;")
    assert headers["x-content-type-options"] == "nosniff"
    assert headers["content-security-policy"] == "default-src 'none'; sandbox"


@pytest.mark.usefixtures("standalone", "client")
@pytest.mark.parametrize(
    "media_type",
    [
        "text/html",
        "text/html; charset=utf-8",
        "image/svg+xml",
        "application/pdf",
        "application/json",
        "text/javascript",
        "application/xhtml+xml",
        "application/x-unknown",
        "",
    ],
)
def test_every_other_type_is_a_download_that_cannot_render(
    engine: Engine, media_type: str
) -> None:
    data = b"<script>alert(1)</script>"
    entry = engine.store_copy(data, media_type)
    engine.store_trajectory(_TRAJECTORY, [entry])

    response = _get_attachment(entry.sha256)

    assert response.status_code == 200
    assert response.content == data
    assert response.headers["content-type"] == "application/octet-stream"
    assert response.headers["content-disposition"] == (
        f'attachment; filename="{entry.sha256}.bin"'
    )
    assert response.headers["x-content-type-options"] == "nosniff"


def test_a_deployment_sends_the_same_headers(
    engine: Engine, client: EngineClient, bucket: FakeBucket
) -> None:
    entry = engine.store_copy(b"<svg/>", "image/svg+xml", write=False)
    engine.store_trajectory(_TRAJECTORY, [entry])
    bucket.objects[engine.build_copy_name(entry.sha256)] = b"<svg/>"

    headers = _get_attachment(entry.sha256).headers

    assert headers["content-type"] == "application/octet-stream"
    assert headers["content-disposition"].startswith("attachment;")
    assert headers["x-content-type-options"] == "nosniff"


# --------------------------------------------------------------------------- #
# Trajectory ids that are paths                                                #
# --------------------------------------------------------------------------- #

_IDS = [
    "session-abc",
    "trial-1/agent/trajectory.json",
    "already%2Fencoded",
    "../outside/trajectory.json",
    "a/../b",
    "what?x=1&y=2",
    "frag#ment",
    "naïve 轨迹 🚀",
    "!*'()~ +",
]


@pytest.mark.usefixtures("standalone", "client")
@pytest.mark.parametrize("trajectory_id", [*_IDS, ".", ".."])
def test_the_attachment_route_takes_any_trajectory_id(
    engine: Engine, trajectory_id: str
) -> None:
    entry = engine.store_copy(_PNG, "image/png")
    engine.store_trajectory(trajectory_id, [entry])

    response = _get_attachment(entry.sha256, trajectory_id)

    assert response.status_code == 200
    assert response.content == _PNG


class _RecordingClient:
    def __init__(self) -> None:
        """Initializes an empty call log."""
        self.calls: list[tuple[str, dict[str, Any]]] = []

    async def post_command(
        self, path: str, payload: dict[str, Any] | None = None
    ) -> dict[str, Any]:
        """Records a command invocation and returns an empty bundle response.

        Args:
            path: Command route path.
            payload: Optional command payload.

        Returns:
            Minimal bundle response dictionary.
        """
        self.calls.append((path, dict(payload or {})))
        return {"trajectory_bundle": {}}


@pytest.fixture
def recording(monkeypatch: pytest.MonkeyPatch) -> Iterator[_RecordingClient]:
    recorder = _RecordingClient()
    monkeypatch.setattr(ui_app, "_get_backend_client", lambda: recorder)
    yield recorder


@pytest.mark.parametrize("trajectory_id", _IDS)
def test_the_bundle_route_takes_an_id_with_url_characters(
    recording: _RecordingClient, trajectory_id: str
) -> None:
    # Encoded as the dashboard's client encodes it (`encodeURIComponent`).
    encoded = urllib.parse.quote(trajectory_id, safe="!*'()~")

    response = asyncio.run(
        _send(
            ui_app.app,
            f"/api/investigations/{_INVESTIGATION}/trajectories/{encoded}",
            {},
        )
    )

    assert response.status_code == 200
    assert recording.calls == [
        (
            "trajectories/bundle",
            {
                "trajectory_id": trajectory_id,
                "investigation_id": _INVESTIGATION,
                "include_findings": True,
            },
        )
    ]


@pytest.mark.parametrize("trajectory_id", _IDS)
def test_a_preview_link_encodes_the_id_as_the_dashboard_reads_it(
    trajectory_id: str,
) -> None:
    path = preview.build_trajectory_view_path("preview", trajectory_id)

    prefix = "/investigations/preview/trajectories/"
    assert path.startswith(prefix)
    segment = path[len(prefix) :]
    assert "/" not in segment and "?" not in segment and "#" not in segment
    assert urllib.parse.unquote(segment) == trajectory_id


def test_a_preview_link_for_a_plain_id_is_unchanged() -> None:
    assert (
        preview.build_trajectory_view_path("preview", "session-abc")
        == "/investigations/preview/trajectories/session-abc"
    )


# --------------------------------------------------------------------------- #
# Another agent's copy, named by a listed entry                                #
# --------------------------------------------------------------------------- #


def _list_other_agents_copy(engine: Engine) -> tuple[str, str, bytes]:
    """Lists, on this agent's trajectory, an entry naming another agent's copy.

    Args:
        engine: Test engine holding the trajectory and object stores.

    Returns:
        The listed digest, and the name and bytes of the other agent's copy,
        which exists.
    """
    secret = b"OTHER AGENT SECRET IMAGE"
    theirs = engine.store_copy(secret, "image/png", agent_key=_OTHER)
    listed = "c" * 64
    engine.store_trajectory(
        _TRAJECTORY,
        [theirs.model_copy(update={"sha256": listed})],
    )
    return (
        listed,
        engine.build_copy_name(theirs.sha256, agent_key=_OTHER),
        secret,
    )


@pytest.mark.usefixtures("standalone", "client")
def test_a_standalone_run_refuses_another_agents_copy(engine: Engine) -> None:
    listed, _, _ = _list_other_agents_copy(engine)

    assert _get_attachment(listed).status_code == 404


@pytest.mark.usefixtures("client")
def test_a_deployment_refuses_another_agents_copy(
    engine: Engine, bucket: FakeBucket
) -> None:
    listed, uri, secret = _list_other_agents_copy(engine)
    bucket.objects[uri] = secret

    assert _get_attachment(listed).status_code == 404
    assert bucket.opened == []


# --------------------------------------------------------------------------- #
# The engine's cap on bytes in its answer                                      #
# --------------------------------------------------------------------------- #


def test_the_cap_is_16_mib() -> None:
    assert trajectory_tools.MAX_ENGINE_ATTACHMENT_BYTES == 16 * 1024 * 1024


@pytest.fixture
def small_cap(monkeypatch: pytest.MonkeyPatch) -> int:
    monkeypatch.setattr(trajectory_tools, "MAX_ENGINE_ATTACHMENT_BYTES", 100)
    return 100


@pytest.mark.usefixtures("standalone", "client")
def test_an_attachment_at_the_cap_is_served_through_the_engine(
    engine: Engine, small_cap: int
) -> None:
    data = b"x" * small_cap
    entry = engine.store_copy(data, "application/pdf")
    engine.store_trajectory(_TRAJECTORY, [entry])

    response = _get_attachment(entry.sha256)

    assert response.status_code == 200
    assert response.content == data


@pytest.mark.usefixtures("standalone", "client")
def test_an_attachment_over_the_cap_is_refused_before_it_is_read(
    engine: Engine, small_cap: int, monkeypatch: pytest.MonkeyPatch
) -> None:
    entry = engine.store_copy(b"x" * (small_cap + 1), "application/pdf")
    engine.store_trajectory(_TRAJECTORY, [entry])

    def _refuse_read(*args: Any) -> Any:
        """Fails the test if the engine tries to read an oversized copy.

        Args:
            *args: Ignored positional arguments.

        Raises:
            AssertionError: Always raised when invoked.
        """
        raise AssertionError("read past the cap")

    monkeypatch.setattr(trajectory_tools, "read_trajectory_file", _refuse_read)

    response = _get_attachment(entry.sha256)

    assert response.status_code == 413
    assert response.json() == {
        "error": "The attachment is too large to serve without the jobs bucket."
    }


@pytest.mark.usefixtures("standalone", "client")
def test_a_copy_larger_than_its_manifest_says_is_refused(
    engine: Engine, small_cap: int
) -> None:
    data = b"x" * (small_cap + 1)
    entry = engine.store_copy(data, "application/pdf")
    engine.store_trajectory(
        _TRAJECTORY, [entry.model_copy(update={"size_bytes": 10})]
    )

    assert _get_attachment(entry.sha256).status_code == 413


def test_the_engine_says_why_it_refuses(engine: Engine, small_cap: int) -> None:
    entry = engine.store_copy(b"x" * (small_cap + 1), "application/pdf")
    engine.store_trajectory(_TRAJECTORY, [entry])

    answer = asyncio.run(
        EngineClient().post_command(
            "trajectories/attachment",
            {
                "trajectory_id": _TRAJECTORY,
                "sha256": entry.sha256,
                "include_bytes": True,
            },
        )
    )

    assert answer == {
        "error": "the attachment is 101 bytes, too large to serve this way "
        "(the limit is 100 bytes); a dashboard that can read the jobs bucket "
        "streams it",
        "too_large": True,
    }


@pytest.mark.usefixtures("client")
def test_a_deployment_streams_past_the_cap(
    engine: Engine, bucket: FakeBucket, small_cap: int
) -> None:
    data = b"x" * (small_cap * 3)
    entry = engine.store_copy(data, "application/pdf", write=False)
    engine.store_trajectory(_TRAJECTORY, [entry])
    bucket.objects[engine.build_copy_name(entry.sha256)] = data

    response = _get_attachment(entry.sha256)

    assert response.status_code == 200
    assert response.content == data


# --------------------------------------------------------------------------- #
# Error answers                                                                #
# --------------------------------------------------------------------------- #

_ERROR_HEADERS = {
    "x-content-type-options": "nosniff",
    "content-security-policy": "default-src 'none'; sandbox",
    "cache-control": "no-store",
}


def _assert_error_headers(response: httpx.Response) -> None:
    """Asserts that an error response carries JSON content type and security headers.

    Args:
        response: HTTP error response to verify.
    """
    assert response.headers["content-type"] == "application/json"
    for name, value in _ERROR_HEADERS.items():
        assert response.headers[name] == value, name


@pytest.mark.usefixtures("standalone")
def test_every_error_carries_nosniff_and_the_csp(
    engine: Engine, client: EngineClient, small_cap: int
) -> None:
    big = engine.store_copy(b"x" * (small_cap + 1), "image/png")
    gone = engine.store_copy(b"gone", "image/png", write=False)
    engine.store_trajectory(_TRAJECTORY, [big, gone])

    responses = {
        400: _get_attachment("a" * 64, trajectory_id=None),
        404: _get_attachment("e" * 64),
        413: _get_attachment(big.sha256),
        502: _get_attachment(big.sha256, agent_key="nope__x"),
    }

    for status, response in responses.items():
        assert response.status_code == status
        _assert_error_headers(response)
    assert _get_attachment(gone.sha256).status_code == 404


class _Leaky(Exception):
    """An error shaped like the storage and BigQuery client errors."""


@pytest.mark.usefixtures("standalone", "client")
def test_a_failing_manifest_read_names_no_table_or_principal(
    engine: Engine,
    monkeypatch: pytest.MonkeyPatch,
    caplog: pytest.LogCaptureFixture,
) -> None:
    secret = "Access Denied: Table proj-x:aqa.trajectory_payloads: user sa@proj"

    class _Failing:
        def get_trajectory_attachments(self, ids: Any) -> Any:
            """Raises a backend error containing sensitive table metadata.

            Args:
                ids: Requested trajectory IDs.

            Raises:
                _Leaky: Always raised with `secret`.
            """
            raise _Leaky(secret)

    monkeypatch.setattr(
        trajectory_tools, "reader_factory", lambda s: _Failing()
    )

    with caplog.at_level(logging.WARNING):
        response = _get_attachment("a" * 64)

    assert response.status_code == 502
    assert response.json() == {"error": "AQuA couldn't read the attachment."}
    _assert_error_headers(response)
    assert secret in caplog.text


@pytest.mark.usefixtures("standalone", "client")
def test_a_failing_read_names_no_bucket_or_object(
    engine: Engine,
    monkeypatch: pytest.MonkeyPatch,
    caplog: pytest.LogCaptureFixture,
) -> None:
    entry = engine.store_copy(_PNG, "image/png")
    engine.store_trajectory(_TRAJECTORY, [entry])
    secret = f"403 gs://secret-jobs-bucket/{entry.uri}"

    def _fail_read(*args: Any) -> Any:
        """Raises a storage error containing sensitive bucket metadata.

        Args:
            *args: Ignored positional arguments.

        Raises:
            _Leaky: Always raised with `secret`.
        """
        raise _Leaky(secret)

    monkeypatch.setattr(trajectory_tools, "read_trajectory_file", _fail_read)

    with caplog.at_level(logging.WARNING):
        response = _get_attachment(entry.sha256)

    assert response.status_code == 502
    assert "secret-jobs-bucket" not in response.text
    assert entry.uri not in response.text
    assert secret in caplog.text


@pytest.mark.usefixtures("client")
def test_a_failing_stream_names_no_bucket_or_object(
    engine: Engine,
    monkeypatch: pytest.MonkeyPatch,
    caplog: pytest.LogCaptureFixture,
) -> None:
    entry = engine.store_copy(_PNG, "image/png", write=False)
    engine.store_trajectory(_TRAJECTORY, [entry])
    secret = f"403 GET https://storage.googleapis.com/b/jobs/o/{entry.uri}"

    class _Denied:
        def bucket(self, name: str) -> Any:
            """Raises a storage permission error containing sensitive URL details.

            Args:
                name: Requested Cloud Storage bucket name.

            Raises:
                _Leaky: Always raised with `secret`.
            """
            raise _Leaky(secret)

    monkeypatch.setenv("AQA_JOBS_GCS_BUCKET", "jobs")
    monkeypatch.setattr(task_reader, "_create_storage_client", _Denied)

    with caplog.at_level(logging.WARNING):
        response = _get_attachment(entry.sha256)

    assert response.status_code == 502
    assert response.json() == {"error": "Couldn't read the attachment."}
    _assert_error_headers(response)
    assert secret in caplog.text


@pytest.mark.usefixtures("standalone", "client")
def test_an_unknown_agent_is_not_echoed(engine: Engine) -> None:
    response = _get_attachment("a" * 64, agent_key="acme-prod__gone")

    assert response.status_code == 502
    assert "acme-prod__gone" not in response.text


# --------------------------------------------------------------------------- #
# Caching and the deployed path's headers                                      #
# --------------------------------------------------------------------------- #


@pytest.mark.usefixtures("standalone", "client")
def test_a_served_copy_may_be_cached_privately(engine: Engine) -> None:
    entry = engine.store_copy(_PNG, "image/png")
    engine.store_trajectory(_TRAJECTORY, [entry])

    headers = _get_attachment(entry.sha256).headers

    assert headers["cache-control"] == "private, max-age=3600"


def test_a_viewer_stores_nothing(engine: Engine) -> None:
    entry = engine.store_copy(_PNG, "image/png")
    engine.store_trajectory(_TRAJECTORY, [entry])
    viewer = ui_app.build_read_only_dashboard_app(EngineClient())

    found = _get_attachment(entry.sha256, app=viewer)
    missing = _get_attachment("e" * 64, app=viewer)

    assert found.headers["cache-control"] == "no-store"
    assert missing.headers["cache-control"] == "no-store"


def test_the_deployed_path_sends_the_csp_and_cache_headers(
    engine: Engine, client: EngineClient, bucket: FakeBucket
) -> None:
    entry = engine.store_copy(_PNG, "image/png", write=False)
    engine.store_trajectory(_TRAJECTORY, [entry])
    bucket.objects[engine.build_copy_name(entry.sha256)] = _PNG

    headers = _get_attachment(entry.sha256).headers

    assert headers["content-type"] == "image/png"
    assert headers["content-security-policy"] == "default-src 'none'; sandbox"
    assert headers["cache-control"] == "private, max-age=3600"
    assert headers["x-content-type-options"] == "nosniff"


# --------------------------------------------------------------------------- #
# The investigation, for a viewer's host                                       #
# --------------------------------------------------------------------------- #


class _ScopedHost(EngineClient):
    """A viewer host that shows one investigation, as the viewer's contract
    asks a host to refuse what it must not show."""

    async def post_command(
        self, path: str, payload: dict[str, Any] | None = None
    ) -> dict[str, Any]:
        """Refuses commands outside the `"shown"` investigation.

        Args:
            path: Command route path.
            payload: Optional command payload.

        Returns:
            A not-found envelope for hidden investigations, or the engine response.
        """
        if (payload or {}).get("investigation_id") != "shown":
            self.calls.append((path, dict(payload or {})))
            return {"error": "not shown here", "not_found": True}
        return await super().post_command(path, payload)


def test_a_viewer_host_can_refuse_another_investigation(engine: Engine) -> None:
    entry = engine.store_copy(_PNG, "image/png")
    engine.store_trajectory(_TRAJECTORY, [entry])
    viewer = ui_app.build_read_only_dashboard_app(_ScopedHost())

    shown = asyncio.run(
        _send(
            viewer,
            f"/api/investigations/shown/attachments/{entry.sha256}",
            {"trajectory_id": _TRAJECTORY},
        )
    )
    hidden = _get_attachment(entry.sha256, app=viewer)

    assert shown.status_code == 200
    assert hidden.status_code == 404


# --------------------------------------------------------------------------- #
# One digest listed with two media types                                       #
# --------------------------------------------------------------------------- #


@pytest.fixture
def same_bytes_twice(engine: Engine) -> tuple[str, str, str]:
    """Lists the same PNG bytes as a text part, then as an image part.

    Returns:
        The digest and the two entries' locations.
    """
    text = engine.store_copy(_PNG, "text/plain").model_copy(
        update={"location": "steps[0].message[0]"}
    )
    image = engine.store_copy(_PNG, "image/png").model_copy(
        update={"location": "steps[1].message[1]"}
    )
    engine.store_trajectory(_TRAJECTORY, [text, image])
    return image.sha256, text.location, image.location


@pytest.mark.usefixtures("standalone", "client")
def test_the_location_picks_the_parts_media_type(
    same_bytes_twice: tuple[str, str, str],
) -> None:
    sha256, text_location, image_location = same_bytes_twice

    image = _get_attachment(sha256, location=image_location)
    text = _get_attachment(sha256, location=text_location)

    assert image.headers["content-type"] == "image/png"
    assert image.headers["content-disposition"].startswith("inline;")
    assert image.content == _PNG
    assert text.headers["content-type"] == "application/octet-stream"
    assert text.headers["content-disposition"].startswith("attachment;")


@pytest.mark.usefixtures("standalone", "client")
def test_without_a_location_disagreeing_entries_are_a_download(
    same_bytes_twice: tuple[str, str, str],
) -> None:
    sha256, _, _ = same_bytes_twice

    response = _get_attachment(sha256)

    assert response.status_code == 200
    assert response.headers["content-type"] == "application/octet-stream"
    assert response.headers["content-disposition"].startswith("attachment;")


@pytest.mark.usefixtures("standalone", "client")
def test_a_location_that_does_not_list_the_digest_is_refused(
    same_bytes_twice: tuple[str, str, str],
) -> None:
    sha256, _, _ = same_bytes_twice

    assert _get_attachment(sha256, location="steps[9]").status_code == 404


# --------------------------------------------------------------------------- #
# Real ingestion, through to the route                                         #
# --------------------------------------------------------------------------- #

_NESTED_KEY = "trial-1/agent/trajectory.json"


def _ingest_sample_run(
    engine: Engine, root: pathlib.Path, monkeypatch: pytest.MonkeyPatch
) -> TrajectoryBundle:
    """Ingests the sample run under a key with `/`, with image and PDF copies.

    Runs the file source, `ingest_atif_document` and the recorder, as a sweep
    does, into the engine's stores.

    Args:
        engine: Test engine holding the trajectory and object stores.
        root: Temporary directory for input ATIF files.
        monkeypatch: Unused pytest monkeypatch fixture kept for caller parity.

    Returns:
        The stored bundle.
    """
    del monkeypatch
    document = ingestion_tests._load_sample_run()
    document.pop("trajectory_id", None)
    document["steps"][1]["observation"]["results"][1].pop(
        "subagent_trajectory_ref", None
    )
    document["steps"][1]["observation"]["results"][0]["content"] = ""
    document["steps"][1]["observation"]["results"][0]["extra"] = {
        "aqua": {
            "content": [
                {
                    "type": "file",
                    "source": {
                        "media_type": "application/pdf",
                        "path": "docs/invoice.pdf",
                    },
                }
            ]
        }
    }
    ingestion_tests._write(root, _NESTED_KEY, document)
    ingestion_tests._write(
        root, "trial-1/agent/images/shot.png", ingestion_tests._PNG
    )
    pdf_bytes = b"%PDF-1.4\ninvoice bytes"
    ingestion_tests._write(root, "trial-1/agent/docs/invoice.pdf", pdf_bytes)
    source, loaded = ingestion_tests._load(root, _NESTED_KEY)
    file_store = TrajectoryFileStore(engine.objects, _DEFAULT, today=_NOW.date)
    result = ingest_atif_document(
        loaded,
        source=source,
        ledger={},
        trajectory_file_store=file_store,
    )
    recorder = TrajectoryRecorder(
        store=InMemoryTrajectoryStore(
            engine.memory, observed_agent_key=_DEFAULT
        ),
        investigation_id=_INVESTIGATION,
        observed_agent_key=_DEFAULT,
        source="atif_files",
    )
    recorder.add(
        trajectory_id=result.trajectory_id,
        session_id=result.session_id,
        trace_ids=(),
        status=result.status,
        trajectory=result.document,
        provenance=result.provenance,
    )
    recorder.flush()
    assert result.trajectory_id == _NESTED_KEY
    return engine.memory.trajectory_bundles[(_DEFAULT, _NESTED_KEY)]


def _assert_serves_what_ingestion_listed(bundle: TrajectoryBundle) -> None:
    """Verifies that both ingested attachments serve with matching digests and types.

    Args:
        bundle: Stored ATIF bundle whose manifest lists the attachments.
    """
    attachments = {a.location: a for a in bundle.manifest.attachments or []}
    image = attachments["steps[0].message[1]"]
    pdf = attachments["steps[1].observation.results[0].extra.aqua.content[0]"]
    assert (image.media_type, pdf.media_type) == (
        "image/png",
        "application/pdf",
    )

    for entry, served_type in (
        (image, "image/png"),
        (pdf, "application/octet-stream"),
    ):
        response = _get_attachment(
            entry.sha256, _NESTED_KEY, location=entry.location
        )
        assert response.status_code == 200, entry.location
        assert hashlib.sha256(response.content).hexdigest() == entry.sha256
        assert response.headers["content-type"] == served_type


@pytest.mark.usefixtures("standalone", "client")
def test_an_ingested_trajectory_is_served_in_a_standalone_run(
    engine: Engine, tmp_path: pathlib.Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    bundle = _ingest_sample_run(engine, tmp_path / "runs", monkeypatch)

    _assert_serves_what_ingestion_listed(bundle)
    listed = asyncio.run(
        _send(
            ui_app.app,
            f"/api/investigations/{_INVESTIGATION}/trajectories/"
            + urllib.parse.quote(_NESTED_KEY, safe=""),
            {},
        )
    ).json()["trajectory_bundle"]
    assert listed["trajectory_id"] == _NESTED_KEY
    assert {a["location"] for a in listed["attachments"]} == {
        "steps[0].message[1]",
        "steps[1].observation.results[0].extra.aqua.content[0]",
    }


@pytest.mark.usefixtures("client")
def test_an_ingested_trajectory_is_served_in_a_deployment(
    engine: Engine,
    bucket: FakeBucket,
    tmp_path: pathlib.Path,
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    bundle = _ingest_sample_run(engine, tmp_path / "runs", monkeypatch)
    for entry in bundle.manifest.attachments or []:
        name = engine.build_copy_name(entry.sha256)
        bucket.objects[name] = engine.objects.read_bytes(name) or b""

    _assert_serves_what_ingestion_listed(bundle)
    assert len(bucket.opened) == 2


def test_is_copy_name_accepts_only_four_segment_dated_digest_names() -> None:
    digest = "a" * 64
    assert attachment_reader.is_copy_name(
        f"aqa-trajectory-files/agent-a/2026-10-15/{digest}", digest
    )
    assert not attachment_reader.is_copy_name(
        f"aqa-trajectory-files/agent-a/2026-10-15/{'b' * 64}", digest
    )
    assert not attachment_reader.is_copy_name(
        f"aqa-trajectory-files/agent-a/not-a-date/{digest}", digest
    )
    assert not attachment_reader.is_copy_name(
        f"aqa-trajectory-files/../2026-10-15/{digest}", digest
    )
    assert not attachment_reader.is_copy_name(
        f"other-prefix/agent-a/2026-10-15/{digest}", digest
    )


@pytest.mark.usefixtures("standalone")
def test_dashboard_rejects_mismatched_sha256_or_unreadable_bytes(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    digest = "a" * 64

    class _FakeBackend:
        def __init__(self, reply: dict[str, Any]) -> None:
            """Stores the canned reply returned for every command.

            Args:
                reply: Response dictionary to return from `post_command`.
            """
            self._reply = reply

        async def post_command(self, _route: Any, _args: Any) -> dict[str, Any]:
            """Returns the canned command reply.

            Args:
                _route: Ignored command route.
                _args: Ignored command arguments.

            Returns:
                The canned reply dictionary.
            """
            return self._reply

    monkeypatch.setattr(
        ui_app,
        "_get_backend_client",
        lambda: _FakeBackend(
            {
                "attachment": {
                    "sha256": "b" * 64,
                    "media_type": "image/png",
                    "size_bytes": 1,
                    "uri": f"aqa-trajectory-files/a/2026-10-15/{'b' * 64}",
                    "data_base64": "AA==",
                }
            }
        ),
    )
    mismatch = _get_attachment(digest, "run-1")
    assert mismatch.status_code == 502
    assert mismatch.json()["error"] == "AQuA returned another attachment."

    for bad_data in (None, "not-valid-base64!!!"):
        monkeypatch.setattr(
            ui_app,
            "_get_backend_client",
            lambda data=bad_data: _FakeBackend(
                {
                    "attachment": {
                        "sha256": digest,
                        "media_type": "image/png",
                        "size_bytes": 1,
                        "uri": f"aqa-trajectory-files/a/2026-10-15/{digest}",
                        "data_base64": data,
                    }
                }
            ),
        )
        bad = _get_attachment(digest, "run-1")
        assert bad.status_code == 502
        assert bad.json()["error"] == "AQuA returned no readable bytes."


def test_stream_attachment_closes_reader_when_cancelled_mid_stream(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """Streaming cleanup shields `reader.close()` from level-triggered cancellation."""
    close_finished = False

    class _SlowCloseReader:
        def __init__(self) -> None:
            """Initializes chunk state for a two-chunk reader."""
            self._reads = 0

        def read(self, size: int = -1) -> bytes:
            """Returns two chunks before EOF.

            Args:
                size: Ignored chunk size hint.

            Returns:
                Next chunk of bytes, or empty bytes at EOF.
            """
            del size
            self._reads += 1
            return b"chunk" if self._reads <= 2 else b""

        def close(self) -> None:
            """Simulates a blocking close and marks completion."""
            nonlocal close_finished
            time.sleep(0.05)
            close_finished = True

    monkeypatch.setattr(
        attachment_reader,
        "_open_reader",
        lambda bucket, uri: _SlowCloseReader(),
    )

    async def _run_and_cancel() -> None:
        """Starts streaming, cancels the anyio scope mid-stream, and exits."""
        chunks = await attachment_reader.stream_attachment("jobs", "uri")
        assert isinstance(chunks, AsyncGenerator)
        with anyio.CancelScope() as scope:
            try:
                first = await anext(chunks)
                assert first == b"chunk"
                scope.cancel()
                await anyio.sleep(0)
            finally:
                await chunks.aclose()

    asyncio.run(_run_and_cancel())
    assert close_finished is True


def test_stream_attachment_closes_reader_when_cancelled_during_first_read(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """Initial-read cancellation shields `reader.close()` before re-raising."""
    read_started = threading.Event()
    release_read = threading.Event()
    close_finished = False

    class _BlockingFirstReadReader:
        def read(self, size: int = -1) -> bytes:
            """Blocks until released so the caller can cancel while reading.

            Args:
                size: Ignored chunk size hint.

            Returns:
                A single chunk after release.
            """
            del size
            read_started.set()
            release_read.wait(timeout=5)
            return b"first"

        def close(self) -> None:
            """Simulates a blocking close and marks completion."""
            nonlocal close_finished
            time.sleep(0.05)
            close_finished = True

    monkeypatch.setattr(
        attachment_reader,
        "_open_reader",
        lambda bucket, uri: _BlockingFirstReadReader(),
    )

    async def _run_and_cancel() -> None:
        """Cancels the anyio scope while `stream_attachment` reads chunk 1."""
        with anyio.CancelScope() as scope:

            async def _cancel_once_reading() -> None:
                """Waits for the first read to begin, then cancels the scope."""
                await asyncio.to_thread(read_started.wait, 5)
                scope.cancel()
                release_read.set()

            canceller = asyncio.create_task(_cancel_once_reading())
            try:
                await attachment_reader.stream_attachment("jobs", "uri")
            finally:
                await canceller

    asyncio.run(_run_and_cancel())
    assert close_finished is True
