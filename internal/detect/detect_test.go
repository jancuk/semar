package detect_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jancuk/semar/internal/detect"
	"github.com/jancuk/semar/internal/engine/mobile/android"
)

func writeFile(t *testing.T, dir, rel, content string) {
	t.Helper()
	full := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func baseOpts() detect.Options {
	return detect.Options{
		LookupEnv:  func(string) (string, bool) { return "", false },
		FindChrome: func(string) (string, error) { return "/usr/bin/chrome", nil },
		FindADB:    func(func(string) (string, bool), string) (string, error) { return "", errors.New("no adb") },
	}
}

func TestDetectBackendOpenAPIAndGo(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "go.mod", "module example.com/orders\n\ngo 1.26\n")
	writeFile(t, dir, "docs/openapi.yaml", "openapi: 3.1.0\nservers:\n  - url: https://api.uat.example.com\npaths: {}\n")

	res, err := detect.Detect(context.Background(), dir, baseOpts())
	if err != nil {
		t.Fatal(err)
	}
	if res.Backend == nil {
		t.Fatal("expected Backend finding")
	}
	if res.Backend.Framework != "go" {
		t.Errorf("framework = %q, want go", res.Backend.Framework)
	}
	if res.Backend.SuggestedURL != "https://api.uat.example.com" {
		t.Errorf("suggestedURL = %q", res.Backend.SuggestedURL)
	}
	if len(res.Backend.OpenAPIPaths) != 1 || res.Backend.OpenAPIPaths[0] != "docs/openapi.yaml" {
		t.Errorf("openApiPaths = %v", res.Backend.OpenAPIPaths)
	}
	if res.Web != nil || res.Mobile != nil {
		t.Errorf("unexpected web/mobile findings: %+v", res)
	}
}

func TestDetectWebAndMobileMultiSurface(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "web/package.json", `{"dependencies":{"next":"15.0.0","react":"19.0.0"}}`)
	writeFile(t, dir, "android/app/build.gradle.kts", "android {\n  defaultConfig {\n    applicationId = \"com.example.shop\"\n  }\n}\n")
	writeFile(t, dir, "android/app/build/outputs/apk/debug/app-debug.apk", "fake-apk")

	opts := baseOpts()
	opts.FindADB = func(func(string) (string, bool), string) (string, error) { return "/sdk/adb", nil }
	opts.ADBDevices = func(context.Context, string) ([]android.Device, error) {
		return []android.Device{{Serial: "emulator-5554", State: "device"}}, nil
	}

	res, err := detect.Detect(context.Background(), dir, opts)
	if err != nil {
		t.Fatal(err)
	}
	if res.Web == nil || res.Web.Framework != "nextjs" || res.Web.SuggestedURL != "http://localhost:3000" || res.Web.ChromePath != "/usr/bin/chrome" {
		t.Fatalf("web = %+v", res.Web)
	}
	if res.Mobile == nil || res.Mobile.AppPackage != "com.example.shop" {
		t.Fatalf("mobile = %+v", res.Mobile)
	}
	if len(res.Mobile.DebugAPKs) != 1 || res.Mobile.DebugAPKs[0] != "android/app/build/outputs/apk/debug/app-debug.apk" {
		t.Errorf("debugApks = %v", res.Mobile.DebugAPKs)
	}
	if len(res.Mobile.Devices) != 1 || res.Mobile.Devices[0] != "emulator-5554" {
		t.Errorf("devices = %v", res.Mobile.Devices)
	}
}

func TestDetectExpoAndFlutter(t *testing.T) {
	t.Run("expo", func(t *testing.T) {
		dir := t.TempDir()
		writeFile(t, dir, "package.json", `{"dependencies":{"expo":"52.0.0"}}`)
		writeFile(t, dir, "app.json", `{"expo":{"android":{"package":"com.acme.expoapp"}}}`)
		res, err := detect.Detect(context.Background(), dir, baseOpts())
		if err != nil {
			t.Fatal(err)
		}
		if res.Mobile == nil || res.Mobile.Framework != "expo" || res.Mobile.AppPackage != "com.acme.expoapp" {
			t.Fatalf("mobile = %+v", res.Mobile)
		}
	})
	t.Run("flutter", func(t *testing.T) {
		dir := t.TempDir()
		writeFile(t, dir, "pubspec.yaml", "name: shop\nflutter:\n  uses-material-design: true\n")
		writeFile(t, dir, "android/app/src/main/AndroidManifest.xml", `<manifest package="com.acme.fluttershop"></manifest>`)
		res, err := detect.Detect(context.Background(), dir, baseOpts())
		if err != nil {
			t.Fatal(err)
		}
		if res.Mobile == nil || res.Mobile.Framework != "flutter" || res.Mobile.AppPackage != "com.acme.fluttershop" {
			t.Fatalf("mobile = %+v", res.Mobile)
		}
	})
}

