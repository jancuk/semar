// Package repro builds self-contained, redacted bug reproduction bundles from stored runs.
package repro

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jancuk/semar/internal/atomicfile"
	"github.com/jancuk/semar/internal/config"
	"github.com/jancuk/semar/internal/domain"
	"github.com/jancuk/semar/internal/evidence"
	"github.com/jancuk/semar/internal/flow"
	"github.com/jancuk/semar/internal/idcheck"
	"github.com/jancuk/semar/internal/redact"
	"github.com/jancuk/semar/internal/script"
)

const (
	// SchemaVersion is the manifest schema version.
	SchemaVersion = 1

	// MaxBundleBytes caps the total uncompressed bytes placed into a repro bundle.
	MaxBundleBytes int64 = 64 << 20

	FormatZip = "zip"
	FormatDir = "dir"

	dirPerm  os.FileMode = 0o755
	filePerm os.FileMode = 0o644
)

// Options controls what Build includes and where it writes.
type Options struct {
	RepoDir      string
	RunID        string // run ID, "latest", or "" (defaults to latest)
	ScenarioID   string // optional: export only this scenario from the run
	OutPath      string // output zip file or directory path; optional for BuildBytes
	Format       string // "zip" (default) or "dir"
	Force        bool   // overwrite existing output path
	Now          func() time.Time
	Secrets      func() []string
	RedactConfig config.Redact
}

// Manifest describes the contents and integrity hashes of a repro bundle.
type Manifest struct {
	Schema    int       `json:"schema"`
	RunID     string    `json:"runId"`
	Scenarios []string  `json:"scenarios"`
	CreatedAt time.Time `json:"createdAt"`
	Redacted  bool      `json:"redacted"`
	// Unscrubbed lists binary files (screenshots, archives) copied as is because
	// the text redactor cannot inspect them.
	Unscrubbed []string          `json:"unscrubbed,omitempty"`
	Files      map[string]string `json:"files"`
}

// Result summarizes a built repro bundle.
type Result struct {
	RunID      domain.RunID
	Scenarios  []domain.ScenarioID
	OutPath    string
	Format     string
	FileCount  int
	TotalBytes int64
	Manifest   Manifest
}

// Build creates a redacted repro bundle and writes it as a zip archive or directory.
func Build(ctx context.Context, opts Options) (Result, error) {
	format, err := normalizeFormat(opts.Format)
	if err != nil {
		return Result{}, err
	}
	b, res, err := collect(ctx, opts)
	if err != nil {
		return Result{}, err
	}
	outPath := opts.OutPath
	if outPath == "" {
		base := "semar-repro-" + string(res.RunID)
		if format == FormatZip {
			base += ".zip"
		}
		outPath = base
	}
	absOut, err := filepath.Abs(outPath)
	if err != nil {
		return Result{}, fmt.Errorf("resolve output path: %w", err)
	}
	res.OutPath = absOut
	res.Format = format

	if format == FormatZip {
		data, err := encodeZip(b.entries)
		if err != nil {
			return Result{}, err
		}
		if err := writeZipFile(absOut, data, opts.Force); err != nil {
			return Result{}, err
		}
		return res, nil
	}
	if err := writeDirBundle(absOut, b.entries, opts.Force, protectedPaths(opts.RepoDir)); err != nil {
		return Result{}, err
	}
	return res, nil
}

// BuildBytes creates a redacted repro bundle as an in-memory zip archive.
func BuildBytes(ctx context.Context, opts Options) ([]byte, Result, error) {
	b, res, err := collect(ctx, opts)
	if err != nil {
		return nil, Result{}, err
	}
	data, err := encodeZip(b.entries)
	if err != nil {
		return nil, Result{}, err
	}
	res.Format = FormatZip
	return data, res, nil
}

func normalizeFormat(f string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(f)) {
	case "", FormatZip:
		return FormatZip, nil
	case FormatDir:
		return FormatDir, nil
	default:
		return "", fmt.Errorf("unsupported --format %q: use zip or dir", f)
	}
}

type bundleBuilder struct {
	entries map[string][]byte
	total   int64
}

