package config

import (
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/creasty/defaults"
	"gopkg.in/yaml.v3"

	"ff-engine/internal/models"
)

var (
	errEmptySecretName = errors.New("empty secret name")
	errEmptySecret     = errors.New("secret file is empty")
	errSecretEscape    = errors.New("secret name escapes secrets directory")
	errInvalidUserID   = errors.New("invalid user id")
	errInvalidLeague   = errors.New("invalid league")
	errBlankAuthToken  = errors.New("server.mcpAuthToken or FF_MCP_AUTH_TOKEN is set but resolves to a blank token")
	errGoogleAuth      = errors.New("invalid Google sign-in: server.publicUrl (https://host[:port]), server.googleAuth.clientId and " +
		"server.googleAuth.allowedDomain are needed together, each as plain text or as one ${VAR} that is not blank")
)

// defaultSecretsDir is where Docker (and most runtimes) mount secrets.
const defaultSecretsDir = "/run/secrets"

// defaultSampleRate traces everything.
const defaultSampleRate = 1.0

var (
	// bracedReference matches a ${VAR} reference.
	bracedReference = regexp.MustCompile(`\$\{[A-Za-z_][A-Za-z0-9_]*\}`)
	// envReference matches a text that is one $VAR or ${VAR} reference and nothing else.
	envReference = regexp.MustCompile(`^\$(?:[A-Za-z_][A-Za-z0-9_]*|\{[A-Za-z_][A-Za-z0-9_]*\})$`)
)

// Config is the top-level daemon configuration loaded from YAML.
type Config struct {
	Server      ServerConfig       `yaml:"server"`
	Database    DatabaseConfig     `yaml:"database"`
	Embeddings  EmbeddingsConfig   `yaml:"embeddings"`
	LLM         LLMConfig          `yaml:"llm"`
	Sleeper     SleeperConfig      `yaml:"sleeper"`
	Sources     []SourceConfig     `yaml:"sources"`
	Evergreen   []EvergreenPattern `yaml:"evergreen"`
	FantasyPros FantasyProsConfig  `yaml:"fantasyPros"`
	Telemetry   TelemetryConfig    `yaml:"telemetry"`
	Scheduler   SchedulerConfig    `yaml:"scheduler"`
}

type ServerConfig struct {
	MCPAddr           string   `default:":3100"          yaml:"mcpAddr"`
	MCPAuthToken      string   `yaml:"mcpAuthToken"`
	MCPAllowedOrigins []string `yaml:"mcpAllowedOrigins"`
	// MCPReadOnly hides the tools that change something: sleeper_create_transaction, and those
	// that file or cancel a waiver claim or a trade offer.
	MCPReadOnly bool `yaml:"mcpReadOnly"`
	// PublicURL is the origin at which clients reach the server. Google sign-in needs it.
	PublicURL  string           `yaml:"publicUrl"`
	GoogleAuth GoogleAuthConfig `yaml:"googleAuth"`
}

// GoogleAuthConfig says which Google accounts may use /mcp, and with which OAuth client.
type GoogleAuthConfig struct {
	ClientID      string `yaml:"clientId"`
	AllowedDomain string `yaml:"allowedDomain"`
}

// Enabled reports whether /mcp accepts Google accounts.
func (c GoogleAuthConfig) Enabled() bool {
	return c.ClientID != ""
}

type DatabaseConfig struct {
	DSN string `yaml:"dsn"`
}

type EmbeddingsConfig struct {
	URL            string `default:"http://llama-server:8080" yaml:"url"`
	Model          string `default:"nomic-embed-text-v1.5"    yaml:"model"`
	BatchSize      int    `default:"32"                       yaml:"batchSize"`
	MaxConcurrency int    `default:"8"                        yaml:"maxConcurrency"`
}

