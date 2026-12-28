# ISI-8604 — K8squad execution-memory seam over MemKeys

**Status:** implemented · **Package:** `internal/execmemory` · **Parent:** ISI-8585 (Agent Substrate × MemKeys) · **Contract:** MemKeys `ADR-0006` (ISI-8603, frozen) · **Co-owned with:** DevOps Engineer

## What this is

K8squad agent-execution memory — the checkpoints, progress, settle outcomes,
learnings and A2A exchanges an actor accumulates as it runs — now reads and
writes through **MemKeys** via the frozen execution-memory **port**, mirroring
the ContentRemixer wiring (ISI-8444). This closes the gap called out in
ISI-8604: ContentRemixer was wired; K8squad was not.

The port is the Agent Substrate's *sibling* to the Dispatcher port: a thin,
swappable seam. MemKeys is **one** backend behind it. No new MemKeys tool, no
server change — every call is one of the existing four operations with a fixed
envelope template (MemKeys retrieval contract; ADR-0006 §3).

## The port (`internal/execmemory`)

`ExecutionMemory` is the frozen interface from ADR-0006 §1 — exactly five verbs,
backend-neutral (names no MemKeys type):

| Verb | Maps to (MemKeys 4-op) | Notes |
|------|------------------------|-------|
| `Record(scope, entry)` | `store` (POST /memory/facts) | idempotent on (scope, actor, topic, eventTime) |
| `Resume(scope, actor)` | `fetch` (GET /memory/facts) | the FIRST call a relaunched actor makes; newest-first, subject-filtered |
| `Recall(query)` | `fetch` | deterministic keyed read, newest-first |
| `Search(scope, text, k)` | `search` (POST /memory/search) | OPTIONAL; `ErrUnsupported` when the semantic tier is off — never empty success |
| `Trace(start, spec)` | `traverse` (POST /memory/graph/traverse) | OPTIONAL; `ErrUnsupported` when the graph tier is off |

`MemKeys` (memkeys.go) is the implementation. A **nil `*MemKeys` is a valid
no-op**: every verb degrades to nothing / `ErrUnsupported`, so a deployment
without the MemKeys wiring (local dev, CI, a cluster before rollout) behaves
exactly as before and needs no nil-guard at the call site.

## The keyset (ADR-0006 §2, frozen)

| Substrate identity | MemKeys key | Role |
|---|---|---|
| **Session** (`Scope.Session`) | `entity.service` | the resume anchor — stable across suspend→relaunch |
| **Run** (`Scope.Run`) | `entity.run` | live-run anchor for progress/settle; never a resume key |
| **Actor** (`Entry.Actor`) | `fact.subject` = `exec:<actor>[:<topic>]` | discriminator **and** supersession grain |
| **Work item** (`Scope.WorkItem`) | `entity.project` / `issue` / `pr` | work binding |

**Load-bearing subtlety:** the logical actor lives in `fact.subject`, **never**
in `entity.agent` — the server overwrites `entity.agent` with the authenticated
principal, so a shared-principal crew would otherwise lose per-actor
discrimination (ADR-0003 §2, carried forward). The port never sets the actor on
`entity.agent`; a unit test (`TestWireBindingPerKind`) asserts this.

## Wire binding (ADR-0006 §3, frozen)

| `EntryKind` | `source.kind` | `fact.type` | anchor | survives relaunch? |
|---|---|---|---|---|
| `checkpoint` | `telemetry_learning` | `context` | `entity.service` | ✅ (read by `Resume`) |
| `learning` | `telemetry_learning` | `learning` | `entity.service`/`project` | ✅ |
| `progress` | `gateway_flush` | `context` | `entity.run` | ❌ (read by work item/run) |
| `settle` | `run_settle` | `outcome` | `entity.run` | ❌ |
| `exchange` | `a2a_exchange` | `observation` | `entity.thread` | ❌ |

Checkpoints use the fixed topic `checkpoint`, so every checkpoint an actor
writes shares the subject `exec:<actor>:checkpoint`; `Resume` recovers the right
one by **newest-first ordering** (no supersession reliance). `Resume` also
honors the legacy ADR-0003 spelling `task_state:<actor>` so pre-ADR-0006 writers
coexist with zero migration.

