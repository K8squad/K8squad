# Getting Started Guides

Welcome to the KSquad getting started documentation. Choose your path based on your needs and preferences.

## Quick Start Options

### 🚀 **For New Users**
- **[Quickstart](quickstart.md)** - Single copy-paste path (install CRDs → control plane → apply a squad) that mirrors the `getting-started-smoke` CI lane; includes the Gateway exposure matrix (kgateway default)
- **[Quickstart Squad](../../hack/quickstart/squad.yaml)** - The fastest way to get started with one agent
- **[BMAD Squad](../getting-started-bmad.md)** - Comprehensive 13-role team with predefined workflows
- **[Console-first onboarding](#console-first-onboarding)** - Wire LLM settings and credentials in the UI before touching YAML

### 🔑 **For BYO Credentials**
- **[BYO Credentials (ChatGPT/OpenAI)](getting-started-byo-cred.md)** - Use your own API keys with Codex runtime

### 🧪 **For Different Runtimes**
- **[Supported Agent Runtimes](../supported-agents.md)** - All eight conformant runtimes: claude-code, codex, opencode, openclaw, hermes, **vibe** (Mistral), **goose** (preview), **crewai** (alpha)
- **[Codex Example](../../examples/codex/README.md)** - OpenAI's official Rust coding agent

### 🏗️ **For Team Composition**
- **[Compose an Agent](../compose-an-agent.md)** - Learn how to build custom agents

## Console-First Onboarding

The current console covers the whole first-run flow — you can be productive without writing YAML:

1. **LLM settings** — open *Settings → LLM*: per-runtime **adapter tabs** (Claude Code API-key onboarding end-to-end, Vibe full tab, Goose preview) plus provider rows including **Mistral**. The default model tier you set at install time is the last resort of resolution; every runtime can point at its own endpoint.
2. **Credentials Vault** — store BYO credentials once (save / **test** / rotate / delete). Every write, rotation, and delete emits audit spans, so credential lifecycle is observable.
3. **Board** — the work-item Kanban/list views (with sub-tickets and live run markers) are where squads coordinate; agents claim items, post progress, and raise **decision requests** that land in your inbox as DecisionCards.
4. **Runs** — dispatch work and follow the live run stream; each finished run leaves one clean summary comment ([how agents work the board](../board-working-agents.md)).
5. **Files** — the **File Explorer** browses project workspace PVCs, and Project Detail shows fleet-wide project health.

## Path Recommendations

### For AI/ML Teams
```mermaid
graph LR
    A[Install Operator] --> B[Quickstart Squad]
    B --> C[BYO Credentials]
    C --> D[Mixed Runtime Teams]
    D --> E[Custom Skills]
```

### For Development Teams
```mermaid
graph LR
    A[Install Operator] --> B[BMAD Squad]
    B --> C[Runtime Selection]
    C --> D[Skill Development]
    D --> E[Advanced Composition]
```

### For Enterprise Users
```mermaid
graph LR
    A[Install Operator] --> B[BYO Credentials Setup]
    B --> C[Security Configuration]
    C --> D[Monitoring & Cost Control]
    D --> E[Scale Your Teams]
```

## Core Concepts

### 1. Teams & Agents
- **Team**: Organizational boundary and namespace
- **Agent**: Individual AI team member with specific role
- **Role**: Defines responsibilities, behavior, and skills

### 2. Runtimes & Models
- **Runtime**: The coding-agent flavor (claude-code, codex, opencode, openclaw, hermes, vibe, goose, crewai) served through the [AgentMesh](../agent-mesh.md)
- **Model**: Specific model version, resolved through tiers with optional [mid-run fallback](../mid-run-model-fallback.md)
- **Credentials**: Authentication for AI services, held in the Credentials Vault

### 3. Skills & Capabilities
- **Skill**: Extends agent capabilities with tools
- **Toolchain**: CLI tools available to agents
- **Permissions**: RBAC for secure access

### 4. Standing Capacity
- **RolePool**: Warm standing agents per Role × runtime, scheduled by [policy](../scheduling-policy.md)

## Step-by-Step Paths

### Path 1: Quick Setup (5 minutes)
```bash
# 1. Install the CRDs first (ADR-0002 Option B: CRDs ship in the standalone k8squad-crds chart)
helm install ksquad-crds ksquad/k8squad-crds --namespace k8squad-crds --create-namespace

# 2. Create the database DSN secret (Postgres with the pgvector extension)
kubectl --namespace k8squad-system create secret generic k8squad-db \
  --from-literal=dsn='postgres://USER:PASSWORD@YOUR-POSTGRES:5432/k8squad?sslmode=disable'

# 3. Install the control plane
helm install ksquad ksquad/k8squad --namespace k8squad-system --create-namespace \
  --set controlPlane.enabled=true \
  --set controlPlane.database.existingSecret=k8squad-db \
  --set controlPlane.nats.persistence.storageClassName=STORAGE-CLASS \
  --set modelConfig.default.model=claude-sonnet-4   # REQUIRED: system default model

# 4. Apply quickstart
kubectl apply -f https://charts.k8squad.io/quickstart.yaml

# 5. Open console
kubectl port-forward -n k8squad-system svc/ksquad-console 8080:80

# 6. Create your first run!
```

### Path 2: BYO OpenAI (15 minutes)
```bash
# 1. Install the CRDs first (ADR-0002 Option B: CRDs ship in the standalone k8squad-crds chart)
helm install ksquad-crds ksquad/k8squad-crds --namespace k8squad-crds --create-namespace

# 2. Create the database DSN secret (Postgres with the pgvector extension)
kubectl --namespace k8squad-system create secret generic k8squad-db \
  --from-literal=dsn='postgres://USER:PASSWORD@YOUR-POSTGRES:5432/k8squad?sslmode=disable'

# 3. Install the control plane
helm install ksquad ksquad/k8squad --namespace k8squad-system --create-namespace \
  --set controlPlane.enabled=true \
  --set controlPlane.database.existingSecret=k8squad-db \
  --set controlPlane.nats.persistence.storageClassName=STORAGE-CLASS \
  --set modelConfig.default.model=claude-sonnet-4   # REQUIRED: system default model

# 4. Follow BYO credentials guide
# (Complete setup with your API key)

# 5. Create Codex agent
# (Custom agent with your credentials)

# 6. Start using your OpenAI account
```

### Path 3: BMAD Team (30 minutes)
```bash
# 1. Install the CRDs first (ADR-0002 Option B: CRDs ship in the standalone k8squad-crds chart)
helm install ksquad-crds ksquad/k8squad-crds --namespace k8squad-crds --create-namespace

# 2. Create the database DSN secret (Postgres with the pgvector extension)
kubectl --namespace k8squad-system create secret generic k8squad-db \
  --from-literal=dsn='postgres://USER:PASSWORD@YOUR-POSTGRES:5432/k8squad?sslmode=disable'

# 3. Install the control plane
helm install ksquad ksquad/k8squad --namespace k8squad-system --create-namespace \
  --set controlPlane.enabled=true \
  --set controlPlane.database.existingSecret=k8squad-db \
  --set controlPlane.nats.persistence.storageClassName=STORAGE-CLASS \
  --set tools.defaultCatalog.enabled=true \
  --set modelConfig.default.model=claude-sonnet-4   # REQUIRED: system default model

# 4. Apply BMAD squad
kubectl apply -f examples/bmad-team/squad.yaml

# 5. Set credentials
kubectl -n bmad-squad edit secret model-credentials

# 6. Explore team structure
# (13 specialized agents working together)
```

## ⚠️ Seed preset Roles after composing a starter squad (temporary workaround)

> **Temporary workaround — remove once operator auto-seed ships.** Tracked by
> ADR-0033 / ISI-7353 ("Seed preset Role CRs on squad namespace provisioning").
> Once the operator seeds preset Role CRs automatically during squad namespace
> provisioning, this manual step is no longer required and should be deleted from
> this guide.

When you compose a **starter squad** (for example the `minimal-trio` template
from the onboarding UI / template gallery), KSquad creates Agents whose
`spec.roleRef` points at the preset Roles `role-boss`, `role-implementer`, and
`role-manager`. On current builds **nothing seeds those `role.ksquad.io` CRs
into your team namespace** — so even though onboarding reports "done", the squad
cannot run yet: Role prompt/skill resolution fails later when an Agent starts.

**Fix:** after squad creation, apply the preset Roles into your team's home
namespace:

```bash
# Replace <team-namespace> with your team's namespace (the squad's namespace)
kubectl apply -k config/roles/ -n <team-namespace>
```

This materializes `role-boss`, `role-implementer`, `role-manager`, and
`role-architect`, plus the `role-manager-prompt` ConfigMap that the manager
Role's `promptRef` resolves against, so every starter-squad `roleRef` now
resolves and the squad can run.

**Verify** the Roles landed:

```bash
kubectl get roles.ksquad.io -n <team-namespace>
# Expect: role-architect, role-boss, role-implementer, role-manager
```

## Configuration Templates

### Basic Agent Template
```yaml
apiVersion: ksquad.io/v1alpha1
kind: Agent
metadata:
  name: my-agent
  namespace: my-team
spec:
  roleRef:
    name: my-role
  runtimeRef:
    name: my-runtime
  credentialSecretRef:
    name: my-credentials
    key: token
```

### Team Template
```yaml
apiVersion: ksquad.io/v1alpha1
kind: Team
metadata:
  name: my-team
  namespace: my-team
spec:
  namespace: my-team
  description: "My custom AI team"
```

## Common Tasks

### Daily Use
- [Creating runs](../../README.md#-quickstart)
- [Monitoring progress](../observability/distributed-tracing.md)
- [Managing credentials](../runbooks/credential-rotation.md)

### Maintenance
- [Rotating credentials](../runbooks/credential-rotation.md)
- [Updating runtimes](../supported-agents.md#runtime-updates)
- [Adding skills](../../CONTRIBUTING.md)

### Troubleshooting
- [Agent not starting?](../compose-an-agent.md#troubleshooting)
- [Network issues?](getting-started-byo-cred.md#troubleshooting)
- [Credential problems?](../runbooks/credential-rotation.md)

## Advanced Topics

Once you're comfortable with the basics, explore:

- [Mixed runtime squads](../supported-agents.md#mixed-runtime-squads)
- [How agents work the board](../board-working-agents.md)
- [AgentMesh architecture](../agent-mesh.md)
- [Distributed tracing](../observability/distributed-tracing.md)
- [Skill development](../../CONTRIBUTING.md)
- [Console overview](../../README.md)
- [API integration](../plugin-sdk-guide.md)

## Support

- **Documentation**: Comprehensive guides for all features
- **Community**: Join our [Discord server](https://discord.gg/k8squad)
- **Issues**: Report bugs on [GitHub](https://github.com/K8squad/K8squad/issues)
- **Discussions**: Share experiences in [GitHub Discussions](https://github.com/K8squad/K8squad/discussions)

## Quick Reference

| Concept | Related Guide | Level |
|---------|---------------|-------|
| **Installation** | [Quickstart](../../hack/quickstart/squad.yaml) | Beginner |
| **Console onboarding** | [Console-first onboarding](#console-first-onboarding) | Beginner |
| **BYO Credentials** | [Getting Started BYO](getting-started-byo-cred.md) | Intermediate |
| **Team Building** | [BMAD Squad](../getting-started-bmad.md) | Intermediate |
| **Agent Composition** | [Compose an Agent](../compose-an-agent.md) | Advanced |
| **Runtime Selection** | [Supported Agents](../supported-agents.md) | Beginner |

Happy building your AI teams! 🤖
