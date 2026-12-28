package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestTelemetryConfig_Defaults(t *testing.T) {
	t.Setenv("SLEEPER_USER_ID", "42")
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("telemetry:\n  oTelEndpoint: \"http://localhost:4318\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Telemetry.OTelEndpoint != "http://localhost:4318" {
		t.Errorf("OTelEndpoint = %q", cfg.Telemetry.OTelEndpoint)
	}
	if cfg.Telemetry.ServiceName != "fantasy-football-engine" {
		t.Errorf("ServiceName = %q, want %q", cfg.Telemetry.ServiceName, "fantasy-football-engine")
	}
	if cfg.Telemetry.Env != "production" {
		t.Errorf("Env = %q, want %q", cfg.Telemetry.Env, "production")
	}
	if cfg.Telemetry.SampleRate != 1.0 {
		t.Errorf("SampleRate = %v, want 1.0", cfg.Telemetry.SampleRate)
	}
}

func TestTelemetryConfig_MetricsAddr(t *testing.T) {
	t.Setenv("SLEEPER_USER_ID", "42")
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("telemetry:\n  oTelEndpoint: \"\"\n  metricsAddr: \":3101\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Telemetry.MetricsAddr != ":3101" {
		t.Errorf("MetricsAddr = %q, want %q", cfg.Telemetry.MetricsAddr, ":3101")
	}
	if cfg.Server.MCPAddr != ":3100" {
		t.Errorf("MCPAddr default = %q, want %q", cfg.Server.MCPAddr, ":3100")
	}
}

func TestServerConfig_NoMetricsAddr(t *testing.T) {
	t.Setenv("SLEEPER_USER_ID", "42")
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("server:\n  mcpAddr: \":3200\"\n  metricsAddr: \":9999\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Telemetry.MetricsAddr != "" {
		t.Errorf("Telemetry.MetricsAddr should be empty when server.metricsAddr is set, got %q", cfg.Telemetry.MetricsAddr)
	}
}

func TestServerConfig_MCPSecurityOptions(t *testing.T) {
	t.Setenv("SLEEPER_USER_ID", "42")
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	raw := "server:\n  mcpAuthToken: \"yaml-token\"\n  mcpAllowedOrigins:\n    - \"https://ui.homelab.local\"\n"
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Server.MCPAuthToken != "yaml-token" {
		t.Errorf("MCPAuthToken = %q, want %q", cfg.Server.MCPAuthToken, "yaml-token")
	}
	if len(cfg.Server.MCPAllowedOrigins) != 1 || cfg.Server.MCPAllowedOrigins[0] != "https://ui.homelab.local" {
		t.Errorf("MCPAllowedOrigins = %v", cfg.Server.MCPAllowedOrigins)
	}

	// Env fallback when YAML leaves mcpAuthToken empty.
	t.Setenv("FF_MCP_AUTH_TOKEN", "env-token")
	path2 := filepath.Join(dir, "config2.yaml")
	if writeErr := os.WriteFile(path2, []byte("server:\n  mcpAddr: \":3100\"\n"), 0o600); writeErr != nil {
		t.Fatal(writeErr)
	}
	cfg2, err := Load(path2)
	if err != nil {
		t.Fatal(err)
	}
	if cfg2.Server.MCPAuthToken != "env-token" {
		t.Errorf("MCPAuthToken from env = %q, want %q", cfg2.Server.MCPAuthToken, "env-token")
	}
}

