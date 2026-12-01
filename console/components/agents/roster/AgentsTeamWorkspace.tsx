"use client";

// components/agents/roster/AgentsTeamWorkspace.tsx — the client orchestrator for the Agents & Team
// redesign (ISI-5362 / S5; mockups ISI-5306). Loads the two-axis roster, owns the selected-node
// state, and lays out the rail + detail two-pane master-detail.
//
// Reads compose the shipped fleet LIST reads (lib/agents/roster.loadRoster) + the per-agent
// effective-model read; the inline editors (Model / Skills tabs, Frame 02/03) write through the
// field-scoped merge PUT (ISI-5359) and call back `onRosterChanged` so the rail's counts, role
// chips and readouts re-derive from a fresh server read after every save.
//
// ISI-8082 (redlines ISI-8073 Rev 2.2 A): when the Team Builder shell supplies
// the roster, this workspace renders IT — the same assignment dataset the
// Hierarchy projection renders (two views of one dataset) — and forwards the
// role-picker write path + its live state down to the rail. The shell then
// owns the reload after every write so both tabs re-derive together.

import { useCallback, useEffect, useState } from "react";

import {
  loadRoster,
  type Roster,
  type RosterAgent,
  type RosterSelection,
} from "@/lib/agents/roster";
import { NodeDetail } from "./NodeDetail";
import {
  RosterRail,
  type AgentRoleContextEntry,
  type RoleWriteState,
} from "./RosterRail";
import {
  DetailPlaceholder,
  RosterEmpty,
  RosterError,
  RosterLoading,
} from "./StateViews";

type LoadState =
  { kind: "loading" } | { kind: "error" } | { kind: "ok"; roster: Roster };

function isEmpty(roster: Roster): boolean {
  return (
    roster.teams.length === 0 &&
    roster.roles.length === 0 &&
    roster.skills.length === 0
  );
}

export interface AgentsTeamWorkspaceProps {
  /** Admin cross-squad selector (the ?team= act-as-team seam); tenants omit it. */
  team?: string;
  /**
   * The shared assignment dataset (ISI-8082, Rev 2.2 A): supplied when this
   * workspace renders as the Team Builder's Agents tab — no self-load
   * happens; the Agents tab and the Hierarchy projection read the SAME
   * roster object, and the shell reloads it after every write.
   */
  roster?: Roster;
  /**
   * Notify the owner after any roster write (shell reloads the one dataset).
   * Falls back to the workspace's own reload when standalone.
   */
  onRosterChanged?: () => void;
  /**
   * Role-bridge context (ISI-8075, redlines ISI-8073 Rev 2): supplied when
   * this workspace renders as the Team Builder's Agents tab — agent rows
   * gain their `{Role} · reports to {Manager}` line + View-in-tree jump.
   */
  roleContext?: AgentRoleContextEntry[];
  /** Jump to a role's card in the Hierarchy tree (switches the shell tab). */
  onViewInTree?: (roleName: string) => void;
  /**
   * Role-picker write path (ISI-8082, Rev 2.2 A): the shell's agent→role
   * rebind — each agent row's chip becomes the Role picker.
   */
  onSetAgentRole?: (agent: RosterAgent, roleName: string) => void;
  /** In-flight/error role-picker write state, when any. */
  roleWrite?: RoleWriteState;
}

export function AgentsTeamWorkspace({
  team,
  roster,
  onRosterChanged,
  roleContext,
  onViewInTree,
  onSetAgentRole,
  roleWrite,
}: AgentsTeamWorkspaceProps) {
  const [selfState, setSelfState] = useState<LoadState>({ kind: "loading" });
  const [selection, setSelection] = useState<RosterSelection>(null);
  // `nonce` forces a reload on Retry — and after any inline-editor save — without threading the
  // abort controller through state. Used only on the self-load path.
  const [nonce, setNonce] = useState(0);

  const supplied = roster != null;

  useEffect(() => {
    if (supplied) return; // parent-supplied dataset — the shell owns reloads
    const controller = new AbortController();
    setSelfState({ kind: "loading" });
    loadRoster(controller.signal, team)
      .then((loaded) => setSelfState({ kind: "ok", roster: loaded }))
      .catch((e: unknown) => {
        if (controller.signal.aborted) return;
        setSelfState({ kind: "error" });
        // Keep the surface honest but quiet; the retry affordance is the recovery path.
        console.error("roster load failed", e);
      });
    return () => controller.abort();
  }, [supplied, team, nonce]);

  const retry = useCallback(() => {
    if (onRosterChanged != null) onRosterChanged();
    else setNonce((n) => n + 1);
  }, [onRosterChanged]);

  if (!supplied) {
    if (selfState.kind === "loading") return <RosterLoading />;
    if (selfState.kind === "error") return <RosterError onRetry={retry} />;
    if (selfState.kind === "ok" && isEmpty(selfState.roster))
      return <RosterEmpty />;
  }
  const active: Roster | null = supplied
    ? roster
    : selfState.kind === "ok"
      ? selfState.roster
      : null;
  if (active == null) return <RosterLoading />;

  const workspaceClass = [
    "roster-workspace",
    selection ? "roster-workspace--detail-open" : "roster-workspace--rail-only",
  ].join(" ");

  return (
    <div className={workspaceClass}>
      <RosterRail
        roster={active}
        selection={selection}
        onSelect={setSelection}
        roleContext={roleContext}
        onViewInTree={onViewInTree}
        onSetAgentRole={onSetAgentRole}
        roleWrite={roleWrite}
      />
      <div className="roster-workspace__detail">
        {selection ? (
          <>
            {/* Mobile back affordance — hidden on desktop via CSS (display:none at >768px) */}
            <button
              className="roster-back-btn"
              onClick={() => setSelection(null)}
              aria-label="Back to agent list"
            >
              ← Back
            </button>
            <NodeDetail
              roster={active}
              selection={selection}
              team={team}
              onRosterChanged={retry}
            />
          </>
        ) : (
          <DetailPlaceholder />
        )}
      </div>
    </div>
  );
}
