package tracing_test

import (
	"bufio"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/baggage"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/blackbirdworks/huma-middleware/middleware/tracing"
	"github.com/blackbirdworks/huma-middleware/testhelpers/httpserver"
)

// The differential test runs one corpus of requests through [tracing.Handler] and through the handler it replaced,
// the otelhttp handler configured the way the package configured it, and compares what each exports: the span (name,
// kind, status, every attribute, events, parent, links, trace flags) and the HTTP server metrics. otelhttp is a
// dependency of the tests only.

const (
	remoteTrace = "4bf92f3577b34da6a3ce929d0e0e4736"
	remoteSpan  = "00f067aa0ba902b7"
	sampled     = "00-" + remoteTrace + "-" + remoteSpan + "-01"
	unsampled   = "00-" + remoteTrace + "-" + remoteSpan + "-00"
)

// legacyUntrusted is the propagator wrapper the package used: no baggage of the caller.
type legacyUntrusted struct{ propagation.TextMapPropagator }

func (u legacyUntrusted) Extract(ctx context.Context, c propagation.TextMapCarrier) context.Context {
	return baggage.ContextWithBaggage(u.TextMapPropagator.Extract(ctx, c), baggage.FromContext(ctx))
}

// legacyHandler is the otelhttp based Handler of the package before it started the span itself.
func legacyHandler(
	next http.Handler,
	tp *sdktrace.TracerProvider,
	mp *sdkmetric.MeterProvider,
	trusted bool,
) http.Handler {
	var prop propagation.TextMapPropagator = propagation.TraceContext{}
	opts := []otelhttp.Option{otelhttp.WithTracerProvider(tp), otelhttp.WithMeterProvider(mp)}
	if !trusted {
		prop = legacyUntrusted{prop}
		opts = append(opts, otelhttp.WithPublicEndpointFn(func(*http.Request) bool { return true }))
	}
	opts = append(opts, otelhttp.WithPropagators(prop))
	inner := otelhttp.NewHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// the route of the pattern the mux matched goes on the span, and a panic is recorded, as the package did
		defer func() {
			if r.Pattern != "" {
				trace.SpanFromContext(r.Context()).
					SetAttributes(attribute.String("http.route", r.Pattern[strings.IndexByte(r.Pattern, '/'):]))
			}
		}()
		defer func() {
			if v := recover(); v != nil {
				span := trace.SpanFromContext(r.Context())
				if r.Pattern != "" {
					span.SetName(r.Method + " " + r.Pattern[strings.IndexByte(r.Pattern, '/'):])
				}
				err := &tracing.PanicError{Value: v}
				span.RecordError(err, trace.WithStackTrace(true))
				span.SetStatus(codes.Error, err.Error())
				span.SetAttributes(attribute.Int("http.response.status_code", http.StatusInternalServerError))
				panic(v)
			}
		}()
		next.ServeHTTP(w, r)
	}), "huma", opts...)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r2 := r.WithContext(r.Context())
		r2.Header = r.Header.Clone()
		r2.Header.Del("X-Forwarded-For")
		if lines := r.Header["X-Forwarded-For"]; trusted && len(lines) > 0 {
			_, last, _ := strings.Cut(lines[len(lines)-1], ",")
			if last == "" {
				last = lines[len(lines)-1]
			}
			r2.Header.Set("X-Forwarded-For", strings.TrimSpace(last))
		}
		defer func() {
			if r2.Pattern != "" {
				r.Pattern = r2.Pattern
			}
		}()
		inner.ServeHTTP(w, r2)
	})
}

// corpusMux is the application of the corpus: the answers of the rows.
func corpusMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/users/{id}", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = io.WriteString(w, "user "+r.PathValue("id"))
	})
	mux.HandleFunc("/status/{code}", func(w http.ResponseWriter, r *http.Request) {
		var code int
		_, _ = fmt.Sscan(r.PathValue("code"), &code)
		if code == 301 {
			w.Header().Set("Location", "/elsewhere")
		}
		w.WriteHeader(code)
	})
	mux.HandleFunc("/silent", func(http.ResponseWriter, *http.Request) {})
	mux.HandleFunc("/nohdr", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "no header") })
	mux.HandleFunc("/stream", func(w http.ResponseWriter, _ *http.Request) {
		for i := range 3 {
			_, _ = fmt.Fprintf(w, "data: %d\n\n", i)
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
		}
	})
	mux.HandleFunc("/early", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusEarlyHints)
		w.WriteHeader(http.StatusAccepted)
	})
	mux.HandleFunc("/panic", func(http.ResponseWriter, *http.Request) { panic("boom") })
	mux.HandleFunc("/hijack", func(w http.ResponseWriter, _ *http.Request) {
		conn, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)

			return
		}
		_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: x\r\n\r\nhello")
		_ = rw.Flush()
		_ = conn.Close()
	})

	return mux
}

