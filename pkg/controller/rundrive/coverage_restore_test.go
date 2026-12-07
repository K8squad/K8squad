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

// ISI-8223: restore the pkg/controller/rundrive coverage floor (70.56% ->
// >= 72%) that recent main merges dropped below the L5 per-package covgate
// ratchet without matching tests. These tests exercise the seams the
// heartbeat sweep and the WS-C process engine lean on — the LiveRuns
// existence/liveness/slot-wait predicates and the ProcessPlanResolver
// fail-closed resolution chain — through the fake client and sqlmock.
// No production code is touched; the baseline is NOT regenerated.

package rundrive

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/K8squad/K8squad/api/v1alpha1"
	"github.com/K8squad/K8squad/pkg/coord"
	"github.com/K8squad/K8squad/pkg/sandbox"
)

// boomReader fails every Get/List: the LiveRuns predicates must surface the
// error (fail SAFE — never a silent verdict on a maybe).
type boomReader struct{ err error }

func (b boomReader) Get(context.Context, client.ObjectKey, client.Object, ...client.GetOption) error {
	return b.err
}

func (b boomReader) List(context.Context, client.ObjectList, ...client.ListOption) error {
	return b.err
}

// ---- LiveRuns.RunExists (ISI-5184) ----

// RunExists is UID-exact: a recreated Run with the same name is a different
// run, a malformed runID is an orphan by definition, and a list error
// surfaces instead of a silent verdict.
func TestLiveRunsRunExists(t *testing.T) {
	live := &api.Run{}
	live.Name = "r-live"
	live.Namespace = "ns"
	live.UID = "uid-live"
	other := &api.Run{}
	other.Name = "r-other"
	other.Namespace = "ns"
	other.UID = "uid-other"

	cl := fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(live, other).Build()
	lr := &LiveRuns{Reader: cl}

	cases := []struct {
		name string
		uid  string
		want bool
	}{
		{"run exists", "uid-live", true},
		{"another uid exists", "uid-other", true},
		{"missing uid", "uid-missing", false},
		{"empty uid is an orphan", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := lr.RunExists(context.Background(), tc.uid)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("RunExists(%q) = %v, want %v", tc.uid, got, tc.want)
			}
		})
	}

	var nilLR *LiveRuns
	if got, err := nilLR.RunExists(context.Background(), "uid-live"); got || err != nil {
		t.Fatalf("nil LiveRuns fails closed: got (%v, %v), want (false, nil)", got, err)
	}
	if got, err := (&LiveRuns{}).RunExists(context.Background(), "uid-live"); got || err != nil {
		t.Fatalf("nil Reader fails closed: got (%v, %v), want (false, nil)", got, err)
	}
	if _, err := (&LiveRuns{Reader: boomReader{err: errors.New("apiserver stall")}}).RunExists(context.Background(), "uid-live"); err == nil {
		t.Fatalf("a list error must surface, never a silent verdict")
	}
}

// ---- LiveRuns.HasRunningSandbox (ISI-7788 holder-side bar) ----

// ratchetPod builds a sandbox pod stamped for a Run UID. Only a Running pod
// proves the holder is dispatching: Pending is booting, terminal phases are
// gone — past the bring-up grace neither may park a BYO endpoint slot.
func ratchetPod(name, uid string, phase corev1.PodPhase) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "ns",
			Labels:    map[string]string{sandbox.LabelRun: uid},
		},
		Status: corev1.PodStatus{Phase: phase},
	}
}

func ratchetPodClient(t *testing.T, pods ...*corev1.Pod) client.Client {
	t.Helper()
	s := runtime.NewScheme()
	if err := corev1.AddToScheme(s); err != nil {
		t.Fatalf("corev1 scheme: %v", err)
	}
	objs := make([]client.Object, len(pods))
	for i := range pods {
		objs[i] = pods[i]
	}
	return fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).Build()
}

