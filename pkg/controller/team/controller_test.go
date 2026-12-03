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

package team

import (
	"context"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/K8squad/K8squad/api/v1alpha1"
)

func newScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := api.AddToScheme(s); err != nil {
		t.Fatalf("add ksquad scheme: %v", err)
	}
	if err := corev1.AddToScheme(s); err != nil {
		t.Fatalf("add core scheme: %v", err)
	}
	if err := rbacv1.AddToScheme(s); err != nil {
		t.Fatalf("add rbac scheme: %v", err)
	}
	if err := networkingv1.AddToScheme(s); err != nil {
		t.Fatalf("add networking scheme: %v", err)
	}
	return s
}

func fixedClock() metav1.Time { return metav1.Time{Time: metav1.Now().Time} }

func newReconciler(t *testing.T, objs ...client.Object) (*Reconciler, client.Client) {
	t.Helper()
	c := fake.NewClientBuilder().WithScheme(newScheme(t)).
		WithObjects(objs...).WithStatusSubresource(&api.Team{}, &api.MCPServer{}).Build()
	return &Reconciler{Client: c, Now: fixedClock}, c
}

func reconcileTeam(t *testing.T, r *Reconciler, name string) error {
	t.Helper()
	_, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: name, Namespace: "default"},
	})
	return err
}

// TestProvisionScaffold (AC1-AC5): one reconcile provisions the namespace and
// the full least-privilege scaffold; nothing lands in ksquad-system.
func TestProvisionScaffold(t *testing.T) {
	r, c := newReconciler(t, newTeam("alpha", "uid-alpha"))

	if err := reconcileTeam(t, r, "alpha"); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	var team api.Team
	if err := c.Get(context.Background(), types.NamespacedName{Name: "alpha", Namespace: "default"}, &team); err != nil {
		t.Fatalf("get team: %v", err)
	}
	ns := team.Status.Namespace
	if ns == "" || !strings.HasPrefix(ns, namespacePrefix) {
		t.Fatalf("status.namespace = %q, want a %s-prefixed derivation", ns, namespacePrefix)
	}

	// Namespace exists, labelled, not terminating, and NOT ksquad-system (AC7).
	var namespace corev1.Namespace
	if err := c.Get(context.Background(), types.NamespacedName{Name: ns}, &namespace); err != nil {
		t.Fatalf("get namespace: %v", err)
	}
	if namespace.Labels[LabelTeam] != "alpha" || namespace.Labels[LabelTenancy] != TenancySquad {
		t.Errorf("namespace labels = %v, want team=alpha tenancy=squad", namespace.Labels)
	}
	if IsReservedNamespace(ns) {
		t.Errorf("provisioned into reserved namespace %q (AC7)", ns)
	}

	// SA exists and never automounts the API token.
	var sa corev1.ServiceAccount
	if err := c.Get(context.Background(), types.NamespacedName{Name: AgentServiceAccount, Namespace: ns}, &sa); err != nil {
		t.Fatalf("get SA: %v", err)
	}
	if sa.AutomountServiceAccountToken == nil || *sa.AutomountServiceAccountToken {
		t.Errorf("SA automountServiceAccountToken must be false")
	}

	// Role is namespaced, least-privilege, and grants NO Secret access at all
	// (AC2: a namespace-wide secrets get/list lets any Run read every
	// principal's BYO Secret — the exact hole this closes).
	var role rbacv1.Role
	if err := c.Get(context.Background(), types.NamespacedName{Name: AgentServiceAccount, Namespace: ns}, &role); err != nil {
		t.Fatalf("get Role: %v", err)
	}
	for _, rule := range role.Rules {
		for _, res := range rule.Resources {
			if res == "*" {
				t.Errorf("wildcard resource in agent Role (AC2)")
			}
			if res == "secrets" {
				t.Errorf("agent Role grants secrets access (AC2 violation: %v)", rule)
			}
		}
		for _, verb := range rule.Verbs {
			if verb == "*" {
				t.Errorf("wildcard verb in agent Role (AC2)")
			}
		}
	}

	// RoleBinding binds the Role to the squad SA only (AC2).
	var binding rbacv1.RoleBinding
	if err := c.Get(context.Background(), types.NamespacedName{Name: AgentServiceAccount, Namespace: ns}, &binding); err != nil {
		t.Fatalf("get RoleBinding: %v", err)
	}
	if len(binding.Subjects) != 1 || binding.Subjects[0].Kind != rbacv1.ServiceAccountKind || binding.Subjects[0].Name != AgentServiceAccount {
		t.Errorf("RoleBinding subjects = %v, want exactly the squad SA", binding.Subjects)
	}
	if binding.RoleRef.Kind != "Role" {
		t.Errorf("RoleRef.Kind = %q, want Role (never ClusterRole)", binding.RoleRef.Kind)
	}

	// Quota + LimitRange both exist (AC3).
	var quota corev1.ResourceQuota
	if err := c.Get(context.Background(), types.NamespacedName{Name: "ksquad-squad", Namespace: ns}, &quota); err != nil {
		t.Fatalf("get ResourceQuota (AC3): %v", err)
	}
	var limitRange corev1.LimitRange
	if err := c.Get(context.Background(), types.NamespacedName{Name: "ksquad-squad", Namespace: ns}, &limitRange); err != nil {
		t.Fatalf("get LimitRange (AC3): %v", err)
	}
	sawPVCBounds := false
	for _, item := range limitRange.Spec.Limits {
		if item.Type == corev1.LimitTypePersistentVolumeClaim {
			sawPVCBounds = true
		}
	}
	if !sawPVCBounds {
		t.Errorf("LimitRange lacks PVC min/max bounds (AC3)")
	}

	// NetworkPolicy baseline: default-deny + allow-DNS + allow-control-plane
	// — all three must exist (AC4).
	var defaultDeny, allowDNS, allowCP networkingv1.NetworkPolicy
	if err := c.Get(context.Background(), types.NamespacedName{Name: "ksquad-default-deny", Namespace: ns}, &defaultDeny); err != nil {
		t.Fatalf("get default-deny NetworkPolicy (AC4): %v", err)
	}
	if len(defaultDeny.Spec.PolicyTypes) != 2 {
		t.Errorf("default-deny policyTypes = %v, want [Ingress Egress]", defaultDeny.Spec.PolicyTypes)
	}
	if err := c.Get(context.Background(), types.NamespacedName{Name: "ksquad-allow-dns", Namespace: ns}, &allowDNS); err != nil {
		t.Fatalf("get allow-dns NetworkPolicy (AC4): %v", err)
	}
	if err := c.Get(context.Background(), types.NamespacedName{Name: "ksquad-allow-control-plane", Namespace: ns}, &allowCP); err != nil {
		t.Fatalf("get allow-control-plane NetworkPolicy (AC4): %v", err)
	}

	// Nothing was provisioned into ksquad-system (AC7) — assert on the
	// listed items, not just the list call (F9: the assertion used to be
	// decorative — the list result was never inspected).
	var sysPods corev1.PodList
	if err := c.List(context.Background(), &sysPods, client.InNamespace(SystemNamespace)); err != nil {
		t.Fatalf("list ksquad-system: %v", err)
	}
	if len(sysPods.Items) != 0 {
		t.Errorf("pods provisioned into %s (AC7 violation): %v", SystemNamespace, sysPods.Items)
	}
	var sysSAs corev1.ServiceAccountList
	if err := c.List(context.Background(), &sysSAs, client.InNamespace(SystemNamespace)); err != nil {
		t.Fatalf("list ksquad-system SAs: %v", err)
	}
	if len(sysSAs.Items) != 0 {
		t.Errorf("service accounts provisioned into %s (AC7 violation): %v", SystemNamespace, sysSAs.Items)
	}

	// Readiness is legible (AC5).
	var teamAgain api.Team
	_ = c.Get(context.Background(), types.NamespacedName{Name: "alpha", Namespace: "default"}, &teamAgain)
	if !hasConditionTrue(teamAgain.Status.Conditions, condNamespaceReady) {
		t.Errorf("NamespaceReady condition not true after reconcile: %v", teamAgain.Status.Conditions)
	}
	if !containsString(FinalizerTenancy, teamAgain.Finalizers) {
		t.Errorf("tenancy finalizer not added")
	}
}

func hasConditionTrue(conds []metav1.Condition, condType string) bool {
	for _, c := range conds {
		if c.Type == condType && c.Status == metav1.ConditionTrue {
			return true
		}
	}
	return false
}

// TestProvisionIdempotent (AC5): re-reconciling converges with a single
// namespace and single copies of every object.
func TestProvisionIdempotent(t *testing.T) {
	r, c := newReconciler(t, newTeam("alpha", "uid-alpha"))

	for i := 0; i < 3; i++ {
		if err := reconcileTeam(t, r, "alpha"); err != nil {
			t.Fatalf("reconcile %d: %v", i, err)
		}
	}

	var namespaces corev1.NamespaceList
	if err := c.List(context.Background(), &namespaces); err != nil {
		t.Fatalf("list namespaces: %v", err)
	}
	var count int
	for _, ns := range namespaces.Items {
		if ns.Labels[LabelTenancy] == TenancySquad {
			count++
		}
	}
	if count != 1 {
		t.Errorf("squad namespaces after 3 reconciles = %d, want 1 (AC5)", count)
	}

	var team api.Team
	_ = c.Get(context.Background(), types.NamespacedName{Name: "alpha", Namespace: "default"}, &team)
	var sas corev1.ServiceAccountList
	if err := c.List(context.Background(), &sas, client.InNamespace(team.Status.Namespace)); err != nil {
		t.Fatalf("list SAs: %v", err)
	}
	if len(sas.Items) != 1 {
		t.Errorf("SAs in squad namespace = %d, want 1 (AC5)", len(sas.Items))
	}
}

