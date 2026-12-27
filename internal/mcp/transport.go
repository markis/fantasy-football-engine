package mcp

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/netip"
	"net/url"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"ff-engine/internal/googleauth"
)

// maxRequestBodyBytes caps the size of an accepted MCP JSON-RPC request so
// a huge POST can't balloon the daemon's heap before the JSON is even
// parsed.
const maxRequestBodyBytes = 1 << 20 // 1 MiB

// newEndpoint returns the handler for /mcp: the checks of a request, from the first to
// the last, and behind them the SDK.
func newEndpoint(server *sdk.Server, cfg *Config) http.Handler {
	return requirePost(
		checkOrigin(canonicalOrigins(cfg.AllowedOrigins),
			requireToken(cfg,
				requireJSON(
					requireSingleMessage(
						newProtocolHandler(server))))))
}

// requirePost refuses every other method. That includes the CORS preflight, whose answer
// has no Access-Control-Allow-Origin, so that no page on another origin gets to send JSON.
func requirePost(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// checkOrigin refuses pages whose origin is neither a loopback one nor among allowed.
// Browsers send the Origin with every POST, even with those that DNS rebinding makes look
// like requests to the same origin; http.CrossOriginProtection would accept these, as
// their Origin matches the Host. Other clients send none.
func checkOrigin(allowed []string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if origin := r.Header.Get("Origin"); origin != "" && !isAllowedOrigin(origin, allowed) {
			http.Error(w, "forbidden origin", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// TokenVerifier tells whether a Google access token is accepted. Any error but
// googleauth.ErrInvalidToken and googleauth.ErrForbidden means that it could not tell.
type TokenVerifier interface {
	Verify(ctx context.Context, token string) error
}

// requireToken refuses requests without the static token or an accepted Google token, if
// there is one of them to require.
func requireToken(cfg *Config, next http.Handler) http.Handler {
	static, google := strings.TrimSpace(cfg.AuthToken), cfg.Google
	if static == "" && google == nil {
		return next
	}
	challenge := `Bearer realm="mcp"`
	if google != nil {
		challenge = fmt.Sprintf(`Bearer resource_metadata="%s/.well-known/oauth-protected-resource/mcp", scope=%q`,
			cfg.PublicURL, strings.Join(googleScopes, " "))
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		err := googleauth.ErrInvalidToken
		if token, ok := bearerToken(r.Header.Get("Authorization")); ok {
			switch {
			case static != "" && subtle.ConstantTimeCompare([]byte(token), []byte(static)) == 1:
				err = nil
			case google != nil:
				err = google.Verify(r.Context(), token)
			}
		}
		switch {
		case err == nil:
			next.ServeHTTP(w, r)
		case errors.Is(err, googleauth.ErrInvalidToken):
			w.Header().Set("WWW-Authenticate", challenge)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
		case errors.Is(err, googleauth.ErrForbidden):
			http.Error(w, "forbidden", http.StatusForbidden)
		default:
			slog.Warn("cannot check a Google token", "err", err)
			http.Error(w, "authentication unavailable", http.StatusServiceUnavailable)
		}
	})
}

// requireJSON refuses the content types that a page may send without a CORS preflight,
// such as text/plain and those of forms, with every other one that is not JSON.
func requireJSON(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isJSONContentType(r.Header.Get("Content-Type")) {
			http.Error(w, "unsupported media type: expected application/json", http.StatusUnsupportedMediaType)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// requireSingleMessage reads the body and refuses one that is too large or a JSON-RPC
// batch. The SDK would carry out a batch, and on a public endpoint one request could then
// start any number of tools.
func requireSingleMessage(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
		accepted := *r
		accepted.Body = io.NopCloser(bytes.NewReader(body))
		next.ServeHTTP(w, &accepted)
	})
}

// newProtocolHandler returns the handler that speaks MCP over Streamable HTTP, for
// requests that passed the checks. It keeps no sessions and answers with plain JSON,
// except for subscriptions/listen, whose event stream ends at once.
func newProtocolHandler(server *sdk.Server) http.Handler {
	handler := sdk.NewStreamableHTTPHandler(
		func(*http.Request) *sdk.Server { return server },
		&sdk.StreamableHTTPOptions{
			Stateless:    true,
			JSONResponse: true,
			// It would refuse a reverse proxy on the same host. checkOrigin stops DNS
			// rebinding too.
			DisableLocalhostProtection: true,
		},
	)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r = r.Clone(context.WithValue(r.Context(), requestContextKey{}, r.Context()))
		// The SDK refuses clients that do not accept event streams, even for plain JSON.
		r.Header.Set("Accept", contentTypeJSON+", text/event-stream")
		handler.ServeHTTP(w, r)
	})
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

// bearerToken returns the token of an Authorization header with the Bearer scheme.
func bearerToken(header string) (string, bool) {
	scheme, token, ok := strings.Cut(header, " ")
	return token, ok && token != "" && strings.EqualFold(scheme, "Bearer")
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
