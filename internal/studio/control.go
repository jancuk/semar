package studio

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jancuk/semar/internal/apirec"
	"github.com/jancuk/semar/internal/config"
	"github.com/jancuk/semar/internal/domain"
	"github.com/jancuk/semar/internal/idcheck"
	"github.com/jancuk/semar/internal/localhttp"
	"github.com/jancuk/semar/internal/scenario"
	"github.com/jancuk/semar/internal/smoke"
)

const (
	// maxRunRows is how many runs the Reports tab lists, newest first.
	maxRunRows = 200
	// maxRunFile caps a file of a run that the studio reads: run.json, summary.md, report.html.
	maxRunFile = 16 << 20
	// maxSummary caps the summary.md that is sent to the page.
	maxSummary = 256 << 10
	// maxList caps every list that a request may carry.
	maxList = 200
	// smokeLimit bounds one smoke run that a click starts.
	smokeLimit = 3 * time.Minute
	// maxJobText caps the text that a finished job keeps.
	maxJobText = 64 << 10
	// closeWait is how long Close waits for the job in the background to return.
	closeWait = 10 * time.Second
	// ticketTTL is how long the address of a report can be opened, and maxTickets how many may wait.
	ticketTTL  = time.Minute
	maxTickets = 32

	// reportCSP is the policy of a report that is shown in the frame. The report is a file that a run wrote
	// with its own style element and no script, so it may use inline styles and data: images and nothing
	// else: no script, no connection, no frame, and no form. It is a policy of the document itself, which a
	// frame that is made from srcdoc or a blob: address could not have, because those inherit the policy of
	// the page, whose style-src is 'self'.
	reportCSP = "default-src 'none'; style-src 'unsafe-inline'; img-src data:; font-src data:; base-uri 'none'; form-action 'none'; sandbox; frame-ancestors 'self'"
)

// ControlDeps are the sub-backends of the unified control center (semar studio). Each one is optional: a
// call whose backend is nil answers 501, so a studio that is built without them (semar record --ui, the
// live studio of semar mcp --studio) is exactly what it was. The studio checks every request and
// confines every path; the callbacks do the work of the command, and none of them is given a path that
// came from the page.
type ControlDeps struct {
	// Tab is the tab that the page opens on: setup, record, run, or reports.
	Tab string

	// Setup and doctor.
	Detect      func(ctx context.Context) (DetectView, error)
	Doctor      func(ctx context.Context) (DoctorView, error)
	FixAPKs     func(ctx context.Context) ([]string, error)
	AddService  func(ctx context.Context, r ServiceRequest) (ConfigResult, error)
	AddEnv      func(ctx context.Context, r EnvRequest) (ConfigResult, error)
	AddAccount  func(ctx context.Context, r AccountRequest) (ConfigResult, error)
	AuthKeys    func() ([]AuthKey, error)
	AuthSet     func(name, value string) error
	AuthRemove  func(name string) error
	MCPInstall  func(ctx context.Context, r MCPInstallRequest) (string, error)
	NewProxy    func(r ProxyStartRequest) (*ProxyHandle, error)
	SaveProxy   func(ctx context.Context, h *ProxyHandle, r ProxySaveRequest) (ProxySaved, error)
	WebRecord   func(ctx context.Context, r WebRecordRequest) (string, error)
	Catalog     func() (Catalog, error)
	Run         func(ctx context.Context, r RunRequest) (RunResult, error)
	Smoke       func(ctx context.Context, r SmokeRequest) (smoke.Summary, error)
	RepairList  func(ctx context.Context, runID string) (string, error)
	RepairApply func(ctx context.Context, runID string, apply []string) (string, error)
	ReproExport func(ctx context.Context, runID, scenarioID string) (ReproBundle, error)
}

// DetectView is what the repository and the machine look like.
type DetectView struct {
	Surfaces []string     `json:"surfaces"`
	Clients  []ClientView `json:"clients"`
}

// ClientView is an IDE or an AI CLI that MCP can be installed into.
type ClientView struct {
	ID   string `json:"id"`
	Name string `json:"name,omitempty"`
}

// DoctorCheck is one line of the audit.
type DoctorCheck struct {
	Category string `json:"category"`
	State    string `json:"state"`
	Message  string `json:"message"`
	Fix      string `json:"fix,omitempty"`
}

// DoctorView is the structured audit.
type DoctorView struct {
	Dir     string        `json:"dir,omitempty"`
	Env     string        `json:"env,omitempty"`
	Ready   bool          `json:"ready"`
	Missing int           `json:"missing"`
	Checks  []DoctorCheck `json:"checks"`
}

// ServiceRequest adds a service to an environment.
type ServiceRequest struct {
	Name           string `json:"name"`
	Env            string `json:"env,omitempty"`
	BaseURL        string `json:"baseUrl,omitempty"`
	WebStart       string `json:"webStart,omitempty"`
	AndroidPackage string `json:"androidPackage,omitempty"`
	AndroidAPK     string `json:"androidApk,omitempty"`
	AndroidReset   string `json:"androidReset,omitempty"`
	AuthProfile    string `json:"authProfile,omitempty"`
	TokenEnv       string `json:"tokenEnv,omitempty"`
	NoToken        bool   `json:"noToken,omitempty"`
}

// EnvRequest adds an environment.
type EnvRequest struct {
	Name    string   `json:"name"`
	Kind    string   `json:"kind,omitempty"`
	Hosts   []string `json:"hosts,omitempty"`
	Methods []string `json:"methods,omitempty"`
	Effects string   `json:"effects,omitempty"`
}

// AccountRequest adds an auth profile. It holds the name of a variable, never a secret.
type AccountRequest struct {
	Name           string `json:"name"`
	Description    string `json:"description,omitempty"`
	TokenEnv       string `json:"tokenEnv,omitempty"`
	AuthHeader     string `json:"authHeader,omitempty"`
	AuthValue      string `json:"authValue,omitempty"`
	NoToken        bool   `json:"noToken,omitempty"`
	WebUser        string `json:"webUser,omitempty"`
	WebPasswordEnv string `json:"webPasswordEnv,omitempty"`
}

