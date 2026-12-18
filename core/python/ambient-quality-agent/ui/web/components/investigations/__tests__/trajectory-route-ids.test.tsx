/**
 * Copyright 2026 Google LLC
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

/**
 * An ATIF trajectory id can be a path (`trial-1/agent/trajectory.json`). The
 * trajectory page's route has one `$trajectoryId` segment, so a link must
 * encode the `/` and the page must read the id back whole, as the server's
 * `build_trajectory_view_path` writes it for previews.
 */
import { describe, expect, it } from "vitest";
import { render, screen } from "@testing-library/react";
import {
  Link,
  RouterProvider,
  createMemoryHistory,
  createRootRoute,
  createRoute,
  createRouter,
} from "@tanstack/react-router";

const PATH = "/investigations/$investigationId/trajectories/$trajectoryId";

function renderAt(entry: string, linkTo?: string) {
  const root = createRootRoute();
  const index = createRoute({
    getParentRoute: () => root,
    path: "/",
    component: () => (
      <Link
        to={PATH as never}
        params={{ investigationId: "inv-1", trajectoryId: linkTo } as never}
      >
        open
      </Link>
    ),
  });
  const page = createRoute({
    getParentRoute: () => root,
    path: PATH,
    component: function Page() {
      const { trajectoryId } = page.useParams();
      return <output>{trajectoryId}</output>;
    },
  });
  const router = createRouter({
    routeTree: root.addChildren([index, page]),
    history: createMemoryHistory({ initialEntries: [entry] }),
  });
  return render(<RouterProvider router={router as never} />);
}

const IDS = [
  "session-abc",
  "trial-1/agent/trajectory.json",
  "already%2Fencoded",
  "a/../b",
  "what?x=1",
  "frag#ment",
  "naïve 轨迹",
];

describe("the trajectory page's id", () => {
  it.each(IDS)("links %j as one segment", async (id) => {
    renderAt("/", id);

    const link = await screen.findByRole("link");
    expect(link.getAttribute("href")).toBe(
      `/investigations/inv-1/trajectories/${encodeURIComponent(id)}`,
    );
  });

  it.each(IDS)("reads %j back whole from its encoded path", async (id) => {
    renderAt(`/investigations/inv-1/trajectories/${encodeURIComponent(id)}`);

    expect((await screen.findByRole("status")).textContent).toBe(id);
  });
});
