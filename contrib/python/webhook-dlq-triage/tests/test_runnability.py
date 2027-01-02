"""Offline smoke test confirming root_agent imports cleanly."""

import importlib.util
from pathlib import Path


def test_root_agent_imports():
    agent_path = Path(__file__).resolve().parent.parent / "agent.py"
    spec = importlib.util.spec_from_file_location(
        "webhook_dlq_agent", agent_path
    )
    assert spec is not None and spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    assert module.root_agent.name == "webhook_dlq_triage_agent"
