package apiserver

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	ksquadv1 "github.com/K8squad/K8squad/api/v1alpha1"
	"github.com/K8squad/K8squad/internal/discussion"
)

// --- object builders (reuse team()/overviewScheme() from overview_test.go) -----------------------

func teamWithMembers(ns, name, uid string, agents, projects []string) *ksquadv1.Team {
	t := team(ns, name, uid)
	for _, a := range agents {
		t.Spec.Agents = append(t.Spec.Agents, ksquadv1.ObjectRef{Name: a})
	}
	for _, p := range projects {
		t.Spec.Projects = append(t.Spec.Projects, ksquadv1.ObjectRef{Name: p})
	}
	return t
}

func agentObj(ns, name, uid, runtime, role, model string, skills ...string) *ksquadv1.Agent {
	a := &ksquadv1.Agent{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, UID: types.UID(uid)},
		Spec: ksquadv1.AgentSpec{
			RuntimeRef: ksquadv1.ObjectRef{Name: runtime},
			RoleRef:    ksquadv1.ObjectRef{Name: role},
			Model:      model,
		},
	}
	for _, s := range skills {
		a.Spec.SkillRefs = append(a.Spec.SkillRefs, ksquadv1.ObjectRef{Name: s})
	}
	return a
}

func skillObj(ns, name, uid string, source ksquadv1.SkillSourceType, perms ...string) *ksquadv1.Skill {
	return &ksquadv1.Skill{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, UID: types.UID(uid)},
		Spec: ksquadv1.SkillSpec{
			Source:      ksquadv1.SkillSource{Type: source},
			Permissions: perms,
		},
	}
}

// gitSkillObj builds a fully-populated git-sourced Skill so the detail projection
// (source provenance + capability envelope + pod-assembly requires) can be asserted.
func gitSkillObj(ns, name, uid string) *ksquadv1.Skill {
	return &ksquadv1.Skill{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, UID: types.UID(uid)},
		Spec: ksquadv1.SkillSpec{
			Source: ksquadv1.SkillSource{
				Type: ksquadv1.SkillSourceGit,
				Git:  &ksquadv1.GitSkillSource{RepoRef: "github.com/acme/skills", Ref: "abc123", Path: "skills/pg"},
			},
			McpToolRefs: []ksquadv1.ObjectRef{{Name: "pg-mcp"}},
			Permissions: []string{"net:egress", "fs:write"},
			Requires:    ksquadv1.SkillRequires{Toolchains: []string{"go@1.25"}, Sidecars: []string{"dockerd"}},
		},
	}
}

func roleObj(ns, name, uid, prompt, hint string, defaultSkills ...string) *ksquadv1.Role {
	ro := &ksquadv1.Role{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, UID: types.UID(uid)},
		Spec: ksquadv1.RoleSpec{
			PromptRef:        ksquadv1.ObjectRef{Name: prompt},
			RuntimeClassHint: hint,
		},
	}
	for _, s := range defaultSkills {
		ro.Spec.DefaultSkills = append(ro.Spec.DefaultSkills, ksquadv1.ObjectRef{Name: s})
	}
	return ro
}

func newFleetReader(t *testing.T, objs ...client.Object) *ClientFleetListReader {
	t.Helper()
	c := fake.NewClientBuilder().WithScheme(overviewScheme(t)).WithObjects(objs...).Build()
	return NewClientFleetListReader(c, nil)
}

// Two-squad fleet fixture: squad-a (team alpha) and squad-b (team beta), each with one agent,
// one skill and one role in its own namespace.
func twoSquadObjs(uidA, uidB string) []client.Object {
	return []client.Object{
		teamWithMembers("squad-a", "alpha", uidA, []string{"agent-a"}, []string{"web"}),
		teamWithMembers("squad-b", "beta", uidB, []string{"agent-b"}, []string{"api", "cli"}),
		agentObj("squad-a", "agent-a", "ag-a", "claude", "dev", "claude-opus", "sk-a"),
		agentObj("squad-b", "agent-b", "ag-b", "codex", "qa", "gpt-5"),
		skillObj("squad-a", "sk-a", "s-a", ksquadv1.SkillSourceInline, "fs:read"),
		skillObj("squad-b", "sk-b", "s-b", ksquadv1.SkillSourceGit, "net:egress", "fs:write"),
		roleObj("squad-a", "dev", "r-a", "dev-prompt", "gpu", "sk-a"),
		roleObj("squad-b", "qa", "r-b", "qa-prompt", ""),
	}
}

const (
	fleetUIDA = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	fleetUIDB = "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"
	fleetUIDC = "cccccccc-cccc-cccc-cccc-cccccccccccc"
)

// --- reader: admin fleet-wide vs tenant-scoped ---------------------------------------------------

func TestFleetTeamsAdminSpansEverySquad(t *testing.T) {
	r := newFleetReader(t, twoSquadObjs(fleetUIDA, fleetUIDB)...)
	list, err := r.Teams(context.Background(), "", true)
	if err != nil {
		t.Fatalf("Teams(admin): %v", err)
	}
	if !list.Fleet {
		t.Fatalf("admin list must set Fleet=true: %+v", list)
	}
	if len(list.Teams) != 2 {
		t.Fatalf("admin teams: got %d, want 2", len(list.Teams))
	}
	// Deterministic (namespace, name): squad-a/alpha before squad-b/beta.
	if list.Teams[0].Name != "alpha" || list.Teams[1].Name != "beta" {
		t.Fatalf("team order: %+v", list.Teams)
	}
	if list.Teams[0].AgentCount != 1 || list.Teams[1].ProjectCount != 2 {
		t.Fatalf("membership counts wrong: %+v", list.Teams)
	}
}

func TestFleetTeamsTenantSeesOnlyOwn(t *testing.T) {
	r := newFleetReader(t, twoSquadObjs(fleetUIDA, fleetUIDB)...)
	list, err := r.Teams(context.Background(), fleetUIDA, false)
	if err != nil {
		t.Fatalf("Teams(tenant): %v", err)
	}
	if list.Fleet {
		t.Fatalf("tenant list must not set Fleet")
	}
	if len(list.Teams) != 1 || list.Teams[0].Name != "alpha" {
		t.Fatalf("tenant must see only own team: %+v", list.Teams)
	}
}

