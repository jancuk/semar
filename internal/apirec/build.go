package apirec

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"

	yaml "go.yaml.in/yaml/v4"

	"github.com/jancuk/semar/internal/domain"
	"github.com/jancuk/semar/internal/fixture"
	"github.com/jancuk/semar/internal/idcheck"
	"github.com/jancuk/semar/internal/scenario"
	"github.com/jancuk/semar/internal/script"
)

// ScenarioOptions controls how captured API exchanges become a scenario + script.
type ScenarioOptions struct {
	ID          domain.ScenarioID
	Ticket      string
	Title       string
	Service     string
	AuthProfile string
}

// BuiltScenario holds the validated scenario, script, and rendered Gherkin bytes.
type BuiltScenario struct {
	Scenario     domain.Scenario
	Script       domain.Script
	FeatureBytes []byte
}

// FixtureOptions controls how captured API exchanges become a fixture file.
type FixtureOptions struct {
	ID          domain.FixtureID
	Description string
	Owner       string
	Service     string
	AuthProfile string
}

// BuildScenario converts the session's captured entries into a validated Scenario, Script, and .feature file.
func (s *Session) BuildScenario(opts ScenarioOptions) (BuiltScenario, error) {
	return BuildScenarioFromEntries(s.Entries(), opts)
}

// BuildScenarioFromEntries converts entries into a validated Scenario, Script, and .feature file.
func BuildScenarioFromEntries(entries []Entry, opts ScenarioOptions) (BuiltScenario, error) {
	entries = filterReplayable(entries)
	if len(entries) == 0 {
		return BuiltScenario{}, errors.New("no replayable API requests were captured")
	}
	if err := idcheck.Scenario(string(opts.ID)); err != nil {
		return BuiltScenario{}, err
	}
	ticket := opts.Ticket
	if ticket == "" {
		ticket = string(opts.ID)
	}
	if err := idcheck.Check("ticket", ticket); err != nil {
		return BuiltScenario{}, err
	}
	service := opts.Service
	if service == "" {
		service = "api"
	}
	title := strings.TrimSpace(opts.Title)
	if title == "" {
		title = fmt.Sprintf("Recorded API flow %s", opts.ID)
	}

	// Track captured IDs from 200/201 responses so later steps can reference {{<var>}}.
	type capturedVar struct {
		stepIdx  int
		varName  string
		jsonPath string
		rawVal   string
	}
	var candidates []capturedVar
	for i, e := range entries {
		if e.Status == http.StatusCreated || e.Status == http.StatusOK {
			if val, jp, ok := extractIDFromJSON(e.RespJSON); ok && val != "" {
				candidates = append(candidates, capturedVar{
					stepIdx:  i,
					varName:  fmt.Sprintf("step%d_id", i+1),
					jsonPath: jp,
					rawVal:   val,
				})
			}
		}
	}

	usedCaptures := map[int]domain.Capture{}
	steps := make([]domain.Step, 0, len(entries))
	scriptSteps := make([]domain.ScriptStep, 0, len(entries))

	for i, e := range entries {
		stepID := domain.StepID(fmt.Sprintf("step-%d", i+1))
		reqPath := e.Path
		hintPath := e.Path
		for _, c := range candidates {
			if c.stepIdx < i {
				if nextReq, changed := replacePathSegment(reqPath, c.rawVal, "{{"+c.varName+"}}"); changed {
					reqPath = nextReq
					hintPath, _ = replacePathSegment(hintPath, c.rawVal, "{"+c.varName+"}")
					usedCaptures[c.stepIdx] = domain.Capture{
						Name:     c.varName,
						JSONPath: c.jsonPath,
					}
				}
			}
		}

		status := e.Status
		if status <= 0 {
			status = http.StatusOK
		}
		steps = append(steps, domain.Step{
			ID:     stepID,
			Action: fmt.Sprintf("%s %s", e.Method, hintPath),
			Hint:   &domain.RequestHint{Method: e.Method, Path: hintPath},
			Expect: []domain.Expectation{
				{
					Check:  domain.Check{Status: &status},
					Source: domain.SourcePerson,
					Cite:   "recorded",
				},
			},
		})

		req := &domain.APIRequest{
			Service: service,
			Method:  e.Method,
			Path:    reqPath,
			Query:   maps.Clone(e.Query),
			Headers: maps.Clone(e.Headers),
			JSON:    e.ReqJSON,
		}
		scriptSteps = append(scriptSteps, domain.ScriptStep{
			Step:    stepID,
			Request: req,
		})
	}

	for idx, capDef := range usedCaptures {
		scriptSteps[idx].Captures = append(scriptSteps[idx].Captures, capDef)
	}

	sc := domain.Scenario{
		APIVersion:  "semar/v1",
		Kind:        "Scenario",
		ID:          opts.ID,
		Title:       title,
		Ticket:      ticket,
		Intent:      fmt.Sprintf("Verify recorded API sequence for %s", opts.ID),
		Surface:     domain.SurfaceAPI,
		AuthProfile: opts.AuthProfile,
		Steps:       steps,
	}

	if ps := scenario.Validate(sc, scenario.FromFile); len(ps) > 0 {
		return BuiltScenario{}, fmt.Errorf("generated scenario is invalid: %s: %s", ps[0].Path, ps[0].Message)
	}

	scr := domain.Script{
		APIVersion: "semar/v1",
		Kind:       "Script",
		Scenario:   opts.ID,
		ExpectHash: domain.ExpectHash(sc),
		ShapeHash:  domain.ShapeHash(sc),
		AuthoredBy: domain.ProviderRef{
			Instance: "semar-record-api",
			Model:    "none",
			Harness:  "apirec",
		},
		Steps: scriptSteps,
	}

	if ps := script.Validate(sc, scr); len(ps) > 0 {
		return BuiltScenario{}, fmt.Errorf("generated script is invalid: %s", ps[0].Message)
	}

	featureBytes, err := scenario.Render(sc, ticket)
	if err != nil {
		return BuiltScenario{}, fmt.Errorf("render .feature: %w", err)
	}

	return BuiltScenario{
		Scenario:     sc,
		Script:       scr,
		FeatureBytes: featureBytes,
	}, nil
}

