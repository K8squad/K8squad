"use client";

// components/agents/roster/RosterRail.tsx — the two-axis left rail of the Agents & Team redesign
// (ISI-5362 / S5; mockups ISI-5306 Frame 01).
//
// Three groups, honest to the backend (DESIGN-SPEC §2):
//   • ORG          — Teams ▸ Agents (disclosure tree; an agent row carries its ·Role chip so the
//                    "group by role" facet is legible without leaving the tree — the novel element)
//   • LIBRARY      — Roles, Skills (SHARED library objects, flat lists with count badges)
//   • ORG DEFAULTS — the "Default model" singleton (links the ModelConfig)
//
// Pure presentational + selection: it owns the open/closed disclosure state and emits selection
// up; it reads nothing and writes nothing. A filter box narrows the tree via the pure filterRoster
// (lib/agents/roster). Node-type icons + count badges make the hierarchy legible at a glance.

import { useMemo, useState } from "react";

import {
  filterRoster,
  isSelected,
  type Roster,
  type RosterAgent,
  type RosterSelection,
  type RosterTeam,
} from "@/lib/agents/roster";

// Node-type glyphs — plain unicode so the rail needs no icon dependency and stays theme-invariant.
// Decorative (aria-hidden): the row's text label is the accessible name.
const ICON = {
  team: "▣",
  agent: "◐",
  role: "▤",
  skill: "✦",
  orgDefault: "✱",
} as const;

function CountBadge({ n }: { n: number }) {
  return <span className="roster-rail__count">({n})</span>;
}

/**
 * Role-bridge context for one role (ISI-8075, redlines ISI-8073 Rev 2):
 * what the Agents tab needs to say "{Role} · reports to {Manager}" and offer
 * the View-in-tree jump. Derived by the Team Builder shell from the shared
 * engine — the rail stays presentational.
 */
export interface AgentRoleContextEntry {
  /** Role name as agents reference it (agent.role). */
  roleName: string;
  /** Manager display name; null when the role is the CEO root. */
  managerName: string | null;
  /** False when the role is not part of the reporting tree. */
  inTree: boolean;
}

interface AgentRowProps {
  agent: RosterAgent;
  selected: boolean;
  onSelect: () => void;
  /** Bridge context for this agent's role, when the shell supplied it. */
  roleContext?: AgentRoleContextEntry;
  /** Jump to this role's card in the Hierarchy tree. */
  onViewInTree?: (roleName: string) => void;
}

/**
 * An agent row: node icon, name, the ·Role chip, and (ISI-8075) the
 * `{Role} · reports to {Manager}` context line + View-in-tree jump. Amber
 * states: no role, or a role not in the reporting tree.
 */
function AgentRow({
  agent,
  selected,
  onSelect,
  roleContext,
  onViewInTree,
}: AgentRowProps) {
  const chipAmber =
    agent.role == null || roleContext == null || !roleContext.inTree;
  const contextText =
    agent.role == null
      ? "No role assigned"
      : roleContext == null
        ? `${agent.role} · role not in this team`
        : roleContext.inTree
          ? roleContext.managerName != null
            ? `${agent.role} · reports to ${roleContext.managerName}`
            : `${agent.role} · CEO root`
          : `${agent.role} · not in the reporting tree`;
  const contextAmber =
    agent.role == null || roleContext == null || !roleContext.inTree;
  return (
    <div className="roster-rail__agent-row">
      <button
        type="button"
        className={`roster-rail__row roster-rail__row--agent${selected ? " is-selected" : ""}`}
        aria-current={selected ? "true" : undefined}
        onClick={onSelect}
      >
        <span className="roster-rail__icon" aria-hidden="true">
          {ICON.agent}
        </span>
        <span className="roster-rail__label">{agent.name}</span>
        {agent.role ? (
          <span
            className={`roster-rail__role-chip${chipAmber ? " roster-rail__role-chip--amber" : ""}`}
            title={`Role: ${agent.role}`}
          >
            ·{agent.role}
          </span>
        ) : (
          <span
            className="roster-rail__role-chip roster-rail__role-chip--amber"
            title="No role assigned"
          >
            ·No role
          </span>
        )}
      </button>
      <div
        className={`roster-rail__agent-context${contextAmber ? " roster-rail__agent-context--amber" : ""}`}
      >
        <span>{contextText}</span>
        {roleContext != null && onViewInTree != null && (
          <button
            type="button"
            className="roster-rail__view-in-tree"
            onClick={() => onViewInTree(roleContext.roleName)}
          >
            View in tree →
          </button>
        )}
      </div>
    </div>
  );
}

