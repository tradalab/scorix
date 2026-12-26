package runner

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"strings"

	"github.com/tradalab/scorix/internal/cli/template"
	"golang.org/x/mod/module"
	"golang.org/x/mod/semver"
)

type InitOptions struct {
	Name    string
	Dir     string
	Shell   string
	NoKeys  bool
	KeysDir string
	JSONOut io.Writer // non-nil switches the result to one JSON document on this writer
}

type InitResult struct {
	Name        string    `json:"name,omitempty"`
	Dir         string    `json:"dir,omitempty"`
	Shell       string    `json:"shell,omitempty"`
	UpgradeCode string    `json:"upgrade_code,omitempty"`
	Keys        *InitKeys `json:"keys,omitempty"`
}

func Init(ctx context.Context, opt InitOptions) error {
	res := &InitResult{}
	err := initProject(ctx, opt, res)
	if opt.JSONOut != nil {
		return EmitJSON(opt.JSONOut, "init", res, err)
	}
	return err
}

func initProject(ctx context.Context, opt InitOptions, res *InitResult) error {
	if opt.Name == "" {
		cwd, _ := os.Getwd()
		opt.Name = filepath.Base(cwd)
	}
	if opt.Dir == "" {
		opt.Dir = "."
	}

	root, err := filepath.Abs(opt.Dir)
	if err != nil {
		return err
	}
	res.Name, res.Dir = opt.Name, root

	fmt.Printf("==> Initializing Scorix project in %s\n", root)

	shell, err := resolveShellKind(opt.Shell)
	if err != nil {
		return err
	}
	res.Shell = shell.Name

	if !fileExists(filepath.Join(root, "go.mod")) {
		if err := module.CheckImportPath(opt.Name); err != nil {
			return fmt.Errorf("the app name is also its Go module path: %w", err)
		}
	}

	data := projectTemplateData(opt.Name, shell.Name)
	if !fileExists(filepath.Join(root, "scorix.yaml")) {
		if err := addInitIdentity(ctx, opt, root, data, res); err != nil {
			return err
		}
	}

	if err := writeTemplateFS("static/project", root, data); err != nil {
		return err
	}

	if _, err := writeGeneratedFile(agentSkillFile(root)); err != nil {
		return err
	}

	if err := res.Keys.writeAptPublic(root); err != nil {
		return err
	}
	res.Keys.print(os.Stdout)

	pinnedAs := ""

	fmt.Printf("==> Initializing %s shell...\n", shell.Name)
	shellDir := filepath.Join(root, "shell")
	if err := writeTemplateFS(template.ScaffoldDir+"/"+shell.Name, shellDir, data); err != nil {
		return err
	}
	if shellClient(root) != handWiredClient {
		if _, err := writeGeneratedFile(runtimeClientFile(root)); err != nil {
			return err
		}
	}

	if _, err := os.Stat(filepath.Join(root, "go.mod")); os.IsNotExist(err) {
		fmt.Println("==> Running go mod init...")
		cmd := exec.CommandContext(ctx, "go", "mod", "init", opt.Name)
		cmd.Dir = root
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("go mod init: %w", err)
		}

		fmt.Println("==> Adding scorix dependency...")

		pinnedAs = scorixPinVersion(Version().Version, builtFromCheckout())
		e1 := exec.CommandContext(ctx, "go", scorixRequireArgs(pinnedAs)...)
		e1.Dir = root
		e1.Stderr = os.Stderr
		if err := e1.Run(); err != nil {
			return fmt.Errorf("pin scorix: %w", err)
		}

		// Only add a replace directive if a sibling scorix checkout exists (monorepo layout).
		scorixCheckout := filepath.Join(filepath.Dir(root), "scorix")
		if _, err := os.Stat(filepath.Join(scorixCheckout, "go.mod")); err == nil {
			rel, err := filepath.Rel(root, scorixCheckout)
			if err != nil || rel == "" {
				rel = "../scorix"
			}
			rel = filepath.ToSlash(rel)
			fmt.Printf("==> Detected monorepo layout - replacing scorix with %s\n", rel)
			e2 := exec.CommandContext(ctx, "go", "mod", "edit", "-replace", "github.com/tradalab/scorix="+rel)
			e2.Dir = root
			e2.Stderr = os.Stderr
			if err := e2.Run(); err != nil {
				return fmt.Errorf("go mod edit -replace scorix: %w", err)
			}
		}
	}

	var incomplete []string

	fmt.Println("==> Running initial scorix generate proto...")
	if err := GenerateProto(ctx, GenerateProtoOptions{
		Dir:   root,
		Proto: filepath.Join(root, "idl", "app.proto"),
		Force: true,
	}); err != nil {
		fmt.Printf("warning: initial generate proto failed: %v\n", err)
		incomplete = append(incomplete, "handlers and types are missing: run `scorix generate proto`")
	}

	if err := GenerateModel(ctx, GenerateModelOptions{Dir: root}); err != nil {
		fmt.Printf("warning: initial generate model failed: %v\n", err)
		incomplete = append(incomplete, "models are missing: run `scorix generate model`")
	}

	fmt.Println("==> Running go mod tidy...")
	t := exec.CommandContext(ctx, "go", "mod", "tidy")
	t.Dir = root
	t.Stdout = os.Stdout
	t.Stderr = os.Stderr
	if err := t.Run(); err != nil {
		fmt.Printf("warning: go mod tidy failed: %v\n", err)
		reason := "modules did not resolve: run `go mod tidy`"
		if pinnedAs != "" {
			reason = fmt.Sprintf("go.mod requires github.com/tradalab/scorix@%s and it did not resolve: run `go mod tidy`", pinnedAs)
		}
		incomplete = append(incomplete, reason)
	}

	shellDir = filepath.Join(root, "shell")
	if _, err := os.Stat(filepath.Join(shellDir, "package.json")); err == nil {
		fmt.Println("==> Installing shell dependencies (pnpm install)...")
		pnpm := exec.CommandContext(ctx, "pnpm", "install")
		pnpm.Dir = shellDir
		pnpm.Stdout = os.Stdout
		pnpm.Stderr = os.Stderr
		if err := pnpm.Run(); err != nil {
			fmt.Printf("warning: pnpm install failed: %v\n", err)
			incomplete = append(incomplete, "shell has no node_modules: run `pnpm install` in shell/")
		}
	}

	if len(incomplete) > 0 {
		return &ExitError{Code: ExitFailed, Kind: "incomplete",
			Err: fmt.Errorf("scaffold written to %s but not usable yet - %s", root, strings.Join(incomplete, "; "))}
	}

	fmt.Println("\nSuccess!")

	return nil
}

