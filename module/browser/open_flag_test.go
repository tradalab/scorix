//go:build !windows && !android

package browser

import (
	"context"
	"path/filepath"
	"testing"
)

func TestFlagLikeTargetsNeverReachTheHelper(t *testing.T) {
	if err := openURL(context.Background(), "-a Calculator"); err == nil {
		t.Fatal("a URL starting with '-' was handed to the opener")
	}
	p, err := absPath("-R")
	if err != nil || !filepath.IsAbs(p) {
		t.Fatalf("absPath(-R) = %q, %v", p, err)
	}
	if _, err := absPath(""); err == nil {
		t.Fatal("empty path accepted")
	}
}
