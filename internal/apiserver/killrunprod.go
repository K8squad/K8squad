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

package apiserver

import (
	"context"
	"database/sql"

	"github.com/K8squad/K8squad/pkg/coord"
)

// ProdRunKiller is the production RunKiller: the coord ProdCancelStore
// CancelEnter over the host DB, with a bounded re-read loop for fence
// conflicts (a retry lap raced the kill — re-read the new fence and enter
// again; the terminal guard makes double-entry safe).
type ProdRunKiller struct {
	store *coord.ProdCancelStore
}

// NewProdRunKiller binds the kill seam over the coord pool.
func NewProdRunKiller(db *sql.DB) *ProdRunKiller {
	return &ProdRunKiller{store: coord.NewProdCancelStore(db)}
}

// killConflictBudget bounds the fence-conflict retry loop (three fresh reads
// covers a racing retry lap; more is a hot loop the operator should see).
const killConflictBudget = 3

// Kill implements RunKiller: read the claim, CancelEnter fence-first; on
// conflict re-read and retry within budget. Idempotent by outcome — a Run
// already cancelling re-enters harmlessly only if the fence still holds,
// otherwise reports the observed phase. initiatedBy is the initiating user's
// auth.user id (uuid) or "" — see the RunKiller contract (ISI-4299).
func (k *ProdRunKiller) Kill(ctx context.Context, workItemID, initiatedBy string) (string, error) {
	for attempt := 0; attempt < killConflictBudget; attempt++ {
		cs, found, err := k.store.State(ctx, workItemID)
		if err != nil {
			return "", err
		}
		if !found {
			return "Missing", ErrKillNotFound
		}
		outcome, err := k.store.CancelEnter(ctx, workItemID, "", "ksquad-apiserver", initiatedBy, cs.Fence)
		if err != nil {
			return "", err
		}
		switch outcome {
		case coord.CancelAccepted:
			return "Canceling", nil
		case coord.CancelTerminal:
			// ISI-8155: a terminal claim has nothing to cancel (AC5 — never
			// resurrect), but the board lane may still be wedged: settle
			// deliberately leaves a succeeded ticket in_progress awaiting the
			// human's move, so the kill verb used to answer 200 "kill issued"
			// while the read model never moved — unrecoverable from the
			// console. Reconcile instead: settle the lane onto the kill's
			// terminal lane (cancelled) through the same guarded move the
			// engine terminal paths use, so the console's own remediation
			// verb actually clears the wedge. A ticket already moved by a
			// human is respected (the UPDATE only matches in_progress).
			if _, rerr := k.store.ReconcileTerminalLane(ctx, workItemID, "ksquad-apiserver", cs.Step); rerr != nil {
				return cs.Step, rerr
			}
			return cs.Step, nil // terminal — reported, reconciled, never resurrected (AC5)
		case coord.CancelConflict:
			continue // fence moved: re-read and retry
		}
	}
	return "", ErrKillConflict
}

var _ RunKiller = (*ProdRunKiller)(nil)
