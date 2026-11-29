package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jancuk/semar/internal/domain"
	"github.com/jancuk/semar/internal/evidence"
	"github.com/jancuk/semar/internal/keychain"
)

func TestReproCommand(t *testing.T) {
	repo := t.TempDir()
	semarPath := filepath.Join(repo, ".semar")
	store, err := evidence.Open(semarPath)
	if err != nil {
		t.Fatal(err)
	}
	runID := domain.RunID("r-20261129T110000Z-1234")
	evRun, err := store.NewRun(runID)
	if err != nil {
		t.Fatal(err)
	}
	if err := evRun.WriteFile("report.md", []byte("# Run\n")); err != nil {
		t.Fatal(err)
	}
	if err := evRun.Close(domain.Run{
		ID:          runID,
		Environment: "local",
		StartedAt:   time.Date(2026, 11, 29, 11, 0, 0, 0, time.UTC),
		EndedAt:     time.Date(2026, 11, 29, 11, 1, 0, 0, time.UTC),
		Results: []domain.ScenarioResult{
			{Scenario: "ORD-1-01", Outcome: domain.OutcomeFailed},
		},
	}); err != nil {
		t.Fatal(err)
	}

	outZip := filepath.Join(t.TempDir(), "bug.zip")
	var stdout, stderr bytes.Buffer
	code := run(t.Context(), []string{"repro", "latest", "--dir", repo, "--out", outZip}, &stdout, &stderr, options{
		Keychain: keychain.Memory(),
	})
	if code != ExitOK {
		t.Fatalf("exit %d, stderr=%q", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "ORD-1-01") || !strings.Contains(stdout.String(), outZip) {
		t.Fatalf("unexpected stdout: %q", stdout.String())
	}
	if _, err := os.Stat(outZip); err != nil {
		t.Fatalf("expected output zip at %s: %v", outZip, err)
	}
}

func TestReproCommandPropagatesMalformedConfig(t *testing.T) {
	repo := t.TempDir()
	semarPath := filepath.Join(repo, ".semar")
	if err := os.MkdirAll(semarPath, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(semarPath, "semar.yaml"), []byte("environments: [broken\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	code := run(t.Context(), []string{"repro", "latest", "--dir", repo}, &stdout, &stderr, options{
		Keychain: keychain.Memory(),
	})
	if code == ExitOK {
		t.Fatalf("expected non-zero exit for malformed semar.yaml, got ExitOK")
	}
}
