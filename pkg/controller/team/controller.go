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

// Package team implements the Story 4.1 squad-tenancy reconciler (arch §12.1,
// ADR-011): a Team IS a Kubernetes namespace. On every reconcile the
// controller provisions — create-or-update, idempotently — the namespace and
// its least-privilege scaffold (ServiceAccount, namespaced Role/RoleBinding,
// ResourceQuota, LimitRange, and the default-deny + allow-DNS +
// allow-control-plane NetworkPolicy baseline), seeds the preset role.ksquad.io
// Role CRs + manager-prompt ConfigMap into the Team's own namespace (ADR-0033
// D1), and tears the namespace down finalizer-driven on Team deletion.
package team

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sort"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	api "github.com/K8squad/K8squad/api/v1alpha1"
	"github.com/K8squad/K8squad/pkg/modelendpoint"
)

const (
	// FinalizerTenancy guards the namespace teardown path (story 4.1 AC6). A
	// namespaced Team cannot own a cluster-scoped Namespace via
	// ownerReference (Kubernetes GC refuses it), so the finalizer is the only
	// mechanism that can reap the namespace on Team delete. It clears only
	// after the namespace is actually gone — never while it is Terminating.
	FinalizerTenancy = "ksquad.io/tenancy"

	// LabelTeam marks every object the Team reconciler owns, carrying the
	// Team name — the tenancy filter the memory/coord predicates and
	// NetworkPolicy selectors key on.
	LabelTeam = "ksquad.io/team"

	// LabelTeamNamespace carries the Team object's own namespace on every
	// scaffold object. The owner of the scaffold is the (cluster-scoped)
	// squad Namespace, so owner references cannot route events back to the
	// namespaced Team; this label lets the self-healing Watches map a
	// scaffold-object event to the exact Team reconcile request.
	LabelTeamNamespace = "ksquad.io/team-namespace"

	// LabelTenancy marks the tenancy kind of a namespace (squad vs system).
	LabelTenancy = "ksquad.io/tenancy"

	// TenancySquad is the LabelTenancy value of a squad (Team) namespace.
	TenancySquad = "squad"

	// Pod Security Standard labels stamped on every squad namespace: the
	// namespace runs untrusted agent code, so it enforces the restricted
	// profile — the cheapest single hardening available (admission-level,
	// before any pod is even created). The sandbox pods emitted by
	// pkg/sandbox comply (runAsNonRoot, seccomp, no privilege escalation,
	// all capabilities dropped).
	psaEnforceLabel        = "pod-security.kubernetes.io/enforce"
	psaEnforceVersionLabel = "pod-security.kubernetes.io/enforce-version"

	// AgentServiceAccount is the single namespaced ServiceAccount the squad's
	// agent workloads (sandbox pods, Story 4.2) run as. It carries no
	// cluster-scoped grants and no Secret access at all (see agentRole).
	AgentServiceAccount = "ksquad-agent"

	// CredentialTesterRole is the namespaced Role the E3-S2 test-connection
	// surface (ISI-3680, AD-7) depends on: the control-plane apiserver holds
	// NO cluster-wide Secret read (ISI-3671 grants create-only on purpose —
	// the S1 security gate's containment), so its probe path gets a GET-ONLY
	// grant that exists ONLY inside squad team namespaces, provisioned here
	// because Helm cannot bind per-namespace Roles for dynamically created
	// namespaces (same reason the apiserver-writer grant is a ClusterRole:
	// only this reconciler knows the namespace set). get only — no list, no
	// watch, no write: the probe fetches ONE named managed credential.
	CredentialTesterRole = "ksquad-credential-tester"

	// DefaultApiserverServiceAccount is the fallback subject for the
	// credential-tester RoleBinding when the operator is not told the
	// chart-rendered apiserver ServiceAccount name (KSQUAD_APISERVER_
	// SERVICE_ACCOUNT, set exactly by both Helm charts). It matches both
	// charts' default install (ksquad-apiserver / k8squad-apiserver shape).
	DefaultApiserverServiceAccount = "ksquad-apiserver"

	// DefaultApiserverNamespace is the fallback control-plane namespace for
	// the credential-tester RoleBinding subject when POD_NAMESPACE is not
	// set (bare `go run` dev runs; both charts inject POD_NAMESPACE via
	// fieldRef, which is exact).
	DefaultApiserverNamespace = "ksquad-system"

	// SystemNamespace is the control-plane namespace (arch §4: operator,
	// apiserver, memory service, Postgres). The reconciler never provisions
	// into it and fail-closes if a Team would resolve onto it (AC7).
	SystemNamespace = "ksquad-system"

	// condNamespaceReady reports a fully provisioned squad namespace (AC5).
	condNamespaceReady = "NamespaceReady"
	// condNamespaceReserved reports a fail-closed reserved-namespace
	// resolution (AC7).
	condNamespaceReserved = "NamespaceReserved"
	// condNamespaceConflict reports a foreign namespace occupying the
	// derived name (fail-closed; never adopt an unmanaged namespace).
	condNamespaceConflict = "NamespaceConflict"
	// condNamespaceTerminating reports a namespace stuck/progressing through
	// Terminating during Team deletion (AC6) — the finalizer is not cleared
	// while this is active.
	// condTeamReady aggregates overall Team readiness (ISI-7269): True when
	// the tenancy baseline is provisioned AND every MCPServer the Team owns
	// in its squad namespace reports Ready=True (ADR-042). This is the
	// condition the getting-started smoke asserts (kubectl wait
	// --for=condition=Ready team/...) once real credentials and a published
	// operator image are wired on the cluster.
	condTeamReady            = "Ready"
	condNamespaceTerminating = "NamespaceTerminating"
	// condNamespaceDraining reports a teardown held by live Runs in the
	// squad namespace (ISI-8117 generation-rotation drain: the squad
	// namespace IS the generation — its name hashes the Team UID — so
	// deleting it under queued or in-flight Runs strands their dispatch).
	condNamespaceDraining = "NamespaceDraining"
	// runDrainDeadline bounds the ISI-8117 drain: how long live Runs may
	// hold the namespace before teardown wins (a zombie Run must not
	// wedge Team deletion — and the team name — forever).
	runDrainDeadline = 10 * time.Minute
	// runDrainRequeue is the drain poll interval.
	runDrainRequeue = 20 * time.Second
	// condRolePresetsReady reports the preset Role CRs + manager-prompt
	// ConfigMap asserted into the Team's OWN namespace (ADR-0033 D1,
	// ISI-7365/ISI-7353) — the seeded set the starter squad's roleRefs
	// resolve against. Sits alongside NamespaceReady: the scaffold namespace
	// and the preset seed are separate targets with separate failure modes.
	condRolePresetsReady = "RolePresetsReady"
	// condSkillPresetsReady reports the preset Skill CRs (bmad, github,
	// task-io — the catalog-backed default skill set) asserted into the
	// Team's OWN namespace (ISI-8721, parent ISI-8719): the product
	// otherwise ships ZERO default Skills, which leaves the console skill
	// list empty for every new user (the live onboarding report behind
	// ISI-8719) and the starter Roles' defaultSkills refs dangling. Sits
	// alongside RolePresetsReady for the same reason — separate targets,
	// separate failure modes.
	condSkillPresetsReady = "SkillPresetsReady"
)

// Clock returns the timestamp stamped onto condition transitions. It is a
// field so tests pin it and a no-op requeue produces byte-identical status.
type Clock func() metav1.Time

// errNamespaceTerminating signals provision found the squad namespace in
// Terminating state: the reconcile requeues (terminatingRequeue) and waits
// for the namespace to be fully removed before re-provisioning (F8).
var errNamespaceTerminating = errors.New("squad namespace is terminating")

// terminatingRequeue is how long a provision blocked on a Terminating
// namespace waits before re-checking (F8). Namespace deletion is eventually
// driven by the apiserver, so a coarse backoff is enough — but it must be
// short enough that a delete/recreate Team converges promptly.
const terminatingRequeue = 30 * time.Second

// Reconciler provisions the §12.1 squad tenancy scaffold for each Team.
type Reconciler struct {
	client.Client
	// Now defaults to metav1.Now when nil.
	Now Clock
	// ControlPlaneNamespace is the namespace the allow-control-plane
	// NetworkPolicy opens egress to (the §12.2 companion). Defaults to
	// SystemNamespace; overridable for non-standard installs.
	ControlPlaneNamespace string
	// DNSNamespace is the namespace the allow-DNS companion opens egress to.
	// Defaults to kube-system (cluster DNS).
	DNSNamespace string
	// ApiserverNamespace is the control-plane namespace the E3-S2
	// credential-tester RoleBinding's ServiceAccount subject lives in (the
	// apiserver runs there). Defaults to DefaultApiserverNamespace; the
	// charts inject POD_NAMESPACE, which is exact.
	ApiserverNamespace string
	// ApiserverServiceAccount is the apiserver ServiceAccount name the
	// credential-tester RoleBinding binds. Defaults to
	// DefaultApiserverServiceAccount; the charts render the exact fullname
	// into KSQUAD_APISERVER_SERVICE_ACCOUNT.
	ApiserverServiceAccount string
	// TelemetryTarget, when set, re-opens squad egress to the OTLP gateway
	// (ISI-4188 gap 9): the sandbox supervisor's span/metric/log export dies
	// silently against the team default-deny otherwise. Nil keeps the
	// telemetry-egress companion out of the scaffold (the stdout-export
	// posture needs no hole). Exactly one of Namespace/IP is set.
	TelemetryTarget *TelemetryTarget

	// FinalizeExportS3, when set, provisions the per-team finalize-export S3
	// credential Secret (ISI-8701/ISI-8700): the ISI-8621 snapshot-export
	// writer Job EnvFroms it from the squad namespace, so EVERY team must
	// carry it — not just the ones an operator seeded by hand. Nil keeps the
	// companion out of the scaffold (finalize-export dark / contract
	// incomplete), exactly like TelemetryTarget.
	FinalizeExportS3 *FinalizeExportS3Secret
}