// TestTwoTeamsDistinctNamespaces (AC1): distinct Teams reconcile into
// distinct namespaces; no control-plane object is mutated when a squad is
// added (NFR-SCALE1).
func TestTwoTeamsDistinctNamespaces(t *testing.T) {
	r, c := newReconciler(t, newTeam("alpha", "uid-alpha"), newTeam("beta", "uid-beta"))

	if err := reconcileTeam(t, r, "alpha"); err != nil {
		t.Fatalf("reconcile alpha: %v", err)
	}
	if err := reconcileTeam(t, r, "beta"); err != nil {
		t.Fatalf("reconcile beta: %v", err)
	}

	var alpha, beta api.Team
	_ = c.Get(context.Background(), types.NamespacedName{Name: "alpha", Namespace: "default"}, &alpha)
	_ = c.Get(context.Background(), types.NamespacedName{Name: "beta", Namespace: "default"}, &beta)
	if alpha.Status.Namespace == "" || beta.Status.Namespace == "" || alpha.Status.Namespace == beta.Status.Namespace {
		t.Fatalf("alpha=%q beta=%q: namespaces must both exist and differ (AC1)", alpha.Status.Namespace, beta.Status.Namespace)
	}
}

// TestTeardownFinalizer (AC6): Team deletion removes the namespace; the
// finalizer clears only after the namespace is gone. While the namespace is
// Terminating (injected finalizer on a child wedges it), the Team finalizer
// is held and NamespaceTerminating is set.
func TestTeardownFinalizer(t *testing.T) {
	r, c := newReconciler(t, newTeam("alpha", "uid-alpha"))

	if err := reconcileTeam(t, r, "alpha"); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	var team api.Team
	_ = c.Get(context.Background(), types.NamespacedName{Name: "alpha", Namespace: "default"}, &team)
	ns := team.Status.Namespace

	// Wedge the namespace in Terminating: a finalizer on the namespace
	// itself keeps it from disappearing (the fake client honors finalizers;
	// this is the AC6 stuck-Terminating path — a namespace whose content
	// won't drain stays Terminating).
	var namespace corev1.Namespace
	if err := c.Get(context.Background(), types.NamespacedName{Name: ns}, &namespace); err != nil {
		t.Fatalf("get namespace: %v", err)
	}
	namespace.Finalizers = []string{"example.com/wedge"}
	if err := c.Update(context.Background(), &namespace); err != nil {
		t.Fatalf("wedge namespace: %v", err)
	}

	// Delete the Team.
	if err := c.Delete(context.Background(), &team); err != nil {
		t.Fatalf("delete team: %v", err)
	}

	// Reconcile the deleting Team: it must delete the namespace...
	if err := reconcileTeam(t, r, "alpha"); err != nil {
		t.Fatalf("reconcile deleting team: %v", err)
	}
	if err := c.Get(context.Background(), types.NamespacedName{Name: ns}, &namespace); err != nil {
		t.Fatalf("namespace vanished immediately: %v", err)
	}

	// ...but HOLD the finalizer while the namespace is still present, and
	// surface NamespaceTerminating (AC6: never clear while Terminating).
	var held api.Team
	_ = c.Get(context.Background(), types.NamespacedName{Name: "alpha", Namespace: "default"}, &held)
	if !containsString(FinalizerTenancy, held.Finalizers) {
		t.Fatalf("finalizer cleared while namespace still exists (AC6 violation)")
	}
	if !hasConditionTrue(held.Status.Conditions, condNamespaceTerminating) {
		t.Errorf("NamespaceTerminating condition not set: %v", held.Status.Conditions)
	}

	// Now unwedge (clear the namespace finalizer so the delete can
	// complete); the next reconcile clears the Team finalizer.
	namespace.Finalizers = nil
	if err := c.Update(context.Background(), &namespace); err != nil {
		t.Fatalf("clear wedge finalizer: %v", err)
	}
	if err := c.Delete(context.Background(), &namespace); err != nil && !apierrors.IsNotFound(err) {
		t.Fatalf("delete namespace: %v", err)
	}

	if err := reconcileTeam(t, r, "alpha"); err != nil {
		t.Fatalf("final reconcile: %v", err)
	}
	var cleared api.Team
	err := c.Get(context.Background(), types.NamespacedName{Name: "alpha", Namespace: "default"}, &cleared)
	if !apierrors.IsNotFound(err) {
		t.Fatalf("team should be gone after finalizer cleared, got err=%v finalizers=%v", err, cleared.Finalizers)
	}
}

// TestForeignNamespaceFailClosed (AC7 discipline): a namespace occupying the
// derived name without the tenancy labels is never adopted — the reconcile
// errors and records a conflict condition instead of writing into it.
func TestForeignNamespaceFailClosed(t *testing.T) {
	team := newTeam("alpha", "uid-alpha")
	nsName := NamespaceNameFor(team)
	foreign := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: nsName}} // no tenancy labels
	r, c := newReconciler(t, team, foreign)

	if err := reconcileTeam(t, r, "alpha"); err == nil {
		t.Fatalf("reconcile over a foreign namespace must fail closed")
	}

	var after api.Team
	_ = c.Get(context.Background(), types.NamespacedName{Name: "alpha", Namespace: "default"}, &after)
	if !hasConditionTrue(after.Status.Conditions, condNamespaceConflict) {
		t.Errorf("NamespaceConflict condition not recorded: %v", after.Status.Conditions)
	}

	// Nothing was provisioned into the foreign namespace.
	var sas corev1.ServiceAccountList
	if err := c.List(context.Background(), &sas, client.InNamespace(nsName)); err != nil {
		t.Fatalf("list SAs: %v", err)
	}
	if len(sas.Items) != 0 {
		t.Errorf("foreign namespace was adopted (SAs provisioned): %v", sas.Items)
	}
}

