package eval

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

const (
	keyFunction         = "function"
	keyRole             = "role"
	keyContent          = "content"
	keyReasoningContent = "reasoning_content"
	keyExtraContent     = "extra_content"
	defaultCallIDPrefix = "call_"
)

var (
	// ErrMissingGatewayURL indicates AGENT_GATEWAY_URL / --gateway-url was empty or invalid.
	ErrMissingGatewayURL = errors.New("invalid or missing Agent Gateway URL")
	// ErrMissingModel indicates --model / AGENT_GATEWAY_MODEL was omitted for agentgateway.
	ErrMissingModel = errors.New("missing model name for Agent Gateway")
	// ErrInvalidGatewayHeaders indicates malformed AGENT_GATEWAY_HEADERS syntax.
	ErrInvalidGatewayHeaders = errors.New("invalid Agent Gateway custom headers")
	// ErrEmptyChoices indicates the /chat/completions response contained zero choices.
	ErrEmptyChoices = errors.New("chat completions returned no choices")
)

// versionSegment matches an API version in a base URL path, such as the v1beta of /v1beta/openai.
var versionSegment = regexp.MustCompile(`/v\d+(?:(?:alpha|beta)\d*)?(?:/|$)`)

// AgentGatewayConfig configures an OpenAI-compatible Agent Gateway LLM provider.
type AgentGatewayConfig struct {
	BaseURL string
	APIKey  string
	Model   string
	Headers map[string]string
	Timeout time.Duration
}

// AgentGatewayProvider implements Provider over an OpenAI-compatible /chat/completions endpoint.
type AgentGatewayProvider struct {
	endpoint   string
	apiKey     string
	model      string
	headers    map[string]string
	httpClient *http.Client

	// Options that this route turned out to reject, so that later turns leave them out from the start.
	noTemperature    atomic.Bool
	noResponseFormat atomic.Bool
}

// gatewayOptions selects the optional request fields that some backends reject.
type gatewayOptions struct {
	temperature    bool
	responseFormat bool
}

// NewAgentGatewayProvider validates cfg and constructs an AgentGatewayProvider.
func NewAgentGatewayProvider(cfg AgentGatewayConfig) (*AgentGatewayProvider, error) {
	endpoint, err := NormalizeGatewayEndpoint(cfg.BaseURL)
	if err != nil {
		return nil, err
	}
	model := strings.TrimSpace(cfg.Model)
	if model == "" {
		return nil, fmt.Errorf("%w: set --model or AGENT_GATEWAY_MODEL", ErrMissingModel)
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 90 * time.Second
	}
	cleanHeaders := make(map[string]string, len(cfg.Headers))
	for k, v := range cfg.Headers {
		trimmedKey := strings.TrimSpace(k)
		if trimmedKey != "" {
			cleanHeaders[http.CanonicalHeaderKey(trimmedKey)] = strings.TrimSpace(v)
		}
	}
	return &AgentGatewayProvider{
		endpoint:   endpoint,
		apiKey:     strings.TrimSpace(cfg.APIKey),
		model:      model,
		headers:    cleanHeaders,
		httpClient: &http.Client{Timeout: timeout, CheckRedirect: keepConfiguredHost},
	}, nil
}

// Endpoint returns the normalized /chat/completions URL.
func (p *AgentGatewayProvider) Endpoint() string {
	return p.endpoint
}

// Name returns the provider and model identifier ("agentgateway:<model>").
func (p *AgentGatewayProvider) Name() string {
	return ProviderNameAgentGateway + ":" + p.model
}

// NormalizeGatewayEndpoint normalizes base or full URLs (https://host, https://host/v1,
// or https://host/v1/chat/completions) into a canonical /chat/completions endpoint.
// It adds /v1 only when the path names no API version.
func NormalizeGatewayEndpoint(rawURL string) (string, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return "", fmt.Errorf("%w: set --gateway-url or AGENT_GATEWAY_URL", ErrMissingGatewayURL)
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return "", fmt.Errorf("%w: %q (want http:// or https:// URL)", ErrMissingGatewayURL, rawURL)
	}

	path := strings.TrimRight(parsed.Path, "/")
	switch {
	case strings.HasSuffix(path, "/chat/completions"):
		parsed.Path = path
	case versionSegment.MatchString(path):
		parsed.Path = path + "/chat/completions"
	default:
		parsed.Path = path + "/v1/chat/completions"
	}
	return parsed.String(), nil
}

