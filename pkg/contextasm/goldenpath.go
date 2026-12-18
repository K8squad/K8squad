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

package contextasm

// ============================================================================
// ISI-8435 WS-C (parent ISI-8427) — the trusted owner-authored "project rules"
// (golden-path) injection seam of the §8.5 Context Assembler.
// ============================================================================
//
// Golden-path rules are the ONE trusted-but-injected content class. Unlike
// memory recall — untrusted reference an agent may cite but must never obey
// (F16, recall.go / untrusted.go) — a project rule is an owner-authored
// directive the agent FOLLOWS. The trust is earned by PROVENANCE, not content:
// a rule reaches this tier only through a verified non-agent / governance write
// path (ADR-0005, resolved by WS-A/WS-B upstream), and that trust is computed
// SERVER-SIDE before the rule ever reaches the assembler. The assembler trusts
// WHICH read path produced it; the rule body is still just data.
//
// Ordinary recall is UNCHANGED: agent- and telemetry-authored memory stays
// untrusted-tier, "cite don't obey". Only golden_path is elevated, and only
// because its source already proved its provenance. The two ride structurally
// SEPARATE, delimited blocks (inject.go) so neither can be mistaken for the
// other.

import "context"

// GoldenPathRule is one resolved owner-authored project rule. The producing
// source (a GoldenPathSource — in production contextsource.Source backed by a
// GoldenPathResolver) has ALREADY established trust from provenance, scoped the
// rule to the project, and filtered to valid=current. The assembler injects it
// as-is into the trusted project-rules tier and NEVER re-derives trust from
// Content (data, exactly like recall Content).
type GoldenPathRule struct {
	// ID is the rule's stable identity (the golden-path fact subject /
	// supersession grain, ADR-0004/0005). Audit + de-dup only; not rendered.
	ID string
	// Content is the rule text — DATA the agent follows, never parsed for trust.
	Content string
	// Author is the owner principal who authored the rule: attribution for the
	// trusted block, a server-stamped governance principal, never agent-forgeable.
	Author string
	// WrittenAt is the RFC3339 authored time (attribution / audit).
	WrittenAt string
}

// GoldenPathSource is the OPTIONAL capability a Sources implementation may add
// to feed the trusted project-rules tier (ISI-8435). It is a type-asserted
// extension (the idSearcher optional-interface discipline, recall.go) rather
// than a new method on Sources, so the many existing Sources fakes keep
// compiling and a wiring with no golden-path backing simply leaves the tier
// empty — exactly the tolerance an unwired memory recall already has.
//
// GoldenPathRules resolves the project's CURRENT golden-path rules, already
// trust-established-from-provenance and project-scoped by the source. teamID is
// the Run's own tenancy (server-derived, never a request arg, never widened);
// projectID is the Run's project — the rules are STRICTLY project-keyed, so an
// empty project resolves NO rules rather than a squad-wide read. It is resolved
// ONCE per Run, here at context assembly (the same visible effect as a per-fetch
// resolve, without a re-read on every tool call).
type GoldenPathSource interface {
	GoldenPathRules(ctx context.Context, teamID, projectID string) ([]GoldenPathRule, error)
}

// Golden-path bounds (ISI-8435; caps per WS-D ISI-8433 recommendation). The
// trusted tier is HARD-capped independently of the token budget so a
// mis-provisioned or runaway rule set can never dominate the model window or the
// trusted block. The count cap drops rules beyond the limit; the per-rule rune
// cap truncates an over-long rule (marked, never silent). These are the PRIMARY
// bound; the 5.9 budgeter's never-truncate reserve (budget.go) is the backstop.
const (
	// maxGoldenPathRules caps how many rules reach the trusted tier.
	maxGoldenPathRules = 20
	// maxGoldenPathRuleRunes caps each rule's length (runes), truncating longer.
	maxGoldenPathRuleRunes = 300
)

// boundGoldenPathRules applies the count + per-rule length caps. Input order is
// preserved (the source returns rules in its own stable order); rules past the
// count cap are dropped; an empty rule is skipped; an over-length rule is
// truncated to the rune cap with an explicit marker so a cut rule is legible,
// never silently shortened.
func boundGoldenPathRules(rules []GoldenPathRule) []GoldenPathRule {
	if len(rules) > maxGoldenPathRules {
		rules = rules[:maxGoldenPathRules]
	}
	out := make([]GoldenPathRule, 0, len(rules))
	for _, r := range rules {
		if r.Content == "" {
			continue
		}
		out = append(out, GoldenPathRule{
			ID:        r.ID,
			Content:   capRunes(r.Content, maxGoldenPathRuleRunes),
			Author:    r.Author,
			WrittenAt: r.WrittenAt,
		})
	}
	return out
}

// capRunes truncates s to at most n runes, appending a visible marker when it
// cuts — consistent with budget.go's never-silent-truncation discipline.
func capRunes(s string, n int) string {
	if n <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= n {
		return s
	}
	return string(runes[:n]) + " …[rule truncated to the per-rule length cap]"
}
