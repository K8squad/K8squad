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
 *
 * ISI-8082 (redlines ISI-8073 Rev 2.2 A): the projection also carries the
 * agent→role ASSIGNMENT dataset — agentsByRole, the one source the Agents
 * tab and the Hierarchy projection both render (two views of one dataset).
 * The joined agentNamesByRole stays as a derived display string so the
 * secondary chip and the projection can never disagree.
 */

import type { RoleWire } from "@/lib/agents/roster";
import type {
  AgentAssignment,
  TeamBuilderRole,
  TeamProcessStep,
} from "./types";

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
  /**
   * The agent→role assignment dataset (ISI-8082, Rev 2.2 A): engine role id →
   * the agents holding that role. The Hierarchy tab renders each agent in its
   * role's slot; an empty bucket is a ghost slot (the coverage view). The
   * Agents tab renders the same edges from the roster rows themselves.
   */
  agentsByRole: Record<string, AgentAssignment[]>;
  /** Bound agent names by engine role id (joined display string — derived). */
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
 * Agents group by their role NAME (AgentWire.role); an agent with no role or
 * a role outside the mapped roster stays unassigned (amber on the Agents
 * tab) — it never fabricates a tree slot.
 */
export function mapRosterToTeamBuilder(
  roles: TeamBuilderSourceRole[],
  agents: ReadonlyArray<{ id?: string; name: string; role?: string }>,
): TeamBuilderProjection {
  const idByName = new Map<string, string>();
  for (const role of roles) idByName.set(role.name, role.uid);

  const agentsByRole: Record<string, AgentAssignment[]> = {};
  for (const agent of agents) {
    const roleId = agent.role ? idByName.get(agent.role) : undefined;
    if (!roleId) continue;
    const assignment: AgentAssignment = {
      id: agent.id ?? agent.name,
      name: agent.name,
    };
    const bucket = agentsByRole[roleId];
    if (bucket) bucket.push(assignment);
    else agentsByRole[roleId] = [assignment];
  }

  const agentNamesByRole: Record<string, string> = {};
  for (const [roleId, bound] of Object.entries(agentsByRole))
    agentNamesByRole[roleId] = bound.map((a) => a.name).join(", ");

  const skillsByRole: Record<string, string[]> = {};
  for (const role of roles) {
    if (role.defaultSkills.length > 0)
      skillsByRole[role.uid] = [...role.defaultSkills];
  }

  const mapped: TeamBuilderRole[] = roles.map((role) => ({
    id: role.uid,
    name: role.name,
    slug: slugFor(role.name),
    ref: role.name,
    reportsTo: role.spec?.reportsTo,
    process: role.spec?.process?.map((step): TeamProcessStep => ({
      stage: step.stage,
      roleRef: step.roleRef,
    })),
  }));

  return { roles: mapped, agentsByRole, agentNamesByRole, skillsByRole };
}

/**
 * Save seam (ISI-8027 slice C / ISI-8037, retargeted ISI-8083): the
 * projection Roles submit through the COMPOSE write BFF - PUT
 * /api/compose/roles/{name}, proxied with proxyJsonWrite onto the
 * apiserver's field-scoped merge-PUT /api/roles/{name} (ISI-5359) -
 * never the /api/squad/* read namespace (/api/squad/roles/{name} is
 * GET-only there: a PUT 405s, the ISI-8083 save bug). The merge body is
 * FLAT wire fields the Role compose seam maps onto spec; reportsTo null
 * clears the edge (root), process null clears the pipeline, and every
 * unsent field carries through from the live Role. The ISI-7946
 * server-side webhook validates the result; the SaveGate blocks the
 * invalid round-trip client-side; the server enforces regardless.
 */
export interface RoleSpecMerge {
  /** Backend roleRef (role name) the merge targets. */
  ref: string;
  reportsTo: string | null;
  process: Array<{ stage: string; roleRef: string }>;
}

/** Pure inverse of the projection: per-role spec merge payloads. */
export function toRoleSpecMerges(roles: TeamBuilderRole[]): RoleSpecMerge[] {
  return roles.map((role) => ({
    ref: role.ref ?? role.slug,
    reportsTo: role.reportsTo ?? null,
    process: (role.process ?? []).map((step) => ({
      stage: step.stage,
      roleRef: step.roleRef,
    })),
  }));
}

/**
 * Save rejection carrying the server's verbatim response body (ISI-8075,
 * redlines ISI-8073 Rev 2): the status alone is the opaque banner the
 * redlines retire — the shell parses the webhook's field.ErrorList from
 * `detail` (lib/team-builder/saveRejection).
 */
export class TeamBuilderSaveError extends Error {
  /** Backend roleRef (role name) whose merge-PUT was rejected. */
  readonly ref: string;
  /** HTTP status the BFF surfaced. */
  readonly status: number;
  /** The server's response body, verbatim (may be a Kubernetes Status JSON). */
  readonly detail: string;

  constructor(ref: string, status: number, detail: string) {
    super("Role merge-PUT failed for " + ref + ": HTTP " + String(status));
    this.name = "TeamBuilderSaveError";
    this.ref = ref;
    this.status = status;
    this.detail = detail;
  }
}

/** Submit every role spec merge through the console BFF (merge-PUT). */
export async function saveTeamBuilderRoles(
  roles: TeamBuilderRole[],
  team?: string,
): Promise<void> {
  for (const merge of toRoleSpecMerges(roles)) {
    const qs = team ? "?team=" + encodeURIComponent(team) : "";
    const res = await fetch(
      "/api/compose/roles/" + encodeURIComponent(merge.ref) + qs,
      {
        method: "PUT",
        headers: { "content-type": "application/json" },
        body: JSON.stringify({
          // Flat field-scoped merge body (ISI-5359) - the compose Role
          // seam maps these onto Role.spec. Never a {spec:{...}} wrapper:
          // the apiserver's strict decode rejects unknown fields (ISI-5358).
          // reportsTo/process null clears the field; unsent fields carry
          // through from the live Role.
          reportsTo: merge.reportsTo ? { name: merge.reportsTo } : null,
          process: merge.process.length
            ? merge.process.map((step) => ({
                stage: step.stage,
                roleRef: { name: step.roleRef },
              }))
            : null,
        }),
      },
    );
    if (!res.ok) {
      // Surface the rejection body verbatim so the shell banner can parse
      // the webhook's field.ErrorList (ISI-8075) — never just the status.
      let detail = "";
      try {
        detail = await res.text();
      } catch {
        detail = ""; // body already consumed or unreadable — status still fires
      }
      throw new TeamBuilderSaveError(merge.ref, res.status, detail);
    }
  }
}
