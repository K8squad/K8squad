"use client";

// components/tickets/TicketDetail.tsx — the ticket-detail screen.
//
// ISI-4447 (S1 of the ISI-4433 redesign) re-lays-out the original flat ISI-4399
// screen into the board's prescribed shape: a two-column page with the
// **Properties rail pinned right**, a Header+Description card at the top of the
// main column, and a dedicated **Sub-tickets status** card (progress bar + done /
// in-progress / todo tiles + Add sub-ticket) in the rail. Frame 01 of
// NAS ksquad/docs/bmad/ux/isi-4433-ticket-detail-redesign/ is the layout contract.
//
// Everything here is still a REPROJECTION of the two reads the console already
// owns (no new backend) — the redesign moves pieces, it does not invent data:
//   • GET /api/work-items/{id}  → the thread (comments + status history + change
//     refs + holder/run), via fetchWorkItemThread.
//   • GET /api/projects/{id}/work-items?parentId={id} → the sub-ticket rows, for
//     both the rail status roll-up and the main-column list.
// Each read is its own async boundary so a slow/absent children read never blanks
// the ticket body (per-panel isolation).
//
// HONEST FIELDS (FR-I3): the M1.5 read models expose title / description / state /
// blocked-reason / holder / run for a ticket — they do NOT carry priority,
// work-mode, parent or labels yet. Those Properties rows render an explicit "—"
// rather than a fabricated value; they light up automatically when the read model
// grows the columns. The dependency-tree (S2) and agent-run→comment renderer (S3)
// mount into the marked regions of the main column as their child tickets land; S1
// ships their honest interim surfaces. The human comment composer (ISI-4454) is now
// LIVE — it posts to POST /api/work-items/{id}/comments (ISI-4406) for contributor+
// callers and keeps the honest "not wired here" gap when that endpoint is absent.

import { useCallback, useEffect, useMemo, useRef, useState } from "react";
// The detail route (`/projects/[id]/issues/[workItemId]`) mounts this component
// directly — TicketsScreen (the list/kanban) is NOT in its module graph, so its
// `import "./tickets.css"` never reaches this route. Without this import the
// redesign's layout classes (`ksq-ticket-detail__grid`, `ksq-runcomment`,
// `ksq-proplist`, `ksq-count-tile`, …) are undefined on a hard refresh / direct
// load, and the page collapses to a flat, unstyled single column — the "old
// screen" the board reported (ISI-4503). tickets.css must be imported on every
// route that renders a ticket surface, not just the list. (CSS side-effect
// imports dedupe, so importing it here and in TicketsScreen is safe.)
import "./tickets.css";
import {
  ApiError,
  agentOptionLabel,
  dispatchWorkItem,
  fetchViewerRole,
  listSquadAgents,
  listWorkItems,
  patchWorkItemState,
  type AgentOption,
} from "@/lib/tickets/api";
import {
  buildActivity,
  fetchWorkItemThread,
  mergeLiveThinking,
  postWorkItemComment,
  subTicketProgress,
  subTicketStatus,
  type ActivityItem,
  type NormalizedThread,
  type PostedComment,
  type ThreadComment,
  type TicketReference,
} from "@/lib/tickets/thread";
import {
  buildRunComments,
  displayName,
  isRunningState,
  runCommentKey,
  type RunComment,
} from "@/lib/tickets/runComments";
import { KillRun } from "@/components/KillRun";
import { buildFeed } from "@/lib/tickets/feedView";
import {
  ActivityGroupChip,
  FeedModeToggle,
  RunStreamPanel,
  SystemNoticeCard,
  useFeedMode,
} from "./FeedTreatments";
import { runHref } from "@/lib/discussion/provenance";
import {
  parseProgressEnvelope,
  envelopeSnippet,
  type ProgressSegment,
} from "@/lib/tickets/progressEnvelope";
import {
  fetchRunActivity,
  groupActivityByRun,
  activityEventCount,
  type RunActivityGroup,
} from "@/lib/tickets/activity";
import { MentionPopover } from "@/components/discussion/MentionPopover";
import { Markdown } from "@/components/markdown/Markdown";
import {
  MarkdownEditor,
  type MarkdownEditorMode,
} from "@/components/markdown/MarkdownEditor";
import {
  agentMentionSuggestions,
  resolveBodyMentions,
  triggerFragmentBefore,
  replaceTriggerFragment,
  type MentionTrigger,
} from "@/lib/mentions";
import { createDiscussionClient } from "@/lib/discussion/api";
import type { MentionSuggestion } from "@/lib/discussion/types";
import type { CSSProperties } from "react";
import {
  STATE_LABELS,
  type WorkItem,
  type WorkItemState,
} from "@/lib/tickets/types";
import { STATUS_META } from "@/lib/tickets/statusColor";
import { allowedTargets, workingPhaseOf } from "@/lib/tickets/transitions";
import { CreateTicketSheet } from "./CreateTicketSheet";
import { AssigneeChipView } from "./RailAssigneeChip";
import {
  useDispatchWatch,
  type DispatchWatch,
} from "@/lib/tickets/useDispatchWatch";
import {
  useTicketRunStream,
  ambientRunId,
} from "@/lib/tickets/useTicketRunStream";
import { useActiveRunDiscovery } from "@/lib/tickets/useActiveRunDiscovery";
import { useRunPresence } from "@/lib/tickets/useRunPresence";
import type { LiveThinkingRow } from "@/lib/tickets/thread";
import { DispatchPendingCard } from "./DispatchPendingCard";
import { TicketWorkingIndicator } from "./TicketWorkingIndicator";
import { ticketWorkingView } from "@/lib/tickets/working";
import { TicketProposals, type StructuringManager } from "./TicketProposals";
import { TicketDecisions } from "./TicketDecisions";
import {
  TicketNode,
  useTreeKeyboardNav,
  type TreeController,
} from "./SubTicketTree";

type ThreadState =
  | { kind: "loading" }
  | { kind: "not-available" } // 501 store-less / 404 existence-hiding
  | { kind: "error"; status: number }
  | { kind: "ready"; thread: NormalizedThread };

type ChildrenState =
  | { kind: "loading" }
  | { kind: "not-available" }
  | { kind: "error"; status: number }
  | { kind: "ready"; items: WorkItem[] };

function stateLabel(state: string): string {
  return STATE_LABELS[state as WorkItemState] ?? state;
}

function shortId(id: string): string {
  // The board renders a short mono id; the full id stays in the title attr.
  return id.length > 10 ? id.slice(0, 8) : id;
}

// ISI-4962 (S8 of ISI-4853): the sidebar "Agent run & trace" row shows the
// holding agent's display name + a short run id, deep-linked to the Run-detail
// route via the SAME Story-8.11 runHref helper the run-comment trace ribbon
// uses — a bare run UUID row is unnavigable for the board. The full run id
// stays in the title tooltip for debugging.
function AgentRunTraceItem({
  runId,
  agentName,
}: {
  runId: string;
  agentName: string;
}) {
  return (
    <a
      href={runHref(runId)}
      className="agent-run-trace-item"
      title={`Full run ID: ${runId}`}
    >
      <span className="agent-run-trace__agent">{agentName}</span>
      <span className="agent-run-trace__run">{shortId(runId)}</span>
    </a>
  );
}

function fmt(ts: string): string {
  const t = Date.parse(ts);
  return Number.isNaN(t) ? "just now" : new Date(t).toLocaleString();
}

function useThread(workItemId: string, reloadKey: number): ThreadState {
  const [state, setState] = useState<ThreadState>({ kind: "loading" });
  useEffect(() => {
    let alive = true;
    // A composer re-fetch (reloadKey bump) should reconcile in place, NOT blank
    // the whole thread back to a spinner — only the first load shows "loading".
    setState((prev) => (prev.kind === "ready" ? prev : { kind: "loading" }));
    fetchWorkItemThread(workItemId)
      .then((thread) => alive && setState({ kind: "ready", thread }))
      .catch((err: unknown) => {
        if (!alive) return;
        const status = err instanceof ApiError ? err.status : 0;
        setState(
          status === 501 || status === 404
            ? { kind: "not-available" }
            : { kind: "error", status },
        );
      });
    return () => {
      alive = false;
    };
  }, [workItemId, reloadKey]);
  return state;
}

function useChildren(
  projectId: string,
  parentId: string,
  reloadKey: number,
): ChildrenState {
  const [state, setState] = useState<ChildrenState>({ kind: "loading" });
  useEffect(() => {
    let alive = true;
    setState({ kind: "loading" });
    listWorkItems(projectId, { parentId })
      .then((items) => alive && setState({ kind: "ready", items }))
      .catch((err: unknown) => {
        if (!alive) return;
        const status = err instanceof ApiError ? err.status : 0;
        setState(
          status === 501 || status === 404
            ? { kind: "not-available" }
            : { kind: "error", status },
        );
      });
    return () => {
      alive = false;
    };
  }, [projectId, parentId, reloadKey]);
  return state;
}

// ISI-5312 (impl of ISI-5311): the UP-edge of the 8.17 hierarchy — the parent this
// ticket is a direct sub-ticket of, for the rail's "Parent" quick link. The M1.5
// thread read model (coord.TaskDetail) does NOT carry parent_id, so we resolve it
// FRONTEND-ONLY from the Project card list (BoardItem, which DOES carry parentId +
// title + state for every card — workitemread.go) rather than growing the backend:
// find this item's row → its parentId → that parent's row (for the honest title +
// status pill). No parent, an unresolvable parent (foreign/>500/non-board), or a
// failed read all degrade to "none" ⇒ the rail renders the honest em-dash, never a
// fabricated link (FR-I3). One extra GET per detail load, reusing listWorkItems.
type ParentState =
  { kind: "loading" } | { kind: "none" } | { kind: "ready"; parent: WorkItem };

function useParentLink(projectId: string, workItemId: string): ParentState {
  const [state, setState] = useState<ParentState>({ kind: "loading" });
  useEffect(() => {
    let alive = true;
    setState({ kind: "loading" });
    listWorkItems(projectId)
      .then((items) => {
        if (!alive) return;
        const self = items.find((i) => i.id === workItemId);
        const parentId = self?.parentId ?? null;
        if (!parentId) {
          setState({ kind: "none" });
          return;
        }
        const parent = items.find((i) => i.id === parentId);
        setState(parent ? { kind: "ready", parent } : { kind: "none" });
      })
      .catch(() => {
        // An honest em-dash beats a half-rendered link on a read error (FR-I3).
        if (alive) setState({ kind: "none" });
      });
    return () => {
      alive = false;
    };
  }, [projectId, workItemId]);
  return state;
}

function StatusChip({ state }: { state: string }) {
  return (
    <span className="ksq-chip ksq-chip--state" data-testid="detail-status">
      {stateLabel(state)}
    </span>
  );
}

/**
 * ISI-5312 (impl of ISI-5311): the rail "Parent" quick link — on a SUB-TICKET the
 * right panel links back up to the parent ticket, with the parent's status pill at a
 * glance. A root ticket (or an unresolvable parent) keeps today's honest em-dash
 * (FR-I3). The link + chip reuse the SAME affordances the sub-ticket rows draw, so
 * the two hierarchy directions read as one system.
 */
function ParentLink({
  state,
  issuesHref,
}: {
  state: ParentState;
  issuesHref: string;
}) {
  if (state.kind !== "ready") {
    return <span className="muted">—</span>;
  }
  const p = state.parent;
  return (
    <a
      className="ksq-rail-link ksq-rail-link--parent"
      data-testid="detail-parent-link"
      href={`${issuesHref}/${encodeURIComponent(p.id)}`}
      title={p.title}
    >
      <span className="ksq-rail-link__title">{p.title}</span>
      <StatusChip state={p.state} />
    </a>
  );
}

/**
 * Rail STATUS control (ISI-4495 board ask): the tap/keyboard equivalent of a
 * kanban drag, in the Properties rail. Contributor+ sees a guard-limited select
 * (the SAME allowedTargets adjacency the kanban honours — a disallowed jump is
 * never offered, mirroring the fail-closed no-drop cue); a viewer (or a state
 * with no legal target) sees the read-only chip. One move issues exactly one
 * PATCH /work-items/{id}/state {toState, fromState} — on 409/422 the thread
 * re-syncs to server truth (the same discipline the kanban transition keeps).
 */
function StatusControl({
  state,
  workItemId,
  canEdit,
  onMoved,
}: {
  state: string;
  workItemId: string;
  canEdit: boolean;
  onMoved: () => void;
}) {
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState<string | null>(null);
  const targets = canEdit ? allowedTargets(state) : [];

  if (targets.length === 0) {
    return <StatusChip state={state} />;
  }

  async function move(to: string) {
    if (busy || to === "") return;
    setBusy(true);
    setErr(null);
    try {
      await patchWorkItemState(workItemId, { toState: to, fromState: state });
      onMoved(); // re-fetch the thread — the header chip + history follow server truth
    } catch (e) {
      const code = e instanceof ApiError ? e.status : 0;
      setErr(
        code === 409
          ? "The ticket moved underneath you — re-synced from the server."
          : code === 422
            ? "That move isn't allowed from this lane."
            : code === 403
              ? "You don't have permission to move this ticket."
              : "Couldn't move the ticket. Try again.",
      );
      onMoved(); // a 409/422 leaves OUR projection stale — always re-sync
    } finally {
      setBusy(false);
    }
  }

  return (
    <div className="ksq-rail-control">
      <select
        data-testid="detail-status-select"
        aria-label="Change status"
        value=""
        disabled={busy}
        onChange={(e) => {
          const to = e.target.value;
          if (to) void move(to);
        }}
      >
        <option value="">{stateLabel(state)}…</option>
        {targets.map((s) => (
          <option key={s} value={s}>
            {STATUS_META[s].label}
          </option>
        ))}
      </select>
      {err && (
        <p
          className="ksq-composer__error"
          role="alert"
          data-testid="detail-status-error"
        >
          {err}
        </p>
      )}
    </div>
  );
}

