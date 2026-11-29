package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jancuk/semar/internal/keychain"
)

func TestCIInitCommand(t *testing.T) {
	repo := t.TempDir()
	var stdout, stderr bytes.Buffer
	code := run(t.Context(), []string{
		"ci", "init", "--provider", "github", "--branch", "main", "--retries", "2", "--dir", repo,
	}, &stdout, &stderr, options{
		Keychain: keychain.Memory(),
	})
	if code != ExitOK {
		t.Fatalf("exit %d, stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	wfPath := filepath.Join(repo, ".github", "workflows", "semar.yml")
	raw, err := os.ReadFile(wfPath)
	if err != nil {
		t.Fatalf("expected workflow at %s: %v", wfPath, err)
	}
	if !strings.Contains(string(raw), "semar run --all --retries 2 --ci --report-dir semar-report") {
		t.Fatalf("unexpected workflow content:\n%s", string(raw))
	}
}

func TestCIInitAutoDetectsSmokeSuite(t *testing.T) {
	repo := t.TempDir()
	scenDir := filepath.Join(repo, ".semar", "scenarios", "SMOKE-1")
	if err := os.MkdirAll(scenDir, 0o755); err != nil {
		t.Fatal(err)
	}
	feature := `Feature: Health check
  @id:SMOKE-1-01 @ticket:SMOKE-1 @surface:api @suite:smoke
  Scenario: Ping
    Before: no health check. Now: the API answers 200.

    When Ping the API
    # step: ping; GET /ping
    Then the status is 200
    # ticket SMOKE-1: ping answers
`
	if err := os.WriteFile(filepath.Join(scenDir, "SMOKE-1-01.feature"), []byte(feature), 0o644); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	code := run(t.Context(), []string{
		"ci", "init", "--provider", "github", "--branch", "main", "--dir", repo,
	}, &stdout, &stderr, options{
		Keychain: keychain.Memory(),
	})
	if code != ExitOK {
		t.Fatalf("exit %d, stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	wfPath := filepath.Join(repo, ".github", "workflows", "semar.yml")
	raw, err := os.ReadFile(wfPath)
	if err != nil {
		t.Fatalf("expected workflow at %s: %v", wfPath, err)
	}
	if !strings.Contains(string(raw), "semar run --suite smoke ") {
		t.Fatalf("expected auto-detected --suite smoke in workflow:\n%s", string(raw))
	}
	if !strings.Contains(stdout.String(), "suite: smoke") {
		t.Fatalf("expected stdout to report suite: smoke, got %q", stdout.String())
	}
}
