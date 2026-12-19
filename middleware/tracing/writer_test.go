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
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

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
	*p.calls = append(*p.calls, callWrite)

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

// bothProbe is a writer that is both an [http.Hijacker] and an [io.ReaderFrom].
type bothProbe struct{ *probe }

func (p bothProbe) Hijack() (net.Conn, *bufio.ReadWriter, error) { return hijackProbe(p).Hijack() }

func (p bothProbe) ReadFrom(r io.Reader) (int64, error) { return readFromProbe(p).ReadFrom(r) }

type flushProbe struct{ *probe }

func (p flushProbe) FlushError() error {
	*p.calls = append(*p.calls, callFlush)

	return nil
}

type unwrapProbe struct{ http.ResponseWriter }

func (p unwrapProbe) Unwrap() http.ResponseWriter { return p.ResponseWriter }

// The calls that the probes note, and the text of a true answer.
const (
	callWrite = "write"
	callFlush = "flush"
	textTrue  = "true"
)

// nilText is what fmt prints for a nil error.
const nilText = "<nil>"

// copiedFive is what the handler reports after it copied "hello" into the writer.
const copiedFive = "5 <nil>"

// writerCase is one writer below the instrumentation and what the handler does with the writer it gets.
type writerCase struct {
	name       string
	build      func() (http.ResponseWriter, *[]string)
	handle     func(w http.ResponseWriter) string
	want       string
	wantStatus string
	wantSize   string
	wantCalls  []string
}

// hijackFlushCases are the cases of the optional interfaces Hijack and Flush.
func hijackFlushCases() []writerCase {
	return []writerCase{
		{
			name: "plain has no hijack",
			build: func() (http.ResponseWriter, *[]string) {
				p := newProbe()

				return p, p.calls
			},
			handle: func(w http.ResponseWriter) string {
				_, hijacker := w.(http.Hijacker)

				return strconv.FormatBool(hijacker)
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
				hijacker, ok := w.(http.Hijacker)
				if !ok {
					return "no hijacker"
				}
				_, _, err := hijacker.Hijack()

				return fmt.Sprint(err)
			},
			want:      nilText,
			wantCalls: []string{"hijack"},
		},
		{
			name: "flush without support",
			build: func() (http.ResponseWriter, *[]string) {
				p := newProbe()

				return p, p.calls
			},
			handle: func(w http.ResponseWriter) string {
				if f, ok := w.(http.Flusher); ok {
					f.Flush()
				}

				return strconv.FormatBool(errors.Is(http.NewResponseController(w).Flush(), http.ErrNotSupported))
			},
			want:       textTrue,
			wantStatus: "200",
		},
		{
			name: "flush with error flush",
			build: func() (http.ResponseWriter, *[]string) {
				p := newProbe()

				return flushProbe{p}, p.calls
			},
			handle: func(w http.ResponseWriter) string {
				if f, ok := w.(http.Flusher); ok {
					f.Flush()
				}

				return fmt.Sprint(http.NewResponseController(w).Flush())
			},
			want:       nilText,
			wantCalls:  []string{callFlush, callFlush},
			wantStatus: "200",
		},
		{
			name: "flush through unwrap",
			build: func() (http.ResponseWriter, *[]string) {
				rec := httptest.NewRecorder()

				return unwrapProbe{rec}, &[]string{}
			},
			handle: func(w http.ResponseWriter) string {
				if f, ok := w.(http.Flusher); ok {
					f.Flush()
				}

				return fmt.Sprint(http.NewResponseController(w).Flush())
			},
			want:       nilText,
			wantStatus: "200",
		},
	}
}

