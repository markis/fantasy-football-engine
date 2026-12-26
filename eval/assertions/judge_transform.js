// Assertion-scoped output transform for `type: llm-rubric`.
// Prepends the user's question and the actual MCP tool calls and JSON outputs from
// `context.metadata.toolCalls` so the judge LLM grades Groundedness against real tool
// payloads while keeping the clean assistant answer untouched in `promptfoo view`.
//
// Budgets matter: a 75-call trajectory can carry ~250 KB of tool output, which
// makes every judge alias return non-JSON (or exhaust its token budget inside
// `message.reasoning`). So evidence is compacted and hard-capped:
//   - a call that is repeated (>= 3 calls) or too big for its budget is
//     compacted to identity fields, headline numbers, a compacted `stats`
//     block, the names in each slot of a fantasy roster, and the records of nested
//     `leagues`/`owners`/trade assets before truncation (numbers matter: rubrics
//     ground on PPR points / wins / losses)
//   - each call is truncated to PF_JUDGE_MAX_PER_CALL_CHARS (default 1500), or five
//     times that if it returned a list: one bulk call stands in for many single ones
//   - all evidence together is capped at PF_JUDGE_MAX_TOTAL_CHARS (default 18000; the
//     default grows for a run with so many calls that they would get next to nothing)
//
// Dual-mode compatibility: Promptfoo loads `file://` strings inside external test YAML
// files as inline function bodies (`new Function('output', 'context', code)`), whereas
// Node unit tests load this file via CommonJS `require()`.

const DEFAULT_MAX_PER_CALL_CHARS = 1500;
const DEFAULT_MAX_TOTAL_CHARS = 18000;
const MIN_AVERAGE_CHARS_PER_CALL = 150;
const REPEAT_COMPACTION_THRESHOLD = 3;
const LIST_BUDGET_FACTOR = 5;
const MAX_ARGS_CHARS = 160;
const KEY_FIELDS = [
  'full_name',
  'player_name',
  'name',
  'username',
  'display_name',
  'team_name',
  'owner_id',
  'position',
  'team',
  'slot',
  'injury_status',
  'status',
  'depth_chart_position',
  'title',
  'published_at',
  'published',
  'zone',
  'ages',
  'trade_value',
  'value',
  'tier',
  'tier_assumed',
  'found',
  'recommendation',
  'source',
  'format',
  'as_of',
  'excerpt',
  'record',
  'wins',
  'losses',
  'ties',
  'waiver_position',
  'waiver_budget_used',
  'dossier',
  'dossier_date',
];
// Stat fields survive compaction: rubrics ground on numbers (PPR points, games,
// snaps), so dropping them turns a passing case into a groundedness failure.
const SCALAR_PRIORITY = [
  'pts_ppr',
  'pts_half_ppr',
  'pts_std',
  'fantasy_points',
  'gp',
  'gms_active',
  'off_snp',
  'rec',
  'rec_tgt',
  'tgt',
  'carries',
  'rush_yd',
  'rec_yd',
  'pass_yd',
  'pass_td',
  'rush_td',
  'rec_td',
  'week',
  'season',
];
const MAX_FIELDS_PER_RECORD = 18;
const MAX_NESTED_RECORDS = 15;
// Nested lists that carry the grounded facts a repeated tool call must still
// show: a manager's leagues hold the wins/losses records, ownership holds the
// managers, a trade holds its assets, an evaluated team its age bands and players,
// and an unclear name the players it fits.
const NESTED_RECORD_FIELDS = [
  'candidates',
  'leagues',
  'most_held',
  'owners',
  'packaged_with',
  'traded_for',
  'age_bands',
  'roster',
  'top_players',
  'items',
  'give',
  'get',
];
// Nested objects that carry grounded facts: a roster's settings hold its
// wins/losses and waiver position, a lineup names the opponent, an evaluated team has
// its value by position and a manager the standings over all leagues.
const NESTED_OBJECT_FIELDS = ['settings', 'opponent', 'value_by_position', 'standings'];
// The slots of a fantasy roster, in the order in which their names make way when
// an output is over its budget.
const SLOT_FIELDS = ['bench', 'starters', 'taxi', 'reserve'];

