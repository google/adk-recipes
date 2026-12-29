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

BINARY := bin/adk-computer-use
DIST_DIR := dist
PKG := ./cmd/adk-computer-use
LDFLAGS := -s -w
AGENTS_CLI ?= agents-cli
EVAL_CONTRACTS_QPS ?= 1000
SMOKE_VERTEX_PROJECT ?= $(or $(GOOGLE_CLOUD_PROJECT),$(shell gcloud config get-value project 2>/dev/null))
SMOKE_AISTUDIO_SECRET ?= adk-cu-aistudio-api-key

.PHONY: all build build-web test test-fast race vet bench live-smoke live-smoke-aistudio live-smoke-vertex eval eval-contracts acc macos-app release clean

all: build-web build

build:
	@mkdir -p bin
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o $(BINARY) $(PKG)

build-web:
	cd web && npm ci && npm run build

test:
	go test ./...

test-fast:
	go test -short -race ./...

race:
	go test -race ./...

vet:
	go vet ./...

bench:
	go test -bench=. -benchmem ./internal/...

# Dual-backend live smoke suite (AI Studio + Vertex AI): Live WebSocket + Decisions + Planner/CDP click.
live-smoke: live-smoke-aistudio live-smoke-vertex

live-smoke-aistudio:
	@set -eu; \
	KEY="$${GEMINI_API_KEY:-}"; \
	if [ -z "$$KEY" ]; then \
		PROJ="$(SMOKE_VERTEX_PROJECT)"; \
		if [ -z "$$PROJ" ] || [ "$$PROJ" = "(unset)" ]; then \
			echo "ERROR: GEMINI_API_KEY is unset and no GCP project is configured for Secret Manager ($(SMOKE_AISTUDIO_SECRET)). Export GEMINI_API_KEY or set GOOGLE_CLOUD_PROJECT / SMOKE_VERTEX_PROJECT." >&2; \
			exit 1; \
		fi; \
		if ! command -v gcloud >/dev/null 2>&1; then \
			echo "ERROR: GEMINI_API_KEY is unset and gcloud CLI is not on PATH to read Secret Manager secret $(SMOKE_AISTUDIO_SECRET)." >&2; \
			exit 1; \
		fi; \
		if ! KEY=$$(gcloud secrets versions access latest --secret="$(SMOKE_AISTUDIO_SECRET)" --project="$$PROJ" 2>/dev/null) || [ -z "$$KEY" ]; then \
			echo "ERROR: GEMINI_API_KEY is unset and Secret Manager secret '$(SMOKE_AISTUDIO_SECRET)' could not be read from project '$$PROJ'. Export GEMINI_API_KEY or grant Secret Manager access." >&2; \
			exit 1; \
		fi; \
	fi; \
	ADK_COMPUTER_USE_LIVE_EVAL=1 GEMINI_API_KEY="$$KEY" GOOGLE_GENAI_USE_VERTEXAI=false \
		go test -v -count=1 -timeout=4m -run '^TestLiveBackendSmokeAIStudio$$' $(PKG)

live-smoke-vertex:
	@set -eu; \
	PROJ="$(SMOKE_VERTEX_PROJECT)"; \
	if [ -z "$$PROJ" ] || [ "$$PROJ" = "(unset)" ]; then \
		echo "ERROR: SMOKE_VERTEX_PROJECT / GOOGLE_CLOUD_PROJECT is unset (and gcloud default project is empty). Set GOOGLE_CLOUD_PROJECT=<project>." >&2; \
		exit 1; \
	fi; \
	ADK_COMPUTER_USE_LIVE_EVAL=1 GOOGLE_GENAI_USE_VERTEXAI=true GOOGLE_CLOUD_PROJECT="$$PROJ" \
		go test -v -count=1 -timeout=4m -run '^TestLiveBackendSmokeVertex$$' $(PKG)

# Default live eval: runs real Gemini models + headless Chrome CDP via agents-cli.
eval:
	@cd evals && $(AGENTS_CLI) eval run \
		--dataset datasets/human_loop_train.json \
		--config eval_live_config.yaml

