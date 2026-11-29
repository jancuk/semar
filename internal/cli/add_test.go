package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jancuk/semar/internal/config"
	"github.com/jancuk/semar/internal/keychain"
)

func TestAddServiceEnvAccountHost(t *testing.T) {
	dir := t.TempDir()
	o := options{
		Home:      t.TempDir(),
		Keychain:  keychain.Memory(),
		LookupEnv: func(string) (string, bool) { return "", false },
	}

	exec := func(args ...string) (int, string, string) {
		var out, errw bytes.Buffer
		code := run(context.Background(), append(args, "--dir", dir), &out, &errw, o)
		return code, out.String(), errw.String()
	}

	if code, _, errw := exec("add", "service", "orders", "--base-url", "https://orders.uat.example.com"); code != ExitOK {
		t.Fatalf("add service: exit=%d stderr=%q", code, errw)
	}
	if code, _, errw := exec("add", "service", "mobile", "--android-package", "com.example.shop", "--android-reset", "clear"); code != ExitOK {
		t.Fatalf("add android service: exit=%d stderr=%q", code, errw)
	}
	if code, _, errw := exec("add", "env", "prod", "--kind", "production", "--host", "orders.example.com"); code != ExitOK {
		t.Fatalf("add env prod: exit=%d stderr=%q", code, errw)
	}
	if code, _, errw := exec("add", "account", "support", "--token-env", "SUPPORT_TOKEN", "--describe", "Support agent"); code != ExitOK {
		t.Fatalf("add account: exit=%d stderr=%q", code, errw)
	}
	if code, _, errw := exec("add", "host", "cdn.uat.example.com", "--env", "uat"); code != ExitOK {
		t.Fatalf("add host: exit=%d stderr=%q", code, errw)
	}

	cfg, err := config.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Environments["uat"].Services) != 2 {
		t.Fatalf("uat services = %+v", cfg.Environments["uat"].Services)
	}
	if cfg.Environments["prod"].Effects.Mode != "read_only" {
		t.Fatalf("prod effects = %+v", cfg.Environments["prod"].Effects)
	}
	if cfg.AuthProfiles["support"].Secrets["TOKEN"] != "env:SUPPORT_TOKEN" {
		t.Fatalf("support profile = %+v", cfg.AuthProfiles["support"])
	}
	if !strings.Contains(strings.Join(cfg.Environments["uat"].Hosts, ","), "cdn.uat.example.com") {
		t.Fatalf("uat hosts = %v", cfg.Environments["uat"].Hosts)
	}
}