// ConfigResult says what a change of the configuration did.
type ConfigResult struct {
	Path    string `json:"path"`
	Created bool   `json:"created"`
	Message string `json:"message,omitempty"`
}

// AuthKey is one secret reference and where its value is found. It never holds the value.
type AuthKey struct {
	Name       string `json:"name"`
	Status     string `json:"status"` // env, keychain, or missing
	Referenced bool   `json:"referenced,omitempty"`
}

// MCPInstallRequest installs the MCP server entry into a client.
type MCPInstallRequest struct {
	Client   string   `json:"client"`
	Surfaces []string `json:"surfaces,omitempty"`
	Scope    string   `json:"scope,omitempty"`
	Rules    bool     `json:"rules,omitempty"`
	DryRun   bool     `json:"dryRun,omitempty"`
}

// ProxyStartRequest starts the API recording proxy.
type ProxyStartRequest struct {
	Target  string `json:"target,omitempty"`
	Service string `json:"service,omitempty"`
	Listen  string `json:"listen,omitempty"`
}

// ProxyHandle is a proxy that the command made: the session, and what the save needs to know about it.
type ProxyHandle struct {
	Session     *apirec.Session
	Service     string
	AuthProfile string
	Target      string
}

// ProxySaveRequest turns the captured calls into a scenario, and optionally a fixture.
type ProxySaveRequest struct {
	ID          string `json:"id"`
	Ticket      string `json:"ticket,omitempty"`
	Title       string `json:"title,omitempty"`
	SaveFixture string `json:"saveFixture,omitempty"`
}

// ProxySaved is what a save wrote.
type ProxySaved struct {
	Steps int      `json:"steps"`
	Files []string `json:"files"`
}

// WebRecordRequest starts a Chrome recording.
type WebRecordRequest struct {
	ID      string `json:"id"`
	Service string `json:"service,omitempty"`
	Open    string `json:"open,omitempty"`
	As      string `json:"as,omitempty"`
}

// CatalogScenario is a scenario of the repository.
type CatalogScenario struct {
	ID      string   `json:"id"`
	Title   string   `json:"title,omitempty"`
	Surface string   `json:"surface,omitempty"`
	Ticket  string   `json:"ticket,omitempty"`
	Suites  []string `json:"suites,omitempty"`
}

// Catalog is what can be run.
type Catalog struct {
	Scenarios []CatalogScenario `json:"scenarios"`
	Suites    []string          `json:"suites"`
	Journeys  []string          `json:"journeys"`
	Specs     []string          `json:"specs"`
	Envs      []string          `json:"envs"`
	Problem   string            `json:"problem,omitempty"`
}

// RunRequest runs scenarios.
type RunRequest struct {
	Scenarios []string `json:"scenarios,omitempty"`
	Suites    []string `json:"suites,omitempty"`
	All       bool     `json:"all,omitempty"`
	Env       string   `json:"env,omitempty"`
	Retries   *int     `json:"retries,omitempty"`
}

// RunResult is how a run ended.
type RunResult struct {
	Passed  bool   `json:"passed"`
	Code    int    `json:"code"`
	RunID   string `json:"runId,omitempty"`
	Summary string `json:"summary,omitempty"`
}

// SmokeRequest runs the contract smoke.
type SmokeRequest struct {
	BaseURL     string `json:"baseUrl,omitempty"`
	Spec        string `json:"spec,omitempty"`
	Env         string `json:"env,omitempty"`
	AllowWrites bool   `json:"allowWrites,omitempty"`
	MaxTime     string `json:"maxTime,omitempty"`
}

// ReproBundle is a redacted bug bundle in memory.
type ReproBundle struct {
	Name string `json:"name"`
	Data []byte `json:"data"`
}

// jobState is the one background job of the studio: a run, or a Chrome recording. Two of them cannot
// share a device or a browser profile, so there is one slot.
type jobState struct {
	Kind      string     `json:"kind,omitempty"`
	State     string     `json:"state"` // idle, running, done, failed
	StartedAt *time.Time `json:"startedAt,omitempty"`
	EndedAt   *time.Time `json:"endedAt,omitempty"`
	Passed    bool       `json:"passed"`
	Code      int        `json:"code"`
	RunID     string     `json:"runId,omitempty"`
	Summary   string     `json:"summary,omitempty"`
	Error     string     `json:"error,omitempty"`
}

// controlState is what the control center keeps between calls.
type controlState struct {
	pmu   sync.Mutex
	proxy *ProxyHandle
	// proxyClosed is true when a save closed the session and then failed: the entries are kept, so that
	// the save can be tried again, and the proxy no longer takes requests.
	proxyClosed bool
	saved       *ProxySaved

	jmu     sync.Mutex
	job     jobState
	cancel  context.CancelFunc
	closed  bool
	editing int
	// jobs counts what runs in the slot, so that Close can wait for it.
	jobs sync.WaitGroup

	tmu     sync.Mutex
	tickets map[string]reportTicket
}

// reportTicket is a one-use address of the report of a run.
type reportTicket struct {
	runID   string
	expires time.Time
}

func notHere(w http.ResponseWriter) {
	localhttp.Fail(w, http.StatusNotImplemented, "This is not available in this studio.")
}

// text keeps a message to one line without anything that could be a secret value of the call.
func text(err error, secrets ...string) string {
	msg := oneLine(err.Error())
	for _, sec := range secrets {
		if len(sec) >= 1 {
			msg = strings.ReplaceAll(msg, sec, "***")
		}
	}
	return msg
}

// capText cuts s to n bytes on a rune boundary.
func capText(s string, n int) string {
	if len(s) <= n {
		return s
	}
	s = s[:n]
	for len(s) > 0 && s[len(s)-1]&0xC0 == 0x80 {
		s = s[:len(s)-1]
	}
	return s + "\n[cut]"
}

// post is the shape of every change: a strict JSON body, a check, the callback, and the answer. A
// callback that is nil answers 501.
func post[Req, Res any](s *Server, ok bool, empty bool, check func(*Req) error, f func(context.Context, Req) (Res, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !ok {
			notHere(w)
			return
		}
		var req Req
		if !localhttp.Decode(w, r, &req, empty, maxBody) {
			return
		}
		if check != nil {
			if err := check(&req); err != nil {
				localhttp.Fail(w, http.StatusBadRequest, text(err))
				return
			}
		}
		res, err := f(s.base, req)
		if err != nil {
			localhttp.Fail(w, http.StatusBadRequest, text(err))
			return
		}
		reply(w, http.StatusOK, res)
	}
}