func newBundleBuilder() *bundleBuilder {
	return &bundleBuilder{entries: map[string][]byte{}}
}

func (b *bundleBuilder) add(bundlePath string, data []byte) error {
	clean, err := cleanBundlePath(bundlePath)
	if err != nil {
		return err
	}
	if prev, ok := b.entries[clean]; ok {
		b.total -= int64(len(prev))
	}
	if b.total+int64(len(data)) > MaxBundleBytes {
		return fmt.Errorf("repro bundle exceeds the %d MiB limit at %s", MaxBundleBytes>>20, clean)
	}
	b.entries[clean] = bytes.Clone(data)
	b.total += int64(len(data))
	return nil
}

func cleanBundlePath(p string) (string, error) {
	if strings.ContainsRune(p, '\\') {
		return "", fmt.Errorf("invalid bundle path %q", p)
	}
	if strings.HasPrefix(p, "/") {
		return "", fmt.Errorf("bundle path %q must be relative", p)
	}
	clean := path.Clean(p)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || strings.Contains(clean, "/../") {
		return "", fmt.Errorf("bundle path %q escapes bundle root", p)
	}
	return clean, nil
}

func collect(ctx context.Context, opts Options) (*bundleBuilder, Result, error) {
	if err := ctx.Err(); err != nil {
		return nil, Result{}, err
	}
	repoDir := opts.RepoDir
	if repoDir == "" {
		repoDir = "."
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	semarPath := filepath.Join(repoDir, ".semar")
	if info, err := os.Lstat(semarPath); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, Result{}, fmt.Errorf("no .semar directory found in %s", repoDir)
		}
		return nil, Result{}, err
	} else if info.Mode()&fs.ModeSymlink != 0 || !info.IsDir() {
		return nil, Result{}, fmt.Errorf("%s must be a real directory", semarPath)
	}

	store, err := evidence.Open(semarPath)
	if err != nil {
		return nil, Result{}, err
	}

	run, err := resolveRun(store, opts.RunID)
	if err != nil {
		return nil, Result{}, err
	}

	selected, err := selectScenarios(run, opts.ScenarioID)
	if err != nil {
		return nil, Result{}, err
	}

	repoRoot, err := os.OpenRoot(repoDir)
	if err != nil {
		return nil, Result{}, fmt.Errorf("open repository root: %w", err)
	}
	defer repoRoot.Close()

	b := newBundleBuilder()
	selectedSet := make(map[domain.ScenarioID]bool, len(selected))
	scenarioIDs := make([]domain.ScenarioID, 0, len(selected))
	scenarioStrings := make([]string, 0, len(selected))
	for _, sr := range selected {
		if err := idcheck.Check("scenario ID", string(sr.Scenario)); err != nil {
			return nil, Result{}, err
		}
		selectedSet[sr.Scenario] = true
		scenarioIDs = append(scenarioIDs, sr.Scenario)
		scenarioStrings = append(scenarioStrings, string(sr.Scenario))
	}

	// 1. Bundle .feature files for selected scenarios.
	featurePaths := findFeatureFiles(repoRoot, selectedSet)
	for _, sid := range scenarioIDs {
		rel, ok := featurePaths[sid]
		if !ok {
			continue
		}
		data, err := readRegularInRoot(repoRoot, rel, MaxBundleBytes-b.total)
		if err != nil {
			return nil, Result{}, err
		}
		if err := b.add("scenario/"+string(sid)+".feature", data); err != nil {
			return nil, Result{}, err
		}
	}

	// 2. Bundle scripts and discover referenced screens & flows.
	refApps := map[string]bool{}
	refFlows := map[string]bool{}
	for _, sr := range selected {
		for _, fl := range sr.Flows {
			if fl.ID != "" {
				refFlows[fl.ID] = true
			}
		}
		scriptRel, hashName := findScriptFile(repoRoot, sr)
		if scriptRel == "" {
			continue
		}
		data, err := readRegularInRoot(repoRoot, scriptRel, MaxBundleBytes-b.total)
		if err != nil {
			return nil, Result{}, err
		}
		target := "script/" + hashName + ".yaml"
		if _, exists := b.entries[target]; exists {
			target = "script/" + string(sr.Scenario) + "-" + hashName + ".yaml"
		}
		if err := b.add(target, data); err != nil {
			return nil, Result{}, err
		}
		if sc, parseErr := script.Parse(data, scriptRel); parseErr == nil {
			collectScriptRefs(sc, refApps, refFlows)
		}
	}

	// 3. Bundle referenced flows (including nested uses up to flow.MaxDepth).
	bundledFlows := map[string]bool{}
	queue := slices.Sorted(mapKeys(refFlows))
	for depth := 0; depth <= flow.MaxDepth && len(queue) > 0; depth++ {
		var next []string
		for _, fid := range queue {
			if bundledFlows[fid] {
				continue
			}
			if err := idcheck.Check("flow ID", fid); err != nil {
				continue
			}
			rel := filepath.Join(".semar", "flows", fid+".yaml")
			data, err := readRegularInRoot(repoRoot, rel, MaxBundleBytes-b.total)
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return nil, Result{}, err
			}
			if err := b.add("flows/"+fid+".yaml", data); err != nil {
				return nil, Result{}, err
			}
			bundledFlows[fid] = true
			if parsed, parseErr := flow.Parse(data, rel, fid); parseErr == nil {
				for _, st := range parsed.Steps {
					if st.Use != "" && !bundledFlows[st.Use] {
						next = append(next, st.Use)
					}
					if st.Mobile != nil && st.Mobile.App != "" {
						refApps[st.Mobile.App] = true
					}
				}
			}
		}
		queue = next
	}

	// 4. Bundle referenced screens.
	for _, app := range slices.Sorted(mapKeys(refApps)) {
		if err := idcheck.Check("app name", app); err != nil {
			continue
		}
		rel := filepath.Join(".semar", "screens", app+".yaml")
		data, err := readRegularInRoot(repoRoot, rel, MaxBundleBytes-b.total)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, Result{}, err
		}
		if err := b.add("screens/"+app+".yaml", data); err != nil {
			return nil, Result{}, err
		}
	}

	// 5. Bundle run reports (report.html, report.md, summary.md). These cover every
	// scenario in the run, so they are left out when a single scenario is exported.
	runRelBase := filepath.Join(".semar", "runs", string(run.ID))
	reportNames := []string{"report.html", "report.md", "summary.md"}
	if opts.ScenarioID != "" {
		reportNames = nil
	}
	for _, name := range reportNames {
		rel := filepath.Join(runRelBase, name)
		data, err := readRegularInRoot(repoRoot, rel, MaxBundleBytes-b.total)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, Result{}, err
		}
		if err := b.add(name, data); err != nil {
			return nil, Result{}, err
		}
	}

	// 6. Bundle filtered evidence for selected scenarios.
	if err := collectEvidence(ctx, repoRoot, runRelBase, selectedSet, b); err != nil {
		return nil, Result{}, err
	}

	// 6b. Redact every text file; binaries are copied as is and listed in the manifest.
	red, err := newRedactor(opts.RedactConfig, opts.Secrets)
	if err != nil {
		return nil, Result{}, err
	}
	var unscrubbed []string
	for _, name := range slices.Sorted(mapKeys(b.entries)) {
		data := b.entries[name]
		if !isText(data) {
			unscrubbed = append(unscrubbed, name)
			continue
		}
		if err := b.add(name, []byte(red.Text(string(data)))); err != nil {
			return nil, Result{}, err
		}
	}

	// 7. Generate and scrub README.md.
	readme := buildREADME(run, selected, b.entries)
	scrubbed, err := scrubText(readme, opts.RedactConfig, opts.Secrets)
	if err != nil {
		return nil, Result{}, err
	}
	if err := b.add("README.md", []byte(scrubbed)); err != nil {
		return nil, Result{}, err
	}

	// 8. Build manifest.json with SHA-256 of every bundled file.
	manifest := Manifest{
		Schema:     SchemaVersion,
		RunID:      string(run.ID),
		Scenarios:  scenarioStrings,
		CreatedAt:  nowFn().UTC().Truncate(time.Second),
		Redacted:   true,
		Unscrubbed: unscrubbed,
		Files:      make(map[string]string, len(b.entries)),
	}
	for name, data := range b.entries {
		sum := sha256.Sum256(data)
		manifest.Files[name] = hex.EncodeToString(sum[:])
	}
	manifestBytes, err := atomicfile.EncodeJSON(manifest)
	if err != nil {
		return nil, Result{}, fmt.Errorf("encode manifest.json: %w", err)
	}
	if err := b.add("manifest.json", manifestBytes); err != nil {
		return nil, Result{}, err
	}

	res := Result{
		RunID:      run.ID,
		Scenarios:  scenarioIDs,
		FileCount:  len(b.entries),
		TotalBytes: b.total,
		Manifest:   manifest,
	}
	return b, res, nil
}

