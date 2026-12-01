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

import {
  Fragment,
  useEffect,
  useMemo,
  useState,
  type KeyboardEvent,
} from "react";

import { AgentsTeamWorkspace } from "@/components/agents/roster/AgentsTeamWorkspace";
import type { AgentRoleContextEntry } from "@/components/agents/roster/RosterRail";
import {
  RosterError,
  RosterLoading,
} from "@/components/agents/roster/StateViews";
import { loadRoster } from "@/lib/agents/roster";
import { HierarchyView } from "./HierarchyView";
import { ProcessesView } from "./ProcessesView";
import {
  FIX_TAB_BY_SERVER_RULE,
  SaveGate,
  type SaveGateFixTab,
} from "./SaveGate";
import { TemplatesView } from "./TemplatesView";
import {
  saveTeamBuilderRoles,
  TeamBuilderSaveError,
} from "@/lib/team-builder/bff";
import {
  mapRosterToTeamBuilder,
  type TeamBuilderProjection,
  type TeamBuilderSourceRole,
} from "@/lib/team-builder/bff";
import {
  deriveTeamBuilderState,
  parseSaveRejection,
  type SaveRejection,
  type TeamProcessStep,
} from "@/lib/team-builder";

const TABS = [
  { id: "hierarchy", label: "Hierarchy", icon: "🗂" },
  { id: "processes", label: "Processes", icon: "⚙" },
  { id: "templates", label: "Templates", icon: "▤" },
  { id: "agents", label: "Agents", icon: "👥" },
] as const;

export type TeamBuilderTabId = (typeof TABS)[number]["id"];

const TAB_ORDER: readonly TeamBuilderTabId[] = TABS.map((tab) => tab.id);

/**
 * The build map (ISI-8075, redlines ISI-8073 Rev 2): 1 Hierarchy -> 2
 * Processes (optional) -> 3 Save. A map, not a wizard — every tab stays
 * clickable at all times; the strip only says where you are.
 */
