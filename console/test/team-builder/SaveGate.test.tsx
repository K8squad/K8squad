import { describe, expect, it, vi } from "vitest";
import { fireEvent, render, screen } from "@testing-library/react";
import { SaveGate } from "@/components/team-builder/SaveGate";
import type { TeamBuilderRole } from "@/lib/team-builder";

const validTeam: TeamBuilderRole[] = [
  { id: "ceo", name: "CEO", slug: "ceo", reportsTo: null },
  { id: "sam", name: "sam", slug: "sam", reportsTo: "ceo" },
  { id: "winston", name: "winston", slug: "winston", reportsTo: "ceo" },
];

// Two CEO roots: sam and winston.
const twoRoots: TeamBuilderRole[] = [
  { id: "sam", name: "sam", slug: "sam", reportsTo: null },
  { id: "winston", name: "winston", slug: "winston", reportsTo: null },
  { id: "ada", name: "ada", slug: "ada", reportsTo: "sam" },
];

// A process stage naming a role that is not in the team.
const badProcess: TeamBuilderRole[] = [
  { id: "ceo", name: "CEO", slug: "ceo", reportsTo: null },
  {
    id: "qa-lead",
    name: "qa-lead",
    slug: "qa-lead",
    reportsTo: "ceo",
    process: [{ stage: "test", roleRef: "ghost" }],
  },
];

describe("SaveGate", () => {
  it("enables Save and fires onSave when every admission rule passes", () => {
    const onSave = vi.fn();
    render(
      <SaveGate
        roles={validTeam}
        onClose={vi.fn()}
        onSave={onSave}
        onFix={vi.fn()}
      />,
    );
    const save = screen.getByRole("button", {
      name: "Save team",
    }) as HTMLButtonElement;
    expect(save.disabled).toBe(false);
    fireEvent.click(save);
    expect(onSave).toHaveBeenCalledTimes(1);
  });

  it("disables Save on violations and lists offending role names", () => {
    render(
      <SaveGate
        roles={twoRoots}
        onClose={vi.fn()}
        onSave={vi.fn()}
        onFix={vi.fn()}
      />,
    );
    const save = screen.getByRole("button", {
      name: "Save team",
    }) as HTMLButtonElement;
    expect(save.disabled).toBe(true);
    expect(
      screen.getByText(
        "2 roles have no manager; exactly one CEO root is allowed.",
      ),
    ).toBeDefined();
    expect(screen.getByText("sam")).toBeDefined();
    expect(screen.getByText("winston")).toBeDefined();
  });

  it("lists unresolved process stage owners and jumps Fix to the Processes tab", () => {
    const onFix = vi.fn();
    render(
      <SaveGate
        roles={badProcess}
        onClose={vi.fn()}
        onSave={vi.fn()}
        onFix={onFix}
      />,
    );
    expect(
      screen.getByText(
        "1 role(s) own process stages referencing unknown roles.",
      ),
    ).toBeDefined();
    expect(screen.getByText("qa-lead")).toBeDefined();
    fireEvent.click(screen.getByRole("button", { name: "Fix →" }));
    expect(onFix).toHaveBeenCalledWith("qa-lead", "processes");
  });

  it("fires the Fix callback for hierarchy offenders", () => {
    const onFix = vi.fn();
    render(
      <SaveGate
        roles={twoRoots}
        onClose={vi.fn()}
        onSave={vi.fn()}
        onFix={onFix}
      />,
    );
    const fixButtons = screen.getAllByRole("button", { name: "Fix →" });
    fireEvent.click(fixButtons[0]!);
    expect(onFix).toHaveBeenCalledWith(expect.any(String), "hierarchy");
  });

  it("closes on Cancel", () => {
    const onClose = vi.fn();
    render(
      <SaveGate
        roles={validTeam}
        onClose={onClose}
        onSave={vi.fn()}
        onFix={vi.fn()}
      />,
    );
    fireEvent.click(screen.getByRole("button", { name: "Cancel" }));
    expect(onClose).toHaveBeenCalledTimes(1);
  });

  it("closes on Escape from the dialog", () => {
    const onClose = vi.fn();
    render(
      <SaveGate
        roles={validTeam}
        onClose={onClose}
        onSave={vi.fn()}
        onFix={vi.fn()}
      />,
    );
    fireEvent.keyDown(screen.getByRole("dialog"), { key: "Escape" });
    expect(onClose).toHaveBeenCalledTimes(1);
  });
});
