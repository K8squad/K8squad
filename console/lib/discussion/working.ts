// Dispatch working-state (ISI-5174) — the room's "an agent is working…" affordance.
//
// From ISI-5173 (Henrik): posting an @-mention gave NO visible signal that an
// agent was dispatched and is running, so the room "felt like a forum / personal
// notes". The reply-capability fix (ISI-5138 / deploy ISI-5152) makes agents
// eventually reply, but a run takes time; without an interim affordance the room
// still reads as dead. This module is the PURE state machine behind that
// affordance: given the human's own post and the messages already flowing over
// the ONE 8.2 SSE channel (liveFeed.ts), it tracks a per-(message,agent) working
// entry through `working → replied | failed`.
//
// It is deliberately transport-free and opens NO second status stream (§13 "one
// bus, no polling"): the working state is SEEDED optimistically from the post the
// human just made and RESOLVED by the agent's reply landing in-thread over the
// same channel every other live surface rides, or EXPIRED to a failure state by a
// caller-supplied clock. That honors ISI-5174 AC4 ("reuse the run-status source
// rather than a parallel one") — we add no parallel EventSource — while staying
// FE/UX-only: the reply transport itself is ISI-5138/ISI-5152.
//
// Correlation note: postMessage does not return the minted run id (dispatch is a
// server-side decision keyed by (messageId, agent) AFTER the post commits — see
// internal/discussion/dispatch.go), and the roster DTO carries the agent NAME,
// not the object UID the team-status stream keys by (internal/apiserver/org.go
// AgentStatusDelta.AgentID). So the reliable FE-side signals are (1) the set of
// dispatchable agents the post @-mentions — computed here the same way the
// backend resolves them — and (2) the agent's reply arriving in-thread, matched
// by author identity. Both are pure functions of data the console already holds.

import type { Message } from "./types";

/**
 * The lifecycle of one dispatch working entry surfaced in the room. ISI-7772
 * splits the old terminal failure claim: a timed-out seat with NO proof the
 * run actually failed is `waiting` (an honest "hasn't replied yet" — the
 * agent may never have been dispatched at all); `failed` stays reserved for
 * surfaces that can PROVE the run failed (the ticket ladder's real run
 * state).
 */
export type WorkingPhase = "working" | "replied" | "failed" | "waiting";

/**
 * One tracked dispatch: a specific agent the human's post @-mentioned, and the
 * phase of its (optimistically assumed) run. `key` is the stable render key
 * `${messageId}:${agentNameLower}` — one entry per (triggering message, agent),
 * mirroring the backend's one-dispatch-per-(messageId, agent) de-dupe guardrail.
 */
export interface DispatchWatch {
  key: string;
  /** The dispatched agent's roster name (the @-mention token / display identity). */
  agentName: string;
  /** The message whose posting dispatched the agent (the render anchor). */
  messageId: string;
  phase: WorkingPhase;
  /** Epoch ms when the watch was seeded — the clock the failure timeout reads. */
  since: number;
  /**
   * ISI-7772 (humane failure surface): the agent's REAL live-run state off
   * the overview presence feed, stamped by applyLivePresence. "queued"
   * (waiting for an endpoint slot) renders its own honest seat copy instead
   * of the generic working label. Meaningful only while phase is "working".
   */
  live?: "queued" | "running";
}

/** A minimal roster row (name + optional status) — the dispatch-eligibility input. */
export interface DispatchRosterAgent {
  id: string;
  name: string;
  status?: string;
}

// A paused or blocked agent is never auto-dispatched (the backend's opt-out
// guardrail, dispatch.go). We mirror that here so the affordance never promises
// work from an agent the server would skip.
const NON_DISPATCHABLE: ReadonlySet<string> = new Set(["paused", "blocked"]);

// The backend caps an EXPLICIT @-mention post's fan-out at
// maxMentionDispatchPerMessage=5 (dispatch.go rate/cost guardrail). We cap the
// optimistic affordance identically so it never shows more working rows than the
// server would actually dispatch for a mention post.
const MAX_DISPATCH_PER_MESSAGE = 5;