// ParseGatewayHeaders parses optional custom gateway headers from either a JSON object
// (`{"X-Route":"fast"}`) or comma-separated pairs (`X-Header=val,X-Other=val2`).
func ParseGatewayHeaders(raw string) (map[string]string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return map[string]string{}, nil
	}
	if strings.HasPrefix(trimmed, "{") {
		var parsed map[string]string
		if err := json.Unmarshal([]byte(trimmed), &parsed); err != nil {
			return nil, fmt.Errorf("%w: invalid JSON object: %w", ErrInvalidGatewayHeaders, err)
		}
		out := make(map[string]string, len(parsed))
		for k, v := range parsed {
			name := strings.TrimSpace(k)
			if name == "" {
				return nil, fmt.Errorf("%w: empty header name in JSON", ErrInvalidGatewayHeaders)
			}
			out[http.CanonicalHeaderKey(name)] = strings.TrimSpace(v)
		}
		return out, nil
	}

	out := make(map[string]string)
	for entry := range strings.SplitSeq(trimmed, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		key, val, ok := cutHeaderPair(entry)
		if !ok {
			return nil, fmt.Errorf("%w: %q (expected Key=Value)", ErrInvalidGatewayHeaders, entry)
		}
		out[http.CanonicalHeaderKey(key)] = val
	}
	return out, nil
}

func cutHeaderPair(entry string) (string, string, bool) {
	eqIdx := strings.IndexByte(entry, '=')
	colonIdx := strings.IndexByte(entry, ':')
	sep := '='
	switch {
	case eqIdx < 0 && colonIdx < 0:
		return "", "", false
	case colonIdx >= 0 && (eqIdx < 0 || colonIdx < eqIdx):
		sep = ':'
	}
	k, v, ok := strings.Cut(entry, string(sep))
	k = strings.TrimSpace(k)
	v = strings.TrimSpace(v)
	if !ok || k == "" {
		return "", "", false
	}
	return k, v, true
}

// GenerateTurn executes one OpenAI-compatible /chat/completions turn. When the backend rejects the request, it tries
// again without the optional field that can be the cause: Claude 4.7 and later and some GPT-5 models accept only their
// default temperature, and not every route supports json_object mode.
func (p *AgentGatewayProvider) GenerateTurn(ctx context.Context, req *TurnRequest) (*TurnResponse, error) {
	opts := gatewayOptions{
		temperature:    !p.noTemperature.Load(),
		responseFormat: req.JSONMode && !p.noResponseFormat.Load(),
	}
	asked := opts
	for {
		resp, status, err := p.doGenerate(ctx, req, opts)
		if err != nil {
			if opts.dropRejected(status, err) {
				continue
			}
			return nil, err
		}
		if asked.temperature && !opts.temperature {
			p.noTemperature.Store(true)
		}
		if asked.responseFormat && !opts.responseFormat {
			p.noResponseFormat.Store(true)
		}
		return resp, nil
	}
}

// dropRejected turns off the option that a rejected request most likely failed on, and reports whether one was left.
func (o *gatewayOptions) dropRejected(status int, err error) bool {
	if status != http.StatusBadRequest && status != http.StatusUnprocessableEntity {
		return false
	}
	switch {
	case o.temperature && strings.Contains(strings.ToLower(err.Error()), "temperature"):
		o.temperature = false
	case o.responseFormat:
		// The message need not name response_format: a gateway may turn json_object into a schema that the backend
		// then rejects in its own words.
		o.responseFormat = false
	default:
		return false
	}
	return true
}

func (p *AgentGatewayProvider) doGenerate(ctx context.Context, req *TurnRequest, opts gatewayOptions) (*TurnResponse, int, error) {
	wireBody, err := buildGatewayRequestBody(p.model, req, opts)
	if err != nil {
		return nil, 0, err
	}
	payload, err := json.Marshal(wireBody)
	if err != nil {
		return nil, 0, fmt.Errorf("marshal agentgateway request: %w", err)
	}

	var lastErr error
	var lastStatus int
	for attempt := range maxRetryCount {
		if attempt > 0 {
			timer := time.NewTimer(time.Duration(attempt*attempt) * time.Second)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil, lastStatus, fmt.Errorf("agentgateway retry canceled: %w", ctx.Err())
			case <-timer.C:
			}
		}

		parsed, status, callErr := p.postChatCompletions(ctx, payload)
		if callErr == nil {
			return parsed, status, nil
		}
		lastErr = callErr
		lastStatus = status
		if !isRetryable(status, callErr) {
			return nil, status, callErr
		}
	}
	return nil, lastStatus, lastErr
}

