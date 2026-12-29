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

import { DestroyRef, Injectable, inject, signal } from "@angular/core";
import {
  listConversations,
  type StoredConversation,
  subscribeConversations,
} from "../lib/aqua-conversations";

/**
 * Shared reactive store for locally recorded chats so list rows
 * and detail views read one parsed signal instead of subscribing and parsing
 * `localStorage` once per component.
 */
@Injectable({ providedIn: "root" })
export class ConversationsStore {
  private readonly destroyRef = inject(DestroyRef);
  private readonly items = signal<readonly StoredConversation[]>(
    listConversations(),
  );

  readonly conversations = this.items.asReadonly();

  constructor() {
    const unsubscribe = subscribeConversations(() => {
      this.items.set(listConversations());
    });
    this.destroyRef.onDestroy(unsubscribe);
  }

  refresh(): void {
    this.items.set(listConversations());
  }
}
