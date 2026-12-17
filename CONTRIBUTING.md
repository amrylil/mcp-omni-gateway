# Contributing to `mcp-omni-gateway`

Thank you for your interest in improving `mcp-omni-gateway`!

## Architectural Guidelines
Please preserve the directional package boundaries:
- `internal/security`, `internal/tools`, `internal/mcp`, and `internal/db` **must not** import `internal/llm`, `internal/rag`, `internal/agent`, `internal/session`, or `internal/channel`.
- Keep channel protocol adapters (`internal/channel`) free of domain-specific tool logic.
- All dynamic tools belong in YAML configuration (`config/tools.yaml`), never hardcoded as proprietary business clients inside Go packages.

## Local Development Workflow
1. Fork the repository and create a topic branch (`feat/...` or `fix/...`).
2. Write unit tests alongside new functionality (`*_test.go`).
3. Run the verification suite before opening a PR:
   ```bash
   make check
   ```
4. Ensure `docker compose config --quiet` passes if you modified `docker-compose.yml` or `Dockerfile`.

## Pull Request Checklist
- [ ] `go vet ./...` passes cleanly.
- [ ] `go test -count=1 -race ./...` passes with zero failures.
- [ ] Documentation (`README.md` / `.env.example` / `SECURITY.md`) reflects any new configuration or behavior.
- [ ] Commits are focused and use clear imperative messages.
