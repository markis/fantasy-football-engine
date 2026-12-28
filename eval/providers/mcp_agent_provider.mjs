// Multi-turn Streamable HTTP MCP provider for Promptfoo.
//
// Why this companion provider exists alongside native `openai:chat` / `google:*` in promptfooconfig.yaml:
// In Promptfoo 0.128.x, built-in `openai:chat` executes only a single round of MCP tool_calls without
// feeding tool results back to the model, and `google:*` returns raw functionCall parts without invoking
// mcpClient.callTool. This provider executes up to PF_MAX_TURNS turns (default 10) against the live Streamable HTTP
// MCP server over either Agent Gateway (/chat/completions) or Gemini (generateContent), enforcing
// readOnlyHint=true and populating Promptfoo's standard `metadata.toolCalls`, `latencyMs`, and `tokenUsage`.

const VERSION_SEGMENT_RE = /\/v\d+(?:(?:alpha|beta)\d*)?(?:\/|$)/;
const DEFAULT_MAX_TURNS = 10;

// Repeated identical calls waste a turn and re-send the same payload. The loop
// answers them from the earlier result and tells the model to move on.
const REPEATED_CALL_NOTICE =
  'This exact tool call was already made in this run. Its result is above; use it and answer instead of repeating the call.';

// convergenceNotice is appended to tool results near the turn cap, so a model
// that keeps exploring still answers before the loop errors out.
export function convergenceNotice(turnsLeft) {
  if (turnsLeft > 2 || turnsLeft < 1) {
    return '';
  }
  return `\n\n[Convergence notice: ${turnsLeft} turn${turnsLeft === 1 ? '' : 's'} left. ` +
    'Answer with the evidence you have and name anything the tools did not provide.]';
}

// resolveMaxTurns reads the turn cap: the provider config wins, then
// PF_MAX_TURNS, then the default. A blank value or one below 1 is ignored.
export function resolveMaxTurns(configValue) {
  const raw = [configValue, process.env.PF_MAX_TURNS].find(
    (value) => value !== undefined && value !== null && String(value).trim() !== "",
  );
  if (raw === undefined) {
    return DEFAULT_MAX_TURNS;
  }
  const turns = Math.floor(Number(raw));
  return Number.isFinite(turns) && turns >= 1 ? turns : DEFAULT_MAX_TURNS;
}
const DEFAULT_TIMEOUT_MS = 90000;

export function normalizeGatewayChatUrl(rawUrl) {
  const trimmed = String(rawUrl || '').trim();
  if (!trimmed) {
    throw new Error('AGENT_GATEWAY_URL is required for the Agent Gateway provider');
  }
  const parsed = new URL(trimmed);
  const cleanPath = parsed.pathname.replace(/\/+$/, '');
  if (cleanPath.endsWith('/chat/completions')) {
    parsed.pathname = cleanPath;
  } else if (VERSION_SEGMENT_RE.test(cleanPath)) {
    parsed.pathname = `${cleanPath}/chat/completions`;
  } else {
    parsed.pathname = `${cleanPath}/v1/chat/completions`;
  }
  return parsed.toString();
}

export function parseExtraHeaders(raw) {
  const trimmed = String(raw || '').trim();
  if (!trimmed) {
    return {};
  }
  if (trimmed.startsWith('{')) {
    return JSON.parse(trimmed);
  }
  const headers = {};
  for (const pair of trimmed.split(',')) {
    const entry = pair.trim();
    if (!entry) {
      continue;
    }
    const eqIdx = entry.indexOf('=');
    const colonIdx = entry.indexOf(':');
    const sepIdx = colonIdx >= 0 && (eqIdx < 0 || colonIdx < eqIdx) ? colonIdx : eqIdx;
    if (sepIdx <= 0) {
      continue;
    }
    const key = entry.slice(0, sepIdx).trim();
    const val = entry.slice(sepIdx + 1).trim();
    if (key) {
      headers[key] = val;
    }
  }
  return headers;
}

function parsePromptMessages(prompt) {
  const trimmed = String(prompt || '').trim();
  if (trimmed.startsWith('[')) {
    try {
      const parsed = JSON.parse(trimmed);
      if (Array.isArray(parsed)) {
        return parsed;
      }
    } catch {
      // Fall back to single user message below.
    }
  }
  return [{ role: 'user', content: String(prompt || '') }];
}

// Says why a chat completion is not an answer that can be graded, or returns ''. A refusal is an answer.
function incompleteReply(data) {
  const choice = data?.choices?.[0];
  if (choice?.error) {
    return JSON.stringify(choice.error).slice(0, 300);
  }
  if (['length', 'content_filter', 'error'].includes(choice?.finish_reason)) {
    return `finish_reason=${choice.finish_reason}`;
  }
  return choice?.message ? '' : `no message in ${JSON.stringify(data).slice(0, 300)}`;
}

