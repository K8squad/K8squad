"use client";

// components/settings/ProjectSettingsScreen.tsx — ISI-4000 S2: the project
// Settings tab. ISI-4830 redesign (S1–S4): a real settings IA over the SAME
// read/compose surface — no behaviour change, no new backend.
//
// Layout (§2 of DESIGN-SPEC-ISI-4830): project header → section nav (left) →
// concern cards (middle) → connection-health rail (right). The flat vertical
// stack of five disconnected cards (repo read + duplicate repo form + lone badge
// + orphan replace-form + orphan test button) is collapsed into three concerns:
//   • RepositoryCard — unified read+edit (kills the duplicate URL/ref fields).
//   • AccessCredentialCard — status strip (badge + secret + Test) + Replace-token,
//     one concern instead of three cards.
//   • ConnectionHealthRail — a pure re-projection of the S1 payload; no new call.
//
// Honesty rules are UNCHANGED (ISI-4000): the credential badge is derived strictly
// off auth.{connected,lastTest}; the PAT is write-only (POSTed once, referenced by
// name, input cleared on submit); a write is a full-spec compose PUT that
// round-trips goals/egress; every terminal state has its own honest frame; repo-auth
// {ok,detail} renders VERBATIM; canEdit gates the UI (apiserver still gates the write).
//
// Deferred to follow-up stories (§4): editable Sync (needs a compose-PUT sync seam,
// ISI-4843) and the Danger zone (needs backend delete endpoints, ISI-4844). Sync is
// shown read-only in the rail, matching what the backend can actually round-trip today.

import {
  useCallback,
  useEffect,
  useMemo,
  useState,
  type FormEvent,
} from "react";
import { EmptyState } from "@/components/forms/EmptyState";
import { classifyCreateStatus } from "@/lib/credentials";
import { CredentialsVaultCard } from "@/components/settings/CredentialsVaultCard";
import {
  buildProjectPutBody,
  createScmCredential,
  credentialStatusLabel,
  fetchProjectDetail,
  fetchProjectSettings,
  goldenPathAtCeiling,
  goldenPathCounterTone,
  goldenPathLimits,
  goldenPathRuleError,
  moveGoldenPathRule,
  putProject,
  testRepoAuth,
  SCM_PAT_SECRET_KEY,
  type GoldenPathRule,
  type ProjectSettings,
  type ProjectSettingsState,
  type RepoAuthTestResult,
  type RepoSettings,
} from "@/lib/projectSettings";

type Msg = { tone: "ok" | "bad"; text: string };

/** The left-rail section anchors — id must match each card's id for scroll-spy. */
const SECTIONS = [
  { id: "repository", label: "Repository" },
  { id: "credentials", label: "Credentials" },
  { id: "access", label: "Access & credentials" },
  { id: "sync", label: "Sync" },
  { id: "docs", label: "Docs & conventions" },
  { id: "golden-path", label: "Agent rules" },
] as const;

/** Parse the compose error body ({error?, fields?}) into a single verbatim line
 *  (AC3: the apiserver's field message, never a generic toast). */
async function composeErrorText(res: Response): Promise<string> {
  try {
    const j = (await res.json()) as {
      error?: string;
      fields?: Array<{ field: string; message: string }>;
    };
    if (Array.isArray(j.fields) && j.fields.length) {
      return j.fields.map((f) => `${f.field}: ${f.message}`).join("; ");
    }
    if (j.error) return j.error;
  } catch {
    /* non-JSON */
  }
  if (res.status === 401) return "You must sign in to change these settings.";
  if (res.status === 403) return "You don't have write access to this project.";
  if (res.status === 409) return "Concurrent modification — reload and retry.";
  if (res.status === 501)
    return "Compose is not available on this deployment yet.";
  return `Save failed (status ${res.status}).`;
}

export function ProjectSettingsScreen({ projectId }: { projectId: string }) {
  const [state, setState] = useState<ProjectSettingsState>({ kind: "loading" });

  const load = useCallback(async () => {
    try {
      setState(await fetchProjectSettings(projectId));
    } catch {
      setState({ kind: "error", status: 0 });
    }
  }, [projectId]);

  useEffect(() => {
    void load();
  }, [load]);

  if (state.kind === "loading") {
    return (
      <section className="settings" data-testid="settings-loading">
        <div className="card skeleton" aria-busy="true">
          Loading project settings…
        </div>
      </section>
    );
  }
  if (state.kind === "unauthenticated") {
    return (
      <section className="settings">
        <EmptyState
          testId="settings-unauthenticated"
          title="Sign in to view settings"
          why="Your session isn't authenticated for this project."
        />
      </section>
    );
  }
  if (state.kind === "not-found") {
    return (
      <section className="settings">
        <EmptyState
          testId="settings-not-found"
          title="Project not found"
          why="No such project in your scope — or you don't have access to it."
        />
      </section>
    );
  }
  if (state.kind === "not-wired") {
    return (
      <section className="settings">
        <EmptyState
          testId="settings-not-wired"
          title="Settings not available yet"
          why="This deployment hasn't wired the project-settings read model (S1). It will appear here once enabled."
        />
      </section>
    );
  }
  if (state.kind === "error") {
    return (
      <section className="settings">
        <EmptyState
          testId="settings-error"
          title="Couldn't load settings"
          why={`The settings read model returned an error${state.status ? ` (HTTP ${state.status})` : ""}. Try again.`}
          ctaLabel="Retry"
          onCta={() => void load()}
        />
      </section>
    );
  }

  return <ReadyView data={state.data} projectId={projectId} onReload={load} />;
}

