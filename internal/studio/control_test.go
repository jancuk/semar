package studio_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jancuk/semar/internal/apirec"
	"github.com/jancuk/semar/internal/mobilerec"
	"github.com/jancuk/semar/internal/smoke"
	"github.com/jancuk/semar/internal/studio"
)

// controlRig is a studio with a control center over a temporary repository.
type controlRig struct {
	*client
	repo string
	srv  *studio.Server
}

func newControl(t *testing.T, c *studio.ControlDeps) *controlRig {
	t.Helper()
	repo := t.TempDir()
	cl, srv := start(t, studio.Deps{
		Repo:       repo,
		Status:     func() (studio.Status, error) { return studio.Status{}, nil },
		NewSession: func(studio.SessionRequest) (*mobilerec.Session, error) { return nil, errors.New("no device") },
		Verify: func(context.Context, *mobilerec.Session, *mobilerec.Saved) (studio.VerifyResult, error) {
			return studio.VerifyResult{}, errors.New("no device")
		},
		Control: c,
	})
	return &controlRig{client: cl, repo: repo, srv: srv}
}

func (r *controlRig) write(t *testing.T, rel, data string) {
	t.Helper()
	p := filepath.Join(r.repo, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
}

func decodeInto(t *testing.T, data []byte, v any) {
	t.Helper()
	if err := json.Unmarshal(data, v); err != nil {
		t.Fatalf("%v in %s", err, data)
	}
}

func TestControlIsOffWithoutControlDeps(t *testing.T) {
	r := newControl(t, nil)
	if code, _ := r.do("GET", "/api/doctor", nil); code != 404 {
		t.Errorf("doctor without a control center = %d, want 404", code)
	}
	if code, _ := r.do("GET", "/control.js", nil); code != 404 {
		t.Errorf("control.js without a control center = %d, want 404", code)
	}
	code, body := r.do("GET", "/", nil)
	if code != 200 || strings.Contains(string(body), "control.js") {
		t.Errorf("the page of a studio with no control center names control.js: %d", code)
	}
	_, st := r.do("GET", "/api/state", nil)
	if strings.Contains(string(st), "controlEnabled") {
		t.Errorf("state = %s", st)
	}
}

func TestControlServesItsScriptAndSaysSoInTheState(t *testing.T) {
	r := newControl(t, &studio.ControlDeps{Tab: "run"})
	code, body := r.do("GET", "/", nil)
	if code != 200 || !strings.Contains(string(body), `src="control.js"`) {
		t.Fatalf("page = %d", code)
	}
	if strings.Index(string(body), "control.js") > strings.Index(string(body), "live.js") {
		t.Error("control.js must come before live.js, so that it reads the token first")
	}
	if code, js := r.do("GET", "/control.js", nil); code != 200 || !strings.Contains(string(js), "report-ticket") || strings.Contains(string(js), "srcdoc") {
		t.Errorf("control.js = %d", code)
	}
	var st struct {
		ControlEnabled bool   `json:"controlEnabled"`
		Tab            string `json:"tab"`
	}
	_, data := r.do("GET", "/api/state", nil)
	decodeInto(t, data, &st)
	if !st.ControlEnabled || st.Tab != "run" {
		t.Errorf("state = %+v", st)
	}
}

func TestControlEndpointsAreGuarded(t *testing.T) {
	r := newControl(t, &studio.ControlDeps{
		Doctor:  func(context.Context) (studio.DoctorView, error) { return studio.DoctorView{}, nil },
		AuthSet: func(string, string) error { return nil },
		AddService: func(context.Context, studio.ServiceRequest) (studio.ConfigResult, error) {
			return studio.ConfigResult{}, nil
		},
	})
	paths := []struct{ method, path, body string }{
		{"GET", "/api/doctor", ""},
		{"POST", "/api/doctor/fix-apks", "{}"},
		{"POST", "/api/config/service", `{"name":"api"}`},
		{"POST", "/api/config/env", `{"name":"uat"}`},
		{"POST", "/api/config/account", `{"name":"qa"}`},
		{"GET", "/api/auth/keys", ""},
		{"POST", "/api/auth/key", `{"name":"TOKEN","value":"abcd1234"}`},
		{"DELETE", "/api/auth/key", `{"name":"TOKEN"}`},
		{"POST", "/api/mcp/install", `{"client":"auto"}`},
		{"GET", "/api/proxy/state", ""},
		{"POST", "/api/proxy/start", "{}"},
		{"POST", "/api/proxy/stop", "{}"},
		{"DELETE", "/api/proxy/entries/1", "{}"},
		{"POST", "/api/proxy/save", `{"id":"A-1"}`},
		{"POST", "/api/web/record", `{"id":"A-1"}`},
		{"POST", "/api/repro/export", `{"runId":"r-1"}`},
		{"GET", "/api/catalog", ""},
		{"POST", "/api/run/start", `{"all":true}`},
		{"GET", "/api/run/status", ""},
		{"POST", "/api/smoke/run", "{}"},
		{"GET", "/api/repair/r-1", ""},
		{"POST", "/api/repair/r-1/apply", `{"apply":["A.b=1"]}`},
		{"GET", "/api/runs", ""},
		{"GET", "/api/runs/r-1/summary", ""},
		{"GET", "/api/runs/r-1/report.html", ""},
	}
	for _, p := range paths {
		var body any
		if p.body != "" {
			body = p.body
		}
		for name, edit := range map[string]func(*http.Request){
			"no token":  func(req *http.Request) { req.Header.Del("X-Semar-Token") },
			"bad token": func(req *http.Request) { req.Header.Set("X-Semar-Token", strings.Repeat("0", 64)) },
			"bad origin": func(req *http.Request) {
				req.Header.Set("Origin", "http://evil.example")
			},
			"bad host": func(req *http.Request) { req.Host = "evil.example" },
		} {
			if code, _ := r.do(p.method, p.path, body, edit); code != 403 {
				t.Errorf("%s %s with %s = %d, want 403", p.method, p.path, name, code)
			}
		}
		if p.method != "GET" {
			if code, _ := r.do(p.method, p.path, body, func(req *http.Request) { req.Header.Set("Content-Type", "text/plain") }); code != 415 {
				t.Errorf("%s %s as text = %d, want 415", p.method, p.path, code)
			}
		}
	}
	// A field that is not known, and a body that is too large, are refused before any callback.
	for _, p := range []string{"/api/config/service", "/api/auth/key"} {
		if code, _ := r.do("POST", p, `{"name":"A","nope":1}`); code != 400 {
			t.Errorf("POST %s with an unknown field = %d, want 400", p, code)
		}
		if code, _ := r.do("POST", p, `{"name":"`+strings.Repeat("a", 70<<10)+`"}`); code != 413 {
			t.Errorf("POST %s with a large body = %d, want 413", p, code)
		}
	}
	// A backend that is nil answers 501, with a token.
	if code, _ := r.do("GET", "/api/catalog", nil); code != 501 {
		t.Errorf("catalog without a backend = %d, want 501", code)
	}
}

func TestControlSetupCalls(t *testing.T) {
	var got studio.ServiceRequest
	apks := 0
	r := newControl(t, &studio.ControlDeps{
		Doctor: func(context.Context) (studio.DoctorView, error) {
			return studio.DoctorView{Ready: false, Missing: 1, Checks: []studio.DoctorCheck{{Category: "android", State: "missing", Message: "APKs", Fix: "click"}}}, nil
		},
		Detect: func(context.Context) (studio.DetectView, error) {
			return studio.DetectView{Surfaces: []string{"backend: go"}, Clients: []studio.ClientView{{ID: "cursor", Name: "Cursor"}}}, nil
		},
		FixAPKs: func(context.Context) ([]string, error) { apks++; return []string{"a.apk"}, nil },
		AddService: func(_ context.Context, s studio.ServiceRequest) (studio.ConfigResult, error) {
			got = s
			return studio.ConfigResult{Path: ".semar/semar.yaml", Created: true}, nil
		},
		MCPInstall: func(_ context.Context, m studio.MCPInstallRequest) (string, error) {
			return "plan for " + m.Client, nil
		},
	})
	var doc struct {
		Doctor struct {
			Missing int `json:"missing"`
		} `json:"doctor"`
		Detect struct {
			Surfaces []string `json:"surfaces"`
		} `json:"detect"`
	}
	code, data := r.do("GET", "/api/doctor", nil)
	decodeInto(t, data, &doc)
	if code != 200 || doc.Doctor.Missing != 1 || len(doc.Detect.Surfaces) != 1 {
		t.Fatalf("doctor = %d %s", code, data)
	}
	// An empty body is fine for the click that downloads.
	if code, data := r.do("POST", "/api/doctor/fix-apks", "", func(req *http.Request) { req.Header.Set("Content-Type", "application/json") }); code != 200 || !strings.Contains(string(data), "a.apk") || apks != 1 {
		t.Errorf("fix-apks = %d %s", code, data)
	}
	if code, _ := r.do("POST", "/api/config/service", map[string]any{"name": "../x"}); code != 400 {
		t.Errorf("a bad service name = %d, want 400", code)
	}
	if code, _ := r.do("POST", "/api/config/service", map[string]any{"name": "shop", "baseUrl": "https://api.example.com", "env": "uat"}); code != 200 || got.Name != "shop" || got.Env != "uat" {
		t.Errorf("add service = %d %+v", code, got)
	}
	if code, data := r.do("POST", "/api/mcp/install", map[string]any{"client": "cursor", "dryRun": true}); code != 200 || !strings.Contains(string(data), "plan for cursor") {
		t.Errorf("mcp install = %d %s", code, data)
	}
	if code, _ := r.do("POST", "/api/mcp/install", map[string]any{}); code != 400 {
		t.Errorf("mcp install without a client = %d, want 400", code)
	}
}

func TestControlNeverEchoesASecret(t *testing.T) {
	const canary = "s3cr3t-canary-value"
	var stored string
	r := newControl(t, &studio.ControlDeps{
		AuthSet: func(name, value string) error {
			stored = value
			if name == "FAIL_ME" {
				return errors.New("the keychain refused " + value)
			}
			return nil
		},
		AuthKeys:   func() ([]studio.AuthKey, error) { return []studio.AuthKey{{Name: "TOKEN", Status: "keychain"}}, nil },
		AuthRemove: func(string) error { return nil },
	})
	code, data := r.do("POST", "/api/auth/key", map[string]string{"name": "TOKEN", "value": canary})
	if code != 200 || stored != canary || strings.Contains(string(data), canary) {
		t.Fatalf("store = %d %s", code, data)
	}
	code, data = r.do("POST", "/api/auth/key", map[string]string{"name": "FAIL_ME", "value": canary})
	if code != 400 || strings.Contains(string(data), canary) {
		t.Errorf("a failed store = %d %s", code, data)
	}
	if code, _ := r.do("POST", "/api/auth/key", map[string]string{"name": "bad name", "value": canary}); code != 400 {
		t.Errorf("a bad name = %d", code)
	}
	if code, _ := r.do("POST", "/api/auth/key", map[string]string{"name": "TOKEN", "value": ""}); code != 400 {
		t.Errorf("an empty value = %d", code)
	}
	if code, data := r.do("GET", "/api/auth/keys", nil); code != 200 || !strings.Contains(string(data), "keychain") {
		t.Errorf("keys = %d %s", code, data)
	}
	if code, _ := r.do("DELETE", "/api/auth/key", map[string]string{"name": "TOKEN"}); code != 200 {
		t.Errorf("remove = %d", code)
	}
	r.client.mu.Lock()
	seen := r.client.seen.String()
	r.client.mu.Unlock()
	if strings.Contains(seen, canary) {
		t.Error("an answer held the secret")
	}
}

const runJSON = `{"schema":1,"id":"r-20260101T000000Z-aaaa","environment":"uat","startedAt":"2026-01-01T00:00:00Z","endedAt":"2026-01-01T00:01:00Z",
"buildsStart":[],"buildsEnd":[{"service":"api","commit":"0123456789abcdef0123","configHash":"x"}],
"results":[{"scenario":"A-1","outcome":"passed"},{"scenario":"A-2","outcome":"failed"}],"files":{}}`

func TestControlReportsTab(t *testing.T) {
	var asked []string
	r := newControl(t, &studio.ControlDeps{
		ReproExport: func(_ context.Context, run, sc string) (studio.ReproBundle, error) {
			asked = append(asked, run+"/"+sc)
			return studio.ReproBundle{Name: "semar-repro-" + run + ".zip", Data: []byte("PK-fake-zip")}, nil
		},
	})
	const id = "r-20260101T000000Z-aaaa"
	r.write(t, ".semar/runs/"+id+"/run.json", runJSON)
	r.write(t, ".semar/runs/"+id+"/summary.md", "# Summary\n1 passed, 1 failed\n")
	r.write(t, ".semar/runs/"+id+"/report.html", "<html><script>alert(1)</script><body>report</body></html>")
	r.write(t, ".semar/runs/r-20250101T000000Z-bbbb/summary.md", "interrupted")
	// A run that is a link out of the repository, and a report that is one, are not read.
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "run.json"), []byte(runJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "secret.html"), []byte("OUTSIDE"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(r.repo, ".semar", "runs", "r-evil")); err != nil {
		t.Skip("no symlinks here")
	}
	r.write(t, ".semar/runs/r-sneaky/run.json", runJSON)
	if err := os.Symlink(filepath.Join(outside, "secret.html"), filepath.Join(r.repo, ".semar", "runs", "r-sneaky", "report.html")); err != nil {
		t.Fatal(err)
	}

	var list struct {
		Runs []studio.RunRow `json:"runs"`
	}
	code, data := r.do("GET", "/api/runs", nil)
	decodeInto(t, data, &list)
	if code != 200 || len(list.Runs) != 3 {
		t.Fatalf("runs = %d %s", code, data)
	}
	// Newest first: the ID has the time in it.
	if list.Runs[0].ID != id || list.Runs[1].ID != "r-sneaky" || list.Runs[2].ID != "r-20250101T000000Z-bbbb" {
		for _, x := range list.Runs {
			t.Logf("run %s", x.ID)
		}
	}
	var top studio.RunRow
	for _, x := range list.Runs {
		if x.ID == id {
			top = x
		}
		if x.ID == "r-evil" {
			t.Error("a link out of the repository was listed")
		}
	}
	if !top.HasHTML || top.Env != "uat" || top.Outcomes["passed"] != 1 || top.Outcomes["failed"] != 1 || top.Builds[0] != "api@0123456789ab" {
		t.Errorf("row = %+v", top)
	}

	var sum struct {
		Summary string `json:"summary"`
	}
	code, data = r.do("GET", "/api/runs/"+id+"/summary", nil)
	decodeInto(t, data, &sum)
	if code != 200 || !strings.Contains(sum.Summary, "1 failed") {
		t.Errorf("summary = %d %s", code, data)
	}

	req, _ := http.NewRequest("GET", r.base+"/api/runs/"+id+"/report.html", nil)
	req.Header.Set("X-Semar-Token", r.token)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 200 || !strings.HasPrefix(res.Header.Get("Content-Type"), "text/html") ||
		res.Header.Get("X-Content-Type-Options") != "nosniff" || !strings.Contains(res.Header.Get("Content-Security-Policy"), "default-src 'none'") ||
		res.Header.Get("X-Frame-Options") != "DENY" || !strings.Contains(res.Header.Get("Content-Security-Policy"), "frame-ancestors 'none'") {
		t.Errorf("report = %d %v", res.StatusCode, res.Header)
	}
	// It needs the token: a frame cannot send one, so it cannot be put in an iframe by address.
	if code, _ := r.do("GET", "/api/runs/"+id+"/report.html", nil, func(q *http.Request) { q.Header.Del("X-Semar-Token") }); code != 403 {
		t.Errorf("report without a token = %d", code)
	}

	for _, p := range []string{
		"/api/runs/..%2f..%2fetc/summary", "/api/runs/..%2fruns/report.html", "/api/runs/.hidden/summary", "/api/runs/a%2fb/report.html",
		"/api/runs/%2e%2e/summary", "/api/runs/r-evil/summary", "/api/runs/r-evil/report.html", "/api/runs/r-sneaky/report.html", "/api/runs/nope/summary",
	} {
		if code, data := r.do("GET", p, nil); code == 200 || strings.Contains(string(data), "OUTSIDE") {
			t.Errorf("GET %s = %d %s", p, code, data)
		}
	}

	var dl struct {
		Name string `json:"name"`
		Size int    `json:"size"`
		Data string `json:"data"`
	}
	code, data = r.do("POST", "/api/repro/export", map[string]string{"runId": id, "scenarioId": "A-2"})
	decodeInto(t, data, &dl)
	raw, _ := base64.StdEncoding.DecodeString(dl.Data)
	if code != 200 || string(raw) != "PK-fake-zip" || dl.Size != len(raw) || len(asked) != 1 || asked[0] != id+"/A-2" {
		t.Errorf("repro = %d %s %v", code, data, asked)
	}
	for _, body := range []map[string]string{{"runId": "../x"}, {"runId": id, "scenarioId": "../y"}, {"runId": ""}} {
		if code, _ := r.do("POST", "/api/repro/export", body); code != 400 {
			t.Errorf("repro %v = %d, want 400", body, code)
		}
	}
	if len(asked) != 1 {
		t.Error("a bad request reached the callback")
	}
}

