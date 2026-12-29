#!/usr/bin/env bash
# Copyright 2026 Google LLC
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# Builds and installs standalone adk-computer-use.app to ~/Applications/adk-computer-use.app,
# installs the Go server binary outside the app bundle at
# ~/.local/share/adk-computer-use/adk-computer-use-server, and installs the `adk-computer-use` CLI
# wrapper at ~/.local/bin/adk-computer-use (plus a symlink in /opt/homebrew/bin or
# /usr/local/bin if writable).
#
# If ~/Applications/adk-computer-use.app already exists and the sha256 hash of
# Sources/ + Package.swift + Resources/Info.plist + Resources/AppIcon.png +
# Resources/ADKLogo.png + build config + codesign identity matches
# ~/.local/share/adk-computer-use/app-sources.sha256 (stored OUTSIDE the signed .app
# bundle so macOS code sealing is never invalidated), rebuilding and re-signing
# adk-computer-use.app is skipped so TCC permissions (Screen Recording, Accessibility)
# are preserved across Go / Web UI updates.
#
# Usage:
#   ./build-app.sh [--build-only] [--debug] [--release] [--test] [--foreground] [--force]
#                  [--dev] [--logs] [--record] [--quiet] [--verbose] [--no-codesign]
#                  [--server-bin PATH] [--server URL] [--pair] [--permissions]
set -euo pipefail

if [[ "$(uname -s)" != "Darwin" ]]; then
  echo "build-app.sh: this script only runs on macOS (Darwin); current OS is $(uname -s)." >&2
  exit 1
fi

pkg_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
config="debug"
swift_cache="${ADK_COMPUTER_USE_SWIFT_CACHE:-$HOME/.cache/adk-computer-use-swift-build}"
build_only=0
foreground=0
force_rebuild=0
stream_logs=0
record_session=0
run_swift_tests="${ADK_COMPUTER_USE_RUN_SWIFT_TESTS:-0}"
skip_codesign=0
if [[ "${ADK_COMPUTER_USE_SKIP_CODESIGN:-0}" == "1" ]]; then
  skip_codesign=1
fi
quiet=1
server_bin_arg=""
app_args=()

while [[ $# -gt 0 ]]; do
  case "$1" in
    --build-only)
      build_only=1
      shift
      ;;
    --debug)
      config="debug"
      shift
      ;;
    --release)
      config="release"
      shift
      ;;
    --foreground)
      foreground=1
      shift
      ;;
    --force)
      force_rebuild=1
      shift
      ;;
    --dev|--logs)
      stream_logs=1
      record_session=1
      shift
      ;;
    --record|--record-session)
      record_session=1
      shift
      ;;
    --test)
      run_swift_tests=1
      shift
      ;;
    --quiet)
      quiet=1
      shift
      ;;
    --verbose)
      quiet=0
      shift
      ;;
    --no-codesign)
      skip_codesign=1
      shift
      ;;
    --server-bin)
      if [[ $# -lt 2 ]]; then
        echo "build-app.sh: --server-bin requires a path argument" >&2
        exit 1
      fi
      server_bin_arg="$2"
      shift 2
      ;;
    --server-bin=*)
      server_bin_arg="${1#--server-bin=}"
      shift
      ;;
    *)
      app_args+=("$1")
      shift
      ;;
  esac
done

