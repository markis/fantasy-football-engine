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
  3. **Latency & Payload Budgets:** Records latency (`ms`) and byte size for every probed tool call (including `leaguemate_overlap` and `get_study_material`), warning above `1500ms` / `12KB` and failing above `3000ms` / `16KB` (configurable). `tools/list` has only the latency budget.

- **Layer 2 (`--mode=agent` or `--mode=all`, supports `agentgateway` and `gemini`):**
  - Loads 24 realistic fantasy football prompts from `eval/cases.yaml` across `single_tool`, `multi_hop`, and `edge_case` categories.
  - Runs an unassisted LLM tool-calling loop (`eval/agent.go`, `eval/llm_agentgateway.go`, `eval/llm.go`) passing **only** the MCP server's live `tools/list` names, descriptions, and `inputSchema` (zero hand-written skill prompts) and blocking every tool that does not declare `annotations.readOnlyHint=true`.
  - Supports both **Agent Gateway** (OpenAI-compatible `/chat/completions`, auto-selected with `--gateway-url`, or when `AGENT_GATEWAY_URL` is set without `GEMINI_API_KEY`) and **Gemini** (`GEMINI_API_KEY`, defaulting to `gemini-3-flash-preview`), recording `provider`, `model`, the answering `modelVersion`, and prompt/completion/total token usage. Requests ask for temperature `0`; a gateway model that rejects it runs with its default.
  - Scores tool selection recall/precision, `expected_args` accuracy (an omitted argument counts as its JSON Schema default, an omitted boolean without one as `false`), first-try argument validity (recovering from malformed tool-call JSON to measure self-correction, plus `allow_tool_errors` for intentional negative probes), call count, full-body latency, and groundedness/completeness via an LLM-as-a-Judge pass (`eval/judge.go`). Failures outside the agent are reported separately as `ERROR` and excluded from scored averages: provider and judge errors (`429`, timeouts, a reply that was blocked or cut off by an output limit, which the suite never sets), an MCP server that doesn't answer, and cases whose placeholders discovery could not fill.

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

# Layer 1 via go test build tag (-count=1, or Go may replay a cached result without contacting the server)
MCP_ENDPOINT=https://ff-engine.markis.network/mcp go test -tags=eval -count=1 -v ./eval/...

# Layer 2 via Agent Gateway (auto-selects --provider=agentgateway, unless GEMINI_API_KEY is set too)
AGENT_GATEWAY_URL=https://gateway.example.com \
AGENT_GATEWAY_MODEL=claude-sonnet-4-5 \
  go run ./cmd/mcp-eval --mode=agent

# Optional Agent Gateway Bearer key & custom routing/auth headers (Key=Val,... or JSON)
AGENT_GATEWAY_URL=https://gateway.example.com/v1 \
AGENT_GATEWAY_API_KEY=... \
AGENT_GATEWAY_HEADERS="X-Gateway-Policy=eval,X-Tenant=ff" \
  go run ./cmd/mcp-eval --mode=agent --model=gpt-4o

# Benchmark two candidate models through Agent Gateway using a fixed judge model for fair --compare diffs
AGENT_GATEWAY_URL=https://gateway.example.com \
  go run ./cmd/mcp-eval --mode=agent \
    --provider=agentgateway --model=claude-sonnet-4-5 \
    --judge-provider=agentgateway --judge-model=gpt-4o \
    --out=eval/results/sonnet-baseline.json

AGENT_GATEWAY_URL=https://gateway.example.com \
  go run ./cmd/mcp-eval --mode=agent \
    --provider=agentgateway --model=gemini-2.5-pro \
    --judge-provider=agentgateway --judge-model=gpt-4o \
    --compare=eval/results/sonnet-baseline.json

# Layer 1 + Layer 2 via direct Gemini API
GEMINI_API_KEY=... make eval-agent

# Run a single category or single case in Layer 2
AGENT_GATEWAY_URL=https://gateway.example.com AGENT_GATEWAY_MODEL=gpt-4o \
  go run ./cmd/mcp-eval --mode=agent --category=multi_hop
AGENT_GATEWAY_URL=https://gateway.example.com AGENT_GATEWAY_MODEL=gpt-4o \
  go run ./cmd/mcp-eval --mode=agent --case=multihop_sf_waiver_add_drop

# Compare against a saved baseline report to spot regressions or improvements
go run ./cmd/mcp-eval --mode=contract --compare eval/results/eval-contract-20261224-120000.json

# Unit tests for the eval harness itself (offline, run by make test)
go test -race ./eval/... ./cmd/mcp-eval/...
```

An interrupted run exits with code `1`. The Layer 2 cases that finished are saved under `--out-dir`, never to `--out`, which may be a baseline.

## Running in CI

- **Offline harness tests:** Run automatically in `make test` (`go test -race ./...`).
- **Contract gate against staging/local compose:**
  ```bash
  MCP_ENDPOINT=http://127.0.0.1:3102/mcp go run ./cmd/mcp-eval --mode=contract --strict
  ```
  `--strict` exits with code `1` if any check/case fails or if `--compare` detects a status regression or a missing check/case. With `--case` or `--category`, only the baseline cases that the filter selects are compared. Changes between `FAIL` and `ERROR` are listed as `[CHANGED]`.

## Adding New Evaluation Cases

Add entries under `cases:` in `eval/cases.yaml` (an unknown key is an error; validated automatically by `TestCasesYAMLValidatesAndMatchesDocumentedTools`):

```yaml
  - id: multihop_example_case
    category: multi_hop # single_tool | multi_hop | edge_case
    prompt: "User-facing fantasy football question..."
    context: "Sleeper user_id: ${USER_ID}, league_id: ${SUPERFLEX_LEAGUE_ID}"
    must_call_tools:
      - get_league_info # a failed call counts only if allow_tool_errors expects it
      - evaluate_roster|get_league_rosters # '|' allows valid tool alternatives
    forbidden_tools:
      - sleeper_create_transaction
    allow_tool_errors: # optional: tools whose domain errors are expected in negative tests
      - evaluate_roster
    expected_args: # only values that a correct call can't leave out
      get_league_info:
        league_id: ${SUPERFLEX_LEAGUE_ID}
      get_rankings:
        any_of: # optional: one of these alternatives must match
          - source: KeepTradeCut
          - market: 0
    rubric: >
      Short, concrete grading criteria for groundedness and completeness.
```

Available runtime placeholders (resolved automatically from live MCP discovery and config; never commit private IDs). A case that uses one without a discovered value is not run and reported as `ERROR`:
- `${USER_ID}`, `${USERNAME}`
- `${LEAGUE_ID}`, `${LEAGUE_NAME}`
- `${SUPERFLEX_LEAGUE_ID}`, `${SUPERFLEX_LEAGUE_NAME}`
- `${LEAGUEMATE_USERNAME}`
- `${SAMPLE_PLAYER_ID}`, `${CURRENT_SEASON}`, `${CURRENT_WEEK}`
