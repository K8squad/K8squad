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

package finalizeexport

import (
	"context"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/K8squad/K8squad/api/v1alpha1"
	"github.com/K8squad/K8squad/internal/buildbrowser/exportjob"
	"github.com/K8squad/K8squad/internal/runsource"
)

const (
	testRunUID   = "11111111-1111-4111-8111-111111111111"
	testRunNS    = "ksquad-system"
	testRunName  = "run-demo"
	testTeamName = "squad-alpha"
	testSandbox  = "squad-alpha-sandbox"
	testProject  = "demo"
)

func testScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		t.Fatalf("add client-go scheme: %v", err)
	}
	if err := api.AddToScheme(s); err != nil {
		t.Fatalf("add ksquad scheme: %v", err)
	}
	return s
}

// fakeStore is an in-memory AteSnapshotStore for the reconciler tests.
type fakeStore struct {
	rows map[string]runsource.AteSnapshotRef
}

func (f fakeStore) AteSnapshotByRun(_ context.Context, runID string) (runsource.AteSnapshotRef, bool, error) {
	if f.rows == nil {
		return runsource.AteSnapshotRef{}, false, nil
	}
	ref, ok := f.rows[runID]
	return ref, ok, nil
}

func runFixture(phase api.RunPhase) *api.Run {
	return &api.Run{
		ObjectMeta: metav1.ObjectMeta{Name: testRunName, Namespace: testRunNS, UID: testRunUID},
		Spec: api.RunSpec{
			TeamRef:     api.ObjectRef{Name: testTeamName},
			ProjectRef:  api.ObjectRef{Name: testProject},
			WorkItemRef: testRunUID,
		},
		Status: api.RunStatus{Phase: phase},
	}
}

func teamFixture() *api.Team {
	return &api.Team{
		ObjectMeta: metav1.ObjectMeta{Name: testTeamName, Namespace: testRunNS},
		Status:     api.TeamStatus{Namespace: testSandbox},
	}
}

func newReconciler(t *testing.T, cfg exportjob.Config, store runsource.AteSnapshotStore, objs ...client.Object) (*Reconciler, client.Client) {
	t.Helper()
	c := fake.NewClientBuilder().
		WithScheme(testScheme(t)).
		WithStatusSubresource(&api.Run{}).
		WithObjects(objs...).
		Build()
	return &Reconciler{Client: c, Store: store, Config: cfg}, c
}

func reconcileRun(t *testing.T, r *Reconciler) {
	t.Helper()
	if _, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: testRunNS, Name: testRunName},
	}); err != nil {
		t.Fatalf("Reconcile err = %v, want nil", err)
	}
}

func exportJobExists(t *testing.T, c client.Client) bool {
	t.Helper()
	var j batchv1.Job
	err := c.Get(context.Background(), types.NamespacedName{
		Namespace: testSandbox, Name: exportjob.JobName(testRunUID),
	}, &j)
	if err == nil {
		return true
	}
	if apierrors.IsNotFound(err) {
		return false
	}
	t.Fatalf("get export job: %v", err)
	return false
}

func enabledConfig() exportjob.Config {
	return exportjob.Config{
		Enabled:        true,
		ExportImage:    "ghcr.io/k8squad/snapshot-export:v1",
		RustfsEndpoint: "http://rustfs:9000",
		S3SecretName:   "ate-snapshots-s3",
	}
}

func presentStore() fakeStore {
	return fakeStore{rows: map[string]runsource.AteSnapshotRef{
		testRunUID: {Atespace: "space-a", TagID: "tag-9"},
	}}
}

// TestReconcile_FlagOff_NoOp proves the reconciler is inert when the feature flag is off, even for a
// succeeded Run that has an ate-snapshot pointer — no Job is created.
func TestReconcile_FlagOff_NoOp(t *testing.T) {
	cfg := enabledConfig()
	cfg.Enabled = false
	r, c := newReconciler(t, cfg, presentStore(), runFixture(api.RunPhaseSucceeded), teamFixture())
	reconcileRun(t, r)
	if exportJobExists(t, c) {
		t.Fatalf("flag off: an export Job was created, want none")
	}
}

