package config

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"testing"

	"gopkg.in/yaml.v3"
)

func readRepoFile(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", name))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// TestCompose_MatchesConfigExampleAndImage checks the names and paths that
// compose.yml, config.example.yaml and the Containerfile have to agree on.
func TestCompose_MatchesConfigExampleAndImage(t *testing.T) {
	// Strict, and without the defaults that Load fills in, so that a misspelled
	// or missing key in the example is an error.
	var cfg Config
	dec := yaml.NewDecoder(bytes.NewReader(readRepoFile(t, "config.example.yaml")))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil {
		t.Fatalf("config.example.yaml: %v", err)
	}

	var compose struct {
		Services map[string]yaml.Node `yaml:"services"`
		Secrets  map[string]any       `yaml:"secrets"`
	}
	if err := yaml.Unmarshal(readRepoFile(t, "compose.yml"), &compose); err != nil {
		t.Fatalf("compose.yml: %v", err)
	}
	var engine struct {
		Build *struct { // absent when the service uses a published image
			Dockerfile string `yaml:"dockerfile"`
		} `yaml:"build"`
		Volumes []yaml.Node `yaml:"volumes"`
		Secrets []string    `yaml:"secrets"`
	}
	service := compose.Services["ff-engine"]
	if err := service.Decode(&engine); err != nil {
		t.Fatalf("compose.yml, ff-engine: %v", err)
	}

	for _, name := range []string{cfg.LLM.APIKeySecret, cfg.FantasyPros.APIKeySecret} {
		if !slices.Contains(engine.Secrets, name) {
			t.Errorf("compose.yml doesn't mount secret %q on ff-engine, only %v", name, engine.Secrets)
		}
	}
	// The Sleeper token is optional: defined, but not mounted by default.
	if _, ok := compose.Secrets[cfg.Sleeper.TokenSecret]; !ok {
		t.Errorf("compose.yml doesn't define secret %q", cfg.Sleeper.TokenSecret)
	}

	const containerfile = "Containerfile"
	if engine.Build != nil && engine.Build.Dockerfile != containerfile {
		t.Errorf("compose.yml builds from %q, want %q", engine.Build.Dockerfile, containerfile)
	}
	// The image's default command says where the config has to be mounted.
	cmd := regexp.MustCompile(`(?m)^CMD \["-config", "(.+)"\]$`).FindSubmatch(readRepoFile(t, containerfile))
	if cmd == nil {
		t.Fatalf("no CMD with a -config path in %s", containerfile)
	}
	if !slices.ContainsFunc(engine.Volumes, func(volume yaml.Node) bool {
		var mount struct {
			Target string `yaml:"target"`
		}
		return volume.Decode(&mount) == nil && mount.Target == string(cmd[1])
	}) {
		t.Errorf("compose.yml has no long-form ff-engine volume with target %s, where the image reads its config", cmd[1])
	}
}
