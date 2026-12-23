# EgressPolicy enforcement path & spec-only CRD semantics

> **TL;DR** — `EgressPolicy` is **declarative; it is never reconciled on its own.**
> There is **no `EgressPolicy` controller by design.** Enforcement is the sum of three
> other mechanisms that *read* the policy: **Team → NetworkPolicy generation**,
> **proxy routing** (`Project.spec.egressPolicyRef` → `EgressPolicy.spec.proxy`), and the
> **run-time egress guard**. Create an `EgressPolicy`, reference it from a `Project` (or
> `MCPServer`), and those three paths turn the declaration into actual network
> enforcement.

This page is part of the [CRD reference](./README.md). For how to *author* an
`EgressPolicy` (field-by-field, worked examples, the model-provider allowlist
shape), see [Egress Configuration](../egress-configuration.md); this page explains
*how the declaration is enforced* and why no reconciler watches the kind.

---

## Why there is no EgressPolicy controller

K8squad's reconciled CRDs each register a primary object with controller-runtime
(`For(&…)`): `Run`, `Team`, `Project`, `MCPServer`, and `OTelConfig`. `EgressPolicy`
is **not** among them — no manager calls `For(&EgressPolicy{})`, so nothing watches
the kind, writes its `status`, or acts on a create/update in isolation.

This is intentional. An `EgressPolicy` on its own describes *nothing to do*: it is a
destination allowlist (CIDR rules, an optional proxy, optional namespace selectors).
It only becomes meaningful **in the context of a squad that references it** — which
squad's pods, in which namespace, dialing which way. A dedicated controller would
have no squad context and so no NetworkPolicy to generate and no proxy to route to.
Instead, the controllers that *do* have that context dereference the policy when they
reconcile their own objects.

> **Enforcement = Team → NetworkPolicy + proxy routing + run-time egress guard.**
> The `EgressPolicy` is the shared declaration all three read; it is not itself an
> actor.

---

## The enforcement path

```
                         ┌───────────────────────┐
                         │     EgressPolicy       │  declarative, no controller
                         │  spec.allow[] (CIDR)   │
                         │  spec.proxy (optional) │
                         └───────────┬───────────┘
                                     │ referenced by
             ┌───────────────────────┼───────────────────────────┐
             │                       │                            │
   Project.spec.egressPolicyRef   MCPServer.spec.egressRef   (namespace scope)
             │                       │                            │
             ▼                       ▼                            ▼
   ┌───────────────────┐   ┌────────────────────┐   ┌──────────────────────────┐
   │ Team controller   │   │ MCPServer          │   │ run-time egress guard     │
   │ → NetworkPolicy    │   │ controller         │   │ (dial-seam allowlist)     │
   │ + proxy routing    │   │ admission gate     │   │                           │
   └───────────────────┘   └────────────────────┘   └──────────────────────────┘
             │                       │                            │
             ▼                       ▼                            ▼
     CNI enforces egress      Run admission       resolved host ∈ declared CIDRs?
     on the squad's pods      blocked while False  (fail closed if not)
```

### 1. Team → NetworkPolicy generation

The `networkpolicy.Manager` generates the squad's NetworkPolicies from the Team and
its referenced projects. The default-deny baseline (`ksquad-default-deny`) blocks all
egress; the Team egress policy is layered on top.

- `createTeamEgressPolicy` — `pkg/networkpolicy/manager.go:363` (called from
  `manager.go:135`) — builds the `NetworkPolicy` that selects the team's pods and
  opens the allowed destinations. The `NetworkPolicy` carries an owner reference to the
  `Team`, so it is garbage-collected when the Team is deleted.
- The CNI (any NetworkPolicy-enforcing CNI) is what actually drops or permits packets.
  K8squad writes the intent; the CNI is the enforcement point.

### 2. Proxy routing (`Project.spec.egressPolicyRef` → `EgressPolicy.spec.proxy`)

When a squad's egress rides a proxy rather than a flat CIDR allowlist, the Team
controller resolves the proxy targets so the generated NetworkPolicy opens a path to
the proxy (ISI-5473):

- `egressProxyTargets` — `pkg/controller/team/controller.go:1229` — walks each
  `Team.spec.projects` ref → loads the `Project` → reads `Project.spec.egressPolicyRef`
  → loads the referenced `EgressPolicy` → reads `EgressPolicy.spec.proxy`.
- A `Project` that is missing, carries no `egressPolicyRef`, references an unresolvable
  `EgressPolicy`, or whose policy has no `spec.proxy` contributes **no** proxy target
  (direct-allowlist policies are handled by the CIDR path, not here).
- A proxy whose address is a DNS name rather than an IP/CIDR is skipped with a logged
  reason — a `NetworkPolicy` peer cannot match a hostname.

### 3. MCPServer egress resolution (`MCPServer.spec.egressRef`)

