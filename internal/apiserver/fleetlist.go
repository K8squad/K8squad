package apiserver

import (
	"context"
	"errors"
	"net/http"
	"sort"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	ksquadv1 "github.com/K8squad/K8squad/api/v1alpha1"
	"github.com/K8squad/K8squad/pkg/modelendpoint"
)

// ============================================================================
// Fleet-aware read lists (ISI-3963, ISI-3941 Phase-1 extension) — the
// Teams/Agents/Skills/Roles list projections a global admin browses the whole
// fleet with, and a tenant browses only their own squad with:
//
//	GET /api/squad/teams        → FleetTeamList  (admin: every squad; tenant: own)
//	GET /api/squad/teams/{uid}  → TeamDetail     (admin: any Team by UID; tenant: own)
//	GET /api/squad/agents       → FleetAgentList (admin: every squad; tenant: own)
//	GET /api/squad/skills       → FleetSkillList (admin: every squad; tenant: own)
//	GET /api/squad/skills/{name}→ SkillView      (admin: any by name; tenant: own ns)
//	GET /api/squad/roles        → FleetRoleList  (admin: every squad; tenant: own)
//
// ============================================================================
//
// Sibling of ISI-3943 (GET /api/squad/projects) and mirrors it exactly: the same
// informer-cache read model, the same `admin ⇒ fleet-wide, else fenced to the
// caller's Team namespace` scoping that fleetOverview()/search.go's
// `AllTeams: IsAdmin` established (ADR-0010 / ISI-3932). Source of truth is the
// controller-runtime informer cache (Teams/Agents/Skills/Roles are CRDs), never
// SQL — the board killed the SQL-rebind-of-admin-tenancy model (ISI-3921/3925).
//
// Route namespace: these ride the /api/squad/* read choke point (like
// squad-overview and squad-projects) rather than /api/{teams,agents,skills,roles},
// which are the write-only compose collections (POST/PUT ⇒ GET is 405). This is
// the SAME collision-sidestep ISI-3943 chose for /api/squad/projects; the console
// fleet browser (ISI-3964) wires these squad-prefixed paths.
//
// Tenancy: admin has no home tenancy (the bootstrap admin's team_id backs no Team
// CR, ISI-3921), so an admin list omits the namespace filter and spans every
// squad; a tenant list resolves their Team namespace by object UID (rename-proof,
// §12.1) and fences to it. Every list initializes its slice to []T{} so the wire
// shape is [] never null, and sorts by (namespace, name) for a deterministic
// fleet order.

// TeamListEntry is one Team row in the fleet team list: its rename-proof identity
// plus cheap membership counts read straight off the Team spec (no per-namespace
// fan-out). Counts are the spec's declared Agent/Project refs — the squad's
// composition as authored, which is what a fleet browser summarizes.
type TeamListEntry struct {
	Name         string `json:"name"`
	Namespace    string `json:"namespace"`
	UID          string `json:"uid"`
	AgentCount   int    `json:"agentCount"`
	ProjectCount int    `json:"projectCount"`
}

// FleetTeamList is the GET /api/squad/teams payload. Fleet is set only for a
// global-admin caller (the list then spans every squad); a tenant caller leaves
// it false and sees only their own Team.
type FleetTeamList struct {
	Teams []TeamListEntry `json:"teams"`
	Fleet bool            `json:"fleet,omitempty"`
}

// TeamDetail is the GET /api/squad/teams/{uid} payload: the list row plus the
// declared Agent/Project ref names and the namespace strategy — enough to render
// a squad header without a second round-trip. Members are the Team spec's refs.
type TeamDetail struct {
	TeamListEntry
	NamespaceStrategy string   `json:"namespaceStrategy,omitempty"`
	Agents            []string `json:"agents"`
	Projects          []string `json:"projects"`
	// Grants projects TeamSpec.Grants (role→capability bindings, ADR-0024a D3) so
	// the Compose Team edit form hydrates them and a PUT round-trips them instead
	// of dropping them — the read sibling of the teamRequest.Grants write mapping
	// (ISI-5360 Gap 4). Non-nil on the wire ([] never null).
	Grants []capabilityGrantWire `json:"grants"`
	// ResourceVersion is the Team CR's metadata.resourceVersion at read time
	// (ISI-5361, design ISI-5305 §5 Gap 6). The Compose edit form echoes it back on
	// a PUT so the save is an optimistic compare-and-swap against the object the
	// caller actually edited — a concurrent write surfaces as a conflict rather
	// than a silent lost update. Opaque to the console; never parsed, only round-tripped.
	ResourceVersion string `json:"resourceVersion,omitempty"`
}

// AgentListEntry is one Agent row in the fleet agent list. ID is the object UID
// (the console-wide agent identifier, matching /api/agents/{agentId}); Runtime and
// Role are the referenced object names (badges), Model is the resolved model, and
// SkillCount is the number of granted skills. Live status is NOT projected here —
// that stays the per-agent detail/org read (org.go) which resolves Runs; a fleet
// LIST keeps the projection cheap.
type AgentListEntry struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
	Runtime   string `json:"runtime,omitempty"`
	Role      string `json:"role,omitempty"`
	// Coordinator mirrors the referenced Role's Role.Spec.Coordinator (ISI-4431): the Team's single
	// lifecycle-driver role. The ticket composer reads it to route a 2+-mention comment to the Team
	// Coordinator instead of fanning out one dispatch per mentioned agent (ISI-5283 / ISI-5267 WS-2).
	Coordinator bool   `json:"coordinator,omitempty"`
	Model       string `json:"model,omitempty"`
	SkillCount  int    `json:"skillCount"`
}

// FleetAgentList is the GET /api/squad/agents payload.
type FleetAgentList struct {
	Agents []AgentListEntry `json:"agents"`
	Fleet  bool             `json:"fleet,omitempty"`
}

// SkillListEntry is one Skill row in the fleet skill list. SourceType is the
// inline|git discriminator (§5.3.6); for a git-sourced skill RepoRef/Ref/Path
// carry the pinned provenance (ISI-3961 AC1) — the inline body itself is never
// projected. TeamUID/TeamName are the owning Team (resolved from the Skill's
// namespace → its Team CR, the "a squad is a namespace" mapping overview.go/org.go
// rely on) so the console can group/deep-link by squad; they are empty when no
// Team CR owns the namespace rather than fabricated. Permissions is the
// CRD-authorized capability envelope (the trust boundary an admin audits
// fleet-wide).
type SkillListEntry struct {
	Name        string   `json:"name"`
	Namespace   string   `json:"namespace"`
	UID         string   `json:"uid"`
	TeamUID     string   `json:"teamUid,omitempty"`
	TeamName    string   `json:"teamName,omitempty"`
	SourceType  string   `json:"sourceType,omitempty"`
	RepoRef     string   `json:"repoRef,omitempty"`
	Ref         string   `json:"ref,omitempty"`
	Path        string   `json:"path,omitempty"`
	Permissions []string `json:"permissions,omitempty"`
}

// FleetSkillList is the GET /api/squad/skills payload.
type FleetSkillList struct {
	Skills []SkillListEntry `json:"skills"`
	Fleet  bool             `json:"fleet,omitempty"`
}

