package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jancuk/semar/internal/keychain"
	"github.com/jancuk/semar/internal/secret"
)

func TestAuthSetListRmWithMemoryKeychain(t *testing.T) {
	home := t.TempDir()
	repo := t.TempDir()
	store := keychain.Memory()
	envVars := map[string]string{}
	baseOpts := func(stdin string, tty bool) options {
		return options{
			Home:      home,
			Keychain:  store,
			Clock:     func() time.Time { return time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC) },
			Stdin:     strings.NewReader(stdin),
			Terminal:  func() bool { return tty },
			LookupEnv: func(k string) (string, bool) { v, ok := envVars[k]; return v, ok },
		}
	}

	// Non-terminal without --from-stdin fails.
	var out, errw bytes.Buffer
	if code := run(context.Background(), []string{"auth", "set", "API_TOKEN"}, &out, &errw, baseOpts("s3cr3t\n", false)); code != ExitError {
		t.Fatalf("non-tty without --from-stdin: exit=%d, stderr=%q", code, errw.String())
	}

	// --from-stdin stores secret in keychain and records name (not value) in auth-index.json.
	out.Reset()
	errw.Reset()
	if code := run(context.Background(), []string{"auth", "set", "API_TOKEN", "--from-stdin"}, &out, &errw, baseOpts("s3cr3t-value\n", false)); code != ExitOK {
		t.Fatalf("auth set --from-stdin: exit=%d, stderr=%q", code, errw.String())
	}
	if strings.Contains(out.String(), "s3cr3t-value") {
		t.Fatalf("stdout leaked secret value: %q", out.String())
	}
	got, err := store.Get(secret.KeychainKey("API_TOKEN"))
	if err != nil || got != "s3cr3t-value" {
		t.Fatalf("store.Get = %q, %v", got, err)
	}
	idxBytes, err := os.ReadFile(filepath.Join(home, "auth-index.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(idxBytes), "s3cr3t-value") || !strings.Contains(string(idxBytes), "API_TOKEN") {
		t.Fatalf("auth-index.json unexpected: %s", idxBytes)
	}

	// auth list shows keychain status without printing the secret.
	out.Reset()
	errw.Reset()
	if code := run(context.Background(), []string{"auth", "list", "--dir", repo}, &out, &errw, baseOpts("", false)); code != ExitOK {
		t.Fatalf("auth list: exit=%d, stderr=%q", code, errw.String())
	}
	if !strings.Contains(out.String(), "API_TOKEN") || !strings.Contains(out.String(), "keychain") || strings.Contains(out.String(), "s3cr3t-value") {
		t.Fatalf("auth list output = %q", out.String())
	}

	// auth rm removes entry from keychain and index.
	out.Reset()
	errw.Reset()
	if code := run(context.Background(), []string{"auth", "rm", "API_TOKEN"}, &out, &errw, baseOpts("", false)); code != ExitOK {
		t.Fatalf("auth rm: exit=%d, stderr=%q", code, errw.String())
	}
	if _, err := store.Get(secret.KeychainKey("API_TOKEN")); err == nil {
		t.Fatal("expected API_TOKEN deleted from keychain")
	}
	idxBytes, err = os.ReadFile(filepath.Join(home, "auth-index.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(idxBytes), "API_TOKEN") {
		t.Fatalf("API_TOKEN still in auth-index.json: %s", idxBytes)
	}
}

type spyKeychain struct {
	keychain.Store
	getCalls int
}

func (s *spyKeychain) Get(name string) (string, error) {
	s.getCalls++
	return s.Store.Get(name)
}

func TestAuthListRespectsNoKeychainAndGuards(t *testing.T) {
	home := t.TempDir()
	repo := t.TempDir()
	spy := &spyKeychain{Store: keychain.Memory()}
	envVars := map[string]string{}
	makeOpts := func(stdin string, tty bool) options {
		return options{
			Home:      home,
			Keychain:  spy,
			Clock:     func() time.Time { return time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC) },
			Stdin:     strings.NewReader(stdin),
			Terminal:  func() bool { return tty },
			LookupEnv: func(k string) (string, bool) { v, ok := envVars[k]; return v, ok },
		}
	}

	var out, errw bytes.Buffer
	if code := run(context.Background(), []string{"auth", "set", "API_TOKEN", "--from-stdin"}, &out, &errw, makeOpts("secret-1\n", false)); code != ExitOK {
		t.Fatalf("auth set: exit=%d stderr=%q", code, errw.String())
	}

	// With SEMAR_NO_KEYCHAIN=1, auth list must NEVER call Keychain.Get.
	envVars[secret.NoKeychainEnv] = "1"
	spy.getCalls = 0
	out.Reset()
	errw.Reset()
	if code := run(context.Background(), []string{"auth", "list", "--dir", repo}, &out, &errw, makeOpts("", false)); code != ExitOK {
		t.Fatalf("auth list with SEMAR_NO_KEYCHAIN=1: exit=%d stderr=%q", code, errw.String())
	}
	if spy.getCalls != 0 {
		t.Fatalf("Keychain.Get called %d times with SEMAR_NO_KEYCHAIN=1", spy.getCalls)
	}
	if !strings.Contains(out.String(), "keychain (disabled by SEMAR_NO_KEYCHAIN)") {
		t.Fatalf("unexpected auth list output: %q", out.String())
	}

	// >64 KiB stdin rejected for both --from-stdin and interactive read.
	huge := strings.Repeat("a", maxSecretBytes+5) + "\n"
	out.Reset()
	errw.Reset()
	if code := run(context.Background(), []string{"auth", "set", "BIG_SECRET", "--from-stdin"}, &out, &errw, makeOpts(huge, false)); code != ExitError {
		t.Fatalf("expected ExitError for >64KiB --from-stdin, got %d", code)
	}
	out.Reset()
	errw.Reset()
	if code := run(context.Background(), []string{"auth", "set", "BIG_SECRET"}, &out, &errw, makeOpts(huge, true)); code != ExitError {
		t.Fatalf("expected ExitError for >64KiB interactive stdin, got %d", code)
	}

	// Invalid env-name error must NOT echo the raw input.
	rawSecret := "sk-live-secret-token-12345"
	out.Reset()
	errw.Reset()
	if code := run(context.Background(), []string{"auth", "set", rawSecret, "--from-stdin"}, &out, &errw, makeOpts("x\n", false)); code != ExitError {
		t.Fatalf("expected ExitError for invalid env name, got %d", code)
	}
	if strings.Contains(errw.String(), rawSecret) {
		t.Fatalf("stderr echoed raw secret input: %q", errw.String())
	}

	// Corrupt auth-index.json is not silently clobbered.
	if err := os.WriteFile(filepath.Join(home, authIndexFile), []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errw.Reset()
	if code := run(context.Background(), []string{"auth", "set", "ANOTHER_TOKEN", "--from-stdin"}, &out, &errw, makeOpts("val\n", false)); code != ExitError {
		t.Fatalf("expected ExitError on corrupt auth-index.json, got %d", code)
	}
	rawIdx, _ := os.ReadFile(filepath.Join(home, authIndexFile))
	if string(rawIdx) != "{corrupt" {
		t.Fatalf("corrupt auth-index.json was clobbered: %q", string(rawIdx))
	}
}
