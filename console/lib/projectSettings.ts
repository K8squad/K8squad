// lib/projectSettings.ts — ISI-4000 S2: the project-Settings tab payload types +
// pure derivations + the browser-side composers for the three EXISTING endpoints
// the tab drives.
//
// Types mirror internal/apiserver/projectsettings.go (S1) EXACTLY — the Go struct
// is the contract owner. The tab composes, it never invents: it READS the S1
// projection (GET /api/projects/{id}/settings), and WRITES only through the
// endpoints that already exist —
//   • PUT  /api/compose/projects/{name}   (planProject → spec.repo.{url,ref,auth})
//   • POST /api/credentials                (BYO Secret write, ISI-3937)
//   • POST /api/projects/repo-auth/test    (server-side probe, repoauthtest.go)
//
// The SCM PAT is WRITE-ONLY: the projection only ever knows the ref NAME + a
// `connected` bool + the tri-state last-test (S1 AC2 — no token ever crosses the
// wire). This module has no field that could carry token material back out.

import {
  credentialCreateBody,
  type CredentialCreateInput,
} from "@/lib/credentials";

// ── S1 read projection (mirror of projectsettings.go) ─────────────────────────

/** spec.repo projection (S1 RepoSettings). Ref "" ⇒ the tab renders "default branch". */
export interface RepoSettings {
  url: string;
  ref: string;
  provider: string;
  syncEnabled: boolean;
  pollIntervalSeconds: number;
  reflectOutbound: boolean;
}

/** SCM credential state WITHOUT the token (S1 AuthSettings). `lastTest` is the
 *  tri-state "passed" | "failed" | "untested" — presence of a ref alone is NOT
 *  "healthy" (AC2). */
export interface AuthSettings {
  connected: boolean;
  credentialSecretRefName: string;
  lastTest: string;
}

/** GET /api/projects/{id}/settings payload (S1 ProjectSettings). Carries NO
 *  token/Secret data field — the no-token invariant is structural. */
export interface ProjectSettings {
  project: { name: string; namespace: string };
  repo: RepoSettings;
  auth: AuthSettings;
  /** Non-secret descriptor fields edited by the "Docs & conventions" card
   *  (ISI-5303). Plain spec text — never carries token/Secret data. */
  conventions?: string;
  archDocRefs?: string[];
  /** Ordered golden-path ruleset edited by the "Agent rules" card (ISI-8436,
   *  parent ISI-8427). READ projection of the current rules — the control plane
   *  (WS-B / ISI-8434) projects each rule into a MemKeys `golden_path` fact
   *  server-side; this field only ever mirrors the owner-authored list back.
   *  Absent ⇒ the deployment hasn't wired golden-path yet; the card renders its
   *  empty state. The agent write path can NEVER populate this (anti-forgery). */
  goldenPath?: GoldenPathRule[];
  /** The ENFORCED caps (WS-A/WS-B own the server constants; the card only
   *  mirrors them — it never invents a limit the backend doesn't hold). Absent
   *  ⇒ the card falls back to {@link DEFAULT_GOLDEN_PATH_LIMITS}. */
  goldenPathLimits?: GoldenPathLimits;
  canEdit: boolean;
}

// ── Golden path / Agent rules (ISI-8436, parent ISI-8427) ─────────────────────
//
// An ordered list of owner-authored rules the agents treat as TRUSTED governance
// (unlike Docs & conventions, which is untrusted context the agent merely weighs).
// Row order IS the order agents read them. Disabled rules are retained but not
// injected by WS-C's trusted recall tier. Rules are authored ONLY through this
// human-authenticated console write path — the agent memory-write tool rejects
// `type:"golden_path"` by construction (WS-B), so a rule's trust follows its write
// path, never a `trust:"trusted"` claim in the body.

/** One golden-path rule. `id` is the stable MemKeys `fact.subject` so an edit
 *  SUPERSEDES rather than duplicates; `enabled:false` retains the rule without
 *  injecting it. */
export interface GoldenPathRule {
  id: string;
  text: string;
  enabled: boolean;
}

/** The two bounded-injection caps the card surfaces. Both are ENFORCED
 *  server-side by WS-A/WS-B; the UI mirrors them for pre-submit feedback only. */
