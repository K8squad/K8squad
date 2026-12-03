"use client";

// lib/agents/addAgent.ts — the pure "+ Add agent" model for the Agents tab
// (ISI-8147, Phase 4 of the ISI-8085 Agents-tab plan; mocks ISI-8142 frame 06).
//
// Decision A4 (confirmed in-build): the ＋ offers BOTH — pick an existing
// role-less fleet agent OR create a new one — and either lands in the existing
// Unassigned agents tray (shipped in PR #1122, lib/team-builder/orgRail.ts).
// The agent stays detached from the hierarchy until the user assigns it a role
// through the Phase-2 role picker, at which point onSetAgentRole attaches it.
//
// This module is the single PURE seam the control pivots on — no I/O, no clocks
// — so the add → unassigned → attach-on-role flow is unit-testable:
//   • roleLessAgents  — the "pick existing" candidate list (the current tray
//                       occupants: an agent with no role, or a role outside this
//                       team), derived from the SAME RosterOrgHierarchy the rail
//                       renders so the picker can never disagree with the tray.
//   • buildCreateAgentBody — the minimal POST body for "create new": an agent
//                       carries a REQUIRED roleRef (Agent CRD
//                       +kubebuilder:validation:Required), so a brand-new,
//                       not-yet-placed agent is created against the UNASSIGNED
//                       sentinel roleRef. That ref names no team role, so the
//                       fleet-list projection (fleetlist.go:600) surfaces it
//                       as role-less and orgRail drops it into the tray, while
//                       the admission webhook ADMITS the dangling ref with a
//                       warning (ADR-0033 D3 / ISI-7403) rather than rejecting.
//   • validateNewAgentName — the client-side mirror of the apiserver's
//                       validateName (DNS-1123 label) + the already-taken guard,
//                       so the form fails fast before the round-trip.

import type { Roster, RosterAgent } from "./roster";
import type { RosterOrgHierarchy } from "@/lib/team-builder";

/**
 * The sentinel roleRef a freshly-created, not-yet-placed agent is created
 * against. The Agent CRD requires a non-empty roleRef, so "no role" cannot be
 * expressed as an empty ref — this well-known name stands in for "unassigned".
 * It deliberately names no real Role: the admission webhook admits the dangling
 * ref with a warning (ADR-0033 D3), the fleet list projects it verbatim, and
 * because it is not among the team's role names orgRail groups the agent in the
 * Unassigned tray. Assigning a real role through the picker overwrites it.
 */
export const UNASSIGNED_ROLE_REF = "unassigned";

/** DNS-1123 label (mirror of the apiserver's dns1123Label, composecrd.go:188). */
const DNS_1123_LABEL = /^[a-z0-9]([-a-z0-9]*[a-z0-9])?$/;

/**
 * The agents eligible for the "pick existing role-less agent" affordance (A4):
 * exactly the Unassigned tray occupants — agents with no role or a role outside
 * this team. Reuses the shell's RosterOrgHierarchy when supplied (the same
 * projection the rail renders, so the picker and the tray never drift); falls
 * back to deriving the set from the roster + its role names when the hierarchy
 * is absent (the standalone surface). Pure.
 */
export function roleLessAgents(
  roster: Roster,
  orgHierarchy?: RosterOrgHierarchy,
): RosterAgent[] {
  if (orgHierarchy) return orgHierarchy.unassignedAgents;
  const roleNames = new Set(roster.roles.map((r) => r.name));
  return roster.teams
    .flatMap((t) => t.agents)
    .filter((a) => a.role == null || !roleNames.has(a.role));
}

/** All agent names currently in the roster — the "already taken" guard set. */
export function rosterAgentNames(roster: Roster): Set<string> {
  return new Set(roster.teams.flatMap((t) => t.agents).map((a) => a.name));
}

/**
 * Validate a proposed new-agent name against the apiserver's own rules (so the
 * form fails before the POST) plus the roster's existing names (so a create
 * cannot silently collide — the apiserver would 409, but the inline message is
 * friendlier). Returns a human-readable error, or null when the name is valid.
 * Pure.
 */
export function validateNewAgentName(
  roster: Roster,
  rawName: string,
): string | null {
  const name = rawName.trim();
  if (!name) return "Name is required.";
  if (name.length > 253) return "Name must be at most 253 characters.";
  if (!DNS_1123_LABEL.test(name))
    return "Use a DNS-1123 label: lowercase letters, digits or '-', starting and ending alphanumeric.";
  if (rosterAgentNames(roster).has(name))
    return "An agent with that name already exists.";
  return null;
}

/**
 * The draft a "create new agent" form collects. Runtime + credential default to
 * the same squad-materialize defaults the server uses (composecrd.go
 * defaultSquadRuntime / defaultSquadCredentialSecret) so the common case is a
 * one-field create (just a name), matching the mock's one-click affordance.
 */
export interface NewAgentDraft {
  name: string;
  /** Runtime CR name; "" ⇒ the claude-code default. */
  runtime?: string;
  /** Credential Secret name; "" ⇒ the model-credentials default. */
  credentialSecret?: string;
}

/** Defaults mirrored from composecrd.go (defaultSquad* constants). */
export const DEFAULT_AGENT_RUNTIME = "claude-code";
export const DEFAULT_AGENT_CREDENTIAL_SECRET = "model-credentials";

/**
 * The minimal POST body for creating a not-yet-placed agent. Sends only the
 * admission-required identity (name + runtimeRef + roleRef + credentialSecretRef
 * — planAgent, composecrd.go:1098-1101) with roleRef pinned to the UNASSIGNED
 * sentinel so the new agent lands in the Unassigned tray. Pure — the caller
 * POSTs it through createAgent (lib/agents/rosterEdit).
 */
export function buildCreateAgentBody(
  draft: NewAgentDraft,
): Record<string, unknown> {
  const runtime = draft.runtime?.trim() || DEFAULT_AGENT_RUNTIME;
  const credentialSecret =
    draft.credentialSecret?.trim() || DEFAULT_AGENT_CREDENTIAL_SECRET;
  return {
    name: draft.name.trim(),
    runtimeRef: { name: runtime },
    roleRef: { name: UNASSIGNED_ROLE_REF },
    credentialSecretRef: { name: credentialSecret },
  };
}
