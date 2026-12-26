import assert from 'node:assert/strict';
import { execFileSync, spawn } from 'node:child_process';
import fs from 'node:fs';
import http from 'node:http';
import os from 'node:os';
import path from 'node:path';
import test from 'node:test';
import { fileURLToPath } from 'node:url';

import { REPO_ROOT, engineCommit, runSlug, summarizeRuns, utcStamp } from './run-eval.mjs';

// REPO_ROOT has to be the repository itself: the git SHA in the artefact name
// and the repo-root .env are both resolved from it. One '..' too many makes it
// the parent directory, and then every run is named "unknown".
test('REPO_ROOT is the repository root, not its parent', () => {
  assert.equal(REPO_ROOT, path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..', '..'));
  assert.ok(fs.existsSync(path.join(REPO_ROOT, '.git')), `${REPO_ROOT} is not a git repository`);
  assert.ok(fs.existsSync(path.join(REPO_ROOT, 'eval', 'promptfooconfig.yaml')), 'eval/ is not below REPO_ROOT');
  assert.ok(fs.existsSync(path.join(REPO_ROOT, 'go.mod')), 'go.mod is not below REPO_ROOT');
});

// The verdicts in a summary, without what the runs took.
const verdicts = (rates) => rates.map(({ turns, promptTokens, ...verdict }) => verdict);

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

  assert.deepEqual(verdicts(rates), [
    { id: 'broken', passes: 0, runs: 3, errors: 2, passRate: 0 },
    { id: 'flaky', passes: 2, runs: 3, errors: 0, passRate: 2 / 3 },
    { id: 'steady', passes: 3, runs: 3, errors: 0, passRate: 1 },
  ]);
});

