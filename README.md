# fantasy-football-engine

A standalone Go daemon that runs the fantasy football intelligence pipeline
and exposes it as an MCP server.

## Overview

- **Standalone daemon** — no dependency on zeroclaw's scheduler or skill system
- **Internal cron scheduler** — runs 20 pipeline jobs autonomously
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

1. Copy `config.example.yaml` to `config.yaml` and adjust
2. Set environment variables: `FF_PG_PASSWORD`, `LLM_API_KEY`
3. `docker compose up -d`
4. Connect an MCP client to `http://localhost:3102/mcp`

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

See `config.example.yaml` for all options. Secrets can be provided via
environment variables or `pass` (the password store).

The Sleeper GraphQL token is optional. Stats and scores work without it;
the league, transaction and roster tools need a session token for your
account. Copy the `authorization` header value from a logged-in Sleeper
browser session into the secret file named by `sleeper.tokenSecret`
(`secrets/sleeper-token` by default), and list that secret in `compose.yml`
when running under compose.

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
docker compose run --rm ff-engine backfill-trades -config /data/config.yaml
```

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
