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

// ISI-8223: restore the pkg/controller/rundrive coverage floor.
// Exercises previously-uncovered functions in upward.go, process.go,
// meshroute.go, heartbeat.go, classifier_image.go, finalmessage.go, and
// progressmirror.go.
package rundrive

import (
	"context"
	"database/sql"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/K8squad/K8squad/api/v1alpha1"
	"github.com/K8squad/K8squad/pkg/coord"
	"github.com/K8squad/K8squad/pkg/sandbox"
)

// ---------------------------------------------------------------------------
// meshroute.go — MeshCSV
// ---------------------------------------------------------------------------

func TestMeshCSV(t *testing.T) {
	cases := []struct {
		in   string
		want []string
	}{
		{"", nil},
		{"a,b,c", []string{"a", "b", "c"}},
		{" a , b ", []string{"a", "b"}},
		{",, ,", nil},
		{"single", []string{"single"}},
	}
	for _, tc := range cases {
		got := MeshCSV(tc.in)
		if len(got) != len(tc.want) {
			t.Errorf("MeshCSV(%q) = %v, want %v", tc.in, got, tc.want)
			continue
		}
		for i, v := range got {
			if v != tc.want[i] {
				t.Errorf("MeshCSV(%q)[%d] = %q, want %q", tc.in, i, v, tc.want[i])
			}
		}
	}
}

// ---------------------------------------------------------------------------
// classifier_image.go — RuntimeImagesFromEnv
// ---------------------------------------------------------------------------

func TestRuntimeImagesFromEnv(t *testing.T) {
	env := map[string]string{
		EnvSandboxImage: "default-img:latest",
		envImageKey(api.RuntimeTypeOpenClaw): "openclaw-img:1.0",
	}
	imgs := RuntimeImagesFromEnv(func(k string) string { return env[k] })
	if imgs.Default != "default-img:latest" {
		t.Fatalf("Default = %q, want default-img:latest", imgs.Default)
	}
	if got := imgs.ImageFor(api.RuntimeTypeOpenClaw); got != "openclaw-img:1.0" {
		t.Fatalf("ImageFor(OpenClaw) = %q, want openclaw-img:1.0", got)
	}
	if got := imgs.ImageFor("unknown-type"); got != "default-img:latest" {
		t.Fatalf("ImageFor(unknown) = %q, want default fallback", got)
	}
}

func TestRuntimeImagesFromEnvEmpty(t *testing.T) {
	imgs := RuntimeImagesFromEnv(func(string) string { return "" })
	if imgs.Default != "" {
		t.Fatalf("unexpected default: %q", imgs.Default)
	}
	if got := imgs.ImageFor(api.RuntimeTypeClaudeCode); got != "" {
		t.Fatalf("unexpected image: %q", got)
	}
}

// ---------------------------------------------------------------------------
// upward.go — WithUpwardManagerResolver
// ---------------------------------------------------------------------------

func TestProdRunnerWithUpwardManagerResolver(t *testing.T) {
	db, _ := sql.Open("pgx", "host=localhost port=1 dbname=unused connect_timeout=1")
	defer func() { _ = db.Close() }()
	r := NewProdRunner(db, OperatorPrincipal, nil, nil)
	var called bool
	resolver := UpwardManagerResolver(func(ctx context.Context, workItemID, runID string) string {
		called = true
		return "manager-agent"
	})
	got := r.WithUpwardManagerResolver(resolver)
	if got != r {
		t.Fatal("WithUpwardManagerResolver should return receiver")
	}
	if r.upwardResolver == nil {
		t.Fatal("upwardResolver not set")
	}
	name := r.upwardResolver(context.Background(), "wi", "run")
	if !called || name != "manager-agent" {
		t.Fatalf("resolver not wired: called=%v name=%q", called, name)
	}
}

func TestProdClaimsWithUpwardManagerResolver(t *testing.T) {
	db, _ := sql.Open("pgx", "host=localhost port=1 dbname=unused connect_timeout=1")
	defer func() { _ = db.Close() }()
	c := NewProdClaims(db, OperatorPrincipal)
	var called bool
	resolver := UpwardManagerResolver(func(ctx context.Context, workItemID, runID string) string {
		called = true
		return "mgr"
	})
	got := c.WithUpwardManagerResolver(resolver)
	if got != c {
		t.Fatal("WithUpwardManagerResolver should return receiver")
	}
	if c.upwardResolver == nil {
		t.Fatal("upwardResolver not set")
	}
	name := c.upwardResolver(context.Background(), "wi", "run")
	if !called || name != "mgr" {
		t.Fatalf("resolver not wired: called=%v name=%q", called, name)
	}
}

// NewUpwardManagerResolver with nil inputs fails closed ("") immediately.
func TestNewUpwardManagerResolverNilInputs(t *testing.T) {
	r := NewUpwardManagerResolver(nil, nil)
	if got := r(context.Background(), "any-wi", "any-run"); got != "" {
		t.Fatalf("expected empty manager, got %q", got)
	}
	r2 := NewUpwardManagerResolver(nil, nil)
	if got := r2(context.Background(), "", ""); got != "" {
		t.Fatalf("expected empty manager for empty workItemID, got %q", got)
	}
}

