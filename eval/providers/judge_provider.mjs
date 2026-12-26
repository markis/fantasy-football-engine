// OpenAI-compatible JSON-verdict judge for `llm-rubric`.
//
// Why this exists: Promptfoo's built-in `openai:chat:*` grading provider reads
// only `choices[0].message.content`. Thinking models behind the Agent Gateway
// regularly leave that empty (or as the literal placeholder "[...]") and put
// the verdict in `message.reasoning`, and when they do answer they often wrap
// the JSON object in prose. Both shapes make `llm-rubric` fail with
// "Could not extract JSON from llm-rubric response".
//
// This provider makes grading independent of upstream formatting:
//   1. asks for JSON (`response_format: json_object`), low reasoning effort and
//      a token budget that leaves room for a complete verdict;
//   2. degrades gracefully when the gateway rejects those knobs or the
//      temperature (400), and sends the gateway the candidate's extra headers;
//   3. falls back to `message.reasoning` / `message.reasoning_content` when
//      `content` is empty or elided;
//   4. returns the extracted `{reason, pass, score}` object as its output,
//      which is exactly what Promptfoo's grader parses. Without a verdict it
//      throws: Promptfoo counts a returned error as a failed answer.

import { parseExtraHeaders } from './mcp_agent_provider.mjs';

const DEFAULT_MAX_TOKENS = 2048;
const DEFAULT_TIMEOUT_MS = 120000;

// Content that carries no verdict: empty, whitespace, ellipsis, or the
// "[...]" placeholder some gateway/Ollama paths emit for elided thinking.
const ELIDED_CONTENT_RE = /^(?:|\[\.\.\.\]|\.\.\.|…|"\[\.\.\.\]")$/;

export function isElidedContent(value) {
  const trimmed = typeof value === 'string' ? value.trim() : '';
  return ELIDED_CONTENT_RE.test(trimmed);
}

// Extracts the last JSON object that looks like a verdict. Tolerates markdown
// fences and arbitrary prose before/after the object.
export function extractVerdict(raw) {
  if (raw && typeof raw === 'object') {
    return normalizeVerdict(raw);
  }
  const text = stripCodeFences(String(raw ?? ''));
  if (!text.trim()) {
    return null;
  }

  const candidates = [];
  for (let start = text.indexOf('{'); start !== -1; start = text.indexOf('{', start + 1)) {
    const end = findBalancedEnd(text, start);
    if (end === -1) {
      continue;
    }
    try {
      const parsed = JSON.parse(text.slice(start, end + 1));
      const verdict = normalizeVerdict(parsed);
      if (verdict) {
        candidates.push(verdict);
      }
    } catch {
      // Not JSON (e.g. braces in prose) — keep scanning.
    }
    if (candidates.length > 200) {
      break;
    }
  }
  return candidates.at(-1) ?? null;
}

// Picks the message field that actually holds the answer, then parses it.
export function extractVerdictFromMessage(message) {
  const msg = message && typeof message === 'object' ? message : {};
  const content = typeof msg.content === 'string' ? msg.content : '';
  const reasoning =
    typeof msg.reasoning === 'string'
      ? msg.reasoning
      : typeof msg.reasoning_content === 'string'
        ? msg.reasoning_content
        : '';
  const primary = isElidedContent(content) ? reasoning : content;
  const verdict = extractVerdict(primary);
  if (verdict) {
    return verdict;
  }
  // Last resort: the other field may hold the verdict when both are populated.
  return extractVerdict(primary === content ? reasoning : content);
}

function normalizeVerdict(value) {
  if (!value || typeof value !== 'object' || Array.isArray(value)) {
    return null;
  }
  const hasPass = typeof value.pass === 'boolean';
  const hasScore = typeof value.score === 'number' && Number.isFinite(value.score);
  const hasReason = typeof value.reason === 'string';
  if (!hasPass && !hasScore && !hasReason) {
    return null;
  }
  const score = hasScore ? value.score : hasPass && value.pass ? 1 : 0;
  return {
    reason: hasReason ? value.reason : `Judged ${hasPass && value.pass ? 'passing' : 'failing'}`,
    pass: hasPass ? value.pass : score >= 0.5,
    score,
  };
}

