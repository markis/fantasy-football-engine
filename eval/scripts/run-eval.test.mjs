import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import test from 'node:test';
import { fileURLToPath } from 'node:url';

import { REPO_ROOT, runSlug, summarizeRuns, utcStamp } from './run-eval.mjs';

// REPO_ROOT has to be the repository itself: the git SHA in the artefact name
// and the repo-root .env are both resolved from it. One '..' too many makes it
// the parent directory, and then every run is named "unknown".
test('REPO_ROOT is the repository root, not its parent', () => {
  assert.equal(REPO_ROOT, path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..', '..'));
  assert.ok(fs.existsSync(path.join(REPO_ROOT, '.git')), `${REPO_ROOT} is not a git repository`);
  assert.ok(fs.existsSync(path.join(REPO_ROOT, 'eval', 'promptfooconfig.yaml')), 'eval/ is not below REPO_ROOT');
  assert.ok(fs.existsSync(path.join(REPO_ROOT, 'go.mod')), 'go.mod is not below REPO_ROOT');
});

// A case's outcome is a rate over runs, not one boolean. Two passes of three is
// visibly different from three of three.
test('summarizeRuns reports a pass rate per case', () => {
  const artifact = (...rows) => ({
    results: {
      // As promptfoo writes them: a failed assertion (1) sets error as well, a
      // case that could not be graded has failureReason 2.
      results: rows.map(([id, success, failureReason = 0]) => ({
        testCase: { metadata: { id } },
        success,
        failureReason,
        error: failureReason ? 'why it did not pass' : null,
      })),
    },
  });
  const rates = summarizeRuns([
    artifact(['flaky', true], ['steady', true], ['broken', false, 2]),
    artifact(['flaky', false, 1], ['steady', true], ['broken', false, 1]),
    artifact(['flaky', true], ['steady', true], ['broken', false, 2]),
  ]);

  assert.deepEqual(rates, [
    { id: 'broken', passes: 0, runs: 3, errors: 2, passRate: 0 },
    { id: 'flaky', passes: 2, runs: 3, errors: 0, passRate: 2 / 3 },
    { id: 'steady', passes: 3, runs: 3, errors: 0, passRate: 1 },
  ]);
});

import { failingCases, hasIncompleteRun } from './run-eval.mjs';

test('repeats fail on a case that never passes, not on a flake', () => {
  const rates = [
    { id: 'broken', passes: 0, runs: 3 },
    { id: 'flaky', passes: 1, runs: 3 },
    { id: 'steady', passes: 3, runs: 3 },
  ];
  assert.deepEqual(failingCases(rates).map((entry) => entry.id), ['broken']);
});

test('side-by-side providers get their own rate and verdict', () => {
  // Both agent-mode providers are the same file, so only the label differs.
  const row = (label, success) => ({
    testCase: { metadata: { id: 'case' } },
    provider: { id: 'file://providers/mcp_agent_provider.mjs', label },
    success,
  });
  const run = { results: { results: [row('gemini:b', false), row('agentgateway:a', true)] } };
  const rates = summarizeRuns([run, run]);
  assert.deepEqual(rates, [
    { id: 'case', provider: 'agentgateway:a', passes: 2, runs: 2, errors: 0, passRate: 1 },
    { id: 'case', provider: 'gemini:b', passes: 0, runs: 2, errors: 0, passRate: 0 },
  ]);
  assert.deepEqual(failingCases(rates).map((entry) => entry.provider), ['gemini:b']);
});

test('a run that crashed or stopped early is incomplete', () => {
  const run = (rows) => ({ results: { results: Array(rows).fill({}) } });
  assert.equal(hasIncompleteRun([run(2), run(2)]), false);
  assert.equal(hasIncompleteRun([run(2), null]), true);
  assert.equal(hasIncompleteRun([run(2), run(1)]), true);
  assert.equal(hasIncompleteRun([run(0), run(0)]), true);
});

test('run artifacts are named from the alias and a UTC stamp', () => {
  assert.equal(utcStamp(new Date('2026-12-25T23:59:58.123Z')), '20261225T235958Z');
  assert.equal(runSlug({ AGENT_GATEWAY_MODEL: 'agent-default' }), 'agent-default');
  assert.equal(runSlug({ AGENT_GATEWAY_MODEL: 'gateway/slow alias' }), 'gateway-slow-alias');
  assert.equal(runSlug({}), 'agent-default');
});
