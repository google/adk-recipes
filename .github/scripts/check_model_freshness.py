#!/usr/bin/env python3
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

"""Check for newer Gemini flash/lite models and update core/ and contrib/ recipes.

Queries the Vertex AI Publisher Models API (via WIF ``GCP_ACCESS_TOKEN``) or
the Gemini Developer API (via ``GEMINI_API_KEY``), compares the newest stable
``flash`` and ``lite`` models against ``.github/policy.yml``, and updates
recipe model references when newer stable models are available.
"""

from __future__ import annotations

import argparse
import json
import os
import re
import sys
import urllib.error
import urllib.request
from dataclasses import dataclass
from pathlib import Path

import yaml

REPO_ROOT = Path(__file__).resolve().parents[2]
POLICY_PATH = REPO_ROOT / ".github" / "policy.yml"

DEFAULT_GCP_PROJECT = "adk-samples-repo-gcp-support"
DEFAULT_GCP_LOCATION = "us-central1"

# Matches stable Gemini flash/lite model IDs such as:
#   gemini-3.8-flash, gemini-3.8-flash-lite, gemini-4.0-flash, gemini-4-flash-lite
STABLE_GEMINI_MODEL_RE = re.compile(
    r"^gemini-(\d+)(?:\.(\d+))?-(flash-lite|flash)$"
)

# Matches older gemini-2.x / gemini-3.x / gemini-4.x flash/lite/pro text models
# in recipe files, excluding specialized image/tts/live/transcribe/embedding IDs.
RECIPE_GEMINI_TEXT_RE = re.compile(
    r"\bgemini-(?:2|3|4)(?:\.\d+)?-(?:flash-lite|flash|pro-preview|pro)\b"
    r"(?!-(?:image|tts|live|transcribe|customtools|embedding))"
)

SKIP_PARTS = {
    ".venv",
    "node_modules",
    ".git",
    "__pycache__",
    "dist",
    "build",
    "target",
}
SKIP_SUFFIXES = {
    ".pyc",
    ".png",
    ".jpg",
    ".jpeg",
    ".gif",
    ".pdf",
    ".zip",
    ".jar",
    ".class",
    ".lock",
}


@dataclass(frozen=True)
class ModelFreshnessPolicy:
    primary_model: str
    fallback_model: str
    tracked_families: tuple[str, ...]
    scan_roots: tuple[str, ...]
    exclude_model_suffixes: tuple[str, ...]


def load_policy(policy_path: Path = POLICY_PATH) -> ModelFreshnessPolicy:
    """Load the ``model_freshness`` section from ``.github/policy.yml``."""
    raw = yaml.safe_load(policy_path.read_text(encoding="utf-8")) or {}
    section = raw.get("model_freshness") or {}
    return ModelFreshnessPolicy(
        primary_model=str(section.get("primary_model", "hydrogen-l-tf")),
        fallback_model=str(section.get("fallback_model", "gemini-3.8-flash")),
        tracked_families=tuple(
            section.get("tracked_families") or ("flash", "lite")
        ),
        scan_roots=tuple(section.get("scan_roots") or ("core", "contrib")),
        exclude_model_suffixes=tuple(
            section.get("exclude_model_suffixes")
            or (
                "-image",
                "-tts",
                "-live",
                "-transcribe",
                "-customtools",
                "-embedding",
            )
        ),
    )


def parse_gemini_version(model_id: str) -> tuple[int, int] | None:
    """Return ``(major, minor)`` for a stable Gemini flash/lite model ID."""
    match = STABLE_GEMINI_MODEL_RE.match(model_id.strip())
    if not match:
        return None
    major = int(match.group(1))
    minor = int(match.group(2)) if match.group(2) is not None else 0
    return (major, minor)


