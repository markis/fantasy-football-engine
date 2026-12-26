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
});

test('run artifacts are named from the alias and a UTC stamp', () => {
  assert.equal(utcStamp(new Date('2026-12-25T23:59:58.123Z')), '20261225T235958Z');
  assert.equal(runSlug({ AGENT_GATEWAY_MODEL: 'agent-default' }), 'agent-default');
  assert.equal(runSlug({ AGENT_GATEWAY_MODEL: 'gateway/slow alias' }), 'gateway-slow-alias');
  assert.equal(runSlug({}), 'agent-default');
});