// TelemetryTarget is the parsed egress destination for the OTLP gateway: an
// in-cluster Service DNS name (otel-gateway-collector.observability:4317)
// maps to a namespaceSelector+port peer; a bare IP maps to an ipBlock /32
// peer. Namespace and IP are mutually exclusive.
type TelemetryTarget struct {
	Namespace string
	IP        string
	Port      int32
}

// TelemetryTargetFromEndpoint parses an OTEL_EXPORTER_OTLP_ENDPOINT value
// (with or without scheme) into a TelemetryTarget. Returns nil for an empty
// endpoint or a bare hostname with no namespace label — an unparseable target
// must not silently widen egress.
func TelemetryTargetFromEndpoint(endpoint string) *TelemetryTarget {
	ep := strings.TrimSpace(endpoint)
	if ep == "" {
		return nil
	}
	if i := strings.Index(ep, "://"); i >= 0 {
		ep = ep[i+3:]
	}
	host, portStr := ep, ""
	if i := strings.LastIndex(ep, ":"); i >= 0 {
		host, portStr = ep[:i], ep[i+1:]
	}
	port := int32(4317)
	if portStr != "" {
		if p, err := strconv.ParseInt(portStr, 10, 32); err == nil && p > 0 {
			port = int32(p)
		}
	}
	if ip := net.ParseIP(host); ip != nil {
		return &TelemetryTarget{IP: host, Port: port}
	}
	labels := strings.Split(host, ".")
	if len(labels) < 2 || labels[1] == "" {
		return nil
	}
	return &TelemetryTarget{Namespace: labels[1], Port: port}
}

//+kubebuilder:rbac:groups=ksquad.io,resources=teams,verbs=get;list;watch;update;patch
//+kubebuilder:rbac:groups=ksquad.io,resources=teams/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=ksquad.io,resources=teams/finalizers,verbs=update;patch
//+kubebuilder:rbac:groups="",resources=namespaces,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups="",resources=serviceaccounts,verbs=get;list;watch;create;update;patch
//+kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=roles;rolebindings,verbs=get;list;watch;create;update;patch
//+kubebuilder:rbac:groups=ksquad.io,resources=roles,verbs=get;list;watch;create;update;patch
//+kubebuilder:rbac:groups=ksquad.io,resources=skills,verbs=get;list;watch;create;update;patch
//+kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch;create;update;patch
//+kubebuilder:rbac:groups="",resources=resourcequotas;limitranges,verbs=get;list;watch;create;update;patch
//+kubebuilder:rbac:groups=networking.k8s.io,resources=networkpolicies,verbs=get;list;watch;create;update;patch
//+kubebuilder:rbac:groups=ksquad.io,resources=mcpservers,verbs=get;list;watch;create;update;patch
//+kubebuilder:rbac:groups=ksquad.io,resources=mcpservers/status,verbs=get;update;patch
//+kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch;create;update;patch
//+kubebuilder:rbac:groups=ksquad.io,resources=agents,verbs=get;list;watch
//+kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch

// Reconcile drives a Team to its provisioned squad namespace (or through
// finalizer teardown on deletion). It is idempotent: a steady-state requeue
// converges with zero writes (AC5).
func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := log.FromContext(ctx)

	var teamObj api.Team
	if err := r.Get(ctx, req.NamespacedName, &teamObj); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	// Teardown path (AC6): the Team is being deleted — reap the namespace
	// before the finalizer clears.
	if !teamObj.DeletionTimestamp.IsZero() {
		return r.teardown(ctx, &teamObj)
	}

	// Provision path: add the finalizer before any object is created, so a
	// Team deleted mid-provision still tears its namespace down.
	if !containsString(FinalizerTenancy, teamObj.Finalizers) {
		patch := client.MergeFrom(teamObj.DeepCopy())
		teamObj.Finalizers = append(teamObj.Finalizers, FinalizerTenancy)
		if err := r.Patch(ctx, &teamObj, patch); err != nil {
			return ctrl.Result{}, fmt.Errorf("add tenancy finalizer: %w", err)
		}
	}

	nsName, err := r.resolveNamespace(ctx, &teamObj)
	if err != nil {
		return ctrl.Result{}, err
	}

	if err := r.provision(ctx, &teamObj, nsName); err != nil {
		if errors.Is(err, errNamespaceTerminating) {
			// The squad namespace exists but is draining (F8): requeue and
			// wait for it to be fully gone instead of hammering the API
			// with opaque "unable to create new content in namespace …
			// terminating" errors from every scaffold ensure.
			return ctrl.Result{RequeueAfter: terminatingRequeue}, nil
		}
		return ctrl.Result{}, err
	}

	// Readiness is legible, never assumed (AC5). Condition REMOVAL counts
	// as a change too: a healed conflict/reserved/terminating state must
	// not leave its fail-closed condition persisted next to
	// NamespaceReady=True (PR #89 follow-up F3).
	changed := r.setCondition(&teamObj, condNamespaceReady, metav1.ConditionTrue,
		"TenancyProvisioned", fmt.Sprintf("namespace %s provisioned with SA/RBAC/quota/LimitRange/NetworkPolicy baseline", nsName))
	// ISI-7269: aggregate overall readiness. Tenancy is provisioned at this
	// point; the Team is Ready when every MCPServer it owns in the squad
	// namespace also aggregates Ready=True. The MCPServer watch maps server
	// events back to the owning Team, so no polling requeue is needed.
	ready, total, pending, err := r.ownedMCPServerReadiness(ctx, &teamObj, nsName)
	if err != nil {
		return ctrl.Result{}, err
	}
	if total > 0 && ready == total {
		if r.setCondition(&teamObj, condTeamReady, metav1.ConditionTrue, "TeamReady",
			fmt.Sprintf("namespace %s provisioned and %d/%d owned MCPServers Ready", nsName, ready, total)) {
			changed = true
		}
	} else {
		msg := fmt.Sprintf("namespace %s provisioned; %d/%d owned MCPServers Ready", nsName, ready, total)
		if len(pending) > 0 {
			msg += " (waiting on " + strings.Join(pending, ", ") + ")"
		} else {
			msg += " (no owned MCPServers discovered yet)"
		}
		if r.setCondition(&teamObj, condTeamReady, metav1.ConditionFalse, "MCPServersNotReady", msg) {
			changed = true
		}
	}
	if clearConditions(&teamObj, condNamespaceReserved, condNamespaceConflict, condNamespaceTerminating) {
		changed = true
	}

	// ADR-0033 D1 (ISI-7365, closing ISI-7353): seed the preset Role CRs +
	// the manager-prompt ConfigMap into the Team's OWN namespace — where
	// Agents live and roleRefs resolve (provision() above targets the
	// derived ksquad-team-* execution namespace instead). Runs AFTER the
	// scaffold conditions so a seed failure leaves the honest split state
	// NamespaceReady=True + RolePresetsReady=False while the returned error
	// requeues.
	presetReason := "RolePresetsSeeded"
	presetMsg := fmt.Sprintf("preset Role CRs + role-manager-prompt ConfigMap asserted into team namespace %s (SSA field owner %s)", teamObj.Namespace, RolePresetFieldManager)
	seeded, err := r.ensureRolePresets(ctx, &teamObj)
	if err != nil {
		r.setCondition(&teamObj, condRolePresetsReady, metav1.ConditionFalse, "RolePresetsSeedFailed", err.Error())
		if uerr := r.Status().Update(ctx, &teamObj); uerr != nil {
			log.Error(uerr, "record RolePresetsReady=False", "condition", condRolePresetsReady)
		}
		return ctrl.Result{}, fmt.Errorf("seed role presets: %w", err)
	}
	if !seeded {
		presetReason = "RolePresetsSkipped"
		presetMsg = fmt.Sprintf("team namespace %s is reserved; preset seed skipped by policy", teamObj.Namespace)
	}
	if r.setCondition(&teamObj, condRolePresetsReady, metav1.ConditionTrue, presetReason, presetMsg) {
		changed = true
	}

	// ISI-8721 (parent ISI-8719): seed the preset Skill CRs into the Team's
	// OWN namespace with the same SSA re-assert discipline as the role
	// presets above — the product otherwise ships ZERO default Skills (the
	// onboarding gap hit live: empty console skill list for a new user,
	// role-implementer's defaultSkills → github dangling).
	skillReason := "SkillPresetsSeeded"
	skillMsg := fmt.Sprintf("preset Skill CRs asserted into team namespace %s (SSA field owner %s)", teamObj.Namespace, SkillPresetFieldManager)
	skillSeeded, err := r.ensureSkillPresets(ctx, &teamObj)
	if err != nil {
		r.setCondition(&teamObj, condSkillPresetsReady, metav1.ConditionFalse, "SkillPresetsSeedFailed", err.Error())
		if uerr := r.Status().Update(ctx, &teamObj); uerr != nil {
			log.Error(uerr, "record SkillPresetsReady=False", "condition", condSkillPresetsReady)
		}
		return ctrl.Result{}, fmt.Errorf("seed skill presets: %w", err)
	}
	if !skillSeeded {
		skillReason = "SkillPresetsSkipped"
		skillMsg = fmt.Sprintf("team namespace %s is reserved; preset skill seed skipped by policy", teamObj.Namespace)
	}
	if r.setCondition(&teamObj, condSkillPresetsReady, metav1.ConditionTrue, skillReason, skillMsg) {
		changed = true
	}
	if changed || teamObj.Status.ObservedGeneration != teamObj.Generation {
		teamObj.Status.ObservedGeneration = teamObj.Generation
		if err := r.Status().Update(ctx, &teamObj); err != nil {
			return ctrl.Result{}, fmt.Errorf("update team status: %w", err)
		}
	}
	log.V(1).Info("team tenancy reconciled", "namespace", nsName)
	return ctrl.Result{}, nil
}

