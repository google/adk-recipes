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

/**
 * Returns the longest prefix of `text` made of whole user-perceived
 * characters whose UTF-16 length is at most `maxLength`.
 *
 * `String.slice` counts UTF-16 units, so it can split a surrogate pair into
 * a broken glyph or cut a ZWJ emoji or a letter's combining accents.
 */
export function sliceGraphemes(text: string, maxLength: number): string {
  if (text.length <= maxLength) return text;
  const segments =
    typeof Intl.Segmenter === "function"
      ? Array.from(new Intl.Segmenter().segment(text), (s) => s.segment)
      : Array.from(text); // code points: never splits a surrogate pair
  let out = "";
  for (const segment of segments) {
    if (out.length + segment.length > maxLength) break;
    out += segment;
  }
  return out;
}
