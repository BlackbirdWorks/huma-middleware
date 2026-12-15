package tracing_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humago"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/blackbirdworks/huma-middleware/middleware/tracing"
	"github.com/blackbirdworks/huma-middleware/testhelpers/httpserver"
)

const (
	forwardedAddr = "7.7.7.7"
	peerAddr      = "192.0.2.1"
	attackerTrace = "4bf92f3577b34da6a3ce929d0e0e4736"
	attackerSpan  = "00f067aa0ba902b7"
	attackerState = "evil=1"
	attackerBag   = "tenant=admin"
)

// seen is what the downstream server of a handler received.
type seen struct {
	traceparent, tracestate, baggage string
}

// serverForm builds a server of one form (huma middleware or net/http wrapper) whose one route calls a downstream
// server with the context of its request, as a handler of the operator does, and reports what the downstream got.
type serverForm func(t *testing.T, opts []tracing.Option, call http.HandlerFunc) http.Handler

func forms() map[string]serverForm {
	return map[string]serverForm{
		"huma": func(_ *testing.T, opts []tracing.Option, call http.HandlerFunc) http.Handler {
			mux := http.NewServeMux()
			api := humago.New(mux, huma.DefaultConfig("t", "1"))
			api.UseMiddleware(tracing.New(opts...))
			huma.Get(api, "/x", func(ctx context.Context, _ *struct{}) (*struct{}, error) {
				callDownstream(ctx, call)

				return &struct{}{}, nil
			})

			return mux
		},
		"handler": func(_ *testing.T, opts []tracing.Option, _ http.HandlerFunc) http.Handler {
			return tracing.Handler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusNoContent)
			}), opts...)
		},
	}
}

// callDownstream sends a request to the downstream server of the test with the propagator of the test.
func callDownstream(ctx context.Context, downstream http.HandlerFunc) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/down", http.NoBody)
	propagation.NewCompositeTextMapPropagator(propagation.TraceContext{}, propagation.Baggage{}).
		Inject(ctx, propagation.HeaderCarrier(req.Header))
	downstream(rec, req)
}

func runTrustOfTheIncomingTrace(t *testing.T) {
	t.Helper()

	tests := []struct {
		name        string
		opts        []tracing.Option
		wantSameID  bool
		wantBaggage bool
		wantLinks   int
	}{
		{name: "default", wantLinks: 1},
		{
			name:        "trusted caller",
			opts:        []tracing.Option{tracing.WithTrustedCaller()},
			wantSameID:  true,
			wantBaggage: true,
		},
	}
	for _, tt := range tests {
		for _, http2 := range []bool{false, true} {
			name := tt.name + map[bool]string{false: " http1", true: " http2"}[http2]
			t.Run(name, func(t *testing.T) {
				t.Parallel()

				exp := tracetest.NewInMemoryExporter()
				tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
				t.Cleanup(func() { assert.NoError(t, tp.Shutdown(context.Background())) })
				opts := append([]tracing.Option{
					tracing.WithTracerProvider(tp),
					tracing.WithPropagators(propagation.NewCompositeTextMapPropagator(
						propagation.TraceContext{}, propagation.Baggage{})),
				}, tt.opts...)

				got := make(chan seen, 1)
				down := func(_ http.ResponseWriter, r *http.Request) {
					got <- seen{r.Header.Get("Traceparent"), r.Header.Get("Tracestate"), r.Header.Get("Baggage")}
				}
				srv := httpserver.StartWith(t, forms()["huma"](t, opts, down), httpserver.Options{HTTP2: http2})
				req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL+"/x", http.NoBody)
				require.NoError(t, err)
				req.Header.Set("Traceparent", "00-"+attackerTrace+"-"+attackerSpan+"-01")
				req.Header.Set("Tracestate", attackerState)
				req.Header.Set("Baggage", attackerBag)
				resp, err := srv.Client().Do(req)
				require.NoError(t, err)
				require.NoError(t, resp.Body.Close())

				out := <-got
				spans := exp.GetSpans()
				require.Len(t, spans, 1)
				assert.Equal(t, tt.wantSameID, strings.Contains(out.traceparent, attackerTrace), "trace id sent on")
				assert.Equal(t, tt.wantSameID, strings.Contains(out.tracestate, attackerState), "tracestate sent on")
				assert.Equal(t, tt.wantBaggage, strings.Contains(out.baggage, attackerBag), "baggage sent on")
				assert.Len(t, spans[0].Links, tt.wantLinks)
				if tt.wantLinks > 0 {
					link := spans[0].Links[0].SpanContext
					assert.Equal(t, attackerTrace, link.TraceID().String())
					assert.Equal(t, attackerSpan, link.SpanID().String())
					assert.False(t, spans[0].Parent.IsValid())
					assert.NotEqual(t, attackerTrace, spans[0].SpanContext.TraceID().String())
				}
			})
		}
	}
}