// TestScaffoldSelfHealing (Cursor review): with a namespace carrying a real
// UID, owner references are actually stamped on scaffold objects; a
// steady-state reconcile writes NOTHING (resourceVersion stable — the AC5
// claim, proven on writes rather than object counts); a deleted
// default-deny NetworkPolicy is recreated; a stripped team label is
// restored; and the namespace carries the restricted PSA labels.
func TestScaffoldSelfHealing(t *testing.T) {
	team := newTeam("alpha", "uid-alpha")
	nsName := NamespaceNameFor(team)
	// Pre-create the squad namespace WITH a UID (the fake client never
	// mints one), so the owner-reference path is actually exercised.
	managed := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name: nsName,
		UID:  types.UID("ns-uid-real"),
		Labels: map[string]string{
			LabelTeam:    "alpha",
			LabelTenancy: TenancySquad,
		},
	}}
	r, c := newReconciler(t, team, managed)

	if err := reconcileTeam(t, r, "alpha"); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	// Namespace carries the restricted Pod Security Standard labels.
	var namespace corev1.Namespace
	if err := c.Get(context.Background(), types.NamespacedName{Name: nsName}, &namespace); err != nil {
		t.Fatalf("get namespace: %v", err)
	}
	if namespace.Labels[psaEnforceLabel] != "restricted" {
		t.Errorf("namespace %s label = %q, want restricted (untrusted code runs here)", psaEnforceLabel, namespace.Labels[psaEnforceLabel])
	}

	// Scaffold objects carry the namespace owner reference (cascade-delete
	// basis of the teardown design — dead code until this test gave the
	// namespace a UID).
	var sa corev1.ServiceAccount
	if err := c.Get(context.Background(), types.NamespacedName{Name: AgentServiceAccount, Namespace: nsName}, &sa); err != nil {
		t.Fatalf("get SA: %v", err)
	}
	if !hasNamespaceOwner(&sa, types.UID("ns-uid-real")) {
		t.Errorf("SA lacks owner reference to the squad namespace UID: %+v", sa.OwnerReferences)
	}

	// The agent Role grants NOTHING (Cursor review: namespace-wide pod and
	// pod-log reads on the shared squad SA were latent cross-principal
	// disclosure with zero functional benefit — the SA mounts no token).
	var role rbacv1.Role
	if err := c.Get(context.Background(), types.NamespacedName{Name: AgentServiceAccount, Namespace: nsName}, &role); err != nil {
		t.Fatalf("get Role: %v", err)
	}
	if len(role.Rules) != 0 {
		t.Errorf("agent Role rules = %+v, want the empty least-privilege floor", role.Rules)
	}

	// Steady state writes nothing: resourceVersion of every scaffold
	// object is byte-stable across further reconciles.
	snapshot := func() map[string]string {
		out := map[string]string{}
		for _, sa := range mustList[corev1.ServiceAccountList](t, c, nsName).Items {
			out["sa/"+sa.Name] = sa.ResourceVersion
		}
		for _, ro := range mustList[rbacv1.RoleList](t, c, nsName).Items {
			out["role/"+ro.Name] = ro.ResourceVersion
		}
		for _, rb := range mustList[rbacv1.RoleBindingList](t, c, nsName).Items {
			out["rbac/"+rb.Name] = rb.ResourceVersion
		}
		for _, q := range mustList[corev1.ResourceQuotaList](t, c, nsName).Items {
			out["quota/"+q.Name] = q.ResourceVersion
		}
		for _, lr := range mustList[corev1.LimitRangeList](t, c, nsName).Items {
			out["lr/"+lr.Name] = lr.ResourceVersion
		}
		for _, np := range mustList[networkingv1.NetworkPolicyList](t, c, nsName).Items {
			out["np/"+np.Name] = np.ResourceVersion
		}
		return out
	}
	before := snapshot()
	for i := 0; i < 2; i++ {
		if err := reconcileTeam(t, r, "alpha"); err != nil {
			t.Fatalf("steady-state reconcile %d: %v", i, err)
		}
	}
	after := snapshot()
	if len(before) == 0 {
		t.Fatalf("no scaffold objects found in %s", nsName)
	}
	for k, v := range before {
		if after[k] != v {
			t.Errorf("steady-state reconcile wrote %s (resourceVersion %s -> %s) — AC5 claims zero writes", k, v, after[k])
		}
	}

	// Self-heal: delete the default-deny NetworkPolicy; the next reconcile
	// must bring it back (the namespace must not run wide open until the
	// next Team write).
	deny := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: "ksquad-default-deny", Namespace: nsName}}
	if err := c.Delete(context.Background(), deny); err != nil {
		t.Fatalf("delete default-deny: %v", err)
	}
	if err := reconcileTeam(t, r, "alpha"); err != nil {
		t.Fatalf("reconcile after scaffold delete: %v", err)
	}
	var restored networkingv1.NetworkPolicy
	if err := c.Get(context.Background(), types.NamespacedName{Name: "ksquad-default-deny", Namespace: nsName}, &restored); err != nil {
		t.Fatalf("default-deny NetworkPolicy not self-healed: %v", err)
	}
	if len(restored.Spec.PolicyTypes) != 2 {
		t.Errorf("restored default-deny policyTypes = %v, want both Ingress and Egress", restored.Spec.PolicyTypes)
	}

	// Label drift restores: a stripped team label must not stay stripped
	// (it is the tenancy filter the Watches mapper keys on).
	role.Labels = map[string]string{"someone-else": "yes"}
	if err := c.Update(context.Background(), &role); err != nil {
		t.Fatalf("strip role labels: %v", err)
	}
	if err := reconcileTeam(t, r, "alpha"); err != nil {
		t.Fatalf("reconcile after label strip: %v", err)
	}
	var healed rbacv1.Role
	if err := c.Get(context.Background(), types.NamespacedName{Name: AgentServiceAccount, Namespace: nsName}, &healed); err != nil {
		t.Fatalf("get role: %v", err)
	}
	if healed.Labels[LabelTeam] != "alpha" || healed.Labels[LabelTeamNamespace] != "default" {
		t.Errorf("stripped team labels not restored: %+v", healed.Labels)
	}
	if healed.Labels["someone-else"] != "yes" {
		t.Errorf("foreign label wiped by label restore: %+v", healed.Labels)
	}
}

func mustList[L any, PL interface {
	client.ObjectList
	*L
}](t *testing.T, c client.Client, nsName string) *L {
	t.Helper()
	var l L
	if err := c.List(context.Background(), PL(&l), client.InNamespace(nsName)); err != nil {
		t.Fatalf("list %T: %v", l, err)
	}
	return &l
}

// TestTeardownTenancyLabelAsymmetry (PR #89 follow-up F1): provision refuses
// to adopt a namespace whose team label matches but whose TENANCY label
// does not — teardown must refuse symmetrically. The pre-F1 check looked
// only at ksquad.io/team, so exactly that namespace (adoption refused,
// then Team deleted) would have been DELETED on teardown.
func TestTeardownTenancyLabelAsymmetry(t *testing.T) {
	team := newTeam("alpha", "uid-alpha")
	nsName := NamespaceNameFor(team)
	// Team label right, tenancy label wrong/missing: adoption is refused
	// (AC7 discipline) — and by symmetry, so must deletion be.
	foreignish := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name:   nsName,
		Labels: map[string]string{LabelTeam: "alpha"},
	}}
	r, c := newReconciler(t, team, foreignish)

	if err := reconcileTeam(t, r, "alpha"); err == nil {
		t.Fatalf("provision over a wrong-tenancy namespace must fail closed")
	}

	// Delete the Team and run teardown.
	var teamObj api.Team
	_ = c.Get(context.Background(), types.NamespacedName{Name: "alpha", Namespace: "default"}, &teamObj)
	if err := c.Delete(context.Background(), &teamObj); err != nil {
		t.Fatalf("delete team: %v", err)
	}
	if err := reconcileTeam(t, r, "alpha"); err != nil {
		t.Fatalf("teardown reconcile: %v", err)
	}

	// The namespace must still exist (only its tenancy label was wrong —
	// it was never ours to delete), and the Team must be released.
	var ns corev1.Namespace
	if err := c.Get(context.Background(), types.NamespacedName{Name: nsName}, &ns); err != nil {
		t.Fatalf("wrong-tenancy namespace deleted on teardown (F1 asymmetry): %v", err)
	}
	var cleared api.Team
	err := c.Get(context.Background(), types.NamespacedName{Name: "alpha", Namespace: "default"}, &cleared)
	if !apierrors.IsNotFound(err) {
		t.Fatalf("team not released after teardown: err=%v finalizers=%v", err, cleared.Finalizers)
	}
}

// TestHealedConflictClearsCondition (PR #89 follow-up F3): a NamespaceConflict
// persisted next to NamespaceReady=True must be REMOVED once the conflict
// heals, even when the ready condition itself does not change — condition
// removal has to count as a status change, or the fail-closed condition
// lingers forever (the pre-F3 write gate skipped the Update).
func TestHealedConflictClearsCondition(t *testing.T) {
	team := newTeam("alpha", "uid-alpha")
	nsName := NamespaceNameFor(team)
	r, c := newReconciler(t, team)

	// (a) Provision cleanly: NamespaceReady=True, ObservedGeneration stamped.
	if err := reconcileTeam(t, r, "alpha"); err != nil {
		t.Fatalf("initial reconcile: %v", err)
	}

	// (b) Replace the namespace with a foreign squatter: the next reconcile
	// fails closed and persists NamespaceConflict (Ready stays True).
	var ns corev1.Namespace
	if err := c.Get(context.Background(), types.NamespacedName{Name: nsName}, &ns); err != nil {
		t.Fatalf("get namespace: %v", err)
	}
	if err := c.Delete(context.Background(), &ns); err != nil {
		t.Fatalf("delete managed namespace: %v", err)
	}
	squatter := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: nsName}}
	if err := c.Create(context.Background(), squatter); err != nil {
		t.Fatalf("create squatter namespace: %v", err)
	}
	if err := reconcileTeam(t, r, "alpha"); err == nil {
		t.Fatalf("reconcile over squatter must fail closed")
	}
	var conflicted api.Team
	_ = c.Get(context.Background(), types.NamespacedName{Name: "alpha", Namespace: "default"}, &conflicted)
	if !hasConditionTrue(conflicted.Status.Conditions, condNamespaceConflict) {
		t.Fatalf("NamespaceConflict not recorded: %v", conflicted.Status.Conditions)
	}

	// (c) Heal: remove the squatter; the next reconcile succeeds with an
	// UNCHANGED ready condition and equal generations — exactly the shape
	// where the pre-F3 gate issued no status write.
	if err := c.Delete(context.Background(), squatter); err != nil {
		t.Fatalf("delete squatter: %v", err)
	}
	if err := reconcileTeam(t, r, "alpha"); err != nil {
		t.Fatalf("healed reconcile: %v", err)
	}

	var healed api.Team
	_ = c.Get(context.Background(), types.NamespacedName{Name: "alpha", Namespace: "default"}, &healed)
	for _, cond := range healed.Status.Conditions {
		if cond.Type == condNamespaceConflict {
			t.Errorf("NamespaceConflict lingered after heal: %+v", healed.Status.Conditions)
		}
	}
	if !hasConditionTrue(healed.Status.Conditions, condNamespaceReady) {
		t.Errorf("NamespaceReady not true after heal: %v", healed.Status.Conditions)
	}
}

