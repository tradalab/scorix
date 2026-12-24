//go:build !windows && !android

package browser

import (
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"runtime"
)

func openURL(_ context.Context, url string) error {
	switch runtime.GOOS {
	case "darwin":
		return start(exec.Command("open", url))
	case "linux":
		return start(exec.Command("xdg-open", url))
	}
	return fmt.Errorf("unsupported platform")
}

func reveal(path string) error {
	if runtime.GOOS == "darwin" {
		return start(exec.Command("open", "-R", path)) // reveal in Finder, selected
	}
	return start(exec.Command("xdg-open", filepath.Dir(path)))
}

func openPath(path string) error {
	if runtime.GOOS == "darwin" {
		return start(exec.Command("open", path))
	}
	return start(exec.Command("xdg-open", path))
}

// start launches a helper and reaps it in the background: open and xdg-open exit
// as soon as they have handed off, and one never waited for stays a zombie for
// the life of the app.
func start(cmd *exec.Cmd) error {
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}
