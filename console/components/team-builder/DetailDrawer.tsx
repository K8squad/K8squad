"use client";

// components/team-builder/DetailDrawer.tsx — a generic right-side overlay
// drawer (ISI-8139; approved design ISI-8126 Rev 2.3). No generic Drawer/Sheet
// existed in the console, so this adapts the `role="dialog" aria-modal` markup
// from tickets/CreateTicketSheet.tsx into a reusable, content-agnostic shell:
// scrim + right-side panel, Esc / ✕ to close, a focus trap, focus restored to
// the trigger on close, and a responsive full-width collapse on narrow
// viewports (CSS, globals.css `ksq-drawer`).
//
// It renders NOTHING when closed so the shell can mount it once and drive it by
// a single lifted `selection`. The caller owns what goes inside — the Team
// Builder hosts the surviving NodeDetail pane here for both role and agent
// selections (one detail surface, superseding the inline Agents two-pane).

import { useEffect, useId, useRef, type ReactNode } from "react";

export interface DetailDrawerProps {
  /** Closed renders nothing; open mounts the scrim + panel and traps focus. */
  open: boolean;
  /** Esc, the ✕, and a scrim click all call this. */
  onClose: () => void;
  /** Accessible name for the dialog (the selected node's name). */
  title: string;
  children: ReactNode;
}

/** Everything focusable inside the panel — the trap's wrap boundaries. */
const FOCUSABLE =
  'a[href], button:not([disabled]), textarea:not([disabled]), input:not([disabled]), select:not([disabled]), [tabindex]:not([tabindex="-1"])';

export function DetailDrawer({
  open,
  onClose,
  title,
  children,
}: DetailDrawerProps) {
  const panelRef = useRef<HTMLDivElement>(null);
  // The element focused when the drawer opened — focus returns here on close
  // so a keyboard user lands back on the role card / agent row they clicked.
  const returnFocusRef = useRef<HTMLElement | null>(null);
  const titleId = useId();

  useEffect(() => {
    if (!open) return;
    returnFocusRef.current = document.activeElement as HTMLElement | null;
    // Focus the panel so Tab stays inside and Esc is heard immediately.
    const panel = panelRef.current;
    const first = panel?.querySelector<HTMLElement>(FOCUSABLE);
    (first ?? panel)?.focus();

    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === "Escape") {
        e.preventDefault();
        onClose();
        return;
      }
      if (e.key !== "Tab" || panel == null) return;
      // Focus trap: wrap Tab / Shift+Tab at the panel's focusable boundaries.
      const focusables = Array.from(
        panel.querySelectorAll<HTMLElement>(FOCUSABLE),
      ).filter((el) => el.offsetParent !== null || el === panel);
      if (focusables.length === 0) {
        e.preventDefault();
        panel.focus();
        return;
      }
      const firstEl = focusables[0]!;
      const lastEl = focusables[focusables.length - 1]!;
      const activeEl = document.activeElement;
      if (e.shiftKey && (activeEl === firstEl || activeEl === panel)) {
        e.preventDefault();
        lastEl.focus();
      } else if (!e.shiftKey && activeEl === lastEl) {
        e.preventDefault();
        firstEl.focus();
      }
    };

    window.addEventListener("keydown", onKeyDown);
    return () => {
      window.removeEventListener("keydown", onKeyDown);
      // Restore focus to the trigger when the drawer closes/unmounts.
      returnFocusRef.current?.focus();
    };
  }, [open, onClose]);

  if (!open) return null;

  return (
    <div
      className="ksq-drawer-scrim"
      data-testid="detail-drawer-scrim"
      onClick={onClose}
    >
      <div
        ref={panelRef}
        className="ksq-drawer"
        role="dialog"
        aria-modal="true"
        aria-label={title}
        aria-labelledby={titleId}
        data-testid="detail-drawer"
        tabIndex={-1}
        // Clicks inside the panel must not fall through to the scrim's close.
        onClick={(e) => e.stopPropagation()}
      >
        <header className="ksq-drawer__head">
          <h2 id={titleId} className="ksq-drawer__title">
            {title}
          </h2>
          <button
            type="button"
            className="ksq-drawer__close"
            aria-label="Close detail drawer"
            data-testid="detail-drawer-close"
            onClick={onClose}
          >
            ×
          </button>
        </header>
        <div className="ksq-drawer__body">{children}</div>
      </div>
    </div>
  );
}

export default DetailDrawer;
