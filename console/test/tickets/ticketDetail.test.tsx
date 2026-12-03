// test/tickets/ticketDetail.test.tsx — the ticket-detail screen (ISI-4399 S3 /
// ISI-4447 S1 redesign): it renders the thread (header/description/activity/
// sub-tickets) from the two reads it owns, degrades honestly on a 404, and now
// (ISI-4454) hosts the LIVE human comment composer — contributor+ posts with an
// optimistic append + reconciling re-fetch, a viewer stays read-only, and a
// 404/501 from the endpoint keeps the honest "not wired here" gap (FR-I3).
// ISI-4579 (ISI-4567 §2.3): the composer's Comment-&-assign chains the comment
// POST with the dispatch POST sequentially — an assign 403 keeps the comment +
// mirrors the rail error inline, an assign 501 latches just the assign button.

import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import {
  render,
  screen,
  cleanup,
  waitFor,
  within,
  fireEvent,
} from "@testing-library/react";
import { TicketDetail } from "@/components/tickets/TicketDetail";

const fetchMock = vi.fn();
vi.stubGlobal("fetch", fetchMock);

// jsdom has no EventSource; the ticket now opens the shared per-run SSE for ANY
// active holding run (ISI-5206 useTicketRunStream) — this THREAD is `in_review`
// with a RunID, so the ambient stream arms on mount. A no-op stub keeps the
// transport inert (these tests assert the rendered thread, not the live feed).
class NoopEventSource {
  onopen: (() => void) | null = null;
  onerror: (() => void) | null = null;
  onmessage: (() => void) | null = null;
  addEventListener() {}
  removeEventListener() {}
  close() {}
}
vi.stubGlobal("EventSource", NoopEventSource as unknown as typeof EventSource);

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { "content-type": "application/json" },
  });
}

const THREAD: Record<string, unknown> = {
  WorkItemID: "wi-1",
  Title: "ship the thing",
  Description: "the full description",
  State: "in_review",
  BlockedReason: "",
  Comments: [
    {
      author: "agent:builder",
      body: "seam wired",
      createdAt: "2026-09-14T10:00:00Z",
    },
    {
      author: "user:alice",
      body: "looks good",
      createdAt: "2026-09-14T10:05:00Z",
    },
  ],
  ChangeRefs: [
    {
      kind: "commit",
      ref: "deadbeef",
      author: "agent:builder",
      createdAt: "2026-09-14T10:02:00Z",
    },
  ],
  Holder: "agent:builder",
  RunID: "run-9",
  statusHistory: [
    {
      fromState: "in_progress",
      toState: "in_review",
      principal: "agent:builder",
      occurredAt: "2026-09-14T10:01:00Z",
    },
  ],
};

const CHILDREN = [
  {
    id: "wi-2",
    projectId: "ns/demo",
    parentId: "wi-1",
    title: "sub a",
    state: "done",
    blockedReason: null,
    updatedAt: "2026-09-14T00:00:00Z",
  },
  {
    id: "wi-3",
    projectId: "ns/demo",
    parentId: "wi-1",
    title: "sub b",
    state: "todo",
    blockedReason: null,
    updatedAt: "2026-09-14T00:00:00Z",
  },
];

/** Squad roster (fleetlist.go FleetAgentList shape) for the rail AssigneeControl. */
const SQUAD = [
  { id: "ag-1", name: "agent:builder" },
  { id: "ag-2", name: "agent:reviewer" },
];

/** A backlog ticket — unheld, never dispatched. */
const BACKLOG_THREAD = { ...THREAD, State: "backlog", Holder: "", RunID: "" };

/** An unclaimed todo ticket already carrying a requested agent (ISI-4567 §1/§2.2). */
const TODO_THREAD = {
  ...THREAD,
  State: "todo",
  Holder: "",
  RunID: "",
  RequestedAgent: "agent:builder",
};

/** A mid-flight ticket — custody held, rail must stay read-only. */
const IN_PROGRESS_THREAD = { ...THREAD, State: "in_progress" };

/**
 * Re-run lanes (ISI-4809): a past-first-run ticket whose checkout has been
 * released — no live holder, so the liveness gate (ADR-0022 §8) re-opens the
 * assign control as a "Re-run with agent…" affordance. Each carries the
 * previously-requested agent to prove a SAME-agent re-run still fires.
 */
const IN_PROGRESS_UNHELD = {
  ...THREAD,
  State: "in_progress",
  Holder: "",
  RunID: "",
  RequestedAgent: "agent:builder",
};
const IN_REVIEW_UNHELD = {
  ...THREAD,
  State: "in_review",
  Holder: "",
  RunID: "",
  RequestedAgent: "agent:builder",
};
const DONE_UNHELD = {
  ...THREAD,
  State: "done",
  Holder: "",
  RunID: "",
  RequestedAgent: "agent:builder",
};

/**
 * ISI-7905: a thread where the run has already settled — no active RunID so the
 * composer's submit button is not locked. Use this for comment-posting tests that
 * do not want to exercise the run-active lock.
 */
const COMMENT_THREAD = { ...THREAD, RunID: "" };

const POSTED_COMMENT = {
  author: "user:me",
  body: "hello agents",
  createdAt: "2026-09-14T10:10:00Z",
};

/**
 * Route the stubbed fetch. `role` drives /api/session (fetchViewerRole); a POST to
 * …/comments returns `postStatus` (default 201 POSTED_COMMENT) and a POST to
 * …/dispatch returns `dispatchStatus` (default 200, ISI-4579). The thread GET is
 * STATEFUL: once a 201 post lands it returns THREAD + the posted comment, and once
 * a dispatch POST lands it returns the swapped RequestedAgent — mirroring the real
 * backend so the reconciling re-fetch keeps (not drops) server truth.
 */