function envNumber(name, fallback) {
  const raw = typeof process !== 'undefined' ? process.env?.[name] : undefined;
  const parsed = Number(raw);
  return Number.isFinite(parsed) && parsed > 0 ? parsed : fallback;
}

function truncate(text, maxChars) {
  if (text.length <= maxChars) {
    return text;
  }
  if (maxChars <= 0) {
    return '';
  }
  const marker = `... [truncated ${text.length - maxChars} chars]`;
  if (maxChars <= marker.length) {
    return text.slice(0, maxChars);
  }
  const keep = maxChars - marker.length - 1;
  return `${text.slice(0, keep)}\n${marker}`;
}

// Lists the players in each slot of a Sleeper roster by name. Sleeper gives ids
// for the starters, taxi and reserve; the bench is everybody else. A slot whose
// names are left out keeps its count, so that the judge does not take a player
// it cannot see for an invented one.
function rosterSlots(item, namedSlots) {
  if (!Array.isArray(item.players) || !('reserve' in item)) {
    return {};
  }
  const names = new Map([['0', 'empty slot']]);
  for (const { player_id: id, full_name: name, position } of item.player_details ?? []) {
    if (name) {
      names.set(id, position ? `${name} (${position})` : name);
    }
  }
  const { starters, taxi, reserve, players } = item;
  const placed = new Set([starters, taxi, reserve].flatMap((ids) => ids ?? []));
  const slots = { starters, taxi, reserve, bench: players.filter((id) => !placed.has(id)) };
  return Object.fromEntries(
    SLOT_FIELDS.map((slot) => {
      const ids = slots[slot] ?? [];
      const named = ids.length === 0 || namedSlots.includes(slot);
      return [slot, named ? ids.map((id) => names.get(id) ?? id) : `${ids.length} players, names left out`];
    }),
  );
}

// Keeps the facts a grader actually needs from a record: identity fields, the
// headline stat numbers, a compacted `stats` block and the slots of a roster.
// Drops the bulk (full stat lines, embedded projections, raw payloads).
function pickKeyFields(item, namedSlots = SLOT_FIELDS) {
  if (item === null || typeof item !== 'object' || Array.isArray(item)) {
    return typeof item === 'string' ? item.slice(0, 120) : item;
  }
  const picked = {};
  for (const field of KEY_FIELDS) {
    if (item[field] !== undefined) {
      picked[field] = item[field];
    }
  }
  // Preferred stat scalars first, then remaining numbers, then nested `stats`.
  for (const field of SCALAR_PRIORITY) {
    if (Object.keys(picked).length >= MAX_FIELDS_PER_RECORD) {
      break;
    }
    const value = item[field];
    if (picked[field] === undefined && (typeof value === 'number' || typeof value === 'boolean')) {
      picked[field] = value;
    }
  }
  for (const [key, value] of Object.entries(item)) {
    if (Object.keys(picked).length >= MAX_FIELDS_PER_RECORD) {
      break;
    }
    if (picked[key] === undefined && typeof value === 'number') {
      picked[key] = value;
    }
  }
  if (item.stats && typeof item.stats === 'object' && !Array.isArray(item.stats)) {
    const stats = pickStatNumbers(item.stats, 12);
    if (Object.keys(stats).length > 0) {
      picked.stats = stats;
    }
  }
  for (const field of NESTED_RECORD_FIELDS) {
    const value = item[field];
    if (Array.isArray(value) && value.length > 0) {
      picked[field] = value.slice(0, MAX_NESTED_RECORDS).map((entry) => pickKeyFields(entry, namedSlots));
    }
  }
  for (const field of NESTED_OBJECT_FIELDS) {
    const value = item[field];
    if (value && typeof value === 'object' && !Array.isArray(value)) {
      const nested = pickKeyFields(value);
      if (nested && typeof nested === 'object' && Object.keys(nested).length > 0) {
        picked[field] = nested;
      }
    }
  }
  Object.assign(picked, rosterSlots(item, namedSlots));
  if (Object.keys(picked).length === 0) {
    for (const [key, value] of Object.entries(item)) {
      if (Object.keys(picked).length >= 4) {
        break;
      }
      if (value === null || ['string', 'number', 'boolean'].includes(typeof value)) {
        picked[key] = value;
      }
    }
  }
  return picked;
}