func resolveRun(store *evidence.Store, runArg string) (domain.Run, error) {
	if runArg == "" || runArg == "latest" {
		ids, err := store.Runs()
		if err != nil {
			return domain.Run{}, err
		}
		if len(ids) == 0 {
			return domain.Run{}, errors.New("no stored runs found in .semar/runs")
		}
		for _, id := range ids {
			run, _, err := store.LoadRun(id)
			if errors.Is(err, evidence.ErrInterrupted) {
				continue
			}
			if err != nil {
				return domain.Run{}, err
			}
			if err := validateLoadedRun(run, id); err != nil {
				return domain.Run{}, err
			}
			return run, nil
		}
		return domain.Run{}, errors.New("no completed run found in .semar/runs")
	}
	if err := idcheck.Check("run ID", runArg); err != nil {
		return domain.Run{}, err
	}
	expectedID := domain.RunID(runArg)
	run, _, err := store.LoadRun(expectedID)
	if err != nil {
		return domain.Run{}, err
	}
	if err := validateLoadedRun(run, expectedID); err != nil {
		return domain.Run{}, err
	}
	return run, nil
}

func validateLoadedRun(run domain.Run, expectedID domain.RunID) error {
	if err := idcheck.Check("run ID", string(run.ID)); err != nil {
		return fmt.Errorf("invalid run ID in run.json: %w", err)
	}
	if run.ID != expectedID {
		return fmt.Errorf("run.json ID %q does not match run directory %q", run.ID, expectedID)
	}
	return nil
}

