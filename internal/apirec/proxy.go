// Package apirec runs a loopback HTTP reverse-proxy recorder that captures API
// traffic, strips secrets live, and builds Semar scenarios, scripts, and fixtures.
package apirec

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/theory/jsonpath"
	"github.com/theory/jsonpath/spec"

	"github.com/jancuk/semar/internal/config"
	"github.com/jancuk/semar/internal/hostrule"
	"github.com/jancuk/semar/internal/importer"
	"github.com/jancuk/semar/internal/redact"
)

const (
	// MaxBodyBytes caps captured request and response bodies at 1 MiB.
	MaxBodyBytes int64 = 1 << 20
	// MaxEntries caps the number of recorded exchanges kept in memory.
	MaxEntries = 200
	// DefaultListen binds an ephemeral port on IPv4 loopback.
	DefaultListen = "127.0.0.1:0"
)

// Options configures an API recording proxy session.
type Options struct {
	Target       string
	Listen       string
	AllowedHosts []string
	RedactConfig config.Redact
	OnEntry      func(Entry)
}

// Entry is one sanitized HTTP exchange captured by the loopback proxy.
type Entry struct {
	ID             int               `json:"id"`
	Method         string            `json:"method"`
	Path           string            `json:"path"`
	Query          map[string]string `json:"query,omitempty"`
	Headers        map[string]string `json:"headers,omitempty"`
	ReqJSON        any               `json:"reqJson,omitempty"`
	ReqTruncated   bool              `json:"reqTruncated,omitempty"`
	RespJSON       any               `json:"respJson,omitempty"`
	RespTruncated  bool              `json:"respTruncated,omitempty"`
	Status         int               `json:"status"`
	DurationMS     int64             `json:"durationMs"`
	DroppedSecrets []string          `json:"droppedSecrets,omitempty"`
	Timestamp      time.Time         `json:"timestamp"`
}

// Session manages a live loopback reverse proxy and its captured entries.
type Session struct {
	target     *url.URL
	listenAddr string
	screen     *redact.Screen
	jsonPaths  []*jsonpath.Path
	dropHeader func(string) bool
	onEntry    func(Entry)

	mu        sync.Mutex
	listener  net.Listener
	server    *http.Server
	transport *http.Transport
	addr      string
	nextID    int
	entries   []Entry
	started   bool
	closed    bool
	closeDone chan struct{}
	closeErr  error
}

// New validates options and constructs a Session without starting the listener.
func New(opts Options) (*Session, error) {
	targetStr := strings.TrimSpace(opts.Target)
	u, err := url.Parse(targetStr)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, fmt.Errorf("invalid --target %q: must be an http:// or https:// URL", opts.Target)
	}
	if u.User != nil {
		return nil, errors.New("--target must not contain userinfo credentials")
	}
	if len(opts.AllowedHosts) > 0 && !hostrule.Allowed(u, opts.AllowedHosts) {
		return nil, fmt.Errorf("target host %q is not in the environment's allowed hosts", hostrule.Entry(u))
	}

	listen := strings.TrimSpace(opts.Listen)
	if listen == "" {
		listen = DefaultListen
	}
	if err := checkLoopbackAddr(listen); err != nil {
		return nil, err
	}

	screen, err := redact.NewScreen(opts.RedactConfig)
	if err != nil {
		return nil, fmt.Errorf("compile redaction screen: %w", err)
	}

	var parsedPaths []*jsonpath.Path
	for _, p := range opts.RedactConfig.JSONPaths {
		jp, err := jsonpath.Parse(p)
		if err != nil {
			return nil, fmt.Errorf("compile redact jsonPath %q: %w", p, err)
		}
		parsedPaths = append(parsedPaths, jp)
	}

	return &Session{
		target:     u,
		listenAddr: listen,
		screen:     screen,
		jsonPaths:  parsedPaths,
		dropHeader: importer.DropHeader(screen),
		onEntry:    opts.OnEntry,
		closeDone:  make(chan struct{}),
	}, nil
}

// checkLoopbackAddr refuses any non-loopback listen address.
func checkLoopbackAddr(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("invalid --listen address %q: %w", addr, err)
	}
	if host == "" {
		return fmt.Errorf("refusing wildcard --listen %q: must bind to a loopback address (e.g. 127.0.0.1:0)", addr)
	}
	if strings.EqualFold(host, "localhost") {
		return nil
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("refusing non-loopback --listen %q: must bind to 127.0.0.1, ::1, or localhost", addr)
	}
	return nil
}