// TestProvisionIntoTerminatingNamespaceWaits (PR #89 follow-up F8):
// provisioning into a managed namespace that is Terminating surfaces a
// dedicated condition (reason WaitForGone) and requeues — never the opaque
// "unable to create new content in namespace … terminating" API-error
// loop. Once the namespace is fully gone, the next reconcile provisions
// cleanly and the condition clears.
func TestProvisionIntoTerminatingNamespaceWaits(t *testing.T) {
	team := newTeam("alpha", "uid-alpha")
	nsName := NamespaceNameFor(team)
	// A managed namespace wedged in Terminating (its own finalizer keeps it
	// from disappearing).
	terminating := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name:       nsName,
		Labels:     map[string]string{LabelTeam: "alpha", LabelTenancy: TenancySquad},
		Finalizers: []string{"example.com/wedge"},
	}}
	r, c := newReconciler(t, team, terminating)
	if err := c.Delete(context.Background(), terminating); err != nil {
		t.Fatalf("start namespace deletion: %v", err)
	}

	// First reconcile: no error, a wait-for-gone requeue, the condition set
	// and NamespaceReady absent.
	res, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: "alpha", Namespace: "default"},
	})
	if err != nil {
		t.Fatalf("reconcile over terminating namespace errored (want wait-for-gone requeue): %v", err)
	}
	if res.RequeueAfter != terminatingRequeue {
		t.Errorf("RequeueAfter = %v, want %v", res.RequeueAfter, terminatingRequeue)
	}
	var waiting api.Team
	_ = c.Get(context.Background(), types.NamespacedName{Name: "alpha", Namespace: "default"}, &waiting)
	sawTerminating, sawReady := false, false
	for _, cond := range waiting.Status.Conditions {
		if cond.Type == condNamespaceTerminating && cond.Status == metav1.ConditionTrue && cond.Reason == "WaitForGone" {
			sawTerminating = true
		}
		if cond.Type == condNamespaceReady {
			sawReady = true
		}
	}
	if !sawTerminating {
		t.Errorf("NamespaceTerminating/WaitForGone condition not recorded: %v", waiting.Status.Conditions)
	}
	if sawReady {
		t.Errorf("NamespaceReady=True persisted next to a terminating namespace: %v", waiting.Status.Conditions)
	}

	// Nothing was provisioned into the draining namespace.
	var sas corev1.ServiceAccountList
	if err := c.List(context.Background(), &sas, client.InNamespace(nsName)); err != nil {
		t.Fatalf("list SAs: %v", err)
	}
	if len(sas.Items) != 0 {
		t.Errorf("scaffold provisioned into a Terminating namespace: %v", sas.Items)
	}

	// Unwedge and fully remove the namespace; the next reconcile
	// provisions fresh and clears the terminating condition.
	var wedged corev1.Namespace
	if err := c.Get(context.Background(), types.NamespacedName{Name: nsName}, &wedged); err != nil {
		t.Fatalf("get wedged namespace: %v", err)
	}
	wedged.Finalizers = nil
	if err := c.Update(context.Background(), &wedged); err != nil {
		t.Fatalf("clear wedge finalizer: %v", err)
	}
	if err := c.Delete(context.Background(), &wedged); err != nil && !apierrors.IsNotFound(err) {
		t.Fatalf("finish namespace deletion: %v", err)
	}
	if err := reconcileTeam(t, r, "alpha"); err != nil {
		t.Fatalf("post-gone reconcile: %v", err)
	}
	var fresh api.Team
	_ = c.Get(context.Background(), types.NamespacedName{Name: "alpha", Namespace: "default"}, &fresh)
	for _, cond := range fresh.Status.Conditions {
		if cond.Type == condNamespaceTerminating {
			t.Errorf("NamespaceTerminating lingered after clean provision: %+v", fresh.Status.Conditions)
		}
	}
	if !hasConditionTrue(fresh.Status.Conditions, condNamespaceReady) {
		t.Errorf("NamespaceReady not true after clean provision: %v", fresh.Status.Conditions)
	}
}

// TestControlPlaneEgressPortScoped (PR #89 follow-up F4): the
// allow-control-plane companion must be port-scoped like the DNS companion
// — TCP 443/8080 only — so a squad cannot reach Postgres (or anything
// else) that happens to live in the control-plane namespace.
func TestControlPlaneEgressPortScoped(t *testing.T) {
	r, c := newReconciler(t, newTeam("alpha", "uid-alpha"))
	if err := reconcileTeam(t, r, "alpha"); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	var team api.Team
	_ = c.Get(context.Background(), types.NamespacedName{Name: "alpha", Namespace: "default"}, &team)

	var allowCP networkingv1.NetworkPolicy
	if err := c.Get(context.Background(), types.NamespacedName{Name: "ksquad-allow-control-plane", Namespace: team.Status.Namespace}, &allowCP); err != nil {
		t.Fatalf("get allow-control-plane NetworkPolicy: %v", err)
	}
	if len(allowCP.Spec.Egress) != 1 {
		t.Fatalf("egress rules = %d, want 1", len(allowCP.Spec.Egress))
	}
	rule := allowCP.Spec.Egress[0]
	if len(rule.Ports) == 0 {
		t.Fatalf("control-plane egress is not port-scoped (any port/protocol to the whole namespace, F4)")
	}
	saw443, saw8080 := false, false
	for _, p := range rule.Ports {
		if p.Protocol == nil || *p.Protocol != tcpProtocol || p.Port == nil {
			t.Errorf("non-TCP or portless egress entry: %+v", p)
			continue
		}
		switch p.Port.IntValue() {
		case 443:
			saw443 = true
		case 8080:
			saw8080 = true
		default:
			t.Errorf("unexpected control-plane egress port %v (F4 allowlist is 443/8080)", p.Port)
		}
	}
	if !saw443 || !saw8080 {
		t.Errorf("control-plane egress ports missing 443/8080: %+v", rule.Ports)
	}
}

// TestControlPlaneIngressSupervisorPort (ISI-4188 gap 6): the pod-side
// dispatch path POSTs the A2A task from the operator to the sandbox
// supervisor's :8080 — the allow-control-plane policy must open exactly that
// ingress hop (TCP 8080, control-plane namespace only) or the team
// default-deny drops every dispatch.
func TestControlPlaneIngressSupervisorPort(t *testing.T) {
	r, c := newReconciler(t, newTeam("alpha", "uid-alpha"))
	if err := reconcileTeam(t, r, "alpha"); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	var team api.Team
	_ = c.Get(context.Background(), types.NamespacedName{Name: "alpha", Namespace: "default"}, &team)

	var allowCP networkingv1.NetworkPolicy
	if err := c.Get(context.Background(), types.NamespacedName{Name: "ksquad-allow-control-plane", Namespace: team.Status.Namespace}, &allowCP); err != nil {
		t.Fatalf("get allow-control-plane NetworkPolicy: %v", err)
	}
	if len(allowCP.Spec.Ingress) != 1 {
		t.Fatalf("ingress rules = %d, want 1 (supervisor dispatch hop)", len(allowCP.Spec.Ingress))
	}
	rule := allowCP.Spec.Ingress[0]
	if len(rule.From) != 1 || rule.From[0].NamespaceSelector == nil {
		t.Fatalf("ingress from = %+v, want a single control-plane namespaceSelector", rule.From)
	}
	if got := rule.From[0].NamespaceSelector.MatchLabels["kubernetes.io/metadata.name"]; got == "" {
		t.Errorf("ingress namespaceSelector does not pin the control-plane namespace: %+v", rule.From[0].NamespaceSelector)
	}
	if len(rule.Ports) != 1 || rule.Ports[0].Port == nil || rule.Ports[0].Port.IntValue() != 8080 {
		t.Errorf("ingress ports = %+v, want TCP 8080 only (the supervisor task port)", rule.Ports)
	}
}

// TestConditionTransitionTimePinnedByClock (PR #89 follow-up F9): the
// Reconciler.Now clock is actually wired into condition transitions — a
// frozen clock produces a frozen LastTransitionTime instead of the wall
// clock (meta.SetStatusCondition honors a pre-set LastTransitionTime).
func TestConditionTransitionTimePinnedByClock(t *testing.T) {
	frozen := metav1.Time{Time: time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)}
	c := fake.NewClientBuilder().WithScheme(newScheme(t)).
		WithObjects(newTeam("alpha", "uid-alpha")).WithStatusSubresource(&api.Team{}, &api.MCPServer{}).Build()
	r := &Reconciler{Client: c, Now: func() metav1.Time { return frozen }}

	if err := reconcileTeam(t, r, "alpha"); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	var team api.Team
	_ = c.Get(context.Background(), types.NamespacedName{Name: "alpha", Namespace: "default"}, &team)
	for _, cond := range team.Status.Conditions {
		if cond.Type == condNamespaceReady && !cond.LastTransitionTime.Equal(&frozen) {
			t.Errorf("NamespaceReady LastTransitionTime = %v, want the frozen clock %v (Now field not wired)", cond.LastTransitionTime, frozen)
		}
	}
}

