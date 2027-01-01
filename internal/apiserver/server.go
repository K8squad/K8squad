package apiserver

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/gorilla/mux"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/K8squad/K8squad/internal/artifactbrowser"
	"github.com/K8squad/K8squad/internal/buildbrowser"
	"github.com/K8squad/K8squad/internal/discussion"
	"github.com/K8squad/K8squad/internal/idemkey"
	"github.com/K8squad/K8squad/pkg/auth"
	"github.com/K8squad/K8squad/pkg/events"
	"github.com/K8squad/K8squad/pkg/search"
)

// ============================================================================
// The apiserver HTTP host (§17.3) — the binary the console BFF proxies to
// ============================================================================
//
// This is the parent router internal/discussion's Handler.Mount doc calls "the parent router
// the apiserver makes". It is the ONE gorilla/mux root that:
//   1. mounts the §7.5 discussion surface behind the §13 BFF authz choke point,
//   2. hosts the §4.4 SSE run-progress hub at GET /api/runs/{id}/stream (8.2),
//   3. exposes health/readiness for the Deployment probes,
//   4. declares the build-browser (8.7d) and squad-overview (8.1) read-model routes as
//      documented 501s until their backing read models land (see the ISI-2750 child issues) —
//      an honest, discoverable contract rather than a 404 the BFF cannot distinguish from a bug.
//
// Identity: the router trusts NOTHING from the caller except the forwarded ksquad_session cookie,
// which the CookieAuthenticator resolves into the server-derived AuthorContext (auth.go). Every
// gated route rides discussion.BFFAuthz(authenticator).

// ReadinessChecker reports whether a backing dependency (e.g. Postgres) is serving. The host
// gates /readyz on it; /healthz is liveness-only and never depends on it (a DB blip must not
// trigger a pod restart loop).
type ReadinessChecker interface {
	Ready(ctx context.Context) error
}

// Server bundles the root router and its dependencies. Build it with NewServer and serve
// Server.Handler() from an http.Server.
type Server struct {
	router     *mux.Router
	hub        *Hub
	projectHub *ProjectHub
	// listingCache is the D5b tier-1 in-process directory-listing cache (ISI-5499, ADR-0025
	// §D5b): it collapses the O(users) PVC walk for N concurrent viewers of the same project
	// at the same generation into ONE walk. Allocated by NewServer; nil-safe in cachedListDir
	// (a &Server{} test literal without it simply caches nothing).
	listingCache *listingCache
}

