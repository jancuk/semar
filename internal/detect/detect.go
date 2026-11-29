// Package detect inspects a repository read-only to discover backend, web, and mobile (Android)
// surfaces without executing project code or following symlinks.
package detect

import (
	"context"
	"encoding/json"
	"io"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	yaml "go.yaml.in/yaml/v4"

	"github.com/jancuk/semar/internal/config"
	"github.com/jancuk/semar/internal/engine/mobile/android"
	"github.com/jancuk/semar/internal/engine/web"
)

const (
	maxDepth     = 3
	maxFileBytes = 256 << 10
	adbTimeout   = 3 * time.Second
)

var skipDirs = map[string]bool{
	".git":         true,
	"node_modules": true,
	"vendor":       true,
	"build":        true,
	"dist":         true,
	".semar":       true,
}

// Options injects environment and tool lookups so detection is deterministic in tests.
type Options struct {
	LookupEnv  func(string) (string, bool)
	FindChrome func(configured string) (string, error)
	FindADB    func(lookup func(string) (string, bool), dir string) (string, error)
	ADBDevices func(ctx context.Context, adbBin string) ([]android.Device, error)
}

// BackendFinding describes a detected backend API surface.
type BackendFinding struct {
	Framework    string   `json:"framework,omitempty"`
	OpenAPIPaths []string `json:"openApiPaths,omitempty"`
	SuggestedURL string   `json:"suggestedUrl,omitempty"`
}

// WebFinding describes a detected web frontend surface.
type WebFinding struct {
	Framework    string `json:"framework,omitempty"`
	SuggestedURL string `json:"suggestedUrl,omitempty"`
	ChromePath   string `json:"chromePath,omitempty"`
}

// MobileFinding describes a detected Android mobile surface.
type MobileFinding struct {
	Framework  string   `json:"framework,omitempty"`
	AppPackage string   `json:"appPackage,omitempty"`
	DebugAPKs  []string `json:"debugApks,omitempty"`
	ADBPath    string   `json:"adbPath,omitempty"`
	Devices    []string `json:"devices,omitempty"`
}

// Result aggregates detected surfaces in a repository.
type Result struct {
	Backend *BackendFinding `json:"backend,omitempty"`
	Web     *WebFinding     `json:"web,omitempty"`
	Mobile  *MobileFinding  `json:"mobile,omitempty"`
}

// Empty reports whether no surface was detected.
func (r Result) Empty() bool {
	return r.Backend == nil && r.Web == nil && r.Mobile == nil
}

// Detect scans dir read-only up to maxDepth without following symlinks.
func Detect(ctx context.Context, dir string, opts Options) (Result, error) {
	if opts.LookupEnv == nil {
		opts.LookupEnv = os.LookupEnv
	}
	if opts.FindChrome == nil {
		opts.FindChrome = web.FindChrome
	}
	if opts.FindADB == nil {
		opts.FindADB = android.FindADB
	}
	if opts.ADBDevices == nil {
		opts.ADBDevices = listADBDevices
	}

	root, err := os.OpenRoot(dir)
	if err != nil {
		return Result{}, err
	}
	defer root.Close()

	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	var s scanner
	s.root = root
	s.walk(ctx, "", 0)
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	// Also inspect conventional Android manifest and Gradle paths that sit below maxDepth.
	for _, rel := range []string{
		"app/src/main/AndroidManifest.xml",
		"android/app/src/main/AndroidManifest.xml",
		"src/main/AndroidManifest.xml",
	} {
		if err := ctx.Err(); err != nil {
			return Result{}, err
		}
		if data, ok := s.readBounded(rel); ok {
			s.inspectAndroidManifest(string(data))
		}
	}

	var res Result
	if s.backendFramework != "" || len(s.openAPIPaths) > 0 {
		slices.Sort(s.openAPIPaths)
		suggested := s.openAPIURL
		if suggested == "" {
			suggested = s.backendDefaultURL
		}
		res.Backend = &BackendFinding{
			Framework:    s.backendFramework,
			OpenAPIPaths: s.openAPIPaths,
			SuggestedURL: suggested,
		}
	}
	if s.webFramework != "" {
		wf := &WebFinding{
			Framework:    s.webFramework,
			SuggestedURL: s.webDefaultURL,
		}
		if chrome, err := opts.FindChrome(""); err == nil {
			wf.ChromePath = chrome
		}
		res.Web = wf
	}
	if s.mobileFramework != "" || s.androidPackage != "" {
		mf := &MobileFinding{
			Framework:  s.mobileFramework,
			AppPackage: s.androidPackage,
			DebugAPKs:  findDebugAPKs(root),
		}
		if bin, err := opts.FindADB(opts.LookupEnv, dir); err == nil && bin != "" {
			mf.ADBPath = bin
			if devs, err := opts.ADBDevices(ctx, bin); err == nil {
				for _, d := range devs {
					if d.State == "device" {
						mf.Devices = append(mf.Devices, d.Serial)
					}
				}
			}
		}
		res.Mobile = mf
	}
	return res, nil
}

