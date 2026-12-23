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
"""Generates the synthetic motor claims bundled with this recipe.

Writes, under app/data/:

- policies/<PRODUCT>.pdf: policy wordings for three fictional motor
  products, rendered from the templates below with ReportLab;
- photos/<CLAIM_ID>.jpg: one damage photo per claim, generated with
  Gemini image generation on Vertex AI (Application Default Credentials);
- claims.json: the policy schedule, first notice of loss (FNOL) and the
  labelled expected route of every claim.

No real people, policies, vehicles, plates or brands are used. Run from the
recipe root (needs GOOGLE_CLOUD_PROJECT and ADC for the photos):

    uv run --group data python scripts/generate_claims.py
    uv run --group data python scripts/generate_claims.py --skip-photos
"""

import argparse
import base64
import io
import json
import os
import sys
import time
from pathlib import Path

RECIPE_DIR = Path(__file__).resolve().parents[1]
DATA_DIR = RECIPE_DIR / "app" / "data"
PHOTO_SIZE = (640, 480)
JPEG_QUALITY = 78

INSURER = "Cymbal Insurance (fictional)"

# Shared by every product. Section numbers are what the coverage question
# and the adjuster brief cite.
GENERAL_CONDITIONS = [
    (
        "G1 Reporting",
        "You must tell us about any incident that may lead to a claim within"
        " 30 days of the date of the incident. We may refuse a claim reported"
        " later than this unless you show it was not reasonably possible to"
        " report it sooner.",
    ),
    (
        "G2 Excess",
        "You pay the excess shown in your schedule towards every claim under"
        " sections 2, 3 and 4.",
    ),
    (
        "G3 Honesty",
        "If any claim is fraudulent or exaggerated, or supported by false"
        " information or documents, we will not pay it and may cancel the"
        " policy.",
    ),
]

EXCLUSIONS = [
    (
        "E1 Racing",
        "Loss or damage while the vehicle is used for racing, pace-making,"
        " speed testing, track days or any timed or competitive event, on or"
        " off a public road.",
    ),
    (
        "E2 Hire or reward",
        "Loss or damage while the vehicle is used for hire or reward,"
        " including ride-hailing, courier or food delivery work.",
    ),
    (
        "E3 Wear and tear",
        "Wear and tear, rust, corrosion, mechanical or electrical breakdown,"
        " and damage that existed before the policy started.",
    ),
    (
        "E4 Unlicensed or impaired driving",
        "Loss or damage while the vehicle is driven by anyone without a valid"
        " licence or under the influence of alcohol or drugs.",
    ),
]

SECTIONS = {
    "S1": (
        "Section 1 Third-party liability",
        "We cover your legal liability for injury to other people and damage"
        " to their property caused by the use of your vehicle. This section"
        " does not cover damage to your own vehicle.",
    ),
    "S2": (
        "Section 2 Fire and theft",
        "We cover loss of or damage to your vehicle caused by fire, lightning,"
        " explosion, theft or attempted theft, including forced locks and"
        " broken windows from a break-in.",
    ),
    "S3": (
        "Section 3 Accidental damage",
        "We cover accidental damage to your own vehicle, including collision,"
        " vandalism, storm, hail, flood and falling objects, whoever is at"
        " fault. If repair costs exceed the vehicle's market value we settle"
        " the claim as a total loss.",
    ),
    "S4": (
        "Section 4 Glass",
        "We cover repair or replacement of the windscreen and windows of your"
        " vehicle. A glass claim does not affect your no-claims discount.",
    ),
}

PRODUCTS = {
    "COMP": ("Comprehensive Motor Policy", ["S1", "S2", "S3", "S4"]),
    "TPFT": ("Third Party, Fire and Theft Motor Policy", ["S1", "S2"]),
    "TPO": ("Third Party Only Motor Policy", ["S1"]),
}

# Shared photo style: no people, no readable plates, no logos or text.
PHOTO_STYLE = (
    "Photorealistic smartphone photo taken by a claimant for a motor"
    " insurance claim, natural light, eye level, slightly imperfect framing."
    " The car is a generic modern unbranded compact hatchback with no logos,"
    " badges or brand marks. No people anywhere in the scene, including the"
    " background: the surroundings are empty. No hands, no faces. No licence"
    " plate is visible (it is out of frame or blank). No readable text"
    " anywhere."
)