function isDispatchable(agent: DispatchRosterAgent): boolean {
  const s = (agent.status ?? "").toLowerCase();
  return !NON_DISPATCHABLE.has(s);
}

/** Escape a roster name for use inside a RegExp (names may carry `-` etc.). */
function escapeRegExp(s: string): string {
  return s.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
}

/** Options for {@link dispatchTargets} — the one bit the backend routes on that
 * the body+audience+roster don't carry: who authored the triggering post. */
export interface DispatchOptions {
  /**
   * True ⇒ the triggering post was authored by an agent (provenance
   * `authorAgentId` present). No longer load-bearing since ISI-8106 — bare
   * party posts seed nobody for EITHER author kind — but kept for API
   * stability. Defaults to false.
   */
  authoredByAgent?: boolean;
}

/** Dispatchable roster agents the body @-mentions, roster order, de-duped.
 * No cap applied here — the caller caps per routing mode. */
function mentionedTargets(
  body: string,
  roster: readonly DispatchRosterAgent[],
): string[] {
  const out: string[] = [];
  for (const agent of roster) {
    if (!isDispatchable(agent)) continue;
    const re = new RegExp(
      `(^|[^A-Za-z0-9_-])@${escapeRegExp(agent.name)}(?![A-Za-z0-9_-])`,
      "i",
    );
    if (re.test(body)) out.push(agent.name);
  }
  return out;
}

/**
 * Resolve the set of agent NAMES a post dispatches, the same way the backend
 * does (dispatch.go). Routing modes:
 *   - `direct:{agentId}` — ONLY that target, body @-mentions ignored;
 *   - party WITH @-mentions — each @-mentioned dispatchable agent, capped at
 *     maxMentionDispatchPerMessage=5;
 *   - party, NO @-mention — nobody (ISI-8106, WS-1 of ISI-8105: the console no
 *     longer mirrors the server's bare-party broadcast; an optimistic
 *     whole-roster watch storm made ANY plain comment fake a live run. The
 *     server MAY still broadcast a human bare-party post (ISI-5265/ISI-7770) —
 *     that genuinely-live run surfaces through the presence-confirmed composer
 *     lock, never optimistic seeds).
 * Paused/blocked agents are skipped and each fan-out is capped, mirroring the
 * server guardrails. Matching is case-insensitive and de-duped, order preserved.
 *
 * NOTE: the ISI-5283 multi-mention→coordinator routing (a party post resolving
 * 2+ @-mentions dispatches the Team coordinator ONCE, not each agent) is NOT
 * modeled here — the console roster DTO (RosterAgentDTO) carries no coordinator
 * flag, so the FE cannot name the coordinator the server would pick. The working
 * affordance therefore over-shows for that specific case; a wrong name is worse
 * than an extra row, so we keep the mentioned-agent rows rather than guess.
 */
export function dispatchTargets(
  body: string,
  audience: string | undefined,
  roster: readonly DispatchRosterAgent[],
  opts?: DispatchOptions,
): string[] {
  // Direct audience (`direct:{agentId}` — the roster id, which mirrors name):
  // exactly that agent, and only if dispatchable. The body's @-mentions are
  // irrelevant for a direct post (the server dispatches the target alone).
  const direct = audience?.startsWith("direct:")
    ? audience.slice("direct:".length)
    : null;
  if (direct) {
    const target = roster.find(
      (a) => a.id.toLowerCase() === direct.toLowerCase() && isDispatchable(a),
    );
    return target ? [target.name] : [];
  }

  // Party post WITH @-mentions: every dispatchable roster agent the body
  // @-mentions, capped at the per-message mention cap. We test each roster name
  // against the body rather than parsing free tokens, so a name carrying allowed
  // punctuation still matches and a non-roster @token is ignored.
  const mentioned = mentionedTargets(body, roster);
  if (mentioned.length > 0) {
    return mentioned.slice(0, MAX_DISPATCH_PER_MESSAGE);
  }

  // Party post with NO @-mention seeds NOBODY (ISI-8106, WS-1 of ISI-8105).
  // The pre-fix model broadcast a working watch to the whole dispatchable
  // roster here, so ANY plain comment optimistically faked a live run — and a
  // bare post has no agent to correlate a reply against, so those watches
  // could only age out, latching the composer's "run in progress" lock for
  // the full WORKING_TIMEOUT_MS (the ISI-8105 repro). The server may still
  // broadcast-dispatch a HUMAN bare-party post (ISI-5265/ISI-7770 — a
  // server-side decision the console cannot confirm at post time); when it
  // does, the genuinely-live run surfaces the honest way — the
  // presence-confirmed composer lock (hasConfirmedLiveWork), the roster's
  // live rows, in-thread thinking frames, and the run-ended refetch — never
  // an optimistic watch storm.
  if (opts?.authoredByAgent) return [];
  return [];
}

