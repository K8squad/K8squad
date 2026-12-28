package execmemory

import "strings"

// config.go wires the execution-memory port from the environment. The variable
// names match the ContentRemixer adapter and the k8squad-test deployment
// (secret memkeys-run-token, svc memkeys.memkeys.svc:3000), so both harnesses
// configure identically.
//
// An absent base URL, secret, or company id leaves the port nil — a valid
// no-op [MemKeys] whose every method degrades to nothing/ErrUnsupported. So a
// deployment without the MemKeys wiring (local dev, CI, a cluster before the
// seam rolls out) behaves exactly as before and needs no nil-guard at the call
// site.
const (
	EnvBaseURL   = "MEMKEYS_BASE_URL"         // e.g. http://memkeys.memkeys.svc:3000
	EnvSecret    = "MEMKEYS_RUN_TOKEN_SECRET" // #nosec G101 -- this is the env var NAME the HS256 issuer secret rides under (k8s secret memkeys-run-token), not a credential value
	EnvCompanyID = "MEMKEYS_COMPANY_ID"       // → JWT company_id → tenant floor
	EnvSubject   = "MEMKEYS_SUBJECT"          // → JWT sub (workload id); defaults to defaultSubject
	EnvProject   = "MEMKEYS_PROJECT"          // entity.project base; defaults to DefaultProject
)

// DefaultProject is the entity.project base when MEMKEYS_PROJECT is unset: the
// K8squad tenant project within the JWT company_id tenant floor.
const DefaultProject = "k8squad"

// FromEnv builds the execution-memory port from the MEMKEYS_* environment using
// getenv (pass os.Getenv). It returns a nil *MemKeys — a valid no-op — when the
// base URL, secret, or company id is absent, so an unconfigured deployment
// simply does not record or recall (and callers need no nil-check; see
// MemKeys's method guards). defaultSubject names the workload for the JWT sub
// claim when MEMKEYS_SUBJECT is unset (e.g. "operator", "rundrive").
func FromEnv(getenv func(string) string, defaultSubject string) *MemKeys {
	client := ClientFromEnv(getenv, defaultSubject)
	if client == nil {
		return nil
	}
	project := strings.TrimSpace(getenv(EnvProject))
	if project == "" {
		project = DefaultProject
	}
	return NewMemKeys(client, project)
}

// ClientFromEnv builds the shared MemKeys four-op client from the MEMKEYS_*
// environment, or nil when the base URL, secret, or company id is absent.
// defaultSubject names the workload for the JWT sub claim when MEMKEYS_SUBJECT
// is unset.
func ClientFromEnv(getenv func(string) string, defaultSubject string) *Client {
	base := strings.TrimSpace(getenv(EnvBaseURL))
	secret := strings.TrimSpace(getenv(EnvSecret))
	company := strings.TrimSpace(getenv(EnvCompanyID))
	if base == "" || secret == "" || company == "" {
		return nil
	}
	subject := strings.TrimSpace(getenv(EnvSubject))
	if subject == "" {
		subject = defaultSubject
	}
	return NewClient(base, &HS256TokenSource{
		Secret:    []byte(secret),
		CompanyID: company,
		Subject:   subject,
	})
}
