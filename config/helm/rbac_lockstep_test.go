// Package helm holds guard tests for the control-plane chart. The operator
// ClusterRole in templates/control-plane/rbac.yaml is a hand-maintained copy of
// config/rbac/role.yaml (the controller-gen +kubebuilder marker output). This
// test fails the build if the two diverge, so a future `make manifests` change
// to role.yaml can't silently leave the Helm-installed grant behind (ISI-3494 L4).
package helm

import (
	"os"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
	"sigs.k8s.io/yaml"
)

type ruleDoc struct {
	Rules []rbacv1.PolicyRule `json:"rules"`
}

// normalize sorts the rule list and every string slice inside each rule so the
// comparison is order-insensitive (controller-gen and the hand copy may list
// apiGroups/resources/verbs in different orders without any real divergence).
func normalize(rules []rbacv1.PolicyRule) []rbacv1.PolicyRule {
	out := make([]rbacv1.PolicyRule, len(rules))
	copy(out, rules)
	for i := range out {
		sort.Strings(out[i].APIGroups)
		sort.Strings(out[i].Resources)
		sort.Strings(out[i].Verbs)
		sort.Strings(out[i].ResourceNames)
		sort.Strings(out[i].NonResourceURLs)
	}
	sort.Slice(out, func(a, b int) bool {
		return strings.Join(out[a].APIGroups, ",")+"|"+strings.Join(out[a].Resources, ",") <
			strings.Join(out[b].APIGroups, ",")+"|"+strings.Join(out[b].Resources, ",")
	})
	return out
}

// operatorRulesFromChart slices the first `rules:` block (the -operator
// ClusterRole, the first document) out of the chart template. The rules block is
// plain YAML — the Helm templating in rbac.yaml only appears in metadata — so it
// unmarshals cleanly on its own without rendering the chart.
func operatorRulesFromChart(t *testing.T, chart string) []rbacv1.PolicyRule {
	t.Helper()
	lines := strings.Split(chart, "\n")
	start := -1
	for i, l := range lines {
		if l == "rules:" { // column-0 `rules:` = the operator ClusterRole's block
			start = i
			break
		}
	}
	if start < 0 {
		t.Fatalf("no top-level `rules:` block found in rbac.yaml")
	}
	end := len(lines)
	for i := start + 1; i < len(lines); i++ {
		if strings.HasPrefix(lines[i], "---") {
			end = i
			break
		}
	}
	var doc ruleDoc
	if err := yaml.Unmarshal([]byte(strings.Join(lines[start:end], "\n")), &doc); err != nil {
		t.Fatalf("parse operator rules from chart: %v", err)
	}
	return doc.Rules
}

func TestOperatorClusterRoleMatchesGeneratedRole(t *testing.T) {
	roleYAML, err := os.ReadFile("../rbac/role.yaml")
	if err != nil {
		t.Fatalf("read config/rbac/role.yaml: %v", err)
	}
	var gen ruleDoc
	if err := yaml.Unmarshal(roleYAML, &gen); err != nil {
		t.Fatalf("parse config/rbac/role.yaml: %v", err)
	}

	chartYAML, err := os.ReadFile("templates/control-plane/rbac.yaml")
	if err != nil {
		t.Fatalf("read chart rbac.yaml: %v", err)
	}
	chartRules := operatorRulesFromChart(t, string(chartYAML))

	if len(gen.Rules) == 0 {
		t.Fatal("config/rbac/role.yaml has no rules — generation likely broken")
	}
	if want, got := normalize(gen.Rules), normalize(chartRules); !reflect.DeepEqual(want, got) {
		t.Fatalf("operator ClusterRole drift: chart rbac.yaml does not match config/rbac/role.yaml.\n"+
			"Re-run `make manifests` and mirror the rules into config/helm/templates/control-plane/rbac.yaml.\n"+
			"generated (role.yaml):\n%+v\n\nchart (rbac.yaml):\n%+v", want, got)
	}
}

// chartDoc is one `---`-delimited document from the (still-templated) chart,
// with its kind and metadata.name pulled out. metaName is anchored to the first
// `  name:` line under `metadata:` — NOT any substring of the document — so a
// role's explanatory comment or a roleRef that mentions a name can't be mistaken
// for the object's own identity.
type chartDoc struct {
	kind     string
	metaName string
	body     string
}