// BuildFixture converts the session's captured entries into a validated Fixture YAML document.
func (s *Session) BuildFixture(opts FixtureOptions) (domain.Fixture, []byte, error) {
	return BuildFixtureFromEntries(s.Entries(), opts)
}

// BuildFixtureFromEntries builds a validated domain.Fixture and its YAML encoding from entries.
func BuildFixtureFromEntries(entries []Entry, opts FixtureOptions) (domain.Fixture, []byte, error) {
	entries = filterReplayable(entries)
	if len(entries) == 0 {
		return domain.Fixture{}, nil, errors.New("no replayable API requests were captured")
	}
	if opts.ID == "" {
		return domain.Fixture{}, nil, errors.New("fixture ID is empty")
	}
	if err := fixture.CheckID(string(opts.ID)); err != nil {
		return domain.Fixture{}, nil, err
	}
	service := opts.Service
	if service == "" {
		service = "api"
	}
	owner := strings.TrimSpace(opts.Owner)
	if owner == "" {
		owner = "team"
	}
	desc := strings.TrimSpace(opts.Description)
	if desc == "" {
		desc = fmt.Sprintf("Recorded API fixture %s", opts.ID)
	}

	type fxCaptured struct {
		varName string
		rawVal  string
	}
	var capturedSoFar []fxCaptured
	var createSteps []domain.FixtureStep
	var outputs []string
	seenOut := map[string]bool{}

	for i, e := range entries {
		reqPath := e.Path
		for _, c := range capturedSoFar {
			if nextReq, changed := replacePathSegment(reqPath, c.rawVal, "{{"+c.varName+"}}"); changed {
				reqPath = nextReq
			}
		}
		fs := domain.FixtureStep{
			As: opts.AuthProfile,
			Request: domain.APIRequest{
				Service: service,
				Method:  e.Method,
				Path:    reqPath,
				Query:   maps.Clone(e.Query),
				Headers: maps.Clone(e.Headers),
				JSON:    e.ReqJSON,
			},
		}
		if e.Status == http.StatusCreated || e.Status == http.StatusOK {
			if val, jp, ok := extractIDFromJSON(e.RespJSON); ok && val != "" {
				name := "id"
				if seenOut[name] {
					name = fmt.Sprintf("id_%d", i+1)
				}
				seenOut[name] = true
				fs.Captures = append(fs.Captures, domain.Capture{
					Name:     name,
					JSONPath: jp,
				})
				outputs = append(outputs, name)
				capturedSoFar = append(capturedSoFar, fxCaptured{varName: name, rawVal: val})
			}
		}
		createSteps = append(createSteps, fs)
	}

	// If no ID was auto-captured, try capturing any top-level scalar from the last JSON response.
	if len(outputs) == 0 {
		for i := len(entries) - 1; i >= 0; i-- {
			if key, jp, ok := extractFirstScalar(entries[i].RespJSON); ok {
				createSteps[i].Captures = append(createSteps[i].Captures, domain.Capture{
					Name:     key,
					JSONPath: jp,
				})
				outputs = append(outputs, key)
				break
			}
		}
	}
	if len(outputs) == 0 {
		return domain.Fixture{}, nil, errors.New("no JSON output field (such as id) could be auto-captured from recorded responses for the fixture")
	}

	fx := domain.Fixture{
		APIVersion:  "semar/v1",
		Kind:        "Fixture",
		ID:          opts.ID,
		Description: desc,
		Version:     "1.0.0",
		Owner:       owner,
		Create:      createSteps,
		Outputs:     outputs,
	}

	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(fx); err != nil {
		return domain.Fixture{}, nil, fmt.Errorf("encode fixture YAML: %w", err)
	}
	if err := enc.Close(); err != nil {
		return domain.Fixture{}, nil, fmt.Errorf("close fixture YAML encoder: %w", err)
	}
	data := buf.Bytes()

	parsed, err := fixture.Parse(data, string(opts.ID)+".yaml")
	if err != nil {
		return domain.Fixture{}, nil, fmt.Errorf("generated fixture failed parse: %w", err)
	}
	if ps := fixture.Validate(parsed, []string{service}); len(ps) > 0 {
		return domain.Fixture{}, nil, fmt.Errorf("generated fixture is invalid: %s: %s", ps[0].Path, ps[0].Message)
	}
	return parsed, data, nil
}