// Turns and prompt tokens are what a model decides, unlike the time that they take.
test('summarizeRuns reports the turns and prompt tokens of each run', () => {
  const run = (response) => ({ results: { results: [{ testCase: { metadata: { id: 'case' } }, success: true, response }] } });
  const [rate] = summarizeRuns([
    run({ metadata: { turns: 3 }, tokenUsage: { prompt: 24000, completion: 300 } }),
    run({ error: 'Incomplete reply' }),
    run({ metadata: { turns: 5 }, tokenUsage: { prompt: 51000, completion: 800 } }),
  ]);
  assert.deepEqual([rate.turns, rate.promptTokens], [[3, null, 5], [24000, null, 51000]]);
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
  assert.deepEqual(verdicts(rates), [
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

// What promptfoo would do, without a model: write the rows of its next run to --output.
const FAKE_NPX = `#!/usr/bin/env node
const fs = require('node:fs');
const [results = [], ...later] = JSON.parse(fs.readFileSync('fake-runs.json', 'utf8'));
fs.writeFileSync('fake-runs.json', JSON.stringify(later));
fs.writeFileSync(process.argv[process.argv.indexOf('--output') + 1], JSON.stringify({ results: { results } }));
`;

// Runs the runner in a repository of its own, so that the results of the real one
// stay as they are, against an engine that reports the version that versionFor
// returns for the harness commit. Each of the runs is the rows of one promptfoo run.
// Returns the last artifact's context and what the runner printed.
async function runEval(t, versionFor, runs = [[]]) {
  const repo = fs.mkdtempSync(path.join(os.tmpdir(), 'run-eval-'));
  t.after(() => fs.rmSync(repo, { recursive: true, force: true }));
  for (const file of ['scripts/run-eval.mjs', 'providers/mcp_agent_provider.mjs']) {
    fs.cpSync(path.join(REPO_ROOT, 'eval', file), path.join(repo, 'eval', file));
  }
  const bin = path.join(repo, 'bin');
  fs.mkdirSync(bin);
  fs.writeFileSync(path.join(bin, 'npx'), FAKE_NPX, { mode: 0o755 });
  fs.writeFileSync(path.join(repo, 'eval/fake-runs.json'), JSON.stringify(runs));
  // None of the machine's settings: they could sign the commit or bring a real token in.
  const env = { PATH: `${bin}:${path.dirname(process.execPath)}:${process.env.PATH}`, HOME: repo, GIT_CONFIG_NOSYSTEM: '1' };
  const git = (...args) => execFileSync('git', args, { cwd: repo, env, encoding: 'utf8' }).trim();
  git('init', '--quiet');
  git('-c', 'user.name=test', '-c', 'user.email=test@example.com', 'commit', '--quiet', '--allow-empty', '-m', 'harness');
  const harness = git('rev-parse', 'HEAD');
  const version = versionFor(harness);

  const engine = http.createServer(async (req, res) => {
    const { id, method } = JSON.parse(Buffer.concat(await req.toArray()).toString());
    const result =
      method === 'initialize'
        ? { serverInfo: { name: 'fantasy-football-engine', version } }
        : { tools: [{ name: 'get_nfl_state', inputSchema: { type: 'object' } }] };
    res.end(JSON.stringify({ jsonrpc: '2.0', id, result }));
  });
  await new Promise((resolve) => engine.listen(0, '127.0.0.1', resolve));
  t.after(() => engine.close());

  const child = spawn(process.execPath, [path.join(repo, 'eval/scripts/run-eval.mjs')], {
    env: {
      ...env,
      MCP_ENDPOINT: `http://127.0.0.1:${engine.address().port}/mcp`,
      AGENT_GATEWAY_URL: 'http://127.0.0.1:9',
      AGENT_GATEWAY_MODEL: 'fake',
      PF_RUNS: String(runs.length),
    },
  });
  let output = '';
  child.stdout.on('data', (chunk) => (output += chunk));
  child.stderr.on('data', (chunk) => (output += chunk));
  const code = await new Promise((resolve) => child.on('close', resolve));
  assert.equal(code, 0, output);
  const artifact = JSON.parse(fs.readFileSync(path.join(repo, 'eval/results/latest.json'), 'utf8'));
  return { harness, output, context: artifact.runContext };
}

test('an artifact names the engine build next to the harness commit', async (t) => {
  const deployed = '0123abc'.padEnd(40, '4');
  const { harness, output, context } = await runEval(t, () => `v1.10.0+${deployed}`);
  assert.equal(context.engineVersion, `v1.10.0+${deployed}`);
  assert.equal(context.engineCommit, deployed);
  assert.ok(harness.startsWith(context.gitSha), `gitSha = ${context.gitSha}, want ${harness}`);
  // A change in this checkout that is not deployed yet cannot show in the results.
  assert.match(output, new RegExp(`Warning: the engine was built from 0123abc.*${context.gitSha}`));
});

test('the runner only warns about another or an unknown engine build', async (t) => {
  const same = await runEval(t, (harness) => harness);
  assert.equal(same.context.engineCommit, same.harness);
  assert.doesNotMatch(same.output, /Warning/);

  const local = await runEval(t, () => 'dev');
  assert.equal(local.context.engineVersion, 'dev');
  assert.equal(local.context.engineCommit, null);
  assert.match(local.output, /Warning: the engine reports version "dev", which names no commit/);
});

test('repeats print the turns and prompt tokens that each case took', async (t) => {
  const row = (id, turns, prompt) => ({
    testCase: { metadata: { id } },
    success: true,
    response: { metadata: { turns }, tokenUsage: { prompt } },
  });
  const { output } = await runEval(t, () => 'dev', [
    [row('steady', 3, 24100), row('varies', 3, 24100), row('native', undefined, 9400)],
    [row('steady', 3, 23900), row('varies', 5, 51499), row('native', undefined, 9400)],
  ]);
  assert.match(output, / 2\/2 100% {2}steady: 3 turns, 24k prompt tokens\n/);
  assert.match(output, / 2\/2 100% {2}varies: 3-5 turns, 24k-51k prompt tokens\n/);
  // promptfoo's own providers do not report their turns.
  assert.match(output, / 2\/2 100% {2}native: 9k prompt tokens\n/);
});

test('engineCommit reads the commit at the end of a version', () => {
  const commit = '0123abc'.padEnd(40, '4');
  assert.equal(engineCommit(`v1.10.0+${commit}`), commit);
  assert.equal(engineCommit(commit), commit);
  // 1.0.0 is what every engine reported before it knew its build.
  for (const version of ['dev', '1.0.0', 'v1.10.0', 'v1.10.0-rc1+build7', '', undefined]) {
    assert.equal(engineCommit(version), null, String(version));
  }
});