// flushStatusCases are the cases of a flush followed by a status, and of the deadline of the writer below.
func flushStatusCases() []writerCase {
	return []writerCase{
		{
			name: "flush without support then status",
			build: func() (http.ResponseWriter, *[]string) {
				p := newProbe()

				return p, p.calls
			},
			handle: func(w http.ResponseWriter) string {
				err := http.NewResponseController(w).Flush()
				w.WriteHeader(http.StatusInternalServerError)

				return strconv.FormatBool(errors.Is(err, http.ErrNotSupported))
			},
			want:       textTrue,
			wantCalls:  []string{"header 500"},
			wantStatus: "500",
		},
		{
			name: "flush then status",
			build: func() (http.ResponseWriter, *[]string) {
				p := newProbe()

				return flushProbe{p}, p.calls
			},
			handle: func(w http.ResponseWriter) string {
				err := http.NewResponseController(w).Flush()
				w.WriteHeader(http.StatusInternalServerError)

				return fmt.Sprint(err)
			},
			want:       nilText,
			wantCalls:  []string{callFlush, "header 500"},
			wantStatus: "200", // the flush started the response: a real writer ignores the late status
		},
		{
			name: "deadline through unwrap",
			build: func() (http.ResponseWriter, *[]string) {
				p := newProbe()

				return p, p.calls
			},
			handle: func(w http.ResponseWriter) string {
				return strconv.FormatBool(
					errors.Is(http.NewResponseController(w).SetWriteDeadline(time.Time{}), http.ErrNotSupported),
				)
			},
			want: textTrue,
		},
	}
}

// copyCases are the cases of [io.Copy] into the writer, and of the status.
func copyCases() []writerCase {
	return []writerCase{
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
			want:       copiedFive,
			wantCalls:  []string{callWrite},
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
			want:       copiedFive,
			wantCalls:  []string{callWrite},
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
}

// readFromCases are the cases of a writer below that is an [io.ReaderFrom].
func readFromCases() []writerCase {
	return []writerCase{
		{
			name: "read from with support",
			build: func() (http.ResponseWriter, *[]string) {
				p := newProbe()

				return readFromProbe{p}, p.calls
			},
			handle: func(w http.ResponseWriter) string {
				n, err := io.Copy(w, struct{ io.Reader }{strings.NewReader("hello")}) // no WriterTo: ReadFrom is used

				return fmt.Sprint(n, err)
			},
			want:       copiedFive,
			// a short copy goes through Write first, as in net/http: the status is final
			wantCalls:  []string{callWrite},
			wantStatus: "200",
			wantSize:   "5",
		},
		{
			name: "read from past the prefix",
			build: func() (http.ResponseWriter, *[]string) {
				p := newProbe()

				return readFromProbe{p}, p.calls
			},
			handle: func(w http.ResponseWriter) string {
				n, err := io.Copy(w, struct{ io.Reader }{strings.NewReader(strings.Repeat("x", 700))})

				return fmt.Sprint(n, err)
			},
			want:       "700 <nil>",
			wantCalls:  []string{callWrite, "readfrom"},
			wantStatus: "200",
			wantSize:   "700",
		},
		{
			name: "read from after a write",
			build: func() (http.ResponseWriter, *[]string) {
				p := newProbe()

				return readFromProbe{p}, p.calls
			},
			handle: func(w http.ResponseWriter) string {
				_, _ = io.WriteString(w, "a")
				n, err := io.Copy(w, struct{ io.Reader }{strings.NewReader("hello")})

				return fmt.Sprint(n, err)
			},
			want:       copiedFive,
			wantCalls:  []string{callWrite, "readfrom"},
			wantStatus: "200",
			wantSize:   "6",
		},
		{
			name: "hijack and read from",
			build: func() (http.ResponseWriter, *[]string) {
				p := newProbe()

				return bothProbe{p}, p.calls
			},
			handle: func(w http.ResponseWriter) string {
				_, hijacker := w.(http.Hijacker)
				n, err := io.Copy(w, struct{ io.Reader }{strings.NewReader("hello")}) // no WriterTo: ReadFrom is used

				return fmt.Sprint(hijacker, n, err)
			},
			want:       "true 5 <nil>",
			wantCalls:  []string{callWrite},
			wantStatus: "200",
			wantSize:   "5",
		},
	}
}

// runHandlerWriter checks the writer that the handler of the sampled request gets: the optional interfaces of the
// writer below are there when it has them and only then, and the calls arrive below.
func runHandlerWriter(t *testing.T) {
	t.Helper()

	tests := slices.Concat(hijackFlushCases(), flushStatusCases(), copyCases(), readFromCases())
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