func checkList(kind string, items []string, each func(string) error) error {
	if len(items) > maxList {
		return fmt.Errorf("at most %d %s", maxList, kind)
	}
	for _, it := range items {
		if err := each(it); err != nil {
			return err
		}
	}
	return nil
}

func optID(kind, id string) error {
	if id == "" {
		return nil
	}
	return idcheck.Check(kind, id)
}

// controlRoutes registers the calls of the control center. They sit behind the same GuardAll and
// GuardAPI as the rest, so every one of them needs the token, a good Host and Origin, and a JSON body.
func (s *Server) controlRoutes(api *http.ServeMux) {
	c := s.d.Control
	handle := func(p string, methods map[string]http.HandlerFunc) { api.Handle(p, localhttp.Allow(methods)) }

	// Setup and doctor.
	handle("/api/doctor", map[string]http.HandlerFunc{"GET": s.getDoctor})
	handle("/api/doctor/fix-apks", map[string]http.HandlerFunc{"POST": post(s, c.FixAPKs != nil, true, nil,
		func(ctx context.Context, _ struct{}) (map[string]any, error) {
			files, err := c.FixAPKs(ctx)
			if err != nil {
				return nil, err
			}
			if files == nil {
				files = []string{}
			}
			return map[string]any{"downloaded": files}, nil
		})})
	handle("/api/config/service", map[string]http.HandlerFunc{"POST": post(s, c.AddService != nil, false,
		func(r *ServiceRequest) error { return idcheck.Check("service name", r.Name) },
		func(ctx context.Context, r ServiceRequest) (ConfigResult, error) { return c.AddService(ctx, r) })})
	handle("/api/config/env", map[string]http.HandlerFunc{"POST": s.exclusive(post(s, c.AddEnv != nil, false,
		func(r *EnvRequest) error { return idcheck.Check("environment name", r.Name) },
		func(ctx context.Context, r EnvRequest) (ConfigResult, error) { return c.AddEnv(ctx, r) }))})
	handle("/api/config/account", map[string]http.HandlerFunc{"POST": s.exclusive(post(s, c.AddAccount != nil, false,
		func(r *AccountRequest) error { return idcheck.Check("auth profile name", r.Name) },
		func(ctx context.Context, r AccountRequest) (ConfigResult, error) { return c.AddAccount(ctx, r) }))})
	handle("/api/auth/keys", map[string]http.HandlerFunc{"GET": s.getAuthKeys})
	handle("/api/auth/key", map[string]http.HandlerFunc{"POST": s.exclusive(s.postAuthKey), "DELETE": s.exclusive(s.deleteAuthKey)})
	handle("/api/mcp/install", map[string]http.HandlerFunc{"POST": post(s, c.MCPInstall != nil, false,
		func(r *MCPInstallRequest) error {
			if r.Client == "" {
				return errors.New("name the client: auto, all, or an ID")
			}
			return checkList("surfaces", r.Surfaces, func(string) error { return nil })
		},
		func(ctx context.Context, r MCPInstallRequest) (map[string]string, error) {
			out, err := c.MCPInstall(ctx, r)
			if err != nil {
				return nil, err
			}
			return map[string]string{"plan": out}, nil
		})})

	// Record: API proxy, and Chrome.
	handle("/api/proxy/state", map[string]http.HandlerFunc{"GET": s.getProxyState})
	handle("/api/proxy/start", map[string]http.HandlerFunc{"POST": s.postProxyStart})
	handle("/api/proxy/stop", map[string]http.HandlerFunc{"POST": s.postProxyStop})
	handle("/api/proxy/entries/{index}", map[string]http.HandlerFunc{"DELETE": s.deleteProxyEntry})
	handle("/api/proxy/save", map[string]http.HandlerFunc{"POST": s.postProxySave})
	handle("/api/web/record", map[string]http.HandlerFunc{"POST": s.postWebRecord})
	handle("/api/repro/export", map[string]http.HandlerFunc{"POST": s.postReproExport})

	// Run and smoke.
	handle("/api/catalog", map[string]http.HandlerFunc{"GET": s.getCatalog})
	handle("/api/run/start", map[string]http.HandlerFunc{"POST": s.postRunStart})
	handle("/api/run/status", map[string]http.HandlerFunc{"GET": s.getRunStatus})
	handle("/api/smoke/run", map[string]http.HandlerFunc{"POST": s.postSmoke})
	handle("/api/repair/{runId}", map[string]http.HandlerFunc{"GET": s.getRepair})
	handle("/api/repair/{runId}/apply", map[string]http.HandlerFunc{"POST": s.exclusive(s.postRepairApply)})

	// Reports.
	handle("/api/runs", map[string]http.HandlerFunc{"GET": s.getRuns})
	handle("/api/runs/{runId}/summary", map[string]http.HandlerFunc{"GET": s.getRunSummary})
	handle("/api/runs/{runId}/report.html", map[string]http.HandlerFunc{"GET": s.getRunReport})
	handle("/api/runs/{runId}/report-ticket", map[string]http.HandlerFunc{"POST": s.postReportTicket})
}

// closeControl ends what the control center started: the proxy, and the job in the background.
func (s *Server) closeControl() {
	if s.d.Control == nil {
		return
	}
	s.ctl.jmu.Lock()
	s.ctl.closed = true
	if s.ctl.cancel != nil {
		s.ctl.cancel()
	}
	s.ctl.jmu.Unlock()
	// A job that was cancelled is given a moment to let go of the device and the browser profile.
	waited := make(chan struct{})
	go func() { s.ctl.jobs.Wait(); close(waited) }()
	select {
	case <-waited:
	case <-time.After(closeWait):
	}
	s.ctl.pmu.Lock()
	h := s.ctl.proxy
	s.ctl.proxy = nil
	s.ctl.pmu.Unlock()
	if h != nil && h.Session != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = h.Session.Close(ctx)
	}
}