// Options wires the host's collaborators. Authenticator and Discussion are required for the
// gated surface; Ready is optional (nil ⇒ /readyz always 200, for a DB-less dev run); Overview is
// optional (nil ⇒ GET /api/squad/overview keeps its documented 501 until the informer cache is
// wired, for a cluster-less dev run).
type Options struct {
	Authenticator discussion.Authenticator
	Discussion    *discussion.Handler
	Ready         ReadinessChecker
	Overview      SquadOverviewReader // 8.1 squad-overview read model; nil ⇒ documented 501
	// SquadSeries is the ISI-5706 WS-1c fleet overview time-series read model
	// (GET /api/squad/overview/series): the fleet-wide generalization of the
	// per-project overview series (runs-by-status + token-sum from the informer
	// cache, tickets-by-status-over-time from the coord status-history seam). Nil
	// ⇒ the route keeps its documented 501 (a cluster-less dev run), exactly like
	// Overview and ProjectOverview.
	SquadSeries *SquadSeriesService
	// Teams is the Teams LIST read model (ISI-3953, gap G4): GET /api/teams
	// enumerates the Teams the caller may see (admin ⇒ fleet-wide, tenant ⇒ own
	// Team). nil ⇒ documented 501, exactly like Overview.
	Teams TeamsReader
	// FleetList is the ISI-3963 fleet-aware Teams/Agents/Skills/Roles list read
	// model (GET /api/squad/{teams,teams/{uid},agents,skills,roles}, ADR-0010 /
	// ISI-3941 Phase 1). Admin ⇒ fleet-wide, tenant ⇒ own squad. Nil ⇒ the routes
	// keep their documented 501 (cluster-less dev run), exactly like Overview.
	FleetList FleetListReader
	// AgentActivity is the ISI-5704 / WS-1a agent-activity aggregate read model
	// (GET /api/squad/agents/activity): per-agent current-or-last run with a
	// server-classified last-thinking snippet + running/idle/blocked counts, the
	// server half that retires the overview's per-run N+1. Admin ⇒ fleet-wide,
	// tenant ⇒ own squad. Nil ⇒ the route keeps its documented 501, like FleetList.
	AgentActivity AgentActivityReader
	// Credentials is the 8.6 credential/auth-state read model; nil ⇒ GET /api/credentials
	// keeps its documented 501 (cluster-less dev run), exactly like Overview.
	Credentials CredentialOverviewReader // 8.6 credential read model; nil ⇒ documented 501
	// SecretWriter is the E3-S1 managed-credential write surface (ISI-3679, AD-6):
	// POST /api/credentials creates one label-scoped Secret in the caller's team
	// namespace. Nil ⇒ the POST keeps its documented 501 (cluster-less dev run).
	SecretWriter *SecretWriteService
	// CredentialTester is the E3-S2 test-connection surface (ISI-3680, AD-7):
	// POST /api/credentials/{name}/test probes the STORED managed credential
	// server-side and caches the last result as Team annotations. Nil ⇒ the
	// route keeps its documented 501 (cluster-less dev run).
	CredentialTester *CredentialTestService
	// RepoAuthTest is the E4-S1 repo auth Test-connection surface (ISI-3683,
	// AD-7): POST /api/projects/repo-auth/test probes a STORED provider
	// credential server-side ({ok,detail}, secret never returned) and caches
	// the last result on the Team annotation. Nil ⇒ the POST keeps its
	// documented 501 (cluster-less dev run), exactly like SecretWriter.
	RepoAuthTest *RepoAuthTestService
	Hub          *Hub // optional; NewServer allocates one when nil
	// ProjectHub is the ISI-5194 per-project SSE fan-out bus behind GET
	// /api/projects/{projectId}/stream (the transport the ticket Activity view and the
	// discussion Room ride, unblocking ISI-5174 live-append). Optional; NewServer allocates
	// one when nil. Publishers reach it via Server.ProjectHub().
	ProjectHub *ProjectHub
	// Builds is the 8.7a build-browser read-model (behind the 8.7d gate, ISI-2759). When nil the
	// build routes keep answering the documented 501 (dev run without a Run source wired).
	Builds *buildbrowser.Service
	// Dashboard is the 8.8a per-Project dashboard read model (ISI-2906). When nil the dashboard
	// route keeps answering the documented 501 (dev run without an informer cache wired).
	Dashboard *DashboardService
	// ProjectOverview is the project-overview time-series read model (ISI-4509 / ISI-4505 S4):
	// the window-parameterized tickets-by-status-over-time + runs-by-status + token-sum backing.
	// When nil the /overview route keeps the documented 501 (dev run without an informer cache).
	// (Distinct from Overview above, which is the 8.1 squad-overview reader.)
	ProjectOverview *OverviewService
	// GithubStatus is the S5b GitHub-status read model over the scm mirror (ISI-3956). When nil
	// the /github route keeps answering the documented 501 (dev run without the mirror reader
	// wired) so the S5c tab renders "not available yet".
	GithubStatus *GithubStatusService
	// GithubSummary is the ISI-5705 (WS-1b) fleet-wide GitHub roll-up read model
	// over the scm mirror behind GET /api/squad/github. When nil the route keeps
	// answering the documented 501 (dev run without the mirror reader + overview
	// cache wired) so the Fleet overview's GitHub strip degrades honestly.
	GithubSummary *GithubSummaryService
	// GithubSync is the ISI-4011 "Sync now" write surface: POST
	// /api/projects/{projectId}/github/sync bumps the scm-sync-trigger annotation on the
	// Project CR so the reposync reconciler fires immediately. Requires contributor+
	// RBAC; includes a 30-s per-project debounce (ADR-0013 §Open Q3). Nil ⇒ the
	// route answers the documented 501 (a cluster-less dev run without a writer client).
	GithubSync *GithubSyncService
	// ProjectSettings is the S1 per-Project settings read model (ISI-3999): GET
	// /api/projects/{projectId}/settings projects a single Project's SCM/config
	// state (repo url/ref/provider/sync + auth.connected + last-test tri-state +
	// canEdit) for the console Settings tab (S2). When nil the route keeps the
	// documented 501 (a cluster-less dev run without an informer cache), exactly
	// like Dashboard. It rides the SAME §12.3 choke point + requireProjectRole
	// gate as the dashboard — no settings-specific authz path.
	ProjectSettings *ProjectSettingsService
	// CredentialTypes is the WS-9 S1 (ISI-5811) per-project credential-type read
	// model: GET /api/projects/{projectId}/credential-types projects the
	// intersection of the tool-credential binding registry (pkg/toolcred) and the
	// [sec]-gated skills/MCPServers enabled on the project, each with its go-live
	// gate-state. When nil the route keeps the documented 501 (cluster-less dev
	// run without an informer cache), exactly like ProjectSettings. It rides the
	// SAME §12.3 choke point + requireProjectRole(viewer) gate as settings.
	CredentialTypes *CredentialTypesService
	// ReviewAutomation is the E1 (ISI-4763 / ISI-4750) PR-review-automation config
	// service: GET (member+) / PUT-PATCH (contributor+)
	// /api/projects/{projectId}/repo/review-automation reads and persists
	// spec.repo.reviewAutomation behind the SAME §12.3 choke point +
	// requireProjectRole(viewer) gate; the contributor write-tier is enforced in
	// the handler. When nil the route keeps the documented 501 (cluster-less dev),
	// exactly like the other write models.
	ReviewAutomation *ReviewAutomationService
	// IssueTriage is the ISI-5595 WS-E issue auto-triage config service: GET
	// (member+) / PUT-PATCH (contributor+) /api/projects/{projectId}/repo/issue-triage
	// reads and persists spec.repo.automation.issueTriage behind the SAME §12.3
	// choke point + requireProjectRole(viewer) gate as review-automation; the
	// contributor write-tier is enforced in the handler. Nil ⇒ the route keeps the
	// documented 501 (cluster-less dev).
	IssueTriage *IssueTriageService
	// CiFailure is the ISI-5595 WS-E Actions CI-failure triage config service: GET
	// (member+) / PUT-PATCH (contributor+) /api/projects/{projectId}/repo/ci-automation
	// reads and persists spec.repo.automation.ciFailure. Same gate/discipline as
	// IssueTriage; nil ⇒ 501.
	CiFailure *CiFailureService
	// Artifacts is the 8.3 artifact-browser read-model (coordination-record blobs + handoff
	// outputs, ISI-2900). When nil the artifact routes keep answering the documented 501
	// (dev run without the coord store wired).
	Artifacts *artifactbrowser.Service
	// Killer is the 3.3 run-kill seam (CancelEnter on the coord claim,
	// ISI-2884). When nil the kill route keeps answering the documented 501
	// (dev run without the coord store wired).
	Killer RunKiller
	// AuditLog is the audit log read model (ISI-2881). When nil the audit route
	// keeps answering the documented 501 (dev run without the database wired).
	AuditLog AuditLogReader
	// Auth is the Epic 15 identity seam (15.1 /auth/* + 15.2 /admin/users, ISI-2920).
	// A zero Service ⇒ the routes are not mounted (pre-Epic-15 host shape).
	Auth AuthRoutesOptions
	// AuditTrail is the 2.6 audit-log read model (coord.audit_log query surface,
	// ISI-2881). Nil ⇒ GET /api/audit keeps its documented 501 (a DB-less dev run),
	// exactly like the other read models.
	AuditTrail AuditTrailReader
	// WorkItemState is the 8.14a human board-lane transition op (coord.HumanStateStore,
	// ISI-2909). Nil ⇒ PATCH /api/work-items/{id}/state keeps its documented 501 (a
	// DB-less dev run), exactly like the read models above.
	WorkItemState WorkItemStateTransitioner
	// WorkItemWrites is the S3 human create + field-edit op (coord.WorkItemWriteStore,
	// ISI-3959): POST /api/projects/{projectId}/work-items and PATCH /api/work-items/{id}.
	// Nil ⇒ those routes keep the documented 501 (a DB-less dev run), exactly like the
	// state route above. State edits stay on the separate .../state path.
	WorkItemWrites WorkItemWriter
	// WorkItemComments is the ISI-4406 human comment write op (coord.WorkItemWriteStore's
	// AppendHumanComment): POST /api/work-items/{id}/comments — the post-box half of the
	// S3 ticket-detail composer. Nil ⇒ the route keeps the documented 501 (a DB-less dev
	// run), exactly like the create/edit siblings. Agents keep the run-token comment path.
	WorkItemComments WorkItemCommenter
	// WorkItemDispatch is the ADR-0022 board dispatch op (coord.WorkItemDispatchStore,
	// ISI-4411): POST /api/work-items/{id}/dispatch — record the human's agent choice
	// as intent + advance backlog→todo so Intake starts the Run with that agent. Nil ⇒
	// the route keeps the documented 501 (a DB-less dev run), exactly like the siblings.
	WorkItemDispatch WorkItemDispatcher
	// GithubIssueDispatch is the ISI-4783 / ISI-4749 Epic-2 bridge: POST
	// /api/projects/{projectId}/github/issues/{number}/assign — find-or-create the
	// work item mirroring a GitHub issue (idempotent on ksquad.github.issue=owner/repo#N)
	// and dispatch the chosen agent in one call. Nil ⇒ the route keeps the documented
	// 501 (a DB-less/cache-less dev run), exactly like the dispatch sibling.
	GithubIssueDispatch GithubIssueDispatcher
	// GithubIssueMirror lets the Epic-2 bridge mint a ticket carrying the REAL
	// upstream issue (body + comments) by reading the §5.4 scm mirror locally
	// (ISI-5308 WS-D.1), instead of the stub placeholder body. Nil ⇒ the bridge
	// keeps the stub body (unchanged behaviour); it is a pure read enrichment and
	// never gates the dispatch.
	GithubIssueMirror GithubIssueMirrorReader
	// DiscussionProposals is the ISI-4928 proposal confirm/dismiss seam: the discussion
	// Store's decision-lifecycle ops (proposed → confirmed|dismissed|executed) driven by
	// proposalConfirmHandler/proposalDismissHandler, which fan ONLY into the existing
	// authoring seams above (WorkItemWrites + WorkItemDispatch). Set together with those
	// two; nil (or a missing seam) ⇒ the proposal routes keep the documented 501.
	DiscussionProposals ProposalLifecycle
	// DiscussionDecisions is the ISI-5536 decision_request answer/reject seam (ADR-0026 §4.4/§5):
	// the discussion Store's decision-lifecycle ops (open → answered|rejected) driven by
	// decisionAnswerHandler/decisionRejectHandler, whose continuation reuses WorkItemDispatch to
	// resume the raising agent. Set together with WorkItemDispatch; nil (or a missing seam) ⇒ the
	// decision-request answer/reject routes keep the documented 501.
	DiscussionDecisions DecisionLifecycle
	// DiscussionThreads is the ISI-7708 thread-existence seam the human thread →
	// work-items mint rides (implemented by *discussion.Store): it proves the
	// addressed thread exists in the caller's scope before any ticket is created
	// from it. Set together with WorkItemWrites; nil (or a missing seam) ⇒ the
	// thread work-items route keeps the documented 501.
	DiscussionThreads DiscussionThreadReader
	// DiscussionThreadFiling is the ADR-0038 S1 agent-filing seam on the same
	// verb (ISI-8712, parent ISI-8708): the custodian assertion + the filing
	// ledger (implemented by *discussion.Store). Nil ⇒ the agent lane degrades
	// closed (the flag-off 403); the human path is unaffected.
	DiscussionThreadFiling ThreadFilingStore
	// DiscussionAgentFilingEnabled is the ADR-0038 D5 dark flag (chart key
	// controlPlane.apiserver.discussion.agentFiling.enabled, default false;
	// env KSQUAD_DISCUSSION_AGENT_FILING=1). Flag off ⇒ agent principals keep
	// the human-only 403; humans are unaffected in both positions.
	DiscussionAgentFilingEnabled bool
	// WorkItemReads is the M1.5 board read surface (coord.WorkItemReadStore,
	// ISI-4131): GET /api/projects/{projectId}/work-items (card list) and GET
	// /api/work-items/{id} (ticket thread — comments, status history, change
	// refs). Nil ⇒ both GETs keep the documented 501 (a DB-less dev run),
	// exactly like the other read models.
	WorkItemReads WorkItemReader
	// ProjectRefs translates the console's "namespace/name" project id to the
	// Project CR UID + owning Team the coord board store keys on (ISI-4132).
	// The work-item list/create routes match the id with a cross-slash pattern
	// ({projectId:.+}) because the mux matches the DECODED path — a Project id
	// carries a literal "/" — so a single-encoded "ns%2Fname" URL lands here
	// decoded and whole. Nil ⇒ handlers pass the raw path variable through
	// (dev host shape; unit seams).
	ProjectRefs ProjectRefResolver
	// InboxReviews / InboxProposals / InboxMarkers are the ISI-5535 (E1 of ISI-5531, ADR-0026) read
	// surface behind GET /api/squad/inbox — the "Needs Human Decision" aggregate. InboxReviews is the
	// coord cross-project in_review arm; InboxProposals the discussion open-proposals arm; InboxMarkers
	// the per-user read-marker store (coord.decision_read_marker). The handler also reuses Overview (the
	// run-feed cache arm, for ordering + live markers) and ProjectRefs (review-item project resolution).
	// Nil review/proposal arm ⇒ GET keeps the documented 501; nil InboxMarkers ⇒ POST .../seen keeps 501
	// and the GET degrades to all-unread — exactly like the other read models on a DB-less dev run.
	InboxReviews   ReviewItemReader
	InboxProposals OpenProposalReader
	// InboxDecisions is the ISI-5536 (E2) decision_request arm of GET /api/squad/inbox. Nil ⇒ the
	// union degrades to reviews+proposals only (an E1-only deployment); the response shape is unchanged.
	InboxDecisions OpenDecisionReader
	InboxMarkers   ReadMarkerStore
	// Search is the 8.18 global-search read model (coord.work_item full-text index, migration
	// 0012, ISI-2912). Nil ⇒ GET /api/search keeps its documented 501 (a DB-less dev run),
	// exactly like the other read models. RBAC scoping (admin fleet-wide vs Team-fenced) is
	// applied in-query by pkg/search per ADR-039.
	Search search.Searcher
	// ProjectRoles is the 15.4 per-Project RBAC enforcement seam (auth.project_membership,
	// ISI-2921). When set, project-scoped routes gain a requireProjectRole gate INSIDE the §13
	// choke point (admin bypasses; a caller with no membership gets 404 existence-hiding; an
	// under-privileged member gets 403). Nil ⇒ the routes keep the pre-15.4 shape (team-scope
	// checks only), so a DB-less dev run and existing deployments are unchanged.
	ProjectRoles ProjectRoleResolver
	// WorkspaceReader is the S4b project file-explorer read seam (ISI-3991, ADR-0012 §D2):
	// GET /api/projects/{projectId}/files (list) + /files/content (read), backed by the
	// S4a reader-pod protocol. Nil ⇒ both routes answer the documented 501 (a cluster-less
	// dev run or pre-S4a host without the reader-pod client wired), so S4c can render
	// "File Explorer not available yet" honestly.
	WorkspaceReader WorkspaceReader
	// WorkspaceBusyReader is the ISI-5140 last-committed-snapshot seam consulted by the
	// files routes when the live workspace is busy (ErrWorkspaceBusy). Nil means the busy
	// branch degrades to the honestly-labelled empty form instead of serving a snapshot.
	WorkspaceBusyReader BusySnapshotReader
	// ComposeCRD is the 8.5 CRD-apply write surface (ISI-3198): create/edit endpoints
	// for Team/Project/Agent/Role/Skill behind the membership write-tier gate. Nil ⇒
	// the routes answer the documented 501 (a cluster-less dev run without a writer
	// client), exactly like the read models.
	ComposeCRD *ComposeService
	// IssueLinks is the story-11.2 issue⇄work-item linkage API (ISI-2738):
	// GET/POST/DELETE /api/projects/{projectId}/issue-links over
	// issuesync.SQLStore (scm.issue_link, migration 0013). Nil ⇒ the routes
	// keep their documented 501 (a DB-less dev run), exactly like the other
	// seams. The sync loop itself lives in the repo-sync reconciler.
	IssueLinks *IssueLinkService
	// ToolUsage is the Epic D per-agent tool-usage read model (ISI-3288, plan
	// §2.4 story D3): the aggregate of the operator's ksquad_* tool metrics
	// behind the §13 choke point. Nil ⇒ GET /api/telemetry/tool-usage keeps
	// its documented 501 (a dev run without the operator metrics URL wired),
	// exactly like the other read models.
	ToolUsage ToolUsageReader
	// Org is the 8.10/8.11 Agents org read model (ISI-3548, child of ISI-3543):
	// the Team→Agent→Role hierarchy, live per-agent status SSE, and agent
	// detail/run-history — a projection over the Team/Agent/AgentRuntime/Role/Run
	// CRDs. Nil ⇒ the four org routes keep the documented 501 (a cluster-less dev
	// run without an informer cache), exactly like Overview/Credentials.
	Org OrgReader
	// Runs is the ISI-4571 run-list and run-detail read model (global listing, project-scoped listing, run detail with steps/comments)
	// behind the SAME §13 choke point. When nil the run routes keep the documented 501 (dev run without an informer cache).
	Runs *RunsService
	// ThreadRunEvents is the ISI-7869 (WS-C of parent ISI-7864) durable
	// discussion-feed hydration read side: the mention_dispatch ledger join
	// (implemented by *discussion.Store) that resolves a thread's dispatched
	// runs for GET /api/projects/{projectId}/discussion/threads/{threadId}/
	// run-events. Set together with RunEvents; nil (or a missing seam) ⇒ the
	// route keeps the documented 501.
	ThreadRunEvents ThreadRunAnchorReader
	// RunEvents is the ISI-7484 durable run-event history read side: the
	// coord.outbox entity='run' tail behind GET /api/runs/{runId}/events, so a
	// reload / late join hydrates the Activity feed from the same journal the
	// SSE projector live-tails and Last-Event-ID replay resumes from (one
	// source of truth; overlap dedupes by outbox row id). Nil ⇒ the route keeps
	// the documented 501 (a DB-less dev run), exactly like the other read models.
	RunEvents events.RunEventReader
	// Onboarding is the E1 onboarding-progress read model (ISI-3673, AD-2): the
	// derived 4-milestone projection over CRD existence (Team / preset Agents /
	// credentials / Project-with-repo-auth) plus the non-CR-derivable flags held
	// as Team annotations (ksquad.io/onboarding-*). Nil ⇒ GET
	// /api/onboarding/progress keeps the documented 501 (a cluster-less dev run),
	// exactly like the other read models.
	Onboarding OnboardingReader
	// OTelConfig is the Story A / 13.8 OTLP-exporter read model (ISI-2917, child of
	// ISI-3586 under Option A): GET /api/otelconfig serves the current cluster-scoped
	// OTelConfig CR mapped to the client wire shape (console/lib/otelconfig.ts). Nil ⇒
	// the route keeps the documented 501 (a cluster-less dev run without a kube
	// client), exactly like the other read models.
	OTelConfig OTelConfigSource
	// OTelConfigWriter is the ISI-3954 write half of the OTLP-exporter surface (gap
	// G5 of the ISI-3949 audit): PUT/POST /api/otelconfig upserts the single
	// cluster-scoped OTelConfig CR named "default" so the Settings page's "Apply
	// OTLP configuration" stops returning 405. Admin-tier (cluster-scoped), behind
	// the SAME §13 choke point + same-origin guard + bounded body as compose writes.
	// Nil ⇒ the write route keeps the documented 501 (a cluster-less dev run without
	// a writer client), exactly like the read half and the compose surface.
	OTelConfigWriter *OTelConfigWriteService
	// ModelEndpoints is the ISI-5005 model-endpoint surface (child of ISI-4989,
	// the deferred ISI-4890 AC6 fast-follow): POST /api/modelendpoints/list-models
	// (dial a provider for its model list), POST /api/modelendpoints (upsert an
	// endpoint Secret in the operator namespace), GET /api/modelendpoints (list
	// them without secret data), and GET /api/modelendpoints/providers (the
	// data-only registry the console's ProviderModelPicker draws from). Admin-tier
	// writes/list behind the SAME §13 choke point + same-origin guard + bounded
	// body as the org-default ModelConfig. Nil ⇒ the routes keep the documented
	// 501 (a cluster-less dev run without a Secret client), like the compose surface.
	ModelEndpoints *ModelEndpointService
	// TaskIO is the ISI-3601 S2 run-scoped agent task-io seam (get-task /
	// post-comment / post-change (M1.5, ISI-4131) / update-status / checkout)
	// mounted under /api/task-io/. It
	// does NOT ride the cookie BFF authz choke point: it carries its OWN
	// run-scoped bearer auth (pkg/taskio), so it is mounted at the router root
	// with a StripPrefix. Nil ⇒ the surface is simply absent (a dev run without
	// a coord store / signing key wired); the operator only injects the
	// KSQUAD_COORD_URL token when this is live.
	TaskIO http.Handler
	// OrgOps is the ISI-3626 run-scoped board-ops seam (create-agent /
	// create-skill / create-project / archive-project) mounted under
	// /api/org-ops/. Like TaskIO it carries its OWN run-scoped bearer auth
	// (pkg/orgops, verified via the shared taskio.Minter) and is mounted at the
	// router root outside the cookie choke point — but every verb additionally
	// requires the token's role-derived scope (org:write / project:write,
	// ADR-0005 D2). Nil ⇒ the surface is simply absent (no signing key / write
	// client wired).
	OrgOps http.Handler
	// InstScoreIngest is the ISI-7749 instrumentation-score ingestion tap: the
	// OTLP/HTTP surface (POST /api/instscore/v1/{traces,metrics,logs}) the OTel
	// gateway's otlphttp/instscore exporter mirrors redacted batches to. Like
	// TaskIO/OrgOps it carries its OWN bearer auth (the collector has no
	// console session) and mounts at the router root outside the cookie choke
	// point. Nil ⇒ the surface is simply absent (no KSQUAD_INSTSCORE_TOKEN
	// configured), exactly like the task-io seam's fail-visible shape.
	InstScoreIngest http.Handler
	// InstScoreReads is the ISI-7750 instrumentation-score read surface: the
	// console-facing GET /api/v1/instscore/services{,/{name}} report over the
	// phase-3 store (migration 0042). Unlike the ingest tap it rides the §13
	// BFF authz choke point — the console session is the identity. Nil ⇒ both
	// routes keep the documented 501 (a DB-less dev run), like the sibling
	// read models.
	InstScoreReads InstScoreReader
}

// NewServer assembles the root router from opts.
func NewServer(opts Options) *Server {
	hub := opts.Hub
	if hub == nil {
		hub = NewHub()
	}
	// ISI-5248: the console threads run.Name on the wire but the Hub publishes keyed by run.UID.
	// Give the stream route a name→UID resolver so its Subscribe/replay key matches the publish
	// key. Best-effort — nil Runs leaves the Hub keyed on the raw path var (DB-less/dev routes,
	// UID-native tests).
	if opts.Runs != nil {
		hub.SetRunUIDResolver(opts.Runs)
	}
	projectHub := opts.ProjectHub
	if projectHub == nil {
		projectHub = NewProjectHub()
	}
	router := mux.NewRouter()
	// ISI-4795: the console addresses a Project by its canonical "namespace/name"
	// composite id (ISI-3982), percent-encoded to a single path segment
	// "namespace%2Fname". By default gorilla/mux matches against the DECODED path,
	// so that "%2F" collapses to "/" and "/api/projects/ns%2Fname/runs" is seen as
	// four segments — it never matches "/api/projects/{projectId}/runs" and 404s at
	// routing before any handler runs. UseEncodedPath() matches (and captures vars)
	// against the ESCAPED path, so {projectId} captures "ns%2Fname" as one segment;
	// SkipClean(true) stops mux from redirect-cleaning the encoded slash. Every var
	// reader then unescapes via decodePathVar (pathvars.go) to recover the value
	// handlers saw under decoded-path routing — a no-op for UUIDs/numbers/names, and
	// the single seam that makes the composite Project id route uniformly (runs,
	// overview, dashboard, files, settings, github, issue-links).
	router.UseEncodedPath()
	router.SkipClean(true)
	s := &Server{router: router, hub: hub, projectHub: projectHub, listingCache: newListingCache()}
	s.routes(opts)
	return s
}