func selectScenarios(run domain.Run, scenarioArg string) ([]domain.ScenarioResult, error) {
	if scenarioArg != "" {
		if err := idcheck.Check("scenario ID", scenarioArg); err != nil {
			return nil, err
		}
		target := domain.ScenarioID(scenarioArg)
		for _, r := range run.Results {
			if r.Scenario == target {
				return []domain.ScenarioResult{r}, nil
			}
		}
		return nil, fmt.Errorf("scenario %s was not found in run %s", scenarioArg, run.ID)
	}
	if len(run.Results) == 0 {
		return nil, fmt.Errorf("run %s has no scenario results", run.ID)
	}
	var failed []domain.ScenarioResult
	for _, r := range run.Results {
		if r.Outcome != domain.OutcomePassed {
			failed = append(failed, r)
		}
	}
	if len(failed) > 0 {
		return failed, nil
	}
	return slices.Clone(run.Results), nil
}

func findFeatureFiles(root *os.Root, selected map[domain.ScenarioID]bool) map[domain.ScenarioID]string {
	out := map[domain.ScenarioID]string{}
	base := filepath.Join(".semar", "scenarios")
	if info, err := root.Lstat(base); err != nil || info.Mode()&fs.ModeSymlink != 0 || !info.IsDir() {
		return out
	}
	_ = fs.WalkDir(root.FS(), ".semar/scenarios", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if d.IsDir() || !d.Type().IsRegular() || filepath.Ext(p) != ".feature" {
			return nil
		}
		id := domain.ScenarioID(strings.TrimSuffix(d.Name(), ".feature"))
		if selected[id] {
			out[id] = filepath.FromSlash(p)
		}
		return nil
	})
	return out
}

