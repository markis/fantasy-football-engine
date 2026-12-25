# MCP Evaluation Suite (`eval/` & `cmd/mcp-eval`)

Repeatable two-layer evaluation suite measuring schema ergonomics, functional contracts, freshness, payload/latency budgets, and end-to-end LLM tool-calling trajectories against a live `fantasy-football-engine` MCP Streamable HTTP endpoint.

## Architecture

- **Layer 1 (`--mode=contract`, zero LLM keys required):**
  1. **Schema & Description Audit (`eval/schema_audit.go`):** Verifies every tool has a non-trivial description (`>25` chars), every input parameter has a description, constrained string parameters (`source`, `position`, `trend_type`, `season_type`, etc.) declare JSON Schema `enum`s or documented valid values, and unconfigured/overlapping tools (`sleeper_my_leagues`, `sleeper_league_transactions`, `sleeper_create_transaction` without `sleeper.token`) are flagged.
  2. **Functional, Edge-Case & Regression Checks (`eval/contract.go`):**
     - Core health: `initialize`, `get_nfl_state`, `get_user_leagues`, `search_players`, `sleeper_scores`.
     - Error ergonomics: `get_rankings({"source": "ktc"})` alias normalization or actionable error listing valid sources.
     - Draft pick edge case: `evaluate_trade` with `"2027 1st"` flags `found: false` and avoids misleading recommendations.
     - Pre-kickoff & player-only stats: `sleeper_weekly_stats` avoids sorting `TEAM_*` aggregates ahead of fantasy players and handles pre-kickoff weeks gracefully.
     - Enrichment: `get_trending_players` returns player names, positions, and teams rather than bare Sleeper IDs.
     - Freshness: `search_facts`, `search_news`, `get_stories`, and `get_study_material` surface recent items (`<=45d`) rather than stale preseason/draft content.
  3. **Latency & Payload Budgets:** Records latency (`ms`) and byte size for every probed tool call (including `leaguemate_overlap` and `get_study_material`), warning above `1500ms` / `12KB` and failing above `3000ms` / `16KB` (configurable).

- **Layer 2 (`--mode=agent` or `--mode=all`, requires `GEMINI_API_KEY`):**
  - Loads 24 realistic fantasy football prompts from `eval/cases.yaml` across `single_tool`, `multi_hop`, and `edge_case` categories.
  - Runs an unassisted LLM tool-calling loop (`eval/agent.go` + `eval/llm.go`, defaulting to `gemini-3-flash-preview` and recording the actual `modelVersion` that answered) passing **only** the MCP server's live `tools/list` names, descriptions, and `inputSchema` (zero hand-written skill prompts) and blocking every tool that does not declare `annotations.readOnlyHint=true`.
  - Scores tool selection recall/precision, `expected_args` accuracy (including JSON Schema defaults), first-try argument validity (`allow_tool_errors` for intentional negative probes), call count, full-body latency, and groundedness/completeness via an LLM-as-a-Judge pass (`eval/judge.go`). Provider/judge failures (`429`, timeouts) are reported separately as `ERROR` and excluded from scored averages.

## Endpoint Resolution

`mcp-eval` and `go test -tags=eval ./eval/...` resolve the target MCP server in order:
1. `--endpoint <url>` CLI flag
2. `MCP_ENDPOINT` environment variable
3. Local dev server probe (`http://127.0.0.1:3102/mcp`, then `http://127.0.0.1:3100/mcp` — verified via `GET /health` `service == "fantasy-football-engine"`)
4. Default remote endpoint: `https://ff-engine.markis.network/mcp`

Optional bearer auth is read from `--auth-token`, `MCP_AUTH_TOKEN`, or `FF_MCP_AUTH_TOKEN`. Pass `--engine-version <tag>` (or `MCP_ENGINE_VERSION`) to record the deployed daemon version alongside `serverInfo.version`.

## Running Locally

```bash
# Layer 1 via Makefile or CLI (no API keys needed; saves JSON report under eval/results/)
make eval
go run ./cmd/mcp-eval --mode=contract

# Layer 1 via go test build tag
MCP_ENDPOINT=https://ff-engine.markis.network/mcp go test -tags=eval -v ./eval/...

# Layer 1 + Layer 2 full trajectory & judge suite
GEMINI_API_KEY=... make eval-agent

# Run a single category or single case in Layer 2
GEMINI_API_KEY=... go run ./cmd/mcp-eval --mode=agent --category=multi_hop
GEMINI_API_KEY=... go run ./cmd/mcp-eval --mode=agent --case=multihop_sf_waiver_add_drop

# Compare against a saved baseline report to spot regressions or improvements
go run ./cmd/mcp-eval --mode=contract --compare eval/results/eval-contract-20261224-120000.json

# Unit tests for the eval harness itself (offline, run by make test)
go test -race ./eval/... ./cmd/mcp-eval/...
```

## Running in CI

- **Offline harness tests:** Run automatically in `make test` (`go test -race ./...`).
- **Contract gate against staging/local compose:**
  ```bash
  MCP_ENDPOINT=http://127.0.0.1:3102/mcp go run ./cmd/mcp-eval --mode=contract --strict
  ```
  `--strict` exits with code `1` if any check/case fails or if `--compare` detects a status regression.

## Adding New Evaluation Cases

Add entries under `cases:` in `eval/cases.yaml` (validated automatically by `TestCasesYAMLValidatesCleanly`):

```yaml
  - id: multihop_example_case
    category: multi_hop # single_tool | multi_hop | edge_case
    prompt: "User-facing fantasy football question..."
    context: "Sleeper user_id: ${USER_ID}, league_id: ${SUPERFLEX_LEAGUE_ID}"
    must_call_tools:
      - get_league_info
      - evaluate_roster|get_league_rosters # '|' allows valid tool alternatives
    forbidden_tools:
      - sleeper_create_transaction
    allow_tool_errors: # optional: tools whose domain errors are expected in negative tests
      - evaluate_roster
    expected_args:
      evaluate_roster:
        superflex: true
    rubric: >
      Short, concrete grading criteria for groundedness and completeness.
```

Available runtime placeholders (resolved automatically from live MCP discovery and config; never commit private IDs):
- `${USER_ID}`, `${USERNAME}`
- `${LEAGUE_ID}`, `${LEAGUE_NAME}`
- `${SUPERFLEX_LEAGUE_ID}`, `${SUPERFLEX_LEAGUE_NAME}`
- `${LEAGUEMATE_USERNAME}`
- `${SAMPLE_PLAYER_ID}`, `${CURRENT_SEASON}`, `${CURRENT_WEEK}`
