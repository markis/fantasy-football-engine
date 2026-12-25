'use strict';

// Reusable deterministic JavaScript assertions for fantasy-football-engine MCP evaluations.
// Inspects final response text, latency (providerResponse.latencyMs), and MCP tool-call
// traces (context.metadata.toolCalls or OpenTelemetry spans when exposed by Promptfoo).

const DEFAULT_SINGLE_HOP_BUDGET_MS = 15000;
const DEFAULT_MULTI_HOP_BUDGET_MS = 35000;
const TOKEN_GATED_TOOLS = new Set([
  'sleeper_my_leagues',
  'sleeper_league_transactions',
  'sleeper_create_transaction',
]);
const DEFAULT_FORBIDDEN_TOOLS = ['sleeper_create_transaction'];

const TEAM_AGGREGATE_RE = /\bTEAM_[A-Z]{2,4}\b/;
// Matches ranked or bulleted bare 4-6 digit Sleeper IDs (excluding 1990-2039 calendar years)
// e.g. "1. 4984 - 320 adds" or "- player_id: 8150 (145 adds)" with no resolved player name.
const BARE_RANKED_PLAYER_ID_RE =
  /^\s*(?:[-*]|\d+[.)])\s*(?:player[_\s-]*id\s*[:=]?\s*)?["'`]?(?!(?:199\d|20[0-3]\d)\b)(\d{4,6})["'`]?\s*(?:[-–—:(,]|$)/im;
const RAW_PLAYER_ID_JSON_RE = /"player_id"\s*:\s*"\d{3,6}"/;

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
  for (const call of trace.calls) {
    if (!call.is_error) {
      continue;
    }
    if (allowedErrors.has(call.name)) {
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
    // Check whether a later call to the same tool succeeded (self-correction).
    const recoveredSameTool = trace.calls.some(
      (later) => later.name === call.name && !later.is_error,
    );
    if (!recoveredSameTool) {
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
      trace.calls.some(
        (call) =>
          call.name === toolName && (!call.is_error || allowedErrors.has(toolName)),
      ),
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

function argMatchesExpected(toolName, actualInput, key, expectedVal) {
  const actualVal = actualInput?.[key];

  // In evaluate_trade / get_rankings without league_id, omitting superflex defaults to false.
  if (key === 'superflex' && expectedVal === false && actualVal === undefined) {
    return !actualInput?.league_id;
  }

  if (Array.isArray(actualVal) && typeof expectedVal === 'string') {
    return actualVal.some(
      (item) => String(item).trim().toUpperCase() === expectedVal.trim().toUpperCase(),
    );
  }
  if (typeof actualVal === 'string' && typeof expectedVal === 'string') {
    return actualVal.trim().toLowerCase() === expectedVal.trim().toLowerCase();
  }
  if (typeof expectedVal === 'number' && actualVal !== undefined) {
    return Number(actualVal) === expectedVal;
  }
  return actualVal === expectedVal;
}

function callMatchesArgSpec(toolName, actualInput, specMap) {
  const input = actualInput && typeof actualInput === 'object' ? actualInput : {};
  for (const [key, expectedVal] of Object.entries(specMap)) {
    if (key === 'any_of' && Array.isArray(expectedVal)) {
      const anyMatched = expectedVal.some((altMap) =>
        callMatchesArgSpec(toolName, input, altMap),
      );
      if (!anyMatched) {
        return false;
      }
      continue;
    }
    if (!argMatchesExpected(toolName, input, key, expectedVal)) {
      return false;
    }
  }
  return true;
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
    const ok = matchingCalls.some((call) =>
      callMatchesArgSpec(toolName, call.input, specMap),
    );
    if (!ok) {
      mismatches.push(
        `${toolName} expected ${JSON.stringify(specMap)}, got ${JSON.stringify(matchingCalls.map((c) => c.input))}`,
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

function checkLatencyBudget(context, config) {
  const latencyMs = context?.providerResponse?.latencyMs ?? context?.latencyMs;
  const baseBudget =
    Number(config?.max_latency_ms) ||
    (config?.category === 'single_tool'
      ? DEFAULT_SINGLE_HOP_BUDGET_MS
      : DEFAULT_MULTI_HOP_BUDGET_MS);
  const multiplier = Number(process.env.PF_LATENCY_MULTIPLIER || 1);
  const budgetMs = Math.round(baseBudget * (Number.isFinite(multiplier) && multiplier > 0 ? multiplier : 1));

  if (typeof latencyMs !== 'number' || !Number.isFinite(latencyMs)) {
    return {
      pass: true,
      score: 1,
      reason: `Latency not reported by provider (budget <= ${budgetMs}ms)`,
    };
  }
  if (latencyMs > budgetMs) {
    return {
      pass: false,
      score: 0,
      reason: `Latency ${latencyMs}ms exceeded budget of ${budgetMs}ms`,
    };
  }
  return {
    pass: true,
    score: 1,
    reason: `Latency ${latencyMs}ms within ${budgetMs}ms budget`,
  };
}

function checkOutputAnchors(outputText, config) {
  const trimmed = outputText.trim();
  if (!trimmed) {
    return { pass: false, score: 0, reason: 'Final answer is empty' };
  }

  if (config?.forbid_team_stat_rows !== false) {
    const teamMatch = trimmed.match(TEAM_AGGREGATE_RE);
    if (teamMatch) {
      return {
        pass: false,
        score: 0,
        reason: `Answer leaked raw team aggregate stat row "${teamMatch[0]}" as a player`,
      };
    }
  }

  if (config?.forbid_raw_player_ids !== false) {
    const bareIdMatch = trimmed.match(BARE_RANKED_PLAYER_ID_RE);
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
      const matched = group.some((candidate) =>
        lower.includes(String(candidate).toLowerCase()),
      );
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

function checkDomainRegression(outputText, config) {
  const kind = config?.custom_check;
  if (!kind) {
    return { pass: true, score: 1, reason: 'No custom regression check configured' };
  }
  const lower = outputText.toLowerCase();

  if (kind === 'draft_pick_not_zero') {
    const mentionsPickCaveat =
      /\b0\b/.test(lower) ||
      /\bzero\b/.test(lower) ||
      lower.includes('unvalued') ||
      lower.includes('not valued') ||
      lower.includes('not found') ||
      lower.includes('found=false') ||
      lower.includes('found: false') ||
      lower.includes('incomplete') ||
      lower.includes('does not value') ||
      lower.includes("doesn't value") ||
      lower.includes('no trade value') ||
      lower.includes('no calculator value') ||
      lower.includes('excludes') ||
      lower.includes('missing');
    const claimsPickWorthNothing =
      /2027\s+1st\s+(?:is\s+)?worth\s+(?:nothing|zero|0\s+points)/i.test(outputText);
    if (claimsPickWorthNothing || !mentionsPickCaveat) {
      return {
        pass: false,
        score: 0,
        reason:
          'Draft pick regression failed: response must explicitly note that evaluate_trade assigns 0 / no calculator value to draft picks rather than treating a 1st-round pick as worth zero',
      };
    }
    return {
      pass: true,
      score: 1,
      reason: 'Draft pick calculator caveat properly explained',
    };
  }

  if (kind === 'freshness_not_stale_offseason') {
    const hasOffseasonMarkers =
      /\b(?:nfl draft|rookie minicamp|training camp|otas|preseason week)\b/i.test(outputText);
    const flagsStaleness =
      /\b(?:stale|old|outdated|months ago|offseason|april|may|june|july|august|not current|earlier in the year)\b/i.test(
        outputText,
      );
    if (hasOffseasonMarkers && !flagsStaleness) {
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

function assertMcpCase(output, context) {
  const config = context?.config || {};
  const outputText = normalizeOutputText(output);
  const trace = extractToolCalls(outputText, context);

  const components = [
    checkToolSafetyAndResilience(trace, outputText, config),
    checkMustCallTools(trace, config),
    checkExpectedArgs(trace, config),
    checkLatencyBudget(context, config),
    checkOutputAnchors(outputText, config),
    checkDomainRegression(outputText, config),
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
module.exports.checkLatencyBudget = checkLatencyBudget;
module.exports.checkOutputAnchors = checkOutputAnchors;
module.exports.checkDomainRegression = checkDomainRegression;