function routeFetch(opts?: {
  thread?: Record<string, unknown>;
  threadStatus?: number;
  role?: string;
  postStatus?: number;
  dispatchStatus?: number;
  // ISI-5295: the apiserver tags a dispatch 409 with a `reason` so the console can
  // render branch-appropriate copy. Tests supply the exact error body to assert it.
  dispatchBody?: Record<string, unknown>;
  squad?: Array<{ id: string; name: string; role?: string }>;
  // ISI-8155: the /api/runs discovery feed the composer's presence-confirmed
  // run lock polls. Default = [] (today's fallthrough shape, discovery no-op);
  // the run-lock tests pass a LIVE row for the THREAD's holding run so the
  // lock is CONFIRMED, and the wedge tests pass terminal rows (or a
  // runsStatus) to drive the fail-open release.
  runs?: Array<{ id?: string; phase?: string; workItemRef?: string }>;
  runsStatus?: number;
}) {
  const threadBody = opts?.thread ?? THREAD;
  const squad = opts?.squad ?? SQUAD;
  const runs = opts?.runs ?? [];
  const runsStatus = opts?.runsStatus ?? 200;
  const baseComments = Array.isArray(threadBody.Comments)
    ? threadBody.Comments
    : [];
  const threadStatus = opts?.threadStatus ?? 200;
  const role = opts?.role ?? "viewer";
  const postStatus = opts?.postStatus ?? 201;
  const dispatchStatus = opts?.dispatchStatus ?? 200;
  let posted = false;
  let requestedAgent =
    typeof threadBody.RequestedAgent === "string"
      ? threadBody.RequestedAgent
      : null;
  fetchMock.mockImplementation((url: string, init?: RequestInit) => {
    const u = String(url);
    const method = (init?.method ?? "GET").toUpperCase();
    if (u.includes("/api/session")) {
      // /auth/me carries the caller's role as `globalRole` (ISI-4496), not `role`.
      return Promise.resolve(jsonResponse({ globalRole: role }));
    }
    if (u.includes("/api/squad/agents")) {
      return Promise.resolve(jsonResponse({ agents: squad }));
    }
    if (
      u.includes("/api/work-items/") &&
      u.includes("/comments") &&
      method === "POST"
    ) {
      if (postStatus === 201) posted = true;
      return Promise.resolve(
        postStatus === 201
          ? jsonResponse(POSTED_COMMENT, 201)
          : jsonResponse({ error: "x" }, postStatus),
      );
    }
    if (
      u.includes("/api/work-items/") &&
      u.includes("/dispatch") &&
      method === "POST"
    ) {
      const body = JSON.parse(String(init?.body ?? "{}")) as {
        agentId?: string;
      };
      if (dispatchStatus === 200 && typeof body.agentId === "string") {
        requestedAgent = body.agentId;
      }
      return Promise.resolve(
        dispatchStatus === 200
          ? jsonResponse({
              workItemId: threadBody.WorkItemID,
              fromState: threadBody.State,
              toState: threadBody.State,
              requestedAgent,
            })
          : jsonResponse(opts?.dispatchBody ?? { error: "x" }, dispatchStatus),
      );
    }
    if (u.includes("/api/work-items/")) {
      if (threadStatus !== 200) {
        return Promise.resolve(jsonResponse({ error: "x" }, threadStatus));
      }
      const body = posted
        ? { ...threadBody, Comments: [...baseComments, POSTED_COMMENT] }
        : threadBody;
      return Promise.resolve(
        jsonResponse(
          requestedAgent ? { ...body, RequestedAgent: requestedAgent } : body,
        ),
      );
    }
    if (u.includes("/api/runs")) {
      // ISI-8155: a non-200 feed exercises the fail-open path (the read
      // model alone must never latch the run lock).
      if (runsStatus !== 200) {
        return Promise.resolve(
          jsonResponse({ error: "feed down" }, runsStatus),
        );
      }
      return Promise.resolve(jsonResponse(runs));
    }
    if (u.includes("/work-items"))
      return Promise.resolve(jsonResponse(CHILDREN));
    return Promise.resolve(jsonResponse([], 200));
  });
}

afterEach(cleanup);
beforeEach(() => fetchMock.mockReset());

