#!/usr/bin/env node
// Launcher for Promptfoo MCP evaluations:
// 1. Loads .env files (repo root + eval/.env) without overwriting exported env vars.
// 2. Resolves MCP_ENDPOINT from the env, else from a local engine on :3102/:3100.
// 3. Auto-discovers SLEEPER_USER_ID, active dynasty/Superflex league IDs, and a leaguemate username
//    from the live MCP server when omitted so private IDs never need to be committed.
// 4. Selects active providers (--filter-providers) and judge defaults from configured credentials.

import { execFileSync, spawn } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { normalizeGatewayChatUrl } from '../providers/mcp_agent_provider.mjs';
import { BASELINE_FILE, differentSettings, isWorse, needsMoreRuns, recordedRate } from './baseline.mjs';

const SCRIPT_DIR = path.dirname(fileURLToPath(import.meta.url));
const PF_DIR = path.resolve(SCRIPT_DIR, '..');
// eval/scripts -> eval -> repo root. The git SHA in the artifact names and the
// repo-root .env are both resolved from here.
const REPO_ROOT = path.resolve(PF_DIR, '..');
// Pinned to match eval/README.md; override with PF_PROMPTFOO_VERSION.
const PROMPTFOO_VERSION = process.env.PF_PROMPTFOO_VERSION || '0.128.0';
const DEFAULT_FLAKY_RUNS = 10;
const RESULTS_DIR = path.join(PF_DIR, 'results');
// promptfoo's ResultFailureReason: 1 is a failed assertion, which sets row.error too.
const FAILURE_REASON_ERROR = 2;

function gitShortSha() {
  try {
    return execFileSync('git', ['rev-parse', '--short', 'HEAD'], { cwd: REPO_ROOT, encoding: 'utf8' }).trim();
  } catch {
    return 'unknown';
  }
}

// engineCommit returns the commit at the end of an engine's version, such as
// "v1.10.0+<commit>" or only "<commit>", or null if it names none, as "dev".
export function engineCommit(version) {
  return /(?:^|\+)([0-9a-f]{7,40})$/.exec(version ?? '')?.[1] ?? null;
}

// The results are those of the running engine, which need not have the code of this
// checkout. Returns what to say about that, or null if both are the same commit.
function engineBuildWarning(version, harnessSha) {
  const commit = engineCommit(version);
  if (!commit) {
    return `the engine reports version ${JSON.stringify(version ?? '')}, which names no commit, so the results cannot be tied to a build.`;
  }
  if (commit.startsWith(harnessSha)) {
    return null;
  }
  return `the engine was built from ${commit.slice(0, 7)}, this checkout is ${harnessSha}: a change that only one of them has does not show in the results.`;
}

// A filename-safe stamp: 20261225T235959Z.
function utcStamp(date = new Date()) {
  return date.toISOString().replace(/[-:]/g, '').replace(/\.\d{3}Z$/, 'Z');
}

function runSlug(env) {
  const model = env.AGENT_GATEWAY_MODEL || env.GEMINI_MODEL || 'agent-default';
  return String(model).replace(/[^A-Za-z0-9._-]+/g, '-').replace(/^-+|-+$/g, '') || 'run';
}

// The artifact has to explain itself without the shell that produced it: two
// runs with different judges or models must not look alike.
function buildRunContext(env, settings) {
  return {
    generatedAt: new Date().toISOString(),
    model: env.AGENT_GATEWAY_MODEL || env.GEMINI_MODEL || '',
    judgeModel: env.JUDGE_MODEL,
    judgeEvidenceChars: {
      perCall: env.PF_JUDGE_MAX_PER_CALL_CHARS || 'default',
      total: env.PF_JUDGE_MAX_TOTAL_CHARS || 'default',
    },
    promptfooVersion: PROMPTFOO_VERSION,
    gitSha: gitShortSha(),
    engineVersion: settings.engineVersion,
    engineCommit: engineCommit(settings.engineVersion),
    mcpEndpoint: env.MCP_ENDPOINT,
    configFile: settings.configFile,
    providerFilter: settings.providerFilter || 'all',
    smoke: Boolean(settings.isSmoke),
    filtered: Boolean(settings.isSmoke || settings.isFiltered),
    run: settings.run,
    runs: settings.runs,
    multiTurn: (env.PF_MULTI_TURN ?? '1') !== '0',
    maxTurns: Number(env.PF_MAX_TURNS || 10),
  };
}

