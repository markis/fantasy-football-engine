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
	"os"
	"strings"
	"sync/atomic"
	"time"
)

const (
	defaultClientTimeout = 45 * time.Second
	maxMCPResponseBytes  = 16 << 20 // 16 MiB cap on MCP response reads
	localProbeTimeout    = 400 * time.Millisecond

	methodToolsList = "tools/list"
)

var (
	// ErrMCPHTTP indicates a non-2xx HTTP status from the MCP endpoint.
	ErrMCPHTTP = errors.New("mcp http status error")
	// ErrMCPRPC indicates a JSON-RPC protocol error response from the MCP server.
	ErrMCPRPC = errors.New("mcp json-rpc error")
	// ErrUnexpectedResult indicates a malformed MCP result payload.
	ErrUnexpectedResult = errors.New("unexpected mcp result format")
	// ErrInvalidEndpoint indicates an MCP endpoint that is not a valid URL.
	ErrInvalidEndpoint = errors.New("mcp endpoint is not a valid URL")
)

// Client speaks MCP JSON-RPC 2.0 over Streamable HTTP.
type Client struct {
	endpoint   string
	authToken  string
	httpClient *http.Client
	nextID     atomic.Int64
}

// InitializeResult captures the server capabilities and metadata from MCP initialize.
type InitializeResult struct {
	ProtocolVersion string `json:"protocolVersion"`
	ServerName      string `json:"serverName"`
	ServerVersion   string `json:"serverVersion"`
	LatencyMs       int64  `json:"latencyMs"`
}

type rpcRequest struct {
	Jsonrpc string `json:"jsonrpc"`
	ID      *int64 `json:"id,omitempty"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type rpcResponse struct {
	Result json.RawMessage `json:"result"`
	Error  *rpcError       `json:"error"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// NewClient constructs an MCP Streamable HTTP client for endpoint.
func NewClient(endpoint, authToken string, timeout time.Duration) *Client {
	if timeout <= 0 {
		timeout = defaultClientTimeout
	}
	return &Client{
		endpoint:  strings.TrimSpace(endpoint),
		authToken: strings.TrimSpace(authToken),
		httpClient: &http.Client{
			Timeout: timeout,
		},
	}
}

// Endpoint returns the configured MCP Streamable HTTP URL for display: without credentials and query values.
func (c *Client) Endpoint() string {
	parsed, err := url.Parse(c.endpoint)
	if err != nil || parsed.Host == "" {
		return "(invalid URL)"
	}
	if parsed.User != nil {
		parsed.User = url.User("REDACTED")
	}
	if parsed.RawQuery != "" {
		parsed.RawQuery = "REDACTED"
	}
	parsed.Fragment = ""
	return parsed.String()
}

// withoutURL takes off the request URL that net/http puts into its errors, because it can hold credentials.
func withoutURL(err error) error {
	if urlErr, ok := errors.AsType[*url.Error](err); ok {
		return urlErr.Err
	}
	return err
}

// ResolveEndpoint selects an MCP endpoint from explicit flag, MCP_ENDPOINT env var,
// verified fantasy-football-engine local dev servers (:3102 or :3100), or the default remote endpoint.
func ResolveEndpoint(ctx context.Context, explicit string) string {
	return resolveEndpointWithCandidates(ctx, explicit, []string{
		"http://127.0.0.1:3102/mcp",
		"http://127.0.0.1:3100/mcp",
	})
}

func resolveEndpointWithCandidates(ctx context.Context, explicit string, localCandidates []string) string {
	if s := strings.TrimSpace(explicit); s != "" {
		return s
	}
	if s := strings.TrimSpace(os.Getenv("MCP_ENDPOINT")); s != "" {
		return s
	}
	probeClient := &http.Client{Timeout: localProbeTimeout}
	for _, candidate := range localCandidates {
		if ProbeFantasyFootballHealth(ctx, probeClient, candidate) {
			return candidate
		}
	}
	return DefaultRemoteEndpoint
}

// ResolveAuthToken reads the optional MCP bearer token from explicit flag or environment.
func ResolveAuthToken(explicit string) string {
	if s := strings.TrimSpace(explicit); s != "" {
		return s
	}
	if s := strings.TrimSpace(os.Getenv("MCP_AUTH_TOKEN")); s != "" {
		return s
	}
	return strings.TrimSpace(os.Getenv("FF_MCP_AUTH_TOKEN"))
}

// ProbeFantasyFootballHealth verifies that mcpURL's sibling /health endpoint answers 200 OK
// and explicitly identifies its service as "fantasy-football-engine".
func ProbeFantasyFootballHealth(ctx context.Context, client *http.Client, mcpURL string) bool {
	healthURL := strings.TrimSuffix(mcpURL, "/mcp") + "/health"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, healthURL, http.NoBody)
	if err != nil {
		return false
	}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if err != nil {
		return false
	}
	var payload struct {
		Service string `json:"service"`
	}
	if json.Unmarshal(body, &payload) != nil {
		return false
	}
	return payload.Service == expectedServiceName
}