// --- setup ---

func (s *Server) getDoctor(w http.ResponseWriter, r *http.Request) {
	c := s.d.Control
	out := struct {
		Doctor *DoctorView `json:"doctor,omitempty"`
		Detect *DetectView `json:"detect,omitempty"`
		Error  string      `json:"error,omitempty"`
	}{}
	if c.Doctor == nil && c.Detect == nil {
		notHere(w)
		return
	}
	if c.Doctor != nil {
		d, err := c.Doctor(r.Context())
		if err != nil {
			out.Error = text(err)
		} else {
			if d.Checks == nil {
				d.Checks = []DoctorCheck{}
			}
			out.Doctor = &d
		}
	}
	if c.Detect != nil {
		d, err := c.Detect(r.Context())
		if err == nil {
			if d.Surfaces == nil {
				d.Surfaces = []string{}
			}
			if d.Clients == nil {
				d.Clients = []ClientView{}
			}
			out.Detect = &d
		} else if out.Error == "" {
			out.Error = text(err)
		}
	}
	reply(w, http.StatusOK, out)
}

func (s *Server) getAuthKeys(w http.ResponseWriter, r *http.Request) {
	if s.d.Control.AuthKeys == nil {
		notHere(w)
		return
	}
	keys, err := s.d.Control.AuthKeys()
	if err != nil {
		localhttp.Fail(w, http.StatusInternalServerError, text(err))
		return
	}
	if keys == nil {
		keys = []AuthKey{}
	}
	reply(w, http.StatusOK, struct {
		Keys []AuthKey `json:"keys"`
	}{keys})
}

var secretNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)

// postAuthKey stores a secret in the keychain. The value is in this request and nowhere else: it is not
// in the answer, not in an error, and the field is emptied as soon as the call is done.
func (s *Server) postAuthKey(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name  string `json:"name"`
		Value string `json:"value"`
	}
	if s.d.Control.AuthSet == nil {
		notHere(w)
		return
	}
	if !localhttp.Decode(w, r, &req, false, maxBody) {
		return
	}
	defer func() { req.Value = "" }()
	if !secretNamePattern.MatchString(req.Name) {
		localhttp.Fail(w, http.StatusBadRequest, "The name must be an environment variable name: letters, digits, and underscores.")
		return
	}
	if req.Value == "" {
		localhttp.Fail(w, http.StatusBadRequest, "The value must not be empty.")
		return
	}
	if err := s.d.Control.AuthSet(req.Name, req.Value); err != nil {
		localhttp.Fail(w, http.StatusBadRequest, text(err, req.Value))
		return
	}
	reply(w, http.StatusOK, struct {
		Name   string `json:"name"`
		Stored bool   `json:"stored"`
	}{req.Name, true})
}

func (s *Server) deleteAuthKey(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name string `json:"name"`
	}
	if s.d.Control.AuthRemove == nil {
		notHere(w)
		return
	}
	if !localhttp.Decode(w, r, &req, false, maxBody) {
		return
	}
	if !secretNamePattern.MatchString(req.Name) {
		localhttp.Fail(w, http.StatusBadRequest, "The name must be an environment variable name: letters, digits, and underscores.")
		return
	}
	if err := s.d.Control.AuthRemove(req.Name); err != nil {
		localhttp.Fail(w, http.StatusBadRequest, text(err))
		return
	}
	reply(w, http.StatusOK, struct {
		Name    string `json:"name"`
		Removed bool   `json:"removed"`
	}{req.Name, true})
}

// --- the API proxy ---

// entryView is a captured call as the page lists it. The bodies stay on the server: the page needs only a
// line for each, and a full copy of every call would be sent on every poll.
type entryView struct {
	ID         int    `json:"id"`
	Method     string `json:"method"`
	Path       string `json:"path"`
	Status     int    `json:"status"`
	DurationMS int64  `json:"durationMs"`
}

type proxyView struct {
	Running bool        `json:"running"`
	Addr    string      `json:"addr,omitempty"`
	Target  string      `json:"target,omitempty"`
	Service string      `json:"service,omitempty"`
	Entries []entryView `json:"entries"`
	Saved   *ProxySaved `json:"saved,omitempty"`
}

// viewOf draws the proxy. It is called with no lock held: the session has a lock of its own, and a copy of
// the entries must not keep the state of the studio waiting.
func viewOf(h *ProxyHandle, closed bool, saved *ProxySaved) proxyView {
	v := proxyView{Entries: []entryView{}, Saved: saved}
	if h == nil || h.Session == nil {
		return v
	}
	v.Target, v.Service = h.Target, h.Service
	if !closed {
		v.Running, v.Addr = true, h.Session.Addr()
	}
	for _, e := range h.Session.Entries() {
		v.Entries = append(v.Entries, entryView{ID: e.ID, Method: e.Method, Path: e.Path, Status: e.Status, DurationMS: e.DurationMS})
	}
	return v
}

// proxySnapshot reads the state of the proxy under its lock.
func (s *Server) proxySnapshot() (*ProxyHandle, bool, *ProxySaved) {
	s.ctl.pmu.Lock()
	defer s.ctl.pmu.Unlock()
	return s.ctl.proxy, s.ctl.proxyClosed, s.ctl.saved
}

func (s *Server) getProxyState(w http.ResponseWriter, r *http.Request) {
	h, closed, saved := s.proxySnapshot()
	reply(w, http.StatusOK, viewOf(h, closed, saved))
}

