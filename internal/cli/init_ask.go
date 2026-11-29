package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/jancuk/semar/internal/build"
	"github.com/jancuk/semar/internal/detect"
	"github.com/jancuk/semar/internal/idcheck"
	"github.com/jancuk/semar/internal/knowledge"
)

// asker puts a question to a person at a terminal and reads one line. It reads from one buffered
// reader for the whole conversation, so a line that was sent early is not lost between questions.
type asker struct {
	ctx context.Context
	in  *bufio.Reader
	out io.Writer
}

func newAsker(ctx context.Context, in io.Reader, out io.Writer) *asker {
	return &asker{ctx: ctx, in: bufio.NewReader(in), out: out}
}

// ask prints the question and returns the answer without its line end. ok is false when the input
// ended before any text or the command was interrupted, which is the same as no answer.
func (a *asker) ask(question string) (answer string, ok bool) {
	fmt.Fprint(a.out, question+": ")
	line := make(chan string, 1)
	go func() {
		s, _ := a.in.ReadString('\n')
		line <- s
	}()
	select {
	case s := <-line:
		if s == "" {
			fmt.Fprintln(a.out)
			return "", false
		}
		return strings.TrimSpace(s), true
	case <-a.ctx.Done():
		return "", false
	}
}

// askInit completes the flags of init with what a person says. It asks only what no flag gave.
// answersWebPage says whether the address answers with a web page, which a person signs in to in a
// browser and which needs no token.
func askInit(a *asker, dir string, f *initFlags, given map[string]bool, answersWebPage func(addr string) bool) error {
	for _, line := range foundLines(dir) {
		fmt.Fprintln(a.out, line)
	}
	detected, _ := detect.Detect(a.ctx, dir, detect.Options{
		FindChrome: func(string) (string, error) { return "", nil },
		FindADB:    func(func(string) (string, bool), string) (string, error) { return "", nil },
	})
	if lines := detected.SummaryLines(); len(lines) > 0 {
		fmt.Fprintf(a.out, "Found   %s\n", strings.Join(lines, "; "))
	}
	prompt := "Address of the service in the test environment"
	if detected.Mobile != nil && detected.Mobile.AppPackage != "" {
		prompt = fmt.Sprintf("Address of the service in the test environment, or Enter for Android (%s)", detected.Mobile.AppPackage)
	}
	addr, ok := a.ask(prompt)
	if !ok {
		if a.ctx.Err() != nil {
			return a.ctx.Err()
		}
		return fmt.Errorf("--base-url is required: input ended before an address was given")
	}
	if addr == "" {
		if detected.Mobile != nil && detected.Mobile.AppPackage != "" {
			f.androidPackage = detected.Mobile.AppPackage
			if len(detected.Mobile.DebugAPKs) > 0 {
				f.androidAPK = detected.Mobile.DebugAPKs[0]
			}
			f.noToken = true
			return nil
		}
		return fmt.Errorf("--base-url is required: the address of the service in the environment, such as https://orders.uat.example.com")
	}
	f.baseURL = addr

	if !given["token-env"] {
		if answersWebPage(addr) {
			name, _ := a.ask("Environment variable that holds the token, or Enter for none")
			f.noToken = name == ""
			if name != "" {
				f.tokenEnv = name
			}
		} else if name, _ := a.ask("Environment variable that holds the token [" + defaultTokenEnv + "]"); name != "" {
			f.tokenEnv = name
		}
	}
	if !describedAlready(f.describe, "default") {
		if d, _ := a.ask("Who is this account, in one line"); d != "" {
			f.describe = append(f.describe, "default="+d)
		}
	}
	if err := askWebSignIn(a, f, "default", ""); err != nil {
		return err
	}
	if given["account"] {
		return nil
	}
	for {
		name, _ := a.ask("Another account? Name, or Enter for none")
		if name == "" {
			return nil
		}
		if err := idcheck.Check("account name", name); err != nil {
			return fmt.Errorf("the account name %q: %w", name, err)
		}
		env, _ := a.ask("  Environment variable of its token")
		if env == "" {
			return fmt.Errorf("the account %s needs the environment variable that holds its token", name)
		}
		f.accounts = append(f.accounts, name+"="+env)
		if !describedAlready(f.describe, name) {
			if d, _ := a.ask("  Who is this account, in one line"); d != "" {
				f.describe = append(f.describe, name+"="+d)
			}
		}
		if err := askWebSignIn(a, f, name, "  "); err != nil {
			return err
		}
	}
}

