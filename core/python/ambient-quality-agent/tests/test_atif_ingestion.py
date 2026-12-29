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

"""ATIF documents from a source into storage and onto pages.

Covers `ingest_atif_document` stage by stage, every `BaseFetcher` member of
`AtifFetcher`, the recorder's ATIF bundle, the sweep's counting of ATIF pages,
and one standalone investigation over the sample run, from files in a
temporary directory to the stored bundle and back.
"""

from __future__ import annotations

import base64
import dataclasses
import datetime as dt
import hashlib
import json
import logging
import pathlib
from collections.abc import Iterator, Sequence
from typing import Any
from unittest import mock

import pytest
from agentplatform._genai.types import EvaluationDataset
from ambient_quality_agent import backends
from ambient_quality_agent import config as config_module
from ambient_quality_agent.core import nodes
from ambient_quality_agent.core.investigation import preview
from ambient_quality_agent.core.nodes import _common, _sweep
from ambient_quality_agent.core.nodes.review import (
    ATIF_METRICS_NOT_RUN,
    ReviewEvaluation,
)
from ambient_quality_agent.core.state import WorkflowState
from ambient_quality_agent.standalone.store import InMemoryStore
from ambient_quality_agent.standalone.trajectories import (
    InMemoryTrajectoryStore,
)
from ambient_quality_agent.tools.documents.goal import InvestigationGoal
from ambient_quality_agent.tools.evaluation.models import MetricType
from ambient_quality_agent.tools.ingestion import (
    atif_fetcher,
    selector,
    starter,
)
from ambient_quality_agent.tools.ingestion.atif_fetcher import AtifFetcher
from ambient_quality_agent.tools.ingestion.atif_ingest import (
    DUPLICATE_TRAJECTORY_ID,
    MAX_SESSION_ID_CHARS,
    MAX_TRAJECTORY_ID_CHARS,
    extract_session_id,
    ingest_atif_document,
    resolve_trajectory_id,
)
from ambient_quality_agent.tools.ingestion.atif_references import AtifLimits
from ambient_quality_agent.tools.ingestion.atif_source import AtifFileSource
from ambient_quality_agent.tools.ingestion.models import (
    IngestedTrajectory,
    IngestionCounts,
    Page,
    SamplingRecord,
)
from ambient_quality_agent.tools.ingestion.trajectory_files import (
    TrajectoryFileStore,
)
from ambient_quality_agent.tools.ingestion.trajectory_source import (
    AttachmentUnreadableError,
    ExternalAttachment,
    FailedDocument,
    InlineAttachment,
    LoadedDocument,
    SampledKey,
    WindowCount,
    bound_text,
)
from ambient_quality_agent.tools.metrics.library import MetricLibrary
from ambient_quality_agent.tools.objects import store as objects_store
from ambient_quality_agent.tools.objects.gcs_store import GcsObjectStore
from ambient_quality_agent.tools.trajectories import bundles
from ambient_quality_agent.tools.trajectories.bigquery_store import (
    BigQueryTrajectoryStore,
)
from ambient_quality_agent.tools.trajectories.bundles import format_bundle
from ambient_quality_agent.tools.trajectories.models import (
    AtifProvenance,
    IngestStatus,
    InvestigationTrajectory,
    SamplingSignals,
    TrajectoryStatus,
)
from ambient_quality_agent.tools.trajectories.recorder import (
    TrajectoryRecorder,
)
from aqua_atif import Reason, get_value

from .conftest import FakeGcsClient, make_agent_case, make_code_metric

_FIXTURES = pathlib.Path(__file__).parent / "fixtures" / "atif"
_AGENT = "checkout-fixer"
_INVESTIGATION = "inv-1"
_PNG = b"\x89PNG\r\n\x1a\nfake image bytes"
_NOW = dt.datetime.now(dt.UTC)
_START = _NOW - dt.timedelta(days=1)
_END = _NOW + dt.timedelta(days=1)


class _DictObjects:
    """An `ObjectStore` that keeps objects in a dict, keyed by their URI, or
    fails every write."""

    def __init__(self, *, fail: bool = False) -> None:
        """Initializes the in-memory store.

        Args:
            fail: When True, every `write_bytes` call raises `OSError`.
        """
        self.objects: dict[str, bytes] = {}
        self.fail = fail

    def uri(self, name: str) -> str:
        """Returns the synthetic `gs://` URI for `name`.

        Args:
            name: Relative object path.

        Returns:
            Full `gs://jobs/<name>` URI.
        """
        return f"gs://jobs/{name}"

    def write_bytes(
        self, name: str, data: bytes, *, overwrite: bool = True
    ) -> bool:
        """Writes `data` under `name`, or raises `OSError` when `fail` is set.

        Args:
            name: Relative object path.
            data: Raw bytes to store.
            overwrite: When False, keeps any existing object and returns False.

        Returns:
            True when written, False when skipped because `overwrite` is False.

        Raises:
            OSError: When `self.fail` is True.
        """
        if self.fail:
            raise OSError("bucket unavailable")
        if not overwrite and self.uri(name) in self.objects:
            return False
        self.objects[self.uri(name)] = data
        return True

    def read_bytes(self, name: str) -> bytes | None:
        """Reads stored bytes for `name`, or returns None if absent.

        Args:
            name: Relative object path.

        Returns:
            Stored bytes, or None when not found.
        """
        return self.objects.get(self.uri(name))


def _build_attachments(objects: _DictObjects) -> TrajectoryFileStore:
    """Builds a `TrajectoryFileStore` backed by `objects` with a fixed date.

    Args:
        objects: Backing in-memory object store.

    Returns:
        Configured `TrajectoryFileStore` for `_AGENT`.
    """
    return TrajectoryFileStore(objects, _AGENT, today=_NOW.date)


def _load_sample_run() -> dict[str, Any]:
    """Loads a fresh copy of the `sample_run.atif.json` fixture.

    Returns:
        Parsed JSON document dictionary.
    """
    return json.loads((_FIXTURES / "sample_run.atif.json").read_text())


def _build_document(**fields: Any) -> dict[str, Any]:
    """Builds a minimal valid ATIF document with optional field overrides.

    Args:
        **fields: Root fields to set or replace.

    Returns:
        Minimal valid ATIF document dictionary.
    """
    return {
        "schema_version": "ATIF-v1.8",
        "session_id": "s-1",
        "agent": {"name": _AGENT, "version": "2.3"},
        "steps": [{"step_id": 1, "source": "user", "message": "Hi"}],
        **fields,
    }


def _write(root: pathlib.Path, key: str, data: bytes | dict[str, Any]) -> bytes:
    """Writes raw bytes or JSON-encoded `data` under `root / key`.

    Args:
        root: Root directory for test fixtures.
        key: Relative file path beneath `root`.
        data: Bytes or JSON-serializable mapping to write.

    Returns:
        The exact bytes written to disk.
    """
    content = data if isinstance(data, bytes) else json.dumps(data).encode()
    path = root / key
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_bytes(content)
    return content


def _write_sample_run(root: pathlib.Path) -> bytes:
    """Writes the sample run with a subagent file and the screenshot.

    Args:
        root: The attached directory.

    Returns:
        The root file's bytes.
    """
    document = _load_sample_run()
    document["steps"][1]["observation"]["results"][1][
        "subagent_trajectory_ref"
    ] = [{"trajectory_path": "subagents/t-001-qa.json"}]
    _write(
        root,
        "subagents/t-001-qa.json",
        {
            "schema_version": "ATIF-v1.8",
            "trajectory_id": "qa",
            "agent": {"name": "qa", "version": "1.0"},
            "steps": [
                {"step_id": 1, "source": "user", "message": "Check a.css"},
                {"step_id": 2, "source": "agent", "message": "Looks fine."},
            ],
        },
    )
    _write(root, "images/shot.png", _PNG)
    return _write(
        root, "t-001.atif.json", json.dumps(document, indent=3).encode()
    )


def _load(
    root: pathlib.Path, key: str
) -> tuple[AtifFileSource, LoadedDocument]:
    """Loads one document from `root` using `AtifFileSource`.

    Args:
        root: Local ATIF directory.
        key: Relative path of the document to load.

    Returns:
        Tuple of `(source, loaded_document)`.
    """
    source = AtifFileSource(str(root))
    return source, next(iter(source.load_trajectories([key])))


def _ingest(
    loaded: LoadedDocument | FailedDocument,
    source: Any,
    *,
    objects: _DictObjects | None = None,
    ledger: dict[str, str] | None = None,
) -> Any:
    """Runs `ingest_atif_document` with default in-memory ledger and attachment store.

    Args:
        loaded: Loaded or failed document from `source`.
        source: `TrajectorySource` used to read attachments.
        objects: Optional backing object store for copied attachments.
        ledger: Optional trajectory-id ledger shared across a sweep.

    Returns:
        The `IngestedDocument` returned by `ingest_atif_document`.
    """
    return ingest_atif_document(
        loaded,
        source=source,
        ledger={} if ledger is None else ledger,
        trajectory_file_store=_build_attachments(objects or _DictObjects()),
    )


def _get_markers(
    document: dict[str, Any], *path: str | int
) -> list[dict[str, Any]]:
    """Returns `extra.aqua.missing` markers at `path` inside `document`.

    Args:
        document: Annotated ATIF document.
        *path: Path segments leading to the target node (empty for root).

    Returns:
        List of missing-data marker dicts, or an empty list if none exist.
    """
    return get_value(document, (*path, "extra", "aqua", "missing")) or []


# --- ingest_atif_document, stage by stage ------------------------------------


def test_stage_1_a_document_the_source_could_not_load_is_not_ingested(
    caplog: pytest.LogCaptureFixture,
) -> None:
    loaded = FailedDocument(key="a/trajectory.json", reason="too_large")

    with caplog.at_level(logging.WARNING):
        result = _ingest(loaded, source=mock.Mock())

    assert result.status is IngestStatus.NOT_INGESTED
    assert result.reason == "too_large"
    assert result.trajectory_id == "a/trajectory.json"
    assert result.document is None
    assert "'a/trajectory.json' not ingested: too_large" in caplog.text


def test_stage_1_a_document_that_fails_validation_is_rejected_with_its_reason(
    tmp_path: pathlib.Path, caplog: pytest.LogCaptureFixture
) -> None:
    _write(
        tmp_path,
        "t.atif.json",
        _build_document(steps=[{"step_id": 1, "source": "robot"}]),
    )
    source, loaded = _load(tmp_path, "t.atif.json")
    objects = _DictObjects()

    with caplog.at_level(logging.WARNING):
        result = _ingest(loaded, source, objects=objects)

    assert result.status is IngestStatus.NOT_INGESTED
    assert result.reason.startswith("steps.0.source: ")
    assert result.reason in caplog.text
    # Nothing is copied for a rejected document.
    assert objects.objects == {}


