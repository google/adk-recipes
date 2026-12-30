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
"""The bundled synthetic claims and how one becomes a Decisions API input."""

import functools
import json
import re
from pathlib import Path
from typing import Any

from . import decisions

DATA_DIR = Path(__file__).resolve().parent / "data"
_CLAIM_ID = re.compile(r"\bCLM[-\s]?(\d{1,3})\b", re.IGNORECASE)

# Fields that exist only for the eval and must never reach a model.
_EVAL_ONLY = ("scenario", "expected_route", "labels")


@functools.cache
def _all_claims() -> tuple[dict[str, Any], ...]:
    path = DATA_DIR / "claims.json"
    return tuple(json.loads(path.read_text(encoding="utf-8")))


def labelled_claims() -> list[dict[str, Any]]:
    """Every bundled claim including its eval labels (for the eval only)."""
    return [dict(c) for c in _all_claims()]


def claim_ids() -> list[str]:
    return [c["claim_id"] for c in _all_claims()]


def find_claim_id(message: str) -> str | None:
    """Finds a bundled claim id such as `CLM-007` (or `clm 7`) in text."""
    match = _CLAIM_ID.search(message or "")
    if not match:
        return None
    claim_id = f"CLM-{int(match.group(1)):03d}"
    return claim_id if claim_id in claim_ids() else None


def get_claim(claim_id: str) -> dict[str, Any]:
    """Returns one claim without its eval labels."""
    for claim in _all_claims():
        if claim["claim_id"] == claim_id:
            return {k: v for k, v in claim.items() if k not in _EVAL_ONLY}
    raise KeyError(claim_id)


def claim_record(claim: dict[str, Any]) -> dict[str, Any]:
    """The JSON record (schedule + FNOL) the models read."""
    return {
        "claim_id": claim["claim_id"],
        "policy_schedule": claim["policy"],
        "first_notice_of_loss": claim["fnol"],
    }


def policy_pdf(claim: dict[str, Any]) -> bytes:
    return (
        DATA_DIR / "policies" / f"{claim['policy']['product']}.pdf"
    ).read_bytes()


def photo_bytes(claim: dict[str, Any]) -> bytes:
    return (DATA_DIR / claim["photo"]).read_bytes()


def decision_input(claim: dict[str, Any]) -> list[dict[str, str]]:
    """One multimodal input: policy PDF, damage photo and the FNOL record."""
    return [
        decisions.text_part(decisions.CLAIM_CONTEXT),
        decisions.media_part("document", policy_pdf(claim), "application/pdf"),
        decisions.media_part("image", photo_bytes(claim), "image/jpeg"),
        decisions.text_part(json.dumps(claim_record(claim), indent=1)),
    ]