func TestFleetTeamsTenantUnknownUIDNotFound(t *testing.T) {
	r := newFleetReader(t, twoSquadObjs(fleetUIDA, fleetUIDB)...)
	if _, err := r.Teams(context.Background(), "no-such-uid", false); err == nil {
		t.Fatalf("tenant with unknown team UID must error ErrTeamNotFound")
	}
}

func TestFleetAgentsScoping(t *testing.T) {
	r := newFleetReader(t, twoSquadObjs(fleetUIDA, fleetUIDB)...)

	admin, err := r.Agents(context.Background(), "", true)
	if err != nil {
		t.Fatalf("Agents(admin): %v", err)
	}
	if !admin.Fleet || len(admin.Agents) != 2 {
		t.Fatalf("admin agents: %+v", admin)
	}
	if admin.Agents[0].ID != "ag-a" || admin.Agents[0].Runtime != "claude" ||
		admin.Agents[0].Role != "dev" || admin.Agents[0].Model != "claude-opus" || admin.Agents[0].SkillCount != 1 {
		t.Fatalf("agent-a projection: %+v", admin.Agents[0])
	}

	tenant, err := r.Agents(context.Background(), fleetUIDB, false)
	if err != nil {
		t.Fatalf("Agents(tenant): %v", err)
	}
	if len(tenant.Agents) != 1 || tenant.Agents[0].Namespace != "squad-b" {
		t.Fatalf("tenant B must see only squad-b agents: %+v", tenant.Agents)
	}
}

func TestFleetSkillsScoping(t *testing.T) {
	r := newFleetReader(t, twoSquadObjs(fleetUIDA, fleetUIDB)...)

	admin, err := r.Skills(context.Background(), "", true)
	if err != nil {
		t.Fatalf("Skills(admin): %v", err)
	}
	if len(admin.Skills) != 2 {
		t.Fatalf("admin skills: got %d, want 2", len(admin.Skills))
	}
	if admin.Skills[0].SourceType != string(ksquadv1.SkillSourceInline) ||
		len(admin.Skills[0].Permissions) != 1 {
		t.Fatalf("sk-a projection: %+v", admin.Skills[0])
	}
	// ISI-3961 AC1: each row is stamped with its owning Team (ns → Team map).
	if admin.Skills[0].TeamUID != fleetUIDA || admin.Skills[0].TeamName != "alpha" {
		t.Fatalf("sk-a owning team not stamped: %+v", admin.Skills[0])
	}

	tenant, err := r.Skills(context.Background(), fleetUIDA, false)
	if err != nil {
		t.Fatalf("Skills(tenant): %v", err)
	}
	if len(tenant.Skills) != 1 || tenant.Skills[0].Namespace != "squad-a" {
		t.Fatalf("tenant A must see only squad-a skills: %+v", tenant.Skills)
	}
}

// --- reader: single-skill view (ISI-3961 AC4) ----------------------------------------------------

func TestFleetSkillViewGitProjection(t *testing.T) {
	objs := append(twoSquadObjs(fleetUIDA, fleetUIDB), gitSkillObj("squad-a", "pg-migrate", "s-git"))
	r := newFleetReader(t, objs...)

	v, err := r.Skill(context.Background(), "", "pg-migrate", true)
	if err != nil {
		t.Fatalf("Skill(admin, pg-migrate): %v", err)
	}
	if v.SourceType != string(ksquadv1.SkillSourceGit) ||
		v.RepoRef != "github.com/acme/skills" || v.Ref != "abc123" || v.Path != "skills/pg" {
		t.Fatalf("git provenance: %+v", v)
	}
	if len(v.McpToolRefs) != 1 || v.McpToolRefs[0] != "pg-mcp" ||
		len(v.Permissions) != 2 || len(v.Toolchains) != 1 || len(v.Sidecars) != 1 {
		t.Fatalf("capability envelope / requires: %+v", v)
	}
	// AC4: owning Team stamped.
	if v.TeamUID != fleetUIDA || v.TeamName != "alpha" {
		t.Fatalf("owning team not stamped: %+v", v)
	}
}

func TestFleetSkillViewTenantScopingAndHiding(t *testing.T) {
	r := newFleetReader(t, twoSquadObjs(fleetUIDA, fleetUIDB)...)

	// Tenant A reads their own skill by name.
	if _, err := r.Skill(context.Background(), fleetUIDA, "sk-a", false); err != nil {
		t.Fatalf("tenant A own skill: %v", err)
	}
	// Tenant A asking for squad-b's skill name is existence-hiding, not a 403 leak.
	if _, err := r.Skill(context.Background(), fleetUIDA, "sk-b", false); !errors.Is(err, ErrSkillNotFound) {
		t.Fatalf("tenant A foreign skill must be ErrSkillNotFound, got %v", err)
	}
	// Absent name ⇒ ErrSkillNotFound (identical to forbidden).
	if _, err := r.Skill(context.Background(), fleetUIDA, "nope", false); !errors.Is(err, ErrSkillNotFound) {
		t.Fatalf("absent skill must be ErrSkillNotFound, got %v", err)
	}
	// A tenant whose UID resolves to no Team is hidden as missing (not ErrTeamNotFound).
	if _, err := r.Skill(context.Background(), "no-such-uid", "sk-a", false); !errors.Is(err, ErrSkillNotFound) {
		t.Fatalf("unresolved tenant must be ErrSkillNotFound, got %v", err)
	}
}

func TestFleetSkillViewSliceFieldsNonNil(t *testing.T) {
	// A minimal inline skill (no mcp/perms/requires) must still marshal [] not null.
	r := newFleetReader(t, twoSquadObjs(fleetUIDA, fleetUIDB)...)
	v, err := r.Skill(context.Background(), fleetUIDB, "sk-b", false)
	if err != nil {
		t.Fatalf("Skill(sk-b): %v", err)
	}
	if v.McpToolRefs == nil || v.Toolchains == nil || v.Sidecars == nil || v.Permissions == nil {
		t.Fatalf("slice fields must be non-nil: %+v", v)
	}
}

