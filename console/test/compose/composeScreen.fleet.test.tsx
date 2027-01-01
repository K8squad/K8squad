// test/compose/composeScreen.fleet.test.tsx — Compose fleet wiring + no-own-team gate (ISI-3964).
//
// Two seams land here:
//  1. Left-pane lists for teams/skills/roles now fetch the fleet-aware GET /api/squad/* routes
//     (were hardcoded empty "None yet"). A fleet admin sees every squad's objects.
//  2. The center form is gated behind a "create your team first" prompt for any team-scoped kind
//     when the caller has no resolvable OWN team (a fleet admin, or a dangling-team tenant) — the
//     form would otherwise 404 on submit. Teams themselves are never gated (the escape hatch), and
//     the gate fails OPEN (loading/error ⇒ form) so a transient failure never blocks composing.

import { describe, it, expect, afterEach, beforeEach, vi } from "vitest";
import {
  render,
  screen,
  cleanup,
  waitFor,
  fireEvent,
} from "@testing-library/react";
import { ComposeScreen } from "@/components/compose/ComposeScreen";

let current = new URLSearchParams();
vi.mock("next/navigation", () => ({
  useSearchParams: () => current,
}));

type Route = { status: number; body?: unknown };

/** URL-aware fetch stub: first matching prefix wins; unmatched URLs 404. Returns the spy. */
function stubRoutes(routes: Record<string, Route>) {
  const spy = vi.fn((input: string) => {
    const url = String(input);
    const key = Object.keys(routes).find((k) => url.startsWith(k));
    const r = key ? routes[key] : { status: 404 };
    return Promise.resolve({
      ok: r.status >= 200 && r.status < 300,
      status: r.status,
      text: () => Promise.resolve(JSON.stringify(r.body ?? null)),
      json: () => Promise.resolve(r.body ?? null),
    });
  });
  vi.stubGlobal("fetch", spy);
  return spy;
}

const tenantTeams = {
  fleet: false,
  teams: [
    {
      name: "own",
      namespace: "own-ns",
      uid: "u-own",
      agentCount: 0,
      projectCount: 0,
    },
  ],
};
const adminTeams = {
  fleet: true,
  teams: [
    {
      name: "bmad-squad",
      namespace: "bmad-demo",
      uid: "u-bmad",
      agentCount: 13,
      projectCount: 1,
    },
  ],
};

beforeEach(() => {
  current = new URLSearchParams();
});
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

describe("Compose left-pane fleet wiring (ISI-3964)", () => {
  it("kind=skills lists fleet skills from /api/squad/skills", async () => {
    current = new URLSearchParams("kind=skills");
    stubRoutes({
      "/api/squad/teams": { status: 200, body: tenantTeams },
      "/api/squad/skills": {
        status: 200,
        body: {
          skills: [
            {
              name: "web-search",
              namespace: "bmad-demo",
              sourceType: "inline",
            },
          ],
        },
      },
    });
    render(<ComposeScreen />);
    await waitFor(() =>
      expect(screen.getByText("web-search")).toBeInTheDocument(),
    );
  });

  it("kind=roles lists fleet roles from /api/squad/roles", async () => {
    current = new URLSearchParams("kind=roles");
    stubRoutes({
      "/api/squad/teams": { status: 200, body: tenantTeams },
      "/api/squad/roles": {
        status: 200,
        body: {
          roles: [
            { name: "planner", namespace: "bmad-demo", prompt: "plan-prompt" },
          ],
        },
      },
    });
    render(<ComposeScreen />);
    await waitFor(() =>
      expect(screen.getByText("planner")).toBeInTheDocument(),
    );
  });

  // ISI-3985: the agents kind was left on the dead /api/teams/current/org path (the literal
  // "current" never resolves to a team), so the pane never populated. It now uses the fleet-aware
  // /api/squad/agents like the other kinds, and surfaces each agent's skill count.
  it("kind=agents lists fleet agents from /api/squad/agents with a skill count", async () => {
    current = new URLSearchParams("kind=agents");
    const spy = stubRoutes({
      "/api/squad/teams": { status: 200, body: tenantTeams },
      "/api/squad/agents": {
        status: 200,
        body: {
          agents: [{ name: "cade", runtime: "claude-code", skillCount: 3 }],
        },
      },
    });
    render(<ComposeScreen />);
    await waitFor(() => expect(screen.getByText("cade")).toBeInTheDocument());
    expect(screen.getByText("3 skills")).toBeInTheDocument();
    // The dead legacy endpoint must never be called again.
    expect(
      spy.mock.calls.some((c) =>
        String(c[0]).includes("/api/teams/current/org"),
      ),
    ).toBe(false);
  });

  it("singularizes the skill-count subtitle for a one-skill agent", async () => {
    current = new URLSearchParams("kind=agents");
    stubRoutes({
      "/api/squad/teams": { status: 200, body: tenantTeams },
      "/api/squad/agents": {
        status: 200,
        body: {
          agents: [{ name: "solo", runtime: "claude-code", skillCount: 1 }],
        },
      },
    });
    render(<ComposeScreen />);
    await waitFor(() => expect(screen.getByText("solo")).toBeInTheDocument());
    expect(screen.getByText("1 skill")).toBeInTheDocument();
  });

  // ISI-3985 opened the clicked object in Edit mode with only the name pre-filled;
  // ISI-4106 makes the click ALSO hydrate the real authoring spec (a Save would
  // otherwise PUT an empty spec and blow the object away — the ADR-0016 bug, which
  // was only fixed for the deep-link path). Detail route is listed BEFORE the list
  // route so the stub's startsWith match resolves /api/squad/agents/cade correctly.
  it("clicking an agent in the list opens Edit mode AND hydrates its spec (ISI-3985/ISI-4106)", async () => {
    current = new URLSearchParams("kind=agents");
    stubRoutes({
      "/api/squad/teams": { status: 200, body: tenantTeams },
      "/api/squad/agents/cade": {
        status: 200,
        body: {
          name: "cade",
          roleRef: { name: "boss" },
          runtimeRef: { name: "claude-code" },
        },
      },
      "/api/squad/agents": {
        status: 200,
        body: {
          agents: [{ name: "cade", runtime: "claude-code", skillCount: 3 }],
        },
      },
    });
    render(<ComposeScreen />);
    await waitFor(() => expect(screen.getByText("cade")).toBeInTheDocument());
    fireEvent.click(screen.getByText("cade"));
    expect(
      screen.getByRole("button", { name: "Edit by name" }),
    ).toHaveAttribute("aria-pressed", "true");
    expect(
      (screen.getByPlaceholderText("my-resource") as HTMLInputElement).value,
    ).toBe("cade");
    // The REAL spec landed in the form (not an empty edit form) — proves hydration.
    await waitFor(() =>
      expect(screen.getByDisplayValue("boss")).toBeInTheDocument(),
    );
    expect(screen.getByDisplayValue("claude-code")).toBeInTheDocument();
  });
});