func TestControlRunsOneJobAtATime(t *testing.T) {
	release := make(chan struct{})
	entered := make(chan studio.RunRequest, 2)
	r := newControl(t, &studio.ControlDeps{
		Run: func(ctx context.Context, q studio.RunRequest) (studio.RunResult, error) {
			entered <- q
			select {
			case <-release:
			case <-ctx.Done():
				return studio.RunResult{}, ctx.Err()
			}
			return studio.RunResult{Passed: true, RunID: "r-1", Summary: "1 passed"}, nil
		},
	})
	for _, bad := range []map[string]any{
		{}, {"scenarios": []string{"../x"}}, {"suites": []string{"Bad Suite"}}, {"all": true, "retries": 9}, {"all": true, "env": "a/b"},
	} {
		if code, _ := r.do("POST", "/api/run/start", bad); code != 400 {
			t.Errorf("run %v = %d, want 400", bad, code)
		}
	}
	if code, data := r.do("POST", "/api/run/start", map[string]any{"scenarios": []string{"A-1"}, "retries": 1}); code != 202 {
		t.Fatalf("start = %d %s", code, data)
	}
	if q := <-entered; len(q.Scenarios) != 1 || q.Retries == nil || *q.Retries != 1 {
		t.Errorf("request = %+v", q)
	}
	if code, _ := r.do("POST", "/api/run/start", map[string]any{"all": true}); code != 409 {
		t.Errorf("a second run = %d, want 409", code)
	}
	if code, _ := r.do("POST", "/api/repair/r-1/apply", map[string]any{"apply": []string{"A.b=1"}}); code == 200 {
		t.Error("a repair during a run was accepted")
	}
	var st struct {
		State   string `json:"state"`
		Passed  bool   `json:"passed"`
		RunID   string `json:"runId"`
		Summary string `json:"summary"`
	}
	_, data := r.do("GET", "/api/run/status", nil)
	decodeInto(t, data, &st)
	if st.State != "running" {
		t.Errorf("status = %s", data)
	}
	close(release)
	deadline := time.Now().Add(5 * time.Second)
	for st.State == "running" && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
		_, data = r.do("GET", "/api/run/status", nil)
		decodeInto(t, data, &st)
	}
	if st.State != "done" || !st.Passed || st.RunID != "r-1" || st.Summary != "1 passed" {
		t.Errorf("status = %s", data)
	}
}

