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

package goldenpath

import (
	"context"
	"fmt"
	"sort"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/K8squad/K8squad/api/v1alpha1"
	"github.com/K8squad/K8squad/internal/memory"
)

// writeKey identifies one WriteGoldenPath call for assertion.
type writeKey struct {
	team, project, ruleID, text string
	enabled                     bool
}

// supersedeCall records one SupersedeGoldenPathRules call and the keep-set it was handed.
type supersedeCall struct {
	team, project string
	keep          []string
}

// fakeProjector fakes BOTH memory seams the reconciler binds: it echoes the deterministic record id back
// (so the keep-set the reconciler collects mirrors production), records every write and supersede, and
// can be told to fail a specific rule's write to exercise the best-effort path.
type fakeProjector struct {
	writes     []writeKey
	supersedes []supersedeCall
	failRule   string
}

func (f *fakeProjector) WriteGoldenPath(_ context.Context, scope memory.GoldenPathScope, ruleID, text string, enabled bool) (memory.Record, error) {
	f.writes = append(f.writes, writeKey{scope.TeamID, scope.ProjectID, ruleID, text, enabled})
	if ruleID == f.failRule {
		return memory.Record{}, fmt.Errorf("boom")
	}
	// Echo the real deterministic id — the keep-id the reconciler feeds supersede.
	return memory.Record{ID: memory.GoldenPathRecordID(scope.TeamID, scope.ProjectID, ruleID, text, enabled)}, nil
}

func (f *fakeProjector) SupersedeGoldenPathRules(_ context.Context, squadID, projectID string, keepIDs []string) (int64, error) {
	f.supersedes = append(f.supersedes, supersedeCall{squadID, projectID, append([]string(nil), keepIDs...)})
	return 0, nil
}

func newScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := api.AddToScheme(s); err != nil {
		t.Fatalf("add api scheme: %v", err)
	}
	return s
}

func rule(id, text string, enabled bool) api.GoldenPathRule {
	return api.GoldenPathRule{ID: id, Text: text, Enabled: enabled}
}

func newProject(name, owner string, rules ...api.GoldenPathRule) *api.Project {
	return &api.Project{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "squad-a", UID: types.UID("uid-" + name)},
		Spec: api.ProjectSpec{
			Repo:       api.RepoSpec{URL: "https://github.com/acme/widget"},
			OwnedBy:    api.PrincipalRef(owner),
			GoldenPath: rules,
		},
	}
}

func newTeam(name string, projects ...string) *api.Team {
	team := &api.Team{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "squad-a", UID: types.UID("uid-" + name)}}
	for _, p := range projects {
		team.Spec.Projects = append(team.Spec.Projects, api.ObjectRef{Name: p})
	}
	return team
}

func newReconciler(t *testing.T, proj *fakeProjector, objs ...client.Object) *Reconciler {
	t.Helper()
	cl := fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(objs...).Build()
	return NewReconciler(cl, proj, proj)
}

func doReconcile(t *testing.T, r *Reconciler, name string) error {
	t.Helper()
	_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "squad-a", Name: name}})
	return err
}

// TestProjectsEnabledRulesIntoConsumingTeam is the core WS-B2 acceptance (ISI-8438): a human-saved
// ruleset projects each ENABLED rule into the consuming team's (team UID, project UID) scope, carrying
// the owner principal, and then supersedes that scope to exactly the written rules' ids.
func TestProjectsEnabledRulesIntoConsumingTeam(t *testing.T) {
	proj := &fakeProjector{}
	r := newReconciler(t, proj,
		newProject("widget", "alice@corp", rule("r1", "deploy via Harbor", true), rule("r2", "no secrets in logs", true)),
		newTeam("alpha", "widget"))

	if err := doReconcile(t, r, "widget"); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	if len(proj.writes) != 2 {
		t.Fatalf("writes = %d, want 2 (both enabled rules)", len(proj.writes))
	}
	for _, w := range proj.writes {
		if w.team != "uid-alpha" || w.project != "uid-widget" {
			t.Fatalf("write scoped to (%s,%s), want (uid-alpha,uid-widget)", w.team, w.project)
		}
	}
	if len(proj.supersedes) != 1 {
		t.Fatalf("supersedes = %d, want 1", len(proj.supersedes))
	}
	sc := proj.supersedes[0]
	if sc.team != "uid-alpha" || sc.project != "uid-widget" {
		t.Fatalf("supersede scope (%s,%s), want (uid-alpha,uid-widget)", sc.team, sc.project)
	}
	wantKeep := []string{
		memory.GoldenPathRecordID("uid-alpha", "uid-widget", "r1", "deploy via Harbor", true),
		memory.GoldenPathRecordID("uid-alpha", "uid-widget", "r2", "no secrets in logs", true),
	}
	assertSameSet(t, sc.keep, wantKeep)
}

