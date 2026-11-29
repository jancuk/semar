// Package smoke runs zero-config OpenAPI contract and latency smoke checks against an HTTP API.
package smoke

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	yaml "go.yaml.in/yaml/v4"

	"github.com/jancuk/semar/internal/apicheck"
	"github.com/jancuk/semar/internal/atomicfile"
	"github.com/jancuk/semar/internal/config"
	"github.com/jancuk/semar/internal/hostrule"
	"github.com/jancuk/semar/internal/openapi"
	"github.com/jancuk/semar/internal/redact"
)

const (
	// MaxSpecBytes caps the size of an OpenAPI spec read from disk or HTTP.
	MaxSpecBytes int64 = 10 << 20
	// MaxResponseBytes caps the response body read for each probe.
	MaxResponseBytes int64 = 2 << 20
	// DefaultTimeout is the per-request timeout when no client timeout is set.
	DefaultTimeout = 15 * time.Second

	missingProbeID = "missing-smoke-id"
)

var pathParamRE = regexp.MustCompile(`\{[^}]+\}`)

// Options configures a smoke test run.
type Options struct {
	BaseURL      string
	SpecSource   string
	SpecData     []byte // optional pre-loaded OpenAPI bytes
	Service      string
	EnvName      string
	EnvKind      string
	EffectsMode  string
	AllowedHosts []string
	AllowWrites  bool
	MaxTime      time.Duration
	Headers      map[string]string
	SecretValues []string
	RedactConfig config.Redact
	Client       *http.Client
	Timeout      time.Duration
}

// OpResult records the outcome of one smoke probe (or skipped operation).
type OpResult struct {
	Method       string   `json:"method"`
	Path         string   `json:"path"`
	OperationKey string   `json:"operationKey,omitempty"`
	Kind         string   `json:"kind"` // read | negative_404 | write | negative_write | skipped
	Label        string   `json:"label,omitempty"`
	Status       int      `json:"status,omitempty"`
	DurationMS   int64    `json:"durationMs,omitempty"`
	Passed       bool     `json:"passed"`
	Skipped      bool     `json:"skipped,omitempty"`
	SkipReason   string   `json:"skipReason,omitempty"`
	Failures     []string `json:"failures,omitempty"`
}

// Summary aggregates all probe results for a smoke run.
type Summary struct {
	BaseURL     string     `json:"baseUrl"`
	Spec        string     `json:"spec"`
	Env         string     `json:"env,omitempty"`
	AllowWrites bool       `json:"allowWrites"`
	MaxTimeMS   int64      `json:"maxTimeMs,omitempty"`
	Ran         int        `json:"ran"`
	Passed      int        `json:"passed"`
	Failed      int        `json:"failed"`
	Skipped     int        `json:"skipped"`
	Results     []OpResult `json:"results"`
}

// LoadSpec reads an OpenAPI spec from a local regular file or a safe HTTP(S) URL.
func LoadSpec(ctx context.Context, source string, client *http.Client) ([]byte, string, error) {
	source = strings.TrimSpace(source)
	if source == "" {
		return nil, "", errors.New("no OpenAPI spec path or URL provided")
	}
	if strings.HasPrefix(source, "http://") || strings.HasPrefix(source, "https://") {
		data, err := fetchSpecURL(ctx, source, client)
		return data, source, err
	}
	info, err := os.Lstat(source)
	if err != nil {
		return nil, "", fmt.Errorf("read spec %s: %w", source, err)
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		return nil, "", fmt.Errorf("spec %s is a symbolic link, which is not allowed", source)
	}
	if !info.Mode().IsRegular() {
		return nil, "", fmt.Errorf("spec %s is not a regular file", source)
	}
	if info.Size() > MaxSpecBytes {
		return nil, "", fmt.Errorf("spec %s exceeds the %d MiB limit", source, MaxSpecBytes>>20)
	}
	f, err := os.Open(source)
	if err != nil {
		return nil, "", fmt.Errorf("open spec %s: %w", source, err)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, MaxSpecBytes+1))
	if err != nil {
		return nil, "", fmt.Errorf("read spec %s: %w", source, err)
	}
	if int64(len(data)) > MaxSpecBytes {
		return nil, "", fmt.Errorf("spec %s exceeds the %d MiB limit", source, MaxSpecBytes>>20)
	}
	return data, source, nil
}