type snapshot struct {
	Name, Kind, Status string
	Attrs, Events      []string
	Parent, Flags      string
	Links              []string
	Metrics            []string
}

func attrStrings(kvs []attribute.KeyValue, mask map[string]bool) []string {
	out := make([]string, 0, len(kvs))
	for _, kv := range kvs {
		v := kv.Value.String()
		if mask[string(kv.Key)] {
			v = "*"
		}
		out = append(out, string(kv.Key)+"="+v)
	}
	slices.Sort(out)

	return out
}

func relation(sc trace.SpanContext) string {
	return fmt.Sprintf("trace=%t span=%t remote=%t valid=%t", sc.TraceID().String() == remoteTrace,
		sc.SpanID().String() == remoteSpan, sc.IsRemote(), sc.IsValid())
}

func spanSnapshot(s tracetest.SpanStub, mask map[string]bool) snapshot {
	out := snapshot{
		Name:   s.Name,
		Kind:   s.SpanKind.String(),
		Status: fmt.Sprintf("%v %q", s.Status.Code, s.Status.Description),
		Attrs:  attrStrings(s.Attributes, mask),
		Parent: relation(s.Parent),
		Flags:  s.SpanContext.TraceFlags().String(),
	}
	for _, e := range s.Events {
		attrs := slices.DeleteFunc(slices.Clone(e.Attributes), func(kv attribute.KeyValue) bool {
			return kv.Key == "exception.stacktrace"
		})
		out.Events = append(out.Events, e.Name+" "+strings.Join(attrStrings(attrs, nil), ","))
	}
	for _, l := range s.Links {
		out.Links = append(out.Links, relation(l.SpanContext))
	}

	return out
}

func metricSnapshot(t *testing.T, reader *sdkmetric.ManualReader, mask map[string]bool) []string {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm))
	var out []string
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			h, ok := m.Data.(metricdata.Histogram[float64])
			require.True(t, ok, m.Name)
			for _, dp := range h.DataPoints {
				out = append(
					out,
					fmt.Sprintf("%s unit=%s desc=%q count=%d bounds=%v attrs=%v", m.Name, m.Unit, m.Description,
						dp.Count, dp.Bounds, attrStrings(dp.Attributes.ToSlice(), mask)),
				)
			}
		}
	}
	slices.Sort(out)

	return out
}

// signalExporter tells when a span was exported, so a test of a real connection waits on a channel.
type signalExporter struct {
	*tracetest.InMemoryExporter
	done chan struct{}
}

func (e signalExporter) ExportSpans(ctx context.Context, spans []sdktrace.ReadOnlySpan) error {
	err := e.InMemoryExporter.ExportSpans(ctx, spans)
	e.done <- struct{}{}

	return err
}

type diffRow struct {
	name    string
	method  string
	target  string
	headers [][2]string
	host    string
	remote  string
	proto   [3]string // Proto, ProtoMajor, ProtoMinor as text; empty for HTTP/1.1
	body    string
	chunked bool
	https   bool
	trusted bool
	// parentBased makes the sampler follow the parent
	parentBased bool
	// wantSpans is -1 when no span is exported (the sampler drops it), else one is
	wantSpans int
	// real runs the row on a real connection (its address and port are masked)
	real bool
}

func (row diffRow) request(ctx context.Context) *http.Request {
	method := row.method
	if method == "" {
		method = http.MethodGet
	}
	var body io.Reader = http.NoBody
	if row.body != "" {
		body = strings.NewReader(row.body)
	}
	req := httptest.NewRequestWithContext(ctx, method, row.target, body)
	if row.chunked {
		req.ContentLength = -1
		req.TransferEncoding = []string{"chunked"}
	}
	for _, h := range row.headers {
		req.Header.Add(h[0], h[1])
	}
	if row.host != "" {
		req.Host = row.host
	}
	if row.remote != "" {
		req.RemoteAddr = row.remote
	}
	if row.proto[0] != "" {
		req.Proto = row.proto[0]
		_, _ = fmt.Sscan(row.proto[1], &req.ProtoMajor)
		_, _ = fmt.Sscan(row.proto[2], &req.ProtoMinor)
	}
	if row.https {
		req.TLS = &tls.ConnectionState{}
	}

	return req
}

