package apirec

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jancuk/semar/internal/config"
	"github.com/jancuk/semar/internal/domain"
	"github.com/jancuk/semar/internal/fixture"
	"github.com/jancuk/semar/internal/scenario"
	"github.com/jancuk/semar/internal/script"
)

func TestSessionRefusesNonLoopbackAndBadTarget(t *testing.T) {
	if _, err := New(Options{Target: "http://127.0.0.1:8080", Listen: "0.0.0.0:8081"}); err == nil {
		t.Fatal("expected error for wildcard listen")
	}
	if _, err := New(Options{Target: "http://127.0.0.1:8080", Listen: "192.168.1.5:8081"}); err == nil {
		t.Fatal("expected error for non-loopback listen")
	}
	if _, err := New(Options{Target: "http://user:pass@127.0.0.1:8080"}); err == nil {
		t.Fatal("expected error for target with userinfo")
	}
	if _, err := New(Options{Target: "http://example.com", AllowedHosts: []string{"127.0.0.1:8080"}}); err == nil {
		t.Fatal("expected error for target outside AllowedHosts")
	}
}

func TestSessionProxyStripsSecretsAndBuildsScenarioAndFixture(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Set-Cookie", "sid=supersecretcookie")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/orders":
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":"ord-42","status":"created","token":"sk_live_1234567890abcdef"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/orders/ord-42":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":"ord-42","status":"paid"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sess, err := New(Options{
		Target: upstream.URL,
		Listen: DefaultListen,
	})
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	if err := sess.Start(ctx); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer func() { _ = sess.Close(context.Background()) }()

	// 1. POST with Authorization header, X-Api-Key, secret query param, and password JSON field.
	req1, err := http.NewRequest(http.MethodPost, sess.Addr()+"/v1/orders?api_key=MYKEY999&mode=fast",
		bytes.NewBufferString(`{"item":"book","password":"MySecretPassword!"}`))
	if err != nil {
		t.Fatal(err)
	}
	req1.Header.Set("Authorization", "Bearer TOPSECRETJWT")
	req1.Header.Set("X-Api-Key", "RAWAPIKEY")
	req1.Header.Set("Content-Type", "application/json")
	req1.Header.Set("X-Custom-Tenant", "acme")
	resp1, err := http.DefaultClient.Do(req1)
	if err != nil {
		t.Fatalf("POST through proxy failed: %v", err)
	}
	_ = resp1.Body.Close()
	if resp1.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201, got %d", resp1.StatusCode)
	}

	// 2. GET referencing the created order ID.
	resp2, err := http.Get(sess.Addr() + "/v1/orders/ord-42")
	if err != nil {
		t.Fatalf("GET through proxy failed: %v", err)
	}
	_ = resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp2.StatusCode)
	}

	entries := sess.Entries()
	if len(entries) != 2 {
		t.Fatalf("expected 2 entries, got %d", len(entries))
	}

	// Verify secrets were stripped live from entry 1.
	e1 := entries[0]
	if _, ok := e1.Headers["Authorization"]; ok {
		t.Error("Authorization header was not stripped")
	}
	if _, ok := e1.Headers["X-Api-Key"]; ok {
		t.Error("X-Api-Key header was not stripped")
	}
	if e1.Headers["X-Custom-Tenant"] != "acme" {
		t.Errorf("expected X-Custom-Tenant preserved, got %v", e1.Headers)
	}
	if _, ok := e1.Query["api_key"]; ok {
		t.Error("api_key query param was not stripped")
	}
	if e1.Query["mode"] != "fast" {
		t.Errorf("expected mode=fast preserved, got %v", e1.Query)
	}
	if m, ok := e1.ReqJSON.(map[string]any); !ok || m["password"] != nil || m["item"] != "book" {
		t.Errorf("expected password stripped and item preserved, got %#v", e1.ReqJSON)
	}
	if m, ok := e1.RespJSON.(map[string]any); !ok || m["token"] != nil || m["id"] != "ord-42" {
		t.Errorf("expected response token stripped and id preserved, got %#v", e1.RespJSON)
	}

	// Build Scenario + Script and verify both validate and capture ord-42 -> {{step1_id}}.
	built, err := sess.BuildScenario(ScenarioOptions{
		ID:      "ORD-10-01",
		Ticket:  "ORD-10",
		Service: "orders",
	})
	if err != nil {
		t.Fatalf("BuildScenario failed: %v", err)
	}
	if ps := scenario.Validate(built.Scenario, scenario.FromFile); len(ps) > 0 {
		t.Fatalf("scenario invalid: %+v", ps)
	}
	if ps := script.Validate(built.Scenario, built.Script); len(ps) > 0 {
		t.Fatalf("script invalid: %+v", ps)
	}
	if len(built.Script.Steps[0].Captures) != 1 || built.Script.Steps[1].Request.Path != "/v1/orders/{{step1_id}}" {
		t.Fatalf("expected auto-capture and path substitution, got steps: %+v", built.Script.Steps)
	}
	if strings.Contains(string(built.FeatureBytes), "TOPSECRETJWT") || strings.Contains(string(built.FeatureBytes), "MySecretPassword") {
		t.Fatal("secret leaked into .feature output")
	}

	// Build Fixture and verify fixture.Parse + Validate pass.
	fx, fxYAML, err := sess.BuildFixture(FixtureOptions{
		ID:      "order.created",
		Service: "orders",
		Owner:   "checkout",
	})
	if err != nil {
		t.Fatalf("BuildFixture failed: %v", err)
	}
	if parsed, err := fixture.Parse(fxYAML, "order.created.yaml"); err != nil {
		t.Fatalf("fixture.Parse failed: %v\n%s", err, string(fxYAML))
	} else if len(parsed.Outputs) == 0 || parsed.ID != domain.FixtureID("order.created") {
		t.Fatalf("unexpected parsed fixture: %+v", parsed)
	}
	if len(fx.Outputs) == 0 {
		t.Fatal("expected auto-captured fixture outputs")
	}

	// Test DeleteEntry.
	if !sess.DeleteEntry(entries[1].ID) {
		t.Fatal("expected DeleteEntry to return true")
	}
	if len(sess.Entries()) != 1 {
		t.Fatalf("expected 1 entry after delete, got %d", len(sess.Entries()))
	}
}

