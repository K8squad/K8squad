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

package rundrive

import (
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	api "github.com/K8squad/K8squad/api/v1alpha1"
	"github.com/K8squad/K8squad/pkg/sandbox"
)

// newSchemeWithPods extends the Run scheme with core/v1 so the fake client can
// serve the PodList the sandbox-liveness probes LIST.
func newSchemeWithPods(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := newScheme(t)
	if err := corev1.AddToScheme(s); err != nil {
		t.Fatalf("add corev1 scheme: %v", err)
	}
	return s
}

// liveSandboxPod builds a sandbox pod bound to runUID in the given phase. A
// non-zero deletionTimestamp marks it terminating (fake client requires a
// finalizer alongside).
func liveSandboxPod(name, runUID string, phase corev1.PodPhase, terminating bool) *corev1.Pod {
	p := &corev1.Pod{}
	p.Name = name
	p.Namespace = "ns"
	p.Labels = map[string]string{sandbox.LabelRun: runUID}
	p.Status.Phase = phase
	if terminating {
		p.Finalizers = []string{"ksquad.io/test-hold"}
		p.DeletionTimestamp = &metav1.Time{Time: time.Now()}
	}
	return p
}

// RunExists is UID-exact: a Run CR whose UID matches is present, any other UID
// (or an empty one) is absent (ISI-5184).
func TestLiveRunsRunExists(t *testing.T) {
	run := &api.Run{}
	run.Name = "r"
	run.Namespace = "ns"
	run.UID = "uid-live"
	cl := fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(run).Build()
	lr := &LiveRuns{Reader: cl}

	cases := []struct {
		name string
		uid  string
		want bool
	}{
		{"present uid", "uid-live", true},
		{"unknown uid", "uid-gone", false},
		{"empty uid", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := lr.RunExists(context.Background(), tc.uid)
			if err != nil {
				t.Fatalf("RunExists: %v", err)
			}
			if got != tc.want {
				t.Fatalf("RunExists(%q) = %v, want %v", tc.uid, got, tc.want)
			}
		})
	}

	// A nil receiver / nil reader fails closed (false, nil).
	var nilLR *LiveRuns
	if got, err := nilLR.RunExists(context.Background(), "uid-live"); err != nil || got {
		t.Fatalf("nil LiveRuns.RunExists = (%v,%v), want (false,nil)", got, err)
	}
}

// HasLiveSandbox counts any non-terminating, non-terminal pod as live; a
// terminating or Succeeded/Failed pod is NOT live (ISI-5438).
func TestLiveRunsHasLiveSandbox(t *testing.T) {
	pending := liveSandboxPod("p-pending", "uid-pending", corev1.PodPending, false)
	running := liveSandboxPod("p-running", "uid-running", corev1.PodRunning, false)
	term := liveSandboxPod("p-term", "uid-term", corev1.PodRunning, true)
	done := liveSandboxPod("p-done", "uid-done", corev1.PodSucceeded, false)
	failed := liveSandboxPod("p-failed", "uid-failed", corev1.PodFailed, false)
	cl := fake.NewClientBuilder().WithScheme(newSchemeWithPods(t)).
		WithObjects(pending, running, term, done, failed).Build()
	lr := &LiveRuns{Reader: cl}

	cases := []struct {
		name string
		uid  string
		want bool
	}{
		{"pending pod is live", "uid-pending", true},
		{"running pod is live", "uid-running", true},
		{"terminating pod is not live", "uid-term", false},
		{"succeeded pod is not live", "uid-done", false},
		{"failed pod is not live", "uid-failed", false},
		{"no pod for uid", "uid-none", false},
		{"empty uid", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := lr.HasLiveSandbox(context.Background(), tc.uid)
			if err != nil {
				t.Fatalf("HasLiveSandbox: %v", err)
			}
			if got != tc.want {
				t.Fatalf("HasLiveSandbox(%q) = %v, want %v", tc.uid, got, tc.want)
			}
		})
	}
}

// HasRunningSandbox is the stricter holder-side bar (ISI-7788): only a pod in
// phase Running counts — a Pending pod does not, and a terminating Running pod
// does not.
func TestLiveRunsHasRunningSandbox(t *testing.T) {
	running := liveSandboxPod("p-running", "uid-running", corev1.PodRunning, false)
	pending := liveSandboxPod("p-pending", "uid-pending", corev1.PodPending, false)
	term := liveSandboxPod("p-term", "uid-term", corev1.PodRunning, true)
	cl := fake.NewClientBuilder().WithScheme(newSchemeWithPods(t)).
		WithObjects(running, pending, term).Build()
	lr := &LiveRuns{Reader: cl}

	cases := []struct {
		name string
		uid  string
		want bool
	}{
		{"running pod qualifies", "uid-running", true},
		{"pending pod does not", "uid-pending", false},
		{"terminating running pod does not", "uid-term", false},
		{"no pod for uid", "uid-none", false},
		{"empty uid", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := lr.HasRunningSandbox(context.Background(), tc.uid)
			if err != nil {
				t.Fatalf("HasRunningSandbox: %v", err)
			}
			if got != tc.want {
				t.Fatalf("HasRunningSandbox(%q) = %v, want %v", tc.uid, got, tc.want)
			}
		})
	}
}

