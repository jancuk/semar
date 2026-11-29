// Package workflowmcp provides MCP tool definitions and handlers for Semar's closed-loop
// workflow operations: doctor, status, run, locator repair, and service initialization.
package workflowmcp

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/jancuk/semar/internal/mcp"
	"github.com/jancuk/semar/internal/mcpkit"
)

var envVarNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// DoctorInput is the input for semar_doctor.
type DoctorInput struct {
	Env string `json:"env,omitempty"`
}

// DoctorCheck is one readiness check returned by semar_doctor.
type DoctorCheck struct {
	Category string `json:"category"`
	State    string `json:"state"`
	Message  string `json:"message"`
	Fix      string `json:"fix,omitempty"`
}

// DoctorOutput is the structured output of semar_doctor.
type DoctorOutput struct {
	Dir     string        `json:"dir"`
	Env     string        `json:"env,omitempty"`
	Ready   bool          `json:"ready"`
	Missing int           `json:"missing"`
	Checks  []DoctorCheck `json:"checks"`
}

// StatusInput is the input for semar_status.
type StatusInput struct {
	Env     string   `json:"env,omitempty"`
	Tickets []string `json:"tickets,omitempty"`
	All     bool     `json:"all,omitempty"`
	Run     string   `json:"run,omitempty"`
}

// StatusOutput is the structured output of semar_status.
type StatusOutput struct {
	Ship       bool   `json:"ship"`
	Code       int    `json:"code"`
	Failing    int    `json:"failing"`
	Open       int    `json:"open"`
	Deferred   int    `json:"deferred"`
	ShipReason string `json:"shipReason,omitempty"`
	Summary    string `json:"summary"`
}

// RunInput is the input for semar_run.
type RunInput struct {
	Scenarios []string `json:"scenarios,omitempty"`
	Suites    []string `json:"suites,omitempty"`
	All       bool     `json:"all,omitempty"`
	Env       string   `json:"env,omitempty"`
	Retries   *int     `json:"retries,omitempty"`
	Builds    []string `json:"builds,omitempty"`
}

// RunOutput is the structured output of semar_run.
type RunOutput struct {
	Passed     bool   `json:"passed"`
	Code       int    `json:"code"`
	ReportPath string `json:"reportPath,omitempty"`
	Summary    string `json:"summary"`
}

// RepairInput is the input for semar_repair_locator.
type RepairInput struct {
	RunID string   `json:"runId,omitempty"`
	Apply []string `json:"apply,omitempty"`
}

// RepairOutput is the structured output of semar_repair_locator.
type RepairOutput struct {
	RunID   string `json:"runId"`
	Applied bool   `json:"applied"`
	Output  string `json:"output"`
}

// InitServiceInput is the input for semar_init_service.
type InitServiceInput struct {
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

// InitServiceOutput is the structured output of semar_init_service.
type InitServiceOutput struct {
	Path    string `json:"path"`
	Created bool   `json:"created"`
	Service string `json:"service"`
	Message string `json:"message"`
}

// Backend executes the underlying Semar workflow operations.
type Backend interface {
	Doctor(ctx context.Context, in DoctorInput) (DoctorOutput, error)
	Status(ctx context.Context, in StatusInput) (StatusOutput, error)
	Run(ctx context.Context, in RunInput) (RunOutput, error)
	RepairLocator(ctx context.Context, in RepairInput) (RepairOutput, error)
	InitService(ctx context.Context, in InitServiceInput) (InitServiceOutput, error)
}

// Options configures a workflow MCP Manager.
type Options struct {
	Backend Backend
	Guard   mcpkit.Guard
	Scrub   *mcpkit.Scrubber
}

// Manager exposes the workflow MCP tools backed by a Backend.
type Manager struct {
	o Options
}

// New creates a workflow MCP Manager.
func New(o Options) *Manager {
	if o.Scrub == nil {
		o.Scrub = mcpkit.NewScrubber(nil)
	}
	return &Manager{o: o}
}

func (m *Manager) scrub(s string) string {
	if m.o.Scrub == nil {
		return s
	}
	return m.o.Scrub.Text(s)
}

func (m *Manager) textJSON(v any) (mcp.Result, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return mcp.Result{}, fmt.Errorf("the result could not be encoded: %w", err)
	}
	return mcp.TextResult(m.scrub(string(b))), nil
}

// Tools returns the 5 closed-loop workflow tools.
func (m *Manager) Tools() []mcp.Tool {
	return []mcp.Tool{
		m.doctorTool(),
		m.statusTool(),
		m.runTool(),
		m.repairLocatorTool(),
		m.initServiceTool(),
	}
}

