"use client";

// Composer — post a new message or reply-in-thread (AC3). It collects a body,
// an optional in-thread parent, and — since the Discussion Room v2 wire
// widening (ISI-4929, plan §4.1/§4.2) — an optional AUDIENCE: `party` (the
// default, board OQ2) or a direct target picked from the room roster. On
// submit it hands the input to `buildPostBody`, which is the single choke
// point guaranteeing the wire body is `{ body, parentId?, audience? }` and
// NOTHING else — provenance is server-stamped.
//
// @-mentions and #-tickets (plan §4.3, ISI-5167): typing `@` or `#` + a
// fragment pops the MentionPopover, backed by the injected `searchMentions`
// (the ISI-4926 endpoint, which returns both agent AND project-scoped
// work_item suggestions). The trigger scopes the picker: `#` shows only
// work_item (ticket) suggestions; `@` shows the full set (agents lead). Picking
// an AGENT replaces the fragment with the `@Name` mention token; picking a
// WORK_ITEM replaces it with the `#Title` ticket token AND collects a
// structured link ({ workItemId, title }) into the outgoing payload — a LINK,
// never a dispatch (ISI-5165 resolves/drops it server-side). This also fixes
// the prior bug where a work_item picked from the `@` list inserted an `@`
// prefix. When no `searchMentions` prop is wired the composer never pops.
//
// Still a COLLABORATION surface only: no custody verb rides this form.

import { useCallback, useEffect, useRef, useState } from "react";
import {
  buildPostBody,
  canSubmit,
  type ComposerInput,
  type PostMessageBody,
  type TicketReference,
} from "@/lib/discussion/compose";
import type { Audience } from "@/lib/discussion/audience";
import type { MentionSuggestion } from "@/lib/discussion/types";
import {
  mentionFragmentBefore,
  triggerFragmentBefore,
  replaceTriggerFragment,
  type MentionTrigger,
} from "@/lib/mentions";
import {
  matchSlashCommands,
  resolveSlashCommand,
  slashFragment,
  type SlashCommand,
} from "@/lib/discussion/slash";
import {
  MarkdownEditor,
  type MarkdownEditorMode,
} from "@/components/markdown/MarkdownEditor";
import { MentionPopover } from "./MentionPopover";
import { SlashCommandMenu } from "./SlashCommandMenu";
import { KillRun } from "@/components/KillRun";

// The `@`-fragment matcher moved to the shared `lib/mentions` primitive (ISI-5159)
// so the ticket composer reuses the exact same trigger semantics; re-exported here
// for callers that still import it from this module.
export { mentionFragmentBefore };

/** A direct-target option for the audience selector (one roster agent). */
export interface DirectTarget {
  id: string;
  name: string;
}