/** The stable per-(message, agent) render key. */
export function watchKey(messageId: string, agentName: string): string {
  return `${messageId}:${agentName.toLowerCase()}`;
}

/**
 * Seed a `working` watch per dispatched agent for a just-posted message,
 * idempotent by key (re-seeding the same (message, agent) never duplicates or
 * resets an already-tracked entry). Input list is not mutated.
 */
export function seedWatches(
  existing: readonly DispatchWatch[],
  seed: { messageId: string; agentNames: readonly string[]; now: number },
): DispatchWatch[] {
  if (seed.agentNames.length === 0) return existing.slice();
  const have = new Set(existing.map((w) => w.key));
  const next = existing.slice();
  for (const name of seed.agentNames) {
    const key = watchKey(seed.messageId, name);
    if (have.has(key)) continue;
    have.add(key);
    next.push({
      key,
      agentName: name,
      messageId: seed.messageId,
      phase: "working",
      since: seed.now,
    });
  }
  return next;
}

/** True when a message was authored by an agent (provenance is server-stamped). */
function isAgentAuthored(m: Message): boolean {
  return typeof m.authorAgentId === "string" && m.authorAgentId !== "";
}

/**
 * Resolve `working` watches when an agent's reply lands in-thread. The reply is
 * matched to a watch by author identity (`authorPrincipal` === the dispatched
 * agent name, case-insensitive) — the reliable FE-side correlation, since the
 * minted run id never reaches the console. As a fallback for the common single
 * @-mention turn, when the author matches no tracked name but EXACTLY ONE watch
 * is still `working`, that lone watch is resolved (a reply arrived, and there is
 * only one thing it can be answering). A human-authored message never resolves
 * anything. Input list is not mutated.
 */
export function applyReply(
  existing: readonly DispatchWatch[],
  message: Message,
): DispatchWatch[] {
  if (!isAgentAuthored(message)) return existing.slice();
  const principal = (message.authorPrincipal ?? "").toLowerCase();
  const active = existing.filter((w) => w.phase === "working");
  if (active.length === 0) return existing.slice();

  const byName = active.filter((w) => w.agentName.toLowerCase() === principal);
  let resolve: ReadonlySet<string>;
  if (byName.length > 0) {
    resolve = new Set(byName.map((w) => w.key));
  } else if (active.length === 1) {
    resolve = new Set([active[0].key]);
  } else {
    return existing.slice(); // ambiguous — let the timeout decide
  }

  return existing.map((w) =>
    resolve.has(w.key) ? { ...w, phase: "replied" as const } : w,
  );
}

/**
 * Resolve `working` watches when a run's FINAL comment echo arrives over the
 * project bus (a bridged `ticket_comment`, ISI-7485): the agent did answer —
 * its terminal recap is the response even when no in-thread reply ever posts.
 * Correlation mirrors applyReply exactly (author identity, run-stamped
 * `agent:{name}` prefix stripped, case-insensitive; lone-working fallback), so
 * the two resolution paths can never disagree about which watch a given agent
 * resolves. Input list is not mutated.
 */
