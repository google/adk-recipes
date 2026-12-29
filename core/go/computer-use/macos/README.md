# ADK Computer Use for macOS

This page covers how to build, run, sign, and control the native macOS companion app (`com.google.adk.computer-use.mac`). Read it if you want to run the agent on your Mac or change how the app is built and connected.

The app uses Swift 5.9+ and Apple system frameworks only, with zero third-party Swift dependencies.

## Requirements

- macOS 14.2 or newer
- Xcode Command Line Tools (`xcode-select --install`) with Swift 5.9+
- Go 1.26+ to build the local server binary (or a prebuilt binary passed with `--server-bin`, or an already running server passed with `--server`)
- **Node.js 22.13+** to run the sandboxed `jscanvas` JS Canvas worker (`--permission` flag)

## Build and run

From `macos/`, build, sign into `~/Applications/adk-computer-use.app`, and launch in one command:

```bash
./build-app.sh
```

The script installs the Go server binary at `~/.local/share/adk-computer-use/adk-computer-use-server` and the `adk-computer-use` CLI wrapper at `~/.local/bin/adk-computer-use` (plus a symlink in `/opt/homebrew/bin` or `/usr/local/bin` when writable). Pass `--test` (or set `ADK_COMPUTER_USE_RUN_SWIFT_TESTS=1`) to run the Swift regression tests before packaging the app. In default standalone mode, the app launches its own local server on a free loopback port.

Common examples:

```bash
# Connect to an existing server (default fallback: http://127.0.0.1:4848)
./build-app.sh --server http://127.0.0.1:4848

# Show the 6-digit pairing sheet on startup
./build-app.sh --pair

# Build and sign the .app bundle without launching
./build-app.sh --build-only

# Run a debug build in the foreground with console logs
./build-app.sh --debug --foreground
```

### Build and launch flags

`build-app.sh` handles build flags directly and forwards unknown flags (such as `--server`, `--pair`, and `--permissions`) to `AdkComputerUseMac`. Code: `macos/build-app.sh`, `macos/Sources/AdkComputerUseMac/AppDelegate.swift`.

| Flag | What it does |
|---|---|
| `--build-only` | Build and sign the `.app` bundle without launching it. |
| `--debug` | Build the Swift app with the debug configuration (default). |
| `--release` | Build the Swift app with the release configuration. |
| `--test` | Run the Swift regression tests before packaging the app (opt-in; also enabled by `ADK_COMPUTER_USE_RUN_SWIFT_TESTS=1`). |
| `--foreground` | Launch `AdkComputerUseMac` directly in the terminal instead of using `open`. |
| `--force` | Rebuild and re-sign the `.app` bundle even when the Swift sources hash matches. |
| `--logs`, `--dev` | Turn on session flight recording and stream `~/.local/share/adk-computer-use/server.log`. |
| `--record`, `--record-session` | Turn on session flight recording under `~/.local/share/adk-computer-use/recordings`. |
| `--quiet` | Suppress `swift build`, `swift test`, and `codesign` output unless a step fails (default). |
| `--verbose` | Print full `swift build`, `swift test`, and `codesign` output. |
| `--no-codesign` | Skip `codesign` and keep linker-signed binaries (same as `ADK_COMPUTER_USE_SKIP_CODESIGN=1`). |
| `--server-bin PATH` | Install a prebuilt Go server binary from `PATH` instead of running `go build`. |
| `--server URL` | Connect to an external server (non-loopback URLs require `https`). |
| `--pair` | Force the 6-digit pairing sheet on startup. |
| `--permissions` | Open the permissions setup window on startup. |

## Permissions

On first launch, the app walks through four setup steps and polls their status every `1.5 s`. Code: `macos/Sources/AdkComputerUseMac/PermissionsManager.swift`.

1. **Screen Recording**: lets the app view your displays and verify UI targets before acting. Checked with `CGPreflightScreenCaptureAccess` and verified with a `320x240` `SCScreenshotManager` capture. After toggling Screen Recording ON for the first time, macOS requires relaunching the app (click **Relaunch** in the setup window).
2. **Accessibility**: lets the app move the cursor, click, type, and listen for emergency stops. Checked with `AXIsProcessTrusted()`, with a "Reveal App in Finder" button so you can drag `adk-computer-use.app` into System Settings.
3. **Microphone**: lets you speak to the agent. `AVAudioEngine` enables hardware acoustic echo cancellation (`setVoiceProcessingEnabled(true)`) by default; set `ADK_COMPUTER_USE_VOICE_PROCESSING=0` to disable it.
4. **Global Shortcut**: lets you press `Option+Space` to show or hide the HUD. Registered through Carbon `RegisterEventHotKey`, so it works even while macOS Secure Event Input is active.

## Keep permissions across rebuilds

`build-app.sh` keeps Screen Recording and Accessibility grants stable across rebuilds in two ways:

- **Server updates skip `.app` re-signing**: the Go server lives outside the bundle at `~/.local/share/adk-computer-use/adk-computer-use-server`, and the Swift source hash lives at `~/.local/share/adk-computer-use/app-sources.sha256`. When only Go or Web UI files change, `build-app.sh` leaves `adk-computer-use.app` untouched.
- **Stable signing identity**: when the Swift sources change, `build-app.sh` picks a signing identity in order: `ADK_COMPUTER_USE_CODESIGN_IDENTITY`, an existing `Apple Development:` or `Developer ID Application:` identity in your Keychain, a reusable self-signed certificate named `adk-computer-use-local` created in your login Keychain, or ad-hoc (`-`) if `openssl` or `security` is unavailable. If `/usr/bin/codesign` is blocked by endpoint policy (unless `ADK_COMPUTER_USE_CODESIGN_IDENTITY` is explicitly set) or `--no-codesign` is passed, `build-app.sh` warns and continues with linker-signed binaries (macOS permissions may need re-granting after Swift rebuilds).

