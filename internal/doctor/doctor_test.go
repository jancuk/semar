package doctor_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jancuk/semar/internal/config"
	"github.com/jancuk/semar/internal/doctor"
	"github.com/jancuk/semar/internal/engine/mobile/android"
	"github.com/jancuk/semar/internal/journey"
	"github.com/jancuk/semar/internal/keychain"
	"github.com/jancuk/semar/internal/secret"
)

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func TestPinnedAPKConstantsMatchGuide(t *testing.T) {
	if len(doctor.ServerAPKs) != 2 {
		t.Fatalf("len(ServerAPKs) = %d", len(doctor.ServerAPKs))
	}
	if doctor.ServerAPKs[0].Size != 17968807 || doctor.ServerAPKs[0].SHA256 != "8ff760a2a86b487f53090fbdcd5b0360e67d02bb811887d527a9557b0d59c80d" {
		t.Fatalf("server apk spec mismatch: %+v", doctor.ServerAPKs[0])
	}
	if doctor.ServerAPKs[1].Size != 197183 || doctor.ServerAPKs[1].SHA256 != "e6f729287d72351388fd66597c35b69988b9091a7011954bf92a55d416cb1e1c" {
		t.Fatalf("test apk spec mismatch: %+v", doctor.ServerAPKs[1])
	}
}

func TestDownloadServerAPKsRejectsNonHTTPSNonLoopback(t *testing.T) {
	home := t.TempDir()
	_, err := doctor.DownloadServerAPKs(context.Background(), home, http.DefaultClient, "http://example.com/releases")
	if err == nil || !strings.Contains(err.Error(), "non-HTTPS") {
		t.Fatalf("got err=%v, want non-HTTPS rejection", err)
	}
}