func TestLiveRunsHasRunningSandbox(t *testing.T) {
	lr := &LiveRuns{Reader: ratchetPodClient(t,
		ratchetPod("p-running", "uid-running", corev1.PodRunning),
		ratchetPod("p-pending", "uid-pending", corev1.PodPending),
		ratchetPod("p-succeeded", "uid-succeeded", corev1.PodSucceeded),
		ratchetPod("p-failed", "uid-failed", corev1.PodFailed),
	)}

	cases := []struct {
		name string
		uid  string
		want bool
	}{
		{"running pod proves dispatch", "uid-running", true},
		{"pending pod is still booting", "uid-pending", false},
		{"succeeded pod is gone", "uid-succeeded", false},
		{"failed pod is gone", "uid-failed", false},
		{"no pod at all", "uid-missing", false},
		{"empty uid fails closed", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := lr.HasRunningSandbox(context.Background(), tc.uid)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("HasRunningSandbox(%q) = %v, want %v", tc.uid, got, tc.want)
			}
		})
	}

	var nilLR *LiveRuns
	if got, err := nilLR.HasRunningSandbox(context.Background(), "uid-running"); got || err != nil {
		t.Fatalf("nil LiveRuns fails closed: got (%v, %v), want (false, nil)", got, err)
	}
	if got, err := (&LiveRuns{}).HasRunningSandbox(context.Background(), "uid-running"); got || err != nil {
		t.Fatalf("nil Reader fails closed: got (%v, %v), want (false, nil)", got, err)
	}
	if _, err := (&LiveRuns{Reader: boomReader{err: errors.New("apiserver stall")}}).HasRunningSandbox(context.Background(), "uid-running"); err == nil {
		t.Fatalf("a list error must surface (never reclaim on a maybe)")
	}
}

// ---- LiveRuns.IsWaitingForAgentSlot (ISI-7499 C4) ----

// A run carrying a True WaitingForAgentSlot condition holds a real queue
// position behind its agent's single dispatch slot: it is waiting, not
// wedged, and must never be reaped as a pod-less zombie.
func TestLiveRunsIsWaitingForAgentSlot(t *testing.T) {
	waiter := &api.Run{}
	waiter.Name = "waiter"
	waiter.Namespace = "ns"
	waiter.UID = "uid-waiting"
	meta.SetStatusCondition(&waiter.Status.Conditions, metav1.Condition{
		Type:   ConditionAgentSlotWait,
		Status: metav1.ConditionTrue,
		Reason: "AgentBusy",
	})

	flipped := &api.Run{}
	flipped.Name = "flipped"
	flipped.Namespace = "ns"
	flipped.UID = "uid-flipped"
	meta.SetStatusCondition(&flipped.Status.Conditions, metav1.Condition{
		Type:   ConditionAgentSlotWait,
		Status: metav1.ConditionFalse,
		Reason: "AgentBusy",
	})

	running := &api.Run{}
	running.Name = "running"
	running.Namespace = "ns"
	running.UID = "uid-running"

	cl := fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(waiter, flipped, running).Build()
	lr := &LiveRuns{Reader: cl}

	cases := []struct {
		name string
		uid  string
		want bool
	}{
		{"waiting run is exempt", "uid-waiting", true},
		{"condition flipped false is not waiting", "uid-flipped", false},
		{"run without the condition", "uid-running", false},
		{"unknown uid fails closed", "uid-missing", false},
		{"empty uid fails closed", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := lr.IsWaitingForAgentSlot(context.Background(), tc.uid)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("IsWaitingForAgentSlot(%q) = %v, want %v", tc.uid, got, tc.want)
			}
		})
	}

	var nilLR *LiveRuns
	if got, err := nilLR.IsWaitingForAgentSlot(context.Background(), "uid-waiting"); got || err != nil {
		t.Fatalf("nil LiveRuns fails closed: got (%v, %v), want (false, nil)", got, err)
	}
	if got, err := (&LiveRuns{}).IsWaitingForAgentSlot(context.Background(), "uid-waiting"); got || err != nil {
		t.Fatalf("nil Reader fails closed: got (%v, %v), want (false, nil)", got, err)
	}
	if _, err := (&LiveRuns{Reader: boomReader{err: errors.New("apiserver stall")}}).IsWaitingForAgentSlot(context.Background(), "uid-waiting"); err == nil {
		t.Fatalf("a list error must surface (never reap on a maybe)")
	}
}

// ---- terminal-or-gone verdicts (ISI-5438 / ISI-7687) ----

