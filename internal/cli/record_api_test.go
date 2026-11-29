package cli

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jancuk/semar/internal/fixture"
	"github.com/jancuk/semar/internal/keychain"
)

func TestRecordAPICommand(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost && r.URL.Path == "/items" {
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":"itm-7","name":"pen"}`))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"itm-7","name":"pen"}`))
	}))
	defer upstream.Close()

	repo := t.TempDir()
	ctx := withAPIRecording(t.Context(), apiRecHooks{
		drive: func(proxyURL string) {
			client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
			req, _ := http.NewRequest(http.MethodPost, proxyURL+"/items", bytes.NewBufferString(`{"name":"pen","password":"secret"}`))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer SECRETTOKEN")
			resp, err := client.Do(req)
			if err == nil {
				_ = resp.Body.Close()
			}
			resp2, err := client.Get(proxyURL + "/items/itm-7")
			if err == nil {
				_ = resp2.Body.Close()
			}
		},
	})

	var stdout, stderr bytes.Buffer
	code := run(ctx, []string{
		"record", "API-1-01",
		"--api",
		"--target", upstream.URL,
		"--service", "catalog",
		"--save-fixture", "item.created",
		"--dir", repo,
	}, &stdout, &stderr, options{
		Keychain: keychain.Memory(),
		User:     func() (string, error) { return "alice", nil },
	})
	if code != ExitOK {
		t.Fatalf("exit %d, stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}

	featurePath := filepath.Join(repo, ".semar", "scenarios", "API-1", "API-1-01.feature")
	feat, err := os.ReadFile(featurePath)
	if err != nil {
		t.Fatalf("expected .feature file at %s: %v", featurePath, err)
	}
	if strings.Contains(string(feat), "SECRETTOKEN") {
		t.Fatalf("secret leaked into .feature: %s", string(feat))
	}

	fxPath := filepath.Join(repo, ".semar", "fixtures", "item.created.yaml")
	fxBytes, err := os.ReadFile(fxPath)
	if err != nil {
		t.Fatalf("expected fixture at %s: %v", fxPath, err)
	}
	if _, err := fixture.Parse(fxBytes, fxPath); err != nil {
		t.Fatalf("saved fixture failed parse: %v\n%s", err, string(fxBytes))
	}
}

func TestRecordAPIIncompatibleFlagsNoPanic(t *testing.T) {
	dir := t.TempDir()
	cases := [][]string{
		{"record", "--api", "--ui", "--dir", dir},
		{"record", "--api", "--flow", "login", "--dir", dir},
		{"record", "API-1-01", "--api", "--resume", "--dir", dir},
		{"record", "API-1-01", "--api", "--surface", "web", "--dir", dir},
		{"record", "--surface", "api", "--ui", "--dir", dir},
		{"record", "API-1-01", "--api", "--use", "login", "--dir", dir},
		{"record", "API-1-01", "--api", "--given", "user", "--dir", dir},
		{"record", "API-1-01", "--api", "--open", "/x", "--dir", dir},
		{"record", "API-1-01", "--api", "--app", "shop", "--dir", dir},
		{"record", "API-1-01", "--api", "--secret-env", "PW", "--dir", dir},
	}
	for _, args := range cases {
		var stdout, stderr bytes.Buffer
		code := run(t.Context(), args, &stdout, &stderr, options{Keychain: keychain.Memory()})
		if code == ExitOK {
			t.Fatalf("args %v: expected error, got ExitOK", args)
		}
	}
}

func TestRecordAPIEndToEndReplayWithSemarRun(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer replay-token-123" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/orders":
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":"ord-99","status":"created"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/orders/ord-99":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":"ord-99","status":"created"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	repo := t.TempDir()
	semarDir := filepath.Join(repo, ".semar")
	if err := os.MkdirAll(semarDir, 0o755); err != nil {
		t.Fatal(err)
	}
	host := strings.TrimPrefix(upstream.URL, "http://")
	cfgYAML := `version: 1
authProfiles:
  default:
    secrets:
      token: env:TEST_API_TOKEN
    session:
      header: Authorization
      value: "Bearer {{secret.token}}"
environments:
  local:
    kind: test
    hosts:
      - ` + host + `
    methods: [GET, POST]
    effects:
      mode: test_data
    services:
      - name: orders
        baseUrl: ` + upstream.URL + `
`
	if err := os.WriteFile(filepath.Join(semarDir, "semar.yaml"), []byte(cfgYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	opts := options{
		Keychain: keychain.Memory(),
		User:     func() (string, error) { return "alice", nil },
		LookupEnv: func(k string) (string, bool) {
			if k == "TEST_API_TOKEN" {
				return "replay-token-123", true
			}
			return "", false
		},
	}

	ctx := withAPIRecording(t.Context(), apiRecHooks{
		drive: func(proxyURL string) {
			client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
			req1, _ := http.NewRequest(http.MethodPost, proxyURL+"/v1/orders", bytes.NewBufferString(`{"item":"book"}`))
			req1.Header.Set("Content-Type", "application/json")
			req1.Header.Set("Authorization", "Bearer replay-token-123")
			if resp, err := client.Do(req1); err == nil {
				_ = resp.Body.Close()
			}
			req2, _ := http.NewRequest(http.MethodGet, proxyURL+"/v1/orders/ord-99", nil)
			req2.Header.Set("Authorization", "Bearer replay-token-123")
			if resp, err := client.Do(req2); err == nil {
				_ = resp.Body.Close()
			}
		},
	})

	var stdout, stderr bytes.Buffer
	code := run(ctx, []string{"record", "E2E-1-01", "--api", "--dir", repo}, &stdout, &stderr, opts)
	if code != ExitOK {
		t.Fatalf("record --api failed (exit %d): stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}

	// Replay the recorded scenario via `semar run`.
	stdout.Reset()
	stderr.Reset()
	code = run(t.Context(), []string{"run", "--scenario", "E2E-1-01", "--build", "orders=abc1234", "--dir", repo}, &stdout, &stderr, opts)
	if code != ExitOK {
		t.Fatalf("semar run replay failed (exit %d): stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
}