// SkillView is the GET /api/squad/skills/{name} single-skill detail projection
// (ISI-3961 AC4). It is the list row plus the full CRD-authorized capability
// envelope the Compose surface renders when a skill is opened: the granted MCP
// tool refs, permissions, and the operator's pod-assembly requirements
// (toolchains + sidecars, §5.3.4). ISI-4002 (ADR-0016) additionally projects the
// inline body (see Inline below) so the Compose EDIT form can round-trip an
// inline skill — the ISI-3961 provenance/capability projection is unchanged, the
// authoring body is simply added for the edit read.
// The slice fields are non-nil on the wire ([] never null) so the console never
// branches on null.
type SkillView struct {
	Name       string `json:"name"`
	Namespace  string `json:"namespace"`
	UID        string `json:"uid"`
	TeamUID    string `json:"teamUid,omitempty"`
	TeamName   string `json:"teamName,omitempty"`
	SourceType string `json:"sourceType,omitempty"`
	// Inline carries the inline skill body (ISI-4002 / ADR-0016) so the Compose
	// EDIT form can hydrate and round-trip an inline-sourced skill — an inline
	// skill whose body was withheld would re-save as an empty body → 422. Empty
	// for a git-sourced skill. Combined with SourceType / RepoRef / Ref / Path /
	// Permissions, this view now carries everything the compose Skill form owns,
	// so fromWire('skills', view) reconstructs the SkillForm from THIS endpoint
	// rather than a colliding second /api/squad/skills/{name} route.
	Inline      string   `json:"inline,omitempty"`
	RepoRef     string   `json:"repoRef,omitempty"`
	Ref         string   `json:"ref,omitempty"`
	Path        string   `json:"path,omitempty"`
	McpToolRefs []string `json:"mcpToolRefs"`
	Permissions []string `json:"permissions"`
	Toolchains  []string `json:"toolchains"`
	Sidecars    []string `json:"sidecars"`
	// ResourceVersion is the Skill CR's metadata.resourceVersion at read time
	// (ISI-5361 Gap 6) — see TeamDetail.ResourceVersion. Round-tripped on a compose
	// PUT for optimistic concurrency; opaque to the console.
	ResourceVersion string `json:"resourceVersion,omitempty"`
	// UsedBy is the reverse reference index (ISI-5361 Gap 7): the Agents whose
	// skillRefs grant this skill and the Roles whose defaultSkills include it, so
	// the editor sees the blast radius before a save — editing a shared Skill
	// changes every referencing Agent/Role.
	UsedBy UsedBy `json:"usedBy"`
}

// UsedBy is a reverse "used by" reference index on a Role/Skill detail (ISI-5361,
// design ISI-5305 §5 Gap 7). It names the objects that reference the resource so the
// console can render the blast radius of an edit — changing a shared Role or Skill
// propagates to every referencing Agent. Counts are len(Agents)/len(Roles). Agents
// is always present and non-nil ([] never null). Roles is populated only for a
// Skill's used-by (the Roles whose defaultSkills list it); it is omitted — read as
// zero — on a Role's used-by, where "roles referencing a role" has no meaning.
type UsedBy struct {
	Agents []string `json:"agents"`
	Roles  []string `json:"roles,omitempty"`
}

// ── Authoring-spec detail projections (ADR-0016 / ISI-4002) ───────────────────
//
// These are the compose edit-form hydration reads: opening an Agent/Role/Project
// to EDIT loads its real authoring spec so the form is pre-filled and a PUT does
// not silently blow the spec away (the empty-form-on-edit bug, ISI-3985). Each
// *Detail is the compose WRITE wire shape byte-for-byte (composecrd.go
// agentRequest/roleRequest/projectRequest) MINUS the write-only `project`
// membership-scope field — so console/lib/compose.ts fromWire is the exact
// inverse of toWire, one mapper pair, no drift. NON-form CRD fields
// (capabilityOverrides, contextBudgetOverride, ownedBy, toolCredentials for
// Agent; workspacePVC, contextBudget, ownedBy for Project) are deliberately NOT
// surfaced: the read mirrors the write wire, not the full CRD spec, so an
// edit-save never appears to drop a field the form never showed. (Those fields
// survive a compose PUT only if upsert() merged rather than replaced — it
// REPLACES the spec, so they are dropped on edit-save regardless; this read is
// consistent with that, and the boundary is called out in the PR.)
//
// The wire ref/secret/fallback sub-objects reuse the SAME helper types the write
// contract decodes (objectRefWire/secretRefWire/fallbackModelWire/repoAuthWire in
// composecrd.go), so the JSON tags match the write shape exactly.

// AgentDetail is the GET /api/squad/agents/{name} authoring-spec projection.
type AgentDetail struct {
	Name                string             `json:"name"`
	RuntimeRef          objectRefWire      `json:"runtimeRef"`
	RoleRef             objectRefWire      `json:"roleRef"`
	SkillRefs           []objectRefWire    `json:"skillRefs,omitempty"`
	Model               string             `json:"model"`
	ModelEndpointRef    *secretRefWire     `json:"modelEndpointRef,omitempty"`
	CredentialSecretRef secretRefWire      `json:"credentialSecretRef"`
	CredentialClass     string             `json:"credentialClass,omitempty"`
	FallbackModel       *fallbackModelWire `json:"fallbackModel,omitempty"`
}

// EffectiveModelView is the GET /api/squad/agents/{name}/effective-model
// projection (ISI-4892 / S3, epic ISI-4822 Flow C). It answers "which model will
// this agent actually run, and why?" as a READ-ONLY projection over the shipped
// Model-Per-Role resolver (modelendpoint.Resolver.ResolveEffective, ISI-4430):
// the console renders Model + a provenance chip keyed by Tier without re-deriving
// precedence in TypeScript. Fail-closed (ErrNoModel) surfaces as Unresolved=true
// (a structured 200), never a 5xx — the read-out shows a non-blocking guardrail.
type EffectiveModelView struct {
	// Model is the resolved primary model id to display (e.g. "claude-sonnet-4-5").
	// Empty only when Unresolved is true.
	Model string `json:"model"`
	// Tier is the winning provenance tier: "agent" | "role" | "default". Empty
	// when Unresolved is true. Maps 1:1 to the S4 ProvenanceChip's `tier` prop.
	Tier string `json:"tier"`
	// RoleName is the Agent's roleRef name — the label the "from Role: {x}" chip
	// renders. Present regardless of the winning tier (informational).
	RoleName string `json:"roleName,omitempty"`
	// FallbackModel is the resolved fallback model id, informational for a future
	// stretch (the v1 read-out shows only the primary). Empty when none resolved.
	FallbackModel string `json:"fallbackModel,omitempty"`
	// Unresolved is true when no tier — not even the system-default ModelConfig —
	// supplies a model (resolver ErrNoModel). The read-out shows the guardrail.
	Unresolved bool `json:"unresolved,omitempty"`
}

// RoleDetail is the GET /api/squad/roles/{name} authoring-spec projection.
type RoleDetail struct {
	Name             string          `json:"name"`
	PromptRef        objectRefWire   `json:"promptRef"`
	DefaultSkills    []objectRefWire `json:"defaultSkills,omitempty"`
	RuntimeClassHint string          `json:"runtimeClassHint,omitempty"`
	// Model / FallbackModel / ActivePhases / Coordinator / CoordinatorMode are the
	// Model-Per-Role (ISI-4430) and phase-lifecycle (ISI-4431) spec fields the
	// edit-form must READ so an inline edit re-sends them unchanged. Omitting them
	// from the projection meant the compose PUT — a full-spec REPLACE — silently
	// wiped whatever the form could not see (ISI-5358 / ISI-5305 §5 Gap 2). JSON
	// tags mirror the write shape (roleRequest) byte-for-byte for a clean round-trip.
	Model           string             `json:"model,omitempty"`
	FallbackModel   *fallbackModelWire `json:"fallbackModel,omitempty"`
	ActivePhases    []string           `json:"activePhases,omitempty"`
	Coordinator     bool               `json:"coordinator,omitempty"`
	CoordinatorMode string             `json:"coordinatorMode,omitempty"`
	// ResourceVersion is the Role CR's metadata.resourceVersion at read time
	// (ISI-5361 Gap 6) — see TeamDetail.ResourceVersion. Round-tripped on a compose
	// PUT for optimistic concurrency; opaque to the console.
	ResourceVersion string `json:"resourceVersion,omitempty"`
	// UsedBy is the reverse reference index (ISI-5361 Gap 7): the Agents whose
	// roleRef names this Role, so the editor sees the blast radius before a save —
	// editing a shared Role re-roots every referencing Agent.
	UsedBy UsedBy `json:"usedBy"`
}

// projectRepoWire mirrors projectRequest.Repo byte-for-byte (composecrd.go).
type projectRepoWire struct {
	URL  string        `json:"url"`
	Ref  string        `json:"ref,omitempty"`
	Auth *repoAuthWire `json:"auth,omitempty"`
	// Sync mirrors spec.repo.sync so a compose PUT round-trips the full sub-spec
	// (§5.4, ISI-4843). The Settings SyncCard reads this to seed its toggle/interval
	// and hands it back unchanged except the fields it edits.
	Sync *ksquadv1.RepoSyncSpec `json:"sync,omitempty"`
}

