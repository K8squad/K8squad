import { describe, expect, it } from "vitest";
import {
  buildRosterOrgHierarchy,
  filterOrgHierarchy,
  type RosterOrgRoleNode,
} from "@/lib/team-builder";
import type { TeamBuilderRole } from "@/lib/team-builder";
import type { RosterAgent } from "@/lib/agents/roster";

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

const team: TeamBuilderRole[] = [
  { id: "ceo", name: "CEO", slug: "ceo", ref: "CEO", reportsTo: null },
  { id: "vp", name: "VP", slug: "vp", ref: "VP", reportsTo: "ceo" },
  { id: "ic", name: "IC", slug: "ic", ref: "IC", reportsTo: "vp" },
];

/** Depth-first role-name order the rail renders the ORG tree in. */
function roleOrder(nodes: RosterOrgRoleNode[]): string[] {
  return nodes.flatMap((n) => [n.roleName, ...roleOrder(n.children)]);
}

describe("buildRosterOrgHierarchy", () => {
  it("nests roles by reportsTo with the CEO at the root", () => {
    const h = buildRosterOrgHierarchy(team, []);
    expect(h.roots).toHaveLength(1);
    expect(h.roots[0]!.roleName).toBe("CEO");
    expect(h.roots[0]!.isCeo).toBe(true);
    // Root → child → grandchild, depth-first.
    expect(roleOrder(h.roots)).toEqual(["CEO", "VP", "IC"]);
    expect(h.unparented).toHaveLength(0);
    expect(h.unassignedAgents).toHaveLength(0);
  });

  it("hangs agents under their role by role name", () => {
    const h = buildRosterOrgHierarchy(team, [
      agent("ada", "VP"),
      agent("grace", "VP"),
      agent("boss", "CEO"),
    ]);
    const ceo = h.roots[0]!;
    expect(ceo.agents.map((a) => a.name)).toEqual(["boss"]);
    const vp = ceo.children.find((c) => c.roleName === "VP")!;
    expect(vp.agents.map((a) => a.name)).toEqual(["ada", "grace"]);
  });

  it("collects agents with no role or an unknown role as unassigned", () => {
    const h = buildRosterOrgHierarchy(team, [
      agent("nobody"),
      agent("stray", "Ghost"),
      agent("ada", "VP"),
    ]);
    expect(h.unassignedAgents.map((a) => a.name)).toEqual(["nobody", "stray"]);
    const vp = h.roots[0]!.children.find((c) => c.roleName === "VP")!;
    expect(vp.agents.map((a) => a.name)).toEqual(["ada"]);
  });

  it("surfaces roles that cannot reach a root as unparented, with their agents", () => {
    const cyclic: TeamBuilderRole[] = [
      { id: "ceo", name: "CEO", slug: "ceo", reportsTo: null },
      { id: "a", name: "A", slug: "a", reportsTo: "b" },
      { id: "b", name: "B", slug: "b", reportsTo: "a" },
    ];
    const h = buildRosterOrgHierarchy(cyclic, [agent("x", "A")]);
    expect(roleOrder(h.roots)).toEqual(["CEO"]);
    expect(h.unparented.map((n) => n.roleName).sort()).toEqual(["A", "B"]);
    const nodeA = h.unparented.find((n) => n.roleName === "A")!;
    expect(nodeA.agents.map((a) => a.name)).toEqual(["x"]);
  });
});

describe("filterOrgHierarchy", () => {
  const h = buildRosterOrgHierarchy(team, [agent("ada", "VP")]);

  it("returns the same reference for an empty query", () => {
    expect(filterOrgHierarchy(h, "   ")).toBe(h);
  });

  it("keeps a role's whole subtree when the role name matches", () => {
    const f = filterOrgHierarchy(h, "ceo");
    expect(roleOrder(f.roots)).toEqual(["CEO", "VP", "IC"]);
  });

  it("keeps the ancestor chain of a matching agent", () => {
    const f = filterOrgHierarchy(h, "ada");
    // CEO kept (has a surviving descendant), VP kept (matching agent), IC dropped.
    expect(roleOrder(f.roots)).toEqual(["CEO", "VP"]);
    const vp = f.roots[0]!.children[0]!;
    expect(vp.agents.map((a) => a.name)).toEqual(["ada"]);
  });

  it("drops branches with no match", () => {
    const f = filterOrgHierarchy(h, "zzz");
    expect(f.roots).toHaveLength(0);
    expect(f.unassignedAgents).toHaveLength(0);
  });
});