// TestProvisionCredentialTesterScaffold (E3-S2, ISI-3680, AD-7): every squad
// namespace carries the get-only credential-tester Role + RoleBinding — the
// CONTAINED Secret read the apiserver's test-connection probe depends on.
// The grant is get-only (never list/watch/write), namespaced (the apiserver's
// cluster-wide posture stays create-only, ISI-3671), and binds the
// control-plane apiserver SA (exact subject from the reconciler fields,
// chart-rendered env in prod).
func TestProvisionCredentialTesterScaffold(t *testing.T) {
	r, c := newReconciler(t, newTeam("alpha", "uid-alpha"))
	r.ApiserverNamespace = "k8squad-system"
	r.ApiserverServiceAccount = "k8squad-apiserver"

	if err := reconcileTeam(t, r, "alpha"); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	var team api.Team
	if err := c.Get(context.Background(), types.NamespacedName{Name: "alpha", Namespace: "default"}, &team); err != nil {
		t.Fatalf("get team: %v", err)
	}
	ns := team.Status.Namespace

	var role rbacv1.Role
	if err := c.Get(context.Background(), types.NamespacedName{Name: CredentialTesterRole, Namespace: ns}, &role); err != nil {
		t.Fatalf("get credential-tester Role: %v", err)
	}
	if len(role.Rules) != 1 {
		t.Fatalf("credential-tester Role rules = %v, want exactly one", role.Rules)
	}
	rule := role.Rules[0]
	if len(rule.Verbs) != 1 || rule.Verbs[0] != "get" {
		t.Errorf("credential-tester verbs = %v, want [get] ONLY (no list/watch/write)", rule.Verbs)
	}
	if len(rule.Resources) != 1 || rule.Resources[0] != "secrets" {
		t.Errorf("credential-tester resources = %v, want [secrets]", rule.Resources)
	}
	if len(rule.APIGroups) != 1 || rule.APIGroups[0] != "" {
		t.Errorf("credential-tester apiGroups = %v, want core (\"\")", rule.APIGroups)
	}

	var binding rbacv1.RoleBinding
	if err := c.Get(context.Background(), types.NamespacedName{Name: CredentialTesterRole, Namespace: ns}, &binding); err != nil {
		t.Fatalf("get credential-tester RoleBinding: %v", err)
	}
	if len(binding.Subjects) != 1 {
		t.Fatalf("subjects = %v, want exactly one", binding.Subjects)
	}
	subj := binding.Subjects[0]
	if subj.Kind != rbacv1.ServiceAccountKind || subj.Namespace != "k8squad-system" || subj.Name != "k8squad-apiserver" {
		t.Errorf("subject = %+v, want the control-plane apiserver SA", subj)
	}
	if binding.RoleRef.Kind != "Role" || binding.RoleRef.Name != CredentialTesterRole {
		t.Errorf("roleRef = %+v, want the namespaced credential-tester Role", binding.RoleRef)
	}
}

// TestProvisionCredentialTesterDefaults — empty reconciler fields fall back
// to the default install shape (ksquad-system / ksquad-apiserver) so a bare
// dev run still provisions a working grant.
func TestProvisionCredentialTesterDefaults(t *testing.T) {
	r, c := newReconciler(t, newTeam("alpha", "uid-alpha"))

	if err := reconcileTeam(t, r, "alpha"); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	var team api.Team
	if err := c.Get(context.Background(), types.NamespacedName{Name: "alpha", Namespace: "default"}, &team); err != nil {
		t.Fatalf("get team: %v", err)
	}

	var binding rbacv1.RoleBinding
	if err := c.Get(context.Background(), types.NamespacedName{Name: CredentialTesterRole, Namespace: team.Status.Namespace}, &binding); err != nil {
		t.Fatalf("get credential-tester RoleBinding: %v", err)
	}
	if binding.Subjects[0].Namespace != DefaultApiserverNamespace || binding.Subjects[0].Name != DefaultApiserverServiceAccount {
		t.Errorf("default subject = %+v, want %s/%s", binding.Subjects[0], DefaultApiserverNamespace, DefaultApiserverServiceAccount)
	}
}

// TestTelemetryTargetFromEndpoint (ISI-4188 gap 9): the OTLP endpoint env
// parses into a namespace or IP egress target; a bare hostname (no namespace
// label) and empty input yield nil — never a silently widened egress.
func TestTelemetryTargetFromEndpoint(t *testing.T) {
	cases := []struct {
		in      string
		wantNS  string
		wantIP  string
		wantPt  int32
		wantNil bool
	}{
		{in: "http://otel-gateway-collector.observability:4317", wantNS: "observability", wantPt: 4317},
		{in: "otel-gateway-collector.observability:4318", wantNS: "observability", wantPt: 4318},
		{in: "https://gw.observability.svc.cluster.local:4317", wantNS: "observability", wantPt: 4317},
		{in: "otel-gateway-collector.observability", wantNS: "observability", wantPt: 4317},
		{in: "http://10.0.0.50:4317", wantIP: "10.0.0.50", wantPt: 4317},
		{in: "10.0.0.50", wantIP: "10.0.0.50", wantPt: 4317},
		{in: "", wantNil: true},
		{in: "   ", wantNil: true},
		{in: "localhost:4317", wantNil: true},
	}
	for _, tc := range cases {
		got := TelemetryTargetFromEndpoint(tc.in)
		if tc.wantNil {
			if got != nil {
				t.Errorf("TelemetryTargetFromEndpoint(%q) = %+v, want nil", tc.in, got)
			}
			continue
		}
		if got == nil {
			t.Errorf("TelemetryTargetFromEndpoint(%q) = nil, want ns=%q ip=%q port=%d", tc.in, tc.wantNS, tc.wantIP, tc.wantPt)
			continue
		}
		if got.Namespace != tc.wantNS || got.IP != tc.wantIP || got.Port != tc.wantPt {
			t.Errorf("TelemetryTargetFromEndpoint(%q) = %+v, want ns=%q ip=%q port=%d", tc.in, got, tc.wantNS, tc.wantIP, tc.wantPt)
		}
	}
}

// TestTelemetryEgressPolicyScoped (ISI-4188 gap 9): with a telemetry target
// configured the scaffold gains the ksquad-allow-telemetry companion —
// port-scoped TCP egress to the gateway namespace only — and without a
// target the companion is absent (stdout-export posture gets no hole).
func TestTelemetryEgressPolicyScoped(t *testing.T) {
	r, c := newReconciler(t, newTeam("alpha", "uid-alpha"))
	r.TelemetryTarget = &TelemetryTarget{Namespace: "observability", Port: 4317}
	if err := reconcileTeam(t, r, "alpha"); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	var team api.Team
	_ = c.Get(context.Background(), types.NamespacedName{Name: "alpha", Namespace: "default"}, &team)

	var allowOTel networkingv1.NetworkPolicy
	if err := c.Get(context.Background(), types.NamespacedName{Name: "ksquad-allow-telemetry", Namespace: team.Status.Namespace}, &allowOTel); err != nil {
		t.Fatalf("get allow-telemetry NetworkPolicy: %v", err)
	}
	if len(allowOTel.Spec.Egress) != 1 {
		t.Fatalf("telemetry egress rules = %d, want 1", len(allowOTel.Spec.Egress))
	}
	rule := allowOTel.Spec.Egress[0]
	if len(rule.To) != 1 || rule.To[0].NamespaceSelector == nil {
		t.Fatalf("telemetry peer = %+v, want namespaceSelector", rule.To)
	}
	if got := rule.To[0].NamespaceSelector.MatchLabels["kubernetes.io/metadata.name"]; got != "observability" {
		t.Errorf("telemetry namespace = %q, want observability", got)
	}
	if len(rule.Ports) != 1 || rule.Ports[0].Port == nil || rule.Ports[0].Port.IntValue() != 4317 {
		t.Errorf("telemetry ports = %+v, want TCP 4317 only", rule.Ports)
	}

	// No target → no companion.
	r2, c2 := newReconciler(t, newTeam("beta", "uid-beta"))
	if err := reconcileTeam(t, r2, "beta"); err != nil {
		t.Fatalf("reconcile beta: %v", err)
	}
	var teamB api.Team
	_ = c2.Get(context.Background(), types.NamespacedName{Name: "beta", Namespace: "default"}, &teamB)
	var absent networkingv1.NetworkPolicy
	err := c2.Get(context.Background(), types.NamespacedName{Name: "ksquad-allow-telemetry", Namespace: teamB.Status.Namespace}, &absent)
	if err == nil {
		t.Error("allow-telemetry policy rendered without a telemetry target")
	}
}

// byoAgent is an Agent CR in the Team's home namespace ("default") whose
// modelEndpointRef points at a per-user endpoint Secret in the same namespace.
func byoAgent(name, secretName string) *api.Agent {
	return &api.Agent{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: api.AgentSpec{
			Model:            "qwen3.6:latest",
			ModelEndpointRef: &api.SecretRef{Name: secretName},
		},
	}
}

// byoEndpointSecret is the 7.5 BYO-endpoint credential Secret (endpointURL key).
func byoEndpointSecret(name, url string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Data:       map[string][]byte{"endpointURL": []byte(url)},
	}
}

func teamWithAgents(name, uid string, agents ...string) *api.Team {
	tm := newTeam(name, uid)
	for _, a := range agents {
		tm.Spec.Agents = append(tm.Spec.Agents, api.ObjectRef{Name: a})
	}
	return tm
}

