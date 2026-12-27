package confirm

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReturnInTheDeleteQuestionMeansCancel(t *testing.T) {
	dir := t.TempDir()
	asked := filepath.Join(dir, "asked")
	if err := os.WriteFile(filepath.Join(dir, "zenity"), []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" > '"+asked+"'\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	if yes, err := Native(context.Background(), "question"); yes || err != nil {
		t.Fatalf("a refused dialog answered %v, %v", yes, err)
	}
	args, err := os.ReadFile(asked)
	if err != nil || !strings.Contains(string(args), "--default-cancel") {
		t.Fatalf("zenity got %q, %v", args, err)
	}
}
