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

// isi8097_test.go — the BYO-slot hot-loop fixes: exponential park backoff and
// the restart startup jitter (ISI-8097 #1 and #3). The log-hygiene (#2) and
// per-run-trace (#4) halves are covered in driver_test.go/otel_test.go and
// intake_trace_test.go.
package rundrive

import (
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/K8squad/K8squad/pkg/reconcile"
)

// TestEndpointSlotBackoffGrowsAndResets proves ISI-8097 #1: consecutive parks
// of the same run climb the equal-jitter exponential (replacing the old fixed
// 10s poll) up to endpointSlotWaitCap, and clearing the gate resets a later
// park to the base. A fixed Rand keeps the jitter deterministic so the growth
// is asserted as a strict order, not a band.
func TestEndpointSlotBackoffGrowsAndResets(t *testing.T) {
	d := &Driver{Rand: func() float64 { return 0.5 }}
	const runID = "run-abc"

	var prev time.Duration
	for i := 1; i <= 6; i++ {
		got := d.endpointSlotBackoff(runID)
		if got > endpointSlotWaitCap {
			t.Fatalf("attempt %d: backoff %v exceeds cap %v", i, got, endpointSlotWaitCap)
		}
		if got < endpointSlotWaitDelay/2 {
			t.Fatalf("attempt %d: backoff %v below the base floor %v", i, got, endpointSlotWaitDelay/2)
		}
		if i > 1 && got < prev {
			t.Fatalf("attempt %d: backoff %v went DOWN from %v — must be non-decreasing until the cap", i, got, prev)
		}
		prev = got
	}
	// The first park grew past the base; the last sits at/near the cap.
	if prev <= endpointSlotWaitDelay {
		t.Fatalf("backoff never climbed past the base %v (stuck at %v)", endpointSlotWaitDelay, prev)
	}

	// Clearing the gate resets the counter: the next park starts at the base.
	d.resetEndpointSlotBackoff(runID)
	first := d.endpointSlotBackoff(runID)
	want := d.endpointSlotBackoff("fresh-run-for-baseline") // attempt-1 value
	d.resetEndpointSlotBackoff(runID)
	if first != want {
		t.Fatalf("after reset the next park = %v, want the base attempt-1 value %v", first, want)
	}
}

// TestEndpointSlotBackoffStaysUnderWaiterTTL guards the invariant the park
// relies on: even the capped delay re-drives a waiter well before
// endpointWaiterTTL, so a healthy waiter refreshes its FIFO queue entry before
// the reclaim sweep can evict (and reorder) it.
func TestEndpointSlotBackoffStaysUnderWaiterTTL(t *testing.T) {
	d := &Driver{Rand: func() float64 { return 1 }} // worst case: full jitter up
	const runID = "run-ttl"
	for i := 0; i < 20; i++ {
		if got := d.endpointSlotBackoff(runID); got >= endpointWaiterTTL {
			t.Fatalf("park backoff %v reached the waiter TTL %v — a healthy waiter could be evicted", got, endpointWaiterTTL)
		}
	}
}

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
	d.startedAt = start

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
	d.startedAt = start

	if _, err := runOnce(t, d, types.NamespacedName{Namespace: "default", Name: "run-1"}); err != nil {
		t.Fatalf("drive: %v", err)
	}
	if store.advances == 0 {
		t.Fatal("a run first seen past the startup window must drive immediately (no deflection)")
	}
}
