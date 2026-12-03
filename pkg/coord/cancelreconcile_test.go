// cancelreconcile_test.go — the NO-Postgres unit lane for the ISI-8155 kill
// reconcile (ProdCancelStore.ReconcileTerminalLane): the guarded lane move
// settles a wedged in_progress ticket onto the kill's terminal lane with the
// §6.5 state_transition audit co-committed in the SAME transaction, and a
// ticket that is no longer in_progress (a human move raced ahead) is
// respected — nothing written. The DB-backed end-to-end path rides the chaos
// harness.
package coord_test

import (
	"context"
	"regexp"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"

	"github.com/K8squad/K8squad/pkg/coord"
)

const reconcileItem = "44444444-4444-4444-4444-444444444444"

func newReconcileStore(t *testing.T) (*coord.ProdCancelStore, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return coord.NewProdCancelStore(db), mock
}

// The board-reported wedge: in_progress lane + terminal claim → the lane
// settles to cancelled, audit co-committed in the same transaction.
func TestReconcileTerminalLaneSettlesWedgedLane(t *testing.T) {
	s, mock := newReconcileStore(t)
	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta("FROM coord.a2a_dispatch")).
		WithArgs(reconcileItem).
		WillReturnRows(sqlmock.NewRows([]string{"run_id"}).AddRow("55555555-5555-5555-5555-555555555555"))
	mock.ExpectExec(regexp.QuoteMeta("UPDATE coord.work_item")).
		WithArgs(reconcileItem).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO coord.audit_log")).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	moved, err := s.ReconcileTerminalLane(context.Background(), reconcileItem, "ksquad-apiserver", "succeeded")
	if err != nil {
		t.Fatalf("ReconcileTerminalLane: %v", err)
	}
	if !moved {
		t.Fatalf("moved = false, want the wedged in_progress lane settled to cancelled")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sqlmock expectations (lane+audit co-commit): %v", err)
	}
}

// A human move raced ahead (lane no longer in_progress): respected, nothing
// written — the UPDATE matches zero rows and no audit lands.
func TestReconcileTerminalLaneRespectsHumanMove(t *testing.T) {
	s, mock := newReconcileStore(t)
	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta("FROM coord.a2a_dispatch")).
		WithArgs(reconcileItem).
		WillReturnRows(sqlmock.NewRows([]string{"run_id"}))
	mock.ExpectExec(regexp.QuoteMeta("UPDATE coord.work_item")).
		WithArgs(reconcileItem).
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectRollback()

	moved, err := s.ReconcileTerminalLane(context.Background(), reconcileItem, "ksquad-apiserver", "succeeded")
	if err != nil {
		t.Fatalf("ReconcileTerminalLane: %v", err)
	}
	if moved {
		t.Fatalf("moved = true, want a non-in_progress lane respected (nothing written)")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sqlmock expectations (no audit on a respected lane): %v", err)
	}
}