function ReadyView({
  data,
  projectId,
  onReload,
}: {
  data: ProjectSettings;
  projectId: string;
  onReload: () => Promise<void>;
}) {
  const { project } = data;

  // Scroll-spy: highlight the section nearest the top of the viewport. Guarded
  // because jsdom (unit tests) and pre-observer browsers have no IntersectionObserver
  // — there the nav simply keeps the first section active (its initial state).
  const [activeSection, setActiveSection] = useState<string>(SECTIONS[0].id);
  useEffect(() => {
    if (typeof IntersectionObserver === "undefined") return;
    const els = SECTIONS.map((s) =>
      document.getElementById(`settings-${s.id}`),
    ).filter((el): el is HTMLElement => el !== null);
    if (els.length === 0) return;
    const observer = new IntersectionObserver(
      (entries) => {
        // Of the sections crossing the trigger band, pick the topmost.
        const visible = entries
          .filter((e) => e.isIntersecting)
          .sort((a, b) => a.boundingClientRect.top - b.boundingClientRect.top);
        if (visible.length > 0) {
          setActiveSection(visible[0].target.id.replace(/^settings-/, ""));
        }
      },
      // Trigger band ~top quarter of the viewport so the active link flips as a
      // section's heading scrolls under the header, not only when it fully fills the view.
      { rootMargin: "-15% 0px -75% 0px", threshold: 0 },
    );
    els.forEach((el) => observer.observe(el));
    return () => observer.disconnect();
  }, []);

  return (
    <section
      className="settings settings--redesign"
      data-testid="settings-ready"
    >
      <header className="settings__header">
        <div className="settings__crumb">
          <span className="settings__avatar" aria-hidden="true">
            {(project.name[0] ?? "?").toUpperCase()}
          </span>
          <div>
            <h1 className="settings__title">Settings</h1>
            <p
              className="muted settings__subtitle"
              data-testid="settings-project-slug"
            >
              {project.namespace}/{project.name}
            </p>
          </div>
        </div>
      </header>

      <div className="settings__grid">
        <nav className="settings__nav" aria-label="Settings sections">
          {SECTIONS.map((s) => (
            <a
              key={s.id}
              href={`#settings-${s.id}`}
              className={`settings__nav-link${s.id === activeSection ? " settings__nav-link--active" : ""}`}
              aria-current={s.id === activeSection ? "true" : undefined}
              data-testid={`settings-nav-${s.id}`}
            >
              {s.label}
            </a>
          ))}
        </nav>

        <div className="settings__main">
          <RepositoryAndCredentials
            data={data}
            projectId={projectId}
            onReload={onReload}
          />
        </div>

        <aside className="settings__rail" aria-label="Connection health">
          <ConnectionHealthRail data={data} />
        </aside>
      </div>
    </section>
  );
}

/** The two editable concerns (Repository, Access & credentials) plus the read-only
 *  Sync card. Split out so the credential badge/state lives beside its Test button
 *  and Replace-token form — one concern, one card (§2). */
