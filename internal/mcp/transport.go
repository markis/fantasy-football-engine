package mcp

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/netip"
	"net/url"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// maxRequestBodyBytes caps the size of an accepted MCP JSON-RPC request so
// a huge POST can't balloon the daemon's heap before the JSON is even
// parsed.
const maxRequestBodyBytes = 1 << 20 // 1 MiB

// newProtocolHandler returns the handler that speaks MCP over Streamable HTTP, for
// requests that handleMCP has accepted. It keeps no sessions and answers with plain
// JSON, except for subscriptions/listen, whose event stream ends at once.
func newProtocolHandler(server *sdk.Server) http.Handler {
	return sdk.NewStreamableHTTPHandler(
		func(*http.Request) *sdk.Server { return server },
		&sdk.StreamableHTTPOptions{
			Stateless:    true,
			JSONResponse: true,
			// It would refuse a reverse proxy on the same host. validateMCPRequest
			// checks the Origin, which stops DNS rebinding too.
			DisableLocalhostProtection: true,
		},
	)
}

// handleMCP guards the MCP endpoint and passes the requests that it accepts to the
// SDK. It refuses JSON-RPC batches: the SDK would carry them out, and on a public
// endpoint one request could then start any number of tools.
func (s *Server) handleMCP(w http.ResponseWriter, r *http.Request) {
	if !s.validateMCPRequest(w, r) {
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestBodyBytes))
	if err != nil {
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			http.Error(w, "request entity too large", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "cannot read the request body", http.StatusBadRequest)
		return
	}
	if bytes.HasPrefix(bytes.TrimSpace(body), []byte("[")) {
		writeBatchRefusal(w)
		return
	}

	accepted := r.Clone(context.WithValue(r.Context(), requestContextKey{}, r.Context()))
	accepted.Body = io.NopCloser(bytes.NewReader(body))
	// The SDK refuses clients that do not accept event streams, even for plain JSON.
	accepted.Header.Set("Accept", contentTypeJSON+", text/event-stream")
	s.protocolHandler.ServeHTTP(w, accepted)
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
	if origin := r.Header.Get("Origin"); origin != "" && !isAllowedOrigin(origin, s.cfg.AllowedOrigins) {
		http.Error(w, "forbidden origin", http.StatusForbidden)
		return false
	}
	if s.cfg.AuthToken != "" && !hasValidBearerToken(r.Header.Get("Authorization"), s.cfg.AuthToken) {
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

// canonicalOrigins returns the configured origins the way browsers send them, without
// the entries that are not origins.
func canonicalOrigins(entries []string) []string {
	origins := make([]string, 0, len(entries))
	for _, entry := range entries {
		origin, ok := canonicalOrigin(entry)
		if !ok {
			slog.Warn("ignoring MCP allowed origin, want scheme://host[:port]", "origin", entry)
			continue
		}
		origins = append(origins, origin)
	}
	return origins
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

// writeBatchRefusal answers a JSON-RPC batch. The HTTP status has to say so too,
// because a client may take any 2xx for "accepted".
func writeBatchRefusal(w http.ResponseWriter) {
	w.Header().Set("Content-Type", contentTypeJSON)
	w.WriteHeader(http.StatusBadRequest)
	if err := json.NewEncoder(w).Encode(map[string]any{
		"jsonrpc": jsonrpcVersion,
		"id":      nil,
		"error": map[string]any{
			"code":    jsonrpc.CodeInvalidRequest,
			"message": "invalid request: expected a single JSON-RPC message (batches are not supported)",
		},
	}); err != nil {
		slog.Warn("failed to encode JSON-RPC error", "err", err)
	}
}
