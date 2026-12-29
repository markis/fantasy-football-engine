# fantasy-football-engine

A standalone Go daemon that runs the fantasy football intelligence pipeline
and exposes it as an MCP server.

## Overview

- **Standalone daemon** — no external scheduler or skill system
- **Internal cron scheduler** — runs the pipeline and sync jobs listed in
  `config.yaml`
- **MCP server** — exposes query and interaction tools over Streamable HTTP
- **Single binary** — no self-heal scripts

## Architecture

```
fantasy-football-engine (Go daemon)
 ├── internal cron scheduler (17 jobs in the example config)
 ├── pipeline workers (RSS, enrich, embed, dedup, cluster, facts, stories)
 ├── sync workers (players, rankings, fantasycalc, leaguemates, FP)
 ├── MCP server (Streamable HTTP, :3100)
 ├── Postgres (ff-pg, pgvector)
 └── HTTP clients: RSS, Sleeper API, AgentGateway, llama-server
```

## Quick start

1. Copy `config.example.yaml` to `config.yaml` and adjust. Set your Sleeper
   `user_id` (from `https://api.sleeper.app/v1/user/<username>`) in
   `sleeper.userId` or via `SLEEPER_USER_ID` in `.env`. `compose.yml` starts
   only Postgres and the daemon, so point `llm.url` and `embeddings.url` at
   servers the container can reach. Containers on an existing `homelab-shared`
   network resolve by name once you uncomment `external: true` in `compose.yml`
2. Put `FF_PG_PASSWORD=<password>` (and `SLEEPER_USER_ID=<user_id>` if not set
   in `config.yaml`) in `.env`, and create `./secrets/llm-api-key` and
   `./secrets/fantasypros-api`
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

With `server.mcpReadOnly: true`, the tools that change something are neither listed
nor callable: `sleeper_create_transaction`, `sleeper_submit_waiver_claim`,
`sleeper_cancel_waiver_claim`, `sleeper_propose_trade` and `sleeper_cancel_trade`. Use it
when `/mcp` is reachable by others.

The tools that list rows from the database return at most 500 of them. Results are
compact JSON, because a model gets each one again on every later turn. By default, what
a tool returns about a whole 12-team league stays under 10 KB.

The version in the server's answer to `initialize` names the running build: the release
and the commit of the image, such as `v1.10.0+<commit>`, or only the commit if it is
not a release. A local build is `dev`.

### News & stories

- `search_news` — semantic search over the news since the last Sunday, or of the last 30 days outside the season; `days` sets another period
- `get_stories` — most important stories of the last hours; a story holds similar articles of at most seven days
- `search_facts` — semantic search over extracted facts, ranked by similarity blended with recency; `days` and `min_similarity` filter, and each fact reports `age_days`
- `get_recent_news` — latest N news items
- `get_player_news` — recent news for up to 20 players in one call, three items each with an excerpt and the generated story by default (`limit` / `include_story=false` shrink it)

### Players & valuations

A tool that asks about a player takes a name or a Sleeper ID. A name can leave out
accents, punctuation and a suffix such as "Jr.", and a part of one, such as "Achane",
will do if it fits one active player. If a name fits several, the result lists up to ten
of them as `candidates`, the most valuable first, instead of picking one. Only
`evaluate_trade` settles on a namesake: the one with a trade value.
`sleeper_create_transaction` and `sleeper_submit_waiver_claim` take IDs only, because
they change a roster. A [trade offer](#trade-offers) takes names, because its preview shows
whom they stand for.

- `search_players` — full profiles by a part of the name, with an optional position filter
- `get_player` — full player profile; `injury_status` is null when no injury is listed
- `get_players` — the same profiles for up to 100 players in one call
- `get_rankings` — dynasty trade values (1QB / SF); a bare list as before, or `envelope=true` for `total`/`offset`/`next_offset`
- `get_trending_players` — Sleeper trending (add/drop) with names, positions and teams; same bare-list default and opt-in envelope
- `get_free_agents` — best ranked available players in a league, sorted by trade value; always `items` with `total`/`offset`/`next_offset`, and where the values come from

### Leagues

- `get_nfl_state` — current week, season
- `get_user_info` — a Sleeper user by username or id
- `get_user_leagues` — a user's leagues for a season: id, name, format and roster slots (`full` returns Sleeper's raw objects)
- `get_league_info` — a league's settings, roster positions and scoring
- `get_league_rosters` — every roster in a league, or one by `roster_id`, without the nicknames that managers gave players; `include_players` resolves IDs to names and values, for a whole league as pages of two teams (`items` with `total`/`offset`/`next_offset`)
- `get_league_users` — the managers of a league
- `get_league_matchups` — a week's matchups
- `get_league_transactions` — a week's trades, waiver claims and free agent moves; the 10 newest by default; filter with `type`, raise `limit` or page with `offset`; same bare-list default and opt-in envelope as `get_rankings`
- `get_league_drafts` — a league's drafts
- `get_league_traded_picks` — a league's traded picks

