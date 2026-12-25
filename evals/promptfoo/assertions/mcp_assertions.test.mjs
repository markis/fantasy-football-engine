import assert from 'node:assert/strict';
import test from 'node:test';
import { createRequire } from 'node:module';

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
