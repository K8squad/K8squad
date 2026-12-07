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

package run

import (
	"context"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	api "github.com/K8squad/K8squad/api/v1alpha1"
)

var reaperNow = time.Date(2026, 12, 4, 13, 0, 0, 0, time.UTC)

func reaperFixture(name string, phase api.RunPhase, age time.Duration, annotations map[string]string) *api.Run {
	return &api.Run{
		ObjectMeta: metav1.ObjectMeta{
			Name:              name,
			Namespace:         "ksquad-team-fixture",
			CreationTimestamp: metav1.Time{Time: reaperNow.Add(-age)},
			Annotations:       annotations,
		},
		Status: api.RunStatus{Phase: phase},
	}
}

func reaperClient(t *testing.T, runs ...*api.Run) client.Client {
	t.Helper()
	objs := make([]client.Object, len(runs))
	for i := range runs {
		objs[i] = runs[i]
	}
	return fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(objs...).Build()
}

func TestReaperSweep(t *testing.T) {
	cases := []struct {
		name        string
		run         *api.Run
		wantDeleted bool
	}{
		{"succeeded past default ttl is reaped", reaperFixture("r-succ-old", api.RunPhaseSucceeded, 25*time.Hour, nil), true},
		{"failed past default ttl is reaped", reaperFixture("r-fail-old", api.RunPhaseFailed, 30*time.Hour, nil), true},
		{"cancelled past default ttl is reaped", reaperFixture("r-cancel-old", api.RunPhaseCancelled, 48*time.Hour, nil), true},
		{"succeeded within ttl is kept", reaperFixture("r-succ-new", api.RunPhaseSucceeded, 2*time.Hour, nil), false},
		{"running past ttl is never touched", reaperFixture("r-running-old", api.RunPhaseRunning, 100*time.Hour, nil), false},
		{"pending past ttl is never touched", reaperFixture("r-pending-old", api.RunPhasePending, 100*time.Hour, nil), false},
		{"canceling past ttl is never touched", reaperFixture("r-canceling-old", api.RunPhaseCanceling, 100*time.Hour, nil), false},
		{"annotation shortens ttl", reaperFixture("r-short", api.RunPhaseSucceeded, 2*time.Hour, map[string]string{api.RunTTLSecondsAnnotation: "3600"}), true},
		{"annotation lengthens ttl", reaperFixture("r-long", api.RunPhaseSucceeded, 25*time.Hour, map[string]string{api.RunTTLSecondsAnnotation: "172800"}), false},
		{"annotation zero opts out", reaperFixture("r-keep", api.RunPhaseSucceeded, 200*time.Hour, map[string]string{api.RunTTLSecondsAnnotation: "0"}), false},
		{"unparseable annotation falls back to default", reaperFixture("r-bad", api.RunPhaseSucceeded, 25*time.Hour, map[string]string{api.RunTTLSecondsAnnotation: "soon"}), true},
		{"negative annotation falls back to default", reaperFixture("r-neg", api.RunPhaseSucceeded, 25*time.Hour, map[string]string{api.RunTTLSecondsAnnotation: "-100"}), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := reaperClient(t, tc.run)
			r := &Reaper{Client: c, DefaultTTL: DefaultRunTTL, Clock: func() time.Time { return reaperNow }}
			deleted, err := r.Sweep(context.Background())
			if err != nil {
				t.Fatalf("Sweep: %v", err)
			}
			if tc.wantDeleted && deleted != 1 {
				t.Fatalf("Sweep deleted=%d, want 1", deleted)
			}
			if !tc.wantDeleted && deleted != 0 {
				t.Fatalf("Sweep deleted=%d, want 0", deleted)
			}
			err = c.Get(context.Background(), client.ObjectKeyFromObject(tc.run), &api.Run{})
			if tc.wantDeleted {
				if !apierrors.IsNotFound(err) {
					t.Fatalf("expected the Run to be deleted, got err=%v", err)
				}
			} else if err != nil {
				t.Fatalf("expected the Run to survive, got err=%v", err)
			}
		})
	}
}

