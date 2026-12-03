// test/discussion/DiscussionRoom.composerLock.test.tsx — ISI-8106 (WS-1 of
// ISI-8105): the composer's "an agent run is in progress" lock must reflect a
// GENUINELY-LIVE run, never the optimistic working-watch seed. A plain
// comment (bare party post) seeds nothing and leaves the composer fully
// usable; an @-mention locks only while the presence feed confirms the agent
// is queued/running; unconfirmable liveness FAILS OPEN (composer enabled).

import { describe, it, expect, afterEach, vi } from "vitest";
import {
  render,
  screen,
  cleanup,
  waitFor,
  fireEvent,
  act,
} from "@testing-library/react";
import { DiscussionRoom } from "@/components/discussion/DiscussionRoom";
import type { RosterAgent } from "@/components/discussion/Roster";
import type { DiscussionClient } from "@/lib/discussion/api";
import type { Message, Thread } from "@/lib/discussion/types";
import type { AgentRunPresence } from "@/lib/overview/liveRuns";

const ROSTER: RosterAgent[] = [
  { id: "john", name: "john", status: "idle" },
  { id: "bmad-pm", name: "bmad-pm", status: "idle" },
];

function humanMsg(id: string, body: string): Message {
  return {
    id,
    threadId: "th-1",
    parentId: null,
    authorPrincipal: "henrik",
    authorAgentId: null,
    authorRunId: null,
    body,
    createdAt: "2026-12-01T10:00:00Z",
  };
}

function makeClient(
  overrides: Partial<DiscussionClient> = {},
): DiscussionClient {
  return {
    listThreads: vi.fn(),
    getThread: vi.fn().mockResolvedValue([humanMsg("m1", "hello room")]),
    getThreadInfo: vi.fn().mockResolvedValue({ id: "th-1" } as Thread),
    openThread: vi.fn(),
    postMessage: vi.fn().mockResolvedValue(humanMsg("m2", "posted")),
    searchMentions: vi.fn().mockResolvedValue([]),
    getRoster: vi.fn().mockResolvedValue(ROSTER),
    retractMessage: vi.fn(),
    listProposals: vi.fn().mockResolvedValue([]),
    resetThread: vi.fn(),
    ...overrides,
  } as unknown as DiscussionClient;
}

afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});

async function postFromComposer(body: string) {
  fireEvent.change(screen.getByTestId("composer-body"), {
    target: { value: body },
  });
  await act(async () => {
    fireEvent.click(screen.getByTestId("composer-submit"));
  });
}

function typeMore(body: string) {
  fireEvent.change(screen.getByTestId("composer-body"), {
    target: { value: body },
  });
}

describe("DiscussionRoom — composer run lock (ISI-8106)", () => {
  it("a plain comment leaves the composer fully usable — no fake run banner (the ISI-8105 repro)", async () => {
    const postMessage = vi
      .fn()
      .mockResolvedValue(humanMsg("m2", "just a plain note"));
    const client = makeClient({ postMessage });
    const loadRoster = vi.fn(() => Promise.resolve(ROSTER));

    render(
      <DiscussionRoom
        projectId="ns/proj"
        threadId="th-1"
        client={client}
        loadRoster={loadRoster}
        loadRunEvents={() => Promise.resolve([])}
        liveRuns={{}}
      />,
    );
    await screen.findByText("hello room");
    await waitFor(() => expect(loadRoster).toHaveBeenCalled());
    await act(async () => {});

    await postFromComposer("just a plain note");
    await waitFor(() => expect(postMessage).toHaveBeenCalled());

    // The composer is fully usable for the NEXT comment: a fresh body must
    // re-enable the submit button (blank input disables it — not a run lock).
    typeMore("follow-up note");
    expect(screen.getByTestId("composer-submit")).not.toBeDisabled();
    expect(screen.queryByTestId("composer-run-status")).toBeNull();
  });

  it("an @-mention locks the composer only while presence confirms the run is live", async () => {
    const postMessage = vi
      .fn()
      .mockResolvedValue(humanMsg("m2", "@john please check"));
    const client = makeClient({ postMessage });
    const loadRoster = vi.fn(() => Promise.resolve(ROSTER));
    const liveRuns: Record<string, AgentRunPresence> = {
      john: { state: "running", phase: "Running" },
    };

    render(
      <DiscussionRoom
        projectId="ns/proj"
        threadId="th-1"
        client={client}
        loadRoster={loadRoster}
        loadRunEvents={() => Promise.resolve([])}
        liveRuns={liveRuns}
      />,
    );
    await screen.findByText("hello room");
    await waitFor(() => expect(loadRoster).toHaveBeenCalled());
    await act(async () => {});

    await postFromComposer("@john please check");
    await waitFor(() => {
      expect(screen.getByTestId("composer-run-status")).toBeTruthy();
    });
    // A genuinely-live run holds the lock: typing more must NOT re-enable.
    typeMore("another note");
    expect(screen.getByTestId("composer-submit")).toBeDisabled();
    expect(screen.getByTestId("composer-run-status").textContent).toMatch(
      /An agent run is in progress/i,
    );
  });

  it("fails OPEN: a seeded watch the presence feed cannot confirm never locks the composer", async () => {
    const postMessage = vi
      .fn()
      .mockResolvedValue(humanMsg("m2", "@john please check"));
    const client = makeClient({ postMessage });
    const loadRoster = vi.fn(() => Promise.resolve(ROSTER));

    // No liveRuns at all (no presence feed): the pre-fix optimistic seed
    // latched the lock for the full WORKING_TIMEOUT_MS — it must fail open.
    render(
      <DiscussionRoom
        projectId="ns/proj"
        threadId="th-1"
        client={client}
        loadRoster={loadRoster}
        loadRunEvents={() => Promise.resolve([])}
      />,
    );
    await screen.findByText("hello room");
    await waitFor(() => expect(loadRoster).toHaveBeenCalled());
    await act(async () => {});

    await postFromComposer("@john please check");
    await waitFor(() => expect(postMessage).toHaveBeenCalled());

    typeMore("another note");
    expect(screen.getByTestId("composer-submit")).not.toBeDisabled();
    expect(screen.queryByTestId("composer-run-status")).toBeNull();
  });
});
