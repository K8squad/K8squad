"use client";

// components/team-builder/TeamBuilderShell.tsx — the 4-tab Team Builder surface
// (ISI-8034, slice A UI; brief docs/bmad/design/isi-8019). Tabs:
// Hierarchy | Processes | Templates | Agents.
//
// - Hierarchy  — the engine-driven org chart (HierarchyView, ISI-8025 slice A):
//   spine tree, invariant rail, unparented tray, Change-manager reparenting.
//   Reparenting edits the local projection (the rail + tray re-derive live);
//   persistence rides the squad BFF merge-PUT with the Save gate in slice C.
// - Processes  — the engine-driven per-manager pipeline editor (ProcessesView,
//   ISI-8026 slice B): manager list, ordered stage cards with owner roleRef
//   dropdowns (drag handle + move-up/move-down), inline owner validation
//   (green / amber advisory / red blocks Save) and the right-rail explainer.
//   Edits update the local projection; persistence rides the squad BFF
//   merge-PUT with the Save gate in slice C.
// - Templates  — staged placeholder (slice C: templates + Save gate).
// - Agents     — the shipped AgentsTeamWorkspace roster surface (ISI-5362),
//   unchanged: the flat /agents-team list becomes this tab, per the brief.
//
// Roles load through the roster client (loadRoster — the same four fleet LIST
// reads the workspace performs) and map into the engine types through
// lib/team-builder/bff (the BFF mapping seam; Role.spec.reportsTo/process[]
// arrive through it the moment a read exposes them).
//
// A11y (brief, accessibility section): icon+text labels — never color alone;
// real tablist/tab/tabpanel roles with aria-selected and arrow-key navigation;
// narrow-width collapse and prefers-reduced-motion already ship with the
// Hierarchy styles (globals.css, ISI-8025 slice A).

import { useEffect, useState, type KeyboardEvent } from "react";

import { AgentsTeamWorkspace } from "@/components/agents/roster/AgentsTeamWorkspace";
import {
  RosterError,
  RosterLoading,
} from "@/components/agents/roster/StateViews";
import { loadRoster } from "@/lib/agents/roster";
import { HierarchyView } from "./HierarchyView";
import { ProcessesView } from "./ProcessesView";
import { SaveGate, type SaveGateFixTab } from "./SaveGate";
import { TemplatesView } from "./TemplatesView";
import { saveTeamBuilderRoles } from "@/lib/team-builder/bff";
import {
  mapRosterToTeamBuilder,
  type TeamBuilderProjection,
  type TeamBuilderSourceRole,
} from "@/lib/team-builder/bff";
import type { TeamProcessStep } from "@/lib/team-builder";

const TABS = [
  { id: "hierarchy", label: "Hierarchy", icon: "🗂" },
  { id: "processes", label: "Processes", icon: "⚙" },
  { id: "templates", label: "Templates", icon: "▤" },
  { id: "agents", label: "Agents", icon: "👥" },
] as const;

export type TeamBuilderTabId = (typeof TABS)[number]["id"];

const TAB_ORDER: readonly TeamBuilderTabId[] = TABS.map((tab) => tab.id);

export interface TeamBuilderShellProps {
  /** Admin cross-squad selector (the ?team= act-as-team seam); tenants omit it. */
  team?: string;
  initialTab?: TeamBuilderTabId;
}