function RepositoryAndCredentials({
  data,
  projectId,
  onReload,
}: {
  data: ProjectSettings;
  projectId: string;
  onReload: () => Promise<void>;
}) {
  const { repo, auth, canEdit } = data;
  const badge = useMemo(
    () => credentialStatusLabel(auth.connected, auth.lastTest),
    [auth],
  );
  const hasRepo = repo.url.trim().length > 0;

  const [repoUrl, setRepoUrl] = useState(repo.url);
  const [repoRef, setRepoRef] = useState(repo.ref);
  const [repoBusy, setRepoBusy] = useState(false);
  const [repoMsg, setRepoMsg] = useState<Msg | null>(null);

  const [credName, setCredName] = useState("");
  const [pat, setPat] = useState("");
  const [credBusy, setCredBusy] = useState(false);
  const [credMsg, setCredMsg] = useState<Msg | null>(null);

  const [testBusy, setTestBusy] = useState(false);
  const [testResult, setTestResult] = useState<RepoAuthTestResult | null>(null);

  // ── AC3: save repo URL/ref (full-spec round-trip preserves goals/egress). ────
  const onSaveRepo = useCallback(
    async (e: FormEvent) => {
      e.preventDefault();
      setRepoMsg(null);
      if (!repoUrl.trim()) {
        setRepoMsg({ tone: "bad", text: "repo.url: is required" });
        return;
      }
      setRepoBusy(true);
      try {
        const detail = await fetchProjectDetail(projectId);
        if (!detail) {
          setRepoMsg({
            tone: "bad",
            text: "Couldn't read the current project to save — try again.",
          });
          return;
        }
        const body = buildProjectPutBody(detail, { repoUrl, repoRef });
        const res = await putProject(projectId, body);
        if (res.ok) {
          setRepoMsg({ tone: "ok", text: "Repository saved." });
          await onReload();
        } else {
          setRepoMsg({ tone: "bad", text: await composeErrorText(res) });
        }
      } catch {
        setRepoMsg({
          tone: "bad",
          text: "The compose endpoint is unreachable — try again.",
        });
      } finally {
        setRepoBusy(false);
      }
    },
    [projectId, repoUrl, repoRef, onReload],
  );

  // ── AC4: set/replace the SCM PAT, then reference it on the repo spec. ─────────
  const onSavePat = useCallback(
    async (e: FormEvent) => {
      e.preventDefault();
      setCredMsg(null);
      if (!credName.trim() || !pat) {
        setCredMsg({
          tone: "bad",
          text: "A credential name and a pasted token are both required.",
        });
        return;
      }
      if (!repoUrl.trim()) {
        setCredMsg({
          tone: "bad",
          text: "Set the repo URL before attaching a credential.",
        });
        return;
      }
      setCredBusy(true);
      try {
        // Read the project first: its teamId pins the fleet-admin credential
        // store to the project's OWN team (ISI-4917) — without it an unbound
        // admin 400s with "select a team" and no picker — and the same fresh
        // detail round-trips the full authoring spec on the attach PUT below.
        const detail = await fetchProjectDetail(projectId);
        if (!detail) {
          setCredMsg({
            tone: "bad",
            text: "Couldn't read the current project to store the credential — try again.",
          });
          return;
        }
        const credRes = await createScmCredential({
          name: credName.trim(),
          value: pat,
          teamId: detail.teamId,
        });
        const outcome = classifyCreateStatus(credRes.status);
        // Clear the token from state the moment the write returns — never held longer.
        setPat("");
        if (outcome !== "created") {
          setCredMsg({ tone: "bad", text: credCreateErrorText(outcome) });
          return;
        }
        // Reference the new Secret on the repo spec (key pinned to the write's key).
        const body = buildProjectPutBody(detail, {
          repoUrl,
          repoRef,
          credentialSecretRef: {
            name: credName.trim(),
            key: SCM_PAT_SECRET_KEY,
          },
        });
        const putRes = await putProject(projectId, body);
        if (putRes.ok) {
          setCredMsg({ tone: "ok", text: "Credential stored and attached." });
          setCredName("");
          await onReload();
        } else {
          setCredMsg({ tone: "bad", text: await composeErrorText(putRes) });
        }
      } catch {
        setCredMsg({
          tone: "bad",
          text: "The credential store is unreachable — try again.",
        });
      } finally {
        setCredBusy(false);
      }
    },
    [projectId, credName, pat, repoUrl, repoRef, onReload],
  );

  // ── AC5: test connection — render {ok,detail} VERBATIM. ──────────────────────
  const onTest = useCallback(async () => {
    setTestBusy(true);
    setTestResult(null);
    try {
      // The project's teamId pins the probe to its own team so a fleet admin
      // (no home tenancy) no longer 404s (ISI-4917); a read miss just omits the
      // hint and a bound caller falls back to its own team scope.
      const detail = await fetchProjectDetail(projectId);
      const result = await testRepoAuth(
        repo.url,
        { name: auth.credentialSecretRefName, key: SCM_PAT_SECRET_KEY },
        detail?.teamId,
      );
      setTestResult(result);
    } catch {
      setTestResult({
        ok: false,
        detail: "Couldn't reach the test probe — try again.",
      });
    } finally {
      setTestBusy(false);
    }
  }, [projectId, repo.url, auth.credentialSecretRefName]);

  const canTest = repo.url.trim().length > 0 && auth.connected;

  return (
    <>
      {/* ── Repository — unified read + edit (kills the duplicate URL/ref). ── */}
      <section
        id="settings-repository"
        className="card settings__card"
        data-testid="settings-repo-panel"
      >
        <div className="settings__card-head">
          <h2 className="settings__card-title">Repository</h2>
          {hasRepo ? (
            <span
              className="settings__chip settings__chip--ok"
              data-testid="repo-linked-chip"
            >
              Linked
            </span>
          ) : null}
        </div>

        {canEdit ? (
          <form
            className="settings__form"
            data-testid="settings-repo-form"
            onSubmit={onSaveRepo}
          >
            {!hasRepo ? (
              <EmptyState
                testId="settings-no-repo"
                title="No repo connected"
                why="This project has no repository configured yet — add one below."
              />
            ) : null}
            <label className="settings__field">
              <span>Repository URL</span>
              <input
                type="text"
                value={repoUrl}
                onChange={(e) => setRepoUrl(e.target.value)}
                placeholder="https://github.com/org/repo"
                data-testid="repo-url-input"
                autoComplete="off"
              />
            </label>
            <div className="settings__field-row">
              <label className="settings__field">
                <span>Tracked ref</span>
                <input
                  type="text"
                  value={repoRef}
                  onChange={(e) => setRepoRef(e.target.value)}
                  placeholder="default branch"
                  data-testid="repo-ref-input"
                  autoComplete="off"
                />
              </label>
              <div className="settings__field settings__field--static">
                <span>Provider</span>
                <span
                  className="settings__chip settings__chip--muted"
                  data-testid="repo-provider"
                >
                  {repo.provider}
                </span>
              </div>
            </div>
            <p className="muted settings__note">
              Full spec is round-tripped on save — changing the URL never wipes
              the project&apos;s goals or egress.
            </p>
            <div className="settings__actions">
              <button
                className="btn btn--primary"
                type="submit"
                disabled={repoBusy}
                data-testid="repo-save"
              >
                {repoBusy ? "Saving…" : "Save repository"}
              </button>
              {repoMsg ? (
                <span
                  className={`settings__msg settings__msg--${repoMsg.tone}`}
                  data-testid="repo-msg"
                  role="status"
                >
                  {repoMsg.text}
                </span>
              ) : null}
            </div>
          </form>
        ) : hasRepo ? (
          <dl className="settings__facts">
            <div>
              <dt>Repository URL</dt>
              <dd data-testid="repo-url">{repo.url}</dd>
            </div>
            <div>
              <dt>Tracked ref</dt>
              <dd data-testid="repo-ref">
                {repo.ref ? repo.ref : "default branch"}
              </dd>
            </div>
            <div>
              <dt>Provider</dt>
              <dd data-testid="repo-provider">{repo.provider}</dd>
            </div>
          </dl>
        ) : (
          <EmptyState
            testId="settings-no-repo"
            title="No repo connected"
            why="This project has no repository configured yet."
          />
        )}
      </section>

      {/* ── Credentials (WS-9 S4, ISI-5847) — the tool-credential vault: one row
          per consumable type the project's gated skills declare, write-only value,
          status from the go-live gate. Distinct concern from "Access & credentials"
          below (that card owns the SCM PAT for the repo). canEdit is reused from
          the SAME settings projection, so a row shown editable never 403s (§5). ── */}
      <CredentialsVaultCard projectId={projectId} canEdit={canEdit} />

      {/* ── Access & credentials — status strip + Replace-token (one concern). ── */}
      <section
        id="settings-access"
        className="card settings__card"
        data-testid="settings-cred-panel"
      >
        <div className="settings__card-head">
          <h2 className="settings__card-title">Access &amp; credentials</h2>
        </div>

        <div className="settings__cred-strip" data-testid="settings-cred-strip">
          <span
            className={`settings__badge settings__badge--${badge.tone}`}
            data-testid="cred-status-badge"
            data-tone={badge.tone}
          >
            {badge.label}
          </span>
          {auth.connected && auth.credentialSecretRefName ? (
            <span
              className="settings__chip settings__chip--muted"
              data-testid="cred-ref"
            >
              Secret: {auth.credentialSecretRefName}
            </span>
          ) : null}
          <button
            className="btn"
            type="button"
            onClick={() => void onTest()}
            disabled={testBusy || !canTest || !canEdit}
            data-testid="test-connection"
          >
            {testBusy ? "Testing…" : "Test connection"}
          </button>
        </div>
        {!canTest ? (
          <p className="muted settings__note" data-testid="test-hint">
            Connect a credential and set a repo URL to test.
          </p>
        ) : null}
        {testResult ? (
          <p
            className={`settings__msg settings__msg--${testResult.ok ? "ok" : "bad"}`}
            data-testid="test-result"
            role="status"
          >
            {testResult.detail}
          </p>
        ) : null}

        {canEdit ? (
          <form
            className="settings__form settings__replace"
            data-testid="settings-pat-form"
            onSubmit={onSavePat}
          >
            <h3 className="settings__sub-title">
              {auth.connected ? "Replace token" : "Attach token"}
            </h3>
            <p className="muted settings__note">
              Paste a personal access token — it&apos;s stored as a Kubernetes
              Secret and never shown back.
            </p>
            <div className="settings__field-row">
              <label className="settings__field">
                <span>Credential name</span>
                <input
                  type="text"
                  value={credName}
                  onChange={(e) => setCredName(e.target.value)}
                  placeholder="e.g. project-scm-pat"
                  data-testid="pat-name-input"
                  autoComplete="off"
                />
              </label>
              <label className="settings__field">
                <span>Personal access token</span>
                <input
                  type="password"
                  value={pat}
                  onChange={(e) => setPat(e.target.value)}
                  placeholder="Paste the PAT"
                  data-testid="pat-value-input"
                  autoComplete="off"
                />
              </label>
            </div>
            <div className="settings__actions">
              <button
                className="btn btn--primary"
                type="submit"
                disabled={credBusy}
                data-testid="pat-save"
              >
                {credBusy ? "Saving…" : "Save credential"}
              </button>
              {credMsg ? (
                <span
                  className={`settings__msg settings__msg--${credMsg.tone}`}
                  data-testid="pat-msg"
                  role="status"
                >
                  {credMsg.text}
                </span>
              ) : null}
            </div>
          </form>
        ) : (
          <p
            className="muted settings__readonly"
            data-testid="settings-readonly-note"
          >
            You don&apos;t have permission to change these settings.
          </p>
        )}
      </section>

      {/* ── Sync — editable write (ISI-4843, S5): editors get the SyncCard control;
          non-editors keep the honest read-only summary. The write is a full-spec
          compose PUT (buildProjectPutBody) that round-trips goals/egress + the
          opaque sync passthrough (webhookSecretRef/mirror/issueSync). ── */}
      {canEdit ? (
        <SyncCard repo={repo} projectId={projectId} onReload={onReload} />
      ) : (
        <section
          id="settings-sync"
          className="card settings__card"
          data-testid="settings-sync-panel"
        >
          <div className="settings__card-head">
            <h2 className="settings__card-title">Sync</h2>
            <span
              className={`settings__chip settings__chip--${repo.syncEnabled ? "ok" : "muted"}`}
              data-testid="sync-state-chip"
            >
              {repo.syncEnabled ? "On" : "Off"}
            </span>
          </div>
          <p className="muted settings__note" data-testid="repo-sync">
            {repo.syncEnabled
              ? `Polling every ${repo.pollIntervalSeconds}s`
              : "Not configured"}
            {repo.reflectOutbound ? " · reflects outbound" : ""}
          </p>
        </section>
      )}

      {/* ── Docs & conventions (ISI-5303, ISI-5280 WS-E): edit the NON-SECRET
          descriptor fields (spec.conventions + spec.archDocRefs) injected into
          every Run's context envelope. Editors get the DocsCard; non-editors keep
          an honest read-only summary. The write is a full-spec compose PUT via
          buildProjectPutBody, which round-trips repo/sync/goals/egress untouched.
          GUARDRAIL: this card never reads or writes repo auth / secret refs. ── */}
      <DocsCard data={data} projectId={projectId} onReload={onReload} />

      {/* ── Agent rules / Golden path (ISI-8436, parent ISI-8427): an ordered
          list of owner-authored rules the agents treat as TRUSTED governance
          (unlike Docs & conventions, which they merely weigh). Editors manage
          the list; non-editors see it read-only. There is NO agent-authoring
          path in any state — rules are written only through this human path and
          the agent memory-write tool rejects type:"golden_path" by construction
          (WS-B). The write is a full-spec compose PUT via buildProjectPutBody
          with a goldenPath overlay, so repo/sync/goals/egress/docs round-trip
          untouched. ── */}
      <GoldenPathCard data={data} projectId={projectId} onReload={onReload} />
    </>
  );
}

