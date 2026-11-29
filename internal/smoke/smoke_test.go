package smoke

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jancuk/semar/internal/config"
	"github.com/jancuk/semar/internal/openapi"
)

const testSpec = `openapi: 3.0.3
info:
  title: Orders API
  version: 1.0.0
servers:
  - url: http://127.0.0.1:8080
paths:
  /health:
    get:
      operationId: getHealth
      responses:
        "200":
          description: ok
          content:
            application/json:
              schema:
                type: object
                required: [status]
                properties:
                  status:
                    type: string
  /orders/{id}:
    get:
      operationId: getOrder
      parameters:
        - name: id
          in: path
          required: true
          schema:
            type: string
      responses:
        "200":
          description: ok
        "404":
          description: not found
  /orders:
    post:
      operationId: createOrder
      requestBody:
        required: true
        content:
          application/json:
            schema:
              type: object
              required: [item, qty]
              properties:
                item:
                  type: string
                qty:
                  type: integer
                  minimum: 1
                kind:
                  type: string
                  enum: [standard, express]
      responses:
        "201":
          description: created
          content:
            application/json:
              schema:
                type: object
                required: [id]
                properties:
                  id:
                    type: string
        "400":
          description: bad request
`

func TestSmokeReadOnlyAndNegative404(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/health":
			_, _ = w.Write([]byte(`{"status":"ok"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/orders/missing-smoke-id":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"not found"}`))
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer srv.Close()

	sum, err := Run(context.Background(), Options{
		BaseURL:    srv.URL,
		SpecSource: "openapi.yaml",
		SpecData:   []byte(testSpec),
		MaxTime:    2 * time.Second,
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if sum.Ran != 2 || sum.Passed != 2 || sum.Failed != 0 || sum.Skipped != 2 {
		t.Fatalf("unexpected summary: %+v", sum)
	}
}

func TestSmokeAllowWritesAndNegativeCases(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/health":
			_, _ = w.Write([]byte(`{"status":"ok"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/orders/missing-smoke-id":
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodPost && r.URL.Path == "/orders":
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			item, okItem := body["item"].(string)
			qty, okQty := body["qty"].(float64)
			if !okItem || item == "" || !okQty || qty < 1 {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if kind, ok := body["kind"].(string); ok && kind != "standard" && kind != "express" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":"ord-1"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	sum, err := Run(context.Background(), Options{
		BaseURL:     srv.URL,
		SpecSource:  "openapi.yaml",
		SpecData:    []byte(testSpec),
		AllowWrites: true,
	})
	if err != nil {
		t.Fatalf("Run with writes failed: %v", err)
	}
	if sum.Failed != 0 || sum.Ran < 5 {
		t.Fatalf("expected all read+write+negative probes to pass, got %+v", sum)
	}
}

func TestSmokeRefusesWritesOnProductionAndReadOnly(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts Options
	}{
		{"production", Options{BaseURL: "http://127.0.0.1:9", SpecData: []byte(testSpec), EnvName: "prod", EnvKind: config.KindProduction, AllowWrites: true}},
		{"read_only", Options{BaseURL: "http://127.0.0.1:9", SpecData: []byte(testSpec), EnvName: "staging", EffectsMode: "read_only", AllowWrites: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Run(context.Background(), tc.opts); err == nil {
				t.Fatalf("expected error for %s with AllowWrites", tc.name)
			}
		})
	}
}

func TestSmokeDetectsSchemaMismatch5xxAndLatency(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/health" {
			time.Sleep(30 * time.Millisecond)
			// Wrong schema: status is int instead of string.
			_, _ = w.Write([]byte(`{"status": 123}`))
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	sum, err := Run(context.Background(), Options{
		BaseURL:    srv.URL,
		SpecSource: "openapi.yaml",
		SpecData:   []byte(testSpec),
		MaxTime:    5 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if sum.Failed != 2 {
		t.Fatalf("expected 2 failures (health schema+latency, orders 500), got %+v", sum)
	}
}

func TestSmokeDisablesRedirectsAndRedactsSecrets(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://evil.example.com/steal", http.StatusFound)
	}))
	defer srv.Close()

	sum, err := Run(context.Background(), Options{
		BaseURL:      srv.URL,
		SpecSource:   "openapi.yaml",
		SpecData:     []byte(testSpec),
		Headers:      map[string]string{"Authorization": "Bearer TOPSECRET999"},
		SecretValues: []string{"TOPSECRET999"},
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if sum.Failed == 0 {
		t.Fatal("expected undeclared 302 redirect to fail")
	}
	reportDir := t.TempDir()
	if err := WriteReports(reportDir, sum); err != nil {
		t.Fatalf("WriteReports failed: %v", err)
	}
	rawJSON, err := os.ReadFile(filepath.Join(reportDir, "smoke.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawJSON), "TOPSECRET999") {
		t.Fatalf("secret leaked into smoke.json: %s", string(rawJSON))
	}
}

func TestExtractLoopbackServer(t *testing.T) {
	if got := ExtractLoopbackServer([]byte(testSpec)); got != "http://127.0.0.1:8080" {
		t.Fatalf("got %q, want http://127.0.0.1:8080", got)
	}
	remoteSpec := "openapi: 3.0.3\nservers:\n  - url: https://api.example.com\npaths: {}\n"
	if got := ExtractLoopbackServer([]byte(remoteSpec)); got != "" {
		t.Fatalf("expected empty for non-loopback server, got %q", got)
	}
}

func TestLoadSpecRemoteSecurityAndCaps(t *testing.T) {
	// 1. Non-loopback plain HTTP must be refused.
	if _, _, err := LoadSpec(context.Background(), "http://api.example.com/openapi.yaml", nil); err == nil {
		t.Fatal("expected refusal for plain http non-loopback spec URL")
	}

	// 2. Redirects must be refused.
	redirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://127.0.0.1/other", http.StatusFound)
	}))
	defer redirSrv.Close()
	if _, _, err := LoadSpec(context.Background(), redirSrv.URL+"/openapi.yaml", redirSrv.Client()); err == nil {
		t.Fatal("expected refusal for redirecting spec URL")
	}

	// 3. >10 MiB spec must be refused.
	bigSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		chunk := bytes.Repeat([]byte("a"), 1<<20)
		for i := 0; i < 11; i++ {
			_, _ = w.Write(chunk)
		}
	}))
	defer bigSrv.Close()
	if _, _, err := LoadSpec(context.Background(), bigSrv.URL+"/openapi.yaml", bigSrv.Client()); err == nil {
		t.Fatal("expected error for >10 MiB remote spec")
	}
}

func TestSmokeResponseCapAndHostRuleRejection(t *testing.T) {
	// Host rule rejection.
	if _, err := Run(context.Background(), Options{
		BaseURL:      "http://127.0.0.1:9999",
		SpecData:     []byte(testSpec),
		AllowedHosts: []string{"api.allowed.local"},
	}); err == nil {
		t.Fatal("expected hostrule rejection for disallowed host")
	}

	// 2 MiB response body cap: server streams 3 MiB, probe must complete without OOM and not panic.
	bigRespSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/health" {
			_, _ = w.Write([]byte(`{"status":"` + strings.Repeat("x", int(MaxResponseBytes)+4096) + `"}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer bigRespSrv.Close()

	sum, err := Run(context.Background(), Options{
		BaseURL:    bigRespSrv.URL,
		SpecSource: "openapi.yaml",
		SpecData:   []byte(testSpec),
	})
	if err != nil {
		t.Fatalf("Run failed on large response: %v", err)
	}
	if sum.Ran != 2 {
		t.Fatalf("expected 2 probes to run, got %+v", sum)
	}
}

func TestSmokePositiveProbeFailsOn4xx(t *testing.T) {
	specWith4xx := `openapi: 3.0.3
info:
  title: Auth API
  version: 1.0.0
paths:
  /secret:
    get:
      responses:
        "200":
          description: ok
        "401":
          description: unauthorized
        "403":
          description: forbidden
        "404":
          description: not found
`
	for _, code := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(code)
		}))
		sum, err := Run(context.Background(), Options{
			BaseURL:    srv.URL,
			SpecSource: "openapi.yaml",
			SpecData:   []byte(specWith4xx),
		})
		srv.Close()
		if err != nil {
			t.Fatalf("status %d: Run error: %v", code, err)
		}
		if sum.Failed != 1 || sum.Passed != 0 {
			t.Fatalf("status %d: expected positive read probe to fail on declared 4xx, got %+v", code, sum)
		}
	}
}

