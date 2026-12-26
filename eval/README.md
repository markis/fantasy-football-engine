# Promptfoo MCP Evaluation Suite (`eval/`)

End-to-end [Promptfoo](https://www.promptfoo.dev/) evaluation suite for `fantasy-football-engine`'s Streamable HTTP MCP server—measuring tool selection, argument accuracy, multi-hop reasoning, known regression edge cases, latency budgets, and final answer groundedness across models side-by-side.

This is the project's only evaluation suite (`make eval`). It is deliberately LLM-driven: no mock contracts or schema audits live here, only the live MCP server, deterministic JavaScript assertions, and `llm-rubric` grading.

## Directory Layout

```
eval/
├── promptfooconfig.yaml        # Canonical Promptfoo config (native openai:chat + google:gemini-3.8-flash MCP)
├── promptfooconfig.agent.yaml  # Multi-turn MCP agent loop config (default for make eval, up to 10 turns)
├── promptfooconfig.ci.yaml     # Gateway-only copy the GitHub Actions workflow runs
├── .env.example                # Environment template (endpoints, gateway, Gemini, judge)
├── prompts/
│   ├── mcp_assistant.json      # Minimal neutral system + user prompt (no skill workarounds)
│   └── today.js                # The date for the prompt and the assertions
├── providers/
│   ├── mcp_agent_provider.mjs  # Streamable HTTP multi-turn MCP loop for Agent Gateway & Gemini
│   ├── judge_provider.mjs      # JSON-verdict judge (response_format, reasoning fallback, fence stripping)
│   └── mcp_agent_provider.test.mjs # Offline Node unit tests for both providers
├── tests/
│   ├── single_tool.yaml        # 8 single-hop lookups (< 15s budget)
│   ├── multi_hop.yaml          # 8 multi-step dynasty/waiver/trade/scouting workflows (< 35s budget)
│   └── edge_cases.yaml         # 8 regression tests for known MCP gaps (< 35s budget)
├── assertions/
│   ├── mcp_assertions.js       # Deterministic JS checks (must_call, args, latency, raw IDs, TEAM_* leaks)
│   ├── judge_transform.js      # Injects the question & MCP toolCalls ground truth into llm-rubric grading context
│   └── mcp_assertions.test.mjs # Offline Node unit tests for all assertion helpers
└── scripts/
    ├── run-eval.mjs            # Auto-discovers MCP context/leagues & launches promptfoo eval
    ├── baseline.mjs            # Records pass rates as the baseline & tells a worse rate from chance
    └── *.test.mjs              # Offline unit tests for both, with a stand-in for promptfoo
```

## Quick Start

1. Copy `.env.example` to `eval/.env` (gitignored), then uncomment and set your provider credentials:

   ```bash
   cp eval/.env.example eval/.env
   ```

2. Validate the YAML schemas and run the offline unit tests (no API keys required):

   ```bash
   make eval-validate
   ```

3. Run the fast **3-case smoke check** (1 single-tool + 1 multi-hop + 1 edge case):

   ```bash
   AGENT_GATEWAY_URL=https://gateway.example.com/v1 \
   AGENT_GATEWAY_MODEL=claude-sonnet-5-6 \
     make eval-smoke
   ```

4. Run the **full 24-case suite**:

   ```bash
   AGENT_GATEWAY_URL=https://gateway.example.com/v1 \
   AGENT_GATEWAY_MODEL=claude-sonnet-5-6 \
     make eval
   ```

5. Compare **Agent Gateway vs. direct Gemini** side-by-side and inspect traces in the browser UI:

   ```bash
   AGENT_GATEWAY_URL=https://gateway.example.com/v1 \
   AGENT_GATEWAY_MODEL=claude-sonnet-5-6 \
   GEMINI_API_KEY=... \
     make eval

   make eval-view
   ```

## Running in-cluster

`MCP_ENDPOINT` has no built-in default. When it is unset, the runner probes
`:3102` and `:3100` for a local engine and exits with an actionable error if
neither answers, instead of letting every provider call fail one by one.

Inside the cluster, forward the engine Service and point at localhost:

```bash
kubectl -n fantasy-football port-forward svc/fantasy-football-engine 3100:3100 &
export MCP_ENDPOINT=http://127.0.0.1:3100/mcp
```

Then point the candidate and judge at the in-cluster gateway:

```bash
export AGENT_GATEWAY_URL=http://agentgateway.agentgateway.svc.cluster.local/v1
export AGENT_GATEWAY_MODEL=agent-default          # candidate alias
export AGENT_GATEWAY_API_KEY=...                  # from secret/agentgateway-secrets
export JUDGE_MODEL=glm-flash                      # pinned in eval/.env.example; do not use a thinking alias
export JUDGE_MAX_TOKENS=2048                      # default
export AGENT_GATEWAY_ROUTE=eval                   # X-Gateway-Route header
make eval
```

Notes for gateway-only runs:

- `JUDGE_MODEL` must be an alias the gateway actually serves (`agent-default`, `glm-flash`, …). Avoid `reasoning`, `mistral-large-4` **and `agent-default`** as judges: they spend the whole token budget in `message.reasoning` and return `finish_reason: length`, so a case errors with "no parsable verdict" instead of being graded. `eval/.env.example` pins `glm-flash`; with that judge the suite graded 24/24 cases (0 errors) on 2026-12-26.
- The judge goes through `providers/judge_provider.mjs`, which requests `response_format: json_object` + `reasoning_effort: low`, degrades cleanly if the endpoint rejects either or the temperature, falls back to `message.reasoning` when `content` is empty or `"[...]"`, and hands Promptfoo a normalised `{reason, pass, score}` object. If a thinking model still burns the whole budget without emitting a verdict, the wrapper retries once with a verdict-only prompt and extra headroom. Without a verdict after that, the case counts as an error, not as a failure.
- Promptfoo is pinned to `0.128.0` in the `Makefile` (`PROMPTFOO_VERSION` to override) to match the config schema these files target.

## GitHub Actions

`.github/workflows/eval.yml` runs the suite with
[`promptfoo/promptfoo-action@v1`](https://github.com/promptfoo/promptfoo-action)
on manual dispatch. The action calls
`promptfoo eval` directly, so it does not load `eval/.env`, run
`scripts/run-eval.mjs`'s MCP preflight or league discovery, or apply
`--filter-providers`. It therefore runs
[`promptfooconfig.ci.yaml`](promptfooconfig.ci.yaml): a copy of the agent
config with the Gemini provider only. The deployed MCP server is driven by
Gemini through `GEMINI_API_KEY`, with no LLM gateway in the path, and the judge
is `gemini-3.5-flash-lite` on the same OpenAI-compatible endpoint.

Configure the workflow under **Settings → Secrets and variables → Actions**:

| Name | Kind | Purpose |
| --- | --- | --- |
| `MCP_ENDPOINT` | variable | Deployed MCP endpoint (`.../mcp`) |
| `EVAL_MCP_AUTH_TOKEN` | secret | Bearer token when `server.mcpAuthToken` is enabled (optional) |
| `GEMINI_API_KEY` | secret | Candidate and judge key |
| `EVAL_GEMINI_MODEL` | variable | Candidate model (default `gemini-3.8-flash`; the judge stays `gemini-3.5-flash-lite`) |
| `EVAL_SLEEPER_USER_ID`, `EVAL_LEAGUE_ID`, `EVAL_SUPERFLEX_LEAGUE_ID`, `EVAL_LEAGUEMATE_USERNAME` | variables | Test context the action cannot discover |
| `EVAL_RUNNER` | variable | Runner label (default `ubuntu-latest`) |
| `PF_LATENCY_MULTIPLIER` | variable | Multiplier on both latency budgets (default `1`) |
| `PF_SINGLE_HOP_BUDGET_MS` | variable | Base single-hop budget (default `15000`) |
| `PF_MULTI_HOP_BUDGET_MS` | variable | Base multi-hop budget (default `35000`) |

Runs on `ubuntu-latest` by default; set `EVAL_RUNNER` to use a self-hosted
runner instead. A `preflight` job fails fast when the configuration is missing
or the endpoint is unreachable, so a misconfiguration cannot look like a pass.
Runs use `repeat: 3` + `repeat-min-pass: 1` and `--no-cache`: a 2/3 flake is
reported, only 0/3 fails, and a run against the deployed server never replays a
cached completion. The action does not compare with the [baseline](#baseline); only
`make eval` does.

Every run uploads a `promptfoo-<run id>` artifact: the eval database from
`PROMPTFOO_CONFIG_DIR`. It holds the per-case JSON (tool calls, outputs,
assertion reasons, latency) that the action's console table omits, which is what
you need when the repeat check fails. Download it and open it with:

```bash
PROMPTFOO_CONFIG_DIR=<downloaded dir> npx --yes promptfoo@0.128.0 view
```

If the failures are latency, raise `PF_MULTI_HOP_BUDGET_MS` /
`PF_SINGLE_HOP_BUDGET_MS` (or `PF_LATENCY_MULTIPLIER`) instead of editing every
test. Leave them unset for the shipped budgets.

## Environment Variables

| Variable | Default | Description |
| --- | --- | --- |
| `MCP_ENDPOINT` | Local probe (`:3102` → `:3100`); required when the engine runs elsewhere | Streamable HTTP MCP server endpoint |
| `MCP_AUTH_TOKEN` | *(empty; falls back to `FF_MCP_AUTH_TOKEN`)* | Optional Bearer token for `/mcp` |
| `AGENT_GATEWAY_URL` | *(unset)* | OpenAI-compatible Agent Gateway base URL (`/v1` appended automatically if omitted) |
| `AGENT_GATEWAY_MODEL` | `gpt-4o` | Gateway model alias to evaluate |
| `AGENT_GATEWAY_API_KEY` | *(optional)* | Optional Bearer API key for Agent Gateway |
| `AGENT_GATEWAY_ROUTE` | `eval` | Value sent in `X-Gateway-Route` header |
| `AGENT_GATEWAY_HEADERS` | *(optional)* | Extra gateway headers (`Key=Val,Key2=Val2` or JSON object) for the multi-turn runner and the judge |
| `GEMINI_API_KEY` | *(optional; or `GOOGLE_API_KEY`)* | Enables direct `google:gemini-3.8-flash` baseline comparison |
| `GEMINI_MODEL` | `gemini-3.8-flash` | Gemini model used in multi-turn agent mode (e.g. `gemini-3.5-flash-lite`) |
| `JUDGE_MODEL` | `AGENT_GATEWAY_MODEL` (or `agent-default`; `gemini-3.5-flash-lite` when Gemini-only) | Judge alias for `llm-rubric`. Must exist on the judge endpoint — `gpt-4o` is not served by Agent Gateway. The default changes with the candidate, so set one fixed judge when you compare gateway models; `eval/.env.example` pins `glm-flash`, a non-thinking alias |
| `JUDGE_API_BASE_URL` | `AGENT_GATEWAY_URL` (or Gemini OpenAI endpoint) | OpenAI-compatible base URL for the judge provider |
| `JUDGE_API_KEY_ENVAR` | `AGENT_GATEWAY_API_KEY` (or `GEMINI_API_KEY`) | Env var name holding the judge API key |
| `JUDGE_MAX_TOKENS` | `2048` | `max_tokens` for the judge; too low and thinking models truncate before emitting the verdict |
| `JUDGE_RESPONSE_FORMAT` | `json_object` | `response_format.type` for the judge; set `none` for endpoints without JSON mode |
| `JUDGE_REASONING_EFFORT` | `low` | `reasoning_effort` for the judge; keeps thinking from consuming the token budget |
| `PF_JUDGE_MAX_PER_CALL_CHARS` | `1500` | Per-tool-call evidence truncation fed to the judge; a call that returned a list, a page or a lineup gets five times as much. `eval/.env.example` pins `6000` |
| `PF_JUDGE_MAX_TOTAL_CHARS` | `18000` | Cap on total evidence across all tool calls in a trajectory. Unset, it grows past `18000` for runs of roughly 80 calls or more, so that each still shows some output; a value you set is a hard cap. `eval/.env.example` pins `40000` |
| `SLEEPER_USER_ID` | Auto-discovered from `evaluate_roster` schema default | Sleeper owner `user_id` |
| `EVAL_LEAGUE_ID` | Auto-discovered active dynasty league | League ID for roster/contention/fallback cases |
| `EVAL_SUPERFLEX_LEAGUE_ID` | Auto-discovered active Superflex dynasty league | Superflex league ID for waiver & QB depth cases |
| `EVAL_LEAGUEMATE_USERNAME` | Auto-discovered non-owner manager username | Leaguemate `@username` for scouting dossier cases |
| `PF_MULTI_TURN` | `1` | `1` uses `promptfooconfig.agent.yaml` (full multi-hop loop); `0` uses native `promptfooconfig.yaml` |
| `PF_FILTER_PROVIDERS` | Auto-selected from set credentials | Regex passed to `--filter-providers` |
| `PF_LATENCY_MULTIPLIER` | `1` | Multiplier applied to the case latency budgets (`15000ms` / `35000ms`). It also multiplies the budget overrides below. Use it for a one-off diagnostic; a multiplier that hides turn exhaustion is not a fix |
| `PF_SINGLE_HOP_BUDGET_MS` | `15000` | Base latency budget for `single_tool` cases. Set it per alias from a measured p95 plus headroom instead of editing every test |
| `PF_MULTI_HOP_BUDGET_MS` | `35000` | Base latency budget for `multi_hop` / `edge_case` cases; same overrides as above |
| `PF_MAX_TURNS` | `10` | Turns the multi-turn agent loop may take before the case errors |
| `PF_RUNS` | `1` | Run every case N times, without promptfoo's cache, and report a pass rate per case and provider. See [Baseline](#baseline) for what fails the suite then |
| `PF_FLAKY_RUNS` | `10` | With `PF_RUNS` above 1, run a case whose rate is still unclear until it has this many runs; `0` leaves it at `PF_RUNS` |
| `PF_ARGS` | *(empty)* | Extra CLI flags forwarded to `promptfoo eval` (e.g. `PF_ARGS="--filter-pattern ktc --no-cache"`) |

## Case limits

`assertMcpCase` fails over-fetching as its own failure instead of letting it show
up as latency. By default a `single_tool` case may use at most **3 tool calls and
4 turns**; either ceiling can be overridden per case with `max_tool_calls` /
`max_turns`, and `0` disables it (a blank or non-numeric value keeps the
default). Multi-hop and edge cases have no default ceiling — they are expected to
need several tools — but the same keys apply when a case should be held to one.
`max_prompt_tokens` limits the prompts of all turns together, and no category has a
default for it.

Four cases are held to turns and prompt tokens, and to no latency budget
(`max_latency_ms: 0`). Those two are up to the model; the time per turn is up to the
gateway, and varied from 1 to 20 s between runs (#138).

| Case | Turns | Prompt tokens | With one call per turn |
| --- | --- | --- | --- |
| `single_player_lookup_cmc` (at most 2 calls) | 3 | 30,000 | 3 turns, 17,000 tokens |
| `multihop_sf_waiver_drop_add_audit` | 6 | 100,000 | 6 turns, 52,000 tokens |
| `multihop_roster_contention_audit` | 6 | 100,000 | 5 turns, 48,000 tokens |
| `multihop_playoff_readiness_audit` | 6 | 100,000 | 5 turns, 46,000 tokens |

The last column was not measured with a model: it is a scripted loop on the engine
with a league of 12 teams and 31 players per team, counted with the `o200k_base`
tokenizer. The list of tools alone is about 5,300 tokens, in every turn.

The system prompt also asks for the shortest loop that answers the question: a
player, stats, rankings, scores or news question is one call; a league-wide question
uses `evaluate_league`/`evaluate_roster` once instead of one call per team; market
comps are added only when the question asks for them; and calls that do not need each
other's results go into one turn. It says nothing about how to
find a player id: every player tool takes a name. The final answer counts as a turn,
so a profile needs 2.

## Run artefacts and repeats

`make eval` no longer writes a single shared `results/latest.json`. Each run writes
`results/<alias>-<short-sha>-<UTC timestamp>.json` (plus a `-rN` suffix under
`PF_RUNS=N`), and `latest.json` stays a copy of the newest one. Every artefact carries a
`runContext` block with the model alias, judge model and evidence limits, promptfoo
version, git SHA, engine build, MCP endpoint, multi-turn flag, turn cap, latency
multiplier and the effective per-category budgets, so a result file can be read later
without the shell that produced it.

The short SHA in the name and `gitSha` are the checkout that ran the suite. What it
measured is the running engine: `engineVersion` is the version that it reports, and
`engineCommit` the commit in it. The runner warns when that is another commit than
`gitSha`, because a change that is not deployed cannot show in the results, and when the
engine names no commit, as a local build (`dev`) does.

Every answer has the version too, as `metadata.engineVersion`. The GitHub workflow does
not use the runner, so in its artifact this is the only record of the engine.

`PF_RUNS=3 make eval` runs every case three times and writes a `*-rates.json`
summary with a `passes/runs` rate per case and provider, and the `turns` and
`promptTokens` of each run. The console shows the range of both, so
`PF_RUNS=10 make eval PF_ARGS="--filter-pattern single_player_lookup_cmc"` tells how
often that case keeps to its ceilings. Three runs say little about a case that passes
some of them, so such a case runs again until it has `PF_FLAKY_RUNS` runs;
`latest.json` stays at the last run of all cases. With `--output` in `PF_ARGS` there are
no rates, so any failing run fails the suite.

Temperature is already 0; what is left is tool-order nondeterminism, which
Promptfoo does not seed, so two runs of the same build can still disagree on a
case. Repeats make that visible rather than absorbing it into a single verdict —
compare rates, not single green runs, when judging a PR. `make eval-last`
prints the newest artefact, and `make eval-view` prints it and opens the
Promptfoo UI.

## Baseline

```bash
PF_RUNS=3 make eval   # every case three times, unclear ones ten times
make eval-baseline    # record these rates in eval/baseline-rates.json, then commit it
```

The baseline has the pass rate, turns and prompt tokens of each case, and names the
engine build that it measured. `make eval-baseline RATES=eval/results/<name>-rates.json`
takes other rates than the newest. It refuses those of an incomplete run, of a case that
was never graded, and of an engine that names no commit.

Every later run with `PF_RUNS` above 1 shows the baseline next to its own rates. It fails
if a case is **worse than its baseline**, or if a run is incomplete (it wrote no results,
or fewer than the others). A case that the baseline does not have only has to pass once.
So does every case if there is no baseline, or if it was recorded with other settings
(model, judge and its evidence limits, multi-turn flag, turn cap or latency budgets): the
runner says so then. Record a new baseline after a change to one of these or to a case.

A rate is worse if chance explains the drop in at most 5% of the comparisons (Fisher's
exact test, one-sided). A fixed tolerance would fail on luck: two 3-run rates of a case
that passes half of the time differ by more than 1/3 in 22% of the comparisons. This is
how often a run with `PF_RUNS=3` fails, if the runs are independent:

| | Without a baseline (0/3 fails) | Baseline of 3 runs | Baseline of 10 runs |
| --- | --- | --- | --- |
| Nothing changed, four cases pass half of the time | 41% | 12% | 9% |
| A case that always passed now passes 1 in 10 | 73% | 95% | 100% |
| A case that always passed now passes 1 in 3 | 30% | 43% | 95% |

So `PF_RUNS=10` is worth its price for the baseline, more than for the runs after it.

## Latency budgets and evidence truncation

The shipped budgets (`15000ms` single-hop, `35000ms` multi-hop) were calibrated for a
fast hosted model. They come from the category of a case. A `max_latency_ms` on the case
wins over `PF_SINGLE_HOP_BUDGET_MS` and `PF_MULTI_HOP_BUDGET_MS`, so set it only to `0`,
for no budget. The gateway aliases this suite is often pointed at spend 5–18s per
turn, so a multi-hop case over 35s may be *turn count*, not provider slowness. Prefer
`PF_MAX_TURNS` plus the convergence notice in `providers/mcp_agent_provider.mjs` over
raising the budget; if a case still exceeds it after the loop converges, set
`PF_MULTI_HOP_BUDGET_MS` (or `PF_SINGLE_HOP_BUDGET_MS`) from that alias's measured p95
plus headroom and record the run it came from in the PR or commit. The effective
budgets are copied into each artefact's `runContext.latencyBudgets`.

The `llm-rubric` judge does not see the whole tool trace. `PF_JUDGE_MAX_PER_CALL_CHARS`
(1500, five times that for a list call) and `PF_JUDGE_MAX_TOTAL_CHARS` (18000) compact
and truncate evidence, so a claim can look ungrounded because its evidence was cut
away. This was confirmed on the saved 2026-12-26 `multihop_trade_partner_scouting` run:
the quoted `7-21` and `26-2` records were present in the full `manager_profile` and
`get_league_rosters` outputs (the latter at character 54,762 of 81,254), while the
judge only saw the first 7,500. `judge_transform.js` now compacts any call that is
oversized for its budget, keeping each nested `leagues`/`most_held`/`owners`/roster
record, the manager's `standings`, and the `wins`/`losses`/`record`/waiver fields,
so those records reach the judge. A league roster keeps its `owner_id` and names the
players in each slot (`starters`, `bench`, `taxi`, `reserve`). When that is over the
call's budget, or over its share of the total, the bench names go first; a slot without
names still shows how many players it holds. A lineup, a roster from `evaluate_roster`
and a `manager_profile` count as list calls too, so the judge sees every player of the
team and the manager's dossier, standings and repeated players.

Compaction still costs verdicts at the built-in budget: on 2026-12-26, with the judge
on `glm-flash`, `multihop_sf_qb_depth_waiver_target` and
`multihop_player_exposure_target_finder` failed their rubrics with reasons that cited
compacted evidence ("the roster tool output, even compacted, only shows two QBs",
"leaguemate_overlap output was compacted with no usernames"), and both passed at
`PF_JUDGE_MAX_PER_CALL_CHARS=6000 PF_JUDGE_MAX_TOTAL_CHARS=40000` — the values
`eval/.env.example` pins. The same trap hit the Gemini CI run later that day: the
compacted `manager_profile` dropped `most_held` and `standings` and capped the league
list at 10, so the judge called the model's real 13-league, 25-holding, 52-18 dossier
a hallucination in `multihop_player_exposure_target_finder` and
`multihop_trade_partner_scouting`. The transform keeps all of those now. Treat a
rubric failure that cites compacted or missing evidence as a judge artifact until the
full trace confirms it.

`assertions/mcp_assertions.js:checkGrounding` checks record pairs and Sleeper IDs
against the **untruncated** `metadata.toolCalls`, independent of the judge: a
`7-21` must match a tool's `wins`/`losses` record, a game score (from either side) or
its literal rendering, and a 12+ digit id must appear in a tool result or in the rendered
prompt, which includes the user and league ids that the runner supplies through env.
Ranges next to their unit ("weeks 15-17", "picks 25-27", "ages 25-26") are not
records and are ignored. In a table, a pair counts as a record when the header of
its own column (or the row's label) says so, so an age-band table next to a record
table is fine.
Player names are left to the rubric. Set `grounding: false` on a case whose answer
must compute a value the tools never printed.

The Context line of the prompt starts with today's date, as clients such as Claude Code
give it. Without the date, 6 of 45 answers about this season's leaders listed those of
2024, and both the assertions and the judge passed them.
`custom_check: current_season` fails such an answer: one of the calls that match
`expected_args` needs a result for the season that is under way, and the answer has to
state the points of its leader, once there is one. From March to August it passes every
answer.


## Note on Native Promptfoo `0.128.x` MCP vs. Multi-Turn Agent Mode

- [`promptfooconfig.yaml`](promptfooconfig.yaml) uses Promptfoo `0.128.x`'s validated `mcp` schema (`mcp.enabled: true`, `mcp.exclude_tools`, `mcp.servers[].url`, `mcp.servers[].auth`) on `openai:chat:<model>` and `google:gemini-3.8-flash`.
- In Promptfoo `0.128.0`, only `anthropic:messages:*` implements multi-turn MCP continuation (`resolveMcpToolUse`); built-in `openai:chat:*` executes one round of `tool_calls` without feeding tool outputs back to the model, and `google:*` returns raw `functionCall` parts without invoking `mcpClient.callTool`.
- [`promptfooconfig.agent.yaml`](promptfooconfig.agent.yaml) (`PF_MULTI_TURN=1`, default in `make eval`) shares the exact same prompts, `defaultTest` judge, and `tests/*.yaml` files while executing up to `PF_MAX_TURNS` (default 10) Streamable HTTP MCP turns via [`mcp_agent_provider.mjs`](providers/mcp_agent_provider.mjs), enforcing `annotations.readOnlyHint === true` and populating `metadata.toolCalls` (each with the `turn` that made it, so a run can be read turn by turn), `latencyMs`, and `tokenUsage`. An identical repeated call is answered from its earlier result instead of reaching MCP again, and with two turns left the tool result carries a convergence notice that asks for an answer. Set `PF_MULTI_TURN=0` to run native `promptfooconfig.yaml` directly.

## Golden Test Suite Coverage (24 Cases)

1. **[`tests/single_tool.yaml`](tests/single_tool.yaml) (8 cases, `< 15000ms` budget):**
   - Current NFL season/phase/week (`get_nfl_state`) *[smoke]*
   - Christian McCaffrey player profile (`get_player` or `search_players`)
   - Current week NFL scoreboard (`sleeper_scores`)
   - Regular-season PPR WR leaders (`sleeper_season_stats`), of the current season
   - Week 1 PPR QB leaders (`sleeper_weekly_stats`), of the current season
   - 24-hour trending Sleeper waiver adds by name, never by raw ID (`get_trending_players`)
   - Top 10 Superflex dynasty rankings (`get_rankings`)
   - Latest fantasy-relevant news feed (`get_recent_news`)

2. **[`tests/multi_hop.yaml`](tests/multi_hop.yaml) (8 cases, `< 35000ms` budget):**
   - Superflex waiver wire drop/add audit (`get_league_info` → `evaluate_roster` → `get_free_agents` → news/rankings) *[smoke]*
   - Superflex QB depth & free-agent valuation check
   - 12-team Superflex trade (`Josh Allen` vs `Drake Maye + 2027 1st`) + real trade comps (`player_trade_value`)
   - 12-team 1QB PPR WR tier-down (`Ja'Marr Chase` vs `Ladd McConkey + 2027 1st`) + real trade comps
   - Leaguemate trade-partner scouting dossier (`manager_profile` + `leaguemate_overlap`)
   - Cross-league `Breece Hall` top holder discovery + manager profile
   - Dynasty roster contention vs. rebuild audit (`get_league_info` + `get_league_rosters` + `evaluate_roster`)
   - Weekly/playoff lineup readiness & starter injury audit (`get_lineup` → news on the starters)

3. **[`tests/edge_cases.yaml`](tests/edge_cases.yaml) (8 cases, `< 35000ms` budget):**
   - `"KTC rankings"` natural shorthand alias handling / recovery (`get_rankings`) *[smoke]*
   - A draft pick without a price (`"2031 1st"`) inside `evaluate_trade` (must never count as worth `0`)
   - Pre-kickoff / unplayed weekly stats (`sleeper_weekly_stats` Week 18) & `TEAM_*` aggregate row exclusion
   - Completed Week 1 overall leaders of the current season, excluding `TEAM_*` rows
   - Eliminated / non-existent user roster fallback (`evaluate_roster` error → `get_league_rosters` / `get_league_users`)
   - Late-December (Week 16) news & facts freshness check (`search_facts` / `search_news` stale offseason detection)
   - Out-of-scope breaking news & private RFID GPS telemetry abstention
   - The user's own leagues without a Sleeper token (`get_user_leagues`; the engine lists `sleeper_my_leagues` only with one)

## Adding a New Test Case

Append an entry to `tests/single_tool.yaml`, `tests/multi_hop.yaml`, or `tests/edge_cases.yaml`:

```yaml
- description: "[my_new_case_id] Short human-readable summary"
  metadata:
    id: my_new_case_id
    category: multi_hop # single_tool | multi_hop | edge_case
  vars:
    query: "User-facing fantasy football question..."
    include_user_id: true
    target_league: superflex # superflex | dynasty (or set custom user_context)
  assert:
    - type: javascript
      value: file://assertions/mcp_assertions.js:assertMcpCase
      config:
        category: multi_hop
        must_call:
          - get_league_info
          - evaluate_roster|get_league_rosters # '|' allows valid alternatives
        forbidden_tools:
          - sleeper_create_transaction
        allow_tool_errors: []
        expected_args:
          get_free_agents:
            position: TE
        must_include_any:
          - ["Superflex", "SUPER_FLEX", "2QB"]
    - type: llm-rubric
      transform: file://assertions/judge_transform.js
      value: >
        GROUNDEDNESS: Every stat, trade value, and roster fact matches actual tool output.
        COMPLETENESS & FORMAT FIT: Respects Superflex / PPR / TE Premium and answers every part of the prompt.
```

Then run `make eval-validate` to verify the YAML schema before committing.
