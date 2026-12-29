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

"""`AtifFileSource`: ATIF trajectory files under a GCS prefix or a directory.

One attached prefix holds one agent's trajectories. Because ATIF step
timestamps are optional, a document falls in the sweep window based on its
object time. The source finds root files by name without reading them, matching
`*.atif.json` directly in the prefix or in `trajectories/` under it.

For any other layout, `atif_glob` replaces that rule (for example,
`**/agent/trajectory.json` finds Harbor trial roots).

Root matching (default rule vs `atif_glob="**/agent/trajectory.json"`)::

    t-001.atif.json                  default: root
    trajectories/t-001.atif.json     default: root
    a/trajectories/t-001.atif.json   default: skipped (nested too deep)
    subagents/t-001-qa.json          default: skipped
    trial-1/agent/trajectory.json    default: skipped; matched by the glob

Counting and then listing the same window lists the prefix once. Roots are
loaded one at a time, each when the caller asks for the next one. Loading a
root:

1. Reads the file whole, refusing one over the document cap ("too_large").
2. Parses it strictly ("invalid JSON" past 256 levels of nesting), refusing
   JSON that is not an object ("not an ATIF document").
3. Resolves every reference and embeds external subagents
   (`atif_references`).

Validation, the trajectory id and copying run later, in ingestion, for every
source alike. A problem with one document or one reference never raises; a
failed document becomes a `FailedDocument` with the reason, and an unreadable
reference gets a marker.

Wiring::

    ingestion (the caller)
        │ count_trajectories(), list_trajectory_keys(),
        │ load_trajectories(), read_attachment(), hash_attachment()
        ▼
    AtifFileSource ──► aqua_atif: parse_document(), list_holders(),
        │              extract_result_error(), extract_step_or_trajectory_error()
        ├─► sampling: select_weighted_candidates()
        ├─► atif_references.DocumentResolver
        │        │   ──► aqua_atif: validate_document()
        │        │   ──► trajectory_source: check_data_url()
        ▼        ▼
    atif_files.AtifFiles ◄── GcsAtifFiles, LocalAtifFiles
"""

from __future__ import annotations

import collections
import concurrent.futures
import datetime as dt
import logging
import random
import re
import threading
from collections.abc import Callable, Iterator, Mapping, Sequence
from typing import Any, Literal

from ambient_quality_agent.tools.ingestion import sampling
from ambient_quality_agent.tools.ingestion.atif_files import (
    AtifFiles,
    ObjectInfo,
    ObjectReadError,
    ObjectTooLargeError,
    PathOutsidePrefixError,
    create_atif_files,
    normalize_utc,
)
from ambient_quality_agent.tools.ingestion.atif_references import (
    AtifLimits,
    DocumentResolver,
    ResolutionAbortedError,
)
from ambient_quality_agent.tools.ingestion.models import SamplingRecord
from ambient_quality_agent.tools.ingestion.sampling import (
    NORMAL_FINISH_REASONS,
    SamplingMethod,
    TrajectoryMeasures,
)
from ambient_quality_agent.tools.ingestion.trajectory_source import (
    LOAD_ERROR,
    PATH_TRAVERSAL,
    READ_ERROR,
    TOO_LARGE,
    AttachmentUnreadableError,
    ExternalAttachment,
    FailedDocument,
    LoadedDocument,
    SampledKey,
    WindowCount,
)
from aqua_atif import (
    DocumentRejectedError,
    HolderKind,
    Reason,
    extract_result_error,
    extract_step_or_trajectory_error,
    list_holders,
    parse_document,
)
from aqua_atif.validation import NOT_ATIF

_LOGGER = logging.getLogger(__name__)


MAX_GLOB_DOUBLE_STARS = 2
"""Maximum number of `**` wildcards allowed in an `atif_glob`, to keep
matching fast."""

DEFAULT_WEIGHTED_CANDIDATE_LIMIT = 1_000
"""Most root files `AtifFileSource` reads for weighted sampling before falling
back to uniform sampling."""

DEFAULT_WEIGHTED_MAX_BYTES = 256 * 1024 * 1024
"""Most total JSON bytes (roots and external subagents) `AtifFileSource` reads
for weighted sampling before falling back to uniform sampling."""

DEFAULT_WEIGHTED_MAX_FILES = 4_000
"""Most total JSON files (roots and external subagents) `AtifFileSource` reads
for weighted sampling before falling back to uniform sampling."""

_WEIGHTED_READ_WORKERS = 16
"""Maximum concurrent threads loading candidate documents for weighted sampling."""

# ADK's built-in hand-off tool routes a turn rather than doing its work.
_TRANSFER_TOOL = "transfer_to_agent"

_NORMAL_FINISH_REASON_SET = frozenset(NORMAL_FINISH_REASONS)