func TestSmokeBearerRawTokenAndRedactConfigHeaders(t *testing.T) {
	red, err := newRedactor(Options{
		Headers: map[string]string{
			"Authorization": "Bearer RAW_BEARER_SECRET_XYZ",
			"X-Custom-Auth": "CUSTOM_HEADER_SECRET_987",
		},
		RedactConfig: config.Redact{
			Headers: []string{"x-custom-auth"},
		},
	})
	if err != nil {
		t.Fatalf("newRedactor failed: %v", err)
	}
	out := red.Text("echoed RAW_BEARER_SECRET_XYZ and CUSTOM_HEADER_SECRET_987")
	if strings.Contains(out, "RAW_BEARER_SECRET_XYZ") {
		t.Fatalf("raw bearer token was not redacted: %q", out)
	}
	if strings.Contains(out, "CUSTOM_HEADER_SECRET_987") {
		t.Fatalf("RedactConfig.Headers value was not redacted: %q", out)
	}
}

func TestSmokeRedactsSchemeValuesInAnyHeader(t *testing.T) {
	red, err := newRedactor(Options{Headers: map[string]string{"X-Auth": "Bearer shortone"}})
	if err != nil {
		t.Fatal(err)
	}
	out := red.Text("echo Bearer shortone and shortone")
	if strings.Contains(out, "shortone") {
		t.Fatalf("scheme value in X-Auth not redacted: %q", out)
	}
}