func TestDoctorFixDownloadsAPKsAndCreatesGitignore(t *testing.T) {
	dir := t.TempDir()
	home := t.TempDir()

	// Write a minimal Android config without .gitignore.
	if err := os.MkdirAll(filepath.Join(dir, ".semar"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfgYAML := `version: 1
environments:
  uat:
    kind: test
    methods: [GET]
    effects:
      mode: test_data
    services:
      - name: shop
        android:
          appPackage: com.example.shop
authProfiles:
  default:
    session: {header: Authorization, value: "Bearer {{secret.TOKEN}}"}
    secrets: {TOKEN: "env:API_TOKEN"}
`
	if err := os.WriteFile(filepath.Join(dir, ".semar", "semar.yaml"), []byte(cfgYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	apk1 := []byte("fake-server-apk-bytes")
	apk2 := []byte("fake-test-apk-bytes")
	specs := []doctor.APKSpec{
		{LocalName: "appium-uiautomator2-server.apk", ReleaseName: "server.apk", Size: int64(len(apk1)), SHA256: sha256Hex(apk1)},
		{LocalName: "appium-uiautomator2-server-test.apk", ReleaseName: "test.apk", Size: int64(len(apk2)), SHA256: sha256Hex(apk2)},
	}
	downloads := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		downloads++
		switch r.URL.Path {
		case "/server.apk":
			_, _ = w.Write(apk1)
		case "/test.apk":
			_, _ = w.Write(apk2)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	store := keychain.Memory()
	if err := store.Set(secret.KeychainKey("API_TOKEN"), "secret-from-kc"); err != nil {
		t.Fatal(err)
	}

	runner := fakeADBRunner{
		devicesOut: "List of devices attached\nemulator-5554\tdevice product:sdk model:Pixel\n",
	}
	opts := doctor.Options{
		Dir:        dir,
		Home:       home,
		Fix:        true,
		LookupEnv:  func(string) (string, bool) { return "", false },
		Keychain:   store,
		HTTP:       srv.Client(),
		APKBaseURL: srv.URL,
		APKSpecs:   specs,
		FindChrome: func(string) (string, error) { return "/usr/bin/chrome", nil },
		FindADB:    func(func(string) (string, bool), string) (string, error) { return "/sdk/adb", nil },
		ADBRunner:  runner,
		CheckProvider: func(context.Context, config.Config) *doctor.Check {
			return &doctor.Check{Category: "provider", State: doctor.StateOK, Message: "claude ready"}
		},
	}

	rep := doctor.Run(context.Background(), opts)
	if rep.Missing != 0 {
		t.Fatalf("expected 0 missing after --fix, got %d: %+v", rep.Missing, rep.Checks)
	}
	if rep.Fixed < 2 {
		t.Fatalf("expected at least 2 fixed items (.gitignore + APKs), got %d: %+v", rep.Fixed, rep.Checks)
	}
	if downloads != 2 {
		t.Fatalf("downloads = %d, want 2", downloads)
	}
	// Secret should have been resolved from keychain.
	foundKC := false
	for _, c := range rep.Checks {
		if c.Category == "secrets" && c.State == doctor.StateOK && strings.Contains(c.Message, "keychain") {
			foundKC = true
		}
	}
	if !foundKC {
		t.Errorf("expected secret resolved via keychain in checks: %+v", rep.Checks)
	}

	// Second run should skip downloads because APKs match SHA-256.
	rep2 := doctor.Run(context.Background(), opts)
	if rep2.Missing != 0 || downloads != 2 {
		t.Fatalf("second run: missing=%d downloads=%d", rep2.Missing, downloads)
	}
}

func TestDoctorRejectsCorruptDownloadHash(t *testing.T) {
	home := t.TempDir()
	good := []byte("expected-bytes")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("tampered-bytes"))
	}))
	defer srv.Close()

	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, ".semar"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfgYAML := "version: 1\nenvironments:\n  uat:\n    kind: test\n    methods: [GET]\n    effects: {mode: test_data}\n    services:\n      - name: shop\n        android: {appPackage: com.example.shop}\nauthProfiles:\n  default: {}\n"
	if err := os.WriteFile(filepath.Join(dir, ".semar", "semar.yaml"), []byte(cfgYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	rep := doctor.Run(context.Background(), doctor.Options{
		Dir:        dir,
		Home:       home,
		Fix:        true,
		LookupEnv:  func(string) (string, bool) { return "", false },
		Keychain:   keychain.Memory(),
		HTTP:       srv.Client(),
		APKBaseURL: srv.URL,
		APKSpecs:   []doctor.APKSpec{{LocalName: "appium-uiautomator2-server.apk", ReleaseName: "a.apk", Size: int64(len(good)), SHA256: sha256Hex(good)}},
		FindADB:    func(func(string) (string, bool), string) (string, error) { return "/sdk/adb", nil },
		ADBRunner:  fakeADBRunner{devicesOut: "List of devices attached\nemulator-5554\tdevice\n"},
	})
	if rep.Missing == 0 {
		t.Fatalf("expected missing check on hash mismatch, got %+v", rep.Checks)
	}
	if _, err := os.Stat(filepath.Join(home, "android", "appium-uiautomator2-server.apk")); err == nil {
		t.Fatal("tampered APK must not be written to disk")
	}
}

type fakeADBRunner struct {
	android.ExecRunner
	devicesOut string
}

func (f fakeADBRunner) Quiet(context.Context, string, ...string) error { return nil }
func (f fakeADBRunner) Output(_ context.Context, _ string, args ...string) ([]byte, error) {
	if len(args) > 0 && args[0] == "devices" {
		return []byte(f.devicesOut), nil
	}
	return []byte(""), nil
}

func TestDoctorAPKDownloadEdgeCases(t *testing.T) {
	good := []byte("valid-apk-payload")
	spec := doctor.APKSpec{
		LocalName:   "appium-uiautomator2-server.apk",
		ReleaseName: "a.apk",
		Size:        int64(len(good)),
		SHA256:      sha256Hex(good),
	}
	runWithServer := func(t *testing.T, srv *httptest.Server, client *http.Client) doctor.Report {
		t.Helper()
		dir := t.TempDir()
		home := t.TempDir()
		if err := os.MkdirAll(filepath.Join(dir, ".semar"), 0o755); err != nil {
			t.Fatal(err)
		}
		cfgYAML := "version: 1\nenvironments:\n  uat:\n    kind: test\n    methods: [GET]\n    effects: {mode: test_data}\n    services:\n      - name: shop\n        android: {appPackage: com.example.shop}\nauthProfiles:\n  default: {}\n"
		if err := os.WriteFile(filepath.Join(dir, ".semar", "semar.yaml"), []byte(cfgYAML), 0o644); err != nil {
			t.Fatal(err)
		}
		return doctor.Run(context.Background(), doctor.Options{
			Dir:        dir,
			Home:       home,
			Fix:        true,
			LookupEnv:  func(string) (string, bool) { return "", false },
			Keychain:   keychain.Memory(),
			HTTP:       client,
			APKBaseURL: srv.URL,
			APKSpecs:   []doctor.APKSpec{spec},
			FindADB:    func(func(string) (string, bool), string) (string, error) { return "/sdk/adb", nil },
			ADBRunner:  fakeADBRunner{devicesOut: "List of devices attached\nemulator-5554\tdevice\n"},
		})
	}

	t.Run("oversized response rejected", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write(append(append([]byte{}, good...), 'X'))
		}))
		defer srv.Close()
		rep := runWithServer(t, srv, srv.Client())
		if rep.Missing == 0 {
			t.Fatalf("expected missing check for oversized APK, got %+v", rep.Checks)
		}
	})

	t.Run("truncated response rejected", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write(good[:len(good)-3])
		}))
		defer srv.Close()
		rep := runWithServer(t, srv, srv.Client())
		if rep.Missing == 0 {
			t.Fatalf("expected missing check for truncated APK, got %+v", rep.Checks)
		}
	})

	t.Run("non-200 response rejected", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "nope", http.StatusInternalServerError)
		}))
		defer srv.Close()
		rep := runWithServer(t, srv, srv.Client())
		if rep.Missing == 0 {
			t.Fatalf("expected missing check for HTTP 500, got %+v", rep.Checks)
		}
	})

	t.Run("HTTPS to HTTP redirect refused", func(t *testing.T) {
		httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write(good)
		}))
		defer httpSrv.Close()
		tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, httpSrv.URL+"/a.apk", http.StatusFound)
		}))
		defer tlsSrv.Close()
		rep := runWithServer(t, tlsSrv, tlsSrv.Client())
		found := false
		for _, c := range rep.Checks {
			if c.State == doctor.StateMissing && strings.Contains(c.Message, "non-HTTPS") {
				found = true
			}
		}
		if !found {
			t.Fatalf("expected non-HTTPS redirect refusal, got %+v", rep.Checks)
		}
	})

	t.Run("download client does not reuse short probe timeout", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			time.Sleep(40 * time.Millisecond)
			_, _ = w.Write(good)
		}))
		defer srv.Close()
		shortClient := srv.Client()
		shortClient.Timeout = 10 * time.Millisecond
		rep := runWithServer(t, srv, shortClient)
		if rep.Missing != 0 {
			t.Fatalf("expected download to succeed with >=2m timeout instead of 10ms probe timeout, got %+v", rep.Checks)
		}
	})
}