func findScriptFile(root *os.Root, sr domain.ScenarioResult) (rel, hashName string) {
	candidates := []domain.Hash{}
	if sr.ScriptHash != "" {
		candidates = append(candidates, sr.ScriptHash)
	}
	if sr.ExpectHash != "" && sr.ExpectHash != sr.ScriptHash {
		candidates = append(candidates, sr.ExpectHash)
	}
	for _, h := range candidates {
		if err := idcheck.Check("expectation hash", string(h)); err != nil {
			continue
		}
		p := filepath.Join(".semar", "store", "scripts", string(sr.Scenario), string(h)+".yaml")
		if info, err := root.Lstat(p); err == nil && info.Mode().IsRegular() {
			return p, string(h)
		}
	}
	// Fallback: pick first valid .yaml script in the scenario's script dir.
	dir := path.Join(".semar", "store", "scripts", string(sr.Scenario))
	entries, err := fs.ReadDir(root.FS(), dir)
	if err != nil {
		return "", ""
	}
	for _, e := range entries {
		if e.IsDir() || e.Type()&fs.ModeSymlink != 0 || !e.Type().IsRegular() {
			continue
		}
		if strings.HasSuffix(e.Name(), ".yaml") {
			h := strings.TrimSuffix(e.Name(), ".yaml")
			if idcheck.Check("expectation hash", h) == nil {
				return filepath.Join(".semar", "store", "scripts", string(sr.Scenario), e.Name()), h
			}
		}
	}
	return "", ""
}

func collectScriptRefs(sc domain.Script, apps, flows map[string]bool) {
	for _, st := range sc.Steps {
		if st.Use != "" {
			flows[st.Use] = true
		}
		if st.Web != nil && st.Web.App != "" {
			apps[st.Web.App] = true
		}
		if st.Mobile != nil && st.Mobile.App != "" {
			apps[st.Mobile.App] = true
		}
	}
}

func collectEvidence(ctx context.Context, root *os.Root, runRelBase string, selected map[domain.ScenarioID]bool, b *bundleBuilder) error {
	runSlash := filepath.ToSlash(runRelBase)
	skipTop := map[string]bool{
		"report.html": true,
		"report.md":   true,
		"summary.md":  true,
		"run.json":    true,
	}
	return fs.WalkDir(root.FS(), runSlash, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if d.Type()&fs.ModeSymlink != 0 {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		rel := strings.TrimPrefix(p, runSlash+"/")
		if rel == p || skipTop[rel] || isForbiddenPath(p) {
			return nil
		}
		if !matchesSelectedEvidence(rel, selected) {
			return nil
		}
		data, err := readRegularInRoot(root, filepath.FromSlash(p), MaxBundleBytes-b.total)
		if err != nil {
			return err
		}
		return b.add("evidence/"+rel, data)
	})
}

func matchesSelectedEvidence(rel string, selected map[domain.ScenarioID]bool) bool {
	parts := strings.Split(rel, "/")
	if len(parts) >= 2 {
		// e.g. exchanges/<scenarioID>/..., screenshots/<scenarioID>/..., crashes/<scenarioID>/..., logcat/<scenarioID>/...
		if selected[domain.ScenarioID(parts[1])] {
			return true
		}
	}
	// Also match top-level files directly under crash/logcat/logs directories named
	// <scenarioID>.<ext>, <scenarioID>_*, or <scenarioID>-<evidenceTag>* (not <scenarioID>-<digits>
	// so SHOP-1 never matches SHOP-1-02).
	if len(parts) == 2 {
		dir := strings.ToLower(parts[0])
		if dir == "crashes" || dir == "crash" || dir == "logcat" || dir == "logs" {
			base := parts[1]
			for sid := range selected {
				if matchesEvidenceFilename(base, string(sid)) {
					return true
				}
			}
		}
	}
	return false
}