// FinalizeExportS3Secret is the per-team finalize-export S3 credential
// contract (ISI-8701): an Opaque Secret named Name in the squad namespace
// carrying the AWS_ACCESS_KEY_ID / AWS_SECRET_ACCESS_KEY keys the
// snapshot-export writer Job EnvFroms (internal/buildbrowser/exportjob).
// The pair is the well-known no-IAM RustFS root credential — read-only is
// route-enforced at the VIP proxy (ISI-8697) — carried from operator
// config, never coded here.
type FinalizeExportS3Secret struct {
	Name            string
	AccessKeyID     string
	SecretAccessKey string
}

// FinalizeExportS3FromEnv projects the operator env onto the per-team
// finalize-export S3 credential Secret (ISI-8701). The contract must be
// FULLY specified — feature flag, Secret name and both credential keys —
// or the answer is nil: a half-provisioned Secret (present but unusable)
// is worse than none, because the writer Job fails the same way either
// way while a nil spec keeps the scaffold untouched.
func FinalizeExportS3FromEnv(getenv func(string) string) *FinalizeExportS3Secret {
	if v := strings.TrimSpace(getenv("KSQUAD_FINALIZE_EXPORT_ENABLED")); v == "" || v == "false" || v == "0" {
		return nil
	}
	spec := &FinalizeExportS3Secret{
		Name:            strings.TrimSpace(getenv("KSQUAD_FINALIZE_EXPORT_S3_SECRET")),
		AccessKeyID:     strings.TrimSpace(getenv("KSQUAD_FINALIZE_EXPORT_S3_ACCESS_KEY_ID")),
		SecretAccessKey: strings.TrimSpace(getenv("KSQUAD_FINALIZE_EXPORT_S3_SECRET_ACCESS_KEY")),
	}
	if spec.Name == "" || spec.AccessKeyID == "" || spec.SecretAccessKey == "" {
		return nil
	}
	return spec
}

// finalizeExportS3Secret builds the per-team finalize-export S3 credential
// Secret (ISI-8701). stringData keeps the payload plain in the operator —
// the API server does the base64 — and mergePayload restores drifted keys
// on reconcile, so the Secret self-heals exactly like the rest of the
// scaffold.
func finalizeExportS3Secret(ns string, teamObj *api.Team, spec *FinalizeExportS3Secret) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: ns,
			Name:      spec.Name,
			Labels:    managedLabels(teamObj),
		},
		Type: corev1.SecretTypeOpaque,
		StringData: map[string]string{
			"AWS_ACCESS_KEY_ID":     spec.AccessKeyID,
			"AWS_SECRET_ACCESS_KEY": spec.SecretAccessKey,
		},
	}
}

// foldedSecretData returns the Secret's effective data — Data overlaid by
// StringData, the API server's own precedence — so a desired built with
// StringData and an existing stored as Data compare on the same plane.
func foldedSecretData(s *corev1.Secret) map[string][]byte {
	out := make(map[string][]byte, len(s.Data)+len(s.StringData))
	for k, v := range s.Data {
		out[k] = v
	}
	for k, v := range s.StringData {
		out[k] = []byte(v)
	}
	return out
}

// resolveNamespace returns the Team's squad namespace, deriving and recording
// it on first resolution and reading it back from status.namespace afterwards
// (AC1: rename-safe). It fail-closes on a reserved namespace (AC7).
func (r *Reconciler) resolveNamespace(ctx context.Context, teamObj *api.Team) (string, error) {
	if ns := teamObj.Status.Namespace; ns != "" {
		if IsReservedNamespace(ns) {
			setErrorCondition(ctx, r, teamObj, condNamespaceReserved,
				fmt.Sprintf("status.namespace %q is a reserved system namespace; refusing to provision (AC7)", ns))
			return "", fmt.Errorf("team %s: namespace %q is reserved", teamObj.Name, ns)
		}
		return ns, nil
	}

	ns := NamespaceNameFor(teamObj)
	if IsReservedNamespace(ns) {
		setErrorCondition(ctx, r, teamObj, condNamespaceReserved,
			fmt.Sprintf("derived namespace %q collides with a reserved system namespace; refusing to provision (AC7)", ns))
		return "", fmt.Errorf("team %s: derived namespace %q is reserved", teamObj.Name, ns)
	}

	patch := client.MergeFrom(teamObj.DeepCopy())
	teamObj.Status.Namespace = ns
	if err := r.Status().Patch(ctx, teamObj, patch); err != nil {
		return "", fmt.Errorf("record status.namespace: %w", err)
	}
	return ns, nil
}

// provision ensures the namespace and its scaffold exist and match the
// desired state (create-or-update — AC5 idempotent).
func (r *Reconciler) provision(ctx context.Context, teamObj *api.Team, nsName string) error {
	ns, err := r.ensureNamespace(ctx, teamObj, nsName)
	if err != nil {
		return err
	}

	objects := []client.Object{
		agentServiceAccount(nsName, teamObj),
		agentRole(nsName, teamObj),
		agentRoleBinding(nsName, teamObj),
		credentialTesterRole(nsName, teamObj),
		credentialTesterRoleBinding(nsName, teamObj, r.apiserverNamespace(), r.apiserverServiceAccount()),
		squadResourceQuota(nsName, teamObj),
		squadLimitRange(nsName, teamObj),
		defaultDenyNetworkPolicy(nsName, teamObj),
		allowDNSNetworkPolicy(nsName, teamObj, r.dnsNamespace()),
		allowControlPlaneNetworkPolicy(nsName, teamObj, r.controlPlaneNamespace()),
	}
	// ISI-4188 gap 9: telemetry-egress companion — only when the deployment
	// configured an OTLP gateway target (the stdout-export posture gets no
	// hole). Corner: an operator that later LOSES its telemetry target leaves
	// the last-rendered policy in place until the namespace turns over; the
	// policy then allows egress to a target nothing dials.
	if tt := r.TelemetryTarget; tt != nil {
		objects = append(objects, allowTelemetryNetworkPolicy(nsName, teamObj, tt))
	}
	// ISI-4920: BYO-model egress companion — a team whose composition agents
	// dial a BYO endpoint (Agent.spec.modelEndpointRef, e.g. a LAN Ollama at
	// 10.0.0.185:11434) needs egress to it re-opened past ksquad-default-deny,
	// exactly as the telemetry companion re-opens the OTLP gateway. Without it
	// the agent CLI fails every run with "Cannot connect to API" and the
	// operator loops retry→settle forever (the ISI-4829 symptom). Resolution
	// is best-effort (see byoModelTargets); no target ⇒ no policy, so a
	// paid-provider team gets no hole.
	if byo := byoModelEgressNetworkPolicy(nsName, teamObj, r.byoModelTargets(ctx, teamObj)); byo != nil {
		objects = append(objects, byo)
	}
	// ISI-5473: egress-proxy companion — a team whose Projects reference an
	// EgressPolicy with spec.proxy set routes its FQDN model traffic (e.g.
	// api.deepseek.com behind CloudFront — rotating IPs core NetworkPolicy
	// cannot match) through a per-squad forward proxy instead of a direct
	// allowlist. Opens egress to the proxy addr:port ONLY; the proxy — not this
	// policy — decides the reachable upstreams. No referenced proxy ⇒ no policy.
	// Best-effort resolution via Project.spec.egressPolicyRef (see
	// egressProxyTargets), mirroring the byo-model companion above.
	if proxy := egressProxyNetworkPolicy(nsName, teamObj, r.egressProxyTargets(ctx, teamObj)); proxy != nil {
		objects = append(objects, proxy)
	}
	// ISI-8701 (ISI-8700/ISI-8697): the finalize-export S3 credential
	// companion. The ISI-8621 snapshot-export writer Job EnvFroms the
	// <FinalizeExportS3.Name> Secret from the squad namespace, so it must
	// exist for EVERY team — not just the two ProxOps-seeded ones. Nil spec
	// ⇒ no companion (dark default); ensureOwned makes it idempotent and
	// self-healing, so existing teams are backfilled on their next reconcile
	// and drifted credentials are restored.
	if r.FinalizeExportS3 != nil {
		objects = append(objects, finalizeExportS3Secret(nsName, teamObj, r.FinalizeExportS3))
	}
	for _, obj := range objects {
		if err := ensureOwned(ctx, r.Client, obj, ns.UID); err != nil {
			return fmt.Errorf("ensure %T %s/%s: %w", obj, obj.GetNamespace(), obj.GetName(), err)
		}
	}
	// ADR-0024a S1 (ISI-4867): the built-in memory-authoring MCPServer. Kept
	// out of the ensureOwned loop above because it also needs a status
	// subresource seed (observedTools), which the spec-only ensureOwned path
	// does not write.
	if err := r.ensureAuthoringMCPServer(ctx, teamObj, nsName, ns.UID); err != nil {
		return fmt.Errorf("ensure authoring MCPServer: %w", err)
	}
	// ADR-0024c D1 (ISI-5138): built-in memory-discussion MCPServer for
	// source=discussion thread-runs (discussion_search + discussion_post).
	if err := r.ensureDiscussionMCPServer(ctx, teamObj, nsName, ns.UID); err != nil {
		return fmt.Errorf("ensure discussion MCPServer: %w", err)
	}
	// ISI-5276 (WS-B of ISI-5270): built-in memory-search MCPServer for
	// cross-ticket work-item search. Injected for EVERY run (not capability- or
	// source-gated), so the tool reaches agents in both ticket and discussion runs.
	if err := r.ensureSearchMCPServer(ctx, teamObj, nsName, ns.UID); err != nil {
		return fmt.Errorf("ensure search MCPServer: %w", err)
	}
	return nil
}

