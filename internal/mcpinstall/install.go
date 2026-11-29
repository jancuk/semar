package mcpinstall

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/jancuk/semar/internal/atomicfile"
	"github.com/jancuk/semar/internal/config"
	"github.com/jancuk/semar/internal/detect"
	"github.com/jancuk/semar/internal/engine/mobile/android"
)

// ServerEntry is the Semar MCP server definition written into client configs.
type ServerEntry struct {
	Command string
	Args    []string
	Env     map[string]string
}

// InstallOptions controls how Install plans and writes client configs.
type InstallOptions struct {
	Dir        string
	Scope      Scope
	Clients    []Client
	Surfaces   []string // explicit surfaces; nil/empty triggers smart auto-selection
	Env        string
	BinPath    string
	Rules      bool
	DryRun     bool
	Uninstall  bool
	Detect     DetectOptions
	LookupEnv  func(string) (string, bool)
	FindADB    func(func(string) (string, bool), string) (string, error)
	DetectRepo func(context.Context, string) (detect.Result, error)
}

// ClientResult reports what happened (or would happen in dry-run) for one client.
type ClientResult struct {
	Client   Client
	Path     string
	Action   string // "installed", "updated", "removed", "skipped", "would-install", "would-remove"
	Surfaces []string
	Tools    int
	Rendered string
	Warnings []string
	RuleFile string
	RuleNote string
}

// PlanResult aggregates results across all targeted clients.
type PlanResult struct {
	Binary  string
	EnvVars map[string]string
	Results []ClientResult
}

var canonicalSurfaces = []string{"mobile", "web", "api", "journey", "workflow"}

// ToolCount returns the number of MCP tools exposed for the given surfaces.
func ToolCount(surfaces []string, repoMode bool) int {
	total := 0
	seen := map[string]bool{}
	for _, s := range surfaces {
		s = strings.ToLower(strings.TrimSpace(s))
		if seen[s] {
			continue
		}
		seen[s] = true
		switch s {
		case "mobile":
			if repoMode {
				total += 46
			} else {
				total += 34
			}
		case "web":
			total += 14
		case "api":
			total += 3
		case "journey":
			total += 7
		case "workflow":
			total += 5
		}
	}
	return total
}

// ParseSurfaces validates and normalizes a comma-separated list of MCP surface names.
func ParseSurfaces(raw string) ([]string, error) {
	chosen := map[string]bool{}
	for _, part := range strings.Split(raw, ",") {
		name := strings.ToLower(strings.TrimSpace(part))
		if name == "" {
			continue
		}
		if !slices.Contains(canonicalSurfaces, name) {
			return nil, fmt.Errorf("unknown surface %q (choose from %s)", name, strings.Join(canonicalSurfaces, ", "))
		}
		chosen[name] = true
	}
	if len(chosen) == 0 {
		return nil, fmt.Errorf("surfaces list is empty (choose from %s)", strings.Join(canonicalSurfaces, ", "))
	}
	var out []string
	for _, s := range canonicalSurfaces {
		if chosen[s] {
			out = append(out, s)
		}
	}
	return out, nil
}

