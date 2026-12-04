import { describe, expect, it, vi } from "vitest";
import { fireEvent, render, screen, within } from "@testing-library/react";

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
];
const agents = [agent("ada", "CEO"), agent("newton")];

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

function renderRail(
  overrides: Partial<Parameters<typeof RosterRail>[0]["addAgent"]> = {},
  write?: { phase: "creating" | "error"; message?: string },
) {
  const onCreate = vi.fn();
  const onPickExisting = vi.fn();
  const orgHierarchy = buildRosterOrgHierarchy(roles, agents);
  render(
    <RosterRail
      roster={roster}
      selection={null}
      onSelect={vi.fn()}
      orgHierarchy={orgHierarchy}
      addAgent={{ onCreate, onPickExisting, write, ...overrides }}
    />,
  );
  return { onCreate, onPickExisting };
}

describe("RosterRail + Add agent control (ISI-8147)", () => {
  it("renders no ＋ when no addAgent control is supplied", () => {
    render(<RosterRail roster={roster} selection={null} onSelect={vi.fn()} />);
    expect(screen.queryByRole("button", { name: /add agent/i })).toBeNull();
  });

  it("toggles the popover open from the ＋ button", () => {
    renderRail();
    expect(screen.queryByRole("dialog")).toBeNull();
    fireEvent.click(screen.getByRole("button", { name: /add agent/i }));
    expect(screen.getByRole("dialog")).toBeDefined();
  });

  it("blocks create until the name is a valid, fresh DNS-1123 label", () => {
    const { onCreate } = renderRail();
    fireEvent.click(screen.getByRole("button", { name: /add agent/i }));
    const input = screen.getByRole("textbox");
    const createBtn = screen.getByRole("button", {
      name: /create unassigned agent/i,
    });
    // Invalid (uppercase) → disabled + error.
    fireEvent.change(input, { target: { value: "Newton" } });
    expect(screen.getByRole("alert").textContent).toMatch(/DNS-1123/);
    expect((createBtn as HTMLButtonElement).disabled).toBe(true);
    // Taken name → disabled.
    fireEvent.change(input, { target: { value: "ada" } });
    expect((createBtn as HTMLButtonElement).disabled).toBe(true);
    // Valid fresh → enabled, fires onCreate with the trimmed name.
    fireEvent.change(input, { target: { value: "turing" } });
    expect((createBtn as HTMLButtonElement).disabled).toBe(false);
    fireEvent.click(createBtn);
    expect(onCreate).toHaveBeenCalledWith({ name: "turing" });
  });

  it("creates on Enter in the name field", () => {
    const { onCreate } = renderRail();
    fireEvent.click(screen.getByRole("button", { name: /add agent/i }));
    const input = screen.getByRole("textbox");
    fireEvent.change(input, { target: { value: "hopper" } });
    fireEvent.keyDown(input, { key: "Enter" });
    expect(onCreate).toHaveBeenCalledWith({ name: "hopper" });
  });

  it("lists role-less agents and picks one (jump to assign a role)", () => {
    const { onPickExisting } = renderRail();
    fireEvent.click(screen.getByRole("button", { name: /add agent/i }));
    const dialog = screen.getByRole("dialog");
    const pick = within(dialog).getByRole("button", { name: /newton/i });
    fireEvent.click(pick);
    expect(onPickExisting).toHaveBeenCalledWith("newton");
    // Picking closes the popover.
    expect(screen.queryByRole("dialog")).toBeNull();
  });

  it("surfaces the creating + error ladder", () => {
    renderRail({}, { phase: "creating" });
    fireEvent.click(screen.getByRole("button", { name: /add agent/i }));
    expect(screen.getByText(/creating…/i)).toBeDefined();
  });

  it("shows the server error message on a failed create", () => {
    renderRail({}, { phase: "error", message: "name already exists" });
    fireEvent.click(screen.getByRole("button", { name: /add agent/i }));
    expect(screen.getByText(/name already exists/i)).toBeDefined();
  });
});