func TestTerminalOrGoneVerdict(t *testing.T) {
	terminating := &api.Run{}
	terminating.Name = "t"
	terminating.DeletionTimestamp = &metav1.Time{Time: time.Now()}
	if !terminalOrGoneVerdict(terminating) {
		t.Fatalf("a Terminating CR counts as gone: a deleting Run can hold nothing")
	}
	for _, p := range []api.RunPhase{api.RunPhaseSucceeded, api.RunPhaseFailed, api.RunPhaseCancelled} {
		r := &api.Run{}
		r.Status = api.RunStatus{Phase: p}
		if !terminalOrGoneVerdict(r) {
			t.Fatalf("phase %s is terminal: its sandbox is leaked", p)
		}
	}
	for _, p := range []api.RunPhase{api.RunPhasePending, api.RunPhaseClaiming, api.RunPhaseRunning, api.RunPhasePaused, api.RunPhaseCanceling} {
		r := &api.Run{}
		r.Status = api.RunStatus{Phase: p}
		if terminalOrGoneVerdict(r) {
			t.Fatalf("phase %s is not terminal: keep", p)
		}
	}
}

func TestLiveRunsTerminalOrGone(t *testing.T) {
	succ := &api.Run{}
	succ.Name = "r-succ"
	succ.Namespace = "ns"
	succ.UID = "uid-succ"
	succ.Status = api.RunStatus{Phase: api.RunPhaseSucceeded}

	run := &api.Run{}
	run.Name = "r-run"
	run.Namespace = "ns"
	run.UID = "uid-run"
	run.Status = api.RunStatus{Phase: api.RunPhaseRunning}

	cl := fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(succ, run).Build()
	lr := &LiveRuns{Reader: cl}

	cases := []struct {
		name string
		uid  string
		want bool
	}{
		{"terminal run leaks its sandbox", "uid-succ", true},
		{"non-terminal run keeps it", "uid-run", false},
		{"deleted run means orphaned sandbox", "uid-missing", true},
		{"empty uid fails closed (keep)", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := lr.TerminalOrGone(context.Background(), tc.uid)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("TerminalOrGone(%q) = %v, want %v", tc.uid, got, tc.want)
			}
		})
	}

	var nilLR *LiveRuns
	if got, err := nilLR.TerminalOrGone(context.Background(), "uid-succ"); got || err != nil {
		t.Fatalf("nil LiveRuns fails closed: got (%v, %v), want (false, nil)", got, err)
	}
	if _, err := (&LiveRuns{Reader: boomReader{err: errors.New("apiserver stall")}}).TerminalOrGone(context.Background(), "uid-succ"); err == nil {
		t.Fatalf("a list error must surface")
	}
}

func TestLiveRunsTerminalOrGoneAll(t *testing.T) {
	succ := &api.Run{}
	succ.Name = "r-succ"
	succ.Namespace = "ns"
	succ.UID = "uid-succ"
	succ.Status = api.RunStatus{Phase: api.RunPhaseSucceeded}

	run := &api.Run{}
	run.Name = "r-run"
	run.Namespace = "ns"
	run.UID = "uid-run"
	run.Status = api.RunStatus{Phase: api.RunPhaseRunning}

	canceling := &api.Run{}
	canceling.Name = "r-canceling"
	canceling.Namespace = "ns"
	canceling.UID = "uid-canceling"
	canceling.Status = api.RunStatus{Phase: api.RunPhaseCanceling}

	cl := fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(succ, run, canceling).Build()
	lr := &LiveRuns{Reader: cl}

	got, err := lr.TerminalOrGoneAll(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("verdict map covers every listed Run: len=%d, want 3", len(got))
	}
	if !got["uid-succ"] {
		t.Fatalf("a Succeeded run must verdict gone")
	}
	if got["uid-run"] {
		t.Fatalf("a Running run must verdict kept")
	}
	if got["uid-canceling"] {
		t.Fatalf("a Canceling run is transitional, not terminal: keep")
	}

	var nilLR *LiveRuns
	if m, err := nilLR.TerminalOrGoneAll(context.Background()); m != nil || err != nil {
		t.Fatalf("nil LiveRuns returns (nil, nil), got (%v, %v)", m, err)
	}
	if _, err := (&LiveRuns{Reader: boomReader{err: errors.New("apiserver stall")}}).TerminalOrGoneAll(context.Background()); err == nil {
		t.Fatalf("a list error must surface")
	}
}

// ---- WS-C ProcessPlanResolver (ISI-7957) ----

