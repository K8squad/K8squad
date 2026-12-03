import { describe, expect, it, vi } from "vitest";
import { fireEvent, render, screen } from "@testing-library/react";
import { DetailDrawer } from "@/components/team-builder/DetailDrawer";

describe("DetailDrawer (ISI-8139)", () => {
  it("renders nothing when closed", () => {
    render(
      <DetailDrawer open={false} onClose={() => {}} title="CEO">
        <p>body</p>
      </DetailDrawer>,
    );
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(screen.queryByText("body")).toBeNull();
  });

  it("renders a modal dialog with the title and body when open", () => {
    render(
      <DetailDrawer open onClose={() => {}} title="Backend Dev">
        <p>detail body</p>
      </DetailDrawer>,
    );
    const dialog = screen.getByRole("dialog");
    expect(dialog.getAttribute("aria-modal")).toBe("true");
    expect(screen.getByRole("heading", { name: "Backend Dev" })).toBeDefined();
    expect(screen.getByText("detail body")).toBeDefined();
  });

  it("closes on the ✕ button", () => {
    const onClose = vi.fn();
    render(
      <DetailDrawer open onClose={onClose} title="CEO">
        <p>body</p>
      </DetailDrawer>,
    );
    fireEvent.click(screen.getByTestId("detail-drawer-close"));
    expect(onClose).toHaveBeenCalledTimes(1);
  });

  it("closes on a scrim click but not on a body click", () => {
    const onClose = vi.fn();
    render(
      <DetailDrawer open onClose={onClose} title="CEO">
        <button type="button">inside</button>
      </DetailDrawer>,
    );
    // A click that originates inside the panel must not fall through.
    fireEvent.click(screen.getByRole("button", { name: "inside" }));
    expect(onClose).not.toHaveBeenCalled();
    fireEvent.click(screen.getByTestId("detail-drawer-scrim"));
    expect(onClose).toHaveBeenCalledTimes(1);
  });

  it("closes on Escape", () => {
    const onClose = vi.fn();
    render(
      <DetailDrawer open onClose={onClose} title="CEO">
        <p>body</p>
      </DetailDrawer>,
    );
    fireEvent.keyDown(window, { key: "Escape" });
    expect(onClose).toHaveBeenCalledTimes(1);
  });

  it("moves focus into the panel on open (focus trap entry)", () => {
    render(
      <DetailDrawer open onClose={() => {}} title="CEO">
        <p>body</p>
      </DetailDrawer>,
    );
    // The first focusable (the ✕) receives focus so Tab stays trapped.
    expect(document.activeElement).toBe(
      screen.getByTestId("detail-drawer-close"),
    );
  });
});
