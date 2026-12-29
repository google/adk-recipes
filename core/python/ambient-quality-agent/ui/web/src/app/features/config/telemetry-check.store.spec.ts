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

import { provideHttpClient } from "@angular/common/http";
import {
  HttpTestingController,
  provideHttpClientTesting,
  type TestRequest,
} from "@angular/common/http/testing";
import { TestBed } from "@angular/core/testing";
import { provideRouter } from "@angular/router";
import { beforeEach, describe, expect, it } from "vitest";
import { TelemetryCheckStore } from "./telemetry-check.store";

describe("TelemetryCheckStore", () => {
  beforeEach(() => {
    TestBed.configureTestingModule({
      providers: [
        provideRouter([]),
        provideHttpClient(),
        provideHttpClientTesting(),
        TelemetryCheckStore,
      ],
    });
  });

  it("drops the recorded grants and the count of repeated checks with the edits", () => {
    const store = TestBed.inject(TelemetryCheckStore);
    store.recordedGrants.set(["projects/demo-project/datasets/agent_logs"]);
    store.recheckIndex.set(3);
    store.checking.set(true);
    store.checkingByReader.set(true);
    store.saving.set(true);

    store.dropEdits();

    expect(store.recordedGrants()).toEqual([]);
    expect(store.recheckIndex()).toBe(0);
    expect(store.checking()).toBe(false);
    expect(store.checkingByReader()).toBe(false);
    expect(store.saving()).toBe(false);
  });

  const TABLE = {
    agentKey: "demo-agent",
    dataset: "agent_logs",
    table: "events",
    payloadBucket: "",
  };
  const buildCheck = (status: string): Record<string, unknown> => ({
    service_account: "aqua@demo-project.iam.gserviceaccount.com",
    checks: [{ name: "table", status, target: "agent_logs.events" }],
    filled: [],
    changes: [],
    grants: [],
    ungranted: [],
    refusal: "",
  });

  /**
   * Starts a check, selects another agent and the first one again, and
   * starts a second check while the first is still in flight.
   */
  const startTwoChecks = async (): Promise<{
    store: TelemetryCheckStore;
    older: TestRequest;
    newer: TestRequest;
  }> => {
    const store = TestBed.inject(TelemetryCheckStore);
    const httpMock = TestBed.inject(HttpTestingController);
    const isCheck = (r: { url: string }): boolean =>
      r.url === "/api/telemetry/check";
    store.runManualCheck(TABLE);
    await Promise.resolve();
    const older = httpMock.expectOne(isCheck);
    store.dropEdits();
    store.dropEdits();
    store.runManualCheck(TABLE);
    await Promise.resolve();
    const newer = httpMock.expectOne(isCheck);
    return { store, older, newer };
  };
  const settle = async (): Promise<void> => {
    for (let i = 0; i < 6; i++) await Promise.resolve();
  };

  it("keeps the newer check running when an older check ends first", async () => {
    const { store, older, newer } = await startTwoChecks();

    older.flush(buildCheck("denied"));
    await settle();
    expect(store.checking()).toBe(true);
    expect(store.checked()).toBeNull();

    newer.flush(buildCheck("granted"));
    await settle();
    expect(store.checking()).toBe(false);
    expect(store.checked()?.result.checks[0]?.status).toBe("granted");
  });

  it("keeps the result of the newer check when an older check ends after it", async () => {
    const { store, older, newer } = await startTwoChecks();

    newer.flush(buildCheck("granted"));
    await settle();
    older.flush(buildCheck("denied"));
    await settle();

    expect(store.checking()).toBe(false);
    expect(store.checked()?.result.checks[0]?.status).toBe("granted");
  });
});
