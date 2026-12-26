import assert from 'node:assert/strict';
import http from 'node:http';
import test from 'node:test';

import JudgeProvider from './judge_provider.mjs';
import McpAgentProvider, { resolveMaxTurns } from './mcp_agent_provider.mjs';

const TOOLS = [
  { name: 'get_nfl_state', inputSchema: { type: 'object' }, annotations: { readOnlyHint: true } },
];
const ENGINE_VERSION = 'v1.10.0+0123456789abcdef0123456789abcdef01234567';
const MCP_REPLIES = { initialize: { serverInfo: { version: ENGINE_VERSION } }, 'tools/list': { tools: TOOLS } };
const TOOL_CALL = { id: 'c1', type: 'function', function: { name: 'get_nfl_state', arguments: '{}' } };
const say = (message, finish_reason = 'stop') => [200, { choices: [{ message, finish_reason }] }];
const callsTool = (body) => !body.messages.some((m) => m.role === 'tool');

// One local server plays both the gateway and the MCP server. `chat` and `toolsCall` return [status, body].
async function startServer(t, { chat, toolsCall = () => [200, { result: { content: [{ text: '{}' }] } }] }) {
  const requests = [];
  const server = http.createServer(async (req, res) => {
    let raw = '';
    for await (const chunk of req) {
      raw += chunk;
    }
    const body = JSON.parse(raw);
    let reply;
    if (req.url === '/mcp') {
      reply = body.method === 'tools/call' ? toolsCall(body) : [200, { result: MCP_REPLIES[body.method] }];
    } else {
      requests.push({ url: req.url, headers: req.headers, body });
      reply = chat(body);
    }
    res.writeHead(reply[0], { 'Content-Type': 'application/json' });
    res.end(JSON.stringify(reply[1]));
  });
  await new Promise((resolve) => server.listen(0, '127.0.0.1', resolve));
  t.after(() => server.close());
  const origin = `http://127.0.0.1:${server.address().port}`;
  const provider = new McpAgentProvider({
    config: { model: 'm', apiBaseUrl: origin, mcpEndpoint: `${origin}/mcp` },
  });
  return { origin, provider, requests };
}

function setEnv(t, vars) {
  for (const [key, value] of Object.entries(vars)) {
    const before = process.env[key];
    process.env[key] = value;
    t.after(() => (before === undefined ? delete process.env[key] : (process.env[key] = before)));
  }
}

test('a tool without arguments is offered with an empty properties object', async (t) => {
  const { provider, requests } = await startServer(t, { chat: () => say({ content: 'ok' }) });
  await provider.callApi('q');
  assert.deepEqual(requests[0].body.tools[0].function.parameters, { type: 'object', properties: {} });
});

test('concurrent cases all survive a model that takes no temperature', async (t) => {
  const { provider } = await startServer(t, {
    chat: (body) =>
      'temperature' in body
        ? [400, { error: { message: 'temperature is not supported' } }]
        : say({ content: 'ok' }),
  });
  const results = await Promise.all(['a', 'b', 'c', 'd'].map((q) => provider.callApi(q)));
  assert.deepEqual(results.map((r) => r.error ?? r.output), ['ok', 'ok', 'ok', 'ok']);
});

test('a cut-off, filtered or failed reply is an error and a refusal is an answer', async (t) => {
  let reply;
  const { provider } = await startServer(t, { chat: () => reply });
  for (const [bad, message] of [
    [say({ content: 'The season is' }, 'length'), /finish_reason=length/],
    [say({ content: null }, 'content_filter'), /finish_reason=content_filter/],
    [[200, { choices: [{ message: { content: '' }, error: { code: 502 } }] }], /502/],
    [[200, { choices: [] }], /no message/],
  ]) {
    reply = bad;
    assert.match((await provider.callApi('q')).error, message);
  }
  reply = say({ content: null, refusal: 'I cannot help.' });
  assert.equal((await provider.callApi('q')).output, 'I cannot help.');
});

test('an MCP outage is an error and a rejected call goes back to the model', async (t) => {
  let mcp = [502, { message: 'bad gateway' }];
  const { provider } = await startServer(t, {
    chat: (body) => say(callsTool(body) ? { tool_calls: [TOOL_CALL] } : { content: 'done' }),
    toolsCall: () => mcp,
  });
  assert.match((await provider.callApi('q')).error, /MCP server error \(get_nfl_state\): MCP HTTP 502/);

  mcp = [200, { error: { code: -32602, message: 'invalid params' } }];
  const res = await provider.callApi('q');
  assert.equal(res.output, 'done');
  assert.equal(res.metadata.toolCalls[0].is_rpc_error, true);
});

