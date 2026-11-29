package workflowmcp_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/jancuk/semar/internal/mcp"
	"github.com/jancuk/semar/internal/mcpkit"
	"github.com/jancuk/semar/internal/workflowmcp"
)

type fakeBackend struct {
	doctorOut workflowmcp.DoctorOutput
	doctorErr error
	doctorIn  workflowmcp.DoctorInput

	statusOut workflowmcp.StatusOutput
	statusErr error
	statusIn  workflowmcp.StatusInput

	runOut workflowmcp.RunOutput
	runErr error
	runIn  workflowmcp.RunInput
	runHit bool

	repairOut workflowmcp.RepairOutput
	repairErr error
	repairIn  workflowmcp.RepairInput
	repairHit bool

	initOut workflowmcp.InitServiceOutput
	initErr error
	initIn  workflowmcp.InitServiceInput
	initHit bool
}

func (f *fakeBackend) Doctor(_ context.Context, in workflowmcp.DoctorInput) (workflowmcp.DoctorOutput, error) {
	f.doctorIn = in
	return f.doctorOut, f.doctorErr
}

func (f *fakeBackend) Status(_ context.Context, in workflowmcp.StatusInput) (workflowmcp.StatusOutput, error) {
	f.statusIn = in
	return f.statusOut, f.statusErr
}

func (f *fakeBackend) Run(_ context.Context, in workflowmcp.RunInput) (workflowmcp.RunOutput, error) {
	f.runHit = true
	f.runIn = in
	return f.runOut, f.runErr
}

func (f *fakeBackend) RepairLocator(_ context.Context, in workflowmcp.RepairInput) (workflowmcp.RepairOutput, error) {
	f.repairHit = true
	f.repairIn = in
	return f.repairOut, f.repairErr
}

func (f *fakeBackend) InitService(_ context.Context, in workflowmcp.InitServiceInput) (workflowmcp.InitServiceOutput, error) {
	f.initHit = true
	f.initIn = in
	return f.initOut, f.initErr
}

func findTool(t *testing.T, tools []mcp.Tool, name string) mcp.Tool {
	t.Helper()
	for _, tool := range tools {
		if tool.Name == name {
			return tool
		}
	}
	t.Fatalf("tool %q not found", name)
	return mcp.Tool{}
}

func callWithGuard(t *testing.T, g mcpkit.Guard, tool mcp.Tool, args map[string]any) mcp.Result {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	h := g.Middleware()(tool, tool.Handler)
	res, err := h(context.Background(), mcp.Call{Name: tool.Name, Args: raw})
	if err != nil {
		t.Fatalf("tool %s returned protocol error: %v", tool.Name, err)
	}
	return res
}

func resultText(res mcp.Result) string {
	var b strings.Builder
	for _, c := range res.Content {
		b.WriteString(c.Text)
	}
	return b.String()
}

func TestWorkflowToolsHavePortableSchemas(t *testing.T) {
	m := workflowmcp.New(workflowmcp.Options{Backend: &fakeBackend{}})
	tools := m.Tools()
	if len(tools) != 5 {
		t.Fatalf("got %d tools, want 5", len(tools))
	}
	for _, tool := range tools {
		if tool.Surface != string(mcpkit.SurfaceWorkflow) {
			t.Errorf("%s: surface = %q, want workflow", tool.Name, tool.Surface)
		}
		if err := mcp.ValidatePortableSchema(tool.Input); err != nil {
			t.Errorf("%s: schema not portable: %v", tool.Name, err)
		}
	}
}

func TestObserveModeGuardAndRepairLocatorSplit(t *testing.T) {
	fb := &fakeBackend{
		doctorOut: workflowmcp.DoctorOutput{Dir: ".", Ready: true},
		statusOut: workflowmcp.StatusOutput{Ship: true, Summary: "ok"},
		repairOut: workflowmcp.RepairOutput{RunID: "latest", Applied: false, Output: "1 miss"},
	}
	g := mcpkit.Guard{Observe: true, Reason: "the environment is production"}
	m := workflowmcp.New(workflowmcp.Options{Backend: fb, Guard: g})
	tools := m.Tools()

	// Read-only tools succeed in observe mode.
	if res := callWithGuard(t, g, findTool(t, tools, "semar_doctor"), map[string]any{}); res.IsError {
		t.Errorf("semar_doctor failed in observe mode: %s", resultText(res))
	}
	if res := callWithGuard(t, g, findTool(t, tools, "semar_status"), map[string]any{"all": true}); res.IsError {
		t.Errorf("semar_status failed in observe mode: %s", resultText(res))
	}
	// semar_repair_locator without apply is read-only and succeeds in observe mode.
	if res := callWithGuard(t, g, findTool(t, tools, "semar_repair_locator"), map[string]any{}); res.IsError {
		t.Errorf("semar_repair_locator inspect failed in observe mode: %s", resultText(res))
	}
	if fb.repairIn.RunID != "latest" {
		t.Errorf("default runId = %q, want latest", fb.repairIn.RunID)
	}

	// semar_repair_locator WITH apply is refused in observe mode.
	fb.repairHit = false
	res := callWithGuard(t, g, findTool(t, tools, "semar_repair_locator"), map[string]any{
		"runId": "r-1",
		"apply": []string{"Board.card=1"},
	})
	if !res.IsError || !strings.Contains(resultText(res), "production") || fb.repairHit {
		t.Errorf("semar_repair_locator apply in observe mode: isErr=%v hit=%v text=%q", res.IsError, fb.repairHit, resultText(res))
	}

	// Write tools are refused by Guard middleware.
	for _, name := range []string{"semar_run", "semar_init_service"} {
		res := callWithGuard(t, g, findTool(t, tools, name), map[string]any{"name": "api", "baseUrl": "http://localhost:8080"})
		if !res.IsError || !strings.Contains(resultText(res), "production") {
			t.Errorf("%s in observe mode: isErr=%v text=%q", name, res.IsError, resultText(res))
		}
	}
	if fb.runHit || fb.initHit {
		t.Errorf("write backend called in observe mode: runHit=%v initHit=%v", fb.runHit, fb.initHit)
	}
}