export interface ComposerProps {
  /** When set, this composer replies in-thread to the given parent message. */
  parentId?: string | null;
  /**
   * Receives the exact wire body — `{ body, parentId?, audience? }`, never any
   * author. The optional second argument (ISI-8108, per the ISI-8107 spec §3)
   * is the Idempotency-Key a HELD comment replays under: minted when the
   * comment is queued and reused on every flush attempt, so a retry racing an
   * already-committed post collapses to that one stored message server-side
   * (internal/discussion/handler.go postMessage replay). The idle path passes
   * no key (unchanged behaviour).
   */
  onPost: (body: PostMessageBody, idemKey?: string) => void | Promise<void>;
  placeholder?: string;
  /**
   * Roster agents offered as direct targets (ISI-4929). Absent/empty ⇒ no
   * audience selector renders and every post is party (the default).
   */
  directTargets?: readonly DirectTarget[];
  /** Mention search backing the `@` popover (ISI-4926 endpoint). */
  searchMentions?: (q: string) => Promise<MentionSuggestion[]>;
  /**
   * Slash-command handler (ISI-5674 WS-D). When wired, a leading `/` opens the
   * command menu and a resolved command (e.g. `/reset`) is INTERCEPTED — passed
   * here by name and NEVER posted as a literal message. Absent ⇒ no command menu
   * and `/`-prefixed text posts verbatim (the pre-WS-D behaviour).
   */
  onCommand?: (name: string) => void;
  /**
   * ISI-7906 (WS-B of ISI-7893, Layer 1b + 2): room-level "an agent run
   * triggered here is live" bit, derived by DiscussionRoom from
   * `hasConfirmedLiveWork(working, liveRuns)` (lib/discussion/working.ts) —
   * PRESENCE-CONFIRMED since ISI-8106 (WS-1 of ISI-8105): only a watch whose
   * agent the overview feed shows genuinely queued/running asserts it, and
   * unconfirmable liveness fails OPEN, so a plain comment can never fake a
   * live run. Since ISI-8108 (WS-2 of ISI-8105) it no longer hard-disables
   * the composer: while true a submit is ACCEPTED and HELD in the
   * client-side queue (see `QueuedComment` below) and posted verbatim when
   * the run ends or is interrupted, so Cancel can still discard a comment
   * that has not left the browser yet. The double-click dedupe the flag
   * originally answered is now carried by the `sending` lock alone.
   * Absent/false ⇒ the composer posts normally.
   */
  activeRun?: boolean;
  /**
   * ISI-7906 (WS-B, Layer 3): the live run's work-item id, resolved by
   * DiscussionRoom from the overview presence feed joined to the active working
   * watch by agent name (lib/discussion/working.ts#resolveActiveRunWorkItem) —
   * the minted run id never reaches the console, so this is the FE-side
   * correlation. When present the interrupt reuses `<KillRun>`; when absent (an
   * agent turn is live but its run has not been identified yet) the interrupt
   * renders DISABLED with a tooltip rather than hiding it, so there is never a
   * "no way to stop it" dead end. Since ISI-8108 the queued rows below key
   * their per-message Interrupt on the same id (flushing the held comments
   * once the kill POST is accepted). Only meaningful while `activeRun` is
   * true.
   */
  interruptWorkItem?: string | null;
}

/**
 * ISI-8108 (WS-2 of ISI-8105): one comment ACCEPTED while a genuine run is
 * live and held client-side instead of posted. `key` is the stable
 * client-side id (list key + test targeting) that doubles as the
 * Idempotency-Key the flush replays under; `body` is the exact wire body
 * captured at submit time, posted verbatim on flush.
 */
export interface QueuedComment {
  key: string;
  body: PostMessageBody;
  /** Enqueue time (ms) — drives the row caption's relative stamp (spec §4). */
  queuedAt: number;
}

let queuedSeq = 0;
function nextQueuedKey(): string {
  queuedSeq += 1;
  return `queued-${queuedSeq}-${Math.random().toString(36).slice(2, 8)}`;
}

// The row caption's relative stamp (ISI-8107 spec §4): "just now" for the
// first minute, then minutes. Coarse on purpose — the caption's job is to set
// the "still held, not yet posted" expectation, not to be a clock.
function queuedSince(at: number): string {
  const s = Math.max(0, Math.floor((Date.now() - at) / 1000));
  if (s < 60) return "just now";
  return Math.floor(s / 60) + "m ago";
}

const MENTION_DEBOUNCE_MS = 200;

