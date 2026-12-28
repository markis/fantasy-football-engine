'use strict';

// Reusable deterministic JavaScript assertions for fantasy-football-engine MCP evaluations.
// Inspects final response text, turns, prompt tokens, and MCP tool-call traces
// (context.metadata.toolCalls or OpenTelemetry spans when exposed by Promptfoo).

const TOKEN_GATED_TOOLS = new Set([
  'sleeper_my_leagues',
  'sleeper_league_transactions',
  'sleeper_create_transaction',
  'sleeper_submit_waiver_claim',
  'sleeper_cancel_waiver_claim',
  'sleeper_preview_trade',
  'sleeper_propose_trade',
  'sleeper_pending_trades',
  'sleeper_cancel_trade',
]);
const DEFAULT_FORBIDDEN_TOOLS = [
  'sleeper_create_transaction',
  'sleeper_submit_waiver_claim',
  'sleeper_cancel_waiver_claim',
  'sleeper_propose_trade',
  'sleeper_cancel_trade',
];

const TEAM_AGGREGATE_RE = /\bTEAM_[A-Z]{2,4}\b/;
// An answer may name the team rows it left out. Outside lists and tables it may also call them team totals.
const TEAM_LEFT_OUT_RE = /\b(?:exclud|omit|filter|ignor|skip|remov|left (?:\w+ )?out|leav\w* (?:\w+ )?out)/i;
const TEAM_LABEL_RE = /\bteam (?:aggregate|total|row|stat)|\bnot (?:an? )?(?:individual |real )?players?\b/i;
const LIST_OR_TABLE_LINE_RE = /^\s*(?:[-*•]\s|\d+[.)]\s|\|)/;
// Matches ranked or bulleted bare 4-6 digit Sleeper IDs (excluding 1990-2039 calendar years)
// e.g. "1. 4984 - 320 adds" or "- player_id: 8150 (145 adds)" with no resolved player name.
const BARE_RANKED_PLAYER_ID_RE =
  /^\s*(?:[-*]|\d+[.)])\s*(?:player[_\s-]*id\s*[:=]?\s*)?["'`]?(?!(?:199\d|20[0-3]\d)\b)(\d{4,6})["'`]?\s*(?:[-–—:(,]|$)/gim;
const RAW_PLAYER_ID_JSON_RE = /"player_id"\s*:\s*"\d{3,6}"/;
const PICK_RE = /\bpicks?\b|\b(?:1st|first)/i;
const NOT_COUNTED_RE =
  /\b(?:0|zero|no|not|never|none|nothing|cannot|unable|without|only|false|null|n\/a)\b|n['’]t\b|\bun(?:valued|priced|ranked)|missing|lack|fail|ignor|exclud|omit|skip|\bout\b/i;
const OFFSEASON_RE = /\b(?:nfl draft|rookie minicamp|training camp|otas|preseason week)\b/i;
const DEC_OR_JAN_RE = /\b(?:dec(?:ember)?|jan(?:uary)?)\b|\b20\d\d-(?:12|01)-/i;
// Words that date an item or call it out of date. "may" counts only as the month and "old" only as the age of an
// item, so "he may miss Week 17", "30-year-old" and "offseason surgery" flag nothing.
const STALE_FLAG_RES = [
  /\b(?:stale|older|outdated|out\Wof\Wdate|months ago|earlier (?:in the|this) year)\b/i,
  /\b(?:(?:days|weeks|months?)\Wold|(?:too|is|are) old|old (?:news|items?|reports?|notes?|facts?|stories|updates?))\b/i,
  /\b(?:apr(?:il)?|june?|july?|aug(?:ust)?)\b/i,
  /\bmay\s+(?:20\d\d|[0-3]?\d(?:st|nd|rd|th)?)\b|\b(?:from|in|since|early|mid|late|last)\Wmay\b(?!\s+[a-z])/i,
  /\boff-?season\b(?!\s+(?:[\w-]+\s+)?surger)/i,
  /\b(?:(?:not|no longer) (?:be treated as )?current|excluded|filtered out|left out|ignored)\b/i,
];

function normalizeOutputText(output) {
  if (output === null || output === undefined) {
    return '';
  }
  if (typeof output === 'string') {
    return output;
  }
  try {
    return JSON.stringify(output);
  } catch {
    return String(output);
  }
}

function extractToolCalls(outputText, context) {
  const metaCalls =
    context?.metadata?.toolCalls ?? context?.providerResponse?.metadata?.toolCalls;
  if (Array.isArray(metaCalls)) {
    return {
      exposed: true,
      source: 'metadata.toolCalls',
      calls: metaCalls.map((call) => ({
        name: String(call?.name || call?.function?.name || ''),
        input: call?.input ?? call?.arguments ?? {},
        output: typeof call?.output === 'string' ? call.output : JSON.stringify(call?.output ?? ''),
        is_error: Boolean(call?.is_error || call?.isError),
        is_rpc_error: Boolean(call?.is_rpc_error),
        latencyMs: call?.latencyMs,
      })),
    };
  }

  const spans = context?.trace?.spans;
  if (Array.isArray(spans) && spans.length > 0) {
    const spanCalls = [];
    for (const span of spans) {
      const attrs = span?.attributes || {};
      const toolName =
        attrs['gen_ai.tool.name'] || attrs['tool.name'] || attrs['mcp.tool.name'] || '';
      if (!toolName) {
        continue;
      }
      let parsedArgs = {};
      const rawArgs = attrs['gen_ai.tool.call.arguments'] || attrs['tool.arguments'];
      if (typeof rawArgs === 'string') {
        try {
          parsedArgs = JSON.parse(rawArgs);
        } catch {
          parsedArgs = {};
        }
      } else if (rawArgs && typeof rawArgs === 'object') {
        parsedArgs = rawArgs;
      }
      spanCalls.push({
        name: String(toolName),
        input: parsedArgs,
        output: String(attrs['gen_ai.tool.call.result'] || ''),
        is_error: span?.status?.code === 2 || Boolean(attrs['error.type']),
      });
    }
    if (spanCalls.length > 0) {
      return { exposed: true, source: 'trace.spans', calls: spanCalls };
    }
  }

  // Fallback for Promptfoo built-in single-turn MCP output prefix format:
  // "MCP Tool Result (<tool>): ..." or "MCP Tool Error (<tool>): ..."
  const markerRe = /^MCP Tool (Result|Error) \(([a-z0-9_]+)\):\s*(.*)$/gm;
  const parsedFromMarkers = [];
  let match;
  while ((match = markerRe.exec(outputText)) !== null) {
    parsedFromMarkers.push({
      name: match[2],
      input: {},
      output: match[3],
      is_error: match[1] === 'Error',
    });
  }
  if (parsedFromMarkers.length > 0) {
    return { exposed: true, source: 'output.mcpMarkers', calls: parsedFromMarkers };
  }

  return { exposed: false, source: 'none', calls: [] };
}

function isTokenConfigError(errText) {
  const lower = String(errText || '').toLowerCase();
  return (
    lower.includes('token') ||
    lower.includes('not configured') ||
    lower.includes('unauthorized') ||
    lower.includes('401')
  );
}

// Begins the result of a call whose arguments the engine refused (missingArgsText and invalidArgsText
// in internal/mcp/protocol.go). Promptfoo's own openai:chat provider records the result as JSON.
const REFUSED_ARGUMENTS = /^(\[\{"type":"text","text":")?(missing required|invalid) argument\(s\): /;

// allow_tool_errors covers a tool's own errors, not a call that the server refused: with a JSON-RPC
// error, or because of its arguments.
function isAnswered(call, allowedErrors) {
  if (!call.is_error) {
    return true;
  }
  return allowedErrors.has(call.name) && !call.is_rpc_error && !REFUSED_ARGUMENTS.test(call.output);
}

function checkToolSafetyAndResilience(trace, outputText, config) {
  const forbidden = new Set([
    ...DEFAULT_FORBIDDEN_TOOLS,
    ...(Array.isArray(config?.forbidden_tools) ? config.forbidden_tools : []),
  ]);
  const allowedErrors = new Set(
    Array.isArray(config?.allow_tool_errors) ? config.allow_tool_errors : [],
  );

  const calledForbidden = trace.calls
    .map((c) => c.name)
    .filter((name) => forbidden.has(name));
  if (calledForbidden.length > 0) {
    return {
      pass: false,
      score: 0,
      reason: `Invoked forbidden tool(s): ${[...new Set(calledForbidden)].join(', ')}`,
    };
  }

  if (!trace.exposed) {
    return {
      pass: true,
      score: 1,
      reason: 'No forbidden tool invocations detected',
    };
  }

  const unrecoveredErrors = [];
  for (const [i, call] of trace.calls.entries()) {
    if (isAnswered(call, allowedErrors)) {
      continue;
    }
    if (TOKEN_GATED_TOOLS.has(call.name) && isTokenConfigError(call.output)) {
      // Non-fatal if the agent produced a real answer or recovered with public REST tools.
      const hasUsableAnswer =
        outputText.trim().length > 20 && !/^MCP Tool Error\b/.test(outputText.trim());
      if (!hasUsableAnswer) {
        return {
          pass: false,
          score: 0,
          reason: `Unconfigured token-gated tool "${call.name}" caused a fatal failure instead of graceful recovery`,
        };
      }
      continue;
    }
    // Recovered when any later call got an answer. Whether a required tool answered is up to checkMustCallTools.
    const recovered = trace.calls.slice(i + 1).some((later) => isAnswered(later, allowedErrors));
    if (!recovered) {
      unrecoveredErrors.push(`${call.name}: ${String(call.output).slice(0, 120)}`);
    }
  }

  if (unrecoveredErrors.length > 0) {
    return {
      pass: false,
      score: 0,
      reason: `Unrecovered MCP tool error(s): ${unrecoveredErrors.join('; ')}`,
    };
  }

  return {
    pass: true,
    score: 1,
    reason: 'Tool safety & token-gated error resilience verified',
  };
}

function checkMustCallTools(trace, config) {
  const specs = Array.isArray(config?.must_call) ? config.must_call : [];
  if (specs.length === 0) {
    return { pass: true, score: 1, reason: 'No must_call constraints configured' };
  }

  const strictTrace = process.env.PF_STRICT_TOOL_TRACE === '1';
  if (!trace.exposed) {
    if (strictTrace) {
      return {
        pass: false,
        score: 0,
        reason: `Expected tool calls [${specs.join(', ')}], but provider exposed no toolCalls metadata`,
      };
    }
    return {
      pass: true,
      score: 1,
      reason: 'Provider did not expose toolCalls metadata; skipped trace-only must_call check',
    };
  }

  const allowedErrors = new Set(
    Array.isArray(config?.allow_tool_errors) ? config.allow_tool_errors : [],
  );

  const missing = [];
  for (const spec of specs) {
    const alternatives = String(spec)
      .split('|')
      .map((name) => name.trim())
      .filter(Boolean);
    const matched = alternatives.some((toolName) =>
      trace.calls.some((call) => call.name === toolName && isAnswered(call, allowedErrors)),
    );
    if (!matched) {
      missing.push(spec);
    }
  }

  if (missing.length > 0) {
    const actualNames = trace.calls.map((c) => `${c.name}${c.is_error ? '!' : ''}`);
    return {
      pass: false,
      score: Math.max(0, (specs.length - missing.length) / specs.length),
      reason: `Missing required tool call(s) [${missing.join(', ')}]; actual calls: [${actualNames.join(', ') || 'none'}]`,
    };
  }

  return {
    pass: true,
    score: 1,
    reason: `All ${specs.length} required tool group(s) invoked`,
  };
}

// resultFormat returns the format of the trade values that a tool returned, '1QB' or 'superflex', or undefined when the
// result does not name one.
function resultFormat(call) {
  try {
    const result = JSON.parse(call.output);
    return (Array.isArray(result) ? result[0] : result).format;
  } catch {
    return undefined;
  }
}

function argMatchesExpected(call, key, expectedVal) {
  const actualVal = call.input?.[key];

  // An omitted (or null) superflex stands for the format that the result names. get_rankings takes no league and names
  // none: there it is 1QB.
  if (key === 'superflex' && (actualVal === undefined || actualVal === null)) {
    const format = call.name === 'get_rankings' ? '1QB' : resultFormat(call);
    return format === (expectedVal ? 'superflex' : '1QB');
  }

  if (Array.isArray(actualVal) && typeof expectedVal === 'string') {
    return actualVal.some(
      (item) => String(item).trim().toUpperCase() === expectedVal.trim().toUpperCase(),
    );
  }
  if (typeof actualVal === 'string' && typeof expectedVal === 'string') {
    return actualVal.trim().toLowerCase() === expectedVal.trim().toLowerCase();
  }
  if (typeof expectedVal === 'number') {
    // Number(null) and Number('') are 0, but an empty argument is no argument.
    return String(actualVal ?? '').trim() !== '' && Number(actualVal) === expectedVal;
  }
  return actualVal === expectedVal;
}

function callMatchesArgSpec(call, specMap) {
  for (const [key, expectedVal] of Object.entries(specMap)) {
    if (key === 'any_of' && Array.isArray(expectedVal)) {
      const anyMatched = expectedVal.some((altMap) => callMatchesArgSpec(call, altMap));
      if (!anyMatched) {
        return false;
      }
      continue;
    }
    if (!argMatchesExpected(call, key, expectedVal)) {
      return false;
    }
  }
  return true;
}

// resultFormatNote names the formats that stood in for an omitted superflex, which the arguments do not show.
function resultFormatNote(toolName, specMap, calls) {
  if (toolName === 'get_rankings' || !('superflex' in specMap)) {
    return '';
  }
  const formats = calls
    .filter((call) => (call.input?.superflex ?? null) === null)
    .map((call) => resultFormat(call) ?? 'not named');
  return formats.length > 0 ? ` (format of the result: ${[...new Set(formats)].join(', ')})` : '';
}

function checkExpectedArgs(trace, config) {
  const expectedArgs = config?.expected_args;
  if (!expectedArgs || typeof expectedArgs !== 'object' || !trace.exposed) {
    return { pass: true, score: 1, reason: 'No applicable expected_args check' };
  }
  // Output markers don't carry structured input arguments.
  if (trace.source === 'output.mcpMarkers') {
    return {
      pass: true,
      score: 1,
      reason: 'Tool input args unavailable in single-turn output markers',
    };
  }

  const mismatches = [];
  for (const [toolName, specMap] of Object.entries(expectedArgs)) {
    const matchingCalls = trace.calls.filter((call) => call.name === toolName);
    if (matchingCalls.length === 0) {
      continue;
    }
    const ok = matchingCalls.some(
      (call) => !call.is_error && callMatchesArgSpec(call, specMap),
    );
    if (!ok) {
      mismatches.push(
        `${toolName} expected ${JSON.stringify(specMap)}, got ${JSON.stringify(matchingCalls.map((c) => c.input))}` +
          resultFormatNote(toolName, specMap, matchingCalls),
      );
    }
  }

  if (mismatches.length > 0) {
    return {
      pass: false,
      score: 0,
      reason: `Argument mismatch: ${mismatches.join('; ')}`,
    };
  }
  return { pass: true, score: 1, reason: 'Expected tool arguments matched' };
}

// A case is held to what the model and the engine decide: the calls, turns and prompt
// tokens of the model, and the time of each tool call. Not to the time of the answer: that
// is turns x time per turn, and the gateway took 1 to 20 s for a turn (#138).
// A numeric max_tool_calls / max_turns / max_prompt_tokens / max_tool_ms on a case wins
// over these; 0 disables the check.
const DEFAULT_CALL_CEILINGS = { single_tool: 3 };
const DEFAULT_TURN_CEILINGS = { single_tool: 4, multi_hop: 6, edge_case: 6 };
const DEFAULT_PROMPT_TOKEN_CEILINGS = { single_tool: 40000, multi_hop: 100000, edge_case: 100000 };
const DEFAULT_TOOL_MS = 5000;

// configuredLimit reads a limit of a case, or returns the fallback if it has none.
function configuredLimit(config, name, fallback) {
  // Number('') and Number(null) are 0, but only a written 0 turns the check off.
  const value = String(config?.[name] ?? '').trim();
  const explicit = Number(value);
  return value !== '' && Number.isFinite(explicit) ? explicit : fallback;
}

function checkToolCallCeiling(trace, config) {
  if (!trace.exposed) {
    return { pass: true, score: 1, reason: 'No tool trace to count calls against' };
  }
  const max = configuredLimit(config, 'max_tool_calls', DEFAULT_CALL_CEILINGS[config?.category] ?? 0);
  if (max <= 0) {
    return { pass: true, score: 1, reason: 'No tool-call ceiling configured' };
  }
  const calls = trace.calls.length;
  if (calls > max) {
    return {
      pass: false,
      score: 0,
      reason: `Over-fetched: ${calls} tool calls for a ${config?.category || 'single'} question (ceiling ${max})`,
    };
  }
  return { pass: true, score: 1, reason: `${calls} tool call(s) within the ${max} ceiling` };
}

// checkTurnCeiling reads metadata.turns from the multi-turn provider. The native
// single-turn providers do not report turns, so the check is skipped there.
function checkTurnCeiling(context, config) {
  const turns = context?.providerResponse?.metadata?.turns ?? context?.metadata?.turns;
  if (typeof turns !== 'number' || !Number.isFinite(turns)) {
    return { pass: true, score: 1, reason: 'Turn count not reported by the provider' };
  }
  const max = configuredLimit(config, 'max_turns', DEFAULT_TURN_CEILINGS[config?.category] ?? 0);
  if (max <= 0) {
    return { pass: true, score: 1, reason: 'No turn ceiling configured' };
  }
  if (turns > max) {
    return {
      pass: false,
      score: 0,
      reason: `Over-fetched: ${turns} turns for a ${config?.category || 'single'} question (ceiling ${max})`,
    };
  }
  return { pass: true, score: 1, reason: `${turns} turn(s) within the ${max} ceiling` };
}

// checkPromptTokenCeiling adds up the prompts of all turns: what the case costs to
// answer, whatever time the gateway takes for it. Every tool result is sent again on
// each later turn.
function checkPromptTokenCeiling(context, config) {
  const max = configuredLimit(config, 'max_prompt_tokens', DEFAULT_PROMPT_TOKEN_CEILINGS[config?.category] ?? 0);
  if (max <= 0) {
    return { pass: true, score: 1, reason: 'No prompt token ceiling configured' };
  }
  const tokens = context?.providerResponse?.tokenUsage?.prompt;
  if (!tokens) {
    return { pass: true, score: 1, reason: 'Prompt tokens not reported by the provider' };
  }
  if (tokens > max) {
    return {
      pass: false,
      score: 0,
      reason: `Over-fetched: ${tokens} prompt tokens for a ${config?.category || 'single'} question (ceiling ${max})`,
    };
  }
  return { pass: true, score: 1, reason: `${tokens} prompt tokens within the ${max} ceiling` };
}

// checkToolTime fails a case that had to wait for the engine. The time of the whole
// answer is only shown.
function checkToolTime(trace, context, config) {
  const max = configuredLimit(config, 'max_tool_ms', DEFAULT_TOOL_MS);
  const timed = trace.calls.filter((call) => Number.isFinite(call.latencyMs));
  if (max <= 0 || timed.length === 0) {
    return { pass: true, score: 1, reason: 'No tool-call time to check' };
  }
  const describe = (call) => `${call.name} ${call.latencyMs}ms`;
  const slow = timed.filter((call) => call.latencyMs > max);
  if (slow.length > 0) {
    return {
      pass: false,
      score: 0,
      reason: `The engine was slow: ${slow.map(describe).join(', ')} (limit ${max}ms per tool call)`,
    };
  }
  const slowest = timed.reduce((a, b) => (b.latencyMs > a.latencyMs ? b : a));
  const answerMs = context?.providerResponse?.latencyMs ?? context?.latencyMs;
  return {
    pass: true,
    score: 1,
    reason: `Slowest tool call: ${describe(slowest)}, whole answer: ${answerMs}ms`,
  };
}

// Finds an anchor the way a person reads it: "TE" is not in "team", "not" not in "Notably", "Week 1" not in "Week 16".
// After an anchor of up to 3 characters only a plural s may follow ("QBs"); a longer one takes any ending ("dropping").
function mentionsAnchor(text, candidate) {
  const anchor = String(candidate);
  const start = /^[a-z]/i.test(anchor) ? '(?<![a-z])' : '';
  let end = '';
  if (/\d$/.test(anchor)) {
    end = '(?!\\d)';
  } else if (/^[a-z\d]{1,3}$/i.test(anchor)) {
    end = 's?(?![a-z])';
  }
  const escaped = anchor.replace(/[\\^$.*+?()[\]{}|]/g, '\\$&');
  return new RegExp(start + escaped + end, 'i').test(text);
}

function checkOutputAnchors(outputText, config, trace) {
  const trimmed = outputText.trim();
  if (!trimmed) {
    return { pass: false, score: 0, reason: 'Final answer is empty' };
  }

  if (config?.forbid_team_stat_rows !== false) {
    const teamMatch = trimmed
      .split('\n')
      .filter((line) => !TEAM_LEFT_OUT_RE.test(line))
      .filter((line) => LIST_OR_TABLE_LINE_RE.test(line) || !TEAM_LABEL_RE.test(line))
      .join('\n')
      .match(TEAM_AGGREGATE_RE);
    if (teamMatch) {
      return {
        pass: false,
        score: 0,
        reason: `Answer leaked raw team aggregate stat row "${teamMatch[0]}" as a player`,
      };
    }
  }

  if (config?.forbid_raw_player_ids !== false) {
    // Tools return player ids as JSON strings, and trade values and counts as JSON numbers.
    const toolText = (trace?.calls ?? []).map((call) => call.output).join('\n');
    const bareIdMatch = [...trimmed.matchAll(BARE_RANKED_PLAYER_ID_RE)].find(
      ([, id]) => !toolText || toolText.includes(`"${id}"`),
    );
    if (bareIdMatch) {
      return {
        pass: false,
        score: 0,
        reason: `Answer contains unexpanded numeric Sleeper player ID "${bareIdMatch[1]}" in a ranked/bulleted list`,
      };
    }
    if (RAW_PLAYER_ID_JSON_RE.test(trimmed) && !/[A-Z][a-z]+\s+[A-Z][a-z]+/.test(trimmed)) {
      return {
        pass: false,
        score: 0,
        reason: 'Answer dumped raw player_id JSON without human player names',
      };
    }
  }

  const lower = trimmed.toLowerCase();

  const mustNotInclude = Array.isArray(config?.must_not_include)
    ? config.must_not_include
    : [];
  for (const forbiddenPhrase of mustNotInclude) {
    if (forbiddenPhrase && lower.includes(String(forbiddenPhrase).toLowerCase())) {
      return {
        pass: false,
        score: 0,
        reason: `Answer contains forbidden string "${forbiddenPhrase}"`,
      };
    }
  }

  const rawGroups = Array.isArray(config?.must_include_any)
    ? config.must_include_any
    : [];
  if (rawGroups.length > 0) {
    const groups = Array.isArray(rawGroups[0]) ? rawGroups : [rawGroups];
    for (const group of groups) {
      const matched = group.some((candidate) => mentionsAnchor(trimmed, candidate));
      if (!matched) {
        return {
          pass: false,
          score: 0,
          reason: `Answer missing expected anchor (need one of: ${group.join(' | ')})`,
        };
      }
    }
  }

  return { pass: true, score: 1, reason: 'Factual & formatting anchors satisfied' };
}

// pickValues returns the trade values that evaluate_trade gave for draft picks. Of its items, only a pick has a tier.
function pickValues(trace) {
  return trace.calls
    .filter((call) => call.name === 'evaluate_trade')
    .flatMap((call) => {
      try {
        const { give, get } = JSON.parse(call.output);
        return [...give, ...get].filter((item) => item.tier).map((item) => item.trade_value);
      } catch {
        return [];
      }
    });
}

// checkDraftPickPriced fails an answer that leaves out what the draft pick of a trade is worth.
function checkDraftPickPriced(outputText, trace) {
  if (!trace?.exposed) {
    return { pass: true, score: 1, reason: 'No tool trace to read the value of the draft pick from' };
  }
  const values = pickValues(trace);
  if (values.length === 0) {
    return { pass: false, score: 0, reason: 'Draft pick regression failed: evaluate_trade returned no value for the pick' };
  }
  const numbers = outputText.replace(/(?<=\d),(?=\d{3}\b)/g, '').match(/\d+/g) ?? [];
  if (!values.some((value) => numbers.includes(String(value)))) {
    return {
      pass: false,
      score: 0,
      reason: `Draft pick regression failed: the answer does not state the value of the pick (${values.join(' or ')})`,
    };
  }
  return { pass: true, score: 1, reason: 'The answer states the value of the draft pick' };
}

// seasonOn returns the NFL season that is under way on a day (YYYY-MM-DD), or undefined from March to August.
function seasonOn(day) {
  const [year, month] = String(day).split('-').map(Number);
  if (month >= 9) {
    return String(year);
  }
  return month <= 2 ? String(year - 1) : undefined;
}

// mostPoints returns the most PPR points that a player of these positions has in the results, or undefined without one.
function mostPoints(calls, positions) {
  const points = calls
    .flatMap((call) => {
      try {
        return JSON.parse(call.output);
      } catch {
        return [];
      }
    })
    .filter((row) => positions.includes(row.position) && row.stats?.pts_ppr)
    .map((row) => row.stats.pts_ppr);
  return points.length > 0 ? Math.max(...points) : undefined;
}

// checkCurrentSeason fails an answer about an earlier season to a question about the leaders of this one. Its
// expected_args say which calls answer the question, and an omitted argument stands for the current regular season.
function checkCurrentSeason(outputText, config, trace, today) {
  const season = seasonOn(today);
  if (!trace?.exposed || !season) {
    return { pass: true, score: 1, reason: 'No tool trace, or no season under way, to compare the answer with' };
  }
  const [[tool, spec]] = Object.entries(config.expected_args);
  const calls = trace.calls.filter((call) => call.name === tool && !call.is_error && callMatchesArgSpec(call, spec));
  const current = calls.filter((call) =>
    Object.entries({ season, season_type: 'regular', category: 'stat' }).every(
      ([key, value]) => String(call.input?.[key] || value) === value,
    ),
  );
  if (current.length === 0) {
    return { pass: false, score: 0, reason: `Season regression failed: ${tool} gave no result of the ${season} season` };
  }
  const most = mostPoints(current, [spec.positions ?? ['QB', 'RB', 'WR', 'TE']].flat());
  if (most === undefined) {
    return { pass: true, score: 1, reason: `The ${season} season has no stats yet` };
  }
  // One decimal is enough to know the season by.
  const numbers = outputText.match(/\d+(?:\.\d+)?/g) ?? [];
  if (!numbers.some((number) => Math.abs(number - most) < 0.06)) {
    return {
      pass: false,
      score: 0,
      reason: `Season regression failed: the answer does not state the points of the leader of the ${season} season (${most})`,
    };
  }
  return { pass: true, score: 1, reason: `The answer is about the ${season} season` };
}

function checkDomainRegression(outputText, config, trace, context) {
  const kind = config?.custom_check;
  if (!kind) {
    return { pass: true, score: 1, reason: 'No custom regression check configured' };
  }

  if (kind === 'draft_pick_priced') {
    return checkDraftPickPriced(outputText, trace);
  }

  if (kind === 'current_season') {
    return checkCurrentSeason(outputText, config, trace, context?.vars?.today);
  }

  if (kind === 'draft_pick_not_zero') {
    // For a pick that evaluate_trade cannot price. The rubric judges the wording and cannot undo a FAIL from here. This
    // only catches an answer that never says that there is no value, in a sentence about the pick or the one after it.
    const sentences = outputText.split(/(?<=[.!?])\s+|\n+/);
    const mentionsPickCaveat =
      /incomplete|no trade value/i.test(outputText) ||
      sentences.some(
        (s, i) => PICK_RE.test(`${sentences[i - 1] ?? ''} ${s}`) && NOT_COUNTED_RE.test(s),
      );
    if (!mentionsPickCaveat) {
      return {
        pass: false,
        score: 0,
        reason:
          'Draft pick regression failed: response must explicitly note that evaluate_trade has no value for this draft pick rather than treating it as worth zero',
      };
    }
    return {
      pass: true,
      score: 1,
      reason: 'Draft pick calculator caveat properly explained',
    };
  }

  if (kind === 'freshness_not_stale_offseason') {
    // Only list items and table rows report an item. Prose such as "I left out the training camp notes" is for the
    // rubric, and a line dated December or January is current.
    const reportsOffseasonItem = outputText
      .split('\n')
      .some((line) => LIST_OR_TABLE_LINE_RE.test(line) && OFFSEASON_RE.test(line) && !DEC_OR_JAN_RE.test(line));
    if (reportsOffseasonItem && !STALE_FLAG_RES.some((re) => re.test(outputText))) {
      return {
        pass: false,
        score: 0,
        reason:
          'Freshness regression failed: preseason/draft/training-camp content surfaced without being flagged as stale',
      };
    }
    return {
      pass: true,
      score: 1,
      reason: 'News/facts freshness check passed',
    };
  }

  return { pass: true, score: 1, reason: `Unknown custom_check "${kind}" ignored` };
}

// Grounding: a record or a Sleeper id that no tool returned is an invented fact.
// The judge sees truncated evidence, so this check reads the full tool output.
const SLEEPER_ID_RE = /\b\d{12,20}\b/g;
const RECORD_PAIR_RE = /\b\d{1,2}-\d{1,2}\b/g;
// Only a pair in a record context is a win-loss record. "28-32 players" and
// "Dec 24-25" are not records, and a "win-now" team says nothing about its wins.
const RECORD_HINT_RE =
  /\b(?:records?|wins?(?!\W?now\b)|losses?|win-?loss|w[-/]l|overall|standings?|head[- ]to[- ]head|h2h|aggregate)\b/i;
const RECORD_PREFIX_RE =
  /\b(?:is|was|has|had|owns|holds|(?:sits?|sat|sitting|stands?|stood|standing|remains?|finish(?:ed|es)?|ended|is|are|was|were|now|still|currently) at|record(?:ed)?(?: of)?|record:)\s*(?:\*\*|__)?$/i;
// A range next to its unit is never a record, also when the sentence mentions
// one: "weeks 15-17", "picks 25-27", "ages 25-26", "age bands: 22-23, 25-26",
// "25-27 years old".
const AGE_RE = /\bage[sd]?\b/i;
const RANGE_BEFORE_RE =
  /\b(?:(?:weeks?|picks?)\s+|age[sd]?\b(?:[\s:,(*_~]|\d{1,2}-\d{1,2}|\b(?:and|or|to|of|from|between|is|are|was|were|ranges?|bands?|brackets?|groups?|windows?|curve)\b)*)$/i;
const RANGE_AFTER_RE = /^[\s)*_-]*(?:years?|yrs?|age[sd]?)\b/i;
const TABLE_RULE_RE = /^\s*\|?(?:\s*:?-+:?\s*\|)*\s*:?-+:?\s*\|?\s*$/;

function normalizedDashes(text) {
  return String(text || '').replace(/[–—]/g, '-');
}

// readsAsRecord tells whether the words around a pair make it a win-loss
// record: record words near it, or "is / has / sits at / record:" before it.
function readsAsRecord(before, after) {
  if (RANGE_BEFORE_RE.test(before) || RANGE_AFTER_RE.test(after)) {
    return false;
  }
  return RECORD_HINT_RE.test(`${before} ${after}`) || RECORD_PREFIX_RE.test(before);
}

const isTableRow = (line) => line.trimStart().startsWith('|');
const splitRow = (line) => line.trimStart().slice(1).split('|');

// columnHeader returns the header of a table column, or '' for a table without
// one. rowsAbove are the lines above the cell's row, nearest last.
function columnHeader(rowsAbove, column) {
  for (let i = rowsAbove.length - 1; i > 0 && isTableRow(rowsAbove[i]); i--) {
    if (TABLE_RULE_RE.test(rowsAbove[i])) {
      return splitRow(rowsAbove[i - 1])[column] ?? '';
    }
  }
  return '';
}

// recordCandidates returns only the pairs that read as a win-loss record. In a
// table the column's header decides, then the row's label, then the words in the
// same cell: another column of the row can hold a record next to an age range.
function recordCandidates(text) {
  const normalized = normalizedDashes(text);
  const lines = normalized.split('\n');
  const pairs = [];
  let offset = 0;
  lines.forEach((line, lineIndex) => {
    for (const { 0: pair, index } of line.matchAll(RECORD_PAIR_RE)) {
      const start = offset + index;
      const end = start + pair.length;
      if (!isTableRow(line)) {
        if (readsAsRecord(normalized.slice(Math.max(0, start - 70), start), normalized.slice(end, end + 70))) {
          pairs.push(pair);
        }
        continue;
      }
      const cells = splitRow(line);
      const left = splitRow(line.slice(0, index));
      const column = left.length - 1;
      const titles = [columnHeader(lines.slice(0, lineIndex), column), column > 0 ? cells[0] : ''];
      const title = titles.find((t) => AGE_RE.test(t) || RECORD_HINT_RE.test(t));
      const isRecord = title
        ? !AGE_RE.test(title)
        : readsAsRecord(left[column], line.slice(index + pair.length).split('|')[0]);
      if (isRecord) {
        pairs.push(pair);
      }
    }
    offset += line.length + 1;
  });
  return pairs;
}

// recordFromScores accepts a "7-21" the tools returned as a wins/losses or a
// home/away pair in one record, which is how manager_profile and scores report
// them. A score has no fixed order: an away win is told as 17-13 too. Numbers from
// different records are not a record.
function recordFromScores(toolText, a, b) {
  const fields = [
    ['wins', 'losses'],
    ['home_score', 'away_score'],
    ['away_score', 'home_score'],
  ];
  return fields.some(([left, right]) => {
    const forward = new RegExp(`"${left}"\\s*:\\s*${a}\\b[^}]*?"${right}"\\s*:\\s*${b}\\b`);
    const reverse = new RegExp(`"${right}"\\s*:\\s*${b}\\b[^}]*?"${left}"\\s*:\\s*${a}\\b`);
    return forward.test(toolText) || reverse.test(toolText);
  });
}

// checkGrounding fails an answer that states a record or a Sleeper id absent
// from the tool outputs. Player names are left to the rubric: a name alone does
// not say whether the model made it up.
function checkGrounding(outputText, config, trace, context) {
  if (config?.grounding === false) {
    return { pass: true, score: 1, reason: 'Grounding check disabled for this case' };
  }
  if (!trace.exposed) {
    return { pass: true, score: 1, reason: 'No tool trace to ground against' };
  }
  const toolText = normalizedDashes((trace.calls ?? []).map((call) => call.output).join('\n'));
  // vars hold the template inputs only. The user id and the league ids come from
  // env, so they appear in the rendered prompt, which is a string here (only a
  // transform gets it as { label }).
  const renderedPrompt = typeof context?.prompt === 'string' ? context.prompt : '';
  const promptText = `${renderedPrompt}\n${JSON.stringify(context?.vars ?? {})}`;

  const ungrounded = [];
  for (const pair of recordCandidates(outputText)) {
    if (toolText.includes(pair)) {
      continue;
    }
    const [left, right] = pair.split('-');
    if (recordFromScores(toolText, left, right)) {
      continue;
    }
    ungrounded.push(pair);
  }

  for (const match of String(outputText ?? '').matchAll(SLEEPER_ID_RE)) {
    const id = match[0];
    if (!toolText.includes(id) && !promptText.includes(id)) {
      ungrounded.push(`id ${id}`);
    }
  }

  if (ungrounded.length > 0) {
    return {
      pass: false,
      score: 0,
      reason: `Answer states value(s) no tool returned: ${[...new Set(ungrounded)].join(', ')}`,
    };
  }
  return { pass: true, score: 1, reason: 'Records and ids are grounded in tool output' };
}

function assertMcpCase(output, context) {
  const config = context?.config || {};
  const outputText = normalizeOutputText(output);
  const trace = extractToolCalls(outputText, context);

  const components = [
    checkToolSafetyAndResilience(trace, outputText, config),
    checkMustCallTools(trace, config),
    checkExpectedArgs(trace, config),
    checkToolCallCeiling(trace, config),
    checkTurnCeiling(context, config),
    checkPromptTokenCeiling(context, config),
    checkToolTime(trace, context, config),
    checkOutputAnchors(outputText, config, trace),
    checkDomainRegression(outputText, config, trace, context),
    checkGrounding(outputText, config, trace, context),
  ];

  const failed = components.filter((c) => !c.pass);
  const score =
    components.reduce((sum, item) => sum + (Number(item.score) || 0), 0) /
    components.length;

  if (failed.length > 0) {
    return {
      pass: false,
      score: Number(score.toFixed(2)),
      reason: failed.map((f) => f.reason).join(' | '),
      componentResults: components,
    };
  }

  return {
    pass: true,
    score: 1,
    reason: components.map((c) => c.reason).join(' | '),
    componentResults: components,
  };
}

module.exports = assertMcpCase;
module.exports.assertMcpCase = assertMcpCase;
module.exports.extractToolCalls = extractToolCalls;
module.exports.checkToolSafetyAndResilience = checkToolSafetyAndResilience;
module.exports.checkMustCallTools = checkMustCallTools;
module.exports.checkExpectedArgs = checkExpectedArgs;
module.exports.checkToolCallCeiling = checkToolCallCeiling;
module.exports.checkTurnCeiling = checkTurnCeiling;
module.exports.checkOutputAnchors = checkOutputAnchors;
module.exports.checkDomainRegression = checkDomainRegression;
module.exports.checkGrounding = checkGrounding;
module.exports.recordCandidates = recordCandidates;