// splitChartDocs parses the chart into per-document (kind, metadata.name, body)
// tuples. metadata.name stays Helm-templated (`{{ include ... }}-<suffix>`), so
// callers match on its suffix; the body is used for the plain-YAML rules block.
func splitChartDocs(chart string) []chartDoc {
	var docs []chartDoc
	for _, body := range strings.Split(chart, "\n---") {
		var d chartDoc
		d.body = body
		inMeta := false
		for _, l := range strings.Split(body, "\n") {
			switch {
			case strings.HasPrefix(l, "kind: "):
				d.kind = strings.TrimSpace(strings.TrimPrefix(l, "kind:"))
			case l == "metadata:":
				inMeta = true
			case inMeta && strings.HasPrefix(l, "  name:") && d.metaName == "":
				d.metaName = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(l), "name:"))
				inMeta = false // first name under metadata is the object's own
			}
		}
		docs = append(docs, d)
	}
	return docs
}

// clusterRoleRulesByName slices the `rules:` block out of the ClusterRole
// document whose metadata.name ends in the given suffix. The rules block is
// plain YAML — templating only appears in metadata — so it unmarshals on its own
// without rendering the chart. Selection is anchored to kind + metadata.name, so
// a rename of the object (leaving stale comment/roleRef text) fails the lookup
// instead of silently matching the wrong document.
func clusterRoleRulesByName(t *testing.T, chart, suffix string) []rbacv1.PolicyRule {
	t.Helper()
	for _, d := range splitChartDocs(chart) {
		if d.kind != "ClusterRole" || !strings.HasSuffix(d.metaName, "-"+suffix) {
			continue
		}
		lines := strings.Split(d.body, "\n")
		start := -1
		for i, l := range lines {
			if l == "rules:" {
				start = i
				break
			}
		}
		if start < 0 {
			t.Fatalf("ClusterRole %q has no top-level `rules:` block", suffix)
		}
		var parsed ruleDoc
		if err := yaml.Unmarshal([]byte(strings.Join(lines[start:], "\n")), &parsed); err != nil {
			t.Fatalf("parse %q rules: %v", suffix, err)
		}
		return parsed.Rules
	}
	t.Fatalf("no ClusterRole with metadata.name ending %q found in rbac.yaml", "-"+suffix)
	return nil
}

