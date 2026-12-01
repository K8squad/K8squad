/**
 * Team Builder shared types — ISI-8022 slice A foundation (ISI-8025).
 *
 * Structural on purpose: the console maps whatever the squad BFF returns for a
 * team's Roles into these shapes, so the engine stays decoupled from the wire
 * format. "reportsTo" and "process[].roleRef" carry the backend roleRefs that
 * have been live since ISI-7946 (Role.spec.reportsTo, Role.spec.process[]).
 */

/** One stage of a team process owned by a role. */
export interface TeamProcessStep {
  /** Stage identifier (e.g. "intake"). */
  stage: string;
  /** roleRef of the role that owns this stage. */
  roleRef: string;
}

/**
 * One agent→role assignment (ISI-8082, redlines ISI-8073 Rev 2.2 A). The
 * binding edge lives on Agent.spec.roleRef (Required since ADR-0033); the
 * Agents tab and the Hierarchy projection are two views of this same
 * dataset — the role is the pivot, the agent fills the slot.
 */
export interface AgentAssignment {
  /** Roster agent id (the fleet AgentWire id). */
  id: string;
  /** Agent display name. */
  name: string;
}

/** A role node in the team builder. */
export interface TeamBuilderRole {
  /** Stable unique role id — node identity in the tree. */
  id: string;
  /** Display name shown on the role card. */
  name: string;
  /** Slug rendered in the "role: slug" chip. */
  slug: string;
  /** Canonical roleRef key when it differs from id/slug (e.g. "role:ceo"). */
  ref?: string;
  /** roleRef of the manager role; null/undefined means no manager (CEO root candidate). */
  reportsTo?: string | null;
  /** Process stages owned by this role. */
  process?: TeamProcessStep[];
}

/** The three admission rules enforced before a team can be saved. */
export type InvariantId =
  "single-ceo-root" | "acyclic-resolves-to-ceo" | "process-roles-resolve";

/** State of one admission rule, as rendered by the invariant rail. */
export interface InvariantResult {
  id: InvariantId;
  ok: boolean;
  /** Icon + text + state for the rail (never color alone). */
  message: string;
  /** Role ids currently violating the rule (empty when ok). */
  offenders: string[];
}