/**
 * Rail ASSIGNEE control (ISI-4495 board ask, extended ISI-4567 §2.2, ISI-4809):
 * contributor+ gets the squad roster dropdown whose pick chains POST
 * /work-items/{id}/dispatch {agentId} — the ADR-0022 "assign == start" verb that
 * stamps requested_agent (backlog also advances →todo so Intake mints the Run).
 *
 * The gate is LIVENESS, not lane (ADR-0022 §8, ISI-4808): the control is live
 * whenever there is NO run holder (`holder === ""`), mirroring the backend
 * re-dispatch guard exactly. So it shows on backlog/todo AND on parked working
 * phases / in_review / done / cancelled once the checkout is released — a
 * "Re-run with agent…" affordance for a past-first-run ticket. A LIVE-held
 * ticket (holder set) stays read-only with the Kill / re-dispatch hint.
 *
 * On the re-run lanes the value stays at the placeholder (not the past
 * requested_agent) so re-picking the SAME agent still fires a change — a re-run
 * with the same agent must NOT silently no-op (ISI-4809 §3). On backlog/todo the
 * select's VALUE reflects reality: the current requestedAgent shows as
 * "Requested: <name>", else the "Assign agent…" placeholder; an unclaimed todo
 * also surfaces "Requested: <agent> · dispatch pending" (§2.4).
 */
function AssigneeControl({
  state,
  holder,
  requestedAgent,
  workItemId,
  canEdit,
  onAssigned,
  dispatchWatch,
  onDispatched,
}: {
  state: string;
  holder: string;
  requestedAgent: string | null;
  workItemId: string;
  canEdit: boolean;
  onAssigned: () => void;
  // ISI-4882 (S4): the honest ladder from the parent's SINGLE useDispatchWatch — seeded only on a
  // real dispatch 200, so a passively-viewed ticket (requested agent stamped, nothing in flight)
  // reads null here and the chip stays on its static fallback. Never a second self-armed hook.
  dispatchWatch: DispatchWatch | null;
  // Seed the parent ladder when the dispatch originates from THIS rail select (not just the composer).
  onDispatched: (agent: string) => void;
}) {
  const [agents, setAgents] = useState<AgentOption[]>([]);
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState<string | null>(null);
  // Liveness gate (ADR-0022 §8): assignable exactly when nothing holds a live
  // run — the mirror of the backend re-dispatch guard. A re-run lane is any
  // assignable lane that already had a first run (i.e. not backlog/todo).
  const assignable = canEdit && holder === "";
  const isRerun = assignable && state !== "backlog" && state !== "todo";

  useEffect(() => {
    if (!assignable) return;
    let alive = true;
    void listSquadAgents().then((list) => {
      if (alive) setAgents(list);
    });
    return () => {
      alive = false;
    };
  }, [assignable]);

  if (!assignable) {
    return (
      <div data-testid="detail-holder">
        {holder ? (
          <>
            <code className="ksq-ticket-id">{holder}</code>
            <span className="ksq-field__hint muted">
              Agent changes use the Kill + re-dispatch flow.
            </span>
          </>
        ) : state === "todo" ? (
          requestedAgent ? (
            // ISI-4882 (S4): while the dispatch is in flight the chip tracks the honest ladder
            // (queued → picking up… → working… → finished); it falls back to today's static
            // "Requested: <agent> · dispatch pending" text whenever nothing is in flight.
            <AssigneeChipView
              agent={requestedAgent}
              watch={dispatchWatch}
              fallback={
                <span className="muted" data-testid="detail-requested">
                  Requested:{" "}
                  <code className="ksq-ticket-id">{requestedAgent}</code> ·
                  dispatch pending
                </span>
              }
            />
          ) : (
            <span className="muted">dispatch pending</span>
          )
        ) : (
          <span className="muted">unassigned</span>
        )}
      </div>
    );
  }

  async function assign(name: string) {
    if (busy || name === "") return;
    setBusy(true);
    setErr(null);
    try {
      await dispatchWorkItem(workItemId, name);
      onDispatched(name); // seed the honest ladder BEFORE the re-fetch (S4 mirror of the composer path)
      onAssigned(); // re-fetch — the requested_agent stamp (+ lane advance) follows
    } catch (e) {
      const code = e instanceof ApiError ? e.status : 0;
      setErr(
        assignErrorMessage(code, e instanceof ApiError ? e.body : undefined),
      );
      onAssigned(); // a 409 means the lane moved under us — re-sync
    } finally {
      setBusy(false);
    }
  }

  // On a re-run lane the value stays at the placeholder so re-selecting the same
  // past agent still emits a change (a same-agent re-run must not no-op). On
  // backlog/todo the value mirrors the pre-claim requested agent.
  const selectValue = isRerun ? "" : (requestedAgent ?? "");
  const placeholderLabel = isRerun ? "Re-run with agent…" : "Assign agent…";
  return (
    <div className="ksq-rail-control">
      <select
        data-testid="detail-assignee-select"
        aria-label={isRerun ? "Re-run with agent" : "Assign to agent"}
        value={selectValue}
        disabled={busy}
        onChange={(e) => {
          const name = e.target.value;
          // Re-run lanes drop the equal-name guard: the user often wants the
          // SAME agent again, so any pick dispatches (ISI-4809 §3).
          if (name && (isRerun || name !== requestedAgent)) void assign(name);
        }}
      >
        {(isRerun || !requestedAgent) && (
          <option value="">
            {agents.length > 0 ? placeholderLabel : "Loading squad…"}
          </option>
        )}
        {/* The requested name may predate this roster load (or have left the
            team) — keep a matching option so the select never silently shows
            a blank value for a ticket that HAS a requested agent. Off the
            re-run lanes only: there the value is the placeholder, not a name. */}
        {!isRerun &&
          requestedAgent &&
          !agents.some((a) => a.name === requestedAgent) && (
            <option value={requestedAgent}>Requested: {requestedAgent}</option>
          )}
        {agents.map((a) => (
          <option key={a.id} value={a.name}>
            {!isRerun && a.name === requestedAgent
              ? `Requested: ${agentOptionLabel(a)}`
              : agentOptionLabel(a)}
          </option>
        ))}
      </select>
      {state === "todo" && requestedAgent && (
        // ISI-4882 (S4): the pending hint becomes the live tri-state ladder chip once the dispatch is
        // in flight; the static "dispatch pending" hint is the clean fallback (zero new tokens).
        <AssigneeChipView
          agent={requestedAgent}
          watch={dispatchWatch}
          fallback={
            <span
              className="ksq-field__hint muted"
              data-testid="detail-requested-pending"
            >
              dispatch pending
            </span>
          }
        />
      )}
      <span className="ksq-field__hint muted">
        {isRerun
          ? "Re-running dispatches the agent to work this ticket again."
          : state === "todo"
            ? "Assignment applies before the agent starts."
            : "Assigning dispatches the agent to start this ticket."}
      </span>
      {err && (
        <p
          className="ksq-composer__error"
          role="alert"
          data-testid="detail-assignee-error"
        >
          {err}
        </p>
      )}
    </div>
  );
}

function ActivityRow({
  item,
  runMeta,
  projectId,
  liveSteps,
  streamRunId,
}: {
  item: ActivityItem;
  runMeta: Map<string, RunComment>;
  // The ticket's project slug — deep-links a comment's `#` ticket refs (ISI-5214).
  projectId: string;
  // ISI-7888: the live SSE thinking rows for the run the ticket surface is
  // already streaming, handed to the owning agent comment's streaming panel.
  liveSteps?: LiveThinkingRow[];
  // The run those live rows belong to (the self-dispatch ladder's run or the
  // ambient holding run) - only the bubble whose meta.runId matches mounts
  // the panel.
  streamRunId?: string;
}) {
  if (item.kind === "event" && item.event) {
    const e = item.event;
    return (
      <li
        className="ksq-activity ksq-activity--event"
        data-testid="activity-event"
      >
        <span className="ksq-activity__dot" aria-hidden="true" />
        <span className="muted">
          {e.principal ? displayName(e.principal) : "someone"} moved{" "}
          {stateLabel(e.fromState)} → {stateLabel(e.toState)}
        </span>
        <time className="ksq-ticket-id">{fmt(item.at)}</time>
      </li>
    );
  }
  if (item.kind === "change" && item.change) {
    const c = item.change;
    const isPr = c.kind === "pull_request";
    return (
      <li
        className="ksq-activity ksq-activity--change"
        data-testid="activity-change"
      >
        <span className="ksq-chip ksq-chip--prov">
          {isPr ? "PR" : "commit"}
        </span>
        {isPr ? (
          <a href={c.ref} target="_blank" rel="noopener noreferrer">
            {c.summary || c.ref}
          </a>
        ) : (
          <code className="ksq-ticket-id" title={c.ref}>
            {c.summary || shortId(c.ref)}
          </code>
        )}
        <span className="muted">· {displayName(c.author)}</span>
        <time className="ksq-ticket-id">{fmt(item.at)}</time>
      </li>
    );
  }
  // ISI-7101 (WS-4, two-tier comments) — the LIVE thinking tier: rows still
  // streaming off the per-run SSE bus render as the EPHEMERAL in-progress tier —
  // italic, muted, smaller (the same visual convention the thin status-event rows
  // own) — never as settled comment bubbles. On the run's terminal milestone the
  // reconciling thread reload materializes the durable rows and mergeLiveThinking
  // de-dupes these away, leaving the ONE clean summary comment as the settled
  // entry. A live row the ISI-7098 wire stamps 'deliverable' is the run's final
  // answer arriving live — it skips this branch and renders upright, because it
  // IS the clean comment, not thinking.
  if (
    item.kind === "comment" &&
    item.comment &&
    item.live &&
    item.liveTier !== "deliverable"
  ) {
    return (
      <li
        className="ksq-activity ksq-activity--live"
        data-testid="activity-live"
        data-live-tier={item.liveTier ?? "thinking"}
      >
        <span
          className="ksq-activity__dot ksq-activity__dot--live"
          aria-hidden="true"
        />
        <span className="muted ksq-activity__live-author">
          {displayName(item.comment.author)}
        </span>
        <span className="muted ksq-activity__live-body">
          {envelopeSnippet(parseProgressEnvelope(item.comment.body ?? ""))}
        </span>
        <time className="ksq-ticket-id">{fmt(item.at)}</time>
      </li>
    );
  }
  if (item.kind === "comment" && item.comment) {
    const meta = runMeta.get(
      runCommentKey(item.comment.author, item.at, item.comment.body),
    );
    return (
      <RunCommentCard
        item={item}
        meta={meta}
        projectId={projectId}
        liveSteps={
          streamRunId && meta?.runId === streamRunId ? liveSteps : undefined
        }
      />
    );
  }
  return null;
}

/**
 * ISI-5214 — render the structured ticket LINKS a comment carried (its `#`-picker
 * references) as chips beneath the body, deep-linked to the in-console ticket. This
 * is the ticket-page mirror of the discussion MessageItem reference chips (ISI-5168):
 * links are read straight off the wire (no render-time refetch); an absent/empty list
 * renders nothing, so a plain comment stays link-free.
 */
function TicketRefChips({
  references,
  projectId,
}: {
  references?: TicketReference[];
  projectId: string;
}) {
  if (!references || references.length === 0) return null;
  return (
    <ul className="ksq-message__refs" data-testid="comment-ticket-refs">
      {references.map((ref) => {
        const label = ref.title || `ticket ${shortId(ref.workItemId)}`;
        const href = `/projects/${encodeURIComponent(
          projectId,
        )}/issues/${encodeURIComponent(ref.workItemId)}`;
        return (
          <li key={ref.workItemId}>
            <a
              className="ksq-chip ksq-ticket-chip"
              data-testid="comment-ticket-ref"
              href={href}
              title={`Work item ${ref.workItemId}`}
            >
              {label}
              {ref.state ? (
                <span className="ksq-ticket-chip__state">{ref.state}</span>
              ) : null}
            </a>
          </li>
        );
      })}
    </ul>
  );
}

/**
 * ISI-5190 (S1) — structured render of one ProgressMirror comment body. The
 * operator writes a flat tagged string (`[run …][untrusted] …`,
 * `[run …][tool:read/result(ok)]`, `[run …][status] …`); we parse it and render
 * a clean narration bubble or a tool chip instead of leaking the wire literals.
 * A body we can't parse falls back to verbatim text (backward-compatible), so
 * human comments and any older/other producer are unaffected.
 */
function ProgressBody({ body }: { body: string }) {
  const seg = parseProgressEnvelope(body);
  return <ProgressSegmentView seg={seg} />;
}