function stripCodeFences(text) {
  return text
    .replace(/```(?:json|JSON)?\s*\n?([\s\S]*?)```/g, (_, body) => body)
    .trim();
}

function findBalancedEnd(text, start) {
  let depth = 0;
  let inString = false;
  let escaped = false;
  for (let i = start; i < text.length; i++) {
    const ch = text[i];
    if (inString) {
      if (escaped) {
        escaped = false;
      } else if (ch === '\\') {
        escaped = true;
      } else if (ch === '"') {
        inString = false;
      }
      continue;
    }
    if (ch === '"') {
      inString = true;
    } else if (ch === '{') {
      depth++;
    } else if (ch === '}') {
      depth--;
      if (depth === 0) {
        return i;
      }
    }
  }
  return -1;
}

// Accepts either a JSON messages array (Promptfoo chat convention) or a plain
// rubric string.
export function parseGraderMessages(prompt) {
  const trimmed = String(prompt ?? '').trim();
  if (trimmed.startsWith('[')) {
    try {
      const parsed = JSON.parse(trimmed);
      if (Array.isArray(parsed) && parsed.every((m) => m && typeof m === 'object')) {
        return parsed;
      }
    } catch {
      // Fall through to a single user message.
    }
  }
  return [{ role: 'user', content: String(prompt ?? '') }];
}

// AGENT_GATEWAY_HEADERS can hold a credential, so these go to the gateway only.
function gatewayHeaders(configHeaders, judgeBaseUrl) {
  const gatewayUrl = process.env.AGENT_GATEWAY_URL?.trim();
  if (!gatewayUrl || new URL(gatewayUrl).origin !== new URL(judgeBaseUrl).origin) {
    return {};
  }
  return { ...configHeaders, ...parseExtraHeaders(process.env.AGENT_GATEWAY_HEADERS) };
}

const GRADER_SYSTEM_MESSAGE =
  'You are grading output against a rubric. Respond with ONLY a JSON object of the form ' +
  '{"reason": string, "pass": boolean, "score": number}. No prose, no markdown fences.';

export default class JsonJudgeProvider {
  constructor(options = {}) {
    this.config = options.config || {};
    this.providerId = options.id || 'json-judge';
    this.model = this.config.model || process.env.JUDGE_MODEL || 'agent-default';
    this.apiBaseUrl = (
      this.config.apiBaseUrl ||
      process.env.JUDGE_API_BASE_URL ||
      process.env.AGENT_GATEWAY_URL ||
      'http://127.0.0.1:4000/v1'
    ).replace(/\/+$/, '');
    this.apiKey =
      this.config.apiKey ||
      (this.config.apiKeyEnvar ? process.env[this.config.apiKeyEnvar] : '') ||
      process.env.AGENT_GATEWAY_API_KEY ||
      '';
    this.gatewayHeaders = gatewayHeaders(this.config.headers, this.apiBaseUrl);
    this.maxTokens = Number(
      this.config.maxTokens || process.env.JUDGE_MAX_TOKENS || DEFAULT_MAX_TOKENS,
    );
    this.temperature = Number(this.config.temperature ?? 0);
    this.responseFormat = normalizeResponseFormat(
      this.config.responseFormat ?? process.env.JUDGE_RESPONSE_FORMAT ?? 'json_object',
    );
    this.reasoningEffort = String(
      this.config.reasoningEffort ?? process.env.JUDGE_REASONING_EFFORT ?? 'low',
    ).trim();
    this.timeoutMs = Number(this.config.timeoutMs || DEFAULT_TIMEOUT_MS);
  }

  id() {
    return this.providerId;
  }

  toString() {
    return `[JSON Judge Provider ${this.model}]`;
  }

