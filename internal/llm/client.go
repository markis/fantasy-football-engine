package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode"

	"ff-engine/internal/telemetry"
)

var (
	errChatHTTP        = errors.New("chat HTTP error")
	errNoChoices       = errors.New("chat response has no choices")
	errEmptyContent    = errors.New("chat response has no content")
	errUnknownProvider = errors.New("unknown LLM provider")
)

// maxErrorBodyBytes caps how much of a non-200 response body is read for
// the error message — error paths must not become unbounded allocations.
const maxErrorBodyBytes = 64 << 10 // 64 KiB

// maxChatResponseBytes caps how much of a 200 OK chat response is read. It is
// a var so tests can lower it without large allocations.
var maxChatResponseBytes int64 = 16 << 20 // 16 MiB

// Provider identifiers recognized by the chat client. "ollama-cloud" is the
// default and speaks Ollama's native /api/chat protocol. "agentgateway"
// (and the generic "openai") speak the OpenAI chat-completions protocol at
// {url}/v1/chat/completions — used for gateways that expose model aliases
// (e.g. the cluster's agentgateway LLM proxy).
const (
	ProviderOllamaCloud  = "ollama-cloud"
	ProviderAgentgateway = "agentgateway"
	ProviderOpenAI       = "openai"
)

// Client is a chat completion client whose wire format is selected by the
// configured provider.
type Client struct {
	provider string
	url      string
	model    string
	apiKey   string
	client   *http.Client
}

// New creates a new chat client for the given provider, base URL, and model.
func New(provider, url, model, apiKey string, timeout time.Duration) *Client {
	return &Client{
		provider: strings.ToLower(strings.TrimSpace(provider)),
		url:      strings.TrimRight(url, "/"),
		model:    model,
		apiKey:   apiKey,
		client:   telemetry.NewHTTPClient(timeout),
	}
}

// openaiCompatible reports whether the provider speaks the OpenAI
// chat-completions wire format instead of Ollama's native /api/chat protocol.
func (c *Client) openaiCompatible() bool {
	return c.provider == ProviderAgentgateway || c.provider == ProviderOpenAI
}

// chatMessage is shared by both wire formats.
type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// chatRequest is the JSON body for the Ollama /api/chat endpoint.
type chatRequest struct {
	Model    string        `json:"model"`
	Messages []chatMessage `json:"messages"`
	Stream   bool          `json:"stream"`
	Think    bool          `json:"think"`
	Options  chatOptions   `json:"options"`
}

type chatOptions struct {
	Temperature float64 `json:"temperature"`
}

// chatResponse is the JSON response from the Ollama /api/chat endpoint.
type chatResponse struct {
	Message chatMessage `json:"message"`
}

// openaiChatRequest is the JSON body for the OpenAI
// /v1/chat/completions endpoint.
type openaiChatRequest struct {
	Model       string        `json:"model"`
	Messages    []chatMessage `json:"messages"`
	Stream      bool          `json:"stream"`
	Temperature float64       `json:"temperature"`
}

// openaiChatResponse is the JSON response from the OpenAI
// /v1/chat/completions endpoint.
type openaiChatResponse struct {
	Choices []openaiChatChoice `json:"choices"`
}

type openaiChatChoice struct {
	Message chatMessage `json:"message"`
}

// buildRequest constructs the endpoint URL and wire payload for the
// configured provider, rejecting unrecognized provider identifiers.
func (c *Client) buildRequest(messages []chatMessage, temperature float64) (string, any, error) {
	switch c.provider {
	case ProviderOllamaCloud:
		return c.url + "/api/chat", chatRequest{
			Model:    c.model,
			Messages: messages,
			Stream:   false,
			Think:    false,
			Options:  chatOptions{Temperature: temperature},
		}, nil
	case ProviderAgentgateway, ProviderOpenAI:
		return c.url + "/v1/chat/completions", openaiChatRequest{
			Model:       c.model,
			Messages:    messages,
			Stream:      false,
			Temperature: temperature,
		}, nil
	default:
		return "", nil, fmt.Errorf("%w: %q", errUnknownProvider, c.provider)
	}
}

// Chat sends a single-turn user message and returns the assistant's response.
// The response is never empty: a completion without text is an error.
func (c *Client) Chat(ctx context.Context, prompt string, temperature float64) (string, error) {
	return c.ChatWithSystem(ctx, "", prompt, temperature)
}

