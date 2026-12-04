"use client";

// components/team-builder/TeamBuilderShell.tsx — the 4-tab Team Builder surface
// (ISI-8034, slice A UI; brief docs/bmad/design/isi-8019). Tabs:
// Hierarchy | Processes | Templates | Agents.
//
// - Hierarchy  — the engine-driven org chart (HierarchyView, ISI-8025 slice A):
//   spine tree, invariant rail, unparented tray, Change-manager reparenting.
//   Reparenting edits the local projection (the rail + tray re-derive live);
//   persistence rides the squad BFF merge-PUT with the Save gate in slice C.
//   ISI-8082 (redlines Rev 2.2 A): the chart is a live PROJECTION of the
//   agent→role assignment — agents render in their role's slots, unfilled
//   roles are ghost slots.
// - Processes  — the engine-driven per-manager pipeline editor (ProcessesView,
//   ISI-8026 slice B): manager list, ordered stage cards with owner roleRef
//   dropdowns (drag handle + move-up/move-down), inline owner validation
//   (green / amber advisory / red blocks Save) and the right-rail explainer.
//   Edits update the local projection; persistence rides the squad BFF
//   merge-PUT with the Save gate in slice C. ISI-8082 (Rev 2.2 B): rows read
//   "{n} {Stage} → executed by: {Role} ▾".
// - Templates  — staged placeholder (slice C: templates + Save gate).
// - Agents     — the shipped AgentsTeamWorkspace roster surface (ISI-5362):
//   the flat /agents-team list became this tab. ISI-8082 (Rev 2.2 A): it now
//   renders the shell's roster — the SAME assignment dataset the Hierarchy
//   projects — and each row's role chip becomes the Role picker writing
//   Agent.spec.roleRef through the field-scoped compose merge-PUT.
//
// Roles load through the roster client (loadRoster — the same four fleet LIST
// reads the workspace performs) and map into the engine types through
// lib/team-builder/bff (the BFF mapping seam; Role.spec.reportsTo/process[]
// arrive through it the moment a read exposes them).
//
// ISI-8082 (redlines ISI-8073 Rev 2.1 items 8–9): the one-sentence header is
// now the RELATIONAL STRIP (Project → Team → Role ⟨hierarchy + process⟩ ←
// Agent, the Role the pivot) shown on every tab, and a per-project SCOPE BAR
// (Editing · Project ▾ › Team ▾ — templates & saves scoped to the team) sits
// at the top of the builder. The write scope stays the single authoritative
// ?team= act-as-team selector.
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
import type {
  AddAgentControl,
  AgentRoleContextEntry,
  RoleWriteState,
} from "@/components/agents/roster/RosterRail";
import type { AddAgentWriteState } from "@/components/agents/roster/AddAgentMenu";
import {
  buildCreateAgentBody,
  type NewAgentDraft,
} from "@/lib/agents/addAgent";
import {
  RosterError,
  RosterLoading,
} from "@/components/agents/roster/StateViews";
import {
  loadRoster,
  reassignAgentRole,
  type Roster,
  type RosterAgent,
  type RosterSelection,
} from "@/lib/agents/roster";
import { NodeDetail } from "@/components/agents/roster/NodeDetail";
import { DetailDrawer } from "./DetailDrawer";
import {
  agentRolePut,
  createCompose,
  fetchAgentDetail,
  putCompose,
  RosterEditError,
} from "@/lib/agents/rosterEdit";
import {
  loadScopeOptions,
  projectsForTeam,
  teamUidForProject,
  type ProjectListEntryWire,
  type ScopeOptions,
} from "@/lib/team-builder/scope";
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
  buildRosterOrgHierarchy,
  deriveTeamBuilderState,
  parseSaveRejection,
  type RosterOrgHierarchy,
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

/** Accessible name for the detail drawer — the selected node's display name. */
function selectionTitle(
  selection: RosterSelection,
  roster: Roster | null,
): string {
  if (selection == null) return "Details";
  switch (selection.kind) {
    case "role":
      return selection.name;
    case "skill":
      return selection.name;
    case "orgDefault":
      return "Default model";
    case "team":
      return roster?.teams.find((t) => t.uid === selection.uid)?.name ?? "Team";
    case "agent":
      return (
        roster?.teams
          .flatMap((t) => t.agents)
          .find((a) => a.id === selection.id)?.name ?? "Agent"
      );
  }
}

