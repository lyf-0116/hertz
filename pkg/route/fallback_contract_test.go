package route

import (
	"context"
	"net/http/httptest"
	"os"
	"reflect"
	"sort"
	"testing"
	"time"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/common/config"
	"github.com/cloudwego/hertz/pkg/common/utils"
	"github.com/cloudwego/hertz/pkg/protocol"
	"github.com/cloudwego/hertz/pkg/protocol/consts"
)

type fallbackEvent struct {
	Name          string
	Path          string
	RawRequestURI string
	PathOriginal  string
}

type fallbackTrace struct {
	events []fallbackEvent
}

func (trace *fallbackTrace) add(name string, ctx *app.RequestContext) {
	trace.events = append(trace.events, fallbackEvent{
		Name:          name,
		Path:          string(ctx.Path()),
		RawRequestURI: string(ctx.Request.RequestURI()),
		PathOriginal:  string(ctx.Request.URI().PathOriginal()),
	})
}

func (trace *fallbackTrace) names() []string {
	names := make([]string, 0, len(trace.events))
	for _, event := range trace.events {
		names = append(names, event.Name)
	}
	return names
}

func fallbackMiddleware(name string) app.HandlerFunc {
	return func(c context.Context, ctx *app.RequestContext) {
		if value, ok := ctx.Get("fallback-trace"); ok {
			value.(*fallbackTrace).add(name, ctx)
		}
		ctx.Next(c)
	}
}

func fallbackTerminal(name string, statusCode int, body string) app.HandlerFunc {
	return func(_ context.Context, ctx *app.RequestContext) {
		if value, ok := ctx.Get("fallback-trace"); ok {
			value.(*fallbackTrace).add(name, ctx)
		}
		ctx.String(statusCode, body)
	}
}

func performFallbackRequest(e *Engine, method, target string, trace *fallbackTrace) *httptest.ResponseRecorder {
	ctx := e.ctxPool.Get().(*app.RequestContext)
	ctx.HTMLRender = e.htmlRender

	request := &protocol.Request{}
	request.Header.SetMethod(method)
	request.Header.SetRequestURIBytes([]byte(target))
	request.Header.Set("Host", "gateway.example.com")
	request.CopyTo(&ctx.Request)

	if trace != nil {
		ctx.Set("fallback-trace", trace)
	}

	e.ServeHTTP(context.Background(), ctx)

	recorder := httptest.NewRecorder()
	ctx.Response.Header.VisitAll(func(key, value []byte) {
		recorder.Header().Add(string(key), string(value))
	})
	recorder.WriteHeader(ctx.Response.StatusCode())
	_, _ = recorder.Write(ctx.Response.Body())

	ctx.Reset()
	e.ctxPool.Put(ctx)
	return recorder
}

type fallbackRequestCase struct {
	method   string
	path     string
	code     int
	terminal string
}

var fallbackRequestMatrix = []fallbackRequestCase{
	{consts.MethodGet, "/api/orders/42", consts.StatusOK, "route"},
	{consts.MethodGet, "/api//orders//42", consts.StatusOK, "route"},
	{consts.MethodPost, "/api/orders/42", consts.StatusMethodNotAllowed, "no-method"},
	{consts.MethodPost, "/api//orders//42", consts.StatusMethodNotAllowed, "no-method"},
	{consts.MethodGet, "/missing/one", consts.StatusNotFound, "no-route"},
	{consts.MethodGet, "//missing//two", consts.StatusNotFound, "no-route"},
}

func newFallbackContractEngine() *Engine {
	options := config.NewOptions(nil)
	options.HandleMethodNotAllowed = true
	options.RemoveExtraSlash = true
	options.DisablePrintRoute = true
	return NewEngine(options)
}

func assertFallbackRequest(t *testing.T, e *Engine, tc fallbackRequestCase, globals []string) {
	t.Helper()
	trace := &fallbackTrace{}
	recorder := performFallbackRequest(e, tc.method, tc.path, trace)

	if recorder.Code != tc.code {
		t.Fatalf("%s %s: status=%d want %d body=%q", tc.method, tc.path, recorder.Code, tc.code, recorder.Body.String())
	}

	wantNames := append(append([]string{}, globals...), tc.terminal)
	if gotNames := trace.names(); !reflect.DeepEqual(gotNames, wantNames) {
		t.Fatalf("%s %s: middleware order=%v want %v", tc.method, tc.path, gotNames, wantNames)
	}

	canonicalPath := utils.CleanPath(tc.path)
	for _, event := range trace.events {
		if event.Path != canonicalPath || event.RawRequestURI != canonicalPath || event.PathOriginal != canonicalPath {
			t.Fatalf("%s %s: path records differ canonical=%q event=%+v", tc.method, tc.path, canonicalPath, event)
		}
	}
}