def _write_with_aqua(root: pathlib.Path, where: str) -> None:
    """Writes `t.atif.json` with an `extra.aqua` key on one object.

    Args:
        root: The attached directory.
        where: `root`, `step`, `result` or `subagent`.
    """
    aqua = {"aqua": {"missing": [{"path": "result", "reason": "not_recorded"}]}}
    result: dict[str, Any] = {"source_call_id": "c", "content": "ok"}
    step: dict[str, Any] = {
        "step_id": 1,
        "source": "agent",
        "message": "m",
        "tool_calls": [
            {"tool_call_id": "c", "function_name": "f", "arguments": {}}
        ],
        "observation": {"results": [result]},
    }
    subagent = _build_document(trajectory_id="sub")
    document = _build_document(steps=[step], subagent_trajectories=[subagent])
    target = {
        "root": document,
        "step": step,
        "result": result,
        "subagent": subagent["steps"][0],
    }[where]
    target["extra"] = aqua
    _write(root, "t.atif.json", document)


@pytest.mark.parametrize(
    ("where", "expected_reason"),
    [
        ("root", "extra.aqua.missing: Extra inputs are not permitted"),
        ("step", "steps.0.extra.aqua.missing.0: Input should be 'message'"),
        (
            "result",
            "steps.0.observation.results.0.extra.aqua.missing.0: "
            "Input should be 'content'",
        ),
        (
            "subagent",
            "subagent_trajectories.0.steps.0.extra.aqua.missing.0: "
            "Input should be 'message'",
        ),
    ],
)
def test_stage_1_a_file_with_an_invalid_extra_aqua_key_is_not_ingested(
    tmp_path: pathlib.Path, where: str, expected_reason: str
) -> None:
    _write_with_aqua(tmp_path, where)
    source, loaded = _load(tmp_path, "t.atif.json")
    objects = _DictObjects()

    result = _ingest(loaded, source, objects=objects)

    assert result.status is IngestStatus.NOT_INGESTED
    assert result.reason == expected_reason
    assert result.document is None
    assert objects.objects == {}


def test_stage_3_and_4_file_part_bridge_copies_attachments_and_marks_store_failures(
    tmp_path: pathlib.Path,
) -> None:
    pdf_bytes = b"%PDF-1.7 invoice"
    (tmp_path / "docs").mkdir()
    (tmp_path / "docs" / "invoice.pdf").write_bytes(pdf_bytes)
    doc = _build_document(
        extra={"aqua": {"records_tool_errors": True}},
        steps=[
            {
                "step_id": 1,
                "source": "user",
                "message": "",
                "extra": {
                    "aqua": {
                        "message": [
                            {"type": "text", "text": "See invoice."},
                            {
                                "type": "file",
                                "source": {
                                    "media_type": "application/pdf",
                                    "path": "docs/invoice.pdf",
                                },
                            },
                        ]
                    }
                },
            }
        ],
    )
    _write(tmp_path, "t.atif.json", doc)
    source, loaded = _load(tmp_path, "t.atif.json")
    objects = _DictObjects()

    ingested = _ingest(loaded, source, objects=objects)

    assert ingested.status is IngestStatus.INGESTED
    assert len(ingested.provenance.attachments) == 1
    entry = ingested.provenance.attachments[0]
    assert entry.location == "steps[0].extra.aqua.message[1]"
    assert entry.media_type == "application/pdf"
    assert entry.size_bytes == len(pdf_bytes)

    # Without a file store, the marker path keeps the extra.aqua. prefix.
    source2, loaded2 = _load(tmp_path, "t.atif.json")
    partial = ingest_atif_document(
        loaded2,
        source=source2,
        trajectory_file_store=None,
        ledger={},
    )
    assert partial.status is IngestStatus.PARTIAL
    assert partial.document is not None
    assert partial.document["steps"][0]["extra"]["aqua"]["missing"] == [
        {"path": "extra.aqua.message[1]", "reason": "read_error"}
    ]


def test_stage_1_a_file_without_extra_aqua_is_ingested(
    tmp_path: pathlib.Path,
) -> None:
    _write(
        tmp_path, "t.atif.json", _build_document(extra={"task": {"aqua": 1}})
    )
    source, loaded = _load(tmp_path, "t.atif.json")

    result = _ingest(loaded, source)

    assert result.status is IngestStatus.INGESTED
    assert result.reason is None
    assert result.document["extra"]["task"] == {"aqua": 1}
    assert result.agent_revision == "2.3"


def test_stage_1_a_subagent_file_with_an_extra_aqua_key_is_not_embedded(
    tmp_path: pathlib.Path,
) -> None:
    result = {
        "source_call_id": "c",
        "content": "ok",
        "subagent_trajectory_ref": [{"trajectory_path": "sub.json"}],
    }
    step = {
        "step_id": 1,
        "source": "agent",
        "message": "m",
        "tool_calls": [
            {"tool_call_id": "c", "function_name": "f", "arguments": {}}
        ],
        "observation": {"results": [result]},
    }
    _write(tmp_path, "t.atif.json", _build_document(steps=[step]))
    _write(
        tmp_path,
        "sub.json",
        _build_document(
            trajectory_id="sub", extra={"aqua": {"unknown_key": "9"}}
        ),
    )
    source, loaded = _load(tmp_path, "t.atif.json")

    ingested = _ingest(loaded, source)

    assert ingested.status is IngestStatus.PARTIAL
    assert "subagent_trajectories" not in ingested.document
    ref = (
        "steps",
        0,
        "observation",
        "results",
        0,
        "subagent_trajectory_ref",
        0,
    )
    assert _get_markers(ingested.document, *ref) == [
        {
            "path": "trajectory",
            "reason": "invalid_content",
            "detail": "invalid_atif",
        }
    ]


def test_stage_2_the_id_is_trajectory_id_else_the_path(
    tmp_path: pathlib.Path,
) -> None:
    _write(
        tmp_path, "a/trajectory.json", _build_document(trajectory_id="run-7")
    )
    _write(tmp_path, "b/trajectory.json", _build_document())
    source = AtifFileSource(str(tmp_path))
    first, second = source.load_trajectories(
        ["a/trajectory.json", "b/trajectory.json"]
    )
    ledger: dict[str, str] = {}

    assert _ingest(first, source, ledger=ledger).trajectory_id == "run-7"
    result = _ingest(second, source, ledger=ledger)
    assert result.trajectory_id == "b/trajectory.json"
    assert result.session_id == "s-1"


def test_stage_2_a_duplicate_id_from_another_file_is_rejected(
    tmp_path: pathlib.Path,
) -> None:
    _write(
        tmp_path, "a/trajectory.json", _build_document(trajectory_id="run-7")
    )
    _write(
        tmp_path, "b/trajectory.json", _build_document(trajectory_id="run-7")
    )
    source = AtifFileSource(str(tmp_path))
    first, second = source.load_trajectories(
        ["a/trajectory.json", "b/trajectory.json"]
    )
    ledger: dict[str, str] = {}

    kept = _ingest(first, source, ledger=ledger)
    rejected = _ingest(second, source, ledger=ledger)

    assert kept.status is IngestStatus.INGESTED
    assert rejected.status is IngestStatus.NOT_INGESTED
    assert rejected.reason == DUPLICATE_TRAJECTORY_ID
    # The row goes under the file's path, so it cannot replace the row of the
    # document that holds the id.
    assert rejected.trajectory_id == "b/trajectory.json"


def test_stage_3_the_provenance_names_the_file_without_copying_it(
    tmp_path: pathlib.Path,
) -> None:
    raw = _write_sample_run(tmp_path)
    source, loaded = _load(tmp_path, "t-001.atif.json")
    objects = _DictObjects()

    provenance = _ingest(loaded, source, objects=objects).provenance

    # The producer's file is not copied: only the image is.
    assert raw not in objects.objects.values()
    assert provenance.source_uri == str(tmp_path / "t-001.atif.json")
    assert provenance.source_updated_at is not None


def test_the_files_location_and_time_stay_out_of_the_document(
    tmp_path: pathlib.Path,
) -> None:
    _write_sample_run(tmp_path)
    source, loaded = _load(tmp_path, "t-001.atif.json")

    result = _ingest(loaded, source)

    stored = json.dumps(result.document)
    assert str(tmp_path) not in stored
    for key in ("source_uri", "source_updated_at"):
        assert f'"{key}"' not in stored


def test_marker_reasons_are_logged_with_the_trajectory_id(
    caplog: pytest.LogCaptureFixture,
) -> None:
    loaded = _build_with_image("t.atif.json")
    source = _FixedSource(
        [loaded], read_error=AttachmentUnreadableError(Reason.READ_ERROR, "403")
    )

    with caplog.at_level(logging.INFO):
        _ingest(loaded, source)

    assert (
        "ATIF trajectory 'run-42' is partial; markers by reason:" in caplog.text
    )
    assert "'read_error': 1" in caplog.text


def test_a_long_trajectory_id_is_cut_in_every_log_line(
    caplog: pytest.LogCaptureFixture,
) -> None:
    long_id = "r" * 500 + "\n"
    loaded = _build_with_image("t.atif.json", trajectory_id=long_id)
    source = _FixedSource(
        [loaded], read_error=AttachmentUnreadableError(Reason.READ_ERROR, "403")
    )

    with caplog.at_level(logging.INFO):
        result = _ingest(loaded, source, objects=_DictObjects(fail=True))

    assert result.trajectory_id == long_id
    assert caplog.records
    assert max(len(r.getMessage()) for r in caplog.records) < 1000
    assert "\n" not in "".join(r.getMessage() for r in caplog.records)


def test_stage_1_an_oversized_subagent_trajectory_id_is_not_ingested(
    tmp_path: pathlib.Path,
) -> None:
    subagent = _build_document(
        trajectory_id="s" * (MAX_TRAJECTORY_ID_CHARS + 1)
    )
    _write(
        tmp_path,
        "t.atif.json",
        _build_document(subagent_trajectories=[subagent]),
    )
    source, loaded = _load(tmp_path, "t.atif.json")
    objects = _DictObjects()

    result = _ingest(loaded, source, objects=objects)

    assert result.status is IngestStatus.NOT_INGESTED
    assert result.reason == (
        "subagent_trajectories.0.trajectory_id: exceeds "
        f"{MAX_TRAJECTORY_ID_CHARS} characters"
    )
    assert result.document is None
    assert objects.objects == {}


def test_bound_text_cuts_and_replaces_unprintable_characters() -> None:
    assert bound_text("ok") == "ok"
    assert bound_text("a\x1bb\u00e9") == "a?b?"
    assert bound_text("x" * 500, 10) == "xxxxxxx..."


def test_stage_3_attachments_are_copied_and_paths_stay_as_written(
    tmp_path: pathlib.Path,
) -> None:
    _write_sample_run(tmp_path)
    source, loaded = _load(tmp_path, "t-001.atif.json")
    objects = _DictObjects()

    result = _ingest(loaded, source, objects=objects)

    (attachment,) = result.provenance.attachments
    assert attachment.location == "steps[0].message[1]"
    assert attachment.media_type == "image/png"
    assert attachment.sha256 == hashlib.sha256(_PNG).hexdigest()
    assert objects.objects[attachment.uri] == _PNG
    part = result.document["steps"][0]["message"][1]
    assert part["source"] == {
        "media_type": "image/png",
        "path": "images/shot.png",
    }
    assert result.status is IngestStatus.INGESTED