function ProgressSegmentView({ seg }: { seg: ProgressSegment }) {
  if (seg.kind === "tool") {
    return <ToolChip seg={seg} />;
  }
  if (seg.kind === "status") {
    return (
      <p
        className="ksq-activity__body ksq-progress__status"
        data-testid="progress-status"
      >
        <span className="ksq-chip ksq-chip--state">{seg.state}</span>
        {seg.reason && <span className="muted">{seg.reason}</span>}
      </p>
    );
  }
  // narration + raw both render as a clean text bubble (no wire prefixes).
  // Agent narration is Markdown; render it richly (safe-by-default, no raw
  // HTML). Oversize/parse-degenerate input falls back to pre-wrap inside
  // <Markdown>, preserving the prior verbatim behaviour.
  return (
    <Markdown className="ksq-activity__body" testId="progress-narration">
      {seg.text}
    </Markdown>
  );
}

/** One tool step as a chip: friendly verb + ok/err status, with an expandable
 *  row for the summary the producer attached (S2 populates this further with the
 *  command/skill/server head). Bare `[tool:read/result(ok)]` rows (no summary)
 *  render as a single quiet chip — no expander, no noise. */
function ToolChip({
  seg,
}: {
  seg: Extract<ProgressSegment, { kind: "tool" }>;
}) {
  const [open, setOpen] = useState(false);
  const hasDetail = Boolean(seg.summary);
  return (
    <div
      className="ksq-toolchip"
      data-testid="progress-tool"
      data-phase={seg.phase}
    >
      <div className="ksq-toolchip__head">
        {hasDetail ? (
          <button
            type="button"
            className="ksq-toolchip__toggle"
            aria-expanded={open}
            data-testid="progress-tool-toggle"
            onClick={() => setOpen((v) => !v)}
          >
            <span className="ksq-toolchip__caret" aria-hidden="true">
              {open ? "▾" : "▸"}
            </span>
            <span className="ksq-toolchip__verb">{seg.verb}</span>
          </button>
        ) : (
          <span className="ksq-toolchip__verb ksq-toolchip__verb--static">
            {seg.verb}
          </span>
        )}
        {seg.done && seg.status ? (
          <span
            className="ksq-chip ksq-toolchip__status"
            data-status={seg.status}
            data-testid="progress-tool-status"
          >
            {seg.status}
          </span>
        ) : (
          !seg.done && (
            <span
              className="muted ksq-toolchip__running"
              data-testid="progress-tool-running"
            >
              …
            </span>
          )
        )}
      </div>
      {hasDetail && open && (
        <pre
          className="ksq-toolchip__detail"
          data-testid="progress-tool-detail"
        >
          {seg.summary}
        </pre>
      )}
    </div>
  );
}

/**
 * ISI-7095 (ISI-7088) — the two-phase comment UI's per-run "Activity (N events)"
 * expander. ISI-7094 moved the run sub-step firehose ([run …][tool]…[status]) OUT
 * of the default thread into a kind='progress' feed; this surfaces it WITHOUT
 * reburying the summary: one disclosure, COLLAPSED BY DEFAULT, that groups the
 * progress log per run (chronologically) and renders each row through the same
 * ProgressBody the thread used to inline.
 *
 * The feed is fetched once on mount so the header can show the honest "(N events)"
 * count; a ticket with no progress (count 0) renders nothing — no empty expander
 * on a human-only discussion thread (AC: "discussion threads unaffected"). A
 * store-less or older deployment answers 404/501 → the expander stays silent
 * rather than surfacing a scary error on what is a progressive-enhancement.
 */
function RunActivityLog({ workItemId }: { workItemId: string }) {
  const [open, setOpen] = useState(false);
  const [groups, setGroups] = useState<RunActivityGroup[]>([]);
  const [loaded, setLoaded] = useState(false);

  useEffect(() => {
    let alive = true;
    fetchRunActivity(workItemId)
      .then((progress) => {
        if (!alive) return;
        setGroups(groupActivityByRun(progress));
        setLoaded(true);
      })
      .catch(() => {
        // Progressive enhancement: a deployment without the …/activity route
        // (404/501) just shows no expander — the summary-first thread already
        // stands on its own.
        if (alive) setLoaded(true);
      });
    return () => {
      alive = false;
    };
  }, [workItemId]);

  const count = activityEventCount(groups);
  if (!loaded || count === 0) return null;

  return (
    <section className="ksq-activity-log" data-testid="run-activity-log">
      <button
        type="button"
        className="ksq-activity-log__toggle"
        data-testid="run-activity-toggle"
        aria-expanded={open}
        onClick={() => setOpen((v) => !v)}
      >
        <span className="ksq-activity-log__caret" aria-hidden="true">
          {open ? "▾" : "▸"}
        </span>
        Activity ({count} {count === 1 ? "event" : "events"})
      </button>
      {open && (
        <div className="ksq-activity-log__body" data-testid="run-activity-body">
          {groups.map((g) => (
            <div
              key={g.runId || "earlier"}
              className="ksq-activity-log__run"
              data-testid="run-activity-group"
              data-run-id={g.runId}
            >
              <h4 className="ksq-activity-log__run-head">
                <span className="ksq-activity-log__run-label">
                  {g.runId ? (
                    <>
                      run <code className="ksq-ticket-id">{g.label}</code>
                    </>
                  ) : (
                    "earlier activity"
                  )}
                </span>
                <span className="muted ksq-activity-log__run-count">
                  {g.events.length} {g.events.length === 1 ? "event" : "events"}
                </span>
              </h4>
              <ol className="ksq-activity-log__events">
                {g.events.map((e, i) => (
                  <li
                    key={`${g.runId}-${i}`}
                    className="ksq-activity-log__event"
                    data-testid="run-activity-event"
                  >
                    <time className="ksq-ticket-id ksq-activity-log__event-time">
                      {fmt(e.createdAt)}
                    </time>
                    <ProgressBody body={e.body ?? ""} />
                  </li>
                ))}
              </ol>
            </div>
          ))}
        </div>
      )}
    </section>
  );
}

/**
 * The S3 anatomy (ISI-4449 · ISI-4433 Frame 02-B): one agent run rendered as a
 * GitHub-style comment. Avatar on the spine, a header (name + agent/human pill +
 * mono timestamp), the run meta strip (run-id + a live status dot that pulses
 * while the run is in flight) when the run is honestly known, the comment body,
 * and a trace-ribbon footer ("View trace →"). Older runs collapse to one line;
 * the newest agent run + all human replies open. Every meta field comes from
 * `meta` (buildRunComments) — an absent field is omitted, never fabricated.
 */
function RunCommentCard({
  item,
  meta,
  projectId,
  liveSteps,
}: {
  item: ActivityItem;
  meta?: RunComment;
  // Deep-links this comment's `#` ticket references to the in-console ticket (ISI-5214).
  projectId: string;
  // ISI-7888: live SSE steps for THIS bubble's run - mounted as the collapsed
  // streaming bar under the body (the owning agent comment only).
  liveSteps?: LiveThinkingRow[];
}) {
  const comment = item.comment!;
  const author = displayName(comment.author);
  // Per-agent chat colour (ISI-4706): each distinct agent principal carries its
  // own hue — assigned by buildRunComments (agentHueMap) so agents in one thread
  // never collide — surfaced here as an inline `--ksq-author-hue`. CSS resolves
  // saturation + per-theme lightness from it (so every hue clears WCAG AA on both
  // canvases). Humans get no hue and fall back to the accent the data-role="user"
  // CSS already owns. Setting the var on the row cascades it to the bubble,
  // avatar ring and role chip.
  const hue = meta?.authorHue;
  const accentStyle =
    hue !== undefined
      ? ({ "--ksq-author-hue": String(hue) } as CSSProperties)
      : undefined;
  // ISI-5205 (S2 of ISI-5202): every agent run activity row renders EXPANDED BY
  // DEFAULT. The board reported "user has to click to see the agent's message" —
  // the old default hid older agent runs behind a click-to-expand button that
  // showed only an envelopeSnippet, so the clean narration + tool chips
  // (ProgressBody) were one click away. Now the newest run, older runs, AND human
  // replies all start open; the raw `[run…]/[tool:…]/[untrusted]` wire literals are
  // never surfaced (ProgressBody parses them). Older agent runs keep a *collapse*
  // affordance (the "−" toggle) so a long thread can still be tamed by hand — the
  // gate is gone, the option is not.
  const collapsible =
    item.authorKind === "agent" && !(meta?.isLatestAgent ?? false);
  const [open, setOpen] = useState(true);

  if (collapsible && !open) {
    return (
      <li
        className="ksq-activity ksq-activity--comment ksq-runcomment ksq-runcomment--collapsed"
        data-testid="activity-comment"
        data-role={item.authorKind}
        style={accentStyle}
      >
        <span
          className="ksq-runcomment__avatar"
          data-kind={item.authorKind}
          aria-hidden="true"
        >
          {meta?.avatar ?? "?"}
        </span>
        <button
          type="button"
          className="ksq-runcomment__summary"
          data-testid="runcomment-collapsed"
          aria-expanded="false"
          onClick={() => setOpen(true)}
        >
          <strong>{author}</strong>
          <span
            className="ksq-chip"
            data-role={item.authorKind}
            data-testid="activity-role"
          >
            {item.authorKind}
          </span>
          <span className="muted ksq-runcomment__snippet">
            {envelopeSnippet(parseProgressEnvelope(comment.body ?? ""))}
          </span>
          <time className="ksq-ticket-id ksq-runcomment__time">
            {fmt(item.at)}
          </time>
        </button>
      </li>
    );
  }

  // ISI-7095: a kind='summary' comment is the run's first-class recap (the
  // "what did the agent do / what is next" a new reader answers from alone). It
  // keeps the run-bubble anatomy but earns a distinct marker chip + data hook so
  // CSS can lift it above the chatter — it is NOT progress, and must never read
  // as one more log line.
  const isSummary = comment.kind === "summary";

  return (
    <li
      className="ksq-activity ksq-activity--comment ksq-runcomment"
      data-testid="activity-comment"
      data-role={item.authorKind}
      data-comment-kind={comment.kind ?? "human"}
      style={accentStyle}
    >
      <span
        className="ksq-runcomment__avatar"
        data-kind={item.authorKind}
        aria-hidden="true"
      >
        {meta?.avatar ?? "?"}
      </span>
      <div className="ksq-runcomment__bubble">
        <div className="ksq-activity__head ksq-runcomment__head">
          <strong>{author}</strong>
          <span
            className="ksq-chip"
            data-role={item.authorKind}
            data-testid="activity-role"
          >
            {item.authorKind}
          </span>
          {isSummary && (
            <span
              className="ksq-chip ksq-chip--summary"
              data-testid="activity-summary-chip"
              title="The run's structured recap — what it did and what is next"
            >
              summary
            </span>
          )}
          <time className="ksq-ticket-id ksq-runcomment__time">
            {fmt(item.at)}
          </time>
          {collapsible && (
            <button
              type="button"
              className="ksq-runcomment__collapse"
              aria-expanded="true"
              aria-label="Collapse run"
              onClick={() => setOpen(false)}
            >
              −
            </button>
          )}
        </div>

        {/* Run meta strip — only when the run is honestly known (current holding
            run on the newest agent bubble). Model is not carried by the read
            model, so it is omitted rather than faked (FR-I3). */}
        {meta?.runId && (
          <div className="ksq-runcomment__meta" data-testid="runcomment-meta">
            <span className="ksq-runcomment__runid">
              run <code className="ksq-ticket-id">{shortId(meta.runId)}</code>
            </span>
            <span
              className={`ksq-runcomment__dot${meta.running ? " ksq-runcomment__dot--live" : ""}`}
              data-testid="runcomment-status"
              data-live={meta.running ? "true" : "false"}
              title={meta.running ? "Run in progress" : "Run idle"}
              aria-label={meta.running ? "Run in progress" : "Run idle"}
            />
            {meta.running && (
              <span className="muted ksq-runcomment__status-label">
                running
              </span>
            )}
          </div>
        )}

        <ProgressBody body={comment.body ?? ""} />

        {/* ISI-7888 (design ISI-7861 para-4 #4): the streaming panel rides the
            OWNING agent comment - a collapsed bar ("Live: agent working... step
            N", pulse dot while in flight) expanding to the newest-first step
            list, hydrated from the ISI-7484 durable store (live rows
            in-session, GET /api/runs/{id}/events replay after - no second
            EventSource). */}
        {meta?.runId && (
          <RunStreamPanel
            runId={meta.runId}
            running={meta.running}
            liveSteps={liveSteps ?? []}
            agentName={author}
            scopeId={`run.${meta.runId}`}
          />
        )}

        {/* ISI-5214: the `#`-picker ticket LINKS this comment carried, read straight
            off the wire (no render-time refetch) and deep-linked to the in-console
            ticket — the ticket-page analogue of the discussion MessageItem chips. */}
        <TicketRefChips references={comment.references} projectId={projectId} />

        {/* Trace ribbon footer — the honest "View trace →" surface available
            today is the internal Run-detail deep-link (Story 8.11). The external
            Dynatrace link (ISI-4231 §4) stays deferred with the rail. */}
        {meta?.traceHref && (
          <a
            className="ksq-runcomment__trace"
            href={meta.traceHref}
            data-testid="runcomment-trace"
          >
            View trace →
          </a>
        )}
      </div>
    </li>
  );
}

/** Contributor+ may post to the thread; a viewer is read-only (mirrors the
 * TicketsScreen create gate — the apiserver is the real write wall). */