type LLMConfig struct {
	// Provider selects the chat endpoint: "agentgateway" (default) and the
	// generic "openai" both use the OpenAI chat-completions protocol at
	// {url}/v1/chat/completions, with Model as the gateway's model alias.
	Provider       string `default:"agentgateway"                                       yaml:"provider"`
	URL            string `default:"http://agentgateway.agentgateway.svc.cluster.local" yaml:"url"`
	Model          string `default:"agent-default"                                      yaml:"model"`
	APIKey         string `yaml:"apiKey"`
	APIKeySecret   string `default:"llm-api-key"                                        yaml:"apiKeySecret"`
	TimeoutSecs    int    `default:"300"                                                yaml:"timeoutSecs"`
	MaxConcurrency int    `default:"4"                                                  yaml:"maxConcurrency"`
}

type SleeperConfig struct {
	BaseURL         string `default:"https://api.sleeper.app/v1" yaml:"baseUrl"`
	RateLimitPerMin int    `default:"1000"                       yaml:"rateLimitPerMin"`

	// UserID is the Sleeper account this daemon works for (from sleeper.userId
	// or env SLEEPER_USER_ID), and Leagues are that account's leagues whose
	// format matters, see LeagueFormats.
	UserID  string         `yaml:"userId"`
	Leagues []LeagueConfig `yaml:"leagues"`

	// GraphqlURL is the GraphQL endpoint behind the Sleeper apps. It serves
	// player stats and scores without a token.
	GraphqlURL string `default:"https://api.sleeper.app/graphql" yaml:"graphqlUrl"`

	// Token is the account's session token for the GraphQL API, read from
	// the secret file named by TokenSecret. Without one the account-scoped
	// tools (my leagues, transactions, roster moves, trade offers) are unavailable.
	Token       string `yaml:"token"`
	TokenSecret string `default:"sleeper-token" yaml:"tokenSecret"`
}

// LeagueConfig describes the format of one of the owner's Sleeper leagues.
type LeagueConfig struct {
	ID     string `yaml:"id"`
	Name   string `yaml:"name"`
	NumQbs int    `yaml:"numQbs"` // 2 for superflex, for values that do not come from the market
	Market *int   `yaml:"market"` // FantasyCalc market; without one, Dynasty Daddy values apply
	Type   string `yaml:"type"`   // "dynasty" (default) or "redraft", which gets no team assessment
}

// LeagueFormats returns the formats of the configured leagues by league id.
func (c *SleeperConfig) LeagueFormats() map[string]models.LeagueFormat {
	formats := make(map[string]models.LeagueFormat, len(c.Leagues))
	for i := range c.Leagues {
		lg := &c.Leagues[i]
		formats[lg.ID] = models.LeagueFormat{Name: lg.Name, NumQbs: lg.NumQbs, Market: lg.Market, Type: lg.Type}
	}
	return formats
}

// resolveOwner resolves sleeper.userId from the config value (expanding a $VAR
// or ${VAR} reference) or env SLEEPER_USER_ID when blank, then validates the
// owner and leagues.
func (c *SleeperConfig) resolveOwner() error {
	uid := c.UserID
	// Expanding any other text with a "$" in it could leave the id of another
	// account. As it is, validateOwner refuses it.
	if envReference.MatchString(uid) {
		uid = strings.TrimSpace(expandEnv(uid))
	}
	if uid == "" {
		uid = strings.TrimSpace(os.Getenv("SLEEPER_USER_ID"))
	}
	if uid == "" && c.UserID != "" {
		return fmt.Errorf("sleeper.userId: %w: %q resolves to blank (set sleeper.userId or SLEEPER_USER_ID)", errInvalidUserID, c.UserID)
	}
	c.UserID = uid
	return c.validateOwner()
}

// validateOwner refuses a user id that is blank or cannot be one, such as a
// username. The daemon would follow the wrong account, or none, without a sign.
func (c *SleeperConfig) validateOwner() error {
	if c.UserID == "" {
		return fmt.Errorf("sleeper.userId: %w: required (set sleeper.userId or SLEEPER_USER_ID)", errInvalidUserID)
	}
	if !isSleeperID(c.UserID) {
		return fmt.Errorf("sleeper.userId: %w: %q is not a number", errInvalidUserID, c.UserID)
	}
	return c.validateLeagues()
}

