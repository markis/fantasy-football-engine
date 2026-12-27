package mcp

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"

	"ff-engine/internal/health"
	"ff-engine/internal/query"
)

// Config has the settings of a Server. The zero value serves everybody, but leaves
// out the tools that need a Sleeper token.
type Config struct {
	// Release and Commit tell which build is running. Clients see them as the version
	// of the server: "v1.10.0+0123abc", only one of them if the other is empty, or
	// "dev" without both.
	Release, Commit string

	// DefaultUserID is the Sleeper user whose teams a call is about when it names none.
	DefaultUserID string

	// HasSleeperToken tells whether the query service has the token of a Sleeper
	// account. Without one, the tools that need it are left out.
	HasSleeperToken bool

	// ReadOnly leaves out every tool that is not annotated as read-only.
	ReadOnly bool

	// AuthToken is the Bearer token that requests to /mcp have to carry, if any.
	AuthToken string

	// AllowedOrigins are the origins that /mcp accepts besides loopback ones. An entry
	// that is not an origin is skipped with a warning. CORS preflight is refused for
	// every origin, so a page on another origin than /mcp needs more than an entry
	// here: a proxy that serves both on one origin, or that answers the preflight.
	AllowedOrigins []string

	// HealthChecker answers GET /readyz. Without one, it answers like the liveness
	// endpoints, which look at no dependency.
	HealthChecker *health.Checker
}

func (c *Config) version() string {
	return cmp.Or(strings.Trim(c.Release+"+"+c.Commit, "+"), "dev")
}

// Server is the MCP server that exposes tools over Streamable HTTP. It keeps the
// tools and guards the endpoint; the MCP Go SDK speaks the protocol.
type Server struct {
	cfg        Config // with the token and the origins in the form that requests have them
	query      *query.Service
	addr       string
	tools      map[string]Tool
	protocol   *sdk.Server
	srvMu      sync.Mutex
	httpServer *http.Server
	stopped    bool

	protocolHandler http.Handler // see newProtocolHandler

	// baseContext gives every request its parent context, and cancelRequests
	// cancels it.
	baseContext    func(net.Listener) context.Context
	cancelRequests context.CancelFunc
}

// Tool is an MCP tool definition.
type Tool struct {
	Name        string
	Description string
	InputSchema map[string]any
	Annotations map[string]any
	NeedsToken  bool // whether the tool only works with the token of a Sleeper account
	Handler     func(ctx context.Context, args map[string]any) (any, error)
}

// readOnly reports whether the tool is annotated as read-only. One that does not
// say is taken to change something.
func (t *Tool) readOnly() bool {
	readOnly, ok := t.Annotations[readOnlyHint].(bool)
	return ok && readOnly
}

// New creates an MCP server with the tools that cfg allows, which stay the same from
// then on. It panics if the SDK refuses one of them, such as for its schema.
func New(addr string, queryService *query.Service, cfg *Config) *Server {
	baseCtx, cancelRequests := context.WithCancel(context.Background())
	s := &Server{
		cfg:            *cfg,
		query:          queryService,
		addr:           addr,
		tools:          make(map[string]Tool),
		protocol:       newProtocolServer(cfg.version()),
		baseContext:    func(net.Listener) context.Context { return baseCtx },
		cancelRequests: cancelRequests,
	}
	s.cfg.AuthToken = strings.TrimSpace(cfg.AuthToken)
	s.cfg.AllowedOrigins = canonicalOrigins(cfg.AllowedOrigins)
	s.protocolHandler = newProtocolHandler(s.protocol)
	s.registerTools()
	return s
}

// registerTools registers all MCP tools.
func (s *Server) registerTools() {
	s.registerNewsTools()
	s.registerPlayerTools()
	s.registerTeamTools()
	s.registerStudyTool()
	s.registerLeagueTools()
	s.registerLeaguemateTools()
	s.registerSleeperGraphQLTools()
}

// registerTool adds a tool, unless the config leaves it out. Clients can then neither
// see nor call it.
func (s *Server) registerTool(tool Tool) {
	if s.cfg.ReadOnly && !tool.readOnly() || tool.NeedsToken && !s.cfg.HasSleeperToken {
		return
	}
	s.tools[tool.Name] = tool
	s.protocol.AddTool(&sdk.Tool{
		Name:        tool.Name,
		Description: tool.Description,
		InputSchema: tool.InputSchema,
		Annotations: tool.sdkAnnotations(),
	}, tool.call)
}

