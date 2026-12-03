/**
 * Team Builder — Agents-tab rail ORG hierarchy projection (ISI-8141).
 *
 * The Agents tab's left rail (RosterRail) previously grouped the ORG axis as a
 * flat Teams ▸ Agents disclosure tree. Henrik's ISI-8085 follow-up: that rail
 * must mirror the Hierarchy tab — agents nested under their role, roles nested
 * per `reportsTo`, the CEO at the root — the SAME role-based hierarchy the
 * Hierarchy tab draws.
 *
 * This module is the single pure seam that makes the rail and the Hierarchy
 * tab agree: it reuses the shared engine (deriveTeamBuilderState over the same
 * TeamBuilderRole[] projection the Hierarchy tab consumes) to derive the
 * reportsTo forest, then hangs the roster's full agent rows under their role by
 * role name (Agent.spec.roleRef, surfaced as RosterAgent.role). Because both
 * surfaces read one engine derivation over one projection, they can never
 * drift. Pure — no I/O, no clocks — so the rail order is unit-testable.
 */
import type { RosterAgent } from "@/lib/agents/roster";
import { deriveTeamBuilderState } from "./engine";
import type { TeamNode } from "./engine";
import type { TeamBuilderRole } from "./types";

/** A role in the rail's ORG tree plus the agents that fill it and its reports. */
export interface RosterOrgRoleNode {
  /** Engine role id (roster uid) — stable node identity. */
  roleId: string;
  /** Role display name — the rail label and the role-selection key. */
  roleName: string;
  /** True for the single CEO root (crown marker). */
  isCeo: boolean;
  /** True when the role has no manager (root of its spine). */
  isRoot: boolean;
  /** Agents holding this role, in roster order (the slot occupants). */
  agents: RosterAgent[];
  /** Direct-report roles, nested (the reportsTo children). */
  children: RosterOrgRoleNode[];
}

/**
 * The rail's ORG axis as a role-based hierarchy (ISI-8141): the reportsTo
 * forest with agents nested under their role, plus the two honest escape
 * hatches so no row ever vanishes — unparented roles (mirrors the Hierarchy
 * tab's tray) and agents whose role is unknown/unset.
 */
export interface RosterOrgHierarchy {
  /** Reportsto forest; CEO root(s) first, children nested. */
  roots: RosterOrgRoleNode[];
  /** Roles not reachable from a root (missing manager / cycle), flat. */
  unparented: RosterOrgRoleNode[];
  /** Agents with no role, or a role outside this team (shown in their own group). */
  unassignedAgents: RosterAgent[];
}

/**
 * Build the rail's role-based ORG hierarchy from the Team Builder projection
 * roles + the roster's agents. Reuses the shared engine so the rail orders by
 * exactly the reportsTo tree the Hierarchy tab renders. An agent attaches to a
 * role by NAME (RosterAgent.role === TeamBuilderRole.name); an agent with no
 * role or a name matching no team role lands in `unassignedAgents` rather than
 * being dropped. Pure.
 */
export function buildRosterOrgHierarchy(
  roles: TeamBuilderRole[],
  agents: readonly RosterAgent[],
): RosterOrgHierarchy {
  const state = deriveTeamBuilderState(roles);

  // Agents grouped by their role name; unknown/unset roles collected aside.
  const roleNames = new Set(roles.map((r) => r.name));
  const agentsByRoleName = new Map<string, RosterAgent[]>();
  const unassignedAgents: RosterAgent[] = [];
  for (const agent of agents) {
    if (agent.role != null && roleNames.has(agent.role)) {
      const bucket = agentsByRoleName.get(agent.role);
      if (bucket) bucket.push(agent);
      else agentsByRoleName.set(agent.role, [agent]);
    } else {
      unassignedAgents.push(agent);
    }
  }

  const ceoId = state.ceo?.id ?? null;
  const toNode = (tn: TeamNode): RosterOrgRoleNode => ({
    roleId: tn.role.id,
    roleName: tn.role.name,
    isCeo: tn.role.id === ceoId,
    isRoot: !tn.role.reportsTo,
    agents: agentsByRoleName.get(tn.role.name) ?? [],
    children: tn.children.map(toNode),
  });

  const roots = state.roots.map(toNode);
  const unparented = state.unparented
    .map((id) => roles.find((r) => r.id === id))
    .filter((r): r is TeamBuilderRole => r != null)
    .map((role): RosterOrgRoleNode => ({
      roleId: role.id,
      roleName: role.name,
      isCeo: false,
      isRoot: !role.reportsTo,
      agents: agentsByRoleName.get(role.name) ?? [],
      children: [],
    }));

  return { roots, unparented, unassignedAgents };
}

/**
 * Narrow the ORG hierarchy to the rail's filter query (case-insensitive over a
 * role name or an agent name/role). A role whose own name matches keeps its
 * whole subtree; otherwise it is kept only when it still has a matching agent
 * or a surviving descendant. An empty query returns the hierarchy unchanged
 * (same reference). Pure — mirrors filterRoster's semantics for the flat tree.
 */
export function filterOrgHierarchy(
  hierarchy: RosterOrgHierarchy,
  query: string,
): RosterOrgHierarchy {
  const q = query.trim().toLowerCase();
  if (!q) return hierarchy;
  const hit = (s: string | undefined) => (s ?? "").toLowerCase().includes(q);
  const agentHit = (a: RosterAgent) => hit(a.name) || hit(a.role);

  const filterNode = (node: RosterOrgRoleNode): RosterOrgRoleNode | null => {
    if (hit(node.roleName)) return node; // role name matches → keep subtree
    const children = node.children
      .map(filterNode)
      .filter((c): c is RosterOrgRoleNode => c != null);
    const agents = node.agents.filter(agentHit);
    if (children.length === 0 && agents.length === 0) return null;
    return { ...node, children, agents };
  };

  return {
    roots: hierarchy.roots
      .map(filterNode)
      .filter((n): n is RosterOrgRoleNode => n != null),
    unparented: hierarchy.unparented
      .map(filterNode)
      .filter((n): n is RosterOrgRoleNode => n != null),
    unassignedAgents: hierarchy.unassignedAgents.filter(agentHit),
  };
}
