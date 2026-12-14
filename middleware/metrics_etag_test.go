package middleware_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	semconv "go.opentelemetry.io/otel/semconv/v1.26.0"

	"github.com/blackbirdworks/huma-middleware/middleware/accesslog"
	"github.com/blackbirdworks/huma-middleware/middleware/compression"
	"github.com/blackbirdworks/huma-middleware/middleware/etag"
	"github.com/blackbirdworks/huma-middleware/middleware/logging"
	"github.com/blackbirdworks/huma-middleware/middleware/metrics"
	"github.com/blackbirdworks/huma-middleware/middleware/recovery"
	"github.com/blackbirdworks/huma-middleware/middleware/tracing"
	"github.com/blackbirdworks/huma-middleware/testhelpers/httpserver"
	"github.com/blackbirdworks/huma-middleware/testhelpers/promtest"
)

const (
	gzipName    = "gzip"
	zstdName    = "zstd"
	tagV1       = `"v1"`
	pathDoc     = "/doc"
	pathGone    = "/gone"
	pathFlushed = "/flushed"
	pathBad     = "/bad"
	pathLate    = "/late"
)

type tagged struct {
	Body struct {
		Items []string `json:"items"`
	}
	Status int
}

// chainOutcome is what every layer says about one request: the client, the access log, the metrics and the span.
type chainOutcome struct {
	// series are the requests_total series by code.
	series   map[string]int
	etag     string
	encoding string
	// responseSum is the sum of the response size histogram: the bytes the client read.
	responseSum float64
	status      int
	bodyBytes   int
	// accessStatus and accessBytes are the access record.
	accessStatus int
	accessBytes  int
	// spanStatus is the http.response.status_code of the span: 0 when it has none.
	spanStatus int
	// spanError is whether the span has the error status.
	spanError bool
	// readFailed is whether the client could not read the body to its end (the connection was aborted).
	readFailed bool
}

// codec is one way to send the request: the coding the client asks for and the protocol.
type codec struct {
	name  string
	http2 bool
}

// anySize is a size that depends on the body (the address of the server is in it): every layer must report the bytes
// the client read, which are not zero.
const anySize = -1

// outRequest is one request of a row.
type outRequest struct {
	order, method, path string
	match               bool
}

// orderRow is one request of [TestOrders] and what every order says about it.
type orderRow struct {
	// wants has one outcome for each order; a zero size is a body that is not sent
	wants  map[string]chainOutcome
	name   string
	method string
	path   string
	match  bool
}

// chainOrders are the places of the validator, and of compression, in the chain.
func chainOrders() []string {
	return []string{chainValidatorInOperation, chainValidatorAfter, "compression after validator"}
}

