/**
 * Team Builder state + validation engine — ISI-8022 slice A foundation (ISI-8025).
 *
 * Pure functions over the team's roles: derives the reportsTo forest, the CEO
 * root, the unparented set, and evaluates the 3 admission rules. Slices B
 * (Processes editor) and C (Templates + Save gate) reuse this engine.
 */
import type { InvariantResult, TeamBuilderRole } from "./types";

/** A role plus its direct reports (renders as the indented spine). */
export interface TeamNode {
  role: TeamBuilderRole;
  children: TeamNode[];
}

/** Derived, validated team state. */
export interface TeamBuilderState {
  /** Roles in input order. */
  roles: TeamBuilderRole[];
  /** Forest of no-manager roles; length 1 is a valid single CEO. */
  roots: TeamNode[];
  /** The single CEO root when exactly one exists, else null. */
  ceo: TeamBuilderRole | null;
  /** Ids of roles not reachable from any root (missing manager ref or cycle). */
  unparented: string[];
  /** Admission-rule results, rail order. */
  invariants: InvariantResult[];
  /** True when every invariant passes — gates Save. */
  valid: boolean;
  /** Resolve a roleRef to a role (id, slug, ref, name, "role:" prefix). */
  resolveRef: (ref: string) => TeamBuilderRole | undefined;
  /** Resolved manager of a role, or undefined. */
  managerOf: (role: TeamBuilderRole) => TeamBuilderRole | undefined;
}

const REF_PREFIX = "role:";

function indexKeys(role: TeamBuilderRole): string[] {
  const keys: Array<string | undefined> = [
    role.id,
    role.slug,
    role.ref,
    role.name,
    role.slug ? REF_PREFIX + role.slug : undefined,
  ];
  return keys.filter(
    (key): key is string => typeof key === "string" && key.length > 0,
  );
}

/**
 * Derive the full team-builder state: tree, unparented set and the 3
 * admission invariants. Pure — same input, same output; safe in render.
 */
export function deriveTeamBuilderState(
  roles: TeamBuilderRole[],
): TeamBuilderState {
  // Multi-key roleRef index so whatever ref format the backend uses resolves.
  const byRef = new Map<string, TeamBuilderRole>();
  for (const role of roles) {
    for (const key of indexKeys(role)) {
      if (!byRef.has(key)) byRef.set(key, role);
    }
  }
  const resolveRef = (ref: string): TeamBuilderRole | undefined => {
    if (!ref) return undefined;
    const direct = byRef.get(ref);
    if (direct) return direct;
    const stripped = ref.startsWith(REF_PREFIX)
      ? ref.slice(REF_PREFIX.length)
      : ref;
    return stripped === ref ? undefined : byRef.get(stripped);
  };
  const managerOf = (role: TeamBuilderRole): TeamBuilderRole | undefined =>
    role.reportsTo ? resolveRef(role.reportsTo) : undefined;

  const roots = roles.filter((role) => !role.reportsTo);

  // Direct-report buckets keyed by the resolved manager's id, input order.
  const childrenOf = new Map<string, TeamBuilderRole[]>();
  for (const role of roles) {
    const manager = managerOf(role);
    if (manager) {
      const list = childrenOf.get(manager.id);
      if (list) list.push(role);
      else childrenOf.set(manager.id, [role]);
    }
  }
  const toNode = (role: TeamBuilderRole): TeamNode => ({
    role,
    children: (childrenOf.get(role.id) ?? []).map(toNode),
  });
  const rootNodes = roots.map(toNode);

  // Roles not reachable from any root are "unparented" (tray). Cycles and
  // dangling manager refs land here; they also fail invariant 2 below.
  const reachable = new Set<string>();
  const mark = (node: TeamNode): void => {
    reachable.add(node.role.id);
    node.children.forEach(mark);
  };
  rootNodes.forEach(mark);
  const unparented = roles
    .filter((role) => !reachable.has(role.id))
    .map((role) => role.id);

  // Invariant 1 — exactly one CEO root.
  const rootIds = roots.map((role) => role.id);
  const singleCeoRoot: InvariantResult = {
    id: "single-ceo-root",
    ok: rootIds.length === 1,
    message:
      rootIds.length === 1
        ? "One CEO root: exactly one role has no manager."
        : rootIds.length === 0
          ? "No CEO root: no role is without a manager."
          : rootIds.length +
            " roles have no manager; exactly one CEO root is allowed.",
    offenders: rootIds.length === 1 ? [] : rootIds,
  };

  // Invariant 2 — acyclic, every role resolves up to the CEO.
  const resolveUp = (start: TeamBuilderRole): string[] | null => {
    const seen = new Set<string>([start.id]);
    let current: TeamBuilderRole | undefined = start;
    while (current) {
      if (!current.reportsTo) return null; // reached a root
      current = resolveRef(current.reportsTo);
      if (!current || seen.has(current.id)) return [...seen];
      seen.add(current.id);
    }
    return [...seen];
  };
  const chainOffenders = new Set<string>();
  for (const role of roles) {
    const offenders = resolveUp(role);
    if (offenders) offenders.forEach((id) => chainOffenders.add(id));
  }
  const acyclicResolvesToCeo: InvariantResult = {
    id: "acyclic-resolves-to-ceo",
    ok: chainOffenders.size === 0,
    message:
      chainOffenders.size === 0
        ? "Every role resolves up to the CEO with no cycles."
        : chainOffenders.size +
          " role(s) cannot reach the CEO (cycle or missing manager).",
    offenders: [...chainOffenders],
  };

  // Invariant 3 — every process stage's roleRef names an existing team role.
  const badProcessOwners = new Set<string>();
  let processSteps = 0;
  for (const role of roles) {
    for (const step of role.process ?? []) {
      processSteps += 1;
      if (!resolveRef(step.roleRef)) badProcessOwners.add(role.id);
    }
  }
  const processRolesResolve: InvariantResult = {
    id: "process-roles-resolve",
    ok: badProcessOwners.size === 0,
    message:
      badProcessOwners.size === 0
        ? processSteps === 0
          ? "No process stages yet; none reference missing roles."
          : "All " +
            processSteps +
            " process stage(s) reference existing team roles."
        : badProcessOwners.size +
          " role(s) own process stages referencing unknown roles.",
    offenders: [...badProcessOwners],
  };

  const invariants: InvariantResult[] = [
    singleCeoRoot,
    acyclicResolvesToCeo,
    processRolesResolve,
  ];

  return {
    roles,
    roots: rootNodes,
    ceo: rootIds.length === 1 ? roots[0]! : null,
    unparented,
    invariants,
    valid: invariants.every((invariant) => invariant.ok),
    resolveRef,
    managerOf,
  };
}
