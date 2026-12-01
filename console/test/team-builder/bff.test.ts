import { describe, expect, it, vi } from "vitest";

import type { AgentWire } from "@/lib/agents/roster";
import {
  mapRosterToTeamBuilder,
  saveTeamBuilderRoles,
  type TeamBuilderSourceRole,
} from "@/lib/team-builder/bff";

const roles: TeamBuilderSourceRole[] = [
  {
    name: "CEO",
    namespace: "default",
    uid: "role-ceo",
    defaultSkills: ["planning"],
  },
  {
    name: "Backend Dev",
    namespace: "default",
    uid: "role-backend",
    defaultSkills: ["go", "k8s"],
  },
  {
    name: "Review Bot",
    namespace: "default",
    uid: "role-review",
    defaultSkills: [],
  },
];

const agents: AgentWire[] = [
  {
    id: "a1",
    name: "alphadog",
    namespace: "default",
    role: "Backend Dev",
    skillCount: 2,
  },
  {
    id: "a2",
    name: "reviewer-01",
    namespace: "default",
    role: "Review Bot",
    skillCount: 1,
  },
  { id: "a3", name: "unbound", namespace: "default", skillCount: 0 },
];

describe("mapRosterToTeamBuilder", () => {
  it("maps roster wire roles into engine roles (id/slug/ref; no manager without spec)", () => {
    const projection = mapRosterToTeamBuilder(roles, agents);
    expect(projection.roles).toHaveLength(3);
    const ceo = projection.roles.find((r) => r.name === "CEO");
    expect(ceo).toMatchObject({ id: "role-ceo", slug: "ceo", ref: "CEO" });
    expect(ceo?.reportsTo).toBeUndefined();
    const backend = projection.roles.find((r) => r.name === "Backend Dev");
    expect(backend?.slug).toBe("backend-dev");
  });

  it("carries Role.spec.reportsTo and process steps through the seam", () => {
    const withSpec: TeamBuilderSourceRole[] = [
      { ...roles[0], spec: { reportsTo: null } },
      {
        ...roles[1],
        spec: {
          reportsTo: "CEO",
          process: [{ stage: "intake", roleRef: "CEO" }],
        },
      },
    ];
    const projection = mapRosterToTeamBuilder(withSpec, []);
    expect(projection.roles[0].reportsTo).toBeNull();
    expect(projection.roles[1].reportsTo).toBe("CEO");
    expect(projection.roles[1].process).toEqual([
      { stage: "intake", roleRef: "CEO" },
    ]);
  });

  it("indexes bound agent names and inherited skill chips by engine role id", () => {
    const projection = mapRosterToTeamBuilder(roles, agents);
    expect(projection.agentNamesByRole["role-backend"]).toBe("alphadog");
    expect(projection.agentNamesByRole["role-review"]).toBe("reviewer-01");
    expect(projection.agentNamesByRole["role-ceo"]).toBeUndefined();
    expect(projection.skillsByRole["role-backend"]).toEqual(["go", "k8s"]);
    expect(projection.skillsByRole["role-review"]).toBeUndefined();
  });

  it("builds the agent→role assignment dataset (ISI-8082, Rev 2.2 A)", () => {
    const projection = mapRosterToTeamBuilder(roles, agents);
    // Bound agents keyed by engine role id with their roster ids.
    expect(projection.agentsByRole["role-backend"]).toEqual([
      { id: "a1", name: "alphadog" },
    ]);
    expect(projection.agentsByRole["role-review"]).toEqual([
      { id: "a2", name: "reviewer-01" },
    ]);
    // A role with no bound agent has no entry — the ghost-slot case.
    expect(projection.agentsByRole["role-ceo"]).toBeUndefined();
    // An agent with no role never lands in a slot.
    expect(JSON.stringify(projection.agentsByRole)).not.toContain("unbound");
  });

  it("groups multiple agents on one role and derives the joined display string", () => {
    const two: AgentWire[] = [
      { ...agents[0]! },
      {
        id: "a4",
        name: "betafish",
        namespace: "default",
        role: "Backend Dev",
        skillCount: 0,
      },
    ];
    const projection = mapRosterToTeamBuilder(roles, two);
    expect(projection.agentsByRole["role-backend"]).toEqual([
      { id: "a1", name: "alphadog" },
      { id: "a4", name: "betafish" },
    ]);
    expect(projection.agentNamesByRole["role-backend"]).toBe(
      "alphadog, betafish",
    );
  });

  it("treats an agent whose role is outside the mapped roster as unassigned", () => {
    const stray: AgentWire[] = [
      {
        id: "a5",
        name: "stray",
        namespace: "default",
        role: "Ghost Role",
        skillCount: 0,
      },
    ];
    const projection = mapRosterToTeamBuilder(roles, stray);
    expect(Object.keys(projection.agentsByRole)).toHaveLength(0);
  });
});

describe("saveTeamBuilderRoles (ISI-8083 compose write seam)", () => {
  it("merge-PUTs each role to /api/compose/roles/{ref} with the flat merge body", async () => {
    const calls: Array<{ url: string; init: RequestInit }> = [];
    vi.stubGlobal(
      "fetch",
      vi.fn(async (url: string, init: RequestInit) => {
        calls.push({ url, init });
        return new Response(null, { status: 200 });
      }),
    );
    try {
      const projection = mapRosterToTeamBuilder(
        [
          {
            name: "CEO",
            namespace: "default",
            uid: "u-ceo",
            defaultSkills: [],
            spec: { reportsTo: null },
          },
          {
            name: "Architect",
            namespace: "default",
            uid: "u-arch",
            defaultSkills: [],
            spec: {
              reportsTo: "CEO",
              process: [{ stage: "design", roleRef: "Architect" }],
            },
          },
        ],
        [],
      );
      await saveTeamBuilderRoles(projection.roles, "team-uid-1");
    } finally {
      vi.unstubAllGlobals();
    }
    expect(calls).toHaveLength(2);
    expect(calls[0]?.url).toBe("/api/compose/roles/CEO?team=team-uid-1");
    expect(calls[0]?.init.method).toBe("PUT");
    expect(JSON.parse(String(calls[0]?.init.body))).toEqual({
      reportsTo: null,
      process: null,
    });
    expect(JSON.parse(String(calls[1]?.init.body))).toEqual({
      reportsTo: { name: "CEO" },
      process: [{ stage: "design", roleRef: { name: "Architect" } }],
    });
    expect(String(calls[1]?.init.body)).not.toContain('"spec"');
  });

  it("throws TeamBuilderSaveError with the verbatim status on a rejected save", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn(async () => new Response("nope", { status: 405 })),
    );
    try {
      const projection = mapRosterToTeamBuilder(
        [
          {
            name: "CEO",
            namespace: "default",
            uid: "u-ceo",
            defaultSkills: [],
          },
        ],
        [],
      );
      await expect(saveTeamBuilderRoles(projection.roles)).rejects.toThrow(
        /HTTP 405/,
      );
    } finally {
      vi.unstubAllGlobals();
    }
  });
});
