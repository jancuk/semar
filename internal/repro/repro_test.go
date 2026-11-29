package repro

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jancuk/semar/internal/domain"
	"github.com/jancuk/semar/internal/evidence"
)

func setupReproRepo(t *testing.T) (string, domain.RunID) {
	t.Helper()
	repo := t.TempDir()
	semarDir := filepath.Join(repo, ".semar")
	store, err := evidence.Open(semarDir)
	if err != nil {
		t.Fatal(err)
	}
	// Create redact.key and semar.local.yaml to ensure they are NEVER bundled.
	if _, err := store.RedactKey(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(semarDir, "semar.local.yaml"), []byte("secret: do-not-leak\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Write scenario .feature files.
	scenDir := filepath.Join(semarDir, "scenarios", "SHOP")
	if err := os.MkdirAll(scenDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(scenDir, "SHOP-1-01.feature"), []byte("Feature: Checkout\n  Scenario: Fails\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(scenDir, "SHOP-1-02.feature"), []byte("Feature: Checkout\n  Scenario: Passes\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Write screens and flows.
	if err := os.MkdirAll(filepath.Join(semarDir, "screens"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(semarDir, "screens", "shop.yaml"), []byte("apiVersion: semar/v1\nkind: Screens\napp: shop\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(semarDir, "flows"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(semarDir, "flows", "sign-in.yaml"), []byte("apiVersion: semar/v1\nkind: Flow\nid: sign-in\nsteps:\n  - step: s1\n    mobile:\n      do: tap\n      app: shop\n      screen: Login\n      element: submit\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Store script for SHOP-1-01 referencing flow sign-in and screen shop.
	scriptYAML := `apiVersion: semar/v1
kind: Script
scenario: SHOP-1-01
expectHash: h111111
authoredBy:
  instance: test
  model: none
  harness: test
steps:
  - step: login
    use: sign-in
  - step: pay
    web:
      do: click
      app: shop
      screen: Cart
      element: pay
`
	scriptDir := filepath.Join(semarDir, "store", "scripts", "SHOP-1-01")
	if err := os.MkdirAll(scriptDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(scriptDir, "h111111.yaml"), []byte(scriptYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	// Create a completed run with 1 failed and 1 passed scenario.
	runID := domain.RunID("r-20261129T100000Z-abcd")
	run, err := store.NewRun(runID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := run.WriteAction(domain.Action{
		ID:  "a1",
		Seq: 1,
		Use: domain.UseCase{Scenario: "SHOP-1-01", Step: "pay", Pass: domain.PassScenario},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := run.WriteAction(domain.Action{
		ID:  "a2",
		Seq: 2,
		Use: domain.UseCase{Scenario: "SHOP-1-02", Step: "ok", Pass: domain.PassScenario},
	}); err != nil {
		t.Fatal(err)
	}
	if err := run.WriteFile("screenshots/SHOP-1-01/step1.png", []byte("PNGDATA")); err != nil {
		t.Fatal(err)
	}
	if err := run.WriteFile("screenshots/SHOP-1-02/step1.png", []byte("OTHERPNG")); err != nil {
		t.Fatal(err)
	}
	if err := run.WriteFile("report.md", []byte("# Report\n")); err != nil {
		t.Fatal(err)
	}
	if err := run.WriteFile("report.html", []byte("<html></html>")); err != nil {
		t.Fatal(err)
	}
	if err := run.WriteFile("summary.md", []byte("Summary\n")); err != nil {
		t.Fatal(err)
	}
	if err := run.Close(domain.Run{
		ID:              runID,
		Environment:     "staging",
		EnvironmentKind: "test",
		StartedAt:       time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC),
		EndedAt:         time.Date(2026, 11, 29, 10, 1, 0, 0, time.UTC),
		BuildsEnd: []domain.BuildRef{
			{Service: "orders", Commit: "0123456789abcdef"},
		},
		Results: []domain.ScenarioResult{
			{
				Scenario:   "SHOP-1-01",
				Outcome:    domain.OutcomeFailed,
				ExpectHash: "h111111",
				ScriptHash: "h111111",
				Reasons: []domain.Reason{
					{Rule: domain.OutcomeFailed, Step: "pay", Text: "status 500 with token SUPERSECRETTOKEN123"},
				},
			},
			{
				Scenario:   "SHOP-1-02",
				Outcome:    domain.OutcomePassed,
				ExpectHash: "h222222",
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	// Put a symlink inside run evidence to verify it is skipped.
	runDir := filepath.Join(semarDir, "runs", string(runID))
	_ = os.Symlink(filepath.Join(semarDir, "store", "redact.key"), filepath.Join(runDir, "exchanges", "SHOP-1-01", "evil.json"))

	return repo, runID
}

func TestBuildZipDefaultFailedOnlyAndRedacted(t *testing.T) {
	repo, runID := setupReproRepo(t)
	outZip := filepath.Join(t.TempDir(), "bundle.zip")

	res, err := Build(context.Background(), Options{
		RepoDir: repo,
		RunID:   "latest",
		OutPath: outZip,
		Format:  FormatZip,
		Secrets: func() []string { return []string{"SUPERSECRETTOKEN123"} },
		Now:     func() time.Time { return time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC) },
	})
	if err != nil {
		t.Fatalf("Build failed: %v", err)
	}
	if res.RunID != runID {
		t.Fatalf("got runID %s, want %s", res.RunID, runID)
	}
	if len(res.Scenarios) != 1 || res.Scenarios[0] != "SHOP-1-01" {
		t.Fatalf("expected only failed scenario SHOP-1-01, got %v", res.Scenarios)
	}

	raw, err := os.ReadFile(outZip)
	if err != nil {
		t.Fatal(err)
	}
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{}
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		var buf bytes.Buffer
		if _, err := buf.ReadFrom(rc); err != nil {
			t.Fatal(err)
		}
		_ = rc.Close()
		files[f.Name] = buf.Bytes()
	}

	wantPresent := []string{
		"README.md",
		"manifest.json",
		"scenario/SHOP-1-01.feature",
		"script/h111111.yaml",
		"screens/shop.yaml",
		"flows/sign-in.yaml",
		"report.html",
		"report.md",
		"summary.md",
		"evidence/exchanges/SHOP-1-01/0001-pay.json",
		"evidence/screenshots/SHOP-1-01/step1.png",
	}
	for _, p := range wantPresent {
		if _, ok := files[p]; !ok {
			t.Errorf("missing expected file %q in bundle", p)
		}
	}

	// Passed scenario evidence & forbidden files must NOT be present.
	for name := range files {
		if strings.Contains(name, "SHOP-1-02") {
			t.Errorf("unexpected passed scenario file %q in bundle", name)
		}
		if strings.Contains(name, "redact.key") || strings.Contains(name, "semar.local.yaml") || strings.Contains(name, "evil.json") {
			t.Errorf("forbidden file %q leaked into bundle", name)
		}
	}

	// Verify README.md is scrubbed and contains repro command.
	readme := string(files["README.md"])
	if strings.Contains(readme, "SUPERSECRETTOKEN123") {
		t.Errorf("secret leaked into README.md: %s", readme)
	}
	if !strings.Contains(readme, "semar run --scenario SHOP-1-01 --env staging") {
		t.Errorf("README.md missing repro command: %s", readme)
	}

	// Verify manifest.json hashes match every bundled file.
	var mf Manifest
	if err := json.Unmarshal(files["manifest.json"], &mf); err != nil {
		t.Fatal(err)
	}
	if mf.Schema != SchemaVersion || !mf.Redacted || mf.RunID != string(runID) {
		t.Fatalf("unexpected manifest header: %+v", mf)
	}
	for name, wantHash := range mf.Files {
		data, ok := files[name]
		if !ok {
			t.Errorf("manifest lists %q which is missing from zip", name)
			continue
		}
		sum := sha256.Sum256(data)
		if got := hex.EncodeToString(sum[:]); got != wantHash {
			t.Errorf("hash mismatch for %q: got %s, want %s", name, got, wantHash)
		}
	}

	// Refuses overwrite without Force.
	if _, err := Build(context.Background(), Options{RepoDir: repo, RunID: string(runID), OutPath: outZip}); err == nil {
		t.Fatal("expected error when overwriting without Force")
	}
	// Allows overwrite with Force.
	if _, err := Build(context.Background(), Options{RepoDir: repo, RunID: string(runID), OutPath: outZip, Force: true}); err != nil {
		t.Fatalf("expected overwrite with Force to succeed: %v", err)
	}
}

func TestBuildDirAndBuildBytes(t *testing.T) {
	repo, runID := setupReproRepo(t)
	outDir := filepath.Join(t.TempDir(), "repro-dir")

	res, err := Build(context.Background(), Options{
		RepoDir:    repo,
		RunID:      string(runID),
		ScenarioID: "SHOP-1-02",
		OutPath:    outDir,
		Format:     FormatDir,
	})
	if err != nil {
		t.Fatalf("Build dir failed: %v", err)
	}
	if len(res.Scenarios) != 1 || res.Scenarios[0] != "SHOP-1-02" {
		t.Fatalf("expected SHOP-1-02, got %v", res.Scenarios)
	}
	if _, err := os.Stat(filepath.Join(outDir, "manifest.json")); err != nil {
		t.Fatalf("missing manifest.json in dir bundle: %v", err)
	}
	if _, err := os.Stat(filepath.Join(outDir, "scenario", "SHOP-1-02.feature")); err != nil {
		t.Fatalf("missing feature in dir bundle: %v", err)
	}

	data, bytesRes, err := BuildBytes(context.Background(), Options{RepoDir: repo, RunID: "latest"})
	if err != nil {
		t.Fatalf("BuildBytes failed: %v", err)
	}
	if len(data) == 0 || bytesRes.FileCount == 0 {
		t.Fatalf("expected non-empty BuildBytes result")
	}
}

func TestBuildEnforces64MiBCap(t *testing.T) {
	b := newBundleBuilder()
	chunk := bytes.Repeat([]byte("a"), 16<<20) // 16 MiB
	for i := 0; i < 4; i++ {
		if err := b.add(filepath.ToSlash(filepath.Join("evidence", "exchanges", "SHOP-1-01", "part"+string(rune('0'+i))+".bin")), chunk); err != nil {
			t.Fatalf("chunk %d unexpectedly failed: %v", i, err)
		}
	}
	if err := b.add("evidence/exchanges/SHOP-1-01/overflow.bin", []byte("x")); err == nil {
		t.Fatal("expected 64 MiB bundle size cap error")
	}

	// Also verify end-to-end Build rejects a run containing >64 MiB of evidence.
	repo, runID := setupReproRepo(t)
	bigPath := filepath.Join(repo, ".semar", "runs", string(runID), "screenshots", "SHOP-1-01", "huge.bin")
	f, err := os.Create(bigPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(MaxBundleBytes + 1024); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	_ = f.Close()

	if _, _, err := BuildBytes(context.Background(), Options{RepoDir: repo, RunID: string(runID)}); err == nil {
		t.Fatal("expected BuildBytes to fail when evidence exceeds 64 MiB cap")
	}
}

func TestBuildRejectsPathTraversalAndCraftedRunJSON(t *testing.T) {
	repo, runID := setupReproRepo(t)

	// Path traversal on runId and scenarioId.
	if _, _, err := BuildBytes(context.Background(), Options{RepoDir: repo, RunID: "../etc"}); err == nil {
		t.Fatal("expected error for traversal runId")
	}
	if _, _, err := BuildBytes(context.Background(), Options{RepoDir: repo, RunID: string(runID), ScenarioID: "../secret"}); err == nil {
		t.Fatal("expected error for traversal scenarioId")
	}

	// Crafted run.json with traversal ID.
	runJSONPath := filepath.Join(repo, ".semar", "runs", string(runID), "run.json")
	raw, err := os.ReadFile(runJSONPath)
	if err != nil {
		t.Fatal(err)
	}
	crafted := strings.Replace(string(raw), string(runID), "../../outside", 1)
	if err := os.WriteFile(runJSONPath, []byte(crafted), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := BuildBytes(context.Background(), Options{RepoDir: repo, RunID: "latest"}); err == nil {
		t.Fatal("expected error for crafted run.json with traversal ID via latest")
	}
	if _, _, err := BuildBytes(context.Background(), Options{RepoDir: repo, RunID: string(runID)}); err == nil {
		t.Fatal("expected error for crafted run.json with mismatched ID via explicit runID")
	}
}

func TestBuildRefusesSymlinkOutZipAndDir(t *testing.T) {
	repo, runID := setupReproRepo(t)
	tmp := t.TempDir()

	// Symlinked zip target.
	realZip := filepath.Join(tmp, "real.zip")
	linkZip := filepath.Join(tmp, "link.zip")
	if err := os.Symlink(realZip, linkZip); err != nil {
		t.Fatal(err)
	}
	if _, err := Build(context.Background(), Options{
		RepoDir: repo, RunID: string(runID), OutPath: linkZip, Format: FormatZip, Force: true,
	}); err == nil {
		t.Fatal("expected refusal for symlinked zip output")
	}

	// Symlinked dir target.
	realDir := filepath.Join(tmp, "realdir")
	if err := os.MkdirAll(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	linkDir := filepath.Join(tmp, "linkdir")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Fatal(err)
	}
	if _, err := Build(context.Background(), Options{
		RepoDir: repo, RunID: string(runID), OutPath: linkDir, Format: FormatDir, Force: true,
	}); err == nil {
		t.Fatal("expected refusal for symlinked dir output")
	}
}

func TestBuildExcludesBrowserProfilesAndIsolatesScenarioPrefix(t *testing.T) {
	repo := t.TempDir()
	semarDir := filepath.Join(repo, ".semar")
	store, err := evidence.Open(semarDir)
	if err != nil {
		t.Fatal(err)
	}
	runID := domain.RunID("r-20261129T120000Z-aaaa")
	evRun, err := store.NewRun(runID)
	if err != nil {
		t.Fatal(err)
	}
	// Browser profile inside run dir must be excluded.
	if err := evRun.WriteFile("exchanges/SHOP-1/profiles/cookies.db", []byte("COOKIE_SECRET")); err != nil {
		t.Fatal(err)
	}
	// Evidence files under crashes/: SHOP-1.log and SHOP-1-crash.log belong to SHOP-1,
	// while SHOP-1-02.log belongs to SHOP-1-02 and MUST NOT leak into SHOP-1 bundle.
	if err := evRun.WriteFile("crashes/SHOP-1.log", []byte("shop1 log")); err != nil {
		t.Fatal(err)
	}
	if err := evRun.WriteFile("crashes/SHOP-1-crash.log", []byte("shop1 crash")); err != nil {
		t.Fatal(err)
	}
	if err := evRun.WriteFile("crashes/SHOP-1-02.log", []byte("shop1-02 secret log")); err != nil {
		t.Fatal(err)
	}
	if err := evRun.Close(domain.Run{
		ID:          runID,
		Environment: "staging; rm -rf /",
		StartedAt:   time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC),
		EndedAt:     time.Date(2026, 11, 29, 12, 1, 0, 0, time.UTC),
		BuildsEnd: []domain.BuildRef{
			{Service: "api svc", Commit: "deadbeef1234"},
		},
		Results: []domain.ScenarioResult{
			{Scenario: "SHOP-1", Outcome: domain.OutcomeFailed},
			{Scenario: "SHOP-1-02", Outcome: domain.OutcomePassed},
		},
	}); err != nil {
		t.Fatal(err)
	}

	raw, _, err := BuildBytes(context.Background(), Options{RepoDir: repo, RunID: string(runID), ScenarioID: "SHOP-1"})
	if err != nil {
		t.Fatalf("BuildBytes failed: %v", err)
	}
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string][]byte{}
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(rc)
		_ = rc.Close()
		seen[f.Name] = buf.Bytes()
	}
	if _, ok := seen["evidence/crashes/SHOP-1.log"]; !ok {
		t.Error("expected evidence/crashes/SHOP-1.log in bundle")
	}
	if _, ok := seen["evidence/crashes/SHOP-1-crash.log"]; !ok {
		t.Error("expected evidence/crashes/SHOP-1-crash.log in bundle")
	}
	if _, ok := seen["evidence/crashes/SHOP-1-02.log"]; ok {
		t.Error("SHOP-1-02.log leaked into SHOP-1 bundle")
	}
	for name := range seen {
		if strings.Contains(name, "profiles") || strings.Contains(name, "cookies.db") {
			t.Errorf("browser profile file %q leaked into bundle", name)
		}
	}
	// Verify README shell-quotes unsafe environment and build service values.
	readme := string(seen["README.md"])
	if !strings.Contains(readme, "--env 'staging; rm -rf /'") {
		t.Errorf("expected shell-quoted --env in README.md:\n%s", readme)
	}
	if !strings.Contains(readme, "--build 'api svc=deadbee'") {
		t.Errorf("expected shell-quoted --build in README.md:\n%s", readme)
	}
}

func TestBuildDirOverwriteProtectionAndForceClean(t *testing.T) {
	repo, runID := setupReproRepo(t)
	outDir := filepath.Join(t.TempDir(), "bundle-dir")

	if _, err := Build(context.Background(), Options{
		RepoDir: repo, RunID: string(runID), OutPath: outDir, Format: FormatDir,
	}); err != nil {
		t.Fatalf("initial dir build failed: %v", err)
	}
	// Add a stale file in outDir.
	stale := filepath.Join(outDir, "stale.txt")
	if err := os.WriteFile(stale, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Overwrite without Force must fail.
	if _, err := Build(context.Background(), Options{
		RepoDir: repo, RunID: string(runID), OutPath: outDir, Format: FormatDir,
	}); err == nil {
		t.Fatal("expected error overwriting existing dir without Force")
	}
	// Overwrite with Force must succeed and remove stale file.
	if _, err := Build(context.Background(), Options{
		RepoDir: repo, RunID: string(runID), OutPath: outDir, Format: FormatDir, Force: true,
	}); err != nil {
		t.Fatalf("dir overwrite with Force failed: %v", err)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("expected stale file to be removed on --force dir overwrite")
	}
}

func TestBuildDirForceRefusesUnrelatedDirectory(t *testing.T) {
	repo, runID := setupReproRepo(t)
	outDir := t.TempDir()
	keep := filepath.Join(outDir, "precious.txt")
	if err := os.WriteFile(keep, []byte("mine"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := Build(context.Background(), Options{
		RepoDir: repo, RunID: string(runID), OutPath: outDir, Format: FormatDir, Force: true,
	})
	if err == nil || !strings.Contains(err.Error(), "refusing to replace") {
		t.Fatalf("expected refusal, got %v", err)
	}
	if _, statErr := os.Stat(keep); statErr != nil {
		t.Fatalf("unrelated file was removed: %v", statErr)
	}
	// An empty directory is fine.
	empty := filepath.Join(t.TempDir(), "empty")
	if err := os.Mkdir(empty, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := Build(context.Background(), Options{
		RepoDir: repo, RunID: string(runID), OutPath: empty, Format: FormatDir, Force: true,
	}); err != nil {
		t.Fatalf("empty dir with Force failed: %v", err)
	}
}

func TestBuildDirForceRefusesRepoRoot(t *testing.T) {
	repo, runID := setupReproRepo(t)
	// Make repo look like a previous bundle so only the root guard can stop it.
	if err := os.WriteFile(filepath.Join(repo, "manifest.json"), []byte(`{"schema":1,"runId":"x"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, out := range []string{repo, filepath.Dir(repo)} {
		_, err := Build(context.Background(), Options{
			RepoDir: repo, RunID: string(runID), OutPath: out, Format: FormatDir, Force: true,
		})
		if err == nil || !strings.Contains(err.Error(), "repository or working directory") {
			t.Fatalf("out=%s: expected refusal, got %v", out, err)
		}
	}
	if _, err := os.Stat(filepath.Join(repo, ".semar")); err != nil {
		t.Fatalf("repo was damaged: %v", err)
	}
}

func TestBuildRedactsScriptsAndScenarioExcludesOthers(t *testing.T) {
	repo, runID := setupReproRepo(t)
	scriptPath := filepath.Join(repo, ".semar", "store", "scripts", "SHOP-1-01", "h111111.yaml")
	orig, err := os.ReadFile(scriptPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(scriptPath, append(orig, []byte("# token SUPERSECRETTOKEN123\n")...), 0o600); err != nil {
		t.Fatal(err)
	}
	data, res, err := BuildBytes(context.Background(), Options{
		RepoDir: repo, RunID: string(runID), ScenarioID: "SHOP-1-01",
		Secrets: func() []string { return []string{"SUPERSECRETTOKEN123"} },
	})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Manifest.Redacted {
		t.Fatal("manifest should report redacted")
	}
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	sawScript := false
	for _, f := range zr.File {
		if f.Name == "report.md" || f.Name == "report.html" || f.Name == "summary.md" {
			t.Fatalf("whole-run file %s bundled with --scenario", f.Name)
		}
		rc, _ := f.Open()
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(rc)
		_ = rc.Close()
		if strings.HasPrefix(f.Name, "script/") {
			sawScript = true
		}
		if bytes.Contains(buf.Bytes(), []byte("SUPERSECRETTOKEN123")) {
			t.Fatalf("secret leaked in %s", f.Name)
		}
		if bytes.Contains(buf.Bytes(), []byte("SHOP-1-02")) && f.Name != "manifest.json" {
			t.Fatalf("other scenario ID in %s", f.Name)
		}
	}
	if !sawScript {
		t.Fatal("script not bundled")
	}
}

func TestIsText(t *testing.T) {
	if !isText([]byte("hello\n")) || isText([]byte{0x89, 'P', 0, 1}) || isText([]byte{0xff, 0xfe}) {
		t.Fatal("isText misclassified")
	}
}