// Start binds the loopback TCP listener and starts reverse-proxying to Target.
func (s *Session) Start(ctx context.Context) error {
	s.mu.Lock()
	if s.started {
		s.mu.Unlock()
		return errors.New("recording session already started")
	}
	if s.closed {
		s.mu.Unlock()
		return errors.New("recording session is closed")
	}
	ln, err := net.Listen("tcp", s.listenAddr)
	if err != nil {
		s.mu.Unlock()
		return fmt.Errorf("listen on %s: %w", s.listenAddr, err)
	}
	s.listener = ln
	s.addr = "http://" + ln.Addr().String()
	s.started = true

	tr := &http.Transport{}
	s.transport = tr
	proxy := &httputil.ReverseProxy{
		Transport: tr,
		Rewrite: func(pr *httputil.ProxyRequest) {
			// Strictly forward only to the configured target URL.
			pr.SetURL(s.target)
			pr.Out.Host = s.target.Host
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			http.Error(w, "semar proxy error: "+err.Error(), http.StatusBadGateway)
		},
	}

	srv := &http.Server{
		Handler:           http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { s.handle(proxy, w, r) }),
		ReadHeaderTimeout: 30 * time.Second,
	}
	s.server = srv
	s.mu.Unlock()

	go func() {
		_ = srv.Serve(ln)
	}()

	go func() {
		select {
		case <-ctx.Done():
			shutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_ = s.Close(shutCtx)
		case <-s.closeDone:
		}
	}()

	return nil
}

// Addr returns the bound loopback base URL (e.g. http://127.0.0.1:54321).
func (s *Session) Addr() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.addr
}

// Entries returns a copy of all captured entries in capture order.
func (s *Session) Entries() []Entry {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Entry, len(s.entries))
	for i, e := range s.entries {
		out[i] = cloneEntry(e)
	}
	return out
}

// DeleteEntry removes a captured entry by its ID and reports whether it existed.
func (s *Session) DeleteEntry(id int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	idx := slices.IndexFunc(s.entries, func(e Entry) bool { return e.ID == id })
	if idx < 0 {
		return false
	}
	s.entries = slices.Delete(s.entries, idx, idx+1)
	return true
}

