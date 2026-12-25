package eval

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"strings"
	"time"
)

const (
	// ProviderNameGemini identifies the direct Google Gemini REST provider.
	ProviderNameGemini = "gemini"
	// ProviderNameAgentGateway identifies the OpenAI-compatible Agent Gateway provider.
	ProviderNameAgentGateway = "agentgateway"

	// DefaultGeminiBaseURL is the Google Generative Language REST API v1beta base URL.
	DefaultGeminiBaseURL = "https://generativelanguage.googleapis.com/v1beta"
	// DefaultGeminiModel is the active Gemini 3 Flash model (gemini-2.5-flash passed its 2026-12-01 shutdown date).
	DefaultGeminiModel = "gemini-3-flash-preview"

	roleSystem    = "system"
	roleUser      = "user"
	roleAssistant = "assistant"
	roleModel     = "model"
	roleTool      = "tool"
	maxLLMBodyCap = 16 << 20
	maxRetryCount = 3
	maxRedirects  = 10

	// statusOverloaded is Anthropic's non-standard answer when the API is overloaded.
	statusOverloaded = 529

	geminiFinishStop = "STOP"
)

var (
	// ErrMissingAPIKey indicates GEMINI_API_KEY was not provided for Layer 2.
	ErrMissingAPIKey = errors.New("missing LLM API key")
	// ErrLLMHTTP indicates a non-200 HTTP response from the LLM provider.
	ErrLLMHTTP = errors.New("llm http error")
	// ErrLLMConnection indicates a connection to the LLM provider that failed or broke off before the full reply.
	ErrLLMConnection = errors.New("llm connection error")
	// ErrEmptyCandidates indicates the LLM returned zero completion candidates.
	ErrEmptyCandidates = errors.New("llm returned no candidates")
	// ErrIncompleteResponse indicates a reply that the provider blocked, cut off, or failed to finish.
	ErrIncompleteResponse = errors.New("llm response is incomplete")
)

// Provider abstracts a tool-calling chat model so Gemini or alternative providers can run Layer 2.
type Provider interface {
	Name() string
	GenerateTurn(ctx context.Context, req *TurnRequest) (*TurnResponse, error)
}

// ToolCall represents a single model-requested tool invocation.
// When a model emits invalid/non-JSON tool arguments, ArgParseError is populated
// so the agent loop records a first-try argument error and feeds it back for self-correction.
type ToolCall struct {
	ID            string         `json:"id,omitempty"`
	Name          string         `json:"name"`
	Args          map[string]any `json:"args,omitempty"`
	RawArgs       string         `json:"rawArgs,omitempty"`
	ArgParseError string         `json:"argParseError,omitempty"`
	// ExtraContent is provider state that must come back unchanged with the call on the next turn, such as the
	// thought signature that Gemini 3 requires.
	ExtraContent map[string]any `json:"extraContent,omitempty"`
}

// ToolResponseItem represents the output of one executed tool call returned to the model.
type ToolResponseItem struct {
	ID      string         `json:"id,omitempty"`
	Name    string         `json:"name"`
	Content map[string]any `json:"content"`
}

// ConversationMessage represents one turn in a multi-step tool-calling conversation.
type ConversationMessage struct {
	Role             string             `json:"role"`
	Text             string             `json:"text,omitempty"`
	ReasoningContent string             `json:"reasoningContent,omitempty"`
	ToolCalls        []ToolCall         `json:"toolCalls,omitempty"`
	ToolResponses    []ToolResponseItem `json:"toolResponses,omitempty"`
	RawModelContent  json.RawMessage    `json:"rawModelContent,omitempty"`
}

// TurnRequest holds the inputs for one model generation step.
type TurnRequest struct {
	SystemPrompt string
	Messages     []ConversationMessage
	Tools        []ToolDef
	Temperature  float64
	JSONMode     bool
}

// TurnResponse holds the parsed assistant text, tool calls, answered model version, token usage, and raw content.
type TurnResponse struct {
	Text             string
	ReasoningContent string
	ToolCalls        []ToolCall
	ModelVersion     string
	Usage            TokenUsage
	RawModelContent  json.RawMessage
}

// GeminiProvider implements Provider over the Gemini generateContent REST API.
type GeminiProvider struct {
	baseURL    string
	model      string
	apiKey     string
	httpClient *http.Client
}

type geminiRequest struct {
	SystemInstruction *geminiContent         `json:"systemInstruction,omitempty"`
	Contents          []json.RawMessage      `json:"contents"`
	Tools             []geminiToolBundle     `json:"tools,omitempty"`
	GenerationConfig  geminiGenerationConfig `json:"generationConfig"`
}