// Handler returns the root http.Handler to serve. It is wrapped in the otelhttp server
// instrumentation (ISI-3668) so every request opens a standard server span, inbound W3C
// trace-context is extracted from the request headers, and http.server.request.duration is
// recorded — all keyed off the process telemetry spine installed in cmd/apiserver (telemetry.Setup).
// The route template (not the interpolated path) is stamped as http.route by routeTagMiddleware,
// which runs after mux matches the route; see routes(). Liveness/readiness probes are filtered out
// so kubelet polling does not flood the trace/metric stream.
func (s *Server) Handler() http.Handler {
	return otelhttp.NewHandler(s.router, "ksquad-apiserver",
		otelhttp.WithFilter(func(r *http.Request) bool {
			return r.URL.Path != "/healthz" && r.URL.Path != "/readyz"
		}),
	)
}

// routeTagMiddleware stamps the matched gorilla/mux route TEMPLATE onto the otelhttp server span
// and the metric labeler as http.route. It is a mux root middleware, so it runs after route
// matching (mux.CurrentRoute is populated) and inside the otelhttp span started by Handler(). We
// use the template — e.g. "/api/agents/{name}" — never the interpolated path, so the interpolated
// {name} (which may be a secret/agent name) never lands in the http.route attribute or span name.
// This preserves the low-cardinality + no-secret-in-telemetry rule for both traces and the
// http.server.request.duration histogram.
func routeTagMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		route := mux.CurrentRoute(r)
		if route == nil {
			next.ServeHTTP(w, r)
			return
		}
		tmpl, err := route.GetPathTemplate()
		if err != nil || tmpl == "" {
			next.ServeHTTP(w, r)
			return
		}
		httpRoute := attribute.String("http.route", tmpl)
		if span := trace.SpanFromContext(r.Context()); span.IsRecording() {
			span.SetAttributes(httpRoute)
			// Rename the generic operation span to "{METHOD} {template}" for a readable,
			// still-low-cardinality span name.
			span.SetName(r.Method + " " + tmpl)
		}
		if labeler, ok := otelhttp.LabelerFromContext(r.Context()); ok {
			labeler.Add(httpRoute)
		}
		next.ServeHTTP(w, r)
	})
}

// Hub returns the SSE hub so a publisher (run reconciler / outbox relay) can fan events out.
func (s *Server) Hub() *Hub { return s.hub }

// ProjectHub returns the per-project SSE fan-out bus (ISI-5194) so a publisher — a discussion
// message append, an agent working/thinking mirror, a run status change — can fan events out to
// every EventSource open on GET /api/projects/{projectId}/stream.
func (s *Server) ProjectHub() *ProjectHub { return s.projectHub }

