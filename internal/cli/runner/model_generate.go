package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"go/format"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/tradalab/scorix/internal/cli/runner/dialect"
	"github.com/tradalab/scorix/internal/cli/template"
	"golang.org/x/mod/modfile"
	"gopkg.in/yaml.v3"
)

type ProjectConfig struct {
	Name    string         `yaml:"name"`
	Proto   string         `yaml:"proto"`
	Shell   *ShellConfig   `yaml:"shell"`
	Model   *ModelConfig   `yaml:"model"`
	Build   *BuildConfig   `yaml:"build"`
	Package *PackageConfig `yaml:"package"`
	Dev     *DevConfig     `yaml:"dev"`
	Check   *CheckConfig   `yaml:"check"`
	App     *AppManifest   `yaml:"app"`
	MCP     *MCPManifest   `yaml:"mcp"`
	CLI     *CLIManifest   `yaml:"cli"`
	Android *AndroidConfig `yaml:"android"`
	Modules map[string]any `yaml:"modules"`
}

// Read only to warn when the switch and the proto disagree; the app decides.
type MCPManifest struct {
	Enabled bool `yaml:"enabled"`
}

// Read only to warn, as for mcp.
type CLIManifest struct {
	Enabled bool `yaml:"enabled"`
}

// Only the two keys the data dir is derived from. The `app:` block holds the
// runtime manifest and the app reads the rest of it itself; declaring more here
// would be a second reader of fields nothing in the CLI acts on.
type AppManifest struct {
	Name       string `yaml:"name"`
	Identifier string `yaml:"identifier"`
}

type ShellConfig struct {
	// `dir` and `dist` sit in the block too, but nothing reads them: do not declare them.
	Type string `yaml:"type"`
}

type DevConfig struct {
	Port      int   `yaml:"port"`
	HotReload *bool `yaml:"hot_reload"` // nil = on; false turns the Go watcher off
}

type ModelConfig struct {
	Schema  string `yaml:"schema"`
	Dialect string `yaml:"dialect"` // sqlite | mysql | postgres
	// Migrations names a package holding goose files (an embed.FS called FS and a
	// Dir const). Declaring it swaps the generated wiring to WithMigrations:
	// replaying schema.sql cannot add a column to a table that already exists.
	Migrations string `yaml:"migrations"`
}

type BuildConfig struct {
	Tags []string `yaml:"tags"`
}

// What `scorix test` and `scorix lint` add to the baseline. Declared per app so
// one shared command covers every repo; a per-repo build script meant a green
// run described a different check each time.
type CheckConfig struct {
	Test *TestCheckConfig `yaml:"test"`
	Lint *LintCheckConfig `yaml:"lint"`
}

type TestCheckConfig struct {
	Race bool `yaml:"race"`
	// Script names, not command lines: nothing goes through a shell, so there is
	// no quoting that behaves differently on Windows.
	Scripts []string `yaml:"scripts"`
}

type LintCheckConfig struct {
	// nil means ON: silence gets the check, opting out has to be written down.
	Typecheck *bool    `yaml:"typecheck"`
	Scripts   []string `yaml:"scripts"`
}

func (c *CheckConfig) TypecheckEnabled() bool {
	if c == nil || c.Lint == nil || c.Lint.Typecheck == nil {
		return true
	}
	return *c.Lint.Typecheck
}

func (c *CheckConfig) testCheck() TestCheckConfig {
	if c == nil || c.Test == nil {
		return TestCheckConfig{}
	}
	return *c.Test
}

func (c *CheckConfig) lintScripts() []string {
	if c == nil || c.Lint == nil {
		return nil
	}
	return c.Lint.Scripts
}

// Absent is a choice and the defaults apply; present but unparseable is a broken file,
// and falling back to the defaults would read a proto the app never named.
func loadOptionalProjectConfig(path string) (*ProjectConfig, error) {
	cfg, err := loadProjectConfig(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("load scorix.yaml: %w", err)
	}
	return cfg, nil
}

func loadProjectConfig(path string) (*ProjectConfig, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var cfg ProjectConfig
	if err := yaml.Unmarshal(b, &cfg); err != nil {
		return nil, err
	}
	return &cfg, nil
}

