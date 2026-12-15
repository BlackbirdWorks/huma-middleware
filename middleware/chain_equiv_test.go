package middleware_test

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/propagation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/blackbirdworks/huma-middleware/middleware/accesslog"
	"github.com/blackbirdworks/huma-middleware/middleware/logging"
	"github.com/blackbirdworks/huma-middleware/middleware/recovery"
	"github.com/blackbirdworks/huma-middleware/middleware/tracing"
	"github.com/blackbirdworks/huma-middleware/testhelpers/fixtures"
	"github.com/blackbirdworks/huma-middleware/testhelpers/httpserver"
	"github.com/blackbirdworks/huma-middleware/testhelpers/logcapture"
)

const (
	eqItems  = "/items/7"
	eqHijack = "hijack"
	eqInput  = "0af7651916cd43dd8448eb211c80319c"
)

// eqSampler records only the span named "child": the server spans are not recorded, and their child is.
type eqSampler struct{}

func (eqSampler) ShouldSample(p sdktrace.SamplingParameters) sdktrace.SamplingResult {
	if p.Name == "child" {
		return sdktrace.SamplingResult{Decision: sdktrace.RecordAndSample}
	}

	return sdktrace.SamplingResult{Decision: sdktrace.Drop}
}

func (eqSampler) Description() string { return "eq" }

// eqCfg is one configuration of the chain.
type eqCfg struct {
	sampler  sdktrace.Sampler
	mutate   func(lv *slog.LevelVar)
	reqLevel *slog.Level
	name     string
	level    slog.Level
	emit     bool
	recovery bool
	noID     bool
}

// eqReq is one request of the set.
type eqReq struct{ name, method, target string }

func eqRequests() []eqReq {
	return []eqReq{
		{
			"matched",
			http.MethodGet,
			eqItems + "?x=1",
		},
		{"head", http.MethodHead, eqItems},
		{"404", http.MethodGet, "/nope"},
		{"405", http.MethodPost, eqItems},
		{"panic", http.MethodGet, "/boom"},
		{"panic-late", http.MethodGet, "/boom-late"},
		{"abort", http.MethodGet, "/abort"},
		{"hints", http.MethodGet, "/hints"},
		{"readfrom", http.MethodGet, "/readfrom"},
		{eqHijack, http.MethodGet, "/hijack"},
		{"gone", http.MethodGet, "/gone"},
		{"nowrite", http.MethodGet, "/nowrite"},
		{"flushed", http.MethodGet, "/flushed"},
	}
}

func eqConfigs() []eqCfg {
	errLvl := slog.LevelError

	return []eqCfg{
		{name: "always", level: slog.LevelInfo},
		{name: "always-recovery", level: slog.LevelInfo, recovery: true},
		{name: "no-request-id", level: slog.LevelInfo, noID: true},
		{name: "unrecorded-span-recorded-child", level: slog.LevelInfo, sampler: eqSampler{}},
		{name: "level-off", level: slog.LevelWarn},
		{name: "level-off-record-func", level: slog.LevelWarn, emit: true},
		{name: "request-logger-own-level", level: slog.LevelInfo, reqLevel: &errLvl},
		{
			name:   "level-raised-by-handler",
			level:  slog.LevelInfo,
			mutate: func(lv *slog.LevelVar) { lv.Set(slog.LevelError) },
		},
		{
			name:   "level-lowered-by-handler",
			level:  slog.LevelWarn,
			mutate: func(lv *slog.LevelVar) { lv.Set(slog.LevelInfo) },
		},
		{name: "record-func", level: slog.LevelInfo, emit: true},
	}
}

func eqJSON(w io.Writer, lv slog.Leveler) slog.Handler {
	return slog.NewJSONHandler(w, &slog.HandlerOptions{Level: lv, ReplaceAttr: func(g []string, a slog.Attr) slog.Attr {
		if len(g) == 0 && a.Key == slog.TimeKey {
			return slog.Attr{}
		}

		return a
	}})
}