// ProjectDetail is the GET /api/squad/projects/{name} authoring-spec projection.
type ProjectDetail struct {
	Name  string          `json:"name"`
	Repo  projectRepoWire `json:"repo"`
	Goals []string        `json:"goals,omitempty"`
	// Conventions + ArchDocRefs round-trip the non-secret descriptor fields so a
	// full-spec compose PUT preserves them across unrelated saves (ISI-5303).
	Conventions     string         `json:"conventions,omitempty"`
	ArchDocRefs     []string       `json:"archDocRefs,omitempty"`
	EgressPolicyRef *objectRefWire `json:"egressPolicyRef,omitempty"`
	// TeamID is the owning Team's UID — the namespace the project lives in is the
	// §12.1 tenancy root, so the Team in that namespace owns its credentials. The
	// project-settings page forwards it as the fleet-admin routing hint for the
	// credential store/test so an unbound admin needs no redundant manual team
	// pick (ISI-4917). Empty when the project's namespace has no Team CR.
	TeamID string `json:"teamId,omitempty"`
}

// RoleListEntry is one Role row in the fleet role list. Prompt is the referenced
// prompt object name; DefaultSkills is the declared default-skill ref names;
// RuntimeClassHint is the §5.1 scheduling hint.
type RoleListEntry struct {
	Name             string   `json:"name"`
	Namespace        string   `json:"namespace"`
	UID              string   `json:"uid"`
	Prompt           string   `json:"prompt,omitempty"`
	DefaultSkills    []string `json:"defaultSkills"`
	RuntimeClassHint string   `json:"runtimeClassHint,omitempty"`
	// Spec carries the ISI-7946 org-chart projection when the Role has
	// hierarchy data (ISI-8083 save round-trip): reportsTo + process, refs
	// resolved to Role names.
	Spec *RoleListSpec `json:"spec,omitempty"`
}

// FleetRoleList is the GET /api/squad/roles payload.
type FleetRoleList struct {
	Roles []RoleListEntry `json:"roles"`
	Fleet bool            `json:"fleet,omitempty"`
}

// RoleListSpec carries the ISI-7946 org-chart projection on the fleet Role
// list (the ISI-8083 save round-trip): the reporting edge and the manager's
// ordered process pipeline, refs resolved to Role NAMES. Stored refs may be
// names (the compose merge-PUT writes them) or UIDs (the original ISI-7946
// seeding) — both resolve against the listed roles so the console Team
// Builder can rebuild the hierarchy from this list alone.
type RoleListSpec struct {
	// ReportsTo is the manager Role's name; null = the root.
	ReportsTo *string `json:"reportsTo"`
	// Process is the manager's ordered stage pipeline (omitted when none).
	Process []RoleListProcessStage `json:"process,omitempty"`
}

// RoleListProcessStage is one stage of the projected pipeline.
type RoleListProcessStage struct {
	Stage string `json:"stage"`
	// RoleRef is the executing Role's name (UID refs resolved).
	RoleRef string `json:"roleRef"`
}

// FleetListReader projects the fleet-aware Teams/Agents/Skills/Roles lists. Every
// method takes the caller's server-derived Team UID (AuthorContext.TeamID) and
// admin bit: admin ⇒ fleet-wide (every squad), non-admin ⇒ fenced to the caller's
// Team namespace, never leaking another squad's resources. Production wires the
// cache-backed reader; tests wire a fake client.Reader.
type FleetListReader interface {
	Teams(ctx context.Context, teamUID string, admin bool) (FleetTeamList, error)
	Team(ctx context.Context, teamUID, targetUID string, admin bool) (TeamDetail, error)
	Agents(ctx context.Context, teamUID string, admin bool) (FleetAgentList, error)
	Skills(ctx context.Context, teamUID string, admin bool) (FleetSkillList, error)
	// Skill projects a single Skill by name within the caller's scope (ISI-3961
	// AC4). admin ⇒ resolves the name fleet-wide; non-admin ⇒ only within their
	// own Team namespace. A name the caller may not see (or that does not exist)
	// is existence-hiding ErrSkillNotFound — identical for "absent" and "forbidden".
	Skill(ctx context.Context, teamUID, name string, admin bool) (SkillView, error)
	Roles(ctx context.Context, teamUID string, admin bool) (FleetRoleList, error)
	// AgentDetail/RoleDetail/ProjectDetail project a single object's authoring spec
	// by name for the Compose edit-form (ADR-0016 / ISI-4002). tenant ⇒ resolve
	// {name} in the caller's own Team namespace; admin (no home ns) ⇒ resolve in
	// the namespace of the Team selected by targetTeamUID (the ?team= selector, the
	// same act-as-team seam ISI-3955 formalizes for writes). Any miss — empty name,
	// unresolved/foreign team, or a name absent from the resolved namespace — is
	// existence-hiding ErrTeamNotFound (the handler answers 404, never a 403 that
	// would confirm existence). (Skills reuse Skill/SkillView above, which ISI-4002
	// enriched with the inline body for the same round-trip.)
	AgentDetail(ctx context.Context, teamUID, name, targetTeamUID string, admin bool) (AgentDetail, error)
	RoleDetail(ctx context.Context, teamUID, name, targetTeamUID string, admin bool) (RoleDetail, error)
	ProjectDetail(ctx context.Context, teamUID, name, targetTeamUID string, admin bool) (ProjectDetail, error)
	// EffectiveModel projects the Model-Per-Role resolver's verdict for a single
	// Agent by name (ISI-4892 / S3): it loads the Agent + its referenced Role and
	// runs the SAME modelendpoint.Resolver.ResolveEffective the dispatch path and
	// admission webhook use, so the console never forks the precedence rule. Scoping
	// is identical to AgentDetail (same act-as-team seam; a miss is existence-hiding
	// ErrTeamNotFound). Read-only — no write verb rides this. A fail-closed
	// resolution (ErrNoModel) is a non-error verdict: it returns Unresolved=true.
	EffectiveModel(ctx context.Context, teamUID, name, targetTeamUID string, admin bool) (EffectiveModelView, error)
}

// ErrSkillNotFound is returned by a FleetListReader.Skill when no Skill the caller
// may see resolves to the requested name. The handler answers 404 — existence-hiding,
// so "does not exist" and "exists in another squad you may not read" are
// indistinguishable to a tenant (never a 403 that would confirm the skill exists).
var ErrSkillNotFound = errors.New("apiserver: no skill matches the caller's scope")

// ClientFleetListReader is the production FleetListReader over any client.Reader
// (the informer cache in the host; a fake client in tests). Read-only.
type ClientFleetListReader struct {
	reader client.Reader

	// secretReader is the DIRECT (uncached) corev1-capable reader the
	// effective-model resolver uses for the BYO endpoint-Secret Get (ISI-5420).
	// The shared informer cache (reader) carries only the ksquad CRDs, so a
	// Secret Get through it fail-closes every BYO-endpoint agent to a 502; this
	// dedicated reader decodes corev1. Nil in tests whose fixtures have no BYO
	// endpoint — the resolver then falls back to reader.
	secretReader client.Reader

	// modelConfigReader is the DIRECT (uncached) reader the effective-model
	// resolver uses for the org-default ModelConfig singleton Get (ISI-7354).
	// The shared informer cache can never serve it: the apiserver holds no
	// list/watch grant for modelconfigs (a fixed singleton needs none), so the
	// ModelConfig informer never syncs and a cache Get blocks — the
	// inherit-tier effective-model hang observed live during WS-4. Nil ⇒ falls
	// back to the cache reader (the pre-7354 behavior of tests without a
	// seeded default).
	modelConfigReader client.Reader

	// systemNamespace is where the org-default ModelConfig singleton lives for
	// the effective-model resolver (pkg/modelendpoint Resolver.SystemNamespace).
	// Empty ⇒ the resolver default ("k8squad-system"). Production wires the
	// apiserver's POD_NAMESPACE — the SAME release namespace the chart seeds
	// and the compose write targets (ISI-7354) — so shared-cluster installs can
	// never resolve each other's org default.
	systemNamespace string
}