func TestSessionStreamsLargeRequestAndResponseBodiesIntact(t *testing.T) {
	largeReq := bytes.Repeat([]byte("R"), int(MaxBodyBytes)+65536)
	largeResp := bytes.Repeat([]byte("S"), int(MaxBodyBytes)+65536)

	var gotUpstreamReq []byte
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var err error
		gotUpstreamReq, err = io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("upstream read error: %v", err)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(largeResp)
	}))
	defer upstream.Close()

	sess, err := New(Options{Target: upstream.URL})
	if err != nil {
		t.Fatal(err)
	}
	if err := sess.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sess.Close(context.Background()) }()

	resp, err := http.Post(sess.Addr()+"/upload", "application/octet-stream", bytes.NewReader(largeReq))
	if err != nil {
		t.Fatalf("POST failed: %v", err)
	}
	gotClientResp, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Equal(gotUpstreamReq, largeReq) {
		t.Fatalf("upstream received %d bytes, want %d bytes (intact >1 MiB body)", len(gotUpstreamReq), len(largeReq))
	}
	if !bytes.Equal(gotClientResp, largeResp) {
		t.Fatalf("client received %d bytes, want %d bytes (intact >1 MiB response)", len(gotClientResp), len(largeResp))
	}
	entries := sess.Entries()
	if len(entries) != 1 || !entries[0].ReqTruncated || !entries[0].RespTruncated {
		t.Fatalf("expected ReqTruncated=true and RespTruncated=true, got %+v", entries)
	}
}