export function TeamBuilderShell({
  team,
  initialTab = "hierarchy",
}: TeamBuilderShellProps) {
  const [activeTab, setActiveTab] = useState<TeamBuilderTabId>(initialTab);
  const [projection, setProjection] = useState<TeamBuilderProjection | null>(
    null,
  );
  const [loadState, setLoadState] = useState<"loading" | "error" | "ok">(
    "loading",
  );
  const [nonce, setNonce] = useState(0);
  const [saveGateOpen, setSaveGateOpen] = useState(false);
  const [saveState, setSaveState] = useState<"idle" | "saving" | "error">(
    "idle",
  );

  useEffect(() => {
    const controller = new AbortController();
    setLoadState("loading");
    setProjection(null);
    loadRoster(controller.signal, team)
      .then((roster) => {
        const roles: TeamBuilderSourceRole[] = roster.roles;
        const agents = roster.teams.flatMap((t) => t.agents);
        setProjection(mapRosterToTeamBuilder(roles, agents));
        setLoadState("ok");
      })
      .catch((e: unknown) => {
        if (controller.signal.aborted) return;
        setLoadState("error");
        // Keep the surface honest but quiet; the retry affordance is the path.
        console.error("team builder roster load failed", e);
      });
    return () => controller.abort();
  }, [team, nonce]);

  /** Reparent into the local projection — the engine re-derives the rail + tray. */
  const onSetManager = (roleId: string, managerId: string | null) => {
    setProjection((p) =>
      p
        ? {
            ...p,
            roles: p.roles.map((role) =>
              role.id === roleId
                ? { ...role, reportsTo: managerId ?? undefined }
                : role,
            ),
          }
        : p,
    );
  };

  /** Edit a manager's pipeline — the engine re-derives validation live. */
  const onSetProcess = (roleId: string, process: TeamProcessStep[]) => {
    setProjection((p) =>
      p
        ? {
            ...p,
            roles: p.roles.map((role) =>
              role.id === roleId ? { ...role, process } : role,
            ),
          }
        : p,
    );
  };

  /** Slice C (ISI-8037): submit the projection through the squad BFF merge-PUT. */
  const onSaveTeam = async () => {
    if (projection == null) return;
    setSaveState("saving");
    try {
      await saveTeamBuilderRoles(projection.roles, team);
      setSaveState("idle");
      setSaveGateOpen(false);
      setNonce((n) => n + 1); // re-read the roster after the merge lands
    } catch (e: unknown) {
      setSaveState("error");
      console.error("team builder save failed", e);
    }
  };

  /** Jump from a gate violation to the offending node (tab switch + focus). */
  const onFixFromGate = (roleId: string, tab: SaveGateFixTab) => {
    setSaveGateOpen(false);
    setActiveTab(tab);
    // Focus the offending node once the target panel has rendered.
    window.setTimeout(() => {
      const node =
        document.getElementById("team-builder-role-" + roleId) ??
        document.querySelector<HTMLElement>(
          "[data-role-id=" + JSON.stringify(roleId) + "]",
        );
      node?.scrollIntoView({ block: "center" });
      node?.focus();
    }, 0);
  };

  const onTabKeyDown = (event: KeyboardEvent<HTMLButtonElement>) => {
    const current = TAB_ORDER.indexOf(activeTab);
    let next: number | null = null;
    if (event.key === "ArrowRight") next = (current + 1) % TAB_ORDER.length;
    else if (event.key === "ArrowLeft")
      next = (current - 1 + TAB_ORDER.length) % TAB_ORDER.length;
    else if (event.key === "Home") next = 0;
    else if (event.key === "End") next = TAB_ORDER.length - 1;
    if (next == null) return;
    event.preventDefault();
    const target = TAB_ORDER[next];
    setActiveTab(target);
    // Move DOM focus with the selection (a11y: the tablist is one tab stop).
    document.getElementById("team-builder-tab-" + target)?.focus();
  };

  return (
    <div className="team-builder">
      <div
        className="team-builder__tabs"
        role="tablist"
        aria-label="Team Builder sections"
      >
        {TABS.map((tab) => {
          const selected = tab.id === activeTab;
          return (
            <button
              key={tab.id}
              type="button"
              role="tab"
              id={"team-builder-tab-" + tab.id}
              aria-selected={selected}
              aria-controls={"team-builder-panel-" + tab.id}
              tabIndex={selected ? 0 : -1}
              className={
                "team-builder__tab" +
                (selected ? " team-builder__tab--active" : "")
              }
              onClick={() => setActiveTab(tab.id)}
              onKeyDown={onTabKeyDown}
            >
              <span className="team-builder__tab-icon" aria-hidden="true">
                {tab.icon}
              </span>
              <span>{tab.label}</span>
            </button>
          );
        })}
      </div>

      {loadState === "ok" && projection != null && (
        <div className="team-builder__savebar">
          <button
            type="button"
            className="team-builder__save"
            onClick={() => setSaveGateOpen(true)}
          >
            <span aria-hidden="true">💾</span> Save team…
          </button>
          {saveState === "saving" && <span role="status">Saving…</span>}
          {saveState === "error" && (
            <span role="alert">
              Save failed — the server rejected the team; fix the rules and
              retry.
            </span>
          )}
        </div>
      )}
      <div
        role="tabpanel"
        id={"team-builder-panel-" + activeTab}
        aria-labelledby={"team-builder-tab-" + activeTab}
        className="team-builder__panel"
      >
        {activeTab === "hierarchy" &&
          (loadState === "error" ? (
            <RosterError onRetry={() => setNonce((n) => n + 1)} />
          ) : projection == null ? (
            <RosterLoading />
          ) : (
            <HierarchyView
              roles={projection.roles}
              agentNamesByRole={projection.agentNamesByRole}
              skillsByRole={projection.skillsByRole}
              onSetManager={onSetManager}
            />
          ))}
        {activeTab === "processes" &&
          (loadState === "error" ? (
            <RosterError onRetry={() => setNonce((n) => n + 1)} />
          ) : projection == null ? (
            <RosterLoading />
          ) : (
            <ProcessesView
              roles={projection.roles}
              onSetProcess={onSetProcess}
            />
          ))}
        {activeTab === "templates" &&
          (loadState === "error" ? (
            <RosterError onRetry={() => setNonce((n) => n + 1)} />
          ) : projection == null ? (
            <RosterLoading />
          ) : (
            <TemplatesView
              roles={projection.roles}
              onApplyTemplate={(templateRoles) =>
                setProjection((p) =>
                  p
                    ? {
                        ...p,
                        roles: templateRoles,
                        agentNamesByRole: {},
                        skillsByRole: {},
                      }
                    : p,
                )
              }
            />
          ))}
        {activeTab === "agents" && <AgentsTeamWorkspace team={team} />}
      </div>
      {saveGateOpen && projection != null && (
        <SaveGate
          roles={projection.roles}
          onClose={() => setSaveGateOpen(false)}
          onSave={onSaveTeam}
          onFix={onFixFromGate}
        />
      )}
    </div>
  );
}

function TeamBuilderSlicePlaceholder({
  title,
  slice,
  description,
}: {
  title: string;
  slice: string;
  description: string;
}) {
  return (
    <section
      className="team-builder__placeholder"
      aria-label={title + " (staged for " + slice + ")"}
    >
      <h2>
        <span aria-hidden="true">🚧</span> {title} — coming with {slice}
      </h2>
      <p>{description}</p>
    </section>
  );
}
