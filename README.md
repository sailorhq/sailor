<p align="center">
  <img width="180" src="./assets/sailor-avatar.png" alt="Sailor Logo" />
</p>

<h1 align="center">Sailor</h1>

<p align="center">
  <strong>Policy-guarded configuration and secret delivery for cloud-native workloads.</strong>
</p>

<p align="center">
  <a href="https://sailorhq.dev/"><img src="https://img.shields.io/badge/docs-sailorhq.dev-f5c542" alt="Docs" /></a>
  <a href="https://go.dev/"><img src="https://img.shields.io/badge/go-1.25%2B-00ADD8" alt="Go 1.25+" /></a>
  <a href="./LICENSE"><img src="https://img.shields.io/badge/license-GPL--3.0-blue" alt="License: GPL-3.0" /></a>
  <a href="https://discord.gg/mk4GUApPrb"><img src="https://img.shields.io/badge/chat-Discord-5865F2" alt="Discord" /></a>
</p>

---

**Sailor** is an open-source control and data plane for shipping application configurations and secrets across environments without rebuilding images or restarting pods.

Modern engineering teams outgrow scattered `.env` files, unvalidated ConfigMaps, and over-engineered enterprise vaults fast. Sailor gives developers and platform teams one cohesive workflow: author versioned configs and secrets, guard every change with executable JavaScript policies, fan out updates to Kubernetes or live SDK consumers, and verify which running instances have actually converged.

## ✨ Why Sailor v1?

- **Ship config changes without CI rebuilds**: Decouple runtime configuration and secret updates from container image builds. Validate, version, and activate changes in seconds.
- **Unified resource model**: Manage structured configurations (`json`, `yaml`, `toml`, or raw text) and encrypted secrets under one consistent `namespace/app/resource` hierarchy.
- **Executable policy guardrails (Gatekeeper)**: Attach versioned JavaScript validation scripts directly to any resource. Gatekeeper inspects plaintext values inside a sandboxed runtime and blocks invalid schemas, unsafe values, or missing secret keys on both forward deploys and rollbacks.
- **Zero-key-leak security model**:
  - A server-only `SAILOR_MASTER_KEY` derives isolated per-project, per-resource subkeys via HKDF-SHA256 and seals secrets with AES-256-GCM and AAD domain binding.
  - Clients connect using credential-less URIs (`sailor://host/namespace/app`) and revocable, project-scoped opaque bearer tokens (`slr_app_...`), stored only as SHA-256 digests.
  - Live RBAC enforcement (`create_encrypted`, `deploy_encrypted`, `view_encrypted`, and `allowed_apps` prefix wildcards), Argon2id password hashing, and OIDC with PKCE (`S256`).
- **Transactional plug fan-out and drift reconciliation**:
  - A three-phase publish pipeline (**Plan -> Record -> Dispatch**) dry-runs external targets before committing state, then pushes live updates to infrastructure targets such as Kubernetes ConfigMaps and Secrets via gRPC plugs.
  - Background reconciliation detects out-of-band cluster drift, while **Consumer Attestation** tracks the exact `sha256` digest each running pod is serving (`confirmed`, `stale`, or `mismatched`).
- **Immutable releases and auditable rollbacks**: Every deployment creates an immutable, diff-verified release. Rolling back appends a new auditable release pointer, re-validates against current Gatekeeper rules, and keeps an append-only audit trail.
- **Stateless server, pluggable storage**: Run multiple stateless Sailor replicas against **PostgreSQL** or **MongoDB** (replica set) with built-in `/health`, `/ready`, and Prometheus `/metrics` endpoints.
- **Built for local dev too**: Type-safe SDKs support `VOLUME` mounts, `PULL` polling, and a `DEV` mode that caches responses locally (`0600` permissions) and lets developers hand-edit local overrides with hot-reload and zero encryption keys on their laptop.

## 🏗️ Architecture

```mermaid
flowchart LR
    CLI["Sailor CLI / Console"] -->|"Auth + RBAC"| API["Sailor v1 Server"]
    API -->|"Gatekeeper JS"| GK["Policy Sandbox"]
    API -->|"HKDF + AES-256-GCM"| DB[("PostgreSQL / MongoDB")]
    API -->|"Plan & Dispatch (gRPC)"| Plug["Plugs (e.g. k8s-plug)"]
    Plug -->|"Server-Side Apply"| K8s["K8s ConfigMaps & Secrets"]
    K8s -->|"VOLUME watch"| App["App + Sailor SDK"]
    API <-->|"PULL / Attestation"| App
```

