import { describe, expect, it, vi } from "vitest";
import { fireEvent, render, screen, waitFor } from "@testing-library/react";

const { loadRoster } = vi.hoisted(() => ({ loadRoster: vi.fn() }));

vi.mock("@/lib/agents/roster", () => ({ loadRoster }));

vi.mock("@/components/agents/roster/AgentsTeamWorkspace", () => ({
  AgentsTeamWorkspace: ({ team }: { team?: string }) => (
    <div data-testid="agents-workspace">roster {team ?? ""}</div>
  ),
}));

import { TeamBuilderShell } from "@/components/team-builder/TeamBuilderShell";
import type { Roster } from "@/lib/agents/roster";
import type { BffRoleSpec } from "@/lib/team-builder/bff";

type FixtureRoster = Roster & {
  roles: Array<Roster["roles"][number] & { spec?: BffRoleSpec }>;
};

const roster: FixtureRoster = {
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
      spec: { reportsTo: null },
    },
    {
      kind: "role",
      name: "Backend Dev",
      namespace: "default",
      uid: "role-backend",
      defaultSkills: ["go"],
      spec: { reportsTo: "CEO" },
    },
  ],
  skills: [],
  orgDefault: { kind: "orgDefault", name: "Default model" },
};

describe("TeamBuilderShell", () => {
  it("renders the four tabs with Hierarchy active by default and the engine view inside", async () => {
    loadRoster.mockResolvedValue(roster);
    render(<TeamBuilderShell />);

    expect(loadRoster).toHaveBeenCalled();
    expect(
      screen
        .getByRole("tab", { name: "Hierarchy" })
        .getAttribute("aria-selected"),
    ).toBe("true");
    expect(
      screen.getByRole("tab", { name: "Agents" }).getAttribute("aria-selected"),
    ).toBe("false");
    expect(screen.getByRole("tabpanel")).toBeDefined();

    await waitFor(() => {
      expect(screen.getByText("CEO root")).toBeDefined();
      expect(screen.getByText("Team valid")).toBeDefined();
    });
    expect(screen.getByText("alphadog")).toBeDefined();
  });

  it("switches tabs: Agents mounts the roster workspace, Processes mounts the pipeline editor (slice B), Templates stays staged", async () => {
    loadRoster.mockResolvedValue(roster);
    render(<TeamBuilderShell />);

    fireEvent.click(screen.getByRole("tab", { name: "Agents" }));
    expect(screen.getByTestId("agents-workspace")).toBeDefined();
    expect(screen.getByRole("tabpanel").getAttribute("id")).toBe(
      "team-builder-panel-agents",
    );

    fireEvent.click(screen.getByRole("tab", { name: "Processes" }));
    await waitFor(() => {
      expect(
        screen.getByText("Process pipeline — drag stages to reorder"),
      ).toBeDefined();
    });
    expect(screen.getByText("Managers")).toBeDefined();
    expect(screen.getByRole("button", { name: "+ Add stage" })).toBeDefined();

    fireEvent.click(screen.getByRole("tab", { name: "Templates" }));
    expect(screen.getByText("Team templates")).toBeDefined();
    expect(screen.getByText("BMAD Full Squad")).toBeDefined();
    expect(
      screen.getAllByRole("button", { name: "Apply template" }),
    ).toHaveLength(4);
  });

  it("navigates the tablist with arrow keys", () => {
    loadRoster.mockResolvedValue(roster);
    render(<TeamBuilderShell />);

    fireEvent.keyDown(screen.getByRole("tab", { name: "Hierarchy" }), {
      key: "ArrowRight",
    });
    expect(
      screen
        .getByRole("tab", { name: "Processes" })
        .getAttribute("aria-selected"),
    ).toBe("true");
    fireEvent.keyDown(screen.getByRole("tab", { name: "Processes" }), {
      key: "End",
    });
    expect(
      screen.getByRole("tab", { name: "Agents" }).getAttribute("aria-selected"),
    ).toBe("true");
  });

  it("reparents a role through the Hierarchy Change manager menu (local state, rail re-derives)", async () => {
    loadRoster.mockResolvedValue(roster);
    render(<TeamBuilderShell />);

    await waitFor(() => {
      expect(screen.getByText("Team valid")).toBeDefined();
    });
    fireEvent.click(
      screen.getByRole("button", { name: "Change manager for Backend Dev" }),
    );
    fireEvent.click(
      screen.getByRole("menuitem", { name: "No manager (CEO root)" }),
    );
    await waitFor(() => {
      expect(screen.getAllByText("no manager").length).toBeGreaterThan(0);
    });
  });
});