// TestApiserverClusterRoleLeastPrivilege pins the apiserver compose-write grant
// to exactly the verbs the code exercises. Without this guard the apiserver
// ClusterRole, its verbs, or a resource could silently regress — the existing
// lockstep test only inspects the first (operator) rules block — and re-open the
// kube-layer 403 this change (ISI-3550) fixed. The DIRECT client (client.New)
// does get+create+update on every compose kind and list only on teams; no
// patch, no delete. WATCH (ISI-8719/ISI-8720): every ksquad.io kind granted
// `list` is ALSO read through the shared informer cache
// (internal/apiserver/cache.go NewCacheReader); each informer holds a WATCH
// open after its initial LIST, so list-without-watch left the Project informer
// unhealthy, WaitForCacheSync blocked and console project creation spun
// forever (live on k8squad-test onboarding, 2026-12-31). `watch` joins every
// listed kind — pinned by TestApiserverClusterRoleCachesWatchGuard. Update this expectation only when
// the compose client's verb usage actually changes (internal/apiserver/composecrd.go).
// agents also carries `list` (ISI-3680 F1): credentialtest.go agentsReferencing()
// lists agents to mirror per-agent test-result annotations — without it the
// canonical chart 403s that List and the per-agent mirror silently no-ops.
// projects carries `list` and egresspolicies is a read-only get+list grant
// (ISI-3891): the credential-test BYO probe guard (pkg/probeegress) lists
// EgressPolicies and Projects in the caller's namespace to constrain probe
// egress to the squad's declared allowlist — a silent 403 there would
// fail-close every BYO test-connection with a 502.
// otelconfigs is a get+list+create+update grant (ISI-3916 read half, ISI-3954
// write half): the Story A OTelConfig read model Lists the cluster-scoped
// OTelConfig through the shared informer cache (the informer syncs on its initial
// LIST, so without `list` the cache never syncs and GET /api/otelconfig hangs then
// 504s), and the ISI-3954 write surface (OTelConfigWriteService, PUT/POST
// /api/otelconfig) upserts the single CR named "default" via the direct client —
// name-only Get-then-Create-or-Update — so it adds `create`+`update`. No
// patch/delete; status stays operator-owned.
// roles adds `list` and agentruntimes+runs are read-only get+list grants
// (ISI-3932): the Agents org read model (org.go load()/AgentRuns/AgentStatuses)
// and the squad overview read model (overview.go) List Roles, AgentRuntimes and
// Runs through the SAME shared informer cache. The admin fleet-wide projections
// (ADR-039) List Runs across all namespaces, and even the team-scoped reads use
// the cluster-scoped informer — so, exactly like otelconfigs, `list` is what
// unblocks each cache; without it the cluster-scoped LIST 403s, the informer
// never syncs, and /api/squad/overview + /api/agents/* fail. roles keeps its
// compose write verbs; agentruntimes/runs are read-only (operator-owned CRs).
// skills adds `list` (ISI-3963) for the same reason: the fleet-aware skill list
// read model (fleetlist.go Skills()) Lists Skills through the shared informer
// cache, so GET /api/squad/skills needs the cluster-scoped LIST to unblock it.
// pods + services (ISI-4079) are the S4a reader-pod launcher grant: the
// apiserver creates/deletes reader pods + paired ClusterIP Services in team
// sandbox namespaces and the AC6 orphan sweep Lists pods cluster-wide.
func TestApiserverClusterRoleLeastPrivilege(t *testing.T) {
	chartYAML, err := os.ReadFile("templates/control-plane/rbac.yaml")
	if err != nil {
		t.Fatalf("read chart rbac.yaml: %v", err)
	}
	got := clusterRoleRulesByName(t, string(chartYAML), "apiserver")

	want := []rbacv1.PolicyRule{
		{APIGroups: []string{"ksquad.io"}, Resources: []string{"teams"}, Verbs: []string{"get", "list", "create", "update", "watch"}},
		{APIGroups: []string{"ksquad.io"}, Resources: []string{"agents"}, Verbs: []string{"get", "list", "create", "update", "watch"}},
		{APIGroups: []string{"ksquad.io"}, Resources: []string{"projects"}, Verbs: []string{"get", "list", "create", "update", "watch"}},
		{APIGroups: []string{"ksquad.io"}, Resources: []string{"skills"}, Verbs: []string{"get", "list", "create", "update", "watch"}},
		{APIGroups: []string{"ksquad.io"}, Resources: []string{"roles"}, Verbs: []string{"get", "list", "create", "update", "watch"}},
		// modelconfigs moved OFF this ClusterRole (ISI-7354): the org-default
		// singleton write/read is a namespaced Role in the release namespace —
		// see TestApiserverModelConfigRoleLeastPrivilege below. A cluster-scoped
		// grant let one install's apiserver mutate another install's default.
		{APIGroups: []string{"ksquad.io"}, Resources: []string{"agentruntimes", "runs"}, Verbs: []string{"get", "list", "watch"}},
		{APIGroups: []string{"ksquad.io"}, Resources: []string{"egresspolicies"}, Verbs: []string{"get", "list", "watch"}},
		{APIGroups: []string{"ksquad.io"}, Resources: []string{"otelconfigs"}, Verbs: []string{"get", "list", "create", "update", "watch"}},
		{APIGroups: []string{""}, Resources: []string{"pods"}, Verbs: []string{"get", "list", "create", "delete"}},
		{APIGroups: []string{""}, Resources: []string{"services"}, Verbs: []string{"get", "list", "create", "delete"}},
		// persistentvolumeclaims get (ISI-5685): the reader-spec resolver GETs the
		// per-Project workspace PVC by name before launching a reader pod (the
		// ISI-5574 missing-PVC guard). GET only — one PVC by name on the direct
		// client, never list/watch/write. Missing this grant turned every
		// file-explorer request into a fleet-wide untyped HTTP 500.
		{APIGroups: []string{""}, Resources: []string{"persistentvolumeclaims"}, Verbs: []string{"get"}},
		// secrets get (ISI-5420): the effective-model resolver reads the winning
		// tier's BYO endpoint Secret (in the agent's dynamic team namespace or the
		// operator namespace) through the DIRECT corev1 client. GET only — one
		// Secret by name, never list/watch/write.
		{APIGroups: []string{""}, Resources: []string{"secrets"}, Verbs: []string{"get"}},
	}
	if w, g := normalize(want), normalize(got); !reflect.DeepEqual(w, g) {
		t.Fatalf("apiserver ClusterRole drift: chart rbac.yaml grant is not the least-privilege set.\n"+
			"If the compose client's verb usage changed, update both the chart and this test in lockstep.\n"+
			"want:\n%+v\n\ngot:\n%+v", w, g)
	}

	// The grant is useless without the binding to the apiserver ServiceAccount.
	// Inspect the ONE apiserver ClusterRoleBinding document (anchored to its own
	// metadata.name) and verify inside that same document that its roleRef points
	// at the apiserver ClusterRole AND its subject is the ksquad-apiserver SA — so
	// a deleted apiserver binding can't be masked by an unrelated binding (e.g.
	// scm-webhook) elsewhere in the file satisfying the checks independently.
	assertApiserverBinding(t, string(chartYAML))
}

