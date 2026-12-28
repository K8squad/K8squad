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

package a2a

import (
	"context"
	"fmt"
	"sync"

	wire "github.com/K8squad/K8squad/pkg/a2a"
)

// TaskBuilder resolves the deterministic A2A Task for a Run from its identifiers
// plus the resolved Agent Card + run context (envelope, fence token, model
// route — §3 V1). It is the seam between coord's id-only dispatch port and the
// full Task the wire needs; the reconciler supplies it so this package stays
// free of coord / DB dependencies. It MUST be deterministic on (a2aTaskID,
// runID) — the same inputs rebuild the same Task so a re-drive reattaches (C1).
type TaskBuilder func(ctx context.Context, a2aTaskID, runID string) (wire.Task, error)

// Dispatcher adapts the A2A Client to the coord.TaskDispatcher port (§10.1,
// stories 3.5 + 5.1): the drop-in replacement for the nil ledger-only
// dispatcher (pkg/coord). Submit builds the task, submits it over A2A, and
// follows the SSE stream to the Sink in the BACKGROUND so the reconcile step
// returns once the task is accepted — dispatch STARTS execution, it does not
// block the reconciler until the task settles. It is idempotent on a2aTaskID via
// the transport's reattach (C1); ProdEffects additionally gates it once per task
// via the coord.a2a_dispatch marker.
//
// Dispatcher satisfies coord.TaskDispatcher structurally (Submit(ctx, a2aTaskID,
// runID) error); it does not import coord, keeping the dependency one-way.
type Dispatcher struct {
	// Client is the A2A caller over the chosen transport.
	Client *Client
	// Builder resolves the Task for a Run (required).
	Builder TaskBuilder
	// Sink receives the followed task's SSE events (run_events). Nil discards.
	Sink EventSink
	// SinkFor, when set, resolves the event sink per followed Run instead of
	// the static Sink. The operator's TelemetrySink decorates the run-event
	// path with per-Run labels (Run/Agent — plan §2.4), which one process-wide
	// Sink cannot carry: set SinkFor to wrap each Run's sink with its own
	// labels. Nil falls back to Sink for every Run.
	SinkFor func(runID string) EventSink
	// OnDone, if set, is invoked with the terminal Result (or follow error) when
	// a background follow completes — the seam for run-status settlement and
	// usage metering. It runs on the follow goroutine. It carries the a2aTaskID
	// (the per-lap dispatch key, run_id or run_id#lapN) alongside the runID so
	// the durable follow-settlement marker (ADR-0020, ISI-4348) keys the exact
	// lap that settled, not just the run.
	OnDone func(a2aTaskID, runID string, res Result, err error)

	// OnSpawn, if set, is invoked the moment a dispatch lap is accepted by the
	// shim (after Begin, before the SSE follow) — the symmetric spawn-side seam
	// to OnDone (ISI-8644). Like OnDone it runs on the background follow
	// goroutine, so it is OFF Submit's critical path: a slow hook never delays
	// dispatch returning once the task is accepted. It carries the same
	// (a2aTaskID, runID) pair OnDone does, so a consumer can bracket the lap's
	// lifecycle (spawn → terminal) keyed on the exact lap. The operator wires it
	// to the MemKeys execution-memory seam (resume-first + progress-on-spawn);
	// a nil hook leaves dispatch byte-for-byte unchanged.
	OnSpawn func(a2aTaskID, runID string)

	follows sync.WaitGroup

	// followsMu guards live, the per-run in-flight follow count. It is the
	// liveness oracle backing IsFollowing (ADR-0020 §2.3, ISI-4348-S2): the
	// restart-safe reaper reaps a settled run-owned pod only when NO live follow
	// exists for it in THIS process. A run may have more than one concurrent lap
	// in flight (a re-drive reattaches, C1), so this is a count, not a bool —
	// the run is following until the LAST lap's follow goroutine returns.
	followsMu sync.Mutex
	live      map[string]int
}

