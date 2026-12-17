package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/tradalab/scorix/idl"
	"github.com/tradalab/scorix/internal/cli/runner/dialect"
)

// Severity is what a caller branches on: error means generate cannot run, warn
// means it will run and produce something the author probably did not intend.
type Finding struct {
	Severity string `json:"severity"` // error | warn
	Source   string `json:"source"`   // manifest | proto | schema
	Path     string `json:"path,omitempty"`
	Message  string `json:"message"`
	Hint     string `json:"hint,omitempty"`
}

type ValidateResult struct {
	Proto    string    `json:"proto,omitempty"`
	Schema   string    `json:"schema,omitempty"`
	Services int       `json:"services"`
	Messages int       `json:"messages"`
	Tables   int       `json:"tables"`
	Findings []Finding `json:"findings,omitempty"`
}

type ValidateOptions struct {
	Dir     string
	JSONOut io.Writer // non-nil switches the result to one JSON document on this writer
	// Proto validates this one file instead of a project, for an idl repo with no scorix.yaml.
	Proto string
}

// Writes nothing. Every failure it reports used to surface somewhere else: as
// drift to commit, as a compiler error inside generated code, or as a green run
// that quietly produced nothing.
func Validate(ctx context.Context, opt ValidateOptions) error {
	res := &ValidateResult{}
	err := validateProject(opt, res)
	printFindings(res)
	if opt.JSONOut != nil {
		return EmitJSON(opt.JSONOut, "validate", res, err)
	}
	return err
}

func validateProject(opt ValidateOptions, res *ValidateResult) error {
	if opt.Proto != "" {
		return validateLoneProto(opt.Proto, res)
	}
	if opt.Dir == "" {
		opt.Dir = "."
	}
	root, err := filepath.Abs(opt.Dir)
	if err != nil {
		return err
	}

	add := func(sev, source, path, msg, hint string) {
		res.Findings = append(res.Findings, Finding{
			Severity: sev, Source: source, Path: path, Message: msg, Hint: hint,
		})
	}

	cfg, err := loadProjectConfig(filepath.Join(root, "scorix.yaml"))
	if err != nil {
		add("error", "manifest", "scorix.yaml", err.Error(), "run scorix init, or fix the manifest by hand")
		return finish(res)
	}
	if cfg.Shell != nil {
		if _, err := resolveShellKind(cfg.Shell.Type); err != nil {
			add("error", "manifest", "scorix.yaml", "shell: "+err.Error(), "shell.type names the frontend scorix init --shell scaffolded")
		}
	}

	if c := cfg.Package.apt(); c != nil {
		if _, err := readAptPublicKey(root, c); err != nil {
			add("error", "manifest", "scorix.yaml", err.Error(),
				"the .deb ships this key and every installed copy trusts only it: generate it once with gpg and commit the armored public half")
		}
	}

	protoRel := cfg.Proto
	if protoRel == "" {
		protoRel = DefaultProtoPath
	}
	res.Proto = protoRel
	if src, err := os.ReadFile(filepath.Join(root, protoRel)); cfg.Proto == "" && errors.Is(err, fs.ErrNotExist) {
		// An app without IPC, not a missing file; main.go may still expect a CLI or MCP.
		res.Proto = ""
		validateMCP(root, protoRel, cfg, protoFile{}, add)
		validateCLI(root, protoRel, cfg, protoFile{}, add)
	} else if err != nil {
		add("error", "proto", protoRel, err.Error(), "scorix.yaml proto: names this file")
	} else if pf, err := parseProto(string(src)); err != nil {
		add("error", "proto", protoRel, err.Error(), "")
	} else {
		res.Messages, res.Services = len(pf.Messages), len(pf.Services)
		lint(protoRel, pf, add)
		if res.Services == 0 {
			add("warn", "proto", protoRel, "no service declared, so no handler or client is generated",
				"declare a service, or drop the proto if this app has no IPC")
		}
		// Otherwise a proto validates clean and then fails to generate.
		if _, _, err := enrichProto(&pf); err != nil {
			add("error", "proto", protoRel, err.Error(), "")
		}
		validateMCP(root, protoRel, cfg, pf, add)
		validateCLI(root, protoRel, cfg, pf, add)
	}

	schemaRel := DefaultSchemaPath
	if cfg.Model != nil && cfg.Model.Schema != "" {
		schemaRel = cfg.Model.Schema
	}
	schemaAbs := filepath.Join(root, schemaRel)
	_, statErr := os.Stat(schemaAbs)
	// No model block plus no default schema is an app without tables, not a missing file.
	if cfg.Model == nil && errors.Is(statErr, fs.ErrNotExist) {
		return finish(res)
	}
	res.Schema = schemaRel
	if err := statErr; err != nil {
		add("error", "schema", schemaRel, err.Error(), "scorix.yaml model.schema names this file")
		return finish(res)
	}
	dialectName := ""
	if cfg.Model != nil {
		dialectName = cfg.Model.Dialect
	}
	d, err := dialect.New(dialectName)
	if err != nil {
		add("error", "manifest", "scorix.yaml", err.Error(), "model.dialect must be sqlite, mysql or postgres")
		return finish(res)
	}
	if cfg.Model != nil && cfg.Model.Migrations != "" {
		if _, _, err := resolveMigrationsPkg(root, cfg.Model.Migrations); err != nil {
			add("error", "manifest", "scorix.yaml", err.Error(),
				"model.migrations names a package exporting an embed.FS called FS and a Dir const")
		}
	}
	// The driver import lands in generated wiring, so a dialect the module does
	// not require turns a green generate into a build that cannot resolve it.
	if !moduleRequires(root, d.DriverImport()) {
		add("warn", "manifest", "go.mod",
			fmt.Sprintf("dialect %s generates an import of %s, which go.mod does not require", d.Name(), d.DriverImport()),
			"run go mod tidy after generate")
	}

	tables, err := parseSQLSchema(schemaAbs, d)
	if err != nil {
		add("error", "schema", schemaRel, err.Error(), "")
		return finish(res)
	}
	res.Tables = len(tables)
	// Silent before: the column keeps its name, loses the Insert hook that stamps
	// it, and the app writes rows with an empty timestamp nobody asked for.
	for _, t := range tables {
		for _, c := range t.Columns {
			if (c.Name == "created_at" || c.Name == "updated_at") && c.GoType != "time.Time" {
				add("warn", "schema", schemaRel,
					fmt.Sprintf("%s.%s is %s, which dialect %s maps to %s, so it is not stamped on insert",
						t.Name, c.Name, c.SQLType, d.Name(), c.GoType),
					"declare it as a timestamp type this dialect knows, or rename the column")
			}
		}
	}
	if res.Tables == 0 {
		add("warn", "schema", schemaRel, "no table declared, so generate model CLEARS the model wiring already in svc.go",
			"check the path and that the CREATE TABLE statements are not commented out")
	}
	return finish(res)
}