// roleRulesByName slices the `rules:` block out of the namespaced Role document
// whose metadata.name ends in the given suffix. Same discipline as
// clusterRoleRulesByName but anchored to kind: Role (the model-endpoint Secret
// write, ISI-5005, is a namespaced Role in the operator namespace, not a
// ClusterRole). The rules block is plain YAML — templating only appears in
// metadata (name/namespace) — so it unmarshals on its own.
// TestApiserverClusterRoleCachesWatchGuard (ISI-8720, parent ISI-8719): every
// ksquad.io kind the apiserver ClusterRole grants `list` on is read through the
// shared informer cache (internal/apiserver/cache.go NewCacheReader: the read
// models in teams.go, org.go, overview.go, fleetlist.go, otelconfig.go and the
// compose path's projects). A controller-runtime informer syncs on its initial
// LIST and then holds a WATCH open; without `watch` the WATCH 403s silently in
// prod — the informer goes unhealthy, WaitForCacheSync blocks and the console
// project-create form spins forever (live incident 2026-12-31 on the
// k8squad-test onboarding install: hotfixed live, made durable here).
// LeastPrivilege pins exact verb sets, but a NEW cached kind only carries
// whatever verbs its author writes — this guard makes
// "ksquad.io + list => watch" explicit so the gap cannot recur.
func TestApiserverClusterRoleCachesWatchGuard(t *testing.T) {
	chartYAML, err := os.ReadFile("templates/control-plane/rbac.yaml")
	if err != nil {
		t.Fatalf("read chart rbac.yaml: %v", err)
	}
	rules := clusterRoleRulesByName(t, string(chartYAML), "apiserver")
	for _, r := range rules {
		if len(r.APIGroups) != 1 || r.APIGroups[0] != "ksquad.io" {
			continue
		}
		var hasList, hasWatch bool
		for _, v := range r.Verbs {
			switch v {
			case "list":
				hasList = true
			case "watch":
				hasWatch = true
			}
		}
		if hasList && !hasWatch {
			t.Errorf("apiserver ClusterRole grants list without watch on ksquad.io %v: the shared informer cache cannot hold its WATCH open, so the informer never syncs and reads 403 or hang in prod (ISI-8719/ISI-8720)", r.Resources)
		}
	}
}

func roleRulesByName(t *testing.T, chart, suffix string) []rbacv1.PolicyRule {
	t.Helper()
	for _, d := range splitChartDocs(chart) {
		if d.kind != "Role" || !strings.HasSuffix(d.metaName, "-"+suffix) {
			continue
		}
		lines := strings.Split(d.body, "\n")
		start := -1
		for i, l := range lines {
			if l == "rules:" {
				start = i
				break
			}
		}
		if start < 0 {
			t.Fatalf("Role %q has no top-level `rules:` block", suffix)
		}
		var parsed ruleDoc
		if err := yaml.Unmarshal([]byte(strings.Join(lines[start:], "\n")), &parsed); err != nil {
			t.Fatalf("parse %q rules: %v", suffix, err)
		}
		return parsed.Rules
	}
	t.Fatalf("no Role with metadata.name ending %q found in rbac.yaml", "-"+suffix)
	return nil
}