// observed is what one implementation exported for a row.
type observed struct {
	spans   []snapshot
	metrics []string
}

func (row diffRow) run(t *testing.T, legacy bool) observed {
	t.Helper()
	exp := signalExporter{tracetest.NewInMemoryExporter(), make(chan struct{}, 8)}
	reader := sdkmetric.NewManualReader()
	sampler := sdktrace.Sampler(sdktrace.AlwaysSample())
	if row.parentBased {
		sampler = sdktrace.ParentBased(sdktrace.AlwaysSample())
	}
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp), sdktrace.WithSampler(sampler))
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() {
		assert.NoError(t, tp.Shutdown(context.Background()))
		assert.NoError(t, mp.Shutdown(context.Background()))
	})

	var h http.Handler
	if legacy {
		h = legacyHandler(corpusMux(), tp, mp, row.trusted)
	} else {
		opts := []tracing.Option{
			tracing.WithTracerProvider(
				tp,
			),
			tracing.WithMeterProvider(mp),
			tracing.WithPropagators(propagation.TraceContext{}),
		}
		if row.trusted {
			opts = append(opts, tracing.WithTrustedCaller())
		}
		h = tracing.Handler(corpusMux(), opts...)
	}

	mask := map[string]bool{}
	if row.real {
		srv := httpserver.Start(t, h)
		row.exchange(t, srv.Listener.Addr().String())
		<-exp.done
		for _, k := range []string{"network.peer.port", "server.port", "server.address", "client.address", "network.peer.address"} {
			mask[k] = true
		}
	} else {
		func() {
			defer func() { _ = recover() }() // the /panic rows
			h.ServeHTTP(httptest.NewRecorder(), row.request(context.Background()))
		}()
	}

	var out observed
	for _, s := range exp.GetSpans() {
		out.spans = append(out.spans, spanSnapshot(s, mask))
	}
	out.metrics = metricSnapshot(t, reader, mask)

	return out
}

// exchange sends the request of the row over a real connection and reads the answer to its end.
func (row diffRow) exchange(t *testing.T, addr string) {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	require.NoError(t, err)
	defer conn.Close()
	method := row.method
	if method == "" {
		method = http.MethodGet
	}
	fmt.Fprintf(conn, "%s %s HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n", method, row.target, addr)
	for _, hd := range row.headers {
		fmt.Fprintf(conn, "%s: %s\r\n", hd[0], hd[1])
	}
	if row.chunked {
		fmt.Fprint(conn, "Transfer-Encoding: chunked\r\n\r\n5\r\nhello\r\n0\r\n\r\n")
	} else {
		fmt.Fprint(conn, "\r\n")
	}
	_, _ = io.Copy(io.Discard, bufio.NewReader(conn))
}