// CaptureEnv captures strictly non-secret Android tooling variables when present and valid.
// It NEVER captures tokens, passwords, API keys, or arbitrary environment variables.
func CaptureEnv(
	lookup func(string) (string, bool),
	repoDir string,
	findADB func(func(string) (string, bool), string) (string, error),
	stat func(string) (os.FileInfo, error),
) map[string]string {
	if lookup == nil {
		lookup = os.LookupEnv
	}
	if findADB == nil {
		findADB = android.FindADB
	}
	if stat == nil {
		stat = os.Stat
	}
	out := map[string]string{}
	if adb, err := findADB(lookup, repoDir); err == nil && adb != "" {
		out["SEMAR_ADB_BIN"] = adb
	}
	for _, key := range []string{"ANDROID_HOME", "ANDROID_SDK_ROOT"} {
		if v, ok := lookup(key); ok && strings.TrimSpace(v) != "" {
			if info, err := stat(v); err == nil && info.IsDir() {
				out[key] = v
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// ResolveBinary returns the absolute path to the semar binary, resolving symlinks when possible.
func ResolveBinary(override string) (string, error) {
	if trimmed := strings.TrimSpace(override); trimmed != "" {
		return trimmed, nil
	}
	exe, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("resolve semar binary path: %w", err)
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil && resolved != "" {
		return resolved, nil
	}
	return exe, nil
}

type repoSurfaces struct {
	repoMode  bool
	hasAPI    bool
	hasWeb    bool
	hasMobile bool
}

func inspectRepoSurfaces(ctx context.Context, dir string, detectFn func(context.Context, string) (detect.Result, error)) repoSurfaces {
	var rs repoSurfaces
	if cfg, err := config.Load(dir); err == nil {
		rs.repoMode = true
		for _, env := range cfg.Environments {
			for _, svc := range env.Services {
				if svc.BaseURL != "" {
					rs.hasAPI = true
				}
				if svc.Web != nil {
					rs.hasWeb = true
				}
				if svc.Android != nil {
					rs.hasMobile = true
				}
			}
		}
	}
	if detectFn != nil {
		if res, err := detectFn(ctx, dir); err == nil {
			if res.Backend != nil {
				rs.hasAPI = true
			}
			if res.Web != nil {
				rs.hasWeb = true
			}
			if res.Mobile != nil {
				rs.hasMobile = true
			}
		}
	}
	return rs
}

func chooseClientSurfaces(c Client, explicit []string, rs repoSurfaces) ([]string, []string) {
	var warnings []string
	if len(explicit) > 0 {
		n := ToolCount(explicit, rs.repoMode)
		if c.MaxTools > 0 && n > c.MaxTools {
			warnings = append(warnings, fmt.Sprintf("%s has a %d-tool limit, and --surfaces %s exposes %d tools", c.Name, c.MaxTools, strings.Join(explicit, ","), n))
		}
		return slices.Clone(explicit), warnings
	}

	if !rs.repoMode {
		if rs.hasMobile {
			surfaces := []string{"mobile", "workflow"}
			n := ToolCount(surfaces, false)
			if c.MaxTools == 0 || n <= c.MaxTools {
				return surfaces, warnings
			}
			warnings = append(warnings, fmt.Sprintf("omitted mobile surface for %s to stay within its %d-tool limit; pass --surfaces mobile,workflow to enable mobile tools", c.Name, c.MaxTools))
		}
		return []string{"workflow"}, warnings
	}

	var surfaces []string
	switch {
	case rs.hasMobile && (rs.hasWeb || rs.hasAPI):
		if c.MaxTools > 0 {
			// Fit within Cursor's 40-tool budget by omitting mobile when web/api are present.
			if rs.hasWeb {
				surfaces = []string{"web", "api", "workflow"}
			} else {
				surfaces = []string{"api", "workflow"}
			}
			warnings = append(warnings, fmt.Sprintf("omitted mobile surface for %s to stay within its %d-tool limit (%d tools); pass --surfaces mobile,workflow to enable mobile tools", c.Name, c.MaxTools, ToolCount(surfaces, rs.repoMode)))
		} else {
			surfaces = append(surfaces, "mobile")
			if rs.hasWeb {
				surfaces = append(surfaces, "web")
			}
			if rs.hasAPI || rs.hasWeb {
				surfaces = append(surfaces, "api")
			}
			surfaces = append(surfaces, "workflow")
		}
	case rs.hasMobile:
		surfaces = []string{"mobile", "workflow"}
		n := ToolCount(surfaces, rs.repoMode)
		if c.MaxTools > 0 && n > c.MaxTools {
			warnings = append(warnings, fmt.Sprintf("%s has a %d-tool limit, and mobile,workflow exposes %d tools", c.Name, c.MaxTools, n))
		}
	case rs.hasWeb:
		surfaces = []string{"web", "api", "workflow"}
	case rs.hasAPI:
		surfaces = []string{"api", "workflow"}
	default:
		surfaces = []string{"workflow"}
	}
	return surfaces, warnings
}

type plannedClientOp struct {
	res        ClientResult
	cfgPath    string
	baseRoot   string
	updated    []byte
	writeCfg   bool
	ruleRel    string
	ruleData   []byte
	removeRule bool
}

// Install plans and (unless DryRun is true) executes MCP config installation or uninstallation
// across all clients in opts.Clients. All clients are planned and validated before any file is written.
func Install(ctx context.Context, opts InstallOptions) (PlanResult, error) {
	if opts.Scope == "" {
		opts.Scope = ScopeUser
	}
	if opts.Scope != ScopeUser && opts.Scope != ScopeProject {
		return PlanResult{}, fmt.Errorf("invalid scope %q: choose user or project", opts.Scope)
	}
	if opts.Dir == "" {
		opts.Dir = "."
	}
	absDir, err := filepath.Abs(opts.Dir)
	if err != nil {
		return PlanResult{}, fmt.Errorf("resolve repository directory: %w", err)
	}
	if opts.Detect.LookupEnv == nil && opts.LookupEnv != nil {
		opts.Detect.LookupEnv = opts.LookupEnv
	}
	normDetect, err := opts.Detect.normalize()
	if err != nil {
		return PlanResult{}, err
	}
	if len(opts.Clients) == 0 {
		return PlanResult{}, errors.New("no target clients selected")
	}

	var plan PlanResult
	var capturedEnv map[string]string
	if !opts.Uninstall {
		bin, err := ResolveBinary(opts.BinPath)
		if err != nil {
			return PlanResult{}, err
		}
		plan.Binary = bin
		if opts.Scope == ScopeUser {
			capturedEnv = CaptureEnv(opts.LookupEnv, absDir, opts.FindADB, normDetect.Stat)
		}
	}

	detectFn := opts.DetectRepo
	if detectFn == nil && !opts.Uninstall && len(opts.Surfaces) == 0 {
		lookup := opts.LookupEnv
		findADB := opts.FindADB
		detectFn = func(ctx context.Context, d string) (detect.Result, error) {
			return detect.Detect(ctx, d, detect.Options{LookupEnv: lookup, FindADB: findADB})
		}
	}
	var rs repoSurfaces
	if !opts.Uninstall {
		rs = inspectRepoSurfaces(ctx, absDir, detectFn)
	}

	// Phase 1: Plan and validate ALL clients and rule files before writing anything to disk.
	var ops []plannedClientOp
	plannedRules := map[string]bool{}

	for _, c := range opts.Clients {
		cfgPath, err := ConfigPath(c, opts.Scope, absDir, normDetect)
		if err != nil {
			return PlanResult{}, err
		}
		baseRoot := normDetect.HomeDir
		if opts.Scope == ScopeProject {
			baseRoot = absDir
		} else if normDetect.GOOS == "windows" && normDetect.AppData != "" && (c.ID == "vscode" || c.ID == "zed") {
			baseRoot = normDetect.AppData
		}

		if opts.Uninstall {
			op, err := planUninstallClient(c, cfgPath, baseRoot, opts.DryRun)
			if err != nil {
				return PlanResult{}, err
			}
			if opts.Rules {
				rp := RuleFileForClient(c.ID, absDir)
				exists, err := checkRuleFileSafe(absDir, rp.RelPath)
				if err != nil {
					return PlanResult{}, err
				}
				if exists {
					op.res.RuleFile = rp.FullPath
					if !plannedRules[rp.RelPath] {
						op.ruleRel = rp.RelPath
						op.removeRule = true
						plannedRules[rp.RelPath] = true
					}
				}
			}
			ops = append(ops, op)
			continue
		}

		surfaces, warnings := chooseClientSurfaces(c, opts.Surfaces, rs)
		dirArg := absDir
		if opts.Scope == ScopeProject {
			dirArg = "."
		}
		args := []string{"mcp", "--dir", dirArg}
		if opts.Env != "" {
			args = append(args, "--env", opts.Env)
		}
		if len(surfaces) > 0 {
			args = append(args, "--surfaces", strings.Join(surfaces, ","))
		}
		var entryEnv map[string]string
		if opts.Scope == ScopeUser && slices.Contains(surfaces, "mobile") && len(capturedEnv) > 0 {
			entryEnv = capturedEnv
			plan.EnvVars = capturedEnv
		}
		entry := ServerEntry{
			Command: plan.Binary,
			Args:    args,
			Env:     entryEnv,
		}

		op, err := planInstallClient(c, cfgPath, baseRoot, entry, surfaces, rs.repoMode, warnings, opts.DryRun)
		if err != nil {
			return PlanResult{}, err
		}

		if opts.Rules {
			rp := RuleFileForClient(c.ID, absDir)
			if _, err := checkRuleFileSafe(absDir, rp.RelPath); err != nil {
				return PlanResult{}, err
			}
			op.res.RuleFile = rp.FullPath
			op.res.RuleNote = rp.Note
			if !plannedRules[rp.RelPath] {
				op.ruleRel = rp.RelPath
				op.ruleData = []byte(rp.Content)
				plannedRules[rp.RelPath] = true
			}
		}

		ops = append(ops, op)
	}

	// Phase 2: Execute writes (only when not dry-run).
	for i := range ops {
		op := &ops[i]
		if !opts.DryRun {
			if op.writeCfg {
				if err := writeSafeAtomic(op.cfgPath, op.baseRoot, op.updated); err != nil {
					return PlanResult{}, fmt.Errorf("%s (%s): %w", op.res.Client.Name, op.cfgPath, err)
				}
			}
			if op.removeRule && op.ruleRel != "" {
				if err := removeRuleFile(absDir, op.ruleRel); err != nil {
					return PlanResult{}, err
				}
			} else if len(op.ruleData) > 0 && op.ruleRel != "" {
				if err := writeRuleFile(absDir, op.ruleRel, op.ruleData); err != nil {
					return PlanResult{}, err
				}
			}
		}
		plan.Results = append(plan.Results, op.res)
	}
	return plan, nil
}

func planInstallClient(c Client, cfgPath, baseRoot string, entry ServerEntry, surfaces []string, repoMode bool, warnings []string, dryRun bool) (plannedClientOp, error) {
	existing, existed, err := readExistingSafe(cfgPath, baseRoot)
	if err != nil {
		return plannedClientOp{}, err
	}

	var updated []byte
	var strippedComments bool
	switch c.Format {
	case FormatJSON:
		updated, strippedComments, err = mergeJSONConfigWithInfo(existing, c.ContainerKey, c.JSONStyle, entry)
	case FormatTOML:
		updated, err = MergeCodexTOML(existing, entry)
	default:
		return plannedClientOp{}, fmt.Errorf("unsupported format %q for %s", c.Format, c.ID)
	}
	if err != nil {
		return plannedClientOp{}, fmt.Errorf("%s (%s): %w", c.Name, cfgPath, err)
	}
	if strippedComments {
		warnings = append(warnings, fmt.Sprintf("stripped JSONC comments from %s while updating", cfgPath))
	}

	action := "installed"
	if dryRun {
		action = "would-install"
	} else if existed {
		action = "updated"
	}
	res := ClientResult{
		Client:   c,
		Path:     cfgPath,
		Action:   action,
		Surfaces: surfaces,
		Tools:    ToolCount(surfaces, repoMode),
		Rendered: string(updated),
		Warnings: warnings,
	}
	return plannedClientOp{
		res:      res,
		cfgPath:  cfgPath,
		baseRoot: baseRoot,
		updated:  updated,
		writeCfg: !dryRun,
	}, nil
}

func planUninstallClient(c Client, cfgPath, baseRoot string, dryRun bool) (plannedClientOp, error) {
	existing, existed, err := readExistingSafe(cfgPath, baseRoot)
	if err != nil {
		return plannedClientOp{}, err
	}
	res := ClientResult{
		Client: c,
		Path:   cfgPath,
	}
	if !existed {
		res.Action = "skipped"
		return plannedClientOp{res: res}, nil
	}

	var updated []byte
	var removed bool
	var strippedComments bool
	switch c.Format {
	case FormatJSON:
		updated, removed, strippedComments, err = removeJSONConfigWithInfo(existing, c.ContainerKey)
	case FormatTOML:
		updated, removed, err = RemoveCodexTOML(existing)
	default:
		return plannedClientOp{}, fmt.Errorf("unsupported format %q for %s", c.Format, c.ID)
	}
	if err != nil {
		return plannedClientOp{}, fmt.Errorf("%s (%s): %w", c.Name, cfgPath, err)
	}
	if !removed {
		res.Action = "skipped"
		return plannedClientOp{res: res}, nil
	}
	if strippedComments {
		res.Warnings = append(res.Warnings, fmt.Sprintf("stripped JSONC comments from %s while updating", cfgPath))
	}
	res.Rendered = string(updated)
	if dryRun {
		res.Action = "would-remove"
	} else {
		res.Action = "removed"
	}
	return plannedClientOp{
		res:      res,
		cfgPath:  cfgPath,
		baseRoot: baseRoot,
		updated:  updated,
		writeCfg: !dryRun,
	}, nil
}

// stripJSONC strips UTF-8 BOM, // line comments, /* ... */ block comments, and trailing commas
// before } or ] strictly outside JSON string literals.
func stripJSONC(data []byte) ([]byte, bool, error) {
	data = bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})

	// Pass 1: Strip comments outside string literals.
	noComments := make([]byte, 0, len(data))
	inString := false
	escaped := false
	strippedComments := false
	for i := 0; i < len(data); {
		c := data[i]
		if inString {
			noComments = append(noComments, c)
			if escaped {
				escaped = false
			} else if c == '\\' {
				escaped = true
			} else if c == '"' {
				inString = false
			}
			i++
			continue
		}
		if c == '"' {
			inString = true
			noComments = append(noComments, c)
			i++
			continue
		}
		if c == '/' && i+1 < len(data) && data[i+1] == '/' {
			strippedComments = true
			i += 2
			for i < len(data) && data[i] != '\n' {
				i++
			}
			continue
		}
		if c == '/' && i+1 < len(data) && data[i+1] == '*' {
			strippedComments = true
			i += 2
			closed := false
			for i+1 < len(data) {
				if data[i] == '*' && data[i+1] == '/' {
					i += 2
					closed = true
					break
				}
				i++
			}
			if !closed {
				return nil, strippedComments, errors.New("unterminated block comment in JSONC")
			}
			continue
		}
		noComments = append(noComments, c)
		i++
	}

	// Pass 2: Strip trailing commas before } or ] outside string literals.
	out := make([]byte, 0, len(noComments))
	inString = false
	escaped = false
	for i := 0; i < len(noComments); i++ {
		c := noComments[i]
		if inString {
			out = append(out, c)
			if escaped {
				escaped = false
			} else if c == '\\' {
				escaped = true
			} else if c == '"' {
				inString = false
			}
			continue
		}
		if c == '"' {
			inString = true
			out = append(out, c)
			continue
		}
		if c == ',' {
			j := i + 1
			for j < len(noComments) && (noComments[j] == ' ' || noComments[j] == '\t' || noComments[j] == '\r' || noComments[j] == '\n') {
				j++
			}
			if j < len(noComments) && (noComments[j] == '}' || noComments[j] == ']') {
				continue
			}
		}
		out = append(out, c)
	}
	return out, strippedComments, nil
}

// MergeJSONConfig safely merges the "semar" server entry into containerKey while preserving
// all unrelated top-level keys and other MCP server entries.
func MergeJSONConfig(existing []byte, containerKey string, style JSONStyle, entry ServerEntry) ([]byte, error) {
	out, _, err := mergeJSONConfigWithInfo(existing, containerKey, style, entry)
	return out, err
}

func mergeJSONConfigWithInfo(existing []byte, containerKey string, style JSONStyle, entry ServerEntry) ([]byte, bool, error) {
	cleaned, strippedComments, err := stripJSONC(existing)
	if err != nil {
		return nil, strippedComments, fmt.Errorf("parse existing JSON: %w", err)
	}
	top := map[string]json.RawMessage{}
	if len(strings.TrimSpace(string(cleaned))) > 0 {
		if err := json.Unmarshal(cleaned, &top); err != nil {
			return nil, strippedComments, fmt.Errorf("parse existing JSON: %w", err)
		}
		if top == nil {
			top = map[string]json.RawMessage{}
		}
	}

	servers := map[string]json.RawMessage{}
	if raw, ok := top[containerKey]; ok && len(strings.TrimSpace(string(raw))) > 0 && strings.TrimSpace(string(raw)) != "null" {
		if err := json.Unmarshal(raw, &servers); err != nil {
			return nil, strippedComments, fmt.Errorf("parse %q object: %w", containerKey, err)
		}
		if servers == nil {
			servers = map[string]json.RawMessage{}
		}
	}

	semarObj := buildJSONEntry(style, entry)
	semarRaw, err := json.Marshal(semarObj)
	if err != nil {
		return nil, strippedComments, err
	}
	servers["semar"] = semarRaw

	serversRaw, err := json.Marshal(servers)
	if err != nil {
		return nil, strippedComments, err
	}
	top[containerKey] = serversRaw

	out, err := atomicfile.EncodeJSON(top)
	if err != nil {
		return nil, strippedComments, err
	}
	if !json.Valid(out) {
		return nil, strippedComments, errors.New("merged JSON failed validation")
	}
	return out, strippedComments, nil
}

// RemoveJSONConfig removes the "semar" entry from containerKey while keeping everything else intact.
func RemoveJSONConfig(existing []byte, containerKey string) ([]byte, bool, error) {
	out, removed, _, err := removeJSONConfigWithInfo(existing, containerKey)
	return out, removed, err
}

func removeJSONConfigWithInfo(existing []byte, containerKey string) ([]byte, bool, bool, error) {
	cleaned, strippedComments, err := stripJSONC(existing)
	if err != nil {
		return nil, false, strippedComments, fmt.Errorf("parse existing JSON: %w", err)
	}
	if len(strings.TrimSpace(string(cleaned))) == 0 {
		return existing, false, strippedComments, nil
	}
	top := map[string]json.RawMessage{}
	if err := json.Unmarshal(cleaned, &top); err != nil {
		return nil, false, strippedComments, fmt.Errorf("parse existing JSON: %w", err)
	}
	raw, ok := top[containerKey]
	if !ok || len(strings.TrimSpace(string(raw))) == 0 || strings.TrimSpace(string(raw)) == "null" {
		return existing, false, strippedComments, nil
	}
	servers := map[string]json.RawMessage{}
	if err := json.Unmarshal(raw, &servers); err != nil {
		return nil, false, strippedComments, fmt.Errorf("parse %q object: %w", containerKey, err)
	}
	if _, exists := servers["semar"]; !exists {
		return existing, false, strippedComments, nil
	}
	delete(servers, "semar")

	serversRaw, err := json.Marshal(servers)
	if err != nil {
		return nil, false, strippedComments, err
	}
	top[containerKey] = serversRaw

	out, err := atomicfile.EncodeJSON(top)
	if err != nil {
		return nil, false, strippedComments, err
	}
	if !json.Valid(out) {
		return nil, false, strippedComments, errors.New("updated JSON failed validation")
	}
	return out, true, strippedComments, nil
}

func buildJSONEntry(style JSONStyle, entry ServerEntry) map[string]any {
	obj := map[string]any{
		"command": entry.Command,
		"args":    entry.Args,
	}
	switch style {
	case StyleVSCode:
		obj["type"] = "stdio"
	case StyleZed:
		obj["source"] = "custom"
	}
	if len(entry.Env) > 0 {
		obj["env"] = entry.Env
	}
	return obj
}

// resolveRoot splits cfgPath into a safe os.Root base directory and a relative path inside it.
func resolveRoot(cfgPath, baseRoot string) (string, string, error) {
	absCfg, err := filepath.Abs(cfgPath)
	if err != nil {
		return "", "", err
	}
	if baseRoot != "" {
		absBase, err := filepath.Abs(baseRoot)
		if err == nil {
			if rel, err := filepath.Rel(absBase, absCfg); err == nil && rel != "" && rel != "." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && rel != ".." {
				return absBase, rel, nil
			}
		}
	}
	return filepath.Dir(absCfg), filepath.Base(absCfg), nil
}

func readExistingSafe(cfgPath, baseRoot string) ([]byte, bool, error) {
	rootDir, rel, err := resolveRoot(cfgPath, baseRoot)
	if err != nil {
		return nil, false, err
	}
	if info, err := os.Lstat(rootDir); err == nil {
		if info.Mode()&fs.ModeSymlink != 0 {
			return nil, false, fmt.Errorf("%s is a symbolic link, and Semar refuses to write through symlinks", rootDir)
		}
	} else if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	} else {
		return nil, false, err
	}

	root, err := os.OpenRoot(rootDir)
	if err != nil {
		return nil, false, err
	}
	defer root.Close()

	if dir := filepath.Dir(rel); dir != "." {
		if err := atomicfile.CheckDirIn(root, dir); err != nil {
			return nil, false, err
		}
	}
	info, err := root.Lstat(rel)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		return nil, false, fmt.Errorf("%s is a symbolic link, and Semar refuses to write through symlinks", cfgPath)
	}
	if info.IsDir() {
		return nil, false, fmt.Errorf("%s is a directory, not a config file", cfgPath)
	}
	data, err := root.ReadFile(rel)
	if err != nil {
		return nil, false, err
	}
	return data, true, nil
}

