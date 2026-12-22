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

"""Text embeddings for the correlation loop's similarity search.

Embeddings find candidates; they do not decide. Two findings that differ only
by the tool they name ("did not call create_ticket" and "did not call
cancel_ticket") embed close together, so a nearest-neighbor list is a shortlist
for the model to judge, never a grouping on its own.

A sweep embeds every finding once, before the first turn, in batches of
`EMBED_BATCH`. Searches then run in memory: vectors are normalized when they
are stored, so cosine similarity is a dot product, and one search scores the
whole index in a single matrix product. A text that arrives during the sweep,
such as a new issue label, is embedded on its own with `embed_text` and
scored with `score_vectors`.
"""

from __future__ import annotations

from collections.abc import Callable, Iterable, Sequence
from concurrent import futures

import numpy as np
from google.genai import types

DEFAULT_EMBEDDING_MODEL = "text-embedding-005"
"""Embedding model. Chosen for its measured top-5 recall on finding labels."""

EMBED_BATCH = 200
"""Most texts per embedding request, the API's per-request count limit."""

EMBED_BATCH_CHARS = 40_000
"""Most characters per embedding request. The API also caps a request at
20,000 input tokens; at about 3 characters per token for this text, 40,000
characters stays under it."""

EMBED_CONCURRENCY = 4
"""Embedding requests in flight at once."""

MAX_EMBED_CHARS = 2_000
"""Characters of a text sent for embedding; findings are far shorter."""

EmbedCall = Callable[[Sequence[str]], list[list[float]]]
"""Embeds a batch of texts, one vector per text in order."""


class EmbeddingIndex:
    """Unit vectors by id, searched by cosine similarity."""

    def __init__(self, vectors: dict[int, list[float]]) -> None:
        """Store the vectors, normalized, as the rows of one matrix.

        Args:
            vectors: One vector per id, all of one length. A zero vector is
                kept and scores 0 against everything.
        """
        self._row = {key: row for row, key in enumerate(vectors)}
        self._keys = np.fromiter(vectors, dtype=np.int64, count=len(vectors))
        matrix = np.asarray(list(vectors.values()), dtype=np.float32)
        if matrix.ndim != 2:
            matrix = matrix.reshape(len(vectors), -1)
        lengths = np.linalg.norm(matrix, axis=1, keepdims=True)
        self._matrix = matrix / np.where(lengths == 0, 1.0, lengths)

    def __contains__(self, key: int) -> bool:
        return key in self._row

    @property
    def dimension(self) -> int:
        """Length of every vector in the index."""
        return int(self._matrix.shape[1])

    def get_vector(self, key: int) -> np.ndarray | None:
        """Get one indexed id's unit vector.

        Args:
            key: The id.

        Returns:
            The normalized vector, or ``None`` when the id has none.
        """
        row = self._row.get(key)
        return None if row is None else self._matrix[row]

    def list_nearest(
        self, key: int, candidates: Iterable[int], limit: int
    ) -> list[tuple[int, float]]:
        """List the candidates nearest to one indexed id.

        Scores every stored vector in one matrix product and then keeps the
        candidates, which is faster than gathering the candidates' rows when
        they are most of the index, as a sweep's findings are.

        Args:
            key: The id to search from.
            candidates: The ids to rank; ``key`` itself and ids without a
                vector are skipped.
            limit: Most results returned.

        Returns:
            ``(id, similarity)`` pairs, most similar first.
        """
        query = self._row.get(key)
        if query is None or limit <= 0:
            return []
        rows = np.fromiter(
            (
                self._row[other]
                for other in candidates
                if other != key and other in self._row
            ),
            dtype=np.int64,
        )
        if rows.size == 0:
            return []
        scores = (self._matrix @ self._matrix[query])[rows]
        if rows.size > limit:
            top = np.argpartition(-scores, limit - 1)[:limit]
        else:
            top = np.arange(rows.size)
        # Highest score first, equal scores in candidate order; `argpartition`
        # does not keep that order, so ties break on the candidate position.
        top = top[np.lexsort((top, -scores[top]))]
        return [(int(self._keys[rows[i]]), float(scores[i])) for i in top]

    def score_against(self, key: int, candidates: Sequence[int]) -> np.ndarray:
        """Score each candidate against one indexed id, in candidate order.

        Args:
            key: The id to score from.
            candidates: The ids to score; one without a vector scores 0.

        Returns:
            One similarity per candidate, in the order given.
        """
        query = self._row.get(key)
        scores = np.zeros(len(candidates), dtype=np.float32)
        if query is None:
            return scores
        known = [
            (i, self._row[other])
            for i, other in enumerate(candidates)
            if other in self._row
        ]
        if known:
            positions, rows = zip(*known, strict=True)
            scores[list(positions)] = (
                self._matrix[list(rows)] @ self._matrix[query]
            )
        return scores


