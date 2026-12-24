# fantasy-football-engine

A standalone Go daemon that runs the fantasy football intelligence pipeline
and exposes it as an MCP server.

## Overview

- **Standalone daemon** — no dependency on zeroclaw's scheduler or skill system
- **Internal cron scheduler** — runs 17 pipeline and sync jobs autonomously
- **MCP server** — exposes ~15 query/interaction tools over Streamable HTTP
- **Single binary** — no self-heal scripts

## Architecture

```
fantasy-football-engine (Go daemon)
 ├── internal cron scheduler (17 jobs)
 ├── pipeline workers (RSS, enrich, embed, dedup, cluster, facts, stories)
 ├── sync workers (players, rankings, fantasycalc, leaguemates, FP)
 ├── MCP server (Streamable HTTP, :3100)
 ├── Postgres (ff-pg, pgvector)
 └── HTTP clients: RSS, Sleeper API, Ollama Cloud, llama-server
```

## Quick start

1. Copy `config.example.yaml` to `config.yaml` and adjust. `compose.yml` starts
   only Postgres and the daemon, so point `llm.url` and `embeddings.url` at
   servers the container can reach. Containers on an existing `homelab-shared`
   network resolve by name once you uncomment `external: true` in `compose.yml`
2. Put `FF_PG_PASSWORD=<password>` in `.env`, and create `./secrets/llm-api-key`
   and `./secrets/fantasypros-api`
3. `docker compose up -d`
4. Connect an MCP client to `http://localhost:3102/mcp`

About step 2:

- `FF_PG_PASSWORD` becomes part of a URL, so use only letters and digits, for
  example from `openssl rand -hex 24`. Postgres only uses it to create the
  database; for an existing one, set its current password.
- Both secret files must exist, but can be empty. Without a FantasyPros key only
  the FantasyPros jobs fail, and `LLM_API_KEY` in `.env` takes precedence over
  its file.
- The container runs as uid 65532, which must be able to read `config.yaml` and
  the secret files. To keep the keys private, restrict the directory
  (`chmod 700 secrets`), not the files.

## MCP tools

### News & stories

- `search_news` — semantic search over news items
- `get_stories` — top story clusters by time window
- `search_facts` — semantic search over extracted facts
- `get_recent_news` — latest N news items

### Players & valuations

- `search_players` — by name, position, team
- `get_player` — full player profile
- `get_rankings` — dynasty trade values (1QB / SF)
- `get_trending_players` — Sleeper trending (add/drop)
- `get_free_agents` — best ranked available players in a league

### Leagues

- `get_nfl_state` — current week, season

### Team & assessment

- `evaluate_roster` — structured roster data with trade values
- `evaluate_trade` — trade proposal data (both sides' values, delta)
- `get_study_material` — digest for agent self-study

### Pipeline control

- `trigger_pipeline` — manually trigger a named step

### Sleeper GraphQL

These use the GraphQL API behind the Sleeper apps (`sleeper.graphqlUrl`).

- `sleeper_my_leagues` — the leagues of the configured account
- `sleeper_league_transactions` — a league's transactions, with optional filters
- `sleeper_player_stats` — one player's season totals, or one week's game
- `sleeper_season_stats` — players ranked by a season stat
- `sleeper_weekly_stats` — players ranked by a stat for one week
- `sleeper_scores` — NFL games with teams, scores and game state
- `sleeper_create_transaction` — add and drop players on your roster; this changes the league at once

## Configuration

See `config.example.yaml` for all options. The database password comes from the
environment, through `${FF_PG_PASSWORD}` in `database.dsn`. The other secrets
are files in `/run/secrets` (or the directory set in `FF_SECRETS_DIR`), named by
`llm.apiKeySecret`, `fantasyPros.apiKeySecret` and `sleeper.tokenSecret`. If
`LLM_API_KEY` is set, it is used instead of the LLM key file.

The Sleeper GraphQL token is optional. Stats and scores work without it;
the league, transaction and roster tools need a session token for your
account. Copy the `authorization` header value from a logged-in Sleeper
browser session into the secret file named by `sleeper.tokenSecret`
(`secrets/sleeper-token` by default), and uncomment `sleeper-token` in
`compose.yml` when running under compose.

## Development

Tool versions are pinned in `.config/mise.toml` and installed with
[mise](https://mise.jdx.dev). Checks are defined in `.config/hk.pkl` and run by
[hk](https://hk.jdx.dev), both locally and in CI.

```bash
make setup-dev   # install pinned tools, modules and the pre-commit hook
make build       # build the binary
make run         # run with config.yaml
make check-all   # format, then lint and test
make             # list all targets
```

## Backfilling trades

The leaguemate-trades job scans only the three most recent weeks of each
league. To catch up on older trades, run the sync once over every week of the
season so far, wherever the daemon runs, with the same image, config and
secrets as the daemon:

```bash
docker compose run --rm ff-engine backfill-trades -config /config/config.yaml
```

After about 80 seconds Docker marks this container unhealthy, because the image's
health check expects the daemon. That is harmless unless something on the host
restarts unhealthy containers, which makes the run start over. If you use
autoheal, prevent that with `docker compose run --rm --label autoheal=False ...`.

`-weeks N` limits the run to the most recent `N` weeks. Scanning a week again
does not duplicate trades: a trade is stored once per transaction.

## In-place upgrade

The daemon supports an **in-place upgrade**: point it at the existing `ff-pg`
data directory and it detects which pre-tracking migrations are already present,
marks them as applied, and runs any pending migrations. Two of those drop data
that the daemon does not use: the article-level embeddings
(`news_item.embedding`; search uses per-chunk embeddings, which the pipeline
builds for articles with stored HTML) and the `fp_note_check` table. Back up the
data directory first if you may go back to the old pipeline.
