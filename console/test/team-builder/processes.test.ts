import { describe, expect, it } from "vitest";
import {
  deriveTeamBuilderState,
  moveProcessStep,
  reorderProcessSteps,
  validateProcessOwner,
} from "@/lib/team-builder";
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

// winston (architect) manages coder; architect reports to ceo, not winston.
const team = (): TeamBuilderRole[] => [
  role("ceo"),
  role("winston", "ceo"),
  role("coder", "winston"),
  role("architect", "ceo"),
];

const winston = (state: ReturnType<typeof deriveTeamBuilderState>) =>
  state.roles.find((r) => r.id === "winston")!;

describe("process owner validation (Processes editor, ISI-8026)", () => {
  it("green: a direct-report owner is valid", () => {
    const state = deriveTeamBuilderState(team());
    const v = validateProcessOwner(state, winston(state), "coder");
    expect(v.status).toBe("valid");
    expect(v.owner?.id).toBe("coder");
    expect(v.message).toContain("direct report");
  });

  it("amber: an owner outside the manager's reports is an allowed cross-team advisory", () => {
    const state = deriveTeamBuilderState(team());
    const v = validateProcessOwner(state, winston(state), "architect");
    expect(v.status).toBe("advisory");
    expect(v.owner?.id).toBe("architect");
    expect(v.message).toContain("cross-team");
  });

  it("red: an owner that is not a role in the team blocks Save", () => {
    const state = deriveTeamBuilderState(team());
    const v = validateProcessOwner(state, winston(state), "qa-lead");
    expect(v.status).toBe("invalid");
    expect(v.owner).toBeUndefined();
    expect(v.message).toContain("not a role in this team");
    expect(v.message).toContain("pick an existing role or add it first");
  });

  it("an empty owner ref is invalid and prompts to pick a role", () => {
    const state = deriveTeamBuilderState(team());
    const v = validateProcessOwner(state, winston(state), "");
    expect(v.status).toBe("invalid");
    expect(v.message).toContain("pick");
  });

  it("red owners are the same offenders invariant 3 reports at team level", () => {
    const state = deriveTeamBuilderState([
      role("ceo"),
      {
        ...role("winston", "ceo"),
        process: [{ stage: "prd", roleRef: "qa-lead" }],
      },
      role("coder", "winston"),
      role("architect", "ceo"),
    ]);
    const rule3 = state.invariants[2]!;
    expect(rule3.ok).toBe(false);
    expect(rule3.offenders).toEqual(["winston"]);
  });
});

describe("process stage reorder (Processes editor, ISI-8026)", () => {
  const steps: TeamProcessStep[] = [
    { stage: "code", roleRef: "coder" },
    { stage: "review", roleRef: "architect" },
    { stage: "test", roleRef: "coder" },
  ];
  const stages = (list: TeamProcessStep[]) => list.map((s) => s.stage);

  it("moves a stage up and down", () => {
    expect(stages(moveProcessStep(steps, 1, -1))).toEqual([
      "review",
      "code",
      "test",
    ]);
    expect(stages(moveProcessStep(steps, 0, 1))).toEqual([
      "review",
      "code",
      "test",
    ]);
  });

  it("clamps at both ends", () => {
    expect(moveProcessStep(steps, 0, -1)).toEqual(steps);
    expect(moveProcessStep(steps, 2, 1)).toEqual(steps);
  });

  it("reorders via drag from -> to", () => {
    expect(stages(reorderProcessSteps(steps, 2, 0))).toEqual([
      "test",
      "code",
      "review",
    ]);
    expect(stages(reorderProcessSteps(steps, 0, 2))).toEqual([
      "review",
      "test",
      "code",
    ]);
  });

  it("drag reorder clamps the target index", () => {
    expect(stages(reorderProcessSteps(steps, 0, 99))).toEqual([
      "review",
      "test",
      "code",
    ]);
    expect(stages(reorderProcessSteps(steps, 1, -99))).toEqual([
      "review",
      "code",
      "test",
    ]);
  });

  it("is pure: no-op drops return the input array unchanged", () => {
    expect(reorderProcessSteps(steps, -1, 1)).toBe(steps);
    expect(reorderProcessSteps(steps, 3, 0)).toBe(steps);
    expect(reorderProcessSteps(steps, 1, 1)).toBe(steps);
  });
});
