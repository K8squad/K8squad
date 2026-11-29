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

// ceotermination_test.go — the WS-E human-in-the-loop termination tests
// (ISI-7958, ISI-7946 plan rev 3). sqlmock discipline of the WS-B/WS-C
// companions: every expectation IS the contract — the reads, the
// at-most-once marker, the advisory lock, the digest card writes and the
// §6.5 audit, all inside the caller's settle transaction.
//
// The 'decision' card branch is reserved until the decision emitter lands
// on the WS-B spine (the 0047 'decision' kind); these tests pin the live
// seam kinds (done/ticket/pr) and the guard gates.

import (
	"context"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"

	"github.com/K8squad/K8squad/pkg/coord"
)

const (
	ctItem      = "11111111-1111-1111-1111-111111111111" // the settling CEO item
	ctRun       = "22222222-2222-2222-2222-222222222222" // the CEO's run
	ctProject   = "33333333-3333-3333-3333-333333333333" // the project (digest anchor)
	ctTeam      = "44444444-4444-4444-4444-444444444444" // the team
	ctMarker    = "55555555-5555-5555-5555-555555555555" // the escalation marker row
	ctCard      = "66666666-6666-6666-6666-666666666666" // the human board card
	ctAgent     = "ic-ceo"
	ctPrincipal = "coord-engine"
)

