import { describe, expect, it } from "vitest";
import { TEAM_TEMPLATES, applyTemplate } from "@/lib/team-builder/templates";
import { deriveTeamBuilderState } from "@/lib/team-builder/engine";

describe("team templates", () => {
  it("ships the four templates in wireframe order", () => {
    expect(TEAM_TEMPLATES.map((template) => template.id)).toEqual([
      "bmad-full-squad",
      "lean-eng-pod",
      "flat-legacy",
      "blank",
    ]);
  });

  it("every template drops a valid starting tree", () => {
    for (const template of TEAM_TEMPLATES) {
      const state = deriveTeamBuilderState(applyTemplate(template.id));
      expect(state.valid, template.id).toBe(true);
    }
  });

  it("bmad-full-squad seeds 13 roles, 1 root and 2 pipelines", () => {
    const roles = applyTemplate("bmad-full-squad");
    const state = deriveTeamBuilderState(roles);
    expect(roles).toHaveLength(13);
    expect(state.roots).toHaveLength(1);
    const pipelines = roles.filter((role) => (role.process ?? []).length > 0);
    expect(pipelines.map((role) => role.slug)).toEqual([
      "product-manager",
      "architect",
    ]);
    expect(pipelines[0]!.process!.map((step) => step.stage)).toEqual([
      "brainstorm",
      "prd",
      "architecture",
    ]);
    expect(pipelines[1]!.process!.map((step) => step.stage)).toEqual([
      "code",
      "review",
      "test",
    ]);
  });

  it("marks flat-legacy as the de-emphasized legacy shape with no process", () => {
    const flat = TEAM_TEMPLATES.find(
      (template) => template.id === "flat-legacy",
    )!;
    expect(flat.legacy).toBe(true);
    expect(
      flat.roles.every((role) => !role.reportsTo || role.reportsTo === "ceo"),
    ).toBe(true);
    expect(flat.roles.every((role) => (role.process ?? []).length === 0)).toBe(
      true,
    );
  });

  it("blank is the CEO-only starter", () => {
    const roles = applyTemplate("blank");
    expect(roles).toHaveLength(1);
    expect(roles[0]!.slug).toBe("ceo");
    expect(deriveTeamBuilderState(roles).valid).toBe(true);
  });

  it("applyTemplate returns fresh copies with fresh ids", () => {
    const first = applyTemplate("lean-eng-pod");
    const second = applyTemplate("lean-eng-pod");
    expect(first.map((role) => role.id)).not.toEqual(
      second.map((role) => role.id),
    );
    first[0]!.name = "Mutated";
    first[1]!.process = [{ stage: "x", roleRef: "nobody" }];
    const third = applyTemplate("lean-eng-pod");
    expect(third[0]!.name).toBe("CEO");
    expect(third[1]!.process!.map((step) => step.stage)).toEqual([
      "code",
      "review",
      "test",
    ]);
  });

  it("throws on an unknown template id", () => {
    expect(() => applyTemplate("nope")).toThrow();
  });
});
