package runner

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

type DocsOptions struct {
	Dir string
	// Topic is a scorix package such as "fault", "contract" for the proto options, or empty for the list.
	Topic  string
	Symbol string
	// JSONOut, when not nil, receives the result as one JSON document.
	JSONOut io.Writer
}

// DocsResult is documentation read from the scorix version the app builds with.
type DocsResult struct {
	Version string `json:"version"`
	Topic   string `json:"topic,omitempty"`
	Text    string `json:"text"`
}

func Docs(ctx context.Context, opt DocsOptions) error {
	res := &DocsResult{Topic: opt.Topic}
	err := docs(ctx, opt, res)
	if opt.JSONOut != nil {
		return EmitJSON(opt.JSONOut, "docs", res, err)
	}
	if err == nil {
		fmt.Print(res.Text)
	}
	return err
}

func docs(ctx context.Context, opt DocsOptions, res *DocsResult) error {
	root, err := filepath.Abs(firstNonEmpty(opt.Dir, "."))
	if err != nil {
		return err
	}
	run := func(args ...string) (string, error) {
		cmd := exec.CommandContext(ctx, "go", args...)
		cmd.Dir = root
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			return "", fmt.Errorf("go %s: %s", args[0], firstNonEmpty(strings.TrimSpace(stderr.String()), err.Error()))
		}
		return string(out), nil
	}
	found, err := run("list", "-m", "-f", "{{.Version}}\t{{if .Replace}}{{.Replace.Dir}}{{else}}{{.Dir}}{{end}}", modulePath)
	if err != nil {
		return UsageError(fmt.Errorf("%s builds with no scorix, so there is no version to document: %w", root, err))
	}
	version, dir, _ := strings.Cut(strings.TrimSpace(found), "\t")
	if dir == "" {
		return exitErrorf(ExitFailed, "failed", "scorix %s is not in the module cache; run `go mod download`", version)
	}
	res.Version = version

	topic := strings.Trim(strings.TrimPrefix(opt.Topic, modulePath), "/")
	switch {
	case topic == "contract":
		if opt.Symbol != "" {
			return UsageError(fmt.Errorf("contract is one file and takes no symbol, got %q", opt.Symbol))
		}
		b, err := os.ReadFile(filepath.Join(dir, "idl", "scorix", "v1", "annotations.proto"))
		res.Text = string(b)
		return err
	case topic == "":
		if opt.Symbol != "" {
			return UsageError(fmt.Errorf("symbol %q needs the package it is in", opt.Symbol))
		}
		list, err := run("list", "-e", "-f", "{{.ImportPath}}\t{{.Doc}}", modulePath+"/...")
		if err != nil {
			return err
		}
		var b strings.Builder
		b.WriteString("contract: the options of idl/app.proto, (scorix.v1.rpc) and the rest\n")
		for line := range strings.Lines(list) {
			path, doc, _ := strings.Cut(strings.TrimSpace(line), "\t")
			name := strings.TrimPrefix(path, modulePath+"/")
			if name == path || name == "cmd/scorix" || strings.Contains("/"+name+"/", "/internal/") {
				continue
			}
			b.WriteString(strings.TrimSuffix(name+": "+doc, ": ") + "\n")
		}
		res.Text = b.String()
		return nil
	case strings.HasPrefix(topic, "-") || strings.HasPrefix(opt.Symbol, "-"):
		return UsageError(fmt.Errorf("%q is no package or symbol", firstNonEmpty(opt.Symbol, topic)))
	}
	args := []string{"doc", modulePath + "/" + topic}
	if opt.Symbol != "" {
		args = append(args, opt.Symbol)
	}
	if res.Text, err = run(args...); err != nil {
		return UsageError(err)
	}
	return nil
}