/** ConnectionHealthRail — a pure re-projection of the S1 settings payload (no new
 *  endpoint). At-a-glance status-coloured readout of the whole connection (§2). */
function ConnectionHealthRail({ data }: { data: ProjectSettings }) {
  const { repo, auth } = data;
  const badge = credentialStatusLabel(auth.connected, auth.lastTest);
  const hasRepo = repo.url.trim().length > 0;

  const lastTestTone =
    auth.lastTest === "passed"
      ? "ok"
      : auth.lastTest === "failed"
        ? "bad"
        : "muted";
  const lastTestLabel =
    auth.lastTest === "passed"
      ? "Passed"
      : auth.lastTest === "failed"
        ? "Failed"
        : "Not run";

  const rows: Array<{
    label: string;
    value: string;
    tone: string;
    testId: string;
  }> = [
    {
      label: "Repository",
      value: hasRepo ? "Linked" : "Not linked",
      tone: hasRepo ? "ok" : "muted",
      testId: "health-repo",
    },
    {
      label: "Credential",
      value: badge.label,
      tone: badge.tone,
      testId: "health-cred",
    },
    {
      label: "Last test",
      value: lastTestLabel,
      tone: lastTestTone,
      testId: "health-test",
    },
    {
      label: "Sync",
      value: repo.syncEnabled ? `Every ${repo.pollIntervalSeconds}s` : "Off",
      tone: repo.syncEnabled ? "ok" : "muted",
      testId: "health-sync",
    },
    {
      label: "Provider",
      value: repo.provider,
      tone: "muted",
      testId: "health-provider",
    },
  ];

  return (
    <div
      className="card settings__card settings__health"
      data-testid="settings-health-rail"
    >
      <h2 className="settings__card-title">Connection health</h2>
      <dl className="settings__health-list">
        {rows.map((r) => (
          <div key={r.testId} className="settings__health-row">
            <dt>{r.label}</dt>
            <dd
              className={`settings__health-value settings__health-value--${r.tone}`}
              data-testid={r.testId}
            >
              <span
                className={`settings__dot settings__dot--${r.tone}`}
                aria-hidden="true"
              />
              {r.value}
            </dd>
          </div>
        ))}
      </dl>
    </div>
  );
}

/** Default poll cadence when sync is enabled but no interval is set — mirrors the
 *  CRD default (RepoSyncSpec.PollIntervalSeconds +kubebuilder:default=300). */
const DEFAULT_POLL_SECONDS = 300;
/** CRD floor for the poll interval (RepoSyncSpec.PollIntervalSeconds Minimum=60). */
const MIN_POLL_SECONDS = 60;

