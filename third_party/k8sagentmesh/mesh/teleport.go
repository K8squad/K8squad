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

import "context"

// teleport.go — the OPTIONAL Teleporter capability (ADR-0035 §3b, Path A′
// A′-PoC seam extension, ISI-8443 / stories ISI-8440 S1-S3). It is the
// primary, substrate-INDEPENDENT deliverable of the PoC: a first-class
// suspend-to-storage (worker freed) + restore-elsewhere (new endpoint) verb
// that the base SIGSTOP/SIGCONT freeze-in-place vocabulary cannot express
// (§3a: Signal returns only error and cannot restore onto a different
// Instance/endpoint; Wake is contractually no-re-init/fast/local).
//
// The capability is OPTIONAL and discovered by type assertion so the two-method
// PlatformHost (mesh.go) and four-method Instance contracts are untouched:
//
//   - A host that CAN free a worker between requests and restore it elsewhere
//     implements Teleporter; the lifecycle layer probes with AsTeleporter and
//     drives Suspend/Resume.
//   - A host that does NOT implement it (LocalHost, the kube sandbox-pod host)
//     keeps today's SIGSTOP/SIGCONT freeze-in-place semantics, byte-for-byte —
//     the probe simply returns not-capable and every existing call path stands.
//
// The extension is GENERIC: any checkpointer (substrate's ateom-gvisor, CRIU, a
// future Kata path) can back it, which is exactly why SEAM-ONLY is a viable
// sub-decision — the teleport capability can land on the kube host via any
// checkpointer with no substrate dependency at all (ADR-0035 §3b closing note).

// SuspendToken is the opaque, serializable reference a Teleporter hands back
// from Suspend and consumes on Resume. The mesh PERSISTS and REPLAYS it but
// NEVER interprets it: it carries no live handles and no host-internal
// pointers, only a host-assigned reference string (e.g. an object-storage key),
// so it survives a gateway restart (ADR-0035 §3b; story S1-AC3). A host encodes
// whatever it needs to restore the snapshot into Ref.
type SuspendToken struct {
	// Ref is the host-assigned, opaque snapshot reference. Treated as an opaque
	// value by the mesh; serialized verbatim when the token is persisted.
	Ref string `json:"ref"`
}

// Teleporter is an OPTIONAL PlatformHost capability. A host that implements it
// can free an instance's worker between requests (suspend) and restore it —
// possibly on a different worker, at a new endpoint — on demand (resume). Hosts
// that do not implement it keep SIGSTOP/SIGCONT freeze-in-place semantics
// (ADR-0035 §3b; the interface body is the ADR's contract verbatim).
type Teleporter interface {
	// Suspend snapshots the instance, frees its worker, and returns an opaque
	// SuspendToken the mesh persists. The Instance is invalid afterward — the
	// caller MUST discard it and route the next request through Resume.
	Suspend(ctx context.Context, inst Instance) (SuspendToken, error)
	// Resume restores from the token onto a (possibly new) worker and returns a
	// fresh Instance whose Endpoint() MAY differ. Callers MUST re-read
	// Endpoint() off the returned Instance and re-route to it — the endpoint
	// change IS the capability (ADR-0035 §3a); caching the pre-suspend endpoint
	// anywhere downstream is a bug.
	Resume(ctx context.Context, tok SuspendToken) (Instance, error)
	// Teleportable reports whether a given instance can be suspended at all. A
	// host MUST return false for any instance it cannot safely checkpoint —
	// notably a docker-capability (dind) run, whose checkpoint/restore under
	// runsc is unproven (ADR-0035 §4.3, §6 item 3; INV-5). A false instance
	// falls back to SIGSTOP-in-place / stays resident and never teleports.
	Teleportable(inst Instance) bool
}

// AsTeleporter probes a PlatformHost for the optional Teleporter capability. It
// is the one allowed discovery path (ADR-0035 §3b: "an optional capability
// interface the generic lifecycle logic probes for"): a plain host returns
// (nil, false) and keeps its freeze-in-place semantics; a teleport-capable host
// returns its Teleporter and true.
func AsTeleporter(h PlatformHost) (Teleporter, bool) {
	tp, ok := h.(Teleporter)
	return tp, ok
}

