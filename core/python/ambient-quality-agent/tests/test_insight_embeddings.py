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

"""Tests for `embeddings` (offline, no model)."""

from __future__ import annotations

from collections.abc import Sequence

import pytest
from ambient_quality_agent.tools.insights import embeddings


def test_the_nearest_candidates_come_first_by_cosine_similarity() -> None:
    index = embeddings.EmbeddingIndex(
        {0: [1.0, 0.0], 1: [10.0, 1.0], 2: [0.0, 3.0], 3: [1.0, 1.0]}
    )

    nearest = index.list_nearest(0, [0, 1, 2, 3], limit=2)

    assert [key for key, _ in nearest] == [1, 3]
    assert nearest[0][1] == pytest.approx(10 / (101**0.5))


def test_ids_without_a_vector_are_skipped() -> None:
    index = embeddings.EmbeddingIndex({0: [1.0, 0.0], 1: [1.0, 0.0]})

    assert index.list_nearest(0, [1, 7], limit=5) == [(1, pytest.approx(1.0))]
    assert index.list_nearest(7, [0, 1], limit=5) == []


def test_build_index_embeds_in_batches_and_keeps_ids_aligned(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    monkeypatch.setattr(embeddings, "EMBED_BATCH", 2)
    batches: list[list[str]] = []

    def embed(batch: Sequence[str]) -> list[list[float]]:
        batches.append(list(batch))
        return [[float(len(text)), 1.0] for text in batch]

    index = embeddings.build_index({10: "a", 11: "bbbb", 12: "cc"}, embed)

    assert sorted(len(b) for b in batches) == [1, 2]
    assert all(key in index for key in (10, 11, 12))
    assert index.list_nearest(11, [10, 12], limit=1)[0][0] == 12


def test_a_batch_closes_at_the_character_budget(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    monkeypatch.setattr(embeddings, "EMBED_BATCH_CHARS", 10)
    batches: list[list[str]] = []

    def embed(batch: Sequence[str]) -> list[list[float]]:
        batches.append(list(batch))
        return [[1.0] for _ in batch]

    embeddings.build_index({0: "aaaaaa", 1: "bbbb", 2: "cc"}, embed)

    assert sorted(batches) == [["aaaaaa", "bbbb"], ["cc"]]


def test_a_short_embedding_response_raises() -> None:
    with pytest.raises(embeddings.EmbeddingError, match="1 vector"):
        embeddings.build_index({0: "a", 1: "b"}, lambda batch: [[1.0]])


def test_a_failed_embedding_request_raises_an_embedding_error() -> None:
    def fail(batch: Sequence[str]) -> list[list[float]]:
        raise RuntimeError("quota exceeded")

    with pytest.raises(embeddings.EmbeddingError) as raised:
        embeddings.build_index({0: "a"}, fail)

    assert isinstance(raised.value.__cause__, RuntimeError)


def test_equal_scores_keep_candidate_order_past_the_limit() -> None:
    """`argpartition` reorders its picks, so ties break on candidate order."""
    index = embeddings.EmbeddingIndex({key: [1.0, 0.0] for key in range(10)})

    assert [key for key, _ in index.list_nearest(0, range(1, 10), 4)] == [
        1,
        2,
        3,
        4,
    ]


def test_an_empty_vector_raises_an_embedding_error() -> None:
    """A malformed response must raise `EmbeddingError`, which the sweep falls
    back to batch on, rather than fail later inside numpy."""
    with pytest.raises(embeddings.EmbeddingError, match="empty vector"):
        embeddings.build_index({0: "a", 1: "b"}, lambda batch: [[1.0], []])


def test_vectors_of_different_lengths_raise_an_embedding_error() -> None:
    with pytest.raises(embeddings.EmbeddingError, match="different lengths"):
        embeddings.build_index(
            {0: "a", 1: "b"}, lambda batch: [[1.0, 0.0], [1.0]]
        )


def test_embed_text_returns_a_unit_vector_of_the_index_length() -> None:
    vector = embeddings.embed_text(
        "a label", lambda batch: [[3.0, 4.0]], dimension=2
    )

    assert vector.tolist() == pytest.approx([0.6, 0.8])


def test_embed_text_raises_on_a_failed_request_or_a_wrong_length() -> None:
    def fail(batch: Sequence[str]) -> list[list[float]]:
        raise RuntimeError("quota exceeded")

    with pytest.raises(embeddings.EmbeddingError, match="request failed"):
        embeddings.embed_text("a label", fail)
    with pytest.raises(embeddings.EmbeddingError, match="length 3, not 2"):
        embeddings.embed_text(
            "a label", lambda batch: [[1.0, 0.0, 0.0]], dimension=2
        )


def test_score_vectors_scores_an_outside_vector_against_indexed_ones() -> None:
    index = embeddings.EmbeddingIndex({0: [1.0, 0.0], 1: [0.0, 2.0]})
    query = embeddings.embed_text("q", lambda batch: [[1.0, 1.0]])
    vectors = [index.get_vector(0), index.get_vector(1)]

    scores = embeddings.score_vectors(
        query, [v for v in vectors if v is not None]
    )

    assert index.dimension == 2
    assert index.get_vector(7) is None
    assert scores.tolist() == pytest.approx([0.5**0.5, 0.5**0.5])
    assert embeddings.score_vectors(query, []).size == 0
