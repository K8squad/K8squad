# Quickstart

A single, copy-paste path that brings up the KSquad **CRD + toolchain-catalog
layer** on a fresh cluster and applies an example squad with **no dangling
references**. Steps 1–4 below are the credit-free path the `getting-started-smoke`
CI lane runs on a throwaway cluster — they mirror
[`hack/getting-started-smoke.sh`](../../hack/getting-started-smoke.sh), so what
you copy here is what CI proves green.

> **Scope of the credit-free path.** The smoke lane installs the CRDs and the
> control-plane chart **with `controlPlane.enabled` at its `false` default** — it
> proves *install + toolchain catalog + squad apply + full reference integrity*,
> not a running control plane. Bringing up the actual operator/apiserver/console
> (and reaching the console or a Gateway) is a heavier path covered under
> [Running the control plane](#running-the-control-plane) below; that path is
> **not** exercised in the credit-free lane.

Step-to-script mapping (the doc steps are a readable grouping of the script's
stages, not a line-for-line copy):

| Doc step | `getting-started-smoke.sh` stage |
|----------|----------------------------------|
| Step 1 — install CRDs then control plane | STEP 1 |
| Step 2 — wait for CRDs Established + assert catalog | STEP 1b + STEP 2 |
| Step 3 — apply the example squad | STEP 3 |
| Step 4 — run the script for the full ref-integrity sweep | STEP 2 + STEP 4 (+ STEP 5 skip-with-reason) |

> **Run from a repo clone, at the repo root.** The quickstart installs the two
> charts from their in-tree paths (`config/helm-crds`, `config/helm`). To install
> from the published Helm repo instead, swap the chart paths for the repo refs —
> see [Getting Started Guides](./README.md).

## Prerequisites

- A reachable Kubernetes cluster (`kubectl cluster-info` succeeds).
- `kubectl`, `helm`, and `jq` on your `PATH`.
- A clone of this repository; run every command from the repo root.

## The chart pair (canonical)

KSquad ships as **two** charts, and that pair is the canonical install:

| Chart | Role |
|-------|------|
| `config/helm-crds` | The **CRDs** — installed **first** (ADR-0002 Option B). CRDs are cluster-scoped; this release owns only the CRD objects. |
| `config/helm` | The **control plane** — operator, apiserver, **console**, and the rendered default `ModelConfig`. |

- **`console` is a component of `config/helm`**, not a separate chart. Installing
  `config/helm` brings up the console.
- The third chart in the tree, `deploy/helm/ksquad`, is **not** canonical — it
  carries its own Gateway templates and is kept for legacy reasons. Use the
  `config/helm` + `config/helm-crds` pair.

## Step 1 — Install the CRDs, then the control plane

CRDs ship in the standalone `config/helm-crds` chart and are installed **before**
the control-plane chart (whose toolchain catalog creates `Toolchain` CRs that
need the CRDs already registered).

<!-- smoke-sync:begin — the commands between these markers ARE the credit-free lane
     `hack/getting-started-smoke.sh` runs; `make verify-quickstart-sync` (CI) fails if the
     chart paths, release names, namespaces, example squad, catalog flag, model or timeout
     here drift from the script's defaults (ISI-8508). Edit both together. -->

```bash
# 1a. CRDs first (ADR-0002 Option B)
helm upgrade --install k8squad-crds config/helm-crds \
  --namespace k8squad-crds --create-namespace \
  --wait --timeout 120s

# 1b. Control plane, with the default toolchain catalog enabled
helm upgrade --install k8squad config/helm \
  --namespace k8squad-system --create-namespace \
  --set tools.defaultCatalog.enabled=true \
  --set modelConfig.default.model=claude-sonnet-4 \
  --wait --timeout 120s
```

> ⚠️ **`modelConfig.default.model` is REQUIRED.** It is the floor of model-tier
> resolution and carries no default in `values.yaml`; the chart uses Helm's
> `required`, so the install **aborts** with a clear error if you omit it. Set it
> to whatever model your credentials entitle (the smoke lane uses
> `claude-sonnet-4`).

> The CRD chart gets its **own** release namespace (`k8squad-crds`), kept separate
> from the control-plane namespace (`k8squad-system`) so it never pre-creates an
> unowned control-plane namespace.

## Step 2 — Wait for the CRDs, then assert the catalog rendered

Block until the API server reports every `ksquad.io` CRD `Established` before
applying any custom resources — this avoids a race where `apply` beats CRD
registration. Like the script (STEP 1b), **fail closed if zero CRDs registered**:
a silent empty match looks like success but means chart drift.

```bash
mapfile -t CRDS < <(kubectl get crd -o name | grep 'ksquad.io$' || true)
[ "${#CRDS[@]}" -gt 0 ] || { echo "no ksquad.io CRDs registered — chart drift" >&2; exit 1; }
for crd in "${CRDS[@]}"; do
  kubectl wait --for=condition=Established --timeout=120s "$crd"
done
```

Then assert the default toolchain catalog actually rendered (script STEP 2) —
`defaultCatalog.enabled=true` must produce a non-empty catalog:

```bash
COUNT=$(kubectl -n k8squad-system get toolchains -o json | jq '.items | length')
[ "$COUNT" -gt 0 ] || { echo "empty toolchain catalog — defaultCatalog.enabled=true rendered nothing" >&2; exit 1; }
```

## Step 3 — Apply the example squad

```bash
kubectl apply -f examples/bmad-team/squad.yaml
```

<!-- smoke-sync:end -->

This is a real server-side apply, so any CR that drifts from the installed CRD
OpenAPI schema is rejected here — a documented example the API server refuses
means the quickstart is broken.

## Step 4 — Verify there are no dangling references

A clean quickstart means every cross-reference in the applied squad resolves to a
live object (Agent → `roleRef`/`runtimeRef`/`credentialSecretRef`, Role →
`promptRef`/`defaultSkills`, Skill → `requires.toolchains`, Team →
`projects`/`agents`), and every `Skill.requires.toolchains` entry resolves in the
cluster catalog. The smoke script drives these checks off the **live** cluster
objects (`kubectl -o json`), not a hardcoded inventory, and fails closed on the
first miss:

```bash
./hack/getting-started-smoke.sh
```

> Reconcile-to-Ready of the running agents is credential- and image-gated (the
> example ships `REPLACE_ME` model tokens and the operator image is not published
> to a throwaway cluster), so that final leg is a documented
> **skip-with-reason** in the script rather than a silent pass. The credit-free
> path above proves install + apply + catalog + full ref integrity.

## Running the control plane

Steps 1–4 leave `controlPlane.enabled` at its `false` default, so **no
operator/apiserver/console Deployment is rendered** — that path only proves the
CRD + catalog + ref-integrity layer. To bring up the running control plane you
must set `controlPlane.enabled=true`, and the chart then **fails closed** unless
you also supply a Postgres secret and a NATS StorageClass:

```bash
helm upgrade --install k8squad config/helm \
  --namespace k8squad-system --create-namespace \
  --set tools.defaultCatalog.enabled=true \
  --set modelConfig.default.model=claude-sonnet-4 \
  --set controlPlane.enabled=true \
  --set controlPlane.database.existingSecret=k8squad-db \
  --set controlPlane.nats.persistence.storageClassName=<your-storage-class> \
  --wait --timeout 120s
```

> ⚠️ Omitting either of the last two **aborts** the install:
> `controlPlane.database.existingSecret` (or `.dsn` for dev) is required by
> `database-secret.yaml`, and `controlPlane.nats.persistence.storageClassName` is
> required by `nats.yaml` (the JetStream PVC never relies on the cluster-default
> StorageClass). See [`config/helm/README.md`](../../config/helm/README.md) for
> seeding `k8squad-db`.

### Reaching the console

With the control plane running, the console and apiserver are `ClusterIP`
Services by default. Reach the console with a port-forward:

```bash
kubectl -n k8squad-system port-forward svc/ksquad-console 8080:80
# then open http://localhost:8080
```

> The `ksquad-console` Service only exists when `controlPlane.enabled=true`. If
> you only ran Steps 1–4 it is absent (`services "ksquad-console" not found`).

To expose KSquad through a Gateway instead, see the **Gateway exposure matrix**
below.

---

## Gateway exposure matrix (Gateway API)

Exposure is **OFF by default** (`exposure.gateway.enabled=false` → `ClusterIP`
only, no Gateway/HTTPRoute rendered). When you turn it on, the chart **references
an existing `GatewayClass` and never creates one** — you (or your platform) must
have installed a Gateway controller and its `GatewayClass` first.

### Enabling exposure

Exposure targets the console/apiserver Services, so it **requires a running
control plane** — all the `controlPlane.*` flags from
[Running the control plane](#running-the-control-plane) carry into this command.
`gateway.yaml` fails fast on five conditions: `controlPlane.enabled`, a non-empty
`gatewayClassName`, `certSecretName` when the https listener is on, non-identical
hostnames, and at least one enabled listener. With the control plane up, the
GatewayClass is the only additional required knob; omit hostnames to expose by IP:

```bash
helm upgrade --install k8squad config/helm \
  --namespace k8squad-system --create-namespace \
  --set tools.defaultCatalog.enabled=true \
  --set modelConfig.default.model=claude-sonnet-4 \
  --set controlPlane.enabled=true \
  --set controlPlane.database.existingSecret=k8squad-db \
  --set controlPlane.nats.persistence.storageClassName=<your-storage-class> \
  --set exposure.gateway.enabled=true \
  --set exposure.gateway.gatewayClassName=kgateway \
  --wait --timeout 120s
```

Check status (wait for a `PROGRAMMED` Gateway and an address from your
controller):

```bash
kubectl -n k8squad-system get gateway,httproute
GW=$(kubectl -n k8squad-system get gateway ksquad -o jsonpath='{.status.addresses[0].value}')
# Console : http://$GW/      (exposed by IP — no DNS needed)
# API(SSE): http://$GW/api   (exposed by IP under the /api prefix)
```

### Provider matrix

The board blesses **kgateway** as the documented default GatewayClass. Any
conformant Gateway API provider works — set `exposure.gateway.gatewayClassName`
to the class your controller registered:

| Provider | `gatewayClassName` | Tier | Notes |
|----------|--------------------|------|-------|
| **kgateway** | `kgateway` | **Blessed (default)** | Envoy-based; honors `timeouts.request: 0s` (see SSE note). The documented reference path. |
| Cilium | `cilium` | Expected — untested | Cluster-mesh native; verify the SSE timeout behavior per your Cilium version. |
| Envoy Gateway | `eg` (as registered) | Expected — untested | Envoy-based; honors `0s` request timeout. |
| Istio | `istio` | Expected — untested | Set the class your Istio install registered; verify SSE timeout conformance. |
| Traefik | `traefik` | Expected — untested | Verify Extended-conformance timeout support before relying on long-lived streams. |

> **No Gateway provider — including kgateway — is exercised in CI.** The chart's
> `gateway_exposure_test.go` guards are pure `helm template` renders; they never
> reach a running controller or a conformance suite. "Blessed" is a board
> decision, and "Expected — untested" means the class is standard but KSquad does
> not measure it. Confirm the exact class name with `kubectl get gatewayclass` on
> your cluster and pass that value.

### ⚠️ SSE / long-lived streams — Extended conformance, verify per class

The apiserver HTTPRoute (the live run/progress stream, ADR-013 §13) sets:

```yaml
timeouts:
  request: "0s"       # disable the route timeout — never cut a long-lived SSE stream
  backendRequest: "0s"
```

Without `0s`, Envoy's default route timeout is a **total-duration** cap (~15s)
that keep-alive comment frames do **not** reset, so a normal idle run stream
surfaces `ERR_INCOMPLETE_CHUNKED_ENCODING`.

`HTTPRoute.timeouts` is **Extended** conformance, **not Core** — kgateway and
other Envoy-based classes honor `0s`, but it is **not guaranteed across all
GatewayClasses**. **Verify per GatewayClass** that `timeouts.request: 0s` is
honored before relying on long-lived streaming through that provider.

### Host-based routing (optional)

Leave both hostnames empty to expose by IP (the console then answers at `/` for
everything, including the `/api/*` BFF the browser uses). Set
`exposure.gateway.hostnames.apiserver` to also expose the apiserver directly on
its own host (it then owns `/` there, collision-free by host):

```bash
  --set exposure.gateway.hostnames.console=ksquad.example.com \
  --set exposure.gateway.hostnames.apiserver=api.ksquad.example.com
```

To terminate TLS at the Gateway, flip `exposure.gateway.listeners.https.enabled=true`
and supply `exposure.gateway.listeners.https.certSecretName`. Set
`exposure.gateway.httpsRedirect=true` to render the edge http→https redirect.

> 🔒 **HTTP-only exposure downgrades the session cookie.** When the Gateway is
> enabled with the https listener **off**, the chart auto-emits
> `KSQUAD_SECURE_COOKIES=false` (`_helpers.tpl`), resolving
> `controlPlane.apiserver.secureCookies` to `false` so the console doesn't bounce
> every post-login navigation back to `/login`. The consequence: the opaque
> `ksquad_session` token crosses the network in cleartext with no `Secure`
> attribute. The HTTP-only form is a **lab/LAN path, not production** — prefer the
> TLS variant (`https.enabled=true` + `certSecretName`) as the primary exposure.

## Next steps

- [Getting Started Guides](./README.md) — console-first onboarding, BYO
  credentials, runtime selection.
- [BMAD Squad](../getting-started-bmad.md) — the full 13-role team.
- [Compose an Agent](../compose-an-agent.md) — build custom agents.
