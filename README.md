<div align="center">

# `mcp-omni-gateway`

**Production-grade, YAML-driven Model Context Protocol (MCP) Gateway, Omnichannel AI Agent Orchestrator, and PostgreSQL `pgvector` Hybrid RAG Engine in Go.**

[![Go Version](https://img.shields.io/badge/Go-1.24-00ADD8?style=flat-square&logo=go)](https://go.dev/)
[![MCP SDK](https://img.shields.io/badge/MCP-Streamable_HTTP-6E56CF?style=flat-square)](https://modelcontextprotocol.io/)
[![pgvector](https://img.shields.io/badge/PostgreSQL-pgvector_HNSW-336791?style=flat-square&logo=postgresql)](https://github.com/pgvector/pgvector)
[![License: MIT](https://img.shields.io/badge/License-MIT-green.svg?style=flat-square)](LICENSE)

Turn any existing REST API into guarded, role-scoped **MCP tools** with zero Go code changes — orchestrated across **Web Chat (SSE)**, **WhatsApp**, and external **MCP clients** with pluggable LLMs and hybrid vector search.

</div>

---

## Why `mcp-omni-gateway`?

Most AI agent prototypes wire LLM prompts directly to raw backend APIs—exposing destructive endpoints, skipping audit trails, and locking you to one LLM vendor or chat platform.

`mcp-omni-gateway` acts as a unified, zero-trust gateway between **AI channels** and **your REST microservices**:

1. **Declarative YAML Tool Engine (`config/tools.yaml`)**: Define upstream services, path/query/body parameter bindings, RBAC role allowlists, and response formatting in YAML—no custom Go clients needed.
2. **Stateless Streamable HTTP MCP Server (`/mcp`)**: Per-request identity extraction (`X-Sender-Phone` -> E.164 normalization -> role resolution) prevents session/identity leakage across concurrent users.
3. **Defense-in-Depth Mutation Guardrails**:
   - `MCP_READ_ONLY=true` completely omits write/payment tools from MCP registration.
   - `requires_confirmation: true` enforces single-use **SHA-256 two-step confirmation tokens** (`GetAndDelete` semantics, 5-minute default TTL).
   - **Explicit `IdempotentRead` retries**: Retries only happen when explicitly allowed—preventing accidental duplicate charges even on mutation `GET` endpoints.
   - **Outbound SSRF Policy**: Blocks loopback, link-local metadata (`169.254.169.254`), and private RFC-1918 CIDRs unless explicitly allowlisted via `SSRF_ALLOWED_HOSTS`.
4. **Zero-Hop In-Process Agent Orchestrator**: Connects any LLM (`openai_compat`, `gemini`, `anthropic`, with automatic fallback) to `/mcp` tools in-process through the exact same RBAC and confirmation pipeline.
5. **Hybrid Knowledge-Base RAG (`pgvector` + PostgreSQL FTS)**: Combines HNSW cosine similarity with `tsvector` full-text ranking, task-aware Gemini/OpenAI/Ollama embeddings, and optional PDF/image OCR ingestion.
6. **Omnichannel Delivery + Automatic QR Image Generation**: Supports **Web SSE**, **Web JSON**, **OpenWA**, **Meta WhatsApp Cloud API**, **WAHA**, and **generic webhooks**, plus human-handover state management and automatic 512x512 QR PNG rendering when tools emit `qr_payload_field`.

---

## Architecture

```mermaid
flowchart LR
    subgraph Channels
        MCP[External MCP Client<br/>Claude / Cursor / OpenCode]
        WEB[Web App<br/>SSE Stream & JSON]
        WA[WhatsApp<br/>OpenWA / Meta Cloud / WAHA]
    end

    subgraph Gateway["mcp-omni-gateway (Go Modular Hexagonal)"]
        MW[Auth + Rate Limit +<br/>ContextExtractor]
        MCPSRV[Stateless MCP Server<br/>RoleGuard + Two-Step Confirm]
        ORCH[AI Orchestrator<br/>Pluggable LLM + Fallback]
        QR[Auto QR PNG Generator]
        ENGINE[Dynamic HTTP Tool Engine<br/>SSRF Guard + Explicit Retry]
        RAG[Hybrid RAG Engine<br/>pgvector HNSW + FTS + OCR]
    end

    subgraph Infra & Upstreams
        YAML[(config/tools.yaml<br/>config/agent.yaml)]
        APIS[Any REST API<br/>e.g. demo-store :8090]
        PG[(PostgreSQL + pgvector)]
        KV[(Redis / Memory TTL)]
    end

    MCP -->|POST /mcp| MW --> MCPSRV
    WEB -->|POST /api/v1/chat/stream| MW --> ORCH
    WA -->|POST /webhook/whatsapp| ORCH
    ORCH -->|In-Process MCP| MCPSRV
    ORCH --> RAG --> PG
    ORCH --> QR --> WA
    ORCH --> KV
    MCPSRV --> KV
    MCPSRV --> ENGINE -->|X-Actor-Phone + X-Request-ID| APIS
    YAML -.-> ENGINE
    YAML -.-> ORCH
```

---

## Quick Start (Plug-and-Play Demo)

The repository ships with a self-contained **`demo-store`** microservice (`examples/demo-store`) pre-configured in `config/tools.yaml` and `config/agent.yaml`—complete with product search, order tracking, instant QR payment generation (`qr_payload_field`), and confirmation-gated refunds.

### 1. Configure Environment

```bash
git clone https://github.com/amrylil/mcp-omni-gateway.git
cd mcp-omni-gateway
cp .env.example .env
```

Set at minimum your LLM credentials in `.env`:

```env
LLM_PROVIDER=openai_compat
LLM_BASE_URL=https://api.openai.com/v1
LLM_API_KEY=sk-...
LLM_MODEL=gpt-4o-mini

# Optional: enable Gemini embeddings for pgvector RAG
EMBEDDING_PROVIDER=gemini
EMBEDDING_API_KEY=AIza...
EMBEDDING_MODEL=gemini-embedding-001
```

### 2. Start Gateway + PostgreSQL `pgvector` + Redis + Demo Store

```bash
docker compose --profile demo up -d --build
```

Verify readiness:

```bash
curl -s http://localhost:8080/readyz | jq
```

### 3. Try Web Chat (SSE / JSON)

```bash
# Non-streaming JSON turn: check sample order ORD-1001
curl -s -X POST http://localhost:8080/api/v1/chat \
  -H "Content-Type: application/json" \
  -d '{
    "session_id": "demo-user-1",
    "phone": "628120000001",
    "message": "Check order ORD-1001 for me"
  }' | jq

# Streaming SSE turn: generate payment QR for unpaid order ORD-1002
curl -N -X POST http://localhost:8080/api/v1/chat/stream \
  -H "Content-Type: application/json" \
  -d '{
    "session_id": "demo-user-1",
    "phone": "628120000001",
    "message": "Create a payment QR code for ORD-1002"
  }'
```

### 4. Connect an External MCP Client (`POST /mcp`)

```json
{
  "mcpServers": {
    "omni-gateway": {
      "type": "http",
      "url": "http://localhost:8080/mcp",
      "headers": {
        "Authorization": "Bearer change-me-strong-gateway-token",
        "X-Sender-Phone": "628110000001"
      }
    }
  }
}
```

### 5. Ingest Knowledge-Base Docs & Query Hybrid RAG

```bash
curl -X POST http://localhost:8080/api/v1/admin/rag/upload \
  -H "X-Admin-API-Key: change-me-admin-rag-key" \
  -F "doc_id=store-policy-v1" \
  -F "title=OmniStore Policy & FAQ" \
  -F "category=policy" \
  -F "year=2026" \
  -F "file=@examples/demo-store/docs/store-policy.md"
```

---

## Defining Custom Tools (`config/tools.yaml`)

Add new API integrations purely in YAML without modifying Go code:

```yaml
services:
  billing_api:
    base_url: "${BILLING_API_URL:-https://api.example.com}"
    timeout_seconds: 15
    headers:
      X-API-Key: "${BILLING_API_KEY}"

tools:
  - name: create_payment_qr
    description: "Generate a payment QR payload for an open invoice."
    service: billing_api
    method: POST
    path: /v1/invoices/{invoice_id}/qr
    write: true
    requires_confirmation: true
    allowed_roles: ["member", "admin"]
    progress_message: "Generating your payment QR code..."
    qr_payload_field: "data.qr_string"
    parameters:
      invoice_id:
        type: string
        description: "Target invoice identifier"
        required: true
        location: path
```

- `${VAR:-default}` expands automatically from environment variables at startup.
- `allowed_roles` restricts access across `public`, `member`, and `admin` (resolved from `RBAC_MEMBER_PHONES` / `RBAC_ADMIN_PHONES`).
- `requires_confirmation: true` injects `confirmed` and `confirmation_token` automatically into the MCP JSON schema and enforces two-step verification.
- `qr_payload_field` extracts dot-separated JSON paths (e.g., `data.qr_string`) and generates an automatic 512x512 QR PNG image on supported channels.

---

## HTTP Endpoints

| Endpoint | Method | Auth | Purpose |
| --- | --- | --- | --- |
| `/healthz` | `GET` | Public | Liveness probe (`service_mode`, `read_only`, `tools_loaded`) |
| `/readyz` | `GET` | Public | Readiness probe (`database`, `llm`, `rag`, `ocr`) |
| `/mcp` | `POST` | `MCP_GATEWAY_TOKEN` + `X-Sender-Phone` | Stateless Streamable HTTP MCP endpoint |
| `/api/v1/chat/stream` | `POST` | Optional `WEB_AUTH_TOKEN` | Server-Sent Events (SSE) agent chat stream |
| `/api/v1/chat` | `POST` | Optional `WEB_AUTH_TOKEN` | Synchronous JSON agent chat reply |
| `/webhook/whatsapp` | `GET`, `POST` | `WA_VERIFY_TOKEN` / HMAC-SHA256 | Omnichannel WhatsApp webhook (OpenWA, Meta Cloud, WAHA, generic) |
| `/api/v1/admin/rag/documents` | `GET`, `POST` | `X-Admin-API-Key` | List or ingest raw text/markdown knowledge-base docs |
| `/api/v1/admin/rag/upload` | `POST` | `X-Admin-API-Key` | Multipart upload (`.md`, `.txt`, plus `.pdf`/images with OCR) |
| `/api/v1/admin/rag/documents/{docID}` | `PATCH`, `DELETE` | `X-Admin-API-Key` | Toggle active state or delete indexed document |

---

## WhatsApp Channel & Human Handover

Switch providers seamlessly via `WA_PROVIDER`:

- **`openwa`** (`docker compose --profile openwa up -d`) — Self-hosted gateway for dev/staging, HMAC verified (`X-OpenWA-Signature` / `X-Webhook-Signature`).
- **`meta_cloud`** — Official WhatsApp Cloud API (`X-Hub-Signature-256` verification + Meta Graph `/messages` and `/media` upload). Zero business-logic changes required when moving to production.
- **`waha`** / **`generic`** — Flexible webhook & outbound adapter.

Built-in WhatsApp human handover commands (issued by `RBAC_ADMIN_PHONES`):
- `/takeover <customer_phone>` — Pauses AI replies for that user so a live admin can chat directly.
- `/release <customer_phone>` — Hands the conversation back to the AI orchestrator.
- `/status <customer_phone>` — Checks handover state and remaining TTL.

---

## Deployment Modes & Development

Split `/mcp` and the AI orchestrator into independent horizontal tiers from the same binary via `SERVICE_MODE`:
- `all` (default) — Runs MCP Server, Web SSE/JSON, WhatsApp Webhook, Orchestrator, and Admin RAG API.
- `mcp` — Serves `/mcp` + `/healthz` + `/readyz` only.
- `orchestrator` — Serves Web SSE/JSON, WhatsApp Webhook, and Admin RAG API.

```bash
make test     # Run go test -count=1 -race ./...
make build    # Build ./bin/mcp-omni-gateway and ./bin/demo-store
make check    # Run tidy, vet, race tests, and builds
```

---

## License

Released under the [MIT License](LICENSE).