// ensureNamespace creates the squad namespace if absent and returns it. A
// namespace that exists without the tenancy labels is foreign — the reconciler
// never adopts it (fail-closed condition, AC7 discipline). A managed
// namespace whose Pod Security labels drifted has them restored.
func (r *Reconciler) ensureNamespace(ctx context.Context, teamObj *api.Team, nsName string) (*corev1.Namespace, error) {
	var ns corev1.Namespace
	err := r.Get(ctx, types.NamespacedName{Name: nsName}, &ns)
	if apierrors.IsNotFound(err) {
		created := &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name:   nsName,
				Labels: namespaceLabels(teamObj),
			},
		}
		if err := r.Create(ctx, created); err != nil {
			if apierrors.IsAlreadyExists(err) {
				return nil, fmt.Errorf("namespace %s: lost create race", nsName)
			}
			return nil, fmt.Errorf("create squad namespace: %w", err)
		}
		return created, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get squad namespace: %w", err)
	}
	if ns.Labels[LabelTeam] != teamObj.Name || ns.Labels[LabelTenancy] != TenancySquad {
		setErrorCondition(ctx, r, teamObj, condNamespaceConflict,
			fmt.Sprintf("namespace %s exists but is not managed by this Team (missing %s/%s labels); refusing to adopt", nsName, LabelTeam, LabelTenancy))
		return nil, fmt.Errorf("team %s: namespace %s is not squad-managed", teamObj.Name, nsName)
	}
	// A managed namespace that is Terminating (deleted out-of-band, or the
	// old namespace of a delete/recreate cycle) cannot take new content:
	// every scaffold ensure would fail with the opaque "unable to create
	// new content in namespace … terminating" API error. Surface the real
	// state as a condition and let Reconcile wait for it to be gone (F8).
	if !ns.DeletionTimestamp.IsZero() {
		clearConditions(teamObj, condNamespaceReady)
		r.setCondition(teamObj, condNamespaceTerminating, metav1.ConditionTrue, "WaitForGone",
			fmt.Sprintf("namespace %s is Terminating; holding provision until it is fully removed (the recorded name will be re-provisioned cleanly once it is gone)", nsName))
		if err := r.Status().Update(ctx, teamObj); err != nil {
			log.FromContext(ctx).Error(err, "record terminating condition", "condition", condNamespaceTerminating)
		}
		return nil, errNamespaceTerminating
	}
	// Restore drifted managed labels (PSA enforce set, team-namespace
	// routing label) without touching foreign labels.
	if mergeLabels(&ns, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Labels: namespaceLabels(teamObj)}}) {
		if err := r.Update(ctx, &ns); err != nil {
			return nil, fmt.Errorf("restore squad namespace labels: %w", err)
		}
	}
	return &ns, nil
}

// teardown implements the AC6 finalizer path: delete the squad namespace and
// clear the finalizer only after it is fully gone. While the namespace is
// Terminating (a contained resource's own finalizer wedging it), the Team
// finalizer stays and the NamespaceTerminating condition is kept fresh.
func (r *Reconciler) teardown(ctx context.Context, teamObj *api.Team) (ctrl.Result, error) {
	if !containsString(FinalizerTenancy, teamObj.Finalizers) {
		return ctrl.Result{}, nil
	}

	nsName := teamObj.Status.Namespace
	if nsName == "" {
		// Nothing was ever provisioned — just release the Team.
		return ctrl.Result{}, r.removeFinalizer(ctx, teamObj)
	}

	var ns corev1.Namespace
	err := r.Get(ctx, types.NamespacedName{Name: nsName}, &ns)
	switch {
	case apierrors.IsNotFound(err):
		// Namespace fully gone: teardown complete, finalizer may clear.
		clearConditions(teamObj, condNamespaceTerminating, condNamespaceDraining)
		return ctrl.Result{}, r.removeFinalizer(ctx, teamObj)
	case err != nil:
		return ctrl.Result{}, fmt.Errorf("get namespace %s during teardown: %w", nsName, err)
	}

	// Never touch a namespace we do not manage (foreign label check again —
	// the name was recorded by us, but verify at delete time too). The
	// check mirrors ensureNamespace exactly: BOTH the team label and the
	// tenancy label must match. Checking only ksquad.io/team here would be
	// asymmetric with provision — a namespace provision refused to adopt
	// (tenancy label wrong, team label coincidentally right) could still be
	// deleted on Team delete (PR #89 follow-up F1).
	if ns.Labels[LabelTeam] != teamObj.Name || ns.Labels[LabelTenancy] != TenancySquad {
		return ctrl.Result{}, r.removeFinalizer(ctx, teamObj)
	}

	// ISI-8117 generation-rotation drain: hold the namespace deletion
	// while non-terminal Runs exist — deleting the generation namespace
	// under queued/in-flight Runs deletes the Run CRs with it and strands
	// their dispatch (and re-creating the Team under the same name then
	// collides at compose). Bounded by runDrainDeadline so a zombie Run
	// cannot wedge Team deletion forever; past the deadline teardown wins
	// and the reaper family (rundrive lease-death, ISI-4310 gone-sandbox)
	// owns the stragglers.
	if ns.DeletionTimestamp.IsZero() {
		live, derr := r.liveRunsInNamespace(ctx, nsName)
		if derr != nil {
			return ctrl.Result{}, fmt.Errorf("drain check for namespace %s: %w", nsName, derr)
		}
		if len(live) > 0 && !r.drainDeadlinePassed(teamObj) {
			r.setCondition(teamObj, condNamespaceDraining, metav1.ConditionTrue,
				"NamespaceDraining", fmt.Sprintf("namespace %s draining: %d non-terminal Run(s); tenancy finalizer held until they finish (drain deadline %s)", nsName, len(live), runDrainDeadline))
			if serr := r.Status().Update(ctx, teamObj); serr != nil {
				return ctrl.Result{}, fmt.Errorf("update team status during drain: %w", serr)
			}
			return ctrl.Result{RequeueAfter: runDrainRequeue}, nil
		}
		clearConditions(teamObj, condNamespaceDraining)
		if err := r.Delete(ctx, &ns); err != nil && !apierrors.IsNotFound(err) {
			return ctrl.Result{}, fmt.Errorf("delete squad namespace %s: %w", nsName, err)
		}
	}

	// Still present (deleting or about to): surface the stuck state and keep
	// requeueing — the finalizer must not clear while Terminating (AC6).
	r.setCondition(teamObj, condNamespaceTerminating, metav1.ConditionTrue,
		"NamespaceTerminating", fmt.Sprintf("namespace %s is terminating; tenancy finalizer held until it is gone", nsName))
	if err := r.Status().Update(ctx, teamObj); err != nil {
		return ctrl.Result{}, fmt.Errorf("update team status during teardown: %w", err)
	}
	// Deprecated Result.Requeue (controller-runtime 0.24) → a fixed-interval
	// RequeueAfter with the same terminatingRequeue used by the provision-side
	// wait (line ~186): both poll a Terminating namespace until it is gone.
	return ctrl.Result{RequeueAfter: terminatingRequeue}, nil
}

// liveRunsInNamespace lists the Runs still holding a non-terminal phase
// in the squad namespace — the drain set for teardown (ISI-8117). An
// empty phase counts as live: an intake-minted Run starts phase-less and
// queued.
func (r *Reconciler) liveRunsInNamespace(ctx context.Context, ns string) ([]api.Run, error) {
	var runs api.RunList
	if err := r.List(ctx, &runs, client.InNamespace(ns)); err != nil {
		return nil, fmt.Errorf("list runs in %s: %w", ns, err)
	}
	live := make([]api.Run, 0, len(runs.Items))
	for i := range runs.Items {
		if !runPhaseTerminal(runs.Items[i].Status.Phase) {
			live = append(live, runs.Items[i])
		}
	}
	return live, nil
}

// runPhaseTerminal is the terminal set of the Run phase machine (arch §8).
// Everything else — Pending, Claiming, Running, Paused, Canceling, and
// the empty phase of a freshly minted Run — is still owed dispatch.
func runPhaseTerminal(p api.RunPhase) bool {
	switch p {
	case api.RunPhaseSucceeded, api.RunPhaseFailed, api.RunPhaseCancelled:
		return true
	default:
		return false
	}
}

// drainDeadlinePassed reports whether NamespaceDraining has been True
// longer than runDrainDeadline (ISI-8117): the condition
// lastTransitionTime is the drain start, so no extra state is kept.
func (r *Reconciler) drainDeadlinePassed(teamObj *api.Team) bool {
	cond := meta.FindStatusCondition(teamObj.Status.Conditions, condNamespaceDraining)
	if cond == nil || cond.Status != metav1.ConditionTrue {
		return false
	}
	now := metav1.Now()
	if r.Now != nil {
		now = r.Now()
	}
	return now.Sub(cond.LastTransitionTime.Time) >= runDrainDeadline
}

func (r *Reconciler) removeFinalizer(ctx context.Context, teamObj *api.Team) error {
	patch := client.MergeFrom(teamObj.DeepCopy())
	teamObj.Finalizers = removeString(FinalizerTenancy, teamObj.Finalizers)
	if err := r.Patch(ctx, teamObj, patch); err != nil {
		return fmt.Errorf("remove tenancy finalizer: %w", err)
	}
	return nil
}

func (r *Reconciler) controlPlaneNamespace() string {
	if r.ControlPlaneNamespace == "" {
		return SystemNamespace
	}
	return r.ControlPlaneNamespace
}