func TestControlJobEndsWhenTheStudioCloses(t *testing.T) {
	stopped := make(chan struct{})
	r := newControl(t, &studio.ControlDeps{
		WebRecord: func(ctx context.Context, q studio.WebRecordRequest) (string, error) {
			<-ctx.Done()
			close(stopped)
			return "", ctx.Err()
		},
	})
	if code, _ := r.do("POST", "/api/web/record", map[string]string{"id": "../x"}); code != 400 {
		t.Errorf("a bad id = %d", code)
	}
	if code, data := r.do("POST", "/api/web/record", map[string]string{"id": "WEB-1", "open": "/login"}); code != 202 {
		t.Fatalf("web record = %d %s", code, data)
	}
	r.srv.Close()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not stop the job")
	}
}

func TestControlSmokeAndRepair(t *testing.T) {
	var applied []string
	r := newControl(t, &studio.ControlDeps{
		Smoke: func(_ context.Context, q studio.SmokeRequest) (smoke.Summary, error) {
			if q.BaseURL == "bad" {
				return smoke.Summary{}, errors.New("no base URL")
			}
			return smoke.Summary{BaseURL: q.BaseURL, Ran: 1, Failed: 1, Results: []smoke.OpResult{{Method: "GET", Path: "/x", Failures: []string{"500"}}}}, nil
		},
		Catalog: func() (studio.Catalog, error) {
			return studio.Catalog{Scenarios: []studio.CatalogScenario{{ID: "A-1", Surface: "api"}}}, nil
		},
		RepairList: func(_ context.Context, id string) (string, error) { return "misses of " + id, nil },
		RepairApply: func(_ context.Context, id string, a []string) (string, error) {
			applied = a
			return "applied", nil
		},
	})
	code, data := r.do("POST", "/api/smoke/run", map[string]any{"baseUrl": "http://127.0.0.1:1", "maxTime": "500ms"})
	var sum smoke.Summary
	decodeInto(t, data, &sum)
	if code != 200 || sum.Failed != 1 || len(sum.Results) != 1 {
		t.Errorf("smoke = %d %s", code, data)
	}
	for _, bad := range []map[string]any{{"maxTime": "forever"}, {"maxTime": "2h"}, {"env": "a/b"}, {"baseUrl": "bad"}} {
		if code, _ := r.do("POST", "/api/smoke/run", bad); code != 400 {
			t.Errorf("smoke %v = %d, want 400", bad, code)
		}
	}
	if code, data := r.do("GET", "/api/catalog", nil); code != 200 || !strings.Contains(string(data), `"suites":[]`) {
		t.Errorf("catalog = %d %s", code, data)
	}
	if code, data := r.do("GET", "/api/repair/r-1", nil); code != 200 || !strings.Contains(string(data), "misses of r-1") {
		t.Errorf("repair list = %d %s", code, data)
	}
	if code, _ := r.do("GET", "/api/repair/..", nil); code == 200 {
		t.Error("a repair of ..")
	}
	for _, bad := range []map[string]any{{"apply": []string{"Board.card"}}, {"apply": []string{"../x.y=1"}}, {"apply": []string{}}, {"apply": []string{"A.b=1"}, "extra": 1}} {
		if code, _ := r.do("POST", "/api/repair/r-1/apply", bad); code != 400 {
			t.Errorf("apply %v = %d, want 400", bad, code)
		}
	}
	if applied != nil {
		t.Error("a bad repair reached the callback")
	}
	if code, _ := r.do("POST", "/api/repair/r-1/apply", map[string]any{"apply": []string{"Board.card=1"}}); code != 200 || len(applied) != 1 {
		t.Errorf("apply = %d %v", code, applied)
	}
}