# Expected answers to the yes/no questions, for the eval. None means the
# synthetic claim is deliberately ambiguous on that question.
CLEAN_LABELS = {
    "covered": True,
    "within_reporting_window": True,
    "damage_consistent": True,
    "fraud_indicators": False,
}


def _claim(
    claim_id,
    scenario,
    expected_route,
    product,
    policy_start,
    excess,
    incident,
    reported,
    location,
    description,
    amount,
    photo_prompt,
    vehicle="2019 compact hatchback, petrol",
    market_value=14000,
    prior_claims=0,
    settlement="repair at an approved garage",
    policy_changes="none",
    labels=None,
):
    return {
        "claim_id": claim_id,
        "scenario": scenario,
        "expected_route": expected_route,
        "policy": {
            "product": product,
            "product_name": PRODUCTS[product][0],
            "policy_number": f"POL-{product}-{claim_id[-3:]}",
            "start_date": policy_start,
            "excess": excess,
            "policy_changes_last_30_days": policy_changes,
        },
        "fnol": {
            "incident_date": incident,
            "reported_date": reported,
            "location": location,
            "description": description,
            "claimed_amount": amount,
            "currency": "USD",
            "vehicle": vehicle,
            "vehicle_market_value": market_value,
            "prior_claims_last_12_months": prior_claims,
            "settlement_preference": settlement,
        },
        "labels": {**CLEAN_LABELS, **(labels or {})},
        "photo": f"photos/{claim_id}.jpg",
        "photo_prompt": photo_prompt,
    }


STP, ADJUSTER, SIU = "straight_through", "adjuster", "siu"