// NewClientFleetListReader builds the fleet-list read model over a client.Reader
// (the informer cache in the host). The reader's scheme must have api/v1alpha1
// registered (see NewCacheReader). secretReader is the DIRECT corev1-capable
// reader for the effective-model resolver's endpoint-Secret Get (ISI-5420); pass
// nil when the fixture has no BYO endpoint (the resolver falls back to reader).
func NewClientFleetListReader(r client.Reader, secretReader client.Reader) *ClientFleetListReader {
	return &ClientFleetListReader{reader: r, secretReader: secretReader}
}

// WithModelConfigSource wires the effective-model resolver's org-default
// singleton read (ISI-7354): reader is the DIRECT (uncached) reader for the
// ModelConfig Get and systemNamespace the release namespace the singleton
// lives in. Both seams are optional — a nil reader falls back to the shared
// cache reader and an empty namespace to the resolver default, which is the
// pre-7354 behavior (and what tests without a seeded default rely on).
func (r *ClientFleetListReader) WithModelConfigSource(reader client.Reader, systemNamespace string) *ClientFleetListReader {
	if reader != nil {
		r.modelConfigReader = reader
	}
	if systemNamespace != "" {
		r.systemNamespace = systemNamespace
	}
	return r
}

// scope returns the List options that fence a list to the caller's tenancy: nil
// (every namespace) for an admin, else client.InNamespace(callerTeamNamespace)
// resolved by the caller's Team object UID. A non-admin whose UID resolves to no
// Team gets ErrTeamNotFound — authenticated, but no squad to read.
func (r *ClientFleetListReader) scope(ctx context.Context, teamUID string, admin bool) ([]client.ListOption, error) {
	if admin {
		// Fleet admin (ADR-0010 / ISI-3932): no InNamespace ⇒ every squad, exactly
		// as search.go widens to AllTeams. Unconditional — an admin has no home
		// tenancy, so scoping to teamUID would read empty (ISI-3921).
		return nil, nil
	}
	ns, err := r.teamNamespace(ctx, teamUID)
	if err != nil {
		return nil, err
	}
	return []client.ListOption{client.InNamespace(ns)}, nil
}

// teamNamespace resolves the caller's Team object UID to its HOME namespace
// (the §12.1 tenancy root) through the ONE shared resolver (teamhomens.go,
// ISI-5422), mapped onto this read model's ErrTeamNotFound vocabulary.
// Resolving by UID (not name) means a rename can never widen the scope and a
// name collision across namespaces can never cross tenancy.
func (r *ClientFleetListReader) teamNamespace(ctx context.Context, teamUID string) (string, error) {
	ns, err := resolveTeamHomeNamespace(ctx, r.reader, teamUID)
	if err != nil {
		return "", errTeamNotFoundFrom(err)
	}
	return ns, nil
}

// nsTeamRef is the owning-Team identity stamped onto a namespaced resource row.
type nsTeamRef struct{ uid, name string }

// nsTeamMap builds a namespace → owning-Team map from every Team CR (a Team lives
// in its squad namespace, §12.1), so a namespaced resource (Skill, Project, …) can
// carry its owning Team's UID/name. A namespace with no Team CR is simply absent
// (the row's TeamUID/TeamName stay empty rather than fabricated).
func (r *ClientFleetListReader) nsTeamMap(ctx context.Context) (map[string]nsTeamRef, error) {
	var teams ksquadv1.TeamList
	if err := r.reader.List(ctx, &teams); err != nil {
		return nil, err
	}
	m := make(map[string]nsTeamRef, len(teams.Items))
	for i := range teams.Items {
		t := &teams.Items[i]
		m[t.Namespace] = nsTeamRef{uid: string(t.UID), name: t.Name}
	}
	return m, nil
}

// nonNil returns s, or an empty (non-nil) slice when s is nil, so a projection's
// slice fields marshal to [] never null.
func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

// Teams lists Teams: admin ⇒ every squad; non-admin ⇒ only the caller's own Team
// (a single row). Deterministic: (namespace, name).
func (r *ClientFleetListReader) Teams(ctx context.Context, teamUID string, admin bool) (FleetTeamList, error) {
	opts, err := r.scope(ctx, teamUID, admin)
	if err != nil {
		return FleetTeamList{}, err
	}
	var teams ksquadv1.TeamList
	if err := r.reader.List(ctx, &teams, opts...); err != nil {
		return FleetTeamList{}, err
	}
	out := FleetTeamList{Teams: []TeamListEntry{}, Fleet: admin}
	for i := range teams.Items {
		out.Teams = append(out.Teams, teamListEntry(&teams.Items[i]))
	}
	sortByNamespaceName(out.Teams, func(e TeamListEntry) (string, string) { return e.Namespace, e.Name })
	return out, nil
}

// Team projects a single Team by object UID. admin ⇒ any Team; non-admin ⇒ only
// their own (a foreign or absent UID is existence-hiding ErrTeamNotFound, never a
// 403 that would confirm the Team exists).
func (r *ClientFleetListReader) Team(ctx context.Context, teamUID, targetUID string, admin bool) (TeamDetail, error) {
	if targetUID == "" {
		return TeamDetail{}, ErrTeamNotFound
	}
	if !admin && targetUID != teamUID {
		// A tenant may only read their own Team; a foreign UID is hidden as missing.
		return TeamDetail{}, ErrTeamNotFound
	}
	var teams ksquadv1.TeamList
	if err := r.reader.List(ctx, &teams); err != nil {
		return TeamDetail{}, err
	}
	for i := range teams.Items {
		t := &teams.Items[i]
		if string(t.UID) != targetUID {
			continue
		}
		detail := TeamDetail{
			TeamListEntry:     teamListEntry(t),
			NamespaceStrategy: t.Spec.NamespaceStrategy,
			Agents:            objectRefNames(t.Spec.Agents),
			Projects:          objectRefNames(t.Spec.Projects),
			Grants:            teamGrantsToWire(t.Spec.Grants),
			ResourceVersion:   t.ResourceVersion,
		}
		return detail, nil
	}
	return TeamDetail{}, ErrTeamNotFound
}

// Agents lists Agents: admin ⇒ every squad; non-admin ⇒ the caller's namespace.
func (r *ClientFleetListReader) Agents(ctx context.Context, teamUID string, admin bool) (FleetAgentList, error) {
	opts, err := r.scope(ctx, teamUID, admin)
	if err != nil {
		return FleetAgentList{}, err
	}
	var agents ksquadv1.AgentList
	if err := r.reader.List(ctx, &agents, opts...); err != nil {
		return FleetAgentList{}, err
	}
	// Resolve the coordinator flag per agent off its referenced Role (ISI-5283). Roles are listed in
	// the SAME scope as the agents and indexed by name; a dangling roleRef simply resolves to false
	// (the Role's own guard owns rejection — this projection never fabricates a coordinator badge).
	coordinatorRole := map[string]bool{}
	var roles ksquadv1.RoleList
	if err := r.reader.List(ctx, &roles, opts...); err == nil {
		for i := range roles.Items {
			if roles.Items[i].Spec.Coordinator {
				coordinatorRole[roles.Items[i].Name] = true
			}
		}
	}
	out := FleetAgentList{Agents: []AgentListEntry{}, Fleet: admin}
	for i := range agents.Items {
		a := &agents.Items[i]
		out.Agents = append(out.Agents, AgentListEntry{
			ID:          string(a.UID),
			Name:        a.Name,
			Namespace:   a.Namespace,
			Runtime:     a.Spec.RuntimeRef.Name,
			Role:        a.Spec.RoleRef.Name,
			Coordinator: a.Spec.RoleRef.Name != "" && coordinatorRole[a.Spec.RoleRef.Name],
			Model:       a.Spec.Model,
			SkillCount:  len(a.Spec.SkillRefs),
		})
	}
	sortByNamespaceName(out.Agents, func(e AgentListEntry) (string, string) { return e.Namespace, e.Name })
	return out, nil
}