// Initialize performs the MCP initialize handshake and sends notifications/initialized.
func (c *Client) Initialize(ctx context.Context) (*InitializeResult, error) {
	params := map[string]any{
		"protocolVersion": "2025-03-26",
		"capabilities":    map[string]any{},
		"clientInfo": map[string]any{
			keyName:   "ff-engine-mcp-eval",
			"version": "1.0.0",
		},
	}
	raw, _, latencyMs, err := c.callRPC(ctx, "initialize", params)
	if err != nil {
		return nil, err
	}
	var parsed struct {
		ProtocolVersion string `json:"protocolVersion"`
		ServerInfo      struct {
			Name    string `json:"name"`
			Version string `json:"version"`
		} `json:"serverInfo"`
	}
	if unmarshalErr := json.Unmarshal(raw, &parsed); unmarshalErr != nil {
		return nil, fmt.Errorf("decode initialize result: %w", unmarshalErr)
	}
	c.notifyBestEffort(ctx, "notifications/initialized")
	return &InitializeResult{
		ProtocolVersion: parsed.ProtocolVersion,
		ServerName:      parsed.ServerInfo.Name,
		ServerVersion:   parsed.ServerInfo.Version,
		LatencyMs:       latencyMs,
	}, nil
}

// ListTools fetches all exposed tool schemas from tools/list.
func (c *Client) ListTools(ctx context.Context) ([]ToolDef, int, int64, error) {
	raw, payloadBytes, latencyMs, err := c.callRPC(ctx, methodToolsList, map[string]any{})
	if err != nil {
		return nil, payloadBytes, latencyMs, err
	}
	var parsed struct {
		Tools []ToolDef `json:"tools"`
	}
	if unmarshalErr := json.Unmarshal(raw, &parsed); unmarshalErr != nil {
		return nil, payloadBytes, latencyMs, fmt.Errorf("decode tools/list result: %w", unmarshalErr)
	}
	return parsed.Tools, payloadBytes, latencyMs, nil
}

// CallTool invokes tools/call for toolName with args and captures full-body latency, payload size, and output.
func (c *Client) CallTool(ctx context.Context, toolName string, args map[string]any) (*CallMetrics, error) {
	if args == nil {
		args = map[string]any{}
	}
	params := map[string]any{
		keyName:     toolName,
		"arguments": args,
	}
	raw, payloadBytes, latencyMs, err := c.callRPC(ctx, "tools/call", params)
	metrics := &CallMetrics{
		Tool:         toolName,
		Args:         args,
		LatencyMs:    latencyMs,
		PayloadBytes: payloadBytes,
	}
	if err != nil {
		if errors.Is(err, ErrMCPRPC) {
			metrics.IsError = true
			metrics.IsRPCError = true
			metrics.ErrorText = err.Error()
			return metrics, nil
		}
		return metrics, err
	}

	var parsed struct {
		IsError bool `json:"isError"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if unmarshalErr := json.Unmarshal(raw, &parsed); unmarshalErr != nil {
		return metrics, fmt.Errorf("%w: decode tools/call content: %w", ErrUnexpectedResult, unmarshalErr)
	}

	var texts []string
	textBytes := 0
	for _, block := range parsed.Content {
		if block.Type == "text" {
			texts = append(texts, block.Text)
			textBytes += len(block.Text)
		}
	}
	if textBytes > 0 {
		metrics.PayloadBytes = textBytes
	}
	joined := strings.Join(texts, "\n")
	metrics.IsError = parsed.IsError
	if parsed.IsError {
		metrics.ErrorText = joined
	} else {
		metrics.Output = joined
	}
	return metrics, nil
}

func (c *Client) notifyBestEffort(ctx context.Context, method string) {
	payload, err := json.Marshal(rpcRequest{
		Jsonrpc: "2.0",
		Method:  method,
	})
	if err != nil {
		return
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(payload))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	if c.authToken != "" {
		req.Header.Set("Authorization", "Bearer "+c.authToken)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	if _, copyErr := io.Copy(io.Discard, io.LimitReader(resp.Body, 4096)); copyErr != nil {
		return
	}
}

func (c *Client) callRPC(ctx context.Context, method string, params any) (json.RawMessage, int, int64, error) {
	id := c.nextID.Add(1)
	payload, err := json.Marshal(rpcRequest{
		Jsonrpc: "2.0",
		ID:      &id,
		Method:  method,
		Params:  params,
	})
	if err != nil {
		return nil, 0, 0, fmt.Errorf("marshal rpc %s: %w", method, err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(payload))
	if err != nil {
		// The parse error quotes the URL, which can hold credentials.
		return nil, 0, 0, fmt.Errorf("build rpc request %s: %w", method, ErrInvalidEndpoint)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if c.authToken != "" {
		req.Header.Set("Authorization", "Bearer "+c.authToken)
	}

	start := time.Now()
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, 0, time.Since(start).Milliseconds(), fmt.Errorf("post %s to %s: %w", method, c.Endpoint(), withoutURL(err))
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxMCPResponseBytes))
	latencyMs := time.Since(start).Milliseconds()
	if err != nil {
		return nil, 0, latencyMs, fmt.Errorf("read %s response: %w", method, err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, len(body), latencyMs, fmt.Errorf("%w: HTTP %d: %s",
			ErrMCPHTTP, resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var rpcResp rpcResponse
	if unmarshalErr := json.Unmarshal(body, &rpcResp); unmarshalErr != nil {
		return nil, len(body), latencyMs, fmt.Errorf("decode json-rpc envelope for %s: %w", method, unmarshalErr)
	}
	if rpcResp.Error != nil {
		return nil, len(body), latencyMs, fmt.Errorf("%w (%d): %s",
			ErrMCPRPC, rpcResp.Error.Code, rpcResp.Error.Message)
	}
	return rpcResp.Result, len(body), latencyMs, nil
}
