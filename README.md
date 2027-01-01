# AO Sphere BOS

**The Dual-First Business Operating System** — built with equal operational power for **human operators** and **autonomous AI agents**, delivered as a single compiled Go binary with an embedded SQLite WAL database and web UI.

[![License: Apache 2.0](https://img.shields.io/badge/License-Apache_2.0-blue.svg)](LICENSE)
[![Go Version](https://img.shields.io/badge/Go-1.26-00ADD8?logo=go)](go.mod)

---

## Core Capabilities

- **Dual-First Architecture** — Full browser UI CRUD alongside a native **Model Context Protocol (MCP)** server (SSE & Stdio JSON-RPC) backed by identical RBAC, idempotency, rate limits, and audit controls.
- **Core ERP & Supply Chain** — Multi-warehouse inventory, storage bins, batch/lot tracking, purchase orders, Goods Receipt Notes (GRN), and automated **3-way matching** (PO → GRN → Supplier Bill).
- **Finance, Payments & General Ledger** — Integer minor-unit double-entry ledger, Trial Balance, native zero-dependency vector PDF generation (Invoices, POs, Credit Notes), 37 Asian & global currencies (`INR` ₹ formatting included), **Stripe & Lemon Squeezy** signed webhooks, multi-jurisdiction tax engine (US Sales Tax, EU VAT w/ B2B reverse charge, GST/HST), CSV/OFX/QIF bank reconciliation, and fiscal period locking with automated Year-End Close.
- **Customer 360 & CRM** — Multi-pipeline Kanban, automated deal decay alerts, inbound lead capture webhooks with 1-click conversion, transactional email outbox, and tokenized client self-service payment portal.
- **HR & Payroll** — Employee lifecycle, shift scheduling with conflict detection, web timeclock, overtime/tax payroll computation, PDF payslips, PTO/leave routing, and role-gated HR document vault.
- **Financial Intelligence & Exports** — Live P&L, Balance Sheet, Cash Flow, AR/AP aging, inventory valuation & turnover, sales velocity, executive KPIs, and CSV/Excel/PDF exports.
- **Autonomous Agent Platform** — Signed HMAC-SHA256 outbox webhooks with retry backoff, per-key rate & execution budgets, HITL escalations, execution replay debugger, scoped context memory, and prompt-injection sanitization.
- **Enterprise Security & Compliance** — Multi-tenant org switching, RFC 6238 TOTP 2FA, OIDC/SAML SSO config, custom role builder, SHA-256 chain-hashed immutable audit vault, GDPR export/anonymization, and SOC2 access reviews.
- **Production Operations & DR** — Distroless & scratch containers, Caddy auto-TLS Compose stack, Kubernetes Helm chart, AES-256-GCM encrypted S3/R2 backups (zero external deps, AWS SigV4), Prometheus `/metrics`, `/healthz`, and `/readyz`.

---

## Quick Start

### 1. Docker Compose (Recommended — Automatic HTTPS via Caddy)

```bash
cp .env.example .env
# Edit .env with your DOMAIN, AOSPHERE_SESSION_SECRET, and optional S3 backup keys
docker compose up -d
```

### 2. Build & Run Locally (Single Binary)

Requires Go `1.26+` (pure Go SQLite via `modernc.org/sqlite`, no CGo required):

```bash
go build -o aosphere .
./aosphere -port 8080 -db data/aosphere.db -seed=true
```

Open `http://localhost:8080` for the Web UI, `/api` for REST, `/api/events` for SSE, and `/mcp/messages` for MCP JSON-RPC.

### 3. Run as an MCP Server (Stdio)

```bash
./aosphere -mcp-stdio=true -db data/aosphere.db
```

### 4. Cross-Compile Release Binaries

```bash
./scripts/build_all.sh 1.0.0 dist     # Linux / macOS / CI
.\scripts\build_all.ps1 -Version 1.0.0 # Windows PowerShell
```

---

## Deployment Options

| Target | Manifest / Guide |
| :--- | :--- |
| **Docker Compose + Caddy** | [`docker-compose.yml`](docker-compose.yml), [`deploy/Caddyfile`](deploy/Caddyfile) |
| **Distroless / Scratch Image** | [`Dockerfile`](Dockerfile), [`Dockerfile.scratch`](Dockerfile.scratch) |
| **Kubernetes (Helm)** | [`deploy/helm/aosphere/`](deploy/helm/aosphere/) |
| **Railway** | [`railway.json`](railway.json) |
| **Fly.io** | [`fly.toml`](fly.toml) |
| **Render** | [`render.yaml`](render.yaml) |
| **Hetzner VPS** | [`deploy/hetzner/cloud-init.yaml`](deploy/hetzner/cloud-init.yaml), [`deploy/hetzner/setup.sh`](deploy/hetzner/setup.sh) |

---

## Documentation

- [Master Roadmap & Specification](ROADMAP.md)
- [Operational Runbooks & Disaster Recovery](docs/RUNBOOKS.md)
- [Disaster Recovery Guide](docs/disaster-recovery.md)
- [Threat Model](docs/threat-model.md)
- [Governance](docs/governance.md) & [Legal](docs/legal.md)
- [Prometheus Alert Rules](deploy/alerts.yaml)

---

## Testing & Verification

```bash
go vet ./...
go test -v -race ./...
go test -v ./test/smoke/...
```

CI runs automatically on every push to `main` via [`.github/workflows/ci.yml`](.github/workflows/ci.yml). Tagging `v*` triggers multi-platform binary releases and multi-arch container publishing via [`.github/workflows/release.yml`](.github/workflows/release.yml).

---

## License

Licensed under the **Apache License, Version 2.0**. See [LICENSE](LICENSE) for full terms.