func (s *Server) postProxyStart(w http.ResponseWriter, r *http.Request) {
	var req ProxyStartRequest
	if s.d.Control.NewProxy == nil {
		notHere(w)
		return
	}
	if !localhttp.Decode(w, r, &req, true, maxBody) {
		return
	}
	if err := optID("service name", req.Service); err != nil {
		localhttp.Fail(w, http.StatusBadRequest, text(err))
		return
	}
	s.ctl.pmu.Lock()
	if s.ctl.proxy != nil {
		s.ctl.pmu.Unlock()
		localhttp.Fail(w, http.StatusConflict, "A proxy is running already: stop it first.")
		return
	}
	h, err := s.d.Control.NewProxy(req)
	if err != nil {
		s.ctl.pmu.Unlock()
		localhttp.Fail(w, http.StatusBadRequest, text(err))
		return
	}
	if h == nil || h.Session == nil {
		s.ctl.pmu.Unlock()
		localhttp.Fail(w, http.StatusInternalServerError, "The proxy could not be made.")
		return
	}
	if err := h.Session.Start(s.base); err != nil {
		s.ctl.pmu.Unlock()
		localhttp.Fail(w, http.StatusBadRequest, text(err))
		return
	}
	s.ctl.proxy, s.ctl.proxyClosed, s.ctl.saved = h, false, nil
	s.ctl.pmu.Unlock()
	reply(w, http.StatusOK, viewOf(h, false, nil))
}

func (s *Server) stopProxyLocked() {
	h := s.ctl.proxy
	s.ctl.proxy, s.ctl.proxyClosed = nil, false
	if h == nil || h.Session == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = h.Session.Close(ctx)
}

func (s *Server) postProxyStop(w http.ResponseWriter, r *http.Request) {
	var none struct{}
	if !localhttp.Decode(w, r, &none, true, maxBody) {
		return
	}
	s.ctl.pmu.Lock()
	s.stopProxyLocked()
	saved := s.ctl.saved
	s.ctl.pmu.Unlock()
	reply(w, http.StatusOK, viewOf(nil, false, saved))
}

func (s *Server) deleteProxyEntry(w http.ResponseWriter, r *http.Request) {
	var none struct{}
	if !localhttp.Decode(w, r, &none, true, maxBody) {
		return
	}
	id, ok := parseIndex(r.PathValue("index"))
	if !ok {
		localhttp.Fail(w, http.StatusBadRequest, "The entry number is not a number.")
		return
	}
	s.ctl.pmu.Lock()
	h, closed, saved := s.ctl.proxy, s.ctl.proxyClosed, s.ctl.saved
	if h == nil || !h.Session.DeleteEntry(id) {
		s.ctl.pmu.Unlock()
		localhttp.Fail(w, http.StatusNotFound, "There is no such entry.")
		return
	}
	s.ctl.pmu.Unlock()
	reply(w, http.StatusOK, viewOf(h, closed, saved))
}

// parseIndex reads an entry number: digits only, so that "12abc", "+5", "-1", and " 7" are refused.
func parseIndex(v string) (int, bool) {
	if v == "" || len(v) > 9 {
		return 0, false
	}
	for _, c := range v {
		if c < '0' || c > '9' {
			return 0, false
		}
	}
	n, err := strconv.Atoi(v)
	return n, err == nil
}

func (s *Server) postProxySave(w http.ResponseWriter, r *http.Request) {
	var req ProxySaveRequest
	if s.d.Control.SaveProxy == nil {
		notHere(w)
		return
	}
	if !localhttp.Decode(w, r, &req, false, maxBody) {
		return
	}
	if err := idcheck.Scenario(req.ID); err != nil {
		localhttp.Fail(w, http.StatusBadRequest, text(err))
		return
	}
	if err := errors.Join(optID("ticket", req.Ticket), optID("fixture ID", req.SaveFixture)); err != nil {
		localhttp.Fail(w, http.StatusBadRequest, text(err))
		return
	}
	s.ctl.pmu.Lock()
	h := s.ctl.proxy
	if h == nil {
		s.ctl.pmu.Unlock()
		localhttp.Fail(w, http.StatusConflict, "No proxy is running: start one and send some requests first.")
		return
	}
	// The calls that were made are the recording: stop taking more, then write.
	ctx, cancel := context.WithTimeout(s.base, 30*time.Second)
	defer cancel()
	_ = h.Session.Close(ctx)
	saved, err := s.d.Control.SaveProxy(ctx, h, req)
	if err != nil {
		// The session is closed now, but the calls are kept, so that the save can be tried again. The
		// state says that the proxy no longer runs.
		s.ctl.proxyClosed = true
		s.ctl.pmu.Unlock()
		localhttp.Fail(w, http.StatusBadRequest, text(err))
		return
	}
	if saved.Files == nil {
		saved.Files = []string{}
	}
	s.ctl.proxy, s.ctl.proxyClosed, s.ctl.saved = nil, false, &saved
	s.ctl.pmu.Unlock()
	reply(w, http.StatusOK, viewOf(nil, false, &saved))
}

// --- jobs: a run, or a Chrome recording ---

// beginJob takes the one slot, or says why it cannot. The caller must call the function that it returns
// when the work is over, even when the work failed. With restore, the state that was there before comes
// back, which is for a call that gives its answer at once and leaves nothing to look at.
func (s *Server) beginJob(kind string, restore bool) (ctx context.Context, end func(jobState, error), started jobState, refused string) {
	s.ctl.jmu.Lock()
	defer s.ctl.jmu.Unlock()
	switch {
	case s.ctl.closed:
		return nil, nil, jobState{}, "The studio is closing."
	case s.ctl.job.State == "running":
		return nil, nil, jobState{}, "Something is running already (" + s.ctl.job.Kind + "): wait for it to end."
	case s.ctl.editing > 0:
		return nil, nil, jobState{}, "The configuration is being changed: try again in a moment."
	}
	ctx, cancel := context.WithCancel(s.base)
	prev := s.ctl.job
	now := time.Now()
	s.ctl.job = jobState{Kind: kind, State: "running", StartedAt: &now}
	s.ctl.cancel = cancel
	s.ctl.jobs.Add(1)
	end = func(res jobState, err error) {
		defer s.ctl.jobs.Done()
		defer cancel()
		endAt := time.Now()
		s.ctl.jmu.Lock()
		defer s.ctl.jmu.Unlock()
		if restore {
			s.ctl.job = prev
			return
		}
		res.Kind, res.StartedAt, res.EndedAt = kind, &now, &endAt
		res.Summary = capText(res.Summary, maxJobText)
		res.State = "done"
		if err != nil {
			res.State, res.Error = "failed", text(err)
		}
		s.ctl.job = res
	}
	return ctx, end, s.ctl.job, ""
}