// isSleeperID reports whether s is a number, as the ids of Sleeper's users and
// leagues are.
func isSleeperID(s string) bool {
	return s != "" && strings.Trim(s, "0123456789") == ""
}

// validateLeagues refuses a league that would silently get no trade values, or
// those of another entry.
func (c *SleeperConfig) validateLeagues() error {
	for i := range c.Leagues {
		lg := &c.Leagues[i]
		if lg.ID == "" {
			return fmt.Errorf("sleeper.leagues[%d]: %w: no id", i, errInvalidLeague)
		}
		if !isSleeperID(lg.ID) {
			return fmt.Errorf("sleeper.leagues[%d]: %w: id %q is not a number", i, errInvalidLeague, lg.ID)
		}
		if first := slices.IndexFunc(c.Leagues[:i], func(prev LeagueConfig) bool { return prev.ID == lg.ID }); first >= 0 {
			return fmt.Errorf("sleeper.leagues[%d]: %w: same id as sleeper.leagues[%d]", i, errInvalidLeague, first)
		}
		if lg.Market != nil {
			market := slices.IndexFunc(models.FormatCombos, func(f models.FormatCombo) bool { return f.Market == *lg.Market })
			if market < 0 {
				return fmt.Errorf("sleeper.leagues[%d]: %w: FantasyCalc market %d is not synced", i, errInvalidLeague, *lg.Market)
			}
			if marketQbs := models.FormatCombos[market].NumQbs; lg.NumQbs > 0 && (lg.NumQbs >= 2) != (marketQbs >= 2) {
				return fmt.Errorf("sleeper.leagues[%d]: %w: numQbs %d contradicts FantasyCalc market %d, which has %d",
					i, errInvalidLeague, lg.NumQbs, *lg.Market, marketQbs)
			}
		}
		if lg.Type != "" && lg.Type != models.LeagueTypeDynasty && lg.Type != models.LeagueTypeRedraft {
			return fmt.Errorf("sleeper.leagues[%d]: %w: type %q is neither %s nor %s",
				i, errInvalidLeague, lg.Type, models.LeagueTypeDynasty, models.LeagueTypeRedraft)
		}
	}
	return nil
}

type SourceConfig struct {
	Name string `yaml:"name"`
	URL  string `yaml:"url"`
}

// EvergreenPattern marks a URL substring whose articles are evergreen
// aggregator/trackers republished with a fresh pubDate but stale body. Items
// whose URL matches are ingested but de-flagged (is_news=false, is_relevant=false)
// so they don't surface as current news. Patterns are matched as substrings
// against the item's canonical URL (case-sensitive).
type EvergreenPattern struct {
	Pattern string `yaml:"pattern"`
	Reason  string `yaml:"reason"`
}

type FantasyProsConfig struct {
	APIKeySecret string `default:"fantasypros-api" yaml:"apiKeySecret"`
}

type TelemetryConfig struct {
	OTelEndpoint string  `yaml:"oTelEndpoint"`
	Protocol     string  `default:"http"                    yaml:"protocol"`
	ServiceName  string  `default:"fantasy-football-engine" yaml:"serviceName"`
	MetricsAddr  string  `yaml:"metricsAddr"`
	Env          string  `default:"production"              yaml:"env"`
	SampleRate   float64 `yaml:"sampleRate"` // default defaultSampleRate, set by Load
}

type SchedulerConfig struct {
	Timezone string      `default:"America/New_York" yaml:"timezone"`
	Jobs     []JobConfig `yaml:"jobs"`
}

