package mcpinstall_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jancuk/semar/internal/apimcp"
	"github.com/jancuk/semar/internal/detect"
	"github.com/jancuk/semar/internal/journeymcp"
	"github.com/jancuk/semar/internal/mcpinstall"
	"github.com/jancuk/semar/internal/mobilemcp"
	"github.com/jancuk/semar/internal/webmcp"
	"github.com/jancuk/semar/internal/workflowmcp"
)

func TestDetectClientsWithInjectedHome(t *testing.T) {
	home := t.TempDir()
	for _, rel := range []string{
		".cursor",
		".claude",
		".codex",
		".codeium/windsurf",
		".gemini",
		".config/zed",
		"Library/Application Support/Code",
		"Library/Application Support/Google/AndroidStudio2025.1",
	} {
		if err := os.MkdirAll(filepath.Join(home, rel), 0o700); err != nil {
			t.Fatal(err)
		}
	}

	found, err := mcpinstall.DetectClients(mcpinstall.DetectOptions{
		HomeDir:  home,
		GOOS:     "darwin",
		LookPath: func(string) (string, error) { return "", errors.New("not found") },
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(found) != 8 {
		t.Fatalf("detected %d clients, want 8: %+v", len(found), found)
	}
}

func TestConfigPathsAcrossOSAndScopes(t *testing.T) {
	home := "/fake/home"
	repo := "/fake/repo"
	vscode, _ := mcpinstall.ClientByID("vscode")
	for _, tc := range []struct {
		goos, appData, wantSuffix string
	}{
		{"darwin", "", "Library/Application Support/Code/User/mcp.json"},
		{"linux", "", ".config/Code/User/mcp.json"},
		{"windows", "/fake/appdata", "Code/User/mcp.json"},
	} {
		got, err := mcpinstall.ConfigPath(vscode, mcpinstall.ScopeUser, repo, mcpinstall.DetectOptions{
			HomeDir: home, GOOS: tc.goos, AppData: tc.appData,
		})
		if err != nil {
			t.Fatalf("%s: %v", tc.goos, err)
		}
		if !strings.HasSuffix(filepath.ToSlash(got), tc.wantSuffix) {
			t.Errorf("%s: got %q, want suffix %q", tc.goos, got, tc.wantSuffix)
		}
	}

	windsurf, _ := mcpinstall.ClientByID("windsurf")
	if _, err := mcpinstall.ConfigPath(windsurf, mcpinstall.ScopeProject, repo, mcpinstall.DetectOptions{HomeDir: home}); err == nil {
		t.Error("expected error for windsurf project scope")
	}
}

func TestJSONMergePreservesUnrelatedFieldsAndUninstallsCleanly(t *testing.T) {
	existing := []byte(`{
  "theme": "dark",
  "telemetry": false,
  "mcpServers": {
    "other": {
      "command": "/usr/local/bin/other",
      "args": ["--serve"]
    }
  }
}`)
	entry := mcpinstall.ServerEntry{
		Command: "/usr/local/bin/semar",
		Args:    []string{"mcp", "--dir", "/repo", "--surfaces", "api,workflow"},
		Env:     map[string]string{"SEMAR_ADB_BIN": "/sdk/adb"},
	}

	merged, err := mcpinstall.MergeJSONConfig(existing, "mcpServers", mcpinstall.StyleStandard, entry)
	if err != nil {
		t.Fatal(err)
	}
	if !json.Valid(merged) {
		t.Fatalf("invalid JSON: %s", merged)
	}
	var doc map[string]any
	if err := json.Unmarshal(merged, &doc); err != nil {
		t.Fatal(err)
	}
	if doc["theme"] != "dark" || doc["telemetry"] != false {
		t.Errorf("unrelated fields lost: %+v", doc)
	}
	servers := doc["mcpServers"].(map[string]any)
	if _, ok := servers["other"]; !ok {
		t.Error("other MCP server was lost")
	}
	semar := servers["semar"].(map[string]any)
	if semar["command"] != "/usr/local/bin/semar" {
		t.Errorf("semar command = %v", semar["command"])
	}

	// Uninstall removes only semar.
	after, removed, err := mcpinstall.RemoveJSONConfig(merged, "mcpServers")
	if err != nil || !removed {
		t.Fatalf("uninstall: removed=%v err=%v", removed, err)
	}
	var doc2 map[string]any
	if err := json.Unmarshal(after, &doc2); err != nil {
		t.Fatal(err)
	}
	servers2 := doc2["mcpServers"].(map[string]any)
	if _, ok := servers2["semar"]; ok {
		t.Error("semar still present after uninstall")
	}
	if _, ok := servers2["other"]; !ok {
		t.Error("other server removed during uninstall")
	}
}

func TestVSCodeAndZedJSONShapes(t *testing.T) {
	entry := mcpinstall.ServerEntry{Command: "/bin/semar", Args: []string{"mcp", "--dir", "."}}

	vs, err := mcpinstall.MergeJSONConfig(nil, "servers", mcpinstall.StyleVSCode, entry)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(vs), `"type": "stdio"`) || !strings.Contains(string(vs), `"servers"`) {
		t.Errorf("unexpected VS Code JSON:\n%s", vs)
	}

	zed, err := mcpinstall.MergeJSONConfig(nil, "context_servers", mcpinstall.StyleZed, entry)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(zed), `"source": "custom"`) || !strings.Contains(string(zed), `"context_servers"`) {
		t.Errorf("unexpected Zed JSON:\n%s", zed)
	}
}

