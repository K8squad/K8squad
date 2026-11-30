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
	"errors"
	"regexp"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"

	"github.com/K8squad/K8squad/internal/a2a"
)

// sqlmock's default matcher is a regexp, so every expected statement is
// QuoteMeta'd once here — the patterns stay literal substrings of the real SQL.
var (
	fmDispatchLookup = regexp.QuoteMeta("SELECT work_item_id::text FROM coord.a2a_dispatch WHERE a2a_task_id = $1")
	fmSummaryExists  = regexp.QuoteMeta("SELECT EXISTS (SELECT 1 FROM coord.comment WHERE work_item_id = $1::uuid AND run_id = $2::uuid AND kind = 'summary')")
	fmAssigneeAgent  = regexp.QuoteMeta("SELECT assignee_agent FROM coord.claim WHERE work_item_id = $1::uuid")
	fmAppendSummary  = regexp.QuoteMeta("INSERT INTO coord.comment (work_item_id, author_principal, body, kind, run_id)")
)

const (
	fmRun  = "11111111-1111-1111-1111-111111111111"
	fmWork = "22222222-2222-2222-2222-222222222222"
	fmTask = "11111111-1111-1111-1111-111111111111#lap2"
	fmBody = "Fixed the deadlock and added the retry budget accounting."
)

func newFinalMessageDB(t *testing.T) (sqlmock.Sqlmock, *FinalMessageRecoverer) {
	t.Helper()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return mock, &FinalMessageRecoverer{DB: db}
}

