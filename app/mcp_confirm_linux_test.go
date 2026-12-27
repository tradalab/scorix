package app

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReturnInAnAgentsQuestionMeansDeny(t *testing.T) {
	dir := t.TempDir()
	asked := filepath.Join(dir, "asked")
	if err := os.WriteFile(filepath.Join(dir, "zenity"), []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" > '"+asked+"'\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	if mcpConfirm(context.Background(), "App", "question") {
		t.Fatal("a refused dialog allowed the call")
	}
	args, err := os.ReadFile(asked)
	if err != nil || !strings.Contains(string(args), "--default-cancel") {
		t.Fatalf("zenity got %q, %v", args, err)
	}
}