def select_latest_models(
    model_ids: list[str],
    exclude_suffixes: tuple[str, ...] = (),
) -> dict[str, str]:
    """Return the newest stable ``flash`` and ``lite`` model IDs from a list."""
    best: dict[str, tuple[tuple[int, int], str]] = {}
    for raw_id in model_ids:
        model_id = raw_id.rsplit("/", 1)[-1].strip()
        if any(model_id.endswith(suffix) for suffix in exclude_suffixes):
            continue
        match = STABLE_GEMINI_MODEL_RE.match(model_id)
        if not match:
            continue
        version = parse_gemini_version(model_id)
        if version is None:
            continue
        family = "lite" if match.group(3) == "flash-lite" else "flash"
        current = best.get(family)
        if current is None or version > current[0]:
            best[family] = (version, model_id)
    return {family: entry[1] for family, entry in best.items()}


def fetch_vertex_models(
    project_id: str,
    access_token: str,
    location: str = DEFAULT_GCP_LOCATION,
) -> list[str]:
    """List Google publisher models from Vertex AI."""
    url = (
        f"https://{location}-aiplatform.googleapis.com/v1beta1/"
        f"projects/{project_id}/locations/{location}/publishers/google/models"
        "?pageSize=200"
    )
    req = urllib.request.Request(
        url,
        headers={
            "Authorization": f"Bearer {access_token}",
            "Accept": "application/json",
        },
    )
    with urllib.request.urlopen(req, timeout=30) as resp:
        payload = json.loads(resp.read().decode("utf-8"))
    models = payload.get("publisherModels") or payload.get("models") or []
    return [
        str(m.get("name", "")).rsplit("/", 1)[-1]
        for m in models
        if isinstance(m, dict) and m.get("name")
    ]


def fetch_gemini_api_models(api_key: str) -> list[str]:
    """List models from the Gemini Developer API."""
    url = (
        "https://generativelanguage.googleapis.com/v1beta/models"
        f"?pageSize=200&key={api_key}"
    )
    req = urllib.request.Request(url, headers={"Accept": "application/json"})
    with urllib.request.urlopen(req, timeout=30) as resp:
        payload = json.loads(resp.read().decode("utf-8"))
    models = payload.get("models") or []
    return [
        str(m.get("name", "")).rsplit("/", 1)[-1]
        for m in models
        if isinstance(m, dict) and m.get("name")
    ]


def is_newer_model(candidate: str, current: str) -> bool:
    """Return True if ``candidate`` has a strictly higher Gemini version than ``current``."""
    cand_ver = parse_gemini_version(candidate)
    if cand_ver is None:
        return False
    curr_ver = parse_gemini_version(current)
    if curr_ver is None:
        return False
    return cand_ver > curr_ver


def update_env_example_content(
    text: str, target_model: str, fallback_model: str
) -> str:
    """Replace older Gemini flash/lite/pro values in ``.env.example``."""
    out_lines: list[str] = []
    for line in text.splitlines(keepends=True):
        if RECIPE_GEMINI_TEXT_RE.search(line) and not line.lstrip().startswith(
            "#"
        ):
            new_line = RECIPE_GEMINI_TEXT_RE.sub(target_model, line)
            if fallback_model and fallback_model not in new_line:
                nl = "\n" if new_line.endswith("\n") else ""
                body = new_line.rstrip("\r\n")
                if "#" in body:
                    body = f"{body} (fallback: {fallback_model})"
                else:
                    body = f"{body}  # fallback: {fallback_model}"
                new_line = body + nl
            out_lines.append(new_line)
        else:
            out_lines.append(RECIPE_GEMINI_TEXT_RE.sub(target_model, line))
    return "".join(out_lines)


def update_recipes(
    repo_root: Path,
    scan_roots: tuple[str, ...],
    target_model: str,
    fallback_model: str,
    dry_run: bool = False,
) -> list[str]:
    """Update older Gemini text/flash/lite/pro model references across recipes."""
    changed: list[str] = []
    for root_name in scan_roots:
        root_dir = repo_root / root_name
        if not root_dir.exists():
            continue
        for path in sorted(root_dir.rglob("*")):
            if not path.is_file():
                continue
            if any(part in SKIP_PARTS for part in path.parts):
                continue
            if path.suffix in SKIP_SUFFIXES:
                continue
            try:
                original = path.read_text(encoding="utf-8")
            except (UnicodeDecodeError, OSError):
                continue
            if not RECIPE_GEMINI_TEXT_RE.search(original):
                continue
            if path.name in (".env.example", "config.env.example"):
                updated = update_env_example_content(
                    original, target_model, fallback_model
                )
            else:
                updated = RECIPE_GEMINI_TEXT_RE.sub(target_model, original)
            if updated != original:
                if not dry_run:
                    path.write_text(updated, encoding="utf-8")
                changed.append(str(path.relative_to(repo_root)))
    return changed