// TeleportBridge is the OPTIONAL adapter-side capability the gateway's reaper
// and router use to drive teleport WITHOUT reaching below the mesh seam. The
// gateway speaks only the RuntimeAdapter seam and holds only opaque Handles
// (gateway.go), while the Teleporter operates on host Instances — this bridge
// is the one narrow translation between the two, owned by the adapter that
// knows both its PlatformHost and the concrete Handle it hands out.
//
// It is satisfied ONLY when the adapter's host implements Teleporter: the base
// ChildProcessAdapter implements the bridge (below) but every method declines
// for a plain host, so a LocalHost/kube-host-backed adapter keeps today's
// SIGSTOP/SIGCONT path with zero behavioral change. Adapters whose host cannot
// teleport need not implement the bridge at all; the gateway's probe then
// yields not-capable.
type TeleportBridge interface {
	// Teleportable reports whether the instance behind h may be suspended. It
	// is false whenever the host is not a Teleporter OR the host declines the
	// instance (e.g. dind). The reaper MUST consult it before Suspend (§4.3).
	Teleportable(h Handle) bool
	// Suspend frees the worker behind h via the host's Teleporter and returns
	// the opaque token the gateway persists. h is invalid afterward.
	Suspend(ctx context.Context, h Handle) (SuspendToken, error)
	// Resume restores from tok and returns a FRESH Handle whose Endpoint() MAY
	// differ from the pre-suspend endpoint; the gateway MUST re-read it and
	// re-route. prev is the stale handle of the suspended slot: the bridge
	// recovers the standing card/envelope from it (pure data, still valid after
	// suspend) so the restored Handle serves the same identity.
	Resume(ctx context.Context, prev Handle, tok SuspendToken) (Handle, error)
}

// Teleportable reports whether the instance behind h may be teleported. It is
// the adapter half of the §4.3 decline: false for a plain (non-Teleporter)
// host, and otherwise whatever the host's Teleporter decides for this instance
// (false for dind by default — the host enforces INV-5, S6). Part of the
// OPTIONAL TeleportBridge; defined here (not childproc.go) so the base
// adapter's SIGSTOP/SIGCONT leg stays byte-for-byte unchanged.
func (a *ChildProcessAdapter) Teleportable(h Handle) bool {
	tp, ok := AsTeleporter(a.host)
	if !ok {
		return false
	}
	ch, err := a.recover(h)
	if err != nil {
		return false
	}
	return tp.Teleportable(ch.inst)
}

// Suspend frees the worker behind h through the host's Teleporter, returning
// the opaque token the gateway persists. It fails closed (not-capable error) on
// a non-Teleporter host, so the gateway's guarded call site can only reach it
// when Teleportable already returned true.
func (a *ChildProcessAdapter) Suspend(ctx context.Context, h Handle) (SuspendToken, error) {
	tp, ok := AsTeleporter(a.host)
	if !ok {
		return SuspendToken{}, errNotTeleporter(a.runtimeType)
	}
	ch, err := a.recover(h)
	if err != nil {
		return SuspendToken{}, err
	}
	tok, err := tp.Suspend(ctx, ch.inst)
	a.sink().OnLifecycle("suspend", ch.ID(), ch.Endpoint(), err)
	if err != nil {
		return SuspendToken{}, err
	}
	return tok, nil
}

// Resume restores the snapshot behind tok onto a fresh host Instance and wraps
// it in a new Handle carrying the suspended slot's card/envelope (recovered
// from prev, whose data outlives its freed worker). The returned Handle's
// Endpoint() MAY differ — the gateway re-reads it and re-routes.
func (a *ChildProcessAdapter) Resume(ctx context.Context, prev Handle, tok SuspendToken) (Handle, error) {
	tp, ok := AsTeleporter(a.host)
	if !ok {
		return nil, errNotTeleporter(a.runtimeType)
	}
	pch, err := a.recover(prev)
	if err != nil {
		return nil, err
	}
	inst, err := tp.Resume(ctx, tok)
	if err != nil {
		a.sink().OnLifecycle("resume", pch.ID(), pch.Endpoint(), err)
		return nil, err
	}
	nh := &childHandle{inst: inst, card: pch.card, env: pch.env}
	a.sink().OnLifecycle("resume", nh.ID(), nh.Endpoint(), nil)
	return nh, nil
}

// errNotTeleporter is the fail-closed error a bridge method returns when its
// host is not a Teleporter — a gateway bug (it should have gated on
// Teleportable), surfaced loudly rather than silently mapped to a no-op.
func errNotTeleporter(runtimeType string) error {
	return &notTeleporterError{runtimeType: runtimeType}
}

type notTeleporterError struct{ runtimeType string }

func (e *notTeleporterError) Error() string {
	return "mesh: host for " + e.runtimeType + " adapter does not implement Teleporter"
}

// Compile-time assertion that the base child-process adapter provides the
// optional bridge — declining for a plain host, driving the host's Teleporter
// when present. No other seam type implements Teleporter: LocalHost and the
// kube sandbox-pod host intentionally do not (INV-4).
var _ TeleportBridge = (*ChildProcessAdapter)(nil)