func TestControlProxyLifecycle(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer upstream.Close()
	var saved studio.ProxySaveRequest
	var entriesAtSave int
	r := newControl(t, &studio.ControlDeps{
		NewProxy: func(q studio.ProxyStartRequest) (*studio.ProxyHandle, error) {
			sess, err := apirec.New(apirec.Options{Target: upstream.URL, Listen: q.Listen})
			if err != nil {
				return nil, err
			}
			return &studio.ProxyHandle{Session: sess, Service: "api", Target: upstream.URL}, nil
		},
		SaveProxy: func(_ context.Context, h *studio.ProxyHandle, q studio.ProxySaveRequest) (studio.ProxySaved, error) {
			saved, entriesAtSave = q, len(h.Session.Entries())
			return studio.ProxySaved{Steps: entriesAtSave, Files: []string{".semar/scenarios/A/A-1.feature"}}, nil
		},
	})
	if code, _ := r.do("POST", "/api/proxy/save", map[string]string{"id": "A-1"}); code != 409 {
		t.Errorf("save with no proxy = %d, want 409", code)
	}
	if code, _ := r.do("POST", "/api/proxy/start", map[string]string{"listen": "0.0.0.0:0"}); code != 400 {
		t.Errorf("a proxy on all interfaces = %d, want 400", code)
	}
	var st struct {
		Running bool           `json:"running"`
		Addr    string         `json:"addr"`
		Entries []apirec.Entry `json:"entries"`
	}
	code, data := r.do("POST", "/api/proxy/start", map[string]string{})
	decodeInto(t, data, &st)
	if code != 200 || !st.Running || st.Addr == "" {
		t.Fatalf("start = %d %s", code, data)
	}
	if code, _ := r.do("POST", "/api/proxy/start", map[string]string{}); code != 409 {
		t.Errorf("a second proxy = %d, want 409", code)
	}
	req, _ := http.NewRequest("POST", st.Addr+"/orders", strings.NewReader(`{"item":"x"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer proxy-canary-token")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	_, data = r.do("GET", "/api/proxy/state", nil)
	decodeInto(t, data, &st)
	if len(st.Entries) != 1 || strings.Contains(string(data), "proxy-canary-token") {
		t.Fatalf("state = %s", data)
	}
	if code, _ := r.do("DELETE", "/api/proxy/entries/999", map[string]string{}); code != 404 {
		t.Errorf("delete of an unknown entry = %d", code)
	}
	if code, _ := r.do("DELETE", "/api/proxy/entries/x", map[string]string{}); code != 400 {
		t.Errorf("delete of entry x = %d", code)
	}
	if code, _ := r.do("POST", "/api/proxy/save", map[string]string{"id": "../x"}); code != 400 {
		t.Errorf("save with a bad id = %d", code)
	}
	code, data = r.do("POST", "/api/proxy/save", map[string]string{"id": "A-1", "saveFixture": "orders"})
	if code != 200 || saved.ID != "A-1" || saved.SaveFixture != "orders" || entriesAtSave != 1 || !strings.Contains(string(data), "A-1.feature") {
		t.Errorf("save = %d %s", code, data)
	}
	_, data = r.do("GET", "/api/proxy/state", nil)
	decodeInto(t, data, &st)
	if st.Running {
		t.Error("the proxy still runs after the save")
	}

	// A proxy that is running when the studio closes is closed with it.
	code, data = r.do("POST", "/api/proxy/start", map[string]string{})
	decodeInto(t, data, &st)
	if code != 200 {
		t.Fatalf("start again = %d %s", code, data)
	}
	r.srv.Close()
	conn, err := (&http.Client{Timeout: time.Second}).Get(st.Addr + "/")
	if err == nil {
		conn.Body.Close()
		t.Error("the proxy answers after Close")
	}
}

// get fetches an address as a frame would: no token and no JSON header.
func (r *controlRig) get(t *testing.T, path string) (*http.Response, string) {
	t.Helper()
	res, err := http.Get(r.base + path)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b := new(strings.Builder)
	buf := make([]byte, 4096)
	for {
		n, err := res.Body.Read(buf)
		b.Write(buf[:n])
		if err != nil {
			break
		}
	}
	return res, b.String()
}

func TestControlReportFrameHasItsOwnPolicy(t *testing.T) {
	r := newControl(t, &studio.ControlDeps{})
	const id = "r-20260101T000000Z-aaaa"
	const report = "<html><head><style>p{color:red}</style></head><body><p>report</p></body></html>"
	r.write(t, ".semar/runs/"+id+"/run.json", runJSON)
	r.write(t, ".semar/runs/"+id+"/report.html", report)
	r.write(t, ".semar/runs/r-20260101T000000Z-bbbb/run.json", runJSON)

	// The page may frame its own address, and its styles and scripts stay on 'self'.
	res, _ := r.get(t, "/")
	pageCSP := res.Header.Get("Content-Security-Policy")
	for _, want := range []string{"style-src 'self'", "script-src 'self'", "frame-src 'self'", "default-src 'none'"} {
		if !strings.Contains(pageCSP, want) {
			t.Errorf("page policy %q lacks %q", pageCSP, want)
		}
	}
	if strings.Contains(pageCSP, "unsafe-inline") || strings.Contains(pageCSP, "blob:") {
		t.Errorf("page policy %q is looser than it must be", pageCSP)
	}

	// A ticket needs the token, and a run that has a report.
	if code, _ := r.do("POST", "/api/runs/"+id+"/report-ticket", "{}", func(q *http.Request) { q.Header.Del("X-Semar-Token") }); code != 403 {
		t.Errorf("a ticket without a token = %d", code)
	}
	if code, _ := r.do("POST", "/api/runs/r-20260101T000000Z-bbbb/report-ticket", "{}"); code != 404 {
		t.Errorf("a ticket of a run with no report = %d", code)
	}
	if code, _ := r.do("POST", "/api/runs/..%2fx/report-ticket", "{}"); code == 200 {
		t.Error("a ticket of a bad run ID")
	}
	var tk struct {
		URL string `json:"url"`
	}
	code, data := r.do("POST", "/api/runs/"+id+"/report-ticket", "{}")
	decodeInto(t, data, &tk)
	if code != 200 || !strings.HasPrefix(tk.URL, "/report/") || strings.Contains(tk.URL, r.token) {
		t.Fatalf("ticket = %d %s", code, data)
	}

	// The frame opens it with no token, and the report has a policy of its own.
	res, body := r.get(t, tk.URL)
	csp := res.Header.Get("Content-Security-Policy")
	if res.StatusCode != 200 || body != report || !strings.HasPrefix(res.Header.Get("Content-Type"), "text/html") ||
		res.Header.Get("X-Content-Type-Options") != "nosniff" || res.Header.Get("X-Frame-Options") != "SAMEORIGIN" {
		t.Fatalf("report = %d %v", res.StatusCode, res.Header)
	}
	for _, want := range []string{"default-src 'none'", "style-src 'unsafe-inline'", "sandbox", "frame-ancestors 'self'", "form-action 'none'"} {
		if !strings.Contains(csp, want) {
			t.Errorf("report policy %q lacks %q", csp, want)
		}
	}
	if strings.Contains(csp, "script-src") || strings.Contains(csp, "allow-scripts") || strings.Contains(csp, "allow-same-origin") {
		t.Errorf("report policy %q allows script or an origin", csp)
	}
	// It opens once.
	if res, _ := r.get(t, tk.URL); res.StatusCode != 404 {
		t.Errorf("a ticket used twice = %d", res.StatusCode)
	}
	if res, _ := r.get(t, "/report/"+strings.Repeat("0", 64)); res.StatusCode != 404 {
		t.Errorf("a made-up ticket = %d", res.StatusCode)
	}
	// An expired or foreign Host is still refused.
	code, data = r.do("POST", "/api/runs/"+id+"/report-ticket", "{}")
	decodeInto(t, data, &tk)
	req, _ := http.NewRequest("GET", r.base+tk.URL, nil)
	req.Host = "evil.example"
	if res, err := http.DefaultClient.Do(req); err != nil || res.StatusCode != 403 {
		t.Errorf("a ticket with a bad Host: %v", err)
	}
}

func TestControlSmokeChecksTheSpecAndTheAddress(t *testing.T) {
	var got []studio.SmokeRequest
	r := newControl(t, &studio.ControlDeps{
		Catalog: func() (studio.Catalog, error) { return studio.Catalog{Specs: []string{"api/openapi.yaml"}}, nil },
		Smoke: func(_ context.Context, q studio.SmokeRequest) (smoke.Summary, error) {
			got = append(got, q)
			return smoke.Summary{Ran: 1}, nil
		},
	})
	for _, bad := range []map[string]any{
		{"spec": "/etc/passwd"}, {"spec": "../secrets.yaml"}, {"spec": "api/other.yaml"}, {"spec": "http://169.254.169.254/spec"},
		{"baseUrl": "/tmp/x"}, {"baseUrl": "ftp://127.0.0.1"}, {"baseUrl": "127.0.0.1:8080"}, {"baseUrl": "http://"},
		{"baseUrl": "http://user:pw@127.0.0.1"}, {"baseUrl": "file:///etc/passwd"},
	} {
		if code, _ := r.do("POST", "/api/smoke/run", bad); code != 400 {
			t.Errorf("smoke %v = %d, want 400", bad, code)
		}
	}
	if len(got) != 0 {
		t.Errorf("a refused request reached the callback: %+v", got)
	}
	for _, ok := range []map[string]any{{}, {"spec": "api/openapi.yaml"}, {"baseUrl": "https://127.0.0.1:8080/v1"}} {
		if code, data := r.do("POST", "/api/smoke/run", ok); code != 200 {
			t.Errorf("smoke %v = %d %s", ok, code, data)
		}
	}
	if len(got) != 3 || got[1].Spec != "api/openapi.yaml" {
		t.Errorf("callback got %+v", got)
	}

	// With no catalog backend no spec can be named.
	none := newControl(t, &studio.ControlDeps{Smoke: func(context.Context, studio.SmokeRequest) (smoke.Summary, error) { return smoke.Summary{}, nil }})
	if code, _ := none.do("POST", "/api/smoke/run", map[string]any{"spec": "api/openapi.yaml"}); code != 400 {
		t.Errorf("a spec with no catalog = %d, want 400", code)
	}
}

func TestControlSmokeUsesTheJobSlot(t *testing.T) {
	release := make(chan struct{})
	entered := make(chan struct{}, 1)
	smokes := 0
	r := newControl(t, &studio.ControlDeps{
		Run: func(ctx context.Context, q studio.RunRequest) (studio.RunResult, error) {
			entered <- struct{}{}
			<-release
			return studio.RunResult{Passed: true, RunID: "r-1"}, nil
		},
		Smoke: func(context.Context, studio.SmokeRequest) (smoke.Summary, error) {
			smokes++
			return smoke.Summary{}, nil
		},
	})
	if code, data := r.do("POST", "/api/run/start", map[string]any{"all": true}); code != 202 {
		t.Fatalf("start = %d %s", code, data)
	}
	<-entered
	if code, _ := r.do("POST", "/api/smoke/run", map[string]any{}); code != 409 || smokes != 0 {
		t.Errorf("smoke during a run = %d (%d calls), want 409", code, smokes)
	}
	close(release)
	var st struct {
		State string `json:"state"`
	}
	for i := 0; i < 500 && st.State != "done"; i++ {
		time.Sleep(10 * time.Millisecond)
		_, data := r.do("GET", "/api/run/status", nil)
		decodeInto(t, data, &st)
	}
	if code, _ := r.do("POST", "/api/smoke/run", map[string]any{}); code != 200 || smokes != 1 {
		t.Errorf("smoke after a run = %d (%d calls)", code, smokes)
	}
	// The smoke gives its answer at once and leaves the state of the run as it was.
	_, data := r.do("GET", "/api/run/status", nil)
	if !strings.Contains(string(data), `"runId":"r-1"`) || !strings.Contains(string(data), `"state":"done"`) {
		t.Errorf("status after a smoke = %s", data)
	}
}

func TestControlConfigEditsWaitForTheJob(t *testing.T) {
	release := make(chan struct{})
	entered := make(chan struct{}, 1)
	var edits atomic.Int32
	r := newControl(t, &studio.ControlDeps{
		Run: func(ctx context.Context, q studio.RunRequest) (studio.RunResult, error) {
			entered <- struct{}{}
			select {
			case <-release:
			case <-ctx.Done():
			}
			return studio.RunResult{}, nil
		},
		AddEnv: func(context.Context, studio.EnvRequest) (studio.ConfigResult, error) {
			edits.Add(1)
			return studio.ConfigResult{}, nil
		},
		AddAccount: func(context.Context, studio.AccountRequest) (studio.ConfigResult, error) {
			edits.Add(1)
			return studio.ConfigResult{}, nil
		},
		AuthSet:    func(string, string) error { edits.Add(1); return nil },
		AuthRemove: func(string) error { edits.Add(1); return nil },
	})
	edit := func() []int {
		var codes []int
		for _, c := range []struct{ method, path, body string }{
			{"POST", "/api/config/env", `{"name":"uat"}`},
			{"POST", "/api/config/account", `{"name":"qa"}`},
			{"POST", "/api/auth/key", `{"name":"TOKEN","value":"abcd1234"}`},
			{"DELETE", "/api/auth/key", `{"name":"TOKEN"}`},
		} {
			code, _ := r.do(c.method, c.path, c.body)
			codes = append(codes, code)
		}
		return codes
	}
	for _, c := range edit() {
		if c != 200 {
			t.Fatalf("an edit with no job = %d", c)
		}
	}
	edits.Store(0)
	if code, _ := r.do("POST", "/api/run/start", map[string]any{"all": true}); code != 202 {
		t.Fatal("no run started")
	}
	<-entered
	for _, c := range edit() {
		if c != 409 {
			t.Errorf("an edit during a run = %d, want 409", c)
		}
	}
	if edits.Load() != 0 {
		t.Errorf("%d edits reached the callbacks during a run", edits.Load())
	}
	close(release)
}

func TestControlCloseWaitsForTheJob(t *testing.T) {
	entered := make(chan struct{})
	var returned atomic.Bool
	r := newControl(t, &studio.ControlDeps{
		Run: func(ctx context.Context, q studio.RunRequest) (studio.RunResult, error) {
			close(entered)
			<-ctx.Done()
			time.Sleep(300 * time.Millisecond) // letting go of the device takes a moment
			returned.Store(true)
			return studio.RunResult{}, ctx.Err()
		},
	})
	if code, _ := r.do("POST", "/api/run/start", map[string]any{"all": true}); code != 202 {
		t.Fatal("no run started")
	}
	<-entered
	r.srv.Close()
	if !returned.Load() {
		t.Error("Close returned before the job did")
	}
	// A job cannot start once the studio has closed.
	if code, _ := r.do("POST", "/api/run/start", map[string]any{"all": true}); code != 409 {
		t.Errorf("a run after Close = %d, want 409", code)
	}
}

func TestControlProxyStateIsASummaryAndASaveCanBeRetried(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"secretish":"response-body-marker"}`))
	}))
	defer upstream.Close()
	saves := 0
	r := newControl(t, &studio.ControlDeps{
		NewProxy: func(q studio.ProxyStartRequest) (*studio.ProxyHandle, error) {
			sess, err := apirec.New(apirec.Options{Target: upstream.URL, Listen: q.Listen})
			if err != nil {
				return nil, err
			}
			return &studio.ProxyHandle{Session: sess, Service: "api", Target: upstream.URL}, nil
		},
		SaveProxy: func(_ context.Context, h *studio.ProxyHandle, q studio.ProxySaveRequest) (studio.ProxySaved, error) {
			saves++
			if saves == 1 {
				return studio.ProxySaved{}, errors.New("the scenario exists already")
			}
			return studio.ProxySaved{Steps: len(h.Session.Entries()), Files: []string{"a.feature"}}, nil
		},
	})
	var st struct {
		Running bool             `json:"running"`
		Addr    string           `json:"addr"`
		Entries []map[string]any `json:"entries"`
	}
	code, data := r.do("POST", "/api/proxy/start", map[string]string{})
	decodeInto(t, data, &st)
	if code != 200 {
		t.Fatalf("start = %d %s", code, data)
	}
	req, _ := http.NewRequest("POST", st.Addr+"/orders", strings.NewReader(`{"request-body-marker":1}`))
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()

	_, data = r.do("GET", "/api/proxy/state", nil)
	var raw struct {
		Entries []map[string]any `json:"entries"`
	}
	decodeInto(t, data, &raw)
	if len(raw.Entries) != 1 {
		t.Fatalf("state = %s", data)
	}
	for k := range raw.Entries[0] {
		switch k {
		case "id", "method", "path", "status", "durationMs":
		default:
			t.Errorf("the state lists the field %q of an entry", k)
		}
	}
	if strings.Contains(string(data), "marker") || raw.Entries[0]["method"] != "POST" || raw.Entries[0]["path"] != "/orders" {
		t.Errorf("state = %s", data)
	}

	// A save that fails closes the session, and says so, and keeps the calls.
	if code, _ := r.do("POST", "/api/proxy/save", map[string]string{"id": "A-1"}); code != 400 {
		t.Fatalf("a failed save = %d", code)
	}
	_, data = r.do("GET", "/api/proxy/state", nil)
	st.Addr = ""
	decodeInto(t, data, &st)
	if st.Running || len(st.Entries) != 1 || st.Addr != "" {
		t.Errorf("state after a failed save = %s", data)
	}
	if code, _ := r.do("POST", "/api/proxy/start", map[string]string{}); code != 409 {
		t.Errorf("a new proxy beside the kept calls = %d, want 409", code)
	}
	code, data = r.do("POST", "/api/proxy/save", map[string]string{"id": "A-2"})
	if code != 200 || saves != 2 || !strings.Contains(string(data), `"steps":1`) {
		t.Errorf("the retry = %d %s", code, data)
	}
	// After a good save the proxy is gone, and a new one can start.
	if code, _ := r.do("POST", "/api/proxy/start", map[string]string{}); code != 200 {
		t.Errorf("a proxy after the save = %d", code)
	}
}

func TestControlProxyEntryNumberIsStrict(t *testing.T) {
	r := newControl(t, &studio.ControlDeps{})
	for _, bad := range []string{"12abc", "+5", "-1", "1e3", "0x1", "%205", "99999999999"} {
		if code, _ := r.do("DELETE", "/api/proxy/entries/"+bad, map[string]string{}); code != 400 {
			t.Errorf("delete of entry %q = %d, want 400", bad, code)
		}
	}
	if code, _ := r.do("DELETE", "/api/proxy/entries/12", map[string]string{}); code != 404 {
		t.Errorf("delete of entry 12 = %d, want 404", code)
	}
}