func TestInitAndroidOnlyAndAutoDetect(t *testing.T) {
	t.Run("android-only without base-url", func(t *testing.T) {
		dir := t.TempDir()
		var out, errw bytes.Buffer
		o := options{
			Home:      t.TempDir(),
			Keychain:  keychain.Memory(),
			Terminal:  func() bool { return false },
			LookupEnv: func(string) (string, bool) { return "", false },
		}
		code := run(context.Background(), []string{"init", "--android-package", "com.example.shop", "--android-reset", "clear", "--dir", dir}, &out, &errw, o)
		if code != ExitOK {
			t.Fatalf("init --android-package: exit=%d stderr=%q", code, errw.String())
		}
		cfg, err := config.Load(dir)
		if err != nil {
			t.Fatal(err)
		}
		svc := cfg.Environments["uat"].Services[0]
		if svc.BaseURL != "" || svc.Android == nil || svc.Android.AppPackage != "com.example.shop" || svc.Android.Reset != "clear" {
			t.Fatalf("service = %+v", svc)
		}
	})

	t.Run("auto detects multi-surface repo", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/app\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(dir, "web"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "web", "package.json"), []byte(`{"dependencies":{"next":"15.0.0"}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(dir, "android", "app"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "android", "app", "build.gradle.kts"), []byte(`applicationId = "com.example.multi"`), 0o644); err != nil {
			t.Fatal(err)
		}

		var out, errw bytes.Buffer
		o := options{
			Home:      t.TempDir(),
			Keychain:  keychain.Memory(),
			Terminal:  func() bool { return false },
			LookupEnv: func(string) (string, bool) { return "", false },
		}
		code := run(context.Background(), []string{"init", "--auto", "--dir", dir}, &out, &errw, o)
		if code != ExitOK {
			t.Fatalf("init --auto: exit=%d stderr=%q", code, errw.String())
		}
		cfg, err := config.Load(dir)
		if err != nil {
			t.Fatal(err)
		}
		if len(cfg.Environments["uat"].Services) != 3 {
			t.Fatalf("expected 3 services (api, web, mobile), got %+v", cfg.Environments["uat"].Services)
		}
	})

	t.Run("auto detects empty repo error", func(t *testing.T) {
		dir := t.TempDir()
		var out, errw bytes.Buffer
		o := options{
			Home:      t.TempDir(),
			Keychain:  keychain.Memory(),
			Terminal:  func() bool { return false },
			LookupEnv: func(string) (string, bool) { return "", false },
		}
		code := run(context.Background(), []string{"init", "--auto", "--dir", dir}, &out, &errw, o)
		if code != ExitError || !strings.Contains(errw.String(), "--auto") {
			t.Fatalf("expected error on empty repo, got exit=%d stderr=%q", code, errw.String())
		}
	})

	t.Run("auto rejects raw secrets and incompatible flags", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/app\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		o := options{
			Home:      t.TempDir(),
			Keychain:  keychain.Memory(),
			Terminal:  func() bool { return false },
			LookupEnv: func(string) (string, bool) { return "", false },
		}
		for _, args := range [][]string{
			{"init", "--auto", "--token-env", "sk-live-raw-secret", "--dir", dir},
			{"init", "--auto", "--auth-value", "Bearer raw-secret-no-placeholder", "--dir", dir},
			{"init", "--auto", "--kind", "production", "--dir", dir},
			{"init", "--auto", "--base-url", "https://api.example.com", "--dir", dir},
			{"init", "--auto", "--android-package", "com.example.shop", "--dir", dir},
			{"init", "--auto", "--account", "bob=BOB_TOKEN", "--dir", dir},
		} {
			var out, errw bytes.Buffer
			if code := run(context.Background(), args, &out, &errw, o); code != ExitError {
				t.Errorf("args %v: got exit=%d, want ExitError (stderr=%q)", args, code, errw.String())
			}
			if strings.Contains(errw.String(), "sk-live-raw-secret") {
				t.Errorf("args %v: stderr echoed raw secret: %q", args, errw.String())
			}
		}
	})

	t.Run("init diffs android-package and web-start on existing config", func(t *testing.T) {
		dir := t.TempDir()
		o := options{
			Home:      t.TempDir(),
			Keychain:  keychain.Memory(),
			Terminal:  func() bool { return false },
			LookupEnv: func(string) (string, bool) { return "", false },
		}
		var out, errw bytes.Buffer
		if code := run(context.Background(), []string{"init", "--base-url", "https://app.uat.example.com", "--web-start", "/app", "--android-package", "com.example.one", "--dir", dir}, &out, &errw, o); code != ExitOK {
			t.Fatalf("first init: exit=%d stderr=%q", code, errw.String())
		}
		// Re-running with different --android-package must report a diff.
		out.Reset()
		errw.Reset()
		if code := run(context.Background(), []string{"init", "--base-url", "https://app.uat.example.com", "--android-package", "com.example.two", "--dir", dir}, &out, &errw, o); code != ExitError || !strings.Contains(errw.String(), "--android-package") {
			t.Fatalf("expected --android-package diff, got exit=%d stderr=%q", code, errw.String())
		}
		// Re-running with different --web-start must report a diff.
		out.Reset()
		errw.Reset()
		if code := run(context.Background(), []string{"init", "--base-url", "https://app.uat.example.com", "--web-start", "/other", "--dir", dir}, &out, &errw, o); code != ExitError || !strings.Contains(errw.String(), "--web-start") {
			t.Fatalf("expected --web-start diff, got exit=%d stderr=%q", code, errw.String())
		}
	})

	t.Run("askInit aborts on EOF and handles standalone android output cleanly", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(dir, "app"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "app", "build.gradle.kts"), []byte(`applicationId = "com.example.shop"`), 0o644); err != nil {
			t.Fatal(err)
		}
		// EOF (empty reader) must abort instead of accepting Android.
		var out bytes.Buffer
		var f initFlags
		a := newAsker(context.Background(), strings.NewReader(""), &out)
		if err := askInit(a, dir, &f, map[string]bool{}, func(string) bool { return false }); err == nil {
			t.Fatalf("expected EOF to abort askInit, got f=%+v", f)
		}
		if !strings.Contains(out.String(), "Enter for Android") {
			t.Errorf("expected prompt to mention Enter for Android, got %q", out.String())
		}

		// Pressing Enter ("\n") accepts detected Android and prints Android next step (not web page / login).
		out.Reset()
		f = initFlags{}
		a = newAsker(context.Background(), strings.NewReader("\n"), &out)
		if err := askInit(a, dir, &f, map[string]bool{}, func(string) bool { return false }); err != nil {
			t.Fatalf("askInit Enter: %v", err)
		}
		if f.androidPackage != "com.example.shop" {
			t.Fatalf("androidPackage = %q", f.androidPackage)
		}
		var done bytes.Buffer
		printAskedDone(&done, f, func(string) (string, bool) { return "", false })
		if strings.Contains(done.String(), "web page") || strings.Contains(done.String(), "semar login") || !strings.Contains(done.String(), "semar doctor --fix") {
			t.Fatalf("unexpected printAskedDone output for standalone Android: %q", done.String())
		}
	})
}