// roleName returns the (template-stripped) metadata.name of the Role document
// whose name ends in the given suffix, so a RoleBinding assertion can require
// roleRef to point at that EXACT object.
func roleName(t *testing.T, chart, suffix string) string {
	t.Helper()
	for _, d := range splitChartDocs(chart) {
		if d.kind == "Role" && strings.HasSuffix(d.metaName, "-"+suffix) {
			return stripTemplates(d.metaName)
		}
	}
	t.Fatalf("no Role with metadata.name ending %q found in rbac.yaml", "-"+suffix)
	return ""
}

// TestApiserverModelEndpointRoleLeastPrivilege pins the ISI-5005 model-endpoint
// Secret-write grant to exactly the verbs the code exercises. POST
// /api/modelendpoints upserts a BYO endpoint Secret (get-then-create-or-update)
// and GET /api/modelendpoints Lists them by label, both in the operator namespace
// — so the least-privilege set is secrets get+list+create+update, scoped to a
// NAMESPACED Role (the target namespace is fixed at install time, unlike the
// dynamic-team managed-credential ClusterRole in deploy/helm). No watch (direct
// client, no informers), no patch/delete. Update this expectation only when the
// model-endpoint client's verb usage actually changes
// (internal/apiserver/modelendpoints.go).
func TestApiserverModelEndpointRoleLeastPrivilege(t *testing.T) {
	chartYAML, err := os.ReadFile("templates/control-plane/rbac.yaml")
	if err != nil {
		t.Fatalf("read chart rbac.yaml: %v", err)
	}
	got := roleRulesByName(t, string(chartYAML), "apiserver-model-endpoint")

	want := []rbacv1.PolicyRule{
		{APIGroups: []string{""}, Resources: []string{"secrets"}, Verbs: []string{"get", "list", "create", "update"}},
	}
	if w, g := normalize(want), normalize(got); !reflect.DeepEqual(w, g) {
		t.Fatalf("apiserver model-endpoint Role drift: chart rbac.yaml grant is not the least-privilege set.\n"+
			"If the model-endpoint client's verb usage changed, update both the chart and this test in lockstep.\n"+
			"want:\n%+v\n\ngot:\n%+v", w, g)
	}

	// The grant is useless without the namespaced RoleBinding to the apiserver SA;
	// an EXTRA subject would be an unintended recipient of this Secret-write grant.
	assertNamespacedRoleBinding(t, string(chartYAML), "apiserver-model-endpoint", "ksquad-apiserver")
}

// TestApiserverModelConfigRoleLeastPrivilege pins the ISI-7354 org-default
// ModelConfig grant: get+create+update on modelconfigs in a NAMESPACED Role in
// the release namespace — never the ClusterRole. Until ISI-7354 this rule rode
// the cluster-scoped apiserver ClusterRole with the compose write target
// hardcoded to "k8squad-system", so on a cluster hosting several installs one
// apiserver could MUTATE another install's org-default singleton (observed
// live when a fresh onboarding-lane install bumped the shared install's
// default rev 3→4). The code now targets the release namespace
// ($POD_NAMESPACE, the same ns the chart seeds via templates/modelconfig.yaml),
// so the least-privilege grant is the namespaced Role: get = GET
// /api/modelconfig hydration + the upsert's Get-then-Create-or-Update + the
// effective-model resolver's direct singleton Get; create+update = the upsert.
// No list/watch (fixed singleton, direct client, no informers), no
// patch/delete. Update this expectation only when the compose modelconfig verb
// usage actually changes (internal/apiserver/composecrd.go planModelConfig).
func TestApiserverModelConfigRoleLeastPrivilege(t *testing.T) {
	chartYAML, err := os.ReadFile("templates/control-plane/rbac.yaml")
	if err != nil {
		t.Fatalf("read chart rbac.yaml: %v", err)
	}
	got := roleRulesByName(t, string(chartYAML), "apiserver-modelconfig")

	want := []rbacv1.PolicyRule{
		{APIGroups: []string{"ksquad.io"}, Resources: []string{"modelconfigs"}, Verbs: []string{"get", "create", "update"}},
	}
	if w, g := normalize(want), normalize(got); !reflect.DeepEqual(w, g) {
		t.Fatalf("apiserver modelconfig Role drift: chart rbac.yaml grant is not the least-privilege set.\n"+
			"If the compose modelconfig verb usage changed, update both the chart and this test in lockstep.\n"+
			"want:\n%+v\n\ngot:\n%+v", w, g)
	}

	// The grant is useless without the namespaced RoleBinding to the apiserver
	// SA; an EXTRA subject would be an unintended recipient of this grant.
	assertNamespacedRoleBinding(t, string(chartYAML), "apiserver-modelconfig", "ksquad-apiserver")

	// Containment guard: the ClusterRole must NOT still carry a modelconfigs
	// grant — that is the cross-install mutation vector ISI-7354 closes.
	for _, rule := range clusterRoleRulesByName(t, string(chartYAML), "apiserver") {
		for _, res := range rule.Resources {
			if res == "modelconfigs" {
				t.Fatalf("modelconfigs still granted in the apiserver ClusterRole — the org-default singleton write must stay namespaced (ISI-7354)")
			}
		}
	}
}