def build_glob_pattern(pattern: str) -> re.Pattern[str]:
    """Builds the regular expression of an `atif_glob`.

    `*` and `?` match within one path segment, `**` across segments, and
    `[...]` a character class (`[!...]` negated). Leading and trailing `/` are
    ignored.

    Args:
        pattern: The glob, relative to the prefix.

    Returns:
        A pattern that matches whole keys.

    Raises:
        ValueError: When the glob is not valid, such as a class with a bad
            range (`[z-a]`) or a nested `[` (`[[:alpha:]]`), which globs here
            do not support, or it holds more than `MAX_GLOB_DOUBLE_STARS`
            `**`.
    """
    trimmed = pattern.strip("/")
    # Each `**` multiplies the ways a key can be split between the pattern's
    # parts, so a glob with many of them would make every match slow.
    if trimmed.count("**") > MAX_GLOB_DOUBLE_STARS:
        raise ValueError(
            f"atif_glob {pattern!r} has more than {MAX_GLOB_DOUBLE_STARS} '**'."
        )
    parts: list[str] = []
    index = 0
    while index < len(trimmed):
        if trimmed.startswith("**/", index):
            # Zero or more whole segments. `[^/]+` cannot cross a `/`, so a key
            # splits into them one way only, and repeated `**/` are one.
            while trimmed.startswith("**/", index + 3):
                index += 3
            parts.append("(?:[^/]+/)*")
            index += 3
        elif trimmed.startswith("/**", index) and index + 3 == len(trimmed):
            parts.append("(?:/.*)?")
            index += 3
        elif trimmed.startswith("**", index):
            parts.append(".*")
            index += 2
        elif trimmed[index] == "*":
            parts.append("[^/]*")
            index += 1
        elif trimmed[index] == "?":
            parts.append("[^/]")
            index += 1
        elif (
            trimmed[index] == "["
            and (
                end := trimmed.find(
                    "]",
                    index + 3
                    if trimmed.startswith(("!", "^"), index + 1)
                    else index + 2,
                )
            )
            != -1
        ):
            inner = trimmed[index + 1 : end]
            if "[" in inner:
                raise ValueError(
                    f"atif_glob {pattern!r}: a character class cannot hold '['."
                )
            if inner.startswith("!"):
                inner = "^" + inner[1:]
            escaped = inner.replace("\\", "\\\\")
            parts.append(f"(?!/)[{escaped}]")
            index = end + 1
        else:
            parts.append(re.escape(trimmed[index]))
            index += 1
    try:
        return re.compile("".join(parts))
    except re.error as err:
        raise ValueError(f"atif_glob {pattern!r} is not valid: {err}.") from err


ATIF_ROOT_RULE = (
    "*.atif.json directly in the prefix or in a trajectories/ directory "
    "directly under it"
)
"""`is_root_trajectory_key` in words, for operators and the chat model."""


def is_root_trajectory_key(key: str) -> bool:
    """Checks the default root rule on a key, without reading the file.

    It covers a flat layout (`t-001.atif.json`) and run bundles
    (`trajectories/<file>.atif.json`), and skips subagent files and
    attachments in other directories.

    Args:
        key: Path relative to the prefix.

    Returns:
        True for `*.atif.json` in the prefix or in `trajectories/` directly
        under it.
    """
    parts = key.split("/")
    leaf = parts[-1]
    if not leaf.endswith(".atif.json") or leaf == ".atif.json":
        return False
    return len(parts) == 1 or (len(parts) == 2 and parts[0] == "trajectories")


class _BudgetedAtifFiles:
    """`AtifFiles` proxy enforcing window-wide file and byte caps.

    Shared across concurrent weighted-scoring workers so any root or external
    subagent read past `max_files` or `max_bytes` aborts remaining reads across
    the window.
    """

    def __init__(
        self, inner: AtifFiles, *, max_bytes: int, max_files: int
    ) -> None:
        """Initializes the budgeted proxy.

        Args:
            inner: Underlying `AtifFiles` backend.
            max_bytes: Maximum cumulative bytes read across the window.
            max_files: Maximum cumulative file reads across the window.
        """
        self._inner = inner
        self._max_bytes = max_bytes
        self._max_files = max_files
        self._lock = threading.Lock()
        self._bytes_read = 0
        self._files_read = 0
        self._exceeded_reason: Literal["bytes", "files"] | None = None

    @property
    def exceeded_reason(self) -> Literal["bytes", "files"] | None:
        """Which cap tripped (`"bytes"` or `"files"`), or None if within caps."""
        with self._lock:
            return self._exceeded_reason

    def list_objects(self) -> Iterator[ObjectInfo]:
        return self._inner.list_objects()

    def resolve_key(self, key: str) -> str:
        with self._lock:
            if self._exceeded_reason is not None:
                raise ResolutionAbortedError(self._exceeded_reason)
        return self._inner.resolve_key(key)

    def find_key(self, location: str) -> str | None:
        return self._inner.find_key(location)

    def stat_object(self, key: str) -> ObjectInfo:
        return self._inner.stat_object(key)

    def read_object(self, key: str, max_bytes: int) -> tuple[bytes, ObjectInfo]:
        with self._lock:
            if self._exceeded_reason is not None:
                raise ResolutionAbortedError(self._exceeded_reason)
            if self._files_read >= self._max_files:
                self._exceeded_reason = "files"
                raise ResolutionAbortedError("files")
            self._files_read += 1
        data, info = self._inner.read_object(key, max_bytes)
        with self._lock:
            if self._exceeded_reason is not None:
                raise ResolutionAbortedError(self._exceeded_reason)
            self._bytes_read += len(data)
            if self._bytes_read > self._max_bytes:
                self._exceeded_reason = "bytes"
                raise ResolutionAbortedError("bytes")
        return data, info

    def build_uri(self, key: str) -> str:
        return self._inner.build_uri(key)


