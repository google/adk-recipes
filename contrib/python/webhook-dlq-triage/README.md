# Webhook DLQ Triage

Investigates failed webhook events in a dead-letter queue and proposes a safe,
non-mutating next action without modifying live queues or replaying payloads.

## Overview

Webhook integrations routinely fail with transient rate limits (429),
upstream outages (502/503), expired credentials (401/403), duplicate
deliveries, or malformed schemas. This recipe pairs a deterministic
pre-check (classify_dlq_gate) with a read-only ADK LlmAgent
(webhook_dlq_triage_agent) that returns a structured TriageProposal
(RETRY_BACKOFF, ROTATE_AUTH_OR_ESCALATE, QUARANTINE_SCHEMA_MISMATCH, or
DROP_DUPLICATE).

## Setup

1. Ensure Python 3.11+ and uv are installed.
2. Copy .env.example to .env and set GOOGLE_API_KEY.
3. Install dependencies with uv sync inside this recipe directory.

## Quickstart

Run the offline tests or launch the ADK web interface:

```bash
cd contrib/python/webhook-dlq-triage
uv run pytest tests
uv run adk web
```

## Expected Output

The offline test suite verifies root_agent imports cleanly and tests every
classify_dlq_gate branch without requiring .env or network access. During
interactive runs, the agent calls classify_dlq_gate first and emits a
TriageProposal containing event_id, action, confidence, and rationale.