func (m *Manager) doctorTool() mcp.Tool {
	return mcp.Tool{
		Name:        "semar_doctor",
		Title:       "Check Semar readiness",
		Description: "Audit this machine and repository for Semar readiness across configuration, secrets, services, browser, and Android. Read-only: never downloads or mutates files.",
		Input: mcp.Object(map[string]mcp.Schema{
			"env": mcp.String("Optional environment name from .semar/semar.yaml to audit."),
		}),
		Annotations: mcp.Annotations{Title: "Check Semar readiness", ReadOnly: mcp.BoolPtr(true), OpenWorld: mcp.BoolPtr(false)},
		Surface:     string(mcpkit.SurfaceWorkflow),
		Write:       false,
		Handler: func(ctx context.Context, call mcp.Call) (mcp.Result, error) {
			var in DoctorInput
			if err := mcp.DecodeArgs(call.Args, &in); err != nil {
				return mcp.Result{}, err
			}
			out, err := m.o.Backend.Doctor(ctx, in)
			if err != nil {
				return mcp.ErrorResult(m.scrub(err.Error())), nil
			}
			if out.Checks == nil {
				out.Checks = []DoctorCheck{}
			}
			return m.textJSON(out)
		},
	}
}

func (m *Manager) statusTool() mcp.Tool {
	return mcp.Tool{
		Name:        "semar_status",
		Title:       "Show use-case ledger status",
		Description: "Return the Semar use-case ledger status, including whether the change is ready to ship, counts of failing/open/deferred use cases, and the formatted status summary.",
		Input: mcp.Object(map[string]mcp.Schema{
			"env":     mcp.String("Environment name whose builds count."),
			"tickets": mcp.Array("Optional list of ticket IDs to filter by.", mcp.String("Ticket ID.")),
			"all":     mcp.Bool("Show every use case in the repository, not only those of the current git change."),
			"run":     mcp.String("Optional run ID to read results from."),
		}),
		Annotations: mcp.Annotations{Title: "Show use-case ledger status", ReadOnly: mcp.BoolPtr(true), OpenWorld: mcp.BoolPtr(false)},
		Surface:     string(mcpkit.SurfaceWorkflow),
		Write:       false,
		Handler: func(ctx context.Context, call mcp.Call) (mcp.Result, error) {
			var in StatusInput
			if err := mcp.DecodeArgs(call.Args, &in); err != nil {
				return mcp.Result{}, err
			}
			out, err := m.o.Backend.Status(ctx, in)
			if err != nil {
				return mcp.ErrorResult(m.scrub(err.Error())), nil
			}
			return m.textJSON(out)
		},
	}
}

func (m *Manager) runTool() mcp.Tool {
	return mcp.Tool{
		Name:        "semar_run",
		Title:       "Run Semar tests",
		Description: "Execute Semar scenarios, suites, or change tests non-interactively and return the deterministic pass/fail verdict, exit code, report path, and summary. Refused in observe/production/read-only mode.",
		Input: mcp.Object(map[string]mcp.Schema{
			"scenarios": mcp.Array("Scenario IDs to run.", mcp.String("Scenario ID.")),
			"suites":    mcp.Array("Suite names to run.", mcp.String("Suite name.")),
			"all":       mcp.Bool("Run every scenario and critical journey."),
			"env":       mcp.String("Environment name to run against."),
			"retries":   mcp.Int("Retries for failed or inconclusive scenarios (0 to 5).").With("minimum", 0).With("maximum", 5),
			"builds":    mcp.Array("Declared builds as <commit> or <service>=<commit>.", mcp.String("Build ref.")),
		}),
		Annotations: mcp.Annotations{Title: "Run Semar tests", ReadOnly: mcp.BoolPtr(false), OpenWorld: mcp.BoolPtr(false)},
		Surface:     string(mcpkit.SurfaceWorkflow),
		Write:       true,
		Handler: func(ctx context.Context, call mcp.Call) (mcp.Result, error) {
			if err := m.o.Guard.Allow(mcpkit.SurfaceWorkflow, true); err != nil {
				return mcp.ErrorResult(m.scrub(err.Error())), nil
			}
			var in RunInput
			if err := mcp.DecodeArgs(call.Args, &in); err != nil {
				return mcp.Result{}, err
			}
			if in.Retries != nil && (*in.Retries < 0 || *in.Retries > 5) {
				return mcp.ErrorResult("retries must be between 0 and 5"), nil
			}
			out, err := m.o.Backend.Run(ctx, in)
			if err != nil {
				return mcp.ErrorResult(m.scrub(err.Error())), nil
			}
			return m.textJSON(out)
		},
	}
}

