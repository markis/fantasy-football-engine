import assert from 'node:assert/strict';
import test from 'node:test';

import { runSlug, summarizeRuns, utcStamp } from './run-eval.mjs';

// A case's outcome is a rate over runs, not one boolean. Two passes of three is
// visibly different from three of three.
test('summarizeRuns reports a pass rate per case', () => {
  const artifact = (...rows) => ({
    results: {
      results: rows.map(([id, success, error]) => ({
        testCase: { metadata: { id } },
        success,
        error,
      })),
    },
  });
  const rates = summarizeRuns([
    artifact(['flaky', true], ['steady', true], ['broken', false, 'timeout']),
    artifact(['flaky', false, 'timeout'], ['steady', true], ['broken', false, 'timeout']),
    artifact(['flaky', true], ['steady', true], ['broken', false, 'timeout']),
  ]);

  assert.deepEqual(rates, [
    { id: 'broken', passes: 0, runs: 3, errors: 3, passRate: 0 },
    { id: 'flaky', passes: 2, runs: 3, errors: 1, passRate: 2 / 3 },
    { id: 'steady', passes: 3, runs: 3, errors: 0, passRate: 1 },
  ]);

  // A 2/3 flake is a rate, not a failure: only a case that passes none of its
  // runs makes a repeated run fail.
  assert.deepEqual(
    rates.filter((entry) => entry.passes === 0).map((entry) => entry.id),
    ['broken'],
  );
});

test('run artifacts are named from the alias and a UTC stamp', () => {
  assert.equal(utcStamp(new Date('2026-12-25T23:59:58.123Z')), '20261225T235958Z');
  assert.equal(runSlug({ AGENT_GATEWAY_MODEL: 'agent-default' }), 'agent-default');
  assert.equal(runSlug({ AGENT_GATEWAY_MODEL: 'gateway/slow alias' }), 'gateway-slow-alias');
  assert.equal(runSlug({}), 'agent-default');
});
