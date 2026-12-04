import { describe, expect, it } from "vitest";

import {
  buildCreateAgentBody,
  DEFAULT_AGENT_CREDENTIAL_SECRET,
  DEFAULT_AGENT_RUNTIME,
  roleLessAgents,
  rosterAgentNames,
  UNASSIGNED_ROLE_REF,
  validateNewAgentName,
} from "@/lib/agents/addAgent";
import type { Roster, RosterAgent } from "@/lib/agents/roster";
import {
  buildRosterOrgHierarchy,
  type TeamBuilderRole,
} from "@/lib/team-builder";

function agent(name: string, role?: string): RosterAgent {
  return {
    kind: "agent",
    id: name,
    name,
    namespace: "ns",
    skillCount: 0,
    role,
  };
}

const roles: TeamBuilderRole[] = [
  { id: "ceo", name: "CEO", slug: "ceo", ref: "CEO", reportsTo: null },
  { id: "be", name: "Backend", slug: "be", ref: "Backend", reportsTo: "ceo" },
];

// ada → CEO (placed), newton → no role, ghost → off-team role.
const agents = [agent("ada", "CEO"), agent("newton"), agent("ghost", "Ghost")];

const roster: Roster = {
  teams: [
    {
      kind: "team",
      name: "Squad",
      namespace: "ns",
      uid: "t1",
      agentCount: agents.length,
      projectCount: 0,
      agents,
    },
  ],
  roles: roles.map((r) => ({
    kind: "role",
    name: r.name,
    namespace: "ns",
    uid: r.id,
    defaultSkills: [],
  })),
  skills: [],
  orgDefault: { kind: "orgDefault", name: "Default model" },
};

describe("roleLessAgents (ISI-8147)", () => {
  it("returns the Unassigned-tray occupants from the org hierarchy", () => {
    const org = buildRosterOrgHierarchy(roles, agents);
    const names = roleLessAgents(roster, org).map((a) => a.name);
    expect(names).toContain("newton"); // no role
    expect(names).toContain("ghost"); // role not in this team
    expect(names).not.toContain("ada"); // placed under CEO
  });

  it("derives the set from the roster when no hierarchy is supplied", () => {
    const names = roleLessAgents(roster)
      .map((a) => a.name)
      .sort();
    expect(names).toEqual(["ghost", "newton"]);
  });

  it("agrees with the org hierarchy's unassignedAgents (never drifts)", () => {
    const org = buildRosterOrgHierarchy(roles, agents);
    expect(roleLessAgents(roster, org)).toBe(org.unassignedAgents);
  });
});

describe("validateNewAgentName (ISI-8147)", () => {
  it("requires a name", () => {
    expect(validateNewAgentName(roster, "")).toMatch(/required/i);
    expect(validateNewAgentName(roster, "   ")).toMatch(/required/i);
  });

  it("enforces the DNS-1123 label shape", () => {
    expect(validateNewAgentName(roster, "Newton")).toMatch(/DNS-1123/);
    expect(validateNewAgentName(roster, "has space")).toMatch(/DNS-1123/);
    expect(validateNewAgentName(roster, "-lead")).toMatch(/DNS-1123/);
    expect(validateNewAgentName(roster, "a".repeat(254))).toMatch(/253/);
  });

  it("rejects an already-taken name", () => {
    expect(validateNewAgentName(roster, "ada")).toMatch(/already exists/i);
  });

  it("accepts a fresh valid label", () => {
    expect(validateNewAgentName(roster, "turing")).toBeNull();
    expect(validateNewAgentName(roster, "agent-7")).toBeNull();
  });
});

describe("buildCreateAgentBody (ISI-8147)", () => {
  it("pins roleRef to the UNASSIGNED sentinel so it lands in the tray", () => {
    const body = buildCreateAgentBody({ name: "turing" });
    expect(body).toMatchObject({
      name: "turing",
      roleRef: { name: UNASSIGNED_ROLE_REF },
      runtimeRef: { name: DEFAULT_AGENT_RUNTIME },
      credentialSecretRef: { name: DEFAULT_AGENT_CREDENTIAL_SECRET },
    });
  });

  it("trims the name and honours runtime/credential overrides", () => {
    const body = buildCreateAgentBody({
      name: "  turing  ",
      runtime: "crewai",
      credentialSecret: "my-secret",
    });
    expect(body.name).toBe("turing");
    expect(body.runtimeRef).toEqual({ name: "crewai" });
    expect(body.credentialSecretRef).toEqual({ name: "my-secret" });
  });

  it("the sentinel role is NOT a team role (so orgRail trays it)", () => {
    const teamRoleNames = new Set(roster.roles.map((r) => r.name));
    expect(teamRoleNames.has(UNASSIGNED_ROLE_REF)).toBe(false);
  });
});

describe("rosterAgentNames", () => {
  it("collects every agent name across teams", () => {
    expect([...rosterAgentNames(roster)].sort()).toEqual([
      "ada",
      "ghost",
      "newton",
    ]);
  });
});
