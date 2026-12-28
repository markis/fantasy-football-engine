import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import test from 'node:test';
import { fileURLToPath } from 'node:url';

import { chanceOfDrop, differentSettings, isWorse, needsMoreRuns } from './baseline.mjs';

const rate = (passes, runs, errors = 0) => ({ id: 'case', passes, runs, errors });

test('a lower rate is worse only if chance hardly explains it', () => {
  // Of the 20 ways to spread 3 passes over 3 and 3 runs, one has them all in the baseline.
  assert.equal(chanceOfDrop(rate(3, 3), rate(0, 3)), 1 / 20);
  assert.equal(chanceOfDrop(rate(3, 3), rate(1, 3)), 3 / 15);
  assert.equal(chanceOfDrop(rate(5, 10), rate(0, 10)), 252 / 15504);
  assert.equal(chanceOfDrop(rate(0, 3), rate(0, 3)), 1);

  assert.equal(isWorse(rate(3, 3), rate(0, 3)), true);
  assert.equal(isWorse(rate(5, 10), rate(0, 10)), true);
  assert.equal(isWorse(rate(2, 3), rate(0, 3)), false);
  assert.equal(isWorse(rate(5, 10), rate(2, 10)), false);
  assert.equal(isWorse(rate(0, 3), rate(3, 3)), false);
  // A run that the gateway or the judge broke says nothing about the model.
  assert.equal(isWorse(rate(3, 3), rate(0, 3, 2)), false);
  assert.equal(isWorse(rate(3, 5, 2), rate(0, 3)), true);
});

test('a case needs more runs until chance does not explain its rate', () => {
  // Without a baseline, only a case that flips is unclear.
  assert.equal(needsMoreRuns(undefined, rate(2, 3)), true);
  assert.equal(needsMoreRuns(undefined, rate(3, 3)), false);
  assert.equal(needsMoreRuns(undefined, rate(0, 3)), false);
  assert.equal(needsMoreRuns(undefined, rate(2, 3, 1)), false, 'the third run was not graded');

  // One that flipped in the baseline can look steady in three runs.
  assert.equal(needsMoreRuns(rate(5, 10), rate(3, 3)), true);
  assert.equal(needsMoreRuns(rate(5, 10), rate(0, 3)), true);
  assert.equal(needsMoreRuns(rate(3, 3), rate(3, 3)), false);
  assert.equal(needsMoreRuns(rate(0, 3), rate(0, 3)), false);
  // Three runs settle that a steady case broke, two do not.
  assert.equal(needsMoreRuns(rate(3, 3), rate(0, 3)), false);
  assert.equal(needsMoreRuns(rate(3, 3), rate(0, 2)), true);
  // More runs of a gateway that is down are of no use.
  assert.equal(needsMoreRuns(rate(5, 10), rate(0, 3, 3)), false);
});

test('a baseline only holds for the settings that it was recorded with', () => {
  const settings = { model: 'a', judgeModel: 'j', maxTurns: 10, judgeEvidenceChars: { perCall: '1', total: '2' } };
  assert.deepEqual(differentSettings(settings, structuredClone(settings)), []);
  // The build is what gets compared, and the stamp always differs.
  assert.deepEqual(differentSettings(settings, { ...settings, engineCommit: 'b', generatedAt: 'later' }), []);
  assert.deepEqual(
    differentSettings(settings, { ...settings, judgeModel: 'k', judgeEvidenceChars: { perCall: '1', total: '3' } }),
    ['judgeModel', 'judgeEvidenceChars'],
  );
});

// Runs the command that records a baseline on a copy of the suite with these rates
// files, oldest first. Returns the baseline, if any, and what the command printed.
function record(t, ratesFiles, args = []) {
  const suite = fs.mkdtempSync(path.join(os.tmpdir(), 'baseline-'));
  t.after(() => fs.rmSync(suite, { recursive: true, force: true }));
  const script = path.join(suite, 'scripts/baseline.mjs');
  fs.cpSync(fileURLToPath(new URL('./baseline.mjs', import.meta.url)), script);
  fs.mkdirSync(path.join(suite, 'results'));
  ratesFiles.forEach(([name, rates], n) => {
    const file = path.join(suite, 'results', name);
    fs.writeFileSync(file, JSON.stringify(rates));
    fs.utimesSync(file, n + 1, n + 1);
  });
  const { status, stdout, stderr } = spawnSync(process.execPath, [script, ...args], { cwd: suite, encoding: 'utf8' });
  const file = path.join(suite, 'baseline-rates.json');
  return { status, output: stdout + stderr, baseline: fs.existsSync(file) ? JSON.parse(fs.readFileSync(file, 'utf8')) : null };
}

const commit = '0123abc'.padEnd(40, '4');
const ratesOf = (cases, context = {}) => ({
  runContext: {
    generatedAt: '2026-12-26T00:00:00.000Z',
    model: 'a',
    judgeModel: 'j',
    engineVersion: `v1.10.0+${commit}`,
    engineCommit: commit,
    gitSha: 'abc1234',
    mcpEndpoint: 'http://10.1.2.3:3100/mcp',
    ...context,
  },
  complete: true,
  artifacts: ['results/a-r1.json'],
  cases,
});

test('the newest rates become the baseline, with the engine build that they measured', (t) => {
  const { status, output, baseline } = record(t, [
    ['old-rates.json', ratesOf([rate(1, 3)])],
    ['new-rates.json', ratesOf([rate(3, 3)])],
    ['newer-r1.json', { results: {} }],
  ]);
  assert.equal(status, 0, output);
  assert.deepEqual(baseline.cases, [rate(3, 3)]);
  assert.equal(baseline.runContext.engineCommit, commit);
  assert.equal(baseline.runContext.judgeModel, 'j');
  // The file is committed to a public repository, and the endpoint can be a private address.
  assert.doesNotMatch(JSON.stringify(baseline), /10\.1\.2\.3|results\//);

  const named = record(t, [['old-rates.json', ratesOf([rate(1, 3)])], ['new-rates.json', ratesOf([rate(3, 3)])]], ['results/old-rates.json']);
  assert.deepEqual(named.baseline.cases, [rate(1, 3)]);
});

test('rates that cannot be a yardstick are not recorded', (t) => {
  for (const [why, files] of [
    [/no \*-rates\.json/, []],
    [/names no engine build/, [['x-rates.json', ratesOf([rate(3, 3)], { engineVersion: 'dev', engineCommit: null })]]],
    [/filtered subset/, [['x-rates.json', ratesOf([rate(3, 3)], { smoke: true })]]],
    [/filtered subset/, [['x-rates.json', ratesOf([rate(3, 3)], { filtered: true })]]],
    [/incomplete/, [['x-rates.json', { ...ratesOf([rate(3, 3)]), complete: false }]]],
    [/no cases/, [['x-rates.json', ratesOf([])]]],
    [/no graded run: case/, [['x-rates.json', ratesOf([rate(0, 3, 3)])]]],
  ]) {
    const { status, output, baseline } = record(t, files);
    assert.equal(status, 1, output);
    assert.match(output, why);
    assert.equal(baseline, null);
  }
});
