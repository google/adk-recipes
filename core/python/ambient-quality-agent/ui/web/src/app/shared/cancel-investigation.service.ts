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

import { Injectable, inject } from "@angular/core";
import { AquaHttpService } from "../api/aqua-http";
import { AgentContext } from "../data/agent-context";
import { QueryCache } from "../data/query-cache";
import { ConfirmDialogService } from "../design/confirm-dialog.component";
import { UndoSnackbarService } from "../design/undo-snackbar.service";
import { buildAgentScope } from "../lib/aqua-types";
import { shortenId } from "../lib/utils";

/**
 * Cancels an investigation after the reader confirms it: one dialog, one
 * request and one notice for every page that offers "Cancel".
 */
@Injectable({ providedIn: "root" })
export class CancelInvestigationService {
  private readonly api = inject(AquaHttpService);
  private readonly cache = inject(QueryCache);
  private readonly agentContext = inject(AgentContext);
  private readonly confirmDialog = inject(ConfirmDialogService);
  private readonly notifications = inject(UndoSnackbarService);

  /**
   * Asks, cancels and reads the lists of investigations again.
   *
   * @param investigationId - The investigation to cancel.
   * @returns True when the investigation was cancelled; false when the
   *   reader kept it running.
   */
  async confirmCancel(investigationId: string): Promise<boolean> {
    const key = this.agentContext.agentKey();
    const confirmed = await this.confirmDialog.confirm({
      heading: "Cancel this investigation?",
      // The engine refuses every write of a canceled investigation, and the
      // counters are written when an investigation finishes: none is kept.
      message: `Cancels investigation ${shortenId(investigationId)}. A canceled investigation records no counts, so it has no pass rate.`,
      confirmLabel: "Cancel investigation",
      busyLabel: "Canceling…",
      cancelLabel: "Keep investigation",
      destructive: true,
      failureLeadIn: "Couldn't cancel the investigation",
      onConfirm: async () => {
        try {
          await this.api.cancelInvestigation(key, investigationId);
        } finally {
          const scope = buildAgentScope(key);
          this.cache.invalidatePrefix([...scope, "investigations"]);
          this.cache.invalidatePrefix([
            ...scope,
            "investigation",
            investigationId,
          ]);
          this.cache.invalidatePrefix([...scope, "health"]);
        }
      },
    });
    if (confirmed) this.notifications.notify("Investigation canceled");
    return confirmed;
  }
}
