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

// Package finalizeexport is the control-plane orchestration for the snapshot→PVC finalize-export
// bridge (ISI-8621, ISI-8596 Option A). On an agentsubstrate (vanilla substrate) Run reaching terminal
// success, the finalized workspace tree lives in the external ate-snapshots RustFS S3 bucket, not on
// the per-Project PVC. This reconciler watches Run CRs and, for a succeeded Run that has an
// ate-snapshot pointer, launches a short-lived writer Job (internal/buildbrowser/exportjob) that copies
// that snapshot onto the Project PVC so the File Explorer reader can serve it.
//
// Backend gate by ROW PRESENCE (ADR-0037). There is no inhouse/agentsubstrate enum, and none is
// invented. The reconciler reads a coord.artifact kind='ate-snapshot' row (runsource.AteSnapshotStore):
//   - found=false → the inhouse case → no-op (inhouse runs already write the PVC directly).
//   - found=true  → the agentsubstrate case → ensure the writer Job exists.
//
// S3-free control plane (hard constraint). This package carries NO S3 SDK. All object-storage access
// lives inside the config-supplied export image; the control plane only reads two strings (atespace,
// tagId) out of Postgres and templates them into a Job.
//
// Safety invariants:
//   - TERMINAL-ONLY. It acts only when the Run CR is in the absorbing Succeeded phase. The Project PVC
//     is RWO; the terminal phase means the agent pod released its read-write claim, so the writer Job
//     can mount it RW without a Multi-Attach wedge. Non-terminal and Failed/Cancelled Runs are no-ops.
//   - IDEMPOTENT. The Job name is deterministic (exportjob.JobName); a Get-before-create skips a
//     relaunch when the Job already exists (still running, or already succeeded/finished).
//   - FLAG-GATED. With Config.Enabled false (the default) every Reconcile is an immediate no-op, so the
//     lane ships dark and is inert until ops turn it on.
package finalizeexport

import (
	"context"
	"fmt"

	batchv1 "k8s.io/api/batch/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	api "github.com/K8squad/K8squad/api/v1alpha1"
	"github.com/K8squad/K8squad/internal/buildbrowser/exportjob"
	"github.com/K8squad/K8squad/internal/runsource"
	teamctrl "github.com/K8squad/K8squad/pkg/controller/team"
	"github.com/K8squad/K8squad/pkg/workspace"
)

// +kubebuilder:rbac:groups=ksquad.io,resources=runs,verbs=get;list;watch
// +kubebuilder:rbac:groups=ksquad.io,resources=teams,verbs=get;list;watch
// +kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;list;watch;create

// Reconciler launches the finalize-export writer Job for an agentsubstrate Run that reached terminal
// success. It is leader-gated and registered by cmd/operator.
type Reconciler struct {
	client.Client
	// Store reads the ate-snapshot pointer (runsource.PostgresAteSnapshotStore in production). It is
	// the sole backend gate: a nil store makes the reconciler a no-op (fail safe), never a panic.
	Store runsource.AteSnapshotStore
	// Config is the host-supplied finalize-export tunable surface + feature flag.
	Config exportjob.Config
}

// SetupWithManager registers the controller on the Run primary and the writer Jobs it creates.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.Client == nil {
		r.Client = mgr.GetClient()
	}
	return ctrl.NewControllerManagedBy(mgr).
		Named("finalizeexport").
		For(&api.Run{}).
		Owns(&batchv1.Job{}).
		Complete(r)
}