// Skills lists Skills: admin ⇒ every squad; non-admin ⇒ the caller's namespace.
// Each row is stamped with its owning Team (via the namespace → Team map) and, for
// a git-sourced skill, its pinned provenance (ISI-3961 AC1).
func (r *ClientFleetListReader) Skills(ctx context.Context, teamUID string, admin bool) (FleetSkillList, error) {
	opts, err := r.scope(ctx, teamUID, admin)
	if err != nil {
		return FleetSkillList{}, err
	}
	nsTeam, err := r.nsTeamMap(ctx)
	if err != nil {
		return FleetSkillList{}, err
	}
	var skills ksquadv1.SkillList
	if err := r.reader.List(ctx, &skills, opts...); err != nil {
		return FleetSkillList{}, err
	}
	out := FleetSkillList{Skills: []SkillListEntry{}, Fleet: admin}
	for i := range skills.Items {
		s := &skills.Items[i]
		tr := nsTeam[s.Namespace]
		entry := SkillListEntry{
			Name:        s.Name,
			Namespace:   s.Namespace,
			UID:         string(s.UID),
			TeamUID:     tr.uid,
			TeamName:    tr.name,
			SourceType:  string(s.Spec.Source.Type),
			Permissions: s.Spec.Permissions,
		}
		if g := s.Spec.Source.Git; g != nil {
			entry.RepoRef, entry.Ref, entry.Path = g.RepoRef, g.Ref, g.Path
		}
		out.Skills = append(out.Skills, entry)
	}
	sortByNamespaceName(out.Skills, func(e SkillListEntry) (string, string) { return e.Namespace, e.Name })
	return out, nil
}

// Skill projects a single Skill by name (ISI-3961 AC4). admin ⇒ the name is
// resolved fleet-wide; non-admin ⇒ only within the caller's Team namespace (a
// name outside it is invisible). A name resolving to no visible Skill is
// existence-hiding ErrSkillNotFound. When an admin's name collides across squads
// (skill names are namespace-scoped, not cluster-unique) the first match by
// (namespace, name) order is returned deterministically — the fleet skill list is
// the disambiguating surface for that rare case.
func (r *ClientFleetListReader) Skill(ctx context.Context, teamUID, name string, admin bool) (SkillView, error) {
	if name == "" {
		return SkillView{}, ErrSkillNotFound
	}
	opts, err := r.scope(ctx, teamUID, admin)
	if err != nil {
		// A tenant whose UID resolves to no Team is existence-hiding, same as a
		// missing skill — never surface ErrTeamNotFound as a distinct signal here.
		if errors.Is(err, ErrTeamNotFound) {
			return SkillView{}, ErrSkillNotFound
		}
		return SkillView{}, err
	}
	nsTeam, err := r.nsTeamMap(ctx)
	if err != nil {
		return SkillView{}, err
	}
	var skills ksquadv1.SkillList
	if err := r.reader.List(ctx, &skills, opts...); err != nil {
		return SkillView{}, err
	}
	// Deterministic pick on name collision across namespaces (admin fleet view).
	matches := make([]*ksquadv1.Skill, 0, 1)
	for i := range skills.Items {
		if skills.Items[i].Name == name {
			matches = append(matches, &skills.Items[i])
		}
	}
	if len(matches) == 0 {
		return SkillView{}, ErrSkillNotFound
	}
	sort.Slice(matches, func(a, b int) bool { return matches[a].Namespace < matches[b].Namespace })
	s := matches[0]
	tr := nsTeam[s.Namespace]
	view := SkillView{
		Name:            s.Name,
		Namespace:       s.Namespace,
		UID:             string(s.UID),
		TeamUID:         tr.uid,
		TeamName:        tr.name,
		SourceType:      string(s.Spec.Source.Type),
		Inline:          s.Spec.Source.Inline,
		McpToolRefs:     objectRefNames(s.Spec.McpToolRefs),
		Permissions:     nonNil(s.Spec.Permissions),
		Toolchains:      nonNil(s.Spec.Requires.Toolchains),
		Sidecars:        nonNil(s.Spec.Requires.Sidecars),
		ResourceVersion: s.ResourceVersion,
		UsedBy:          UsedBy{Agents: []string{}, Roles: []string{}},
	}
	if g := s.Spec.Source.Git; g != nil {
		view.RepoRef, view.Ref, view.Path = g.RepoRef, g.Ref, g.Path
	}
	// Reverse "used by" index (ISI-5361 Gap 7): the Agents (skillRefs) and Roles
	// (defaultSkills) in the skill's own namespace that reference it — the blast
	// radius of editing a shared skill. A read failure is a genuine read-model
	// outage (502), never a silently-zero count.
	used, err := r.skillUsedBy(ctx, s.Namespace, s.Name)
	if err != nil {
		return SkillView{}, err
	}
	view.UsedBy = used
	return view, nil
}

// Roles lists Roles: admin ⇒ every squad; non-admin ⇒ the caller's namespace.
func (r *ClientFleetListReader) Roles(ctx context.Context, teamUID string, admin bool) (FleetRoleList, error) {
	opts, err := r.scope(ctx, teamUID, admin)
	if err != nil {
		return FleetRoleList{}, err
	}
	var roles ksquadv1.RoleList
	if err := r.reader.List(ctx, &roles, opts...); err != nil {
		return FleetRoleList{}, err
	}
	out := FleetRoleList{Roles: []RoleListEntry{}, Fleet: admin}
	// Refs resolve co-namespaced (a Role and its manager live in the same
	// squad namespace, §12.1): index every listed Role by UID so a UID-stored
	// edge (the ISI-7946 seeding shape) resolves to its Role name while a
	// name-stored edge (the compose merge-PUT shape) passes through.
	uidToName := make(map[string]string, len(roles.Items))
	for i := range roles.Items {
		ro := &roles.Items[i]
		uidToName[ro.Namespace+"/"+string(ro.UID)] = ro.Name
	}
	resolveRef := func(ns, ref string) string {
		if name, ok := uidToName[ns+"/"+ref]; ok {
			return name
		}
		return ref
	}
	for i := range roles.Items {
		ro := &roles.Items[i]
		entry := RoleListEntry{
			Name:             ro.Name,
			Namespace:        ro.Namespace,
			UID:              string(ro.UID),
			Prompt:           ro.Spec.PromptRef.Name,
			DefaultSkills:    objectRefNames(ro.Spec.DefaultSkills),
			RuntimeClassHint: ro.Spec.RuntimeClassHint,
		}
		if ro.Spec.ReportsTo != nil || len(ro.Spec.Process) > 0 {
			spec := &RoleListSpec{}
			if ref := ro.Spec.ReportsTo; ref != nil && ref.Name != "" {
				name := resolveRef(ro.Namespace, ref.Name)
				spec.ReportsTo = &name
			}
			for _, st := range ro.Spec.Process {
				spec.Process = append(spec.Process, RoleListProcessStage{
					Stage:   st.Stage,
					RoleRef: resolveRef(ro.Namespace, st.RoleRef.Name),
				})
			}
			entry.Spec = spec
		}
		out.Roles = append(out.Roles, entry)
	}
	sortByNamespaceName(out.Roles, func(e RoleListEntry) (string, string) { return e.Namespace, e.Name })
	return out, nil
}

// roleUsedBy builds the reverse "used by" index for a Role (ISI-5361 Gap 7): the
// names of the Agents in ns whose roleRef names roleName — the blast radius an
// editor sees before changing a shared Role (every listed Agent re-roots on save).
// Agents and Roles are co-namespaced within a squad (§12.1), so a name match within
// ns is the reference (mirroring the coordinatorRole indexing in Agents). The slice
// is non-nil ([] never null) and sorted for a deterministic wire order.
func (r *ClientFleetListReader) roleUsedBy(ctx context.Context, ns, roleName string) (UsedBy, error) {
	var agents ksquadv1.AgentList
	if err := r.reader.List(ctx, &agents, client.InNamespace(ns)); err != nil {
		return UsedBy{}, err
	}
	u := UsedBy{Agents: []string{}}
	for i := range agents.Items {
		if agents.Items[i].Spec.RoleRef.Name == roleName {
			u.Agents = append(u.Agents, agents.Items[i].Name)
		}
	}
	sort.Strings(u.Agents)
	return u, nil
}

