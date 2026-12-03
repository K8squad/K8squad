"use client";

// components/team-builder/HierarchyView.tsx — Hierarchy tab of the Team Builder
// (ISI-8025 slice A; wireframes isi-8019-hierarchy-{dark,light}).
//
// Presentational by design: it consumes the shared engine's TeamBuilderRole[]
// (lib/team-builder) and reports edits through callbacks — the page/BFF wiring
// (fetch + persist through the squad BFF merge-PUT pattern) lands with the
// follow-up slice (ISI-8034). deriveTeamBuilderState drives the tree, the
// unparented tray and the invariant rail, so the rail is live feedback by
// construction. The indented spine is the narrow-width collapsed form of the
// org chart; the top-down chart, drag-reparent and connectors are the next
// increment.
//
// ISI-8082 (redlines ISI-8073 Rev 2.2 A): the chart is now a live PROJECTION
// of the agent→role assignment dataset (agentsByRole). Each agent renders in
// its role's slot — the org chart literally is "which of my agents holds
// which role." A role with no bound agent renders as a GHOST SLOT (dashed,
// amber "⬚ no agent — ghost slot") so the tree doubles as a coverage view.
// The agent line is informational only — never a submit blocker.

import { useMemo, useState, type KeyboardEvent } from "react";
import { deriveTeamBuilderState } from "@/lib/team-builder";
import type {
  AgentAssignment,
  TeamBuilderRole,
  TeamNode,
} from "@/lib/team-builder";
import type { RosterSelection } from "@/lib/agents/roster";

export interface HierarchyViewProps {
  /** Roles to render (engine shape — mapped from the squad BFF at the page). */
  roles: TeamBuilderRole[];
  /** Reparent request: set a role's manager (null = no manager / CEO root). */
  onSetManager?: (roleId: string, managerId: string | null) => void;
  /** Add a role from the unparented tray (+ Add role). */
  onAddRole?: () => void;
  /**
   * The agent→role assignment dataset (ISI-8082, Rev 2.2 A): engine role id →
   * agents holding that role. Each agent renders in its role's slot; a role
   * with no entry renders as a ghost slot.
   */
  agentsByRole?: Record<string, AgentAssignment[]>;
  /** Skill chips by role id. */
  skillsByRole?: Record<string, string[]>;
  /**
   * Open the shell-level detail drawer (ISI-8139; approved design ISI-8126 Rev
   * 2.3). A role card selects its role ({kind:"role", name}); a bound-agent
   * chip selects that agent ({kind:"agent", id}) — the "click an agent to
   * customize its LLM" entry point, now in the tree. Absent on standalone
   * previews where no drawer is mounted (the cards stay non-interactive).
   */
  onSelect?: (selection: RosterSelection) => void;
}

interface NodeProps {
  node: TeamNode;
  state: ReturnType<typeof deriveTeamBuilderState>;
  openMenuFor: string | null;
  setOpenMenuFor: (id: string | null) => void;
  props: HierarchyViewProps;
}

/** Avatar initial for a bound agent (slot face). */
function agentAvatar(agentName: string): string {
  const first = agentName.trim();
  return first ? first.slice(0, 1).toUpperCase() : "?";
}

