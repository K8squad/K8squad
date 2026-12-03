"use client";

// lib/tickets/useRunPresence.ts — ISI-8155 (ISI-8105 ticket-surface residual).
//
// The ticket-surface composer's ambient-run gate. ISI-7905 keyed the lock off
// the thread read model alone (a running lane + a linked RunID), which latches
// forever when the read model is wedged: settle DELIBERATELY leaves a succeeded
// ticket in_progress awaiting the human's move to done, so a terminal run
// linked to an in_progress lane disables the composer with nothing live —
// "comments disabled for no reason" (ISI-8105, ticket surface), unrecoverable
// from the console while the kill verb's reconcile was also missing.
//
// This is the same presence-confirmed / fail-open treatment the discussion
// surface's #1118 fix applied (lib/discussion/working.ts): the lock counts
// ONLY while a run for this work item is CONFIRMED live in the same
// `GET /api/runs` discovery feed useActiveRunDiscovery already polls. A feed
// that is absent, unreachable, or shows only terminal runs reads as
// NOT locked — the composer stays usable, and the run-active notice + KillRun
// interrupt show only while a run genuinely executes.

import { useEffect, useRef, useState } from "react";

/** The subset of a `GET /api/runs` row this gate reads (apiserver RunListItem). */
interface RunListRow {
  id?: string;
  phase?: string;
  workItemRef?: string;
}

/**
 * Terminal run phases — the SAME set components/KillRun treats as
 * nothing-left-to-kill. Everything else (Pending, Claiming, Running, the
 * queue-wait states) still holds — or is about to hold — the work item, so it
 * counts as live for the gate: conservative while a run is genuinely queued or
 * executing, honest the moment every run for the ticket is terminal.
 */
const TERMINAL_PHASES: ReadonlySet<string> = new Set([
  "Succeeded",
  "Failed",
  "Cancelled",
]);

/**
 * True when the feed shows a non-terminal run holding this work item. Pure —
 * the gating rule is unit-testable without a network. An absent/empty feed or
 * an unknown row shape is "not live" (fail open), never "unknown": the read
 * model alone must never latch the lock (the ISI-8105 wedge class).
 */
export function hasLiveRun(rows: RunListRow[], workItemId: string): boolean {
  if (!workItemId || !Array.isArray(rows)) return false;
  for (const r of rows) {
    if (r.workItemRef !== workItemId) continue;
    if (!r.phase || TERMINAL_PHASES.has(r.phase)) continue;
    return true;
  }
  return false;
}

/**
 * Presence-confirmed ambient-run gate for the ticket composer (ISI-8155).
 * Polls `GET /api/runs` while `armed` is true (the read model believes a run
 * may hold the ticket: a running lane + a linked RunID) and reports whether a
 * run is CONFIRMED live:
 *
 *   - true  — the feed shows a non-terminal run for this work item;
 *   - false — every run for the work item is terminal, the feed is empty, or
 *             the feed is unreachable (fail open: the composer stays usable —
 *             the #1117 comment queue plus the composer's optimistic 10s
 *             window already handle a comment posted into a run that starts
 *             after the poll).
 *
 * The poll stops the moment `armed` goes false (no linked run, or the lane is
 * no longer a running one) — the gate is a bridge over read-model lag, not a
 * heartbeat. Backgrounded tabs skip the fetch (same discipline as
 * useActiveRunDiscovery) so an idle loop is a bare setTimeout, not network.
 */
export function useRunPresence(workItemId: string, armed: boolean): boolean {
  const [live, setLive] = useState(false);
  const armedRef = useRef(armed);
  armedRef.current = armed;

  useEffect(() => {
    if (!workItemId || !armed) {
      setLive(false);
      return;
    }
    if (typeof window === "undefined") return;
    let cancelled = false;
    let timer: ReturnType<typeof setTimeout> | null = null;

    const schedule = () => {
      if (cancelled) return;
      timer = setTimeout(tick, RUN_PRESENCE_POLL_MS);
    };
    const tick = async () => {
      if (
        typeof document !== "undefined" &&
        document.visibilityState === "hidden"
      ) {
        schedule();
        return;
      }
      try {
        const res = await fetch("/api/runs", {
          headers: { accept: "application/json" },
          cache: "no-store",
        });
        // An unreachable feed fails OPEN: the read model alone must never
        // latch the run lock (the ISI-8105 ticket-surface wedge).
        if (res.ok) {
          const body = (await res.json()) as unknown;
          const rows = Array.isArray(body) ? (body as RunListRow[]) : [];
          if (!cancelled && armedRef.current)
            setLive(hasLiveRun(rows, workItemId));
        } else if (!cancelled && armedRef.current) {
          setLive(false);
        }
      } catch {
        if (!cancelled && armedRef.current) setLive(false);
      }
      schedule();
    };

    void tick();
    return () => {
      cancelled = true;
      if (timer) clearTimeout(timer);
    };
  }, [workItemId, armed]);

  return live;
}

/** Poll cadence — the same 5s the idle-gap discovery poll uses. */
export const RUN_PRESENCE_POLL_MS = 5_000;