func (s *Server) routes(opts Options) {
	// otelhttp span enrichment (ISI-3668): a root middleware so it runs after mux matches a route
	// (mux.CurrentRoute is set) and inside the server span started by Handler(). It stamps the route
	// TEMPLATE as http.route — never the interpolated secret name. Registered before any route so it
	// wraps the whole surface uniformly.
	s.router.Use(routeTagMiddleware)

	// ── Liveness / readiness (unauthenticated; probes only, no tenant data) ──
	s.router.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}).Methods(http.MethodGet)

	s.router.HandleFunc("/readyz", func(w http.ResponseWriter, r *http.Request) {
		if opts.Ready != nil {
			if err := opts.Ready.Ready(r.Context()); err != nil {
				writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "not-ready", "error": err.Error()})
				return
			}
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "ready"})
	}).Methods(http.MethodGet)

	// ── Run-scoped task-io seam (ISI-3601 S2) — its OWN bearer auth, NOT the ──
	// cookie choke point. Mounted at the router root so /api/task-io/{op}
	// reaches the taskio.Handler mux (which serves /{op}); StripPrefix removes
	// the mount prefix. Absent handler ⇒ the surface is simply not routed.
	if opts.TaskIO != nil {
		s.router.PathPrefix("/api/task-io/").Handler(
			http.StripPrefix("/api/task-io", opts.TaskIO))
	}

	// ── Run-scoped board-ops seam (ISI-3626) — same OWN-bearer-auth shape as ──
	// task-io, mounted at the router root outside the cookie choke point. Its
	// handler additionally enforces the token's role-derived scope per verb.
	if opts.OrgOps != nil {
		s.router.PathPrefix("/api/org-ops/").Handler(
			http.StripPrefix("/api/org-ops", opts.OrgOps))
	}

	// ── ISI-7749 instrumentation-score ingestion tap — own bearer auth, NOT ──
	// the cookie choke point (the gateway collector is the client). Mounted at
	// the router root so /api/instscore/v1/{traces,metrics,logs} reaches the
	// OTLP/HTTP handler mux. Absent handler ⇒ the surface is simply absent.
	if opts.InstScoreIngest != nil {
		s.router.PathPrefix("/api/instscore/").Handler(
			http.StripPrefix("/api/instscore", opts.InstScoreIngest))
	}

	// ── Gated API surface (everything below rides the §13 authz choke point) ──
	// The discussion Handler installs its own subrouter+BFFAuthz via Mount; the SSE and
	// read-model routes are gated explicitly with the same middleware so identity resolution
	// is uniform across the host.

	// Epic 15 identity seam (ISI-2920): /auth/* is the cookie ISSUER (login answers
	// unauthenticated; refresh/logout/me resolve the cookie themselves), and
	// /admin/users rides the requireAdmin gate. Mounted before the gated surface so
	// a route conflict fails loudly at assembly.
	s.mountAuthRoutes(opts.Auth)

	if opts.Discussion != nil && opts.Authenticator != nil {
		opts.Discussion.Mount(s.router, opts.Authenticator)
	}

	if opts.Authenticator != nil {
		authz := discussion.BFFAuthz(opts.Authenticator)

		// §4.4 / 8.2 — the one run-progress SSE stream every live surface rides.
		stream := s.router.Path("/api/runs/{runId}/stream").Subrouter()
		stream.Use(authz)
		stream.HandleFunc("", s.hub.streamRun).Methods(http.MethodGet)

		// ISI-7484 WS-3 (parent ISI-7482/ISI-7480) — durable Activity history:
		// the run's coord.outbox entity='run' tail as plain JSON, so a page
		// reload or late join hydrates the Activity feed BEFORE the live SSE
		// tail takes over. Rows carry the SAME outbox id the SSE `id:` line
		// uses, so the console dedupes the hydration/live overlap exactly like
		// Last-Event-ID replay. Nil reader keeps the documented 501 (DB-less
		// dev run), exactly like the sibling read models.
		runEventsRoute := s.router.Path("/api/runs/{runId}/events").Subrouter()
		runEventsRoute.Use(authz)
		if opts.RunEvents != nil {
			var resolveRunUID runEventUIDResolver
			if opts.Runs != nil {
				runsSvc := opts.Runs
				resolveRunUID = func(ctx context.Context, name string) (string, error) {
					return runsSvc.ResolveRunUID(ctx, name)
				}
			}
			runEventsRoute.HandleFunc("", runEventsHandler(opts.RunEvents, resolveRunUID)).Methods(http.MethodGet)
		} else {
			runEventsRoute.HandleFunc("", notImplemented("run-event history", "ISI-7484: wire an events.RunEventReader (Postgres coord store) to enable")).Methods(http.MethodGet)
		}

		// ISI-5194 (S6, plan ISI-5185) — the per-project SSE fan-out bus. One EventSource per
		// project carries every producer's events (discussion append, agent working/thinking,
		// run status) so the ticket Activity view and discussion Room live-tail instead of poll
		// (also unblocks ISI-5174 live-append). Behind the SAME §13 choke point and, when a
		// membership resolver is wired, the SAME viewer-or-admin RBAC the dashboard uses — a
		// non-member gets 404 (existence-hiding); admin bypasses.
		projectStream := s.router.Path("/api/projects/{projectId}/stream").Subrouter()
		projectStream.Use(authz)
		if opts.ProjectRoles != nil {
			projectStream.Use(requireProjectRole(opts.ProjectRoles, auth.ProjectRoleViewer))
		}
		projectStream.HandleFunc("", s.projectHub.streamProject).Methods(http.MethodGet)

		// 8.7a/8.7d build-browser (ISI-2759): the git read-model behind the per-principal +
		// Team-scope gate. When a Run source is wired (opts.Builds != nil) the routes serve real
		// tree/diff/file/meta reads; otherwise they keep the documented 501 for a DB-less dev run.
		build := s.router.Path("/api/runs/{runId}/build/{resource}").Subrouter()
		build.Use(authz)
		if opts.Builds != nil {
			build.HandleFunc("", buildHandler(opts.Builds)).Methods(http.MethodGet)
		} else {
			build.HandleFunc("", notImplemented("build-browser read model", "ISI-2759: wire a buildbrowser.Service (RunSource) to enable")).
				Methods(http.MethodGet)
		}

		// 8.3 artifact browser (ISI-2900): the coordination-record view of a Run's artifacts —
		// blobs via digest-verified uris plus the parsed structured handoff (story 2.8). When the
		// coord store is wired (opts.Artifacts != nil) the routes serve real reads; otherwise they
		// keep the documented 501 for a DB-less dev run.
		arts := s.router.Path("/api/runs/{runId}/artifacts").Subrouter()
		arts.Use(authz)
		if opts.Artifacts != nil {
			arts.HandleFunc("", artifactsHandler(opts.Artifacts)).Methods(http.MethodGet)
		} else {
			arts.HandleFunc("", notImplemented("artifact-browser read model", "ISI-2900: wire a RunSource (KSQUAD_DEV_RUNS or the prod source, ISI-2759) to enable — the coord store is already wired")).
				Methods(http.MethodGet)
		}
		art := s.router.Path("/api/runs/{runId}/artifacts/{artifactId}").Subrouter()
		art.Use(authz)
		if opts.Artifacts != nil {
			art.HandleFunc("", artifactContentHandler(opts.Artifacts)).Methods(http.MethodGet)
		} else {
			art.HandleFunc("", notImplemented("artifact-browser read model", "ISI-2900: wire a RunSource (KSQUAD_DEV_RUNS or the prod source, ISI-2759) to enable — the coord store is already wired")).
				Methods(http.MethodGet)
		}

		// 8.1 squad-overview: served by the Team→Project→Run-status read model (overview.go,
		// ISI-2760) when the informer cache is wired. Absent a reader (cluster-less dev run)
		// it keeps the documented 501 so the contract stays honest.
		squad := s.router.Path("/api/squad/overview").Subrouter()
		squad.Use(authz)
		if opts.Overview != nil {
			squad.HandleFunc("", s.squadOverview(opts.Overview)).Methods(http.MethodGet)
		} else {
			squad.HandleFunc("", notImplemented("squad-overview read model", "ISI-2760: squad-overview read model (8.1)")).
				Methods(http.MethodGet)
		}

		// ISI-5706 WS-1c fleet overview time-series: GET /api/squad/overview/series
		// is the fleet-wide generalization of GET /api/projects/{id}/overview — the
		// Plan tab's global charts (runs-by-status + token-sum from the informer
		// cache, tickets-by-status-over-time from the coord status-history seam). A
		// distinct exact-path subrouter from /api/squad/overview above (mux matches
		// by path, not prefix). Nil service ⇒ the documented 501 (cluster-less dev
		// run) so the contract stays honest.
		squadSeries := s.router.Path("/api/squad/overview/series").Subrouter()
		squadSeries.Use(authz)
		if opts.SquadSeries != nil {
			squadSeries.HandleFunc("", s.squadOverviewSeries(opts.SquadSeries)).Methods(http.MethodGet)
		} else {
			squadSeries.HandleFunc("", notImplemented("fleet overview series read model", "ISI-5706: wire the informer cache + coord status-history seam to enable")).
				Methods(http.MethodGet)
		}

		// ISI-5705 (WS-1b): GET /api/squad/github is the fleet-wide GitHub roll-up
		// the overview's GitHub strip renders — totals + 7-day merge sparkline +
		// per-repo breakdown — sourced ENTIRELY from the synced scm mirror (never a
		// live per-project fan-out, which would trip GitHub's secondary rate limit,
		// memory github-rest-secondary-ratelimit). It rides the SAME §13 BFF choke
		// point and admin/tenant scoping as squad-overview. A nil service keeps the
		// documented 501 (cluster-less/DB-less dev run) so the strip degrades honestly.
		squadGithub := s.router.Path("/api/squad/github").Subrouter()
		squadGithub.Use(authz)
		if opts.GithubSummary != nil {
			squadGithub.HandleFunc("", s.squadGithubSummary(opts.GithubSummary)).Methods(http.MethodGet)
		} else {
			squadGithub.HandleFunc("", notImplemented("squad-github summary read model", "ISI-5705: wire a GithubSummaryService (scm mirror reader + overview cache) to enable")).
				Methods(http.MethodGet)
		}

		// ISI-5535 Inbox ("Needs Human Decision"): GET /api/squad/inbox unions the coord in_review arm +
		// the discussion open-proposals arm, joined to the informer-cache run feed (opts.Overview) for
		// ordering + live markers, and derives unread from the per-user read-marker store. It rides the
		// SAME §13 BFF choke point as squad-overview (ADR-0026 §3.1). POST /api/squad/inbox/seen upserts
		// read markers for the unread badge. A nil review/proposal arm keeps the documented 501 (DB-less
		// dev run); a nil marker store leaves the GET all-unread and the seen POST at 501.
		inbox := s.router.Path("/api/squad/inbox").Subrouter()
		inbox.Use(authz)
		if opts.InboxReviews != nil && opts.InboxProposals != nil {
			inbox.HandleFunc("", s.squadInbox(opts.InboxReviews, opts.InboxProposals, opts.InboxDecisions, opts.InboxMarkers, opts.Overview, opts.ProjectRefs)).Methods(http.MethodGet)
		} else {
			inbox.HandleFunc("", notImplemented("inbox read model", "ISI-5535: wire the coord review + discussion proposal arms to enable")).
				Methods(http.MethodGet)
		}
		inboxSeen := s.router.Path("/api/squad/inbox/seen").Subrouter()
		inboxSeen.Use(authz)
		if opts.InboxMarkers != nil {
			inboxSeen.HandleFunc("", s.squadInboxSeen(opts.InboxMarkers)).Methods(http.MethodPost)
		} else {
			inboxSeen.HandleFunc("", notImplemented("inbox read-marker store", "ISI-5535: wire the read-marker store (coord.decision_read_marker) to enable")).
				Methods(http.MethodPost)
		}
		// POST /api/squad/inbox/unseen drops read markers so items re-surface as unread (ISI-5537 E3,
		// the "mark unread" half of the read/unread toggle). Same store + 501 posture as .../seen.
		inboxUnseen := s.router.Path("/api/squad/inbox/unseen").Subrouter()
		inboxUnseen.Use(authz)
		if opts.InboxMarkers != nil {
			inboxUnseen.HandleFunc("", s.squadInboxUnseen(opts.InboxMarkers)).Methods(http.MethodPost)
		} else {
			inboxUnseen.HandleFunc("", notImplemented("inbox read-marker store", "ISI-5537: wire the read-marker store (coord.decision_read_marker) to enable")).
				Methods(http.MethodPost)
		}

		// Teams LIST read model (ISI-3953, gap G4 of ISI-3949): GET /api/teams
		// enumerates the Teams the caller may see (admin ⇒ fleet-wide, tenant ⇒
		// own Team only, existence-hiding), from the SAME informer cache as the
		// other read models. Rides the SAME §13 BFF choke point; a nil reader
		// keeps the documented 501 so the contract stays honest. This is a
		// distinct GET subrouter from the POST /api/teams compose collection
		// (mountComposeRoutes) — mux routes them by method, exactly as
		// /api/credentials has GET (here) + POST (compose) on separate subrouters.
		teamsList := s.router.Path("/api/teams").Subrouter()
		teamsList.Use(authz)
		if opts.Teams != nil {
			teamsList.HandleFunc("", s.teams(opts.Teams)).Methods(http.MethodGet)
		} else {
			teamsList.HandleFunc("", notImplemented("teams read model", "ISI-3953: wire a TeamsReader (informer cache) to enable")).
				Methods(http.MethodGet)
		}

		// ── ISI-7750 instrumentation-score read surface (phase 4 of the ──
		// ISI-7741 plan): the report-only scoring view the console's
		// Instrumentation page renders. GET /api/v1/instscore/services lists
		// every observed service (score, category, tallies); GET /api/v1/
		// instscore/services/{name} returns the rule-by-rule verdicts with
		// impact + failed-rule guidance and the hourly history. Same §13
		// choke point as the sibling read models; the {name} segment cannot
		// be empty, so the unnamed service.name bucket (kept visible in the
		// list for its RES-005 evidence) is list-only by construction.
		instList := s.router.Path("/api/v1/instscore/services").Subrouter()
		instList.Use(authz)
		instOne := s.router.Path("/api/v1/instscore/services/{name}").Subrouter()
		instOne.Use(authz)
		if opts.InstScoreReads != nil {
			instList.HandleFunc("", s.instscoreServices(opts.InstScoreReads)).Methods(http.MethodGet)
			instOne.HandleFunc("", s.instscoreServiceDetail(opts.InstScoreReads)).Methods(http.MethodGet)
		} else {
			instList.HandleFunc("", notImplemented("instscore services read model", "ISI-7750: wire the instscoreingest SQLStore (migration 0042) to enable")).
				Methods(http.MethodGet)
			instOne.HandleFunc("", notImplemented("instscore service detail read model", "ISI-7750: wire the instscoreingest SQLStore (migration 0042) to enable")).
				Methods(http.MethodGet)
		}

		// ISI-3963 fleet-aware list read models (ISI-3941 Phase 1 extension, sibling
		// of ISI-3943's /api/squad/projects): the Teams/Agents/Skills/Roles lists a
		// global admin browses the whole fleet with (admin ⇒ every squad; tenant ⇒
		// own squad, no leak). They ride the SAME §13 choke point as squad-overview
		// and sit under /api/squad/* — the read namespace — because /api/{teams,
		// agents,skills,roles} are the write-only compose collections (GET ⇒ 405),
		// exactly the collision ISI-3943 sidestepped. A nil reader keeps the
		// documented 501 so the contract stays honest on a cluster-less dev run.
		fleetTeams := s.router.Path("/api/squad/teams").Subrouter()
		fleetTeams.Use(authz)
		fleetTeamOne := s.router.Path("/api/squad/teams/{uid}").Subrouter()
		fleetTeamOne.Use(authz)
		fleetAgents := s.router.Path("/api/squad/agents").Subrouter()
		fleetAgents.Use(authz)
		// ISI-5704 / WS-1a: the agent-activity aggregate. Registered BEFORE
		// /api/squad/agents/{name} below so the literal `activity` segment wins over
		// the {name} capture (gorilla/mux matches in registration order).
		fleetAgentActivity := s.router.Path("/api/squad/agents/activity").Subrouter()
		fleetAgentActivity.Use(authz)
		fleetSkills := s.router.Path("/api/squad/skills").Subrouter()
		fleetSkills.Use(authz)
		// ISI-3961 S1: the single-skill VIEW rides the SAME /api/squad/* read
		// namespace as the list (not /api/skills/{name}, which is the compose
		// write route — PUT-only), mirroring /api/squad/teams/{uid}.
		fleetSkillOne := s.router.Path("/api/squad/skills/{name}").Subrouter()
		fleetSkillOne.Use(authz)
		fleetRoles := s.router.Path("/api/squad/roles").Subrouter()
		fleetRoles.Use(authz)
		// ISI-4002 (ADR-0016): per-kind authoring-spec detail reads the Compose
		// edit-form hydrates from (GET → the compose WRITE wire shape so fromWire is
		// the exact inverse of toWire). They ride the SAME /api/squad/* choke point
		// and scoping as the lists. Skills REUSE /api/squad/skills/{name} above
		// (SkillView, enriched with the inline body) — no colliding second route.
		fleetAgentOne := s.router.Path("/api/squad/agents/{name}").Subrouter()
		fleetAgentOne.Use(authz)
		fleetRoleOne := s.router.Path("/api/squad/roles/{name}").Subrouter()
		fleetRoleOne.Use(authz)
		fleetProjectOne := s.router.Path("/api/squad/projects/{name}").Subrouter()
		fleetProjectOne.Use(authz)
		// ISI-4892 / S3: the read-only effective-model projection the Agent form's
		// EffectiveModelReadout renders against — one GET that projects the shipped
		// Model-Per-Role resolver (Agent→Role→default). Rides the SAME choke point
		// and act-as-team scoping as the agent-detail read; no mutating verb.
		fleetAgentEffective := s.router.Path("/api/squad/agents/{name}/effective-model").Subrouter()
		fleetAgentEffective.Use(authz)
		if opts.FleetList != nil {
			fleetTeams.HandleFunc("", s.squadTeams(opts.FleetList)).Methods(http.MethodGet)
			fleetTeamOne.HandleFunc("", s.squadTeamDetail(opts.FleetList)).Methods(http.MethodGet)
			fleetAgents.HandleFunc("", s.squadAgents(opts.FleetList)).Methods(http.MethodGet)
			fleetSkills.HandleFunc("", s.squadSkills(opts.FleetList)).Methods(http.MethodGet)
			fleetSkillOne.HandleFunc("", s.squadSkillDetail(opts.FleetList)).Methods(http.MethodGet)
			fleetRoles.HandleFunc("", s.squadRoles(opts.FleetList)).Methods(http.MethodGet)
			fleetAgentOne.HandleFunc("", s.squadAgentDetail(opts.FleetList)).Methods(http.MethodGet)
			fleetAgentEffective.HandleFunc("", s.squadAgentEffectiveModel(opts.FleetList)).Methods(http.MethodGet)
			fleetRoleOne.HandleFunc("", s.squadRoleDetail(opts.FleetList)).Methods(http.MethodGet)
			fleetProjectOne.HandleFunc("", s.squadProjectDetail(opts.FleetList)).Methods(http.MethodGet)
		} else {
			h := notImplemented("fleet-list read model", "ISI-3963: wire a FleetListReader (informer cache) to enable")
			fleetTeams.HandleFunc("", h).Methods(http.MethodGet)
			fleetTeamOne.HandleFunc("", h).Methods(http.MethodGet)
			fleetAgents.HandleFunc("", h).Methods(http.MethodGet)
			fleetSkills.HandleFunc("", h).Methods(http.MethodGet)
			fleetSkillOne.HandleFunc("", h).Methods(http.MethodGet)
			fleetRoles.HandleFunc("", h).Methods(http.MethodGet)
			fleetAgentOne.HandleFunc("", h).Methods(http.MethodGet)
			fleetAgentEffective.HandleFunc("", h).Methods(http.MethodGet)
			fleetRoleOne.HandleFunc("", h).Methods(http.MethodGet)
			fleetProjectOne.HandleFunc("", h).Methods(http.MethodGet)
		}

		// ISI-5704 / WS-1a agent-activity aggregate. Bound independently of FleetList
		// (its own reader): absent a reader it keeps the documented 501, matching the
		// honest cluster/db-less contract of the other read models.
		if opts.AgentActivity != nil {
			fleetAgentActivity.HandleFunc("", s.squadAgentActivity(opts.AgentActivity)).Methods(http.MethodGet)
		} else {
			fleetAgentActivity.HandleFunc("", notImplemented("agent-activity read model",
				"ISI-5704: wire an AgentActivityReader (informer cache + coord store) to enable")).Methods(http.MethodGet)
		}

		// ISI-3943 Projects-tab list: the fleet-aware Project list the console's Projects tab
		// renders against (a second projection over the SAME informer cache as squad-overview —
		// overview.go Projects()). Admin ⇒ fleet-wide (ADR-0010); tenant ⇒ their Team namespace.
		// Rides the SAME §13 authz choke point; GET-only. Absent a reader it keeps the documented
		// 501 (honest cluster-less contract), matching squad-overview.
		projects := s.router.Path("/api/squad/projects").Subrouter()
		projects.Use(authz)
		if opts.Overview != nil {
			projects.HandleFunc("", s.squadProjects(opts.Overview)).Methods(http.MethodGet)
		} else {
			projects.HandleFunc("", notImplemented("squad-projects read model", "ISI-3943: fleet-aware Projects list (over the squad-overview cache)")).
				Methods(http.MethodGet)
		}

		// 8.10/8.11 Agents org read model (ISI-3548, child of ISI-3543): the four
		// read-only routes the Console Agents surface renders against — the
		// Team→Agent→Role org diagram, its live per-agent status SSE, and the agent
		// detail header + run history. All ride the SAME §13 choke point as
		// /api/squad/overview; a deny is existence-hiding (404, never 403) and no
		// mutating verb is routed (compose/edit stays 8.5, R6). A nil reader
		// (cluster-less dev run) keeps the documented 501 so the contract stays honest.
		org := s.router.Path("/api/teams/{teamId}/org").Subrouter()
		org.Use(authz)
		statusStream := s.router.Path("/api/teams/{teamId}/status/stream").Subrouter()
		statusStream.Use(authz)
		agentOne := s.router.Path("/api/agents/{agentId}").Subrouter()
		agentOne.Use(authz)
		agentRunsR := s.router.Path("/api/agents/{agentId}/runs").Subrouter()
		agentRunsR.Use(authz)
		if opts.Org != nil {
			org.HandleFunc("", s.teamOrg(opts.Org)).Methods(http.MethodGet)
			statusStream.HandleFunc("", s.teamStatusStream(opts.Org)).Methods(http.MethodGet)
			agentOne.HandleFunc("", s.agentDetail(opts.Org)).Methods(http.MethodGet)
			agentRunsR.HandleFunc("", s.agentRuns(opts.Org)).Methods(http.MethodGet)
		} else {
			h := notImplemented("agents org read model", "ISI-3548: wire an OrgReader (informer cache) to enable")
			org.HandleFunc("", h).Methods(http.MethodGet)
			statusStream.HandleFunc("", h).Methods(http.MethodGet)
			agentOne.HandleFunc("", h).Methods(http.MethodGet)
			agentRunsR.HandleFunc("", h).Methods(http.MethodGet)
		}

		// E1 onboarding-progress (ISI-3673, AD-2): GET /api/onboarding/progress is
		// the server-truth 4-milestone projection the Launchpad (E1-S2) and the
		// "Finish setup (n/4)" chip (E1-S3) render against. Derived purely from
		// CRD existence in the caller's team namespace, so resume-across-devices
		// falls out of the cluster being the source of truth (no client flag that
		// could drift). Rides the SAME §13 choke point; a nil reader keeps the
		// documented 501, exactly like the other read models.
		onboardingProgress := s.router.Path("/api/onboarding/progress").Subrouter()
		onboardingProgress.Use(authz)
		if opts.Onboarding != nil {
			onboardingProgress.HandleFunc("", s.onboardingProgress(opts.Onboarding)).Methods(http.MethodGet)
		} else {
			onboardingProgress.HandleFunc("", notImplemented("onboarding-progress read model", "ISI-3673: wire an OnboardingReader (informer cache) to enable")).Methods(http.MethodGet)
		}

		// Story A / 13.8 (ISI-2917) OTelConfig read model: GET /api/otelconfig
		// serves the current cluster-scoped OTelConfig CR mapped to the client wire
		// shape so the Settings page stops rendering "no exporters" once a CR
		// exists. Read-model only (no writes), no company/team prefix, behind the
		// SAME §13 choke point. A missing CR is the opt-in 404 default, not an
		// error. Nil source (cluster-less dev run) keeps the documented 501.
		otelCfg := s.router.Path("/api/otelconfig").Subrouter()
		otelCfg.Use(authz)
		// The write verbs (ISI-3954) ride the SAME same-origin CSRF guard + bounded
		// body as the compose write surface. sameOriginGuard only guards mutating
		// methods, so mounting it on the shared subrouter leaves the GET read model
		// unchanged; maxBytesBody on a bodiless GET is a no-op.
		otelCfg.Use(sameOriginGuard(opts.Auth.AllowedOrigins))
		otelCfg.Use(maxBytesBody(otelConfigMaxBodyBytes))
		if opts.OTelConfig != nil {
			otelCfg.HandleFunc("", s.otelConfig(opts.OTelConfig)).Methods(http.MethodGet)
		} else {
			otelCfg.HandleFunc("", notImplemented("otel-config read model", "ISI-2917: wire a kube client to enable")).
				Methods(http.MethodGet)
		}
		// ISI-3954 write half (ISI-3949 gap G5): PUT/POST /api/otelconfig upserts the
		// single cluster-scoped OTelConfig CR named "default", admin-gated in the
		// handler (cluster-scoped telemetry routing is platform-tier, not per-tenant).
		// A nil writer keeps the documented 501, exactly like the read half.
		if opts.OTelConfigWriter != nil {
			otelCfg.HandleFunc("", s.otelConfigWrite(opts.OTelConfigWriter)).Methods(http.MethodPut, http.MethodPost)
		} else {
			otelCfg.HandleFunc("", notImplemented("otel-config write surface", "ISI-3954: wire an OTelConfigWriteService (controller-runtime client) to enable")).
				Methods(http.MethodPut, http.MethodPost)
		}

		// ISI-5005 model-endpoint surface (child of ISI-4989): the console's
		// ProviderModelPicker + BYO endpoint write path. All behind the SAME §13
		// choke point; the mutating routes add the same-origin guard + bounded body
		// as the compose/otel writes. Admin-tier is enforced in the handlers
		// (meRequireAdmin), like otelConfigWrite. A nil service keeps the documented
		// 501 (cluster-less dev run without a Secret client).
		//
		// GET /api/modelendpoints/providers — data-only registry (session-gated).
		meProviders := s.router.Path("/api/modelendpoints/providers").Subrouter()
		meProviders.Use(authz)
		// POST /api/modelendpoints/list-models — dial a provider for its model list.
		meListModels := s.router.Path("/api/modelendpoints/list-models").Subrouter()
		meListModels.Use(authz)
		meListModels.Use(sameOriginGuard(opts.Auth.AllowedOrigins))
		meListModels.Use(maxBytesBody(modelEndpointMaxBodyBytes))
		// GET (list) + POST (upsert) /api/modelendpoints.
		meEndpoints := s.router.Path("/api/modelendpoints").Subrouter()
		meEndpoints.Use(authz)
		meEndpoints.Use(sameOriginGuard(opts.Auth.AllowedOrigins))
		meEndpoints.Use(maxBytesBody(modelEndpointMaxBodyBytes))
		if opts.ModelEndpoints != nil {
			meProviders.HandleFunc("", opts.ModelEndpoints.handleProviders).Methods(http.MethodGet)
			meListModels.HandleFunc("", opts.ModelEndpoints.handleListModels).Methods(http.MethodPost)
			meEndpoints.HandleFunc("", opts.ModelEndpoints.handleList).Methods(http.MethodGet)
			meEndpoints.HandleFunc("", opts.ModelEndpoints.handleCreate).Methods(http.MethodPost)
		} else {
			const meTracking = "ISI-5005: wire a ModelEndpointService (controller-runtime Secret client) to enable"
			meProviders.HandleFunc("", notImplemented("model-endpoint provider registry", meTracking)).Methods(http.MethodGet)
			meListModels.HandleFunc("", notImplemented("model-endpoint list-models", meTracking)).Methods(http.MethodPost)
			meEndpoints.HandleFunc("", notImplemented("model-endpoint read/write surface", meTracking)).Methods(http.MethodGet, http.MethodPost)
		}

		// Epic D tool-usage panel read model (ISI-3288, plan §2.4 story D3): the
		// per-agent aggregate of the operator's ksquad_* tool metrics (D2).
		// Absent a reader (no operator metrics URL wired) it keeps the
		// documented 501, exactly like the other read models.
		toolUsage := s.router.Path("/api/telemetry/tool-usage").Subrouter()
		toolUsage.Use(authz)
		if opts.ToolUsage != nil {
			toolUsage.HandleFunc("", toolUsageHandler(opts.ToolUsage)).Methods(http.MethodGet)
		} else {
			toolUsage.HandleFunc("", notImplemented("tool-usage read model", "ISI-3288: wire NewOperatorMetricsToolUsage (KSQUAD_OPERATOR_METRICS_URL) to enable")).
				Methods(http.MethodGet)
		}

		// 8.8a per-Project dashboard: the ONE composed payload every 8.8b–8.8f tile draws from
		// (dashboard.go, ISI-2906), behind the SAME §12.3 choke point — no dashboard-specific
		// authz path. Nil service (cluster-less dev run) keeps the documented 501.
		dash := s.router.Path("/api/projects/{projectId}/dashboard").Subrouter()
		dash.Use(authz)
		// 15.4 RBAC (ISI-2921): when a membership resolver is wired, the dashboard — the first
		// project-scoped read surface — requires at least viewer on {projectId}. Admin bypasses;
		// a non-member gets 404 (existence-hiding, matching the handler's own foreign-Project 404).
		// Nil resolver ⇒ unchanged (team-scope checks in the handler still apply).
		if opts.ProjectRoles != nil {
			dash.Use(requireProjectRole(opts.ProjectRoles, auth.ProjectRoleViewer))
		}
		if opts.Dashboard != nil {
			dash.HandleFunc("", s.projectDashboard(opts.Dashboard)).Methods(http.MethodGet)
		} else {
			dash.HandleFunc("", notImplemented("project-dashboard read model", "ISI-2906: wire a DashboardService (informer cache) to enable")).
				Methods(http.MethodGet)
		}

		// ISI-4571 run endpoints: global listing, project-scoped listing, and run detail
		if opts.Runs != nil {
			// Global run listing: GET /api/runs
			globalRuns := s.router.Path("/api/runs").Subrouter()
			globalRuns.Use(authz)
			globalRuns.HandleFunc("", listRuns(opts.Runs)).Methods(http.MethodGet)

			// Project-scoped run listing: GET /api/projects/{projectId}/runs
			projectRuns := s.router.Path("/api/projects/{projectId}/runs").Subrouter()
			projectRuns.Use(authz)
			if opts.ProjectRoles != nil {
				projectRuns.Use(requireProjectRole(opts.ProjectRoles, auth.ProjectRoleViewer))
			}
			projectRuns.HandleFunc("", listRuns(opts.Runs)).Methods(http.MethodGet)

			// Run detail: GET /api/runs/{runId}
			runDetail := s.router.Path("/api/runs/{runId}").Subrouter()
			runDetail.Use(authz)
			runDetail.HandleFunc("", getRunDetail(opts.Runs)).Methods(http.MethodGet)
		} else {
			globalRuns := s.router.Path("/api/runs").Subrouter()
			globalRuns.Use(authz)
			globalRuns.HandleFunc("", notImplemented("run listing endpoints", "ISI-4571: wire a RunsService (informer cache) to enable")).
				Methods(http.MethodGet)

			projectRuns := s.router.Path("/api/projects/{projectId}/runs").Subrouter()
			projectRuns.Use(authz)
			if opts.ProjectRoles != nil {
				projectRuns.Use(requireProjectRole(opts.ProjectRoles, auth.ProjectRoleViewer))
			}
			projectRuns.HandleFunc("", notImplemented("project run listing endpoints", "ISI-4571: wire a RunsService (informer cache) to enable")).
				Methods(http.MethodGet)

			runDetail := s.router.Path("/api/runs/{runId}").Subrouter()
			runDetail.Use(authz)
			runDetail.HandleFunc("", notImplemented("run detail endpoint", "ISI-4571: wire a RunsService (informer cache + coord store) to enable")).
				Methods(http.MethodGet)
		}

		// Project-overview time-series (ISI-4509 / ISI-4505 S4): the window-parameterized
		// tickets-by-status-over-time + runs-by-status + token-sum backing, behind the SAME
		// choke point + viewer-or-admin RBAC as the dashboard (it is a sibling project-scoped
		// read). Nil service keeps the documented 501.
		ovw := s.router.Path("/api/projects/{projectId}/overview").Subrouter()
		ovw.Use(authz)
		if opts.ProjectRoles != nil {
			ovw.Use(requireProjectRole(opts.ProjectRoles, auth.ProjectRoleViewer))
		}
		if opts.ProjectOverview != nil {
			ovw.HandleFunc("", s.projectOverview(opts.ProjectOverview)).Methods(http.MethodGet)
		} else {
			ovw.HandleFunc("", notImplemented("project-overview read model", "ISI-4509: wire an OverviewService (informer cache + coord status source) to enable")).
				Methods(http.MethodGet)
		}

		// S5b GitHub-status read model: PRs/issues/check-runs/artifacts(/releases) projected
		// from the scm mirror (githubstatus.go, ISI-3956), behind the SAME choke point and the
		// SAME viewer-or-admin RBAC as the dashboard — the mirror read reuses the dashboard's
		// existence-hiding tenancy, no bespoke path. Nil service (mirror reader unwired) keeps
		// the documented 501 so the S5c tab degrades honestly.
		//
		// {projectId:.+} (not bare {projectId}) so the console's canonical composite
		// "namespace/name" id (sent url-encoded, e.g. sympozium-squad/sympozium-todo-demo)
		// matches — a bare var stops at the decoded slash and 404s, which the S5c tab renders
		// as the honest "No GitHub status" empty state (ISI-4662). Mirrors the file-explorer
		// fix (c4f1456); the resolvers already handle composite ids (8184ac8).
		ghStatus := s.router.Path("/api/projects/{projectId:.+}/github").Subrouter()
		ghStatus.Use(authz)
		if opts.ProjectRoles != nil {
			ghStatus.Use(requireProjectRole(opts.ProjectRoles, auth.ProjectRoleViewer))
		}
		if opts.GithubStatus != nil {
			ghStatus.HandleFunc("", s.projectGithubStatus(opts.GithubStatus)).Methods(http.MethodGet)
		} else {
			ghStatus.HandleFunc("", notImplemented("github-status read model", "ISI-3956 S5b: wire a GithubStatusService (scm mirror reader) to enable")).
				Methods(http.MethodGet)
		}

		// ISI-4011 "Sync now": POST /api/projects/{projectId}/github/sync bumps the
		// scm-sync-trigger annotation → reposync reconciler fires. Contributor+ required
		// (same gate as work-item creates). Nil service ⇒ documented 501.
		ghSync := s.router.Path("/api/projects/{projectId:.+}/github/sync").Subrouter()
		ghSync.Use(authz)
		// CSRF defense for this cookie-authenticated mutation (SameSite=Lax alone is
		// not sufficient — top-level cross-site POSTs ride Lax; PR #90 finding 6).
		// Every other mutation subrouter has it; widening this route to the composite
		// id is what makes the console's path here reachable, so guard it now.
		ghSync.Use(sameOriginGuard(opts.Auth.AllowedOrigins))
		if opts.ProjectRoles != nil {
			ghSync.Use(requireProjectRole(opts.ProjectRoles, auth.ProjectRoleContributor))
		}
		if opts.GithubSync != nil {
			ghSync.HandleFunc("", s.projectGithubSync(opts.GithubSync)).Methods(http.MethodPost)
		} else {
			ghSync.HandleFunc("", notImplemented("github-sync trigger", "ISI-4011: wire a GithubSyncService (writer client) to enable")).
				Methods(http.MethodPost)
		}

		// S1 per-Project settings (ISI-3999): the read-only SCM/config projection the
		// console Settings tab (S2) renders, behind the SAME §12.3 choke point and the
		// SAME requireProjectRole(viewer) gate as the dashboard — no settings-specific
		// authz path. Nil service (cluster-less dev run) keeps the documented 501.
		settings := s.router.Path("/api/projects/{projectId}/settings").Subrouter()
		settings.Use(authz)
		if opts.ProjectRoles != nil {
			settings.Use(requireProjectRole(opts.ProjectRoles, auth.ProjectRoleViewer))
		}
		if opts.ProjectSettings != nil {
			settings.HandleFunc("", s.projectSettings(opts.ProjectSettings)).Methods(http.MethodGet)
		} else {
			settings.HandleFunc("", notImplemented("project-settings read model", "ISI-3999: wire a ProjectSettingsService (informer cache) to enable")).
				Methods(http.MethodGet)
		}

		// WS-9 S1 credential-type intersection (ISI-5811): GET
		// /api/projects/{projectId}/credential-types — the project-settings
		// Credentials dropdown source. SAME §12.3 choke point + requireProjectRole
		// (viewer) gate as settings (read = member+); no credential-specific authz
		// path. Nil service (cluster-less dev run) keeps the documented 501.
		credTypes := s.router.Path("/api/projects/{projectId}/credential-types").Subrouter()
		credTypes.Use(authz)
		if opts.ProjectRoles != nil {
			credTypes.Use(requireProjectRole(opts.ProjectRoles, auth.ProjectRoleViewer))
		}
		if opts.CredentialTypes != nil {
			credTypes.HandleFunc("", s.credentialTypes(opts.CredentialTypes)).Methods(http.MethodGet)
		} else {
			credTypes.HandleFunc("", notImplemented("credential-types read model", "ISI-5811: wire a CredentialTypesService (informer cache) to enable")).
				Methods(http.MethodGet)
		}

		// E1 PR-review-automation config (ISI-4763 / ISI-4750): the dedicated
		// spec.repo.reviewAutomation sub-resource. Behind the SAME §12.3 choke point
		// + requireProjectRole(viewer) gate — read = member+; the contributor
		// write-tier for PUT/PATCH is enforced inside the handler (canWriteProject),
		// so a viewer reaching the write is a 403, never a silent accept. Writes are
		// same-origin guarded like every other mutation route. Nil service (cluster-
		// less dev) ⇒ 501, honestly, until a ReviewAutomationService is wired.
		reviewAuto := s.router.Path("/api/projects/{projectId}/repo/review-automation").Subrouter()
		reviewAuto.Use(authz)
		reviewAuto.Use(sameOriginGuard(opts.Auth.AllowedOrigins))
		if opts.ProjectRoles != nil {
			reviewAuto.Use(requireProjectRole(opts.ProjectRoles, auth.ProjectRoleViewer))
		}
		if opts.ReviewAutomation != nil {
			reviewAuto.HandleFunc("", s.reviewAutomationRead(opts.ReviewAutomation)).Methods(http.MethodGet)
			reviewAuto.HandleFunc("", s.reviewAutomationWrite(opts.ReviewAutomation)).Methods(http.MethodPut, http.MethodPatch)
		} else {
			reviewAuto.HandleFunc("", notImplemented("review-automation config API", "ISI-4763: wire a ReviewAutomationService (informer cache + write client) to enable")).
				Methods(http.MethodGet, http.MethodPut, http.MethodPatch)
		}

		// ISI-4779 (ISI-4750 E2 follow-up): the D5 eligible-agents read surface —
		// the reviewer-dropdown client-side pre-filter. E2 was listing ALL team
		// agents (GET /api/squad/agents) and leaning on E1's write-time 422 to
		// reject a non-code_review-capable reviewer; this surfaces the pre-filtered
		// roster so the dropdown shows only eligible agents (the 422 stays as the
		// authoritative backstop). Member+ read behind the SAME §12.3 choke point +
		// requireProjectRole(viewer) gate as the config read. Nil service ⇒ 501.
		eligibleAgents := s.router.Path("/api/projects/{projectId}/repo/review-automation/eligible-agents").Subrouter()
		eligibleAgents.Use(authz)
		eligibleAgents.Use(sameOriginGuard(opts.Auth.AllowedOrigins))
		if opts.ProjectRoles != nil {
			eligibleAgents.Use(requireProjectRole(opts.ProjectRoles, auth.ProjectRoleViewer))
		}
		if opts.ReviewAutomation != nil {
			eligibleAgents.HandleFunc("", s.reviewAutomationEligibleAgents(opts.ReviewAutomation)).Methods(http.MethodGet)
		} else {
			eligibleAgents.HandleFunc("", notImplemented("review-automation eligible-agents API", "ISI-4779: wire a ReviewAutomationService to enable")).
				Methods(http.MethodGet)
		}

		// ISI-5595 WS-E issue auto-triage config: the dedicated
		// spec.repo.automation.issueTriage sub-resource. Behind the SAME §12.3 choke
		// point + requireProjectRole(viewer) gate as review-automation — read =
		// member+; the contributor write-tier for PUT/PATCH is enforced inside the
		// handler (canWriteProject). Writes are same-origin guarded. Nil service
		// (cluster-less dev) ⇒ 501 until an IssueTriageService is wired.
		issueTriage := s.router.Path("/api/projects/{projectId}/repo/issue-triage").Subrouter()
		issueTriage.Use(authz)
		issueTriage.Use(sameOriginGuard(opts.Auth.AllowedOrigins))
		if opts.ProjectRoles != nil {
			issueTriage.Use(requireProjectRole(opts.ProjectRoles, auth.ProjectRoleViewer))
		}
		if opts.IssueTriage != nil {
			issueTriage.HandleFunc("", s.issueTriageRead(opts.IssueTriage)).Methods(http.MethodGet)
			issueTriage.HandleFunc("", s.issueTriageWrite(opts.IssueTriage)).Methods(http.MethodPut, http.MethodPatch)
		} else {
			issueTriage.HandleFunc("", notImplemented("issue-triage config API", "ISI-5595 WS-E: wire an IssueTriageService (informer cache + write client) to enable")).
				Methods(http.MethodGet, http.MethodPut, http.MethodPatch)
		}

		// ISI-5595 WS-E Actions CI-failure triage config: the dedicated
		// spec.repo.automation.ciFailure sub-resource. Same gate/discipline as the
		// issue-triage surface above. Nil service ⇒ 501.
		ciFailure := s.router.Path("/api/projects/{projectId}/repo/ci-automation").Subrouter()
		ciFailure.Use(authz)
		ciFailure.Use(sameOriginGuard(opts.Auth.AllowedOrigins))
		if opts.ProjectRoles != nil {
			ciFailure.Use(requireProjectRole(opts.ProjectRoles, auth.ProjectRoleViewer))
		}
		if opts.CiFailure != nil {
			ciFailure.HandleFunc("", s.ciFailureRead(opts.CiFailure)).Methods(http.MethodGet)
			ciFailure.HandleFunc("", s.ciFailureWrite(opts.CiFailure)).Methods(http.MethodPut, http.MethodPatch)
		} else {
			ciFailure.HandleFunc("", notImplemented("ci-failure config API", "ISI-5595 WS-E: wire a CiFailureService (informer cache + write client) to enable")).
				Methods(http.MethodGet, http.MethodPut, http.MethodPatch)
		}

		// S4b — Project File Explorer (ISI-3991, ADR-0012 §D2): read-only workspace browse
		// backed by the S4a reader-pod protocol. Both routes sit behind the §13 choke point
		// and requireProjectRole(Viewer). A nil WorkspaceReader answers 501 so S4c degrades
		// honestly ("File Explorer not available yet") until S4a is wired.
		//
		// Path: /api/projects/{projectId}/files         — directory listing (paginated)
		//       /api/projects/{projectId}/files/content — file read (byte-range supported)
		//
		// Tenancy: per-Project membership (rbac.go) + global_role=admin short-circuit.
		// Route-side path jail: workspaceJailPath() rejects .. / absolute / symlink-escapes
		// before delegating to the reader (defence-in-depth; S4a jails again inside the pod).
		filesDir := s.router.Path("/api/projects/{projectId:.+}/files").Subrouter()
		filesDir.Use(authz)
		if opts.ProjectRoles != nil {
			filesDir.Use(requireProjectRole(opts.ProjectRoles, auth.ProjectRoleViewer))
		}
		filesDir.HandleFunc("", s.projectFiles(opts.WorkspaceReader, opts.WorkspaceBusyReader)).Methods(http.MethodGet)

		// ADR-0025 D5: streaming NDJSON listing — iterates pages and flushes each batch so
		// wide directories begin rendering at the client before the full listing completes.
		filesStream := s.router.Path("/api/projects/{projectId:.+}/files/stream").Subrouter()
		filesStream.Use(authz)
		if opts.ProjectRoles != nil {
			filesStream.Use(requireProjectRole(opts.ProjectRoles, auth.ProjectRoleViewer))
		}
		filesStream.HandleFunc("", s.projectFilesStream(opts.WorkspaceReader, opts.WorkspaceBusyReader)).Methods(http.MethodGet)

		filesContent := s.router.Path("/api/projects/{projectId:.+}/files/content").Subrouter()
		filesContent.Use(authz)
		if opts.ProjectRoles != nil {
			filesContent.Use(requireProjectRole(opts.ProjectRoles, auth.ProjectRoleViewer))
		}
		filesContent.HandleFunc("", s.projectFilesContent(opts.WorkspaceReader, opts.WorkspaceBusyReader)).Methods(http.MethodGet)

		// S4b — download (ISI-4650): file → attachment stream; directory → server-built
		// tar.gz archive. Same choke point + requireProjectRole(Viewer), same jail, same
		// nil-reader 501. Size caps enforced route-side (filedownload.go).
		filesDownload := s.router.Path("/api/projects/{projectId:.+}/files/download").Subrouter()
		filesDownload.Use(authz)
		if opts.ProjectRoles != nil {
			filesDownload.Use(requireProjectRole(opts.ProjectRoles, auth.ProjectRoleViewer))
		}
		filesDownload.HandleFunc("", s.projectFilesDownload(opts.WorkspaceReader)).Methods(http.MethodGet)

		// ISI-4649: file change metadata (mtime + git last-change), same choke point,
		// same Viewer gate, same nil-reader 501 as the other explorer routes.
		filesStat := s.router.Path("/api/projects/{projectId:.+}/files/stat").Subrouter()
		filesStat.Use(authz)
		if opts.ProjectRoles != nil {
			filesStat.Use(requireProjectRole(opts.ProjectRoles, auth.ProjectRoleViewer))
		}
		filesStat.HandleFunc("", s.projectFilesStat(opts.WorkspaceReader, opts.WorkspaceBusyReader)).Methods(http.MethodGet)

		// ADR-0025 D1/S2a: POST /api/projects/{projectId}/files/warm — explicit pre-warm trigger.
		// Fires a background reader-pod launch so subsequent GET /files calls see a warm reader.
		// Always returns 202 Accepted. Same authz + Viewer gate as the read routes.
		if opts.WorkspaceReader != nil {
			filesWarm := s.router.Path("/api/projects/{projectId:.+}/files/warm").Subrouter()
			filesWarm.Use(authz)
			if opts.ProjectRoles != nil {
				filesWarm.Use(requireProjectRole(opts.ProjectRoles, auth.ProjectRoleViewer))
			}
			filesWarm.HandleFunc("", s.projectFilesWarm(opts.WorkspaceReader)).Methods(http.MethodPost)
		}

		// 8.6 credential/auth-state (ISI-2902): the per-agent BYO-credential surface behind the
		// same choke point. A wired reader serves the Team-scoped projection; a cluster-less
		// dev run keeps the documented 501. POST /api/credentials/connect is the 7.7
		// Connect-Claude seam and answers its own documented 501 until ISI-2899 lands the
		// OAuth flow — the route exists so the console has one honest endpoint, never a
		// fabricated login. POST /api/credentials is the E3-S1 managed-credential
		// paste-key write (ISI-3679, AD-6): one label-scoped Secret in the caller's
		// team namespace, value never echoed (NFR-2). The POST rides the SAME
		// same-origin CSRF guard + bounded body as the other mutation surfaces —
		// with a tighter ceiling than compose (a credential is bytes, not a skill
		// body).
		creds := s.router.Path("/api/credentials").Subrouter()
		creds.Use(authz)
		creds.Use(sameOriginGuard(opts.Auth.AllowedOrigins))
		creds.Use(maxBytesBody(credentialMaxValueBytes + 4<<10))
		if opts.Credentials != nil {
			creds.HandleFunc("", s.credentials(opts.Credentials)).Methods(http.MethodGet)
		} else {
			creds.HandleFunc("", notImplemented("credential read model", "ISI-2902: wire a CredentialOverviewReader (informer cache) to enable")).
				Methods(http.MethodGet)
		}
		if opts.SecretWriter != nil {
			creds.HandleFunc("", opts.SecretWriter.handleCredentialCreate).Methods(http.MethodPost)
			// WS-9 S3 tool-credential lifecycle (ISI-5816): PUT rotates (delete+
			// recreate under the stable deterministic name, O-2 (a) — no stale
			// plaintext), DELETE removes the label-scoped materialization. Both are
			// {type}-axis verbs keyed off (type, projectId) and ride the SAME
			// subrouter, authz choke point, CSRF guard and bounded body as POST —
			// mux routes them by method, exactly as GET/POST already coexist here.
			creds.HandleFunc("", opts.SecretWriter.handleCredentialRotate).Methods(http.MethodPut)
			creds.HandleFunc("", opts.SecretWriter.deleteToolCredential).Methods(http.MethodDelete)
		} else {
			creds.HandleFunc("", notImplemented("managed-credential write", "ISI-3679: wire a SecretWriteService (direct client) to enable")).
				Methods(http.MethodPost, http.MethodPut, http.MethodDelete)
		}
		connect := s.router.Path("/api/credentials/connect").Subrouter()
		connect.Use(authz)
		connect.HandleFunc("", s.connectClaude()).Methods(http.MethodPost)

		// E3-S2 test-connection (ISI-3680, AD-7): POST
		// /api/credentials/{name}/test probes the STORED managed credential
		// server-side (the client never re-sends the value) and answers
		// {ok, detail}, caching the last result as Team annotations (AD-2).
		// Same choke point + CSRF guard; the body ceiling is tiny because the
		// body carries routing hints only ({runtime, modelEndpointRef}).
		credTest := s.router.Path("/api/credentials/{name}/test").Subrouter()
		credTest.Use(authz)
		credTest.Use(sameOriginGuard(opts.Auth.AllowedOrigins))
		credTest.Use(maxBytesBody(credentialTestMaxBodyBytes))
		if opts.CredentialTester != nil {
			credTest.HandleFunc("", opts.CredentialTester.handleCredentialTest).Methods(http.MethodPost)
		} else {
			credTest.HandleFunc("", notImplemented("credential test-connection", "ISI-3680: wire a CredentialTestService (direct client) to enable")).
				Methods(http.MethodPost)
		}

		// E4-S1 repo auth Test-connection (ISI-3683, AD-7): POST
		// /api/projects/repo-auth/test probes the STORED provider credential
		// server-side (GET /user + repo-count) and answers {ok,detail} — the
		// connect-repo wizard's green/red without the secret ever crossing
		// back. Same choke point + CSRF guard; the body ceiling matches the
		// credential surfaces (a ref, not material, but bounded is bounded).
		repoAuthTest := s.router.Path("/api/projects/repo-auth/test").Subrouter()
		repoAuthTest.Use(authz)
		repoAuthTest.Use(sameOriginGuard(opts.Auth.AllowedOrigins))
		repoAuthTest.Use(maxBytesBody(4 << 10))
		if opts.RepoAuthTest != nil {
			repoAuthTest.HandleFunc("", opts.RepoAuthTest.handleRepoAuthTest).Methods(http.MethodPost)
		} else {
			repoAuthTest.HandleFunc("", notImplemented("repo-auth test", "ISI-3683: wire a RepoAuthTestService (direct client + prober) to enable")).
				Methods(http.MethodPost)
		}

		// 2.6 audit-trail query API (ISI-2881): the read side of coord.audit_log —
		// who/what/when/result across work items, actors, and time. Behind the same
		// choke point; the handler applies the admin/self RBAC scoping. Wired to the
		// Postgres reader in prod (the DB is a hard start dependency), documented 501
		// only for a reader-less host shape.
		audit := s.router.Path("/api/audit").Subrouter()
		audit.Use(authz)
		if opts.AuditTrail != nil {
			audit.HandleFunc("", auditTrailHandler(opts.AuditTrail)).Methods(http.MethodGet)
		} else {
			audit.HandleFunc("", notImplemented("audit-trail read model", "ISI-2881: wire an AuditTrailReader (Postgres) to enable")).
				Methods(http.MethodGet)
		}

		// 8.14a human board-lane transition (ISI-2909): the write side of the §8.6/§13
		// board — PATCH /api/work-items/{id}/state. Behind the same choke point; the
		// handler applies the human-only RBAC and the store applies Team scoping +
		// no-fence audit (ADR-037). Wired to coord.HumanStateStore in prod (the DB is a
		// hard start dependency), documented 501 only for a store-less host shape.
		workItemState := s.router.Path("/api/work-items/{id}/state").Subrouter()
		workItemState.Use(authz)
		if opts.WorkItemState != nil {
			workItemState.HandleFunc("", workItemStateHandler(opts.WorkItemState)).Methods(http.MethodPatch)
		} else {
			workItemState.HandleFunc("", notImplemented("work-item state transition", "ISI-2909: wire a coord.HumanStateStore (Postgres) to enable")).
				Methods(http.MethodPatch)
		}

		// ISI-7869 (WS-C of parent ISI-7864): GET
		// /api/projects/{projectId}/discussion/threads/{threadId}/run-events — the
		// durable REST hydration tail for the discussion-room feed, so a fresh tab
		// renders the full feed (run steps + posted comments) from the same
		// coord.outbox journal the SSE projector live-tails — the discussion
		// analog of the ISI-7484 run Activity fallback. Read-only; behind the
		// same §13 choke point. Registered before the greedy board routes, like
		// the sibling thread verbs (ROUTE ORDER MATTERS, see the work-items note
		// below).
		threadRunEventsRoute := s.router.Path("/api/projects/{projectId:.+}/discussion/threads/{threadId}/run-events").Subrouter()
		threadRunEventsRoute.Use(authz)
		if opts.ThreadRunEvents != nil && opts.RunEvents != nil {
			threadRunEventsRoute.HandleFunc("", threadRunEventsHandler(opts.ThreadRunEvents, opts.RunEvents)).Methods(http.MethodGet)
		} else {
			threadRunEventsRoute.HandleFunc("", notImplemented("thread run-events hydration",
				"ISI-7869: wire the discussion Store ledger join + an events.RunEventReader to enable")).Methods(http.MethodGet)
		}

		// ISI-7708 (parent ISI-7681 P1) + ADR-0038 S1 (ISI-8712, parent ISI-8708): POST
		// /api/projects/{projectId}/discussion/threads/{threadId}/work-items — human-initiated
		// ticket creation from a discussion thread (the console "Create tickets from thread"
		// sheet, ISI-7710, posts here), plus the flag-gated agent filing lane. Same wall as
		// the proposal confirm/dismiss verbs for console callers: BFFAuthz + sameOrigin +
		// bounded body + requireProjectRole(Contributor) — applied through
		// requireThreadTicketerRole, which SPLITS the guards: Run-identity bearers follow
		// the thread-messages verb pattern (no cookie/CSRF or project-role wall at the
		// route; the handler's agent branch — flag + thread team scope + custodian — is
		// their wall). The handler stamps the provenance backlink labels on every minted
		// item (ksquad.discussion.thread=<id> / ksquad.discussion.message=<id>). Needs the
		// thread seam AND the writer; otherwise the documented 501.
		//
		// ROUTE ORDER MATTERS: this MUST be registered BEFORE the board create route below —
		// {projectId:.+} is greedy ACROSS segments, so .../work-items also matches
		// /api/projects/{projectId:.+}/work-items, and gorilla mux dispatches to the
		// FIRST matching route, not the most specific one. A plain board create URL never
		// carries /discussion/threads/, so it keeps falling through to the route below.
		if opts.DiscussionThreads != nil && opts.WorkItemWrites != nil {
			threadWI := s.router.Path("/api/projects/{projectId:.+}/discussion/threads/{threadId}/work-items").Subrouter()
			threadWI.Use(authz)
			threadWI.Use(sameOriginGuard(opts.Auth.AllowedOrigins))
			threadWI.Use(maxBytesBody(128 << 10))
			if opts.ProjectRoles != nil {
				threadWI.Use(requireThreadTicketerRole(opts.ProjectRoles))
			}
			threadWI.HandleFunc("", threadWorkItemsHandler(opts.DiscussionThreads, opts.WorkItemWrites, opts.ProjectRefs, opts.DiscussionThreadFiling, opts.DiscussionAgentFilingEnabled)).Methods(http.MethodPost)
		} else {
			threadWI := s.router.Path("/api/projects/{projectId:.+}/discussion/threads/{threadId}/work-items").Subrouter()
			threadWI.Use(authz)
			threadWI.HandleFunc("", notImplemented("thread work-items mint",
				"ISI-7708: wire the discussion Store + coord.WorkItemWriteStore to enable")).
				Methods(http.MethodPost)
		}

		// S3 human work-item CREATE (ISI-3959): POST /api/projects/{projectId}/work-items,
		// the write side that authors a board item (root or sub-issue). Project-scoped, so
		// it rides requireProjectRole(Contributor) when a resolver is wired (a viewer /
		// non-member is refused at the wall); the handler adds the human-only gate and the
		// store applies Team scoping + a §6.5 audit row. Same CSRF + bounded-body guards as
		// the other mutation surfaces. Nil writer ⇒ documented 501 (a store-less host shape).
		workItemCreate := s.router.Path("/api/projects/{projectId:.+}/work-items").Subrouter()
		workItemCreate.Use(authz)
		workItemCreate.Use(sameOriginGuard(opts.Auth.AllowedOrigins))
		workItemCreate.Use(maxBytesBody(64 << 10))
		if opts.ProjectRoles != nil {
			workItemCreate.Use(requireProjectRole(opts.ProjectRoles, auth.ProjectRoleContributor))
		}
		if opts.WorkItemWrites != nil {
			workItemCreate.HandleFunc("", workItemCreateHandler(opts.WorkItemWrites, opts.ProjectRefs)).Methods(http.MethodPost)
		} else {
			workItemCreate.HandleFunc("", notImplemented("work-item create", "ISI-3959: wire a coord.WorkItemWriteStore (Postgres) to enable")).
				Methods(http.MethodPost)
		}

		// M1.5 board card list (ISI-4131): GET /api/projects/{projectId}/work-items —
		// the §13 projection the console Issues tab (M1.6) draws from. Same choke
		// point; Viewer tier when a membership resolver is wired (reading is one
		// tier below authoring), so the GET rides its OWN subrouter rather than the
		// create's Contributor-gated one. Nil reader ⇒ documented 501.
		workItemList := s.router.Path("/api/projects/{projectId:.+}/work-items").Subrouter()
		workItemList.Use(authz)
		if opts.ProjectRoles != nil {
			workItemList.Use(requireProjectRole(opts.ProjectRoles, auth.ProjectRoleViewer))
		}
		if opts.WorkItemReads != nil {
			workItemList.HandleFunc("", workItemListHandler(opts.WorkItemReads, opts.ProjectRefs)).Methods(http.MethodGet)
		} else {
			workItemList.HandleFunc("", notImplemented("work-item board list", "ISI-4131: wire a coord.WorkItemReadStore (Postgres) to enable")).
				Methods(http.MethodGet)
		}

		// S3 human work-item FIELD-EDIT (ISI-3959): PATCH /api/work-items/{id} — title /
		// body / parent only (state stays on .../state). Keyed by item id (no {projectId}),
		// exactly like the state route, so it relies on the store's Team scoping for tenancy
		// (cross-tenant → 404) plus the handler's human-only gate. Nil writer ⇒ 501.
		workItemEdit := s.router.Path("/api/work-items/{id}").Subrouter()
		workItemEdit.Use(authz)
		workItemEdit.Use(sameOriginGuard(opts.Auth.AllowedOrigins))
		workItemEdit.Use(maxBytesBody(64 << 10))
		if opts.WorkItemWrites != nil {
			workItemEdit.HandleFunc("", workItemEditHandler(opts.WorkItemWrites)).Methods(http.MethodPatch)
		} else {
			workItemEdit.HandleFunc("", notImplemented("work-item edit", "ISI-3959: wire a coord.WorkItemWriteStore (Postgres) to enable")).
				Methods(http.MethodPatch)
		}

		// S3 human work-item COMMENT (ISI-4406): POST /api/work-items/{id}/comments —
		// the post-box half of the ticket-detail composer. Same choke point + guards as
		// the field-edit above (authz + same-origin + bounded body); keyed by item id so
		// tenancy is the store's Team fence (cross-tenant → 404) plus the handler's
		// human-only gate. Author is server-stamped. Nil commenter ⇒ documented 501.
		workItemComment := s.router.Path("/api/work-items/{id}/comments").Subrouter()
		workItemComment.Use(authz)
		workItemComment.Use(sameOriginGuard(opts.Auth.AllowedOrigins))
		workItemComment.Use(maxBytesBody(64 << 10))
		if opts.WorkItemComments != nil {
			// ISI-7907: one process-local replay cache for this endpoint, built once at
			// registration so a double-clicked comment POST carrying an Idempotency-Key
			// collapses to a single insert within the replay window.
			workItemComment.HandleFunc("", workItemCommentHandler(opts.WorkItemComments, idemkey.NewReplayCache(idemkey.DefaultWindow))).Methods(http.MethodPost)
		} else {
			workItemComment.HandleFunc("", notImplemented("work-item comment", "ISI-4406: wire a coord.WorkItemWriteStore (Postgres) to enable")).
				Methods(http.MethodPost)
		}

		// M1.5 ticket thread read (ISI-4131): GET /api/work-items/{id} — the full
		// thread (agent-authored comments, status history, change refs) behind the
		// same choke point. Tenancy is the store's Team fence (cross-tenant 404),
		// like the edit above; reads need no body/CSRF guards. Nil reader ⇒ 501.
		workItemThread := s.router.Path("/api/work-items/{id}").Subrouter()
		workItemThread.Use(authz)
		if opts.WorkItemReads != nil {
			workItemThread.HandleFunc("", workItemThreadHandler(opts.WorkItemReads)).Methods(http.MethodGet)
		} else {
			workItemThread.HandleFunc("", notImplemented("work-item thread read", "ISI-4131: wire a coord.WorkItemReadStore (Postgres) to enable")).
				Methods(http.MethodGet)
		}

		// Two-phase comment UI (ISI-7095 / ISI-7088): GET /api/work-items/{id}/activity
		// — the per-run PROGRESS feed (kind=progress rows) the default thread above
		// excludes (ISI-7094), backing the console's "Activity (N events)" expander.
		// Same choke point, same Team fence, same read-only posture as the thread read.
		// Nil reader ⇒ 501, in lockstep with the thread route.
		workItemActivity := s.router.Path("/api/work-items/{id}/activity").Subrouter()
		workItemActivity.Use(authz)
		if opts.WorkItemReads != nil {
			workItemActivity.HandleFunc("", workItemActivityHandler(opts.WorkItemReads)).Methods(http.MethodGet)
		} else {
			workItemActivity.HandleFunc("", notImplemented("work-item activity read", "ISI-7095: wire a coord.WorkItemReadStore (Postgres) to enable")).
				Methods(http.MethodGet)
		}

		// 8.18 global search (ISI-2912): the read side of the coord.work_item full-text
		// index (migration 0012) — GET /api/search?q=…. Behind the same choke point; the
		// handler derives the RBAC scope from AuthorContext and pkg/search applies it
		// in-query (admin fleet-wide vs Team-fenced, ADR-039). Wired to the Postgres
		// searcher in prod (the DB is a hard start dependency), documented 501 only for a
		// searcher-less host shape.
		srch := s.router.Path("/api/search").Subrouter()
		srch.Use(authz)
		if opts.Search != nil {
			srch.HandleFunc("", searchHandler(opts.Search)).Methods(http.MethodGet)
		} else {
			srch.HandleFunc("", notImplemented("global search read model", "ISI-2912: wire a search.Searcher (Postgres) to enable")).
				Methods(http.MethodGet)
		}

		// 8.5 CRD-apply write surface (ISI-3198): create + edit endpoints for the
		// five compose CRDs behind the SAME §13 choke point. Each kind's write-tier
		// RBAC, field validation, team-namespace scoping and provenance live in the
		// ComposeService. A nil service (cluster-less dev run) keeps the documented
		// 501 so the console contract stays honest.
		s.mountComposeRoutes(authz, opts)

		// 11.2 issue⇄work-item linkage (ISI-2738): the write/read surface over
		// scm.issue_link behind the same choke point. Tenancy is resolved the
		// 8.8a way (Team UID → namespace, foreign Project 404). A nil service
		// (DB-less dev run) keeps the documented 501.
		if opts.IssueLinks != nil {
			links := s.router.Path("/api/projects/{projectId}/issue-links").Subrouter()
			links.Use(authz)
			links.HandleFunc("", opts.IssueLinks.List).Methods(http.MethodGet)
			links.HandleFunc("", opts.IssueLinks.Establish).Methods(http.MethodPost)
			one := s.router.Path("/api/projects/{projectId}/issue-links/{externalId}").Subrouter()
			one.Use(authz)
			one.HandleFunc("", opts.IssueLinks.Remove).Methods(http.MethodDelete)
		} else {
			links := s.router.Path("/api/projects/{projectId}/issue-links").Subrouter()
			links.Use(authz)
			links.HandleFunc("", notImplemented("issue-link API", "ISI-2738: wire an IssueLinkService (issuesync.SQLStore + informer reader) to enable")).
				Methods(http.MethodGet, http.MethodPost)
			one := s.router.Path("/api/projects/{projectId}/issue-links/{externalId}").Subrouter()
			one.Use(authz)
			one.HandleFunc("", notImplemented("issue-link API", "ISI-2738: wire an IssueLinkService (issuesync.SQLStore + informer reader) to enable")).
				Methods(http.MethodDelete)
		}

		// 3.3 run kill (ISI-2884): the ≤2-click kill (8.4) lands here. Keyed
		// by the work item — the coord claim key every read model already
		// carries. The fence-first CancelEnter is hosted when the coord store
		// is wired; the teardown + terminal finish are the operator's.
		kill := s.router.Path("/api/work-items/{workItemId}/kill").Subrouter()
		kill.Use(authz)
		if opts.Killer != nil {
			kill.HandleFunc("", killRunHandler(opts.Killer)).Methods(http.MethodPost)
		} else {
			kill.HandleFunc("", notImplemented("run kill seam", "ISI-2884: wire a RunKiller (coord ProdCancelStore) to enable")).
				Methods(http.MethodPost)
		}

		// ADR-0022 board dispatch (ISI-4411): POST /api/work-items/{id}/dispatch —
		// the second control-plane verb beside kill. Records the human's agent
		// choice as intent + advances backlog→todo in one txn (coord
		// WorkItemDispatchStore) so the operator Intake sweep mints the Run with
		// that agent. Human-only; Team scope + agent-∈-Team enforced server-side.
		dispatch := s.router.Path("/api/work-items/{id}/dispatch").Subrouter()
		dispatch.Use(authz)
		dispatch.Use(sameOriginGuard(opts.Auth.AllowedOrigins))
		dispatch.Use(maxBytesBody(4 << 10))
		if opts.WorkItemDispatch != nil {
			dispatch.HandleFunc("", workItemDispatchHandler(opts.WorkItemDispatch)).Methods(http.MethodPost)
		} else {
			dispatch.HandleFunc("", notImplemented("work-item dispatch seam", "ISI-4411: wire a coord.WorkItemDispatchStore (Postgres + Team resolver) to enable")).
				Methods(http.MethodPost)
		}

		// GitHub-issue → work-item assign-&-dispatch bridge (ISI-4783 / ISI-4749
		// Epic 2): POST /api/projects/{projectId}/github/issues/{number}/assign —
		// find-or-create the ticket mirroring a GitHub issue (idempotent on the
		// ksquad.github.issue label) and dispatch the chosen agent in one call.
		// Project-scoped, so it rides requireProjectRole(Contributor) at the wall
		// exactly like the work-item create; human-only + Team scope + agent-∈-Team
		// enforced server-side. Same CSRF + bounded-body guards. Nil ⇒ documented 501.
		ghAssign := s.router.Path("/api/projects/{projectId:.+}/github/issues/{number}/assign").Subrouter()
		ghAssign.Use(authz)
		ghAssign.Use(sameOriginGuard(opts.Auth.AllowedOrigins))
		ghAssign.Use(maxBytesBody(8 << 10))
		if opts.ProjectRoles != nil {
			ghAssign.Use(requireProjectRole(opts.ProjectRoles, auth.ProjectRoleContributor))
		}
		if opts.GithubIssueDispatch != nil {
			ghAssign.HandleFunc("", githubIssueDispatchHandler(opts.GithubIssueDispatch, opts.ProjectRefs, opts.GithubIssueMirror)).Methods(http.MethodPost)
		} else {
			ghAssign.HandleFunc("", notImplemented("github-issue dispatch bridge", "ISI-4783: wire a coord.WorkItemWriteStore + WorkItemDispatchStore to enable")).
				Methods(http.MethodPost)
		}

		// ISI-4928 proposal confirm/dismiss shells (plan ISI-4919 §4.4): the human
		// decision verbs on an action-proposal card. They fan ONLY into the two
		// authoring seams above (create + dispatch) — the room introduces zero new
		// custody semantics. Human-only + requireProjectRole(Contributor), same
		// wall as the create/dispatch verbs they mirror; sameOrigin-guarded like
		// every other state-changing board verb. Needs the discussion lifecycle
		// store AND both authoring seams; otherwise the documented 501.
		if opts.DiscussionProposals != nil && opts.WorkItemWrites != nil && opts.WorkItemDispatch != nil {
			fanout := proposalFanout{
				lifecycle: opts.DiscussionProposals,
				create:    opts.WorkItemWrites,
				dispatch:  opts.WorkItemDispatch,
				state:     opts.WorkItemState, // status_change confirm seam (ADR-0025, ISI-7219); nil ⇒ honest refusal
				refs:      opts.ProjectRefs,
			}
			for _, verb := range []struct {
				segment string
				handler http.HandlerFunc
			}{
				{"confirm", proposalConfirmHandler(fanout)},
				{"dismiss", proposalDismissHandler(fanout)},
			} {
				prop := s.router.Path("/api/projects/{projectId:.+}/discussion/proposals/{messageId}/" + verb.segment).Subrouter()
				prop.Use(authz)
				prop.Use(sameOriginGuard(opts.Auth.AllowedOrigins))
				prop.Use(maxBytesBody(4 << 10))
				if opts.ProjectRoles != nil {
					prop.Use(requireProjectRole(opts.ProjectRoles, auth.ProjectRoleContributor))
				}
				prop.HandleFunc("", verb.handler).Methods(http.MethodPost)
			}
		} else {
			for _, segment := range []string{"confirm", "dismiss"} {
				prop := s.router.Path("/api/projects/{projectId:.+}/discussion/proposals/{messageId}/" + segment).Subrouter()
				prop.Use(authz)
				prop.HandleFunc("", notImplemented("proposal "+segment+" seam",
					"ISI-4928: wire the discussion Store + coord.WorkItemWriteStore + WorkItemDispatchStore to enable")).
					Methods(http.MethodPost)
			}
		}

		// ISI-5536 decision_request answer/reject shells (ADR-0026 §4.4/§5): the human decision verbs
		// on a decision card. Create is thread-scoped on the Discussion handler (any principal may
		// ask); these two gate the human-only decision and reuse the EXISTING dispatch seam for the
		// agent-resume continuation. Human-only + requireProjectRole(Contributor), sameOrigin-guarded —
		// the same wall as the proposal confirm/dismiss verbs they mirror. Needs the decision lifecycle
		// store AND the dispatch seam; otherwise the documented 501.
		if opts.DiscussionDecisions != nil && opts.WorkItemDispatch != nil {
			fanout := decisionFanout{
				lifecycle: opts.DiscussionDecisions,
				dispatch:  opts.WorkItemDispatch,
			}
			for _, verb := range []struct {
				segment string
				handler http.HandlerFunc
			}{
				{"answer", decisionAnswerHandler(fanout)},
				{"reject", decisionRejectHandler(fanout)},
			} {
				dec := s.router.Path("/api/projects/{projectId:.+}/discussion/decision-requests/{messageId}/" + verb.segment).Subrouter()
				dec.Use(authz)
				dec.Use(sameOriginGuard(opts.Auth.AllowedOrigins))
				dec.Use(maxBytesBody(4 << 10))
				if opts.ProjectRoles != nil {
					dec.Use(requireProjectRole(opts.ProjectRoles, auth.ProjectRoleContributor))
				}
				dec.HandleFunc("", verb.handler).Methods(http.MethodPost)
			}
		} else {
			for _, segment := range []string{"answer", "reject"} {
				dec := s.router.Path("/api/projects/{projectId:.+}/discussion/decision-requests/{messageId}/" + segment).Subrouter()
				dec.Use(authz)
				dec.HandleFunc("", notImplemented("decision_request "+segment+" seam",
					"ISI-5536: wire the discussion Store + coord.WorkItemDispatchStore to enable")).
					Methods(http.MethodPost)
			}
		}

		// Audit log query (ISI-2881): the RBAC-scoped coord.audit_log query API.
		auditLog := s.router.Path("/api/audit/log").Subrouter()
		auditLog.Use(authz)
		if opts.AuditLog != nil {
			auditLog.HandleFunc("", s.queryAuditLog(opts.AuditLog)).Methods(http.MethodGet)
		} else {
			auditLog.HandleFunc("", notImplemented("audit log read model", "ISI-2881: wire an AuditLogReader (database connection) to enable")).
				Methods(http.MethodGet)
		}
	}
}