ensure_local_codesign_identity() {
  local cert_name="adk-computer-use-local"
  local keychain="$HOME/Library/Keychains/login.keychain-db"
  [[ -f "$keychain" ]] || keychain="$HOME/Library/Keychains/login.keychain"

  # Reuse existing local cert if already imported (self-signed certs show up
  # without -v, and satisfy TCC designated requirements across rebuilds).
  if security find-identity -p codesigning "$keychain" 2>/dev/null | grep -Fq "\"$cert_name\""; then
    printf '%s\n' "$cert_name"
    return 0
  fi

  if ! command -v openssl >/dev/null 2>&1 || ! command -v security >/dev/null 2>&1; then
    return 1
  fi

  local tmp_dir
  tmp_dir="$(mktemp -d)"
  local cfg="$tmp_dir/cert.cfg"
  local key="$tmp_dir/key.pem"
  local crt="$tmp_dir/crt.pem"
  local p12="$tmp_dir/cert.p12"
  local p12_pass="adk-computer-use-local"

  cat >"$cfg" <<'EOF'
[req]
distinguished_name = dn
x509_extensions = codesign
prompt = no

[dn]
CN = adk-computer-use-local

[codesign]
keyUsage = digitalSignature
extendedKeyUsage = codeSigning
basicConstraints = critical,CA:false
EOF

  if openssl req -x509 -newkey rsa:2048 -nodes -days 3650 \
      -keyout "$key" -out "$crt" -config "$cfg" >/dev/null 2>&1 \
    && ADK_CU_P12_PASS="$p12_pass" openssl pkcs12 -export -legacy -inkey "$key" -in "$crt" \
      -out "$p12" -passout env:ADK_CU_P12_PASS >/dev/null 2>&1 \
    && security import "$p12" -k "$keychain" -P "$p12_pass" \
      -T /usr/bin/codesign -T /usr/bin/security >/dev/null 2>&1; then
    rm -rf "$tmp_dir"
    echo "Created reusable local signing cert '$cert_name' (preserves macOS permissions across updates)." >&2
    printf '%s\n' "$cert_name"
    return 0
  fi

  # Retry pkcs12 without -legacy for LibreSSL / older OpenSSL on macOS.
  if ADK_CU_P12_PASS="$p12_pass" openssl pkcs12 -export -inkey "$key" -in "$crt" \
      -out "$p12" -passout env:ADK_CU_P12_PASS >/dev/null 2>&1 \
    && security import "$p12" -k "$keychain" -P "$p12_pass" \
      -T /usr/bin/codesign -T /usr/bin/security >/dev/null 2>&1; then
    rm -rf "$tmp_dir"
    echo "Created reusable local signing cert '$cert_name' (preserves macOS permissions across updates)." >&2
    printf '%s\n' "$cert_name"
    return 0
  fi

  rm -rf "$tmp_dir"
  return 1
}

resolve_codesign_identity() {
  if [[ -n "${ADK_COMPUTER_USE_CODESIGN_IDENTITY:-}" ]]; then
    printf '%s\n' "$ADK_COMPUTER_USE_CODESIGN_IDENTITY"
    return 0
  fi
  local detected=""
  if command -v security >/dev/null 2>&1; then
    detected="$(security find-identity -v -p codesigning 2>/dev/null \
      | awk -F'"' '/Apple Development:|Developer ID Application:/ {print $2; exit}')"
  fi
  if [[ -n "$detected" ]]; then
    printf '%s\n' "$detected"
    return 0
  fi
  if detected="$(ensure_local_codesign_identity)"; then
    printf '%s\n' "$detected"
    return 0
  fi
  echo "build-app.sh: warning: falling back to ad-hoc code signing ('-'); macOS Screen Recording and Accessibility grants may need to be re-granted after Swift rebuilds." >&2
  printf '%s\n' "-"
}

resolve_codesign_cert_sha1() {
  local id="$1"
  local sha1=""
  if [[ -z "$id" || "$id" == "-" ]]; then
    return 1
  fi
  if [[ "$id" =~ ^[0-9A-Fa-f]{40}$ ]]; then
    printf '%s\n' "$id" | tr '[:lower:]' '[:upper:]'
    return 0
  fi
  if command -v security >/dev/null 2>&1; then
    # Prefer valid identities first so renewed Apple certs never resolve to an expired one.
    sha1="$({ security find-identity -v -p codesigning 2>/dev/null \
      | awk -F'"' -v target="$id" '$2 == target { print $1; exit }' \
      | grep -Eo '[0-9A-Fa-f]{40}' | head -n 1; } || true)"
    # Fallback without -v for locally generated self-signed certs.
    if [[ -z "$sha1" ]]; then
      sha1="$({ security find-identity -p codesigning 2>/dev/null \
        | awk -F'"' -v target="$id" '$2 == target { print $1; exit }' \
        | grep -Eo '[0-9A-Fa-f]{40}' | head -n 1; } || true)"
    fi
    # Fallback to PEM certificate lookup + OpenSSL SHA-1 fingerprint.
    if [[ -z "$sha1" ]] && command -v openssl >/dev/null 2>&1; then
      sha1="$({ security find-certificate -c "$id" -p 2>/dev/null \
        | openssl x509 -noout -fingerprint -sha1 2>/dev/null \
        | sed 's/^.*=//; s/://g' \
        | grep -Eo '^[0-9A-Fa-f]{40}$' | head -n 1; } || true)"
    fi
  fi
  if [[ "$sha1" =~ ^[0-9A-Fa-f]{40}$ ]]; then
    printf '%s\n' "$sha1" | tr '[:lower:]' '[:upper:]'
    return 0
  fi
  return 1
}