func GenerateModel(ctx context.Context, opt GenerateModelOptions) error {
	res := &GenerateResult{Check: opt.Check, Regen: "scorix generate model"}
	err := generateModel(ctx, opt, res)
	if opt.JSONOut != nil {
		return EmitJSON(opt.JSONOut, "generate model", res, err)
	}
	return err
}

// Moving the schema leaves the old schema_gen.go behind, still embedding a file
// that is gone: that package stops compiling, and no scorix command says a word
// about it - `--check` and `validate` both pass. Name it here, where the move is
// the visible event.
func refuseOrphanSchemaGen(root, schemaDir string) error {
	var stale string
	// Fail closed: this guard is the only thing that reports a stale file.
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			switch info.Name() {
			case ".git", ".scorix", "node_modules", "shell":
				return filepath.SkipDir
			}
			return nil
		}
		dir := filepath.Dir(path)
		if info.Name() != "schema_gen.go" || dir == schemaDir {
			return nil
		}
		if _, statErr := os.Stat(filepath.Join(dir, "schema.sql")); statErr == nil {
			return nil
		}
		rel, relErr := filepath.Rel(root, path)
		if relErr != nil {
			rel = path
		}
		if stale != "" {
			stale += ", "
		}
		stale += filepath.ToSlash(rel)
		return nil
	})
	if err != nil {
		return fmt.Errorf("scan %s for a stale schema_gen.go: %w", root, err)
	}
	if stale == "" {
		return nil
	}
	return fmt.Errorf("%s still embeds a schema.sql that is gone - delete it. The schema now lives in %s/, and nothing else will tell you: --check and validate keep passing while that package stops compiling",
		stale, filepath.Base(schemaDir))
}

