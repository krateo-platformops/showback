package telemetry

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	coltrace "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	"google.golang.org/protobuf/proto"

	"github.com/krateo-platformops/showback/internal/startup"
)

const sentinel = "SENTINELTENANTzq81"

// collector stands in for an OTLP/HTTP collector: it records the path and the body of every POST.
type collector struct {
	mu     sync.Mutex
	paths  []string
	bodies [][]byte
	srv    *httptest.Server
}

func newCollector(t *testing.T) *collector {
	c := &collector{}
	c.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if r.Header.Get("Content-Encoding") == "gzip" {
			if zr, err := gzip.NewReader(bytes.NewReader(b)); err == nil {
				b, _ = io.ReadAll(zr)
			}
		}
		c.mu.Lock()
		c.paths = append(c.paths, r.URL.Path)
		c.bodies = append(c.bodies, b)
		c.mu.Unlock()
		if r.URL.Path != "/v1/traces" { // a real collector answers 404 to anything else, and the exporter drops the batch without a word
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/x-protobuf")
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(c.srv.Close)
	return c
}

func (c *collector) spans(t *testing.T) (spans []*spanView, raw []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for i, b := range c.bodies {
		if c.paths[i] != "/v1/traces" {
			continue
		}
		raw = append(raw, b...)
		var req coltrace.ExportTraceServiceRequest
		if err := proto.Unmarshal(b, &req); err != nil {
			t.Fatalf("not an OTLP trace request: %v", err)
		}
		for _, rs := range req.ResourceSpans {
			svc := ""
			for _, a := range rs.Resource.GetAttributes() {
				if a.Key == "service.name" {
					svc = a.Value.GetStringValue()
				}
			}
			for _, ss := range rs.ScopeSpans {
				for _, s := range ss.Spans {
					v := &spanView{name: s.Name, service: svc, attrs: map[string]string{}, status: s.GetStatus().GetCode().String()}
					for _, a := range s.Attributes {
						v.attrs[a.Key] = a.Value.GetStringValue()
						if _, isInt := a.Value.Value.(*commonpb.AnyValue_IntValue); isInt {
							v.attrs[a.Key] = strconv.FormatInt(a.Value.GetIntValue(), 10)
						}
					}
					spans = append(spans, v)
				}
			}
		}
	}
	return
}

type spanView struct {
	name, service, status string
	attrs                 map[string]string
}

func testMux() *http.ServeMux {
	mux := http.NewServeMux()
	ok := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }
	mux.HandleFunc("GET /healthz", ok)
	mux.HandleFunc("GET /readyz", ok)
	mux.HandleFunc("GET /v1/showback", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("{}")) })
	mux.HandleFunc("POST /v1/usage", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusAccepted) })
	mux.HandleFunc("GET /v1/boom", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) })
	return mux
}

func call(h http.Handler, method, target string) int {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(method, target, nil))
	return w.Code
}

