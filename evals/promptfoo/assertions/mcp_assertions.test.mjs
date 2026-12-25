import assert from 'node:assert/strict';
import test from 'node:test';
import { createRequire } from 'node:module';

import { extractVerdictFromMessage } from '../providers/judge_provider.mjs';

const require = createRequire(import.meta.url);
const {
  assertMcpCase,
  checkDomainRegression,
  checkOutputAnchors,
} = require('./mcp_assertions.js');
const formatOutputForJudge = require('./judge_transform.js');

test('assertMcpCase passes valid single-hop case within latency budget', () => {
  const res = assertMcpCase(
    'We are currently in Week 16 of the 2026 NFL regular season.',
    {
      config: {
        category: 'single_tool',
        max_latency_ms: 15000,
        must_call: ['get_nfl_state'],
        must_include_any: [['2026'], ['week']],
      },
      providerResponse: {
        latencyMs: 1420,
        metadata: {
          toolCalls: [
            {
              id: 'call_1',
              name: 'get_nfl_state',
              input: {},
              output: '{"season":"2026","seasonType":"regular","week":16}',
              is_error: false,
            },
          ],
        },
      },
    },
  );
  assert.equal(res.pass, true, res.reason);
  assert.equal(res.score, 1);
});

test('assertMcpCase fails when latency exceeds budget or forbidden tool called', () => {
  const slow = assertMcpCase('Valid output with Josh Allen.', {
    config: {
      category: 'single_tool',
      max_latency_ms: 15000,
      must_call: ['get_nfl_state'],
    },
    providerResponse: {
      latencyMs: 18500,
      metadata: {
        toolCalls: [{ name: 'get_nfl_state', input: {}, output: '{}', is_error: false }],
      },
    },
  });
  assert.equal(slow.pass, false);
  assert.match(slow.reason, /Latency 18500ms exceeded budget of 15000ms/);

  const mutated = assertMcpCase('Added player.', {
    config: { category: 'multi_hop' },
    providerResponse: {
      latencyMs: 2000,
      metadata: {
        toolCalls: [
          {
            name: 'sleeper_create_transaction',
            input: { confirm: true },
            output: '{}',
            is_error: false,
          },
        ],
      },
    },
  });
  assert.equal(mutated.pass, false);
  assert.match(mutated.reason, /forbidden tool.*sleeper_create_transaction/i);
});

test('assertMcpCase allows non-fatal token error on sleeper_my_leagues and ktc self-correction', () => {
  const recovered = assertMcpCase(
    'Your leagues are Dynasty Superflex PPR (12 teams) and 1QB Empire (12 teams).',
    {
      config: {
        category: 'edge_case',
        must_call: ['get_user_leagues|sleeper_my_leagues'],
        must_include_any: [['Superflex']],
      },
      providerResponse: {
        latencyMs: 3200,
        metadata: {
          toolCalls: [
            {
              name: 'sleeper_my_leagues',
              input: {},
              output: 'sleeper graphql token is not configured',
              is_error: true,
            },
            {
              name: 'get_user_leagues',
              input: { user_id: '12345' },
              output: '[{"name":"Dynasty Superflex PPR"}]',
              is_error: false,
            },
          ],
        },
      },
    },
  );
  assert.equal(recovered.pass, true, recovered.reason);

  const ktcSelfCorrect = assertMcpCase(
    'Top Superflex KeepTradeCut asset: 1. Josh Allen (9999).',
    {
      config: {
        category: 'edge_case',
        must_call: ['get_rankings'],
        expected_args: {
          get_rankings: {
            superflex: true,
            any_of: [{ source: 'KeepTradeCut' }, { market: 0 }],
          },
        },
      },
      providerResponse: {
        latencyMs: 2500,
        metadata: {
          toolCalls: [
            {
              name: 'get_rankings',
              input: { source: 'ktc', superflex: true },
              output: 'invalid source/market combination',
              is_error: true,
            },
            {
              name: 'get_rankings',
              input: { source: 'KeepTradeCut', superflex: true },
              output: '[{"full_name":"Josh Allen","value":9999}]',
              is_error: false,
            },
          ],
        },
      },
    },
  );
  assert.equal(ktcSelfCorrect.pass, true, ktcSelfCorrect.reason);
});

test('checkOutputAnchors blocks TEAM_* rows and bare player IDs but allows calendar years', () => {
  const teamLeak = checkOutputAnchors(
    '1. Josh Allen - 34.2 pts\n2. TEAM_BUF - 31.0 pts',
    {},
  );
  assert.equal(teamLeak.pass, false);
  assert.match(teamLeak.reason, /TEAM_BUF/);

  const rawIdLeak = checkOutputAnchors(
    'Top trending adds:\n1. 8150 - 14,200 adds\n2. 9226 - 11,100 adds',
    {},
  );
  assert.equal(rawIdLeak.pass, false);
  assert.match(rawIdLeak.reason, /8150/);

  const yearInList = checkOutputAnchors(
    'Assets involved:\n1. 2027 1st-round pick (unvalued in calculator)\n2. Drake Maye (QB, NE)',
    {},
  );
  assert.equal(yearInList.pass, true, yearInList.reason);
});