func TestFallbackContractFiveThousandRequests(t *testing.T) {
	engine := newFallbackContractEngine()

	// Route is registered before the first global middleware is appended, so the
	// cached normal-route chain starts with an empty global prefix.
	engine.GET("/api/orders/:id", fallbackTerminal("route", consts.StatusOK, "order"))
	engine.Use(fallbackMiddleware("global-0"))
	engine.NoRoute(fallbackTerminal("no-route", consts.StatusNotFound, "not found"))
	engine.NoMethod(fallbackTerminal("no-method", consts.StatusMethodNotAllowed, "method not allowed"))

	// This is the dynamic append after the router has been assembled/started.
	engine.Use(fallbackMiddleware("auth"), fallbackMiddleware("audit"), fallbackMiddleware("metrics"))

	globals := []string{"global-0", "auth", "audit", "metrics"}
	for i := 0; i < 5000; i++ {
		assertFallbackRequest(t, engine, fallbackRequestMatrix[i%len(fallbackRequestMatrix)], globals)
	}
}

func TestFallbackMiddlewareOrderPermutations(t *testing.T) {
	orders := [][]string{
		{"initial-use", "route", "no-route", "no-method", "dynamic-use"},
		{"route", "initial-use", "no-route", "no-method", "dynamic-use"},
		{"no-route", "no-method", "initial-use", "dynamic-use", "route"},
		{"dynamic-use", "no-route", "route", "initial-use", "no-method"},
		{"initial-use", "dynamic-use", "route", "no-route", "no-method"},
		{"no-route", "initial-use", "route", "dynamic-use", "no-method"},
	}

	for _, order := range orders {
		order := order
		t.Run(joinFallbackOrder(order), func(t *testing.T) {
			engine := newFallbackContractEngine()
			globals := make([]string, 0, 4)

			for _, operation := range order {
				switch operation {
				case "initial-use":
					engine.Use(fallbackMiddleware("global-0"))
					globals = append(globals, "global-0")
				case "dynamic-use":
					engine.Use(fallbackMiddleware("auth"), fallbackMiddleware("audit"), fallbackMiddleware("metrics"))
					globals = append(globals, "auth", "audit", "metrics")
				case "route":
					engine.GET("/api/orders/:id", fallbackTerminal("route", consts.StatusOK, "order"))
				case "no-route":
					engine.NoRoute(fallbackTerminal("no-route", consts.StatusNotFound, "not found"))
				case "no-method":
					engine.NoMethod(fallbackTerminal("no-method", consts.StatusMethodNotAllowed, "method not allowed"))
				default:
					t.Fatalf("unknown operation %q", operation)
				}
			}

			for _, tc := range fallbackRequestMatrix {
				assertFallbackRequest(t, engine, tc, globals)
			}
		})
	}
}

func TestFallbackCanonicalPathPreservesQuery(t *testing.T) {
	engine := newFallbackContractEngine()
	engine.GET("/api/orders/:id", fallbackTerminal("route", consts.StatusOK, "order"))

	trace := &fallbackTrace{}
	target := "/api//orders//42?audit=1&monitor=2"
	recorder := performFallbackRequest(engine, consts.MethodGet, target, trace)

	if recorder.Code != consts.StatusOK {
		t.Fatalf("status=%d body=%q", recorder.Code, recorder.Body.String())
	}

	for _, event := range trace.events {
		if event.Path != "/api/orders/42" || event.PathOriginal != "/api/orders/42" {
			t.Fatalf("canonical path mismatch: %+v", event)
		}
		if event.RawRequestURI != "/api/orders/42?audit=1&monitor=2" {
			t.Fatalf("canonical request URI/query mismatch: %+v", event)
		}
	}
}

