package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type CheckAllOptions struct {
	Dir  string
	Tags []string
	// JSONOut, when not nil, receives the result as one JSON document.
	JSONOut io.Writer
}

// CheckStep is one gate. Data is what the step's own command answers with, kept only when it failed.
type CheckStep struct {
	Name    string          `json:"name"`
	OK      bool            `json:"ok"`
	Skipped string          `json:"skipped,omitempty"`
	Seconds float64         `json:"seconds,omitempty"`
	Kind    string          `json:"kind,omitempty"`
	Error   string          `json:"error,omitempty"`
	Data    json.RawMessage `json:"data,omitempty"`
}

type CheckAllResult struct {
	Steps    []CheckStep `json:"steps"`
	Warnings []Finding   `json:"warnings,omitempty"`
}

// CheckAll runs validate, the drift checks, lint and test, and keeps going after a failure so one
// run names every gate that is red. It writes nothing but the embed directory.
func CheckAll(ctx context.Context, opt CheckAllOptions) error {
	res := &CheckAllResult{}
	err := checkAll(ctx, opt, res)
	if opt.JSONOut != nil {
		return EmitJSON(opt.JSONOut, "check", res, err)
	}
	return err
}

func checkAll(ctx context.Context, opt CheckAllOptions, res *CheckAllResult) error {
	if opt.Dir == "" {
		opt.Dir = "."
	}
	root, err := filepath.Abs(opt.Dir)
	if err != nil {
		return err
	}
	if _, err := os.Stat(filepath.Join(root, "scorix.yaml")); err != nil {
		return UsageError(fmt.Errorf("%s has no scorix.yaml, so there is no app to check; run it at the app's root or pass --dir", root))
	}

	unread, uncompiled := "", ""
	steps := []struct {
		name string
		skip *string
		run  func(out io.Writer) error
	}{
		{"validate", nil, func(out io.Writer) error { return Validate(ctx, ValidateOptions{Dir: root, JSONOut: out}) }},
		{"generate proto --check", &unread, func(out io.Writer) error {
			return GenerateProto(ctx, GenerateProtoOptions{Dir: root, Check: true, JSONOut: out})
		}},
		{"generate model --check", &unread, func(out io.Writer) error {
			return GenerateModel(ctx, GenerateModelOptions{Dir: root, Check: true, JSONOut: out})
		}},
		{"lint", nil, func(out io.Writer) error { return Lint(ctx, LintOptions{Dir: root, Tags: opt.Tags, JSONOut: out}) }},
		{"test", &uncompiled, func(out io.Writer) error { return Test(ctx, TestOptions{Dir: root, Tags: opt.Tags, JSONOut: out}) }},
	}

	tables := hasTables(root)
	var red []string
	var first *ExitError
	for _, s := range steps {
		if s.name == "generate model --check" && !tables {
			continue
		}
		if s.skip != nil && *s.skip != "" {
			res.Steps = append(res.Steps, CheckStep{Name: s.name, Skipped: *s.skip})
			continue
		}
		fmt.Printf("==> %s\n", s.name)
		step, exit, warnings := runCheckStep(s.name, s.run)
		res.Steps = append(res.Steps, step)
		res.Warnings = append(res.Warnings, warnings...)
		if step.OK {
			continue
		}
		red = append(red, s.name)
		if first == nil {
			first = &ExitError{Code: exit, Kind: step.Kind}
		}
		switch {
		case s.name == "validate":
			unread = "validate failed, so what it reads cannot be compared"
		case s.name == "lint" && uncompiledIn(step.Data):
			uncompiled = "the app does not compile; lint says where"
		}
	}
	printCheckSteps(res)
	if first == nil {
		return nil
	}
	first.Err = fmt.Errorf("%d of %d checks failed: %s", len(red), len(res.Steps), strings.Join(red, ", "))
	return first
}

func runCheckStep(name string, run func(io.Writer) error) (step CheckStep, exit int, warnings []Finding) {
	var out bytes.Buffer
	start := time.Now()
	err := run(&out)
	step = CheckStep{Name: name, OK: err == nil, Seconds: time.Since(start).Round(100 * time.Millisecond).Seconds(), Error: errText(err)}
	var doc struct {
		Exit int             `json:"exit"`
		Kind string          `json:"kind"`
		Data json.RawMessage `json:"data"`
	}
	_ = json.Unmarshal(out.Bytes(), &doc)
	step.Kind = doc.Kind
	if err != nil {
		step.Data = doc.Data
	}
	if name == "validate" && err == nil {
		var v ValidateResult
		_ = json.Unmarshal(doc.Data, &v)
		warnings = v.Findings
	}
	return step, doc.Exit, warnings
}

func uncompiledIn(data json.RawMessage) bool {
	var lint LintResult
	_ = json.Unmarshal(data, &lint)
	return lint.Uncompiled
}

func printCheckSteps(res *CheckAllResult) {
	fmt.Println()
	for _, s := range res.Steps {
		switch {
		case s.Skipped != "":
			fmt.Printf("  skip  %s: %s\n", s.Name, s.Skipped)
		case s.OK:
			fmt.Printf("  ok    %s (%.1fs)\n", s.Name, s.Seconds)
		default:
			fmt.Printf("  FAIL  %s: %s\n", s.Name, s.Error)
		}
	}
}
