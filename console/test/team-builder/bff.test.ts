import { describe, expect, it } from "vitest";

import type { AgentWire } from "@/lib/agents/roster";
import {
  mapRosterToTeamBuilder,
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
});