func TestFleetRolesScoping(t *testing.T) {
	r := newFleetReader(t, twoSquadObjs(fleetUIDA, fleetUIDB)...)

	admin, err := r.Roles(context.Background(), "", true)
	if err != nil {
		t.Fatalf("Roles(admin): %v", err)
	}
	if len(admin.Roles) != 2 {
		t.Fatalf("admin roles: got %d, want 2", len(admin.Roles))
	}
	if admin.Roles[0].Prompt != "dev-prompt" || admin.Roles[0].RuntimeClassHint != "gpu" ||
		len(admin.Roles[0].DefaultSkills) != 1 {
		t.Fatalf("dev role projection: %+v", admin.Roles[0])
	}

	tenant, err := r.Roles(context.Background(), fleetUIDB, false)
	if err != nil {
		t.Fatalf("Roles(tenant): %v", err)
	}
	if len(tenant.Roles) != 1 || tenant.Roles[0].Name != "qa" {
		t.Fatalf("tenant B must see only squad-b roles: %+v", tenant.Roles)
	}
	// DefaultSkills must be [] never nil on the wire.
	if tenant.Roles[0].DefaultSkills == nil {
		t.Fatalf("DefaultSkills must be non-nil (empty slice)")
	}
}

// --- reader: team detail existence-hiding --------------------------------------------------------

func TestFleetTeamDetailAdminAnyTeam(t *testing.T) {
	r := newFleetReader(t, twoSquadObjs(fleetUIDA, fleetUIDB)...)
	// Admin (empty home tenancy) reads squad-b's team by UID.
	d, err := r.Team(context.Background(), "", fleetUIDB, true)
	if err != nil {
		t.Fatalf("Team(admin, B): %v", err)
	}
	if d.Name != "beta" || d.Namespace != "squad-b" || d.ProjectCount != 2 {
		t.Fatalf("team detail: %+v", d)
	}
	if len(d.Projects) != 2 || d.Projects[0] != "api" || d.Projects[1] != "cli" {
		t.Fatalf("projects (sorted): %+v", d.Projects)
	}
}

// TestFleetTeamDetailProjectsGrants is the read sibling of the ISI-5360 Gap 4
// write mapping: TeamDetail must surface TeamSpec.Grants so the Compose edit form
// hydrates them and a PUT round-trips them (same no-silent-drop discipline as the
// member-refs). An absent Grants list projects as [] (never null).
func TestFleetTeamDetailProjectsGrants(t *testing.T) {
	granted := team("squad-g", "gamma", fleetUIDA)
	granted.Spec.Grants = []ksquadv1.CapabilityGrant{
		{Role: "role-manager", Capabilities: []string{"work_item.author"}},
		{Role: "role-boss", Capabilities: []string{"work_item.author", "run.dispatch"}},
	}
	r := newFleetReader(t, granted)
	d, err := r.Team(context.Background(), "", fleetUIDA, true)
	if err != nil {
		t.Fatalf("Team(admin): %v", err)
	}
	if len(d.Grants) != 2 {
		t.Fatalf("want 2 grants projected, got %+v", d.Grants)
	}
	if d.Grants[0].Role != "role-manager" || len(d.Grants[0].Capabilities) != 1 ||
		d.Grants[0].Capabilities[0] != "work_item.author" {
		t.Fatalf("grant[0] garbled: %+v", d.Grants[0])
	}
	if d.Grants[1].Role != "role-boss" || len(d.Grants[1].Capabilities) != 2 {
		t.Fatalf("grant[1] garbled: %+v", d.Grants[1])
	}

	// A team with no grants projects [] (never null) so the console never branches.
	bare := team("squad-h", "eta", fleetUIDB)
	r2 := newFleetReader(t, bare)
	d2, err := r2.Team(context.Background(), "", fleetUIDB, true)
	if err != nil {
		t.Fatalf("Team(admin, bare): %v", err)
	}
	if d2.Grants == nil {
		t.Fatalf("empty grants must project as [] not null")
	}
}

func TestFleetTeamDetailTenantForeignHidden(t *testing.T) {
	r := newFleetReader(t, twoSquadObjs(fleetUIDA, fleetUIDB)...)
	// Tenant A asking for team B's UID is existence-hiding ErrTeamNotFound (never a 403 leak).
	if _, err := r.Team(context.Background(), fleetUIDA, fleetUIDB, false); err == nil {
		t.Fatalf("tenant reading foreign team must be ErrTeamNotFound")
	}
	// Tenant A reading their own team succeeds.
	d, err := r.Team(context.Background(), fleetUIDA, fleetUIDA, false)
	if err != nil {
		t.Fatalf("Team(tenant, own): %v", err)
	}
	if d.Name != "alpha" {
		t.Fatalf("own team detail: %+v", d)
	}
}

// --- handler wiring ------------------------------------------------------------------------------

func testFleetServer(t *testing.T, teamID uuid.UUID, admin bool, reader FleetListReader) http.Handler {
	t.Helper()
	resolver := &StaticSessionResolver{Sessions: map[string]discussion.AuthorContext{
		devToken: {Principal: "user:alice", TeamID: teamID, IsAdmin: admin},
	}}
	srv := NewServer(Options{
		Authenticator: NewCookieAuthenticator(resolver),
		Discussion:    discussion.NewHandler(nil),
		FleetList:     reader,
	})
	return srv.Handler()
}

