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

import { describe, expect, it } from "vitest";
import {
  buildTrajectoryAttachmentUrl,
  buildTrajectoryBundlePath,
} from "../aqua-api";

const KEY = "acme-prod__support";
const SHA = "a".repeat(64);

// Parsed as the browser's fetch parses it, so the URL standard's path
// normalization (dot segments) applies.
const parse = (path: string): URL => new URL(path, "http://dashboard");

const IDS = [
  "session-abc",
  "trial-1/agent/trajectory.json",
  "already%2Fencoded",
  "../outside/trajectory.json",
  "a/../b",
  "what?x=1",
  "frag#ment",
  "naïve 轨迹 🚀",
  "!*'()~",
];

describe("buildTrajectoryBundlePath", () => {
  it("keeps an id without special characters as it was", () => {
    expect(buildTrajectoryBundlePath(KEY, "inv-1", "session-abc")).toBe(
      "/api/investigations/inv-1/trajectories/session-abc?agent_key=acme-prod__support",
    );
  });

  it.each(IDS)("carries %j as one segment after the URL is parsed", (id) => {
    const url = parse(buildTrajectoryBundlePath(KEY, "inv-1", id));
    const prefix = "/api/investigations/inv-1/trajectories/";

    expect(url.pathname.startsWith(prefix)).toBe(true);
    const segment = url.pathname.slice(prefix.length);
    expect(segment).not.toContain("/");
    expect(decodeURIComponent(segment)).toBe(id);
    expect(url.hash).toBe("");
    expect([...url.searchParams.keys()]).toEqual(["agent_key"]);
  });

  it("names no agent when none is selected", () => {
    expect(buildTrajectoryBundlePath(undefined, "inv-1", "t")).toBe(
      "/api/investigations/inv-1/trajectories/t",
    );
  });
});

describe("buildTrajectoryAttachmentUrl", () => {
  const base = `/api/investigations/inv-1/attachments/${SHA}`;

  it("puts the investigation and digest in the path and the trajectory in the query", () => {
    expect(
      buildTrajectoryAttachmentUrl(
        KEY,
        "inv-1",
        "trial-1/agent/trajectory.json",
        SHA,
      ),
    ).toBe(
      `${base}?trajectory_id=trial-1%2Fagent%2Ftrajectory.json&agent_key=acme-prod__support`,
    );
  });

  it.each([...IDS, ".", ".."])("carries %j unchanged", (id) => {
    const url = parse(buildTrajectoryAttachmentUrl(KEY, "inv-1", id, SHA));

    expect(url.pathname).toBe(base);
    expect(url.searchParams.get("trajectory_id")).toBe(id);
    expect(url.searchParams.get("agent_key")).toBe(KEY);
    expect(url.searchParams.has("location")).toBe(false);
    expect(url.hash).toBe("");
  });

  it("names the part's entry by its location", () => {
    const location = 'steps[0].extra["x-y"].message[1]&agent_key=other';
    const url = parse(
      buildTrajectoryAttachmentUrl(KEY, "inv-1", "t", SHA, location),
    );

    expect(url.searchParams.get("location")).toBe(location);
    expect(url.searchParams.getAll("agent_key")).toEqual([KEY]);
  });

  it("names no agent when none is selected", () => {
    expect(buildTrajectoryAttachmentUrl(undefined, "inv-1", "t", SHA)).toBe(
      `${base}?trajectory_id=t`,
    );
  });
});
