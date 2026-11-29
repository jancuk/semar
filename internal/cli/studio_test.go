package cli

import (
	"context"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jancuk/semar/internal/keychain"
)

// startControlCenter runs semar studio as a command, and waits for the address that it prints.
func startControlCenter(t *testing.T, dir string, args ...string) (*studioRun, keychain.Store) {
	t.Helper()
	store := keychain.Memory()
	o := options{
		LookupEnv:   func(string) (string, bool) { return "", false },
		OpenBrowser: func(string) error { return nil },
		Keychain:    store,
		Home:        t.TempDir(),
	}.withDefaults()
	run := &studioRun{stderr: &lockedBuffer{}, done: make(chan error, 1)}
	stdout := &lockedBuffer{}
	cmd := newStudioCommand(o)
	cmd.SetArgs(append([]string{"--no-open", "--port", "0", "--dir", dir}, args...))
	cmd.SetOut(stdout)
	cmd.SetErr(run.stderr)
	ctx, cancel := context.WithCancel(context.Background())
	run.cancel = cancel
	go func() { run.done <- cmd.ExecuteContext(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-run.done:
		case <-time.After(10 * time.Second):
		}
	})
	deadline := time.Now().Add(5 * time.Second)
	for {
		if line, _, ok := strings.Cut(stdout.String(), "\n"); ok {
			run.url = line
			break
		}
		select {
		case err := <-run.done:
			run.done <- err
			return &studioRun{done: run.done, stderr: run.stderr}, store
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("no address was printed")
		}
		time.Sleep(10 * time.Millisecond)
	}
	u, err := url.Parse(run.url)
	if err != nil {
		t.Fatal(err)
	}
	run.host = u.Host
	for _, kv := range strings.Split(u.Fragment, "&") {
		if v, ok := strings.CutPrefix(kv, "token="); ok {
			run.token = v
		}
	}
	return run, store
}