func TestFleetHandlersOK(t *testing.T) {
	adminID := uuid.MustParse("11111111-1111-1111-1111-111111111111")
	reader := newFleetReader(t, twoSquadObjs(fleetUIDA, fleetUIDB)...)
	h := testFleetServer(t, adminID, true, reader)

	for _, tc := range []struct {
		path  string
		count func([]byte) int
	}{
		{"/api/squad/teams", func(b []byte) int {
			var l FleetTeamList
			_ = json.Unmarshal(b, &l)
			return len(l.Teams)
		}},
		{"/api/squad/agents", func(b []byte) int {
			var l FleetAgentList
			_ = json.Unmarshal(b, &l)
			return len(l.Agents)
		}},
		{"/api/squad/skills", func(b []byte) int {
			var l FleetSkillList
			_ = json.Unmarshal(b, &l)
			return len(l.Skills)
		}},
		{"/api/squad/roles", func(b []byte) int {
			var l FleetRoleList
			_ = json.Unmarshal(b, &l)
			return len(l.Roles)
		}},
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, withSession(httptest.NewRequest(http.MethodGet, tc.path, nil), devToken))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: got %d, want 200 (body %s)", tc.path, rec.Code, rec.Body.String())
		}
		if got := tc.count(rec.Body.Bytes()); got != 2 {
			t.Fatalf("%s: admin must see 2 fleet rows, got %d", tc.path, got)
		}
	}
}

func TestFleetTeamDetailHandlerOK(t *testing.T) {
	adminID := uuid.MustParse("22222222-2222-2222-2222-222222222222")
	reader := newFleetReader(t, twoSquadObjs(fleetUIDA, fleetUIDB)...)
	h := testFleetServer(t, adminID, true, reader)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, withSession(httptest.NewRequest(http.MethodGet, "/api/squad/teams/"+fleetUIDA, nil), devToken))
	if rec.Code != http.StatusOK {
		t.Fatalf("team detail: got %d, want 200 (body %s)", rec.Code, rec.Body.String())
	}
	var d TeamDetail
	if err := json.Unmarshal(rec.Body.Bytes(), &d); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if d.Name != "alpha" || d.UID != fleetUIDA {
		t.Fatalf("team detail body: %+v", d)
	}
}

func TestFleetTeamDetailHandlerNotFound(t *testing.T) {
	tenantID := uuid.MustParse(fleetUIDA)
	reader := newFleetReader(t, twoSquadObjs(fleetUIDA, fleetUIDB)...)
	h := testFleetServer(t, tenantID, false, reader)

	// Tenant A asking for team B ⇒ existence-hiding 404.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, withSession(httptest.NewRequest(http.MethodGet, "/api/squad/teams/"+fleetUIDB, nil), devToken))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("foreign team detail: got %d, want 404", rec.Code)
	}
}

func TestFleetSkillDetailHandlerOK(t *testing.T) {
	adminID := uuid.MustParse("55555555-5555-5555-5555-555555555555")
	objs := append(twoSquadObjs(fleetUIDA, fleetUIDB), gitSkillObj("squad-a", "pg-migrate", "s-git"))
	reader := newFleetReader(t, objs...)
	h := testFleetServer(t, adminID, true, reader)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, withSession(httptest.NewRequest(http.MethodGet, "/api/squad/skills/pg-migrate", nil), devToken))
	if rec.Code != http.StatusOK {
		t.Fatalf("skill detail: got %d, want 200 (body %s)", rec.Code, rec.Body.String())
	}
	var v SkillView
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if v.Name != "pg-migrate" || v.RepoRef != "github.com/acme/skills" || v.TeamName != "alpha" {
		t.Fatalf("skill detail body: %+v", v)
	}
}

func TestFleetSkillDetailHandlerNotFound(t *testing.T) {
	tenantID := uuid.MustParse(fleetUIDA)
	reader := newFleetReader(t, twoSquadObjs(fleetUIDA, fleetUIDB)...)
	h := testFleetServer(t, tenantID, false, reader)

	// Tenant A asking for squad-b's skill by name ⇒ existence-hiding 404.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, withSession(httptest.NewRequest(http.MethodGet, "/api/squad/skills/sk-b", nil), devToken))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("foreign skill detail: got %d, want 404", rec.Code)
	}
}

func TestFleetHandlersUnauthenticated(t *testing.T) {
	adminID := uuid.MustParse("33333333-3333-3333-3333-333333333333")
	reader := newFleetReader(t, twoSquadObjs(fleetUIDA, fleetUIDB)...)
	h := testFleetServer(t, adminID, true, reader)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/squad/agents", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("no session: got %d, want 401", rec.Code)
	}
}

func TestFleetHandlersNilReaderStill501(t *testing.T) {
	adminID := uuid.MustParse("44444444-4444-4444-4444-444444444444")
	h := testFleetServer(t, adminID, true, nil)

	for _, path := range []string{
		"/api/squad/teams", "/api/squad/teams/" + fleetUIDA,
		"/api/squad/agents", "/api/squad/skills", "/api/squad/skills/sk-a",
		"/api/squad/roles",
		"/api/squad/agents/agent-a", "/api/squad/roles/dev", "/api/squad/projects/web",
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, withSession(httptest.NewRequest(http.MethodGet, path, nil), devToken))
		if rec.Code != http.StatusNotImplemented {
			t.Fatalf("%s (nil reader): got %d, want 501", path, rec.Code)
		}
	}
}

// ============================================================================
// ADR-0016 / ISI-4002 — per-kind authoring-spec detail reads (edit-form hydration)
// ============================================================================

// agentObjFull builds an Agent with every form-owned field populated so the
// AgentDetail projection can be asserted for round-trip fidelity (write wire).
func agentObjFull(ns, name string) *ksquadv1.Agent {
	return &ksquadv1.Agent{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, UID: types.UID("ag-full")},
		Spec: ksquadv1.AgentSpec{
			RuntimeRef:          ksquadv1.ObjectRef{Name: "claude-code"},
			RoleRef:             ksquadv1.ObjectRef{Name: "boss", Namespace: "shared"},
			SkillRefs:           []ksquadv1.ObjectRef{{Name: "web-search"}, {Name: "pg", Namespace: "shared"}},
			Model:               "claude-opus-5",
			ModelEndpointRef:    &ksquadv1.SecretRef{Name: "byo-endpoint", Key: "url"},
			CredentialSecretRef: ksquadv1.SecretRef{Name: "model-creds", Key: "token"},
			CredentialClass:     "human-seat",
			FallbackModel: &ksquadv1.FallbackModel{
				Model:            "claude-sonnet-5",
				ModelEndpointRef: &ksquadv1.SecretRef{Name: "fb-endpoint"},
			},
			// Non-form CRD fields the read must NOT surface (drop-on-edit guard).
			OwnedBy: ksquadv1.PrincipalRef("user:alice"),
		},
	}
}