// Reconcile ensures the finalize-export writer Job for a succeeded agentsubstrate Run. It is inert
// unless the feature flag is on; a no-ate-snapshot Run (inhouse) is a no-op; a succeeded Run with an
// ate-snapshot pointer gets an idempotent writer Job launched into the Team's sandbox namespace.
func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	// Flag gate FIRST: the whole reconciler is inert until ops opt in. A disabled store is likewise a
	// fail-safe no-op rather than a nil-deref.
	if !r.Config.Enabled || r.Store == nil {
		return ctrl.Result{}, nil
	}

	logger := log.FromContext(ctx)

	var runObj api.Run
	if err := r.Get(ctx, req.NamespacedName, &runObj); err != nil {
		// A deleted Run has nothing to finalize; not-found is success.
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	// TERMINAL-ONLY: act only on the absorbing Succeeded phase (the agent pod has released the RWO
	// claim). Every other phase — non-terminal, Failed, Cancelled — is a no-op.
	if runObj.Status.Phase != api.RunPhaseSucceeded {
		return ctrl.Result{}, nil
	}

	// The coord run_id is the Run CR's object UID (pkg/controller/run assembly.go keys every durable
	// row on string(run.UID)).
	runID := string(runObj.UID)

	// Backend gate: presence of the ate-snapshot pointer. Absent ⇒ inhouse ⇒ no-op.
	ref, found, err := r.Store.AteSnapshotByRun(ctx, runID)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("finalizeexport: read ate-snapshot for run %s: %w", runID, err)
	}
	if !found {
		// Inhouse Run (no ate-snapshot row): the PVC already carries the tree; nothing to materialize.
		return ctrl.Result{}, nil
	}

	// Resolve the Team's sandbox namespace (where the per-Project PVC lives — PVC mounts are
	// namespace-scoped) and the Project PVC name.
	sandboxNS, err := r.teamSandboxNamespace(ctx, &runObj)
	if err != nil {
		return ctrl.Result{}, err
	}
	spec := exportjob.Spec{
		RunID:          runID,
		ProjectPVCName: workspace.ProjectPVCName(runObj.Spec.ProjectRef.Name),
		Atespace:       ref.Atespace,
		TagID:          ref.TagID,
		Namespace:      sandboxNS,
		// The squad's shared agent ServiceAccount — the same identity the Run's agent ran under, never
		// broader (mirrors the File Explorer reader pod, internal/apiserver/readerspec.go).
		ExportSAName: teamctrl.AgentServiceAccount,
	}
	if err := spec.Validate(); err != nil {
		// A coord record that cannot form a valid Spec (a malformed ate-snapshot row, missing PVC/SA)
		// is a data problem, not a client problem — surface it, never launch a half-specified writer.
		return ctrl.Result{}, fmt.Errorf("finalizeexport: run %s yields invalid export spec: %w", runID, err)
	}

	// IDEMPOTENT: skip relaunch when the deterministically-named Job already exists (running, or
	// already finished). The absorbing terminal Run keeps re-enqueuing on resync, so this Get is the
	// guard against a second writer.
	jobName := exportjob.JobName(runID)
	var existing batchv1.Job
	switch err := r.Get(ctx, types.NamespacedName{Namespace: sandboxNS, Name: jobName}, &existing); {
	case err == nil:
		return ctrl.Result{}, nil // already launched
	case !apierrors.IsNotFound(err):
		return ctrl.Result{}, fmt.Errorf("finalizeexport: check export job %s/%s: %w", sandboxNS, jobName, err)
	}

	job := exportjob.BuildJob(spec, r.Config)
	if err := r.Create(ctx, job); err != nil {
		if apierrors.IsAlreadyExists(err) {
			return ctrl.Result{}, nil // raced a sibling create; the deterministic name made it safe
		}
		return ctrl.Result{}, fmt.Errorf("finalizeexport: create export job %s/%s: %w", sandboxNS, jobName, err)
	}
	logger.Info("finalize-export writer job launched", "run", runID, "namespace", sandboxNS, "job", jobName)
	return ctrl.Result{}, nil
}

// teamSandboxNamespace resolves the Run's owning Team CR and returns its status.namespace — the
// sandbox namespace where the per-Project PVC lives. The TeamRef carries only the Team NAME; its
// namespace falls back to the Run's own namespace, mirroring the cross-namespace convention the Run
// assembler uses (pkg/controller/run assembly.go teamTenancyUID). A Team whose namespace is not yet
// provisioned is a transient error so the reconciler requeues rather than launching a nowhere-bound Job.
func (r *Reconciler) teamSandboxNamespace(ctx context.Context, runObj *api.Run) (string, error) {
	ns := runObj.Spec.TeamRef.Namespace
	if ns == "" {
		ns = runObj.Namespace
	}
	var team api.Team
	if err := r.Get(ctx, types.NamespacedName{Namespace: ns, Name: runObj.Spec.TeamRef.Name}, &team); err != nil {
		return "", fmt.Errorf("finalizeexport: resolve team %s/%s: %w", ns, runObj.Spec.TeamRef.Name, err)
	}
	if team.Status.Namespace == "" {
		return "", fmt.Errorf("finalizeexport: team %s/%s has no sandbox namespace yet", ns, runObj.Spec.TeamRef.Name)
	}
	return team.Status.Namespace, nil
}

// ensure the reconciler satisfies the controller-runtime Reconciler contract.
var _ reconcile.Reconciler = (*Reconciler)(nil)