// Submit builds the task for (a2aTaskID, runID), submits it over A2A, and spawns
// a background follow that streams SSE to the Sink and settles via OnDone. It
// returns once the shim accepts the task (or fails to). The follow runs on a
// context detached from ctx (context.WithoutCancel) so the reconciler returning
// does not truncate an in-flight Run.
func (d *Dispatcher) Submit(ctx context.Context, a2aTaskID, runID string) error {
	if d.Client == nil {
		return fmt.Errorf("a2a: Dispatcher requires a Client")
	}
	if d.Builder == nil {
		return fmt.Errorf("a2a: Dispatcher requires a Builder")
	}
	task, err := d.Builder(ctx, a2aTaskID, runID)
	if err != nil {
		return fmt.Errorf("a2a: build task for run %s: %w", runID, err)
	}
	if task.A2ATaskID == "" {
		task.A2ATaskID = a2aTaskID
	}

	bg := context.WithoutCancel(ctx)
	sess, err := d.Client.Begin(bg, task)
	if err != nil {
		return err
	}

	d.follows.Add(1)
	d.followEnter(runID)
	go func() {
		defer d.follows.Done()
		// followLeave runs AFTER OnDone so IsFollowing stays true for the whole
		// settlement write: the reaper must never observe "settled AND not
		// following" for a run whose OnDone is mid-flight (that window is
		// exactly the leak the marker+oracle close together — ADR-0020 §2.3).
		defer d.followLeave(runID)
		// ISI-8644: the spawn-side seam fires here — the task is accepted
		// (Begin returned) but the SSE follow has not started — so progress is
		// recorded as soon as execution begins, on the background goroutine
		// rather than Submit's critical path. nil hook => no-op.
		if d.OnSpawn != nil {
			d.OnSpawn(a2aTaskID, runID)
		}
		res, ferr := d.Client.Follow(bg, sess, d.sinkFor(runID))
		if d.OnDone != nil {
			d.OnDone(a2aTaskID, runID, res, ferr)
		}
	}()
	return nil
}

// followEnter records one more live follow goroutine for runID.
func (d *Dispatcher) followEnter(runID string) {
	d.followsMu.Lock()
	defer d.followsMu.Unlock()
	if d.live == nil {
		d.live = make(map[string]int)
	}
	d.live[runID]++
}

// followLeave records one fewer live follow for runID, dropping the key at zero
// so IsFollowing's map does not grow without bound across a long-lived process.
func (d *Dispatcher) followLeave(runID string) {
	d.followsMu.Lock()
	defer d.followsMu.Unlock()
	if d.live[runID] <= 1 {
		delete(d.live, runID)
		return
	}
	d.live[runID]--
}

// IsFollowing reports whether a live follow goroutine exists for runID in THIS
// process — the ADR-0020 §2.3 liveness oracle. It is true from the moment
// Submit spawns the follow until that follow's OnDone returns; false after a
// restart (the map starts empty, so every prior follow reads as not-live). The
// restart-safe reaper (ISI-4348-S2) reaps a settled run-owned pod ONLY when this
// returns false: settled ⇒ the follow reached completion, and not-following ⇒
// no follow is in flight here, so the agent is finished and the pod is safe to
// reap.
func (d *Dispatcher) IsFollowing(runID string) bool {
	d.followsMu.Lock()
	defer d.followsMu.Unlock()
	return d.live[runID] > 0
}

// Wait blocks until every in-flight background follow finishes. It is the
// graceful-shutdown / test barrier; the controller calls it on drain so a Run's
// SSE is fully flushed to run_events before the process exits.
func (d *Dispatcher) Wait() { d.follows.Wait() }

// SettleOutcome maps a completed follow onto its durable follow-settlement
// outcome (ADR-0020 §2.1). The three results are exactly the closed set the
// coord marker's CHECK admits — 'succeeded' | 'failed' | 'follow_error' (keep in
// lockstep with coord.SettleOutcome* and migration 0019):
//   - a follow ERROR is 'follow_error': an SSE/transport failure is NOT proof the
//     agent finished, so the OnDone release path leaves the pod in place — but
//     the durable marker still records that the follow ended, so the S2 reaper is
//     not blind to it.
//   - a clean terminal follow is 'succeeded' iff the task reached Completed, and
//     'failed' for every other terminal state (failed/canceled).
func SettleOutcome(res Result, followErr error) string {
	if followErr != nil {
		return "follow_error"
	}
	if res.Status.State == wire.TaskCompleted {
		return "succeeded"
	}
	return "failed"
}

func (d *Dispatcher) sink() EventSink {
	if d.Sink == nil {
		return DiscardSink
	}
	return d.Sink
}

// sinkFor resolves the follow sink for one Run: SinkFor when set (per-Run
// labels), else the static sink()/DiscardSink default.
func (d *Dispatcher) sinkFor(runID string) EventSink {
	if d.SinkFor != nil {
		return d.SinkFor(runID)
	}
	return d.sink()
}
