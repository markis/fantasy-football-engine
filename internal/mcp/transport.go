package mcp

import (
	"bytes"
	"cmp"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"log/slog"
	"mime"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"

	"ff-engine/internal/util"
)

// maxRequestBodyBytes caps the size of an accepted MCP JSON-RPC request so
// a huge POST can't balloon the daemon's heap before the JSON is even
// parsed.
const maxRequestBodyBytes = 1 << 20 // 1 MiB

const notificationPrefix = "notifications/"

// handleMCP handles MCP JSON-RPC requests over HTTP.
// This implements a simplified Streamable HTTP transport:
// - POST with JSON-RPC body → response (JSON or 202 Accepted for notifications).
func (s *Server) handleMCP(w http.ResponseWriter, r *http.Request) {
	if !s.validateMCPRequest(w, r) {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)

	var req struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Method  string          `json:"method"`
		Params  json.RawMessage `json:"params"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			http.Error(w, "request entity too large", http.StatusRequestEntityTooLarge)
			return
		}
		if _, ok := errors.AsType[*json.UnmarshalTypeError](err); ok {
			writeInvalidRequest(w)
			return
		}
		writeJSONRPCError(w, nil, -32700, "parse error")
		return
	}
	if req.Method == "" {
		writeInvalidRequest(w)
		return
	}
	if isNotification(req.ID, req.Method) {
		if !strings.HasPrefix(req.Method, notificationPrefix) {
			slog.Warn("ignored a JSON-RPC request without an id", "method", util.TruncateRunes(req.Method, 64))
		}
		w.WriteHeader(http.StatusAccepted)
		return
	}

	switch req.Method {
	case "initialize":
		writeJSONRPCResult(w, req.ID, map[string]any{
			"protocolVersion": "2025-03-26",
			"capabilities": map[string]any{
				toolsKey: map[string]any{},
			},
			"serverInfo": map[string]any{
				"name":    "fantasy-football-engine",
				"version": cmp.Or(s.version, "dev"),
			},
		})

	case "ping":
		writeJSONRPCResult(w, req.ID, map[string]any{})

	case "tools/list":
		s.handleToolsList(w, req.ID)

	case "tools/call":
		s.handleToolsCall(w, r, req.ID, req.Params)

	default:
		writeJSONRPCError(w, req.ID, -32601, "method not found: "+req.Method)
	}
}

// validateMCPRequest enforces Streamable HTTP transport security per the MCP
// 2025-03-26 specification:
//   - Only POST is accepted (405); CORS preflight OPTIONS receives 405 with no
//     Access-Control-Allow-Origin header.
//   - If an Origin header is present, it must be a loopback origin or in the
//     configured allowlist (403). Browsers always include Origin on POST
//     requests (both cross-origin and same-origin DNS-rebinding requests),
//     whereas non-browser CLI and Docker service-to-service clients omit it.
//   - If an auth token is configured, a matching Bearer token is required (401).
//   - Content-Type must parse as application/json (415), blocking CORS-simple
//     text/plain or form-encoded browser POST requests without preflight.
func (s *Server) validateMCPRequest(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return false
	}
	s.mu.RLock()
	authToken := s.authToken
	allowedOrigins := s.allowedOrigins
	s.mu.RUnlock()

	if origin := r.Header.Get("Origin"); origin != "" && !isAllowedOrigin(origin, allowedOrigins) {
		http.Error(w, "forbidden origin", http.StatusForbidden)
		return false
	}
	if authToken != "" && !hasValidBearerToken(r.Header.Get("Authorization"), authToken) {
		w.Header().Set("WWW-Authenticate", `Bearer realm="mcp"`)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return false
	}
	if !isJSONContentType(r.Header.Get("Content-Type")) {
		http.Error(w, "unsupported media type: expected application/json", http.StatusUnsupportedMediaType)
		return false
	}
	return true
}

// isJSONContentType returns true when the Content-Type header's media type is
// application/json (parameters such as charset=utf-8 are allowed).
func isJSONContentType(header string) bool {
	mediaType, _, err := mime.ParseMediaType(header)
	return err == nil && mediaType == contentTypeJSON
}

// canonicalOrigin rewrites a configured origin the way browsers send it in the
// Origin header: without a trailing slash or the scheme's default port. It
// returns false for anything but scheme://host[:port], such as "null" or a URL
// with a path.
func canonicalOrigin(entry string) (string, bool) {
	entry = strings.TrimSuffix(strings.TrimSpace(entry), "/")
	u, err := url.Parse(entry)
	if err != nil || u.Host == "" || !strings.EqualFold(entry, u.Scheme+"://"+u.Host) {
		return "", false
	}
	host := u.Host
	switch u.Scheme {
	case "https":
		host = strings.TrimSuffix(host, ":443")
	case "http":
		host = strings.TrimSuffix(host, ":80")
	}
	return u.Scheme + "://" + host, true
}

// isAllowedOrigin returns true when origin is a loopback origin or matches an
// explicitly configured allowed origin.
func isAllowedOrigin(origin string, extra []string) bool {
	if isLoopbackOrigin(origin) {
		return true
	}
	for _, allowed := range extra {
		if strings.EqualFold(origin, allowed) {
			return true
		}
	}
	return false
}

// isLoopbackOrigin reports whether origin is an http or https origin targeting
// a loopback host (localhost, 127.0.0.0/8, or ::1) with an optional port.
func isLoopbackOrigin(origin string) bool {
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return false
	}
	if u.Host == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if host == "localhost" {
		return true
	}
	addr, err := netip.ParseAddr(host)
	return err == nil && addr.IsLoopback()
}

// hasValidBearerToken validates an Authorization header carrying a Bearer
// token using constant-time comparison.
func hasValidBearerToken(authHeader, expected string) bool {
	scheme, token, ok := strings.Cut(authHeader, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || token == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(token), []byte(expected)) == 1
}

// isNotification reports whether a message must not be answered: it has no id.
// Some clients send notifications with a null id; those are not answered either.
func isNotification(id json.RawMessage, method string) bool {
	id = bytes.TrimSpace(id)
	return len(id) == 0 || (string(id) == "null" && strings.HasPrefix(method, notificationPrefix))
}

func (s *Server) handleToolsList(w http.ResponseWriter, id json.RawMessage) {
	s.mu.RLock()
	names := make([]string, 0, len(s.tools))
	for name := range s.tools {
		names = append(names, name)
	}
	slices.Sort(names)
	tools := make([]map[string]any, 0, len(names))
	for _, name := range names {
		tool := s.tools[name]
		entry := map[string]any{
			"name":        tool.Name,
			"description": tool.Description,
			"inputSchema": tool.InputSchema,
		}
		if len(tool.Annotations) > 0 {
			entry["annotations"] = tool.Annotations
		}
		tools = append(tools, entry)
	}
	s.mu.RUnlock()
	writeJSONRPCResult(w, id, map[string]any{toolsKey: tools})
}

func (s *Server) handleToolsCall(w http.ResponseWriter, r *http.Request, id, rawParams json.RawMessage) {
	var params struct {
		Name      string         `json:"name"`
		Arguments map[string]any `json:"arguments"`
	}
	if err := json.Unmarshal(rawParams, &params); err != nil {
		writeJSONRPCError(w, id, -32602, "invalid params")
		return
	}
	s.mu.RLock()
	tool, ok := s.tools[params.Name]
	s.mu.RUnlock()
	if !ok {
		writeJSONRPCError(w, id, -32602, "tool not found: "+params.Name)
		return
	}
	if missing := missingRequired(tool.InputSchema, params.Arguments); len(missing) > 0 {
		writeJSONRPCError(w, id, -32602, "missing required argument(s): "+strings.Join(missing, ", "))
		return
	}
	if invalid := invalidArgs(tool.InputSchema, params.Arguments); len(invalid) > 0 {
		writeJSONRPCError(w, id, -32602, "invalid argument(s): "+strings.Join(invalid, ", "))
		return
	}
	result, err := tool.Handler(r.Context(), params.Arguments)
	if err != nil {
		writeToolError(w, id, "Error: "+err.Error())
		return
	}
	// The result goes out as text, without a layout: the model gets it again on
	// every later turn.
	resultJSON, err := json.Marshal(result)
	if err != nil {
		slog.Warn("failed to marshal result", "err", err)
		writeToolError(w, id, "Error: failed to marshal result: "+err.Error())
		return
	}
	writeJSONRPCResult(w, id, map[string]any{
		contentKey: []map[string]any{
			{schemaType: textType, textType: string(resultJSON)},
		},
	})
}

func writeToolError(w http.ResponseWriter, id json.RawMessage, message string) {
	writeJSONRPCResult(w, id, map[string]any{
		contentKey: []map[string]any{
			{schemaType: textType, textType: message},
		},
		isErrorKey: true,
	})
}

func writeJSONRPCResult(w http.ResponseWriter, id json.RawMessage, result any) {
	w.Header().Set("Content-Type", contentTypeJSON)
	resp := map[string]any{
		"jsonrpc": jsonrpcVersion,
		"id":      id,
		"result":  result,
	}
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		slog.Warn("failed to encode JSON-RPC result", "err", err)
	}
}

// writeInvalidRequest refuses JSON that is not one JSON-RPC request or
// notification. The HTTP status has to say so too, because a client may take any
// 2xx for "accepted".
func writeInvalidRequest(w http.ResponseWriter) {
	w.Header().Set("Content-Type", contentTypeJSON)
	w.WriteHeader(http.StatusBadRequest)
	writeJSONRPCError(w, nil, -32600, "invalid request: expected a single JSON-RPC message with a method (batches are not supported)")
}

func writeJSONRPCError(w http.ResponseWriter, id json.RawMessage, code int, message string) {
	w.Header().Set("Content-Type", contentTypeJSON)
	if id == nil {
		id = json.RawMessage("null")
	}
	resp := map[string]any{
		"jsonrpc": jsonrpcVersion,
		"id":      id,
		"error": map[string]any{
			"code":    code,
			"message": message,
		},
	}
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		slog.Warn("failed to encode JSON-RPC error", "err", err)
	}
}
