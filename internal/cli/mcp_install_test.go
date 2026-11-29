package cli_test

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jancuk/semar/internal/cli"
	"github.com/jancuk/semar/internal/keychain"
)

func TestMCPInstallProjectDryRunWriteAndUninstall(t *testing.T) {
	home := t.TempDir()
	repo := t.TempDir()
	opts := cli.Options{
		Home:     filepath.Join(home, ".config", "semar"),
		Keychain: keychain.Memory(),
		LookupEnv: func(k string) (string, bool) {
			if k == "HOME" {
				return home, true
			}
			return "", false
		},
	}

	// Dry-run does not create files.
	var out, errw bytes.Buffer
	code := cli.RunWith(t.Context(), []string{
		"mcp", "install",
		"--dir", repo,
		"--client", "cursor,codex",
		"--scope", "project",
		"--bin", "/usr/local/bin/semar",
		"--dry-run",
	}, &out, &errw, opts)
	if code != cli.ExitOK {
		t.Fatalf("dry-run exit %d, stderr: %s", code, errw.String())
	}
	if !strings.Contains(out.String(), "would-install") || !strings.Contains(out.String(), "[mcp_servers.semar]") {
		t.Errorf("unexpected dry-run output:\n%s", out.String())
	}
	if _, err := os.Stat(filepath.Join(repo, ".cursor", "mcp.json")); err == nil {
		t.Fatal("dry-run created .cursor/mcp.json")
	}

	// Real install with --rules writes configs and standalone rule files.
	out.Reset()
	errw.Reset()
	code = cli.RunWith(t.Context(), []string{
		"mcp", "install",
		"--dir", repo,
		"--client", "cursor,codex",
		"--scope", "project",
		"--surfaces", "api,workflow",
		"--env", "uat",
		"--bin", "/usr/local/bin/semar",
		"--rules",
	}, &out, &errw, opts)
	if code != cli.ExitOK {
		t.Fatalf("install exit %d, stderr: %s", code, errw.String())
	}
	cursorCfg, err := os.ReadFile(filepath.Join(repo, ".cursor", "mcp.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(cursorCfg), `"--surfaces"`) || !strings.Contains(string(cursorCfg), `"api,workflow"`) || !strings.Contains(string(cursorCfg), `"uat"`) {
		t.Errorf("unexpected cursor config:\n%s", cursorCfg)
	}
	codexCfg, err := os.ReadFile(filepath.Join(repo, ".codex", "config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(codexCfg), "[mcp_servers.semar]") {
		t.Errorf("unexpected codex config:\n%s", codexCfg)
	}
	if _, err := os.Stat(filepath.Join(repo, ".cursor", "rules", "semar.mdc")); err != nil {
		t.Errorf("missing cursor rules file: %v", err)
	}
	if _, err := os.Stat(filepath.Join(repo, ".semar", "agent-rules.md")); err != nil {
		t.Errorf("missing fallback rules file: %v", err)
	}

	// Uninstall with --rules removes semar entries AND Semar-owned rule files cleanly.
	out.Reset()
	errw.Reset()
	code = cli.RunWith(t.Context(), []string{
		"mcp", "install",
		"--dir", repo,
		"--client", "cursor,codex",
		"--scope", "project",
		"--uninstall",
		"--rules",
	}, &out, &errw, opts)
	if code != cli.ExitOK {
		t.Fatalf("uninstall exit %d, stderr: %s", code, errw.String())
	}
	cursorAfter, _ := os.ReadFile(filepath.Join(repo, ".cursor", "mcp.json"))
	if strings.Contains(string(cursorAfter), `"semar"`) {
		t.Errorf("semar still in cursor config after uninstall:\n%s", cursorAfter)
	}
	codexAfter, _ := os.ReadFile(filepath.Join(repo, ".codex", "config.toml"))
	if strings.Contains(string(codexAfter), "mcp_servers.semar") {
		t.Errorf("semar still in codex config after uninstall:\n%s", codexAfter)
	}
	if _, err := os.Stat(filepath.Join(repo, ".cursor", "rules", "semar.mdc")); !os.IsNotExist(err) {
		t.Errorf("cursor rule file still exists after --uninstall --rules: %v", err)
	}
	if _, err := os.Stat(filepath.Join(repo, ".semar", "agent-rules.md")); !os.IsNotExist(err) {
		t.Errorf("fallback rule file still exists after --uninstall --rules: %v", err)
	}
}

func TestMCPInstallUninitializedRepoRoundTripStartsMCPCleanly(t *testing.T) {
	home := t.TempDir()
	repo := t.TempDir()
	// Simulate an uninitialized backend + web repo (no .semar/semar.yaml yet).
	if err := os.WriteFile(filepath.Join(repo, "go.mod"), []byte("module example.com/app\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "package.json"), []byte(`{"name":"web","dependencies":{"next":"15.0.0"}}`), 0o644); err != nil {
		t.Fatal(err)
	}

	opts := cli.Options{
		Home:     filepath.Join(home, ".config", "semar"),
		Keychain: keychain.Memory(),
		LookupEnv: func(k string) (string, bool) {
			if k == "HOME" {
				return home, true
			}
			return "", false
		},
	}

	var out, errw bytes.Buffer
	code := cli.RunWith(t.Context(), []string{
		"mcp", "install",
		"--dir", repo,
		"--client", "cursor",
		"--scope", "user",
		"--bin", "/usr/local/bin/semar",
	}, &out, &errw, opts)
	if code != cli.ExitOK {
		t.Fatalf("install exit %d, stderr: %s", code, errw.String())
	}

	raw, err := os.ReadFile(filepath.Join(home, ".cursor", "mcp.json"))
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		MCPServers map[string]struct {
			Command string            `json:"command"`
			Args    []string          `json:"args"`
			Env     map[string]string `json:"env"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("unmarshal generated cursor config: %v\n%s", err, raw)
	}
	semarEntry, ok := cfg.MCPServers["semar"]
	if !ok || len(semarEntry.Args) == 0 || semarEntry.Args[0] != "mcp" {
		t.Fatalf("unexpected generated semar entry: %+v", cfg.MCPServers)
	}

	// Round-trip: start `semar mcp` with the EXACT generated args (stripping leading "mcp").
	p := startMCP(t, opts, semarEntry.Args[1:]...)
	p.initialize()
	names := p.toolNames()
	if !hasTool(names, "semar_doctor") || !hasTool(names, "semar_init_service") {
		t.Fatalf("round-trip MCP missing workflow tools: %v", names)
	}
	if code := p.finish(); code != cli.ExitOK {
		t.Fatalf("round-trip MCP exit %d\nstderr:\n%s", code, p.stderr)
	}

	// Also verify explicit --surfaces web,api,workflow starts cleanly on uninitialized repo by skipping repo-only surfaces.
	p2 := startMCP(t, opts, "--dir", repo, "--surfaces", "web,api,workflow")
	p2.initialize()
	if !hasTool(p2.toolNames(), "semar_doctor") {
		t.Fatalf("expected workflow tools when web,api,workflow requested in bare repo")
	}
	if code := p2.finish(); code != cli.ExitOK {
		t.Fatalf("mixed surfaces exit %d\nstderr:\n%s", code, p2.stderr)
	}
}