const BUILD_STEPS = [
  { n: 1, label: "Hierarchy" },
  { n: 2, label: "Processes (optional)" },
  { n: 3, label: "Save" },
] as const;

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
  /** Parsed server rejection for the failed Save (ISI-8075). */
  const [saveRejection, setSaveRejection] = useState<SaveRejection | null>(
    null,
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

  /** Role name/ref -> engine role id (Fix jumps resolve server-named nodes). */
  const roleIdByName = useMemo(() => {
    const map = new Map<string, string>();
    for (const role of projection?.roles ?? []) {
      map.set(role.name, role.id);
      if (role.ref) map.set(role.ref, role.id);
    }
    return map;
  }, [projection]);

  /**
   * Role-bridge context for the Agents tab rows (ISI-8075, redlines Rev 2):
   * each role's manager + whether it is in the reporting tree, derived by
   * the shared engine — never re-implemented here.
   */
  const agentRoleContext = useMemo<AgentRoleContextEntry[] | undefined>(() => {
    if (projection == null) return undefined;
    const state = deriveTeamBuilderState(projection.roles);
    const unparented = new Set(state.unparented);
    return projection.roles.map((role) => {
      const manager = state.managerOf(role);
      return {
        roleName: role.name,
        managerName: manager?.name ?? null,
        inTree: !unparented.has(role.id),
      };
    });
  }, [projection]);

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
    setSaveRejection(null);
    try {
      await saveTeamBuilderRoles(projection.roles, team);
      setSaveState("idle");
      setSaveGateOpen(false);
      setNonce((n) => n + 1); // re-read the roster after the merge lands
    } catch (e: unknown) {
      setSaveState("error");
      console.error("team builder save failed", e);
      // ISI-8075: parse the server's own rejection (the webhook's
      // field.ErrorList, including the server-only rules the client gate
      // cannot see) into the guided banner below.
      const detail =
        e instanceof TeamBuilderSaveError
          ? e.detail
          : e instanceof Error
            ? e.message
            : String(e);
      setSaveRejection(parseSaveRejection(detail));
    }
  };

  /** Focus a role node once the target panel has rendered (shared jump). */
  const focusRoleNode = (roleId: string) => {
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

  /** Jump from a gate violation or banner row to the offending node. */
  const onFixFromGate = (roleId: string, tab: SaveGateFixTab) => {
    setSaveGateOpen(false);
    setActiveTab(tab);
    focusRoleNode(roleId);
  };

  /** Jump from an Agents-tab row to its role card in the tree (ISI-8075). */
  const onViewInTree = (roleName: string) => {
    const roleId = roleIdByName.get(roleName);
    setActiveTab("hierarchy");
    if (roleId != null) focusRoleNode(roleId);
  };

  // The build map's current step: Hierarchy -> Processes/Agents -> Save.
  const currentStep = saveGateOpen ? 3 : activeTab === "hierarchy" ? 1 : 2;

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

      {/* ISI-8075 (redlines ISI-8073 Rev 2): the build map + the shared
          mental-model header — one spine across all four tabs. */}
      <div className="team-builder__spine">
        <ol className="team-builder__steps" aria-label="Team Builder map">
          {BUILD_STEPS.map((step, index) => (
            <Fragment key={step.n}>
              {index > 0 && (
                <li className="team-builder__step-sep" aria-hidden="true">
                  →
                </li>
              )}
              <li
                className={
                  "team-builder__step" +
                  (step.n === currentStep
                    ? " team-builder__step--current"
                    : "") +
                  (step.n < currentStep ? " team-builder__step--done" : "")
                }
                aria-current={step.n === currentStep ? "step" : undefined}
              >
                <span className="team-builder__step-num" aria-hidden="true">
                  {step.n < currentStep ? "✓" : String(step.n)}
                </span>
                <span className="team-builder__step-label">{step.label}</span>
              </li>
            </Fragment>
          ))}
        </ol>
        <p className="team-builder__mental-model">
          Roles define the org and its processes; Agents are the people and bots
          that fill each role.
        </p>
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
        </div>
      )}
      {/*
        ISI-8075 (redlines ISI-8073 Rev 2): the structured save-failure
        banner. The client gate checks 3 invariants; the backend webhook
        enforces 5 + the flat-team case — this banner reports the server's
        own rejection, one guided row per failed rule, and never
        re-implements the rules client-side.
      */}
      {saveState === "error" && saveRejection != null && projection != null && (
        <section
          className="team-builder__save-failure"
          role="alert"
          aria-label="Save rejected by the server"
        >
          <p className="team-builder__save-failure-head">
            <span aria-hidden="true">⚠</span> Save rejected — the server
            enforced {saveRejection.rows.length} rule
            {saveRejection.rows.length === 1 ? "" : "s"} the pre-flight gate
            cannot see:
          </p>
          <ul className="team-builder__save-failure-rows">
            {saveRejection.rows.map((row, index) => {
              const roleId =
                row.node != null ? roleIdByName.get(row.node) : undefined;
              return (
                <li
                  key={row.ruleId + "-" + String(index)}
                  className="team-builder__save-failure-row"
                >
                  <span className="team-builder__save-failure-rule">
                    {row.rule != null ? "Rule " + row.rule + " · " : ""}
                    {row.ruleText}
                  </span>
                  {row.node != null && (
                    <span className="team-builder__save-failure-node">
                      Offending node: <strong>{row.node}</strong>
                      {row.context != null && (
                        <span className="team-builder__save-failure-context">
                          {" "}
                          ({row.context})
                        </span>
                      )}
                    </span>
                  )}
                  {roleId != null && (
                    <button
                      type="button"
                      className="team-builder__save-failure-fix"
                      onClick={() =>
                        onFixFromGate(
                          roleId,
                          FIX_TAB_BY_SERVER_RULE[row.ruleId],
                        )
                      }
                    >
                      Fix →
                    </button>
                  )}
                  <span className="team-builder__save-failure-detail">
                    {row.detail}
                  </span>
                </li>
              );
            })}
          </ul>
          {saveRejection.processesOptional && (
            <p className="team-builder__save-failure-optional">
              Processes are optional — that is not why this failed.
            </p>
          )}
        </section>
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
              onGoToTab={(tab) => setActiveTab(tab)}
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
        {activeTab === "agents" && (
          <AgentsTeamWorkspace
            team={team}
            roleContext={agentRoleContext}
            onViewInTree={onViewInTree}
          />
        )}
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