func writeSafeAtomic(cfgPath, baseRoot string, data []byte) error {
	rootDir, rel, err := resolveRoot(cfgPath, baseRoot)
	if err != nil {
		return err
	}
	if info, err := os.Lstat(rootDir); err == nil {
		if info.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("%s is a symbolic link, and Semar refuses to write through symlinks", rootDir)
		}
	} else if errors.Is(err, fs.ErrNotExist) {
		if err := os.MkdirAll(rootDir, atomicfile.DirMode); err != nil {
			return err
		}
	} else {
		return err
	}

	root, err := os.OpenRoot(rootDir)
	if err != nil {
		return err
	}
	defer root.Close()

	if dir := filepath.Dir(rel); dir != "." {
		if _, err := atomicfile.MkdirIn(root, dir); err != nil {
			return err
		}
	}
	if info, err := root.Lstat(rel); err == nil {
		if info.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("%s is a symbolic link, and Semar refuses to write through symlinks", cfgPath)
		}
		if info.IsDir() {
			return fmt.Errorf("%s is a directory, not a config file", cfgPath)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return atomicfile.WriteIn(root, rel, data, atomicfile.FileMode)
}

func checkRuleFileSafe(repoDir, relPath string) (bool, error) {
	root, err := os.OpenRoot(repoDir)
	if err != nil {
		return false, err
	}
	defer root.Close()

	rel := filepath.FromSlash(relPath)
	if dir := filepath.Dir(rel); dir != "." {
		if err := atomicfile.CheckDirIn(root, dir); err != nil {
			return false, err
		}
	}
	info, err := root.Lstat(rel)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		return false, fmt.Errorf("%s is a symbolic link, and Semar refuses to write through symlinks", filepath.Join(repoDir, rel))
	}
	if info.IsDir() {
		return false, fmt.Errorf("%s is a directory, not a rule file", filepath.Join(repoDir, rel))
	}
	return true, nil
}