`MCPServer` is reconciled, and its controller treats the `EgressPolicy` reference as an
**admission gate** rather than a generator:

- `evaluateEgress` — `pkg/controller/mcpserver/controller.go:339` — resolves
  `MCPServer.spec.egressRef` against `EgressPolicy` objects.
  - **Absent ref** → allowed; the MCP rides the sandbox's own egress baseline (R1).
  - **Dangling ref** (policy does not exist) → `False`; Run admission blocks while the
    condition is `False` (ADR-045 matrix). This fails closed: a typo'd reference does
    not silently grant egress.

### 4. Run-time egress guard (dial-seam allowlist)

The run-time guard applies the *same declared allowlist* at a dial seam so a component
with high-trust egress can never reach past what a squad's Runs could reach.

- `pkg/probeegress/guard.go` — the `Guard.allowlist` path (`guard.go:248` area) gathers
  the squad's declared egress: every `EgressPolicy` in the namespace **plus** every
  `EgressPolicy` a `Project` in the namespace references via `spec.egressPolicyRef`.
  CIDR rules flatten into match rules; proxy- and namespaceSelector-shaped policies are
  remembered so a denial can name why they are not directly probeable.
- **Applied at:** `internal/apiserver/credentialtest.go` (the E3-S2
  `POST /api/credentials/{name}/test` connection probe, ISI-3891). Before dialing a BYO
  `endpointURL`, the apiserver requires every resolved address and the URL's port to
  fall inside that declared allowlist, and hard-blocks loopback / link-local (including
  `169.254.169.254`) / unspecified / multicast regardless of the allowlist. The
  invariant is **"test-connection only reaches what a Run could reach."**

> **Doc-accuracy note (ISI-8506):** the ISI-8503 plan referenced this guard as
> `rundrive/egress_guard.go`. That file does not exist in the tree. The run-time
> allowlist guard is `pkg/probeegress` and is applied in
> `internal/apiserver/credentialtest.go`. The guard enforces the credential
> test-connection dial seam; enforcement on the *sandbox pods themselves* is the
> NetworkPolicy path (§1–2) enforced by the CNI, not a per-dial guard.

For the full probe behaviour (what squads observe, the model-provider `EgressPolicy`
shape, and the apiserver's own chart egress carve-out), see
[Egress Configuration → Credential test-connection probe egress](../egress-configuration.md#credential-test-connection-probe-egress-isi-3891).

---

## Spec-only CRDs: read, not reconciled

`EgressPolicy` is one of several K8squad CRDs that have **no dedicated controller**.
They are first-class CRDs — you create, version, and `kubectl get` them — but they are
**dereferenced by other controllers at reconcile time**, never reconciled on their own.
Nothing watches them, and (with the exceptions noted) nothing writes their `status`.

| Spec-only kind | Who dereferences it |
|----------------|---------------------|
| `Agent`        | Team / Run assembly reads the agent definition |
| `AgentRuntime` | resolved when building an agent's runtime |
| `Role`         | read when composing an agent's capabilities |
| `Skill`        | dereferenced into an agent's toolset |
| `Toolchain`    | read when provisioning an agent's tools |
| `ModelConfig`  | read for model selection (see singleton note below) |
| `RolePool`     | read when expanding roles for a squad |
| `EgressPolicy` | Team→NetworkPolicy, proxy routing, run-time guard (this page) |

> **Why spec-only is the right shape here.** Each of these is a *reusable declaration*
> dereferenced in the context of a squad, Run, or agent. The referencing controller has
> the context (namespace, squad, Run) the standalone object lacks, so enforcement and
> validation live on the referencing path (e.g. a dangling `MCPServer.spec.egressRef`
> blocks Run admission — §3). Reconciling the declaration in isolation would have
> nothing to act on.

### ModelConfig is also a chart-rendered singleton

`ModelConfig` is spec-only **and** special: the Helm chart renders exactly one,
named `default`, from `config/helm/templates/modelconfig.yaml`. There is no reconciler;
the singleton is the install-time system default.

- `modelConfig.default.model` is **required** — it carries no default in `values.yaml`,
  and the chart's `required` guard **aborts `helm install` / `helm upgrade`** if it is
  unset (`config/helm/templates/modelconfig.yaml:31`). The default tier has nothing
  below it to fall through to, so the install refuses to proceed without a system
  default model.

See the per-kind [ModelConfig](./modelconfig.md) page for the field reference.

---

## Cross-references

- [Egress Configuration](../egress-configuration.md) — authoring `EgressPolicy`, the
  default-deny baseline, the model-provider allowlist shape, troubleshooting.
- [EgressPolicy](./egresspolicy.md) — per-kind field reference.
- [ModelConfig](./modelconfig.md) — per-kind field reference + chart singleton.
- [CRD reference index](./README.md) — all kinds, reconciled vs spec-only.
