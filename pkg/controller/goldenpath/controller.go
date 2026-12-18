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

// Package goldenpath is the WS-B2 control-plane projection (ISI-8438, parent
// ISI-8434 / epic ISI-8427): it projects a Project's owner-authored golden-path
// ruleset (spec.goldenPath) into TRUSTED MemKeys golden_path facts in the memory
// store, so WS-C (ISI-8435) can inject them as the trusted recall tier.
//
// Trust-follows-provenance (ADR-0005): a golden_path fact's authority comes from
// its WRITE PATH, never a claim in its body. This reconciler is one of exactly two
// load-bearing halves of that model — it is the ONLY writer of the kind (via the
// control-plane-only memory.WriteService.WriteGoldenPath, unreachable from the
// agent tool surface), and the memory write tool rejects kind "golden_path" by
// construction (the agent write-fence, ISI-8434). Scope (team, project) is derived
// SERVER-SIDE here from the Project CR and the consuming Team CRs — NEVER from a
// client — exactly as the §13 BFF derives an agent's tenancy from auth.
//
// Fan-out (the projectpvc posture): a Project is consumed by every Team whose
// spec.projects references it, and recall is scoped to the Run's own Team UID +
// Project UID (pkg/contextasm). So the ruleset is projected into EACH consuming
// team's (squad_id, project_id) scope — one golden_path record per enabled rule per
// consuming team — which is exactly the scope WS-C's recall queries.
//
// Supersession (the republish-retire pattern): each enabled rule is an idempotent
// GoldenPathRecordID write (an unchanged re-reconcile is an ON CONFLICT no-op);
// after the writes the SupersedeGoldenPathRules companion soft-retracts every OTHER
// live golden_path record for the (squad, project) scope, collapsing edit / disable
// / remove through one pass. A disabled rule is simply not projected (retained in
// the CR, retired from the trusted tier); an empty/absent ruleset retires the lot.
//
// Best-effort, fail-open: a memory store that would not open leaves this reconciler
// unregistered (the operator logs recall-disabled), and a transient write/supersede
// error requeues — a projection hiccup never wedges the Project or the operator.
package goldenpath

import (
	"context"
	"fmt"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	api "github.com/K8squad/K8squad/api/v1alpha1"
	"github.com/K8squad/K8squad/internal/memory"
)

// RuleWriter is the control-plane-only golden-path write seam (satisfied by
// *memory.WriteService). It is the SOLE writer of the golden_path kind — the agent
// memory_write tool rejects it — so this interface, not the agent tool surface, is
// the trusted projection path.
type RuleWriter interface {
	WriteGoldenPath(ctx context.Context, scope memory.GoldenPathScope, ruleID, text string, enabled bool) (memory.Record, error)
}

// RuleSuperseder is the republish-retire companion (satisfied by
// *memory.PgVectorStore). After the current enabled ruleset is written it
// soft-retracts the (squad, project) scope's other live golden_path records so the
// trusted tier surfaces exactly the current ruleset.
type RuleSuperseder interface {
	SupersedeGoldenPathRules(ctx context.Context, squadID, projectID string, keepIDs []string) (int64, error)
}

// Reconciler projects every Project's spec.goldenPath ruleset into the consuming
// teams' trusted golden_path facts whenever the ruleset (or a team's project
// membership) changes.
type Reconciler struct {
	client.Client

	writer     RuleWriter
	superseder RuleSuperseder
}

// NewReconciler constructs the reconciler over the manager's client and the memory
// write/supersede seams. Both seams are required; the operator only registers this
// reconciler when the memory store opened (so neither is ever nil in production).
func NewReconciler(kubeClient client.Client, writer RuleWriter, superseder RuleSuperseder) *Reconciler {
	return &Reconciler{Client: kubeClient, writer: writer, superseder: superseder}
}

//+kubebuilder:rbac:groups=ksquad.io,resources=projects,verbs=get;list;watch
//+kubebuilder:rbac:groups=ksquad.io,resources=teams,verbs=get;list;watch

