// ISI-8139: in drawer mode (shell supplies onSelect) the Agents workspace is
// rail-only — it routes selection UP and renders NO inline detail pane, so the
// shell's drawer is the single detail surface. Standalone (no onSelect) it
// keeps its own selection + inline two-pane. RosterRail/NodeDetail are mocked.

import { describe, expect, it, vi } from "vitest";
import { fireEvent, render, screen } from "@testing-library/react";

vi.mock("@/components/agents/roster/RosterRail", () => ({
  RosterRail: ({
    selection,
    onSelect,
  }: {
    selection: { kind: string; id: string } | null;
    onSelect: (s: { kind: string; id: string }) => void;
  }) => (
    <div data-testid="rail">
      sel:{selection ? selection.id : "none"}
      <button
        type="button"
        data-testid="rail-pick"
        onClick={() => onSelect({ kind: "agent", id: "a1" })}
      >
        pick a1
      </button>
    </div>
  ),
}));

vi.mock("@/components/agents/roster/NodeDetail", () => ({
  NodeDetail: () => <div data-testid="inline-detail">inline</div>,
}));

import { AgentsTeamWorkspace } from "@/components/agents/roster/AgentsTeamWorkspace";
import type { Roster } from "@/lib/agents/roster";

const roster: Roster = {
  teams: [
    {
      kind: "team",
      name: "Core",
      namespace: "default",
      uid: "team-1",
      agentCount: 1,
      projectCount: 0,
      agents: [
        {
          kind: "agent",
          id: "a1",
          name: "alphadog",
          namespace: "default",
          role: "Backend Dev",
          skillCount: 0,
        },
      ],
    },
  ],
  roles: [],
  skills: [],
  orgDefault: { kind: "orgDefault", name: "Default model" },
};

describe("AgentsTeamWorkspace drawer mode (ISI-8139)", () => {
  it("routes selection up and renders NO inline detail pane when onSelect is supplied", () => {
    const onSelect = vi.fn();
    render(
      <AgentsTeamWorkspace
        roster={roster}
        onRosterChanged={() => {}}
        selection={null}
        onSelect={onSelect}
      />,
    );
    fireEvent.click(screen.getByTestId("rail-pick"));
    expect(onSelect).toHaveBeenCalledWith({ kind: "agent", id: "a1" });
    // The shell owns the detail surface — no inline pane here.
    expect(screen.queryByTestId("inline-detail")).toBeNull();
    expect(document.querySelector(".roster-workspace__detail")).toBeNull();
  });

  it("reflects the shell's lifted selection on the rail", () => {
    render(
      <AgentsTeamWorkspace
        roster={roster}
        onRosterChanged={() => {}}
        selection={{ kind: "agent", id: "a1" }}
        onSelect={() => {}}
      />,
    );
    expect(screen.getByTestId("rail").textContent).toContain("sel:a1");
  });

  it("standalone (no onSelect) keeps its own selection + inline detail pane", () => {
    render(<AgentsTeamWorkspace roster={roster} onRosterChanged={() => {}} />);
    // No selection yet → placeholder, detail region present.
    expect(document.querySelector(".roster-workspace__detail")).not.toBeNull();
    fireEvent.click(screen.getByTestId("rail-pick"));
    // Own state drove the selection → inline NodeDetail renders.
    expect(screen.getByTestId("inline-detail")).toBeDefined();
  });
});