// TestReconcile_NoAteSnapshot_NoOp proves the inhouse case (no ate-snapshot row) is a no-op: a
// succeeded Run with the flag on but no pointer launches no writer.
func TestReconcile_NoAteSnapshot_NoOp(t *testing.T) {
	r, c := newReconciler(t, enabledConfig(), fakeStore{}, runFixture(api.RunPhaseSucceeded), teamFixture())
	reconcileRun(t, r)
	if exportJobExists(t, c) {
		t.Fatalf("no ate-snapshot (inhouse): an export Job was created, want none")
	}
}

// TestReconcile_NonTerminal_NoOp proves a Run that has an ate-snapshot pointer but is NOT in the
// Succeeded phase is a no-op — the RWO PVC may still be held by the live agent pod.
func TestReconcile_NonTerminal_NoOp(t *testing.T) {
	r, c := newReconciler(t, enabledConfig(), presentStore(), runFixture(api.RunPhaseRunning), teamFixture())
	reconcileRun(t, r)
	if exportJobExists(t, c) {
		t.Fatalf("non-terminal Run: an export Job was created, want none")
	}
}

// TestReconcile_Succeeded_WithAteSnapshot_CreatesJob proves the agentsubstrate happy path: a succeeded
// Run with a present ate-snapshot pointer launches the writer Job into the Team's sandbox namespace,
// with the S3 coordinates templated in.
func TestReconcile_Succeeded_WithAteSnapshot_CreatesJob(t *testing.T) {
	r, c := newReconciler(t, enabledConfig(), presentStore(), runFixture(api.RunPhaseSucceeded), teamFixture())
	reconcileRun(t, r)

	var j batchv1.Job
	if err := c.Get(context.Background(), types.NamespacedName{
		Namespace: testSandbox, Name: exportjob.JobName(testRunUID),
	}, &j); err != nil {
		t.Fatalf("expected export Job in sandbox ns: %v", err)
	}
	if j.Namespace != testSandbox {
		t.Fatalf("Job namespace = %q, want %q", j.Namespace, testSandbox)
	}
	c0 := j.Spec.Template.Spec.Containers[0]
	if got := envOf(c0.Env, "KSQUAD_ATESPACE"); got != "space-a" {
		t.Fatalf("KSQUAD_ATESPACE = %q, want space-a", got)
	}
	if got := envOf(c0.Env, "KSQUAD_SNAPSHOT_TAG"); got != "tag-9" {
		t.Fatalf("KSQUAD_SNAPSHOT_TAG = %q, want tag-9", got)
	}
	pvc := j.Spec.Template.Spec.Volumes[0].PersistentVolumeClaim
	if pvc == nil || pvc.ClaimName != "workspace-project-"+testProject {
		t.Fatalf("PVC claim = %+v, want workspace-project-%s", pvc, testProject)
	}
}

// TestReconcile_Idempotent proves a second Reconcile does not error or relaunch when the writer Job
// already exists (the absorbing terminal Run re-enqueues on resync).
func TestReconcile_Idempotent(t *testing.T) {
	r, c := newReconciler(t, enabledConfig(), presentStore(), runFixture(api.RunPhaseSucceeded), teamFixture())
	reconcileRun(t, r)
	if !exportJobExists(t, c) {
		t.Fatalf("first pass did not create the Job")
	}
	// Second pass must be a clean no-op (Get finds the existing Job; no AlreadyExists error surfaces).
	reconcileRun(t, r)

	var jobs batchv1.JobList
	if err := c.List(context.Background(), &jobs); err != nil {
		t.Fatalf("list jobs: %v", err)
	}
	if len(jobs.Items) != 1 {
		t.Fatalf("job count = %d, want exactly 1 (idempotent)", len(jobs.Items))
	}
}

func envOf(env []corev1.EnvVar, name string) string {
	for _, e := range env {
		if e.Name == name {
			return e.Value
		}
	}
	return ""
}