func projectObjFull(ns, name string) *ksquadv1.Project {
	p := &ksquadv1.Project{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, UID: types.UID("proj-full")},
		Spec: ksquadv1.ProjectSpec{
			Repo: ksquadv1.RepoSpec{
				URL:  "https://github.com/acme/widget",
				Ref:  "main",
				Auth: &ksquadv1.RepoAuth{CredentialSecretRef: ksquadv1.SecretRef{Name: "gh-pat", Key: "token"}},
			},
			Goals:           []string{"ship v1", "raise coverage"},
			Conventions:     "squash-merge only",
			ArchDocRefs:     []string{"docs/architecture.md", "https://wiki/adr-7"},
			EgressPolicyRef: &ksquadv1.ObjectRef{Name: "default-egress"},
		},
	}
	return p
}

// detailFixture: squad-a (alpha) owns a fully-populated agent, role and project;
// squad-b (beta) owns its own so cross-tenant hiding can be exercised.
func detailFixture() []client.Object {
	return []client.Object{
		teamWithMembers("squad-a", "alpha", fleetUIDA, []string{"cade"}, []string{"widget"}),
		teamWithMembers("squad-b", "beta", fleetUIDB, []string{"cade"}, []string{"widget"}),
		agentObjFull("squad-a", "cade"),
		agentObj("squad-b", "cade", "ag-b", "codex", "qa", "gpt-5"), // same name, other squad
		roleObj("squad-a", "boss", "r-a", "boss-prompt", "gvisor", "web-search"),
		roleObj("squad-b", "boss", "r-b", "qa-prompt", ""),
		projectObjFull("squad-a", "widget"),
		&ksquadv1.Project{ObjectMeta: metav1.ObjectMeta{Namespace: "squad-b", Name: "widget", UID: "proj-b"},
			Spec: ksquadv1.ProjectSpec{Repo: ksquadv1.RepoSpec{URL: "https://github.com/acme/other"}}},
	}
}