// ── S5 (ISI-4843): SyncCard — the net-new WRITE. Promotes the old muted "Sync
// …" line to a real control: an explicit toggle + editable poll interval +
// reflect-outbound opt-in. Enabling maps to spec.repo.sync (nil ⇒ disabled); the
// write is a FULL-SPEC compose PUT via buildProjectPutBody, so the whole sync
// sub-spec (webhookSecretRef/mirror/issueSync) and goals/egress round-trip
// untouched — editing the poll interval never silently drops them.
function SyncCard({
  repo,
  projectId,
  onReload,
}: {
  repo: RepoSettings;
  projectId: string;
  onReload: () => Promise<void>;
}) {
  const [enabled, setEnabled] = useState(repo.syncEnabled);
  const [poll, setPoll] = useState(
    repo.syncEnabled && repo.pollIntervalSeconds
      ? repo.pollIntervalSeconds
      : DEFAULT_POLL_SECONDS,
  );
  const [reflect, setReflect] = useState(repo.reflectOutbound);
  const [busy, setBusy] = useState(false);
  const [msg, setMsg] = useState<Msg | null>(null);

  const onSave = useCallback(
    async (e: FormEvent) => {
      e.preventDefault();
      setMsg(null);
      if (enabled && (!Number.isFinite(poll) || poll < MIN_POLL_SECONDS)) {
        setMsg({
          tone: "bad",
          text: `pollIntervalSeconds: must be at least ${MIN_POLL_SECONDS}`,
        });
        return;
      }
      setBusy(true);
      try {
        const detail = await fetchProjectDetail(projectId);
        if (!detail) {
          setMsg({
            tone: "bad",
            text: "Couldn't read the current project to save — try again.",
          });
          return;
        }
        // Round-trip the authoritative repo URL (never the repo form's unsaved edit).
        const body = buildProjectPutBody(detail, {
          repoUrl: detail.repo.url,
          sync: enabled
            ? {
                enabled: true,
                pollIntervalSeconds: poll,
                reflectOutbound: reflect,
              }
            : { enabled: false },
        });
        const res = await putProject(projectId, body);
        if (res.ok) {
          setMsg({
            tone: "ok",
            text: enabled ? "Sync settings saved." : "Sync disabled.",
          });
          await onReload();
        } else {
          setMsg({ tone: "bad", text: await composeErrorText(res) });
        }
      } catch {
        setMsg({
          tone: "bad",
          text: "The compose endpoint is unreachable — try again.",
        });
      } finally {
        setBusy(false);
      }
    },
    [projectId, enabled, poll, reflect, onReload],
  );

  return (
    <section
      id="settings-sync"
      className="card settings__card"
      data-testid="settings-sync-panel"
    >
      <div className="settings__card-head">
        <h2 className="settings__card-title">Sync</h2>
        <span
          className={`settings__chip settings__chip--${enabled ? "ok" : "muted"}`}
          data-testid="sync-state-chip"
        >
          {enabled ? "On" : "Off"}
        </span>
      </div>
      <p className="muted settings__note">
        Mirror this repository&apos;s issues, pull requests and check runs on a
        poll fallback. Reflect-outbound posts KSquad run status back to the
        provider.
      </p>
      <form
        className="settings__form"
        data-testid="settings-sync-form"
        onSubmit={onSave}
      >
        <label className="settings__toggle">
          <input
            type="checkbox"
            checked={enabled}
            onChange={(e) => setEnabled(e.target.checked)}
            data-testid="sync-enabled-input"
          />
          <span>Sync enabled</span>
        </label>
        <label className="settings__field">
          <span>Poll interval (seconds)</span>
          <input
            type="number"
            min={MIN_POLL_SECONDS}
            step={1}
            value={poll}
            onChange={(e) => setPoll(e.target.valueAsNumber)}
            disabled={!enabled}
            data-testid="sync-poll-input"
          />
        </label>
        <label className="settings__toggle">
          <input
            type="checkbox"
            checked={reflect}
            onChange={(e) => setReflect(e.target.checked)}
            disabled={!enabled}
            data-testid="sync-reflect-input"
          />
          <span>Reflect outbound (post run status back to the provider)</span>
        </label>
        <div className="settings__actions">
          <button
            className="btn btn--primary"
            type="submit"
            disabled={busy}
            data-testid="sync-save"
          >
            {busy ? "Saving…" : "Save sync settings"}
          </button>
          {msg ? (
            <span
              className={`settings__msg settings__msg--${msg.tone}`}
              data-testid="sync-msg"
              role="status"
            >
              {msg.text}
            </span>
          ) : null}
        </div>
      </form>
    </section>
  );
}

/** Max conventions length surfaced in the char counter — advisory only; the CRD
 *  itself sets no hard cap, but a visible ceiling keeps the field from becoming a
 *  dumping ground that bloats every Run's context envelope. */
const CONVENTIONS_SOFT_MAX = 4000;

