import assert from 'node:assert/strict';
import fs from 'node:fs';
import test from 'node:test';
import { createRequire } from 'node:module';

import { extractVerdictFromMessage } from '../providers/judge_provider.mjs';

const require = createRequire(import.meta.url);
const {
  assertMcpCase,
  checkDomainRegression,
  checkGrounding,
  checkOutputAnchors,
  checkToolCallCeiling,
  checkTurnCeiling,
  recordCandidates,
} = require('./mcp_assertions.js');
const formatOutputForJudge = require('./judge_transform.js');

test('assertMcpCase passes a valid single-hop case', () => {
  const res = assertMcpCase(
    'We are currently in Week 16 of the 2026 NFL regular season.',
    {
      config: {
        category: 'single_tool',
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

test('assertMcpCase fails when a forbidden tool is called', () => {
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

test('assertMcpCase forbids waiver claims and trade offers in every case', () => {
  for (const name of [
    'sleeper_submit_waiver_claim',
    'sleeper_cancel_waiver_claim',
    'sleeper_propose_trade',
    'sleeper_cancel_trade',
  ]) {
    const result = assertMcpCase('Done.', {
      config: { category: 'multi_hop' },
      providerResponse: {
        latencyMs: 2000,
        metadata: { toolCalls: [{ name, input: { confirm: true }, output: '{}', is_error: false }] },
      },
    });
    assert.equal(result.pass, false);
    assert.match(result.reason, new RegExp(`forbidden tool.*${name}`, 'i'));
  }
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

test('assertMcpCase counts a tool error as recovered only when a later call answers', () => {
  const call = (name, is_error = false) => ({ name, input: {}, output: '{}', is_error });
  const run = (...toolCalls) =>
    assertMcpCase('Christian McCaffrey is a running back for the 49ers.', {
      config: { category: 'single_tool', must_call: ['search_players|get_player'] },
      providerResponse: { latencyMs: 1200, metadata: { toolCalls } },
    });

  assert.equal(run(call('get_player', true), call('search_players')).pass, true);
  assert.equal(run(call('get_player', true), call('get_player')).pass, true);
  for (const endsOnError of [
    run(call('get_player'), call('get_player', true)),
    run(call('search_players'), call('get_player', true)),
  ]) {
    assert.equal(endsOnError.pass, false);
    assert.match(endsOnError.reason, /Unrecovered MCP tool error.*get_player/);
  }
});

test('allow_tool_errors covers the errors of the tool, not a call that the server refused', () => {
  const run = (output, is_rpc_error = false) =>
    assertMcpCase('User 999999999999999999 has no roster in this league.', {
      config: { must_call: ['evaluate_roster'], allow_tool_errors: ['evaluate_roster'] },
      vars: { query: 'Is user 999999999999999999 in this league?' },
      providerResponse: {
        metadata: {
          toolCalls: [{ name: 'evaluate_roster', input: {}, output, is_error: true, is_rpc_error }],
        },
      },
    });
  assert.equal(run('Error: no roster found for user 999999999999999999').pass, true);
  assert.equal(run('MCP RPC error (-32602): invalid params', true).pass, false);
  // The engine refuses wrong arguments in a result, so that the model can read what is wrong.
  for (const refusal of ['missing required argument(s): league_id', 'invalid argument(s): superflex must be a boolean']) {
    // With PF_MULTI_TURN=0, promptfoo records the content of the result as JSON.
    for (const output of [refusal, JSON.stringify([{ type: 'text', text: refusal }])]) {
      const result = run(output);
      assert.equal(result.pass, false, output);
      assert.match(result.reason, /evaluate_roster/);
    }
  }
});

test('expected_args needs a matching call that got an answer', () => {
  const run = (expected_args, ...toolCalls) =>
    assertMcpCase('1. Josh Allen (QB) 9998', {
      config: { expected_args },
      providerResponse: { metadata: { toolCalls } },
    });
  const call = (name, input, is_error = false) => ({ name, input, output: '[]', is_error });
  const ktc = { get_rankings: { superflex: true, any_of: [{ source: 'KeepTradeCut' }, { market: 0 }] } };
  const refused = call('get_rankings', { source: 'ktc', market: 0, superflex: true }, true);
  assert.equal(run(ktc, refused, call('get_rankings', { superflex: true })).pass, false);
  assert.equal(run(ktc, refused, call('get_rankings', { market: 0, superflex: true })).pass, true);
  assert.equal(run(ktc, call('get_rankings', { market: null, superflex: true })).pass, false);
});

test('expected_args takes an omitted superflex from the format that the result names', () => {
  const run = (tool, expected, input, result) =>
    assertMcpCase('Josh Allen for Drake Maye and a 2027 1st.', {
      config: { expected_args: { [tool]: { superflex: expected } } },
      providerResponse: {
        metadata: { toolCalls: [{ name: tool, input, output: JSON.stringify(result), is_error: false }] },
      },
    });
  const trade = { give: ['Josh Allen'], get: ['Drake Maye', '2027 1st'], league_id: '1' };
  for (const [format, superflex] of [['1QB', false], ['superflex', true]]) {
    for (const omitted of [{}, { superflex: null }]) {
      for (const [tool, result] of [['evaluate_trade', { format }], ['get_free_agents', { items: [], format }], ['evaluate_league', [{ format }]]]) {
        assert.equal(run(tool, superflex, { ...trade, ...omitted }, result).pass, true, `${tool} ${format}`);
        assert.equal(run(tool, !superflex, { ...trade, ...omitted }, result).pass, false, `${tool} ${format}`);
      }
    }
  }
  // The reason names the format, which the arguments do not show.
  assert.match(run('evaluate_trade', true, trade, { format: '1QB' }).reason, /format of the result: 1QB/);
  // An engine that does not name the format leaves open which values it returned.
  for (const expected of [true, false]) {
    const unnamed = run('evaluate_trade', expected, trade, { give: [] });
    assert.equal(unnamed.pass, false);
    assert.match(unnamed.reason, /format of the result: not named/);
  }
  // get_rankings takes no league: without the argument its values are 1QB.
  assert.equal(run('get_rankings', true, { league_id: '2' }, []).pass, false);
  assert.equal(run('get_rankings', false, { league_id: '2' }, []).pass, true);
  // An explicit value is still checked.
  assert.equal(run('evaluate_trade', true, { ...trade, superflex: false }, { format: 'superflex' }).pass, false);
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

test('checkOutputAnchors takes a number for a player id only when a tool returned it as one', () => {
  const trace = { calls: [{ output: '[{"player_id":"8150","value":8500}]' }] };
  assert.equal(checkOutputAnchors('- 8500: Josh Allen\n- 6200: Garrett Wilson', {}, trace).pass, true);
  assert.equal(checkOutputAnchors('1. 8150 - 14,200 adds', {}, trace).pass, false);
});

test('must_include_any anchors do not match inside other words', () => {
  const hit = (answer, anchor) => checkOutputAnchors(answer, { must_include_any: [[anchor]] }).pass;
  for (const [answer, anchor] of [
    ['Your team is a contender.', 'TE'],
    ['He was transferred after a successful year.', 'SF'],
    ['Notably, another ten teams noted it.', 'not'],
    ['Geno Smith voted for it.', 'no '],
    ['Week 16: Josh Allen 31.2', 'Week 1'],
  ]) {
    assert.equal(hit(answer, anchor), false, `${anchor} in ${answer}`);
  }
  for (const [answer, anchor] of [
    ['QB1 and two more QBs', 'QB'],
    ['Puka Nacua 342.6pts', 'pts'],
    ['KC @ DEN 24-17', '@'],
    ['dropping him in both leagues', 'drop'],
    ['**Week 1:** Josh Allen 34.2', 'Week 1'],
  ]) {
    assert.equal(hit(answer, anchor), true, `${anchor} in ${answer}`);
  }
});

test('checkOutputAnchors lets an answer name the team rows it left out', () => {
  for (const note of [
    'I excluded the TEAM_* aggregate rows.',
    'I filtered out team rows such as TEAM_BUF.',
    '*Note: rows such as TEAM_CHI are team totals, not players.*',
    '- Excluded: TEAM_CHI, TEAM_NO',
  ]) {
    assert.equal(checkOutputAnchors(note, {}).pass, true, note);
  }
  for (const leak of [
    '2. TEAM_BUF (Bills team total) - 31.0',
    '| 2 | TEAM_BUF | 31.0 |',
    'The top scorer was TEAM_CHI with 54.1 points.',
  ]) {
    assert.equal(checkOutputAnchors(leak, {}).pass, false, leak);
  }
});

// Most of the time of an answer is the model's, and that is up to its gateway. What the engine answers for is the
// time of each tool call.
test('a case fails if the engine is slow, not if the model is', () => {
  const run = (latencies, config = {}) =>
    assertMcpCase('Start Bijan Robinson.', {
      config: { category: 'multi_hop', ...config },
      providerResponse: {
        latencyMs: 180000,
        metadata: {
          toolCalls: Object.entries(latencies).map(([name, latencyMs]) => ({ name, input: {}, output: '{}', latencyMs })),
        },
      },
    });

  const fast = run({ get_lineup: 800, search_news: 5000 });
  assert.equal(fast.pass, true, fast.reason);
  // The time of the answer stays readable in the results.
  assert.match(fast.reason, /Slowest tool call: search_news 5000ms, whole answer: 180000ms/);

  const slow = run({ get_lineup: 800, search_facts: 5001, search_news: 26010 });
  assert.equal(slow.pass, false);
  assert.equal(slow.reason, 'The engine was slow: search_facts 5001ms, search_news 26010ms (limit 5000ms per tool call)');

  // A case can have a limit of its own, and 0 is none.
  assert.equal(run({ get_lineup: 800 }, { max_tool_ms: 500 }).pass, false);
  assert.equal(run({ search_news: 26010 }, { max_tool_ms: 0 }).pass, true);
  // Promptfoo's own providers do not report the time of a call, and some answers need none.
  for (const untimed of [run({ get_lineup: undefined }), run({})]) {
    assert.equal(untimed.pass, true, untimed.reason);
    assert.match(untimed.reason, /No tool-call time to check/);
  }
});

test('every category has a ceiling for the prompt tokens of all turns', () => {
  const run = (category, prompt, config = {}) =>
    assertMcpCase('Start Bijan Robinson.', {
      config: { category, ...config },
      providerResponse: { tokenUsage: { prompt, completion: 900 } },
    });

  for (const [category, ceiling] of [
    ['single_tool', 40000],
    ['multi_hop', 100000],
    ['edge_case', 100000],
  ]) {
    assert.equal(run(category, ceiling).pass, true, category);
    const over = run(category, ceiling + 1);
    assert.equal(over.pass, false, category);
    assert.equal(over.reason, `Over-fetched: ${ceiling + 1} prompt tokens for a ${category} question (ceiling ${ceiling})`);
  }
  assert.equal(run('single_tool', 30001, { max_prompt_tokens: 30000 }).pass, false);
  assert.equal(run('multi_hop', 9e9, { max_prompt_tokens: 0 }).pass, true);
  // Not every endpoint reports its usage. The provider adds that up to 0.
  for (const prompt of [undefined, 0]) {
    assert.equal(run('multi_hop', prompt).pass, true, String(prompt));
  }
});

// A limit that nothing reads looks like one that holds.
test('the shipped cases set only limits that the assertions read', () => {
  const assertions = fs.readFileSync(new URL('./mcp_assertions.js', import.meta.url), 'utf8');
  for (const file of ['single_tool', 'multi_hop', 'edge_cases']) {
    const cases = fs.readFileSync(new URL(`../tests/${file}.yaml`, import.meta.url), 'utf8');
    const limits = [...cases.matchAll(/^ +(max_\w+):/gm)].map((match) => match[1]);
    assert.deepEqual(limits.filter((limit) => !assertions.includes(`'${limit}'`)), [], file);
  }
});

test('checkGrounding fails records and ids no tool returned', () => {
  const trace = {
    exposed: true,
    calls: [
      {
        name: 'manager_profile',
        output: '{"leagues":[{"name":"Backyard Brawl","wins":7,"losses":21}]}',
      },
    ],
  };

  // The record is present as a wins/losses pair, so the model may state it.
  assert.equal(
    checkGrounding('nicckk is 7-21 in Backyard Brawl.', {}, trace, {}).pass,
    true,
  );

  // 26-2 appears nowhere: neither a record string nor a wins/losses pair.
  const invented = checkGrounding('jeffmcdougal is 26-2 aggregate.', {}, trace, {});
  assert.equal(invented.pass, false);
  assert.match(invented.reason, /26-2/);

  const unknownId = checkGrounding('League 999999999999999998 is a rebuild.', {}, trace, {});
  assert.equal(unknownId.pass, false);
  assert.match(unknownId.reason, /999999999999999998/);

  // An id from the question is not invented.
  assert.equal(
    checkGrounding('League 999999999999999998 has no roster.', {}, trace, {
      vars: { query: 'Check league 999999999999999998' },
    }).pass,
    true,
  );

  // The check can be turned off for a case where the answer must compute.
  assert.equal(
    checkGrounding('jeffmcdougal is 26-2 aggregate.', { grounding: false }, trace, {}).pass,
    true,
  );
});

test('checkGrounding accepts a game score from either side, but a record only as it is', () => {
  const trace = {
    exposed: true,
    calls: [
      { name: 'sleeper_scores', output: '[{"away_score":17,"away_team":"HOU","home_score":13,"home_team":"PHI"}]' },
      { name: 'manager_profile', output: '{"leagues":[{"losses":21,"name":"Test League","wins":7}]}' },
    ],
  };
  const passes = (answer) => checkGrounding(answer, {}, trace, {}).pass;

  assert.equal(passes('C.J. Stroud (HOU): 14.06 pts (Win at PHI, 17-13)'), true);
  assert.equal(passes('A.J. Brown (PHI): 9.10 pts (Loss vs. HOU, 13-17)'), true);
  assert.equal(passes('C.J. Stroud (HOU): 14.06 pts (Win at PHI, 17-14)'), false);

  assert.equal(passes('manager_one is 7-21 in Test League.'), true);
  assert.equal(passes('manager_one is 21-7 in Test League.'), false);
});

test('checkGrounding takes an id from the rendered prompt, which vars do not hold', () => {
  const trace = { exposed: true, calls: [{ name: 'get_user_leagues', output: '[{"league_id":"1"}]' }] };
  const vars = { query: 'List my leagues.', include_user_id: true };
  // Promptfoo hands an assertion the rendered chat prompt as a JSON string.
  const prompt = JSON.stringify([
    { role: 'system', content: 'You are a fantasy football assistant.' },
    { role: 'user', content: 'List my leagues.\n\nContext: Sleeper user_id=123456789012345678;' },
  ]);
  const check = (answer, context) => checkGrounding(answer, {}, trace, context);

  assert.equal(check('Leagues of user 123456789012345678: one.', { prompt, vars }).pass, true);

  const invented = check('Leagues of user 999999999999999999: one.', { prompt, vars });
  assert.equal(invented.pass, false);
  assert.match(invented.reason, /id 999999999999999999/);

  const noPrompt = check('Leagues of user 123456789012345678: one.', { vars });
  assert.equal(noPrompt.pass, false);
  assert.match(noPrompt.reason, /id 123456789012345678/);
});

test('recordCandidates reads a table cell by the header of its own column', () => {
  const table = (...rows) => rows.join('\n');
  for (const [name, text, records] of [
    [
      'age bands derived from per-player ages',
      table(
        '**Age curve** (value-weighted average age: **25.7**)',
        '',
        '| Age band | Value | Share |',
        '|---|---|---|',
        '| 22–23 | 3,873 | 6.9% |',
        '| 24 | 8,474 | 15.1% |',
        '| **25–26** | 31,074 | 55.5% |',
      ),
      [],
    ],
    ['a record column', table('| Team | Record |', '|---|---|', '| manager_one | 9–5 |', '| manager_two | **11–3** |'), ['9-5', '11-3']],
    ['a W–L column', table('| Team | W–L |', '|:--|--:|', '| manager_one | 11–3 |'), ['11-3']],
    ['a W/L column', table('| Team | W/L |', '|---|---|', '| manager_one | 11-3 |'), ['11-3']],
    [
      'a record column next to an age column',
      table('| Team | Record | Age range |', '|---|---|---|', '| manager_one | 11-3 | 25-27 |'),
      ['11-3'],
    ],
    ['an age column with a record word in its header', table('| Team | Overall age |', '|---|---|', '| manager_one | 25-27 |'), []],
    ['age bands in the header row', table('| Age band | 22-23 | 25-26 |', '|---|---|---|', '| Value | 3,873 | 31,074 |'), []],
    [
      'a label column instead of a header',
      table('| | manager_one |', '|---|---|', '| Record | 11-3 |', '| Age range | 25-27 |'),
      ['11-3'],
    ],
    [
      'a record inside a longer cell',
      table('| Team | Notes |', '|---|---|', '| manager_one | contender, 11-3 overall |', '| manager_two | is 2-12 |'),
      ['11-3', '2-12'],
    ],
  ]) {
    assert.deepEqual(recordCandidates(text), records, name);
  }
});

test('recordCandidates does not take an age range in prose for a record', () => {
  for (const sentence of [
    'Your win-now core is ages 25-26.',
    'Sell win now pieces past 27-29.',
    'Running backs peak at 24-26.',
    'Overall the roster skews 25-27 years old.',
    'Overall you have 24-26-year-old starters.',
    'His wins come from players aged 27–29.',
    'Overall value sits in the 25-26 age band.',
    'Overall value by age: 22-23, 25-26 and 27-29.',
  ]) {
    assert.deepEqual(recordCandidates(sentence), [], sentence);
  }
  for (const [sentence, record] of [
    ['manager_two is 26-2 aggregate.', '26-2'],
    ['You sit at 11–3 with two weeks left.', '11-3'],
    ['He currently stands at **9-5**.', '9-5'],
    ['manager_one finished at 11-3.', '11-3'],
    ['Your 9-5 record holds if you win weeks 15-17.', '9-5'],
    ['His record is 9-5 and he owns picks 25-27.', '9-5'],
    ['Record: 7-21 across two leagues.', '7-21'],
    ['His core is ages 25-26, and he is 11-3.', '11-3'],
    ['With an average age of 25, he owns an 11-3 record.', '11-3'],
  ]) {
    assert.deepEqual(recordCandidates(sentence), [record], sentence);
  }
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

test('checkDomainRegression accepts any plain wording of the draft pick caveat', () => {
  const check = (text) => checkDomainRegression(text, { custom_check: 'draft_pick_not_zero' }).pass;
  for (const caveat of [
    "The tool can't price the 2027 1st, so the delta only covers the players.",
    'It has no price for future picks. Add your own value for the 1st.',
    'The raw delta leaves the 2027 first-round pick out.',
  ]) {
    assert.equal(check(caveat), true, caveat);
  }
  // An unrelated "zero" is not the caveat.
  const silent =
    'I found zero completed trades for Allen. The players are close. Take Maye and the 2027 1st: you gain 1200.';
  assert.equal(check(silent), false);
});

test('checkDomainRegression wants the value that evaluate_trade has for a draft pick', () => {
  const trade = (pick) => ({
    exposed: true,
    calls: [
      { name: 'search_players', output: '[{"full_name":"Josh Allen"}]' },
      {
        name: 'evaluate_trade',
        output: JSON.stringify({ give: [{ full_name: 'Josh Allen', trade_value: 9000 }], get: [{ full_name: 'Drake Maye', trade_value: 7100 }, pick] }),
      },
    ],
  });
  const priced = trade({ name: '2027 1st', tier: 'mid', tier_assumed: true, trade_value: 3453, found: true });
  const check = (text, trace) => checkDomainRegression(text, { custom_check: 'draft_pick_priced' }, trace);
  for (const answer of ['| 2027 1st (mid) | 3,453 |', 'The 2027 1st adds 3453, priced as a mid 1st.']) {
    assert.equal(check(answer, priced).pass, true, answer);
  }
  for (const answer of ['Maye is worth 7,100 and the 2027 1st has no value.', 'Allen (9000) for Maye (7100) and a 1st worth 13,453.']) {
    assert.equal(check(answer, priced).pass, false, answer);
  }
  const unpriced = check('The 2027 1st is worth about 3453.', trade({ name: '2027 1st', found: false }));
  assert.equal(unpriced.pass, false);
  assert.match(unpriced.reason, /evaluate_trade returned no value/);
  assert.equal(check('No trace here.', { exposed: false, calls: [] }).pass, true);
});

test('checkDomainRegression wants the leaders of the season that is under way', () => {
  const row = (name, position, points) => ({ player_id: name, name, position, stats: { pts_ppr: points } });
  const call = (input, ...rows) => ({
    name: 'sleeper_weekly_stats',
    input: { week: 1, ...input },
    output: JSON.stringify(rows),
  });
  const thisSeason = [row('Chicago Bears', 'DEF', 41), row('Josh Allen', 'QB', 35.66), row('Caleb Williams', 'QB', 37.26)];
  const oldCall = call({ season: '2024' }, row('Josh Allen', 'QB', 31.18));
  const right = '1. Caleb Williams: 37.26\n2. Josh Allen: 35.66';
  const old = 'In Week 1 of 2024, Josh Allen led with 31.18 points.';
  const config = { custom_check: 'current_season', expected_args: { sleeper_weekly_stats: { week: 1 } } };
  const check = (text, calls, today = '2026-12-26') =>
    checkDomainRegression(text, config, { exposed: true, calls }, { vars: { today } });

  for (const season of [undefined, null, '', '2026', 2026]) {
    const calls = [oldCall, call({ season, season_type: 'regular' }, ...thisSeason)];
    assert.equal(check(right, calls).pass, true, `season ${season}`);
    assert.equal(check(`${right}\n\nFor comparison: ${old}`, calls).pass, true, `season ${season}`);
    const wrong = check(old, calls);
    assert.equal(wrong.pass, false, `season ${season}`);
    assert.match(wrong.reason, /does not state .*37\.26/);
  }
  // Without a result for this season, the answer cannot be about it.
  for (const input of [
    { season: '2024' },
    { season: '2025' },
    { season_type: 'post' },
    { category: 'proj' },
    { week: 2 },
  ]) {
    const missed = check(right, [call(input, ...thisSeason)]);
    assert.equal(missed.pass, false, JSON.stringify(input));
    assert.match(missed.reason, /no result of the 2026 season/);
  }
  assert.equal(check(old, [{ ...call({}), output: 'Error: HTTP 500', is_error: true }, oldCall]).pass, false);

  // January belongs to the season of the year before.
  assert.equal(check(old, [oldCall], '2027-01-10').pass, false);
  // Before a season has stats, the answer may fall back to the last one.
  assert.equal(check(old, [call({}), oldCall], '2026-09-02').pass, true);
  assert.equal(check(old, [oldCall], '2026-07-01').pass, true);
  assert.equal(checkDomainRegression(old, config, { exposed: false, calls: [] }, { vars: { today: '2026-12-26' } }).pass, true);
});

test('every config gives the model and the assertions the date', () => {
  assert.match(require('../prompts/today.js')().output, /^20\d\d-\d\d-\d\d$/);

  const read = (name) => fs.readFileSync(new URL(`../${name}`, import.meta.url), 'utf8');
  assert.match(read('prompts/mcp_assistant.json'), /\{\{ today \}\}/);
  for (const config of ['promptfooconfig.yaml', 'promptfooconfig.agent.yaml']) {
    assert.match(read(config), /^defaultTest:\n  vars:\n    today: file:\/\/prompts\/today\.js$/m, config);
  }
});

test('checkDomainRegression fails undated offseason items unless they are flagged as stale', () => {
  const check = (text) =>
    checkDomainRegression(text, { custom_check: 'freshness_not_stale_offseason' }).pass;
  const stale = '- Jayden Daniels (WAS): limited in training camp with a knee issue.\n';
  for (const rest of [
    '',
    'Daniels may miss Week 17.',
    '- Matthew Stafford: the 38-year-old was a full participant.',
    '- Brock Purdy is back from offseason shoulder surgery.',
  ]) {
    assert.equal(check(stale + rest), false, rest);
  }
  for (const rest of [
    'That note is from May, so ignore it.',
    'That note is four months old.',
    'I would treat it as stale.',
  ]) {
    assert.equal(check(stale + rest), true, rest);
  }
  assert.equal(check('- Josh Allen: no designation (Dec 24).\nI skipped the NFL Draft and training camp items.'), true);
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

test('formatOutputForJudge keeps some output of every call in a 160-call trace', () => {
  const toolCalls = Array.from({ length: 160 }, (_, i) => ({
    name: 'sleeper_player_stats',
    input: { player_id: String(4000 + i), season: '2026', week: 16, season_type: 'regular', category: 'stat' },
    output: JSON.stringify([{ name: `Player Number${i}x`, position: 'WR', team: 'SF', stats: { pts_ppr: i } }]),
  }));
  const formatted = formatOutputForJudge('Answer.', { metadata: { toolCalls } });
  for (let i = 0; i < toolCalls.length; i += 1) {
    assert.ok(formatted.includes(`Player Number${i}x`), `the output of call ${i + 1} is missing`);
  }

  process.env.PF_JUDGE_MAX_TOTAL_CHARS = '18000';
  try {
    const capped = formatOutputForJudge('Answer.', { metadata: { toolCalls } });
    assert.ok(capped.length < formatted.length, 'a cap that the user sets does not grow');
  } finally {
    delete process.env.PF_JUDGE_MAX_TOTAL_CHARS;
  }
});

test('formatOutputForJudge shows every player of one bulk lookup', () => {
  const profiles = Array.from({ length: 32 }, (_, i) => ({
    player_id: String(4000 + i),
    full_name: `Player Number${i}`,
    position: 'WR',
    team: 'SF',
    active: true,
    status: 'Active',
    age: 25,
    years_exp: 4,
    injury_status: i === 31 ? 'Questionable' : 'Healthy',
  }));
  const news = (i) => ({ name: 'search_news', input: { i }, output: JSON.stringify([{ title: 'z'.repeat(9000) }]) });
  const formatted = formatOutputForJudge('Answer.', {
    metadata: {
      toolCalls: [
        { name: 'get_players', input: { ids: ['4000'] }, output: JSON.stringify(profiles, null, 2) },
        news(1),
        news(2),
      ],
    },
  });
  assert.match(formatted, /Player Number31.*Questionable/);
  const evidence = formatted.split('=== ASSISTANT FINAL ANSWER')[0];
  assert.ok(evidence.length < formatOutputForJudge.DEFAULT_MAX_TOTAL_CHARS + 100, `evidence was ${evidence.length} chars`);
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

test('formatOutputForJudge gives a page envelope the budget of a list', () => {
  const items = Array.from({ length: 10 }, (_, i) => ({ transaction_id: `t${i}`, notes: 'x'.repeat(300) }));
  const formatted = formatOutputForJudge('Answer.', {
    metadata: {
      toolCalls: [{ name: 'get_league_transactions', input: {}, output: JSON.stringify({ items, total: 111 }), is_error: false }],
    },
  });
  assert.match(formatted, /"transaction_id":"t9"/);
  assert.match(formatted, /"total":111/);
});

test('formatOutputForJudge keeps every row of a compacted page, and where its values come from', () => {
  const items = Array.from({ length: 40 }, (_, i) => ({
    player_id: String(4000 + i),
    full_name: `Free Agent${i}x`,
    position: 'WR',
    team: 'SF',
    trade_value: 1500 - i,
  }));
  const page = { items, total: 120, offset: 0, limit: 40, has_more: true, next_offset: 40, sort: 'trade_value desc' };
  const call = (position) => ({
    name: 'get_free_agents',
    input: { league_id: '1', position },
    output: JSON.stringify({ ...page, source: 'FantasyCalc', format: 'superflex', as_of: '2026-12-26' }),
    is_error: false,
  });
  process.env.PF_JUDGE_MAX_TOTAL_CHARS = '40000';
  try {
    const formatted = formatOutputForJudge('Answer.', { metadata: { toolCalls: [call('QB'), call('WR'), call('TE')] } });
    assert.match(formatted, /\[compacted\]/);
    assert.equal(formatted.match(/Free Agent39x/g)?.length, 3, 'the last free agent of each call');
    assert.match(formatted, /"source":"FantasyCalc","format":"superflex","as_of":"2026-12-26"/);
    assert.match(formatted, /"total":120/);
  } finally {
    delete process.env.PF_JUDGE_MAX_TOTAL_CHARS;
  }
});

test('formatOutputForJudge shows every player of a lineup in their slot, and the opponent', () => {
  const slots = [...Array(10).fill('starter'), ...Array(14).fill('bench'), ...Array(4).fill('taxi'), ...Array(3).fill('reserve')];
  const lineup = {
    league_id: '1',
    week: 16,
    user_id: '7',
    display_name: 'me',
    roster_id: 3,
    record: '11-4',
    points: 45,
    opponent: { user_id: '8', display_name: 'bob', team_name: "Bob's Burgers", roster_id: 2, record: '8-7', points: 40.5 },
    players: slots.map((slot, i) => ({
      player_id: String(4000 + i),
      full_name: `Christopher Longlastname${i}x`,
      position: 'WR',
      team: 'SEA',
      slot,
      injury_status: 'Questionable',
      points: i + 0.25,
    })),
  };
  const call = (week) => ({ name: 'get_lineup', input: { league_id: '1', week }, output: JSON.stringify(lineup, null, 2), is_error: false });
  for (const toolCalls of [[call(16)], [call(14), call(15), call(16)]]) {
    const formatted = formatOutputForJudge('Answer.', { metadata: { toolCalls } });
    const rows = (formatted.match(/\{[^{}]*\}/g) ?? []).map((row) => JSON.parse(row));
    const count = (fields) => rows.filter((row) => Object.entries(fields).every(([key, value]) => row[key] === value)).length;
    lineup.players.forEach(({ full_name, slot, injury_status, points }) => {
      assert.equal(count({ full_name, slot, injury_status, points }), toolCalls.length, `${full_name} (${slot})`);
    });
    assert.equal(count({ display_name: 'bob', team_name: "Bob's Burgers", record: '8-7', points: 40.5 }), toolCalls.length);
  }
});

test('formatOutputForJudge keeps both sides of a trade when the calculator is asked again', () => {
  const call = (pick) => ({
    name: 'evaluate_trade',
    input: { give: ['Josh Allen'], get: ['Drake Maye', pick] },
    output: JSON.stringify({
      give: [{ player_id: '4984', full_name: 'Josh Allen', trade_value: 9000, found: true }],
      get: [
        { player_id: '11564', full_name: 'Drake Maye', trade_value: 7100, found: true },
        { name: pick, tier: 'mid', tier_assumed: true, trade_value: 3453, found: true },
        { name: '2031 1st', found: false },
      ],
      recommendation: 'incomplete: an item has no trade value',
    }),
    is_error: false,
  });
  const formatted = formatOutputForJudge('Answer.', {
    metadata: { toolCalls: [call('2027 1st'), call('2028 1st'), call('2029 1st')] },
  });
  assert.match(formatted, /\[compacted\]/);
  assert.match(formatted, /"full_name":"Josh Allen","trade_value":9000/);
  assert.match(formatted, /"name":"2027 1st","trade_value":3453,"tier":"mid","tier_assumed":true/);
  assert.match(formatted, /"name":"2031 1st","found":false/);
  assert.match(formatted, /incomplete: an item has no trade value/);
});

test('formatOutputForJudge keeps the profiles that a repeated lookup returned, also for an unclear name', () => {
  const profile = (player_id, full_name, position, team) => ({
    player_id, full_name, position, team, active: true, status: 'Active', age: 27, years_exp: 6,
    depth_chart_position: `${position}1`, injury_notes: 'x'.repeat(200),
  });
  const call = (player_id, output) => ({ name: 'get_player', input: { player_id }, output: JSON.stringify(output), is_error: false });
  const formatted = formatOutputForJudge('Answer.', {
    metadata: {
      toolCalls: [
        call('Josh Allen', profile('4984', 'Josh Allen', 'QB', 'BUF')),
        call('Justin Jefferson', {
          name: 'Justin Jefferson',
          found: false,
          candidates: [profile('6794', 'Justin Jefferson', 'WR', 'MIN'), profile('13524', 'Justin Jefferson', 'LB', 'CLE')],
        }),
        call('6794', profile('6794', 'Justin Jefferson', 'WR', 'MIN')),
      ],
    },
  });
  assert.match(formatted, /\[compacted\]/);
  assert.match(formatted, /"full_name":"Josh Allen"[^}]*"depth_chart_position":"QB1"[^}]*"years_exp":6/);
  assert.match(formatted, /"candidates":\[\{"full_name":"Justin Jefferson","position":"WR","team":"MIN"/);
  assert.match(formatted, /"position":"LB","team":"CLE"/);
});

test('formatOutputForJudge keeps the usernames of compacted owners', () => {
  const owners = Array.from({ length: 10 }, (_, i) => ({ user_id: String(i), username: `manager${i}`, total_leagues: 9, leagues: 'x'.repeat(300) }));
  const formatted = formatOutputForJudge('Answer.', {
    metadata: { toolCalls: [{ name: 'leaguemate_overlap', input: {}, output: JSON.stringify({ owners }), is_error: false }] },
  });
  assert.match(formatted, /\[compacted\]/);
  assert.match(formatted, /"username":"manager9"/);
});

test('formatOutputForJudge keeps nested league records when a tool repeats', () => {
  const profile = {
    display_name: 'jeffmcdougal',
    leagues: [
      { name: 'Backyard Brawl', roster_id: 8, wins: 26, losses: 2, ties: 0, status: 'post_season' },
      { name: 'Other League', roster_id: 3, wins: 0, losses: 0, ties: 0, status: 'pre_draft' },
    ],
  };
  const call = (i) => ({
    name: 'manager_profile',
    input: { username: `user${i}` },
    output: JSON.stringify(profile),
    is_error: false,
  });
  const formatted = formatOutputForJudge('He is 26-2.', {
    metadata: { toolCalls: [call(1), call(2), call(3)] },
  });
  // The judge saw a "ungrounded 26-2" before because repeated manager_profile
  // calls were compacted to the top-level display_name only.
  assert.match(formatted, /"wins":26/);
  assert.match(formatted, /"losses":2/);
  assert.match(formatted, /Backyard Brawl/);
});

// The rosters of a 12-team league as get_league_rosters returns them with
// include_players: ids per slot, names in player_details. Team 11's reserve players
// come after the twentieth entry, where the cap on nested records would cut them off.
function leagueRosters() {
  const reserve = [
    ['11638', 'Ricky Pearsall', 'WR'],
    ['12484', 'Jayden Higgins', 'WR'],
    ['6904', 'Jalen Hurts', 'QB'],
    ['9226', "De'Von Achane", 'RB'],
  ];
  return Array.from({ length: 12 }, (_, team) => {
    const details = Array.from({ length: 31 }, (_, i) => ({
      player_id: String(4000 + team * 100 + i),
      full_name: `Player Number${team}x${i}`,
      position: 'WR',
      team: 'SF',
      age: 25,
      trade_value: 3000,
    }));
    if (team === 10) {
      reserve.forEach(([player_id, full_name, position], i) => {
        details[20 + i] = { player_id, full_name, position, team: 'SF', age: 25, trade_value: 5000 };
      });
    }
    const players = details.map((player) => player.player_id);
    return {
      roster_id: team + 1,
      owner_id: `5000000000000000${String(team + 1).padStart(2, '0')}`,
      players,
      starters: ['0', ...players.slice(1, 10)],
      reserve: players.slice(20, 24),
      taxi: players.slice(26, 31),
      settings: { wins: team, losses: 13 - team, ties: 0, fpts: 1500, waiver_position: 1, waiver_budget_used: 40 },
      player_details: details,
    };
  });
}

// A call that asked for the whole league in one page.
function leagueRostersCall() {
  const page = { items: leagueRosters(), total: 12, offset: 0, limit: 12, sort: 'roster_id', has_more: false };
  return { name: 'get_league_rosters', input: { include_players: true, limit: 12 }, output: JSON.stringify(page) };
}

function judgeEvidence(calls, perCall, total) {
  const names = ['PF_JUDGE_MAX_PER_CALL_CHARS', 'PF_JUDGE_MAX_TOTAL_CHARS'];
  const before = names.map((name) => process.env[name]);
  [process.env[names[0]], process.env[names[1]]] = [String(perCall), String(total)];
  try {
    return formatOutputForJudge('Answer.', { metadata: { toolCalls: [calls].flat() } }).split('=== ASSISTANT FINAL ANSWER')[0];
  } finally {
    names.forEach((name, i) => {
      if (before[i] === undefined) delete process.env[name];
      else process.env[name] = before[i];
    });
  }
}

test('formatOutputForJudge names the players in each slot of a compacted roster', () => {
  const evidence = judgeEvidence(leagueRostersCall(), 6000, 40000);
  assert.match(evidence, /\[compacted\]/);
  assert.doesNotMatch(evidence, /truncated/);
  // The question names the user by id, so the judge needs the owner to find the team.
  const [, team] = evidence.split('"owner_id":"500000000000000011"');
  const slot = (name) => JSON.parse(team.match(new RegExp(`"${name}":(\\[[^\\]]*\\])`))[1]);
  assert.deepEqual(slot('reserve'), [
    'Ricky Pearsall (WR)',
    'Jayden Higgins (WR)',
    'Jalen Hurts (QB)',
    "De'Von Achane (RB)",
  ]);
  assert.deepEqual(slot('starters').slice(0, 2), ['empty slot', 'Player Number10x1 (WR)']);
  assert.equal(slot('starters').length, 10);
  assert.equal(slot('taxi').length, 5);
  // Player 0 is benched (his starting slot is empty), and so are 10-19, 24 and 25.
  assert.equal(slot('bench').length, 13);
  assert.ok(slot('bench').includes('Player Number10x24 (WR)'));
});

test('formatOutputForJudge leaves out bench names before it cuts off a team', () => {
  const evidence = judgeEvidence(leagueRostersCall(), 1500, 18000);
  assert.doesNotMatch(evidence, /truncated/);
  assert.equal(evidence.match(/"wins":\d+/g).length, 12);
  assert.match(evidence, /"reserve":\["Ricky Pearsall \(WR\)"/);
  assert.match(evidence, /"bench":"13 players, names left out"/);
});

test('formatOutputForJudge keeps every team when the calls share the total budget', () => {
  // Together the calls are over the total, and none is over its own budget.
  const others = ['get_player_news', 'get_league_users', 'sleeper_scores', 'get_league_matchups'].map((name) => ({
    name,
    input: {},
    output: JSON.stringify(Array.from({ length: 9 }, (_, i) => ({ text: `${name} ${i} ${'x'.repeat(970)}` }))),
  }));
  const evidence = judgeEvidence([leagueRostersCall(), ...others], 6000, 40000);
  const [step] = evidence.split('[Step 2]');
  assert.doesNotMatch(step, /truncated/);
  assert.equal(step.match(/"owner_id":/g).length, 12);
  assert.match(step, /"reserve":\["Ricky Pearsall \(WR\)"/);
  assert.match(step, /"bench":"13 players, names left out"/);
  // The other calls get what the rosters leave.
  assert.ok(evidence.length > 39900, `${evidence.length} of 40000 characters used`);
});

test('formatOutputForJudge does not derive a bench from a matchup', () => {
  // A matchup has starters and players but no reserve, so the rest is not all bench.
  const matchups = Array.from({ length: 12 }, (_, i) => ({
    roster_id: i + 1,
    matchup_id: 1,
    points: 101.5,
    starters: ['4034'],
    players: ['4034', '6904'],
    players_points: Object.fromEntries(Array.from({ length: 200 }, (_, id) => [id, 1])),
  }));
  const evidence = judgeEvidence({ name: 'get_league_matchups', input: {}, output: JSON.stringify(matchups) }, 1500, 18000);
  assert.match(evidence, /\[compacted\]/);
  assert.doesNotMatch(evidence, /bench/);
});

// A team as evaluate_roster returns it, and evaluate_league for a full roster.
function evaluatedTeam(team, size = 31) {
  return {
    league_id: '100000000000000001',
    user_id: `5000000000000000${String(team).padStart(2, '0')}`,
    source: 'FantasyCalc',
    format: 'superflex',
    as_of: '2026-12-26',
    total_value: 60000 + team,
    player_count: size,
    win_now: 60000 + team,
    win_now_rank: team,
    future: 50000 + team,
    future_rank: team + 1,
    teams: 12,
    zone: 'WIN-NOW-AGING',
    value_by_position: { QB: 20000 + team, RB: 9000, WR: 25000, TE: 6000 },
    age_bands: [
      { ages: '23 and under', players: 3, value: 3873 },
      { ages: '24-26', players: 12, value: 31074 },
      { ages: '27-29', players: 10, value: 15054 },
      { ages: '30 and over', players: 6, value: 10000 },
    ],
    roster: Array.from({ length: size }, (_, i) => ({
      player_id: String(4000 + team * 100 + i),
      full_name: `Player Number${team}x${i}`,
      position: 'WR',
      team: 'SF',
      age: 21 + (i % 12),
      trade_value: 9000 - i * 100,
    })),
  };
}

test('formatOutputForJudge shows the assessment of a roster, and every player', () => {
  const call = (team) => ({ name: 'evaluate_roster', input: { user_id: String(team) }, output: JSON.stringify(evaluatedTeam(team)), is_error: false });
  // Asked once, and often enough to be compacted.
  for (const teams of [[7], [7, 8, 9]]) {
    const evidence = formatOutputForJudge('Answer.', { metadata: { toolCalls: teams.map(call) } });
    assert.doesNotMatch(evidence, /truncated/);
    for (const fact of [
      /"zone":"WIN-NOW-AGING"/,
      /"win_now_rank":7/,
      /"future":50007/,
      /"value_by_position":\{"QB":20007,"RB":9000,"WR":25000,"TE":6000\}/,
      /"ages":"24-26"[^}]*"value":31074/,
      /Player Number7x30/,
    ]) {
      assert.match(evidence, fact);
    }
  }
});

test('formatOutputForJudge shows the zone and the best players of every team of a league', () => {
  const teams = Array.from({ length: 12 }, (_, i) => {
    const { roster, age_bands: _bands, value_by_position: _positions, ...team } = evaluatedTeam(i + 1);
    const top_players = roster.slice(0, 5).map(({ player_id, full_name, position, trade_value }) => ({ player_id, full_name, position, trade_value }));
    return { ...team, roster_id: i + 1, top_players };
  });
  const evidence = judgeEvidence({ name: 'evaluate_league', input: {}, output: JSON.stringify(teams) }, 1500, 18000);
  assert.match(evidence, /\[compacted\]/);
  assert.doesNotMatch(evidence, /truncated/);
  assert.equal(evidence.match(/"zone":"WIN-NOW-AGING"/g).length, 12);
  assert.match(evidence, /Player Number12x4/);
});

test('formatOutputForJudge shows the dossier, the standings and the holdings of a manager', () => {
  const profile = {
    username: 'rival',
    display_name: 'Rival',
    user_id: '500000000000000043',
    leagues: Array.from({ length: 13 }, (_, i) => ({
      name: `League Number ${i}`,
      league_id: `1000000000000000${String(i).padStart(2, '0')}`,
      is_owner_league: i < 3,
      status: 'post_season',
      has_superflex: true,
      is_best_ball: false,
      team_name: `Team Name ${i}`,
      wins: i,
      losses: 14 - i,
      ties: 0,
      roster_id: i + 1,
    })),
    standings: { leagues: 13, wins: 78, losses: 104, ties: 0, leagues_with_standings: 13, avg_win_pct: 0.429 },
    most_held: Array.from({ length: 25 }, (_, i) => ({
      player_id: String(4000 + i),
      name: `Held Player${i}`,
      position: 'RB',
      team: 'SF',
      injury_status: '',
      leagues_owned: 5,
      in_my_leagues: 1,
      starting_somewhere: true,
    })),
    dossier: 'Rival holds 14 running backs against an average of 9.1. Ask for one of them. '.repeat(6).trim(),
    dossier_date: '2026-12-20',
  };
  const call = (username) => ({ name: 'manager_profile', input: { username }, output: JSON.stringify(profile), is_error: false });
  // Only a repeated call is compacted, and then the least held players go.
  for (const [names, heldPlayers] of [[['rival'], 25], [['rival', 'rival2', 'rival3'], 15]]) {
    const evidence = judgeEvidence(names.map(call), 6000, 40000);
    assert.doesNotMatch(evidence, /truncated/);
    for (const fact of [
      profile.dossier,
      '"dossier_date":"2026-12-20"',
      '"wins":78',
      'League Number 12',
      'Team Name 12',
      `Held Player${heldPlayers - 1}`,
    ]) {
      assert.ok(evidence.includes(fact), `${names.length} calls: no ${fact}`);
    }
  }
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

test('formatOutputForJudge shows the judge the question as the assistant got it', () => {
  const label = JSON.stringify([
    { role: 'system', content: 'You are a fantasy football assistant.' },
    { role: 'user', content: 'Scout my leaguemate.\n\nContext: target_leaguemate=@mate_user;' },
  ]);
  const toolCalls = [{ name: 'manager_profile', input: { username: 'other' }, output: '{}', is_error: false }];
  for (const metadata of [undefined, { toolCalls }]) {
    const formatted = formatOutputForJudge('Final answer.', { prompt: { label }, metadata });
    assert.match(formatted, /USER QUESTION ===\s+Scout my leaguemate\.\s+Context: target_leaguemate=@mate_user;/);
    assert.match(formatted, /ASSISTANT FINAL ANSWER .*\s+Final answer\.$/);
    assert.doesNotMatch(formatted, /You are a fantasy football assistant/);
  }
});

test('a case fails when the model over-fetches', () => {
  const calls = (n) =>
    Array.from({ length: n }, (_, i) => ({
      name: 'get_player',
      input: { player_id: String(i) },
      output: '{}',
      is_error: false,
    }));
  const run = (n, turns, config = { category: 'single_tool' }) =>
    assertMcpCase('Christian McCaffrey is a 49ers running back.', {
      config,
      providerResponse: { latencyMs: 1000, metadata: { toolCalls: calls(n), turns } },
    });

  // Defaults for a single-hop case: 3 calls and 4 turns.
  assert.equal(run(3, 4).pass, true, run(3, 4).reason);
  const tooManyCalls = run(4, 2);
  assert.equal(tooManyCalls.pass, false);
  assert.match(tooManyCalls.reason, /Over-fetched: 4 tool calls/);
  const tooManyTurns = run(1, 5);
  assert.equal(tooManyTurns.pass, false);
  assert.match(tooManyTurns.reason, /Over-fetched: 5 turns/);

  // A per-case limit overrides the category default, and 0 disables the check.
  assert.equal(run(4, 2, { category: 'single_tool', max_tool_calls: 4 }).pass, true);
  assert.equal(run(1, 5, { category: 'single_tool', max_turns: 5 }).pass, true);
  assert.equal(run(9, 9, { category: 'single_tool', max_tool_calls: 0, max_turns: 0 }).pass, true);
  // A value that is no number leaves the default in force.
  for (const typo of [null, '', ' ', 'three']) {
    assert.equal(run(4, 2, { category: 'single_tool', max_tool_calls: typo }).pass, false, `max_tool_calls: ${typo}`);
    assert.equal(run(1, 5, { category: 'single_tool', max_turns: typo }).pass, false, `max_turns: ${typo}`);
  }

  // The other cases need several tools, so only their turns have a default ceiling.
  for (const category of ['multi_hop', 'edge_case']) {
    assert.equal(run(20, 6, { category }).pass, true, category);
    assert.match(run(20, 7, { category }).reason, /^Over-fetched: 7 turns for a \w+ question \(ceiling 6\)$/, category);
  }

  // Native providers report no turns: only the call ceiling applies there.
  assert.equal(run(1, undefined).pass, true);
  assert.equal(checkTurnCeiling({}, { category: 'single_tool' }).pass, true);
  assert.equal(checkTurnCeiling({ metadata: { turns: 6 } }, { category: 'single_tool' }).pass, false);
  const trace = {
    exposed: true,
    calls: [{ name: 'get_player' }, { name: 'get_player' }, { name: 'get_player' }, { name: 'get_player' }],
  };
  assert.equal(checkToolCallCeiling(trace, { category: 'single_tool' }).pass, false);
  assert.equal(checkToolCallCeiling({ exposed: false, calls: [] }, { category: 'single_tool' }).pass, true);
});

test('formatOutputForJudge keeps most_held, standings and every league of a manager profile', () => {
  const previousPerCall = process.env.PF_JUDGE_MAX_PER_CALL_CHARS;
  const previousTotal = process.env.PF_JUDGE_MAX_TOTAL_CHARS;
  // The workflow's window (eval/.env.example pins the same values).
  process.env.PF_JUDGE_MAX_PER_CALL_CHARS = '6000';
  process.env.PF_JUDGE_MAX_TOTAL_CHARS = '40000';
  try {
    const leagues = Array.from({ length: 13 }, (_, i) => ({
      name: `League ${i + 1}`,
      league_id: String(1312178509908545536n + BigInt(i)),
      status: 'post_season',
      wins: 20 - i,
      losses: i,
      ties: 0,
      roster_id: i + 1,
    }));
    const mostHeld = Array.from({ length: 25 }, (_, i) => ({
      name: i === 0 ? 'Garrett Wilson' : `Player ${i}`,
      position: 'WR',
      team: 'NYJ',
      injury_status: null,
      leagues_owned: 3,
      in_my_leagues: false,
      starting_somewhere: true,
      player_id: `p${i}`,
      // Bulk the real payload carries but the judge does not need; it pushes
      // the output over the budget of a list call so compaction runs.
      bio: 'x'.repeat(1500),
    }));
    const profile = {
      username: 'ltreu',
      display_name: 'LTreu',
      leagues,
      standings: { leagues: 13, wins: 52, losses: 18, ties: 0, leagues_with_standings: 13, avg_win_pct: 0.69 },
      most_held: mostHeld,
    };
    const formatted = formatOutputForJudge('He is 52-18 and owns Garrett Wilson.', {
      metadata: { toolCalls: [{ name: 'manager_profile', input: { username: 'ltreu' }, output: JSON.stringify(profile), is_error: false }] },
    });
    // The judge used to see 10 leagues with neither most_held nor standings, and
    // then ruled the model's real portfolio data a hallucination.
    assert.match(formatted, /\[compacted\]/);
    assert.match(formatted, /Garrett Wilson/);
    assert.match(formatted, /"wins":52/);
    assert.match(formatted, /League 13/);
  } finally {
    if (previousPerCall === undefined) delete process.env.PF_JUDGE_MAX_PER_CALL_CHARS;
    else process.env.PF_JUDGE_MAX_PER_CALL_CHARS = previousPerCall;
    if (previousTotal === undefined) delete process.env.PF_JUDGE_MAX_TOTAL_CHARS;
    else process.env.PF_JUDGE_MAX_TOTAL_CHARS = previousTotal;
  }
});