function answerText(msg) {
  const parts = Array.isArray(msg.content) ? msg.content.map((part) => part?.text) : [msg.content];
  const text = parts.filter((part) => typeof part === 'string').join('\n');
  return text.trim() ? text : String(msg.refusal ?? '');
}

function sanitizeSchemaForGemini(schema) {
  if (!schema || typeof schema !== 'object') {
    return { type: 'OBJECT', properties: {} };
  }
  if (Array.isArray(schema)) {
    return schema.map((item) => sanitizeSchemaForGemini(item));
  }
  const out = {};
  for (const [key, value] of Object.entries(schema)) {
    if (key === '$schema' || key === 'additionalProperties' || key === 'default') {
      continue;
    }
    if (key === 'properties' && value && typeof value === 'object') {
      const props = {};
      for (const [propName, propVal] of Object.entries(value)) {
        props[propName] = sanitizeSchemaForGemini(propVal);
      }
      out.properties = props;
    } else if (key === 'items' && value && typeof value === 'object') {
      out.items = sanitizeSchemaForGemini(value);
    } else {
      out[key] = value;
    }
  }
  return out;
}

class StreamableHttpMcpClient {
  constructor(endpoint, authToken, timeoutMs = 60000) {
    this.endpoint = endpoint;
    this.authToken = String(authToken || '').trim();
    this.timeoutMs = timeoutMs;
    this.nextId = 1;
    this.toolsCache = null;
  }

  async rpc(method, params = {}) {
    const id = this.nextId++;
    const headers = {
      'Content-Type': 'application/json',
      Accept: 'application/json',
    };
    if (this.authToken) {
      headers.Authorization = `Bearer ${this.authToken}`;
    }
    const res = await fetch(this.endpoint, {
      method: 'POST',
      headers,
      body: JSON.stringify({
        jsonrpc: '2.0',
        id,
        method,
        params,
      }),
      signal: AbortSignal.timeout(this.timeoutMs),
    });
    const text = await res.text();
    if (!res.ok) {
      throw new Error(`MCP HTTP ${res.status}: ${text.slice(0, 300)}`);
    }
    const payload = JSON.parse(text);
    if (payload.error) {
      const err = new Error(`MCP RPC error (${payload.error.code}): ${payload.error.message}`);
      err.isRpcError = true;
      throw err;
    }
    return payload.result;
  }

  async getTools(excludeTools = []) {
    if (this.toolsCache) {
      return this.toolsCache;
    }
    const init = await this.rpc('initialize', {
      protocolVersion: '2025-03-26',
      capabilities: {},
      clientInfo: { name: 'promptfoo-ff-eval', version: '1.0.0' },
    });
    this.engineVersion = init?.serverInfo?.version;
    const excluded = new Set(excludeTools);
    const listRes = await this.rpc('tools/list', {});
    const rawTools = Array.isArray(listRes?.tools) ? listRes.tools : [];
    this.toolsCache = rawTools.filter((tool) => !excluded.has(tool.name));
    return this.toolsCache;
  }

  async callTool(name, args, toolsByName) {
    const def = toolsByName.get(name);
    if (!def) {
      return {
        content: `Unknown MCP tool "${name}". Check available tool names.`,
        isError: true,
      };
    }
    if (def.annotations?.readOnlyHint !== true) {
      return {
        content: `Refused execution of non-read-only tool "${name}" during evaluation.`,
        isError: true,
      };
    }
    try {
      const result = await this.rpc('tools/call', { name, arguments: args || {} });
      const parts = Array.isArray(result?.content)
        ? result.content.map((item) => (typeof item?.text === 'string' ? item.text : JSON.stringify(item)))
        : [JSON.stringify(result ?? {})];
      return {
        content: parts.join('\n'),
        isError: Boolean(result?.isError),
      };
    } catch (err) {
      if (err?.isRpcError) {
        return { content: err.message, isError: true, isRpcError: true };
      }
      // No JSON-RPC answer means the server is down. That says nothing about the model, so callApi reports an error.
      throw new Error(`MCP server error (${name}): ${err instanceof Error ? err.message : String(err)}`);
    }
  }
}