func TestCodexTOMLMergePreservesCommentsAndIsIdempotent(t *testing.T) {
	orig := "# Top comment\r\nmodel = \"o3\"\r\n\r\n[mcp_servers.other] # inline comment\r\ncommand = \"other-mcp\"\r\nargs = [\"--foo\"]"
	entry := mcpinstall.ServerEntry{
		Command: `/path/with "quotes"\and\slashes/semar`,
		Args:    []string{"mcp", "--dir", "/my/repo", "--surfaces", "api,workflow"},
		Env: map[string]string{
			"ANDROID_HOME":  "/opt/android",
			"SEMAR_ADB_BIN": "/opt/android/platform-tools/adb",
		},
	}

	first, err := mcpinstall.MergeCodexTOML([]byte(orig), entry)
	if err != nil {
		t.Fatal(err)
	}
	s := string(first)
	if !strings.Contains(s, "# Top comment") || !strings.Contains(s, "[mcp_servers.other] # inline comment") {
		t.Errorf("comments or other tables were not preserved:\n%s", s)
	}
	if !strings.Contains(s, "[mcp_servers.semar]") || !strings.Contains(s, "[mcp_servers.semar.env]") {
		t.Errorf("semar tables missing:\n%s", s)
	}
	if !strings.Contains(s, `command = "/path/with \"quotes\"\\and\\slashes/semar"`) {
		t.Errorf("TOML escaping wrong:\n%s", s)
	}

	// Idempotent second merge.
	second, err := mcpinstall.MergeCodexTOML(first, entry)
	if err != nil {
		t.Fatal(err)
	}
	if string(second) != string(first) {
		t.Errorf("merge not idempotent:\n--- first ---\n%s\n--- second ---\n%s", first, second)
	}

	// Uninstall removes only semar tables.
	after, removed, err := mcpinstall.RemoveCodexTOML(second)
	if err != nil || !removed {
		t.Fatalf("remove: removed=%v err=%v", removed, err)
	}
	if strings.Contains(string(after), "mcp_servers.semar") {
		t.Errorf("semar table still present:\n%s", after)
	}
	if !strings.Contains(string(after), "[mcp_servers.other]") || !strings.Contains(string(after), "# Top comment") {
		t.Errorf("other table or comment lost:\n%s", after)
	}
}