compute_sources_sha256() {
  (
    cd "$pkg_dir"
    {
      printf 'config=%s\nidentity=%s\ncert_sha1=%s\n' "$config" "$identity" "$cert_sha1"
      {
        find Sources -type f | LC_ALL=C sort
        printf '%s\n' "Package.swift"
        printf '%s\n' "Resources/Info.plist"
        if [[ -f "Resources/AdkComputerUseMac.entitlements" ]]; then
          printf '%s\n' "Resources/AdkComputerUseMac.entitlements"
        fi
        if [[ -f "Resources/AppIcon.png" ]]; then
          printf '%s\n' "Resources/AppIcon.png"
        fi
        if [[ -f "Resources/ADKLogo.png" ]]; then
          printf '%s\n' "Resources/ADKLogo.png"
        fi
      } | while IFS= read -r rel_path; do
        shasum -a 256 "$rel_path"
      done
    } | shasum -a 256 | awk '{print $1}'
  )
}

build_icns_from_png() {
  local src_png="$1"
  local dest_icns="$2"
  local tmp_root iconset_dir

  if ! command -v sips >/dev/null 2>&1 || ! command -v iconutil >/dev/null 2>&1; then
    echo "build-app.sh: warning: sips/iconutil not found; skipping AppIcon.icns generation." >&2
    return 0
  fi

  tmp_root="$(mktemp -d "${TMPDIR:-/tmp}/adk-computer-use-icon.XXXXXX")"
  iconset_dir="$tmp_root/AppIcon.iconset"
  mkdir -p "$iconset_dir"

  local spec size name
  for spec in \
    "16:icon_16x16.png" \
    "32:icon_16x16@2x.png" \
    "32:icon_32x32.png" \
    "64:icon_32x32@2x.png" \
    "128:icon_128x128.png" \
    "256:icon_128x128@2x.png" \
    "256:icon_256x256.png" \
    "512:icon_256x256@2x.png" \
    "512:icon_512x512.png" \
    "1024:icon_512x512@2x.png"
  do
    size="${spec%%:*}"
    name="${spec#*:}"
    sips -z "$size" "$size" "$src_png" --out "$iconset_dir/$name" >/dev/null 2>&1
  done

  iconutil -c icns "$iconset_dir" -o "$dest_icns"
  rm -rf "$tmp_root"
}

resolve_server_binary() {
  if [[ -n "$server_bin_arg" ]]; then
    if [[ ! -x "$server_bin_arg" ]]; then
      echo "build-app.sh: --server-bin is not executable: $server_bin_arg" >&2
      exit 1
    fi
    printf '%s\n' "$server_bin_arg"
    return 0
  fi

  local machine go_arch
  machine="$(uname -m)"
  case "$machine" in
    arm64) go_arch="arm64" ;;
    x86_64) go_arch="amd64" ;;
    *) go_arch="$machine" ;;
  esac

  local candidate
  for candidate in \
    "$pkg_dir/../bin/adk-computer-use-darwin-$go_arch"
  do
    if [[ -x "$candidate" ]]; then
      printf '%s\n' "$candidate"
      return 0
    fi
  done
  return 1
}