## 🚀 Quickstart

### 1. Run Sailor Server (Docker)

Generate a 32-byte master key and start the stateless v1 server against **PostgreSQL** or a **MongoDB** replica set:

```bash
export SAILOR_MASTER_KEY="$(openssl rand -base64 32)"

# Option A: Run with PostgreSQL
docker run --rm -p 7766:7766 \
  -e SAILOR_MASTER_KEY="$SAILOR_MASTER_KEY" \
  -e SAILOR_PG_DSN="postgres://sailor:sailor@host.docker.internal:5432/sailor?sslmode=disable" \
  -e SAILOR_HOST_URL="localhost:7766" \
  sailorhq/sailor:1.0.0

# Option B: Run with MongoDB (replica set)
docker run --rm -p 7766:7766 \
  -e SAILOR_MASTER_KEY="$SAILOR_MASTER_KEY" \
  -e SAILOR_MONGO_URI="mongodb://host.docker.internal:27017/?replicaSet=rs0" \
  -e SAILOR_MONGO_DB="sailor" \
  -e SAILOR_HOST_URL="localhost:7766" \
  sailorhq/sailor:1.0.0
```

On first boot against an empty database, Sailor prints a one-time generated password for `admin@super.sailor` to `stderr` (or accepts `SAILOR_V1_BOOTSTRAP_ADMIN_PASSWORD`).

To deploy on **Kubernetes**, edit `SAILOR_MASTER_KEY` and your database connection in [`kubernetes/deployment.yaml`](./kubernetes/deployment.yaml), then apply:

```bash
kubectl apply -f kubernetes/clusterRole.yaml
kubectl apply -f kubernetes/clusterRoleBinding.yaml
kubectl apply -f kubernetes/deployment.yaml
```

### 2. Create, Guard, and Deploy a Resource (CLI)

Build and install the CLI:

```bash
go build -o ~/.local/bin/sailor ./cmd/cli
```

Provision a project, attach a Gatekeeper rule, and publish your first config and secret:

```bash
# Login (supports --admin, basic auth, or --oidc browser loopback)
sailor login --admin

# Create a project and set your active CLI context
sailor admin project create --namespace payments --app checkout
sailor context use payments checkout

# Create a typed JSON config resource and an encrypted secret resource
sailor resource create config --lang json
sailor resource create secret --encrypted

# Attach a Gatekeeper policy to block bad values and surface warnings
cat << 'EOF' > rules.js
required.on('max_retries', rs.max_retries);
gatekeep.assert(rs.max_retries <= 10, 'max_retries cannot exceed 10 in production');
gatekeep.warn(rs.timeout_ms <= 2000, 'timeout_ms above 2000ms may increase tail latency');
EOF
sailor gatekeeper set config --file rules.js

# Create and activate version 1
echo '{"max_retries": 3, "timeout_ms": 1500}' > config.json
sailor deployment create config --file config.json --desc "Initial checkout config"
sailor deployment activate config --version 1

# Mint a revocable, project-scoped app token for your service
sailor admin app-token create payments checkout --note "checkout-prod"
```

### 3. Consume Live in Your Application

Set `SAILOR_URI` and `SAILOR_TOKEN` on your workload. No encryption keys are ever distributed to client containers:

```bash
export SAILOR_URI="sailor://sailor.example.com/payments/checkout?scheme=https"
export SAILOR_TOKEN="slr_app_..."
```

**Go (`github.com/sailorhq/sailor-go`)**:

```go
package main

import (
	"context"
	"fmt"

	sailor "github.com/sailorhq/sailor-go"
	"github.com/sailorhq/sailor-go/pkg/opts"
)

type CheckoutConfig struct {
	MaxRetries int `json:"max_retries"`
	TimeoutMs  int `json:"timeout_ms"`
}

func main() {
	c, err := sailor.New(opts.InitOption{
		Resources: []opts.ResourceOption{
			sailor.ConfigPullDefault[CheckoutConfig](),
		},
	})
	if err != nil {
		panic(err)
	}
	if err := c.Start(context.Background()); err != nil {
		panic(err)
	}
	defer c.Close()

	cfg, _ := sailor.Get[CheckoutConfig](c, "config")
	fmt.Println("max_retries:", cfg.MaxRetries)
}
```