// annotateArtifact embeds the run context and returns the parsed result. There is
// no file when promptfoo crashed before it wrote its results.
function annotateArtifact(file, context) {
  if (!fs.existsSync(file)) {
    return null;
  }
  const data = JSON.parse(fs.readFileSync(file, 'utf8'));
  data.runContext = context;
  fs.writeFileSync(file, JSON.stringify(data, null, 2));
  return data;
}

// summarizeRuns turns N artifacts into a pass rate per case and provider, so a 2/3
// flake is not reported as a coin flip. It also lists the turns and prompt tokens of
// each run, or null for one that did not report them.
export function summarizeRuns(artifacts) {
  const byCase = new Map();
  for (const data of artifacts) {
    if (!data) {
      continue;
    }
    for (const row of data?.results?.results ?? []) {
      const id =
        row?.testCase?.metadata?.id ||
        row?.testCase?.description ||
        row?.description ||
        `test ${row?.testIdx ?? '?'}`;
      // Both agent-mode providers have the same id (their file), so the label has
      // to tell them apart.
      const provider = row?.provider?.label || row?.provider?.id;
      const key = JSON.stringify([id, provider]);
      const entry = byCase.get(key) || {
        id,
        ...(provider && { provider }),
        passes: 0,
        runs: 0,
        errors: 0,
        turns: [],
        promptTokens: [],
      };
      entry.runs += 1;
      entry.turns.push(row?.response?.metadata?.turns ?? null);
      entry.promptTokens.push(row?.response?.tokenUsage?.prompt ?? null);
      if (row?.success) {
        entry.passes += 1;
      } else if (row?.failureReason === FAILURE_REASON_ERROR) {
        entry.errors += 1;
      }
      byCase.set(key, entry);
    }
  }
  return [...byCase.values()]
    .map((entry) => ({ ...entry, passRate: entry.runs ? entry.passes / entry.runs : 0 }))
    .sort((a, b) => a.id.localeCompare(b.id) || (a.provider ?? '').localeCompare(b.provider ?? ''));
}

// effort is what the runs of a case took, such as "3-5 turns, 24k-51k prompt tokens".
// It leaves out what no run reported.
function effort({ turns, promptTokens }) {
  const range = (values, unit, format = String) => {
    const known = values.filter((value) => value !== null);
    if (known.length === 0) {
      return [];
    }
    const ends = [Math.min(...known), Math.max(...known)].map(format);
    return [`${[...new Set(ends)].join('-')} ${unit}`];
  };
  return [
    ...range(turns, 'turns'),
    ...range(promptTokens, 'prompt tokens', (tokens) => `${Math.round(tokens / 1000)}k`),
  ].join(', ');
}

// CASE_FILTER matches the options that make promptfoo run other cases than all of the
// suite: each --filter-* but those that choose providers, other tests, and what goes on
// with an earlier evaluation. -n is --filter-first-n and -t is --tests, also with their
// value attached (-n3). -v is not here, because promptfoo takes it as --verbose.
const CASE_FILTER = /^(-[nt]|--(filter-(?!(providers|targets)(=|$))|(tests|vars|resume|retry-errors)(=|$)))/;

export function hasCaseFilter(args) {
  return args.some((arg) => CASE_FILTER.test(arg));
}

function cliOption(args, names) {
  for (let i = args.length - 1; i >= 0; i--) {
    for (const name of names) {
      if (args[i] === name && i + 1 < args.length) {
        return args[i + 1];
      }
      if (args[i].startsWith(`${name}=`)) {
        return args[i].slice(name.length + 1);
      }
    }
  }
  return '';
}

// failingCases are the cases that are worse than their baseline. One without a baseline
// has to pass at least once: a 2/3 has to be visible as a flake, not absorbed into a
// verdict.
export function failingCases(cases, baseline) {
  return cases.filter((entry) => {
    const before = recordedRate(baseline, entry);
    return before && entry.errors < entry.runs ? isWorse(before, entry) : entry.passes === 0;
  });
}