export function applyAuthorReply(
  existing: readonly DispatchWatch[],
  author: string,
): DispatchWatch[] {
  const name = (author ?? "").replace(/^agent:/, "").toLowerCase();
  if (!name) return existing.slice();
  const active = existing.filter((w) => w.phase === "working");
  if (active.length === 0) return existing.slice();

  const byName = active.filter((w) => w.agentName.toLowerCase() === name);
  let resolve: ReadonlySet<string>;
  if (byName.length > 0) {
    resolve = new Set(byName.map((w) => w.key));
  } else if (active.length === 1) {
    resolve = new Set([active[0].key]);
  } else {
    return existing.slice(); // ambiguous — let the timeout decide
  }

  return existing.map((w) =>
    resolve.has(w.key) ? { ...w, phase: "replied" as const } : w,
  );
}

/**
 * ISI-7772 (humane failure surface): the per-agent presence map
 * applyLivePresence reads — keyed by agent name (any case), each entry naming
 * that agent's current live-run state. "queued" includes runs waiting for an
 * endpoint slot (WaitingForEndpointSlot), the state a serialized multi-seat
 * fan-out leaves later seats in.
 */
export interface LivePresenceMap {
  /** Per-agent live-run presence keyed by agent name (any case). */
  [agentName: string]: { state: "queued" | "running" } | undefined;
}

/**
 * Stamp each `working` watch with the agent's REAL live-run state from the
 * per-agent presence map the room already holds (lib/overview liveRuns — the
 * same feed watchStillLive probes). A queued seat renders its own honest copy
 * ("queued behind the endpoint gate…"); absence from the map clears the stamp
 * (unknown state). Input list is not mutated.
 */
export function applyLivePresence(
  existing: readonly DispatchWatch[],
  byName: Readonly<LivePresenceMap> | null | undefined,
): DispatchWatch[] {
  if (!byName) return existing.slice();
  return existing.map((w) => {
    if (w.phase !== "working") return w;
    const p = byName[w.agentName] ?? byName[w.agentName.toLowerCase()];
    const live = p ? p.state : undefined;
    if (w.live === live) return w;
    return { ...w, live };
  });
}

/**
 * Expire `working` watches older than `timeoutMs` to `waiting` ("agent hasn't
 * replied yet"), so the room never leaves a working indicator spinning forever
 * when a run dies or never posts back (ISI-5174 AC3). Pure in `now`: the caller
 * owns the clock (a component timer), which keeps this trivially testable.
 * Input list is not mutated.
 *
 * ISI-7772 (humane failure surface): the timeout is NOT proof of failure — a
 * never-dispatched agent and a dead run time out identically, and the room
 * cannot tell them apart — so the seat now states the honest thing ("hasn't
 * replied yet") instead of blaming the agent with a "could not respond"
 * failure claim it never had evidence for. Provable failure stays the ticket
 * ladder's job (real run state) and the thread's failure notice (ISI-7772
 * server side).
 *
 * ISI-7483 (queued ≠ failed): a wall-clock timeout alone cannot distinguish "the
 * run died" from "the run is honestly QUEUED" — a multi-seat dispatch serialized
 * behind a busy single-slot BYO endpoint makes every later seat wait far past
 * any fixed timeout while its run is alive and holding a FIFO queue position,
 * and expiring those seats to "could not respond" is a lie (the live
 * repro: four seats queued 47+ minutes behind a leaked slot). The optional
 * `stillLive` probe is the escape hatch: when it can PROVE the watch's agent
 * still has a live run (per-agent presence off the overview feed, where "queued"
 * includes WaitingForEndpointSlot), the watch stays `working` — honest "still
 * waiting", never a false failure. The probe is false on absent data (no
 * presence feed ⇒ the pre-ISI-7483 wall-clock behavior, unchanged).
 */
export interface ExpireStaleOptions {
  /**
   * ISI-7483: prove this watch's agent still holds a live (queued or running)
   * run. True ⇒ the timed-out watch is KEPT as `working` instead of being
   * expired to `failed`. Absent ⇒ pure wall-clock expiry (legacy behavior).
   */
  stillLive?: (w: DispatchWatch) => boolean;
}