func (s *Server) newHTTPServer() *http.Server {
	mux := http.NewServeMux()
	mux.HandleFunc("/", s.handleHTTP)
	mux.HandleFunc("/health", s.handleHTTP)
	mux.HandleFunc("/healthz", s.handleHTTP)
	mux.HandleFunc("/readyz", s.handleReady)
	mux.HandleFunc("/mcp", s.handleMCP)

	handler := otelhttp.NewHandler(mux, "mcp",
		otelhttp.WithFilter(func(r *http.Request) bool {
			path := r.URL.Path
			return path != "/readyz" && path != "/health" && path != "/healthz" && path != "/"
		}),
	)

	return &http.Server{
		Addr:              s.addr,
		Handler:           handler,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      120 * time.Second,
		IdleTimeout:       30 * time.Second,
		ReadHeaderTimeout: 2 * time.Second,
		BaseContext:       s.baseContext,
	}
}

// serverLocked returns the one HTTP server behind every Start and Serve call,
// so that Shutdown reaches all of their listeners. Callers must hold s.srvMu.
func (s *Server) serverLocked() *http.Server {
	if s.httpServer == nil {
		s.httpServer = s.newHTTPServer()
	}
	return s.httpServer
}

// Start binds the configured address and serves MCP HTTP requests until
// Shutdown is called or a listener/serve error occurs. Normal shutdown via
// Shutdown returns nil.
func (s *Server) Start() error {
	s.srvMu.Lock()
	if s.stopped {
		s.srvMu.Unlock()
		return nil
	}
	server := s.serverLocked()
	s.srvMu.Unlock()

	slog.Info("MCP server starting", "addr", s.addr)
	if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("mcp server: %w", err)
	}
	return nil
}

// Serve serves MCP HTTP requests on an existing listener until Shutdown is
// called or an error occurs. Normal shutdown via Shutdown returns nil.
func (s *Server) Serve(ln net.Listener) error {
	s.srvMu.Lock()
	if s.stopped {
		s.srvMu.Unlock()
		if closeErr := ln.Close(); closeErr != nil {
			slog.Warn("close MCP listener", "err", closeErr)
		}
		return nil
	}
	server := s.serverLocked()
	s.srvMu.Unlock()

	slog.Info("MCP server starting", "addr", ln.Addr().String())
	if err := server.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("mcp server: %w", err)
	}
	return nil
}

// Shutdown gracefully shuts down the MCP HTTP server, waiting for in-flight
// requests to finish until ctx expires. Requests that are still running then
// are canceled and their connections closed: http.Server.Shutdown leaves them
// alone, and they would keep the database connections that the caller's
// pool.Close waits for.
func (s *Server) Shutdown(ctx context.Context) error {
	// Deferred, so that it follows srv.Close below: a query that is canceled
	// halfway can pass for an empty result, and no client should receive that.
	defer s.cancelRequests()

	s.srvMu.Lock()
	s.stopped = true
	srv := s.httpServer
	s.srvMu.Unlock()
	if srv == nil {
		return nil
	}
	if err := srv.Shutdown(ctx); err != nil {
		return fmt.Errorf("mcp server shutdown: %w", errors.Join(err, srv.Close()))
	}
	return nil
}

// handleHTTP is the liveness endpoint (GET /, /health, /healthz). It proves
// the process is up and the HTTP server is serving; it performs no dependency
// checks. Use /readyz for dependency-gated readiness.
func (s *Server) handleHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/" || r.URL.Path == "/health" || r.URL.Path == "/healthz" {
		w.Header().Set("Content-Type", contentTypeJSON)
		if err := json.NewEncoder(w).Encode(map[string]any{
			toolStatus:  statusOK,
			toolService: serverName,
			toolsKey:    len(s.tools),
		}); err != nil {
			slog.Warn("encode health response", "err", err)
		}
		return
	}
	http.NotFound(w, r)
}

// handleReady is the readiness endpoint (GET /readyz). It delegates to the
// health Checker, which pings the daemon's own Postgres pool. When no checker
// is wired it falls back to the liveness response so the endpoint never 5xxs
// purely due to misconfiguration.
func (s *Server) handleReady(w http.ResponseWriter, r *http.Request) {
	if s.cfg.HealthChecker == nil {
		s.handleHTTP(w, r)
		return
	}
	s.cfg.HealthChecker.Handler(func() int { return len(s.tools) }).ServeHTTP(w, r)
}