// ── ISI-5303 (ISI-5280 WS-E): DocsCard — edit the NON-SECRET project descriptor
// fields. `conventions` is free-form guidance (a <textarea>); `archDocRefs` is a
// list of URLs / repo-relative paths (an add/remove row editor). Both are
// injected into every Run's context envelope by the contextsource controller.
// The write is a FULL-SPEC compose PUT via buildProjectPutBody with a `docs`
// overlay, so repo/sync/goals/egress round-trip untouched. GUARDRAIL: this card
// renders no credential input and overlays only these two owned fields — repo
// auth / secret refs can never be read or written here.
function DocsCard({
  data,
  projectId,
  onReload,
}: {
  data: ProjectSettings;
  projectId: string;
  onReload: () => Promise<void>;
}) {
  const {
    conventions: initialConventions,
    archDocRefs: initialRefs,
    canEdit,
  } = data;
  const [conventions, setConventions] = useState(initialConventions ?? "");
  // One editable row per ref, plus never-empty so the editor always shows an input.
  const [refs, setRefs] = useState<string[]>(
    initialRefs && initialRefs.length ? [...initialRefs] : [""],
  );
  const [busy, setBusy] = useState(false);
  const [msg, setMsg] = useState<Msg | null>(null);

  const setRefAt = useCallback((i: number, v: string) => {
    setRefs((prev) => prev.map((r, idx) => (idx === i ? v : r)));
  }, []);
  const addRef = useCallback(() => setRefs((prev) => [...prev, ""]), []);
  const removeRef = useCallback((i: number) => {
    setRefs((prev) => {
      const next = prev.filter((_, idx) => idx !== i);
      return next.length ? next : [""];
    });
  }, []);

  const onSave = useCallback(
    async (e: FormEvent) => {
      e.preventDefault();
      setMsg(null);
      setBusy(true);
      try {
        const detail = await fetchProjectDetail(projectId);
        if (!detail) {
          setMsg({
            tone: "bad",
            text: "Couldn't read the current project to save — try again.",
          });
          return;
        }
        const body = buildProjectPutBody(detail, {
          // Round-trip the authoritative repo URL (never an unsaved repo-form edit).
          repoUrl: detail.repo.url,
          docs: { conventions, archDocRefs: refs },
        });
        const res = await putProject(projectId, body);
        if (res.ok) {
          setMsg({ tone: "ok", text: "Docs & conventions saved." });
          await onReload();
        } else {
          setMsg({ tone: "bad", text: await composeErrorText(res) });
        }
      } catch {
        setMsg({
          tone: "bad",
          text: "The compose endpoint is unreachable — try again.",
        });
      } finally {
        setBusy(false);
      }
    },
    [projectId, conventions, refs, onReload],
  );

  if (!canEdit) {
    const roRefs = (initialRefs ?? []).filter((r) => r.trim().length > 0);
    return (
      <section
        id="settings-docs"
        className="card settings__card"
        data-testid="settings-docs-panel"
      >
        <div className="settings__card-head">
          <h2 className="settings__card-title">Docs &amp; conventions</h2>
        </div>
        <dl className="settings__health-list" data-testid="docs-readonly">
          <div className="settings__health-row">
            <dt>Conventions</dt>
            <dd className="settings__health-value">
              {initialConventions?.trim() ? initialConventions : "None set"}
            </dd>
          </div>
          <div className="settings__health-row">
            <dt>Arch-doc refs</dt>
            <dd className="settings__health-value">
              {roRefs.length ? roRefs.join(", ") : "None set"}
            </dd>
          </div>
        </dl>
      </section>
    );
  }

  return (
    <section
      id="settings-docs"
      className="card settings__card"
      data-testid="settings-docs-panel"
    >
      <div className="settings__card-head">
        <h2 className="settings__card-title">Docs &amp; conventions</h2>
      </div>
      <p className="muted settings__note">
        Project conventions and architecture-doc references are injected into
        every agent run&apos;s context. These are non-secret descriptor fields.
      </p>
      <p
        className="muted settings__note"
        data-testid="docs-guardrail"
        role="note"
      >
        🔒 This panel edits descriptor text only. Repository credentials and
        secret references live under Access &amp; credentials and are never read
        or changed here.
      </p>
      <form
        className="settings__form"
        data-testid="settings-docs-form"
        onSubmit={onSave}
      >
        <label className="settings__field">
          <span>Conventions</span>
          <textarea
            rows={6}
            value={conventions}
            maxLength={CONVENTIONS_SOFT_MAX}
            onChange={(e) => setConventions(e.target.value)}
            placeholder="Coding style, review norms, branch conventions…"
            data-testid="docs-conventions-input"
          />
          <span
            className="muted settings__hint"
            data-testid="docs-conventions-count"
          >
            {conventions.length}/{CONVENTIONS_SOFT_MAX}
          </span>
        </label>
        <fieldset className="settings__field" data-testid="docs-refs">
          <span>Arch-doc references (URLs or repo-relative paths)</span>
          {refs.map((r, i) => (
            <div key={i} className="settings__row">
              <input
                type="text"
                value={r}
                onChange={(e) => setRefAt(i, e.target.value)}
                placeholder="https://… or docs/architecture.md"
                data-testid={`docs-ref-input-${i}`}
              />
              <button
                type="button"
                className="btn btn--ghost"
                onClick={() => removeRef(i)}
                aria-label={`Remove reference ${i + 1}`}
                data-testid={`docs-ref-remove-${i}`}
              >
                Remove
              </button>
            </div>
          ))}
          <button
            type="button"
            className="btn btn--ghost"
            onClick={addRef}
            data-testid="docs-ref-add"
          >
            Add reference
          </button>
        </fieldset>
        <div className="settings__actions">
          <button
            className="btn btn--primary"
            type="submit"
            disabled={busy}
            data-testid="docs-save"
          >
            {busy ? "Saving…" : "Save docs & conventions"}
          </button>
          {msg ? (
            <span
              className={`settings__msg settings__msg--${msg.tone}`}
              data-testid="docs-msg"
              role="status"
            >
              {msg.text}
            </span>
          ) : null}
        </div>
      </form>
    </section>
  );
}

/** A stable id for a newly-authored rule (MemKeys `fact.subject`). Prefers
 *  crypto.randomUUID; falls back where it's unavailable (older jsdom). */
function newRuleId(): string {
  if (typeof crypto !== "undefined" && typeof crypto.randomUUID === "function")
    return crypto.randomUUID();
  return `rule-${Date.now()}-${Math.random().toString(36).slice(2, 8)}`;
}

type RuleEditor = {
  mode: "add" | "edit";
  /** Index being edited; null for a brand-new rule. */
  index: number | null;
  text: string;
  enabled: boolean;
};

