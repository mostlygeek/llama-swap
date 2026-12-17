## Architecture

- Use the existing technology choices: Go, TypeScript, Svelte, etc.

## Contribution Guidelines

- Follow [CONTRIBUTING.md](CONTRIBUTING.md) before submitting an issue or pull request.
- Read the [commit and pull request format](docs/development/commit-rules.md)
  before drafting either. Use the same leaf-folder subject and body content
  for both. Finish each body with `ai: <model>` or `ai: none`.
  Wrap commit bodies at 72 columns and leave pull request descriptions unwrapped.

## Testing

- Use test naming convention like `TestProxy_<test name>`, `TestProcessGroup_<test name>`, etc.
- Read `docs/development/testing.md` before testing changes.

## Documentation

- When a change adds, removes, or changes the meaning of a configuration
  option, add or update a knowledge base guide under `docs/kb/guides/` for
  it, not just `docs/config.example.yaml` and `docs/config-schema.json`.
- Prefer extending an existing guide covering the same topic over creating a
  new file for a single setting.
- Follow the frontmatter contract and writing guidelines in `docs/kb/README.md`
  (required `title`/`summary`/`category`, `config_keys` referencing real
  schema keys, keep it short, show a working config, say what goes wrong).
- Run `make test-dev` afterward; `TestKB_FrontmatterIsValid` in
  `internal/docagent` checks the frontmatter and that `config_keys` resolve.

### Generated copies in docs/

- `docs/docs-agent-prompt.md` is a copy of the prompt in
  `ui/src/lib/prompts/docsAgent.ts`, embedded by the `docs` package for
  llama-swap and the public `docbot` package. After changing the original run
  `go generate ./docs`; `TestDocs_GeneratedFilesAreCurrent` fails until you
  do. `docs/config-schema.json` is the canonical schema: edit it in place, and
  update the `$schema` URLs in `docs/config.example.yaml` and the KB guides if
  it moves again.

### Development Rules

- Treat comments like code: their value outweighs their maintenance cost. Avoid comments that describe the code around them.
- Read `docs/development/upstream-compat.md` before adding or changing support
  for an inference server (detection, capabilities, usage extraction)
- Read `docs/development/auth-system.md` before changing request auth or
  adding an auth hook (`internal/auth`, the `auth` config key) or a grant
  check (a package's `authgrants.go`)
- Read `docs/development/performance-monitor.md` before adding or changing a
  monitor in `internal/perf/monitor`
- Read `cmd/AGENTS.md` before adding, changing or documenting a program under `cmd/` (or any
  standalone tool).
- When the user asks for a dev server, follow the instructions in `docs/development/dev-server.md` 
