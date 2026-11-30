/**
 * Team Builder BFF mapping (ISI-8034, slice A UI).
 *
 * Pure projection of the console roster read model (@/lib/agents/roster — the
 * fleet LIST client the Agents & Team surface already uses) into the engine
 * types in ./types. No I/O: the shell composes loadRoster, exactly the
 * composition AgentsTeamWorkspace performs, then maps here.
 *
 * Wire reality (fleetlist.go FleetRoleList): a roster Role carries
 * name/uid/namespace/defaultSkills. The backend Role spec's reportsTo +
 * process[] (live since ISI-7946) are NOT part of that list DTO yet, so the
 * engine input takes them through the optional `spec` seam below — the moment
 * a BFF read exposes them, this mapping is already correct and the tree,
 * tray and invariant rail light up without further changes. Until then roles
 * map with no manager and land in the unparented tray, which the rail
 * reports honestly (that is the designed slice A UX for un-wired data: tray
 * roles block Save).
 */

import type { RoleWire } from "@/lib/agents/roster";
import type { TeamBuilderRole, TeamProcessStep } from "./types";

/** Optional projection of the backend Role spec (ISI-7946 fields). */
export interface BffRoleSpec {
  /** roleRef of the manager role; null = no manager (CEO root candidate). */
  reportsTo?: string | null;
  /** Process stages owned by this role. */
  process?: Array<{ stage: string; roleRef: string }>;
}

/** A roster Role plus the optional spec projection the team builder consumes. */
export type TeamBuilderSourceRole = RoleWire & { spec?: BffRoleSpec };

/** The engine input plus the card enrichment indexes HierarchyView renders. */
export interface TeamBuilderProjection {
  roles: TeamBuilderRole[];
  /** Bound agent names by engine role id (agents group by their role name). */
  agentNamesByRole: Record<string, string>;
  /** Inherited skill chips by engine role id (the roster defaultSkills). */
  skillsByRole: Record<string, string[]>;
}

function slugFor(name: string): string {
  return name
    .trim()
    .toLowerCase()
    .replace(/[^a-z0-9]+/g, "-")
    .replace(/^-+|-+$/g, "");
}

/**
 * Map roster roles (+ the agents that reference them) into the engine input.
 * Pure: same input in, same output out — no network, no clocks. Engine role
 * identity is the roster uid; `ref` carries the role NAME so backend
 * roleRefs that key by name resolve through the engine's multi-key index.
 */
export function mapRosterToTeamBuilder(
  roles: TeamBuilderSourceRole[],
  agents: ReadonlyArray<{ name: string; role?: string }>,
): TeamBuilderProjection {
  const idByName = new Map<string, string>();
  for (const role of roles) idByName.set(role.name, role.uid);

  const namesByRole = new Map<string, string[]>();
  for (const agent of agents) {
    const roleId = agent.role ? idByName.get(agent.role) : undefined;
    if (!roleId) continue;
    const bucket = namesByRole.get(roleId);
    if (bucket) bucket.push(agent.name);
    else namesByRole.set(roleId, [agent.name]);
  }

  const agentNamesByRole: Record<string, string> = {};
  for (const [roleId, names] of namesByRole) agentNamesByRole[roleId] = names.join(", ");

  const skillsByRole: Record<string, string[]> = {};
  for (const role of roles) {
    if (role.defaultSkills.length > 0) skillsByRole[role.uid] = [...role.defaultSkills];
  }

  const mapped: TeamBuilderRole[] = roles.map((role) => ({
    id: role.uid,
    name: role.name,
    slug: slugFor(role.name),
    ref: role.name,
    reportsTo: role.spec?.reportsTo,
    process: role.spec?.process?.map(
      (step): TeamProcessStep => ({ stage: step.stage, roleRef: step.roleRef }),
    ),
  }));

  return { roles: mapped, agentNamesByRole, skillsByRole };
}