const providersOf = (cases) => new Set(cases.map(({ provider }) => provider));

// missingBaselineCases returns the baseline entries of the providers in cases that never
// appeared there. The provider filter cannot tell which providers these are: promptfoo
// also tries it on their ids, which the baseline does not have. An entry of a provider
// that did not run is not missing, and neither is one of another model, which the
// provider's name has in it.
export function missingBaselineCases(cases, baseline) {
  const ran = providersOf(cases);
  return (baseline?.cases ?? []).filter((before) => ran.has(before.provider) && !recordedRate({ cases }, before));
}

// readBaseline returns the recorded rates, or null if there are none that these cases,
// from a run with these settings, can be compared with.
function readBaseline(context, cases) {
  if (!fs.existsSync(BASELINE_FILE)) {
    return null;
  }
  const baseline = JSON.parse(fs.readFileSync(BASELINE_FILE, 'utf8'));
  const { engineVersion, generatedAt } = baseline.runContext;
  const recorded = `the baseline of ${generatedAt.slice(0, 10)}, engine ${engineVersion}`;
  if (context.smoke || context.filtered) {
    console.log(`[eval] Not compared with ${recorded}: this run filtered the cases.`);
    return null;
  }
  const different = differentSettings(baseline.runContext, context);
  if (different.length > 0) {
    console.log(`[eval] Not compared with ${recorded}: it has another ${different.join(', ')}.`);
    return null;
  }
  const ran = providersOf(cases);
  if (ran.size > 0 && !baseline.cases.some(({ provider }) => ran.has(provider))) {
    console.log(`[eval] Not compared with ${recorded}: it has no rates of ${[...ran].join(', ')}.`);
    return null;
  }
  console.log(`[eval] Compared with ${recorded}.`);
  return baseline;
}

// caseLine is what the console shows about the runs of a case.
function caseLine(entry, baseline) {
  const describe = (rate) => {
    const took = effort(rate);
    return took ? `: ${took}` : '';
  };
  const rate = `${String(entry.passes).padStart(2)}/${entry.runs}`;
  const pct = `${String(Math.round(entry.passRate * 100)).padStart(3)}%`;
  const provider = entry.provider ? ` [${entry.provider}]` : '';
  const before = recordedRate(baseline, entry);
  const notes = [];
  if (before) {
    notes.push(`${before.passes}/${before.runs} in the baseline${describe(before)}`);
  }
  if (failingCases([entry], baseline).length > 0) {
    notes.push(before ? 'worse than the baseline' : 'fails every run');
  } else if (entry.passes < entry.runs) {
    notes.push(entry.passes === 0 ? 'fails every run' : 'flaky');
  }
  if (entry.errors) {
    notes.push(`${entry.errors} run${entry.errors === 1 ? '' : 's'} errored`);
  }
  return `  ${rate} ${pct}  ${[`${entry.id}${provider}${describe(entry)}`, ...notes].join(' | ')}`;
}

// hasIncompleteRun reports a run with no results, or with fewer than the fullest
// run: promptfoo crashed or stopped early, so the rates miss some of its cases.
export function hasIncompleteRun(artifacts) {
  const rows = artifacts.map((data) => data?.results?.results?.length ?? 0);
  const fullest = Math.max(1, ...rows);
  return rows.some((count) => count < fullest);
}

function runPromptfoo(pfArgs, env) {
  return new Promise((resolve) => {
    const child = spawn('npx', pfArgs, { cwd: PF_DIR, env, stdio: 'inherit' });
    child.on('error', () => resolve(1));
    child.on('exit', (code, signal) => {
      if (signal) {
        process.kill(process.pid, signal);
        return;
      }
      resolve(code ?? 1);
    });
  });
}