export interface GoldenPathLimits {
  /** Max number of rules (enabled + disabled). */
  maxRules: number;
  /** Max characters per rule. */
  maxLen: number;
}

/** Recommended defaults (WS-D design §5) used until the settings projection
 *  carries `goldenPathLimits` from the server. The golden path is injected into
 *  every Run as a trusted tier, so its size is a security surface — kept tight. */
export const DEFAULT_GOLDEN_PATH_LIMITS: GoldenPathLimits = {
  maxRules: 20,
  maxLen: 300,
};

/** Resolve the caps for a projection, falling back to the recommended defaults
 *  when the server hasn't wired `goldenPathLimits` yet. */
export function goldenPathLimits(settings: ProjectSettings): GoldenPathLimits {
  return settings.goldenPathLimits ?? DEFAULT_GOLDEN_PATH_LIMITS;
}

/** Char-counter tone for a rule of length `len` against `maxLen` (WS-D §5):
 *  amber from 90% of the cap, red once over it. */
export function goldenPathCounterTone(
  len: number,
  maxLen: number,
): "ok" | "warn" | "bad" {
  if (len > maxLen) return "bad";
  if (len >= Math.floor(maxLen * 0.9)) return "warn";
  return "ok";
}

/** Validate a single rule's text against the per-rule caps. Returns an inline
 *  error string (rendered verbatim) or null when the rule is saveable. Empty /
 *  whitespace-only text is not saveable (a rule must say something). */
export function goldenPathRuleError(
  text: string,
  maxLen: number,
): string | null {
  const trimmed = text.trim();
  if (trimmed.length === 0) return "A rule can't be empty.";
  if (text.length > maxLen)
    return `Rule exceeds ${maxLen} characters — trim it to save.`;
  return null;
}

/** True when the ruleset is at (or over) the count ceiling — `+ Add rule` is
 *  disabled here. Counts enabled AND disabled rules (both consume the budget). */
export function goldenPathAtCeiling(
  rules: GoldenPathRule[],
  limits: GoldenPathLimits,
): boolean {
  return rules.length >= limits.maxRules;
}

/** Move the rule at `index` one slot up (dir -1) or down (dir +1). Pure — returns
 *  a new array; a no-op move (off either end) returns the input array unchanged. */
export function moveGoldenPathRule(
  rules: GoldenPathRule[],
  index: number,
  dir: -1 | 1,
): GoldenPathRule[] {
  const target = index + dir;
  if (
    index < 0 ||
    index >= rules.length ||
    target < 0 ||
    target >= rules.length
  )
    return rules;
  const next = [...rules];
  [next[index], next[target]] = [next[target], next[index]];
  return next;
}

/** Normalise a ruleset for persistence: trim each rule's text, drop empty rules,
 *  and cap the count to `maxRules` (defense-in-depth — the client never sends
 *  more than the backend will accept). Pure + order-preserving. */
export function normalizeGoldenPath(
  rules: GoldenPathRule[],
  limits: GoldenPathLimits,
): GoldenPathRule[] {
  return rules
    .map((r) => ({ ...r, text: r.text.trim() }))
    .filter((r) => r.text.length > 0)
    .slice(0, limits.maxRules);
}

/** The distinct honest state an HTTP status carries (mirrors GithubStatusState).
 *  501 ⇒ the S1 read model is not wired in this deployment — the tab renders
 *  "settings not available yet", never a blank form or fabricated values. */
export type ProjectSettingsState =
  | { kind: "loading" }
  | { kind: "unauthenticated" }
  | { kind: "not-found" }
  | { kind: "not-wired" }
  | { kind: "error"; status: number }
  | { kind: "ready"; data: ProjectSettings };

/** Map an HTTP status to the state it carries (401/404 collapse = existence-hiding). */
export function classifyProjectSettings(status: number): ProjectSettingsState {
  switch (status) {
    case 401:
      return { kind: "unauthenticated" };
    case 403:
    case 404:
      return { kind: "not-found" };
    case 501:
      return { kind: "not-wired" };
    default:
      return { kind: "error", status };
  }
}

// ── AC2: honest tri-state credential badge (pure, unit-testable, no DOM) ───────

export type CredentialBadge = {
  label: string;
  tone: "ok" | "warn" | "bad" | "idle";
};