// skillUsedBy builds the reverse "used by" index for a Skill (ISI-5361 Gap 7): the
// Agents in ns whose skillRefs grant skillName, plus the Roles in ns whose
// defaultSkills include it — both surfaced because a shared skill reaches Agents
// directly and transitively through a Role's default set. Slices are non-nil ([]
// never null) and sorted for a deterministic wire order.
func (r *ClientFleetListReader) skillUsedBy(ctx context.Context, ns, skillName string) (UsedBy, error) {
	var agents ksquadv1.AgentList
	if err := r.reader.List(ctx, &agents, client.InNamespace(ns)); err != nil {
		return UsedBy{}, err
	}
	u := UsedBy{Agents: []string{}, Roles: []string{}}
	for i := range agents.Items {
		for _, sr := range agents.Items[i].Spec.SkillRefs {
			if sr.Name == skillName {
				u.Agents = append(u.Agents, agents.Items[i].Name)
				break
			}
		}
	}
	var roles ksquadv1.RoleList
	if err := r.reader.List(ctx, &roles, client.InNamespace(ns)); err != nil {
		return UsedBy{}, err
	}
	for i := range roles.Items {
		for _, ds := range roles.Items[i].Spec.DefaultSkills {
			if ds.Name == skillName {
				u.Roles = append(u.Roles, roles.Items[i].Name)
				break
			}
		}
	}
	sort.Strings(u.Agents)
	sort.Strings(u.Roles)
	return u, nil
}

// detailNamespace resolves the namespace an authoring-detail read filters within
// (ADR-0016 §D2). tenant ⇒ the caller's own Team namespace (from teamUID); admin
// ⇒ the namespace of the Team named by targetTeamUID (the ?team= selector), which
// is REQUIRED because a name is not fleet-unique (two squads can each own an agent
// `cade`). Any miss — empty selector, unknown/foreign UID — surfaces as
// ErrTeamNotFound (existence-hiding 404), reusing teamNamespace's resolution so a
// rename can never widen scope and a name collision can never cross tenancy.
func (r *ClientFleetListReader) detailNamespace(ctx context.Context, teamUID, targetTeamUID string, admin bool) (string, error) {
	if admin {
		if targetTeamUID == "" {
			// An admin has no home tenancy, so with no ?team= there is no squad to
			// resolve the name in — existence-hiding, never a distinct "pick a team".
			return "", ErrTeamNotFound
		}
		return r.teamNamespace(ctx, targetTeamUID)
	}
	return r.teamNamespace(ctx, teamUID)
}

// AgentDetail projects a single Agent's authoring spec by name (ADR-0016). See the
// interface doc for scoping; a name absent from the resolved namespace is
// existence-hiding ErrTeamNotFound.
func (r *ClientFleetListReader) AgentDetail(ctx context.Context, teamUID, name, targetTeamUID string, admin bool) (AgentDetail, error) {
	if name == "" {
		return AgentDetail{}, ErrTeamNotFound
	}
	ns, err := r.detailNamespace(ctx, teamUID, targetTeamUID, admin)
	if err != nil {
		return AgentDetail{}, err
	}
	var agents ksquadv1.AgentList
	if err := r.reader.List(ctx, &agents, client.InNamespace(ns)); err != nil {
		return AgentDetail{}, err
	}
	for i := range agents.Items {
		a := &agents.Items[i]
		if a.Name != name {
			continue
		}
		return agentDetail(a), nil
	}
	return AgentDetail{}, ErrTeamNotFound
}

// EffectiveModel resolves the effective model + provenance tier for one Agent by
// name (ISI-4892 / S3). It mirrors AgentDetail's scope-and-find, then runs the
// shipped resolver over the SAME client.Reader (informer cache in the host), so
// the console renders a pure projection of the Go precedence rule (Agent → Role →
// system-default ModelConfig) rather than re-implementing it. Read-only.
func (r *ClientFleetListReader) EffectiveModel(ctx context.Context, teamUID, name, targetTeamUID string, admin bool) (EffectiveModelView, error) {
	if name == "" {
		return EffectiveModelView{}, ErrTeamNotFound
	}
	ns, err := r.detailNamespace(ctx, teamUID, targetTeamUID, admin)
	if err != nil {
		return EffectiveModelView{}, err
	}
	var agents ksquadv1.AgentList
	if err := r.reader.List(ctx, &agents, client.InNamespace(ns)); err != nil {
		return EffectiveModelView{}, err
	}
	var agent *ksquadv1.Agent
	for i := range agents.Items {
		if agents.Items[i].Name == name {
			agent = &agents.Items[i]
			break
		}
	}
	if agent == nil {
		return EffectiveModelView{}, ErrTeamNotFound
	}

	// Fetch the referenced Role best-effort: a dangling roleRef contributes
	// nothing to the walk (its own guard, GuardAgentRole, owns the dangling-ref
	// warning — ISI-7403), while a transient read error fails closed so the
	// read-out never lies about the tier.
	var role *ksquadv1.Role
	if agent.Spec.RoleRef.Name != "" {
		roleNS := agent.Spec.RoleRef.Namespace
		if roleNS == "" {
			roleNS = agent.Namespace
		}
		var ro ksquadv1.Role
		switch err := r.reader.Get(ctx, client.ObjectKey{Namespace: roleNS, Name: agent.Spec.RoleRef.Name}, &ro); {
		case err == nil:
			role = &ro
		case apierrors.IsNotFound(err):
			// dangling roleRef — role tier contributes nothing
		default:
			return EffectiveModelView{}, err
		}
	}

	// ISI-7354: the org-default ModelConfig Get must NOT ride the shared
	// informer cache — the apiserver holds no list/watch grant for
	// modelconfigs, so that informer never syncs and the Get blocks (the
	// inherit-tier hang). It goes through the direct model-config reader when
	// wired, and the singleton lives in the wired release namespace.
	mcReader := r.modelConfigReader
	if mcReader == nil {
		mcReader = r.reader
	}
	resolver := modelendpoint.Resolver{
		Reader:          mcReader,
		SecretReader:    r.secretReader,
		SystemNamespace: r.systemNamespace,
	}
	primary, fallback, tier, ok, err := resolver.ResolveEffective(ctx, agent, role)
	if errors.Is(err, modelendpoint.ErrNoModel) {
		// Fail-closed (ISI-4430 D3): a non-error verdict for the read-out — it
		// renders the non-blocking guardrail, not a 5xx.
		return EffectiveModelView{Unresolved: true, RoleName: agent.Spec.RoleRef.Name}, nil
	}
	if err != nil {
		return EffectiveModelView{}, err
	}
	view := EffectiveModelView{
		Model:    primary.Model,
		Tier:     string(tier),
		RoleName: agent.Spec.RoleRef.Name,
	}
	if ok {
		view.FallbackModel = fallback.Model
	}
	return view, nil
}

// RoleDetail projects a single Role's authoring spec by name (ADR-0016).
func (r *ClientFleetListReader) RoleDetail(ctx context.Context, teamUID, name, targetTeamUID string, admin bool) (RoleDetail, error) {
	if name == "" {
		return RoleDetail{}, ErrTeamNotFound
	}
	ns, err := r.detailNamespace(ctx, teamUID, targetTeamUID, admin)
	if err != nil {
		return RoleDetail{}, err
	}
	var roles ksquadv1.RoleList
	if err := r.reader.List(ctx, &roles, client.InNamespace(ns)); err != nil {
		return RoleDetail{}, err
	}
	for i := range roles.Items {
		ro := &roles.Items[i]
		if ro.Name != name {
			continue
		}
		detail := roleDetail(ro)
		// Reverse "used by" index (ISI-5361 Gap 7): the Agents in the role's own
		// namespace whose roleRef names it — the blast radius of editing a shared
		// role. A read failure is a genuine read-model outage (502), never a
		// silently-zero count.
		used, uerr := r.roleUsedBy(ctx, ro.Namespace, ro.Name)
		if uerr != nil {
			return RoleDetail{}, uerr
		}
		detail.UsedBy = used
		return detail, nil
	}
	return RoleDetail{}, ErrTeamNotFound
}