function RoleCard(p: NodeProps) {
  const role = p.node.role;
  const isCeo = p.state.ceo != null && p.state.ceo.id === role.id;
  const isRoot = !role.reportsTo;
  const agents = p.props.agentsByRole?.[role.id] ?? [];
  const skills = p.props.skillsByRole?.[role.id] ?? [];
  const procCount = role.process?.length ?? 0;
  const menuOpen = p.openMenuFor === role.id;
  const candidates = p.state.roles.filter((r) => r.id !== role.id);
  const ghost = agents.length === 0;
  const onSelect = p.props.onSelect;
  // ISI-8139: the whole card opens the role drawer when a drawer is mounted.
  // Interactive children (Change-manager menu, bound-agent chips) stop
  // propagation so they select their own thing, not the role.
  const selectRole = onSelect
    ? () => onSelect({ kind: "role", name: role.name })
    : undefined;
  const onCardKeyDown = selectRole
    ? (e: KeyboardEvent<HTMLDivElement>) => {
        if (e.key === "Enter" || e.key === " ") {
          e.preventDefault();
          selectRole();
        }
      }
    : undefined;
  return (
    <div
      className={
        "role-card" +
        (ghost ? " role-card--ghost" : "") +
        (selectRole ? " role-card--selectable" : "")
      }
      data-testid={"role-card-" + role.id}
      id={"team-builder-role-" + role.id}
      data-role-id={role.id}
      tabIndex={selectRole ? 0 : -1}
      role={selectRole ? "button" : undefined}
      aria-label={selectRole ? "Open details for " + role.name : undefined}
      onClick={selectRole}
      onKeyDown={onCardKeyDown}
    >
      <div className="role-card__head">
        {isCeo && (
          <span className="role-card__crown" aria-hidden="true">
            ♛
          </span>
        )}
        {isCeo && <span className="role-card__rootbadge">CEO root</span>}
        {!isCeo && isRoot && (
          <span className="role-card__rootbadge role-card__rootbadge--orphan">
            no manager
          </span>
        )}
        <span className="role-card__name">{role.name}</span>
        <span className="role-card__slug">role: {role.slug}</span>
        {procCount > 0 && (
          <span className="role-card__proc">{procCount} proc</span>
        )}
        <button
          type="button"
          className="role-card__menu-trigger"
          aria-label={"Change manager for " + role.name}
          aria-expanded={menuOpen}
          onClick={(e) => {
            e.stopPropagation();
            p.setOpenMenuFor(menuOpen ? null : role.id);
          }}
        >
          Change manager…
        </button>
      </div>
      {/*
        ISI-8082 (redlines Rev 2.2 A): the live assignment projection. Each
        bound agent sits IN its role's slot; an unfilled role is a ghost slot
        (dashed, amber) — the coverage view. Informational only, never a
        submit blocker.
      */}
      <div
        className={"role-card__slot" + (ghost ? " role-card__slot--ghost" : "")}
        role="note"
        title={
          ghost
            ? "Informational only — this does not block Save"
            : "Live projection of the agent→role assignment"
        }
      >
        {ghost ? (
          <span className="role-card__slot-empty">⬚ no agent — ghost slot</span>
        ) : (
          <ul className="role-card__slot-agents">
            {agents.map((agent) =>
              onSelect ? (
                // ISI-8139: a bound-agent chip opens the SAME drawer in the
                // agent case (per-agent LLM/model override) — stop-propagation
                // so it selects the agent, not the role card beneath it.
                <li key={agent.id} className="role-card__slot-agent">
                  <button
                    type="button"
                    className="role-card__slot-agent-btn"
                    aria-label={"Open details for " + agent.name}
                    onClick={(e) => {
                      e.stopPropagation();
                      onSelect({ kind: "agent", id: agent.id });
                    }}
                  >
                    <span
                      className="role-card__agent-avatar"
                      aria-hidden="true"
                    >
                      {agentAvatar(agent.name)}
                    </span>
                    <span className="role-card__agent-name">{agent.name}</span>
                  </button>
                </li>
              ) : (
                <li key={agent.id} className="role-card__slot-agent">
                  <span className="role-card__agent-avatar" aria-hidden="true">
                    {agentAvatar(agent.name)}
                  </span>
                  <span className="role-card__agent-name">{agent.name}</span>
                </li>
              ),
            )}
          </ul>
        )}
      </div>
      {isCeo && (
        <div className="role-card__reports-note">reports to: Human / Board</div>
      )}
      {skills.length > 0 && (
        <div className="role-card__chips">
          {skills.map((s) => (
            <span key={s} className="chip">
              {s}
            </span>
          ))}
        </div>
      )}
      {menuOpen && (
        <div
          className="role-card__menu"
          role="menu"
          aria-label={"Manager options for " + role.name}
          onClick={(e) => e.stopPropagation()}
        >
          <button
            type="button"
            role="menuitem"
            onClick={() => {
              p.setOpenMenuFor(null);
              p.props.onSetManager?.(role.id, null);
            }}
          >
            No manager (CEO root)
          </button>
          {candidates.map((c) => (
            <button
              key={c.id}
              type="button"
              role="menuitem"
              onClick={() => {
                p.setOpenMenuFor(null);
                p.props.onSetManager?.(role.id, c.id);
              }}
            >
              {c.name}
            </button>
          ))}
        </div>
      )}
    </div>
  );
}