func TestSpansArriveWithTheRoutePatternAndNothingTheCallerTyped(t *testing.T) {
	c := newCollector(t)
	t.Setenv(envEndpoint, c.srv.URL) // a bare base address, as the platform's chart sets it
	t.Setenv(envTracesEndpoint, "")
	shutdown, on, err := Setup(context.Background())
	if err != nil || !on {
		t.Fatalf("setup: on=%v err=%v", on, err)
	}
	defer otel.SetTracerProvider(otel.GetTracerProvider())
	h := Middleware(testMux())
	call(h, "GET", "/v1/showback?tenant="+sentinel+"&from=2026-12-01")
	call(h, "POST", "/v1/usage")
	call(h, "GET", "/v1/boom")
	call(h, "GET", "/healthz")
	call(h, "GET", "/readyz")
	call(h, "GET", "/metrics")
	call(h, "GET", "/nothing/here/"+sentinel)
	call(h, "BREW"+sentinel, "/v1/showback")
	if err := shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	// every POST must have gone to /v1/traces: a bare base address posted to "/" would lose every span
	c.mu.Lock()
	for _, p := range c.paths {
		if p != "/v1/traces" {
			t.Errorf("a batch was posted to %q", p)
		}
	}
	n := len(c.paths)
	c.mu.Unlock()
	if n == 0 {
		t.Fatal("no span arrived")
	}
	spans, raw := c.spans(t)
	byName := map[string]*spanView{}
	for _, s := range spans {
		byName[s.name] = s
		if s.service != "showback" {
			t.Errorf("service %q", s.service)
		}
	}
	want := map[string]string{"GET /v1/showback": "200", "POST /v1/usage": "202", "GET /v1/boom": "500", "GET unmatched": "404", "_OTHER unmatched": "405"}
	if len(spans) != len(want) {
		t.Errorf("%d spans, want %d: health and metrics calls must leave none", len(spans), len(want))
	}
	for name, code := range want {
		s := byName[name]
		if s == nil {
			t.Errorf("no span %q (have %v)", name, keys(byName))
			continue
		}
		if s.attrs["http.response.status_code"] != code {
			t.Errorf("%s: status %q, want %s", name, s.attrs["http.response.status_code"], code)
		}
		if s.attrs["http.route"] == "" || s.attrs["http.request.method"] == "" {
			t.Errorf("%s: attributes %v", name, s.attrs)
		}
		if len(s.attrs) != 3 {
			t.Errorf("%s: exactly method, route and status are recorded, got %v", name, s.attrs)
		}
	}
	if s := byName["GET /v1/boom"]; s != nil && !strings.Contains(s.status, "ERROR") {
		t.Errorf("a 500 is an error span: %q", s.status)
	}
	// CONTROL 1: the capture reads what was sent (the route is in the bytes), so its silence about the tenant means something.
	if !bytes.Contains(raw, []byte("/v1/showback")) {
		t.Fatal("control: the route pattern is not in the captured bytes, so the capture is blind")
	}
	// CONTROL 2: the tenant, the path a caller invented and the method it invented appear nowhere in what was sent.
	for _, bad := range []string{sentinel, "nothing/here", "tenant=", "from=2026"} {
		if bytes.Contains(raw, []byte(bad)) {
			t.Errorf("%q appears in what was sent", bad)
		}
	}
}

func keys(m map[string]*spanView) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

func TestOffWithoutAnEndpoint(t *testing.T) {
	c := newCollector(t)
	t.Setenv(envEndpoint, "")
	t.Setenv(envTracesEndpoint, "")
	shutdown, on, err := Setup(context.Background())
	if err != nil || on {
		t.Fatalf("on=%v err=%v", on, err)
	}
	if err := shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	h := Middleware(testMux())
	if got := call(h, "GET", "/v1/showback?tenant="+sentinel); got != 200 {
		t.Errorf("the handler still answers: %d", got)
	}
	time.Sleep(200 * time.Millisecond)
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.paths) != 0 {
		t.Errorf("tracing is off but %d batches were sent", len(c.paths))
	}
}

func TestTracesEndpointAloneTurnsItOn(t *testing.T) {
	t.Setenv(envEndpoint, "")
	t.Setenv(envTracesEndpoint, "http://127.0.0.1:1/v1/traces")
	if !Enabled() {
		t.Error("the per-signal endpoint alone must turn tracing on")
	}
}

// The chain the program runs (main.go): Middleware around the startup gate around the mux. The route is read from the request the mux served, so the
// gate must hand on the same request; and a caller that says "not sampled" in its traceparent must still be recorded (every call is a measurement).
func TestRouteSurvivesTheGateAndEveryCallIsRecorded(t *testing.T) {
	c := newCollector(t)
	t.Setenv(envEndpoint, c.srv.URL)
	t.Setenv(envTracesEndpoint, "")
	shutdown, on, err := Setup(context.Background())
	if err != nil || !on {
		t.Fatalf("setup: on=%v err=%v", on, err)
	}
	defer otel.SetTracerProvider(otel.GetTracerProvider())
	var g startup.Gate
	g.Open()
	h := Middleware(g.Wrap(testMux()))
	send := func(traceparent string) {
		r := httptest.NewRequest("GET", "/v1/showback?tenant="+sentinel, nil)
		if traceparent != "" {
			r.Header.Set("traceparent", traceparent)
		}
		h.ServeHTTP(httptest.NewRecorder(), r)
	}
	send("")
	send("00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-00") // the caller says: not sampled
	send("00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01") // sampled
	if err := shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	spans, raw := c.spans(t)
	if len(spans) != 3 {
		t.Fatalf("%d spans for three calls (one from a caller that sent \"not sampled\"): %v", len(spans), spans)
	}
	for _, s := range spans {
		if s.name != "GET /v1/showback" || s.attrs["http.route"] != "/v1/showback" {
			t.Errorf("through the gate the route must stay the pattern: %q %v", s.name, s.attrs)
		}
	}
	if bytes.Contains(raw, []byte(sentinel)) {
		t.Error("the tenant appears in what was sent")
	}
}