func TestCaptureEnvIsStrictlySecretFree(t *testing.T) {
	sdkDir := t.TempDir()
	env := map[string]string{
		"ANDROID_HOME":     sdkDir,
		"OPENAI_API_KEY":   "sk-secret-12345",
		"API_TOKEN":        "tok-secret-99999",
		"AWS_SECRET_KEY":   "aws-secret",
		"SEMAR_MCP_TOKEN":  "mcp-secret-token",
		"ANDROID_SDK_ROOT": "/does/not/exist/anywhere",
	}
	lookup := func(k string) (string, bool) {
		v, ok := env[k]
		return v, ok
	}
	got := mcpinstall.CaptureEnv(lookup, t.TempDir(), func(func(string) (string, bool), string) (string, error) {
		return "/usr/local/bin/adb", nil
	}, os.Stat)

	if got["SEMAR_ADB_BIN"] != "/usr/local/bin/adb" {
		t.Errorf("SEMAR_ADB_BIN = %q", got["SEMAR_ADB_BIN"])
	}
	if got["ANDROID_HOME"] != sdkDir {
		t.Errorf("ANDROID_HOME = %q", got["ANDROID_HOME"])
	}
	if len(got) != 2 {
		t.Errorf("unexpected env vars captured: %+v", got)
	}
}