function loadDotEnvFile(filePath, targetEnv) {
  if (!fs.existsSync(filePath)) {
    return;
  }
  const lines = fs.readFileSync(filePath, 'utf8').split(/\r?\n/);
  for (const rawLine of lines) {
    const line = rawLine.trim();
    if (!line || line.startsWith('#')) {
      continue;
    }
    const eqIdx = line.indexOf('=');
    if (eqIdx <= 0) {
      continue;
    }
    const key = line.slice(0, eqIdx).trim();
    let val = line.slice(eqIdx + 1).trim();
    if (
      (val.startsWith('"') && val.endsWith('"')) ||
      (val.startsWith("'") && val.endsWith("'"))
    ) {
      val = val.slice(1, -1);
    }
    // A blank value means "not set": it must not hide the same key in the other file.
    if (key && val && targetEnv[key] === undefined) {
      targetEnv[key] = val;
    }
  }
}

// Base URL for clients that append only /chat/completions: the judge and Promptfoo's openai:chat.
function gatewayBaseUrl(rawUrl) {
  const url = new URL(normalizeGatewayChatUrl(rawUrl));
  url.pathname = url.pathname.replace(/\/chat\/completions$/, '');
  return url.toString();
}

async function isFfEngineHealthOk(baseOrigin) {
  try {
    const res = await fetch(`${baseOrigin}/health`, {
      signal: AbortSignal.timeout(1500),
    });
    if (!res.ok) {
      return false;
    }
    const data = await res.json();
    return data?.service === 'fantasy-football-engine';
  } catch {
    return false;
  }
}

async function resolveMcpEndpoint(env) {
  if (env.MCP_ENDPOINT?.trim()) {
    return env.MCP_ENDPOINT.trim();
  }
  for (const port of [3102, 3100]) {
    const origin = `http://127.0.0.1:${port}`;
    if (await isFfEngineHealthOk(origin)) {
      return `${origin}/mcp`;
    }
  }
  console.error(
    [
      '[eval] MCP_ENDPOINT is not set and no engine answered on :3102 or :3100.',
      '',
      'Start the engine, or point at one explicitly:',
      '  kubectl -n fantasy-football port-forward svc/fantasy-football-engine 3100:3100 &',
      '  export MCP_ENDPOINT=http://127.0.0.1:3100/mcp',
      '',
      'If the server enables mcpAuthToken, also set MCP_AUTH_TOKEN (or FF_MCP_AUTH_TOKEN).',
    ].join('\n'),
  );
  process.exit(1);
}

async function mcpRpc(endpoint, authToken, id, method, params = {}) {
  const headers = {
    'Content-Type': 'application/json',
    Accept: 'application/json',
  };
  if (authToken) {
    headers.Authorization = `Bearer ${authToken}`;
  }
  const res = await fetch(endpoint, {
    method: 'POST',
    headers,
    body: JSON.stringify({ jsonrpc: '2.0', id, method, params }),
    signal: AbortSignal.timeout(10000),
  });
  if (!res.ok) {
    throw new Error(`MCP HTTP ${res.status}`);
  }
  const payload = await res.json();
  if (payload.error) {
    throw new Error(payload.error.message || 'MCP RPC error');
  }
  return payload.result;
}

// Fails fast with something actionable instead of letting every provider call
// error out one by one. Returns the number of tools and the version that the
// engine reports.
async function assertMcpReachable(endpoint, authToken) {
  try {
    const { serverInfo } = await mcpRpc(endpoint, authToken, 1, 'initialize', {
      protocolVersion: '2025-03-26',
      capabilities: {},
      clientInfo: { name: 'promptfoo-ff-preflight', version: '1.0.0' },
    });
    const list = await mcpRpc(endpoint, authToken, 2, 'tools/list', {});
    const count = Array.isArray(list?.tools) ? list.tools.length : 0;
    if (count === 0) {
      throw new Error('server exposed no tools');
    }
    return { toolCount: count, engineVersion: serverInfo?.version };
  } catch (err) {
    const detail = err instanceof Error ? err.message : String(err);
    console.error(
      [
        `[eval] MCP endpoint is not reachable: ${endpoint}`,
        `          ${detail}`,
        '',
        'Nothing was run. The engine is not reachable at that endpoint.',
        'Start it (or set MCP_ENDPOINT to where it runs), for example:',
        '  kubectl -n fantasy-football port-forward svc/fantasy-football-engine 3100:3100 &',
        '  export MCP_ENDPOINT=http://127.0.0.1:3100/mcp',
        '',
        'If the server enables mcpAuthToken, also set MCP_AUTH_TOKEN (or FF_MCP_AUTH_TOKEN).',
      ].join('\n'),
    );
    process.exit(1);
  }
}