// composeKinds is the fixed set of compose CRDs and their route segment (8.5).
//
// del is the optional DELETE handler (ISI-4107). Only Agent and Project are
// deletable: Team delete cascades the whole squad namespace and is deferred to
// the board teardown decision; roles/skills are out of scope. A nil del ⇒ no
// DELETE method is mounted for that kind (the route 405s, not 404s).
var composeKinds = []struct {
	segment string
	create  func(*ComposeService) http.HandlerFunc
	edit    func(*ComposeService) http.HandlerFunc
	del     func(*ComposeService) http.HandlerFunc
}{
	{"teams", func(s *ComposeService) http.HandlerFunc { return s.handleTeam(true) }, func(s *ComposeService) http.HandlerFunc { return s.handleTeam(false) }, nil},
	{"projects", func(s *ComposeService) http.HandlerFunc { return s.handleProject(true) }, func(s *ComposeService) http.HandlerFunc { return s.handleProject(false) }, func(s *ComposeService) http.HandlerFunc { return s.handleProjectDelete() }},
	{"agents", func(s *ComposeService) http.HandlerFunc { return s.handleAgent(true) }, func(s *ComposeService) http.HandlerFunc { return s.handleAgent(false) }, func(s *ComposeService) http.HandlerFunc { return s.handleAgentDelete() }},
	{"roles", func(s *ComposeService) http.HandlerFunc { return s.handleRole(true) }, func(s *ComposeService) http.HandlerFunc { return s.handleRole(false) }, nil},
	{"skills", func(s *ComposeService) http.HandlerFunc { return s.handleSkill(true) }, func(s *ComposeService) http.HandlerFunc { return s.handleSkill(false) }, nil},
	// modelconfig (ISI-4890): the org-default model tier, a FIXED singleton
	// (k8squad-system/default, admin-only) — not team-scoped. Both POST and PUT
	// resolve to the SAME upsert (handleModelConfig ignores any {name} path var and
	// pins the identity in planModelConfig), so the console's Save is idempotent
	// create-or-edit of the one object. It rides the compose machine ONLY to reuse
	// the ADR-013 authz choke point + upsert-with-revision + provenance (S0 §14.2);
	// it is NOT authored via the compose WIZARD (COMPOSE_KINDS in lib/compose.ts is
	// the wizard's form set; this kind is edited from Settings→Configuration).
	{"modelconfig", func(s *ComposeService) http.HandlerFunc { return s.handleModelConfig() }, func(s *ComposeService) http.HandlerFunc { return s.handleModelConfig() }, nil},
}