## Configuration (`FromEnv`)

Same env names as the ContentRemixer adapter and the k8squad-test deployment:

| Var | Meaning |
|-----|---------|
| `MEMKEYS_BASE_URL` | e.g. `http://memkeys.memkeys.svc:3000` |
| `MEMKEYS_RUN_TOKEN_SECRET` | HS256 issuer secret (k8s secret `memkeys-run-token`) |
| `MEMKEYS_COMPANY_ID` | → JWT `company_id` → MemKeys tenant floor |
| `MEMKEYS_SUBJECT` | → JWT `sub` (workload id); defaults to the harness subject |
| `MEMKEYS_PROJECT` | `entity.project` base; defaults to `k8squad` |

Absent base URL / secret / company id → `FromEnv` returns a nil (no-op) port.

## Usage — Resume first (for the actor-lifecycle wiring, ISI-8605)

```go
mem := execmemory.FromEnv(os.Getenv, "rundrive") // nil ⇒ no-op, safe to use

// On (re)launch, the FIRST memory call an actor makes:
if cp, err := mem.Resume(ctx, scope, actor); err == nil && cp != nil {
    // restore from cp.Body (the resume state the last run wrote)
}

// At a checkpoint boundary:
_, _ = mem.Record(ctx, scope, execmemory.Entry{
    Kind: execmemory.KindCheckpoint, Actor: actor, Body: resumeState,
})

// Progress / settle as the run advances (best-effort; never fail the run):
_, _ = mem.Record(ctx, scope, execmemory.Entry{
    Kind: execmemory.KindProgress, Actor: actor, Body: "scanned 40 files",
})
```

`scope` must carry a **relaunch-stable `Session`** (ADR-0006 §2, the one
assumption the conformance gate ISI-8606 validates). If the harness cannot
guarantee a stable id across suspend→relaunch, it mints and persists one
out-of-band and passes it as `Scope.Session`.

**Scope boundary:** this issue (ISI-8604) delivers the *port over the 4-op* and
wires the Resume-first entry point. Calling the port from each concrete actor
lifecycle transition is the Substrate-harness integration tracked under
**ISI-8605**; this package is the seam it programs against.

## Verification (acceptance)

Unit: `go test ./internal/execmemory/` — covers the §3 wire binding per kind,
the §2 `entity.agent` subtlety, the §5 resume protocol (newest wins + legacy
spelling + nil-when-absent), the actor-filter prefix-collision guard, and
`ErrUnsupported` fail-closed for Search/Trace.

Live round-trip against the **k8squad-test** deployment (ns `memkeys`, svc
`memkeys:3000`, secret `memkeys-run-token`), guarded by the `live` build tag:

```sh
kubectl -n memkeys port-forward svc/memkeys 3000:3000 &
MEMKEYS_BASE_URL=http://127.0.0.1:3000 \
MEMKEYS_RUN_TOKEN_SECRET="$(kubectl -n memkeys get secret memkeys-run-token \
    -o jsonpath='{.data.MEMKEYS_RUN_TOKEN_SECRET}' | base64 -d)" \
MEMKEYS_COMPANY_ID=k8squad-test \
go test -tags live -run TestLive -v ./internal/execmemory/
```

Both live tests pass: `TestLiveCheckpointRoundTrip` (Record two checkpoints →
`Resume` recovers the newest) and `TestLiveProgressRecall` (run-anchored
progress round-trips and reads back by run with the actor recovered from
`fact.subject`).

### A note on the live wire shape

The deployed MemKeys HTTP server returns a read fact as a **flat** object
(`id`, `fact_type`, `subject`, `entity_service`, … at top level — not nested
under `fact`/`entity`) and returns `body` as a **JSON-encoded string** (the
stored jsonb re-serialized). `internal/execmemory/types.go` models the flat
shape and `normalizeBody` unwraps the string one level. This is the real
server's contract as verified on k8squad-test; the nested shape some older
adapter sketches assumed is not what the deployed server emits.