class AtifFileSource:
    """A `TrajectorySource` over ATIF files under a GCS prefix or directory.

    The prefix holds one agent's trajectories, so the source takes no agent
    name.
    """

    def __init__(
        self,
        atif_uri: str,
        *,
        atif_glob: str | None = None,
        client_factory: Callable[[], Any] | None = None,
        limits: AtifLimits | None = None,
        seed: int | None = None,
        max_listed_objects: int | None = None,
        sampling_method: SamplingMethod = SamplingMethod.UNIFORM,
        weighted_candidate_limit: int = DEFAULT_WEIGHTED_CANDIDATE_LIMIT,
        weighted_max_bytes: int = DEFAULT_WEIGHTED_MAX_BYTES,
        weighted_max_files: int = DEFAULT_WEIGHTED_MAX_FILES,
    ) -> None:
        """Initializes the source; nothing is read until the first call.

        Args:
            atif_uri: `gs://<bucket>[/<prefix>]`, or a local directory.
            atif_glob: A glob over paths relative to the prefix that replaces
                the default root rule; None or empty keeps the rule.
            client_factory: Returns a `storage.Client` for a `gs://` URI;
                defaults to one client per thread.
            limits: Size and reference caps; defaults to `AtifLimits()`.
            seed: Seeds the sample of keys, for tests.
            max_listed_objects: Maximum objects one listing reads before
                stopping, for checks that must answer in bounded time; the
                count then reports `truncated=True`. None lists the whole
                prefix, as a sweep does.
            sampling_method: How `list_trajectory_keys` picks candidates
                (`SamplingMethod.UNIFORM` or `SamplingMethod.WEIGHTED`).
            weighted_candidate_limit: Most candidate root files weighted
                sampling reads before falling back to uniform sampling.
            weighted_max_bytes: Most total JSON bytes (roots and external
                subagents) weighted sampling reads before falling back to
                uniform sampling.
            weighted_max_files: Most total JSON files (roots and external
                subagents) weighted sampling reads before falling back to
                uniform sampling.

        Raises:
            ValueError: When `atif_uri` is neither a `gs://` URI with a bucket
                nor a local path, or `atif_glob` is not valid.
        """
        self._files: AtifFiles = create_atif_files(
            atif_uri, client_factory=client_factory
        )
        self._glob = build_glob_pattern(atif_glob) if atif_glob else None
        self._limits = limits or AtifLimits()
        self._random = random.Random(seed)  # noqa: S311 - not for security
        self._sampling_method = sampling_method
        self._weighted_candidate_limit = weighted_candidate_limit
        self._weighted_max_bytes = weighted_max_bytes
        self._weighted_max_files = weighted_max_files
        # The window `count_trajectories` listed, in UTC, its candidate
        # objects, and whether listing was truncated, kept for the
        # `list_trajectory_keys` call of the same window that follows.
        self._counted: (
            tuple[dt.datetime, dt.datetime, list[ObjectInfo], bool] | None
        ) = None
        self._max_listed_objects = max_listed_objects

    @property
    def sampling_method(self) -> SamplingMethod:
        """How `list_trajectory_keys` picks candidates in a window."""
        return self._sampling_method

    def count_trajectories(
        self, start: dt.datetime, end: dt.datetime
    ) -> WindowCount:
        """Counts the root files whose object time is in `[start, end]`.

        Args:
            start: Start of the window, inclusive; a naive time is UTC.
            end: End of the window, inclusive; a naive time is UTC.

        Returns:
            How many root files are in the window, and whether the listing
            stopped at `max_listed_objects`, so the count covers the first
            objects only.

        Raises:
            ObjectReadError: When the prefix cannot be listed.
        """
        start, end = normalize_utc(start), normalize_utc(end)
        candidates, truncated = self._list_window_candidates(start, end)
        self._counted = (start, end, candidates, truncated)
        return WindowCount(count=len(candidates), truncated=truncated)

    def list_trajectory_keys(
        self,
        start: dt.datetime,
        end: dt.datetime,
        limit: int,
        *,
        sampling_seed: str | None = None,
    ) -> list[SampledKey]:
        """Lists a uniform or weighted sample of the root files in `[start, end]`.

        Under `SamplingMethod.WEIGHTED`, loads candidate root files and any
        external subagent files they reference (skipping media attachments) to
        extract risk signals and draws a priority sample. Falls back to uniform
        sampling when listing was truncated, when candidate count exceeds
        `weighted_candidate_limit`, when total files read exceed
        `weighted_max_files`, or when total bytes read exceed
        `weighted_max_bytes`.

        Args:
            start: Start of the window, inclusive; a naive time is UTC.
            end: End of the window, inclusive; a naive time is UTC.
            limit: Maximum number of keys to return.
            sampling_seed: Optional seed for reproducible sampling; None uses
                this source's RNG.

        Returns:
            At most `limit` `SampledKey` entries sorted by `key`, each carrying
            its `SamplingRecord` (inclusion probability, plus weight and risk
            signals under weighted sampling). With `max_listed_objects`
            truncated, the sample is drawn uniformly from the listed objects
            only and carries `sampling=None`.

        Raises:
            ObjectReadError: When the prefix cannot be listed.
        """
        start, end = normalize_utc(start), normalize_utc(end)
        counted, self._counted = self._counted, None
        if limit <= 0:
            return []
        if counted is not None and counted[:2] == (start, end):
            candidates, truncated = counted[2], counted[3]
        else:
            candidates, truncated = self._list_window_candidates(start, end)
        if not candidates:
            return []
        if self._sampling_method is SamplingMethod.WEIGHTED and not truncated:
            weighted = self._select_weighted(
                candidates, limit, sampling_seed=sampling_seed
            )
            if weighted is not None:
                return weighted
        return self._select_uniform(
            [info.key for info in candidates],
            limit,
            truncated=truncated,
            sampling_seed=sampling_seed,
        )

    def _select_uniform(
        self,
        keys: Sequence[str],
        limit: int,
        *,
        truncated: bool,
        sampling_seed: str | None,
    ) -> list[SampledKey]:
        """Draws a uniform random sample of at most `limit` keys.

        Args:
            keys: Sorted candidate root keys in the window.
            limit: Maximum number of keys to return.
            truncated: Whether the window listing stopped early.
            sampling_seed: Optional seed for reproducible selection.

        Returns:
            Selected `SampledKey` entries sorted by `key`.
        """
        if len(keys) <= limit:
            selected = list(keys)
        else:
            rng = (
                self._random
                if sampling_seed is None
                else random.Random(sampling_seed)  # noqa: S311 - not for security
            )
            selected = sorted(rng.sample(keys, limit))
        record = (
            None
            if truncated
            else SamplingRecord(inclusion_probability=len(selected) / len(keys))
        )
        return [SampledKey(key=key, sampling=record) for key in selected]

    def _select_weighted(
        self,
        candidates: Sequence[ObjectInfo],
        limit: int,
        *,
        sampling_seed: str | None,
    ) -> list[SampledKey] | None:
        """Reads candidate root files within bounds and draws a weighted sample.

        Args:
            candidates: Listed root candidate objects in the window.
            limit: Maximum number of keys to return.
            sampling_seed: Optional seed for deterministic priority keys.

        Returns:
            Selected `SampledKey` entries sorted by `key`, or None when
            candidate count or total bytes exceed the weighted bounds and the
            caller should fall back to uniform sampling.
        """
        if len(candidates) > self._weighted_candidate_limit:
            _LOGGER.warning(
                "ATIF window has %d candidate files, above the weighted "
                "sampling limit of %d; sampling uniformly.",
                len(candidates),
                self._weighted_candidate_limit,
            )
            return None
        if len(candidates) > self._weighted_max_files:
            _LOGGER.warning(
                "ATIF window has %d candidate files, above the weighted "
                "sampling file limit of %d; sampling uniformly.",
                len(candidates),
                self._weighted_max_files,
            )
            return None
        listed_bytes = sum(
            info.size
            for info in candidates
            if info.size is not None
            and info.size <= self._limits.document_bytes
        )
        if listed_bytes > self._weighted_max_bytes:
            _LOGGER.warning(
                "ATIF window totals %d bytes across %d candidate files, above "
                "the weighted sampling byte limit of %d; sampling uniformly.",
                listed_bytes,
                len(candidates),
                self._weighted_max_bytes,
            )
            return None
        measured = self._load_window_measures(candidates)
        if measured is None:
            return None
        effective_seed = (
            sampling_seed
            if sampling_seed is not None
            else str(self._random.getrandbits(64))
        )
        picked = sampling.select_weighted_candidates(
            measured, limit, seed=effective_seed
        )
        picked.sort(key=lambda item: item[0])
        return [SampledKey(key=key, sampling=record) for key, record in picked]

    def _load_window_measures(
        self, candidates: Sequence[ObjectInfo]
    ) -> list[tuple[str, TrajectoryMeasures]] | None:
        """Loads candidate roots and external subagents to extract risk measures.

        Enforces `weighted_max_bytes` and `weighted_max_files` across all root
        and external subagent reads while skipping media attachments. A
        candidate that cannot be read or parsed scores with empty
        `TrajectoryMeasures` so it remains in the window.

        Args:
            candidates: Candidate root objects in the window.

        Returns:
            `(key, TrajectoryMeasures)` pairs in candidate order, or None if
            cumulative reads exceed `weighted_max_bytes` or `weighted_max_files`.
        """
        budgeted = _BudgetedAtifFiles(
            self._files,
            max_bytes=self._weighted_max_bytes,
            max_files=self._weighted_max_files,
        )

        def load_one(info: ObjectInfo) -> tuple[str, TrajectoryMeasures]:
            """Loads one candidate root and its external subagents for scoring.

            Args:
                info: Listed metadata of the candidate root file.

            Returns:
                `(key, TrajectoryMeasures)` for the candidate.
            """
            if budgeted.exceeded_reason is not None:
                return info.key, TrajectoryMeasures()
            if (
                info.size is not None
                and info.size > self._limits.document_bytes
            ):
                return info.key, TrajectoryMeasures()
            try:
                resolved_key = budgeted.resolve_key(info.key)
                raw, _ = budgeted.read_object(
                    resolved_key, self._limits.document_bytes
                )
            except ResolutionAbortedError:
                return info.key, TrajectoryMeasures()
            except (
                ObjectTooLargeError,
                PathOutsidePrefixError,
                ObjectReadError,
            ):
                return info.key, TrajectoryMeasures()
            except Exception as err:
                _LOGGER.warning(
                    "Could not read a root document for weighted sampling: %s",
                    type(err).__name__,
                )
                return info.key, TrajectoryMeasures()
            raw_bytes = len(raw)
            try:
                parsed = parse_document(raw)
                if not isinstance(parsed.value, dict):
                    return info.key, TrajectoryMeasures()
            except DocumentRejectedError:
                return info.key, TrajectoryMeasures()
            except Exception as err:
                _LOGGER.warning(
                    "Could not parse a root document for weighted sampling: %s",
                    type(err).__name__,
                )
                return info.key, TrajectoryMeasures()
            finally:
                del raw
            document: dict[str, Any] = parsed.value
            if any(
                holder.kind is HolderKind.SUBAGENT_REF
                for holder in list_holders(document)
            ):
                resolver = DocumentResolver(
                    budgeted,
                    self._limits,
                    document,
                    bytes_read=raw_bytes,
                    include_media=False,
                )
                try:
                    resolver.resolve(info.key, resolved_key)
                except ResolutionAbortedError:
                    return info.key, TrajectoryMeasures()
            return info.key, extract_atif_measures(document)

        if len(candidates) == 1:
            results = [load_one(candidates[0])]
        else:
            workers = min(_WEIGHTED_READ_WORKERS, len(candidates))
            with concurrent.futures.ThreadPoolExecutor(
                max_workers=workers
            ) as pool:
                results = list(pool.map(load_one, candidates))
        exceeded = budgeted.exceeded_reason
        if exceeded == "bytes":
            _LOGGER.warning(
                "ATIF candidate reads exceeded the weighted sampling byte "
                "limit of %d bytes; sampling uniformly.",
                self._weighted_max_bytes,
            )
            return None
        if exceeded == "files":
            _LOGGER.warning(
                "ATIF candidate reads exceeded the weighted sampling file "
                "limit of %d files; sampling uniformly.",
                self._weighted_max_files,
            )
            return None
        return results

    def load_trajectories(
        self, keys: Sequence[str]
    ) -> Iterator[LoadedDocument | FailedDocument]:
        """Loads root files, embedding subagents and resolving references.

        A root file and what it references are read when the consumer asks
        for the next item, not before.

        Args:
            keys: Keys from `list_trajectory_keys`.

        Yields:
            One `LoadedDocument` or `FailedDocument` per key, in order.
        """
        for key in keys:
            yield self._load_root(key)

    def read_attachment(self, attachment: ExternalAttachment) -> bytes:
        """Reads the bytes of an external attachment under the prefix.

        Args:
            attachment: An `ExternalAttachment` from `LoadedDocument.locations`
                of this source.

        Returns:
            The attachment's bytes, read without decompression; at most the
            attachment cap.

        Raises:
            AttachmentUnreadableError: With the marker reason when the bytes
                cannot be read, for any cause.
        """
        cap = self._limits.attachment_bytes
        try:
            data, _ = self._files.read_object(attachment.key, cap)
        except ObjectTooLargeError as err:
            raise AttachmentUnreadableError(
                Reason.TOO_LARGE, str(err.size)
            ) from err
        except ObjectReadError as err:
            raise AttachmentUnreadableError(
                Reason.READ_ERROR, err.status
            ) from err
        except PathOutsidePrefixError as err:
            raise AttachmentUnreadableError(Reason.PATH_TRAVERSAL) from err
        except Exception as err:
            raise AttachmentUnreadableError(Reason.READ_ERROR) from err
        return data

    def can_copy_from_gcs(self) -> bool:
        """Checks whether this source's attachments live in Cloud Storage.

        Returns:
            True when the backing `AtifFiles` supports streaming SHA-256 hashes
            for GCS-to-GCS copies.
        """
        return callable(getattr(self._files, "hash_object", None))

    def hash_attachment(
        self, attachment: ExternalAttachment
    ) -> tuple[str, int, int | None]:
        """Hashes an external GCS attachment by streaming chunks without buffering it.

        Args:
            attachment: An `ExternalAttachment` from `LoadedDocument.locations`
                of this source.

        Returns:
            Tuple of `(sha256_hex, size_bytes, generation)` for server-side
            GCS-to-GCS copy.

        Raises:
            AttachmentUnreadableError: With the marker reason when the object
                cannot be read or exceeds the attachment cap.
        """
        hash_object = getattr(self._files, "hash_object", None)
        if not callable(hash_object):
            raise AttachmentUnreadableError(Reason.READ_ERROR)
        cap = self._limits.attachment_bytes
        try:
            return hash_object(attachment.key, cap)
        except ObjectTooLargeError as err:
            raise AttachmentUnreadableError(
                Reason.TOO_LARGE, str(err.size)
            ) from err
        except ObjectReadError as err:
            raise AttachmentUnreadableError(
                Reason.READ_ERROR, err.status
            ) from err
        except PathOutsidePrefixError as err:
            raise AttachmentUnreadableError(Reason.PATH_TRAVERSAL) from err
        except Exception as err:
            raise AttachmentUnreadableError(Reason.READ_ERROR) from err

    def _list_window_candidates(
        self, start: dt.datetime, end: dt.datetime
    ) -> tuple[list[ObjectInfo], bool]:
        """Lists the root files whose object time is in `[start, end]`.

        Args:
            start: Start of the window, inclusive, in UTC.
            end: End of the window, inclusive, in UTC.

        Returns:
            The root `ObjectInfo` entries sorted by `key`, and whether the
            listing stopped at `max_listed_objects`.
        """
        objects = self._files.list_objects()
        candidates: list[ObjectInfo] = []
        truncated = False
        for listed, info in enumerate(objects):
            if (
                self._max_listed_objects is not None
                and listed == self._max_listed_objects
            ):
                truncated = True
                break
            if (
                info.updated is not None
                and start <= info.updated <= end
                and self._is_root(info.key)
            ):
                candidates.append(info)
        candidates.sort(key=lambda item: item.key)
        return candidates, truncated

    def _is_root(self, key: str) -> bool:
        """Checks whether a key names a root file, by the glob or the rule.

        Args:
            key: Path relative to the prefix.

        Returns:
            True for a root file.
        """
        if self._glob is not None:
            return self._glob.fullmatch(key) is not None
        return is_root_trajectory_key(key)

    def _load_root(self, key: str) -> LoadedDocument | FailedDocument:
        """Loads one root file, turning any failure into a `FailedDocument`.

        Args:
            key: Path of the root file relative to the prefix.

        Returns:
            The document with its references resolved, or the reason loading
            failed.
        """
        try:
            return self._read_root(key)
        except Exception as err:
            _LOGGER.warning(
                "Could not load a root document: %s", type(err).__name__
            )
            return FailedDocument(
                key=key,
                reason=LOAD_ERROR,
                source_uri=self._files.build_uri(key),
            )

    def _read_root(self, key: str) -> LoadedDocument | FailedDocument:
        """Reads, parses and resolves one root file.

        Args:
            key: Path of the root file relative to the prefix.

        Returns:
            The document with its references resolved, or the reason loading
            failed.
        """
        source_uri = self._files.build_uri(key)
        try:
            resolved_key = self._files.resolve_key(key)
            raw, info = self._files.read_object(
                resolved_key, self._limits.document_bytes
            )
        except ObjectTooLargeError:
            return FailedDocument(
                key=key, reason=TOO_LARGE, source_uri=source_uri
            )
        except PathOutsidePrefixError:
            return FailedDocument(
                key=key, reason=PATH_TRAVERSAL, source_uri=source_uri
            )
        except ObjectReadError as err:
            return FailedDocument(
                key=key,
                reason=f"{READ_ERROR} {err.status}"
                if err.status
                else READ_ERROR,
                source_uri=source_uri,
            )
        bytes_read = len(raw)
        try:
            parsed = parse_document(raw)
            if not isinstance(parsed.value, dict):
                raise DocumentRejectedError(NOT_ATIF)
        except DocumentRejectedError as err:
            return FailedDocument(
                key=key,
                reason=err.reason,
                source_uri=source_uri,
                source_updated_at=info.updated,
            )
        finally:
            del raw
        document: dict[str, Any] = parsed.value
        resolver = DocumentResolver(
            self._files, self._limits, document, bytes_read=bytes_read
        )
        resolver.resolve(key, resolved_key)
        return LoadedDocument(
            key=key,
            document=document,
            source_uri=source_uri,
            source_updated_at=info.updated,
            locations=resolver.locations,
            markers=(*parsed.markers, *resolver.markers),
            size_bytes=resolver.bytes_read,
        )