// TestDisabledRuleRetiredFromTrustedTier is the "disable retains-but-retires" acceptance: a disabled
// rule is NOT written (so its id is absent from the keep-set), which retires it from the trusted tier
// while the CR still carries it. A fully-disabled/empty ruleset supersedes to an EMPTY keep-set (the
// clear-all that retires every live rule).
func TestDisabledRuleRetiredFromTrustedTier(t *testing.T) {
	proj := &fakeProjector{}
	r := newReconciler(t, proj,
		newProject("widget", "alice@corp", rule("r1", "deploy via Harbor", true), rule("r2", "disabled rule", false)),
		newTeam("alpha", "widget"))

	if err := doReconcile(t, r, "widget"); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if len(proj.writes) != 1 || proj.writes[0].ruleID != "r1" {
		t.Fatalf("writes = %+v, want only r1 (enabled)", proj.writes)
	}
	keep := proj.supersedes[0].keep
	if len(keep) != 1 {
		t.Fatalf("keep = %v, want exactly r1's id (r2 retired)", keep)
	}

	// Now disable r1 too → empty keep-set clears the whole scope.
	proj2 := &fakeProjector{}
	r2 := newReconciler(t, proj2,
		newProject("widget", "alice@corp", rule("r1", "deploy via Harbor", false)),
		newTeam("alpha", "widget"))
	if err := doReconcile(t, r2, "widget"); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if len(proj2.writes) != 0 {
		t.Fatalf("writes = %d, want 0 (all disabled)", len(proj2.writes))
	}
	if len(proj2.supersedes) != 1 || len(proj2.supersedes[0].keep) != 0 {
		t.Fatalf("supersede keep = %+v, want empty clear-all", proj2.supersedes)
	}
}

// TestFansOutToEveryConsumingTeam: a Project consumed by two teams projects the ruleset into BOTH teams'
// scopes independently (the record ids differ by team, so no PK collision) and supersedes each scope.
func TestFansOutToEveryConsumingTeam(t *testing.T) {
	proj := &fakeProjector{}
	r := newReconciler(t, proj,
		newProject("widget", "alice@corp", rule("r1", "deploy via Harbor", true)),
		newTeam("alpha", "widget"), newTeam("beta", "widget"))

	if err := doReconcile(t, r, "widget"); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	teams := map[string]bool{}
	for _, w := range proj.writes {
		teams[w.team] = true
	}
	if !teams["uid-alpha"] || !teams["uid-beta"] || len(teams) != 2 {
		t.Fatalf("fan-out teams = %v, want both uid-alpha and uid-beta", teams)
	}
	if len(proj.supersedes) != 2 {
		t.Fatalf("supersedes = %d, want 2 (one per team)", len(proj.supersedes))
	}
}

// TestNoConsumingTeamProjectsNothing: a Project no Team references has no recall scope, so nothing is
// written or superseded — not an error.
func TestNoConsumingTeamProjectsNothing(t *testing.T) {
	proj := &fakeProjector{}
	r := newReconciler(t, proj, newProject("widget", "alice@corp", rule("r1", "x", true)))
	if err := doReconcile(t, r, "widget"); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if len(proj.writes) != 0 || len(proj.supersedes) != 0 {
		t.Fatalf("writes=%d supersedes=%d, want 0/0 (no consumer)", len(proj.writes), len(proj.supersedes))
	}
}

// TestWriteErrorStillSupersedesAndRequeues is the best-effort path: a rule whose write fails still lets
// the OTHER rule write and the supersede run (so superseded rules are retired), but the reconcile
// returns an error so the whole scope requeues.
func TestWriteErrorStillSupersedesAndRequeues(t *testing.T) {
	proj := &fakeProjector{failRule: "r1"}
	r := newReconciler(t, proj,
		newProject("widget", "alice@corp", rule("r1", "x", true), rule("r2", "y", true)),
		newTeam("alpha", "widget"))

	err := doReconcile(t, r, "widget")
	if err == nil {
		t.Fatal("expected requeue error from the failed write")
	}
	if len(proj.supersedes) != 1 {
		t.Fatalf("supersede must still run; got %d", len(proj.supersedes))
	}
	// Only r2 wrote, so only its id is kept.
	keep := proj.supersedes[0].keep
	want := memory.GoldenPathRecordID("uid-alpha", "uid-widget", "r2", "y", true)
	if len(keep) != 1 || keep[0] != want {
		t.Fatalf("keep = %v, want only r2's id %q", keep, want)
	}
}

func assertSameSet(t *testing.T, got, want []string) {
	t.Helper()
	g := append([]string(nil), got...)
	w := append([]string(nil), want...)
	sort.Strings(g)
	sort.Strings(w)
	if len(g) != len(w) {
		t.Fatalf("set size %d != %d (got %v want %v)", len(g), len(w), got, want)
	}
	for i := range g {
		if g[i] != w[i] {
			t.Fatalf("set mismatch: got %v want %v", got, want)
		}
	}
}