func (p *AgentGatewayProvider) postChatCompletions(ctx context.Context, payload []byte) (*TurnResponse, int, error) {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, 0, fmt.Errorf("build agentgateway request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if p.apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+p.apiKey)
	}
	for _, k := range sortedHeaderKeys(p.headers) {
		if k == "Host" {
			httpReq.Host = p.headers[k] // net/http ignores a Host in Header
			continue
		}
		httpReq.Header.Set(k, p.headers[k])
	}

	resp, err := p.httpClient.Do(httpReq)
	if err != nil {
		return nil, 0, llmConnectionError(ctx, "post agentgateway chat/completions", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxLLMBodyCap))
	if err != nil {
		return nil, resp.StatusCode, llmConnectionError(ctx, "read agentgateway response", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, resp.StatusCode, fmt.Errorf("%w (%d): %s",
			ErrLLMHTTP, resp.StatusCode, truncateStr(string(body), 500))
	}

	parsed, err := decodeGatewayResponse(body)
	return parsed, resp.StatusCode, err
}

func buildGatewayRequestBody(model string, req *TurnRequest, opts gatewayOptions) (map[string]any, error) {
	messages, err := encodeGatewayMessages(req.SystemPrompt, req.Messages)
	if err != nil {
		return nil, err
	}
	body := map[string]any{
		"model":    model,
		"messages": messages,
		"stream":   false,
	}
	if opts.temperature {
		body["temperature"] = req.Temperature
	}
	if len(req.Tools) > 0 {
		tools := make([]map[string]any, 0, len(req.Tools))
		for _, t := range req.Tools {
			tools = append(tools, map[string]any{
				schemaKeyType: keyFunction,
				keyFunction: map[string]any{
					keyName:       t.Name,
					schemaKeyDesc: t.Description,
					"parameters":  SanitizeGatewaySchema(t.InputSchema),
				},
			})
		}
		body["tools"] = tools
	}
	if opts.responseFormat {
		body["response_format"] = map[string]any{schemaKeyType: "json_object"}
	}
	return body, nil
}

func encodeGatewayMessages(systemPrompt string, history []ConversationMessage) ([]map[string]any, error) {
	out := make([]map[string]any, 0, len(history)+1)
	if strings.TrimSpace(systemPrompt) != "" {
		out = append(out, map[string]any{
			keyRole:    roleSystem,
			keyContent: systemPrompt,
		})
	}
	for i := range history {
		msg := &history[i]
		switch msg.Role {
		case roleTool:
			toolMsgs, err := encodeGatewayToolResponses(msg.ToolResponses)
			if err != nil {
				return nil, err
			}
			out = append(out, toolMsgs...)
		case roleModel, roleAssistant:
			assistantMsg, err := encodeGatewayAssistantMessage(msg)
			if err != nil {
				return nil, err
			}
			out = append(out, assistantMsg)
		default:
			out = append(out, map[string]any{
				keyRole:    roleUser,
				keyContent: msg.Text,
			})
		}
	}
	return out, nil
}

func encodeGatewayAssistantMessage(msg *ConversationMessage) (map[string]any, error) {
	entry := map[string]any{
		keyRole: roleAssistant,
	}
	if msg.Text != "" || len(msg.ToolCalls) == 0 {
		entry[keyContent] = msg.Text
	} else {
		entry[keyContent] = nil
	}
	if len(msg.ToolCalls) == 0 {
		return entry, nil
	}
	wireCalls := make([]map[string]any, 0, len(msg.ToolCalls))
	for idx, tc := range msg.ToolCalls {
		callID := tc.ID
		if callID == "" {
			callID = defaultCallIDPrefix + strconv.Itoa(idx+1)
		}
		// Some backends parse these arguments and reject the request when they are not a JSON object. For a malformed
		// call, the tool response quotes what the model sent.
		argsStr := tc.RawArgs
		if strings.TrimSpace(argsStr) == "" || tc.ArgParseError != "" {
			argsMap := tc.Args
			if argsMap == nil {
				argsMap = map[string]any{}
			}
			encoded, err := json.Marshal(argsMap)
			if err != nil {
				return nil, fmt.Errorf("marshal assistant tool_call args: %w", err)
			}
			argsStr = string(encoded)
		}
		wireCall := map[string]any{
			"id":          callID,
			schemaKeyType: keyFunction,
			keyFunction: map[string]any{
				keyName:     tc.Name,
				"arguments": argsStr,
			},
		}
		if len(tc.ExtraContent) > 0 {
			wireCall[keyExtraContent] = tc.ExtraContent
		}
		wireCalls = append(wireCalls, wireCall)
	}
	entry["tool_calls"] = wireCalls
	// DeepSeek rejects a tool call that comes back without the reasoning it was sent with.
	if msg.ReasoningContent != "" {
		entry[keyReasoningContent] = msg.ReasoningContent
	}
	return entry, nil
}

func encodeGatewayToolResponses(responses []ToolResponseItem) ([]map[string]any, error) {
	out := make([]map[string]any, 0, len(responses))
	for idx, tr := range responses {
		callID := tr.ID
		if callID == "" {
			callID = defaultCallIDPrefix + strconv.Itoa(idx+1)
		}
		contentStr := extractToolResponseString(tr.Content)
		if contentStr == "" {
			encoded, err := json.Marshal(tr.Content)
			if err != nil {
				return nil, fmt.Errorf("marshal tool response %s: %w", tr.Name, err)
			}
			contentStr = string(encoded)
		}
		out = append(out, map[string]any{
			keyRole:        roleTool,
			"tool_call_id": callID,
			keyName:        tr.Name,
			keyContent:     contentStr,
		})
	}
	return out, nil
}

func extractToolResponseString(content map[string]any) string {
	if len(content) == 1 {
		if res, ok := content["result"].(string); ok {
			return res
		}
	}
	return ""
}

// SanitizeGatewaySchema normalizes an MCP tool inputSchema for strict OpenAI-compatible gateways,
// ensuring parameters always has type="object" and properties={} even when empty.
func SanitizeGatewaySchema(in map[string]any) map[string]any {
	out := sanitizeSchemaNode(in)
	out[schemaKeyType] = schemaTypeObject
	if asMap(out[schemaKeyProperties]) == nil {
		out[schemaKeyProperties] = map[string]any{}
	}
	if reqSlice, hasReq := cleanRequiredSlice(out[schemaKeyRequired]); hasReq {
		out[schemaKeyRequired] = reqSlice
	} else {
		delete(out, schemaKeyRequired)
	}
	return out
}

func sanitizeSchemaNode(in map[string]any) map[string]any {
	if len(in) == 0 {
		return map[string]any{}
	}
	out := make(map[string]any, len(in))
	for k, v := range in {
		if k == "$schema" || v == nil {
			continue
		}
		switch k {
		case schemaKeyProperties:
			if props := asMap(v); props != nil {
				cleanProps := make(map[string]any, len(props))
				for pk, pv := range props {
					if pm := asMap(pv); pm != nil {
						cleanProps[pk] = sanitizeSchemaNode(pm)
					}
				}
				out[k] = cleanProps
			}
		case schemaKeyItems:
			if im := asMap(v); im != nil {
				out[k] = sanitizeSchemaNode(im)
			}
		default:
			out[k] = v
		}
	}
	if asString(out[schemaKeyType]) == schemaTypeObject && asMap(out[schemaKeyProperties]) == nil {
		out[schemaKeyProperties] = map[string]any{}
	}
	return out
}

func cleanRequiredSlice(v any) ([]string, bool) {
	if strs, ok := v.([]string); ok {
		return strs, len(strs) > 0
	}
	items := asSlice(v)
	if len(items) == 0 {
		return nil, false
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		if s := strings.TrimSpace(asString(item)); s != "" {
			out = append(out, s)
		}
	}
	return out, len(out) > 0
}

func decodeGatewayResponse(body []byte) (*TurnResponse, error) {
	var raw map[string]any
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("decode chat completions json: %w", err)
	}
	choices := asSlice(raw["choices"])
	if len(choices) == 0 {
		return nil, fmt.Errorf("%w: %s", ErrEmptyChoices, truncateStr(string(body), 300))
	}
	choice := asMap(choices[0])
	if err := checkGatewayChoice(choice); err != nil {
		return nil, err
	}
	message := asMap(choice["message"])
	if message == nil {
		return nil, fmt.Errorf("%w: choice[0] has no message", ErrEmptyChoices)
	}

	text := extractAssistantContent(message[keyContent])
	if text == "" {
		text = mapStr(message, "refusal")
	}
	calls := parseGatewayToolCalls(asSlice(message["tool_calls"]))
	usage := parseGatewayUsage(asMap(raw["usage"]))

	return &TurnResponse{
		Text:             text,
		ReasoningContent: asString(message[keyReasoningContent]),
		ToolCalls:        calls,
		ModelVersion:     mapStr(raw, "model"),
		Usage:            usage,
	}, nil
}

