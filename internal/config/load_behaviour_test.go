package config

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// loadConfigYAML writes body to a config file and loads it. Secrets come from
// secretsDir, never from the host's /run/secrets.
func loadConfigYAML(t *testing.T, secretsDir, body string) (*Config, error) {
	t.Helper()
	t.Setenv("FF_SECRETS_DIR", secretsDir)
	t.Setenv("SLEEPER_USER_ID", "42")
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return Load(path)
}

func writeConfigSecret(t *testing.T, dir, name, value string) {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(value), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestLoad_MissingFileNamesPath(t *testing.T) {
	path := filepath.Join(t.TempDir(), "absent.yaml")
	cfg, err := Load(path)
	if cfg != nil {
		t.Errorf("Load returned a config for a missing file: %+v", cfg)
	}
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("Load error = %v, want fs.ErrNotExist", err)
	}
	if !strings.Contains(err.Error(), path) {
		t.Errorf("Load error %q doesn't name the file %s", err, path)
	}
}

func TestLoad_RejectsMalformedConfig(t *testing.T) {
	for name, body := range map[string]string{
		"syntax error": "server: [unclosed\n",
		"wrong type":   "embeddings:\n  batchSize: many\n",
	} {
		t.Run(name, func(t *testing.T) {
			cfg, err := loadConfigYAML(t, t.TempDir(), body)
			if err == nil {
				t.Fatal("Load accepted a malformed config")
			}
			if cfg != nil {
				t.Errorf("Load returned a config along with error %v", err)
			}
			if !strings.Contains(err.Error(), "parse config") {
				t.Errorf("Load error = %q, want it to say that parsing failed", err)
			}
		})
	}
}

// Without any secret the engine still starts: the features that need one are
// off, and nothing but the key itself is missing.
func TestLoad_MissingSecretsAreNotFatal(t *testing.T) {
	t.Setenv("LLM_API_KEY", "")
	cfg, err := loadConfigYAML(t, t.TempDir(), "")
	if err != nil {
		t.Fatalf("Load without secrets: %v", err)
	}
	if cfg.LLM.APIKey != "" || cfg.Sleeper.Token != "" {
		t.Errorf("got LLM key %q and Sleeper token %q, want both empty", cfg.LLM.APIKey, cfg.Sleeper.Token)
	}
	if cfg.LLM.APIKeySecret != "llm-api-key" || cfg.Sleeper.TokenSecret != "sleeper-token" ||
		cfg.FantasyPros.APIKeySecret != "fantasypros-api" {
		t.Errorf("default secret names = %q, %q, %q", cfg.LLM.APIKeySecret, cfg.Sleeper.TokenSecret, cfg.FantasyPros.APIKeySecret)
	}
}

func TestLoad_CustomSecretNames(t *testing.T) {
	dir := t.TempDir()
	writeConfigSecret(t, dir, "my-llm", "custom-llm\n")
	writeConfigSecret(t, dir, "my-sleeper", "custom$sleeper\n")
	writeConfigSecret(t, dir, "llm-api-key", "default-llm")
	writeConfigSecret(t, dir, "sleeper-token", "default-sleeper")
	t.Setenv("LLM_API_KEY", "")

	cfg, err := loadConfigYAML(t, dir, "llm:\n  apiKeySecret: my-llm\nsleeper:\n  tokenSecret: my-sleeper\n")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.LLM.APIKey != "custom-llm" {
		t.Errorf("LLM.APIKey = %q, want the contents of my-llm", cfg.LLM.APIKey)
	}
	if cfg.Sleeper.Token != "custom$sleeper" {
		t.Errorf("Sleeper.Token = %q, want the contents of my-sleeper, unexpanded", cfg.Sleeper.Token)
	}
}

func TestLoad_SleeperTokenInConfigBeatsSecretFile(t *testing.T) {
	dir := t.TempDir()
	writeConfigSecret(t, dir, "sleeper-token", "from-file")
	t.Setenv("LLM_API_KEY", "unused")

	cfg, err := loadConfigYAML(t, dir, "sleeper:\n  token: from-config\n")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Sleeper.Token != "from-config" {
		t.Errorf("Sleeper.Token = %q, want the config value", cfg.Sleeper.Token)
	}
}

