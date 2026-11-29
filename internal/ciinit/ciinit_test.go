package ciinit

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	yaml "go.yaml.in/yaml/v4"
)

func TestGenerateGitHubWorkflowValidYAMLAndSecurity(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/app\n\ngo 1.26.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	res, err := Generate(context.Background(), Options{
		RepoDir:        dir,
		Provider:       ProviderGitHub,
		Env:            "staging",
		Retries:        2,
		Branch:         "main",
		PRComment:      true,
		HasSmokeSuite:  true,
		SecretEnvNames: []string{"API_TOKEN", "BAD;INJECT"},
	})
	if err != nil {
		t.Fatalf("Generate failed: %v", err)
	}
	if res.Config.RelPath != ".github/workflows/semar.yml" {
		t.Fatalf("unexpected relPath: %s", res.Config.RelPath)
	}
	if res.Config.GoVersion != "1.26" {
		t.Fatalf("unexpected GoVersion: %s", res.Config.GoVersion)
	}

	raw, err := os.ReadFile(res.OutPath)
	if err != nil {
		t.Fatal(err)
	}
	content := string(raw)

	// Must be valid YAML.
	var doc map[string]any
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("generated GitHub workflow is not valid YAML: %v\n%s", err, content)
	}

	// Verify key sections and secret handling.
	for _, want := range []string{
		"semar run --suite smoke --env staging --retries 2 --ci --report-dir semar-report",
		"API_TOKEN: ${{ secrets.API_TOKEN }}",
		"<!-- semar-report -->",
		"continue-on-error: true",
		"actions/github-script@v7",
		"actions/upload-artifact@v4",
		"pull-requests: write",
	} {
		if !strings.Contains(content, want) {
			t.Errorf("workflow missing %q:\n%s", want, content)
		}
	}
	if strings.Contains(content, "BAD;INJECT") {
		t.Errorf("unsafe env var name leaked into workflow:\n%s", content)
	}

	// Refuse overwrite without Force.
	if _, err := Generate(context.Background(), Options{RepoDir: dir, Provider: ProviderGitHub}); err == nil {
		t.Fatal("expected error overwriting without Force")
	}
	// Allow overwrite with Force.
	if _, err := Generate(context.Background(), Options{RepoDir: dir, Provider: ProviderGitHub, Force: true}); err != nil {
		t.Fatalf("expected overwrite with Force to succeed: %v", err)
	}
}

func TestGenerateGitLabCIValidYAML(t *testing.T) {
	dir := t.TempDir()
	res, err := Generate(context.Background(), Options{
		RepoDir:        dir,
		Provider:       ProviderGitLab,
		Branch:         "develop",
		Retries:        1,
		PRComment:      true,
		SecretEnvNames: []string{"ORDERS_SECRET"},
	})
	if err != nil {
		t.Fatalf("Generate GitLab failed: %v", err)
	}
	raw, err := os.ReadFile(res.OutPath)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("generated .gitlab-ci.yml is not valid YAML: %v\n%s", err, string(raw))
	}
	content := string(raw)
	for _, want := range []string{
		"semar run --all --retries 1 --ci --report-dir semar-report",
		"junit: semar-report/junit.xml",
		"# - ORDERS_SECRET",
		"<!-- semar-report -->",
		"--request PUT",
		"--request POST",
	} {
		if !strings.Contains(content, want) {
			t.Errorf("gitlab ci missing %q:\n%s", want, content)
		}
	}
}

func TestRejectsInjectionInputsAndSymlinks(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct {
		name string
		opts Options
	}{
		{"branch_newline", Options{RepoDir: dir, Provider: "github", Branch: "main\nrun: evil"}},
		{"branch_shell", Options{RepoDir: dir, Provider: "github", Branch: "$(id)"}},
		{"suite_shell", Options{RepoDir: dir, Provider: "github", Suite: "smoke; rm -rf /"}},
		{"env_shell", Options{RepoDir: dir, Provider: "github", Env: "staging `id`"}},
		{"retries_high", Options{RepoDir: dir, Provider: "github", Retries: 6}},
		{"retries_neg", Options{RepoDir: dir, Provider: "github", Retries: -1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Generate(context.Background(), tc.opts); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
		})
	}

	// Refuse writing through a symlink.
	target := filepath.Join(t.TempDir(), "outside.yml")
	if err := os.Symlink(target, filepath.Join(dir, ".gitlab-ci.yml")); err != nil {
		t.Fatal(err)
	}
	if _, err := Generate(context.Background(), Options{RepoDir: dir, Provider: ProviderGitLab, Force: true}); err == nil {
		t.Fatal("expected error refusing symlink target")
	}
}

func TestRefusesSymlinkedWorkflowParentDirs(t *testing.T) {
	// 1. Symlinked .github directory.
	dir1 := t.TempDir()
	outside1 := t.TempDir()
	if err := os.Symlink(outside1, filepath.Join(dir1, ".github")); err != nil {
		t.Fatal(err)
	}
	if _, err := Generate(context.Background(), Options{RepoDir: dir1, Provider: ProviderGitHub, Force: true}); err == nil {
		t.Fatal("expected refusal when .github is a symlink")
	}

	// 2. Symlinked .github/workflows directory.
	dir2 := t.TempDir()
	outside2 := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir2, ".github"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside2, filepath.Join(dir2, ".github", "workflows")); err != nil {
		t.Fatal(err)
	}
	if _, err := Generate(context.Background(), Options{RepoDir: dir2, Provider: ProviderGitHub, Force: true}); err == nil {
		t.Fatal("expected refusal when .github/workflows is a symlink")
	}
}

func TestProviderFromRemoteURLHostnameOnly(t *testing.T) {
	cases := []struct {
		remote string
		want   string
	}{
		{"https://github.com/acme/gitlab-sync.git", ProviderGitHub},
		{"git@github.com:acme/gitlab-sync.git", ProviderGitHub},
		{"ssh://git@github.com/acme/gitlab-runner.git", ProviderGitHub},
		{"https://gitlab.com/acme/app.git", ProviderGitLab},
		{"git@gitlab.com:acme/app.git", ProviderGitLab},
		{"git@gitlab.internal.corp:team/app.git", ProviderGitLab},
		{"ssh://git@gitlab.example.com:2222/team/app.git", ProviderGitLab},
		{"", ProviderGitHub},
	}
	for _, tc := range cases {
		if got := providerFromRemoteURL(tc.remote); got != tc.want {
			t.Errorf("providerFromRemoteURL(%q) = %q, want %q", tc.remote, got, tc.want)
		}
	}
}
