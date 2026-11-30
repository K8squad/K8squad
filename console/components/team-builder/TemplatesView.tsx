"use client";

// components/team-builder/TemplatesView.tsx — the Templates gallery (ISI-8027
// slice C / ISI-8037, wireframe isi-8019-templates). Cards show name, blurb
// and role/manager counts; Apply asks for confirmation before replacing the
// current builder state (the projection is replaced wholesale — the bound
// agents/skills indexes reset with it). A11y: icon + text + color on every
// state, real buttons and headings, never color alone.

import { useState } from "react";

import {
  deriveTeamBuilderState,
  type TeamBuilderRole,
} from "@/lib/team-builder";
import { TEAM_TEMPLATES, applyTemplate } from "@/lib/team-builder/templates";

export interface TemplatesViewProps {
  /** Current builder roles — the confirm copy counts what gets replaced. */
  roles: TeamBuilderRole[];
  /** Apply: hand the fresh template roles to the shell's projection. */
  onApplyTemplate: (roles: TeamBuilderRole[]) => void;
}

function templateStats(roles: TeamBuilderRole[]): {
  roleCount: number;
  managerCount: number;
} {
  // Reuse the shared engine: managers = non-root roles that are reportsTo
  // targets of at least one other role.
  const state = deriveTeamBuilderState(roles);
  const rootIds = new Set(
    state.roles.filter((role) => !role.reportsTo).map((role) => role.id),
  );
  const managerIds = new Set<string>();
  for (const role of state.roles) {
    if (!role.reportsTo) continue;
    const manager = state.managerOf(role);
    if (manager && !rootIds.has(manager.id)) managerIds.add(manager.id);
  }
  return { roleCount: state.roles.length, managerCount: managerIds.size };
}

export function TemplatesView({ roles, onApplyTemplate }: TemplatesViewProps) {
  const [pendingId, setPendingId] = useState<string | null>(null);

  return (
    <section
      className="team-builder__templates"
      aria-labelledby="team-builder-templates-title"
    >
      <h2 id="team-builder-templates-title">Team templates</h2>
      <p>
        Start from a shaped squad, then edit the hierarchy and processes.
        Applying a template replaces the current {roles.length} role(s) in the
        builder.
      </p>
      <ul className="team-builder__template-list">
        {TEAM_TEMPLATES.map((template) => {
          const stats = templateStats(template.roles);
          const pending = pendingId === template.id;
          return (
            <li
              key={template.id}
              className={
                "team-builder__template-card" +
                (template.legacy ? " team-builder__template-card--legacy" : "")
              }
            >
              <h3>
                <span aria-hidden="true">{template.legacy ? "▤" : "▣"}</span>{" "}
                {template.name}
                {template.legacy && (
                  <span className="team-builder__template-legacy">
                    <span aria-hidden="true">⌛</span> Legacy — de-emphasized
                  </span>
                )}
              </h3>
              <p>{template.blurb}</p>
              <p className="team-builder__template-stats">
                <span aria-hidden="true">👥</span> {stats.roleCount} role(s) ·{" "}
                {stats.managerCount} manager(s)
              </p>
              {pending ? (
                <div
                  className="team-builder__template-confirm"
                  role="group"
                  aria-label={"Apply " + template.name}
                >
                  <span>
                    Replace the current {roles.length} role(s) with{" "}
                    {template.name}?
                  </span>
                  <button
                    type="button"
                    className="team-builder__template-apply"
                    onClick={() => {
                      setPendingId(null);
                      onApplyTemplate(applyTemplate(template.id));
                    }}
                  >
                    Confirm apply
                  </button>
                  <button type="button" onClick={() => setPendingId(null)}>
                    Cancel
                  </button>
                </div>
              ) : (
                <button
                  type="button"
                  className="team-builder__template-apply"
                  onClick={() => setPendingId(template.id)}
                >
                  <span aria-hidden="true">＋</span> Apply template
                </button>
              )}
            </li>
          );
        })}
      </ul>
    </section>
  );
}