func TestLoad_DatabaseDSNExpandsPassword(t *testing.T) {
	t.Setenv("TEST_DSN_PASSWORD", "s3cret")
	t.Setenv("LLM_API_KEY", "unused")
	cfg, err := loadConfigYAML(t, t.TempDir(),
		"database:\n  dsn: \"postgres://fantasy:${TEST_DSN_PASSWORD}@ff-pg:5432/fantasy_football?sslmode=disable\"\n")
	if err != nil {
		t.Fatal(err)
	}
	const want = "postgres://fantasy:s3cret@ff-pg:5432/fantasy_football?sslmode=disable"
	if cfg.Database.DSN != want {
		t.Errorf("Database.DSN = %q, want %q", cfg.Database.DSN, want)
	}
}

func TestConfig_LLMTimeoutIsInSeconds(t *testing.T) {
	t.Setenv("LLM_API_KEY", "unused")
	for body, want := range map[string]time.Duration{
		"":                          5 * time.Minute, // the default
		"llm:\n  timeoutSecs: 45\n": 45 * time.Second,
	} {
		cfg, err := loadConfigYAML(t, t.TempDir(), body)
		if err != nil {
			t.Fatal(err)
		}
		if got := cfg.LLMTimeout(); got != want {
			t.Errorf("config %q: LLMTimeout() = %v, want %v", body, got, want)
		}
	}
}

func TestReadSecret_RejectsEmptyName(t *testing.T) {
	t.Setenv("FF_SECRETS_DIR", t.TempDir())
	if got, err := ReadSecret(""); !errors.Is(err, errEmptySecretName) || got != "" {
		t.Errorf("ReadSecret(\"\") = %q, %v, want %v", got, err, errEmptySecretName)
	}
}

func TestReadSecret_MissingFileNamesSecret(t *testing.T) {
	t.Setenv("FF_SECRETS_DIR", t.TempDir())
	_, err := ReadSecret("fantasypros-api")
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("ReadSecret error = %v, want fs.ErrNotExist", err)
	}
	if !strings.Contains(err.Error(), "read secret fantasypros-api") {
		t.Errorf("ReadSecret error %q doesn't name the secret", err)
	}
}

// Names that only look like an escape are allowed; Kubernetes keeps the files
// of a secret volume in ..data. A sibling directory that shares the prefix of
// the secrets directory's name is outside it.
func TestReadSecret_ConfinementBoundary(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "secrets")
	writeConfigSecret(t, dir, "..data/key", "k8s")
	writeConfigSecret(t, dir, "team/key", "nested")
	writeConfigSecret(t, dir, "key", "top")
	writeConfigSecret(t, root, "secrets-old/key", "outside")
	t.Setenv("FF_SECRETS_DIR", dir)

	for name, want := range map[string]string{
		"..data/key":  "k8s",
		"team/key":    "nested",
		"team/../key": "top",
		"/key":        "top", // joined below the directory, not absolute
	} {
		if got, err := ReadSecret(name); err != nil || got != want {
			t.Errorf("ReadSecret(%q) = %q, %v, want %q", name, got, err, want)
		}
	}
	for _, name := range []string{"..", "../secrets-old/key", "team/../../secrets-old/key"} {
		if got, err := ReadSecret(name); !errors.Is(err, errSecretEscape) || got != "" {
			t.Errorf("ReadSecret(%q) = %q, %v, want %v", name, got, err, errSecretEscape)
		}
	}
}

// Only surrounding whitespace is trimmed.
func TestReadSecret_KeepsInnerWhitespace(t *testing.T) {
	dir := t.TempDir()
	writeConfigSecret(t, dir, "pem", "\r\n  line one\nline two \r\n\n")
	t.Setenv("FF_SECRETS_DIR", dir)
	if got, err := ReadSecret("pem"); err != nil || got != "line one\nline two" {
		t.Errorf("ReadSecret(pem) = %q, %v", got, err)
	}
}

func TestSecretsDir_DefaultsToDockerMount(t *testing.T) {
	t.Setenv("FF_SECRETS_DIR", "")
	if got := secretsDir(); got != "/run/secrets" {
		t.Errorf("secretsDir() = %q, want /run/secrets", got)
	}
}
