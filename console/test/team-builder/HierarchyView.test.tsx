import { describe, expect, it, vi } from "vitest";
import { fireEvent, render, screen } from "@testing-library/react";
import { HierarchyView } from "@/components/team-builder/HierarchyView";
import type { TeamBuilderRole } from "@/lib/team-builder";

const validTeam: TeamBuilderRole[] = [
  { id: "ceo", name: "CEO", slug: "ceo", reportsTo: null },
  { id: "vp", name: "VP", slug: "vp", reportsTo: "ceo" },
  { id: "ic", name: "IC", slug: "ic", reportsTo: "vp" },
];

describe("HierarchyView", () => {
  it("renders the CEO crown root, the spine and the Human/Board note", () => {
    render(<HierarchyView roles={validTeam} />);
    expect(screen.getByText("CEO")).toBeDefined();
    expect(screen.getByText("VP")).toBeDefined();
    expect(screen.getByText("IC")).toBeDefined();
    expect(screen.getByText("CEO root")).toBeDefined();
    expect(screen.getByText("reports to: Human / Board")).toBeDefined();
  });

  it("shows the three invariants and the valid pill for a valid team", () => {
    render(<HierarchyView roles={validTeam} />);
    expect(
      screen.getByText("One CEO root: exactly one role has no manager."),
    ).toBeDefined();
    expect(
      screen.getByText("Every role resolves up to the CEO with no cycles."),
    ).toBeDefined();
    expect(
      screen.getByText("No process stages yet; none reference missing roles."),
    ).toBeDefined();
    expect(screen.getByText("Team valid")).toBeDefined();
  });

  it("surfaces rule failures and lists cycle members in the unparented tray", () => {
    render(
      <HierarchyView
        roles={[
          { id: "ceo", name: "CEO", slug: "ceo", reportsTo: null },
          { id: "a", name: "a", slug: "a", reportsTo: "b" },
          { id: "b", name: "b", slug: "b", reportsTo: "a" },
        ]}
      />,
    );
    expect(
      screen.getByText(
        "2 role(s) cannot reach the CEO (cycle or missing manager).",
      ),
    ).toBeDefined();
    expect(screen.getByText("1 rule failing")).toBeDefined();
    expect(screen.getByText("a")).toBeDefined();
    expect(screen.getByText("b")).toBeDefined();
  });

  it("reparents through the Change manager menu", () => {
    const onSetManager = vi.fn();
    render(<HierarchyView roles={validTeam} onSetManager={onSetManager} />);
    fireEvent.click(
      screen.getByRole("button", { name: "Change manager for VP" }),
    );
    fireEvent.click(screen.getByRole("menuitem", { name: "CEO" }));
    expect(onSetManager).toHaveBeenCalledWith("vp", "ceo");
  });

  it("offers removing the manager (CEO root) from the menu", () => {
    const onSetManager = vi.fn();
    render(<HierarchyView roles={validTeam} onSetManager={onSetManager} />);
    fireEvent.click(
      screen.getByRole("button", { name: "Change manager for IC" }),
    );
    fireEvent.click(
      screen.getByRole("menuitem", { name: "No manager (CEO root)" }),
    );
    expect(onSetManager).toHaveBeenCalledWith("ic", null);
  });

  it("renders agent bindings, skill chips and the proc badge", () => {
    render(
      <HierarchyView
        roles={[
          {
            id: "ceo",
            name: "CEO",
            slug: "ceo",
            reportsTo: null,
            process: [{ stage: "intake", roleRef: "vp" }],
          },
          { id: "vp", name: "VP", slug: "vp", reportsTo: "ceo" },
        ]}
        agentsByRole={{ vp: [{ id: "a1", name: "Ada" }] }}
        skillsByRole={{ vp: ["k8s", "go"] }}
      />,
    );
    expect(screen.getByText("Ada")).toBeDefined();
    expect(screen.getByText("k8s")).toBeDefined();
    expect(screen.getByText("go")).toBeDefined();
    expect(screen.getByText("1 proc")).toBeDefined();
    expect(
      screen.getByText("All 1 process stage(s) reference existing team roles."),
    ).toBeDefined();
  });

  it("renders each bound agent in its role's slot (ISI-8082, Rev 2.2 A)", () => {
    render(
      <HierarchyView
        roles={validTeam}
        agentsByRole={{
          ceo: [{ id: "a1", name: "orchestrator-01" }],
          vp: [
            { id: "a2", name: "claude-dev-02" },
            { id: "a3", name: "shadow-03" },
          ],
        }}
      />,
    );
    expect(screen.getByText("orchestrator-01")).toBeDefined();
    expect(screen.getByText("claude-dev-02")).toBeDefined();
    expect(screen.getByText("shadow-03")).toBeDefined();
    // The projection note says what the chart is.
    expect(
      screen.getByText(/Live projection — each agent sits in its role/),
    ).toBeDefined();
  });

  it("renders unfilled roles as ghost slots (the coverage view)", () => {
    render(
      <HierarchyView
        roles={validTeam}
        agentsByRole={{ vp: [{ id: "a1", name: "Ada" }] }}
      />,
    );
    // CEO and IC are unfilled → ghost slots; VP is filled.
    const ghosts = screen.getAllByText("⬚ no agent — ghost slot");
    expect(ghosts).toHaveLength(2);
    expect(screen.getByText("Ada")).toBeDefined();
  });

  // ── ISI-8139: role card + bound-agent chip open the shell drawer ──────────
  it("selects the role when a role card is clicked (opens the role drawer)", () => {
    const onSelect = vi.fn();
    render(<HierarchyView roles={validTeam} onSelect={onSelect} />);
    fireEvent.click(
      screen.getByRole("button", { name: "Open details for VP" }),
    );
    expect(onSelect).toHaveBeenCalledWith({ kind: "role", name: "VP" });
  });

  it("selects the role from the keyboard (Enter on a focused card)", () => {
    const onSelect = vi.fn();
    render(<HierarchyView roles={validTeam} onSelect={onSelect} />);
    fireEvent.keyDown(
      screen.getByRole("button", { name: "Open details for IC" }),
      { key: "Enter" },
    );
    expect(onSelect).toHaveBeenCalledWith({ kind: "role", name: "IC" });
  });

  it("selects the AGENT (not the role) when a bound-agent chip is clicked", () => {
    const onSelect = vi.fn();
    render(
      <HierarchyView
        roles={validTeam}
        agentsByRole={{ vp: [{ id: "a1", name: "Ada" }] }}
        onSelect={onSelect}
      />,
    );
    fireEvent.click(
      screen.getByRole("button", { name: "Open details for Ada" }),
    );
    // Stop-propagation means the chip selects the agent, not VP beneath it.
    expect(onSelect).toHaveBeenCalledTimes(1);
    expect(onSelect).toHaveBeenCalledWith({ kind: "agent", id: "a1" });
  });

  it("does not select the role when the Change-manager menu is used", () => {
    const onSelect = vi.fn();
    const onSetManager = vi.fn();
    render(
      <HierarchyView
        roles={validTeam}
        onSelect={onSelect}
        onSetManager={onSetManager}
      />,
    );
    fireEvent.click(
      screen.getByRole("button", { name: "Change manager for VP" }),
    );
    fireEvent.click(screen.getByRole("menuitem", { name: "CEO" }));
    expect(onSetManager).toHaveBeenCalledWith("vp", "ceo");
    // The menu trigger + item stop propagation — no stray role selection.
    expect(onSelect).not.toHaveBeenCalled();
  });

  it("keeps role cards non-interactive when no drawer is wired (no onSelect)", () => {
    render(<HierarchyView roles={validTeam} />);
    expect(
      screen.queryByRole("button", { name: "Open details for VP" }),
    ).toBeNull();
  });
});