function RoleNode(p: NodeProps) {
  return (
    <li className="role-node">
      <RoleCard {...p} />
      {p.node.children.length > 0 && (
        <ul className="role-node__children">
          {p.node.children.map((child) => (
            <RoleNode
              key={child.role.id}
              node={child}
              state={p.state}
              openMenuFor={p.openMenuFor}
              setOpenMenuFor={p.setOpenMenuFor}
              props={p.props}
            />
          ))}
        </ul>
      )}
    </li>
  );
}

/** Engine-driven org chart: spine tree, invariant rail, unparented tray. */
export function HierarchyView(props: HierarchyViewProps) {
  const state = useMemo(
    () => deriveTeamBuilderState(props.roles),
    [props.roles],
  );
  const [openMenuFor, setOpenMenuFor] = useState<string | null>(null);
  const unparentedRoles = state.unparented
    .map((id) => state.roles.find((r) => r.id === id))
    .filter((r): r is TeamBuilderRole => r != null);
  const failing = state.invariants.filter((i) => !i.ok).length;
  return (
    <div className="team-hierarchy">
      <div className="team-hierarchy__chart">
        <p className="team-hierarchy__projection-note">
          Live projection — each agent sits in its role&apos;s slot; dashed
          slots are unfilled roles.
        </p>
        <ul className="team-hierarchy__tree">
          {state.roots.map((root) => (
            <RoleNode
              key={root.role.id}
              node={root}
              state={state}
              openMenuFor={openMenuFor}
              setOpenMenuFor={setOpenMenuFor}
              props={props}
            />
          ))}
        </ul>
        <section className="team-hierarchy__tray" aria-label="Unparented roles">
          <h2>Unparented</h2>
          <p className="team-hierarchy__tray-hint">
            Roles without a place in the tree block Save — assign a manager to
            move them in.
          </p>
          {unparentedRoles.length === 0 && (
            <p className="team-hierarchy__tray-hint">
              None — every role is in the tree.
            </p>
          )}
          {unparentedRoles.map((role) => (
            <RoleCard
              key={role.id}
              node={{ role, children: [] }}
              state={state}
              openMenuFor={openMenuFor}
              setOpenMenuFor={setOpenMenuFor}
              props={props}
            />
          ))}
          {props.onAddRole && (
            <button
              type="button"
              className="team-hierarchy__add"
              onClick={props.onAddRole}
            >
              + Add role
            </button>
          )}
        </section>
      </div>
      <aside className="team-hierarchy__rail" aria-label="Team invariants">
        <h2>Invariants</h2>
        {state.invariants.map((inv) => (
          <div
            key={inv.id}
            className={
              "invariant " + (inv.ok ? "invariant--ok" : "invariant--bad")
            }
          >
            <span className="invariant__icon" aria-hidden="true">
              {inv.ok ? "✓" : "!"}
            </span>
            <div>
              <div className="invariant__text">{inv.message}</div>
              <div className="invariant__state">
                {inv.ok ? "ok" : "failing"}
              </div>
            </div>
          </div>
        ))}
        <span
          className={
            "team-hierarchy__pill " +
            (state.valid
              ? "team-hierarchy__pill--ok"
              : "team-hierarchy__pill--bad")
          }
        >
          {state.valid
            ? "Team valid"
            : failing + " rule" + (failing === 1 ? "" : "s") + " failing"}
        </span>
      </aside>
    </div>
  );
}
