import { describe, expect, it, vi } from "vitest";

import {
  loadScopeOptions,
  projectsForTeam,
  teamUidForProject,
  type ProjectListEntryWire,
} from "@/lib/team-builder/scope";

// ISI-8082 (redlines ISI-8073 Rev 2.1 item 9): the scope bar's derivations
// are pure and pin the project↔team relations the bar renders.

const projects: ProjectListEntryWire[] = [
  { name: "acme-onboarding", teamUid: "team-1", teamName: "Delivery Squad" },
  { name: "beta-migration", teamUid: "team-1", teamName: "Delivery Squad" },
  { name: "gamma-api", teamUid: "team-2", teamName: "Platform" },
  { name: "orphan-project" },
];

describe("projectsForTeam", () => {
  it("returns only the projects owned by the given team", () => {
    const owned = projectsForTeam(projects, "team-1");
    expect(owned.map((p) => p.name)).toEqual([
      "acme-onboarding",
      "beta-migration",
    ]);
  });

  it("returns empty for an unknown team or no team", () => {
    expect(projectsForTeam(projects, "team-99")).toEqual([]);
    expect(projectsForTeam(projects, undefined)).toEqual([]);
  });

  it("never attributes a team-less project to any team", () => {
    expect(
      projectsForTeam(projects, "team-1").some(
        (p) => p.name === "orphan-project",
      ),
    ).toBe(false);
  });
});

describe("teamUidForProject", () => {
  it("resolves the owning team's UID for a project name", () => {
    expect(teamUidForProject(projects, "gamma-api")).toBe("team-2");
  });

  it("is undefined for an unknown project, a team-less project, or no selection", () => {
    expect(teamUidForProject(projects, "nope")).toBeUndefined();
    expect(teamUidForProject(projects, "orphan-project")).toBeUndefined();
    expect(teamUidForProject(projects, undefined)).toBeUndefined();
  });
});

describe("loadScopeOptions", () => {
  it("composes the two fleet lists into the option space", async () => {
    const fetchMock = vi.fn((path: string) =>
      Promise.resolve(
        new Response(
          JSON.stringify(
            path.endsWith("/projects")
              ? { projects: [{ name: "acme-onboarding", teamUid: "t1" }] }
              : {
                  teams: [
                    {
                      name: "Delivery Squad",
                      namespace: "ns",
                      uid: "t1",
                      agentCount: 0,
                      projectCount: 1,
                    },
                  ],
                },
          ),
          { status: 200 },
        ),
      ),
    );
    vi.stubGlobal("fetch", fetchMock);

    const options = await loadScopeOptions(new AbortController().signal);
    expect(options?.teams.map((t) => t.name)).toEqual(["Delivery Squad"]);
    expect(options?.projects.map((p) => p.name)).toEqual(["acme-onboarding"]);
    vi.unstubAllGlobals();
  });

  it("degrades to null (never throws) when a list fails", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn(() => Promise.resolve(new Response("nope", { status: 500 }))),
    );
    const options = await loadScopeOptions(new AbortController().signal);
    expect(options).toBeNull();
    vi.unstubAllGlobals();
  });
});