To force a specific Apple Development or self-signed identity:

```bash
ADK_COMPUTER_USE_CODESIGN_IDENTITY="Apple Development: Your Name (TEAMID)" ./build-app.sh
```

## Stopping the agent and what it refuses to touch

- **Emergency stop**: press `Esc` twice within `1.0 s` while the HUD composer is unfocused. The app clears its local action queue, mutes the mic, and sends `emergency_stop`.
- **Automatic yield**: moving the physical mouse beyond the active pointer tolerance (`28 px` in the default `standard` mode, `5 px` in `sensitive`, `36 px` step or `64 px` total drift in `controller`) or pressing a key outside ADK Computer Use windows pauses the agent at once. It resumes after `1.5 s` of user idle. Code: `macos/Sources/AdkComputerUseMac/SafetyMonitor.swift`.
- **Protected targets**: the app refuses clicks inside ADK Computer Use windows, typing into `AXSecureTextField` password fields, input during macOS Secure Event Input (`IsSecureEventInputEnabled()`), actions on locked screens, password managers (such as Apple Passwords, Keychain Access, 1Password, and Bitwarden), and System Settings privacy panes. Code: `macos/Sources/AdkComputerUseMac/InputInjector.swift`.
- **Stale-target check**: at commit time, the app can verify the target with a 64-bit dHash crop (`captureCropDHash`) and abort if the pixels changed.
- **Physical confirmation**: when a safety gate is active, `HudPanel` (`KeyablePanel`) tracks `confirmRect` and sends `confirm_respond` with `physical: true` only when backed by an untagged physical `leftMouseDown` (inside `confirmRect` or the HUD panel) within `1.5 s`. Code: `macos/Sources/AdkComputerUseMac/HudPanel.swift`.

## How the app talks to the server

| Endpoint or surface | Role | Format, limits, and auth |
|---|---|---|
| `POST /api/pair/start` | Start 6-digit pairing with an external server. | Returns a pairing ID and code. |
| `GET /api/pair/poll/{id}` (fallback `GET /api/pair/status?pair_id=...`) | Poll pairing approval. | Stores `(host_id, secret)` in macOS Keychain under service `com.google.adk.computer-use.mac`. WebSocket challenges use HMAC-SHA256 over `host_id:challenge`. |
| `ws://<server>/host` | Control JSON messages and bidirectional audio. | Outgoing audio: `0x01` + `640`-byte (`20 ms`) `16 kHz` `s16le` mono PCM (`50` packets/s). Incoming audio: `24 kHz` `s16le` mono PCM (optional `0x01`/`0x02` tag byte stripped). Carries `frame_meta` JSON paired with `/frames`. |
| `ws://<server>/frames` | Binary JPEG screen stream with drop-oldest backpressure. | 17-byte big-endian header `[0x03][frameId:4B][width:2B][height:2B][dHash:8B]` + JPEG when `/frames` `auth_ok` advertises `"frame_hash": true`, falling back to 9-byte `[0x02][frameId:4B][width:2B][height:2B]` + JPEG (server also accepts `0x02` + raw JPEG). Width `<= 1280 px`; encoder targets `<= 80 KB` remote or `<= 300 KB` loopback (`460 KB` loopback hard cap; server `MaxJPEGFrameBytes` is `256 KB`, WebSocket read limit `512 KB` pre-auth and `24 MB` post-auth). Idle capture defaults to `5 fps` (`ADK_COMPUTER_USE_IDLE_FPS`, clamped `1..30`) with diff-gated steady-state emission `<= 1 fps` (`0.25 s` on non-churning UI shifts); burst raises `SCStream` up to `30 fps` default (`ADK_COMPUTER_USE_BURST_FPS`, clamped `1..30`). |
| `<server>/computer-use.html#/hud` | Floating pill and Window Mode WebView. | Hosted in `HudPanel` (`KeyablePanel: NSPanel`), restricted to the server origin and `/computer-use.html`. |
| `<server>/computer-use.html#/overlay` | Full-screen transparent annotation WebView. | One borderless `.nonactivatingPanel` window per display (`NSScreenNumber` <-> `SCDisplay.displayID`) at `.floating` level (above normal app windows and strictly below macOS TCC `modalPanel` prompts, menus, and Dock so WindowServer anti-clickjacking never blocks Allow/Don't Allow), ordered out when idle. |

Two host-side rules keep overlays and synthetic input safe:

- **Synthetic event tagging**: `InputInjector` creates events with `CGEventSource(.privateState)` (`localEventsSuppressionInterval = 0`) and stamps `eventSourceUserData = 0x41444B43` (`"ADKC"`). `SafetyMonitor` ignores events carrying that tag so synthetic pointer motion never triggers user yield.
- **Fail-safe overlay click-through**: `OverlayManager` keeps `ignoresMouseEvents = true` by default. It flips to `false` only when the physical cursor is inside a validated `hitRect`, no synthetic burst is running, the cursor is outside interactive ADK Computer Use windows, and the overlay heartbeat is under `3.0 s` old (`heartbeatFreshnessSeconds`). Code: `macos/Sources/AdkComputerUseMac/OverlayManager.swift`, `macos/Sources/AdkComputerUseMac/HostClient.swift`.