export default class McpAgentProvider {
  constructor(options = {}) {
    this.config = options.config || {};
    this.backend = this.config.backend || 'agentgateway';
    this.modelName =
      this.config.model ||
      (this.backend === 'gemini'
        ? process.env.GEMINI_MODEL || 'gemini-3.8-flash'
        : process.env.AGENT_GATEWAY_MODEL || 'gpt-4o');
    this.providerId = options.id || `${this.backend}:${this.modelName}`;
    this.maxTurns = resolveMaxTurns(this.config.maxTurns);
    this.timeoutMs = Number(this.config.timeoutMs || DEFAULT_TIMEOUT_MS);
    this.noTemperature = false;

    const mcpEndpoint = this.config.mcpEndpoint || process.env.MCP_ENDPOINT;
    if (!mcpEndpoint) {
      throw new Error('MCP_ENDPOINT is required: set it to the engine /mcp URL');
    }
    const mcpAuth =
      this.config.mcpAuthToken ||
      process.env.MCP_AUTH_TOKEN ||
      process.env.FF_MCP_AUTH_TOKEN ||
      '';
    this.mcpClient = new StreamableHttpMcpClient(mcpEndpoint, mcpAuth, 60000);
    this.excludeTools = Array.isArray(this.config.excludeTools)
      ? this.config.excludeTools
      : [
          'sleeper_create_transaction',
          'sleeper_submit_waiver_claim',
          'sleeper_cancel_waiver_claim',
          'sleeper_propose_trade',
          'sleeper_cancel_trade',
        ];
  }

  id() {
    return this.providerId;
  }

  toString() {
    return `[MCP Agent Provider ${this.backend}:${this.modelName}]`;
  }

  async callApi(prompt) {
    const startMs = Date.now();
    try {
      const tools = await this.mcpClient.getTools(this.excludeTools);
      const toolsByName = new Map(tools.map((tool) => [tool.name, tool]));
      if (this.backend === 'gemini') {
        return await this.runGeminiLoop(prompt, tools, toolsByName, startMs);
      }
      return await this.runOpenAiLoop(prompt, tools, toolsByName, startMs);
    } catch (err) {
      return {
        error: err instanceof Error ? err.message : String(err),
        latencyMs: Date.now() - startMs,
      };
    }
  }

  async runOpenAiLoop(prompt, tools, toolsByName, startMs) {
    const endpoint = normalizeGatewayChatUrl(
      this.config.apiBaseUrl || process.env.AGENT_GATEWAY_URL,
    );
    const apiKey = this.config.apiKey || process.env.AGENT_GATEWAY_API_KEY || '';
    const extraHeaders = {
      ...(this.config.headers || {}),
      ...parseExtraHeaders(process.env.AGENT_GATEWAY_HEADERS),
    };
    const headers = {
      'Content-Type': 'application/json',
      ...extraHeaders,
    };
    if (apiKey) {
      headers.Authorization = `Bearer ${apiKey}`;
    }

    const openAiTools = tools.map((tool) => ({
      type: 'function',
      function: {
        name: tool.name,
        description: tool.description || '',
        // OpenAI rejects an object schema without `properties`, which is what tools without arguments publish.
        parameters: { type: 'object', properties: {}, ...tool.inputSchema },
      },
    }));

    const messages = parsePromptMessages(prompt);
    const toolCallsMeta = [];
    const seenCalls = new Set();
    let repeatedCalls = 0;
    const usage = { prompt: 0, completion: 0, total: 0, numRequests: 0 };
    let answeredModel = this.modelName;

    for (let turn = 0; turn < this.maxTurns; turn++) {
      const data = await this.postOpenAiTurn(endpoint, headers, messages, openAiTools);
      usage.numRequests += 1;
      usage.prompt += Number(data?.usage?.prompt_tokens || 0);
      usage.completion += Number(data?.usage?.completion_tokens || 0);
      usage.total += Number(data?.usage?.total_tokens || 0);
      if (typeof data?.model === 'string' && data.model) {
        answeredModel = data.model;
      }

      const problem = incompleteReply(data);
      if (problem) {
        return {
          error: `Incomplete reply from Agent Gateway: ${problem}`,
          latencyMs: Date.now() - startMs,
          tokenUsage: usage,
          metadata: { toolCalls: toolCallsMeta, answeredModel, repeatedCalls },
        };
      }

      const msg = data.choices[0].message;
      const calls = Array.isArray(msg.tool_calls) ? msg.tool_calls : [];
      if (calls.length === 0) {
        return {
          output: answerText(msg),
          latencyMs: Date.now() - startMs,
          tokenUsage: usage,
          metadata: {
            toolCalls: toolCallsMeta,
            turns: turn + 1,
            answeredModel,
            mcpEndpoint: this.mcpClient.endpoint,
            engineVersion: this.mcpClient.engineVersion,
            repeatedCalls,
          },
        };
      }

      const assistantTurn = {
        role: 'assistant',
        content: msg.content ?? null,
        tool_calls: calls,
      };
      if (msg.reasoning_content !== undefined) {
        assistantTurn.reasoning_content = msg.reasoning_content;
      }
      if (msg.extra_content !== undefined) {
        assistantTurn.extra_content = msg.extra_content;
      }
      messages.push(assistantTurn);

      for (const call of calls) {
        const callId = call.id || `call_${turn}_${toolCallsMeta.length + 1}`;
        const fnName = call.function?.name || call.name || '';
        const rawArgs = call.function?.arguments ?? call.arguments ?? '{}';
        let parsedArgs = {};
        let parseErr = null;
        try {
          parsedArgs = typeof rawArgs === 'string' ? JSON.parse(rawArgs || '{}') : rawArgs;
        } catch (err) {
          parseErr = err instanceof Error ? err.message : String(err);
        }

        const stepStart = Date.now();
        const signature = `${fnName} ${JSON.stringify(parsedArgs)}`;
        const repeated = !parseErr && seenCalls.has(signature);
        if (!parseErr) {
          seenCalls.add(signature);
        }
        if (repeated) {
          repeatedCalls += 1;
        }
        const res = parseErr
          ? { content: `Invalid JSON arguments: ${parseErr}`, isError: true, isRpcError: true }
          : repeated
            ? { content: REPEATED_CALL_NOTICE, isError: false }
            : await this.mcpClient.callTool(fnName, parsedArgs, toolsByName);
        const stepLatencyMs = Date.now() - stepStart;

        toolCallsMeta.push({
          id: callId,
          name: fnName,
          input: parseErr ? rawArgs : parsedArgs,
          output: res.content,
          is_error: res.isError,
          is_rpc_error: Boolean(res.isRpcError),
          repeated,
          latencyMs: stepLatencyMs,
          turn: turn + 1,
        });

        const notice = convergenceNotice(this.maxTurns - (turn + 1));
        messages.push({
          role: 'tool',
          tool_call_id: callId,
          content: (res.isError ? `MCP Tool Error (${fnName}): ${res.content}` : res.content) + notice,
        });
      }
    }

    return {
      error: `Exceeded maxTurns=${this.maxTurns} while still invoking MCP tools`,
      latencyMs: Date.now() - startMs,
      tokenUsage: usage,
      metadata: { toolCalls: toolCallsMeta, turns: this.maxTurns, answeredModel, repeatedCalls },
    };
  }