func listADBDevices(ctx context.Context, adbBin string) ([]android.Device, error) {
	cctx, cancel := context.WithTimeout(ctx, adbTimeout)
	defer cancel()
	out, err := android.ExecRunner{}.Output(cctx, adbBin, "devices", "-l")
	if err != nil {
		return nil, err
	}
	return android.ParseDevices(string(out)), nil
}

type scanner struct {
	root *os.Root

	backendFramework  string
	backendDefaultURL string
	openAPIPaths      []string
	openAPIURL        string

	webFramework  string
	webDefaultURL string

	mobileFramework string
	androidPackage  string
}

func (s *scanner) walk(ctx context.Context, rel string, depth int) {
	if ctx.Err() != nil || depth > maxDepth {
		return
	}
	target := rel
	if target == "" {
		target = "."
	}
	dirFile, err := s.root.Open(target)
	if err != nil {
		return
	}
	entries, err := dirFile.ReadDir(-1)
	_ = dirFile.Close()
	if err != nil {
		return
	}
	for _, e := range entries {
		if ctx.Err() != nil {
			return
		}
		name := e.Name()
		// Never follow symlinks.
		if e.Type()&os.ModeSymlink != 0 {
			continue
		}
		childRel := name
		if rel != "" {
			childRel = rel + "/" + name
		}
		if e.IsDir() {
			if skipDirs[name] {
				continue
			}
			if depth < maxDepth {
				s.walk(ctx, childRel, depth+1)
			}
			continue
		}
		if !e.Type().IsRegular() {
			continue
		}
		s.inspectFile(childRel, name)
	}
}

func (s *scanner) readBounded(rel string) ([]byte, bool) {
	info, err := s.root.Lstat(rel)
	if err != nil || !info.Mode().IsRegular() {
		return nil, false
	}
	f, err := s.root.Open(rel)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	finfo, err := f.Stat()
	if err != nil || !finfo.Mode().IsRegular() {
		return nil, false
	}
	data, err := io.ReadAll(io.LimitReader(f, maxFileBytes))
	if err != nil {
		return nil, false
	}
	return data, true
}

func (s *scanner) inspectFile(rel, name string) {
	lower := strings.ToLower(name)
	switch lower {
	case "openapi.yaml", "openapi.yml", "openapi.json", "swagger.yaml", "swagger.yml", "swagger.json":
		if data, ok := s.readBounded(rel); ok && looksLikeOpenAPI(data) {
			s.openAPIPaths = append(s.openAPIPaths, rel)
			if s.openAPIURL == "" {
				s.openAPIURL = extractOpenAPIServerURL(data)
			}
		}
	case "package.json":
		if data, ok := s.readBounded(rel); ok {
			s.inspectPackageJSON(data)
		}
	case "go.mod":
		if s.backendFramework == "" {
			s.backendFramework = "go"
			s.backendDefaultURL = "http://localhost:8080"
		}
	case "pyproject.toml", "requirements.txt", "manage.py":
		s.inspectPython(rel, lower)
	case "pom.xml":
		if data, ok := s.readBounded(rel); ok && strings.Contains(string(data), "spring-boot") {
			if s.backendFramework == "" {
				s.backendFramework = "spring"
				s.backendDefaultURL = "http://localhost:8080"
			}
		}
	case "gemfile":
		if data, ok := s.readBounded(rel); ok && strings.Contains(string(data), "rails") {
			if s.backendFramework == "" {
				s.backendFramework = "rails"
				s.backendDefaultURL = "http://localhost:3000"
			}
		}
	case "cargo.toml":
		if data, ok := s.readBounded(rel); ok {
			txt := string(data)
			if strings.Contains(txt, "axum") || strings.Contains(txt, "actix-web") || strings.Contains(txt, "rocket") {
				if s.backendFramework == "" {
					s.backendFramework = "rust"
					s.backendDefaultURL = "http://localhost:8080"
				}
			}
		}
	case "build.gradle", "build.gradle.kts":
		if data, ok := s.readBounded(rel); ok {
			s.inspectGradle(string(data))
		}
	case "androidmanifest.xml":
		if data, ok := s.readBounded(rel); ok {
			s.inspectAndroidManifest(string(data))
		}
	case "app.json":
		if data, ok := s.readBounded(rel); ok {
			s.inspectAppJSON(data)
		}
	case "pubspec.yaml":
		if data, ok := s.readBounded(rel); ok && strings.Contains(string(data), "flutter:") {
			if s.mobileFramework == "" {
				s.mobileFramework = "flutter"
			}
		}
	}
}