func TestFallbackDefaultStatusesStillRunGlobalMiddleware(t *testing.T) {
	engine := newFallbackContractEngine()
	engine.GET("/api/orders/:id", fallbackTerminal("route", consts.StatusOK, "order"))
	engine.Use(fallbackMiddleware("global"))

	cases := []struct {
		method string
		target string
		code   int
		body   string
	}{
		{consts.MethodGet, "/missing/path", consts.StatusNotFound, "Not Found"},
		{consts.MethodPost, "/api/orders/42", consts.StatusMethodNotAllowed, "Method Not Allowed"},
	}

	for _, tc := range cases {
		trace := &fallbackTrace{}
		recorder := performFallbackRequest(engine, tc.method, tc.target, trace)
		if recorder.Code != tc.code {
			t.Fatalf("%s %s status=%d want %d body=%q", tc.method, tc.target, recorder.Code, tc.code, recorder.Body.String())
		}
		if recorder.Body.String() != tc.body {
			t.Fatalf("%s %s body=%q want %q", tc.method, tc.target, recorder.Body.String(), tc.body)
		}
		if names := trace.names(); !reflect.DeepEqual(names, []string{"global"}) {
			t.Fatalf("%s %s middleware=%v want [global]", tc.method, tc.target, names)
		}
	}
}

func joinFallbackOrder(order []string) string {
	result := ""
	for i, item := range order {
		if i > 0 {
			result += "_"
		}
		result += item
	}
	return result
}

func newFallbackBenchmarkEngine() *Engine {
	engine := newFallbackContractEngine()
	noop := func(_ context.Context, ctx *app.RequestContext) {
		ctx.Next(context.Background())
	}
	engine.Use(noop, noop, noop)
	engine.GET("/api/orders/:id", noop)
	engine.NoRoute(noop)
	engine.NoMethod(noop)
	engine.Use(noop, noop, noop)
	return engine
}

func BenchmarkFallbackMixedDispatch(b *testing.B) {
	engine := newFallbackBenchmarkEngine()
	requests := fallbackRequestMatrix

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		tc := requests[i%len(requests)]
		ctx := engine.ctxPool.Get().(*app.RequestContext)
		ctx.HTMLRender = engine.htmlRender
		ctx.Request.Header.SetMethod(tc.method)
		ctx.Request.Header.SetRequestURI(tc.path)
		ctx.Request.Header.Set("Host", "benchmark.example.com")

		engine.ServeHTTP(context.Background(), ctx)

		ctx.Reset()
		engine.ctxPool.Put(ctx)
	}
}

func TestFallbackRoutingPerformanceBudget(t *testing.T) {
	if os.Getenv("HERTZ_FALLBACK_PERF_BUDGET") != "1" {
		t.Skip("set HERTZ_FALLBACK_PERF_BUDGET=1 to run the throughput/P99 budget")
	}
	engine := newFallbackBenchmarkEngine()
	requests := fallbackRequestMatrix
	const requestCount = 50000

	latencies := make([]time.Duration, 0, requestCount)
	start := time.Now()
	for i := 0; i < requestCount; i++ {
		tc := requests[i%len(requests)]
		requestStart := time.Now()
		ctx := engine.ctxPool.Get().(*app.RequestContext)
		ctx.HTMLRender = engine.htmlRender
		ctx.Request.Header.SetMethod(tc.method)
		ctx.Request.Header.SetRequestURI(tc.path)
		ctx.Request.Header.Set("Host", "performance.example.com")
		engine.ServeHTTP(context.Background(), ctx)
		ctx.Reset()
		engine.ctxPool.Put(ctx)
		latencies = append(latencies, time.Since(requestStart))
	}
	elapsed := time.Since(start)

	sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })
	p99 := latencies[int(float64(len(latencies))*0.99)]
	throughput := float64(requestCount) / elapsed.Seconds()

	t.Logf("fallback mixed routing: throughput=%.0f req/s p50=%s p99=%s elapsed=%s",
		throughput, latencies[len(latencies)/2], p99, elapsed)

	if throughput < 100000 {
		t.Errorf("throughput %.0f req/s is below the accepted 100000 req/s floor", throughput)
	}
	if p99 > 15*time.Millisecond {
		t.Errorf("P99 latency %s exceeds the accepted 15ms ceiling", p99)
	}
}