// askWebSignIn asks which user an account signs in with on the web, and the variable of its
// password. It asks nothing of an account that a flag named.
func askWebSignIn(a *asker, f *initFlags, name, indent string) error {
	if describedAlready(f.webUsers, name) || describedAlready(f.webPasswordEnvs, name) {
		return nil
	}
	user, _ := a.ask(indent + "User that this account signs in with on the web, or Enter for none")
	if user == "" {
		return nil
	}
	env, _ := a.ask(indent + "Environment variable of its web password")
	if env == "" {
		return fmt.Errorf("the account %s needs the environment variable that holds its web password", name)
	}
	f.webUsers = append(f.webUsers, name+"="+user)
	f.webPasswordEnvs = append(f.webPasswordEnvs, name+"="+env)
	return nil
}

func describedAlready(describe []string, name string) bool {
	for _, d := range describe {
		if n, _, _ := strings.Cut(d, "="); n == name {
			return true
		}
	}
	return false
}

// foundLines says what init found in the repository: the API document, the documents, and the
// ticket files, as the knowledge of the plan would list them.
func foundLines(dir string) []string {
	var parts []string
	for _, k := range knowledge.Conventional(dir) {
		switch k.ID {
		case "api":
			parts = append(parts, k.Path+" (API document)")
		case "docs":
			parts = append(parts, fmt.Sprintf("%s/ (%s)", k.Path, plural(countFiles(dir, k.Path, "docs/tickets"), "document")))
		case "tickets":
			parts = append(parts, fmt.Sprintf("%s/ (%s)", k.Path, plural(countFiles(dir, k.Path, ""), "ticket")))
		}
	}
	if len(parts) == 0 {
		return nil
	}
	return []string{"Found   " + strings.Join(parts, ", ")}
}

const maxCounted = 10000

// countFiles counts the regular files below rel, except those below skip. A link is never followed.
func countFiles(dir, rel, skip string) int {
	n := 0
	root := filepath.Join(dir, filepath.FromSlash(rel))
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		switch {
		case err != nil || n >= maxCounted:
			return filepath.SkipAll
		case d.IsDir():
			if r, e := filepath.Rel(dir, p); e == nil && skip != "" && filepath.ToSlash(r) == skip {
				return filepath.SkipDir
			}
		case d.Type().IsRegular():
			n++
		}
		return nil
	})
	return n
}

// printAskedDone ends an init that asked its questions. It lists the variables that the person
// still has to export, and the next command.
func printAskedDone(w io.Writer, f initFlags, lookup func(string) (string, bool)) {
	fmt.Fprintf(w, "Wrote %s.", configFileName)
	var missing []string
	need := func(env, what, who string) {
		if v, ok := lookup(env); !ok || v == "" {
			missing = append(missing, fmt.Sprintf("export %s=<the %s of %s>", env, what, who))
		}
	}
	if !f.noToken {
		need(f.tokenEnv, "token", "the default account")
	}
	for _, a := range f.accounts {
		if name, env, ok := strings.Cut(a, "="); ok {
			need(env, "token", "the account "+name)
		}
	}
	for _, a := range f.webPasswordEnvs {
		if name, env, ok := strings.Cut(a, "="); ok {
			need(env, "web password", "the account "+name)
		}
	}
	standaloneAndroid := f.baseURL == "" && f.androidPackage != ""
	if len(missing) == 0 && (!f.noToken || standaloneAndroid) {
		fmt.Fprintln(w, " "+initNext(f))
		return
	}
	fmt.Fprintln(w)
	if f.noToken && !standaloneAndroid {
		fmt.Fprintln(w, noTokenLine)
	}
	for _, m := range missing {
		fmt.Fprintln(w, m)
	}
	fmt.Fprintln(w, initNext(f))
}

