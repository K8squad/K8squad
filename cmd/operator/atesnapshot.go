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

// atesnapshot.go — the finalize-export PRODUCER wiring (ISI-8671, the ISI-8621 follow-on). The
// finalize-export reconciler is backend-gated on the PRESENCE of a coord.artifact kind='ate-snapshot'
// row (runsource.AteSnapshotStore, PR #1175); this file is the write side of that gate, wired into
// the a2a dispatcher's OnDone follow-settlement: when a dispatched Run settles SUCCEEDED and its
// terminal artifact set carries the agentsubstrate pointer, the row lands and the reconciler fires.
//
// Wire contract (the §5 pointer model): the agentsubstrate dispatch lane emits ONE artifact ref
// {kind: "ate-snapshot", uri: "ate://atespaces/<atespace>/tags/<tagId>"} — sourcing the pair from
// the substrate at dispatch/finalize. Inhouse runs emit nothing: found=false IS the ADR-0037
// backend gate, so the inhouse path is structurally unchanged. The control plane stays S3-free:
// the row carries two strings only.
package main

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/K8squad/K8squad/internal/runsource"
	wire "github.com/K8squad/K8squad/pkg/a2a"
)

// atePointerKind is the artifact-ref kind that carries the finalize-export pointer.
const atePointerKind = "ate-snapshot"

// atePointerURIPrefix / atePointerURIInfix spell the pointer URI the runsource writer persists
// (ate://atespaces/<atespace>/tags/<tagId>) — the reader and the export Job both key off the same
// two coordinates, so the URI is the single canonical spelling across the seam.
const (
	atePointerURIPrefix = "ate://atespaces/"
	atePointerURIInfix  = "/tags/"
)

// atePointerFromArtifacts extracts the finalize-export pointer from a settled follow's artifact
// refs. A ref of a different kind is skipped; a malformed ate-snapshot URI is skipped (never gate
// the export on a broken pointer); no matching ref means the inhouse case — found=false.
func atePointerFromArtifacts(refs []wire.ArtifactRef) (runsource.AteSnapshotPointer, bool) {
	for _, r := range refs {
		if r.Kind != atePointerKind {
			continue
		}
		p, err := parseAtePointerURI(r.URI)
		if err != nil {
			continue
		}
		return p, true
	}
	return runsource.AteSnapshotPointer{}, false
}

// parseAtePointerURI splits "ate://atespaces/<atespace>/tags/<tagId>" into its coordinates. Both
// segments are single path segments (the S3 key scheme atespaces/{a}/tags/{t}/ forbids slashes in
// either), so a URI with extra segments is refused rather than guessed at.
func parseAtePointerURI(uri string) (runsource.AteSnapshotPointer, error) {
	if !strings.HasPrefix(uri, atePointerURIPrefix) {
		return runsource.AteSnapshotPointer{}, fmt.Errorf("operator.atePointer: uri %q is not an ate-snapshot pointer", uri)
	}
	rest := strings.TrimPrefix(uri, atePointerURIPrefix)
	i := strings.Index(rest, atePointerURIInfix)
	if i <= 0 || i+len(atePointerURIInfix) >= len(rest) {
		return runsource.AteSnapshotPointer{}, fmt.Errorf("operator.atePointer: uri %q does not spell atespace and tagId", uri)
	}
	atespace := rest[:i]
	tagID := rest[i+len(atePointerURIInfix):]
	if strings.ContainsAny(atespace, "/") || strings.ContainsAny(tagID, "/") {
		return runsource.AteSnapshotPointer{}, fmt.Errorf("operator.atePointer: uri %q carries multi-segment coordinates", uri)
	}
	return runsource.AteSnapshotPointer{Atespace: atespace, TagID: tagID}, nil
}

// recordAteSnapshot resolves the dispatch lap's work item (coord.a2a_dispatch, the same table the
// settle marker keys on) and persists the pointer row via runsource. Idempotent: the artifact
// upsert key makes a re-recorded pointer a no-op, never a duplicate.
func recordAteSnapshot(ctx context.Context, db *sql.DB, a2aTaskID, runID string, pointer runsource.AteSnapshotPointer) error {
	var workItemID string
	if err := db.QueryRowContext(ctx,
		"SELECT work_item_id FROM coord.a2a_dispatch WHERE a2a_task_id = $1",
		a2aTaskID).Scan(&workItemID); err != nil {
		return fmt.Errorf("operator.recordAteSnapshot: resolve work item for a2a task %s: %w", a2aTaskID, err)
	}
	recorder, err := runsource.NewPostgresAteSnapshotWriter(db)
	if err != nil {
		return err
	}
	return recorder.RecordAteSnapshot(ctx, workItemID, runID, pointer)
}
