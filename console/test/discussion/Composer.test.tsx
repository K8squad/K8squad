import { describe, it, expect, vi, afterEach } from "vitest";
import {
  render,
  screen,
  cleanup,
  fireEvent,
  waitFor,
} from "@testing-library/react";
import { Composer } from "@/components/discussion/Composer";
import type { MentionSuggestion } from "@/lib/discussion/types";

afterEach(cleanup);

// AC3 at the component boundary: the composer hands out ONLY { body, parentId? }.
// AC5: it exposes no coordination control.

describe("<Composer> — AC3 server-stamp boundary", () => {
  it("posting a new message emits { body } with no author field", () => {
    const onPost = vi.fn();
    render(<Composer onPost={onPost} />);
    fireEvent.change(screen.getByTestId("composer-body"), {
      target: { value: "hello room" },
    });
    fireEvent.click(screen.getByTestId("composer-submit"));
    expect(onPost).toHaveBeenCalledTimes(1);
    const arg = onPost.mock.calls[0][0];
    expect(Object.keys(arg).sort()).toEqual(["body"]);
    expect(arg).not.toHaveProperty("author");
  });

  it("replying emits { body, parentId } only", () => {
    const onPost = vi.fn();
    render(<Composer parentId="p-7" onPost={onPost} />);
    fireEvent.change(screen.getByTestId("composer-body"), {
      target: { value: "re: hi" },
    });
    fireEvent.click(screen.getByTestId("composer-submit"));
    const arg = onPost.mock.calls[0][0];
    expect(arg).toEqual({ body: "re: hi", parentId: "p-7" });
  });

  it("submit is disabled for an empty body (no phantom posts)", () => {
    render(<Composer onPost={vi.fn()} />);
    expect(screen.getByTestId("composer-submit")).toBeDisabled();
  });

  it("renders no coordination control (only a post/reply affordance)", () => {
    // ISI-5784 WS-4 added the Write/Preview tabs + formatting toolbar, so there
    // are now several buttons. The invariant that still matters: exactly one
    // SUBMIT button (Post/Reply) and no custody/coordination verb (assign,
    // dispatch, delegate) rides this collaboration-only surface.
    const { container } = render(<Composer onPost={vi.fn()} />);
    const buttons = Array.from(container.querySelectorAll("button"));
    const submits = buttons.filter((b) => b.getAttribute("type") === "submit");
    expect(submits).toHaveLength(1);
    expect(submits[0].textContent).toMatch(/^(Post|Reply)$/);
    for (const b of buttons) {
      expect(b.textContent ?? "").not.toMatch(/assign|dispatch|delegate/i);
    }
  });
});

describe("<Composer> — audience selector (ISI-4929, plan §4.2)", () => {
  const agents = [
    { id: "agent-7", name: "Amelia" },
    { id: "agent-8", name: "Winston" },
  ];

  it("no directTargets ⇒ no audience selector; posts stay party-minimal", () => {
    const onPost = vi.fn();
    render(<Composer onPost={onPost} />);
    expect(screen.queryByTestId("audience-select")).toBeNull();
    fireEvent.change(screen.getByTestId("composer-body"), {
      target: { value: "hi" },
    });
    fireEvent.click(screen.getByTestId("composer-submit"));
    expect(Object.keys(onPost.mock.calls[0][0]).sort()).toEqual(["body"]);
  });

  it("directTargets render a selector defaulting to party", () => {
    render(<Composer onPost={vi.fn()} directTargets={agents} />);
    const select = screen.getByTestId("audience-select") as HTMLSelectElement;
    expect(select.value).toBe("");
    expect(select.querySelectorAll("option")).toHaveLength(3); // party + 2 agents
  });

  it("picking a direct target emits audience: direct:{agentId}", () => {
    const onPost = vi.fn();
    render(<Composer onPost={onPost} directTargets={agents} />);
    fireEvent.change(screen.getByTestId("audience-select"), {
      target: { value: "agent-7" },
    });
    fireEvent.change(screen.getByTestId("composer-body"), {
      target: { value: "psst" },
    });
    fireEvent.click(screen.getByTestId("composer-submit"));
    expect(onPost.mock.calls[0][0]).toEqual({
      body: "psst",
      audience: "direct:agent-7",
    });
  });

  it("switching back to party omits the audience key", () => {
    const onPost = vi.fn();
    render(<Composer onPost={onPost} directTargets={agents} />);
    fireEvent.change(screen.getByTestId("audience-select"), {
      target: { value: "agent-8" },
    });
    fireEvent.change(screen.getByTestId("audience-select"), {
      target: { value: "" },
    });
    fireEvent.change(screen.getByTestId("composer-body"), {
      target: { value: "back to all" },
    });
    fireEvent.click(screen.getByTestId("composer-submit"));
    expect(Object.keys(onPost.mock.calls[0][0]).sort()).toEqual(["body"]);
  });
});