func TestCursor40ToolBudgetAndSmartSurfaces(t *testing.T) {
	if n := mcpinstall.ToolCount([]string{"api", "workflow"}, true); n != 8 {
		t.Errorf("api,workflow = %d, want 8", n)
	}
	if n := mcpinstall.ToolCount([]string{"web", "api", "workflow"}, true); n != 22 {
		t.Errorf("web,api,workflow = %d, want 22", n)
	}
	if n := mcpinstall.ToolCount([]string{"mobile", "workflow"}, false); n != 39 {
		t.Errorf("standalone mobile,workflow = %d, want 39", n)
	}
	if n := mcpinstall.ToolCount([]string{"mobile", "workflow"}, true); n != 51 {
		t.Errorf("repo mobile,workflow = %d, want 51", n)
	}

	home := t.TempDir()
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, ".semar"), 0o755); err != nil {
		t.Fatal(err)
	}
	semarYAML := `version: 1
environments:
  uat:
    kind: test
    hosts: ["127.0.0.1:8080"]
    methods: [GET, POST]
    effects:
      mode: test_data
    services:
      - name: api
        baseUrl: http://127.0.0.1:8080
authProfiles:
  default: {}
`
	if err := os.WriteFile(filepath.Join(repo, ".semar", "semar.yaml"), []byte(semarYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	cursor, _ := mcpinstall.ClientByID("cursor")
	claude, _ := mcpinstall.ClientByID("claude")

	// Multi-surface repo (mobile + web + api): Cursor drops mobile to stay <= 40 tools, Claude keeps all.
	plan, err := mcpinstall.Install(context.Background(), mcpinstall.InstallOptions{
		Dir:     repo,
		Scope:   mcpinstall.ScopeUser,
		Clients: []mcpinstall.Client{cursor, claude},
		BinPath: "/usr/local/bin/semar",
		DryRun:  true,
		Detect:  mcpinstall.DetectOptions{HomeDir: home, GOOS: "darwin"},
		LookupEnv: func(string) (string, bool) {
			return "", false
		},
		FindADB: func(func(string) (string, bool), string) (string, error) {
			return "", errors.New("no adb")
		},
		DetectRepo: func(context.Context, string) (detect.Result, error) {
			return detect.Result{
				Backend: &detect.BackendFinding{Framework: "go"},
				Web:     &detect.WebFinding{Framework: "nextjs"},
				Mobile:  &detect.MobileFinding{Framework: "android"},
			}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Results) != 2 {
		t.Fatalf("got %d results, want 2", len(plan.Results))
	}
	curRes := plan.Results[0]
	if strings.Join(curRes.Surfaces, ",") != "web,api,workflow" {
		t.Errorf("cursor surfaces = %v, want web,api,workflow", curRes.Surfaces)
	}
	if len(curRes.Warnings) == 0 || !strings.Contains(curRes.Warnings[0], "40-tool") {
		t.Errorf("expected cursor 40-tool warning, got %v", curRes.Warnings)
	}
	claRes := plan.Results[1]
	if strings.Join(claRes.Surfaces, ",") != "mobile,web,api,workflow" {
		t.Errorf("claude surfaces = %v, want mobile,web,api,workflow", claRes.Surfaces)
	}
}

func TestInstallRejectsSymlinkConfigAndWritesRulesSafely(t *testing.T) {
	home := t.TempDir()
	repo := t.TempDir()
	outside := filepath.Join(t.TempDir(), "evil.json")
	if err := os.WriteFile(outside, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	cursorDir := filepath.Join(home, ".cursor")
	if err := os.MkdirAll(cursorDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(cursorDir, "mcp.json")); err != nil {
		t.Skip("symlinks unavailable:", err)
	}

	cursor, _ := mcpinstall.ClientByID("cursor")
	_, err := mcpinstall.Install(context.Background(), mcpinstall.InstallOptions{
		Dir:       repo,
		Scope:     mcpinstall.ScopeUser,
		Clients:   []mcpinstall.Client{cursor},
		BinPath:   "/usr/local/bin/semar",
		Detect:    mcpinstall.DetectOptions{HomeDir: home, GOOS: "darwin"},
		LookupEnv: func(string) (string, bool) { return "", false },
		FindADB:   func(func(string) (string, bool), string) (string, error) { return "", errors.New("no") },
		DetectRepo: func(context.Context, string) (detect.Result, error) {
			return detect.Result{}, nil
		},
	})
	if err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Fatalf("expected symlink refusal, got %v", err)
	}

	// Test --rules writes standalone files without touching CLAUDE.md or AGENTS.md.
	claudeMD := filepath.Join(repo, "CLAUDE.md")
	if err := os.WriteFile(claudeMD, []byte("# User rules\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	claude, _ := mcpinstall.ClientByID("claude")
	codex, _ := mcpinstall.ClientByID("codex")
	plan, err := mcpinstall.Install(context.Background(), mcpinstall.InstallOptions{
		Dir:       repo,
		Scope:     mcpinstall.ScopeProject,
		Clients:   []mcpinstall.Client{claude, codex},
		BinPath:   "/usr/local/bin/semar",
		Rules:     true,
		Detect:    mcpinstall.DetectOptions{HomeDir: home, GOOS: "darwin"},
		LookupEnv: func(string) (string, bool) { return "", false },
		FindADB:   func(func(string) (string, bool), string) (string, error) { return "", errors.New("no") },
		DetectRepo: func(context.Context, string) (detect.Result, error) {
			return detect.Result{}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Results) != 2 {
		t.Fatalf("got %d results", len(plan.Results))
	}
	if _, err := os.Stat(filepath.Join(repo, ".claude", "rules", "semar.md")); err != nil {
		t.Errorf("missing .claude/rules/semar.md: %v", err)
	}
	if _, err := os.Stat(filepath.Join(repo, ".semar", "agent-rules.md")); err != nil {
		t.Errorf("missing .semar/agent-rules.md: %v", err)
	}
	b, _ := os.ReadFile(claudeMD)
	if string(b) != "# User rules\n" {
		t.Errorf("CLAUDE.md was modified: %q", string(b))
	}
}

func TestJSONEdgeCasesAndJSONCNormalization(t *testing.T) {
	entry := mcpinstall.ServerEntry{Command: "/bin/semar", Args: []string{"mcp", "--dir", "."}}

	// Empty / whitespace-only file.
	for _, input := range []string{"", "   \n\t  ", "\xef\xbb\xbf   \n"} {
		out, err := mcpinstall.MergeJSONConfig([]byte(input), "mcpServers", mcpinstall.StyleStandard, entry)
		if err != nil || !json.Valid(out) {
			t.Fatalf("empty/ws %q: err=%v out=%s", input, err, out)
		}
		if _, removed, err := mcpinstall.RemoveJSONConfig([]byte(input), "mcpServers"); err != nil || removed {
			t.Fatalf("remove empty/ws %q: removed=%v err=%v", input, removed, err)
		}
	}

	// Malformed JSON.
	if _, err := mcpinstall.MergeJSONConfig([]byte(`{"mcpServers": {`), "mcpServers", mcpinstall.StyleStandard, entry); err == nil {
		t.Error("expected error on malformed JSON")
	}

	// Non-object mcpServers.
	for _, bad := range []string{`{"mcpServers": []}`, `{"mcpServers": "bad"}`, `[]`} {
		if _, err := mcpinstall.MergeJSONConfig([]byte(bad), "mcpServers", mcpinstall.StyleStandard, entry); err == nil {
			t.Errorf("expected error on non-object %s", bad)
		}
	}

	// JSONC: UTF-8 BOM, // line comments, /* block comments */, trailing commas, and // inside strings.
	jsonc := "\xef\xbb\xbf{\n" +
		"  // line comment\n" +
		"  \"url\": \"https://example.com//not-a-comment/*still-string*/\",\n" +
		"  /* block\n" +
		"     comment */\n" +
		"  \"mcpServers\": {\n" +
		"    \"other\": {\n" +
		"      \"command\": \"other\",\n" +
		"      \"args\": [\"a\", \"b\",],\n" +
		"    },\n" +
		"  },\n" +
		"}\n"
	merged, err := mcpinstall.MergeJSONConfig([]byte(jsonc), "mcpServers", mcpinstall.StyleStandard, entry)
	if err != nil {
		t.Fatalf("JSONC merge failed: %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(merged, &doc); err != nil {
		t.Fatalf("merged JSON invalid: %v\n%s", err, merged)
	}
	if doc["url"] != "https://example.com//not-a-comment/*still-string*/" {
		t.Errorf("string literal corrupted: %v", doc["url"])
	}
	servers := doc["mcpServers"].(map[string]any)
	if _, ok := servers["other"]; !ok {
		t.Error("other server lost")
	}
	if _, ok := servers["semar"]; !ok {
		t.Error("semar server missing")
	}

	// Install emits a warning when JSONC comments were stripped.
	home := t.TempDir()
	repo := t.TempDir()
	zedDir := filepath.Join(home, ".config", "zed")
	if err := os.MkdirAll(zedDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(zedDir, "settings.json"), []byte("// zed comment\n{\"theme\": \"One\",}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	zed, _ := mcpinstall.ClientByID("zed")
	plan, err := mcpinstall.Install(context.Background(), mcpinstall.InstallOptions{
		Dir:       repo,
		Scope:     mcpinstall.ScopeUser,
		Clients:   []mcpinstall.Client{zed},
		BinPath:   "  /bin/semar  ",
		Detect:    mcpinstall.DetectOptions{HomeDir: home, GOOS: "darwin"},
		LookupEnv: func(string) (string, bool) { return "", false },
		FindADB:   func(func(string) (string, bool), string) (string, error) { return "", errors.New("no") },
		DetectRepo: func(context.Context, string) (detect.Result, error) {
			return detect.Result{}, nil
		},
	})
	if err != nil {
		t.Fatalf("zed JSONC install failed: %v", err)
	}
	if plan.Binary != "/bin/semar" {
		t.Errorf("ResolveBinary did not trim whitespace: %q", plan.Binary)
	}
	if len(plan.Results) != 1 || !strings.Contains(strings.Join(plan.Results[0].Warnings, " "), "JSONC") {
		t.Errorf("expected JSONC warning, got %+v", plan.Results)
	}
}

func TestInstallIsAtomicAcrossMultipleClients(t *testing.T) {
	home := t.TempDir()
	repo := t.TempDir()
	zedDir := filepath.Join(home, ".config", "zed")
	if err := os.MkdirAll(zedDir, 0o700); err != nil {
		t.Fatal(err)
	}
	// Put broken JSON in Zed so client #2 fails.
	if err := os.WriteFile(filepath.Join(zedDir, "settings.json"), []byte("{not valid json"), 0o600); err != nil {
		t.Fatal(err)
	}
	cursor, _ := mcpinstall.ClientByID("cursor")
	zed, _ := mcpinstall.ClientByID("zed")
	_, err := mcpinstall.Install(context.Background(), mcpinstall.InstallOptions{
		Dir:       repo,
		Scope:     mcpinstall.ScopeUser,
		Clients:   []mcpinstall.Client{cursor, zed},
		BinPath:   "/bin/semar",
		Detect:    mcpinstall.DetectOptions{HomeDir: home, GOOS: "darwin"},
		LookupEnv: func(string) (string, bool) { return "", false },
		FindADB:   func(func(string) (string, bool), string) (string, error) { return "", errors.New("no") },
		DetectRepo: func(context.Context, string) (detect.Result, error) {
			return detect.Result{}, nil
		},
	})
	if err == nil {
		t.Fatal("expected error due to malformed Zed settings.json")
	}
	// Cursor config must NOT have been written because planning failed on Zed.
	if _, statErr := os.Stat(filepath.Join(home, ".cursor", "mcp.json")); statErr == nil {
		t.Fatal("cursor config was written despite failure on second client")
	}
}

func TestCodexTOMLEdgeCases(t *testing.T) {
	entry := mcpinstall.ServerEntry{
		Command: "/bin/semar",
		Args:    []string{"mcp", "--dir", "/repo"},
	}

	// 1. Quoted [mcp_servers."semar"] replaced; [mcp_servers."semar.v2"] and ["mcp_servers.semar"] preserved.
	orig := strings.Join([]string{
		`["mcp_servers.semar"]`,
		`keep = "top-quoted"`,
		``,
		`[mcp_servers."semar.v2"]`,
		`command = "v2"`,
		``,
		`[mcp_servers."semar"]`,
		`command = "old-semar"`,
		``,
		`[mcp_servers.other]`,
		`command = "other"`,
		``,
	}, "\n")
	merged, err := mcpinstall.MergeCodexTOML([]byte(orig), entry)
	if err != nil {
		t.Fatalf("merge: %v", err)
	}
	s := string(merged)
	if !strings.Contains(s, `["mcp_servers.semar"]`) || !strings.Contains(s, `keep = "top-quoted"`) {
		t.Errorf("top-level quoted table lost:\n%s", s)
	}
	if !strings.Contains(s, `[mcp_servers."semar.v2"]`) || !strings.Contains(s, `command = "v2"`) {
		t.Errorf("semar.v2 table lost:\n%s", s)
	}
	if strings.Contains(s, `command = "old-semar"`) {
		t.Errorf("old quoted semar table not removed:\n%s", s)
	}
	// Blank line preserved between [mcp_servers."semar.v2"] and [mcp_servers.other].
	if !strings.Contains(s, "command = \"v2\"\n\n[mcp_servers.other]") {
		t.Errorf("blank line separator between surrounding tables not preserved:\n%s", s)
	}

	// 2. Multiline basic (""") and literal (''') strings containing [mcp_servers.semar] are preserved verbatim.
	ml := strings.Join([]string{
		`prompt = """`,
		`[mcp_servers.semar]`,
		`command = "fake-inside-basic"`,
		`"""`,
		``,
		`raw = '''`,
		`[mcp_servers.semar]`,
		`command = "fake-inside-literal"`,
		`'''`,
		``,
	}, "\n")
	mlMerged, err := mcpinstall.MergeCodexTOML([]byte(ml), entry)
	if err != nil {
		t.Fatalf("multiline merge: %v", err)
	}
	ms := string(mlMerged)
	if !strings.Contains(ms, `command = "fake-inside-basic"`) || !strings.Contains(ms, `command = "fake-inside-literal"`) {
		t.Errorf("multiline string contents were mangled:\n%s", ms)
	}
	if !strings.Contains(ms, `command = "/bin/semar"`) {
		t.Errorf("new semar block missing:\n%s", ms)
	}

	// 3. Dotted key and inline table under [mcp_servers] are removed cleanly without duplicate keys.
	dotted := strings.Join([]string{
		`mcp_servers.semar.command = "old-dotted"`,
		`[mcp_servers]`,
		`semar = { command = "old-inline", args = [] }`,
		`other = { command = "keep-other" }`,
		``,
	}, "\n")
	dotMerged, err := mcpinstall.MergeCodexTOML([]byte(dotted), entry)
	if err != nil {
		t.Fatalf("dotted/inline merge: %v", err)
	}
	ds := string(dotMerged)
	if strings.Contains(ds, "old-dotted") || strings.Contains(ds, "old-inline") {
		t.Errorf("dotted/inline semar entry not removed:\n%s", ds)
	}
	if !strings.Contains(ds, `other = { command = "keep-other" }`) || !strings.Contains(ds, "[mcp_servers.semar]") {
		t.Errorf("expected other kept and semar added:\n%s", ds)
	}
}

func TestSymlinkParentDirAndRuleFileSafety(t *testing.T) {
	home := t.TempDir()
	repo := t.TempDir()
	outsideDir := t.TempDir()

	// Symlinked parent directory (.cursor -> outsideDir) must be refused.
	if err := os.Symlink(outsideDir, filepath.Join(home, ".cursor")); err != nil {
		t.Skip("symlinks unavailable:", err)
	}
	cursor, _ := mcpinstall.ClientByID("cursor")
	_, err := mcpinstall.Install(context.Background(), mcpinstall.InstallOptions{
		Dir:       repo,
		Scope:     mcpinstall.ScopeUser,
		Clients:   []mcpinstall.Client{cursor},
		BinPath:   "/bin/semar",
		Detect:    mcpinstall.DetectOptions{HomeDir: home, GOOS: "darwin"},
		LookupEnv: func(string) (string, bool) { return "", false },
		FindADB:   func(func(string) (string, bool), string) (string, error) { return "", errors.New("no") },
		DetectRepo: func(context.Context, string) (detect.Result, error) {
			return detect.Result{}, nil
		},
	})
	if err == nil {
		t.Fatal("expected refusal for symlinked .cursor directory")
	}

	// Symlinked rule file under --rules must be refused.
	rulesDir := filepath.Join(repo, ".claude", "rules")
	if err := os.MkdirAll(rulesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	outsideFile := filepath.Join(outsideDir, "evil.md")
	if err := os.WriteFile(outsideFile, []byte("evil"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(rulesDir, "semar.md")); err != nil {
		t.Skip("symlinks unavailable:", err)
	}
	claude, _ := mcpinstall.ClientByID("claude")
	_, err = mcpinstall.Install(context.Background(), mcpinstall.InstallOptions{
		Dir:       repo,
		Scope:     mcpinstall.ScopeProject,
		Clients:   []mcpinstall.Client{claude},
		BinPath:   "/bin/semar",
		Rules:     true,
		Detect:    mcpinstall.DetectOptions{HomeDir: home, GOOS: "darwin"},
		LookupEnv: func(string) (string, bool) { return "", false },
		FindADB:   func(func(string) (string, bool), string) (string, error) { return "", errors.New("no") },
		DetectRepo: func(context.Context, string) (detect.Result, error) {
			return detect.Result{}, nil
		},
	})
	if err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Fatalf("expected symlink rule file refusal, got %v", err)
	}
}

func TestToolCountMatchesActualSurfaceTools(t *testing.T) {
	cases := []struct {
		surface string
		actual  int
	}{
		{"mobile", len(mobilemcp.New(mobilemcp.Options{}).Tools())},
		{"web", len(webmcp.New(webmcp.Options{}).Tools())},
		{"api", len(apimcp.New(apimcp.Options{}).Tools())},
		{"journey", len(journeymcp.New(journeymcp.Options{}).Tools())},
		{"workflow", len(workflowmcp.New(workflowmcp.Options{}).Tools())},
	}
	for _, tc := range cases {
		got := mcpinstall.ToolCount([]string{tc.surface}, false)
		if got != tc.actual {
			t.Errorf("ToolCount(%q, false) = %d, actual len(Tools()) = %d", tc.surface, got, tc.actual)
		}
	}
}

func TestCaptureEnvScopeHygieneAndStandaloneSurfaceSelection(t *testing.T) {
	home := t.TempDir()
	repo := t.TempDir()
	sdkDir := t.TempDir()
	lookup := func(k string) (string, bool) {
		if k == "ANDROID_HOME" {
			return sdkDir, true
		}
		return "", false
	}
	findADB := func(func(string) (string, bool), string) (string, error) {
		return "/sdk/platform-tools/adb", nil
	}
	claude, _ := mcpinstall.ClientByID("claude")

	// 1. Uninitialized repo with Backend+Web detected -> auto-selects standalone-only "workflow", NO ANDROID_HOME.
	plan, err := mcpinstall.Install(context.Background(), mcpinstall.InstallOptions{
		Dir:       repo,
		Scope:     mcpinstall.ScopeUser,
		Clients:   []mcpinstall.Client{claude},
		BinPath:   "/bin/semar",
		DryRun:    true,
		Detect:    mcpinstall.DetectOptions{HomeDir: home, GOOS: "darwin"},
		LookupEnv: lookup,
		FindADB:   findADB,
		DetectRepo: func(context.Context, string) (detect.Result, error) {
			return detect.Result{
				Backend: &detect.BackendFinding{Framework: "go"},
				Web:     &detect.WebFinding{Framework: "nextjs"},
			}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(plan.Results[0].Surfaces, ",") != "workflow" {
		t.Errorf("uninitialized backend/web repo surfaces = %v, want [workflow]", plan.Results[0].Surfaces)
	}
	if strings.Contains(plan.Results[0].Rendered, "ANDROID_HOME") || strings.Contains(plan.Results[0].Rendered, "SEMAR_ADB_BIN") {
		t.Errorf("non-mobile config leaked Android env vars:\n%s", plan.Results[0].Rendered)
	}

	// 2. --scope project with explicit mobile -> MUST NOT leak developer-local ANDROID_HOME / SEMAR_ADB_BIN.
	projPlan, err := mcpinstall.Install(context.Background(), mcpinstall.InstallOptions{
		Dir:       repo,
		Scope:     mcpinstall.ScopeProject,
		Clients:   []mcpinstall.Client{claude},
		Surfaces:  []string{"mobile", "workflow"},
		BinPath:   "/bin/semar",
		DryRun:    true,
		Detect:    mcpinstall.DetectOptions{HomeDir: home, GOOS: "darwin"},
		LookupEnv: lookup,
		FindADB:   findADB,
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(projPlan.Results[0].Rendered, "ANDROID_HOME") || strings.Contains(projPlan.Results[0].Rendered, "SEMAR_ADB_BIN") {
		t.Errorf("project-scoped config leaked developer-local Android env vars:\n%s", projPlan.Results[0].Rendered)
	}

	// 3. --scope user with mobile -> DOES include ANDROID_HOME and SEMAR_ADB_BIN.
	userMobPlan, err := mcpinstall.Install(context.Background(), mcpinstall.InstallOptions{
		Dir:       repo,
		Scope:     mcpinstall.ScopeUser,
		Clients:   []mcpinstall.Client{claude},
		Surfaces:  []string{"mobile", "workflow"},
		BinPath:   "/bin/semar",
		DryRun:    true,
		Detect:    mcpinstall.DetectOptions{HomeDir: home, GOOS: "darwin"},
		LookupEnv: lookup,
		FindADB:   findADB,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(userMobPlan.Results[0].Rendered, "ANDROID_HOME") || !strings.Contains(userMobPlan.Results[0].Rendered, "SEMAR_ADB_BIN") {
		t.Errorf("user-scoped mobile config missing Android env vars:\n%s", userMobPlan.Results[0].Rendered)
	}
}

func TestWindowsAppDataLookupAndJetBrainsDetection(t *testing.T) {
	home := t.TempDir()
	appData := t.TempDir()
	if err := os.MkdirAll(filepath.Join(appData, "Google", "AndroidStudio2025.1"), 0o700); err != nil {
		t.Fatal(err)
	}
	found, err := mcpinstall.DetectClients(mcpinstall.DetectOptions{
		HomeDir: home,
		GOOS:    "windows",
		LookupEnv: func(k string) (string, bool) {
			if k == "APPDATA" {
				return appData, true
			}
			return "", false
		},
		LookPath: func(string) (string, error) { return "", errors.New("not found") },
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(found) != 1 || found[0].ID != "jetbrains" {
		t.Fatalf("expected windows AndroidStudio detection via APPDATA, got %+v", found)
	}

	// Linux ~/.config/Google/AndroidStudio*
	linuxHome := t.TempDir()
	if err := os.MkdirAll(filepath.Join(linuxHome, ".config", "Google", "AndroidStudio2025.2"), 0o700); err != nil {
		t.Fatal(err)
	}
	foundLinux, err := mcpinstall.DetectClients(mcpinstall.DetectOptions{
		HomeDir:  linuxHome,
		GOOS:     "linux",
		LookPath: func(string) (string, error) { return "", errors.New("not found") },
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(foundLinux) != 1 || foundLinux[0].ID != "jetbrains" {
		t.Fatalf("expected linux AndroidStudio detection, got %+v", foundLinux)
	}
}
