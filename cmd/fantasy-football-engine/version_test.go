package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestRun_ReportsItsBuild(t *testing.T) {
	restoreDaemonLogger(t)
	allowSelfSIGTERM(t)
	version, commit = "v1.2.3", "0123abc"
	t.Cleanup(func() { version, commit = "", "" })
	addr := unusedWiringAddr(t)
	path := writeDaemonConfig(t, `
server: {mcpAddr: "`+addr+`"}
database: {dsn: "`+newDaemonDB(t, nil).dsn+`"}
`)
	done := make(chan int, 1)
	go func() { done <- run([]string{"-config", path}) }()
	pollDaemon(t, "http://"+addr+"/health", done)

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://"+addr+"/mcp",
		strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":`+
			`{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if want := `"version":"v1.2.3+0123abc"`; err != nil || !strings.Contains(string(body), want) {
		t.Errorf("initialize = %s (%v), want %s", body, err, want)
	}

	sendSelfSIGTERM(t)
	if code := waitForExitCode(t, done); code != 0 {
		t.Errorf("exit code = %d, want 0 after a requested stop", code)
	}
}

// The linker ignores a -X for a variable that does not exist, so a published image
// would call itself "dev" without any sign of the mistake.
func TestContainerfileSetsTheBuildVariables(t *testing.T) {
	containerfile, err := os.ReadFile(filepath.Join("..", "..", "Containerfile"))
	if err != nil {
		t.Fatal(err)
	}
	program, err := parser.ParseFile(token.NewFileSet(), "main.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	variables := map[string]bool{}
	for _, declaration := range program.Decls {
		if group, ok := declaration.(*ast.GenDecl); ok && group.Tok == token.VAR {
			for _, spec := range group.Specs {
				for _, name := range spec.(*ast.ValueSpec).Names {
					variables[name.Name] = true
				}
			}
		}
	}
	for argument, variable := range map[string]string{"VERSION": "version", "COMMIT": "commit"} {
		if !regexp.MustCompile(`(?m)^ARG `+argument+`$`).Match(containerfile) ||
			!strings.Contains(string(containerfile), "-X main."+variable+"=${"+argument+"}") || !variables[variable] {
			t.Errorf("the build argument %s of the Containerfile does not set main.%s", argument, variable)
		}
	}
}