func matchesEvidenceFilename(base, sid string) bool {
	if base == sid || strings.HasPrefix(base, sid+".") || strings.HasPrefix(base, sid+"_") {
		return true
	}
	if rest, ok := strings.CutPrefix(base, sid+"-"); ok {
		lower := strings.ToLower(rest)
		for _, tag := range []string{"crash", "logcat", "log", "step", "trace", "stderr", "stdout"} {
			if strings.HasPrefix(lower, tag) {
				return true
			}
		}
	}
	return false
}

func isForbiddenPath(slashPath string) bool {
	lower := strings.ToLower(path.Clean(slashPath))
	base := path.Base(lower)
	if base == "redact.key" || base == "semar.local.yaml" {
		return true
	}
	for _, seg := range strings.Split(lower, "/") {
		if seg == "profiles" || seg == "browser-profiles" || seg == "chrome-profile" {
			return true
		}
	}
	return false
}

func readRegularInRoot(root *os.Root, rel string, limit int64) ([]byte, error) {
	if isForbiddenPath(filepath.ToSlash(rel)) {
		return nil, fmt.Errorf("refusing to include forbidden file %s", rel)
	}
	// Verify every parent component is a real directory (not a symlink).
	if dir := filepath.Dir(rel); dir != "." && dir != "" {
		if err := atomicfile.CheckDirIn(root, dir); err != nil {
			return nil, err
		}
	}
	info, err := root.Lstat(rel)
	if err != nil {
		return nil, err
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		return nil, fmt.Errorf("refusing to follow symlink %s", rel)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("refusing to include non-regular file %s", rel)
	}
	if limit >= 0 && info.Size() > limit {
		return nil, fmt.Errorf("file %s (%d bytes) exceeds remaining bundle budget", rel, info.Size())
	}
	f, err := root.Open(rel)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if limit < 0 {
		limit = MaxBundleBytes
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("file %s exceeds remaining bundle budget", rel)
	}
	return data, nil
}

func buildREADME(run domain.Run, selected []domain.ScenarioResult, entries map[string][]byte) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "# Semar Repro Bundle — %s\n\n", run.ID)
	fmt.Fprintf(&sb, "- **Run ID:** `%s`\n", run.ID)
	if run.Environment != "" {
		if run.EnvironmentKind != "" {
			fmt.Fprintf(&sb, "- **Environment:** `%s` (%s)\n", run.Environment, run.EnvironmentKind)
		} else {
			fmt.Fprintf(&sb, "- **Environment:** `%s`\n", run.Environment)
		}
	}
	if !run.StartedAt.IsZero() {
		fmt.Fprintf(&sb, "- **Started At:** %s\n", run.StartedAt.UTC().Format(time.RFC3339))
	}
	if len(run.BuildsEnd) > 0 {
		sb.WriteString("- **Builds:** ")
		parts := make([]string, len(run.BuildsEnd))
		for i, b := range run.BuildsEnd {
			parts[i] = fmt.Sprintf("`%s@%s`", b.Service, domain.ShortCommit(b.Commit))
		}
		sb.WriteString(strings.Join(parts, ", ") + "\n")
	}
	sb.WriteString("\n## Scenarios\n\n")
	for _, sr := range selected {
		fmt.Fprintf(&sb, "### `%s` — %s\n\n", sr.Scenario, sr.Outcome)
		if len(sr.Reasons) > 0 {
			sb.WriteString("**Reasons:**\n")
			for _, rs := range sr.Reasons {
				if rs.Step != "" {
					fmt.Fprintf(&sb, "- Step `%s`: %s\n", rs.Step, rs.Text)
				} else {
					fmt.Fprintf(&sb, "- %s\n", rs.Text)
				}
			}
			sb.WriteString("\n")
		}
	}

	sb.WriteString("## Reproduce\n\n```sh\n")
	for _, sr := range selected {
		cmd := fmt.Sprintf("semar run --scenario %s", shellQuote(string(sr.Scenario)))
		if run.Environment != "" {
			cmd += " --env " + shellQuote(run.Environment)
		}
		for _, b := range run.BuildsEnd {
			if b.Service != "" && b.Commit != "" && !b.APK {
				cmd += " --build " + shellQuote(b.Service+"="+domain.ShortCommit(b.Commit))
			}
		}
		sb.WriteString(cmd + "\n")
	}
	sb.WriteString("```\n\n## Included Files\n\n")
	names := make([]string, 0, len(entries))
	for k := range entries {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		fmt.Fprintf(&sb, "- `%s`\n", k)
	}
	return sb.String()
}