func TestAgentDetailProjectionRoundTrip(t *testing.T) {
	r := newFleetReader(t, detailFixture()...)
	d, err := r.AgentDetail(context.Background(), fleetUIDA, "cade", "", false)
	if err != nil {
		t.Fatalf("tenant AgentDetail: %v", err)
	}
	if d.Name != "cade" || d.Model != "claude-opus-5" || d.CredentialClass != "human-seat" {
		t.Fatalf("core fields: %+v", d)
	}
	if d.RuntimeRef.Name != "claude-code" || d.RoleRef.Name != "boss" || d.RoleRef.Namespace != "shared" {
		t.Fatalf("refs: %+v", d)
	}
	if len(d.SkillRefs) != 2 || d.SkillRefs[1].Name != "pg" || d.SkillRefs[1].Namespace != "shared" {
		t.Fatalf("skillRefs: %+v", d.SkillRefs)
	}
	if d.ModelEndpointRef == nil || d.ModelEndpointRef.Name != "byo-endpoint" || d.ModelEndpointRef.Key != "url" {
		t.Fatalf("modelEndpointRef: %+v", d.ModelEndpointRef)
	}
	if d.CredentialSecretRef.Name != "model-creds" || d.CredentialSecretRef.Key != "token" {
		t.Fatalf("credentialSecretRef: %+v", d.CredentialSecretRef)
	}
	if d.FallbackModel == nil || d.FallbackModel.Model != "claude-sonnet-5" ||
		d.FallbackModel.ModelEndpointRef == nil || d.FallbackModel.ModelEndpointRef.Name != "fb-endpoint" {
		t.Fatalf("fallbackModel: %+v", d.FallbackModel)
	}
	// The write wire is `project`-free and never surfaces non-form CRD fields; a
	// JSON round-trip of the detail must decode cleanly back into agentRequest.
	b, _ := json.Marshal(d)
	var back agentRequest
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatalf("detail JSON must decode as agentRequest: %v", err)
	}
	if back.Project != "" {
		t.Fatalf("detail must not carry the write-only project field, got %q", back.Project)
	}
	if s := string(b); contains(s, "ownedBy") || contains(s, "capabilityOverrides") {
		t.Fatalf("detail leaked a non-form CRD field: %s", s)
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

func TestAgentDetailScoping(t *testing.T) {
	r := newFleetReader(t, detailFixture()...)
	ctx := context.Background()

	// tenant hit — own squad.
	if _, err := r.AgentDetail(ctx, fleetUIDA, "cade", "", false); err != nil {
		t.Fatalf("tenant hit: %v", err)
	}
	// admin + ?team= hit — resolves the selected squad, and picks THAT squad's
	// object even though the name collides across squads.
	dB, err := r.AgentDetail(ctx, "", "cade", fleetUIDB, true)
	if err != nil {
		t.Fatalf("admin+team hit: %v", err)
	}
	if dB.RuntimeRef.Name != "codex" {
		t.Fatalf("admin ?team= must resolve squad-b's agent, got runtime %q", dB.RuntimeRef.Name)
	}
	// admin missing ?team= ⇒ 404 (existence-hiding; no squad to resolve in).
	if _, err := r.AgentDetail(ctx, "", "cade", "", true); !errors.Is(err, ErrTeamNotFound) {
		t.Fatalf("admin missing team: want ErrTeamNotFound, got %v", err)
	}
	// tenant cross-ns ⇒ existence-hiding 404 (a name only in another squad).
	if _, err := r.AgentDetail(ctx, fleetUIDA, "agent-b-only", "", false); !errors.Is(err, ErrTeamNotFound) {
		t.Fatalf("tenant miss: want ErrTeamNotFound, got %v", err)
	}
	// empty name ⇒ 404.
	if _, err := r.AgentDetail(ctx, fleetUIDA, "", "", false); !errors.Is(err, ErrTeamNotFound) {
		t.Fatalf("empty name: want ErrTeamNotFound, got %v", err)
	}
	// tenant with a UID that backs no Team ⇒ 404.
	if _, err := r.AgentDetail(ctx, "no-such-uid", "cade", "", false); !errors.Is(err, ErrTeamNotFound) {
		t.Fatalf("dangling tenant: want ErrTeamNotFound, got %v", err)
	}
}

func TestRoleDetailScoping(t *testing.T) {
	r := newFleetReader(t, detailFixture()...)
	ctx := context.Background()

	d, err := r.RoleDetail(ctx, fleetUIDA, "boss", "", false)
	if err != nil {
		t.Fatalf("tenant hit: %v", err)
	}
	if d.Name != "boss" || d.PromptRef.Name != "boss-prompt" || d.RuntimeClassHint != "gvisor" {
		t.Fatalf("role detail: %+v", d)
	}
	if len(d.DefaultSkills) != 1 || d.DefaultSkills[0].Name != "web-search" {
		t.Fatalf("defaultSkills: %+v", d.DefaultSkills)
	}
	// admin ?team= resolves squad-b's boss (name collision).
	dB, err := r.RoleDetail(ctx, "", "boss", fleetUIDB, true)
	if err != nil || dB.PromptRef.Name != "qa-prompt" {
		t.Fatalf("admin+team: %+v err=%v", dB, err)
	}
	if _, err := r.RoleDetail(ctx, "", "boss", "", true); !errors.Is(err, ErrTeamNotFound) {
		t.Fatalf("admin missing team: want ErrTeamNotFound, got %v", err)
	}
	if _, err := r.RoleDetail(ctx, fleetUIDA, "ghost", "", false); !errors.Is(err, ErrTeamNotFound) {
		t.Fatalf("tenant miss: want ErrTeamNotFound, got %v", err)
	}
}

func TestProjectDetailScoping(t *testing.T) {
	// "solo" lives only in squad-a — a fleet-unique name, so an unbound fleet
	// admin resolves it fleet-wide (ISI-6267), unlike "widget" which collides.
	soloProj := &ksquadv1.Project{
		ObjectMeta: metav1.ObjectMeta{Namespace: "squad-a", Name: "solo", UID: "proj-solo"},
		Spec:       ksquadv1.ProjectSpec{Repo: ksquadv1.RepoSpec{URL: "https://github.com/acme/solo"}},
	}
	r := newFleetReader(t, append(detailFixture(), soloProj)...)
	ctx := context.Background()

	d, err := r.ProjectDetail(ctx, fleetUIDA, "widget", "", false)
	if err != nil {
		t.Fatalf("tenant hit: %v", err)
	}
	if d.Name != "widget" || d.Repo.URL != "https://github.com/acme/widget" || d.Repo.Ref != "main" {
		t.Fatalf("project detail repo: %+v", d)
	}
	if d.Repo.Auth == nil || d.Repo.Auth.CredentialSecretRef.Name != "gh-pat" {
		t.Fatalf("repo.auth: %+v", d.Repo.Auth)
	}
	if len(d.Goals) != 2 || d.EgressPolicyRef == nil || d.EgressPolicyRef.Name != "default-egress" {
		t.Fatalf("goals/egress: %+v", d)
	}
	// Non-secret descriptor fields round-trip so a full-spec compose PUT preserves
	// them across unrelated saves (ISI-5303).
	if d.Conventions != "squash-merge only" || len(d.ArchDocRefs) != 2 || d.ArchDocRefs[0] != "docs/architecture.md" {
		t.Fatalf("conventions/archDocRefs: %+v / %+v", d.Conventions, d.ArchDocRefs)
	}
	// teamId is the owning Team UID (namespace = tenancy root) — the fleet-admin
	// credential routing hint (ISI-4917). squad-a's widget is owned by alpha.
	if d.TeamID != fleetUIDA {
		t.Fatalf("project detail teamId: got %q, want %q", d.TeamID, fleetUIDA)
	}
	// JSON must decode back into projectRequest (write wire, project-free is N/A here).
	b, _ := json.Marshal(d)
	var back projectRequest
	if err := json.Unmarshal(b, &back); err != nil || back.Repo.URL == "" {
		t.Fatalf("detail JSON must decode as projectRequest: %v (%s)", err, b)
	}
	// admin ?team= resolves squad-b's widget.
	dB, err := r.ProjectDetail(ctx, "", "widget", fleetUIDB, true)
	if err != nil || dB.Repo.URL != "https://github.com/acme/other" {
		t.Fatalf("admin+team: %+v err=%v", dB, err)
	}
	if dB.TeamID != fleetUIDB {
		t.Fatalf("admin+team teamId: got %q, want %q", dB.TeamID, fleetUIDB)
	}
	// admin, no ?team=, name UNIQUE fleet-wide ⇒ resolves (ISI-6267, parity with
	// the GET /api/projects/{id}/settings admin path). This is the fix: it used
	// to be ErrTeamNotFound, which broke the Credentials Vault save/test for an
	// unbound fleet admin (the console never sends ?team=).
	dSolo, err := r.ProjectDetail(ctx, "", "solo", "", true)
	if err != nil || dSolo.Repo.URL != "https://github.com/acme/solo" {
		t.Fatalf("admin no team, unique name: %+v err=%v", dSolo, err)
	}
	// The resolved namespace stamps the routing hint so the fleet-admin credential
	// store/test targets the owning team without a manual pick.
	if dSolo.TeamID != fleetUIDA {
		t.Fatalf("admin fleet-wide teamId: got %q, want %q", dSolo.TeamID, fleetUIDA)
	}
	// admin, no ?team=, name COLLIDES across squads ⇒ 409, never first-match-wins
	// ("widget" lives in both squad-a and squad-b).
	if _, err := r.ProjectDetail(ctx, "", "widget", "", true); !errors.Is(err, ErrProjectAmbiguous) {
		t.Fatalf("admin no team, colliding name: want ErrProjectAmbiguous, got %v", err)
	}
	// admin, no ?team=, name ABSENT fleet-wide ⇒ 404 (existence-hiding).
	if _, err := r.ProjectDetail(ctx, "", "ghost", "", true); !errors.Is(err, ErrProjectNotFound) {
		t.Fatalf("admin no team, absent name: want ErrProjectNotFound, got %v", err)
	}
	// non-admin tenant miss unchanged (existence-hiding 404).
	if _, err := r.ProjectDetail(ctx, fleetUIDA, "ghost", "", false); !errors.Is(err, ErrTeamNotFound) {
		t.Fatalf("tenant miss: want ErrTeamNotFound, got %v", err)
	}
}

func TestSkillDetailInlineRoundTrip(t *testing.T) {
	// An inline skill's body must now be projected (ISI-4002) so an edit-save does
	// not blow it away. Git skills continue to carry provenance and empty inline.
	inline := &ksquadv1.Skill{
		ObjectMeta: metav1.ObjectMeta{Namespace: "squad-a", Name: "greeter", UID: "s-inl"},
		Spec: ksquadv1.SkillSpec{
			Source:      ksquadv1.SkillSource{Type: ksquadv1.SkillSourceInline, Inline: "# greeter body\nhello"},
			Permissions: []string{"fs:read"},
		},
	}
	objs := append(detailFixture(), inline)
	r := newFleetReader(t, objs...)
	v, err := r.Skill(context.Background(), fleetUIDA, "greeter", false)
	if err != nil {
		t.Fatalf("inline skill view: %v", err)
	}
	if v.Inline != "# greeter body\nhello" {
		t.Fatalf("inline body must be projected for round-trip, got %q", v.Inline)
	}
}

func TestFleetAgentDetailHandler(t *testing.T) {
	adminID := uuid.MustParse("66666666-6666-6666-6666-666666666666")
	reader := newFleetReader(t, detailFixture()...)
	h := testFleetServer(t, adminID, true, reader)

	// admin must pass ?team= — without it, 404.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, withSession(httptest.NewRequest(http.MethodGet, "/api/squad/agents/cade", nil), devToken))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("admin no ?team=: got %d, want 404", rec.Code)
	}
	// admin + ?team= ⇒ 200, squad-b's agent.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, withSession(httptest.NewRequest(http.MethodGet, "/api/squad/agents/cade?team="+fleetUIDB, nil), devToken))
	if rec.Code != http.StatusOK {
		t.Fatalf("admin+team: got %d, want 200 (body %s)", rec.Code, rec.Body.String())
	}
	var d AgentDetail
	if err := json.Unmarshal(rec.Body.Bytes(), &d); err != nil || d.RuntimeRef.Name != "codex" {
		t.Fatalf("admin+team body: %+v err=%v", d, err)
	}
}