type JobConfig struct {
	Name     string `yaml:"name"`
	Schedule string `yaml:"schedule"`
	Step     string `yaml:"step"`
	Limit    int    `yaml:"limit"`
	Market   int    `yaml:"market"`
	Source   string `yaml:"source"`
}

// Load reads the YAML config file and resolves secrets from env vars / docker secrets.
func Load(path string) (*Config, error) {
	// filepath.Clean makes the variable path a "cleaned" value that gosec
	// recognizes as safe (G304), avoiding a //nolint directive.
	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return nil, fmt.Errorf("read config %s: %w", path, err)
	}
	var cfg Config
	// The defaults package takes a 0 for an unset field, but here it means that
	// nothing is sampled. Set before decoding, the default only stays if the file
	// has no value.
	cfg.Telemetry.SampleRate = defaultSampleRate
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	if err := defaults.Set(&cfg); err != nil {
		return nil, fmt.Errorf("set config defaults: %w", err)
	}
	if err := cfg.Sleeper.resolveOwner(); err != nil {
		return nil, err
	}
	cfg.resolveSecrets()
	if err := cfg.resolveGoogleAuth(); err != nil {
		return nil, err
	}
	if err := cfg.resolveMCPAuthToken(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// resolveSecrets resolves ${ENV_VAR} references and docker-secret fallbacks.
// Secret fields name a file under the secrets directory (default
// /run/secrets, override with FF_SECRETS_DIR); the file contents are the
// secret value.
func (c *Config) resolveSecrets() {
	// Database DSN. A password written into it may contain a bare $.
	c.Database.DSN = expandBraced(c.Database.DSN)

	// LLM API key: env LLM_API_KEY, or docker secret <apiKeySecret>
	// Only a config value expands ${VAR}. The other two hold the key itself,
	// which may contain a $.
	c.LLM.APIKey = expandEnv(c.LLM.APIKey)
	if c.LLM.APIKey == "" {
		c.LLM.APIKey = os.Getenv("LLM_API_KEY")
	}
	if c.LLM.APIKey == "" {
		key, err := readSecret(c.LLM.APIKeySecret)
		if err != nil {
			slog.Warn("LLM API key not found", "secret", c.LLM.APIKeySecret, "err", err)
		} else {
			c.LLM.APIKey = key
		}
	}

	// Sleeper GraphQL token: config value, or docker secret <tokenSecret>.
	// It is optional; without it the account-scoped GraphQL tools are
	// unavailable, so its absence is not a warning.
	if c.Sleeper.Token == "" {
		if token, err := readSecret(c.Sleeper.TokenSecret); err == nil {
			c.Sleeper.Token = token
		} else {
			slog.Info("Sleeper GraphQL token not configured; account-scoped tools disabled",
				"secret", c.Sleeper.TokenSecret, "err", err)
		}
	}
}

// resolveGoogleAuth normalizes the settings of the Google sign-in. Without any of them it
// is off, so having only some of them is an error.
func (c *Config) resolveGoogleAuth() error {
	server := &c.Server
	if server.PublicURL == "" && server.GoogleAuth == (GoogleAuthConfig{}) {
		return nil
	}
	origin, ok := canonicalHTTPSOrigin(resolveGoogleSetting(server.PublicURL))
	id := resolveGoogleSetting(server.GoogleAuth.ClientID)
	domain := strings.ToLower(resolveGoogleSetting(server.GoogleAuth.AllowedDomain))
	if !ok || id == "" || domain == "" || strings.Contains(domain, "@") {
		return errGoogleAuth
	}
	server.PublicURL = origin
	server.GoogleAuth = GoogleAuthConfig{ClientID: id, AllowedDomain: domain}
	return nil
}

// resolveGoogleSetting trims a setting and expands it when it is one $VAR or ${VAR}
// reference. It returns "" for any other text with a "$" in it, which none of these
// settings can have: every sign-in would fail with a reference that is left as it is, and
// a blank variable inside a longer domain could let in the accounts of another one.
func resolveGoogleSetting(s string) string {
	s = strings.TrimSpace(s)
	if envReference.MatchString(s) {
		s = strings.TrimSpace(expandEnv(s))
	}
	if strings.Contains(s, "$") {
		return ""
	}
	return s
}

func canonicalHTTPSOrigin(s string) (string, bool) {
	s = strings.TrimSuffix(s, "/")
	u, err := url.Parse(s)
	if err != nil || u.Hostname() == "" || strings.HasSuffix(u.Host, ":") || !strings.EqualFold(s, "https://"+u.Host) {
		return "", false
	}
	return "https://" + strings.TrimSuffix(strings.ToLower(u.Host), ":443"), true
}

// resolveMCPAuthToken resolves the optional Bearer token for /mcp: the config
// value, or env FF_MCP_AUTH_TOKEN when that is blank. An empty token turns
// authentication off, so one that is set but resolves to blank (say, a
// reference to an unset variable) is an error.
func (c *Config) resolveMCPAuthToken() error {
	configured, fromEnv := c.Server.MCPAuthToken, os.Getenv("FF_MCP_AUTH_TOKEN")
	token := strings.TrimSpace(configured)
	// Expanding a literal token that contains a "$" would cut it short.
	if isEnvReference(token) {
		token = strings.TrimSpace(expandEnv(token))
	}
	if token == "" {
		token = strings.TrimSpace(fromEnv)
	}
	if token == "" {
		if configured != "" || fromEnv != "" {
			return errBlankAuthToken
		}
		if !c.Server.GoogleAuth.Enabled() {
			slog.Info("MCP auth token not configured; /mcp accepts requests without one")
		}
	}
	c.Server.MCPAuthToken = token
	return nil
}

// expandBraced replaces each ${VAR} with the environment variable's value and
// leaves every other $ alone.
func expandBraced(s string) string {
	return bracedReference.ReplaceAllStringFunc(s, func(ref string) string {
		return os.Getenv(ref[len("${") : len(ref)-len("}")])
	})
}

// expandEnv replaces $VAR and ${VAR} with the environment variable value.
func expandEnv(s string) string {
	return os.Expand(s, os.Getenv)
}

// isEnvReference reports whether s is a $VAR or ${VAR} reference and no other text.
func isEnvReference(s string) bool {
	found := false
	rest := os.Expand(s, func(string) string {
		found = true
		return ""
	})
	return found && rest == ""
}

// secretsDir returns the directory where secret files are mounted.
// Defaults to /run/secrets (Docker convention); override with FF_SECRETS_DIR
// for other runtimes (e.g. a Kubernetes projected volume mount).
func secretsDir() string {
	if d := os.Getenv("FF_SECRETS_DIR"); d != "" {
		return d
	}
	return defaultSecretsDir
}

// readSecret reads a secret file from the secrets directory and returns its
// trimmed contents. The name is resolved relative to the secrets directory;
// traversal outside that directory is rejected.
func readSecret(name string) (string, error) {
	if name == "" {
		return "", errEmptySecretName
	}
	dir := secretsDir()
	path := filepath.Clean(filepath.Join(dir, name)) // #nosec G304 -- trusted secret id from config, confined below
	// Rel, unlike a prefix check, also works when dir ends in a slash or starts with ./
	if rel, err := filepath.Rel(dir, path); err != nil || !filepath.IsLocal(rel) {
		return "", fmt.Errorf("%w: %s", errSecretEscape, name)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read secret %s: %w", name, err)
	}
	secret := strings.TrimSpace(string(data))
	if secret == "" {
		return "", errEmptySecret
	}
	return secret, nil
}

// ReadSecret is the exported version for other packages (e.g. FantasyPros API key).
func ReadSecret(name string) (string, error) {
	return readSecret(name)
}

// LLMTimeout returns the LLM timeout as a duration.
func (c *Config) LLMTimeout() time.Duration {
	return time.Duration(c.LLM.TimeoutSecs) * time.Second
}