func newRedactor(cfg config.Redact, secrets func() []string) (*redact.Redactor, error) {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, fmt.Errorf("generate ephemeral redaction key: %w", err)
	}
	red, err := redact.New(cfg, secrets, key)
	if err != nil {
		// Fall back to default redactor if user config has an invalid rule.
		red, err = redact.New(config.Redact{}, secrets, key)
		if err != nil {
			return nil, err
		}
	}
	return red, nil
}

func scrubText(text string, cfg config.Redact, secrets func() []string) (string, error) {
	red, err := newRedactor(cfg, secrets)
	if err != nil {
		return "", err
	}
	return terminalSafe(red.Text(text)), nil
}

// isText reports whether data looks like UTF-8 text the redactor can inspect.
func isText(data []byte) bool {
	return !bytes.Contains(data, []byte{0}) && utf8.Valid(data)
}

// protectedPaths returns the repo root and working directory, resolved, which a
// forced directory overwrite must never delete.
func protectedPaths(repoDir string) []string {
	if repoDir == "" {
		repoDir = "."
	}
	var out []string
	for _, p := range []string{repoDir, "."} {
		abs, err := filepath.Abs(p)
		if err != nil {
			continue
		}
		if real, err := filepath.EvalSymlinks(abs); err == nil {
			abs = real
		}
		out = append(out, abs)
	}
	return out
}

// checkReplaceable refuses to delete a directory that is not empty or a previous bundle,
// or that is (or contains) a protected path.
func checkReplaceable(parentRoot *os.Root, base, absOut string, protected []string) error {
	target := absOut
	if real, err := filepath.EvalSymlinks(absOut); err == nil {
		target = real
	}
	for _, p := range protected {
		rel, err := filepath.Rel(target, p)
		if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return fmt.Errorf("refusing to replace %s: it is or contains the repository or working directory", absOut)
		}
	}
	dirRoot, err := parentRoot.OpenRoot(base)
	if err != nil {
		return fmt.Errorf("open existing output directory %s: %w", absOut, err)
	}
	defer dirRoot.Close()
	entries, err := fs.ReadDir(dirRoot.FS(), ".")
	if err != nil {
		return fmt.Errorf("read existing output directory %s: %w", absOut, err)
	}
	if len(entries) == 0 {
		return nil
	}
	if info, err := dirRoot.Lstat("manifest.json"); err == nil && info.Mode().IsRegular() {
		if f, err := dirRoot.Open("manifest.json"); err == nil {
			defer f.Close()
			var m Manifest
			if json.NewDecoder(io.LimitReader(f, 16<<20)).Decode(&m) == nil && m.Schema > 0 && m.RunID != "" {
				return nil
			}
		}
	}
	return fmt.Errorf("refusing to replace %s: it is not empty and does not look like a previous repro bundle (no manifest.json)", absOut)
}

func terminalSafe(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case unicode.Is(unicode.Cf, r):
		case r == '\n' || r == '\t':
			b.WriteRune(r)
		case r == '\u2028' || r == '\u2029':
			fmt.Fprintf(&b, `\u%04x`, r)
		case unicode.IsControl(r):
			fmt.Fprintf(&b, `\x%02x`, r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

func encodeZip(entries map[string][]byte) ([]byte, error) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	names := make([]string, 0, len(entries))
	for name := range entries {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		clean, err := cleanBundlePath(name)
		if err != nil {
			_ = zw.Close()
			return nil, err
		}
		hdr := &zip.FileHeader{
			Name:     clean,
			Method:   zip.Deflate,
			Modified: time.Unix(0, 0).UTC(),
		}
		hdr.SetMode(filePerm)
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			_ = zw.Close()
			return nil, fmt.Errorf("write zip entry %s: %w", clean, err)
		}
		if _, err := w.Write(entries[name]); err != nil {
			_ = zw.Close()
			return nil, fmt.Errorf("write zip entry %s: %w", clean, err)
		}
	}
	if err := zw.Close(); err != nil {
		return nil, fmt.Errorf("close zip archive: %w", err)
	}
	return buf.Bytes(), nil
}