func (m *Manager) repairLocatorTool() mcp.Tool {
	return mcp.Tool{
		Name:        "semar_repair_locator",
		Title:       "Inspect or repair UI locators",
		Description: "Inspect missing UI elements and candidate replacement locators from a run (default: latest). Pass apply entries like Screen.element=1 to rewrite the screens file; applying changes is refused in observe/production/read-only mode.",
		Input: mcp.Object(map[string]mcp.Schema{
			"runId": mcp.String("Run ID to inspect, or 'latest' (default)."),
			"apply": mcp.Array("Optional candidate repairs to apply, formatted as <screen>.<element>=<n>.", mcp.String("Repair selector such as Board.card=1.")),
		}),
		Annotations: mcp.Annotations{Title: "Inspect or repair UI locators", ReadOnly: mcp.BoolPtr(false), OpenWorld: mcp.BoolPtr(false)},
		Surface:     string(mcpkit.SurfaceWorkflow),
		Write:       false, // Read-only inspection is allowed in observe mode; apply enforces Guard explicitly below.
		Handler: func(ctx context.Context, call mcp.Call) (mcp.Result, error) {
			var in RepairInput
			if err := mcp.DecodeArgs(call.Args, &in); err != nil {
				return mcp.Result{}, err
			}
			if strings.TrimSpace(in.RunID) == "" {
				in.RunID = "latest"
			}
			if len(in.Apply) > 0 {
				if err := m.o.Guard.Allow(mcpkit.SurfaceWorkflow, true); err != nil {
					return mcp.ErrorResult(m.scrub(err.Error())), nil
				}
			}
			out, err := m.o.Backend.RepairLocator(ctx, in)
			if err != nil {
				return mcp.ErrorResult(m.scrub(err.Error())), nil
			}
			return m.textJSON(out)
		},
	}
}

func (m *Manager) initServiceTool() mcp.Tool {
	return mcp.Tool{
		Name:        "semar_init_service",
		Title:       "Initialize or add a Semar service",
		Description: "Add or initialize a backend, web, or Android service in .semar/semar.yaml without overwriting comments or existing settings. Never pass raw secret values; pass only an environment variable name in tokenEnv.",
		Input: mcp.Object(map[string]mcp.Schema{
			"name":           mcp.String("Service name (e.g. api, web, app)."),
			"env":            mcp.String("Target environment name (default: the only environment, or uat in a new file)."),
			"baseUrl":        mcp.String("Base HTTP/HTTPS URL of the service (e.g. http://localhost:8080)."),
			"webStart":       mcp.String("Starting path for a web service (e.g. / or /dashboard)."),
			"androidPackage": mcp.String("Android application ID (e.g. com.example.shop)."),
			"androidApk":     mcp.String("Path to the Android APK to install before runs."),
			"androidReset":   mcp.Enum("Android reset mode before each scenario.", "restart", "clear", "none"),
			"authProfile":    mcp.String("Auth profile name to associate with this service."),
			"tokenEnv":       mcp.String("Environment variable name holding the auth token (never the secret value itself)."),
			"noToken":        mcp.Bool("Create the auth profile without an API token (e.g. browser-only login)."),
		}).Required("name"),
		Annotations: mcp.Annotations{Title: "Initialize or add a Semar service", ReadOnly: mcp.BoolPtr(false), OpenWorld: mcp.BoolPtr(false)},
		Surface:     string(mcpkit.SurfaceWorkflow),
		Write:       true,
		Handler: func(ctx context.Context, call mcp.Call) (mcp.Result, error) {
			if err := m.o.Guard.Allow(mcpkit.SurfaceWorkflow, true); err != nil {
				return mcp.ErrorResult(m.scrub(err.Error())), nil
			}
			var in InitServiceInput
			if err := mcp.DecodeArgs(call.Args, &in); err != nil {
				return mcp.Result{}, err
			}
			in.Name = strings.TrimSpace(in.Name)
			if in.Name == "" {
				return mcp.ErrorResult("name is required"), nil
			}
			if in.TokenEnv != "" && !envVarNamePattern.MatchString(in.TokenEnv) {
				return mcp.ErrorResult("tokenEnv must be an environment variable name (e.g. API_TOKEN), never a raw secret value"), nil
			}
			if in.TokenEnv != "" && in.NoToken {
				return mcp.ErrorResult("tokenEnv and noToken cannot both be set"), nil
			}
			if (in.AndroidAPK != "" || in.AndroidReset != "") && in.AndroidPackage == "" {
				return mcp.ErrorResult("androidPackage is required when androidApk or androidReset is set"), nil
			}
			if in.BaseURL == "" && in.AndroidPackage == "" {
				return mcp.ErrorResult("baseUrl or androidPackage is required"), nil
			}
			out, err := m.o.Backend.InitService(ctx, in)
			if err != nil {
				return mcp.ErrorResult(m.scrub(err.Error())), nil
			}
			return m.textJSON(out)
		},
	}
}
