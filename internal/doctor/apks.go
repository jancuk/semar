package doctor

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jancuk/semar/internal/atomicfile"
	"github.com/jancuk/semar/internal/config"
	"github.com/jancuk/semar/internal/engine/mobile/android"
)

const apkDownloadTimeout = 2 * time.Minute

// DefaultAPKBaseURL is the pinned GitHub release URL for UiAutomator2 server v10.6.6.
const DefaultAPKBaseURL = "https://github.com/appium/appium-uiautomator2-server/releases/download/v10.6.6"

// APKSpec pins one UiAutomator2 server artifact's local filename, release filename, exact size, and SHA-256.
type APKSpec struct {
	LocalName   string
	ReleaseName string
	Size        int64
	SHA256      string
}

// ServerAPKs are the two pinned UiAutomator2 v10.6.6 APKs documented in docs/GUIDE.md.
var ServerAPKs = []APKSpec{
	{
		LocalName:   android.ServerAPKName,
		ReleaseName: "appium-uiautomator2-server-v10.6.6.apk",
		Size:        17968807,
		SHA256:      "8ff760a2a86b487f53090fbdcd5b0360e67d02bb811887d527a9557b0d59c80d",
	},
	{
		LocalName:   android.ServerTestAPKName,
		ReleaseName: "appium-uiautomator2-server-debug-androidTest.apk",
		Size:        197183,
		SHA256:      "e6f729287d72351388fd66597c35b69988b9091a7011954bf92a55d416cb1e1c",
	},
}

// DownloadServerAPKs ensures the two pinned UiAutomator2 v10.6.6 APKs exist in filepath.Join(home, "android")
// with exact size and SHA-256 verification. Existing valid files are skipped.
// Returns the local filenames that were downloaded (empty if both were already valid).
func DownloadServerAPKs(ctx context.Context, home string, client *http.Client, baseURL string) ([]string, error) {
	return downloadServerAPKs(ctx, home, client, baseURL, ServerAPKs)
}

func downloadServerAPKs(ctx context.Context, home string, client *http.Client, baseURL string, specs []APKSpec) ([]string, error) {
	if baseURL == "" {
		baseURL = DefaultAPKBaseURL
	}
	u, err := url.Parse(baseURL)
	if err != nil || u.Hostname() == "" {
		return nil, fmt.Errorf("invalid APK base URL %q", baseURL)
	}
	allowLoopbackHTTP := u.Scheme == "http" && config.IsLoopbackHost(u.Hostname())
	if u.Scheme != "https" && !allowLoopbackHTTP {
		return nil, fmt.Errorf("refusing non-HTTPS APK download URL %q", baseURL)
	}
	if home == "" {
		return nil, errors.New("semar home directory is empty")
	}
	if err := os.MkdirAll(home, 0o700); err != nil {
		return nil, fmt.Errorf("create semar home: %w", err)
	}
	root, err := os.OpenRoot(home)
	if err != nil {
		return nil, fmt.Errorf("open semar home: %w", err)
	}
	defer root.Close()

	var dlClient http.Client
	if client != nil {
		dlClient = *client
	}
	if dlClient.Timeout == 0 || dlClient.Timeout < apkDownloadTimeout {
		dlClient.Timeout = apkDownloadTimeout
	}
	dlClient.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		if req.URL.Scheme == "https" {
			return nil
		}
		if req.URL.Scheme == "http" && allowLoopbackHTTP && config.IsLoopbackHost(req.URL.Hostname()) {
			return nil
		}
		return fmt.Errorf("refusing redirect to non-HTTPS URL %q", req.URL.String())
	}

	var downloaded []string
	base := strings.TrimRight(baseURL, "/")
	for _, spec := range specs {
		rel := filepath.ToSlash(filepath.Join("android", spec.LocalName))
		if ok, _ := verifyAPKInRoot(root, rel, spec); ok {
			continue
		}
		target := base + "/" + spec.ReleaseName
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		if err != nil {
			return downloaded, fmt.Errorf("download %s: %w", spec.LocalName, err)
		}
		resp, err := dlClient.Do(req)
		if err != nil {
			return downloaded, fmt.Errorf("download %s: %w", spec.LocalName, err)
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			return downloaded, fmt.Errorf("download %s: HTTP %d", spec.LocalName, resp.StatusCode)
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, spec.Size+1))
		resp.Body.Close()
		if err != nil {
			return downloaded, fmt.Errorf("read %s: %w", spec.LocalName, err)
		}
		if int64(len(data)) != spec.Size {
			return downloaded, fmt.Errorf("download %s: expected %d bytes, got %d", spec.LocalName, spec.Size, len(data))
		}
		sum := sha256.Sum256(data)
		gotHash := hex.EncodeToString(sum[:])
		if gotHash != spec.SHA256 {
			return downloaded, fmt.Errorf("download %s: sha256 mismatch (got %s, want %s)", spec.LocalName, gotHash, spec.SHA256)
		}
		if _, err := atomicfile.MkdirIn(root, "android"); err != nil {
			return downloaded, fmt.Errorf("create android directory: %w", err)
		}
		if err := atomicfile.WriteIn(root, rel, data, 0o644); err != nil {
			return downloaded, fmt.Errorf("write %s: %w", spec.LocalName, err)
		}
		downloaded = append(downloaded, spec.LocalName)
	}
	return downloaded, nil
}

// VerifyServerAPKs checks whether both pinned UiAutomator2 v10.6.6 APKs exist in home/android
// with matching size and SHA-256.
func VerifyServerAPKs(home string) (ok bool, detail string) {
	return verifyServerAPKs(home, ServerAPKs)
}

func verifyServerAPKs(home string, specs []APKSpec) (ok bool, detail string) {
	if home == "" {
		return false, "semar home directory is unknown"
	}
	root, err := os.OpenRoot(home)
	if err != nil {
		return false, "android server APKs directory does not exist"
	}
	defer root.Close()
	for _, spec := range specs {
		rel := filepath.ToSlash(filepath.Join("android", spec.LocalName))
		if valid, reason := verifyAPKInRoot(root, rel, spec); !valid {
			return false, fmt.Sprintf("%s: %s", spec.LocalName, reason)
		}
	}
	return true, ""
}

func verifyAPKInRoot(root *os.Root, rel string, spec APKSpec) (bool, string) {
	f, err := root.Open(rel)
	if err != nil {
		return false, "missing"
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return false, "not a regular file"
	}
	if info.Size() != spec.Size {
		return false, fmt.Sprintf("size mismatch (got %d, want %d)", info.Size(), spec.Size)
	}
	h := sha256.New()
	if _, err := io.Copy(h, io.LimitReader(f, spec.Size+1)); err != nil {
		return false, "could not read file"
	}
	got := hex.EncodeToString(h.Sum(nil))
	if got != spec.SHA256 {
		return false, "sha256 mismatch"
	}
	return true, ""
}