// TestBYOModelEgressPolicy (ISI-4920): a team whose composition agent dials a
// BYO endpoint (Agent.spec.modelEndpointRef → a LAN Ollama at 10.0.0.185:11434)
// gains the ksquad-allow-byo-model companion — port-scoped TCP egress to that
// /32 only — so the sandbox is no longer blocked by ksquad-default-deny (the
// ISI-4829 "Cannot connect to API" symptom). A team with no BYO endpoint gets
// no hole.
func TestBYOModelEgressPolicy(t *testing.T) {
	r, c := newReconciler(t,
		teamWithAgents("alpha", "uid-alpha", "john"),
		byoAgent("john", "ollama-endpoint"),
		byoEndpointSecret("ollama-endpoint", "http://10.0.0.185:11434/v1"),
	)
	if err := reconcileTeam(t, r, "alpha"); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	var team api.Team
	_ = c.Get(context.Background(), types.NamespacedName{Name: "alpha", Namespace: "default"}, &team)

	var pol networkingv1.NetworkPolicy
	if err := c.Get(context.Background(), types.NamespacedName{Name: "ksquad-allow-byo-model", Namespace: team.Status.Namespace}, &pol); err != nil {
		t.Fatalf("get allow-byo-model NetworkPolicy: %v", err)
	}
	if len(pol.Spec.PolicyTypes) != 1 || pol.Spec.PolicyTypes[0] != networkingv1.PolicyTypeEgress {
		t.Errorf("policyTypes = %v, want [Egress]", pol.Spec.PolicyTypes)
	}
	if len(pol.Spec.Egress) != 1 {
		t.Fatalf("egress rules = %d, want 1", len(pol.Spec.Egress))
	}
	rule := pol.Spec.Egress[0]
	if len(rule.To) != 1 || rule.To[0].IPBlock == nil {
		t.Fatalf("byo peer = %+v, want an ipBlock", rule.To)
	}
	if got := rule.To[0].IPBlock.CIDR; got != "10.0.0.185/32" {
		t.Errorf("byo CIDR = %q, want 10.0.0.185/32", got)
	}
	if len(rule.Ports) != 1 || rule.Ports[0].Port == nil || rule.Ports[0].Port.IntValue() != 11434 {
		t.Errorf("byo ports = %+v, want TCP 11434 only", rule.Ports)
	}

	// Self-heal: delete the policy; the next reconcile recreates it (the
	// NetworkPolicy Watch scaffolds this like every other companion).
	if err := c.Delete(context.Background(), &pol); err != nil {
		t.Fatalf("delete byo policy: %v", err)
	}
	if err := reconcileTeam(t, r, "alpha"); err != nil {
		t.Fatalf("reconcile (self-heal): %v", err)
	}
	var healed networkingv1.NetworkPolicy
	if err := c.Get(context.Background(), types.NamespacedName{Name: "ksquad-allow-byo-model", Namespace: team.Status.Namespace}, &healed); err != nil {
		t.Fatalf("allow-byo-model not self-healed: %v", err)
	}

	// A team with no BYO endpoint → no companion.
	r2, c2 := newReconciler(t, newTeam("beta", "uid-beta"))
	if err := reconcileTeam(t, r2, "beta"); err != nil {
		t.Fatalf("reconcile beta: %v", err)
	}
	var teamB api.Team
	_ = c2.Get(context.Background(), types.NamespacedName{Name: "beta", Namespace: "default"}, &teamB)
	var absent networkingv1.NetworkPolicy
	if err := c2.Get(context.Background(), types.NamespacedName{Name: "ksquad-allow-byo-model", Namespace: teamB.Status.Namespace}, &absent); err == nil {
		t.Error("allow-byo-model policy rendered for a team with no BYO endpoint")
	}
}

// TestBYOModelEgressDedup (ISI-4920): two composition agents sharing one BYO
// endpoint collapse to a single egress rule (dedup), and an agent whose
// endpoint Secret is dangling is skipped best-effort rather than wedging the
// whole namespace provision.
func TestBYOModelEgressDedup(t *testing.T) {
	r, c := newReconciler(t,
		teamWithAgents("alpha", "uid-alpha", "john", "jane", "ghost"),
		byoAgent("john", "ollama-endpoint"),
		byoAgent("jane", "ollama-endpoint"),
		byoAgent("ghost", "missing-secret"), // dangling → skipped, not fatal
		byoEndpointSecret("ollama-endpoint", "http://10.0.0.185:11434"),
	)
	if err := reconcileTeam(t, r, "alpha"); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	var team api.Team
	_ = c.Get(context.Background(), types.NamespacedName{Name: "alpha", Namespace: "default"}, &team)
	var pol networkingv1.NetworkPolicy
	if err := c.Get(context.Background(), types.NamespacedName{Name: "ksquad-allow-byo-model", Namespace: team.Status.Namespace}, &pol); err != nil {
		t.Fatalf("get allow-byo-model NetworkPolicy: %v", err)
	}
	if len(pol.Spec.Egress) != 1 {
		t.Fatalf("egress rules = %d, want 1 (deduped)", len(pol.Spec.Egress))
	}
}

// TestByoEgressTargetFromURL (ISI-4920): the resolved BaseURL → egress target
// parse — IP → /32, scheme default ports, explicit in-cluster Service DNS →
// namespace peer, and a public FQDN → nil (core NetworkPolicy cannot match
// egress by DNS name).
func TestByoEgressTargetFromURL(t *testing.T) {
	cases := []struct {
		in      string
		wantNS  string
		wantIP  string
		wantPt  int32
		wantNil bool
	}{
		{in: "http://10.0.0.185:11434/v1", wantIP: "10.0.0.185", wantPt: 11434},
		{in: "https://10.0.0.185", wantIP: "10.0.0.185", wantPt: 443},
		{in: "http://10.0.0.185", wantIP: "10.0.0.185", wantPt: 80},
		{in: "http://ollama.mlns.svc.cluster.local:11434", wantNS: "mlns", wantPt: 11434},
		{in: "https://api.example.com/v1", wantNil: true},
		{in: "https://api.openai.com", wantNil: true},
		{in: "not a url", wantNil: true},
	}
	for _, tc := range cases {
		got := byoEgressTargetFromURL(tc.in)
		if tc.wantNil {
			if got != nil {
				t.Errorf("byoEgressTargetFromURL(%q) = %+v, want nil", tc.in, got)
			}
			continue
		}
		if got == nil {
			t.Errorf("byoEgressTargetFromURL(%q) = nil, want ns=%q ip=%q port=%d", tc.in, tc.wantNS, tc.wantIP, tc.wantPt)
			continue
		}
		if got.Namespace != tc.wantNS || got.IP != tc.wantIP || got.Port != tc.wantPt {
			t.Errorf("byoEgressTargetFromURL(%q) = %+v, want ns=%q ip=%q port=%d", tc.in, got, tc.wantNS, tc.wantIP, tc.wantPt)
		}
	}
}

// --- ISI-5473: EgressPolicy.spec.proxy path -------------------------------

func teamWithProjects(name, uid string, projects ...string) *api.Team {
	tm := newTeam(name, uid)
	for _, p := range projects {
		tm.Spec.Projects = append(tm.Spec.Projects, api.ObjectRef{Name: p})
	}
	return tm
}

func projectWithEgress(name, egressPolicyName string) *api.Project {
	proj := &api.Project{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
	}
	if egressPolicyName != "" {
		proj.Spec.EgressPolicyRef = &api.ObjectRef{Name: egressPolicyName}
	}
	return proj
}

func egressProxyPolicy(name, addr, port string) *api.EgressPolicy {
	return &api.EgressPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: api.EgressPolicySpec{
			Proxy: &api.EgressProxy{Address: addr, Port: port},
		},
	}
}

// egressProxySelectorPolicy builds an EgressPolicy whose proxy is declared by
// namespace+pod selector (ISI-5492, the Cilium-safe shape). Address is still
// supplied (the API requires it) but is ignored in favor of the selectors.
func egressProxySelectorPolicy(name, addr, port, proxyNS, proxyLabelKey, proxyLabelVal string) *api.EgressPolicy {
	return &api.EgressPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Spec: api.EgressPolicySpec{
			Proxy: &api.EgressProxy{
				Address: addr,
				Port:    port,
				NamespaceSelector: &metav1.LabelSelector{
					MatchLabels: map[string]string{"kubernetes.io/metadata.name": proxyNS},
				},
				PodSelector: &metav1.LabelSelector{
					MatchLabels: map[string]string{proxyLabelKey: proxyLabelVal},
				},
			},
		},
	}
}

