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
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/K8squad/K8squad/api/v1alpha1"
)

// TestFinalizeExportS3FromEnv (ISI-8701): the per-team companion only turns
// on for a COMPLETE env contract — feature flag, Secret name, both keys. A
// half-specified contract must stay dark: the writer Job fails the same way
// with a missing Secret as with a half-provisioned one, and an inert
// scaffold is easier to reason about than a broken one.
func TestFinalizeExportS3FromEnv(t *testing.T) {
	env := map[string]string{}
	get := func(k string) string { return env[k] }

	if got := FinalizeExportS3FromEnv(get); got != nil {
		t.Fatalf("default env: want nil companion, got %+v", got)
	}

	env["KSQUAD_FINALIZE_EXPORT_ENABLED"] = "true"
	if got := FinalizeExportS3FromEnv(get); got != nil {
		t.Fatalf("enabled but empty contract: want nil companion, got %+v", got)
	}

	env["KSQUAD_FINALIZE_EXPORT_S3_SECRET"] = "finalize-export-s3"
	env["KSQUAD_FINALIZE_EXPORT_S3_ACCESS_KEY_ID"] = "rustfsadmin"
	if got := FinalizeExportS3FromEnv(get); got != nil {
		t.Fatalf("enabled missing secret key: want nil companion, got %+v", got)
	}

	env["KSQUAD_FINALIZE_EXPORT_S3_SECRET_ACCESS_KEY"] = "rustfsadmin"
	got := FinalizeExportS3FromEnv(get)
	if got == nil || got.Name != "finalize-export-s3" || got.AccessKeyID != "rustfsadmin" || got.SecretAccessKey != "rustfsadmin" {
		t.Fatalf("complete contract: want full spec, got %+v", got)
	}

	for _, off := range []string{"false", "0", ""} {
		env["KSQUAD_FINALIZE_EXPORT_ENABLED"] = off
		if got := FinalizeExportS3FromEnv(get); got != nil {
			t.Fatalf("enabled=%q: want nil companion, got %+v", off, got)
		}
	}
}

// TestProvisionFinalizeExportS3Secret (ISI-8701): one reconcile provisions
// the finalize-export-s3 Secret into the freshly-bootstrapped squad
// namespace with the exact contract the snapshot-export writer Job
// EnvFroms: Opaque, both AWS keys, team tenancy labels.
func TestProvisionFinalizeExportS3Secret(t *testing.T) {
	r, c := newReconciler(t, newTeam("bmad-squad", "uid-bmad"))
	r.FinalizeExportS3 = &FinalizeExportS3Secret{
		Name:            "finalize-export-s3",
		AccessKeyID:     "rustfsadmin",
		SecretAccessKey: "rustfsadmin",
	}

	if err := reconcileTeam(t, r, "bmad-squad"); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	ns := teamNamespace(t, c, "bmad-squad")

	var sec corev1.Secret
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: "finalize-export-s3"}, &sec); err != nil {
		t.Fatalf("finalize-export-s3 not provisioned in %s: %v", ns, err)
	}
	if sec.Type != corev1.SecretTypeOpaque {
		t.Fatalf("secret type = %q, want Opaque", sec.Type)
	}
	if got := secretPlainValue(&sec, "AWS_ACCESS_KEY_ID"); got != "rustfsadmin" {
		t.Fatalf("AWS_ACCESS_KEY_ID = %q, want rustfsadmin", got)
	}
	if got := secretPlainValue(&sec, "AWS_SECRET_ACCESS_KEY"); got != "rustfsadmin" {
		t.Fatalf("AWS_SECRET_ACCESS_KEY = %q, want rustfsadmin", got)
	}
	if sec.Labels[LabelTeam] != "bmad-squad" || sec.Labels[LabelTenancy] != TenancySquad {
		t.Fatalf("secret labels = %v, want team=bmad-squad tenancy=squad", sec.Labels)
	}
}