func writeRuleFile(repoDir, relPath string, data []byte) error {
	root, err := os.OpenRoot(repoDir)
	if err != nil {
		return err
	}
	defer root.Close()

	rel := filepath.FromSlash(relPath)
	if dir := filepath.Dir(rel); dir != "." {
		if _, err := atomicfile.MkdirIn(root, dir); err != nil {
			return err
		}
	}
	if info, err := root.Lstat(rel); err == nil {
		if info.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("%s is a symbolic link, and Semar refuses to write through symlinks", filepath.Join(repoDir, rel))
		}
		if info.IsDir() {
			return fmt.Errorf("%s is a directory, not a rule file", filepath.Join(repoDir, rel))
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return atomicfile.WriteIn(root, rel, data, 0o644)
}

func removeRuleFile(repoDir, relPath string) error {
	root, err := os.OpenRoot(repoDir)
	if err != nil {
		return err
	}
	defer root.Close()

	rel := filepath.FromSlash(relPath)
	if dir := filepath.Dir(rel); dir != "." {
		if err := atomicfile.CheckDirIn(root, dir); err != nil {
			return err
		}
	}
	info, err := root.Lstat(rel)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		return fmt.Errorf("%s is a symbolic link, and Semar refuses to remove symlinks", filepath.Join(repoDir, rel))
	}
	if info.IsDir() {
		return fmt.Errorf("%s is a directory, not a rule file", filepath.Join(repoDir, rel))
	}
	return root.Remove(rel)
}