type geminiGenerationConfig struct {
	Temperature      float64 `json:"temperature"`
	ResponseMimeType string  `json:"responseMimeType,omitempty"`
}

type geminiToolBundle struct {
	FunctionDeclarations []geminiFuncDecl `json:"functionDeclarations"`
}

type geminiFuncDecl struct {
	Name                 string         `json:"name"`
	Description          string         `json:"description"`
	Parameters           map[string]any `json:"parameters,omitempty"`
	ParametersJSONSchema map[string]any `json:"parametersJsonSchema,omitempty"`
}

type geminiContent struct {
	Role  string       `json:"role,omitempty"`
	Parts []geminiPart `json:"parts"`
}

type geminiPart struct {
	Text             string              `json:"text,omitempty"`
	Thought          bool                `json:"thought,omitempty"`
	ThoughtSignature string              `json:"thoughtSignature,omitempty"`
	FunctionCall     *geminiFuncCall     `json:"functionCall,omitempty"`
	FunctionResponse *geminiFuncResponse `json:"functionResponse,omitempty"`
}

type geminiFuncCall struct {
	ID   string         `json:"id,omitempty"`
	Name string         `json:"name"`
	Args map[string]any `json:"args,omitempty"`
}

type geminiFuncResponse struct {
	ID       string         `json:"id,omitempty"`
	Name     string         `json:"name"`
	Response map[string]any `json:"response"`
}

type geminiResponse struct {
	ModelVersion  string `json:"modelVersion"`
	UsageMetadata struct {
		PromptTokenCount     int `json:"promptTokenCount"`
		CandidatesTokenCount int `json:"candidatesTokenCount"`
		TotalTokenCount      int `json:"totalTokenCount"`
	} `json:"usageMetadata"`
	Candidates []struct {
		Content       json.RawMessage `json:"content"`
		FinishReason  string          `json:"finishReason"`
		FinishMessage string          `json:"finishMessage"`
	} `json:"candidates"`
}

// NewGeminiProvider creates a Gemini REST API provider.
func NewGeminiProvider(apiKey, model, baseURL string, timeout time.Duration) (*GeminiProvider, error) {
	key := strings.TrimSpace(apiKey)
	if key == "" {
		return nil, fmt.Errorf("%w: set GEMINI_API_KEY", ErrMissingAPIKey)
	}
	if strings.TrimSpace(model) == "" {
		model = DefaultGeminiModel
	}
	if strings.TrimSpace(baseURL) == "" {
		baseURL = DefaultGeminiBaseURL
	}
	if timeout <= 0 {
		timeout = 90 * time.Second
	}
	return &GeminiProvider{
		baseURL:    strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		model:      strings.TrimSpace(model),
		apiKey:     key,
		httpClient: &http.Client{Timeout: timeout, CheckRedirect: keepConfiguredHost},
	}, nil
}

// keepConfiguredHost stops at a redirect that leaves the configured host or drops https, so that the caller gets the
// 3xx answer. net/http takes only Authorization and cookies off such a request: API keys in other headers, and on a
// 307 or 308 the prompts, would go to the new host.
func keepConfiguredHost(req *http.Request, via []*http.Request) error {
	from, to := via[0].URL, req.URL
	sameOrigin := from.Scheme == to.Scheme && strings.EqualFold(from.Host, to.Host)
	// A server may send its plain http URL to https on the default ports.
	upgraded := from.Scheme == "http" && to.Scheme == "https" && from.Port() == "" && to.Port() == "" &&
		strings.EqualFold(from.Hostname(), to.Hostname())
	if (!sameOrigin && !upgraded) || len(via) >= maxRedirects {
		return http.ErrUseLastResponse
	}
	return nil
}

// Name returns the provider and requested model identifier.
func (g *GeminiProvider) Name() string {
	return "gemini:" + g.model
}

// GenerateTurn executes one generateContent request, falling back from parametersJsonSchema
// to OpenAPI parameters if a target model rejects raw JSON Schema.
func (g *GeminiProvider) GenerateTurn(ctx context.Context, req *TurnRequest) (*TurnResponse, error) {
	resp, status, err := g.doGenerate(ctx, req, true)
	if err != nil && status == http.StatusBadRequest && len(req.Tools) > 0 && strings.Contains(err.Error(), "parametersJsonSchema") {
		resp, _, err = g.doGenerate(ctx, req, false)
	}
	return resp, err
}

