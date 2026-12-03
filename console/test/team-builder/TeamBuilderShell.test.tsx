import { beforeEach, describe, expect, it, vi } from "vitest";
import { fireEvent, render, screen, waitFor } from "@testing-library/react";

const { loadRoster, loadScopeOptions, fetchAgentDetail, putCompose } =
  vi.hoisted(() => ({
    loadRoster: vi.fn(),
    loadScopeOptions: vi.fn(),
    fetchAgentDetail: vi.fn(),
    putCompose: vi.fn(),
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

vi.mock("@/lib/agents/rosterEdit", async (importOriginal) => {
  const orig = await importOriginal<typeof import("@/lib/agents/rosterEdit")>();
  return { ...orig, fetchAgentDetail, putCompose };
});

vi.mock("@/components/agents/roster/AgentsTeamWorkspace", () => ({
  AgentsTeamWorkspace: ({
    team,
    roster,
    onSetAgentRole,
  }: {
    team?: string;
    roster?: {
      teams: Array<{
        agents: Array<{ id: string; name: string; role?: string }>;
      }>;
    };
    onSetAgentRole?: (
      agent: { id: string; name: string; role?: string },
      roleName: string,
    ) => void;
  }) => (
    <div data-testid="agents-workspace">
      roster {team ?? ""}
      {roster?.teams
        .flatMap((t) => t.agents)
        .map((a) => (
          <span key={a.id} data-testid={"ws-agent-" + a.id}>
            {a.name}
            <span data-testid={"ws-agent-role-" + a.id}>{a.role ?? ""}</span>
          </span>
        ))}
      {onSetAgentRole && roster && (
        <button
          type="button"
          data-testid="ws-rebind"
          onClick={() => onSetAgentRole(roster.teams[0]!.agents[0]!, "CEO")}
        >
          rebind to CEO
        </button>
      )}
    </div>
  ),
}));

import { TeamBuilderShell } from "@/components/team-builder/TeamBuilderShell";
import type { Roster, RosterAgent } from "@/lib/agents/roster";
import type { BffRoleSpec } from "@/lib/team-builder/bff";

type FixtureRoster = Roster & {
  roles: Array<Roster["roles"][number] & { spec?: BffRoleSpec }>;
};

const agent: RosterAgent = {
  kind: "agent",
  id: "a1",
  name: "alphadog",
  namespace: "default",
  role: "Backend Dev",
  skillCount: 1,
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
      agents: [agent],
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

const agentDetail = {
  name: "alphadog",
  runtimeRef: { name: "openclaw" },
  roleRef: { name: "Backend Dev" },
  credentialSecretRef: { name: "cred" },
};

beforeEach(() => {
  loadRoster.mockReset().mockResolvedValue(roster);
  loadScopeOptions.mockReset().mockResolvedValue({ teams: [], projects: [] });
  fetchAgentDetail.mockReset().mockResolvedValue(agentDetail);
  putCompose.mockReset().mockResolvedValue(undefined);
});

describe("TeamBuilderShell", () => {
  it("renders the four tabs with Hierarchy active by default and the engine view inside", async () => {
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

  it("renders the relational strip + scope bar (ISI-8082, Rev 2.1 items 8–9)", async () => {
    render(<TeamBuilderShell />);

    // The relational strip replaces the one-sentence header, on every tab.
    expect(
      screen.getByText("Project", { selector: ".rel-entity" }),
    ).toBeDefined();
    expect(screen.getByText("Team", { selector: ".rel-entity" })).toBeDefined();
    expect(screen.getByText("Role", { selector: ".rel-entity" })).toBeDefined();
    expect(
      screen.getByText("Agent", { selector: ".rel-entity" }),
    ).toBeDefined();
    expect(
      screen.getByText(/The Role is the pivot — agents plug into roles/),
    ).toBeDefined();
    // The scope bar.
    expect(screen.getByText("Editing")).toBeDefined();
    expect(screen.getByText("Project:")).toBeDefined();
    expect(screen.getByText("Team:")).toBeDefined();
    expect(
      screen.getByText("Templates & saves are scoped to this team."),
    ).toBeDefined();
  });

  it("switches tabs: Agents mounts the roster workspace, Processes mounts the pipeline editor (slice B), Templates stays staged", async () => {
    render(<TeamBuilderShell />);

    fireEvent.click(screen.getByRole("tab", { name: "Agents" }));
    expect(screen.getByTestId("agents-workspace")).toBeDefined();
    await waitFor(() => {
      expect(screen.getByTestId("ws-agent-a1")).toBeDefined();
    });
    expect(screen.getByRole("tabpanel").getAttribute("id")).toBe(
      "team-builder-panel-agents",
    );

    fireEvent.click(screen.getByRole("tab", { name: "Processes" }));
    await waitFor(() => {
      expect(
        screen.getByText(
          "the ordered steps this manager delegates, and who runs each",
        ),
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

  it("shows the worked-example empty state for a manager with no process (ISI-8082, Rev 2.2 B)", async () => {
    render(<TeamBuilderShell />);
    fireEvent.click(screen.getByRole("tab", { name: "Processes" }));
    await waitFor(() => {
      expect(
        screen.getByText("A worked pipeline, before you author your own:"),
      ).toBeDefined();
    });
    expect(screen.getByText("code")).toBeDefined();
    expect(screen.getByText(/executed by: Coder/)).toBeDefined();
  });

  it("renders ghost slots for unfilled roles in the hierarchy (ISI-8082, Rev 2.2 A)", async () => {
    render(<TeamBuilderShell />);
    await waitFor(() => {
      expect(screen.getByText("Team valid")).toBeDefined();
    });
    // Backend Dev has alphadog; CEO is unfilled → ghost slot.
    expect(screen.getByText("alphadog")).toBeDefined();
    expect(screen.getByText("⬚ no agent — ghost slot")).toBeDefined();
  });

  it("rebinds an agent's role through the picker write path (fetch detail → compose merge-PUT → one fresh dataset)", async () => {
    render(<TeamBuilderShell />);
    fireEvent.click(screen.getByRole("tab", { name: "Agents" }));
    expect(loadRoster).toHaveBeenCalledTimes(1);
    await waitFor(() => {
      expect(screen.getByTestId("ws-rebind")).toBeDefined();
    });

    fireEvent.click(screen.getByTestId("ws-rebind"));

    await waitFor(() => {
      expect(fetchAgentDetail).toHaveBeenCalledWith(
        "alphadog",
        expect.anything(),
        undefined,
      );
    });
    await waitFor(() => {
      expect(putCompose).toHaveBeenCalledWith(
        "agents",
        "alphadog",
        {
          name: "alphadog",
          runtimeRef: { name: "openclaw" },
          roleRef: { name: "CEO" },
          credentialSecretRef: { name: "cred" },
        },
        undefined,
      );
    });
    // The write reloads the ONE dataset (Agents + Hierarchy re-derive).
    await waitFor(() => {
      expect(loadRoster).toHaveBeenCalledTimes(2);
    });
  });

  it("surfaces a rejected rebind as an error, never silently (ISI-8082)", async () => {
    putCompose.mockRejectedValueOnce(
      new Error("admission rejected: roleRef dangling"),
    );
    render(<TeamBuilderShell />);
    fireEvent.click(screen.getByRole("tab", { name: "Agents" }));
    await waitFor(() => {
      expect(screen.getByTestId("ws-rebind")).toBeDefined();
    });
    fireEvent.click(screen.getByTestId("ws-rebind"));
    await waitFor(() => {
      expect(putCompose).toHaveBeenCalled();
    });
    await waitFor(() => {
      expect(loadRoster).toHaveBeenCalledTimes(1); // no reload on failure
    });
  });

  it("re-parents the agent optimistically before the write resolves (ISI-8145)", async () => {
    // Hold the compose PUT pending so only the optimistic update can move the row.
    let resolvePut: (() => void) | null = null;
    putCompose.mockReturnValueOnce(
      new Promise<void>((res) => {
        resolvePut = () => res(undefined);
      }),
    );
    render(<TeamBuilderShell />);
    fireEvent.click(screen.getByRole("tab", { name: "Agents" }));
    await waitFor(() => {
      expect(screen.getByTestId("ws-rebind")).toBeDefined();
    });
    // Before: alphadog holds Backend Dev.
    expect(screen.getByTestId("ws-agent-role-a1").textContent).toBe(
      "Backend Dev",
    );

    fireEvent.click(screen.getByTestId("ws-rebind"));

    // Optimistic: the roster the Agents tab renders already shows CEO, though
    // the PUT is still pending and NO reload has happened yet.
    await waitFor(() => {
      expect(screen.getByTestId("ws-agent-role-a1").textContent).toBe("CEO");
    });
    expect(loadRoster).toHaveBeenCalledTimes(1); // not yet reconciled
    resolvePut!();
    // After the write lands, the one dataset re-reads to reconcile.
    await waitFor(() => {
      expect(loadRoster).toHaveBeenCalledTimes(2);
    });
  });

  it("rolls the optimistic re-parent back when the write is rejected (ISI-8145)", async () => {
    putCompose.mockRejectedValueOnce(new Error("admission rejected"));
    render(<TeamBuilderShell />);
    fireEvent.click(screen.getByRole("tab", { name: "Agents" }));
    await waitFor(() => {
      expect(screen.getByTestId("ws-rebind")).toBeDefined();
    });

    fireEvent.click(screen.getByTestId("ws-rebind"));

    // The optimistic CEO is rolled back to Backend Dev on rejection — nothing
    // is left showing as written that was not.
    await waitFor(() => {
      expect(putCompose).toHaveBeenCalled();
    });
    await waitFor(() => {
      expect(screen.getByTestId("ws-agent-role-a1").textContent).toBe(
        "Backend Dev",
      );
    });
    expect(loadRoster).toHaveBeenCalledTimes(1); // no reconcile reload on failure
  });

  it("navigates the tablist with arrow keys", () => {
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