def test_stage_3_a_data_url_is_decoded_here_and_a_repeated_file_read_once(
    tmp_path: pathlib.Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    data_url = "data:image/png;base64," + base64.b64encode(_PNG).decode()
    image = {"type": "image", "source": {"media_type": "image/png", "path": ""}}
    _write(tmp_path, "images/shot.png", _PNG)
    message = [
        {**image, "source": {"media_type": "image/png", "path": data_url}},
        {
            **image,
            "source": {"media_type": "image/png", "path": "images/shot.png"},
        },
        {
            **image,
            "source": {"media_type": "image/png", "path": "images/shot.png"},
        },
    ]
    _write(
        tmp_path,
        "t.atif.json",
        _build_document(
            steps=[{"step_id": 1, "source": "user", "message": message}]
        ),
    )
    source, loaded = _load(tmp_path, "t.atif.json")
    reads: list[ExternalAttachment] = []
    read_attachment = source.read_attachment

    def count_reads(attachment: ExternalAttachment) -> bytes:
        """Records each external attachment read and delegates to `source`.

        Args:
            attachment: External attachment descriptor to read.

        Returns:
            Raw attachment bytes from the underlying source.
        """
        reads.append(attachment)
        return read_attachment(attachment)

    monkeypatch.setattr(source, "read_attachment", count_reads)
    result = _ingest(loaded, source)

    assert [a.location for a in result.provenance.attachments] == [
        "steps[0].message[0]",
        "steps[0].message[1]",
        "steps[0].message[2]",
    ]
    # The source reads the file once and never sees the `data:` URL.
    assert [type(r) for r in reads] == [ExternalAttachment]
    assert isinstance(
        loaded.locations["steps", 0, "message", 0], InlineAttachment
    )
    assert len({a.sha256 for a in result.provenance.attachments}) == 1
    digest = hashlib.sha256(_PNG).hexdigest()
    assert result.document is not None
    parts = result.document["steps"][0]["message"]
    assert parts[0]["source"]["path"] == f"data:image/png;sha256={digest}"
    assert parts[1]["source"]["path"] == "images/shot.png"
    assert parts[2]["source"]["path"] == "images/shot.png"


def test_stage_3_repeated_attachment_parts_keep_their_own_media_type(
    tmp_path: pathlib.Path,
) -> None:
    data_url = "data:image/png;base64," + base64.b64encode(_PNG).decode()
    _write(tmp_path, "images/shot.png", _PNG)
    message = [
        {
            "type": "image",
            "source": {"media_type": "image/png", "path": "images/shot.png"},
        },
        {
            "type": "image",
            "source": {"media_type": "image/jpeg", "path": "./images/shot.png"},
        },
        {
            "type": "image",
            "source": {"media_type": "image/png", "path": data_url},
        },
        {
            "type": "image",
            "source": {"media_type": "image/webp", "path": data_url},
        },
    ]
    _write(
        tmp_path,
        "t.atif.json",
        _build_document(
            steps=[{"step_id": 1, "source": "user", "message": message}]
        ),
    )
    source, loaded = _load(tmp_path, "t.atif.json")

    result = _ingest(loaded, source)

    assert [
        (a.location, a.media_type) for a in result.provenance.attachments
    ] == [
        ("steps[0].message[0]", "image/png"),
        ("steps[0].message[1]", "image/jpeg"),
        ("steps[0].message[2]", "image/png"),
        ("steps[0].message[3]", "image/webp"),
    ]
    digest = hashlib.sha256(_PNG).hexdigest()
    assert result.document is not None
    parts = result.document["steps"][0]["message"]
    assert parts[0]["source"]["path"] == "images/shot.png"
    assert parts[1]["source"]["path"] == "./images/shot.png"
    assert parts[2]["source"]["path"] == f"data:image/png;sha256={digest}"
    assert parts[3]["source"]["path"] == f"data:image/webp;sha256={digest}"


def test_stage_3_strips_uncopied_and_rejected_data_urls_without_touching_links(
    tmp_path: pathlib.Path,
) -> None:
    valid_url = "DATA:image/png;base64," + base64.b64encode(_PNG).decode()
    too_large_url = (
        "data:image/png;base64," + base64.b64encode(b"x" * 200).decode()
    )
    malformed_url = "data:image/png;base64,not base64!"
    message = [
        {
            "type": "image",
            "source": {"media_type": "image/png", "path": valid_url},
        },
        {
            "type": "image",
            "source": {"media_type": "image/png", "path": too_large_url},
        },
        {
            "type": "image",
            "source": {"media_type": "image/png", "path": malformed_url},
        },
        {
            "type": "image",
            "source": {
                "media_type": "image/png",
                "path": "https://example.com/shot.png",
            },
        },
    ]
    _write(
        tmp_path,
        "t.atif.json",
        _build_document(
            steps=[{"step_id": 1, "source": "user", "message": message}]
        ),
    )
    source = AtifFileSource(
        str(tmp_path), limits=AtifLimits(attachment_bytes=64)
    )
    (loaded,) = list(source.load_trajectories(["t.atif.json"]))
    assert isinstance(loaded, LoadedDocument)

    # First check: with a working store, the valid URL gets its digest while
    # rejected URLs become omitted placeholders and keep their missing markers.
    copied_result = _ingest(loaded, source)
    assert copied_result.status is IngestStatus.PARTIAL
    assert copied_result.document is not None
    copied_parts = copied_result.document["steps"][0]["message"]
    digest = hashlib.sha256(_PNG).hexdigest()
    assert (
        copied_parts[0]["source"]["path"] == f"data:image/png;sha256={digest}"
    )
    assert copied_parts[1]["source"]["path"] == "data:image/png;omitted"
    assert copied_parts[2]["source"]["path"] == "data:image/png;omitted"
    assert copied_parts[3]["source"]["path"] == "https://example.com/shot.png"
    assert copied_result.document["steps"][0]["extra"]["aqua"]["missing"] == [
        {"path": "message[1]", "reason": "too_large", "detail": "200"},
        {
            "path": "message[2]",
            "reason": "invalid_content",
            "detail": "data_url",
        },
    ]

    # Second check: without a store (or on store write failure), even the valid
    # `data:` URL becomes an omitted placeholder alongside its `read_error`.
    (loaded_no_store,) = list(source.load_trajectories(["t.atif.json"]))
    assert isinstance(loaded_no_store, LoadedDocument)
    no_store_result = ingest_atif_document(
        loaded_no_store,
        source=source,
        ledger={},
        trajectory_file_store=None,
    )
    assert no_store_result.status is IngestStatus.PARTIAL
    assert no_store_result.document is not None
    assert (
        no_store_result.document["steps"][0]["message"][0]["source"]["path"]
        == "data:image/png;omitted"
    )
    (loaded_failing_store,) = list(source.load_trajectories(["t.atif.json"]))
    assert isinstance(loaded_failing_store, LoadedDocument)
    failing_result = _ingest(
        loaded_failing_store, source, objects=_DictObjects(fail=True)
    )
    assert failing_result.status is IngestStatus.PARTIAL
    assert failing_result.document is not None
    assert (
        failing_result.document["steps"][0]["message"][0]["source"]["path"]
        == "data:image/png;omitted"
    )


def test_stage_3_strips_data_urls_in_results_and_embedded_subagents(
    tmp_path: pathlib.Path,
) -> None:
    data_url = "data:image/png;base64," + base64.b64encode(_PNG).decode()
    subagent = _build_document(
        trajectory_id="sub-1",
        steps=[
            {
                "step_id": 1,
                "source": "user",
                "message": [
                    {
                        "type": "image",
                        "source": {
                            "media_type": "image/png",
                            "path": data_url,
                        },
                    }
                ],
            }
        ],
    )
    root = _build_document(
        steps=[
            {
                "step_id": 1,
                "source": "agent",
                "message": "calling tool",
                "tool_calls": [
                    {
                        "tool_call_id": "c1",
                        "function_name": "capture",
                        "arguments": {},
                    }
                ],
                "observation": {
                    "results": [
                        {
                            "source_call_id": "c1",
                            "content": [
                                {
                                    "type": "image",
                                    "source": {
                                        "media_type": "image/png",
                                        "path": data_url,
                                    },
                                }
                            ],
                            "subagent_trajectory_ref": [
                                {"trajectory_id": "sub-1"}
                            ],
                        }
                    ]
                },
            }
        ],
        subagent_trajectories=[subagent],
    )
    _write(tmp_path, "t.atif.json", root)
    source, loaded = _load(tmp_path, "t.atif.json")

    result = _ingest(loaded, source)

    digest = hashlib.sha256(_PNG).hexdigest()
    expected = f"data:image/png;sha256={digest}"
    assert result.status is IngestStatus.INGESTED
    assert result.document is not None
    result_part = result.document["steps"][0]["observation"]["results"][0][
        "content"
    ][0]
    subagent_part = result.document["subagent_trajectories"][0]["steps"][0][
        "message"
    ][0]
    assert result_part["source"]["path"] == expected
    assert subagent_part["source"]["path"] == expected
    assert [a.location for a in result.provenance.attachments] == [
        "steps[0].observation.results[0].content[0]",
        "subagent_trajectories[0].steps[0].message[0]",
    ]


def test_stage_3_stripping_large_data_url_prevents_bundle_step_truncation(
    tmp_path: pathlib.Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    payload = b"\x89PNG\r\n\x1a\n" + b"A" * 4096
    data_url = "data:image/png;base64," + base64.b64encode(payload).decode()
    _write(
        tmp_path,
        "t.atif.json",
        _build_document(
            steps=[
                {
                    "step_id": 1,
                    "source": "user",
                    "message": [
                        {
                            "type": "image",
                            "source": {
                                "media_type": "image/png",
                                "path": data_url,
                            },
                        }
                    ],
                }
            ]
        ),
    )
    source, loaded = _load(tmp_path, "t.atif.json")
    objects = _DictObjects()

    result = _ingest(loaded, source, objects=objects)

    assert result.status is IngestStatus.INGESTED
    assert result.document is not None
    # With a 2 KiB cap, the raw ~5.5 KiB base64 URL would truncate the step,
    # whereas the stripped placeholder fits easily.
    monkeypatch.setattr(bundles, "MAX_JSON_BYTES", 2048)
    bundle = bundles.build_atif_bundle(
        result.document,
        observed_agent_key=_AGENT,
        trajectory_id=result.trajectory_id,
        created_at=_NOW,
        partial=False,
        source_uri=result.provenance.source_uri,
        source_updated_at=result.provenance.source_updated_at,
        attachments=result.provenance.attachments,
    )
    assert bundle.manifest.status is TrajectoryStatus.INGESTED
    assert bundle.manifest.step_count == 1
    assert objects.objects[result.provenance.attachments[0].uri] == payload


class _FixedSource:
    """A `TrajectorySource` returning fixed documents, for failure cases."""

    def __init__(
        self,
        loaded: Sequence[LoadedDocument | FailedDocument],
        *,
        read_error: Exception | None = None,
        truncated: bool = False,
        sampling_by_key: dict[str, SamplingRecord | None] | None = None,
    ) -> None:
        """Initializes the fake source with prebuilt documents.

        Args:
            loaded: Documents returned by `load_trajectories`, keyed by `key`.
            read_error: Optional error raised by `read_attachment`.
            truncated: Whether `count_trajectories` and listing act truncated.
            sampling_by_key: Optional per-key `SamplingRecord` overrides.
        """
        self._loaded = {item.key: item for item in loaded}
        self.read_error = read_error
        self.truncated = truncated
        self._sampling_by_key = sampling_by_key
        self.list_limits: list[int] = []
        self.sampling_seeds: list[str | None] = []
        self.loaded_keys: list[str] = []

    def count_trajectories(
        self, start: dt.datetime, end: dt.datetime
    ) -> WindowCount:
        """Returns the fixed document count for `[start, end]`.

        Args:
            start: Window start timestamp (ignored).
            end: Window end timestamp (ignored).

        Returns:
            `WindowCount` reflecting `len(self._loaded)` and `self.truncated`.
        """
        return WindowCount(count=len(self._loaded), truncated=self.truncated)

    def list_trajectory_keys(
        self,
        start: dt.datetime,
        end: dt.datetime,
        limit: int,
        *,
        sampling_seed: str | None = None,
    ) -> list[SampledKey]:
        """Returns up to `limit` sorted keys with uniform or overridden sampling.

        Args:
            start: Window start timestamp (ignored).
            end: Window end timestamp (ignored).
            limit: Maximum number of keys to return.
            sampling_seed: Optional sampling seed recorded for assertions.

        Returns:
            Selected `SampledKey` entries in key order.
        """
        del start, end
        self.list_limits.append(limit)
        self.sampling_seeds.append(sampling_seed)
        selected = sorted(self._loaded)[:limit]
        if not selected:
            return []
        default_sampling = (
            None
            if self.truncated
            else SamplingRecord(
                inclusion_probability=len(selected) / len(self._loaded)
            )
        )
        return [
            SampledKey(
                key=key,
                sampling=(
                    self._sampling_by_key[key]
                    if self._sampling_by_key is not None
                    and key in self._sampling_by_key
                    else default_sampling
                ),
            )
            for key in selected
        ]

    def load_trajectories(
        self, keys: Sequence[str]
    ) -> Iterator[LoadedDocument | FailedDocument]:
        """Yields deep-copied fixed documents for `keys`, recording each access.

        Args:
            keys: Document keys to yield.

        Yields:
            Matching `LoadedDocument` (deep-copied) or `FailedDocument`.
        """
        for key in keys:
            # Recorded when the consumer asks for the document, as a source
            # that reads lazily does.
            self.loaded_keys.append(key)
            loaded = self._loaded[key]
            if isinstance(loaded, LoadedDocument):
                loaded = dataclasses.replace(
                    loaded, document=json.loads(json.dumps(loaded.document))
                )
            yield loaded

    def read_attachment(self, attachment: ExternalAttachment) -> bytes:
        """Returns `_PNG` or raises `self.read_error` when configured.

        Args:
            attachment: External attachment descriptor to read.

        Returns:
            Synthetic PNG bytes.

        Raises:
            Exception: Raises `self.read_error` when set.
        """
        if self.read_error is not None:
            raise self.read_error
        return _PNG


def _build_with_image(key: str, **fields: Any) -> LoadedDocument:
    """Builds a `LoadedDocument` from `sample_run` carrying one image attachment.

    Args:
        key: Document key and relative path suffix for `source_uri`.
        **fields: Root fields to set or replace on the document.

    Returns:
        `LoadedDocument` pointing `steps[0].message[1]` to an external image.
    """
    document = _load_sample_run()
    document.update(fields)
    return LoadedDocument(
        key=key,
        document=document,
        source_uri=f"gs://bucket/{key}",
        locations={
            ("steps", 0, "message", 1): ExternalAttachment(
                uri="gs://bucket/images/shot.png",
                key="images/shot.png",
                size=10,
            )
        },
    )


def test_stage_3_an_unreadable_attachment_marks_the_part_and_makes_it_partial() -> (
    None
):
    loaded = _build_with_image("t.atif.json")
    source = _FixedSource(
        [loaded], read_error=AttachmentUnreadableError(Reason.READ_ERROR, "403")
    )

    result = _ingest(loaded, source)

    assert result.status is IngestStatus.PARTIAL
    assert {"path": "message[1]", "reason": "read_error", "detail": "403"} in (
        _get_markers(result.document, "steps", 0)
    )
    assert result.provenance.attachments == ()


def test_stage_3_a_failing_attachment_store_never_loses_the_document(
    caplog: pytest.LogCaptureFixture,
) -> None:
    loaded = _build_with_image("t.atif.json")

    with caplog.at_level(logging.WARNING):
        result = _ingest(
            loaded, _FixedSource([loaded]), objects=_DictObjects(fail=True)
        )

    assert result.status is IngestStatus.PARTIAL
    assert result.document is not None
    assert {"path": "message[1]", "reason": "read_error"} in _get_markers(
        result.document, "steps", 0
    )
    assert "steps[0].message[1] of trajectory 'run-42'" in caplog.text


def test_stage_3_no_attachment_store_counts_as_a_failing_one() -> None:
    loaded = _build_with_image("t.atif.json")

    result = ingest_atif_document(
        loaded,
        source=_FixedSource([loaded]),
        ledger={},
        trajectory_file_store=None,
    )

    assert result.status is IngestStatus.PARTIAL


def test_stage_4_tool_errors_are_read_into_extra_aqua_error(
    tmp_path: pathlib.Path,
) -> None:
    document = _load_sample_run()
    document["steps"][1]["observation"]["results"][1]["extra"] = {
        "is_error": True
    }
    _write(tmp_path, "t.atif.json", document)
    source, loaded = _load(tmp_path, "t.atif.json")

    stored = _ingest(loaded, source).document

    result = stored["steps"][1]["observation"]["results"][1]
    assert result["extra"] == {
        "is_error": True,
        "aqua": {"error": {"type": None}},
    }


def test_stage_5_missing_data_is_marked(
    tmp_path: pathlib.Path,
) -> None:
    document = _load_sample_run()
    del document["agent"]["tool_definitions"]
    _write(tmp_path, "t.atif.json", document)
    source, loaded = _load(tmp_path, "t.atif.json")

    stored = _ingest(loaded, source).document

    assert {
        "path": "agent.tool_definitions",
        "reason": "not_recorded",
    } in _get_markers(stored)


def test_stage_6_agent_revision_is_the_agent_version(
    tmp_path: pathlib.Path,
) -> None:
    _write(tmp_path, "t.atif.json", _build_document())
    source, loaded = _load(tmp_path, "t.atif.json")

    result = _ingest(loaded, source)

    assert result.agent_revision == "2.3"


def test_stage_7_a_link_keeps_the_document_ingested(
    tmp_path: pathlib.Path,
) -> None:
    message = [
        {
            "type": "image",
            "source": {
                "media_type": "image/png",
                "path": "https://host/shot.png",
            },
        },
        {
            "type": "image",
            "source": {"media_type": "image/png", "path": "s3://b/x.png"},
        },
    ]
    _write(
        tmp_path,
        "t.atif.json",
        _build_document(
            steps=[{"step_id": 1, "source": "user", "message": message}]
        ),
    )
    source, loaded = _load(tmp_path, "t.atif.json")

    result = _ingest(loaded, source)

    assert result.status is IngestStatus.INGESTED
    assert {"path": "message[1]", "reason": "out_of_scope"} in _get_markers(
        result.document, "steps", 0
    )
    assert result.provenance.attachments == ()


def test_stage_7_a_path_outside_the_prefix_makes_it_partial(
    tmp_path: pathlib.Path,
) -> None:
    message = [
        {
            "type": "image",
            "source": {"media_type": "image/png", "path": "../x.png"},
        }
    ]
    _write(
        tmp_path,
        "runs/t.atif.json",
        _build_document(
            steps=[{"step_id": 1, "source": "user", "message": message}]
        ),
    )
    source = AtifFileSource(str(tmp_path / "runs"))

    result = _ingest(
        next(iter(source.load_trajectories(["t.atif.json"]))), source
    )

    assert result.status is IngestStatus.PARTIAL


# --- AtifFetcher --------------------------------------------------------------


def _build_recorder(store: InMemoryStore) -> TrajectoryRecorder:
    """Builds a `TrajectoryRecorder` writing ATIF rows into `store`.

    Args:
        store: Backing in-memory standalone store.

    Returns:
        Configured `TrajectoryRecorder` for `_INVESTIGATION` and `_AGENT`.
    """
    return TrajectoryRecorder(
        store=InMemoryTrajectoryStore(store, observed_agent_key=_AGENT),
        investigation_id=_INVESTIGATION,
        observed_agent_key=_AGENT,
        source="atif_files",
    )


def _build_fetcher(
    source: Any,
    *,
    store: InMemoryStore | None = None,
    objects: _DictObjects | None = None,
    **kwargs: Any,
) -> AtifFetcher:
    """Builds an `AtifFetcher` wired to in-memory test stores.

    Args:
        source: `TrajectorySource` under test.
        store: Optional in-memory store receiving recorded trajectories.
        objects: Optional in-memory object store for attachment copies.
        **kwargs: Extra keyword arguments forwarded to `AtifFetcher`.

    Returns:
        Configured `AtifFetcher`.
    """
    objects = objects or _DictObjects()
    return AtifFetcher(
        source,
        trajectory_file_store=_build_attachments(objects),
        investigation_id=_INVESTIGATION,
        memory_guard=kwargs.pop("memory_guard", lambda: False),
        recorder=_build_recorder(store or InMemoryStore()),
        **kwargs,
    )


def test_has_selector_and_precheck_reject_any_selector() -> None:
    fetcher = _build_fetcher(_FixedSource([]), selector_sql="SELECT 1")

    assert fetcher.has_selector
    rejection = fetcher.precheck_selector(_AGENT, _START, _END).rejection
    assert rejection is not None
    assert rejection.reason is selector.RejectionReason.SOURCE_TAKES_NO_SELECTOR


def test_precheck_without_a_selector_raises() -> None:
    fetcher = _build_fetcher(_FixedSource([]))

    assert not fetcher.has_selector
    with pytest.raises(ValueError, match="no selector"):
        fetcher.precheck_selector(_AGENT, _START, _END)


def test_the_sweep_refuses_a_selector_before_anything_is_read() -> None:
    source = _FixedSource([_build_with_image("a.atif.json")])
    fetcher = _build_fetcher(source, selector_sql="SELECT session_id FROM t")

    with pytest.raises(selector.SelectorRefused):
        _common.refuse_unvalidated_selector(
            fetcher,
            node_name="review",
            agent_name=_AGENT,
            start=_START,
            end=_END,
            limit=10,
        )
    assert source.list_limits == []


def test_count_scanned_calls_count_trajectories_and_records_it() -> None:
    fetcher = _build_fetcher(
        _FixedSource([_build_with_image("a"), _build_with_image("b")])
    )

    assert (
        fetcher.count_scanned(_AGENT, MetricType.MULTI_TURN, _START, _END) == 2
    )
    assert fetcher.counts.scanned == 2


def test_count_by_agent_is_empty() -> None:
    fetcher = _build_fetcher(_FixedSource([_build_with_image("a")]))

    assert fetcher.count_by_agent(MetricType.MULTI_TURN, _START, _END) == {}


def test_submit_query_refuses_single_turn() -> None:
    source = _FixedSource([_build_with_image("a")])

    with pytest.raises(ValueError, match="single-turn"):
        _build_fetcher(source).submit_query(
            _AGENT, MetricType.SINGLE_TURN, _START, _END
        )
    assert source.list_limits == []


def test_submit_query_samples_keys_and_keeps_them_under_the_investigation_id() -> (
    None
):
    source = _FixedSource(
        [_build_with_image(f"k{i}", trajectory_id=f"t{i}") for i in range(5)]
    )
    fetcher = _build_fetcher(source)

    execution_id = fetcher.submit_query(
        _AGENT, MetricType.MULTI_TURN, _START, _END, limit=3
    )

    assert execution_id == _INVESTIGATION
    assert source.list_limits == [3]
    assert source.loaded_keys == []


def test_fetch_page_pages_documents_and_counts_each_outcome() -> None:
    documents = [
        _build_with_image("a", trajectory_id="t-a"),
        FailedDocument(key="b", reason="invalid JSON"),
        _build_with_image("c", trajectory_id="t-a", session_id="s-c"),
        dataclasses.replace(
            _build_with_image("d", trajectory_id="t-d"), locations={}
        ),
        LoadedDocument(key="e", document={"agent": {"name": "x"}, "steps": []}),
    ]
    source = _FixedSource(
        documents, read_error=AttachmentUnreadableError(Reason.TOO_LARGE, "9")
    )
    store = InMemoryStore()
    fetcher = _build_fetcher(source, store=store, page_size=3)
    execution_id = fetcher.submit_query(
        _AGENT, MetricType.MULTI_TURN, _START, _END
    )

    first = fetcher.fetch_page(execution_id, MetricType.MULTI_TURN)
    second = fetcher.fetch_page(
        execution_id, MetricType.MULTI_TURN, page_token=first.next_page_token
    )

    assert first.next_page_token == "3"
    assert second.is_exhausted
    assert [t.trajectory_id for t in first.trajectories] == ["t-a"]
    assert first.trajectories[0].partial
    assert [t.trajectory_id for t in second.trajectories] == ["t-d"]
    assert first.dataset.eval_cases == []
    assert first.revisions == {"t-a": "2.3"}
    assert fetcher.counts == IngestionCounts(ingested=1, partial=1, failed=3)
    rows = {
        key[1]: row for key, row in store.investigation_trajectories.items()
    }
    assert {k: (r.ingest_status, r.ingest_reason) for k, r in rows.items()} == {
        "t-a": (IngestStatus.PARTIAL, None),
        "b": (IngestStatus.NOT_INGESTED, "invalid JSON"),
        "c": (IngestStatus.NOT_INGESTED, DUPLICATE_TRAJECTORY_ID),
        "t-d": (IngestStatus.INGESTED, None),
        "e": (IngestStatus.NOT_INGESTED, "agent.version: Field required"),
    }
    assert rows["t-a"].ingestion_source == "atif_files"
    # A rejected document read far enough keeps its session id.
    assert rows["c"].source_session_id == "s-c"
    # No bundle for a document that failed loading, the id or validation.
    assert set(store.trajectory_bundles) == {(_AGENT, "t-a"), (_AGENT, "t-d")}


def test_fetch_page_attaches_copied_attachment_entries_to_trajectories() -> (
    None
):
    source = _FixedSource([_build_with_image("a", trajectory_id="t-a")])
    fetcher = _build_fetcher(source)
    execution_id = fetcher.submit_query(
        _AGENT, MetricType.MULTI_TURN, _START, _END
    )

    page = fetcher.fetch_page(execution_id, MetricType.MULTI_TURN)

    assert len(page.trajectories) == 1
    attachments = page.trajectories[0].attachments
    assert len(attachments) == 1
    assert attachments[0].location == "steps[0].message[1]"
    assert attachments[0].media_type == "image/png"
    assert attachments[0].size_bytes == len(_PNG)
    assert attachments[0].uri.startswith("gs://jobs/aqa-trajectory-files/")


def test_the_memory_guard_stops_the_page_before_a_document() -> None:
    source = _FixedSource(
        [_build_with_image(k, trajectory_id=k) for k in "abcd"]
    )
    answers = iter([False, False, True])
    fetcher = _build_fetcher(source, memory_guard=lambda: next(answers))
    execution_id = fetcher.submit_query(
        _AGENT, MetricType.MULTI_TURN, _START, _END
    )

    page = fetcher.fetch_page(execution_id, MetricType.MULTI_TURN)

    assert page.memory_truncated
    assert page.is_exhausted
    assert [t.trajectory_id for t in page.trajectories] == ["a", "b"]
    # The guard runs before the source is asked for the next document, so the
    # third is never loaded.
    assert source.loaded_keys == ["a", "b"]
    # The documents the stop left unread are counted in `unread`.
    assert fetcher.counts == IngestionCounts(partial=0, ingested=2, unread=2)


def test_a_source_that_raises_rejects_one_document_not_the_page(
    caplog: pytest.LogCaptureFixture, monkeypatch: pytest.MonkeyPatch
) -> None:
    source = _FixedSource(
        [_build_with_image(k, trajectory_id=k) for k in "abc"]
    )
    original = source.load_trajectories

    def fail_on_b(
        keys: Sequence[str],
    ) -> Iterator[LoadedDocument | FailedDocument]:
        """Raises `RuntimeError` for key `'b'` and delegates all other keys.

        Args:
            keys: Document keys requested by the fetcher.

        Yields:
            Loaded documents for keys other than `'b'`.

        Raises:
            RuntimeError: When `'b'` is requested.
        """
        for key in keys:
            if key == "b":
                raise RuntimeError("boom")
            yield from original([key])

    monkeypatch.setattr(source, "load_trajectories", fail_on_b)
    store = InMemoryStore()
    fetcher = _build_fetcher(source, store=store)
    execution_id = fetcher.submit_query(
        _AGENT, MetricType.MULTI_TURN, _START, _END
    )

    with caplog.at_level(logging.WARNING):
        page = fetcher.fetch_page(execution_id, MetricType.MULTI_TURN)

    assert [t.trajectory_id for t in page.trajectories] == ["a", "c"]
    assert fetcher.counts.failed == 1
    row = store.investigation_trajectories[(_INVESTIGATION, "b")]
    assert row.ingest_reason == atif_fetcher.INGEST_ERROR
    assert "RuntimeError" in caplog.text
    assert "boom" not in caplog.text


# --- the recorder and storage -------------------------------------------------


def test_the_recorder_stores_an_atif_bundle_with_its_provenance() -> None:
    store = InMemoryStore()
    recorder = _build_recorder(store)
    document = _load_sample_run()
    provenance = AtifProvenance(
        source_uri="gs://bucket/t.json",
        source_updated_at=_NOW,
    )

    recorder.add(
        trajectory_id="run-42",
        session_id=None,
        trace_ids=(),
        status=IngestStatus.PARTIAL,
        agent_revision="2.3",
        trajectory=document,
        provenance=provenance,
    )
    recorder.flush()

    manifest = store.trajectory_bundles[(_AGENT, "run-42")].manifest
    assert manifest.trajectory_format == "atif"
    assert manifest.status is TrajectoryStatus.PARTIAL
    assert manifest.agent_revision == "2.3"
    assert (manifest.source_uri, manifest.source_updated_at) == (
        "gs://bucket/t.json",
        _NOW,
    )


def test_a_step_over_the_write_cap_is_left_out_and_the_copy_is_truncated(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    monkeypatch.setattr(bundles, "MAX_JSON_BYTES", 4096)
    loaded = dataclasses.replace(_build_with_image("a"), locations={})
    loaded.document["steps"][1]["observation"]["results"][0]["content"] = (
        "x" * 20_000
    )
    store = InMemoryStore()
    fetcher = _build_fetcher(_FixedSource([loaded]), store=store)
    execution_id = fetcher.submit_query(
        _AGENT, MetricType.MULTI_TURN, _START, _END
    )

    page = fetcher.fetch_page(execution_id, MetricType.MULTI_TURN)

    bundle = store.trajectory_bundles[(_AGENT, "run-42")]
    assert bundle.manifest.status is TrajectoryStatus.TRUNCATED
    stored = format_bundle("run-42", bundle)["atif"]
    assert stored is not None
    assert [step["step_id"] for step in stored["steps"]] == [1]
    # The sweep attempt is still ingested, and the page retains every step.
    assert fetcher.counts == IngestionCounts(ingested=1)
    row = store.investigation_trajectories[(_INVESTIGATION, "run-42")]
    assert row.ingest_status is IngestStatus.INGESTED
    assert len(page.trajectories[0].document["steps"]) == 2


def test_the_bigquery_row_carries_ingest_reason() -> None:
    client = mock.MagicMock()
    store = BigQueryTrajectoryStore(
        client=client, project_id="p", dataset="d", observed_agent_key=_AGENT
    )
    common = {
        "investigation_id": _INVESTIGATION,
        "observed_agent_key": _AGENT,
        "created_at": _NOW,
    }

    store.record_investigation_trajectories(
        [
            InvestigationTrajectory(
                **common, trajectory_id="a", ingest_status=IngestStatus.INGESTED
            ),
            InvestigationTrajectory(
                **common,
                trajectory_id="b",
                ingest_status=IngestStatus.NOT_INGESTED,
                ingest_reason="invalid JSON",
            ),
        ]
    )

    rows = client.load_table_from_json.call_args.args[0]
    assert rows[0]["ingest_reason"] is None
    assert rows[1]["ingest_reason"] == "invalid JSON"


def test_the_preview_collector_collects_an_atif_bundle() -> None:
    collector = preview._BundleCollector(observed_agent_key=_AGENT)
    sample = _load_sample_run()

    collector.add(
        trajectory_id="run-42",
        session_id=None,
        trace_ids=(),
        status=IngestStatus.INGESTED,
        trajectory=sample,
        provenance=AtifProvenance(),
    )

    assert len(collector.sightings) == 1
    sighting = collector.sightings[0]
    assert sighting.bundle.manifest.trajectory_id == "run-42"
    assert sighting.bundle.manifest.trajectory_format == "atif"
    assert sighting.case is None
    assert sighting.trajectory == sample


# --- wiring: build_fetcher, Page and the sweep -------------------------------


def _build_state(atif_uri: str, **fields: Any) -> dict[str, Any]:
    """Builds a serialized `WorkflowState` configured for `atif_files`.

    Args:
        atif_uri: Local directory path or `gs://` prefix for ATIF files.
        **fields: Additional `Config` field overrides.

    Returns:
        JSON-mode workflow state dictionary ready for node or sweep execution.
    """
    cfg = dataclasses.replace(
        config_module.config,
        observed_agent_name=_AGENT,
        telemetry_ingestion_source="atif_files",
        telemetry_dataset="",
        telemetry_table="",
        atif_uri=atif_uri,
        standalone=True,
        **fields,
    )
    state = WorkflowState.from_config(cfg).model_dump(mode="json")
    state.update(
        investigation_id=_INVESTIGATION,
        window_start=_START.isoformat(),
        window_end=_END.isoformat(),
        budget_per_metric=10,
    )
    return state


def test_build_fetcher_builds_an_atif_fetcher_without_a_telemetry_dataset(
    tmp_path: pathlib.Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    monkeypatch.setattr(objects_store, "jobs_store_factory", _DictObjects)
    ctx = mock.MagicMock(state=_build_state(str(tmp_path)))

    fetcher = _common.build_fetcher(ctx, recorder=mock.MagicMock())

    assert isinstance(fetcher, AtifFetcher)


def test_build_fetcher_requires_atif_uri() -> None:
    # A state can carry no `atif_uri`; the fetcher refuses it.
    state = {**_build_state("gs://runs-bucket/runs"), "atif_uri": ""}
    ctx = mock.MagicMock(state=state)

    with pytest.raises(ValueError, match="requires atif_uri"):
        _common.build_fetcher(ctx, recorder=mock.MagicMock())


def test_build_fetcher_refuses_local_atif_uri_when_not_standalone(
    tmp_path: pathlib.Path,
) -> None:
    state = {**_build_state(str(tmp_path)), "standalone": False}
    ctx = mock.MagicMock(state=state)

    with pytest.raises(ValueError, match="local directory"):
        _common.build_fetcher(ctx, recorder=mock.MagicMock())


def test_workflow_state_carries_the_atif_fields() -> None:
    state = _build_state("gs://bucket/runs", atif_glob="**/*.json")

    assert state["atif_uri"] == "gs://bucket/runs"
    assert state["atif_glob"] == "**/*.json"
    assert (
        config_module.extract_agent_config(
            dataclasses.replace(config_module.config, atif_uri="gs://b/p")
        ).atif_uri
        == "gs://b/p"
    )


def test_a_page_counts_its_cases_and_its_documents() -> None:
    page = Page(
        dataset=EvaluationDataset(eval_cases=[]),
        next_page_token=None,
        trajectories=(IngestedTrajectory("a", {}), IngestedTrajectory("b", {})),
    )

    assert page.trajectory_count == 2


def _find_nothing(*args: Any, **kwargs: Any) -> list[Any]:
    """Stub session reviewer that reports no findings.

    Args:
        *args: Ignored positional arguments.
        **kwargs: Ignored keyword arguments.

    Returns:
        Empty list of findings.
    """
    return []


class _Capture:
    """An `Evaluation` keeping the pages it was given."""

    name = "capture"
    findings_count = 0
    rubrics_count = 0
    pending_count = 0

    def __init__(self) -> None:
        """Initializes empty captured page and outcome collections."""
        self.pages: list[Page] = []
        self.outcomes: dict[str, str] = {}

    def evaluate(self, state: Any, page: Page) -> None:
        """Appends `page` to `self.pages`.

        Args:
            state: Workflow state (ignored).
            page: Ingested page to capture.
        """
        self.pages.append(page)

    def finish(self, state: Any) -> None:
        """No-op completion hook.

        Args:
            state: Workflow state (ignored).
        """
        pass

    def render_summary(self) -> str:
        """Returns a fixed summary string.

        Returns:
            The string `'captured'`.
        """
        return "captured"


def _run_review_sweep(
    state: dict[str, Any], *evaluations: Any
) -> tuple[list[str], dict[str, Any]]:
    """Runs `_sweep.run_sweep` with a stub `ReviewEvaluation` and extra evaluators.

    Args:
        state: Serialized workflow state dictionary.
        *evaluations: Additional `Evaluation` instances to run alongside review.

    Returns:
        Tuple of `(summary_lines, state)`.
    """
    review = ReviewEvaluation(_find_nothing, InvestigationGoal())
    lines = _sweep.run_sweep(
        mock.MagicMock(state=state),
        [review, *evaluations],
        node_name="review",
        budget=10,
    )
    return lines, state


def test_an_empty_standalone_window_names_atif_uri(
    tmp_path: pathlib.Path,
) -> None:
    (tmp_path / "empty").mkdir()
    with backends.override_providers(
        standalone=True, jobs_dir=tmp_path / "jobs"
    ):
        with pytest.raises(_sweep.EmptyWindowError, match="under atif_uri"):
            _run_review_sweep(_build_state(str(tmp_path / "empty")))


def test_a_deployed_empty_window_line_names_atif_uri() -> None:
    line = _sweep.render_nothing_evaluated_line(
        {"telemetry_ingestion_source": "atif_files", "atif_uri": "gs://b/runs"},
        0,
        _AGENT,
        _START,
        _END,
    )

    assert "`gs://b/runs`" in line


def test_a_standalone_investigation_stores_the_sample_run_and_rebuilds_it(
    tmp_path: pathlib.Path,
) -> None:
    """Files in a directory -> ingestion -> stored bundle -> the document again."""
    runs = tmp_path / "runs"
    _write_sample_run(runs)
    capture = _Capture()

    with backends.override_providers(
        standalone=True, jobs_dir=tmp_path / ".aqua" / "jobs"
    ) as store:
        lines, state = _run_review_sweep(_build_state(str(runs)), capture)

        assert store is not None
        (page,) = capture.pages
        (ingested,) = page.trajectories
        annotated = ingested.document
        bundle = store.trajectory_bundles[(_AGENT, "run-42")]
        formatted = format_bundle("run-42", bundle)
        image_copy = pathlib.Path(
            bundle.manifest.attachments[0].uri
        ).read_bytes()

    assert ingested.trajectory_id == "run-42"
    assert formatted["format"] == "atif"
    assert formatted["atif"] == annotated
    assert formatted["steps_returned"] == formatted["step_count"] == 4
    assert image_copy == _PNG
    # The subagent file is embedded, and the reference carries its resolved id.
    (subagent,) = annotated["subagent_trajectories"]
    assert subagent["trajectory_id"] == "qa"
    assert annotated["steps"][1]["observation"]["results"][1][
        "subagent_trajectory_ref"
    ] == [{"trajectory_path": "subagents/t-001-qa.json", "trajectory_id": "qa"}]
    assert bundle.manifest.agent_revision == "2.3"
    row = store.investigation_trajectories[(_INVESTIGATION, "run-42")]
    assert row.ingest_status is IngestStatus.INGESTED
    assert state["counters"]["trajectories_ingested"] == 1
    assert state["counters"]["trajectories_evaluated"] == 1
    assert lines[0].startswith("**Session review:** 1 session(s) reviewed")


def test_atif_files_has_no_starter_selector() -> None:
    assert (
        starter.build_starter_selector(
            "atif_files", project_id="p", dataset="", telemetry_table=""
        )
        == ""
    )


def test_a_rejected_row_never_shares_an_id_with_another_row(
    tmp_path: pathlib.Path,
) -> None:
    # The valid document claims the invalid file's path as its id first.
    _write(
        tmp_path, "a.atif.json", _build_document(trajectory_id="z.atif.json")
    )
    _write(tmp_path, "z.atif.json", b"{not json")
    store = InMemoryStore()
    source = AtifFileSource(str(tmp_path))
    fetcher = _build_fetcher(source, store=store)
    execution_id = fetcher.submit_query(
        _AGENT, MetricType.MULTI_TURN, _START, _END
    )

    fetcher.fetch_page(execution_id, MetricType.MULTI_TURN)

    rows = {
        key[1]: row for key, row in store.investigation_trajectories.items()
    }
    assert {k: r.ingest_status for k, r in rows.items()} == {
        "z.atif.json": IngestStatus.INGESTED,
        "z.atif.json#2": IngestStatus.NOT_INGESTED,
    }
    assert fetcher.counts == IngestionCounts(ingested=1, failed=1)


def test_a_page_carries_cases_or_documents_never_both() -> None:
    with pytest.raises(ValueError, match="not both"):
        Page(
            dataset=EvaluationDataset(eval_cases=[make_agent_case("s1")]),
            next_page_token=None,
            trajectories=(IngestedTrajectory("a", {}),),
        )


def test_a_fetcher_built_without_storing_files_has_no_store(
    tmp_path: pathlib.Path,
) -> None:
    """A selector preview builds its fetcher this way, and copies nothing."""
    ctx = mock.MagicMock(state=_build_state(str(tmp_path)))

    fetcher = _common.build_fetcher(
        ctx, recorder=mock.MagicMock(), store_trajectory_files=False
    )

    assert isinstance(fetcher, AtifFetcher)
    assert fetcher._trajectory_file_store is None


def test_an_atif_review_does_not_run_custom_metrics(
    tmp_path: pathlib.Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    runs = tmp_path / "runs"
    _write_sample_run(runs)
    monkeypatch.setattr(
        _common,
        "metric_library_factory",
        lambda _ctx: (MetricLibrary({"m": make_code_metric(1.0)}), ""),
    )
    monkeypatch.setattr(
        _common, "session_reviewer_factory", lambda _ctx: _find_nothing
    )
    monkeypatch.setattr(
        _common, "goal_loader", lambda _ctx: InvestigationGoal()
    )
    state = _build_state(str(runs))

    with backends.override_providers(
        standalone=True, jobs_dir=tmp_path / ".aqua" / "jobs"
    ):
        nodes.review_node._func(mock.MagicMock(state=state))

    progress = json.dumps(state.get("progress_log", ""))
    assert "never returned a verdict" not in progress
    assert "Custom metrics are not run on ATIF trajectories." in progress
    assert state["metrics_detail"]["m"]["not_run"] == ATIF_METRICS_NOT_RUN


def test_the_custom_metrics_note_is_its_own_summary_line(
    tmp_path: pathlib.Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    runs = tmp_path / "runs"
    _write_sample_run(runs)
    monkeypatch.setattr(
        _common,
        "metric_library_factory",
        lambda _ctx: (MetricLibrary({"m": make_code_metric(1.0)}), ""),
    )
    monkeypatch.setattr(
        _common, "session_reviewer_factory", lambda _ctx: _find_nothing
    )
    monkeypatch.setattr(
        _common, "goal_loader", lambda _ctx: InvestigationGoal()
    )
    state = _build_state(str(runs))

    with backends.override_providers(
        standalone=True, jobs_dir=tmp_path / ".aqua" / "jobs"
    ):
        nodes.review_node._func(mock.MagicMock(state=state))

    lines = state["progress_log"][-1].splitlines()
    coverage = [line for line in lines if line.startswith("Not checked: ")]
    assert len(coverage) == 1
    assert coverage[0].endswith(").")
    assert "Custom metrics" not in coverage[0]
    assert "Custom metrics are not run on ATIF trajectories." in lines


def test_eval_single_turn_skips_atif_files_when_metrics_are_configured(
    tmp_path: pathlib.Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    def fail_fetcher(_ctx: Any) -> Any:
        """Fails the test if single-turn eval tries to build a fetcher.

        Args:
            _ctx: Workflow context (unused).

        Raises:
            AssertionError: Always raised.
        """
        raise AssertionError("single-turn eval must not build a fetcher")

    monkeypatch.setattr(_common, "fetcher_factory", fail_fetcher)
    state = _build_state(str(tmp_path))
    state["single_turn_metrics"] = ["tool_use_quality"]

    nodes.eval_single_turn_node._func(mock.MagicMock(state=state))

    progress = json.dumps(state.get("progress_log", ""))
    assert "single-turn evaluation is not run on ATIF trajectories" in progress


def test_eval_multi_turn_ingests_atif_files_without_building_evaluator(
    tmp_path: pathlib.Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    runs = tmp_path / "runs"
    _write_sample_run(runs)

    def fail_evaluator(_ctx: Any) -> Any:
        """Fails the test if multi-turn eval constructs an evaluator for ATIF.

        Args:
            _ctx: Workflow context (unused).

        Raises:
            AssertionError: Always raised.
        """
        raise AssertionError(
            "multi-turn eval must not build an evaluator for ATIF files"
        )

    monkeypatch.setattr(_common, "evaluator_factory", fail_evaluator)
    state = _build_state(str(runs))
    state["multi_turn_metrics"] = ["task_success"]

    with backends.override_providers(
        standalone=True, jobs_dir=tmp_path / ".aqua" / "jobs"
    ) as store:
        nodes.eval_multi_turn_node._func(mock.MagicMock(state=state))

        assert store is not None
        assert (_AGENT, "run-42") in store.trajectory_bundles

    progress = json.dumps(state.get("progress_log", ""))
    assert "0 trajectory(s) evaluated" in progress


# --- the trajectory id --------------------------------------------------------


def test_the_trajectory_id_is_the_field_else_the_key() -> None:
    key = "trial-1/agent/trajectory.json"
    at_limit = "x" * MAX_TRAJECTORY_ID_CHARS
    over_limit = "x" * (MAX_TRAJECTORY_ID_CHARS + 1)

    assert resolve_trajectory_id({"trajectory_id": "run-42"}, key) == "run-42"
    assert resolve_trajectory_id({"trajectory_id": at_limit}, key) == at_limit
    assert resolve_trajectory_id({"trajectory_id": over_limit}, key) == key
    assert resolve_trajectory_id({"session_id": "s-7"}, key) == key
    assert resolve_trajectory_id({"trajectory_id": ""}, key) == key
    assert resolve_trajectory_id({"trajectory_id": " \t"}, key) == key
    assert resolve_trajectory_id({"trajectory_id": 7}, key) == key


def test_extract_session_id_bounds_and_validates_type() -> None:
    at_limit = "s" * MAX_SESSION_ID_CHARS
    over_limit = "s" * (MAX_SESSION_ID_CHARS + 1)

    assert extract_session_id({"session_id": "s-7"}) == "s-7"
    assert extract_session_id({"session_id": at_limit}) == at_limit
    assert extract_session_id({"session_id": over_limit}) is None
    assert extract_session_id({"session_id": 42}) is None
    assert extract_session_id({}) is None
    assert extract_session_id("not a dict") is None


def test_unexpected_ingestion_error_preserves_source_uri_and_key(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    key = "runs/t-1.atif.json"
    source_uri = f"gs://bucket/{key}"
    loaded = LoadedDocument(
        key=key,
        document={
            "schema_version": "ATIF-v1.8",
            "session_id": "s-1",
            "agent": {"name": _AGENT, "version": "1.0"},
            "steps": [{"step_id": 1, "source": "user", "message": "hi"}],
        },
        source_uri=source_uri,
        source_updated_at=_START,
    )

    def raise_boom(*_args: Any, **_kwargs: Any) -> Any:
        """Raises `RuntimeError` to simulate an unexpected annotation error.

        Args:
            *_args: Ignored positional arguments.
            **_kwargs: Ignored keyword arguments.

        Raises:
            RuntimeError: Always raised.
        """
        raise RuntimeError("boom after validation")

    monkeypatch.setattr(
        "ambient_quality_agent.tools.ingestion.atif_ingest.annotate_document",
        raise_boom,
    )
    fetcher = AtifFetcher(_FixedSource([loaded]), trajectory_file_store=None)
    result = fetcher._load_and_ingest(key)

    assert result.status is IngestStatus.NOT_INGESTED
    assert result.trajectory_id == key
    assert result.provenance.source_uri == source_uri
    assert result.provenance.source_updated_at == _START


def test_unexpected_ingestion_error_does_not_claim_trajectory_id(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    first = _build_with_image("runs/a.atif.json", trajectory_id="shared-run")
    second = _build_with_image("runs/b.atif.json", trajectory_id="shared-run")
    source = _FixedSource([first, second])
    calls = 0

    def fail_first_read(attachment: ExternalAttachment) -> bytes:
        """Raises an unexpected error on the first attachment read only.

        Args:
            attachment: External attachment descriptor to read.

        Returns:
            Synthetic PNG bytes on subsequent calls.

        Raises:
            RuntimeError: On the first call.
        """
        nonlocal calls
        calls += 1
        if calls == 1:
            raise RuntimeError("unexpected storage error")
        return _PNG

    monkeypatch.setattr(source, "read_attachment", fail_first_read)
    store = InMemoryStore()
    fetcher = _build_fetcher(source, store=store)
    execution_id = fetcher.submit_query(
        _AGENT, MetricType.MULTI_TURN, _START, _END
    )

    page = fetcher.fetch_page(execution_id, MetricType.MULTI_TURN)

    assert [t.trajectory_id for t in page.trajectories] == ["shared-run"]
    rows = {
        key[1]: row for key, row in store.investigation_trajectories.items()
    }
    assert rows["runs/a.atif.json"].ingest_status is IngestStatus.NOT_INGESTED
    assert rows["runs/a.atif.json"].ingest_reason == atif_fetcher.INGEST_ERROR
    assert rows["shared-run"].ingest_status is IngestStatus.INGESTED


def test_fetch_page_forwards_sampling_records_and_seed() -> None:
    weighted = SamplingRecord(
        inclusion_probability=0.8,
        weight=5.0,
        signals=SamplingSignals(has_error=True),
    )
    uniform = SamplingRecord(inclusion_probability=0.25)
    source = _FixedSource(
        [
            _build_with_image("a", trajectory_id="t-a"),
            FailedDocument(key="b", reason="invalid JSON"),
            _build_with_image("c", trajectory_id="t-c"),
        ],
        sampling_by_key={"a": weighted, "b": uniform, "c": None},
    )
    store = InMemoryStore()
    fetcher = _build_fetcher(source, store=store, page_size=2)

    execution_id = fetcher.submit_query(
        _AGENT,
        MetricType.MULTI_TURN,
        _START,
        _END,
        limit=3,
        sampling_seed="seed-42",
    )
    first = fetcher.fetch_page(execution_id, MetricType.MULTI_TURN)
    second = fetcher.fetch_page(
        execution_id, MetricType.MULTI_TURN, page_token=first.next_page_token
    )

    assert source.sampling_seeds == ["seed-42"]
    assert first.sampling == {"t-a": weighted}
    assert second.sampling == {}
    rows = {
        key[1]: row for key, row in store.investigation_trajectories.items()
    }
    assert rows["t-a"].inclusion_probability == pytest.approx(0.8)
    assert rows["t-a"].sampling_weight == pytest.approx(5.0)
    assert rows["t-a"].sampling_signals == SamplingSignals(has_error=True)
    assert rows["b"].inclusion_probability == pytest.approx(0.25)
    assert rows["b"].sampling_weight is None
    assert rows["t-c"].inclusion_probability is None


def test_a_raising_load_still_records_the_sampling_probability(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    source = _FixedSource([_build_with_image("a", trajectory_id="t-a")])

    def raise_boom(
        keys: Sequence[str],
    ) -> Iterator[LoadedDocument | FailedDocument]:
        """Raises `RuntimeError` when `load_trajectories` is called.

        Args:
            keys: Document keys requested by the fetcher (unused).

        Raises:
            RuntimeError: Always raised.
        """
        del keys
        raise RuntimeError("boom")

    monkeypatch.setattr(source, "load_trajectories", raise_boom)
    store = InMemoryStore()
    fetcher = _build_fetcher(source, store=store)
    execution_id = fetcher.submit_query(
        _AGENT, MetricType.MULTI_TURN, _START, _END
    )

    page = fetcher.fetch_page(execution_id, MetricType.MULTI_TURN)

    assert page.trajectories == ()
    assert page.sampling == {}
    row = store.investigation_trajectories[(_INVESTIGATION, "a")]
    assert row.ingest_status is IngestStatus.NOT_INGESTED
    assert row.inclusion_probability == pytest.approx(1.0)


def test_an_atif_sweep_estimates_all_traffic_from_uniform_sample(
    tmp_path: pathlib.Path,
    caplog: pytest.LogCaptureFixture,
) -> None:
    runs = tmp_path / "runs"
    for i in range(4):
        _write(
            runs, f"t-{i}.atif.json", _build_document(trajectory_id=f"t-{i}")
        )

    class _SplitVerdict(_Capture):
        def evaluate(self, state: Any, page: Page) -> None:
            """Marks the first trajectory failed and the rest passed.

            Args:
                state: Workflow state forwarded to `_Capture.evaluate`.
                page: Ingested page to score.
            """
            super().evaluate(state, page)
            for idx, item in enumerate(page.trajectories):
                self.outcomes[item.trajectory_id] = (
                    "failed" if idx == 0 else "passed"
                )

    verdict = _SplitVerdict()
    state = _build_state(str(runs))
    state["data_sampling"] = "uniform"
    with (
        caplog.at_level(logging.WARNING),
        backends.override_providers(
            standalone=True, jobs_dir=tmp_path / ".aqua" / "jobs"
        ) as store,
    ):
        _sweep.run_sweep(
            mock.MagicMock(state=state),
            [verdict],
            node_name="review",
            budget=2,
        )

        assert store is not None
        rows = list(store.investigation_trajectories.values())

    assert "carry no sampling probability" not in caplog.text
    assert len(state[_sweep.TRAJECTORIES_REPRESENTED_KEY]) == 2
    for weight in state[_sweep.TRAJECTORIES_REPRESENTED_KEY].values():
        assert weight == pytest.approx(2.0)
    assert state["counters"]["trajectories_scanned"] == 4
    assert state["counters"]["trajectories_evaluated"] == 2
    assert state["counters"]["estimated_trajectories_eval_passed"] == 2
    assert state["counters"]["estimated_trajectories_eval_failed"] == 2
    assert state["counters"]["trajectories_evaluated_with_risk_signals"] == 0
    assert len(rows) == 2
    assert all(row.inclusion_probability == pytest.approx(0.5) for row in rows)


def test_an_atif_sweep_samples_weighted_by_default_and_counts_risk_signals(
    tmp_path: pathlib.Path,
    caplog: pytest.LogCaptureFixture,
) -> None:
    runs = tmp_path / "runs"
    _write(
        runs,
        "t-err.atif.json",
        _build_document(
            trajectory_id="t-err",
            extra={"error": {"type": "TIMEOUT", "message": "30s"}},
        ),
    )
    _write(
        runs,
        "t-ok.atif.json",
        _build_document(trajectory_id="t-ok"),
    )

    capture = _Capture()
    state = _build_state(str(runs))
    with (
        caplog.at_level(logging.WARNING),
        backends.override_providers(
            standalone=True, jobs_dir=tmp_path / ".aqua" / "jobs"
        ) as store,
    ):
        _sweep.run_sweep(
            mock.MagicMock(state=state),
            [capture],
            node_name="review",
            budget=10,
        )

        assert store is not None
        rows = {
            row.trajectory_id: row
            for row in store.investigation_trajectories.values()
        }

    assert "carry no sampling probability" not in caplog.text
    assert state["counters"]["trajectories_scanned"] == 2
    assert state["counters"]["trajectories_evaluated_with_risk_signals"] == 1
    assert rows["t-err"].inclusion_probability == pytest.approx(1.0)
    assert rows["t-err"].sampling_weight is not None
    assert rows["t-err"].sampling_weight > 1.0
    assert rows["t-err"].sampling_signals == SamplingSignals(has_error=True)
    assert rows["t-ok"].inclusion_probability == pytest.approx(1.0)
    assert rows["t-ok"].sampling_weight == pytest.approx(1.0)
    assert rows["t-ok"].sampling_signals == SamplingSignals()


def test_gcs_to_gcs_attachment_copy_streams_hash_and_rewrites_without_buffering() -> (
    None
):
    document = _load_sample_run()
    root_bytes = json.dumps(document).encode()
    client = FakeGcsClient(
        {
            ("producer-bucket", "runs/t-001.atif.json"): root_bytes,
            ("producer-bucket", "runs/images/shot.png"): _PNG,
        }
    )
    client.updated[("producer-bucket", "runs/t-001.atif.json")] = _NOW
    client.rewrite_steps[("producer-bucket", "runs/images/shot.png")] = 2
    source = AtifFileSource(
        "gs://producer-bucket/runs", client_factory=lambda: client
    )
    jobs_store = GcsObjectStore("jobs-bucket", client_factory=lambda: client)
    file_store = TrajectoryFileStore(jobs_store, _AGENT, today=_NOW.date)

    loaded = next(iter(source.load_trajectories(["t-001.atif.json"])))
    assert isinstance(loaded, LoadedDocument)
    assert loaded.size_bytes == len(root_bytes)

    result = ingest_atif_document(
        loaded,
        source=source,
        ledger={},
        trajectory_file_store=file_store,
    )

    expected_sha = hashlib.sha256(_PNG).hexdigest()
    expected_obj = f"aqa-trajectory-files/{_AGENT}/{_NOW.date().isoformat()}/{expected_sha}"
    assert result.status is IngestStatus.INGESTED
    assert len(result.provenance.attachments) == 1
    attachment = result.provenance.attachments[0]
    assert attachment.sha256 == expected_sha
    assert attachment.size_bytes == len(_PNG)
    assert attachment.uri == f"gs://jobs-bucket/{expected_obj}"
    assert client.contents[("jobs-bucket", expected_obj)] == _PNG
    # Attachment was stream-hashed and copied server-side, never buffered via
    # download_as_bytes or upload_from_string.
    assert ("producer-bucket", "runs/images/shot.png") not in client.downloads
    assert client.uploads == []
    assert [req[0] for req in client.open_requests] == ["runs/images/shot.png"]
    assert client.open_requests[0][1]["raw"] is True
    assert client.open_requests[0][1]["if_generation_match"] == 1
    assert len(client.rewrites) == 2
    assert client.rewrites[0][0] == ("producer-bucket", "runs/images/shot.png")
    assert client.rewrites[0][1] == ("jobs-bucket", expected_obj)
    assert client.rewrites[0][2]["if_source_generation_match"] == 1

    # A second ingestion of the same attachment deduplicates without rewriting.
    client.rewrites.clear()
    loaded_again = next(iter(source.load_trajectories(["t-001.atif.json"])))
    assert isinstance(loaded_again, LoadedDocument)
    second = ingest_atif_document(
        loaded_again,
        source=source,
        ledger={},
        trajectory_file_store=file_store,
    )
    assert second.status is IngestStatus.INGESTED
    assert second.provenance.attachments[0].uri == attachment.uri
    assert client.rewrites == []


def test_gcs_to_gcs_copy_marks_too_large_and_source_mutation_without_corrupting() -> (
    None
):
    document = _load_sample_run()
    client = FakeGcsClient(
        {
            ("producer-bucket", "runs/t-001.atif.json"): json.dumps(
                document
            ).encode(),
            ("producer-bucket", "runs/images/shot.png"): b"x" * 100,
        }
    )
    # Under-report metadata size so the streaming byte cap itself must trigger.
    client.listed_sizes[("producer-bucket", "runs/images/shot.png")] = 10
    source = AtifFileSource(
        "gs://producer-bucket/runs",
        client_factory=lambda: client,
        limits=AtifLimits(attachment_bytes=50),
    )
    jobs_store = GcsObjectStore("jobs-bucket", client_factory=lambda: client)
    file_store = TrajectoryFileStore(jobs_store, _AGENT, today=_NOW.date)

    loaded = next(iter(source.load_trajectories(["t-001.atif.json"])))
    assert isinstance(loaded, LoadedDocument)
    oversized = ingest_atif_document(
        loaded,
        source=source,
        ledger={},
        trajectory_file_store=file_store,
    )
    assert oversized.status is IngestStatus.PARTIAL
    assert oversized.provenance.attachments == ()
    assert client.rewrites == []
    assert any(
        m.get("reason") == "too_large"
        for m in _get_markers(oversized.document, "steps", 0)
    )

    # Simulate the source object changing between streaming hash and rewrite.
    client.listed_sizes.pop(("producer-bucket", "runs/images/shot.png"))
    client.contents[("producer-bucket", "runs/images/shot.png")] = _PNG
    source_full = AtifFileSource(
        "gs://producer-bucket/runs", client_factory=lambda: client
    )
    loaded_mut = next(iter(source_full.load_trajectories(["t-001.atif.json"])))
    assert isinstance(loaded_mut, LoadedDocument)
    original_hash = source_full.hash_attachment

    def hash_then_mutate(
        attachment: ExternalAttachment,
    ) -> tuple[str, int, int | None]:
        """Hashes the attachment, then bumps its generation before rewrite runs.

        Args:
            attachment: External attachment descriptor to hash.

        Returns:
            Tuple of `(sha256, size_bytes, stale_generation)`.
        """
        result = original_hash(attachment)
        client.generations[("producer-bucket", "runs/images/shot.png")] = 99
        return result

    with mock.patch.object(
        source_full, "hash_attachment", side_effect=hash_then_mutate
    ):
        mutated = ingest_atif_document(
            loaded_mut,
            source=source_full,
            ledger={},
            trajectory_file_store=file_store,
        )

    assert mutated.status is IngestStatus.PARTIAL
    assert mutated.provenance.attachments == ()
    assert any(
        m.get("reason") == "read_error"
        for m in _get_markers(mutated.document, "steps", 0)
    )


def test_fetch_page_splits_and_flushes_when_page_max_bytes_is_reached(
    tmp_path: pathlib.Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    runs = tmp_path / "runs"
    for name in ("a", "b", "c"):
        _write(
            runs,
            f"{name}.atif.json",
            _build_document(
                trajectory_id=f"run-{name}",
                steps=[{"step_id": 1, "source": "user", "message": "x" * 1000}],
            ),
        )
    store = InMemoryStore()
    recorder = _build_recorder(store)
    flushes = 0
    original_flush = recorder.flush

    def count_flushes() -> None:
        """Counts `TrajectoryRecorder.flush` calls and delegates to `recorder`."""
        nonlocal flushes
        flushes += 1
        original_flush()

    monkeypatch.setattr(recorder, "flush", count_flushes)
    source = AtifFileSource(str(runs))
    # Cap smaller than a single document: each large doc gets its own 1-doc page.
    fetcher = AtifFetcher(
        source,
        trajectory_file_store=_build_attachments(_DictObjects()),
        investigation_id=_INVESTIGATION,
        memory_guard=lambda: False,
        recorder=recorder,
        page_size=20,
        page_max_bytes=500,
    )
    execution_id = fetcher.submit_query(
        _AGENT, MetricType.MULTI_TURN, _START, _END, limit=10
    )

    pages: list[Page] = []
    token: str | None = None
    while True:
        page = fetcher.fetch_page(
            execution_id, MetricType.MULTI_TURN, page_token=token
        )
        pages.append(page)
        assert page.memory_truncated is False
        if page.is_exhausted:
            break
        token = page.next_page_token

    assert [len(p.trajectories) for p in pages] == [1, 1, 1]
    assert flushes == 3
    assert fetcher.counts == IngestionCounts(ingested=3)
    assert sorted(t.trajectory_id for p in pages for t in p.trajectories) == [
        "run-a",
        "run-b",
        "run-c",
    ]
    assert set(store.trajectory_bundles) == {
        (_AGENT, "run-a"),
        (_AGENT, "run-b"),
        (_AGENT, "run-c"),
    }


def test_atif_file_source_size_bytes_includes_embedded_subagents(
    tmp_path: pathlib.Path,
) -> None:
    runs = tmp_path / "runs"
    root_bytes = _write_sample_run(runs)
    sub_bytes = (runs / "subagents/t-001-qa.json").read_bytes()
    source = AtifFileSource(str(runs))

    loaded = next(iter(source.load_trajectories(["t-001.atif.json"])))

    assert isinstance(loaded, LoadedDocument)
    assert loaded.size_bytes == len(root_bytes) + len(sub_bytes)