// TestEgressProxyPolicy (ISI-5473): a team whose Project references an
// EgressPolicy with spec.proxy set gains the ksquad-allow-egress-proxy companion
// — port-scoped TCP egress to the proxy addr:port only — so the squad's FQDN model
// traffic (api.deepseek.com behind CloudFront) routes through the forward proxy
// instead of hitting default-deny. Self-heals on delete; absent for a team with no
// proxied Project.
func TestEgressProxyPolicy(t *testing.T) {
	r, c := newReconciler(t,
		teamWithProjects("alpha", "uid-alpha", "proj-a"),
		projectWithEgress("proj-a", "corp-egress"),
		egressProxyPolicy("corp-egress", "10.0.0.5", "3128"),
	)
	if err := reconcileTeam(t, r, "alpha"); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	var team api.Team
	_ = c.Get(context.Background(), types.NamespacedName{Name: "alpha", Namespace: "default"}, &team)

	var pol networkingv1.NetworkPolicy
	if err := c.Get(context.Background(), types.NamespacedName{Name: "ksquad-allow-egress-proxy", Namespace: team.Status.Namespace}, &pol); err != nil {
		t.Fatalf("get allow-egress-proxy NetworkPolicy: %v", err)
	}
	if len(pol.Spec.PolicyTypes) != 1 || pol.Spec.PolicyTypes[0] != networkingv1.PolicyTypeEgress {
		t.Errorf("policyTypes = %v, want [Egress]", pol.Spec.PolicyTypes)
	}
	if len(pol.Spec.Egress) != 1 {
		t.Fatalf("egress rules = %d, want 1", len(pol.Spec.Egress))
	}
	rule := pol.Spec.Egress[0]
	if len(rule.To) != 1 || rule.To[0].IPBlock == nil {
		t.Fatalf("proxy peer = %+v, want an ipBlock", rule.To)
	}
	if got := rule.To[0].IPBlock.CIDR; got != "10.0.0.5/32" {
		t.Errorf("proxy CIDR = %q, want 10.0.0.5/32", got)
	}
	if len(rule.Ports) != 1 || rule.Ports[0].Port == nil || rule.Ports[0].Port.IntValue() != 3128 {
		t.Errorf("proxy ports = %+v, want TCP 3128 only", rule.Ports)
	}
	if rule.Ports[0].Protocol == nil || *rule.Ports[0].Protocol != corev1.ProtocolTCP {
		t.Errorf("proxy protocol = %v, want TCP", rule.Ports[0].Protocol)
	}

	// Self-heal: delete the policy; the next reconcile recreates it.
	if err := c.Delete(context.Background(), &pol); err != nil {
		t.Fatalf("delete proxy policy: %v", err)
	}
	if err := reconcileTeam(t, r, "alpha"); err != nil {
		t.Fatalf("reconcile (self-heal): %v", err)
	}
	var healed networkingv1.NetworkPolicy
	if err := c.Get(context.Background(), types.NamespacedName{Name: "ksquad-allow-egress-proxy", Namespace: team.Status.Namespace}, &healed); err != nil {
		t.Fatalf("allow-egress-proxy not self-healed: %v", err)
	}

	// A team with a Project but no proxied EgressPolicy → no companion.
	r2, c2 := newReconciler(t,
		teamWithProjects("beta", "uid-beta", "proj-b"),
		projectWithEgress("proj-b", ""), // no egressPolicyRef
	)
	if err := reconcileTeam(t, r2, "beta"); err != nil {
		t.Fatalf("reconcile beta: %v", err)
	}
	var teamB api.Team
	_ = c2.Get(context.Background(), types.NamespacedName{Name: "beta", Namespace: "default"}, &teamB)
	var absent networkingv1.NetworkPolicy
	if err := c2.Get(context.Background(), types.NamespacedName{Name: "ksquad-allow-egress-proxy", Namespace: teamB.Status.Namespace}, &absent); err == nil {
		t.Error("allow-egress-proxy policy rendered for a team with no proxied Project")
	}
}

// TestEgressProxyDedup (ISI-5473): two Projects whose EgressPolicies point at the
// same proxy addr:port collapse to a single egress rule; a Project whose
// EgressPolicy is dangling is skipped best-effort rather than wedging the provision.
func TestEgressProxyDedup(t *testing.T) {
	r, c := newReconciler(t,
		teamWithProjects("alpha", "uid-alpha", "proj-a", "proj-b", "proj-ghost"),
		projectWithEgress("proj-a", "corp-egress-1"),
		projectWithEgress("proj-b", "corp-egress-2"),
		projectWithEgress("proj-ghost", "missing-egress"), // dangling → skipped
		egressProxyPolicy("corp-egress-1", "10.0.0.5", "3128"),
		egressProxyPolicy("corp-egress-2", "10.0.0.5", "3128"), // same proxy → dedup
	)
	if err := reconcileTeam(t, r, "alpha"); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	var team api.Team
	_ = c.Get(context.Background(), types.NamespacedName{Name: "alpha", Namespace: "default"}, &team)
	var pol networkingv1.NetworkPolicy
	if err := c.Get(context.Background(), types.NamespacedName{Name: "ksquad-allow-egress-proxy", Namespace: team.Status.Namespace}, &pol); err != nil {
		t.Fatalf("get allow-egress-proxy NetworkPolicy: %v", err)
	}
	if len(pol.Spec.Egress) != 1 {
		t.Fatalf("egress rules = %d, want 1 (deduped)", len(pol.Spec.Egress))
	}
}

// TestEgressProxySelectorPeer (ISI-5492): when the EgressPolicy declares the
// proxy by namespace+pod selector, the materialized ksquad-allow-egress-proxy
// rule targets the proxy pods with a selector peer — NOT a clusterIP/32 ipBlock,
// which is a silent no-op under Cilium socket-LB (the clusterIP is rewritten to a
// backend pod IP before egress policy eval, ISI-5490/ISI-5492). This is the path
// that lets the operator own the netpol on Cilium clusters.
func TestEgressProxySelectorPeer(t *testing.T) {
	r, c := newReconciler(t,
		teamWithProjects("alpha", "uid-alpha", "proj-a"),
		projectWithEgress("proj-a", "corp-egress"),
		// Address is the clusterIP (ignored); selectors target the proxy pods.
		egressProxySelectorPolicy("corp-egress", "10.0.0.5", "3128", "ksquad-egress", "app", "egress-proxy"),
	)
	if err := reconcileTeam(t, r, "alpha"); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	var team api.Team
	_ = c.Get(context.Background(), types.NamespacedName{Name: "alpha", Namespace: "default"}, &team)

	var pol networkingv1.NetworkPolicy
	if err := c.Get(context.Background(), types.NamespacedName{Name: "ksquad-allow-egress-proxy", Namespace: team.Status.Namespace}, &pol); err != nil {
		t.Fatalf("get allow-egress-proxy NetworkPolicy: %v", err)
	}
	if len(pol.Spec.Egress) != 1 {
		t.Fatalf("egress rules = %d, want 1", len(pol.Spec.Egress))
	}
	rule := pol.Spec.Egress[0]
	if len(rule.To) != 1 {
		t.Fatalf("peers = %d, want 1", len(rule.To))
	}
	peer := rule.To[0]
	if peer.IPBlock != nil {
		t.Errorf("peer has an ipBlock %q — want a selector peer (a clusterIP/32 ipBlock is a Cilium no-op)", peer.IPBlock.CIDR)
	}
	if peer.NamespaceSelector == nil || peer.NamespaceSelector.MatchLabels["kubernetes.io/metadata.name"] != "ksquad-egress" {
		t.Errorf("namespaceSelector = %+v, want metadata.name=ksquad-egress", peer.NamespaceSelector)
	}
	if peer.PodSelector == nil || peer.PodSelector.MatchLabels["app"] != "egress-proxy" {
		t.Errorf("podSelector = %+v, want app=egress-proxy", peer.PodSelector)
	}
	if len(rule.Ports) != 1 || rule.Ports[0].Port == nil || rule.Ports[0].Port.IntValue() != 3128 {
		t.Errorf("proxy ports = %+v, want 3128", rule.Ports)
	}
}

// TestProxyTargetFromSpec (ISI-5473): address normalization — IPv4 → /32, IPv6 →
// /128, an explicit CIDR verbatim, a named port preserved, and an FQDN/empty
// address → nil (core NetworkPolicy cannot match a DNS name).
func TestProxyTargetFromSpec(t *testing.T) {
	cases := []struct {
		name     string
		addr     string
		port     string
		proto    string
		wantNil  bool
		wantCIDR string
		wantPort string
	}{
		{name: "ipv4", addr: "10.0.0.5", port: "3128", wantCIDR: "10.0.0.5/32", wantPort: "3128"},
		{name: "ipv6", addr: "fd00::5", port: "3128", wantCIDR: "fd00::5/128", wantPort: "3128"},
		{name: "cidr-verbatim", addr: "10.0.0.0/24", port: "8080", wantCIDR: "10.0.0.0/24", wantPort: "8080"},
		{name: "named-port", addr: "10.0.0.5", port: "http-alt", wantCIDR: "10.0.0.5/32", wantPort: "http-alt"},
		{name: "fqdn-rejected", addr: "proxy.corp.example.com", port: "3128", wantNil: true},
		{name: "empty-addr", addr: "", port: "3128", wantNil: true},
		{name: "empty-port", addr: "10.0.0.5", port: "", wantNil: true},
		{name: "bad-cidr", addr: "10.0.0.0/99", port: "3128", wantNil: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := proxyTargetFromSpec(&api.EgressProxy{Address: tc.addr, Port: tc.port, Protocol: tc.proto})
			if tc.wantNil {
				if got != nil {
					t.Errorf("proxyTargetFromSpec(%q) = %+v, want nil", tc.addr, got)
				}
				return
			}
			if got == nil {
				t.Fatalf("proxyTargetFromSpec(%q) = nil, want CIDR=%q port=%q", tc.addr, tc.wantCIDR, tc.wantPort)
			}
			if got.CIDR != tc.wantCIDR || got.Port.String() != tc.wantPort {
				t.Errorf("proxyTargetFromSpec(%q) = {CIDR:%q Port:%q}, want {CIDR:%q Port:%q}", tc.addr, got.CIDR, got.Port.String(), tc.wantCIDR, tc.wantPort)
			}
			if got.Protocol != corev1.ProtocolTCP {
				t.Errorf("default protocol = %v, want TCP", got.Protocol)
			}
		})
	}

	// ISI-5492: selectors take precedence over Address — the result is a
	// selector target (no CIDR), even when Address is an FQDN that the ipBlock
	// path would reject. This is how an author opts the proxy rule onto the
	// Cilium-safe selector peer.
	t.Run("selector-wins-over-fqdn-address", func(t *testing.T) {
		got := proxyTargetFromSpec(&api.EgressProxy{
			Address:           "egress-proxy.ksquad-egress.svc.cluster.local",
			Port:              "3128",
			NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"kubernetes.io/metadata.name": "ksquad-egress"}},
			PodSelector:       &metav1.LabelSelector{MatchLabels: map[string]string{"app": "egress-proxy"}},
		})
		if got == nil {
			t.Fatal("proxyTargetFromSpec with selectors = nil, want a selector target")
		}
		if got.CIDR != "" {
			t.Errorf("CIDR = %q, want empty (selector peer carries no ipBlock)", got.CIDR)
		}
		if got.NamespaceSelector == nil || got.PodSelector == nil {
			t.Errorf("selectors dropped: ns=%+v pod=%+v", got.NamespaceSelector, got.PodSelector)
		}
		if got.Port.String() != "3128" {
			t.Errorf("port = %q, want 3128", got.Port.String())
		}
	})

	// A port is still mandatory on the selector path.
	t.Run("selector-without-port-rejected", func(t *testing.T) {
		got := proxyTargetFromSpec(&api.EgressProxy{
			Address:     "10.0.0.5",
			PodSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "egress-proxy"}},
		})
		if got != nil {
			t.Errorf("proxyTargetFromSpec(selector, no port) = %+v, want nil", got)
		}
	})
}