function pickStatNumbers(stats, limit) {
  const picked = {};
  for (const field of [...SCALAR_PRIORITY, ...Object.keys(stats)]) {
    if (Object.keys(picked).length >= limit) {
      break;
    }
    const value = stats[field];
    if (picked[field] === undefined && typeof value === 'number' && Number.isFinite(value)) {
      picked[field] = value;
    }
  }
  return picked;
}

// Compacts an output that is a list, bare or as the rows of a record, or one record.
// The rows are the answer, so none is left out like those of a nested list.
function compactOutput(parsed, namedSlots) {
  const compactRows = (rows) => rows.map((item) => pickKeyFields(item, namedSlots));
  if (Array.isArray(parsed)) {
    return compactRows(parsed);
  }
  const picked = pickKeyFields(parsed, namedSlots);
  const field = rowsField(parsed);
  if (field) {
    picked[field] = compactRows(parsed[field]);
  }
  return picked;
}

// Names the field with the rows of an output that is a list with a header: the
// items of a page, the players of a lineup or an evaluated roster, or the leagues of
// a manager.
function rowsField(parsed) {
  return ['items', 'players', 'roster', 'leagues'].find((field) => Array.isArray(parsed?.[field]));
}

// Compacts a JSON output to its key fields. Truncation cuts off the last records,
// so while the output is over maxChars the names of one more roster slot go first.
function compactJsonOutput(text, maxChars) {
  const trimmed = text.trim();
  if (!trimmed.startsWith('[') && !trimmed.startsWith('{')) {
    return text;
  }
  let parsed;
  try {
    parsed = JSON.parse(trimmed);
  } catch {
    // Not JSON — fall back to the raw text and let truncation handle it.
    return text;
  }
  let compacted;
  for (let left = 0; left <= SLOT_FIELDS.length; left += 1) {
    compacted = JSON.stringify(compactOutput(parsed, SLOT_FIELDS.slice(left)));
    if (compacted.length <= maxChars) {
      break;
    }
  }
  return compacted;
}

// Drops the indentation of a JSON output, which costs budget and tells the judge
// nothing, and reports whether the output is a list, bare or with a header.
function minifyJson(text) {
  try {
    const parsed = JSON.parse(text);
    return { text: JSON.stringify(parsed), isList: Array.isArray(parsed) || rowsField(parsed) !== undefined };
  } catch {
    return { text, isList: false };
  }
}

// Splits the total over the bodies: a short one takes what it needs, and what it
// leaves over goes to the longer ones.
function shareBudget(lengths, total) {
  const shares = new Array(lengths.length).fill(0);
  const shortestFirst = lengths.map((_, index) => index).sort((a, b) => lengths[a] - lengths[b]);
  let left = Math.max(total, 0);
  shortestFirst.forEach((index, done) => {
    shares[index] = Math.min(lengths[index], Math.floor(left / (lengths.length - done)));
    left -= shares[index];
  });
  return shares;
}

function buildStep(call, index, maxPerCall, repeated) {
  const name = call?.name || call?.function?.name || 'unknown_tool';
  const rawArgs = call?.input ?? call?.arguments ?? {};
  const argsJson = truncate(JSON.stringify(rawArgs), MAX_ARGS_CHARS);
  const status = call?.is_error || call?.isError ? 'ERROR' : 'OK';
  const rawOutput = typeof call?.output === 'string' ? call.output : JSON.stringify(call?.output ?? '');
  const { text, isList } = minifyJson(rawOutput);
  const perCall = isList ? maxPerCall * LIST_BUDGET_FACTOR : maxPerCall;
  // A call too big for its budget is compacted before truncation, so the facts
  // past the cut (a roster's wins/losses, a manager's record) still reach the
  // judge instead of being silently dropped.
  const compacted = repeated || text.length > perCall;
  // fit makes room by leaving out names of roster slots. It does not cut anything
  // off, unless the output is over the budget of the call.
  const fit = (maxChars) => truncate(compacted ? compactJsonOutput(text, maxChars) : text, perCall);
  return {
    header: `[Step ${index + 1}] ${name}(${argsJson}) [${status}]${compacted ? ' [compacted]' : ''}`,
    body: fit(perCall),
    fit,
  };
}

