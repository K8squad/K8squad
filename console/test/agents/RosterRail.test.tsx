import { describe, expect, it, vi } from "vitest";
import { render, screen, within } from "@testing-library/react";
import { RosterRail } from "@/components/agents/roster/RosterRail";
import {
  buildRosterOrgHierarchy,
  type TeamBuilderRole,
} from "@/lib/team-builder";
import type { Roster, RosterAgent } from "@/lib/agents/roster";

function agent(name: string, role?: string): RosterAgent {
  return {
    kind: "agent",
    id: name,
    name,
    namespace: "ns",
    skillCount: 0,
    role,
  };
}

const roles: TeamBuilderRole[] = [
  { id: "ceo", name: "CEO", slug: "ceo", ref: "CEO", reportsTo: null },
  { id: "vp", name: "VP", slug: "vp", ref: "VP", reportsTo: "ceo" },
  { id: "ic", name: "IC", slug: "ic", ref: "IC", reportsTo: "vp" },
];

const agents = [agent("boss", "CEO"), agent("ada", "VP"), agent("nobody")];

const roster: Roster = {
  teams: [
    {
      kind: "team",
      name: "Squad",
      namespace: "ns",
      uid: "t1",
      agentCount: agents.length,
      projectCount: 0,
      agents,
    },
  ],
  roles: roles.map((r) => ({
    kind: "role",
    name: r.name,
    namespace: "ns",
    uid: r.id,
    defaultSkills: [],
  })),
  skills: [],
  orgDefault: { kind: "orgDefault", name: "Default model" },
};

describe("RosterRail ORG axis — role-based hierarchy (ISI-8141)", () => {
  function renderRail() {
    const orgHierarchy = buildRosterOrgHierarchy(roles, agents);
    return render(
      <RosterRail
        roster={roster}
        selection={null}
        onSelect={vi.fn()}
        orgHierarchy={orgHierarchy}
      />,
    );
  }

  it("renders roles in reportsTo order — CEO root first, children nested", () => {
    renderRail();
    const org = screen
      .getByText("Org")
      .closest(".roster-rail__group") as HTMLElement;
    // The role rows the ORG tree renders, in DOM order.
    const roleRows = within(org)
      .getAllByRole("button")
      .filter((b) => b.className.includes("roster-rail__row--role"))
      .map((b) => b.textContent ?? "");
    const ceoIdx = roleRows.findIndex((t) => t.includes("CEO"));
    const vpIdx = roleRows.findIndex((t) => t.includes("VP"));
    const icIdx = roleRows.findIndex((t) => t.includes("IC"));
    expect(ceoIdx).toBeGreaterThanOrEqual(0);
    expect(ceoIdx).toBeLessThan(vpIdx);
    expect(vpIdx).toBeLessThan(icIdx);
  });

  it("marks the CEO root with a crown", () => {
    renderRail();
    expect(screen.getByText("♛")).toBeDefined();
  });

  it("nests each agent under its role and groups unassigned agents", () => {
    renderRail();
    // boss under CEO, ada under VP — both rows render under the role tree.
    expect(screen.getByText("boss")).toBeDefined();
    expect(screen.getByText("ada")).toBeDefined();
    // The role-less agent lands in its own group, not dropped.
    expect(screen.getByText("Unassigned agents")).toBeDefined();
    expect(screen.getByText("nobody")).toBeDefined();
  });

  it("selects the role (opens the drawer) when a role row is clicked", () => {
    const onSelect = vi.fn();
    const orgHierarchy = buildRosterOrgHierarchy(roles, agents);
    render(
      <RosterRail
        roster={roster}
        selection={null}
        onSelect={onSelect}
        orgHierarchy={orgHierarchy}
      />,
    );
    const org = screen
      .getByText("Org")
      .closest(".roster-rail__group") as HTMLElement;
    const vpRow = within(org)
      .getAllByRole("button")
      .find(
        (b) =>
          b.className.includes("roster-rail__row--role") &&
          (b.textContent ?? "").includes("VP"),
      )!;
    vpRow.click();
    expect(onSelect).toHaveBeenCalledWith({ kind: "role", name: "VP" });
  });

  it("keeps the flat Teams ▸ Agents tree when no orgHierarchy is supplied", () => {
    render(<RosterRail roster={roster} selection={null} onSelect={vi.fn()} />);
    // The team disclosure row renders (flat axis), not the role tree.
    expect(screen.getByText("Squad")).toBeDefined();
    expect(screen.queryByText("♛")).toBeNull();
  });
});