// A run that already carries its kind='summary' comment (the agent's taskio
// post, or a pre-crash mirror write) is recovered by definition: no fetch, no
// second summary — the exactly-one invariant stays intact.
func TestFinalMessageRecoverer_AlreadyDurableSkipsFetchAndWrite(t *testing.T) {
	mock, r := newFinalMessageDB(t)
	mock.ExpectQuery(fmDispatchLookup).WithArgs(fmTask).
		WillReturnRows(sqlmock.NewRows([]string{"work_item_id"}).AddRow(fmWork))
	mock.ExpectQuery(fmSummaryExists).WithArgs(fmWork, fmRun).
		WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(true))
	r.FetchTaskState = func(context.Context, string) (a2a.TaskState, error) {
		t.Fatal("fetch must not run when the summary is already durable")
		return a2a.TaskState{}, nil
	}

	if !r.Recover(context.Background(), fmTask, fmRun) {
		t.Fatal("an already-durable summary must report recovered")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

// The recoverable case end to end: no durable summary, the supervisor still
// holds the finished task, the fetch returns its deliverable message, and the
// replay lands as the run's ONE summary comment — agent-attributed, run-id
// stamped, the same sanctioned AppendSummary write the live mirror uses.
func TestFinalMessageRecoverer_FetchesAndReplaysDeliverable(t *testing.T) {
	mock, r := newFinalMessageDB(t)
	mock.ExpectQuery(fmDispatchLookup).WithArgs(fmTask).
		WillReturnRows(sqlmock.NewRows([]string{"work_item_id"}).AddRow(fmWork))
	mock.ExpectQuery(fmSummaryExists).WithArgs(fmWork, fmRun).
		WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(false))
	mock.ExpectQuery(fmAssigneeAgent).WithArgs(fmWork).
		WillReturnRows(sqlmock.NewRows([]string{"assignee_agent"}).AddRow("sam"))
	mock.ExpectQuery(fmAppendSummary).WithArgs(fmWork, "agent:sam", fmBody, fmRun).
		WillReturnRows(sqlmock.NewRows([]string{"created_at"}).AddRow(time.Now()))
	r.FetchTaskState = func(context.Context, string) (a2a.TaskState, error) {
		return a2a.TaskState{TaskID: fmTask, State: "completed", DeliverableText: fmBody, DeliverableSeq: 9}, nil
	}

	if !r.Recover(context.Background(), fmTask, fmRun) {
		t.Fatal("a fetched deliverable must report recovered")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

// Agent attribution falls back to run/<short id> when the checkout claim
// carries no assignee — the same downgrade the live mirror applies, never a
// failure.
func TestFinalMessageRecoverer_AuthorFallsBackToShortRunID(t *testing.T) {
	mock, r := newFinalMessageDB(t)
	mock.ExpectQuery(fmDispatchLookup).WithArgs(fmTask).
		WillReturnRows(sqlmock.NewRows([]string{"work_item_id"}).AddRow(fmWork))
	mock.ExpectQuery(fmSummaryExists).WithArgs(fmWork, fmRun).
		WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(false))
	mock.ExpectQuery(fmAssigneeAgent).WithArgs(fmWork).
		WillReturnRows(sqlmock.NewRows([]string{"assignee_agent"}).AddRow(nil))
	mock.ExpectQuery(fmAppendSummary).WithArgs(fmWork, "run/"+shortRunID(fmRun), fmBody, fmRun).
		WillReturnRows(sqlmock.NewRows([]string{"created_at"}).AddRow(time.Now()))
	r.FetchTaskState = func(context.Context, string) (a2a.TaskState, error) {
		return a2a.TaskState{TaskID: fmTask, State: "completed", DeliverableText: fmBody}, nil
	}

	if !r.Recover(context.Background(), fmTask, fmRun) {
		t.Fatal("missing assignee must not block the replay")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

// A fetch that fails (pod gone, unknown task, transport error) reports nothing
// recoverable and writes nothing — the settle proceeds exactly as before.
func TestFinalMessageRecoverer_FetchFailureSettlesSilently(t *testing.T) {
	mock, r := newFinalMessageDB(t)
	mock.ExpectQuery(fmDispatchLookup).WithArgs(fmTask).
		WillReturnRows(sqlmock.NewRows([]string{"work_item_id"}).AddRow(fmWork))
	mock.ExpectQuery(fmSummaryExists).WithArgs(fmWork, fmRun).
		WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(false))
	r.FetchTaskState = func(context.Context, string) (a2a.TaskState, error) {
		return a2a.TaskState{}, errors.New("GET http://10.0.0.9:8080/task/state: connection refused")
	}

	if r.Recover(context.Background(), fmTask, fmRun) {
		t.Fatal("a failed fetch must not report recovered")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

// A terminal task whose journal carries no deliverable message has nothing to
// replay: recovered=false, no comment written.
func TestFinalMessageRecoverer_NoDeliverableNothingToReplay(t *testing.T) {
	mock, r := newFinalMessageDB(t)
	mock.ExpectQuery(fmDispatchLookup).WithArgs(fmTask).
		WillReturnRows(sqlmock.NewRows([]string{"work_item_id"}).AddRow(fmWork))
	mock.ExpectQuery(fmSummaryExists).WithArgs(fmWork, fmRun).
		WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(false))
	r.FetchTaskState = func(context.Context, string) (a2a.TaskState, error) {
		return a2a.TaskState{TaskID: fmTask, State: "failed", Reason: "engine error"}, nil
	}

	if r.Recover(context.Background(), fmTask, fmRun) {
		t.Fatal("a deliverable-less state must not report recovered")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

// An unresolved dispatch marker short-circuits before any fetch — nothing is
// collectable for a lap whose marker never landed.
func TestFinalMessageRecoverer_UnresolvedMarkerShortCircuits(t *testing.T) {
	mock, r := newFinalMessageDB(t)
	mock.ExpectQuery(fmDispatchLookup).WithArgs("never-dispatched").
		WillReturnRows(sqlmock.NewRows([]string{"work_item_id"}))
	r.FetchTaskState = func(context.Context, string) (a2a.TaskState, error) {
		t.Fatal("fetch must not run for an unresolved marker")
		return a2a.TaskState{}, nil
	}

	if r.Recover(context.Background(), "never-dispatched", fmRun) {
		t.Fatal("an unresolved marker must not report recovered")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

// A recoverer over a nil DB (or a nil recoverer) is an inert no-op, never a
// panic — the re-attach pass must survive half-wired production configs.
func TestFinalMessageRecoverer_NilGuard(t *testing.T) {
	var r *FinalMessageRecoverer
	if r.Recover(context.Background(), fmTask, fmRun) {
		t.Fatal("nil recoverer must report false")
	}
	if (&FinalMessageRecoverer{}).Recover(context.Background(), fmTask, fmRun) {
		t.Fatal("nil DB must report false")
	}
}
