# Third-Party Notices

ADK Computer Use incorporates and redistributes the following third-party software and assets. Each component remains subject to its respective license terms, whose full texts are reproduced below for all bundled binary/web assets.

## Bundled Web UI Assets (`internal/webui/dist/`)

| Component | Version | License | Notes |
|---|---|---|---|
| **@lucide/svelte** | 1.49.0 | ISC (incorporates portions of Feather Icons under MIT) | UI icon components compiled into the embedded UI and HUD bundle. |
| **DOMPurify** (`dompurify`) | 3.5.1 | Apache-2.0 (dual-licensed `MPL-2.0 OR Apache-2.0`; ADK Computer Use elects `Apache-2.0`) | SVG and markup sanitization helper for overlay security tests and defense-in-depth. |
| **Svelte** (`svelte`) | 5.57.0 | MIT | Frontend runtime compiled into `internal/webui/dist/`. |
| **clsx** (`clsx`) | 2.1.1 | MIT | Svelte runtime class-name helper compiled into `internal/webui/dist/`. |
| **esm-env** (`esm-env`) | 1.2.2 | MIT | Svelte runtime environment-detection helper compiled into `internal/webui/dist/`. |

## Go Runtime Dependencies (`go.mod`)

| Module | Version | License | Role |
|---|---|---|---|
| `google.golang.org/adk/v2` | `v2.11.0` | Apache-2.0 | Agent Development Kit (Go v2) runtime and Live session interfaces. |
| `google.golang.org/genai` | `v1.82.0` | Apache-2.0 | Google GenAI Go SDK (Vertex AI and Gemini API client). |
| `google.golang.org/api` | `v0.317.0` | BSD-3-Clause | Google API client support libraries. |
| `google.golang.org/genproto/googleapis/rpc` | `v0.0.0-20261208174415-ec42e8b014cb` | Apache-2.0 | Generated Google API RPC status and error types. |
| `google.golang.org/grpc` | `v1.85.1` | Apache-2.0 | gRPC transport support. |
| `google.golang.org/protobuf` | `v1.36.12` | BSD-3-Clause | Protocol Buffers Go runtime. |
| `cloud.google.com/go` | `v0.123.0` | Apache-2.0 | Google Cloud Go client core types. |
| `cloud.google.com/go/auth` | `v0.24.5` | Apache-2.0 | Google Cloud authentication and ADC credentials. |
| `cloud.google.com/go/compute/metadata` | `v0.10.0` | Apache-2.0 | GCE/Cloud metadata server client for ADC. |
| `github.com/googleapis/enterprise-certificate-proxy` | `v0.3.25` | Apache-2.0 | Enterprise mTLS certificate proxy support for Google API auth. |
| `github.com/googleapis/gax-go/v2` | `v2.27.0` | BSD-3-Clause | Google API Extensions (retry, backoff, call options). |
| `github.com/google/s2a-go` | `v0.1.11` | Apache-2.0 | Secure Session Agent transport credential helper. |
| `golang.org/x/oauth2` | `v0.38.0` | BSD-3-Clause | OAuth 2.0 client support. |
| `golang.org/x/sync` | `v0.25.0` | BSD-3-Clause | Go concurrency primitives (`errgroup`, `singleflight`). |
| `golang.org/x/crypto`, `golang.org/x/net`, `golang.org/x/sys`, `golang.org/x/text` | `v0.61.0`, `v0.65.0`, `v0.51.0`, `v0.45.0` | BSD-3-Clause | Go supplementary standard libraries. |
| `golang.org/x/exp` | `v0.0.0-20261113113407-e3970619a1a4` | BSD-3-Clause | Experimental Go packages (transitive SQLite dependency). |
| `github.com/coder/websocket` | `v1.8.15` | ISC | Pure-Go RFC 6455 WebSocket implementation (`/ws`, `/host`, `/frames`). |
| `github.com/gorilla/websocket` | `v1.5.4-0.20240701034025-d67f41855da4` | BSD-2-Clause | WebSocket transport used by `google.golang.org/genai` Live sessions. |
| `github.com/glebarez/go-sqlite` | `v1.21.2` | BSD-3-Clause (SQLite Public Domain) | Pure-Go SQLite `database/sql` driver wrapper. |
| `modernc.org/sqlite` (and `modernc.org/libc`, `mathutil`, `memory`) | `v1.46.1`, `v1.67.6`, `v1.7.1`, `v1.11.0` | BSD-3-Clause | Pure-Go (`CGO_ENABLED=0`) SQLite engine. |
| `github.com/dustin/go-humanize` | `v1.0.1` | MIT | Transitive dependency of `modernc.org/sqlite`. |
| `github.com/mattn/go-isatty` | `v0.0.20` | MIT | Terminal detection (transitive dependency of `modernc.org/libc`). |
| `github.com/ncruces/go-strftime` | `v1.0.0` | MIT | `strftime` formatting (transitive dependency of `modernc.org/libc`). |
| `github.com/remyoudompheng/bigfft` | `v0.0.0-20230129092748-24d4a6f8daec` | BSD-3-Clause | Large-integer multiplication (transitive dependency of `modernc.org/mathutil`). |
| `go.opentelemetry.io/otel` (and `log`, `metric`, `trace`), `auto/sdk`, `contrib/instrumentation/net/http/otelhttp` | `v1.48.0`, `v1.2.2`, `v0.72.0` | Apache-2.0 | OpenTelemetry instrumentation. |
| `github.com/go-logr/logr`, `github.com/go-logr/stdr` | `v1.4.4`, `v1.2.2` | Apache-2.0 | Structured logging interfaces used by OpenTelemetry. |
| `github.com/felixge/httpsnoop` | `v1.1.0` | MIT | HTTP response metrics wrapper used by `otelhttp`. |
| `github.com/cespare/xxhash/v2` | `v2.3.0` | MIT | Fast non-cryptographic hashing (transitive dependency). |
| `github.com/google/uuid`, `github.com/google/go-cmp`, `github.com/google/safehtml` | `v1.6.0`, `v0.7.0`, `v0.1.0` | BSD-3-Clause | Utility and safe-HTML libraries. |
| `github.com/google/jsonschema-go` | `v0.4.4` | MIT | JSON Schema validation for tool declarations. |
| `rsc.io/omap`, `rsc.io/ordered` | `v1.2.0`, `v1.1.1` | BSD-3-Clause | Ordered map utilities (transitive dependency of ADK Go). |

