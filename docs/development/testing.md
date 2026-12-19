# Testing Changes

This project has a lot of tests that can take time to run. Reduce the time humans spend waiting for tests to finish by following these guidelines:

- Use `go test -v -run <new tests>` to quickly check new tests
- Use `make test-all` before committing changes
- Compile binaries into ./build
- When synthetic metrics data is needed follow `docs/development/synthetic-data.md`.
- After changing how `internal/store/sqlite` opens or shares connections, run the 500k-row load test: `go test -tags sqlite_load -run TestStore_LoadReadsDoNotDelayWrites -v ./internal/store/sqlite/`
- Only when the user asks use `make eval-docs-agent` to score the Help page's Docs Agent against a local model after changing its system prompt, `docs/kb/` content, the MCP tool descriptions, or the docs search ranking. See `evals/docs-agent/README.md` for the tuning loop.
