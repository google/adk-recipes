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

import { Pipe, type PipeTransform } from "@angular/core";
import {
  type AquaDateMode,
  type AquaNumberFormat,
  formatAquaDate,
  formatAquaNumber,
} from "../lib/formatters";

@Pipe({ name: "aquaDate" })
export class AquaDatePipe implements PipeTransform {
  transform(
    value: string | number | Date | null | undefined,
    mode: AquaDateMode = "relative",
  ): string {
    return formatAquaDate(value, mode);
  }
}

@Pipe({ name: "aquaNumber" })
export class AquaNumberPipe implements PipeTransform {
  transform(
    value: number | null | undefined,
    format: AquaNumberFormat = "integer",
  ): string {
    return formatAquaNumber(value, format);
  }
}