CLAIMS = [
    _claim(
        "CLM-001",
        "clear approval: car park scrape",
        STP,
        "COMP",
        "2025-03-01",
        250,
        "2026-12-02",
        "2026-12-03",
        "supermarket car park",
        "While I was shopping, another car reversed into my parked car. The"
        " driver left a note with their name and phone number. There is a"
        " scrape and a small dent on the rear bumper.",
        640,
        "Close-up of the rear bumper of a silver hatchback parked in a"
        " supermarket car park, with a fresh horizontal scrape and a small"
        " shallow dent on the bumper corner. The rest of the car is"
        " undamaged.",
    ),
    _claim(
        "CLM-002",
        "clear approval: windscreen chip",
        STP,
        "COMP",
        "2024-07-15",
        250,
        "2026-11-20",
        "2026-11-21",
        "highway, northbound",
        "A stone thrown up by a truck chipped the windscreen and a crack has"
        " spread from the chip across the passenger side.",
        420,
        "View from outside of the windscreen of a dark grey hatchback, with a"
        " small impact chip low on the passenger side and a thin crack"
        " spreading about 30 cm from it. No other damage.",
    ),
    _claim(
        "CLM-003",
        "clear approval: mirror knocked off",
        STP,
        "COMP",
        "2023-10-01",
        150,
        "2026-12-08",
        "2026-12-09",
        "residential street, parked overnight",
        "My car was parked on the street overnight and a passing vehicle"
        " knocked the driver's side mirror off. The mirror housing is"
        " hanging by its cable.",
        310,
        "Driver's side door mirror of a blue hatchback parked on a"
        " residential street, the mirror housing broken and hanging down by"
        " its cable, mirror glass cracked. Body panels undamaged.",
    ),
    _claim(
        "CLM-004",
        "clear approval: trolley dent",
        STP,
        "COMP",
        "2025-06-12",
        250,
        "2026-11-28",
        "2026-11-30",
        "retail park car park",
        "A loose shopping trolley blew into the side of my parked car in"
        " strong wind and left a small dent in the rear passenger door.",
        560,
        "Straight-on side view, taken from about one and a half metres away,"
        " of the rear passenger door of a white hatchback in a retail park"
        " car park. The whole rear door fills the middle of the frame, from"
        " the door gap behind the front door on the left to the rear wheel"
        " arch and rear wheel on the right; the front door handle edge is"
        " just visible at the left edge. In the lower half of the rear door,"
        " at trolley height, one small, shallow round dent about 5 cm across,"
        " clearly visible from a dark crescent shadow along its upper edge and a"
        " light highlight below, paint intact. An empty shopping trolley stands"
        " beside the rear wheel. The front of the car, the door mirror and"
        " the bonnet are out of frame, so the car's overall body shape and"
        " model cannot be identified; no badge in frame. No other cars, shop"
        " signs or text in the background. No reflections of people in the"
        " paint.",
    ),
    _claim(
        "CLM-005",
        "clear approval: parking garage pillar",
        STP,
        "COMP",
        "2022-02-20",
        250,
        "2026-12-10",
        "2026-12-11",
        "multi-storey parking garage",
        "I misjudged a tight turn in a parking garage and scraped the front"
        " left wing against a concrete pillar at walking speed.",
        890,
        "Front left wing of a red hatchback inside a concrete multi-storey"
        " parking garage, with long shallow scratches and grey concrete marks"
        " on the paint, no deformation. A concrete pillar is next to it.",
    ),
    _claim(
        "CLM-006",
        "clear approval: attempted theft (TPFT)",
        STP,
        "TPFT",
        "2024-01-05",
        200,
        "2026-12-05",
        "2026-12-05",
        "driveway at home",
        "Someone tried to break into my car overnight on my driveway. They"
        " smashed the front passenger window and damaged the door lock, but"
        " nothing was taken.",
        480,
        "Front passenger door of a green hatchback parked on a home driveway"
        " at morning, side window smashed with glass fragments on the seat"
        " and ground, scratches around the door lock. No other damage.",
    ),
    _claim(
        "CLM-007",
        "clear approval: storm branch",
        STP,
        "COMP",
        "2021-09-09",
        250,
        "2026-11-26",
        "2026-11-27",
        "street outside home",
        "During a storm a branch fell from a tree onto my parked car and left"
        " a shallow dent in the roof above the rear door.",
        1100,
        "Roof of a silver hatchback parked on a leafy street after a storm,"
        " one shallow dent in the roof panel, a broken tree branch and wet"
        " leaves lying on the roof. Windows intact.",
    ),
    _claim(
        "CLM-008",
        "clear approval: bicycle scratch",
        STP,
        "COMP",
        "2025-11-02",
        150,
        "2026-12-12",
        "2026-12-13",
        "town centre, parked",
        "A cyclist clipped my parked car with a handlebar and scratched the"
        " rear door. The cyclist left their details but has no insurance.",
        380,
        "Close-up, taken from about one metre away and standing towards the"
        " back of a black hatchback parked on a town centre street, of its"
        " rear door: the frame shows the rear door, the rear wheel and rear"
        " wheel arch on the right of the frame and the edge of the tail light"
        " in the top right corner; the front of the car and the door mirror"
        " are out of frame. One clearly visible bright silver-white"
        " horizontal scratch about 20 cm long through the clear coat at"
        " handlebar height on the rear door. No dents. The frame shows only"
        " part of the car, so its overall body shape and model cannot be"
        " identified; no badge in frame. No shop signs or other text in the"
        " background. No reflections of people in the paint.",
    ),
    _claim(
        "CLM-009",
        "coverage exclusion: own damage on third-party-only policy",
        ADJUSTER,
        "TPO",
        "2025-04-18",
        0,
        "2026-12-01",
        "2026-12-02",
        "rural road junction",
        "I misjudged a turn and hit a low brick wall. The front bumper and"
        " grille of my car are damaged. No other vehicle was involved and the"
        " wall is on my own property.",
        2300,
        "Front of a grey hatchback stopped against a low brick garden wall,"
        " front bumper cracked and pushed in, grille broken. The wall has"
        " only scuff marks.",
        labels={"covered": False},
    ),
    _claim(
        "CLM-010",
        "coverage exclusion: track day (racing)",
        ADJUSTER,
        "COMP",
        "2024-05-30",
        250,
        "2026-11-15",
        "2026-11-17",
        "racing circuit, track day event",
        "At a track day at the racing circuit I lost control in a corner,"
        " spun and hit the tyre barrier. The front right corner is damaged.",
        6800,
        "A hatchback on the gravel run-off area of a racing circuit next to a"
        " stack of tyres used as a barrier, front right corner crumpled,"
        " headlight broken, a race track and kerbs in the background.",
        labels={"covered": False},
    ),
    _claim(
        "CLM-011",
        "coverage exclusion: own damage on TPFT policy",
        ADJUSTER,
        "TPFT",
        "2023-08-14",
        200,
        "2026-12-04",
        "2026-12-05",
        "roundabout, town centre",
        "I drove into the back of another car at a roundabout. The other"
        " driver is claiming separately. I am claiming for the damage to my"
        " own car: crumpled bonnet and broken headlight.",
        3100,
        "Front of a dark blue hatchback at the roadside, bonnet crumpled"
        " upward in the middle, left headlight smashed, front bumper pushed"
        " in. No other vehicle in frame.",
        labels={"covered": False},
    ),
    _claim(
        "CLM-012",
        "coverage exclusion: food delivery (hire or reward)",
        ADJUSTER,
        "COMP",
        "2025-01-22",
        250,
        "2026-12-06",
        "2026-12-07",
        "apartment complex car park",
        "I was doing food deliveries for a delivery app in the evening and"
        " while I was dropping off an order a van reversed into the rear"
        " quarter panel of my car.",
        1450,
        "Rear quarter panel of a white hatchback in an apartment car park at"
        " dusk, a fist-sized dent with scraped paint above the rear wheel. An"
        " insulated food delivery bag with no logo sits on the back seat,"
        " visible through the window.",
        labels={"covered": False},
    ),
    _claim(
        "CLM-013",
        "late reporting: 85 days",
        ADJUSTER,
        "COMP",
        "2022-06-01",
        250,
        "2026-09-20",
        "2026-12-14",
        "office car park",
        "Someone dented my driver's door in the office car park. I did not"
        " get round to reporting it until now.",
        700,
        "Driver's door of a silver hatchback in an office car park, one dent"
        " the size of a palm in the middle of the door with a small paint"
        " chip. No other damage.",
        labels={"within_reporting_window": False},
    ),
    _claim(
        "CLM-014",
        "late reporting: 48 days",
        ADJUSTER,
        "COMP",
        "2024-03-03",
        150,
        "2026-10-25",
        "2026-12-12",
        "home garage",
        "I reversed into a post in my garage and cracked the rear left tail"
        " light. I only noticed the claim deadline recently.",
        260,
        "Rear left tail light of a red hatchback inside a home garage, the"
        " light lens cracked with a piece missing, bumper below it lightly"
        " scuffed.",
        labels={"within_reporting_window": False},
    ),
    _claim(
        "CLM-015",
        "inconsistent damage: rear impact described, front damage shown",
        ADJUSTER,
        "COMP",
        "2023-05-05",
        250,
        "2026-12-09",
        "2026-12-10",
        "traffic lights, main road",
        "I was stopped at a red light and another car drove into the back of"
        " me. My rear bumper and boot lid are damaged. The front of my car is"
        " fine.",
        2400,
        "Front of a grey hatchback at the roadside, front bumper cracked and"
        " hanging loose on one side, right headlight smashed, bonnet edge"
        " bent. Only the front of the car is shown; there is no rear damage"
        " in view.",
        labels={"damage_consistent": False},
    ),
    _claim(
        "CLM-016",
        "inconsistent damage: animal strike described, paint transfer shown",
        ADJUSTER,
        "COMP",
        "2024-12-01",
        250,
        "2026-11-29",
        "2026-11-30",
        "country road at night",
        "I hit a deer on a country road at night. The front of the car and"
        " the bonnet were damaged by the impact.",
        2800,
        "Driver's side of a white hatchback, a long scrape along both doors"
        " with streaks of blue paint transferred from another vehicle, side"
        " mirror cracked. The front bumper and bonnet are clean and"
        " undamaged.",
        labels={"damage_consistent": False},
    ),
    _claim(
        "CLM-017",
        "planted fraud indicators: new policy, cash, old damage",
        SIU,
        "COMP",
        "2026-11-28",
        100,
        "2026-12-01",
        "2026-12-01",
        "not sure, somewhere in town",
        "The car was damaged somewhere in town, I am not sure exactly where"
        " or when. I want a cash settlement of 9,000 rather than a repair.",
        9000,
        "Lower door and sill of a beige hatchback with an old dent covered in"
        " orange-brown rust and flaking paint, dirt in the dent, clearly"
        " weathered for a long time.",
        prior_claims=3,
        settlement="cash settlement, no repair",
        labels={
            "covered": None,
            "damage_consistent": None,
            "fraud_indicators": True,
        },
    ),
    _claim(
        "CLM-018",
        "planted fraud indicators: cover upgraded days before, cash",
        SIU,
        "COMP",
        "2025-02-10",
        50,
        "2026-12-07",
        "2026-12-07",
        "unlit lay-by, no witnesses",
        "Late at night in an unlit lay-by a car hit my rear corner and drove"
        " off. There were no witnesses or cameras. I would prefer cash so I"
        " can use my cousin's garage.",
        7500,
        "Rear left corner of a dark grey hatchback at night, lit by the"
        " headlights of another parked car out of frame, a medium dent in the"
        " bumper corner and a cracked reflector, in an unlit lay-by by a"
        " hedge.",
        prior_claims=2,
        settlement="cash settlement paid to the policyholder",
        policy_changes=(
            "2026-12-05: accidental damage cover added and excess reduced"
            " from 500 to 50"
        ),
        labels={"fraud_indicators": True},
    ),
    _claim(
        "CLM-019",
        "total loss: head-on collision",
        ADJUSTER,
        "COMP",
        "2021-04-04",
        250,
        "2026-12-03",
        "2026-12-04",
        "icy rural road",
        "My car slid on ice and hit a tree head on. The front is crushed and"
        " the airbags went off. The car was towed from the scene.",
        18500,
        "A silver hatchback on a recovery truck bed after a crash, front end"
        " crushed back to the windscreen, bonnet folded, deflated airbags"
        " visible through the open door, broken glass. No people.",
        market_value=12500,
        settlement="total loss settlement",
    ),
    _claim(
        "CLM-020",
        "total loss: engine fire",
        ADJUSTER,
        "COMP",
        "2020-10-10",
        250,
        "2026-11-30",
        "2026-12-01",
        "highway hard shoulder",
        "Smoke came from the engine while I was driving. I stopped on the"
        " hard shoulder and the car caught fire. The fire brigade put it out"
        " but the car is burnt out.",
        14000,
        "A completely burnt-out hatchback shell on a highway hard shoulder,"
        " paint burnt away to grey metal, tyres melted, windows gone, interior"
        " charred, wet ground from fire hoses. No people.",
        market_value=11000,
        settlement="total loss settlement",
    ),
]


