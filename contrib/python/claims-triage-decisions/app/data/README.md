# Bundled data: synthetic motor insurance claims

Everything in this folder is **synthetic**. There is no real customer, policy,
vehicle, registration plate, insurer or brand in it. "Cymbal Insurance" is a
fictional insurer.

| Path | What it is |
| --- | --- |
| `claims.json` | 20 labelled claims: the policy schedule, the first notice of loss (FNOL), the expected route and the expected yes/no answers. |
| `policies/COMP.pdf`, `policies/TPFT.pdf`, `policies/TPO.pdf` | Policy wordings for three fictional motor products: comprehensive, third party fire and theft, and third party only. |
| `photos/CLM-001.jpg` … `photos/CLM-020.jpg` | One damage photo per claim. |

## Provenance

- **Photos:** generated on 2026-12-18 with `gemini-3.1-flash-image` on Vertex
  AI (global endpoint, `generateContent` with
  `responseModalities: ["IMAGE"]`), then downscaled to 640×480 JPEG
  (quality 78) with Pillow. Each prompt is in
  [`scripts/generate_claims.py`](../../scripts/generate_claims.py) (the
  `photo_prompt` of each claim plus the shared `PHOTO_STYLE`, which asks for
  an unbranded car, no people, no readable plate and no text). Each photo was
  reviewed by eye for people, plates, logos and whether the damage is
  visible on the part named in the FNOL. Some were regenerated: `CLM-018`
  because a hand appeared, and `CLM-004` and `CLM-008` with tighter framing
  (rear door, rear wheel in frame, front of the car out of frame) because the
  first damage was hard to see or on the wrong door. The tighter framing
  also hides the overall body shape, so no single real car model can be
  recognised.
- **Policy PDFs:** rendered from the templates in the same script with
  [ReportLab](https://www.reportlab.com/) (BSD licence), a data-generation
  dependency only (`uv run --group data ...`). The app does not need it.
- **Claims:** written by hand in the same script. Dates, amounts and
  descriptions are invented.

Regenerate everything from the recipe root (photos need
`GOOGLE_CLOUD_PROJECT` and Application Default Credentials):

```bash
uv run --group data python scripts/generate_claims.py --force
```

Image generation is not deterministic, so new photos will differ and the
recorded decisions in `tests/data/recorded_decisions.json` must then be
re-recorded with `uv run python tests/eval/run_eval.py --live`.

## Labels

Each claim has a `scenario`, an `expected_route` (`straight_through`,
`adjuster` or `siu`) and `labels` with the expected answer to the four yes/no
questions (`null` where the claim is deliberately ambiguous):

| Claims | Scenario | Expected route |
| --- | --- | --- |
| CLM-001 to CLM-008 | Clear, covered, minor damage reported on time | `straight_through` |
| CLM-009 to CLM-012 | Coverage exclusion: own damage on a third-party product, racing, food delivery | `adjuster` |
| CLM-013, CLM-014 | Reported after the 30-day window | `adjuster` |
| CLM-015, CLM-016 | Photo does not match the described incident | `adjuster` |
| CLM-017, CLM-018 | Planted fraud indicators (new policy, cover upgraded days before, cash settlement, prior claims, old damage) | `siu` |
| CLM-019, CLM-020 | Total loss (collision, engine fire) | `adjuster` (field) |

The labels and the eval-only fields (`scenario`, `expected_route`, `labels`)
are stripped before a claim reaches any model (`app/claims.py`).

## Licence

The claims, policy wordings and photos are released with this recipe under
the Apache License 2.0. The photos were generated with a Google model on
Vertex AI by the recipe author; see the
[Generative AI Prohibited Use Policy](https://policies.google.com/terms/generative-ai/use-policy)
for how generated content may be used.