const MENTIONS: MentionSuggestion[] = [
  { type: "agent", id: "Amelia", displayName: "Amelia", state: "idle" },
  {
    type: "work_item",
    id: "wi-1",
    displayName: "Fix the flaky test",
    state: "todo",
    rank: 1,
  },
];

describe("<Composer> — @-mention popover (ISI-4929, plan §4.3)", () => {
  it("typing @fragment pops suggestions from the search", async () => {
    const searchMentions = vi.fn().mockResolvedValue(MENTIONS);
    render(<Composer onPost={vi.fn()} searchMentions={searchMentions} />);
    const body = screen.getByTestId("composer-body");
    fireEvent.change(body, { target: { value: "ping @am" } });
    await waitFor(() => {
      expect(screen.getByTestId("mention-popover")).toBeTruthy();
    });
    await waitFor(() => {
      expect(screen.getAllByTestId("mention-option")).toHaveLength(2);
    });
    expect(searchMentions).toHaveBeenCalledWith("am");
    // agents lead the popover
    expect(screen.getAllByTestId("mention-option")[0]).toHaveAttribute(
      "data-mention-type",
      "agent",
    );
  });

  it("picking a suggestion replaces the fragment with the @Name token", async () => {
    const searchMentions = vi.fn().mockResolvedValue(MENTIONS);
    render(<Composer onPost={vi.fn()} searchMentions={searchMentions} />);
    const body = screen.getByTestId("composer-body") as HTMLTextAreaElement;
    fireEvent.change(body, { target: { value: "ping @am" } });
    await waitFor(() => {
      expect(screen.getAllByTestId("mention-option").length).toBe(2);
    });
    fireEvent.click(screen.getAllByTestId("mention-option")[0]);
    expect(body.value).toBe("ping @Amelia ");
    // the popover closes after insert
    expect(screen.queryByTestId("mention-popover")).toBeNull();
  });

  it("no @ trigger (or no search wired) ⇒ no popover", () => {
    render(<Composer onPost={vi.fn()} />);
    fireEvent.change(screen.getByTestId("composer-body"), {
      target: { value: "just words" },
    });
    expect(screen.queryByTestId("mention-popover")).toBeNull();
  });

  it("a search failure degrades to an empty popover, never a throw", async () => {
    const searchMentions = vi.fn().mockRejectedValue(new Error("boom"));
    render(<Composer onPost={vi.fn()} searchMentions={searchMentions} />);
    fireEvent.change(screen.getByTestId("composer-body"), {
      target: { value: "ping @zz" },
    });
    await waitFor(() => {
      expect(screen.getByTestId("mention-popover")).toBeTruthy();
    });
    await waitFor(() => {
      expect(screen.getByTestId("mention-empty")).toBeTruthy();
    });
  });
});

