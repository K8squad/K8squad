// Command apiserver is the ksquad-apiserver HTTP host (§17.3) — the binary the console BFF
// (ISI-2180) proxies every request to at http://ksquad-apiserver:8080. It stands up the one
// gorilla/mux root router that mounts the §7.5 discussion surface behind the §13 BFF authz
// choke point, hosts the §4.4 SSE run-progress hub, and exposes health/readiness for the
// Deployment probes.
//
// It mirrors the cmd/memory pattern: load config (file < env < flags), open the shared Postgres
// DSN, and fail closed at start if the store is unreachable — a Run/discussion write must never
// hit a half-initialized host.
//
// Identity (§13/ADR-033): the BFF forwards ONLY the HttpOnly ksquad_session cookie; this host
// resolves it into the server-derived AuthorContext (the "internal identity mint"). The Postgres
// session store is owned by the auth/console track and not yet built, so absent a resolver the
// gated surface fails closed (401). Set KSQUAD_DEV_SESSIONS to a JSON sessions file for a local
// end-to-end run only.
package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"flag"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib" // database/sql driver "pgx"

	"github.com/go-logr/logr"
	"github.com/google/uuid"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"

	dbmigrate "github.com/K8squad/K8squad/db"
	"github.com/K8squad/K8squad/internal/apiserver"
	"github.com/K8squad/K8squad/internal/artifactbrowser"
	"github.com/K8squad/K8squad/internal/buildbrowser"
	"github.com/K8squad/K8squad/internal/buildbrowser/readerpod"
	"github.com/K8squad/K8squad/internal/discussion"
	"github.com/K8squad/K8squad/internal/instscoreingest"
	"github.com/K8squad/K8squad/internal/runsource"
	"github.com/K8squad/K8squad/pkg/auth"
	"github.com/K8squad/K8squad/pkg/coord"
	"github.com/K8squad/K8squad/pkg/events"
	"github.com/K8squad/K8squad/pkg/issuesync"
	"github.com/K8squad/K8squad/pkg/orgops"
	"github.com/K8squad/K8squad/pkg/scm"
	"github.com/K8squad/K8squad/pkg/search"
	"github.com/K8squad/K8squad/pkg/taskio"
	"github.com/K8squad/K8squad/pkg/telemetry"
)