// orderRows are the rows of [TestOrders] for a codec.
func orderRows(cd codec) []orderRow {
	const weakV1 = `W/"v1"`

	orders := chainOrders()

	served := func(etagValue string, compressed bool, status, size int, code string) chainOutcome {
		encoding := ""
		if compressed {
			encoding = cd.name
		}

		return chainOutcome{
			etag: etagValue, encoding: encoding, status: status, bodyBytes: size,
			accessStatus: status, accessBytes: size, series: map[string]int{code: 1}, responseSum: float64(size),
			spanStatus: status, spanError: status >= http.StatusInternalServerError,
		}
	}

	return []orderRow{
		{
			name: "plain 200", method: http.MethodGet, path: pathDoc,
			wants: map[string]chainOutcome{
				orders[0]: served(weakV1, true, http.StatusOK, anySize, "200"),
				orders[1]: served(weakV1, true, http.StatusOK, anySize, "200"),
				// compression cannot see the tag that an outer middleware sets: it stays strong on compressed bytes
				orders[2]: served(tagV1, true, http.StatusOK, anySize, "200"),
			},
		},
		{
			name: "304", method: http.MethodGet, path: pathDoc, match: true,
			wants: map[string]chainOutcome{
				orders[0]: served(tagV1, false, http.StatusNotModified, 0, "304"),
				orders[1]: served(tagV1, false, http.StatusNotModified, 0, "304"),
				orders[2]: served(tagV1, false, http.StatusNotModified, 0, "304"),
			},
		},
		{
			name: "head 304", method: http.MethodHead, path: pathDoc, match: true,
			wants: map[string]chainOutcome{
				orders[0]: served(tagV1, false, http.StatusNotModified, 0, "304"),
				orders[1]: served(tagV1, false, http.StatusNotModified, 0, "304"),
				orders[2]: served(tagV1, false, http.StatusNotModified, 0, "304"),
			},
		},
		{
			// net/http sends no body for HEAD, whatever the handler writes: the access log and the metrics say so too
			name: "head 200", method: http.MethodHead, path: pathDoc,
			wants: map[string]chainOutcome{
				orders[0]: served(tagV1, false, http.StatusOK, 0, "200"),
				orders[1]: served(tagV1, false, http.StatusOK, 0, "200"),
				orders[2]: served(tagV1, false, http.StatusOK, 0, "200"),
			},
		},
		{
			// net/http refuses a status outside 100 to 999 (a panic): nothing was sent, so the recovery answers 500
			name: "status refused by net/http", method: http.MethodGet, path: pathBad,
			wants: map[string]chainOutcome{
				orders[0]: served("", false, http.StatusInternalServerError, anySize, "500"),
				orders[1]: served("", false, http.StatusInternalServerError, anySize, "500"),
				orders[2]: served("", false, http.StatusInternalServerError, anySize, "500"),
			},
		},
		{
			name: "stream flushed first, 304", method: http.MethodGet, path: pathFlushed, match: true,
			wants: map[string]chainOutcome{
				orders[0]: served(tagV1, false, http.StatusNotModified, 0, "304"),
				orders[1]: served(tagV1, false, http.StatusNotModified, 0, "304"),
			},
		},
		{
			// a tag named before an error never reaches the client: no validator and no 304 for a 404
			name: "error after a tag", method: http.MethodGet, path: pathGone, match: true,
			wants: map[string]chainOutcome{
				orders[0]: served("", true, http.StatusNotFound, anySize, "404"),
				orders[1]: served("", true, http.StatusNotFound, anySize, "404"),
				orders[2]: served("", true, http.StatusNotFound, anySize, "404"),
			},
		},
		{
			name: "panic before the answer", method: http.MethodGet, path: pathBoom, match: true,
			wants: map[string]chainOutcome{
				orders[0]: served("", false, http.StatusInternalServerError, anySize, "500"),
				orders[1]: served("", false, http.StatusInternalServerError, anySize, "500"),
				orders[2]: served("", false, http.StatusInternalServerError, anySize, "500"),
			},
		},
		{
			// the answer started (a flush) and then the handler panics: the recovery aborts the connection, so the
			// client has the status and a body that ends early, and every layer counts the status that was sent
			name: "panic after the answer started", method: http.MethodGet, path: pathLate,
			wants: map[string]chainOutcome{
				orders[0]: aborted(cd.name),
				orders[1]: aborted(cd.name),
				orders[2]: aborted(cd.name),
			},
		},
	}
}

// TestOrders sends requests through the tracing middleware, the metrics middleware, the access log, recovery,
// compression and the etag validator, in the orders that make sense and with every coding and over HTTP/1.1 and HTTP/2,
// and checks that the client, the access log, the metrics and the span agree.
func TestOrders(t *testing.T) {
	t.Parallel()

	codecs := []codec{
		{name: gzipName},
		{name: "br"},
		{name: zstdName},
		{name: gzipName, http2: true},
	}

	for _, cd := range codecs {
		proto := "h1"
		if cd.http2 {
			proto = "h2"
		}

		for _, order := range chainOrders() {
			for _, tt := range orderRows(cd) {
				want, ok := tt.wants[order]
				if !ok {
					continue
				}

				t.Run(proto+"/"+cd.name+"/"+order+"/"+tt.name, func(t *testing.T) {
					t.Parallel()

					got := outcomeOf(t, cd, outRequest{order: order, method: tt.method, path: tt.path, match: tt.match})

					if want.bodyBytes == anySize {
						require.Positive(t, got.bodyBytes)

						want.bodyBytes, want.accessBytes = got.bodyBytes, got.bodyBytes
						want.responseSum = float64(got.bodyBytes)
					}

					assert.Equal(t, want, got)
				})
			}
		}
	}
}

