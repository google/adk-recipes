// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Detect "the backend is unreachable" failures so the UI can show a reconnect
// banner without masking real JS/SDK TypeErrors.
const TRANSPORT_MESSAGE_RE =
  /Failed to fetch|NetworkError|network error|Load failed|fetch failed|ECONNREFUSED|ERR_CONNECTION/i;

export function isTransportError(err: unknown): boolean {
  if (typeof navigator !== "undefined" && navigator.onLine === false) {
    return true;
  }
  return hasTransportMessage(err);
}

/**
 * Tells whether the message of a failure is the text a browser or a runtime
 * writes for a request that got no answer, whatever the state of the network.
 *
 * @param err - The thrown value.
 * @returns True for a message such as "Failed to fetch" or "Load failed".
 */
export function hasTransportMessage(err: unknown): boolean {
  const message = err instanceof Error ? err.message : String(err ?? "");
  return TRANSPORT_MESSAGE_RE.test(message);
}