# Offline deterministic contract tests (no live model calls or API key required).
# Reuses one local Go eval server and runs the example datasets in parallel with high local QPS.
eval-contracts:
	@set -eu; \
	cd evals; \
	TMPDIR_RUN=$$(mktemp -d); \
	SRV_PID=""; \
	PIDS=""; \
	cleanup() { \
		for p in $$PIDS; do \
			pkill -P "$$p" 2>/dev/null || true; \
			kill "$$p" 2>/dev/null || true; \
		done; \
		PIDS=""; \
		if [ -n "$$SRV_PID" ]; then \
			kill "$$SRV_PID" 2>/dev/null || true; \
			wait "$$SRV_PID" 2>/dev/null || true; \
			SRV_PID=""; \
		fi; \
		rm -rf "$$TMPDIR_RUN"; \
	}; \
	trap 'cleanup; exit 130' INT; \
	trap 'cleanup; exit 143' TERM; \
	trap cleanup EXIT; \
	go build -o "$$TMPDIR_RUN/eval-srv" .; \
	PORT=$$(python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1", 0)); print(s.getsockname()[1]); s.close()'); \
	"$$TMPDIR_RUN/eval-srv" --addr "127.0.0.1:$$PORT" >"$$TMPDIR_RUN/server.log" 2>&1 & \
	SRV_PID=$$!; \
	if ! python3 -c 'import sys, time, urllib.request; url = sys.argv[1]; end = time.monotonic() + 10.0; exec("while time.monotonic() < end:\n try:\n  if urllib.request.urlopen(url, timeout=0.5).status == 200: sys.exit(0)\n except Exception:\n  time.sleep(0.05)\nsys.exit(1)")' "http://127.0.0.1:$$PORT/healthz"; then \
		echo "Offline eval server failed to start:" >&2; \
		cat "$$TMPDIR_RUN/server.log" >&2; \
		exit 1; \
	fi; \
	mkdir -p "$$TMPDIR_RUN/traces" artifacts/grade_results; \
	DATASETS="datasets/routing_and_fastpath.json datasets/safety_and_adversarial.json"; \
	for ds in $$DATASETS; do \
		name=$$(basename "$$ds" .json); \
		( \
			echo "==> Running offline contract tests on $$ds"; \
			$(AGENTS_CLI) eval generate \
				--dataset "$$ds" \
				--url "http://127.0.0.1:$$PORT" \
				--app-name computer_use \
				--output "$$TMPDIR_RUN/traces/$$name.json" \
			&& $(AGENTS_CLI) eval grade \
				--traces "$$TMPDIR_RUN/traces/$$name.json" \
				--config eval_config.yaml \
				--qps $(EVAL_CONTRACTS_QPS) \
				--output "artifacts/grade_results/$$name" \
		) >"$$TMPDIR_RUN/$$name.log" 2>&1 & \
		PIDS="$$PIDS $$!"; \
	done; \
	FAIL=0; \
	set -- $$DATASETS; \
	for pid in $$PIDS; do \
		ds="$$1"; shift; \
		name=$$(basename "$$ds" .json); \
		if ! wait "$$pid"; then \
			FAIL=1; \
			echo "FAIL: $$ds" >&2; \
		fi; \
		cat "$$TMPDIR_RUN/$$name.log"; \
	done; \
	PIDS=""; \
	exit "$$FAIL"

# Open Agent Command Center (ACC) to inspect Run Bundles, Compare view, and ATIF 2.0 traces.
# Requires prerelease `google-agents-cli==2.0.0a2` (`uv tool install --prerelease=allow google-agents-cli==2.0.0a2`).
acc:
	@cd evals && $(AGENTS_CLI) hub

macos-app:
	./macos/build-app.sh --build-only

release: build-web
	@mkdir -p $(DIST_DIR)
	CGO_ENABLED=0 GOOS=darwin  GOARCH=arm64 go build -trimpath -ldflags "$(LDFLAGS)" -o $(DIST_DIR)/adk-computer-use-darwin-arm64  $(PKG)
	CGO_ENABLED=0 GOOS=darwin  GOARCH=amd64 go build -trimpath -ldflags "$(LDFLAGS)" -o $(DIST_DIR)/adk-computer-use-darwin-amd64  $(PKG)
	CGO_ENABLED=0 GOOS=linux   GOARCH=amd64 go build -trimpath -ldflags "$(LDFLAGS)" -o $(DIST_DIR)/adk-computer-use-linux-amd64   $(PKG)
	CGO_ENABLED=0 GOOS=linux   GOARCH=arm64 go build -trimpath -ldflags "$(LDFLAGS)" -o $(DIST_DIR)/adk-computer-use-linux-arm64   $(PKG)
	cd $(DIST_DIR) && shasum -a 256 adk-computer-use-* > SHA256SUMS 2>/dev/null || sha256sum adk-computer-use-* > SHA256SUMS

clean:
	rm -rf bin $(DIST_DIR) macos/.build
