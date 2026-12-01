// app/(app)/agents-team/page.tsx — the Team Builder surface (ISI-8022 /
// ISI-8034 slice A UI; brief docs/bmad/design/isi-8019). The flat Agents &
// Team list (ISI-5362 / S5) becomes the Agents tab of the 4-tab Team Builder
// shell: Hierarchy | Processes | Templates | Agents.
//
// Server shell only: the TeamBuilderShell client component owns the tabs,
// loads the roster through the fleet LIST client (loadRoster) and maps it
// into the shared engine (lib/team-builder) — the validation engine,
// HierarchyView and invariant styles landed with ISI-8025 slice A.

import { TeamBuilderShell } from "@/components/team-builder/TeamBuilderShell";
import { viewer } from "@/lib/session";

export const dynamic = "force-dynamic";

export default async function AgentsTeamPage({
  searchParams,
}: {
  searchParams: Promise<{ team?: string; tab?: string }>;
}) {
  const { team, tab } = await searchParams;
  // A global admin has no home tenancy; the ?team= selector scopes an explicit
  // cross-squad read (the same act-as-team seam the squad LIST reads already
  // honour). A tenant omits it and the server scopes to their one Team.
  const v = await viewer();
  const scopedTeam = v.access === "admin" ? team : undefined;
  // ?tab= deep link into the shell (default: Hierarchy).
  const initialTab =
    tab === "processes" || tab === "templates" || tab === "agents"
      ? tab
      : undefined;

  return (
    <main className="agents-team-page">
      <header className="agents-team-page__head">
        <h1>Agents &amp; Team</h1>
        {/*
          ISI-8075 (redlines ISI-8073 Rev 2): the two-line mental-model
          block — the project -> team -> roles -> agents spine, replacing the
          stale "Processes and Templates arrive with the next slices" intro.
        */}
        <p className="muted">
          A project selects a team; a team is a set of roles in a reporting
          hierarchy; each role may run a process; agents bind to roles to
          execute them.
        </p>
        <p className="muted">
          The role is the orchestration pivot — agents plug into roles. Build
          the Hierarchy, optionally add Processes, then Save.
        </p>
      </header>
      {/*
        ISI-8082 (redlines Rev 2.1 item 9): the admin flag drives the scope
        bar's Project ▾ › Team ▾ pickers; a tenant's scope is authoritative
        server-side and renders read-only.
      */}
      <TeamBuilderShell
        team={scopedTeam}
        initialTab={initialTab}
        isAdmin={v.access === "admin"}
      />
    </main>
  );
}
