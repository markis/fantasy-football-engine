package main

import (
	"path/filepath"
	"testing"
)

func TestRunTradesBackfillExitCodeWithoutConfig(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing.yaml")
	if code := runTradesBackfill([]string{"-config", missing, "-weeks", "2"}); code != 1 {
		t.Errorf("exit code %d, want 1", code)
	}
}
