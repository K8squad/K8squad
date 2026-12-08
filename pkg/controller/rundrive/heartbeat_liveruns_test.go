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