**Python (`sailor-py` with Pydantic v2)**:

```python
from pydantic import BaseModel
from sailor import Consumer, InitOption, defaults


class CheckoutConfig(BaseModel):
    max_retries: int
    timeout_ms: int


init = InitOption(resources=[defaults.config_pull_default(CheckoutConfig)])

with Consumer(init) as consumer:
    cfg = consumer.get("config", CheckoutConfig)
    print("max_retries:", cfg.max_retries)
```

## 🧩 Ecosystem

| Component | Description |
| :--- | :--- |
| **Sailor Core & CLI** (this repo) | Stateless v1 HTTP control/data plane (`cmd/sailor`), CLI (`cmd/cli`), and MongoDB cutover tool (`cmd/sailor-migrate`). |
| [**sailor-go**](https://github.com/sailorhq/sailor-go) | Official Go consumer SDK (`VOLUME`, `PULL`, `DEV`, fallbacks, and consumer attestation) plus the normative [Consumer Specification](https://github.com/sailorhq/sailor-go/blob/main/specs/SAILOR_CONSUMER.md). |
| [**sailor-py**](https://github.com/sailorhq/sailor-py) | Official Python consumer SDK with first-class Pydantic v2 typing. |
| [**plug**](https://github.com/sailorhq/plug) | gRPC Plug protocol and SDK for external delivery targets (Kubernetes ConfigMaps/Secrets, S3 snapshots, and custom targets). |

## ⚙️ Server Configuration Reference

| Variable | Required | Description |
| :--- | :--- | :--- |
| `SAILOR_MASTER_KEY` | Yes (prod) | 32-byte base64 or 64-char hex root key (`openssl rand -base64 32`). Verified against `key_canary` on boot. |
| `SAILOR_PG_DSN` | Postgres | PostgreSQL connection string (`postgres://...`). Auto-selects `postgres` backend when set. |
| `SAILOR_MONGO_URI` | MongoDB | MongoDB replica-set URI (`mongodb://.../?replicaSet=...`). Auto-selects `mongo` backend when set. |
| `SAILOR_MONGO_DB` | No | MongoDB database name (default: `sailor`). |
| `SAILOR_STORE_BACKEND` | No | Explicit `postgres` or `mongo` override when needed. |
| `SAILOR_PORT` | No | Listen port (default: `:7766`). |
| `SAILOR_HOST_URL` | No | External `host[:port]` embedded into `sailor://` URIs handed to clients. |
| `SAILOR_CONSOLE_HOSTS` | No | Comma-separated CORS origin allowlist for the web console. |
| `SAILOR_V1_TLS_CERT` / `SAILOR_V1_TLS_KEY` | No | Enable native TLS 1.2+ listener when not terminating TLS at an ingress. |
| `SAILOR_V1_BOOTSTRAP_ADMIN_PASSWORD` | No | Explicit initial password (min 12 chars) for `admin@super.sailor` on an empty DB. |
| `SAILOR_V1_DISABLE_BOOTSTRAP_ADMIN` | No | Set `true` to skip seeding `admin@super.sailor`. |
| `SAILOR_LOG_FORMAT` | No | `json` (production default) or `console`. |

## 🤝 Community and Contributing

Sailor is actively evolving with feedback from platform engineers and application developers.

- Read the full documentation at [sailorhq.dev](https://sailorhq.dev/).
- Building an SDK in Rust, TypeScript, Java, or Ruby? Implement against the language-agnostic [Sailor Consumer Specification](https://github.com/sailorhq/sailor-go/blob/main/specs/SAILOR_CONSUMER.md) (`C-1` through `C-76`).
- Join our [Discord community](https://discord.gg/mk4GUApPrb) to share your use case, report issues, or contribute plugs and SDKs.

If Sailor simplifies your team's workflow, consider starring the repository and sponsoring on GitHub.

## 📄 License

Licensed under the [GNU General Public License v3.0](./LICENSE).