describe("<Composer> — `#` ticket picker (ISI-5167 / ISI-5134 S3)", () => {
  it("typing #fragment opens a picker scoped to work_item suggestions", async () => {
    const searchMentions = vi.fn().mockResolvedValue(MENTIONS);
    render(<Composer onPost={vi.fn()} searchMentions={searchMentions} />);
    fireEvent.change(screen.getByTestId("composer-body"), {
      target: { value: "see #fl" },
    });
    await waitFor(() => {
      expect(screen.getByTestId("mention-popover")).toBeTruthy();
    });
    // The `#` trigger filters out the agent row — only the ticket remains.
    await waitFor(() => {
      expect(screen.getAllByTestId("mention-option")).toHaveLength(1);
    });
    expect(searchMentions).toHaveBeenCalledWith("fl");
    expect(screen.getAllByTestId("mention-option")[0]).toHaveAttribute(
      "data-mention-type",
      "work_item",
    );
  });

  it("selecting a ticket inserts a #Title token and adds a structured ref to the payload", async () => {
    const onPost = vi.fn();
    const searchMentions = vi.fn().mockResolvedValue(MENTIONS);
    render(<Composer onPost={onPost} searchMentions={searchMentions} />);
    const body = screen.getByTestId("composer-body") as HTMLTextAreaElement;
    fireEvent.change(body, { target: { value: "see #fl" } });
    await waitFor(() => {
      expect(screen.getAllByTestId("mention-option").length).toBe(1);
    });
    fireEvent.click(screen.getAllByTestId("mention-option")[0]);
    expect(body.value).toBe("see #Fix the flaky test ");
    // Type the rest of the message and post.
    fireEvent.change(body, {
      target: { value: "see #Fix the flaky test please" },
    });
    fireEvent.click(screen.getByTestId("composer-submit"));
    expect(onPost).toHaveBeenCalledTimes(1);
    expect(onPost.mock.calls[0][0]).toEqual({
      body: "see #Fix the flaky test please",
      references: [{ workItemId: "wi-1", title: "Fix the flaky test" }],
    });
  });

  it("agent `@` mention still works alongside `#` ticket refs in one post", async () => {
    const onPost = vi.fn();
    const searchMentions = vi.fn().mockResolvedValue(MENTIONS);
    render(<Composer onPost={onPost} searchMentions={searchMentions} />);
    const body = screen.getByTestId("composer-body") as HTMLTextAreaElement;
    // Pick a ticket via `#`.
    fireEvent.change(body, { target: { value: "#fl" } });
    await waitFor(() => {
      expect(screen.getAllByTestId("mention-option").length).toBe(1);
    });
    fireEvent.click(screen.getAllByTestId("mention-option")[0]);
    expect(body.value).toBe("#Fix the flaky test ");
    // Then `@`-mention an agent (agents lead the unfiltered `@` list).
    fireEvent.change(body, {
      target: { value: "#Fix the flaky test @am" },
    });
    await waitFor(() => {
      expect(screen.getAllByTestId("mention-option").length).toBe(2);
    });
    fireEvent.click(screen.getAllByTestId("mention-option")[0]);
    expect(body.value).toBe("#Fix the flaky test @Amelia ");
    fireEvent.click(screen.getByTestId("composer-submit"));
    expect(onPost.mock.calls[0][0]).toEqual({
      body: "#Fix the flaky test @Amelia",
      references: [{ workItemId: "wi-1", title: "Fix the flaky test" }],
    });
  });

  it("a work_item picked from the `@` list inserts a #Title token (bug fix)", async () => {
    const searchMentions = vi.fn().mockResolvedValue(MENTIONS);
    render(<Composer onPost={vi.fn()} searchMentions={searchMentions} />);
    const body = screen.getByTestId("composer-body") as HTMLTextAreaElement;
    fireEvent.change(body, { target: { value: "ping @fl" } });
    await waitFor(() => {
      expect(screen.getAllByTestId("mention-option").length).toBe(2);
    });
    // option[1] is the work_item under the unfiltered `@` list.
    fireEvent.click(screen.getAllByTestId("mention-option")[1]);
    expect(body.value).toBe("ping #Fix the flaky test ");
  });
});

