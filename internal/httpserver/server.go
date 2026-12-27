// Package httpserver serves the MCP endpoint and the health endpoints of the daemon.
package httpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"

	"ff-engine/internal/health"
)

// Server is the HTTP server of the daemon.
type Server struct {
	http           *http.Server
	cancelRequests context.CancelFunc // cancels the context of every request
}

// New returns a server for addr. mcp answers /mcp and has toolCount tools, which the
// health endpoints report. discovery tells clients where to sign in; it may be nil.
// checker answers /readyz. Without one, /readyz answers like the liveness endpoints,
// which look at no dependency.
func New(addr string, mcp, discovery http.Handler, toolCount int, checker *health.Checker) *Server {
	requests, cancelRequests := context.WithCancel(context.Background())
	return &Server{
		http: &http.Server{
			Addr:              addr,
			Handler:           newHandler(mcp, discovery, toolCount, checker),
			ReadTimeout:       10 * time.Second,
			WriteTimeout:      120 * time.Second,
			IdleTimeout:       30 * time.Second,
			ReadHeaderTimeout: 2 * time.Second,
			// net/http calls this once it serves the listener, so never after Shutdown.
			BaseContext: func(ln net.Listener) context.Context {
				slog.Info("MCP server starting", "addr", ln.Addr().String())
				return requests
			},
		},
		cancelRequests: cancelRequests,
	}
}

func newHandler(mcp, discovery http.Handler, toolCount int, checker *health.Checker) http.Handler {
	// The liveness endpoints prove that the process is up and serving.
	live := func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(map[string]any{
			"status":  "ok",
			"service": "fantasy-football-engine",
			"tools":   toolCount,
		}); err != nil {
			slog.Warn("encode health response", "err", err)
		}
	}
	ready := http.HandlerFunc(live)
	if checker != nil {
		ready = checker.Handler(func() int { return toolCount })
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/{$}", live)
	mux.HandleFunc("/health", live)
	mux.HandleFunc("/healthz", live)
	mux.HandleFunc("/readyz", ready)
	mux.Handle("/mcp", mcp)
	if discovery != nil {
		// Clients try the path with that of the endpoint first, then the bare one.
		mux.Handle("GET /.well-known/oauth-protected-resource/mcp", discovery)
		mux.Handle("GET /.well-known/oauth-protected-resource", discovery)
	}

	return otelhttp.NewHandler(mux, "mcp",
		otelhttp.WithFilter(func(r *http.Request) bool {
			path := r.URL.Path
			return path != "/readyz" && path != "/health" && path != "/healthz" && path != "/"
		}),
	)
}

// Start serves requests on the address of the server until Shutdown is called or an
// error occurs. After Shutdown, it returns nil.
func (s *Server) Start() error {
	return serveError(s.http.ListenAndServe())
}

// Serve is Start for a listener that is open already.
func (s *Server) Serve(ln net.Listener) error {
	return serveError(s.http.Serve(ln))
}

func serveError(err error) error {
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return fmt.Errorf("mcp server: %w", err)
}

// Shutdown stops the server and waits for in-flight requests to finish until ctx
// expires. Requests that are still running then are canceled and their connections
// closed: http.Server.Shutdown leaves them alone, and they would keep the database
// connections that the caller's pool.Close waits for.
func (s *Server) Shutdown(ctx context.Context) error {
	// Deferred, so that it follows Close below: a query that is canceled halfway can
	// pass for an empty result, and no client should receive that.
	defer s.cancelRequests()

	if err := s.http.Shutdown(ctx); err != nil {
		return fmt.Errorf("mcp server shutdown: %w", errors.Join(err, s.http.Close()))
	}
	return nil
}
