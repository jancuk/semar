package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"github.com/jancuk/semar/internal/config"
	"github.com/jancuk/semar/internal/doctor"
	"github.com/jancuk/semar/internal/keychain"
	"github.com/jancuk/semar/internal/provider"
	"github.com/jancuk/semar/internal/provider/claude"
	"github.com/jancuk/semar/internal/provider/fake"
	"github.com/jancuk/semar/internal/secret"
)

func TestDoctorCommandJSONAndExitCodes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	dir := t.TempDir()
	home := t.TempDir()
	store := keychain.Memory()

	if err := os.MkdirAll(filepath.Join(dir, ".semar"), 0o755); err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(srv.URL)
	cfgYAML := "version: 1\nenvironments:\n  uat:\n    kind: test\n    hosts: [\"" + u.Host + "\"]\n    methods: [GET]\n    effects: {mode: test_data}\n    services:\n      - name: orders\n        baseUrl: " + srv.URL + "\nauthProfiles:\n  default:\n    session: {header: Authorization, value: \"Bearer {{secret.TOKEN}}\"}\n    secrets: {TOKEN: \"env:ORDERS_TOKEN\"}\n"
	if err := os.WriteFile(filepath.Join(dir, ".semar", "semar.yaml"), []byte(cfgYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	opts := options{
		Home:      home,
		Keychain:  store,
		HTTP:      srv.Client(),
		LookupEnv: func(string) (string, bool) { return "", false },
		Providers: func(root string) *provider.Registry {
			r := provider.NewRegistry()
			r.Register(claude.Kind, func(cfg config.Provider) (provider.Instance, error) { return fake.New(cfg, root) })
			return r
		},
	}

	// Missing secret -> exit 2 (ExitUndecided) and valid JSON report.
	var out, errw bytes.Buffer
	code := run(context.Background(), []string{"doctor", "--json", "--dir", dir}, &out, &errw, opts)
	if code != ExitUndecided {
		t.Fatalf("doctor with missing secret: exit=%d stdout=%q stderr=%q", code, out.String(), errw.String())
	}
	var rep doctor.Report
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, out.String())
	}
	if rep.Missing == 0 {
		t.Fatalf("expected missing > 0, got %+v", rep)
	}

	// Store secret in keychain + run --fix -> exit 0 and .gitignore created.
	if err := store.Set(secret.KeychainKey("ORDERS_TOKEN"), "tok-123"); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errw.Reset()
	code = run(context.Background(), []string{"doctor", "--fix", "--json", "--dir", dir}, &out, &errw, opts)
	if code != ExitOK {
		t.Fatalf("doctor after keychain + fix: exit=%d stdout=%q stderr=%q", code, out.String(), errw.String())
	}
	if _, err := os.Stat(filepath.Join(dir, ".semar", ".gitignore")); err != nil {
		t.Fatalf("expected .semar/.gitignore created by --fix: %v", err)
	}
}
