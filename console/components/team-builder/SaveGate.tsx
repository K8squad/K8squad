"use client";

// components/team-builder/SaveGate.tsx — the pre-submit Save gate (ISI-8027
// slice C / ISI-8037). A modal checklist of the 3 admission rules, rendered
// from the shared engine's invariants (deriveTeamBuilderState — the rules are
// NOT re-implemented here). All green = Save enabled; any failure lists the
// offending role NAMES with a Fix -> jump (tab switch + node focus callback).
// A11y: icon + text + color, keyboard-focusable controls, Esc closes.
// Inline layout styles keep the gate usable until the shared globals.css
// commit (slice B owns the pending stylesheet edits on this branch).

import { useEffect, useRef } from "react";

import {
  deriveTeamBuilderState,
  type InvariantId,
  type ServerRuleId,
  type TeamBuilderRole,
} from "@/lib/team-builder";

/** The panel a Fix -> jump lands on, per rule. */
export type SaveGateFixTab = "hierarchy" | "processes";

export interface SaveGateProps {
  roles: TeamBuilderRole[];
  onClose: () => void;
  /** Fires only when every rule passes (the gate owns the disabled state). */
  onSave: () => void;
  /** Jump to the offending node: switch tab + focus it. */
  onFix: (roleId: string, tab: SaveGateFixTab) => void;
}

const FIX_TAB_BY_INVARIANT: Record<InvariantId, SaveGateFixTab> = {
  "single-ceo-root": "hierarchy",
  "acyclic-resolves-to-ceo": "hierarchy",
  "process-roles-resolve": "processes",
};

/**
 * The server-only failure cases (validator_orgchart.go) mapped to the tab a
 * Fix -> jump lands on — the extension of FIX_TAB_BY_INVARIANT for the rules
 * the client gate cannot see (ISI-8075, redlines ISI-8073 Rev 2). The banner
 * parses the server's own rejection; it never re-implements the rules.
 */
export const FIX_TAB_BY_SERVER_RULE: Record<ServerRuleId, SaveGateFixTab> = {
  "edge-not-on-team": "hierarchy",
  "single-root": "hierarchy",
  acyclic: "hierarchy",
  "process-roles-in-team": "processes",
  "delegation-cycle": "processes",
  "flat-team-no-root": "hierarchy",
  unknown: "hierarchy",
};

export function SaveGate({ roles, onClose, onSave, onFix }: SaveGateProps) {
  const dialogRef = useRef<HTMLDivElement>(null);
  // The engine owns the rules; the gate only renders them.
  const state = deriveTeamBuilderState(roles);
  const nameOf = (id: string): string =>
    state.roles.find((role) => role.id === id)?.name ?? id;

  useEffect(() => {
    // Focus the dialog itself so keyboard users land inside the gate.
    dialogRef.current?.focus();
  }, []);

  return (
    <div
      className="team-builder__gate-backdrop"
      style={{
        position: "fixed",
        inset: 0,
        background: "rgba(0,0,0,0.5)",
        display: "flex",
        alignItems: "center",
        justifyContent: "center",
        zIndex: 50,
      }}
      onClick={onClose}
    >
      <div
        ref={dialogRef}
        role="dialog"
        aria-modal="true"
        aria-labelledby="team-builder-gate-title"
        id="team-builder-save-gate"
        tabIndex={-1}
        className={
          "team-builder__gate" +
          (state.valid
            ? " team-builder__gate--valid"
            : " team-builder__gate--invalid")
        }
        style={{
          background: "var(--background, #fff)",
          color: "var(--foreground, #111)",
          borderRadius: 8,
          padding: 24,
          maxWidth: 560,
          width: "min(560px, 92vw)",
          maxHeight: "80vh",
          overflow: "auto",
        }}
        onClick={(event) => event.stopPropagation()}
        onKeyDown={(event) => {
          if (event.key === "Escape") {
            event.stopPropagation();
            onClose();
          }
        }}
      >
        <h2 id="team-builder-gate-title">Save team</h2>
        <p>Admission rules checked before the team can be saved:</p>
        <ul style={{ listStyle: "none", padding: 0, margin: 0 }}>
          {state.invariants.map((invariant) => (
            <li
              key={invariant.id}
              className={
                "team-builder__gate-rule " +
                (invariant.ok
                  ? "team-builder__gate-rule--ok"
                  : "team-builder__gate-rule--fail")
              }
              style={{
                display: "flex",
                gap: 8,
                alignItems: "flex-start",
                margin: "8px 0",
              }}
            >
              <span aria-hidden="true" style={{ fontWeight: 700 }}>
                {invariant.ok ? "✓" : "✗"}
              </span>
              <span>
                <span style={{ fontWeight: 700 }}>
                  {invariant.ok ? "Pass" : "Fail"}:
                </span>{" "}
                {invariant.message}
                {!invariant.ok && invariant.offenders.length > 0 && (
                  <ul
                    style={{
                      listStyle: "none",
                      padding: 0,
                      margin: "4px 0 0 0",
                    }}
                  >
                    {invariant.offenders.map((offenderId) => (
                      <li key={offenderId} style={{ margin: "2px 0" }}>
                        <span className="team-builder__gate-offender">
                          {nameOf(offenderId)}
                        </span>{" "}
                        <button
                          type="button"
                          className="team-builder__gate-fix"
                          onClick={() =>
                            onFix(
                              offenderId,
                              FIX_TAB_BY_INVARIANT[invariant.id],
                            )
                          }
                        >
                          Fix →
                        </button>
                      </li>
                    ))}
                  </ul>
                )}
              </span>
            </li>
          ))}
        </ul>
        <div style={{ display: "flex", gap: 8, justifyContent: "flex-end" }}>
          <button type="button" onClick={onClose}>
            Cancel
          </button>
          <button
            type="button"
            className="team-builder__gate-save"
            disabled={!state.valid}
            aria-disabled={!state.valid}
            onClick={onSave}
          >
            Save team
          </button>
        </div>
      </div>
    </div>
  );
}
