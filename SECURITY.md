# Security Model & Threat Mitigations

`mcp-omni-gateway` is designed around zero-trust boundaries between untrusted chat inputs, AI tool calls, and privileged downstream REST APIs.

## 1. Stateless MCP Identity Isolation
- The `/mcp` endpoint uses Streamable HTTP in **stateless** mode (`Stateless: true`).
- `middleware.ContextExtractor` parses and normalizes `X-Sender-Phone` per HTTP request into E.164 digits (`628...` / international digits) before attaching `security.Actor` to `context.Context`.
- No shared session or role state persists inside the MCP server instance across different callers.

## 2. Role-Based Access Control (RBAC)
- Roles (`public`, `member`, `admin`) are resolved server-side from configured phone allowlists (`RBAC_ADMIN_PHONES`, `RBAC_MEMBER_PHONES`) and never trusted from LLM tool arguments.
- Every tool execution checks `RoleGuard.Authorize(actor.Role, spec.AllowedRoles)` **before** invoking any downstream HTTP endpoint.

## 3. Mutation & Payment Protection
- **`MCP_READ_ONLY=true`**: Tools marked `write: true` or `requires_confirmation: true` are completely excluded from MCP registration.
- **SHA-256 Two-Step Confirmation**: Tools marked `requires_confirmation: true` require two calls:
  1. `confirmed=false`: Generates an action preview bound to a deterministic SHA-256 hash of `(actor_phone, tool_name, sanitized_args)` and stores a single-use cryptographic token with short TTL (`MCP_CONFIRM_TTL_SECONDS`, default `300s`).
  2. `confirmed=true`: Calls atomic `store.GetAndDelete` (Redis `GETDEL` or mutex-guarded in-memory map delete), verifies both token existence and argument digest equality, and fails immediately on mismatch or replay.
- **Explicit Idempotent Retry Policy**: Downstream retries are strictly disabled by default and enabled **only** when a tool explicitly declares `idempotent_read: true` while `write: false` and `requires_confirmation: false`. This prevents duplicate side effects on legacy APIs that use `GET` endpoints to trigger mutations or billing charges.

## 4. Outbound SSRF Protection
- `security.ValidateOutboundURL` inspects every YAML service base URL at startup and every target URL right before dispatch:
  - Enforces `http`/`https` schemes without embedded credentials.
  - Resolves hostnames and blocks loopback, link-local metadata (`169.254.169.254`), multicast, and RFC-1918/ULA private ranges.
  - Explicit local/Docker services (e.g. `demo-store`, `localhost`) must be allowlisted explicitly via `SSRF_ALLOWED_HOSTS`.

## 5. Webhook & Admin Endpoint Verification
- WhatsApp webhooks enforce HMAC-SHA256 signature verification (`X-Hub-Signature-256` for Meta Cloud, `X-OpenWA-Signature` / `X-Webhook-Signature` for OpenWA, `X-Webhook-Signature` for generic adapters) with constant-time comparison when `WA_WEBHOOK_SECRET` is configured.
- Admin RAG routes validate `X-Admin-API-Key` (or `Authorization: Bearer`) using `crypto/subtle.ConstantTimeCompare`.
- Every outbound downstream HTTP request injects audit headers (`X-Actor-Source: mcp-omni-gateway`, `X-Actor-Phone`, `X-Request-ID`).

## Reporting Vulnerabilities
Please do not open public GitHub issues for security vulnerabilities. Report issues privately to the repository maintainer with steps to reproduce and impact details.