---

## Full License Texts for Bundled Third-Party Components

### Apache License, Version 2.0 (`dompurify` 3.5.1)

DOMPurify is dual-licensed under `MPL-2.0 OR Apache-2.0`; ADK Computer Use elects `Apache-2.0`. See the [Apache License, Version 2.0](https://www.apache.org/licenses/LICENSE-2.0) for the full license text.

```text
Copyright Dr.-Ing. Mario Heiderich, Cure53
```

### MIT License (`svelte`, `clsx`, `esm-env`, Feather Icons, `github.com/google/jsonschema-go`)

```text
Copyright (c) 2016-2025 Svelte Contributors
Copyright (c) Luke Edwards <luke.edwards05@gmail.com> (lukeed.com) (clsx)
Copyright 2022 Benjamin McCann (esm-env)
Copyright (c) 2013-present Cole Bemis (Feather Icons)
Copyright (c) 2025 JSON Schema Go Project Authors (github.com/google/jsonschema-go)

Permission is hereby granted, free of charge, to any person obtaining a copy
of this software and associated documentation files (the "Software"), to deal
in the Software without restriction, including without limitation the rights
to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
copies of the Software, and to permit persons to whom the Software is
furnished to do so, subject to the following conditions:

The above copyright notice and this permission notice shall be included in all
copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
OUT OF OR IN CONNECTION WITH THE USE OR OTHER DEALINGS IN THE SOFTWARE.
```

### ISC License (`@lucide/svelte`, `github.com/coder/websocket`)

```text
Copyright (c) 2026 Lucide Icons and Contributors (@lucide/svelte)
Copyright (c) 2025 Coder (github.com/coder/websocket)

Permission to use, copy, modify, and/or distribute this software for any
purpose with or without fee is hereby granted, provided that the above
copyright notice and this permission notice shall be included in all
copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS" AND THE AUTHOR DISCLAIMS ALL WARRANTIES
WITH REGARD TO THIS SOFTWARE INCLUDING ALL IMPLIED WARRANTIES OF
MERCHANTABILITY AND FITNESS. IN NO EVENT SHALL THE AUTHOR BE LIABLE FOR
ANY SPECIAL, DIRECT, INDIRECT, OR CONSEQUENTIAL DAMAGES OR ANY DAMAGES
WHATSOEVER RESULTING FROM LOSS OF USE, DATA OR PROFITS, WHETHER IN AN
ACTION OF CONTRACT, NEGLIGENCE OR OTHER TORTIOUS ACTION, ARISING OUT OF
OR IN CONNECTION WITH THE USE OR PERFORMANCE OF THIS SOFTWARE.
```