function canComment(role: string): boolean {
  return role !== "viewer";
}

/**
 * Pull the apiserver's machine-readable dispatch-conflict reason out of a 409 body
 * (ISI-5295). The body is `{error, reason}` JSON forwarded verbatim through the BFF;
 * a missing/legacy body (older apiserver, non-dispatch 409) yields "" so the caller
 * falls back to the generic re-sync copy. Best-effort — never throws.
 */
function dispatchConflictReason(body?: string): string {
  if (!body) return "";
  try {
    const parsed = JSON.parse(body) as { reason?: unknown };
    return typeof parsed.reason === "string" ? parsed.reason : "";
  } catch {
    return "";
  }
}

/**
 * Assign-half error copy (403/409/501/other) — ONE map shared by the rail
 * AssigneeControl and the composer's Comment-&-assign (ISI-4567 §2.3 "copy
 * mirrors the rail"), so the two surfaces can never drift apart.
 *
 * ISI-5295: a 409 is no longer a single vague "moved underneath you". The
 * apiserver tags the conflict with a reason so the copy tells the user WHAT
 * happened and WHAT to do next — a live run they must kill before re-running, vs a
 * stale projection that just re-synced, vs an undispatchable lane. `body` is the
 * ApiError body (the forwarded `{error, reason}` JSON); absent ⇒ generic 409 copy.
 */
function assignErrorMessage(code: number, body?: string): string {
  if (code === 403) return "That agent isn't a member of this project's team.";
  if (code === 501)
    return "Assigning agents isn't hosted on this deployment yet.";
  if (code === 409) {
    switch (dispatchConflictReason(body)) {
      case "live_run":
        return "An agent run is already in progress on this ticket. Kill the current run first, then re-run.";
      case "not_dispatchable":
        return "This ticket can't be assigned from its current state.";
      default:
        // concurrent_change, or an older apiserver with no reason: the lane slipped
        // under us and we've re-synced — retrying usually works.
        return "The ticket just changed — we re-synced to the latest. Try assigning again.";
    }
  }
  return "Couldn't assign the agent. Try again.";
}

type ComposerStatus =
  | { kind: "idle" }
  | { kind: "posting" }
  | { kind: "error"; message: string }
  | { kind: "not-wired" }; // POST 404/501 — endpoint absent on this deployment

/**
 * The human comment composer (ISI-4454). Posts { body } to
 * POST /api/work-items/{id}/comments (ISI-4406) and, on 201, appends the persisted
 * comment optimistically before asking the parent to re-fetch the thread. A viewer
 * (or an unresolved-role caller, fail-closed) sees the read-only surface; a 404/501
 * from the endpoint degrades to the honest "not wired on this deployment" gap
 * rather than a broken control (FR-I3).
 *
 * ISI-4579 (ISI-4567 §2.3): beside **Comment** sits the Comment-&-assign pair —
 * the squad-roster `<select>` + a secondary submit that SEQUENTIALLY chains the
 * comment POST with `dispatchWorkItem` (todo re-assign now rides the same verb,
 * ISI-4573). NOT atomic: the comment half owns the composer's own error/degrade
 * states, and once it lands the text is kept as a posted comment no matter what
 * the assign half does — an assign 403/409 shows the rail's error copy inline
 * (assignErrorMessage) with the composer still usable, and an assign 501 disables
 * just the assign button with honest copy. ⌘/Ctrl+Enter stays a plain Comment.
 */