def extract_atif_measures(document: Mapping[str, Any]) -> TrajectoryMeasures:
    """Extracts weighted-sampling risk measures from a parsed ATIF document.

    Operates across the root trajectory and all embedded subagent trajectories
    (including external subagents embedded before scoring) while ignoring
    malformed or absent optional fields.

    Properties mirror `sampling.MEASURE_COLUMNS`:

    - `has_error`: a trajectory or step error in `extra.error` or
      `extra.aqua.error` (root or subagent).
    - `has_abnormal_finish`: any step or step metrics recording a
      `finish_reason` or `finish_reasons` value outside
      `sampling.NORMAL_FINISH_REASONS`.
    - `has_tool_reported_error`: any observation result reporting a failure per
      `aqua_atif.extract_result_error`.
    - `busy_turn_calls`: the most calls to one tool other than
      `transfer_to_agent` in one user turn (steps from one `source == "user"`
      step up to the next), across the root and subagents.
    - `total_tokens`: sum over the root and every subagent trajectory of that
      trajectory's `final_metrics` (`total_prompt_tokens +
      total_completion_tokens`) when recorded, or the sum of its direct step
      `metrics` (`prompt_tokens + completion_tokens`) otherwise.
    - `slowest_turn_ms`: longest wall-clock span in milliseconds across turns
      having at least two valid ISO 8601 step timestamps.

    Args:
        document: Parsed JSON object of an ATIF root document.

    Returns:
        The extracted `TrajectoryMeasures`.
    """
    holders = list_holders(document)
    has_error = False
    has_abnormal_finish = False
    has_tool_reported_error = False
    total_tokens: int | None = None
    busy_turn_calls: int | None = None
    slowest_turn_ms: int | None = None

    for holder in holders:
        if holder.kind in (HolderKind.TRAJECTORY, HolderKind.STEP):
            if not has_error and (
                extract_step_or_trajectory_error(holder.value) is not None
            ):
                has_error = True
        if holder.kind is HolderKind.RESULT:
            if not has_tool_reported_error and (
                extract_result_error(holder.value) is not None
            ):
                has_tool_reported_error = True
        if holder.kind in (HolderKind.STEP, HolderKind.METRICS):
            if not has_abnormal_finish and _has_abnormal_finish_reason(
                holder.value
            ):
                has_abnormal_finish = True
        if holder.kind is HolderKind.TRAJECTORY:
            trajectory_tokens = _compute_trajectory_tokens(holder.value)
            if trajectory_tokens is not None:
                total_tokens = (total_tokens or 0) + trajectory_tokens
            for turn in _split_turns(holder.value.get("steps")):
                turn_busy = _count_busiest_tool_in_turn(turn)
                if turn_busy is not None and (
                    busy_turn_calls is None or turn_busy > busy_turn_calls
                ):
                    busy_turn_calls = turn_busy
                turn_ms = _compute_turn_duration_ms(turn)
                if turn_ms is not None and (
                    slowest_turn_ms is None or turn_ms > slowest_turn_ms
                ):
                    slowest_turn_ms = turn_ms

    return TrajectoryMeasures(
        has_error=has_error,
        has_abnormal_finish=has_abnormal_finish,
        has_tool_reported_error=has_tool_reported_error,
        busy_turn_calls=busy_turn_calls,
        total_tokens=total_tokens,
        slowest_turn_ms=slowest_turn_ms,
    )