// aborted is the outcome of an answer that started with a 202 and then panicked: the recovery cuts the connection.
func aborted(encoding string) chainOutcome {
	return chainOutcome{
		series: map[string]int{
			"202": 1,
		},
		encoding:     encoding,
		status:       http.StatusAccepted,
		accessStatus: http.StatusAccepted,
		spanStatus:   http.StatusAccepted,
		spanError:    true,
		readFailed:   true,
		bodyBytes:    anySize,
		accessBytes:  anySize,
	}
}

// registerTagged registers the operations of the chain rows: every one names the tag "v1" first.
func registerTagged(api huma.API, middlewares huma.Middlewares) {
	items := make([]string, 200)
	for i := range items {
		items[i] = "item-value"
	}

	huma.Register(api, huma.Operation{
		OperationID: "get-doc", Method: http.MethodGet, Path: pathDoc, Middlewares: middlewares,
	},
		func(ctx context.Context, _ *struct{}) (*tagged, error) {
			if etag.Revalidate(ctx, `"v1"`) {
				return &tagged{Status: http.StatusNotModified}, nil
			}

			out := &tagged{Status: http.StatusOK}
			out.Body.Items = items

			return out, nil
		})
	huma.Register(api, huma.Operation{
		OperationID: "get-bad", Method: http.MethodGet, Path: pathBad, Middlewares: middlewares,
	},
		func(context.Context, *struct{}) (*tagged, error) {
			return &tagged{Status: 1000}, nil
		})
	huma.Register(api, huma.Operation{
		OperationID: "get-gone", Method: http.MethodGet, Path: pathGone, Middlewares: middlewares,
	},
		func(ctx context.Context, _ *struct{}) (*tagged, error) {
			etag.Revalidate(ctx, `"v1"`)

			return nil, huma.Error404NotFound("gone")
		})
	huma.Register(api, huma.Operation{
		OperationID: "get-boom", Method: http.MethodGet, Path: pathBoom, Middlewares: middlewares,
	},
		func(ctx context.Context, _ *struct{}) (*tagged, error) {
			etag.Revalidate(ctx, `"v1"`)

			panic("boom")
		})
	huma.Register(api, huma.Operation{
		OperationID: "get-late", Method: http.MethodGet, Path: pathLate, Middlewares: middlewares,
	},
		func(context.Context, *struct{}) (*huma.StreamResponse, error) {
			return &huma.StreamResponse{Body: func(hc huma.Context) {
				hc.SetStatus(http.StatusAccepted)
				hc.SetHeader("Content-Type", "text/plain")
				_, _ = io.WriteString(hc.BodyWriter(), "partial")

				if flusher, ok := hc.BodyWriter().(http.Flusher); ok {
					flusher.Flush()
				}

				panic("late")
			}}, nil
		})
	huma.Register(api, huma.Operation{
		OperationID: "get-flushed", Method: http.MethodGet, Path: pathFlushed, Middlewares: middlewares,
	},
		func(ctx context.Context, _ *struct{}) (*huma.StreamResponse, error) {
			etag.Revalidate(ctx, `"v1"`)

			return &huma.StreamResponse{Body: func(hc huma.Context) {
				hc.SetHeader("Content-Type", "text/plain")

				if flusher, ok := hc.BodyWriter().(http.Flusher); ok {
					flusher.Flush()
				}

				_, _ = io.WriteString(hc.BodyWriter(), strings.Repeat("streamed ", 50))
			}}, nil
		})
}