// SetupWithManager registers the Team reconciler. The manager-managed client
// is adopted when one was not injected (tests inject a fake).
//
// Besides the Team itself, the controller WATCHES the scaffold kinds (and
// the namespace): deleting e.g. ksquad-default-deny must self-heal on the
// next event, not wait for the next Team write or the manager's 10h resync
// while the namespace runs wide open. Owns() cannot be used — it maps
// events via owner reference, and the scaffold's owner is the squad
// Namespace, not the Team — so each watch maps via the
// ksquad.io/team + ksquad.io/team-namespace labels instead.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.Client == nil {
		r.Client = mgr.GetClient()
	}
	scaffoldEvents := handler.EnqueueRequestsFromMapFunc(func(_ context.Context, obj client.Object) []reconcile.Request {
		return requestsForScaffoldObject(obj)
	})
	return ctrl.NewControllerManagedBy(mgr).
		For(&api.Team{}).
		Watches(&corev1.Namespace{}, scaffoldEvents).
		Watches(&corev1.ServiceAccount{}, scaffoldEvents).
		Watches(&rbacv1.Role{}, scaffoldEvents).
		Watches(&rbacv1.RoleBinding{}, scaffoldEvents).
		Watches(&corev1.ResourceQuota{}, scaffoldEvents).
		Watches(&corev1.LimitRange{}, scaffoldEvents).
		Watches(&networkingv1.NetworkPolicy{}, scaffoldEvents).
		Watches(&api.MCPServer{}, scaffoldEvents).
		// ADR-0033 D1: the seeded preset Role CRs + manager-prompt ConfigMap
		// live in the Team's own namespace, label back-referenced (NOT
		// owner-referenced — a namespace can host several Teams and the
		// presets are shared per-namespace state; an ownerRef would GC them
		// from under sibling Teams). Watching them keeps the seed
		// self-healing exactly like the scaffold kinds above.
		Watches(&api.Role{}, scaffoldEvents).
		Watches(&corev1.ConfigMap{}, scaffoldEvents).
		Named("team").
		Complete(r)
}

// requestsForScaffoldObject maps a scaffold/namespace object event back to
// the reconcile request of the Team that owns it, via the routing labels.
// Objects without both labels (anything not provisioned by this
// controller) map to nothing.
func requestsForScaffoldObject(obj client.Object) []reconcile.Request {
	labels := obj.GetLabels()
	team, okTeam := labels[LabelTeam]
	teamNS, okNS := labels[LabelTeamNamespace]
	if !okTeam || !okNS || team == "" || teamNS == "" {
		return nil
	}
	return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: team, Namespace: teamNS}}}
}

func (r *Reconciler) dnsNamespace() string {
	if r.DNSNamespace == "" {
		return "kube-system"
	}
	return r.DNSNamespace
}

func (r *Reconciler) apiserverNamespace() string {
	if r.ApiserverNamespace == "" {
		return DefaultApiserverNamespace
	}
	return r.ApiserverNamespace
}

func (r *Reconciler) apiserverServiceAccount() string {
	if r.ApiserverServiceAccount == "" {
		return DefaultApiserverServiceAccount
	}
	return r.ApiserverServiceAccount
}

// --- desired objects -------------------------------------------------------

// namespaceLabels is the desired label set of a squad namespace.
func namespaceLabels(teamObj *api.Team) map[string]string {
	return map[string]string{
		LabelTeam:              teamObj.Name,
		LabelTeamNamespace:     teamObj.Namespace,
		LabelTenancy:           TenancySquad,
		psaEnforceLabel:        "restricted",
		psaEnforceVersionLabel: "latest",
	}
}

// managedLabels are stamped on every object the reconciler owns.
func managedLabels(teamObj *api.Team) map[string]string {
	return map[string]string{
		LabelTeam:                      teamObj.Name,
		LabelTeamNamespace:             teamObj.Namespace,
		LabelTenancy:                   TenancySquad,
		"app.kubernetes.io/managed-by": "ksquad-operator",
	}
}

// agentServiceAccount is the least-privilege SA sandbox pods run as (story
// 4.2 AC3). API-token automounting is off: a sandbox never talks to the
// Kubernetes API, so it gets no credentials to.
func agentServiceAccount(ns string, teamObj *api.Team) *corev1.ServiceAccount {
	automount := false
	return &corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: ns,
			Name:      AgentServiceAccount,
			Labels:    managedLabels(teamObj),
		},
		AutomountServiceAccountToken: &automount,
	}
}

// agentRole is the §12.1 least-privilege floor (story 4.1 AC2, the D2 crux):
//
//   - namespaced Role only — never a ClusterRole/ClusterRoleBinding;
//   - no wildcard resources/verbs, no nonResourceURLs, no cross-namespace reach;
//   - NO Secret access at all. A namespace-wide secrets get/list on the shared
//     squad SA would let any Run read every principal's BYO Secret, defeating
//     per-principal scoping (§9.4/story 4.5). Per-principal credentials are
//     injected as env/volumes at pod assembly (§7.3), never read via API. When
//     a future story needs enumerated get-by-name Secret reads, it escalates to
//     per-principal ServiceAccounts — not a namespace-wide grant here.
//   - NO pod or pod-log reads either: all Runs in the squad share this one
//     ServiceAccount, so a namespace-wide pods get/list/watch + pods/log get
//     would let any Run read every other Run's pod spec and log output —
//     cross-principal disclosure via a different object, and once
//     per-principal credentials land as env in pod specs (§7.3) it would leak
//     those too. The sandbox never talks to the Kubernetes API at all
//     (automountServiceAccountToken=false, no token to spend), so these
//     grants were latent risk with zero functional benefit.
//
// The floor is therefore EMPTY: the scaffold (Role + binding to the squad SA)
// exists so future grants are deliberate additions, but a sandbox pod needs
// no API permissions to run.
func agentRole(ns string, teamObj *api.Team) *rbacv1.Role {
	return &rbacv1.Role{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: ns,
			Name:      AgentServiceAccount,
			Labels:    managedLabels(teamObj),
		},
		Rules: []rbacv1.PolicyRule{},
	}
}

// agentRoleBinding binds the Role to the squad SA only (never
// system:authenticated, never a group).
func agentRoleBinding(ns string, teamObj *api.Team) *rbacv1.RoleBinding {
	return &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: ns,
			Name:      AgentServiceAccount,
			Labels:    managedLabels(teamObj),
		},
		Subjects: []rbacv1.Subject{{
			Kind:      rbacv1.ServiceAccountKind,
			Namespace: ns,
			Name:      AgentServiceAccount,
		}},
		RoleRef: rbacv1.RoleRef{
			APIGroup: rbacv1.GroupName,
			Kind:     "Role",
			Name:     AgentServiceAccount,
		},
	}
}

// credentialTesterRole is the E3-S2 containment grant (ISI-3680, AD-7): a
// GET-ONLY Secret Role that exists only inside the squad namespace, so the
// apiserver's stateless probe can fetch the stored managed credential it is
// asked to test. The apiserver's cluster-wide posture stays create-only
// (ISI-3671): it can never enumerate (no list), never touch Secrets outside
// squad team namespaces (this Role is the only Secret read it holds), and
// the handler still verifies the managed-credential label + team scope
// server-side before using any material.
func credentialTesterRole(ns string, teamObj *api.Team) *rbacv1.Role {
	return &rbacv1.Role{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: ns,
			Name:      CredentialTesterRole,
			Labels:    managedLabels(teamObj),
		},
		Rules: []rbacv1.PolicyRule{{
			APIGroups: []string{""},
			Resources: []string{"secrets"},
			Verbs:     []string{"get"},
		}},
	}
}

// credentialTesterRoleBinding binds the credential-tester Role to the
// control-plane apiserver ServiceAccount (cross-namespace subject — the
// apiserver never runs inside a squad namespace).
func credentialTesterRoleBinding(ns string, teamObj *api.Team, apiserverNamespace, apiserverSA string) *rbacv1.RoleBinding {
	return &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: ns,
			Name:      CredentialTesterRole,
			Labels:    managedLabels(teamObj),
		},
		Subjects: []rbacv1.Subject{{
			Kind:      rbacv1.ServiceAccountKind,
			Namespace: apiserverNamespace,
			Name:      apiserverSA,
		}},
		RoleRef: rbacv1.RoleRef{
			APIGroup: rbacv1.GroupName,
			Kind:     "Role",
			Name:     CredentialTesterRole,
		},
	}
}

// squadResourceQuota bounds the squad's aggregate footprint so one squad can
// never starve the cluster or another squad (story 4.1 AC3). Values are the
// documented platform defaults; the namespaceStrategy/Helm refinement layers
// on top of this floor.
func squadResourceQuota(ns string, teamObj *api.Team) *corev1.ResourceQuota {
	return &corev1.ResourceQuota{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: ns,
			Name:      "ksquad-squad",
			Labels:    managedLabels(teamObj),
		},
		Spec: corev1.ResourceQuotaSpec{
			Hard: corev1.ResourceList{
				corev1.ResourcePods:                   resource.MustParse("20"),
				corev1.ResourceRequestsCPU:            resource.MustParse("8"),
				corev1.ResourceRequestsMemory:         resource.MustParse("16Gi"),
				corev1.ResourceLimitsCPU:              resource.MustParse("16"),
				corev1.ResourceLimitsMemory:           resource.MustParse("32Gi"),
				corev1.ResourceRequestsStorage:        resource.MustParse("200Gi"),
				corev1.ResourcePersistentVolumeClaims: resource.MustParse("20"),
			},
		},
	}
}

// squadLimitRange bounds every container and PVC in the namespace (story 4.1
// AC3): a pod omitting requests/limits still lands bounded, and a PVC cannot
// be sized outside the squad's allowed range (the PVC type supports min/max
// only — no default request).
func squadLimitRange(ns string, teamObj *api.Team) *corev1.LimitRange {
	return &corev1.LimitRange{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: ns,
			Name:      "ksquad-squad",
			Labels:    managedLabels(teamObj),
		},
		Spec: corev1.LimitRangeSpec{
			Limits: []corev1.LimitRangeItem{
				{
					Type: corev1.LimitTypeContainer,
					Default: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("2"),
						corev1.ResourceMemory: resource.MustParse("4Gi"),
					},
					DefaultRequest: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("250m"),
						corev1.ResourceMemory: resource.MustParse("512Mi"),
					},
					Max: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("4"),
						corev1.ResourceMemory: resource.MustParse("8Gi"),
					},
				},
				{
					Type: corev1.LimitTypePersistentVolumeClaim,
					Min: corev1.ResourceList{
						corev1.ResourceStorage: resource.MustParse("1Gi"),
					},
					Max: corev1.ResourceList{
						corev1.ResourceStorage: resource.MustParse("100Gi"),
					},
				},
			},
		},
	}
}

