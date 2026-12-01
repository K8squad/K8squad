"use client";

// components/agents/roster/AgentsTeamWorkspace.tsx — the client orchestrator for the Agents & Team
// redesign (ISI-5362 / S5; mockups ISI-5306). Loads the two-axis roster, owns the selected-node
// state, and lays out the rail + detail two-pane master-detail.
//
// Reads compose the shipped fleet LIST reads (lib/agents/roster.loadRoster) + the per-agent
// effective-model read; the inline editors (Model / Skills tabs, Frame 02/03) write through the
// field-scoped merge PUT (ISI-5359) and call back `onRosterChanged` so the rail's counts, role
// chips and readouts re-derive from a fresh server read after every save.

import { useCallback, useEffect, useState } from "react";

import {
  loadRoster,
  type Roster,
  type RosterSelection,
} from "@/lib/agents/roster";
import { NodeDetail } from "./NodeDetail";
import { RosterRail, type AgentRoleContextEntry } from "./RosterRail";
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
   * Role-bridge context (ISI-8075, redlines ISI-8073 Rev 2): supplied when
   * this workspace renders as the Team Builder's Agents tab — agent rows
   * gain their `{Role} · reports to {Manager}` line + View-in-tree jump.
   */
  roleContext?: AgentRoleContextEntry[];
  /** Jump to a role's card in the Hierarchy tree (switches the shell tab). */
  onViewInTree?: (roleName: string) => void;
}

export function AgentsTeamWorkspace({
  team,
  roleContext,
  onViewInTree,
}: AgentsTeamWorkspaceProps) {
  const [state, setState] = useState<LoadState>({ kind: "loading" });
  const [selection, setSelection] = useState<RosterSelection>(null);
  // `nonce` forces a reload on Retry — and after any inline-editor save — without threading the
  // abort controller through state.
  const [nonce, setNonce] = useState(0);

  useEffect(() => {
    const controller = new AbortController();
    setState({ kind: "loading" });
    loadRoster(controller.signal, team)
      .then((roster) => setState({ kind: "ok", roster }))
      .catch((e: unknown) => {
        if (controller.signal.aborted) return;
        setState({ kind: "error" });
        // Keep the surface honest but quiet; the retry affordance is the recovery path.
        console.error("roster load failed", e);
      });
    return () => controller.abort();
  }, [team, nonce]);

  const retry = useCallback(() => setNonce((n) => n + 1), []);

  if (state.kind === "loading") return <RosterLoading />;
  if (state.kind === "error") return <RosterError onRetry={retry} />;
  if (isEmpty(state.roster)) return <RosterEmpty />;

  const workspaceClass = [
    "roster-workspace",
    selection ? "roster-workspace--detail-open" : "roster-workspace--rail-only",
  ].join(" ");

  return (
    <div className={workspaceClass}>
      <RosterRail
        roster={state.roster}
        selection={selection}
        onSelect={setSelection}
        roleContext={roleContext}
        onViewInTree={onViewInTree}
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
              roster={state.roster}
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
