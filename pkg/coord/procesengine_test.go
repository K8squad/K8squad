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

package coord_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"

	"github.com/K8squad/K8squad/pkg/coord"
)

const (
	pcWake    = "11111111-1111-1111-1111-111111111111" // the manager's wake item (settling)
	pcRun     = "22222222-2222-2222-2222-222222222222" // the manager's run
	pcSrc     = "33333333-3333-3333-3333-333333333333" // the worker's item (the wake's parent = chain root)
	pcSrcRun  = "44444444-4444-4444-4444-444444444444" // the worker's run
	pcCreated = "66666666-6666-6666-6666-666666666666" // the dispatched next-stage item
	pcMgr     = "mgr-sam"
)

func pcPlan() *coord.ProcessPlan {
	return &coord.ProcessPlan{
		Manager: pcMgr,
		Stages: []coord.ProcessStagePlan{
			{Stage: "code", Agent: "ic-dev"},
			{Stage: "review", Agent: "ic-rev"},
			{Stage: "test", Agent: "ic-qa"},
		},
	}
}

// The FIRST writer commits the full advance in the caller's transaction: the
// at-most-once stage marker, the push-addressed next-stage work item, the
// §6.4 dispatch marker, and the 'process_stage_dispatched' audit row — and
// reports advanced=true so the terminal seam suppresses the generic upward
// push (the chain continues DOWN, not up).
func TestAdvanceManagerProcess_FirstWriterMarksDispatchesAudits(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	mock.ExpectBegin()
	// (1) the wake item's parent — the completing worker item.
	mock.ExpectQuery("SELECT parent_id::text FROM coord.work_item").
		WithArgs(pcWake).
		WillReturnRows(sqlmock.NewRows([]string{"parent_id"}).AddRow(pcSrc))
	// (2) the hand-off that minted the wake.
	mock.ExpectQuery("SELECT from_agent, kind, run_id::text FROM coord.upward_handoff").
		WithArgs(pcSrc, pcMgr).
		WillReturnRows(sqlmock.NewRows([]string{"from_agent", "kind", "run_id"}).AddRow("ic-dev", "done", pcSrcRun))
	// (4) the chain root walk: the source item is the root.
	mock.ExpectQuery("SELECT parent_id::text FROM coord.work_item").
		WithArgs(pcSrc).
		WillReturnRows(sqlmock.NewRows([]string{"parent_id"}).AddRow(nil))
	// (5) no stages dispatched yet for this chain.
	mock.ExpectQuery("SELECT stage FROM coord.process_stage").
		WithArgs(pcSrc, pcMgr).
		WillReturnRows(sqlmock.NewRows([]string{"stage"}))
	// (8) the at-most-once marker on the completed stage.
	mock.ExpectQuery("INSERT INTO coord.process_stage").
		WithArgs(pcSrc, pcMgr, "code", pcWake, pcRun, "ic-rev").
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow("77777777-7777-7777-7777-777777777777"))
	// (9) the dispatched next-stage item: todo lane, push-addressed.
	title := "Process: code done → stage \"review\" for ic-rev"
	body := fmt.Sprintf("Stage %q of manager %s's process, advanced on the completion hand-off from %s (kind %q).\n\nCompleted: stage %q.\nNext: stage %q, owner %s.\n\nCarry the work forward from the hand-off on the parent item.",
		"review", pcMgr, "ic-dev", "done", "code", "review", "ic-rev")
	mock.ExpectQuery("INSERT INTO coord.work_item").
		WithArgs(pcSrc, pcSrc, title, body, pcMgr, "ic-rev").
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(pcCreated))
	// (10) the §6.4 dispatch marker.
	mock.ExpectExec("INSERT INTO coord.dispatch").
		WithArgs(pcSrc+":"+pcSrcRun+":stage:review", pcSrc, pcSrcRun, pcCreated, pcMgr).
		WillReturnResult(sqlmock.NewResult(0, 1))
	// (11) the §6.5 audit row.
	mock.ExpectExec("INSERT INTO coord.audit_log").
		WithArgs(pcWake, pcRun, pcMgr, "review", "ic-dev", "code", "ic-rev", pcSrc, pcCreated).
		WillReturnResult(sqlmock.NewResult(0, 1))

	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	advanced, err := coord.AdvanceManagerProcess(context.Background(), tx, pcWake, pcRun, pcMgr, "succeeded", pcPlan())
	if err != nil {
		t.Fatalf("advance: %v", err)
	}
	if !advanced {
		t.Fatal("first writer must report advanced=true (the generic push is suppressed)")
	}
	mock.ExpectCommit()
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// The LAST stage completes: the engine dispatches nothing and reports
// advanced=false — the generic WS-B push on the same seam re-enters the
// spine one level higher with the manager's whole-process brief.
func TestAdvanceManagerProcess_LastStagePushStands(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	mock.ExpectBegin()
	mock.ExpectQuery("SELECT parent_id::text FROM coord.work_item").
		WithArgs(pcWake).
		WillReturnRows(sqlmock.NewRows([]string{"parent_id"}).AddRow(pcSrc))
	mock.ExpectQuery("SELECT from_agent, kind, run_id::text FROM coord.upward_handoff").
		WithArgs(pcSrc, pcMgr).
		WillReturnRows(sqlmock.NewRows([]string{"from_agent", "kind", "run_id"}).AddRow("ic-qa", "done", pcSrcRun))
	mock.ExpectQuery("SELECT parent_id::text FROM coord.work_item").
		WithArgs(pcSrc).
		WillReturnRows(sqlmock.NewRows([]string{"parent_id"}).AddRow(nil))
	mock.ExpectQuery("SELECT stage FROM coord.process_stage").
		WithArgs(pcSrc, pcMgr).
		WillReturnRows(sqlmock.NewRows([]string{"stage"}).AddRow("code").AddRow("review"))

	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	advanced, err := coord.AdvanceManagerProcess(context.Background(), tx, pcWake, pcRun, pcMgr, "succeeded", pcPlan())
	if err != nil {
		t.Fatalf("advance: %v", err)
	}
	if advanced {
		t.Fatal("last stage must report advanced=false (the whole-process push re-enters WS-B)")
	}
	mock.ExpectCommit()
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A decision hand-off short-circuits the pipeline: no chain walk, no stage
// advance — the manager answers on its own run, or the generic push rolls
// the decision up one level.
func TestAdvanceManagerProcess_DecisionShortCircuits(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	mock.ExpectBegin()
	mock.ExpectQuery("SELECT parent_id::text FROM coord.work_item").
		WithArgs(pcWake).
		WillReturnRows(sqlmock.NewRows([]string{"parent_id"}).AddRow(pcSrc))
	mock.ExpectQuery("SELECT from_agent, kind, run_id::text FROM coord.upward_handoff").
		WithArgs(pcSrc, pcMgr).
		WillReturnRows(sqlmock.NewRows([]string{"from_agent", "kind", "run_id"}).AddRow("ic-dev", "decision", pcSrcRun))

	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	advanced, err := coord.AdvanceManagerProcess(context.Background(), tx, pcWake, pcRun, pcMgr, "succeeded", pcPlan())
	if err != nil {
		t.Fatalf("advance: %v", err)
	}
	if advanced {
		t.Fatal("a decision hand-off must not advance the stage pipeline")
	}
	mock.ExpectCommit()
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// An item with no parent is a process entry or an ordinary item — not a
// hand-off wake: no reads past the parent, no writes, the push stands.
func TestAdvanceManagerProcess_NotAWakeNoParent(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	mock.ExpectBegin()
	mock.ExpectQuery("SELECT parent_id::text FROM coord.work_item").
		WithArgs(pcWake).
		WillReturnRows(sqlmock.NewRows([]string{"parent_id"}).AddRow(nil))

	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	advanced, err := coord.AdvanceManagerProcess(context.Background(), tx, pcWake, pcRun, pcMgr, "succeeded", pcPlan())
	if err != nil {
		t.Fatalf("advance: %v", err)
	}
	if advanced {
		t.Fatal("a non-wake item must not advance")
	}
	mock.ExpectCommit()
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A child item that is not a hand-off wake addressed to the settling
// manager (an ordinary subtask) leaves the engine off.
func TestAdvanceManagerProcess_ChildButNotHandoff(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	mock.ExpectBegin()
	mock.ExpectQuery("SELECT parent_id::text FROM coord.work_item").
		WithArgs(pcWake).
		WillReturnRows(sqlmock.NewRows([]string{"parent_id"}).AddRow(pcSrc))
	mock.ExpectQuery("SELECT from_agent, kind, run_id::text FROM coord.upward_handoff").
		WithArgs(pcSrc, pcMgr).
		WillReturnRows(sqlmock.NewRows([]string{"from_agent", "kind", "run_id"}))

	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	advanced, err := coord.AdvanceManagerProcess(context.Background(), tx, pcWake, pcRun, pcMgr, "succeeded", pcPlan())
	if err != nil {
		t.Fatalf("advance: %v", err)
	}
	if advanced {
		t.Fatal("an ordinary subtask must not advance")
	}
	mock.ExpectCommit()
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A re-entry (the stage marker already exists) is a silent no-op: the reads
// happen, the ON CONFLICT INSERT returns no row, and NO dispatch, NO
// dispatch marker and NO audit row follow — at-most-once, nothing
// double-fires, and the push stays suppressed (no fan-out).
func TestAdvanceManagerProcess_ReentryIsSilentNoOp(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	mock.ExpectBegin()
	mock.ExpectQuery("SELECT parent_id::text FROM coord.work_item").
		WithArgs(pcWake).
		WillReturnRows(sqlmock.NewRows([]string{"parent_id"}).AddRow(pcSrc))
	mock.ExpectQuery("SELECT from_agent, kind, run_id::text FROM coord.upward_handoff").
		WithArgs(pcSrc, pcMgr).
		WillReturnRows(sqlmock.NewRows([]string{"from_agent", "kind", "run_id"}).AddRow("ic-dev", "done", pcSrcRun))
	mock.ExpectQuery("SELECT parent_id::text FROM coord.work_item").
		WithArgs(pcSrc).
		WillReturnRows(sqlmock.NewRows([]string{"parent_id"}).AddRow(nil))
	mock.ExpectQuery("SELECT stage FROM coord.process_stage").
		WithArgs(pcSrc, pcMgr).
		WillReturnRows(sqlmock.NewRows([]string{"stage"}))
	mock.ExpectQuery("INSERT INTO coord.process_stage").
		WithArgs(pcSrc, pcMgr, "code", pcWake, pcRun, "ic-rev").
		WillReturnRows(sqlmock.NewRows([]string{"id"}))

	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	advanced, err := coord.AdvanceManagerProcess(context.Background(), tx, pcWake, pcRun, pcMgr, "succeeded", pcPlan())
	if err != nil {
		t.Fatalf("advance: %v", err)
	}
	if !advanced {
		t.Fatal("a duplicate wake must stay consumed (push suppressed, no fan-out)")
	}
	mock.ExpectCommit()
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// At the hop budget the chain halts: no dispatch, no wake, one loud audit
// row — and the push stays suppressed so a runaway chain stops instead of
// fanning out.
func TestAdvanceManagerProcess_HopBudgetHalts(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	marked := sqlmock.NewRows([]string{"stage"})
	for i := 0; i < coord.MaxProcessHops; i++ {
		marked.AddRow(fmt.Sprintf("hop-%d", i))
	}
	mock.ExpectBegin()
	mock.ExpectQuery("SELECT parent_id::text FROM coord.work_item").
		WithArgs(pcWake).
		WillReturnRows(sqlmock.NewRows([]string{"parent_id"}).AddRow(pcSrc))
	mock.ExpectQuery("SELECT from_agent, kind, run_id::text FROM coord.upward_handoff").
		WithArgs(pcSrc, pcMgr).
		WillReturnRows(sqlmock.NewRows([]string{"from_agent", "kind", "run_id"}).AddRow("ic-dev", "done", pcSrcRun))
	mock.ExpectQuery("SELECT parent_id::text FROM coord.work_item").
		WithArgs(pcSrc).
		WillReturnRows(sqlmock.NewRows([]string{"parent_id"}).AddRow(nil))
	mock.ExpectQuery("SELECT stage FROM coord.process_stage").
		WithArgs(pcSrc, pcMgr).
		WillReturnRows(marked)
	mock.ExpectExec("INSERT INTO coord.audit_log").
		WithArgs(pcWake, pcRun, pcMgr, "code", "ic-dev", pcSrc).
		WillReturnResult(sqlmock.NewResult(0, 1))

	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	advanced, err := coord.AdvanceManagerProcess(context.Background(), tx, pcWake, pcRun, pcMgr, "succeeded", pcPlan())
	if err != nil {
		t.Fatalf("advance: %v", err)
	}
	if !advanced {
		t.Fatal("the budget halt must consume the settle (push suppressed, chain halted)")
	}
	mock.ExpectCommit()
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// The no-op gates: an unarmed engine must be free to call — nil plan, a
// plan resolved for a different manager, a non-succeeded terminal, an empty
// process, a nil tx guarded loudly.
func TestAdvanceManagerProcess_NoOpGates(t *testing.T) {
	cases := []struct {
		name      string
		terminal  string
		plan      *coord.ProcessPlan
		principal string
		wantAdv   bool
		wantErr   bool
	}{
		{"nil plan", "succeeded", nil, pcMgr, false, false},
		{"not succeeded", "failed", pcPlan(), pcMgr, false, false},
		{"plan for another manager", "succeeded", pcPlan(), "mgr-other", false, false},
		{"empty process", "succeeded", &coord.ProcessPlan{Manager: pcMgr}, pcMgr, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			mock.ExpectBegin()
			tx, err := db.BeginTx(context.Background(), nil)
			if err != nil {
				t.Fatal(err)
			}
			advanced, err := coord.AdvanceManagerProcess(context.Background(), tx, pcWake, pcRun, tc.principal, tc.terminal, tc.plan)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
			if advanced != tc.wantAdv {
				t.Fatalf("advanced = %v, want %v", advanced, tc.wantAdv)
			}
			mock.ExpectCommit()
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}

	// nil tx fails loud.
	if _, err := coord.AdvanceManagerProcess(context.Background(), nil, pcWake, pcRun, pcMgr, "succeeded", pcPlan()); err == nil {
		t.Fatal("nil tx must error loud")
	}
}

// An out-of-band completion — the finishing agent's role owns no stage of
// this manager's process — leaves the engine off and the push standing.
func TestAdvanceManagerProcess_OutOfBandAgent(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	mock.ExpectBegin()
	mock.ExpectQuery("SELECT parent_id::text FROM coord.work_item").
		WithArgs(pcWake).
		WillReturnRows(sqlmock.NewRows([]string{"parent_id"}).AddRow(pcSrc))
	mock.ExpectQuery("SELECT from_agent, kind, run_id::text FROM coord.upward_handoff").
		WithArgs(pcSrc, pcMgr).
		WillReturnRows(sqlmock.NewRows([]string{"from_agent", "kind", "run_id"}).AddRow("ic-ops", "done", pcSrcRun))
	mock.ExpectQuery("SELECT parent_id::text FROM coord.work_item").
		WithArgs(pcSrc).
		WillReturnRows(sqlmock.NewRows([]string{"parent_id"}).AddRow(nil))
	mock.ExpectQuery("SELECT stage FROM coord.process_stage").
		WithArgs(pcSrc, pcMgr).
		WillReturnRows(sqlmock.NewRows([]string{"stage"}))

	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	advanced, err := coord.AdvanceManagerProcess(context.Background(), tx, pcWake, pcRun, pcMgr, "succeeded", pcPlan())
	if err != nil {
		t.Fatalf("advance: %v", err)
	}
	if advanced {
		t.Fatal("an out-of-band completion must not advance")
	}
	mock.ExpectCommit()
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// A marker-write failure fails loud: the settle fails and the transaction
// rolls back — the engine never lands a partial advance.
func TestAdvanceManagerProcess_MarkFailureFailsLoud(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	mock.ExpectBegin()
	mock.ExpectQuery("SELECT parent_id::text FROM coord.work_item").
		WithArgs(pcWake).
		WillReturnRows(sqlmock.NewRows([]string{"parent_id"}).AddRow(pcSrc))
	mock.ExpectQuery("SELECT from_agent, kind, run_id::text FROM coord.upward_handoff").
		WithArgs(pcSrc, pcMgr).
		WillReturnRows(sqlmock.NewRows([]string{"from_agent", "kind", "run_id"}).AddRow("ic-dev", "done", pcSrcRun))
	mock.ExpectQuery("SELECT parent_id::text FROM coord.work_item").
		WithArgs(pcSrc).
		WillReturnRows(sqlmock.NewRows([]string{"parent_id"}).AddRow(nil))
	mock.ExpectQuery("SELECT stage FROM coord.process_stage").
		WithArgs(pcSrc, pcMgr).
		WillReturnRows(sqlmock.NewRows([]string{"stage"}))
	mock.ExpectQuery("INSERT INTO coord.process_stage").
		WithArgs(pcSrc, pcMgr, "code", pcWake, pcRun, "ic-rev").
		WillReturnError(fmt.Errorf("mark: boom"))

	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	advanced, err := coord.AdvanceManagerProcess(context.Background(), tx, pcWake, pcRun, pcMgr, "succeeded", pcPlan())
	if err == nil {
		t.Fatal("a marker failure must fail loud")
	}
	if advanced {
		t.Fatal("a failed advance must not report advanced")
	}
	mock.ExpectRollback()
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
