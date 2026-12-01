/**
 * Team Builder templates — ISI-8027 slice C (ISI-8037).
 *
 * Four starting shapes (wireframe isi-8019-templates): BMAD Full Squad seeded
 * from examples/bmad-team/05-roles.yaml (13 roles, 3 managers, 2 pipelines),
 * Lean Eng Pod, Flat (legacy, de-emphasized) and Blank (CEO only). Applying a
 * template drops a valid starting tree the user then edits; applyTemplate
 * returns deep copies with fresh ids so node identity is per-application.
 */

import type { TeamBuilderRole, TeamProcessStep } from "./types";

/** One starter squad shape. */
export interface TeamTemplate {
  id: string;
  name: string;
  blurb: string;
  /** The Flat migration default — rendered de-emphasized. */
  legacy?: boolean;
  roles: TeamBuilderRole[];
}

function role(
  name: string,
  slug: string,
  reportsTo: string | null,
  process?: TeamProcessStep[],
): TeamBuilderRole {
  return {
    // Placeholder id — applyTemplate rewrites ids per application.
    id: "tpl-" + slug,
    name,
    slug,
    ref: slug,
    reportsTo: reportsTo ?? undefined,
    process,
  };
}

// BMAD full squad — mirrors examples/bmad-team/05-roles.yaml: 13 roles, ceo
// root; product-manager/architect/ux-designer report to ceo;
// brainstormer/challenger/content-writer -> product-manager;
// code-reviewer/test-architect/coder/devops-engineer/observability-engineer
// -> architect; graphical-designer -> ux-designer. The YAML carries no
// spec.process, so the two pipelines follow the brief:
// pm brainstorm -> prd -> architecture, eng code -> review -> test.
const bmadFullSquad: TeamBuilderRole[] = [
  role("CEO", "ceo", null),
  role("Product Manager", "product-manager", "ceo", [
    { stage: "brainstorm", roleRef: "brainstormer" },
    { stage: "prd", roleRef: "content-writer" },
    { stage: "architecture", roleRef: "architect" },
  ]),
  role("Architect", "architect", "ceo", [
    { stage: "code", roleRef: "coder" },
    { stage: "review", roleRef: "code-reviewer" },
    { stage: "test", roleRef: "test-architect" },
  ]),
  role("UX Designer", "ux-designer", "ceo"),
  role("Brainstormer", "brainstormer", "product-manager"),
  role("Challenger", "challenger", "product-manager"),
  role("Content Writer", "content-writer", "product-manager"),
  role("Code Reviewer", "code-reviewer", "architect"),
  role("Test Architect", "test-architect", "architect"),
  role("Coder", "coder", "architect"),
  role("DevOps Engineer", "devops-engineer", "architect"),
  role("Observability Engineer", "observability-engineer", "architect"),
  role("Graphical Designer", "graphical-designer", "ux-designer"),
];

const leanEngPod: TeamBuilderRole[] = [
  role("CEO", "ceo", null),
  role("Eng Manager", "eng-manager", "ceo", [
    { stage: "code", roleRef: "coder" },
    { stage: "review", roleRef: "code-reviewer" },
    { stage: "test", roleRef: "eng-manager" },
  ]),
  role("Coder", "coder", "eng-manager"),
  role("Code Reviewer", "code-reviewer", "eng-manager"),
];

const flatLegacy: TeamBuilderRole[] = [
  role("CEO", "ceo", null),
  role("Backend Dev", "backend-dev", "ceo"),
  role("Frontend Dev", "frontend-dev", "ceo"),
  role("QA", "qa", "ceo"),
  role("DevOps", "devops", "ceo"),
];

const blank: TeamBuilderRole[] = [role("CEO", "ceo", null)];

/** The gallery, wireframe order. */
export const TEAM_TEMPLATES: readonly TeamTemplate[] = [
  {
    id: "bmad-full-squad",
    name: "BMAD Full Squad",
    blurb:
      "The full BMAD method squad: product and engineering under the CEO, UX with a graphical designer, both pipelines preloaded.",
    roles: bmadFullSquad,
  },
  {
    id: "lean-eng-pod",
    name: "Lean Eng Pod",
    blurb:
      "A small engineering pod: one manager, a coder and a reviewer on the code -> review -> test pipeline.",
    roles: leanEngPod,
  },
  {
    id: "flat-legacy",
    name: "Flat",
    blurb:
      "Legacy flat shape: everyone reports straight to the CEO, no process. The migration default — kept but de-emphasized.",
    legacy: true,
    roles: flatLegacy,
  },
  {
    id: "blank",
    name: "Blank",
    blurb: "Just a CEO. Build the hierarchy and processes from scratch.",
    roles: blank,
  },
];

let applySequence = 0;

/**
 * Deep-copy a template's roles with fresh ids (per application). reportsTo
 * and process roleRefs keep the template's stable refs, which the engine's
 * multi-key index resolves regardless of the id rewrite.
 */
export function applyTemplate(id: string): TeamBuilderRole[] {
  const template = TEAM_TEMPLATES.find((candidate) => candidate.id === id);
  if (!template) throw new Error("Unknown team template: " + id);
  applySequence += 1;
  const prefix = template.id + "-" + String(applySequence);
  return template.roles.map((templateRole) => ({
    ...templateRole,
    id: prefix + "-" + templateRole.slug,
    process: templateRole.process?.map((step) => ({ ...step })),
  }));
}
