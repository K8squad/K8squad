/*
Copyright 2026 The K8squad Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// ksquad-operator is the epic-2/3 controller-manager: it hosts the Run
// reconciler that projects the durable coord reconcile_step onto Run.status
// (ISI-2655, Story 3.1), the Run DRIVE loop that advances that durable
// machine — warm-pool bind, A2A dispatch marker, artifact collect, the §5.3
// death/retry lap, and the 3.7 rate-limit pause/resume (ISI-2883) — the
// repo-sync mirror (11.1) and the Team tenancy reconciler (4.1).
//
// Leader election is ON by default (arch §5.2, AC4 availability): exactly one
// replica reconciles at a time, so a rolling restart or node loss fails over
// without two managers racing to patch the same Run.status. The fenced coord
// store (pkg/coord) is the durable guard against a zombie writer, but leader
// election keeps the steady state single-writer and avoids needless patch churn.
//
// The coord DSN gates the Run controllers (projector + driver) and repo-sync:
// without one the operator still elects and serves probes (e.g. a probe-only
// smoke deploy before the DB is provisioned).
package main

import (
	"context"
	"database/sql"
	"encoding/base64"
	"flag"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib" // database/sql driver "pgx" for the coord pool

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	agentmesh "github.com/K8sAgentMesh/K8sAgentMesh/mesh"
	ksquadv1alpha1 "github.com/K8squad/K8squad/api/v1alpha1"
	clienta2a "github.com/K8squad/K8squad/internal/a2a"
	"github.com/K8squad/K8squad/internal/buildbrowser/exportjob"
	"github.com/K8squad/K8squad/internal/cifailuredispatch"
	"github.com/K8squad/K8squad/internal/discussion"
	"github.com/K8squad/K8squad/internal/execmemdispatch"
	"github.com/K8squad/K8squad/internal/issuedispatch"
	"github.com/K8squad/K8squad/internal/memory"
	"github.com/K8squad/K8squad/internal/mentiondispatch"
	"github.com/K8squad/K8squad/internal/reviewdispatch"
	"github.com/K8squad/K8squad/internal/runsource"
	wire "github.com/K8squad/K8squad/pkg/a2a"
	cifailure "github.com/K8squad/K8squad/pkg/controller/cifailure"
	"github.com/K8squad/K8squad/pkg/controller/contextsource"
	credentialctrl "github.com/K8squad/K8squad/pkg/controller/credential"
	finalizeexport "github.com/K8squad/K8squad/pkg/controller/finalizeexport"
	goldenpath "github.com/K8squad/K8squad/pkg/controller/goldenpath"
	issuetrigger "github.com/K8squad/K8squad/pkg/controller/issuetrigger"
	mcpserverctrl "github.com/K8squad/K8squad/pkg/controller/mcpserver"
	otelgate "github.com/K8squad/K8squad/pkg/controller/otelgate"
	projectpvc "github.com/K8squad/K8squad/pkg/controller/projectpvc"
	reposync "github.com/K8squad/K8squad/pkg/controller/reposync"
	reviewtrigger "github.com/K8squad/K8squad/pkg/controller/reviewtrigger"
	runctrl "github.com/K8squad/K8squad/pkg/controller/run"
	rundrive "github.com/K8squad/K8squad/pkg/controller/rundrive"
	teamctrl "github.com/K8squad/K8squad/pkg/controller/team"
	"github.com/K8squad/K8squad/pkg/coord"
	"github.com/K8squad/K8squad/pkg/issuesync"
	"github.com/K8squad/K8squad/pkg/mcpauthtoken"
	"github.com/K8squad/K8squad/pkg/mesh"
	networkpkg "github.com/K8squad/K8squad/pkg/networkpolicy"
	"github.com/K8squad/K8squad/pkg/recallhealth"
	"github.com/K8squad/K8squad/pkg/scm"
	"github.com/K8squad/K8squad/pkg/scmwriteback"
	"github.com/K8squad/K8squad/pkg/taskio"
	"github.com/K8squad/K8squad/pkg/telemetry"
	"github.com/K8squad/K8squad/pkg/telemetry/cphealth"
	"github.com/K8squad/K8squad/pkg/telemetry/otelcr"
	"github.com/K8squad/K8squad/pkg/telemetry/scmmetrics"
	"github.com/K8squad/K8squad/pkg/telemetry/toolusage"
	"github.com/K8squad/K8squad/pkg/toolchain"
	kubepool "github.com/K8squad/K8squad/pkg/warmpool"
	workspacepkg "github.com/K8squad/K8squad/pkg/workspace"
)

// leaderElectionID is the ConfigMap/Lease name the manager coordinates on. It is
// binary-specific so the operator never contends with another ksquad manager.
const leaderElectionID = "ksquad-operator.ksquad.io"

// defaultSystemNamespace is where an OTelConfig auth Secret without an explicit
// namespace is resolved. Overridable via $POD_NAMESPACE (the downward-API value
// a pod is given, stamped by the chart), so the operator resolves Secrets in its
// own namespace. The literal matches the chart of record's namespace
// ("k8squad-system"); the old value ("ksquad-system", no "8") had drifted from
// the chart, so an unset POD_NAMESPACE resolved the Dynatrace auth Secret in a
// non-existent namespace and every signal silently fell back to stdout
// (ISI-4102/ISI-4146; same drift fixed for the Team reconciler below).
const defaultSystemNamespace = "k8squad-system"

// resolveTelemetryOptions performs the ONE-SHOT (restart-scoped, W6) read of the
// cluster-scoped OTelConfig CR and folds its per-signal routing into opts before
// telemetry.Setup runs. It is fail-open by contract (C-AC2/C-AC3): any failure
// — no client, no CR, a denied/missing Secret — leaves the affected signal(s)
// on the stdout default and NEVER fatals the operator. Auth token values are
// never logged; only signal names and Secret-scoped errors are.
func resolveTelemetryOptions(ctx context.Context, cfg *rest.Config, opts *telemetry.Options) {
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		// No reader ⇒ can't source the CR; keep the stdout default (never fatal).
		ctrl.Log.Info("telemetry spine: unable to build OTelConfig reader; exporting to stdout", "err", err.Error())
		return
	}

	var list ksquadv1alpha1.OTelConfigList
	if err := c.List(ctx, &list); err != nil {
		ctrl.Log.Info("telemetry spine: unable to list OTelConfig; exporting to stdout", "err", err.Error())
		return
	}
	cr := otelcr.Pick(list.Items)
	if cr == nil {
		ctrl.Log.Info("telemetry spine: no OTelConfig; exporting to stdout")
		return
	}

	systemNamespace := os.Getenv("POD_NAMESPACE")
	if systemNamespace == "" {
		systemNamespace = defaultSystemNamespace
	}

	res := otelcr.Resolve(ctx, cr, secretGetter{c: c}, systemNamespace)
	opts.Traces = res.Traces
	opts.Metrics = res.Metrics
	opts.Logs = res.Logs
	for _, se := range res.Errors {
		// The error is Secret-scoped and carries no token VALUE (C-AC3); the
		// signal falls back to stdout and the operator continues.
		ctrl.Log.Info("telemetry spine: signal falling back to stdout",
			"signal", se.Signal, "err", se.Err.Error())
	}
	ctrl.Log.Info("telemetry spine: OTelConfig applied (restart-scoped, W6)",
		"otelconfig", cr.Name,
		"traces", res.Traces != nil, "metrics", res.Metrics != nil, "logs", res.Logs != nil)
}

// envOTLPSignalExport builds a *telemetry.SignalExport from the standard
// OTEL_EXPORTER_OTLP_ENDPOINT / OTEL_EXPORTER_OTLP_PROTOCOL env the Helm chart
// injects on every control-plane workload (see the "k8squad.otelEnv" helper).
// It returns nil when no endpoint is set, so a deployment that leaves the env
// unset keeps the stdout default. Protocol defaults to "grpc" (the observability
// gateway's OTLP port) when unset. The endpoint is passed through verbatim: the
// spine's parseGRPCEndpoint strips an http:// scheme and dials the in-cluster
// gateway insecurely.
// stampSandboxProxyEnv reads the NAMESPACED KSQUAD_SANDBOX_*_PROXY vars from
// the operator's own env and returns the pod-env entries to stamp on every
// sandbox pod plus whether a forward-proxy endpoint was stamped. Values are
// TRIMMED before both the emptiness check and the stamp: the in-pod consumer
// (pkg/shim.agentProxyEnv) trims values and drops anything that trims empty,
// so a whitespace-only operator env value is NOT a stamped proxy and must not
// silence the ISI-7691 startup warning (ISI-7691 review H1).
func stampSandboxProxyEnv(getenv func(string) string) (vars []corev1.EnvVar, proxied bool) {
	for _, name := range []string{
		"KSQUAD_SANDBOX_HTTPS_PROXY",
		"KSQUAD_SANDBOX_HTTP_PROXY",
		"KSQUAD_SANDBOX_NO_PROXY",
	} {
		v := strings.TrimSpace(getenv(name))
		if v == "" {
			continue
		}
		vars = append(vars, corev1.EnvVar{Name: name, Value: v})
		if name != "KSQUAD_SANDBOX_NO_PROXY" {
			proxied = true
		}
	}
	return vars, proxied
}

// finalizeExportConfigFromEnv projects the operator env onto the ISI-8621 finalize-export config,
// mirroring the reader-pod flag idiom (internal/apiserver/config.go). The whole reconciler is inert
// with Enabled false (the default): KSQUAD_FINALIZE_EXPORT_ENABLED must be an explicit truthy value to
// opt in, and the S3-capable export image + Secret come from env so the control plane carries no S3
// coordinates in code.
func finalizeExportConfigFromEnv(getenv func(string) string) exportjob.Config {
	cfg := exportjob.Config{
		ExportImage:    strings.TrimSpace(getenv("KSQUAD_FINALIZE_EXPORT_IMAGE")),
		RustfsEndpoint: strings.TrimSpace(getenv("KSQUAD_FINALIZE_EXPORT_RUSTFS_ENDPOINT")),
		S3SecretName:   strings.TrimSpace(getenv("KSQUAD_FINALIZE_EXPORT_S3_SECRET")),
		Namespace:      strings.TrimSpace(getenv("KSQUAD_FINALIZE_EXPORT_NAMESPACE")),
	}
	if v := strings.TrimSpace(getenv("KSQUAD_FINALIZE_EXPORT_ENABLED")); v != "" && v != "false" && v != "0" {
		cfg.Enabled = true
	}
	return cfg
}

func envOTLPSignalExport(getenv func(string) string) *telemetry.SignalExport {
	endpoint := strings.TrimSpace(getenv("OTEL_EXPORTER_OTLP_ENDPOINT"))
	if endpoint == "" {
		return nil
	}
	protocol := strings.TrimSpace(getenv("OTEL_EXPORTER_OTLP_PROTOCOL"))
	if protocol == "" {
		protocol = "grpc"
	}
	return &telemetry.SignalExport{Protocol: protocol, Endpoint: endpoint}
}

// applyEnvOTLPFallback fills each signal the OTelConfig CR left on the stdout
// default (nil) with the env-derived OTLP target, if one is configured. The CR
// keeps precedence: a signal the CR already routed is untouched, so declarative
// routing (e.g. a direct-to-Dynatrace signal) still wins. Each filled signal
// gets its own copy so the three never alias. It returns the names of the
// signals it filled, for logging.
//
// This is what makes the chart-injected OTEL_EXPORTER_OTLP_* env actually
// export. Before ISI-4102 the spine read ONLY the OTelConfig CR, so any signal
// the CR did not route — including when the CR was absent or its auth Secret
// failed to resolve (fail-open, C-AC3) — fell back to stdout *silently* and the
// operator's telemetry never left the pod. This closes that silent gap.
func applyEnvOTLPFallback(opts *telemetry.Options, env *telemetry.SignalExport) []string {
	if env == nil {
		return nil
	}
	var filled []string
	if opts.Traces == nil {
		se := *env
		opts.Traces = &se
		filled = append(filled, "traces")
	}
	if opts.Metrics == nil {
		se := *env
		opts.Metrics = &se
		filled = append(filled, "metrics")
	}
	if opts.Logs == nil {
		se := *env
		opts.Logs = &se
		filled = append(filled, "logs")
	}
	return filled
}

// secretGetter adapts the kube client to otelcr.SecretGetter: it reads a
// corev1.Secret and returns one key's bytes, erroring when the Secret or the key
// is absent. The returned error never contains the value.
type secretGetter struct{ c client.Client }

func (g secretGetter) Get(ctx context.Context, namespace, name, key string) ([]byte, error) {
	var sec corev1.Secret
	if err := g.c.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, &sec); err != nil {
		return nil, err
	}
	v, ok := sec.Data[key]
	if !ok {
		return nil, fmt.Errorf("key %q not present in secret", key)
	}
	return v, nil
}

// decodeSigningKey mirrors internal/apiserver.decodeKeyBytes: accept a raw or
// base64-encoded HS256 key so the operator and the apiserver read the SAME
// KSQUAD_JWT_SIGNING_KEY value identically (a shared Secret mints and verifies
// the run-scoped task-io token). A too-short/invalid value is handed through
// verbatim so taskio.NewMinter rejects it loudly (< 32 bytes).
func decodeSigningKey(key string) []byte {
	if raw, err := base64.RawStdEncoding.DecodeString(key); err == nil && len(raw) >= 32 {
		return raw
	}
	if raw, err := base64.StdEncoding.DecodeString(key); err == nil && len(raw) >= 32 {
		return raw
	}
	return []byte(key)
}

var scheme = runtime.NewScheme()

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(ksquadv1alpha1.AddToScheme(scheme))
}

// activeRunSnapshots returns the ActiveRuns callback for the runs.active gauge
// (ISI-4384/WS-E). It lists the Run informer cache (in-memory, non-blocking —
// safe on the metric collection path) and buckets every non-terminal Run by
// (phase, team). Terminal Runs are excluded: "active" means in-flight, and
// including them would let the series accrue succeeded/failed counts until GC.
// Cardinality stays bounded — phase is the fixed §8 enum, team is the tenant set.
func activeRunSnapshots(cl client.Client) func(context.Context) []cphealth.RunSnapshot {
	return func(ctx context.Context) []cphealth.RunSnapshot {
		var runs ksquadv1alpha1.RunList
		if err := cl.List(ctx, &runs); err != nil {
			return nil // transient cache miss: report no buckets, never a wrong count
		}
		type key struct{ phase, team string }
		counts := map[key]int64{}
		for i := range runs.Items {
			r := &runs.Items[i]
			phase := string(r.Status.Phase)
			if phase == "" {
				phase = string(ksquadv1alpha1.RunPhasePending) // unprojected == just admitted
			}
			switch ksquadv1alpha1.RunPhase(phase) {
			case ksquadv1alpha1.RunPhaseSucceeded,
				ksquadv1alpha1.RunPhaseFailed,
				ksquadv1alpha1.RunPhaseCancelled:
				continue // terminal: not active
			}
			counts[key{phase: phase, team: r.Spec.TeamRef.Name}]++
		}
		out := make([]cphealth.RunSnapshot, 0, len(counts))
		for k, n := range counts {
			out = append(out, cphealth.RunSnapshot{Phase: k.phase, Team: k.team, Count: n})
		}
		return out
	}
}

// dependencyProbes builds the ksquad.dependency.up probe set (ISI-4384/WS-E):
// real liveness of the operator's hard dependencies, not just its own healthz
// ping. postgres uses the coord pool's Ping; apiserver GETs /readyz through the
// authenticated rest client; nats does a plain TCP dial of $KSQUAD_NATS_URL
// (absent URL ⇒ no nats probe, so we never report a misleading "down");
// gateway (ISI-6010 P1.4b) probes the MeshIngress health endpoint.
func dependencyProbes(cfg *rest.Config, db *sql.DB) []cphealth.Dependency {
	deps := []cphealth.Dependency{
		{Name: "postgres", Probe: func(ctx context.Context) bool { return db.PingContext(ctx) == nil }},
		{Name: "apiserver", Probe: apiServerProbe(cfg)},
	}
	if raw := os.Getenv("KSQUAD_NATS_URL"); raw != "" {
		deps = append(deps, cphealth.Dependency{Name: "nats", Probe: natsDialProbe(raw)})
	}
	// Gateway dependency (ISI-6010 P1.4b): only when the mesh is enabled
	// (KSQUAD_MESH_TEAMS set and non-empty). The probe hits the MeshIngress
	// health endpoint which verifies the registry is reachable.
	if teams := rundrive.MeshTeamSetFromEnv(os.Getenv); len(teams) > 0 {
		deps = append(deps, cphealth.Dependency{Name: "gateway", Probe: meshIngressProbe(os.Getenv)})
	}
	return deps
}

// apiServerProbe returns a probe that GETs the apiserver's /readyz endpoint over
// the operator's own authenticated transport. A build failure for the client
// yields an always-down probe rather than a panic.
func apiServerProbe(cfg *rest.Config) func(context.Context) bool {
	hc, err := rest.HTTPClientFor(cfg)
	if err != nil {
		return func(context.Context) bool { return false }
	}
	url := strings.TrimRight(cfg.Host, "/") + "/readyz"
	return func(ctx context.Context) bool {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return false
		}
		resp, err := hc.Do(req)
		if err != nil {
			return false
		}
		defer resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	}
}

// natsDialProbe returns a probe that opens a bounded TCP connection to the NATS
// URL's host:port. A dial is a sufficient liveness signal without pulling the
// NATS client into the operator, and a bad/unparseable URL is treated as down.
func natsDialProbe(raw string) func(context.Context) bool {
	u, err := url.Parse(raw)
	host := ""
	if err == nil {
		host = u.Host
	}
	if host == "" {
		return func(context.Context) bool { return false }
	}
	if u.Port() == "" {
		host = net.JoinHostPort(host, "4222") // NATS default client port
	}
	return func(ctx context.Context) bool {
		var d net.Dialer
		conn, err := d.DialContext(ctx, "tcp", host)
		if err != nil {
			return false
		}
		_ = conn.Close()
		return true
	}
}

// meshIngressProbe returns a probe that GETs the MeshIngress /health endpoint.
// The address defaults to :8090 (KSQUAD_SUPERVISOR_INGRESS_ADDR).
func meshIngressProbe(getenv func(string) string) func(context.Context) bool {
	addr := getenv("KSQUAD_SUPERVISOR_INGRESS_ADDR")
	if addr == "" {
		addr = ":8090"
	}
	url := "http://" + strings.TrimLeft(addr, ":") + "/mesh/health"
	return func(ctx context.Context) bool {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return false
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return false
		}
		defer resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	}
}

func main() {
	var metricsAddr, probeAddr, coordDSN string
	var enableLeaderElection bool
	var leaseSeconds, renewSeconds, retrySeconds int
	flag.StringVar(&metricsAddr, "metrics-bind-address", ":8080", "Address the metrics endpoint binds to.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "Address the health/readiness probes bind to.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", true,
		"Enable leader election for controller manager. Ensures a single active reconciler (AC4).")
	// ISI-8035: leader-election timing must ride out transient kube-apiserver
	// lease-renewal timeouts (on 2026-11-30 the k8squad-test operator lost
	// leadership twice under the client-go 15s/10s/2s defaults and the exit
	// killed active run-follow goroutines mid-run). A longer lease, renew
	// deadline and retry cadence buys the renewer enough attempts that an
	// apiserver blip lapses nothing; values stay flag-tunable per cluster.
	flag.IntVar(&leaseSeconds, "leader-elect-lease-seconds", 45,
		"Leader election LeaseDuration in seconds (must exceed renew deadline + 2x retry).")
	flag.IntVar(&renewSeconds, "leader-elect-renew-seconds", 30,
		"Leader election RenewDeadline in seconds; tolerated apiserver outage window before leadership lapses.")
	flag.IntVar(&retrySeconds, "leader-elect-retry-seconds", 5,
		"Leader election RetryPeriod in seconds between lease renewal attempts.")
	flag.StringVar(&coordDSN, "coord-dsn", os.Getenv("DATABASE_URL"),
		"Coordination Postgres DSN (defaults to $DATABASE_URL). When empty, the Run reconciler is not registered.")
	opts := zap.Options{Development: false}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

	// One signal context drives the whole process: the OTel spine flushes on it,
	// and the manager stops on it. (ctrl.SetupSignalHandler must be called once.)
	ctx := ctrl.SetupSignalHandler()

	// One rest.Config drives both the one-shot OTelConfig read below and the
	// manager, so they agree on the cluster/credentials.
	cfg := ctrl.GetConfigOrDie()
	// ISI-8035: client-go default QPS=5/Burst=10 starves lease renewals when
	// reconciler bursts queue on the same rest.Config, surfacing as
	// lease-renewal timeouts against a reachable apiserver. Raise the shared
	// budget; explicit embedder limits win.
	if cfg.QPS <= 0 {
		cfg.QPS = 40
	}
	if cfg.Burst <= 0 {
		cfg.Burst = 80
	}

	// Install the OpenTelemetry spine (ISI-2915/ISI-3103): W3C propagation, a
	// TracerProvider so every Run drive pass is one span, and the otelslog bridge
	// so structured logs carry trace_id/span_id.
	//
	// Per-signal export target (ISI-3620, Story C): stdout stays the default, and
	// each signal opts into OTLP from the cluster-scoped OTelConfig CR.
	//
	// W6 (restart-scoped read, ratified by Architect Winston, C-AC4): the CR is
	// read EXACTLY ONCE here at process start. A CR change therefore requires an
	// operator rollout to take effect — this is the agreed v1 design; there is
	// deliberately no live watch/reconcile of the routing. Story D's reconciler
	// owns OTelConfig.status; live re-read is a deferred follow-up.
	telemetryOpts := telemetry.Options{ServiceName: "ksquad-operator"}
	resolveTelemetryOptions(ctx, cfg, &telemetryOpts)

	// Env-based OTLP fallback (ISI-4102): the Helm chart injects
	// OTEL_EXPORTER_OTLP_* on every workload pointing at the observability
	// gateway, but the spine above reads ONLY the OTelConfig CR — so a signal the
	// CR did not route (absent CR, unset signal, or an auth Secret that failed to
	// resolve) fell back to stdout *silently* and the operator's telemetry never
	// left the pod. Fold the env endpoint in for any signal still on stdout; the
	// CR keeps precedence for signals it already routed.
	envExport := envOTLPSignalExport(os.Getenv)
	filled := applyEnvOTLPFallback(&telemetryOpts, envExport)
	if len(filled) > 0 {
		ctrl.Log.Info("telemetry spine: env OTEL_EXPORTER_OTLP_* fallback applied for stdout signals",
			"signals", strings.Join(filled, ","),
			"endpoint", os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT"))
	} else if envExport != nil {
		ctrl.Log.Info("telemetry spine: env OTEL_EXPORTER_OTLP_* configured but no signals needed fallback (OTelConfig configured all signals)")
	} else {
		ctrl.Log.Info("telemetry spine: no env OTEL_EXPORTER_OTLP_* fallback configured (OTelConfig may provide routing)")
	}

	_, otelShutdown, err := telemetry.Setup(ctx, telemetryOpts)
	if err != nil {
		ctrl.Log.Error(err, "unable to initialize OpenTelemetry spine")
		os.Exit(1)
	}
	defer func() {
		// Flush on a fresh bounded context: the signal ctx is already cancelled
		// by the time the manager returns, and Shutdown must still drain buffers.
		flushCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := otelShutdown(flushCtx); err != nil {
			ctrl.Log.Error(err, "OpenTelemetry shutdown")
		}
	}()

	leaseDuration, renewDeadline, retryPeriod, err := leaderElectionTiming(leaseSeconds, renewSeconds, retrySeconds)
	if err != nil {
		ctrl.Log.Error(err, "invalid leader-election timing flags")
		os.Exit(1)
	}
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: metricsAddr},
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         enableLeaderElection,
		LeaderElectionID:       leaderElectionID,
		// ISI-8035: explicit lease timing (see flags above) instead of the
		// 15s/10s/2s client-go defaults.
		LeaseDuration: &leaseDuration,
		RenewDeadline: &renewDeadline,
		RetryPeriod:   &retryPeriod,
	})
	if err != nil {
		ctrl.Log.Error(err, "unable to start manager")
		os.Exit(1)
	}

	// The Run reconciler projects the durable coord reconcile_step onto Run.status
	// (ISI-2655 slice-3). Its StepSource is the read-only coord.ReconcileStepReader
	// over the coordination Postgres. Registration is gated on a DSN: without one
	// the reconciler has no source and would panic on the first Run event, so the
	// operator still elects and serves probes but does not register the controller
	// (e.g. a probe-only smoke deploy before the DB is provisioned).
	// The A2A dispatch feed (ISI-3352) is built inside the coord-DSN branch
	// below; the shutdown drain at the tail needs it in this scope.
	var a2aDispatcher *clienta2a.Dispatcher
	if coordDSN == "" {
		ctrl.Log.Info("Run reconciler not registered: no coord DSN (set --coord-dsn or $DATABASE_URL)")
	} else {
		db, err := sql.Open("pgx", coordDSN)
		if err != nil {
			ctrl.Log.Error(err, "unable to open coord Postgres pool")
			os.Exit(1)
		}
		// sql.Open is lazy; per-reconcile read failures surface through the
		// StepSource error and requeue rather than crashing the manager.
		// Epic B (ISI-3286): the Run reconciler also converges the per-Run
		// toolchain RBAC union (per-Run Role bound to the managed
		// ksquad-agent SA, released at terminal phase) and records the
		// grant on Run.status. Platform config (cluster-catalog namespace,
		// cluster-scope opt-in) comes from the deployment env the Helm
		// chart sets.
		// Epic C (ISI-3287): the Run reconciler also resolves the Run's
		// capability envelope pre-dispatch, stamps the immutable
		// Run.status.capabilityManifest and projects the MCP IR ConfigMap
		// the runtime adapters consume (ADR-044).
		// Story S1 (ISI-3600): the §8.5 context assembler's first production
		// caller. One Deps bundle over the coord pool + Project CRD client is
		// shared by the reconciler (which assembles + pins the snapshot at
		// Claiming → Running) and the dispatcher (which re-reads the pinned
		// snapshot to inject env.SystemContext — seam A, deterministic
		// resume).
		//
		// Fresh-recall query seam (ISI-3607): coord + memory share one Postgres
		// (schemas coord/memory), so the operator's coord DSN reaches the memory
		// schema. Wiring the §6.6 memory ReadService here populates the
		// untrusted-recall tier on FIRST drive (the fresh relevance arm), not
		// just on resume. Best-effort: a memory store that will not open
		// (pgvector absent, migration gap) leaves Deps.Memory nil and the recall
		// tier empty rather than crashing the operator — the same tolerant
		// posture the memory service's own indexers take.
		ctxDeps := contextsource.Deps{DB: db, Client: mgr.GetClient()}
		memCfg := memory.Config{
			DatabaseURL:      coordDSN,
			EmbedderEndpoint: os.Getenv("KSQUAD_MEMORY_EMBEDDER_ENDPOINT"),
			EmbedderModel:    os.Getenv("KSQUAD_MEMORY_EMBEDDER_MODEL"),
		}
		// ISI-7228 GAP-5 (ISI-7233): recall degradation — a store that will
		// not open, the HashingEmbedder fallback, an assembly whose recall
		// tier comes back empty (ticked from contextsource) — is fail-open by
		// design and until now SILENT. Register the bounded
		// ksquad_recall_degraded instruments on the manager registry (the
		// operator /metrics endpoint) so the state is operator-visible.
		// Observability only; no behavior change to recall itself.
		recallhealth.Register(metrics.Registry)
		// WS-B2 golden-path projection seams (ISI-8438): when the store opens, the
		// same *memory.PgVectorStore backs both the control-plane-only WriteService
		// (the SOLE writer of the trusted golden_path kind) and the supersede
		// companion the goldenpath reconciler binds below. Both stay nil when the
		// store does not open, so the reconciler is simply not registered — the same
		// fail-open posture as untrusted recall.
		var goldenPathWriter goldenpath.RuleWriter
		var goldenPathSuperseder goldenpath.RuleSuperseder
		memCtx, memCancel := context.WithTimeout(ctx, 30*time.Second)
		if memStore, memErr := memory.Open(memCtx, memCfg); memErr != nil {
			ctrl.Log.Error(memErr, "memory recall disabled: memory store unavailable (untrusted-recall tier stays empty)")
			recallhealth.Boot(recallhealth.ReasonMemoryOpenFailed)
		} else {
			ctxDeps.Memory = memory.NewReadService(memStore, memory.NewEmbedder(memCfg))
			// ISI-8435 WS-C READ arm (ISI-8594): the trusted project-rules tier's
			// resolver. The same open store that backs the golden-path WRITE arm
			// (writer + superseder below) backs the read: this resolves a project's
			// CURRENT trusted golden_path rules (provenance-fenced, project-keyed,
			// invalidated_at IS NULL) into the assembler's trusted tier. Nil when the
			// store does not open — the trusted tier stays empty, the same fail-open
			// tolerance as the untrusted-recall tier above.
			ctxDeps.GoldenPath = memory.NewGoldenPathReadService(memStore)
			goldenPathWriter = memory.NewWriteService(memStore, memory.NewEmbedder(memCfg))
			goldenPathSuperseder = memStore
			ctrl.Log.Info("memory recall wired (fresh + pinned arms); golden-path trusted tier wired (read arm)", "embedderEndpoint", memCfg.EmbedderEndpoint)
			if memCfg.EmbedderEndpoint == "" {
				recallhealth.Boot(recallhealth.ReasonEmbedderFallback)
			}
		}
		memCancel()
		// ISI-4384 / WS-E (ADR-0021 D5): register the control-plane health
		// instruments on the operator's OTel meter. This is also the fix for
		// the "operator meter has no instruments" gap (ISI-4102/4128): until
		// now nothing ever created an instrument on telemetry.Meter(), so the
		// OTLP metrics leg exported nothing. runs.active buckets the Run cache
		// by (phase, team); dependency.up probes postgres/nats/apiserver off
		// the collection path; the driver + projector below record reconcile
		// latency/errors through Health. Best-effort: a registration failure
		// degrades to no health metrics, never a dead operator.
		health, herr := cphealth.Register(telemetry.Meter(), cphealth.Options{
			ActiveRuns:   activeRunSnapshots(mgr.GetClient()),
			Dependencies: dependencyProbes(cfg, db),
		})
		if herr != nil {
			ctrl.Log.Error(herr, "control-plane health metrics disabled (Register failed)")
			health = nil
		} else if err := mgr.Add(health); err != nil {
			ctrl.Log.Error(err, "control-plane dependency prober not scheduled (metrics still export last-known state)")
		}

		// Shared per-transition kick channel (ISI-4381 Option A): the driver
		// pushes a Run onto it on every committed durable step advance and the
		// status projector watches it, so intermediate phases are projected at
		// once instead of waiting for the projector's non-terminal resync.
		phaseKicks := make(chan event.TypedGenericEvent[client.Object], 128)
		// S3 finalize-window hold (ADR-0020 §2.4, ISI-4403): the projector reads the
		// durable a2a follow-settlement marker (migration 0019) so phase=Succeeded/
		// Failed reflects true agent-done, not just the §6.4 step going terminal.
		phaseSettleReader, err := coord.NewProdSettleReader(db)
		if err != nil {
			ctrl.Log.Error(err, "unable to bind settlement reader for Run status projection")
			os.Exit(1)
		}
		assembler := runctrl.NewAssembler(mgr.GetClient(), toolchain.PlatformConfigFromEnv())
		// ADR-0024a S3 (ISI-4869): mint per-run authoring capability tokens with
		// the SAME shared HS256 key cmd/memory verifies with (KSQUAD_JWT_SIGNING_KEY,
		// D2 option (a)) — one configured Secret covers mint (operator) and verify
		// (memory). Absent/invalid key ⇒ nil minter ⇒ no token minted or projected;
		// the built-in authoring endpoint carries no credential and the memory edge
		// serves authoring on the trusted BFF header path only (S3 inert, symmetric
		// with cmd/memory's own degrade).
		if raw := os.Getenv("KSQUAD_JWT_SIGNING_KEY"); raw != "" {
			if m, merr := mcpauthtoken.NewMinter(decodeSigningKey(raw), 0); merr != nil {
				ctrl.Log.Error(merr, "run authoring-token minter disabled: KSQUAD_JWT_SIGNING_KEY invalid (granted agents get no authoring token)")
			} else {
				assembler.Minter = m
			}
		}
		if err := (&runctrl.Reconciler{
			Source:     coord.NewReconcileStepReader(db),
			Settlement: phaseSettleReader,
			// ISI-7498 WS-A: name the concrete terminal-failure cause on the Run's
			// Ready condition (same coord settle reader — it owns the a2a outcome +
			// gone-sandbox reason reads).
			FailureCause:      phaseSettleReader,
			RBAC:              runctrl.NewRBACRenderer(mgr.GetClient(), toolchain.PlatformConfigFromEnv()),
			Assembler:         assembler,
			ContextAssemblers: ctxDeps,
			Health:            health,
			PhaseKicks:        phaseKicks,
			// WS-2 of ISI-5744 (ISI-5749): append a durable row on each committed
			// Run phase change so the fleet "runs by status over time" series has an
			// in-cluster history to reconstruct from (ADR-0032). Over the same coord
			// pool as the step/settlement readers.
			PhaseJournal: newRunPhaseJournalAdapter(db),
		}).SetupWithManager(mgr); err != nil {
			ctrl.Log.Error(err, "unable to set up Run reconciler")
			os.Exit(1)
		}

		// WS-B2 golden-path projection (ISI-8438, parent ISI-8434): project every
		// Project's spec.goldenPath ruleset into the consuming teams' TRUSTED
		// golden_path facts so WS-C can inject them as the trusted recall tier.
		// Registered only when the memory store opened (both seams are the same
		// *memory.PgVectorStore) — otherwise there is nowhere to project, matching
		// the fail-open posture of the recall wiring above. The control-plane
		// WriteService is the SOLE writer of the kind; the agent memory_write tool
		// rejects golden_path by construction (ISI-8434 write-fence).
		if goldenPathWriter != nil && goldenPathSuperseder != nil {
			if err := goldenpath.NewReconciler(mgr.GetClient(), goldenPathWriter, goldenPathSuperseder).SetupWithManager(mgr); err != nil {
				ctrl.Log.Error(err, "unable to set up golden-path projection reconciler")
				os.Exit(1)
			}
		} else {
			ctrl.Log.Info("golden-path projection disabled: memory store unavailable (trusted golden_path tier stays empty)")
		}

		// ISI-8621 (ISI-8596 Option A): finalize-export writer-Job orchestration.
		// On an agentsubstrate (vanilla substrate) Run reaching terminal success,
		// the finalized workspace tree lives in the external ate-snapshots RustFS
		// S3 bucket, not on the per-Project PVC. This reconciler reads a coord
		// ate-snapshot pointer (runsource.PostgresAteSnapshotStore over the same
		// coord pool) and, when present (the agentsubstrate case; absent ⇒ inhouse
		// no-op), launches a short-lived writer Job from a config-supplied
		// S3-capable export image with the Project PVC mounted RW. The
		// control-plane binary stays S3-free: all object storage lives in the
		// export image. FLAG-GATED (KSQUAD_FINALIZE_EXPORT_ENABLED, default false)
		// so the lane ships dark until ops opt in.
		finalizeExportCfg := finalizeExportConfigFromEnv(os.Getenv)
		if finalizeExportCfg.Enabled {
			ateSnapshotStore, aerr := runsource.NewPostgresAteSnapshotStore(db)
			if aerr != nil {
				ctrl.Log.Error(aerr, "unable to bind ate-snapshot store for finalize-export")
				os.Exit(1)
			}
			if err := (&finalizeexport.Reconciler{
				Client: mgr.GetClient(),
				Store:  ateSnapshotStore,
				Config: finalizeExportCfg,
			}).SetupWithManager(mgr); err != nil {
				ctrl.Log.Error(err, "unable to set up finalize-export reconciler")
				os.Exit(1)
			}
		} else {
			ctrl.Log.Info("finalize-export disabled: KSQUAD_FINALIZE_EXPORT_ENABLED not set (agentsubstrate runs serve snapshot-only until opt-in)")
		}

		// ISI-8195 (durable fix for ISI-8174 Option 1): the terminal-run TTL
		// reaper. Terminal runs.ksquad.io (Succeeded/Failed/Cancelled) are
		// absorbing — the status projector never requeues them — so without a
		// reaper they are immortal in etcd, and unbounded accumulation is what
		// starved the shared test cluster's etcd past its leader-election lease
		// deadline (ISI-8171). The reaper sweeps on a ticker and deletes
		// terminal Runs past their TTL: the operator default
		// (KSQUAD_RUN_TTL_SECONDS, 24h — the same retention the ISI-8174
		// stopgap enforced), overridable per Run via the
		// ksquad.io/run-ttl-seconds annotation ("0" opts a Run out). It never
		// touches non-terminal Runs. Leader-gated like every other Runnable.
		reaperCfg := runctrl.ReaperConfigFromEnv(os.Getenv)
		if err := mgr.Add(&runctrl.Reaper{
			Client:     mgr.GetClient(),
			DefaultTTL: reaperCfg.DefaultTTL,
			Interval:   reaperCfg.Interval,
		}); err != nil {
			ctrl.Log.Error(err, "unable to schedule the terminal-run TTL reaper")
			os.Exit(1)
		}

		// The Run DRIVE loop (Story 3.1/3.2/3.7, ISI-2883): advances the
		// durable reconcile machine for every Run CR — level-triggered, every
		// pass re-derived from Postgres (the §6.4 crash-safe contract). Its
		// pieces: the per-Run Store/Effects bindings over this coord pool,
		// the warm-pool SandboxBinder with real kube Provisioner for pod creation,
		// the 3.7 resume timer (one per leader; a single durable wake per pause
		// episode — never a poll), and the §5.3 death/retry lap (expired lease →
		// fence-first reclaim, checkout release, bounded-backoff retry within
		// spec.retryPolicy).
		resumeStore, err := coord.NewProdResumeStore(db, coord.DefaultProdResumeConfig(), nil)
		if err != nil {
			ctrl.Log.Error(err, "unable to bind resume store")
			os.Exit(1)
		}
		// M1.2: the classifier resolves the sandbox image Run→Agent→
		// AgentRuntime-type (RuntimeImages env) and the runtime-class default
		// (KSQUAD_SANDBOX_RUNTIME_CLASS; unset pins the story-1.3 gvisor
		// default, "runc" selects the cluster default for clusters without a
		// gvisor RuntimeClass). Resolved ONCE here because the §9.2 warm-pool
		// controller (ISI-4211) must manage the SAME key the classifier
		// derives for a default interactive Run — two independent resolutions
		// could drift and warm a key Bind never claims.
		defaultRuntimeClass := "gvisor"
		if v, ok := os.LookupEnv("KSQUAD_SANDBOX_RUNTIME_CLASS"); ok {
			defaultRuntimeClass = v
		}
		images := rundrive.RuntimeImagesFromEnv(os.Getenv)
		// Real kube provisioner for actual pod creation (enables cluster-testable agent execution).
		// ISI-4208: sandbox scheduling requests are right-sized below the burst
		// limits by default (500m CPU request vs 1 CPU limit) — warm sandboxes
		// idle near zero CPU, and reserving a full core per pod saturated
		// 2-worker nodes at 86-87% CPU requests, leaving the 5th warm-pool
		// member permanently Pending (Insufficient cpu). Memory stays
		// requests==limits (incompressible; OOM semantics unchanged). Both
		// knobs are overridable per cluster via env.
		sandboxCPURequest := os.Getenv("KSQUAD_SANDBOX_CPU_REQUEST")
		if sandboxCPURequest == "" {
			sandboxCPURequest = "500m"
		}
		sandboxMemoryRequest := os.Getenv("KSQUAD_SANDBOX_MEMORY_REQUEST")
		if sandboxMemoryRequest == "" {
			sandboxMemoryRequest = "512Mi"
		}
		// ISI-5558: bound sandbox node-local disk. A DiskPressure eviction on
		// k8squad-test traced back to sandbox pods carrying 0 ephemeral-storage
		// request/limit — the scheduler over-packed disk-hungry sandboxes onto a
		// small worker partition until the kubelet evicted a bystander. The
		// request makes scheduling disk-aware; the limit caps a runaway. Empty
		// env leaves the kube-provisioner's built-in defaults (1Gi/2Gi) — tune
		// up per cluster from observed usage so the limit never evicts a healthy
		// build.
		sandboxEphemeralRequest := os.Getenv("KSQUAD_SANDBOX_EPHEMERAL_STORAGE_REQUEST")
		sandboxEphemeralLimit := os.Getenv("KSQUAD_SANDBOX_EPHEMERAL_STORAGE_LIMIT")
		kubeProvisioner := kubepool.NewKubeProvisioner(mgr.GetClient(), "1", "512Mi").
			WithRequests(sandboxCPURequest, sandboxMemoryRequest).
			WithEphemeralStorage(sandboxEphemeralRequest, sandboxEphemeralLimit).
			// ISI-5221: attach the Run's resolved toolchain init packs on the
			// cold boot. Without this the sandbox booted bare — no git/curl,
			// git/dtctl skills unusable — because the capability seam that
			// renders the staging init containers was never wired into Boot.
			// ManifestForRun reads the Run's recorded capability manifest so
			// the boot stages exactly what admission resolved.
			WithToolchainResolver(kubepool.ManifestForRun(mgr.GetClient()))
		// ISI-4315: purpose-keyed scheduling priority. Idle warm boots sit
		// BELOW Run cold boots in the scheduler queue (warm pods carry
		// preemptionPolicy: Never, so a claimed warm pod is never evicted
		// mid-run by a higher-priority pending pod). Empty names (default)
		// keep the cluster-default priority — the Helm chart sets these and
		// ships the matching PriorityClasses; bare-operator installs stay on
		// pre-ISI-4315 behavior unless the classes are provided by hand.
		kubeProvisioner = kubeProvisioner.WithPriorities(
			os.Getenv("KSQUAD_SANDBOX_WARM_PRIORITY_CLASS"),
			os.Getenv("KSQUAD_SANDBOX_RUN_PRIORITY_CLASS"))
		// M1.2: pass the operator's OTLP endpoint/protocol through to the
		// sandbox pods so in-pod supervisor/runtime spans reach the SAME
		// telemetry pipeline the operator reports to (values only — the
		// minimal-env invariant holds; headers/keys never ride pod env).
		if ep := os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT"); ep != "" {
			kubeProvisioner = kubeProvisioner.WithPodEnv(
				corev1.EnvVar{Name: "OTEL_EXPORTER_OTLP_ENDPOINT", Value: ep},
				corev1.EnvVar{Name: "OTEL_EXPORTER_OTLP_PROTOCOL", Value: os.Getenv("OTEL_EXPORTER_OTLP_PROTOCOL")},
			)
		}
		// ISI-5036: thread the shim's runtime startup no-output watchdog
		// window into the sandbox so a stalled model-provider stream fails
		// loudly and bounds the run instead of dying on an opaque external
		// teardown. Unset keeps the shim default; "0" disables.
		if v := os.Getenv("KSQUAD_RUNTIME_FIRST_OUTPUT_TIMEOUT"); v != "" {
			kubeProvisioner = kubeProvisioner.WithPodEnv(
				corev1.EnvVar{Name: "KSQUAD_RUNTIME_FIRST_OUTPUT_TIMEOUT", Value: v},
			)
		}
		// ISI-5085: thread the shim's pre-launch model-endpoint warm-up window
		// into the sandbox so a cold/reloading BYO endpoint (the shared LAN
		// Ollama) is loaded BEFORE the run's first-output watchdog is armed.
		// Unset keeps the shim default; "0" disables the warm-up.
		if v := os.Getenv("KSQUAD_RUNTIME_WARM_TIMEOUT"); v != "" {
			kubeProvisioner = kubeProvisioner.WithPodEnv(
				corev1.EnvVar{Name: "KSQUAD_RUNTIME_WARM_TIMEOUT", Value: v},
			)
		}
		// ISI-5477: propagate the sandbox forward-proxy config to warm/Run
		// sandbox pods so the pod-side supervisor injects the conventional
		// HTTPS_PROXY/NO_PROXY onto the agent child (pkg/shim.agentProxyEnv).
		// We pass through the NAMESPACED KSQUAD_SANDBOX_*_PROXY values, NOT the
		// conventional names — stamping HTTPS_PROXY directly on the pod would
		// also proxy the supervisor's own in-cluster egress. The same env also
		// rides THIS operator pod (deploy/helm/ksquad/templates/operator.yaml —
		// the config/helm control-plane chart carries no KSQUAD_SANDBOX_* env),
		// so the operator-spawned `shim run` topology is covered by the same
		// getenv the shim reads; this block extends that to the in-sandbox
		// topology. Values only — proxy endpoints are not secrets
		// (minimal-env invariant holds).
		proxyVars, sandboxProxyStamped := stampSandboxProxyEnv(os.Getenv)
		kubeProvisioner = kubeProvisioner.WithPodEnv(proxyVars...)
		// ISI-7691: make the empty-proxy-env config gap LOUD at operator
		// startup instead of a silent skip. If no forward-proxy endpoint rode
		// this operator's env at process construction, the block above stamped
		// nothing and EVERY sandbox this operator boots (warm AND Run
		// cold-boot) egresses DIRECT. For a Run whose BYO model endpoint is an
		// external FQDN, a team-namespace egress NetworkPolicy then black-holes
		// the dial into a ~134s SYN-retry hang -> follow_error ->
		// zombie_no_sandbox (ISI-7686). Surface it once at boot so the gap is
		// diagnosable from the operator log, not only from a dead sandbox's
		// post-mortem; the per-boot guard (warmpool.KubeProvisioner.Boot)
		// repeats it per Run cold-boot.
		if !sandboxProxyStamped {
			ctrl.Log.Info("WARNING: no effective KSQUAD_SANDBOX_HTTPS_PROXY/HTTP_PROXY on the operator env — " +
				"sandbox pods will boot with DIRECT egress; a Run with an external model FQDN behind the " +
				"team-namespace egress NetworkPolicy will hang on a TCP SYN-retry timeout (ISI-7686), not " +
				"fail fast. Configure the operator Deployment proxy env " +
				"(deploy/helm/ksquad/templates/operator.yaml / ISI-5477).")
		}
		pool := kubepool.NewPool(kubeProvisioner) // real kube provisioner enables actual agent work
		// M1.2: the pod watch that reports sandbox pod readiness into the pool
		// (the Provisioner contract's NotifyReady caller — without it warm
		// boots never leave StateWarming in production).
		if err := kubepool.NewPodWatcher(mgr.GetClient(), pool).SetupWithManager(mgr); err != nil {
			ctrl.Log.Error(err, "unable to set up sandbox pod watcher")
			os.Exit(1)
		}

		// ISI-4211: the §9.2 warm-pool controller — the loop that finally
		// ENFORCES the warm target N. Everything above is mechanism (pool,
		// provisioner, pod watcher, binder); this is the policy engine that
		// replenishes toward target on every tick and reacts to bind misses
		// (NewController registers the Pool.SetBindMiss trigger itself, so
		// an empty-pool claim boots its replacement immediately). Without
		// this runnable the pool only ever accrues as leftovers of Run
		// activity — target N is never enforced.
		//
		// The managed key must byte-match what SpecClassifier derives for a
		// default interactive Run (runtime class + resolved default image +
		// team namespace + bare capability posture): RuntimeClass and Image
		// come from the SAME env knobs the classifier reads, namespace from
		// KSQUAD_WARM_POOL_NAMESPACE (ADR-044 step 9 keys warmth per team
		// namespace; v1 manages one configured namespace).
		if images.Default != "" {
			warmKey := kubepool.PoolKey{
				RuntimeClass: defaultRuntimeClass,
				Image:        images.Default,
				Namespace:    os.Getenv("KSQUAD_WARM_POOL_NAMESPACE"),
			}
			replenishS, ok := kubepool.DefaultReplenish()[defaultRuntimeClass]
			if !ok || replenishS <= 0 {
				replenishS = kubepool.ReplenishRuncSeconds // conservative fallback for unmeasured classes
			}
			warmPolicy := kubepool.NewDefaultPolicy(map[kubepool.PoolKey]float64{warmKey: replenishS})
			// KSQUAD_WARM_POOL_TARGET pins the enforced steady-state target N
			// (raises MinReady; MaxReady lifts to keep the ceiling ≥ floor).
			// At λ=0 the base-stock formula floors at 1, so the clamp holds
			// the pool at exactly N until a real pressure signal (Epic 13's
			// warmpool.claim.pressure gauge, ISI-2891) raises it.
			if v := os.Getenv("KSQUAD_WARM_POOL_TARGET"); v != "" {
				if n, err := strconv.Atoi(v); err != nil {
					ctrl.Log.Error(err, "invalid KSQUAD_WARM_POOL_TARGET; keeping policy default", "value", v)
				} else if n > 0 {
					warmPolicy.MinReady = n
					if n > warmPolicy.MaxReady {
						warmPolicy.MaxReady = n
					}
				}
			}
			warmTick := 10 * time.Second
			if v := os.Getenv("KSQUAD_WARM_POOL_TICK"); v != "" {
				if d, err := time.ParseDuration(v); err != nil || d <= 0 {
					ctrl.Log.Error(err, "invalid KSQUAD_WARM_POOL_TICK; keeping default", "value", v)
				} else {
					warmTick = d
				}
			}
			warmController := kubepool.NewController(pool,
				kubepool.NewAutoscaler(warmPolicy, kubepool.DefaultStabilizationTicks),
				kubepool.ManagedKey{
					Key:      warmKey,
					Class:    kubepool.ClassInteractive,
					Pressure: kubepool.StaticPressure(0),
				})
			// ISI-4315: the supply-side ceiling. A pinned target N (e.g.
			// KSQUAD_WARM_POOL_TARGET=5 × 500m requests ≈ 62% of a 2×4-core
			// worker pair) saturated k8squad-test at ~97% CPU requests and
			// starved project Runs — replenishment persisted (enforcement +
			// adopt-or-reap), so the Pending backlog never drained and freed
			// slots went to older queued warm pods. The cap reads live
			// cluster slack each tick: warmth yields to Runs (immediate,
			// both directions), idle-warm CPU stays under a budget, slack
			// beyond a headroom reserve is all warmth may touch, and stale
			// unbound warm boots are reaped instead of queueing forever.
			// The warm request is already defaulted/validated above (same
			// string the provisioner MustParses per Boot).
			warmReqQuantity := resource.MustParse(sandboxCPURequest)
			warmCapacityCfg := kubepool.WarmCapacityConfig{
				RequestMilli: warmReqQuantity.MilliValue(),
			}
			if v := os.Getenv("KSQUAD_WARM_POOL_CPU_BUDGET"); v != "" {
				if b, err := strconv.ParseInt(v, 10, 64); err != nil {
					ctrl.Log.Error(err, "invalid KSQUAD_WARM_POOL_CPU_BUDGET (milliCPUs); no budget ceiling", "value", v)
				} else if b > 0 {
					warmCapacityCfg.BudgetMilli = b
				}
			}
			if warmCapacityCfg.BudgetMilli == 0 {
				// Default: idle warmth may commit at most a quarter of the
				// cluster's allocatable CPU, regardless of apparent slack.
				share := 0.25
				if v := os.Getenv("KSQUAD_WARM_POOL_BUDGET_SHARE"); v != "" {
					if s, err := strconv.ParseFloat(v, 64); err != nil || s <= 0 || s > 1 {
						ctrl.Log.Error(err, "invalid KSQUAD_WARM_POOL_BUDGET_SHARE; keeping default 0.25", "value", v)
					} else {
						share = s
					}
				}
				// mgr.GetAPIReader(), NOT mgr.GetClient(): this read runs
				// BEFORE mgr.Start, when the cache-backed client cannot
				// serve Lists (ErrCacheNotStarted) — the API reader goes
				// straight to the apiserver (ISI-4317 review fix 1).
				if allocMilli, _, _, err := kubepool.KubeCapacitySnapshot(context.Background(), mgr.GetAPIReader()); err == nil && allocMilli > 0 {
					warmCapacityCfg.BudgetMilli = int64(float64(allocMilli) * share)
				} else if err != nil {
					// Cluster read failed at startup: leave budget unset
					// (no ceiling) — the free-slack cap still guards; a
					// fixed budget would mis-size a different cluster.
					ctrl.Log.Error(err, "warm-pool budget: startup capacity read failed; budget ceiling disabled")
				}
			}
			if v := os.Getenv("KSQUAD_WARM_POOL_HEADROOM"); v != "" {
				if h, err := strconv.ParseInt(v, 10, 64); err != nil {
					ctrl.Log.Error(err, "invalid KSQUAD_WARM_POOL_HEADROOM (milliCPUs); keeping default = one pod request", "value", v)
				} else {
					warmCapacityCfg.HeadroomMilli = h
				}
			}
			if v := os.Getenv("KSQUAD_WARM_BOOT_DEADLINE"); v != "" {
				if d, err := time.ParseDuration(v); err != nil || d <= 0 {
					ctrl.Log.Error(err, "invalid KSQUAD_WARM_BOOT_DEADLINE; keeping default", "value", v)
				} else {
					warmCapacityCfg.BootDeadline = d
				}
			}
			warmController.SetCapacity(kubepool.KubeCapacitySource(mgr.GetClient()), warmCapacityCfg)

			// ISI-4348-S2 (ADR-0020 §2.3): the restart-safe settled-follow
			// reaper deps. reaperDeps resolves the (settlement reader, follow
			// oracle) pair NIL-SAFELY at CALL time — a2aDispatcher is assigned
			// later in this wiring, so an eager capture would pin nil, and a
			// typed-nil *Dispatcher handed to the FollowOracle interface would
			// pass a nil-interface guard yet panic on the first method call.
			// A nil in either slot makes the reaper fail closed (keep all
			// run-owned pods) — never a wrongful reap on a mis-wired operator.
			settleReader, srerr := coord.NewProdSettleReader(db)
			if srerr != nil {
				ctrl.Log.Error(srerr, "warm-pool settled-follow reaper disabled: no settlement reader (run-owned pods leaked across a restart will not be reaped)")
				settleReader = nil
			}
			reaperDeps := func() (kubepool.SettlementReader, kubepool.FollowOracle) {
				var sr kubepool.SettlementReader
				if settleReader != nil {
					sr = settleReader
				}
				var fo kubepool.FollowOracle
				if a2aDispatcher != nil {
					fo = a2aDispatcher
				}
				return sr, fo
			}
			// The steady-state backstop (ADR-0020 §2.3): each Tick sweeps
			// run-owned pods that settled AFTER AdoptOrReap's start pass, or
			// whose OnDone in-memory Release failed and left the Secret.
			// ISI-5438: the terminal-run reaper is the teardown reapIfSettled
			// cannot do — a Cancelled/Failed run never writes an a2a settled_at,
			// so its sandbox pod leaks and pins the project RWO PVC (the live
			// 2d5h leak). UID-exact Run-CR read via the uncached API reader.
			terminalReapOracle := &rundrive.LiveRuns{Reader: mgr.GetAPIReader()}
			warmController.SetSettledReaper(func(ctx context.Context) {
				sr, fo := reaperDeps()
				rep, err := kubepool.SweepSettledRunOwned(ctx, mgr.GetClient(), sr, fo, warmKey)
				if err != nil {
					ctrl.Log.Error(err, "warm-pool settled-follow reaper backstop had per-pod failures")
				}
				if rep.Reaped > 0 {
					ctrl.Log.Info("warm-pool settled-follow reaper backstop reclaimed leaked run-owned sandboxes", "reaped", rep.Reaped)
				}
				trep, terr := kubepool.SweepTerminalRunOwned(ctx, mgr.GetClient(), terminalReapOracle)
				if terr != nil {
					ctrl.Log.Error(terr, "warm-pool terminal-run reaper backstop had per-pod failures")
				}
				if trep.Reaped > 0 {
					ctrl.Log.Info("warm-pool terminal-run reaper reclaimed leaked sandboxes of terminal/gone runs", "reaped", trep.Reaped)
				}
			})
			// ISI-4291: restart reconciliation BEFORE the first tick —
			// the pool's inventory is in-memory only, so without this
			// pass a restart orphans the previous generation's warm pods
			// (NotifyReady ignores unknown ids) and boots a full
			// replacement set while the orphans keep consuming CPU.
			// AdoptOrReap adopts the provably-warm Ready pods (full-key
			// annotations + no Bind-path Secret), leaves run-owned pods
			// to run-drive, and reaps everything else. Runs in the same
			// leader-elected runnable so adoption lands strictly before
			// the controller's first Tick sees live=0.
			//
			// mgr.Add on a plain RunnableFunc defaults to the leader-election
			// group (arch §5.2 — one owner, no racing resizers): the loop
			// runs only on the elected leader, after the caches sync.
			if err := mgr.Add(manager.RunnableFunc(func(ctx context.Context) error {
				sr, fo := reaperDeps()
				report, err := kubepool.AdoptOrReap(ctx, mgr.GetClient(), pool, sr, fo, warmKey)
				if err != nil {
					// Best-effort by design: a wedged pod must not block
					// replenishment. The controller still enforces the
					// target; unreaped stragglers get their disposition
					// on the next restart.
					ctrl.Log.Error(err, "warm-pool adopt-or-reap pass had per-pod failures")
				}
				ctrl.Log.Info("warm-pool restart reconciliation done",
					"adopted", report.Adopted, "reaped", report.Reaped, "leftRunOwned", report.LeftRunOwned)
				// ISI-5438: on the fresh leader's first pass, also GC any sandbox
				// pod whose owning Run already went terminal/gone (leaked across
				// the restart that killed the in-memory Pool.Release).
				if trep, terr := kubepool.SweepTerminalRunOwned(ctx, mgr.GetClient(), terminalReapOracle); terr != nil {
					ctrl.Log.Error(terr, "warm-pool terminal-run reaper start pass had per-pod failures")
				} else if trep.Reaped > 0 {
					ctrl.Log.Info("warm-pool terminal-run reaper start pass reclaimed leaked sandboxes", "reaped", trep.Reaped)
				}
				return warmController.Run(ctx, warmTick)
			})); err != nil {
				ctrl.Log.Error(err, "unable to register warm-pool controller")
				os.Exit(1)
			}
			ctrl.Log.Info("warm-pool controller wired",
				"key", warmKey, "target", warmPolicy.MinReady, "max", warmPolicy.MaxReady,
				"tick", warmTick.String(), "replenishSeconds", replenishS,
				"warmRequestMilli", warmCapacityCfg.RequestMilli,
				"warmBudgetMilli", warmCapacityCfg.BudgetMilli,
				"warmHeadroomMilli", warmCapacityCfg.HeadroomMilli,
				"warmBootDeadline", warmCapacityCfg.BootDeadline.String(),
				"warmPriorityClass", os.Getenv("KSQUAD_SANDBOX_WARM_PRIORITY_CLASS"),
				"runPriorityClass", os.Getenv("KSQUAD_SANDBOX_RUN_PRIORITY_CLASS"))
		} else {
			// Degraded, loudly logged (never silently broken): without a
			// default sandbox image the warm key cannot be resolved and warm
			// boots would fail the provisioner's empty-image guard on every
			// tick. Bind-path cold boots still classify per-Run images.
			ctrl.Log.Info("warm-pool controller disabled: KSQUAD_SANDBOX_IMAGE unset (no default image to warm); pool replenishment stays inert")
		}

		// Epic D follow-up (ISI-3352): the physical A2A dispatch feed — the
		// production caller the ISI-3348 review demanded. The mapper (Epic D,
		// plan §2.4) registers the ksquad_* instruments on the
		// controller-runtime metrics registry (the operator's /metrics
		// endpoint); the dispatcher is what FEEDS it: TaskBuilder (coord
		// schema + Run CR → wire.Task) → StdioTransport (`shim run`
		// subprocess — operator-spawned, the §10.1 v1 topology) → per-Run
		// TelemetrySink mapping tool/skill events onto the mapper. With the
		// shim binary absent the constructor errors and the drive loop keeps
		// its ledger-only dispatcher — an honest, loudly-logged degraded
		// state, never a silently broken dispatch.
		// ISI-5335 P1-4: the operator's event-relay Mapper writes the ksquad_*
		// metrics but emits NO spans — the shim's supervisor-native run trace
		// (ISI-5331) is now the canonical, continuous one, so re-projecting the
		// same llm.call / gen_ai.tool.call series here would double-count the
		// trace view. Metrics + the RunLLMStatusWriter CR-status projection are
		// unaffected; only the duplicate span emission is suppressed.
		mapper := toolusage.NewMapper(telemetry.Tracer(), metrics.Registry, toolusage.WithSpanProjection(false))

		// Run-scoped task-io token (ISI-3601 S2): mint with the SAME shared
		// HS256 key the apiserver verifies with (KSQUAD_JWT_SIGNING_KEY), so
		// one configured Secret covers mint (operator) and verify (coord API).
		// Absent key or coord URL ⇒ nil minter ⇒ no task-io env injected into
		// the shim (fail-safe: the agent gets no token, never a fail-open one).
		var taskIOMinter *taskio.Minter
		taskIOCoordURL := os.Getenv("KSQUAD_COORD_URL")
		if raw := os.Getenv("KSQUAD_JWT_SIGNING_KEY"); raw != "" && taskIOCoordURL != "" {
			if m, merr := taskio.NewMinter(decodeSigningKey(raw), 0); merr != nil {
				ctrl.Log.Error(merr, "task-io token minter disabled: KSQUAD_JWT_SIGNING_KEY invalid (agents will get no run-scoped coord token)")
			} else {
				taskIOMinter = m
			}
		}

		// ISI-5037: the per-BYO-endpoint serialization gate. The shared LAN
		// Ollama endpoint serves only one long stream at a time and queues
		// concurrent ones with an unbounded first-token wait, so a second Run
		// racing the endpoint died on the shim's first-output watchdog (~50%
		// of sandbox runs, ISI-5036). The gate makes the second Run wait in
		// the drive loop instead. Slot count is env-tunable for endpoints
		// that CAN serve concurrent streams; default 1 (strict serialize).
		endpointGateSlots := 1
		if v := os.Getenv("KSQUAD_BYO_ENDPOINT_MAX_CONCURRENT"); v != "" {
			switch n, nerr := strconv.Atoi(v); {
			case nerr != nil:
				ctrl.Log.Error(nerr, "invalid KSQUAD_BYO_ENDPOINT_MAX_CONCURRENT; using 1 (strict serialization)", "value", v)
			case n < 1:
				ctrl.Log.Info("KSQUAD_BYO_ENDPOINT_MAX_CONCURRENT below 1; using 1 (strict serialization)", "value", v)
			default:
				endpointGateSlots = n
			}
		}
		endpointGate := rundrive.NewEndpointGate(endpointGateSlots)
		// ISI-7499 C4/D3: the per-agent non-preemptive dispatch queue — one
		// in-flight run per (team, agent), contenders queued by
		// DispatchPriorityKey (board before discussion, then item priority,
		// then FIFO), admitted only when the in-flight run goes terminal.
		// Shared by the driver (pre-dispatch admission + terminal release),
		// the dispatcher (buildTask sticky re-grant), and the hygiene sweep
		// (dead-holder reclaim).
		agentGate := rundrive.NewAgentGate()

		// ISI-5524: operator-side bound on the POST-to-supervisor response-header
		// wait. Zero leaves the dispatcher on its default; a parse error logs and
		// falls back to the default rather than wedging on an unbounded wait.
		var dispatchHeaderTimeout time.Duration
		if v := os.Getenv("KSQUAD_SANDBOX_DISPATCH_HEADER_TIMEOUT"); v != "" {
			if d, derr := time.ParseDuration(v); derr != nil {
				ctrl.Log.Error(derr, "invalid KSQUAD_SANDBOX_DISPATCH_HEADER_TIMEOUT; using dispatcher default", "value", v)
			} else if d <= 0 {
				ctrl.Log.Info("KSQUAD_SANDBOX_DISPATCH_HEADER_TIMEOUT must be positive; using dispatcher default", "value", v)
			} else {
				dispatchHeaderTimeout = d
			}
		}

		// ISI-7454: mirror drop observability — a run that completes without
		// its one substantive summary comment (evidence run f4d45f5b, agent
		// sam/deepseek-chat, 2026-11-14) must leave an operator log line, not
		// just the hollow settle synth.
		progressMirror := rundrive.NewProgressMirror(db)
		progressMirror.Log = func(format string, args ...any) {
			ctrl.Log.Error(nil, fmt.Sprintf(format, args...))
		}
		var a2aErr error
		a2aDispatcher, a2aErr = rundrive.NewOperatorDispatcher(rundrive.OperatorDispatchConfig{
			DB:     db,
			Client: mgr.GetClient(),
			Mapper: mapper,
			// ISI-4235 (M1.6 "progress visible"): the inner run-event sink
			// the TelemetrySink forwards to. Without it every message/tool
			// progress event the shim streams died in DiscardSink — the
			// ticket thread accumulated zero coord.comment rows. The mirror
			// appends F16-trust-tagged comments on the Run's work item
			// WHILE the run executes; its failures are swallowed by design
			// (a sink error would cancel the live task).
			RunEvents: progressMirror,
			ShimBin: func() string {
				if v := os.Getenv("KSQUAD_SHIM_BIN"); v != "" {
					return v
				}
				return "shim" // the operator image ships it at /usr/local/bin/shim
			}(),
			RuntimeType:       os.Getenv("KSQUAD_RUNTIME_TYPE"),
			Stderr:            shimLogWriter{},
			ContextAssemblers: ctxDeps,
			TaskIOMinter:      taskIOMinter,
			TaskIOCoordURL:    taskIOCoordURL,
			EndpointGate:      endpointGate,
			AgentGate:         agentGate,
			// ISI-5524: bound the sandbox-supervisor response-header wait so a
			// Run over a slow/unreachable model endpoint frees its reconcile
			// worker promptly instead of blocking it for minutes. Zero defers to
			// rundrive.defaultDispatchHeaderTimeout.
			DispatchHeaderTimeout: dispatchHeaderTimeout,
			// ISI-4238: project the run's LLM observability facts (usage
			// events → llmInteractions/totalTokenUsage; status events →
			// traceID) onto Run.Status as the innermost TelemetrySink leg,
			// so the console/API read surface sees them live. The writer
			// swallows its own failures — a projection hiccup never kills
			// a Run.
			LLMStatus: rundrive.NewRunLLMStatusWriter(mgr.GetClient(), func(f string, a ...any) {
				ctrl.Log.Error(nil, fmt.Sprintf(f, a...))
			}),
			// AgentMesh route-to-endpoint leg (chapter §5.2 D3.2, strangler
			// S3, ISI-5822): per-team flag (KSQUAD_MESH_TEAMS, D9.3 — unset
			// ⇒ the leg is off and dispatch is byte-identical legacy) over
			// the coord.mesh_endpoint registry. Both legs terminate at the
			// same coord.a2a_dispatch marker.
			MeshRoute: func() *rundrive.MeshRouteConfig {
				teams := rundrive.MeshTeamSetFromEnv(os.Getenv)
				if len(teams) == 0 {
					return nil
				}
				registry, err := coord.NewMeshRegistry(db)
				if err != nil {
					ctrl.Log.Error(err, "mesh registry unavailable; mesh route leg disabled")
					return nil
				}
				ctrl.Log.Info("AgentMesh route-to-endpoint leg enabled", "teams", fmt.Sprintf("%v", teams))
				return &rundrive.MeshRouteConfig{Teams: teams, Lookup: rundrive.AsMeshRegistry(registry)}
			}(),
		})
		if a2aErr != nil {
			ctrl.Log.Error(a2aErr, "A2A dispatch unavailable: Run drive loop stays ledger-only (operator ksquad_* series will stay empty)")
		}

		// AgentMesh standing pool pods (chapter §2.3 D1.2 injection, ISI-5822
		// P1.1): one `shim gateway` pod per flagged (team, role) pool —
		// the thin thread's single coder pool, min:1 always-up. Booted as a
		// manager Runnable so the client's cache is synced first; idempotent
		// (create-if-missing), so operator restarts never double-boot. The
		// RolePool CRD + scheduler target-N loop that own these pods
		// declaratively are P1.3 (ISI-5824); the role must match the
		// canary Runs' dispatch agent name (the (team, role) lookup key).
		// With the P1.3 RolePool scheduler enabled the CRs own the pools —
		// this imperative single-pool boot stands down.
		if meshTeams := rundrive.MeshTeamSetFromEnv(os.Getenv); len(meshTeams) > 0 && os.Getenv("KSQUAD_MESH_ROLEPOOL_SCHEDULER") != "true" {
			meshRole := os.Getenv("KSQUAD_MESH_ROLE")
			if meshRole == "" {
				meshRole = "coder"
			}
			meshImage := images.ImageFor(string(ksquadv1alpha1.RuntimeTypeOpenCode))
			ingressURL := os.Getenv("KSQUAD_SUPERVISOR_INGRESS_URL")
			// meshNS is the LEGACY single-namespace fallback (KSQUAD_WARM_POOL_
			// NAMESPACE) — kept only for single-team/dev operators and for the
			// Team-CR-unresolved edge. ISI-7692: it must NOT be the pool pod's
			// namespace for every team. A team's Runs cold-boot their sandbox
			// into the team's OWN reconciled squad namespace (intake writes Runs
			// to Team.Status.Namespace; kube.Boot places the sandbox there), so a
			// standing pool pod parked in one shared ns (observed: all pools in
			// the bmad team ns) is unclaimable by any OTHER team's Runs —
			// cross-namespace NetworkPolicy/registry/dispatch all fail — and
			// every such Run needlessly cold-boots. The per-team namespace is
			// resolved below, at boot (after cache sync), from the Team CR.
			meshNS := os.Getenv("KSQUAD_WARM_POOL_NAMESPACE")
			// ISI-7692 finding 3: the KSQUAD_WARM_POOL_NAMESPACE fallback is a
			// SINGLE shared namespace, so honoring it for a multi-team operator
			// re-introduces the very defect this fixes (all pools in one ns), and
			// a pool booted there can never be claimed anyway (Runs are never
			// written to it — intake hard-skips an unreconciled Team). So the
			// fallback is allowed ONLY in the single-team case; otherwise an
			// unresolved team is retried, never guessed into the fallback.
			meshAllowFallback := len(meshTeams) == 1
			// The boot-time spec table: one MeshPoolSpec per flagged (team, role)
			// pool, keyed by pod name. It is READ-ONLY after construction (the
			// namespace on it is a placeholder — placement is resolved per-team
			// at boot and, independently, at recreate time), so the boot leg and
			// the P1.4 recreate leg share it with concurrent reads only — no
			// write-back race (ISI-7692 finding 1).
			meshSpecs := map[string]kubepool.MeshPoolSpec{}
			meshTeamList := make([]string, 0, len(meshTeams))
			for team := range meshTeams {
				meshTeamList = append(meshTeamList, team)
				meshSpecs[kubepool.MeshPoolPodName(team, meshRole)] = kubepool.MeshPoolSpec{
					Team:  team,
					Role:  meshRole,
					Image: meshImage,
					// Namespace intentionally left empty: resolved per-team at
					// boot (bootMeshPools) and at recreate (meshPodRecreator).
					Min:        1, // P1.1: min:1 always-up
					IngressURL: ingressURL,
					Model:      os.Getenv("KSQUAD_MESH_MODEL"),
					Skills:     rundrive.MeshCSV(os.Getenv("KSQUAD_MESH_SKILLS")),
					ProjectPVC: os.Getenv("KSQUAD_MESH_PROJECT_PVC"),
				}
			}
			// The boot Runnable RETRIES until every flagged team resolves its own
			// namespace (ISI-7692 finding 3: a one-shot pass loses the cold-boot
			// race against the Team reconciler in this same process, so a fresh
			// install would otherwise never place its pools). bootMeshPools is
			// idempotent over its seams; each pass boots the teams that now
			// resolve and returns the rest to retry.
			meshBootTick := 15 * time.Second
			if v := os.Getenv("KSQUAD_MESH_BOOT_RETRY_INTERVAL"); v != "" {
				if d, derr := time.ParseDuration(v); derr == nil && d > 0 {
					meshBootTick = d
				}
			}
			_ = mgr.Add(manager.RunnableFunc(func(ctx context.Context) error {
				pending := bootMeshPools(ctx, mgr.GetClient(), kubeProvisioner, kubeProvisioner, meshSpecs, meshTeamList, meshRole, meshNS, meshAllowFallback, ctrl.Log)
				if len(pending) == 0 {
					return nil
				}
				ticker := time.NewTicker(meshBootTick)
				defer ticker.Stop()
				for {
					select {
					case <-ctx.Done():
						return nil
					case <-ticker.C:
						pending = bootMeshPools(ctx, mgr.GetClient(), kubeProvisioner, kubeProvisioner, meshSpecs, pending, meshRole, meshNS, meshAllowFallback, ctrl.Log)
						if len(pending) == 0 {
							return nil
						}
					}
				}
			}))

			// AgentMesh P1.4 gateway-health loop (ISI-6010, chapter §2.4,
			// D6.1/D6.2): the supervisor consumes gateway health — on gateway
			// down (endpoint TTL-expiry in coord.mesh_endpoint) or a wedged
			// /ready surface, drain the pod's endpoints and recreate the pod
			// from its envelope-stamped spec. Drain-first + retryable, the
			// P1.2 invariants one level up. Runs as a manager Runnable so the
			// cache/client are synced before the first sweep.
			if registry, err := coord.NewMeshRegistry(db); err == nil {
				sup, serr := mesh.NewSupervisorHealth(mesh.SupervisorHealthConfig{
					Store:    meshHealthStore{registry: registry},
					Recreate: meshPodRecreator{provisioner: kubeProvisioner, specs: meshSpecs, reader: mgr.GetClient(), fallbackNS: meshNS, allowFallback: meshAllowFallback},
					Health:   func(ctx context.Context, endpoint string) bool { return mesh.ProbeReady(ctx, nil, endpoint) },
					TTL:      coord.MeshEndpointTTL,
					Sink:     meshSupervisorLogSink{},
				})
				if serr == nil {
					_ = mgr.Add(manager.RunnableFunc(sup.Start))
					ctrl.Log.Info("AgentMesh supervisor gateway-health loop enabled", "ttl", coord.MeshEndpointTTL)
				} else {
					ctrl.Log.Error(serr, "AgentMesh supervisor gateway-health loop not started")
				}
			} else {
				ctrl.Log.Error(err, "mesh registry unavailable; gateway-health loop not started")
			}
		}

		// AgentMesh P1.3 prescheduling (chapter §3/§4 D2.1/D2.2, ISI-5824;
		// P3.5 leak L3, ISI-6038): RolePool is SchedulingPolicy #1 — the
		// generic target-N loop is the K8sAgentMesh module's Scheduler
		// (agentmesh.NewScheduler), fed through the policy seam only; the
		// host supplies the policy (CR lister + D9.3 flagged teams), the
		// substrate adapters (pool-pod provisioner, coord standing
		// counter, CRD status writer) and the pod placement wiring. The
		// in-pod gateway enforces the process count (floor at start, grow
		// toward max on saturation, idle shrink); the bounded status
		// (standing count, target, pod) writes back to the CR. Additive
		// and flag-gated beside the P1.1 imperative boot (D9.3): unset ⇒
		// nothing new runs and dispatch is byte-identical.
		if meshTeams := rundrive.MeshTeamSetFromEnv(os.Getenv); len(meshTeams) > 0 && os.Getenv("KSQUAD_MESH_ROLEPOOL_SCHEDULER") == "true" {
			registry, regErr := coord.NewMeshRegistry(db)
			if regErr != nil {
				ctrl.Log.Error(regErr, "mesh registry unavailable; RolePool scheduler disabled (pods would boot unroutable)")
			} else {
				teamSlice := make([]string, 0, len(meshTeams))
				for team := range meshTeams {
					teamSlice = append(teamSlice, team)
				}
				lister := &kubepool.CRLister{Client: mgr.GetClient()}
				policy := kubepool.NewRolePoolPolicy(lister, teamSlice, func(key string, err error) {
					ctrl.Log.Error(err, "RolePool references unresolved; pool skipped", "rolepool", key)
				})
				// RolePool drives the mesh through the policy interface
				// only (ISI-6038 acceptance): the operator holds the
				// module Scheduler + the host adapters, nothing else.
				sched := agentmesh.NewScheduler(
					policy,
					&kubepool.KubeEnsurer{
						Provisioner: kubeProvisioner,
						ImageFor:    images.ImageFor,
						PodNS:       os.Getenv("KSQUAD_WARM_POOL_NAMESPACE"),
						Ingress:     os.Getenv("KSQUAD_SUPERVISOR_INGRESS_URL"),
						WorkPVC:     os.Getenv("KSQUAD_MESH_PROJECT_PVC"),
						// The crewai always-on pool's A2A SimpleTokenAuth bearer
						// (ISI-7470): Secret name + key, injected by reference
						// onto the crewai pool pod only. Unset leaves the pool
						// without AUTH_TOKEN — the minimal-env invariant.
						CrewAIAuthTokenSecret:    os.Getenv("KSQUAD_CREWAI_AUTH_TOKEN_SECRET"),
						CrewAIAuthTokenSecretKey: os.Getenv("KSQUAD_CREWAI_AUTH_TOKEN_SECRET_KEY"),
					},
					&kubepool.RegistryStandingCounter{Registry: registry},
					&kubepool.ClientStatusWriter{Client: mgr.GetClient()},
				)
				schedTick := 30 * time.Second
				if v := os.Getenv("KSQUAD_MESH_SCHEDULER_TICK"); v != "" {
					if d, err := time.ParseDuration(v); err != nil || d <= 0 {
						ctrl.Log.Error(err, "invalid KSQUAD_MESH_SCHEDULER_TICK; keeping default", "value", v)
					} else {
						schedTick = d
					}
				}
				_ = mgr.Add(manager.RunnableFunc(func(ctx context.Context) error {
					ticker := time.NewTicker(schedTick)
					defer ticker.Stop()
					ctrl.Log.Info("AgentMesh RolePool scheduler running",
						"teams", fmt.Sprintf("%v", teamSlice), "tick", schedTick.String())
					for {
						select {
						case <-ctx.Done():
							return nil
						case <-ticker.C:
							errs, rerr := sched.Tick(ctx)
							if rerr != nil {
								ctrl.Log.Error(rerr, "RolePool list failed")
								continue
							}
							for key, rerr := range errs {
								ctrl.Log.Error(rerr, "RolePool reconcile failed; retried next tick", "rolepool", key)
							}
						}
					}
				}))
			}
		}

		// AgentMesh supervisor register ingress (chapter §2.5 seam table,
		// ISI-5822 P1.1): serves POST /mesh/{register,deregister} over the
		// same coord.mesh_endpoint registry the route leg reads, so gateways
		// can announce their standing endpoints. Started only when the mesh
		// is flagged on (KSQUAD_MESH_TEAMS) — flag-off operators serve
		// nothing new. The listener address is env-tunable for the pool pods'
		// KSQUAD_SUPERVISOR_INGRESS_URL (default :8090).
		if teams := rundrive.MeshTeamSetFromEnv(os.Getenv); len(teams) > 0 {
			if registry, err := coord.NewMeshRegistry(db); err == nil {
				if ingress, err := rundrive.NewMeshIngress(registry); err == nil {
					addr := os.Getenv("KSQUAD_SUPERVISOR_INGRESS_ADDR")
					if addr == "" {
						addr = ":8090"
					}
					go func() {
						ctrl.Log.Info("AgentMesh supervisor register ingress serving", "addr", addr)
						if err := rundrive.ServeMeshIngress(ctx, addr, ingress); err != nil {
							ctrl.Log.Error(err, "AgentMesh register ingress stopped")
						}
					}()
				}
			} else {
				ctrl.Log.Error(err, "mesh registry unavailable; register ingress not started")
			}
		}

		// ISI-4346: run-owned sandbox teardown at agent completion. The
		// dispatcher's background follow ends when the in-sandbox agent
		// session truly does — long AFTER the durable machine settles
		// (dispatch is fire-and-forget by design, so the ledger reaches
		// succeeded while the agent still works). OnDone is the completion
		// seam the dispatcher has carried since ISI-2889, but production
		// never wired it: the run-bound sandbox pod (an HTTP supervisor
		// that keeps serving after the runtime exits, and pods carry no
		// ownerReferences) was torn down only on the death/kill paths, so
		// every happy-path Run leaked its pod at full CPU request.
		//
		// Release ONLY on a cleanly terminal follow: a follow ERROR is not
		// proof the agent is done (a transient SSE/network blip on a live
		// run must not tear down a healthy sandbox and force a fresh
		// re-dispatch). An errored follow leaves the pod to the existing
		// machinery — the drive loop's death/gone-sandbox paths while the
		// claim is live, and ISI-4348's durable follow-settlement marker
		// for the post-settlement straggler. Release itself is keyed on
		// the real run uid Submit received, idempotent (pool.byRun
		// delete), mutex-safe from the follow goroutine, and best-effort
		// — a failed teardown parks the sandbox in draining for the
		// pool's retry instead of failing the follow.
		if a2aDispatcher != nil {
			// ISI-4348-S1 (ADR-0020 §2.2): the durable follow-settlement marker.
			// OnDone persists it BEFORE the best-effort in-memory pool.Release, so
			// an operator restart between the two leaves the S2 reaper a durable
			// record ("this run's follow settled, outcome X") to finish teardown
			// from instead of leaking the run-owned pod forever. Settle is
			// at-most-once (WHERE settled_at IS NULL) and idempotent under OnDone
			// re-entry, orthogonal to the §6.4 step machine (settlement is a
			// post-terminal annotation on the follow goroutine, not a reconcile step).
			settler, serr := coord.NewProdSettleWriter(db, rundrive.OperatorPrincipal)
			if serr != nil {
				ctrl.Log.Error(serr, "a2a follow-settlement writer disabled: OnDone will not persist the durable settlement marker (S2 reaper will be blind to post-restart stragglers)")
			}
			// ISI-8644 / ADR-0006: persist the operator's dispatch lifecycle
			// through the MemKeys execution-memory seam — resume-first +
			// progress on spawn (OnSpawn), settle on terminal (below). NoOp when
			// MEMKEYS_* is unset (execmemory.FromEnv → nil port), so an
			// unconfigured operator's dispatch path is byte-for-byte unchanged.
			// Best-effort throughout: a MemKeys outage never fails a run.
			execMem := execmemdispatch.FromEnv(os.Getenv, execmemdispatch.OperatorActor)
			a2aDispatcher.OnSpawn = execMem.OnSpawn
			a2aDispatcher.OnDone = func(a2aTaskID, runID string, res clienta2a.Result, followErr error) {
				outcome := clienta2a.SettleOutcome(res, followErr)
				// ISI-5028 observability gap: a cleanly terminal FAILURE carries the
				// engine's status reason (the shim's run error), which used to be
				// dropped here — leaving only the generic board "retry budget
				// exhausted" line and no way to tell WHY a run died (the "silent
				// engine settle" symptom). Surface it on the operator log so the
				// failure is diagnosable even before it reaches the ticket.
				if followErr == nil && res.Status.State == wire.TaskFailed {
					ctrl.Log.Info("a2a follow reached a terminal failure",
						"run.id", runID, "a2a.task.id", a2aTaskID,
						"state", string(res.Status.State), "reason", res.Status.Reason)
				}
				// ISI-8671: finalize-export enablement — the PRODUCER half. A settled
				// SUCCEEDED follow whose artifact set carries the agentsubstrate
				// ate-snapshot pointer (kind "ate-snapshot", uri
				// "ate://atespaces/<a>/tags/<t>" — the dispatch lane's §5 terminal pointer)
				// records the coord.artifact row the finalize-export reconciler is gated
				// on. BEFORE the settle marker: Settle is at-most-once, so the row lands
				// first — a crash between the two leaves a retry path for the row, never
				// for the marker. Best-effort and logged: a transient DB failure degrades
				// to no-export for this run (inhouse-equivalent), never a failed settle.
				if outcome == coord.SettleOutcomeSucceeded {
					if pointer, ok := atePointerFromArtifacts(res.Artifacts); ok {
						if err := recordAteSnapshot(context.Background(), db, a2aTaskID, runID, pointer); err != nil {
							ctrl.Log.Error(err, "finalize-export ate-snapshot pointer record failed (export will not fire for this run)",
								"run.id", runID, "a2a.task.id", a2aTaskID)
						} else {
							ctrl.Log.Info("finalize-export ate-snapshot pointer recorded",
								"run.id", runID, "atespace", pointer.Atespace, "tag", pointer.TagID)
						}
					}
				}
				// Durable marker FIRST — §2.2 ordering is a correctness invariant.
				if settler != nil {
					// ISI-5032 (ISI-5028 hypothesis 3): thread the follow's
					// terminal failure reason into the durable settlement write so
					// a failed Run's engine status.reason (or transport error)
					// reaches the ticket thread instead of being dropped by this
					// "silent engine settle". reason is engine text only.
					reason := res.Status.Reason
					if followErr != nil {
						reason = followErr.Error()
					}
					if err := settler.Settle(context.Background(), a2aTaskID, runID, outcome, reason); err != nil {
						ctrl.Log.Error(err, "durable a2a follow-settlement marker write failed",
							"run.id", runID, "a2a.task.id", a2aTaskID)
					}
				}
				// ISI-8644 / ADR-0006: mirror the lap's terminal outcome into
				// execution memory (all three SettleOutcome states, matching the
				// durable marker). Augmentation only — recorded after the
				// correctness-critical marker, best-effort, never on the path.
				settleDetail := res.Status.Reason
				if followErr != nil {
					settleDetail = followErr.Error()
				}
				execMem.RecordSettle(a2aTaskID, runID, outcome, settleDetail)
				// A follow ERROR is not proof the agent is done (a transient
				// SSE/network blip on a live run must not tear down a healthy
				// sandbox and force a re-dispatch). Leave the pod in place — the
				// durable marker above still records that the follow ended for the
				// S2 reaper. Only a cleanly terminal follow releases the pod.
				if followErr != nil {
					ctrl.Log.Info("a2a follow ended with error; leaving run sandbox in place (error is not proof of completion)",
						"run.id", runID, "followErr", followErr.Error())
					// ISI-5037: the endpoint permit is kept on purpose — an
					// errored follow may still have a live agent streaming
					// from the BYO endpoint. The driver's terminal fail/cancel
					// paths release it defensively when the run truly ends.
					return
				}
				// ISI-5037 primary release: the agent's session is verifiably
				// over, so its BYO endpoint slot frees for the next queued Run.
				endpointGate.ReleaseByRun(runID)
				if err := pool.Release(context.Background(), runID); err != nil {
					ctrl.Log.Error(err, "sandbox release at agent completion failed (pool draining retries teardown)",
						"run.id", runID)
				}
			}

			// ISI-4348-S4 (ADR-0020 §5 option (a)): re-attach the background
			// follow on leader-elect for every unsettled, non-terminal dispatch
			// lap. Closes the residual "restart during work, agent finishes
			// post-restart" leak (§4 last row): without a re-opened follow the
			// OnDone above never fires again, so the S1 marker is never written
			// and the run-owned pod leaks forever. Submit reattaches to the
			// still-serving supervisor (C1, never re-executes); its OnDone then
			// writes the marker and releases the pod. mgr.Add defaults the plain
			// Runnable to the leader-election group, so this runs once per won
			// leadership, after caches sync.
			reader, rerr := coord.NewProdReattachReader(db)
			if rerr != nil {
				ctrl.Log.Error(rerr, "a2a follow re-attach disabled: reader unavailable (post-restart stragglers rely on S2 reaper / TTL backstop only)")
			} else {
				reattachWindow := rundrive.DefaultReattachWindow
				if v := os.Getenv("KSQUAD_A2A_REATTACH_WINDOW"); v != "" {
					if d, derr := time.ParseDuration(v); derr != nil {
						ctrl.Log.Error(derr, "invalid KSQUAD_A2A_REATTACH_WINDOW; using default", "value", v, "default", reattachWindow.String())
					} else {
						reattachWindow = d
					}
				}
				// ISI-7540: bound how long a Submit-failing corpse lap is retried on
				// leader-elects before it is terminally settled follow_error.
				reattachFailTTL := rundrive.DefaultReattachFailTTL
				if v := os.Getenv("KSQUAD_A2A_REATTACH_FAIL_TTL"); v != "" {
					if d, derr := time.ParseDuration(v); derr != nil {
						ctrl.Log.Error(derr, "invalid KSQUAD_A2A_REATTACH_FAIL_TTL; using default", "value", v, "default", reattachFailTTL.String())
					} else {
						reattachFailTTL = d
					}
				}
				reattach := &rundrive.ReattachFollows{
					Reader:     reader,
					Dispatcher: a2aDispatcher,
					Window:     reattachWindow,
					FailTTL:    reattachFailTTL,
					Log:        func(f string, a ...any) { ctrl.Log.Info(fmt.Sprintf(f, a...)) },
				}
				// ISI-7543: never re-acquire the BYO EndpointGate slot for a
				// dead sandbox. The liveness guard settles a sandbox-bound lap
				// whose pod is gone (follow_error) BEFORE Submit can grant the
				// permit; the settler is the same durable marker writer OnDone
				// uses, so the drive loop's settled-non-success death path
				// (ISI-7524) and the S2 reaper own the leftovers. Uncached API
				// reader on both legs — a liveness verdict must not ride a
				// stale cache.
				reattach.Liveness = &rundrive.SandboxLiveness{
					Runs: mgr.GetAPIReader(),
					Pods: &rundrive.LiveRuns{Reader: mgr.GetAPIReader()},
				}
				// ISI-8036 (ADR-0020 gap, surfaced by ISI-8024): recover/replay
				// the agent's own final message on the crash->follow_error
				// settle paths. Read-only supervisor state fetch over the same
				// sandbox pod resolution dispatch uses — no Builder, so no BYO
				// EndpointGate or AgentGate re-acquisition (ISI-7543) — and the
				// sanctioned coord.AppendSummary replay the live mirror writes.
				finalMessage := rundrive.NewFinalMessageRecoverer(rundrive.OperatorDispatchConfig{
					DB:     db,
					Client: mgr.GetClient(),
				})
				finalMessage.Log = func(f string, a ...any) { ctrl.Log.Info(fmt.Sprintf(f, a...)) }
				reattach.FinalMessage = finalMessage
				if settler != nil {
					reattach.Settler = settler
				}
				if err := mgr.Add(reattach); err != nil {
					ctrl.Log.Error(err, "unable to register a2a follow re-attach")
					os.Exit(1)
				}
			}
		}

		// Topology 2 (ADR-0007 channel A): the warm-pool Bind path delivers the
		// run-scoped task-io credential via a per-sandbox Secret (the shim env
		// carrier is topology 1). Same minter + coord URL as the shim, so both
		// topologies mint identically; nil (no minter/URL) leaves credential-off.
		// M1.2: the classifier resolves the sandbox image Run→Agent→
		// AgentRuntime-type (RuntimeImages env) and the runtime-class default
		// (KSQUAD_SANDBOX_RUNTIME_CLASS; unset pins the story-1.3 gvisor
		// default, "runc" selects the cluster default for clusters without a
		// gvisor RuntimeClass). The RunStatusSandboxWriter surfaces
		// Run.status.sandboxRef at Bind (console/E2E visibility).
		runner := rundrive.NewProdRunner(db, rundrive.OperatorPrincipal,
			kubepool.NewBinder(pool, rundrive.SpecClassifier(mgr.GetClient(),
				images, defaultRuntimeClass)), a2aDispatcher)
		// ISI-6060 (ISI-6055 P1): pass the SAME mesh team flag the dispatcher
		// consults so mesh-flagged teams' binds mint no bind-time trace carrier —
		// the request's own W3C carrier (ISI-6058/6059) is authoritative on
		// that leg, and a reconcile-context traceparent is a dangling parent.
		if credWriter := rundrive.NewSecretCredentialWriter(mgr.GetClient(), taskIOMinter, taskIOCoordURL, rundrive.MeshTeamSetFromEnv(os.Getenv)); credWriter != nil {
			runner = runner.WithCredentialWriter(credWriter)
		}
		runner = runner.WithSandboxRefObserver(rundrive.NewRunStatusSandboxWriter(mgr.GetClient()))
		// WS-B (ISI-7956): resolve the terminal hand-off manager controller-side
		// (WS-A reports-to edge) for every per-Run effects instance.
		runner = runner.WithUpwardManagerResolver(rundrive.NewUpwardManagerResolver(db, mgr.GetClient()))
		// WS-C (ISI-7957): resolve the settling manager's Process for every
		// per-Run effects instance (the WS-A Role.Spec.Process, fail-closed).
		runner = runner.WithProcessPlanResolver(rundrive.NewProcessPlanResolver(db, mgr.GetClient()))

		// §6.2 claimer (ISI-4183, M1.3 claim-back): the production caller
		// ProdClaimer lacked — the drive loop acquired no checkout, so board
		// lanes stuck in todo while Runs succeeded. NewProdClaims now binds
		// the claimer itself (co-committed acquire + renewal); this instance
		// stays for the hygiene sweep below (lease renewal backstop; the
		// terminal release is co-committed by ProdEffects.Terminal).
		// Outbox capture ON: the operator runs against the fully-migrated
		// schema (0003+), so claimed/claim_released events ride the canonical
		// transactional outbox.
		claimer, err := coord.NewProdClaimer(db, coord.DefaultProdConfig(), coord.WithOutboxCapture())
		if err != nil {
			ctrl.Log.Error(err, "unable to bind §6.2 claimer")
			os.Exit(1)
		}

		prodClaims := rundrive.NewProdClaims(db, rundrive.OperatorPrincipal).
			WithUpwardManagerResolver(rundrive.NewUpwardManagerResolver(db, mgr.GetClient())).
			WithProcessPlanResolver(rundrive.NewProcessPlanResolver(db, mgr.GetClient()))
		driver := rundrive.NewDriver(mgr.GetClient(),
			prodClaims,
			rundrive.NewProdPauses(resumeStore),
			runner)
		driver.Sandbox = pool  // dead-run sandbox teardown on the retry path (§9.3)
		driver.Health = health // ISI-4384: per-controller reconcile latency/error metrics
		// ISI-5524: run-drive MaxConcurrentReconciles. More than one worker so a
		// Run whose dispatch blocks (a team with a slow/unreachable model
		// endpoint) cannot monopolise the sole reconcile worker and starve every
		// other team's Run. Zero/invalid defers to rundrive.DefaultWorkers.
		if v := os.Getenv("KSQUAD_RUN_DRIVE_WORKERS"); v != "" {
			switch n, nerr := strconv.Atoi(v); {
			case nerr != nil:
				ctrl.Log.Error(nerr, "invalid KSQUAD_RUN_DRIVE_WORKERS; using default", "value", v)
			case n < 1:
				ctrl.Log.Info("KSQUAD_RUN_DRIVE_WORKERS must be >= 1; using default", "value", v)
			default:
				driver.Workers = n
			}
		}
		// ISI-5037: the driver releases BYO endpoint permits defensively on the
		// terminal fail/cancel paths (runs that never reach a clean OnDone) and
		// surfaces the endpoint-slot wait on the Run CR while a run queues.
		driver.EndpointGate = endpointGate
		// ISI-7499 C4: the driver parks a contending run pod-less on the
		// WaitingForAgentSlot condition (no lap, no retry budget) and frees
		// the agent slot on every terminal path.
		driver.AgentGate = agentGate
		// ISI-7487: the pre-bind BYO slot hold resolves the Run's endpoint
		// with the dispatcher's own semantics before the machine binds a
		// sandbox, so contenders queue pod-less instead of dying with their
		// warm pod.
		driver.EndpointLookup = rundrive.NewEndpointLookup(rundrive.OperatorDispatchConfig{
			DB:     db,
			Client: mgr.GetClient(),
			Mapper: mapper,
		})
		// ISI-4310 gone-sandbox recovery: when a bound sandbox pod is provably
		// gone (deploy-restart AdoptOrReap, eviction, node loss), the driver
		// clears the durable bind marker so the retry lap binds fresh warmth
		// instead of NotFound-looping on the dead pod forever.
		driver.BindClear = prodClaims
		// ISI-4435: the follow-settlement guard, wired in LOCKSTEP with the store's
		// follow gate (ProdRunner enables the gate iff a real dispatcher exists).
		// When the latest a2a lap settled successfully, the drive skips the death /
		// gone-sandbox paths so the sandbox pod OnDone tears down at agent completion
		// is not misread as a death — the machine finalizes the run to succeeded.
		if settleReader, srerr := coord.NewProdSettleReader(db); srerr != nil {
			ctrl.Log.Error(srerr, "a2a follow-settlement drive guard disabled: a completed run's sandbox teardown may be misread as a death (retry churn)")
		} else {
			driver.Settle = settleReader
		}
		// ISI-4381 Option A: on every committed durable step advance, wake the
		// status projector on the shared kick channel so it projects the new
		// phase at once. Non-blocking — a full channel falls back to the
		// projector's resync (correctness backstop), never blocks the drive.
		driver.NotifyPhase = func(run *ksquadv1alpha1.Run) {
			select {
			case phaseKicks <- event.TypedGenericEvent[client.Object]{Object: run.DeepCopy()}:
			default:
			}
		}
		timer := coord.NewProdTimer(resumeStore, driver.OnResumeDue)
		driver.Notify = timer.Notify
		if err := driver.SetupWithManager(mgr); err != nil {
			ctrl.Log.Error(err, "unable to set up Run drive loop")
			os.Exit(1)
		}
		if err := mgr.Add(timerRunnable{t: timer}); err != nil {
			ctrl.Log.Error(err, "unable to register resume timer")
			os.Exit(1)
		}

		// Claim hygiene sweep (ISI-4183): renews the 30s lease of every
		// in-flight held checkout (without it the 3.2 death detector would
		// churn healthy minute-long agent runs into retry laps) and releases
		// the custody of terminal held rows (claim_released; lane returns to
		// todo on failure/cancel, stays in_progress on success for M1.5's
		// reporting to move).
		// ISI-5184: the sweep refuses to renew custody whose backing Run CR
		// is gone (UID-exact via the uncached API reader) and releases it as
		// an orphan instead — a deleted Run can no longer blind-renew a
		// zombie claim that keeps the workspace permanently busy.
		liveRuns := &rundrive.LiveRuns{Reader: mgr.GetAPIReader()}
		if err := mgr.Add(&rundrive.HeartbeatSweeper{
			DB:      db,
			Claimer: claimer,
			Runs:    liveRuns,
			// ISI-5438: stop renewing — and release as failed — the lease of a
			// Run wedged non-terminal with no live sandbox pod past the stall
			// grace (the 34 pod-less Claiming/Running zombies). Same LiveRuns
			// reader; the gate is pod-liveness, not just Run-CR existence.
			Live: liveRuns,
			// ISI-5591: exempt a pod-less run that is legitimately QUEUED behind
			// a busy single-slot BYO endpoint (WaitingForEndpointSlot) from the
			// ISI-5438 reap — a slot-waiter correctly boots no pod until it holds
			// a slot, so it tripped the zombie predicate and was force-failed +
			// re-minted every ~10 min (the 9-agent deepseek discussion churn).
			EndpointWait: liveRuns,
			// ISI-5831 (AgentMesh S4, D9.1): exempt a pod-less run that is
			// legitimately QUEUED at the Supervisor behind a saturated mesh
			// pool (QueuedAtSupervisor) — mesh runs never boot a sandbox pod,
			// so the wait trips the pod-liveness zombie predicate exactly like
			// the endpoint-slot case above.
			MeshQueueWait: liveRuns,
			// ISI-7499 C4: same exemption for a run queued behind its busy
			// agent on the per-agent non-preemptive dispatch queue
			// (WaitingForAgentSlot) — it boots no sandbox pod while it
			// waits.
			AgentWait: liveRuns,
			// ISI-7483: the gate-side holder backstop. A run that
			// terminalizes through any path other than OnDone / FailEnter /
			// cancelFinish (projector force-fail, reaper force-fail, an
			// errored follow that keeps its permit by design then budget
			// exhaustion) leaked its in-process BYO endpoint permit forever —
			// one dead holder starved every queued seat behind a single-slot
			// endpoint (the 47m deepseek starvation). Each sweep pass now
			// reclaims slots whose holder is terminal or gone.
			EndpointGate: endpointGate,
			// ISI-7499 C4: the agent-axis twin of the holder backstop —
			// reclaim the dispatch slot of a holder that terminalized
			// through a path the driver's release sites missed.
			AgentGate:      agentGate,
			HolderTerminal: liveRuns,
			// ISI-7687/ISI-7788: the holder-side liveness half of the
			// reclaim — a holder whose Run CR is wedged non-terminal with no
			// sandbox pod (or a pod stuck never-Ready past the stall grace,
			// measured from the gate's frozen acquisition time) yields its
			// slot instead of starving every waiter on a single-slot BYO
			// endpoint for days. The bar is a RUNNING pod (HasRunningSandbox):
			// an existing-but-never-Ready pod is a stuck bring-up, not proof
			// of endpoint use.
			HolderSandbox: liveRuns,
			Log:           func(f string, a ...any) { ctrl.Log.Info(fmt.Sprintf(f, a...)) },
		}); err != nil {
			ctrl.Log.Error(err, "unable to register claim hygiene sweep")
			os.Exit(1)
		}

		// M1.3 ticket intake (ISI-4129): the bridge from the board to the Run
		// plane. Every tick, team-assigned todo work items get their Run CR
		// (deterministic name, idempotent) so the drive loop above can claim
		// (todo → in_progress) and dispatch them. Level-triggered off the
		// durable board state — bounded intake latency is the acceptance
		// criterion; a missed tick costs delay, never correctness.
		intakeSource, err := rundrive.NewSQLIntakeSource(db)
		if err != nil {
			ctrl.Log.Error(err, "unable to bind ticket intake source")
			os.Exit(1)
		}
		if err := mgr.Add(&rundrive.Intake{
			Source: intakeSource,
			Client: mgr.GetClient(),
			Log:    func(f string, a ...any) { ctrl.Log.Info(fmt.Sprintf(f, a...)) },
		}); err != nil {
			ctrl.Log.Error(err, "unable to register ticket intake sweep")
			os.Exit(1)
		}

		// The repo-sync reconciler (story 11.1, §5.4) mirrors a Project's
		// upstream into the untrusted-external scm schema on the SAME
		// Postgres (ADR-001 — one more schema, not a new datastore). Its
		// triggers are the webhook-ingress annotation bump (cmd/scm-webhook,
		// HMAC-verified before parse) and the spec's poll-interval requeue;
		// every pass is the same idempotent provider-snapshot upsert.
		//
		// The story-11.2 issue⇄work-item engine rides the SAME pass: for
		// every scm.issue_link of the Project it drives status/labels
		// across the provider seam (LWW, audited conflicts) — one loop,
		// two triggers, no third path (ISI-2738).
		issueLinkStore, err := issuesync.NewSQLStore(db)
		if err != nil {
			ctrl.Log.Error(err, "unable to bind issue-link store")
			os.Exit(1)
		}
		// ISI-4395 GH-2/GH-3: register the scm sync instruments on the operator's
		// OTel meter — the scm.sync span + ksquad_scm_sync_total /
		// _duration_seconds / _panics_total and the mirror-age / rate-limit
		// gauges — so a dropped webhook, a nil-Client panic, a provider error and
		// a stale mirror stop looking identical from outside (ISI-4229). Nil on a
		// registration failure: the reconciler no-ops every metric call, never a
		// dead controller.
		scmMetrics, smErr := scmmetrics.Register(telemetry.Meter())
		if smErr != nil {
			ctrl.Log.Error(smErr, "scm sync metrics disabled (Register failed)")
			scmMetrics = nil
		}

		// ISI-7096 (child of ISI-7088): register the per-completed-run
		// summary-presence instruments on the operator's OTel meter so every
		// terminal settle emits ksquad.run.summary.present / .length. This is
		// the regression guard for the two-phase comment feature — the
		// missing-summary detector fires on present="false". A registration
		// failure leaves the process-wide emitter nop (no metric), never a dead
		// controller.
		if rsMetrics, rsErr := coord.NewOTelRunSummaryMetrics(telemetry.Meter()); rsErr != nil {
			ctrl.Log.Error(rsErr, "run summary-presence metrics disabled (Register failed)")
		} else {
			coord.SetRunSummaryMetrics(rsMetrics)
		}

		// ISI-4750 E4 (ISI-4776): the system PR-review dispatch trigger. It rides
		// the SAME repo-sync reconcile as the mirror + issue-link passes. The pure
		// decision core (pkg/controller/reviewtrigger) is bound here to its three
		// authorities: the standing policy off the Project CR, team membership via
		// the SAME coord TeamAgentResolver the board dispatch authorizes against,
		// and the custody-wall-sensitive create+dispatch executed under the SYSTEM
		// identity (never an agent — ISI-4711). A construction failure disables ONLY
		// the trigger (nil ⇒ review automation off, the pre-E4 default); the mirror
		// and link passes still run.
		var reviewDispatcher reposync.ReviewTrigger
		reviewWriteStore, rwErr := coord.NewWorkItemWriteStore(db)
		reviewTeamResolver := memory.NewClientTeamAgentResolver(mgr.GetClient())
		reviewDispatchStore, rdErr := coord.NewWorkItemDispatchStore(db, reviewTeamResolver)
		switch {
		case rwErr != nil:
			ctrl.Log.Error(rwErr, "review automation disabled (work-item write store)")
		case rdErr != nil:
			ctrl.Log.Error(rdErr, "review automation disabled (work-item dispatch store)")
		default:
			reviewStore, rsErr := reviewdispatch.NewSystemReviewItemStore(reviewWriteStore, reviewDispatchStore)
			if rsErr != nil {
				ctrl.Log.Error(rsErr, "review automation disabled (system review item store)")
			} else {
				reviewDispatcher = &reviewtrigger.Dispatcher{
					Policy:  reviewdispatch.NewProjectPolicyReader(mgr.GetClient()),
					Members: reviewdispatch.NewTeamMembership(reviewTeamResolver),
					Store:   reviewStore,
				}
			}
		}

		// ISI-5595 WS-B: the system issue-triage dispatch trigger — the issue-side
		// sibling of the review trigger, riding the SAME repo-sync reconcile. Its
		// pure decision core (pkg/controller/issuetrigger) is bound here to the
		// standing IssueTriage policy off the Project CR and the custody-wall-
		// sensitive create+dispatch executed under the SYSTEM identity (never an
		// agent — ISI-4711). It reuses the SAME coord write + dispatch stores as the
		// review trigger (both are generic coord ops). A construction failure
		// disables ONLY issue triage (nil ⇒ off, the pre-WS-B default); the mirror,
		// link and review passes still run.
		var issueTriageDispatcher reposync.IssueTriageTrigger
		switch {
		case rwErr != nil, rdErr != nil:
			// Already logged above (shared stores); issue triage shares their fate.
		default:
			triageStore, tsErr := issuedispatch.NewSystemTriageItemStore(reviewWriteStore, reviewDispatchStore)
			if tsErr != nil {
				ctrl.Log.Error(tsErr, "issue-triage automation disabled (system triage item store)")
			} else {
				issueTriageDispatcher = &issuetrigger.Dispatcher{
					Policy: issuedispatch.NewProjectPolicyReader(mgr.GetClient()),
					Store:  triageStore,
				}
			}
		}

		// ISI-5595 WS-C: the system CI-failure triage trigger. It rides the SAME
		// repo-sync reconcile as the mirror + issue-link + review passes. The pure
		// decision core (pkg/controller/cifailure) is bound here to its two
		// authorities: the standing policy off the Project CR and the custody-wall-
		// sensitive create+dispatch executed under the SYSTEM identity (never an
		// agent — ISI-4711). It reuses the SAME coord write + dispatch stores as the
		// review trigger. A construction failure disables ONLY this trigger (nil =>
		// CI-failure triage off); the mirror, link and review passes still run.
		var ciFailureDispatcher reposync.CIFailureTrigger
		switch {
		case rwErr != nil:
			ctrl.Log.Error(rwErr, "CI-failure triage disabled (work-item write store)")
		case rdErr != nil:
			ctrl.Log.Error(rdErr, "CI-failure triage disabled (work-item dispatch store)")
		default:
			ciStore, csErr := cifailuredispatch.NewSystemCIFailureItemStore(reviewWriteStore, reviewDispatchStore)
			if csErr != nil {
				ctrl.Log.Error(csErr, "CI-failure triage disabled (system CI-failure item store)")
			} else {
				ciFailureDispatcher = &cifailure.Dispatcher{
					Policy: cifailuredispatch.NewProjectPolicyReader(mgr.GetClient()),
					Store:  ciStore,
				}
			}
		}

		// ISI-4797: the run-outcome → GitHub-issue write-back engine rides the
		// SAME repo-sync pass (a sibling of the issue-link engine). It reflects a
		// terminal agent run back to the GitHub issue the bridge (ISI-4783) minted
		// the ticket from — honest, informational, idempotent. Nil on a bind
		// failure disables just the write-back, never the whole reconciler.
		var runWriteBack *scmwriteback.Engine
		if wbStore, wbErr := scmwriteback.NewSQLStore(db); wbErr != nil {
			ctrl.Log.Error(wbErr, "run write-back disabled (store bind failed)")
		} else {
			runWriteBack = scmwriteback.NewEngine(wbStore)
		}

		if err := (&reposync.Reconciler{
			Client:             mgr.GetClient(),
			Store:              scm.NewSQLMirrorStore(db),
			Providers:          scm.NewProviderRegistry(),
			IssueSync:          issuesync.NewSyncer(issueLinkStore),
			ReviewTrigger:      reviewDispatcher,
			IssueTriageTrigger: issueTriageDispatcher,
			CIFailureTrigger:   ciFailureDispatcher,
			RunWriteBack:       runWriteBack,
			// ISI-5309: durable sync-history — every completed mirror pass appends
			// one append-only scm.github_sync_history row (when/kind/count/principal)
			// the console GitHub status surfaces as "last-sync history".
			SyncHistory: scm.NewSQLSyncHistoryStore(db),
			Metrics:     scmMetrics,
		}).SetupWithManager(mgr); err != nil {
			ctrl.Log.Error(err, "unable to set up repo-sync reconciler")
			os.Exit(1)
		}

		// The 3.3 kill sweep (ISI-2884): a kill issued while the Run was
		// healthy has no death-detection requeue pending, so this bounded
		// sweep kicks cancelling Runs back into the drive loop, which tears
		// the sandbox down and finishes → cancelled. Latency sugar for the
		// kick; correctness is level-triggered off the durable step.
		if err := mgr.Add(&rundrive.CancelSweeper{
			Claims: rundrive.NewProdClaims(db, rundrive.OperatorPrincipal),
			OnDue:  driver.OnCancelDue,
			Log:    func(f string, a ...any) { ctrl.Log.Info(fmt.Sprintf(f, a...)) },
		}); err != nil {
			ctrl.Log.Error(err, "unable to register cancel sweep")
			os.Exit(1)
		}

		// The periodic in-flight re-enqueue sweep (ISI-7531 / ISI-7536): a Run
		// wedged in an in-flight step whose sandbox pod was reaped while the
		// operator was down during a roll has no prompt re-trigger — the roll
		// dropped the in-memory 2s self-poll chain, and controller-runtime
		// never replays a DELETE the informer missed, so only the ~10h
		// SyncPeriod re-list remained. This bounded sweep re-examines every
		// in-flight Run within ~a minute (reapGoneSandbox → retryOrFail),
		// independent of pod-watch coverage. mgr.Add runs it leader-elected,
		// so only the active operator sweeps. Latency sugar for the kick;
		// correctness is level-triggered off the durable step.
		if err := mgr.Add(&rundrive.InFlightSweeper{
			Claims: rundrive.NewProdClaims(db, rundrive.OperatorPrincipal),
			OnDue:  driver.OnInFlightSweep,
			Log:    func(f string, a ...any) { ctrl.Log.Info(fmt.Sprintf(f, a...)) },
		}); err != nil {
			ctrl.Log.Error(err, "unable to register in-flight sweep")
			os.Exit(1)
		}

		// AgentMesh supervisor wiring (ISI-6010): the TTL sweep that ce1445f0
		// registered here (rundrive.MeshSupervisor) is deliberately NOT
		// registered alongside the gateway-health loop above. Sweep deletes
		// TTL-expired rows — exactly the health loop's drain+recreate
		// trigger — so running both races the signal: when Sweep wins, the
		// dead pod's rows vanish before the health loop ever sees them and
		// the pod is never recreated. The health loop's DrainPod subsumes the
		// sweep's table-hygiene role (every all-expired pod is drained, which
		// deletes its rows). rundrive.MeshSupervisor remains as the tested
		// sweep-only seam for wiring that wants registry hygiene alone.

		// ISI-5615 (ISI-5569 WS-D.1, ADR-0027 §3.2) — party-mode advancer: level-triggered ticker
		// that drives active party sessions forward (mint facilitator rounds / close on budget). It
		// runs leader-elected (mgr.Add default) so only one operator drives each session. A construction
		// failure disables party advancement but does not block other operator functions; sessions opened
		// before a fix are resumable from the durable party_session row on restart.
		partyWriteStore, pwErr := coord.NewWorkItemWriteStore(db)
		partyTeamResolver := memory.NewClientTeamAgentResolver(mgr.GetClient())
		partyDispatchStore, pdErr := coord.NewWorkItemDispatchStore(db, partyTeamResolver)
		// ISI-5680 (ISI-5662 WS3) — the room's project_id is a "namespace/name" slug (discussion schema is
		// TEXT, migration 0026) but coord keys work_item.project_id on a uuid. Resolve slug→Project UID (+
		// owning Team UID) off the same Project/Team CR informer cache the apiserver and cmd/memory use, and
		// hand it to BOTH mint paths: the facilitator/takeaways Writer and the sequential VoiceDispatcher.
		// A nil resolver (the prior wiring) let the slug reach coord's $1::uuid cast, which errored and
		// aborted the mint — so no facilitator was ever dispatched.
		partyProjectResolver := mentiondispatch.NewClientProjectResolver(mgr.GetClient())
		switch {
		case pwErr != nil:
			ctrl.Log.Error(pwErr, "party advancer disabled (work-item write store)")
		case pdErr != nil:
			ctrl.Log.Error(pdErr, "party advancer disabled (work-item dispatch store)")
		default:
			partyAdvancer := &discussion.PartyAdvancer{
				Store: discussion.NewStore(db),
				// ISI-5692 (ISI-5662 WS3) — markSource flips the facilitator/takeaways item to
				// source=discussion so its Run is assembled as a DISCUSSION run (discussion_post tool +
				// CapabilityCoordinator token), the one change that lets ISI-5688's MCP-edge party dispatch
				// fire. Mirrors internal/mentiondispatch.markSourceDiscussion (the voice-run seam) rather than
				// widening coord.CreateWorkItem (FR-B3). See coordAdvancerWriter.markSource.
				Writer: coordAdvancerWriter{
					store:    partyWriteStore,
					resolver: partyProjectResolver,
					markSource: func(ctx context.Context, workItemID string) error {
						_, err := db.ExecContext(ctx, `UPDATE coord.work_item SET source = 'discussion' WHERE id = $1::uuid`, workItemID)
						return err
					},
				},
				Dispatcher: coordAdvancerDispatcher{store: partyDispatchStore},
				// ISI-5669 WS1 (root-cause B) — resolve the REAL Coordinator-role agent from the CRs
				// (Agent→Role→Coordinator flag), not the first team agent. The advancer dispatches the
				// facilitator run to this name; the mint-gate (coordinatorOf) only sequences a round when
				// the post's author IS the coordinator, so a wrong name falls through to parallel broadcast.
				Roster: teamCoordinatorRoster{reader: mgr.GetClient()},
				// ISI-5638 (ADR-0031 Ruling A §3.1) — sequential voice dispatch. The advancer walks the
				// round's roster one turn at a time through the SAME @-mention run-minting path the apiserver
				// wires (internal/mentiondispatch), over the coord create/dispatch stores the facilitator mint
				// already rides. ISI-5680: the resolver is REQUIRED (not nil) — the room's "namespace/name"
				// slug must be resolved to the Project UID before coord's $1::uuid cast, exactly as the
				// facilitator mint (coordAdvancerWriter) now does, so a voice run lands in the same project
				// keyed the same way, just board-hidden + ledger-bound.
				VoiceDispatcher: mentiondispatch.New(partyWriteStore, partyDispatchStore, partyProjectResolver, db),
				Principal:       rundrive.OperatorPrincipal,
			}
			if err := mgr.Add(partyAdvancer); err != nil {
				ctrl.Log.Error(err, "unable to register party advancer")
				os.Exit(1)
			}
			ctrl.Log.Info("party advancer registered (ISI-5615 WS-D.1)")
		}
	}

	// The Team reconciler provisions the squad tenancy scaffold (story 4.1,
	// arch §12.1: a squad IS a namespace) — namespace, least-privilege
	// SA/Role/RoleBinding, ResourceQuota, LimitRange, and the default-deny +
	// allow-DNS + allow-control-plane NetworkPolicy baseline — and tears the
	// namespace down finalizer-driven on Team delete. Unlike the Run
	// projector it needs no coordination DB, so it registers unconditionally.
	// E3-S2 (ISI-3680): the scaffold also provisions the get-only
	// credential-tester Role + RoleBinding in every squad namespace — the
	// contained Secret read the apiserver's test-connection probe needs. The
	// subject is the chart-rendered apiserver SA (exact when the charts set
	// KSQUAD_APISERVER_SERVICE_ACCOUNT; defaults match the default installs).
	apiserverSA := os.Getenv("KSQUAD_APISERVER_SERVICE_ACCOUNT")
	if apiserverSA == "" {
		apiserverSA = teamctrl.DefaultApiserverServiceAccount
	}
	apiserverNS := os.Getenv("KSQUAD_APISERVER_NAMESPACE")
	if apiserverNS == "" {
		apiserverNS = os.Getenv("POD_NAMESPACE")
	}
	if apiserverNS == "" {
		apiserverNS = teamctrl.DefaultApiserverNamespace
	}
	// ISI-8701 (ISI-8700/ISI-8697): per-team finalize-export S3 credential
	// Secret provisioning. The ISI-8621 snapshot-export writer Job EnvFroms
	// <KSQUAD_FINALIZE_EXPORT_S3_SECRET> from the squad namespace, so every
	// team namespace must carry it — not just the ProxOps-seeded pair. Nil
	// unless the finalize-export env contract is fully specified (dark
	// default); the team reconciler provisions and self-heals it per team.
	finalizeExportS3 := teamctrl.FinalizeExportS3FromEnv(os.Getenv)
	if finalizeExportS3 != nil {
		ctrl.Log.Info("finalize-export S3 credential Secret provisioning on", "secret", finalizeExportS3.Name)
	} else if v := strings.TrimSpace(os.Getenv("KSQUAD_FINALIZE_EXPORT_ENABLED")); v != "" && v != "false" && v != "0" {
		// Enabled with an incomplete S3 contract: surface it now — the writer
		// Job's dead EnvFrom would otherwise only fail deep inside a run's
		// finalize window.
		ctrl.Log.Info("finalize-export enabled without a complete S3 credential contract (KSQUAD_FINALIZE_EXPORT_S3_SECRET + both keys); per-team Secret provisioning stays off")
	}
	if err := (&teamctrl.Reconciler{
		ApiserverNamespace:      apiserverNS,
		ApiserverServiceAccount: apiserverSA,
		// ISI-4188 gap 6: the allow-control-plane NetworkPolicy (egress AND the
		// sandbox-dispatch ingress) must target the namespace the control plane
		// ACTUALLY runs in. The code default ("ksquad-system") drifted from the
		// chart of record's namespace (k8squad-system), leaving the selector
		// pointing at a namespace that does not exist — Cilium resolves it to
		// zero identities and the hop dies (verified live on k8squad-test).
		ControlPlaneNamespace: apiserverNS,
		// ISI-4188 gap 9: the sandbox supervisor's OTLP export needs a squad
		// egress hole to the gateway; parsed from the same env the chart
		// stamps on every workload (nil when telemetry is not configured).
		TelemetryTarget: teamctrl.TelemetryTargetFromEndpoint(os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT")),
		// ISI-8701: per-team finalize-export S3 credential Secret (nil = dark).
		FinalizeExportS3: finalizeExportS3,
	}).SetupWithManager(mgr); err != nil {
		ctrl.Log.Error(err, "unable to set up Team reconciler")
		os.Exit(1)
	}

	// The credential controller (story 7.7, arch §5.2/§11.1, ADR-032) is the
	// zero-touch Claude OAuth lifecycle: it watches per-user HUMAN-SEAT OAuth
	// Secrets and refreshes the ~8h access token in place before it expires, so
	// the many agent pods that MOUNT that Secret share one login and never
	// handle token strings. Registering it on the manager (whose leader
	// election is enabled above) makes it the SINGLE leader-elected refresher —
	// no per-pod refresh, no thundering-refresh race. Its Watch predicate
	// selects only `ksquad.io/credential-class: human-seat`, so a
	// service-account credential is never given the OAuth lifecycle (ADR-041).
	if err := (&credentialctrl.Reconciler{
		Refresher: credentialctrl.NewDefaultAnthropicRefresher(),
	}).SetupWithManager(mgr); err != nil {
		ctrl.Log.Error(err, "unable to set up credential reconciler")
		os.Exit(1)
	}

	// The MCPServer discovery controller (story A3 / ADR-042): control-plane
	// tool discovery. streamable-http servers are probed directly
	// (initialize → tools/list, credentials in-memory only); stdio servers
	// via a short-lived probe Job in the server's namespace writing a
	// well-known ConfigMap. status.observedTools + the Ready/Credentials/
	// Egress/ToolsDiscovered conditions are what Run assembly's fail-closed
	// dangling-tool checks consume. Needs no coordination DB.
	if err := (&mcpserverctrl.Reconciler{}).SetupWithManager(mgr); err != nil {
		ctrl.Log.Error(err, "unable to set up MCPServer discovery reconciler")
		os.Exit(1)
	}

	// Epic D (ISI-3288, plan §2.4): the tool-usage instrumentation spine.
	// The mapper itself is constructed at the Run drive loop (above) — the
	// dispatch feed and the instruments register in one place, so the
	// ksquad_tool_calls_total / ksquad_skill_loads_total /
	// ksquad_mcp_call_duration_seconds series are scrapeable on the
	// controller-runtime registry (the operator's /metrics endpoint) AND fed
	// by live dispatches. The otelgate reconciler watches OTelConfig and
	// applies spec.toolUsage onto the process-wide gate: flipping the CRD
	// field stops and resumes tool-usage spans + metrics mid-process, no
	// restart (story D2).
	if err := (&otelgate.Reconciler{}).SetupWithManager(mgr); err != nil {
		ctrl.Log.Error(err, "unable to set up otelgate reconciler")
		os.Exit(1)
	}

	// ISI-4165: the otelegress reconciler (story 13.8, ISI-3724, ADR-0008
	// M1(b)) is removed. Post collector-consolidation (ISI-4137) the
	// helm-managed collector it used to overlay egress onto is gone; the
	// surviving gateway is otel-operator-managed and egress is static
	// collector-CR config, so the reconciler hot-looped on
	// collector-Deployment-not-found. If OTelConfig→gateway egress sync is
	// ever needed again it must reconcile the OpenTelemetryCollector CR, not
	// raw ConfigMaps (which would fight the otel-operator).
	// Note: the interim collector-selector fix (ISI-4152, PR #392) lived
	// entirely inside the deleted controller and is subsumed by this
	// removal — unregistering the controller stops the hot loop outright.

	// Initialize workspace manager for PVC-based agent workspaces (ISI-2880)
	workspaceManager := workspacepkg.NewWorkspaceManager(mgr.GetClient())

	// Per-Project workspace PVC reconciler (ISI-4127): provisions the claim
	// every PVC-backed Project's agent pods mount shared. Registered through
	// its own SetupWithManager, which names the controller "project-pvc" to
	// stay clear of the repo-sync reconciler's "project" (the same
	// controller-runtime name-uniqueness rule the run-workspace comment
	// below documents).
	if err := projectpvc.NewReconciler(mgr.GetClient()).SetupWithManager(mgr); err != nil {
		ctrl.Log.Error(err, "unable to set up project workspace PVC reconciler")
		os.Exit(1)
	}

	// Initialize network policy manager for team isolation (ISI-2884)
	networkPolicyManager := networkpkg.NewNetworkPolicyManager(mgr.GetClient())

	// Register custom controllers for workspace and network management.
	// The run-workspace controller is RECLAIM-ONLY (ISI-4236): per-Run claims
	// were superseded by the per-Project claim (ISI-4127) that sandbox pods
	// actually mount; this reconciler drains the never-binding per-Run
	// backlog and provisions nothing. Network policies are per-Team.
	// A dedicated controller name is required: controller-runtime derives the
	// name from the primary Kind (lowercased) unless overridden, so a bare
	// For(&Run{}) here collides with the Run drive-loop controller ("run") and
	// For(&Team{}) collides with the Team reconciler ("team"), tripping the
	// "controller with name X already exists" uniqueness check at manager start
	// (surfaced deploying ISI-3488/ISI-3490). Name them for their concern.
	if err := ctrl.NewControllerManagedBy(mgr).
		Named("run-workspace").
		For(&ksquadv1alpha1.Run{}).
		Owns(&corev1.PersistentVolumeClaim{}).
		Complete(workspaceManager); err != nil {
		ctrl.Log.Error(err, "unable to set up workspace manager")
		os.Exit(1)
	}

	if err := ctrl.NewControllerManagedBy(mgr).
		Named("team-networkpolicy").
		For(&ksquadv1alpha1.Team{}).
		Owns(&networkingv1.NetworkPolicy{}).
		Complete(networkPolicyManager); err != nil {
		ctrl.Log.Error(err, "unable to set up network policy manager")
		os.Exit(1)
	}

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		ctrl.Log.Error(err, "unable to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		ctrl.Log.Error(err, "unable to set up ready check")
		os.Exit(1)
	}

	ctrl.Log.Info("starting ksquad-operator", "leaderElection", enableLeaderElection, "controllers", []string{"team", "run", "run-drive", "reposync", "credential", "mcpserver-discovery", "workspace", "project-pvc", "networkpolicy"})
	startErr := mgr.Start(ctx)
	if startErr != nil {
		// ISI-8035: a transient kube-apiserver lease-renewal timeout can lose
		// leadership and return an error here. The old path exited immediately,
		// killing active run-follow goroutines mid-run and dropping the agent
		// final message (ISI-8021/ISI-8024). Drain the in-flight follows FIRST
		// so every lap settles durably, then exit: the restart re-elects and
		// the follow gate picks up from settlement markers — graceful handoff
		// instead of a crash.
		ctrl.Log.Error(startErr, "manager exited with error; draining in-flight A2A follows before exit (graceful handoff, ISI-8035)")
	}
	// Drain in-flight A2A follows so a Run's SSE stream is fully flushed to
	// the run-event sink + telemetry mapper before the process exits (the
	// Dispatcher's graceful-shutdown barrier, ISI-3352).
	if a2aDispatcher != nil {
		a2aDispatcher.Wait()
	}
	if startErr != nil {
		os.Exit(1)
	}
}

// leaderElectionTiming validates the leader-election timing flags and
// returns the controller-runtime lease durations (ISI-8035). Invariant: the
// lease must outlive the renew deadline plus two retry periods (renew
// attempts + jitter + clock-skew margin), else a single failed renewal
// lapses leadership and the manager exits.
func leaderElectionTiming(leaseSeconds, renewSeconds, retrySeconds int) (time.Duration, time.Duration, time.Duration, error) {
	lease := time.Duration(leaseSeconds) * time.Second
	renew := time.Duration(renewSeconds) * time.Second
	retry := time.Duration(retrySeconds) * time.Second
	if leaseSeconds <= 0 || renewSeconds <= 0 || retrySeconds <= 0 {
		return 0, 0, 0, fmt.Errorf("leader-election seconds must be positive: lease=%d renew=%d retry=%d", leaseSeconds, renewSeconds, retrySeconds)
	}
	if lease <= renew+2*retry {
		return 0, 0, 0, fmt.Errorf("lease duration %s must exceed renew deadline %s + 2x retry %s (jitter + clock-skew margin)", lease, renew, retry)
	}
	return lease, renew, retry, nil
}

// shimLogWriter routes the shim subprocess's diagnostic stream (the
// StdioTransport's Stderr — NEVER the SSE channel) into the operator's
// structured log.
type shimLogWriter struct{}

func (shimLogWriter) Write(p []byte) (int, error) {
	ctrl.Log.Info(strings.TrimRight(string(p), "\n"), "src", "shim")
	return len(p), nil
}

// timerRunnable adapts the 3.7 resume timer to the manager's Runnable surface:
// the wake loop runs (and exits) under the manager context, leader-gated with
// every other controller.
type timerRunnable struct{ t *coord.ProdTimer }

// Start implements manager.Runnable.
func (r timerRunnable) Start(ctx context.Context) error { return r.t.Run(ctx) }
