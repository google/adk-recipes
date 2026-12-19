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
"""Measures the confidence gate on the labelled synthetic claims.

Reports straight-through rate, routing accuracy, escalation rate and wrongly
paid claims at several threshold settings, plus how well the yes/no answers
are calibrated against the labels.

The Decisions API is called once per claim; the gate is then replayed
offline at every threshold setting (thresholds do not change the model's
answers). Run from the recipe root:

    uv run python tests/eval/run_eval.py --live   # call Vertex AI, re-record
    uv run python tests/eval/run_eval.py          # replay the recording
"""

import argparse
import json
import sys
import time
from pathlib import Path

RECIPE_DIR = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(RECIPE_DIR))

from dotenv import load_dotenv  # noqa: E402

load_dotenv(RECIPE_DIR / ".env")
load_dotenv(RECIPE_DIR / ".env.example")

from app import claims, config, decisions  # noqa: E402
from app.gate import (  # noqa: E402
    ADJUSTER,
    SIU,
    STRAIGHT_THROUGH,
    evaluate_gate,
)

RECORDING = RECIPE_DIR / "tests" / "data" / "recorded_decisions.json"
SWEEP = (0.5, 0.6, 0.7, 0.8, 0.9, 0.95, 0.99)


def record_live() -> dict:
    """Calls the Decisions API once per bundled claim and saves the answers."""
    claims_out: dict[str, dict] = {}
    recorded: dict[str, object] = {
        "model": decisions.decision_model(),
        "claims": claims_out,
    }
    for claim in claims.labelled_claims():
        claim_id = claim["claim_id"]
        body = decisions.build_request(
            claims.decision_input(claims.get_claim(claim_id))
        )
        started = time.monotonic()
        response = decisions.call_decisions(body)
        elapsed = time.monotonic() - started
        claims_out[claim_id] = {
            "latency_s": round(elapsed, 2),
            "response": response,
        }
        usage = decisions.usage_summary(response)
        print(
            f"{claim_id}: {usage['input_tokens']} input tokens,"
            f" {usage['output_tokens']} output tokens, {elapsed:.1f}s",
            file=sys.stderr,
        )
    RECORDING.parent.mkdir(parents=True, exist_ok=True)
    RECORDING.write_text(
        json.dumps(recorded, indent=1) + "\n", encoding="utf-8"
    )
    return recorded


def load_recording() -> dict:
    return json.loads(RECORDING.read_text(encoding="utf-8"))


def evaluate(recorded: dict, cfg: config.GateConfig) -> dict:
    labelled = {c["claim_id"]: c for c in claims.labelled_claims()}
    routes = {}
    for claim_id, entry in recorded["claims"].items():
        answers = decisions.normalize_answers(entry["response"])
        result = evaluate_gate(answers, labelled[claim_id], cfg)
        routes[claim_id] = result["route"]
    n = len(routes)
    expected = {cid: labelled[cid]["expected_route"] for cid in routes}
    stp = [cid for cid, r in routes.items() if r == STRAIGHT_THROUGH]
    return {
        "profile": cfg.name,
        "n": n,
        "stp_rate": len(stp) / n,
        "accuracy": sum(routes[c] == expected[c] for c in routes) / n,
        "escalation_rate": sum(r in {ADJUSTER, SIU} for r in routes.values())
        / n,
        "wrongly_paid": [c for c in stp if expected[c] != STRAIGHT_THROUGH],
        "stp_recall": len([c for c in stp if expected[c] == STRAIGHT_THROUGH])
        / max(1, sum(e == STRAIGHT_THROUGH for e in expected.values())),
        "siu_caught": sum(
            routes[c] == SIU for c in routes if expected[c] == SIU
        ),
        "siu_expected": sum(e == SIU for e in expected.values()),
        "routes": routes,
    }


def with_evidence_threshold(base: config.GateConfig, value: float):
    """The base profile with one threshold for the six evidence questions."""
    return base.model_copy(
        update={
            "name": f"evidence threshold {value}",
            "thresholds": {
                **base.thresholds,
                **dict.fromkeys(config.EVIDENCE_QUESTIONS, value),
            },
        }
    )


