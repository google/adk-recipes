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

// Every string the step view shows comes from an untrusted document and can
// be of any length, so each goes through one of these two components.

import { useState } from "react";
import { link, textStyle } from "@/lib/typography";
import { cn } from "@/lib/utils";

/** Most characters of one text the view renders before asking. */
export const TEXT_RENDER_LIMIT = 20_000;

/** Most characters of a name, id, path or reason the view renders before
 *  asking. */
export const SHORT_TEXT_LIMIT = 200;

function ShowAllButton({
  length,
  onClick,
}: {
  length: number;
  onClick: () => void;
}) {
  return (
    <button
      type="button"
      className={cn(textStyle.meta, link.standalone, "w-fit text-primary")}
      onClick={onClick}
    >
      Show all {length.toLocaleString()} characters
    </button>
  );
}

/** Text that may be long, as a paragraph: cut at `TEXT_RENDER_LIMIT` with a
 *  button for the rest. */
export function LongText({
  text,
  className,
}: {
  text: string;
  className?: string;
}) {
  const [whole, setWhole] = useState(false);
  const cut = !whole && text.length > TEXT_RENDER_LIMIT;
  return (
    <div className="flex flex-col gap-1">
      <p className={cn("whitespace-pre-wrap break-words", className)}>
        {cut ? text.slice(0, TEXT_RENDER_LIMIT) : text}
      </p>
      {cut && (
        <ShowAllButton length={text.length} onClick={() => setWhole(true)} />
      )}
    </div>
  );
}

/** A short value inside a line (a name, an id, a path, a reason): cut at
 *  `SHORT_TEXT_LIMIT` with a button for the rest. */
export function ClippedText({
  text,
  className,
}: {
  text: string;
  className?: string;
}) {
  const [whole, setWhole] = useState(false);
  const cut = !whole && text.length > SHORT_TEXT_LIMIT;
  return (
    <span className={cn("break-words", className)}>
      {cut ? `${text.slice(0, SHORT_TEXT_LIMIT)}…` : text}
      {cut && (
        <>
          {" "}
          <ShowAllButton length={text.length} onClick={() => setWhole(true)} />
        </>
      )}
    </span>
  );
}