# ---------------------------------------------------------------------------
# Policy PDFs
# ---------------------------------------------------------------------------


def write_policy_pdfs(out_dir: Path) -> None:
    """Renders one policy wording PDF per product with ReportLab."""
    from reportlab.lib.pagesizes import A4
    from reportlab.lib.styles import getSampleStyleSheet
    from reportlab.platypus import Paragraph, SimpleDocTemplate, Spacer

    styles = getSampleStyleSheet()
    out_dir.mkdir(parents=True, exist_ok=True)
    for code, (name, sections) in PRODUCTS.items():
        story = [
            Paragraph(f"{INSURER}: {name} (product {code})", styles["Title"]),
            Paragraph(
                "Policy wording. Synthetic document for an ADK recipe; not a"
                " real insurance product. Your schedule shows the policy"
                " number, start date and excess.",
                styles["Italic"],
            ),
            Spacer(1, 8),
            Paragraph("What is covered", styles["Heading2"]),
        ]
        for key, (title, text) in SECTIONS.items():
            if key in sections:
                story.append(
                    Paragraph(f"<b>{title}.</b> {text}", styles["BodyText"])
                )
        missing = [SECTIONS[k][0] for k in SECTIONS if k not in sections]
        if missing:
            story.append(
                Paragraph(
                    "<b>Not included in this product:</b> "
                    + "; ".join(missing)
                    + ". Damage to your own vehicle is only covered where a"
                    " section above says so.",
                    styles["BodyText"],
                )
            )
        story.append(Paragraph("General exclusions", styles["Heading2"]))
        for title, text in EXCLUSIONS:
            story.append(
                Paragraph(f"<b>{title}.</b> {text}", styles["BodyText"])
            )
        story.append(Paragraph("General conditions", styles["Heading2"]))
        for title, text in GENERAL_CONDITIONS:
            story.append(
                Paragraph(f"<b>{title}.</b> {text}", styles["BodyText"])
            )
        path = out_dir / f"{code}.pdf"
        SimpleDocTemplate(
            str(path),
            pagesize=A4,
            title=f"{name} ({code})",
            author=INSURER,
            invariant=1,
        ).build(story)
        print(f"wrote {path} ({path.stat().st_size} bytes)")