func TestSynthCapsEnumsNegativeBoundsAndBodyless(t *testing.T) {
	// 1. minLength capped at 256.
	huge := 100_000_000
	s := synthString("", openapi.Limits{MinLength: &huge})
	if len(s) != maxSynthMinLength {
		t.Fatalf("expected minLength capped at %d, got %d", maxSynthMinLength, len(s))
	}

	// 2. Numeric/boolean enum conversion.
	if v := synthValue("integer", "", []string{"42", "99"}, openapi.Limits{}); v != 42 {
		t.Fatalf("expected int 42, got %#v (%T)", v, v)
	}
	if v := synthValue("number", "", []string{"3.5"}, openapi.Limits{}); v != 3.5 {
		t.Fatalf("expected float64 3.5, got %#v (%T)", v, v)
	}
	if v := synthValue("boolean", "", []string{"false"}, openapi.Limits{}); v != false {
		t.Fatalf("expected bool false, got %#v (%T)", v, v)
	}

	// 3. Negative non-integer bounds on integer fields.
	negMax := -1.5
	if v := synthValue("integer", "", nil, openapi.Limits{Maximum: &negMax}); v != -2 {
		t.Fatalf("expected -2 for maximum -1.5, got %#v", v)
	}
	posMin := 1.5
	if v := synthValue("integer", "", nil, openapi.Limits{Minimum: &posMin}); v != 2 {
		t.Fatalf("expected 2 for minimum 1.5, got %#v", v)
	}

	// 4. Bodyless write operation returns nil (not {}).
	if b := SynthesizeBody(openapi.Operation{Method: http.MethodPost, Path: "/ping", BodyKnown: false}); b != nil {
		t.Fatalf("expected nil body when BodyKnown is false, got %#v", b)
	}

	// 5. Typed missing path synthesis + negative_404 query params.
	op := openapi.Operation{
		Method: http.MethodGet,
		Path:   "/users/{id}/items/{uuid}",
		Params: []openapi.Param{
			{Name: "id", In: "path", Type: "integer", Required: true},
			{Name: "uuid", In: "path", Type: "string", Format: "uuid", Required: true},
		},
	}
	if got := synthesizeMissingPath(op); got != "/users/999999999/items/00000000-0000-0000-0000-000000000000" {
		t.Fatalf("unexpected missing path: %q", got)
	}

	// 6. Markdown escaping.
	if got := escapeMDCell("a|b\nc"); got != `a\|b c` {
		t.Fatalf("unexpected escaped cell: %q", got)
	}
}
