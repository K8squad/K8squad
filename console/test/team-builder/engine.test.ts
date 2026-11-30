import { describe, expect, it } from "vitest";
import { deriveTeamBuilderState } from "@/lib/team-builder";
import type { TeamBuilderRole, TeamProcessStep } from "@/lib/team-builder";

const role = (
  id: string,
  reportsTo?: string | null,
  process?: TeamProcessStep[],
): TeamBuilderRole => {
  const r: TeamBuilderRole = {
    id,
    name: id,
    slug: id.toLowerCase(),
    reportsTo: reportsTo ?? null,
  };
  if (process) r.process = process;
  return r;
};

describe("team-builder engine", () => {
  it("derives a valid single-CEO tree with an indented spine", () => {
    const state = deriveTeamBuilderState([
      role("ceo"),
      role("vp", "ceo"),
      role("ic", "vp"),
    ]);
    expect(state.valid).toBe(true);
    expect(state.ceo?.id).toBe("ceo");
    expect(state.roots).toHaveLength(1);
    const vps = state.roots[0]?.children ?? [];
    expect(vps.map((n) => n.role.id)).toEqual(["vp"]);
    expect((vps[0]?.children ?? []).map((n) => n.role.id)).toEqual(["ic"]);
    expect(state.unparented).toEqual([]);
    expect(state.invariants.map((i) => [i.id, i.ok])).toEqual([
      ["single-ceo-root", true],
      ["acyclic-resolves-to-ceo", true],
      ["process-roles-resolve", true],
    ]);
  });

  it("flags a team with no CEO root", () => {
    const state = deriveTeamBuilderState([role("a", "b"), role("b", "a")]);
    const rule1 = state.invariants[0]!;
    expect(rule1.ok).toBe(false);
    expect(rule1.offenders).toEqual([]);
    expect(state.ceo).toBeNull();
    expect(state.valid).toBe(false);
    expect([...state.unparented].sort()).toEqual(["a", "b"]);
  });

  it("flags multiple CEO roots and lists them as offenders", () => {
    const state = deriveTeamBuilderState([
      role("ceo1"),
      role("ceo2"),
      role("ic", "ceo1"),
    ]);
    const rule1 = state.invariants[0]!;
    expect(rule1.ok).toBe(false);
    expect(rule1.offenders).toEqual(["ceo1", "ceo2"]);
  });

  it("detects cycles and keeps members out of the tree", () => {
    const state = deriveTeamBuilderState([
      role("ceo"),
      role("a", "b"),
      role("b", "a"),
    ]);
    const rule2 = state.invariants[1]!;
    expect(rule2.ok).toBe(false);
    expect([...rule2.offenders].sort()).toEqual(["a", "b"]);
    expect([...state.unparented].sort()).toEqual(["a", "b"]);
    expect(state.roots[0]?.children ?? []).toEqual([]);
  });

  it("detects a self-referencing role", () => {
    const state = deriveTeamBuilderState([role("ceo"), role("loop", "loop")]);
    const rule2 = state.invariants[1]!;
    expect(rule2.ok).toBe(false);
    expect(rule2.offenders).toEqual(["loop"]);
    expect(state.unparented).toEqual(["loop"]);
  });

  it("flags a role whose manager ref does not resolve", () => {
    const state = deriveTeamBuilderState([
      role("ceo"),
      role("orphan", "ghost"),
    ]);
    const rule2 = state.invariants[1]!;
    expect(rule2.ok).toBe(false);
    expect(rule2.offenders).toEqual(["orphan"]);
    expect(state.unparented).toEqual(["orphan"]);
  });

  it("accepts process stages that reference existing roles", () => {
    const state = deriveTeamBuilderState([
      { ...role("ceo"), process: [{ stage: "intake", roleRef: "support" }] },
      role("support", "ceo"),
    ]);
    expect(state.invariants[2]!.ok).toBe(true);
    expect(state.valid).toBe(true);
  });

  it("flags process stages that reference unknown roles", () => {
    const state = deriveTeamBuilderState([
      { ...role("ceo"), process: [{ stage: "intake", roleRef: "nobody" }] },
    ]);
    const rule3 = state.invariants[2]!;
    expect(rule3.ok).toBe(false);
    expect(rule3.offenders).toEqual(["ceo"]);
  });

  it("resolves roleRefs by id, slug, name, ref and role: prefix", () => {
    const ceo: TeamBuilderRole = {
      id: "r-1",
      name: "CEO",
      slug: "chief",
      ref: "role:chief",
      reportsTo: null,
    };
    const support: TeamBuilderRole = {
      id: "r-2",
      name: "Support",
      slug: "support",
      reportsTo: "r-1",
    };
    const state = deriveTeamBuilderState([ceo, support]);
    expect(state.valid).toBe(true);
    expect(state.resolveRef("r-1")?.id).toBe("r-1");
    expect(state.resolveRef("chief")?.id).toBe("r-1");
    expect(state.resolveRef("role:chief")?.id).toBe("r-1");
    expect(state.resolveRef("CEO")?.id).toBe("r-1");
    expect(state.resolveRef("role:support")?.id).toBe("r-2");
    expect(state.managerOf(support)?.id).toBe("r-1");
  });

  it("treats an empty team as invalid (no CEO root)", () => {
    const state = deriveTeamBuilderState([]);
    expect(state.valid).toBe(false);
    expect(state.invariants[0]!.ok).toBe(false);
    expect(state.roots).toEqual([]);
    expect(state.unparented).toEqual([]);
  });
});
