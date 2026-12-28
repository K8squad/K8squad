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

package execmemdispatch_test

import (
	"context"
	"errors"
	"testing"

	"github.com/K8squad/K8squad/internal/execmemdispatch"
	"github.com/K8squad/K8squad/internal/execmemory"
)

// recordingMem is an execmemory.ExecutionMemory double that captures the
// lifecycle calls the hook makes, so a test asserts the ADR-0006 §2 keyset and
// §3 kinds without a live server. recordErr forces every Record to fail, to
// prove the best-effort posture.
type recordingMem struct {
	resumes   []resumeCall
	records   []recordCall
	recordErr error
}

type resumeCall struct {
	scope execmemory.Scope
	actor string
}

type recordCall struct {
	scope execmemory.Scope
	entry execmemory.Entry
}

func (m *recordingMem) Record(_ context.Context, s execmemory.Scope, e execmemory.Entry) (execmemory.EntryRef, error) {
	m.records = append(m.records, recordCall{s, e})
	if m.recordErr != nil {
		return "", m.recordErr
	}
	return "ref-1", nil
}

func (m *recordingMem) Resume(_ context.Context, s execmemory.Scope, actor string) (*execmemory.Checkpoint, error) {
	m.resumes = append(m.resumes, resumeCall{s, actor})
	return nil, nil
}

func (m *recordingMem) Recall(context.Context, execmemory.Query) ([]execmemory.Entry, error) {
	return nil, nil
}

func (m *recordingMem) Search(context.Context, execmemory.Scope, string, int) ([]execmemory.Hit, error) {
	return nil, execmemory.ErrUnsupported
}

func (m *recordingMem) Trace(context.Context, execmemory.NodeRef, execmemory.TraceSpec) (execmemory.Subgraph, error) {
	return execmemory.Subgraph{}, execmemory.ErrUnsupported
}

func (m *recordingMem) recordOfKind(k execmemory.EntryKind) (recordCall, bool) {
	for _, r := range m.records {
		if r.entry.Kind == k {
			return r, true
		}
	}
	return recordCall{}, false
}

// TestOnSpawnResumesAndRecordsProgress proves the spawn hook reads the newest
// checkpoint on the session anchor (runID) and records a progress entry keyed on
// the fresh dispatch lap (a2aTaskID → Scope.Run), under the operator actor.
func TestOnSpawnResumesAndRecordsProgress(t *testing.T) {
	mem := &recordingMem{}
	lc := execmemdispatch.New(mem, execmemdispatch.OperatorActor)

	lc.OnSpawn("run-1#lap1", "run-1")

	if len(mem.resumes) != 1 {
		t.Fatalf("resume calls = %d, want 1", len(mem.resumes))
	}
	if mem.resumes[0].actor != execmemdispatch.OperatorActor {
		t.Errorf("resume actor = %q, want %q", mem.resumes[0].actor, execmemdispatch.OperatorActor)
	}
	if mem.resumes[0].scope.Session != "run-1" {
		t.Errorf("resume session = %q, want run-1 (the Run UID anchor)", mem.resumes[0].scope.Session)
	}

	prog, ok := mem.recordOfKind(execmemory.KindProgress)
	if !ok {
		t.Fatalf("no progress record; records = %+v", mem.records)
	}
	if prog.entry.Actor != execmemdispatch.OperatorActor {
		t.Errorf("progress actor = %q, want %q", prog.entry.Actor, execmemdispatch.OperatorActor)
	}
	if prog.scope.Session != "run-1" || prog.scope.Run != "run-1#lap1" {
		t.Errorf("progress scope = %+v, want session run-1 run run-1#lap1", prog.scope)
	}
}

// TestRecordSettleAnchorsOnLap proves settle is recorded as an outcome on the
// ephemeral run anchor, carrying the terminal state and detail.
func TestRecordSettleAnchorsOnLap(t *testing.T) {
	mem := &recordingMem{}
	lc := execmemdispatch.New(mem, execmemdispatch.OperatorActor)

	lc.RecordSettle("run-2#lap3", "run-2", "succeeded", "")

	settle, ok := mem.recordOfKind(execmemory.KindSettle)
	if !ok {
		t.Fatalf("no settle record; records = %+v", mem.records)
	}
	if settle.scope.Session != "run-2" || settle.scope.Run != "run-2#lap3" {
		t.Errorf("settle scope = %+v, want session run-2 run run-2#lap3", settle.scope)
	}
	body, _ := settle.entry.Body.(map[string]any)
	if body["state"] != "succeeded" {
		t.Errorf("settle body = %+v, want state succeeded", settle.entry.Body)
	}
	if _, hasDetail := body["detail"]; hasDetail {
		t.Errorf("empty detail must be omitted, got %+v", body)
	}
}

// TestRecordSettleKeepsDetail proves a non-empty detail (engine reason / follow
// error text) is carried through.
func TestRecordSettleKeepsDetail(t *testing.T) {
	mem := &recordingMem{}
	lc := execmemdispatch.New(mem, execmemdispatch.OperatorActor)

	lc.RecordSettle("run-3", "run-3", "failed", "boom")

	settle, _ := mem.recordOfKind(execmemory.KindSettle)
	body, _ := settle.entry.Body.(map[string]any)
	if body["detail"] != "boom" {
		t.Errorf("settle detail = %v, want boom", body["detail"])
	}
}

// TestNilAndUnconfiguredAreNoop proves a nil port (the unconfigured-deployment
// shape FromEnv returns) leaves both hooks inert — no panic, no requirement.
func TestNilAndUnconfiguredAreNoop(t *testing.T) {
	// Nil receiver.
	var nilLC *execmemdispatch.Lifecycle
	nilLC.OnSpawn("t", "r")
	nilLC.RecordSettle("t", "r", "succeeded", "")

	// Nil port (what FromEnv yields when MEMKEYS_* is unset).
	lc := execmemdispatch.New(nil, execmemdispatch.OperatorActor)
	lc.OnSpawn("t", "r")
	lc.RecordSettle("t", "r", "succeeded", "")

	// FromEnv with an empty environment is the real unconfigured path.
	fromEnv := execmemdispatch.FromEnv(func(string) string { return "" }, execmemdispatch.OperatorActor)
	fromEnv.OnSpawn("t", "r")
	fromEnv.RecordSettle("t", "r", "succeeded", "")
}

// TestRecordIsBestEffort proves a port that errors on every Record never panics
// and never surfaces — execution memory is augmentation, not the critical path.
func TestRecordIsBestEffort(t *testing.T) {
	mem := &recordingMem{recordErr: errors.New("memkeys down")}
	lc := execmemdispatch.New(mem, execmemdispatch.OperatorActor)

	lc.OnSpawn("run-4#lap1", "run-4")
	lc.RecordSettle("run-4#lap1", "run-4", "failed", "x")

	if len(mem.records) == 0 {
		t.Error("expected Record attempts even though they failed")
	}
}