// defaultDenyNetworkPolicy is the §12.2 baseline (story 4.1 AC4): deny all
// ingress and egress for every pod in the namespace. The two companions below
// re-open exactly what a Run needs to function — a bare deny-all without them
// is a construction error, and further egress is added as explicit allowlists
// (story 4.6 / egressPolicyRef), never by removing this.
func defaultDenyNetworkPolicy(ns string, teamObj *api.Team) *networkingv1.NetworkPolicy {
	return &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: ns,
			Name:      "ksquad-default-deny",
			Labels:    managedLabels(teamObj),
		},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress},
		},
	}
}

var (
	udpProtocol = corev1.ProtocolUDP
	tcpProtocol = corev1.ProtocolTCP
	dnsPort     = intstr.FromInt32(53)
	// Control-plane egress ports (F4): the squad needs the apiserver/shim
	// and the memory service, NOT the rest of the control-plane namespace
	// (Postgres included). httpsPort covers TLS-fronted Services (and the
	// apiserver's 443 convention); httpPort covers the in-cluster HTTP
	// services' default listen port (apiserver/memory HTTPPort=8080).
	// Egress to the control-plane namespace on ANY other port — Postgres
	// 5432 among them — stays denied by ksquad-default-deny.
	httpsPort = intstr.FromInt32(443)
	httpPort  = intstr.FromInt32(8080)
)

// allowDNSNetworkPolicy re-opens cluster DNS (§12.2 companion, AC4).
func allowDNSNetworkPolicy(ns string, teamObj *api.Team, dnsNamespace string) *networkingv1.NetworkPolicy {
	return &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: ns,
			Name:      "ksquad-allow-dns",
			Labels:    managedLabels(teamObj),
		},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeEgress},
			Egress: []networkingv1.NetworkPolicyEgressRule{{
				To: []networkingv1.NetworkPolicyPeer{{
					NamespaceSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{"kubernetes.io/metadata.name": dnsNamespace},
					},
				}},
				Ports: []networkingv1.NetworkPolicyPort{
					{Protocol: &udpProtocol, Port: &dnsPort},
					{Protocol: &tcpProtocol, Port: &dnsPort},
				},
			}},
		},
	}
}

// allowTelemetryNetworkPolicy re-opens egress to the OTLP gateway (ISI-4188
// gap 9): the in-pod supervisor exports spans/metrics/logs to it, and the
// team default-deny silently dropped that export (verified live on
// k8squad-test: spans counted at the operator-side mapper but no
// ksquad-supervisor rows in Grail). Port-scoped TCP only; the peer is the
// gateway's namespace (in-cluster DNS form) or its /32 (bare-IP form).
func allowTelemetryNetworkPolicy(ns string, teamObj *api.Team, tt *TelemetryTarget) *networkingv1.NetworkPolicy {
	peer := networkingv1.NetworkPolicyPeer{}
	if tt.Namespace != "" {
		peer.NamespaceSelector = &metav1.LabelSelector{
			MatchLabels: map[string]string{"kubernetes.io/metadata.name": tt.Namespace},
		}
	} else {
		peer.IPBlock = &networkingv1.IPBlock{CIDR: tt.IP + "/32"}
	}
	port := intstr.FromInt32(tt.Port)
	return &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: ns,
			Name:      "ksquad-allow-telemetry",
			Labels:    managedLabels(teamObj),
		},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeEgress},
			Egress: []networkingv1.NetworkPolicyEgressRule{{
				To:    []networkingv1.NetworkPolicyPeer{peer},
				Ports: []networkingv1.NetworkPolicyPort{{Protocol: &tcpProtocol, Port: &port}},
			}},
		},
	}
}

// byoTarget is one parsed egress destination for a team's BYO model endpoint
// (ISI-4920): a bare-IP host — the LAN-Ollama case — maps to an ipBlock/32
// peer; an in-cluster Service DNS name maps to a namespaceSelector peer.
// Namespace and IP are mutually exclusive. Structurally a TelemetryTarget
// ("one host:port egress hole"), kept a distinct type so the two companions
// never share a mutable target list.
type byoTarget struct {
	Namespace string
	IP        string
	Port      int32
}

// byoEgressTargetFromURL parses a resolved BYO endpoint BaseURL (a validated
// http(s) URL, per modelendpoint.ResolveRef) into an egress target. A bare-IP
// host → ipBlock/32 (the actual ISI-4829 defect: LAN Ollama by IP); an
// explicit in-cluster Service DNS name (contains ".svc") → the namespace peer.
// A non-cluster hostname returns nil: core NetworkPolicy cannot match egress
// by DNS name, so an FQDN endpoint would need an explicit operator-configured
// CIDR (out of scope) rather than a silently-wrong namespace hole. The port is
// the URL's explicit port, else the scheme default (443 https / 80 http).
//
// The host classification is modelendpoint.ClassifyEndpointURL — the SINGLE
// source shared with the dispatch-time egress guard (ISI-7705), so the netpol
// writer and the guard can never disagree about which hosts are external.
func byoEgressTargetFromURL(rawURL string) *byoTarget {
	host, port, ns, kind := modelendpoint.ClassifyEndpointURL(rawURL)
	switch kind {
	case modelendpoint.HostIP:
		return &byoTarget{IP: host, Port: port}
	case modelendpoint.HostInCluster:
		return &byoTarget{Namespace: ns, Port: port}
	default:
		return nil
	}
}

// byoModelTargets resolves the DISTINCT BYO model endpoints the team's
// composition agents dial (ISI-4920). Each Agent.spec.modelEndpointRef → a
// per-user Secret (endpointURL) → a host:port egress target, resolved through
// the same modelendpoint seam the dispatcher uses. Resolution is best-effort:
// an agent whose endpoint Secret is missing/dangling/DNS-only is LOGGED and
// skipped rather than wedging the whole namespace provision — the agent
// admission webhook already fail-closes a dangling endpoint at author time, so
// a steady-state member resolves, and a transient miss self-heals on the next
// reconcile (the NetworkPolicy Watch requeues). An agent on a paid provider
// (no modelEndpointRef ⇒ BaseURL "") contributes no target. Results are sorted
// so the rendered policy is invariant to composition ordering (idempotent).
func (r *Reconciler) byoModelTargets(ctx context.Context, teamObj *api.Team) []byoTarget {
	log := log.FromContext(ctx)
	resolver := modelendpoint.Resolver{Reader: r.Client}
	seen := map[string]bool{}
	var targets []byoTarget
	for _, ref := range teamObj.Spec.Agents {
		agentNS := ref.Namespace
		if agentNS == "" {
			agentNS = teamObj.Namespace
		}
		var agent api.Agent
		if err := r.Get(ctx, types.NamespacedName{Name: ref.Name, Namespace: agentNS}, &agent); err != nil {
			log.V(1).Info("byo-egress: skip composition agent (get failed)", "agent", ref.Name, "namespace", agentNS, "err", err)
			continue
		}
		ep, err := resolver.Resolve(ctx, &agent)
		if err != nil {
			log.V(1).Info("byo-egress: skip agent (endpoint unresolved)", "agent", ref.Name, "err", err)
			continue
		}
		if ep.BaseURL == "" {
			continue // paid provider / provider-default — no egress hole needed
		}
		t := byoEgressTargetFromURL(ep.BaseURL)
		if t == nil {
			log.V(1).Info("byo-egress: skip agent (endpoint host not IP/in-cluster; core NetworkPolicy cannot match a DNS name)", "agent", ref.Name, "endpoint", ep.BaseURL)
			continue
		}
		key := fmt.Sprintf("%s|%s|%d", t.Namespace, t.IP, t.Port)
		if seen[key] {
			continue
		}
		seen[key] = true
		targets = append(targets, *t)
	}
	sort.Slice(targets, func(i, j int) bool {
		if targets[i].Namespace != targets[j].Namespace {
			return targets[i].Namespace < targets[j].Namespace
		}
		if targets[i].IP != targets[j].IP {
			return targets[i].IP < targets[j].IP
		}
		return targets[i].Port < targets[j].Port
	})
	return targets
}

// byoModelEgressNetworkPolicy re-opens egress from every sandbox pod to the
// team's BYO model endpoints (ISI-4920). A team whose composition agents dial a
// BYO / Ollama / OpenAI-compatible endpoint via spec.modelEndpointRef would
// otherwise have that dial silently dropped by ksquad-default-deny — the agent
// CLI fails every run with "Cannot connect to API" and the operator loops
// retry→settle forever (root-caused live on k8squad-test: bmad's squad reached
// Ollama ONLY via a hand-created policy this method now makes operator-driven).
// Port-scoped TCP only, one egress rule per distinct target; mirrors
// allowTelemetryNetworkPolicy. Returns nil when the team has no BYO target.
func byoModelEgressNetworkPolicy(ns string, teamObj *api.Team, targets []byoTarget) *networkingv1.NetworkPolicy {
	if len(targets) == 0 {
		return nil
	}
	rules := make([]networkingv1.NetworkPolicyEgressRule, 0, len(targets))
	for _, t := range targets {
		peer := networkingv1.NetworkPolicyPeer{}
		if t.Namespace != "" {
			peer.NamespaceSelector = &metav1.LabelSelector{
				MatchLabels: map[string]string{"kubernetes.io/metadata.name": t.Namespace},
			}
		} else {
			peer.IPBlock = &networkingv1.IPBlock{CIDR: t.IP + "/32"}
		}
		port := intstr.FromInt32(t.Port)
		rules = append(rules, networkingv1.NetworkPolicyEgressRule{
			To:    []networkingv1.NetworkPolicyPeer{peer},
			Ports: []networkingv1.NetworkPolicyPort{{Protocol: &tcpProtocol, Port: &port}},
		})
	}
	return &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: ns,
			Name:      "ksquad-allow-byo-model",
			Labels:    managedLabels(teamObj),
		},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeEgress},
			Egress:      rules,
		},
	}
}