// TestProvisionNoFinalizeExportS3SecretWhenUnset (ISI-8701): dark default —
// no contract on the operator, no Secret in the scaffold. The companion is
// strictly opt-in with the finalize-export feature.
func TestProvisionNoFinalizeExportS3SecretWhenUnset(t *testing.T) {
	r, c := newReconciler(t, newTeam("sympozium-squad", "uid-sympo"))

	if err := reconcileTeam(t, r, "sympozium-squad"); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	ns := teamNamespace(t, c, "sympozium-squad")

	var sec corev1.Secret
	err := c.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: "finalize-export-s3"}, &sec)
	if !apierrors.IsNotFound(err) {
		t.Fatalf("dark default: want no finalize-export-s3 in %s, got err=%v sec=%+v", ns, err, sec)
	}
}

// TestFinalizeExportS3SecretSelfHeals (ISI-8701): a drifted Secret (stale
// key material, a foreign injected key) is restored by the next reconcile —
// the exact path that backfills the two ProxOps-seeded team namespaces and
// repairs credential rotation for every existing team.
func TestFinalizeExportS3SecretSelfHeals(t *testing.T) {
	r, c := newReconciler(t, newTeam("alpha", "uid-alpha"))
	r.FinalizeExportS3 = &FinalizeExportS3Secret{
		Name:            "finalize-export-s3",
		AccessKeyID:     "rustfsadmin",
		SecretAccessKey: "rotated-pair",
	}

	if err := reconcileTeam(t, r, "alpha"); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	ns := teamNamespace(t, c, "alpha")

	// Drift: stale credential material plus a foreign key EnvFrom would
	// project into the writer pod.
	var sec corev1.Secret
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: "finalize-export-s3"}, &sec); err != nil {
		t.Fatalf("get drifted secret: %v", err)
	}
	sec.StringData = nil
	sec.Data = map[string][]byte{
		"AWS_ACCESS_KEY_ID":     []byte("stale"),
		"AWS_SECRET_ACCESS_KEY": []byte("stale"),
		"INJECTED_EXTRA":        []byte("env-var-injection"),
	}
	if err := c.Update(context.Background(), &sec); err != nil {
		t.Fatalf("inject drift: %v", err)
	}

	if err := reconcileTeam(t, r, "alpha"); err != nil {
		t.Fatalf("re-heal reconcile: %v", err)
	}

	var healed corev1.Secret
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: "finalize-export-s3"}, &healed); err != nil {
		t.Fatalf("get healed secret: %v", err)
	}
	if got := secretPlainValue(&healed, "AWS_ACCESS_KEY_ID"); got != "rustfsadmin" {
		t.Fatalf("AWS_ACCESS_KEY_ID = %q, want rustfsadmin (heal did not apply)", got)
	}
	if got := secretPlainValue(&healed, "AWS_SECRET_ACCESS_KEY"); got != "rotated-pair" {
		t.Fatalf("AWS_SECRET_ACCESS_KEY = %q, want rotated-pair (heal did not apply)", got)
	}
	if secretHasPlainKey(&healed, "INJECTED_EXTRA") {
		t.Fatalf("foreign key INJECTED_EXTRA survived: EnvFrom would project it into the writer pod")
	}
}

// teamNamespace fetches the team and returns its recorded squad namespace.
func teamNamespace(t *testing.T, c client.Client, name string) string {
	t.Helper()
	var team api.Team
	if err := c.Get(context.Background(), types.NamespacedName{Name: name, Namespace: "default"}, &team); err != nil {
		t.Fatalf("get team %s: %v", name, err)
	}
	if team.Status.Namespace == "" {
		t.Fatalf("team %s: status.namespace not recorded", name)
	}
	return team.Status.Namespace
}

// secretPlainValue reads a key from whichever field the (real or fake) API
// server left it in: the API server folds StringData into Data, while some
// fake client builds keep StringData as authored.
func secretPlainValue(sec *corev1.Secret, key string) string {
	if v, ok := sec.StringData[key]; ok {
		return v
	}
	return string(sec.Data[key])
}

func secretHasPlainKey(sec *corev1.Secret, key string) bool {
	if _, ok := sec.Data[key]; ok {
		return true
	}
	_, ok := sec.StringData[key]
	return ok
}