func projectTemplateData(name, shell string) map[string]string {
	return map[string]string{
		"Name":       name,
		"Package":    strings.ToLower(name),
		"Shell":      shell,
		"Identifier": "com.example." + name,
		"Version":    "1.0.0",
	}
}

// scorixPinVersion pins only a version known to resolve: a tag, or the pseudo-version `go install
// <module>@<ref>` just fetched (`scorix upgrade main`). A build inside a checkout carries a
// pseudo-version too, for a commit that may never have been pushed, and "+dirty" matches no revision.
func scorixPinVersion(cliVersion string, fromCheckout bool) string {
	if !semver.IsValid(cliVersion) || semver.Build(cliVersion) != "" {
		return "latest"
	}
	if fromCheckout && module.IsPseudoVersion(cliVersion) {
		return "latest"
	}
	return cliVersion
}

// `go install <module>@<ref>` builds from the module cache, which stamps no vcs.* settings.
func builtFromCheckout() bool {
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		return false
	}
	for _, s := range bi.Settings {
		if s.Key == "vcs.revision" {
			return true
		}
	}
	return false
}

func scorixRequireArgs(pin string) []string {
	// `go mod edit` writes without the network but needs a concrete version;
	// "latest" is a query, so it has to go through `go get`.
	if pin != "latest" {
		return []string{"mod", "edit", "-require", "github.com/tradalab/scorix@" + pin}
	}
	return []string{"get", "github.com/tradalab/scorix@latest"}
}