func main() {
	var (
		configPath  = flag.String("config", "/etc/ksquad/apiserver-config.json", "Path to apiserver configuration file")
		databaseURL = flag.String("database-url", "", "Postgres connection URL (overrides config/env)")
		httpPort    = flag.Int("http-port", 0, "HTTP port (overrides config)")
		// migrate-only runs the shared forward-only migrations to completion and exits — it never
		// binds the HTTP server. This is the entrypoint for the Helm pre-install/pre-upgrade hook Job
		// (config/helm/templates/control-plane/migrate-job.yaml), so the schema reaches HEAD BEFORE the
		// operator/apiserver Deployments roll. Without that gate a newly-landed migration (e.g.
		// 0042_comment_kind) could be mid-apply while a rolled operator already serves terminal settles
		// against the new columns — the 7-minute 42703 window observed in ISI-7104 (ISI-7109).
		migrateOnly = flag.Bool("migrate-only", false, "Apply schema migrations to HEAD, then exit without serving (also KSQUAD_MIGRATE_ONLY=1)")
	)
	flag.Parse()
	if os.Getenv("KSQUAD_MIGRATE_ONLY") == "1" {
		*migrateOnly = true
	}

	cfg, err := apiserver.LoadConfig(*configPath)
	if err != nil {
		log.Fatalf("ksquad-apiserver: load config: %v", err)
	}
	// Flags and env override the file. DATABASE_URL is the conventional deployment knob.
	if *databaseURL != "" {
		cfg.DatabaseURL = *databaseURL
	} else if env := os.Getenv("DATABASE_URL"); env != "" {
		cfg.DatabaseURL = env
	}
	if *httpPort != 0 {
		cfg.HTTPPort = *httpPort
	} else if env := os.Getenv("HTTP_PORT"); env != "" {
		if p, perr := strconv.Atoi(env); perr == nil {
			cfg.HTTPPort = p
		}
	}
	if env := os.Getenv("KSQUAD_SESSION_COOKIE"); env != "" {
		cfg.SessionCookie = env
	}
	cfg.ApplyEnvOverrides()
	if err := cfg.Validate(); err != nil {
		log.Fatalf("ksquad-apiserver: invalid config: %v", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// Install the OpenTelemetry spine (ISI-3668, prerequisite for the onboarding/compose
	// observability in ISI-3666/ISI-3669). This mirrors cmd/operator/main.go:110: it registers a
	// W3C trace-context propagator, a TracerProvider so every inbound request opens a server span,
	// and the otelslog bridge so structured logs carry trace_id/span_id. Without it, telemetry.Tracer()
	// in this process is a no-op and traces/logs from the new endpoints silently drop. Exports to
	// stdout for now; the MeterProvider is a separate track (ISI-3593).
	_, otelShutdown, err := telemetry.Setup(ctx, telemetry.Options{ServiceName: "ksquad-apiserver"})
	if err != nil {
		log.Fatalf("ksquad-apiserver: initialize OpenTelemetry spine: %v", err)
	}
	defer func() {
		// Flush on a fresh bounded context: the signal ctx is already cancelled by the time we
		// return, and Shutdown must still drain buffered spans/logs.
		flushCtx, flushCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer flushCancel()
		if serr := otelShutdown(flushCtx); serr != nil {
			log.Printf("ksquad-apiserver: OpenTelemetry shutdown: %v", serr)
		}
	}()

	// Give controller-runtime a logger. The informer cache below (NewCacheReader) and the
	// client-go machinery behind it log through controller-runtime's global logr sink; if it is
	// never set, controller-runtime prints the one-shot "log.SetLogger(...) was never called;
	// logs will not be displayed" stack trace and then silently drops every cache/watch diagnostic
	// (watch resets, list failures) — a real debuggability hole for the read-model informer.
	// telemetry.Setup just installed the otelslog bridge as slog.Default, so bridge controller-runtime
	// through the same handler: its logs become trace-correlated structured records like the rest of
	// this host, rather than a divergent zap stream (cmd/operator, cmd/webhook use zap.New here).
	ctrllog.SetLogger(logr.FromSlogHandler(slog.Default().Handler()))

	// Fail closed at start: connect + ping the store of record before serving. The pool is
	// built from an explicit pgx config so server NOTICEs (the WARNINGs dbmigrate migrations
	// RAISE, e.g. the 0041 ownership-reconcile runbook pointer) reach the apiserver log — the
	// default sql.Open("pgx") path silently drops them (pgconn only delivers notices when an
	// OnNotice handler is set; ISI-6371 review issue 3).
	pgxCfg, err := pgx.ParseConfig(cfg.DatabaseURL)
	if err != nil {
		log.Fatalf("ksquad-apiserver: parse database URL: %v", err)
	}
	pgxCfg.OnNotice = func(_ *pgconn.PgConn, n *pgconn.Notice) {
		log.Printf("postgres %s: %s", n.Severity, n.Message)
	}
	db := stdlib.OpenDB(*pgxCfg)
	defer db.Close()
	startCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	if err := db.PingContext(startCtx); err != nil {
		cancel()
		log.Fatalf("ksquad-apiserver: refusing to start, database unreachable: %v", err)
	}
	cancel()
	log.Printf("ksquad-apiserver: store ready")

	// Fail closed at start: apply the shared forward-only migrations (auth/coord/scm/discussion)
	// before serving, so a newly-landed db/migrations file can never silently drift on a live cluster
	// (ISI-5051; the ISI-4919 discussion outage was an unapplied 0024/0025). Idempotent — a no-op once
	// the schema is at HEAD — and forward-only. A failure here means a half-migrated store, so refuse
	// to serve rather than run against drifted schema.
	migCtx, migCancel := context.WithTimeout(ctx, 2*time.Minute)
	if err := dbmigrate.Apply(migCtx, db); err != nil {
		migCancel()
		log.Fatalf("ksquad-apiserver: refusing to start, schema migration failed: %v", err)
	}
	// Standing ownership invariant (ISI-6371): the migration ledger makes every file one-shot,
	// so drift that lands AFTER a reconcile applied is invisible to Apply. Verify runs on every
	// boot regardless of ledger state and logs drift loudly (with the 0041 runbook pointer);
	// advisory by design — Apply stays the fail-closed path, a drifted-but-serviceable store
	// still boots.
	dbmigrate.VerifyAndLog(migCtx, db)
	migCancel()

	// migrate-only gate (ISI-7109): the schema is now at HEAD and verified. When run as the Helm
	// pre-install/pre-upgrade hook Job we exit 0 here — the HTTP server is never bound and the Job
	// completes, which is Helm's signal to proceed with rolling the operator/apiserver Deployments.
	// Exiting here (not earlier) guarantees the Job fails loudly (non-zero via the Fatalf above) if
	// Apply fails, so Helm aborts the upgrade and the old, schema-compatible pods keep serving rather
	// than a new operator racing an unapplied migration.
	if *migrateOnly {
		log.Printf("ksquad-apiserver: --migrate-only complete, schema at HEAD; exiting without serving")
		return
	}

	// §13 identity resolver. Production resolves the forwarded ksquad_session cookie through the
	// Postgres auth.session store (ISI-2758, db/migrations/0006_auth_schema.sql); a dev sessions file
	// overrides it for a local end-to-end run only. Both are fail-closed — an unresolvable cookie is 401.
	var resolver apiserver.SessionResolver
	if devPath := os.Getenv("KSQUAD_DEV_SESSIONS"); devPath != "" {
		r, derr := apiserver.LoadStaticSessions(devPath)
		if derr != nil {
			log.Fatalf("ksquad-apiserver: load dev sessions: %v", derr)
		}
		resolver = r
		// devPath is the operator-supplied KSQUAD_DEV_SESSIONS env path, echoed once in a startup
		// warning — not attacker-controlled request input.
		// #nosec G706 -- operator-supplied env path in a startup warning, not request-tainted input.
		log.Printf("ksquad-apiserver: WARNING — using static dev sessions from %s; NOT for production", devPath)
	} else {
		resolver = apiserver.NewPostgresSessionResolver(db)
		log.Printf("ksquad-apiserver: resolving ksquad_session via the Postgres auth.session store (fail-closed)")
	}

	authn := apiserver.NewCookieAuthenticator(resolver)
	authn.CookieName = cfg.SessionCookie

	// ── Epic 15 identity seam (ISI-2920): the pkg/auth core inside the apiserver ──
	authSvc := buildAuthService(ctx, db, cfg)
	if authSvc != nil {
		bootstrapAdmin(ctx, db, cfg)
	}
	var trustedProxies []*net.IPNet
	if cfg.TrustedProxies != "" {
		trustedProxies = auth.ParseCIDRs(cfg.TrustedProxies)
		if len(trustedProxies) == 0 {
			log.Fatalf("ksquad-apiserver: trustedProxies %q parsed to an empty set (must be IPs/CIDRs)", cfg.TrustedProxies)
		}
	}
	var allowedOrigins []string
	for _, o := range strings.Split(cfg.AllowedOrigins, ",") {
		if o = strings.TrimSpace(o); o != "" {
			allowedOrigins = append(allowedOrigins, o)
		}
	}

	// The ONE shared informer-cache backing for both cache-backed read models — 8.1
	// squad-overview (ISI-2760, Team/Project/Run) and 8.6 credentials (ISI-2902,
	// Team/Agent/Run). Available only where the host has cluster access (in-cluster
	// ServiceAccount or a KUBECONFIG); one cache, not one-per-reader, so watches and in-memory
	// copies are never duplicated. When it cannot be built (e.g. a cluster-less local run) we
	// log and leave the readers nil: their routes then keep their documented 501s — an honest
	// contract rather than a hard start failure.
	//
	// Known cost, accepted for now (PR #87 review): both projections list Runs unfiltered per
	// request, so per-page-load work grows with cluster history. A status.phase field index on
	// this cache is the follow-up once the reconciler writes real Paused conditions (ISI-2898).
	var overview apiserver.SquadOverviewReader
	// Teams LIST read model (ISI-3953, gap G4): GET /api/teams enumerates the
	// caller's visible Teams over the SAME informer cache — no second watch.
	var teams apiserver.TeamsReader
	var credentials apiserver.CredentialOverviewReader
	// 8.10/8.11 Agents org read model (ISI-3548): the same informer cache backs the
	// Team→Agent→Role org diagram, its live per-agent status SSE, and agent detail/runs.
	var org apiserver.OrgReader
	// ISI-3963 fleet-aware Teams/Agents/Skills/Roles list read model (ISI-3941
	// Phase 1): one more projection over the SAME cache — admin ⇒ fleet-wide,
	// tenant ⇒ own squad (GET /api/squad/{teams,agents,skills,roles}).
	var fleetList apiserver.FleetListReader
	// E1 onboarding-progress (ISI-3673, AD-2): one more projection over the SAME
	// cache — no second watch, no second in-memory copy.
	var onboarding apiserver.OnboardingReader
	// Story A / 13.8 OTelConfig read model (ISI-2917): a projection over the SAME
	// cache — the cluster-scoped OTelConfig CR the Settings page reads.
	var otelConfig apiserver.OTelConfigSource
	// 8.8a dashboard: the same informer cache that backs overview/credentials
	// also feeds the dashboard's live-Runs tile, so the cache block below is
	// the ONE place all three read models get their reader.
	var dashboardReader client.Reader
	// M1.6 (ISI-4132): the project-ref resolver the console board surface uses to
	// translate "namespace/name" ids to the Project CR UID the coord store keys on.
	// Rides the SAME informer cache; a cache-less dev host leaves it nil and the
	// handlers pass path variables through unchanged.
	var projectRefs apiserver.ProjectRefResolver
	if cacheReader, stopCache, cerr := apiserver.NewCacheReader(ctx, 30*time.Second); cerr != nil {
		log.Printf("ksquad-apiserver: informer cache unavailable — squad-overview + credential read models disabled (GET /api/squad/overview, GET /api/credentials → 501): %v", cerr)
	} else {
		defer stopCache()
		overview = apiserver.NewClientOverviewReader(cacheReader)
		teams = apiserver.NewClientTeamsReader(cacheReader)
		credentials = apiserver.NewClientCredentialReader(cacheReader)
		org = apiserver.NewClientOrgReader(cacheReader)
		// ISI-5420: the effective-model resolver's BYO endpoint-Secret Get cannot
		// ride the ksquad-only informer cache (a corev1.Secret Get through it fails
		// "no kind is registered"), so it gets a DIRECT corev1-capable reader. A
		// build failure here is non-fatal — the fleet list still serves; only the
		// effective-model read-out of BYO-endpoint agents degrades (Resolver then
		// falls back to the cache reader and fail-closes to the pre-fix 502).
		var endpointSecretReader client.Reader
		if sr, serr := apiserver.NewModelEndpointSecretReader(); serr != nil {
			log.Printf("ksquad-apiserver: model-endpoint secret reader unavailable — BYO-endpoint effective-model reads may 502: %v", serr)
		} else {
			endpointSecretReader = sr
		}
		// ISI-7354: the effective-model resolver reads the org-default
		// ModelConfig singleton from the RELEASE namespace (POD_NAMESPACE — the
		// same namespace the chart seeds and the compose write targets) over a
		// DIRECT reader: the informer cache can never serve that Get (no
		// list/watch grant for a fixed singleton), which is what hung
		// inherit-tier effective-model reads on fresh installs.
		var modelConfigReader client.Reader
		if mcr, mcrErr := apiserver.NewDirectKSquadReader(); mcrErr != nil {
			log.Printf("ksquad-apiserver: model-config direct reader unavailable — effective-model org-default reads keep the cache path (may block): %v", mcrErr)
		} else {
			modelConfigReader = mcr
		}
		fleetList = apiserver.NewClientFleetListReader(cacheReader, endpointSecretReader).
			WithModelConfigSource(modelConfigReader, os.Getenv("POD_NAMESPACE"))
		otelConfig = apiserver.NewClientOTelConfigSource(cacheReader)
		dashboardReader = cacheReader
		projectRefs = apiserver.NewClientProjectRefResolver(cacheReader)
		log.Printf("ksquad-apiserver: squad-overview + credential + agents-org read models ready (informer cache synced)")
	}

	// ISI-7352: the onboarding-progress read model deliberately does NOT ride the informer cache
	// above. The journey is write-then-immediately-read (create Team / materialize squad → the
	// Launchpad must flip on the next poll), and on fresh installs the cache's watch loop can
	// fail and retry long enough to keep serving the pre-write zero snapshot for ~a minute —
	// so this read gets a DIRECT uncached reader, the same no-stale-cache discipline as the
	// CRD-apply write surface (NewCRDApplier). Nil ⇒ the route keeps the documented 501.
	if onboardingReader, oerr := apiserver.NewOnboardingDirectReader(); oerr != nil {
		log.Printf("ksquad-apiserver: onboarding direct reader unavailable — GET /api/onboarding/progress keeps the documented 501: %v", oerr)
	} else {
		onboarding = apiserver.NewClientOnboardingReader(onboardingReader)
		log.Printf("ksquad-apiserver: onboarding progress read model ready (direct uncached reader — no informer staleness, ISI-7352)")
	}

	// S4a-wire host-flip (ISI-4079, ADR-0012 §D): the project file-explorer WorkspaceReader backed
	// by on-demand reader pods. Constructed ONLY when the 8.7f flag is on AND both collaborators
	// exist — the coord store (browse-target + busy derivation) and the informer cache (Project/Team
	// tenancy resolution). The launcher itself needs a DIRECT controller-runtime client (pods +
	// services create/delete in the consuming Team's sandbox namespace); without any of these the
	// files routes keep the documented 501. The idle-sweep goroutine is the AC6 metering teardown
	// loop; the pod's 900s ActiveDeadline stays the kubelet backstop.
	var workspaceReader apiserver.WorkspaceReader
	var workspaceBusyReader apiserver.BusySnapshotReader
	if cfg.BuildReaderPodEnabled && dashboardReader != nil {
		if rpClient, rerr := apiserver.NewReaderPodClient(); rerr != nil {
			log.Printf("ksquad-apiserver: reader-pod client unavailable — project file-explorer keeps the documented 501: %v", rerr)
		} else if resolver, serr := apiserver.NewCoordReaderSpecResolver(db, dashboardReader, rpClient); serr != nil {
			log.Printf("ksquad-apiserver: reader-spec resolver unavailable — project file-explorer keeps the documented 501: %v", serr)
		} else {
			rpCfg := cfg.ReaderPodConfig()
			launcher := readerpod.NewLauncher(rpCfg, rpClient)
			reaper := readerpod.NewReaper(rpClient, launcher, readerpod.NamespaceAll, 0)
			rpReader := apiserver.NewReaderPodWorkspaceReader(resolver, launcher, reaper, 0)
			workspaceReader = rpReader
			go rpReader.Run(ctx, 0) // idle sweeps on the reader's idle window
			log.Printf("ksquad-apiserver: S4a reader-pod file explorer wired (image %s, idle-teardown sweep running)", rpCfg.ReaderImage)

			// ADR-0025 D4: CSI point-in-time snapshot reader for busy workspaces (infra-gated,
			// ISI-5350). Reuses the same launcher + resolver (CoordReaderSpecResolver also
			// implements SnapshotSpecProvider). On non-CSI clusters (e.g. local-path test cluster)
			// the probe returns false and all calls return ErrNoWorkspaceSnapshot — the honest floor.
			if csiClient, disc, cerr := apiserver.NewCSISnapshotClient(); cerr != nil {
				log.Printf("ksquad-apiserver: CSI snapshot client unavailable — busy workspace falls back to honest empty (ADR-0025 D4 infra-gated): %v", cerr)
			} else {
				workspaceBusyReader = apiserver.NewCSISnapshotBusyReader(disc, csiClient, launcher, rpCfg, resolver)
				log.Printf("ksquad-apiserver: ADR-0025 D4 CSI snapshot busy-reader wired (non-CSI clusters degrade honestly)")
			}
		}
	}

	// 11.2 issue⇄work-item linkage API (ISI-2738): GET/POST/DELETE
	// /api/projects/{projectId}/issue-links over issuesync.SQLStore
	// (scm.issue_link, migration 0013). Needs BOTH the DB (link store) and
	// the informer cache (Team→namespace + Project tenancy resolution); a
	// dev run without either keeps the documented 501. The sync loop itself
	// lives in the operator's repo-sync reconciler, not here.
	var issueLinks *apiserver.IssueLinkService
	if db != nil && dashboardReader != nil {
		if linkStore, lerr := issuesync.NewSQLStore(db); lerr != nil {
			log.Printf("ksquad-apiserver: issue-link store unavailable (issue-link API → 501, story 11.2): %v", lerr)
		} else {
			issueLinks = apiserver.NewIssueLinkService(linkStore, dashboardReader)
			log.Printf("ksquad-apiserver: issue-link API ready (11.2 GitHub issues ⇄ work items)")
		}
	}

	// S5b GitHub-status read model (ISI-3956): GET /api/projects/{id}/github projects
	// the operator's scm.mirror_record mirror (PRs/issues/check-runs/artifacts/releases)
	// keyed by Project. It reuses the SAME informer cache the dashboard uses for
	// existence-hiding tenancy (admin fleet-wide short-circuit; else team-fenced 404) and
	// reads the mirror over the SAME *sql.DB. It makes NO GitHub call and touches NO BYO
	// credential — GitHub traffic stays exclusively in the operator reposync reconciler
	// (§D1). Needs BOTH the DB (mirror reader) and the cache (resolution + freshness); a
	// dev run without either keeps the documented 501 so the S5c tab renders "not available yet".
	// Constructed below, once the coord work-item read store exists — the PR cards
	// join to their review work items through it (ISI-4767 E5).
	var githubStatus *apiserver.GithubStatusService
	// ISI-5705 (WS-1b): the fleet-wide GitHub summary read model, constructed
	// below alongside githubStatus once both the mirror reader (DB) and the
	// overview cache reader exist.
	var githubSummary *apiserver.GithubSummaryService

	// 8.7a/8.7d build-browser read-model (ISI-2759). Production wires a Postgres-backed RunSource
	// (Run→Team/owner/workspace from the coord store); until then a dev runs file lets the real
	// git read-model serve a local repo. Nil ⇒ the routes keep the documented 501 (fail visible).
	// The SAME RunSource is shared by the 8.3 artifact browser (ISI-2900) so the 8.7d per-principal
	// + Team-scope gate resolves identical Run facts on both read models — tenancy inputs cannot
	// drift between sibling console surfaces.
	var builds *buildbrowser.Service
	var artifacts *artifactbrowser.Service
	artStore, aerr := artifactbrowser.NewProdStore(db)
	if aerr != nil {
		log.Fatalf("ksquad-apiserver: artifact store: %v", aerr)
	}
	if runsPath := os.Getenv("KSQUAD_DEV_RUNS"); runsPath != "" {
		// Dev override (ISI-2759): a static runs file drives the LIVE git read-model against a local
		// repo. NOT for production — a real deployment leaves KSQUAD_DEV_RUNS unset and takes the
		// Postgres branch below.
		runs, rerr := buildbrowser.LoadStaticRuns(runsPath)
		if rerr != nil {
			log.Fatalf("ksquad-apiserver: load dev runs: %v", rerr)
		}
		builds = buildbrowser.NewService(runs, buildbrowser.NewGitReader())
		artifacts = artifactbrowser.NewService(runs, artStore)
		// #nosec G706 -- operator-supplied env path in a startup warning, not request-tainted input.
		log.Printf("ksquad-apiserver: WARNING — using static dev runs from %s; NOT for production", runsPath)
	} else {
		// Production (ISI-3207): the Postgres-backed RunSource resolves a Run's Team/owner from the
		// coord custody row (claim.run_id → holder_principal ⋈ work_item.team_id) and its git coords
		// from the 8.7c build-snapshot meta. The SAME source backs both read models so their 8.7d
		// gate resolves identical Run facts. The build reader serves a COMPLETED Run from the captured
		// snapshot: Meta from the persisted summary today; tree/diff/file byte reads degrade to 404
		// (existence-hiding) until the ISI-2900 blob store binds a BundleResolver here.
		runs, rerr := runsource.NewPostgresRunSource(db)
		if rerr != nil {
			log.Fatalf("ksquad-apiserver: build/artifact run source: %v", rerr)
		}
		snapStore, serr := runsource.NewPostgresSnapshotStore(db)
		if serr != nil {
			log.Fatalf("ksquad-apiserver: build snapshot store: %v", serr)
		}
		builds = buildbrowser.NewService(runs, runsource.NewSnapshotStoreReader(snapStore, nil))
		artifacts = artifactbrowser.NewService(runs, artStore)
		log.Printf("ksquad-apiserver: build-browser + artifact-browser wired to the Postgres Run source (8.7e backend, ISI-3207)")
	}

	// §4.4 SSE run-progress publish source (ISI-2756). The run-entity rows on coord.outbox — the
	// same durable journal the NATS relay flushes — are read DIRECTLY as both the live fan-out
	// feed and the Last-Event-ID replay tail, so the console transport carries no NATS client and
	// the outbox stays the single source of truth for stream + resume. This is a read-only
	// downstream projection (§17.4): it never writes the outbox and is never on a write path or the
	// readiness probe, so a lagging projection delays console progress but never blocks a Run.
	runEvents := events.NewSQLStore(db)
	hub := apiserver.NewHub()
	hub.SetReplayer(apiserver.NewRunReplayer(runEvents))
	// ISI-5194 per-project SSE bus + ISI-5208 producers: the run-event projector ALSO
	// bridges an active run's `thinking` deltas onto this bus (keyed by the run's
	// Project slug, resolved UID→slug through the SAME informer cache the dashboard
	// uses), and the discussion handler echoes committed messages onto it — so the
	// discussion Room live-tails instead of polling. A nil informer cache leaves the
	// bridge disarmed (per-run hub only).
	projectHub := apiserver.NewProjectHub()
	projector := apiserver.NewRunEventSource(runEvents, hub,
		apiserver.WithProjectBridge(projectHub, apiserver.NewProjectSlugResolver(dashboardReader)))
	go func() {
		if err := projector.Run(ctx); err != nil && ctx.Err() == nil {
			log.Printf("ksquad-apiserver: run-event projector stopped: %v", err)
		}
	}()

	// ISI-7484 WS-3 (parent ISI-7482/ISI-7480): durable run-step retention. The
	// outbox now doubles as the replayable Activity history (SSE Last-Event-ID
	// replay + GET /api/runs/{id}/events hydration), so it needs a bounded
	// life: this sweep prunes RELAYED run-entity rows past the retention window
	// through the governed coord.prune_run_events path (db/migrations/0044) —
	// never an unflushed relay row, never a non-run row, and never a re-persist
	// into coord.comment (ISI-7454 guardrail). KSQUAD_RUN_EVENT_RETENTION=0
	// keeps the journal forever (the pre-ISI-7484 behavior).
	if retention := runEventRetentionFromEnv(os.Getenv); retention > 0 {
		go runEventPruneLoop(ctx, runEvents, retention)
	}

	// 8.14a human board-lane transition write path (ISI-2909): the DB is a hard start
	// dependency here, so the store is always bound (the documented-501 fallback exists
	// only for a store-less host shape, e.g. a DB-less dev run).
	workItemState, err := coord.NewHumanStateStore(db)
	if err != nil {
		log.Fatalf("ksquad-apiserver: work-item state store: %v", err)
	}

	// S3 human work-item create + field-edit write path (ISI-3959): the write siblings
	// of the lane transition above. Same DB hard-dependency, so the store is always
	// bound (the documented-501 fallback exists only for a store-less host shape).
	workItemWrites, err := coord.NewWorkItemWriteStore(db)
	if err != nil {
		log.Fatalf("ksquad-apiserver: work-item write store: %v", err)
	}

	// ADR-0022 board dispatch (ISI-4411): the "assign agent → start a Run" verb.
	// It needs BOTH the DB (intent write + lane advance) and the informer cache
	// (the agent-∈-Team authority, §3 D4) — the same reader the dashboard/project
	// resolver use, so dispatch authorizes an agent against the exact Team
	// composition Intake dispatches from. A cluster-less dev run (nil cache) can't
	// resolve the composition, so it leaves the store unset and the route keeps its
	// documented 501 rather than authorizing against an empty world.
	var workItemDispatch apiserver.WorkItemDispatcher
	var githubIssueDispatch apiserver.GithubIssueDispatcher
	var githubIssueMirror apiserver.GithubIssueMirrorReader
	if dashboardReader != nil {
		dispatchStore, derr := coord.NewWorkItemDispatchStore(db, apiserver.NewClientTeamAgentResolver(dashboardReader))
		if derr != nil {
			log.Fatalf("ksquad-apiserver: work-item dispatch store: %v", derr)
		}
		workItemDispatch = dispatchStore
		log.Printf("ksquad-apiserver: work-item dispatch ready (POST /api/work-items/{id}/dispatch)")

		// GitHub-issue → work-item bridge (ISI-4783 / ISI-4749 Epic 2): composes the
		// generic idempotent create-by-label (workItemWrites.EnsureReviewWorkItem)
		// with the board dispatch verb (dispatchStore.RequestDispatch). It needs the
		// same informer cache as dispatch (the agent-∈-Team authority), so it is
		// bound in the same guarded block; a cache-less dev run keeps the route's 501.
		githubIssueDispatch = struct {
			*coord.WorkItemWriteStore
			*coord.WorkItemDispatchStore
		}{workItemWrites, dispatchStore}
		log.Printf("ksquad-apiserver: github-issue dispatch bridge ready (POST /api/projects/{id}/github/issues/{n}/assign)")

		// ISI-5308 WS-D.1: let the bridge mint tickets carrying the REAL upstream
		// issue (body + comments) by reading the §5.4 scm mirror the operator wrote
		// — a pure local read over the same *sql.DB, no GitHub call, no PAT. Nil db
		// leaves it unset and the bridge keeps its stub body.
		if db != nil {
			githubIssueMirror = apiserver.NewGithubIssueMirror(scm.NewSQLMirrorStore(db))
			log.Printf("ksquad-apiserver: github-issue body import ready (bridge reads scm mirror)")
		}
	}

	// M1.5 board read models (ISI-4131): the per-Project card list + the ticket
	// thread (comments, status history, change refs) the console Issues tab
	// (M1.6) draws from. Same DB hard-dependency posture as the write stores.
	workItemReads, err := coord.NewWorkItemReadStore(db)
	if err != nil {
		log.Fatalf("ksquad-apiserver: work-item read store: %v", err)
	}

	// S5b GitHub-status read model (ISI-3956): GET /api/projects/{id}/github projects
	// the operator's scm.mirror_record mirror (PRs/issues/check-runs/artifacts/releases)
	// keyed by Project. It reuses the SAME informer cache the dashboard uses for
	// existence-hiding tenancy (admin fleet-wide short-circuit; else team-fenced 404) and
	// reads the mirror over the SAME *sql.DB. It makes NO GitHub call and touches NO BYO
	// credential — GitHub traffic stays exclusively in the operator reposync reconciler
	// (§D1). PR cards join to their local review work items through the coord work-item
	// read store (ISI-4767 E5, label ksquad.github.pr=<owner>/<repo>#N). Needs BOTH the
	// DB (mirror reader) and the cache (resolution + freshness); a dev run without either
	// keeps the documented 501 so the S5c tab renders "not available yet".
	if db != nil && dashboardReader != nil {
		// The SQLMirrorStore doubles as the RepoHealthReader (ISI-5483): it reads
		// the durable scm.repo anchor so the tab renders cache age/health from the
		// mirror even when the live CR status is unavailable.
		githubStatus = apiserver.NewGithubStatusService(dashboardReader, scm.NewSQLMirrorStore(db), workItemReads, scm.NewSQLSyncHistoryStore(db), scm.NewSQLMirrorStore(db)).
			WithIssueLocals(workItemReads) // ISI-5678: attach local block to issue cards
		log.Printf("ksquad-apiserver: github-status read model ready (S5b scm mirror projection)")
	}

	// ISI-5705 (WS-1b) fleet-wide GitHub summary: GET /api/squad/github rolls up
	// every visible Project's scm mirror into one totals + 7-day merge sparkline +
	// per-repo breakdown. It reuses the SAME overview reader for admin/tenant
	// scoping, the SAME mirror reader as the S5b per-project tab, and the SAME
	// coord review-bridge seam (workItemReads) for the reviewed-PR count — making
	// ZERO GitHub calls (the whole point: dodges the secondary rate limit). Needs
	// the DB (mirror), the cache (project enumeration + UID resolution), and the
	// overview reader; absent any, the route keeps the documented 501.
	if db != nil && dashboardReader != nil && overview != nil {
		githubSummary = apiserver.NewGithubSummaryService(dashboardReader, scm.NewSQLMirrorStore(db), overview, workItemReads)
		log.Printf("ksquad-apiserver: github-summary read model ready (ISI-5705 fleet-wide mirror roll-up)")
	}

	// Project-overview time-series read model (ISI-4509 / ISI-4505 S4): runs-by-status +
	// token-sum from the SAME informer cache the dashboard uses, and tickets-by-status-over-time
	// from the coord status-history seam (workItemReads.ProjectStatusSnapshots over
	// coord.audit_log — no new store). Nil informer cache ⇒ nil service ⇒ documented 501.
	var projectOverview *apiserver.OverviewService
	if dashboardReader != nil {
		projectOverview = apiserver.NewOverviewService(dashboardReader, workItemReads)
	}

	// Fleet overview time-series read model (ISI-5706 WS-1c): the fleet-wide
	// generalization of the per-project overview — runs-by-status + token-sum from
	// the SAME informer cache, tickets-by-status-over-time from the coord
	// status-history seam (workItemReads.FleetStatusSnapshots, project_id filter
	// dropped — no new store). Nil informer cache ⇒ nil service ⇒ documented 501.
	//
	// ISI-5750 (WS-3 of ISI-5744): wire the previously-nil run-phase-history seam
	// so runsByStatusOverTime serves a real daily time series reconstructed from
	// the coord.run_phase_transition journal (WS-1 store, migration 0037) instead
	// of degrading. workItemReads.FleetRunPhaseSnapshots satisfies the seam over
	// the SAME DB; left unwired it would honestly degrade (FR-I3), never fabricate.
	var squadSeries *apiserver.SquadSeriesService
	if dashboardReader != nil {
		squadSeries = apiserver.NewSquadSeriesService(dashboardReader, workItemReads).
			WithRunPhaseHistory(workItemReads)
	}

	// ISI-4571 run listing/detail read model: listing from the same informer cache the
	// dashboard uses, steps/thinking enrichment from coord.audit_log + coord.comment over
	// the run's work item. Nil informer cache ⇒ nil service ⇒ documented 501.
	var runsService *apiserver.RunsService
	if dashboardReader != nil {
		runsService = apiserver.NewRunsServiceWithDB(dashboardReader, db)
	}

	// ISI-5704 / WS-1a agent-activity aggregate: agents/runs from the same informer
	// cache, last-thinking narration + work-item title/source from coord over the
	// same *sql.DB. Nil informer cache ⇒ nil reader ⇒ documented 501.
	var agentActivity apiserver.AgentActivityReader
	if dashboardReader != nil {
		agentActivity = apiserver.NewClientAgentActivityReader(dashboardReader, db)
	}

	// 8.18 global search read path (ISI-2912): the FTS searcher over coord.work_item
	// (migration 0012). The DB is a hard start dependency here, so the searcher is
	// always bound (the documented-501 fallback exists only for a searcher-less host
	// shape). RBAC scope (admin fleet-wide vs Team-fenced) is applied in-query per ADR-039.
	searcher, err := search.NewPostgresSearcher(db)
	if err != nil {
		log.Fatalf("ksquad-apiserver: search store: %v", err)
	}

	// 15.3 per-Project membership store (auth.project_membership, db/migrations/0010): ONE
	// instance backs both the 15.4 enforcement gate (Options.ProjectRoles, read-only resolver)
	// and the 8.15 admin Users & Roles surface (Auth.Memberships, grant/revoke/list), so a grant
	// made in the console is immediately effective at the enforcement wall (ISI-2911).
	memberships := auth.NewPostgresMembershipStore(db)

	// S1 per-Project settings read model (ISI-3999): the read-only SCM/config
	// projection the console Settings tab (S2) renders. It shares the same
	// informer cache the dashboard uses and the SAME 15.4 membership resolver the
	// compose PUT's write-tier gate consults, so canEdit and the write path agree
	// by construction. A cluster-less dev run (nil cache) leaves it nil ⇒ the
	// route keeps the documented 501.
	var projectSettings *apiserver.ProjectSettingsService
	if dashboardReader != nil {
		projectSettings = apiserver.NewProjectSettingsService(dashboardReader, memberships)
		log.Printf("ksquad-apiserver: project-settings read model ready (GET /api/projects/{id}/settings)")
	}

	// WS-9 S1 credential-type read model (ISI-5811): the intersection of the
	// tool-credential binding registry (pkg/toolcred) and the project's enabled
	// [sec]-gated skills/MCPServers that the project-settings Credentials dropdown
	// renders. Shares the dashboard informer cache. The go-live gate-state oracle
	// is nil for now (the create-only apiserver SA cannot read Secrets, so every
	// type is honestly unsatisfied until S2/S5 wire a presence signal that does
	// not widen the apiserver's Secret access). Nil cache ⇒ nil service ⇒ 501.
	var credentialTypes *apiserver.CredentialTypesService
	if dashboardReader != nil {
		credentialTypes = apiserver.NewCredentialTypesService(dashboardReader, nil)
		log.Printf("ksquad-apiserver: credential-types read model ready (GET /api/projects/{id}/credential-types)")
	}

	// 8.5 CRD-apply write surface (ISI-3198): the DIRECT controller-runtime client the
	// compose endpoints apply through. Built where the host has cluster access (in-cluster
	// SA or KUBECONFIG); when it cannot be built (cluster-less dev run) we log and leave it
	// nil so POST/PUT /api/{teams,projects,agents,roles,skills} keep the documented 501 —
	// an honest contract, not a hard start failure. The SAME memberships store backs its
	// write-tier gate, and the SAME coord.audit_log writer records its provenance rows.
	var composeCRD *apiserver.ComposeService
	// The direct (uncached) write client is shared by the console compose surface
	// (8.5) and the run-scoped org-ops seam (ISI-3626) — one write path into the
	// cluster, never two.
	var crdApplier apiserver.CRDApplier
	if applier, aerr := apiserver.NewCRDApplier(); aerr != nil {
		log.Printf("ksquad-apiserver: CRD-apply write surface disabled (POST/PUT /api/{teams,projects,agents,roles,skills} → 501): %v", aerr)
	} else {
		crdApplier = applier
		// ISI-3924 / ADR-0009: the first Team an admin whose team_id backs no Team
		// creates rebinds their dangling tenancy root (team_id → new Team uid) and
		// invalidates their sessions. The rebinder is the one seam the compose write
		// model reaches into the auth DB; wired only when the cluster client is up
		// (a cluster-less dev run has no compose surface to rebind from).
		rebinder := auth.NewTenancyRebinder(auth.NewPostgresUserStore(db), auth.NewPostgresSessionStore(db))
		// ISI-8719/ISI-3955: the SAME membership store that resolves the write-tier gate
		// also grants the creator maintainer on a freshly created Project, closing the
		// project-create chicken-and-egg (a non-admin can now author their first Project).
		composeCRD = apiserver.NewComposeService(applier, memberships, coordAuditWriter(db)).
			WithAdminRebinder(rebinder).
			WithMembershipGranter(memberships)
		log.Printf("ksquad-apiserver: CRD-apply write surface ready (8.5 compose endpoints; first-team-create tenancy rebind on; project-create membership bootstrap on)")
	}

	// E1 PR-review-automation config surface (ISI-4763 / ISI-4750): GET (member+)
	// / PUT-PATCH (contributor+) /api/projects/{id}/repo/review-automation reads
	// and persists spec.repo.reviewAutomation. Reads ride the SAME informer cache
	// the settings read model uses; writes ride the SAME direct client the compose
	// surface uses (one write path into the cluster). A cluster-less dev run (nil
	// cache) leaves it nil ⇒ the route keeps the documented 501; a cache-up but
	// write-down host serves reads and 501s writes (handler guard).
	var reviewAutomation *apiserver.ReviewAutomationService
	if dashboardReader != nil {
		reviewAutomation = apiserver.NewReviewAutomationService(dashboardReader, crdApplier, memberships)
		log.Printf("ksquad-apiserver: review-automation config surface ready (GET/PUT/PATCH /api/projects/{id}/repo/review-automation)")
	}

	// ISI-5595 WS-E issue auto-triage + CI-failure config surfaces: GET (member+)
	// / PUT-PATCH (contributor+) /api/projects/{id}/repo/{issue-triage,ci-automation}
	// read + persist spec.repo.automation.{issueTriage,ciFailure}. Same informer-
	// cache read + direct-client write discipline as review-automation above; a
	// cluster-less dev run (nil cache) leaves them nil ⇒ the routes keep the
	// documented 501.
	var issueTriage *apiserver.IssueTriageService
	var ciFailure *apiserver.CiFailureService
	if dashboardReader != nil {
		issueTriage = apiserver.NewIssueTriageService(dashboardReader, crdApplier, memberships)
		ciFailure = apiserver.NewCiFailureService(dashboardReader, crdApplier, memberships)
		log.Printf("ksquad-apiserver: issue-triage + ci-failure config surfaces ready (GET/PUT/PATCH /api/projects/{id}/repo/{issue-triage,ci-automation})")
	}

	// ISI-3954 OTelConfig write surface (ISI-3949 gap G5): PUT/POST /api/otelconfig
	// upserts the cluster-scoped CR "default" through the SAME direct write client
	// the compose surface uses (one write path into the cluster, never two),
	// recording provenance to the SAME coord.audit_log. Admin-gated in the handler
	// (cluster-scoped telemetry routing is platform-tier). When the write client
	// could not be built (cluster-less dev run) it stays nil → the route keeps the
	// documented 501, exactly like the compose surface.
	var otelConfigWriter *apiserver.OTelConfigWriteService
	if crdApplier != nil {
		otelConfigWriter = apiserver.NewOTelConfigWriteService(crdApplier, coordAuditWriter(db))
		log.Printf("ksquad-apiserver: OTelConfig write surface ready (ISI-3954, PUT/POST /api/otelconfig)")
	}

	// E3-S1 managed-credential write (ISI-3679, AD-6): POST /api/credentials
	// creates ONE label-scoped Secret in the caller's team namespace. Its own
	// direct client — the CRD-apply client's scheme has no corev1, and the
	// create-only SA grant (ISI-3671) is scoped to exactly this job. A
	// cluster-less dev run leaves it nil → the route keeps the documented 501.
	// The WS-9 S2 tool-credential {type} axis (ISI-5815) additionally resolves
	// the target Project through the shared informer cache (dashboardReader) — the
	// SAME cache S1's credential-types endpoint uses — so a vault write lands in
	// the project the dropdown resolved; a nil cache leaves only the {type} axis
	// at 501 while the paste-key axis still works.
	var secretWriter *apiserver.SecretWriteService
	if sw, swerr := apiserver.NewSecretWriter(); swerr != nil {
		log.Printf("ksquad-apiserver: managed-credential write disabled (POST /api/credentials → 501): %v", swerr)
	} else {
		secretWriter = apiserver.NewSecretWriteService(sw, dashboardReader)
		log.Printf("ksquad-apiserver: managed-credential write ready (E3-S1 paste-key + WS-9 S2 tool-credential axis)")
	}

	// ISI-5005 model-endpoint surface (child of ISI-4989, the deferred ISI-4890
	// AC6 fast-follow): list a provider's models and upsert a BYO endpoint Secret
	// in the operator namespace (POD_NAMESPACE — the SAME namespace the ModelConfig
	// "default" singleton and the resolver read, so a written endpoint is
	// resolvable). Its own direct client (Get/Create/Update/List over Secrets in
	// one fixed namespace). A cluster-less dev run leaves it nil → the routes keep
	// the documented 501, exactly like the compose/credential surfaces.
	var modelEndpoints *apiserver.ModelEndpointService
	if mec, mecErr := apiserver.NewModelEndpointClient(); mecErr != nil {
		log.Printf("ksquad-apiserver: model-endpoint surface disabled (/api/modelendpoints* → 501): %v", mecErr)
	} else {
		modelEndpoints = apiserver.NewModelEndpointService(mec, os.Getenv("POD_NAMESPACE"))
		log.Printf("ksquad-apiserver: model-endpoint surface ready (ISI-5005, list-models + endpoint-Secret upsert)")
	}

	// E3-S2 test-connection (ISI-3680, AD-7): POST
	// /api/credentials/{name}/test probes the STORED managed credential
	// server-side and caches the last result as Team annotations. Own direct
	// client (Secret reads must be live; the annotation write must not race
	// a stale cache). A cluster-less dev run leaves it nil → the route keeps
	// the documented 501.
	var credentialTester *apiserver.CredentialTestService
	if ct, cterr := apiserver.NewCredentialTester(); cterr != nil {
		log.Printf("ksquad-apiserver: credential test-connection disabled (POST /api/credentials/{name}/test → 501): %v", cterr)
	} else {
		credentialTester = apiserver.NewCredentialTestService(ct)
		log.Printf("ksquad-apiserver: credential test-connection ready (E3-S2, stateless server-side probe)")
	}

	// E4-S1 repo auth Test-connection (ISI-3683, AD-7): POST
	// /api/projects/repo-auth/test probes a STORED provider credential
	// server-side and answers {ok,detail}. Its own direct client (Secret get +
	// Team list/update). NOTE: the probe READ needs a secrets:get grant the
	// apiserver SA does not hold yet — until that lands the route is wired but
	// a probe on a real cluster answers 502 naming the missing grant (the
	// shared E3-S2/E4-S1 DevOps+Security follow-up owns it). A cluster-less
	// dev run leaves it nil → the documented 501.
	var repoAuthTest *apiserver.RepoAuthTestService
	if tc, terr := apiserver.NewRepoAuthTestClient(); terr != nil {
		log.Printf("ksquad-apiserver: repo-auth test disabled (POST /api/projects/repo-auth/test → 501): %v", terr)
	} else {
		repoAuthTest = apiserver.NewRepoAuthTestService(tc, apiserver.GitHubRepoProber{})
		log.Printf("ksquad-apiserver: repo-auth test ready (E4-S1, server-side PAT probe)")
	}

	// Audit log read model (ISI-2881). The DB connection is already available.
	var auditLog apiserver.AuditLogReader
	if db != nil {
		auditLog = apiserver.NewDBAuditLogReader(db)
		log.Printf("ksquad-apiserver: audit log read model ready")
	} else {
		log.Printf("ksquad-apiserver: no database connection — audit log route will answer 501 until the database is available")
	}

	// ISI-3601 S2 run-scoped task-io seam: the coord-backed Store + the run-token
	// verifier over the SAME HS256 signing key the operator mints with (so the
	// operator can mint and the apiserver can verify with one configured secret).
	// Absent a >=32-byte key the seam is disabled (nil handler): a token the
	// operator minted could not be verified here anyway, so fail visible rather
	// than mount an endpoint that rejects every real token.
	var taskIOHandler http.Handler
	// taskIO keeps the concrete handler so the decision-raise seam (ISI-7224)
	// can be wired once the discussion store exists below.
	var taskIO *taskio.Handler
	// OrgOps (ISI-3626) shares the SAME run-token verifier as task-io — one
	// KSQUAD_COORD_TOKEN drives both surfaces — so the minter is built once here
	// and reused below.
	var runTokenMinter *taskio.Minter
	if key := apiserver.DecodeJWTKey(cfg.JWTSigningKey); len(key) >= 32 {
		minter, merr := taskio.NewMinter(key, time.Duration(cfg.JWTTTLSeconds)*time.Second)
		store, serr := taskio.NewCoordStore(db, workItemState)
		switch {
		case merr != nil:
			log.Printf("ksquad-apiserver: task-io seam disabled (minter): %v", merr)
		case serr != nil:
			log.Printf("ksquad-apiserver: task-io seam disabled (store): %v", serr)
		default:
			runTokenMinter = minter
			taskIO = taskio.NewHandler(minter, store)
			taskIOHandler = taskIO.Mux()
			log.Printf("ksquad-apiserver: task-io seam ready (/api/task-io: get-task/post-comment/post-change/update-status/checkout)")
		}
	} else {
		log.Printf("ksquad-apiserver: task-io seam disabled — no >=32B JWT signing key (set auth.signingKeySecretRef / KSQUAD_JWT_SIGNING_KEY)")
	}

	// ISI-3626 run-scoped board-ops seam (/api/org-ops). It needs BOTH the shared
	// run-token verifier (above) and the direct write client (crdApplier); absent
	// either it stays unmounted. Enforcement is server-side per verb: create-agent
	// / create-skill require org:write, create-project / archive-project require
	// project:write — scopes the operator derives from the run's Role at mint time.
	var orgOpsHandler http.Handler
	if runTokenMinter != nil && crdApplier != nil {
		store := orgops.NewCRDStore(crdApplier, coordAuditWriter(db))
		orgOpsHandler = orgops.NewHandler(runTokenMinter, store).Mux()
		log.Printf("ksquad-apiserver: org-ops seam ready (/api/org-ops: create-agent/create-skill/create-project/archive-project; org:write/project:write scoped)")
	} else {
		log.Printf("ksquad-apiserver: org-ops seam disabled — needs both a >=32B JWT signing key and a CRD write client")
	}

	// ISI-7749 (phase 3 of the ISI-7741 plan): the instrumentation-score
	// ingestion tap. The OTel gateway's otlphttp/instscore exporter mirrors its
	// redacted OTLP batches here; the surface folds them into per-service
	// evidence windows (migration 0042) and refreshes the latest rule verdicts
	// + score history. Like task-io/org-ops it is bearer-authed at the router
	// root — the collector is the client, no console session exists. Absent a
	// token the seam stays unmounted (fail visible), so an unconfigured
	// deployment answers 404 at the route rather than accepting unauthenticated
	// telemetry.
	var instScoreIngest http.Handler
	if token := os.Getenv("KSQUAD_INSTSCORE_TOKEN"); token != "" {
		instStore, serr := instscoreingest.NewSQLStore(db)
		ingestSvc, ierr := instscoreingest.New(instStore, nil)
		switch {
		case serr != nil:
			log.Printf("ksquad-apiserver: instscore seam disabled (store): %v", serr)
		case ierr != nil:
			log.Printf("ksquad-apiserver: instscore seam disabled (service): %v", ierr)
		default:
			instScoreIngest = ingestSvc.Handler(token)
			log.Printf("ksquad-apiserver: instscore ingestion tap ready (/api/instscore/v1/{traces,metrics,logs})")
		}
	} else {
		log.Printf("ksquad-apiserver: instscore seam disabled — no KSQUAD_INSTSCORE_TOKEN configured")
	}

	// ISI-7750 (phase 4 of the ISI-7741 plan): the instrumentation-score READ
	// surface. It reads the same store the tap writes (migration 0042), so it
	// wires whenever the database is — independent of the ingest token: a
	// deployment can surface scores even while re-configuring its collector
	// auth, and the console session (not a bearer token) is the identity via
	// the §13 choke point. Reads only; a failure here keeps the routes at
	// their documented 501.
	var instScoreReads apiserver.InstScoreReader
	if readStore, rerr := instscoreingest.NewSQLStore(db); rerr == nil {
		instScoreReads = readStore
	} else {
		log.Printf("ksquad-apiserver: instscore read surface disabled (store): %v", rerr)
	}

	// ISI-4928: the discussion Store doubles as the proposal decision-lifecycle seam
	// (ProposalLifecycle). The confirm/dismiss routes also need the two authoring seams
	// (WorkItemWrites above, WorkItemDispatch when the informer cache is up) — they fan
	// only into those, and stay documented-501 otherwise (server.go enforces the pair).
	discussionStore := discussion.NewStore(db)

	// ISI-7224 (ISI-7074 WS-6.2): the run-scoped decision-raise verb rides the
	// task-io seam - the shared typed helper resolves the raising run's room
	// thread over the SAME propose-mode dispatch ledger and posts the inert
	// decision card (single validation point, no new custody semantics; the
	// existing resume_agent_on_answer continuation moves the ticket on answer).
	if taskIO != nil {
		if dr, derr := apiserver.NewTaskIODecisionRaise(db, discussionStore); derr == nil {
			taskIO.WithDecisionRaiser(dr)
			log.Printf("ksquad-apiserver: task-io decision raise ready (/api/task-io/request-decision; ISI-7224 WS-6.2)")
		} else {
			log.Printf("ksquad-apiserver: task-io decision raise unwired: %v", derr)
		}
	}

	// ISI-7218 (ISI-7075 C4): the coordinator suggest-next-steps verb rides the
	// same task-io seam - same dispatch-ledger resolver, same fenced store create;
	// the card is kind=suggest_next_steps and answers through the existing
	// decision shells (no new custody semantics).
	if taskIO != nil {
		if sg, serr := apiserver.NewTaskIOSuggestRaise(db, discussionStore); serr == nil {
			taskIO.WithDecisionSuggester(sg)
			log.Printf("ksquad-apiserver: task-io suggest-next-steps ready (/api/task-io/suggest-next-steps; ISI-7218 ISI-7075 C4)")
		} else {
			log.Printf("ksquad-apiserver: task-io suggest-next-steps unwired: %v", serr)
		}
	}

	// ISI-5108/ISI-5116 dispatch-on-mention: the decision half (@-mention parse + guardrails) lives on
	// the handler; here we wire the run-minting half (MentionDispatcher) and the reply-path loop-guard
	// hop stamp (ReplyHopResolver). The dispatcher reuses the SAME board authoring seams the proposal
	// confirm fan-out rides (workItemWrites + workItemDispatch), so it needs the informer-backed dispatch
	// store (the agent-∈-Team authority, ADR-0024b). A cluster-less dev run (nil workItemDispatch) leaves
	// the room coordination-free exactly as before — postMessage still commits, it just dispatches nobody.
	discussionHandler := discussion.NewHandlerWithDeps(discussionStore, searcher, rosterForMentions(org))
	// ISI-5198: fence every room operation on the Project's OWNING Team (resolved from the {projectId}
	// path via the shared project-ref resolver), not the caller's session Team — so a fleet-admin can
	// open a thread that a Run scoped to the project's Team can then reply into (the ISI-5152 loop). A
	// nil resolver (cache-less dev host) leaves the room on the legacy caller-Team scope.
	if teamResolver := apiserver.NewProjectTeamResolver(projectRefs); teamResolver != nil {
		discussionHandler.SetProjectTeamResolver(teamResolver)
		log.Printf("ksquad-apiserver: discussion room tenancy scoped to the Project's owning Team (ISI-5198)")
	}
	// ISI-5213: the @-mention ticket picker narrows work-item hits to THIS room's project, but search
	// returns rows keyed by the Project CR UID while the {projectId} route carries the console
	// "namespace/name" slug — comparing the two directly dropped every row (picker returned nothing).
	// Resolve slug → UID over the SAME shared project-ref resolver so the narrow compares like-for-like;
	// a nil resolver (cache-less dev host) leaves the picker on the legacy raw-path compare.
	if uidResolver := apiserver.NewProjectUIDResolver(projectRefs); uidResolver != nil {
		discussionHandler.SetProjectUIDResolver(uidResolver)
		log.Printf("ksquad-apiserver: discussion ticket-picker project narrow resolves slug → Project UID (ISI-5213)")
	}
	if workItemDispatch != nil {
		discussionHandler.SetMentionDispatcher(apiserver.NewMentionDispatcher(workItemWrites, workItemDispatch, projectRefs, db))
		discussionHandler.SetReplyHopResolver(apiserver.NewReplyHopResolver(db))
		log.Printf("ksquad-apiserver: dispatch-on-mention ready (room @-mention → board-hidden thread-run → agent Run; ISI-5108/ISI-5116)")
	} else {
		log.Printf("ksquad-apiserver: dispatch-on-mention inert (no informer-backed dispatch store; room stays coordination-free)")
	}

	// ISI-5165/ISI-5170 ticket references: resolve the room's #-picker links against coord and persist
	// only the in-project, in-Team survivors into Message.Payload.references. Independent of dispatch-on-
	// mention (a reference is a LINK, never a dispatch), so it wires whenever the coord read model + project
	// resolver are up; NewTicketRefResolver returns nil (references stay dropped, posts link-free) if either
	// is absent, so a DB-less dev run behaves exactly as before.
	if refResolver := apiserver.NewTicketRefResolver(workItemReads, projectRefs); refResolver != nil {
		discussionHandler.SetTicketRefResolver(refResolver)
		log.Printf("ksquad-apiserver: discussion ticket-references ready (room #-picker link → coord-validated Message.Payload.references; ISI-5170)")
	} else {
		log.Printf("ksquad-apiserver: discussion ticket-references inert (no coord read store or project resolver; posts stay link-free)")
	}

	// ISI-5208: echo committed room messages onto the per-project SSE bus so an open Room
	// live-appends a reply and resolves the poster's "{agent} is working…" watch to
	// "replied" without a reload (pairs with the projector's live `thinking` bridge above).
	discussionHandler.SetRoomStreamPublisher(apiserver.NewRoomStreamPublisher(projectHub))
	log.Printf("ksquad-apiserver: discussion room live-echo ready (committed message → per-project SSE bus; ISI-5208)")

	srv := apiserver.NewServer(apiserver.Options{
		Authenticator:       authn,
		Discussion:          discussionHandler,
		DiscussionProposals: discussionStore,
		DiscussionDecisions: discussionStore,
		DiscussionThreads:   discussionStore,
		// ADR-0038 S1 (ISI-8712, parent ISI-8708): the agent filing lane on the
		// thread work-items verb — same discussion Store provides the custodian
		// read + the filing ledger. The D5 dark flag is env-plumbed from the
		// chart key controlPlane.apiserver.discussion.agentFiling.enabled
		// (KSQUAD_DISCUSSION_AGENT_FILING=1; unset keeps the in-code default
		// false, so nothing ships enabled).
		DiscussionThreadFiling:       discussionStore,
		DiscussionAgentFilingEnabled: os.Getenv("KSQUAD_DISCUSSION_AGENT_FILING") == "1",
		Ready:                        dbReady{db},
		Overview:                     overview,
		ProjectOverview:              projectOverview,
		SquadSeries:                  squadSeries,
		Runs:                         runsService,
		RunEvents:                    runEvents,
		ThreadRunEvents:              discussionStore,
		Teams:                        teams,
		FleetList:                    fleetList,
		AgentActivity:                agentActivity,
		Credentials:                  credentials,
		SecretWriter:                 secretWriter,
		CredentialTester:             credentialTester,
		RepoAuthTest:                 repoAuthTest,
		Org:                          org,
		Onboarding:                   onboarding,
		OTelConfig:                   otelConfig,
		OTelConfigWriter:             otelConfigWriter,
		ModelEndpoints:               modelEndpoints,
		Builds:                       builds,
		Artifacts:                    artifacts,
		WorkspaceReader:              workspaceReader,
		WorkspaceBusyReader:          workspaceBusyReader,
		AuditTrail:                   apiserver.NewPostgresAuditTrailReader(db),
		WorkItemState:                workItemState,
		WorkItemWrites:               workItemWrites,
		WorkItemComments:             workItemWrites, // ISI-4406: same store exposes AppendHumanComment
		WorkItemDispatch:             workItemDispatch,
		GithubIssueDispatch:          githubIssueDispatch,
		GithubIssueMirror:            githubIssueMirror,
		WorkItemReads:                workItemReads,
		ProjectRefs:                  projectRefs,
		// ISI-5535 Inbox ("Needs Human Decision"): the coord in_review arm (reuses the board read store),
		// the discussion open-proposals arm (reuses the discussion store), and the per-user read-marker
		// store over coord.decision_read_marker (migration 0032). The handler also reuses Overview (run
		// feed) + ProjectRefs above. A DB-less dev run leaves these nil → documented 501 (server.go).
		InboxReviews:   workItemReads,
		InboxProposals: discussionStore,
		InboxDecisions: discussionStore,
		InboxMarkers:   apiserver.NewPostgresReadMarkerStore(db),
		Search:         searcher,
		// 15.4 per-Project RBAC (ISI-2921): the membership store over auth.project_membership
		// (db/migrations/0010) gates project-scoped routes. Wired unconditionally against the
		// same *sql.DB the auth stores use; a cluster/db-less dev run never reaches NewServer.
		ProjectRoles:     memberships,
		ProjectSettings:  projectSettings,
		CredentialTypes:  credentialTypes,
		ReviewAutomation: reviewAutomation,
		IssueTriage:      issueTriage,
		CiFailure:        ciFailure,
		ComposeCRD:       composeCRD,
		IssueLinks:       issueLinks,
		GithubStatus:     githubStatus,
		GithubSummary:    githubSummary,
		Killer:           apiserver.NewProdRunKiller(db),
		AuditLog:         auditLog,
		// Epic D tool-usage panel read model (ISI-3288, D3): aggregates the
		// operator's ksquad_* tool metrics. Unset takes the in-cluster
		// operator metrics default; a scrape that cannot reach it answers
		// 503 with the reason (the panel renders a degraded state).
		ToolUsage:  apiserver.NewOperatorMetricsToolUsage(os.Getenv("KSQUAD_OPERATOR_METRICS_URL")),
		Hub:        hub,
		ProjectHub: projectHub, // ISI-5194 bus shared with the projector + discussion live-echo (ISI-5208)
		TaskIO:     taskIOHandler,
		// ISI-7749 instscore ingestion tap (nil ⇒ route absent).
		InstScoreIngest: instScoreIngest,
		// ISI-7750 instscore read surface (nil ⇒ documented 501).
		InstScoreReads: instScoreReads,
		OrgOps:         orgOpsHandler,
		Auth: apiserver.AuthRoutesOptions{
			Service:        authSvc,
			Authenticator:  authn,
			CookieName:     cfg.SessionCookie,
			SecureCookies:  cfg.SecureCookies,
			TrustedProxies: trustedProxies,
			AllowedOrigins: allowedOrigins,
			Audit:          coordAuditWriter(db),
			Memberships:    memberships,
		},
	})

	httpSrv := &http.Server{
		Addr:              ":" + strconv.Itoa(cfg.HTTPPort),
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		// No WriteTimeout: the SSE hub holds long-lived streaming responses (§4.4).
	}
	go func() {
		log.Printf("ksquad-apiserver: listening on %s", httpSrv.Addr)
		if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("ksquad-apiserver: http server: %v", err)
		}
	}()

	<-ctx.Done()
	log.Printf("ksquad-apiserver: shutting down")
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer shutdownCancel()
	_ = httpSrv.Shutdown(shutdownCtx)
}

// dbReady adapts *sql.DB to apiserver.ReadinessChecker: /readyz is green iff a ping succeeds.
type dbReady struct{ db *sql.DB }

func (d dbReady) Ready(ctx context.Context) error { return d.db.PingContext(ctx) }

// mentionRoster adapts the cache-backed Team→Agent org projection (apiserver.OrgReader) to the
// discussion surface's narrow mention seam (discussion.OrgReader, ISI-4926). The roster read is
// Team-scoped by construction — it answers for the caller's AuthorContext.TeamID only — so the
// @-mention composer can never surface another Team's agents.
type mentionRoster struct{ org apiserver.OrgReader }

func (m mentionRoster) TeamAgents(ctx context.Context, teamID uuid.UUID) ([]discussion.TeamAgent, error) {
	o, err := m.org.Org(ctx, teamID.String())
	if err != nil {
		return nil, err
	}
	return toTeamAgents(o.Agents), nil
}

// ProjectAgents resolves the agents of the project's OWN team (ISI-5107): the project id is a
// "namespace/name" slug whose namespace IS the team home namespace, so the roster reads that
// namespace directly — no Team-UID round trip. A slug with no namespace segment yields an empty
// roster rather than a fleet-wide read.
func (m mentionRoster) ProjectAgents(ctx context.Context, projectID string) ([]discussion.TeamAgent, error) {
	ns := projectNamespace(projectID)
	if ns == "" {
		return nil, nil
	}
	agents, err := m.org.NamespaceAgents(ctx, ns)
	if err != nil {
		return nil, err
	}
	return toTeamAgents(agents), nil
}

// AllAgents resolves the fleet-wide agent set (ADR-039): the admin @-mention composer can pull an
// agent from any squad into the room.
func (m mentionRoster) AllAgents(ctx context.Context) ([]discussion.TeamAgent, error) {
	agents, err := m.org.AllAgents(ctx)
	if err != nil {
		return nil, err
	}
	return toTeamAgents(agents), nil
}

// projectNamespace extracts the namespace segment of a "namespace/name" project slug (ISI-3982). The
// namespace IS the team home namespace, so it names the squad whose agents are dispatchable into the
// project. A slug without a "/" (or an empty namespace) yields "" — the caller treats that as no
// project team.
func projectNamespace(projectID string) string {
	i := strings.IndexByte(projectID, '/')
	if i <= 0 {
		return ""
	}
	return projectID[:i]
}

// toTeamAgents maps the apiserver org projection onto the discussion mention/roster seam shape.
func toTeamAgents(agents []apiserver.OrgAgent) []discussion.TeamAgent {
	out := make([]discussion.TeamAgent, 0, len(agents))
	for _, a := range agents {
		out = append(out, discussion.TeamAgent{Name: a.Name, Status: a.Status, Coordinator: hasCoordinatorRole(a)})
	}
	return out
}

// hasCoordinatorRole reports whether any of an agent's role badges is its Team's Coordinator role
// (ISI-5283 / ISI-5267 WS-2). The Team-admission webhook enforces at most one coordinator role per
// Team, so at most one roster agent carries it.
func hasCoordinatorRole(a apiserver.OrgAgent) bool {
	for _, r := range a.Roles {
		if r.Coordinator {
			return true
		}
	}
	return false
}

// rosterForMentions returns the mention roster seam, or nil when the org projection is unavailable
// (the cache-less boot shape — org is a nil apiserver.OrgReader). It MUST return a nil
// discussion.OrgReader rather than a non-nil mentionRoster wrapping the nil interface: the handler's
// `h.org != nil` guard would otherwise pass and then panic on m.org.Org(...) for every GET /mentions,
// breaking the documented ticket-only degrade.
func rosterForMentions(org apiserver.OrgReader) discussion.OrgReader {
	if org == nil {
		return nil
	}
	return mentionRoster{org}
}

// buildAuthService assembles the pkg/auth core (15.1): stores over the shared DSN,
// the HS256 JWT issuer, the per-IP login brake, and the 15.9 groupMapping seam.
func buildAuthService(ctx context.Context, db *sql.DB, cfg apiserver.Config) *auth.Service {
	key := apiserver.DecodeJWTKey(cfg.JWTSigningKey)
	if len(key) < 32 {
		// In-process auto-generation (ADR-033): acceptable for dev; sessions die on
		// restart. Helm 9.5 mounts the durable signing-key Secret in production.
		gen := auth.GenerateSigningKey()
		key = apiserver.DecodeJWTKey(gen)
		log.Printf("ksquad-apiserver: WARNING — no jwtSigningKey configured; auto-generated (sessions will not survive restarts; set auth.signingKeySecretRef / KSQUAD_JWT_SIGNING_KEY for production)")
	}
	issuer, err := auth.NewJWTIssuer(key, time.Duration(cfg.JWTTTLSeconds)*time.Second)
	if err != nil {
		log.Fatalf("ksquad-apiserver: jwt issuer: %v", err)
	}

	// Bound concurrent argon2id derivations (PR #90 review finding 2): each holds
	// 64 MiB; unbounded parallel logins would OOM the pod at the chart's memory limit.
	hashConcurrency := cfg.MaxHashConcurrency
	if hashConcurrency == 0 {
		hashConcurrency = 2
	}
	auth.SetHashConcurrency(hashConcurrency)

	// 15.9 seam: validate the groupMapping at startup so a bad chart value fails
	// fast. CONSUMPTION is deliberately absent here — groups arrive as IdP-asserted
	// claims inside the OIDC leg (15.9), never from a request body (PR #90 review
	// finding 3). ParseGroupMapping + groupmapping.go pin the contract meanwhile.
	if cfg.OidcGroupMapping != "" {
		if _, err := auth.ParseGroupMapping(cfg.OidcGroupMapping); err != nil {
			log.Fatalf("ksquad-apiserver: invalid oidcGroupMapping: %v", err)
		}
		log.Printf("ksquad-apiserver: oidc groupMapping config validated (consumed by the OIDC login leg, 15.9)")
	}

	limiter := auth.NewRateLimiter(cfg.LoginRateLimit, time.Duration(cfg.LoginRateWindowSeconds)*time.Second)
	users := auth.NewPostgresUserStore(db)
	sessions := auth.NewPostgresSessionStore(db)

	// Fail visible, not fatal: if the auth schema is not applied yet the routes
	// answer 500/501-shape errors while the rest of the host keeps serving.
	pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if _, err := users.Count(pingCtx); err != nil {
		log.Printf("ksquad-apiserver: WARNING — auth schema not queryable (%v); /auth routes will fail until db/migrations through 0008 are applied", err)
	}

	return auth.NewService(users, sessions, issuer, limiter, auth.ServiceConfig{
		SessionTTL: time.Duration(cfg.SessionTTLSeconds) * time.Second,
	})
}

// bootstrapUserStore is the narrow slice of auth.UserStore the credential
// reconcile needs — keyed on the configured username, not on table emptiness.
type bootstrapUserStore interface {
	ByUsername(ctx context.Context, username string) (*auth.User, error)
	Create(ctx context.Context, u *auth.User) error
	UpdatePassword(ctx context.Context, id uuid.UUID, passwordHash string) error
}

// bootstrapAdmin reconciles the documented install admin (15.2) from chart
// values / env. It builds the production store and delegates the decision to
// reconcileBootstrapAdmin (unit-tested against a fake).
func bootstrapAdmin(ctx context.Context, db *sql.DB, cfg apiserver.Config) {
	if cfg.BootstrapAdminUsername == "" || cfg.BootstrapAdminPassword == "" {
		return
	}
	reconcileBootstrapAdmin(ctx, auth.NewPostgresUserStore(db), cfg)
}

// reconcileBootstrapAdmin brings the configured admin credential into sync so a
// FRESH *or* UPGRADE install keeps a working documented login (ISI-4232). The
// old create-only path skipped whenever any user existed, so a persisted DB
// (users already present) whose configured password had diverged from the stored
// hash left the documented admin login broken with no recovery but manual user
// creation. The reconcile is keyed on the configured username:
//   - user absent            -> create (fresh-install path, unchanged behaviour);
//   - present, hash matches   -> no-op (idempotent; no rehash/rewrite per restart);
//   - present, hash diverged  -> UpdatePassword to the configured value.
//
// DECLARATIVE CONTRACT / footgun: while a bootstrap password is configured it is
// authoritative — an in-app password rotation that is not mirrored back to the
// value/secret is reset to the configured value on the next restart. The
// documented remedy stays "clear the bootstrap password after first login"; with
// this reconcile that guidance is load-bearing, not just hygiene. A deliberately
// deactivated admin is left deactivated — reconcile only touches the password.
func reconcileBootstrapAdmin(ctx context.Context, users bootstrapUserStore, cfg apiserver.Config) {
	existing, err := users.ByUsername(ctx, cfg.BootstrapAdminUsername)
	switch {
	case err == nil:
		if verr := auth.VerifyPassword(cfg.BootstrapAdminPassword, existing.PasswordHash); verr == nil {
			log.Printf("ksquad-apiserver: bootstrap admin %q already in sync (idempotent no-op)", cfg.BootstrapAdminUsername)
			return
		}
		hash, herr := auth.HashPassword(cfg.BootstrapAdminPassword)
		if herr != nil {
			log.Printf("ksquad-apiserver: bootstrap admin reconcile skipped — hash: %v", herr)
			return
		}
		if uerr := users.UpdatePassword(ctx, existing.ID, hash); uerr != nil {
			log.Printf("ksquad-apiserver: bootstrap admin %q password reconcile FAILED: %v", cfg.BootstrapAdminUsername, uerr)
			return
		}
		log.Printf("ksquad-apiserver: bootstrap admin %q password reconciled to the configured value — clear the bootstrap password now", cfg.BootstrapAdminUsername)
		return
	case errors.Is(err, auth.ErrNotFound):
		// fall through to create below
	default:
		log.Printf("ksquad-apiserver: bootstrap admin skipped — cannot probe user %q: %v", cfg.BootstrapAdminUsername, err)
		return
	}

	teamID, err := uuid.Parse(cfg.BootstrapAdminTeamID)
	if cfg.BootstrapAdminTeamID != "" && err != nil {
		// An explicitly-configured-but-malformed team id is an operator error:
		// fail loudly instead of silently inventing a random tenancy root
		// (PR #90 review).
		log.Fatalf("ksquad-apiserver: bootstrap admin teamId %q is not a uuid", cfg.BootstrapAdminTeamID)
	}
	if cfg.BootstrapAdminTeamID == "" {
		// No team configured: mint a fresh tenancy root for the install's first
		// admin (team_id has no FK; scope selection lands with 15.3 memberships).
		teamID = uuid.New()
		log.Printf("ksquad-apiserver: bootstrap admin team auto-generated %s (set KSQUAD_BOOTSTRAP_ADMIN_TEAM_ID to pin one)", teamID)
	}
	hash, err := auth.HashPassword(cfg.BootstrapAdminPassword)
	if err != nil {
		log.Printf("ksquad-apiserver: bootstrap admin skipped — hash: %v", err)
		return
	}
	u := &auth.User{
		Username: cfg.BootstrapAdminUsername, PasswordHash: hash,
		TeamID: teamID, GlobalRole: auth.RoleAdmin, // created_by stays NULL: the install-time seed
	}
	if err := users.Create(ctx, u); err != nil {
		log.Printf("ksquad-apiserver: bootstrap admin FAILED: %v", err)
		return
	}
	log.Printf("ksquad-apiserver: bootstrap admin %q created (principal %s) — clear the bootstrap password value now", u.Username, u.Principal)
}

// coordAuditWriter adapts the shared DB into the admin-mutation audit sink (§6.5,
// ADR-040: the append-only coord.audit_log). work_item_id stays NULL — these are
// platform user-admin events, not coord events; the log's append-only triggers
// cover them the same way. A failed append is logged loudly, never silently lost.
func coordAuditWriter(db *sql.DB) func(ctx context.Context, eventType, principal string, payload map[string]any) {
	return func(ctx context.Context, eventType, principal string, payload map[string]any) {
		data, err := json.Marshal(payload)
		if err != nil {
			log.Printf("ksquad-apiserver: audit %s: marshal payload: %v", eventType, err)
			return
		}
		if _, err := db.ExecContext(ctx, `
			INSERT INTO coord.audit_log (event_type, principal, payload)
			VALUES ($1, $2, $3)`, eventType, principal, data); err != nil {
			log.Printf("ksquad-apiserver: audit append FAILED for %s by %s: %v", eventType, principal, err)
		}
	}
}