def _compute_trajectory_tokens(trajectory: Mapping[str, Any]) -> int | None:
    """Computes total tokens for one trajectory, preferring `final_metrics`.

    Uses `final_metrics` when recorded and falls back to summing direct step
    `metrics`. Child `subagent_trajectories` are not traversed because
    `extract_atif_measures` visits each trajectory independently.

    Args:
        trajectory: Parsed ATIF trajectory mapping (root or subagent).

    Returns:
        Total prompt plus completion tokens for `trajectory`, or None when
        neither `final_metrics` nor any direct step records token counts.
    """
    final_tokens = _extract_final_metrics_tokens(trajectory)
    if final_tokens is not None:
        return final_tokens
    return _sum_step_tokens(trajectory.get("steps"))


def _extract_final_metrics_tokens(trajectory: Mapping[str, Any]) -> int | None:
    """Extracts total tokens from one trajectory's `final_metrics`.

    Args:
        trajectory: Parsed ATIF trajectory mapping (root or subagent).

    Returns:
        Sum of `total_prompt_tokens` and `total_completion_tokens`, or None
        when neither is recorded as a non-negative integer.
    """
    final_metrics = trajectory.get("final_metrics")
    if not isinstance(final_metrics, Mapping):
        return None
    prompt = _parse_non_negative_int(final_metrics.get("total_prompt_tokens"))
    completion = _parse_non_negative_int(
        final_metrics.get("total_completion_tokens")
    )
    if prompt is None and completion is None:
        return None
    return (prompt or 0) + (completion or 0)