function Composer({
  projectId,
  workItemId,
  canComment,
  onOptimisticAppend,
  onPosted,
  onDispatched,
  dispatchWatch,
  dispatchAgent,
  reTriggerAgent,
  runId,
  runState,
}: {
  // The ticket's project (namespace/name slug) — scopes the `#`-picker's work-item
  // search to this project (ISI-5214), reusing the discussion mentions endpoint.
  projectId: string;
  workItemId: string;
  canComment: boolean;
  onOptimisticAppend: (c: ThreadComment) => void;
  onPosted: (posted: PostedComment) => void;
  // ISI-4881 (S3 of ISI-4853): fired on a dispatch 200 so the parent can seed the
  // useDispatchWatch ladder + mount the placeholder card at the stream head. Never
  // fired on a non-200 (dispatchWorkItem throws) — so no card is seeded on failure.
  onDispatched: (agent: string) => void;
  // The live ladder view (from the parent's useDispatchWatch); drives the composer
  // status line, which auto-dismisses once the card goes live (state ≥ picking_up).
  dispatchWatch: DispatchWatch | null;
  // The agent this dispatch went to — surfaced in the status-line copy.
  dispatchAgent: string;
  // ISI-4918 (S7 of ISI-4853): the agent Intake will mint the re-triggered Run for
  // when a PLAIN comment re-dispatches a parked ticket (reTriggered=true). Derived by
  // the parent from the thread's requested/last-run agent (the comment path itself
  // picks no agent — it just re-enters the dispatch lane). Empty ⇒ the ladder still
  // seeds, the card header just carries no name.
  reTriggerAgent: string;
  // ISI-7905: thread's current run id and state so the composer can derive whether
  // an ambient run is live and lock the submit button + render KillRun.
  runId: string;
  runState: string;
}) {
  const [text, setText] = useState("");
  const [status, setStatus] = useState<ComposerStatus>({ kind: "idle" });
  // Write/Preview authoring mode (ISI-5784 WS-4). Lifted so the @-mention popover
  // renders only in Write mode (Preview swaps the textarea for the renderer).
  const [composeMode, setComposeMode] = useState<MarkdownEditorMode>("write");
  // Comment-&-assign state: the roster pick, the assign-half inline error, and
  // the 501 latch (assignment not hosted — the assign button alone goes away).
  const [agents, setAgents] = useState<AgentOption[]>([]);
  const [assignee, setAssignee] = useState("");
  const [assignErr, setAssignErr] = useState<string | null>(null);
  const [assignUnavailable, setAssignUnavailable] = useState(false);
  const [assigning, setAssigning] = useState(false);
  // ISI-5159: `@`-mention autocomplete over the SAME squad roster the assign
  // select loads. Typing `@frag` opens the picker (filtered CLIENT-SIDE — no new
  // backend); selecting an agent inserts the `@Name ` token AND arms `assignee`,
  // so the existing Comment-&-assign verb dispatches the mentioned agent onto the
  // ticket. This mirrors the discussion-room mention→dispatch experience the board
  // asked for ("same experience we have in Paperclip"), reusing every bit of the
  // dispatch machinery below plus the shared MentionPopover / mention primitives.
  //
  // ISI-5214 (parent ISI-5212 S2): the composer now also pops on `#` to link a
  // TICKET — the dual `triggerFragmentBefore`/`replaceTriggerFragment` primitive
  // the discussion Composer uses (ISI-5167). `@` stays the client-side agent roster
  // (→ arms dispatch, unchanged); `#` searches THIS project's work items via the
  // reused discussion mentions endpoint and, on pick, inserts a `#Title` token AND
  // collects a structured { workItemId, title } link into `refs` — a LINK, never a
  // dispatch (the server re-resolves + drops out-of-project ids, ISI-5165 parity).
  const [mentionOpen, setMentionOpen] = useState(false);
  const [fragment, setFragment] = useState("");
  const [activeIndex, setActiveIndex] = useState(0);
  // Which trigger opened the popover: `@` (agent) vs `#` (ticket picker).
  const [trigger, setTrigger] = useState<MentionTrigger>("@");
  // Work-item suggestions fetched for a live `#` fragment (debounced below).
  const [ticketSuggestions, setTicketSuggestions] = useState<
    MentionSuggestion[]
  >([]);
  // The ticket LINKS the `#` picker collected, carried into the comment POST.
  const [refs, setRefs] = useState<TicketReference[]>([]);
  const caretRef = useRef(0);
  const textareaRef = useRef<HTMLTextAreaElement | null>(null);
  const mentions = useRef(createDiscussionClient()).current;
  // ISI-7905 Layer 1: optimistic lock — set on submit, cleared when a live run is
  // observed or after a 10s timeout (so a no-op comment never permanently wedges).
  const [runOptimistic, setRunOptimistic] = useState(false);
  const runOptimisticTimer = useRef<ReturnType<typeof setTimeout> | null>(null);
  // ISI-8155 (ISI-8105 ticket-surface residual): the read-model pair (running
  // lane + linked RunID) alone must not latch the run lock. Settle
  // DELIBERATELY leaves a succeeded ticket in_progress awaiting the human's
  // move to done, so a terminal run linked to a running lane disabled this
  // composer forever — "comments disabled for no reason" on the exact ticket
  // the board reported. Presence-confirmed and fail-open, the same treatment
  // #1118 gave the discussion surface (lib/discussion/working.ts): the lock
  // counts only while a run for this ticket is CONFIRMED live in the
  // GET /api/runs feed (useRunPresence polls while the read model arms it);
  // an absent/unreachable feed or an all-terminal one reads as not locked.
  const readModelArmsRun = runId !== "" && isRunningState(runState);
  const confirmedRunLive = useRunPresence(workItemId, readModelArmsRun);
  const threadRunActive = readModelArmsRun && confirmedRunLive;
  const watchRunActive =
    dispatchWatch !== null &&
    dispatchWatch.state !== "succeeded" &&
    dispatchWatch.state !== "failed";
  const runActive = runOptimistic || threadRunActive || watchRunActive;
  // `@` → the client-side agent roster; `#` → the fetched work-item rows.
  const suggestions = !mentionOpen
    ? []
    : trigger === "#"
      ? ticketSuggestions
      : agentMentionSuggestions(agents, fragment);

  // Debounced `#` work-item search (ISI-5214): fires only while a `#` fragment is
  // open, scoped to this ticket's project. A failed/empty search leaves the list
  // empty — the popover shows its empty state, the plain comment path is unaffected.
  useEffect(() => {
    if (!mentionOpen || trigger !== "#" || fragment.length < 1) {
      setTicketSuggestions([]);
      return;
    }
    let alive = true;
    const t = setTimeout(() => {
      mentions
        .searchMentions(projectId, fragment)
        .then((results) => {
          if (!alive) return;
          setTicketSuggestions(results.filter((r) => r.type === "work_item"));
          setActiveIndex(0);
        })
        .catch(() => {
          if (alive) setTicketSuggestions([]);
        });
    }, 200);
    return () => {
      alive = false;
      clearTimeout(t);
    };
  }, [mentionOpen, trigger, fragment, projectId, mentions]);

  // Same best-effort roster the rail AssigneeControl loads; an empty list just
  // leaves the placeholder ("Loading squad…") — the plain Comment path is unaffected.
  useEffect(() => {
    if (!canComment) return;
    let alive = true;
    void listSquadAgents().then((list) => {
      if (alive) setAgents(list);
    });
    return () => {
      alive = false;
    };
  }, [canComment]);
  // ISI-7905: clear the optimistic lock early when a live run is observed.
  useEffect(() => {
    if (!runOptimistic) return;
    if (threadRunActive || watchRunActive) {
      setRunOptimistic(false);
      if (runOptimisticTimer.current !== null) {
        clearTimeout(runOptimisticTimer.current);
        runOptimisticTimer.current = null;
      }
    }
  }, [runOptimistic, threadRunActive, watchRunActive]);
  // Cleanup the timeout on unmount.
  useEffect(() => {
    return () => {
      if (runOptimisticTimer.current !== null)
        clearTimeout(runOptimisticTimer.current);
    };
  }, []);

  if (!canComment) {
    return (
      <div className="ksq-composer-note" data-testid="detail-composer-disabled">
        <textarea
          disabled
          aria-label="Write a message to the agents"
          placeholder="Write a message to the agents…"
        />
        <p className="muted">
          You have read-only access to this project — commenting is available to
          contributors and maintainers.
        </p>
      </div>
    );
  }

  if (status.kind === "not-wired") {
    return (
      <div className="ksq-composer-note" data-testid="detail-composer-disabled">
        <textarea
          disabled
          aria-label="Write a message to the agents"
          placeholder="Write a message to the agents…"
        />
        <p className="muted">
          Posting to the agents from the console isn’t available on this
          deployment yet — the human comment write path isn’t wired here.
        </p>
      </div>
    );
  }

  const posting = status.kind === "posting";
  const assigningBusy = posting || assigning;
  const submitDisabled = posting || text.trim() === "" || runActive;
  const submitAssignDisabled =
    assigningBusy ||
    text.trim() === "" ||
    assignee === "" ||
    assignUnavailable ||
    runActive;

  /**
   * The comment half — shared by plain Comment and Comment-&-assign. Returns the
   * persisted comment on 201; on failure it has already applied the composer's
   * own error/degrade state (404/501 ⇒ not-wired, else inline copy) and returns
   * null, so callers never chain an assign behind a comment that didn't land.
   */
  async function postComment(value: string): Promise<PostedComment | null> {
    setStatus({ kind: "posting" });
    try {
      // Carry the `#`-picker ticket links (ISI-5214); the server re-resolves and
      // drops any that don't belong to this ticket's project.
      return await postWorkItemComment(workItemId, value, refs);
    } catch (err) {
      const code = err instanceof ApiError ? err.status : 0;
      if (code === 404 || code === 501) {
        setStatus({ kind: "not-wired" });
        return null;
      }
      setStatus({
        kind: "error",
        message:
          code === 403
            ? "You don’t have permission to comment on this ticket."
            : code === 401
              ? "Your session has expired — sign in again to comment."
              : code >= 400 && code < 500
                ? "That comment couldn’t be posted. Check the text and try again."
                : "Couldn’t reach the server. Try again.",
      });
      return null;
    }
  }

  /**
   * Dispatch `agent` onto the ticket AFTER its comment has already landed — the
   * shared tail of both the typed-@ body path (submit, ISI-5281) and the explicit
   * Comment-&-assign select (submitAssign, ISI-4567 §2.3). On a 200 it seeds the
   * honest "run is on its way" ladder (onDispatched) BEFORE clearing the pick, so
   * the placeholder card + status line appear within a frame of the 200 (ISI-4881);
   * on failure it surfaces the rail's copy inline (assignErrorMessage) with the
   * composer still usable, and latches the assign button off on a 501. Either way
   * the parent re-fetches (onPosted) so the comment reconciles and a 409 re-syncs
   * lane truth. NOT atomic: the comment is already kept by the caller, so the
   * human's words are never lost to an assign 403/409/501.
   */
  async function dispatchAfterComment(agent: string, comment: PostedComment) {
    setAssignErr(null);
    setAssigning(true);
    try {
      await dispatchWorkItem(workItemId, agent);
      onDispatched(agent);
      setAssignee("");
    } catch (err) {
      const code = err instanceof ApiError ? err.status : 0;
      setAssignErr(
        assignErrorMessage(
          code,
          err instanceof ApiError ? err.body : undefined,
        ),
      );
      if (code === 501) setAssignUnavailable(true);
    } finally {
      setAssigning(false);
      onPosted(comment);
    }
  }

  async function submit() {
    const value = text.trim();
    if (value === "" || assigningBusy || runActive) return;
    // ISI-7905 Layer 1: set optimistic lock immediately so the button stays
    // disabled between POST returning and the dispatch being observed.
    setRunOptimistic(true);
    if (runOptimisticTimer.current !== null)
      clearTimeout(runOptimisticTimer.current);
    runOptimisticTimer.current = setTimeout(
      () => setRunOptimistic(false),
      10_000,
    );
    // ISI-6290: an ARMED dropdown pick is the user's EXPLICIT agent choice — it
    // wins over every heuristic below. Before this guard the primary Comment
    // submit ignored the armed pick entirely, so the comment alone decided the
    // agent: a typed @name mention hijacked the dispatch, and on a parked
    // ticket the comment nudge (AppendHumanComment re-trigger, ISI-4495)
    // re-minted a Run for the STALE requested agent while the pick sat armed —
    // "picked john in the dropdown, tess started working" (board repro). The
    // guard routes through submitAssign so the ISI-4567 contract holds: the
    // comment lands first (kept no matter what the assign half does), then the
    // dispatch POST carries the PICKED agentId.
    if (assignee !== "" && !assignUnavailable) {
      await submitAssign();
      return;
    }
    const comment = await postComment(value);
    if (!comment) return;
    // Comment landed — keep it before any dispatch half fires.
    onOptimisticAppend(comment);
    setText("");
    setRefs([]);
    setStatus({ kind: "idle" });
    // ISI-5281: assignment is from what was TYPED — but only when NO explicit
    // dropdown pick is armed (the guard above, ISI-6290: an explicit select
    // always beats prose). A body carrying exactly ONE resolvable @name
    // dispatches that agent directly via the SAME machinery as Comment-&-assign
    // — no dropdown pick, no separate button. The @-popover is now pure
    // autocomplete; dispatch is driven by the resolved body tokens.
    const mentioned = resolveBodyMentions(value, agents);
    if (mentioned.length === 1) {
      await dispatchAfterComment(mentioned[0], comment);
      return;
    }
    // ISI-5283 (WS-2): a body resolving 2+ @names does NOT fan out one dispatch per
    // agent. It dispatches the Team's Coordinator role ONCE (the LIVE ISI-5220
    // orchestrator) onto this ticket; the coordinator reads the comment — "structure
    // the work involving @A, @B…" — and decomposes/assigns via work_item_create +
    // work_item_assign. D3 fallback: a Team with no coordinator surfaces a lightweight
    // prompt to pick one agent (the Comment-&-assign select) rather than silently
    // fanning out to everyone mentioned.
    if (mentioned.length >= 2) {
      const coordinator = agents.find((a) => a.coordinator);
      if (coordinator) {
        await dispatchAfterComment(coordinator.name, comment);
        return;
      }
      setAssignErr(
        `You mentioned ${mentioned.length} agents but this team has no coordinator to structure the work. Pick one agent with “Comment & assign”.`,
      );
      onPosted(comment);
      return;
    }
    // ISI-4918 (S7 of ISI-4853): a PLAIN comment (no resolvable mention) that
    // re-dispatched a parked ticket (reTriggered=true — pkg/coord AppendHumanComment
    // moved it → todo) mints a Run exactly like an explicit assign, so seed the SAME
    // honest ladder. The comment path picks no agent; the re-triggered Run goes to
    // the ticket's requested/last agent, which the parent hands us as `reTriggerAgent`.
    // reTriggered=false (todo/backlog comment, or the live-holder guard) seeds nothing.
    // ISI-7837: breakerReset=true — the comment kicked off a circuit-breaker-parked
    // ticket (the park cleared + the breaker’s generation count reset, pkg/coord
    // AppendHumanComment) — mints too, so it seeds the SAME ladder. The breaker parks
    // a ticket ON “todo” (it stamps blocked_reason, never a lane move), so reTriggered
    // is absent in exactly this shape: without breakerReset here the kick-off was the
    // silent no-op of the live incident (comment 201, no run, nothing streamed).
    if (comment.reTriggered || comment.breakerReset)
      onDispatched(reTriggerAgent);
    onPosted(comment);
  }

  /**
   * Comment-&-assign (ISI-4567 §2.3): the EXPLICIT roster-select path — comment
   * first, then `dispatchWorkItem` to the picked agent. ISI-5281 makes this a
   * convenience beside the primary typed-@ body dispatch (submit), not the only
   * way to assign. SEQUENTIAL, not atomic: the moment the comment lands it is kept
   * (optimistic append + text cleared) no matter what the assign half does.
   */
  async function submitAssign() {
    const value = text.trim();
    if (
      value === "" ||
      assignee === "" ||
      assigningBusy ||
      assignUnavailable ||
      runActive
    ) {
      return;
    }
    const comment = await postComment(value);
    if (!comment) return;
    // Comment landed — keep it before the assign half even fires.
    onOptimisticAppend(comment);
    setText("");
    setRefs([]);
    setStatus({ kind: "idle" });
    await dispatchAfterComment(assignee, comment);
  }

  /**
   * Recompute the live trigger fragment at the caret and open/close the popover
   * (ISI-5214). `triggerFragmentBefore` detects EITHER `@` (agent) or `#` (ticket)
   * and reports which — the popover contents then branch on `trigger`.
   */
  function syncMention(value: string, caret: number) {
    caretRef.current = caret;
    const frag = triggerFragmentBefore(value, caret);
    if (frag === null) {
      setMentionOpen(false);
      setFragment("");
      return;
    }
    setTrigger(frag.trigger);
    setFragment(frag.fragment);
    setActiveIndex(0);
    setMentionOpen(true);
  }

  /**
   * Insert a picked suggestion, branching on its type (ISI-5214):
   *   - agent → `@Name ` token only. ISI-5281 drops the old dropdown gate: the
   *     popover is now PURE autocomplete and no longer arms `assignee`. Dispatch is
   *     driven at submit time by the resolvable @-tokens actually in the body
   *     (resolveBodyMentions), so a popover pick and a hand-typed `@Name` dispatch
   *     identically. The explicit Comment-&-assign select stays its own path.
   *   - work_item → `#Title ` token AND collect a structured { workItemId, title }
   *     link into `refs` (deduped by id) — a LINK carried on the comment, never a
   *     dispatch. `replaceTriggerFragment` always writes the `#` prefix for a
   *     work_item regardless of which trigger the human typed.
   */
  function insertMention(s: MentionSuggestion) {
    const el = textareaRef.current;
    const caret = caretRef.current;
    const before = text.slice(0, caret);
    const after = text.slice(caret);
    const newBefore = replaceTriggerFragment(before, s.displayName, s.type);
    setText(newBefore + after);
    setMentionOpen(false);
    setFragment("");
    if (s.type === "work_item") {
      setRefs((prev) =>
        prev.some((r) => r.workItemId === s.id)
          ? prev
          : [...prev, { workItemId: s.id, title: s.displayName }],
      );
    }
    if (el) {
      el.focus();
      requestAnimationFrame(() =>
        el.setSelectionRange(newBefore.length, newBefore.length),
      );
    }
  }

  /** Keyboard nav while the popover is open; returns true when it handled the key. */
  function onMentionKeyDown(
    e: React.KeyboardEvent<HTMLTextAreaElement>,
  ): boolean {
    if (!mentionOpen) return false;
    if (e.key === "Escape") {
      e.preventDefault();
      setMentionOpen(false);
      setFragment("");
      return true;
    }
    if (suggestions.length === 0) return false;
    if (e.key === "ArrowDown") {
      e.preventDefault();
      setActiveIndex((i) => (i + 1) % suggestions.length);
      return true;
    }
    if (e.key === "ArrowUp") {
      e.preventDefault();
      setActiveIndex((i) => (i - 1 + suggestions.length) % suggestions.length);
      return true;
    }
    if (e.key === "Enter" || e.key === "Tab") {
      e.preventDefault();
      insertMention(suggestions[activeIndex]);
      return true;
    }
    return false;
  }

  return (
    <form
      className="ksq-composer"
      data-testid="detail-composer"
      onSubmit={(e) => {
        e.preventDefault();
        void submit();
      }}
    >
      <MarkdownEditor
        className="ksq-composer__editor"
        value={text}
        onChange={setText}
        textareaRef={textareaRef}
        mode={composeMode}
        onModeChange={setComposeMode}
        disabled={posting}
        testId="detail-composer-editor"
      >
        <textarea
          ref={textareaRef}
          className="md-editor__textarea"
          aria-label="Write a message to the agents"
          placeholder="Write a message to the agents… (type @ to mention an agent, # to link a ticket)"
          value={text}
          disabled={posting}
          data-testid="detail-composer-input"
          onChange={(e) => {
            setText(e.target.value);
            syncMention(e.target.value, e.target.selectionStart ?? 0);
          }}
          onKeyDown={(e) => {
            // The mention popover claims arrow/enter/tab/escape while open.
            if (onMentionKeyDown(e)) return;
            // ⌘/Ctrl+Enter posts, matching the board's other composers.
            if ((e.metaKey || e.ctrlKey) && e.key === "Enter") {
              e.preventDefault();
              void submit();
            }
          }}
        />
      </MarkdownEditor>
      {composeMode === "write" && mentionOpen ? (
        <MentionPopover
          suggestions={suggestions}
          activeIndex={activeIndex}
          onSelect={insertMention}
          onDismiss={() => {
            setMentionOpen(false);
            setFragment("");
          }}
        />
      ) : null}
      {status.kind === "error" && (
        <p
          className="ksq-composer__error"
          role="alert"
          data-testid="detail-composer-error"
        >
          {status.message}
        </p>
      )}
      <div className="ksq-composer__actions">
        <button
          type="submit"
          className="ksq-btn ksq-btn--primary"
          data-testid="detail-composer-submit"
          disabled={submitDisabled}
        >
          {posting ? "Posting…" : "Comment"}
        </button>
        {/* ISI-4567 §2.3: the assign pair beside Comment — same roster the rail
            loads. The armed pick drives BOTH submits: submit delegates to the
            assign flow when a pick is armed (ISI-6290 — an explicit pick never
            loses to a typed mention or the comment re-trigger), and a comment
            always precedes the assign. */}
        <select
          data-testid="detail-composer-assignee"
          aria-label="Assign to agent"
          value={assignee}
          disabled={assigningBusy}
          onChange={(e) => setAssignee(e.target.value)}
        >
          <option value="">
            {agents.length > 0 ? "Assign to…" : "Loading squad…"}
          </option>
          {agents.map((a) => (
            <option key={a.id} value={a.name}>
              {agentOptionLabel(a)}
            </option>
          ))}
        </select>
        <button
          type="button"
          className="ksq-btn"
          data-testid="detail-composer-submit-assign"
          disabled={submitAssignDisabled}
          onClick={() => {
            void submitAssign();
          }}
        >
          {assigning ? "Posting…" : "Comment & assign"}
        </button>
      </div>
      {assignErr && (
        <p
          className="ksq-composer__error"
          role="alert"
          data-testid="detail-composer-assign-error"
        >
          {assignErr}
        </p>
      )}
      {/* ISI-7905 Layer 2+3: while a run is confirmed live, show the run-aware
          message and an inline interrupt control. Only when threadRunActive or
          watchRunActive (a confirmed run), not for the pure optimistic window. */}
      {(threadRunActive || watchRunActive) && (
        <div
          className="ksq-composer__run-active"
          data-testid="detail-composer-run-active"
        >
          <p className="ksq-notice" role="status">
            An agent run is in progress — wait for it to finish or interrupt it
          </p>
          <KillRun workItem={workItemId} />
        </div>
      )}
      {/* ISI-4881 (S3) composer status line — reuses the .ksq-notice role="status"
          pattern (same as "▶ Agent re-triggered"). Board answer OQ1: surface = BOTH
          (card + this line). Auto-dismisses the instant the card goes live (the ladder
          advances past "queued", i.e. a Run row is observed), so it never lingers into
          "Working…". No line on a failed dispatch — dispatchWatch stays null there. */}
      {dispatchWatch && dispatchWatch.state === "queued" && dispatchAgent && (
        <p
          className="ksq-notice"
          role="status"
          data-testid="detail-dispatch-status"
        >
          Dispatched to {dispatchAgent} · waiting for the operator to start the
          run…
        </p>
      )}
    </form>
  );
}