const tenantNoTeam = { fleet: false, teams: [] as unknown[] };

describe("Compose admin team-picker + no-own-team gate (ISI-8719/ISI-3955)", () => {
  it("a fleet admin (fleet:true, no home team) gets the TEAM PICKER, not the dead-end, on kind=agents", async () => {
    current = new URLSearchParams("kind=agents");
    stubRoutes({
      "/api/squad/teams": { status: 200, body: adminTeams },
      "/api/squad/agents": { status: 200, body: { agents: [] } },
    });
    render(<ComposeScreen />);
    await waitFor(() =>
      expect(
        screen.getByTestId("compose-admin-team-picker"),
      ).toBeInTheDocument(),
    );
    // The old tenant dead-end never renders for an admin now.
    expect(screen.queryByTestId("compose-no-team-gate")).toBeNull();
    // The target squad is an option; the Agent form body is NOT rendered yet.
    expect(
      screen.getByRole("option", { name: "bmad-squad" }),
    ).toBeInTheDocument();
    expect(
      screen.queryByRole("button", { name: /bring your own endpoint/i }),
    ).toBeNull();
  });

  it("picking a target team reveals the form and threads ?team= onto the create (act-as-team, ISI-3955)", async () => {
    current = new URLSearchParams("kind=projects");
    const spy = stubRoutes({
      "/api/squad/teams": { status: 200, body: adminTeams },
      "/api/squad/projects": { status: 200, body: { projects: [] } },
      "/api/onboarding/progress": { status: 501 },
      "/api/compose/projects?team=u-bmad": {
        status: 201,
        body: {
          kind: "Project",
          name: "widget",
          namespace: "bmad-demo",
          revision: 1,
          operation: "created",
        },
      },
    });
    render(<ComposeScreen />);
    await waitFor(() =>
      expect(
        screen.getByTestId("compose-admin-team-select"),
      ).toBeInTheDocument(),
    );
    fireEvent.change(screen.getByTestId("compose-admin-team-select"), {
      target: { value: "u-bmad" },
    });
    // The picker is replaced by the form; the acting-as banner names the squad.
    await waitFor(() =>
      expect(screen.getByTestId("compose-acting-as-team")).toHaveTextContent(
        "bmad-squad",
      ),
    );
    // Fill the minimal valid Project form and submit.
    fireEvent.change(screen.getByPlaceholderText("my-resource"), {
      target: { value: "widget" },
    });
    fireEvent.change(
      screen.getByPlaceholderText("https://github.com/org/repo"),
      { target: { value: "https://github.com/acme/widget" } },
    );
    fireEvent.click(screen.getByRole("button", { name: /Create Project/i }));
    // The write carried the admin's target squad as ?team=.
    await waitFor(() =>
      expect(
        spy.mock.calls.some(
          (c) => String(c[0]) === "/api/compose/projects?team=u-bmad",
        ),
      ).toBe(true),
    );
  });

  it("a NON-admin with no own team still sees the 'create your team first' dead-end", async () => {
    current = new URLSearchParams("kind=agents");
    stubRoutes({
      "/api/squad/teams": { status: 200, body: tenantNoTeam },
      "/api/squad/agents": { status: 200, body: { agents: [] } },
    });
    render(<ComposeScreen />);
    await waitFor(() =>
      expect(screen.getByTestId("compose-no-team-gate")).toBeInTheDocument(),
    );
    // A tenant gets no act-as-team picker (they can only author into their own team).
    expect(screen.queryByTestId("compose-admin-team-picker")).toBeNull();
  });

  it("a tenant WITH an own team sees the Agent form, not the gate", async () => {
    current = new URLSearchParams("kind=agents");
    stubRoutes({
      "/api/squad/teams": { status: 200, body: tenantTeams },
      "/api/squad/agents": { status: 200, body: { agents: [] } },
    });
    render(<ComposeScreen />);
    await waitFor(() =>
      expect(
        screen.getByRole("button", { name: /bring your own endpoint/i }),
      ).toBeInTheDocument(),
    );
    expect(screen.queryByTestId("compose-no-team-gate")).toBeNull();
  });

  it("kind=teams is never gated, even for a fleet admin", async () => {
    current = new URLSearchParams("kind=teams");
    stubRoutes({ "/api/squad/teams": { status: 200, body: adminTeams } });
    render(<ComposeScreen />);
    // Give the async scope fetch a tick to resolve, then assert the gate never appears.
    await waitFor(() =>
      expect(screen.getByText("bmad-squad")).toBeInTheDocument(),
    );
    expect(screen.queryByTestId("compose-no-team-gate")).toBeNull();
  });
});