// ISI-7906 (WS-B of ISI-7893) — sending-state lock + active-work gate + interrupt.
describe("<Composer> — sending lock (ISI-7906 Layer 1)", () => {
  it("rapid multi-click fires onPost exactly once (the double-click lock)", async () => {
    // A deferred onPost holds the `sending` lock open across the round-trip, so
    // a second/third click lands on the now-disabled button and is a no-op.
    let resolve!: () => void;
    const onPost = vi.fn(
      () =>
        new Promise<void>((r) => {
          resolve = r;
        }),
    );
    render(<Composer onPost={onPost} />);
    fireEvent.change(screen.getByTestId("composer-body"), {
      target: { value: "go" },
    });
    const btn = screen.getByTestId("composer-submit");
    fireEvent.click(btn);
    fireEvent.click(btn);
    fireEvent.click(btn);
    expect(onPost).toHaveBeenCalledTimes(1);
    // Button is disabled + shows the in-flight label while sending.
    expect(btn).toBeDisabled();
    expect(btn.textContent).toBe("Posting…");
    // Resolving the post clears the sending lock (the label reverts). The body
    // was cleared on success, so the button is now disabled only for blank input
    // — typing fresh text re-enables it (the lock did not wedge).
    resolve();
    await waitFor(() => expect(btn.textContent).toBe("Post"));
    fireEvent.change(screen.getByTestId("composer-body"), {
      target: { value: "again" },
    });
    expect(btn).not.toBeDisabled();
  });

  it("re-enables the button after a FAILED post (never wedges on error)", async () => {
    const onPost = vi.fn().mockRejectedValue(new Error("boom"));
    render(<Composer onPost={onPost} />);
    fireEvent.change(screen.getByTestId("composer-body"), {
      target: { value: "go" },
    });
    fireEvent.click(screen.getByTestId("composer-submit"));
    await waitFor(() =>
      expect(screen.getByTestId("composer-submit")).not.toBeDisabled(),
    );
  });
});

describe("<Composer> — active-run gate + interrupt (ISI-7906 Layers 2+3)", () => {
  it("activeRun keeps submit ENABLED and relabels it to Queue (ISI-8108, spec §4)", () => {
    render(<Composer onPost={vi.fn()} activeRun />);
    fireEvent.change(screen.getByTestId("composer-body"), {
      target: { value: "still typing during the run" },
    });
    const btn = screen.getByTestId("composer-submit");
    expect(btn).not.toBeDisabled();
    expect(btn.textContent).toBe("Queue");
    expect(screen.getByTestId("composer-queue-helper").textContent).toMatch(
      /Agent running — new messages are queued/i,
    );
  });

  it("a queued row exposes the reusable KillRun interrupt (ISI-8107 spec §5)", () => {
    render(<Composer onPost={vi.fn()} activeRun interruptWorkItem="wi-42" />);
    fireEvent.change(screen.getByTestId("composer-body"), {
      target: { value: "held for the run" },
    });
    fireEvent.click(screen.getByTestId("composer-submit"));
    // KillRun's arm button (components/KillRun.tsx), re-labelled for interrupt.
    expect(screen.getByTestId("kill-arm").textContent).toBe(
      "Interrupt & post now",
    );
    expect(
      screen.queryByTestId("composer-queued-interrupt-pending"),
    ).toBeNull();
  });

  it("empty queue ⇒ helper only, no interrupt affordance (nothing to interrupt for)", () => {
    render(<Composer onPost={vi.fn()} activeRun />);
    expect(screen.queryByTestId("kill-arm")).toBeNull();
    expect(screen.getByTestId("composer-queue-helper")).toBeTruthy();
  });

  it("no queue helper or queue when activeRun is absent (normal composer)", () => {
    render(<Composer onPost={vi.fn()} />);
    expect(screen.queryByTestId("composer-queue-helper")).toBeNull();
    expect(screen.queryByTestId("composer-queue")).toBeNull();
  });
});

