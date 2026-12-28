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

package a2a_test

import (
	"context"
	"sync"
	"testing"

	clienta2a "github.com/K8squad/K8squad/internal/a2a"
	"github.com/K8squad/K8squad/internal/execmemdispatch"
	"github.com/K8squad/K8squad/internal/execmemory"
	wire "github.com/K8squad/K8squad/pkg/a2a"
)

// lifecycleMem captures what the execution-memory seam receives when the a2a
// dispatch core (Submit → follow → OnSpawn/OnDone) drives it end-to-end. It is
// mutated on the follow goroutine, so it is mutex-guarded for the -race gate
// (the event-relay job runs -race); reads happen after d.Wait() has joined.
type lifecycleMem struct {
	mu      sync.Mutex
	resumes []execmemory.Scope
	records []execmemory.Entry
	scopes  []execmemory.Scope
}

func (m *lifecycleMem) Record(_ context.Context, s execmemory.Scope, e execmemory.Entry) (execmemory.EntryRef, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.records = append(m.records, e)
	m.scopes = append(m.scopes, s)
	return "ref", nil
}

func (m *lifecycleMem) Resume(_ context.Context, s execmemory.Scope, _ string) (*execmemory.Checkpoint, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.resumes = append(m.resumes, s)
	return nil, nil
}

func (m *lifecycleMem) Recall(context.Context, execmemory.Query) ([]execmemory.Entry, error) {
	return nil, nil
}
func (m *lifecycleMem) Search(context.Context, execmemory.Scope, string, int) ([]execmemory.Hit, error) {
	return nil, execmemory.ErrUnsupported
}
func (m *lifecycleMem) Trace(context.Context, execmemory.NodeRef, execmemory.TraceSpec) (execmemory.Subgraph, error) {
	return execmemory.Subgraph{}, execmemory.ErrUnsupported
}

func (m *lifecycleMem) find(k execmemory.EntryKind) (execmemory.Entry, execmemory.Scope, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i, e := range m.records {
		if e.Kind == k {
			return e, m.scopes[i], true
		}
	}
	return execmemory.Entry{}, execmemory.Scope{}, false
}

// TestExecMemSeamDrivenThroughDispatch is the ISI-8644 guard: it proves the
// execution-memory seam is exercised THROUGH the operator's real agent-dispatch
// path — the same a2a.Dispatcher Submit→follow→OnSpawn→OnDone core cmd/operator
// wires — not merely by calling the port directly (the gap ISI-8604 left). A
// run dispatched over a real EngineTransport (fakeShim) to a clean Completed
// terminal must land: a resume-first read on the Run-UID session anchor, a
// progress record on the fresh lap, and a succeeded settle on that lap.
func TestExecMemSeamDrivenThroughDispatch(t *testing.T) {
	fs := &fakeShim{
		autoClose: true,
		terminal:  wire.Status{State: wire.TaskCompleted, LastSeq: 2},
		events: []wire.Event{
			statusEvent(1, wire.TaskWorking),
			statusEvent(2, wire.TaskCompleted),
		},
	}
	mem := &lifecycleMem{}
	lc := execmemdispatch.New(mem, execmemdispatch.OperatorActor)

	d := &clienta2a.Dispatcher{
		Client: clienta2a.New(clienta2a.NewEngineTransport(fs)),
		Builder: func(_ context.Context, a2aTaskID, _ string) (wire.Task, error) {
			return wire.Task{A2ATaskID: a2aTaskID, WorkItemID: "wi-1"}, nil
		},
		// The operator wires exactly these two hooks (cmd/operator/main.go):
		// OnSpawn = the seam's resume+progress, OnDone composes the durable
		// settle marker with the seam's RecordSettle.
		OnSpawn: lc.OnSpawn,
		OnDone: func(a2aTaskID, runID string, res clienta2a.Result, err error) {
			lc.RecordSettle(a2aTaskID, runID, clienta2a.SettleOutcome(res, err), res.Status.Reason)
		},
	}

	if err := d.Submit(context.Background(), "run-7#lap1", "run-7"); err != nil {
		t.Fatalf("Submit: %v", err)
	}
	d.Wait() // join the follow goroutine: OnSpawn + OnDone have both run

	// Resume-first on the stable Run-UID session anchor.
	if len(mem.resumes) != 1 {
		t.Fatalf("resume calls = %d, want 1 (resume-first on spawn)", len(mem.resumes))
	}
	if mem.resumes[0].Session != "run-7" {
		t.Errorf("resume session = %q, want run-7", mem.resumes[0].Session)
	}

	// Progress on the fresh dispatch lap.
	prog, progScope, ok := mem.find(execmemory.KindProgress)
	if !ok {
		t.Fatalf("no progress recorded through the dispatch path; records = %+v", mem.records)
	}
	if prog.Actor != execmemdispatch.OperatorActor {
		t.Errorf("progress actor = %q, want %q", prog.Actor, execmemdispatch.OperatorActor)
	}
	if progScope.Session != "run-7" || progScope.Run != "run-7#lap1" {
		t.Errorf("progress scope = %+v, want session run-7 run run-7#lap1", progScope)
	}

	// Succeeded settle on that lap.
	settle, settleScope, ok := mem.find(execmemory.KindSettle)
	if !ok {
		t.Fatalf("no settle recorded through the dispatch path; records = %+v", mem.records)
	}
	if settleScope.Run != "run-7#lap1" {
		t.Errorf("settle run = %q, want run-7#lap1", settleScope.Run)
	}
	body, _ := settle.Body.(map[string]any)
	if body["state"] != "succeeded" {
		t.Errorf("settle body = %+v, want state succeeded", settle.Body)
	}
}

// TestExecMemSeamNilIsInertThroughDispatch proves an unconfigured operator (nil
// seam) drives dispatch byte-for-byte unchanged: the real follow still settles,
// no hook panics, nothing is recorded.
func TestExecMemSeamNilIsInertThroughDispatch(t *testing.T) {
	fs := &fakeShim{
		autoClose: true,
		terminal:  wire.Status{State: wire.TaskCompleted, LastSeq: 1},
		events:    []wire.Event{statusEvent(1, wire.TaskCompleted)},
	}
	lc := execmemdispatch.New(nil, execmemdispatch.OperatorActor) // unconfigured

	var settled bool
	d := &clienta2a.Dispatcher{
		Client: clienta2a.New(clienta2a.NewEngineTransport(fs)),
		Builder: func(_ context.Context, a2aTaskID, _ string) (wire.Task, error) {
			return wire.Task{A2ATaskID: a2aTaskID}, nil
		},
		OnSpawn: lc.OnSpawn,
		OnDone: func(a2aTaskID, runID string, res clienta2a.Result, err error) {
			lc.RecordSettle(a2aTaskID, runID, clienta2a.SettleOutcome(res, err), res.Status.Reason)
			settled = true
		},
	}
	if err := d.Submit(context.Background(), "run-8", "run-8"); err != nil {
		t.Fatalf("Submit: %v", err)
	}
	d.Wait()
	if !settled {
		t.Fatal("OnDone did not run with a nil seam — dispatch lifecycle altered")
	}
}