func fetchSpecURL(ctx context.Context, rawURL string, base *http.Client) ([]byte, error) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("invalid spec URL %q", rawURL)
	}
	if u.User != nil {
		return nil, fmt.Errorf("spec URL %q must not contain credentials", rawURL)
	}
	if u.Scheme == "http" && !IsLoopbackHost(u.Hostname()) {
		return nil, fmt.Errorf("spec URL %q uses plain http for a non-loopback host; use https", rawURL)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("spec URL %q must use http or https", rawURL)
	}
	c := noRedirectClient(base, DefaultTimeout)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch spec %s: %w", rawURL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return nil, fmt.Errorf("fetch spec %s: redirects are disabled (status %d)", rawURL, resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("fetch spec %s: HTTP %d", rawURL, resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, MaxSpecBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read spec %s: %w", rawURL, err)
	}
	if int64(len(data)) > MaxSpecBytes {
		return nil, fmt.Errorf("spec %s exceeds the %d MiB limit", rawURL, MaxSpecBytes>>20)
	}
	return data, nil
}

// ExtractLoopbackServer returns servers[0].url from an OpenAPI 3 document if it is a safe loopback URL.
func ExtractLoopbackServer(data []byte) string {
	var doc struct {
		Servers []struct {
			URL string `yaml:"url" json:"url"`
		} `yaml:"servers" json:"servers"`
	}
	if err := yaml.Unmarshal(data, &doc); err != nil || len(doc.Servers) == 0 {
		return ""
	}
	raw := strings.TrimSpace(doc.Servers[0].URL)
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil {
		return ""
	}
	if (u.Scheme == "http" || u.Scheme == "https") && IsLoopbackHost(u.Hostname()) {
		return raw
	}
	return ""
}

// IsLoopbackHost reports whether host is localhost or a loopback IP literal.
func IsLoopbackHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

