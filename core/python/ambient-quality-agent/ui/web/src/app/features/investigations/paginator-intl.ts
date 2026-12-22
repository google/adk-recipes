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

import { Injectable } from "@angular/core";
import { MatPaginatorIntl } from "@angular/material/paginator";
import { formatAquaNumber } from "../../lib/formatters";

/**
 * The texts of the paginator: the label of the page size in the form of a
 * toolbar label, and the range in the number format of the page,
 * "1 – 25 of 2,019", as the counts beside it.
 */
@Injectable()
export class AquaPaginatorIntl extends MatPaginatorIntl {
  /** A label before its control has no colon, as the labels of a toolbar. */
  override itemsPerPageLabel = "Rows per page";

  override getRangeLabel = (
    page: number,
    pageSize: number,
    length: number,
  ): string => {
    const total = formatAquaNumber(Math.max(length, 0));
    if (length <= 0 || pageSize <= 0) return `0 of ${total}`;
    const start = page * pageSize;
    // A page past the end names the rows it would hold.
    const end =
      start < length ? Math.min(start + pageSize, length) : start + pageSize;
    return `${formatAquaNumber(start + 1)} – ${formatAquaNumber(end)} of ${total}`;
  };
}
