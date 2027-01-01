package apiserver

import (
	"context"
	"net/http"
	"testing"

	"github.com/google/uuid"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	ksquadv1 "github.com/K8squad/K8squad/api/v1alpha1"
	"github.com/K8squad/K8squad/internal/discussion"
	"github.com/K8squad/K8squad/pkg/auth"
)

// Project-create membership bootstrap (ISI-8719 / ISI-3955). A non-admin cannot
// pre-hold membership on a Project that does not exist yet, so the pre-3955
// write-tier gate 404'd every first create ("no such project"). With the granter
// wired, a CREATE of the name-scoped Project kind self-authorizes (team-namespace
// scoped, strict-create) and the creator is granted maintainer AFTER the CR lands.

const bootstrapUserID = "33333333-3333-3333-3333-333333333333"

type grantCall struct {
	userID             uuid.UUID
	project, role, who string
}

// fakeMembershipGranter records Grant calls (and can force an error) so a test can
// assert the creator was bootstrapped with the right (user, project, role).
type fakeMembershipGranter struct {
	grants []grantCall
	err    error
}

func (f *fakeMembershipGranter) Grant(_ context.Context, userID uuid.UUID, project, role, createdBy string) error {
	if f.err != nil {
		return f.err
	}
	f.grants = append(f.grants, grantCall{userID, project, role, createdBy})
	return nil
}

// tenantCaller is a non-admin AuthorContext that carries a resolved auth.user id
// (the session identity the bootstrap keys its grant on) — unlike the shared
// caller() helper, which leaves UserID empty.
func tenantCaller(principal, userID, teamUID string) discussion.AuthorContext {
	return discussion.AuthorContext{
		Principal: principal,
		UserID:    userID,
		TeamID:    uuid.MustParse(teamUID),
	}
}

// TestComposeCreateProject_MembershipBootstrap — a non-admin with NO prior
// membership can now CREATE their first Project (chicken-and-egg closed), and the
// creator is granted maintainer on it.
func TestComposeCreateProject_MembershipBootstrap(t *testing.T) {
	svc, prov := newComposeFixture(t, nil) // no pre-existing membership anywhere
	g := &fakeMembershipGranter{}
	svc.WithMembershipGranter(g)

	w := do(svc.handleProject(true), http.MethodPost, "/api/projects",
		tenantCaller("bob", bootstrapUserID, teamUID), validProject("widget"), nil)

	if w.Code != http.StatusCreated {
		t.Fatalf("a non-admin with no prior membership must be able to CREATE a project; want 201, got %d: %s", w.Code, w.Body.String())
	}
	// The CR landed in the caller's own team namespace (invariant 3 still holds).
	var got ksquadv1.Project
	if err := svc.applier.Get(context.Background(), client.ObjectKey{Namespace: teamNS, Name: "widget"}, &got); err != nil {
		t.Fatalf("project not applied in caller namespace: %v", err)
	}
	// Creator granted maintainer on the new project — exactly once.
	if len(g.grants) != 1 {
		t.Fatalf("want exactly one bootstrap grant, got %+v", g.grants)
	}
	gr := g.grants[0]
	if gr.userID != uuid.MustParse(bootstrapUserID) || gr.project != "widget" ||
		gr.role != auth.ProjectRoleMaintainer || gr.who != "bob" {
		t.Fatalf("unexpected bootstrap grant: %+v", gr)
	}
	// Provenance still recorded for the create.
	if len(*prov) != 1 || (*prov)[0]["operation"] != "created" {
		t.Fatalf("want one created provenance row, got %+v", *prov)
	}
}

// TestComposeCreateProject_ExistingNameIsConflictNoGrant — the anti-hijack guard:
// the bootstrap must not let a non-admin claim maintainer on a name they did not
// actually create. A strict-create against an existing name is a 409, and because
// the grant runs only AFTER a successful create, NO membership is written.
func TestComposeCreateProject_ExistingNameIsConflictNoGrant(t *testing.T) {
	svc, _ := newComposeFixture(t, nil,
		&ksquadv1.Project{ObjectMeta: metav1.ObjectMeta{Name: "widget", Namespace: teamNS}})
	g := &fakeMembershipGranter{}
	svc.WithMembershipGranter(g)

	w := do(svc.handleProject(true), http.MethodPost, "/api/projects",
		tenantCaller("bob", bootstrapUserID, teamUID), validProject("widget"), nil)

	if w.Code != http.StatusConflict {
		t.Fatalf("creating an already-existing project name must be a strict-create 409; got %d: %s", w.Code, w.Body.String())
	}
	if len(g.grants) != 0 {
		t.Fatalf("no membership may be granted when the create did not succeed (anti-hijack); got %+v", g.grants)
	}
}

// TestComposeProjectEdit_NoMembershipStill404 — the bootstrap is CREATE-only. A
// PUT edit of an existing Project by a caller with no membership stays 404
// (existence-hiding), even with the granter wired: you cannot edit your way into
// a project you were never granted.
func TestComposeProjectEdit_NoMembershipStill404(t *testing.T) {
	svc, _ := newComposeFixture(t, nil,
		&ksquadv1.Project{ObjectMeta: metav1.ObjectMeta{Name: "widget", Namespace: teamNS}})
	svc.WithMembershipGranter(&fakeMembershipGranter{})

	w := do(svc.handleProject(false), http.MethodPut, "/api/projects/widget",
		tenantCaller("bob", bootstrapUserID, teamUID), validProject("widget"),
		map[string]string{"name": "widget"})

	if w.Code != http.StatusNotFound {
		t.Fatalf("an edit with no membership must stay 404 even with the granter wired; got %d: %s", w.Code, w.Body.String())
	}
}

// TestComposeCreateProject_BootstrapSkippedWithoutUserID — a dev/agent path with
// no resolved auth.user id still creates the Project (authorized), but the grant
// is skipped rather than guessing a user.
func TestComposeCreateProject_BootstrapSkippedWithoutUserID(t *testing.T) {
	svc, _ := newComposeFixture(t, nil)
	g := &fakeMembershipGranter{}
	svc.WithMembershipGranter(g)

	w := do(svc.handleProject(true), http.MethodPost, "/api/projects",
		tenantCaller("bob", "", teamUID), validProject("widget"), nil)

	if w.Code != http.StatusCreated {
		t.Fatalf("want 201, got %d: %s", w.Code, w.Body.String())
	}
	if len(g.grants) != 0 {
		t.Fatalf("no user id ⇒ no grant (never guess a user), got %+v", g.grants)
	}
}
