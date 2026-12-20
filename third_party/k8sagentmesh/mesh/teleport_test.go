/*
Copyright 2026 The K8sAgentMesh Authors.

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

package mesh

// teleport_test.go — the A′-PoC Teleporter seam-extension battery (ADR-0035
// §3b, ISI-8443 / stories ISI-8440 S1-S3). It proves the three SEAM-ONLY
// deliverables and the Code Reviewer back-compat bar (ISI-8441 CR-1…CR-5):
//
//   - S1: the optional Teleporter capability, the AsTeleporter probe, the
//     opaque serializable SuspendToken, and the ChildProcessAdapter bridge
//     that drives a host's Teleporter — declining fail-closed for a plain host.
//   - S2: the gateway idle-reaper calls Suspend (worker freed) on a Teleporter
//     host, persists the token, and leaves a non-Teleporter / declined (dind)
//     instance on the UNCHANGED SIGSTOP path; a failed suspend stays resident.
//   - S3: the router resumes a suspended slot on first traffic, re-routes to
//     the (new) endpoint, single-flights concurrent resumes, and keeps the
//     token for retry on a resume failure.

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/K8sAgentMesh/K8sAgentMesh/a2a"
)

// teleHost is a fakeHost that also implements the optional Teleporter
// capability (ADR-0035 §3b). It records Suspend/Resume calls, can be told to
// fail either, can decline specific instances (the dind quarantine, §4.3), and
// can block Resume on a gate so the single-flight test can hold the in-flight
// window open.
type teleHost struct {
	*fakeHost
	store *instStore

	mu       sync.Mutex
	suspends int
	resumes  int

	suspendErr  error
	resumeErr   error
	declineAll  bool          // Teleportable returns false for every instance (dind)
	resumeEP    string        // endpoint the resumed instance serves (the re-route target)
	resumeGate  chan struct{} // if non-nil, Resume blocks until it is closed
	lastResumed *fakeInstance
}

func newTeleHost() *teleHost {
	h, store := newRetainingFakeHost()
	return &teleHost{fakeHost: h, store: store, resumeEP: "http://resumed-elsewhere:9999"}
}

// instStore retains every instance a fakeHost launched so a test can read back
// the signals the adapter drove (the fakeHost itself does not keep them).
type instStore struct {
	mu    sync.Mutex
	insts []*fakeInstance
}

func (s *instStore) add(i *fakeInstance) { s.mu.Lock(); s.insts = append(s.insts, i); s.mu.Unlock() }

func (s *instStore) at(t *testing.T, i int) *fakeInstance {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if i >= len(s.insts) {
		t.Fatalf("no launched instance %d", i)
	}
	return s.insts[i]
}

// newRetainingFakeHost returns a fakeHost that retains each instance it
// launches, plus the store those instances land in.
func newRetainingFakeHost() (*fakeHost, *instStore) {
	store := &instStore{}
	h := &fakeHost{}
	h.nextInst = func(i int) *fakeInstance {
		inst := &fakeInstance{id: fmt.Sprintf("inst-%d", i), endpoint: fmt.Sprintf("http://inst-%d:8080", i)}
		store.add(inst)
		return inst
	}
	return h, store
}

func (h *teleHost) Suspend(_ context.Context, inst Instance) (SuspendToken, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.suspends++
	if h.suspendErr != nil {
		return SuspendToken{}, h.suspendErr
	}
	// The token carries only an opaque host reference — no live handle.
	return SuspendToken{Ref: "obj://snap/" + inst.ID()}, nil
}

func (h *teleHost) Resume(_ context.Context, tok SuspendToken) (Instance, error) {
	if gate := h.gate(); gate != nil {
		<-gate
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.resumes++
	if h.resumeErr != nil {
		return nil, h.resumeErr
	}
	inst := &fakeInstance{id: "resumed-" + tok.Ref, endpoint: h.resumeEP}
	h.lastResumed = inst
	return inst, nil
}

func (h *teleHost) Teleportable(Instance) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return !h.declineAll
}

func (h *teleHost) gate() chan struct{} {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.resumeGate
}

func (h *teleHost) suspendCount() int { h.mu.Lock(); defer h.mu.Unlock(); return h.suspends }
func (h *teleHost) resumeCount() int  { h.mu.Lock(); defer h.mu.Unlock(); return h.resumes }

// teleportEnv is the standing envelope for the teleport battery.
func teleportEnv() Envelope {
	return Envelope{
		RuntimeType: "opencode",
		Model:       "model-a",
		Identity:    a2a.AgentIdentity{Name: "coder", Squad: "team-acme", Project: "p"},
		Skills:      []string{"go"},
	}
}

// teleLifecycle arms the ladder with tiny bounds so the sweep drives
// idle→(teleport or hibernate) quickly; HibernateToStop is held long enough
// that a suspended/hibernated slot does not race on to STOPPED mid-assertion.
func teleLifecycle() LifecycleConfig {
	return LifecycleConfig{
		Hibernate:       true,
		CheckInterval:   5 * time.Millisecond,
		IdleToHibernate: 20 * time.Millisecond,
		HibernateToStop: 10 * time.Second,
	}
}

// newTeleGateway wires a real ChildProcessAdapter (opencode) on the given host
// with an injected router, behind a started Gateway. Returning the host/router
// lets the test assert the exact host Teleporter calls and the re-routed
// endpoint. The caller defers the returned cancel.
func newTeleGateway(t *testing.T, host PlatformHost, router *fakeRouter) (*Gateway, context.CancelFunc) {
	t.Helper()
	adapter, err := NewOpenCodeAdapter(host, testOpenCodeSpec(), WithRouter(router))
	if err != nil {
		t.Fatalf("NewOpenCodeAdapter: %v", err)
	}
	gw, err := NewGateway(GatewayConfig{
		Adapter: adapter, Envelope: teleportEnv(), Min: 1, Lifecycle: teleLifecycle(),
	})
	if err != nil {
		t.Fatalf("NewGateway: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	if err := gw.Start(ctx); err != nil {
		cancel()
		t.Fatalf("Start: %v", err)
	}
	return gw, cancel
}

// pollUntil polls cond until true or the deadline passes (the sweep runs on its
// own ticker — the test observes its OUTPUT, not its cadence).
func pollUntil(t *testing.T, d time.Duration, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatal(msg)
}

func firstProc(gw *Gateway) ProcessInfo { return gw.Processes()[0] }

// --- S1: capability, probe, token, adapter bridge ---------------------------

// TestS1_AsTeleporterProbe proves the type-assertion discovery (CR-1): a plain
// host is not-capable and a teleport-capable host is; LocalHost (a real default
// host) is intentionally NOT a Teleporter.
func TestS1_AsTeleporterProbe(t *testing.T) {
	if _, ok := AsTeleporter(&fakeHost{}); ok {
		t.Fatal("plain fakeHost must not be a Teleporter")
	}
	if _, ok := AsTeleporter(&LocalHost{}); ok {
		t.Fatal("LocalHost must not implement Teleporter (INV-4 back-compat)")
	}
	if _, ok := AsTeleporter(newTeleHost()); !ok {
		t.Fatal("teleHost must be a Teleporter")
	}
}

// TestS1_SuspendTokenRoundTrips proves the token is an opaque, serializable
// value that survives marshal/unmarshal (S1-AC3: persists across restart).
func TestS1_SuspendTokenRoundTrips(t *testing.T) {
	tok := SuspendToken{Ref: "obj://snap/inst-7"}
	b, err := json.Marshal(tok)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var got SuspendToken
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got != tok {
		t.Fatalf("round-trip = %+v, want %+v", got, tok)
	}
}

// TestS1_BridgeDeclinesPlainHost proves the ChildProcessAdapter bridge fails
// closed on a non-Teleporter host (CR-1/CR-2): Teleportable is false and Suspend
// errors rather than silently no-op'ing — a plain host keeps today's path.
func TestS1_BridgeDeclinesPlainHost(t *testing.T) {
	adapter, err := NewOpenCodeAdapter(&fakeHost{}, testOpenCodeSpec())
	if err != nil {
		t.Fatal(err)
	}
	tb, ok := adapter.(TeleportBridge)
	if !ok {
		t.Fatal("ChildProcessAdapter must provide the TeleportBridge")
	}
	h, _, err := adapter.Spawn(context.Background(), teleportEnv())
	if err != nil {
		t.Fatal(err)
	}
	if tb.Teleportable(h) {
		t.Fatal("Teleportable must be false for a non-Teleporter host")
	}
	if _, err := tb.Suspend(context.Background(), h); err == nil {
		t.Fatal("Suspend must fail closed on a non-Teleporter host")
	}
}

// TestS1_BridgeDrivesHostTeleporter proves the bridge drives the host's
// Teleporter: Teleportable consults it, Suspend returns the host token, and
// Resume returns a FRESH handle at the new endpoint while preserving the card.
func TestS1_BridgeDrivesHostTeleporter(t *testing.T) {
	host := newTeleHost()
	adapter, err := NewOpenCodeAdapter(host, testOpenCodeSpec())
	if err != nil {
		t.Fatal(err)
	}
	tb := adapter.(TeleportBridge)
	h, card, err := adapter.Spawn(context.Background(), teleportEnv())
	if err != nil {
		t.Fatal(err)
	}
	if !tb.Teleportable(h) {
		t.Fatal("Teleportable must be true for a capable host")
	}
	tok, err := tb.Suspend(context.Background(), h)
	if err != nil {
		t.Fatalf("Suspend: %v", err)
	}
	if tok.Ref == "" {
		t.Fatal("Suspend must return a non-empty opaque token")
	}
	nh, err := tb.Resume(context.Background(), h, tok)
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if nh.Endpoint() != host.resumeEP {
		t.Fatalf("resumed endpoint = %q, want the new endpoint %q (the §3a re-route)", nh.Endpoint(), host.resumeEP)
	}
	if nh.Endpoint() == h.Endpoint() {
		t.Fatal("resumed endpoint must differ from the pre-suspend endpoint")
	}
	// The restored handle serves the same standing card (recovered from prev).
	rcard, err := adapter.Register(context.Background(), nh)
	if err != nil {
		t.Fatalf("Register resumed: %v", err)
	}
	if rcard.Agent.Name != card.Agent.Name {
		t.Fatalf("resumed card identity = %q, want %q", rcard.Agent.Name, card.Agent.Name)
	}
}

// --- S2: idle-reaper → Suspend (guarded) ------------------------------------

// TestS2_ReaperSuspendsOnTeleporterHost proves the reaper frees the worker via
// Suspend (not SIGSTOP) on a Teleporter host, and persists the token
// (S2-AC1/AC5). The instance receives NO SIGSTOP — the teleport arm augments,
// not duplicates, the hibernate arm.
func TestS2_ReaperSuspendsOnTeleporterHost(t *testing.T) {
	host := newTeleHost()
	gw, cancel := newTeleGateway(t, host, &fakeRouter{stream: &nopStream{}})
	defer cancel()

	pollUntil(t, 2*time.Second, func() bool {
		return firstProc(gw).State == StateSuspended
	}, "process never suspended past idleToHibernate")

	if n := host.suspendCount(); n != 1 {
		t.Fatalf("host Suspend calls = %d, want exactly 1", n)
	}
	// No SIGSTOP landed on the suspended instance (the hibernate arm was not
	// taken — teleport replaced it for a teleportable instance).
	inst := host.specAt0Instance(t)
	if _, ok := inst.lastSignal(); ok {
		t.Fatal("suspended instance must not receive SIGSTOP (hibernate arm must not fire)")
	}
}

// TestS2_NonTeleporterHostUnchanged proves a non-Teleporter host keeps today's
// exact SIGSTOP freeze-in-place path (S2-AC2 / CR-2 / INV-4): the slot
// HIBERNATES and the instance gets SIGSTOP.
func TestS2_NonTeleporterHostUnchanged(t *testing.T) {
	host, store := newRetainingFakeHost()
	gw, cancel := newTeleGateway(t, host, &fakeRouter{stream: &nopStream{}})
	defer cancel()

	pollUntil(t, 2*time.Second, func() bool {
		return firstProc(gw).State == StateHibernated
	}, "non-Teleporter process never hibernated (SIGSTOP path broken)")

	inst := store.at(t, 0)
	sig, ok := inst.lastSignal()
	if !ok || sig != syscall.SIGSTOP {
		t.Fatalf("non-Teleporter host must SIGSTOP; lastSignal=%v ok=%v", sig, ok)
	}
}

// TestS2_DindDeclineFallsBackToSIGSTOP proves a declined (dind) instance never
// teleports and falls back to SIGSTOP-in-place (S2-AC3 / CR-3 / INV-5).
func TestS2_DindDeclineFallsBackToSIGSTOP(t *testing.T) {
	host := newTeleHost()
	host.declineAll = true // model a docker-capability run the host declines
	gw, cancel := newTeleGateway(t, host, &fakeRouter{stream: &nopStream{}})
	defer cancel()

	pollUntil(t, 2*time.Second, func() bool {
		return firstProc(gw).State == StateHibernated
	}, "declined instance never fell back to hibernate")

	if n := host.suspendCount(); n != 0 {
		t.Fatalf("declined instance must not be suspended; Suspend calls = %d", n)
	}
	inst := host.specAt0Instance(t)
	if sig, ok := inst.lastSignal(); !ok || sig != syscall.SIGSTOP {
		t.Fatalf("declined instance must SIGSTOP; lastSignal=%v ok=%v", sig, ok)
	}
}

// TestS2_SuspendErrorStaysResident proves a failed Suspend never loses the run
// (S2-AC4): the slot returns to IDLE and no token is persisted.
func TestS2_SuspendErrorStaysResident(t *testing.T) {
	host := newTeleHost()
	host.suspendErr = fmt.Errorf("boom: checkpoint store unavailable")
	gw, cancel := newTeleGateway(t, host, &fakeRouter{stream: &nopStream{}})
	defer cancel()

	// At least one suspend attempt happens, then the slot is IDLE again.
	pollUntil(t, 2*time.Second, func() bool {
		return host.suspendCount() >= 1
	}, "reaper never attempted Suspend")
	pollUntil(t, 2*time.Second, func() bool {
		return firstProc(gw).State == StateIdle
	}, "slot did not revert to IDLE after a failed Suspend")
	if firstProc(gw).State == StateSuspended {
		t.Fatal("a failed Suspend must not leave the slot SUSPENDED")
	}
}

// --- S3: router → Resume + re-route -----------------------------------------

// TestS3_RouteResumesAndReRoutes proves inbound traffic to a suspended slot
// resumes it and re-routes to the NEW endpoint (S3-AC1/AC5): the router forwards
// to the resumed endpoint and the token is cleared.
func TestS3_RouteResumesAndReRoutes(t *testing.T) {
	host := newTeleHost()
	router := &fakeRouter{stream: &nopStream{}}
	gw, cancel := newTeleGateway(t, host, router)
	defer cancel()

	pollUntil(t, 2*time.Second, func() bool {
		return firstProc(gw).State == StateSuspended
	}, "process never suspended")

	stream, err := gw.Route(context.Background(), "", task("t-1"))
	if err != nil {
		t.Fatalf("Route after suspend: %v", err)
	}
	if stream != nil {
		_ = stream.Close()
	}
	if n := host.resumeCount(); n != 1 {
		t.Fatalf("host Resume calls = %d, want exactly 1", n)
	}
	// The router forwarded to the RESUMED (new) endpoint — the §3a re-route.
	if ep := router.lastEndpoint(); ep != host.resumeEP {
		t.Fatalf("routed to %q, want the resumed endpoint %q", ep, host.resumeEP)
	}
	// Token cleared and the slot is resident again (no longer SUSPENDED).
	pollUntil(t, time.Second, func() bool {
		s := firstProc(gw).State
		return s == StateIdle || s == StateActive
	}, "slot did not become resident after resume")
}

// TestS3_ConcurrentResumeSingleFlight proves two concurrent requests for the
// same suspended slot call Resume at most once (S3-AC2): the first does the
// resume (held open by the gate) and the second is refused with the retryable
// ErrProcessBusy rather than double-resuming.
func TestS3_ConcurrentResumeSingleFlight(t *testing.T) {
	host := newTeleHost()
	host.resumeGate = make(chan struct{})
	router := &fakeRouter{stream: &nopStream{}}
	gw, cancel := newTeleGateway(t, host, router)
	defer cancel()

	pollUntil(t, 2*time.Second, func() bool {
		return firstProc(gw).State == StateSuspended
	}, "process never suspended")
	target := firstProc(gw).EndpointID

	var wg sync.WaitGroup
	var mu sync.Mutex
	var errs []error
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s, err := gw.Route(context.Background(), target, task("t-conc"))
			mu.Lock()
			errs = append(errs, err)
			mu.Unlock()
			if s != nil {
				_ = s.Close()
			}
		}()
	}
	// Let the first claim the resume, then release the gate so it completes.
	pollUntil(t, time.Second, func() bool { return firstProc(gw).State == StateActive }, "no request claimed the resume")
	time.Sleep(10 * time.Millisecond) // give the second request time to be refused
	close(host.resumeGate)
	wg.Wait()

	if n := host.resumeCount(); n != 1 {
		t.Fatalf("Resume called %d times under concurrency, want exactly 1 (single-flight)", n)
	}
	mu.Lock()
	defer mu.Unlock()
	var busy, ok int
	for _, e := range errs {
		switch e {
		case nil:
			ok++
		case ErrProcessBusy:
			busy++
		default:
			t.Fatalf("unexpected route error: %v", e)
		}
	}
	if ok != 1 || busy != 1 {
		t.Fatalf("want one success + one retryable ErrProcessBusy, got ok=%d busy=%d", ok, busy)
	}
}

// TestS3_ResumeFailureRetryable proves a Resume failure yields a retryable
// error (not a silent hang) and RETAINS the token, so a later route succeeds
// (S3-AC3).
func TestS3_ResumeFailureRetryable(t *testing.T) {
	host := newTeleHost()
	host.resumeErr = fmt.Errorf("boom: restore failed")
	router := &fakeRouter{stream: &nopStream{}}
	gw, cancel := newTeleGateway(t, host, router)
	defer cancel()

	pollUntil(t, 2*time.Second, func() bool {
		return firstProc(gw).State == StateSuspended
	}, "process never suspended")

	if _, err := gw.Route(context.Background(), "", task("t-fail")); err == nil {
		t.Fatal("Route must return a retryable error when Resume fails")
	}
	// Token retained, slot back to SUSPENDED — the next route retries.
	pollUntil(t, time.Second, func() bool {
		return firstProc(gw).State == StateSuspended
	}, "slot did not return to SUSPENDED for retry after a failed resume")

	host.mu.Lock()
	host.resumeErr = nil
	host.mu.Unlock()
	stream, err := gw.Route(context.Background(), "", task("t-retry"))
	if err != nil {
		t.Fatalf("retry Route after clearing resumeErr: %v", err)
	}
	if stream != nil {
		_ = stream.Close()
	}
	if ep := router.lastEndpoint(); ep != host.resumeEP {
		t.Fatalf("retry routed to %q, want resumed endpoint %q", ep, host.resumeEP)
	}
}

// TestS3_ResidentRouteUnchanged proves a normal idle route never touches the
// Teleporter (S3-AC4): no Resume is called for a resident process.
func TestS3_ResidentRouteUnchanged(t *testing.T) {
	host := newTeleHost()
	router := &fakeRouter{stream: &nopStream{}}
	// No hibernate arming: the process stays IDLE/resident.
	adapter, err := NewOpenCodeAdapter(host, testOpenCodeSpec(), WithRouter(router))
	if err != nil {
		t.Fatal(err)
	}
	gw, err := NewGateway(GatewayConfig{Adapter: adapter, Envelope: teleportEnv(), Min: 1})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := gw.Start(ctx); err != nil {
		t.Fatal(err)
	}
	stream, err := gw.Route(ctx, "", task("t-resident"))
	if err != nil {
		t.Fatalf("resident Route: %v", err)
	}
	if stream != nil {
		_ = stream.Close()
	}
	if n := host.resumeCount(); n != 0 {
		t.Fatalf("resident route must not Resume; Resume calls = %d", n)
	}
}

// --- test helpers ------------------------------------------------------------

func task(id string) a2a.Task {
	return a2a.Task{A2ATaskID: id, Identity: a2a.AgentIdentity{Project: "p"}}
}

// specAt0Instance returns the instance the teleHost launched for slot 0.
func (h *teleHost) specAt0Instance(t *testing.T) *fakeInstance {
	return h.store.at(t, 0)
}

func (r *fakeRouter) lastEndpoint() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.endpoints) == 0 {
		return ""
	}
	return r.endpoints[len(r.endpoints)-1]
}
