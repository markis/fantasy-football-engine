# AGENTS.md

Go 1.26 daemon (module `ff-engine`). Single binary: internal cron scheduler + pipeline workers + MCP server over Streamable HTTP. Postgres (pgvector) is the only datastore.

## Commands

```bash
make setup-dev                           # install pinned tools (mise), modules and the pre-commit hook
make build                               # build
make test                                # all tests with -race (pure unit tests; no DB/services needed)
go test ./internal/pipeline -run TestX   # single test
make lint                                # all linters; golangci-lint config is very strict (make lint-fix to auto-fix)
make check-all                           # fmt + lint + test
```

Checks are defined in `.config/hk.pkl` and run by [hk](https://hk.jdx.dev); the Makefile, the pre-commit hook and CI all use it. Tool versions are pinned in `.config/mise.toml`; bump them there only (for hk, also the package version in `hk.pkl`). CI (`.github/workflows/lint.yml`) runs every step except `go-test` (golangci-lint, actionlint, editorconfig-checker). `docker.yml` gates on the `go-test` step (`go test -race`), then on main auto-tags a release from the squash-merged PR title (`feat:` → minor, `fix:`/`perf:` → patch, `!:` or a `BREAKING CHANGE:` footer → major) and builds/pushes to ghcr.io on main and `v*` tags (latest + sha on PRs too). Renovate (`.github/renovate.json5`) titles Go module and base image bumps `fix(deps):` (patch release) and Actions/mise bumps `chore(deps):` (no release). Run `make lint` before pushing — with 80+ linters enabled, `go vet` alone is not enough.

## Lint conventions that will bite you

- Errors from outside `ff-engine/internal/*` must be wrapped (`wrapcheck`); internal errors may pass through.
- JSON/YAML struct tags must be camelCase (`tagliatelle`), **except** `internal/sleeper/` (mirrors Sleeper's snake_case API).
- `//nolint` directives require a specific linter name and an explanation.
- Formatter is gofumpt + goimports with local prefix `ff-engine` (own imports grouped last).
- Line limit 140; cyclomatic complexity max 15.

## Migrations — location gotcha

Authoritative migrations are embedded in **`internal/db/migrations/`** (via `go:embed`, run by `db.Pool.RunMigrations`). The root `migrations/` directory is a stale copy — do not add new migrations there. New migration = new `NNN_name.sql` in `internal/db/migrations/`; the runner detects pre-existing databases and marks migrations applied without rerunning (in-place upgrade path).

## Architecture

- `cmd/fantasy-football-engine` — entrypoint; also has a `health` subcommand (Docker HEALTHCHECK on distroless; probes `/readyz`) and `backfill-trades` (a one-off leaguemate-trades sync over older weeks, defaulting to the whole season so far).
- `internal/scheduler` — robfig/cron; schedules use **6-field (seconds) cron** in the configured timezone (see `scheduler.jobs` in `config.example.yaml`).
- `internal/pipeline` — RSS fetch → enrich → embed → dedup (simhash) → cluster → facts → stories.
- `internal/sync` — players/rankings/leaguemates/FantasyPros syncs.
- `internal/mcp` — MCP tool server on `:3100` (compose maps host `3102`).
- `internal/llm`, `internal/embed` — Ollama Cloud + llama-server clients.
- `internal/db` — pgx pool (max 20 conns, pgvector types registered, otel tracing).

## Config & secrets

`config.yaml` is gitignored (contains secrets); copy from `config.example.yaml`. Secrets resolve in order: env var → docker secret file via `FF_SECRETS_DIR` (see `compose.yml`). Required env for local compose: `FF_PG_PASSWORD`, plus `LLM_API_KEY` or files under `./secrets/`.

## Conventions

Conventional Commits (`feat:`, `fix:`, `refactor:`, `chore:` — often scoped, e.g. `feat(telemetry):`). README.md documents the MCP tools and deployment flow; keep it updated when adding tools or jobs.