async function callMcpToolJson(endpoint, authToken, id, name, args = {}) {
  const result = await mcpRpc(endpoint, authToken, id, 'tools/call', {
    name,
    arguments: args,
  });
  if (result?.isError) {
    return null;
  }
  const text = result?.content?.[0]?.text;
  if (typeof text !== 'string' || !text.trim()) {
    return null;
  }
  try {
    return JSON.parse(text);
  } catch {
    return null;
  }
}

function isSuperflexPositions(positions) {
  if (!Array.isArray(positions)) {
    return false;
  }
  let qbSlots = 0;
  for (const pos of positions) {
    const upper = String(pos || '').toUpperCase();
    if (upper === 'QB' || upper === 'SUPER_FLEX') {
      qbSlots += 1;
    }
  }
  return qbSlots >= 2;
}

function userOwnsActiveRoster(rosters, userId) {
  if (!Array.isArray(rosters)) {
    return false;
  }
  return rosters.some((roster) => {
    const isOwner =
      String(roster?.owner_id || '') === userId ||
      (Array.isArray(roster?.co_owners) &&
        roster.co_owners.some((co) => String(co || '').trim() === userId));
    return isOwner && Array.isArray(roster?.players) && roster.players.length > 0;
  });
}

async function discoverMcpContext(endpoint, env) {
  const authToken = (env.MCP_AUTH_TOKEN || env.FF_MCP_AUTH_TOKEN || '').trim();
  let rpcId = 1;
  try {
    await mcpRpc(endpoint, authToken, rpcId++, 'initialize', {
      protocolVersion: '2025-03-26',
      capabilities: {},
      clientInfo: { name: 'promptfoo-ff-discovery', version: '1.0.0' },
    });
    const listRes = await mcpRpc(endpoint, authToken, rpcId++, 'tools/list', {});
    const tools = Array.isArray(listRes?.tools) ? listRes.tools : [];

    if (!env.SLEEPER_USER_ID) {
      const evalRosterTool = tools.find((t) => t.name === 'evaluate_roster');
      const defaultUid = evalRosterTool?.inputSchema?.properties?.user_id?.default;
      if (defaultUid) {
        env.SLEEPER_USER_ID = String(defaultUid).trim();
      }
    }

    if (!env.SLEEPER_USER_ID) {
      return;
    }

    const needLeagues =
      !env.EVAL_LEAGUE_ID || !env.EVAL_SUPERFLEX_LEAGUE_ID || !env.EVAL_LEAGUEMATE_USERNAME;
    if (!needLeagues) {
      return;
    }

    const leagues = await callMcpToolJson(endpoint, authToken, rpcId++, 'get_user_leagues', {
      user_id: env.SLEEPER_USER_ID,
    });
    if (!Array.isArray(leagues) || leagues.length === 0) {
      return;
    }

    // Prefer dynasty (settings.type === 2) leagues where the user has non-empty roster players.
    const sorted = [...leagues].sort((a, b) => {
      const aDynasty = Number(a?.settings?.type) === 2 ? 1 : 0;
      const bDynasty = Number(b?.settings?.type) === 2 ? 1 : 0;
      return bDynasty - aDynasty;
    });

    for (const lg of sorted) {
      const lid = String(lg?.league_id || '');
      if (!lid) {
        continue;
      }
      const sf = isSuperflexPositions(lg?.roster_positions);
      if (env.EVAL_LEAGUE_ID && (!sf || env.EVAL_SUPERFLEX_LEAGUE_ID)) {
        continue;
      }
      const rosters = await callMcpToolJson(endpoint, authToken, rpcId++, 'get_league_rosters', {
        league_id: lid,
      });
      if (!userOwnsActiveRoster(rosters, env.SLEEPER_USER_ID)) {
        continue;
      }
      if (!env.EVAL_LEAGUE_ID) {
        env.EVAL_LEAGUE_ID = lid;
        env.EVAL_LEAGUE_NAME = String(lg?.name || '');
      }
      if (sf && !env.EVAL_SUPERFLEX_LEAGUE_ID) {
        env.EVAL_SUPERFLEX_LEAGUE_ID = lid;
        env.EVAL_SUPERFLEX_LEAGUE_NAME = String(lg?.name || '');
      }
      if (env.EVAL_LEAGUE_ID && env.EVAL_SUPERFLEX_LEAGUE_ID) {
        break;
      }
    }

    if (!env.EVAL_SUPERFLEX_LEAGUE_ID && env.EVAL_LEAGUE_ID) {
      env.EVAL_SUPERFLEX_LEAGUE_ID = env.EVAL_LEAGUE_ID;
      env.EVAL_SUPERFLEX_LEAGUE_NAME = env.EVAL_LEAGUE_NAME || '';
    }

    if (!env.EVAL_LEAGUEMATE_USERNAME && env.EVAL_LEAGUE_ID) {
      const users = await callMcpToolJson(endpoint, authToken, rpcId++, 'get_league_users', {
        league_id: env.EVAL_LEAGUE_ID,
      });
      if (Array.isArray(users)) {
        const mate = users.find(
          (u) =>
            u?.user_id &&
            String(u.user_id) !== env.SLEEPER_USER_ID &&
            (u.username || u.display_name),
        );
        if (mate) {
          env.EVAL_LEAGUEMATE_USERNAME = String(mate.username || mate.display_name);
        }
      }
    }
  } catch (err) {
    console.warn(
      `[eval] Warning: live MCP context discovery skipped (${err instanceof Error ? err.message : String(err)})`,
    );
  }
}