// The FIRST escalation of an open batch: the at-most-once marker returns a
// row, the advisory lock is taken, no open digest card exists, so the
// digest card is MINTED in 'backlog' (no requested_agent), the marker is
// backfilled with the card and the §6.5 audit row lands — all in the
// caller's transaction.
func TestTerminateAtHuman_FirstEscalationMintsDigestCard(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	mock.ExpectBegin()
	mock.ExpectQuery("SELECT assignee_agent FROM coord.claim").
		WithArgs(ctItem).
		WillReturnRows(sqlmock.NewRows([]string{"assignee_agent"}).AddRow(ctAgent))
	mock.ExpectQuery("SELECT project_id::text, team_id::text, title FROM coord.work_item").
		WithArgs(ctItem).
		WillReturnRows(sqlmock.NewRows([]string{"project_id", "team_id", "title"}).AddRow(ctProject, ctTeam, "Ship it"))
	mock.ExpectQuery("SELECT kind, ref, COALESCE").
		WithArgs(ctItem, ctRun).
		WillReturnRows(sqlmock.NewRows([]string{"kind", "ref", "summary"}))
	mock.ExpectQuery("SELECT kind, uri, COALESCE").
		WithArgs(ctItem, ctRun).
		WillReturnRows(sqlmock.NewRows([]string{"kind", "uri", "sha256"}))
	mock.ExpectQuery("INSERT INTO coord.ceo_escalation").
		WithArgs(ctItem, ctRun, ctProject, ctAgent, "done", sqlmock.AnyArg()).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(ctMarker))
	mock.ExpectExec("SELECT pg_advisory_xact_lock").
		WithArgs(ctProject).
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery("SELECT w.id::text").
		WithArgs(ctProject).
		WillReturnRows(sqlmock.NewRows([]string{"id"})) // no open card
	mock.ExpectQuery("INSERT INTO coord.work_item").
		WithArgs(ctProject, ctTeam, ctItem, "CEO digest — outcomes awaiting your decision", sqlmock.AnyArg(), ctPrincipal).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(ctCard))
	mock.ExpectExec("UPDATE coord.ceo_escalation SET digest_item_id").
		WithArgs(ctMarker, ctCard).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("INSERT INTO coord.audit_log").
		WithArgs(ctItem, ctRun, ctPrincipal, "done", ctAgent, ctCard).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := coord.TerminateAtHuman(context.Background(), tx, ctItem, ctRun, ctPrincipal, "succeeded"); err != nil {
		t.Fatalf("TerminateAtHuman: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// An OPEN digest card exists: the brief is APPENDED to it (the batch grows
// — one card per open batch), no new card is minted.
func TestTerminateAtHuman_OpenDigestCardAppendsBrief(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	mock.ExpectBegin()
	mock.ExpectQuery("SELECT assignee_agent FROM coord.claim").
		WithArgs(ctItem).
		WillReturnRows(sqlmock.NewRows([]string{"assignee_agent"}).AddRow(ctAgent))
	mock.ExpectQuery("SELECT project_id::text, team_id::text, title FROM coord.work_item").
		WithArgs(ctItem).
		WillReturnRows(sqlmock.NewRows([]string{"project_id", "team_id", "title"}).AddRow(ctProject, ctTeam, "Ship it"))
	mock.ExpectQuery("SELECT kind, ref, COALESCE").
		WithArgs(ctItem, ctRun).
		WillReturnRows(sqlmock.NewRows([]string{"kind", "ref", "summary"}).AddRow("pull_request", "K8squad/K8squad#1101", "WS-E"))
	mock.ExpectQuery("SELECT kind, uri, COALESCE").
		WithArgs(ctItem, ctRun).
		WillReturnRows(sqlmock.NewRows([]string{"kind", "uri", "sha256"}))
	mock.ExpectQuery("INSERT INTO coord.ceo_escalation").
		WithArgs(ctItem, ctRun, ctProject, ctAgent, "pr", sqlmock.AnyArg()).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(ctMarker))
	mock.ExpectExec("SELECT pg_advisory_xact_lock").
		WithArgs(ctProject).
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery("SELECT w.id::text").
		WithArgs(ctProject).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(ctCard)) // the open card
	mock.ExpectExec("UPDATE coord.work_item SET body = body").
		WithArgs(ctCard, sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("UPDATE coord.ceo_escalation SET digest_item_id").
		WithArgs(ctMarker, ctCard).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("INSERT INTO coord.audit_log").
		WithArgs(ctItem, ctRun, ctPrincipal, "pr", ctAgent, ctCard).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := coord.TerminateAtHuman(context.Background(), tx, ctItem, ctRun, ctPrincipal, "succeeded"); err != nil {
		t.Fatalf("TerminateAtHuman: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// The at-most-once guard: a duplicate wake (the marker already exists for
// this (item, run, kind)) is a silent no-op — no lock, no card, no audit.
func TestTerminateAtHuman_DuplicateWakeIsSilentNoOp(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	mock.ExpectBegin()
	mock.ExpectQuery("SELECT assignee_agent FROM coord.claim").
		WithArgs(ctItem).
		WillReturnRows(sqlmock.NewRows([]string{"assignee_agent"}).AddRow(ctAgent))
	mock.ExpectQuery("SELECT project_id::text, team_id::text, title FROM coord.work_item").
		WithArgs(ctItem).
		WillReturnRows(sqlmock.NewRows([]string{"project_id", "team_id", "title"}).AddRow(ctProject, ctTeam, "Ship it"))
	mock.ExpectQuery("SELECT kind, ref, COALESCE").
		WithArgs(ctItem, ctRun).
		WillReturnRows(sqlmock.NewRows([]string{"kind", "ref", "summary"}))
	mock.ExpectQuery("SELECT kind, uri, COALESCE").
		WithArgs(ctItem, ctRun).
		WillReturnRows(sqlmock.NewRows([]string{"kind", "uri", "sha256"}))
	mock.ExpectQuery("INSERT INTO coord.ceo_escalation").
		WithArgs(ctItem, ctRun, ctProject, ctAgent, "done", sqlmock.AnyArg()).
		WillReturnRows(sqlmock.NewRows([]string{"id"})) // conflict: no row back
	mock.ExpectCommit()

	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := coord.TerminateAtHuman(context.Background(), tx, ctItem, ctRun, ctPrincipal, "succeeded"); err != nil {
		t.Fatalf("TerminateAtHuman: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// The gates: a failed terminal never reaches the human surface, and a
// checkout with no assignee has nothing to hand off FROM.
func TestTerminateAtHuman_GatesAreFreeNoOps(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// A failed terminal: no queries at all — the gates run before any read.
	mock.ExpectBegin()
	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := coord.TerminateAtHuman(context.Background(), tx, ctItem, ctRun, ctPrincipal, "failed"); err != nil {
		t.Fatalf("failed terminal must be a silent no-op, got %v", err)
	}
	mock.ExpectRollback()
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}

	// No assignee on the checkout: nothing to hand off FROM.
	mock.ExpectBegin()
	tx2, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	mock.ExpectQuery("SELECT assignee_agent FROM coord.claim").
		WithArgs(ctItem).
		WillReturnRows(sqlmock.NewRows([]string{"assignee_agent"})) // no row
	if err := coord.TerminateAtHuman(context.Background(), tx2, ctItem, ctRun, ctPrincipal, "succeeded"); err != nil {
		t.Fatalf("no assignee must be a silent no-op, got %v", err)
	}
	mock.ExpectRollback()
	if err := tx2.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