// IsWaitingForAgentSlot reports True only for a Run whose UID carries a True
// WaitingForAgentSlot condition (ISI-7499 C4).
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
	other := &api.Run{}
	other.Name = "other"
	other.Namespace = "ns"
	other.UID = "uid-other"
	cl := fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(waiter, other).Build()
	lr := &LiveRuns{Reader: cl}

	cases := []struct {
		name string
		uid  string
		want bool
	}{
		{"waiting run", "uid-waiting", true},
		{"run without the condition", "uid-other", false},
		{"unknown uid", "uid-missing", false},
		{"empty uid", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := lr.IsWaitingForAgentSlot(context.Background(), tc.uid)
			if err != nil {
				t.Fatalf("IsWaitingForAgentSlot: %v", err)
			}
			if got != tc.want {
				t.Fatalf("IsWaitingForAgentSlot(%q) = %v, want %v", tc.uid, got, tc.want)
			}
		})
	}
}

// TerminalOrGoneAll returns one verdict per Run UID in a single list: terminal
// phases and a Terminating CR are gone; live phases are kept; a UID absent from
// the map is gone by omission (ISI-7687).
func TestLiveRunsTerminalOrGoneAll(t *testing.T) {
	mk := func(name, uid string, phase api.RunPhase) *api.Run {
		r := &api.Run{}
		r.Name = name
		r.Namespace = "ns"
		r.UID = k8stypes.UID(uid)
		r.Status.Phase = phase
		return r
	}
	succeeded := mk("r-succ", "uid-succ", api.RunPhaseSucceeded)
	failed := mk("r-fail", "uid-fail", api.RunPhaseFailed)
	cancelled := mk("r-cancel", "uid-cancel", api.RunPhaseCancelled)
	running := mk("r-run", "uid-run", api.RunPhaseRunning)
	pending := mk("r-pend", "uid-pend", api.RunPhasePending)

	doomed := mk("r-doomed", "uid-doomed", api.RunPhaseRunning)
	doomed.Finalizers = []string{"ksquad.io/test-hold"}
	doomed.DeletionTimestamp = &metav1.Time{Time: time.Now()}

	cl := fake.NewClientBuilder().WithScheme(newScheme(t)).
		WithObjects(succeeded, failed, cancelled, running, pending, doomed).Build()
	lr := &LiveRuns{Reader: cl}

	verdicts, err := lr.TerminalOrGoneAll(context.Background())
	if err != nil {
		t.Fatalf("TerminalOrGoneAll: %v", err)
	}
	want := map[string]bool{
		"uid-succ":   true,
		"uid-fail":   true,
		"uid-cancel": true,
		"uid-run":    false,
		"uid-pend":   false,
		"uid-doomed": true, // Terminating counts as gone
	}
	for uid, w := range want {
		if verdicts[uid] != w {
			t.Fatalf("TerminalOrGoneAll[%q] = %v, want %v", uid, verdicts[uid], w)
		}
	}
	// An absent UID is gone by omission.
	if _, present := verdicts["uid-missing"]; present {
		t.Fatalf("unexpected verdict for an absent UID")
	}

	// Nil receiver returns (nil, nil).
	var nilLR *LiveRuns
	if m, err := nilLR.TerminalOrGoneAll(context.Background()); err != nil || m != nil {
		t.Fatalf("nil LiveRuns.TerminalOrGoneAll = (%v,%v), want (nil,nil)", m, err)
	}
}

// TerminalOrGone reflects a per-UID fresh read: terminal phases are gone, live
// phases are kept, and a UID with no backing CR is gone (ISI-5438).
func TestLiveRunsTerminalOrGonePhases(t *testing.T) {
	mk := func(name, uid string, phase api.RunPhase) *api.Run {
		r := &api.Run{}
		r.Name = name
		r.Namespace = "ns"
		r.UID = k8stypes.UID(uid)
		r.Status.Phase = phase
		return r
	}
	succeeded := mk("r-succ", "uid-succ", api.RunPhaseSucceeded)
	running := mk("r-run", "uid-run", api.RunPhaseRunning)
	cl := fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(succeeded, running).Build()
	lr := &LiveRuns{Reader: cl}

	cases := []struct {
		name string
		uid  string
		want bool
	}{
		{"succeeded is gone", "uid-succ", true},
		{"running is kept", "uid-run", false},
		{"absent uid is gone", "uid-missing", true},
		{"empty uid keeps (cannot decide)", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := lr.TerminalOrGone(context.Background(), tc.uid)
			if err != nil {
				t.Fatalf("TerminalOrGone: %v", err)
			}
			if got != tc.want {
				t.Fatalf("TerminalOrGone(%q) = %v, want %v", tc.uid, got, tc.want)
			}
		})
	}
}