// checkGatewayChoice rejects a choice that was blocked, cut off by an output limit (this harness sets none), or failed
// upstream. Its text is empty or partial, and grading that would blame the model.
func checkGatewayChoice(choice map[string]any) error {
	if upstream := choice[keyError]; upstream != nil {
		return fmt.Errorf("%w: %s", ErrIncompleteResponse, truncateStr(fmt.Sprint(upstream), 300))
	}
	switch reason := mapStr(choice, "finish_reason"); reason {
	case "content_filter", "length", keyError:
		return fmt.Errorf("%w: finish_reason=%s", ErrIncompleteResponse, reason)
	default:
		return nil
	}
}

func extractAssistantContent(rawContent any) string {
	if rawContent == nil {
		return ""
	}
	if s, ok := rawContent.(string); ok {
		return strings.TrimSpace(s)
	}
	var parts []string
	for _, item := range asSlice(rawContent) {
		partMap := asMap(item)
		if asString(partMap[schemaKeyType]) == "text" {
			if t := strings.TrimSpace(asString(partMap["text"])); t != "" {
				parts = append(parts, t)
			}
		}
	}
	return strings.TrimSpace(strings.Join(parts, "\n"))
}

func parseGatewayToolCalls(rawCalls []any) []ToolCall {
	if len(rawCalls) == 0 {
		return nil
	}
	calls := make([]ToolCall, 0, len(rawCalls))
	for idx, item := range rawCalls {
		cm := asMap(item)
		if cm == nil {
			continue
		}
		fn := asMap(cm[keyFunction])
		if fn == nil {
			continue
		}
		callID := mapStr(cm, "id")
		if callID == "" {
			callID = defaultCallIDPrefix + strconv.Itoa(idx+1)
		}
		name := mapStr(fn, keyName)
		rawArgs := extractRawArgsString(fn["arguments"])
		argsMap, parseErr := parseToolCallArguments(rawArgs)
		tc := ToolCall{
			ID:           callID,
			Name:         name,
			Args:         argsMap,
			RawArgs:      rawArgs,
			ExtraContent: asMap(cm[keyExtraContent]),
		}
		if parseErr != "" {
			tc.ArgParseError = parseErr
		}
		calls = append(calls, tc)
	}
	return calls
}