// eqMux is the router of the set: one handler per behaviour the access log and the spans must report.
func eqMux(c eqCfg, lv *slog.LevelVar, tr trace.Tracer) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /items/{id}", func(w http.ResponseWriter, r *http.Request) {
		_, child := tr.Start(r.Context(), "child")
		child.End()
		logging.AddAttrs(r.Context(), slog.String("during", "d"))
		if c.mutate != nil {
			c.mutate(lv)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"a":1}`))
	})
	mux.HandleFunc("GET /boom", func(http.ResponseWriter, *http.Request) { panic("boom") })
	mux.HandleFunc("GET /boom-late", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte("abc"))
		panic("late")
	})
	mux.HandleFunc("GET /abort", func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) })
	mux.HandleFunc("GET /hints", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Link", "</x>; rel=preload")
		w.WriteHeader(http.StatusEarlyHints)
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte("final"))
	})
	mux.HandleFunc("GET /readfrom", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.Copy(w, strings.NewReader(strings.Repeat("r", 5000)))
	})
	mux.HandleFunc("GET /hijack", func(w http.ResponseWriter, _ *http.Request) {
		conn, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			panic(err)
		}
		_, _ = rw.WriteString("HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nhi")
		_ = rw.Flush()
		_ = conn.Close()
	})
	mux.HandleFunc("GET /gone", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_ = http.NewResponseController(w).Flush()
		<-r.Context().Done()
		_, _ = w.Write([]byte("late"))
	})
	mux.HandleFunc("GET /nowrite", func(http.ResponseWriter, *http.Request) {})
	mux.HandleFunc("GET /flushed", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("a"))
		_ = http.NewResponseController(w).Flush()
		_, _ = w.Write([]byte("bc"))
	})

	return mux
}

// eqRun is the chain of one run and what it recorded.
type eqRun struct {
	log     *logcapture.Buffer
	spans   *tracetest.InMemoryExporter
	metrics *sdkmetric.ManualReader
	emitted *[]string
	handler http.Handler
}

// eqChain builds the full server chain of the net/http form around the router: tracing, the request logger, the
// access log and the recovery, with a handler outside that adds attributes before the access log and one inside that
// adds them after the router returned.
func eqChain(c eqCfg) eqRun {
	run := eqRun{
		log:     &logcapture.Buffer{},
		spans:   tracetest.NewInMemoryExporter(),
		metrics: sdkmetric.NewManualReader(),
	}
	lv := &slog.LevelVar{}
	lv.Set(c.level)
	logger := slog.New(eqJSON(run.log, lv))
	sampler := c.sampler
	if sampler == nil {
		sampler = sdktrace.AlwaysSample()
	}
	tp := sdktrace.NewTracerProvider(sdktrace.WithSampler(sampler), sdktrace.WithSyncer(run.spans))
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(run.metrics))
	var tick atomic.Int64
	clock := func() time.Time { return time.Unix(1000, 0).Add(time.Duration(tick.Add(1)) * time.Millisecond) }
	aopts := []accesslog.Option{
		accesslog.WithClock(clock), accesslog.WithHeaders("User-Agent", "Authorization"),
		accesslog.WithRedactedHeaders("Authorization"),
	}
	if !c.noID {
		aopts = append(aopts, accesslog.WithRequestIDHeader("X-Request-ID"),
			accesslog.WithRequestIDGenerator(func() string { return "gen-1" }))
	}
	emitted := &[]string{}
	var emu sync.Mutex
	if c.emit {
		aopts = append(aopts, accesslog.WithRecordFunc(func(_ context.Context, _ *slog.Logger, r *accesslog.Record) {
			emu.Lock()
			defer emu.Unlock()
			*emitted = append(*emitted, fmt.Sprintf(
				"%s %s route=%q status=%d size=%d dur=%d rid=%q ua=%q h=%q",
				r.Method,
				r.Path,
				r.Route,
				r.Status,
				r.Size,
				r.Duration,
				r.RequestID,
				r.UserAgent,
				r.Header("User-Agent"),
			))
		}))
	}
	mux := eqMux(c, lv, tp.Tracer("df"))
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer logging.AddAttrs(r.Context(), slog.String("after", "a"))
		mux.ServeHTTP(w, r)
	})
	var h http.Handler = inner
	if c.recovery {
		h = recovery.Handler(recovery.WithLogger(logger))(h)
	}
	acc := accesslog.Handler(aopts...)(h)
	h = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		logging.AddAttrs(r.Context(), slog.String("before", "b"))
		acc.ServeHTTP(w, r)
	})
	lopts := []logging.Option{logging.WithLogger(logger)}
	if c.reqLevel != nil {
		own := eqJSON(run.log, c.reqLevel)
		lopts = append(lopts, logging.WithRequestEnrichLogs(func(*http.Request, *slog.Logger) *slog.Logger {
			return slog.New(own).With(slog.String("own", "yes"))
		}))
	}
	h = logging.Handler(h, lopts...)
	run.handler = tracing.Handler(h, tracing.WithTracerProvider(tp), tracing.WithMeterProvider(mp),
		tracing.WithPropagators(propagation.TraceContext{}), tracing.WithTrustedCaller())
	run.emitted = emitted

	return run
}

// eqClient sends the request and reports what the client saw.
func eqClient(t *testing.T, c eqCfg, rq eqReq, srvURL string, out *strings.Builder) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, rq.method, srvURL+rq.target, http.NoBody)
	require.NoError(t, err)
	req.Header.Set("Traceparent", "00-"+eqInput+"-b7ad6b7169203331-01")
	req.Header.Set("User-Agent", "df/1")
	req.Header.Set("Authorization", "secret")
	if !c.noID {
		req.Header.Set("X-Request-ID", "client-id")
	}
	if rq.name == eqHijack {
		conn, derr := (&net.Dialer{}).DialContext(ctx, "tcp", strings.TrimPrefix(srvURL, "http://"))
		require.NoError(t, derr)
		defer func() { _ = conn.Close() }()
		require.NoError(t, req.Write(conn))
		resp, rerr := http.ReadResponse(bufio.NewReader(conn), req)
		require.NoError(t, rerr)
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		fmt.Fprintf(out, "client: %d %q\n", resp.StatusCode, b)

		return
	}
	// A client of its own for the request: the shared default client keeps idle connections to ports that an earlier
	// server of another test closed, and a new server on the same port got a request on a dead connection (EOF).
	transport := &http.Transport{}
	defer transport.CloseIdleConnections()
	resp, err := (&http.Client{Transport: transport}).Do(req)
	if err != nil {
		fmt.Fprintf(out, "client err: %v\n", err != nil)

		return
	}
	defer func() { _ = resp.Body.Close() }()
	if rq.name == "gone" {
		cancel()
	}
	b, rerr := io.ReadAll(resp.Body)
	fmt.Fprintf(out, "client: %d len=%d err=%v tp=%q ct=%q\n", resp.StatusCode, len(b), rerr != nil,
		resp.Header.Get("Traceparent"), resp.Header.Get("Content-Type"))
}

var (
	eqSkippedSpanAttr = regexp.MustCompile(
		`^(net\.|network\.|server\.port|client\.address|client\.port|server\.address|http\.client_ip|` +
			`http\.request\.size|http\.response\.size)`,
	)
	eqSkippedMetricAttr = regexp.MustCompile(`^(server\.port|server\.address|network\.peer\.|client\.address)`)
)

// eqSpans reports the exported spans: name, trace, parent, status, events and attributes.
func eqSpans(out *strings.Builder, exp *tracetest.InMemoryExporter) {
	for _, s := range exp.GetSpans() {
		attrs := make([]string, 0, len(s.Attributes))
		for _, a := range s.Attributes {
			if k := string(a.Key); !eqSkippedSpanAttr.MatchString(k) {
				attrs = append(attrs, k+"="+a.Value.String())
			}
		}
		slices.Sort(attrs)
		evs := make([]string, 0, len(s.Events))
		for _, e := range s.Events {
			evs = append(evs, e.Name)
		}
		fmt.Fprintf(out, "span: %q kind=%v trace=%s parentValid=%v status=%v/%q events=%v attrs=%v\n", s.Name,
			s.SpanKind, s.SpanContext.TraceID(), s.Parent.IsValid(), s.Status.Code, s.Status.Description, evs, attrs)
	}
}

// eqMetrics reports the data points of the server duration metric: the attributes, route label included.
func eqMetrics(t *testing.T, out *strings.Builder, rd *sdkmetric.ManualReader) {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, rd.Collect(t.Context(), &rm))
	var ms []string
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			d, ok := m.Data.(metricdata.Histogram[float64])
			if !ok {
				continue
			}
			for _, dp := range d.DataPoints {
				var kv []string
				for _, a := range dp.Attributes.ToSlice() {
					if !eqSkippedMetricAttr.MatchString(string(a.Key)) {
						kv = append(kv, string(a.Key)+"="+a.Value.String())
					}
				}
				slices.Sort(kv)
				ms = append(ms, fmt.Sprintf("metric %s count=%d %v", m.Name, dp.Count, kv))
			}
		}
	}
	slices.Sort(ms)
	for _, m := range ms {
		fmt.Fprintln(out, m)
	}
}

// eqOne serves one request of the set through a new chain and server and reports everything observable.
func eqOne(t *testing.T, c eqCfg, rq eqReq, out *strings.Builder) {
	t.Helper()
	run := eqChain(c)
	done := make(chan struct{}, 1)
	srv := httpserver.StartWith(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() { done <- struct{}{} }()
		run.handler.ServeHTTP(w, r)
	}), httpserver.Options{ErrorHandler: slog.DiscardHandler})
	fmt.Fprintf(out, "=== %s / %s %s\n", c.name, rq.name, rq.target)
	eqClient(t, c, rq, srv.URL, out)
	<-done
	srv.Close()
	fmt.Fprintf(out, "logs:\n%s", run.log.String())
	for _, e := range *run.emitted {
		fmt.Fprintf(out, "emit: %s\n", e)
	}
	eqSpans(out, run.spans)
	eqMetrics(t, out, run.metrics)
}

var (
	eqAddr   = regexp.MustCompile(`127\.0\.0\.1:[0-9]+`)
	eqSpanID = regexp.MustCompile(`"span_id":"[0-9a-f]+"`)
	eqStack  = regexp.MustCompile(`,"stack":"(?:[^"\\]|\\.)*"`)
	eqTP     = regexp.MustCompile(`tp="00-` + eqInput + `-[0-9a-f]+-01"`)
)

// TestChainEquiv runs a set of requests through the full server chain (tracing, request logger, access log) in
// the net/http form, in several configurations, and compares what the client sees, the log records, the record
// function calls, the spans and the server metrics with what the chain gave before the allocation work of the pull
// request (fixtures chain/*.golden): every field of every record, the span names and attributes, and the route label
// of the metrics, also for spans that are not recorded.
func TestChainEquiv(t *testing.T) {
	t.Parallel()

	for _, c := range eqConfigs() {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()

			var out strings.Builder
			for _, rq := range eqRequests() {
				eqOne(t, c, rq, &out)
			}
			got := eqAddr.ReplaceAllString(out.String(), "ADDR")
			got = eqSpanID.ReplaceAllString(got, `"span_id":"S"`)
			got = eqStack.ReplaceAllString(got, "")
			got = eqTP.ReplaceAllString(got, "tp=TP")
			require.Equal(t, fixtures.String(t, "chain/"+c.name+".golden"), got)
		})
	}
}
