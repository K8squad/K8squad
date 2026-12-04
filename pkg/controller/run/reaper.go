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
	"fmt"
	"strconv"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	api "github.com/K8squad/K8squad/api/v1alpha1"
)

// The terminal-run TTL reaper (ISI-8195 — the durable, product-side fix for
// ISI-8174 Option 1).
//
// WHY A SEPARATE RUNNABLE, NOT PART OF Reconcile: the status projector writes
// ONLY status and terminal phases are absorbing — it deliberately never
// requeues a terminal Run — so a TTL check folded into Reconcile would have to
// requeue every terminal Run forever just to make time pass. Kubernetes itself
// solves this the same way (the ttl-after-finished controller is a separate
// controller in kube-controller-manager, not part of the Job controller): the
// reaper is its own manager Runnable, leader-gated like every other component,
// sweeping on a ticker instead of per-object requeues.
//
// WHY IT MATTERS: terminal runs.ksquad.io are otherwise immortal in etcd, and
// their unbounded accumulation is what took the shared test cluster's control
// plane down for 20h+ (ISI-8171: 3712 runs, ~24 MB, 6.6 s full-range LISTs
// starving etcd's apply loop past the leader-election lease deadline). The
// ISI-8174 DevOps stopgap (deploy/overlays/k8squad-test/ksquad-run-gc) bounds
// the same population with an hourly CronJob; this reaper moves the mechanism
// into the product so the stopgap can eventually be removed.
//
// DELETION SAFETY: terminal Runs carry no finalizers and no ownerReferences
// (verified on live CRs during ISI-8174), so a delete is immediate and
// cascades nothing. The Run CR is a projection handle, not the record of
// truth — work items, artifacts and the phase history all live in the
// coordination Postgres (ADR-001; the WS-2 phase journal ISI-5749 keeps the
// reconstructable timeline), so reaping a terminal Run deletes no history.
// Non-terminal Runs (Pending/Claiming/Running/Paused/Canceling) are NEVER
// touched regardless of age — the exact invariant the stopgap held.

// DefaultRunTTL is how long a terminal Run without a per-run annotation
// override may linger before the reaper deletes it. 24h mirrors the retention
// the ISI-8174 stopgap already enforces on the shared test cluster
// (RETENTION_HOURS=24), so enabling the reaper moves the mechanism
// product-side without changing effective retention.
const DefaultRunTTL = 24 * time.Hour

// DefaultRunTTLSweepInterval is the reaper's sweep period. 15 min keeps the
// worst-case terminal-Run overstay at TTL+15m for the cost of one cached
// informer LIST per sweep — the same shape the active-runs health gauge
// already performs per scrape.
const DefaultRunTTLSweepInterval = 15 * time.Minute

// runTTLListLimit bounds each page of the sweep LIST so a large backlog (the
// very situation the reaper exists to clear) never forces one giant etcd
// range read — the anti-pattern that caused ISI-8171.
const runTTLListLimit = 500

// ReaperConfig carries the reaper's operator-level knobs, read once at
// startup; a rollout is the deliberate way to change fleet-wide retention.
type ReaperConfig struct {
	// DefaultTTL is the retention applied to terminal Runs without an
	// annotation override. Non-positive disables default reaping
	// (annotation overrides still apply) — the escape hatch for clusters
	// that must keep every Run.
	DefaultTTL time.Duration
	// Interval is the sweep period. Non-positive falls back to
	// DefaultRunTTLSweepInterval.
	Interval time.Duration
}

// ReaperConfigFromEnv reads KSQUAD_RUN_TTL_SECONDS (default retention in
// seconds; 0 or negative disables default reaping) and
// KSQUAD_RUN_TTL_SWEEP_SECONDS (sweep period in seconds). Invalid values log
// and keep the default: retention misconfiguration must not take the operator
// down.
func ReaperConfigFromEnv(getenv func(string) string) ReaperConfig {
	cfg := ReaperConfig{DefaultTTL: DefaultRunTTL, Interval: DefaultRunTTLSweepInterval}
	if raw := getenv("KSQUAD_RUN_TTL_SECONDS"); raw != "" {
		if secs, err := strconv.Atoi(raw); err == nil {
			cfg.DefaultTTL = time.Duration(secs) * time.Second
		} else {
			ctrl.Log.Info("invalid KSQUAD_RUN_TTL_SECONDS; keeping default", "value", raw, "default", DefaultRunTTL.String())
		}
	}
	if raw := getenv("KSQUAD_RUN_TTL_SWEEP_SECONDS"); raw != "" {
		if secs, err := strconv.Atoi(raw); err == nil && secs > 0 {
			cfg.Interval = time.Duration(secs) * time.Second
		} else {
			ctrl.Log.Info("invalid KSQUAD_RUN_TTL_SWEEP_SECONDS; keeping default", "value", raw, "default", DefaultRunTTLSweepInterval.String())
		}
	}
	return cfg
}

// +kubebuilder:rbac:groups=ksquad.io,resources=runs,verbs=list;delete