func (g *GeminiProvider) doGenerate(ctx context.Context, req *TurnRequest, useRawJSONSchema bool) (*TurnResponse, int, error) {
	wireReq, err := buildGeminiWireRequest(req, useRawJSONSchema)
	if err != nil {
		return nil, 0, err
	}
	payload, err := json.Marshal(wireReq)
	if err != nil {
		return nil, 0, fmt.Errorf("marshal gemini request: %w", err)
	}

	endpoint := fmt.Sprintf("%s/models/%s:generateContent", g.baseURL, g.model)
	var lastErr error
	var lastStatus int

	for attempt := range maxRetryCount {
		if attempt > 0 {
			timer := time.NewTimer(time.Duration(attempt*attempt) * time.Second)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil, lastStatus, fmt.Errorf("gemini retry canceled: %w", ctx.Err())
			case <-timer.C:
			}
		}

		parsed, status, callErr := g.postGenerate(ctx, endpoint, payload)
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

func (g *GeminiProvider) postGenerate(ctx context.Context, endpoint string, payload []byte) (*TurnResponse, int, error) {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, 0, fmt.Errorf("build gemini request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("X-Goog-Api-Key", g.apiKey)

	resp, err := g.httpClient.Do(httpReq)
	if err != nil {
		return nil, 0, llmConnectionError(ctx, "post gemini generateContent", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxLLMBodyCap))
	if err != nil {
		return nil, resp.StatusCode, llmConnectionError(ctx, "read gemini response", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, resp.StatusCode, fmt.Errorf("%w (%d): %s",
			ErrLLMHTTP, resp.StatusCode, truncateStr(string(body), 500))
	}

	parsed, err := decodeGeminiResponse(body)
	return parsed, resp.StatusCode, err
}

func decodeGeminiResponse(body []byte) (*TurnResponse, error) {
	var wireResp geminiResponse
	if err := json.Unmarshal(body, &wireResp); err != nil {
		return nil, fmt.Errorf("decode gemini response: %w", err)
	}
	if len(wireResp.Candidates) == 0 || len(wireResp.Candidates[0].Content) == 0 {
		return nil, fmt.Errorf("%w: %s", ErrEmptyCandidates, truncateStr(string(body), 300))
	}
	// Any other reason (SAFETY, MAX_TOKENS, MALFORMED_FUNCTION_CALL, ...) leaves an empty or partial answer.
	if reason := wireResp.Candidates[0].FinishReason; reason != "" && reason != geminiFinishStop {
		return nil, fmt.Errorf("%w: finishReason=%s %s",
			ErrIncompleteResponse, reason, truncateStr(wireResp.Candidates[0].FinishMessage, 300))
	}

	rawContent := wireResp.Candidates[0].Content
	var content geminiContent
	if err := json.Unmarshal(rawContent, &content); err != nil {
		return nil, fmt.Errorf("decode gemini candidate content: %w", err)
	}

	var textParts []string
	var calls []ToolCall
	for _, p := range content.Parts {
		if p.Text != "" && !p.Thought {
			textParts = append(textParts, p.Text)
		}
		if p.FunctionCall != nil {
			args := p.FunctionCall.Args
			if args == nil {
				args = map[string]any{}
			}
			calls = append(calls, ToolCall{
				ID:   p.FunctionCall.ID,
				Name: p.FunctionCall.Name,
				Args: args,
			})
		}
	}
	return &TurnResponse{
		Text:         strings.TrimSpace(strings.Join(textParts, "\n")),
		ToolCalls:    calls,
		ModelVersion: strings.TrimSpace(wireResp.ModelVersion),
		Usage: TokenUsage{
			PromptTokens:     wireResp.UsageMetadata.PromptTokenCount,
			CompletionTokens: wireResp.UsageMetadata.CandidatesTokenCount,
			TotalTokens:      wireResp.UsageMetadata.TotalTokenCount,
		},
		RawModelContent: rawContent,
	}, nil
}

func buildGeminiWireRequest(req *TurnRequest, useRawJSONSchema bool) (*geminiRequest, error) {
	contents := make([]json.RawMessage, 0, len(req.Messages))
	for i := range req.Messages {
		encoded, err := encodeConversationMessage(&req.Messages[i])
		if err != nil {
			return nil, err
		}
		contents = append(contents, encoded)
	}

	out := &geminiRequest{
		Contents: contents,
		GenerationConfig: geminiGenerationConfig{
			Temperature: req.Temperature,
		},
	}
	if req.JSONMode {
		out.GenerationConfig.ResponseMimeType = "application/json"
	}
	if strings.TrimSpace(req.SystemPrompt) != "" {
		out.SystemInstruction = &geminiContent{
			Parts: []geminiPart{{Text: req.SystemPrompt}},
		}
	}
	if len(req.Tools) > 0 {
		decls := make([]geminiFuncDecl, 0, len(req.Tools))
		for _, t := range req.Tools {
			decl := geminiFuncDecl{
				Name:        t.Name,
				Description: t.Description,
			}
			schema := normalizeObjectSchema(t.InputSchema)
			if useRawJSONSchema {
				decl.ParametersJSONSchema = schema
			} else {
				decl.Parameters = sanitizeOpenAPISchema(schema)
			}
			decls = append(decls, decl)
		}
		out.Tools = []geminiToolBundle{{FunctionDeclarations: decls}}
	}
	return out, nil
}

func encodeConversationMessage(m *ConversationMessage) (json.RawMessage, error) {
	if len(m.RawModelContent) > 0 {
		return m.RawModelContent, nil
	}
	switch m.Role {
	case roleTool:
		parts := make([]geminiPart, 0, len(m.ToolResponses))
		for _, tr := range m.ToolResponses {
			parts = append(parts, geminiPart{
				FunctionResponse: &geminiFuncResponse{
					ID:       tr.ID,
					Name:     tr.Name,
					Response: tr.Content,
				},
			})
		}
		raw, err := json.Marshal(geminiContent{Role: roleUser, Parts: parts})
		if err != nil {
			return nil, fmt.Errorf("marshal tool response content: %w", err)
		}
		return raw, nil
	case roleModel:
		var parts []geminiPart
		if m.Text != "" {
			parts = append(parts, geminiPart{Text: m.Text})
		}
		for _, tc := range m.ToolCalls {
			parts = append(parts, geminiPart{
				FunctionCall: &geminiFuncCall{
					ID:   tc.ID,
					Name: tc.Name,
					Args: tc.Args,
				},
			})
		}
		raw, err := json.Marshal(geminiContent{Role: roleModel, Parts: parts})
		if err != nil {
			return nil, fmt.Errorf("marshal model content: %w", err)
		}
		return raw, nil
	default:
		raw, err := json.Marshal(geminiContent{
			Role:  roleUser,
			Parts: []geminiPart{{Text: m.Text}},
		})
		if err != nil {
			return nil, fmt.Errorf("marshal user content: %w", err)
		}
		return raw, nil
	}
}

func normalizeObjectSchema(in map[string]any) map[string]any {
	if len(in) == 0 {
		return map[string]any{schemaKeyType: schemaTypeObject, schemaKeyProperties: map[string]any{}}
	}
	cloned := maps.Clone(in)
	if _, ok := cloned[schemaKeyType]; !ok {
		cloned[schemaKeyType] = schemaTypeObject
	}
	if _, ok := cloned[schemaKeyProperties]; !ok {
		cloned[schemaKeyProperties] = map[string]any{}
	}
	return cloned
}

func sanitizeOpenAPISchema(in map[string]any) map[string]any {
	allowed := map[string]bool{
		schemaKeyType: true, schemaKeyDesc: true, schemaKeyProperties: true,
		schemaKeyRequired: true, schemaKeyEnum: true, schemaKeyItems: true,
	}
	out := make(map[string]any)
	for k, v := range in {
		if !allowed[k] {
			continue
		}
		switch k {
		case schemaKeyProperties:
			if props := asMap(v); props != nil {
				cleanProps := make(map[string]any, len(props))
				for pk, pv := range props {
					if pm := asMap(pv); pm != nil {
						cleanProps[pk] = sanitizeOpenAPISchema(pm)
					}
				}
				out[k] = cleanProps
			}
		case schemaKeyItems:
			if itemsMap := asMap(v); itemsMap != nil {
				out[k] = sanitizeOpenAPISchema(itemsMap)
			}
		default:
			out[k] = v
		}
	}
	return out
}

// llmConnectionError marks err as ErrLLMConnection when another attempt makes sense. After a timeout it doesn't: the
// provider may still be working on the request, and each attempt costs the full wait.
func llmConnectionError(ctx context.Context, action string, err error) error {
	cause := withoutURL(err)
	var netErr net.Error
	if ctx.Err() != nil || (errors.As(err, &netErr) && netErr.Timeout()) {
		return fmt.Errorf("%s: %w", action, cause)
	}
	return fmt.Errorf("%s: %w: %w", action, ErrLLMConnection, cause)
}

func isRetryable(status int, err error) bool {
	return errors.Is(err, ErrLLMConnection) ||
		status == statusOverloaded ||
		status == http.StatusTooManyRequests ||
		status == http.StatusInternalServerError ||
		status == http.StatusBadGateway ||
		status == http.StatusServiceUnavailable ||
		status == http.StatusGatewayTimeout
}