func TestDetectSkipsSymlinksAndExcludedDirs(t *testing.T) {
	dir := t.TempDir()
	outside := t.TempDir()
	writeFile(t, outside, "go.mod", "module secret\n")
	if err := os.Symlink(filepath.Join(outside, "go.mod"), filepath.Join(dir, "go.mod")); err != nil {
		t.Skip("symlinks not supported:", err)
	}
	writeFile(t, dir, "node_modules/foo/package.json", `{"dependencies":{"next":"15.0.0"}}`)

	res, err := detect.Detect(context.Background(), dir, baseOpts())
	if err != nil {
		t.Fatal(err)
	}
	if !res.Empty() {
		t.Fatalf("expected empty result for symlink and node_modules, got %+v", res)
	}
}

func TestDetectReactNativeNotWebAndGradleKotlinComments(t *testing.T) {
	t.Run("react-native with react is not web", func(t *testing.T) {
		dir := t.TempDir()
		writeFile(t, dir, "package.json", `{"dependencies":{"react":"18.3.0","react-native":"0.75.0"}}`)
		res, err := detect.Detect(context.Background(), dir, baseOpts())
		if err != nil {
			t.Fatal(err)
		}
		if res.Web != nil {
			t.Fatalf("expected nil Web for react-native app, got %+v", res.Web)
		}
		if res.Mobile == nil || res.Mobile.Framework != "react-native" {
			t.Fatalf("mobile = %+v", res.Mobile)
		}
	})

	t.Run("expo with react is not web", func(t *testing.T) {
		dir := t.TempDir()
		writeFile(t, dir, "package.json", `{"dependencies":{"react":"18.3.0","expo":"52.0.0"}}`)
		res, err := detect.Detect(context.Background(), dir, baseOpts())
		if err != nil {
			t.Fatal(err)
		}
		if res.Web != nil {
			t.Fatalf("expected nil Web for expo app, got %+v", res.Web)
		}
	})

	t.Run("kotlin applicationId call and commented gradle line", func(t *testing.T) {
		dir := t.TempDir()
		gradle := `
android {
  defaultConfig {
    // applicationId = "com.commented.ignored"
    applicationId("com.example.kotlinapp")
  }
}
`
		writeFile(t, dir, "app/build.gradle.kts", gradle)
		res, err := detect.Detect(context.Background(), dir, baseOpts())
		if err != nil {
			t.Fatal(err)
		}
		if res.Mobile == nil || res.Mobile.AppPackage != "com.example.kotlinapp" {
			t.Fatalf("mobile = %+v", res.Mobile)
		}
	})
}

func TestDetectBoundsIntraRepoSymlinkAndCancellation(t *testing.T) {
	t.Run("depth > 3 ignored", func(t *testing.T) {
		dir := t.TempDir()
		writeFile(t, dir, "a/b/c/d/go.mod", "module too.deep\n")
		res, err := detect.Detect(context.Background(), dir, baseOpts())
		if err != nil {
			t.Fatal(err)
		}
		if !res.Empty() {
			t.Fatalf("expected empty result for depth > 3, got %+v", res)
		}
	})

	t.Run("file > 256KiB truncated safely", func(t *testing.T) {
		dir := t.TempDir()
		big := `{"dependencies":{"next":"15.0.0"}, "pad":"` + strings.Repeat("a", 300<<10) + `"}`
		writeFile(t, dir, "package.json", big)
		res, err := detect.Detect(context.Background(), dir, baseOpts())
		if err != nil {
			t.Fatal(err)
		}
		// Truncated JSON is invalid so it should not crash or panic.
		if res.Web != nil {
			t.Fatalf("expected nil Web for truncated invalid JSON, got %+v", res.Web)
		}
	})

	t.Run("intra-repo symlink refused", func(t *testing.T) {
		dir := t.TempDir()
		writeFile(t, dir, "real.txt", `<manifest package="com.example.linked"></manifest>`)
		if err := os.MkdirAll(filepath.Join(dir, "app/src/main"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(dir, "real.txt"), filepath.Join(dir, "app/src/main/AndroidManifest.xml")); err != nil {
			t.Skip("symlinks not supported:", err)
		}
		res, err := detect.Detect(context.Background(), dir, baseOpts())
		if err != nil {
			t.Fatal(err)
		}
		if res.Mobile != nil {
			t.Fatalf("expected intra-repo symlink to be ignored, got %+v", res.Mobile)
		}
	})

	t.Run("cancelled context returns ctx.Err", func(t *testing.T) {
		dir := t.TempDir()
		writeFile(t, dir, "go.mod", "module example.com/app\n")
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := detect.Detect(ctx, dir, baseOpts())
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
	})

	t.Run("openapi server URL with query or fragment ignored", func(t *testing.T) {
		dir := t.TempDir()
		writeFile(t, dir, "openapi.yaml", "openapi: 3.1.0\nservers:\n  - url: https://api.example.com?foo=bar\n  - url: https://api.example.com#frag\npaths: {}\n")
		res, err := detect.Detect(context.Background(), dir, baseOpts())
		if err != nil {
			t.Fatal(err)
		}
		if res.Backend == nil || res.Backend.SuggestedURL != "" {
			t.Fatalf("expected empty SuggestedURL for query/fragment servers, got %+v", res.Backend)
		}
	})
}
