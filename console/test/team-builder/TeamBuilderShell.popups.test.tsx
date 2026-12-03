// ISI-8146 (Agents tab Phase 3, ISI-8085 R3/R4): the CLICK → POPUP CONTENT path.
//
// ISI-8139 proved the wiring (a rail selection lifts into the one shell drawer,
// which mounts NodeDetail) with NodeDetail mocked; ISI-8141 proved the Agents-tab
// ORG rail emits role / agent selections. This test closes the remaining gap —
// the ACTUAL popup content per the ISI-8142 mocks:
//   • R3 — clicking a role node opens the drawer showing that role's SKILLS
//          (default-skill chips) and MODELS (the role-tier model on the Model
//          tab), via the reused RoleSkillsPanel / RoleModelPanel.
//   • R4 — clicking an agent name opens the drawer showing the agent's model
//          INHERITED FROM ITS CURRENT ROLE — the server-painted effective-model
//          read-out with a "from Role: …" provenance chip, plus the agent-tier
//          "inherits from the role / org default" override copy.
//
// So NodeDetail, AgentsTeamWorkspace, RosterRail and the model/skills panels all
// render for real; only the roster LIST read and the per-node detail/effective-
// model GETs are stubbed. The A5/Phase-0 question (does the data model carry
// role→agent model inheritance?) is answered YES by this very path: the resolver
// route returns tier:"role", and the agent override is blank = inherited.

import { beforeEach, describe, expect, it, vi } from "vitest";
import {
  fireEvent,
  render,
  screen,
  waitFor,
  within,
} from "@testing-library/react";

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

import { TeamBuilderShell } from "@/components/team-builder/TeamBuilderShell";
import type { Roster } from "@/lib/agents/roster";

// CEO ← Backend Engineer (held by Turing). Backend Engineer carries two default
// skills; its role-tier model and the agent's effective model both come back as
// claude-opus-4-8 from the stubbed reads below.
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
          id: "a-turing",
          name: "Turing",
          namespace: "default",
          role: "Backend Engineer",
          skillCount: 6,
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
      name: "Backend Engineer",
      namespace: "default",
      uid: "role-backend",
      defaultSkills: ["code-review", "security-review"],
    },
  ],
  skills: [],
  orgDefault: { kind: "orgDefault", name: "Default model" },
};
// Give the roles a reportsTo spine so the ORG rail renders the role tree
// (CEO root → Backend Engineer), mirroring the Hierarchy tab.
(roster.roles[0] as { spec?: unknown }).spec = { reportsTo: null };
(roster.roles[1] as { spec?: unknown }).spec = { reportsTo: "CEO" };

function json(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { "content-type": "application/json" },
  });
}

// Route the per-node detail / effective-model GETs NodeDetail's panels issue.
// The effective-model check must precede the plain /agents/ match.
function routeFetch(url: RequestInfo | URL): Response {
  const u = String(url);
  if (u.includes("/effective-model")) {
    // R4: the agent inherits from its current role — tier:"role" with the role
    // name is exactly the "from Role: …" provenance the popup must surface.
    return json({
      model: "claude-opus-4-8",
      tier: "role",
      roleName: "Backend Engineer",
    });
  }
  if (/\/api\/squad\/roles\//.test(u)) {
    // R3: the role-tier model the Model tab reads + the blast-radius index.
    return json({
      name: "Backend Engineer",
      promptRef: { name: "" },
      model: "claude-opus-4-8",
      fallbackModel: null,
      defaultSkills: [],
      resourceVersion: "1",
      usedBy: { agents: ["Turing"] },
    });
  }
  if (/\/api\/squad\/agents\//.test(u)) {
    // The agent authoring spec: model "" ⇒ no agent-tier override ⇒ inherited.
    return json({
      name: "Turing",
      runtimeRef: { name: "rt" },
      roleRef: { name: "Backend Engineer" },
      skillRefs: [],
      model: "",
      credentialSecretRef: { name: "sec" },
      fallbackModel: null,
    });
  }
  return json({});
}

beforeEach(() => {
  loadRoster.mockReset().mockResolvedValue(roster);
  loadScopeOptions.mockReset().mockResolvedValue({ teams: [], projects: [] });
  vi.stubGlobal(
    "fetch",
    vi.fn((url: RequestInfo | URL) => Promise.resolve(routeFetch(url))),
  );
});

/** Switch to the Agents tab and wait for its ORG role rail to render. */
async function openAgentsTab() {
  render(<TeamBuilderShell />);
  await waitFor(() => expect(loadRoster).toHaveBeenCalled());
  fireEvent.click(screen.getByRole("tab", { name: "Agents" }));
  // The ORG axis renders the role-based tree (ISI-8141).
  await waitFor(() =>
    expect(screen.getByText("♛")).toBeDefined(),
  );
}

/** The ORG-group rail container — scopes queries away from the Library list. */
function orgGroup(): HTMLElement {
  return screen.getByText("Org").closest(".roster-rail__group") as HTMLElement;
}

describe("Agents tab click-popups (ISI-8146)", () => {
  it("R3: clicking a role node opens the drawer with that role's skills AND models", async () => {
    await openAgentsTab();

    // Click the Backend Engineer ROLE node in the ORG tree (not the Library row,
    // not the twisty) — the role row carries the roster-rail__row--role class.
    const roleRow = within(orgGroup())
      .getAllByRole("button")
      .find(
        (b) =>
          b.className.includes("roster-rail__row--role") &&
          (b.textContent ?? "").includes("Backend Engineer"),
      )!;
    fireEvent.click(roleRow);

    // The one shell drawer opens, titled by the role.
    const dialog = await screen.findByRole("dialog");
    expect(dialog.getAttribute("aria-label")).toBe("Backend Engineer");

    // SKILLS — the role's default skills render as chips on the Overview.
    expect(within(dialog).getByText("code-review")).toBeDefined();
    expect(within(dialog).getByText("security-review")).toBeDefined();

    // MODELS — the Model tab hosts the reused RoleModelPanel, which reads the
    // role-tier model (claude-opus-4-8, "role default").
    fireEvent.click(within(dialog).getByRole("tab", { name: "Model" }));
    await waitFor(() =>
      expect(within(dialog).getByText("claude-opus-4-8")).toBeDefined(),
    );
    expect(within(dialog).getByText("role default")).toBeDefined();
  });

  it("R4: clicking an agent name opens the drawer with its role-INHERITED model", async () => {
    await openAgentsTab();

    // Click the agent's name — the row routes an { kind:"agent" } selection up.
    fireEvent.click(within(orgGroup()).getByText("Turing"));

    const dialog = await screen.findByRole("dialog");
    expect(dialog.getAttribute("aria-label")).toBe("Turing");

    // The Overview's effective-model read-out shows the model resolved FROM THE
    // ROLE — the server-painted "from Role: Backend Engineer" provenance chip.
    await waitFor(() =>
      expect(within(dialog).getByText("claude-opus-4-8")).toBeDefined(),
    );
    expect(
      within(dialog).getByText("from Role: Backend Engineer"),
    ).toBeDefined();

    // The Model tab makes the inheritance explicit: no agent-tier override, so
    // the agent "inherits from the role / org default", with an Override action.
    fireEvent.click(within(dialog).getByRole("tab", { name: "Model" }));
    await waitFor(() =>
      expect(
        within(dialog).getByText(/inherits from the role \/ org default/i),
      ).toBeDefined(),
    );
  });

  it("opens no drawer until a role or agent is clicked", async () => {
    await openAgentsTab();
    expect(screen.queryByRole("dialog")).toBeNull();
  });
});