func generateModel(ctx context.Context, opt GenerateModelOptions, res *GenerateResult) error {
	// Same defaulting as generateProto: a caller that is not cobra (scorix mcp)
	// passes the zero value, and an empty path read as a real one only fails
	// once it tries to open the project root as a file.
	if opt.Schema == "" {
		opt.Schema = DefaultSchemaPath
	}
	if opt.Dir == "" {
		opt.Dir = "."
	}

	root, err := filepath.Abs(opt.Dir)
	if err != nil {
		return err
	}

	cfg, err := loadProjectConfig(filepath.Join(root, "scorix.yaml"))
	if err != nil {
		return fmt.Errorf("load scorix.yaml: %w", err)
	}

	schemaPath := opt.Schema
	if schemaPath == DefaultSchemaPath { // default
		if cfg.Model != nil && cfg.Model.Schema != "" {
			schemaPath = cfg.Model.Schema
		}
	}

	schemaAbs := schemaPath
	if !filepath.IsAbs(schemaAbs) {
		schemaAbs = filepath.Join(root, schemaPath)
	}

	// --dialect flag overrides scorix.yaml; both empty -> sqlite.
	dialectName := opt.Dialect
	if dialectName == "" && cfg.Model != nil {
		dialectName = cfg.Model.Dialect
	}
	d, err := dialect.New(dialectName)
	if err != nil {
		return fmt.Errorf("resolve dialect: %w", err)
	}
	if d.Name() != "sqlite" {
		// No app validates these dialects end-to-end yet (all are SQLite).
		fmt.Printf("warning: dialect %q is EXPERIMENTAL - no app validates it end-to-end yet; review generated SQL carefully\n", d.Name())
	}

	fmt.Printf("==> Parsing schema from %s (dialect: %s)\n", schemaPath, d.Name())
	tables, err := parseSQLSchema(schemaAbs, d)
	if err != nil {
		return fmt.Errorf("parse schema: %w", err)
	}

	// schema_gen.go must live next to schema.sql - //go:embed only resolves
	// siblings/descendants.
	schemaDir := filepath.Dir(schemaAbs)
	if schemaDir == root {
		return fmt.Errorf(
			"schema.sql at project root is not supported - the root package is typically `main` which cannot be imported.\n"+
				"Move %s into a subdirectory (recommended: idl/schema.sql) and update scorix.yaml model.schema accordingly",
			schemaPath)
	}
	if err := refuseOrphanSchemaGen(root, schemaDir); err != nil {
		return err
	}
	schemaPkgName := sanitisePackageName(filepath.Base(schemaDir))
	relSchemaDir, err := filepath.Rel(root, schemaDir)
	if err != nil {
		return fmt.Errorf("resolve schema dir relative to project root: %w", err)
	}
	modPath := cfg.Name
	if declared, err := readModulePath(filepath.Join(root, "go.mod")); err == nil {
		modPath = declared
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	schemaPkgImport := modPath + "/" + filepath.ToSlash(relSchemaDir)

	// An app with installs in the field declares model.migrations and gets goose
	// wiring instead of a schema replay, which cannot add a column to a table
	// that already exists.
	var migrationsPkgName, migrationsPkgImport string
	if cfg.Model != nil && cfg.Model.Migrations != "" {
		rel, name, err := resolveMigrationsPkg(root, cfg.Model.Migrations)
		if err != nil {
			return err
		}
		migrationsPkgName, migrationsPkgImport = name, modPath+"/"+rel
	}

	for _, t := range tables {
		if err := validateTableForCodegen(t); err != nil {
			return fmt.Errorf("table %q: %w", t.Name, err)
		}
	}

	var drifted []DriftItem

	if len(tables) == 0 {
		fmt.Println("No tables found in schema. Clearing generated model entries from svc.go.")
	} else {
		modelDir := filepath.Join(root, "internal", "model")
		if err := os.MkdirAll(modelDir, 0o755); err != nil {
			return err
		}

		// Pass 1: render all; abort before any write if one fails.
		type labelled struct {
			file  generatedFile
			label string
		}
		var pending []labelled

		for _, table := range tables {
			if opt.Check {
				fmt.Printf("    Checking model for table: %s\n", table.Name)
			} else {
				fmt.Printf("    Generating model for table: %s\n", table.Name)
			}

			data := modelTemplateData{
				Module:  modPath,
				Package: "model",
				Dialect: d,
				Table:   table,
				SQL:     buildSQL(table, d),
			}

			// model.go - interface + hand-edited methods; created once, opt.Force overwrites.
			modelFile := filepath.Join(modelDir, fmt.Sprintf("%s_model.go", table.TableName))
			pending = append(pending, labelled{
				file: generatedFile{
					Path:     modelFile,
					Template: mustRead(template.GoModel),
					Data:     data,
					Go:       true,
					Force:    opt.Force,
				},
				label: fmt.Sprintf("%s_model.go", table.TableName),
			})

			// model_gen.go - CRUD + struct, always regenerated.
			modelGenFile := filepath.Join(modelDir, fmt.Sprintf("%s_model_gen.go", table.TableName))
			pending = append(pending, labelled{
				file: generatedFile{
					Path:     modelGenFile,
					Template: mustRead(template.GoModelGen),
					Data:     data,
					Go:       true,
					Force:    true,
				},
				label: fmt.Sprintf("%s_model_gen.go", table.TableName),
			})
		}

		// schema_gen.go uses //go:embed so schema.sql stays as native SQL.
		schemaGenFile := filepath.Join(schemaDir, "schema_gen.go")
		pending = append(pending, labelled{
			file: generatedFile{
				Path:     schemaGenFile,
				Template: mustRead(template.GoSchemaGen),
				Data: schemaTemplateData{
					Package:    schemaPkgName,
					SchemaFile: filepath.Base(schemaAbs),
				},
				Go:    true,
				Force: true,
			},
			label: fmt.Sprintf("%s/schema_gen.go", filepath.ToSlash(relSchemaDir)),
		})

		staged := make([]stagedFile, 0, len(pending))
		labels := make([]string, 0, len(pending))
		for _, p := range pending {
			s, err := renderGeneratedFile(p.file)
			if err != nil {
				return err
			}
			staged = append(staged, s)
			labels = append(labels, p.label)
		}

		if opt.Check {
			res.Files += len(staged)
			for _, s := range staged {
				reason, err := driftOf(s)
				if err != nil {
					return err
				}
				if reason != "" {
					drifted = append(drifted, driftLabel(root, s.Path, reason))
				}
			}
		} else {
			for i, s := range staged {
				if err := commitStagedFile(s); err != nil {
					return err
				}
				res.Files++
				switch s.Action {
				case "created":
					res.Created++
				case "updated":
					res.Updated++
				case "skipped":
					res.Skipped++
				case "unchanged":
					res.Unchanged++
				}
				if s.Action == "created" || s.Action == "updated" {
					fmt.Printf("      %s: %s\n", s.Action, labels[i])
				}
			}

			// Drop legacy internal/model/schema_gen.go to avoid duplicate SchemaSQL across packages.
			legacyPath := filepath.Join(modelDir, "schema_gen.go")
			if legacyPath != schemaGenFile {
				switch err := os.Remove(legacyPath); {
				case err == nil:
					fmt.Printf("      removed legacy: internal/model/schema_gen.go\n")
				case !errors.Is(err, fs.ErrNotExist):
					// Not fatal - the orphan guard refuses the next run - but not silent.
					fmt.Printf("      note: could not remove legacy internal/model/schema_gen.go (%v) - delete it by hand\n", err)
				}
			}
		}
	}

	if opt.Check {
		svcPath, svcNew, err := renderServiceContext(root, modPath, tables, schemaPkgImport, schemaPkgName, migrationsPkgImport, migrationsPkgName, d)
		if err != nil {
			return fmt.Errorf("render service context: %w", err)
		}
		svcDisk, err := os.ReadFile(svcPath)
		if err != nil {
			return err
		}
		res.Files++ // the service-context markers are checked too, so files must cover them
		if !bytes.Equal(normalizeNewlines(svcDisk), normalizeNewlines(svcNew)) {
			drifted = append(drifted, driftLabel(root, svcPath, "model markers out of date"))
		}
		res.Drift = drifted
		return reportDrift(root, "scorix generate model", drifted)
	}

	patched, err := patchServiceContext(root, modPath, tables, schemaPkgImport, schemaPkgName, migrationsPkgImport, migrationsPkgName, d)
	if err != nil {
		return fmt.Errorf("patch service context: %w", err)
	}
	// Counted under --check too, or one project reports two different totals.
	res.Files++
	if patched {
		res.Updated++
		fmt.Println("==> Patched internal/svc/service_context.go")
	} else {
		res.Unchanged++
	}

	// dsn is NOT written here: the module reads modules.sqlx / SCORIX_MODULE_SQLX_DSN
	// at runtime - one source, no drift.

	cmd := exec.CommandContext(ctx, "go", "fmt", "./...")
	cmd.Dir = root
	if err := cmd.Run(); err != nil {
		fmt.Printf("warning: go fmt ./... failed: %v\n", err)
	}

	fmt.Printf("==> Model generation complete! (created: %d, updated: %d, unchanged: %d, skipped: %d)\n",
		res.Created, res.Updated, res.Unchanged, res.Skipped)
	return nil
}

const (
	markerImports = "scorix:model:imports"
	markerFields  = "scorix:model:fields"
	markerInit    = "scorix:model:init"
	markerAssigns = "scorix:model:assigns"
)

// Reports whether it wrote: the file is hand-edited around its marker zones.
func patchServiceContext(root, moduleName string, tables []sqlTable, schemaPkgImport, schemaPkgName, migrationsPkgImport, migrationsPkgName string, d dialect.Dialect) (bool, error) {
	svcPath, content, err := renderServiceContext(root, moduleName, tables, schemaPkgImport, schemaPkgName, migrationsPkgImport, migrationsPkgName, d)
	if err != nil {
		return false, err
	}
	if disk, err := os.ReadFile(svcPath); err == nil && bytes.Equal(normalizeNewlines(disk), normalizeNewlines(content)) {
		return false, nil
	}
	return true, os.WriteFile(svcPath, content, 0o644)
}

const authModule = "github.com/tradalab/scorix/auth"

func requiresAuthModule(root string) bool {
	b, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil {
		return false
	}
	f, err := modfile.ParseLax("go.mod", b, nil)
	if err != nil {
		return false
	}
	for _, r := range f.Require {
		if r.Mod.Path == authModule {
			return true
		}
	}
	return false
}

// renderServiceContext does not write, so --check can diff the result against disk.
func renderServiceContext(root, moduleName string, tables []sqlTable, schemaPkgImport, schemaPkgName, migrationsPkgImport, migrationsPkgName string, d dialect.Dialect) (string, []byte, error) {
	svcPath := filepath.Join(root, "internal", "svc", "service_context.go")
	b, err := os.ReadFile(svcPath)
	if err != nil {
		return "", nil, err
	}
	content := ensureMarkers(string(b))

	var imports, fields, init, assigns string
	if len(tables) > 0 {
		wireAuth := requiresAuthModule(root) && !strings.Contains(replaceBetweenMarkers(content, markerInit, ""), "a.UseAuth(")
		importLines := []string{
			"	\"github.com/jmoiron/sqlx\"",
			"	_ " + strconv.Quote(d.DriverImport()),
			"	scorixsqlx \"github.com/tradalab/scorix/module/sqlx\"",
			"	" + strconv.Quote(moduleName+"/internal/model"),
			"	" + strconv.Quote(dbPkgImport(schemaPkgImport, migrationsPkgImport)),
		}
		if wireAuth {
			importLines = append(importLines, "	"+strconv.Quote(authModule), "	"+strconv.Quote(authModule+"/identity/sqlstore/provider"))
		}
		outside := replaceBetweenMarkers(content, markerImports, "")
		var kept []string
		for _, line := range importLines {
			path := line[strings.IndexByte(line, '"'):]
			if !strings.Contains(outside, path) {
				kept = append(kept, line)
			}
		}
		imports = strings.Join(kept, "\n")

		var fieldLines, assignLines []string
		for _, t := range tables {
			fieldLines = append(fieldLines, fmt.Sprintf("\t%sModel model.%sModel", t.GoName, t.GoName))
			// sqlxMod.Conn (no parens): bound method value, defers connection until OnLoad opens the DB.
			assignLines = append(assignLines, fmt.Sprintf("\t\t%sModel: model.New%sModel(sqlxMod.Conn),", t.GoName, t.GoName))
		}
		fields = strings.Join(fieldLines, "\n")
		assigns = strings.Join(assignLines, "\n")

		// No SetModuleConfig: the module self-defaults to sqlite/app.dat; override the
		// DSN via modules.sqlx or SCORIX_MODULE_SQLX_DSN at runtime - no rebuild.
		source := fmt.Sprintf("scorixsqlx.WithSchema(%s.SchemaSQL)", schemaPkgName)
		if migrationsPkgName != "" {
			source = fmt.Sprintf("scorixsqlx.WithMigrations(%s.FS, %s.Dir)", migrationsPkgName, migrationsPkgName)
		}
		init = fmt.Sprintf(
			"\tsqlxMod := scorixsqlx.New(%[1]s, scorixsqlx.WithDriver(%[2]q))\n"+
				"\tsqlxMod.RegisterDriver(%[2]q, func(dsn string) (*sqlx.DB, error) { return sqlx.Connect(%[2]q, dsn) })\n"+
				"\ta.Module(sqlxMod)",
			source, d.DriverName(),
		)
		if wireAuth {
			init += fmt.Sprintf("\n\ta.UseAuth(auth.New(auth.Options{Store: provider.New(sqlxMod.SQL, %q)}))", d.DriverName())
		}
	}

	content = replaceBetweenMarkers(content, markerImports, imports)
	content = replaceBetweenMarkers(content, markerFields, fields)
	content = replaceBetweenMarkers(content, markerInit, init)
	content = replaceBetweenMarkers(content, markerAssigns, assigns)

	// gofmt so --check diffs against the formatted bytes; raw on parse error.
	if formatted, err := format.Source([]byte(content)); err == nil {
		return svcPath, formatted, nil
	}
	return svcPath, []byte(content), nil
}

// validateTableForCodegen rejects table shapes the generator would emit
// broken SQL for (composite PK, empty SET clause).
func validateTableForCodegen(t sqlTable) error {
	if len(t.PKSqlNames) == 0 {
		return fmt.Errorf("no primary key detected. Declare a PRIMARY KEY column so FindOne/Update/Delete can target rows")
	}
	if len(t.PKSqlNames) > 1 {
		return fmt.Errorf(
			"composite primary key (%s) is not yet supported by codegen. "+
				"Split into a surrogate `id` PK + UNIQUE(...) constraint",
			strings.Join(t.PKSqlNames, ", "))
	}
	var updatable int
	for _, c := range t.Columns {
		if c.IsPrimary {
			continue
		}
		switch c.Name {
		case "created_at", "updated_at", "deleted_at":
			continue
		}
		updatable++
	}
	if updatable == 0 {
		return fmt.Errorf(
			"no updatable columns (table only has PK + auto-managed timestamps). " +
				"Add at least one payload column or drop the table from the schema if it's truly read-only")
	}
	return nil
}

// sanitisePackageName falls back to "schema" when the directory name yields
// nothing valid (dots, dashes, leading digits dropped).
func sanitisePackageName(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	for i, r := range s {
		switch {
		case r >= 'a' && r <= 'z':
			b.WriteRune(r)
		case r >= '0' && r <= '9' && i > 0:
			b.WriteRune(r)
		case r == '_':
			b.WriteRune(r)
		}
	}
	out := b.String()
	if out == "" {
		return "schema"
	}
	return out
}

// ensureMarkers injects scorix:model markers into legacy svc.go files
// generated before markers existed.
func ensureMarkers(content string) string {
	if !strings.Contains(content, markerImports+":start") {
		content = strings.Replace(content, "import (",
			"import (\n\t// "+markerImports+":start\n\t// "+markerImports+":end", 1)
	}
	if !strings.Contains(content, markerFields+":start") {
		// Anchor on the column-0 `}`; `.*?` (not `[^}]*?`) so an inline struct field's
		// brace doesn't truncate the match.
		re := regexp.MustCompile(`(?s)(type ServiceContext struct \{.*?)\n\}`)
		content = re.ReplaceAllString(content,
			"${1}\n\t// "+markerFields+":start\n\t// "+markerFields+":end\n}")
	}
	if !strings.Contains(content, markerInit+":start") {
		// `.*?` (not `[^)]+`) so a param type containing `)` (e.g. `fn func()`) doesn't truncate.
		re := regexp.MustCompile(`(?s)(func NewServiceContext\(.*?\) \*ServiceContext \{)`)
		content = re.ReplaceAllString(content,
			"${1}\n\t// "+markerInit+":start\n\t// "+markerInit+":end")
	}
	if !strings.Contains(content, markerAssigns+":start") {
		// Anchor on `\n\t}\n}` (literal + func close) so nested braces like
		// `&config.Config{...}` don't fool us.
		re := regexp.MustCompile(`(?s)(return &ServiceContext\{.*?)\n\t\}\n\}`)
		content = re.ReplaceAllString(content,
			"${1}\n\t\t// "+markerAssigns+":start\n\t\t// "+markerAssigns+":end\n\t}\n}")
	}
	return content
}

func replaceBetweenMarkers(content, marker, replacement string) string {
	startMarker := "// " + marker + ":start"
	endMarker := "// " + marker + ":end"
	re := regexp.MustCompile(`(?s)([ \t]*` + regexp.QuoteMeta(startMarker) + `\n)(?:.*?)([ \t]*` + regexp.QuoteMeta(endMarker) + `)`)
	if !re.MatchString(content) {
		return content
	}
	if strings.TrimSpace(replacement) == "" {
		return re.ReplaceAllString(content, "${1}${2}")
	}
	return re.ReplaceAllString(content, "${1}"+replacement+"\n${2}")
}

// resolveMigrationsPkg reads the package clause rather than guessing it from the
// folder name, and cleans the path before it becomes an import: "./internal/x"
// used to render as "app/./internal/x", which generate reported as a success and
// the compiler rejected.
func resolveMigrationsPkg(root, declared string) (rel, name string, err error) {
	rel = path.Clean(filepath.ToSlash(strings.TrimSpace(declared)))
	if rel == "." || rel == ".." || strings.HasPrefix(rel, "../") || strings.HasPrefix(rel, "/") || filepath.IsAbs(declared) {
		return "", "", fmt.Errorf("model.migrations %q must name a directory inside the module", declared)
	}
	dir := filepath.Join(root, filepath.FromSlash(rel))
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", "", fmt.Errorf("model.migrations %q: %w", declared, err)
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		f, perr := parser.ParseFile(token.NewFileSet(), filepath.Join(dir, e.Name()), nil, parser.PackageClauseOnly)
		if perr != nil {
			continue
		}
		return rel, f.Name.Name, nil
	}
	return "", "", fmt.Errorf("model.migrations %q holds no Go package; it must export an embed.FS named FS and a Dir const", declared)
}

// dbPkgImport picks the package the generated wiring actually references.
// WithSchema and WithMigrations are mutually exclusive, so importing both would
// leave one unused and the file would not compile.
func dbPkgImport(schemaPkgImport, migrationsPkgImport string) string {
	if migrationsPkgImport != "" {
		return migrationsPkgImport
	}
	return schemaPkgImport
}
