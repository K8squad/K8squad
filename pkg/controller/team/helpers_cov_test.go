package team

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Pure-helper coverage (ISI-8006): these in-package helpers carry branches the
// reconcile-flow tests never exercise directly (empty-default fallbacks, the
// "element removed" path, the nil-label merge seed). Table tests pin them so
// the L5 ratchet floor holds without threading a fake client through.

func TestRemoveString(t *testing.T) {
	got := removeString("b", []string{"a", "b", "c", "b"})
	if len(got) != 2 || got[0] != "a" || got[1] != "c" {
		t.Fatalf("removeString dropped the wrong elements: %v", got)
	}
	if out := removeString("x", nil); len(out) != 0 {
		t.Fatalf("removeString(nil) = %v, want empty", out)
	}
}

func TestMergeLabels(t *testing.T) {
	// No desired labels => no drift, existing untouched.
	existing := &corev1.ConfigMap{}
	desired := &corev1.ConfigMap{}
	if mergeLabels(existing, desired) {
		t.Fatal("mergeLabels reported drift for empty desired labels")
	}

	// Nil existing labels get seeded and stamped.
	desired.SetLabels(map[string]string{"k": "v"})
	if !mergeLabels(existing, desired) {
		t.Fatal("mergeLabels missed drift when seeding nil labels")
	}
	if existing.GetLabels()["k"] != "v" {
		t.Fatalf("mergeLabels did not stamp label: %v", existing.GetLabels())
	}

	// Already in sync => no further drift.
	if mergeLabels(existing, desired) {
		t.Fatal("mergeLabels reported drift when already in sync")
	}
}

func TestHasNamespaceOwner(t *testing.T) {
	var obj client.Object = &corev1.ConfigMap{}
	if hasNamespaceOwner(obj, types.UID("uid-1")) {
		t.Fatal("hasNamespaceOwner true with no owner refs")
	}
	obj.SetOwnerReferences([]metav1.OwnerReference{
		{Kind: "Namespace", UID: types.UID("uid-1")},
	})
	if !hasNamespaceOwner(obj, types.UID("uid-1")) {
		t.Fatal("hasNamespaceOwner missed matching namespace owner")
	}
	if hasNamespaceOwner(obj, types.UID("other")) {
		t.Fatal("hasNamespaceOwner matched the wrong UID")
	}
}

func TestReconcilerNamespaceDefaults(t *testing.T) {
	r := &Reconciler{}
	if got := r.controlPlaneNamespace(); got != SystemNamespace {
		t.Fatalf("controlPlaneNamespace default = %q, want %q", got, SystemNamespace)
	}
	if got := r.dnsNamespace(); got != "kube-system" {
		t.Fatalf("dnsNamespace default = %q, want kube-system", got)
	}

	r = &Reconciler{ControlPlaneNamespace: "cp-ns", DNSNamespace: "dns-ns"}
	if got := r.controlPlaneNamespace(); got != "cp-ns" {
		t.Fatalf("controlPlaneNamespace override = %q, want cp-ns", got)
	}
	if got := r.dnsNamespace(); got != "dns-ns" {
		t.Fatalf("dnsNamespace override = %q, want dns-ns", got)
	}
}