func TestStudioCommandServesTheControlCenterAndStops(t *testing.T) {
	dir := t.TempDir()
	run, store := startControlCenter(t, dir, "--tab", "run")
	if !strings.HasPrefix(run.url, "http://127.0.0.1:") || run.token == "" || !strings.Contains(run.url, "/#token=") || !strings.HasSuffix(run.url, "&tab=run") {
		t.Fatalf("address = %q", run.url)
	}
	if !strings.Contains(run.stderr.String(), "Ctrl+C") {
		t.Errorf("stderr = %q", run.stderr.String())
	}
	if code, _ := run.call(t, "GET", "/api/state", "", ""); code != 403 {
		t.Errorf("no token = %d, want 403", code)
	}
	code, body := run.call(t, "GET", "/api/state", run.token, "")
	var st struct {
		ControlEnabled bool   `json:"controlEnabled"`
		Tab            string `json:"tab"`
	}
	if code != 200 || json.Unmarshal([]byte(body), &st) != nil || !st.ControlEnabled || st.Tab != "run" {
		t.Fatalf("state = %d %s", code, body)
	}
	if code, body := run.call(t, "GET", "/api/doctor", run.token, ""); code != 200 || !strings.Contains(body, `"checks"`) {
		t.Errorf("doctor = %d %s", code, body)
	}
	if code, body := run.call(t, "GET", "/api/runs", run.token, ""); code != 200 || !strings.Contains(body, `"runs":[]`) {
		t.Errorf("runs = %d %s", code, body)
	}

	// The configuration is written below the repository, from the page.
	if code, body := run.call(t, "POST", "/api/config/env", run.token, `{"name":"uat","hosts":["api.example.com"]}`); code != 200 {
		t.Fatalf("add env = %d %s", code, body)
	}
	if _, err := os.Stat(filepath.Join(dir, ".semar", "semar.yaml")); err != nil {
		t.Errorf("no configuration was written: %v", err)
	}
	if code, body := run.call(t, "POST", "/api/config/service", run.token, `{"name":"shop","baseUrl":"https://api.example.com"}`); code != 200 {
		t.Fatalf("add service = %d %s", code, body)
	}
	if code, body := run.call(t, "GET", "/api/catalog", run.token, ""); code != 200 || !strings.Contains(body, `"uat"`) {
		t.Errorf("catalog = %d %s", code, body)
	}

	// A secret goes to the keychain and is in no answer.
	const canary = "studio-canary-secret"
	code, body = run.call(t, "POST", "/api/auth/key", run.token, `{"name":"SHOP_TOKEN","value":"`+canary+`"}`)
	if code != 200 || strings.Contains(body, canary) {
		t.Fatalf("store = %d %s", code, body)
	}
	if v, err := store.Get("env.SHOP_TOKEN"); err != nil || v != canary {
		t.Errorf("keychain = %q, %v", v, err)
	}
	if code, body := run.call(t, "GET", "/api/auth/keys", run.token, ""); code != 200 || strings.Contains(body, canary) || !strings.Contains(body, "SHOP_TOKEN") {
		t.Errorf("keys = %d %s", code, body)
	}
	if code, body := run.call(t, "POST", "/api/auth/key", run.token, `{"name":"bad name","value":"x"}`); code != 400 {
		t.Errorf("a bad name = %d %s", code, body)
	}

	// A run needs choosing something, and a report that is not there is a 404.
	if code, _ := run.call(t, "POST", "/api/run/start", run.token, `{}`); code != 400 {
		t.Errorf("an empty run = %d, want 400", code)
	}
	if code, _ := run.call(t, "GET", "/api/runs/r-nope/report.html", run.token, ""); code != 404 {
		t.Errorf("a missing report = %d, want 404", code)
	}

	run.cancel()
	select {
	case err := <-run.done:
		if err != nil {
			t.Errorf("the command ended with %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the command did not stop")
	}
}

func TestStudioCommandRefusesABadTab(t *testing.T) {
	run, _ := startControlCenter(t, t.TempDir(), "--tab", "nope")
	select {
	case err := <-run.done:
		if err == nil || !strings.Contains(err.Error(), "--tab") {
			t.Errorf("err = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the command did not end")
	}
}

func TestStudioIsHiddenAndTheHelpKeepsItsLayout(t *testing.T) {
	root := newRoot(&lockedBuffer{}, &lockedBuffer{}, options{}.withDefaults())
	c, _, err := root.Find([]string{"studio"})
	if err != nil || c.Name() != "studio" || !c.Hidden {
		t.Fatalf("studio = %v, %v", c, err)
	}
}

func TestStudioSmokeSpecIsResolvedAgainstTheRepository(t *testing.T) {
	c := &studioControl{repo: filepath.Join(string(filepath.Separator), "work", "other")}
	for in, want := range map[string]string{
		"":                     "",
		"api/openapi.yaml":     filepath.Join(c.repo, "api", "openapi.yaml"),
		"https://x.test/o.yml": "https://x.test/o.yml",
	} {
		if got := c.specPath(in); got != want {
			t.Errorf("specPath(%q) = %q, want %q", in, got, want)
		}
	}
	abs := filepath.Join(string(filepath.Separator), "abs", "o.yaml")
	if got := c.specPath(abs); got != abs {
		t.Errorf("specPath(%q) = %q", abs, got)
	}
}

func TestStudioCommandRefusesASmokeSpecThatIsNotInTheCatalogAndABadAddress(t *testing.T) {
	run, _ := startControlCenter(t, t.TempDir())
	for _, body := range []string{
		`{"spec":"/etc/passwd"}`, `{"spec":"../x.yaml"}`, `{"baseUrl":"/tmp/x"}`, `{"baseUrl":"file:///etc/passwd"}`,
	} {
		if code, out := run.call(t, "POST", "/api/smoke/run", run.token, body); code != 400 {
			t.Errorf("smoke %s = %d %s, want 400", body, code, out)
		}
	}
}