// ---------------------------------------------------------------------------
// process.go — WithProcessPlanResolver
// ---------------------------------------------------------------------------

func TestProdRunnerWithProcessPlanResolver(t *testing.T) {
	db, _ := sql.Open("pgx", "host=localhost port=1 dbname=unused connect_timeout=1")
	defer func() { _ = db.Close() }()
	r := NewProdRunner(db, OperatorPrincipal, nil, nil)
	var called bool
	resolver := ProcessPlanResolver(func(ctx context.Context, workItemID, runID string) *coord.ProcessPlan {
		called = true
		return nil
	})
	got := r.WithProcessPlanResolver(resolver)
	if got != r {
		t.Fatal("WithProcessPlanResolver should return receiver")
	}
	if r.processResolver == nil {
		t.Fatal("processResolver not set")
	}
	_ = r.processResolver(context.Background(), "wi", "run")
	if !called {
		t.Fatal("processResolver not wired")
	}
}

func TestProdClaimsWithProcessPlanResolver(t *testing.T) {
	db, _ := sql.Open("pgx", "host=localhost port=1 dbname=unused connect_timeout=1")
	defer func() { _ = db.Close() }()
	c := NewProdClaims(db, OperatorPrincipal)
	var called bool
	resolver := ProcessPlanResolver(func(ctx context.Context, workItemID, runID string) *coord.ProcessPlan {
		called = true
		return nil
	})
	got := c.WithProcessPlanResolver(resolver)
	if got != c {
		t.Fatal("WithProcessPlanResolver should return receiver")
	}
	if c.processResolver == nil {
		t.Fatal("processResolver not set")
	}
	_ = c.processResolver(context.Background(), "wi", "run")
	if !called {
		t.Fatal("processResolver not wired")
	}
}

// NewProcessPlanResolver with nil db/client fails closed (nil plan).
func TestNewProcessPlanResolverNilInputs(t *testing.T) {
	db, _ := sql.Open("pgx", "host=localhost port=1 dbname=unused connect_timeout=1")
	defer func() { _ = db.Close() }()
	cl := fake.NewClientBuilder().WithScheme(newScheme(t)).Build()
	r := NewProcessPlanResolver(db, cl)
	if plan := r(context.Background(), "wi-id", "run-id"); plan != nil {
		t.Fatalf("expected nil plan on DB error path, got %+v", plan)
	}
}

// ---------------------------------------------------------------------------
// heartbeat.go — LiveRuns: RunExists, HasRunningSandbox,
//               IsWaitingForAgentSlot, TerminalOrGoneAll
// ---------------------------------------------------------------------------

func newSchemeWithCore(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := api.AddToScheme(s); err != nil {
		t.Fatalf("add api scheme: %v", err)
	}
	if err := corev1.AddToScheme(s); err != nil {
		t.Fatalf("add corev1 scheme: %v", err)
	}
	return s
}

func TestLiveRunsRunExistsNilInputs(t *testing.T) {
	lr := &LiveRuns{}
	ok, err := lr.RunExists(context.Background(), "")
	if err != nil || ok {
		t.Fatalf("nil reader / empty runID: got ok=%v err=%v", ok, err)
	}
}

func TestLiveRunsRunExists(t *testing.T) {
	run := &api.Run{}
	run.Name = "my-run"
	run.Namespace = "ns"
	run.UID = "uid-exists"
	cl := fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(run).Build()
	lr := &LiveRuns{Reader: cl}

	ok, err := lr.RunExists(context.Background(), "uid-exists")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !ok {
		t.Fatal("expected run to exist")
	}

	ok2, err := lr.RunExists(context.Background(), "uid-missing")
	if err != nil || ok2 {
		t.Fatalf("missing uid: ok=%v err=%v", ok2, err)
	}
}

func TestLiveRunsHasRunningSandboxNilInputs(t *testing.T) {
	lr := &LiveRuns{}
	ok, err := lr.HasRunningSandbox(context.Background(), "")
	if err != nil || ok {
		t.Fatalf("nil reader: ok=%v err=%v", ok, err)
	}
}

func TestLiveRunsHasRunningSandbox(t *testing.T) {
	runID := "uid-run-123"
	pod := &corev1.Pod{}
	pod.Name = "sandbox-pod"
	pod.Namespace = "ns"
	pod.Labels = map[string]string{sandbox.LabelRun: runID}
	pod.Status.Phase = corev1.PodRunning

	pendingPod := &corev1.Pod{}
	pendingPod.Name = "pending-pod"
	pendingPod.Namespace = "ns"
	pendingPod.Labels = map[string]string{sandbox.LabelRun: runID}
	pendingPod.Status.Phase = corev1.PodPending

	cl := fake.NewClientBuilder().WithScheme(newSchemeWithCore(t)).WithObjects(pod, pendingPod).Build()
	lr := &LiveRuns{Reader: cl}

	ok, err := lr.HasRunningSandbox(context.Background(), runID)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !ok {
		t.Fatal("expected running sandbox")
	}

	cl2 := fake.NewClientBuilder().WithScheme(newSchemeWithCore(t)).WithObjects(pendingPod).Build()
	lr2 := &LiveRuns{Reader: cl2}
	ok2, err := lr2.HasRunningSandbox(context.Background(), runID)
	if err != nil || ok2 {
		t.Fatalf("pending pod should not count as running: ok=%v err=%v", ok2, err)
	}
}

