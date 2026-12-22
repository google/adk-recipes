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

import { DOCUMENT } from "@angular/common";
import { Injectable, inject, signal } from "@angular/core";
import {
  MatSnackBar,
  type MatSnackBarRef,
  type TextOnlySnackBar,
} from "@angular/material/snack-bar";
import { firstValueFrom } from "rxjs";

export interface UndoSnackbarOptions {
  readonly onUndo?: () => void | Promise<void>;
}

/** How long a message that needs no answer stays. */
const SUCCESS_DURATION_MS = 4000;

/** How long a message with Undo stays; its action is committed after it. */
const UNDO_DURATION_MS = 6000;

/** Marks the snackbar that stays, so that its height can be read. */
const STAYING_CLASS = "aqua-snackbar-stays";

/** The margin of a snackbar: under it, and over it to the next control. */
const SNACKBAR_MARGIN_PX = 8;

/**
 * The one way to a snackbar, so that every message of one kind has one
 * form. A success has no button and leaves by itself. An action that can be
 * undone has `Undo`. A failure has `Close`, is announced at once and stays
 * until it is closed or the next snackbar takes its place. The snackbar
 * announces its own text, so a caller announces nothing beside it.
 *
 * A snackbar covers the window bottom, so the service keeps two distances
 * on the root element for the styles to read:
 *
 * 1. `--app-snackbar-lift`: how far over the window bottom a snackbar
 *    stands on a page with a box there (the composer of the chat). It
 *    follows the box while the box changes its height or leaves.
 * 2. `--app-snackbar-room`: the room a page adds at its end while a
 *    snackbar stays, so that its last control can be scrolled clear.
 */
@Injectable({ providedIn: "root" })
export class UndoSnackbarService {
  private readonly snackBar = inject(MatSnackBar);
  private readonly document = inject(DOCUMENT);
  private bottomBox: HTMLElement | null = null;
  private bottomBoxObserver: ResizeObserver | null = null;
  private staying: MatSnackBarRef<TextOnlySnackBar> | null = null;
  private stayingObserver: ResizeObserver | null = null;
  private readonly roomPx = signal(0);

  /** The room in pixels under a snackbar that stays; 0 without one. A box
   *  that scrolls by itself reads it to stay at its end. */
  readonly room = this.roomPx.asReadonly();

  /**
   * Says that an action is done and offers `Undo` for it.
   *
   * @param message - The sentence of the snackbar.
   * @param opts - `onUndo` runs when the reader presses `Undo`.
   * @returns `dismissed`, which resolves when the snackbar leaves: `"undo"`
   *   after `onUndo` ended, `"timeout"` when the snackbar left without the
   *   button.
   */
  showUndo(
    message: string,
    opts?: UndoSnackbarOptions,
  ): { dismissed: Promise<"undo" | "timeout"> } {
    this.liftOverBottomBox();
    const ref = this.snackBar.open(message, "Undo", {
      duration: UNDO_DURATION_MS,
    });

    const dismissed = firstValueFrom(ref.afterDismissed()).then(
      async (event) => {
        if (event.dismissedByAction) {
          await opts?.onUndo?.();
          return "undo" as const;
        }
        return "timeout" as const;
      },
    );

    return { dismissed };
  }

  /**
   * Says that an action is done.
   *
   * @param message - The sentence of the snackbar.
   */
  notify(message: string): void {
    this.liftOverBottomBox();
    this.snackBar.open(message, undefined, { duration: SUCCESS_DURATION_MS });
  }

  /**
   * Says that an action failed, for a failure with no line on the page.
   *
   * @param message - The sentence of the snackbar.
   */
  notifyFailure(message: string): void {
    this.liftOverBottomBox();
    const ref = this.snackBar.open(message, "Close", {
      politeness: "assertive",
      panelClass: STAYING_CLASS,
    });
    this.staying = ref;
    this.stayingObserver?.disconnect();
    this.stayingObserver = null;
    ref.afterOpened().subscribe(() => {
      if (this.staying !== ref) return;
      const panel = this.document.querySelector(`.${STAYING_CLASS}`);
      const measureRoom = (): void => {
        if (this.staying !== ref) return;
        const height = panel?.getBoundingClientRect().height ?? 0;
        this.setRoom(height > 0 ? height + 2 * SNACKBAR_MARGIN_PX : 0);
      };
      measureRoom();
      // The text of the snackbar takes more lines in a narrower window:
      // the room follows its height.
      if (panel && typeof ResizeObserver !== "undefined") {
        this.stayingObserver = new ResizeObserver(measureRoom);
        this.stayingObserver.observe(panel);
      }
      // The control that failed has the focus and is the one to press
      // again: with the room it scrolls clear of the snackbar.
      const focused = this.document.activeElement;
      if (focused instanceof HTMLElement && focused !== this.document.body) {
        focused.scrollIntoView?.({ block: "nearest" });
      }
    });
    ref.afterDismissed().subscribe(() => {
      if (this.staying !== ref) return;
      this.staying = null;
      this.stayingObserver?.disconnect();
      this.stayingObserver = null;
      this.setRoom(0);
    });
  }

  /**
   * Names the box at the window bottom of the current page, such as the
   * composer of the chat, so that a snackbar stands over it and not on it,
   * also when the box grows under a snackbar that is open.
   *
   * @param box - The box at the window bottom.
   * @returns The function that ends the rule, for the page to call when the
   *   box leaves.
   */
  keepClearOf(box: HTMLElement): () => void {
    this.bottomBoxObserver?.disconnect();
    this.bottomBox = box;
    if (typeof ResizeObserver !== "undefined") {
      this.bottomBoxObserver = new ResizeObserver(() =>
        this.liftOverBottomBox(),
      );
      this.bottomBoxObserver.observe(box);
    }
    this.liftOverBottomBox();
    return () => {
      if (this.bottomBox !== box) return;
      this.bottomBoxObserver?.disconnect();
      this.bottomBoxObserver = null;
      this.bottomBox = null;
      this.liftOverBottomBox();
    };
  }

  /** Sets how far over the window bottom a snackbar stands. */
  private liftOverBottomBox(): void {
    const view = this.document.defaultView;
    const box = this.bottomBox;
    const lift =
      box && view
        ? Math.max(0, view.innerHeight - box.getBoundingClientRect().top)
        : 0;
    this.document.documentElement.style.setProperty(
      "--app-snackbar-lift",
      `${Math.round(lift)}px`,
    );
  }

  /**
   * Sets the room a page adds at its end under a snackbar that stays.
   *
   * @param room - The room in pixels; 0 without such a snackbar.
   */
  private setRoom(room: number): void {
    this.roomPx.set(Math.round(room));
    this.document.documentElement.style.setProperty(
      "--app-snackbar-room",
      `${Math.round(room)}px`,
    );
  }
}