func (s *scanner) inspectPython(rel, lower string) {
	if lower == "manage.py" {
		if s.backendFramework == "" {
			s.backendFramework = "django"
			s.backendDefaultURL = "http://localhost:8000"
		}
		return
	}
	data, ok := s.readBounded(rel)
	if !ok {
		return
	}
	txt := strings.ToLower(string(data))
	switch {
	case strings.Contains(txt, "fastapi"):
		if s.backendFramework == "" {
			s.backendFramework = "fastapi"
			s.backendDefaultURL = "http://localhost:8000"
		}
	case strings.Contains(txt, "django"):
		if s.backendFramework == "" {
			s.backendFramework = "django"
			s.backendDefaultURL = "http://localhost:8000"
		}
	case strings.Contains(txt, "flask"):
		if s.backendFramework == "" {
			s.backendFramework = "flask"
			s.backendDefaultURL = "http://localhost:5000"
		}
	}
}

func (s *scanner) inspectPackageJSON(data []byte) {
	var pkg struct {
		Dependencies    map[string]string `json:"dependencies"`
		DevDependencies map[string]string `json:"devDependencies"`
	}
	if json.Unmarshal(data, &pkg) != nil {
		return
	}
	has := func(names ...string) bool {
		for _, n := range names {
			if _, ok := pkg.Dependencies[n]; ok {
				return true
			}
			if _, ok := pkg.DevDependencies[n]; ok {
				return true
			}
		}
		return false
	}

	// Web frameworks.
	if s.webFramework == "" {
		switch {
		case has("next"):
			s.webFramework, s.webDefaultURL = "nextjs", "http://localhost:3000"
		case has("nuxt"):
			s.webFramework, s.webDefaultURL = "nuxt", "http://localhost:3000"
		case has("@angular/core"):
			s.webFramework, s.webDefaultURL = "angular", "http://localhost:4200"
		case has("astro"):
			s.webFramework, s.webDefaultURL = "astro", "http://localhost:4321"
		case has("@sveltejs/kit", "svelte"):
			s.webFramework, s.webDefaultURL = "svelte", "http://localhost:5173"
		case has("vite"):
			s.webFramework, s.webDefaultURL = "vite", "http://localhost:5173"
		case has("vue"):
			s.webFramework, s.webDefaultURL = "vue", "http://localhost:5173"
		case has("react-dom", "react-scripts") || (has("react") && !has("react-native", "expo")):
			s.webFramework, s.webDefaultURL = "react", "http://localhost:3000"
		}
	}

	// Node backend frameworks.
	if s.backendFramework == "" && has("express", "fastify", "koa", "@nestjs/core", "hono") {
		s.backendFramework = "node"
		s.backendDefaultURL = "http://localhost:3000"
	}

	// Mobile frameworks.
	if s.mobileFramework == "" {
		switch {
		case has("expo"):
			s.mobileFramework = "expo"
		case has("react-native"):
			s.mobileFramework = "react-native"
		}
	}
}

var (
	gradleAppIDRe     = regexp.MustCompile(`\bapplicationId\s*(?:[=(]\s*|\s+)["']([A-Za-z][A-Za-z0-9_]*(?:\.[A-Za-z][A-Za-z0-9_]*)+)["']`)
	gradleNamespaceRe = regexp.MustCompile(`\bnamespace\s*(?:[=(]\s*|\s+)["']([A-Za-z][A-Za-z0-9_]*(?:\.[A-Za-z][A-Za-z0-9_]*)+)["']`)
	manifestPkgRe     = regexp.MustCompile(`\bpackage\s*=\s*["']([A-Za-z][A-Za-z0-9_]*(?:\.[A-Za-z][A-Za-z0-9_]*)+)["']`)
)