func TestDifferential(t *testing.T) {
	t.Parallel()

	tests := []diffRow{
		{name: "get", target: "/users/42"},
		{name: "get with query", target: "/users/42?a=b&c=d"},
		{name: "signed query is redacted", target: "/users/42?X-Amz-Signature=abc&sig=zzz&ok=1;sig=q&%73ig=w"},
		{
			name:    "post body",
			method:  http.MethodPost,
			target:  "/users/1",
			body:    "hello world",
			headers: [][2]string{{"Content-Type", "text/plain"}},
		},
		{name: "put chunked", method: http.MethodPut, target: "/users/1", body: "chunked body", chunked: true},
		{name: "delete", method: http.MethodDelete, target: "/users/1"},
		{name: "head", method: http.MethodHead, target: "/users/1"},
		{name: "options", method: http.MethodOptions, target: "/users/1"},
		{name: "made up method", method: "BREW", target: "/users/1"},
		{name: "lower case method", method: "get", target: "/users/1"},
		{name: "user agent", target: "/users/1", headers: [][2]string{{"User-Agent", "curl/8.0"}}},
		{
			name:    "forwarded for untrusted",
			target:  "/users/1",
			headers: [][2]string{{"X-Forwarded-For", "203.0.113.9, 198.51.100.2"}},
		},
		{
			name:    "forwarded for trusted",
			target:  "/users/1",
			trusted: true,
			headers: [][2]string{{"X-Forwarded-For", "203.0.113.9, 198.51.100.2"}},
		},
		{
			name:    "forwarded header ignored",
			target:  "/users/1",
			trusted: true,
			headers: [][2]string{{"Forwarded", "for=203.0.113.9"}},
		},
		{name: "ipv6 peer", target: "/users/1", remote: "[2001:db8::1]:4321"},
		{name: "ipv4 peer without port", target: "/users/1", remote: "192.0.2.7"},
		{name: "host with port", target: "/users/1", host: "example.com:8080"},
		{name: "host default port", target: "/users/1", host: "example.com:80"},
		{name: "host without port", target: "/users/1", host: "example.com"},
		{name: "ipv6 host", target: "/users/1", host: "[2001:db8::2]:9000"},
		{name: "bracket host without port", target: "/users/1", host: "[::1]"},
		{name: "host with many colons", target: "/users/1", host: "a:b:c"},
		{name: "host with bad port", target: "/users/1", host: "example.com:99999"},
		{name: "host with open bracket", target: "/users/1", host: "[bad"},
		{name: "host with port only", target: "/users/1", host: ":8080"},
		{name: "host with empty port", target: "/users/1", host: "example.com:"},
		{name: "spdy", target: "/users/1", proto: [3]string{"SPDY/3", "3", "0"}},
		{name: "quic", target: "/users/1", proto: [3]string{"QUIC/1", "1", "0"}},
		{name: "other protocol", target: "/users/1", proto: [3]string{"FOO/1", "1", "0"}},
		{name: "no protocol", target: "/users/1", proto: [3]string{"-", "1", "0"}},
		{name: "tls", target: "/users/1", https: true, host: "example.com:443"},
		{name: "http2", target: "/users/1", proto: [3]string{"HTTP/2.0", "2", "0"}, https: true},
		{name: "http1.0", target: "/users/1", proto: [3]string{"HTTP/1.0", "1", "0"}},
		{name: "status 200 silent", target: "/silent"},
		{name: "status 204", target: "/status/204"},
		{name: "status 301", target: "/status/301"},
		{name: "status 400", target: "/status/400"},
		{name: "status 404", target: "/status/404"},
		{name: "status 500", target: "/status/500"},
		{name: "status 599", target: "/status/599"},
		{name: "write without header", target: "/nohdr"},
		{name: "interim status", target: "/early"},
		{name: "streamed response", target: "/stream"},
		{name: "no route", target: "/nowhere"},
		{name: "panic", target: "/panic"},
		{
			name:    "remote sampled parent trusted",
			target:  "/users/1",
			trusted: true,
			headers: [][2]string{{"Traceparent", sampled}},
		},
		{
			name:        "remote unsampled parent trusted",
			target:      "/users/1",
			trusted:     true,
			parentBased: true,
			wantSpans:   -1,
			headers:     [][2]string{{"Traceparent", unsampled}},
		},
		{
			name:        "remote sampled parent trusted parent based",
			target:      "/users/1",
			trusted:     true,
			parentBased: true,
			headers:     [][2]string{{"Traceparent", sampled}},
		},
		{name: "remote sampled parent untrusted", target: "/users/1", headers: [][2]string{{"Traceparent", sampled}}},
		{
			name:        "remote unsampled parent untrusted",
			target:      "/users/1",
			parentBased: true,
			headers:     [][2]string{{"Traceparent", unsampled}},
		},
		{name: "no parent", target: "/users/1", trusted: true},
		{
			name:    "baggage untrusted",
			target:  "/users/1",
			headers: [][2]string{{"Baggage", "k=v"}, {"Traceparent", sampled}},
		},
		{name: "real stream", target: "/stream", real: true},
		{name: "real hijack", target: "/hijack", real: true},
		{name: "real chunked", method: http.MethodPost, target: "/users/9?x=1", chunked: true, real: true},
		{
			name:    "real forwarded for trusted",
			target:  "/users/9",
			trusted: true,
			real:    true,
			headers: [][2]string{{"X-Forwarded-For", "203.0.113.9"}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			want := tt.run(t, true)
			got := tt.run(t, false)

			if tt.wantSpans >= 0 {
				assert.Len(t, want.spans, 1, "legacy span count")
			} else {
				assert.Empty(t, want.spans, "legacy span count")
			}
			assert.Equal(t, want.spans, got.spans, "spans")
			assert.Equal(t, want.metrics, got.metrics, "metrics")
		})
	}
}