// ── ISI-8436 (parent ISI-8427): GoldenPathCard — manage the ordered, owner-
// authored "golden path" ruleset the agents treat as TRUSTED governance. The
// card teaches the trusted-vs-untrusted distinction in every state (a Trusted
// chip + an owner-only guardrail note), surfaces the bounded-injection caps
// (count meter + per-rule counter, mirroring WS-A/WS-B's enforced constants),
// and exposes NO agent-authoring affordance anywhere — "read-only" means a human
// viewer without write-tier, never an agent. Local edits (add/edit/remove/
// reorder/toggle) mutate a working copy; the card-level Save persists the whole
// list through the human-authenticated compose PUT (buildProjectPutBody with a
// goldenPath overlay), which the server projects into MemKeys golden_path facts.
function GoldenPathCard({
  data,
  projectId,
  onReload,
}: {
  data: ProjectSettings;
  projectId: string;
  onReload: () => Promise<void>;
}) {
  const { canEdit } = data;
  const limits = useMemo(() => goldenPathLimits(data), [data]);
  const initial = useMemo<GoldenPathRule[]>(
    () => data.goldenPath ?? [],
    [data.goldenPath],
  );

  const [rules, setRules] = useState<GoldenPathRule[]>(initial);
  const [editor, setEditor] = useState<RuleEditor | null>(null);
  const [confirmRemove, setConfirmRemove] = useState<number | null>(null);
  const [busy, setBusy] = useState(false);
  const [msg, setMsg] = useState<Msg | null>(null);
  const [announce, setAnnounce] = useState("");

  const dirty = useMemo(
    () => JSON.stringify(rules) !== JSON.stringify(initial),
    [rules, initial],
  );
  const atCeiling = goldenPathAtCeiling(rules, limits);
  const editorError = editor
    ? goldenPathRuleError(editor.text, limits.maxLen)
    : null;

  const startAdd = useCallback(() => {
    setConfirmRemove(null);
    setEditor({ mode: "add", index: null, text: "", enabled: true });
  }, []);
  const startEdit = useCallback(
    (i: number) => {
      setConfirmRemove(null);
      setEditor({
        mode: "edit",
        index: i,
        text: rules[i].text,
        enabled: rules[i].enabled,
      });
    },
    [rules],
  );
  const cancelEditor = useCallback(() => setEditor(null), []);

  const saveEditorRule = useCallback(() => {
    setEditor((ed) => {
      if (!ed) return null;
      if (goldenPathRuleError(ed.text, limits.maxLen)) return ed; // keep open
      const rule: GoldenPathRule = {
        id:
          ed.mode === "edit" && ed.index !== null
            ? rules[ed.index].id
            : newRuleId(),
        text: ed.text.trim(),
        enabled: ed.enabled,
      };
      setRules((prev) =>
        ed.mode === "edit" && ed.index !== null
          ? prev.map((r, i) => (i === ed.index ? rule : r))
          : [...prev, rule],
      );
      return null;
    });
  }, [limits.maxLen, rules]);

  const toggleRule = useCallback((i: number) => {
    setRules((prev) =>
      prev.map((r, idx) => (idx === i ? { ...r, enabled: !r.enabled } : r)),
    );
  }, []);
  const removeRule = useCallback((i: number) => {
    setRules((prev) => prev.filter((_, idx) => idx !== i));
    setConfirmRemove(null);
  }, []);
  const move = useCallback((i: number, dir: -1 | 1) => {
    setRules((prev) => {
      const next = moveGoldenPathRule(prev, i, dir);
      if (next !== prev)
        setAnnounce(`Moved rule ${i + 1} to position ${i + 1 + dir}.`);
      return next;
    });
  }, []);

  const onSave = useCallback(async () => {
    setMsg(null);
    setBusy(true);
    try {
      const detail = await fetchProjectDetail(projectId);
      if (!detail) {
        setMsg({
          tone: "bad",
          text: "Couldn't read the current project to save — try again.",
        });
        return;
      }
      const body = buildProjectPutBody(detail, {
        // Round-trip the authoritative repo URL (never an unsaved repo-form edit).
        repoUrl: detail.repo.url,
        goldenPath: rules,
      });
      const res = await putProject(projectId, body);
      if (res.ok) {
        setMsg({ tone: "ok", text: "Agent rules saved." });
        await onReload();
      } else {
        setMsg({ tone: "bad", text: await composeErrorText(res) });
      }
    } catch {
      setMsg({
        tone: "bad",
        text: "The compose endpoint is unreachable — try again.",
      });
    } finally {
      setBusy(false);
    }
  }, [projectId, rules, onReload]);

  const trustedChip = (
    <span
      className="settings__chip settings__chip--ok"
      data-testid="golden-path-trusted-chip"
    >
      🛡 Trusted · owner-authored
    </span>
  );
  const lead = (
    <p className="muted settings__note">
      An ordered list of rules your agents follow. Unlike Docs &amp; conventions
      (context the agent weighs), the golden path is injected as trusted
      instructions — the agents treat it as governance to obey.
    </p>
  );
  const guardrail = (
    <p
      className="muted settings__note"
      data-testid="golden-path-guardrail"
      role="note"
    >
      🔒 Owner-authored only. Agents can read these rules but can never add,
      edit, disable, or reorder them — the write path is fenced to project
      owners.
    </p>
  );

  // ── Read-only viewer (no write-tier). Human viewer, never an agent. ──
  if (!canEdit) {
    const roRules = initial;
    return (
      <section
        id="settings-golden-path"
        className="card settings__card"
        data-testid="settings-golden-path-panel"
      >
        <div className="settings__card-head">
          <h2 className="settings__card-title">Agent rules</h2>
          {trustedChip}
        </div>
        {lead}
        <p
          className="muted settings__note"
          data-testid="golden-path-readonly"
          role="note"
        >
          Only project owners with write access can edit the golden path. Agents
          never can.
        </p>
        {roRules.length === 0 ? (
          <EmptyState
            testId="golden-path-empty"
            title="No rules yet"
            why="No agent rules have been defined for this project."
          />
        ) : (
          <ol className="settings__golden-list" data-testid="golden-path-list">
            {roRules.map((r, i) => (
              <li
                key={r.id}
                className={`settings__golden-row${r.enabled ? "" : " settings__golden-row--off"}`}
                data-testid={`golden-path-rule-${i}`}
              >
                <span className="settings__golden-order" aria-hidden="true">
                  {i + 1}
                </span>
                <span className="settings__golden-text">{r.text}</span>
                <span className="settings__chip settings__chip--muted">
                  {r.enabled ? "On" : "Off"}
                </span>
              </li>
            ))}
          </ol>
        )}
      </section>
    );
  }

  // ── Editable (write-tier). ──
  const showEmpty = rules.length === 0 && !editor;
  const countFraction =
    limits.maxRules > 0 ? rules.length / limits.maxRules : 0;
  const editorLen = editor?.text.length ?? 0;
  const editorTone = goldenPathCounterTone(editorLen, limits.maxLen);

  return (
    <section
      id="settings-golden-path"
      className="card settings__card"
      data-testid="settings-golden-path-panel"
    >
      <div className="settings__card-head">
        <h2 className="settings__card-title">Agent rules</h2>
        {trustedChip}
      </div>
      {lead}
      {guardrail}

      {/* Count meter + per-rule length hint (mirrors WS-A/WS-B caps). */}
      <div className="settings__golden-meter">
        <span
          className={`settings__golden-count${atCeiling ? " settings__golden-count--warn" : ""}`}
          data-testid="golden-path-count"
        >
          {rules.length} of {limits.maxRules} rules
        </span>
        <span className="settings__golden-bar" aria-hidden="true">
          <span
            className={`settings__golden-bar-fill${atCeiling ? " settings__golden-bar-fill--warn" : ""}`}
            style={{
              width: `${Math.min(100, Math.round(countFraction * 100))}%`,
            }}
          />
        </span>
        <span className="muted settings__hint">
          up to {limits.maxLen} chars each
        </span>
      </div>

      {showEmpty ? (
        <EmptyState
          testId="golden-path-empty"
          title="No rules yet"
          why="Define the rules your agents must follow in this project. They're injected as trusted instructions on every run."
          ctaLabel="+ Add your first rule"
          onCta={startAdd}
        />
      ) : (
        <ol className="settings__golden-list" data-testid="golden-path-list">
          {rules.map((r, i) => (
            <li
              key={r.id}
              className={`settings__golden-row${r.enabled ? "" : " settings__golden-row--off"}`}
              data-testid={`golden-path-rule-${i}`}
            >
              <span
                className="settings__golden-handle"
                aria-hidden="true"
                title="Drag to reorder (or use Move up / Move down)"
              >
                ⠿
              </span>
              <span
                className={`settings__golden-order${r.enabled ? "" : " settings__golden-order--off"}`}
                aria-hidden="true"
              >
                {i + 1}
              </span>
              <span
                className={`settings__golden-text${r.enabled ? "" : " settings__golden-text--off"}`}
              >
                {r.text}
              </span>
              <span
                className="muted settings__hint settings__golden-rowcount"
                data-testid={`golden-path-rulecount-${i}`}
              >
                {r.text.length}/{limits.maxLen}
              </span>
              <div className="settings__golden-reorder">
                <button
                  type="button"
                  className="btn btn--ghost"
                  onClick={() => move(i, -1)}
                  disabled={i === 0}
                  aria-label={`Move rule ${i + 1} up`}
                  data-testid={`golden-path-up-${i}`}
                >
                  ↑
                </button>
                <button
                  type="button"
                  className="btn btn--ghost"
                  onClick={() => move(i, 1)}
                  disabled={i === rules.length - 1}
                  aria-label={`Move rule ${i + 1} down`}
                  data-testid={`golden-path-down-${i}`}
                >
                  ↓
                </button>
              </div>
              <label className="settings__toggle settings__golden-toggle">
                <input
                  type="checkbox"
                  checked={r.enabled}
                  onChange={() => toggleRule(i)}
                  aria-label={`Rule ${i + 1} enabled`}
                  data-testid={`golden-path-toggle-${i}`}
                />
                <span>{r.enabled ? "On" : "Off"}</span>
              </label>
              <button
                type="button"
                className="btn btn--ghost"
                onClick={() => startEdit(i)}
                data-testid={`golden-path-edit-${i}`}
              >
                Edit
              </button>
              {confirmRemove === i ? (
                <span
                  className="settings__golden-confirm"
                  data-testid={`golden-path-confirm-${i}`}
                >
                  <button
                    type="button"
                    className="btn btn--ghost settings__msg--bad"
                    onClick={() => removeRule(i)}
                    data-testid={`golden-path-remove-confirm-${i}`}
                  >
                    Confirm remove
                  </button>
                  <button
                    type="button"
                    className="btn btn--ghost"
                    onClick={() => setConfirmRemove(null)}
                  >
                    Cancel
                  </button>
                </span>
              ) : (
                <button
                  type="button"
                  className="btn btn--ghost"
                  onClick={() => setConfirmRemove(i)}
                  aria-label={`Remove rule ${i + 1}`}
                  data-testid={`golden-path-remove-${i}`}
                >
                  Remove
                </button>
              )}
            </li>
          ))}
        </ol>
      )}

      {/* Inline add/edit editor (one editor for both). */}
      {editor ? (
        <div
          className="settings__golden-editor"
          data-testid="golden-path-editor"
        >
          <label className="settings__field">
            <span>{editor.mode === "add" ? "New rule" : "Edit rule"}</span>
            <textarea
              rows={3}
              value={editor.text}
              onChange={(e) =>
                setEditor((ed) => (ed ? { ...ed, text: e.target.value } : ed))
              }
              placeholder="e.g. Always run the full test suite before opening a PR."
              data-testid="golden-path-editor-input"
            />
            <span
              className={`settings__hint settings__golden-editcount settings__golden-editcount--${editorTone}`}
              data-testid="golden-path-editor-count"
            >
              {editorLen}/{limits.maxLen}
            </span>
          </label>
          <label className="settings__toggle">
            <input
              type="checkbox"
              checked={editor.enabled}
              onChange={(e) =>
                setEditor((ed) =>
                  ed ? { ...ed, enabled: e.target.checked } : ed,
                )
              }
              data-testid="golden-path-editor-enabled"
            />
            <span>Enabled</span>
          </label>
          {editorError ? (
            <p
              className="settings__msg settings__msg--bad"
              data-testid="golden-path-editor-error"
              role="status"
            >
              {editorError}
            </p>
          ) : null}
          <div className="settings__actions">
            <button
              type="button"
              className="btn btn--primary"
              onClick={saveEditorRule}
              disabled={editorError !== null}
              data-testid="golden-path-editor-save"
            >
              Save rule
            </button>
            <button
              type="button"
              className="btn btn--ghost"
              onClick={cancelEditor}
              data-testid="golden-path-editor-cancel"
            >
              Cancel
            </button>
          </div>
        </div>
      ) : null}

      {/* Footer: add + persist. */}
      {!showEmpty ? (
        <div className="settings__golden-footer">
          <button
            type="button"
            className="btn btn--ghost"
            onClick={startAdd}
            disabled={atCeiling || editor !== null}
            data-testid="golden-path-add"
          >
            + Add rule
          </button>
          <p className="muted settings__note">
            {atCeiling
              ? `Maximum ${limits.maxRules} rules reached — remove or disable one to add another.`
              : "Drag the handle to reorder · order is the order agents read them."}
          </p>
        </div>
      ) : null}

      <div className="settings__actions">
        <button
          type="button"
          className="btn btn--primary"
          onClick={() => void onSave()}
          disabled={busy || !dirty || editor !== null}
          data-testid="golden-path-save"
        >
          {busy ? "Saving…" : "Save agent rules"}
        </button>
        {dirty && editor === null ? (
          <span
            className="muted settings__hint"
            data-testid="golden-path-dirty"
          >
            Unsaved changes
          </span>
        ) : null}
        {msg ? (
          <span
            className={`settings__msg settings__msg--${msg.tone}`}
            data-testid="golden-path-msg"
            role="status"
          >
            {msg.text}
          </span>
        ) : null}
      </div>
      <span className="sr-only" role="status" aria-live="polite">
        {announce}
      </span>
    </section>
  );
}

/** Map a credential-create outcome to honest copy (the value never appears). */
function credCreateErrorText(
  outcome: ReturnType<typeof classifyCreateStatus>,
): string {
  switch (outcome) {
    case "select-team":
      return "Select a team before storing this credential.";
    case "conflict":
      return "A credential with this name already exists — choose a different name.";
    case "invalid":
      return "The credential name or token is invalid.";
    case "denied":
      return "You don't have permission to store a credential here.";
    case "unsupported":
      return "This credential type can't be stored from here.";
    default:
      return "The credential store is unhappy — try again.";
  }
}