func TestSessionEnforcesMaxEntriesCap(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	sess, err := New(Options{Target: upstream.URL})
	if err != nil {
		t.Fatal(err)
	}
	if err := sess.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sess.Close(context.Background()) }()

	client := &http.Client{}
	for i := 0; i < MaxEntries+15; i++ {
		resp, err := client.Get(sess.Addr() + "/ping")
		if err != nil {
			t.Fatalf("req %d failed: %v", i, err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}
	if got := len(sess.Entries()); got != MaxEntries {
		t.Fatalf("expected entries capped at %d, got %d", MaxEntries, got)
	}
}

func TestSessionRefusesConnectAndAbsoluteURI(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("upstream must not be called for CONNECT or absolute-URI proxy request")
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	sess, err := New(Options{Target: upstream.URL})
	if err != nil {
		t.Fatal(err)
	}
	if err := sess.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sess.Close(context.Background()) }()

	u, err := url.Parse(sess.Addr())
	if err != nil {
		t.Fatal(err)
	}

	// 1. Raw CONNECT request.
	conn, err := net.Dial("tcp", u.Host)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(conn, "CONNECT example.com:443 HTTP/1.1\r\nHost: example.com:443\r\n\r\n")
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	_ = conn.Close()
	if err != nil {
		t.Fatalf("read CONNECT response: %v", err)
	}
	if resp.StatusCode != http.StatusMethodNotAllowed && resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 405 or 400 for CONNECT, got %d", resp.StatusCode)
	}

	// 2. Raw absolute-URI request.
	conn2, err := net.Dial("tcp", u.Host)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(conn2, "GET http://example.com/secret HTTP/1.1\r\nHost: example.com\r\n\r\n")
	resp2, err := http.ReadResponse(bufio.NewReader(conn2), &http.Request{Method: http.MethodGet})
	_ = conn2.Close()
	if err != nil {
		t.Fatalf("read absolute-URI response: %v", err)
	}
	if resp2.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for absolute-URI request, got %d", resp2.StatusCode)
	}
	if len(sess.Entries()) != 0 {
		t.Fatalf("expected 0 captured entries, got %d", len(sess.Entries()))
	}
}

