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
	"embed"
	"fmt"
	"io/fs"
	"sort"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	api "github.com/K8squad/K8squad/api/v1alpha1"
)

// skillPresetFS embeds the preset Skill manifests the reconciler seeds into
// every Team's home namespace (ISI-8721, closing the ISI-8719 onboarding gap):
// the default skill catalog (bmad, github, task-io). Bodies and permission
// envelopes are verbatim from the canonical skill catalog
// (K8squad/k8squad-skills @ 901f2a38) — see each file's provenance comment;
// nothing here is authored content. The files under skillpresets/ are a
// byte-identical mirror of config/skills/ — the documented source — because
// the embed directive cannot reach above the package directory;
// TestSkillPresetsMatchConfigSkills fails the build if the two copies drift
// (same single-source coupling as rolepresets/ <-> config/roles/,
// ADR-0033 D1).
//
// Why these three: the product's documented default wiring
// (examples/bmad-team/03-skills.yaml + 05-roles.yaml) attaches bmad + task-io
// to every Role, and the SHIPPED role-implementer preset references github in
// spec.defaultSkills. They are the only default skill names that trace to
// catalog bodies — per the issue's "do NOT invent arbitrary content" rule the
// remaining Role-preset refs (planning, board, review, code, test — present
// in no catalog) are NOT seeded here and stay a Product decision.
//
//go:embed skillpresets/*.yaml
var skillPresetFS embed.FS

// SkillPresetFieldManager is the server-side-apply field manager the preset
// seed applies under. Same ADR-0033 idempotency decision as the role presets:
// RE-ASSERT (SSA) — every reconcile re-applies the manifests, so a corrupted
// or hand-mangled preset self-heals on the next pass, and a prior manual
// kubectl apply of the same fields is force-taken-over (client.ForceOwnership)
// rather than quarrelled with. Operators who want tuned behavior must bring
// their own Skill CR, not edit the seeded presets: the seed wins.
const SkillPresetFieldManager = "ksquad-operator/team-skillpresets"

// SkillPresetNames are the seeded preset Skill CR names (sorted). github is
// the one name among the shipped Role presets' defaultSkills that resolves
// against the catalog; bmad + task-io are the documented attach-to-every-Role
// baseline. Console/API consumers can treat this as the default skill catalog
// a fresh Team namespace is guaranteed to carry (ISI-8719: a new user's
// console skill list must never be empty).
var SkillPresetNames = []string{"bmad", "github", "task-io"}

// skillPresetObjects parses the embedded manifests into unstructured objects
// stamped for teamObj. Namespace/labels discipline mirrors rolePresetObjects:
// the Team's OWN namespace — where Agents live and Role.spec.defaultSkills
// ObjectRefs resolve (ObjectRefs are namespace-local), NOT the derived
// ksquad-team-* execution namespace provision() scaffolds. Labels:
// managedLabels merged over the manifest's own preset labels — the
// ksquad.io/team + ksquad.io/team-namespace back-reference the
// self-healing Watches key on. OwnerReferences: deliberately NONE. A
// namespace can host several Teams and the presets are per-namespace SHARED
// state; an ownerRef to any one Team would garbage-collect the presets from
// under the other Teams on its delete (ADR-0033 constraint — same discipline
// as the role preset seed).
func skillPresetObjects(teamObj *api.Team) ([]*unstructured.Unstructured, error) {
	entries, err := fs.ReadDir(skillPresetFS, "skillpresets")
	if err != nil {
		return nil, fmt.Errorf("read embedded skill presets: %w", err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".yaml") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	objs := make([]*unstructured.Unstructured, 0, len(names))
	for _, name := range names {
		raw, err := skillPresetFS.ReadFile("skillpresets/" + name)
		if err != nil {
			return nil, fmt.Errorf("read embedded skill preset %s: %w", name, err)
		}
		obj, err := decodeSkillPreset(raw)
		if err != nil {
			return nil, fmt.Errorf("decode embedded skill preset %s: %w", name, err)
		}
		stampSkillPreset(obj, teamObj)
		objs = append(objs, obj)
	}
	return objs, nil
}

// decodeSkillPreset unmarshals one embedded manifest into unstructured form.
// The manifests are single-document YAML (a leading comment block, then the
// object under a --- separator), so sigs.k8s.io/yaml handles them directly.
// MANIFEST→unstructured (never manifest→typed→unstructured) mirrors
// decodeRolePreset: controller-runtime ≥0.25 deprecates
// Patch(ctx,obj,client.Apply,...) in favor of
// Client.Apply(runtime.ApplyConfiguration,...), and ksquad.io has no
// generated typed apply-builders — decoding straight to unstructured hands
// the SSA field manager exactly the bytes the manifest states (explicit zero
// values included). Schema validation then happens server-side against the
// Skill CRD on apply (the skill webhook additionally fail-closes dangling
// mcpToolRefs — none of the preset skills carries any).
func decodeSkillPreset(raw []byte) (*unstructured.Unstructured, error) {
	u := &unstructured.Unstructured{}
	if err := yaml.Unmarshal(raw, u); err != nil {
		return nil, err
	}
	if u.GetKind() != "Skill" {
		return nil, fmt.Errorf("unsupported preset kind %q (want Skill)", u.GetKind())
	}
	return u, nil
}

// stampSkillPreset targets obj at the Team's home namespace and merges the
// managed labels over the manifest's own preset labels (ksquad.io/skill-preset
// is kept — it identifies the preset family for humans and kubectl).
func stampSkillPreset(obj client.Object, teamObj *api.Team) {
	obj.SetNamespace(teamObj.Namespace)
	labels := obj.GetLabels()
	if labels == nil {
		labels = map[string]string{}
	}
	for k, v := range managedLabels(teamObj) {
		labels[k] = v
	}
	obj.SetLabels(labels)
}

// ensureSkillPresets seeds the preset Skill CRs into the Team's own namespace
// with server-side apply (re-assert — see SkillPresetFieldManager). Called
// from Reconcile right after the role preset seed: the starter squad's Roles
// carry spec.defaultSkills refs, and until this seed the product materialized
// ZERO Skill CRs anywhere — every new user's console skill list came up empty
// (Henrik's live onboarding report, ISI-8719) and even the one catalog-backed
// ref (role-implementer → github) dangled. A Team homed in a reserved
// control-plane namespace (ksquad-system, kube-*, default) is a
// misconfiguration: nothing is seeded there and seeded=false reports the
// skip, rather than adding preset noise to the control plane.
func (r *Reconciler) ensureSkillPresets(ctx context.Context, teamObj *api.Team) (seeded bool, err error) {
	if IsReservedNamespace(teamObj.Namespace) {
		return false, nil
	}
	objs, err := skillPresetObjects(teamObj)
	if err != nil {
		return false, err
	}
	for _, obj := range objs {
		if err := r.Apply(ctx, client.ApplyConfigurationFromUnstructured(obj), client.ForceOwnership, client.FieldOwner(SkillPresetFieldManager)); err != nil {
			return false, fmt.Errorf("apply preset %s %s/%s: %w", obj.GetKind(), obj.GetNamespace(), obj.GetName(), err)
		}
	}
	return true, nil
}