// Run executes the OpenAPI smoke suite against opts.BaseURL.
func Run(ctx context.Context, opts Options) (Summary, error) {
	if opts.AllowWrites {
		if opts.EnvKind == config.KindProduction {
			return Summary{}, fmt.Errorf("--allow-writes is refused on production environment %q", opts.EnvName)
		}
		if opts.EffectsMode == "read_only" {
			return Summary{}, fmt.Errorf("--allow-writes is refused on read_only environment %q", opts.EnvName)
		}
	}

	baseU, err := url.Parse(strings.TrimSpace(opts.BaseURL))
	if err != nil || baseU.Host == "" || (baseU.Scheme != "http" && baseU.Scheme != "https") {
		return Summary{}, fmt.Errorf("invalid base URL %q: must be http:// or https://", opts.BaseURL)
	}
	if baseU.User != nil {
		return Summary{}, errors.New("base URL must not contain user credentials")
	}
	if len(opts.AllowedHosts) > 0 && !hostrule.Allowed(baseU, opts.AllowedHosts) {
		return Summary{}, fmt.Errorf("host %q is not in the environment's allowed hosts", hostrule.Entry(baseU))
	}

	specBytes := opts.SpecData
	specLabel := opts.SpecSource
	if len(specBytes) == 0 {
		specBytes, specLabel, err = LoadSpec(ctx, opts.SpecSource, opts.Client)
		if err != nil {
			return Summary{}, err
		}
	}
	if specLabel == "" {
		specLabel = "openapi"
	}

	doc, err := openapi.Parse(specBytes, specLabel)
	if err != nil {
		return Summary{}, fmt.Errorf("parse OpenAPI spec: %w", err)
	}

	checker := apicheck.New(apicheck.Options{
		Env:     opts.EnvName,
		Schema:  apicheck.Fail,
		Limit:   opts.MaxTime,
		LimitOn: apicheck.Fail,
		Docs:    []apicheck.Source{{Service: opts.Service, Doc: doc}},
	})

	redactor, err := newRedactor(opts)
	if err != nil {
		return Summary{}, err
	}

	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	client := noRedirectClient(opts.Client, timeout)

	sum := Summary{
		BaseURL:     redactor.Text(baseU.String()),
		Spec:        redactor.Text(specLabel),
		Env:         opts.EnvName,
		AllowWrites: opts.AllowWrites,
		MaxTimeMS:   opts.MaxTime.Milliseconds(),
	}

	for _, op := range doc.Operations {
		if err := ctx.Err(); err != nil {
			return sum, err
		}
		hasParams := hasPathParams(op.Path)
		switch op.Method {
		case http.MethodGet, http.MethodHead:
			if hasParams {
				sum.record(OpResult{
					Method:       op.Method,
					Path:         op.Path,
					OperationKey: op.Key,
					Kind:         "skipped",
					Skipped:      true,
					SkipReason:   "requires path parameter(s)",
				})
				if op.Method == http.MethodGet && op.Declares(http.StatusNotFound) {
					probePath := synthesizeMissingPath(op)
					r := runProbe(ctx, client, baseU, opts, checker, redactor, probeSpec{
						op:        op,
						kind:      "negative_404",
						label:     "not-found probe",
						reqPath:   probePath,
						query:     SynthesizeQuery(op),
						expect404: true,
					})
					sum.record(r)
				}
				continue
			}
			r := runProbe(ctx, client, baseU, opts, checker, redactor, probeSpec{
				op:      op,
				kind:    "read",
				reqPath: op.Path,
				query:   SynthesizeQuery(op),
			})
			sum.record(r)

		case http.MethodPost, http.MethodPut, http.MethodPatch:
			if !opts.AllowWrites {
				sum.record(OpResult{
					Method:       op.Method,
					Path:         op.Path,
					OperationKey: op.Key,
					Kind:         "skipped",
					Skipped:      true,
					SkipReason:   "write operation skipped (pass --allow-writes to enable)",
				})
				continue
			}
			if hasParams {
				sum.record(OpResult{
					Method:       op.Method,
					Path:         op.Path,
					OperationKey: op.Key,
					Kind:         "skipped",
					Skipped:      true,
					SkipReason:   "requires path parameter(s)",
				})
				continue
			}
			body := SynthesizeBody(op)
			r := runProbe(ctx, client, baseU, opts, checker, redactor, probeSpec{
				op:      op,
				kind:    "write",
				reqPath: op.Path,
				query:   SynthesizeQuery(op),
				body:    body,
			})
			sum.record(r)

			for _, nc := range SynthesizeNegativeBodies(op) {
				nr := runProbe(ctx, client, baseU, opts, checker, redactor, probeSpec{
					op:        op,
					kind:      "negative_write",
					label:     nc.Label,
					reqPath:   op.Path,
					query:     SynthesizeQuery(op),
					body:      nc.Body,
					expect4xx: true,
				})
				sum.record(nr)
			}

		default:
			sum.record(OpResult{
				Method:       op.Method,
				Path:         op.Path,
				OperationKey: op.Key,
				Kind:         "skipped",
				Skipped:      true,
				SkipReason:   "method not probed by smoke",
			})
		}
	}

	return sum, nil
}

func (s *Summary) record(r OpResult) {
	s.Results = append(s.Results, r)
	if r.Skipped {
		s.Skipped++
		return
	}
	s.Ran++
	if r.Passed {
		s.Passed++
	} else {
		s.Failed++
	}
}

type probeSpec struct {
	op        openapi.Operation
	kind      string
	label     string
	reqPath   string
	query     url.Values
	body      map[string]any
	expect404 bool
	expect4xx bool
}