func writeZipFile(absOut string, data []byte, force bool) error {
	parent := filepath.Dir(absOut)
	name := filepath.Base(absOut)
	if err := os.MkdirAll(parent, dirPerm); err != nil {
		return fmt.Errorf("create output directory %s: %w", parent, err)
	}
	root, err := os.OpenRoot(parent)
	if err != nil {
		return fmt.Errorf("open output directory %s: %w", parent, err)
	}
	defer root.Close()
	if info, err := root.Lstat(name); err == nil {
		if info.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("refusing to write through symlink %s", absOut)
		}
		if info.IsDir() {
			return fmt.Errorf("%s is a directory", absOut)
		}
		if !force {
			return fmt.Errorf("%s already exists; use --force to overwrite", absOut)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if force {
		return atomicfile.WriteIn(root, name, data, filePerm)
	}
	return atomicfile.WriteNewIn(root, name, data, filePerm)
}

func writeDirBundle(absOut string, entries map[string][]byte, force bool, protected []string) error {
	parent := filepath.Dir(absOut)
	base := filepath.Base(absOut)
	if err := os.MkdirAll(parent, dirPerm); err != nil {
		return fmt.Errorf("create output parent %s: %w", parent, err)
	}
	parentRoot, err := os.OpenRoot(parent)
	if err != nil {
		return fmt.Errorf("open output parent %s: %w", parent, err)
	}
	defer parentRoot.Close()

	if info, err := parentRoot.Lstat(base); err == nil {
		if info.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("refusing to write through symlink %s", absOut)
		}
		if !force {
			return fmt.Errorf("%s already exists; use --force to overwrite", absOut)
		}
		if !info.IsDir() {
			return fmt.Errorf("%s exists and is not a directory", absOut)
		}
		if err := checkReplaceable(parentRoot, base, absOut, protected); err != nil {
			return err
		}
		if err := parentRoot.RemoveAll(base); err != nil {
			return fmt.Errorf("remove existing output directory %s: %w", absOut, err)
		}
		if err := parentRoot.Mkdir(base, dirPerm); err != nil {
			return fmt.Errorf("recreate output directory %s: %w", absOut, err)
		}
	} else if errors.Is(err, fs.ErrNotExist) {
		if err := parentRoot.Mkdir(base, dirPerm); err != nil {
			return fmt.Errorf("create output directory %s: %w", absOut, err)
		}
	} else {
		return err
	}

	outRoot, err := parentRoot.OpenRoot(base)
	if err != nil {
		return fmt.Errorf("open output directory %s: %w", absOut, err)
	}
	defer outRoot.Close()

	names := make([]string, 0, len(entries))
	for name := range entries {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		rel := filepath.FromSlash(name)
		if dir := filepath.Dir(rel); dir != "." && dir != "" {
			if _, err := atomicfile.MkdirIn(outRoot, dir); err != nil {
				return err
			}
		}
		if err := atomicfile.WriteIn(outRoot, rel, entries[name], filePerm); err != nil {
			return err
		}
	}
	return nil
}

func mapKeys[K comparable, V any](m map[K]V) func(func(K) bool) {
	return func(yield func(K) bool) {
		for k := range m {
			if !yield(k) {
				return
			}
		}
	}
}

func shellQuote(s string) string {
	if s == "" {
		return "''"
	}
	safe := true
	for i := 0; i < len(s); i++ {
		c := s[i]
		isAlphaNum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		isSafePunct := c == '.' || c == '_' || c == '-' || c == ':' || c == '/' || c == '=' || c == '@' || c == '+'
		if !isAlphaNum && !isSafePunct {
			safe = false
			break
		}
	}
	if safe {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