function TeamGroup({
  team,
  sel,
  onSelect,
  roleContextByRole,
  onViewInTree,
}: {
  team: RosterTeam;
  sel: RosterSelection;
  onSelect: (s: RosterSelection) => void;
  /** Role name -> bridge context (ISI-8075), when the shell supplied it. */
  roleContextByRole?: Map<string, AgentRoleContextEntry>;
  onViewInTree?: (roleName: string) => void;
}) {
  const [open, setOpen] = useState(true);
  const teamSelected = isSelected(sel, team);
  return (
    <li className="roster-rail__node">
      <div className="roster-rail__twisty-row">
        <button
          type="button"
          className="roster-rail__twisty"
          aria-expanded={open}
          aria-label={open ? `Collapse ${team.name}` : `Expand ${team.name}`}
          onClick={() => setOpen((o) => !o)}
        >
          {open ? "▾" : "▸"}
        </button>
        <button
          type="button"
          className={`roster-rail__row roster-rail__row--team${teamSelected ? " is-selected" : ""}`}
          aria-current={teamSelected ? "true" : undefined}
          onClick={() => onSelect({ kind: "team", uid: team.uid })}
        >
          <span className="roster-rail__icon" aria-hidden="true">
            {ICON.team}
          </span>
          <span className="roster-rail__label">{team.name}</span>
          <CountBadge n={team.agentCount} />
        </button>
      </div>
      {open ? (
        <ul className="roster-rail__children">
          {team.agents.length ? (
            team.agents.map((a) => (
              <li key={a.id}>
                <AgentRow
                  agent={a}
                  selected={isSelected(sel, a)}
                  onSelect={() => onSelect({ kind: "agent", id: a.id })}
                  roleContext={
                    a.role != null ? roleContextByRole?.get(a.role) : undefined
                  }
                  onViewInTree={onViewInTree}
                />
              </li>
            ))
          ) : (
            <li className="roster-rail__empty muted">
              No agents on this team yet
            </li>
          )}
        </ul>
      ) : null}
    </li>
  );
}

/** A flat library row (Role or Skill) with a node-type icon. */
function LibraryRow({
  icon,
  label,
  selected,
  onSelect,
}: {
  icon: string;
  label: string;
  selected: boolean;
  onSelect: () => void;
}) {
  return (
    <li>
      <button
        type="button"
        className={`roster-rail__row roster-rail__row--lib${selected ? " is-selected" : ""}`}
        aria-current={selected ? "true" : undefined}
        onClick={onSelect}
      >
        <span className="roster-rail__icon" aria-hidden="true">
          {icon}
        </span>
        <span className="roster-rail__label">{label}</span>
      </button>
    </li>
  );
}

export function RosterRail({
  roster,
  selection,
  onSelect,
  roleContext,
  onViewInTree,
}: {
  roster: Roster;
  selection: RosterSelection;
  onSelect: (s: RosterSelection) => void;
  /**
   * Role-bridge context (ISI-8075, redlines ISI-8073 Rev 2): supplied by the
   * Team Builder shell when the rail renders as the Agents tab — each agent
   * row gains its `{Role} · reports to {Manager}` line + View-in-tree jump.
   */
  roleContext?: AgentRoleContextEntry[];
  onViewInTree?: (roleName: string) => void;
}) {
  const [query, setQuery] = useState("");
  const view = useMemo(() => filterRoster(roster, query), [roster, query]);
  const orgDefaultSelected = isSelected(selection, roster.orgDefault);
  const roleContextByRole = useMemo(() => {
    if (roleContext == null) return undefined;
    return new Map(roleContext.map((entry) => [entry.roleName, entry]));
  }, [roleContext]);

  return (
    <nav className="roster-rail" aria-label="Agents, teams, roles and skills">
      <div className="roster-rail__filter">
        <input
          type="search"
          className="roster-rail__filter-input"
          placeholder="Filter teams, roles, skills…"
          value={query}
          onChange={(e) => setQuery(e.target.value)}
          aria-label="Filter the roster"
        />
      </div>

      <div className="roster-rail__group">
        <p className="roster-rail__group-head">Org</p>
        <ul className="roster-rail__tree">
          {view.teams.length ? (
            view.teams.map((t) => (
              <TeamGroup
                key={t.uid}
                team={t}
                sel={selection}
                onSelect={onSelect}
                roleContextByRole={roleContextByRole}
                onViewInTree={onViewInTree}
              />
            ))
          ) : (
            <li className="roster-rail__empty muted">No matching teams</li>
          )}
        </ul>
      </div>

      <div className="roster-rail__group">
        <p className="roster-rail__group-head">
          Library <CountBadge n={view.roles.length + view.skills.length} />
        </p>
        <ul className="roster-rail__tree">
          <li className="roster-rail__subhead muted">
            Roles <CountBadge n={view.roles.length} />
          </li>
          {view.roles.map((r) => (
            <LibraryRow
              key={r.uid}
              icon={ICON.role}
              label={r.name}
              selected={isSelected(selection, r)}
              onSelect={() => onSelect({ kind: "role", name: r.name })}
            />
          ))}
          <li className="roster-rail__subhead muted">
            Skills <CountBadge n={view.skills.length} />
          </li>
          {view.skills.map((s) => (
            <LibraryRow
              key={s.uid}
              icon={ICON.skill}
              label={s.name}
              selected={isSelected(selection, s)}
              onSelect={() => onSelect({ kind: "skill", name: s.name })}
            />
          ))}
        </ul>
      </div>

      <div className="roster-rail__group">
        <p className="roster-rail__group-head">Org defaults</p>
        <ul className="roster-rail__tree">
          <LibraryRow
            icon={ICON.orgDefault}
            label={roster.orgDefault.name}
            selected={orgDefaultSelected}
            onSelect={() => onSelect({ kind: "orgDefault" })}
          />
        </ul>
      </div>
    </nav>
  );
}
