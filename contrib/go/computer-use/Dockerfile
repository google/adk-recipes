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

# Stage 1: build the embedded Svelte 5 Control Center bundle.
FROM node:22-slim AS web-build

WORKDIR /src/web

COPY web/package.json web/package-lock.json ./
RUN npm ci

COPY web/ ./
COPY internal/overlays/catalog.json ../internal/overlays/catalog.json
RUN npm run build

# Stage 2: compile a static pure-Go binary with the embedded Web UI bundle.
FROM golang:1.26 AS build

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY cmd/ ./cmd/
COPY internal/ ./internal/
COPY --from=web-build /src/internal/webui/dist ./internal/webui/dist
RUN CGO_ENABLED=0 go build -trimpath -o /out/adk-computer-use ./cmd/adk-computer-use

# Stage 3: minimal Node.js 22 runtime (required by the sandboxed jscanvas VM worker) with CA certificates and a non-root user.
FROM node:22-slim

RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates \
    && rm -rf /var/lib/apt/lists/*

WORKDIR /app

COPY --from=build /out/adk-computer-use ./adk-computer-use

ENV ADK_COMPUTER_USE_DATA_DIR=/tmp/adk-computer-use
ENV ADK_COMPUTER_USE_CONTAINER_BIND=1

USER node

EXPOSE 8080

ENTRYPOINT ["/usr/bin/env", "ADK_COMPUTER_USE_CONTAINER_BIND=1", "/app/adk-computer-use"]
CMD ["serve", "--addr", "0.0.0.0:8080", "--db", "/tmp/adk-computer-use/adk-computer-use.db"]