/**
 * Derive the credential status row from S1's `auth.{connected, lastTest}` (AC2).
 * The four honest outcomes: no credential ⇒ "Not connected"; a connected ref is
 * NEVER rendered "healthy" on presence alone — it reads "passed" / "failed" /
 * "untested" strictly off `lastTest`. Any unexpected lastTest collapses to
 * "untested" (honesty over a guessed-green).
 */
export function credentialStatusLabel(
  connected: boolean,
  lastTest: string,
): CredentialBadge {
  if (!connected) return { label: "Not connected", tone: "idle" };
  switch (lastTest) {
    case "passed":
      return { label: "Connected — test passed", tone: "ok" };
    case "failed":
      return { label: "Connected — test failed", tone: "bad" };
    default:
      return { label: "Connected — untested", tone: "warn" };
  }
}

// ── The compose wire (mirror of ProjectDetail / projectRequest) ────────────────
//
// A compose PUT is a FULL-SPEC upsert (composecrd.go upsert() replaces the spec
// built from the request — it does not merge onto the live object). So a Settings
// write MUST round-trip the WHOLE authoring spec: we read the current ProjectDetail
// (GET /api/squad/projects/{name}) and overlay only the fields the tab owns
// (repo.url / repo.ref / repo.auth), preserving goals + egressPolicyRef so a
// repo-URL save never silently wipes them (v1 leaves those read-only).

export interface WireSecretRef {
  name: string;
  key?: string;
}

/** spec.repo.sync authoring wire (mirror of ksquadv1.RepoSyncSpec). The SyncCard
 *  owns only provider/pollIntervalSeconds/reflectOutbound; webhookSecretRef,
 *  mirror and issueSync are OPAQUE passthrough — carried untouched through a
 *  round-trip so editing the poll interval never drops a project's webhook /
 *  mirror config (the full-replace footgun, same rule as goals/egress). */
export interface RepoSyncWire {
  provider?: string;
  pollIntervalSeconds?: number;
  reflectOutbound?: boolean;
  [passthrough: string]: unknown;
}

/** ProjectDetail authoring wire (mirror of fleetlist.go ProjectDetail). */
export interface ProjectDetail {
  name: string;
  /** Owning Team UID — the fleet-admin routing hint for the credential store/test
   *  so an unbound admin needs no manual team pick (ISI-4917). Absent when the
   *  project's namespace has no Team CR. */
  teamId?: string;
  repo: {
    url: string;
    ref?: string;
    auth?: { credentialSecretRef: WireSecretRef } | null;
    sync?: RepoSyncWire | null;
  };
  goals?: string[];
  /** Non-secret descriptor fields. Round-tripped so a full-spec compose PUT
   *  preserves them across unrelated (repo/sync/PAT) saves (ISI-5303). */
  conventions?: string;
  archDocRefs?: string[];
  /** Owner-authored golden-path ruleset (ISI-8436). Round-tripped so a full-spec
   *  compose PUT for an unrelated concern (repo/sync/PAT/docs) never drops the
   *  rules. WS-B projects these into MemKeys `golden_path` facts server-side. */
  goldenPath?: GoldenPathRule[];
  egressPolicyRef?: { name: string; namespace?: string } | null;
}

/** The fields the Settings DocsCard edits. When omitted, an unrelated save
 *  round-trips the existing conventions/archDocRefs untouched (full-replace
 *  safety, same rule as goals/egress). Empty string / empty array are
 *  meaningful clears when the overlay IS present. */
export interface DocsOverlay {
  conventions: string;
  archDocRefs: string[];
}

/** The fields the Settings SyncCard edits. `enabled:false` disables sync entirely
 *  (spec.repo.sync ⇒ nil); when omitted, an unrelated save (repo/PAT) round-trips
 *  the existing sync sub-spec untouched. */
export interface SyncOverlay {
  enabled: boolean;
  pollIntervalSeconds?: number;
  reflectOutbound?: boolean;
}