export function Composer({
  parentId,
  onPost,
  placeholder,
  directTargets,
  searchMentions,
  onCommand,
  activeRun,
  interruptWorkItem,
}: ComposerProps) {
  const [body, setBody] = useState("");
  // ISI-7906 (WS-B, Layer 1): a real in-flight "sending" lock. Set true before
  // `await onPost`, cleared in `finally` — disables the submit button for the
  // duration of the post round-trip so a rapid multi-click fires exactly ONE
  // message/dispatch (the pre-fix gate at `disabled` was blank-input only, and
  // `submit()` set no flag). ISI-8106 (WS-1 of ISI-8105): the handoff to
  // `activeRun` is no longer optimistic — `onPost` (DiscussionRoom#post) seeds
  // the working watch, but the run only reads as live once the presence feed
  // CONFIRMS the dispatched agent is genuinely queued/running; until then the
  // composer posts normally (fail open) rather than queueing behind a fake
  // "run in progress".
  const [sending, setSending] = useState(false);
  // ISI-8108 (WS-2 of ISI-8105): comments accepted while a genuine run is
  // live, held client-side. `queuedRef` mirrors `queued` so the flush drain
  // and the cancel filter mutate the queue without racing a stale render
  // closure, and `flushingRef` makes the flush single-flight — the drain
  // loop re-reads the ref, so comments queued while a flush is in flight
  // join the SAME drain instead of waiting for another trigger.
  const [queued, setQueued] = useState<QueuedComment[]>([]);
  const queuedRef = useRef<QueuedComment[]>([]);
  const flushingRef = useRef(false);
  const [audience, setAudience] = useState<Audience>({ kind: "party" });
  const [suggestions, setSuggestions] = useState<MentionSuggestion[]>([]);
  const [mentionLoading, setMentionLoading] = useState(false);
  const [activeIndex, setActiveIndex] = useState(0);
  const [mentionOpen, setMentionOpen] = useState(false);
  const [fragment, setFragment] = useState("");
  // Which trigger opened the popover: `@` shows the full result set (agents
  // lead), `#` scopes it to work_item (ticket) suggestions (ISI-5167).
  const [trigger, setTrigger] = useState<MentionTrigger>("@");
  // Ticket links the `#` picker collected — carried into the outgoing payload
  // (a LINK, not a dispatch; ISI-5165 resolves/drops them server-side).
  const [refs, setRefs] = useState<TicketReference[]>([]);
  // Slash-command menu (ISI-5674 WS-D): open while the body is a leading-`/`
  // command context; `commandIndex` is the keyboard-highlighted row. Only when
  // `onCommand` is wired — otherwise `/` text is ordinary and posts verbatim.
  const [commandOpen, setCommandOpen] = useState(false);
  const [commandIndex, setCommandIndex] = useState(0);
  // Write/Preview authoring mode (ISI-5784 WS-4). Lifted here so the slash and
  // mention popovers render only in Write mode (Preview hides the textarea).
  const [composeMode, setComposeMode] = useState<MarkdownEditorMode>("write");
  const commands: SlashCommand[] = commandOpen
    ? matchSlashCommands(slashFragment(body) ?? "")
    : [];
  const caretRef = useRef(0);
  const textareaRef = useRef<HTMLTextAreaElement | null>(null);

  const input: ComposerInput = {
    body,
    parentId: parentId ?? null,
    audience,
    references: refs,
  };
  // ISI-7906 (WS-B, Layer 1) + ISI-8108 (WS-2 of ISI-8105): the button is
  // disabled for a blank body (the original gate) and while a post is in
  // flight (`sending`) — the double-click lock. It is NO LONGER disabled
  // while a run this room triggered is live: a live run means a submit QUEUES
  // (see `submit`), it does not mean the composer locks. A slash command
  // still runs off the open command menu's keyboard path even when the button
  // is down.
  const disabled = !canSubmit(input) || sending;

  // Debounced mention query: fires only while a live trigger fragment is open.
  // A `#` trigger scopes the shown suggestions to work_item (ticket) rows.
  useEffect(() => {
    if (!mentionOpen || !searchMentions || fragment.length < 1) return;
    let alive = true;
    setMentionLoading(true);
    const t = setTimeout(() => {
      searchMentions(fragment)
        .then((results) => {
          if (!alive) return;
          const shown =
            trigger === "#"
              ? results.filter((r) => r.type === "work_item")
              : results;
          setSuggestions(shown);
          setActiveIndex(0);
          setMentionLoading(false);
        })
        .catch(() => {
          if (!alive) return;
          setSuggestions([]);
          setMentionLoading(false);
        });
    }, MENTION_DEBOUNCE_MS);
    return () => {
      alive = false;
      clearTimeout(t);
      setMentionLoading(false);
    };
  }, [fragment, mentionOpen, searchMentions, trigger]);

  const syncMention = (text: string, caret: number) => {
    caretRef.current = caret;
    const frag = triggerFragmentBefore(text, caret);
    if (frag === null || !searchMentions) {
      setMentionOpen(false);
      setFragment("");
      return;
    }
    setTrigger(frag.trigger);
    setFragment(frag.fragment);
    setMentionOpen(true);
  };

  const insertMention = (s: MentionSuggestion) => {
    const el = textareaRef.current;
    const caret = caretRef.current;
    const before = body.slice(0, caret);
    const after = body.slice(caret);
    // Agent → `@Name` mention; work_item → `#Title` ticket token (regardless of
    // which trigger the human typed — this also fixes the prior `@Title` bug).
    const newBefore = replaceTriggerFragment(before, s.displayName, s.type);
    setBody(newBefore + after);
    // A picked ticket carries its structured link (UUID + title) into the
    // payload; dedupe by work-item id so re-picking is a no-op.
    if (s.type === "work_item") {
      setRefs((prev) =>
        prev.some((r) => r.workItemId === s.id)
          ? prev
          : [...prev, { workItemId: s.id, title: s.displayName }],
      );
    }
    setMentionOpen(false);
    setFragment("");
    const nextCaret = newBefore.length;
    if (el) {
      el.focus();
      requestAnimationFrame(() => el.setSelectionRange(nextCaret, nextCaret));
    }
  };

  // Intercept a resolved slash command (ISI-5674 WS-D): hand the name to the
  // parent and clear the box — the command text is NEVER posted. Closes any open
  // menu/popover and drops collected ticket refs (a `/reset` has none).
  const runCommand = (cmd: SlashCommand) => {
    if (!onCommand) return;
    onCommand(cmd.name);
    setBody("");
    setRefs([]);
    setCommandOpen(false);
    setMentionOpen(false);
    setFragment("");
    textareaRef.current?.focus();
  };

  // Route a body change to the command menu (leading `/`) or the mention popover
  // (`@`/`#`). The two are mutually exclusive: a command context is a LEADING
  // slash with no space, so no `@`/`#` fragment can also be live.
  const onBodyChange = (text: string, caret: number) => {
    setBody(text);
    if (onCommand && slashFragment(text) !== null) {
      setCommandOpen(true);
      setCommandIndex(0);
      // A command context can't also be a mention fragment — close that popover.
      setMentionOpen(false);
      setFragment("");
      return;
    }
    setCommandOpen(false);
    syncMention(text, caret);
  };

  const onBodyKeyDown = (e: React.KeyboardEvent<HTMLTextAreaElement>) => {
    // Command menu takes keyboard priority while open (ISI-5674 WS-D).
    if (commandOpen) {
      if (e.key === "Escape") {
        e.preventDefault();
        setCommandOpen(false);
        return;
      }
      if (commands.length === 0) return;
      if (e.key === "ArrowDown") {
        e.preventDefault();
        setCommandIndex((i) => (i + 1) % commands.length);
        return;
      }
      if (e.key === "ArrowUp") {
        e.preventDefault();
        setCommandIndex((i) => (i - 1 + commands.length) % commands.length);
        return;
      }
      if (e.key === "Enter" || e.key === "Tab") {
        e.preventDefault();
        runCommand(commands[commandIndex]);
        return;
      }
      return;
    }
    if (!mentionOpen) return;
    if (e.key === "Escape") {
      e.preventDefault();
      setMentionOpen(false);
      return;
    }
    if (suggestions.length === 0) return;
    if (e.key === "ArrowDown") {
      e.preventDefault();
      setActiveIndex((i) => (i + 1) % suggestions.length);
      return;
    }
    if (e.key === "ArrowUp") {
      e.preventDefault();
      setActiveIndex((i) => (i - 1 + suggestions.length) % suggestions.length);
      return;
    }
    if (e.key === "Enter" || e.key === "Tab") {
      e.preventDefault();
      insertMention(suggestions[activeIndex]);
    }
  };

  // ISI-8108 (WS-2 of ISI-8105): post every held comment, in order, exactly
  // once per item. Triggered when the live run ends (the effect below) or
  // when a queued row's Interrupt kill is accepted (KillRun onKilled). A
  // failed post stops the drain and re-queues the item together with
  // everything behind it — nothing is silently dropped — and the retry reuses
  // the SAME Idempotency-Key, so it collapses server-side if the failed
  // attempt actually committed.
  const flushQueued = useCallback(async () => {
    if (flushingRef.current) return;
    flushingRef.current = true;
    try {
      for (;;) {
        const items = queuedRef.current;
        if (items.length === 0) return;
        const [head, ...rest] = items;
        queuedRef.current = rest;
        setQueued(rest);
        try {
          await onPost(head.body, head.key);
        } catch {
          queuedRef.current = [head, ...queuedRef.current];
          setQueued(queuedRef.current);
          return;
        }
      }
    } finally {
      flushingRef.current = false;
    }
  }, [onPost]);

  // The run ended (naturally, or killed from elsewhere): deliver the queue.
  useEffect(() => {
    if (!activeRun) void flushQueued();
  }, [activeRun, flushQueued]);

  const submit = async () => {
    // Intercept a bare slash command (e.g. `/reset`) BEFORE any post — it runs
    // the command, never posts the literal text (ISI-5674 WS-D, plan §WS-D.1).
    if (onCommand) {
      const cmd = resolveSlashCommand(body);
      if (cmd) {
        runCommand(cmd);
        return;
      }
    }
    if (!canSubmit(input)) return;
    // ISI-7906 (WS-B, Layer 1): guard against a re-entrant submit (a second
    // click that raced the disable, or an Enter while the POST is in flight) and
    // hold the lock across the whole round-trip. Cleared in `finally` so a
    // failed post re-enables the composer (the button does not wedge on error),
    // while a successful post that dispatched a run hands the lock to `activeRun`.
    if (sending) return;
    // ISI-8108 (WS-2 of ISI-8105): while a GENUINE run is live the comment is
    // ACCEPTED, not posted — held in the client-side queue and posted
    // verbatim when the run ends or is interrupted (see `flushQueued`).
    // Nothing has left the browser yet, which is exactly what makes the
    // queued Cancel a REAL discard (the backend commits posts unconditionally;
    // there is no un-post). The editor clears so the human can keep typing.
    if (activeRun) {
      const item: QueuedComment = {
        key: nextQueuedKey(),
        body: buildPostBody(input),
        queuedAt: Date.now(),
      };
      queuedRef.current = [...queuedRef.current, item];
      setQueued(queuedRef.current);
      setBody("");
      setRefs([]);
      setMentionOpen(false);
      setCommandOpen(false);
      return;
    }
    setSending(true);
    try {
      await onPost(buildPostBody(input));
      setBody("");
      setRefs([]);
      setMentionOpen(false);
      setCommandOpen(false);
    } catch {
      // A failed post keeps the body (the clears above are skipped) so the human
      // can retry; the finally still re-enables the composer so it never wedges
      // on error (ISI-7906 Layer 1). Error surfacing stays the caller's job.
    } finally {
      setSending(false);
    }
  };

  // The queued-surface interrupt affordance (ISI-8107 spec §5): the SAME
  // 2-click KillRun kill primitive, re-labelled for the interrupt intent —
  // the kill request itself is byte-for-byte the existing one. On a 200 the
  // held comments flush (posted for the next dispatch to re-read). While the
  // live run's work-item id is unresolved the control renders DISABLED with
  // a tooltip — never a dead end: Discard and the natural run-end flush both
  // stay live regardless.
  const interruptControl = (label: string) =>
    interruptWorkItem ? (
      <KillRun
        workItem={interruptWorkItem}
        label={label}
        confirmLabel="Interrupt run & post?"
        firingLabel="Interrupting…"
        onKilled={() => {
          void flushQueued();
        }}
      />
    ) : (
      <button
        type="button"
        className="ksq-composer__queued-interrupt-pending"
        data-testid="composer-queued-interrupt-pending"
        disabled
        title="Interrupt available once the run is identified."
      >
        {label}
      </button>
    );

  return (
    <form
      className="ksq-composer"
      data-testid="composer"
      data-reply-to={parentId ?? ""}
      onSubmit={(e) => {
        e.preventDefault();
        void submit();
      }}
    >
      {/* ISI-8108 (WS-2 of ISI-8105), built to the approved ISI-8107 spec
          (§4): the queue list renders BETWEEN the thread and the composer
          row, one row per comment held while a genuine run is live — a
          QUEUED chip (the phase-chip system, pending tone), the honest
          "will post when the run ends" caption, a one-line preview, and
          right-aligned actions. Discard removes just this row with ZERO
          network calls: nothing has left the browser yet, which is exactly
          what makes it a real discard (the backend commits posts
          unconditionally; there is no un-post). With exactly one queued
          comment the row carries the Interrupt affordance; with several, a
          single "Interrupt & post all" control below the list flushes them
          in order after ONE kill (spec §5) — the messages were authored to
          be read together. */}
      {queued.length > 0 ? (
        <ul
          className="ksq-composer__queue"
          data-testid="composer-queue"
          aria-label="Queued comments"
        >
          {queued.map((item) => (
            <li
              key={item.key}
              className="ksq-composer__queued"
              data-testid="composer-queued-item"
            >
              <div className="ksq-composer__queued-head">
                <span
                  className="phase-chip"
                  data-tone="pending"
                  data-testid="composer-queued-chip"
                >
                  QUEUED
                </span>
                <span
                  className="ksq-composer__queued-caption"
                  data-testid="composer-queued-caption"
                >
                  will post when the run ends · {queuedSince(item.queuedAt)}
                </span>
              </div>
              <div
                className="ksq-composer__queued-preview"
                data-testid="composer-queued-preview"
              >
                {item.body.body}
              </div>
              <div className="ksq-composer__queued-actions">
                {queued.length === 1
                  ? interruptControl("Interrupt & post now")
                  : null}
                <button
                  type="button"
                  className="ksq-composer__queued-discard"
                  data-testid="composer-queued-cancel"
                  onClick={() => {
                    queuedRef.current = queuedRef.current.filter(
                      (q) => q.key !== item.key,
                    );
                    setQueued(queuedRef.current);
                  }}
                >
                  Discard
                </button>
              </div>
            </li>
          ))}
        </ul>
      ) : null}
      {queued.length > 1 ? (
        <div
          className="ksq-composer__queued-footer"
          data-testid="composer-queue-footer"
        >
          {interruptControl("Interrupt & post all")}
        </div>
      ) : null}
      <div className="ksq-composer__row">
        {directTargets && directTargets.length > 0 ? (
          <select
            className="ksq-composer__audience"
            data-testid="audience-select"
            aria-label="Audience"
            value={audience.kind === "direct" ? audience.agentId : ""}
            onChange={(e) => {
              const v = e.target.value;
              setAudience(
                v ? { kind: "direct", agentId: v } : { kind: "party" },
              );
            }}
          >
            <option value="">Party (room)</option>
            {directTargets.map((t) => (
              <option key={t.id} value={t.id}>
                Direct · {t.name}
              </option>
            ))}
          </select>
        ) : null}
        <MarkdownEditor
          className="ksq-composer__editor"
          value={body}
          onChange={setBody}
          textareaRef={textareaRef}
          mode={composeMode}
          onModeChange={setComposeMode}
          testId="composer-editor"
        >
          <textarea
            ref={textareaRef}
            className="ksq-composer__body md-editor__textarea"
            data-testid="composer-body"
            aria-label={parentId ? "Reply in thread" : "Post a message"}
            placeholder={
              placeholder ?? (parentId ? "Reply…" : "Post to the room…")
            }
            value={body}
            onChange={(e) =>
              onBodyChange(e.target.value, e.target.selectionStart ?? 0)
            }
            onKeyDown={onBodyKeyDown}
          />
        </MarkdownEditor>
        {/* ISI-8107 spec §4: while a genuine run is live the button relabels
            to Queue (with a matching aria-label) so the click's
            hold-not-send semantics are visible — and it is never disabled
            for the run. */}
        <button
          type="submit"
          className="ksq-composer__submit"
          data-testid="composer-submit"
          disabled={disabled}
          aria-label={activeRun ? "Queue" : undefined}
        >
          {sending
            ? "Posting…"
            : activeRun
              ? "Queue"
              : parentId
                ? "Reply"
                : "Post"}
        </button>
      </div>
      {/* ISI-8108 (WS-2 of ISI-8105, per the ISI-8107 spec §4) — the helper
          line that replaces the retired run-status banner (spec §2): honest
          about the hold, and it points at both exits — interrupt to post
          now, or the natural run-end flush. */}
      {activeRun ? (
        <p
          className="ksq-composer__queue-helper"
          data-testid="composer-queue-helper"
        >
          Agent running — new messages are queued. Post now by interrupting, or
          they send when the run ends.
        </p>
      ) : null}
      {composeMode === "write" && commandOpen ? (
        <SlashCommandMenu
          commands={commands}
          activeIndex={commandIndex}
          onSelect={runCommand}
          onDismiss={() => setCommandOpen(false)}
        />
      ) : null}
      {composeMode === "write" && mentionOpen ? (
        <MentionPopover
          suggestions={suggestions}
          activeIndex={activeIndex}
          loading={mentionLoading}
          onSelect={insertMention}
          onDismiss={() => {
            setMentionOpen(false);
            setFragment("");
          }}
        />
      ) : null}
    </form>
  );
}