// Reconcile projects the Project's current golden-path ruleset into every consuming
// team's trusted facts. A missing/deleting Project is a no-op (rule rows are
// team-scoped and retired by a subsequent ruleset change or team reap — project
// deletion cleanup is a documented follow-up). A Project consumed by no team
// projects nothing (there is no scope to recall it against). Writes and the
// supersede are per consuming team; a transient failure requeues without wedging the
// others.
func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)
	project := &api.Project{}
	if err := r.Get(ctx, req.NamespacedName, project); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !project.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}

	projectID := string(project.UID)
	if projectID == "" {
		// A Project not yet admitted carries no UID — the recall scope key. Requeue
		// implicitly on the next generation/UID-bearing event rather than project
		// into an unqueryable scope.
		return ctrl.Result{}, nil
	}
	principal := string(project.Spec.OwnedBy)

	teamUIDs, err := r.consumingTeamUIDs(ctx, project)
	if err != nil {
		return ctrl.Result{}, err
	}
	if len(teamUIDs) == 0 {
		// No consuming team (or none admitted yet) — nothing to recall these rules
		// against. A Team watch requeues this Project when membership resolves.
		return ctrl.Result{}, nil
	}

	var firstErr error
	for _, teamUID := range teamUIDs {
		if err := r.projectInto(ctx, teamUID, projectID, principal, project.Spec.GoldenPath); err != nil {
			logger.Error(err, "golden-path projection failed for team scope (best-effort, will requeue)", "project", project.Name, "teamUID", teamUID)
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	return ctrl.Result{}, firstErr
}

// projectInto writes the current ENABLED ruleset into one team's (squad, project)
// scope and then supersedes that scope's other live records to the keep-set. A
// disabled rule is deliberately not written — it is retained in the CR but retired
// from the trusted tier by the supersede. Returns the first write error (so the
// whole scope requeues) but still attempts the supersede for the rules that DID
// write, so a partial projection never leaves a stale rule live indefinitely.
func (r *Reconciler) projectInto(ctx context.Context, teamUID, projectID, principal string, rules []api.GoldenPathRule) error {
	logger := log.FromContext(ctx)
	scope := memory.GoldenPathScope{TeamID: teamUID, ProjectID: projectID, Principal: principal}
	keepIDs := make([]string, 0, len(rules))
	var writeErr error
	for i := range rules {
		rule := rules[i]
		if !rule.Enabled {
			continue // retained in the CR, retired from the trusted tier by the supersede below
		}
		rec, err := r.writer.WriteGoldenPath(ctx, scope, rule.ID, rule.Text, rule.Enabled)
		if err != nil {
			// Record the first error to requeue, but keep going: the supersede must run
			// over whatever DID write so superseded rules are still retired.
			if writeErr == nil {
				writeErr = fmt.Errorf("write golden-path rule %q: %w", rule.ID, err)
			}
			continue
		}
		keepIDs = append(keepIDs, rec.ID)
	}
	n, err := r.superseder.SupersedeGoldenPathRules(ctx, teamUID, projectID, keepIDs)
	if err != nil {
		if writeErr != nil {
			return writeErr
		}
		return fmt.Errorf("supersede golden-path rules: %w", err)
	}
	if n > 0 {
		logger.Info("retired superseded golden-path rules", "teamUID", teamUID, "projectID", projectID, "retired", n, "kept", len(keepIDs))
	}
	return writeErr
}

// consumingTeamUIDs resolves the UIDs of every Team whose spec.projects references
// the Project (ObjectRef semantics: empty namespace = the Team's own namespace),
// mirroring projectpvc.consumingNamespaces but keying on team.UID — the squad_id
// recall scopes on. Teams not yet carrying a UID (never admitted) are skipped. The
// result is deduplicated.
func (r *Reconciler) consumingTeamUIDs(ctx context.Context, project *api.Project) ([]string, error) {
	var teams api.TeamList
	if err := r.List(ctx, &teams); err != nil {
		return nil, fmt.Errorf("goldenpath: list teams: %w", err)
	}
	seen := make(map[string]struct{})
	out := make([]string, 0, 1)
	for i := range teams.Items {
		team := &teams.Items[i]
		if !teamReferencesProject(team, project) {
			continue
		}
		uid := string(team.UID)
		if uid == "" {
			continue
		}
		if _, dup := seen[uid]; dup {
			continue
		}
		seen[uid] = struct{}{}
		out = append(out, uid)
	}
	return out, nil
}

// teamReferencesProject reports whether team.spec.projects names the Project
// (ObjectRef semantics — empty ref namespace = the Team's own namespace).
func teamReferencesProject(team *api.Team, project *api.Project) bool {
	for _, ref := range team.Spec.Projects {
		ns := ref.Namespace
		if ns == "" {
			ns = team.Namespace
		}
		if ns == project.Namespace && ref.Name == project.Name {
			return true
		}
	}
	return false
}

// SetupWithManager registers the reconciler. The name differs from the other
// Project reconcilers (project-pvc / reposync's "project") — controller-runtime
// rejects duplicate names. A generation-change predicate on Project keeps status
// writes (reposync / projectpvc) from hot-looping the projection; Team events
// requeue every Project a Team consumes on membership (generation) changes.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.Client == nil {
		r.Client = mgr.GetClient()
	}
	return ctrl.NewControllerManagedBy(mgr).
		Named("golden-path").
		For(&api.Project{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&api.Team{}, handler.EnqueueRequestsFromMapFunc(r.projectsForTeam), builder.WithPredicates(predicate.Funcs{
			UpdateFunc: func(e event.UpdateEvent) bool {
				oldTeam, oldOK := e.ObjectOld.(*api.Team)
				newTeam, newOK := e.ObjectNew.(*api.Team)
				if !oldOK || !newOK {
					return true
				}
				// Membership changes ride generation; a UID only appears at admission
				// (also a generation=1 create event), so generation covers both.
				return oldTeam.Generation != newTeam.Generation
			},
		})).
		Complete(r)
}

// projectsForTeam maps a Team event onto the Projects it consumes (spec.projects;
// ObjectRef semantics — empty namespace = the Team's own namespace).
func (r *Reconciler) projectsForTeam(_ context.Context, obj client.Object) []reconcile.Request {
	team, ok := obj.(*api.Team)
	if !ok {
		return nil
	}
	reqs := make([]reconcile.Request, 0, len(team.Spec.Projects))
	for _, ref := range team.Spec.Projects {
		ns := ref.Namespace
		if ns == "" {
			ns = team.Namespace
		}
		reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKey{Namespace: ns, Name: ref.Name}})
	}
	return reqs
}
