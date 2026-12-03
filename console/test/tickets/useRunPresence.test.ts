// test/tickets/useRunPresence.test.ts — the ISI-8155 presence predicate: the
// ticket-surface run lock counts only a run CONFIRMED live in the /api/runs
// feed; terminal, foreign, absent, or malformed rows all read as not-live
// (fail open — the read model alone must never latch the lock).
import { describe, expect, it } from "vitest";
import { hasLiveRun } from "@/lib/tickets/useRunPresence";

const wi = "wi-1";

describe("hasLiveRun (ISI-8155)", () => {
  it("a holding run in a live phase confirms the lock", () => {
    expect(
      hasLiveRun([{ id: "run-9", phase: "Running", workItemRef: wi }], wi),
    ).toBe(true);
  });

  it("queue-wait phases still hold the ticket (conservative while queued)", () => {
    expect(
      hasLiveRun(
        [{ id: "run-9", phase: "WaitingForAgentSlot", workItemRef: wi }],
        wi,
      ),
    ).toBe(true);
  });

  it("the board-reported wedge — a terminal linked run — fails open", () => {
    expect(
      hasLiveRun([{ id: "run-9", phase: "Succeeded", workItemRef: wi }], wi),
    ).toBe(false);
  });

  it("runs on other tickets never lock this composer", () => {
    expect(
      hasLiveRun(
        [{ id: "run-x", phase: "Running", workItemRef: "wi-other" }],
        wi,
      ),
    ).toBe(false);
  });

  it("an absent or malformed feed fails open, never latches", () => {
    expect(hasLiveRun([], wi)).toBe(false);
    expect(hasLiveRun([], "")).toBe(false);
    expect(hasLiveRun(null as unknown as [], wi)).toBe(false);
  });
});