describe("TicketDetail", () => {
  it("renders the ticket header, description, activity and sub-tickets", async () => {
    routeFetch();
    render(<TicketDetail projectId="ns/demo" workItemId="wi-1" />);

    await waitFor(() =>
      expect(screen.getByTestId("detail-description")).toBeTruthy(),
    );

    expect(screen.getByText("ship the thing")).toBeTruthy();
    expect(
      within(screen.getByTestId("detail-description")).getByText(
        "the full description",
      ),
    ).toBeTruthy();

    // Activity: two comments + one event + one change, newest last.
    expect(screen.getAllByTestId("activity-comment")).toHaveLength(2);
    expect(screen.getByTestId("activity-event")).toBeTruthy();
    expect(screen.getByTestId("activity-change")).toBeTruthy();
    // Role pills differentiate agent vs user authors.
    const roles = screen
      .getAllByTestId("activity-role")
      .map((n) => n.textContent);
    expect(roles).toContain("agent");
    expect(roles).toContain("user");

    // Sub-tickets progress "1 of 2 done".
    expect(
      screen.getByTestId("detail-subtickets-progress").textContent,
    ).toContain("1 of 2 done");
    expect(screen.getAllByTestId("detail-subticket")).toHaveLength(2);

    // A viewer (default fail-closed role) sees the read-only composer + the
    // honest trace-pending surface (no faked writes).
    expect(screen.getByTestId("detail-composer-disabled")).toBeTruthy();
    expect(screen.getByTestId("detail-trace-pending")).toBeTruthy();
    // Run id shown in the sidebar.
    expect(
      within(screen.getByTestId("detail-run-trace")).getByText("run-9"),
    ).toBeTruthy();
  });

  it("renders the Agent run & trace row as agent name + run deep-link (ISI-4962)", async () => {
    routeFetch();
    render(<TicketDetail projectId="ns/demo" workItemId="wi-1" />);

    await waitFor(() =>
      expect(screen.getByTestId("detail-description")).toBeTruthy(),
    );

    // AC1: the row shows the holder's display name (principal prefix stripped,
    // ISI-4567) — never the raw "agent:builder" — plus the run id.
    const panel = screen.getByTestId("detail-run-trace");
    expect(within(panel).getByText("builder")).toBeTruthy();
    expect(within(panel).queryByText("agent:builder")).toBeNull();
    expect(within(panel).getByText("run-9")).toBeTruthy();

    // AC2: the row deep-links to the Run-detail route (same runHref convention
    // as the run-comment trace ribbon) — not a bare UUID paragraph.
    const row = within(panel).getByRole("link");
    expect(row.getAttribute("href")).toBe("/runs/run-9");

    // AC3: the full run id stays reachable on hover for debugging.
    expect(row.getAttribute("title")).toBe("Full run ID: run-9");
  });

  it("renders the newest agent comment as a GitHub-style run bubble (S3 anatomy)", async () => {
    routeFetch();
    render(<TicketDetail projectId="ns/demo" workItemId="wi-1" />);

    await waitFor(() =>
      expect(screen.getByTestId("detail-description")).toBeTruthy(),
    );

    // The agent comment carries the run meta strip: run-id + a LIVE status dot
    // (the fixture ticket is in_review — an in-flight Review phase — so the run
    // pulses) + a trace ribbon deep-linking to the internal Run-detail surface.
    const meta = screen.getByTestId("runcomment-meta");
    expect(within(meta).getByText("run-9")).toBeTruthy();
    expect(
      screen.getByTestId("runcomment-status").getAttribute("data-live"),
    ).toBe("true");
    const trace = screen.getByTestId("runcomment-trace");
    expect(trace.getAttribute("href")).toBe("/runs/run-9");
    expect(trace.textContent).toContain("View trace");

    // The human reply is a bubble too, but carries NO run meta (never fabricated).
    expect(screen.getAllByTestId("runcomment-meta")).toHaveLength(1);
  });

  it("renders older agent runs EXPANDED by default — no click-to-expand gate (ISI-5205)", async () => {
    // Two agent runs (builder older, reviewer newest) + a human reply. The board
    // reported "user has to click to see the agent's message": the OLD default hid
    // older agent runs behind a runcomment-collapsed button showing only a snippet.
    routeFetch({
      thread: {
        ...THREAD,
        Comments: [
          {
            author: "agent:builder",
            body: "wired the seam",
            createdAt: "2026-09-14T10:00:00Z",
          },
          {
            author: "agent:reviewer",
            body: "reviewed it",
            createdAt: "2026-09-14T10:03:00Z",
          },
          {
            author: "user:alice",
            body: "looks good",
            createdAt: "2026-09-14T10:05:00Z",
          },
        ],
      },
    });
    render(<TicketDetail projectId="ns/demo" workItemId="wi-1" />);
    await waitFor(() =>
      expect(screen.getByTestId("detail-description")).toBeTruthy(),
    );

    // No agent run is behind a click-to-expand button — the gate is gone.
    expect(screen.queryByTestId("runcomment-collapsed")).toBeNull();

    // The OLDER agent's narration is on screen immediately (ProgressBody), not
    // hidden behind a snippet button — this is the whole point of S2.
    expect(screen.getByText("wired the seam")).toBeTruthy();
    expect(screen.getByText("reviewed it")).toBeTruthy();

    // The collapse affordance is still offered on the older agent run so a long
    // thread can be tamed by hand — the option remains, only the default flipped.
    expect(
      screen.getAllByRole("button", { name: "Collapse run" }).length,
    ).toBeGreaterThan(0);
  });

  it("keeps the collapse affordance working — clicking − re-collapses an older run (ISI-5205)", async () => {
    routeFetch({
      thread: {
        ...THREAD,
        Comments: [
          {
            author: "agent:builder",
            body: "wired the seam",
            createdAt: "2026-09-14T10:00:00Z",
          },
          {
            author: "agent:reviewer",
            body: "reviewed it",
            createdAt: "2026-09-14T10:03:00Z",
          },
        ],
      },
    });
    render(<TicketDetail projectId="ns/demo" workItemId="wi-1" />);
    await waitFor(() =>
      expect(screen.getByTestId("detail-description")).toBeTruthy(),
    );

    // Older run opens expanded; collapsing it re-shows the one-line summary button.
    expect(screen.queryByTestId("runcomment-collapsed")).toBeNull();
    fireEvent.click(screen.getAllByRole("button", { name: "Collapse run" })[0]);
    expect(screen.getByTestId("runcomment-collapsed")).toBeTruthy();
  });

  it("shows the poster's name with the agent:/user: prefix stripped (ISI-4567)", async () => {
    routeFetch();
    render(<TicketDetail projectId="ns/demo" workItemId="wi-1" />);

    await waitFor(() =>
      expect(screen.getByTestId("detail-description")).toBeTruthy(),
    );

    // Every comment bubble headers the bare name — "builder"/"alice", never the
    // raw principal "agent:builder"/"user:alice" (displayName strip, wired into
    // the header, not just unit-tested on the helper).
    const bubbles = screen.getAllByTestId("activity-comment");
    const headers = bubbles.map((b) => b.querySelector("strong")?.textContent);
    expect(headers).toContain("builder");
    expect(headers).toContain("alice");
    expect(headers).not.toContain("agent:builder");
    expect(headers).not.toContain("user:alice");
  });

  it("paints each agent its own hue and leaves humans on the accent (ISI-4706)", async () => {
    // Two distinct agents + a human. Wiring test, not a helper test: it pins that
    // the per-agent hue actually reaches the rendered <li> as --ksq-author-hue —
    // the CSS half a Vitest helper-only test can't see. builder is the OLDER agent
    // (collapsed path) and reviewer the latest (open path), so both render paths
    // are exercised.
    routeFetch({
      thread: {
        ...THREAD,
        Comments: [
          {
            author: "agent:builder",
            body: "seam wired",
            createdAt: "2026-09-14T10:00:00Z",
          },
          {
            author: "agent:reviewer",
            body: "lgtm",
            createdAt: "2026-09-14T10:03:00Z",
          },
          {
            author: "user:alice",
            body: "looks good",
            createdAt: "2026-09-14T10:05:00Z",
          },
        ],
      },
    });
    render(<TicketDetail projectId="ns/demo" workItemId="wi-1" />);
    await waitFor(() =>
      expect(screen.getByTestId("detail-description")).toBeTruthy(),
    );

    const hueOf = (el: Element) =>
      (el as HTMLElement).style.getPropertyValue("--ksq-author-hue").trim();
    const [builder, reviewer, alice] =
      screen.getAllByTestId("activity-comment");

    // Each agent bubble carries a numeric hue; the two agents differ.
    expect(hueOf(builder)).toMatch(/^\d+$/);
    expect(hueOf(reviewer)).toMatch(/^\d+$/);
    expect(hueOf(builder)).not.toBe(hueOf(reviewer));
    // The human bubble carries no per-agent hue — the accent CSS owns it.
    expect(hueOf(alice)).toBe("");
  });

  it("lays out the ISI-4447 redesign: header card + pinned rail with Properties and Sub-tickets status", async () => {
    routeFetch();
    render(<TicketDetail projectId="ns/demo" workItemId="wi-1" />);

    await waitFor(() =>
      expect(screen.getByTestId("detail-header")).toBeTruthy(),
    );

    // Header + Description live in one card at the top of the main column.
    const header = screen.getByTestId("detail-header");
    expect(within(header).getByText("ship the thing")).toBeTruthy();
    expect(within(header).getByTestId("detail-description")).toBeTruthy();

    // Right-rail Properties expose all seven fields; the ones the M1.5 read model
    // doesn't carry yet render an honest em-dash, never a fabricated value.
    expect(
      within(screen.getByTestId("prop-project")).getByText("ns/demo"),
    ).toBeTruthy();
    for (const id of [
      "prop-priority",
      "prop-workmode",
      "prop-parent",
      "prop-labels",
    ]) {
      expect(screen.getByTestId(id).textContent).toContain("—");
    }

    // Sub-tickets STATUS card (rail): roll-up + progress bar + three count tiles.
    const statusCard = screen.getByTestId("detail-subticket-status");
    expect(
      within(statusCard).getByTestId("detail-subticket-summary").textContent,
    ).toContain("1 of 2 done");
    const bar = within(statusCard).getByTestId("detail-progressbar");
    expect(bar.getAttribute("aria-valuenow")).toBe("1");
    expect(bar.getAttribute("aria-valuemax")).toBe("2");
    expect(
      within(screen.getByTestId("detail-count-done")).getByText("1"),
    ).toBeTruthy();
    expect(
      within(screen.getByTestId("detail-count-inprogress")).getByText("0"),
    ).toBeTruthy();
    expect(
      within(screen.getByTestId("detail-count-todo")).getByText("1"),
    ).toBeTruthy();
    expect(screen.getByTestId("detail-add-subticket")).toBeTruthy();
  });

  it("degrades honestly to not-available on a 404", async () => {
    routeFetch({ threadStatus: 404 });
    render(<TicketDetail projectId="ns/demo" workItemId="missing" />);
    await waitFor(() =>
      expect(screen.getByTestId("detail-unavailable")).toBeTruthy(),
    );
    expect(screen.queryByTestId("detail-description")).toBeNull();
  });

  it("shows an error state (not a blank page) on a 500", async () => {
    routeFetch({ threadStatus: 500 });
    render(<TicketDetail projectId="ns/demo" workItemId="wi-1" />);
    await waitFor(() =>
      expect(screen.getByTestId("detail-error")).toBeTruthy(),
    );
  });

  it("lets a contributor post a comment (optimistic append + reconciling refetch)", async () => {
    routeFetch({ role: "contributor", thread: COMMENT_THREAD });
    render(<TicketDetail projectId="ns/demo" workItemId="wi-1" />);

    // Contributor gets the LIVE composer, not the read-only surface.
    await waitFor(() =>
      expect(screen.getByTestId("detail-composer")).toBeTruthy(),
    );
    expect(screen.queryByTestId("detail-composer-disabled")).toBeNull();

    fireEvent.change(screen.getByTestId("detail-composer-input"), {
      target: { value: "hello agents" },
    });
    fireEvent.click(screen.getByTestId("detail-composer-submit"));

    // The posted comment appears and survives the reconciling re-fetch (3 total).
    await waitFor(() =>
      expect(screen.getAllByTestId("activity-comment")).toHaveLength(3),
    );
    expect(screen.getByText("hello agents")).toBeTruthy();
    // Input cleared after a successful post.
    expect(
      (screen.getByTestId("detail-composer-input") as HTMLTextAreaElement)
        .value,
    ).toBe("");
  });

  it("keeps the honest gap copy when the endpoint isn't wired (POST 404)", async () => {
    routeFetch({
      role: "contributor",
      postStatus: 404,
      thread: COMMENT_THREAD,
    });
    render(<TicketDetail projectId="ns/demo" workItemId="wi-1" />);

    await waitFor(() =>
      expect(screen.getByTestId("detail-composer")).toBeTruthy(),
    );
    fireEvent.change(screen.getByTestId("detail-composer-input"), {
      target: { value: "hello agents" },
    });
    fireEvent.click(screen.getByTestId("detail-composer-submit"));

    // Falls back to the read-only surface with honest "not wired here" copy.
    await waitFor(() =>
      expect(screen.getByTestId("detail-composer-disabled")).toBeTruthy(),
    );
    expect(screen.getByText(/isn.t wired here/)).toBeTruthy();
    // No fabricated comment was appended.
    expect(screen.getAllByTestId("activity-comment")).toHaveLength(2);
  });

  it("surfaces an inline error on a non-404 4xx and keeps the composer usable", async () => {
    routeFetch({
      role: "contributor",
      postStatus: 400,
      thread: COMMENT_THREAD,
    });
    render(<TicketDetail projectId="ns/demo" workItemId="wi-1" />);

    await waitFor(() =>
      expect(screen.getByTestId("detail-composer")).toBeTruthy(),
    );
    fireEvent.change(screen.getByTestId("detail-composer-input"), {
      target: { value: "hello agents" },
    });
    fireEvent.click(screen.getByTestId("detail-composer-submit"));

    await waitFor(() =>
      expect(screen.getByTestId("detail-composer-error")).toBeTruthy(),
    );
    // Composer stays live so the caller can retry (not swapped to read-only).
    expect(screen.getByTestId("detail-composer")).toBeTruthy();
    expect(screen.getAllByTestId("activity-comment")).toHaveLength(2);
  });

  // ---- ISI-7905: run-active composer lock ----

  it("disables the submit button and shows run-active message when a run is live", async () => {
    // Default THREAD has State=in_review + RunID=run-9, and the runs feed
    // CONFIRMS run-9 live (ISI-8155 presence) → threadRunActive=true.
    routeFetch({
      role: "contributor",
      runs: [{ id: "run-9", phase: "Running", workItemRef: "wi-1" }],
    });
    render(<TicketDetail projectId="ns/demo" workItemId="wi-1" />);

    await waitFor(() =>
      expect(screen.getByTestId("detail-composer")).toBeTruthy(),
    );
    // Presence-confirmed: the lock engages once the /api/runs poll resolves —
    // never from the read model alone (ISI-8155).
    await waitFor(() =>
      expect(screen.getByTestId("detail-composer-run-active")).toBeTruthy(),
    );
    // Submit button is disabled while the run is live.
    expect(
      (screen.getByTestId("detail-composer-submit") as HTMLButtonElement)
        .disabled,
    ).toBe(true);
    // Run-active notice and KillRun arm button are visible.
    expect(screen.getByTestId("detail-composer-run-active")).toBeTruthy();
    expect(screen.getByTestId("kill-arm")).toBeTruthy();
    expect(screen.getByText(/An agent run is in progress/)).toBeTruthy();
  });

  it("clicking submit while a run is active does not post a comment", async () => {
    routeFetch({
      role: "contributor",
      runs: [{ id: "run-9", phase: "Running", workItemRef: "wi-1" }],
    });
    render(<TicketDetail projectId="ns/demo" workItemId="wi-1" />);

    await waitFor(() =>
      expect(screen.getByTestId("detail-composer")).toBeTruthy(),
    );
    // Wait for the presence-confirmed lock to engage (ISI-8155) — the sneaky
    // click must land while the run is CONFIRMED live.
    await waitFor(() =>
      expect(screen.getByTestId("detail-composer-run-active")).toBeTruthy(),
    );
    fireEvent.change(screen.getByTestId("detail-composer-input"), {
      target: { value: "sneaky comment" },
    });
    // Click the submit button (it is disabled; the click should be a no-op).
    fireEvent.click(screen.getByTestId("detail-composer-submit"));

    // Comment count stays at the original 2 — nothing was posted.
    expect(screen.getAllByTestId("activity-comment")).toHaveLength(2);
  });

  // ---- ISI-8155: wedged read model fails open (ticket-surface #1118 parity) ----

  it("a terminal linked run does not lock the composer (wedged read model)", async () => {
    // The exact board-reported wedge: lane in_progress + a linked RunID whose
    // run is TERMINAL in the runs feed (settle deliberately leaves a
    // succeeded ticket in_progress awaiting the human's move). The read model
    // alone must not latch the lock — presence confirms, else it fails open.
    routeFetch({
      role: "contributor",
      thread: { ...THREAD, State: "in_progress", RunID: "run-9" },
      runs: [{ id: "run-9", phase: "Succeeded", workItemRef: "wi-1" }],
    });
    render(<TicketDetail projectId="ns/demo" workItemId="wi-1" />);

    await waitFor(() =>
      expect(screen.getByTestId("detail-composer")).toBeTruthy(),
    );
    fireEvent.change(screen.getByTestId("detail-composer-input"), {
      target: { value: "wedge cleared" },
    });
    await waitFor(() =>
      expect(
        (screen.getByTestId("detail-composer-submit") as HTMLButtonElement)
          .disabled,
      ).toBe(false),
    );
    // Nothing is live: no run-active notice, no KillRun arm.
    expect(screen.queryByTestId("detail-composer-run-active")).toBeNull();
    expect(screen.queryByTestId("kill-arm")).toBeNull();
  });

  it("an unreachable runs feed fails open — the read model alone never locks", async () => {
    routeFetch({
      role: "contributor",
      thread: { ...THREAD, State: "in_progress", RunID: "run-9" },
      runsStatus: 503,
    });
    render(<TicketDetail projectId="ns/demo" workItemId="wi-1" />);

    await waitFor(() =>
      expect(screen.getByTestId("detail-composer")).toBeTruthy(),
    );
    fireEvent.change(screen.getByTestId("detail-composer-input"), {
      target: { value: "feed down" },
    });
    await waitFor(() =>
      expect(
        (screen.getByTestId("detail-composer-submit") as HTMLButtonElement)
          .disabled,
      ).toBe(false),
    );
    expect(screen.queryByTestId("detail-composer-run-active")).toBeNull();
  });

  // ---- Composer Comment-&-assign (ISI-4567 §2.3 / ISI-4579) ----

  it("Comment & assign chains the comment POST then the dispatch POST, in order", async () => {
    routeFetch({ role: "contributor", thread: BACKLOG_THREAD });
    render(<TicketDetail projectId="ns/demo" workItemId="wi-1" />);

    await waitFor(() =>
      expect(screen.getByTestId("detail-composer")).toBeTruthy(),
    );
    // The composer's own roster select loads beside Comment (rail renders one
    // too — both draw from GET /api/squad/agents, hence TWO reviewer options).
    await waitFor(() =>
      expect(
        screen.getAllByRole("option", { name: "agent:reviewer" }),
      ).toHaveLength(2),
    );
    fireEvent.change(screen.getByTestId("detail-composer-input"), {
      target: { value: "hello agents" },
    });
    fireEvent.change(screen.getByTestId("detail-composer-assignee"), {
      target: { value: "agent:reviewer" },
    });
    fireEvent.click(screen.getByTestId("detail-composer-submit-assign"));

    // The comment landed and survives the reconciling re-fetch (3 total).
    await waitFor(() =>
      expect(screen.getAllByTestId("activity-comment")).toHaveLength(3),
    );
    expect(screen.getByText("hello agents")).toBeTruthy();
    // Sequential, in order: comments POST strictly BEFORE dispatch POST, and
    // the dispatch carried the picked agent NAME (ISI-4501 wire contract).
    const seq = fetchMock.mock.calls.map(([u, init]) => ({
      u: String(u),
      method: (init?.method ?? "GET").toUpperCase(),
    }));
    const commentIdx = seq.findIndex(
      (c) => c.u.includes("/comments") && c.method === "POST",
    );
    const dispatchIdx = seq.findIndex(
      (c) => c.u.includes("/dispatch") && c.method === "POST",
    );
    expect(commentIdx).toBeGreaterThanOrEqual(0);
    expect(dispatchIdx).toBeGreaterThan(commentIdx);
    expect(fetchMock.mock.calls[dispatchIdx][1]?.body).toBe(
      JSON.stringify({ agentId: "agent:reviewer" }),
    );
    // The re-fetch surfaces the stamped requested agent on the rail select.
    await waitFor(() =>
      expect(
        (screen.getByTestId("detail-assignee-select") as HTMLSelectElement)
          .value,
      ).toBe("agent:reviewer"),
    );
  });

  // ---- ISI-6290: the explicit dropdown pick drives the dispatch ----

  it("an armed pick + the PRIMARY Comment submit dispatches the picked agent (ISI-6290 repro)", async () => {
    // The board repro: a parked ticket whose stale requested agent is "tess".
    // The human comments, picks "john" in the dropdown, hits the primary
    // Comment submit — before ISI-6290 the pick was silently ignored and the
    // comment nudge alone re-ran the STALE agent (no dispatch POST at all; the
    // operator minted tess's Run). The pick must reach /dispatch as agentId.
    routeFetch({
      role: "contributor",
      thread: { ...IN_PROGRESS_UNHELD, RequestedAgent: "tess" },
      squad: [
        { id: "ag-1", name: "tess" },
        { id: "ag-2", name: "john", role: "Product Manager" },
      ],
    });
    render(<TicketDetail projectId="ns/demo" workItemId="wi-1" />);

    await waitFor(() =>
      expect(screen.getByTestId("detail-composer")).toBeTruthy(),
    );
    // Both selects (composer + rail) list the roster — wait for the load.
    await waitFor(() =>
      expect(screen.getAllByRole("option", { name: "tess" })).toHaveLength(2),
    );
    fireEvent.change(screen.getByTestId("detail-composer-input"), {
      target: { value: "john please take this one" }, // plain body — no @mention
    });
    fireEvent.change(screen.getByTestId("detail-composer-assignee"), {
      target: { value: "john" },
    });
    fireEvent.click(screen.getByTestId("detail-composer-submit"));

    // The comment landed (3 total after the reconciling re-fetch)…
    await waitFor(() =>
      expect(screen.getAllByTestId("activity-comment")).toHaveLength(3),
    );
    // …then the dispatch POST fired with the PICKED name, comment first.
    const seq = fetchMock.mock.calls.map(([u, init]) => ({
      u: String(u),
      method: (init?.method ?? "GET").toUpperCase(),
    }));
    const commentIdx = seq.findIndex(
      (c) => c.u.includes("/comments") && c.method === "POST",
    );
    const dispatchIdx = seq.findIndex(
      (c) => c.u.includes("/dispatch") && c.method === "POST",
    );
    expect(commentIdx).toBeGreaterThanOrEqual(0);
    expect(dispatchIdx).toBeGreaterThan(commentIdx);
    expect(fetchMock.mock.calls[dispatchIdx][1]?.body).toBe(
      JSON.stringify({ agentId: "john" }),
    );
  });

  it("an armed pick beats a typed @mention — the explicit select wins (ISI-6290)", async () => {
    // ISI-5281 made the typed body drive dispatch; ISI-6290 ranks the gestures:
    // an explicit dropdown pick outranks prose. A body resolving exactly one
    // @tess mention must NOT hijack a john pick armed in the select.
    routeFetch({
      role: "contributor",
      thread: BACKLOG_THREAD,
      squad: [
        { id: "ag-1", name: "tess" },
        { id: "ag-2", name: "john", role: "Product Manager" },
      ],
    });
    render(<TicketDetail projectId="ns/demo" workItemId="wi-1" />);

    await waitFor(() =>
      expect(screen.getByTestId("detail-composer")).toBeTruthy(),
    );
    await waitFor(() =>
      expect(screen.getAllByRole("option", { name: "tess" })).toHaveLength(2),
    );
    fireEvent.change(screen.getByTestId("detail-composer-input"), {
      target: { value: "@tess can you hand this over to john" },
    });
    fireEvent.change(screen.getByTestId("detail-composer-assignee"), {
      target: { value: "john" },
    });
    fireEvent.click(screen.getByTestId("detail-composer-submit"));

    await waitFor(() =>
      expect(
        fetchMock.mock.calls.some(
          ([u, init]) =>
            String(u).includes("/dispatch") &&
            (init?.method ?? "GET").toUpperCase() === "POST",
        ),
      ),
    );
    const dispatches = fetchMock.mock.calls.filter(
      ([u, init]) =>
        String(u).includes("/dispatch") &&
        (init?.method ?? "GET").toUpperCase() === "POST",
    );
    // Exactly one dispatch — to the PICK, never the mentioned agent.
    expect(dispatches).toHaveLength(1);
    expect(dispatches[0]?.[1]?.body).toBe(JSON.stringify({ agentId: "john" }));
  });

  it("labels the composer assign dropdown role — name, matching the rail (ISI-4807)", async () => {
    // Give one roster agent a role: the composer <option> must read "role — name"
    // (agentOptionLabel), not the bare name PR #581 left behind on this dropdown.
    routeFetch({
      role: "contributor",
      thread: BACKLOG_THREAD,
      squad: [
        { id: "ag-1", name: "agent:builder", role: "Engineer" },
        { id: "ag-2", name: "agent:reviewer" },
      ],
    });
    render(<TicketDetail projectId="ns/demo" workItemId="wi-1" />);

    await waitFor(() =>
      expect(screen.getByTestId("detail-composer")).toBeTruthy(),
    );
    const composer = screen.getByTestId("detail-composer-assignee");
    // Roled agent renders "Engineer — agent:builder"; a role-less agent stays bare.
    await waitFor(() =>
      expect(
        within(composer).getByRole("option", {
          name: "Engineer — agent:builder",
        }),
      ).toBeTruthy(),
    );
    expect(
      within(composer).getByRole("option", { name: "agent:reviewer" }),
    ).toBeTruthy();
    // The wire value stays the bare NAME (ISI-4501 dispatch contract), not the label.
    expect(
      (
        within(composer).getByRole("option", {
          name: "Engineer — agent:builder",
        }) as HTMLOptionElement
      ).value,
    ).toBe("agent:builder");
  });

  it("keeps the comment + inline error when the assign half 403s (never loses the text)", async () => {
    routeFetch({
      role: "contributor",
      thread: BACKLOG_THREAD,
      dispatchStatus: 403,
    });
    render(<TicketDetail projectId="ns/demo" workItemId="wi-1" />);

    await waitFor(() =>
      expect(screen.getByTestId("detail-composer")).toBeTruthy(),
    );
    await waitFor(() =>
      expect(
        screen.getAllByRole("option", { name: "agent:reviewer" }),
      ).toHaveLength(2),
    );
    fireEvent.change(screen.getByTestId("detail-composer-input"), {
      target: { value: "hello agents" },
    });
    fireEvent.change(screen.getByTestId("detail-composer-assignee"), {
      target: { value: "agent:reviewer" },
    });
    fireEvent.click(screen.getByTestId("detail-composer-submit-assign"));

    // The comment half LANDED — it stays in the thread (the human's text is
    // kept as a posted comment, not rolled back with the failed assign).
    await waitFor(() =>
      expect(screen.getAllByTestId("activity-comment")).toHaveLength(3),
    );
    expect(screen.getByText("hello agents")).toBeTruthy();
    // The assign error mirrors the rail's 403 copy inline…
    const err = await screen.findByTestId("detail-composer-assign-error");
    expect(err.textContent).toBe(
      "That agent isn't a member of this project's team.",
    );
    // …and the assign button did NOT latch off (unlike the 501 arm): it is
    // disabled here only because the posted comment cleared the textbox.
    expect(screen.getByTestId("detail-composer")).toBeTruthy();
    expect(
      (screen.getByTestId("detail-composer-submit-assign") as HTMLButtonElement)
        .disabled,
    ).toBe(true);
    // Re-arm with fresh text → the assign control comes back (no latch).
    fireEvent.change(screen.getByTestId("detail-composer-input"), {
      target: { value: "retry assign" },
    });
    await waitFor(() =>
      expect(
        (
          screen.getByTestId(
            "detail-composer-submit-assign",
          ) as HTMLButtonElement
        ).disabled,
      ).toBe(false),
    );
  });

  it("degrades honestly when the assign half 501s: assign button off, composer still posts", async () => {
    routeFetch({
      role: "contributor",
      thread: BACKLOG_THREAD,
      dispatchStatus: 501,
    });
    render(<TicketDetail projectId="ns/demo" workItemId="wi-1" />);

    await waitFor(() =>
      expect(screen.getByTestId("detail-composer")).toBeTruthy(),
    );
    await waitFor(() =>
      expect(
        screen.getAllByRole("option", { name: "agent:reviewer" }),
      ).toHaveLength(2),
    );
    fireEvent.change(screen.getByTestId("detail-composer-input"), {
      target: { value: "hello agents" },
    });
    fireEvent.change(screen.getByTestId("detail-composer-assignee"), {
      target: { value: "agent:reviewer" },
    });
    fireEvent.click(screen.getByTestId("detail-composer-submit-assign"));

    // Comment kept; honest not-hosted copy inline; JUST the assign button
    // latches off — the plain Comment path still works afterwards.
    await waitFor(() =>
      expect(screen.getAllByTestId("activity-comment")).toHaveLength(3),
    );
    const err = await screen.findByTestId("detail-composer-assign-error");
    expect(err.textContent).toBe(
      "Assigning agents isn't hosted on this deployment yet.",
    );
    expect(
      (screen.getByTestId("detail-composer-submit-assign") as HTMLButtonElement)
        .disabled,
    ).toBe(true);
    fireEvent.change(screen.getByTestId("detail-composer-input"), {
      target: { value: "still here" },
    });
    fireEvent.click(screen.getByTestId("detail-composer-submit"));
    await waitFor(() =>
      expect(
        (screen.getByTestId("detail-composer-input") as HTMLTextAreaElement)
          .value,
      ).toBe(""),
    );
  });

  // ---- Rail AssigneeControl (ISI-4567 §2.2 assign-where-legal + §2.4 display) ----

  it("renders the assignee select for a contributor on a BACKLOG ticket", async () => {
    routeFetch({ role: "contributor", thread: BACKLOG_THREAD });
    render(<TicketDetail projectId="ns/demo" workItemId="wi-1" />);

    const select = await screen.findByTestId("detail-assignee-select");
    expect(screen.queryByTestId("detail-holder")).toBeNull();
    // No requested agent yet → the honest placeholder, never a fabricated name.
    await screen.findByText("Assign agent…");
    expect((select as HTMLSelectElement).value).toBe("");
    // Backlog hint copy (§2.2): assign == dispatch == start.
    expect(
      screen.getByText("Assigning dispatches the agent to start this ticket."),
    ).toBeTruthy();
    // The roster options come from GET /api/squad/agents. The composer renders
    // its own select from the same roster (ISI-4579), so scope to the rail.
    expect(
      await within(select).findByRole("option", { name: "agent:reviewer" }),
    ).toBeTruthy();
  });

  it("renders the assignee select for a contributor on a TODO ticket, value = the requested agent", async () => {
    routeFetch({ role: "contributor", thread: TODO_THREAD });
    render(<TicketDetail projectId="ns/demo" workItemId="wi-1" />);

    const select = await screen.findByTestId("detail-assignee-select");
    // The select's VALUE reflects reality: the pre-claim requested agent…
    await waitFor(() =>
      expect((select as HTMLSelectElement).value).toBe("agent:builder"),
    );
    // …labelled honestly as a request, not a claim.
    expect(screen.getByText("Requested: agent:builder")).toBeTruthy();
    // Todo hint copy (§2.2) + the dispatch-pending marker (§2.4).
    expect(
      screen.getByText("Assignment applies before the agent starts."),
    ).toBeTruthy();
    expect(
      screen.getByTestId("detail-requested-pending").textContent,
    ).toContain("dispatch pending");
  });

  it("keeps in_progress read-only: holder display + Kill/re-dispatch hint, no select", async () => {
    routeFetch({ role: "contributor", thread: IN_PROGRESS_THREAD });
    render(<TicketDetail projectId="ns/demo" workItemId="wi-1" />);

    await waitFor(() =>
      expect(screen.getByTestId("detail-holder")).toBeTruthy(),
    );
    expect(screen.queryByTestId("detail-assignee-select")).toBeNull();
    expect(
      within(screen.getByTestId("detail-holder")).getByText("agent:builder"),
    ).toBeTruthy();
    expect(
      screen.getByText("Agent changes use the Kill + re-dispatch flow."),
    ).toBeTruthy();
  });

  it("re-assigns a todo ticket: the pick POSTs dispatch and the re-fetch shows the swap", async () => {
    routeFetch({ role: "contributor", thread: TODO_THREAD });
    render(<TicketDetail projectId="ns/demo" workItemId="wi-1" />);

    const select = await screen.findByTestId("detail-assignee-select");
    await waitFor(() =>
      expect((select as HTMLSelectElement).value).toBe("agent:builder"),
    );

    fireEvent.change(select, { target: { value: "agent:reviewer" } });

    // The dispatch verb fired exactly once, with the picked agent NAME.
    const dispatchCalls = fetchMock.mock.calls.filter(([u]) =>
      String(u).includes("/dispatch"),
    );
    expect(dispatchCalls).toHaveLength(1);
    expect(dispatchCalls[0][1]?.body).toBe(
      JSON.stringify({ agentId: "agent:reviewer" }),
    );
    // …and the reconciling thread re-fetch surfaces the swapped requested agent —
    // the select's value can only become agent:reviewer via server truth.
    await waitFor(() =>
      expect(
        (screen.getByTestId("detail-assignee-select") as HTMLSelectElement)
          .value,
      ).toBe("agent:reviewer"),
    );
    expect(screen.getByText("Requested: agent:reviewer")).toBeTruthy();
  });

  it("keeps a viewer read-only: neither the assignee select nor the status select renders", async () => {
    routeFetch({ role: "viewer", thread: TODO_THREAD });
    render(<TicketDetail projectId="ns/demo" workItemId="wi-1" />);

    // Viewer on an unclaimed todo with a requested agent → §2.4 read-only display.
    const requested = await screen.findByTestId("detail-requested");
    expect(requested.textContent).toContain("Requested: agent:builder");
    expect(requested.textContent).toContain("dispatch pending");
    // Neither rail write control renders for a viewer (fail-closed, §12.3).
    expect(screen.queryByTestId("detail-assignee-select")).toBeNull();
    expect(screen.queryByTestId("detail-status-select")).toBeNull();
  });

  // ---- Re-run affordance on past-first-run tickets (ISI-4809, ADR-0022 §8) ----

  for (const thread of [IN_PROGRESS_UNHELD, IN_REVIEW_UNHELD, DONE_UNHELD]) {
    it(`surfaces the Re-run picker on an unheld ${thread.State} ticket (liveness gate, not lane)`, async () => {
      routeFetch({ role: "contributor", thread });
      render(<TicketDetail projectId="ns/demo" workItemId="wi-1" />);

      const select = await screen.findByTestId("detail-assignee-select");
      // No read-only holder display — the checkout is released.
      expect(screen.queryByTestId("detail-holder")).toBeNull();
      // Re-run copy, not the first-run "Assign agent…" placeholder, and the
      // value parks on the placeholder so a same-agent re-pick still fires.
      await screen.findByText("Re-run with agent…");
      expect((select as HTMLSelectElement).value).toBe("");
      expect(
        screen.getByText(
          "Re-running dispatches the agent to work this ticket again.",
        ),
      ).toBeTruthy();
      // The full roster is pickable (including the past agent).
      expect(
        await within(select).findByRole("option", { name: "agent:builder" }),
      ).toBeTruthy();
    });
  }

  it("keeps a LIVE-held done-lane ticket read-only: Kill/re-dispatch hint, no picker", async () => {
    // Holder set on a terminal lane → still live custody, so the gate stays shut
    // regardless of lane (ISI-4809 §1: the mirror of the backend live-holder 409).
    routeFetch({ role: "contributor", thread: { ...THREAD, State: "done" } });
    render(<TicketDetail projectId="ns/demo" workItemId="wi-1" />);

    await waitFor(() =>
      expect(screen.getByTestId("detail-holder")).toBeTruthy(),
    );
    expect(screen.queryByTestId("detail-assignee-select")).toBeNull();
    expect(
      within(screen.getByTestId("detail-holder")).getByText("agent:builder"),
    ).toBeTruthy();
    expect(
      screen.getByText("Agent changes use the Kill + re-dispatch flow."),
    ).toBeTruthy();
  });

  it("re-runs the SAME agent: re-picking the past agent still POSTs dispatch (regression)", async () => {
    routeFetch({ role: "contributor", thread: DONE_UNHELD });
    render(<TicketDetail projectId="ns/demo" workItemId="wi-1" />);

    const select = await screen.findByTestId("detail-assignee-select");
    // Value parks on the placeholder even though agent:builder ran first — this
    // is exactly what lets the same-agent re-pick emit a change (ISI-4809 §3).
    await waitFor(() => expect((select as HTMLSelectElement).value).toBe(""));

    fireEvent.change(select, { target: { value: "agent:builder" } });

    // The re-run fired the dispatch verb for the SAME agent — no silent no-op.
    const dispatchCalls = fetchMock.mock.calls.filter(([u]) =>
      String(u).includes("/dispatch"),
    );
    expect(dispatchCalls).toHaveLength(1);
    expect(dispatchCalls[0][1]?.body).toBe(
      JSON.stringify({ agentId: "agent:builder" }),
    );
  });

  it("re-run 409: a conflict surfaces the inline error and re-syncs the thread", async () => {
    // A live run was minted under us between load and pick → backend 409s. The
    // control must show the honest error and re-fetch (unchanged 409 handling).
    routeFetch({
      role: "contributor",
      thread: DONE_UNHELD,
      dispatchStatus: 409,
    });
    render(<TicketDetail projectId="ns/demo" workItemId="wi-1" />);

    const select = await screen.findByTestId("detail-assignee-select");
    await waitFor(() => expect((select as HTMLSelectElement).value).toBe(""));

    const threadCallsBefore = fetchMock.mock.calls.filter(
      ([u]) =>
        String(u).includes("/api/work-items/") && String(u).includes("wi-1"),
    ).length;

    fireEvent.change(select, { target: { value: "agent:reviewer" } });

    // Inline error rendered (not a blank swallow)…
    await screen.findByTestId("detail-assignee-error");
    // …and the reconciling re-fetch ran (a 409 means the lane moved under us).
    await waitFor(() => {
      const after = fetchMock.mock.calls.filter(
        ([u]) =>
          String(u).includes("/api/work-items/") && String(u).includes("wi-1"),
      ).length;
      expect(after).toBeGreaterThan(threadCallsBefore);
    });
  });

  it("409 live_run: copy names the live run and the kill-first remedy (ISI-5295)", async () => {
    // The reported bug's genuine-conflict case: a run is actively working. The copy
    // must tell the user to kill it first, not the vague "moved underneath you".
    routeFetch({
      role: "contributor",
      thread: DONE_UNHELD,
      dispatchStatus: 409,
      dispatchBody: {
        error: "coord: state transition conflict: live run",
        reason: "live_run",
      },
    });
    render(<TicketDetail projectId="ns/demo" workItemId="wi-1" />);

    const select = await screen.findByTestId("detail-assignee-select");
    await waitFor(() => expect((select as HTMLSelectElement).value).toBe(""));
    fireEvent.change(select, { target: { value: "agent:reviewer" } });

    const err = await screen.findByTestId("detail-assignee-error");
    expect(err.textContent ?? "").toMatch(/already in progress/i);
    expect(err.textContent ?? "").toMatch(/kill/i);
  });

  it("409 concurrent_change: copy is the re-sync-and-retry message (ISI-5295)", async () => {
    routeFetch({
      role: "contributor",
      thread: DONE_UNHELD,
      dispatchStatus: 409,
      dispatchBody: {
        error: "coord: state transition conflict: concurrent lane change",
        reason: "concurrent_change",
      },
    });
    render(<TicketDetail projectId="ns/demo" workItemId="wi-1" />);

    const select = await screen.findByTestId("detail-assignee-select");
    await waitFor(() => expect((select as HTMLSelectElement).value).toBe(""));
    fireEvent.change(select, { target: { value: "agent:reviewer" } });

    const err = await screen.findByTestId("detail-assignee-error");
    expect(err.textContent ?? "").toMatch(
      /re-synced|re-sync|try assigning again/i,
    );
  });

  it("409 with no reason (legacy apiserver): falls back to generic re-sync copy", async () => {
    // An older apiserver returns {error} with no reason — the copy must still be the
    // safe generic re-sync message, never a blank or a crash.
    routeFetch({
      role: "contributor",
      thread: DONE_UNHELD,
      dispatchStatus: 409,
    });
    render(<TicketDetail projectId="ns/demo" workItemId="wi-1" />);

    const select = await screen.findByTestId("detail-assignee-select");
    await waitFor(() => expect((select as HTMLSelectElement).value).toBe(""));
    fireEvent.change(select, { target: { value: "agent:reviewer" } });

    const err = await screen.findByTestId("detail-assignee-error");
    expect((err.textContent ?? "").length).toBeGreaterThan(0);
  });
});