func runProbe(
	ctx context.Context,
	client *http.Client,
	baseU *url.URL,
	opts Options,
	checker *apicheck.Checker,
	redactor *redact.Redactor,
	ps probeSpec,
) OpResult {
	res := OpResult{
		Method:       ps.op.Method,
		Path:         ps.reqPath,
		OperationKey: ps.op.Key,
		Kind:         ps.kind,
		Label:        ps.label,
	}

	target := joinURL(baseU, ps.reqPath, ps.query)
	var bodyReader io.Reader
	if ps.body != nil {
		raw, err := json.Marshal(ps.body)
		if err != nil {
			res.Failures = []string{redactor.Text("marshal body: " + err.Error())}
			return res
		}
		bodyReader = bytes.NewReader(raw)
	}

	req, err := http.NewRequestWithContext(ctx, ps.op.Method, target.String(), bodyReader)
	if err != nil {
		res.Failures = []string{redactor.Text("build request: " + err.Error())}
		return res
	}
	if ps.body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	for k, v := range opts.Headers {
		req.Header.Set(k, v)
	}

	start := time.Now()
	resp, err := client.Do(req)
	dur := time.Since(start)
	res.DurationMS = dur.Milliseconds()
	if err != nil {
		res.Failures = []string{redactor.Text("request failed: " + err.Error())}
		return res
	}
	defer resp.Body.Close()
	res.Status = resp.StatusCode

	bodyBytes, err := io.ReadAll(io.LimitReader(resp.Body, MaxResponseBytes+1))
	if err != nil {
		res.Failures = []string{redactor.Text("read response: " + err.Error())}
		return res
	}
	truncated := int64(len(bodyBytes)) > MaxResponseBytes
	if truncated {
		bodyBytes = bodyBytes[:MaxResponseBytes]
	}

	var failures []string
	if resp.StatusCode >= 500 {
		failures = append(failures, fmt.Sprintf("server error HTTP %d", resp.StatusCode))
	} else if !ps.expect404 && !ps.expect4xx && resp.StatusCode >= 400 {
		failures = append(failures, fmt.Sprintf("client error HTTP %d", resp.StatusCode))
	}
	if ps.expect404 && resp.StatusCode != http.StatusNotFound {
		failures = append(failures, fmt.Sprintf("expected HTTP 404 for missing resource probe, got %d", resp.StatusCode))
	}
	if ps.expect4xx && (resp.StatusCode < 400 || resp.StatusCode >= 500) {
		failures = append(failures, fmt.Sprintf("expected HTTP 4xx for negative payload (%s), got %d", ps.label, resp.StatusCode))
	}

	if check := checker.Check(apicheck.Response{
		Service:    opts.Service,
		Method:     ps.op.Method,
		Path:       ps.reqPath,
		FullPath:   target.Path,
		Status:     resp.StatusCode,
		Body:       bodyBytes,
		Truncated:  truncated,
		DurationMS: res.DurationMS,
	}); check != nil {
		if check.Undeclared {
			failures = append(failures, fmt.Sprintf("HTTP %d is not declared in OpenAPI for %s", check.Status, check.Operation))
		}
		for _, m := range check.Misfits {
			failures = append(failures, fmt.Sprintf("schema mismatch at %s: %s", m.Path, m.Text()))
		}
		if check.LimitMS > 0 {
			failures = append(failures, fmt.Sprintf("response took %dms, exceeding max-time %dms", check.TookMS, check.LimitMS))
		}
	}

	for i, f := range failures {
		failures[i] = redactor.Text(f)
	}
	res.Failures = failures
	res.Passed = len(failures) == 0
	return res
}

func hasPathParams(p string) bool {
	return pathParamRE.MatchString(p)
}

func synthesizeMissingPath(op openapi.Operation) string {
	paramByName := make(map[string]openapi.Param, len(op.Params))
	for _, p := range op.Params {
		if p.In == "path" {
			paramByName[p.Name] = p
		}
	}
	return pathParamRE.ReplaceAllStringFunc(op.Path, func(tok string) string {
		name := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(tok, "{"), "}"))
		if p, ok := paramByName[name]; ok {
			switch p.Type {
			case "integer", "number":
				return "999999999"
			case "string":
				if strings.EqualFold(p.Format, "uuid") {
					return "00000000-0000-0000-0000-000000000000"
				}
			}
		}
		return missingProbeID
	})
}

func joinURL(base *url.URL, reqPath string, query url.Values) *url.URL {
	u := *base
	basePath := strings.TrimRight(base.Path, "/")
	if !strings.HasPrefix(reqPath, "/") {
		reqPath = "/" + reqPath
	}
	u.Path = basePath + reqPath
	u.RawPath = ""
	if len(query) > 0 {
		u.RawQuery = query.Encode()
	} else {
		u.RawQuery = ""
	}
	return &u
}

func noRedirectClient(base *http.Client, timeout time.Duration) *http.Client {
	c := http.Client{Timeout: timeout}
	if base != nil {
		c = *base
		if c.Timeout <= 0 {
			c.Timeout = timeout
		}
	}
	c.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &c
}