func TestReaperSweepDefaultDisabled(t *testing.T) {
	old := reaperFixture("r-old-plain", api.RunPhaseSucceeded, 100*time.Hour, nil)
	annotated := reaperFixture("r-old-annot", api.RunPhaseSucceeded, 100*time.Hour, map[string]string{api.RunTTLSecondsAnnotation: "60"})
	c := reaperClient(t, old, annotated)
	r := &Reaper{Client: c, DefaultTTL: 0, Clock: func() time.Time { return reaperNow }}
	deleted, err := r.Sweep(context.Background())
	if err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if deleted != 1 {
		t.Fatalf("Sweep deleted=%d, want 1 (annotation-covered only)", deleted)
	}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(old), &api.Run{}); err != nil {
		t.Fatalf("default-disabled must keep the un-annotated Run: %v", err)
	}
}

func TestReaperSweepMixed(t *testing.T) {
	// The ISI-8171 shape: a terminal backlog next to live Runs; one sweep
	// reaps exactly the terminal-and-expired population.
	live := reaperFixture("r-live", api.RunPhaseRunning, 1*time.Hour, nil)
	fresh := reaperFixture("r-fresh", api.RunPhaseSucceeded, 1*time.Hour, nil)
	stale1 := reaperFixture("r-stale-1", api.RunPhaseSucceeded, 25*time.Hour, nil)
	stale2 := reaperFixture("r-stale-2", api.RunPhaseFailed, 26*time.Hour, nil)
	exempt := reaperFixture("r-exempt", api.RunPhaseCancelled, 25*time.Hour, map[string]string{api.RunTTLSecondsAnnotation: "0"})
	c := reaperClient(t, live, fresh, stale1, stale2, exempt)
	r := &Reaper{Client: c, DefaultTTL: DefaultRunTTL, Clock: func() time.Time { return reaperNow }}
	deleted, err := r.Sweep(context.Background())
	if err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if deleted != 2 {
		t.Fatalf("Sweep deleted=%d, want 2", deleted)
	}
}

func TestReaperStartReturnsOnContextDone(t *testing.T) {
	c := reaperClient(t)
	r := &Reaper{Client: c, DefaultTTL: DefaultRunTTL, Interval: time.Hour, Clock: func() time.Time { return reaperNow }}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := r.Start(ctx); err != nil {
		t.Fatalf("Start on a cancelled context: %v", err)
	}
}

// A delete that races the sweep (the Run vanished between LIST and DELETE) is
// a NotFound and counts as a no-op, not an error; an unexpected delete error is
// logged and the sweep continues with the rest of the backlog.
func TestReaperSweepDeleteErrors(t *testing.T) {
	t.Run("NotFound on delete is a silent no-op", func(t *testing.T) {
		expired := reaperFixture("r-gone", api.RunPhaseSucceeded, 100*time.Hour, nil)
		base := reaperClient(t, expired)
		c := interceptorOver(base, interceptor.Funcs{
			Delete: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.DeleteOption) error {
				return apierrors.NewNotFound(schema.GroupResource{Group: "ksquad.io", Resource: "runs"}, obj.GetName())
			},
		})
		r := &Reaper{Client: c, DefaultTTL: DefaultRunTTL, Clock: func() time.Time { return reaperNow }}
		deleted, err := r.Sweep(context.Background())
		if err != nil {
			t.Fatalf("Sweep: %v", err)
		}
		if deleted != 0 {
			t.Fatalf("NotFound delete counted as deleted=%d, want 0", deleted)
		}
	})

	t.Run("unexpected delete error is logged and the sweep continues", func(t *testing.T) {
		expired := reaperFixture("r-wedged", api.RunPhaseSucceeded, 100*time.Hour, nil)
		base := reaperClient(t, expired)
		c := interceptorOver(base, interceptor.Funcs{
			Delete: func(_ context.Context, _ client.WithWatch, _ client.Object, _ ...client.DeleteOption) error {
				return apierrors.NewConflict(schema.GroupResource{Group: "ksquad.io", Resource: "runs"}, "r-wedged", nil)
			},
		})
		r := &Reaper{Client: c, DefaultTTL: DefaultRunTTL, Clock: func() time.Time { return reaperNow }}
		deleted, err := r.Sweep(context.Background())
		if err != nil {
			t.Fatalf("Sweep returned a per-object delete failure: %v", err)
		}
		if deleted != 0 {
			t.Fatalf("failed delete counted as deleted=%d, want 0", deleted)
		}
	})
}