// assertNamespacedRoleBinding is the namespaced (kind: Role) analog of
// assertComponentBinding: it finds the RoleBinding whose metadata.name ends in
// "-"+suffix and requires roleRef to equal the Role of the same suffix (kind Role)
// and subjects to be exactly one ServiceAccount subject named saName in the chart
// namespace.
func assertNamespacedRoleBinding(t *testing.T, chart, suffix, saName string) {
	t.Helper()
	wantRoleRef := rbacv1.RoleRef{
		APIGroup: "rbac.authorization.k8s.io",
		Kind:     "Role",
		Name:     roleName(t, chart, suffix),
	}
	wantSubjects := []rbacv1.Subject{{
		Kind:      "ServiceAccount",
		Name:      saName,
		Namespace: nsMarker, // the chart namespace {{ $ns }}
	}}

	for _, d := range splitChartDocs(chart) {
		if d.kind != "RoleBinding" || !strings.HasSuffix(d.metaName, "-"+suffix) {
			continue
		}
		var parsed struct {
			RoleRef  rbacv1.RoleRef   `json:"roleRef"`
			Subjects []rbacv1.Subject `json:"subjects"`
		}
		if err := yaml.Unmarshal([]byte(stripTemplates("roleRef:\n"+sectionAfter(d.body, "roleRef:")+"\nsubjects:\n"+sectionAfter(d.body, "subjects:"))), &parsed); err != nil {
			t.Fatalf("parse %s binding: %v", suffix, err)
		}
		if !reflect.DeepEqual(parsed.RoleRef, wantRoleRef) {
			t.Fatalf("%s RoleBinding roleRef mismatch.\nwant: %+v\ngot:  %+v", suffix, wantRoleRef, parsed.RoleRef)
		}
		if !reflect.DeepEqual(parsed.Subjects, wantSubjects) {
			t.Fatalf("%s RoleBinding subjects mismatch (extra/altered subject = unintended grantee).\nwant: %+v\ngot:  %+v", suffix, wantSubjects, parsed.Subjects)
		}
		return
	}
	t.Fatalf("no RoleBinding with metadata.name ending -%s found in rbac.yaml", suffix)
}

// nsMarker is the token the chart-namespace action `{{ $ns }}` maps to. It is
// DISTINCT from the generic action token so the binding guard can require the
// subject namespace to come from `{{ $ns }}` specifically — a hardcoded or
// otherwise-templated namespace (e.g. `default`) then fails instead of passing.
const nsMarker = "NS_TPL"

// tplNS matches the chart-namespace action `{{ $ns }}` (tolerating whitespace /
// `-` trim markers); tplAction matches any remaining Helm action. stripTemplates
// applies the namespace one FIRST so the snippet unmarshals as plain YAML with
// `{{ $ns }}` preserved as nsMarker and every other action collapsed to "TPL".
var (
	tplNS     = regexp.MustCompile(`\{\{-?\s*\$ns\s*-?\}\}`)
	tplAction = regexp.MustCompile(`\{\{[^}]*\}\}`)
)