// Each of these generates and builds clean, then serves nothing.
func validateMCP(root, protoRel string, cfg *ProjectConfig, pf protoFile, add func(sev, source, path, msg, hint string)) {
	on := cfg.MCP != nil && cfg.MCP.Enabled
	tools := 0
	for _, svc := range pf.Services {
		for _, rpc := range svc.RPCs {
			if rpc.MCP {
				tools++
			}
		}
	}
	switch {
	case tools > 0 && !on:
		add("warn", "mcp", "scorix.yaml", fmt.Sprintf("%d rpc(s) are @mcp but mcp.enabled is off, so no client can reach them", tools),
			"set mcp.enabled: true in scorix.yaml when the tools should ship")
	case on && tools == 0:
		add("warn", "mcp", protoRel, "mcp.enabled is on but no rpc is @mcp, so the app serves nothing",
			"give each rpc to offer option (scorix.v1.mcp) = {}")
	}
	if !on {
		return
	}
	if src, err := os.ReadFile(filepath.Join(root, "main.go")); err == nil && !strings.Contains(string(src), "RunMCPProxy") {
		add("warn", "mcp", "main.go", "mcp.enabled is on but main.go never calls app.RunMCPProxy, so `<App> --mcp` exits on an unknown flag",
			"handle -mcp before app.New, as the scaffold's main.go does")
	}
}