// A non-positive Interval falls back to DefaultRunTTLSweepInterval; the
// immediate first sweep still runs, then the cancelled context ends Start.
func TestReaperStartIntervalFallback(t *testing.T) {
	c := reaperClient(t)
	r := &Reaper{Client: c, DefaultTTL: DefaultRunTTL, Interval: 0, Clock: func() time.Time { return reaperNow }}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := r.Start(ctx); err != nil {
		t.Fatalf("Start with zero interval: %v", err)
	}
}

// Start's immediate first sweep clears a pre-existing backlog (the reboot-hygiene
// path, deleted>0), and the ticker then drives steady-state sweeps until the
// context ends.
func TestReaperStartInitialSweepAndTick(t *testing.T) {
	old := reaperFixture("r-backlog", api.RunPhaseSucceeded, 100*time.Hour, nil)
	c := reaperClient(t, old)
	r := &Reaper{Client: c, DefaultTTL: DefaultRunTTL, Interval: time.Millisecond, Clock: func() time.Time { return reaperNow }}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- r.Start(ctx) }()
	// Give the immediate sweep (deletes the backlog) and a few ticks time to run.
	time.Sleep(25 * time.Millisecond)
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(old), &api.Run{}); !apierrors.IsNotFound(err) {
		t.Fatalf("initial sweep did not reap the backlog Run: err=%v", err)
	}
}

func TestReaperConfigFromEnv(t *testing.T) {
	t.Run("defaults", func(t *testing.T) {
		cfg := ReaperConfigFromEnv(func(string) string { return "" })
		if cfg.DefaultTTL != DefaultRunTTL || cfg.Interval != DefaultRunTTLSweepInterval {
			t.Fatalf("got %+v, want defaults", cfg)
		}
	})
	t.Run("overrides", func(t *testing.T) {
		env := map[string]string{"KSQUAD_RUN_TTL_SECONDS": "3600", "KSQUAD_RUN_TTL_SWEEP_SECONDS": "60"}
		cfg := ReaperConfigFromEnv(func(k string) string { return env[k] })
		if cfg.DefaultTTL != time.Hour || cfg.Interval != time.Minute {
			t.Fatalf("got %+v, want 1h/1m", cfg)
		}
	})
	t.Run("zero ttl disables the default", func(t *testing.T) {
		env := map[string]string{"KSQUAD_RUN_TTL_SECONDS": "0"}
		cfg := ReaperConfigFromEnv(func(k string) string { return env[k] })
		if cfg.DefaultTTL != 0 {
			t.Fatalf("got %+v, want DefaultTTL 0", cfg)
		}
	})
	t.Run("invalid values keep defaults", func(t *testing.T) {
		env := map[string]string{"KSQUAD_RUN_TTL_SECONDS": "soon", "KSQUAD_RUN_TTL_SWEEP_SECONDS": "-5"}
		cfg := ReaperConfigFromEnv(func(k string) string { return env[k] })
		if cfg.DefaultTTL != DefaultRunTTL || cfg.Interval != DefaultRunTTLSweepInterval {
			t.Fatalf("got %+v, want defaults", cfg)
		}
	})
}