  async callApi(prompt) {
    const messages = parseGraderMessages(prompt);
    if (!messages.some((m) => m.role === 'system')) {
      messages.unshift({ role: 'system', content: GRADER_SYSTEM_MESSAGE });
    }
    let data = await this.postWithDegradation(messages);
    let message = data?.choices?.[0]?.message;
    let verdict = message ? extractVerdictFromMessage(message) : null;
    let retried = false;

    // Thinking models spend the whole budget in `message.reasoning` and emit no
    // verdict at all (content empty, reasoning truncated mid-thought). One
    // short, verdict-only retry with extra headroom resolves it without
    // lowering grading quality — the rubric and evidence are already in context.
    if (!verdict) {
      retried = true;
      const nudge = [
        ...messages,
        {
          role: 'user',
          content:
            'You have not produced a verdict yet. Do not analyse any further. ' +
            'Output ONLY the JSON object for the rubric above: ' +
            '{"reason": string, "pass": boolean, "score": number}',
        },
      ];
      data = await this.postWithDegradation(nudge, Math.max(this.maxTokens, 4096));
      message = data?.choices?.[0]?.message;
      verdict = message ? extractVerdictFromMessage(message) : null;
    }

    if (!message) {
      throw new Error(`Judge returned no choices: ${JSON.stringify(data).slice(0, 300)}`);
    }
    if (!verdict) {
      const seen = `${String(message.content ?? '')} ${String(message.reasoning ?? '')}`.trim();
      throw new Error(`Judge produced no parsable verdict: ${seen.slice(0, 300)}`);
    }
    const usage = data?.usage ?? {};
    return {
      output: JSON.stringify(verdict),
      tokenUsage: {
        prompt: Number(usage.prompt_tokens || 0),
        completion: Number(usage.completion_tokens || 0),
        total: Number(usage.total_tokens || 0),
      },
      metadata: {
        judgeModel: this.model,
        answeredBy: data?.model,
        judgeRetried: retried,
        verdictSource: isElidedContent(message.content) ? 'reasoning' : 'content',
      },
    };
  }

  // Tries the richest request first and drops optional knobs the endpoint
  // rejects (400/422), so an OpenAI-compatible gateway without json mode or
  // reasoning_effort still works instead of failing the run.
  async postWithDegradation(messages, maxTokens = this.maxTokens) {
    const variants = [];
    const base = {
      model: this.model,
      messages,
      temperature: this.temperature,
      max_tokens: maxTokens,
    };
    const withFormat = this.responseFormat ? { response_format: this.responseFormat } : {};
    const withEffort = this.reasoningEffort ? { reasoning_effort: this.reasoningEffort } : {};
    variants.push({ ...base, ...withFormat, ...withEffort });
    if (Object.keys(withEffort).length) {
      variants.push({ ...base, ...withFormat });
    }
    if (Object.keys(withFormat).length) {
      variants.push({ ...base, ...withEffort });
      variants.push({ ...base });
    }

    let lastError = '';
    while (variants.length > 0) {
      const body = variants.shift();
      const res = await fetch(`${this.apiBaseUrl}/chat/completions`, {
        method: 'POST',
        headers: {
          'Content-Type': 'application/json',
          ...this.gatewayHeaders,
          ...(this.apiKey ? { Authorization: `Bearer ${this.apiKey}` } : {}),
        },
        body: JSON.stringify(body),
        signal: AbortSignal.timeout(this.timeoutMs),
      });
      const text = await res.text();
      if (res.ok) {
        return JSON.parse(text);
      }
      lastError = `HTTP ${res.status}: ${text.slice(0, 300)}`;
      if ('temperature' in body && [400, 422].includes(res.status) && /temperature/i.test(text)) {
        // The model takes no temperature: repeat this variant without it.
        variants.unshift(body);
        for (const variant of variants) {
          delete variant.temperature;
        }
        continue;
      }
      const retryable = res.status === 400 || res.status === 422 || res.status === 404;
      if (!retryable) {
        break;
      }
    }
    throw new Error(`Judge request failed (${lastError})`);
  }
}

function normalizeResponseFormat(value) {
  const raw = String(value ?? '').trim();
  if (!raw || raw === 'none' || raw === 'off') {
    return null;
  }
  if (raw.startsWith('{')) {
    try {
      return JSON.parse(raw);
    } catch {
      return { type: 'json_object' };
    }
  }
  return { type: raw };
}
