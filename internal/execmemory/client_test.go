package execmemory

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// stubServer stands in for the MemKeys HTTP server, recording the last request
// so a test can assert the client's wire shape, and returning a canned body.
type stubServer struct {
	srv        *httptest.Server
	lastMethod string
	lastPath   string
	lastQuery  string
	lastBody   []byte
	lastAuth   string
	status     int
	respond    string
}

func newStub(status int, respond string) *stubServer {
	s := &stubServer{status: status, respond: respond}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.lastMethod = r.Method
		s.lastPath = r.URL.Path
		s.lastQuery = r.URL.RawQuery
		s.lastAuth = r.Header.Get("Authorization")
		s.lastBody, _ = io.ReadAll(r.Body)
		w.WriteHeader(s.status)
		_, _ = io.WriteString(w, s.respond)
	}))
	return s
}

func (s *stubServer) close() { s.srv.Close() }

func TestClientStoreWiresEnvelopeAndAuth(t *testing.T) {
	stub := newStub(200, `{"fact_id":"f1","keyed":true}`)
	defer stub.close()
	c := NewClient(stub.srv.URL, StaticToken("tok-123"))

	res, err := c.Store(context.Background(), Envelope{
		Source: Source{Kind: SourceTelemetryLearning, EmittedAt: time.Now()},
		Entity: Entity{Service: "s1"},
		Fact:   Fact{Type: FactContext, Subject: "exec:planner:checkpoint", Body: map[string]any{"x": 1}},
	})
	if err != nil {
		t.Fatalf("Store: %v", err)
	}
	if res.FactID != "f1" || !res.Keyed {
		t.Fatalf("Store result = %+v", res)
	}
	if stub.lastMethod != http.MethodPost || stub.lastPath != pathFacts {
		t.Fatalf("Store hit %s %s; want POST %s", stub.lastMethod, stub.lastPath, pathFacts)
	}
	if stub.lastAuth != "Bearer tok-123" {
		t.Fatalf("auth header = %q", stub.lastAuth)
	}
	var sent Envelope
	if err := json.Unmarshal(stub.lastBody, &sent); err != nil {
		t.Fatalf("decode sent body: %v", err)
	}
	if sent.Fact.Subject != "exec:planner:checkpoint" {
		t.Fatalf("sent subject = %q", sent.Fact.Subject)
	}
}

func TestClientStoreValidatesLocally(t *testing.T) {
	c := NewClient("http://unused", nil)
	// Missing source.kind — must fail before any network call.
	_, err := c.Store(context.Background(), Envelope{Fact: Fact{Body: "x"}})
	if err == nil || !strings.Contains(err.Error(), "source.kind") {
		t.Fatalf("Store validation err = %v", err)
	}
	if Retriable(err) {
		t.Fatal("InputError must not be retriable")
	}
}

func TestClientFetchBuildsKeyedQuery(t *testing.T) {
	stub := newStub(200, `{"facts":[]}`)
	defer stub.close()
	c := NewClient(stub.srv.URL, nil)
	if _, err := c.Fetch(context.Background(), Keys{Service: "s1", Type: FactContext, Valid: "current", Limit: 16}); err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	q := stub.lastQuery
	for _, want := range []string{"entity.service=s1", "type=context", "valid=current", "limit=16"} {
		if !strings.Contains(q, want) {
			t.Errorf("query %q missing %q", q, want)
		}
	}
}

func TestClientFetchRequiresAKey(t *testing.T) {
	c := NewClient("http://unused", nil)
	_, err := c.Fetch(context.Background(), Keys{})
	if err == nil || !strings.Contains(err.Error(), "at least one entity key") {
		t.Fatalf("Fetch with no keys err = %v", err)
	}
}

func TestClientErrorTaxonomyParsed(t *testing.T) {
	stub := newStub(403, `{"code":"forbidden","retriable":false,"detail":"nope"}`)
	defer stub.close()
	c := NewClient(stub.srv.URL, nil)
	_, err := c.Fetch(context.Background(), Keys{Service: "s1"})
	if err == nil {
		t.Fatal("want APIError")
	}
	if !strings.Contains(err.Error(), "forbidden") {
		t.Fatalf("err = %v", err)
	}
	if Retriable(err) {
		t.Fatal("forbidden must not be retriable")
	}
}

func TestClientFeatureDisabledDetected(t *testing.T) {
	stub := newStub(501, `{"code":"feature_disabled","retriable":false,"detail":"semantic off"}`)
	defer stub.close()
	c := NewClient(stub.srv.URL, nil)
	_, err := c.Search(context.Background(), SearchQuery{Query: "hi"})
	if !isFeatureDisabled(err) {
		t.Fatalf("want feature_disabled, got %v", err)
	}
}

func TestClient5xxIsRetriable(t *testing.T) {
	stub := newStub(503, `upstream unavailable`) // non-taxonomy body
	defer stub.close()
	c := NewClient(stub.srv.URL, nil)
	_, err := c.Fetch(context.Background(), Keys{Service: "s1"})
	if !Retriable(err) {
		t.Fatalf("5xx should be retriable; err = %v", err)
	}
}

func TestClientTraverseNeedsStartID(t *testing.T) {
	c := NewClient("http://unused", nil)
	_, err := c.Traverse(context.Background(), TraverseRequest{})
	if err == nil || !strings.Contains(err.Error(), "start.id") {
		t.Fatalf("Traverse without start.id err = %v", err)
	}
}

func TestHS256TokenClaims(t *testing.T) {
	fixed := time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC)
	ts := &HS256TokenSource{
		Secret:    []byte("shhh"),
		CompanyID: "comp-1",
		Subject:   "rundrive",
		Now:       func() time.Time { return fixed },
	}
	tok, err := ts.Token(context.Background())
	if err != nil {
		t.Fatalf("Token: %v", err)
	}
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		t.Fatalf("token has %d parts; want 3", len(parts))
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	var claims map[string]any
	if err := json.Unmarshal(payload, &claims); err != nil {
		t.Fatalf("decode claims: %v", err)
	}
	if claims["company_id"] != "comp-1" || claims["sub"] != "rundrive" {
		t.Fatalf("claims = %v", claims)
	}
	if claims["iat"] != float64(fixed.Unix()) {
		t.Fatalf("iat = %v want %d", claims["iat"], fixed.Unix())
	}
	if claims["exp"] != float64(fixed.Add(DefaultTokenTTL).Unix()) {
		t.Fatalf("exp = %v", claims["exp"])
	}
}

func TestHS256TokenRejectsIncompleteSource(t *testing.T) {
	if _, err := (&HS256TokenSource{}).Token(context.Background()); err == nil {
		t.Fatal("empty token source should error")
	}
	if _, err := (&HS256TokenSource{Secret: []byte("x")}).Token(context.Background()); err == nil {
		t.Fatal("missing company/sub should error")
	}
}

func TestClientFromEnvMintsUsableToken(t *testing.T) {
	env := map[string]string{
		EnvBaseURL:   "http://memkeys:3000",
		EnvSecret:    "s",
		EnvCompanyID: "c",
		EnvSubject:   "w",
	}
	c := ClientFromEnv(func(k string) string { return env[k] }, "default")
	if c == nil {
		t.Fatal("ClientFromEnv returned nil for full env")
	}
	tok, err := c.tokens.Token(context.Background())
	if err != nil || tok == "" {
		t.Fatalf("token from env client: %q err=%v", tok, err)
	}
}