// procFixtures builds the full happy-path world: a Team with a seated
// manager + worker, the manager's Role carrying a one-stage Process whose
// stage Role resolves to the worker.
func procFixtures() (*api.Team, *api.Agent, *api.Agent, *api.Role) {
	team := &api.Team{
		ObjectMeta: metav1.ObjectMeta{Name: "team-1", Namespace: "root", UID: "uid-team"},
		Spec:       api.TeamSpec{Agents: []api.ObjectRef{{Name: "mgr-a"}, {Name: "worker-b"}}},
		Status:     api.TeamStatus{Namespace: "ns-squad"},
	}
	mgr := &api.Agent{
		ObjectMeta: metav1.ObjectMeta{Name: "mgr-a", Namespace: "ns-squad"},
		Spec:       api.AgentSpec{RoleRef: api.ObjectRef{Name: "manager"}},
	}
	worker := &api.Agent{
		ObjectMeta: metav1.ObjectMeta{Name: "worker-b", Namespace: "ns-squad"},
		Spec:       api.AgentSpec{RoleRef: api.ObjectRef{Name: "worker"}},
	}
	role := &api.Role{
		ObjectMeta: metav1.ObjectMeta{Name: "manager", Namespace: "ns-squad"},
		Spec: api.RoleSpec{Process: []api.ProcessStage{
			{Stage: "review", RoleRef: api.ObjectRef{Name: "worker"}},
		}},
	}
	return team, mgr, worker, role
}

func procWakeRows(t *testing.T, mock sqlmock.Sqlmock, parent, requested, addressed interface{}) {
	t.Helper()
	mock.ExpectQuery("coord\\.work_item w").WillReturnRows(
		sqlmock.NewRows([]string{"parent_id", "requested_agent", "manager"}).AddRow(parent, requested, addressed),
	)
}

func procTeamRows(t *testing.T, mock sqlmock.Sqlmock, teamID interface{}) {
	t.Helper()
	mock.ExpectQuery("coord\\.work_item WHERE id").WillReturnRows(
		sqlmock.NewRows([]string{"team_id"}).AddRow(teamID),
	)
}

func TestNewProcessPlanResolverHappyPath(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	defer func() { _ = db.Close() }()

	procWakeRows(t, mock, "parent-1", "mgr-a", "mgr-a") // a WS-B hand-off wake addressed to mgr-a
	procTeamRows(t, mock, "uid-team")

	team, mgr, worker, role := procFixtures()
	cl := fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(team, mgr, worker, role).Build()

	res := NewProcessPlanResolver(db, cl)
	plan := res(context.Background(), "item-1", "run-1")
	if plan == nil {
		t.Fatalf("a fully-resolved hand-off wake must produce a plan")
	}
	if plan.Manager != "mgr-a" {
		t.Fatalf("plan.Manager = %q, want mgr-a", plan.Manager)
	}
	if len(plan.Stages) != 1 || plan.Stages[0].Stage != "review" || plan.Stages[0].Agent != "worker-b" {
		t.Fatalf("plan.Stages = %+v, want one review stage owned by worker-b", plan.Stages)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sql expectations: %v", err)
	}
}

