package config

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// loadSourcesConfig loads a config file with the given content. secrets become
// files in the secrets directory; nothing is read from the machine's own.
func loadSourcesConfig(t *testing.T, content string, secrets map[string]string) (*Config, error) {
	t.Helper()
	secretsRoot := t.TempDir()
	for name, value := range secrets {
		if err := os.WriteFile(filepath.Join(secretsRoot, name), []byte(value), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("FF_SECRETS_DIR", secretsRoot)
	t.Setenv("FF_MCP_AUTH_TOKEN", "")
	t.Setenv("LLM_API_KEY", "")
	t.Setenv("SLEEPER_USER_ID", "42")
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return Load(path)
}

func TestLoadRejectsMissingFile(t *testing.T) {
	cfg, err := Load(filepath.Join(t.TempDir(), "absent.yaml"))
	if !errors.Is(err, fs.ErrNotExist) || cfg != nil {
		t.Errorf("got %v, %v; want no config and a not-exist error", cfg, err)
	}
}

// A server section that does not parse must not load as one without a token:
// that would turn authentication off.
func TestLoadRejectsMalformedServerSection(t *testing.T) {
	for _, content := range []string{
		"server:\n  mcpAuthToken: [a, b]\n",
		"server:\n  mcpAllowedOrigins: {a: b}\n",
		"server: {mcpAuthToken: \"s3cret\"\n",
	} {
		if cfg, err := loadSourcesConfig(t, content, nil); err == nil || cfg != nil {
			t.Errorf("%q: got %v, %v; want an error", content, cfg, err)
		}
	}
}

func TestLoadExpandsDatabaseDSN(t *testing.T) {
	t.Setenv("LOAD_SOURCES_PG_PASSWORD", "hunter2")
	cfg, err := loadSourcesConfig(t, "database:\n  dsn: \"postgres://ff:${LOAD_SOURCES_PG_PASSWORD}@db/ff\"\n", nil)
	if err != nil {
		t.Fatal(err)
	}
	if want := "postgres://ff:hunter2@db/ff"; cfg.Database.DSN != want {
		t.Errorf("DSN = %q, want %q", cfg.Database.DSN, want)
	}
}

func TestLoadSleeperTokenSources(t *testing.T) {
	secrets := map[string]string{"sleeper-token": "from-default-file\n", "other-token": "from-named-file\n"}
	for _, tt := range []struct {
		name, content string
		secrets       map[string]string
		want          string
	}{
		{"config value wins", "sleeper:\n  token: from-config\n", secrets, "from-config"},
		{"default secret file", "", secrets, "from-default-file"},
		{"named secret file", "sleeper:\n  tokenSecret: other-token\n", secrets, "from-named-file"},
		{"optional", "", nil, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := loadSourcesConfig(t, tt.content, tt.secrets)
			if err != nil {
				t.Fatal(err)
			}
			if cfg.Sleeper.Token != tt.want {
				t.Errorf("Sleeper.Token = %q, want %q", cfg.Sleeper.Token, tt.want)
			}
		})
	}
}

func TestReadSecretReportsUnusableSecrets(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "empty"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FF_SECRETS_DIR", root)
	for name, want := range map[string]error{
		"":       errEmptySecretName,
		"empty":  errEmptySecret,
		"absent": fs.ErrNotExist,
	} {
		if got, err := ReadSecret(name); !errors.Is(err, want) || got != "" {
			t.Errorf("ReadSecret(%q) = %q, %v; want %v", name, got, err, want)
		}
	}
}

func TestLLMTimeoutIsInSeconds(t *testing.T) {
	for content, want := range map[string]time.Duration{
		"":                          300 * time.Second,
		"llm:\n  timeoutSecs: 45\n": 45 * time.Second,
	} {
		cfg, err := loadSourcesConfig(t, content, nil)
		if err != nil {
			t.Fatal(err)
		}
		if got := cfg.LLMTimeout(); got != want {
			t.Errorf("%q: LLMTimeout() = %v, want %v", content, got, want)
		}
	}
}
