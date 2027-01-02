# Quickstart

This page walks through local setup on macOS, Linux, or an isolated Chrome sandbox, then lists the keyboard shortcuts and offline tests. Read it after the short Quickstart in [README.md](../README.md) when you need Vertex AI setup, Linux instructions, or verification commands.

## Prerequisites

- **Go 1.26+**
- **Node.js 22.13+**: runs the sandboxed JS Canvas worker (`internal/jscanvas/`, which uses `--permission` added in Node 22.13) and builds `web/`.
- **Model credentials**: a [Google AI Studio API key](https://aistudio.google.com/apikey) (default) or a Vertex AI project with Application Default Credentials.
- **macOS desktop app**: macOS 14.2+ and Xcode Command Line Tools (`xcode-select --install`).
- **Optional**: Google Chrome or Chromium for the isolated browser sandbox.

## 1. Set credentials

### Google AI Studio (default)

```bash
export GEMINI_API_KEY="YOUR_AI_STUDIO_API_KEY"
```

### Vertex AI (ADC)

```bash
gcloud auth application-default login
export GOOGLE_GENAI_USE_VERTEXAI=true
export GOOGLE_CLOUD_PROJECT="YOUR_PROJECT_ID"
export ADK_COMPUTER_USE_LOCATION="us"
```

On Vertex AI, each model routes to its required region automatically:

| Role | Default model | Vertex AI region |
|---|---|---|
| Listener | `gemini-transcribe-live-1` | `us` or `eu` |
| Shadow transcriber | `gemini-transcribe-1` | `us` or `eu` |
| Decision gate | `gemini-decision-2` | `global` |
| Middle actor | `gemini-3.5-flash-lite` | `global` |
| Planner | `gemini-helium` | `global` |

See [docs/configuration.md](configuration.md) to override models or regions.

Requests default to Priority billing for lower latency. Set `ADK_COMPUTER_USE_SERVICE_TIER=standard` on AI Studio or `ADK_COMPUTER_USE_VERTEX_PRIORITY=0` on Vertex AI to use standard rates.

## 2. Run on macOS

`macos/build-app.sh` builds the Go server (with the prebuilt UI bundled in `internal/webui/dist/`), installs `~/Applications/adk-computer-use.app` and the `adk-computer-use` CLI, signs the app with a local certificate so macOS permissions survive rebuilds, and launches it:

```bash
./macos/build-app.sh
# Or launch and stream ~/.local/share/adk-computer-use/server.log:
./macos/build-app.sh --logs
```

On first launch, choose Google AI Studio (API key) or Vertex AI (Google Cloud project) if credentials are unset, then grant Screen Recording, Accessibility, and Microphone access. See [macos/README.md](../macos/README.md) for build flags and signing options.

### Keyboard shortcuts

| Shortcut | Action |
|---|---|
| `Option+Space` | Show or hide the floating pill. |
| `Cmd+Shift+W` | Switch between the floating pill and Window Mode. |
| `Cmd+D` | Toggle the microphone while a session is active. |
| `Esc` twice | Emergency stop (press twice within 1 second). |

## 3. Run on Linux or Chrome sandbox

Build and start the server:

```bash
make build && ./bin/adk-computer-use serve
```

Attach a host in a second terminal:

```bash
# Isolated Chrome sandbox (auto-pairs locally, never touches your real browser profile)
./bin/adk-computer-use host sandbox --fixture /2048

# Linux desktop host (X11 or Wayland; approve the 6-digit code at http://127.0.0.1:4848/#setup)
./bin/adk-computer-use host linux --doctor
./bin/adk-computer-use host linux --overlay
```

GNOME Wayland and KDE Plasma Wayland lack a supported `window_tool` (`xdotool`, `swaymsg`, or `hyprctl`) and fail closed on mutating actions. Use an X11 session, Sway/Hyprland, or `host sandbox` instead.

Set `ADK_COMPUTER_USE_NATIVE_OVERLAY=1` to turn on best-effort native X11 click-through overlays. Open `http://127.0.0.1:4848/` for live preview, runtime settings, host pairing, and redacted session replays.

## 4. Verify offline tests

All offline checks run without network access or API keys:

```bash
# Go packages with the race detector
go test -short -race -parallel=4 -count=1 ./...

# Deterministic Agents CLI 2.0 contract checks (no API key required)
make eval-contracts

# Web UI (only needed if you edit web/)
cd web && npm run check && npm test && npm run build
```

For live Chrome CDP evaluations (`make eval`), see [docs/hillclimbing.md](hillclimbing.md) and [evals/README.md](../evals/README.md).