// mountComposeRoutes installs POST /api/{kind} + PUT /api/{kind}/{name} for each
// compose CRD behind authz (+ same-origin CSRF guard and a bounded body, matching
// the admin-mutation write surface). A nil ComposeService answers the documented
// 501 so the route is a discoverable contract, not a 404.
func (s *Server) mountComposeRoutes(authz mux.MiddlewareFunc, opts Options) {
	for _, k := range composeKinds {
		coll := s.router.Path("/api/" + k.segment).Subrouter()
		coll.Use(authz)
		coll.Use(sameOriginGuard(opts.Auth.AllowedOrigins))
		coll.Use(maxBytesBody(64 << 10)) // skill inline bodies can be large; still bounded

		item := s.router.Path("/api/" + k.segment + "/{name}").Subrouter()
		item.Use(authz)
		item.Use(sameOriginGuard(opts.Auth.AllowedOrigins))
		item.Use(maxBytesBody(64 << 10))

		if opts.ComposeCRD != nil {
			coll.HandleFunc("", k.create(opts.ComposeCRD)).Methods(http.MethodPost)
			item.HandleFunc("", k.edit(opts.ComposeCRD)).Methods(http.MethodPut)
			if k.del != nil {
				item.HandleFunc("", k.del(opts.ComposeCRD)).Methods(http.MethodDelete)
			}
		} else {
			h := notImplemented("CRD-apply write surface", "ISI-3198: wire a ComposeService (controller-runtime client) to enable")
			coll.HandleFunc("", h).Methods(http.MethodPost)
			item.HandleFunc("", h).Methods(http.MethodPut)
			if k.del != nil {
				item.HandleFunc("", h).Methods(http.MethodDelete)
			}
		}
	}

	// ModelConfig singleton READ (ISI-4890): GET /api/modelconfig hydrates the
	// Settings→Configuration Model Priority section from the org-default
	// ModelConfig/default. A DISTINCT GET subrouter from the POST /api/modelconfig
	// compose collection above — mux routes them by method, exactly as /api/teams
	// has a GET read model beside the POST compose collection. A 404 is the
	// empty-form state (no default configured yet), not an error. Admin-only in the
	// handler, matching the adminOnly write scope. A nil ComposeService keeps the
	// documented 501 so the route stays a discoverable contract.
	modelConfigGet := s.router.Path("/api/modelconfig").Subrouter()
	modelConfigGet.Use(authz)
	if opts.ComposeCRD != nil {
		modelConfigGet.HandleFunc("", opts.ComposeCRD.handleModelConfigGet()).Methods(http.MethodGet)
	} else {
		modelConfigGet.HandleFunc("", notImplemented("model-config read model", "ISI-4890: wire a ComposeService (controller-runtime client) to enable")).
			Methods(http.MethodGet)
	}

	// Squad materialize (ISI-3677, AD-3): POST /api/compose/squad turns a
	// template (Minimal Trio ★ / BMAD / Solo) into a Team (if absent) + N
	// Agents in one authorized call, behind the SAME choke point and write
	// middleware as the single-kind compose routes. A nil ComposeService keeps
	// the documented 501.
	squad := s.router.Path("/api/compose/squad").Subrouter()
	squad.Use(authz)
	squad.Use(sameOriginGuard(opts.Auth.AllowedOrigins))
	squad.Use(maxBytesBody(64 << 10))
	if opts.ComposeCRD != nil {
		squad.HandleFunc("", opts.ComposeCRD.handleComposeSquad).Methods(http.MethodPost)
	} else {
		squad.HandleFunc("", notImplemented("squad materialize endpoint", "ISI-3677: wire a ComposeService (controller-runtime client) to enable")).
			Methods(http.MethodPost)
	}
}

// notImplemented returns a handler that answers 501 with a machine-readable body naming the
// missing read model and the issue tracking it. This is deliberately NOT a 404: the route is
// part of the host's contract; only its backing is pending. The BFF can surface "not yet
// available" distinctly from "unknown route / bug".
func notImplemented(what, tracking string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusNotImplemented, map[string]string{
			"error":    "not implemented",
			"detail":   what + " is not yet hosted by the apiserver",
			"tracking": tracking,
		})
	}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeJSONError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}
