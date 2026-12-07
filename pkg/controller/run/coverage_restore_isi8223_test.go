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

// ISI-8223: restore the pkg/controller/run coverage floor (89.52% ->
// >= 90.4%) that the scheduled L5 per-package covgate ratchet pinned. The
// ISI-8195 terminal-run TTL reaper landed with its Sweep semantics
// table-tested, but Start's survival branches (initial-sweep outcome
// logging, the periodic tick, log-and-continue on a stalled apiserver) and
// Sweep's fail-closed list-error path stayed uncovered. No production code
// is touched; the baseline is NOT regenerated.

package run

import (
	"context"
	"errors"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/K8squad/K8squad/api/v1alpha1"
)

// stalledListClient fails every List and delegates the rest: an apiserver
// stall must be logged and retried (Start) or surfaced (Sweep), never crash
// the operator.
type stalledListClient struct{ client.Client }

func (stalledListClient) List(context.Context, client.ObjectList, ...client.ListOption) error {
	return errors.New("apiserver stall")
}

// Sweep fails closed on a list error: reporting success would silently skip
// every terminal Run in the page.
func TestReaperSweepListErrorFailsClosed(t *testing.T) {
	r := &Reaper{
		Client:     stalledListClient{reaperClient(t)},
		DefaultTTL: DefaultRunTTL,
		Clock:      func() time.Time { return reaperNow },
	}
	if _, err := r.Sweep(context.Background()); err == nil {
		t.Fatalf("a list error must fail the sweep closed, not report success")
	}
}

// Start is a manager.Runnable: sweep failures are logged and retried on the
// next tick — never returned — so a transient apiserver stall cannot crash
// the operator. A non-positive Interval falls back to the default sweep
// period.
func TestReaperStartSurvivesSweepErrorsAndTicks(t *testing.T) {
	r := &Reaper{
		Client:     stalledListClient{reaperClient(t)},
		DefaultTTL: DefaultRunTTL,
		Interval:   2 * time.Millisecond,
		Clock:      func() time.Time { return reaperNow },
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(20 * time.Millisecond)
		cancel()
	}()
	if err := r.Start(ctx); err != nil {
		t.Fatalf("sweep errors are logged and retried, never returned: %v", err)
	}
}

// The first sweep fires at Start and its deletions are logged: a rebooting
// operator clears whatever backlog accumulated while it was down (the
// ISI-8171 shape) — even before the first tick.
func TestReaperStartInitialSweepClearsBacklog(t *testing.T) {
	old := reaperFixture("r-succ-old", api.RunPhaseSucceeded, 25*time.Hour, nil)
	c := reaperClient(t, old)
	r := &Reaper{
		Client:     c,
		DefaultTTL: DefaultRunTTL,
		Interval:   0, // falls back to the default sweep period
		Clock:      func() time.Time { return reaperNow },
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(10 * time.Millisecond)
		cancel()
	}()
	if err := r.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(old), &api.Run{}); !apierrors.IsNotFound(err) {
		t.Fatalf("the initial sweep must delete a terminal Run past its TTL, got err=%v", err)
	}
}
