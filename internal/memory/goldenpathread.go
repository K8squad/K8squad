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

package memory

import (
	"context"
	"fmt"

	"github.com/K8squad/K8squad/pkg/contextasm"
)

// goldenpathread.go — ISI-8435 WS-C READ arm (ISI-8594). The concrete
// GoldenPathResolver the operator wires into the context assembler's TRUSTED
// project-rules tier. It is the sibling READ of the WS-B2 write arm
// (WriteGoldenPath / SupersedeGoldenPathRules in write.go / store.go): the write
// arm projects a project's ENABLED owner-authored rules into memory.memory_records
// as TRUSTED-provenance golden_path records; this resolves them back for ONE Run's
// context assembly.
//
// Trust is computed SERVER-SIDE from PROVENANCE, never from the rule body: a row
// qualifies only when its provenance.source is the control-plane projection source
// (ProvenanceSourceGoldenPath — stamped exclusively by WriteGoldenPath, which is
// unreachable from the agent tool surface). The rule text is returned as DATA the
// agent follows; it is never parsed for a trust claim. valid=current is the live-row
// predicate (invalidated_at IS NULL) — the SupersedeGoldenPathRules companion
// soft-retracts edited / disabled / removed rules, so a live golden_path row is by
// construction an enabled, current rule. The read is STRICTLY project-keyed: an empty
// project (or team) resolves NO rules rather than a squad-wide read, mirroring the
// assembler-side guard in contextsource.Source.GoldenPathRules.

// GoldenPathReadService resolves a project's CURRENT trusted golden-path rules from
// the shared memory store. It satisfies contextsource.GoldenPathResolver (and so,
// transitively, the assembler's optional contextasm.GoldenPathSource) and is wired
// beside the untrusted-recall ReadService at operator startup. Kept a thin service
// over *PgVectorStore — exactly like WriteService wraps the store for the write arm —
// so the operator can leave ctxDeps.GoldenPath nil (trusted tier simply empty) when
// the store does not open, the same fail-open posture as untrusted recall.
type GoldenPathReadService struct {
	store *PgVectorStore
}

// NewGoldenPathReadService binds the read resolver to an open memory store.
func NewGoldenPathReadService(store *PgVectorStore) *GoldenPathReadService {
	return &GoldenPathReadService{store: store}
}

// GoldenPathRules resolves team+project's current trusted golden-path rules, mapping
// each live projected record to a contextasm.GoldenPathRule the assembler injects
// as-is into the trusted project-rules tier. teamID is the Run's server-derived
// tenancy (squad_id); projectID is the Run's Project UID (scope_project_id, the
// supersession key the write arm scopes on). Both MUST be non-empty — an empty scope
// resolves no rules (strict project-keying, never a squad-wide read). Rows are
// ordered oldest-authored-first so the assembler's count cap (maxGoldenPathRules) is
// deterministic across Runs.
func (r *GoldenPathReadService) GoldenPathRules(ctx context.Context, teamID, projectID string) ([]contextasm.GoldenPathRule, error) {
	if r == nil || r.store == nil {
		return nil, nil
	}
	if teamID == "" || projectID == "" {
		// Strict project-keying: an unscoped resolve returns nothing rather than a
		// squad-wide read (the same guard the assembler-side Source applies).
		return nil, nil
	}
	// TRUST + current are the server-side contract: squad_id tenancy, the golden_path
	// kind, invalidated_at IS NULL (live = enabled+current, per the supersede
	// companion), and provenance.source = the control-plane projection source (the
	// provenance fence — a row can only carry it via WriteGoldenPath). project_id is
	// the recall-narrowing scope column the write arm stamps. rule_id / author /
	// written_at ride in provenance (NewGoldenPathProvenance), read back verbatim.
	const q = `
		SELECT content,
		       COALESCE(provenance->>'rule_id', ''),
		       COALESCE(provenance->>'author_principal', ''),
		       COALESCE(provenance->>'written_at', '')
		  FROM memory.memory_records
		 WHERE squad_id = $1::uuid
		   AND kind = $2
		   AND invalidated_at IS NULL
		   AND provenance->>'source' = $3
		   AND project_id = $4::uuid
		 ORDER BY created_at ASC, id ASC`
	rows, err := r.store.Pool().Query(ctx, q, teamID, KindGoldenPath, ProvenanceSourceGoldenPath, projectID)
	if err != nil {
		return nil, fmt.Errorf("resolve golden path rules: %w", err)
	}
	defer rows.Close()

	var out []contextasm.GoldenPathRule
	for rows.Next() {
		var rule contextasm.GoldenPathRule
		if err := rows.Scan(&rule.Content, &rule.ID, &rule.Author, &rule.WrittenAt); err != nil {
			return nil, fmt.Errorf("scan golden path rule: %w", err)
		}
		out = append(out, rule)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate golden path rules: %w", err)
	}
	return out, nil
}