install_cli_wrapper() {
  local wrapper_path="$1"
  local tmp_wrapper="${wrapper_path}.tmp.$$"

  rm -f "$wrapper_path"
  cat >"$tmp_wrapper" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail

app_bundle="${ADK_COMPUTER_USE_APP_DIR:-$HOME/Applications}/adk-computer-use.app"
server_dir="${ADK_COMPUTER_USE_SERVER_DIR:-$HOME/.local/share/adk-computer-use}"
server_bin="$server_dir/adk-computer-use-server"

if [[ $# -eq 0 ]]; then
  if [[ ! -d "$app_bundle" ]]; then
    echo "adk-computer-use: app bundle not found at $app_bundle" >&2
    exit 1
  fi
  open_cmd=(open)
  # Only pass non-secret backend/Vertex/GCP vars on `open --env` argv (API keys are read
  # from ~/.config/adk-computer-use/api_key or Keychain, never exposed in process argv).
  for env_var in \
    ADK_COMPUTER_USE_BACKEND \
    GOOGLE_GENAI_USE_VERTEXAI \
    ADK_COMPUTER_USE_PROJECT \
    GOOGLE_CLOUD_PROJECT \
    GOOGLE_APPLICATION_CREDENTIALS \
    ADK_COMPUTER_USE_LOCATION \
    ADK_COMPUTER_USE_PLANNER_LOCATION \
    ADK_COMPUTER_USE_DECISIONS_LOCATION; do
    if [[ -n "${!env_var:-}" ]]; then
      open_cmd+=(--env "${env_var}=${!env_var}")
    fi
  done
  exec "${open_cmd[@]}" "$app_bundle"
fi

case "$1" in
  update)
    cat >&2 <<'UPDATE_MSG'
adk-computer-use: self-update is disabled for source builds.
To update, pull the latest changes in your checkout and rebuild:
  git pull && make build-web && ./macos/build-app.sh
UPDATE_MSG
    exit 1
    ;;
  *)
    if [[ ! -x "$server_bin" ]]; then
      echo "adk-computer-use: server binary not found at $server_bin" >&2
      exit 1
    fi
    exec "$server_bin" "$@"
    ;;
esac
EOF

  chmod 0755 "$tmp_wrapper"
  mv -f "$tmp_wrapper" "$wrapper_path"

  # Only touch global PATH symlinks when using the default bin dir so custom
  # ADK_COMPUTER_USE_BIN_DIR overrides (e.g. staging/smoke dirs) never clobber them.
  if [[ -z "${ADK_COMPUTER_USE_BIN_DIR:-}" ]]; then
    local global_dir
    for global_dir in "/opt/homebrew/bin" "/usr/local/bin"; do
      if [[ "$global_dir" != "$(dirname "$wrapper_path")" && -d "$global_dir" && -w "$global_dir" ]]; then
        ln -sfn "$wrapper_path" "$global_dir/adk-computer-use"
        break
      fi
    done
  fi
}

probe_codesign() {
  if ! command -v codesign >/dev/null 2>&1; then
    if [[ -n "${ADK_COMPUTER_USE_CODESIGN_IDENTITY:-}" ]]; then
      echo "build-app.sh: codesign not found (required by ADK_COMPUTER_USE_CODESIGN_IDENTITY)." >&2
      exit 1
    fi
    echo "build-app.sh: warning: codesign not found; continuing with linker-signed binaries (macOS permissions may need re-granting after Swift rebuilds)." >&2
    skip_codesign=1
    return 0
  fi

  local out="" rc=0
  out="$(codesign 2>&1)" || rc=$?
  # Endpoint security policies (e.g. Santa) deny execve with EACCES/EPERM (bash exit 126).
  if [[ "$rc" -eq 126 || "$out" == *"Operation not permitted"* || "$out" == *"Permission denied"* ]]; then
    if [[ -n "${ADK_COMPUTER_USE_CODESIGN_IDENTITY:-}" ]]; then
      echo "build-app.sh: codesign is blocked by system policy (required by ADK_COMPUTER_USE_CODESIGN_IDENTITY):" >&2
      printf '%s\n' "$out" >&2
      exit 1
    fi
    echo "build-app.sh: warning: codesign is blocked by system policy; continuing with linker-signed binaries (macOS permissions may need re-granting after Swift rebuilds)." >&2
    skip_codesign=1
  fi
}

run_codesign() {
  if [[ "$skip_codesign" -eq 1 ]]; then
    return 0
  fi
  local out="" rc=0
  out="$(codesign "$@" 2>&1)" || rc=$?
  if [[ "$rc" -ne 0 ]]; then
    if [[ -z "${ADK_COMPUTER_USE_CODESIGN_IDENTITY:-}" && ( "$rc" -eq 126 || "$out" == *"Operation not permitted"* || "$out" == *"Permission denied"* ) ]]; then
      echo "build-app.sh: warning: codesign is blocked by system policy; continuing with linker-signed binaries." >&2
      skip_codesign=1
      return 0
    fi
    echo "build-app.sh: codesign failed:" >&2
    printf '%s\n' "$out" >&2
    return 1
  fi
}