class EmbeddingError(RuntimeError):
    """An embedding request failed or returned the wrong number of vectors.

    Its own type, so a caller can fall back on an embedding failure without
    also catching unrelated errors.
    """


def build_index(texts: dict[int, str], embed_call: EmbedCall) -> EmbeddingIndex:
    """Embed texts in batches and index them by id.

    Args:
        texts: The text to embed, by id.
        embed_call: One embedding request.

    Returns:
        The index over every id.

    Raises:
        EmbeddingError: If a request fails, returns a different number of
            vectors than texts it was sent, or returns empty vectors or
            vectors of different lengths; the cause is chained.
    """
    batches: list[list[int]] = []
    batch_chars = 0
    for key, text in texts.items():
        size = min(len(text), MAX_EMBED_CHARS)
        if not batches or (
            len(batches[-1]) >= EMBED_BATCH
            or batch_chars + size > EMBED_BATCH_CHARS
        ):
            batches.append([])
            batch_chars = 0
        batches[-1].append(key)
        batch_chars += size

    def embed_batch(batch: list[int]) -> list[list[float]]:
        try:
            vectors = embed_call(
                [texts[key][:MAX_EMBED_CHARS] for key in batch]
            )
        except Exception as exc:
            raise EmbeddingError(f"embedding request failed: {exc}") from exc
        if len(vectors) != len(batch):
            raise EmbeddingError(
                f"embedding returned {len(vectors)} vector(s) for "
                f"{len(batch)} text(s)"
            )
        if any(not vector for vector in vectors):
            raise EmbeddingError("embedding returned an empty vector")
        return vectors

    vectors: dict[int, list[float]] = {}
    with futures.ThreadPoolExecutor(max_workers=EMBED_CONCURRENCY) as pool:
        for batch, result in zip(
            batches, pool.map(embed_batch, batches), strict=True
        ):
            vectors.update(zip(batch, result, strict=True))
    # Vectors of different lengths cannot form one matrix; raising here lets
    # the sweep fall back to batch instead of failing inside numpy.
    if len({len(vector) for vector in vectors.values()}) > 1:
        raise EmbeddingError("embedding returned vectors of different lengths")
    return EmbeddingIndex(vectors)


def embed_text(
    text: str, embed_call: EmbedCall, *, dimension: int | None = None
) -> np.ndarray:
    """Embed one text into a unit vector, with `build_index`'s checks.

    Args:
        text: The text to embed.
        embed_call: One embedding request.
        dimension: The length the vector must have to be scored against an
            existing index; ``None`` accepts any length.

    Returns:
        The normalized vector.

    Raises:
        EmbeddingError: If the request fails, returns no usable vector, or
            returns a vector of another length than ``dimension``.
    """
    vector = build_index({0: text}, embed_call).get_vector(0)
    if vector is None:
        raise EmbeddingError("embedding returned no vector")
    if dimension is not None and vector.size != dimension:
        raise EmbeddingError(
            f"embedding returned a vector of length {vector.size}, "
            f"not {dimension}"
        )
    return vector


def score_vectors(
    query: np.ndarray, vectors: Sequence[np.ndarray]
) -> np.ndarray:
    """Score unit vectors against one unit vector by cosine similarity.

    Args:
        query: The unit vector to score from.
        vectors: Unit vectors of the same length as ``query``.

    Returns:
        One similarity per vector, in the order given.
    """
    if not vectors:
        return np.zeros(0, dtype=np.float32)
    return np.stack(vectors) @ query


def create_embed_call(model: str = DEFAULT_EMBEDDING_MODEL) -> EmbedCall:
    """Create the embedding request on Vertex AI.

    Args:
        model: The embedding model.

    Returns:
        An `EmbedCall` bound to one client.
    """
    from ambient_quality_agent import clients
    from ambient_quality_agent.config import config
    from ambient_quality_agent.tools import genai_json

    client = clients.create_genai_client(
        project=config.project_id,
        location=config.insights_correlation_model.location,
        retry_options=types.HttpRetryOptions(
            attempts=genai_json.CHUNK_ATTEMPTS,
            http_status_codes=genai_json.RETRY_STATUS_CODES,
        ),
        timeout_ms=genai_json.CALL_TIMEOUT_MS,
    )

    def embed(batch: Sequence[str]) -> list[list[float]]:
        """Embed one batch of texts.

        Args:
            batch: The texts.

        Returns:
            One vector per text, in order.
        """
        response = client.models.embed_content(
            model=model,
            contents=list(batch),
            config=types.EmbedContentConfig(task_type="SEMANTIC_SIMILARITY"),
        )
        return [list(e.values or []) for e in response.embeddings or []]

    return embed
