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

import { useMemo, useState } from "react";
import { deriveTeamBuilderState } from "@/lib/team-builder";
import type { TeamBuilderRole, TeamNode } from "@/lib/team-builder";

export interface HierarchyViewProps {
  /** Roles to render (engine shape — mapped from the squad BFF at the page). */
  roles: TeamBuilderRole[];
  /** Reparent request: set a role's manager (null = no manager / CEO root). */
  onSetManager?: (roleId: string, managerId: string | null) => void;
  /** Add a role from the unparented tray (+ Add role). */
  onAddRole?: () => void;
  /** Bound agent names by role id. */
  agentNamesByRole?: Record<string, string>;
  /** Skill chips by role id. */
  skillsByRole?: Record<string, string[]>;
}

interface NodeProps {
  node: TeamNode;
  state: ReturnType<typeof deriveTeamBuilderState>;
  openMenuFor: string | null;
  setOpenMenuFor: (id: string | null) => void;
  props: HierarchyViewProps;
}

/** Avatar initial for the first bound agent name (chip face). */
function agentAvatar(agentNames: string): string {
  const first = agentNames.split(",")[0]?.trim();
  return first ? first.slice(0, 1).toUpperCase() : "?";
}

function RoleCard(p: NodeProps) {
  const role = p.node.role;
  const isCeo = p.state.ceo != null && p.state.ceo.id === role.id;
  const isRoot = !role.reportsTo;
  const agent = p.props.agentNamesByRole?.[role.id];
  const skills = p.props.skillsByRole?.[role.id] ?? [];
  const procCount = role.process?.length ?? 0;
  const menuOpen = p.openMenuFor === role.id;
  const candidates = p.state.roles.filter((r) => r.id !== role.id);
  return (
    <div
      className="role-card"
      data-testid={"role-card-" + role.id}
      id={"team-builder-role-" + role.id}
      data-role-id={role.id}
      tabIndex={-1}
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
          onClick={() => p.setOpenMenuFor(menuOpen ? null : role.id)}
        >
          Change manager…
        </button>
      </div>
      {/*
        ISI-8075 (redlines Rev 2): the agent binding is an avatar+name chip;
        an unbound role shows the amber "No agent assigned" chip —
        informational only, never a submit blocker.
      */}
      {agent ? (
        <div className="role-card__agent role-card__agent--filled">
          <span className="role-card__agent-avatar" aria-hidden="true">
            {agentAvatar(agent)}
          </span>
          <span className="role-card__agent-name">{agent}</span>
        </div>
      ) : (
        <div
          className="role-card__agent role-card__agent--empty"
          role="note"
          title="Informational only — this does not block Save"
        >
          <span className="role-card__agent-avatar" aria-hidden="true">
            ∅
          </span>
          <span className="role-card__agent-name">No agent assigned</span>
        </div>
      )}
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