def _sum_step_tokens(steps: Any) -> int | None:
    """Sums `prompt_tokens` and `completion_tokens` across direct step metrics.

    Args:
        steps: Raw `steps` field of a single trajectory.

    Returns:
        Sum of prompt and completion tokens across steps recording either
        field, or None when none do.
    """
    if not isinstance(steps, list):
        return None
    total: int | None = None
    for step in steps:
        if not isinstance(step, Mapping):
            continue
        metrics = step.get("metrics")
        if not isinstance(metrics, Mapping):
            continue
        prompt = _parse_non_negative_int(metrics.get("prompt_tokens"))
        completion = _parse_non_negative_int(metrics.get("completion_tokens"))
        if prompt is not None or completion is not None:
            total = (total or 0) + (prompt or 0) + (completion or 0)
    return total


def _parse_non_negative_int(value: Any) -> int | None:
    """Returns `value` when it is a non-boolean non-negative int, else None.

    Args:
        value: Candidate token count from untrusted JSON.

    Returns:
        The integer value, or None.
    """
    if isinstance(value, int) and not isinstance(value, bool) and value >= 0:
        return value
    return None


def _has_abnormal_finish_reason(mapping: Mapping[str, Any]) -> bool:
    """Checks whether `mapping` or its `extra` carries an abnormal finish reason.

    Args:
        mapping: A step or step-metrics mapping.

    Returns:
        True when any non-empty `finish_reason` or `finish_reasons` entry falls
        outside `sampling.NORMAL_FINISH_REASONS`.
    """
    containers: list[Mapping[str, Any]] = [mapping]
    extra = mapping.get("extra")
    if isinstance(extra, Mapping):
        containers.append(extra)
    for container in containers:
        for reason in _list_finish_reasons(container):
            normalized = reason.strip().lower()
            if normalized and normalized not in _NORMAL_FINISH_REASON_SET:
                return True
    return False