// ProjectDetail projects a single Project's authoring spec by name (ADR-0016).
//
// An unbound fleet admin (admin, no ?team=) resolves the project FLEET-WIDE by
// name through the shared resolveProjectFleetWide spine (ISI-6267) — the same
// resolution the sibling GET /api/projects/{id}/settings route uses
// (projectsettings.go). The two routes are documented to resolve identically
// (projectresolve.go) but had diverged: detailNamespace returned ErrTeamNotFound
// for the admin-no-team case, so the console's fetchProjectDetail (which never
// sends ?team=) got a 404 → null detail, breaking the Credentials Vault
// save/test. Fleet-wide resolution is UID-first and returns ErrProjectAmbiguous
// (409) on a bare-name collision — never first-match-wins across squads. The
// existing ?team= path still targets a single admin-selected squad; non-admin
// callers stay team-fenced.
func (r *ClientFleetListReader) ProjectDetail(ctx context.Context, teamUID, name, targetTeamUID string, admin bool) (ProjectDetail, error) {
	if name == "" {
		return ProjectDetail{}, ErrTeamNotFound
	}
	var ns string
	if admin && targetTeamUID == "" {
		resolvedNS, resolvedName, rerr := resolveProjectFleetWide(ctx, r.reader, name)
		if rerr != nil {
			return ProjectDetail{}, rerr
		}
		ns, name = resolvedNS, resolvedName
	} else {
		dns, err := r.detailNamespace(ctx, teamUID, targetTeamUID, admin)
		if err != nil {
			return ProjectDetail{}, err
		}
		ns = dns
	}
	var projects ksquadv1.ProjectList
	if err := r.reader.List(ctx, &projects, client.InNamespace(ns)); err != nil {
		return ProjectDetail{}, err
	}
	for i := range projects.Items {
		p := &projects.Items[i]
		if p.Name != name {
			continue
		}
		d := projectDetail(p)
		// Stamp the owning Team UID (namespace = §12.1 tenancy root) so a fleet
		// admin's credential store/test routes to the project's own team without
		// a manual pick (ISI-4917). Best-effort: a resolution miss leaves teamId
		// empty (omitempty) and the caller falls back to its own team scope.
		if teamsByNS, terr := r.nsTeamMap(ctx); terr == nil {
			d.TeamID = teamsByNS[p.Namespace].uid
		}
		return d, nil
	}
	return ProjectDetail{}, ErrTeamNotFound
}

// agentDetail projects an Agent CR into the write-wire authoring shape (ADR-0016).
func agentDetail(a *ksquadv1.Agent) AgentDetail {
	d := AgentDetail{
		Name:                a.Name,
		RuntimeRef:          objectRefWire{Name: a.Spec.RuntimeRef.Name, Namespace: a.Spec.RuntimeRef.Namespace},
		RoleRef:             objectRefWire{Name: a.Spec.RoleRef.Name, Namespace: a.Spec.RoleRef.Namespace},
		Model:               a.Spec.Model,
		CredentialSecretRef: secretRefWire{Name: a.Spec.CredentialSecretRef.Name, Key: a.Spec.CredentialSecretRef.Key},
		CredentialClass:     a.Spec.CredentialClass,
	}
	for _, sr := range a.Spec.SkillRefs {
		d.SkillRefs = append(d.SkillRefs, objectRefWire{Name: sr.Name, Namespace: sr.Namespace})
	}
	if a.Spec.ModelEndpointRef != nil {
		d.ModelEndpointRef = &secretRefWire{Name: a.Spec.ModelEndpointRef.Name, Key: a.Spec.ModelEndpointRef.Key}
	}
	if fb := a.Spec.FallbackModel; fb != nil {
		w := &fallbackModelWire{Model: fb.Model}
		if fb.ModelEndpointRef != nil {
			w.ModelEndpointRef = &secretRefWire{Name: fb.ModelEndpointRef.Name, Key: fb.ModelEndpointRef.Key}
		}
		d.FallbackModel = w
	}
	return d
}

// roleDetail projects a Role CR into the write-wire authoring shape (ADR-0016).
func roleDetail(ro *ksquadv1.Role) RoleDetail {
	d := RoleDetail{
		Name:             ro.Name,
		PromptRef:        objectRefWire{Name: ro.Spec.PromptRef.Name, Namespace: ro.Spec.PromptRef.Namespace},
		RuntimeClassHint: ro.Spec.RuntimeClassHint,
		Model:            ro.Spec.Model,
		ActivePhases:     ro.Spec.ActivePhases,
		Coordinator:      ro.Spec.Coordinator,
		CoordinatorMode:  ro.Spec.CoordinatorMode,
		ResourceVersion:  ro.ResourceVersion,
		UsedBy:           UsedBy{Agents: []string{}},
	}
	for _, ds := range ro.Spec.DefaultSkills {
		d.DefaultSkills = append(d.DefaultSkills, objectRefWire{Name: ds.Name, Namespace: ds.Namespace})
	}
	if fb := ro.Spec.FallbackModel; fb != nil {
		w := &fallbackModelWire{Model: fb.Model}
		if fb.ModelEndpointRef != nil {
			w.ModelEndpointRef = &secretRefWire{Name: fb.ModelEndpointRef.Name, Key: fb.ModelEndpointRef.Key}
		}
		d.FallbackModel = w
	}
	return d
}

// projectDetail projects a Project CR into the write-wire authoring shape (ADR-0016).
func projectDetail(p *ksquadv1.Project) ProjectDetail {
	d := ProjectDetail{
		Name:        p.Name,
		Repo:        projectRepoWire{URL: p.Spec.Repo.URL, Ref: p.Spec.Repo.Ref},
		Goals:       p.Spec.Goals,
		Conventions: p.Spec.Conventions,
		ArchDocRefs: p.Spec.ArchDocRefs,
	}
	if p.Spec.Repo.Auth != nil {
		d.Repo.Auth = &repoAuthWire{CredentialSecretRef: secretRefWire{
			Name: p.Spec.Repo.Auth.CredentialSecretRef.Name,
			Key:  p.Spec.Repo.Auth.CredentialSecretRef.Key,
		}}
	}
	if p.Spec.Repo.Sync != nil {
		d.Repo.Sync = p.Spec.Repo.Sync
	}
	if p.Spec.EgressPolicyRef != nil {
		d.EgressPolicyRef = &objectRefWire{Name: p.Spec.EgressPolicyRef.Name, Namespace: p.Spec.EgressPolicyRef.Namespace}
	}
	return d
}

// teamListEntry projects a Team into its list row, reading membership counts off
// the spec refs (no per-namespace fan-out).
func teamListEntry(t *ksquadv1.Team) TeamListEntry {
	return TeamListEntry{
		Name:         t.Name,
		Namespace:    t.Namespace,
		UID:          string(t.UID),
		AgentCount:   len(t.Spec.Agents),
		ProjectCount: len(t.Spec.Projects),
	}
}

// teamGrantsToWire projects TeamSpec.Grants onto the compose wire shape
// (capabilityGrantWire, composecrd.go) — the exact inverse of the
// teamRequest.Grants write mapping, so fromWire(TeamDetail) reconstructs the
// edit form and a PUT round-trips every grant (ISI-5360 Gap 4). Never-nil ([]
// not null); each grant's Capabilities is likewise non-nil. Order is preserved
// as authored (Grants is a listMapKey=role list — stable by role).
func teamGrantsToWire(grants []ksquadv1.CapabilityGrant) []capabilityGrantWire {
	out := make([]capabilityGrantWire, 0, len(grants))
	for _, g := range grants {
		out = append(out, capabilityGrantWire{Role: g.Role, Capabilities: nonNil(g.Capabilities)})
	}
	return out
}

// objectRefNames extracts the Name of each ref into a fresh, never-nil, sorted
// slice so the wire shape is deterministic ([] never null).
func objectRefNames(refs []ksquadv1.ObjectRef) []string {
	out := make([]string, 0, len(refs))
	for _, ref := range refs {
		out = append(out, ref.Name)
	}
	sort.Strings(out)
	return out
}

// sortByNamespaceName sorts a slice of list rows by (namespace, name) using the
// supplied key extractor — the deterministic fleet order every list returns.
func sortByNamespaceName[T any](items []T, key func(T) (ns, name string)) {
	sort.Slice(items, func(a, b int) bool {
		nsA, nameA := key(items[a])
		nsB, nameB := key(items[b])
		if nsA != nsB {
			return nsA < nsB
		}
		return nameA < nameB
	})
}

