package tracing_test

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/blackbirdworks/huma-middleware/middleware/tracing"
)

// probe is a response writer without any optional interface; the types below add one each and note the call.
type probe struct {
	header http.Header
	calls  *[]string
}

func newProbe() *probe { return &probe{header: http.Header{}, calls: &[]string{}} }

func (p *probe) Header() http.Header { return p.header }

func (p *probe) Write(b []byte) (int, error) {
	*p.calls = append(*p.calls, "write")

	return len(b), nil
}

func (p *probe) WriteHeader(code int) { *p.calls = append(*p.calls, fmt.Sprint("header ", code)) }

type hijackProbe struct{ *probe }

func (p hijackProbe) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	*p.calls = append(*p.calls, "hijack")

	return nil, nil, nil
}

type readFromProbe struct{ *probe }

func (p readFromProbe) ReadFrom(r io.Reader) (int64, error) {
	*p.calls = append(*p.calls, "readfrom")

	return io.Copy(io.Discard, r)
}

type flushProbe struct{ *probe }

func (p flushProbe) FlushError() error {
	*p.calls = append(*p.calls, "flush")

	return nil
}

type unwrapProbe struct{ http.ResponseWriter }

func (p unwrapProbe) Unwrap() http.ResponseWriter { return p.ResponseWriter }

// runHandlerWriter checks the writer that the handler of the sampled request gets: the optional interfaces of the
// writer below are there when it has them and only then, and the calls arrive below.
func runHandlerWriter(t *testing.T) {
	t.Helper()

	tests := []struct {
		name       string
		build      func() (http.ResponseWriter, *[]string)
		handle     func(w http.ResponseWriter) string
		want       string
		wantCalls  []string
		wantStatus string
		wantSize   string
	}{
		{
			name: "plain has no hijack",
			build: func() (http.ResponseWriter, *[]string) {
				p := newProbe()

				return p, p.calls
			},
			handle: func(w http.ResponseWriter) string {
				_, hijacker := w.(http.Hijacker)

				return fmt.Sprint(hijacker)
			},
			want: "false",
		},
		{
			name: "hijack only",
			build: func() (http.ResponseWriter, *[]string) {
				p := newProbe()

				return hijackProbe{p}, p.calls
			},
			handle: func(w http.ResponseWriter) string {
				_, _, err := w.(http.Hijacker).Hijack()

				return fmt.Sprint(err)
			},
			want:      "<nil>",
			wantCalls: []string{"hijack"},
		},
		{
			name: "flush without support",
			build: func() (http.ResponseWriter, *[]string) {
				p := newProbe()

				return p, p.calls
			},
			handle: func(w http.ResponseWriter) string {
				w.(http.Flusher).Flush()

				return fmt.Sprint(errors.Is(http.NewResponseController(w).Flush(), http.ErrNotSupported))
			},
			want:       "true",
			wantStatus: "200",
		},
		{
			name: "flush with error flush",
			build: func() (http.ResponseWriter, *[]string) {
				p := newProbe()

				return flushProbe{p}, p.calls
			},
			handle: func(w http.ResponseWriter) string {
				w.(http.Flusher).Flush()

				return fmt.Sprint(http.NewResponseController(w).Flush())
			},
			want:       "<nil>",
			wantCalls:  []string{"flush", "flush"},
			wantStatus: "200",
		},
		{
			name: "flush through unwrap",
			build: func() (http.ResponseWriter, *[]string) {
				rec := httptest.NewRecorder()

				return unwrapProbe{rec}, &[]string{}
			},
			handle: func(w http.ResponseWriter) string {
				w.(http.Flusher).Flush()

				return fmt.Sprint(http.NewResponseController(w).Flush())
			},
			want:       "<nil>",
			wantStatus: "200",
		},
		{
			name: "read from without support",
			build: func() (http.ResponseWriter, *[]string) {
				p := newProbe()

				return p, p.calls
			},
			handle: func(w http.ResponseWriter) string {
				n, err := io.Copy(w, strings.NewReader("hello"))

				return fmt.Sprint(n, err)
			},
			want:       "5 <nil>",
			wantCalls:  []string{"write"},
			wantStatus: "200",
			wantSize:   "5",
		},
		{
			name: "small read from with support",
			build: func() (http.ResponseWriter, *[]string) {
				p := newProbe()

				return readFromProbe{p}, p.calls
			},
			handle: func(w http.ResponseWriter) string {
				n, err := io.Copy(w, strings.NewReader("hello"))

				return fmt.Sprint(n, err)
			},
			want:       "5 <nil>",
			wantCalls:  []string{"write"},
			wantStatus: "200",
			wantSize:   "5",
		},
		{
			name: "read from nothing then status",
			build: func() (http.ResponseWriter, *[]string) {
				p := newProbe()

				return readFromProbe{p}, p.calls
			},
			handle: func(w http.ResponseWriter) string {
				n, err := io.Copy(w, strings.NewReader(""))
				w.WriteHeader(http.StatusAccepted)

				return fmt.Sprint(n, err)
			},
			want:       "0 <nil>",
			wantCalls:  []string{"header 202"},
			wantStatus: "202",
		},
		{
			name: "invalid status",
			build: func() (http.ResponseWriter, *[]string) {
				p := newProbe()

				return p, p.calls
			},
			handle: func(w http.ResponseWriter) string {
				w.WriteHeader(99)

				return ""
			},
			wantCalls:  []string{"header 99"},
			wantStatus: "99",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			exp := tracetest.NewInMemoryExporter()
			tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
			var got string
			h := tracing.Handler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { got = tt.handle(w) }),
				tracing.WithTracerProvider(tp), tracing.WithoutMetrics())
			w, calls := tt.build()
			h.ServeHTTP(w, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/x", http.NoBody))

			assert.Equal(t, tt.want, got)
			assert.Equal(t, tt.wantCalls, append([]string(nil), *calls...))
			spans := exp.GetSpans()
			require.Len(t, spans, 1)
			status, found := attr(spans[0].Attributes, "http.response.status_code")
			wantStatus := tt.wantStatus
			if wantStatus == "" {
				wantStatus = "200" // nothing written: the status of the response is the default one
			}
			require.True(t, found)
			assert.Equal(t, wantStatus, status.String())
			size, found := attr(spans[0].Attributes, "http.response.body.size")
			assert.Equal(t, tt.wantSize != "", found)
			assert.Equal(t, tt.wantSize, strings.TrimSuffix(size.String(), "<invalid Value type INVALID>"))
		})
	}
}
