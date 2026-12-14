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

	"github.com/blackbirdworks/huma-middleware/middleware/accesslog"
	"github.com/blackbirdworks/huma-middleware/middleware/compression"
	"github.com/blackbirdworks/huma-middleware/middleware/etag"
	"github.com/blackbirdworks/huma-middleware/middleware/logging"
	"github.com/blackbirdworks/huma-middleware/middleware/metrics"
	"github.com/blackbirdworks/huma-middleware/middleware/recovery"
	"github.com/blackbirdworks/huma-middleware/testhelpers/httpserver"
	"github.com/blackbirdworks/huma-middleware/testhelpers/promtest"
)

const (
	gzipName    = "gzip"
	tagV1       = `"v1"`
	pathDoc     = "/doc"
	pathGone    = "/gone"
	pathFlushed = "/flushed"
)

type tagged struct {
	Body struct {
		Items []string `json:"items"`
	}
	Status int
}

// chainOutcome is what every layer says about one request: the client, the access log and the metrics.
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
}

// TestOrders sends requests through the metrics middleware, the access log, recovery, compression and the
// etag validator, in the orders that make sense, and checks that the client, the access log and the metrics agree.
func TestOrders(t *testing.T) {
	t.Parallel()

	const (
		weakV1 = `W/"v1"`
	)

	served := func(etagValue, encoding string, status, size int, code string) chainOutcome {
		return chainOutcome{
			etag: etagValue, encoding: encoding, status: status, bodyBytes: size,
			accessStatus: status, accessBytes: size, series: map[string]int{code: 1}, responseSum: float64(size),
		}
	}

	orders := []string{chainValidatorInOperation, chainValidatorAfter, "compression after validator"}
	tests := []struct {
		// wants has one outcome for each order; a zero size is a body that is not sent
		wants  map[string]chainOutcome
		name   string
		method string
		path   string
		match  bool
	}{
		{
			name: "plain 200", method: http.MethodGet, path: pathDoc,
			wants: map[string]chainOutcome{
				orders[0]: served(weakV1, gzipName, http.StatusOK, 119, "200"),
				orders[1]: served(weakV1, gzipName, http.StatusOK, 119, "200"),
				// compression cannot see the tag that an outer middleware sets: it stays strong on the compressed bytes
				orders[2]: served(tagV1, gzipName, http.StatusOK, 119, "200"),
			},
		},
		{
			name: "304", method: http.MethodGet, path: pathDoc, match: true,
			wants: map[string]chainOutcome{
				orders[0]: served(tagV1, "", http.StatusNotModified, 0, "304"),
				orders[1]: served(tagV1, "", http.StatusNotModified, 0, "304"),
				orders[2]: served(tagV1, "", http.StatusNotModified, 0, "304"),
			},
		},
		{
			name: "head 304", method: http.MethodHead, path: pathDoc, match: true,
			wants: map[string]chainOutcome{
				orders[0]: served(tagV1, "", http.StatusNotModified, 0, "304"),
				orders[1]: served(tagV1, "", http.StatusNotModified, 0, "304"),
				orders[2]: served(tagV1, "", http.StatusNotModified, 0, "304"),
			},
		},
		{
			name: "stream flushed first, 304", method: http.MethodGet, path: pathFlushed, match: true,
			wants: map[string]chainOutcome{
				orders[0]: served(tagV1, "", http.StatusNotModified, 0, "304"),
				orders[1]: served(tagV1, "", http.StatusNotModified, 0, "304"),
			},
		},
		{
			// a tag named before an error never reaches the client: no validator and no 304 for a 404
			name: "error after a tag", method: http.MethodGet, path: pathGone, match: true,
			wants: map[string]chainOutcome{
				orders[0]: served("", gzipName, http.StatusNotFound, 135, "404"),
				orders[1]: served("", gzipName, http.StatusNotFound, 135, "404"),
				orders[2]: served("", gzipName, http.StatusNotFound, 135, "404"),
			},
		},
		{
			name: "panic before the answer", method: http.MethodGet, path: pathBoom, match: true,
			wants: map[string]chainOutcome{
				orders[0]: served("", "", http.StatusInternalServerError, 139, "500"),
				orders[1]: served("", "", http.StatusInternalServerError, 139, "500"),
				orders[2]: served("", "", http.StatusInternalServerError, 139, "500"),
			},
		},
	}
	for _, order := range orders {
		for _, tt := range tests {
			want, ok := tt.wants[order]
			if !ok {
				continue
			}

			t.Run(order+"/"+tt.name, func(t *testing.T) {
				t.Parallel()

				assert.Equal(t, want, outcomeOf(t, order, tt.method, tt.path, tt.match))
			})
		}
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
func outcomeOf(t *testing.T, order, method, path string, match bool) chainOutcome {
	t.Helper()

	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, nil))
	reg := prometheus.NewRegistry()
	measure, err := metrics.Handler(reg)
	require.NoError(t, err)

	router, api := adapterBuilders()["humago"]()
	compress, err := compression.New(compression.WithDefault(compression.Config{MinSize: 1}))
	require.NoError(t, err)
	validator, err := etag.Validator()
	require.NoError(t, err)

	api.UseMiddleware(
		logging.New(logging.WithLogger(logger)), accesslog.New(accesslog.WithLogger(logger)), recovery.New(api),
	)

	var operation huma.Middlewares

	switch order {
	case chainValidatorInOperation:
		api.UseMiddleware(compress)

		operation = huma.Middlewares{validator}
	case chainValidatorAfter:
		api.UseMiddleware(compress, validator)
	default:
		api.UseMiddleware(validator, compress)
	}

	registerTagged(api, operation)

	srv := httpserver.Start(t, measure(router))
	req, err := http.NewRequestWithContext(context.Background(), method, srv.URL+path, http.NoBody)
	require.NoError(t, err)
	req.Header.Set("Accept-Encoding", gzipName)

	if match {
		req.Header.Set("If-None-Match", tagV1)
	}

	client := &http.Client{Transport: &http.Transport{DisableCompression: true}}
	resp, err := client.Do(req)
	require.NoError(t, err)

	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	srv.Close()

	got := chainOutcome{
		etag: resp.Header.Get("ETag"), encoding: resp.Header.Get("Content-Encoding"),
		status: resp.StatusCode, bodyBytes: len(body),
		series: promtest.CountsByLabel(t, reg, "requests_total", "code"),
	}
	got.responseSum, _ = promtest.Histogram(t, reg, "response_size_bytes")
	got.accessStatus, got.accessBytes = accessRecord(t, logs.String())

	return got
}