func TestServerConfig_MCPAuthTokenResolution(t *testing.T) {
	cases := []struct {
		name    string
		yaml    string // server.mcpAuthToken; "" leaves the key out
		env     string // FF_MCP_AUTH_TOKEN
		want    string
		wantErr bool
	}{
		{name: "neither set"},
		{name: "env only", env: "env-token", want: "env-token"},
		{name: "config wins over env", yaml: "yaml-token", env: "env-token", want: "yaml-token"},
		{name: "surrounding space trimmed", yaml: " yaml-token ", want: "yaml-token"},
		{name: "reference", yaml: "${FF_TEST_MCP_TOKEN}", want: "referenced"},
		{name: "reference without braces", yaml: "$FF_TEST_MCP_TOKEN", want: "referenced"},
		// A "$" is part of the token. Expanding it would leave a shorter one.
		{name: "dollar in literal", yaml: "k9$Lm2pQx7", want: "k9$Lm2pQx7"},
		{name: "leading dollar in literal", yaml: "$k9-Lm2pQx7", want: "$k9-Lm2pQx7"},
		{name: "dollar in env value", env: "k9$Lm2pQx7", want: "k9$Lm2pQx7"},
		// Set but blank must not start the server with /mcp open.
		{name: "unset reference", yaml: "${FF_TEST_MCP_UNSET}", wantErr: true},
		{name: "unset reference without braces", yaml: "$FF_TEST_MCP_UNSET", wantErr: true},
		{name: "blank config value", yaml: "  ", wantErr: true},
		{name: "blank env value", env: "  ", wantErr: true},
		{name: "unset reference falls back to env", yaml: "${FF_TEST_MCP_UNSET}", env: "env-token", want: "env-token"},
		{name: "blank config value falls back to env", yaml: "  ", env: "env-token", want: "env-token"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("SLEEPER_USER_ID", "42")
			t.Setenv("FF_TEST_MCP_TOKEN", "referenced")
			t.Setenv("FF_TEST_MCP_UNSET", "")
			t.Setenv("FF_MCP_AUTH_TOKEN", tc.env)
			raw := "server:\n  mcpAddr: \":3100\"\n"
			if tc.yaml != "" {
				raw += "  mcpAuthToken: \"" + tc.yaml + "\"\n"
			}
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := Load(path)
			if tc.wantErr {
				if !errors.Is(err, errBlankAuthToken) {
					t.Fatalf("got %v, want errBlankAuthToken", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if cfg.Server.MCPAuthToken != tc.want {
				t.Errorf("MCPAuthToken = %q, want %q", cfg.Server.MCPAuthToken, tc.want)
			}
		})
	}
}

func TestConfigExample_ResolvesSecrets(t *testing.T) {
	secretsDir := t.TempDir()
	for name, val := range map[string]string{
		"llm-api-key":     "test-llm-key\n",
		"fantasypros-api": "test-fp-key\n",
		"sleeper-token":   "test-sleeper-token\n",
	} {
		if err := os.WriteFile(filepath.Join(secretsDir, name), []byte(val), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("FF_SECRETS_DIR", secretsDir)
	t.Setenv("LLM_API_KEY", "")
	t.Setenv("SLEEPER_USER_ID", "42")

	cfg, err := Load(filepath.Join("..", "..", "config.example.yaml"))
	if err != nil {
		t.Fatalf("Load(config.example.yaml): %v", err)
	}

	if cfg.LLM.APIKeySecret != "llm-api-key" {
		t.Errorf("LLM.APIKeySecret = %q, want %q", cfg.LLM.APIKeySecret, "llm-api-key")
	}
	if cfg.LLM.APIKey != "test-llm-key" {
		t.Errorf("LLM.APIKey = %q, want %q", cfg.LLM.APIKey, "test-llm-key")
	}
	if cfg.FantasyPros.APIKeySecret != "fantasypros-api" {
		t.Errorf("FantasyPros.APIKeySecret = %q, want %q", cfg.FantasyPros.APIKeySecret, "fantasypros-api")
	}
	fpKey, err := ReadSecret(cfg.FantasyPros.APIKeySecret)
	if err != nil {
		t.Fatalf("ReadSecret(FantasyPros.APIKeySecret): %v", err)
	}
	if fpKey != "test-fp-key" {
		t.Errorf("FantasyPros API key = %q, want %q", fpKey, "test-fp-key")
	}
	// An id written into the example would win over the one in .env.
	if cfg.Sleeper.UserID != "42" {
		t.Errorf("Sleeper.UserID = %q, want the value of SLEEPER_USER_ID", cfg.Sleeper.UserID)
	}
	if cfg.Sleeper.TokenSecret != "sleeper-token" {
		t.Errorf("Sleeper.TokenSecret = %q, want %q", cfg.Sleeper.TokenSecret, "sleeper-token")
	}
	if cfg.Sleeper.Token != "test-sleeper-token" {
		t.Errorf("Sleeper.Token = %q, want %q", cfg.Sleeper.Token, "test-sleeper-token")
	}
}

func loadYAML(t *testing.T, raw string) *Config {
	t.Helper()
	t.Setenv("SLEEPER_USER_ID", "42")
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestTelemetryConfig_SampleRate(t *testing.T) {
	cases := []struct {
		name, yaml string
		want       float64
	}{
		{"zero turns sampling off", "telemetry:\n  sampleRate: 0.0\n", 0},
		{"explicit ratio", "telemetry:\n  sampleRate: 0.25\n", 0.25},
		{"left out", "telemetry:\n  env: test\n", 1},
		{"left empty", "telemetry:\n  sampleRate:\n", 1},
		{"no telemetry section", "server:\n  mcpAddr: \":3100\"\n", 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := loadYAML(t, tc.yaml).Telemetry.SampleRate; got != tc.want {
				t.Errorf("SampleRate = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestDatabaseConfig_DSNExpandsBracedReferencesOnly(t *testing.T) {
	t.Setenv("FF_TEST_PASSWORD", "pa$word${HOME}")
	t.Setenv("FF_TEST_UNSET", "")
	cases := []struct{ name, dsn, want string }{
		{"reference", "postgres://u:${FF_TEST_PASSWORD}@h/db", "postgres://u:pa$word${HOME}@h/db"},
		{"bare dollar", "postgres://u:ab$cd@h/db", "postgres://u:ab$cd@h/db"},
		{"bare dollar before a set variable's name", "postgres://u:x$FF_TEST_PASSWORD@h/db", "postgres://u:x$FF_TEST_PASSWORD@h/db"},
		{"double dollar", "postgres://u:a$$b@h/db", "postgres://u:a$$b@h/db"},
		{"trailing dollar", "host=h password=ab$", "host=h password=ab$"},
		{"unset reference", "postgres://u:${FF_TEST_UNSET}@h/db", "postgres://u:@h/db"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := loadYAML(t, "database:\n  dsn: '"+tc.dsn+"'\n").Database.DSN; got != tc.want {
				t.Errorf("DSN = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestServerConfig_GoogleAuth(t *testing.T) {
	const url, id, domain = "https://ff.example", "id", "rkis.cc"
	for _, tt := range []struct {
		name, url, id, domain string
		wantURL               string
		wantEnabled, wantErr  bool
	}{
		{name: "absent"},
		{name: "complete", url: url, id: id, domain: domain, wantURL: url, wantEnabled: true},
		{name: "normalized", url: " HTTPS://FF.Example:443/ ", id: " id ", domain: " RKIS.cc ", wantURL: url, wantEnabled: true},
		{name: "custom port", url: "https://FF.Example:8443/", id: id, domain: domain, wantURL: "https://ff.example:8443", wantEnabled: true},
		{
			name: "env references", url: "${FF_TEST_PUBLIC_URL}", id: "${FF_TEST_GOOGLE_ID}",
			domain: "$FF_TEST_GOOGLE_DOMAIN", wantURL: url, wantEnabled: true,
		},
		// Partly set or unresolved references must not start the server with /mcp open or broken.
		{name: "unset URL ref", url: "${FF_TEST_GOOGLE_UNSET}", id: id, domain: domain, wantErr: true},
		{name: "unset client ref", url: url, id: "${FF_TEST_GOOGLE_UNSET}", domain: domain, wantErr: true},
		{name: "unset domain ref", url: url, id: id, domain: "${FF_TEST_GOOGLE_UNSET}", wantErr: true},
		{name: "ref in a URL", url: "https://$FF_TEST_GOOGLE_ID", id: id, domain: domain, wantErr: true},
		{name: "ref in a client", url: url, id: "${FF_TEST_GOOGLE_ID}.apps.googleusercontent.com", domain: domain, wantErr: true},
		{name: "ref in a domain", url: url, id: id, domain: "${FF_TEST_GOOGLE_ID}.rkis.cc", wantErr: true},
		{name: "two refs", url: url, id: id, domain: "${FF_TEST_GOOGLE_UNSET}${FF_TEST_GOOGLE_DOMAIN}", wantErr: true},
		{name: "no URL", id: id, domain: domain, wantErr: true},
		{name: "no client", url: url, domain: domain, wantErr: true},
		{name: "no domain", url: url, id: id, wantErr: true},
		{name: "blank client", url: url, id: "  ", domain: domain, wantErr: true},
		{name: "blank domain", url: url, id: id, domain: "  ", wantErr: true},
		{name: "all blank", url: "  ", id: "  ", domain: "  ", wantErr: true},
		{name: "http", url: "http://ff.example", id: id, domain: domain, wantErr: true},
		{name: "path", url: "https://ff.example/mcp", id: id, domain: domain, wantErr: true},
		{name: "no scheme", url: "ff.example", id: id, domain: domain, wantErr: true},
		{name: "no host", url: "https://:443", id: id, domain: domain, wantErr: true},
		{name: "empty port", url: "https://ff.example:", id: id, domain: domain, wantErr: true},
		{name: "address for a domain", url: url, id: id, domain: "@rkis.cc", wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("SLEEPER_USER_ID", "42")
			t.Setenv("FF_TEST_PUBLIC_URL", " https://FF.Example:443/ ")
			t.Setenv("FF_TEST_GOOGLE_ID", " id ")
			t.Setenv("FF_TEST_GOOGLE_DOMAIN", " RKIS.cc ")
			t.Setenv("FF_TEST_GOOGLE_UNSET", "")
			raw := "server:\n  mcpAddr: \":3100\"\n"
			if tt.name != "absent" {
				raw += fmt.Sprintf("  publicUrl: %q\n  googleAuth:\n    clientId: %q\n    allowedDomain: %q\n", tt.url, tt.id, tt.domain)
			}
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := Load(path)
			if tt.wantErr {
				if !errors.Is(err, errGoogleAuth) {
					t.Fatalf("got %v, want errGoogleAuth", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := cfg.Server.GoogleAuth.Enabled(); got != tt.wantEnabled {
				t.Errorf("Enabled() = %v, want %v", got, tt.wantEnabled)
			}
			want := GoogleAuthConfig{ClientID: id, AllowedDomain: domain}
			if tt.wantEnabled && (cfg.Server.PublicURL != tt.wantURL || cfg.Server.GoogleAuth != want) {
				t.Errorf("got %q and %+v, want %q and %+v", cfg.Server.PublicURL, cfg.Server.GoogleAuth, tt.wantURL, want)
			}
		})
	}
}
