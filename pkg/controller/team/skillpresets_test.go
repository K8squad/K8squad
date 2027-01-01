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

package team

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	api "github.com/K8squad/K8squad/api/v1alpha1"
)

// TestSkillPresetsMatchConfigSkills guards the embed mirror: config/skills/ is
// the documented preset source, skillpresets/ is what the operator ships.
// They must stay byte-identical or the operator silently seeds a stale preset
// set while humans apply the fresh one (same single-source coupling as
// TestRolePresetsMatchConfigRoles, ADR-0033 D1 — ISI-8721).
func TestSkillPresetsMatchConfigSkills(t *testing.T) {
	for _, name := range SkillPresetNames {
		file := name + ".yaml"
		embedded, err := skillPresetFS.ReadFile("skillpresets/" + file)
		if err != nil {
			t.Fatalf("embedded preset %s missing: %v", file, err)
		}
		source, err := os.ReadFile(filepath.Join("..", "..", "..", "config", "skills", file))
		if err != nil {
			t.Fatalf("config/skills/%s unreadable: %v", file, err)
		}
		if string(embedded) != string(source) {
			t.Errorf("preset %s drifted: pkg/controller/team/skillpresets/%s must stay byte-identical to config/skills/%s (ISI-8721)", file, file, file)
		}
	}
}

// TestSkillPresetsSeededIntoTeamNamespace (ISI-8721, parent ISI-8719): one
// reconcile seeds the default Skill CRs into the Team's OWN namespace — the
// product shipped with ZERO default Skills, which left every new user's
// console skill list empty — and reports SkillPresetsReady=True. Objects
// carry the managed-label back-reference and deliberately no ownerReferences
// (per-namespace shared state), and keep inline bodies (git-sourced bodies
// are not delivered to runs until phase S-D).
func TestSkillPresetsSeededIntoTeamNamespace(t *testing.T) {
	const ns = "k8squad-onboarding"
	r, c := newReconciler(t, presetTeam("starter", "uid-starter", ns))
	if err := reconcileTeamIn(t, r, ns, "starter"); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	ctx := context.Background()
	for _, name := range SkillPresetNames {
		var skill api.Skill
		if err := c.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, &skill); err != nil {
			t.Fatalf("preset Skill %s: %v", name, err)
		}
		if skill.Labels[LabelTeam] != "starter" || skill.Labels[LabelTeamNamespace] != ns {
			t.Errorf("preset Skill %s labels = %v, want the team back-reference", name, skill.Labels)
		}
		if len(skill.OwnerReferences) != 0 {
			t.Errorf("preset Skill %s carries ownerReferences %v — presets are per-namespace shared state, an ownerRef would GC them from under sibling Teams (ADR-0033)", name, skill.OwnerReferences)
		}
		if skill.Spec.Source.Type != api.SkillSourceInline {
			t.Errorf("preset Skill %s source.type = %q, want inline (git bodies are not delivered to runs yet, phase S-D)", name, skill.Spec.Source.Type)
		}
		if skill.Spec.Source.Inline == "" {
			t.Errorf("preset Skill %s lost its inline body (embed/decode bug)", name)
		}
	}
	// github: the envelope role-implementer's defaultSkills resolves against
	// must keep its toolchain pin across the embed round-trip (ISI-5291).
	var gh api.Skill
	if err := c.Get(ctx, types.NamespacedName{Namespace: ns, Name: "github"}, &gh); err != nil {
		t.Fatalf("preset Skill github: %v", err)
	}
	if len(gh.Spec.Requires.Toolchains) == 0 {
		t.Errorf("preset Skill github seeded without requires.toolchains — the gh+git wiring must survive the embed round-trip")
	}

	var team api.Team
	if err := c.Get(ctx, types.NamespacedName{Namespace: ns, Name: "starter"}, &team); err != nil {
		t.Fatalf("get team: %v", err)
	}
	// Nothing seeded into the derived scaffold namespace — wrong target.
	var stray api.Skill
	if err := c.Get(ctx, types.NamespacedName{Namespace: team.Status.Namespace, Name: "task-io"}, &stray); err == nil {
		t.Errorf("preset Skill found in the scaffold namespace %s — ISI-8721 seeds the Team's own namespace", team.Status.Namespace)
	}
	ready := false
	for _, cond := range team.Status.Conditions {
		if cond.Type == condSkillPresetsReady {
			ready = true
			if cond.Status != metav1.ConditionTrue {
				t.Errorf("SkillPresetsReady = %s, want True (%s)", cond.Status, cond.Message)
			}
		}
	}
	if !ready {
		t.Errorf("SkillPresetsReady condition missing from %+v", team.Status.Conditions)
	}
}

// TestSkillPresetsSelfHeal (same ADR-0033 re-assert choice as
// TestRolePresetsSelfHeal): a deleted preset Skill CR is re-created on the
// next reconcile — the self-heal the SSA re-assert discipline was chosen for.
func TestSkillPresetsSelfHeal(t *testing.T) {
	const ns = "k8squad-onboarding"
	r, c := newReconciler(t, presetTeam("starter", "uid-starter", ns))
	if err := reconcileTeamIn(t, r, ns, "starter"); err != nil {
		t.Fatalf("initial reconcile: %v", err)
	}
	ctx := context.Background()
	var taskio api.Skill
	if err := c.Get(ctx, types.NamespacedName{Namespace: ns, Name: "task-io"}, &taskio); err != nil {
		t.Fatalf("get task-io: %v", err)
	}
	if taskio.Spec.Source.Inline == "" {
		t.Fatalf("preset Skill task-io seeded without its inline body — embed/decode bug")
	}
	if err := c.Delete(ctx, &taskio); err != nil {
		t.Fatalf("delete task-io: %v", err)
	}

	if err := reconcileTeamIn(t, r, ns, "starter"); err != nil {
		t.Fatalf("reconcile after delete: %v", err)
	}
	var restored api.Skill
	if err := c.Get(ctx, types.NamespacedName{Namespace: ns, Name: "task-io"}, &restored); err != nil {
		t.Fatalf("preset Skill task-io not re-seeded after delete — re-assert broken: %v", err)
	}
	if restored.Spec.Source.Inline == "" {
		t.Errorf("re-seeded task-io lost its inline body")
	}
	if restored.Labels[LabelTeam] != "starter" {
		t.Errorf("re-seeded task-io labels = %v, want the team back-reference", restored.Labels)
	}
}