func (s *Server) startJob(w http.ResponseWriter, kind string, f func(ctx context.Context) (jobState, error)) {
	ctx, end, started, refused := s.beginJob(kind, false)
	if refused != "" {
		localhttp.Fail(w, http.StatusConflict, refused)
		return
	}
	go func() {
		res, err := f(ctx)
		end(res, err)
	}()
	reply(w, http.StatusAccepted, started)
}

// exclusive refuses a change of the configuration or of a screens file while a job runs, and keeps a job
// from starting while the change is made.
func (s *Server) exclusive(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s.ctl.jmu.Lock()
		if kind := s.ctl.job.Kind; s.ctl.job.State == "running" {
			s.ctl.jmu.Unlock()
			localhttp.Fail(w, http.StatusConflict, "A run is in progress ("+kind+"): make this change when it ends.")
			return
		}
		s.ctl.editing++
		s.ctl.jmu.Unlock()
		defer func() {
			s.ctl.jmu.Lock()
			s.ctl.editing--
			s.ctl.jmu.Unlock()
		}()
		next(w, r)
	}
}

func (s *Server) getRunStatus(w http.ResponseWriter, r *http.Request) {
	s.ctl.jmu.Lock()
	defer s.ctl.jmu.Unlock()
	j := s.ctl.job
	if j.State == "" {
		j.State = "idle"
	}
	reply(w, http.StatusOK, j)
}

func (s *Server) postRunStart(w http.ResponseWriter, r *http.Request) {
	var req RunRequest
	if s.d.Control.Run == nil {
		notHere(w)
		return
	}
	if !localhttp.Decode(w, r, &req, false, maxBody) {
		return
	}
	err := errors.Join(
		checkList("scenarios", req.Scenarios, func(id string) error { return idcheck.Scenario(id) }),
		checkList("suites", req.Suites, func(n string) error {
			if !scenario.SuiteName.MatchString(n) {
				return fmt.Errorf("the suite name %q must have lower-case letters, digits, and - only", n)
			}
			return nil
		}),
		optID("environment name", req.Env),
	)
	if err == nil && req.Retries != nil && (*req.Retries < 0 || *req.Retries > config.MaxRetries) {
		err = fmt.Errorf("retries is a number from 0 to %d", config.MaxRetries)
	}
	if err == nil && !req.All && len(req.Scenarios) == 0 && len(req.Suites) == 0 {
		err = errors.New("choose scenarios, suites, or all")
	}
	if err != nil {
		localhttp.Fail(w, http.StatusBadRequest, text(err))
		return
	}
	s.startJob(w, "run", func(ctx context.Context) (jobState, error) {
		res, err := s.d.Control.Run(ctx, req)
		return jobState{Passed: res.Passed, Code: res.Code, RunID: res.RunID, Summary: res.Summary}, err
	})
}

func (s *Server) postWebRecord(w http.ResponseWriter, r *http.Request) {
	var req WebRecordRequest
	if s.d.Control.WebRecord == nil {
		notHere(w)
		return
	}
	if !localhttp.Decode(w, r, &req, false, maxBody) {
		return
	}
	err := errors.Join(idcheck.Scenario(req.ID), optID("service name", req.Service), optID("auth profile name", req.As))
	if err == nil && (len(req.Open) > 512 || strings.ContainsAny(req.Open, "\r\n\x00")) {
		err = errors.New("open is a short path below the service")
	}
	if err != nil {
		localhttp.Fail(w, http.StatusBadRequest, text(err))
		return
	}
	s.startJob(w, "web-record", func(ctx context.Context) (jobState, error) {
		out, err := s.d.Control.WebRecord(ctx, req)
		return jobState{Passed: err == nil, Summary: out}, err
	})
}

func (s *Server) getCatalog(w http.ResponseWriter, r *http.Request) {
	if s.d.Control.Catalog == nil {
		notHere(w)
		return
	}
	cat, err := s.d.Control.Catalog()
	if err != nil {
		cat.Problem = text(err)
	}
	if cat.Scenarios == nil {
		cat.Scenarios = []CatalogScenario{}
	}
	for _, p := range []*[]string{&cat.Suites, &cat.Journeys, &cat.Specs, &cat.Envs} {
		if *p == nil {
			*p = []string{}
		}
	}
	reply(w, http.StatusOK, cat)
}

func (s *Server) postSmoke(w http.ResponseWriter, r *http.Request) {
	var req SmokeRequest
	if s.d.Control.Smoke == nil {
		notHere(w)
		return
	}
	if !localhttp.Decode(w, r, &req, false, maxBody) {
		return
	}
	err := optID("environment name", req.Env)
	if err == nil && req.MaxTime != "" {
		if d, perr := time.ParseDuration(req.MaxTime); perr != nil || d <= 0 || d > time.Minute {
			err = errors.New("maxTime is a duration such as 500ms or 2s, up to 1m")
		}
	}
	if err == nil {
		err = checkBaseURL(req.BaseURL)
	}
	if err == nil {
		err = s.checkSpec(req.Spec)
	}
	if err != nil {
		localhttp.Fail(w, http.StatusBadRequest, text(err))
		return
	}
	// A smoke run takes the slot of the jobs, so that it never runs beside a run on the same services. It
	// answers at once with its result, and leaves the state of the last job as it was.
	jctx, end, _, refused := s.beginJob("smoke", true)
	if refused != "" {
		localhttp.Fail(w, http.StatusConflict, refused)
		return
	}
	ctx, cancel := context.WithTimeout(jctx, smokeLimit)
	defer cancel()
	sum, err := s.d.Control.Smoke(ctx, req)
	end(jobState{}, err)
	if err != nil {
		localhttp.Fail(w, http.StatusBadRequest, text(err))
		return
	}
	if sum.Results == nil {
		sum.Results = []smoke.OpResult{}
	}
	reply(w, http.StatusOK, sum)
}

// checkBaseURL accepts an empty address, or an http or https address with a host.
func checkBaseURL(v string) error {
	if v == "" {
		return nil
	}
	if len(v) > 2048 {
		return errors.New("the address is too long")
	}
	u, err := url.Parse(v)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("the base URL must be an http or https address with a host, such as http://127.0.0.1:8080")
	}
	return nil
}

