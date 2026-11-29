// Package mcpinstall detects AI IDEs/CLIs and safely merges or removes Semar's MCP server
// configuration without clobbering existing settings or leaking secrets.
package mcpinstall

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

// Scope controls whether Semar is installed in user-global or project-local client config.
type Scope string

const (
	ScopeUser    Scope = "user"
	ScopeProject Scope = "project"
)

// Format identifies the config file serialization format.
type Format string

const (
	FormatJSON Format = "json"
	FormatTOML Format = "toml"
)

// JSONStyle controls how the "semar" server object is shaped inside JSON configs.
type JSONStyle string

const (
	StyleStandard JSONStyle = "standard" // {"command": "...", "args": [...], "env": {...}}
	StyleVSCode   JSONStyle = "vscode"   // {"type": "stdio", "command": "...", "args": [...], "env": {...}}
	StyleZed      JSONStyle = "zed"      // {"source": "custom", "command": "...", "args": [...], "env": {...}}
)

// Client describes one supported IDE or AI CLI.
type Client struct {
	ID           string
	Name         string
	Format       Format
	ContainerKey string // JSON top-level key ("mcpServers", "servers", "context_servers")
	JSONStyle    JSONStyle
	MaxTools     int  // 0 means no known hard limit; Cursor has 40
	UserOnly     bool // true for clients without a project-scoped MCP config (Windsurf)
}

// AllClients returns the 8 supported clients in deterministic display order.
func AllClients() []Client {
	return []Client{
		{ID: "cursor", Name: "Cursor", Format: FormatJSON, ContainerKey: "mcpServers", JSONStyle: StyleStandard, MaxTools: 40},
		{ID: "vscode", Name: "VS Code", Format: FormatJSON, ContainerKey: "servers", JSONStyle: StyleVSCode},
		{ID: "claude", Name: "Claude Code", Format: FormatJSON, ContainerKey: "mcpServers", JSONStyle: StyleStandard},
		{ID: "codex", Name: "Codex", Format: FormatTOML},
		{ID: "windsurf", Name: "Windsurf", Format: FormatJSON, ContainerKey: "mcpServers", JSONStyle: StyleStandard, UserOnly: true},
		{ID: "gemini", Name: "Gemini CLI", Format: FormatJSON, ContainerKey: "mcpServers", JSONStyle: StyleStandard},
		{ID: "zed", Name: "Zed", Format: FormatJSON, ContainerKey: "context_servers", JSONStyle: StyleZed},
		{ID: "jetbrains", Name: "JetBrains / Android Studio", Format: FormatJSON, ContainerKey: "mcpServers", JSONStyle: StyleStandard},
	}
}

// ClientByID returns the client descriptor for id (case-insensitive).
func ClientByID(id string) (Client, bool) {
	want := strings.ToLower(strings.TrimSpace(id))
	for _, c := range AllClients() {
		if c.ID == want {
			return c, true
		}
	}
	return Client{}, false
}

// ClientIDs returns the ordered list of supported client IDs.
func ClientIDs() []string {
	all := AllClients()
	out := make([]string, len(all))
	for i, c := range all {
		out[i] = c.ID
	}
	return out
}

// DetectOptions injects OS lookups so client detection never touches the real home directory in tests.
type DetectOptions struct {
	HomeDir   string
	GOOS      string
	AppData   string
	LookupEnv func(string) (string, bool)
	LookPath  func(string) (string, error)
	Stat      func(string) (os.FileInfo, error)
	ReadDir   func(string) ([]os.DirEntry, error)
}

func (o DetectOptions) normalize() (DetectOptions, error) {
	if o.GOOS == "" {
		o.GOOS = runtime.GOOS
	}
	if o.LookupEnv == nil {
		o.LookupEnv = os.LookupEnv
	}
	if o.HomeDir == "" {
		h, err := os.UserHomeDir()
		if err != nil {
			return o, fmt.Errorf("resolve home directory: %w", err)
		}
		o.HomeDir = h
	}
	if o.AppData == "" && o.GOOS == "windows" {
		if v, ok := o.LookupEnv("APPDATA"); ok && v != "" {
			o.AppData = v
		} else {
			o.AppData = filepath.Join(o.HomeDir, "AppData", "Roaming")
		}
	}
	if o.LookPath == nil {
		o.LookPath = exec.LookPath
	}
	if o.Stat == nil {
		o.Stat = os.Stat
	}
	if o.ReadDir == nil {
		o.ReadDir = os.ReadDir
	}
	return o, nil
}

func (o DetectOptions) exists(path string) bool {
	if path == "" {
		return false
	}
	_, err := o.Stat(path)
	return err == nil
}

func (o DetectOptions) hasBin(names ...string) bool {
	for _, n := range names {
		if p, err := o.LookPath(n); err == nil && p != "" {
			return true
		}
	}
	return false
}