func TestSessionJSONPathsPathScreeningGzipAndOptionsSkip(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Encoding", "gzip")
		w.WriteHeader(http.StatusOK)
		gz := gzip.NewWriter(w)
		_, _ = gz.Write([]byte(`{"id":"1","customer":{"ssn":"123-45-6789","name":"alice"}}`))
		_ = gz.Close()
	}))
	defer upstream.Close()

	sess, err := New(Options{
		Target: upstream.URL,
		RedactConfig: config.Redact{
			JSONPaths: []string{"$.customer.ssn"},
			Patterns:  []string{`sk_live_[A-Za-z0-9]+`},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := sess.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sess.Close(context.Background()) }()

	// 1. CORS preflight OPTIONS.
	optReq, _ := http.NewRequest(http.MethodOptions, sess.Addr()+"/v1/orders", nil)
	optResp, err := http.DefaultClient.Do(optReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = optResp.Body.Close()

	// 2. Request with embedded secret token in URL path + gzipped JSON response.
	req, _ := http.NewRequest(http.MethodPost, sess.Addr()+"/v1/tokens/sk_live_1234567890abcdef/check",
		bytes.NewBufferString(`{"customer":{"ssn":"999-99-9999","name":"bob"}}`))
	req.Header.Set("Accept-Encoding", "gzip")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()

	entries := sess.Entries()
	if len(entries) != 2 {
		t.Fatalf("expected 2 entries, got %d", len(entries))
	}
	e := entries[1]
	if strings.Contains(e.Path, "sk_live_1234567890abcdef") {
		t.Fatalf("secret token leaked in captured path: %s", e.Path)
	}
	reqMap, _ := e.ReqJSON.(map[string]any)
	reqCust, _ := reqMap["customer"].(map[string]any)
	if _, hasSSN := reqCust["ssn"]; hasSSN {
		t.Fatalf("JSONPath $.customer.ssn was not dropped from ReqJSON: %#v", e.ReqJSON)
	}
	respMap, _ := e.RespJSON.(map[string]any)
	respCust, _ := respMap["customer"].(map[string]any)
	if respMap["id"] != "1" || respCust["name"] != "alice" {
		t.Fatalf("expected gzipped JSON response captured, got %#v", e.RespJSON)
	}
	if _, hasSSN := respCust["ssn"]; hasSSN {
		t.Fatalf("JSONPath $.customer.ssn was not dropped from RespJSON: %#v", e.RespJSON)
	}

	// BuildScenario must cleanly skip the OPTIONS preflight and succeed.
	built, err := sess.BuildScenario(ScenarioOptions{ID: "CORS-1-01", Ticket: "CORS-1", Service: "api"})
	if err != nil {
		t.Fatalf("BuildScenario failed with OPTIONS preflight present: %v", err)
	}
	if len(built.Scenario.Steps) != 1 {
		t.Fatalf("expected 1 replayable step (OPTIONS skipped), got %d", len(built.Scenario.Steps))
	}
}

func TestBuildSegmentOnlyIDSubstitutionAndFixtureSubstitution(t *testing.T) {
	entries := []Entry{
		{ID: 1, Method: http.MethodPost, Path: "/v1/orders", Status: http.StatusCreated, RespJSON: map[string]any{"id": "1"}},
		{ID: 2, Method: http.MethodGet, Path: "/v1/orders/123", Status: http.StatusOK, RespJSON: map[string]any{"id": "123"}},
		{ID: 3, Method: http.MethodGet, Path: "/v1/orders/1/items", Status: http.StatusOK, RespJSON: map[string]any{"ok": true}},
	}
	built, err := BuildScenarioFromEntries(entries, ScenarioOptions{ID: "SEG-1-01", Ticket: "SEG-1", Service: "orders"})
	if err != nil {
		t.Fatalf("BuildScenarioFromEntries failed: %v", err)
	}
	if got := built.Script.Steps[1].Request.Path; got != "/v1/orders/123" {
		t.Fatalf("partial segment /123 was mangled into %q", got)
	}
	if got := built.Script.Steps[2].Request.Path; got != "/v1/orders/{{step1_id}}/items" {
		t.Fatalf("exact segment /1 was not substituted: got %q", got)
	}

	fx, _, err := BuildFixtureFromEntries(entries, FixtureOptions{ID: "order.seg", Service: "orders", Owner: "team"})
	if err != nil {
		t.Fatalf("BuildFixtureFromEntries failed: %v", err)
	}
	if got := fx.Create[1].Request.Path; got != "/v1/orders/123" {
		t.Fatalf("fixture partial segment /123 was mangled into %q", got)
	}
	if got := fx.Create[2].Request.Path; got != "/v1/orders/{{id}}/items" {
		t.Fatalf("fixture exact segment /1 was not substituted: got %q", got)
	}
}

func TestSessionConcurrentRequestsAndCloseUnderRace(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"nested":{"ok":true}}`))
	}))
	defer upstream.Close()

	var cbMu sync.Mutex
	cbCount := 0
	sess, err := New(Options{
		Target: upstream.URL,
		OnEntry: func(e Entry) {
			// Mutate returned nested map to verify cloneEntry deep-copies.
			if m, ok := e.RespJSON.(map[string]any); ok {
				if nested, ok := m["nested"].(map[string]any); ok {
					nested["ok"] = false
				}
			}
			cbMu.Lock()
			cbCount++
			cbMu.Unlock()
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := sess.Start(context.Background()); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	client := &http.Client{}
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := client.Get(sess.Addr() + "/items")
			if err != nil {
				return
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}()
	}
	wg.Wait()

	// Verify stored entry was not mutated by OnEntry callback.
	entries := sess.Entries()
	if len(entries) != 12 {
		t.Fatalf("expected 12 entries, got %d", len(entries))
	}
	for _, e := range entries {
		m, _ := e.RespJSON.(map[string]any)
		nested, _ := m["nested"].(map[string]any)
		if nested["ok"] != true {
			t.Fatalf("stored RespJSON was mutated through shallow clone: %#v", e.RespJSON)
		}
	}

	// Concurrent Close calls must all complete cleanly without race.
	var closeWG sync.WaitGroup
	for i := 0; i < 4; i++ {
		closeWG.Add(1)
		go func() {
			defer closeWG.Done()
			_ = sess.Close(context.Background())
		}()
	}
	closeWG.Wait()
}

func TestSessionStreamsServerSentEventsWithoutBuffering(t *testing.T) {
	gotFirst := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "data: one\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-gotFirst:
		case <-time.After(5 * time.Second):
			return
		}
		_, _ = io.WriteString(w, "data: two\n\n")
	}))
	defer upstream.Close()

	sess, err := New(Options{Target: upstream.URL})
	if err != nil {
		t.Fatal(err)
	}
	if err := sess.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sess.Close(context.Background()) }()

	resp, err := http.Get(sess.Addr() + "/events")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	br := bufio.NewReader(resp.Body)
	line, err := br.ReadString('\n')
	if err != nil || line != "data: one\n" {
		t.Fatalf("first event not streamed before upstream finished: %q, %v", line, err)
	}
	close(gotFirst)
	rest, _ := io.ReadAll(br)
	if !strings.Contains(string(rest), "data: two") {
		t.Fatalf("second event missing: %q", rest)
	}
}

func TestResponseCaptureUnwrapAndFlush(t *testing.T) {
	rr := httptest.NewRecorder()
	rc := &responseCapture{ResponseWriter: rr, limit: 10}
	if rc.Unwrap() != http.ResponseWriter(rr) {
		t.Fatal("Unwrap must return the underlying writer")
	}
	rc.Flush()
	if !rr.Flushed {
		t.Fatal("Flush was not forwarded")
	}
}