export function TicketDetail({
  projectId,
  workItemId,
  proposalThreadId = null,
}: {
  projectId: string;
  workItemId: string;
  // ISI-5284 (WS-4): the discussion thread a propose-mode coordinator posts this
  // ticket's proposal cards into, when one is reachable. Null (the default on
  // merged main) ⇒ the proposals surface renders its honest D3 fallback — no
  // reachable thread handle exists for a ticket-dispatched coordinator yet (that
  // wiring is owned by ISI-5283 WS-2 / a follow-up; see TicketProposals.tsx).
  proposalThreadId?: string | null;
}) {
  // The thread re-fetches after a human comment posts, reconciling the optimistic
  // append against server truth (bumped by the composer via onCommentPosted).
  const [threadReload, setThreadReload] = useState(0);
  const thread = useThread(workItemId, threadReload);
  // Children reload after an inline "Add sub-ticket" create so the rail roll-up
  // and the main list re-sync to server truth (no optimistic fabrication).
  const [childReload, setChildReload] = useState(0);
  const children = useChildren(projectId, workItemId, childReload);
  // Contributor+ may post to the thread; a viewer is read-only (mirror the
  // TicketsScreen create gate). FAIL-CLOSED to viewer until proven otherwise —
  // the apiserver stays the real write wall (§12.3).
  const [role, setRole] = useState("viewer");
  useEffect(() => {
    void fetchViewerRole().then(setRole);
  }, []);
  const issuesHref = `/projects/${encodeURIComponent(projectId)}/issues`;

  return (
    <div className="ksq-ticket-detail" data-testid="ticket-detail">
      <nav className="ksq-ticket-detail__crumb">
        <a href={issuesHref} data-testid="detail-back">
          ← Issues
        </a>
      </nav>

      {thread.kind === "loading" ? (
        <p className="ksq-empty-hint" data-testid="detail-loading">
          Loading ticket…
        </p>
      ) : thread.kind === "not-available" ? (
        <div className="ksq-empty-state" data-testid="detail-unavailable">
          <p className="ksq-empty-state__title">This ticket isn’t available.</p>
          <p className="muted">
            It may not exist, or the ticket read model isn’t hosted on this
            deployment yet — nothing is fabricated here (FR-I3).
          </p>
        </div>
      ) : thread.kind === "error" ? (
        <div className="ksq-empty-state" data-testid="detail-error">
          <p className="ksq-empty-state__title">Couldn’t load this ticket.</p>
          <p className="muted">HTTP {thread.status || "network error"}.</p>
        </div>
      ) : (
        <TicketBody
          projectId={projectId}
          thread={thread.thread}
          childrenState={children}
          role={role}
          proposalThreadId={proposalThreadId}
          onChildCreated={() => setChildReload((k) => k + 1)}
          onCommentPosted={() => setThreadReload((k) => k + 1)}
          onRunSettled={() => setThreadReload((k) => k + 1)}
          onProposalExecuted={() => setChildReload((k) => k + 1)}
        />
      )}
    </div>
  );
}

