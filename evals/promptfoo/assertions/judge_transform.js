// Assertion-scoped output transform for `type: llm-rubric`.
// Prepends the actual MCP tool calls and JSON outputs from `context.metadata.toolCalls`
// so the judge LLM grades Groundedness against real tool payloads while keeping
// the clean assistant answer untouched in `promptfoo view`.
//
// Dual-mode compatibility: Promptfoo loads `file://` strings inside external test YAML
// files as inline function bodies (`new Function('output', 'context', code)`), whereas
// Node unit tests load this file via CommonJS `require()`.

function formatOutputForJudge(rawOutput, rawContext) {
  const maxToolOutputChars = 20000;
  const answer =
    typeof rawOutput === 'string' ? rawOutput : JSON.stringify(rawOutput ?? '');
  const toolCalls = rawContext?.metadata?.toolCalls;
  if (!Array.isArray(toolCalls) || toolCalls.length === 0) {
    return answer;
  }

  const formattedSteps = toolCalls.map((call, idx) => {
    const name = call?.name || call?.function?.name || 'unknown_tool';
    const argsJson = JSON.stringify(call?.input ?? call?.arguments ?? {});
    const status = call?.is_error || call?.isError ? 'ERROR' : 'OK';
    const text =
      typeof call?.output === 'string'
        ? call.output
        : JSON.stringify(call?.output ?? '');
    const body =
      text.length <= maxToolOutputChars
        ? text
        : `${text.slice(0, maxToolOutputChars)}\n... [truncated ${text.length - maxToolOutputChars} chars]`;
    return `[Step ${idx + 1}] ${name}(${argsJson}) [${status}]\n${body}`;
  });

  return [
    '=== MCP TOOL CALLS & OUTPUTS (GROUND TRUTH EVIDENCE) ===',
    formattedSteps.join('\n\n'),
    '=== ASSISTANT FINAL ANSWER (EVALUATE THIS AGAINST EVIDENCE & RUBRIC) ===',
    answer,
  ].join('\n\n');
}

if (typeof module !== 'undefined' && module.exports) {
  module.exports = formatOutputForJudge;
} else if (typeof output !== 'undefined') {
  // Executed inside Promptfoo's inline transform wrapper: (output, context) => { ... }
  // eslint-disable-next-line no-undef
  return formatOutputForJudge(output, typeof context !== 'undefined' ? context : undefined);
}