// The user turn as the assistant got it. Its Context line names the league and the
// leaguemate, which the rubrics only call "the league" and "the target leaguemate".
function renderedQuestion(rawContext) {
  try {
    return JSON.parse(rawContext.prompt.label)
      .filter((message) => message.role === 'user')
      .map((message) => message.content)
      .join('\n\n');
  } catch {
    return String(rawContext?.vars?.query ?? '');
  }
}

function formatOutputForJudge(rawOutput, rawContext) {
  const maxPerCall = envNumber('PF_JUDGE_MAX_PER_CALL_CHARS', DEFAULT_MAX_PER_CALL_CHARS);

  const answer = typeof rawOutput === 'string' ? rawOutput : JSON.stringify(rawOutput ?? '');
  const question = renderedQuestion(rawContext);
  const questionBlock = question ? ['=== USER QUESTION ===', question] : [];
  const answerBlock = ['=== ASSISTANT FINAL ANSWER (EVALUATE THIS AGAINST EVIDENCE & RUBRIC) ===', answer];
  const toolCalls = rawContext?.metadata?.toolCalls;
  if (!Array.isArray(toolCalls) || toolCalls.length === 0) {
    return question ? [...questionBlock, ...answerBlock].join('\n\n') : answer;
  }

  const nameCounts = new Map();
  for (const call of toolCalls) {
    const name = call?.name || call?.function?.name || 'unknown_tool';
    nameCounts.set(name, (nameCounts.get(name) || 0) + 1);
  }

  const steps = toolCalls.map((call, index) => {
    const name = call?.name || call?.function?.name || 'unknown_tool';
    return buildStep(call, index, maxPerCall, (nameCounts.get(name) || 0) >= REPEAT_COMPACTION_THRESHOLD);
  });

  // Hard total budget: headers and separators are mandatory, so share what is
  // left among all calls. This keeps late steps (where the
  // recommendation usually happens) represented instead of dropping them.
  const headerTotal = steps.reduce((total, step) => total + step.header.length + 2, 0);
  const maxTotal = envNumber(
    'PF_JUDGE_MAX_TOTAL_CHARS',
    Math.max(DEFAULT_MAX_TOTAL_CHARS, headerTotal + steps.length * MIN_AVERAGE_CHARS_PER_CALL),
  );
  const share = (bodies) => shareBudget(bodies.map((body) => body.length), maxTotal - headerTotal);
  // Truncation would cut off the last teams of a roster, so each step fits its share
  // first where it can. The second round gives the others what that leaves.
  const firstShares = share(steps.map((step) => step.body));
  const bodies = steps.map((step, index) => (step.body.length > firstShares[index] ? step.fit(firstShares[index]) : step.body));
  const shares = share(bodies);
  const blocks = steps.map((step, index) => `${step.header}\n${truncate(bodies[index], shares[index])}`);

  return [
    ...questionBlock,
    '=== MCP TOOL CALLS & OUTPUTS (GROUND TRUTH EVIDENCE) ===',
    blocks.join('\n\n'),
    ...answerBlock,
  ].join('\n\n');
}

if (typeof module !== 'undefined' && module.exports) {
  module.exports = formatOutputForJudge;
  module.exports.DEFAULT_MAX_PER_CALL_CHARS = DEFAULT_MAX_PER_CALL_CHARS;
  module.exports.DEFAULT_MAX_TOTAL_CHARS = DEFAULT_MAX_TOTAL_CHARS;
  module.exports.REPEAT_COMPACTION_THRESHOLD = REPEAT_COMPACTION_THRESHOLD;
} else if (typeof output !== 'undefined') {
  // Executed inside Promptfoo's inline transform wrapper: (output, context) => { ... }
  // eslint-disable-next-line no-undef
  return formatOutputForJudge(output, typeof context !== 'undefined' ? context : undefined);
}
