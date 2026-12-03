// ISI-8139: the shell-level detail drawer — one lifted selection, two triggers
// (Hierarchy role card / bound-agent chip + Agents row), hosting NodeDetail.
// NodeDetail and AgentsTeamWorkspace are mocked so this asserts the WIRING
// (selection lifted, drawer mount, reload nonce, Esc close), not their innards.

import { beforeEach, describe, expect, it, vi } from "vitest";
import { fireEvent, render, screen, waitFor } from "@testing-library/react";

const { loadRoster, loadScopeOptions } = vi.hoisted(() => ({
  loadRoster: vi.fn(),
  loadScopeOptions: vi.fn(),
}));

vi.mock("@/lib/agents/roster", async (importOriginal) => {
  const orig = await importOriginal<typeof import("@/lib/agents/roster")>();
  return { ...orig, loadRoster };
});

vi.mock("@/lib/team-builder/scope", async (importOriginal) => {
  const orig =
    await importOriginal<typeof import("@/lib/team-builder/scope")>();
  return { ...orig, loadScopeOptions };
});

// A tiny NodeDetail that echoes the selection it was handed and offers a
// "save" that fires onRosterChanged (the shell's reload nonce).
vi.mock("@/components/agents/roster/NodeDetail", () => ({
  NodeDetail: ({
    selection,
    onRosterChanged,
  }: {
    selection: { kind: string; name?: string; id?: string };
    onRosterChanged: () => void;
  }) => (
    <div data-testid="node-detail">
      detail:{selection.kind}:{selection.name ?? selection.id}
      <button type="button" data-testid="nd-save" onClick={onRosterChanged}>
        save
      </button>
    </div>
  ),
}));

// Agents tab: expose a button that routes an agent selection UP to the shell.
vi.mock("@/components/agents/roster/AgentsTeamWorkspace", () => ({
  AgentsTeamWorkspace: ({
    onSelect,
  }: {
    onSelect?: (s: { kind: string; id: string }) => void;
  }) => (
    <div data-testid="agents-workspace">
      {onSelect && (
        <button
          type="button"
          data-testid="ws-select-agent"
          onClick={() => onSelect({ kind: "agent", id: "a1" })}
        >
          open agent
        </button>
      )}
    </div>
  ),
}));

import { TeamBuilderShell } from "@/components/team-builder/TeamBuilderShell";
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
          skillCount: 1,
        },
      ],
    },
  ],
  roles: [
    {
      kind: "role",
      name: "CEO",
      namespace: "default",
      uid: "role-ceo",
      defaultSkills: ["planning"],
    },
    {
      kind: "role",
      name: "Backend Dev",
      namespace: "default",
      uid: "role-backend",
      defaultSkills: ["go"],
    },
  ],
  skills: [],
  orgDefault: { kind: "orgDefault", name: "Default model" },
};
// CEO manages Backend Dev so the tree is valid and both cards render.
(roster.roles[0] as { spec?: unknown }).spec = { reportsTo: null };
(roster.roles[1] as { spec?: unknown }).spec = { reportsTo: "CEO" };

beforeEach(() => {
  loadRoster.mockReset().mockResolvedValue(roster);
  loadScopeOptions.mockReset().mockResolvedValue({ teams: [], projects: [] });
});

describe("TeamBuilderShell detail drawer (ISI-8139)", () => {
  it("opens no drawer until something is selected", async () => {
    render(<TeamBuilderShell />);
    await waitFor(() => expect(screen.getByText("Team valid")).toBeDefined());
    expect(screen.queryByRole("dialog")).toBeNull();
  });

  it("opens the role drawer from a Hierarchy role card and closes on Esc", async () => {
    render(<TeamBuilderShell />);
    await waitFor(() => expect(screen.getByText("Team valid")).toBeDefined());

    fireEvent.click(
      screen.getByRole("button", { name: "Open details for Backend Dev" }),
    );
    const dialog = screen.getByRole("dialog");
    expect(dialog.getAttribute("aria-label")).toBe("Backend Dev");
    expect(screen.getByTestId("node-detail").textContent).toContain(
      "detail:role:Backend Dev",
    );

    fireEvent.keyDown(window, { key: "Escape" });
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
  });

  it("opens the agent drawer from a bound-agent chip in the tree", async () => {
    render(<TeamBuilderShell />);
    await waitFor(() => expect(screen.getByText("Team valid")).toBeDefined());

    fireEvent.click(
      screen.getByRole("button", { name: "Open details for alphadog" }),
    );
    expect(screen.getByRole("dialog").getAttribute("aria-label")).toBe(
      "alphadog",
    );
    expect(screen.getByTestId("node-detail").textContent).toContain(
      "detail:agent:a1",
    );
  });

  it("routes the Agents-tab row selection up into the same drawer", async () => {
    render(<TeamBuilderShell />);
    await waitFor(() => expect(screen.getByText("Team valid")).toBeDefined());

    fireEvent.click(screen.getByRole("tab", { name: "Agents" }));
    fireEvent.click(screen.getByTestId("ws-select-agent"));
    expect(screen.getByRole("dialog").getAttribute("aria-label")).toBe(
      "alphadog",
    );
    expect(screen.getByTestId("node-detail").textContent).toContain(
      "detail:agent:a1",
    );
  });

  it("reloads the roster on a drawer save (nonce++) and keeps the drawer open", async () => {
    render(<TeamBuilderShell />);
    await waitFor(() => expect(screen.getByText("Team valid")).toBeDefined());
    expect(loadRoster).toHaveBeenCalledTimes(1);

    fireEvent.click(
      screen.getByRole("button", { name: "Open details for Backend Dev" }),
    );
    fireEvent.click(screen.getByTestId("nd-save"));

    await waitFor(() => expect(loadRoster).toHaveBeenCalledTimes(2));
    // The drawer stays open across a save-triggered reload.
    expect(screen.getByRole("dialog")).toBeDefined();
  });
});