func newRedactor(opts Options) (*redact.Redactor, error) {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, fmt.Errorf("generate ephemeral redaction key: %w", err)
	}
	redactHeaders := make(map[string]bool, len(opts.RedactConfig.Headers))
	for _, h := range opts.RedactConfig.Headers {
		if trimmed := strings.ToLower(strings.TrimSpace(h)); trimmed != "" {
			redactHeaders[trimmed] = true
		}
	}
	var vals []string
	vals = append(vals, opts.SecretValues...)
	for k, v := range opts.Headers {
		if v == "" {
			continue
		}
		tok := stripAuthScheme(v)
		if tok != "" || redact.Name(k) || strings.EqualFold(k, "authorization") || strings.EqualFold(k, "cookie") || redactHeaders[strings.ToLower(k)] {
			vals = append(vals, v)
			if tok != "" && tok != v {
				vals = append(vals, tok)
			}
		}
	}
	red, err := redact.New(opts.RedactConfig, func() []string { return vals }, key)
	if err != nil {
		red, err = redact.New(config.Redact{}, func() []string { return vals }, key)
	}
	return red, err
}

func stripAuthScheme(v string) string {
	trimmed := strings.TrimSpace(v)
	lower := strings.ToLower(trimmed)
	for _, prefix := range []string{"bearer ", "token ", "basic "} {
		if strings.HasPrefix(lower, prefix) {
			return strings.TrimSpace(trimmed[len(prefix):])
		}
	}
	return ""
}

// FormatText writes a human-readable summary of a smoke run.
func FormatText(w io.Writer, s Summary) {
	fmt.Fprintf(w, "Smoke %s (%s)\n", s.BaseURL, s.Spec)
	for _, r := range s.Results {
		if r.Skipped {
			fmt.Fprintf(w, "  SKIP  %-6s %s (%s)\n", r.Method, r.Path, r.SkipReason)
			continue
		}
		state := "PASS"
		if !r.Passed {
			state = "FAIL"
		}
		label := ""
		if r.Label != "" {
			label = " [" + r.Label + "]"
		}
		fmt.Fprintf(w, "  %s  %-6s %s%s  HTTP %d  %dms\n", state, r.Method, r.Path, label, r.Status, r.DurationMS)
		for _, f := range r.Failures {
			fmt.Fprintf(w, "        - %s\n", f)
		}
	}
	fmt.Fprintf(w, "\nSummary: %d ran, %d passed, %d failed, %d skipped\n", s.Ran, s.Passed, s.Failed, s.Skipped)
}

// WriteReports writes smoke.json and smoke.md into dir using os.OpenRoot + atomicfile.
func WriteReports(dir string, s Summary) error {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(abs, 0o755); err != nil {
		return err
	}
	root, err := os.OpenRoot(abs)
	if err != nil {
		return err
	}
	defer root.Close()

	jsonBytes, err := atomicfile.EncodeJSON(s)
	if err != nil {
		return err
	}
	if err := atomicfile.WriteIn(root, "smoke.json", jsonBytes, 0o644); err != nil {
		return err
	}
	var md bytes.Buffer
	fmt.Fprintf(&md, "# Semar Smoke Report\n\n- **Base URL:** `%s`\n- **Spec:** `%s`\n- **Result:** %d ran, %d passed, %d failed, %d skipped\n\n",
		s.BaseURL, s.Spec, s.Ran, s.Passed, s.Failed, s.Skipped)
	md.WriteString("| Result | Method | Path | Status | Duration | Detail |\n")
	md.WriteString("| --- | --- | --- | --- | --- | --- |\n")
	for _, r := range s.Results {
		if r.Skipped {
			fmt.Fprintf(&md, "| SKIP | `%s` | `%s` | - | - | %s |\n",
				escapeMDCell(r.Method), escapeMDCell(r.Path), escapeMDCell(r.SkipReason))
			continue
		}
		state := "PASS"
		if !r.Passed {
			state = "FAIL"
		}
		detail := r.Label
		if len(r.Failures) > 0 {
			detail = strings.Join(r.Failures, "; ")
		}
		fmt.Fprintf(&md, "| %s | `%s` | `%s` | %d | %dms | %s |\n",
			state, escapeMDCell(r.Method), escapeMDCell(r.Path), r.Status, r.DurationMS, escapeMDCell(detail))
	}
	return atomicfile.WriteIn(root, "smoke.md", md.Bytes(), 0o644)
}

func escapeMDCell(s string) string {
	r := strings.NewReplacer("\r\n", " ", "\n", " ", "\r", " ", "|", `\|`)
	return r.Replace(s)
}