func TestDirectHandlerGuardRefusesWriteToolsWithoutMiddleware(t *testing.T) {
	fb := &fakeBackend{}
	g := mcpkit.Guard{Observe: true, Reason: "the environment is production"}
	m := workflowmcp.New(workflowmcp.Options{Backend: fb, Guard: g})
	tools := m.Tools()

	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{"semar_run", map[string]any{"all": true}},
		{"semar_init_service", map[string]any{"name": "api", "baseUrl": "http://localhost:8080"}},
		{"semar_repair_locator", map[string]any{"runId": "latest", "apply": []string{"Home.btn=1"}}},
	} {
		tool := findTool(t, tools, tc.name)
		raw, err := json.Marshal(tc.args)
		if err != nil {
			t.Fatal(err)
		}
		// Invoke Handler directly WITHOUT Guard.Middleware() to verify defense-in-depth.
		res, err := tool.Handler(context.Background(), mcp.Call{Name: tool.Name, Args: raw})
		if err != nil {
			t.Fatalf("%s returned protocol error: %v", tc.name, err)
		}
		if !res.IsError || !strings.Contains(resultText(res), "production") {
			t.Errorf("%s direct call in observe mode: isErr=%v text=%q", tc.name, res.IsError, resultText(res))
		}
	}
	if fb.runHit || fb.initHit || fb.repairHit {
		t.Errorf("backend called despite Guard{Observe:true}: run=%v init=%v repair=%v", fb.runHit, fb.initHit, fb.repairHit)
	}
}

func TestWorkflowOutputsAndErrorsAreScrubbed(t *testing.T) {
	secret := "super-secret-token-9999"
	scrub := mcpkit.NewScrubber(nil, secret)
	fb := &fakeBackend{
		statusOut: workflowmcp.StatusOutput{Summary: "leaked " + secret},
		doctorErr: errors.New("failed with " + secret),
	}
	m := workflowmcp.New(workflowmcp.Options{Backend: fb, Scrub: scrub})
	tools := m.Tools()

	res := callWithGuard(t, mcpkit.Guard{}, findTool(t, tools, "semar_status"), map[string]any{})
	if strings.Contains(resultText(res), secret) {
		t.Errorf("semar_status leaked secret: %s", resultText(res))
	}
	res = callWithGuard(t, mcpkit.Guard{}, findTool(t, tools, "semar_doctor"), map[string]any{})
	if !res.IsError || strings.Contains(resultText(res), secret) {
		t.Errorf("semar_doctor error leaked secret: %s", resultText(res))
	}
}

func TestInitServiceValidation(t *testing.T) {
	fb := &fakeBackend{
		initOut: workflowmcp.InitServiceOutput{Path: ".semar/semar.yaml", Service: "api", Created: true},
	}
	m := workflowmcp.New(workflowmcp.Options{Backend: fb})
	tool := findTool(t, m.Tools(), "semar_init_service")

	// Reject raw secret in tokenEnv.
	res := callWithGuard(t, mcpkit.Guard{}, tool, map[string]any{
		"name":     "api",
		"baseUrl":  "http://localhost:8080",
		"tokenEnv": "Bearer sk-123456",
	})
	if !res.IsError || fb.initHit {
		t.Errorf("expected raw secret rejection, got isErr=%v hit=%v text=%q", res.IsError, fb.initHit, resultText(res))
	}

	// Reject missing baseUrl and androidPackage.
	res = callWithGuard(t, mcpkit.Guard{}, tool, map[string]any{"name": "api"})
	if !res.IsError || fb.initHit {
		t.Errorf("expected missing target rejection, got isErr=%v hit=%v", res.IsError, fb.initHit)
	}

	// Valid call succeeds.
	res = callWithGuard(t, mcpkit.Guard{}, tool, map[string]any{
		"name":        "api",
		"baseUrl":     "http://localhost:8080",
		"authProfile": "default",
		"tokenEnv":    "API_TOKEN",
	})
	if res.IsError || !fb.initHit {
		t.Errorf("valid init_service failed: isErr=%v text=%q", res.IsError, resultText(res))
	}
}
