/**
 * Team Builder Processes helpers — ISI-8022 slice B (ISI-8026).
 *
 * Per-stage owner validation and reorder primitives for the Processes editor,
 * layered on slice A's shared engine state (./engine — resolveRef / managerOf):
 *   valid    — owner is a role in the team (a direct report of this manager)
 *   advisory — owner exists but is not a direct report: cross-team hand-off,
 *              allowed (matches the backend, which permits it)
 *   invalid  — owner names a role not in the team: blocks Save
 * Pure functions: same input in, same state out — safe in render and tests.
 */
import type { TeamBuilderState } from "./engine";
import type { TeamBuilderRole, TeamProcessStep } from "./types";

/** The three inline owner-validation states rendered by the Processes tab. */
export type ProcessOwnerStatus = "valid" | "advisory" | "invalid";

/** One stage's owner validation, as rendered under the stage card. */
export interface ProcessOwnerValidation {
  status: ProcessOwnerStatus;
  /** Icon + text + state (never color alone). */
  message: string;
  /** The resolved owner role, when the roleRef names one. */
  owner?: TeamBuilderRole;
}

/**
 * Validate one stage's owner for a manager's pipeline, on the shared engine
 * state. invalid is the only Save-blocking state (invariant 3 reports the same
 * offenders at team level); advisory is permitted and only flagged.
 */
export function validateProcessOwner(
  state: TeamBuilderState,
  manager: TeamBuilderRole,
  roleRef: string,
): ProcessOwnerValidation {
  const owner = roleRef ? state.resolveRef(roleRef) : undefined;
  if (!owner) {
    return {
      status: "invalid",
      message: roleRef
        ? 'Owner "' +
          roleRef +
          '" is not a role in this team — pick an existing role or add it first.'
        : "No owner yet — pick the role that runs this stage.",
    };
  }
  const reportsTo = state.managerOf(owner);
  if (reportsTo && reportsTo.id === manager.id) {
    return {
      status: "valid",
      message: owner.name + " is a direct report of " + manager.name + ".",
      owner,
    };
  }
  return {
    status: "advisory",
    message:
      owner.name +
      " is not a direct report of " +
      manager.name +
      " — cross-team hand-off (allowed).",
    owner,
  };
}

/** Move the stage at index by delta (-1 up / +1 down); clamped, pure. */
export function moveProcessStep(
  steps: TeamProcessStep[],
  index: number,
  delta: number,
): TeamProcessStep[] {
  return reorderProcessSteps(steps, index, index + delta);
}

/**
 * Drag reorder: move the stage at position "from" to position "to" (clamped).
 * Pure: returns the input array unchanged on no-ops (same slot, out-of-range
 * "from").
 */
export function reorderProcessSteps(
  steps: TeamProcessStep[],
  from: number,
  to: number,
): TeamProcessStep[] {
  if (from < 0 || from >= steps.length || from === to) return steps;
  const target = Math.max(0, Math.min(steps.length - 1, to));
  if (target === from) return steps;
  const next = [...steps];
  const [moved] = next.splice(from, 1);
  next.splice(target, 0, moved!);
  return next;
}