// Reaper garbage-collects terminal runs.ksquad.io past their TTL. The marker
// above is the reaper's own cluster-wide grant: the sweep LISTs Runs
// cluster-wide and deletes the terminal ones (see Sweep).
type Reaper struct {
	client.Client

	// Clock is the sweep's time source; tests pin it. Nil means time.Now.
	Clock func() time.Time
	// DefaultTTL is the retention applied to terminal Runs without an
	// annotation override (ksquad.io/run-ttl-seconds). Non-positive disables
	// default reaping; annotation overrides still apply.
	DefaultTTL time.Duration
	// Interval is the sweep period; non-positive falls back to
	// DefaultRunTTLSweepInterval.
	Interval time.Duration
}

// Start implements manager.Runnable: an immediate first sweep (backlog
// hygiene — clear whatever accumulated while the operator was down, the
// ISI-8171 shape), then one sweep per Interval until the manager context
// ends. Sweep errors are logged and retried on the next tick, never returned:
// a transient apiserver stall must not crash the operator.
func (r *Reaper) Start(ctx context.Context) error {
	interval := r.Interval
	if interval <= 0 {
		interval = DefaultRunTTLSweepInterval
	}
	if deleted, err := r.Sweep(ctx); err != nil {
		ctrl.Log.Error(err, "terminal-run TTL reaper: initial sweep failed")
	} else if deleted > 0 {
		ctrl.Log.Info("terminal-run TTL reaper: initial sweep", "deleted", deleted)
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if deleted, err := r.Sweep(ctx); err != nil {
				ctrl.Log.Error(err, "terminal-run TTL reaper: sweep failed")
			} else if deleted > 0 {
				ctrl.Log.Info("terminal-run TTL reaper: sweep", "deleted", deleted)
			}
		}
	}
}

// Sweep deletes every terminal Run past its TTL and returns how many it
// deleted. It LISTs paginated (runTTLListLimit per page) so a backlog never
// becomes one giant range read, skips non-terminal Runs unconditionally, and
// treats a per-object delete failure as log-and-continue so one wedged Run
// cannot abort the sweep.
func (r *Reaper) Sweep(ctx context.Context) (int, error) {
	now := time.Now()
	if r.Clock != nil {
		now = r.Clock()
	}
	deleted := 0
	continueToken := ""
	for {
		var list api.RunList
		opts := []client.ListOption{client.Limit(runTTLListLimit)}
		if continueToken != "" {
			opts = append(opts, client.Continue(continueToken))
		}
		if err := r.List(ctx, &list, opts...); err != nil {
			return deleted, fmt.Errorf("list runs for TTL sweep: %w", err)
		}
		for i := range list.Items {
			run := &list.Items[i]
			if !isTerminalRunPhase(run.Status.Phase) {
				continue
			}
			ttl, reap := r.ttlFor(run)
			if !reap {
				continue
			}
			if now.Sub(run.CreationTimestamp.Time) < ttl {
				continue
			}
			if err := r.Delete(ctx, run, client.PropagationPolicy(metav1.DeletePropagationBackground)); err != nil {
				if apierrors.IsNotFound(err) {
					continue // deleted between LIST and DELETE — fine.
				}
				ctrl.Log.Error(err, "terminal-run TTL reaper: delete failed", "run", client.ObjectKeyFromObject(run))
				continue
			}
			deleted++
		}
		continueToken = list.Continue
		if continueToken == "" {
			return deleted, nil
		}
	}
}

// ttlFor resolves a Run's retention: the per-run annotation
// (ksquad.io/run-ttl-seconds; 0 opts the Run out entirely — the keep-forever
// escape hatch for audit-sensitive Runs) wins when present, else the operator
// DefaultTTL. reap=false means "do not delete this Run". An unparseable or
// negative annotation is logged and falls back to the default: retention is
// hygiene, not correctness — fail open, never wedge the sweep.
func (r *Reaper) ttlFor(run *api.Run) (ttl time.Duration, reap bool) {
	if raw, present := run.Annotations[api.RunTTLSecondsAnnotation]; present {
		secs, err := strconv.Atoi(raw)
		switch {
		case err != nil:
			ctrl.Log.Info("terminal-run TTL reaper: unparseable annotation; using default",
				"annotation", api.RunTTLSecondsAnnotation, "value", raw, "run", client.ObjectKeyFromObject(run))
		case secs < 0:
			ctrl.Log.Info("terminal-run TTL reaper: negative annotation; using default",
				"annotation", api.RunTTLSecondsAnnotation, "value", raw, "run", client.ObjectKeyFromObject(run))
		case secs == 0:
			return 0, false
		default:
			return time.Duration(secs) * time.Second, true
		}
	}
	if r.DefaultTTL <= 0 {
		return 0, false
	}
	return r.DefaultTTL, true
}

// isTerminalRunPhase reports whether the Run has reached an absorbing
// end-state the reaper may collect. Pending/Claiming/Running/Paused/Canceling
// are live coordination state — never GC-able regardless of age.
func isTerminalRunPhase(p api.RunPhase) bool {
	switch p {
	case api.RunPhaseSucceeded, api.RunPhaseFailed, api.RunPhaseCancelled:
		return true
	default:
		return false
	}
}