export interface TeamBuilderShellProps {
  /** Admin cross-squad selector (the ?team= act-as-team seam); tenants omit it. */
  team?: string;
  initialTab?: TeamBuilderTabId;
  /**
   * Whether the viewer may steer the scope (ISI-8082, Rev 2.1 item 9): a
   * fleet admin gets the Project ▾ › Team ▾ pickers; a tenant's scope is
   * resolved server-side and renders read-only.
   */
  isAdmin?: boolean;
}

export function TeamBuilderShell({
  team,
  initialTab = "hierarchy",
  isAdmin = false,
}: TeamBuilderShellProps) {
  const [activeTab, setActiveTab] = useState<TeamBuilderTabId>(initialTab);
  const [projection, setProjection] = useState<TeamBuilderProjection | null>(
    null,
  );
  /**
   * The single lifted detail selection (ISI-8139; approved design ISI-8126
   * Rev 2.3). A Hierarchy role card, a bound-agent chip, and an Agents-tab row
   * all set this; the shell-level DetailDrawer renders NodeDetail for it. One
   * detail surface over any tab, superseding the inline Agents two-pane.
   */
  const [selection, setSelection] = useState<RosterSelection>(null);
  /**
   * The raw roster (ISI-8082, Rev 2.2 A): the ONE assignment dataset. The
   * projection derives from it; the Agents tab renders it directly — two
   * views of one dataset, by construction.
   */
  const [rosterState, setRosterState] = useState<Roster | null>(null);
  const [loadState, setLoadState] = useState<"loading" | "error" | "ok">(
    "loading",
  );
  const [nonce, setNonce] = useState(0);
  const [saveGateOpen, setSaveGateOpen] = useState(false);
  const [saveState, setSaveState] = useState<"idle" | "saving" | "error">(
    "idle",
  );
  /** Parsed server rejection for the failed Save (ISI-8075). */
  /** HTTP status of the last save rejection - drives the honest non-admission banner arm (ISI-8083). */
  const [saveHttpStatus, setSaveHttpStatus] = useState<number | null>(null);
  const [saveRejection, setSaveRejection] = useState<SaveRejection | null>(
    null,
  );

  // ── Scope bar state (ISI-8082, Rev 2.1 item 9) ──────────────────────────
  /** The selected team's UID (the ?team= act-as-team write scope). */
  const [selectedTeamUid, setSelectedTeamUid] = useState<string | undefined>(
    team,
  );
  /** The selected project (display context; implies a team when it has one). */
  const [selectedProject, setSelectedProject] = useState<string | undefined>(
    undefined,
  );
  /** Scope options (teams + projects), loaded once; null until resolved. */
  const [scopeOptions, setScopeOptions] = useState<ScopeOptions | null>(null);

  useEffect(() => {
    const controller = new AbortController();
    loadScopeOptions(controller.signal).then((options) => {
      if (!controller.signal.aborted) setScopeOptions(options);
    });
    return () => controller.abort();
  }, []);

  /**
   * The effective write scope: admins steer it through the scope bar
   * (?team= act-as-team, resolved by Team UID server-side); tenants' scope
   * is authoritative server-side and stays undefined here.
   */
  const effectiveTeam = isAdmin ? selectedTeamUid : undefined;

  useEffect(() => {
    const controller = new AbortController();
    setLoadState("loading");
    setProjection(null);
    setRosterState(null);
    loadRoster(controller.signal, effectiveTeam)
      .then((roster) => {
        const roles: TeamBuilderSourceRole[] = roster.roles;
        const agents = roster.teams.flatMap((t) => t.agents);
        setRosterState(roster);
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
  }, [effectiveTeam, nonce]);

  // ISI-8139: a scope switch can strand the drawer on a node from the old
  // team's roster — close it. A save-triggered reload (nonce++) keeps it open,
  // so this keys on effectiveTeam only, not nonce.
  useEffect(() => {
    setSelection(null);
  }, [effectiveTeam]);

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

  /**
   * The Agents-tab rail ORG hierarchy (ISI-8141): the SAME reportsTo tree the
   * Hierarchy tab draws, derived once by the shared engine over the projection
   * roles, with the roster's agents hung under their role. Passed to the
   * Agents tab so its left rail mirrors the Hierarchy tab instead of the flat
   * Teams ▸ Agents grouping. Null until both the projection and the roster are
   * loaded.
   */
  const orgHierarchy = useMemo<RosterOrgHierarchy | undefined>(() => {
    if (projection == null || rosterState == null) return undefined;
    const agents = rosterState.teams.flatMap((t) => t.agents);
    return buildRosterOrgHierarchy(projection.roles, agents);
  }, [projection, rosterState]);

  // ── Role-picker write path (ISI-8082, Rev 2.2 A) ────────────────────────
  /**
   * Live write-state for the picker: saving (picker disabled) or error
   * (amber message on the row). On success the nonce reload re-derives BOTH
   * tabs from one fresh dataset.
   */
  const [roleWrite, setRoleWrite] = useState<RoleWriteState | null>(null);

  /**
   * Rebind an agent to a role (Agent.spec.roleRef): OPTIMISTICALLY re-parent
   * the agent in the local roster first (ISI-8145, ISI-8085 R2) so the rail
   * re-nests it under the new role immediately — the orgHierarchy re-derives
   * from the roster, so the dropdown change moves the row live, with no full
   * reload. Then hydrate the full authoring spec (the required round-trip
   * base), send ONLY the new roleRef through the field-scoped compose
   * merge-PUT (ISI-5359), and on success reload the one dataset to reconcile
   * (the roster re-read is authoritative post-ISI-8085). A rejection rolls the
   * optimistic re-parent back so nothing is shown as written that was not.
   * GuardAgentRole (ADR-0033 D3) validates server-side.
   */
  const onSetAgentRole = (agent: RosterAgent, roleName: string) => {
    if (!roleName) return; // the "— pick —" placeholder never commits
    if (agent.role === roleName) return; // already in that role — no-op
    const prevRole = agent.role;
    // Optimistic re-parent: the rail's orgHierarchy re-derives from the roster.
    setRosterState((r) => (r ? reassignAgentRole(r, agent.id, roleName) : r));
    setRoleWrite({ agentId: agent.id, phase: "saving" });
    const controller = new AbortController();
    fetchAgentDetail(agent.name, controller.signal, effectiveTeam)
      .then((detail) =>
        putCompose(
          "agents",
          agent.name,
          agentRolePut(detail, roleName),
          effectiveTeam,
        ),
      )
      .then(() => {
        setRoleWrite(null);
        setNonce((n) => n + 1); // one fresh read reconciles Agents + Hierarchy
      })
      .catch((e: unknown) => {
        if (controller.signal.aborted) return;
        // Roll the optimistic re-parent back — nothing was written.
        setRosterState((r) =>
          r ? reassignAgentRole(r, agent.id, prevRole) : r,
        );
        setRoleWrite({
          agentId: agent.id,
          phase: "error",
          message:
            e instanceof RosterEditError
              ? e.message
              : "Role change failed — nothing was written.",
        });
      });
  };

  // ── "+ Add agent" control (ISI-8147, Phase 4) ──────────────────────────
  /** Live create-state for the Add-agent popover: creating | error. */
  const [addAgentWrite, setAddAgentWrite] = useState<AddAgentWriteState | null>(
    null,
  );

  /**
   * Create a not-yet-placed agent (Agents tab ＋): POST the minimal create body
   * (roleRef pinned to the UNASSIGNED sentinel so the new agent lands in the
   * Unassigned tray, ADR-0033 D3), then reload the one dataset so the Agents
   * rail + Hierarchy re-derive together. On the next read the agent shows in the
   * tray with its picker at "— pick —"; assigning a role attaches it.
   */
  const onCreateAgent = (draft: NewAgentDraft) => {
    setAddAgentWrite({ phase: "creating" });
    createCompose("agents", buildCreateAgentBody(draft), effectiveTeam)
      .then(() => {
        setAddAgentWrite(null);
        setNonce((n) => n + 1); // one fresh read feeds Agents + Hierarchy
      })
      .catch((e: unknown) => {
        setAddAgentWrite({
          phase: "error",
          message:
            e instanceof RosterEditError
              ? e.message
              : "Create failed — nothing was written.",
        });
      });
  };

  /** Jump to an existing role-less agent so the user can assign its role. */
  const onPickExistingAgent = (agentId: string) => {
    setSelection({ kind: "agent", id: agentId });
  };

  const addAgentControl = useMemo<AddAgentControl>(
    () => ({
      onCreate: onCreateAgent,
      onPickExisting: onPickExistingAgent,
      write: addAgentWrite ?? undefined,
    }),
    // onCreateAgent/onPickExistingAgent close over stable setters + effectiveTeam.
    // eslint-disable-next-line react-hooks/exhaustive-deps
    [addAgentWrite, effectiveTeam],
  );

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

  /** Slice C (ISI-8037): submit the projection through the compose write BFF merge-PUT (ISI-8083). */
  const onSaveTeam = async () => {
    if (projection == null) return;
    setSaveState("saving");
    setSaveRejection(null);
    setSaveHttpStatus(null);
    try {
      await saveTeamBuilderRoles(projection.roles, effectiveTeam);
      setSaveState("idle");
      setSaveGateOpen(false);
      setNonce((n) => n + 1); // re-read the roster after the merge lands
    } catch (e: unknown) {
      setSaveState("error");
      console.error("team builder save failed", e);
      // ISI-8075: parse the server's own rejection (the webhook's
      // field.ErrorList, including the server-only rules the client gate
      // cannot see) into the guided banner below.
      setSaveHttpStatus(e instanceof TeamBuilderSaveError ? e.status : null);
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

  // ── Scope-bar derivations (ISI-8082, Rev 2.1 item 9) ────────────────────
  /** Projects offered in the Project picker (team-filtered once a team is picked). */
  const projectOptions: ProjectListEntryWire[] = useMemo(() => {
    if (scopeOptions == null) return [];
    if (!isAdmin || selectedTeamUid == null) return scopeOptions.projects;
    return projectsForTeam(scopeOptions.projects, selectedTeamUid).length > 0
      ? projectsForTeam(scopeOptions.projects, selectedTeamUid)
      : scopeOptions.projects;
  }, [scopeOptions, isAdmin, selectedTeamUid]);

  /** The team's display name for the read-only rail. */
  const teamName = useMemo(() => {
    if (scopeOptions == null) return undefined;
    return scopeOptions.teams.find((t) => t.uid === effectiveTeam)?.name;
  }, [scopeOptions, effectiveTeam]);

  const onPickProject = (projectName: string) => {
    setSelectedProject(projectName || undefined);
    const implied = teamUidForProject(
      scopeOptions?.projects ?? [],
      projectName,
    );
    if (implied) setSelectedTeamUid(implied);
  };

  const onPickTeam = (teamUid: string) => {
    setSelectedTeamUid(teamUid || undefined);
    // A project outside the newly-picked team no longer describes the scope.
    const belongs =
      selectedProject != null &&
      teamUidForProject(scopeOptions?.projects ?? [], selectedProject) ===
        (teamUid || undefined);
    if (!belongs) setSelectedProject(undefined);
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
      {/*
        ISI-8082 (redlines ISI-8073 Rev 2.1 item 9): the per-project scope
        bar. Editing · Project ▾ › Team ▾ — templates & saves are scoped to
        this team. Admins steer; tenants read their server-resolved scope.
      */}
      <div className="team-builder__scopebar" aria-label="Editing scope">
        <span className="team-builder__scope-editing">Editing</span>
        <label className="team-builder__scope-field">
          <span className="team-builder__scope-field-label">Project:</span>
          <select
            className="team-builder__scope-select"
            value={selectedProject ?? ""}
            aria-label="Project scope"
            onChange={(event) => onPickProject(event.target.value)}
          >
            <option value="">—</option>
            {(isAdmin ? projectOptions : (scopeOptions?.projects ?? [])).map(
              (p) => (
                <option key={p.name} value={p.name}>
                  {p.name}
                </option>
              ),
            )}
          </select>
        </label>
        <span className="team-builder__scope-sep" aria-hidden="true">
          ›
        </span>
        <label className="team-builder__scope-field">
          <span className="team-builder__scope-field-label">Team:</span>
          {isAdmin ? (
            <select
              className="team-builder__scope-select"
              value={selectedTeamUid ?? ""}
              aria-label="Team scope"
              onChange={(event) => onPickTeam(event.target.value)}
            >
              <option value="">—</option>
              {(scopeOptions?.teams ?? []).map((t) => (
                <option key={t.uid} value={t.uid}>
                  {t.name}
                </option>
              ))}
            </select>
          ) : (
            <span className="team-builder__scope-value">
              {teamName ?? scopeOptions?.teams[0]?.name ?? "—"}
            </span>
          )}
        </label>
        <span className="team-builder__scope-note">
          Templates &amp; saves are scoped to this team.
        </span>
      </div>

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

      {/* ISI-8075 (redlines ISI-8073 Rev 2): the build map. ISI-8082
          (redlines Rev 2.1 item 8): the one-sentence header is now the
          RELATIONAL STRIP — one spine across all four tabs. */}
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
        {/*
          The relational model strip (Rev 2.1 item 8): entity chips with the
          redline sub-labels, arrows between, the pivot subline under it.
        */}
        <p
          className="team-builder__relational"
          aria-label="Relational model: Project scopes a Team, the Team holds Roles with hierarchy and process, Agents fill roles"
        >
          <span className="rel-entity">
            Project<span className="rel-entity-sub">scopes</span>
          </span>
          <span className="rel-arrow" aria-hidden="true">
            →
          </span>
          <span className="rel-entity">
            Team<span className="rel-entity-sub">roles in a tree</span>
          </span>
          <span className="rel-arrow" aria-hidden="true">
            →
          </span>
          <span className="rel-entity">
            Role<span className="rel-entity-sub">hierarchy + process</span>
          </span>
          <span className="rel-arrow" aria-hidden="true">
            ←
          </span>
          <span className="rel-entity">
            Agent<span className="rel-entity-sub">fills a role</span>
          </span>
        </p>
        <p className="team-builder__relational-sub">
          The Role is the pivot — agents plug into roles; roles don&apos;t
          dissolve into agents.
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
            {saveRejection.matched ? (
              <>
                <span aria-hidden="true">⚠</span> Save rejected — the server
                enforced {saveRejection.rows.length} rule
                {saveRejection.rows.length === 1 ? "" : "s"} the pre-flight gate
                cannot see:
              </>
            ) : (
              // ISI-8019 gap #1 (ISI-8083): a non-admission HTTP status
              // (405/500/…) parses to no field.ErrorList - show the real
              // status instead of the misleading "enforced 1 rule" copy.
              <>
                <span aria-hidden="true">⚠</span> Save rejected — HTTP{" "}
                {saveHttpStatus ?? "???"} from the server, no admission details
                (the raw body is shown below):
              </>
            )}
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
              agentsByRole={projection.agentsByRole}
              skillsByRole={projection.skillsByRole}
              onSetManager={onSetManager}
              onSelect={setSelection}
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
                        agentsByRole: {},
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
            key={effectiveTeam ?? "scope-default"}
            team={effectiveTeam}
            roster={rosterState ?? undefined}
            onRosterChanged={() => setNonce((n) => n + 1)}
            onSetAgentRole={onSetAgentRole}
            roleWrite={roleWrite ?? undefined}
            roleContext={agentRoleContext}
            onViewInTree={onViewInTree}
            orgHierarchy={orgHierarchy}
            addAgent={addAgentControl}
            selection={selection}
            onSelect={setSelection}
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
      {/*
        ISI-8139 (approved design ISI-8126 Rev 2.3): the ONE shell-level detail
        drawer, mounted over any tab and driven by the lifted `selection`. A
        role card, a bound-agent chip (both Hierarchy) and an Agents row all
        open it; it hosts the surviving NodeDetail pane unchanged for role and
        agent. A save inside bumps the nonce so the projection (chips,
        effective-model readouts) refreshes live while the drawer stays open.
      */}
      <DetailDrawer
        open={selection != null}
        onClose={() => setSelection(null)}
        title={selectionTitle(selection, rosterState)}
      >
        {selection != null &&
          (rosterState != null ? (
            <NodeDetail
              roster={rosterState}
              selection={selection}
              team={effectiveTeam}
              onRosterChanged={() => setNonce((n) => n + 1)}
            />
          ) : (
            <p className="muted" role="status">
              Refreshing…
            </p>
          ))}
      </DetailDrawer>
    </div>
  );
}