func extractRawArgsString(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	encoded, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprintf("%v", v)
	}
	return string(encoded)
}

func parseToolCallArguments(rawArgs string) (map[string]any, string) {
	trimmed := strings.TrimSpace(rawArgs)
	if trimmed == "" {
		return map[string]any{}, ""
	}
	var parsed any
	if err := json.Unmarshal([]byte(trimmed), &parsed); err != nil {
		return nil, fmt.Sprintf("invalid JSON in tool call arguments: %v (raw: %s)", err, truncateStr(trimmed, 180))
	}
	obj, ok := parsed.(map[string]any)
	if !ok {
		return nil, fmt.Sprintf("tool call arguments must be a JSON object, got %T (raw: %s)", parsed, truncateStr(trimmed, 180))
	}
	return obj, ""
}

func parseGatewayUsage(usageMap map[string]any) TokenUsage {
	if usageMap == nil {
		return TokenUsage{}
	}
	prompt, _ := asInt(usageMap["prompt_tokens"])
	completion, _ := asInt(usageMap["completion_tokens"])
	total, _ := asInt(usageMap["total_tokens"])
	if total == 0 && (prompt > 0 || completion > 0) {
		total = prompt + completion
	}
	return TokenUsage{
		PromptTokens:     prompt,
		CompletionTokens: completion,
		TotalTokens:      total,
	}
}

func sortedHeaderKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
