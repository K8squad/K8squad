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

// isi8097_test.go — the restart startup jitter (ISI-8097 #3). The park backoff
// (#1) landed via ISI-8096 and is covered by TestEndpointWaitBackoffCurve; the
// log-hygiene (#2) and per-run-trace (#4) halves are covered in
// driver_test.go/otel_test.go and intake_trace_test.go.
package rundrive

import (
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/K8squad/K8squad/pkg/reconcile"
)

// TestStartupJitterDeflectsFirstReconcileThenProceeds proves ISI-8097 #3: the
// first reconcile of a run within the startup window is deflected by a jittered
// requeue BEFORE the machine drives (no advance, one-shot), and the immediate
// follow-up pass proceeds normally.
func TestStartupJitterDeflectsFirstReconcileThenProceeds(t *testing.T) {
	const uid = "11111111-1111-1111-1111-111111111111"
	run := newTestRun(uid, "10000000-0000-0000-0000-000000000001")
	cl := fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(run).Build()
	claims := &fakeClaims{found: true, state: ClaimState{Step: reconcile.StepPending, Fence: 1, ItemState: "todo"},
		acquireOK: true, acquireFence: 1}
	store := &fakeMachineStore{step: reconcile.StepPending, fence: 1, advanceOK: true}
	d := newDriver(cl, claims, &fakePauses{}, &fakeRunner{store: store, effects: &fakeMachineEffects{}})

	// Pin "now" inside the startup window and make the jitter deterministic.
	start := time.Now()
	d.Now = func() time.Time { return start }
	d.Rand = func() float64 { return 0.5 }
	d.StartedAt = start

	// First pass: deflected. A jittered requeue in [0, window), no drive.
	rq, err := runOnce(t, d, types.NamespacedName{Namespace: "default", Name: "run-1"})
	if err != nil {
		t.Fatalf("startup deflection must not error: %v", err)
	}
	if rq <= 0 || rq >= startupJitterWindow {
		t.Fatalf("deflection requeue = %v, want a jitter in (0, %v)", rq, startupJitterWindow)
	}
	if store.advances != 0 {
		t.Fatalf("the startup deflection must not drive the machine (%d advances)", store.advances)
	}

	// Second pass (same run, still inside the window): one-shot, so it proceeds
	// and drives the machine.
	if _, err := runOnce(t, d, types.NamespacedName{Namespace: "default", Name: "run-1"}); err != nil {
		t.Fatalf("second pass must proceed: %v", err)
	}
	if store.advances == 0 {
		t.Fatal("the second pass must drive the machine (startup jitter is one-shot per run)")
	}
}

// TestNoStartupJitterOutsideWindow pins the steady state: a run first seen after
// the startup window drives immediately, with no deflection.
func TestNoStartupJitterOutsideWindow(t *testing.T) {
	const uid = "22222222-2222-2222-2222-222222222222"
	run := newTestRun(uid, "20000000-0000-0000-0000-000000000002")
	cl := fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(run).Build()
	claims := &fakeClaims{found: true, state: ClaimState{Step: reconcile.StepPending, Fence: 1, ItemState: "todo"},
		acquireOK: true, acquireFence: 1}
	store := &fakeMachineStore{step: reconcile.StepPending, fence: 1, advanceOK: true}
	d := newDriver(cl, claims, &fakePauses{}, &fakeRunner{store: store, effects: &fakeMachineEffects{}})

	start := time.Now()
	d.Now = func() time.Time { return start.Add(startupJitterWindow + time.Second) } // past the window
	d.StartedAt = start

	if _, err := runOnce(t, d, types.NamespacedName{Namespace: "default", Name: "run-1"}); err != nil {
		t.Fatalf("drive: %v", err)
	}
	if store.advances == 0 {
		t.Fatal("a run first seen past the startup window must drive immediately (no deflection)")
	}
}