// accessRecord is the status and the response size of the access record in the log.
func accessRecord(t *testing.T, logs string) (int, int) {
	t.Helper()

	for line := range strings.SplitSeq(strings.TrimSpace(logs), "\n") {
		var rec struct {
			Msg    string `json:"msg"`
			Status int    `json:"status"`
			Size   int    `json:"response_size"`
		}

		require.NoError(t, json.Unmarshal([]byte(line), &rec))

		if rec.Msg == "request" {
			return rec.Status, rec.Size
		}
	}

	require.Fail(t, "no access record")

	return 0, 0
}

const (
	chainValidatorInOperation = "validator in the operation"
	chainValidatorAfter       = "validator after compression"
)

// outcomeOf sends one request through the chain of the order and reports what each layer says.
func outcomeOf(t *testing.T, cd codec, rq outRequest) chainOutcome {
	t.Helper()

	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, nil))
	reg := prometheus.NewRegistry()
	measure, err := metrics.Handler(reg)
	require.NoError(t, err)

	exp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))

	router, api := adapterBuilders()["humago"]()
	compress, err := compression.New(compression.WithDefault(compression.Config{MinSize: 1}))
	require.NoError(t, err)
	validator, err := etag.Validator()
	require.NoError(t, err)

	api.UseMiddleware(
		tracing.New(tracing.WithTracerProvider(tp), tracing.WithPropagators(propagation.TraceContext{})),
		logging.New(logging.WithLogger(logger)), accesslog.New(accesslog.WithLogger(logger)), recovery.New(api),
	)

	var operation huma.Middlewares

	switch rq.order {
	case chainValidatorInOperation:
		api.UseMiddleware(compress)

		operation = huma.Middlewares{validator}
	case chainValidatorAfter:
		api.UseMiddleware(compress, validator)
	default:
		api.UseMiddleware(validator, compress)
	}

	registerTagged(api, operation)

	srv := httpserver.StartWith(t, measure(router), httpserver.Options{HTTP2: cd.http2})
	req, err := http.NewRequestWithContext(context.Background(), rq.method, srv.URL+rq.path, http.NoBody)
	require.NoError(t, err)
	req.Header.Set("Accept-Encoding", cd.name)

	if rq.match {
		req.Header.Set("If-None-Match", tagV1)
	}

	client := srv.Client()
	transport, ok := client.Transport.(*http.Transport)
	require.True(t, ok)

	transport.DisableCompression = true

	resp, err := client.Do(req)
	require.NoError(t, err)

	wantMajor := 1
	if cd.http2 {
		wantMajor = 2
	}

	require.Equal(t, wantMajor, resp.ProtoMajor)

	body, readErr := io.ReadAll(resp.Body)
	require.NoError(t, resp.Body.Close())
	srv.Close()

	got := chainOutcome{
		etag: resp.Header.Get("ETag"), encoding: resp.Header.Get("Content-Encoding"),
		status: resp.StatusCode, bodyBytes: len(body), readFailed: readErr != nil,
		series: promtest.CountsByLabel(t, reg, "requests_total", "code"),
	}
	got.responseSum, _ = promtest.Histogram(t, reg, "response_size_bytes")
	got.accessStatus, got.accessBytes = accessRecord(t, logs.String())
	got.spanStatus, got.spanError = spanOf(t, exp)

	return got
}

// spanOf is the status code attribute and the error state of the one span of the request.
func spanOf(t *testing.T, exp *tracetest.InMemoryExporter) (int, bool) {
	t.Helper()

	spans := exp.GetSpans()
	require.Len(t, spans, 1)

	status := 0

	for _, kv := range spans[0].Attributes {
		if kv.Key == semconv.HTTPResponseStatusCodeKey {
			status = int(kv.Value.AsInt64())
		}
	}

	return status, spans[0].Status.Code == codes.Error
}