func TestFleetAgentDetailHandlerTenantHiding(t *testing.T) {
	tenantID := uuid.MustParse(fleetUIDA)
	reader := newFleetReader(t, detailFixture()...)
	h := testFleetServer(t, tenantID, false, reader)

	// Tenant A reads its own agent ⇒ 200.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, withSession(httptest.NewRequest(http.MethodGet, "/api/squad/agents/cade", nil), devToken))
	if rec.Code != http.StatusOK {
		t.Fatalf("tenant own agent: got %d, want 200", rec.Code)
	}
	// A ?team= pointing at squad-b is ignored for a tenant (scope stays own ns);
	// squad-a's cade still resolves — the server never trusts the client's team hint.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, withSession(httptest.NewRequest(http.MethodGet, "/api/squad/agents/cade?team="+fleetUIDB, nil), devToken))
	if rec.Code != http.StatusOK {
		t.Fatalf("tenant ?team= must be ignored (own scope): got %d", rec.Code)
	}
	var d AgentDetail
	_ = json.Unmarshal(rec.Body.Bytes(), &d)
	if d.RuntimeRef.Name != "claude-code" {
		t.Fatalf("tenant must resolve own squad regardless of ?team=, got runtime %q", d.RuntimeRef.Name)
	}
}

// --- ISI-5361: resourceVersion (Gap 6) + reverse used-by index (Gap 7) ---------------------------

// TestTeamDetailCarriesResourceVersion asserts the Team detail projection surfaces
// the CR's metadata.resourceVersion so a Compose edit can do an optimistic
// compare-and-swap on save (ISI-5361 Gap 6). The fake client stamps a non-empty
// resourceVersion on every stored object.
func TestTeamDetailCarriesResourceVersion(t *testing.T) {
	r := newFleetReader(t, twoSquadObjs(fleetUIDA, fleetUIDB)...)
	d, err := r.Team(context.Background(), fleetUIDA, fleetUIDA, false)
	if err != nil {
		t.Fatalf("Team: %v", err)
	}
	if d.ResourceVersion == "" {
		t.Fatalf("team detail must carry resourceVersion for optimistic concurrency")
	}
}

// TestRoleDetailUsedByIndex asserts the Role detail's reverse used-by index lists
// exactly the Agents whose roleRef names it — the blast radius surfaced before an
// edit (ISI-5361 Gap 7) — and carries the resourceVersion (Gap 6). A role nobody
// references carries an empty, non-nil Agents list ([] never null); the Roles field
// is never populated for a Role's used-by.
func TestRoleDetailUsedByIndex(t *testing.T) {
	objs := []client.Object{
		teamWithMembers("squad-c", "gamma", fleetUIDC, nil, nil),
		roleObj("squad-c", "shared-role", "r-c", "p", ""),
		roleObj("squad-c", "orphan-role", "r-c2", "p", ""),
		agentObj("squad-c", "ag1", "a1", "claude", "shared-role", "m"),
		agentObj("squad-c", "ag2", "a2", "claude", "shared-role", "m"),
	}
	r := newFleetReader(t, objs...)
	ctx := context.Background()

	d, err := r.RoleDetail(ctx, fleetUIDC, "shared-role", "", false)
	if err != nil {
		t.Fatalf("RoleDetail(shared-role): %v", err)
	}
	if got := d.UsedBy.Agents; len(got) != 2 || got[0] != "ag1" || got[1] != "ag2" {
		t.Fatalf("role used-by agents: got %+v, want [ag1 ag2]", got)
	}
	if d.UsedBy.Roles != nil {
		t.Fatalf("a Role's used-by must not carry Roles: %+v", d.UsedBy.Roles)
	}
	if d.ResourceVersion == "" {
		t.Fatalf("role detail must carry resourceVersion")
	}

	orphan, err := r.RoleDetail(ctx, fleetUIDC, "orphan-role", "", false)
	if err != nil {
		t.Fatalf("RoleDetail(orphan-role): %v", err)
	}
	if orphan.UsedBy.Agents == nil {
		t.Fatalf("an unreferenced role's used-by agents must be [] not null")
	}
	if len(orphan.UsedBy.Agents) != 0 {
		t.Fatalf("orphan-role should have no referrers: %+v", orphan.UsedBy.Agents)
	}
}