describe("Compose edit-form hydration (ADR-0016 / ISI-4002)", () => {
  it("tenant edit deep-link hydrates a Role's authoring spec into the form", async () => {
    current = new URLSearchParams("kind=roles&mode=edit&name=boss");
    stubRoutes({
      "/api/squad/teams": { status: 200, body: tenantTeams },
      "/api/squad/roles/boss": {
        status: 200,
        body: {
          name: "boss",
          promptRef: { name: "boss-prompt" },
          defaultSkills: [
            { name: "web-search" },
            { namespace: "shared", name: "pg" },
          ],
          runtimeClassHint: "gvisor",
        },
      },
      // useOrgList also lists roles for the left pane.
      "/api/squad/roles": { status: 200, body: { roles: [] } },
    });
    render(<ComposeScreen />);
    // The real authoring values land in the form (not an empty edit form).
    await waitFor(() =>
      expect(screen.getByDisplayValue("boss-prompt")).toBeInTheDocument(),
    );
    expect(screen.getByDisplayValue("gvisor")).toBeInTheDocument();
    // The default-skills textarea is newline-joined "web-search\nshared/pg".
    const skillsArea = screen
      .getAllByRole("textbox")
      .find((el) =>
        (el as HTMLTextAreaElement).value.includes("web-search"),
      ) as HTMLTextAreaElement;
    expect(skillsArea?.value).toBe("web-search\nshared/pg");
  });

  it("404 on the hydration read shows a not-found notice, form still usable", async () => {
    current = new URLSearchParams("kind=roles&mode=edit&name=ghost");
    stubRoutes({
      "/api/squad/teams": { status: 200, body: tenantTeams },
      "/api/squad/roles/ghost": { status: 404 },
      "/api/squad/roles": { status: 200, body: { roles: [] } },
    });
    render(<ComposeScreen />);
    await waitFor(() =>
      expect(
        screen.getByTestId("compose-hydrate-notfound"),
      ).toBeInTheDocument(),
    );
  });

  it("admin edit-browse appends ?team= to the hydration read and is NOT gated", async () => {
    current = new URLSearchParams("kind=roles&mode=edit&name=boss&team=u-bmad");
    const spy = stubRoutes({
      "/api/squad/teams": { status: 200, body: adminTeams },
      "/api/squad/roles/boss?team=u-bmad": {
        status: 200,
        body: { name: "boss", promptRef: { name: "bmad-boss-prompt" } },
      },
      "/api/squad/roles": { status: 200, body: { roles: [] } },
    });
    render(<ComposeScreen />);
    // The gate must NOT appear (admin is browsing a specific squad, ADR-0016 read).
    await waitFor(() =>
      expect(screen.getByDisplayValue("bmad-boss-prompt")).toBeInTheDocument(),
    );
    expect(screen.queryByTestId("compose-no-team-gate")).toBeNull();
    // The read carried the squad selector.
    expect(
      spy.mock.calls.some((c) =>
        String(c[0]).includes("/api/squad/roles/boss?team=u-bmad"),
      ),
    ).toBe(true);
  });
});