// proxyTarget is one resolved EgressPolicy.spec.proxy destination (ISI-5473):
// the per-squad forward proxy a Run's HTTPS model traffic routes through when
// the model endpoint is an FQDN (api.deepseek.com) that core NetworkPolicy
// cannot match. The materialized rule opens egress to this proxy's port ONLY —
// the proxy, not the policy, decides which upstreams are reachable (EgressProxy
// doc, arch §9.2/AD-7).
//
// Exactly one peer shape is populated (ISI-5492):
//   - PodSelector/NamespaceSelector set → a selector peer targeting the proxy
//     pods. REQUIRED on Cilium, where a clusterIP/32 ipBlock is a silent no-op
//     (socket-LB rewrites the clusterIP to a backend pod IP before egress eval).
//   - otherwise CIDR (an IP/32 or author-supplied CIDR) → an ipBlock peer, the
//     original behavior for non-Cilium clusters.
type proxyTarget struct {
	CIDR              string
	PodSelector       *metav1.LabelSelector
	NamespaceSelector *metav1.LabelSelector
	Port              intstr.IntOrString
	Protocol          corev1.Protocol
}

// egressProxyTargets resolves the DISTINCT egress proxies the team's Projects
// route through (ISI-5473). Each Team.spec.projects ref → Project.spec.egressPolicyRef
// → EgressPolicy.spec.proxy → a proxy addr:port target. Resolution is best-effort,
// mirroring byoModelTargets: a Project that is missing, carries no egressPolicyRef,
// whose EgressPolicy is unresolved, or whose EgressPolicy sets no proxy is LOGGED
// (v1) and skipped rather than wedging the whole namespace provision — a transient
// miss self-heals on the next reconcile (the NetworkPolicy Watch requeues). A
// policy that sets only a direct allowlist (spec.allow, no spec.proxy) contributes
// no target here: the allow path is the byo-model companion's concern, not this one.
// Results are sorted so the rendered policy is invariant to project/policy ordering
// (idempotent).
func (r *Reconciler) egressProxyTargets(ctx context.Context, teamObj *api.Team) []proxyTarget {
	log := log.FromContext(ctx)
	seen := map[string]bool{}
	var targets []proxyTarget
	for _, ref := range teamObj.Spec.Projects {
		projNS := ref.Namespace
		if projNS == "" {
			projNS = teamObj.Namespace
		}
		var proj api.Project
		if err := r.Get(ctx, types.NamespacedName{Name: ref.Name, Namespace: projNS}, &proj); err != nil {
			log.V(1).Info("egress-proxy: skip project (get failed)", "project", ref.Name, "namespace", projNS, "err", err)
			continue
		}
		if proj.Spec.EgressPolicyRef == nil {
			continue // no egress policy referenced ⇒ nothing to route through a proxy
		}
		epRef := proj.Spec.EgressPolicyRef
		epNS := epRef.Namespace
		if epNS == "" {
			epNS = projNS
		}
		var ep api.EgressPolicy
		if err := r.Get(ctx, types.NamespacedName{Name: epRef.Name, Namespace: epNS}, &ep); err != nil {
			log.V(1).Info("egress-proxy: skip project (egressPolicy unresolved)", "project", ref.Name, "egressPolicy", epRef.Name, "err", err)
			continue
		}
		if ep.Spec.Proxy == nil {
			continue // direct-allowlist policy, no proxy path (out of ISI-5473 scope)
		}
		t := proxyTargetFromSpec(ep.Spec.Proxy)
		if t == nil {
			log.V(1).Info("egress-proxy: skip egressPolicy (proxy address not an IP/CIDR; NetworkPolicy cannot match a DNS name)", "egressPolicy", epRef.Name, "address", ep.Spec.Proxy.Address)
			continue
		}
		key := proxyTargetKey(t)
		if seen[key] {
			continue
		}
		seen[key] = true
		targets = append(targets, *t)
	}
	sort.Slice(targets, func(i, j int) bool {
		return proxyTargetKey(&targets[i]) < proxyTargetKey(&targets[j])
	})
	return targets
}

// proxyTargetKey is the stable identity of a proxyTarget — its peer shape
// (CIDR or namespace/pod selector) plus port/protocol — used both to dedup
// distinct proxies and to give the rendered policy a deterministic rule order
// (idempotent). metav1.FormatLabelSelector yields a canonical, order-stable
// string for a selector (and "<nil>" when absent), so two targets collapse iff
// they open the same peer on the same port.
func proxyTargetKey(t *proxyTarget) string {
	return fmt.Sprintf("%s|%s|%s|%s|%s",
		t.CIDR,
		metav1.FormatLabelSelector(t.NamespaceSelector),
		metav1.FormatLabelSelector(t.PodSelector),
		t.Port.String(),
		t.Protocol,
	)
}

// proxyTargetFromSpec normalizes an EgressProxy into a proxyTarget, or nil to
// skip materialization. Port is the proxy port (number or IANA name) and is
// always required; Protocol defaults to TCP.
//
// Two peer shapes (ISI-5492):
//
//   - When PodSelector or NamespaceSelector is set, they take precedence and
//     produce a selector peer; Address is not parsed (it may be the clusterIP
//     or the proxy's FQDN — irrelevant to a selector). This is the Cilium-safe
//     path: a clusterIP/32 ipBlock is a silent no-op under Cilium socket-LB
//     (the clusterIP is rewritten to a backend pod IP before egress eval), so
//     only a selector matching the proxy pods actually permits the traffic.
//
//   - With no selectors, Address must be an IP (→ /32 for IPv4, /128 for IPv6)
//     or a CIDR (verbatim) → an ipBlock peer, the original non-Cilium behavior.
//     An FQDN or otherwise unparseable address returns nil: core NetworkPolicy
//     is L3/L4 and cannot match a DNS name, so the operator SKIPS materializing
//     this rule — the live ISI-5490 workaround (DNS-name address, no selectors)
//     stays on this path and leaves a hand-applied selector netpol intact.
func proxyTargetFromSpec(p *api.EgressProxy) *proxyTarget {
	port := strings.TrimSpace(p.Port)
	if port == "" {
		return nil
	}
	proto := corev1.ProtocolTCP
	if p.Protocol != "" {
		proto = corev1.Protocol(p.Protocol)
	}
	if p.PodSelector != nil || p.NamespaceSelector != nil {
		return &proxyTarget{
			PodSelector:       p.PodSelector,
			NamespaceSelector: p.NamespaceSelector,
			Port:              intstr.Parse(port),
			Protocol:          proto,
		}
	}
	addr := strings.TrimSpace(p.Address)
	if addr == "" {
		return nil
	}
	var cidr string
	if strings.Contains(addr, "/") {
		if _, _, err := net.ParseCIDR(addr); err != nil {
			return nil
		}
		cidr = addr
	} else {
		ip := net.ParseIP(addr)
		if ip == nil {
			return nil
		}
		if ip.To4() != nil {
			cidr = addr + "/32"
		} else {
			cidr = addr + "/128"
		}
	}
	return &proxyTarget{CIDR: cidr, Port: intstr.Parse(port), Protocol: proto}
}

// egressProxyNetworkPolicy re-opens egress from every sandbox pod to the per-squad
// egress proxy (ISI-5473). When a Project the team works references an EgressPolicy
// with spec.proxy set, the squad's FQDN model traffic (e.g. api.deepseek.com behind
// CloudFront — rotating IPs that core NetworkPolicy cannot match) must instead reach
// a forward proxy at a fixed addr:port; the proxy follows DNS where the sandbox
// cannot. Opens egress to the proxy addr:port ONLY — the proxy, not this policy,
// decides the reachable upstreams (EgressProxy doc, §9.2/AD-7). One rule per distinct
// proxy; mirrors byoModelEgressNetworkPolicy. Returns nil when no referenced policy
// sets a proxy.
//
// Each rule's peer is either a namespace/pod selector (ISI-5492, the Cilium-safe
// shape — a clusterIP/32 ipBlock never matches under socket-LB) or an ipBlock
// CIDR, as resolved by proxyTargetFromSpec.
func egressProxyNetworkPolicy(ns string, teamObj *api.Team, targets []proxyTarget) *networkingv1.NetworkPolicy {
	if len(targets) == 0 {
		return nil
	}
	rules := make([]networkingv1.NetworkPolicyEgressRule, 0, len(targets))
	for _, t := range targets {
		proto := t.Protocol
		port := t.Port
		var peer networkingv1.NetworkPolicyPeer
		if t.PodSelector != nil || t.NamespaceSelector != nil {
			peer = networkingv1.NetworkPolicyPeer{
				NamespaceSelector: t.NamespaceSelector,
				PodSelector:       t.PodSelector,
			}
		} else {
			peer = networkingv1.NetworkPolicyPeer{IPBlock: &networkingv1.IPBlock{CIDR: t.CIDR}}
		}
		rules = append(rules, networkingv1.NetworkPolicyEgressRule{
			To:    []networkingv1.NetworkPolicyPeer{peer},
			Ports: []networkingv1.NetworkPolicyPort{{Protocol: &proto, Port: &port}},
		})
	}
	return &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: ns,
			Name:      "ksquad-allow-egress-proxy",
			Labels:    managedLabels(teamObj),
		},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeEgress},
			Egress:      rules,
		},
	}
}