func TestLiveRunsIsWaitingForAgentSlotNilInputs(t *testing.T) {
	lr := &LiveRuns{}
	ok, err := lr.IsWaitingForAgentSlot(context.Background(), "")
	if err != nil || ok {
		t.Fatalf("nil reader: ok=%v err=%v", ok, err)
	}
}

func TestLiveRunsIsWaitingForAgentSlot(t *testing.T) {
	waiter := &api.Run{}
	waiter.Name = "waiter"
	waiter.Namespace = "ns"
	waiter.UID = "uid-waiter"
	metav1condition := metav1.Condition{
		Type:               ConditionAgentSlotWait,
		Status:             metav1.ConditionTrue,
		Reason:             "AgentBusy",
		LastTransitionTime: metav1.Now(),
	}
	waiter.Status.Conditions = []metav1.Condition{metav1condition}

	other := &api.Run{}
	other.Name = "other"
	other.Namespace = "ns"
	other.UID = "uid-other"

	cl := fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(waiter, other).Build()
	lr := &LiveRuns{Reader: cl}

	ok, err := lr.IsWaitingForAgentSlot(context.Background(), "uid-waiter")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !ok {
		t.Fatal("expected waiter to be waiting for agent slot")
	}

	ok2, err := lr.IsWaitingForAgentSlot(context.Background(), "uid-other")
	if err != nil || ok2 {
		t.Fatalf("non-waiter reported waiting: ok=%v err=%v", ok2, err)
	}

	ok3, err := lr.IsWaitingForAgentSlot(context.Background(), "uid-missing")
	if err != nil || ok3 {
		t.Fatalf("missing uid reported waiting: ok=%v err=%v", ok3, err)
	}
}

func TestLiveRunsTerminalOrGoneAllNilInputs(t *testing.T) {
	lr := &LiveRuns{}
	m, err := lr.TerminalOrGoneAll(context.Background())
	if err != nil || m != nil {
		t.Fatalf("nil reader: map=%v err=%v", m, err)
	}
}

func TestLiveRunsTerminalOrGoneAll(t *testing.T) {
	done := &api.Run{}
	done.Name = "done"
	done.Namespace = "ns"
	done.UID = "uid-done"
	done.Status.Phase = api.RunPhaseSucceeded

	active := &api.Run{}
	active.Name = "active"
	active.Namespace = "ns"
	active.UID = "uid-active"
	active.Status.Phase = api.RunPhaseRunning

	cl := fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(done, active).Build()
	lr := &LiveRuns{Reader: cl}

	m, err := lr.TerminalOrGoneAll(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !m["uid-done"] {
		t.Fatal("done run should be terminal")
	}
	if m["uid-active"] {
		t.Fatal("active run should not be terminal")
	}
	if m["uid-missing"] {
		t.Fatal("missing uid should not appear in map (zero value false)")
	}
}

// ---------------------------------------------------------------------------
// progressmirror.go — NewProgressMirror (construction smoke test)
// ---------------------------------------------------------------------------

func TestNewProgressMirror(t *testing.T) {
	db, err := sql.Open("pgx", "host=localhost port=1 dbname=unused connect_timeout=1")
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer func() { _ = db.Close() }()
	m := NewProgressMirror(db)
	if m == nil {
		t.Fatal("NewProgressMirror returned nil")
	}
	if m.db != db {
		t.Fatal("db not stored")
	}
	if m.lookup == nil || m.assignee == nil || m.appendSummary == nil || m.publish == nil {
		t.Fatal("seams not wired")
	}
}

// ---------------------------------------------------------------------------
// finalmessage.go — NewFinalMessageRecoverer (construction smoke test)
// ---------------------------------------------------------------------------

func TestNewFinalMessageRecoverer(t *testing.T) {
	db, err := sql.Open("pgx", "host=localhost port=1 dbname=unused connect_timeout=1")
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer func() { _ = db.Close() }()
	cl := fake.NewClientBuilder().WithScheme(newScheme(t)).Build()
	cfg := OperatorDispatchConfig{DB: db, Client: cl}
	r := NewFinalMessageRecoverer(cfg)
	if r == nil {
		t.Fatal("NewFinalMessageRecoverer returned nil")
	}
	if r.SupervisorTaskURL == nil {
		t.Fatal("SupervisorTaskURL seam not wired")
	}
}