quit_running_app() {
  if ! pgrep -x AdkComputerUseMac >/dev/null 2>&1; then
    return 0
  fi
  if command -v osascript >/dev/null 2>&1; then
    osascript -e 'if application id "com.google.adk.computer-use.mac" is running then tell application id "com.google.adk.computer-use.mac" to quit' >/dev/null 2>&1 || true
  fi
  local waited=0
  while pgrep -x AdkComputerUseMac >/dev/null 2>&1 && [[ "$waited" -lt 20 ]]; do
    sleep 0.1
    waited=$((waited + 1))
  done
  if pgrep -x AdkComputerUseMac >/dev/null 2>&1; then
    pkill -x AdkComputerUseMac >/dev/null 2>&1 || true
    sleep 0.2
  fi
}

persist_shell_api_key_if_needed() {
  # Do not persist a shell API key when Vertex AI is explicitly configured.
  local backend_mode=""
  if [[ -n "${ADK_COMPUTER_USE_BACKEND:-}" ]]; then
    backend_mode="$(printf '%s' "$ADK_COMPUTER_USE_BACKEND" | tr '[:upper:]' '[:lower:]' | sed -e 's/^[[:space:]]*//' -e 's/[[:space:]]*$//')"
  fi
  if [[ "$backend_mode" == "vertex" || -n "${ADK_COMPUTER_USE_PROJECT:-}" ]]; then
    return 0
  fi
  local use_vertex=""
  if [[ -n "${GOOGLE_GENAI_USE_VERTEXAI:-}" ]]; then
    use_vertex="$(printf '%s' "$GOOGLE_GENAI_USE_VERTEXAI" | tr '[:upper:]' '[:lower:]' | sed -e 's/^[[:space:]]*//' -e 's/[[:space:]]*$//')"
  fi
  case "$use_vertex" in
    1|true|yes|on) return 0 ;;
  esac

  local key_val=""
  if [[ -n "${GEMINI_API_KEY:-}" ]]; then
    key_val="$GEMINI_API_KEY"
  elif [[ -n "${GOOGLE_API_KEY:-}" ]]; then
    key_val="$GOOGLE_API_KEY"
  else
    return 0
  fi

  key_val="$(printf '%s' "$key_val" | tr -d '\r\n' | sed -e 's/^[[:space:]]*//' -e 's/[[:space:]]*$//')"
  if [[ -z "$key_val" ]]; then
    return 0
  fi

  local cfg_dir="$HOME/.config/adk-computer-use"
  local key_file="$cfg_dir/api_key"

  # Refuse symlinked config dir or api_key file (and any non-regular target).
  if [[ -L "$cfg_dir" || -L "$key_file" ]]; then
    return 0
  fi
  if [[ -e "$key_file" && ! -f "$key_file" ]]; then
    return 0
  fi

  if [[ -f "$key_file" ]]; then
    local existing_nonempty=""
    existing_nonempty="$(tr -d '[:space:]' <"$key_file" 2>/dev/null || true)"
    if [[ -n "$existing_nonempty" ]]; then
      return 0
    fi
  fi

  (
    umask 077
    mkdir -p "$cfg_dir"
    chmod 0700 "$cfg_dir"
    tmp_key="$(mktemp "$cfg_dir/.api_key.tmp.XXXXXX")"
    trap 'rm -f "$tmp_key"' EXIT
    chmod 0600 "$tmp_key"
    printf '%s\n' "$key_val" >"$tmp_key"
    mv -f "$tmp_key" "$key_file"
    trap - EXIT
  )
  echo "Saved GEMINI_API_KEY to ~/.config/adk-computer-use/api_key (0600) for adk-computer-use.app" >&2
}