// Every unresolvable fact disarms the engine for that settle: a missing
// dispatch is recoverable, a wrong one is not.
func TestNewProcessPlanResolverFailClosed(t *testing.T) {
	boom := errors.New("coord db down")
	newClient := func(objs ...client.Object) client.Client {
		return fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(objs...).Build()
	}

	t.Run("wake query error disarms", func(t *testing.T) {
		db, mock, _ := sqlmock.New()
		defer func() { _ = db.Close() }()
		mock.ExpectQuery("coord\\.work_item w").WillReturnError(boom)
		if p := NewProcessPlanResolver(db, newClient())(context.Background(), "item-1", "run-1"); p != nil {
			t.Fatalf("want nil plan on a wake-read error")
		}
	})

	t.Run("ordinary item is not a hand-off wake", func(t *testing.T) {
		db, mock, _ := sqlmock.New()
		defer func() { _ = db.Close() }()
		procWakeRows(t, mock, nil, "", "") // no parent, no requested agent
		if p := NewProcessPlanResolver(db, newClient())(context.Background(), "item-1", "run-1"); p != nil {
			t.Fatalf("want nil plan for an ordinary item")
		}
	})

	t.Run("hand-off addressed to another manager disarms", func(t *testing.T) {
		db, mock, _ := sqlmock.New()
		defer func() { _ = db.Close() }()
		procWakeRows(t, mock, "parent-1", "mgr-a", "someone-else")
		if p := NewProcessPlanResolver(db, newClient())(context.Background(), "item-1", "run-1"); p != nil {
			t.Fatalf("want nil plan when the hand-off is not addressed to the settling agent")
		}
	})

	t.Run("team facts error disarms", func(t *testing.T) {
		db, mock, _ := sqlmock.New()
		defer func() { _ = db.Close() }()
		procWakeRows(t, mock, "parent-1", "mgr-a", "mgr-a")
		mock.ExpectQuery("coord\\.work_item WHERE id").WillReturnError(boom)
		if p := NewProcessPlanResolver(db, newClient())(context.Background(), "item-1", "run-1"); p != nil {
			t.Fatalf("want nil plan on a facts-read error")
		}
	})

	t.Run("team uid null disarms", func(t *testing.T) {
		db, mock, _ := sqlmock.New()
		defer func() { _ = db.Close() }()
		procWakeRows(t, mock, "parent-1", "mgr-a", "mgr-a")
		procTeamRows(t, mock, nil)
		if p := NewProcessPlanResolver(db, newClient())(context.Background(), "item-1", "run-1"); p != nil {
			t.Fatalf("want nil plan when the wake has no team")
		}
	})

	t.Run("team cr missing disarms", func(t *testing.T) {
		db, mock, _ := sqlmock.New()
		defer func() { _ = db.Close() }()
		procWakeRows(t, mock, "parent-1", "mgr-a", "mgr-a")
		procTeamRows(t, mock, "uid-ghost")
		if p := NewProcessPlanResolver(db, newClient())(context.Background(), "item-1", "run-1"); p != nil {
			t.Fatalf("want nil plan when the Team CR is gone")
		}
	})

	t.Run("team without a squad namespace disarms", func(t *testing.T) {
		db, mock, _ := sqlmock.New()
		defer func() { _ = db.Close() }()
		procWakeRows(t, mock, "parent-1", "mgr-a", "mgr-a")
		procTeamRows(t, mock, "uid-team")
		team, mgr, worker, role := procFixtures()
		team.Status = api.TeamStatus{}
		if p := NewProcessPlanResolver(db, newClient(team, mgr, worker, role))(context.Background(), "item-1", "run-1"); p != nil {
			t.Fatalf("want nil plan when the squad namespace is unset")
		}
	})

	t.Run("manager agent missing disarms", func(t *testing.T) {
		db, mock, _ := sqlmock.New()
		defer func() { _ = db.Close() }()
		procWakeRows(t, mock, "parent-1", "mgr-a", "mgr-a")
		procTeamRows(t, mock, "uid-team")
		team, _, worker, role := procFixtures()
		if p := NewProcessPlanResolver(db, newClient(team, worker, role))(context.Background(), "item-1", "run-1"); p != nil {
			t.Fatalf("want nil plan when the settling manager has no Agent CR")
		}
	})

	t.Run("role without a process disarms", func(t *testing.T) {
		db, mock, _ := sqlmock.New()
		defer func() { _ = db.Close() }()
		procWakeRows(t, mock, "parent-1", "mgr-a", "mgr-a")
		procTeamRows(t, mock, "uid-team")
		team, mgr, worker, role := procFixtures()
		role.Spec.Process = nil
		if p := NewProcessPlanResolver(db, newClient(team, mgr, worker, role))(context.Background(), "item-1", "run-1"); p != nil {
			t.Fatalf("want nil plan for a manager Role without a Process")
		}
	})

	t.Run("stage role with no seated agent disarms", func(t *testing.T) {
		db, mock, _ := sqlmock.New()
		defer func() { _ = db.Close() }()
		procWakeRows(t, mock, "parent-1", "mgr-a", "mgr-a")
		procTeamRows(t, mock, "uid-team")
		team, mgr, worker, role := procFixtures()
		role.Spec.Process = []api.ProcessStage{{Stage: "review", RoleRef: api.ObjectRef{Name: "ghost"}}}
		if p := NewProcessPlanResolver(db, newClient(team, mgr, worker, role))(context.Background(), "item-1", "run-1"); p != nil {
			t.Fatalf("want nil plan when a stage's Role resolves to no seated agent")
		}
	})
}

func TestWithProcessPlanResolverWiring(t *testing.T) {
	f := func(context.Context, string, string) *coord.ProcessPlan { return nil }
	if (&ProdRunner{}).WithProcessPlanResolver(f).processResolver == nil {
		t.Fatalf("the runner must retain the resolver")
	}
	if (&ProdClaims{}).WithProcessPlanResolver(f).processResolver == nil {
		t.Fatalf("the claims must retain the resolver")
	}
}