func runClientCannotForceSampling(t *testing.T) {
	t.Helper()

	tests := []struct {
		name      string
		opts      []tracing.Option
		wantSpans int
	}{
		{name: "default ignores the sampled flag", wantSpans: 0},
		{name: "trusted caller decides", opts: []tracing.Option{tracing.WithTrustedCaller()}, wantSpans: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			exp := tracetest.NewInMemoryExporter()
			tp := sdktrace.NewTracerProvider(
				sdktrace.WithSyncer(exp),
				sdktrace.WithSampler(sdktrace.ParentBased(sdktrace.NeverSample())),
			)
			t.Cleanup(func() { assert.NoError(t, tp.Shutdown(context.Background())) })
			opts := append([]tracing.Option{
				tracing.WithTracerProvider(tp), tracing.WithPropagators(propagation.TraceContext{}),
			}, tt.opts...)
			h := forms()["huma"](t, opts, func(http.ResponseWriter, *http.Request) {})
			rec := httptest.NewRecorder()
			req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/x", http.NoBody)
			req.Header.Set("Traceparent", "00-"+attackerTrace+"-"+attackerSpan+"-01")
			h.ServeHTTP(rec, req)
			assert.Len(t, exp.GetSpans(), tt.wantSpans)
		})
	}
}

func runClientAddressFromForwardedFor(t *testing.T) {
	t.Helper()

	long := strings.Repeat("1.1.1.1, ", 7000) // more than 60 KiB
	tests := []struct {
		name    string
		want    string
		lines   []string
		trusted bool
	}{
		{name: "untrusted takes the peer", lines: []string{"6.6.6.6"}, want: peerAddr},
		{name: "right-most entry", lines: []string{"6.6.6.6, 7.7.7.7"}, trusted: true, want: forwardedAddr},
		{name: "last line", lines: []string{"6.6.6.6", "8.8.8.8, 9.9.9.9"}, trusted: true, want: "9.9.9.9"},
		{name: "ipv6 with port", lines: []string{"[2001:db8::1]:443"}, trusted: true, want: "2001:db8::1"},
		{name: "not an address", lines: []string{"6.6.6.6, bad"}, trusted: true, want: peerAddr},
		{name: "empty entry", lines: []string{"6.6.6.6,"}, trusted: true, want: peerAddr},
		{name: "hostile length", lines: []string{long + "5.5.5.5"}, trusted: true, want: "5.5.5.5"},
		{
			name:    "hostile entry",
			lines:   []string{"1.1.1.1, " + strings.Repeat("9", 70000)},
			trusted: true,
			want:    peerAddr,
		},
	}
	for form, build := range forms() {
		for _, tt := range tests {
			t.Run(form+" "+tt.name, func(t *testing.T) {
				t.Parallel()

				exp := tracetest.NewInMemoryExporter()
				tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
				t.Cleanup(func() { assert.NoError(t, tp.Shutdown(context.Background())) })
				opts := []tracing.Option{
					tracing.WithTracerProvider(tp),
					tracing.WithPropagators(xffFields{}),
				}
				if tt.trusted {
					opts = append(opts, tracing.WithTrustedCaller())
				}
				h := build(t, opts, func(http.ResponseWriter, *http.Request) {})
				req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/x", http.NoBody)
				req.Header["X-Forwarded-For"] = tt.lines
				h.ServeHTTP(httptest.NewRecorder(), req)

				spans := exp.GetSpans()
				require.Len(t, spans, 1)
				client, _ := attr(spans[0].Attributes, "client.address")
				assert.Equal(t, tt.want, client.AsString())
			})
		}
	}
}

// attrSampler records the attributes the sampler is given at the start of a span, and samples everything.
type attrSampler struct {
	seen chan []attribute.KeyValue
}

func (a attrSampler) ShouldSample(p sdktrace.SamplingParameters) sdktrace.SamplingResult {
	select {
	case a.seen <- p.Attributes:
	default:
	}

	return sdktrace.SamplingResult{Decision: sdktrace.RecordAndSample}
}

func (attrSampler) Description() string { return "attributes" }

// runSamplerSeesTheClientAddressOfTheConnection checks that the client.address a sampler is given when the span starts
// is the address that can be believed, and that the application still sees the header the client sent.
func runSamplerSeesTheClientAddressOfTheConnection(t *testing.T) {
	t.Helper()

	tests := []struct {
		name    string
		want    string
		trusted bool
	}{
		{name: "untrusted", want: peerAddr},
		{name: "trusted", want: forwardedAddr, trusted: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			sampler := attrSampler{seen: make(chan []attribute.KeyValue, 1)}
			tp := sdktrace.NewTracerProvider(sdktrace.WithSampler(sampler))
			t.Cleanup(func() { assert.NoError(t, tp.Shutdown(context.Background())) })
			opts := []tracing.Option{
				tracing.WithTracerProvider(tp),
				tracing.WithPropagators(propagation.TraceContext{}),
			}
			if tt.trusted {
				opts = append(opts, tracing.WithTrustedCaller())
			}
			var header string
			h := tracing.Handler(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				header = r.Header.Get("X-Forwarded-For")
			}), opts...)
			req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/x", http.NoBody)
			req.Header.Set("X-Forwarded-For", "6.6.6.6, 7.7.7.7")
			h.ServeHTTP(httptest.NewRecorder(), req)

			client, _ := attr(<-sampler.seen, "client.address")
			assert.Equal(t, tt.want, client.AsString())
			assert.Equal(t, "6.6.6.6, 7.7.7.7", header, "the application gets the header as it was sent")
		})
	}
}

// xffFields is a propagator that names X-Forwarded-For among its fields: that must not make the header trusted.
type xffFields struct{ propagation.TraceContext }

func (xffFields) Fields() []string { return []string{"traceparent", "X-Forwarded-For"} }
