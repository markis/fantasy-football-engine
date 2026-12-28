#!/usr/bin/env node
// The recorded pass rates that later runs are compared with, and the command that
// records them: `node baseline.mjs [rates.json]`, by default the newest rates in results/.

import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

const PF_DIR = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..');
export const BASELINE_FILE = path.join(PF_DIR, 'baseline-rates.json');

// A lower rate counts as worse if chance explains it in at most 5% of the comparisons.
// With three runs each, only a case that always passed and now never does gets there.
const MAX_CHANCE = 0.05;

// What a pass rate depends on, besides the engine and the cases themselves.
const SETTINGS = ['model', 'judgeModel', 'judgeEvidenceChars', 'multiTurn', 'maxTurns'];
const BUILD = ['generatedAt', 'engineVersion', 'engineCommit', 'gitSha', 'promptfooVersion'];

// The runs that say something about the model. An error of the gateway or the judge
// ended the others.
const graded = ({ runs, errors }) => runs - errors;

const flips = (rate) => rate.passes > 0 && rate.passes < graded(rate);

function choose(n, k) {
  let ways = k > n ? 0 : 1;
  for (let i = 1; i <= k; i++) {
    ways = (ways * (n - k + i)) / i;
  }
  return ways;
}

// chanceOfDrop is how often a case whose pass rate has not changed would do as badly as
// this against its baseline, or worse (Fisher's exact test, one-sided).
export function chanceOfDrop(before, now) {
  const passes = before.passes + now.passes;
  let ways = 0;
  for (let k = Math.max(0, passes - graded(before)); k <= now.passes; k++) {
    ways += choose(graded(now), k) * choose(graded(before), passes - k);
  }
  return ways / choose(graded(before) + graded(now), passes);
}

export function isWorse(before, now) {
  return chanceOfDrop(before, now) <= MAX_CHANCE;
}

// needsMoreRuns tells whether a few runs leave the rate of a case open: it flips, now or
// in the baseline, or it is below its baseline and chance could explain that. before is
// undefined for a case without a baseline.
export function needsMoreRuns(before, now) {
  if (graded(now) === 0 || flips(now) || !before) {
    return flips(now);
  }
  const lower = now.passes / graded(now) < before.passes / graded(before);
  return (flips(before) || lower) && !isWorse(before, now);
}

// recordedRate is the rate of the case in the baseline, if it has one.
export function recordedRate(baseline, { id, provider }) {
  return baseline?.cases.find((rate) => rate.id === id && rate.provider === provider);
}

// differentSettings names what makes the rates of two runs incomparable.
export function differentSettings(before, now) {
  return SETTINGS.filter((name) => JSON.stringify(before[name]) !== JSON.stringify(now[name]));
}

function newestRates() {
  const results = path.join(PF_DIR, 'results');
  const files = fs.existsSync(results) ? fs.readdirSync(results).filter((name) => name.endsWith('-rates.json')) : [];
  const written = (file) => fs.statSync(file).mtimeMs;
  return files.map((name) => path.join(results, name)).sort((a, b) => written(b) - written(a))[0];
}

// problemWith says why rates are no yardstick for later runs, or returns ''.
function problemWith({ runContext, complete, cases }) {
  if (!runContext.engineCommit) {
    return `it names no engine build (the engine reported version ${JSON.stringify(runContext.engineVersion)})`;
  }
  if (runContext.smoke || runContext.filtered) {
    return 'it only ran a filtered subset of cases';
  }
  if (!complete) {
    return 'one of its runs was incomplete';
  }
  if (!Array.isArray(cases) || cases.length === 0) {
    return 'it has no cases';
  }
  const ungraded = cases.filter((rate) => graded(rate) === 0).map(({ id }) => id);
  return ungraded.length > 0 ? `these cases have no graded run: ${ungraded.join(', ')}` : '';
}

// record writes the baseline and returns the exit code. The file is committed, so it
// leaves out where the engine runs, and has a line per case.
function record(file = newestRates()) {
  if (!file) {
    console.error('[eval] There is no *-rates.json in eval/results. PF_RUNS=3 make eval writes one.');
    return 1;
  }
  const rates = JSON.parse(fs.readFileSync(file, 'utf8'));
  const problem = problemWith(rates);
  if (problem) {
    console.error(`[eval] Not recorded: ${path.basename(file)} is no baseline, because ${problem}.`);
    return 1;
  }
  const context = Object.fromEntries([...BUILD, ...SETTINGS].map((name) => [name, rates.runContext[name]]));
  const cases = rates.cases.map((rate) => `    ${JSON.stringify(rate)}`).join(',\n');
  fs.writeFileSync(BASELINE_FILE, `{\n  "runContext": ${JSON.stringify(context)},\n  "cases": [\n${cases}\n  ]\n}\n`);
  console.log(`[eval] Recorded ${rates.cases.length} cases from ${path.basename(file)}, engine ${context.engineVersion}.`);
  console.log(`[eval] Commit ${path.basename(BASELINE_FILE)}: PF_RUNS=N make eval compares with it from now on.`);
  return 0;
}

if (process.argv[1] && path.resolve(process.argv[1]) === fileURLToPath(import.meta.url)) {
  process.exit(record(...process.argv.slice(2)));
}