test('the judge sends gateway headers to the gateway only', async (t) => {
  const { origin, requests } = await startServer(t, { chat: () => say({ content: '{"pass":true}' }) });
  const grade = () =>
    new JudgeProvider({
      config: {
        model: 'j',
        apiBaseUrl: `${origin}/v1`,
        apiKeyEnvar: 'PF_TEST_JUDGE_KEY',
        headers: { 'X-Route': 'eval' },
      },
    }).callApi('grade this');
  setEnv(t, { AGENT_GATEWAY_URL: origin, AGENT_GATEWAY_HEADERS: 'X-Team=ff', PF_TEST_JUDGE_KEY: 'k' });
  await grade();
  setEnv(t, { AGENT_GATEWAY_URL: 'http://gateway.invalid/v1' });
  await grade();

  assert.deepEqual(
    requests.map(({ url, headers }) => [url, headers['x-route'], headers['x-team'], headers.authorization]),
    [
      ['/v1/chat/completions', 'eval', 'ff', 'Bearer k'],
      ['/v1/chat/completions', undefined, undefined, 'Bearer k'],
    ],
  );
});

test('the judge repeats a request without the temperature that its model refuses', async (t) => {
  const { origin, requests } = await startServer(t, {
    chat: (body) =>
      'temperature' in body
        ? [400, { error: { message: '`temperature` is deprecated for this model.' } }]
        : say({ content: '{"pass":true}' }),
  });
  const judge = new JudgeProvider({ config: { model: 'j', apiBaseUrl: origin } });
  assert.equal(JSON.parse((await judge.callApi('q')).output).pass, true);
  // Only the temperature goes. JSON mode and the low reasoning effort stay.
  assert.equal(requests.length, 2);
  assert.deepEqual(requests[1].body.response_format, { type: 'json_object' });
  assert.equal(requests[1].body.reasoning_effort, 'low');
});

test('the judge throws when it has no verdict, so the case is not graded', async (t) => {
  const { origin } = await startServer(t, { chat: () => say({ content: 'I cannot grade this.' }) });
  const judge = new JudgeProvider({ config: { model: 'j', apiBaseUrl: origin } });
  await assert.rejects(judge.callApi('q'), /no parsable verdict/);
});

// The GitHub workflow runs Promptfoo without run-eval.mjs, so its artifact has no other record of the engine.
test('an answer names the engine build that it measured', async (t) => {
  const { origin, provider } = await startServer(t, {
    chat: (body) =>
      body.contents ? [200, { candidates: [{ content: { parts: [{ text: 'ok' }] } }] }] : say({ content: 'ok' }),
  });
  const gemini = new McpAgentProvider({
    config: { backend: 'gemini', model: 'm', apiKey: 'k', apiBaseUrl: origin, mcpEndpoint: `${origin}/mcp` },
  });
  for (const p of [provider, gemini]) {
    const res = await p.callApi('q');
    assert.equal(res.output, 'ok');
    assert.equal(res.metadata.engineVersion, ENGINE_VERSION);
  }
});

test('a repeated identical tool call is answered from the earlier result', async (t) => {
  const mcpCalls = [];
  const { provider } = await startServer(t, {
    chat: (body) => {
      const toolMessages = body.messages.filter((m) => m.role === 'tool').length;
      return say(toolMessages < 2 ? { tool_calls: [TOOL_CALL] } : { content: 'done' });
    },
    toolsCall: (body) => {
      mcpCalls.push(body);
      return [200, { result: { content: [{ text: '{}' }] } }];
    },
  });
  const res = await provider.callApi('q');
  assert.equal(res.output, 'done');
  assert.equal(mcpCalls.length, 1, 'the identical call must not reach MCP twice');
  assert.equal(res.metadata.repeatedCalls, 1);
  assert.equal(res.metadata.toolCalls[1].repeated, true);
});

test('a tool result near the turn cap asks the model to converge', async (t) => {
  setEnv(t, { PF_MAX_TURNS: '2' });
  const { provider, requests } = await startServer(t, {
    chat: (body) => say(callsTool(body) ? { tool_calls: [TOOL_CALL] } : { content: 'done' }),
  });
  const res = await provider.callApi('q');
  assert.equal(res.output, 'done');
  const toolMessage = requests[1].body.messages.find((m) => m.role === 'tool');
  assert.match(toolMessage.content, /Convergence notice: 1 turn left/);
});

test('resolveMaxTurns: config wins over env, and a bad value falls back to 10', () => {
  const original = process.env.PF_MAX_TURNS;
  try {
    delete process.env.PF_MAX_TURNS;
    assert.equal(resolveMaxTurns(undefined), 10, 'no cap set: the default');
    assert.equal(resolveMaxTurns(4), 4, 'the provider config wins');

    process.env.PF_MAX_TURNS = '6';
    assert.equal(resolveMaxTurns(undefined), 6, 'PF_MAX_TURNS raises the cap');
    assert.equal(resolveMaxTurns(''), 6, 'a blank config value leaves the env in charge');
    assert.equal(resolveMaxTurns(4), 4, 'an explicit config value still wins');

    for (const bad of ['', '  ', 'many', '0', '0.5', '-3']) {
      process.env.PF_MAX_TURNS = bad;
      assert.equal(resolveMaxTurns(undefined), 10, `PF_MAX_TURNS=${JSON.stringify(bad)} is ignored`);
    }
  } finally {
    if (original === undefined) delete process.env.PF_MAX_TURNS;
    else process.env.PF_MAX_TURNS = original;
  }
});
