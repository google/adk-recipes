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

import type { KeyboardEvent as ReactKeyboardEvent } from "react";

export const IME_COMPOSING_KEY_CODE = 229;

// True while an IME (Korean, Japanese, Chinese input) is composing text.
// Enter and Escape pressed then belong to the IME: they commit or cancel the
// text being composed, so a keydown handler must not also act on them.
// IME_COMPOSING_KEY_CODE catches browsers (Safari) that send the keydown for
// the key that ends the composition after compositionend, with isComposing=false.
export function isImeComposing(e: KeyboardEvent | ReactKeyboardEvent): boolean {
  const native = "nativeEvent" in e ? e.nativeEvent : e;
  return native.isComposing || native.keyCode === IME_COMPOSING_KEY_CODE;
}
