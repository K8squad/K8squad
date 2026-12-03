// test/discussion/DiscussionRoom.composerLock.test.tsx — ISI-8106 (WS-1 of
// ISI-8105): the composer's run-liveness signal must reflect a GENUINELY-LIVE
// run, never the optimistic working-watch seed. With ISI-8108's queued
// composer (WS-2, landed after this branch was cut) the live-run surface is
// the client-side queue: while `activeRun` is true a submit is HELD (not
// posted). A plain comment must post immediately (no fake run, no fake
// queue); a seeded watch the presence feed cannot confirm must NEVER hold a
// comment.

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

describe("DiscussionRoom — composer run signal (ISI-8106 + ISI-8108 queue)", () => {
  it("a plain comment posts immediately — no fake run, no fake queue (the ISI-8105 repro)", async () => {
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
    await waitFor(() => expect(postMessage).toHaveBeenCalledTimes(1));

    // The composer stays fully usable for the NEXT comment: it POSTS (is not
    // held behind a fake live-run queue) and no queue UI appears.
    await postFromComposer("follow-up note");
    await waitFor(() => expect(postMessage).toHaveBeenCalledTimes(2));
    expect(screen.queryByTestId("composer-queue")).toBeNull();
  });

  it("a presence-confirmed live run holds follow-up comments in the queue (nothing leaves the browser)", async () => {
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

    // The triggering @-mention itself posts (nothing is watched yet — the
    // watch seeds from THIS post); the dispatched agent's presence then
    // confirms the run is genuinely live.
    await postFromComposer("@john please check");
    await waitFor(() => expect(postMessage).toHaveBeenCalledTimes(1));

    // While that run is genuinely live, the NEXT comment is HELD client-side.
    await postFromComposer("and one more thing");
    await waitFor(() => {
      expect(screen.getByTestId("composer-queue")).toBeTruthy();
    });
    expect(postMessage).toHaveBeenCalledTimes(1);
    expect(screen.getByTestId("composer-queued-preview").textContent).toContain(
      "and one more thing",
    );
  });

  it("fails OPEN: a seeded watch the presence feed cannot confirm never holds a comment", async () => {
    const postMessage = vi
      .fn()
      .mockResolvedValue(humanMsg("m2", "@john please check"));
    const client = makeClient({ postMessage });
    const loadRoster = vi.fn(() => Promise.resolve(ROSTER));

    // No liveRuns at all (no presence feed): the pre-WS-1 optimistic seed held
    // the composer's output behind a fake run for the full timeout — follow-up
    // comments must POST (fail open), never queue.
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
    await waitFor(() => expect(postMessage).toHaveBeenCalledTimes(1));

    await postFromComposer("and one more thing");
    await waitFor(() => expect(postMessage).toHaveBeenCalledTimes(2));
    expect(screen.queryByTestId("composer-queue")).toBeNull();
  });
});
