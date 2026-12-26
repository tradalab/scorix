package runner

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestANewAppTellsAnAgentHowToWorkOnIt(t *testing.T) {
	dir := t.TempDir()
	if err := writeTemplateFS("static/project", dir, projectTemplateData("hello", "vanilla-ts")); err != nil {
		t.Fatal(err)
	}
	if _, err := writeGeneratedFile(agentSkillFile(dir)); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{
		"AGENTS.md":                      "# hello",
		"CLAUDE.md":                      "@AGENTS.md",
		".claude/skills/scorix/SKILL.md": "name: scorix",
		".gitignore":                     ".scorix/",
	} {
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(raw), want) {
			t.Errorf("%s does not hold %q", name, want)
		}
	}
	makefile, err := os.ReadFile(filepath.Join(dir, "Makefile"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(makefile), "$(SCORIX_CLI) build -o dist/hello") || strings.Contains(string(makefile), "go build") {
		t.Error("make build does not go through scorix build, so the binary embeds no page")
	}
	raw, err := os.ReadFile(filepath.Join(dir, ".mcp.json"))
	if err != nil {
		t.Fatal(err)
	}
	var servers struct {
		MCPServers map[string]struct {
			Command string   `json:"command"`
			Args    []string `json:"args"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal(raw, &servers); err != nil {
		t.Fatal(err)
	}
	if s := servers.MCPServers["scorix"]; s.Command != "scorix" || len(s.Args) != 1 || s.Args[0] != "mcp" {
		t.Errorf(".mcp.json starts %+v, want scorix mcp", s)
	}
}

func TestGenerateKeepsTheAgentSkillCurrentOnlyWhereTheAppHasIt(t *testing.T) {
	dir := newCheckProject(t)
	generate := func(check bool) error {
		return GenerateProto(t.Context(), GenerateProtoOptions{Dir: dir, Check: check})
	}
	if err := generate(false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(agentSkillPath(dir)); err == nil {
		t.Fatal("generate gave the skill to an app that never had it")
	}
	if err := os.MkdirAll(filepath.Dir(agentSkillPath(dir)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(agentSkillPath(dir), []byte("the skill of an older scorix\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := generate(true); err == nil {
		t.Fatal("a skill of an older scorix is not reported as drift")
	}
	if err := generate(false); err != nil {
		t.Fatal(err)
	}
	if err := generate(true); err != nil {
		t.Errorf("still out of date after generate: %v", err)
	}
}
