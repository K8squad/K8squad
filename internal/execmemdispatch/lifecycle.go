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

// Package execmemdispatch wires the frozen MemKeys execution-memory seam
// (internal/execmemory, ADR-0006 / ISI-8603) into the operator's agent-dispatch
// lifecycle (ISI-8644). It is the K8squad analog of ContentRemixer's awaitActor
// execMemHook (ISI-8605): a thin, best-effort, nil-safe bracket around the a2a
// Dispatcher's spawn→terminal core.
//
// The seam is OPTIONAL and augmentation-only. A nil Lifecycle, a nil port, or an
// unconfigured deployment (MEMKEYS_* unset → execmemory.FromEnv returns nil) all
// collapse to a no-op, so dispatch behaves exactly as before. Every record is
// best-effort: a MemKeys outage is logged at debug and swallowed — execution
// memory is never on the run's critical path.
//
// Scope keyset (ADR-0006 §2), fixed by the identifiers the a2a core exposes:
//   - Session = runID     — the Run UID, stable across re-drive/reattach: the
//     resume anchor (entity.service).
//   - Run     = a2aTaskID — the per-lap dispatch key (runID or runID#lapN),
//     fresh every dispatch: the ephemeral run anchor (entity.run).
//
// The logical actor (ADR-0006 §4, fact.subject exec:<actor>) is the operator
// itself: it persists ITS OWN memory of the runs it drives. The work-item
// binding is left to the server to enrich from the authenticated principal; the
// a2a spawn/terminal hooks carry only the run identifiers.
package execmemdispatch

import (
	"context"
	"log/slog"

	"github.com/K8squad/K8squad/internal/execmemory"
)

// OperatorActor is the logical actor (ADR-0006 §4 fact.subject discriminator,
// exec:<actor>) under which the operator records the runs it drives. It matches
// the MEMKEYS_SUBJECT default the seam is wired with (execmemory.FromEnv's
// defaultSubject), so writes and reads agree on the subject (ISI-8644).
const OperatorActor = "operator"

// Lifecycle brackets one dispatch lap's execution memory: a resume-first read
// plus a progress record on spawn, and an outcome record on terminal. Its zero
// value and a nil receiver are inert, so callers never need a nil-check.
type Lifecycle struct {
	mem   execmemory.ExecutionMemory
	actor string
	log   *slog.Logger
}

// New builds a Lifecycle over the given execution-memory port and logical actor.
// A nil port (or an empty actor) yields an inert hook whose methods no-op.
func New(mem execmemory.ExecutionMemory, actor string) *Lifecycle {
	return &Lifecycle{mem: mem, actor: actor}
}

// FromEnv builds a Lifecycle from the shared MEMKEYS_* environment via
// execmemory.FromEnv. When the env is unconfigured (base URL / secret / company
// id absent) the port is nil and the returned Lifecycle is a pure no-op, so an
// operator without the MemKeys wiring behaves exactly as before. actor is used
// both as the JWT subject default and as the exec:<actor> discriminator.
func FromEnv(getenv func(string) string, actor string) *Lifecycle {
	if m := execmemory.FromEnv(getenv, actor); m != nil {
		return New(m, actor)
	}
	// Store a true nil interface (not a typed-nil *MemKeys) so enabled() short-
	// circuits every call for an unconfigured deployment.
	return New(nil, actor)
}

// WithLogger sets the structured logger used for best-effort misses (defaults to
// slog.Default()). It returns the receiver for chaining and is nil-safe.
func (l *Lifecycle) WithLogger(log *slog.Logger) *Lifecycle {
	if l != nil {
		l.log = log
	}
	return l
}

func (l *Lifecycle) enabled() bool {
	return l != nil && l.mem != nil && l.actor != ""
}

func (l *Lifecycle) logger() *slog.Logger {
	if l != nil && l.log != nil {
		return l.log
	}
	return slog.Default()
}

// OnSpawn is the a2a.Dispatcher.OnSpawn hook. It runs resume-first (ADR-0006 §5:
// recover the newest checkpoint for continuity on a (re)dispatched run) and then
// records a progress entry anchored on the fresh dispatch lap (ADR-0006 §3). Its
// signature matches the Dispatcher.OnSpawn field so it binds as a method value.
func (l *Lifecycle) OnSpawn(a2aTaskID, runID string) {
	if !l.enabled() {
		return
	}
	ctx := context.Background()

	// Resume-first: informational on this control-plane path (the agent, not the
	// operator, is suspend/resumed), it threads continuity through the seam.
	if cp, err := l.mem.Resume(ctx, execmemory.Scope{Session: runID}, l.actor); err != nil {
		l.miss("resume", runID, err)
	} else if cp != nil {
		l.logger().Info("execmem resumed prior checkpoint",
			slog.String("actor", l.actor), slog.String("run.id", runID),
			slog.String("ref", string(cp.Ref)), slog.Time("eventTime", cp.EventTime))
	}

	_, err := l.mem.Record(ctx, l.scope(runID, a2aTaskID), execmemory.Entry{
		Kind:  execmemory.KindProgress,
		Actor: l.actor,
		Body: map[string]any{
			"phase":     "spawned",
			"runId":     runID,
			"a2aTaskId": a2aTaskID,
		},
	})
	l.miss("spawn", runID, err)
}

// RecordSettle records the terminal outcome of a dispatch lap (ADR-0006 §3
// settle), anchored on the same ephemeral run as the progress entry. outcome is
// the a2a.SettleOutcome string (succeeded | failed | follow_error); detail is
// the engine status reason or follow error text, omitted when empty.
func (l *Lifecycle) RecordSettle(a2aTaskID, runID, outcome, detail string) {
	if !l.enabled() {
		return
	}
	body := map[string]any{
		"state":     outcome,
		"runId":     runID,
		"a2aTaskId": a2aTaskID,
	}
	if detail != "" {
		body["detail"] = detail
	}
	_, err := l.mem.Record(context.Background(), l.scope(runID, a2aTaskID), execmemory.Entry{
		Kind:  execmemory.KindSettle,
		Actor: l.actor,
		Body:  body,
	})
	l.miss("settle", runID, err)
}

// scope maps the run identifiers onto the ADR-0006 §2 keyset.
func (l *Lifecycle) scope(runID, a2aTaskID string) execmemory.Scope {
	return execmemory.Scope{Session: runID, Run: a2aTaskID}
}

// miss logs a best-effort memory failure and returns — never propagated, because
// execution memory is augmentation and a MemKeys outage must not fail a run.
func (l *Lifecycle) miss(op, runID string, err error) {
	if err == nil {
		return
	}
	l.logger().Debug("execmem lifecycle record missed (best-effort)",
		slog.String("op", op), slog.String("actor", l.actor),
		slog.String("run.id", runID), slog.Any("error", err))
}