function TicketBody({
  projectId,
  thread,
  childrenState,
  role,
  proposalThreadId,
  onChildCreated,
  onCommentPosted,
  onRunSettled,
  onProposalExecuted,
}: {
  projectId: string;
  thread: NormalizedThread;
  childrenState: ChildrenState;
  role: string;
  // ISI-5284 (WS-4): see TicketDetail — null ⇒ proposals surface shows the D3 fallback.
  proposalThreadId: string | null;
  onChildCreated: () => void;
  onCommentPosted: () => void;
  // ISI-5284 (WS-4): a confirmed create executes a new sub-ticket; reload children
  // so the sub-ticket tree re-syncs to server truth (no optimistic fabrication).
  onProposalExecuted: () => void;
  // ISI-5248: fired once when the in-flight dispatch reaches a terminal state, so the
  // ORIGINAL tab reloads the durable thread and renders the agent's reply comment
  // WITHOUT a manual reload. The live per-run SSE resolves the ladder to
  // Finished/Failed, but the reply itself is a durable coord.comment that only
  // materializes on a fetchWorkItemThread — which otherwise fires only on a human
  // comment post or navigation.
  onRunSettled: () => void;
}) {
  const issuesHref = `/projects/${encodeURIComponent(projectId)}/issues`;
  // ISI-5312 (impl of ISI-5311): the rail parent quick link — resolved frontend-only
  // from the Project card list (the thread read model carries no parent_id). "none"
  // until resolved ⇒ the Parent row keeps its honest em-dash.
  const parentLink = useParentLink(projectId, thread.workItemId);
  const [addingSub, setAddingSub] = useState(false);
  // Optimistically-appended comments shown immediately after a successful POST;
  // cleared once the reconciling thread re-fetch lands (a new `thread` object),
  // which by then carries the same comment as server truth (no double-render).
  const [pending, setPending] = useState<ThreadComment[]>([]);
  useEffect(() => {
    setPending([]);
  }, [thread]);
  // ISI-4881 (S3 of ISI-4853): the in-flight dispatch, seeded on a Composer dispatch
  // 200. `useDispatchWatch` turns it into the honest ladder (Queued → Picking up… →
  // Working… → terminal) that drives BOTH surfaces the board asked for (OQ1): the
  // placeholder card at the stream head + the composer status line. Null ⇒ no dispatch
  // in flight ⇒ the hook returns null and both surfaces stay dark. The `at` nonce is the
  // hook's rearm key (ISI-4918): a SECOND nudge on the same ticket re-seeds the ladder
  // instead of leaving it parked on the previous dispatch's terminal state.
  const [dispatch, setDispatch] = useState<{
    agent: string;
    at: number;
  } | null>(null);
  // Clear ONLY on navigation to a different ticket — NOT on the reconciling re-fetch
  // that fires right after a dispatch (a new `thread` object with the SAME workItemId),
  // which would otherwise yank the just-seeded card out within a frame of the 200.
  useEffect(() => {
    setDispatch(null);
  }, [thread.workItemId]);
  const dispatchWatch = useDispatchWatch(
    dispatch ? thread.workItemId : null,
    dispatch?.agent ?? "",
    dispatch?.at ?? 0,
  );
  // ISI-5206 (S3 of ISI-5202): live-tail ANY active run on the ticket, not only a
  // self-dispatch. useDispatchWatch arms the per-run SSE only for a run this page
  // dispatched this session; a run started server-side (kanban automation, another
  // admin/session, a discussion @-mention, or a run already in flight when the page
  // opens) had no live stream and spun until a manual refresh (ISI-5202 Problem 2).
  // This opens the SAME shared per-run SSE bus (useRunStream) for the ticket's
  // holding run whenever it is live — skipping the run the self-dispatch ladder
  // already streams, so there is never a second EventSource on one run (AC4) — and
  // re-fetches the thread on the run's terminal `ended` milestone so the surface
  // resolves (durable tail materialized + running state cleared) without a refresh.
  const ambientThinking = useTicketRunStream(
    thread.runId,
    thread.state,
    dispatchWatch?.runId,
    onCommentPosted,
  );
  // ISI-5287 (child of ISI-5285): the ambient stream above + the self-dispatch ladder
  // both key off the thread read model (thread.runId/state) or this tab's own dispatch,
  // so a tab already open with NOTHING live never learns a run started afterwards — the
  // thread is only re-fetched on a comment post or a streamed run's terminal. That left
  // the originally-open tab stuck on "working" while a fresh tab showed the reply
  // (Henrik's ISI-5285 repro). `streaming` is true exactly when a live stream is already
  // open — the self-dispatch ladder owns a run, OR the ambient hook has a holding run to
  // tail; while it is FALSE (the idle gap) this discovery poll watches GET /api/runs for
  // a newly-started run on this ticket and reloads the thread when one appears, which
  // populates thread.runId/state and engages the ambient stream above (fresh-connect
  // backfill then replays anything emitted before the connect). One bus, no second
  // EventSource — just the existing discovery source useDispatchWatch already uses.
  const streaming =
    Boolean(dispatchWatch?.runId) ||
    ambientRunId(thread.runId, thread.state, dispatchWatch?.runId) !== "";
  useActiveRunDiscovery(
    thread.workItemId,
    thread.runId,
    streaming,
    onCommentPosted,
  );
  // ISI-5248 defense-in-depth: the SELF-DISPATCH run (dispatchWatch.runId) is the one
  // useTicketRunStream deliberately skips above, so nothing else reloads the thread when
  // THIS page's own dispatch settles. When that ladder reaches terminal (succeeded/
  // failed), reload the durable thread ONCE so the agent's reply comment renders in the
  // ORIGINAL tab — the reported symptom was the pill reaching "Finished" (or stuck on
  // "working" pre-backend-fix) while the reply stayed invisible until a manual reload or
  // a new tab. Keyed on the dispatch nonce so a second nudge on the same ticket re-arms
  // it; the ref guard makes it fire exactly once per dispatch across terminal re-renders.
  const settledFor = useRef<string>("");
  useEffect(() => {
    const at = dispatch?.at ?? null;
    if (at === null) return;
    const state = dispatchWatch?.state;
    if (state !== "succeeded" && state !== "failed") return;
    // ISI-7863 (parent ISI-7862): keyed per FOLLOWED run, not per dispatch — the
    // ladder re-seeds onto each re-dispatched run (fail → new run_id), and every
    // one of them must reload the thread once on settle so its terminal rows
    // (failure notice, final SUMMARY) materialize in the originating tab.
    const key = `${at}:${dispatchWatch?.runId ?? ""}`;
    if (settledFor.current === key) return; // already reloaded for this run
    settledFor.current = key;
    onRunSettled();
  }, [dispatchWatch?.state, dispatchWatch?.runId, dispatch?.at, onRunSettled]);
  // ISI-7274 (parent ISI-7262 WS-2): the self-dispatch ladder's once-per-dispatch
  // reload above fires the moment the ladder freezes terminal — BEFORE the run's
  // final task-io comment (or the settle's terminal rows, which commit after the
  // `ended` milestone) necessarily lands, so that reload alone races them the
  // same way the ambient ended-keyed fetch does. The same run stream now carries
  // a `ticket_comment` frame per durable comment (useDispatchWatch.comments); a
  // new frame id re-fetches the thread (the echo commits with/after its durable
  // row, so the re-fetch always materializes it — no manual refresh needed).
  const settledCommentFor = useRef<string>("");
  useEffect(() => {
    const frames = dispatchWatch?.comments ?? [];
    let last = "";
    for (const frame of frames) {
      if (frame.id) last = frame.id;
    }
    if (!last || settledCommentFor.current === last) return;
    settledCommentFor.current = last;
    onRunSettled();
  }, [dispatchWatch?.comments, onRunSettled]);
  // Single pending-inclusive projection drives both the chronological Activity
  // timeline and the S3 run-meta map, so an optimistically-posted comment and its
  // run bubble stay consistent (buildRunComments still owns the attribution rules).
  const threadWithPending = {
    ...thread,
    comments: [...thread.comments, ...pending],
  };
  // Live thinking (ISI-5193): the per-run SSE `thinking` rows live-append to the
  // timeline — from the self-dispatch ladder's stream (dispatchWatch.thinking, the
  // SAME EventSource, no second stream — ISI-5174 AC4) AND from the ambient
  // active-run stream (ISI-5206). mergeLiveThinking de-dupes every row against the
  // durable coord.comment once the reconciling re-fetch materializes it, and
  // against each other, so a row never renders twice across the live→durable
  // handoff or when both feeds observe the same run.
  const liveThinking: LiveThinkingRow[] = [
    ...(dispatchWatch?.thinking ?? []).map((ev) => ({
      author: ev.actor,
      body: ev.summary ?? "",
      at: ev.ts,
      // ISI-7098 tier passthrough (ISI-7101): a 'deliverable' frame is the run
      // ONE final answer — the clean-comment tier, never the italic thinking row.
      ...(ev.tier ? { kind: ev.tier } : {}),
    })),
    ...ambientThinking,
  ];
  const activity = mergeLiveThinking(
    buildActivity(threadWithPending),
    liveThinking,
  );
  // Run meta (run-id / live dot / trace ribbon) keyed by comment identity so the
  // Activity timeline can render each comment as its S3 run bubble without
  // re-deriving the attribution rules.
  const runMeta = new Map(
    buildRunComments(threadWithPending).map((rc) => [
      runCommentKey(rc.author, rc.at, rc.body),
      rc,
    ]),
  );

  // ISI-7888 (ISI-7861 para-4): the conversation-first feed. Conversation is
  // the default tab (per-user persisted): only human + agent comments render
  // first-class - operator notices become collapsed system-notice cards,
  // runs of lane/state events collapse into one activity chip each, and
  // live thinking steps move under the owning agent comment's streaming
  // panel. "All activity" restores the ungrouped one-row-per-event shape.
  const [feedMode, setFeedMode] = useFeedMode();
  const feedBlocks = useMemo(
    () => buildFeed(activity, feedMode),
    [activity, feedMode],
  );
  // The run whose live rows liveThinking holds - the self-dispatch ladder's
  // run when one is streaming this session, else the ambient holding run.
  const streamRunId = dispatchWatch?.runId ?? thread.runId;

  // ISI-5157 — scroll ergonomics for a tall ticket. The page (document) is the
  // scroll owner on this route, so the docked composer and the jump-to-bottom
  // FAB are pinned relative to the viewport (tickets.css). Two small effects:
  //   (1) keep the dock's live height in a CSS var so the FAB rides just above it
  //       (the composer grows on error / when the @-mention popover opens), and
  //   (2) drive the FAB's visibility from how much content is still below the fold.
  const dockRef = useRef<HTMLElement | null>(null);
  const [showJump, setShowJump] = useState(false);

  useEffect(() => {
    const el = dockRef.current;
    if (!el || typeof ResizeObserver === "undefined") return;
    const apply = () =>
      document.documentElement.style.setProperty(
        "--ksq-dock-h",
        `${el.offsetHeight}px`,
      );
    apply();
    const ro = new ResizeObserver(apply);
    ro.observe(el);
    return () => {
      ro.disconnect();
      document.documentElement.style.removeProperty("--ksq-dock-h");
    };
  }, []);

  // Show the FAB only while there is meaningful content below the fold; it fades
  // out within ~48px of the end, so it is never a dead control at the bottom.
  useEffect(() => {
    const THRESHOLD = 48;
    const update = () => {
      const doc = document.documentElement;
      const distance = doc.scrollHeight - window.scrollY - window.innerHeight;
      setShowJump(distance > THRESHOLD);
    };
    update();
    window.addEventListener("scroll", update, { passive: true });
    window.addEventListener("resize", update);
    return () => {
      window.removeEventListener("scroll", update);
      window.removeEventListener("resize", update);
    };
  }, [activity.length]);

  // Smooth-scroll the page to the newest activity (instant under reduced-motion).
  function jumpToBottom() {
    const reduce =
      typeof window.matchMedia === "function" &&
      window.matchMedia("(prefers-reduced-motion: reduce)").matches;
    window.scrollTo({
      top: document.documentElement.scrollHeight,
      behavior: reduce ? "auto" : "smooth",
    });
  }

  // ISI-5284 (WS-4): render the ticket's children — including any sub-tickets a
  // confirmed coordinator proposal just minted — through the SHARED SubTicketTree
  // (story 8.17), so the hierarchy reads identically to the Kanban/List views. The
  // top level is the children read already loaded (useChildren); deeper levels
  // lazy-load on expand exactly like TicketsScreen's controller. Client-only view
  // state (expand/collapse) — never a mutation, never a fabricated child.
  const [childrenCache, setChildrenCache] = useState<
    Record<string, WorkItem[]>
  >({});
  const [expanded, setExpanded] = useState<ReadonlySet<string>>(new Set());
  const loadChildren = useCallback(
    async (parentId: string): Promise<WorkItem[]> => {
      const kids = await listWorkItems(projectId, { parentId });
      setChildrenCache((prev) => ({ ...prev, [parentId]: kids }));
      return kids;
    },
    [projectId],
  );
  const toggleChild = useCallback(
    (parentId: string) => {
      setExpanded((prev) => {
        const next = new Set(prev);
        if (next.has(parentId)) next.delete(parentId);
        else {
          if (childrenCache[parentId] == null) void loadChildren(parentId);
          next.add(parentId);
        }
        return next;
      });
    },
    [childrenCache, loadChildren],
  );
  const tree: TreeController = useMemo(
    () => ({
      childrenOf: (parentId) => childrenCache[parentId],
      childCountOf: (item) =>
        item.childCount ?? childrenCache[item.id]?.length ?? 0,
      isExpanded: (parentId) => expanded.has(parentId),
      toggle: toggleChild,
    }),
    [childrenCache, expanded, toggleChild],
  );
  const treeKeyDown = useTreeKeyboardNav();

  // ISI-5284 (WS-4): the coordinator orchestration run powering the "manager is
  // structuring the work" pill — surfaced ONLY when a coordinator proposal thread
  // is linked to this ticket (proposalThreadId) AND a dispatch is in flight. On
  // merged main proposalThreadId is null, so this stays null and the pill never
  // competes with the single-agent "is working…" row below.
  const structuringManager: StructuringManager | null =
    proposalThreadId && dispatch && dispatchWatch
      ? { name: dispatch.agent, state: dispatchWatch.state }
      : null;

  // This very ticket, synthesized from the thread we already loaded, handed to the
  // "Add sub-ticket" sheet as its LOCKED parent (fixedParent, ISI-4504) so the
  // create always files a child of the ticket in view.
  const selfAsParent: WorkItem = {
    id: thread.workItemId,
    projectId,
    parentId: null,
    title: thread.title,
    state: (thread.state as WorkItemState) ?? "backlog",
    blockedReason: thread.blockedReason || null,
    updatedAt: new Date(0).toISOString(),
  };

  return (
    <>
      <div className="ksq-ticket-detail__grid">
        {/* ---- Main column: header+description, then S2/S3/S4 mount regions ---- */}
        <div className="ksq-ticket-detail__main">
          <section
            className="card ksq-ticket-detail__header"
            data-testid="detail-header"
          >
            <div className="ksq-ticket-detail__ids">
              <code className="ksq-ticket-id" title={thread.workItemId}>
                {shortId(thread.workItemId)}
              </code>
              <StatusChip state={thread.state} />
              {thread.blockedReason && (
                <span
                  className="ksq-chip"
                  data-tone="blocked"
                  data-testid="detail-blocked"
                >
                  blocked
                </span>
              )}
            </div>
            <h1 className="ksq-ticket-detail__title">{thread.title}</h1>
            {/* Opener meta: the read model carries no created-at/opener for the item
              itself, so we surface the honest thing we do have — the current
              holder and the most recent status move (if any). Never fabricated. */}
            <p
              className="ksq-ticket-detail__meta muted"
              data-testid="detail-meta"
            >
              {thread.holder ? (
                <>
                  Held by <code className="ksq-ticket-id">{thread.holder}</code>
                </>
              ) : (
                <>Unclaimed</>
              )}
              {thread.statusHistory.length > 0 && (
                <>
                  {" · updated "}
                  <time className="ksq-ticket-id">
                    {fmt(
                      thread.statusHistory[thread.statusHistory.length - 1]
                        .occurredAt,
                    )}
                  </time>
                </>
              )}
            </p>
            <hr className="ksq-hairline" />
            <div data-testid="detail-description">
              {thread.description ? (
                <Markdown className="ksq-prose">{thread.description}</Markdown>
              ) : (
                <p className="muted">No description.</p>
              )}
            </div>
          </section>

          {/* ISI-5284 (WS-4) — coordinator propose-mode proposals on the ticket
            surface. Renders the SAME ProposalCard the discussion room uses; confirm
            fans into proposalconfirm.go and reloads the children so the resulting
            sub-ticket lands in the tree below. Falls back honestly (D3) when no
            coordinator thread is reachable — never a fabricated card. */}
          <TicketProposals
            projectId={projectId}
            threadId={proposalThreadId}
            manager={structuringManager}
            onExecuted={onProposalExecuted}
            issuesHref={issuesHref}
          />

          {/* ISI-5536 (E2) — decision_request cards on the ticket surface. Same thread
            seam as the proposals above; renders the DecisionCard the Inbox row uses.
            Silent until an agent actually asks (anti-nag); answering re-dispatches the
            raising agent, so re-sync the children on a decision. */}
          <TicketDecisions
            projectId={projectId}
            threadId={proposalThreadId}
            onDecided={onProposalExecuted}
          />

          {/* S2 — the ticket's sub-tickets, rendered through the shared SubTicketTree
            (story 8.17): a parent → sub-ticket hierarchy that reads identically to
            the Kanban/List views, lazy-loading deeper levels on expand. */}
          <SubTickets
            state={childrenState}
            issuesHref={issuesHref}
            tree={tree}
            onTreeKeyDown={treeKeyDown}
          />

          {/* S3 (ISI-4449) — the agent-run → GitHub-style comment renderer. Each
            comment renders as a run bubble (avatar spine + header + run meta
            strip + body + trace ribbon); status moves and change refs stay as
            thin timeline rows, chronologically interleaved (GitHub's own model),
            newest last. */}
          <section className="card" data-testid="detail-activity">
            <h2>Activity</h2>
            {/* ISI-7888: the [ Conversation | All activity ] segmented control -
              Conversation default, choice persisted per user (ISI-7861 para-5). */}
            <FeedModeToggle mode={feedMode} onChange={setFeedMode} />
            {activity.length === 0 && !dispatchWatch ? (
              <p className="muted" data-testid="detail-activity-empty">
                No activity yet.
              </p>
            ) : (
              <ul className="ksq-activity-list">
                {feedBlocks.map((block, i) => {
                  if (block.kind === "notice") {
                    const scope = `notice.${runCommentKey(
                      block.item.who,
                      block.item.at,
                      block.item.comment?.body ?? "",
                    )}`;
                    return (
                      <SystemNoticeCard
                        key={`notice-${i}`}
                        item={block.item}
                        scopeId={scope}
                      />
                    );
                  }
                  if (block.kind === "activity") {
                    const first = block.items[0]?.at ?? "";
                    const last = block.items[block.items.length - 1]?.at ?? "";
                    return (
                      <ActivityGroupChip
                        key={`group-${i}`}
                        items={block.items}
                        scopeId={`activity.${first}.${last}`}
                      />
                    );
                  }
                  return (
                    <ActivityRow
                      key={`${block.item.kind}-${i}`}
                      item={block.item}
                      runMeta={runMeta}
                      projectId={projectId}
                      liveSteps={liveThinking}
                      streamRunId={streamRunId}
                    />
                  );
                })}
                {/* ISI-4881 (S3): the placeholder run bubble lands at the tail — where
                  the real RunCommentCard eventually renders (activity is newest-last),
                  so there is no layout jump on hand-off. Appears within a frame of the
                  dispatch 200, before any Run row exists (board OQ1: card + status line). */}
                {dispatchWatch && dispatch && (
                  <DispatchPendingCard
                    watch={dispatchWatch}
                    agentName={dispatch.agent}
                  />
                )}
                {/* ISI-5196 (S5): the ISI-5174 "an agent is working…" pill, ported to
                  the ticket view. Rides the SAME dispatchWatch SSE bus (no second
                  stream / no polling, AC4); its working label carries the current
                  step verb the live `thinking` rows report ("… is editing X…"),
                  and it resolves to "replied" / "could not respond" on the honest
                  ladder's terminal state. */}
                {dispatchWatch && dispatch && (
                  <li className="ksq-activity ksq-activity--working">
                    <TicketWorkingIndicator
                      view={ticketWorkingView(
                        dispatch.agent,
                        dispatchWatch.state,
                        dispatchWatch.thinking,
                      )}
                    />
                  </li>
                )}
              </ul>
            )}

            {/* ISI-7095 (ISI-7088) — two-phase comment UI: the run sub-step
              firehose no longer inlines into the thread above (ISI-7094 tags it
              kind='progress' and the default read drops it). It surfaces HERE,
              under one "Activity (N events)" expander grouped per run, collapsed
              by default — so the summary leads and the log is one click away. */}
            <RunActivityLog workItemId={thread.workItemId} />

            {/* ISI-4918 (S7 of ISI-4853): the ISI-4495 "▶ Agent re-triggered" receipt is
              FOLDED INTO the honest ladder above — a plain comment that re-dispatches a
              parked ticket now seeds the same DispatchPendingCard (Queued → Picking up…
              → Working…) the explicit-assign path uses, so there is ONE coherent run
              signal, never a static line competing with the live card. */}

            {/* S4 — the human comment composer (ISI-4454) no longer lives at the
              tail of this scrolling Activity card: ISI-5157 lifts it into a bar
              docked to the bottom of the view (below), so it is always reachable
              on a long ticket. Same <Composer>, only its position changed. */}
          </section>
        </div>

        {/* ---- Right rail: pinned Properties + Sub-tickets status + Run & trace ---- */}
        <aside className="ksq-ticket-detail__side">
          <section className="card" data-testid="detail-properties">
            <h2>Properties</h2>
            <dl className="ksq-proplist">
              <dt className="muted">Project</dt>
              <dd data-testid="prop-project">
                <code className="ksq-ticket-id">{projectId}</code>
              </dd>

              <dt className="muted">Status</dt>
              <dd>
                {/* ISI-4495 board ask: the detail page can MOVE the ticket — the
                  guard-limited select (same allowedTargets adjacency as the
                  kanban drag), one PATCH /state per move. */}
                <StatusControl
                  state={thread.state}
                  workItemId={thread.workItemId}
                  canEdit={canComment(role)}
                  onMoved={onCommentPosted}
                />
              </dd>

              {/* Phase is the honest lifecycle affordance (FR-7 / ISI-4487): the ticket's
                working phase, folding the legacy engine lanes. A legacy ticket on an
                intake/terminal lane (or a non-coordinator team) sits on NO phase — we say
                "— no phase", never fabricate a "Design". */}
              <dt className="muted">Phase</dt>
              <dd data-testid="prop-phase">
                {(() => {
                  const phase = workingPhaseOf(thread.state);
                  return phase ? (
                    <span className="ksq-chip">{STATUS_META[phase].label}</span>
                  ) : (
                    <span className="muted">— no phase</span>
                  );
                })()}
              </dd>

              <dt className="muted">Assignee</dt>
              <dd>
                {/* ISI-4495 board ask / ISI-4567 §2.2: on a backlog OR unclaimed
                  todo ticket the squad roster dropdown chains the dispatch verb
                  (assign == start, ADR-0022 / ISI-4501 semantics — todo re-assigns
                  in place, pre-claim); elsewhere the holder renders read-only with
                  the requested agent surfaced pre-claim (§2.4). */}
                <AssigneeControl
                  state={thread.state}
                  holder={thread.holder}
                  requestedAgent={thread.requestedAgent}
                  workItemId={thread.workItemId}
                  canEdit={canComment(role)}
                  onAssigned={onCommentPosted}
                  dispatchWatch={dispatchWatch}
                  onDispatched={(agent) =>
                    setDispatch({ agent, at: Date.now() })
                  }
                />
              </dd>

              {/* Priority / Work mode / Parent / Labels are not carried by the M1.5
                read model yet — render an honest em-dash, not a guess (FR-I3). */}
              <dt className="muted">Priority</dt>
              <dd data-testid="prop-priority">
                <span className="muted">—</span>
              </dd>

              <dt className="muted">Work mode</dt>
              <dd data-testid="prop-workmode">
                <span className="muted">—</span>
              </dd>

              {/* ISI-5312 (impl of ISI-5311): on a sub-ticket the Parent row is now a
                quick link UP to the parent (title + status pill); a root ticket keeps
                the honest em-dash. Resolved frontend-only from the Project card list. */}
              <dt className="muted">Parent</dt>
              <dd data-testid="prop-parent">
                <ParentLink state={parentLink} issuesHref={issuesHref} />
              </dd>

              <dt className="muted">Labels</dt>
              <dd data-testid="prop-labels">
                <span className="muted">—</span>
              </dd>

              {thread.blockedReason && (
                <>
                  <dt className="muted">Blocked</dt>
                  <dd>{thread.blockedReason}</dd>
                </>
              )}
            </dl>
          </section>

          <SubTicketStatusCard
            state={childrenState}
            issuesHref={issuesHref}
            onAdd={() => setAddingSub(true)}
          />

          <section className="card" data-testid="detail-run-trace">
            <h2>Agent run &amp; trace</h2>
            {thread.runId ? (
              <div className="agent-run-trace-list">
                {/* ISI-4962: agent name + run deep-link rows. displayName strips the
                  agent:/user: principal prefix (ISI-4567) and "" degrades to
                  "unknown" — never a fabricated agent. */}
                <AgentRunTraceItem
                  runId={thread.runId}
                  agentName={displayName(thread.holder)}
                />
                {/* The Dynatrace deep-link renders here once the OBS contract
                  (OBSERVABILITY_TRACE_URL + ksquad.work_item.ref) lands. Deferred. */}
                <p className="muted" data-testid="detail-trace-pending">
                  End-to-end trace deep-link coming with the observability
                  wiring.
                </p>
              </div>
            ) : (
              <p className="muted">No run linked yet.</p>
            )}
          </section>
        </aside>
      </div>

      {/* ISI-5157 (board ask #3) — the comment + assign composer docked to the
          bottom of the ticket-detail view, always visible on a long ticket.
          `position: sticky; bottom: 0` (tickets.css) keeps it pinned to the
          viewport bottom while the activity scrolls beneath, and it settles below
          the newest activity at the end. This is the SAME <Composer> that used to
          sit at the Activity tail — the ISI-4567 comment+assign contract, the
          ISI-4853 dispatch ladder and the ISI-5159 @-mention → assign all move
          with it untouched; only its position changed. */}
      <footer
        ref={dockRef}
        className="ksq-ticket-detail__dock"
        data-testid="detail-composer-dock"
      >
        <div className="ksq-ticket-detail__dock-inner">
          <Composer
            projectId={projectId}
            workItemId={thread.workItemId}
            canComment={canComment(role)}
            onOptimisticAppend={(c) => setPending((prev) => [...prev, c])}
            onPosted={onCommentPosted}
            onDispatched={(agent) => setDispatch({ agent, at: Date.now() })}
            dispatchWatch={dispatchWatch}
            dispatchAgent={dispatch?.agent ?? ""}
            reTriggerAgent={thread.requestedAgent ?? thread.assignee ?? ""}
            runId={thread.runId}
            runState={thread.state}
          />
        </div>
      </footer>

      {/* ISI-5157 (board ask #1) — jump-to-bottom FAB, fixed bottom-right, riding
          just above the docked composer. Shown only while content sits below the
          fold; smooth-scrolls the page to the newest activity (instant under
          prefers-reduced-motion). A real focusable button, pulled from the tab
          order and hidden from AT while off-screen. */}
      <button
        type="button"
        className="ksq-jump-fab"
        data-testid="detail-jump-bottom"
        data-visible={showJump}
        aria-label="Scroll to latest"
        aria-hidden={!showJump}
        tabIndex={showJump ? 0 : -1}
        onClick={jumpToBottom}
      >
        <svg
          width="20"
          height="20"
          viewBox="0 0 20 20"
          aria-hidden="true"
          focusable="false"
        >
          <path
            d="M10 3.5v11m0 0l4.5-4.5M10 14.5L5.5 10"
            fill="none"
            stroke="currentColor"
            strokeWidth="1.8"
            strokeLinecap="round"
            strokeLinejoin="round"
          />
        </svg>
      </button>

      {addingSub && (
        <CreateTicketSheet
          projectId={projectId}
          // Sub-ticket mode (ISI-4504): parent pre-filled + locked to this ticket
          // so an untouched form still files a CHILD, never a top-level item.
          parents={[]}
          fixedParent={selfAsParent}
          onCreated={() => {
            onChildCreated();
          }}
          onClose={() => setAddingSub(false)}
        />
      )}
    </>
  );
}

