"use client";

// components/agents/roster/AddAgentMenu.tsx — the "+ Add agent" popover for the
// Agents tab (ISI-8147, Phase 4; mocks ISI-8142 frame 06).
//
// Decision A4 (confirmed in-build): the ＋ offers BOTH affordances, each landing
// in the Unassigned agents tray:
//   • Create new  — one field (a name; runtime/credential default server-side);
//                   creates a not-yet-placed agent against the UNASSIGNED
//                   sentinel role so it drops into the tray.
//   • Pick existing — select a role-less fleet agent already in the tray and
//                   jump to it (open its detail) to assign a role.
//
// The menu is presentational + local form state: it validates the name through
// the pure validateNewAgentName, reports create/pick intents UP, and renders the
// honest ladder (creating… / error). The shell owns the POST and the reload.

import { useEffect, useMemo, useRef, useState } from "react";

import {
  validateNewAgentName,
  type NewAgentDraft,
} from "@/lib/agents/addAgent";
import type { Roster, RosterAgent } from "@/lib/agents/roster";

/** In-flight/error state for a create, lifted from the shell. */
export interface AddAgentWriteState {
  phase: "creating" | "error";
  message?: string;
}

export interface AddAgentMenuProps {
  roster: Roster;
  /** The role-less fleet agents (tray occupants) offered by the "pick" path. */
  roleLessAgents: RosterAgent[];
  /** Create a not-yet-placed agent; the shell POSTs + reloads. */
  onCreate: (draft: NewAgentDraft) => void;
  /** Jump to an existing role-less agent (opens its detail to assign a role). */
  onPickExisting: (agentId: string) => void;
  /** Close the popover. */
  onClose: () => void;
  /** Live create state, when any. */
  write?: AddAgentWriteState;
}

export function AddAgentMenu({
  roster,
  roleLessAgents,
  onCreate,
  onPickExisting,
  onClose,
  write,
}: AddAgentMenuProps) {
  const [name, setName] = useState("");
  // Validate only once the user has typed, so the field does not open red.
  const nameError = useMemo(
    () => (name.trim() ? validateNewAgentName(roster, name) : null),
    [roster, name],
  );
  const creating = write?.phase === "creating";
  const canCreate = name.trim().length > 0 && nameError == null && !creating;

  // Clear the field once a create completes (write went creating → clear) so
  // the tray's fresh row is the feedback and a re-submit cannot 409 on the old
  // name. A create that errors keeps the input for a retry.
  const wasCreating = useRef(false);
  useEffect(() => {
    if (write?.phase === "creating") wasCreating.current = true;
    else if (wasCreating.current && write == null) {
      wasCreating.current = false;
      setName("");
    } else if (write?.phase === "error") {
      wasCreating.current = false;
    }
  }, [write]);

  const submit = () => {
    if (!canCreate) return;
    onCreate({ name: name.trim() });
  };

  return (
    <div
      className="add-agent-menu"
      role="dialog"
      aria-label="Add an agent to the Unassigned tray"
    >
      <p className="add-agent-menu__lead">
        A new agent waits in the <strong>Unassigned</strong> tray until you give
        it a role — then it attaches to the hierarchy.
      </p>

      {/* ── Create new ─────────────────────────────────────────────── */}
      <section className="add-agent-menu__section">
        <h3 className="add-agent-menu__head">Create a new agent</h3>
        <label className="add-agent-menu__field">
          <span className="add-agent-menu__field-label">Name</span>
          <input
            type="text"
            className="add-agent-menu__input"
            value={name}
            placeholder="e.g. newton"
            autoFocus
            disabled={creating}
            aria-invalid={nameError != null}
            aria-describedby={nameError ? "add-agent-name-error" : undefined}
            onChange={(e) => setName(e.target.value)}
            onKeyDown={(e) => {
              if (e.key === "Enter") submit();
            }}
          />
        </label>
        {nameError && (
          <p
            id="add-agent-name-error"
            className="add-agent-menu__error"
            role="alert"
          >
            {nameError}
          </p>
        )}
        <div className="add-agent-menu__actions">
          <button
            type="button"
            className="add-agent-menu__create"
            disabled={!canCreate}
            onClick={submit}
          >
            {creating ? "Creating…" : "Create unassigned agent"}
          </button>
        </div>
        {write?.phase === "error" && (
          <p className="add-agent-menu__error" role="alert">
            {write.message ?? "Create failed — nothing was written."}
          </p>
        )}
      </section>

      {/* ── Pick an existing role-less agent (A4) ──────────────────── */}
      <section className="add-agent-menu__section">
        <h3 className="add-agent-menu__head">Or pick a role-less agent</h3>
        {roleLessAgents.length ? (
          <ul className="add-agent-menu__list">
            {roleLessAgents.map((a) => (
              <li key={a.id}>
                <button
                  type="button"
                  className="add-agent-menu__pick"
                  onClick={() => {
                    onPickExisting(a.id);
                    onClose();
                  }}
                >
                  {a.name}
                  <span className="add-agent-menu__pick-hint">
                    {a.role ? `· ${a.role} (not in this team)` : "· no role"}
                  </span>
                </button>
              </li>
            ))}
          </ul>
        ) : (
          <p className="add-agent-menu__empty muted">
            No role-less agents in this scope yet.
          </p>
        )}
      </section>

      <div className="add-agent-menu__footer">
        <button
          type="button"
          className="add-agent-menu__close"
          onClick={onClose}
        >
          Close
        </button>
      </div>
    </div>
  );
}