  async postOpenAiTurn(endpoint, headers, messages, tools) {
    let sendTemperature = !this.noTemperature;
    for (;;) {
      const body = {
        model: this.modelName,
        messages,
        tools,
      };
      if (sendTemperature) {
        body.temperature = 0;
      }
      const res = await fetch(endpoint, {
        method: 'POST',
        headers,
        body: JSON.stringify(body),
        signal: AbortSignal.timeout(this.timeoutMs),
      });
      const text = await res.text();
      if (res.ok) {
        // Concurrent cases share this object, so each request finds out for itself. The flag only spares later
        // requests the detour.
        if (!sendTemperature) {
          this.noTemperature = true;
        }
        return JSON.parse(text);
      }
      if (sendTemperature && [400, 422].includes(res.status) && /temperature/i.test(text)) {
        sendTemperature = false;
        continue;
      }
      throw new Error(`Agent Gateway HTTP ${res.status}: ${text.slice(0, 400)}`);
    }
  }

  async runGeminiLoop(prompt, tools, toolsByName, startMs) {
    const apiKey =
      this.config.apiKey || process.env.GEMINI_API_KEY || process.env.GOOGLE_API_KEY || '';
    if (!apiKey) {
      throw new Error('GEMINI_API_KEY (or GOOGLE_API_KEY) is required for the Gemini baseline provider');
    }
    const baseUrl = (
      this.config.apiBaseUrl || 'https://generativelanguage.googleapis.com'
    ).replace(/\/+$/, '');
    const endpoint = `${baseUrl}/v1beta/models/${encodeURIComponent(this.modelName)}:generateContent`;

    const parsedMessages = parsePromptMessages(prompt);
    const systemTexts = parsedMessages
      .filter((m) => m.role === 'system')
      .map((m) => String(m.content || ''));
    const contents = parsedMessages
      .filter((m) => m.role !== 'system')
      .map((m) => ({
        role: m.role === 'assistant' ? 'model' : 'user',
        parts: [{ text: String(m.content || '') }],
      }));

    const functionDeclarations = tools.map((tool) => ({
      name: tool.name,
      description: tool.description || '',
      parameters: sanitizeSchemaForGemini(tool.inputSchema),
    }));

    const toolCallsMeta = [];
    const seenCalls = new Set();
    let repeatedCalls = 0;
    const usage = { prompt: 0, completion: 0, total: 0, numRequests: 0 };

    for (let turn = 0; turn < this.maxTurns; turn++) {
      const body = {
        contents,
        tools: [{ functionDeclarations }],
        generationConfig: { temperature: 0 },
      };
      if (systemTexts.length > 0) {
        body.systemInstruction = {
          parts: [{ text: systemTexts.join('\n\n') }],
        };
      }

      const res = await fetch(endpoint, {
        method: 'POST',
        headers: {
          'Content-Type': 'application/json',
          'x-goog-api-key': apiKey,
        },
        body: JSON.stringify(body),
        signal: AbortSignal.timeout(this.timeoutMs),
      });
      const text = await res.text();
      if (!res.ok) {
        throw new Error(`Gemini HTTP ${res.status}: ${text.slice(0, 400)}`);
      }
      const data = JSON.parse(text);
      usage.numRequests += 1;
      usage.prompt += Number(data?.usageMetadata?.promptTokenCount || 0);
      usage.completion += Number(data?.usageMetadata?.candidatesTokenCount || 0);
      usage.total += Number(data?.usageMetadata?.totalTokenCount || 0);

      const candidate = data?.candidates?.[0];
      const finish = candidate?.finishReason ?? 'STOP';
      if (finish !== 'STOP' || !candidate?.content) {
        const problem = finish === 'STOP' ? JSON.stringify(data).slice(0, 300) : `finishReason=${finish}`;
        return {
          error: `Incomplete reply from Gemini: ${problem}`,
          latencyMs: Date.now() - startMs,
          tokenUsage: usage,
          metadata: { toolCalls: toolCallsMeta, answeredModel: data?.modelVersion || this.modelName, repeatedCalls },
        };
      }
      const parts = Array.isArray(candidate.content.parts) ? candidate.content.parts : [];
      const fnCalls = parts.filter((part) => part?.functionCall?.name);

      if (fnCalls.length === 0) {
        const answerText = parts
          .filter((part) => !part?.thought && typeof part?.text === 'string')
          .map((part) => part.text)
          .join('');
        return {
          output: answerText,
          latencyMs: Date.now() - startMs,
          tokenUsage: usage,
          metadata: {
            toolCalls: toolCallsMeta,
            turns: turn + 1,
            answeredModel: data?.modelVersion || this.modelName,
            mcpEndpoint: this.mcpClient.endpoint,
            engineVersion: this.mcpClient.engineVersion,
            repeatedCalls,
          },
        };
      }

      // Preserve raw model parts (including thoughtSignature) as required by Gemini 2.5/3 tool turns.
      contents.push({
        role: 'model',
        parts,
      });

      const responseParts = [];
      for (const part of fnCalls) {
        const fnName = part.functionCall.name;
        const parsedArgs =
          part.functionCall.args && typeof part.functionCall.args === 'object'
            ? part.functionCall.args
            : {};
        const callId = part.functionCall.id || `gemini_call_${turn}_${toolCallsMeta.length + 1}`;
        const stepStart = Date.now();
        const signature = `${fnName} ${JSON.stringify(parsedArgs)}`;
        const repeated = seenCalls.has(signature);
        seenCalls.add(signature);
        if (repeated) {
          repeatedCalls += 1;
        }
        const toolRes = repeated
          ? { content: REPEATED_CALL_NOTICE, isError: false }
          : await this.mcpClient.callTool(fnName, parsedArgs, toolsByName);
        const stepLatencyMs = Date.now() - stepStart;

        toolCallsMeta.push({
          id: callId,
          name: fnName,
          input: parsedArgs,
          output: toolRes.content,
          is_error: toolRes.isError,
          is_rpc_error: Boolean(toolRes.isRpcError),
          repeated,
          latencyMs: stepLatencyMs,
          turn: turn + 1,
        });

        const notice = convergenceNotice(this.maxTurns - (turn + 1));
        responseParts.push({
          functionResponse: {
            name: fnName,
            response: toolRes.isError
              ? { error: toolRes.content }
              : { result: toolRes.content + notice },
          },
        });
      }

      contents.push({
        role: 'user',
        parts: responseParts,
      });
    }

    return {
      error: `Exceeded maxTurns=${this.maxTurns} while still invoking MCP tools`,
      latencyMs: Date.now() - startMs,
      tokenUsage: usage,
      metadata: { toolCalls: toolCallsMeta, turns: this.maxTurns, repeatedCalls },
    };
  }
}