func (s *scanner) inspectGradle(txt string) {
	var activeLines []string
	for _, line := range strings.Split(txt, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "//") {
			continue
		}
		activeLines = append(activeLines, line)
	}
	active := strings.Join(activeLines, "\n")
	if strings.Contains(active, "spring-boot") && s.backendFramework == "" {
		s.backendFramework = "spring"
		s.backendDefaultURL = "http://localhost:8080"
	}
	isAndroid := strings.Contains(active, "com.android.application") || strings.Contains(active, "applicationId")
	if isAndroid && s.mobileFramework == "" {
		s.mobileFramework = "android-gradle"
	}
	if m := gradleAppIDRe.FindStringSubmatch(active); len(m) == 2 && config.ValidAndroidPackage(m[1]) {
		s.androidPackage = m[1]
		if s.mobileFramework == "" {
			s.mobileFramework = "android-gradle"
		}
		return
	}
	if s.androidPackage == "" && isAndroid {
		if m := gradleNamespaceRe.FindStringSubmatch(active); len(m) == 2 && config.ValidAndroidPackage(m[1]) {
			s.androidPackage = m[1]
		}
	}
}

func (s *scanner) inspectAndroidManifest(txt string) {
	if s.mobileFramework == "" {
		s.mobileFramework = "android-gradle"
	}
	if s.androidPackage == "" {
		if m := manifestPkgRe.FindStringSubmatch(txt); len(m) == 2 && config.ValidAndroidPackage(m[1]) {
			s.androidPackage = m[1]
		}
	}
}

func (s *scanner) inspectAppJSON(data []byte) {
	var doc struct {
		Expo struct {
			Android struct {
				Package string `json:"package"`
			} `json:"android"`
		} `json:"expo"`
	}
	if json.Unmarshal(data, &doc) != nil {
		return
	}
	if p := doc.Expo.Android.Package; p != "" && config.ValidAndroidPackage(p) {
		s.androidPackage = p
		if s.mobileFramework == "" {
			s.mobileFramework = "expo"
		}
	}
}

func looksLikeOpenAPI(data []byte) bool {
	var doc struct {
		OpenAPI string `yaml:"openapi"`
		Swagger string `yaml:"swagger"`
	}
	if yaml.Unmarshal(data, &doc) != nil {
		return false
	}
	return doc.OpenAPI != "" || doc.Swagger != ""
}

func extractOpenAPIServerURL(data []byte) string {
	var doc struct {
		Servers []struct {
			URL string `yaml:"url"`
		} `yaml:"servers"`
	}
	if yaml.Unmarshal(data, &doc) != nil {
		return ""
	}
	for _, srv := range doc.Servers {
		raw := strings.TrimSpace(srv.URL)
		if raw == "" || strings.Contains(raw, "{") {
			continue
		}
		u, err := url.Parse(raw)
		if err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Hostname() != "" && u.User == nil &&
			u.RawQuery == "" && !u.ForceQuery && u.Fragment == "" && !strings.Contains(raw, "#") {
			return raw
		}
	}
	return ""
}

var conventionalDebugAPKs = []string{
	"app/build/outputs/apk/debug/app-debug.apk",
	"android/app/build/outputs/apk/debug/app-debug.apk",
	"build/app/outputs/flutter-apk/app-debug.apk",
}

func findDebugAPKs(root *os.Root) []string {
	var found []string
	for _, rel := range conventionalDebugAPKs {
		info, err := root.Lstat(rel)
		if err == nil && info.Mode().IsRegular() {
			found = append(found, rel)
		}
	}
	return found
}

// SummaryLines formats detected surfaces as short human-readable lines.
func (r Result) SummaryLines() []string {
	var lines []string
	if r.Backend != nil {
		var parts []string
		if r.Backend.Framework != "" {
			parts = append(parts, r.Backend.Framework)
		}
		if len(r.Backend.OpenAPIPaths) > 0 {
			parts = append(parts, r.Backend.OpenAPIPaths[0])
		}
		if r.Backend.SuggestedURL != "" {
			parts = append(parts, r.Backend.SuggestedURL)
		}
		if len(parts) > 0 {
			lines = append(lines, "Backend: "+strings.Join(parts, ", "))
		}
	}
	if r.Web != nil {
		parts := []string{r.Web.Framework}
		if r.Web.SuggestedURL != "" {
			parts = append(parts, r.Web.SuggestedURL)
		}
		lines = append(lines, "Web: "+strings.Join(parts, ", "))
	}
	if r.Mobile != nil {
		var parts []string
		if r.Mobile.AppPackage != "" {
			parts = append(parts, r.Mobile.AppPackage)
		}
		if r.Mobile.Framework != "" {
			parts = append(parts, r.Mobile.Framework)
		}
		if len(r.Mobile.DebugAPKs) > 0 {
			parts = append(parts, r.Mobile.DebugAPKs[0])
		}
		if len(parts) > 0 {
			lines = append(lines, "Mobile: "+strings.Join(parts, ", "))
		}
	}
	return lines
}