/**
 * The (runtime, class) the SCM-PAT Secret is written under via POST /api/credentials.
 *
 * ponytail: the credential write path (secretwrite.go) picks the Secret data key
 * from `credinject.DefaultSecretKey(runtime, class)` — for a service-account it is
 * "apiKey", NOT "token". The repo-auth test + repo-sync reconciler both read
 * `credentialSecretRef.key`, defaulting to "token" when empty. So the tab MUST pin
 * the ref key to the key the write actually used ("apiKey"), or the probe/sync
 * would read an empty "token" and fail. This couples the console to the credinject
 * table; upgrade path = a dedicated SCM-credential class whose default key is
 * "token" (tracked for the board, out of this v1's scope).
 */
export const SCM_PAT_RUNTIME = "claude-code";
export const SCM_PAT_SECRET_KEY = "apiKey";

/**
 * Build the full compose PUT body from the current detail + the tab's overlay.
 * Preserves goals + egressPolicyRef (full-replace safety); overlays repo.url/ref;
 * carries repo.auth from either an explicit new ref (PAT just attached) or the
 * detail's existing auth (so a repo-only edit never drops a connected credential);
 * round-trips repo.sync — untouched by default, overlaid only when the SyncCard
 * edits it (enable+poll/reflect), disabled (omitted) when the toggle is off.
 */
export function buildProjectPutBody(
  detail: ProjectDetail,
  overlay: {
    repoUrl: string;
    repoRef?: string;
    credentialSecretRef?: WireSecretRef;
    sync?: SyncOverlay;
    docs?: DocsOverlay;
    /** The golden-path ruleset the "Agent rules" card edits (ISI-8436). When
     *  present it replaces the stored rules (an empty list is a deliberate
     *  clear-all); when omitted the existing rules round-trip untouched so an
     *  unrelated save never drops them. */
    goldenPath?: GoldenPathRule[];
  },
): Record<string, unknown> {
  const repo: Record<string, unknown> = { url: overlay.repoUrl.trim() };
  const ref = (overlay.repoRef ?? detail.repo.ref ?? "").trim();
  if (ref) repo.ref = ref;

  const authRef =
    overlay.credentialSecretRef ?? detail.repo.auth?.credentialSecretRef;
  if (authRef && authRef.name) {
    repo.auth = {
      credentialSecretRef: authRef.key
        ? { name: authRef.name, key: authRef.key }
        : { name: authRef.name },
    };
  }

  // Sync: an overlay edits the toggle/interval; otherwise the existing sync
  // sub-spec rides through unchanged. enabled:false ⇒ omit sync ⇒ disables it.
  if (overlay.sync) {
    if (overlay.sync.enabled) {
      const base: RepoSyncWire = { ...(detail.repo.sync ?? {}) };
      if (!base.provider) base.provider = "github";
      if (overlay.sync.pollIntervalSeconds !== undefined)
        base.pollIntervalSeconds = overlay.sync.pollIntervalSeconds;
      if (overlay.sync.reflectOutbound !== undefined)
        base.reflectOutbound = overlay.sync.reflectOutbound;
      repo.sync = base;
    }
  } else if (detail.repo.sync) {
    repo.sync = detail.repo.sync;
  }

  const body: Record<string, unknown> = { name: detail.name, repo };
  if (detail.goals && detail.goals.length) body.goals = detail.goals;

  // Docs & conventions (ISI-5303): an overlay edits them; otherwise the existing
  // values ride through unchanged so a repo/sync/PAT save never wipes them (the
  // full-replace footgun, same rule as goals/egress). An empty string / empty
  // array from the overlay is a deliberate clear ⇒ the field is omitted (backend
  // omitempty ⇒ spec field cleared).
  const conventions = (
    overlay.docs ? overlay.docs.conventions : (detail.conventions ?? "")
  ).trim();
  if (conventions) body.conventions = conventions;
  const rawRefs = overlay.docs
    ? overlay.docs.archDocRefs
    : (detail.archDocRefs ?? []);
  const archDocRefs = rawRefs.map((r) => r.trim()).filter((r) => r.length > 0);
  if (archDocRefs.length) body.archDocRefs = archDocRefs;

  // Golden path (ISI-8436): an overlay replaces the ruleset; otherwise the
  // existing rules ride through untouched (full-replace safety, same rule as
  // docs/goals/egress). Each rule's text is trimmed and empty rules dropped; an
  // empty resulting list is a deliberate clear ⇒ the field is omitted (backend
  // omitempty ⇒ rules cleared).
  const rawRules = overlay.goldenPath ?? detail.goldenPath ?? [];
  const goldenPath = rawRules
    .map((r) => ({ id: r.id, text: r.text.trim(), enabled: r.enabled }))
    .filter((r) => r.text.length > 0);
  if (goldenPath.length) body.goldenPath = goldenPath;

  if (detail.egressPolicyRef && detail.egressPolicyRef.name)
    body.egressPolicyRef = detail.egressPolicyRef;
  return body;
}

