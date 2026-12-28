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

import { failingCases, hasCaseFilter, hasIncompleteRun, missingBaselineCases } from './run-eval.mjs';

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

test('case filter flags are detected without treating provider filters as case subsets', () => {
  assert.equal(hasCaseFilter(['--filter-pattern', 'cmc']), true);
  assert.equal(hasCaseFilter(['--filter-metadata=smoke=true']), true);
  assert.equal(hasCaseFilter(['--filter-first-n', '3']), true);
  assert.equal(hasCaseFilter(['-t', 'tests/single_tool.yaml']), true);
  assert.equal(hasCaseFilter(['--no-cache', '--filter-providers', '^gemini:']), false);
  for (const arg of [
    '-n', '-n3', '-ttests/single_tool.yaml', '--tests=x.yaml', '--filter-range=0:1', '--filter-failing-only',
    '--filter-prompts', '--vars', '--resume', '--retry-errors',
  ]) {
    assert.equal(hasCaseFilter([arg]), true, arg);
  }
  // -v is --verbose for promptfoo, and the workflow passes the --no-* ones.
  for (const arg of ['-v', '--no-table', '--no-progress-bar', '--no-share', '--filter-providers=^gemini:', '--filter-targets', '--var', '-j', '--repeat']) {
    assert.equal(hasCaseFilter([arg]), false, arg);
  }
});

