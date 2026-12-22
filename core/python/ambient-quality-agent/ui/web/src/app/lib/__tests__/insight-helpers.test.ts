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

import { DIAGNOSIS_SENTENCE, insightRcaPrompt } from "../insight-helpers";

describe("insightRcaPrompt", () => {
  it("names the insight by its ID and its label", () => {
    expect(insightRcaPrompt("ins-1", " Drops the destination ")).toBe(
      'Diagnose insight ins-1 ("Drops the destination"): what is the root cause, and how would you fix it?',
    );
  });

  it("names the two parts of a diagnosis as the page of an insight does", () => {
    expect(DIAGNOSIS_SENTENCE).toBe(
      "A diagnosis reads the source code of the agent and the trajectories behind the insight, names the root cause and proposes a fix.",
    );
  });

  it("cuts a label longer than 120 characters with an ellipsis, without a space before it", () => {
    const label = `${"word ".repeat(23)}words and more`;
    const prompt = insightRcaPrompt("ins-1", label);
    const quoted = prompt.slice(prompt.indexOf('("') + 2, prompt.indexOf('")'));
    expect(quoted).toHaveLength(120);
    expect(quoted.endsWith("…")).toBe(true);
    expect(quoted.at(-2)).not.toBe(" ");
  });
});
