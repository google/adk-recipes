"""Unit tests for deterministic DLQ gate logic."""

import importlib.util
from pathlib import Path

import pytest


def _load_agent_module():
    agent_path = Path(__file__).resolve().parent.parent / "agent.py"
    spec = importlib.util.spec_from_file_location(
        "webhook_dlq_agent", agent_path
    )
    assert spec is not None and spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


@pytest.mark.parametrize(
    ("status_code", "retry_count", "schema_valid", "is_duplicate", "expected"),
    [
        (200, 0, True, True, "DROP_DUPLICATE"),
        (500, 1, False, False, "QUARANTINE_SCHEMA_MISMATCH"),
        (401, 0, True, False, "ROTATE_AUTH_OR_ESCALATE"),
        (403, 2, True, False, "ROTATE_AUTH_OR_ESCALATE"),
        (429, 2, True, False, "RETRY_BACKOFF"),
        (503, 4, True, False, "RETRY_BACKOFF"),
        (503, 5, True, False, "ROTATE_AUTH_OR_ESCALATE"),
    ],
)
def test_classify_dlq_gate(
    status_code, retry_count, schema_valid, is_duplicate, expected
):
    module = _load_agent_module()
    result = module.classify_dlq_gate(
        status_code=status_code,
        retry_count=retry_count,
        schema_valid=schema_valid,
        is_duplicate=is_duplicate,
    )
    assert result == expected