func stripTemplates(s string) string {
	s = tplNS.ReplaceAllString(s, nsMarker)
	return tplAction.ReplaceAllString(s, "TPL")
}

// clusterRoleName returns the (template-stripped) metadata.name of the
// ClusterRole document whose name ends in the given suffix, so the binding
// assertion can require roleRef to point at that EXACT object rather than any
// name sharing the suffix.
func clusterRoleName(t *testing.T, chart, suffix string) string {
	t.Helper()
	for _, d := range splitChartDocs(chart) {
		if d.kind == "ClusterRole" && strings.HasSuffix(d.metaName, "-"+suffix) {
			return stripTemplates(d.metaName)
		}
	}
	t.Fatalf("no ClusterRole with metadata.name ending %q found in rbac.yaml", "-"+suffix)
	return ""
}

// assertApiserverBinding finds the ClusterRoleBinding whose metadata.name ends
// in "-apiserver" and, within that single document, PARSES its roleRef and
// subjects and requires EXACT matches: roleRef must equal the expected RoleRef
// (apiGroup rbac.authorization.k8s.io, kind ClusterRole, the exact apiserver
// ClusterRole name) and the complete subjects slice must equal exactly one
// expected ServiceAccount subject (kind/name/namespace, empty apiGroup). Exact
// comparison catches a role-name typo (e.g. other-apiserver), a wrong/blank
// apiGroup, a wrong namespace, AND any EXTRA subject — an extra subject would be
// an unintended recipient of these cluster-wide compose-write privileges.
func assertApiserverBinding(t *testing.T, chart string) {
	t.Helper()
	wantRoleRef := rbacv1.RoleRef{
		APIGroup: "rbac.authorization.k8s.io",
		Kind:     "ClusterRole",
		Name:     clusterRoleName(t, chart, "apiserver"),
	}
	wantSubjects := []rbacv1.Subject{{
		Kind:      "ServiceAccount",
		Name:      "ksquad-apiserver",
		Namespace: nsMarker, // the chart namespace {{ $ns }}
	}}

	for _, d := range splitChartDocs(chart) {
		if d.kind != "ClusterRoleBinding" || !strings.HasSuffix(d.metaName, "-apiserver") {
			continue
		}

		var parsed struct {
			RoleRef  rbacv1.RoleRef   `json:"roleRef"`
			Subjects []rbacv1.Subject `json:"subjects"`
		}
		if err := yaml.Unmarshal([]byte(stripTemplates("roleRef:\n"+sectionAfter(d.body, "roleRef:")+"\nsubjects:\n"+sectionAfter(d.body, "subjects:"))), &parsed); err != nil {
			t.Fatalf("parse apiserver binding: %v", err)
		}
		if !reflect.DeepEqual(parsed.RoleRef, wantRoleRef) {
			t.Fatalf("apiserver ClusterRoleBinding roleRef mismatch.\nwant: %+v\ngot:  %+v", wantRoleRef, parsed.RoleRef)
		}
		if !reflect.DeepEqual(parsed.Subjects, wantSubjects) {
			t.Fatalf("apiserver ClusterRoleBinding subjects mismatch (extra/altered subject = unintended grantee).\nwant: %+v\ngot:  %+v", wantSubjects, parsed.Subjects)
		}
		return
	}
	t.Fatal("no ClusterRoleBinding with metadata.name ending -apiserver found in rbac.yaml")
}