func extractIDFromJSON(doc any) (val, jsonPath string, ok bool) {
	m, isMap := doc.(map[string]any)
	if !isMap {
		return "", "", false
	}
	for _, key := range []string{"id", "ID", "uuid"} {
		if v, exists := m[key]; exists {
			if s := scalarString(v); s != "" {
				return s, "$." + key, true
			}
		}
	}
	if data, isData := m["data"].(map[string]any); isData {
		for _, key := range []string{"id", "ID", "uuid"} {
			if v, exists := data[key]; exists {
				if s := scalarString(v); s != "" {
					return s, "$.data." + key, true
				}
			}
		}
	}
	return "", "", false
}

func extractFirstScalar(doc any) (key, jsonPath string, ok bool) {
	m, isMap := doc.(map[string]any)
	if !isMap {
		return "", "", false
	}
	for _, k := range slices.Sorted(maps.Keys(m)) {
		if scalarString(m[k]) != "" && isSimpleCaptureName(k) {
			return k, "$." + k, true
		}
	}
	return "", "", false
}

func filterReplayable(entries []Entry) []Entry {
	out := make([]Entry, 0, len(entries))
	for _, e := range entries {
		if isReplayableMethod(e.Method) {
			out = append(out, e)
		}
	}
	return out
}

func isReplayableMethod(m string) bool {
	switch strings.ToUpper(m) {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true
	default:
		return false
	}
}

func replacePathSegment(p, rawVal, replacement string) (string, bool) {
	if rawVal == "" {
		return p, false
	}
	segs := strings.Split(p, "/")
	changed := false
	for i, seg := range segs {
		if seg == rawVal {
			segs[i] = replacement
			changed = true
		}
	}
	if !changed {
		return p, false
	}
	return strings.Join(segs, "/"), true
}

func scalarString(v any) string {
	switch x := v.(type) {
	case string:
		return strings.TrimSpace(x)
	case float64:
		if x == float64(int64(x)) {
			return fmt.Sprintf("%d", int64(x))
		}
		return fmt.Sprintf("%g", x)
	default:
		return ""
	}
}

func isSimpleCaptureName(k string) bool {
	if k == "" {
		return false
	}
	for i, r := range k {
		isAlpha := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')
		isDigit := r >= '0' && r <= '9'
		if i == 0 && !isAlpha {
			return false
		}
		if !isAlpha && !isDigit && r != '_' {
			return false
		}
	}
	return true
}