check_node_runtime() {
  if command -v node >/dev/null 2>&1; then
    return 0
  fi
  local candidate_dir
  for candidate_dir in \
    "/opt/homebrew/bin" \
    "/usr/local/bin" \
    "$HOME/.local/bin" \
    "$HOME/.volta/bin" \
    "$HOME/.fnm/current/bin" \
    "$HOME/.local/share/mise/shims" \
    "$HOME/.asdf/shims"; do
    if [[ -x "$candidate_dir/node" ]]; then
      return 0
    fi
  done
  local nvm_node
  for nvm_node in "$HOME"/.nvm/versions/node/*/bin/node; do
    if [[ -x "$nvm_node" ]]; then
      return 0
    fi
  done
  echo "build-app.sh: warning: Node.js ('node') was not found in PATH or standard/version-manager paths. Install Node.js 22.13+ (e.g. 'brew install node') so the JS Canvas runtime can execute desktop actions." >&2
  return 0
}

persist_shell_api_key_if_needed
check_node_runtime

if [[ "$skip_codesign" -eq 0 ]]; then
  probe_codesign
fi

identity="none"
cert_sha1=""
sign_identity=""
if [[ "$skip_codesign" -eq 0 ]]; then
  identity="$(resolve_codesign_identity)"
  if [[ "$identity" != "-" ]]; then
    cert_sha1="$(resolve_codesign_cert_sha1 "$identity" || true)"
    if [[ -z "$cert_sha1" ]]; then
      echo "build-app.sh: failed to resolve SHA-1 fingerprint for signing identity '$identity'." >&2
      exit 1
    fi
  fi
  sign_identity="${cert_sha1:-$identity}"
fi

# 1. Determine whether adk-computer-use.app needs a Swift rebuild up front so
#    Go server compilation and Swift app compilation can run in parallel.
#    The hash lives OUTSIDE adk-computer-use.app so macOS code sealing is never broken.
server_dir="${ADK_COMPUTER_USE_SERVER_DIR:-$HOME/.local/share/adk-computer-use}"
server_dest="$server_dir/adk-computer-use-server"
server_tmp="$server_dest.tmp.$$"
mkdir -p "$server_dir"

app_dir="${ADK_COMPUTER_USE_APP_DIR:-$HOME/Applications}"
mkdir -p "$app_dir"
app_bundle="$app_dir/adk-computer-use.app"
hash_file="$server_dir/app-sources.sha256"
sources_hash="$(compute_sources_sha256)"

existing_hash=""
if [[ -f "$hash_file" ]]; then
  existing_hash="$(tr -d '[:space:]' <"$hash_file")"
fi

need_swift_build=1
if [[ "$force_rebuild" -eq 0 && -d "$app_bundle" && -x "$app_bundle/Contents/MacOS/AdkComputerUseMac" && ! -e "$app_bundle/.sources.sha256" && "$existing_hash" == "$sources_hash" ]]; then
  need_swift_build=0
fi

swift_pid=""
build_log=""
cleanup_tmp() {
  if [[ -n "$swift_pid" ]]; then
    kill "$swift_pid" 2>/dev/null || true
    wait "$swift_pid" 2>/dev/null || true
  fi
  rm -f "$server_tmp" "$server_dest.tmp"
  if [[ -n "$build_log" && -f "$build_log" ]]; then
    rm -f "$build_log"
  fi
}
trap cleanup_tmp EXIT

# Start Swift build in the background while Go downloads/compiles the server.
if [[ "$need_swift_build" -eq 1 ]]; then
  if ! swift --version >/dev/null 2>&1; then
    echo "build-app.sh: swift toolchain not found. Install Xcode Command Line Tools (xcode-select --install)." >&2
    exit 1
  fi
  ncpu="$(sysctl -n hw.ncpu 2>/dev/null || echo 4)"
  mkdir -p "$swift_cache"
  if [[ "$quiet" -eq 1 ]]; then
    build_log="$(mktemp "${TMPDIR:-/tmp}/adk-computer-use-swift-build.log.XXXXXX")"
    echo "Building adk-computer-use.app ($config) and adk-computer-use-server in parallel..." >&2
    swift build --package-path "$pkg_dir" --scratch-path "$swift_cache" -c "$config" -j "$ncpu" >"$build_log" 2>&1 &
    swift_pid=$!
  fi
fi

# 2. Install or update the Go server binary OUTSIDE adk-computer-use.app so server and
#    embedded Web UI updates never modify adk-computer-use.app's code signature.
if server_src="$(resolve_server_binary)"; then
  echo "Installing adk-computer-use-server from $server_src -> $server_dest" >&2
  cp "$server_src" "$server_tmp"
  chmod 0755 "$server_tmp"
  run_codesign --force --sign "$sign_identity" "$server_tmp"
  mv -f "$server_tmp" "$server_dest"
elif command -v go >/dev/null 2>&1 && [[ -f "$pkg_dir/../go.mod" ]]; then
  echo "Building adk-computer-use-server with Go -> $server_dest" >&2
  (cd "$pkg_dir/.." && CGO_ENABLED=0 go build -o "$server_tmp" ./cmd/adk-computer-use)
  chmod 0755 "$server_tmp"
  run_codesign --force --sign "$sign_identity" "$server_tmp"
  mv -f "$server_tmp" "$server_dest"
elif [[ -x "$server_dest" ]]; then
  echo "Keeping existing $server_dest (no newer server binary found)" >&2
else
  echo "build-app.sh: Go server binary not found. Pass --server-bin PATH or build ../bin/adk-computer-use-darwin-$(uname -m)." >&2
  exit 1
fi

# Install smart `adk-computer-use` bash wrapper (no args -> open app; `update` -> rebuild guidance; else -> server CLI).
cli_bin_dir="${ADK_COMPUTER_USE_BIN_DIR:-$HOME/.local/bin}"
mkdir -p "$cli_bin_dir"
install_cli_wrapper "$cli_bin_dir/adk-computer-use"

# 3. Finish & sign ~/Applications/adk-computer-use.app.
if [[ "$need_swift_build" -eq 0 ]]; then
  echo "adk-computer-use.app is up to date; skipping rebuild to preserve macOS permissions." >&2
else
  if [[ "$quiet" -eq 1 ]]; then
    if ! wait "$swift_pid"; then
      swift_pid=""
      echo "build-app.sh: Swift build failed (see $build_log):" >&2
      cat "$build_log" >&2
      build_log=""
      exit 1
    fi
    swift_pid=""
    rm -f "$build_log"
    build_log=""
  else
    echo "Building adk-computer-use.app ($config)..." >&2
    swift build --package-path "$pkg_dir" --scratch-path "$swift_cache" -c "$config" -j "$ncpu"
  fi

  # Optional Swift regression tests (pass --test or ADK_COMPUTER_USE_RUN_SWIFT_TESTS=1).
  if [[ "$run_swift_tests" == "1" && "${ADK_COMPUTER_USE_SKIP_SWIFT_TEST:-0}" != "1" ]]; then
    test_log="$(mktemp "${TMPDIR:-/tmp}/adk-computer-use-swift-test.log.XXXXXX")"
    swift_test_cmd=(
      swift test
      --enable-swift-testing
      --disable-xctest
    )
    dev_dir="$(xcode-select -p 2>/dev/null || true)"
    for fw_dir in \
      "${dev_dir:+$dev_dir/Platforms/MacOSX.platform/Developer/Library/Frameworks}" \
      "${dev_dir:+$dev_dir/Library/Developer/Frameworks}" \
      "/Library/Developer/CommandLineTools/Library/Developer/Frameworks"; do
      if [[ -n "$fw_dir" && -d "$fw_dir/Testing.framework" ]]; then
        swift_test_cmd+=(-Xswiftc -F -Xswiftc "$fw_dir")
        break
      fi
    done
    swift_test_cmd+=(
      --package-path "$pkg_dir"
      --scratch-path "$swift_cache"
    )
    if [[ "$quiet" -eq 1 ]]; then
      echo "Running macOS Swift regression tests..." >&2
      if ! "${swift_test_cmd[@]}" >"$test_log" 2>&1; then
        echo "build-app.sh: Swift regression tests FAILED (see $test_log):" >&2
        cat "$test_log" >&2
        exit 1
      fi
      rm -f "$test_log"
    else
      rm -f "$test_log"
      echo "Running macOS Swift regression tests..." >&2
      "${swift_test_cmd[@]}"
    fi
  fi

  bin_dir="$(swift build --package-path "$pkg_dir" --scratch-path "$swift_cache" -c "$config" --show-bin-path)"
  binary="$bin_dir/AdkComputerUseMac"
  if [[ ! -x "$binary" ]]; then
    echo "build-app.sh: built binary not found at $binary" >&2
    exit 1
  fi

  rm -rf "$app_bundle"
  mkdir -p "$app_bundle/Contents/MacOS" "$app_bundle/Contents/Resources"
  cp "$binary" "$app_bundle/Contents/MacOS/AdkComputerUseMac"
  cp "$pkg_dir/Resources/Info.plist" "$app_bundle/Contents/Info.plist"
  if [[ -f "$pkg_dir/Resources/AppIcon.png" ]]; then
    build_icns_from_png "$pkg_dir/Resources/AppIcon.png" "$app_bundle/Contents/Resources/AppIcon.icns"
  fi
  if [[ -f "$pkg_dir/Resources/ADKLogo.png" ]]; then
    cp "$pkg_dir/Resources/ADKLogo.png" "$app_bundle/Contents/Resources/ADKLogo.png"
  fi
  printf 'APPL????' >"$app_bundle/Contents/PkgInfo"

  if [[ "$skip_codesign" -eq 1 ]]; then
    echo "Skipping codesign for $app_bundle (using linker-signed binary)." >&2
  else
    sign_args=(--force --options runtime --entitlements "$pkg_dir/Resources/AdkComputerUseMac.entitlements" --sign "$sign_identity")
    if [[ "$identity" == "adk-computer-use-local" && -n "$cert_sha1" ]]; then
      # Pin self-signed local cert to its exact leaf SHA-1 hash so a spoofed cert with the same CN cannot inherit TCC grants; Apple-issued certs keep Apple's team-based default requirement across renewals.
      sign_args+=(--requirements "=designated => identifier \"com.google.adk.computer-use.mac\" and certificate leaf = H\"${cert_sha1}\"")
    fi
    if [[ "$quiet" -eq 1 ]]; then
      run_codesign "${sign_args[@]}" "$app_bundle"
    else
      echo "Signing $app_bundle (identity: $identity)..." >&2
      codesign "${sign_args[@]}" "$app_bundle"
    fi
  fi
  printf '%s\n' "$sources_hash" >"$hash_file"
  echo "Installed $app_bundle (CLI installed at $cli_bin_dir/adk-computer-use)" >&2
fi

if [[ "$build_only" -eq 1 ]]; then
  exit 0
fi

quit_running_app

if [[ "$record_session" -eq 1 ]]; then
  app_args+=(--record-session)
fi

if [[ "$foreground" -eq 1 ]]; then
  if [[ "$record_session" -eq 1 ]]; then
    export ADK_COMPUTER_USE_DEV=1
    export ADK_COMPUTER_USE_RECORD_SESSION=1
  fi
  exec "$app_bundle/Contents/MacOS/AdkComputerUseMac" ${app_args[@]+"${app_args[@]}"}
fi

open_cmd=(open)
if [[ "$record_session" -eq 1 ]]; then
  open_cmd+=(--env ADK_COMPUTER_USE_DEV=1 --env ADK_COMPUTER_USE_RECORD_SESSION=1)
fi
# Forward non-secret backend/Vertex/GCP environment vars so macOS `open` never drops them.
for env_var in \
  ADK_COMPUTER_USE_BACKEND \
  GOOGLE_GENAI_USE_VERTEXAI \
  ADK_COMPUTER_USE_PROJECT \
  GOOGLE_CLOUD_PROJECT \
  GOOGLE_APPLICATION_CREDENTIALS \
  ADK_COMPUTER_USE_LOCATION \
  ADK_COMPUTER_USE_PLANNER_LOCATION \
  ADK_COMPUTER_USE_DECISIONS_LOCATION; do
  if [[ -n "${!env_var:-}" ]]; then
    open_cmd+=(--env "${env_var}=${!env_var}")
  fi
done
if [[ "${#app_args[@]}" -gt 0 ]]; then
  "${open_cmd[@]}" "$app_bundle" --args "${app_args[@]}"
else
  "${open_cmd[@]}" "$app_bundle"
fi

if [[ "$stream_logs" -eq 1 ]]; then
  log_file="$HOME/.local/share/adk-computer-use/server.log"
  rec_dir="$HOME/.local/share/adk-computer-use/recordings"
  mkdir -p "$(dirname "$log_file")" "$rec_dir"
  if [[ ! -f "$log_file" ]]; then
    (umask 077 && : >"$log_file")
  fi
  cleanup_tmp
  echo "Session flight recordings -> $rec_dir (mic.wav + frames/ + snapshots/ + events.jsonl + timeline.txt + replay.html)" >&2
  echo "Streaming $log_file (Ctrl+C stops tailing; adk-computer-use.app stays running)..." >&2
  exec tail -n 30 -f "$log_file"
fi