// allowControlPlaneNetworkPolicy re-opens egress to the control-plane
// namespace (§12.2 companion, AC4) — the Run must reach the
// apiserver/shim/memory service that live in ksquad-system. Unlike the
// pre-F4 shape (whole namespace, any port/protocol), egress is scoped to
// the ports those services actually serve, mirroring the DNS companion's
// discipline: a compromised Run cannot reach Postgres or anything else
// that happens to live in the control-plane namespace.
func allowControlPlaneNetworkPolicy(ns string, teamObj *api.Team, controlPlaneNamespace string) *networkingv1.NetworkPolicy {
	return &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: ns,
			Name:      "ksquad-allow-control-plane",
			Labels:    managedLabels(teamObj),
		},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeEgress, networkingv1.PolicyTypeIngress},
			Egress: []networkingv1.NetworkPolicyEgressRule{{
				To: []networkingv1.NetworkPolicyPeer{{
					NamespaceSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{"kubernetes.io/metadata.name": controlPlaneNamespace},
					},
				}},
				Ports: []networkingv1.NetworkPolicyPort{
					{Protocol: &tcpProtocol, Port: &httpsPort},
					{Protocol: &tcpProtocol, Port: &httpPort},
				},
			}},
			// ISI-4188 gap 6: the pod-side dispatch path POSTs the A2A task to
			// the sandbox supervisor's :8080 from the operator (control-plane
			// namespace). Without this ingress rule the team default-deny
			// drops the hop (dial timeout) and no task ever reaches the
			// sandbox. Port-scoped to the supervisor port only, namespace-
			// scoped to the control plane — the same discipline as egress.
			Ingress: []networkingv1.NetworkPolicyIngressRule{{
				From: []networkingv1.NetworkPolicyPeer{{
					NamespaceSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{"kubernetes.io/metadata.name": controlPlaneNamespace},
					},
				}},
				Ports: []networkingv1.NetworkPolicyPort{
					{Protocol: &tcpProtocol, Port: &httpPort},
				},
			}},
		},
	}
}

// --- helpers ---------------------------------------------------------------

// ensureOwned create-or-updates obj with an ownerReference to the squad
// namespace (namespace-scoped children cascade on namespace delete; the
// namespaced Team cannot own them directly — AC6 rationale). Updates fire
// only on drift, so steady-state reconciles write nothing (AC5). An empty
// nsUID (only possible pre-persist / in fixtures without a namespace UID)
// skips the owner-reference drift branch entirely: setNamespaceOwner is a
// no-op for it, and without the guard the reconcile would loop issuing
// no-op Updates forever.
func ensureOwned(ctx context.Context, c client.Client, desired client.Object, nsUID types.UID) error {
	existing := desired.DeepCopyObject().(client.Object)
	if err := c.Get(ctx, client.ObjectKeyFromObject(desired), existing); err != nil {
		if !apierrors.IsNotFound(err) {
			return err
		}
		setNamespaceOwner(desired, nsUID)
		return c.Create(ctx, desired)
	}

	changed := false
	if nsUID != "" && !hasNamespaceOwner(existing, nsUID) {
		setNamespaceOwner(existing, nsUID)
		changed = true
	}
	if mergeLabels(existing, desired) {
		changed = true
	}
	if mergePayload(existing, desired) {
		changed = true
	}
	if !changed {
		return nil
	}
	return c.Update(ctx, existing)
}

// mergeLabels restores drifted managed labels (e.g. a stripped
// ksquad.io/team label) without wiping foreign labels on the object, and
// reports whether anything drifted. The team labels are the tenancy filter
// the self-healing Watches key on — a stripped label must not stay
// stripped.
func mergeLabels(existing, desired client.Object) bool {
	desiredLabels := desired.GetLabels()
	if len(desiredLabels) == 0 {
		return false
	}
	existingLabels := existing.GetLabels()
	drifted := false
	for k, v := range desiredLabels {
		if existingLabels[k] != v {
			if existingLabels == nil {
				existingLabels = map[string]string{}
			}
			existingLabels[k] = v
			drifted = true
		}
	}
	if drifted {
		existing.SetLabels(existingLabels)
	}
	return drifted
}

// setNamespaceOwner stamps (replacing) the ownerReference to the namespace.
func setNamespaceOwner(obj client.Object, nsUID types.UID) {
	if nsUID == "" {
		return
	}
	obj.SetOwnerReferences([]metav1.OwnerReference{{
		APIVersion: "v1",
		Kind:       "Namespace",
		Name:       obj.GetNamespace(),
		UID:        nsUID,
	}})
}

func hasNamespaceOwner(obj client.Object, nsUID types.UID) bool {
	for _, ref := range obj.GetOwnerReferences() {
		if ref.Kind == "Namespace" && ref.UID == nsUID {
			return true
		}
	}
	return false
}

// mergePayload copies the reconciler-owned payload fields from desired onto
// existing and reports whether anything drifted.
func mergePayload(existing, desired client.Object) bool {
	drifted := false
	switch e := existing.(type) {
	case *corev1.ServiceAccount:
		d := desired.(*corev1.ServiceAccount)
		if !apiequality.Semantic.DeepEqual(e.AutomountServiceAccountToken, d.AutomountServiceAccountToken) {
			e.AutomountServiceAccountToken = d.AutomountServiceAccountToken
			drifted = true
		}
	case *rbacv1.Role:
		d := desired.(*rbacv1.Role)
		if !apiequality.Semantic.DeepEqual(e.Rules, d.Rules) {
			e.Rules = d.Rules
			drifted = true
		}
	case *rbacv1.RoleBinding:
		d := desired.(*rbacv1.RoleBinding)
		if !apiequality.Semantic.DeepEqual(e.Subjects, d.Subjects) || !apiequality.Semantic.DeepEqual(e.RoleRef, d.RoleRef) {
			e.Subjects = d.Subjects
			e.RoleRef = d.RoleRef
			drifted = true
		}
	case *corev1.ResourceQuota:
		d := desired.(*corev1.ResourceQuota)
		if !apiequality.Semantic.DeepEqual(e.Spec, d.Spec) {
			e.Spec = d.Spec
			drifted = true
		}
	case *corev1.Secret:
		d := desired.(*corev1.Secret)
		// Fold both sides to one data view: the API server folds StringData
		// into Data on write, so an existing carries Data while a freshly
		// built desired carries StringData — comparing the folded forms keeps
		// drift detection exact across that asymmetry. Replace (not merge)
		// semantics on purpose: EnvFrom projects the WHOLE Secret, so a
		// foreign key injected here would become an env var in the writer pod.
		want := foldedSecretData(d)
		if !apiequality.Semantic.DeepEqual(foldedSecretData(e), want) {
			e.Data = want
			e.StringData = nil
			drifted = true
		}
	case *corev1.LimitRange:
		d := desired.(*corev1.LimitRange)
		if !apiequality.Semantic.DeepEqual(e.Spec, d.Spec) {
			e.Spec = d.Spec
			drifted = true
		}
	case *networkingv1.NetworkPolicy:
		d := desired.(*networkingv1.NetworkPolicy)
		if !apiequality.Semantic.DeepEqual(e.Spec, d.Spec) {
			e.Spec = d.Spec
			drifted = true
		}
	}
	return drifted
}

// ownedMCPServerReadiness lists the MCPServers this Team owns in its squad
// namespace (via the routing labels every scaffold object carries) and
// reports how many aggregate to Ready=True (ADR-042), plus the names of the
// ones still pending. The MCPServer watch in SetupWithManager maps server
// events back to the owning Team, so the aggregated condition stays current
// without a polling requeue.
func (r *Reconciler) ownedMCPServerReadiness(ctx context.Context, teamObj *api.Team, nsName string) (ready, total int, pending []string, err error) {
	var servers api.MCPServerList
	if err := r.List(ctx, &servers,
		client.InNamespace(nsName),
		client.MatchingLabels{LabelTeam: teamObj.Name, LabelTeamNamespace: teamObj.Namespace}); err != nil {
		return 0, 0, nil, fmt.Errorf("list owned MCPServers: %w", err)
	}
	for i := range servers.Items {
		srv := &servers.Items[i]
		total++
		if c := meta.FindStatusCondition(srv.Status.Conditions, api.MCPServerConditionReady); c != nil && c.Status == metav1.ConditionTrue {
			ready++
			continue
		}
		pending = append(pending, srv.Name)
	}
	return ready, total, pending, nil
}

// setCondition records a condition transition, stamping LastTransitionTime
// from the Reconciler clock. meta.SetStatusCondition honors a pre-set
// LastTransitionTime, so the injected clock (tests pin it) survives the
// transition bookkeeping instead of being silently overwritten with
// time.Now() — a nil clock falls back to metav1.Now (F9).
func (r *Reconciler) setCondition(obj *api.Team, condType string, status metav1.ConditionStatus, reason, message string) bool {
	if r == nil || r.Now == nil {
		return setConditionAt(metav1.Now, obj, condType, status, reason, message)
	}
	return setConditionAt(r.Now, obj, condType, status, reason, message)
}

func setConditionAt(now Clock, obj *api.Team, condType string, status metav1.ConditionStatus, reason, message string) bool {
	return meta.SetStatusCondition(&obj.Status.Conditions, metav1.Condition{
		Type:               condType,
		Status:             status,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: obj.Generation,
		LastTransitionTime: now(),
	})
}

// clearConditions removes the given condition types and reports whether any
// was actually present. The return value is folded into the status-write
// gate by Reconcile — a removed fail-closed condition is a status change
// that must be persisted, or a healed conflict leaves its condition
// persisted next to NamespaceReady=True (F3).
func clearConditions(obj *api.Team, condTypes ...string) bool {
	removed := false
	for _, t := range condTypes {
		if meta.RemoveStatusCondition(&obj.Status.Conditions, t) {
			removed = true
		}
	}
	return removed
}

// setErrorCondition records a fail-closed condition on the Team status. A
// status-update failure is logged, not fatal — the reconcile error already
// requeues, and a wedged status write must not mask the original cause.
func setErrorCondition(ctx context.Context, r *Reconciler, obj *api.Team, condType, message string) {
	r.setCondition(obj, condType, metav1.ConditionTrue, "FailClosed", message)
	if err := r.Status().Update(ctx, obj); err != nil {
		log.FromContext(ctx).Error(err, "record fail-closed condition", "condition", condType)
	}
}

func containsString(s string, slice []string) bool {
	for _, v := range slice {
		if v == s {
			return true
		}
	}
	return false
}

func removeString(s string, slice []string) []string {
	out := make([]string, 0, len(slice))
	for _, v := range slice {
		if v != s {
			out = append(out, v)
		}
	}
	return out
}