// checkSpec accepts an empty spec (the command looks for one), or exactly one of the specs that the
// catalog lists. A spec is read from the disk or the network, so the page may not name anything else.
func (s *Server) checkSpec(v string) error {
	if v == "" {
		return nil
	}
	if s.d.Control.Catalog != nil {
		if cat, _ := s.d.Control.Catalog(); slices.Contains(cat.Specs, v) {
			return nil
		}
	}
	return errors.New("the spec must be one that the catalog lists")
}

var applyPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*\.[A-Za-z0-9][A-Za-z0-9_-]*=[0-9]{1,3}$`)

func (s *Server) getRepair(w http.ResponseWriter, r *http.Request) {
	if s.d.Control.RepairList == nil {
		notHere(w)
		return
	}
	id := r.PathValue("runId")
	if err := idcheck.Check("run ID", id); err != nil {
		localhttp.Fail(w, http.StatusBadRequest, text(err))
		return
	}
	out, err := s.d.Control.RepairList(s.base, id)
	if err != nil {
		localhttp.Fail(w, http.StatusBadRequest, text(err))
		return
	}
	reply(w, http.StatusOK, struct {
		RunID  string `json:"runId"`
		Output string `json:"output"`
	}{id, capText(out, maxJobText)})
}

func (s *Server) postRepairApply(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Apply []string `json:"apply"`
	}
	if s.d.Control.RepairApply == nil {
		notHere(w)
		return
	}
	id := r.PathValue("runId")
	if err := idcheck.Check("run ID", id); err != nil {
		localhttp.Fail(w, http.StatusBadRequest, text(err))
		return
	}
	if !localhttp.Decode(w, r, &req, false, maxBody) {
		return
	}
	err := checkList("repairs", req.Apply, func(a string) error {
		if !applyPattern.MatchString(a) {
			return fmt.Errorf("%q must look like Board.card=1", a)
		}
		return nil
	})
	if err == nil && len(req.Apply) == 0 {
		err = errors.New("choose at least one repair")
	}
	if err != nil {
		localhttp.Fail(w, http.StatusBadRequest, text(err))
		return
	}
	// A repair rewrites a screens file, so the route is exclusive: it waits for a run that may be reading it.
	out, err := s.d.Control.RepairApply(s.base, id, req.Apply)
	if err != nil {
		localhttp.Fail(w, http.StatusBadRequest, text(err))
		return
	}
	reply(w, http.StatusOK, struct {
		RunID   string `json:"runId"`
		Applied bool   `json:"applied"`
		Output  string `json:"output"`
	}{id, true, capText(out, maxJobText)})
}

func (s *Server) postReproExport(w http.ResponseWriter, r *http.Request) {
	var req struct {
		RunID      string `json:"runId"`
		ScenarioID string `json:"scenarioId,omitempty"`
	}
	if s.d.Control.ReproExport == nil {
		notHere(w)
		return
	}
	if !localhttp.Decode(w, r, &req, false, maxBody) {
		return
	}
	if err := errors.Join(idcheck.Check("run ID", req.RunID), optID("scenario ID", req.ScenarioID)); err != nil {
		localhttp.Fail(w, http.StatusBadRequest, text(err))
		return
	}
	b, err := s.d.Control.ReproExport(s.base, req.RunID, req.ScenarioID)
	if err != nil {
		localhttp.Fail(w, http.StatusBadRequest, text(err))
		return
	}
	reply(w, http.StatusOK, struct {
		Name string `json:"name"`
		Size int    `json:"size"`
		Data []byte `json:"data"`
	}{b.Name, len(b.Data), b.Data})
}

// --- reports ---

// RunRow is a run of .semar/runs, as the Reports tab lists it.
type RunRow struct {
	ID          string         `json:"id"`
	Env         string         `json:"env,omitempty"`
	Purpose     string         `json:"purpose,omitempty"`
	StartedAt   *time.Time     `json:"startedAt,omitempty"`
	EndedAt     *time.Time     `json:"endedAt,omitempty"`
	Builds      []string       `json:"builds"`
	Outcomes    map[string]int `json:"outcomes"`
	Total       int            `json:"total"`
	HasHTML     bool           `json:"hasHtml"`
	Interrupted bool           `json:"interrupted,omitempty"`
}

// openRuns opens .semar/runs of the repository as a root, so that nothing below it can leave it.
func (s *Server) openRuns() (*os.Root, error) {
	return os.OpenRoot(filepath.Join(s.d.Repo, ".semar", "runs"))
}

// readIn reads a regular file below root, at most limit bytes.
func readIn(root *os.Root, name string, limit int64) ([]byte, error) {
	f, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, fs.ErrInvalid
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, errors.New("the file is too large")
	}
	return data, nil
}

func hasFile(root *os.Root, name string) bool {
	st, err := root.Lstat(name)
	return err == nil && st.Mode().IsRegular()
}

func (s *Server) runRow(root *os.Root, id string) RunRow {
	row := RunRow{ID: id, Builds: []string{}, Outcomes: map[string]int{}, HasHTML: hasFile(root, path.Join(id, "report.html"))}
	data, err := readIn(root, path.Join(id, "run.json"), maxRunFile)
	if err != nil {
		row.Interrupted = true
		return row
	}
	var run domain.Run
	if err := json.Unmarshal(data, &run); err != nil {
		row.Interrupted = true
		return row
	}
	row.Env, row.Purpose = run.Environment, run.Purpose
	if !run.StartedAt.IsZero() {
		t := run.StartedAt
		row.StartedAt = &t
	}
	if !run.EndedAt.IsZero() {
		t := run.EndedAt
		row.EndedAt = &t
	}
	for _, b := range run.BuildsEnd {
		c := b.Commit
		if len(c) > 12 {
			c = c[:12]
		}
		row.Builds = append(row.Builds, b.Service+"@"+c)
	}
	for _, res := range run.Results {
		row.Outcomes[string(res.Outcome)]++
		row.Total++
	}
	return row
}

func (s *Server) getRuns(w http.ResponseWriter, r *http.Request) {
	out := struct {
		Runs []RunRow `json:"runs"`
	}{Runs: []RunRow{}}
	root, err := s.openRuns()
	if err != nil {
		reply(w, http.StatusOK, out)
		return
	}
	defer root.Close()
	dir, err := root.Open(".")
	if err != nil {
		reply(w, http.StatusOK, out)
		return
	}
	names, _ := dir.Readdirnames(-1)
	dir.Close()
	var ids []string
	for _, n := range names {
		if idcheck.Check("run ID", n) != nil {
			continue
		}
		if st, err := root.Lstat(n); err == nil && st.IsDir() {
			ids = append(ids, n)
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(ids)))
	ids = ids[:min(len(ids), maxRunRows)]
	for _, id := range ids {
		out.Runs = append(out.Runs, s.runRow(root, id))
	}
	reply(w, http.StatusOK, out)
}

// runRoot checks a run ID from the path and opens the runs directory.
func (s *Server) runRoot(w http.ResponseWriter, r *http.Request) (*os.Root, string, bool) {
	id := r.PathValue("runId")
	if err := idcheck.Check("run ID", id); err != nil {
		localhttp.Fail(w, http.StatusBadRequest, text(err))
		return nil, "", false
	}
	root, err := s.openRuns()
	if err != nil {
		localhttp.Fail(w, http.StatusNotFound, "There is no such run.")
		return nil, "", false
	}
	if st, err := root.Lstat(id); err != nil || !st.IsDir() {
		root.Close()
		localhttp.Fail(w, http.StatusNotFound, "There is no such run.")
		return nil, "", false
	}
	return root, id, true
}

func (s *Server) getRunSummary(w http.ResponseWriter, r *http.Request) {
	root, id, ok := s.runRoot(w, r)
	if !ok {
		return
	}
	defer root.Close()
	md, _ := readIn(root, path.Join(id, "summary.md"), maxSummary)
	reply(w, http.StatusOK, struct {
		Run     RunRow `json:"run"`
		Summary string `json:"summary"`
	}{s.runRow(root, id), string(md)})
}

// getRunReport gives the report of a run. The page fetches it with its token and puts it in an iframe
// with sandbox="" and srcdoc, so that the report runs no script and the token is in no address.
func (s *Server) getRunReport(w http.ResponseWriter, r *http.Request) {
	root, id, ok := s.runRoot(w, r)
	if !ok {
		return
	}
	defer root.Close()
	data, err := readIn(root, path.Join(id, "report.html"), maxRunFile)
	if err != nil {
		localhttp.Fail(w, http.StatusNotFound, "This run has no report.html.")
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write(data)
}

// postReportTicket makes a one-use address for the report of a run. A frame cannot send the token, and the
// token must stay out of every address, so the page asks for a ticket with its token and gives the frame the
// address of the ticket: it opens once, within a minute, and shows only this report.
func (s *Server) postReportTicket(w http.ResponseWriter, r *http.Request) {
	var none struct{}
	if !localhttp.Decode(w, r, &none, true, maxBody) {
		return
	}
	root, id, ok := s.runRoot(w, r)
	if !ok {
		return
	}
	defer root.Close()
	if !hasFile(root, path.Join(id, "report.html")) {
		localhttp.Fail(w, http.StatusNotFound, "This run has no report.html.")
		return
	}
	ticket, err := localhttp.NewToken()
	if err != nil {
		localhttp.Fail(w, http.StatusInternalServerError, "The address of the report could not be made.")
		return
	}
	now := time.Now()
	s.ctl.tmu.Lock()
	if s.ctl.tickets == nil {
		s.ctl.tickets = map[string]reportTicket{}
	}
	for k, t := range s.ctl.tickets {
		if now.After(t.expires) {
			delete(s.ctl.tickets, k)
		}
	}
	if len(s.ctl.tickets) >= maxTickets {
		s.ctl.tmu.Unlock()
		localhttp.Fail(w, http.StatusTooManyRequests, "Too many reports are waiting to open: try again in a moment.")
		return
	}
	s.ctl.tickets[ticket] = reportTicket{runID: id, expires: now.Add(ticketTTL)}
	s.ctl.tmu.Unlock()
	reply(w, http.StatusOK, struct {
		URL string `json:"url"`
	}{"/report/" + ticket})
}

// serveReport answers a ticket with the report, once. It has no token: the ticket is the right to open one
// report, and the answer carries a policy of its own that allows styles and nothing that runs.
func (s *Server) serveReport(w http.ResponseWriter, r *http.Request) {
	ticket := r.PathValue("ticket")
	s.ctl.tmu.Lock()
	t, ok := s.ctl.tickets[ticket]
	delete(s.ctl.tickets, ticket)
	s.ctl.tmu.Unlock()
	if !ok || time.Now().After(t.expires) {
		http.Error(w, "This address has been used or has expired. Open the report again from the Reports tab.", http.StatusNotFound)
		return
	}
	root, err := s.openRuns()
	if err != nil {
		http.Error(w, "There is no such run.", http.StatusNotFound)
		return
	}
	defer root.Close()
	data, err := readIn(root, path.Join(t.runID, "report.html"), maxRunFile)
	if err != nil {
		http.Error(w, "This run has no report.html.", http.StatusNotFound)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Content-Security-Policy", reportCSP)
	h.Set("X-Frame-Options", "SAMEORIGIN")
	_, _ = w.Write(data)
}

// validTab is a tab that a page can open on.
func validTab(t string) bool {
	return slices.Contains([]string{"setup", "record", "run", "reports"}, t)
}

// controlIndex is the page of the recorder with the script of the control center in front of the others,
// so that it reads the token from the address before app.js removes it. The page of a studio with no
// control center never names the script.
func controlIndex(w http.ResponseWriter, r *http.Request) {
	data, err := ui.ReadFile("ui/index.html")
	if err != nil {
		http.Error(w, "The page is missing from this build.", http.StatusInternalServerError)
		return
	}
	const marker = `<script src="live.js"`
	page := strings.Replace(string(data), marker, `<script src="control.js" defer="defer"></script>
`+marker, 1)
	w.Header().Set("Content-Type", contentTypes[".html"])
	_, _ = w.Write([]byte(page))
}
