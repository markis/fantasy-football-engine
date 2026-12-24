package config

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestLoad_LLMAPIKey(t *testing.T) {
	secretsDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(secretsDir, "llm-api-key"), []byte("file$key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FF_SECRETS_DIR", secretsDir)
	t.Setenv("SLEEPER_USER_ID", "42")
	t.Setenv("TEST_LLM_KEY", "expanded")

	tests := []struct {
		name, config, env, want string
	}{
		{"config value wins and expands", "${TEST_LLM_KEY}", "env$key", "expanded"},
		{"env is used as is", "", "env$key", "env$key"},
		{"file is used as is", "", "", "file$key"},
		{"unset variable falls back", "${TEST_LLM_KEY_UNSET}", "", "file$key"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("LLM_API_KEY", tt.env)
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte("llm:\n  apiKey: \""+tt.config+"\"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := Load(path)
			if err != nil {
				t.Fatal(err)
			}
			if cfg.LLM.APIKey != tt.want {
				t.Errorf("LLM.APIKey = %q, want %q", cfg.LLM.APIKey, tt.want)
			}
		})
	}
}

func TestReadSecret(t *testing.T) {
	root := t.TempDir()
	abs := filepath.Join(root, "secrets")
	if err := os.Mkdir(abs, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, val := range map[string]string{"secrets/key": "value\n", "secrets/blank": " \n", "outside": "x"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(val), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(root)

	for _, dir := range []string{abs, abs + "/", "secrets", "secrets/", "./secrets"} {
		t.Setenv("FF_SECRETS_DIR", dir)
		if got, err := ReadSecret("key"); err != nil || got != "value" {
			t.Errorf("FF_SECRETS_DIR=%s: ReadSecret(key) = %q, %v", dir, got, err)
		}
		if _, err := ReadSecret("../outside"); !errors.Is(err, errSecretEscape) {
			t.Errorf("FF_SECRETS_DIR=%s: ReadSecret(../outside) error = %v, want %v", dir, err, errSecretEscape)
		}
		if _, err := ReadSecret("blank"); !errors.Is(err, errEmptySecret) {
			t.Errorf("FF_SECRETS_DIR=%s: ReadSecret(blank) error = %v, want %v", dir, err, errEmptySecret)
		}
	}
}