// Close shuts down the loopback proxy server and waits for active requests to drain.
func (s *Session) Close(ctx context.Context) error {
	s.mu.Lock()
	if s.closed {
		done := s.closeDone
		s.mu.Unlock()
		select {
		case <-done:
			return s.closeErr
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	s.closed = true
	srv := s.server
	ln := s.listener
	tr := s.transport
	done := s.closeDone
	s.mu.Unlock()

	var err error
	if srv != nil {
		err = srv.Shutdown(ctx)
	} else if ln != nil {
		err = ln.Close()
	}
	if tr != nil {
		tr.CloseIdleConnections()
	}
	s.closeErr = err
	close(done)
	return err
}

func (s *Session) handle(proxy *httputil.ReverseProxy, w http.ResponseWriter, r *http.Request) {
	// Refuse CONNECT tunneling and absolute-URI proxy requests.
	if r.Method == http.MethodConnect {
		http.Error(w, "CONNECT tunneling is not allowed on the loopback recording proxy", http.StatusMethodNotAllowed)
		return
	}
	if r.URL.IsAbs() || r.URL.Host != "" {
		http.Error(w, "direct proxy URLs are not allowed; send relative paths to the loopback proxy", http.StatusBadRequest)
		return
	}

	// Capture request metadata before proxy modifies headers.
	method := r.Method
	reqPath := r.URL.EscapedPath()
	if reqPath == "" {
		reqPath = "/"
	}
	rawQuery := r.URL.Query()
	rawHeaders := r.Header.Clone()

	// Wrap r.Body in a streaming capture reader so >1 MiB bodies forward intact to upstream.
	var reqCap *requestCapture
	if r.Body != nil {
		reqCap = &requestCapture{rc: r.Body, limit: MaxBodyBytes}
		r.Body = reqCap
	}

	rec := &responseCapture{ResponseWriter: w, status: http.StatusOK, limit: MaxBodyBytes}
	start := time.Now()
	proxy.ServeHTTP(rec, r)
	dur := time.Since(start)

	var reqBytes []byte
	var reqTrunc bool
	if reqCap != nil {
		reqBytes, reqTrunc = reqCap.snapshot()
	}

	respBytes := maybeGunzip(rec.Header(), rec.buf.Bytes())

	entry := s.sanitizeEntry(method, reqPath, rawQuery, rawHeaders, reqBytes, reqTrunc, respBytes, rec.truncated, rec.status, dur)

	s.mu.Lock()
	if len(s.entries) < MaxEntries {
		s.nextID++
		entry.ID = s.nextID
		s.entries = append(s.entries, entry)
	}
	cb := s.onEntry
	s.mu.Unlock()

	if cb != nil && entry.ID > 0 {
		cb(cloneEntry(entry))
	}
}

func (s *Session) sanitizeEntry(
	method, reqPath string,
	rawQuery url.Values,
	rawHeaders http.Header,
	reqBytes []byte, reqTrunc bool,
	respBytes []byte, respTrunc bool,
	status int,
	dur time.Duration,
) Entry {
	dropped := map[string]bool{}
	markDropped := func(name string) {
		dropped[name] = true
	}

	// Screen URL path segments against secret patterns.
	reqPath = s.sanitizePath(reqPath, markDropped)

	headers := map[string]string{}
	for k, vals := range rawHeaders {
		if len(vals) == 0 {
			continue
		}
		val := strings.Join(vals, ", ")
		if s.dropHeader(k) {
			if s.screen.Header(k) || redact.Name(k) {
				markDropped("header." + strings.ToLower(k))
			}
			continue
		}
		if s.screen.Value(val) {
			markDropped("header." + strings.ToLower(k))
			continue
		}
		headers[k] = val
	}
	if len(headers) == 0 {
		headers = nil
	}

	query := map[string]string{}
	for k, vals := range rawQuery {
		if len(vals) == 0 {
			continue
		}
		val := vals[0]
		if redact.Name(k) || s.screen.Value(val) {
			markDropped("query." + k)
			continue
		}
		query[k] = val
	}
	if len(query) == 0 {
		query = nil
	}

	var reqJSON any
	if len(bytes.TrimSpace(reqBytes)) > 0 {
		var parsed any
		if err := json.Unmarshal(reqBytes, &parsed); err == nil {
			reqJSON = s.sanitizeJSONDoc(parsed, "req", markDropped)
		}
	}

	var respJSON any
	if len(bytes.TrimSpace(respBytes)) > 0 {
		var parsed any
		if err := json.Unmarshal(respBytes, &parsed); err == nil {
			respJSON = s.sanitizeJSONDoc(parsed, "resp", markDropped)
		}
	}

	var droppedList []string
	if len(dropped) > 0 {
		droppedList = slices.Sorted(maps.Keys(dropped))
	}

	return Entry{
		Method:         method,
		Path:           reqPath,
		Query:          query,
		Headers:        headers,
		ReqJSON:        reqJSON,
		ReqTruncated:   reqTrunc,
		RespJSON:       respJSON,
		RespTruncated:  respTrunc,
		Status:         status,
		DurationMS:     dur.Milliseconds(),
		DroppedSecrets: droppedList,
		Timestamp:      time.Now().UTC(),
	}
}

func (s *Session) sanitizePath(reqPath string, markDropped func(string)) string {
	segs := strings.Split(reqPath, "/")
	changed := false
	for i, seg := range segs {
		if seg == "" {
			continue
		}
		unesc, err := url.PathUnescape(seg)
		if s.screen.Value(seg) || (err == nil && s.screen.Value(unesc)) {
			segs[i] = "REDACTED"
			changed = true
			markDropped("path")
		}
	}
	if !changed {
		return reqPath
	}
	return strings.Join(segs, "/")
}

type dropTrie struct {
	drop    bool
	names   map[string]*dropTrie
	indexes map[int]*dropTrie
}

func (t *dropTrie) add(p spec.NormalizedPath) {
	cur := t
	for _, sel := range p {
		switch sel := sel.(type) {
		case spec.Name:
			if cur.names == nil {
				cur.names = map[string]*dropTrie{}
			}
			child := cur.names[string(sel)]
			if child == nil {
				child = &dropTrie{}
				cur.names[string(sel)] = child
			}
			cur = child
		case spec.Index:
			if cur.indexes == nil {
				cur.indexes = map[int]*dropTrie{}
			}
			child := cur.indexes[int(sel)]
			if child == nil {
				child = &dropTrie{}
				cur.indexes[int(sel)] = child
			}
			cur = child
		}
	}
	cur.drop = true
}

func (s *Session) buildDropTrie(doc any) *dropTrie {
	if len(s.jsonPaths) == 0 {
		return nil
	}
	var root *dropTrie
	for _, jp := range s.jsonPaths {
		for _, loc := range jp.SelectLocated(doc) {
			if root == nil {
				root = &dropTrie{}
			}
			root.add(loc.Path)
		}
	}
	return root
}

func (s *Session) sanitizeJSONDoc(doc any, prefix string, markDropped func(string)) any {
	trie := s.buildDropTrie(doc)
	if trie != nil && trie.drop {
		markDropped(prefix)
		return nil
	}
	return s.sanitizeJSON(doc, prefix, trie, markDropped)
}

func (s *Session) sanitizeJSON(v any, prefix string, trie *dropTrie, markDropped func(string)) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			var child *dropTrie
			if trie != nil && trie.names != nil {
				child = trie.names[k]
			}
			if child != nil && child.drop {
				markDropped(prefix + "." + k)
				continue
			}
			if redact.Name(k) {
				markDropped(prefix + "." + k)
				continue
			}
			if str, ok := val.(string); ok && s.screen.Value(str) {
				markDropped(prefix + "." + k)
				continue
			}
			out[k] = s.sanitizeJSON(val, prefix+"."+k, child, markDropped)
		}
		return out
	case []any:
		out := make([]any, 0, len(x))
		for i, item := range x {
			var child *dropTrie
			if trie != nil && trie.indexes != nil {
				child = trie.indexes[i]
			}
			if child != nil && child.drop {
				markDropped(fmt.Sprintf("%s[%d]", prefix, i))
				continue
			}
			if str, ok := item.(string); ok && s.screen.Value(str) {
				markDropped(prefix + "[]")
				continue
			}
			out = append(out, s.sanitizeJSON(item, prefix, child, markDropped))
		}
		return out
	case string:
		if s.screen.Value(x) {
			markDropped(prefix)
			return ""
		}
		return x
	default:
		return v
	}
}