// ── HTTP handlers ───────────────────────────────────────────────────────────
// All ride the §13 BFF authz choke point (mounted in routes), so the
// AuthorContext is already stamped; the projection is scoped to that context's
// Team + admin bit and NOTHING tenancy-relevant is read from the request. A
// caller whose Team scope resolves to no Team gets 404, distinct from the 401 an
// unauthenticated caller gets.

// squadTeams is the handler behind GET /api/squad/teams.
func (s *Server) squadTeams(reader FleetListReader) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		auth, admin, ok := authScopeAdmin(w, r)
		if !ok {
			return
		}
		list, err := reader.Teams(r.Context(), auth, admin)
		if errors.Is(err, ErrTeamNotFound) {
			writeJSONError(w, http.StatusNotFound, "no teams for this caller")
			return
		}
		if err != nil {
			writeJSONError(w, http.StatusBadGateway, "teams read model unavailable")
			return
		}
		writeJSON(w, http.StatusOK, list)
	}
}

// squadTeamDetail is the handler behind GET /api/squad/teams/{uid}.
func (s *Server) squadTeamDetail(reader FleetListReader) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		auth, admin, ok := authScopeAdmin(w, r)
		if !ok {
			return
		}
		targetUID := muxVar(r, "uid")
		detail, err := reader.Team(r.Context(), auth, targetUID, admin)
		if errors.Is(err, ErrTeamNotFound) {
			writeJSONError(w, http.StatusNotFound, "no such team")
			return
		}
		if err != nil {
			writeJSONError(w, http.StatusBadGateway, "team read model unavailable")
			return
		}
		writeJSON(w, http.StatusOK, detail)
	}
}

// squadAgents is the handler behind GET /api/squad/agents.
func (s *Server) squadAgents(reader FleetListReader) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		auth, admin, ok := authScopeAdmin(w, r)
		if !ok {
			return
		}
		list, err := reader.Agents(r.Context(), auth, admin)
		if errors.Is(err, ErrTeamNotFound) {
			writeJSONError(w, http.StatusNotFound, "no agents for this caller")
			return
		}
		if err != nil {
			writeJSONError(w, http.StatusBadGateway, "agents read model unavailable")
			return
		}
		writeJSON(w, http.StatusOK, list)
	}
}

// squadSkills is the handler behind GET /api/squad/skills.
func (s *Server) squadSkills(reader FleetListReader) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		auth, admin, ok := authScopeAdmin(w, r)
		if !ok {
			return
		}
		list, err := reader.Skills(r.Context(), auth, admin)
		if errors.Is(err, ErrTeamNotFound) {
			writeJSONError(w, http.StatusNotFound, "no skills for this caller")
			return
		}
		if err != nil {
			writeJSONError(w, http.StatusBadGateway, "skills read model unavailable")
			return
		}
		writeJSON(w, http.StatusOK, list)
	}
}

// squadSkillDetail is the handler behind GET /api/squad/skills/{name} (ISI-3961
// AC4). Like the list handlers it rides the §13 choke point; the projection is
// scoped to the AuthorContext (admin ⇒ any squad by name, tenant ⇒ own ns) and the
// only request-derived value is the {name} path var. A name the caller may not see
// (or that does not exist) is existence-hiding 404 — never a 403 that would confirm
// the skill exists.
func (s *Server) squadSkillDetail(reader FleetListReader) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		auth, admin, ok := authScopeAdmin(w, r)
		if !ok {
			return
		}
		name := muxVar(r, "name")
		view, err := reader.Skill(r.Context(), auth, name, admin)
		if errors.Is(err, ErrSkillNotFound) {
			writeJSONError(w, http.StatusNotFound, "no such skill")
			return
		}
		if err != nil {
			writeJSONError(w, http.StatusBadGateway, "skill read model unavailable")
			return
		}
		writeJSON(w, http.StatusOK, view)
	}
}

// squadAgentDetail is the handler behind GET /api/squad/agents/{name} (ADR-0016).
// Like squadSkillDetail it rides the §13 choke point; the projection is scoped to
// the AuthorContext (admin ⇒ the squad named by ?team=, tenant ⇒ own ns) and the
// request-derived values are the {name} path var and the ?team= selector. A name
// the caller may not see (or that does not exist) is existence-hiding 404.
func (s *Server) squadAgentDetail(reader FleetListReader) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		auth, admin, ok := authScopeAdmin(w, r)
		if !ok {
			return
		}
		detail, err := reader.AgentDetail(r.Context(), auth, muxVar(r, "name"), r.URL.Query().Get("team"), admin)
		if errors.Is(err, ErrTeamNotFound) {
			writeJSONError(w, http.StatusNotFound, "no such agent")
			return
		}
		if err != nil {
			writeJSONError(w, http.StatusBadGateway, "agent read model unavailable")
			return
		}
		writeJSON(w, http.StatusOK, detail)
	}
}

// squadAgentEffectiveModel is the handler behind GET
// /api/squad/agents/{name}/effective-model (ISI-4892 / S3). It rides the SAME §13
// authz choke point and act-as-team scoping as squadAgentDetail: a name the caller
// may not see (or that does not exist) is existence-hiding 404, never a 403. The
// body is the read-only EffectiveModelView (Model + provenance tier); a fail-closed
// resolution is a structured 200 (unresolved:true), not a 5xx. GET-only.
func (s *Server) squadAgentEffectiveModel(reader FleetListReader) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		auth, admin, ok := authScopeAdmin(w, r)
		if !ok {
			return
		}
		view, err := reader.EffectiveModel(r.Context(), auth, muxVar(r, "name"), r.URL.Query().Get("team"), admin)
		if errors.Is(err, ErrTeamNotFound) {
			writeJSONError(w, http.StatusNotFound, "no such agent")
			return
		}
		if err != nil {
			writeJSONError(w, http.StatusBadGateway, "effective-model read unavailable")
			return
		}
		writeJSON(w, http.StatusOK, view)
	}
}

// squadRoleDetail is the handler behind GET /api/squad/roles/{name} (ADR-0016).
func (s *Server) squadRoleDetail(reader FleetListReader) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		auth, admin, ok := authScopeAdmin(w, r)
		if !ok {
			return
		}
		detail, err := reader.RoleDetail(r.Context(), auth, muxVar(r, "name"), r.URL.Query().Get("team"), admin)
		if errors.Is(err, ErrTeamNotFound) {
			writeJSONError(w, http.StatusNotFound, "no such role")
			return
		}
		if err != nil {
			writeJSONError(w, http.StatusBadGateway, "role read model unavailable")
			return
		}
		writeJSON(w, http.StatusOK, detail)
	}
}

// squadProjectDetail is the handler behind GET /api/squad/projects/{name} (ADR-0016).
func (s *Server) squadProjectDetail(reader FleetListReader) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		auth, admin, ok := authScopeAdmin(w, r)
		if !ok {
			return
		}
		detail, err := reader.ProjectDetail(r.Context(), auth, muxVar(r, "name"), r.URL.Query().Get("team"), admin)
		switch {
		case err == nil:
			writeJSON(w, http.StatusOK, detail)
		case errors.Is(err, ErrTeamNotFound), errors.Is(err, ErrProjectNotFound):
			// Both are existence-hiding 404s: a missing team scope and a project
			// absent fleet-wide are indistinguishable to the caller (NFR-SEC5).
			writeJSONError(w, http.StatusNotFound, "no such project")
		case errors.Is(err, ErrProjectAmbiguous):
			// Admin bare-name collision across squads (ISI-6267) — address by uid.
			writeJSONError(w, http.StatusConflict, "project name ambiguous across squads; address by uid")
		default:
			writeJSONError(w, http.StatusBadGateway, "project read model unavailable")
		}
	}
}

// squadRoles is the handler behind GET /api/squad/roles.
func (s *Server) squadRoles(reader FleetListReader) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		auth, admin, ok := authScopeAdmin(w, r)
		if !ok {
			return
		}
		list, err := reader.Roles(r.Context(), auth, admin)
		if errors.Is(err, ErrTeamNotFound) {
			writeJSONError(w, http.StatusNotFound, "no roles for this caller")
			return
		}
		if err != nil {
			writeJSONError(w, http.StatusBadGateway, "roles read model unavailable")
			return
		}
		writeJSON(w, http.StatusOK, list)
	}
}