// ── repo-auth test (mirror of repoauthtest.go) ────────────────────────────────

/** POST /api/projects/repo-auth/test response — rendered VERBATIM (E5 discipline);
 *  an honest `{ok:false}` is a valid, expected outcome, never rewritten to success. */
export interface RepoAuthTestResult {
  ok: boolean;
  detail: string;
}

// ── Browser-side composers over the BFF choke point ────────────────────────────

/** Read the S1 projection through the BFF. 200 ⇒ ready; else the classified honest state. */
export async function fetchProjectSettings(
  projectId: string,
): Promise<ProjectSettingsState> {
  const res = await fetch(
    `/api/projects/${encodeURIComponent(projectId)}/settings`,
    {
      cache: "no-store",
    },
  );
  if (res.ok)
    return { kind: "ready", data: (await res.json()) as ProjectSettings };
  return classifyProjectSettings(res.status);
}

/** Read the full authoring detail (goals/egress/auth) so a compose PUT round-trips
 *  the whole spec. Null ⇒ the detail read failed (caller surfaces an honest error). */
export async function fetchProjectDetail(
  projectId: string,
): Promise<ProjectDetail | null> {
  const res = await fetch(
    `/api/squad/projects/${encodeURIComponent(projectId)}`,
    {
      cache: "no-store",
    },
  );
  if (!res.ok) return null;
  return (await res.json()) as ProjectDetail;
}

/** PUT the composed project spec. Returns the raw Response so the caller can
 *  surface the apiserver's field errors (422) / conflict (409) VERBATIM. */
export async function putProject(
  projectId: string,
  body: Record<string, unknown>,
): Promise<Response> {
  return fetch(`/api/compose/projects/${encodeURIComponent(projectId)}`, {
    method: "PUT",
    headers: { "content-type": "application/json" },
    body: JSON.stringify(body),
    cache: "no-store",
  });
}

/** Write/replace the SCM PAT Secret (POST /api/credentials). The value is
 *  write-only — it rides one request and is never serialised back. Returns the
 *  raw Response so the caller classifies (created / conflict / invalid / …). */
export async function createScmCredential(
  input: Pick<CredentialCreateInput, "name" | "value" | "teamId">,
): Promise<Response> {
  const body = credentialCreateBody({
    name: input.name,
    runtime: SCM_PAT_RUNTIME,
    value: input.value,
    ...(input.teamId ? { teamId: input.teamId } : {}),
  });
  return fetch("/api/credentials", {
    method: "POST",
    headers: { "content-type": "application/json" },
    body: JSON.stringify(body),
    cache: "no-store",
  });
}

/** Run the server-side repo-auth probe. Returns the {ok, detail} verbatim (AC5);
 *  a transport throw is surfaced by the caller as a retryable error, never as a
 *  fabricated success. */
export async function testRepoAuth(
  url: string,
  credentialSecretRef: WireSecretRef,
  teamId?: string,
): Promise<RepoAuthTestResult> {
  const res = await fetch("/api/projects/repo-auth/test", {
    method: "POST",
    headers: { "content-type": "application/json" },
    body: JSON.stringify({
      url,
      credentialSecretRef: credentialSecretRef.key
        ? { name: credentialSecretRef.name, key: credentialSecretRef.key }
        : { name: credentialSecretRef.name },
      // Fleet-admin routing hint (ISI-4917): pins the probe to the project's own
      // team so an unbound admin no longer 404s. Inert for a bound caller.
      ...(teamId ? { teamId } : {}),
    }),
    cache: "no-store",
  });
  if (res.ok) return (await res.json()) as RepoAuthTestResult;
  // A non-2xx from the probe surface is itself an honest failure to render.
  return {
    ok: false,
    detail: `test-connection request failed (HTTP ${res.status})`,
  };
}
