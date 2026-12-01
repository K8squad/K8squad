/**
 * Team Builder scope options (ISI-8082, redlines ISI-8073 Rev 2.1 item 9 —
 * the per-project team scope bar).
 *
 * The scope bar answers "what am I editing?" before anything else: a project
 * scopes a team, a team is the set of roles in the reporting hierarchy, and
 * templates + saves are scoped to the selected team. The DATA is two
 * already-shipped server-scoped reads (GET /api/squad/teams + GET
 * /api/squad/projects — the ISI-3943 fleet project list carrying each
 * project's owning teamUid); the WRITE scope stays the single authoritative
 * ?team= act-as-team selector the squad reads/writes already honour. Pure
 * derivations are unit-tested without a network.
 */

import type { TeamWire } from "@/lib/agents/roster";

/**
 * One fleet project list entry (wire shape of overview.go
 * ProjectListEntry — the fields the scope bar consumes).
 */
export interface ProjectListEntryWire {
  name: string;
  namespace?: string;
  /** Owning team's UID, when the project has one resolved. */
  teamUid?: string;
  /** Owning team's display name, when resolved. */
  teamName?: string;
}

/** The scope bar's option space. */
export interface ScopeOptions {
  /** Teams visible to the caller (server-scoped: tenant ⇒ their one team). */
  teams: TeamWire[];
  /** Projects visible to the caller (server-scoped likewise). */
  projects: ProjectListEntryWire[];
}

/**
 * Load the scope options in one shot. Both lists are the SAME fleet reads
 * the roster composes (no new BFF surface); tenants get their own scope
 * resolved server-side, admins get the fleet. A failed load leaves the bar
 * honest-but-empty: the caller treats null options as "scope unknown" and
 * renders the read-only form. Never throws.
 */
export async function loadScopeOptions(
  signal: AbortSignal,
): Promise<ScopeOptions | null> {
  try {
    const [teamsRes, projectsRes] = await Promise.all([
      fetch("/api/squad/teams", {
        headers: { accept: "application/json" },
        cache: "no-store",
        signal,
      }),
      fetch("/api/squad/projects", {
        headers: { accept: "application/json" },
        cache: "no-store",
        signal,
      }),
    ]);
    if (!teamsRes.ok || !projectsRes.ok) return null;
    const teamsJson = (await teamsRes.json()) as { teams?: TeamWire[] };
    const projectsJson = (await projectsRes.json()) as {
      projects?: ProjectListEntryWire[];
    };
    return {
      teams: teamsJson.teams ?? [],
      projects: projectsJson.projects ?? [],
    };
  } catch {
    return null; // aborted or offline — the bar degrades to read-only
  }
}

/**
 * Projects that belong to the given team (by teamUid). A project with no
 * teamUid is never attributed to any team. Pure.
 */
export function projectsForTeam(
  projects: ProjectListEntryWire[],
  teamUid: string | undefined,
): ProjectListEntryWire[] {
  if (!teamUid) return [];
  return projects.filter((p) => p.teamUid === teamUid);
}

/**
 * The team a project selection implies (its teamUid), or undefined when the
 * project names no team. Pure — the scope bar uses this to move the Team
 * selector when a project is picked.
 */
export function teamUidForProject(
  projects: ProjectListEntryWire[],
  projectName: string | undefined,
): string | undefined {
  if (!projectName) return undefined;
  return projects.find((p) => p.name === projectName)?.teamUid;
}
