# AGENTS.md

Go 1.27 daemon (module `ff-engine`). Single binary: internal cron scheduler + pipeline workers + MCP server over Streamable HTTP. Postgres (pgvector) is the only datastore.

## Commands

```bash
make setup-dev                           # install pinned tools (mise), modules and the pre-commit hook
make build                               # build
make test                                # all tests with -race; those that need Postgres are skipped
make test-integration                    # all tests, with a throwaway pgvector container (needs Docker)
go test ./internal/pipeline -run TestX   # single test
make lint                                # all linters; golangci-lint config is very strict (make lint-fix to auto-fix)
make check-all                           # fmt + lint + test
```

Checks are defined in `.config/hk.pkl` and run by [hk](https://hk.jdx.dev); the Makefile, the pre-commit hook and CI all use it. Tool versions are pinned in `.config/mise.toml`; bump them there only (for hk, also the package version in `hk.pkl`). CI (`.github/workflows/check.yml`, via the shared markis/.github hk-check workflow) runs every step except `go-test` (golangci-lint, actionlint, editorconfig-checker). `docker.yml` gates on the `go-test` step (`go test -race`) with a Postgres service, so the integration tests run there, then on main auto-tags a release from the messages of all commits that no `v*` tag contains yet, leaving out those reverted in the meantime; the highest bump wins (`feat:` → minor, `fix:`/`perf:` → patch, `!:` or a `BREAKING CHANGE:` footer → major) and builds/pushes to ghcr.io on main and `v*` tags (PRs only build). Renovate (`.github/renovate.json5`) titles Go module and base image bumps `fix(deps):` (patch release) and Actions/mise bumps `chore(deps):` (no release). Run `make lint` before pushing — with 80+ linters enabled, `go vet` alone is not enough.

## Lint conventions that will bite you

- Errors from outside `ff-engine/internal/*` must be wrapped (`wrapcheck`); internal errors may pass through.
- JSON/YAML struct tags must be camelCase (`tagliatelle`), **except** `internal/sleeper/` (mirrors Sleeper's snake_case API) and `internal/mcp/` (tool arguments are snake_case).
- `//nolint` directives require a specific linter name and an explanation.
- Formatter is gofumpt + goimports with local prefix `ff-engine` (own imports grouped last).
- Line limit 140, except for the `jsonschema` tags that describe tool arguments; cyclomatic complexity max 15.

## Integration tests

Tests named `TestIntegration_*` run SQL on a real Postgres. They get a database of their own from `internal/dbtest` (`dbtest.Migrated(t)`, or `dbtest.Empty(t)` without tables). Without `FF_TEST_DATABASE_URL` it skips them, or fails them if `CI` is set. Test what a query selects or stores there; the fake databases in the unit tests don't interpret SQL. Never point the variable at a server with real data.

## Migrations

Migrations are embedded in **`internal/db/migrations/`** (via `go:embed`, run by `db.Pool.RunMigrations`). New migration = new `NNN_name.sql` in `internal/db/migrations/`; the runner acquires a Postgres advisory lock, wraps each migration and its `schema_migrations` insert in a transaction, and detects already-present pre-tracking migrations per schema object on in-place upgrades.

## Architecture

- `cmd/fantasy-football-engine` — entrypoint; also has a `health` subcommand (Docker HEALTHCHECK on distroless; probes `/readyz`) and `backfill-trades` (a one-off leaguemate-trades sync over older weeks, defaulting to the whole season so far).
- `internal/scheduler` — robfig/cron; schedules use **6-field (seconds) cron** in the configured timezone (see `scheduler.jobs` in `config.example.yaml`).
- `internal/pipeline` — RSS fetch → enrich → embed → dedup (simhash) → cluster → facts → stories.
- `internal/sync` — players/rankings/leaguemates/FantasyPros syncs.
- `internal/fantasypros` — the FantasyPros API call shared by the news pipeline and the syncs.
- `internal/googleauth` — asks Google whether an access token belongs to an allowed account, and caches the answers.
- `internal/httpserver` — the HTTP server on `:3100` (compose maps host `3102`): `/mcp`, the sign-in discovery document, the health endpoints and the shutdown.
- `internal/mcp` — the MCP tools and the handler for `/mcp`. `transport.go` checks the HTTP requests, `protocol.go` connects the tools to the MCP Go SDK, `arguments.go` checks the arguments of a call and gives them to the tool as a struct, and each `tools_*.go` registers the tools of one domain.
- `internal/llm`, `internal/embed` — AgentGateway + llama-server clients.
- `internal/db` — pgx pool (max 20 conns, pgvector types registered, otel tracing).

## Config & secrets

`config.yaml` is gitignored (contains secrets); copy from `config.example.yaml`. Secrets are files under `FF_SECRETS_DIR` (see `compose.yml`), named by the `apiKeySecret`/`tokenSecret` options. The LLM key resolves in order: `llm.apiKey` → `LLM_API_KEY` env var → file; the Sleeper token: `sleeper.token` → file; the FantasyPros key only from its file. The database password comes from `${FF_PG_PASSWORD}` in `database.dsn`. Local compose needs `FF_PG_PASSWORD` (and `SLEEPER_USER_ID` if `sleeper.userId` is not set in `config.yaml`) in `.env`, and `./secrets/llm-api-key` and `./secrets/fantasypros-api` to exist (they can be empty).

The Sleeper account and leagues come from `sleeper.userId` (required, or `SLEEPER_USER_ID` env var; supports `${VAR}` expansion) and `sleeper.leagues` (empty by default). Read them from the config instead of adding ids to the code.

## Conventions

Conventional Commits (`feat:`, `fix:`, `refactor:`, `chore:` — often scoped, e.g. `feat(telemetry):`). README.md documents the MCP tools and deployment flow; keep it updated when adding tools (a test checks the list) or jobs.