async function main() {
  const rawArgs = process.argv.slice(2);
  const isSmoke = rawArgs.includes('--smoke');
  const forwardedArgs = rawArgs.filter((arg) => arg !== '--smoke');
  const isFiltered = isSmoke || hasCaseFilter(forwardedArgs);

  const env = { ...process.env };
  loadDotEnvFile(path.join(PF_DIR, '.env'), env);
  loadDotEnvFile(path.join(REPO_ROOT, '.env'), env);

  env.MCP_ENDPOINT = await resolveMcpEndpoint(env);

  const hasGateway = Boolean(env.AGENT_GATEWAY_URL?.trim());
  const hasGemini = Boolean(env.GEMINI_API_KEY?.trim() || env.GOOGLE_API_KEY?.trim());

  if (!hasGateway && !hasGemini) {
    console.error(
      [
        '[eval] Missing LLM provider credentials.',
        'Set at least one of the following (in environment or eval/.env):',
        '  1. Agent Gateway: AGENT_GATEWAY_URL=https://... and AGENT_GATEWAY_MODEL=<model>',
        '  2. Direct Gemini: GEMINI_API_KEY=...',
        '  (Set BOTH to compare Agent Gateway and Gemini side-by-side in `make eval-view`.)',
      ].join('\n'),
    );
    process.exit(1);
  }

  // Configure consistent judge defaults. The judge must be an alias that
  // actually exists on the configured endpoint — the old `gpt-4o` default is
  // not served by the Agent Gateway, so default to the candidate model instead.
  env.JUDGE_MAX_TOKENS = env.JUDGE_MAX_TOKENS || '2048';
  env.JUDGE_RESPONSE_FORMAT = env.JUDGE_RESPONSE_FORMAT || 'json_object';
  env.JUDGE_REASONING_EFFORT = env.JUDGE_REASONING_EFFORT || 'low';
  if (!env.JUDGE_API_BASE_URL) {
    if (hasGateway) {
      env.JUDGE_API_BASE_URL = gatewayBaseUrl(env.AGENT_GATEWAY_URL);
      env.JUDGE_API_KEY_ENVAR = env.JUDGE_API_KEY_ENVAR || 'AGENT_GATEWAY_API_KEY';
      env.JUDGE_MODEL = env.JUDGE_MODEL || env.AGENT_GATEWAY_MODEL || 'agent-default';
    } else {
      env.JUDGE_API_BASE_URL = 'https://generativelanguage.googleapis.com/v1beta/openai';
      env.JUDGE_API_KEY_ENVAR = env.GEMINI_API_KEY ? 'GEMINI_API_KEY' : 'GOOGLE_API_KEY';
      env.JUDGE_MODEL = env.JUDGE_MODEL || 'gemini-3.5-flash-lite';
    }
  }
  env.JUDGE_MODEL =
    env.JUDGE_MODEL || (hasGateway ? env.AGENT_GATEWAY_MODEL || 'agent-default' : 'gemini-3.5-flash-lite');

  const { toolCount, engineVersion } = await assertMcpReachable(
    env.MCP_ENDPOINT,
    (env.MCP_AUTH_TOKEN || env.FF_MCP_AUTH_TOKEN || '').trim(),
  );
  console.log(`[eval] MCP preflight ok (${toolCount} tools, engine ${engineVersion})`);
  const buildWarning = engineBuildWarning(engineVersion, gitShortSha());
  if (buildWarning) {
    console.warn(`[eval] Warning: ${buildWarning}`);
  }

  await discoverMcpContext(env.MCP_ENDPOINT, env);

  const useMultiTurn = (env.PF_MULTI_TURN ?? '1') !== '0';
  const configFile = useMultiTurn ? 'promptfooconfig.agent.yaml' : 'promptfooconfig.yaml';
  if (!useMultiTurn && hasGateway) {
    env.AGENT_GATEWAY_URL = gatewayBaseUrl(env.AGENT_GATEWAY_URL);
  }

  const cliProviderFilter = cliOption(forwardedArgs, ['--filter-providers', '--filter-targets']);
  let providerFilter = cliProviderFilter || env.PF_FILTER_PROVIDERS?.trim() || '';
  if (!providerFilter && !(hasGateway && hasGemini)) {
    providerFilter = hasGateway ? '^agentgateway:' : '^gemini:';
  }

  const pfArgs = ['--yes', `promptfoo@${PROMPTFOO_VERSION}`, 'eval', '-c', configFile];
  if (isSmoke) {
    pfArgs.push('--filter-metadata', 'smoke=true');
  }
  if (
    providerFilter &&
    !forwardedArgs.includes('--filter-providers') &&
    !forwardedArgs.includes('--filter-targets')
  ) {
    pfArgs.push('--filter-providers', providerFilter);
  }
  pfArgs.push(...forwardedArgs);

  console.log(
    `[eval] Endpoint=${env.MCP_ENDPOINT} | Config=${configFile} | Judge=${env.JUDGE_MODEL} (max_tokens=${env.JUDGE_MAX_TOKENS}) | Filter=${providerFilter || 'all (side-by-side)'} | Smoke=${isSmoke}`,
  );

  // Every run gets its own file. `--output` on the command line wins over the
  // config's outputPath, so two runs can no longer destroy each other.
  const runs = Math.max(1, Math.floor(Number(env.PF_RUNS || 1)) || 1);
  const flakyRuns = Math.floor(Number(env.PF_FLAKY_RUNS || DEFAULT_FLAKY_RUNS)) || 0;
  const externalOutput = forwardedArgs.some((arg) => arg === '--output' || arg.startsWith('--output='));
  if (externalOutput) {
    console.log('[eval] --output was passed through: per-run artifacts and metadata are skipped.');
  }
  fs.mkdirSync(RESULTS_DIR, { recursive: true });
  const stamp = utcStamp();
  const slug = runSlug(env);
  const contextOf = (run) =>
    buildRunContext(env, { engineVersion, configFile, providerFilter, isSmoke, isFiltered, run, runs });
  const artifacts = [];
  const artifactPaths = [];
  let anyRunFailed = false;

  const runSuite = async (run, filter = []) => {
    const baseName = `${slug}-${gitShortSha()}-${stamp}${runs > 1 ? `-r${run}` : ''}`;
    const artifactRel = path.join('results', `${baseName}.json`);
    const artifactPath = path.join(PF_DIR, artifactRel);
    if (filter.length > 0) {
      console.log(`[eval] Run ${run} of the unclear cases -> ${artifactRel}`);
    } else if (runs > 1) {
      console.log(`[eval] Run ${run}/${runs} -> ${artifactRel}`);
    } else {
      console.log(`[eval] Artifact -> ${artifactRel}`);
    }
    const args = [...pfArgs, ...filter];
    if (!externalOutput) {
      args.push('--output', artifactRel);
    }
    if (runs > 1) {
      // A repeat that replays cached answers measures nothing.
      args.push('--no-cache');
    }
    const code = await runPromptfoo(args, env);
    anyRunFailed = anyRunFailed || code !== 0;

    if (externalOutput) {
      return null;
    }
    const data = annotateArtifact(artifactPath, { ...contextOf(run), filtered: isFiltered || filter.length > 0 });
    artifactPaths.push(artifactPath);
    if (data && filter.length === 0) {
      fs.copyFileSync(artifactPath, path.join(RESULTS_DIR, 'latest.json'));
    }
    return data;
  };

  for (let run = 1; run <= runs; run++) {
    artifacts.push(await runSuite(run));
  }

  let cases = null;
  let baseline = null;
  let incomplete = false;
  if (!externalOutput && runs > 1) {
    const measured = summarizeRuns(artifacts);
    baseline = readBaseline(contextOf(null), measured);
    // A few runs do not tell the rate of a case that flips, so those run again.
    const unclear = measured.filter((entry) => needsMoreRuns(recordedRate(baseline, entry), entry));
    const ids = [...new Set(unclear.map(({ id }) => id))];
    const more = [];
    incomplete = hasIncompleteRun(artifacts);
    if (!incomplete && ids.length > 0 && flakyRuns > runs) {
      console.log(`[eval] ${runs} runs do not settle these cases, so they get ${flakyRuns - runs} more runs: ${ids.join(', ')}`);
      // The description of each case starts with its id in brackets.
      const filter = ['--filter-pattern', `\\[(${ids.join('|')})\\]`];
      for (let run = runs + 1; run <= flakyRuns; run++) {
        more.push(await runSuite(run, filter));
      }
      incomplete = hasIncompleteRun(more);
    }
    cases = summarizeRuns([...artifacts, ...more]);
    const ratesPath = path.join(RESULTS_DIR, `${slug}-${gitShortSha()}-${stamp}-rates.json`);
    fs.writeFileSync(
      ratesPath,
      JSON.stringify(
        {
          runContext: contextOf(null),
          complete: !incomplete,
          artifacts: artifactPaths.map((file) => path.relative(PF_DIR, file)),
          cases,
        },
        null,
        2,
      ),
    );
    console.log(`[eval] Pass rates (${path.relative(PF_DIR, ratesPath)}):`);
    for (const entry of cases) {
      console.log(caseLine(entry, baseline));
    }
  }

  // With repeats, a flake is a measurement, not a failure: only a case that is worse
  // than its baseline (or passes none of its runs, without one), a case of the baseline
  // that did not run, or an incomplete run fails the suite. Otherwise sampling noise
  // gates every PR.
  let failed = anyRunFailed;
  if (cases) {
    const missing = missingBaselineCases(cases, baseline);
    failed = incomplete || failingCases(cases, baseline).length > 0 || missing.length > 0;
    if (incomplete) {
      console.error('[eval] At least one run wrote no results, or fewer than the others; treating the suite as failed.');
    }
    if (missing.length > 0) {
      const names = missing.map((entry) => (entry.provider ? `${entry.id} [${entry.provider}]` : entry.id));
      console.error(`[eval] Missing from this run, though in the baseline: ${names.join(', ')}`);
    }
    if (!failed && anyRunFailed) {
      console.log(
        `[eval] One or more runs exited non-zero, but ${baseline ? 'no case is worse than its baseline' : 'every case passed at least one run'}: reported as a rate.`,
      );
    }
  }

  process.exit(failed ? 1 : 0);
}

if (process.argv[1] && path.resolve(process.argv[1]) === fileURLToPath(import.meta.url)) {
  await main();
}

export { REPO_ROOT, utcStamp, runSlug };