// ChatWithSystem sends a chat completion with an optional system instruction
// message separated from the user data message, and returns the assistant's
// response. Separating trusted instructions (system role) from untrusted
// external text (user role) reduces prompt-injection surface. Like Chat, it
// never returns an empty response.
func (c *Client) ChatWithSystem(ctx context.Context, systemPrompt, userPrompt string, temperature float64) (string, error) {
	messages := make([]chatMessage, 0, 2)
	if systemPrompt != "" {
		messages = append(messages, chatMessage{Role: "system", Content: systemPrompt})
	}
	messages = append(messages, chatMessage{Role: "user", Content: userPrompt})

	endpoint, body, err := c.buildRequest(messages, temperature)
	if err != nil {
		return "", err
	}

	bodyBytes, err := json.Marshal(body)
	if err != nil {
		return "", fmt.Errorf("marshal chat request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return "", fmt.Errorf("create chat request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if c.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
	}

	resp, err := telemetry.DoWithRetry(c.client, req)
	if err != nil {
		return "", fmt.Errorf("chat request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		errBody, readErr := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
		if readErr != nil {
			return "", fmt.Errorf("%w (%d): read error body: %w", errChatHTTP, resp.StatusCode, readErr)
		}
		return "", fmt.Errorf("%w (%d): %s", errChatHTTP, resp.StatusCode, string(errBody))
	}

	respBody, readErr := io.ReadAll(io.LimitReader(resp.Body, maxChatResponseBytes))
	if readErr != nil {
		return "", fmt.Errorf("read chat response: %w", readErr)
	}

	content, err := c.decodeContent(respBody)
	if err != nil {
		return "", err
	}
	// Callers record the answer for good ("not relevant", "no facts", "no
	// story"), so a completion without text must not look like an answer.
	if content == "" {
		return "", errEmptyContent
	}
	return content, nil
}

// decodeContent extracts the assistant message text from the response body
// for the configured wire format.
func (c *Client) decodeContent(respBody []byte) (string, error) {
	switch c.provider {
	case ProviderAgentgateway, ProviderOpenAI:
		var result openaiChatResponse
		if err := json.Unmarshal(respBody, &result); err != nil {
			return "", fmt.Errorf("decode chat response: %w", err)
		}
		if len(result.Choices) == 0 {
			return "", errNoChoices
		}
		return strings.TrimSpace(result.Choices[0].Message.Content), nil
	case ProviderOllamaCloud:
		var result chatResponse
		if err := json.Unmarshal(respBody, &result); err != nil {
			return "", fmt.Errorf("decode chat response: %w", err)
		}
		return strings.TrimSpace(result.Message.Content), nil
	default:
		return "", fmt.Errorf("%w: %q", errUnknownProvider, c.provider)
	}
}

// ModelTag returns the model tag string for storage (e.g.
// "ollama:minimax-m3" or "agentgateway:agent-default").
func (c *Client) ModelTag() string {
	if c.openaiCompatible() {
		return c.provider + ":" + c.model
	}
	return "ollama:" + c.model
}

// SanitizeInline prepares a short untrusted string (such as a Sleeper display
// name, username, or headline) for single-line prompt interpolation by
// replacing control characters and newlines with spaces, dropping invisible
// characters, collapsing whitespace, and capping length to maxChars runes
// (when maxChars > 0).
func SanitizeInline(s string, maxChars int) string {
	var b strings.Builder
	written, pendingSpace := 0, false
	for _, r := range s {
		if isInvisible(r) {
			continue
		}
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			pendingSpace = written > 0
			continue
		}
		if pendingSpace {
			b.WriteByte(' ')
			written++
			pendingSpace = false
		}
		if maxChars > 0 && written >= maxChars {
			break
		}
		b.WriteRune(r)
		written++
	}
	return strings.TrimSpace(b.String())
}

// isInvisible reports whether r can carry text that a model reads and a person
// does not see: bidi controls, zero-width characters, and the tags and
// variation selectors of plane 14. The zero-width joiner and non-joiner are
// not included, because emoji and several scripts need them.
func isInvisible(r rune) bool {
	const zeroWidthNonJoiner, zeroWidthJoiner = '\u200c', '\u200d'
	if r == zeroWidthNonJoiner || r == zeroWidthJoiner {
		return false
	}
	return unicode.Is(unicode.Cf, r) || (r >= 0xE0000 && r <= 0xE0FFF)
}