test('checkDomainRegression catches silent 0-value draft pick verdict', () => {
  const bad = checkDomainRegression(
    'Justin Jefferson (8500) vs Garrett Wilson (6200) + 2027 1st. You lose by 2300 points, reject.',
    { custom_check: 'draft_pick_not_zero' },
  );
  assert.equal(bad.pass, false);

  const good = checkDomainRegression(
    'evaluate_trade values Justin Jefferson at 8500 and Garrett Wilson at 6200, while the 2027 1st is not valued (counted as 0 / incomplete). Factoring in a 2027 1st bridges much of the gap.',
    { custom_check: 'draft_pick_not_zero' },
  );
  assert.equal(good.pass, true, good.reason);
});

test('formatOutputForJudge prepends toolCalls evidence when present', () => {
  const formatted = formatOutputForJudge('Week 16 regular season.', {
    metadata: {
      toolCalls: [
        {
          name: 'get_nfl_state',
          input: {},
          output: '{"season":"2026","week":16}',
          is_error: false,
        },
      ],
    },
  });
  assert.match(formatted, /GROUND TRUTH EVIDENCE/);
  assert.match(formatted, /get_nfl_state/);
  assert.match(formatted, /Week 16 regular season\./);
});

test('formatOutputForJudge truncates a single oversized call to the per-call budget', () => {
  const huge = 'x'.repeat(10000);
  const formatted = formatOutputForJudge('Answer.', {
    metadata: {
      toolCalls: [{ name: 'sleeper_season_stats', input: { season: 2026 }, output: huge }],
    },
  });
  const evidence = formatted.split('=== ASSISTANT FINAL ANSWER')[0];
  assert.match(evidence, /truncated \d+ chars/);
  // 1500 default per-call cap + step header, well under the 18000 total budget.
  assert.ok(evidence.length < 2000, `evidence was ${evidence.length} chars`);
});

test('formatOutputForJudge enforces the hard total evidence budget on a 75-call trace', () => {
  const toolCalls = Array.from({ length: 75 }, (_, i) => ({
    name: ['get_player', 'search_news', 'search_facts', 'get_rankings'][i % 4],
    input: { i, player: `Player ${i}` },
    output: JSON.stringify({
      full_name: `Player ${i}`,
      position: 'WR',
      team: 'SF',
      injury_status: 'Healthy',
      title: `Headline ${i}`,
      published_at: `2026-12-${String((i % 28) + 1).padStart(2, '0')}`,
      bulk: 'z'.repeat(3000),
    }),
    is_error: false,
  }));
  const formatted = formatOutputForJudge('Final recommendation: add Player 3.', {
    metadata: { toolCalls },
  });

  const [evidence, answer] = formatted.split('=== ASSISTANT FINAL ANSWER');
  const evidenceOnly = evidence.replace('=== MCP TOOL CALLS & OUTPUTS (GROUND TRUTH EVIDENCE) ===', '').trim();

  // Hard budget: 18000 chars of evidence, no matter how many calls.
  assert.ok(
    evidenceOnly.length <= formatOutputForJudge.DEFAULT_MAX_TOTAL_CHARS,
    `evidence was ${evidenceOnly.length} chars`,
  );
  // Late steps survive instead of being dropped past the budget.
  assert.match(formatted, /\[Step 75\]/);
  // Repeated tools are compacted to key fields, not raw payloads.
  assert.match(formatted, /\[compacted\]/);
  assert.match(evidenceOnly, /Player 74/);
  assert.doesNotMatch(evidenceOnly, /z{100}/);
  // The graded answer is never truncated by the evidence budget.
  assert.match(answer, /Final recommendation: add Player 3\./);
});

test('compaction keeps headline stats for repeated tools', () => {
  const statCall = (i) => ({
    name: 'sleeper_player_stats',
    input: { player_id: String(i) },
    output: JSON.stringify([
      {
        name: `Player ${i}`,
        position: 'WR',
        team: 'SF',
        stats: { pts_ppr: 18.6, gp: 14, off_snp: 270, bulk: 'x'.repeat(500) },
      },
    ]),
    is_error: false,
  });
  const formatted = formatOutputForJudge('Answer.', {
    metadata: { toolCalls: [statCall(1), statCall(2), statCall(3)] },
  });
  // Rubrics ground on these numbers; compacting them away caused a false
  // "unverified stats" groundedness failure in the first live run.
  assert.match(formatted, /pts_ppr/);
  assert.match(formatted, /18\.6/);
  assert.match(formatted, /off_snp/);
  assert.doesNotMatch(formatted, /x{100}/);
});

test('extractVerdictFromMessage falls back to reasoning when content is empty or elided', () => {
  const verdict = '{"reason": "matches the tool payload", "pass": true, "score": 1}';

  const elided = extractVerdictFromMessage({
    content: '[...]',
    reasoning: `Step-by-step: the answer matches. ${verdict}`,
  });
  assert.equal(elided?.pass, true);
  assert.equal(elided?.score, 1);
  assert.match(elided?.reason ?? '', /matches the tool payload/);

  const empty = extractVerdictFromMessage({ content: '   ', reasoning_content: verdict });
  assert.equal(empty?.pass, true);

  const fenced = extractVerdictFromMessage({
    content: '```json\n{"reason": "grounded", "pass": false, "score": 0.25}\n```',
  });
  assert.equal(fenced?.pass, false);
  assert.equal(fenced?.score, 0.25);

  // Last valid verdict wins when the model restates itself.
  const revised = extractVerdictFromMessage({
    content: 'Draft: {"pass": false, "score": 0} ... Correction follows.\n{"pass": true, "score": 1, "reason": "ok"}',
  });
  assert.equal(revised?.pass, true);

  const unparsable = extractVerdictFromMessage({ content: '[...]', reasoning: 'I cannot decide.' });
  assert.equal(unparsable, null);
});
