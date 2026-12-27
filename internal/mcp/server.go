package mcp

import (
	"cmp"
	"net/http"
	"strings"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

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

	// AuthToken is a Bearer token that /mcp accepts. Without it and Google, /mcp accepts
	// every request.
	AuthToken string

	// Google checks the Bearer tokens that are not AuthToken. Nil turns Google sign-in off.
	Google TokenVerifier

	// PublicURL is the origin at which clients reach the server. Google sign-in needs it.
	PublicURL string

	// AllowedOrigins are the origins that /mcp accepts besides loopback ones. An entry
	// that is not an origin is skipped with a warning. CORS preflight is refused for
	// every origin, so a page on another origin than /mcp needs more than an entry
	// here: a proxy that serves both on one origin, or that answers the preflight.
	AllowedOrigins []string
}

func (c *Config) version() string {
	return cmp.Or(strings.Trim(c.Release+"+"+c.Commit, "+"), "dev")
}

// Server answers the requests to /mcp. It keeps the tools and guards the endpoint; the
// MCP Go SDK speaks the protocol.
type Server struct {
	cfg       Config
	query     *query.Service
	toolCount int
	protocol  *sdk.Server
	endpoint  http.Handler // see newEndpoint
}

// New creates an MCP server with the tools that cfg allows, which stay the same from
// then on. It panics if the SDK refuses one of them, such as for its schema.
func New(queryService *query.Service, cfg *Config) *Server {
	protocol := newProtocolServer(cfg.version())
	s := &Server{cfg: *cfg, query: queryService, protocol: protocol, endpoint: newEndpoint(protocol, cfg)}
	s.registerTools()
	return s
}

// ServeHTTP answers a request to /mcp.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.endpoint.ServeHTTP(w, r)
}

// ToolCount returns the number of tools that clients see.
func (s *Server) ToolCount() int {
	return s.toolCount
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
