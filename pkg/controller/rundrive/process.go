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
	"database/sql"
	"sort"

	api "github.com/K8squad/K8squad/api/v1alpha1"
	"github.com/K8squad/K8squad/pkg/coord"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// process.go — ISI-7957 (ISI-7946 WS-C): controller-side resolution of the
// settling manager's WS-A Process for the terminal process engine.
//
// The engine (coord.AdvanceManagerProcess) writes; THIS resolver decides,
// over the controller's client — the same division of labor as the WS-B
// upward spine (upward.go): the coord layer stays CR-blind, the controller
// resolves the org facts and hands them in as plain data, and every
// unresolvable fact degrades to a nil plan rather than a wrong dispatch.
//
// The cheap SQL gate comes FIRST: only a WS-B hand-off wake (a child of an
// item with an upward hand-off row addressed to the settling agent) pays
// the CR reads — every ordinary settle resolves nil without touching the
// API server. Then: the wake item's team, the Team CR, the seated
// composition agents, the settling manager's Role, and its Spec.Process —
// every stage's RoleRef resolved to a seated composition agent (the WS-B
// resolver's deterministic name-sorted first pick when several agents share
// a Role). ANY stage that does not resolve disarms the engine for this
// settle: a missing dispatch is recoverable, a wrong one is not.

// ProcessPlanResolver resolves, for one terminal settle, the settling
// manager's Process as a coord.ProcessPlan — or nil when the engine must
// stay off for that settle (fail-closed on every unresolvable fact).
type ProcessPlanResolver func(ctx context.Context, workItemID, runID string) *coord.ProcessPlan

// WithProcessPlanResolver opts this runner into the WS-C process engine
// (ISI-7957): the terminal settle then advances the manager's Process on
// completion hand-off wakes. Nil (the default) leaves the runner on pure
// WS-B behavior.
func (r *ProdRunner) WithProcessPlanResolver(f ProcessPlanResolver) *ProdRunner {
	r.processResolver = f
	return r
}

// WithProcessPlanResolver opts these claims into the WS-C process engine
// (ISI-7957), mirroring the runner: the death-after-re-entry terminal path
// settles the same completion hand-offs the machine's Terminal effect does.
// Today that path settles only failed/cancelled terminals (the engine's
// silent no-ops) — the seam stays wired so a future succeeded-capable
// re-entry cannot bypass the engine, exactly like the WS-B spine.
func (c *ProdClaims) WithProcessPlanResolver(f ProcessPlanResolver) *ProdClaims {
	c.processResolver = f
	return c
}

// NewProcessPlanResolver binds the WS-C resolution to db (the coord record)
// and c (the controller's client). The returned resolver is safe for
// concurrent use: it holds no state beyond the two handles.
func NewProcessPlanResolver(db *sql.DB, c client.Client) ProcessPlanResolver {
	return func(ctx context.Context, workItemID, _ string) *coord.ProcessPlan {
		if ctx == nil {
			ctx = context.Background()
		}

		// (1) The cheap gate: is the settling item a WS-B hand-off wake —
		// a child of an item with an upward hand-off row whose manager IS
		// the wake's requested_agent (the agent whose run is settling)?
		// Anything else is a process entry or an ordinary item: nil, no CR
		// reads. The latest hand-off row names the wake that minted this
		// child; the engine's own marker discipline makes any ambiguity
		// convergent.
		var parent, requested, addressed sql.NullString
		const wake = `
			SELECT w.parent_id::text,
			       COALESCE(w.requested_agent, ''),
			       COALESCE((SELECT h.manager FROM coord.upward_handoff h
			                  WHERE h.work_item_id = w.parent_id
			                  ORDER BY h.pushed_at DESC LIMIT 1), '')
			  FROM coord.work_item w
			 WHERE w.id = $1::uuid`
		if err := db.QueryRowContext(ctx, wake, workItemID).Scan(&parent, &requested, &addressed); err != nil {
			return nil
		}
		if !parent.Valid || requested.String == "" || addressed.String != requested.String {
			return nil
		}
		manager := requested.String

		// (2) The Team CR by uid (the wake copied project/team from the
		// settling item); agents live in its reconciled squad namespace.
		var teamID sql.NullString
		const facts = `SELECT team_id::text FROM coord.work_item WHERE id = $1::uuid`
		if err := db.QueryRowContext(ctx, facts, workItemID).Scan(&teamID); err != nil {
			return nil
		}
		if !teamID.Valid {
			return nil
		}
		var teams api.TeamList
		if err := c.List(ctx, &teams); err != nil {
			return nil
		}
		var team *api.Team
		for i := range teams.Items {
			if string(teams.Items[i].UID) == teamID.String {
				team = &teams.Items[i]
				break
			}
		}
		if team == nil || team.Status.Namespace == "" {
			return nil
		}
		ns := team.Status.Namespace

		// (3) The seated composition agents in the squad namespace (intake
		// dispatches a requested_agent only against Team.Spec.Agents).
		var agents api.AgentList
		if err := c.List(ctx, &agents, client.InNamespace(ns)); err != nil {
			return nil
		}
		seated := make(map[string]struct{}, len(team.Spec.Agents))
		for _, ref := range team.Spec.Agents {
			seated[ref.Name] = struct{}{}
		}

		// (4) The settling manager agent's Role (the runScopesFor listing
		// pattern: role namespace defaults to the agent's own).
		managerRole, roleNS := "", ns
		for i := range agents.Items {
			if agents.Items[i].Name == manager {
				managerRole = agents.Items[i].Spec.RoleRef.Name
				if agents.Items[i].Spec.RoleRef.Namespace != "" {
					roleNS = agents.Items[i].Spec.RoleRef.Namespace
				}
				break
			}
		}
		if managerRole == "" {
			return nil
		}

		// (5) The manager's Role: Spec.Process is the engine's script. A
		// manager without a Process runs pure WS-B behavior (nil plan).
		var roles api.RoleList
		if err := c.List(ctx, &roles, client.InNamespace(roleNS)); err != nil {
			return nil
		}
		var role *api.Role
		for i := range roles.Items {
			if roles.Items[i].Name == managerRole {
				role = &roles.Items[i]
				break
			}
		}
		if role == nil || len(role.Spec.Process) == 0 {
			return nil
		}

		// (6) Every stage's owner: the seated agents holding the stage's
		// RoleRef, deterministic name-sorted first (the WS-B resolver's
		// pick). A stage that resolves to no seated agent disarms the
		// engine — fail-closed.
		roleAgents := make(map[string][]string)
		for i := range agents.Items {
			a := &agents.Items[i]
			if _, ok := seated[a.Name]; !ok {
				continue
			}
			roleAgents[a.Spec.RoleRef.Name] = append(roleAgents[a.Spec.RoleRef.Name], a.Name)
		}
		stages := make([]coord.ProcessStagePlan, 0, len(role.Spec.Process))
		for _, st := range role.Spec.Process {
			if st.Stage == "" || st.RoleRef.Name == "" {
				return nil
			}
			names := roleAgents[st.RoleRef.Name]
			if len(names) == 0 {
				return nil
			}
			sort.Strings(names)
			stages = append(stages, coord.ProcessStagePlan{Stage: st.Stage, Agent: names[0]})
		}
		return &coord.ProcessPlan{Manager: manager, Stages: stages}
	}
}