// ConfigPath returns the config file path for client c at the given scope.
// Returns an error if scope is project for a UserOnly client.
func ConfigPath(c Client, scope Scope, repoDir string, opts DetectOptions) (string, error) {
	norm, err := opts.normalize()
	if err != nil {
		return "", err
	}
	if scope == ScopeProject {
		if c.UserOnly {
			return "", fmt.Errorf("%s only supports --scope user", c.Name)
		}
		if repoDir == "" {
			repoDir = "."
		}
		switch c.ID {
		case "cursor":
			return filepath.Join(repoDir, ".cursor", "mcp.json"), nil
		case "vscode":
			return filepath.Join(repoDir, ".vscode", "mcp.json"), nil
		case "claude":
			return filepath.Join(repoDir, ".mcp.json"), nil
		case "codex":
			return filepath.Join(repoDir, ".codex", "config.toml"), nil
		case "gemini":
			return filepath.Join(repoDir, ".gemini", "settings.json"), nil
		case "zed":
			return filepath.Join(repoDir, ".zed", "settings.json"), nil
		case "jetbrains":
			return filepath.Join(repoDir, ".junie", "mcp", "mcp.json"), nil
		default:
			return "", fmt.Errorf("unknown client %q", c.ID)
		}
	}
	if scope != ScopeUser {
		return "", fmt.Errorf("unknown scope %q (choose user or project)", scope)
	}
	home := norm.HomeDir
	switch c.ID {
	case "cursor":
		return filepath.Join(home, ".cursor", "mcp.json"), nil
	case "vscode":
		switch norm.GOOS {
		case "darwin":
			return filepath.Join(home, "Library", "Application Support", "Code", "User", "mcp.json"), nil
		case "windows":
			return filepath.Join(norm.AppData, "Code", "User", "mcp.json"), nil
		default:
			return filepath.Join(home, ".config", "Code", "User", "mcp.json"), nil
		}
	case "claude":
		return filepath.Join(home, ".claude.json"), nil
	case "codex":
		return filepath.Join(home, ".codex", "config.toml"), nil
	case "windsurf":
		return filepath.Join(home, ".codeium", "windsurf", "mcp_config.json"), nil
	case "gemini":
		return filepath.Join(home, ".gemini", "settings.json"), nil
	case "zed":
		if norm.GOOS == "windows" {
			return filepath.Join(norm.AppData, "Zed", "settings.json"), nil
		}
		return filepath.Join(home, ".config", "zed", "settings.json"), nil
	case "jetbrains":
		return filepath.Join(home, ".junie", "mcp", "mcp.json"), nil
	default:
		return "", fmt.Errorf("unknown client %q", c.ID)
	}
}

// DetectClients returns every supported client that appears installed on this machine.
func DetectClients(opts DetectOptions) ([]Client, error) {
	norm, err := opts.normalize()
	if err != nil {
		return nil, err
	}
	var found []Client
	for _, c := range AllClients() {
		if isClientDetected(c, norm) {
			found = append(found, c)
		}
	}
	return found, nil
}

func isClientDetected(c Client, o DetectOptions) bool {
	home := o.HomeDir
	switch c.ID {
	case "cursor":
		return o.exists(filepath.Join(home, ".cursor")) || o.hasBin("cursor")
	case "vscode":
		if o.exists(filepath.Join(home, ".vscode")) || o.hasBin("code") {
			return true
		}
		switch o.GOOS {
		case "darwin":
			return o.exists(filepath.Join(home, "Library", "Application Support", "Code"))
		case "windows":
			return o.exists(filepath.Join(o.AppData, "Code"))
		default:
			return o.exists(filepath.Join(home, ".config", "Code"))
		}
	case "claude":
		return o.exists(filepath.Join(home, ".claude.json")) ||
			o.exists(filepath.Join(home, ".claude")) ||
			o.hasBin("claude")
	case "codex":
		return o.exists(filepath.Join(home, ".codex")) || o.hasBin("codex")
	case "windsurf":
		return o.exists(filepath.Join(home, ".codeium", "windsurf")) || o.hasBin("windsurf")
	case "gemini":
		return o.exists(filepath.Join(home, ".gemini")) || o.hasBin("gemini")
	case "zed":
		if o.GOOS == "windows" {
			return o.exists(filepath.Join(o.AppData, "Zed")) || o.hasBin("zed")
		}
		return o.exists(filepath.Join(home, ".config", "zed")) || o.hasBin("zed")
	case "jetbrains":
		if o.exists(filepath.Join(home, ".junie")) ||
			o.exists(filepath.Join(home, "Library", "Application Support", "JetBrains")) ||
			o.exists(filepath.Join(home, ".config", "JetBrains")) {
			return true
		}
		if o.GOOS == "windows" && o.AppData != "" && o.exists(filepath.Join(o.AppData, "JetBrains")) {
			return true
		}
		googleDirs := []string{
			filepath.Join(home, "Library", "Application Support", "Google"),
			filepath.Join(home, ".config", "Google"),
		}
		if o.GOOS == "windows" && o.AppData != "" {
			googleDirs = append(googleDirs, filepath.Join(o.AppData, "Google"))
		}
		for _, googleDir := range googleDirs {
			if entries, err := o.ReadDir(googleDir); err == nil {
				if slices.ContainsFunc(entries, func(e os.DirEntry) bool {
					return strings.HasPrefix(e.Name(), "AndroidStudio")
				}) {
					return true
				}
			}
		}
		return false
	default:
		return false
	}
}