// ISI-7269: the aggregated Ready condition. A Team is Ready only when every
// MCPServer it owns in its squad namespace aggregates Ready=True (ADR-042);
// until then Ready=False names the servers it is waiting on, and a steady
// state re-reconcile leaves the status byte-identical.
func TestTeamReadyConditionAggregatesMCPServers(t *testing.T) {
	r, c := newReconciler(t, newTeam("ready-squad", "uid-ready"))
	if err := reconcileTeam(t, r, "ready-squad"); err != nil {
		t.Fatalf("first reconcile: %v", err)
	}

	readTeam := func() api.Team {
		t.Helper()
		var team api.Team
		if err := c.Get(context.Background(), types.NamespacedName{Name: "ready-squad", Namespace: "default"}, &team); err != nil {
			t.Fatalf("get team: %v", err)
		}
		return team
	}
	findCond := func(team api.Team, condType string) *metav1.Condition {
		for i := range team.Status.Conditions {
			if team.Status.Conditions[i].Type == condType {
				return &team.Status.Conditions[i]
			}
		}
		return nil
	}

	// Built-in MCPServers exist but carry no Ready condition yet: the Team
	// must report NamespaceReady=True with Ready=False, reason
	// MCPServersNotReady, and name the pending servers.
	team := readTeam()
	if !hasConditionTrue(team.Status.Conditions, condNamespaceReady) {
		t.Fatalf("NamespaceReady not True after provision")
	}
	ready := findCond(team, condTeamReady)
	if ready == nil || ready.Status != metav1.ConditionFalse {
		t.Fatalf("Ready condition = %+v, want False while owned MCPServers are not Ready", ready)
	}
	if ready.Reason != "MCPServersNotReady" {
		t.Fatalf("Ready reason = %q, want MCPServersNotReady", ready.Reason)
	}
	if !strings.Contains(ready.Message, "0/3 owned MCPServers Ready") {
		t.Fatalf("Ready message = %q, want the 0/3 aggregate count", ready.Message)
	}
	if !strings.Contains(ready.Message, "ksquad-memory-authoring") {
		t.Fatalf("Ready message = %q, want the pending server names", ready.Message)
	}

	// Flip one owned MCPServer to Ready: the aggregate must stay False.
	var servers api.MCPServerList
	if err := c.List(context.Background(), &servers, client.InNamespace(team.Status.Namespace)); err != nil {
		t.Fatalf("list MCPServers: %v", err)
	}
	if len(servers.Items) != 3 {
		t.Fatalf("owned MCPServers = %d, want the 3 built-ins", len(servers.Items))
	}
	flip := func(upto int) {
		t.Helper()
		for i := range servers.Items {
			status := metav1.ConditionFalse
			if i < upto {
				status = metav1.ConditionTrue
			}
			servers.Items[i].Status.Conditions = []metav1.Condition{{
				Type:               api.MCPServerConditionReady,
				Status:             status,
				Reason:             "Ready",
				Message:            "test",
				LastTransitionTime: fixedClock(),
			}}
			if err := c.Status().Update(context.Background(), &servers.Items[i]); err != nil {
				t.Fatalf("update MCPServer status: %v", err)
			}
		}
	}
	flip(2)
	if err := reconcileTeam(t, r, "ready-squad"); err != nil {
		t.Fatalf("reconcile after partial flip: %v", err)
	}
	team = readTeam()
	if ready := findCond(team, condTeamReady); ready == nil || ready.Status != metav1.ConditionFalse {
		t.Fatalf("Ready condition = %+v, want False while 2/3 MCPServers Ready", ready)
	}

	// All owned MCPServers Ready: the aggregate flips to True.
	flip(3)
	if err := reconcileTeam(t, r, "ready-squad"); err != nil {
		t.Fatalf("reconcile after full flip: %v", err)
	}
	team = readTeam()
	ready = findCond(team, condTeamReady)
	if ready == nil || ready.Status != metav1.ConditionTrue {
		t.Fatalf("Ready condition = %+v, want True once all owned MCPServers are Ready", ready)
	}
	if ready.Reason != "TeamReady" {
		t.Fatalf("Ready reason = %q, want TeamReady", ready.Reason)
	}
	if !strings.Contains(ready.Message, "3/3 owned MCPServers Ready") {
		t.Fatalf("Ready message = %q, want the 3/3 aggregate count", ready.Message)
	}

	// Steady state: a no-op reconcile leaves the conditions byte-identical.
	snapshot := team.Status.Conditions
	if err := reconcileTeam(t, r, "ready-squad"); err != nil {
		t.Fatalf("steady-state reconcile: %v", err)
	}
	again := readTeam()
	if len(again.Status.Conditions) != len(snapshot) {
		t.Fatalf("condition count changed on no-op reconcile: %d -> %d", len(snapshot), len(again.Status.Conditions))
	}
	for i := range snapshot {
		if snapshot[i] != again.Status.Conditions[i] {
			t.Fatalf("condition %d changed on no-op reconcile: %+v -> %+v", i, snapshot[i], again.Status.Conditions[i])
		}
	}
}

// TestTeardownDrainsLiveRuns (ISI-8117): generation rotation is
// delete-old-CR + create-new-CR, and the old CR teardown is the drain
// point. A queued (phase-less) Run in the squad namespace must hold the
// namespace deletion — dispatch must not be stranded mid-rotation — and a
// terminal Run must not wedge teardown.
func TestTeardownDrainsLiveRuns(t *testing.T) {
	r, c := newReconciler(t, newTeam("bravo", "uid-bravo"))
	if err := reconcileTeam(t, r, "bravo"); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	var team api.Team
	_ = c.Get(context.Background(), types.NamespacedName{Name: "bravo", Namespace: "default"}, &team)
	ns := team.Status.Namespace

	// A queued Run (phase empty — intake-minted, not yet driven) in the gen ns.
	run := &api.Run{ObjectMeta: metav1.ObjectMeta{Name: "intake-queued", Namespace: ns}}
	if err := c.Create(context.Background(), run); err != nil {
		t.Fatalf("seed run: %v", err)
	}

	if err := c.Delete(context.Background(), &team); err != nil {
		t.Fatalf("delete team: %v", err)
	}
	if err := reconcileTeam(t, r, "bravo"); err != nil {
		t.Fatalf("reconcile deleting team: %v", err)
	}

	// The namespace must survive (drain held) with the finalizer kept and
	// NamespaceDraining surfaced.
	var namespace corev1.Namespace
	if err := c.Get(context.Background(), types.NamespacedName{Name: ns}, &namespace); err != nil {
		t.Fatalf("namespace deleted under a live Run (ISI-8117 violation): %v", err)
	}
	var held api.Team
	_ = c.Get(context.Background(), types.NamespacedName{Name: "bravo", Namespace: "default"}, &held)
	if !containsString(FinalizerTenancy, held.Finalizers) {
		t.Fatalf("finalizer cleared while a Run is still live")
	}
	if !hasConditionTrue(held.Status.Conditions, condNamespaceDraining) {
		t.Errorf("NamespaceDraining condition not set: %v", held.Status.Conditions)
	}

	// Terminal Run: the drain completes and teardown proceeds.
	run.Status.Phase = api.RunPhaseSucceeded
	if err := c.Update(context.Background(), run); err != nil {
		t.Fatalf("settle run: %v", err)
	}
	if err := reconcileTeam(t, r, "bravo"); err != nil {
		t.Fatalf("reconcile after drain: %v", err)
	}
	if err := c.Get(context.Background(), types.NamespacedName{Name: ns}, &namespace); !apierrors.IsNotFound(err) {
		t.Fatalf("namespace must be deleted once the Run is terminal, got err=%v", err)
	}
	if err := reconcileTeam(t, r, "bravo"); err != nil {
		t.Fatalf("final reconcile: %v", err)
	}
	var cleared api.Team
	err := c.Get(context.Background(), types.NamespacedName{Name: "bravo", Namespace: "default"}, &cleared)
	if !apierrors.IsNotFound(err) {
		t.Fatalf("team should be gone after finalizer cleared, got err=%v finalizers=%v", err, cleared.Finalizers)
	}
}