func maybeGunzip(hdr http.Header, body []byte) []byte {
	if len(body) == 0 {
		return body
	}
	if !strings.EqualFold(strings.TrimSpace(hdr.Get("Content-Encoding")), "gzip") {
		return body
	}
	gr, err := gzip.NewReader(bytes.NewReader(body))
	if err != nil {
		return body
	}
	defer gr.Close()
	out, err := io.ReadAll(io.LimitReader(gr, MaxBodyBytes))
	if err != nil && len(out) == 0 {
		return body
	}
	return out
}

func cloneEntry(e Entry) Entry {
	out := e
	out.Query = maps.Clone(e.Query)
	out.Headers = maps.Clone(e.Headers)
	out.ReqJSON = deepCloneJSON(e.ReqJSON)
	out.RespJSON = deepCloneJSON(e.RespJSON)
	out.DroppedSecrets = slices.Clone(e.DroppedSecrets)
	return out
}

func deepCloneJSON(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			out[k] = deepCloneJSON(val)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, val := range x {
			out[i] = deepCloneJSON(val)
		}
		return out
	default:
		return v
	}
}

type requestCapture struct {
	rc    io.ReadCloser
	limit int64

	mu        sync.Mutex
	buf       bytes.Buffer
	truncated bool
}

// snapshot returns a copy of the captured bytes and the truncation flag. The transport
// may still be reading the body after ServeHTTP returns, so reads go through the lock.
func (r *requestCapture) snapshot() ([]byte, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return bytes.Clone(r.buf.Bytes()), r.truncated
}

func (r *requestCapture) Read(p []byte) (int, error) {
	n, err := r.rc.Read(p)
	r.mu.Lock()
	defer r.mu.Unlock()
	if n > 0 {
		rem := r.limit - int64(r.buf.Len())
		if rem > 0 {
			if int64(n) <= rem {
				r.buf.Write(p[:n])
			} else {
				r.buf.Write(p[:rem])
				r.truncated = true
			}
		} else {
			r.truncated = true
		}
	}
	return n, err
}

func (r *requestCapture) Close() error {
	return r.rc.Close()
}

type responseCapture struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
	buf         bytes.Buffer
	limit       int64
	truncated   bool
}

// Unwrap lets http.ResponseController reach the real writer (Flush, Hijack for Upgrade).
func (r *responseCapture) Unwrap() http.ResponseWriter { return r.ResponseWriter }

// Flush forwards to the underlying writer so streamed responses (SSE) are not buffered.
func (r *responseCapture) Flush() {
	_ = http.NewResponseController(r.ResponseWriter).Flush()
}

func (r *responseCapture) WriteHeader(code int) {
	if !r.wroteHeader {
		r.status = code
		r.wroteHeader = true
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *responseCapture) Write(p []byte) (int, error) {
	if !r.wroteHeader {
		r.wroteHeader = true
	}
	rem := r.limit - int64(r.buf.Len())
	if rem > 0 {
		if int64(len(p)) <= rem {
			r.buf.Write(p)
		} else {
			r.buf.Write(p[:rem])
			r.truncated = true
		}
	} else if len(p) > 0 {
		r.truncated = true
	}
	return r.ResponseWriter.Write(p)
}
