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
	for name, tool := range New(":0", nil, &Config{HasSleeperToken: true}).tools {
		if tool.Description == "" || tool.InputSchema["type"] != "object" {
			t.Errorf("tool %s needs a description and an object schema", name)
		}
		properties, _ := tool.InputSchema["properties"].(map[string]any)
		required, _ := tool.InputSchema["required"].([]string)
		for _, arg := range required {
			if _, ok := properties[arg]; !ok {
				t.Errorf("tool %s requires %q, which its schema doesn't describe", name, arg)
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
	tools := New(":0", nil, &Config{HasSleeperToken: true}).tools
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