def render_summary(
    policy: ModelFreshnessPolicy,
    discovered: dict[str, str],
    target_model: str | None,
    changed_files: list[str],
    dry_run: bool,
) -> str:
    """Render a Markdown summary for ``$GITHUB_STEP_SUMMARY`` and PR bodies."""
    lines = [
        "## Recipe Model Freshness Check",
        "",
        f"- **Configured primary model:** `{policy.primary_model}`",
        f"- **Configured fallback model:** `{policy.fallback_model}`",
        f"- **Latest stable flash discovered:** `{discovered.get('flash', 'none')}`",
        f"- **Latest stable lite discovered:** `{discovered.get('lite', 'none')}`",
        f"- **Mode:** `{'dry-run' if dry_run else 'apply'}`",
        "",
    ]
    if target_model and changed_files:
        lines.append(
            f"Updated **{len(changed_files)}** file(s) to `{target_model}`:"
        )
        lines.append("")
        for rel in changed_files[:50]:
            lines.append(f"- `{rel}`")
        if len(changed_files) > 50:
            lines.append(f"- ... and {len(changed_files) - 50} more")
    else:
        lines.append(
            "No newer stable flash/lite models require recipe updates."
        )
    return "\n".join(lines) + "\n"


def parse_args(argv: list[str] | None = None) -> argparse.Namespace:
    parser = argparse.ArgumentParser(
        description="Check for newer Gemini flash/lite models and update recipes."
    )
    parser.add_argument(
        "--project-id",
        default=os.environ.get("GCP_PROJECT_ID", DEFAULT_GCP_PROJECT),
        help="GCP project ID for Vertex AI publisher model listing.",
    )
    parser.add_argument(
        "--location",
        default=DEFAULT_GCP_LOCATION,
        help="Vertex AI location (default: us-central1).",
    )
    parser.add_argument(
        "--target-model",
        default="",
        help="Optional explicit target model ID override (skips API discovery).",
    )
    parser.add_argument(
        "--dry-run",
        action="store_true",
        help="Report what would change without modifying files.",
    )
    parser.add_argument(
        "--out-md",
        default="",
        help="Optional path to write a Markdown summary.",
    )
    return parser.parse_args(argv)


def main(argv: list[str] | None = None) -> int:
    args = parse_args(argv)
    policy = load_policy()

    discovered: dict[str, str] = {}
    target_model: str | None = args.target_model.strip() or None

    if target_model is None:
        access_token = os.environ.get("GCP_ACCESS_TOKEN", "").strip()
        api_key = os.environ.get("GEMINI_API_KEY", "").strip()
        raw_models: list[str] = []
        if access_token:
            raw_models = fetch_vertex_models(
                project_id=args.project_id,
                access_token=access_token,
                location=args.location,
            )
        elif api_key:
            raw_models = fetch_gemini_api_models(api_key=api_key)
        else:
            print(
                "Error: neither GCP_ACCESS_TOKEN nor GEMINI_API_KEY is set.",
                file=sys.stderr,
            )
            return 1

        discovered = select_latest_models(
            raw_models, exclude_suffixes=policy.exclude_model_suffixes
        )
        latest_flash = discovered.get("flash")
        if latest_flash and is_newer_model(latest_flash, policy.fallback_model):
            target_model = latest_flash

    changed_files: list[str] = []
    if target_model:
        changed_files = update_recipes(
            repo_root=REPO_ROOT,
            scan_roots=policy.scan_roots,
            target_model=target_model,
            fallback_model=policy.fallback_model,
            dry_run=args.dry_run,
        )

    summary = render_summary(
        policy=policy,
        discovered=discovered,
        target_model=target_model,
        changed_files=changed_files,
        dry_run=args.dry_run,
    )
    print(summary)
    if args.out_md:
        Path(args.out_md).write_text(summary, encoding="utf-8")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