// initNext is the command that follows init. A web application has no token, so its tests need the
// sign-in of semar login first. A standalone Android app needs doctor --fix and record.
func initNext(f initFlags) string {
	if f.baseURL == "" && f.androidPackage != "" {
		return "Next: semar doctor --fix, then semar record"
	}
	if f.noToken {
		return "Next: semar login"
	}
	return "Next: semar run"
}

const (
	versionPath     = "/version"
	probeTimeout    = 5 * time.Second
	maxProbeBody    = 64 << 10
	probeNotFoundTo = "To name one, add build: {probe: http, url: <address>, commit: <JSONPath of the commit>} to the service in " + configFileName
)

// findBuildProbe looks for the build probe of a service the way a team usually builds one: GET to
// /version on the address of the service, answered with JSON that holds the commit at $.commit.
// It sends that one request, with no credential, and follows no redirect, so it reaches only the
// host of the service. It returns the address when it found a probe.
func findBuildProbe(ctx context.Context, client *http.Client, baseURL string) (string, bool) {
	target := strings.TrimRight(baseURL, "/") + versionPath
	resp, done, err := probeGet(ctx, client, target, "application/json")
	if err != nil {
		return "", false
	}
	defer done()
	if resp.StatusCode != http.StatusOK {
		return "", false
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxProbeBody))
	if err != nil {
		return "", false
	}
	var doc struct {
		Commit any `json:"commit"`
	}
	if json.Unmarshal(body, &doc) != nil {
		return "", false
	}
	if s, ok := doc.Commit.(string); !ok || strings.TrimSpace(s) == "" {
		return "", false
	}
	return target, true
}

// isWebPage sends one GET to the address and reports whether it answers text/html. A web application
// is signed in to in a browser, so its address needs no token. It reads no body.
func isWebPage(ctx context.Context, client *http.Client, baseURL string) bool {
	resp, done, err := probeGet(ctx, client, baseURL, "text/html")
	if err != nil {
		return false
	}
	defer done()
	media, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	return err == nil && media == "text/html" && resp.StatusCode < http.StatusInternalServerError
}

// probeGet sends one GET with no credential and follows no redirect, so it reaches only the host of
// the address. done ends the request and closes the body.
func probeGet(ctx context.Context, client *http.Client, target, accept string) (resp *http.Response, done func(), err error) {
	if client == nil {
		client = &http.Client{Timeout: probeTimeout}
	}
	c := *client
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		cancel()
		return nil, nil, err
	}
	req.Header.Set("Accept", accept)
	req.Header.Set("User-Agent", "semar/"+Version)
	resp, err = c.Do(req)
	if err != nil {
		cancel()
		return nil, nil, err
	}
	return resp, func() { resp.Body.Close(); cancel() }, nil
}

// tokenMayBeSkipped reports whether init may write an account with no token: no flag named a token,
// and the default variable is not set.
func tokenMayBeSkipped(given map[string]bool, lookup func(string) (string, bool)) bool {
	for _, name := range []string{"token-env", "auth-header", "auth-value", "account"} {
		if given[name] {
			return false
		}
	}
	v, ok := lookup(defaultTokenEnv)
	return !ok || v == ""
}

const noTokenLine = "The address answers with a web page, so the account default has no token. To add one later, add session and secrets to authProfiles.default in " + configFileName + "."

// noProbeConsequence says what the build is when no probe was found.
func noProbeConsequence(baseURL string) string {
	if build.IsLocal(baseURL) {
		return "The service is on this machine, so the head commit of the repository is its build. " + probeNotFoundTo + "."
	}
	return probeNotFoundTo + ". Until then, name the build with semar run --build <commit>."
}
