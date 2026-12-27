package mcp

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"testing"
)

// A client can only send an argument that the schema describes.
func TestToolSchemas_DeclareRequiredArguments(t *testing.T) {
	for name, tool := range listTools(t, connectClient(t, New(":0", nil, &Config{HasSleeperToken: true}))) {
		schema, _ := tool.InputSchema.(map[string]any)
		if tool.Description == "" || schema["type"] != "object" {
			t.Errorf("tool %s needs a description and an object schema", name)
		}
		properties, _ := schema["properties"].(map[string]any)
		required, _ := schema["required"].([]any)
		for _, arg := range required {
			if name, _ := arg.(string); properties[name] == nil {
				t.Errorf("tool %s requires %q, which its schema doesn't describe", tool.Name, arg)
			}
		}
	}
}

func TestReadme_ListsEveryTool(t *testing.T) {
	readme, err := os.ReadFile(filepath.Join("..", "..", "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	entries := regexp.MustCompile("(?m)^- `([a-z_]+)` — ").FindAllSubmatch(readme, -1)
	documented := make([]string, 0, len(entries))
	for _, m := range entries {
		documented = append(documented, string(m[1]))
	}
	tools := listTools(t, connectClient(t, New(":0", nil, &Config{HasSleeperToken: true})))
	for name := range tools {
		if !slices.Contains(documented, name) {
			t.Errorf("README.md doesn't describe the tool %s", name)
		}
	}
	for _, name := range documented {
		if _, ok := tools[name]; !ok {
			t.Errorf("README.md describes %s, which is not a tool", name)
		}
	}
}