// TestSkillViewUsedByIndex asserts the Skill detail's reverse used-by index counts
// both direct Agent references (skillRefs) and transitive Role references
// (defaultSkills) in the skill's namespace (ISI-5361 Gap 7), and carries the
// resourceVersion (Gap 6). Empty used-by lists are non-nil ([] never null).
func TestSkillViewUsedByIndex(t *testing.T) {
	r := newFleetReader(t, twoSquadObjs(fleetUIDA, fleetUIDB)...)
	ctx := context.Background()

	// squad-a: agent-a grants sk-a via skillRefs; role "dev" lists sk-a in defaultSkills.
	v, err := r.Skill(ctx, fleetUIDA, "sk-a", false)
	if err != nil {
		t.Fatalf("Skill(sk-a): %v", err)
	}
	if len(v.UsedBy.Agents) != 1 || v.UsedBy.Agents[0] != "agent-a" {
		t.Fatalf("skill used-by agents: got %+v, want [agent-a]", v.UsedBy.Agents)
	}
	if len(v.UsedBy.Roles) != 1 || v.UsedBy.Roles[0] != "dev" {
		t.Fatalf("skill used-by roles (defaultSkills): got %+v, want [dev]", v.UsedBy.Roles)
	}
	if v.ResourceVersion == "" {
		t.Fatalf("skill view must carry resourceVersion")
	}

	// sk-b in squad-b is referenced by no agent and no role.
	vb, err := r.Skill(ctx, fleetUIDB, "sk-b", false)
	if err != nil {
		t.Fatalf("Skill(sk-b): %v", err)
	}
	if vb.UsedBy.Agents == nil || vb.UsedBy.Roles == nil {
		t.Fatalf("empty used-by lists must be non-nil ([] never null): %+v", vb.UsedBy)
	}
	if len(vb.UsedBy.Agents) != 0 || len(vb.UsedBy.Roles) != 0 {
		t.Fatalf("sk-b should have no referrers: %+v", vb.UsedBy)
	}
}

// TestFleetRoleListProjectsOrgChartSpec (ISI-8083 round-trip): the fleet Role
// list must carry the org-chart spec — reportsTo + process — with refs
// resolved to Role NAMES: a name-stored edge (the compose merge-PUT shape)
// passes through, a UID-stored edge (the original ISI-7946 seeding shape)
// resolves against the listed roles, and the root projects as no spec.
func TestFleetRoleListProjectsOrgChartSpec(t *testing.T) {
	const teamUID = "11111111-2222-3333-4444-555555555555"
	root := roleObj("squad-a", "ceo", "r-ceo", "p-ceo", "")              // root: no edge
	boss := roleObj("squad-a", "boss", "r-boss", "p-boss", "")           // edge by NAME
	architect := roleObj("squad-a", "architect", "r-arch", "p-arch", "") // edge by UID
	manager := roleObj("squad-a", "manager", "r-mgr", "p-mgr", "")       // UID edge + pipeline
	boss.Spec.ReportsTo = &ksquadv1.ObjectRef{Name: "ceo"}
	architect.Spec.ReportsTo = &ksquadv1.ObjectRef{Name: "r-ceo"} // the root's UID
	manager.Spec.ReportsTo = &ksquadv1.ObjectRef{Name: "r-boss"}  // the boss's UID
	manager.Spec.Process = []ksquadv1.ProcessStage{
		{Stage: "design", RoleRef: ksquadv1.ObjectRef{Name: "r-arch"}}, // UID ref
		{Stage: "build", RoleRef: ksquadv1.ObjectRef{Name: "manager"}}, // name ref
	}
	objs := []client.Object{
		teamWithMembers("squad-a", "alpha", teamUID, nil, nil),
		root, boss, architect, manager,
	}
	r := newFleetReader(t, objs...)
	list, err := r.Roles(context.Background(), teamUID, false)
	if err != nil {
		t.Fatalf("Roles: %v", err)
	}
	entry := func(name string) RoleListEntry {
		for _, e := range list.Roles {
			if e.Name == name {
				return e
			}
		}
		t.Fatalf("role %s not listed", name)
		return RoleListEntry{}
	}
	if e := entry("ceo"); e.Spec != nil {
		t.Errorf("root role must project no spec, got %+v", e.Spec)
	}
	if e := entry("boss"); e.Spec == nil || e.Spec.ReportsTo == nil || *e.Spec.ReportsTo != "ceo" {
		t.Errorf("name-stored edge must pass through: %+v", e.Spec)
	}
	if e := entry("architect"); e.Spec == nil || e.Spec.ReportsTo == nil || *e.Spec.ReportsTo != "ceo" {
		t.Errorf("UID-stored edge must resolve to the root's name: %+v", e.Spec)
	}
	e := entry("manager")
	if e.Spec == nil || e.Spec.ReportsTo == nil || *e.Spec.ReportsTo != "boss" {
		t.Errorf("UID-stored edge must resolve to the manager's name: %+v", e.Spec)
	}
	want := []RoleListProcessStage{
		{Stage: "design", RoleRef: "architect"},
		{Stage: "build", RoleRef: "manager"},
	}
	if len(e.Spec.Process) != 2 || e.Spec.Process[0] != want[0] || e.Spec.Process[1] != want[1] {
		t.Errorf("process refs must resolve (UID and name): got %+v want %+v", e.Spec.Process, want)
	}
}