// TestMemoryClusterRoleLeastPrivilege pins the memory service's Team-agent
// resolver grant (ISI-4743, ADR-0024 §8) to exactly the verbs the code exercises.
// cmd/memory stands up a shared informer cache over Team CRs
// (internal/memory/teamresolver.go NewTeamCacheReader → controller-runtime
// cache.New) so work_item_assign can authorize the target implementer against the
// item's Team composition (agent-∈-Team). A controller-runtime informer marks
// HasSynced after its initial LIST and keeps a WATCH open, so the grant is
// get+list+watch on teams — READ-ONLY (the operator owns Teams), cluster-scoped
// (Team namespaces are provisioned dynamically). Without this guard the grant
// could silently widen (e.g. to write verbs) or narrow (dropping watch, breaking
// the informer). Kept in lockstep with the chart and teamresolver.go.
func TestMemoryClusterRoleLeastPrivilege(t *testing.T) {
	chartYAML, err := os.ReadFile("templates/control-plane/rbac.yaml")
	if err != nil {
		t.Fatalf("read chart rbac.yaml: %v", err)
	}
	got := clusterRoleRulesByName(t, string(chartYAML), "memory")

	want := []rbacv1.PolicyRule{
		{APIGroups: []string{"ksquad.io"}, Resources: []string{"teams"}, Verbs: []string{"get", "list", "watch"}},
	}
	if w, g := normalize(want), normalize(got); !reflect.DeepEqual(w, g) {
		t.Fatalf("memory ClusterRole drift: chart rbac.yaml grant is not the least-privilege set.\n"+
			"If the Team-agent resolver's read usage changed, update both the chart and this test in lockstep.\n"+
			"want:\n%+v\n\ngot:\n%+v", w, g)
	}

	// The grant is useless without the binding to the memory ServiceAccount, and an
	// EXTRA subject would be an unintended recipient of these cluster-wide Team
	// reads — so require the binding's roleRef to point at the exact memory
	// ClusterRole and its subjects to be exactly the ksquad-memory SA.
	assertComponentBinding(t, string(chartYAML), "memory", "ksquad-memory")
}

// assertComponentBinding is the generalized form of assertApiserverBinding: it
// finds the ClusterRoleBinding whose metadata.name ends in "-"+suffix and, within
// that single document, requires roleRef to equal the ClusterRole of the same
// suffix and subjects to be exactly one ServiceAccount subject named saName in the
// chart namespace. Exact comparison catches a role-name typo, a wrong/blank
// apiGroup or namespace, and any EXTRA (unintended) subject.
func assertComponentBinding(t *testing.T, chart, suffix, saName string) {
	t.Helper()
	wantRoleRef := rbacv1.RoleRef{
		APIGroup: "rbac.authorization.k8s.io",
		Kind:     "ClusterRole",
		Name:     clusterRoleName(t, chart, suffix),
	}
	wantSubjects := []rbacv1.Subject{{
		Kind:      "ServiceAccount",
		Name:      saName,
		Namespace: nsMarker, // the chart namespace {{ $ns }}
	}}

	for _, d := range splitChartDocs(chart) {
		if d.kind != "ClusterRoleBinding" || !strings.HasSuffix(d.metaName, "-"+suffix) {
			continue
		}
		var parsed struct {
			RoleRef  rbacv1.RoleRef   `json:"roleRef"`
			Subjects []rbacv1.Subject `json:"subjects"`
		}
		if err := yaml.Unmarshal([]byte(stripTemplates("roleRef:\n"+sectionAfter(d.body, "roleRef:")+"\nsubjects:\n"+sectionAfter(d.body, "subjects:"))), &parsed); err != nil {
			t.Fatalf("parse %s binding: %v", suffix, err)
		}
		if !reflect.DeepEqual(parsed.RoleRef, wantRoleRef) {
			t.Fatalf("%s ClusterRoleBinding roleRef mismatch.\nwant: %+v\ngot:  %+v", suffix, wantRoleRef, parsed.RoleRef)
		}
		if !reflect.DeepEqual(parsed.Subjects, wantSubjects) {
			t.Fatalf("%s ClusterRoleBinding subjects mismatch (extra/altered subject = unintended grantee).\nwant: %+v\ngot:  %+v", suffix, wantSubjects, parsed.Subjects)
		}
		return
	}
	t.Fatalf("no ClusterRoleBinding with metadata.name ending -%s found in rbac.yaml", suffix)
}

// sectionAfter returns the lines from `header` up to (but excluding) the next
// top-level (column-0) key, i.e. the value block belonging to that key.
func sectionAfter(doc, header string) string {
	lines := strings.Split(doc, "\n")
	start := -1
	for i, l := range lines {
		if l == header {
			start = i + 1
			break
		}
	}
	if start < 0 {
		return ""
	}
	end := len(lines)
	for i := start; i < len(lines); i++ {
		l := lines[i]
		if l != "" && !strings.HasPrefix(l, " ") && !strings.HasPrefix(l, "-") {
			end = i
			break
		}
	}
	return strings.Join(lines[start:end], "\n")
}