func TestDoctorNoKeychainAndAndroidJourneyWithoutService(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, ".semar", "journeys"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfgYAML := `version: 1
environments:
  uat:
    kind: test
    hosts: ["api.uat.example.com"]
    methods: [GET]
    effects: {mode: test_data}
    services:
      - name: api
        baseUrl: https://api.uat.example.com
authProfiles:
  default:
    session: {header: Authorization, value: "Bearer {{secret.TOKEN}}"}
    secrets: {TOKEN: "env:API_TOKEN"}
`
	if err := os.WriteFile(filepath.Join(dir, ".semar", "semar.yaml"), []byte(cfgYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".semar", ".gitignore"), []byte("runs/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, ".semar", "screens"), 0o755); err != nil {
		t.Fatal(err)
	}
	screensYAML := `apiVersion: semar/v1
kind: Screens
app: shop
screens:
  SignIn:
    submit: { desc: Sign in }
    welcome: { id: welcome }
`
	if err := os.WriteFile(filepath.Join(dir, ".semar", "screens", "shop.yaml"), []byte(screensYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	journeyYAML := `apiVersion: semar/v1
kind: Journey
id: mobile-checkout
title: Checkout on mobile
owner: team-shop
criticality: standard
authProfile: default
legs:
  - id: place
    surface: api
    service: api
    steps:
      - id: create
        action: Create an order
        hint: { method: GET, path: /v1/orders }
        request: { method: GET, path: /v1/orders }
        captures: [{ name: id, jsonpath: "$.id" }]
        expect: [{ check: { status: 200 }, source: person }]
    outputs: [id]
  - id: tap_buy
    surface: android
    service: shop
    app: shop
    needs: [place]
    steps:
      - id: start
        action: Start the app
        mobile: { do: launch }
      - id: check
        action: Check greeting
        mobile: { do: tap, screen: SignIn, element: submit }
        expect: [{ check: { element: welcome, equals: "Hi" }, source: person }]
        captures: [{ name: greeting, element: welcome }]
    outputs: [greeting]
invariants:
  - equal: ["{{tap_buy.greeting}}", "{{tap_buy.greeting}}"]
`
	if err := os.WriteFile(filepath.Join(dir, ".semar", "journeys", "mobile-checkout.yaml"), []byte(journeyYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	if js, probs, err := journey.Load(dir); err != nil || len(probs) > 0 || len(js) != 1 {
		t.Fatalf("journey.Load: js=%d probs=%+v err=%v", len(js), probs, err)
	}

	store := keychain.Memory()
	if err := store.Set(secret.KeychainKey("API_TOKEN"), "kc-secret"); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	cfgYAML = strings.ReplaceAll(cfgYAML, "https://api.uat.example.com", srv.URL)
	cfgYAML = strings.ReplaceAll(cfgYAML, `"api.uat.example.com"`, `"`+srv.Listener.Addr().String()+`"`)
	if err := os.WriteFile(filepath.Join(dir, ".semar", "semar.yaml"), []byte(cfgYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	rep := doctor.Run(context.Background(), doctor.Options{
		Dir:  dir,
		Home: t.TempDir(),
		LookupEnv: func(k string) (string, bool) {
			if k == secret.NoKeychainEnv {
				return "1", true
			}
			return "", false
		},
		Keychain: store,
		HTTP:     srv.Client(),
	})

	secretMissing := false
	androidMissing := false
	for _, c := range rep.Checks {
		if c.Category == "secrets" && c.State == doctor.StateMissing && strings.Contains(c.Message, "API_TOKEN") {
			secretMissing = true
		}
		if c.Category == "android" && c.State == doctor.StateMissing && strings.Contains(c.Message, "no test environment configures an Android service") {
			androidMissing = true
		}
	}
	if !secretMissing {
		t.Errorf("expected API_TOKEN missing when SEMAR_NO_KEYCHAIN=1: %+v", rep.Checks)
	}
	if !androidMissing {
		t.Errorf("expected missing Android service check when Android journey exists: %+v", rep.Checks)
	}
}