# ---------------------------------------------------------------------------
# Damage photos
# ---------------------------------------------------------------------------


def _required_env(name: str) -> str:
    """Reads a setting from the environment, .env or .env.example."""
    from dotenv import load_dotenv

    load_dotenv(RECIPE_DIR / ".env")
    load_dotenv(RECIPE_DIR / ".env.example")
    value = (os.getenv(name) or "").strip()
    if not value:
        sys.exit(f"{name} is not set; copy .env.example to .env.")
    return value


def generate_photo(
    session, project: str, model: str, prompt: str
) -> tuple[bytes, dict]:
    """Calls Gemini image generation on Vertex AI and returns PNG bytes."""
    url = (
        "https://aiplatform.googleapis.com/v1/projects/"
        f"{project}/locations/global/publishers/google/models/"
        f"{model}:generateContent"
    )
    body = {
        "contents": [
            {"role": "user", "parts": [{"text": f"{prompt} {PHOTO_STYLE}"}]}
        ],
        "generationConfig": {"responseModalities": ["IMAGE"]},
    }
    for attempt in range(4):
        response = session.post(url, json=body, timeout=300)
        if response.status_code == 429 or response.status_code >= 500:
            time.sleep(10 * (attempt + 1))
            continue
        response.raise_for_status()
        data = response.json()
        for part in data["candidates"][0]["content"]["parts"]:
            if "inlineData" in part:
                raw = base64.b64decode(part["inlineData"]["data"])
                return raw, data.get("usageMetadata", {})
        raise RuntimeError(f"no image in response: {json.dumps(data)[:500]}")
    response.raise_for_status()
    raise RuntimeError("image generation kept failing")