### Leaguemates

These read the stored leagues: all of yours, and some of the others that your
leaguemates play in.

- `leaguemate_overlap` — which managers own a player, and in how many leagues; the top 20 by overlap plus the owners in your own leagues (`limit` to see more)
- `manager_profile` — one leaguemate's leagues, standings and repeated players, and the latest dossier that `assess_leaguemates` wrote about them, with its date
- `player_trade_value` — what a player was actually traded for

### Team & assessment

- `get_lineup` — a team's week in one call: starters, bench, taxi and reserve with injury status and points, the record, and the opponent
- `evaluate_roster` — a team's players with trade values, its value by position and by age, and its [zone](#team-zones) in the league
- `evaluate_league` — the totals, zone and most valuable players of every team (or the named managers or one `roster_id`) in one call; `include_players` returns what `evaluate_roster` does for each
- `evaluate_trade` — trade proposal data (both sides' values, delta); players and draft picks, such as `2027 1st` or `2027 early 1st`
- `get_study_material` — digest for agent self-study: the news of the last hours, [sorted by your teams and the market](#study-material), without betting and without articles that hold nothing for fantasy managers

### Team zones

`evaluate_roster` and `evaluate_league` compare a team with all teams of its league.
`win_now` is the value of its players today, and `future` what is left of it as they age:
a running back of 28 keeps half, a quarterback of that age everything. The ranks of the
two give the zone:

| Zone | By `win_now` | And |
|------|--------------|-----|
| `CONTENDER` | top third | top half by `future` |
| `WIN-NOW-AGING` | top third | bottom half by `future` |
| `FRINGE/RETOOL` | middle third | |
| `REBUILDING` | bottom third | keeps at least as much of its value with age as the league does |
| `TANKING` | bottom third | keeps less |

A league with the type `redraft` in `sleeper.leagues` has no zones, and neither has one
without values. The `assess_teams` job logs the same for your own teams.

### Study material

`get_study_material` sorts the news of the last `hours` (24) by what it means for the teams of
`user_id`, by default your own account:

| `tier` | Heading | Has |
|--------|---------|-----|
| `my_players` | My Rostered Players | everything that names a player on one of the teams, with the leagues |
| `market_watchlist` | Market Watchlist | other players with any signal but `performance`, and the leagues in which they are free agents that a lineup slot can start. A player whom nobody in the leagues has only counts at QB, RB, WR and TE |
| `other` | Other Headlines | the rest, in the digest only as headlines |

Every story, article and player has `signals`: `injury`, `role_change`, `transaction`,
`waiver`, `trade_target`, `breakout` or `performance`. They come from the words around a
player's name, so take them as a hint and read the text before you act on one.

`roster_context` names the leagues, and those it skips: the season is over, your team is
eliminated (guillotine), or it has no players. Between two seasons, dynasty and keeper
leagues still count. If Sleeper does not answer, the news comes without tiers and
`roster_context` has the `error`.

- `include_roster_context: false` returns the news without tiers, as does a call without any user
- `max_stories` (10) and `max_news` (100) bound the result. Your players come first, but up to a third of the places is for the market
- `format: markdown` returns only the `digest` and is the shortest. `json` returns only the lists, each article with its `summary` and `facts`. `both`, the default, has these texts in the digest and not again in the lists

An article that waits for its summary has the text of its feed instead (`From the feed:` in
the digest, `summary_source: feed` in `json`).

### Sleeper GraphQL

These use the GraphQL API behind the Sleeper apps (`sleeper.graphqlUrl`). The tools
for your leagues, their transactions, roster moves and trade offers need a
[Sleeper token](#configuration), and are only listed when there is one. Each row of
stats names its `season` and `season_type`.

- `sleeper_my_leagues` — the leagues of the configured account
- `sleeper_league_transactions` — a league's transactions, with optional filters
- `sleeper_player_stats` — one player's season totals, or one week's game
- `sleeper_season_stats` — players ranked by a season stat, for some `positions` if you like. `["TEAM"]` ranks the totals of whole teams, which are left out otherwise. NFL results have the headline stat columns (`include_all_stats` for every column)
- `sleeper_weekly_stats` — players ranked by a stat for one week, same columns and options
- `sleeper_scores` — NFL games with teams, scores and game state
- `sleeper_create_transaction` — add and drop players on your roster; this changes the league at once
- `sleeper_submit_waiver_claim` — claim a player on waivers for your roster, with an optional drop. A league with FAAB needs a `waiver_bid`, any other refuses it. The claim is pending until the league processes its waivers
- `sleeper_cancel_waiver_claim` — withdraw a pending claim of your roster
- `sleeper_preview_trade` — what a trade offer would be about, with trade values and what stands in its way; sends nothing
- `sleeper_propose_trade` — send the offer of a preview to the other manager
- `sleeper_pending_trades` — your open offers, those you received, and accepted trades in review
- `sleeper_cancel_trade` — withdraw an open offer that you made

#### Trade offers

An accepted offer cannot be undone, so an offer takes two steps. `sleeper_preview_trade` reads
the league from Sleeper and shows every player and pick by name, each pick with its original
owner. `sleeper_propose_trade` takes the same offer again with the `preview_code` of the
preview, and refuses any other.

- `give` and `get` are players by name or Sleeper ID, and picks such as `2027 2nd`. Names count only among the players of the team that gives them. If a team has several picks of a round, name the original owner: `2027 2nd (alice)`
- An offer needs `allow_overpay` if you give over 2,000 more in trade value than you get, or anything without a trade value. A pick has one if the draft is for rookies, so not in a startup draft or a keeper league, and no source has one after the fourth round. In a redraft league every offer needs `allow_overpay`, because the values are for dynasty leagues
- The preview has a warning if an item is in another open trade, and during a draft if one of its picks may be used already
- An offer that is open already is refused, and so is one to a team without an owner
- An offer is sent once. If Sleeper's answer does not have the same terms, the offer is withdrawn. If there is no answer, look at `sleeper_pending_trades` and in the Sleeper app before you send it again
- Between the season and the renewal of a dynasty or keeper league, the preview has a warning: Sleeper [says](https://support.sleeper.com/en/articles/3978678) that moves of that time are lost, so trade in the renewed league
- Accepting and declining stay in the Sleeper app, and so do offers with FAAB, with an expiry or among three teams
- The server cannot tell a chat from a scheduled run. Block `sleeper_propose_trade` and `sleeper_cancel_trade` in the client that runs on a schedule

## Configuration

See `config.example.yaml` for all options. The database password comes from the
environment, through `${FF_PG_PASSWORD}` in `database.dsn`. The optional bearer
token for `/mcp` is `server.mcpAuthToken`, or else `FF_MCP_AUTH_TOKEN` in the
environment. The other secrets are files in `/run/secrets` (or the directory set
in `FF_SECRETS_DIR`), named by `llm.apiKeySecret`, `fantasyPros.apiKeySecret`
and `sleeper.tokenSecret`. If `LLM_API_KEY` is set, it is used instead of the
LLM key file. The chat client speaks the OpenAI-compatible
`/v1/chat/completions` protocol to `llm.url`: `llm.provider` is `agentgateway`
by default, and `llm.model` is the alias the gateway serves.

With `server.publicUrl`, `server.googleAuth.clientId` and
`server.googleAuth.allowedDomain`, `/mcp` also accepts Google access tokens. A
token has to be issued to that OAuth client, for an account with a verified
address in that domain. The engine asks Google about each new token and
remembers an accepted one for up to 5 minutes, so a revoked token can still work
for that long. If Google cannot be reached, the answer is 503; the static token
keeps working. MCP clients find the sign-in through
`/.well-known/oauth-protected-resource`, but Google registers no clients on its
own: give them the client ID and secret by hand. The engine does not need the
secret.

Only the `${VAR}` form is replaced in `database.dsn`; a bare `$` is part of the
value.

A job run counts as `error` in the `ff.jobs.total` metric and in its trace when
everything it tried failed, or when it ran out of time. In a step with several
stages, such as `pipeline.enrich_embed_dedup_cluster`, one stage in which
everything failed is enough. An item that fails every time therefore causes an
`error` whenever its stage has nothing else to do. A run that a shutdown
interrupts counts as `canceled`.

Single failures are only logged, and the next run tries those items again where
the job keeps a queue. After a failed check for duplicates, that only happens if
the item has not been enriched by then. An article that its site refuses, such as
with a 404, and an unusable story from the model do not count as failures and are
not tried again.

The daemon syncs all current leagues of the Sleeper account configured in
`sleeper.userId` (or the `SLEEPER_USER_ID` environment variable): your id is the
`user_id` in `https://api.sleeper.app/v1/user/<username>`. Startup fails if no
valid numeric `userId` is configured.

`sleeper.leagues` does not change what is synced. It lists the leagues that the
`assess_teams` job assesses, and the FantasyCalc market that prices their players.
When omitted, the job assesses nothing and the tools use Dynasty Daddy values.

`evaluate_roster`, `evaluate_league`, `evaluate_trade`, `get_free_agents`,
`get_league_rosters` and the [trade offers](#trade-offers) price a league from one source:
its FantasyCalc market in `sleeper.leagues`, or else Dynasty Daddy. Each result names it in
`source`, `format` (`1QB` or `superflex`) and `as_of`, the day of the values.

A market has one format. Without a market, the tools use superflex values in leagues
that can start two quarterbacks. They take that from `numQbs` in `sleeper.leagues`,
or else from the lineup that Sleeper has for the league, and a `superflex` argument
overrides it. The trade offers have no such argument.

The sources also price the draft picks of the next three rookie drafts. Without a
tier (`early`, `mid` or `late`), `evaluate_trade` prices a pick as a mid one and marks
it with `tier_assumed`. Where the source has one price for the whole round, the tier in
the result is `any`. A trade with an item that has no price has no `value_delta`.

Dynasty Daddy lists many players at 0, among them some that FantasyCalc has a value for.
The tools take that as unknown, not as worthless: such a player has no `trade_value`, and
the totals leave them out.

Changing `userId` later does not clear the old owner's marks in the database.
Restart the daemon with the new id, then correct them, here for the id `42`:

```sql
UPDATE sleeper_user SET is_owner = (user_id = '42');
UPDATE league_manager SET is_owner = (user_id = '42');
UPDATE league SET is_owner_league = EXISTS (
  SELECT 1 FROM league_manager m
  WHERE m.league_id = league.league_id AND m.user_id = '42');
UPDATE leaguemate_transaction SET is_owner_league = EXISTS (
  SELECT 1 FROM league l
  WHERE l.league_id = leaguemate_transaction.league_id AND l.is_owner_league);
```

The Sleeper GraphQL token is optional. Stats and scores work without it;
the league, transaction, roster and trade offer tools need a session token for your
account, and are not listed without one. Copy the `authorization` header value from a logged-in Sleeper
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
make test-integration  # the tests, with those that need Postgres (uses Docker)
make eval        # run the Promptfoo MCP evaluation suite (see eval/README.md)
make             # list all targets
```

## Backfilling trades

The leaguemate-trades job scans only the three most recent weeks of each
league. To catch up on older trades, run the sync once over every week of the
season so far, wherever the daemon runs, with the same image, config,
environment and secrets as the daemon:

```bash
docker compose run --rm ff-engine backfill-trades -config /config/config.yaml
```

If Sleeper stalls or limits the requests, the run waits, for about 10 minutes in
all. It ends with an error if a week could not be read or a trade could not be
stored. Run it again then; trades that are already stored stay as they are.

After about 80 seconds Docker marks this container unhealthy, because the image's
health check expects the daemon. That is harmless unless something on the host
restarts unhealthy containers, which makes the run start over. If you use
autoheal, prevent that with `docker compose run --rm --label autoheal=False ...`.

`-weeks N` limits the run to the most recent `N` weeks. Scanning a week again
does not duplicate trades: a trade is stored once per transaction.

## Upgrading from 1.6 or earlier

Stop the old daemon before anything runs the new release, including
`backfill-trades`. Migration 012 renames columns that older releases use: an
older daemon still starts on the upgraded database and reports ready, but its
leaguemate jobs and tools fail.

Older releases used a built-in Sleeper account and its leagues unless
`sleeper.userId` was set. If yours ran that way, set it now. If the built-in
account is yours, also list its leagues in `sleeper.leagues`, or they lose their
FantasyCalc markets. If it is not, correct the owner's marks once, as after a
change of `userId` (see [Configuration](#configuration)).

MCP clients have to use the new names: `include_owner` for `include_markis`,
`owner_owns` for `markis_owns` and `is_owner_league` for `is_markis_league`. A
call with the old argument is refused.

To go back to a release from 1.4.0 to 1.6.2, stop the daemon and undo the
migration:

```sql
BEGIN;
ALTER TABLE league RENAME COLUMN is_owner_league TO is_markis_league;
ALTER TABLE sleeper_user RENAME COLUMN is_owner TO is_markis;
ALTER TABLE league_manager RENAME COLUMN is_owner TO is_markis;
ALTER TABLE leaguemate_transaction RENAME COLUMN is_owner_league TO is_markis_league;
ALTER INDEX league_owner_idx RENAME TO league_markis_idx;
ALTER INDEX lm_owner_idx RENAME TO lm_markis_idx;
ALTER INDEX lt_owner_idx RENAME TO lt_markis_idx;
DELETE FROM schema_migrations WHERE version = '012_rename_owner_columns';
COMMIT;
```

Then start that release with the number itself in `sleeper.userId`: it refuses a
`${VAR}` reference there and ignores `SLEEPER_USER_ID`.

## In-place upgrade

The daemon supports an **in-place upgrade**: point it at the existing `ff-pg`
data directory and it detects which pre-tracking migrations are already present,
marks them as applied, and runs any pending migrations. Two of those drop data
that the daemon does not use: the article-level embeddings
(`news_item.embedding`; search uses per-chunk embeddings, which the pipeline
builds for articles with stored HTML or text) and the `fp_note_check` table.
Back up the data directory first if you may go back to the old pipeline.
