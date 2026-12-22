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

/** Icon name registered in `src/app/shared/icons.generated.ts` for a MIME family. */
export type FileIconName =
  | "image"
  | "audio_file"
  | "video_file"
  | "description"
  | "attach_file";

/**
 * Selects the registered icon name for a MIME type so attachments render
 * consistently across chat and stored trajectories.
 */
export function resolveFileIcon(mimeType: string | null): FileIconName {
  if (!mimeType) return "attach_file";
  if (mimeType.startsWith("image/")) return "image";
  if (mimeType.startsWith("audio/")) return "audio_file";
  if (mimeType.startsWith("video/")) return "video_file";
  if (mimeType === "application/pdf" || mimeType.startsWith("text/")) {
    return "description";
  }
  return "attach_file";
}
