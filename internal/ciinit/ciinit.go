// Package ciinit generates GitHub Actions and GitLab CI workflows for running Semar in CI.
package ciinit

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/jancuk/semar/internal/atomicfile"
	"github.com/jancuk/semar/internal/idcheck"
	"github.com/jancuk/semar/internal/vcs"
)

const (
	ProviderGitHub = "github"
	ProviderGitLab = "gitlab"

	DefaultBranch    = "main"
	DefaultGoVersion = "1.26"
	MaxRetries       = 5

	workflowFileMode os.FileMode = 0o644
)

var (
	// branchRE allows safe git branch names without whitespace, quotes, or shell/YAML metacharacters.
	branchRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,127}$`)
	// suiteRE matches Semar's @suite: tag format (lower-case letters, digits, hyphen).
	suiteRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)
	// envVarRE matches safe POSIX environment variable names.
	envVarRE = regexp.MustCompile(`^[A-Z_][A-Z0-9_]*$`)
	// goVersionRE matches Go versions like 1.26 or 1.26.0.
	goVersionRE = regexp.MustCompile(`^1\.[0-9]{1,3}(\.[0-9]{1,3})?$`)
)

// Options controls CI workflow generation.
type Options struct {
	RepoDir        string
	Provider       string // "github", "gitlab", or "" to auto-detect from git origin
	Suite          string // optional suite name; auto-detects "smoke" if @suite:smoke exists
	Env            string // optional --env name
	Retries        int    // 0..5
	Branch         string // default branch; auto-detected from git or "main"
	PRComment      bool   // include PR/MR summary comment step
	Force          bool   // overwrite existing file
	SecretEnvNames []string
	HasSmokeSuite  bool
}

// ResolvedConfig holds validated, resolved values used to render the workflow.
type ResolvedConfig struct {
	Provider       string
	RelPath        string
	Suite          string
	Env            string
	Retries        int
	Branch         string
	GoVersion      string
	PRComment      bool
	SecretEnvNames []string
}

// Result reports what Generate wrote.
type Result struct {
	Config  ResolvedConfig
	OutPath string
	Content string
}

// Generate detects defaults, validates inputs, renders the CI workflow, and writes it atomically.
func Generate(ctx context.Context, opts Options) (Result, error) {
	cfg, err := Resolve(ctx, opts)
	if err != nil {
		return Result{}, err
	}
	var content string
	switch cfg.Provider {
	case ProviderGitHub:
		content = renderGitHubWorkflow(cfg)
	case ProviderGitLab:
		content = renderGitLabCI(cfg)
	default:
		return Result{}, fmt.Errorf("unsupported provider %q", cfg.Provider)
	}

	repoDir := opts.RepoDir
	if repoDir == "" {
		repoDir = "."
	}
	root, err := os.OpenRoot(repoDir)
	if err != nil {
		return Result{}, fmt.Errorf("open repository root %s: %w", repoDir, err)
	}
	defer root.Close()

	relFS := filepath.FromSlash(cfg.RelPath)
	if dir := filepath.Dir(relFS); dir != "." && dir != "" {
		if _, err := atomicfile.MkdirIn(root, dir); err != nil {
			return Result{}, err
		}
	}
	if info, err := root.Lstat(relFS); err == nil {
		if info.Mode()&fs.ModeSymlink != 0 {
			return Result{}, fmt.Errorf("refusing to write through symbolic link %s", cfg.RelPath)
		}
		if info.IsDir() {
			return Result{}, fmt.Errorf("%s is a directory", cfg.RelPath)
		}
		if !opts.Force {
			return Result{}, fmt.Errorf("%s already exists; use --force to overwrite", cfg.RelPath)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return Result{}, err
	}

	if opts.Force {
		if err := atomicfile.WriteIn(root, relFS, []byte(content), workflowFileMode); err != nil {
			return Result{}, err
		}
	} else {
		if err := atomicfile.WriteNewIn(root, relFS, []byte(content), workflowFileMode); err != nil {
			return Result{}, err
		}
	}

	absOut, err := filepath.Abs(filepath.Join(repoDir, relFS))
	if err != nil {
		absOut = filepath.Join(repoDir, relFS)
	}
	return Result{
		Config:  cfg,
		OutPath: absOut,
		Content: content,
	}, nil
}

// Resolve validates and fills in defaults for Options without writing to disk.
func Resolve(ctx context.Context, opts Options) (ResolvedConfig, error) {
	repoDir := opts.RepoDir
	if repoDir == "" {
		repoDir = "."
	}

	if opts.Retries < 0 || opts.Retries > MaxRetries {
		return ResolvedConfig{}, fmt.Errorf("--retries must be between 0 and %d, got %d", MaxRetries, opts.Retries)
	}

	provider := strings.ToLower(strings.TrimSpace(opts.Provider))
	if provider == "" {
		provider = detectProvider(ctx, repoDir)
	}
	if provider != ProviderGitHub && provider != ProviderGitLab {
		return ResolvedConfig{}, fmt.Errorf("unsupported --provider %q: use github or gitlab", opts.Provider)
	}

	branch := strings.TrimSpace(opts.Branch)
	if branch == "" {
		branch = detectDefaultBranch(ctx, repoDir)
	}
	if err := validateBranch(branch); err != nil {
		return ResolvedConfig{}, err
	}

	suite := strings.TrimSpace(opts.Suite)
	if suite == "" && opts.HasSmokeSuite {
		suite = "smoke"
	}
	if suite != "" {
		if !suiteRE.MatchString(suite) {
			return ResolvedConfig{}, fmt.Errorf("invalid --suite %q: use lower-case letters, digits, and hyphens only", suite)
		}
	}

	envName := strings.TrimSpace(opts.Env)
	if envName != "" {
		if err := idcheck.Check("environment name", envName); err != nil {
			return ResolvedConfig{}, err
		}
	}

	var safeSecrets []string
	for _, name := range opts.SecretEnvNames {
		if envVarRE.MatchString(name) {
			safeSecrets = append(safeSecrets, name)
		}
	}

	goVer := detectGoVersion(repoDir)
	relPath := ".github/workflows/semar.yml"
	if provider == ProviderGitLab {
		relPath = ".gitlab-ci.yml"
	}

	return ResolvedConfig{
		Provider:       provider,
		RelPath:        relPath,
		Suite:          suite,
		Env:            envName,
		Retries:        opts.Retries,
		Branch:         branch,
		GoVersion:      goVer,
		PRComment:      opts.PRComment,
		SecretEnvNames: sortedUnique(safeSecrets),
	}, nil
}

func validateBranch(b string) error {
	if !branchRE.MatchString(b) || strings.Contains(b, "..") || strings.HasSuffix(b, "/") || strings.Contains(b, "//") {
		return fmt.Errorf("invalid --branch %q: contains unsafe characters", b)
	}
	return nil
}

func detectProvider(ctx context.Context, repoDir string) string {
	g, err := vcs.Open(repoDir)
	if err != nil {
		return ProviderGitHub
	}
	remote, err := g.RemoteURL(ctx, "origin")
	if err != nil {
		return ProviderGitHub
	}
	return providerFromRemoteURL(remote)
}

func providerFromRemoteURL(remote string) string {
	host := remoteHost(remote)
	if strings.Contains(host, "gitlab") {
		return ProviderGitLab
	}
	return ProviderGitHub
}

func remoteHost(remote string) string {
	r := strings.TrimSpace(remote)
	if r == "" {
		return ""
	}
	if strings.Contains(r, "://") {
		u, err := url.Parse(r)
		if err != nil {
			return ""
		}
		return strings.ToLower(u.Hostname())
	}
	// SCP-like syntax: [user@]host:path
	if at := strings.Index(r, "@"); at >= 0 {
		r = r[at+1:]
	}
	host, _, ok := strings.Cut(r, ":")
	if !ok {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(host))
}

func detectDefaultBranch(ctx context.Context, repoDir string) string {
	g, err := vcs.Open(repoDir)
	if err != nil {
		return DefaultBranch
	}
	if b, err := g.DefaultBranch(ctx, "origin"); err == nil && b != "" && validateBranch(b) == nil {
		return b
	}
	if b, err := g.CurrentBranch(ctx); err == nil && b != "" && validateBranch(b) == nil {
		return b
	}
	return DefaultBranch
}

func detectGoVersion(repoDir string) string {
	root, err := os.OpenRoot(repoDir)
	if err != nil {
		return DefaultGoVersion
	}
	defer root.Close()
	info, err := root.Lstat("go.mod")
	if err != nil || !info.Mode().IsRegular() {
		return DefaultGoVersion
	}
	f, err := root.Open("go.mod")
	if err != nil {
		return DefaultGoVersion
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if rest, ok := strings.CutPrefix(line, "go "); ok {
			ver := strings.TrimSpace(rest)
			if goVersionRE.MatchString(ver) {
				// Trim patch version if present? Keep major.minor for clean docker tags & setup-go.
				parts := strings.Split(ver, ".")
				if len(parts) >= 2 {
					return parts[0] + "." + parts[1]
				}
				return ver
			}
		}
	}
	return DefaultGoVersion
}