// ISI-8108 (WS-2 of ISI-8105) — queued comments during a GENUINE live run:
// accepted + held client-side (never a hard-disable), per-message Interrupt
// (reusing the KillRun kill primitive) and Cancel, flushed on run-end or
// interrupt under a stable Idempotency-Key.
describe("<Composer> — queued comments (ISI-8108, ISI-8105 WS-2)", () => {
  it("a comment during a live run is held as queued, not posted", () => {
    const onPost = vi.fn();
    render(<Composer onPost={onPost} activeRun />);
    fireEvent.change(screen.getByTestId("composer-body"), {
      target: { value: "queued thought" },
    });
    fireEvent.click(screen.getByTestId("composer-submit"));
    expect(onPost).not.toHaveBeenCalled();
    expect(screen.getByTestId("composer-queued-preview").textContent).toBe(
      "queued thought",
    );
    // The QUEUED chip + honest caption (spec §4).
    expect(screen.getByTestId("composer-queued-chip").textContent).toBe(
      "QUEUED",
    );
    expect(screen.getByTestId("composer-queued-caption").textContent).toMatch(
      /will post when the run ends/,
    );
    // The editor cleared so the human can keep typing.
    expect(
      (screen.getByTestId("composer-body") as HTMLTextAreaElement).value,
    ).toBe("");
  });

  it("several queued: per-row Discard + a single Interrupt & post all (spec §5)", () => {
    const onPost = vi.fn();
    render(<Composer onPost={onPost} activeRun interruptWorkItem="wi-7" />);
    const body = screen.getByTestId("composer-body");
    fireEvent.change(body, { target: { value: "first" } });
    fireEvent.click(screen.getByTestId("composer-submit"));
    fireEvent.change(body, { target: { value: "second" } });
    fireEvent.click(screen.getByTestId("composer-submit"));
    expect(screen.getAllByTestId("composer-queued-item")).toHaveLength(2);
    // One shared interrupt affordance below the list, not one per row.
    expect(screen.getAllByTestId("kill-arm")).toHaveLength(1);
    expect(screen.getByTestId("kill-arm").textContent).toBe(
      "Interrupt & post all",
    );
    // Discard removes only its own row, with zero network calls.
    expect(onPost).not.toHaveBeenCalled();
    fireEvent.click(screen.getAllByTestId("composer-queued-cancel")[0]);
    expect(
      screen
        .getAllByTestId("composer-queued-preview")
        .map((n) => n.textContent),
    ).toEqual(["second"]);
  });

  it("the queue posts verbatim (under its idempotency key) when the run ends", async () => {
    const onPost = vi.fn().mockResolvedValue(undefined);
    const { rerender } = render(<Composer onPost={onPost} activeRun />);
    fireEvent.change(screen.getByTestId("composer-body"), {
      target: { value: "after the run" },
    });
    fireEvent.click(screen.getByTestId("composer-submit"));
    rerender(<Composer onPost={onPost} activeRun={false} />);
    await waitFor(() => expect(onPost).toHaveBeenCalledTimes(1));
    const [arg, idemKey] = onPost.mock.calls[0];
    expect(arg).toEqual({ body: "after the run" });
    expect(idemKey).toMatch(/^queued-/);
    await waitFor(() =>
      expect(screen.queryByTestId("composer-queue")).toBeNull(),
    );
  });

  it("multiple queued comments flush in submission order", async () => {
    const onPost = vi.fn().mockResolvedValue(undefined);
    const { rerender } = render(<Composer onPost={onPost} activeRun />);
    const body = screen.getByTestId("composer-body");
    fireEvent.change(body, { target: { value: "one" } });
    fireEvent.click(screen.getByTestId("composer-submit"));
    fireEvent.change(body, { target: { value: "two" } });
    fireEvent.click(screen.getByTestId("composer-submit"));
    rerender(<Composer onPost={onPost} activeRun={false} />);
    await waitFor(() => expect(onPost).toHaveBeenCalledTimes(2));
    expect(onPost.mock.calls[0][0]).toEqual({ body: "one" });
    expect(onPost.mock.calls[1][0]).toEqual({ body: "two" });
  });

  it("Cancel means the comment is NEVER posted — not even after the run ends", async () => {
    const onPost = vi.fn();
    const { rerender } = render(<Composer onPost={onPost} activeRun />);
    fireEvent.change(screen.getByTestId("composer-body"), {
      target: { value: "never mind" },
    });
    fireEvent.click(screen.getByTestId("composer-submit"));
    fireEvent.click(screen.getByTestId("composer-queued-cancel"));
    rerender(<Composer onPost={onPost} activeRun={false} />);
    // Give any (wrong) flush a chance to fire, then assert nothing did.
    await new Promise((r) => setTimeout(r, 20));
    expect(onPost).not.toHaveBeenCalled();
  });

  it("a failed flush keeps the comment held; the retry reuses the same key", async () => {
    const onPost = vi.fn().mockRejectedValueOnce(new Error("network"));
    const { rerender } = render(<Composer onPost={onPost} activeRun />);
    fireEvent.change(screen.getByTestId("composer-body"), {
      target: { value: "held" },
    });
    fireEvent.click(screen.getByTestId("composer-submit"));
    rerender(<Composer onPost={onPost} activeRun={false} />);
    await waitFor(() => expect(onPost).toHaveBeenCalledTimes(1));
    // Still queued after the failed post — nothing silently dropped.
    expect(screen.getByTestId("composer-queued-preview").textContent).toBe(
      "held",
    );
    // The next run-end transition retries; same Idempotency-Key.
    rerender(<Composer onPost={onPost} activeRun />);
    rerender(<Composer onPost={onPost} activeRun={false} />);
    await waitFor(() => expect(onPost).toHaveBeenCalledTimes(2));
    expect(onPost.mock.calls[1][1]).toBe(onPost.mock.calls[0][1]);
    await waitFor(() =>
      expect(screen.queryByTestId("composer-queue")).toBeNull(),
    );
  });

  it("queued rows show a DISABLED interrupt while the run is unidentified (spec §7)", () => {
    render(<Composer onPost={vi.fn()} activeRun />);
    fireEvent.change(screen.getByTestId("composer-body"), {
      target: { value: "held" },
    });
    fireEvent.click(screen.getByTestId("composer-submit"));
    const pending = screen.getByTestId("composer-queued-interrupt-pending");
    expect(pending).toBeDisabled();
    expect(pending.getAttribute("title")).toMatch(
      /once the run is identified/i,
    );
    // Never a dead end: Discard stays live alongside the disabled interrupt.
    expect(screen.getByTestId("composer-queued-cancel")).not.toBeDisabled();
  });

  it("Interrupt issues the kill and delivers the queued comment (spec §5)", async () => {
    const onPost = vi.fn().mockResolvedValue(undefined);
    const fetchMock = vi.fn().mockResolvedValue({ status: 200 } as Response);
    vi.stubGlobal("fetch", fetchMock);
    try {
      render(<Composer onPost={onPost} activeRun interruptWorkItem="wi-9" />);
      fireEvent.change(screen.getByTestId("composer-body"), {
        target: { value: "interrupt please" },
      });
      fireEvent.click(screen.getByTestId("composer-submit"));
      // KillRun's two-click guard, re-labelled for the interrupt intent.
      expect(screen.getByTestId("kill-arm").textContent).toBe(
        "Interrupt & post now",
      );
      fireEvent.click(screen.getByTestId("kill-arm"));
      expect(screen.getByTestId("kill-confirm").textContent).toBe(
        "Interrupt run & post?",
      );
      fireEvent.click(screen.getByTestId("kill-confirm"));
      await waitFor(() =>
        expect(fetchMock).toHaveBeenCalledWith("/api/work-items/wi-9/kill", {
          method: "POST",
        }),
      );
      // On the accepted kill the held post replays carrying its idem key.
      await waitFor(() =>
        expect(onPost).toHaveBeenCalledWith(
          { body: "interrupt please" },
          expect.stringMatching(/^queued-/),
        ),
      );
      await waitFor(() =>
        expect(screen.queryByTestId("composer-queue")).toBeNull(),
      );
    } finally {
      vi.unstubAllGlobals();
    }
  });
});