export function expireStale(
  existing: readonly DispatchWatch[],
  now: number,
  timeoutMs: number,
  opts?: ExpireStaleOptions,
): DispatchWatch[] {
  const stillLive = opts?.stillLive;
  return existing.map((w) => {
    if (w.phase !== "working" || now - w.since < timeoutMs) return w;
    if (stillLive?.(w) === true) return w; // provably queued/running — keep waiting honestly
    return { ...w, phase: "waiting" as const, live: undefined };
  });
}

/** Group watches by their triggering message id, for per-message rendering. */
export function groupByMessage(
  watches: readonly DispatchWatch[],
): Record<string, DispatchWatch[]> {
  const out: Record<string, DispatchWatch[]> = {};
  for (const w of watches) {
    (out[w.messageId] ??= []).push(w);
  }
  return out;
}

/** True when any watch is still active — the room-level "something is working" bit. */
export function hasActiveWork(watches: readonly DispatchWatch[]): boolean {
  return watches.some((w) => w.phase === "working");
}

/**
 * ISI-8106 (WS-1 of ISI-8105): the composer busy-bit — a watch counts only
 * while its agent is CONFIRMED live by the per-agent presence feed
 * (`liveRuns`, the same name-keyed map applyLivePresence/watchStillLive
 * read). The optimistic seed alone must NOT latch the lock: a plain comment
 * seeds watches the console cannot confirm were ever dispatched, and the
 * name-keyed reply correlation can miss, so the pre-fix hasActiveWork(working)
 * lock latched "an agent run is in progress" for the full WORKING_TIMEOUT_MS
 * — longer while name-keyed presence happened to hold. FAIL OPEN: an absent
 * feed, an idle agent, or an unconfirmed watch all read as "not locked" — the
 * composer stays usable, and the banner shows only while a run genuinely
 * executes.
 */
export function hasConfirmedLiveWork(
  watches: readonly DispatchWatch[],
  byName: Readonly<LivePresenceMap> | null | undefined,
): boolean {
  if (!byName) return false;
  // Harden the agent-name join (ISI-8106, (c)): the feed is keyed by roster
  // name and the watch by the mention-resolved roster name — normalize BOTH
  // sides to lowercase so a display-case drift ("John" vs "john") can never
  // wedge the lock in either direction.
  const norm = new Map<string, { state: "queued" | "running" } | undefined>();
  for (const k of Object.keys(byName)) norm.set(k.toLowerCase(), byName[k]);
  return watches.some((w) => {
    if (w.phase !== "working") return false;
    const p = norm.get(w.agentName.toLowerCase());
    return p?.state === "queued" || p?.state === "running";
  });
}

/**
 * ISI-7906 (WS-B of ISI-7893, interrupt affordance): resolve the work-item id of
 * a still-live dispatched run so the composer's interrupt (components/KillRun,
 * work-item scoped) has a target. The minted run id never reaches the console —
 * dispatch is a server-side decision keyed by (messageId, agent) AFTER the post
 * commits (see header + internal/discussion/dispatch.go) — so the FE-side
 * correlation is the active working watch joined to the per-agent overview
 * presence feed by agent NAME (any case), the SAME map applyLivePresence /
 * watchStillLive read. Returns the first active watch's resolved work-item id,
 * or undefined when no live run exposes one yet; the caller then renders the
 * interrupt DISABLED with a tooltip rather than hiding it, so the room never
 * dead-ends with "a run is live and no way to stop it".
 */
export function resolveActiveRunWorkItem(
  watches: readonly DispatchWatch[],
  byName:
    | Readonly<Record<string, { workItem?: string } | undefined>>
    | null
    | undefined,
): string | undefined {
  if (!byName) return undefined;
  for (const w of watches) {
    if (w.phase !== "working") continue;
    const p = byName[w.agentName] ?? byName[w.agentName.toLowerCase()];
    if (p?.workItem) return p.workItem;
  }
  return undefined;
}
