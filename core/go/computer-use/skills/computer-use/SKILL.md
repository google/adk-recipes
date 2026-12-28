---
name: computer-use
description: Control a live desktop via adk-computer-use. Use when operating native app GUIs, pointing or annotating on screen, driving a logged-in browser session, or inspecting and stopping an adk-computer-use server.
---

Drive the local desktop through the `adk-computer-use` loopback server (`http://127.0.0.1:4848`). Complete each step in order; advance only when its check passes.

## 1. Preflight

Query `GET http://127.0.0.1:4848/api/status`.

- **Binary missing:** Needs Go 1.26+, Node 22.13+, and `GEMINI_API_KEY` (or Vertex AI). Run `go install github.com/google/adk-recipes/core/go/computer-use/cmd/adk-computer-use@main`, or build the macOS app from `https://github.com/google/adk-recipes/tree/main/core/go/computer-use` (`macos/build-app.sh`).
- **Unreachable or no host:** Start `adk-computer-use serve`, then connect a host:
  - Live desktop: `adk-computer-use host linux` (first run prints a 6-digit code; approve in Control Center or via `POST /api/pair/approve`) or launch the macOS app bundle.
  - Isolated/headless browser: `adk-computer-use host sandbox --fixture <url_or_path> --headless` (auto-pairs locally).
- **Missing macOS permissions:** When `host_connected` stays `false` because Screen Recording or Accessibility access is denied, stop and ask the human to grant both in System Settings.
- **Done when:** `/api/status` returns HTTP `200` with `"host_connected": true`.

## 2. Scope and safety

Pick the narrowest mode before acting:

- **Locate or annotate:** Pass `--point-only` to draw screen overlays with zero clicks or typing.
- **Preview risky steps:** Pass `--dry-run` to run safety checks and render action previews with zero OS input.
- **Irreversible commits (`Send`, `Delete`, `Pay`, `Submit`, `Publish`):** Run only when the user explicitly requested that commit. When `safety_probe` opens a `confirm_required` gate, stop and ask the human to click **Allow once** physically.
- **Done when:** Flags match the task's blast radius and any irreversible commit has explicit user intent.

## 3. Execute

Run one concrete, observable goal per call:

```bash
adk-computer-use run [--point-only] [--dry-run] [--timeout 90s] --json "<concrete goal>"
```

- Pass `--json` when parsing `ok`, `reply`, `steps`, `actions`, `cancelled`, or `error`.
- Keep each call to one app or state transition; chain follow-up calls after verifying the prior step.
- **Done when:** The command returns a parsed response or hands off on a safety gate.

## 4. Verify

Inspect `ok`, `reply`, and `actions` from the run output, and query `GET http://127.0.0.1:4848/api/status` with `-H "X-ADK-CU-Admin-Token: $TOKEN"` (reading `session_context.active_window`, `session_context.actions`, `session_context.last_completed_goal`; see [`references/api.md`](references/api.md) for token lookup) before running `stop` (which clears `session_context`).

- **Done when:** Returned `actions` and `session_context` prove the requested change landed (`visual_change: true` when UI mutated); report exact error details whenever `ok` is `false`.

## 5. Interrupt and recover

Run `adk-computer-use stop` immediately on a wrong window, unexpected modal, runaway action, or user abort.

- **Done when:** `adk-computer-use stop` succeeds and authenticated `GET /api/status` (`-H "X-ADK-CU-Admin-Token: $TOKEN"`) reports `turn_controller.active: false`.

---

Read [`references/api.md`](references/api.md) only when calling HTTP endpoints directly, patching settings (`dry_run`, `safety_probe`, `voice_activation`), or reading `/api/sessions` / `/api/audit`.