def row(m: dict) -> str:
    wrong = ", ".join(m["wrongly_paid"]) or "none"
    return (
        f"| {m['profile']} | {m['stp_rate']:.0%} | {m['stp_recall']:.0%} |"
        f" {m['accuracy']:.0%} | {m['escalation_rate']:.0%} |"
        f" {m['siu_caught']}/{m['siu_expected']} | {wrong} |"
    )


HEADER = (
    "| Setting | Straight-through rate | Clean claims auto-paid |"
    " Routing accuracy | Escalation rate | Fraud cases sent to SIU |"
    " Wrongly auto-paid |\n| --- | --- | --- | --- | --- | --- | --- |"
)


def calibration(recorded: dict) -> str:
    """Accuracy, mean confidence and Brier score of the yes/no answers."""
    labelled = {c["claim_id"]: c for c in claims.labelled_claims()}
    lines = [
        "| Question | Labelled claims | Accuracy | Mean confidence |"
        " Brier score |",
        "| --- | --- | --- | --- | --- |",
    ]
    for key in config.YES_NO_QUESTIONS:
        hits, confs, brier = [], [], []
        for claim_id, entry in recorded["claims"].items():
            label = labelled[claim_id]["labels"].get(key)
            if label is None:
                continue
            answer = decisions.normalize_answers(entry["response"])[key]
            p_yes = answer["value"]
            hits.append((p_yes >= 0.5) == label)
            confs.append(answer["confidence"])
            brier.append((p_yes - float(label)) ** 2)
        n = len(hits)
        lines.append(
            f"| {key} | {n} | {sum(hits) / n:.0%} |"
            f" {sum(confs) / n:.2f} | {sum(brier) / n:.3f} |"
        )
    return "\n".join(lines)


def per_claim(recorded: dict, cfg: config.GateConfig) -> str:
    labelled = {c["claim_id"]: c for c in claims.labelled_claims()}
    lines = [
        "| Claim | Scenario | Expected | Routed | P(covered) | P(on time) |"
        " P(consistent) | P(fraud) | Severity | Fraud risk | Gate reasons |",
        "| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |",
    ]
    for claim_id, entry in recorded["claims"].items():
        a = decisions.normalize_answers(entry["response"])
        result = evaluate_gate(a, labelled[claim_id], cfg)
        reasons = "; ".join(result["reasons"]) or "-"
        lines.append(
            f"| {claim_id} | {labelled[claim_id]['scenario']} |"
            f" {labelled[claim_id]['expected_route']} | {result['route']} |"
            f" {a['covered']['value']:.2f} |"
            f" {a['within_reporting_window']['value']:.2f} |"
            f" {a['damage_consistent']['value']:.2f} |"
            f" {a['fraud_indicators']['value']:.2f} |"
            f" {a['severity']['value']:.2f} | {a['fraud_risk']['value']:.2f} |"
            f" {reasons} |"
        )
    return "\n".join(lines)


def usage(recorded: dict) -> str:
    tokens = [
        decisions.usage_summary(e["response"])["input_tokens"]
        for e in recorded["claims"].values()
    ]
    latency = [e["latency_s"] for e in recorded["claims"].values()]
    return (
        f"Decisions API usage: {len(tokens)} calls, mean"
        f" {sum(tokens) / len(tokens):.0f} input tokens per claim (min"
        f" {min(tokens)}, max {max(tokens)}), 0 output tokens; mean latency"
        f" {sum(latency) / len(latency):.1f}s."
    )


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__.split("\n")[0])
    parser.add_argument(
        "--live", action="store_true", help="call Vertex AI and re-record"
    )
    args = parser.parse_args()
    recorded = record_live() if args.live else load_recording()
    print(f"Model: {recorded['model']}, {len(recorded['claims'])} claims\n")
    print("### Gate profiles\n")
    print(HEADER)
    for name in ("strict", "balanced", "lenient"):
        print(row(evaluate(recorded, config.PROFILES[name])))
    print("\n### Evidence threshold sweep (other limits as in balanced)\n")
    print(HEADER)
    base = config.PROFILES["balanced"]
    for value in SWEEP:
        print(row(evaluate(recorded, with_evidence_threshold(base, value))))
    print("\n### Calibration of the yes/no answers\n")
    print(calibration(recorded))
    print("\n### Per claim (balanced profile)\n")
    print(per_claim(recorded, base))
    print("\n" + usage(recorded))


if __name__ == "__main__":
    main()