/**
 * Right-rail "Sub-tickets status" card (ISI-4447 S1): the board's "status of the
 * sub tickets" — a proportional progress bar + three count tiles (done /
 * in-progress / todo) + an Add sub-ticket affordance. Honest empty/absent states
 * mirror the main list (never a fabricated roll-up).
 */
function SubTicketStatusCard({
  state,
  issuesHref,
  onAdd,
}: {
  state: ChildrenState;
  // ISI-5312 (impl of ISI-5311): deep-links each child quick link to its ticket.
  issuesHref: string;
  onAdd: () => void;
}) {
  return (
    <section className="card" data-testid="detail-subticket-status">
      <h2>Sub-tickets status</h2>
      {state.kind === "loading" ? (
        <p className="muted">Loading…</p>
      ) : state.kind === "not-available" ? (
        <p className="muted">Sub-ticket read model not available here.</p>
      ) : state.kind === "error" ? (
        <p className="muted">
          Unavailable (HTTP {state.status || "network error"}).
        </p>
      ) : (
        <>
          <StatusRollup items={state.items} />
          {/* ISI-5312 (impl of ISI-5311): the DOWN-edge — each sub-ticket as a rail
              quick link with its status pill at a glance, so a parent shows child
              progress without opening each one (Paperclip's right-panel pattern).
              Clicking navigates to the child. The main-column tree stays the full
              expandable hierarchy; this rail list is the flat at-a-glance roll-up. */}
          <SubTicketQuickLinks items={state.items} issuesHref={issuesHref} />
        </>
      )}
      <button
        type="button"
        className="ksq-btn ksq-subticket-add"
        data-testid="detail-add-subticket"
        onClick={onAdd}
      >
        + Add sub-ticket
      </button>
    </section>
  );
}

/**
 * ISI-5312 (impl of ISI-5311): the rail sub-ticket quick links — each child as a
 * clickable row with its status pill at a glance. Empty list renders nothing (the
 * roll-up above already states "0 of 0 done"), so a childless ticket stays clean.
 * Reuses the SAME StatusChip + link affordances as the Parent link and the
 * main-column tree rows, so the hierarchy reads as one system in the rail.
 */
function SubTicketQuickLinks({
  items,
  issuesHref,
}: {
  items: WorkItem[];
  issuesHref: string;
}) {
  if (items.length === 0) return null;
  return (
    <ul className="ksq-rail-links" data-testid="detail-subticket-links">
      {items.map((it) => (
        <li key={it.id} className="ksq-rail-link-row">
          <a
            className="ksq-rail-link"
            data-testid="detail-subticket-link"
            href={`${issuesHref}/${encodeURIComponent(it.id)}`}
            title={it.title}
          >
            <span className="ksq-rail-link__title">{it.title}</span>
            <StatusChip state={it.state} />
          </a>
        </li>
      ))}
    </ul>
  );
}

function StatusRollup({ items }: { items: WorkItem[] }) {
  const s = subTicketStatus(items);
  const pct = (n: number) => (s.total === 0 ? 0 : (n / s.total) * 100);
  return (
    <>
      <p className="muted" data-testid="detail-subticket-summary">
        {s.done} of {s.total} done
      </p>
      <div
        className="ksq-progress"
        role="progressbar"
        aria-valuenow={s.done}
        aria-valuemin={0}
        aria-valuemax={s.total}
        aria-label="Sub-tickets done"
        data-testid="detail-progressbar"
      >
        {s.total > 0 && (
          <>
            <span
              className="ksq-progress__seg ksq-progress__seg--done"
              style={{ width: `${pct(s.done)}%` }}
            />
            <span
              className="ksq-progress__seg ksq-progress__seg--inprogress"
              style={{ width: `${pct(s.inProgress)}%` }}
            />
            <span
              className="ksq-progress__seg ksq-progress__seg--todo"
              style={{ width: `${pct(s.todo)}%` }}
            />
          </>
        )}
      </div>
      <ul className="ksq-count-tiles">
        <li className="ksq-count-tile" data-testid="detail-count-done">
          <span className="ksq-count-tile__n">{s.done}</span>
          <span className="ksq-count-tile__label muted">Done</span>
        </li>
        <li className="ksq-count-tile" data-testid="detail-count-inprogress">
          <span className="ksq-count-tile__n">{s.inProgress}</span>
          <span className="ksq-count-tile__label muted">In progress</span>
        </li>
        <li className="ksq-count-tile" data-testid="detail-count-todo">
          <span className="ksq-count-tile__n">{s.todo}</span>
          <span className="ksq-count-tile__label muted">Todo</span>
        </li>
      </ul>
    </>
  );
}

function SubTickets({
  state,
  issuesHref,
  tree,
  onTreeKeyDown,
}: {
  state: ChildrenState;
  issuesHref: string;
  // ISI-5284 (WS-4): the shared 8.17 tree controller (childrenCache + expand set),
  // owned by TicketBody so an expand lazy-loads deeper children in place.
  tree: TreeController;
  onTreeKeyDown: (evt: React.KeyboardEvent<HTMLDivElement>) => void;
}) {
  return (
    <section className="card" data-testid="detail-subtickets">
      <h2>Sub-tickets</h2>
      {state.kind === "loading" ? (
        <p className="muted" data-testid="detail-subtickets-loading">
          Loading sub-tickets…
        </p>
      ) : state.kind === "not-available" ? (
        <p className="muted">Sub-ticket read model not available here.</p>
      ) : state.kind === "error" ? (
        <p className="muted">
          Sub-tickets unavailable (HTTP {state.status || "network error"}).
        </p>
      ) : state.items.length === 0 ? (
        <p className="muted" data-testid="detail-subtickets-empty">
          No sub-tickets.
        </p>
      ) : (
        <>
          <p className="muted" data-testid="detail-subtickets-progress">
            {subTicketProgress(state.items).done} of{" "}
            {subTicketProgress(state.items).total} done
          </p>
          {/* The shared SubTicketTree (story 8.17): each root child is a tree node
              with a disclosure caret + child-count badge; expanding lazy-loads that
              parent's direct children one indented level down. READ + NAVIGATE only
              (R6) — the detail surface never mutates a node here. */}
          <div
            className="ksq-subticket-tree"
            data-testid="detail-subticket-tree"
            onKeyDown={onTreeKeyDown}
          >
            {state.items.map((it) => (
              <TicketNode
                key={it.id}
                item={it}
                depth={0}
                tree={tree}
                renderNode={renderSubTicketNode(issuesHref)}
              />
            ))}
          </div>
        </>
      )}
    </section>
  );
}

/**
 * The per-node renderer the SubTicketTree calls back with (item, its disclosure
 * toggle, depth). One sub-ticket row: the caret (when the item has children), a
 * deep-link to the ticket, and its lane chip — the SAME link + chip the old flat
 * list drew, so the row reads unchanged while gaining the tree affordance.
 */
function renderSubTicketNode(issuesHref: string) {
  return function SubTicketNodeRow(
    item: WorkItem,
    toggle: React.ReactNode,
    _depth: number,
  ) {
    return (
      <div className="ksq-subticket-row" data-testid="detail-subticket">
        {toggle}
        <a href={`${issuesHref}/${encodeURIComponent(item.id)}`}>
          {item.title}
        </a>
        <span className="ksq-chip ksq-chip--state">
          {stateLabel(item.state)}
        </span>
      </div>
    );
  };
}

export default TicketDetail;