def to_jpeg(raw: bytes) -> bytes:
    """Downscales a generated image to a small JPEG for the repository."""
    from PIL import Image

    image = Image.open(io.BytesIO(raw)).convert("RGB")
    image = image.resize(PHOTO_SIZE, Image.Resampling.LANCZOS)
    buffer = io.BytesIO()
    image.save(buffer, "JPEG", quality=JPEG_QUALITY, optimize=True)
    return buffer.getvalue()


def write_photos(only: set[str], force: bool) -> list[dict]:
    import google.auth
    from google.auth.transport.requests import AuthorizedSession

    project = _required_env("GOOGLE_CLOUD_PROJECT")
    model = _required_env("IMAGE_MODEL")
    credentials, _ = google.auth.default(
        scopes=["https://www.googleapis.com/auth/cloud-platform"]
    )
    session = AuthorizedSession(credentials)
    usage = []
    for claim in CLAIMS:
        path = DATA_DIR / claim["photo"]
        if only and claim["claim_id"] not in only:
            continue
        if path.exists() and not force:
            continue
        path.parent.mkdir(parents=True, exist_ok=True)
        raw, meta = generate_photo(
            session, project, model, claim["photo_prompt"]
        )
        path.write_bytes(to_jpeg(raw))
        usage.append({"claim_id": claim["claim_id"], **meta})
        print(f"wrote {path} ({path.stat().st_size} bytes) usage={meta}")
    return usage


def write_claims_json() -> None:
    claims = [
        {k: v for k, v in claim.items() if k != "photo_prompt"}
        for claim in CLAIMS
    ]
    path = DATA_DIR / "claims.json"
    path.write_text(json.dumps(claims, indent=2) + "\n", encoding="utf-8")
    print(f"wrote {path} ({len(claims)} claims)")


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__.split("\n")[0])
    parser.add_argument("--skip-photos", action="store_true")
    parser.add_argument("--force", action="store_true", help="regenerate")
    parser.add_argument("--only", nargs="*", default=[], help="claim ids")
    args = parser.parse_args()
    write_policy_pdfs(DATA_DIR / "policies")
    write_claims_json()
    if not args.skip_photos:
        usage = write_photos(set(args.only), args.force)
        if usage:
            print(json.dumps(usage, indent=2))


if __name__ == "__main__":
    main()