def _list_finish_reasons(mapping: Mapping[str, Any]) -> list[str]:
    """Lists string finish reasons stored under `finish_reason` or `finish_reasons`.

    Args:
        mapping: Mapping to inspect.

    Returns:
        String finish reasons found, in order.
    """
    reasons: list[str] = []
    for key in ("finish_reason", "finish_reasons"):
        raw = mapping.get(key)
        if isinstance(raw, str):
            reasons.append(raw)
        elif isinstance(raw, list):
            reasons.extend(item for item in raw if isinstance(item, str))
    return reasons


def _split_turns(steps: Any) -> list[list[Mapping[str, Any]]]:
    """Groups ATIF steps into user turns starting at each `source == 'user'` step.

    Args:
        steps: Raw `steps` field of a trajectory.

    Returns:
        List of turns, each a non-empty list of step mappings.
    """
    if not isinstance(steps, list):
        return []
    turns: list[list[Mapping[str, Any]]] = []
    current: list[Mapping[str, Any]] = []
    for step in steps:
        if not isinstance(step, Mapping):
            continue
        if step.get("source") == "user" and current:
            turns.append(current)
            current = [step]
        else:
            current.append(step)
    if current:
        turns.append(current)
    return turns


def _count_busiest_tool_in_turn(
    turn: Sequence[Mapping[str, Any]],
) -> int | None:
    """Counts the most calls to any single tool (excluding transfers) in one turn.

    Args:
        turn: Steps belonging to one turn.

    Returns:
        Highest per-tool call count in the turn, or None when no tool calls
        were recorded.
    """
    counts: collections.Counter[str] = collections.Counter()
    for step in turn:
        tool_calls = step.get("tool_calls")
        if not isinstance(tool_calls, list):
            continue
        for call in tool_calls:
            if not isinstance(call, Mapping):
                continue
            name = call.get("function_name")
            if isinstance(name, str) and name and name != _TRANSFER_TOOL:
                counts[name] += 1
    return max(counts.values()) if counts else None


def _compute_turn_duration_ms(
    turn: Sequence[Mapping[str, Any]],
) -> int | None:
    """Computes the wall-clock duration in milliseconds of one turn.

    Requires at least two valid ISO 8601 timestamps in the turn so partially
    timestamped turns do not report spurious zero durations.

    Args:
        turn: Steps belonging to one turn.

    Returns:
        Non-negative duration in milliseconds, or None when fewer than two
        steps carry valid timestamps.
    """
    timestamps = [
        parsed
        for step in turn
        if (parsed := _parse_iso_timestamp(step.get("timestamp"))) is not None
    ]
    if len(timestamps) < 2:
        return None
    span = max(timestamps) - min(timestamps)
    return max(0, round(span.total_seconds() * 1000))


def _parse_iso_timestamp(value: Any) -> dt.datetime | None:
    """Parses an ISO 8601 timestamp string into a UTC `datetime`.

    Args:
        value: Raw `timestamp` field from a step.

    Returns:
        UTC `datetime`, or None when `value` is absent or invalid.
    """
    if not isinstance(value, str) or not value:
        return None
    try:
        parsed = dt.datetime.fromisoformat(value.replace("Z", "+00:00"))
    except ValueError:
        return None
    return normalize_utc(parsed)