func validateCLI(root, protoRel string, cfg *ProjectConfig, pf protoFile, add func(sev, source, path, msg, hint string)) {
	on := cfg.CLI != nil && cfg.CLI.Enabled
	commands := 0
	for _, svc := range pf.Services {
		for _, rpc := range svc.RPCs {
			if rpc.CLI {
				commands++
			}
		}
	}
	switch {
	case commands > 0 && !on:
		add("warn", "cli", "scorix.yaml", fmt.Sprintf("%d rpc(s) are @cli but cli.enabled is off, so the app has no command line", commands),
			"set cli.enabled: true in scorix.yaml when the commands should ship")
	case on && commands == 0:
		add("warn", "cli", protoRel, "cli.enabled is on but no rpc is @cli, so the command line offers nothing",
			"give each rpc to offer option (scorix.v1.cli) = {}")
	}
	if src, err := os.ReadFile(filepath.Join(root, "main.go")); on && err == nil && !strings.Contains(string(src), "RunCLI(") {
		add("warn", "cli", "main.go", "cli.enabled is on but main.go never calls app.RunCLI, so `<App> <command>` opens a window instead",
			"before flag.Parse: if app.IsCLI(os.Args[1:], handler.CLIWords) { os.Exit(app.RunCLI(manifest, os.Args[1:], setup, options)) }, options being what main passes app.New")
	}
	// main.go is written once, handler.go every time.
	if src, err := os.ReadFile(filepath.Join(root, "main.go")); err == nil && commands == 0 && strings.Contains(string(src), "handler.CLIWords") {
		add("warn", "cli", "main.go", "main.go uses handler.CLIWords but no rpc is @cli, so generate leaves it undefined and main.go stops compiling",
			"remove the app.IsCLI / app.RunCLI lines from main.go, or keep at least one @cli rpc")
	}
	// An app's own product.wxs from before the CLI ships no .com, silently.
	wxs := filepath.Join("installer", "windows", "product.wxs")
	if src, err := os.ReadFile(filepath.Join(root, wxs)); on && err == nil && !strings.Contains(string(src), "HasCLI") {
		add("warn", "cli", wxs, "cli.enabled is on but product.wxs predates the command line, so the MSI ships no <App>.com and puts nothing on PATH",
			"copy the CommandLine component and its ComponentRef from scorix's installer/windows/product.wxs template")
	}
}

// The findings are the whole command, and they used to exist only inside the
// --json document: a human got "1 problem(s)" and never learned which. Printing
// on stdout puts them on stderr under --json, like every other runner.
func printFindings(res *ValidateResult) {
	for _, f := range res.Findings {
		where := f.Source
		if f.Path != "" {
			where += " " + f.Path
		}
		fmt.Printf("  %-5s %s: %s\n", f.Severity, where, f.Message)
		if f.Hint != "" {
			fmt.Printf("        %s\n", f.Hint)
		}
	}
	if countErrors(res) == 0 {
		fmt.Printf("==> Validate passed: %d table(s), %d service(s), %d warning(s)\n",
			res.Tables, res.Services, len(res.Findings))
	}
}

// moduleRequires answers from go.mod alone so validate stays offline. A missing
// go.mod is not a finding here: the compiler says it better.
func moduleRequires(root, importPath string) bool {
	b, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil {
		return true
	}
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(strings.TrimPrefix(strings.TrimSpace(line), "require "))
		if len(f) < 2 || !strings.HasPrefix(f[1], "v") {
			continue
		}
		if importPath == f[0] || strings.HasPrefix(importPath, f[0]+"/") {
			return true
		}
	}
	return false
}

func lint(path string, pf protoFile, add func(sev, source, path, msg, hint string)) {
	for _, l := range idl.LintFile(pf) {
		add("warn", "aip", path, l.Where+" "+l.What, "https://google.aip.dev/"+strings.TrimPrefix(l.Rule, "aip-"))
	}
	var legacy []string
	for _, s := range pf.Services {
		for _, r := range s.RPCs {
			if len(r.Legacy) > 0 {
				legacy = append(legacy, s.Name+"."+r.Name+" "+strings.Join(r.Legacy, " "))
			}
		}
	}
	if len(legacy) > 0 {
		add("warn", "annotation", path, fmt.Sprintf("%d rpc(s) still annotate with a comment (%s)", len(legacy), strings.Join(legacy, ", ")),
			"run scorix fix to move each into its (scorix.v1.mcp), (scorix.v1.cli) or (scorix.v1.event) option")
	}
}

func validateLoneProto(path string, res *ValidateResult) error {
	add := func(sev, source, path, msg, hint string) {
		res.Findings = append(res.Findings, Finding{Severity: sev, Source: source, Path: path, Message: msg, Hint: hint})
	}
	res.Proto = path
	src, err := os.ReadFile(path)
	if err != nil {
		add("error", "proto", path, err.Error(), "")
		return finish(res)
	}
	pf, err := idl.Parse(filepath.Base(path), string(src))
	if err != nil {
		add("error", "proto", path, err.Error(), "")
		return finish(res)
	}
	res.Messages, res.Services = len(pf.Messages), len(pf.Services)
	lint(path, pf, add)
	return finish(res)
}

func finish(res *ValidateResult) error {
	for _, f := range res.Findings {
		if f.Severity == "error" {
			return &ExitError{Code: ExitFailed, Kind: "invalid", Err: fmt.Errorf("%d problem(s) in the codegen inputs", countErrors(res))}
		}
	}
	return nil
}

func countErrors(res *ValidateResult) int {
	n := 0
	for _, f := range res.Findings {
		if f.Severity == "error" {
			n++
		}
	}
	return n
}