test('missingBaselineCases checks only the providers that ran', () => {
  const gemini = (id) => ({ id, provider: 'gemini:flash' });
  const gateway = (id) => ({ id, provider: 'agentgateway:claude' });
  const baseline = { cases: [gemini('a'), gemini('b'), gateway('a')] };
  assert.deepEqual(missingBaselineCases([gemini('a')], baseline), [gemini('b')]);
  assert.deepEqual(missingBaselineCases([gemini('a'), gemini('b')], baseline), []);
  assert.deepEqual(missingBaselineCases([gemini('a'), gateway('a')], baseline), [gemini('b')]);
  // Another model of one provider leaves nothing of the old one to run.
  assert.deepEqual(missingBaselineCases([{ id: 'a', provider: 'gemini:pro' }, gateway('a')], baseline), []);
  assert.deepEqual(missingBaselineCases([gemini('a')], null), []);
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

// What promptfoo would do, without a model: write the next row of each case that
// --filter-pattern leaves to --output. A case without a next row is missing, as if
// promptfoo stopped early.
const FAKE_NPX = `#!/usr/bin/env node
const fs = require('node:fs');
const option = (name) => (process.argv.includes(name) ? process.argv[process.argv.lastIndexOf(name) + 1] : '');
const cases = JSON.parse(fs.readFileSync('fake-cases.json', 'utf8'));
const results = Object.entries(cases)
  .filter(([id, rows]) => rows.length > 0 && new RegExp(option('--filter-pattern')).test('[' + id + '] What the case is about'))
  .map(([id, rows]) => ({ testCase: { metadata: { id } }, ...rows.shift() }));
fs.writeFileSync('fake-cases.json', JSON.stringify(cases));
fs.writeFileSync(option('--output'), JSON.stringify({ results: { results } }));
`;

// Runs the runner in a repository of its own, so that the results of the real one
// stay as they are, against an engine that reports the version that versionFor
// returns for the harness commit. cases has the rows of each case, one per run.
// Returns the context of the last full run, the rates with the context of each run if
// there are any, and the exit code and output of the runner.
async function runEval(t, versionFor, { args = [], cases = {}, env: settings = {}, baseline } = {}) {
  const repo = fs.mkdtempSync(path.join(os.tmpdir(), 'run-eval-'));
  t.after(() => fs.rmSync(repo, { recursive: true, force: true }));
  for (const file of ['scripts/run-eval.mjs', 'scripts/baseline.mjs', 'providers/mcp_agent_provider.mjs']) {
    fs.cpSync(path.join(REPO_ROOT, 'eval', file), path.join(repo, 'eval', file));
  }
  const bin = path.join(repo, 'bin');
  fs.mkdirSync(bin);
  fs.writeFileSync(path.join(bin, 'npx'), FAKE_NPX, { mode: 0o755 });
  fs.writeFileSync(path.join(repo, 'eval/fake-cases.json'), JSON.stringify(cases));
  if (baseline) {
    fs.writeFileSync(path.join(repo, 'eval/baseline-rates.json'), JSON.stringify(baseline));
  }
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

  const child = spawn(process.execPath, [path.join(repo, 'eval/scripts/run-eval.mjs'), ...args], {
    env: {
      ...env,
      MCP_ENDPOINT: `http://127.0.0.1:${engine.address().port}/mcp`,
      AGENT_GATEWAY_URL: 'http://127.0.0.1:9',
      AGENT_GATEWAY_MODEL: 'fake',
      ...settings,
    },
  });
  let output = '';
  child.stdout.on('data', (chunk) => (output += chunk));
  child.stderr.on('data', (chunk) => (output += chunk));
  const code = await new Promise((resolve) => child.on('close', resolve));
  const results = path.join(repo, 'eval/results');
  const read = (name) => JSON.parse(fs.readFileSync(path.join(results, name), 'utf8'));
  const ratesFile = fs.readdirSync(results).find((name) => name.endsWith('-rates.json'));
  const rates = ratesFile && read(ratesFile);
  const contexts = rates?.artifacts.map((file) => read(path.basename(file)).runContext);
  return { harness, code, output, context: read('latest.json').runContext, rates, contexts };
}

test('an artifact names the engine build next to the harness commit', async (t) => {
  const deployed = '0123abc'.padEnd(40, '4');
  const { harness, code, output, context } = await runEval(t, () => `v1.10.0+${deployed}`);
  assert.equal(code, 0, output);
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
  const row = (turns, prompt) => ({ success: true, response: { metadata: { turns }, tokenUsage: { prompt } } });
  const { output } = await runEval(t, () => 'dev', {
    env: { PF_RUNS: '2' },
    cases: {
      steady: [row(3, 24100), row(3, 23900)],
      varies: [row(3, 24100), row(5, 51499)],
      native: [row(undefined, 9400), row(undefined, 9400)],
    },
  });
  assert.match(output, / 2\/2 100% {2}steady: 3 turns, 24k prompt tokens\n/);
  assert.match(output, / 2\/2 100% {2}varies: 3-5 turns, 24k-51k prompt tokens\n/);
  // promptfoo's own providers do not report their turns.
  assert.match(output, / 2\/2 100% {2}native: 9k prompt tokens\n/);
});

// The rows of a case that passes (P) or fails (F) its runs.
const runs = (outcomes) => [...outcomes].map((outcome) => ({ success: outcome === 'P', failureReason: outcome === 'P' ? 0 : 1 }));
const ratesOf = ({ cases }) => Object.fromEntries(cases.map(({ id, passes, runs: n }) => [id, `${passes}/${n}`]));

test('repeats go on for the cases that flip', async (t) => {
  const cases = { steady: runs('PPP'), flips: runs('PFPFFPPFPF'), broken: runs('FFF') };
  const { output, rates, context, contexts } = await runEval(t, () => 'dev', { env: { PF_RUNS: '3' }, cases });
  assert.deepEqual(ratesOf(rates), { broken: '0/3', flips: '5/10', steady: '3/3' });
  assert.match(output, /more runs: flips\n/);
  assert.equal(rates.complete, true);
  assert.equal(rates.artifacts.length, 10);
  // The newest result has every case, not only those that ran again.
  assert.equal(context.run, 3);
  // Runs 4 to 10 only had the case that flips, but the rates have every case.
  assert.deepEqual(contexts.map(({ filtered }) => filtered), [...Array(3).fill(false), ...Array(7).fill(true)]);
  assert.equal(rates.runContext.filtered, false);

  const fewer = await runEval(t, () => 'dev', { env: { PF_RUNS: '3', PF_FLAKY_RUNS: '5' }, cases: { flips: runs('PFPFF') } });
  assert.deepEqual(ratesOf(fewer.rates), { flips: '2/5' });
  const none = await runEval(t, () => 'dev', { env: { PF_RUNS: '3', PF_FLAKY_RUNS: '0' }, cases: { flips: runs('PFP') } });
  assert.deepEqual(ratesOf(none.rates), { flips: '2/3' });
});

test('an incomplete run fails the suite, whatever more runs could tell', async (t) => {
  const { code, output, rates } = await runEval(t, () => 'dev', {
    env: { PF_RUNS: '3' },
    cases: { flips: runs('PFPFFPPFPF'), stopped: runs('PP') },
  });
  assert.equal(code, 1, output);
  assert.equal(rates.complete, false);
  assert.equal(rates.artifacts.length, 3);
});

test('with a baseline, a case that got worse or did not run fails the suite, a flake does not', async (t) => {
  const built = '0123abc'.padEnd(40, '4');
  const { rates: recorded } = await runEval(t, () => `v1.10.0+${built}`, {
    env: { PF_RUNS: '3' },
    cases: { steady: runs('PPP'), flips: runs('PFPFFPPFPF'), broken: runs('FFF') },
  });
  const again = (cases, env = {}) =>
    runEval(t, () => `v1.11.0+${'4'.repeat(40)}`, { env: { PF_RUNS: '3', ...env }, cases, baseline: recorded });

  // Three failures of a case that passes every other time are no news, and neither is a
  // case that never passed.
  const same = await again({ steady: runs('PPP'), flips: runs('FFFPPFPFFP'), broken: runs('FFF') });
  assert.equal(same.code, 0, same.output);
  assert.deepEqual(ratesOf(same.rates), { broken: '0/3', flips: '4/10', steady: '3/3' });
  assert.match(same.output, /baseline.*engine v1\.10\.0\+0123abc/);
  assert.match(same.output, / 4\/10 {2}40% {2}flips.*5\/10 in the baseline/);

  const worse = await again({ steady: runs('FFF'), flips: runs('PFPFFPPFPF'), broken: runs('FFF') });
  assert.equal(worse.code, 1, worse.output);
  assert.match(worse.output, / 0\/3 {3}0% {2}steady.*3\/3 in the baseline.*worse/);

  // The baseline does not know this case, so it has to pass at least once.
  const added = await again({
    steady: runs('PPP'),
    flips: runs('PFPFFPPFPF'),
    broken: runs('FFF'),
    added: runs('FFF'),
  });
  assert.equal(added.code, 1, added.output);
  assert.match(added.output, /added.*fails every run/);

  // A case from the baseline that did not run at all fails an unfiltered comparison.
  const missing = await again({ steady: runs('PPP'), flips: runs('PFPFFPPFPF') });
  assert.equal(missing.code, 1, missing.output);
  assert.match(missing.output, /Missing from this run, though in the baseline: broken/);

  // A filtered run checks only the selected subset and is marked filtered so baseline.mjs refuses it.
  const filtered = await runEval(t, () => `v1.11.0+${'4'.repeat(40)}`, {
    args: ['--filter-pattern', 'steady'],
    env: { PF_RUNS: '3' },
    cases: { steady: runs('PPP'), broken: runs('FFF') },
    baseline: recorded,
  });
  assert.equal(filtered.code, 0, filtered.output);
  assert.equal(filtered.rates.runContext.filtered, true);
  assert.match(filtered.output, /Not compared with the baseline.*filtered/);

  // The name of a provider has the model in it, and the baseline does not know this one.
  const renamed = runs('PPP').map((row) => ({ ...row, provider: { label: 'gemini:new' } }));
  const model = await again({ steady: renamed });
  assert.equal(model.code, 0, model.output);
  assert.match(model.output, /Not compared with the baseline.*no rates of gemini:new/);

  // Another judge grades in another way, so its rates say nothing about the engine.
  const judge = await again({ steady: runs('PPP'), broken: runs('FFF') }, { JUDGE_MODEL: 'another' });
  assert.equal(judge.code, 1, judge.output);
  assert.match(judge.output, /Not compared with the baseline.*judgeModel/);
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
